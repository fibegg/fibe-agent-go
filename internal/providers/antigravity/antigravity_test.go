package antigravity

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/fibegg/fibe-agent-go/internal/provider"
	"github.com/fibegg/fibe-agent-go/internal/types"
)

type fakeAgyAuthConn struct {
	mu     sync.Mutex
	events []string
	urlCh  chan string
	doneCh chan string
}

func newFakeAgyAuthConn() *fakeAgyAuthConn {
	return &fakeAgyAuthConn{
		urlCh:  make(chan string, 4),
		doneCh: make(chan string, 4),
	}
}

func (f *fakeAgyAuthConn) record(s string) {
	f.mu.Lock()
	f.events = append(f.events, s)
	f.mu.Unlock()
}
func (f *fakeAgyAuthConn) SendAuthURLGenerated(u string) {
	f.record("url:" + u)
	select {
	case f.urlCh <- u:
	default:
	}
}
func (f *fakeAgyAuthConn) SendDeviceCode(string) {}
func (f *fakeAgyAuthConn) SendAuthManualToken()  { f.record("manual"); f.doneCh <- "manual" }
func (f *fakeAgyAuthConn) SendAuthSuccess()      { f.record("success"); f.doneCh <- "success" }
func (f *fakeAgyAuthConn) SendAuthStatus(s string) {
	f.record("status:" + s)
	f.doneCh <- "status:" + s
}
func (f *fakeAgyAuthConn) SendError(m string) { f.record("error:" + m) }

func writeFakeAgy(t *testing.T, binPath string) {
	t.Helper()
	script := `#!/bin/sh
set -eu
if [ -n "${AGY_ARGS_PATH:-}" ]; then
  printf '%s\n' "$@" > "$AGY_ARGS_PATH"
fi

if [ "${1:-}" = "models" ]; then
  printf 'gemini-3.8-flash-high  Gemini Flash\nclaude-sonnet-4-6 Claude Sonnet\ngemini-3.8-flash-high duplicate\nMODEL header\n'
  exit 0
fi

if [ "${1:-}" = "usage" ]; then
  if [ -n "${AGY_USAGE_CALLS:-}" ]; then
    printf '%s\n%s\n' "$*" "$HOME" > "$AGY_USAGE_CALLS"
  fi
  printf '{"tier":"Google AI Pro","buckets":[{"window_minutes":300,"remainingFraction":0.12,"resetsAt":2000000000},{"window_id":"seven_day","usedPercent":25},{"remainingFraction":"invalid"}]}\n'
  exit 0
fi

if [ "${AGY_AUTH:-}" = "1" ]; then
  if [ ! -t 0 ]; then
    exit 9
  fi
  printf 'Visit https://accounts.google.com/o/oauth2/auth?test=1\n'
  IFS= read -r code
  printf 'authenticated\n'
  exit 0
fi

if [ -n "${GEMINI_API_KEY:-}" ] && [ -n "${AGY_KEY_FILE:-}" ]; then
  printf 'present' > "$AGY_KEY_FILE"
fi

if [ -n "${AGY_EVENTS_FILE:-}" ]; then
  cat "$AGY_EVENTS_FILE"
fi
if [ -n "${AGY_STDERR:-}" ]; then
  printf '%s\n' "$AGY_STDERR" >&2
fi
exit "${AGY_EXIT:-0}"
`
	require.NoError(t, os.WriteFile(binPath, []byte(script), 0o755))
}

func TestBuildAntigravityArgs(t *testing.T) {
	t.Setenv("PROVIDER_ARGS", `{"model":"bad","effort":"ultra","conversation":"bad","output-format":"text","input-format":"stream-json","print-timeout":"1s"}`)
	args := BuildAntigravityArgs("-dash", "session-123", "gemini-3.8-flash-high", "max")

	idxOf := func(flag string) int {
		for i, a := range args {
			if a == flag {
				return i
			}
		}
		return -1
	}
	require.Equal(t, "stream-json", args[idxOf("--output-format")+1])
	require.Equal(t, -1, idxOf("--input-format"))
	require.Equal(t, "gemini-3.8-flash-high", args[idxOf("--model")+1])
	require.Equal(t, "high", args[idxOf("--effort")+1])
	require.Equal(t, "session-123", args[idxOf("--conversation")+1])
	require.Contains(t, args, "--prompt=-dash")
	require.Contains(t, args, "--dangerously-skip-permissions")
	require.Contains(t, args, "--sandbox")

	t.Setenv("PROVIDER_ARGS", "")
	require.NotContains(t, BuildAntigravityArgs("hello", "", "", "auto"), "--effort")

	// Keeps PROVIDER_ARGS model/effort when turn has no override
	t.Setenv("PROVIDER_ARGS", `{"model":"configured-model","effort":"medium"}`)
	args = BuildAntigravityArgs("hello", "", "", "")
	require.Contains(t, args, "--model")
	require.Contains(t, args, "configured-model")
	require.Contains(t, args, "--effort")
	require.Contains(t, args, "medium")
	require.Equal(t, args, BuildAntigravityArgs("hello", "", "", "auto"))
}

