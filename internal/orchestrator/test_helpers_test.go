package orchestrator

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/checkpoints"
	"github.com/fibegg/fibe-agent-go/internal/config"
	"github.com/fibegg/fibe-agent-go/internal/conversation"
	"github.com/fibegg/fibe-agent-go/internal/fibesync"
	"github.com/fibegg/fibe-agent-go/internal/mcp"
	"github.com/fibegg/fibe-agent-go/internal/playgrounds"
	"github.com/fibegg/fibe-agent-go/internal/provider"
	"github.com/fibegg/fibe-agent-go/internal/types"
	"github.com/fibegg/fibe-agent-go/internal/uploads"
	"github.com/fibegg/fibe-agent-go/internal/usage"
)

type fakeExecuteCall struct {
	Prompt       string
	Model        string
	SystemPrompt string
	Options      *provider.RuntimeOptions
}

type fakeSteerCall struct {
	Text             string
	QueueFallback    bool
	IdentifiedCaller bool
}

type fakeStrategy struct {
	mu sync.Mutex

	workingDir             string
	models                 []string
	hasNativeSession       bool
	supportsStructured     bool
	supportsSteer          bool
	supportsImmediateSteer bool
	supportsSteerContent   bool
	sessionReady           bool
	supportsFork           bool
	supportsCompact        bool

	authenticated bool

	checkAuthFn      func(ctx context.Context) (bool, error)
	executeAuthFn    func(conn provider.AuthConnection)
	submitAuthCodeFn func(code string)
	cancelAuthFn     func()
	executeLogoutFn  func(conn provider.LogoutConnection)
	executeFn        func(ctx context.Context, prompt, model string, onChunk func(string), cb *provider.StreamingCallbacks, systemPrompt string, opts *provider.RuntimeOptions) error
	steerFn          func(ctx context.Context, text string, queueFallback, reportUnknown bool) (provider.SteerResult, error)
	interruptFn      func()
	forkFn           func(ctx context.Context, model string) (string, error)
	compactFn        func(ctx context.Context, model string) error
	clearSessionFn   func() error
	turnStartFn      func()
	listModelsFn     func(ctx context.Context) ([]string, error)

	executeCalls   []fakeExecuteCall
	steerCalls     []fakeSteerCall
	interruptCount int
	interrupted    bool
	cancelCount    int
	logoutCount    int
	clearCredCount int
	adoptedIDs     []string
	discardedIDs   []string
	adoptErr       error
	forkCalls      int
	compactCount   int
}

func newFakeStrategy() *fakeStrategy {
	return &fakeStrategy{
		workingDir:             "/tmp",
		models:                 []string{"fake-model-1", "fake-model-2"},
		hasNativeSession:       true,
		supportsStructured:     true,
		supportsSteer:          true,
		supportsImmediateSteer: true,
		supportsSteerContent:   true,
		sessionReady:           true,
		supportsFork:           true,
		supportsCompact:        true,
		authenticated:          true,
	}
}

func (f *fakeStrategy) ProviderUsageCredentialFiles() []string { return nil }

func (f *fakeStrategy) RefreshProviderUsage(_ context.Context, cached *types.ProviderUsageSnapshot, _ *provider.UsageRefreshContext) (*types.ProviderUsageSnapshot, error) {
	return cached, nil
}

func (f *fakeStrategy) EnsureSettings()    {}
func (f *fakeStrategy) PrepareWorkingDir() {}

func (f *fakeStrategy) CheckAuthStatus(ctx context.Context) (bool, error) {
	f.mu.Lock()
	fn := f.checkAuthFn
	authed := f.authenticated
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx)
	}
	return authed, nil
}

func (f *fakeStrategy) ExecuteAuth(conn provider.AuthConnection) {
	f.mu.Lock()
	fn := f.executeAuthFn
	f.mu.Unlock()
	if fn != nil {
		fn(conn)
		return
	}
	conn.SendAuthURLGenerated("https://auth.example.test/login")
	conn.SendAuthSuccess()
}

func (f *fakeStrategy) SubmitAuthCode(code string) {
	f.mu.Lock()
	fn := f.submitAuthCodeFn
	f.mu.Unlock()
	if fn != nil {
		fn(code)
	}
}

