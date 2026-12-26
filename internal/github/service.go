package github

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/logger"
)

const (
	// RefreshInterval is the default 50-minute ceiling between scheduled token refreshes.
	RefreshInterval = 50 * time.Minute

	defaultRequestTimeout    = 30 * time.Second
	defaultRepoLookupTimeout = 10 * time.Second
	defaultFallbackRetry     = 60 * time.Second
	defaultMinRefresh        = 30 * time.Second
	defaultExpiryMargin      = 5 * time.Minute
	defaultInitialGrace      = 60 * time.Minute
	defaultGitOriginTimeout  = 5 * time.Second
)

var (
	singleConnIDRe = regexp.MustCompile(`^[1-9]\d*$`)
	multiConnIDRe  = regexp.MustCompile(`^-?[1-9]\d*$`)
)

// Config supplies Fibe API target and authentication headers to GithubTokenRefreshService.
type Config interface {
	GetFibeApiUrl() string
	GetFibeApiKey() string
	GetFibeOwnerProofHeaders() map[string]string
}

// PlaygroundRepo describes one repository linked into an Agent's Playground.
type PlaygroundRepo struct {
	Repository string
	RepoRoot   string
}

// RepoProvider lists repositories linked into the Agent's Playgrounds.
type RepoProvider interface {
	GetRepos(ctx context.Context) ([]PlaygroundRepo, error)
}

// Options configures optional dependencies and timing parameters for GithubTokenRefreshService.
type Options struct {
	Playgrounds       RepoProvider
	WriteMCPConfig    func()
	KillGithubMCP     func()
	HTTPClient        *http.Client
	Now               func() time.Time
	RequestTimeout    time.Duration
	RepoLookupTimeout time.Duration
	StoreRootDir      string
}

type installationState struct {
	id          string
	token       string
	account     string
	expiresAt   time.Time
	nextRefresh time.Duration
	timer       *time.Timer
	inFlight    *inFlightInstall
}

type inFlightInstall struct {
	done chan struct{}
}

type inFlightSingle struct {
	done  chan struct{}
	token string
}

// GithubTokenRefreshService periodically and on-demand exchanges GitHub installation
// tokens via Fibe API, maintains the 0600 GitCredentialStore and `gh` wrapper in
// multi-installation mode, updates MCP_CONFIG_JSON + provider MCP configs, and restarts
// github-mcp-server when the MCP token changes or is withdrawn.
type GithubTokenRefreshService struct {
	cfg               Config
	playgrounds       RepoProvider
	writeMCPConfig    func()
	killGithubMCP     func()
	httpClient        *http.Client
	now               func() time.Time
	requestTimeout    time.Duration
	repoLookupTimeout time.Duration
	storeRootDir      string
	log               *logger.Logger

	// Evaluated once at construction: an operator-supplied GH_TOKEN or GITHUB_TOKEN is never overridden.
	managesGhToken bool

	rootCtx    context.Context
	rootCancel context.CancelFunc

	storeInitMu        sync.Mutex
	publishMu          sync.Mutex
	mu                 sync.Mutex
	stopped            bool
	isInitialRefresh   bool
	timer              *time.Timer
	singleInFlight     *inFlightSingle
	nextRefresh        time.Duration
	expiresAt          time.Time
	installOrder       []string
	installations      map[string]*installationState
	store              *GitCredentialStore
	storeUnavailable   bool
	publishedMcpToken  string
	agentOrganizations []string
	clearPending       bool
}