func TestAntigravityStreamingSessionsErrorsAndModels(t *testing.T) {
	home := t.TempDir()
	bin := filepath.Join(home, "agy")
	writeFakeAgy(t, bin)

	t.Setenv("ANTIGRAVITY_BIN", bin)
	t.Setenv("SESSION_DIR", filepath.Join(home, ".gemini"))
	t.Setenv("ANTIGRAVITY_HOME", "")
	t.Setenv("PROVIDER_ARGS", "")
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	t.Setenv("GOOGLE_GENERATIVE_AI_API_KEY", "")

	newAgent := func(api bool, name string) *Strategy {
		return New(api, provider.StaticDataDirProvider{
			DataDir:        filepath.Join(home, name),
			DefaultDataDir: filepath.Join(home, "shared"),
			ConversationID: name,
		})
	}

	// ListModels
	models, err := newAgent(false, "c1").ListModels(context.Background())
	require.NoError(t, err)
	require.Equal(t, []string{"gemini-3.8-flash-high", "claude-sonnet-4-6"}, models)

	// Streaming deltas, tool events, usage, session marker, no duplicate terminal response
	evFile := filepath.Join(home, "events.jsonl")
	t.Setenv("AGY_EVENTS_FILE", evFile)
	require.NoError(t, os.WriteFile(evFile, []byte(strings.Join([]string{
		`{"event":"init","conversation_id":"session-new","init":{}}`,
		`{"event":"step_update","step_update":{"step_index":3,"state":"ACTIVE","step_type":"agent_response","text_delta":"hel"}}`,
		`{"event":"step_update","step_update":{"step_index":3,"state":"DONE","step_type":"agent_response","text_delta":"lo"}}`,
		`{"event":"step_update","step_update":{"step_index":4,"state":"DONE","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"echo hello"},"output":"hello"}}}`,
		`{"event":"result","result":{"status":"SUCCESS","response":"hello","conversation_id":"session-new","usage":{"input_tokens":30,"output_tokens":4}}}`,
	}, "\n")+"\n"), 0o600))

	var chunks []string
	var tools []provider.ToolEvent
	var progress []provider.ToolProgressUpdate
	var usages []types.TokenUsage
	var snapshots []types.ProviderUsageSnapshot

	agent1 := newAgent(false, "conversation-1")
	err = agent1.ExecutePromptStreaming(
		context.Background(),
		"hello",
		"gemini-3.8-flash-high",
		func(c string) { chunks = append(chunks, c) },
		&provider.StreamingCallbacks{
			OnTool:          func(e provider.ToolEvent) { tools = append(tools, e) },
			OnToolProgress:  func(p provider.ToolProgressUpdate) { progress = append(progress, p) },
			OnUsage:         func(u types.TokenUsage) { usages = append(usages, u) },
			OnProviderUsage: func(sn types.ProviderUsageSnapshot) { snapshots = append(snapshots, sn) },
		},
		"",
		&provider.RuntimeOptions{Effort: "low"},
	)
	require.NoError(t, err)
	require.Equal(t, []string{"hel", "lo"}, chunks)
	require.Len(t, tools, 1)
	require.Equal(t, "echo hello", tools[0].Command)
	require.Len(t, progress, 1)
	require.Equal(t, "antigravity-4", progress[0].ID)
	require.Equal(t, []types.TokenUsage{{InputTokens: 30, OutputTokens: 4}}, usages)
	require.Len(t, snapshots, 1)
	require.Equal(t, "status_only", snapshots[0].Kind)
	require.Equal(t, int64(30), snapshots[0].SessionUsage.InputTokens)
	require.True(t, agent1.HasNativeSessionSupport())

	// Steer queues without interrupting and resumes session-new
	argsFile := filepath.Join(home, "args.txt")
	t.Setenv("AGY_ARGS_PATH", argsFile)
	require.NoError(t, os.WriteFile(evFile, []byte(
		`{"event":"result","result":{"status":"SUCCESS","response":"repeat this is new","conversation_id":"session-new"}}`+"\n",
	), 0o600))
	stRes, err := agent1.SteerAgent(context.Background(), "operator update", true, false)
	require.NoError(t, err)
	require.Equal(t, provider.SteerQueued, stRes)
	chunks = nil
	require.NoError(t, agent1.ExecutePromptStreaming(context.Background(), "second", "", func(c string) { chunks = append(chunks, c) }, nil, "", nil))
	require.Equal(t, []string{"repeat this is new"}, chunks)
	rawArgs, err := os.ReadFile(argsFile)
	require.NoError(t, err)
	require.Contains(t, string(rawArgs), "--conversation\nsession-new")
	require.Contains(t, string(rawArgs), "operator update")

	// Missing conversation clears session marker
	require.NoError(t, os.WriteFile(evFile, []byte(
		`{"event":"result","result":{"status":"ERROR","error":"conversation session-new not found"}}`+"\n",
	), 0o600))
	err = agent1.ExecutePromptStreaming(context.Background(), "continue", "", func(string) {}, nil, "", nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "conversation was not found")
	require.False(t, agent1.HasNativeSessionSupport())

	// Malformed JSON rejected even when followed by SUCCESS
	require.NoError(t, os.WriteFile(evFile, []byte(
		"not-json\n"+`{"event":"result","result":{"status":"SUCCESS","response":"ok"}}`+"\n",
	), 0o600))
	err = agent1.ExecutePromptStreaming(context.Background(), "hi", "", func(string) {}, nil, "", nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "did not complete")

	// Empty success response rejected
	require.NoError(t, os.WriteFile(evFile, []byte(
		`{"event":"result","result":{"status":"SUCCESS","response":""}}`+"\n",
	), 0o600))
	err = agent1.ExecutePromptStreaming(context.Background(), "hi", "", func(string) {}, nil, "", nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "without a response")

	// Error text logged during an answered turn does not fail it or sign out.
	require.NoError(t, os.WriteFile(evFile, []byte(
		`{"event":"result","result":{"status":"SUCCESS","response":"fixed the 401"}}`+"\n",
	), 0o600))
	t.Setenv("AGY_STDERR", "test output: 401 Unauthorized, not authenticated; conversation abc not found")
	require.NoError(t, agent1.ExecutePromptStreaming(context.Background(), "hi", "", func(string) {}, nil, "", nil))
}

