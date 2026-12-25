package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/provider"
	"github.com/fibegg/fibe-agent-go/internal/types"
)

const (
	geminiAPIKeyEnv       = "GEMINI_API_KEY"
	authRequiredMessage   = "Authentication required. Please sign in with Google."
	geminiAuthTypeAPIKey  = "gemini-api-key"
	geminiAuthTypeOAuth   = "oauth-personal"
	geminiWorkspaceSubdir = "gemini_workspace"
	sessionMarkerFile     = ".gemini_session"
	geminiResumeLatest    = "latest"
)

var (
	geminiProviderArgsConfig = provider.ProviderArgsConfig{
		DefaultArgs: nil,
		BlockedArgs: []provider.ArgEntry{
			{Flag: "--yolo", Value: true},
			{Flag: "-p", Value: false},
			{Flag: "--prompt", Value: false},
			{Flag: "--prompt-interactive", Value: false},
			{Flag: "--output-format", Value: false},
			{Flag: "-o", Value: false},
			{Flag: "--resume", Value: false},
			{Flag: "-r", Value: false},
			{Flag: "--session-id", Value: false},
			{Flag: "--session-file", Value: false},
			{Flag: "--acp", Value: false},
			{Flag: "--experimental-acp", Value: false},
		},
	}

	visitURLRe       = regexp.MustCompile(`Please visit the following URL[^\n]*\n+\s*(https://\S+)`)
	bareAuthURLRe    = regexp.MustCompile(`https://accounts\.google\.com[^\s"'<>]+`)
	checkAuthURLRe   = regexp.MustCompile(`https://accounts\.google\.com[^\s"'>]+`)
	googleOAuthURLRe = regexp.MustCompile(`https://accounts\.google\.com/o/oauth2/[^\s"'<>]+`)
)

type geminiSessionFile struct {
	sessionID     string
	filePath      string
	lastUpdatedMs int64
	mtimeMs       int64
	content       string
}

type geminiCapturedSession struct {
	sessionID string
	output    string
}

func getGeminiHomeEnv() map[string]string {
	if strings.TrimSpace(os.Getenv("GEMINI_CLI_HOME")) != "" {
		return nil
	}
	sessionDir := os.Getenv("SESSION_DIR")
	if sessionDir == "" {
		return nil
	}
	return map[string]string{
		"GEMINI_CLI_HOME": filepath.Dir(sessionDir),
	}
}

func getGeminiProcessEnvMap(extra map[string]string, unsetKeys ...string) map[string]string {
	unset := make(map[string]bool, len(unsetKeys))
	for _, k := range unsetKeys {
		unset[k] = true
	}
	envMap := make(map[string]string)
	for k, v := range getGeminiHomeEnv() {
		envMap[k] = v
	}
	envMap["NO_BROWSER"] = "true"
	envMap["GEMINI_CLI_TRUST_WORKSPACE"] = "true"
	for _, kv := range os.Environ() {
		eq := strings.IndexByte(kv, '=')
		if eq <= 0 {
			continue
		}
		envMap[kv[:eq]] = kv[eq+1:]
	}
	for k, v := range extra {
		envMap[k] = v
	}
	for k := range unset {
		delete(envMap, k)
	}
	return envMap
}

func envMapToSlice(envMap map[string]string) []string {
	keys := make([]string, 0, len(envMap))
	for k := range envMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+envMap[k])
	}
	return out
}

func getGeminiProcessEnv(extra map[string]string) []string {
	return envMapToSlice(getGeminiProcessEnvMap(extra))
}

func getGeminiAuthProcessEnv() []string {
	return envMapToSlice(getGeminiProcessEnvMap(nil, "NO_BROWSER"))
}

// withoutJSONLines drops stream events, leaving the text the CLI printed itself.
func withoutJSONLines(output string) string {
	lines := strings.Split(output, "\n")
	text := lines[:0]
	for _, line := range lines {
		if !strings.HasPrefix(strings.TrimSpace(line), "{") {
			text = append(text, line)
		}
	}
	return strings.Join(text, "\n")
}

func getGeminiConfigDir() string {
	if sessionDir := os.Getenv("SESSION_DIR"); strings.TrimSpace(sessionDir) != "" {
		return sessionDir
	}
	if home := os.Getenv("GEMINI_CLI_HOME"); strings.TrimSpace(home) != "" {
		return filepath.Join(home, ".gemini")
	}
	home := os.Getenv("HOME")
	if home == "" {
		home = "/home/node"
	}
	return filepath.Join(home, ".gemini")
}

func getModelArgsList(model string) []string {
	if model == "" || model == "undefined" {
		return nil
	}
	return []string{"-m", model}
}

// BuildGeminiArgs builds Gemini CLI arguments, binding dash-prefixed prompts with `-p=<value>`.
func BuildGeminiArgs(effectivePrompt, model, sessionID string) []string {
	args := make([]string, 0, 8)
	args = append(args, getModelArgsList(model)...)
	if sessionID != "" {
		args = append(args, "--resume", sessionID)
	}
	args = append(args, "-p="+effectivePrompt, "--output-format", "stream-json")
	args = append(args, provider.BuildProviderArgs(geminiProviderArgsConfig)...)
	return args
}

