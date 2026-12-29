package claude

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/logger"
	"github.com/fibegg/fibe-agent-go/internal/provider"
	"github.com/fibegg/fibe-agent-go/internal/types"
)

const (
	claudeSDKVersion          = "0.3.348"
	claudeSDKClientApp        = "fibe-agent/claude-sdk"
	maxWireLineBytes          = 524_288_000 // 500 MiB ceiling matching SDK transport
	initialWireLineBufSize    = 4096        // 4 KiB lean initial allocation
	maxStderrTailBytes        = 4096        // 4 KiB ring/tail buffer for diagnostics
	defaultInitTimeout        = 30 * time.Second
	defaultControlReqTimeout  = 30 * time.Second
	sigkillGraceAfterSIGTERM  = 1 * time.Second
)

// ExtraArg represents a parsed provider extra CLI flag entry in order.
type ExtraArg struct {
	Key    string
	HasVal bool
	Val    string
}

// WireOptions configures a pure-Go Claude CLI stream-json + control protocol session.
type WireOptions struct {
	ClaudePath             string
	Cwd                    string
	Env                    []string
	Logger                 *logger.Logger
	Effort                 string
	Model                  string
	JSONSchema             map[string]any
	EnableCanUseTool       bool
	Resume                 string
	BypassPermissions      bool
	IncludePartialMessages bool
	AdditionalDirs         []string
	SessionID              string
	ExtraArgs              []ExtraArg
	AppendSystemPrompt     string
	MCPServers             map[string]any
	MCPServersViaArgv      bool
	SubagentModels         []provider.RoleModel
	CanUseTool             func(ctx context.Context, toolName string, input map[string]any, toolUseID string) (map[string]any, error)
	OnElicitation          func(ctx context.Context, rawRequest json.RawMessage) map[string]any
}

func mtFlag(flag, val string) string {
	return flag + "=" + val
}

func mcFlag(flag, val string) []string {
	if len(val) > 1 && strings.HasPrefix(val, "-") {
		return []string{flag + "=" + val}
	}
	return []string{flag, val}
}

// ProviderTokensToExtraArgs converts BuildProviderArgs CLI tokens into ordered ExtraArgs,
// matching providerTokensToExtraArgs in claude-sdk.strategy.ts.
func ProviderTokensToExtraArgs(tokens []string) []ExtraArg {
	var order []string
	values := make(map[string]ExtraArg)
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if !strings.HasPrefix(tok, "--") {
			continue
		}
		key := tok[2:]
		if key == "" || key == "dangerously-skip-permissions" {
			continue
		}
		entry := ExtraArg{Key: key}
		if i+1 < len(tokens) && !strings.HasPrefix(tokens[i+1], "-") {
			entry.HasVal = true
			entry.Val = tokens[i+1]
			i++
		}
		if _, exists := values[key]; !exists {
			order = append(order, key)
		}
		values[key] = entry
	}
	out := make([]ExtraArg, 0, len(order))
	for _, k := range order {
		out = append(out, values[k])
	}
	return out
}

// BuildCLIArgs builds the exact Claude CLI argv in the exact order used by
// @anthropic-ai/claude-agent-sdk@0.3.348 ProcessTransport.initialize.
func BuildCLIArgs(opts WireOptions) ([]string, error) {
	args := []string{
		"--output-format", "stream-json",
		"--verbose",
		"--input-format", "stream-json",
	}

	if effort := types.EffortOverride(opts.Effort); effort != "" {
		args = append(args, mtFlag("--effort", effort))
	}
	if model := strings.TrimSpace(opts.Model); model != "" {
		args = append(args, mtFlag("--model", model))
	}
	if opts.JSONSchema != nil {
		b, err := json.Marshal(opts.JSONSchema)
		if err != nil {
			return nil, fmt.Errorf("marshal json schema: %w", err)
		}
		args = append(args, mtFlag("--json-schema", string(b)))
	}
	if opts.EnableCanUseTool {
		args = append(args, "--permission-prompt-tool=stdio")
	}
	if opts.Resume != "" {
		args = append(args, mtFlag("--resume", opts.Resume))
	}
	if opts.MCPServersViaArgv && len(opts.MCPServers) > 0 {
		b, err := json.Marshal(map[string]any{"mcpServers": opts.MCPServers})
		if err != nil {
			return nil, fmt.Errorf("marshal mcpServers: %w", err)
		}
		args = append(args, mcFlag("--mcp-config", string(b))...)
	}
	if opts.BypassPermissions {
		args = append(args, "--permission-mode=bypassPermissions")
		args = append(args, "--allow-dangerously-skip-permissions")
	}
	if opts.IncludePartialMessages {
		args = append(args, "--include-partial-messages")
	}
	for _, dir := range opts.AdditionalDirs {
		if dir != "" {
			args = append(args, mtFlag("--add-dir", dir))
		}
	}
	if !opts.MCPServersViaArgv && len(opts.MCPServers) > 0 {
		args = append(args, "--await-initialize")
	}
	if opts.Resume == "" && opts.SessionID != "" {
		args = append(args, mtFlag("--session-id", opts.SessionID))
	}
	for _, extra := range opts.ExtraArgs {
		if extra.HasVal {
			args = append(args, mcFlag("--"+extra.Key, extra.Val)...)
		} else {
			args = append(args, "--"+extra.Key)
		}
	}
	return args, nil
}