func TestAntigravityPTYOAuthAndAPIKeyAuth(t *testing.T) {
	home := t.TempDir()
	bin := filepath.Join(home, "agy")
	writeFakeAgy(t, bin)

	t.Setenv("ANTIGRAVITY_BIN", bin)
	t.Setenv("SESSION_DIR", filepath.Join(home, ".gemini"))
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	t.Setenv("GOOGLE_GENERATIVE_AI_API_KEY", "")

	// 1. API key mode preserves settings.json and passes key
	dataDir := filepath.Join(home, ".gemini", "antigravity-cli")
	require.NoError(t, os.MkdirAll(dataDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, "settings.json"), []byte(`{"permissions":{"allow":["git"]}}`), 0o600))

	apiAgent := New(true, provider.StaticDataDirProvider{DataDir: filepath.Join(home, "c1"), ConversationID: "c1"})
	conn := newFakeAgyAuthConn()
	apiAgent.ExecuteAuth(conn)
	require.Equal(t, "manual", <-conn.doneCh)

	apiAgent.SubmitAuthCode("test-key")
	require.Equal(t, "success", <-conn.doneCh)

	var settings map[string]any
	rawSettings, err := os.ReadFile(filepath.Join(dataDir, "settings.json"))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(rawSettings, &settings))
	require.Equal(t, "gemini", settings["modelProvider"])
	require.NotNil(t, settings["permissions"])

	ok, err := apiAgent.CheckAuthStatus(context.Background())
	require.NoError(t, err)
	require.True(t, ok)

	keyFile := filepath.Join(home, "key.txt")
	evFile := filepath.Join(home, "ev.jsonl")
	require.NoError(t, os.WriteFile(evFile, []byte(`{"event":"result","result":{"status":"SUCCESS","response":"ok"}}`+"\n"), 0o600))
	t.Setenv("AGY_KEY_FILE", keyFile)
	t.Setenv("AGY_EVENTS_FILE", evFile)
	require.NoError(t, apiAgent.ExecutePromptStreaming(context.Background(), "hi", "", func(string) {}, nil, "", nil))
	rawKey, err := os.ReadFile(keyFile)
	require.NoError(t, err)
	require.Equal(t, "present", string(rawKey))

	apiAgent.ClearCredentials()
	ok, err = apiAgent.CheckAuthStatus(context.Background())
	require.NoError(t, err)
	require.False(t, ok)

	// 2. Real PTY OAuth flow + cancellation
	t.Setenv("AGY_AUTH", "1")
	oauthAgent := New(false, provider.StaticDataDirProvider{DataDir: filepath.Join(home, "c2"), ConversationID: "c2"})
	ptyConn := newFakeAgyAuthConn()
	oauthAgent.ExecuteAuth(ptyConn)

	select {
	case u := <-ptyConn.urlCh:
		require.Equal(t, "https://accounts.google.com/o/oauth2/auth?test=1", u)
		oauthAgent.SubmitAuthCode("test-code")
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for PTY OAuth URL")
	}

	select {
	case ev := <-ptyConn.doneCh:
		require.Equal(t, "success", ev)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for PTY OAuth success")
	}

	// Cancel during PTY OAuth must not report success
	cancelConn := newFakeAgyAuthConn()
	oauthAgent.ExecuteAuth(cancelConn)
	select {
	case <-cancelConn.urlCh:
		oauthAgent.mu.Lock()
		master := oauthAgent.authPTY
		oauthAgent.mu.Unlock()
		require.NotNil(t, master)
		oauthAgent.CancelAuth()
		_, statErr := master.Stat()
		require.ErrorIs(t, statErr, os.ErrClosed)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for second PTY OAuth URL")
	}
	select {
	case ev := <-cancelConn.doneCh:
		t.Fatalf("expected no auth completion after CancelAuth, got %s", ev)
	case <-time.After(150 * time.Millisecond):
	}

	// 3. Keyring state check
	keyringDir := filepath.Join(home, ".gemini", ".local", "share", "keyrings")
	require.NoError(t, os.MkdirAll(keyringDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(keyringDir, "login.keyring"), []byte{0, 1, 2}, 0o600))
	ok, err = oauthAgent.CheckAuthStatus(context.Background())
	require.NoError(t, err)
	require.True(t, ok)
}