// ParseGeminiStreamJSONLine returns assistant text from one Gemini stream-json line.
func ParseGeminiStreamJSONLine(line string) (string, bool) {
	if strings.TrimSpace(line) == "" {
		return "", false
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(line), &parsed); err != nil {
		return "", false
	}
	if parsed["type"] == "message" && parsed["role"] == "assistant" {
		if content, ok := parsed["content"].(string); ok {
			return content, true
		}
	}
	return "", false
}

// Strategy implements the Gemini CLI provider strategy matching gemini.strategy.ts.
type Strategy struct {
	provider.BaseCLI
	paths *provider.ConversationPaths

	mu              sync.Mutex
	apiToken        string
	activeAuthCmd   *exec.Cmd
	activeAuthStdin io.WriteCloser
	currentConn     provider.AuthConnection
}

var _ provider.Strategy = (*Strategy)(nil)

// New creates a new GeminiStrategy instance.
func New(useAPITokenMode bool, dataDir provider.ConversationDataDirProvider) *Strategy {
	cwd, _ := os.Getwd()
	return &Strategy{
		BaseCLI: provider.NewBaseCLI("GeminiStrategy", useAPITokenMode, dataDir),
		paths: provider.NewConversationPaths(provider.ConversationPathsOptions{
			ConversationDataDir:  dataDir,
			WorkspaceSubdir:      geminiWorkspaceSubdir,
			FallbackWorkspaceDir: filepath.Join(cwd, "playground"),
			SessionMarkerFile:    sessionMarkerFile,
		}),
	}
}

func (s *Strategy) GetWorkingDir() string {
	return s.paths.GetWorkspaceDir()
}

func (s *Strategy) PrepareWorkingDir() {
	s.paths.PrepareWorkspace()
}

func (s *Strategy) shouldReadLegacyWorkspaceMarker() bool {
	if s.DataDir == nil {
		return true
	}
	if s.DataDir.GetConversationID() == "default" {
		return true
	}
	defDir := s.DataDir.GetDefaultConversationDataDir()
	return defDir != "" && defDir == s.DataDir.GetConversationDataDir()
}

func (s *Strategy) readStoredSession() string {
	if stored := s.paths.ReadSessionMarker(); stored != "" {
		return stored
	}
	if s.shouldReadLegacyWorkspaceMarker() {
		if _, err := os.Stat(s.paths.GetLegacyWorkspaceMarkerPath()); err == nil {
			return geminiResumeLatest
		}
	}
	return ""
}

func (s *Strategy) writeStoredSession(sessionID string) {
	_ = s.paths.WriteSessionMarker(sessionID)
}

func (s *Strategy) clearStoredSession() {
	_ = s.paths.ClearSessionMarker()
}

func (s *Strategy) ClearSession() error {
	s.ConsumePendingMessages()
	return s.paths.ClearSessionMarker()
}

func (s *Strategy) getGeminiTmpDir() string {
	return filepath.Join(getGeminiConfigDir(), "tmp")
}

func normalizeProjectPath(p string) string {
	normalized, err := filepath.Abs(p)
	if err != nil {
		normalized = p
	}
	if resolved, err := filepath.EvalSymlinks(normalized); err == nil {
		normalized = resolved
	}
	if runtime.GOOS == "windows" {
		return strings.ToLower(normalized)
	}
	return normalized
}

func (s *Strategy) readProjectSessions(workspaceDir string) []geminiSessionFile {
	tmpDir := s.getGeminiTmpDir()
	projectEntries, err := os.ReadDir(tmpDir)
	if err != nil {
		return nil
	}
	expectedRoot := normalizeProjectPath(workspaceDir)
	var sessions []geminiSessionFile

	for _, entry := range projectEntries {
		if !entry.IsDir() {
			continue
		}
		projectDir := filepath.Join(tmpDir, entry.Name())
		ownerBytes, err := os.ReadFile(filepath.Join(projectDir, ".project_root"))
		if err != nil {
			continue
		}
		owner := strings.TrimSpace(string(ownerBytes))
		if owner == "" || normalizeProjectPath(owner) != expectedRoot {
			continue
		}

		chatsDir := filepath.Join(projectDir, "chats")
		chatFiles, err := os.ReadDir(chatsDir)
		if err != nil {
			continue
		}
		for _, file := range chatFiles {
			if file.IsDir() || !strings.HasPrefix(file.Name(), "session-") {
				continue
			}
			if !strings.HasSuffix(file.Name(), ".json") && !strings.HasSuffix(file.Name(), ".jsonl") {
				continue
			}
			if parsed := readGeminiSessionFile(filepath.Join(chatsDir, file.Name())); parsed != nil {
				sessions = append(sessions, *parsed)
			}
		}
	}
	return sessions
}

func readGeminiSessionFile(filePath string) *geminiSessionFile {
	raw, err := os.ReadFile(filePath)
	if err != nil {
		return nil
	}
	content := string(raw)
	header := parseGeminiSessionHeader(content)
	sessionID, _ := header["sessionId"].(string)
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil
	}
	info, err := os.Stat(filePath)
	if err != nil {
		return nil
	}
	mtimeMs := info.ModTime().UnixMilli()
	lastUpdatedMs := mtimeMs
	if lu, ok := header["lastUpdated"].(string); ok {
		if t, ok := parseTimestampMs(lu); ok {
			lastUpdatedMs = t
		}
	}
	return &geminiSessionFile{
		sessionID:     sessionID,
		filePath:      filePath,
		lastUpdatedMs: lastUpdatedMs,
		mtimeMs:       mtimeMs,
		content:       content,
	}
}