// NewService constructs a GithubTokenRefreshService.
func NewService(cfg Config, opts ...Options) *GithubTokenRefreshService {
	var o Options
	if len(opts) > 0 {
		o = opts[0]
	}
	client := o.HTTPClient
	if client == nil {
		client = &http.Client{
			Transport: &http.Transport{
				MaxIdleConns:        4,
				MaxIdleConnsPerHost: 2,
				IdleConnTimeout:     30 * time.Second,
				DialContext: (&net.Dialer{
					Timeout:   15 * time.Second,
					KeepAlive: 30 * time.Second,
				}).DialContext,
			},
		}
	}
	nowFn := o.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	reqTimeout := o.RequestTimeout
	if reqTimeout <= 0 {
		reqTimeout = defaultRequestTimeout
	}
	repoTimeout := o.RepoLookupTimeout
	if repoTimeout <= 0 {
		repoTimeout = defaultRepoLookupTimeout
	}
	killFn := o.KillGithubMCP
	if killFn == nil {
		killFn = defaultKillGithubMCPServer
	}

	rootCtx, rootCancel := context.WithCancel(context.Background())

	return &GithubTokenRefreshService{
		cfg:               cfg,
		playgrounds:       o.Playgrounds,
		writeMCPConfig:    o.WriteMCPConfig,
		killGithubMCP:     killFn,
		httpClient:        client,
		now:               nowFn,
		requestTimeout:    reqTimeout,
		repoLookupTimeout: repoTimeout,
		storeRootDir:      o.StoreRootDir,
		log:               logger.New("GithubTokenRefreshService"),
		managesGhToken:    os.Getenv("GH_TOKEN") == "" && os.Getenv("GITHUB_TOKEN") == "",
		rootCtx:           rootCtx,
		rootCancel:        rootCancel,
		isInitialRefresh:  true,
		nextRefresh:       RefreshInterval,
		expiresAt:         nowFn().Add(defaultInitialGrace),
		installations:     make(map[string]*installationState),
	}
}

// Init runs the initial token refresh, clears the initial-refresh flag, and arms periodic timers.
func (s *GithubTokenRefreshService) Init(ctx context.Context) {
	s.RefreshToken(ctx)
	s.mu.Lock()
	s.isInitialRefresh = false
	s.scheduleRefreshLocked()
	s.mu.Unlock()
}

// Close aborts in-flight HTTP requests, stops all timers, and removes the temporary GitCredentialStore.
func (s *GithubTokenRefreshService) Close() {
	s.storeInitMu.Lock()
	defer s.storeInitMu.Unlock()
	s.mu.Lock()
	s.stopped = true
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	for _, inst := range s.installations {
		if inst.timer != nil {
			inst.timer.Stop()
			inst.timer = nil
		}
	}
	store := s.store
	s.store = nil
	s.mu.Unlock()

	s.rootCancel()
	if store != nil {
		_ = store.Remove()
	}
}

// Destroy is an alias for Close matching NestJS OnModuleDestroy.
func (s *GithubTokenRefreshService) Destroy() {
	s.Close()
}

// Store returns the active GitCredentialStore (non-nil in multi-installation mode once initialized).
func (s *GithubTokenRefreshService) Store() *GitCredentialStore {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.store
}

// NextRefreshDelay returns the currently scheduled single-installation refresh delay.
func (s *GithubTokenRefreshService) NextRefreshDelay() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nextRefresh
}

// InstallationNextRefreshDelays returns each tracked installation's next refresh delay.
func (s *GithubTokenRefreshService) InstallationNextRefreshDelays() map[string]time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]time.Duration, len(s.installations))
	for id, inst := range s.installations {
		out[id] = inst.nextRefresh
	}
	return out
}

// RefreshToken fetches GitHub installation token(s) and updates MCP/Git/gh consumers.
// Returns the refreshed (or primary) token, or "" when unavailable.
func (s *GithubTokenRefreshService) RefreshToken(ctx context.Context) string {
	if s.isStopped() {
		return ""
	}
	ids := parseConnectionIDs(os.Getenv("FIBE_GITHUB_CONNECTION_IDS"))
	if len(ids) > 0 {
		return s.refreshInstallations(ctx, ids)
	}

	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return ""
	}
	if s.singleInFlight != nil {
		call := s.singleInFlight
		s.mu.Unlock()
		select {
		case <-call.done:
			return call.token
		case <-ctx.Done():
			return ""
		}
	}
	call := &inFlightSingle{done: make(chan struct{})}
	s.singleInFlight = call
	s.mu.Unlock()

	tok := s.fetchSingleToken(ctx)

	s.mu.Lock()
	call.token = tok
	if s.singleInFlight == call {
		s.singleInFlight = nil
	}
	close(call.done)
	s.mu.Unlock()
	return tok
}

