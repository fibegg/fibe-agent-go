package provider

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/logger"
	"github.com/fibegg/fibe-agent-go/internal/types"
)

const InterruptedMessage = "INTERRUPTED"

// ErrInterrupted is returned when an in-flight provider turn is interrupted.
var ErrInterrupted = errors.New(InterruptedMessage)

// IsInterrupted reports whether err represents an interrupted turn.
func IsInterrupted(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, ErrInterrupted) || err.Error() == InterruptedMessage
}

// SteerResult represents the outcome of Strategy.SteerAgent.
type SteerResult string

const (
	SteerHandled        SteerResult = "handled"
	SteerQueued         SteerResult = "queued"
	SteerOutcomeUnknown SteerResult = "outcome_unknown"
)

// AuthConnection receives OAuth / device-code / manual-token callbacks during login.
type AuthConnection interface {
	SendAuthURLGenerated(url string)
	SendDeviceCode(code string)
	SendAuthManualToken()
	SendAuthSuccess()
	SendAuthStatus(status string)
	SendError(message string)
}

// LogoutConnection receives streaming output and completion callbacks during logout.
type LogoutConnection interface {
	SendLogoutOutput(text string)
	SendLogoutSuccess()
	SendError(message string)
}

// ThinkingStep represents a reasoning/status step emitted during a turn.
type ThinkingStep struct {
	ID        string
	Title     string
	Status    string // "pending" | "processing" | "complete"
	Details   string
	Timestamp time.Time
}

// ToolEvent represents a legacy story tool/file event emitted during a turn.
type ToolEvent struct {
	Kind    string // "file_created" | "tool_call"
	Name    string
	Path    string
	Summary string
	Command string
	Details string
}

// ToolProgressUpdate carries incremental updates to a ToolActivity item in TurnProgress.
type ToolProgressUpdate struct {
	ID         string
	Name       string
	Status     string // "running" | "completed" | "failed"
	Query      string
	Diff       string
	Command    string
	Path       string
	Output     string
	ExitCode   *int
	DurationMs *int64
	ParentID   string
	Role       string
	Model      string
}

// StreamingCallbacks receives turn streaming events from a Strategy.
type StreamingCallbacks struct {
	AskQuestions       func(ctx context.Context, questions []types.FormQuestion) ([][]string, error)
	OnPlan             func(steps any)
	OnToolProgress     func(tool ToolProgressUpdate)
	OnStructuredOutput func(value any)
	OnReasoningStart   func()
	OnReasoningChunk   func(text string)
	OnReasoningEnd     func()
	OnStep             func(step ThinkingStep)
	OnTool             func(event ToolEvent)
	OnAuthRequired     func(url string)
	OnUsage            func(usage types.TokenUsage)
	OnProviderUsage    func(snapshot types.ProviderUsageSnapshot)
}

// RuntimeOptions carries per-turn options such as structured output schema, effort, and fallback context.
type RuntimeOptions struct {
	ResponseFormat            *types.ResponseFormat
	Effort                    string
	PreviousAssistantMessages []string
}

// ConversationDataDirProvider exposes per-conversation and default data directories to a Strategy.
type ConversationDataDirProvider interface {
	GetConversationDataDir() string
	GetDefaultConversationDataDir() string
	GetConversationID() string
}

// StaticDataDirProvider is a simple value implementation of ConversationDataDirProvider.
type StaticDataDirProvider struct {
	DataDir        string
	DefaultDataDir string
	ConversationID string
}

func (s StaticDataDirProvider) GetConversationDataDir() string        { return s.DataDir }
func (s StaticDataDirProvider) GetDefaultConversationDataDir() string { return s.DefaultDataDir }
func (s StaticDataDirProvider) GetConversationID() string             { return s.ConversationID }

// UsageRefreshContext supplies credential-change timestamps and active model to RefreshProviderUsage.
type UsageRefreshContext struct {
	NotBeforeMs int64
	Model       string
}

// ForkDiscarder removes a freshly cloned local session if adoption or
// conversation persistence fails. A remote provider may own its own retention.
type ForkDiscarder interface {
	DiscardFork(id string) error
}

// Strategy is the contract implemented by all 8 fibe-agent provider backends.
type Strategy interface {
	ProviderUsageCredentialFiles() []string
	RefreshProviderUsage(ctx context.Context, cached *types.ProviderUsageSnapshot, refreshCtx *UsageRefreshContext) (*types.ProviderUsageSnapshot, error)

	SupportsStructuredOutput() bool
	EnsureSettings()
	GetWorkingDir() string
	PrepareWorkingDir()

	ExecuteAuth(conn AuthConnection)
	SubmitAuthCode(code string)
	CancelAuth()
	ClearCredentials()
	ExecuteLogout(conn LogoutConnection)
	// CheckAuthStatus returns an error only when ctx ended before the provider answered.
	CheckAuthStatus(ctx context.Context) (bool, error)

	GetModelArgs(model string) []string
	ListModels(ctx context.Context) ([]string, error)

	// InterruptAgent stops the running turn. A turn that is still starting ends before the provider gets its message.
	InterruptAgent()
	// ResetStreamInterrupted is called when a new turn is admitted, so every later InterruptAgent counts for that turn.
	ResetStreamInterrupted()
	SupportsSteerContent() bool
	SupportsImmediateSteer() bool
	SteerAgent(ctx context.Context, message string, queueFallback bool, reportUnknown bool) (SteerResult, error)

	HasNativeSessionSupport() bool
	SessionReady() bool
	ForkSession(ctx context.Context, model string) (string, error)
	AdoptSession(id string) error
	// ClearSession forgets the provider's session and unsent steer text, so the next message starts from nothing.
	ClearSession() error
	CompactSession(ctx context.Context, model string) error

	ExecutePromptStreaming(
		ctx context.Context,
		prompt string,
		model string,
		onChunk func(chunk string),
		callbacks *StreamingCallbacks,
		systemPrompt string,
		runtimeOpts *RuntimeOptions,
	) error
}