func parseTimestampMs(s string) (int64, bool) {
	s = strings.TrimSpace(s)
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UnixMilli(), true
		}
	}
	return 0, false
}

func parseGeminiSessionHeader(content string) map[string]any {
	trimmed := strings.TrimLeft(content, " \t\r\n")
	if trimmed == "" {
		return map[string]any{}
	}
	var parsed map[string]any
	if json.Unmarshal([]byte(trimmed), &parsed) == nil && parsed != nil {
		return parsed
	}
	firstLine := trimmed
	if idx := strings.IndexAny(trimmed, "\r\n"); idx >= 0 {
		firstLine = trimmed[:idx]
	}
	firstLine = strings.TrimSpace(firstLine)
	if firstLine == "" {
		return map[string]any{}
	}
	if json.Unmarshal([]byte(firstLine), &parsed) == nil && parsed != nil {
		return parsed
	}
	return map[string]any{}
}

func parseGeminiSessionRecords(content string) []map[string]any {
	var records []map[string]any
	pushRecord := func(v any) {
		if m, ok := v.(map[string]any); ok && m != nil {
			records = append(records, m)
		}
	}

	var parsed map[string]any
	if err := json.Unmarshal([]byte(content), &parsed); err == nil && parsed != nil {
		if msgs, ok := parsed["messages"].([]any); ok {
			for _, m := range msgs {
				pushRecord(m)
			}
		} else {
			pushRecord(parsed)
		}
		return records
	}

	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		var item any
		if json.Unmarshal([]byte(trimmed), &item) == nil {
			pushRecord(item)
		}
	}
	return records
}

func geminiSessionRecordText(record map[string]any) string {
	switch c := record["content"].(type) {
	case string:
		return c
	case []any:
		var b strings.Builder
		for _, part := range c {
			switch p := part.(type) {
			case string:
				b.WriteString(p)
			case map[string]any:
				if t, ok := p["text"].(string); ok {
					b.WriteString(t)
				}
			}
		}
		return b.String()
	}
	if t, ok := record["text"].(string); ok {
		return t
	}
	return ""
}

func isGeminiUserSessionRecord(record map[string]any) bool {
	return record["type"] == "user" || (record["type"] == "message" && record["role"] == "user")
}

func isGeminiAssistantSessionRecord(record map[string]any) bool {
	return record["type"] == "gemini" || (record["type"] == "message" && record["role"] == "assistant")
}