func (f *fakeStrategy) CancelAuth() {
	f.mu.Lock()
	f.cancelCount++
	fn := f.cancelAuthFn
	f.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func (f *fakeStrategy) ClearCredentials() {
	f.mu.Lock()
	f.clearCredCount++
	f.authenticated = false
	f.mu.Unlock()
}

func (f *fakeStrategy) ExecuteLogout(conn provider.LogoutConnection) {
	f.mu.Lock()
	f.logoutCount++
	f.authenticated = false
	fn := f.executeLogoutFn
	f.mu.Unlock()
	if fn != nil {
		fn(conn)
		return
	}
	conn.SendLogoutOutput("logged out")
	conn.SendLogoutSuccess()
}

func (f *fakeStrategy) GetModelArgs(model string) []string {
	if model == "" {
		return nil
	}
	return []string{"--model", model}
}

func (f *fakeStrategy) ListModels(ctx context.Context) ([]string, error) {
	f.mu.Lock()
	fn := f.listModelsFn
	models := append([]string(nil), f.models...)
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx)
	}
	return models, nil
}

func (f *fakeStrategy) ExecutePromptStreaming(
	ctx context.Context,
	prompt string,
	model string,
	onChunk func(string),
	callbacks *provider.StreamingCallbacks,
	systemPrompt string,
	opts *provider.RuntimeOptions,
) error {
	f.mu.Lock()
	f.executeCalls = append(f.executeCalls, fakeExecuteCall{
		Prompt:       prompt,
		Model:        model,
		SystemPrompt: systemPrompt,
		Options:      opts,
	})
	fn := f.executeFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, prompt, model, onChunk, callbacks, systemPrompt, opts)
	}
	if onChunk != nil {
		onChunk("fake reply")
	}
	return nil
}

func (f *fakeStrategy) InterruptAgent() {
	f.mu.Lock()
	f.interruptCount++
	f.interrupted = true
	fn := f.interruptFn
	f.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func (f *fakeStrategy) ResetStreamInterrupted() {
	f.mu.Lock()
	f.interrupted = false
	f.mu.Unlock()
}

func (f *fakeStrategy) SteerAgent(ctx context.Context, text string, queueFallback, reportUnknown bool) (provider.SteerResult, error) {
	f.mu.Lock()
	f.steerCalls = append(f.steerCalls, fakeSteerCall{
		Text:             text,
		QueueFallback:    queueFallback,
		IdentifiedCaller: reportUnknown,
	})
	fn := f.steerFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, text, queueFallback, reportUnknown)
	}
	return provider.SteerHandled, nil
}

func (f *fakeStrategy) SupportsSteer() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.supportsSteer
}

func (f *fakeStrategy) SupportsImmediateSteer() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.supportsImmediateSteer
}

func (f *fakeStrategy) SupportsSteerContent() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.supportsSteerContent
}

func (f *fakeStrategy) SupportsStructuredOutput() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.supportsStructured
}

// HasNativeSessionSupport is asked while a turn starts, before the provider gets the message.
func (f *fakeStrategy) HasNativeSessionSupport() bool {
	f.mu.Lock()
	hasNativeSession, fn := f.hasNativeSession, f.turnStartFn
	f.mu.Unlock()
	if fn != nil {
		fn()
	}
	return hasNativeSession
}

func (f *fakeStrategy) GetWorkingDir() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.workingDir
}

func (f *fakeStrategy) SessionReady() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sessionReady
}

func (f *fakeStrategy) SupportsSessionFork() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.supportsFork
}

func (f *fakeStrategy) SupportsSessionCompact() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.supportsCompact
}

func (f *fakeStrategy) ForkSession(ctx context.Context, model string) (string, error) {
	f.mu.Lock()
	f.forkCalls++
	fn := f.forkFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, model)
	}
	return "forked-session-id", nil
}

func (f *fakeStrategy) AdoptSession(id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.adoptedIDs = append(f.adoptedIDs, id)
	return f.adoptErr
}

func (f *fakeStrategy) DiscardFork(id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.discardedIDs = append(f.discardedIDs, id)
	return nil
}

func (f *fakeStrategy) ClearSession() error {
	f.mu.Lock()
	fn := f.clearSessionFn
	f.hasNativeSession = false
	f.mu.Unlock()
	if fn != nil {
		return fn()
	}
	return nil
}

func (f *fakeStrategy) CompactSession(ctx context.Context, model string) error {
	f.mu.Lock()
	f.compactCount++
	fn := f.compactFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, model)
	}
	return nil
}

func (f *fakeStrategy) getExecuteCalls() []fakeExecuteCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]fakeExecuteCall, len(f.executeCalls))
	copy(out, f.executeCalls)
	return out
}

