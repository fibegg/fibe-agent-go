package codex

import (
	"bufio"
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
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/provider"
	"github.com/fibegg/fibe-agent-go/internal/types"
)

const (
	codexWorkspaceSubdir           = "codex_workspace"
	sessionMarkerFile              = ".codex_session"
	openAIAPIKeyEnv                = "OPENAI_API_KEY"
	responsePreviewMax             = 200
	codexAppServerRequestTimeout   = 120 * time.Second
	codexAppServerSteerTimeout     = 5 * time.Second
	codexAppServerTurnTimeout      = 60 * time.Minute
	codexAppServerCompactTimeout   = 180 * time.Second
	codexAppServerRefreshDeadline  = 4 * time.Second
	codexInterruptGraceBeforeClose = 50 * time.Millisecond
)

var (
	codexProviderArgsConfig = provider.ProviderArgsConfig{
		DefaultArgs: []provider.ArgEntry{
			{Flag: "--color", Value: "never"},
		},
		BlockedArgs: []provider.ArgEntry{
			{Flag: "--dangerously-bypass-approvals-and-sandbox", Value: true},
			{Flag: "--json", Value: true},
			{Flag: "--color", Value: "never"},
		},
	}

	codexReasoningEfforts = map[string]bool{
		"none":    true,
		"minimal": true,
		"low":     true,
		"medium":  true,
		"high":    true,
		"xhigh":   true,
		"max":     true,
		"ultra":   true,
	}

	ansiCSIRe     = regexp.MustCompile(`\x1b\[[0-9;]*[a-zA-Z]`)
	ansiColorRe   = regexp.MustCompile(`\x1b\[[0-9;]*m`)
	authURLRe     = regexp.MustCompile(`https://[^\s"'> ]+`)
	deviceCodeRe  = regexp.MustCompile(`\b([A-Z0-9]{3,5}-[A-Z0-9]{3,5})\b`)
	resumeBackoff = []time.Duration{
		100 * time.Millisecond,
		200 * time.Millisecond,
		400 * time.Millisecond,
		800 * time.Millisecond,
		1600 * time.Millisecond,
	}
)

type codexRPCClient interface {
	Request(ctx context.Context, method string, params any, timeout ...time.Duration) (json.RawMessage, error)
	Notify(method string, params any) error
	OnNotification(fn func(provider.JSONLineRPCMessage)) func()
	OnClose(fn func(error)) func()
	Close(sig ...syscall.Signal)
}

var (
	_ provider.Strategy = (*OpenaiCodexStrategy)(nil)
	_ codexRPCClient    = (*provider.JSONLineRPCProcess)(nil)
)

func getCodexHome() string {
	if v, ok := os.LookupEnv("CODEX_HOME"); ok {
		return v
	}
	if v, ok := os.LookupEnv("SESSION_DIR"); ok {
		return v
	}
	home := os.Getenv("HOME")
	if home == "" {
		home = "/home/node"
	}
	return filepath.Join(home, ".codex")
}

func getCodexCommand() string {
	if v := strings.TrimSpace(os.Getenv("CODEX_BIN")); v != "" {
		return v
	}
	binName := "codex"
	if runtime.GOOS == "windows" {
		binName = "codex.cmd"
	}
	if cwd, err := os.Getwd(); err == nil {
		localBin := filepath.Join(cwd, "node_modules", ".bin", binName)
		if _, err := os.Stat(localBin); err == nil {
			return localBin
		}
		localBinUnix := filepath.Join(cwd, "node_modules", ".bin", "codex")
		if _, err := os.Stat(localBinUnix); err == nil {
			return localBinUnix
		}
	}
	return "codex"
}

func hasNonEmptyString(v any) bool {
	s, ok := v.(string)
	return ok && strings.TrimSpace(s) != ""
}

func hasCodexAuth(auth any) bool {
	root, ok := auth.(map[string]any)
	if !ok || root == nil {
		return false
	}
	for _, key := range []string{"access_token", "token", "api_key", "OPENAI_API_KEY"} {
		if hasNonEmptyString(root[key]) {
			return true
		}
	}
	if tokens, ok := root["tokens"].(map[string]any); ok && tokens != nil {
		for _, key := range []string{"access_token", "token", "api_key", "id_token", "refresh_token"} {
			if hasNonEmptyString(tokens[key]) {
				return true
			}
		}
	}
	if apiKey, ok := root["OPENAI_API_KEY"].(map[string]any); ok && apiKey != nil {
		for _, key := range []string{"api_key", "token", "value"} {
			if hasNonEmptyString(apiKey[key]) {
				return true
			}
		}
	}
	return false
}

func codexAPIKeyAuth(apiKey string) map[string]string {
	return map[string]string{
		"auth_mode":      "apikey",
		"OPENAI_API_KEY": apiKey,
	}
}