func (s *GithubTokenRefreshService) fetchSingleToken(ctx context.Context) string {
	apiUrl := s.cfg.GetFibeApiUrl()
	apiKey := s.cfg.GetFibeApiKey()
	connectionID := os.Getenv("FIBE_GITHUB_CONNECTION_ID")

	if apiUrl == "" || apiKey == "" || !singleConnIDRe.MatchString(connectionID) {
		s.log.Debug("Fibe API config missing: skipping GitHub token refresh")
		return ""
	}

	ownerType := os.Getenv("FIBE_GITHUB_CONNECTION_OWNER")
	if ownerType != "" && ownerType != "Team" {
		s.clearToken()
		s.log.Warn("GitHub connection owner is invalid")
		return ""
	}
	endpoint := "installations"
	if ownerType == "Team" {
		endpoint = "team_git_installations"
	}
	targetURL := fmt.Sprintf("%s/api/%s/%s/token", apiUrl, endpoint, connectionID)

	s.mu.Lock()
	s.nextRefresh = defaultFallbackRetry
	s.mu.Unlock()

	statusCode, payload, err := s.requestToken(ctx, targetURL, apiKey)
	if s.isStopped() {
		return ""
	}
	if err != nil {
		if s.nowExpiredSingle() {
			s.clearToken()
		}
		s.log.Warn(fmt.Sprintf("GitHub token refresh error: %v", err))
		return ""
	}
	if statusCode < 200 || statusCode >= 300 {
		if isTerminalTokenStatus(statusCode) || s.nowExpiredSingle() {
			s.clearToken()
		}
		s.log.Warn(fmt.Sprintf("GitHub token refresh failed: %d", statusCode))
		return ""
	}
	if payload == nil || payload.Token == "" || !isValidLifetime(payload.ExpiresIn) {
		if !s.isStopped() && s.nowExpiredSingle() {
			s.clearToken()
		}
		s.log.Warn("GitHub token response missing valid token or expiry")
		return ""
	}
	if s.isStopped() {
		return ""
	}

	lifetimeDur := time.Duration(payload.ExpiresIn * float64(time.Second))
	nextDelay := clampRefreshDelay(lifetimeDur)

	s.mu.Lock()
	s.expiresAt = s.now().Add(lifetimeDur)
	s.nextRefresh = nextDelay
	isInitial := s.isInitialRefresh
	s.mu.Unlock()

	updateGithubTokenInMcpConfig(payload.Token)
	if s.writeMCPConfig != nil {
		s.writeMCPConfig()
	}
	if !isInitial {
		s.killGithubMCP()
	}

	s.log.Log(fmt.Sprintf("GitHub token refreshed (expires in %vs)", payload.ExpiresIn))
	return payload.Token
}

func (s *GithubTokenRefreshService) refreshInstallations(ctx context.Context, ids []string) string {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return ""
	}
	prev := s.installations
	nextMap := make(map[string]*installationState, len(ids))
	for _, id := range ids {
		if existing, ok := prev[id]; ok {
			nextMap[id] = existing
		} else {
			nextMap[id] = &installationState{
				id:          id,
				expiresAt:   s.now().Add(defaultInitialGrace),
				nextRefresh: RefreshInterval,
			}
		}
	}
	for id, old := range prev {
		if _, kept := nextMap[id]; !kept && old.timer != nil {
			old.timer.Stop()
			old.timer = nil
		}
	}
	s.installOrder = append([]string(nil), ids...)
	s.installations = nextMap
	list := make([]*installationState, 0, len(ids))
	for _, id := range ids {
		list = append(list, nextMap[id])
	}
	s.mu.Unlock()

	endpoint := s.installationEndpoint()
	if endpoint == "" {
		return ""
	}

	var wg sync.WaitGroup
	for _, inst := range list {
		wg.Add(1)
		go func(target *installationState) {
			defer wg.Done()
			s.refreshOneInstallation(ctx, target, endpoint)
		}(inst)
	}
	wg.Wait()

	if s.isStopped() {
		return ""
	}
	s.refreshAgentOrganizations(ctx)
	if s.isStopped() {
		return ""
	}
	s.publish()

	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.primaryLocked(); p != nil {
		return p.token
	}
	return ""
}

func (s *GithubTokenRefreshService) scheduleRefreshLocked() {
	if s.stopped {
		return
	}
	if len(s.installations) > 0 {
		for _, id := range s.installOrder {
			if inst := s.installations[id]; inst != nil {
				s.scheduleInstallationLocked(inst)
			}
		}
		return
	}
	if s.timer != nil {
		s.timer.Stop()
	}
	s.timer = time.AfterFunc(s.nextRefresh, func() {
		if s.isStopped() {
			return
		}
		s.RefreshToken(s.rootCtx)
		s.mu.Lock()
		s.scheduleRefreshLocked()
		s.mu.Unlock()
	})
}