func (f *fakeStrategy) getSteerCalls() []fakeSteerCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]fakeSteerCall, len(f.steerCalls))
	copy(out, f.steerCalls)
	return out
}

type stopRuntimeCall struct {
	ConversationID string
	Removed        bool
}

type fakeStrategyRegistry struct {
	mu            sync.Mutex
	defaultStrat  *fakeStrategy
	perConv       map[string]*fakeStrategy
	errForConv    map[string]error
	stopCalls     []stopRuntimeCall
	shutdownCalls int
}

func newFakeStrategyRegistry(defaultStrat *fakeStrategy) *fakeStrategyRegistry {
	if defaultStrat == nil {
		defaultStrat = newFakeStrategy()
	}
	return &fakeStrategyRegistry{
		defaultStrat: defaultStrat,
		perConv:      make(map[string]*fakeStrategy),
		errForConv:   make(map[string]error),
	}
}

func (r *fakeStrategyRegistry) GetStrategy(conversationID string) (provider.Strategy, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err, ok := r.errForConv[conversationID]; ok {
		return nil, err
	}
	if s, ok := r.perConv[conversationID]; ok {
		return s, nil
	}
	return r.defaultStrat, nil
}

func (r *fakeStrategyRegistry) StopConversationRuntime(conversationID string, removed bool) {
	r.mu.Lock()
	r.stopCalls = append(r.stopCalls, stopRuntimeCall{ConversationID: conversationID, Removed: removed})
	r.mu.Unlock()
}

func (r *fakeStrategyRegistry) Shutdown() {
	r.mu.Lock()
	r.shutdownCalls++
	r.mu.Unlock()
}

type fakePlaygroundsReader struct {
	files   map[string]string
	folders map[string][]playgrounds.FileContentEntry
}

func (f *fakePlaygroundsReader) GetFileContent(_ context.Context, relPath string) (string, error) {
	if v, ok := f.files[relPath]; ok {
		return v, nil
	}
	return "", errors.New("not found")
}

func (f *fakePlaygroundsReader) GetFolderFileContents(_ context.Context, relPath string) ([]playgrounds.FileContentEntry, error) {
	if v, ok := f.folders[relPath]; ok {
		return v, nil
	}
	return nil, errors.New("not found")
}

type testHarness struct {
	t           *testing.T
	sessionDir  string
	workspace   string
	cfg         *config.ConfigService
	convMgr     *conversation.ConversationManager
	uploadsSvc  *uploads.UploadsService
	localMCP    *mcp.LocalMCPService
	usageSvc    *usage.ProviderUsageService
	checkpoints *checkpoints.FileCheckpointsService
	fibeSync    *fibesync.FibeSyncService
	strat       *fakeStrategy
	stratReg    *fakeStrategyRegistry
	orch        *Orchestrator
}

func newTestHarness(t *testing.T, configure ...func(*fakeStrategy)) *testHarness {
	t.Helper()
	return newTestHarnessIn(t, t.TempDir(), nil, configure...)
}

