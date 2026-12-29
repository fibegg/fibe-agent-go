package antigravity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/creack/pty"

	"github.com/fibegg/fibe-agent-go/internal/provider"
	"github.com/fibegg/fibe-agent-go/internal/types"
)

const (
	antigravityWorkspaceSubdir = "antigravity_workspace"
	sessionMarkerFile          = ".antigravity_session"
	authPrompt                 = `Authenticate Antigravity CLI and respond with "authenticated".`
	authTimeout                = "5m"
)

var (
	antigravityBaseDefaultArgs = []provider.ArgEntry{
		{Flag: "--print-timeout", Value: "30m"},
	}
	antigravityBaseBlockedArgs = []provider.ArgEntry{
		{Flag: "--print", Value: false},
		{Flag: "--prompt", Value: false},
		{Flag: "-p", Value: false},
		{Flag: "--prompt-interactive", Value: false},
		{Flag: "-i", Value: false},
		{Flag: "--continue", Value: false},
		{Flag: "-c", Value: false},
		{Flag: "--conversation", Value: false},
		{Flag: "--input-format", Value: false},
		{Flag: "--output-format", Value: "stream-json"},
		{Flag: "--dangerously-skip-permissions", Value: true},
		{Flag: "--sandbox", Value: true},
	}

	googleOAuthURLRe      = regexp.MustCompile(`https://accounts\.google\.com/o/oauth2/[^\s"'<>]+`)
	missingConversationRe = regexp.MustCompile(`(?i)Warning:\s*conversation\s+"([^"]+)"\s+not found\.`)
	authFailureRe         = regexp.MustCompile(`(?i)(?:authentication timed out|authentication failed|failed to authenticate|Error:\s*authentication)`)
	modelSlugRe           = regexp.MustCompile(`^[a-z0-9][a-z0-9._/-]*$`)
)

func getAntigravityBinName() string {
	if runtime.GOOS == "windows" {
		return "agy.exe"
	}
	return "agy"
}

func getAntigravityGeminiDir() string {
	if v := strings.TrimSpace(os.Getenv("ANTIGRAVITY_HOME")); v != "" {
		return v
	}
	if v := strings.TrimSpace(os.Getenv("SESSION_DIR")); v != "" {
		return v
	}
	home := os.Getenv("HOME")
	if home == "" {
		home = "/home/node"
	}
	return filepath.Join(home, ".gemini")
}

func getAntigravityCommand() string {
	if v := strings.TrimSpace(os.Getenv("ANTIGRAVITY_BIN")); v != "" {
		return v
	}
	return getAntigravityBinName()
}

func getHomeRootForGeminiDir(geminiDir string) string {
	normalized, err := filepath.Abs(geminiDir)
	if err != nil {
		normalized = geminiDir
	}
	base := filepath.Base(normalized)
	if base == "antigravity-cli" {
		return filepath.Dir(filepath.Dir(normalized))
	}
	if base == ".gemini" {
		return filepath.Dir(normalized)
	}
	if home := os.Getenv("HOME"); home != "" {
		return home
	}
	return filepath.Dir(normalized)
}

func getAntigravityDataDir(geminiDir string) string {
	normalized, err := filepath.Abs(geminiDir)
	if err != nil {
		normalized = geminiDir
	}
	if filepath.Base(normalized) == "antigravity-cli" {
		return normalized
	}
	return filepath.Join(normalized, "antigravity-cli")
}

func getLastConversationsPath(geminiDir string) string {
	return filepath.Join(getAntigravityDataDir(geminiDir), "cache", "last_conversations.json")
}

func hasAntigravityKeyringState(geminiDir string) bool {
	keyringDir := filepath.Join(geminiDir, ".local", "share", "keyrings")
	entries, err := os.ReadDir(keyringDir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		info, err := e.Info()
		if err == nil && info.Size() > 0 {
			return true
		}
	}
	return false
}