func extractCodexAPIKey(auth any) string {
	root, ok := auth.(map[string]any)
	if !ok || root == nil {
		return ""
	}
	for _, key := range []string{"OPENAI_API_KEY", "api_key", "token"} {
		if s, ok := root[key].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	if nested, ok := root["OPENAI_API_KEY"].(map[string]any); ok && nested != nil {
		for _, key := range []string{"api_key", "token", "value"} {
			if s, ok := nested[key].(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

func stripANSICSI(s string) string {
	return ansiCSIRe.ReplaceAllString(s, "")
}

func sliceRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

func fileBaseName(p string) string {
	parts := strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' })
	if len(parts) == 0 {
		return "file"
	}
	last := parts[len(parts)-1]
	if last == "" {
		return "file"
	}
	return last
}

func useAppServerTransport() bool {
	for _, envKey := range []string{"CODEX_AGENT_TRANSPORT", "CODEX_TRANSPORT"} {
		explicit := strings.ToLower(strings.TrimSpace(os.Getenv(envKey)))
		switch explicit {
		case "exec", "cli":
			return false
		case "app-server", "appserver":
			return true
		}
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("CODEX_USE_APP_SERVER"))) {
	case "0", "false", "no":
		return false
	}
	return true
}

func normalizeEffort(effort string) any {
	if codexReasoningEfforts[effort] {
		return effort
	}
	return nil
}

func codexUserInput(text string) []map[string]any {
	return []map[string]any{
		{
			"type":          "text",
			"text":          text,
			"text_elements": []any{},
		},
	}
}

// --- Structured JSONL parser for `codex exec --json` ---

// CodexExecJSONState tracks incremental state across lines of `codex exec --json`.
type CodexExecJSONState struct {
	ErrorResult      string
	InReasoning      bool
	HasEmittedOutput bool
}

// CodexExecJSONHandlers carries callbacks invoked while parsing `codex exec --json`.
type CodexExecJSONHandlers struct {
	OnToolProgress   func(provider.ToolProgressUpdate)
	OnPlan           func(any)
	OnChunk          func(string)
	OnReasoningStart func()
	OnReasoningChunk func(string)
	OnReasoningEnd   func()
	OnTool           func(provider.ToolEvent)
	OnUsage          func(types.TokenUsage)
	OnThreadID       func(string)
	OnProviderTokens func(*types.SessionUsageMetrics)
}

type codexExecJSONEvent struct {
	Type     string `json:"type"`
	Message  string `json:"message"`
	ThreadID string `json:"thread_id"`
	Usage    *struct {
		InputTokens       *float64 `json:"input_tokens"`
		CachedInputTokens *float64 `json:"cached_input_tokens"`
		OutputTokens      *float64 `json:"output_tokens"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
	Item json.RawMessage `json:"item"`
}

type codexExecItem struct {
	ID               string `json:"id"`
	Type             string `json:"type"`
	Text             string `json:"text"`
	Command          string `json:"command"`
	AggregatedOutput string `json:"aggregated_output"`
	HasAggOutput     bool   `json:"-"`
	Items            []struct {
		Text      string `json:"text"`
		Completed bool   `json:"completed"`
	} `json:"items"`
	HasItems bool   `json:"-"`
	ExitCode *int   `json:"exit_code"`
	Status   string `json:"status"`
	Changes  []struct {
		Path string `json:"path"`
		Kind string `json:"kind"`
	} `json:"changes"`
	Name    string `json:"name"`
	Summary string `json:"summary"`
	Path    string `json:"path"`
}

// HandleCodexExecJSONLine routes one `codex exec --json` line to output, reasoning, tool, usage, or error callbacks.
func HandleCodexExecJSONLine(line string, state *CodexExecJSONState, handlers CodexExecJSONHandlers) {
	line = strings.TrimSpace(line)
	if line == "" {
		return
	}

	startReasoning := func() {
		if state.InReasoning {
			return
		}
		state.InReasoning = true
		if handlers.OnReasoningStart != nil {
			handlers.OnReasoningStart()
		}
	}

	endReasoning := func() {
		if !state.InReasoning {
			return
		}
		if handlers.OnReasoningEnd != nil {
			handlers.OnReasoningEnd()
		}
		state.InReasoning = false
	}

	var event codexExecJSONEvent
	if err := json.Unmarshal([]byte(line), &event); err != nil {
		cleaned := strings.TrimSpace(stripANSICSI(line))
		if cleaned != "" {
			state.HasEmittedOutput = true
			if handlers.OnChunk != nil {
				handlers.OnChunk(cleaned)
			}
		}
		return
	}

	switch event.Type {
	case "thread.started":
		if event.ThreadID != "" && handlers.OnThreadID != nil {
			handlers.OnThreadID(event.ThreadID)
		}
		return

	case "turn.started":
		startReasoning()
		return

	case "turn.completed":
		endReasoning()
		if event.Usage != nil {
			usageMap := map[string]any{}
			if event.Usage.InputTokens != nil {
				usageMap["input_tokens"] = *event.Usage.InputTokens
			}
			if event.Usage.OutputTokens != nil {
				usageMap["output_tokens"] = *event.Usage.OutputTokens
			}
			if event.Usage.CachedInputTokens != nil {
				usageMap["cached_input_tokens"] = *event.Usage.CachedInputTokens
			}
			if pt := CodexTokenUsage(usageMap); pt != nil && handlers.OnProviderTokens != nil {
				handlers.OnProviderTokens(pt)
			}
			if handlers.OnUsage != nil {
				inTok := 0
				if event.Usage.InputTokens != nil {
					inTok = int(*event.Usage.InputTokens)
				}
				outTok := 0
				if event.Usage.OutputTokens != nil {
					outTok = int(*event.Usage.OutputTokens)
				}
				handlers.OnUsage(types.TokenUsage{
					InputTokens:  inTok,
					OutputTokens: outTok,
				})
			}
		}
		return

	case "turn.failed":
		endReasoning()
		msg := "Turn failed"
		if event.Error != nil && event.Error.Message != "" {
			msg = event.Error.Message
		}
		state.ErrorResult += msg
		if handlers.OnChunk != nil {
			handlers.OnChunk("⚠️ " + msg)
		}
		return

	case "error":
		msg := event.Message
		if msg == "" && event.Error != nil {
			msg = event.Error.Message
		}
		if msg == "" {
			msg = "Unknown codex error"
		}
		state.ErrorResult += msg
		if handlers.OnChunk != nil {
			handlers.OnChunk("⚠️ " + msg)
		}
		return
	}

	if strings.HasPrefix(event.Type, "item.") && len(event.Item) > 0 && string(event.Item) != "null" {
		var item codexExecItem
		if err := json.Unmarshal(event.Item, &item); err != nil {
			return
		}
		var rawItemFields map[string]json.RawMessage
		_ = json.Unmarshal(event.Item, &rawItemFields)
		if _, ok := rawItemFields["aggregated_output"]; ok {
			item.HasAggOutput = true
		}
		if rawItems, ok := rawItemFields["items"]; ok && len(rawItems) > 0 && rawItems[0] == '[' {
			item.HasItems = true
		}

		switch item.Type {
		case "todo_list":
			if item.HasItems && handlers.OnPlan != nil {
				steps := make([]map[string]any, 0, len(item.Items))
				for _, step := range item.Items {
					st := "pending"
					if step.Completed {
						st = "completed"
					}
					steps = append(steps, map[string]any{
						"text":   step.Text,
						"status": st,
					})
				}
				handlers.OnPlan(steps)
			}

		case "agent_message", "message":
			if item.Text == "" {
				return
			}
			preview := item.Text
			if len([]rune(preview)) > responsePreviewMax {
				preview = sliceRunes(preview, responsePreviewMax) + "…"
			}
			state.HasEmittedOutput = true
			if handlers.OnReasoningChunk != nil {
				handlers.OnReasoningChunk(preview)
			}
			endReasoning()
			if handlers.OnChunk != nil {
				handlers.OnChunk(item.Text)
			}

		case "reasoning":
			startReasoning()
			if item.Text != "" {
				state.HasEmittedOutput = true
				if handlers.OnReasoningChunk != nil {
					handlers.OnReasoningChunk(item.Text)
				}
			}

		case "command_execution":
			if item.Command == "" {
				return
			}
			if item.ID != "" && handlers.OnToolProgress != nil {
				status := "running"
				if item.Status == "failed" || (item.ExitCode != nil && *item.ExitCode != 0) {
					status = "failed"
				} else if event.Type == "item.completed" {
					status = "completed"
				}
				handlers.OnToolProgress(provider.ToolProgressUpdate{
					ID:       item.ID,
					Name:     "command",
					Command:  item.Command,
					Status:   status,
					ExitCode: item.ExitCode,
					Output:   item.AggregatedOutput,
				})
			}
			state.HasEmittedOutput = true
			if handlers.OnReasoningChunk != nil {
				handlers.OnReasoningChunk("$ " + item.Command + "\n")
			}
			if handlers.OnTool != nil {
				detailsPayload := struct {
					Command string  `json:"command"`
					Output  *string `json:"output,omitempty"`
				}{Command: item.Command}
				if item.HasAggOutput {
					out := item.AggregatedOutput
					detailsPayload.Output = &out
				}
				detailsBytes, _ := json.Marshal(detailsPayload)
				handlers.OnTool(provider.ToolEvent{
					Kind:    "tool_call",
					Name:    "command",
					Command: item.Command,
					Summary: sliceRunes(item.AggregatedOutput, responsePreviewMax),
					Details: string(detailsBytes),
				})
			}

		case "file_change":
			if item.ID != "" && handlers.OnToolProgress != nil {
				status := "running"
				if item.Status == "failed" {
					status = "failed"
				} else if event.Type == "item.completed" {
					status = "completed"
				}
				paths := make([]string, 0, len(item.Changes))
				for _, ch := range item.Changes {
					if ch.Path != "" {
						paths = append(paths, ch.Path)
					}
				}
				handlers.OnToolProgress(provider.ToolProgressUpdate{
					ID:     item.ID,
					Name:   "fileChange",
					Status: status,
					Path:   strings.Join(paths, ", "),
				})
			}
			for _, change := range item.Changes {
				if change.Path == "" {
					continue
				}
				state.HasEmittedOutput = true
				kind := change.Kind
				if kind == "" {
					kind = "changed"
				}
				if handlers.OnReasoningChunk != nil {
					handlers.OnReasoningChunk(kind + ": " + change.Path + "\n")
				}
				if handlers.OnTool != nil {
					changeBytes, _ := json.Marshal(change)
					handlers.OnTool(provider.ToolEvent{
						Kind:    "file_created",
						Name:    fileBaseName(change.Path),
						Path:    change.Path,
						Summary: change.Kind,
						Details: string(changeBytes),
					})
				}
			}

		case "local_shell_call", "function_call", "tool_call":
			toolName := item.Name
			if toolName == "" {
				toolName = "tool"
			}
			if item.ID != "" && handlers.OnToolProgress != nil {
				status := "running"
				if item.Status == "failed" {
					status = "failed"
				} else if event.Type == "item.completed" {
					status = "completed"
				}
				handlers.OnToolProgress(provider.ToolProgressUpdate{
					ID:      item.ID,
					Name:    toolName,
					Command: item.Command,
					Path:    item.Path,
					Status:  status,
				})
			}
			state.HasEmittedOutput = true
			if handlers.OnTool != nil {
				handlers.OnTool(provider.ToolEvent{
					Kind:    "tool_call",
					Name:    toolName,
					Command: item.Command,
					Path:    item.Path,
					Summary: item.Summary,
					Details: string(event.Item),
				})
			}
		}
	}
}

// --- App-server wire structs ---

type codexThreadResponse struct {
	Thread struct {
		ID string `json:"id"`
	} `json:"thread"`
}

type codexModelListResponse struct {
	Data []struct {
		Model  string `json:"model"`
		Hidden bool   `json:"hidden"`
	} `json:"data"`
	NextCursor *string `json:"nextCursor"`
}

type codexTurnResponse struct {
	Turn struct {
		ID     string `json:"id"`
		Status string `json:"status"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	} `json:"turn"`
}

type codexThreadItem struct {
	Phase            string `json:"phase"`
	Model            string `json:"model"`
	ID               string `json:"id"`
	Type             string `json:"type"`
	Text             string `json:"text"`
	Command          string `json:"command"`
	AggregatedOutput string `json:"aggregatedOutput"`
	DurationMs       *int64 `json:"durationMs"`
	ExitCode         *int   `json:"exitCode"`
	Changes          []struct {
		Path string `json:"path"`
		Kind string `json:"kind"`
		Type string `json:"type"`
		Diff string `json:"diff"`
	} `json:"changes"`
	Query     string   `json:"query"`
	Server    string   `json:"server"`
	Tool      string   `json:"tool"`
	Namespace string   `json:"namespace"`
	Arguments any      `json:"arguments"`
	Status    string   `json:"status"`
	Error     any      `json:"error"`
	Result    any      `json:"result"`
	Summary   []string `json:"summary"`
	Content   []string `json:"content"`
}

type codexProviderTokens struct {
	Total *types.SessionUsageMetrics
	Last  *types.SessionUsageMetrics
}

type codexAppServerTurnState struct {
	mu                        sync.Mutex
	structuredOutputRequested bool
	finalAnswer               string
	threadID                  string
	turnID                    string
	onChunk                   func(string)
	callbacks                 *provider.StreamingCallbacks
	doneCh                    chan error
	errorResult               string
	reasoningOpen             bool
	hasVisibleOutput          bool
	completed                 bool
	assistantTextByItemID     map[string]string
	providerTokens            *codexProviderTokens
}

func (t *codexAppServerTurnState) finish(err error) {
	t.mu.Lock()
	if t.completed {
		t.mu.Unlock()
		return
	}
	t.completed = true
	t.mu.Unlock()
	select {
	case t.doneCh <- err:
	default:
	}
}

// OpenaiCodexStrategy implements provider.Strategy for OpenAI Codex via app-server JSON-RPC and exec JSONL fallback.
type OpenaiCodexStrategy struct {
	provider.BaseCLI
	paths *provider.ConversationPaths

	// notifyMu serializes app-server notification buffering, pending replay, and live dispatch
	// so callbacks and turn state are strictly FIFO and race-free.
	// Lock order is always: notifyMu -> mu -> turn.mu.
	notifyMu                      sync.Mutex
	mu                            sync.Mutex
	appServer                     codexRPCClient
	appServerTurn                 *codexAppServerTurnState
	pendingAppServerNotifications []provider.JSONLineRPCMessage
	activeAppServerThreadID       string
	activeAppServerTurnID         string
	authEpoch                     uint64
	currentConnection             provider.AuthConnection
	authStdin                     io.WriteCloser
}

// NewOpenaiCodexStrategy constructs a new OpenaiCodexStrategy matching the TypeScript constructor contract.
func NewOpenaiCodexStrategy(useAPITokenMode bool, dataDir provider.ConversationDataDirProvider) *OpenaiCodexStrategy {
	cwd, err := os.Getwd()
	if err != nil {
		cwd = "."
	}
	return &OpenaiCodexStrategy{
		BaseCLI: provider.NewBaseCLI("OpenaiCodexStrategy", useAPITokenMode, dataDir),
		paths: provider.NewConversationPaths(provider.ConversationPathsOptions{
			ConversationDataDir:  dataDir,
			WorkspaceSubdir:      codexWorkspaceSubdir,
			FallbackWorkspaceDir: filepath.Join(cwd, codexWorkspaceSubdir),
			SessionMarkerFile:    sessionMarkerFile,
		}),
	}
}

func (s *OpenaiCodexStrategy) getCodexHomeForSession() string {
	return getCodexHome()
}

func (s *OpenaiCodexStrategy) readSessionID() string {
	return s.paths.ReadSessionMarker()
}

func (s *OpenaiCodexStrategy) writeSessionID(sessionID string) error {
	return s.paths.WriteSessionMarker(sessionID)
}

func (s *OpenaiCodexStrategy) clearSessionID() {
	_ = s.paths.ClearSessionMarker()
}

func (s *OpenaiCodexStrategy) ClearSession() error {
	s.ConsumePendingMessages()
	return s.paths.ClearSessionMarker()
}

func (s *OpenaiCodexStrategy) GetWorkingDir() string {
	return s.paths.GetWorkspaceDir()
}

func (s *OpenaiCodexStrategy) PrepareWorkingDir() {
	s.paths.PrepareWorkspace()
}

func (s *OpenaiCodexStrategy) HasNativeSessionSupport() bool {
	return s.readSessionID() != ""
}

func (s *OpenaiCodexStrategy) SessionReady() bool {
	return useAppServerTransport() && s.readSessionID() != ""
}

func (s *OpenaiCodexStrategy) AdoptSession(id string) error {
	return s.writeSessionID(id)
}

func (s *OpenaiCodexStrategy) SupportsSteerContent() bool {
	return true
}

func (s *OpenaiCodexStrategy) SupportsImmediateSteer() bool {
	return useAppServerTransport()
}

func (s *OpenaiCodexStrategy) SupportsStructuredOutput() bool {
	return useAppServerTransport()
}

func (s *OpenaiCodexStrategy) GetModelArgs(model string) []string {
	if model == "" || model == "undefined" {
		return nil
	}
	return []string{"-m", model}
}

func (s *OpenaiCodexStrategy) ProviderUsageCredentialFiles() []string {
	if strings.TrimSpace(os.Getenv(openAIAPIKeyEnv)) != "" {
		return nil
	}
	return []string{filepath.Join(s.getCodexHomeForSession(), "auth.json")}
}

func (s *OpenaiCodexStrategy) isRawAPIKey() bool {
	if strings.TrimSpace(os.Getenv(openAIAPIKeyEnv)) != "" {
		return true
	}
	b, err := os.ReadFile(filepath.Join(s.getCodexHomeForSession(), "auth.json"))
	if err != nil {
		return false
	}
	var auth map[string]any
	if err := json.Unmarshal(b, &auth); err != nil {
		return false
	}
	return auth["auth_mode"] == "apikey" || hasNonEmptyString(auth["OPENAI_API_KEY"])
}

func (s *OpenaiCodexStrategy) RefreshProviderUsage(
	ctx context.Context,
	cached *types.ProviderUsageSnapshot,
	refreshCtx *provider.UsageRefreshContext,
) (*types.ProviderUsageSnapshot, error) {
	if s.isRawAPIKey() {
		snap := provider.NewUsageSnapshot("openai-codex", "api_key")
		snap.Status = "healthy"
		return &snap, nil
	}
	notBeforeMs := int64(0)
	if refreshCtx != nil {
		notBeforeMs = refreshCtx.NotBeforeMs
	}

	deadline := time.Now().Add(codexAppServerRefreshDeadline)
	remaining := func() time.Duration {
		rem := time.Until(deadline)
		if rem < time.Millisecond {
			return time.Millisecond
		}
		return rem
	}

	server := s.createAppServer(true, nil)
	var accountResponse any
	var rateLimits any

	func() {
		defer server.Close(syscall.SIGKILL)
		if err := s.initializeAppServer(ctx, server, remaining()); err != nil {
			return
		}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			raw, err := server.Request(ctx, "account/rateLimits/read", map[string]any{
				"excludeResetCreditDetails": true,
			}, remaining())
			if err == nil && len(raw) > 0 {
				var parsed any
				if json.Unmarshal(raw, &parsed) == nil {
					rateLimits = parsed
				}
			}
		}()
		go func() {
			defer wg.Done()
			raw, err := server.Request(ctx, "account/read", map[string]any{
				"refreshToken": false,
			}, remaining())
			if err == nil && len(raw) > 0 {
				var parsed any
				if json.Unmarshal(raw, &parsed) == nil {
					accountResponse = parsed
				}
			}
		}()
		wg.Wait()
	}()

	root, hasRoot := accountResponse.(map[string]any)
	var account map[string]any
	if hasRoot {
		account, _ = root["account"].(map[string]any)
	}
	if account != nil && account["type"] == "apiKey" {
		snap := provider.NewUsageSnapshot("openai-codex", "api_key")
		snap.Status = "healthy"
		return &snap, nil
	}
	if hasRoot {
		rawAcc, hasAccKey := root["account"]
		if hasAccKey && rawAcc == nil && root["requiresOpenaiAuth"] == true {
			snap := provider.NewUsageSnapshot("openai-codex", "oauth")
			snap.Status = "auth_required"
			return &snap, nil
		}
	}

	var planType any
	if account != nil {
		planType = account["planType"]
	}
	snapshot := CodexRateLimits(rateLimits, planType)
	if len(snapshot.Windows) > 0 || snapshot.Balance != nil {
		return &snapshot, nil
	}

	rollout := ReadCodexRollout(s.getCodexHomeForSession(), notBeforeMs)
	var fallback *types.ProviderUsageSnapshot
	if rollout.Limits != nil {
		fallback = rollout.Limits
	} else if cached != nil && cached.AuthMode == "oauth" {
		fallback = cached
	}

	tokens := rollout.Total
	if tokens != nil && notBeforeMs > 0 {
		if rollout.Baseline != nil {
			tokens = CodexUsageDelta(tokens, rollout.Baseline)
		} else {
			tokens = rollout.Last
		}
	}

	var out types.ProviderUsageSnapshot
	if fallback != nil {
		out = *fallback
	} else {
		out = snapshot
	}
	if snapshot.PlanLabel != nil {
		out.PlanLabel = snapshot.PlanLabel
	} else if fallback != nil && fallback.PlanLabel != nil {
		out.PlanLabel = fallback.PlanLabel
	} else {
		out.PlanLabel = nil
	}
	if cached != nil && cached.SessionUsage != nil {
		out.SessionUsage = cached.SessionUsage
	} else {
		out.SessionUsage = tokens
	}
	return &out, nil
}

func (s *OpenaiCodexStrategy) emitProviderUsage(
	cb func(types.ProviderUsageSnapshot),
	threadID string,
	sinceMs int64,
	turnTokens *types.SessionUsageMetrics,
	previousTotals *types.SessionUsageMetrics,
	turnTotals *types.SessionUsageMetrics,
	turnErr error,
) {
	raw := s.isRawAPIKey()
	var rollout *CodexRollout
	if threadID != "" {
		r := ReadCodexRollout(s.getCodexHomeForSession(), sinceMs, threadID)
		rollout = &r
	}
	total := turnTotals
	if rollout != nil && rollout.Total != nil {
		total = rollout.Total
	}
	baseline := previousTotals
	if rollout != nil && rollout.Baseline != nil {
		baseline = rollout.Baseline
	}
	var tokens *types.SessionUsageMetrics
	if turnTotals != nil && total != nil && baseline != nil {
		tokens = CodexUsageDelta(total, baseline)
	} else if turnTokens != nil {
		tokens = turnTokens
	} else if total != nil && baseline != nil {
		tokens = CodexUsageDelta(total, baseline)
	} else if rollout != nil {
		tokens = rollout.Last
	}

	var snapshot types.ProviderUsageSnapshot
	if !raw && rollout != nil && rollout.Limits != nil {
		snapshot = *rollout.Limits
	} else {
		authMode := "oauth"
		if raw {
			authMode = "api_key"
		}
		snapshot = provider.NewUsageSnapshot("openai-codex", authMode)
	}

	if tokens != nil || (rollout != nil && rollout.Limits != nil) {
		snapshot.SessionUsage = tokens
		// Deferred token accounting is not evidence that a failed turn
		// authenticated. Preserve usage while reporting the actual outcome.
		var authErr *types.ProviderAuthError
		switch {
		case errors.As(turnErr, &authErr):
			snapshot.Status = "auth_required"
		case turnErr != nil:
			snapshot.Status = "unknown"
		default:
			snapshot.Status = "healthy"
			snapshot = provider.NormalizeUsage(snapshot)
		}
		cb(snapshot)
	}
}

func (s *OpenaiCodexStrategy) EnsureSettings() {
	codexHome := s.getCodexHomeForSession()
	_ = os.MkdirAll(codexHome, 0o755)
	if !s.UseAPITokenMode {
		return
	}
	key := strings.TrimSpace(os.Getenv(openAIAPIKeyEnv))
	authPath := filepath.Join(codexHome, "auth.json")
	if key != "" {
		if b, err := json.Marshal(codexAPIKeyAuth(key)); err == nil {
			_ = os.WriteFile(authPath, b, 0o600)
		}
		return
	}
	raw, err := os.ReadFile(authPath)
	if err != nil {
		return
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return
	}
	migratedKey := extractCodexAPIKey(parsed)
	if migratedKey != "" && (parsed["auth_mode"] != "apikey" || parsed["OPENAI_API_KEY"] != migratedKey) {
		if b, err := json.Marshal(codexAPIKeyAuth(migratedKey)); err == nil {
			_ = os.WriteFile(authPath, b, 0o600)
		}
	}
}

func (s *OpenaiCodexStrategy) ExecuteAuth(conn provider.AuthConnection) {
	s.mu.Lock()
	s.cancelAuthLocked()
	epoch := s.authEpoch
	s.mu.Unlock()

	if s.UseAPITokenMode && strings.TrimSpace(os.Getenv(openAIAPIKeyEnv)) != "" {
		conn.SendAuthSuccess()
		return
	}

	s.EnsureSettings()
	conn.SendAuthURLGenerated("https://auth.openai.com/device")

	codexHome := s.getCodexHomeForSession()
	env := provider.MergeEnv(os.Environ(), map[string]string{"CODEX_HOME": codexHome})
	cmd := exec.Command(getCodexCommand(), "login", "--device-auth")
	cmd.Env = env

	// A browser can cancel or restart while the first URL is being sent.
	// Publish command ownership and cancellation together with the spawn.
	s.mu.Lock()
	if s.authEpoch != epoch {
		s.mu.Unlock()
		return
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		s.mu.Unlock()
		s.Log.Error("Codex Auth Process stdin error", map[string]any{"error": err.Error()})
		return
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		s.mu.Unlock()
		s.Log.Error("Codex Auth Process stdout error", map[string]any{"error": err.Error()})
		return
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		s.mu.Unlock()
		s.Log.Error("Codex Auth Process stderr error", map[string]any{"error": err.Error()})
		return
	}

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		s.mu.Unlock()
		c := conn

		if errors.Is(err, exec.ErrNotFound) || os.IsNotExist(err) {
			s.Log.Warn("Codex CLI not found. Install @openai/codex or add codex to PATH.")
			if c != nil {
				c.SendError("Codex CLI not found. Install the app dependency or add codex to PATH.")
			}
		} else {
			s.Log.Error("Codex Auth Process error", map[string]any{"error": err.Error()})
		}
		return
	}

	s.currentConnection = conn
	s.authStdin = stdin

	s.SetAuthCancel(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Signal(syscall.SIGTERM)
		}
	})
	s.mu.Unlock()

	var parseMu sync.Mutex
	authURLExtracted := false
	deviceCodeExtracted := false

	handleData := func(chunk string) {
		clean := ansiColorRe.ReplaceAllString(chunk, "")
		var emitURL, emitCode string

		parseMu.Lock()
		if !authURLExtracted {
			if m := authURLRe.FindString(clean); m != "" {
				authURLExtracted = true
				emitURL = m
			}
		}
		if !deviceCodeExtracted {
			if m := deviceCodeRe.FindStringSubmatch(clean); len(m) >= 2 {
				deviceCodeExtracted = true
				emitCode = m[1]
			}
		}
		parseMu.Unlock()

		s.mu.Lock()
		var c provider.AuthConnection
		if s.authStdin == stdin {
			c = s.currentConnection
		}
		s.mu.Unlock()
		if c != nil {
			if emitURL != "" {
				c.SendAuthURLGenerated(emitURL)
			}
			if emitCode != "" {
				c.SendDeviceCode(emitCode)
			}
		}
	}

	var ioWg sync.WaitGroup
	ioWg.Add(2)
	drain := func(r io.Reader) {
		defer ioWg.Done()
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
	go drain(stdout)
	go drain(stderr)

	go func() {
		ioWg.Wait()
		waitErr := cmd.Wait()
		_ = stdin.Close()
		s.mu.Lock()
		if s.authStdin != stdin {
			// Cancelled or started again: the connection belongs to the new sign-in.
			s.mu.Unlock()
			return
		}
		c := s.currentConnection
		s.currentConnection = nil
		s.authStdin = nil
		s.SetAuthCancel(nil)
		s.mu.Unlock()

		if c != nil {
			if waitErr == nil {
				c.SendAuthSuccess()
			} else {
				c.SendAuthStatus("unauthenticated")
			}
		}
	}()
}

func (s *OpenaiCodexStrategy) SubmitAuthCode(code string) {
	trimmed := strings.TrimSpace(code)
	if trimmed == "" {
		return
	}
	s.mu.Lock()
	stdin := s.authStdin
	s.mu.Unlock()
	if stdin != nil {
		_, _ = io.WriteString(stdin, trimmed+"\n")
	}
}

func (s *OpenaiCodexStrategy) CancelAuth() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancelAuthLocked()
}