// encodeURIComponent matches JavaScript's encodeURIComponent (RFC 3986 unreserved + !'()*~).
func encodeURIComponent(s string) string {
	escaped := url.QueryEscape(s)
	escaped = strings.ReplaceAll(escaped, "+", "%20")
	escaped = strings.ReplaceAll(escaped, "%21", "!")
	escaped = strings.ReplaceAll(escaped, "%27", "'")
	escaped = strings.ReplaceAll(escaped, "%28", "(")
	escaped = strings.ReplaceAll(escaped, "%29", ")")
	escaped = strings.ReplaceAll(escaped, "%2A", "*")
	escaped = strings.ReplaceAll(escaped, "%7E", "~")
	return escaped
}

// Keep this independent of Agent login and provider credentials. It is
// inherited only through the loopback proxy URL given to provider clients.
var captureProxyPassword = rand.Text()

func ValidProxyPassword(password string) bool {
	return subtle.ConstantTimeCompare([]byte(password), []byte(captureProxyPassword)) == 1
}

// GetProxyEnv returns HTTP_PROXY, HTTPS_PROXY, and NODE_EXTRA_CA_CERTS when __FIBE_PROXY_PORT is set.
func GetProxyEnv(conversationID string) map[string]string {
	port := strings.TrimSpace(os.Getenv("__FIBE_PROXY_PORT"))
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
		return map[string]string{}
	}
	proxyURL := "http://" + encodeURIComponent(conversationID) + ":" + captureProxyPassword + "@127.0.0.1:" + port
	env := map[string]string{
		"HTTP_PROXY":  proxyURL,
		"HTTPS_PROXY": proxyURL,
	}
	if ca := strings.TrimSpace(os.Getenv("__FIBE_PROXY_CA_PATH")); ca != "" {
		env["NODE_EXTRA_CA_CERTS"] = ca
	}
	return env
}

// GetProviderRuntimeEnv merges GetProxyEnv with FIBE_CHAT_CONVERSATION_ID when conversationID is non-empty.
func GetProviderRuntimeEnv(conversationID string) map[string]string {
	env := GetProxyEnv(conversationID)
	if conversationID != "" {
		env["FIBE_CHAT_CONVERSATION_ID"] = conversationID
	}
	return env
}

// MergeEnv builds an exec.Cmd Env slice from base environ (usually os.Environ()) overlaid with overrides
// and with any keys in unsetKeys removed.
func MergeEnv(base []string, overrides map[string]string, unsetKeys ...string) []string {
	unset := make(map[string]bool, len(unsetKeys))
	for _, k := range unsetKeys {
		unset[k] = true
	}
	out := make([]string, 0, len(base)+len(overrides))
	seen := make(map[string]int, len(base)+len(overrides))
	for _, kv := range base {
		eq := strings.IndexByte(kv, '=')
		if eq <= 0 {
			continue
		}
		k := kv[:eq]
		if unset[k] {
			continue
		}
		if idx, exists := seen[k]; exists {
			out[idx] = kv
		} else {
			seen[k] = len(out)
			out = append(out, kv)
		}
	}
	for k, v := range overrides {
		if unset[k] {
			continue
		}
		kv := k + "=" + v
		if idx, exists := seen[k]; exists {
			out[idx] = kv
		} else {
			seen[k] = len(out)
			out = append(out, kv)
		}
	}
	return out
}

// BaseCLI provides shared CLI process tracking, pending steer queue, auth cancellation,
// proxy env helpers, and default optional Strategy method implementations (matching AbstractCLIStrategy).
type BaseCLI struct {
	Log             *logger.Logger
	UseAPITokenMode bool
	DataDir         ConversationDataDirProvider

	mu                   sync.Mutex
	currentStreamCmd     *exec.Cmd
	streamCancel         context.CancelFunc
	streamInterrupted    bool
	pendingSteerMessages []string
	authCancel           func()
}

func NewBaseCLI(loggerName string, useAPITokenMode bool, dataDir ConversationDataDirProvider) BaseCLI {
	return BaseCLI{
		Log:             logger.New(loggerName),
		UseAPITokenMode: useAPITokenMode,
		DataDir:         dataDir,
	}
}

func (b *BaseCLI) MissingSessionError(msg string) bool {
	return types.IsMissingSessionError(msg)
}