func TestAntigravityRefreshProviderUsage(t *testing.T) {
	home := t.TempDir()
	bin := filepath.Join(home, "agy")
	writeFakeAgy(t, bin)
	callsFile := filepath.Join(home, "usage-calls.txt")

	t.Setenv("ANTIGRAVITY_BIN", bin)
	t.Setenv("SESSION_DIR", filepath.Join(home, ".gemini"))
	t.Setenv("AGY_USAGE_CALLS", callsFile)
	t.Setenv("GEMINI_API_KEY", "")

	s := New(false, nil)
	snap, err := s.RefreshProviderUsage(context.Background(), nil, nil)
	require.NoError(t, err)
	require.NotNil(t, snap.PlanLabel)
	require.Equal(t, "Google AI Pro", *snap.PlanLabel)
	require.Equal(t, "subscription", snap.Kind)
	require.Len(t, snap.Windows, 2)
	require.Equal(t, "five_hour", snap.Windows[0].ID)
	require.Equal(t, 88.0, snap.Windows[0].UsedPercent)
	require.Equal(t, "seven_day", snap.Windows[1].ID)
	require.Equal(t, 25.0, snap.Windows[1].UsedPercent)

	rawCalls, err := os.ReadFile(callsFile)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(rawCalls)), "\n")
	require.Equal(t, "usage --json", lines[0])
	require.NotEqual(t, os.Getenv("HOME"), lines[1])

	// Missing binary degrades safely
	t.Setenv("ANTIGRAVITY_BIN", filepath.Join(home, "missing-agy"))
	snap, err = s.RefreshProviderUsage(context.Background(), nil, nil)
	require.NoError(t, err)
	require.Equal(t, "status_only", snap.Kind)
	require.Empty(t, snap.Windows)

	// Malformed buckets ignored
	bad := GoogleQuotaUsage(map[string]any{
		"buckets": []any{
			map[string]any{"limit": 0, "remainingAmount": 0},
			map[string]any{"usedPercent": 101, "windowMinutes": 0},
		},
	}, "antigravity")
	require.Equal(t, "status_only", bad.Kind)
	require.Empty(t, bad.Windows)
}