func (s *OpenaiCodexStrategy) cancelAuthLocked() {
	s.authEpoch++
	s.BaseCLI.CancelAuth()
	s.currentConnection = nil
	if s.authStdin != nil {
		_ = s.authStdin.Close()
		s.authStdin = nil
	}
}

func (s *OpenaiCodexStrategy) ClearCredentials() {
	authFile := filepath.Join(s.getCodexHomeForSession(), "auth.json")
	_ = os.Remove(authFile)
}

func (s *OpenaiCodexStrategy) ExecuteLogout(conn provider.LogoutConnection) {
	env := provider.MergeEnv(os.Environ(), map[string]string{
		"CODEX_HOME": s.getCodexHomeForSession(),
	})
	cmd := exec.Command(getCodexCommand(), "logout")
	cmd.Env = env

	stdout, errOut := cmd.StdoutPipe()
	stderr, errErr := cmd.StderrPipe()
	if errOut != nil || errErr != nil || cmd.Start() != nil {
		s.ClearCredentials()
		conn.SendLogoutSuccess()
		return
	}

	var ioWg sync.WaitGroup
	ioWg.Add(2)
	drain := func(r io.Reader) {
		defer ioWg.Done()
		buf := make([]byte, 4096)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				conn.SendLogoutOutput(string(buf[:n]))
			}
			if err != nil {
				return
			}
		}
	}
	go drain(stdout)
	go drain(stderr)

	go func() {
		ioWg.Wait()
		_ = cmd.Wait()
		s.ClearCredentials()
		conn.SendLogoutSuccess()
	}()
}