func (s *GithubTokenRefreshService) scheduleInstallationLocked(inst *installationState) {
	if s.stopped {
		return
	}
	if inst.timer != nil {
		inst.timer.Stop()
	}
	inst.timer = time.AfterFunc(inst.nextRefresh, func() {
		s.mu.Lock()
		inst.timer = nil
		stopped := s.stopped
		s.mu.Unlock()
		if stopped {
			return
		}
		if endpoint := s.installationEndpoint(); endpoint != "" {
			s.refreshOneInstallation(s.rootCtx, inst, endpoint)
			s.refreshAgentOrganizations(s.rootCtx)
			if !s.isStopped() {
				s.publish()
			}
		}
		s.mu.Lock()
		if !s.stopped && s.installations[inst.id] == inst {
			s.scheduleInstallationLocked(inst)
		}
		s.mu.Unlock()
	})
}

func (s *GithubTokenRefreshService) installationEndpoint() string {
	if s.isStopped() {
		return ""
	}
	apiUrl := s.cfg.GetFibeApiUrl()
	apiKey := s.cfg.GetFibeApiKey()
	if apiUrl == "" || apiKey == "" {
		s.log.Debug("Fibe API config missing: skipping GitHub token refresh")
		return ""
	}
	ownerType := os.Getenv("FIBE_GITHUB_CONNECTION_OWNER")
	if ownerType != "" && ownerType != "Team" {
		s.mu.Lock()
		for _, inst := range s.installations {
			inst.token = ""
		}
		s.clearPending = true
		s.mu.Unlock()
		s.publish()
		s.log.Warn("GitHub connection owner is invalid")
		return ""
	}
	s.prepareGitCredentials()
	if ownerType == "Team" {
		return "team_git_installations"
	}
	return "installations"
}

func (s *GithubTokenRefreshService) refreshOneInstallation(ctx context.Context, inst *installationState, endpoint string) {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	if inst.inFlight != nil {
		call := inst.inFlight
		s.mu.Unlock()
		select {
		case <-call.done:
		case <-ctx.Done():
		}
		return
	}
	call := &inFlightInstall{done: make(chan struct{})}
	inst.inFlight = call
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		if inst.inFlight == call {
			inst.inFlight = nil
		}
		close(call.done)
		s.mu.Unlock()
	}()

	s.fetchInstallation(ctx, inst, endpoint)
}

func (s *GithubTokenRefreshService) fetchInstallation(ctx context.Context, inst *installationState, endpoint string) {
	apiUrl := s.cfg.GetFibeApiUrl()
	apiKey := s.cfg.GetFibeApiKey()
	targetURL := fmt.Sprintf("%s/api/%s/%s/token", apiUrl, endpoint, inst.id)

	expire := func() {
		s.mu.Lock()
		inst.token = ""
		s.clearPending = true
		s.mu.Unlock()
	}
	isExpired := func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return !s.now().Before(inst.expiresAt)
	}

	s.mu.Lock()
	inst.nextRefresh = defaultFallbackRetry
	s.mu.Unlock()

	statusCode, payload, err := s.requestToken(ctx, targetURL, apiKey)
	if s.isStopped() {
		return
	}
	if err != nil {
		if isExpired() {
			expire()
		}
		s.log.Warn(fmt.Sprintf("GitHub token refresh error for installation %s: %v", inst.id, err))
		return
	}
	if statusCode < 200 || statusCode >= 300 {
		if isTerminalTokenStatus(statusCode) || isExpired() {
			expire()
		}
		s.log.Warn(fmt.Sprintf("GitHub token refresh failed for installation %s: %d", inst.id, statusCode))
		return
	}
	if payload == nil || payload.Token == "" || !isValidLifetime(payload.ExpiresIn) {
		if !s.isStopped() && isExpired() {
			expire()
		}
		s.log.Warn(fmt.Sprintf("GitHub token response for installation %s missing valid token or expiry", inst.id))
		return
	}
	if s.isStopped() {
		return
	}

	lifetimeDur := time.Duration(payload.ExpiresIn * float64(time.Second))
	nextDelay := clampRefreshDelay(lifetimeDur)
	acct := GithubAccount(payload.Account)

	s.mu.Lock()
	inst.token = payload.Token
	if acct != "" {
		inst.account = acct
	}
	inst.expiresAt = s.now().Add(lifetimeDur)
	inst.nextRefresh = nextDelay
	s.mu.Unlock()

	s.log.Log(fmt.Sprintf("GitHub token refreshed for installation %s (expires in %vs)", inst.id, payload.ExpiresIn))
}

