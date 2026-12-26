package cursor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/config"
	"github.com/fibegg/fibe-agent-go/internal/provider"
	"github.com/fibegg/fibe-agent-go/internal/types"
)

const (
	cursorWorkspaceSubdir = "cursor_workspace"
	sessionMarkerFile     = ".cursor_session"
	cursorAPIKeyEnv       = "CURSOR_API_KEY"
	responsePreviewMax    = 200
	cursorAuthFile        = "auth.json"
)

var (
	cursorBaseBlockedArgs = []provider.ArgEntry{
		{Flag: "--print", Value: true},
		{Flag: "--force", Value: true},
		{Flag: "--output-format", Value: "stream-json"},
		{Flag: "--stream-partial-output", Value: true},
		{Flag: "--resume", Value: false},
		{Flag: "--output-json", Value: false},
		{Flag: "-p", Value: false},
	}

	todoToolRe    = regexp.MustCompile(`(?i)^(?:todoWrite|writeTodos)ToolCall$`)
	fileToolRe    = regexp.MustCompile(`(?i)read|write|edit|delete|file`)
	loginURLRe    = regexp.MustCompile(`https://cursor\.com/loginDeepControl[^\s]+`)
	cursorModelRe = regexp.MustCompile(`^([a-z0-9][a-z0-9._-]*)(?:\s+-\s+\S.*)?$`)
)

func getCursorBinName() string {
	if runtime.GOOS == "windows" {
		return "cursor-agent.cmd"
	}
	return "cursor-agent"
}

func getCursorHome() string {
	return config.CursorConfigHome()
}

func getCursorCommand() string {
	if v := strings.TrimSpace(os.Getenv("CURSOR_AGENT_BIN")); v != "" {
		return v
	}
	return getCursorBinName()
}

// ExecJSONState tracks streaming state across Cursor stream-json lines.
type ExecJSONState struct {
	ErrorResult         string
	LastAssistantChunk  string
	HasStartedReasoning bool
	HasEmittedOutput    bool
	HasPartialOutput    bool
	TerminalSuccess     bool
}

// ExecJSONHandlers receives parsed events from HandleCursorExecJSONLine.
type ExecJSONHandlers struct {
	OnToolProgress   func(provider.ToolProgressUpdate)
	OnPlan           func(any)
	OnChunk          func(string)
	OnReasoningStart func()
	OnReasoningChunk func(string)
	OnReasoningEnd   func()
	OnTool           func(provider.ToolEvent)
	OnUsage          func(types.TokenUsage)
	OnSessionID      func(string)
	OnProviderTokens func(*types.SessionUsageMetrics)
}

func preview(text string) string {
	if text == "" {
		return ""
	}
	runes := []rune(text)
	if len(runes) > responsePreviewMax {
		return string(runes[:responsePreviewMax]) + "…"
	}
	return text
}

func extractFirstToolCall(raw json.RawMessage) (string, map[string]any) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil {
		return "", nil
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return "", nil
	}
	if !dec.More() {
		return "", nil
	}
	kTok, err := dec.Token()
	if err != nil {
		return "", nil
	}
	toolName, ok := kTok.(string)
	if !ok {
		return "", nil
	}
	var entry map[string]any
	if err := dec.Decode(&entry); err != nil {
		return toolName, nil
	}
	args, _ := entry["args"].(map[string]any)
	return toolName, args
}

