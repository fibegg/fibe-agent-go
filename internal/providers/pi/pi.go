package pi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/provider"
	"github.com/fibegg/fibe-agent-go/internal/types"
)

var (
	piAPIKeyEnvVars = []string{
		"OPENROUTER_API_KEY",
		"OPENAI_API_KEY",
		"ANTHROPIC_API_KEY",
		"GEMINI_API_KEY",
		"DEEPSEEK_API_KEY",
	}
	thinkingLevels = []string{"off", "minimal", "low", "medium", "high", "xhigh", "max"}
	piProviderRe   = regexp.MustCompile(`(?i)^[a-z0-9][a-z0-9_.-]*$`)
)

func turnTimeout() time.Duration {
	raw := strings.TrimSpace(os.Getenv("PI_TURN_TIMEOUT_MS"))
	if raw != "" {
		if ms, err := strconv.ParseInt(raw, 10, 64); err == nil && ms > 0 && ms <= 86_400_000 {
			return time.Duration(ms) * time.Millisecond
		}
	}
	return 30 * time.Minute
}

type runtimeEntry struct {
	rpc         *PiRPCProcess
	fingerprint string
}

// PiRuntime owns a warm per-conversation PiRPCProcess reused across turns while its fingerprint matches.
type PiRuntime struct {
	mu         sync.Mutex
	current    *runtimeEntry
	closing    chan struct{}
	idleTimer  *time.Timer
	generation uint64
}

// NewRuntime creates a new PiRuntime.
func NewRuntime() *PiRuntime {
	closed := make(chan struct{})
	close(closed)
	return &PiRuntime{closing: closed}
}

// Acquire returns the warm PiRPCProcess if alive and matching fingerprint, or stops any previous one and starts a fresh process.
func (r *PiRuntime) Acquire(ctx context.Context, fingerprint string, start func(command string) (*PiRPCProcess, error)) (*PiRPCProcess, error) {
	r.mu.Lock()
	if r.idleTimer != nil {
		r.idleTimer.Stop()
		r.idleTimer = nil
	}
	if r.current != nil && r.current.rpc.Alive() && r.current.fingerprint == fingerprint {
		rpc := r.current.rpc
		r.mu.Unlock()
		return rpc, nil
	}
	closeDone := r.stopLocked(false)
	gen := r.generation
	r.mu.Unlock()

	type resolveRes struct {
		cmd string
		err error
	}
	resCh := make(chan resolveRes, 1)
	go func() {
		cmd, err := ResolvePi(ctx)
		resCh <- resolveRes{cmd: cmd, err: err}
	}()

	<-closeDone
	res := <-resCh
	if res.err != nil {
		return nil, res.err
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.generation != gen {
		return nil, provider.ErrInterrupted
	}
	rpc, err := start(res.cmd)
	if err != nil {
		return nil, err
	}
	r.current = &runtimeEntry{rpc: rpc, fingerprint: fingerprint}
	return rpc, nil
}

// Release arms the 5-minute idle timer for the currently owned PiRPCProcess.
func (r *PiRuntime) Release(rpc *PiRPCProcess) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.current == nil || r.current.rpc != rpc {
		return
	}
	if r.idleTimer != nil {
		r.idleTimer.Stop()
	}
	var idle *time.Timer
	idle = time.AfterFunc(5*time.Minute, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.expireIdleLocked(idle)
	})
	r.idleTimer = idle
}

// Stop may have lost a race with a callback that was already dispatched.
// Only the current release can expire this runtime.
func (r *PiRuntime) expireIdleLocked(idle *time.Timer) {
	if idle != nil && r.idleTimer == idle {
		r.stopLocked(false)
	}
}

func (r *PiRuntime) stopLocked(interrupt bool) chan struct{} {
	r.generation++
	if r.idleTimer != nil {
		r.idleTimer.Stop()
		r.idleTimer = nil
	}
	var rpc *PiRPCProcess
	if r.current != nil {
		rpc = r.current.rpc
		r.current = nil
	}
	if rpc != nil {
		done := make(chan struct{})
		r.closing = done
		go func() {
			defer close(done)
			_ = rpc.Close(interrupt)
		}()
		return done
	}
	return r.closing
}