func sliceRunesMax(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

func extractGeminiSessionOutput(content, promptNeedle string) string {
	records := parseGeminiSessionRecords(content)
	trimmedNeedle := sliceRunesMax(strings.TrimSpace(promptNeedle), 512)

	if trimmedNeedle != "" {
		for i := len(records) - 1; i >= 0; i-- {
			rec := records[i]
			if !isGeminiUserSessionRecord(rec) {
				continue
			}
			text := geminiSessionRecordText(rec)
			if !strings.Contains(text, trimmedNeedle) {
				continue
			}
			var chunks []string
			for j := i + 1; j < len(records); j++ {
				respRec := records[j]
				if isGeminiUserSessionRecord(respRec) {
					break
				}
				if !isGeminiAssistantSessionRecord(respRec) {
					continue
				}
				if respText := geminiSessionRecordText(respRec); respText != "" {
					chunks = append(chunks, respText)
				}
			}
			return strings.TrimSpace(strings.Join(chunks, ""))
		}
	}

	for i := len(records) - 1; i >= 0; i-- {
		rec := records[i]
		if !isGeminiAssistantSessionRecord(rec) {
			continue
		}
		if out := strings.TrimSpace(geminiSessionRecordText(rec)); out != "" {
			return out
		}
	}
	return ""
}

func (s *Strategy) captureSessionAfterRun(workspaceDir string, knownSessionIDs map[string]bool, startedAtMs int64, promptNeedle string) *geminiCapturedSession {
	cutoffMs := startedAtMs - 5_000
	all := s.readProjectSessions(workspaceDir)
	var sessions []geminiSessionFile
	for _, sess := range all {
		if !knownSessionIDs[sess.sessionID] || sess.lastUpdatedMs >= cutoffMs || sess.mtimeMs >= cutoffMs {
			sessions = append(sessions, sess)
		}
	}
	if len(sessions) == 0 {
		return nil
	}
	sort.SliceStable(sessions, func(i, j int) bool {
		maxI := sessions[i].lastUpdatedMs
		if sessions[i].mtimeMs > maxI {
			maxI = sessions[i].mtimeMs
		}
		maxJ := sessions[j].lastUpdatedMs
		if sessions[j].mtimeMs > maxJ {
			maxJ = sessions[j].mtimeMs
		}
		return maxI > maxJ
	})

	trimmedNeedle := sliceRunesMax(strings.TrimSpace(promptNeedle), 512)
	if trimmedNeedle != "" {
		for _, sess := range sessions {
			if strings.Contains(sess.content, trimmedNeedle) {
				return &geminiCapturedSession{
					sessionID: sess.sessionID,
					output:    extractGeminiSessionOutput(sess.content, promptNeedle),
				}
			}
		}
	}
	newest := sessions[0]
	return &geminiCapturedSession{
		sessionID: newest.sessionID,
		output:    extractGeminiSessionOutput(newest.content, promptNeedle),
	}
}

// EnsureSettingsWithAuthType updates <geminiConfigDir>/settings.json with security.auth.selectedType while preserving all existing keys.
func (s *Strategy) EnsureSettingsWithAuthType(authType string) {
	configDir := getGeminiConfigDir()
	_ = os.MkdirAll(configDir, 0o755)
	settingsPath := filepath.Join(configDir, "settings.json")

	existing := make(map[string]any)
	if raw, err := os.ReadFile(settingsPath); err == nil {
		var parsed map[string]any
		if json.Unmarshal(raw, &parsed) == nil && parsed != nil {
			existing = parsed
		}
	}

	security := make(map[string]any)
	if secMap, ok := existing["security"].(map[string]any); ok && secMap != nil {
		for k, v := range secMap {
			security[k] = v
		}
	}
	auth := make(map[string]any)
	if authMap, ok := security["auth"].(map[string]any); ok && authMap != nil {
		for k, v := range authMap {
			auth[k] = v
		}
	}
	auth["selectedType"] = authType
	security["auth"] = auth
	existing["security"] = security

	if data, err := json.MarshalIndent(existing, "", "  "); err == nil {
		_ = os.WriteFile(settingsPath, data, 0o644)
	}
}

func (s *Strategy) EnsureSettings() {
	s.ensureRuntimeSettings()
}

func (s *Strategy) ensureRuntimeSettings() {
	if s.UseAPITokenMode {
		s.EnsureSettingsWithAuthType(geminiAuthTypeAPIKey)
	} else {
		s.EnsureSettingsWithAuthType(geminiAuthTypeOAuth)
	}
}

func (s *Strategy) getAPIToken() string {
	if envToken := strings.TrimSpace(os.Getenv(geminiAPIKeyEnv)); envToken != "" {
		return envToken
	}
	s.mu.Lock()
	tok := s.apiToken
	s.mu.Unlock()
	if tok != "" {
		return tok
	}
	raw, err := os.ReadFile(filepath.Join(getGeminiConfigDir(), "auth.json"))
	if err != nil {
		return ""
	}
	var parsed struct {
		APIKey string `json:"api_key"`
	}
	if json.Unmarshal(raw, &parsed) != nil {
		return ""
	}
	return strings.TrimSpace(parsed.APIKey)
}

func (s *Strategy) ExecuteAuth(conn provider.AuthConnection) {
	s.mu.Lock()
	s.currentConn = conn
	s.mu.Unlock()

	if s.UseAPITokenMode {
		s.ensureRuntimeSettings()
		if token := s.getAPIToken(); token != "" {
			if conn != nil {
				conn.SendAuthSuccess()
			}
		} else {
			if conn != nil {
				conn.SendAuthManualToken()
			}
		}
		return
	}

	s.ensureRuntimeSettings()
	cmd := exec.Command("gemini", "-p", "")
	cmd.Env = getGeminiAuthProcessEnv()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		s.finishAuthError(conn, err)
		return
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		s.finishAuthError(conn, err)
		return
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		s.finishAuthError(conn, err)
		return
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		s.finishAuthError(conn, err)
		return
	}

	s.mu.Lock()
	s.activeAuthCmd = cmd
	s.activeAuthStdin = stdin
	s.mu.Unlock()

	s.SetAuthCancel(func() {
		_ = stdin.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	})

	var stateMu sync.Mutex
	var outputBuf string
	authURLExtracted := false
	isCode42Expected := false
	consentAnswered := false

	handleData := func(chunk string) {
		stateMu.Lock()
		outputBuf += chunk
		buf := outputBuf
		if strings.Contains(buf, "No input provided via stdin") || strings.Contains(buf, "Loaded cached credentials") {
			isCode42Expected = true
		}
		needConsent := false
		if !consentAnswered && (strings.Contains(buf, "Do you want to continue") || strings.Contains(buf, "[Y/n]")) {
			consentAnswered = true
			needConsent = true
		}
		var urlToSend string
		if !authURLExtracted {
			if m := visitURLRe.FindStringSubmatch(buf); len(m) >= 2 {
				urlToSend = m[1]
			} else if m := bareAuthURLRe.FindString(buf); m != "" {
				urlToSend = m
			}
			if urlToSend != "" {
				authURLExtracted = true
			}
		}
		stateMu.Unlock()

		if needConsent {
			s.Log.Log("Gemini consent prompt detected: auto-answering Y")
			_, _ = stdin.Write([]byte("Y\n"))
		}
		if urlToSend != "" {
			s.mu.Lock()
			activeConn := s.currentConn
			s.mu.Unlock()
			if activeConn != nil {
				activeConn.SendAuthURLGenerated(urlToSend)
			}
		}
	}

	var wg sync.WaitGroup
	readPipe := func(r io.Reader) {
		defer wg.Done()
		buf := make([]byte, 4096)
		for {
			n, rErr := r.Read(buf)
			if n > 0 {
				handleData(string(buf[:n]))
			}
			if rErr != nil {
				return
			}
		}
	}
	wg.Add(2)
	go readPipe(stdout)
	go readPipe(stderr)

	go func() {
		wg.Wait()
		waitErr := cmd.Wait()
		code := 0
		if waitErr != nil {
			var exitErr *exec.ExitError
			if errors.As(waitErr, &exitErr) {
				code = exitErr.ExitCode()
			} else {
				code = -1
			}
		}
		s.Log.Log(fmt.Sprintf("Gemini Auth Process exited with code %d", code))

		stateMu.Lock()
		code42OK := isCode42Expected
		stateMu.Unlock()

		s.mu.Lock()
		activeConn := s.currentConn
		isSame := s.activeAuthCmd == cmd
		if isSame {
			s.activeAuthCmd = nil
			s.activeAuthStdin = nil
			s.currentConn = nil
		} else {
			activeConn = nil
		}
		s.mu.Unlock()
		if isSame {
			s.SetAuthCancel(nil)
		}

		if activeConn != nil {
			if code == 0 || (code == 42 && code42OK) {
				activeConn.SendAuthSuccess()
			} else {
				activeConn.SendAuthStatus("unauthenticated")
			}
		}
	}()
}