func (s *OpenaiCodexStrategy) CheckAuthStatus(_ context.Context) (bool, error) {
	if s.UseAPITokenMode && strings.TrimSpace(os.Getenv(openAIAPIKeyEnv)) != "" {
		return true, nil
	}
	raw, err := os.ReadFile(filepath.Join(s.getCodexHomeForSession(), "auth.json"))
	if err != nil {
		return false, nil
	}
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return false, nil
	}
	return hasCodexAuth(parsed), nil
}

func (s *OpenaiCodexStrategy) ListModels(ctx context.Context) ([]string, error) {
	s.PrepareWorkingDir()
	// Discovery has its own process so refreshing the picker cannot interrupt a turn.
	appServer := s.createAppServer(false, nil)
	defer appServer.Close()

	if err := s.initializeAppServer(ctx, appServer, 0); err != nil {
		return nil, err
	}

	var models []string
	seenModels := make(map[string]bool)
	seenCursors := make(map[string]bool)
	var cursor *string

	for {
		var cursorParam any
		if cursor != nil {
			cursorParam = *cursor
		}
		raw, err := appServer.Request(ctx, "model/list", map[string]any{
			"cursor":        cursorParam,
			"limit":         100,
			"includeHidden": false,
		})
		if err != nil {
			return nil, err
		}
		var page codexModelListResponse
		if err := json.Unmarshal(raw, &page); err != nil {
			return nil, err
		}
		for _, entry := range page.Data {
			if !entry.Hidden && strings.TrimSpace(entry.Model) != "" && !seenModels[entry.Model] {
				seenModels[entry.Model] = true
				models = append(models, entry.Model)
			}
		}
		if page.NextCursor == nil || *page.NextCursor == "" {
			break
		}
		if seenCursors[*page.NextCursor] {
			return nil, errors.New("Codex model listing repeated a cursor")
		}
		seenCursors[*page.NextCursor] = true
		next := *page.NextCursor
		cursor = &next
	}
	return models, nil
}