type tokenAPIResponse struct {
	Token     string
	ExpiresIn float64
	Account   string
}

func parseTokenAPIResponse(body []byte) *tokenAPIResponse {
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil || raw == nil {
		return nil
	}
	tok, _ := raw["token"].(string)
	exp, hasExp := raw["expires_in"].(float64)
	if !hasExp {
		exp = 0
	}
	acct, _ := raw["account"].(string)
	return &tokenAPIResponse{
		Token:     tok,
		ExpiresIn: exp,
		Account:   acct,
	}
}

func (s *GithubTokenRefreshService) requestToken(ctx context.Context, targetURL, apiKey string) (int, *tokenAPIResponse, error) {
	reqCtx, cancel := context.WithTimeout(s.rootCtx, s.requestTimeout)
	defer cancel()
	if ctx != nil {
		stop := context.AfterFunc(ctx, cancel)
		defer stop()
	}

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, targetURL, nil)
	if err != nil {
		return 0, nil, err
	}
	for k, v := range s.cfg.GetFibeOwnerProofHeaders() {
		req.Header.Set(k, v)
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return resp.StatusCode, nil, nil
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, parseTokenAPIResponse(body), nil
}

func (s *GithubTokenRefreshService) primaryLocked() *installationState {
	for _, id := range s.installOrder {
		if inst := s.installations[id]; inst != nil && inst.token != "" {
			return inst
		}
	}
	return nil
}

func (s *GithubTokenRefreshService) mcpTokenLocked() string {
	for _, org := range s.agentOrganizations {
		for _, id := range s.installOrder {
			inst := s.installations[id]
			if inst != nil && inst.token != "" && strings.ToLower(inst.account) == org {
				return inst.token
			}
		}
	}
	if p := s.primaryLocked(); p != nil {
		return p.token
	}
	return ""
}

func (s *GithubTokenRefreshService) refreshAgentOrganizations(ctx context.Context) {
	if s.playgrounds == nil {
		return
	}
	lookupCtx, cancel := context.WithTimeout(s.rootCtx, s.repoLookupTimeout)
	defer cancel()
	if ctx != nil {
		stop := context.AfterFunc(ctx, cancel)
		defer stop()
	}
	repos, err := s.playgrounds.GetRepos(lookupCtx)
	if err != nil {
		// Keep previous agentOrganizations on failure.
		return
	}
	seen := make(map[string]struct{}, len(repos))
	found := make([]string, 0, len(repos))
	for _, repo := range repos {
		org := GithubOrganization(repo.Repository)
		if org == "" && repo.RepoRoot != "" {
			org = originOrganization(lookupCtx, repo.RepoRoot)
		}
		if org != "" {
			if _, exists := seen[org]; !exists {
				seen[org] = struct{}{}
				found = append(found, org)
			}
		}
	}
	s.mu.Lock()
	s.agentOrganizations = found
	s.mu.Unlock()
}