// BuildAntigravityArgs builds CLI arguments for `agy`, preserving flag precedence and dash-safe `--prompt=`.
func BuildAntigravityArgs(prompt, sessionID, model, effort string) []string {
	normalizedModel := strings.TrimSpace(model)
	normalizedEffort := strings.ToLower(types.EffortOverride(effort))

	blocked := make([]provider.ArgEntry, 0, len(antigravityBaseBlockedArgs)+3)
	blocked = append(blocked, antigravityBaseBlockedArgs...)
	if normalizedModel != "" && normalizedModel != "undefined" {
		blocked = append(blocked,
			provider.ArgEntry{Flag: "--model", Value: false},
			provider.ArgEntry{Flag: "-m", Value: false},
		)
	}
	if normalizedEffort != "" {
		blocked = append(blocked, provider.ArgEntry{Flag: "--effort", Value: false})
	}

	args := provider.BuildProviderArgs(provider.ProviderArgsConfig{
		DefaultArgs: antigravityBaseDefaultArgs,
		BlockedArgs: blocked,
	})

	if normalizedModel != "" && normalizedModel != "undefined" {
		args = append(args, "--model", normalizedModel)
	}
	switch normalizedEffort {
	case "low", "medium", "high":
		args = append(args, "--effort", normalizedEffort)
	case "xhigh", "max":
		args = append(args, "--effort", "high")
	}
	if sessionID != "" {
		args = append(args, "--conversation", sessionID)
	}
	args = append(args, "--prompt="+prompt)
	return args
}

// Strategy implements the Antigravity (`agy`) CLI provider strategy matching antigravity.strategy.ts.
type Strategy struct {
	provider.BaseCLI
	paths *provider.ConversationPaths

	mu          sync.Mutex
	authEpoch   uint64
	authPTY     *os.File
	authCmd     *exec.Cmd
	currentConn provider.AuthConnection
}

var _ provider.Strategy = (*Strategy)(nil)