func (s *Strategy) finishAuthError(conn provider.AuthConnection, err error) {
	s.Log.Error("Gemini Auth Process error: " + err.Error())
	s.mu.Lock()
	activeConn := s.currentConn
	s.activeAuthCmd = nil
	s.activeAuthStdin = nil
	s.currentConn = nil
	s.mu.Unlock()
	s.SetAuthCancel(nil)

	if activeConn == nil {
		activeConn = conn
	}
	if activeConn != nil {
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			activeConn.SendError(
				"Gemini CLI not found. Install it with: npm install -g @google/gemini-cli\n" +
					"Alternatively, set AGENT_AUTH_MODE=api-token and provide your GEMINI_API_KEY.",
			)
			activeConn.SendAuthManualToken()
		} else {
			activeConn.SendAuthStatus("unauthenticated")
		}
	}
}

func (s *Strategy) SubmitAuthCode(code string) {
	trimmed := strings.TrimSpace(code)
	if s.UseAPITokenMode {
		s.mu.Lock()
		conn := s.currentConn
		if trimmed != "" {
			s.apiToken = trimmed
		}
		s.mu.Unlock()
		if trimmed != "" {
			s.ensureRuntimeSettings()
			data, _ := json.Marshal(map[string]string{"api_key": trimmed})
			_ = os.WriteFile(filepath.Join(getGeminiConfigDir(), "auth.json"), data, 0o600)
			if conn != nil {
				conn.SendAuthSuccess()
			}
		} else if conn != nil {
			conn.SendAuthStatus("unauthenticated")
		}
		return
	}

	s.mu.Lock()
	stdin := s.activeAuthStdin
	s.mu.Unlock()
	if stdin != nil {
		_, _ = stdin.Write([]byte(trimmed + "\n"))
	}
}

func (s *Strategy) CancelAuth() {
	s.mu.Lock()
	s.activeAuthCmd = nil
	s.activeAuthStdin = nil
	s.currentConn = nil
	s.mu.Unlock()
	s.BaseCLI.CancelAuth()
}

func (s *Strategy) ClearCredentials() {
	s.mu.Lock()
	s.apiToken = ""
	s.mu.Unlock()

	configDir := getGeminiConfigDir()
	for _, file := range []string{"auth.json", "oauth_creds.json", "credentials.json", ".credentials.json"} {
		_ = os.Remove(filepath.Join(configDir, file))
	}
	for _, dir := range []string{"Configure", "auth"} {
		_ = os.RemoveAll(filepath.Join(configDir, dir))
	}
}

func (s *Strategy) ExecuteLogout(conn provider.LogoutConnection) {
	s.CancelAuth()
	s.ClearCredentials()
	if conn != nil {
		conn.SendLogoutSuccess()
	}
}

func (s *Strategy) ProviderUsageCredentialFiles() []string {
	if strings.TrimSpace(os.Getenv(geminiAPIKeyEnv)) != "" {
		return []string{}
	}
	configDir := getGeminiConfigDir()
	return []string{
		filepath.Join(configDir, "auth.json"),
		filepath.Join(configDir, "oauth_creds.json"),
		filepath.Join(configDir, "credentials.json"),
		filepath.Join(configDir, ".credentials.json"),
	}
}

func (s *Strategy) RefreshProviderUsage(ctx context.Context, _ *types.ProviderUsageSnapshot, _ *provider.UsageRefreshContext) (*types.ProviderUsageSnapshot, error) {
	if strings.TrimSpace(os.Getenv(geminiAPIKeyEnv)) != "" || (s.UseAPITokenMode && s.getAPIToken() != "") {
		snap := provider.NewUsageSnapshot("gemini", "api_key")
		snap.Status = "healthy"
		return &snap, nil
	}
	raw, err := os.ReadFile(filepath.Join(getGeminiConfigDir(), "oauth_creds.json"))
	if err != nil {
		snap := GoogleQuotaUsage(nil, "gemini")
		return &snap, nil
	}
	var creds map[string]any
	if err := json.Unmarshal(raw, &creds); err != nil {
		snap := GoogleQuotaUsage(nil, "gemini")
		return &snap, nil
	}
	project := os.Getenv("GOOGLE_CLOUD_PROJECT")
	if project == "" {
		project = os.Getenv("GOOGLE_CLOUD_PROJECT_ID")
	}
	if project == "" {
		if p, ok := creds["project_id"].(string); ok {
			project = p
		}
	}
	snap := FetchGeminiQuota(ctx, creds, project)
	return &snap, nil
}

