package mock

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/fibegg/fibe-agent-go/internal/provider"
	"github.com/fibegg/fibe-agent-go/internal/types"
)

type fakeAuthConn struct {
	mu      sync.Mutex
	events  []string
	success chan struct{}
}

func newFakeAuthConn() *fakeAuthConn {
	return &fakeAuthConn{success: make(chan struct{}, 1)}
}

func (f *fakeAuthConn) SendAuthURLGenerated(u string) {
	f.mu.Lock()
	f.events = append(f.events, "url:"+u)
	f.mu.Unlock()
}
func (f *fakeAuthConn) SendDeviceCode(c string) {
	f.mu.Lock()
	f.events = append(f.events, "device:"+c)
	f.mu.Unlock()
}
func (f *fakeAuthConn) SendAuthManualToken() {
	f.mu.Lock()
	f.events = append(f.events, "manual")
	f.mu.Unlock()
}
func (f *fakeAuthConn) SendAuthSuccess() {
	f.mu.Lock()
	f.events = append(f.events, "success")
	f.mu.Unlock()
	select {
	case f.success <- struct{}{}:
	default:
	}
}
func (f *fakeAuthConn) SendAuthStatus(s string) {
	f.mu.Lock()
	f.events = append(f.events, "status:"+s)
	f.mu.Unlock()
}
func (f *fakeAuthConn) SendError(m string) {
	f.mu.Lock()
	f.events = append(f.events, "error:"+m)
	f.mu.Unlock()
}

type fakeLogoutConn struct {
	mu      sync.Mutex
	outputs []string
	done    chan struct{}
}

func newFakeLogoutConn() *fakeLogoutConn {
	return &fakeLogoutConn{done: make(chan struct{}, 1)}
}

func (f *fakeLogoutConn) SendLogoutOutput(t string) {
	f.mu.Lock()
	f.outputs = append(f.outputs, t)
	f.mu.Unlock()
}
func (f *fakeLogoutConn) SendLogoutSuccess() {
	select {
	case f.done <- struct{}{}:
	default:
	}
}
func (f *fakeLogoutConn) SendError(string) {}

func TestMockListModelsAndAuthAndSession(t *testing.T) {
	s := New(nil)
	s.authDelay = 10 * time.Millisecond
	s.logoutDelay = 10 * time.Millisecond

	require.Equal(t, "", s.GetWorkingDir())
	require.True(t, s.SessionReady())
	require.False(t, s.HasNativeSessionSupport())
	require.False(t, s.SupportsStructuredOutput())
	require.False(t, s.SupportsSteer())

	ok, err := s.CheckAuthStatus(context.Background())
	require.NoError(t, err)
	require.True(t, ok)

	models, err := s.ListModels(context.Background())
	require.NoError(t, err)
	require.Equal(t, []string{"mock-model-a", "mock-model-b", "mock-model-c"}, models)

	forkID, err := s.ForkSession(context.Background(), "mock-model-a")
	require.NoError(t, err)
	require.NotEmpty(t, forkID)
	s.AdoptSession(forkID)
	require.NoError(t, s.CompactSession(context.Background(), "mock-model-a"))

	authConn := newFakeAuthConn()
	s.ExecuteAuth(authConn)
	select {
	case <-authConn.success:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for mock auth success")
	}
	s.SubmitAuthCode("code")
	s.CancelAuth()
	s.ClearCredentials()

	logoutConn := newFakeLogoutConn()
	s.ExecuteLogout(logoutConn)
	select {
	case <-logoutConn.done:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for mock logout success")
	}
	require.Equal(t, []string{"Logging out (mock)...\n"}, logoutConn.outputs)
}

func TestMockInterruptAgent(t *testing.T) {
	s := New(nil)
	s.authDelay = 5 * time.Second

	// A stop before the stream starts ends the turn that was already admitted.
	s.InterruptAgent()
	require.True(t, provider.IsInterrupted(s.ExecutePromptStreaming(context.Background(), "prompt", "model", func(string) {}, nil, "", nil)))
	s.ResetStreamInterrupted()

	errCh := make(chan error, 1)
	go func() {
		errCh <- s.ExecutePromptStreaming(context.Background(), "prompt", "model", func(string) {}, nil, "", nil)
	}()

	time.Sleep(25 * time.Millisecond)
	s.InterruptAgent()

	select {
	case err := <-errCh:
		require.True(t, provider.IsInterrupted(err), "expected INTERRUPTED, got %v", err)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for interrupt")
	}
}