// BuildSDKEnv applies the SDK-injected environment variables (entrypoint, SDK version,
// session-state flag, NODE_OPTIONS/DEBUG cleanup, crash reporting) onto an env slice.
func BuildSDKEnv(baseEnv []string) []string {
	envMap := make(map[string]string, len(baseEnv)+8)
	var order []string
	set := func(k, v string) {
		if _, exists := envMap[k]; !exists {
			order = append(order, k)
		}
		envMap[k] = v
	}
	del := func(k string) {
		delete(envMap, k)
	}
	hasCaseInsensitive := func(target string) bool {
		lower := strings.ToLower(target)
		for k := range envMap {
			if strings.ToLower(k) == lower {
				return true
			}
		}
		return false
	}

	for _, kv := range baseEnv {
		eq := strings.IndexByte(kv, '=')
		if eq <= 0 {
			continue
		}
		set(kv[:eq], kv[eq+1:])
	}

	if envMap["CLAUDE_CODE_ENTRYPOINT"] == "" {
		set("CLAUDE_CODE_ENTRYPOINT", "sdk-ts")
	}
	if envMap["CLAUDE_AGENT_SDK_VERSION"] == "" {
		set("CLAUDE_AGENT_SDK_VERSION", claudeSDKVersion)
	}
	if !hasCaseInsensitive("CLAUDE_CODE_SDK_READS_SESSION_STATE") {
		set("CLAUDE_CODE_SDK_READS_SESSION_STATE", "1")
	}

	del("NODE_OPTIONS")

	dbgSDK := strings.ToLower(strings.TrimSpace(envMap["DEBUG_CLAUDE_AGENT_SDK"]))
	if dbgSDK == "1" || dbgSDK == "true" {
		set("DEBUG", "1")
	} else {
		del("DEBUG")
	}

	if strings.TrimSpace(envMap["BUN_ENABLE_CRASH_REPORTING"]) == "" &&
		strings.TrimSpace(envMap["BUN_CRASH_REPORT_URL"]) == "" {
		set("BUN_ENABLE_CRASH_REPORTING", "0")
	}

	out := make([]string, 0, len(envMap))
	for _, k := range order {
		if v, exists := envMap[k]; exists {
			out = append(out, k+"="+v)
		}
	}
	return out
}

// SDKMessage represents a decoded stdout frame from the Claude CLI stream-json protocol.
type SDKMessage struct {
	Type                string
	Subtype             string
	SessionID           string
	ParentToolUseID     string
	ToolUseID           string
	SubagentType        string
	Error               string
	IsError             bool
	Result              string
	Errors              []string
	HasErrors           bool
	HasStructuredOutput bool
	StructuredOutput    any
	Usage               map[string]any
	TotalCostUSD        any
	RateLimitInfo       any
	ToolUseResult       any
	Message             *sdkNestedMessage
	Event               map[string]any
	Raw                 json.RawMessage
}

type sdkNestedMessage struct {
	Role    string
	Content []sdkContentBlock
}

type sdkContentBlock struct {
	Type      string
	Text      string
	ID        string
	Name      string
	Input     map[string]any
	ToolUseID string
	IsError   bool
	Content   any
}

type wireControlReply struct {
	subtype   string
	response  json.RawMessage
	errMsg    string
	errCode   string
	transport error
}

type wireModelInfo struct {
	Value string `json:"value"`
}

var errMCPServersNotApplied = errors.New("claude cli did not apply mcpServers over initialize")

var silentControlSubtypes = map[string]bool{
	"request_user_dialog":     true,
	"remote_tool_call":        true,
	"remote_plumbing_call":    true,
	"remote_tools_probe":      true,
	"remote_tools_reannounce": true,
}

// wireSession manages one live Claude CLI stdio JSONL + control protocol subprocess.
type wireSession struct {
	opts WireOptions

	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
	stderr io.ReadCloser

	writeMu sync.Mutex
	mu      sync.Mutex

	closed        bool
	initialized   bool
	initWrittenCh chan struct{}
	initWritten   sync.Once
	initDoneCh    chan struct{}
	initDoneOnce  sync.Once

	nextReqSeq    atomic.Int64
	pendingReqs   map[string]chan wireControlReply
	inFlightReqs  map[string]context.CancelFunc
	hookCallbacks map[string]func(ctx context.Context, input map[string]any, toolUseID string) map[string]any

	models       []string
	sessionState string

	stderrTail []byte

	msgCh   chan SDKMessage
	doneCh  chan struct{}
	exitErr error

	procCtx    context.Context
	procCancel context.CancelFunc
	closeOnce  sync.Once
}