func (b *BaseCLI) StripANSI(s string) string {
	return types.StripANSI(s)
}

func (b *BaseCLI) PushPendingSteer(msg string) {
	b.mu.Lock()
	b.pendingSteerMessages = append(b.pendingSteerMessages, msg)
	b.mu.Unlock()
}

func (b *BaseCLI) ConsumePendingMessages() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.pendingSteerMessages) == 0 {
		return ""
	}
	joined := strings.Join(b.pendingSteerMessages, "\n\n")
	b.pendingSteerMessages = nil
	return joined
}

func (b *BaseCLI) BuildPromptWithPending(prompt, systemPrompt string) string {
	pending := b.ConsumePendingMessages()
	final := prompt
	if pending != "" {
		final = "[Operator Interruption]\n" + pending + "\n\n" + prompt
	}
	if systemPrompt != "" {
		final = systemPrompt + "\n" + final
	}
	return final
}

// NewStreamCommand gives each CLI turn a private process group. Its
// stdout/stderr readers run until EOF before Wait. A helper inheriting
// either pipe must therefore stop with the wrapper on cancellation.
func NewStreamCommand(ctx context.Context, executable string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil || cmd.Process.Pid <= 0 {
			return os.ErrProcessDone
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	return cmd
}

func (b *BaseCLI) SetStreamProcess(cmd *exec.Cmd, cancel context.CancelFunc) {
	b.mu.Lock()
	b.currentStreamCmd = cmd
	b.streamCancel = cancel
	interrupted := b.streamInterrupted
	b.mu.Unlock()
	if interrupted {
		b.InterruptAgent()
	}
}

func (b *BaseCLI) ClearStreamProcess(cmd *exec.Cmd) {
	b.mu.Lock()
	if b.currentStreamCmd == cmd {
		b.currentStreamCmd = nil
		b.streamCancel = nil
	}
	b.mu.Unlock()
}

func (b *BaseCLI) ResetStreamInterrupted() {
	b.mu.Lock()
	b.streamInterrupted = false
	b.mu.Unlock()
}

func (b *BaseCLI) WasStreamInterrupted() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.streamInterrupted
}

func (b *BaseCLI) MarkStreamInterrupted() {
	b.mu.Lock()
	b.streamInterrupted = true
	b.mu.Unlock()
}

func (b *BaseCLI) InterruptAgent() {
	b.mu.Lock()
	b.streamInterrupted = true
	cmd := b.currentStreamCmd
	cancel := b.streamCancel
	b.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Signal(syscall.SIGTERM)
	}
}

func (b *BaseCLI) SteerAgent(_ context.Context, message string, queueFallback bool, _ bool) (SteerResult, error) {
	if queueFallback {
		b.PushPendingSteer(message)
	}
	// A turn that is still starting has to deliver its own message first.
	b.mu.Lock()
	started := b.currentStreamCmd != nil
	b.mu.Unlock()
	if started {
		b.InterruptAgent()
	}
	return SteerQueued, nil
}

func (b *BaseCLI) SetAuthCancel(fn func()) {
	b.mu.Lock()
	b.authCancel = fn
	b.mu.Unlock()
}

func (b *BaseCLI) CancelAuth() {
	b.mu.Lock()
	fn := b.authCancel
	b.authCancel = nil
	b.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func (b *BaseCLI) ConversationID() string {
	if b.DataDir == nil {
		return ""
	}
	return b.DataDir.GetConversationID()
}

func (b *BaseCLI) GetProxyEnv() map[string]string {
	return GetProxyEnv(b.ConversationID())
}

func (b *BaseCLI) GetProviderRuntimeEnv() map[string]string {
	return GetProviderRuntimeEnv(b.ConversationID())
}

// Default optional Strategy hooks (overridden by providers that support them).

func (b *BaseCLI) ProviderUsageCredentialFiles() []string { return nil }
func (b *BaseCLI) RefreshProviderUsage(_ context.Context, _ *types.ProviderUsageSnapshot, _ *UsageRefreshContext) (*types.ProviderUsageSnapshot, error) {
	return nil, nil
}
func (b *BaseCLI) SupportsStructuredOutput() bool { return false }
func (b *BaseCLI) EnsureSettings()                {}
func (b *BaseCLI) PrepareWorkingDir()             {}
func (b *BaseCLI) GetModelArgs(string) []string   { return nil }
func (b *BaseCLI) ListModels(context.Context) ([]string, error) {
	return nil, nil
}
func (b *BaseCLI) SupportsSteerContent() bool   { return false }
func (b *BaseCLI) SupportsImmediateSteer() bool { return false }
func (b *BaseCLI) HasNativeSessionSupport() bool {
	return false
}
func (b *BaseCLI) SessionReady() bool { return false }
func (b *BaseCLI) ForkSession(context.Context, string) (string, error) {
	return "", errors.New("session fork is not supported by this provider")
}
func (b *BaseCLI) AdoptSession(string) error {
	return errors.New("session adoption is not supported by this provider")
}
func (b *BaseCLI) CompactSession(context.Context, string) error {
	return errors.New("session compaction is not supported by this provider")
}