// Retire the current generation before returning. Only the potentially
// slow process shutdown runs asynchronously.
func (r *PiRuntime) stopAsync(interrupt bool) <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stopLocked(interrupt)
}

// Stop terminates any running PiRPCProcess and waits for it to exit.
func (r *PiRuntime) Stop(interrupt bool) error {
	<-r.stopAsync(interrupt)
	return nil
}

// Strategy implements the Pi provider strategy matching pi.strategy.ts.
type Strategy struct {
	provider.BaseCLI
	paths   *provider.ConversationPaths
	runtime *PiRuntime
	stopAll func()

	mu          sync.Mutex
	active      bool
	currentConn provider.AuthConnection
}

var _ provider.Strategy = (*Strategy)(nil)

// New creates a new PiStrategy instance. If runtime is nil, a dedicated PiRuntime is created.
func New(dataDir provider.ConversationDataDirProvider, runtime *PiRuntime, stopAll func()) *Strategy {
	if runtime == nil {
		runtime = NewRuntime()
	}
	if stopAll == nil {
		stopAll = func() {
			runtime.stopAsync(true)
		}
	}
	cwd, _ := os.Getwd()
	return &Strategy{
		BaseCLI: provider.NewBaseCLI("PiStrategy", true, dataDir),
		paths: provider.NewConversationPaths(provider.ConversationPathsOptions{
			ConversationDataDir:  dataDir,
			WorkspaceSubdir:      "pi_workspace",
			FallbackWorkspaceDir: filepath.Join(cwd, "playground"),
			SessionMarkerFile:    ".pi-session.jsonl",
		}),
		runtime: runtime,
		stopAll: stopAll,
	}
}

func (s *Strategy) GetWorkingDir() string {
	ws := s.paths.GetWorkspaceDir()
	abs, err := filepath.Abs(ws)
	if err != nil {
		return ws
	}
	return abs
}

func (s *Strategy) PrepareWorkingDir() {
	s.paths.PrepareWorkspace()
}

func (s *Strategy) sessionFilePath() string {
	p := s.paths.GetSessionMarkerPath()
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	return abs
}

func (s *Strategy) authFilePath() string {
	return filepath.Join(PiAgentDir(), "auth.json")
}

func (s *Strategy) modelsFilePath() string {
	return filepath.Join(PiAgentDir(), "models.json")
}

func (s *Strategy) ProviderUsageCredentialFiles() []string {
	return []string{s.authFilePath(), s.modelsFilePath()}
}

func (s *Strategy) CheckAuthStatus(_ context.Context) (bool, error) {
	for _, name := range piAPIKeyEnvVars {
		if strings.TrimSpace(os.Getenv(name)) != "" {
			return true, nil
		}
	}
	authCfg, err := ReadPiConfig(s.authFilePath())
	if err != nil {
		return false, err
	}
	for _, v := range authCfg {
		c := provider.AsRecord(v)
		if c["type"] == "api_key" {
			if key, ok := c["key"].(string); ok && strings.TrimSpace(key) != "" {
				return true, nil
			}
		}
	}
	modelsCfg, err := ReadPiConfig(s.modelsFilePath())
	if err != nil {
		return false, err
	}
	providers := provider.AsRecord(modelsCfg["providers"])
	for _, v := range providers {
		if key, ok := provider.AsRecord(v)["apiKey"].(string); ok && strings.TrimSpace(key) != "" {
			return true, nil
		}
	}
	return false, nil
}

func (s *Strategy) ExecuteAuth(conn provider.AuthConnection) {
	s.mu.Lock()
	s.currentConn = conn
	s.mu.Unlock()

	ok, err := s.CheckAuthStatus(context.Background())
	s.mu.Lock()
	stillSame := s.currentConn == conn
	s.mu.Unlock()
	if !stillSame || conn == nil {
		return
	}
	if err != nil {
		conn.SendError("Check Pi credential configuration")
		return
	}
	if ok {
		conn.SendAuthSuccess()
	} else {
		conn.SendAuthManualToken()
	}
}