func strFromMap(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if s, ok := m[key].(string); ok {
		return s
	}
	return ""
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

type cursorStreamEvent struct {
	Type    string `json:"type"`
	Subtype string `json:"subtype"`
	Session string `json:"session_id"`
	Message *struct {
		Role    string `json:"role"`
		Content []struct {
			Type string  `json:"type"`
			Text *string `json:"text"`
		} `json:"content"`
	} `json:"message"`
	ToolCall    json.RawMessage `json:"tool_call"`
	CallID      string          `json:"call_id"`
	Result      *string         `json:"result"`
	Error       string          `json:"error"`
	Model       string          `json:"model"`
	TimestampMs *float64        `json:"timestamp_ms"`
	ModelCallID string          `json:"model_call_id"`
	IsError     bool            `json:"is_error"`
	Usage       *struct {
		InputTokens       *float64 `json:"inputTokens"`
		OutputTokens      *float64 `json:"outputTokens"`
		CachedInputTokens *float64 `json:"cachedInputTokens"`
	} `json:"usage"`
}

// HandleCursorExecJSONLine parses one line from `cursor-agent --output-format stream-json`.
func HandleCursorExecJSONLine(line string, state *ExecJSONState, handlers ExecJSONHandlers) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return
	}

	startReasoning := func() {
		if state.HasStartedReasoning {
			return
		}
		state.HasStartedReasoning = true
		if handlers.OnReasoningStart != nil {
			handlers.OnReasoningStart()
		}
	}

	endReasoning := func() {
		if !state.HasStartedReasoning {
			return
		}
		if handlers.OnReasoningEnd != nil {
			handlers.OnReasoningEnd()
		}
		state.HasStartedReasoning = false
	}

	var event cursorStreamEvent
	if err := json.Unmarshal([]byte(trimmed), &event); err != nil {
		cleaned := types.StripANSI(trimmed)
		if cleaned != "" {
			state.HasEmittedOutput = true
			if handlers.OnChunk != nil {
				handlers.OnChunk(cleaned)
			}
		}
		return
	}

	if event.Session != "" && handlers.OnSessionID != nil {
		handlers.OnSessionID(event.Session)
	}

	if event.Type == "system" && event.Subtype == "init" {
		startReasoning()
		if event.Model != "" && handlers.OnReasoningChunk != nil {
			handlers.OnReasoningChunk("Model: " + event.Model + "\n")
		}
		return
	}

	if event.Type == "assistant" {
		startReasoning()
		var textBuilder strings.Builder
		if event.Message != nil {
			for _, part := range event.Message.Content {
				if part.Type == "text" && part.Text != nil {
					textBuilder.WriteString(*part.Text)
				}
			}
		}
		text := textBuilder.String()
		if text == "" {
			return
		}
		// Partial streams also flush buffered and complete messages; skip duplicates.
		if event.ModelCallID != "" {
			return
		}
		if event.TimestampMs != nil {
			state.HasPartialOutput = true
		} else if state.HasPartialOutput || text == state.LastAssistantChunk {
			return
		}
		state.LastAssistantChunk = text
		if strings.TrimSpace(text) != "" {
			state.HasEmittedOutput = true
		}
		if handlers.OnReasoningChunk != nil {
			p := preview(text)
			if p == "" {
				p = text
			}
			handlers.OnReasoningChunk(p)
		}
		if handlers.OnChunk != nil {
			handlers.OnChunk(text)
		}
		return
	}

	if event.Type == "tool_call" && (event.Subtype == "started" || event.Subtype == "completed") {
		name, args := extractFirstToolCall(event.ToolCall)
		if name != "" && todoToolRe.MatchString(name) && args != nil && !event.IsError && event.Error == "" {
			if todos, ok := args["todos"].([]any); ok && handlers.OnPlan != nil {
				handlers.OnPlan(todos)
			}
		}
		id := firstNonEmpty(event.CallID, strFromMap(args, "toolCallId"))
		if id != "" && handlers.OnToolProgress != nil {
			status := "running"
			if event.IsError || event.Error != "" {
				status = "failed"
			} else if event.Subtype == "completed" {
				status = "completed"
			}
			handlers.OnToolProgress(provider.ToolProgressUpdate{
				ID:      id,
				Name:    name,
				Query:   firstNonEmpty(strFromMap(args, "query"), strFromMap(args, "pattern")),
				Role:    firstNonEmpty(strFromMap(args, "subagentType"), strFromMap(args, "subagent_type")),
				Status:  status,
				Path:    firstNonEmpty(strFromMap(args, "path"), strFromMap(args, "filePath")),
				Command: strFromMap(args, "command"),
			})
		}
	}

	if event.Type == "tool_call" && event.Subtype == "started" {
		startReasoning()
		name, args := extractFirstToolCall(event.ToolCall)
		toolName := name
		if toolName == "" {
			toolName = "tool"
		}
		pathVal := firstNonEmpty(strFromMap(args, "path"), strFromMap(args, "filePath"))
		commandVal := strFromMap(args, "command")
		isFileTool := fileToolRe.MatchString(toolName)
		state.HasEmittedOutput = true

		if handlers.OnReasoningChunk != nil {
			suffix := ""
			if pathVal != "" {
				suffix = ": " + pathVal
			} else if commandVal != "" {
				suffix = ": " + commandVal
			}
			handlers.OnReasoningChunk(toolName + suffix + "\n")
		}
		if handlers.OnTool != nil {
			if isFileTool && pathVal != "" {
				displayName := toolName
				parts := strings.FieldsFunc(pathVal, func(r rune) bool { return r == '/' || r == '\\' })
				if len(parts) > 0 {
					displayName = parts[len(parts)-1]
				}
				handlers.OnTool(provider.ToolEvent{
					Kind:    "file_created",
					Name:    displayName,
					Path:    pathVal,
					Summary: toolName,
				})
			} else {
				var summary string
				details := "{}"
				if args != nil {
					if b, err := json.Marshal(args); err == nil {
						summary = preview(string(b))
						details = string(b)
					}
				}
				handlers.OnTool(provider.ToolEvent{
					Kind:    "tool_call",
					Name:    toolName,
					Path:    pathVal,
					Command: commandVal,
					Summary: summary,
					Details: details,
				})
			}
		}
		return
	}

	if event.Type == "result" {
		endReasoning()
		state.TerminalSuccess = event.Subtype == "success" && !event.IsError
		if event.Usage != nil && handlers.OnProviderTokens != nil {
			var inVal, outVal, cachedVal any
			if event.Usage.InputTokens != nil {
				inVal = *event.Usage.InputTokens
			}
			if event.Usage.OutputTokens != nil {
				outVal = *event.Usage.OutputTokens
			}
			if event.Usage.CachedInputTokens != nil {
				cachedVal = *event.Usage.CachedInputTokens
			}
			handlers.OnProviderTokens(provider.BuildSessionUsage(inVal, outVal, cachedVal, nil))
		}
		if !state.TerminalSuccess {
			resStr := ""
			if event.Result != nil {
				resStr = *event.Result
			}
			state.ErrorResult += firstNonEmpty(event.Error, resStr, "Cursor returned an unsuccessful result.")
			return
		}
		if event.Result != nil && strings.TrimSpace(*event.Result) != "" {
			state.HasEmittedOutput = true
		}
		if event.Result != nil && state.LastAssistantChunk == "" && handlers.OnChunk != nil {
			handlers.OnChunk(*event.Result)
		}
		if handlers.OnUsage != nil {
			inTok, outTok := 0, 0
			if event.Usage != nil {
				if event.Usage.InputTokens != nil {
					inTok = int(*event.Usage.InputTokens)
				}
				if event.Usage.OutputTokens != nil {
					outTok = int(*event.Usage.OutputTokens)
				}
			}
			handlers.OnUsage(types.TokenUsage{
				InputTokens:  inTok,
				OutputTokens: outTok,
			})
		}
		return
	}

	if event.Type == "error" {
		endReasoning()
		msg := event.Error
		if msg == "" {
			msg = "Unknown cursor error"
		}
		state.ErrorResult += msg
		if strings.TrimSpace(msg) != "" {
			state.HasEmittedOutput = true
		}
		if handlers.OnChunk != nil {
			handlers.OnChunk("⚠️ " + msg)
		}
		return
	}
}