func (s *Strategy) CheckAuthStatus(ctx context.Context) (bool, error) {
	if s.UseAPITokenMode {
		s.ensureRuntimeSettings()
		return s.getAPIToken() != "", nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.ensureRuntimeSettings()

	checkCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	cmd := exec.CommandContext(checkCtx, "gemini", "-p", "")
	cmd.Env = getGeminiProcessEnv(nil)
	cmd.Stdin = nil
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return false, nil
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return false, nil
	}
	if err := cmd.Start(); err != nil {
		return false, ctx.Err()
	}

	var mu sync.Mutex
	var outputStr string
	isCode42Expected := false
	authRequired := false

	handleData := func(text string) {
		mu.Lock()
		outputStr += text
		if strings.Contains(text, "No input provided via stdin") || strings.Contains(text, "Loaded cached credentials") {
			isCode42Expected = true
		}
		if checkAuthURLRe.MatchString(outputStr) || strings.Contains(text, "Waiting for authentication") {
			authRequired = true
			mu.Unlock()
			cancel()
			return
		}
		mu.Unlock()
	}

	var wg sync.WaitGroup
	readPipe := func(r io.Reader) {
		defer wg.Done()
		buf := make([]byte, 4096)
		for {
			n, rErr := r.Read(buf)
			if n > 0 {
				handleData(string(buf[:n]))
			}
			if rErr != nil {
				return
			}
		}
	}
	wg.Add(2)
	go readPipe(stdout)
	go readPipe(stderr)
	wg.Wait()

	waitErr := cmd.Wait()
	mu.Lock()
	wasAuthReq := authRequired
	code42OK := isCode42Expected
	mu.Unlock()

	if wasAuthReq {
		return false, nil
	}
	if checkCtx.Err() != nil {
		return false, ctx.Err()
	}
	if waitErr == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) && exitErr.ExitCode() == 42 && code42OK {
		return true, nil
	}
	return false, nil
}

func (s *Strategy) GetModelArgs(model string) []string {
	return getModelArgsList(model)
}

func (s *Strategy) ListModels(_ context.Context) ([]string, error) {
	return []string{"pro", "flash", "flash-lite"}, nil
}

func (s *Strategy) HasNativeSessionSupport() bool {
	return s.readStoredSession() != ""
}

func (s *Strategy) SteerAgent(_ context.Context, message string, queueFallback bool, _ bool) (provider.SteerResult, error) {
	trimmed := strings.TrimSpace(message)
	if trimmed == "" {
		return provider.SteerQueued, nil
	}
	// Gemini has no in-flight steering boundary; queue this for the next prompt.
	if queueFallback {
		s.PushPendingSteer(trimmed)
	}
	return provider.SteerQueued, nil
}

func strField(m map[string]any, key string) string {
	if s, ok := m[key].(string); ok {
		return s
	}
	return ""
}

func intField(m map[string]any, key string) int {
	if f, ok := provider.NumericFloat(m[key]); ok {
		return int(f)
	}
	return 0
}

