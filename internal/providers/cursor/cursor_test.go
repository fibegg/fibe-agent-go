package cursor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/fibegg/fibe-agent-go/internal/provider"
	"github.com/fibegg/fibe-agent-go/internal/types"
)

type fakeCursorAuthConn struct {
	mu     sync.Mutex
	urls   []string
	doneCh chan string
}

func newFakeCursorAuthConn() *fakeCursorAuthConn {
	return &fakeCursorAuthConn{doneCh: make(chan string, 4)}
}
func (f *fakeCursorAuthConn) SendAuthURLGenerated(u string) {
	f.mu.Lock()
	f.urls = append(f.urls, u)
	f.mu.Unlock()
}
func (f *fakeCursorAuthConn) SendDeviceCode(string)   {}
func (f *fakeCursorAuthConn) SendAuthManualToken()    { f.doneCh <- "manual" }
func (f *fakeCursorAuthConn) SendAuthSuccess()        { f.doneCh <- "success" }
func (f *fakeCursorAuthConn) SendAuthStatus(s string) { f.doneCh <- "status:" + s }
func (f *fakeCursorAuthConn) SendError(m string)      { f.doneCh <- "error:" + m }

type fakeCursorLogoutConn struct {
	doneCh chan string
}

func (f *fakeCursorLogoutConn) SendLogoutOutput(string) {}
func (f *fakeCursorLogoutConn) SendLogoutSuccess()      { f.doneCh <- "success" }
func (f *fakeCursorLogoutConn) SendError(m string)      { f.doneCh <- "error:" + m }

func writeFakeCursor(t *testing.T, binPath string) {
	t.Helper()
	script := `#!/bin/sh
set -eu
if [ "${1:-}" = "status" ]; then
  if [ "${CURSOR_FAKE_AUTH:-}" = "1" ]; then
    echo '{"isAuthenticated":true}'
  else
    echo '{"isAuthenticated":false}'
  fi
  exit 0
fi
if [ "${1:-}" = "models" ]; then
  printf 'Available models\n\nmodel-id - Model Name (default)\nother-model - Other Name\nTip: use --model <id>\n'
  exit 0
fi
if [ "${1:-}" = "login" ]; then
  echo 'https://cursor.com/loginDeepControl?challenge=fixture'
  sleep 0.05
  exit 0
fi
if [ "${1:-}" = "logout" ]; then
  exit 0
fi

if [ -n "${CURSOR_FAKE_ARGS_PATH:-}" ]; then
  printf '%s\n' "$@" > "$CURSOR_FAKE_ARGS_PATH"
fi
if [ -n "${CURSOR_FAKE_ENV_PATH:-}" ]; then
  printf '%s' "${CURSOR_CONFIG_HOME:-}" > "$CURSOR_FAKE_ENV_PATH"
fi

if [ "${CURSOR_FAKE_MODE:-}" = "error" ]; then
  printf '{"type":"system","subtype":"init","session_id":"%s","model":"Composer 2"}\n' "${CURSOR_FAKE_SESSION_ID:-session-error}"
  echo 'fake cursor failed' >&2
  exit 7
fi
if [ "${CURSOR_FAKE_MODE:-}" = "quota" ]; then
  echo '{"type":"result","subtype":"error","error":"HTTP 429 insufficient_quota"}'
  exit 1
fi
if [ "${CURSOR_FAKE_MODE:-}" = "missing-session" ]; then
  printf '{"type":"system","subtype":"init","session_id":"%s","model":"Composer 2"}\n' "${CURSOR_FAKE_SESSION_ID:-stale-session-id}"
  printf 'No conversation found with session ID: %s\n' "${CURSOR_FAKE_SESSION_ID:-stale-session-id}" >&2
  exit 7
fi
if [ "${CURSOR_FAKE_MODE:-}" = "empty" ]; then
  printf '{"type":"system","subtype":"init","session_id":"%s","model":"Composer 2"}\n' "${CURSOR_FAKE_SESSION_ID:-session-empty}"
  exit 0
fi
if [ "${CURSOR_FAKE_MODE:-}" = "hang" ]; then
  echo '{"type":"system","subtype":"init","session_id":"hang-session","model":"Composer 2"}'
  exec sleep 10
fi

if [ "${CURSOR_FAKE_EMIT_SESSION:-}" != "false" ]; then
  printf '{"type":"system","subtype":"init","session_id":"%s","model":"Composer 2"}\n' "${CURSOR_FAKE_SESSION_ID:-session-new}"
fi
if [ "${CURSOR_FAKE_OUTPUT_MODE:-}" = "tool" ]; then
  echo '{"type":"tool_call","subtype":"started","tool_call":{"shellToolCall":{"args":{"command":"pwd"}}}}'
else
  printf '{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"%s"}]}}\n' "${CURSOR_FAKE_MESSAGE:-fake response}"
fi
if [ "${CURSOR_FAKE_MODE:-}" = "missing-result" ]; then
  exit 0
fi
st="success"
if [ "${CURSOR_FAKE_MODE:-}" = "result-error" ]; then
  st="error"
fi
printf '{"type":"result","subtype":"%s","result":"%s","usage":{"inputTokens":1,"outputTokens":2}}\n' "$st" "${CURSOR_FAKE_RESULT:-}"
`
	require.NoError(t, os.WriteFile(binPath, []byte(script), 0o755))
}