// Strategy implements the Cursor CLI (`cursor-agent`) provider strategy matching cursor.strategy.ts.
type Strategy struct {
	provider.BaseCLI

	mu            sync.Mutex
	authEpoch     uint64
	activeAuthCmd *exec.Cmd
	currentConn   provider.AuthConnection
}

var _ provider.Strategy = (*Strategy)(nil)

// New creates a new CursorStrategy instance.
func New(useAPITokenMode bool, dataDir provider.ConversationDataDirProvider) *Strategy {
	return &Strategy{
		BaseCLI: provider.NewBaseCLI("CursorStrategy", useAPITokenMode, dataDir),
	}
}

func (s *Strategy) getCursorHomeForSession() string {
	return getCursorHome()
}

func (s *Strategy) GetWorkingDir() string {
	if s.DataDir != nil {
		return filepath.Join(s.DataDir.GetConversationDataDir(), cursorWorkspaceSubdir)
	}
	cwd, _ := os.Getwd()
	return filepath.Join(cwd, cursorWorkspaceSubdir)
}

func (s *Strategy) PrepareWorkingDir() {
	_ = os.MkdirAll(s.GetWorkingDir(), 0o755)
}

func (s *Strategy) getSessionMarkerPath() string {
	return filepath.Join(s.GetWorkingDir(), sessionMarkerFile)
}