func (s *Strategy) SubmitAuthCode(code string) {
	s.mu.Lock()
	conn := s.currentConn
	s.mu.Unlock()
	if conn == nil {
		return
	}
	trimmed := strings.TrimSpace(code)
	if trimmed == "" {
		conn.SendAuthStatus("unauthenticated")
		return
	}
	prov := strings.TrimSpace(os.Getenv("PI_API_PROVIDER"))
	if prov == "" {
		prov = "openrouter"
	}
	if !piProviderRe.MatchString(prov) {
		conn.SendError("Invalid Pi API provider")
		return
	}
	authCfg, err := ReadPiConfig(s.authFilePath())
	if err != nil {
		conn.SendError("Could not save Pi credentials")
		return
	}
	authCfg[prov] = map[string]any{
		"type": "api_key",
		"key":  PiLiteral(trimmed),
	}
	encoded, err := json.Marshal(authCfg)
	if err != nil || WritePiFile(s.authFilePath(), string(encoded)) != nil {
		conn.SendError("Could not save Pi credentials")
		return
	}
	s.stopAll()
	s.mu.Lock()
	s.currentConn = nil
	s.mu.Unlock()
	conn.SendAuthSuccess()
}

func (s *Strategy) CancelAuth() {
	s.mu.Lock()
	s.currentConn = nil
	s.mu.Unlock()
	s.BaseCLI.CancelAuth()
}

func (s *Strategy) ClearCredentials() {
	s.CancelAuth()
	s.stopAll()
	_ = os.Remove(s.authFilePath())
}

func (s *Strategy) ExecuteLogout(conn provider.LogoutConnection) {
	s.ClearCredentials()
	if conn != nil {
		conn.SendLogoutSuccess()
	}
}