func (s *OpenaiCodexStrategy) ForkSession(ctx context.Context, model string) (string, error) {
	threadID := s.readSessionID()
	if threadID == "" || !useAppServerTransport() {
		return "", errors.New("No Codex thread")
	}
	server := s.createAppServer(false, nil)
	defer server.Close()

	if err := s.initializeAppServer(ctx, server, 0); err != nil {
		return "", err
	}
	params := s.appServerThreadParams(model)
	params["threadId"] = threadID
	params["excludeTurns"] = true
	params["deferGoalContinuation"] = true

	raw, err := server.Request(ctx, "thread/fork", params)
	if err != nil {
		return "", err
	}
	var resp codexThreadResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return "", err
	}
	if resp.Thread.ID == "" || resp.Thread.ID == threadID {
		return "", errors.New("Invalid Codex fork")
	}
	return resp.Thread.ID, nil
}

func (s *OpenaiCodexStrategy) CompactSession(ctx context.Context, model string) error {
	id := s.readSessionID()
	if id == "" || !useAppServerTransport() {
		return errors.New("No Codex thread")
	}
	server := s.createAppServer(false, nil)
	defer server.Close()

	if err := s.initializeAppServer(ctx, server, 0); err != nil {
		return err
	}
	threadID, err := s.resumeAppServerThread(ctx, server, id, model)
	if err != nil {
		return err
	}
	if threadID != id {
		return errors.New("Unexpected Codex thread")
	}

	// Keep the process alive through both the RPC acknowledgement and the terminal turn/completed notification.
	var stateMu sync.Mutex
	acknowledged := false
	completed := false
	finished := false
	doneCh := make(chan error, 1)

	finish := func(finErr error) {
		stateMu.Lock()
		if finished {
			stateMu.Unlock()
			return
		}
		if finErr == nil && !(acknowledged && completed) {
			stateMu.Unlock()
			return
		}
		finished = true
		stateMu.Unlock()
		doneCh <- finErr
	}

	offClose := server.OnClose(func(closeErr error) {
		finish(closeErr)
	})
	defer offClose()

	offNotif := server.OnNotification(func(event provider.JSONLineRPCMessage) {
		if event.Method != "turn/completed" {
			return
		}
		var params struct {
			ThreadID string `json:"threadId"`
			Turn     *struct {
				Status string `json:"status"`
			} `json:"turn"`
		}
		if json.Unmarshal(event.Params, &params) != nil || params.ThreadID != id {
			return
		}
		if params.Turn == nil || params.Turn.Status != "completed" {
			finish(errors.New("Codex compaction failed"))
			return
		}
		stateMu.Lock()
		completed = true
		stateMu.Unlock()
		finish(nil)
	})
	defer offNotif()

	go func() {
		_, reqErr := server.Request(ctx, "thread/compact/start", map[string]any{"threadId": threadID})
		if reqErr != nil {
			finish(reqErr)
			return
		}
		stateMu.Lock()
		acknowledged = true
		stateMu.Unlock()
		finish(nil)
	}()

	timer := time.NewTimer(codexAppServerCompactTimeout)
	defer timer.Stop()

	select {
	case err := <-doneCh:
		return err
	case <-timer.C:
		return errors.New("Codex compaction timeout")
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *OpenaiCodexStrategy) InterruptAgent() {
	// Marked first and only once: the next queued turn can start while the app server is still being closed.
	s.BaseCLI.InterruptAgent()
	s.mu.Lock()
	srv := s.appServer
	turn := s.appServerTurn
	threadID := s.activeAppServerThreadID
	turnID := s.activeAppServerTurnID
	s.appServer = nil
	s.mu.Unlock()

	if srv != nil {
		if threadID != "" && turnID != "" {
			done := make(chan struct{})
			go func() {
				defer close(done)
				reqCtx, cancel := context.WithTimeout(context.Background(), codexAppServerSteerTimeout)
				defer cancel()
				_, _ = srv.Request(reqCtx, "turn/interrupt", map[string]any{
					"threadId": threadID,
					"turnId":   turnID,
				}, codexAppServerSteerTimeout)
			}()
			select {
			case <-done:
			case <-time.After(codexInterruptGraceBeforeClose):
			}
		}
		srv.Close()
	}
	if turn != nil {
		turn.finish(provider.ErrInterrupted)
	}
}

func (s *OpenaiCodexStrategy) SteerAgent(
	ctx context.Context,
	message string,
	queueFallback bool,
	reportUnknown bool,
) (provider.SteerResult, error) {
	trimmed := strings.TrimSpace(message)
	if trimmed == "" {
		return provider.SteerQueued, nil
	}
	s.mu.Lock()
	srv := s.appServer
	threadID := s.activeAppServerThreadID
	expectedTurnID := s.activeAppServerTurnID
	s.mu.Unlock()

	if srv != nil && threadID != "" && expectedTurnID != "" {
		_, err := srv.Request(
			ctx,
			"turn/steer",
			map[string]any{
				"threadId":       threadID,
				"expectedTurnId": expectedTurnID,
				"input":          codexUserInput(trimmed),
			},
			codexAppServerSteerTimeout,
		)
		if err == nil {
			return provider.SteerHandled, nil
		}
		if reportUnknown {
			code, hasCode := rpcResponseErrorCode(err)
			if !hasCode || (code != -32600 && code != -32601 && code != -32602) {
				return provider.SteerOutcomeUnknown, nil
			}
		}
		s.Log.Warn("Codex app-server steer failed; queueing for next turn: " + err.Error())
		if queueFallback {
			s.PushPendingSteer(trimmed)
		}
		return provider.SteerQueued, nil
	}
	if queueFallback {
		s.PushPendingSteer(trimmed)
	}
	return provider.SteerQueued, nil
}

func rpcResponseErrorCode(err error) (int, bool) {
	var rpcErr *provider.JSONLineRPCResponseError
	if !errors.As(err, &rpcErr) || len(rpcErr.Response) == 0 {
		return 0, false
	}
	var obj struct {
		Code *int `json:"code"`
	}
	if json.Unmarshal(rpcErr.Response, &obj) != nil || obj.Code == nil {
		return 0, false
	}
	return *obj.Code, true
}

func (s *OpenaiCodexStrategy) buildExecArgs(prompt, model, sessionID string) []string {
	modelArgs := s.GetModelArgs(model)
	providerTokens := append(provider.BuildProviderArgs(codexProviderArgsConfig), provider.CodexRoleArgs()...)
	if sessionID != "" {
		args := make([]string, 0, 4+len(modelArgs)+len(providerTokens))
		args = append(args, "exec", "resume")
		args = append(args, modelArgs...)
		args = append(args, providerTokens...)
		args = append(args, sessionID, "--", prompt)
		return args
	}
	args := make([]string, 0, 3+len(modelArgs)+len(providerTokens))
	args = append(args, "exec")
	args = append(args, modelArgs...)
	args = append(args, providerTokens...)
	args = append(args, "--", prompt)
	return args
}

func (s *OpenaiCodexStrategy) ExecutePromptStreaming(
	ctx context.Context,
	prompt string,
	model string,
	onChunk func(chunk string),
	callbacks *provider.StreamingCallbacks,
	systemPrompt string,
	runtimeOpts *provider.RuntimeOptions,
) error {
	if runtimeOpts != nil && runtimeOpts.ResponseFormat != nil && !s.SupportsStructuredOutput() {
		return &types.StructuredOutputError{
			Code:    types.ErrCodeStructuredOutputUnsupported,
			Message: "The active provider or transport does not support responseFormat. Use Claude SDK, Codex app-server, or OpenCode server.",
		}
	}
	if useAppServerTransport() {
		return s.executePromptStreamingAppServer(ctx, prompt, model, onChunk, callbacks, systemPrompt, runtimeOpts)
	}
	return s.executePromptStreamingExec(ctx, prompt, model, onChunk, callbacks, systemPrompt)
}

func (s *OpenaiCodexStrategy) executePromptStreamingExec(
	ctx context.Context,
	prompt string,
	model string,
	onChunk func(chunk string),
	callbacks *provider.StreamingCallbacks,
	systemPrompt string,
) (turnErr error) {
	if s.WasStreamInterrupted() {
		return provider.ErrInterrupted
	}
	if s.UseAPITokenMode {
		s.EnsureSettings()
	}

	playgroundDir := s.GetWorkingDir()
	s.PrepareWorkingDir()

	effectivePrompt := s.BuildPromptWithPending(prompt, systemPrompt)
	existingSessionID := s.readSessionID()
	args := s.buildExecArgs(effectivePrompt, model, existingSessionID)
	usageStartedAt := time.Now().UnixMilli()

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	overrides := s.GetProviderRuntimeEnv()
	overrides["CODEX_HOME"] = s.getCodexHomeForSession()

	cmd := provider.NewStreamCommand(runCtx, getCodexCommand(), args...)
	cmd.Dir = playgroundDir
	cmd.Env = provider.MergeEnv(os.Environ(), overrides)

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

	var stateMu sync.Mutex
	var errorResult strings.Builder
	var providerTokens *types.SessionUsageMetrics
	var capturedThreadID string
	stderrReasoningStarted := false
	jsonState := &CodexExecJSONState{}

	handleJSONLine := func(raw string) {
		stateMu.Lock()
		prevErrLen := len(jsonState.ErrorResult)
		handlers := CodexExecJSONHandlers{
			OnChunk: onChunk,
			OnProviderTokens: func(tokens *types.SessionUsageMetrics) {
				providerTokens = tokens
			},
			OnThreadID: func(tid string) {
				capturedThreadID = tid
			},
		}
		if callbacks != nil {
			handlers.OnReasoningStart = callbacks.OnReasoningStart
			handlers.OnReasoningChunk = callbacks.OnReasoningChunk
			handlers.OnReasoningEnd = callbacks.OnReasoningEnd
			handlers.OnTool = callbacks.OnTool
			handlers.OnToolProgress = callbacks.OnToolProgress
			handlers.OnPlan = callbacks.OnPlan
			handlers.OnUsage = callbacks.OnUsage
		}
		HandleCodexExecJSONLine(raw, jsonState, handlers)
		if len(jsonState.ErrorResult) > prevErrLen {
			errorResult.WriteString(jsonState.ErrorResult[prevErrLen:])
		}
		stateMu.Unlock()
	}

	var ioWg sync.WaitGroup
	ioWg.Add(2)

	go func() {
		defer ioWg.Done()
		reader := bufio.NewReaderSize(stdout, 4096)
		for {
			line, rErr := reader.ReadString('\n')
			if line != "" {
				handleJSONLine(line)
			}
			if rErr != nil {
				return
			}
		}
	}()

	go func() {
		defer ioWg.Done()
		buf := make([]byte, 4096)
		for {
			n, rErr := stderr.Read(buf)
			if n > 0 {
				text := stripANSICSI(string(buf[:n]))
				stateMu.Lock()
				errorResult.WriteString(text)
				if callbacks != nil && callbacks.OnReasoningChunk != nil {
					if !stderrReasoningStarted && !jsonState.InReasoning {
						stderrReasoningStarted = true
						if callbacks.OnReasoningStart != nil {
							callbacks.OnReasoningStart()
						}
					}
					if strings.TrimSpace(text) != "" {
						jsonState.HasEmittedOutput = true
					}
					callbacks.OnReasoningChunk(text)
				}
				stateMu.Unlock()
			}
			if rErr != nil {
				return
			}
		}
	}()

	ioWg.Wait()
	waitErr := cmd.Wait()

	if (jsonState.InReasoning || stderrReasoningStarted) && callbacks != nil && callbacks.OnReasoningEnd != nil {
		callbacks.OnReasoningEnd()
	}
	if callbacks != nil && callbacks.OnProviderUsage != nil {
		tid := capturedThreadID
		if tid == "" {
			tid = existingSessionID
		}
		defer func() {
			s.emitProviderUsage(callbacks.OnProviderUsage, tid, usageStartedAt, providerTokens, nil, nil, turnErr)
		}()
	}
	if s.WasStreamInterrupted() {
		return provider.ErrInterrupted
	}

	errText := errorResult.String()
	exitCode := 0
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}

	shouldInspectFailure := waitErr != nil || !jsonState.HasEmittedOutput || strings.TrimSpace(errText) != ""
	if shouldInspectFailure {
		if authErr := types.DetectProviderAuthFailure("OpenAI Codex", errText); authErr != nil {
			return authErr
		}
	}
	if waitErr == nil && !jsonState.HasEmittedOutput {
		if existingSessionID == "" {
			s.clearSessionID()
		}
		msg := strings.TrimSpace(errText)
		if msg == "" {
			msg = "Agent process completed successfully but returned no output. Session not saved."
		}
		return errors.New(msg)
	}
	if waitErr != nil {
		if s.MissingSessionError(errText) {
			s.clearSessionID()
		}
		msg := strings.TrimSpace(errText)
		if msg == "" {
			msg = fmt.Sprintf("Process exited with code %d", exitCode)
		}
		return errors.New(msg)
	}
	if capturedThreadID != "" {
		_ = s.writeSessionID(capturedThreadID)
	}
	return nil
}