func (s *Strategy) getAuthFilePath() string {
	return filepath.Join(s.getCursorHomeForSession(), cursorAuthFile)
}

func (s *Strategy) getStoredAPIKey() string {
	raw, err := os.ReadFile(s.getAuthFilePath())
	if err != nil {
		return ""
	}
	var parsed map[string]any
	if json.Unmarshal(raw, &parsed) != nil {
		return ""
	}
	if v, ok := parsed["api_key"].(string); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	if v, ok := parsed["token"].(string); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return ""
}

func (s *Strategy) isAuthenticated() bool {
	return strings.TrimSpace(os.Getenv(cursorAPIKeyEnv)) != "" ||
		strings.TrimSpace(os.Getenv("CURSOR_AUTH_TOKEN")) != "" ||
		s.getStoredAPIKey() != ""
}

func (s *Strategy) buildCursorEnv(extra ...map[string]string) []string {
	overrides := map[string]string{
		"CURSOR_CONFIG_HOME": s.getCursorHomeForSession(),
	}
	for k, v := range s.GetProviderRuntimeEnv() {
		overrides[k] = v
	}
	for _, m := range extra {
		for k, v := range m {
			overrides[k] = v
		}
	}
	if strings.TrimSpace(os.Getenv(cursorAPIKeyEnv)) == "" && strings.TrimSpace(overrides[cursorAPIKeyEnv]) == "" {
		if storedKey := s.getStoredAPIKey(); storedKey != "" {
			overrides[cursorAPIKeyEnv] = storedKey
		}
	}
	return provider.MergeEnv(os.Environ(), overrides)
}

func (s *Strategy) ProviderUsageCredentialFiles() []string {
	if strings.TrimSpace(os.Getenv(cursorAPIKeyEnv)) != "" {
		return []string{}
	}
	return []string{s.getAuthFilePath()}
}

func (s *Strategy) cursorUsage(status string) types.ProviderUsageSnapshot {
	raw := strings.TrimSpace(os.Getenv(cursorAPIKeyEnv)) != "" || s.getStoredAPIKey() != ""
	authMode := "unknown"
	if raw {
		authMode = "api_key"
	} else if strings.TrimSpace(os.Getenv("CURSOR_AUTH_TOKEN")) != "" {
		authMode = "oauth"
	}
	snap := provider.NewUsageSnapshot("cursor", authMode)
	snap.Status = status
	return snap
}

func (s *Strategy) RefreshProviderUsage(ctx context.Context, _ *types.ProviderUsageSnapshot, _ *provider.UsageRefreshContext) (*types.ProviderUsageSnapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.isAuthenticated() {
		snap := s.cursorUsage("healthy")
		return &snap, nil
	}
	status := provider.AsRecord(provider.ReadUsageCommand(
		ctx,
		getCursorCommand(),
		[]string{"status", "--format", "json"},
		"",
		s.buildCursorEnv(),
		4*time.Second,
	))
	if auth, ok := status["isAuthenticated"].(bool); ok {
		if auth {
			snap := provider.NewUsageSnapshot("cursor", "oauth")
			snap.Status = "healthy"
			return &snap, nil
		}
		snap := s.cursorUsage("auth_required")
		return &snap, nil
	}
	snap := s.cursorUsage("unknown")
	return &snap, nil
}