func (s *Strategy) ExecutePromptStreaming(
	ctx context.Context,
	prompt string,
	model string,
	onChunk func(chunk string),
	callbacks *provider.StreamingCallbacks,
	systemPrompt string,
	_ *provider.RuntimeOptions,
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.WasStreamInterrupted() {
		return provider.ErrInterrupted
	}
	s.ensureRuntimeSettings()
	workspaceDir := s.GetWorkingDir()
	s.PrepareWorkingDir()
	storedSessionID := s.readStoredSession()

	pendingMessages := s.ConsumePendingMessages()
	finalPrompt := prompt
	if pendingMessages != "" {
		finalPrompt = "[Operator Interruption]\n" + pendingMessages + "\n\n" + prompt
	}
	effectivePrompt := finalPrompt
	if systemPrompt != "" {
		effectivePrompt = systemPrompt + "\n" + finalPrompt
	}

	knownSessionIDs := make(map[string]bool)
	for _, sess := range s.readProjectSessions(workspaceDir) {
		knownSessionIDs[sess.sessionID] = true
	}
	startedAtMs := time.Now().UnixMilli()
	geminiArgs := BuildGeminiArgs(effectivePrompt, model, storedSessionID)

	envMap := getGeminiProcessEnvMap(s.GetProviderRuntimeEnv())
	if s.UseAPITokenMode {
		if token := s.getAPIToken(); token != "" {
			envMap[geminiAPIKeyEnv] = token
		}
	}
	hasAPIKey := strings.TrimSpace(envMap[geminiAPIKeyEnv]) != ""

	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	cmd := exec.CommandContext(streamCtx, "gemini", geminiArgs...)
	cmd.Dir = workspaceDir
	cmd.Env = envMapToSlice(envMap)
	cmd.Stdin = nil

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	s.SetStreamProcess(cmd, cancel)
	defer s.ClearStreamProcess(cmd)

	var mu sync.Mutex
	var errorResult strings.Builder
	var stdoutBuffer strings.Builder
	authURLEmitted := false
	hasEmittedOutput := false
	var lineCarryOver string
	var streamSessionID string
	var terminalStatus string

	// A reply or a tool result may quote a sign-in link. Only the CLI's own text
	// is read for one, never with an API key, and a saved Google sign-in takes
	// the CLI's full sign-in prompt to replace.
	_, credsErr := os.Stat(filepath.Join(getGeminiConfigDir(), "oauth_creds.json"))
	signedIn := credsErr == nil
	detectAndEmitAuthURL := func(output string) bool {
		if hasAPIKey {
			return false
		}
		mu.Lock()
		if authURLEmitted {
			mu.Unlock()
			return true
		}
		match := ""
		if !signedIn {
			match = googleOAuthURLRe.FindString(output)
		} else if prompt := visitURLRe.FindStringSubmatch(output); prompt != nil {
			match = googleOAuthURLRe.FindString(prompt[1])
		}
		if match == "" {
			mu.Unlock()
			return false
		}
		authURLEmitted = true
		mu.Unlock()
		if callbacks != nil && callbacks.OnAuthRequired != nil {
			callbacks.OnAuthRequired(match)
		}
		cancel()
		if cmd.Process != nil {
			_ = cmd.Process.Signal(syscall.SIGTERM)
		}
		return true
	}

	readStreamLine := func(line string) {
		if content, ok := ParseGeminiStreamJSONLine(line); ok {
			mu.Lock()
			hasEmittedOutput = true
			mu.Unlock()
			if onChunk != nil {
				onChunk(content)
			}
		}
		var event map[string]any
		if json.Unmarshal([]byte(line), &event) != nil || event == nil {
			return
		}
		evType := strField(event, "type")
		switch evType {
		case "init":
			if sid := strField(event, "session_id"); sid != "" {
				mu.Lock()
				streamSessionID = sid
				mu.Unlock()
			}
		case "tool_use":
			params := provider.AsRecord(event["parameters"])
			toolID := strField(event, "tool_id")
			toolName := strField(event, "tool_name")
			if toolName == "write_todos" && callbacks != nil && callbacks.OnPlan != nil {
				callbacks.OnPlan(params["todos"])
			}
			query := strField(params, "query")
			if query == "" {
				query = strField(params, "pattern")
			}
			cmdStr := strField(params, "command")
			pathStr := strField(params, "file_path")
			if pathStr == "" {
				pathStr = strField(params, "path")
			}
			detailsBytes, _ := json.Marshal(params)
			if callbacks != nil {
				if callbacks.OnToolProgress != nil {
					callbacks.OnToolProgress(provider.ToolProgressUpdate{
						ID:      toolID,
						Name:    toolName,
						Status:  "running",
						Query:   query,
						Command: cmdStr,
						Path:    pathStr,
					})
				}
				displayName := toolName
				if displayName == "" {
					displayName = "tool"
				}
				if callbacks.OnTool != nil {
					callbacks.OnTool(provider.ToolEvent{
						Kind:    "tool_call",
						Name:    displayName,
						Command: cmdStr,
						Path:    pathStr,
						Details: string(detailsBytes),
					})
				}
				if callbacks.OnStep != nil {
					callbacks.OnStep(provider.ThinkingStep{
						ID:        toolID,
						Title:     displayName,
						Status:    "processing",
						Timestamp: time.Now(),
					})
				}
			}
		case "tool_result":
			toolID := strField(event, "tool_id")
			errObj := provider.AsRecord(event["error"])
			errMsg := strField(errObj, "message")
			outStr := strField(event, "output")
			statusStr := strField(event, "status")
			progressStatus := "completed"
			if event["error"] != nil || statusStr == "error" || statusStr == "failed" {
				progressStatus = "failed"
			}
			outVal := outStr
			if errMsg != "" {
				outVal = errMsg
			}
			stepTitle := errMsg
			if stepTitle == "" {
				stepTitle = outStr
			}
			if stepTitle == "" {
				stepTitle = "Tool complete"
			}
			if callbacks != nil {
				if callbacks.OnToolProgress != nil {
					callbacks.OnToolProgress(provider.ToolProgressUpdate{
						ID:     toolID,
						Status: progressStatus,
						Output: outVal,
					})
				}
				if callbacks.OnStep != nil {
					callbacks.OnStep(provider.ThinkingStep{
						ID:        toolID,
						Title:     stepTitle,
						Status:    "complete",
						Timestamp: time.Now(),
					})
				}
			}
		case "error":
			if strField(event, "severity") == "error" {
				msg := strField(event, "message")
				if msg == "" {
					msg = "Gemini stream failed"
				}
				mu.Lock()
				errorResult.WriteString("\n" + msg)
				mu.Unlock()
			}
		case "result":
			st := strField(event, "status")
			errMsg := strField(provider.AsRecord(event["error"]), "message")
			mu.Lock()
			terminalStatus = st
			if errMsg != "" {
				errorResult.WriteString("\n" + errMsg)
			}
			mu.Unlock()

			counts, hasCounts := event["stats"].(map[string]any)
			if hasCounts && counts != nil && callbacks != nil && callbacks.OnUsage != nil {
				callbacks.OnUsage(types.TokenUsage{
					InputTokens:  intField(counts, "input_tokens"),
					OutputTokens: intField(counts, "output_tokens"),
				})
			}
			if callbacks != nil && callbacks.OnProviderUsage != nil {
				authMode := "oauth"
				if hasAPIKey {
					authMode = "api_key"
				}
				snap := provider.NewUsageSnapshot("gemini", authMode)
				if st == "success" {
					snap.Status = "healthy"
				} else {
					snap.Status = "unknown"
				}
				if hasCounts && counts != nil {
					snap.SessionUsage = provider.BuildSessionUsage(
						counts["input_tokens"],
						counts["output_tokens"],
						firstNonNil(counts["cached"], counts["cached_tokens"], counts["cached_input_tokens"]),
						nil,
					)
				}
				callbacks.OnProviderUsage(snap)
			}
		}
	}

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		buf := make([]byte, 4096)
		for {
			n, rErr := stdout.Read(buf)
			if n > 0 {
				raw := string(buf[:n])
				mu.Lock()
				stdoutBuffer.WriteString(raw)
				soFar := stdoutBuffer.String()
				mu.Unlock()

				if detectAndEmitAuthURL(withoutJSONLines(soFar)) {
					return
				}

				combined := lineCarryOver + raw
				lines := strings.Split(combined, "\n")
				lineCarryOver = lines[len(lines)-1]
				for _, l := range lines[:len(lines)-1] {
					readStreamLine(l)
				}
			}
			if rErr != nil {
				return
			}
		}
	}()

	go func() {
		defer wg.Done()
		buf := make([]byte, 4096)
		for {
			n, rErr := stderr.Read(buf)
			if n > 0 {
				text := string(buf[:n])
				mu.Lock()
				errorResult.WriteString(text)
				soFar := errorResult.String()
				mu.Unlock()
				if detectAndEmitAuthURL(soFar) {
					return
				}
			}
			if rErr != nil {
				return
			}
		}
	}()

	wg.Wait()
	waitErr := cmd.Wait()

	mu.Lock()
	wasAuthURL := authURLEmitted
	mu.Unlock()
	if wasAuthURL {
		return errors.New(authRequiredMessage)
	}

	if s.WasStreamInterrupted() || ctx.Err() != nil {
		return provider.ErrInterrupted
	}

	if strings.TrimSpace(lineCarryOver) != "" {
		readStreamLine(lineCarryOver)
	}

	exitCode := 0
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			return waitErr
		}
	}

	var capturedSession *geminiCapturedSession
	if exitCode == 0 {
		capturedSession = s.captureSessionAfterRun(workspaceDir, knownSessionIDs, startedAtMs, finalPrompt)
	}
	if exitCode == 0 && !hasEmittedOutput && capturedSession != nil && capturedSession.output != "" {
		hasEmittedOutput = true
		if onChunk != nil {
			onChunk(capturedSession.output)
		}
	}

	errText := errorResult.String()
	outText := stdoutBuffer.String()
	failedOrEmpty := exitCode != 0 || !hasEmittedOutput

	var parts []string
	if strings.TrimSpace(errText) != "" {
		parts = append(parts, errText)
	}
	if strings.TrimSpace(outText) != "" {
		parts = append(parts, outText)
	}
	combinedOutput := strings.Join(parts, "\n")

	if failedOrEmpty {
		if authErr := types.DetectProviderAuthFailure("Gemini", combinedOutput); authErr != nil {
			return authErr
		}
		if failure := types.DetectProviderFailure(combinedOutput); failure != nil {
			if failure.Kind == "model_not_found" {
				return errors.New("Invalid model specified. Please check the model name and try again.")
			}
			if failure.Kind == "quota" || failure.Kind == "rate_limit" {
				if callbacks != nil && callbacks.OnProviderUsage != nil {
					authMode := "oauth"
					if hasAPIKey {
						authMode = "api_key"
					}
					snap := provider.NewUsageSnapshot("gemini", authMode)
					snap.Status = "exhausted"
					qErr := "rate limit reached"
					if failure.Kind == "quota" {
						qErr = "quota exhausted"
					}
					snap.QuotaError = &qErr
					callbacks.OnProviderUsage(snap)
				}
				return errors.New("Provider quota or rate limit exhausted for Gemini. Please try again later or switch to a different model.")
			}
		}
	}

	if exitCode != 0 && s.MissingSessionError(errText) {
		s.clearStoredSession()
	}

	if exitCode == 0 && !hasEmittedOutput {
		s.clearStoredSession()
		return errors.New("Agent process completed successfully but returned no output. Session not saved to prevent corruption.")
	}

	if exitCode == 0 {
		if terminalStatus != "success" {
			if msg := strings.TrimSpace(errText); msg != "" {
				return errors.New(msg)
			}
			return errors.New("Gemini stream ended without a successful result.")
		}
		capturedSessionID := streamSessionID
		if capturedSessionID == "" {
			if storedSessionID != "" && storedSessionID != geminiResumeLatest {
				capturedSessionID = storedSessionID
			} else if capturedSession != nil {
				capturedSessionID = capturedSession.sessionID
			}
		}
		if capturedSessionID != "" {
			s.writeStoredSession(capturedSessionID)
		} else {
			s.Log.Warn("Gemini completed but no session UUID was found; next turn will use Fibe history injection.")
		}
		return nil
	}

	var errParts []string
	if trimmedErr := strings.TrimSpace(errText); trimmedErr != "" {
		errParts = append(errParts, "STDERR: "+trimmedErr)
	}
	errParts = append(errParts, fmt.Sprintf("Process exited with code %d", exitCode))
	return errors.New(strings.Join(errParts, "\n\n"))
}