func newTestHarnessIn(t *testing.T, sessionDir string, beforeInit func(*Orchestrator), configure ...func(*fakeStrategy)) *testHarness {
	t.Helper()
	workspaceDir := t.TempDir()

	t.Setenv("DATA_DIR", sessionDir)
	t.Setenv("SESSION_DIR", sessionDir)
	t.Setenv("WORKSPACE_DIR", workspaceDir)
	t.Setenv("AGENT_PROVIDER", "claude-code")
	t.Setenv("FIBE_HYDRATE_ON_INIT", "false")
	t.Setenv("FIBE_SYNC_URL", "")

	cfg, err := config.NewConfigService()
	if err != nil {
		t.Fatalf("NewConfigService: %v", err)
	}
	convMgr, err := conversation.NewConversationManager(conversation.Options{
		DataDir: sessionDir,
	})
	if err != nil {
		t.Fatalf("NewConversationManager: %v", err)
	}
	uploadsSvc := uploads.NewUploadsService(uploads.Options{
		DefaultConversationDataDir: func() string { return convMgr.DataDirFor(conversation.DefaultConversationID) },
		ConversationDataDir:        func(id string) string { return convMgr.DataDirFor(id) },
	})
	localMCP := mcp.NewLocalMCPService()
	usageSvc := usage.NewService(usage.Options{
		DataDir: sessionDir,
	})
	fibeSyncSvc := fibesync.NewService(fibesync.StaticConfig{})

	strat := newFakeStrategy()
	strat.workingDir = workspaceDir
	for _, fn := range configure {
		if fn != nil {
			fn(strat)
		}
	}
	stratReg := newFakeStrategyRegistry(strat)
	sessReg := NewSessionRegistry(stratReg)

	cpSvc := checkpoints.NewFileCheckpointsService(nil, nil, sessReg)

	orch := New(Options{
		Config:              cfg,
		SessionRegistry:     sessReg,
		StrategyRegistry:    stratReg,
		ConversationManager: convMgr,
		Uploads:             uploadsSvc,
		LocalMCP:            localMCP,
		ProviderUsage:       usageSvc,
		Checkpoints:         cpSvc,
		FibeSync:            fibeSyncSvc,
		SkipWriteMCPConfig:  true,
	})

	if beforeInit != nil {
		beforeInit(orch)
	}
	if err := orch.Init(context.Background()); err != nil {
		t.Fatalf("orch.Init: %v", err)
	}

	h := &testHarness{
		t:           t,
		sessionDir:  sessionDir,
		workspace:   workspaceDir,
		cfg:         cfg,
		convMgr:     convMgr,
		uploadsSvc:  uploadsSvc,
		localMCP:    localMCP,
		usageSvc:    usageSvc,
		checkpoints: cpSvc,
		fibeSync:    fibeSyncSvc,
		strat:       strat,
		stratReg:    stratReg,
		orch:        orch,
	}
	t.Cleanup(func() {
		orch.Close()
		_ = convMgr.Close()
	})
	return h
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func waitForEvent(t *testing.T, sub *SessionSubscription, eventType string, timeout time.Duration) (OutboundEvent, []OutboundEvent) {
	t.Helper()
	var seen []OutboundEvent
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case ev, ok := <-sub.Events:
			if !ok {
				t.Fatalf("subscription closed before receiving %q (seen %d events)", eventType, len(seen))
			}
			seen = append(seen, ev)
			if ev.Type == eventType {
				return ev, seen
			}
		case <-timer.C:
			typesSeen := make([]string, len(seen))
			for i, s := range seen {
				typesSeen[i] = s.Type
			}
			t.Fatalf("timed out waiting for event %q; saw: %v", eventType, typesSeen)
		}
	}
}

func drainEvents(sub *SessionSubscription, wait time.Duration) []OutboundEvent {
	var out []OutboundEvent
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		select {
		case ev, ok := <-sub.Events:
			if !ok {
				return out
			}
			out = append(out, ev)
		case <-timer.C:
			return out
		}
	}
}

func makeMinimalGLB() []byte {
	jsonChunk := []byte(`{"asset":{"version":"2.0"},"buffers":[{"byteLength":4}],"nodes":[{}],"meshes":[{"primitives":[{}]}],"scenes":[{"nodes":[0]}]}`)
	for len(jsonChunk)%4 != 0 {
		jsonChunk = append(jsonChunk, ' ')
	}
	binChunk := []byte{0, 0, 0, 0}
	totalLen := 12 + 8 + len(jsonChunk) + 8 + len(binChunk)
	buf := make([]byte, totalLen)
	copy(buf[0:4], "glTF")
	binary.LittleEndian.PutUint32(buf[4:8], 2)
	binary.LittleEndian.PutUint32(buf[8:12], uint32(totalLen))
	binary.LittleEndian.PutUint32(buf[12:16], uint32(len(jsonChunk)))
	binary.LittleEndian.PutUint32(buf[16:20], 0x4E4F534A) // JSON
	copy(buf[20:20+len(jsonChunk)], jsonChunk)
	binOff := 20 + len(jsonChunk)
	binary.LittleEndian.PutUint32(buf[binOff:binOff+4], uint32(len(binChunk)))
	binary.LittleEndian.PutUint32(buf[binOff+4:binOff+8], 0x004E4942) // BIN
	copy(buf[binOff+8:], binChunk)
	return buf
}

func makeMinimalPNG() []byte {
	return []byte{
		0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A,
		0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x06, 0x00, 0x00, 0x00, 0x1F, 0x15, 0xC4,
		0x89, 0x00, 0x00, 0x00, 0x0A, 0x49, 0x44, 0x41,
		0x54, 0x78, 0x9C, 0x63, 0x00, 0x01, 0x00, 0x00,
		0x05, 0x00, 0x01, 0x0D, 0x0A, 0x2D, 0xB4, 0x00,
		0x00, 0x00, 0x00, 0x49, 0x45, 0x4E, 0x44, 0xAE,
		0x42, 0x60, 0x82,
	}
}

func mustRawJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return b
}