func (s *Strategy) readSessionID() string {
	raw, err := os.ReadFile(s.getSessionMarkerPath())
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func (s *Strategy) writeSessionID(sessionID string) {
	_ = os.MkdirAll(s.GetWorkingDir(), 0o755)
	_ = os.WriteFile(s.getSessionMarkerPath(), []byte(sessionID), 0o600)
}

func (s *Strategy) clearSessionID() {
	_ = provider.RemoveIfExists(s.getSessionMarkerPath())
}

func (s *Strategy) ClearSession() error {
	s.ConsumePendingMessages()
	return provider.RemoveIfExists(s.getSessionMarkerPath())
}

func (s *Strategy) GetModelArgs(model string) []string {
	if model == "" || model == "undefined" {
		return nil
	}
	return []string{"--model", model}
}

// BuildExecArgs constructs the cursor-agent CLI argument slice.
func (s *Strategy) BuildExecArgs(prompt, model, sessionID string) []string {
	modelArgs := s.GetModelArgs(model)
	blocked := make([]provider.ArgEntry, 0, len(cursorBaseBlockedArgs)+1)
	blocked = append(blocked, cursorBaseBlockedArgs...)
	if len(modelArgs) > 0 {
		blocked = append(blocked, provider.ArgEntry{Flag: "--model", Value: false})
	}
	providerTokens := provider.BuildProviderArgs(provider.ProviderArgsConfig{
		BlockedArgs: blocked,
	})
	args := make([]string, 0, len(modelArgs)+len(providerTokens)+4)
	args = append(args, modelArgs...)
	args = append(args, providerTokens...)
	if sessionID != "" {
		args = append(args, "--resume", sessionID)
	}
	args = append(args, "--", prompt)
	return args
}

func (s *Strategy) HasNativeSessionSupport() bool {
	return s.readSessionID() != ""
}

func (s *Strategy) EnsureSettings() {
	_ = os.MkdirAll(s.getCursorHomeForSession(), 0o755)
}

func (s *Strategy) ExecuteAuth(conn provider.AuthConnection) {
	s.mu.Lock()
	s.cancelAuthLocked()
	epoch := s.authEpoch
	s.currentConn = conn
	s.mu.Unlock()

	if s.isAuthenticated() {
		s.mu.Lock()
		active := s.authEpoch == epoch
		if active {
			s.currentConn = nil
		}
		s.mu.Unlock()
		if active && conn != nil {
			conn.SendAuthSuccess()
		}
		return
	}
	if s.UseAPITokenMode {
		if conn != nil {
			conn.SendAuthManualToken()
		}
		return
	}

	s.EnsureSettings()
	cmd := exec.Command(getCursorCommand(), "login")
	cmd.Env = s.buildCursorEnv(map[string]string{"NO_OPEN_BROWSER": "1"})
	cmd.Stdin = nil
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		s.handleLoginStartErr(epoch, conn)
		return
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		s.handleLoginStartErr(epoch, conn)
		return
	}
	// Publish the command and its cancel hook as one operation. An older
	// preparation must not start a child after cancellation or replacement.
	s.mu.Lock()
	if epoch != s.authEpoch {
		s.mu.Unlock()
		_ = stdout.Close()
		_ = stderr.Close()
		return
	}
	if err := cmd.Start(); err != nil {
		s.mu.Unlock()
		s.handleLoginStartErr(epoch, conn)
		return
	}

	s.activeAuthCmd = cmd

	var stateMu sync.Mutex
	timer := time.AfterFunc(6*time.Minute, func() {
		s.mu.Lock()
		if s.activeAuthCmd != cmd {
			s.mu.Unlock()
			return
		}
		s.activeAuthCmd = nil
		s.currentConn = nil
		s.SetAuthCancel(nil)
		s.mu.Unlock()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		if conn != nil {
			conn.SendError("Cursor sign-in timed out. Please try again.")
		}
	})

	s.SetAuthCancel(func() {
		timer.Stop()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	})
	s.mu.Unlock()

	var output strings.Builder
	sentURL := false
	readOutput := func(r io.Reader, wg *sync.WaitGroup) {
		defer wg.Done()
		buf := make([]byte, 4096)
		for {
			n, rErr := r.Read(buf)
			if n > 0 {
				cleaned := s.StripANSI(string(buf[:n]))
				stateMu.Lock()
				output.WriteString(cleaned)
				var url string
				if !sentURL {
					if m := loginURLRe.FindString(output.String()); m != "" {
						sentURL = true
						url = m
					}
				}
				stateMu.Unlock()
				if url != "" && conn != nil {
					s.mu.Lock()
					active := s.activeAuthCmd == cmd
					s.mu.Unlock()
					if active {
						conn.SendAuthURLGenerated(url)
					}
				}
			}
			if rErr != nil {
				return
			}
		}
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go readOutput(stdout, &wg)
	go readOutput(stderr, &wg)

	go func() {
		wg.Wait()
		waitErr := cmd.Wait()
		timer.Stop()

		s.mu.Lock()
		if s.activeAuthCmd != cmd {
			// Cancelled or started again: the connection belongs to the new sign-in.
			s.mu.Unlock()
			return
		}
		s.activeAuthCmd = nil
		s.currentConn = nil
		s.SetAuthCancel(nil)
		s.mu.Unlock()

		if conn == nil {
			return
		}
		if waitErr == nil {
			conn.SendAuthSuccess()
		} else {
			conn.SendError("Cursor sign-in did not complete.")
		}
	}()
}

func (s *Strategy) handleLoginStartErr(epoch uint64, conn provider.AuthConnection) {
	s.mu.Lock()
	same := s.authEpoch == epoch
	if same {
		s.currentConn = nil
	}
	s.mu.Unlock()
	if same && conn != nil {
		conn.SendError("Could not start Cursor sign-in.")
	}
}

func (s *Strategy) SubmitAuthCode(code string) {
	trimmed := strings.TrimSpace(code)
	s.mu.Lock()
	conn := s.currentConn
	s.mu.Unlock()
	if trimmed == "" {
		if conn != nil {
			conn.SendAuthStatus("unauthenticated")
		}
		return
	}
	s.EnsureSettings()
	data, _ := json.Marshal(map[string]string{"api_key": trimmed})
	_ = os.WriteFile(s.getAuthFilePath(), data, 0o600)
	s.mu.Lock()
	s.currentConn = nil
	s.mu.Unlock()
	if conn != nil {
		conn.SendAuthSuccess()
	}
}

func (s *Strategy) CancelAuth() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancelAuthLocked()
}