func (s *Strategy) buildEnvMap() map[string]string {
	envMap := make(map[string]string)
	for _, kv := range os.Environ() {
		eq := strings.IndexByte(kv, '=')
		if eq <= 0 {
			continue
		}
		envMap[kv[:eq]] = kv[eq+1:]
	}
	for k, v := range s.GetProviderRuntimeEnv() {
		envMap[k] = v
	}
	envMap["PI_CODING_AGENT_DIR"] = PiAgentDir()
	convID := s.ConversationID()
	if convID == "" {
		convID = "default"
	}
	envMap["FIBE_CHAT_CONVERSATION_ID"] = convID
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

func (s *Strategy) ListModels(ctx context.Context) ([]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	s.PrepareWorkingDir()
	command, err := ResolvePi(ctx)
	if err != nil {
		return nil, err
	}
	rpc := NewPiRPCProcess(
		command,
		s.GetWorkingDir(),
		envMapToSlice(s.buildEnvMap()),
		[]string{
			"--no-session",
			"--no-approve",
			"--no-extensions",
			"--no-skills",
			"--no-context-files",
		},
	)
	defer func() { _ = rpc.Close(false) }()

	res, err := rpc.Request(ctx, "get_available_models", nil, 30*time.Second)
	if err != nil {
		return nil, err
	}
	rawModels, ok := res["models"].([]any)
	if !ok {
		return nil, errors.New("Invalid Pi model catalog")
	}
	seen := make(map[string]bool)
	out := make([]string, 0, len(rawModels))
	for _, item := range rawModels {
		rec := provider.AsRecord(item)
		prov, okP := rec["provider"].(string)
		id, okID := rec["id"].(string)
		if !okP || !okID {
			continue
		}
		slug := prov + "/" + id
		if !seen[slug] {
			seen[slug] = true
			out = append(out, slug)
		}
	}
	return out, nil
}

// sessionID validates that file is a regular file whose JSON header matches the current workspace directory.
func (s *Strategy) sessionID(file string) (string, error) {
	info, err := os.Lstat(file)
	if err != nil || !info.Mode().IsRegular() {
		return "", errors.New("Invalid Pi session file")
	}
	f, err := os.Open(file)
	if err != nil {
		return "", errors.New("Pi session is invalid or belongs to a different workspace")
	}
	defer func() { _ = f.Close() }()

	buf := make([]byte, 16384)
	n, rErr := f.Read(buf)
	if rErr != nil && !errors.Is(rErr, io.EOF) {
		return "", errors.New("Pi session is invalid or belongs to a different workspace")
	}
	line := string(buf[:n])
	if idx := strings.IndexByte(line, '\n'); idx >= 0 {
		line = line[:idx]
	}
	var header map[string]any
	if json.Unmarshal([]byte(line), &header) == nil && header != nil {
		id, okID := header["id"].(string)
		cwdVal, okCwd := header["cwd"].(string)
		if header["type"] == "session" && okID && id != "" && okCwd && cwdVal != "" {
			hdrReal, err1 := filepath.EvalSymlinks(cwdVal)
			wsReal, err2 := filepath.EvalSymlinks(s.GetWorkingDir())
			if err1 == nil && err2 == nil && hdrReal == wsReal {
				return id, nil
			}
		}
	}
	return "", errors.New("Pi session is invalid or belongs to a different workspace")
}

func (s *Strategy) SessionReady() bool {
	id, err := s.sessionID(s.sessionFilePath())
	return err == nil && id != ""
}

func (s *Strategy) HasNativeSessionSupport() bool {
	return s.SessionReady()
}

func (s *Strategy) open(ctx context.Context, systemPrompt string) (*PiRPCProcess, error) {
	s.PrepareWorkingDir()
	cwd := s.GetWorkingDir()
	file := s.sessionFilePath()
	stateDir := filepath.Dir(file)
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, err
	}

	var id string
	if _, err := os.Lstat(file); err == nil {
		parsedID, err := s.sessionID(file)
		if err != nil {
			return nil, err
		}
		id = parsedID
	}

	envMap := s.buildEnvMap()
	args := []string{
		"--session-dir", stateDir,
		"--session", file,
		"--no-approve",
		"--no-extensions",
		"-e", "builtin:mcp",
		"--no-skills",
		"--no-prompt-templates",
	}
	for _, dir := range []string{
		filepath.Join(PiAgentDir(), "skills"),
		filepath.Join(cwd, ".pi", "skills"),
		filepath.Join(cwd, ".agents", "skills"),
	} {
		if _, err := os.Stat(dir); err == nil {
			args = append(args, "--skill", dir)
		}
	}

	instructions := filepath.Join(stateDir, ".pi-system.md")
	if systemPrompt != "" {
		args = append(args, "--append-system-prompt", instructions)
	}

	hasher := sha256.New()
	fpJSON, _ := json.Marshal([]any{cwd, envMap, args, systemPrompt})
	hasher.Write(fpJSON)
	for _, cfgFile := range []string{
		s.authFilePath(),
		s.modelsFilePath(),
		filepath.Join(PiAgentDir(), "mcp.json"),
		filepath.Join(PiAgentDir(), "settings.json"),
		filepath.Join(cwd, "AGENTS.md"),
	} {
		if data, err := os.ReadFile(cfgFile); err == nil {
			hasher.Write([]byte(cfgFile))
			hasher.Write(data)
		}
	}
	fingerprint := hex.EncodeToString(hasher.Sum(nil))

	// A reset may remove the session underneath a warm process.
	if id == "" {
		_ = s.runtime.Stop(false)
	}

	envSlice := envMapToSlice(envMap)
	rpc, err := s.runtime.Acquire(ctx, fingerprint, func(command string) (*PiRPCProcess, error) {
		if systemPrompt != "" {
			if wErr := WritePiFile(instructions, systemPrompt); wErr != nil {
				return nil, wErr
			}
		} else {
			_ = os.Remove(instructions)
		}
		return NewPiRPCProcess(command, cwd, envSlice, args), nil
	})
	if err != nil {
		return nil, err
	}

	data, err := rpc.Request(ctx, "get_state", nil, 30*time.Second)
	if err != nil {
		return nil, err
	}
	isStreaming, _ := data["isStreaming"].(bool)
	sessionFile, _ := data["sessionFile"].(string)
	stateSessionID, _ := data["sessionId"].(string)
	if isStreaming || sessionFile != file || (id != "" && stateSessionID != id) {
		return nil, errors.New("Pi did not open the requested session")
	}
	return rpc, nil
}