func startWireSession(opts WireOptions) (*wireSession, error) {
	flags, err := BuildCLIArgs(opts)
	if err != nil {
		return nil, err
	}
	bin, args := LaunchCommand(opts.ClaudePath, flags)

	cmd := exec.Command(bin, args...)
	if opts.Cwd != "" {
		cmd.Dir = opts.Cwd
	}
	if len(opts.Env) > 0 {
		cmd.Env = BuildSDKEnv(opts.Env)
	} else {
		cmd.Env = BuildSDKEnv(os.Environ())
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}

	procCtx, procCancel := context.WithCancel(context.Background())
	s := &wireSession{
		opts:          opts,
		cmd:           cmd,
		stdin:         stdin,
		stdout:        stdout,
		stderr:        stderr,
		initWrittenCh: make(chan struct{}),
		initDoneCh:    make(chan struct{}),
		pendingReqs:   make(map[string]chan wireControlReply),
		inFlightReqs:  make(map[string]context.CancelFunc),
		hookCallbacks: make(map[string]func(ctx context.Context, input map[string]any, toolUseID string) map[string]any),
		msgCh:         make(chan SDKMessage, 64),
		doneCh:        make(chan struct{}),
		procCtx:       procCtx,
		procCancel:    procCancel,
	}

	var ioWg sync.WaitGroup
	ioWg.Add(2)
	go func() {
		defer ioWg.Done()
		s.drainStderr()
	}()
	go func() {
		defer ioWg.Done()
		s.readStdoutLoop()
	}()
	go func() {
		ioWg.Wait()
		waitErr := cmd.Wait()
		s.finishProcess(waitErr)
	}()

	return s, nil
}

// startAndInitializeSession spawns a Claude CLI wire session and performs the initialize
// handshake, automatically retrying once with --mcp-config argv delivery if an older
// Claude binary rejects --await-initialize.
func startAndInitializeSession(ctx context.Context, opts WireOptions) (*wireSession, error) {
	sess, err := startWireSession(opts)
	if err != nil {
		return nil, err
	}
	initErr := sess.Initialize(ctx)
	if initErr == nil {
		return sess, nil
	}

	stderrText := sess.StderrTail()
	sess.Close()

	if !opts.MCPServersViaArgv && len(opts.MCPServers) > 0 && isUnknownAwaitInitFlag(stderrText, initErr.Error()) {
		if opts.Logger != nil {
			opts.Logger.Warn("Claude binary rejected --await-initialize; retrying with --mcp-config argv delivery")
		}
		retryOpts := opts
		retryOpts.MCPServersViaArgv = true
		retrySess, rErr := startWireSession(retryOpts)
		if rErr != nil {
			return nil, rErr
		}
		if rInitErr := retrySess.Initialize(ctx); rInitErr != nil {
			retrySess.Close()
			return nil, rInitErr
		}
		return retrySess, nil
	}

	return nil, initErr
}

func isUnknownAwaitInitFlag(stderrText, errMsg string) bool {
	combined := strings.ToLower(stderrText + "\n" + errMsg)
	if !strings.Contains(combined, "--await-initialize") {
		return false
	}
	return strings.Contains(combined, "unknown option") ||
		strings.Contains(combined, "unknown flag") ||
		strings.Contains(combined, "unrecognized option") ||
		strings.Contains(combined, "unexpected argument")
}

func (s *wireSession) drainStderr() {
	buf := make([]byte, 2048)
	for {
		n, err := s.stderr.Read(buf)
		if n > 0 {
			s.mu.Lock()
			s.stderrTail = append(s.stderrTail, buf[:n]...)
			if len(s.stderrTail) > maxStderrTailBytes {
				s.stderrTail = append([]byte(nil), s.stderrTail[len(s.stderrTail)-maxStderrTailBytes:]...)
			}
			s.mu.Unlock()
		}
		if err != nil {
			return
		}
	}
}

func (s *wireSession) StderrTail() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.TrimSpace(string(s.stderrTail))
}

func readJSONLine(r *bufio.Reader, maxBytes int) ([]byte, error) {
	var line []byte
	for {
		frag, err := r.ReadSlice('\n')
		if len(frag) > 0 {
			if len(line)+len(frag) > maxBytes {
				return nil, fmt.Errorf("claude stream line exceeded maximum size of %d bytes", maxBytes)
			}
			if line == nil && err == nil {
				// Common fast path: single slice fits inside 4 KiB buffer.
				out := make([]byte, len(frag))
				copy(out, frag)
				return out, nil
			}
			line = append(line, frag...)
		}
		if err == nil {
			return line, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) && len(line) > 0 {
			return line, nil
		}
		return nil, err
	}
}