func (s *OpenaiCodexStrategy) executePromptStreamingAppServer(
	ctx context.Context,
	prompt string,
	model string,
	onChunk func(chunk string),
	callbacks *provider.StreamingCallbacks,
	systemPrompt string,
	runtimeOpts *provider.RuntimeOptions,
) (turnErr error) {
	if s.WasStreamInterrupted() {
		return provider.ErrInterrupted
	}
	if s.UseAPITokenMode {
		s.EnsureSettings()
	}
	s.PrepareWorkingDir()

	effectivePrompt := s.BuildPromptWithPending(prompt, systemPrompt)
	existingSessionID := s.readSessionID()
	appServer := s.createAppServer(false, callbacks)

	s.mu.Lock()
	s.appServer = appServer
	s.pendingAppServerNotifications = nil
	s.mu.Unlock()

	unsubscribe := appServer.OnNotification(func(msg provider.JSONLineRPCMessage) {
		s.handleAppServerNotification(msg)
	})

	capturedThreadID := ""
	usageStartedAt := time.Now().UnixMilli()
	var previousTotals *types.SessionUsageMetrics
	if callbacks != nil && callbacks.OnProviderUsage != nil && existingSessionID != "" {
		previousTotals = ReadCodexRollout(s.getCodexHomeForSession(), 0, existingSessionID).Total
	}

	defer func() {
		unsubscribe()
		s.mu.Lock()
		turn := s.appServerTurn
		s.appServerTurn = nil
		s.pendingAppServerNotifications = nil
		s.activeAppServerThreadID = ""
		s.activeAppServerTurnID = ""
		if s.appServer == codexRPCClient(appServer) {
			s.appServer = nil
		}
		s.mu.Unlock()

		var tokens *codexProviderTokens
		if turn != nil {
			turn.mu.Lock()
			tokens = turn.providerTokens
			turn.mu.Unlock()
		}
		if callbacks != nil && callbacks.OnProviderUsage != nil && capturedThreadID != "" {
			var lastTok, totalTok *types.SessionUsageMetrics
			if tokens != nil {
				lastTok = tokens.Last
				totalTok = tokens.Total
			}
			prevBase := previousTotals
			if existingSessionID == "" {
				prevBase = provider.BuildSessionUsage(0, 0, nil, nil)
			}
			s.emitProviderUsage(callbacks.OnProviderUsage, capturedThreadID, usageStartedAt, lastTok, prevBase, totalTok, turnErr)
		}
		appServer.Close()
	}()

	err := func() error {
		if s.WasStreamInterrupted() {
			return provider.ErrInterrupted
		}
		if err := s.initializeAppServer(ctx, appServer, 0); err != nil {
			return err
		}
		var threadID string
		var err error
		if existingSessionID != "" {
			threadID, err = s.resumeAppServerThread(ctx, appServer, existingSessionID, model)
		} else {
			threadID, err = s.startAppServerThread(ctx, appServer, model)
		}
		if err != nil {
			return err
		}
		capturedThreadID = threadID
		s.mu.Lock()
		s.activeAppServerThreadID = threadID
		s.mu.Unlock()

		usageStartedAt = time.Now().UnixMilli()
		if err := s.runAppServerTurn(ctx, appServer, threadID, effectivePrompt, model, onChunk, callbacks, runtimeOpts); err != nil {
			return err
		}
		if capturedThreadID != "" {
			_ = s.writeSessionID(capturedThreadID)
		}
		return nil
	}()

	if err != nil {
		msg := err.Error()
		if authErr := types.DetectProviderAuthFailure("OpenAI Codex", msg); authErr != nil {
			return authErr
		}
		if existingSessionID != "" && s.MissingSessionError(msg) {
			s.clearSessionID()
		}
		if existingSessionID == "" && capturedThreadID != "" {
			s.clearSessionID()
		}
		if s.WasStreamInterrupted() {
			return provider.ErrInterrupted
		}
		return err
	}
	return nil
}

func (s *OpenaiCodexStrategy) createAppServer(usageOnly bool, callbacks *provider.StreamingCallbacks) *provider.JSONLineRPCProcess {
	args := []string{"app-server", "--listen", "stdio://"}
	if !usageOnly {
		args = append(args, provider.CodexRoleArgs()...)
	}
	overrides := s.GetProviderRuntimeEnv()
	overrides["CODEX_HOME"] = s.getCodexHomeForSession()

	opts := provider.JSONLineRPCOptions{
		Env:            provider.MergeEnv(os.Environ(), overrides),
		RequestTimeout: codexAppServerRequestTimeout,
		HandleRequest: func(reqCtx context.Context, method string, raw json.RawMessage) (any, bool, error) {
			var params map[string]any
			if len(raw) > 0 {
				_ = json.Unmarshal(raw, &params)
			}
			if params == nil {
				params = map[string]any{}
			}

			s.mu.Lock()
			activeThreadID := s.activeAppServerThreadID
			activeTurnID := s.activeAppServerTurnID
			s.mu.Unlock()

			paramThreadID, _ := params["threadId"].(string)
			paramTurnID, _ := params["turnId"].(string)
			scoped := activeThreadID != "" &&
				paramThreadID == activeThreadID &&
				(activeTurnID == "" || paramTurnID == "" || paramTurnID == activeTurnID)

			var ask func(context.Context, []types.FormQuestion) ([][]string, error)
			if scoped && callbacks != nil {
				ask = callbacks.AskQuestions
			}

			switch method {
			case "item/tool/requestUserInput":
				return provider.CodexAnswers(reqCtx, params["questions"], ask), true, nil
			case "mcpServer/elicitation/request":
				result := provider.Elicit(reqCtx, raw, ask)
				merged := map[string]any{
					"content": nil,
					"_meta":   nil,
				}
				for k, v := range result {
					merged[k] = v
				}
				return merged, true, nil
			default:
				return nil, false, nil
			}
		},
	}
	if !usageOnly {
		opts.Dir = s.GetWorkingDir()
		opts.Logger = s.Log
	}
	return provider.NewJSONLineRPCProcess(getCodexCommand(), args, opts)
}

