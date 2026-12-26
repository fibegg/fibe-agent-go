package mock

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/fibegg/fibe-agent-go/internal/provider"
	"github.com/fibegg/fibe-agent-go/internal/types"
)

const (
	defaultMockAuthDelay   = 1000 * time.Millisecond
	defaultMockLogoutDelay = 500 * time.Millisecond
	mockEchoPromptEnv      = "MOCK_ECHO_PROMPT"
)

var mockProviderArgsConfig = provider.ProviderArgsConfig{
	DefaultArgs: nil,
	BlockedArgs: []provider.ArgEntry{
		{Flag: "--dangerously-skip-permissions", Value: false},
		{Flag: "--dangerously-bypass-approvals-and-sandbox", Value: false},
		{Flag: "--daemon", Value: false},
		{Flag: "--detach", Value: false},
		{Flag: "--force", Value: false},
		{Flag: "--format", Value: false},
		{Flag: "--json", Value: false},
		{Flag: "--output-format", Value: false},
		{Flag: "--print", Value: false},
		{Flag: "--prompt", Value: false},
		{Flag: "--yolo", Value: false},
		{Flag: "-d", Value: false},
		{Flag: "-p", Value: false},
	},
}

// Strategy implements the mock provider strategy matching mock.strategy.ts.
type Strategy struct {
	provider.BaseCLI

	mu           sync.Mutex
	streamCancel func()
	authDelay    time.Duration
	logoutDelay  time.Duration
}

var _ provider.Strategy = (*Strategy)(nil)

// New creates a new MockStrategy instance.
func New(dataDir provider.ConversationDataDirProvider) *Strategy {
	return &Strategy{
		BaseCLI:     provider.NewBaseCLI("MockStrategy", false, dataDir),
		authDelay:   defaultMockAuthDelay,
		logoutDelay: defaultMockLogoutDelay,
	}
}

func (s *Strategy) GetWorkingDir() string {
	return ""
}

func (s *Strategy) ExecuteAuth(conn provider.AuthConnection) {
	s.Log.Log("executeAuth: Mocking auth success in 1s")
	delay := s.getAuthDelay()
	time.AfterFunc(delay, func() {
		if conn != nil {
			conn.SendAuthSuccess()
		}
	})
}

func (s *Strategy) SubmitAuthCode(code string) {
	s.Log.Log("submitAuthCode called with code: " + code)
}

func (s *Strategy) CancelAuth() {
	// no-op for mock
}

func (s *Strategy) ClearCredentials() {
	s.Log.Log("clearCredentials: Skipping credential deletion")
}

func (s *Strategy) ExecuteLogout(conn provider.LogoutConnection) {
	s.Log.Log("executeLogout: Mocking logout in 500ms")
	if conn != nil {
		conn.SendLogoutOutput("Logging out (mock)...\n")
	}
	delay := s.getLogoutDelay()
	time.AfterFunc(delay, func() {
		if conn != nil {
			conn.SendLogoutSuccess()
		}
	})
}

func (s *Strategy) CheckAuthStatus(_ context.Context) (bool, error) {
	s.Log.Log("checkAuthStatus: Returning true")
	return true, nil
}

func (s *Strategy) ListModels(_ context.Context) ([]string, error) {
	return []string{"mock-model-a", "mock-model-b", "mock-model-c"}, nil
}