// New creates a new AntigravityStrategy instance.
func New(useAPITokenMode bool, dataDir provider.ConversationDataDirProvider) *Strategy {
	cwd, _ := os.Getwd()
	return &Strategy{
		BaseCLI: provider.NewBaseCLI("AntigravityStrategy", useAPITokenMode, dataDir),
		paths: provider.NewConversationPaths(provider.ConversationPathsOptions{
			ConversationDataDir:  dataDir,
			WorkspaceSubdir:      antigravityWorkspaceSubdir,
			FallbackWorkspaceDir: filepath.Join(cwd, antigravityWorkspaceSubdir),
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

func (s *Strategy) getGeminiDirForSession() string {
	return getAntigravityGeminiDir()
}

func (s *Strategy) getAPIKey() string {
	for _, key := range []string{"GEMINI_API_KEY", "GOOGLE_GENERATIVE_AI_API_KEY", "GOOGLE_API_KEY"} {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			return v
		}
	}
	raw, err := os.ReadFile(filepath.Join(s.getGeminiDirForSession(), "auth.json"))
	if err != nil {
		return ""
	}
	var saved map[string]any
	if json.Unmarshal(raw, &saved) != nil {
		return ""
	}
	if v, ok := saved["api_key"].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

func (s *Strategy) EnsureSettings() {
	dataDir := getAntigravityDataDir(s.getGeminiDirForSession())
	_ = os.MkdirAll(filepath.Join(dataDir, "cache"), 0o755)
	settingsPath := filepath.Join(dataDir, "settings.json")
	settings := make(map[string]any)
	if raw, err := os.ReadFile(settingsPath); err == nil {
		var parsed map[string]any
		if json.Unmarshal(raw, &parsed) == nil && parsed != nil {
			settings = parsed
		}
	}
	if s.UseAPITokenMode && s.getAPIKey() != "" {
		settings["modelProvider"] = "gemini"
	} else if settings["modelProvider"] == "gemini" {
		delete(settings, "modelProvider")
	}
	if b, err := json.MarshalIndent(settings, "", "  "); err == nil {
		_ = os.WriteFile(settingsPath, b, 0o600)
	}
}

func (s *Strategy) GetModelArgs(model string) []string {
	m := strings.TrimSpace(model)
	if m == "" || m == "undefined" {
		return nil
	}
	return []string{"--model", m}
}

func (s *Strategy) ListModels(ctx context.Context) ([]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	s.EnsureSettings()
	listCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	cmd := exec.CommandContext(listCtx, getAntigravityCommand(), "models")
	cmd.Env = s.getAntigravityProcessEnv(nil)
	cmd.Stdin = nil
	out, err := cmd.Output()
	if err != nil {
		return []string{}, nil
	}
	cleaned := s.StripANSI(string(out))
	seen := make(map[string]bool)
	models := make([]string, 0)
	for _, line := range strings.Split(cleaned, "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) == 0 {
			continue
		}
		slug := fields[0]
		if !modelSlugRe.MatchString(slug) || slug == "model" || seen[slug] {
			continue
		}
		seen[slug] = true
		models = append(models, slug)
	}
	return models, nil
}

func (s *Strategy) HasNativeSessionSupport() bool {
	return s.paths.ReadSessionMarker() != ""
}

func (s *Strategy) ExecuteAuth(conn provider.AuthConnection) {
	s.mu.Lock()
	s.cancelAuthLocked()
	epoch := s.authEpoch
	s.currentConn = conn
	s.mu.Unlock()

	if s.UseAPITokenMode {
		if s.getAPIKey() != "" {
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

	s.EnsureSettings()
	s.PrepareWorkingDir()

	// agy reads OAuth codes from /dev/tty; spawn under a PTY scoped to this run.
	cmd := exec.Command(getAntigravityCommand(), "--prompt="+authPrompt, "--print-timeout", authTimeout)
	cmd.Dir = s.GetWorkingDir()
	cmd.Env = provider.MergeEnv(s.getAntigravityProcessEnv(nil), map[string]string{
		"TERM": "xterm-256color",
	})

	s.mu.Lock()
	if s.authEpoch != epoch {
		s.mu.Unlock()
		return
	}
	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: 120, Rows: 30})
	if err != nil {
		s.currentConn = nil
		s.mu.Unlock()
		if conn != nil {
			conn.SendError(err.Error())
			conn.SendAuthStatus("unauthenticated")
		}
		return
	}

	stop := func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = ptmx.Close()
	}
	timer := time.AfterFunc(360*time.Second, stop)
	s.authPTY = ptmx
	s.authCmd = cmd
	s.SetAuthCancel(func() {
		timer.Stop()
		stop()
	})
	s.mu.Unlock()

	go func() {
		defer timer.Stop()
		var output strings.Builder
		authURLExtracted := false
		buf := make([]byte, 4096)
		for {
			n, rErr := ptmx.Read(buf)
			if n > 0 {
				output.Write(buf[:n])
				if !authURLExtracted {
					if match := googleOAuthURLRe.FindString(s.StripANSI(output.String())); match != "" {
						authURLExtracted = true
						s.mu.Lock()
						activeConn := s.currentConn
						stillActive := s.authCmd == cmd
						s.mu.Unlock()
						if stillActive && activeConn != nil {
							activeConn.SendAuthURLGenerated(match)
						}
					}
				}
			}
			if rErr != nil {
				break
			}
		}
		waitErr := cmd.Wait()
		_ = ptmx.Close()

		exitCode := 0
		if waitErr != nil {
			var exitErr *exec.ExitError
			if errors.As(waitErr, &exitErr) {
				exitCode = exitErr.ExitCode()
			} else {
				exitCode = -1
			}
		}

		s.mu.Lock()
		if s.authCmd != cmd {
			s.mu.Unlock()
			return
		}
		s.authCmd = nil
		s.authPTY = nil
		activeConn := s.currentConn
		s.currentConn = nil
		s.SetAuthCancel(nil)
		s.mu.Unlock()

		if activeConn == nil {
			return
		}
		fullOutput := output.String()
		if exitCode != 0 || authFailureRe.MatchString(fullOutput) || types.DetectProviderAuthFailure("Antigravity", fullOutput) != nil {
			activeConn.SendAuthStatus("unauthenticated")
		} else {
			activeConn.SendAuthSuccess()
		}
	}()
}

func (s *Strategy) SubmitAuthCode(code string) {
	trimmed := strings.TrimSpace(code)
	if trimmed == "" {
		s.mu.Lock()
		conn := s.currentConn
		s.mu.Unlock()
		if conn != nil {
			conn.SendAuthStatus("unauthenticated")
		}
		return
	}
	if s.UseAPITokenMode {
		geminiDir := s.getGeminiDirForSession()
		_ = os.MkdirAll(geminiDir, 0o755)
		data, _ := json.Marshal(map[string]string{"api_key": trimmed})
		_ = os.WriteFile(filepath.Join(geminiDir, "auth.json"), data, 0o600)
		s.EnsureSettings()
		s.mu.Lock()
		conn := s.currentConn
		s.currentConn = nil
		s.mu.Unlock()
		if conn != nil {
			conn.SendAuthSuccess()
		}
		return
	}

	s.mu.Lock()
	ptmx := s.authPTY
	s.mu.Unlock()
	if ptmx != nil {
		_, _ = ptmx.Write([]byte(trimmed + "\r"))
	}
}

func (s *Strategy) CancelAuth() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancelAuthLocked()
}

func (s *Strategy) cancelAuthLocked() {
	s.authEpoch++
	s.authCmd = nil
	s.authPTY = nil
	s.currentConn = nil
	s.BaseCLI.CancelAuth()
}

func (s *Strategy) ClearCredentials() {
	geminiDir := s.getGeminiDirForSession()
	_ = os.RemoveAll(getAntigravityDataDir(geminiDir))
	_ = os.RemoveAll(filepath.Join(geminiDir, ".local", "share", "keyrings"))
	s.clearCredentialMarker()
	_ = s.paths.ClearSessionMarker()
}

func (s *Strategy) ClearSession() error {
	s.ConsumePendingMessages()
	return s.paths.ClearSessionMarker()
}

func (s *Strategy) ExecuteLogout(conn provider.LogoutConnection) {
	s.ClearCredentials()
	if conn != nil {
		conn.SendLogoutSuccess()
	}
}

func (s *Strategy) ProviderUsageCredentialFiles() []string {
	dir := s.getGeminiDirForSession()
	files := []string{
		filepath.Join(dir, "auth.json"),
		filepath.Join(getAntigravityDataDir(dir), "auth.json"),
	}
	keyrings := filepath.Join(dir, ".local", "share", "keyrings")
	if entries, err := os.ReadDir(keyrings); err == nil {
		for _, e := range entries {
			files = append(files, filepath.Join(keyrings, e.Name()))
		}
	}
	return files
}

func (s *Strategy) RefreshProviderUsage(ctx context.Context, _ *types.ProviderUsageSnapshot, _ *provider.UsageRefreshContext) (*types.ProviderUsageSnapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.UseAPITokenMode && s.getAPIKey() != "" {
		snap := provider.NewUsageSnapshot("antigravity", "api_key")
		snap.Status = "healthy"
		return &snap, nil
	}

	isolatedHome, err := os.MkdirTemp("", "fibe-agy-usage-*")
	if err != nil {
		snap := GoogleQuotaUsage(nil, "antigravity")
		return &snap, nil
	}
	defer func() { _ = os.RemoveAll(isolatedHome) }()

	dir := s.getGeminiDirForSession()
	sessionData := getAntigravityDataDir(dir)
	if err := os.MkdirAll(filepath.Join(isolatedHome, ".gemini"), 0o700); err != nil {
		snap := GoogleQuotaUsage(nil, "antigravity")
		return &snap, nil
	}
	if _, err := os.Stat(sessionData); err == nil {
		absSessionData, absErr := filepath.Abs(sessionData)
		if absErr != nil {
			absSessionData = sessionData
		}
		_ = os.Symlink(absSessionData, filepath.Join(isolatedHome, ".gemini", "antigravity-cli"))
	}

	usageEnv := provider.MergeEnv(s.getAntigravityProcessEnv(nil), map[string]string{
		"HOME":            isolatedHome,
		"XDG_CONFIG_HOME": filepath.Join(dir, ".config"),
		"XDG_DATA_HOME":   filepath.Join(dir, ".local", "share"),
		"XDG_STATE_HOME":  filepath.Join(dir, ".local", "state"),
		"XDG_CACHE_HOME":  filepath.Join(dir, ".cache"),
	})

	payload := provider.ReadUsageCommand(ctx, getAntigravityCommand(), []string{"usage", "--json"}, "", usageEnv, 5*time.Second)
	snap := GoogleQuotaUsage(payload, "antigravity")
	return &snap, nil
}

func (s *Strategy) CheckAuthStatus(_ context.Context) (bool, error) {
	if s.UseAPITokenMode {
		return s.getAPIKey() != "", nil
	}
	return s.hasAntigravityConversationState(), nil
}

func (s *Strategy) SteerAgent(_ context.Context, message string, queueFallback bool, _ bool) (provider.SteerResult, error) {
	trimmed := strings.TrimSpace(message)
	if trimmed == "" {
		return provider.SteerQueued, nil
	}
	if queueFallback {
		s.PushPendingSteer(trimmed)
	}
	return provider.SteerQueued, nil
}

func formatStepIndex(v any) (string, bool) {
	if v == nil {
		return "", false
	}
	switch val := v.(type) {
	case float64:
		if math.Trunc(val) == val {
			return strconv.FormatInt(int64(val), 10), true
		}
		return strconv.FormatFloat(val, 'f', -1, 64), true
	case int:
		return strconv.Itoa(val), true
	case int64:
		return strconv.FormatInt(val, 10), true
	case string:
		return val, true
	default:
		return fmt.Sprintf("%v", val), true
	}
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

type agyResult struct {
	Status         string
	Response       string
	Error          string
	ConversationID string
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
	if ctx == nil {
		ctx = context.Background()
	}
	if s.WasStreamInterrupted() {
		return provider.ErrInterrupted
	}
	s.EnsureSettings()
	s.PrepareWorkingDir()

	sessionID := s.paths.ReadSessionMarker()
	effort := ""
	if runtimeOpts != nil {
		effort = runtimeOpts.Effort
	}
	args := BuildAntigravityArgs(
		s.BuildPromptWithPending(prompt, systemPrompt),
		sessionID,
		model,
		effort,
	)

	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	cmd := provider.NewStreamCommand(streamCtx, getAntigravityCommand(), args...)
	cmd.Dir = s.GetWorkingDir()
	cmd.Env = s.getAntigravityProcessEnv(nil)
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
	var lineBuffer string
	var stderrBuf strings.Builder
	var result *agyResult
	var emittedText strings.Builder
	parseError := false
	authURLEmitted := false
	diagnosticsStarted := false

	readLine := func(line string) {
		if strings.TrimSpace(line) == "" {
			return
		}
		var event map[string]any
		if err := json.Unmarshal([]byte(line), &event); err != nil || event == nil {
			mu.Lock()
			parseError = true
			mu.Unlock()
			return
		}
		evName := strField(event, "event")
		switch evName {
		case "step_update":
			step := provider.AsRecord(event["step_update"])
			stepType := strField(step, "step_type")
			stepState := strField(step, "state")
			stepToolName := strField(step, "tool_name")
			idxStr, hasIdx := formatStepIndex(step["step_index"])

			if stepType == "agent_response" {
				if delta, ok := step["text_delta"].(string); ok {
					emittedText.WriteString(delta)
					if onChunk != nil {
						onChunk(delta)
					}
				}
			}
			if stepType == "tool" {
				info := provider.AsRecord(step["tool_info"])
				params := provider.AsRecord(info["parameters"])
				errObj := provider.AsRecord(info["error"])
				errMsg := strField(errObj, "message")
				outStr := strField(info, "output")
				toolName := strField(info, "name")
				if toolName == "" {
					toolName = stepToolName
				}
				cmdLine := strField(params, "CommandLine")
				pathVal := strField(params, "TargetFile")
				if pathVal == "" {
					pathVal = strField(params, "AbsolutePath")
				}

				if hasIdx && callbacks != nil && callbacks.OnToolProgress != nil {
					status := "running"
					if info["error"] != nil || stepState == "FAILED" {
						status = "failed"
					} else if stepState == "DONE" {
						status = "completed"
					}
					outVal := outStr
					if errMsg != "" {
						outVal = errMsg
					}
					callbacks.OnToolProgress(provider.ToolProgressUpdate{
						ID:      "antigravity-" + idxStr,
						Name:    toolName,
						Status:  status,
						Command: cmdLine,
						Path:    pathVal,
						Output:  outVal,
					})
				}
				if callbacks != nil && callbacks.OnTool != nil {
					displayName := toolName
					if displayName == "" {
						displayName = "tool"
					}
					detailsBytes, _ := json.Marshal(params)
					summary := outStr
					if summary == "" {
						summary = errMsg
					}
					callbacks.OnTool(provider.ToolEvent{
						Kind:    "tool_call",
						Name:    displayName,
						Command: cmdLine,
						Path:    pathVal,
						Details: string(detailsBytes),
						Summary: summary,
					})
				}
			}
			if callbacks != nil && callbacks.OnStep != nil {
				stepID := "antigravity"
				if hasIdx {
					stepID = "antigravity-" + idxStr
				}
				title := stepToolName
				if title == "" {
					title = stepType
				}
				if title == "" {
					title = "Antigravity"
				}
				st := "processing"
				if stepState == "DONE" {
					st = "complete"
				}
				callbacks.OnStep(provider.ThinkingStep{
					ID:        stepID,
					Title:     title,
					Status:    st,
					Timestamp: time.Now(),
				})
			}

		case "result":
			resMap := provider.AsRecord(event["result"])
			outcome := &agyResult{
				Status:         strField(resMap, "status"),
				Response:       strField(resMap, "response"),
				Error:          strField(resMap, "error"),
				ConversationID: strField(resMap, "conversation_id"),
			}
			mu.Lock()
			result = outcome
			mu.Unlock()

			rawUsage := resMap["usage"]
			if usageMap, ok := rawUsage.(map[string]any); ok && usageMap != nil {
				if callbacks != nil && callbacks.OnUsage != nil {
					callbacks.OnUsage(types.TokenUsage{
						InputTokens:  intField(usageMap, "input_tokens"),
						OutputTokens: intField(usageMap, "output_tokens"),
					})
				}
			}
			if callbacks != nil && callbacks.OnProviderUsage != nil {
				counts := provider.AsRecord(rawUsage)
				apiKey := s.UseAPITokenMode && s.getAPIKey() != ""
				authMode := "oauth"
				if apiKey {
					authMode = "api_key"
				}
				snap := provider.NewUsageSnapshot("antigravity", authMode)
				if outcome.Status == "SUCCESS" {
					snap.Status = "healthy"
				} else {
					snap.Status = "unknown"
				}
				if rawUsage != nil {
					snap.SessionUsage = provider.BuildSessionUsage(
						firstNonNil(counts["input_tokens"], counts["inputTokens"]),
						firstNonNil(counts["output_tokens"], counts["outputTokens"]),
						firstNonNil(counts["cached_input_tokens"], counts["cachedInputTokens"]),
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
				lineBuffer += string(buf[:n])
				lines := strings.Split(lineBuffer, "\n")
				lineBuffer = lines[len(lines)-1]
				for _, l := range lines[:len(lines)-1] {
					readLine(l)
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
				diagnostic := s.StripANSI(string(buf[:n]))
				mu.Lock()
				stderrBuf.WriteString(diagnostic)
				fullStderr := stderrBuf.String()
				needStart := false
				if strings.TrimSpace(diagnostic) != "" && callbacks != nil && callbacks.OnReasoningChunk != nil {
					if !diagnosticsStarted {
						diagnosticsStarted = true
						needStart = true
					}
				}
				var authURL string
				if !authURLEmitted {
					if match := googleOAuthURLRe.FindString(fullStderr); match != "" {
						authURLEmitted = true
						authURL = match
					}
				}
				mu.Unlock()

				if needStart && callbacks.OnReasoningStart != nil {
					callbacks.OnReasoningStart()
				}
				if strings.TrimSpace(diagnostic) != "" && callbacks != nil && callbacks.OnReasoningChunk != nil {
					callbacks.OnReasoningChunk(diagnostic)
				}
				if authURL != "" && callbacks != nil && callbacks.OnAuthRequired != nil {
					callbacks.OnAuthRequired(authURL)
				}
			}
			if rErr != nil {
				return
			}
		}
	}()

	wg.Wait()
	waitErr := cmd.Wait()

	if diagnosticsStarted && callbacks != nil && callbacks.OnReasoningEnd != nil {
		callbacks.OnReasoningEnd()
	}

	if strings.TrimSpace(lineBuffer) != "" {
		readLine(lineBuffer)
	}

	if s.WasStreamInterrupted() || ctx.Err() != nil {
		return provider.ErrInterrupted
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

	var failureParts []string
	if result != nil && result.Error != "" {
		failureParts = append(failureParts, result.Error)
	}
	if se := stderrBuf.String(); se != "" {
		failureParts = append(failureParts, se)
	}
	failure := strings.Join(failureParts, "\n")

	// A turn that answered may still have logged error text from its tools; only
	// a failed turn is judged by that text.
	succeeded := exitCode == 0 && result != nil && result.Status == "SUCCESS" && !parseError &&
		strings.TrimSpace(result.Response) != ""
	if !succeeded {
		authErr := types.DetectProviderAuthFailure("Antigravity", failure)
		if authErr != nil || authFailureRe.MatchString(failure) {
			s.clearAuthStatusMarkers()
			if authErr != nil {
				return authErr
			}
			return errors.New("Authentication required. Please sign in with Google Antigravity.")
		}

		if s.MissingSessionError(failure) || missingConversationRe.MatchString(failure) {
			_ = s.paths.ClearSessionMarker()
			return errors.New("Stored Antigravity conversation was not found. Retry to start a fresh provider conversation.")
		}

		if exitCode != 0 || result == nil || result.Status != "SUCCESS" || parseError {
			if failure != "" {
				return errors.New(failure)
			}
			reason := "missing result"
			if result != nil && result.Status != "" {
				reason = result.Status
			} else if exitCode != 0 {
				reason = strconv.Itoa(exitCode)
			}
			return fmt.Errorf("Antigravity did not complete successfully (%s).", reason)
		}

		return errors.New("Antigravity completed without a response.")
	}

	response := result.Response

	// Result.response describes only the current turn. Deduplicate against deltas already emitted.
	emitted := emittedText.String()
	if onChunk != nil {
		if emitted == "" {
			onChunk(response)
		} else if strings.HasPrefix(response, emitted) && len(response) > len(emitted) {
			onChunk(response[len(emitted):])
		}
	}
	if result.ConversationID != "" {
		_ = s.paths.WriteSessionMarker(result.ConversationID)
	}
	return nil
}

func (s *Strategy) getAntigravityProcessEnv(extra map[string]string) []string {
	geminiDir := s.getGeminiDirForSession()
	overrides := make(map[string]string)
	for k, v := range s.GetProviderRuntimeEnv() {
		overrides[k] = v
	}
	for k, v := range extra {
		overrides[k] = v
	}
	overrides["HOME"] = getHomeRootForGeminiDir(geminiDir)
	overrides["XDG_CONFIG_HOME"] = envOr(os.Getenv("XDG_CONFIG_HOME"), filepath.Join(geminiDir, ".config"))
	overrides["XDG_DATA_HOME"] = envOr(os.Getenv("XDG_DATA_HOME"), filepath.Join(geminiDir, ".local", "share"))
	overrides["XDG_STATE_HOME"] = envOr(os.Getenv("XDG_STATE_HOME"), filepath.Join(geminiDir, ".local", "state"))
	overrides["XDG_CACHE_HOME"] = envOr(os.Getenv("XDG_CACHE_HOME"), filepath.Join(geminiDir, ".cache"))
	overrides["BROWSER"] = "/bin/true"
	overrides["DISPLAY"] = ""
	overrides["NO_BROWSER"] = "true"
	if s.UseAPITokenMode {
		if apiKey := s.getAPIKey(); apiKey != "" {
			overrides["GEMINI_API_KEY"] = apiKey
		}
	}
	return provider.MergeEnv(os.Environ(), overrides)
}

func envOr(val, fallback string) string {
	if strings.TrimSpace(val) != "" {
		return val
	}
	return fallback
}

func (s *Strategy) hasAntigravityConversationState() bool {
	geminiDir := s.getGeminiDirForSession()
	if _, err := os.Stat(getLastConversationsPath(geminiDir)); err == nil {
		return true
	}
	if _, err := os.Stat(filepath.Join(geminiDir, "auth.json")); err == nil {
		return true
	}
	if hasAntigravityKeyringState(geminiDir) {
		return true
	}
	return false
}

func (s *Strategy) clearCredentialMarker() {
	_ = os.Remove(filepath.Join(s.getGeminiDirForSession(), "auth.json"))
}

func (s *Strategy) clearAuthStatusMarkers() {
	s.clearCredentialMarker()
	_ = os.Remove(getLastConversationsPath(s.getGeminiDirForSession()))
	_ = os.RemoveAll(filepath.Join(s.getGeminiDirForSession(), ".local", "share", "keyrings"))
	_ = s.paths.ClearSessionMarker()
}