func TestHandleCursorExecJSONLine(t *testing.T) {
	// Init + assistant + deduplication + result + usage
	state := &ExecJSONState{}
	var chunks, reasoning, sessionIDs []string
	var startCount, endCount int
	var tools []provider.ToolEvent
	var progress []provider.ToolProgressUpdate
	var plans []any
	var usages []types.TokenUsage
	var provTokens []*types.SessionUsageMetrics

	h := ExecJSONHandlers{
		OnChunk:          func(c string) { chunks = append(chunks, c) },
		OnReasoningStart: func() { startCount++ },
		OnReasoningChunk: func(r string) { reasoning = append(reasoning, r) },
		OnReasoningEnd:   func() { endCount++ },
		OnTool:           func(e provider.ToolEvent) { tools = append(tools, e) },
		OnToolProgress:   func(p provider.ToolProgressUpdate) { progress = append(progress, p) },
		OnPlan:           func(p any) { plans = append(plans, p) },
		OnUsage:          func(u types.TokenUsage) { usages = append(usages, u) },
		OnSessionID:      func(id string) { sessionIDs = append(sessionIDs, id) },
		OnProviderTokens: func(m *types.SessionUsageMetrics) { provTokens = append(provTokens, m) },
	}

	HandleCursorExecJSONLine(`{"type":"system","subtype":"init","model":"Composer 2","session_id":"session-1"}`, state, h)
	require.Equal(t, 1, startCount)
	require.Equal(t, []string{"Model: Composer 2\n"}, reasoning)
	require.Equal(t, []string{"session-1"}, sessionIDs)
	require.False(t, state.HasEmittedOutput)

	// Duplicate non-partial assistant suppressed
	assistLine := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"repeat"}]}}`
	HandleCursorExecJSONLine(assistLine, state, h)
	HandleCursorExecJSONLine(assistLine, state, h)
	require.Equal(t, []string{"repeat"}, chunks)

	// Native todo card + tool progress
	HandleCursorExecJSONLine(`{"type":"tool_call","subtype":"started","tool_call":{"todoWriteToolCall":{"args":{"toolCallId":"native","todos":[{"content":"Review","status":"pending"}]}}}}`, state, h)
	require.Len(t, progress, 1)
	require.Equal(t, "native", progress[0].ID)
	require.Equal(t, "running", progress[0].Status)
	require.Len(t, plans, 1)

	// File tool emits file_created
	HandleCursorExecJSONLine(`{"type":"tool_call","subtype":"started","tool_call":{"writeToolCall":{"args":{"path":"dir/summary.txt"}}}}`, state, h)
	require.Equal(t, "file_created", tools[len(tools)-1].Kind)
	require.Equal(t, "summary.txt", tools[len(tools)-1].Name)

	// Result ends reasoning and forwards usage
	HandleCursorExecJSONLine(`{"type":"result","subtype":"success","result":"done","usage":{"inputTokens":12,"outputTokens":34,"cachedInputTokens":8}}`, state, h)
	require.Equal(t, 1, endCount)
	require.True(t, state.TerminalSuccess)
	require.Equal(t, []types.TokenUsage{{InputTokens: 12, OutputTokens: 34}}, usages)
	require.Len(t, provTokens, 1)
	require.Equal(t, int64(8), provTokens[0].CachedInputTokens)

	// Partial output preserves repeated timestamped deltas and skips model_call_id and trailing non-partial flush
	pState := &ExecJSONState{}
	var pChunks []string
	ph := ExecJSONHandlers{OnChunk: func(c string) { pChunks = append(pChunks, c) }}
	for _, line := range []string{
		`{"type":"assistant","timestamp_ms":1,"message":{"content":[{"type":"text","text":"ha"}]}}`,
		`{"type":"assistant","timestamp_ms":2,"message":{"content":[{"type":"text","text":"ha"}]}}`,
		`{"type":"assistant","timestamp_ms":3,"model_call_id":"call","message":{"content":[{"type":"text","text":"haha"}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"haha"}]}}`,
	} {
		HandleCursorExecJSONLine(line, pState, ph)
	}
	require.Equal(t, []string{"ha", "ha"}, pChunks)

	// Error & non-JSON fallback
	eState := &ExecJSONState{}
	var eChunks []string
	eh := ExecJSONHandlers{OnChunk: func(c string) { eChunks = append(eChunks, c) }}
	HandleCursorExecJSONLine(`{"type":"error","error":"rate limited"}`, eState, eh)
	HandleCursorExecJSONLine("\x1b[31mplain cursor output\x1b[0m", eState, eh)
	require.Equal(t, "rate limited", eState.ErrorResult)
	require.Equal(t, []string{"⚠️ rate limited", "plain cursor output"}, eChunks)
}

func TestCursorStrategyEndToEnd(t *testing.T) {
	testHome := t.TempDir()
	fakeBin := filepath.Join(testHome, "fake-cursor-agent")
	writeFakeCursor(t, fakeBin)

	t.Setenv("SESSION_DIR", testHome)
	t.Setenv("CURSOR_AGENT_BIN", fakeBin)
	t.Setenv("CURSOR_API_KEY", "")
	t.Setenv("CURSOR_AUTH_TOKEN", "")
	t.Setenv("CURSOR_CONFIG_HOME", "")
	t.Setenv("PROVIDER_ARGS", "")

	// 1. OAuth status, models, login, logout
	oauthStrategy := New(false, nil)
	t.Setenv("CURSOR_FAKE_AUTH", "1")
	ok, err := oauthStrategy.CheckAuthStatus(context.Background())
	require.NoError(t, err)
	require.True(t, ok)

	models, err := oauthStrategy.ListModels(context.Background())
	require.NoError(t, err)
	require.Equal(t, []string{"model-id", "other-model"}, models)

	t.Setenv("CURSOR_FAKE_AUTH", "")
	ok, err = oauthStrategy.CheckAuthStatus(context.Background())
	require.NoError(t, err)
	require.False(t, ok)

	// A caller that leaves before the answer gets an error, not "signed out".
	gone, leave := context.WithCancel(context.Background())
	leave()
	_, err = oauthStrategy.CheckAuthStatus(gone)
	require.ErrorIs(t, err, context.Canceled)

	// RefreshProviderUsage unauthenticated -> auth_required
	snap, err := oauthStrategy.RefreshProviderUsage(context.Background(), nil, nil)
	require.NoError(t, err)
	require.Equal(t, "auth_required", snap.Status)

	authConn := newFakeCursorAuthConn()
	oauthStrategy.ExecuteAuth(authConn)
	select {
	case ev := <-authConn.doneCh:
		require.Equal(t, "success", ev)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for cursor login")
	}
	require.Equal(t, []string{"https://cursor.com/loginDeepControl?challenge=fixture"}, authConn.urls)

	// A sign-in that is started again reports its own result, also over the same browser connection.
	againConn := newFakeCursorAuthConn()
	oauthStrategy.ExecuteAuth(againConn)
	oauthStrategy.CancelAuth()
	oauthStrategy.ExecuteAuth(againConn)
	select {
	case ev := <-againConn.doneCh:
		require.Equal(t, "success", ev)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for the second cursor login")
	}

	logoutConn := &fakeCursorLogoutConn{doneCh: make(chan string, 1)}
	oauthStrategy.ExecuteLogout(logoutConn)
	select {
	case ev := <-logoutConn.doneCh:
		require.Equal(t, "success", ev)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for cursor logout")
	}

	// 2. API token submit + checkAuthStatus + refreshProviderUsage
	apiStrategy := New(true, provider.StaticDataDirProvider{DataDir: filepath.Join(testHome, "conv-1")})
	apiConn := newFakeCursorAuthConn()
	apiStrategy.ExecuteAuth(apiConn)
	require.Equal(t, "manual", <-apiConn.doneCh)
	apiStrategy.SubmitAuthCode("cursor-key-123")
	require.Equal(t, "success", <-apiConn.doneCh)
	ok, err = apiStrategy.CheckAuthStatus(context.Background())
	require.NoError(t, err)
	require.True(t, ok)
	snap, err = apiStrategy.RefreshProviderUsage(context.Background(), nil, nil)
	require.NoError(t, err)
	require.Equal(t, "api_key_usage", snap.Kind)
	require.Equal(t, "healthy", snap.Status)

	// 3. BuildExecArgs dash separator
	require.Equal(t, []string{
		"--model", "Auto",
		"--print", "--force", "--output-format", "stream-json", "--stream-partial-output",
		"--", "---\nfrontmatter",
	}, apiStrategy.BuildExecArgs("---\nfrontmatter", "Auto", ""))

	// 4. Two sequential turns save & resume session ID
	argsFile := filepath.Join(testHome, "args.txt")
	t.Setenv("CURSOR_FAKE_ARGS_PATH", argsFile)
	t.Setenv("CURSOR_FAKE_SESSION_ID", "session-first")
	t.Setenv("CURSOR_FAKE_MESSAGE", "first response")
	var chunks []string
	require.NoError(t, apiStrategy.ExecutePromptStreaming(context.Background(), "first turn", "Composer 2", func(c string) { chunks = append(chunks, c) }, nil, "", nil))
	require.Equal(t, []string{"first response"}, chunks)
	require.True(t, apiStrategy.HasNativeSessionSupport())

	t.Setenv("CURSOR_FAKE_SESSION_ID", "session-second")
	t.Setenv("CURSOR_FAKE_MESSAGE", "second response")
	require.NoError(t, apiStrategy.ExecutePromptStreaming(context.Background(), "second turn", "Composer 2", func(c string) { chunks = append(chunks, c) }, nil, "", nil))
	rawArgs, err := os.ReadFile(argsFile)
	require.NoError(t, err)
	require.Contains(t, string(rawArgs), "--resume\nsession-first")
	require.Equal(t, []string{"first response", "second response"}, chunks)

	// 5. Missing session clears marker
	t.Setenv("CURSOR_FAKE_MODE", "missing-session")
	err = apiStrategy.ExecutePromptStreaming(context.Background(), "continue", "", func(string) {}, nil, "", nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "No conversation found")
	require.False(t, apiStrategy.HasNativeSessionSupport())

	// 6. Quota error emits exhausted snapshot
	t.Setenv("CURSOR_FAKE_MODE", "quota")
	var quotaSnaps []types.ProviderUsageSnapshot
	err = apiStrategy.ExecutePromptStreaming(context.Background(), "hi", "", func(string) {}, &provider.StreamingCallbacks{
		OnProviderUsage: func(sn types.ProviderUsageSnapshot) { quotaSnaps = append(quotaSnaps, sn) },
	}, "", nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "insufficient_quota")
	require.Len(t, quotaSnaps, 1)
	require.Equal(t, "exhausted", quotaSnaps[0].Status)
	require.NotNil(t, quotaSnaps[0].QuotaError)
	require.Equal(t, "quota exhausted", *quotaSnaps[0].QuotaError)

	// 7. SteerAgent interrupts running Cursor turn and queues message
	t.Setenv("CURSOR_FAKE_MODE", "hang")
	errCh := make(chan error, 1)
	go func() {
		errCh <- apiStrategy.ExecutePromptStreaming(context.Background(), "long", "", func(string) {}, nil, "", nil)
	}()
	time.Sleep(100 * time.Millisecond)
	stRes, err := apiStrategy.SteerAgent(context.Background(), "redirect now", true, false)
	require.NoError(t, err)
	require.Equal(t, provider.SteerQueued, stRes)
	require.True(t, provider.IsInterrupted(<-errCh))

	// Next turn receives [Operator Interruption]
	t.Setenv("CURSOR_FAKE_MODE", "")
	apiStrategy.ResetStreamInterrupted()
	require.NoError(t, apiStrategy.ExecutePromptStreaming(context.Background(), "next", "", func(string) {}, nil, "", nil))
	rawArgs, err = os.ReadFile(argsFile)
	require.NoError(t, err)
	require.True(t, strings.Contains(string(rawArgs), "[Operator Interruption]\nredirect now\n\nnext"))
}

func TestRestartingLoginRetiresOnlyTheSupersededProcess(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "cursor")
	require.NoError(t, os.WriteFile(bin, []byte("#!/bin/sh\nexec sleep 30\n"), 0700))
	t.Setenv("SESSION_DIR", root)
	t.Setenv("CURSOR_AGENT_BIN", bin)
	t.Setenv("CURSOR_API_KEY", "")
	t.Setenv("CURSOR_AUTH_TOKEN", "")
	t.Setenv("CURSOR_CONFIG_HOME", "")
	s := New(false, nil)
	defer s.CancelAuth()
	start := func() *os.Process {
		s.ExecuteAuth(newFakeCursorAuthConn())
		s.mu.Lock()
		defer s.mu.Unlock()
		require.NotNil(t, s.activeAuthCmd)
		proc := s.activeAuthCmd.Process
		t.Cleanup(func() { _ = proc.Kill() })
		return proc
	}
	first := start()
	next := start()
	require.NotEqual(t, first.Pid, next.Pid)
	require.Eventually(t, func() bool { return first.Signal(syscall.Signal(0)) != nil }, 2*time.Second, 10*time.Millisecond)
	require.NoError(t, next.Signal(syscall.Signal(0)))
	s.CancelAuth()
	require.Eventually(t, func() bool { return next.Signal(syscall.Signal(0)) != nil }, 2*time.Second, 10*time.Millisecond)
}

func TestStopReleasesOutputHeldByCLIChild(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "cursor")
	// The wrapper can exit immediately on a signal while a helper still
	// holds both output pipes. Bound the helper's life even on regression.
	require.NoError(t, os.WriteFile(bin, []byte("#!/bin/sh\nsleep 2 &\nprintf ready > \"$0.ready\"\nwait\n"), 0700))
	t.Setenv("SESSION_DIR", root)
	t.Setenv("CURSOR_AGENT_BIN", bin)
	t.Setenv("CURSOR_API_KEY", "")
	t.Setenv("CURSOR_AUTH_TOKEN", "")
	t.Setenv("CURSOR_CONFIG_HOME", "")
	s := New(false, provider.StaticDataDirProvider{DataDir: root})
	finished := make(chan error, 1)
	go func() {
		finished <- s.ExecutePromptStreaming(context.Background(), "test", "auto", func(string) {}, nil, "", nil)
	}()
	require.Eventually(t, func() bool { _, err := os.Stat(bin + ".ready"); return err == nil }, time.Second, 5*time.Millisecond)
	s.InterruptAgent()
	select {
	case err := <-finished:
		require.ErrorIs(t, err, provider.ErrInterrupted)
	case <-time.After(750 * time.Millisecond):
		<-finished
		t.Fatal("Stop waited on an inherited output pipe")
	}
}