func (s *Strategy) cancelAuthLocked() {
	s.authEpoch++
	s.activeAuthCmd = nil
	s.currentConn = nil
	s.BaseCLI.CancelAuth()
}

func (s *Strategy) ClearCredentials() {
	_ = os.Remove(s.getAuthFilePath())
	s.clearSessionID()
}

func (s *Strategy) ExecuteLogout(conn provider.LogoutConnection) {
	s.CancelAuth()
	s.ClearCredentials()
	if s.UseAPITokenMode {
		if conn != nil {
			conn.SendLogoutSuccess()
		}
		return
	}

	cmd := exec.Command(getCursorCommand(), "logout")
	cmd.Env = s.buildCursorEnv()
	cmd.Stdin = nil
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		if conn != nil {
			conn.SendError("Could not start Cursor logout.")
		}
		return
	}

	var mu sync.Mutex
	timedOut := false
	timer := time.AfterFunc(15*time.Second, func() {
		mu.Lock()
		timedOut = true
		mu.Unlock()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		if conn != nil {
			conn.SendError("Cursor logout timed out.")
		}
	})

	go func() {
		waitErr := cmd.Wait()
		timer.Stop()
		mu.Lock()
		wasTimedOut := timedOut
		mu.Unlock()
		if wasTimedOut || conn == nil {
			return
		}
		if waitErr == nil {
			conn.SendLogoutSuccess()
		} else {
			conn.SendError("Cursor logout did not complete.")
		}
	}()
}