func TestMockNormalStreamingEvents(t *testing.T) {
	s := New(nil)
	s.authDelay = 10 * time.Millisecond
	t.Setenv("MOCK_ECHO_PROMPT", "")

	var chunks []string
	var reasoning []string
	reasoningEnded := 0
	var plans []any
	var toolProgress []provider.ToolProgressUpdate
	var tools []provider.ToolEvent

	err := s.ExecutePromptStreaming(
		context.Background(),
		"hello",
		"mock-model-a",
		func(c string) { chunks = append(chunks, c) },
		&provider.StreamingCallbacks{
			OnReasoningChunk: func(r string) { reasoning = append(reasoning, r) },
			OnReasoningEnd:   func() { reasoningEnded++ },
			OnPlan:           func(p any) { plans = append(plans, p) },
			OnToolProgress:   func(u provider.ToolProgressUpdate) { toolProgress = append(toolProgress, u) },
			OnTool:           func(e provider.ToolEvent) { tools = append(tools, e) },
		},
		"",
		nil,
	)
	require.NoError(t, err)
	require.Equal(t, []string{"Considering the request...\n", "Preparing a helpful response.\n"}, reasoning)
	require.Equal(t, 1, reasoningEnded)
	require.Len(t, plans, 2)
	require.Len(t, toolProgress, 2)
	require.Equal(t, "running", toolProgress[0].Status)
	require.Equal(t, "completed", toolProgress[1].Status)
	require.Len(t, tools, 1)
	require.Equal(t, "file_created", tools[0].Kind)
	require.Equal(t, "example-output.ts", tools[0].Path)
	require.True(t, strings.HasPrefix(strings.Join(chunks, ""), "[MOCKED RESPONSE] Hello! The current timestamp is "))
}

func TestMockEchoPromptAndProviderArgs(t *testing.T) {
	s := New(nil)
	s.authDelay = 10 * time.Millisecond

	t.Setenv("MOCK_ECHO_PROMPT", "true")
	t.Setenv("PROVIDER_ARGS", `{"max-tokens":4096,"temperature":0.2,"dry-run":false,"label":"value with spaces","c":"never","p":"blocked prompt","yolo":true,"prompt":"blocked prompt"}`)

	var chunks []string
	err := s.ExecutePromptStreaming(
		context.Background(),
		"user prompt",
		"model",
		func(c string) { chunks = append(chunks, c) },
		nil,
		"system prompt",
		nil,
	)
	require.NoError(t, err)

	output := strings.Join(chunks, "")
	require.Contains(t, output, "SYSTEM_PROMPT:\nsystem prompt")
	require.Contains(t, output, `"max-tokens":4096`)
	require.Contains(t, output, "PROMPT:\nuser prompt")

	marker := "PROVIDER_CLI_TOKENS_JSON:\n"
	idx := strings.Index(output, marker)
	require.GreaterOrEqual(t, idx, 0)
	rest := output[idx+len(marker):]
	tokenLine := strings.SplitN(rest, "\n", 2)[0]
	var tokens []string
	require.NoError(t, json.Unmarshal([]byte(tokenLine), &tokens))
	require.Equal(t, []string{
		"--max-tokens", "4096",
		"--temperature", "0.2",
		"--dry-run", "false",
		"--label", "value with spaces",
		"-c", "never",
	}, tokens)
	require.NotContains(t, tokenLine, "blocked prompt")
}

func TestMockQuestionFormTrigger(t *testing.T) {
	s := New(nil)

	// Answered questions
	var chunks []string
	var asked []types.FormQuestion
	err := s.ExecutePromptStreaming(
		context.Background(),
		"please ask [mock:questions]  ",
		"mock-model-a",
		func(c string) { chunks = append(chunks, c) },
		&provider.StreamingCallbacks{
			AskQuestions: func(_ context.Context, qs []types.FormQuestion) ([][]string, error) {
				asked = qs
				return [][]string{{"SQLite"}, {"Tests", "Lint"}}, nil
			},
		},
		"",
		nil,
	)
	require.NoError(t, err)
	require.Len(t, asked, 2)
	require.Equal(t, "database", asked[0].ID)
	require.Equal(t, "checks", asked[1].ID)
	require.True(t, asked[1].MultiSelect)
	require.False(t, asked[1].AllowCustomText)
	require.Equal(t, `[["SQLite"],["Tests","Lint"]]`, strings.Join(chunks, ""))

	// Skipped (nil answers)
	chunks = nil
	err = s.ExecutePromptStreaming(
		context.Background(),
		"[mock:questions]",
		"mock-model-a",
		func(c string) { chunks = append(chunks, c) },
		&provider.StreamingCallbacks{
			AskQuestions: func(_ context.Context, _ []types.FormQuestion) ([][]string, error) {
				return nil, nil
			},
		},
		"",
		nil,
	)
	require.NoError(t, err)
	require.Equal(t, []string{"Skipped"}, chunks)

	// Interrupted during AskQuestions
	errCh := make(chan error, 1)
	started := make(chan struct{})
	go func() {
		errCh <- s.ExecutePromptStreaming(
			context.Background(),
			"[mock:questions]",
			"mock-model-a",
			func(string) {},
			&provider.StreamingCallbacks{
				AskQuestions: func(ctx context.Context, _ []types.FormQuestion) ([][]string, error) {
					close(started)
					<-ctx.Done()
					return nil, ctx.Err()
				},
			},
			"",
			nil,
		)
	}()
	<-started
	s.InterruptAgent()
	require.True(t, provider.IsInterrupted(<-errCh))
}
