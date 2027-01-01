package claude

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/browser"
	"github.com/fibegg/fibe-agent-go/internal/provider"
	"github.com/fibegg/fibe-agent-go/internal/types"
)

const (
	claudeOAuthTokenEnv            = "CLAUDE_CODE_OAUTH_TOKEN"
	claudeWorkspaceSubdir          = "claude_workspace"
	sessionMarkerFile              = ".claude_session"
	usageCostFile                  = ".claude_usage_cost"
	sdkInterruptedErrorName        = "AbortError"
	claudeInterruptForceCloseMs    = 2000
	defaultClaudeSDKEventTimeoutMs = 180_000
	authStatusTimeout              = 10 * time.Second
	listModelsTimeout              = 15 * time.Second
	compactSessionTimeout          = 180 * time.Second
)

var (
	claudeAPITokenEnvs = []string{"ANTHROPIC_API_KEY", "CLAUDE_API_KEY"}
	uuidV1to5Re        = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[1-5][0-9a-fA-F]{3}-[89abAB][0-9a-fA-F]{3}-[0-9a-fA-F]{12}$`)
	ptyExitedCode1Re   = regexp.MustCompile(`(?i)\bpty_exited:\s*code=1\b`)
	noConvFoundRe      = regexp.MustCompile(`(?i)No conversation found with session ID`)
	sessionIDInUseRe   = regexp.MustCompile(`(?i)Session ID \S+ is already in use`)
	authStatusANSIRe   = regexp.MustCompile(`\x1b(?:\[[0-9;]*[a-zA-Z]|[=>]?[0-9]*[a-zA-Z]|\][^\x07]*\x07|[78])`)

	recordsMu     sync.Mutex
	globalRecords = make(map[string]*claudeConversationRecord)
)

// Compile-time check that ClaudeStrategy implements provider.Strategy.
var _ provider.Strategy = (*ClaudeStrategy)(nil)

type claudeAuthCredential struct {
	kind   string // "oauth" | "api"
	value  string
	envKey string
}

type claudeConversationRecord struct {
	mu               sync.Mutex
	wire             *wireSession
	recordKey        string
	cancelStart      context.CancelFunc
	workspaceDir     string
	sessionID        string
	busy             bool
	prompted         bool
	closed           bool
	questionsPending int
	questionsCh      chan struct{}
}

func (r *claudeConversationRecord) incQuestions() {
	r.mu.Lock()
	r.questionsPending++
	ch := r.questionsCh
	r.questionsCh = make(chan struct{})
	r.mu.Unlock()
	if ch != nil {
		close(ch)
	}
}

func (r *claudeConversationRecord) decQuestions() {
	r.mu.Lock()
	if r.questionsPending > 0 {
		r.questionsPending--
	}
	ch := r.questionsCh
	r.questionsCh = make(chan struct{})
	r.mu.Unlock()
	if ch != nil {
		close(ch)
	}
}

func (r *claudeConversationRecord) questionsState() (int, <-chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.questionsPending, r.questionsCh
}

type toolBlockState struct {
	name     string
	inputStr strings.Builder
}

type streamTurnState struct {
	tasks                *ClaudeTasks
	hasParentPlan        bool
	inThinking           bool
	currentToolBlock     *toolBlockState
	usage                *types.TokenUsage
	emittedVisibleOutput bool
	emittedTextDelta     bool
	errorText            string
	sessionID            string
	resumedSessionID     string
	savedSessionID       string
}

type authCheckFlight struct {
	done   chan struct{}
	result bool
}

// ClaudeStrategy implements provider.Strategy for Claude Code using a pure-Go
// stdio stream-json + control_request/control_response wire protocol.
type ClaudeStrategy struct {
	provider.BaseCLI

	mu               sync.Mutex
	currentConn      provider.AuthConnection
	activeRecord     *claudeConversationRecord
	pendingAuthCheck *authCheckFlight

	// Optional overrides used in unit tests.
	oauthUsageEndpoint string
	httpClient         *http.Client
	forkSessionFn      func(sourceSessionID string, opts ForkOptions) (string, error)
}

// NewClaudeStrategy constructs a new ClaudeStrategy.
func NewClaudeStrategy(useAPITokenMode bool, dataDir provider.ConversationDataDirProvider) *ClaudeStrategy {
	return &ClaudeStrategy{
		BaseCLI: provider.NewBaseCLI("ClaudeSdkStrategy", useAPITokenMode, dataDir),
	}
}

// ClearRecordsForTest closes and clears all tracked global conversation records (test helper).
func ClearRecordsForTest() {
	recordsMu.Lock()
	recs := make([]*claudeConversationRecord, 0, len(globalRecords))
	for k, r := range globalRecords {
		recs = append(recs, r)
		delete(globalRecords, k)
	}
	recordsMu.Unlock()
	for _, r := range recs {
		closeRecordDirect(r)
	}
}

func getClaudeConfigDir() string {
	if s := os.Getenv("SESSION_DIR"); s != "" {
		return s
	}
	home := os.Getenv("HOME")
	if home == "" {
		home = "/home/node"
	}
	return filepath.Join(home, ".claude")
}

func isNativeHomeFallback(home string) bool {
	return home == "" || home == "/home/node" || home == "/home/claude"
}

func getClaudeHomeDir() string {
	sessionDir := os.Getenv("SESSION_DIR")
	home := strings.TrimSpace(os.Getenv("HOME"))
	if sessionDir != "" && isNativeHomeFallback(home) {
		return filepath.Dir(sessionDir)
	}
	if home != "" {
		return home
	}
	return "/home/node"
}

func getClaudeXdgEnv() map[string]string {
	if os.Getenv("SESSION_DIR") == "" {
		return nil
	}
	homeDir := getClaudeHomeDir()
	env := make(map[string]string, 4)
	if strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")) == "" {
		env["XDG_CONFIG_HOME"] = filepath.Join(homeDir, ".config")
	}
	if strings.TrimSpace(os.Getenv("XDG_DATA_HOME")) == "" {
		env["XDG_DATA_HOME"] = filepath.Join(homeDir, ".local", "share")
	}
	if strings.TrimSpace(os.Getenv("XDG_STATE_HOME")) == "" {
		env["XDG_STATE_HOME"] = filepath.Join(homeDir, ".local", "state")
	}
	if strings.TrimSpace(os.Getenv("XDG_CACHE_HOME")) == "" {
		env["XDG_CACHE_HOME"] = filepath.Join(homeDir, ".cache")
	}
	return env
}

func claudeProcessDefaults() map[string]string {
	env := make(map[string]string, 2)
	if strings.TrimSpace(os.Getenv("BROWSER")) == "" {
		env["BROWSER"] = "/bin/true"
	}
	if strings.TrimSpace(os.Getenv("DISPLAY")) == "" {
		env["DISPLAY"] = ""
	}
	return env
}

func getTokenFilePath() string {
	return filepath.Join(getClaudeConfigDir(), "agent_token.txt")
}

func localMcpServer() map[string]any {
	exe, err := os.Executable()
	if err != nil || exe == "" {
		if _, statErr := os.Stat("/proc/self/exe"); statErr == nil {
			exe = "/proc/self/exe"
		} else if len(os.Args) > 0 {
			exe = os.Args[0]
		}
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "3000"
	}
	env := map[string]string{"FIBE_LOCAL_MCP_SERVER": "1", "PORT": port}
	if browser.EnabledForProcess() {
		env["FIBE_MANAGED_BROWSER"] = "1"
	}
	return map[string]any{
		"type":    "stdio",
		"command": exe,
		"args":    []string{},
		"env":     env,
	}
}

func inlineMcpServers() map[string]any {
	return map[string]any{
		"fibe-local": localMcpServer(),
	}
}

func claudeProviderArgsConfig(model string) provider.ProviderArgsConfig {
	blocked := []provider.ArgEntry{
		{Flag: "--dangerously-skip-permissions", Value: true},
		{Flag: "--no-chrome", Value: true},
		{Flag: "--effort", Value: false},
		{Flag: "--resume", Value: false},
		{Flag: "--session-id", Value: false},
		{Flag: "--output-format", Value: false},
		{Flag: "--input-format", Value: false},
		{Flag: "-p", Value: false},
	}
	if strings.TrimSpace(model) != "" {
		blocked = append(blocked, provider.ArgEntry{Flag: "--model", Value: false})
	}
	return provider.ProviderArgsConfig{
		BlockedArgs: blocked,
	}
}

func isRecoverableResumeExit(msg string) bool {
	return ptyExitedCode1Re.MatchString(msg) || noConvFoundRe.MatchString(msg)
}

func claudeSDKEventTimeout() time.Duration {
	raw := strings.TrimSpace(os.Getenv("CLAUDE_SDK_EVENT_TIMEOUT_MS"))
	if raw != "" {
		if ms, err := strconv.ParseInt(raw, 10, 64); err == nil && ms >= 0 {
			return time.Duration(ms) * time.Millisecond
		}
	}
	return defaultClaudeSDKEventTimeoutMs * time.Millisecond
}

func playgroundDir() string {
	wd, err := os.Getwd()
	if err != nil {
		return "playground"
	}
	return filepath.Join(wd, "playground")
}

func (s *ClaudeStrategy) getClaudeWorkspaceDir() string {
	var shared string
	if s.DataDir != nil {
		shared = s.DataDir.GetDefaultConversationDataDir()
		if shared == "" {
			shared = s.DataDir.GetConversationDataDir()
		}
	}
	if shared != "" {
		return filepath.Join(shared, claudeWorkspaceSubdir)
	}
	return playgroundDir()
}

func (s *ClaudeStrategy) getClaudeStateDir() string {
	if s.DataDir == nil {
		return ""
	}
	return s.DataDir.GetConversationDataDir()
}

func (s *ClaudeStrategy) getRecordKey(workspaceDir string) string {
	if cid := s.ConversationID(); cid != "" {
		return cid
	}
	return workspaceDir
}

func (s *ClaudeStrategy) GetWorkingDir() string {
	return s.getClaudeWorkspaceDir()
}

func (s *ClaudeStrategy) PrepareWorkingDir() {
	_ = os.MkdirAll(s.getClaudeWorkspaceDir(), 0o755)
}

func (s *ClaudeStrategy) getEnvValue(keys []string) (string, string) {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return k, v
		}
	}
	return "", ""
}

func (s *ClaudeStrategy) getEnvOAuthToken() string {
	_, v := s.getEnvValue([]string{claudeOAuthTokenEnv})
	return v
}

func (s *ClaudeStrategy) getEnvAPIToken() (string, string) {
	return s.getEnvValue(claudeAPITokenEnvs)
}

func (s *ClaudeStrategy) getStoredToken() string {
	b, err := os.ReadFile(getTokenFilePath())
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func (s *ClaudeStrategy) getAuthCredential() *claudeAuthCredential {
	if s.UseAPITokenMode {
		if key, val := s.getEnvAPIToken(); val != "" {
			return &claudeAuthCredential{kind: "api", value: val, envKey: key}
		}
		if stored := s.getStoredToken(); stored != "" {
			return &claudeAuthCredential{kind: "api", value: stored}
		}
		if oauth := s.getEnvOAuthToken(); oauth != "" {
			return &claudeAuthCredential{kind: "oauth", value: oauth}
		}
		return nil
	}

	if oauth := s.getEnvOAuthToken(); oauth != "" {
		return &claudeAuthCredential{kind: "oauth", value: oauth}
	}
	if stored := s.getStoredToken(); stored != "" {
		return &claudeAuthCredential{kind: "oauth", value: stored}
	}
	return nil
}

func (s *ClaudeStrategy) getClaudeProcessEnv(overrides map[string]string, unsetKeys ...string) []string {
	merged := make(map[string]string, 12+len(overrides))
	for k, v := range s.GetProviderRuntimeEnv() {
		merged[k] = v
	}
	merged["HOME"] = getClaudeHomeDir()
	for k, v := range getClaudeXdgEnv() {
		merged[k] = v
	}
	merged["PATH"] = GetEnrichedPath(os.Getenv("PATH"))
	merged["CLAUDE_AGENT_SDK_CLIENT_APP"] = claudeSDKClientApp
	for k, v := range overrides {
		merged[k] = v
	}
	return provider.MergeEnv(os.Environ(), merged, unsetKeys...)
}

func (s *ClaudeStrategy) ProviderUsageCredentialFiles() []string {
	return []string{
		getTokenFilePath(),
		filepath.Join(getClaudeConfigDir(), ".credentials.json"),
		filepath.Join(getClaudeHomeDir(), ".claude", ".credentials.json"),
	}
}

func (s *ClaudeStrategy) isRawAPIKey(credential *claudeAuthCredential) bool {
	if credential == nil {
		credential = s.getAuthCredential()
	}
	if credential != nil && credential.kind == "api" {
		return true
	}
	_, apiVal := s.getEnvAPIToken()
	return apiVal != ""
}

type credentialsFileOAuth struct {
	accessToken      string
	subscriptionType string
}

func (s *ClaudeStrategy) getCredentialsFileOAuth() *credentialsFileOAuth {
	files := []string{
		filepath.Join(getClaudeConfigDir(), ".credentials.json"),
		filepath.Join(getClaudeHomeDir(), ".claude", ".credentials.json"),
	}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var parsed struct {
			ClaudeAiOauth struct {
				AccessToken      string `json:"accessToken"`
				SubscriptionType string `json:"subscriptionType"`
			} `json:"claudeAiOauth"`
		}
		if json.Unmarshal(raw, &parsed) != nil {
			continue
		}
		tok := strings.TrimSpace(parsed.ClaudeAiOauth.AccessToken)
		if tok == "" {
			continue
		}
		return &credentialsFileOAuth{
			accessToken:      tok,
			subscriptionType: parsed.ClaudeAiOauth.SubscriptionType,
		}
	}
	return nil
}

func (s *ClaudeStrategy) canProbeAnthropicOrigin() bool {
	if s.oauthUsageEndpoint != "" {
		return true
	}
	raw := strings.TrimSpace(os.Getenv("ANTHROPIC_BASE_URL"))
	if raw == "" {
		return true
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Scheme, "https") && strings.EqualFold(u.Host, "api.anthropic.com")
}

func (s *ClaudeStrategy) RefreshProviderUsage(
	ctx context.Context,
	cached *types.ProviderUsageSnapshot,
	refreshCtx *provider.UsageRefreshContext,
) (*types.ProviderUsageSnapshot, error) {
	credential := s.getAuthCredential()
	if s.isRawAPIKey(credential) {
		snap := provider.NewUsageSnapshot("claude-code", "api_key")
		snap.Status = "healthy"
		norm := provider.NormalizeUsage(snap)
		return &norm, nil
	}

	var credsFile *credentialsFileOAuth
	var oauthToken string
	if credential != nil && credential.kind == "oauth" {
		oauthToken = credential.value
	} else {
		credsFile = s.getCredentialsFileOAuth()
		if credsFile != nil {
			oauthToken = credsFile.accessToken
		}
	}

	envOverrides := make(map[string]string)
	if credential != nil && credential.kind == "oauth" {
		envOverrides[claudeOAuthTokenEnv] = credential.value
	}

	var model string
	if refreshCtx != nil {
		model = refreshCtx.Model
	}

	var (
		probed  *types.ProviderUsageSnapshot
		payload any
		wg      sync.WaitGroup
	)
	if oauthToken != "" && s.canProbeAnthropicOrigin() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			probed = FetchClaudeOAuthUsage(ctx, oauthToken, &OAuthUsageOptions{
				Model:      model,
				Timeout:    3800 * time.Millisecond,
				Endpoint:   s.oauthUsageEndpoint,
				HTTPClient: s.httpClient,
			})
		}()
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		claudePath, err := ResolveClaude()
		if err != nil {
			return
		}
		bin, args := LaunchCommand(claudePath, []string{"auth", "status"})
		payload = provider.ReadUsageCommand(ctx, bin, args, "", s.getClaudeProcessEnv(envOverrides), 3800*time.Millisecond)
	}()
	wg.Wait()

	if probed != nil && probed.Status == "auth_required" {
		return probed, nil
	}

	nowMs := time.Now().UnixMilli()
	var rolledCached *types.ProviderUsageSnapshot
	if cached != nil {
		rc := provider.ApplyWindowRollover(*cached, nowMs)
		rolledCached = &rc
	}
	authUsage := ClaudeAuthUsage(payload, rolledCached)
	if authUsage.AuthMode == "api_key" || (probed == nil && authUsage.Status == "auth_required") {
		return &authUsage, nil
	}

	if probed != nil {
		planLabel := authUsage.PlanLabel
		if planLabel == nil && credsFile != nil {
			planLabel = ClaudePlanLabel(credsFile.subscriptionType)
		}
		if planLabel == nil && cached != nil && cached.AuthMode == "oauth" {
			planLabel = cached.PlanLabel
		}
		merged := *probed
		merged.PlanLabel = planLabel
		rolled := provider.ApplyWindowRollover(merged, nowMs)
		return &rolled, nil
	}

	return &authUsage, nil
}

func (s *ClaudeStrategy) turnCost(total any, state *streamTurnState) any {
	costPtr := provider.NonnegativeFloat(total)
	if costPtr == nil {
		return nil
	}
	cost := *costPtr
	dir := s.getClaudeStateDir()
	var costPath string
	if dir != "" {
		costPath = filepath.Join(dir, usageCostFile)
	}

	var prevPtr *float64
	if state.resumedSessionID != "" && costPath != "" {
		if raw, err := os.ReadFile(costPath); err == nil {
			var baseline struct {
				SessionID string `json:"sessionId"`
				Cost      any    `json:"cost"`
			}
			if json.Unmarshal(raw, &baseline) == nil && baseline.SessionID == state.resumedSessionID {
				prevPtr = provider.NonnegativeFloat(baseline.Cost)
			}
		}
	}

	if costPath != "" && state.sessionID != "" {
		_ = os.MkdirAll(dir, 0o755)
		if b, err := json.Marshal(map[string]any{"sessionId": state.sessionID, "cost": cost}); err == nil {
			_ = os.WriteFile(costPath, b, 0o600)
		}
	}

	if state.resumedSessionID != "" && prevPtr == nil {
		return nil
	}
	if prevPtr != nil && cost >= *prevPtr {
		return cost - *prevPtr
	}
	return cost
}

func (s *ClaudeStrategy) ListModels(ctx context.Context) ([]string, error) {
	claudePath, err := ResolveClaude()
	if err != nil {
		return nil, err
	}
	envOverrides, unsetKeys := s.authEnvOverrides(true)
	cwd := s.GetWorkingDir()
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		return nil, err
	}

	listCtx, cancel := context.WithTimeout(ctx, listModelsTimeout)
	defer cancel()

	sess, err := startWireSession(WireOptions{
		ClaudePath: claudePath,
		Cwd:        cwd,
		Env:        s.getClaudeProcessEnv(envOverrides, unsetKeys...),
		Logger:     s.Log,
	})
	if err != nil {
		return nil, err
	}
	defer sess.Close()

	if err := sess.Initialize(listCtx); err != nil {
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			return nil, errors.New("Claude model discovery timed out.")
		}
		return nil, err
	}
	return sess.SupportedModels(), nil
}

func (s *ClaudeStrategy) ExecuteAuth(conn provider.AuthConnection) {
	s.mu.Lock()
	s.currentConn = conn
	s.mu.Unlock()

	token := s.getAuthCredential()
	if s.UseAPITokenMode {
		if token != nil {
			conn.SendAuthSuccess()
		} else {
			conn.SendAuthManualToken()
		}
		return
	}
	conn.SendAuthManualToken()
}

func (s *ClaudeStrategy) SubmitAuthCode(code string) {
	s.mu.Lock()
	conn := s.currentConn
	s.mu.Unlock()

	trimmed := strings.TrimSpace(code)
	if trimmed == "" {
		if conn != nil {
			conn.SendAuthStatus("unauthenticated")
		}
		return
	}
	cfgDir := getClaudeConfigDir()
	_ = os.MkdirAll(cfgDir, 0o755)
	_ = os.WriteFile(getTokenFilePath(), []byte(trimmed), 0o600)
	if conn != nil {
		conn.SendAuthSuccess()
	}
}

func (s *ClaudeStrategy) ClearCredentials() {
	_ = os.Remove(getTokenFilePath())
	s.closeAllRecords()
}

func (s *ClaudeStrategy) ExecuteLogout(conn provider.LogoutConnection) {
	s.closeAllRecords()
	credential := s.getAuthCredential()
	envOverrides := make(map[string]string)
	if credential != nil && credential.kind == "oauth" {
		envOverrides[claudeOAuthTokenEnv] = credential.value
	}

	var finishOnce sync.Once
	finish := func() {
		finishOnce.Do(func() {
			s.ClearCredentials()
			if conn != nil {
				conn.SendLogoutSuccess()
			}
		})
	}

	claudePath, err := ResolveClaude()
	if err != nil {
		finish()
		return
	}
	bin, args := LaunchCommand(claudePath, []string{"auth", "logout"})
	cmd := exec.Command(bin, args...)
	cmd.Env = s.getClaudeProcessEnv(envOverrides)
	cmd.Stdin = nil

	stdout, errOut := cmd.StdoutPipe()
	stderr, errErr := cmd.StderrPipe()
	if errOut != nil || errErr != nil {
		finish()
		return
	}
	if err := cmd.Start(); err != nil {
		finish()
		return
	}

	go func() {
		var wg sync.WaitGroup
		forward := func(r io.Reader) {
			defer wg.Done()
			buf := make([]byte, 2048)
			for {
				n, rErr := r.Read(buf)
				if n > 0 && conn != nil {
					conn.SendLogoutOutput(string(buf[:n]))
				}
				if rErr != nil {
					return
				}
			}
		}
		wg.Add(2)
		go forward(stdout)
		go forward(stderr)
		wg.Wait()
		_ = cmd.Wait()
		finish()
	}()
}

func (s *ClaudeStrategy) CheckAuthStatus(ctx context.Context) (bool, error) {
	if s.UseAPITokenMode {
		return s.getAuthCredential() != nil, nil
	}

	s.mu.Lock()
	if s.pendingAuthCheck != nil {
		flight := s.pendingAuthCheck
		s.mu.Unlock()
		select {
		case <-flight.done:
			return flight.result, nil
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	flight := &authCheckFlight{done: make(chan struct{})}
	s.pendingAuthCheck = flight
	s.mu.Unlock()

	go func() {
		ok := s.runAuthStatusCheck()
		flight.result = ok
		s.mu.Lock()
		if s.pendingAuthCheck == flight {
			s.pendingAuthCheck = nil
		}
		s.mu.Unlock()
		close(flight.done)
	}()

	select {
	case <-flight.done:
		return flight.result, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

func (s *ClaudeStrategy) runAuthStatusCheck() bool {
	claudePath, err := ResolveClaude()
	if err != nil {
		return false
	}
	credential := s.getAuthCredential()
	envOverrides := make(map[string]string)
	if credential != nil && credential.kind == "oauth" {
		envOverrides[claudeOAuthTokenEnv] = credential.value
	}

	ctx, cancel := context.WithTimeout(context.Background(), authStatusTimeout)
	defer cancel()

	bin, args := LaunchCommand(claudePath, []string{"auth", "status"})
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = s.getClaudeProcessEnv(envOverrides)
	cmd.Stdin = nil
	var outBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = io.Discard

	if err := cmd.Run(); err != nil {
		return false
	}

	cleaned := authStatusANSIRe.ReplaceAllString(outBuf.String(), "")
	cleaned = strings.ReplaceAll(cleaned, "\r", "")
	start := strings.IndexByte(cleaned, '{')
	end := strings.LastIndexByte(cleaned, '}')
	jsonStr := cleaned
	if start >= 0 && end >= start {
		jsonStr = cleaned[start : end+1]
	}
	var status struct {
		LoggedIn bool `json:"loggedIn"`
	}
	if err := json.Unmarshal([]byte(jsonStr), &status); err != nil {
		return false
	}
	return status.LoggedIn
}

func (s *ClaudeStrategy) SupportsStructuredOutput() bool {
	return true
}

// HasNativeSessionSupport is false until the conversation has a Claude session, so its history is added to the prompt.
func (s *ClaudeStrategy) HasNativeSessionSupport() bool {
	return s.SessionReady()
}

func (s *ClaudeStrategy) SessionReady() bool {
	return s.readSessionMarker(s.GetWorkingDir()) != ""
}

func (s *ClaudeStrategy) AdoptSession(id string) error {
	return s.writeSessionMarker(s.GetWorkingDir(), id)
}

// DiscardFork removes only the generated UUID in the source transcript's directory.
func (s *ClaudeStrategy) DiscardFork(id string) error {
	dir := s.GetWorkingDir()
	source := s.readSessionMarker(dir)
	if source == "" || id == source || !forkSessionUUIDRe.MatchString(id) || !forkSessionUUIDRe.MatchString(source) {
		return errors.New("invalid Claude fork")
	}
	_, projectDir, err := locateSessionJSONL(source, ForkOptions{Dir: dir})
	if err != nil {
		return err
	}
	return provider.RemoveIfExists(filepath.Join(projectDir, id+".jsonl"))
}

func (s *ClaudeStrategy) ForkSession(_ context.Context, _ string) (string, error) {
	dir := s.GetWorkingDir()
	source := s.readSessionMarker(dir)
	if source == "" {
		return "", errors.New("No Claude session")
	}
	fn := s.forkSessionFn
	if fn == nil {
		fn = ForkSessionOnDisk
	}
	forkedID, err := fn(source, ForkOptions{Dir: dir})
	if err != nil {
		return "", err
	}
	if forkedID == "" || forkedID == source {
		return "", errors.New("Invalid Claude fork")
	}
	return forkedID, nil
}

func (s *ClaudeStrategy) CompactSession(ctx context.Context, model string) error {
	if !s.SessionReady() {
		return errors.New("No Claude session")
	}
	compactCtx, cancel := context.WithTimeout(ctx, compactSessionTimeout)
	defer cancel()

	record, err := s.getOrCreateRecord(compactCtx, s.GetWorkingDir(), model, "", nil, nil)
	if err != nil {
		return err
	}
	record.mu.Lock()
	sessID := record.sessionID
	record.mu.Unlock()

	defer func() {
		record.mu.Lock()
		record.busy = false
		record.mu.Unlock()
		s.closeRecord(record)
	}()

	if err := record.wire.SendUserMessage("/compact", sessID); err != nil {
		return err
	}

	compacted := false
	for {
		msg, err := s.nextSDKMessage(compactCtx, record)
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return err
		}
		if msg.Type == "system" && msg.Subtype == "compact_boundary" {
			compacted = true
		}
		if msg.Type == "result" {
			if !msg.IsError && compacted {
				return nil
			}
			break
		}
	}
	return errors.New("Claude did not confirm compaction")
}

func (s *ClaudeStrategy) InterruptAgent() {
	// Marked before the record is read: a turn that starts right now sees the mark before it sends its message.
	s.MarkStreamInterrupted()
	s.interruptRecord(s.getActiveRecord())
}

func (s *ClaudeStrategy) SteerAgent(_ context.Context, message string, queueFallback bool, _ bool) (provider.SteerResult, error) {
	trimmed := strings.TrimSpace(message)
	if queueFallback && trimmed != "" {
		s.PushPendingSteer(trimmed)
	}
	record := s.getActiveRecord()
	if record == nil {
		return provider.SteerQueued, nil
	}
	record.mu.Lock()
	prompted := record.prompted
	record.mu.Unlock()
	// A turn that is still starting has to deliver its own message first.
	if prompted {
		s.MarkStreamInterrupted()
		s.interruptRecord(record)
	}
	return provider.SteerQueued, nil
}

func (s *ClaudeStrategy) getActiveRecord() *claudeConversationRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activeRecord
}

func (s *ClaudeStrategy) setActiveRecord(r *claudeConversationRecord) {
	s.mu.Lock()
	s.activeRecord = r
	s.mu.Unlock()
}

func (s *ClaudeStrategy) clearActiveRecordIf(r *claudeConversationRecord) {
	s.mu.Lock()
	if s.activeRecord == r {
		s.activeRecord = nil
	}
	s.mu.Unlock()
}

func (s *ClaudeStrategy) interruptRecord(record *claudeConversationRecord) {
	if record == nil {
		return
	}
	record.mu.Lock()
	closed := record.closed
	wire := record.wire
	record.mu.Unlock()
	if closed || wire == nil {
		return
	}

	go func() {
		if err := wire.Interrupt(context.Background()); err != nil {
			s.closeRecord(record)
		}
	}()
	go func() {
		timer := time.NewTimer(claudeInterruptForceCloseMs * time.Millisecond)
		defer timer.Stop()
		select {
		case <-wire.doneCh:
		case <-timer.C:
			record.mu.Lock()
			stillBusy := !record.closed && record.busy
			record.mu.Unlock()
			if stillBusy {
				s.closeRecord(record)
			}
		}
	}()
}

func (s *ClaudeStrategy) ExecutePromptStreaming(
	ctx context.Context,
	prompt string,
	model string,
	onChunk func(chunk string),
	callbacks *provider.StreamingCallbacks,
	systemPrompt string,
	runtimeOpts *provider.RuntimeOptions,
) error {
	if s.WasStreamInterrupted() {
		return provider.ErrInterrupted
	}
	workspaceDir := s.getClaudeWorkspaceDir()
	s.PrepareWorkingDir()

	pending := s.ConsumePendingMessages()
	finalPrompt := prompt
	if pending != "" {
		finalPrompt = "[Operator Interruption]\n" + pending + "\n\n" + prompt
	}

	allowResumeRecovery := true
	for {
		shouldRetry, err := s.runTurnAttempt(ctx, workspaceDir, finalPrompt, model, onChunk, callbacks, systemPrompt, runtimeOpts, &allowResumeRecovery)
		if shouldRetry {
			continue
		}
		return err
	}
}

func (s *ClaudeStrategy) runTurnAttempt(
	ctx context.Context,
	workspaceDir string,
	finalPrompt string,
	model string,
	onChunk func(chunk string),
	callbacks *provider.StreamingCallbacks,
	systemPrompt string,
	runtimeOpts *provider.RuntimeOptions,
	allowResumeRecovery *bool,
) (bool, error) {
	record, err := s.getOrCreateRecord(ctx, workspaceDir, model, systemPrompt, runtimeOpts, callbacks)
	if err != nil {
		if s.WasStreamInterrupted() {
			return false, provider.ErrInterrupted
		}
		raw := err.Error()
		if authErr := types.DetectProviderAuthFailure("Claude Code", raw); authErr != nil {
			return false, authErr
		}
		marker := s.readSessionMarker(workspaceDir)
		if *allowResumeRecovery && marker != "" && isRecoverableResumeExit(raw) {
			*allowResumeRecovery = false
			_ = s.clearSessionMarker(workspaceDir)
			s.Log.Warn("Claude resume session was rejected; cleared marker and retrying once with a fresh session")
			return true, nil
		}
		return false, err
	}

	record.mu.Lock()
	recordSessionID := record.sessionID
	record.mu.Unlock()
	s.setActiveRecord(record)

	marker := s.readSessionMarker(workspaceDir)
	state := &streamTurnState{
		sessionID:        recordSessionID,
		resumedSessionID: marker,
		savedSessionID:   marker,
	}

	defer func() {
		record.mu.Lock()
		record.busy = false
		record.mu.Unlock()
		s.clearActiveRecordIf(record)
		s.closeRecord(record)
	}()

	turnErr := func() error {
		if s.WasStreamInterrupted() {
			return provider.ErrInterrupted
		}
		if err := record.wire.SendUserMessage(finalPrompt, recordSessionID); err != nil {
			return err
		}
		record.mu.Lock()
		record.prompted = true
		record.mu.Unlock()
		if err := s.readUntilTurnComplete(ctx, record, state, onChunk, callbacks); err != nil {
			return err
		}
		if trimmedErr := strings.TrimSpace(state.errorText); trimmedErr != "" {
			return errors.New(trimmedErr)
		}
		if !state.emittedVisibleOutput {
			return errors.New("Agent process completed successfully but returned no output.")
		}
		s.saveReportedSession(record, state)
		return nil
	}()

	if turnErr == nil {
		return false, nil
	}

	raw := turnErr.Error()
	if s.WasStreamInterrupted() || raw == sdkInterruptedErrorName {
		s.saveReportedSession(record, state)
		return false, provider.ErrInterrupted
	}
	if authErr := types.DetectProviderAuthFailure("Claude Code", raw); authErr != nil {
		return false, authErr
	}
	if *allowResumeRecovery && recordSessionID != "" && isRecoverableResumeExit(raw) {
		*allowResumeRecovery = false
		_ = s.clearSessionMarker(workspaceDir)
		s.Log.Warn("Claude resume session was rejected; cleared marker and retrying once with a fresh session")
		return true, nil
	}
	return false, turnErr
}

// saveReportedSession points the conversation at the session of this turn. It writes once per session ID, so a marker
// removed while the turn runs stays removed.
func (s *ClaudeStrategy) saveReportedSession(record *claudeConversationRecord, state *streamTurnState) {
	if state.sessionID == "" || state.sessionID == state.savedSessionID {
		return
	}
	record.mu.Lock()
	defer record.mu.Unlock()
	if record.closed {
		return
	}
	state.savedSessionID = state.sessionID
	record.sessionID = state.sessionID
	// Retirement waits for this write before removing the conversation directory.
	s.writeSessionMarker(record.workspaceDir, state.sessionID)
}

func (s *ClaudeStrategy) authEnvOverrides(includeProcessDefaults bool) (map[string]string, []string) {
	overrides := make(map[string]string)
	if includeProcessDefaults {
		for k, v := range claudeProcessDefaults() {
			overrides[k] = v
		}
	}
	var unsetKeys []string
	credential := s.getAuthCredential()
	if credential != nil {
		if credential.kind == "oauth" {
			overrides[claudeOAuthTokenEnv] = credential.value
		} else if credential.kind == "api" {
			unsetKeys = append(unsetKeys, claudeOAuthTokenEnv)
			envKey := credential.envKey
			if envKey == "" {
				envKey = "ANTHROPIC_API_KEY"
			}
			overrides[envKey] = credential.value
		}
	}
	return overrides, unsetKeys
}

func (s *ClaudeStrategy) getOrCreateRecord(
	ctx context.Context,
	workspaceDir string,
	model string,
	systemPrompt string,
	runtimeOpts *provider.RuntimeOptions,
	callbacks *provider.StreamingCallbacks,
) (*claudeConversationRecord, error) {
	startCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	record := &claudeConversationRecord{
		recordKey:    s.getRecordKey(workspaceDir),
		workspaceDir: workspaceDir,
		busy:         true,
		questionsCh:  make(chan struct{}),
		cancelStart:  cancel,
	}
	// Reserve before launching the CLI. Logout and erasure can now cancel an
	// initialization in progress, and a second caller cannot launch a sibling.
	recordsMu.Lock()
	if globalRecords[record.recordKey] != nil {
		recordsMu.Unlock()
		return nil, errors.New("AGENT_BUSY")
	}
	globalRecords[record.recordKey] = record
	recordsMu.Unlock()
	ready := false
	defer func() {
		if !ready {
			s.closeRecord(record)
		}
	}()

	claudeExecutable, err := ResolveClaude()
	if err != nil {
		return nil, err
	}
	s.Log.Log("Using Claude executable: " + claudeExecutable)

	envOverrides, unsetKeys := s.authEnvOverrides(true)
	markerSessionID := s.readSessionMarker(workspaceDir)
	fibeConvID := s.ConversationID()
	fibeSessionID := ""
	if markerSessionID == "" && fibeConvID != "" && uuidV1to5Re.MatchString(fibeConvID) {
		fibeSessionID = fibeConvID
	}
	if fibeConvID != "" {
		envOverrides["CONVERSATION_ID"] = fibeConvID
	}

	effortInput := ""
	if runtimeOpts != nil && runtimeOpts.Effort != "" {
		effortInput = runtimeOpts.Effort
	} else {
		effortInput = os.Getenv("CLAUDE_EFFORT")
	}
	effort := types.ResolveEffort(effortInput)

	var jsonSchema map[string]any
	if runtimeOpts != nil && runtimeOpts.ResponseFormat != nil && runtimeOpts.ResponseFormat.Type == "json_schema" {
		jsonSchema = runtimeOpts.ResponseFormat.Schema
	}

	subModels := provider.SubagentModels()
	providerTokens := provider.BuildProviderArgs(claudeProviderArgsConfig(model))
	extraArgs := ProviderTokensToExtraArgs(providerTokens)

	record.sessionID = firstNonEmpty(markerSessionID, fibeSessionID)

	askFn := func(askCtx context.Context, form []types.FormQuestion) ([][]string, error) {
		record.incQuestions()
		defer record.decQuestions()
		if callbacks == nil || callbacks.AskQuestions == nil {
			return nil, nil
		}
		return callbacks.AskQuestions(askCtx, form)
	}

	wireOpts := WireOptions{
		ClaudePath:             claudeExecutable,
		Cwd:                    workspaceDir,
		Env:                    s.getClaudeProcessEnv(envOverrides, unsetKeys...),
		Logger:                 s.Log,
		Effort:                 effort,
		Model:                  strings.TrimSpace(model),
		JSONSchema:             jsonSchema,
		EnableCanUseTool:       true,
		Resume:                 markerSessionID,
		BypassPermissions:      true,
		IncludePartialMessages: true,
		AdditionalDirs:         s.getPlaygroundDirs(),
		SessionID:              fibeSessionID,
		ExtraArgs:              extraArgs,
		AppendSystemPrompt:     strings.TrimSpace(systemPrompt),
		MCPServers:             inlineMcpServers(),
		SubagentModels:         subModels,
		CanUseTool: func(cbCtx context.Context, toolName string, input map[string]any, _ string) (map[string]any, error) {
			if toolName == "AskUserQuestion" {
				return provider.ClaudeAnswers(cbCtx, input, askFn), nil
			}
			return map[string]any{
				"behavior":     "allow",
				"updatedInput": input,
			}, nil
		},
		OnElicitation: func(cbCtx context.Context, rawReq json.RawMessage) map[string]any {
			return provider.Elicit(cbCtx, rawReq, askFn)
		},
	}

	wire, err := startAndInitializeSession(startCtx, wireOpts)
	if err != nil && wireOpts.SessionID != "" && sessionIDInUseRe.MatchString(err.Error()) {
		// Claude keeps an earlier session under the conversation's ID that this conversation no longer continues.
		s.Log.Warn("Claude already has a session with the conversation ID; starting a session with a new ID")
		wireOpts.SessionID = ""
		record.sessionID = ""
		wire, err = startAndInitializeSession(startCtx, wireOpts)
	}
	if err != nil {
		return nil, err
	}
	record.mu.Lock()
	if record.closed {
		record.mu.Unlock()
		wire.Close()
		return nil, provider.ErrInterrupted
	}
	record.wire = wire
	record.cancelStart = nil
	record.mu.Unlock()
	ready = true
	return record, nil
}

func (s *ClaudeStrategy) readUntilTurnComplete(
	ctx context.Context,
	record *claudeConversationRecord,
	state *streamTurnState,
	onChunk func(chunk string),
	callbacks *provider.StreamingCallbacks,
) error {
	for {
		msg, err := s.nextSDKMessage(ctx, record)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return errors.New("Claude SDK stream ended without a terminal result.")
			}
			return err
		}
		s.handleSDKMessage(msg, state, onChunk, callbacks)
		if msg.Type == "result" {
			return nil
		}
		// Claude keeps the session even when the turn fails later, so the next message has to continue it.
		if msg.ParentToolUseID == "" && strings.TrimSpace(msg.SessionID) != "" {
			s.saveReportedSession(record, state)
		}
	}
}

func (s *ClaudeStrategy) nextSDKMessage(ctx context.Context, record *claudeConversationRecord) (SDKMessage, error) {
	timeout := claudeSDKEventTimeout()
	if timeout == 0 {
		return record.wire.NextMessage(ctx)
	}

	select {
	case msg := <-record.wire.msgCh:
		return msg, nil
	default:
	}

	for {
		pending, changeCh := record.questionsState()
		var timer *time.Timer
		var timerC <-chan time.Time
		if pending == 0 {
			timer = time.NewTimer(timeout)
			timerC = timer.C
		}

		select {
		case msg := <-record.wire.msgCh:
			if timer != nil {
				timer.Stop()
			}
			return msg, nil
		case <-record.wire.doneCh:
			if timer != nil {
				timer.Stop()
			}
			select {
			case msg := <-record.wire.msgCh:
				return msg, nil
			default:
			}
			return SDKMessage{}, record.wire.ExitErrorOrEOF()
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return SDKMessage{}, ctx.Err()
		case <-changeCh:
			if timer != nil {
				timer.Stop()
			}
			continue
		case <-timerC:
			s.closeRecord(record)
			return SDKMessage{}, fmt.Errorf("Claude Code produced no SDK events for %dms; the provider turn appears stuck.", timeout.Milliseconds())
		}
	}
}

func subagentModelForRole(role string) string {
	for _, rm := range provider.SubagentModels() {
		if rm.Role == role {
			return rm.Model
		}
	}
	return ""
}

func (s *ClaudeStrategy) handleSDKMessage(
	msg SDKMessage,
	state *streamTurnState,
	onChunk func(chunk string),
	callbacks *provider.StreamingCallbacks,
) {
	nested := msg.ParentToolUseID != ""
	if !nested {
		if sid := strings.TrimSpace(msg.SessionID); sid != "" {
			state.sessionID = sid
		}
	}

	if msg.Type == "system" &&
		(msg.Subtype == "task_started" || msg.Subtype == "task_progress") &&
		msg.ToolUseID != "" && msg.SubagentType != "" {
		if callbacks != nil && callbacks.OnToolProgress != nil {
			callbacks.OnToolProgress(provider.ToolProgressUpdate{
				ID:     msg.ToolUseID,
				Name:   "Agent",
				Status: "running",
				Role:   msg.SubagentType,
				Model:  subagentModelForRole(msg.SubagentType),
			})
		}
	}

	if (msg.Type == "assistant" || msg.Type == "user") && msg.Message != nil {
		for _, blk := range msg.Message.Content {
			switch blk.Type {
			case "tool_use":
				input := provider.AsRecord(blk.Input)
				query, _ := input["query"].(string)
				if query == "" {
					query, _ = input["pattern"].(string)
				}
				role := ""
				if blk.Name == "Agent" || blk.Name == "Task" {
					if st, ok := input["subagent_type"].(string); ok {
						role = st
					}
				}
				if !nested && strings.HasPrefix(blk.Name, "Task") {
					if state.tasks == nil {
						state.tasks = NewClaudeTasks()
					}
					state.tasks.Start(blk.ID, blk.Name, input)
				}
				if blk.Name == "TodoWrite" && (!nested || !state.hasParentPlan) {
					if !nested {
						state.hasParentPlan = true
					}
					if callbacks != nil && callbacks.OnPlan != nil {
						callbacks.OnPlan(input["todos"])
					}
				}
				toolModel := ""
				if role != "" {
					toolModel = subagentModelForRole(role)
					if toolModel == "" {
						toolModel, _ = input["model"].(string)
					}
				}
				cmdStr, _ := input["command"].(string)
				pathStr, _ := input["file_path"].(string)
				if callbacks != nil && callbacks.OnToolProgress != nil {
					callbacks.OnToolProgress(provider.ToolProgressUpdate{
						ID:       blk.ID,
						Name:     blk.Name,
						Status:   "running",
						Role:     role,
						Model:    toolModel,
						Query:    query,
						Command:  cmdStr,
						Path:     pathStr,
						ParentID: msg.ParentToolUseID,
					})
				}
			case "tool_result":
				if !nested && msg.Type == "user" && state.tasks != nil {
					if plan, ok := state.tasks.Finish(blk.ToolUseID, blk.IsError, msg.ToolUseResult, blk.Content); ok {
						state.hasParentPlan = true
						if callbacks != nil && callbacks.OnPlan != nil {
							callbacks.OnPlan(taskStepsToAny(plan))
						}
					}
				}
				status := "completed"
				if blk.IsError {
					status = "failed"
				}
				output, _ := blk.Content.(string)
				if callbacks != nil && callbacks.OnToolProgress != nil {
					callbacks.OnToolProgress(provider.ToolProgressUpdate{
						ID:     blk.ToolUseID,
						Status: status,
						Output: output,
					})
				}
			}
		}
	}

	// Child text, reasoning, and partial JSON do not belong to the parent reply.
	if nested {
		return
	}

	if msg.Type == "assistant" {
		if msg.Error != "" {
			if state.errorText != "" {
				state.errorText += "\n"
			}
			state.errorText += msg.Error
		}
		if !state.emittedTextDelta {
			if text := assistantText(msg); text != "" {
				state.emittedVisibleOutput = true
				if onChunk != nil {
					onChunk(text)
				}
			}
		}
		return
	}

	if msg.Type == "rate_limit_event" {
		if callbacks != nil && callbacks.OnProviderUsage != nil && !s.isRawAPIKey(nil) {
			if snap := ClaudeRateLimits(msg.RateLimitInfo); snap != nil {
				callbacks.OnProviderUsage(*snap)
			}
		}
		return
	}

	if msg.Type == "result" {
		if msg.Usage != nil && callbacks != nil && callbacks.OnProviderUsage != nil {
			apiKey := s.isRawAPIKey(nil)
			authMode := "oauth"
			if apiKey {
				authMode = "api_key"
			}
			snap := provider.NewUsageSnapshot("claude-code", authMode)
			if msg.IsError {
				snap.Status = "unknown"
			} else {
				snap.Status = "healthy"
			}
			var cost any
			if apiKey {
				cost = s.turnCost(msg.TotalCostUSD, state)
			}
			snap.SessionUsage = provider.BuildSessionUsage(
				msg.Usage["input_tokens"],
				msg.Usage["output_tokens"],
				msg.Usage["cache_read_input_tokens"],
				cost,
			)
			callbacks.OnProviderUsage(provider.NormalizeUsage(snap))
		}
		if msg.Subtype == "success" && !msg.IsError && msg.HasStructuredOutput {
			state.emittedVisibleOutput = true
			if callbacks != nil && callbacks.OnStructuredOutput != nil {
				callbacks.OnStructuredOutput(msg.StructuredOutput)
			}
		}
		if usage := usageFromObject(msg.Usage, state.usage); usage != nil {
			state.usage = usage
			if callbacks != nil && callbacks.OnUsage != nil {
				callbacks.OnUsage(*usage)
			}
		}
		if msg.IsError {
			errPart := msg.Result
			if msg.HasErrors {
				errPart = strings.Join(msg.Errors, "\n")
			}
			if state.errorText != "" {
				state.errorText += "\n"
			}
			state.errorText += errPart
		} else if !state.emittedVisibleOutput && msg.Result != "" {
			state.emittedVisibleOutput = true
			if onChunk != nil {
				onChunk(msg.Result)
			}
		}
		return
	}

	if msg.Type == "stream_event" {
		s.handleStreamEvent(msg.Event, state, onChunk, callbacks)
	}
}

func (s *ClaudeStrategy) handleStreamEvent(
	rawEvent any,
	state *streamTurnState,
	onChunk func(chunk string),
	callbacks *provider.StreamingCallbacks,
) {
	ev, ok := rawEvent.(map[string]any)
	if !ok || ev == nil {
		return
	}
	evType, _ := ev["type"].(string)

	switch evType {
	case "message_start":
		if msgObj, okM := ev["message"].(map[string]any); okM {
			state.usage = usageFromObject(msgObj["usage"], state.usage)
		}
	case "message_delta":
		state.usage = usageFromObject(ev["usage"], state.usage)
	case "message_stop":
		if state.usage != nil && callbacks != nil && callbacks.OnUsage != nil {
			callbacks.OnUsage(*state.usage)
		}
	case "content_block_start":
		if blk, okB := ev["content_block"].(map[string]any); okB && blk["type"] == "tool_use" {
			name, _ := blk["name"].(string)
			state.currentToolBlock = &toolBlockState{name: name}
		}
	case "content_block_delta":
		delta, okD := ev["delta"].(map[string]any)
		if !okD || delta == nil {
			return
		}
		deltaType, _ := delta["type"].(string)
		switch deltaType {
		case "text_delta":
			text, _ := delta["text"].(string)
			if text != "" {
				if state.inThinking {
					if callbacks != nil && callbacks.OnReasoningEnd != nil {
						callbacks.OnReasoningEnd()
					}
					state.inThinking = false
				}
				state.emittedVisibleOutput = true
				state.emittedTextDelta = true
				if onChunk != nil {
					onChunk(text)
				}
			}
		case "thinking_delta":
			thinkingChunk, _ := delta["thinking"].(string)
			if thinkingChunk == "" {
				thinkingChunk, _ = delta["text"].(string)
			}
			if thinkingChunk != "" {
				if !state.inThinking {
					state.inThinking = true
					if callbacks != nil && callbacks.OnReasoningStart != nil {
						callbacks.OnReasoningStart()
					}
				}
				if callbacks != nil && callbacks.OnReasoningChunk != nil {
					callbacks.OnReasoningChunk(thinkingChunk)
				}
			}
		case "input_json_delta":
			if state.currentToolBlock != nil {
				partial, _ := delta["partial_json"].(string)
				state.currentToolBlock.inputStr.WriteString(partial)
			}
		}
	case "content_block_stop":
		if state.inThinking {
			if callbacks != nil && callbacks.OnReasoningEnd != nil {
				callbacks.OnReasoningEnd()
			}
			state.inThinking = false
			return
		}
		if state.currentToolBlock == nil {
			return
		}
		var input map[string]any
		rawJSON := strings.TrimSpace(state.currentToolBlock.inputStr.String())
		if rawJSON != "" {
			var parsed map[string]any
			if json.Unmarshal([]byte(rawJSON), &parsed) == nil {
				input = parsed
			}
		}
		event := provider.ToolUseToEvent(state.currentToolBlock.name, input)
		if callbacks != nil && callbacks.OnTool != nil {
			callbacks.OnTool(event)
		}
		state.currentToolBlock = nil
	}
}

func usageFromObject(raw any, fallback *types.TokenUsage) *types.TokenUsage {
	u, ok := raw.(map[string]any)
	if !ok || u == nil {
		return fallback
	}
	inTok := 0
	outTok := 0
	if fallback != nil {
		inTok = fallback.InputTokens
		outTok = fallback.OutputTokens
	}
	if v, okV := provider.NumericFloat(u["input_tokens"]); okV {
		inTok = int(v)
	} else if v, okV := provider.NumericFloat(u["inputTokens"]); okV {
		inTok = int(v)
	}
	if v, okV := provider.NumericFloat(u["output_tokens"]); okV {
		outTok = int(v)
	} else if v, okV := provider.NumericFloat(u["outputTokens"]); okV {
		outTok = int(v)
	}
	return &types.TokenUsage{
		InputTokens:  inTok,
		OutputTokens: outTok,
	}
}

func assistantText(msg SDKMessage) string {
	if msg.Type != "assistant" || msg.Message == nil {
		return ""
	}
	var b strings.Builder
	for _, blk := range msg.Message.Content {
		if blk.Type == "text" {
			b.WriteString(blk.Text)
		}
	}
	return b.String()
}

func (s *ClaudeStrategy) readSessionMarker(workspaceDir string) string {
	if s.DataDir == nil {
		return ""
	}
	if markerPath := s.getSessionMarkerPath(); markerPath != "" {
		if stored := readMarkerFile(markerPath); stored != "" {
			return stored
		}
	}
	if !s.usesWorkspaceMarker() {
		return ""
	}
	return readMarkerFile(filepath.Join(workspaceDir, sessionMarkerFile))
}

// usesWorkspaceMarker is false for all but the default conversation: the workspace is shared, so its marker is not theirs.
func (s *ClaudeStrategy) usesWorkspaceMarker() bool {
	stateDir := s.getClaudeStateDir()
	defaultDir := s.DataDir.GetDefaultConversationDataDir()
	return stateDir == "" || defaultDir == "" || stateDir == defaultDir
}

func (s *ClaudeStrategy) writeSessionMarker(workspaceDir, sessionID string) error {
	if s.DataDir == nil {
		return errors.New("no Claude session directory")
	}
	markerPath := s.getSessionMarkerPath()
	if markerPath == "" {
		markerPath = filepath.Join(workspaceDir, sessionMarkerFile)
	}
	return os.WriteFile(markerPath, []byte(sessionID), 0o600)
}

func (s *ClaudeStrategy) clearSessionMarker(workspaceDir string) error {
	if s.DataDir == nil {
		return nil
	}
	var err error
	if markerPath := s.getSessionMarkerPath(); markerPath != "" {
		err = provider.RemoveIfExists(markerPath)
	}
	if s.usesWorkspaceMarker() {
		err = errors.Join(err, provider.RemoveIfExists(filepath.Join(workspaceDir, sessionMarkerFile)))
	}
	return err
}

func (s *ClaudeStrategy) ClearSession() error {
	s.ConsumePendingMessages()
	return s.clearSessionMarker(s.GetWorkingDir())
}

func (s *ClaudeStrategy) getSessionMarkerPath() string {
	stateDir := s.getClaudeStateDir()
	if stateDir == "" {
		return ""
	}
	_ = os.MkdirAll(stateDir, 0o755)
	return filepath.Join(stateDir, sessionMarkerFile)
}

func readMarkerFile(p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// RetireConversation fences late SDK messages before a deleted conversation's
// data directory is removed or reused by its replacement.
func RetireConversation(id string) {
	recordsMu.Lock()
	record := globalRecords[id]
	delete(globalRecords, id)
	recordsMu.Unlock()
	closeRecordDirect(record)
}

func closeRecordDirect(record *claudeConversationRecord) {
	if record == nil {
		return
	}
	record.mu.Lock()
	if record.closed {
		record.mu.Unlock()
		return
	}
	record.closed = true
	if record.cancelStart != nil {
		record.cancelStart()
	}
	wire := record.wire
	record.mu.Unlock()

	if wire != nil {
		wire.Close()
	}
}

func (s *ClaudeStrategy) closeRecord(record *claudeConversationRecord) {
	if record == nil {
		return
	}
	closeRecordDirect(record)
	recordsMu.Lock()
	if globalRecords[record.recordKey] == record {
		delete(globalRecords, record.recordKey)
	}
	recordsMu.Unlock()
}

func (s *ClaudeStrategy) closeAllRecords() {
	recordsMu.Lock()
	recs := make([]*claudeConversationRecord, 0, len(globalRecords))
	for k, r := range globalRecords {
		recs = append(recs, r)
		delete(globalRecords, k)
	}
	recordsMu.Unlock()
	for _, r := range recs {
		closeRecordDirect(r)
	}
}

func (s *ClaudeStrategy) getPlaygroundDirs() []string {
	pg := playgroundDir()
	entries, err := os.ReadDir(pg)
	if err != nil {
		return nil
	}
	var dirs []string
	for _, entry := range entries {
		if entry.IsDir() {
			dirs = append(dirs, filepath.Join(pg, entry.Name()))
		}
	}
	return dirs
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