func (s *Strategy) CheckAuthStatus(ctx context.Context) (bool, error) {
	if s.isAuthenticated() {
		return true, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	checkCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	cmd := exec.CommandContext(checkCtx, getCursorCommand(), "status", "--format", "json")
	cmd.Env = s.buildCursorEnv()
	cmd.Stdin = nil
	out, err := cmd.Output()
	if err != nil {
		return false, ctx.Err()
	}
	var status struct {
		IsAuthenticated bool `json:"isAuthenticated"`
	}
	if json.Unmarshal(out, &status) != nil {
		return false, nil
	}
	return status.IsAuthenticated, nil
}

func (s *Strategy) ListModels(ctx context.Context) ([]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	listCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	cmd := exec.CommandContext(listCtx, getCursorCommand(), "models")
	cmd.Env = s.buildCursorEnv()
	cmd.Stdin = nil
	out, err := cmd.Output()
	if err != nil {
		return []string{}, nil
	}
	cleaned := s.StripANSI(string(out))
	seen := make(map[string]bool)
	models := make([]string, 0)
	for _, line := range strings.Split(cleaned, "\n") {
		m := cursorModelRe.FindStringSubmatch(strings.TrimSpace(line))
		if len(m) < 2 || seen[m[1]] {
			continue
		}
		seen[m[1]] = true
		models = append(models, m[1])
	}
	return models, nil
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
	s.EnsureSettings()

	playgroundDir := s.GetWorkingDir()
	_ = os.MkdirAll(playgroundDir, 0o755)

	effectivePrompt := s.BuildPromptWithPending(prompt, systemPrompt)
	existingSessionID := s.readSessionID()
	args := s.BuildExecArgs(effectivePrompt, model, existingSessionID)

	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	cmd := provider.NewStreamCommand(streamCtx, getCursorCommand(), args...)
	cmd.Dir = playgroundDir
	cmd.Env = s.buildCursorEnv()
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
	var lineBuffer string
	jsonState := &ExecJSONState{}
	var capturedSessionID string
	var providerTokens *types.SessionUsageMetrics

	var handlers ExecJSONHandlers
	handlers.OnChunk = onChunk
	if callbacks != nil {
		handlers.OnReasoningStart = callbacks.OnReasoningStart
		handlers.OnReasoningChunk = callbacks.OnReasoningChunk
		handlers.OnReasoningEnd = callbacks.OnReasoningEnd
		handlers.OnTool = callbacks.OnTool
		handlers.OnToolProgress = callbacks.OnToolProgress
		handlers.OnPlan = callbacks.OnPlan
		handlers.OnUsage = callbacks.OnUsage
	}
	handlers.OnProviderTokens = func(tokens *types.SessionUsageMetrics) {
		mu.Lock()
		providerTokens = tokens
		mu.Unlock()
	}
	handlers.OnSessionID = func(sid string) {
		mu.Lock()
		capturedSessionID = sid
		mu.Unlock()
	}

	handleJSONLine := func(raw string) {
		HandleCursorExecJSONLine(raw, jsonState, handlers)
		if jsonState.ErrorResult != "" {
			mu.Lock()
			errorResult.WriteString(jsonState.ErrorResult)
			mu.Unlock()
			jsonState.ErrorResult = ""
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
				lineBuffer += string(buf[:n])
				lines := strings.Split(lineBuffer, "\n")
				lineBuffer = lines[len(lines)-1]
				for _, l := range lines[:len(lines)-1] {
					handleJSONLine(l)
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
				cleaned := s.StripANSI(string(buf[:n]))
				mu.Lock()
				errorResult.WriteString(cleaned)
				mu.Unlock()
			}
			if rErr != nil {
				return
			}
		}
	}()

	wg.Wait()
	waitErr := cmd.Wait()

	if strings.TrimSpace(lineBuffer) != "" {
		handleJSONLine(lineBuffer)
	}

	exitCode := 0
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			if s.WasStreamInterrupted() || ctx.Err() != nil {
				return provider.ErrInterrupted
			}
			return waitErr
		}
	}

	errText := errorResult.String()
	var failure *types.ProviderFailure
	if !jsonState.TerminalSuccess || exitCode != 0 {
		failure = types.DetectProviderFailure(errText)
	}
	var quotaError *string
	if failure != nil {
		if failure.Kind == "quota" {
			q := "quota exhausted"
			quotaError = &q
		} else if failure.Kind == "rate_limit" {
			q := "rate limit reached"
			quotaError = &q
		}
	}
	if (providerTokens != nil || jsonState.TerminalSuccess || quotaError != nil) && callbacks != nil && callbacks.OnProviderUsage != nil {
		status := "unknown"
		if quotaError != nil {
			status = "exhausted"
		} else if jsonState.TerminalSuccess {
			status = "healthy"
		}
		snap := s.cursorUsage(status)
		snap.SessionUsage = providerTokens
		snap.QuotaError = quotaError
		callbacks.OnProviderUsage(snap)
	}

	if s.WasStreamInterrupted() || ctx.Err() != nil {
		return provider.ErrInterrupted
	}

	shouldInspectFailure := exitCode != 0 || !jsonState.HasEmittedOutput || strings.TrimSpace(errText) != ""
	if shouldInspectFailure {
		if authErr := types.DetectProviderAuthFailure("Cursor", errText); authErr != nil {
			return authErr
		}
	}

	if exitCode == 0 {
		if !jsonState.TerminalSuccess || !jsonState.HasEmittedOutput {
			if existingSessionID == "" {
				s.clearSessionID()
			}
			msg := strings.TrimSpace(errText)
			if msg == "" {
				msg = "Cursor stream ended without a successful result or returned no output. Session not saved to prevent corruption."
			}
			return errors.New(msg)
		}
		if capturedSessionID != "" {
			s.writeSessionID(capturedSessionID)
		}
		return nil
	}

	msg := strings.TrimSpace(errText)
	if msg == "" {
		msg = "Cursor agent exited with a non-zero status"
	}
	if s.MissingSessionError(msg) {
		s.clearSessionID()
	}
	return errors.New(msg)
}