func (s *OpenaiCodexStrategy) initializeAppServer(ctx context.Context, appServer codexRPCClient, timeout time.Duration) error {
	var err error
	if timeout > 0 {
		_, err = appServer.Request(ctx, "initialize", map[string]any{
			"clientInfo":   map[string]any{"name": "fibe-agent", "title": "Fibe Agent", "version": "1"},
			"capabilities": map[string]any{"experimentalApi": true},
		}, timeout)
	} else {
		_, err = appServer.Request(ctx, "initialize", map[string]any{
			"clientInfo":   map[string]any{"name": "fibe-agent", "title": "Fibe Agent", "version": "1"},
			"capabilities": map[string]any{"experimentalApi": true},
		})
	}
	if err != nil {
		return err
	}
	return appServer.Notify("initialized", nil)
}

func (s *OpenaiCodexStrategy) appServerThreadParams(model string) map[string]any {
	var modelVal any
	if model != "" {
		modelVal = model
	}
	return map[string]any{
		"model":          modelVal,
		"cwd":            s.GetWorkingDir(),
		"approvalPolicy": "never",
		"sandbox":        "danger-full-access",
		"config": map[string]any{
			"features.default_mode_request_user_input": true,
		},
		"persistExtendedHistory": true,
	}
}

func (s *OpenaiCodexStrategy) startAppServerThread(ctx context.Context, appServer codexRPCClient, model string) (string, error) {
	params := s.appServerThreadParams(model)
	params["experimentalRawEvents"] = false
	raw, err := appServer.Request(ctx, "thread/start", params)
	if err != nil {
		return "", err
	}
	var resp codexThreadResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return "", err
	}
	return resp.Thread.ID, nil
}

func (s *OpenaiCodexStrategy) resumeAppServerThread(ctx context.Context, appServer codexRPCClient, threadID, model string) (string, error) {
	params := s.appServerThreadParams(model)
	params["threadId"] = threadID
	params["excludeTurns"] = true

	expectedBusyMsg := fmt.Sprintf("thread %s already has an active writer", threadID)
	for attempt := 0; ; attempt++ {
		raw, err := appServer.Request(ctx, "thread/resume", params)
		if err == nil {
			var resp codexThreadResponse
			if uErr := json.Unmarshal(raw, &resp); uErr != nil {
				return "", uErr
			}
			return resp.Thread.ID, nil
		}
		var rpcErr *provider.JSONLineRPCResponseError
		if !errors.As(err, &rpcErr) || rpcErr.Msg != expectedBusyMsg || attempt >= len(resumeBackoff) {
			return "", err
		}
		timer := time.NewTimer(resumeBackoff[attempt])
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return "", ctx.Err()
		}
	}
}

func (s *OpenaiCodexStrategy) runAppServerTurn(
	ctx context.Context,
	appServer codexRPCClient,
	threadID string,
	prompt string,
	model string,
	onChunk func(string),
	callbacks *provider.StreamingCallbacks,
	runtimeOpts *provider.RuntimeOptions,
) error {
	var modelVal any
	if model != "" {
		modelVal = model
	}
	effortStr := ""
	if runtimeOpts != nil {
		effortStr = runtimeOpts.Effort
	}
	params := map[string]any{
		"threadId": threadID,
		"input":    codexUserInput(prompt),
		"cwd":      s.GetWorkingDir(),
		"model":    modelVal,
		"effort":   normalizeEffort(effortStr),
	}
	structuredRequested := runtimeOpts != nil && runtimeOpts.ResponseFormat != nil
	if structuredRequested {
		params["outputSchema"] = runtimeOpts.ResponseFormat.Schema
	}

	// Registered before the turn starts, because Codex can exit right after it accepted the turn.
	exited := make(chan error, 1)
	unsubClose := appServer.OnClose(func(closeErr error) {
		select {
		case exited <- closeErr:
		default:
		}
	})
	defer unsubClose()

	raw, err := appServer.Request(ctx, "turn/start", params)
	if err != nil {
		return err
	}
	var turnResp codexTurnResponse
	if err := json.Unmarshal(raw, &turnResp); err != nil {
		return err
	}
	turnID := turnResp.Turn.ID

	state := &codexAppServerTurnState{
		structuredOutputRequested: structuredRequested,
		threadID:                  threadID,
		turnID:                    turnID,
		onChunk:                   onChunk,
		callbacks:                 callbacks,
		doneCh:                    make(chan error, 1),
		assistantTextByItemID:     make(map[string]string),
	}

	// Hold notifyMu across attaching appServerTurn and replaying buffered notifications so
	// concurrent RPC notifications wait until pending messages have been processed in FIFO order.
	s.notifyMu.Lock()
	s.mu.Lock()
	s.activeAppServerTurnID = turnID
	s.appServerTurn = state
	pending := s.pendingAppServerNotifications
	s.pendingAppServerNotifications = nil
	s.mu.Unlock()

	for _, msg := range pending {
		s.handleAppServerNotificationLocked(msg)
	}
	s.notifyMu.Unlock()

	timer := time.NewTimer(codexAppServerTurnTimeout)
	defer timer.Stop()

	select {
	case turnErr := <-state.doneCh:
		return turnErr
	case closeErr := <-exited:
		// Everything Codex sent before it exited has been handled, and may have ended the turn already.
		select {
		case turnErr := <-state.doneCh:
			return turnErr
		default:
		}
		if s.WasStreamInterrupted() {
			return provider.ErrInterrupted
		}
		return closeErr
	case <-timer.C:
		return errors.New("Timed out waiting for Codex app-server turn completion")
	case <-ctx.Done():
		s.InterruptAgent()
		if s.WasStreamInterrupted() {
			return provider.ErrInterrupted
		}
		return ctx.Err()
	}
}

func (s *OpenaiCodexStrategy) handleAppServerNotification(message provider.JSONLineRPCMessage) {
	s.notifyMu.Lock()
	defer s.notifyMu.Unlock()
	s.handleAppServerNotificationLocked(message)
}