func originOrganization(parentCtx context.Context, repoRoot string) string {
	ctx, cancel := context.WithTimeout(parentCtx, defaultGitOriginTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", repoRoot, "remote", "get-url", "origin")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return GithubOrganization(string(out))
}

func (s *GithubTokenRefreshService) publish() {
	// Serialize the snapshot together with its file, environment and MCP
	// publication. A late writer must never restore an older installation.
	s.publishMu.Lock()
	defer s.publishMu.Unlock()
	s.mu.Lock()
	primary := ""
	if p := s.primaryLocked(); p != nil {
		primary = p.token
	}
	mcp := s.mcpTokenLocked()
	shouldClear := mcp == "" && s.clearPending
	s.clearPending = false

	creds := make([]InstallationCredential, 0, len(s.installOrder))
	for _, id := range s.installOrder {
		if inst := s.installations[id]; inst != nil && inst.token != "" {
			creds = append(creds, InstallationCredential{
				Account: inst.account,
				Token:   inst.token,
			})
		}
	}
	store := s.store
	managesGh := s.managesGhToken
	mcpChanged := mcp != s.publishedMcpToken || shouldClear
	if mcpChanged {
		s.publishedMcpToken = mcp
	}
	isInitial := s.isInitialRefresh
	s.mu.Unlock()

	if store != nil {
		_ = store.Write(creds)
	}
	if managesGh {
		if primary != "" {
			_ = os.Setenv("GH_TOKEN", primary)
		} else {
			_ = os.Unsetenv("GH_TOKEN")
		}
	}
	if !mcpChanged {
		return
	}
	updateGithubTokenInMcpConfig(mcp)
	if s.writeMCPConfig != nil {
		s.writeMCPConfig()
	}
	if !isInitial || mcp == "" {
		s.killGithubMCP()
	}
}

func (s *GithubTokenRefreshService) prepareGitCredentials() {
	// Installation workers share one temporary store and process-wide
	// helper configuration. Serialize creation, publication and teardown.
	s.storeInitMu.Lock()
	defer s.storeInitMu.Unlock()
	s.mu.Lock()
	if s.stopped || s.store != nil || s.storeUnavailable {
		s.mu.Unlock()
		return
	}
	managesGh := s.managesGhToken
	rootDir := s.storeRootDir
	s.mu.Unlock()

	store, err := NewGitCredentialStore(rootDir)
	if err != nil {
		s.mu.Lock()
		s.storeUnavailable = true
		s.mu.Unlock()
		s.log.Warn(fmt.Sprintf("Git credential helper unavailable: %v", err))
		return
	}

	if managesGh {
		pathEnv := os.Getenv("PATH")
		if wrapperDir, wErr := store.InstallGHWrapper(pathEnv); wErr == nil && wrapperDir != "" {
			_ = os.Setenv(GHWrapperDirEnv, wrapperDir)
			_ = os.Setenv("PATH", WithGHWrapper(pathEnv, wrapperDir))
		}
	}

	if !ConfigureGitCredentialHelper(store.Helper()) {
		s.log.Warn("GIT_CONFIG_COUNT is malformed: Git keeps its own credentials")
	}

	s.mu.Lock()
	s.store = store
	s.mu.Unlock()
}

func (s *GithubTokenRefreshService) clearToken() {
	updateGithubTokenInMcpConfig("")
	if s.writeMCPConfig != nil {
		s.writeMCPConfig()
	}
	s.killGithubMCP()
}

func (s *GithubTokenRefreshService) nowExpiredSingle() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.now().Before(s.expiresAt)
}

func (s *GithubTokenRefreshService) isStopped() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopped
}

func parseConnectionIDs(raw string) []string {
	if raw == "" {
		return nil
	}
	seen := make(map[string]struct{})
	var ids []string
	for _, part := range strings.Split(raw, ",") {
		id := strings.TrimSpace(part)
		if !multiConnIDRe.MatchString(id) {
			continue
		}
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	return ids
}

func isTerminalTokenStatus(status int) bool {
	return status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusNotFound
}

func isValidLifetime(seconds float64) bool {
	return !math.IsNaN(seconds) && !math.IsInf(seconds, 0) && seconds > 0
}

func clampRefreshDelay(lifetime time.Duration) time.Duration {
	delay := lifetime - defaultExpiryMargin
	if delay > RefreshInterval {
		delay = RefreshInterval
	}
	if delay < defaultMinRefresh {
		delay = defaultMinRefresh
	}
	return delay
}

// updateGithubTokenInMcpConfig patches MCP_CONFIG_JSON env var with the latest token,
// preserving other servers and existing github command/args/env fields.
func updateGithubTokenInMcpConfig(token string) {
	raw := os.Getenv("MCP_CONFIG_JSON")
	cfg := make(map[string]any)
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil || cfg == nil {
			cfg = make(map[string]any)
		}
	}

	servers, ok := cfg["mcpServers"].(map[string]any)
	if !ok || servers == nil {
		servers = make(map[string]any)
	}

	githubEntry := make(map[string]any)
	if existing, ok := servers["github"].(map[string]any); ok && existing != nil {
		for k, v := range existing {
			githubEntry[k] = v
		}
	} else {
		githubEntry["command"] = "mcp-github"
	}

	envMap := make(map[string]any)
	if existingEnv, ok := githubEntry["env"].(map[string]any); ok && existingEnv != nil {
		for k, v := range existingEnv {
			envMap[k] = v
		}
	}
	envMap["GITHUB_PERSONAL_ACCESS_TOKEN"] = token
	githubEntry["env"] = envMap

	servers["github"] = githubEntry
	cfg["mcpServers"] = servers

	if encoded, err := json.Marshal(cfg); err == nil {
		_ = os.Setenv("MCP_CONFIG_JSON", string(encoded))
	}
}

func defaultKillGithubMCPServer() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "pkill", "-f", "^/usr/local/bin/github-mcp-server stdio")
	_ = cmd.Run()
}