func (s *Strategy) InterruptAgent() {
	s.MarkStreamInterrupted()
	s.mu.Lock()
	cancel := s.streamCancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// SupportsSteer reports false to match MockStrategy omitting steerAgent in TypeScript.
func (s *Strategy) SupportsSteer() bool {
	return false
}

// SteerAgent does not interrupt MockStrategy streams.
func (s *Strategy) SteerAgent(_ context.Context, _ string, _ bool, _ bool) (provider.SteerResult, error) {
	return provider.SteerQueued, nil
}

func (s *Strategy) SessionReady() bool {
	return true
}

func (s *Strategy) ForkSession(_ context.Context, _ string) (string, error) {
	return uuid.NewString(), nil
}

func (s *Strategy) AdoptSession(_ string) error {
	// Mock turns have no provider state.
	return nil
}

func (s *Strategy) ClearSession() error {
	// Mock turns have no provider state.
	return nil
}

func (s *Strategy) CompactSession(_ context.Context, _ string) error {
	// Mock turns have no context window.
	return nil
}

func (s *Strategy) ExecutePromptStreaming(
	ctx context.Context,
	prompt string,
	_ string,
	onChunk func(chunk string),
	callbacks *provider.StreamingCallbacks,
	systemPrompt string,
	_ *provider.RuntimeOptions,
) error {
	if ctx == nil {
		ctx = context.Background()
	}

	if callbacks != nil && callbacks.AskQuestions != nil && strings.HasSuffix(strings.TrimSpace(prompt), "[mock:questions]") {
		qCtx, cancel := context.WithCancel(ctx)
		s.setStreamCancel(cancel)
		defer func() {
			s.clearStreamCancel()
			cancel()
		}()

		questions := []types.FormQuestion{
			{
				ID:              "database",
				Prompt:          "Choose a database",
				MultiSelect:     false,
				AllowCustomText: true,
				Options: []types.FormOption{
					{Label: "SQLite", Description: "Local"},
					{Label: "PostgreSQL"},
				},
			},
			{
				ID:              "checks",
				Prompt:          "Choose checks",
				MultiSelect:     true,
				AllowCustomText: false,
				Options: []types.FormOption{
					{Label: "Tests"},
					{Label: "Lint"},
				},
			},
		}

		answers, err := callbacks.AskQuestions(qCtx, questions)
		if qCtx.Err() != nil {
			return provider.ErrInterrupted
		}
		if err != nil {
			return err
		}
		if onChunk != nil {
			if answers != nil {
				encoded, mErr := json.Marshal(answers)
				if mErr != nil {
					return mErr
				}
				onChunk(string(encoded))
			} else {
				onChunk("Skipped")
			}
		}
		return nil
	}

	streamCtx, cancel := context.WithCancel(ctx)
	s.setStreamCancel(cancel)
	defer func() {
		s.clearStreamCancel()
		cancel()
	}()

	if callbacks != nil {
		if callbacks.OnReasoningChunk != nil {
			callbacks.OnReasoningChunk("Considering the request...\n")
			callbacks.OnReasoningChunk("Preparing a helpful response.\n")
		}
		if callbacks.OnReasoningEnd != nil {
			callbacks.OnReasoningEnd()
		}
		if callbacks.OnPlan != nil {
			callbacks.OnPlan([]map[string]any{
				{"content": "Prepare example", "status": "in_progress"},
			})
		}
		if callbacks.OnToolProgress != nil {
			callbacks.OnToolProgress(provider.ToolProgressUpdate{
				ID:     "example",
				Name:   "Write",
				Path:   "example-output.ts",
				Status: "running",
			})
		}
		if callbacks.OnTool != nil {
			callbacks.OnTool(provider.ToolEvent{
				Kind:    "file_created",
				Name:    "example-output.ts",
				Path:    "example-output.ts",
				Summary: "Sample file created by mock agent",
			})
		}
	}

	timer := time.NewTimer(s.getAuthDelay())
	defer timer.Stop()

	select {
	case <-streamCtx.Done():
		return provider.ErrInterrupted
	case <-timer.C:
	}

	if callbacks != nil {
		if callbacks.OnToolProgress != nil {
			callbacks.OnToolProgress(provider.ToolProgressUpdate{
				ID:     "example",
				Status: "completed",
			})
		}
		if callbacks.OnPlan != nil {
			callbacks.OnPlan([]map[string]any{
				{"content": "Prepare example", "status": "completed"},
			})
		}
	}

	if onChunk != nil {
		if os.Getenv(mockEchoPromptEnv) == "true" {
			providerArgsRaw, exists := os.LookupEnv("PROVIDER_ARGS")
			if !exists {
				providerArgsRaw = "{}"
			}
			tokens := provider.BuildProviderArgs(mockProviderArgsConfig)
			if tokens == nil {
				tokens = []string{}
			}
			tokensJSON, _ := json.Marshal(tokens)
			onChunk("[MOCKED RESPONSE]\n")
			onChunk("SYSTEM_PROMPT:\n" + systemPrompt + "\n")
			onChunk("PROVIDER_ARGS_JSON:\n" + providerArgsRaw + "\n")
			onChunk("PROVIDER_CLI_TOKENS_JSON:\n" + string(tokensJSON) + "\n")
			onChunk("PROMPT:\n" + prompt)
		} else {
			timestamp := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
			onChunk("[MOCKED RESPONSE] Hello! ")
			onChunk("The current timestamp is " + timestamp)
		}
	}

	return nil
}

func (s *Strategy) setStreamCancel(fn func()) {
	s.mu.Lock()
	s.streamCancel = fn
	s.mu.Unlock()
	if s.WasStreamInterrupted() {
		fn()
	}
}

func (s *Strategy) clearStreamCancel() {
	s.mu.Lock()
	s.streamCancel = nil
	s.mu.Unlock()
}

func (s *Strategy) getAuthDelay() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.authDelay
}

func (s *Strategy) getLogoutDelay() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.logoutDelay
}