func (s *Strategy) selectModelAndEffort(ctx context.Context, rpc *PiRPCProcess, model, effort string) error {
	if model != "" {
		split := strings.IndexByte(model, '/')
		if split <= 0 || split == len(model)-1 {
			return errors.New("Use a provider/model ID for Pi")
		}
		_, err := rpc.Request(ctx, "set_model", map[string]any{
			"provider": model[:split],
			"modelId":  model[split+1:],
		}, 30*time.Second)
		if err != nil {
			return err
		}
	}
	if eff := types.EffortOverride(effort); eff != "" {
		res, err := rpc.Request(ctx, "get_available_thinking_levels", nil, 30*time.Second)
		if err != nil {
			return err
		}
		if rawLevels, ok := res["levels"].([]any); ok && len(rawLevels) > 0 {
			availSet := make(map[string]bool, len(rawLevels))
			var firstAvail string
			for _, v := range rawLevels {
				if lv, ok := v.(string); ok {
					availSet[lv] = true
					if firstAvail == "" {
						firstAvail = lv
					}
				}
			}
			if eff == "ultra" {
				eff = "max"
			}
			requestedIdx := -1
			for i, l := range thinkingLevels {
				if l == eff {
					requestedIdx = i
					break
				}
			}
			chosen := ""
			for i, l := range thinkingLevels {
				if i <= requestedIdx && availSet[l] {
					chosen = l
				}
			}
			if chosen == "" {
				chosen = firstAvail
			}
			if chosen != "" {
				if _, err := rpc.Request(ctx, "set_thinking_level", map[string]any{"level": chosen}, 30*time.Second); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (s *Strategy) SteerAgent(_ context.Context, message string, queueFallback bool, _ bool) (provider.SteerResult, error) {
	if queueFallback {
		if trimmed := strings.TrimSpace(message); trimmed != "" {
			s.PushPendingSteer(trimmed)
		}
	}
	return provider.SteerQueued, nil
}

func (s *Strategy) InterruptAgent() {
	s.MarkStreamInterrupted()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active {
		s.runtime.stopAsync(true)
	}
}

func (s *Strategy) ExecutePromptStreaming(
	ctx context.Context,
	prompt string,
	model string,
	onChunk func(chunk string),
	callbacks *provider.StreamingCallbacks,
	systemPrompt string,
	runtimeOpts *provider.RuntimeOptions,
) error {
	if runtimeOpts != nil && runtimeOpts.ResponseFormat != nil {
		return &types.StructuredOutputError{
			Code:    types.ErrCodeStructuredOutputUnsupported,
			Message: "The active provider or transport does not support responseFormat. Use Claude SDK, Codex app-server, or OpenCode server.",
		}
	}
	if ctx == nil {
		ctx = context.Background()
	}

	s.mu.Lock()
	if s.active {
		s.mu.Unlock()
		return errors.New("Pi is already processing a turn")
	}
	s.active = true
	s.mu.Unlock()

	turn := NewPiTurn(onChunk, callbacks)

	defer func() {
		s.mu.Lock()
		s.active = false
		s.mu.Unlock()
		turn.EndReasoning()
	}()

	if s.WasStreamInterrupted() {
		return provider.ErrInterrupted
	}

	var effort string
	if runtimeOpts != nil {
		effort = runtimeOpts.Effort
	}

	rpc, err := s.open(ctx, systemPrompt)
	if err == nil && s.WasStreamInterrupted() {
		err = provider.ErrInterrupted
	}
	if err == nil {
		err = s.selectModelAndEffort(ctx, rpc, model, effort)
	}
	if err == nil && s.WasStreamInterrupted() {
		err = provider.ErrInterrupted
	}
	if err == nil {
		err = rpc.Prompt(ctx, s.BuildPromptWithPending(prompt, ""), turn.Event, turnTimeout())
	}
	if err == nil && s.WasStreamInterrupted() {
		err = provider.ErrInterrupted
	}
	if err == nil {
		err = turn.Finish()
	}
	if err == nil {
		_, err = s.sessionID(s.sessionFilePath())
	}
	if err == nil {
		err = os.Chmod(s.sessionFilePath(), 0o600)
	}
	if err != nil {
		_ = s.runtime.Stop(true)
		if s.WasStreamInterrupted() {
			return provider.ErrInterrupted
		}
		return err
	}

	s.runtime.Release(rpc)
	return nil
}

func (s *Strategy) CompactSession(ctx context.Context, model string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if !s.SessionReady() {
		return errors.New("No Pi session")
	}
	defer func() { _ = s.runtime.Stop(false) }()

	rpc, err := s.open(ctx, "")
	if err != nil {
		return err
	}
	if err := s.selectModelAndEffort(ctx, rpc, model, ""); err != nil {
		return err
	}
	_, err = rpc.Request(ctx, "compact", map[string]any{}, 180*time.Second)
	return err
}

func (s *Strategy) ForkSession(ctx context.Context, _ string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	source, err := s.sessionID(s.sessionFilePath())
	if err != nil {
		return "", err
	}
	defer func() { _ = s.runtime.Stop(false) }()

	rpc, err := s.open(ctx, "")
	if err != nil {
		return "", err
	}
	// RPC fork rewinds to a user message. Clone preserves the current leaf.
	result, err := rpc.Request(ctx, "clone", nil, 30*time.Second)
	if err != nil {
		return "", err
	}
	cancelled, ok := result["cancelled"].(bool)
	if !ok || cancelled {
		return "", errors.New("Pi clone cancelled")
	}
	state, err := rpc.Request(ctx, "get_state", nil, 30*time.Second)
	if err != nil {
		return "", err
	}
	sessionFile, ok := state["sessionFile"].(string)
	if !ok || filepath.Dir(sessionFile) != filepath.Dir(s.sessionFilePath()) || sessionFile == s.sessionFilePath() {
		return "", errors.New("Invalid Pi clone")
	}
	clonedID, err := s.sessionID(sessionFile)
	if err != nil || clonedID == source {
		return "", errors.New("Invalid Pi clone")
	}
	return sessionFile, nil
}

// DiscardFork removes a staged clone from the source directory, never
// the active session file or a file outside the conversation.
func (s *Strategy) DiscardFork(file string) error {
	source := s.sessionFilePath()
	if filepath.Dir(file) != filepath.Dir(source) || filepath.Clean(file) == filepath.Clean(source) || filepath.Ext(file) != ".jsonl" {
		return errors.New("invalid Pi fork")
	}
	if _, err := os.Lstat(file); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	sourceID, err := s.sessionID(source)
	if err != nil {
		return err
	}
	if cloneID, err := s.sessionID(file); err != nil || cloneID == sourceID {
		return errors.New("invalid Pi fork")
	}
	return os.Remove(file)
}

// AdoptSession validates and moves a cloned Pi session file into this conversation's session slot.
func (s *Strategy) AdoptSession(file string) error {
	target := s.sessionFilePath()
	if !strings.HasSuffix(filepath.Base(file), ".jsonl") {
		return errors.New("Invalid Pi fork")
	}
	if _, err := os.Stat(target); err == nil {
		return errors.New("Invalid Pi fork")
	}
	if _, err := s.sessionID(file); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	return installSession(file, target, os.Rename)
}

func installSession(source, target string, rename func(string, string) error) error {
	if err := rename(source, target); err == nil {
		return os.Chmod(target, 0600)
	} else if !errors.Is(err, syscall.EXDEV) {
		return err
	}

	// Fork staging and conversation data can be on different volumes.
	// Publish only the fully written copy and never replace a concurrent fork.
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp, err := os.CreateTemp(filepath.Dir(target), ".pi-fork-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = io.Copy(tmp, in)
	if err == nil {
		err = tmp.Sync()
	}
	closeErr := tmp.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Link(tmp.Name(), target); err != nil {
		return err
	}
	return os.Remove(source)
}

// ClearSession removes the transcript. The runtime of the conversation must be stopped, because it keeps the file open.
func (s *Strategy) ClearSession() error {
	s.ConsumePendingMessages()
	return s.paths.ClearSessionMarker()
}