func (s *wireSession) readStdoutLoop() {
	reader := bufio.NewReaderSize(s.stdout, initialWireLineBufSize)
	for {
		rawLine, err := readJSONLine(reader, maxWireLineBytes)
		if len(rawLine) > 0 {
			s.handleStdoutLine(rawLine)
		}
		if err != nil {
			return
		}
	}
}

func (s *wireSession) finishProcess(waitErr error) {
	s.mu.Lock()
	detail := strings.TrimSpace(string(s.stderrTail))
	var finalErr error
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() {
				sigName := status.Signal().String()
				if detail != "" {
					finalErr = fmt.Errorf("Claude Code process terminated by signal %s: %s", sigName, detail)
				} else {
					finalErr = fmt.Errorf("Claude Code process terminated by signal %s", sigName)
				}
			} else {
				code := exitErr.ExitCode()
				if detail != "" {
					finalErr = fmt.Errorf("Claude Code process exited with code %d: %s", code, detail)
				} else {
					finalErr = fmt.Errorf("Claude Code process exited with code %d", code)
				}
			}
		} else if detail != "" {
			finalErr = fmt.Errorf("%s: %s", waitErr.Error(), detail)
		} else {
			finalErr = waitErr
		}
	}
	s.exitErr = finalErr
	pendings := make([]chan wireControlReply, 0, len(s.pendingReqs))
	for id, ch := range s.pendingReqs {
		pendings = append(pendings, ch)
		delete(s.pendingReqs, id)
	}
	cancels := make([]context.CancelFunc, 0, len(s.inFlightReqs))
	for id, cancel := range s.inFlightReqs {
		cancels = append(cancels, cancel)
		delete(s.inFlightReqs, id)
	}
	s.mu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}
	replyErr := finalErr
	if replyErr == nil {
		replyErr = io.EOF
	}
	for _, ch := range pendings {
		select {
		case ch <- wireControlReply{transport: replyErr}:
		default:
		}
	}
	s.initWritten.Do(func() { close(s.initWrittenCh) })
	s.initDoneOnce.Do(func() { close(s.initDoneCh) })
	close(s.doneCh)
}

func (s *wireSession) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *wireSession) writeJSONLine(payload any) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	b = append(b, '\n')

	s.mu.Lock()
	closed := s.closed
	stdin := s.stdin
	s.mu.Unlock()
	if closed || stdin == nil {
		return errors.New("claude process stdin is closed")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err = stdin.Write(b)
	return err
}

func (s *wireSession) newRequestID() string {
	seq := s.nextReqSeq.Add(1)
	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	return fmt.Sprintf("req_%d_%s", seq, hex.EncodeToString(rnd[:]))
}

func (s *wireSession) sendControlRequest(ctx context.Context, request map[string]any, markInitWritten bool) (json.RawMessage, error) {
	reqID := s.newRequestID()
	replyCh := make(chan wireControlReply, 1)

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		if markInitWritten {
			s.initWritten.Do(func() { close(s.initWrittenCh) })
		}
		return nil, errors.New("claude session is closed")
	}
	s.pendingReqs[reqID] = replyCh
	s.mu.Unlock()

	envelope := map[string]any{
		"type":       "control_request",
		"request_id": reqID,
		"request":    request,
	}
	err := s.writeJSONLine(envelope)
	if markInitWritten {
		s.initWritten.Do(func() { close(s.initWrittenCh) })
	}
	if err != nil {
		s.mu.Lock()
		delete(s.pendingReqs, reqID)
		s.mu.Unlock()
		// If the process exited immediately (e.g. unknown CLI flag), wait briefly
		// for drainStderr + cmd.Wait so exit diagnostics are captured reliably.
		select {
		case <-s.doneCh:
			if exitErr := s.ExitErrorOrEOF(); exitErr != nil && !errors.Is(exitErr, io.EOF) {
				return nil, exitErr
			}
		case <-time.After(500 * time.Millisecond):
		case <-ctx.Done():
		}
		return nil, err
	}

	select {
	case rep := <-replyCh:
		if rep.transport != nil {
			if errors.Is(rep.transport, io.EOF) {
				if detail := s.StderrTail(); detail != "" {
					return nil, errors.New(detail)
				}
				return nil, errors.New("claude process closed before responding to control request")
			}
			return nil, rep.transport
		}
		if rep.subtype == "error" {
			if rep.errMsg != "" {
				return nil, errors.New(rep.errMsg)
			}
			return nil, errors.New("claude control request failed")
		}
		return rep.response, nil
	case <-s.doneCh:
		s.mu.Lock()
		delete(s.pendingReqs, reqID)
		exitErr := s.exitErr
		s.mu.Unlock()
		if exitErr != nil {
			return nil, exitErr
		}
		return nil, errors.New("claude process exited before responding to control request")
	case <-ctx.Done():
		s.mu.Lock()
		delete(s.pendingReqs, reqID)
		s.mu.Unlock()
		return nil, ctx.Err()
	}
}