func (s *OpenaiCodexStrategy) handleAppServerNotificationLocked(message provider.JSONLineRPCMessage) {
	method := message.Method
	var params map[string]any
	if len(message.Params) > 0 {
		_ = json.Unmarshal(message.Params, &params)
	}
	if params == nil {
		params = map[string]any{}
	}

	s.mu.Lock()
	turn := s.appServerTurn
	if method == "account/rateLimits/updated" && turn != nil {
		s.mu.Unlock()
		if !s.isRawAPIKey() && turn.callbacks != nil && turn.callbacks.OnProviderUsage != nil {
			turn.callbacks.OnProviderUsage(CodexRateLimits(params))
		}
		return
	}
	if turn == nil {
		s.pendingAppServerNotifications = append(s.pendingAppServerNotifications, message)
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()

	threadID, _ := params["threadId"].(string)
	turnID, _ := params["turnId"].(string)
	if threadID != "" && threadID != turn.threadID {
		return
	}
	if turnID != "" && turnID != turn.turnID {
		return
	}

	switch method {
	case "turn/plan/updated":
		if turn.callbacks != nil && turn.callbacks.OnPlan != nil {
			turn.callbacks.OnPlan(params["plan"])
		}
	case "turn/started":
		s.openAppServerReasoning(turn)
	case "item/agentMessage/delta":
		s.closeAppServerReasoning(turn)
		s.emitAppServerAssistantDelta(turn, params)
	case "item/reasoning/textDelta",
		"item/reasoning/summaryTextDelta",
		"item/plan/delta",
		"command/exec/outputDelta",
		"item/commandExecution/outputDelta",
		"item/fileChange/outputDelta":
		s.openAppServerReasoning(turn)
		delta, _ := params["delta"].(string)
		s.emitAppServerReasoning(turn, delta)
	case "item/started", "item/completed":
		s.handleAppServerItem(turn, message.Params, method == "item/completed")
	case "thread/tokenUsage/updated":
		s.handleAppServerUsage(turn, params)
	case "error":
		s.handleAppServerError(turn, params)
	case "turn/completed":
		s.handleAppServerTurnCompleted(turn, params)
	}
}

func (s *OpenaiCodexStrategy) handleAppServerItem(turn *codexAppServerTurnState, rawParams json.RawMessage, completed bool) {
	var envelope struct {
		Item json.RawMessage `json:"item"`
	}
	if json.Unmarshal(rawParams, &envelope) != nil || len(envelope.Item) == 0 || string(envelope.Item) == "null" {
		return
	}
	var item codexThreadItem
	if json.Unmarshal(envelope.Item, &item) != nil || item.Type == "" {
		return
	}

	if item.ID != "" {
		switch item.Type {
		case "commandExecution", "fileChange", "mcpToolCall", "dynamicToolCall", "webSearch", "collabAgentToolCall":
			if turn.callbacks != nil && turn.callbacks.OnToolProgress != nil {
				failed := item.Error != nil ||
					(item.ExitCode != nil && *item.ExitCode != 0) ||
					item.Status == "failed" ||
					item.Status == "declined" ||
					item.Status == "cancelled"

				name := item.Tool
				switch {
				case item.Type == "commandExecution":
					name = "command"
				case item.Type == "collabAgentToolCall":
					name = item.Type
				case name == "":
					name = item.Type
				}

				status := "running"
				if failed {
					status = "failed"
				} else if completed {
					status = "completed"
				}

				var diff string
				if len(item.Changes) == 1 {
					diff = item.Changes[0].Diff
				}
				paths := make([]string, 0, len(item.Changes))
				for _, ch := range item.Changes {
					if ch.Path != "" {
						paths = append(paths, ch.Path)
					}
				}
				var query string
				if item.Type == "webSearch" {
					query = item.Query
				}
				var model string
				if item.Type == "collabAgentToolCall" {
					model = item.Model
				}

				turn.callbacks.OnToolProgress(provider.ToolProgressUpdate{
					ID:         item.ID,
					Name:       name,
					Model:      model,
					Status:     status,
					Command:    item.Command,
					Output:     item.AggregatedOutput,
					Query:      query,
					Diff:       diff,
					Path:       strings.Join(paths, ", "),
					ExitCode:   item.ExitCode,
					DurationMs: item.DurationMs,
				})
			}
		}
	}

	switch item.Type {
	case "agentMessage":
		if completed && item.Text != "" {
			turn.mu.Lock()
			if turn.structuredOutputRequested && (item.Phase == "" || item.Phase == "final_answer") {
				turn.finalAnswer = item.Text
			}
			emitted := ""
			if item.ID != "" {
				emitted = turn.assistantTextByItemID[item.ID]
			}
			delta := item.Text
			if strings.HasPrefix(item.Text, emitted) {
				delta = item.Text[len(emitted):]
			}
			if delta != "" {
				turn.hasVisibleOutput = true
				if item.ID != "" {
					turn.assistantTextByItemID[item.ID] = item.Text
				}
			}
			turn.mu.Unlock()

			if delta != "" {
				s.closeAppServerReasoning(turn)
				if turn.onChunk != nil {
					turn.onChunk(delta)
				}
			}
		}

	case "reasoning":
		s.openAppServerReasoning(turn)
		for _, text := range item.Summary {
			s.emitAppServerReasoning(turn, text)
		}
		for _, text := range item.Content {
			s.emitAppServerReasoning(turn, text)
		}

	case "plan":
		if item.Text != "" {
			s.openAppServerReasoning(turn)
			s.emitAppServerReasoning(turn, item.Text)
		}

	case "commandExecution":
		if item.Command != "" {
			s.openAppServerReasoning(turn)
			s.emitAppServerReasoning(turn, "$ "+item.Command+"\n")
		}
		if turn.callbacks != nil && turn.callbacks.OnTool != nil {
			turn.callbacks.OnTool(provider.ToolEvent{
				Kind:    "tool_call",
				Name:    "command",
				Command: item.Command,
				Summary: sliceRunes(item.AggregatedOutput, responsePreviewMax),
				Details: string(envelope.Item),
			})
		}

	case "fileChange":
		if turn.callbacks != nil && turn.callbacks.OnTool != nil {
			for _, change := range item.Changes {
				if change.Path == "" {
					continue
				}
				summary := change.Kind
				if summary == "" {
					summary = change.Type
				}
				chBytes, _ := json.Marshal(change)
				turn.callbacks.OnTool(provider.ToolEvent{
					Kind:    "file_created",
					Name:    fileBaseName(change.Path),
					Path:    change.Path,
					Summary: summary,
					Details: string(chBytes),
				})
			}
		}

	case "mcpToolCall", "dynamicToolCall":
		if turn.callbacks != nil && turn.callbacks.OnTool != nil {
			name := item.Tool
			if name == "" {
				name = "tool"
			}
			turn.callbacks.OnTool(provider.ToolEvent{
				Kind:    "tool_call",
				Name:    name,
				Summary: item.Status,
				Details: string(envelope.Item),
			})
		}
	}
}

func (s *OpenaiCodexStrategy) emitAppServerAssistantDelta(turn *codexAppServerTurnState, params map[string]any) {
	delta, _ := params["delta"].(string)
	if delta == "" {
		return
	}
	itemID, _ := params["itemId"].(string)
	turn.mu.Lock()
	if itemID != "" {
		turn.assistantTextByItemID[itemID] += delta
	}
	turn.hasVisibleOutput = true
	turn.mu.Unlock()
	if turn.onChunk != nil {
		turn.onChunk(delta)
	}
}

func (s *OpenaiCodexStrategy) handleAppServerUsage(turn *codexAppServerTurnState, params map[string]any) {
	tokenUsage := provider.AsRecord(params["tokenUsage"])
	total := CodexTokenUsage(tokenUsage["total"])
	last := CodexTokenUsage(tokenUsage["last"])

	turn.mu.Lock()
	turn.providerTokens = &codexProviderTokens{Total: total, Last: last}
	turn.mu.Unlock()

	if tokenUsage["last"] == nil || turn.callbacks == nil || turn.callbacks.OnUsage == nil {
		return
	}
	inTok, outTok := 0, 0
	if last != nil {
		inTok = int(last.InputTokens)
		outTok = int(last.OutputTokens)
	}
	turn.callbacks.OnUsage(types.TokenUsage{
		InputTokens:  inTok,
		OutputTokens: outTok,
	})
}

func (s *OpenaiCodexStrategy) handleAppServerError(turn *codexAppServerTurnState, params map[string]any) {
	errObj := provider.AsRecord(params["error"])
	msg, _ := errObj["message"].(string)
	if msg == "" {
		msg = "Codex app-server turn failed"
	}
	turn.mu.Lock()
	turn.errorResult += msg
	turn.mu.Unlock()

	if params["willRetry"] == false {
		s.closeAppServerReasoning(turn)
		turn.finish(errors.New(msg))
	}
}

func (s *OpenaiCodexStrategy) handleAppServerTurnCompleted(turn *codexAppServerTurnState, params map[string]any) {
	turn.mu.Lock()
	if turn.completed {
		turn.mu.Unlock()
		return
	}
	errorResult := turn.errorResult
	hasVisible := turn.hasVisibleOutput
	structuredReq := turn.structuredOutputRequested
	finalAnswer := turn.finalAnswer
	turn.mu.Unlock()

	s.closeAppServerReasoning(turn)

	completedTurn := provider.AsRecord(params["turn"])
	status, _ := completedTurn["status"].(string)

	if s.WasStreamInterrupted() || status == "interrupted" {
		turn.finish(provider.ErrInterrupted)
		return
	}
	if status == "failed" {
		errObj := provider.AsRecord(completedTurn["error"])
		msg, _ := errObj["message"].(string)
		if msg == "" {
			msg = strings.TrimSpace(errorResult)
		}
		if msg == "" {
			msg = "Codex app-server turn failed"
		}
		turn.finish(errors.New(msg))
		return
	}
	if status != "completed" {
		turn.finish(errors.New("Codex app-server returned an unrecognized terminal status. Session not saved."))
		return
	}
	if !hasVisible {
		msg := strings.TrimSpace(errorResult)
		if msg == "" {
			msg = "Agent process completed successfully but returned no output. Session not saved."
		}
		turn.finish(errors.New(msg))
		return
	}
	if structuredReq {
		output, err := types.ParseStructuredOutput(finalAnswer)
		if err != nil {
			turn.finish(err)
			return
		}
		if turn.callbacks != nil && turn.callbacks.OnStructuredOutput != nil {
			turn.callbacks.OnStructuredOutput(output)
		}
	}
	turn.finish(nil)
}

func (s *OpenaiCodexStrategy) openAppServerReasoning(turn *codexAppServerTurnState) {
	turn.mu.Lock()
	if turn.reasoningOpen {
		turn.mu.Unlock()
		return
	}
	turn.reasoningOpen = true
	turn.mu.Unlock()
	if turn.callbacks != nil && turn.callbacks.OnReasoningStart != nil {
		turn.callbacks.OnReasoningStart()
	}
}

func (s *OpenaiCodexStrategy) emitAppServerReasoning(turn *codexAppServerTurnState, text string) {
	if text == "" {
		return
	}
	if turn.callbacks != nil && turn.callbacks.OnReasoningChunk != nil {
		turn.callbacks.OnReasoningChunk(text)
	}
}

func (s *OpenaiCodexStrategy) closeAppServerReasoning(turn *codexAppServerTurnState) {
	turn.mu.Lock()
	if !turn.reasoningOpen {
		turn.mu.Unlock()
		return
	}
	turn.reasoningOpen = false
	turn.mu.Unlock()
	if turn.callbacks != nil && turn.callbacks.OnReasoningEnd != nil {
		turn.callbacks.OnReasoningEnd()
	}
}