func (s *wireSession) sendControlResponseSuccess(requestID string, payload any) {
	if s.isClosed() {
		return
	}
	_ = s.writeJSONLine(map[string]any{
		"type": "control_response",
		"response": map[string]any{
			"subtype":    "success",
			"request_id": requestID,
			"response":   payload,
		},
	})
}

func (s *wireSession) sendControlResponseError(requestID, errMsg, errCode string) {
	if s.isClosed() {
		return
	}
	resp := map[string]any{
		"subtype":    "error",
		"request_id": requestID,
		"error":      errMsg,
	}
	if errCode != "" {
		resp["error_code"] = errCode
	}
	_ = s.writeJSONLine(map[string]any{
		"type":     "control_response",
		"response": resp,
	})
}

// Initialize performs the Claude CLI control_request initialize handshake, registering
// hooks, systemPrompt/appendSystemPrompt, jsonSchema, and mcpServers, and capturing
// supported models from the response.
func (s *wireSession) Initialize(ctx context.Context) error {
	req := map[string]any{
		"subtype": "initialize",
	}

	if len(s.opts.SubagentModels) > 0 {
		modelsCopy := append([]provider.RoleModel(nil), s.opts.SubagentModels...)
		s.mu.Lock()
		s.hookCallbacks["hook_0"] = func(_ context.Context, input map[string]any, _ string) map[string]any {
			hookEventName, _ := input["hook_event_name"].(string)
			toolName, _ := input["tool_name"].(string)
			toolInput := provider.AsRecord(input["tool_input"])
			return provider.ApplyClaudeRoleHook(modelsCopy, hookEventName, toolName, toolInput)
		}
		s.mu.Unlock()

		req["hooks"] = map[string]any{
			"PreToolUse": []map[string]any{
				{
					"matcher":         "^(Agent|Task)$",
					"hookCallbackIds": []string{"hook_0"},
				},
			},
		}
	}

	if s.opts.JSONSchema != nil {
		req["jsonSchema"] = s.opts.JSONSchema
	}

	if trimmedAppend := strings.TrimSpace(s.opts.AppendSystemPrompt); trimmedAppend != "" {
		req["appendSystemPrompt"] = trimmedAppend
	} else {
		req["systemPrompt"] = []string{""}
	}

	expectMCPApplied := !s.opts.MCPServersViaArgv && len(s.opts.MCPServers) > 0
	if expectMCPApplied {
		req["mcpServers"] = s.opts.MCPServers
	}

	initCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		initCtx, cancel = context.WithTimeout(ctx, defaultInitTimeout)
		defer cancel()
	}

	rawResp, err := s.sendControlRequest(initCtx, req, true)
	if err != nil {
		s.initDoneOnce.Do(func() { close(s.initDoneCh) })
		return err
	}

	var parsed struct {
		Models                    []wireModelInfo   `json:"models"`
		MCPServersApplied         *bool             `json:"mcp_servers_applied"`
		ClaudeCodeVersion         string            `json:"claude_code_version"`
		PendingPermissionRequests []json.RawMessage `json:"pending_permission_requests"`
	}
	if len(rawResp) > 0 {
		_ = json.Unmarshal(rawResp, &parsed)
	}

	if expectMCPApplied && parsed.MCPServersApplied == nil {
		s.initDoneOnce.Do(func() { close(s.initDoneCh) })
		verNote := ""
		if parsed.ClaudeCodeVersion != "" {
			verNote = fmt.Sprintf(" (version %s)", parsed.ClaudeCodeVersion)
		}
		return fmt.Errorf("%w: This Claude Code%s is too old to read MCP servers over stdin; update Claude Code to 2.1.326 or newer", errMCPServersNotApplied, verNote)
	}

	if expectMCPApplied && parsed.MCPServersApplied != nil && !*parsed.MCPServersApplied && s.opts.Logger != nil {
		s.opts.Logger.Warn("Claude Code reported that it did not load the MCP servers sent in the initialize request")
	}

	seenModels := make(map[string]bool, len(parsed.Models))
	models := make([]string, 0, len(parsed.Models))
	for _, m := range parsed.Models {
		if m.Value != "" && !seenModels[m.Value] {
			seenModels[m.Value] = true
			models = append(models, m.Value)
		}
	}

	s.mu.Lock()
	s.models = models
	s.initialized = true
	s.mu.Unlock()
	s.initDoneOnce.Do(func() { close(s.initDoneCh) })

	for _, pendingRaw := range parsed.PendingPermissionRequests {
		s.dispatchControlRequestEnvelope(pendingRaw)
	}

	return nil
}

// SupportedModels returns deduplicated model IDs advertised in the initialize response.
func (s *wireSession) SupportedModels() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.models))
	copy(out, s.models)
	return out
}

// SendUserMessage writes a user prompt message frame over stdin (after initialize completes).
func (s *wireSession) SendUserMessage(text, sessionID string) error {
	select {
	case <-s.initDoneCh:
	case <-s.doneCh:
		return errors.New("claude process exited before user message could be sent")
	}
	return s.writeJSONLine(map[string]any{
		"type":       "user",
		"session_id": sessionID,
		"message": map[string]any{
			"role": "user",
			"content": []map[string]any{
				{"type": "text", "text": text},
			},
		},
		"parent_tool_use_id": nil,
	})
}

// Interrupt sends a control_request {subtype: "interrupt"} once initialize has completed.
func (s *wireSession) Interrupt(ctx context.Context) error {
	select {
	case <-s.initDoneCh:
	case <-s.doneCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, err := s.sendControlRequest(reqCtx, map[string]any{"subtype": "interrupt"}, false)
	return err
}

// ExitErrorOrEOF returns the process exit error if non-nil, otherwise io.EOF.
func (s *wireSession) ExitErrorOrEOF() error {
	s.mu.Lock()
	exitErr := s.exitErr
	s.mu.Unlock()
	if exitErr != nil {
		return exitErr
	}
	return io.EOF
}

// NextMessage returns the next non-control SDKMessage, or io.EOF / process exit error / ctx.Err().
func (s *wireSession) NextMessage(ctx context.Context) (SDKMessage, error) {
	// Prefer delivering already-buffered messages before reporting EOF/exit.
	select {
	case msg := <-s.msgCh:
		return msg, nil
	default:
	}

	select {
	case msg := <-s.msgCh:
		return msg, nil
	case <-s.doneCh:
		// Drain one more check in case a message arrived just before doneCh closed.
		select {
		case msg := <-s.msgCh:
			return msg, nil
		default:
		}
		return SDKMessage{}, s.ExitErrorOrEOF()
	case <-ctx.Done():
		return SDKMessage{}, ctx.Err()
	}
}

// Close terminates the Claude CLI subprocess and cancels all in-flight control requests.
func (s *wireSession) Close() {
	s.closeOnce.Do(func() {
		s.procCancel()

		s.mu.Lock()
		s.closed = true
		stdin := s.stdin
		cmd := s.cmd
		pendings := make([]chan wireControlReply, 0, len(s.pendingReqs))
		for id, ch := range s.pendingReqs {
			pendings = append(pendings, ch)
			delete(s.pendingReqs, id)
		}
		cancels := make([]context.CancelFunc, 0, len(s.inFlightReqs))
		for id, cancel := range s.inFlightReqs {
			cancels = append(cancels, cancel)
			delete(s.inFlightReqs, id)
		}
		s.mu.Unlock()

		for _, cancel := range cancels {
			cancel()
		}
		closeErr := errors.New("claude session closed")
		for _, ch := range pendings {
			select {
			case ch <- wireControlReply{transport: closeErr}:
			default:
			}
		}

		if stdin != nil {
			_ = stdin.Close()
		}
		if cmd != nil && cmd.Process != nil {
			_ = cmd.Process.Signal(syscall.SIGTERM)
			go func(proc *os.Process) {
				timer := time.NewTimer(sigkillGraceAfterSIGTERM)
				defer timer.Stop()
				select {
				case <-s.doneCh:
				case <-timer.C:
					_ = proc.Kill()
				}
			}(cmd.Process)
		}
	})
}

func (s *wireSession) handleStdoutLine(rawLine []byte) {
	trimmed := bytes.TrimSpace(rawLine)
	if len(trimmed) == 0 {
		return
	}

	var envelope struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(trimmed, &envelope); err != nil || envelope.Type == "" {
		if s.opts.Logger != nil {
			s.opts.Logger.Debug("Ignoring non-JSON Claude CLI stdout line")
		}
		return
	}

	switch envelope.Type {
	case "keep_alive", "transcript_mirror":
		return
	case "control_response":
		s.handleControlResponse(trimmed)
		return
	case "control_request":
		s.dispatchControlRequestEnvelope(trimmed)
		return
	case "control_cancel_request":
		s.handleControlCancel(trimmed)
		return
	}

	msg, skip := parseSDKMessage(trimmed)
	if skip {
		return
	}
	if msg.Type == "system" && msg.Subtype == "session_state_changed" {
		var st struct {
			State       string `json:"state"`
			SDKHostOnly bool   `json:"sdk_host_only"`
		}
		_ = json.Unmarshal(trimmed, &st)
		s.mu.Lock()
		s.sessionState = st.State
		s.mu.Unlock()
		if st.SDKHostOnly {
			return
		}
	}

	select {
	case s.msgCh <- msg:
	case <-s.procCtx.Done():
	}
}

func (s *wireSession) handleControlResponse(raw []byte) {
	var env struct {
		Response struct {
			Subtype   string          `json:"subtype"`
			RequestID string          `json:"request_id"`
			Response  json.RawMessage `json:"response"`
			Error     string          `json:"error"`
			ErrorCode string          `json:"error_code"`
		} `json:"response"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || env.Response.RequestID == "" {
		return
	}
	s.mu.Lock()
	ch, ok := s.pendingReqs[env.Response.RequestID]
	if ok {
		delete(s.pendingReqs, env.Response.RequestID)
	}
	s.mu.Unlock()
	if !ok {
		return
	}
	ch <- wireControlReply{
		subtype:  env.Response.Subtype,
		response: append(json.RawMessage(nil), env.Response.Response...),
		errMsg:   env.Response.Error,
		errCode:  env.Response.ErrorCode,
	}
}

func (s *wireSession) handleControlCancel(raw []byte) {
	var env struct {
		RequestID string `json:"request_id"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || env.RequestID == "" {
		return
	}
	s.mu.Lock()
	cancel, ok := s.inFlightReqs[env.RequestID]
	if ok {
		delete(s.inFlightReqs, env.RequestID)
	}
	s.mu.Unlock()
	if ok && cancel != nil {
		cancel()
	}
}

func (s *wireSession) dispatchControlRequestEnvelope(raw []byte) {
	var env struct {
		RequestID string          `json:"request_id"`
		Request   json.RawMessage `json:"request"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || env.RequestID == "" || len(env.Request) == 0 {
		return
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	if _, alreadyInFlight := s.inFlightReqs[env.RequestID]; alreadyInFlight {
		s.mu.Unlock()
		return
	}
	reqCtx, cancel := context.WithCancel(s.procCtx)
	s.inFlightReqs[env.RequestID] = cancel
	s.mu.Unlock()

	reqCopy := append(json.RawMessage(nil), env.Request...)
	go func() {
		defer func() {
			cancel()
			s.mu.Lock()
			delete(s.inFlightReqs, env.RequestID)
			s.mu.Unlock()
		}()
		s.handleIncomingControlRequest(reqCtx, env.RequestID, reqCopy)
	}()
}

func (s *wireSession) handleIncomingControlRequest(ctx context.Context, requestID string, rawReq json.RawMessage) {
	var head struct {
		Subtype string `json:"subtype"`
	}
	if err := json.Unmarshal(rawReq, &head); err != nil {
		s.sendControlResponseError(requestID, "Malformed control request", "invalid_request")
		return
	}

	if silentControlSubtypes[head.Subtype] {
		return
	}

	switch head.Subtype {
	case "can_use_tool":
		if s.opts.CanUseTool == nil {
			s.sendControlResponseError(requestID, "canUseTool callback is not provided.", "")
			return
		}
		var req struct {
			ToolName  string         `json:"tool_name"`
			Input     map[string]any `json:"input"`
			ToolUseID string         `json:"tool_use_id"`
		}
		if err := json.Unmarshal(rawReq, &req); err != nil {
			s.sendControlResponseError(requestID, "Malformed can_use_tool request", "")
			return
		}
		if req.Input == nil {
			req.Input = map[string]any{}
		}
		res, err := s.opts.CanUseTool(ctx, req.ToolName, req.Input, req.ToolUseID)
		if ctx.Err() != nil || s.isClosed() {
			return
		}
		if err != nil {
			s.sendControlResponseError(requestID, err.Error(), "")
			return
		}
		out := make(map[string]any, len(res)+1)
		for k, v := range res {
			out[k] = v
		}
		if req.ToolUseID != "" {
			out["toolUseID"] = req.ToolUseID
		}
		s.sendControlResponseSuccess(requestID, out)

	case "elicitation":
		if s.opts.OnElicitation == nil {
			if ctx.Err() == nil && !s.isClosed() {
				s.sendControlResponseSuccess(requestID, map[string]any{"action": "decline"})
			}
			return
		}
		var raw struct {
			ServerName      string          `json:"mcp_server_name"`
			Message         string          `json:"message"`
			Mode            string          `json:"mode"`
			URL             string          `json:"url"`
			ElicitationID   string          `json:"elicitation_id"`
			RequestedSchema json.RawMessage `json:"requested_schema"`
		}
		_ = json.Unmarshal(rawReq, &raw)
		normalized, _ := json.Marshal(map[string]any{
			"serverName":      raw.ServerName,
			"message":         raw.Message,
			"mode":            raw.Mode,
			"url":             raw.URL,
			"elicitationId":   raw.ElicitationID,
			"requestedSchema": raw.RequestedSchema,
		})
		res := s.opts.OnElicitation(ctx, normalized)
		if ctx.Err() != nil || s.isClosed() {
			return
		}
		s.sendControlResponseSuccess(requestID, res)

	case "hook_callback":
		select {
		case <-s.initWrittenCh:
		case <-ctx.Done():
			return
		case <-s.doneCh:
			return
		}
		if ctx.Err() != nil || s.isClosed() {
			return
		}
		var req struct {
			CallbackID string         `json:"callback_id"`
			ToolUseID  string         `json:"tool_use_id"`
			Input      map[string]any `json:"input"`
		}
		if err := json.Unmarshal(rawReq, &req); err != nil {
			s.sendControlResponseError(requestID, "Malformed hook_callback request", "")
			return
		}
		s.mu.Lock()
		cb, ok := s.hookCallbacks[req.CallbackID]
		s.mu.Unlock()
		if !ok {
			s.sendControlResponseError(requestID, "No hook callback found for ID: "+req.CallbackID, "")
			return
		}
		res := cb(ctx, req.Input, req.ToolUseID)
		if ctx.Err() != nil || s.isClosed() {
			return
		}
		if res == nil {
			res = map[string]any{}
		}
		s.sendControlResponseSuccess(requestID, res)

	default:
		s.sendControlResponseError(requestID, "Unsupported control request subtype: "+head.Subtype, "unsupported_request")
	}
}

func parseSDKMessage(raw []byte) (SDKMessage, bool) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return SDKMessage{}, true
	}

	getStr := func(key string) string {
		r, ok := fields[key]
		if !ok {
			return ""
		}
		var s string
		if json.Unmarshal(r, &s) == nil {
			return s
		}
		return ""
	}

	msg := SDKMessage{
		Type:            getStr("type"),
		Subtype:         getStr("subtype"),
		SessionID:       getStr("session_id"),
		ParentToolUseID: getStr("parent_tool_use_id"),
		ToolUseID:       getStr("tool_use_id"),
		SubagentType:    getStr("subagent_type"),
		Error:           getStr("error"),
		Result:          getStr("result"),
		Raw:             append(json.RawMessage(nil), raw...),
	}

	if r, ok := fields["is_error"]; ok {
		_ = json.Unmarshal(r, &msg.IsError)
	}
	if r, ok := fields["errors"]; ok {
		msg.HasErrors = true
		_ = json.Unmarshal(r, &msg.Errors)
	}
	if r, ok := fields["structured_output"]; ok {
		msg.HasStructuredOutput = true
		dec := json.NewDecoder(bytes.NewReader(r))
		dec.UseNumber()
		_ = dec.Decode(&msg.StructuredOutput)
	}
	if r, ok := fields["usage"]; ok {
		_ = json.Unmarshal(r, &msg.Usage)
	}
	if r, ok := fields["total_cost_usd"]; ok {
		_ = json.Unmarshal(r, &msg.TotalCostUSD)
	}
	if r, ok := fields["rate_limit_info"]; ok {
		_ = json.Unmarshal(r, &msg.RateLimitInfo)
	}
	if r, ok := fields["tool_use_result"]; ok {
		_ = json.Unmarshal(r, &msg.ToolUseResult)
	}
	if r, ok := fields["event"]; ok {
		_ = json.Unmarshal(r, &msg.Event)
	}
	if r, ok := fields["message"]; ok {
		var nested struct {
			Role    string            `json:"role"`
			Content []json.RawMessage `json:"content"`
		}
		if json.Unmarshal(r, &nested) == nil {
			blocks := make([]sdkContentBlock, 0, len(nested.Content))
			for _, rawBlk := range nested.Content {
				var blk struct {
					Type      string         `json:"type"`
					Text      string         `json:"text"`
					ID        string         `json:"id"`
					Name      string         `json:"name"`
					Input     map[string]any `json:"input"`
					ToolUseID string         `json:"tool_use_id"`
					IsError   bool           `json:"is_error"`
					Content   any            `json:"content"`
				}
				if json.Unmarshal(rawBlk, &blk) == nil {
					blocks = append(blocks, sdkContentBlock{
						Type:      blk.Type,
						Text:      blk.Text,
						ID:        blk.ID,
						Name:      blk.Name,
						Input:     blk.Input,
						ToolUseID: blk.ToolUseID,
						IsError:   blk.IsError,
						Content:   blk.Content,
					})
				}
			}
			msg.Message = &sdkNestedMessage{
				Role:    nested.Role,
				Content: blocks,
			}
		}
	}

	return msg, false
}
