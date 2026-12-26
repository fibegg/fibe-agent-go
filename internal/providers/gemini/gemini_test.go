package gemini

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/fibegg/fibe-agent-go/internal/provider"
	"github.com/fibegg/fibe-agent-go/internal/types"
)

type fakeGeminiAuthConn struct {
	mu     sync.Mutex
	events []string
	doneCh chan string
	urlCh  chan string
}

func newFakeGeminiAuthConn() *fakeGeminiAuthConn {
	return &fakeGeminiAuthConn{
		doneCh: make(chan string, 4),
		urlCh:  make(chan string, 4),
	}
}

func (f *fakeGeminiAuthConn) record(ev string) {
	f.mu.Lock()
	f.events = append(f.events, ev)
	f.mu.Unlock()
}
func (f *fakeGeminiAuthConn) SendAuthURLGenerated(u string) {
	f.record("url:" + u)
	select {
	case f.urlCh <- u:
	default:
	}
}
func (f *fakeGeminiAuthConn) SendDeviceCode(c string) { f.record("device:" + c) }
func (f *fakeGeminiAuthConn) SendAuthManualToken()    { f.record("manual"); f.doneCh <- "manual" }
func (f *fakeGeminiAuthConn) SendAuthSuccess()        { f.record("success"); f.doneCh <- "success" }
func (f *fakeGeminiAuthConn) SendAuthStatus(s string) {
	f.record("status:" + s)
	f.doneCh <- "status:" + s
}
func (f *fakeGeminiAuthConn) SendError(m string) { f.record("error:" + m) }

type fakeGeminiLogoutConn struct {
	success bool
}

func (f *fakeGeminiLogoutConn) SendLogoutOutput(string) {}
func (f *fakeGeminiLogoutConn) SendLogoutSuccess()      { f.success = true }
func (f *fakeGeminiLogoutConn) SendError(string)        {}

func writeFakeGeminiCLI(t *testing.T, binPath string) {
	t.Helper()
	script := `#!/bin/sh
set -eu
if [ -n "${GEMINI_FAKE_ARGS_PATH:-}" ]; then
  printf '%s\n' "$@" > "$GEMINI_FAKE_ARGS_PATH"
fi
if [ -n "${GEMINI_FAKE_ENV_PATH:-}" ]; then
  printf 'GEMINI_CLI_HOME=%s\nGEMINI_CLI_TRUST_WORKSPACE=%s\nNO_BROWSER=%s\n' \
    "${GEMINI_CLI_HOME:-}" "${GEMINI_CLI_TRUST_WORKSPACE:-}" "${NO_BROWSER:-}" > "$GEMINI_FAKE_ENV_PATH"
fi

if [ "${GEMINI_FAKE_AUTH:-}" = "oauth" ]; then
  echo "Do you want to continue? [Y/n]"
  read consent
  echo "Please visit the following URL:"
  echo "  https://accounts.google.com/o/oauth2/auth?client_id=test"
  read code
  if [ "$code" = "good-code" ]; then
    echo "Loaded cached credentials"
    exit 42
  fi
  exit 1
fi

if [ "${GEMINI_FAKE_AUTH:-}" = "check-cached" ]; then
  echo "Loaded cached credentials"
  exit 42
fi

if [ "${GEMINI_FAKE_AUTH:-}" = "check-unauth" ]; then
  echo "Waiting for authentication"
  echo "https://accounts.google.com/o/oauth2/auth?client_id=test"
  exec sleep 10
fi

if [ "${GEMINI_FAKE_MODE:-}" = "missing-session" ]; then
  echo "No conversation found with session ID: stale-gemini-session" >&2
  exit 1
fi
if [ "${GEMINI_FAKE_MODE:-}" = "empty" ]; then
  exit 0
fi
if [ "${GEMINI_FAKE_MODE:-}" = "quota" ]; then
  echo "RESOURCE_EXHAUSTED: exceeded your current quota" >&2
  exit 1
fi
if [ "${GEMINI_FAKE_MODE:-}" = "model-not-found" ]; then
  echo "ModelNotFoundError: requested entity was not found" >&2
  exit 1
fi
if [ "${GEMINI_FAKE_MODE:-}" = "quoted-auth-url" ]; then
  echo '{"type":"message","role":"assistant","content":"Open https://accounts.google.com/o/oauth2/v2/auth?x=quoted"}'
  echo '{"type":"result","status":"success"}'
  exit 0
fi
if [ "${GEMINI_FAKE_MODE:-}" = "auth-url" ]; then
  echo "Please visit https://accounts.google.com/o/oauth2/v2/auth?x=1" >&2
  exec sleep 5
fi
if [ "${GEMINI_FAKE_MODE:-}" = "hang" ]; then
  echo '{"type":"init","session_id":"hang-sid","model":"pro"}'
  exec sleep 10
fi

# Extract session id and prompt
sid="${GEMINI_FAKE_SESSION_ID:-11111111-2222-4333-8444-555555555555}"
prev=""
prompt=""
for a in "$@"; do
  if [ "$prev" = "--resume" ] && [ "$a" != "latest" ]; then
    sid="$a"
  fi
  case "$a" in
    -p=*) prompt="${a#-p=}" ;;
  esac
  prev="$a"
done

cfgdir="${SESSION_DIR:-}"
if [ -z "$cfgdir" ]; then
  if [ -n "${GEMINI_CLI_HOME:-}" ]; then
    cfgdir="${GEMINI_CLI_HOME}/.gemini"
  else
    cfgdir="${HOME}/.gemini"
  fi
fi

if [ "${GEMINI_FAKE_SKIP_SESSION_WRITE:-}" != "1" ]; then
  projdir="${cfgdir}/tmp/gemini-workspace"
  chatsdir="${projdir}/chats"
  mkdir -p "$chatsdir"
  pwd > "${projdir}/.project_root"
  msg="${GEMINI_FAKE_MESSAGE:-fake response}"
  if [ "${GEMINI_FAKE_SESSION_FORMAT:-}" = "jsonl" ]; then
    {
      printf '{"sessionId":"%s","lastUpdated":"2030-05-04T08:00:00.000Z"}\n' "$sid"
      if [ -n "${GEMINI_FAKE_OLD_PROMPT:-}" ]; then
        printf '{"type":"user","content":[{"text":"%s"}]}\n' "$GEMINI_FAKE_OLD_PROMPT"
        printf '{"type":"gemini","content":"%s"}\n' "${GEMINI_FAKE_OLD_MESSAGE:-old response}"
      fi
      printf '{"type":"user","content":[{"text":"%s"}]}\n' "$prompt"
      printf '{"type":"gemini","content":"%s"}\n' "$msg"
    } > "${chatsdir}/session-2030-05-04.jsonl"
  else
    printf '{"sessionId":"%s","lastUpdated":"2030-05-04T08:00:00.000Z","messages":[{"type":"user","content":"%s"},{"type":"gemini","content":"%s"}]}\n' \
      "$sid" "$prompt" "$msg" > "${chatsdir}/session-2030-05-04.json"
  fi
fi

if [ -n "${GEMINI_FAKE_STDERR:-}" ]; then
  printf '%s\n' "$GEMINI_FAKE_STDERR" >&2
fi

printf '{"type":"init","session_id":"%s","model":"pro"}\n' "$sid"
if [ "${GEMINI_FAKE_STDOUT_EMPTY:-}" != "1" ]; then
  printf '{"type":"message","role":"assistant","content":"%s","delta":true}\n' "${GEMINI_FAKE_MESSAGE:-fake response}"
fi
if [ "${GEMINI_FAKE_MODE:-}" = "tool-events" ]; then
  echo '{"type":"tool_use","tool_id":"tool-1","tool_name":"run_shell_command","parameters":{"command":"pwd"}}'
  echo '{"type":"tool_result","tool_id":"tool-1","status":"success","output":"/workspace"}'
  echo '{"type":"tool_use","tool_id":"tool-2","tool_name":"write_todos","parameters":{"todos":[{"content":"step 1","status":"in_progress"}]}}'
fi
if [ "${GEMINI_FAKE_MODE:-}" != "missing-result" ]; then
  st="success"
  if [ "${GEMINI_FAKE_MODE:-}" = "result-error" ]; then
    st="error"
  fi
  printf '{"type":"result","status":"%s","stats":{"input_tokens":20,"output_tokens":4,"cached":3}}\n' "$st"
fi
`
	require.NoError(t, os.WriteFile(binPath, []byte(script), 0o755))
}

func TestBuildGeminiArgsAndParseStreamLine(t *testing.T) {
	t.Setenv("PROVIDER_ARGS", "")
	require.Equal(t, []string{
		"-m", "gemini-2.5-pro",
		"-p=hello world",
		"--output-format", "stream-json",
		"--yolo",
	}, BuildGeminiArgs("hello world", "gemini-2.5-pro", ""))

	dashPrompt := "- bullet from system prompt\n[SYSCHECK]"
	args := BuildGeminiArgs(dashPrompt, "gemini-2.5-pro", "sid-1")
	require.Contains(t, args, "--resume")
	require.Contains(t, args, "sid-1")
	require.Contains(t, args, "-p="+dashPrompt)
	require.NotContains(t, args, "-p")

	require.Equal(t, []string{"-p=hi", "--output-format", "stream-json", "--yolo"}, BuildGeminiArgs("hi", "", ""))
	require.Equal(t, []string{"-p=hi", "--output-format", "stream-json", "--yolo"}, BuildGeminiArgs("hi", "undefined", ""))

	c, ok := ParseGeminiStreamJSONLine(`{"type":"message","role":"assistant","content":"Hello!","delta":true}`)
	require.True(t, ok)
	require.Equal(t, "Hello!", c)

	c, ok = ParseGeminiStreamJSONLine(`{"type":"message","role":"assistant","content":""}`)
	require.True(t, ok)
	require.Equal(t, "", c)

	_, ok = ParseGeminiStreamJSONLine(`{"type":"message","role":"user","content":"hi"}`)
	require.False(t, ok)
	_, ok = ParseGeminiStreamJSONLine(`{"type":"message","role":"assistant","content":42}`)
	require.False(t, ok)
	_, ok = ParseGeminiStreamJSONLine("Warning: plain text")
	require.False(t, ok)
	_, ok = ParseGeminiStreamJSONLine("   ")
	require.False(t, ok)
}

func TestGeminiAPITokenAuthAndSettings(t *testing.T) {
	authDir := t.TempDir()
	t.Setenv("SESSION_DIR", authDir)
	t.Setenv("GEMINI_API_KEY", "")

	s := New(true, nil)
	ok, err := s.CheckAuthStatus(context.Background())
	require.NoError(t, err)
	require.False(t, ok)

	conn := newFakeGeminiAuthConn()
	s.ExecuteAuth(conn)
	require.Equal(t, "manual", <-conn.doneCh)

	s.SubmitAuthCode("")
	require.Equal(t, "status:unauthenticated", <-conn.doneCh)

	s.SubmitAuthCode("fixture-key")
	require.Equal(t, "success", <-conn.doneCh)

	// Persists across new Strategy instance
	s2 := New(true, nil)
	ok, err = s2.CheckAuthStatus(context.Background())
	require.NoError(t, err)
	require.True(t, ok)

	// Logout clears credentials
	lConn := &fakeGeminiLogoutConn{}
	s2.ExecuteLogout(lConn)
	require.True(t, lConn.success)
	ok, err = New(true, nil).CheckAuthStatus(context.Background())
	require.NoError(t, err)
	require.False(t, ok)

	models, err := s2.ListModels(context.Background())
	require.NoError(t, err)
	require.Equal(t, []string{"pro", "flash", "flash-lite"}, models)
	require.Equal(t, []string{"-m", "gemini-2.5-pro"}, s2.GetModelArgs("gemini-2.5-pro"))
	require.Empty(t, s2.GetModelArgs("undefined"))
}

func TestGeminiOAuthFlowAndCheckAuth(t *testing.T) {
	tmp := t.TempDir()
	binDir := filepath.Join(tmp, "bin")
	require.NoError(t, os.MkdirAll(binDir, 0o755))
	writeFakeGeminiCLI(t, filepath.Join(binDir, "gemini"))

	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("SESSION_DIR", filepath.Join(tmp, ".gemini"))
	t.Setenv("GEMINI_API_KEY", "")

	t.Setenv("GEMINI_FAKE_AUTH", "oauth")
	s := New(false, nil)
	conn := newFakeGeminiAuthConn()
	s.ExecuteAuth(conn)

	select {
	case u := <-conn.urlCh:
		require.Equal(t, "https://accounts.google.com/o/oauth2/auth?client_id=test", u)
		s.SubmitAuthCode("good-code")
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for OAuth URL")
	}

	select {
	case ev := <-conn.doneCh:
		require.Equal(t, "success", ev)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for OAuth completion")
	}

	t.Setenv("GEMINI_FAKE_AUTH", "check-cached")
	ok, err := s.CheckAuthStatus(context.Background())
	require.NoError(t, err)
	require.True(t, ok)

	// A caller that leaves before the answer gets an error, not "signed out".
	gone, leave := context.WithCancel(context.Background())
	leave()
	_, err = s.CheckAuthStatus(gone)
	require.ErrorIs(t, err, context.Canceled)

	t.Setenv("GEMINI_FAKE_AUTH", "check-unauth")
	ok, err = s.CheckAuthStatus(context.Background())
	require.NoError(t, err)
	require.False(t, ok)
}

func TestGeminiStreamingSessionsToolsAndRecovery(t *testing.T) {
	tmp := t.TempDir()
	binDir := filepath.Join(tmp, "bin")
	require.NoError(t, os.MkdirAll(binDir, 0o755))
	writeFakeGeminiCLI(t, filepath.Join(binDir, "gemini"))

	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GEMINI_API_KEY", "test-key")
	t.Setenv("GEMINI_CLI_HOME", filepath.Join(tmp, "gemini-home"))
	t.Setenv("SESSION_DIR", "")
	t.Setenv("PROVIDER_ARGS", "")

	// 1. Tool events + usage + provider usage
	t.Setenv("GEMINI_FAKE_MODE", "tool-events")
	var tools []provider.ToolEvent
	var usages []types.TokenUsage
	var snapshots []types.ProviderUsageSnapshot
	var plans []any

	defaultDir := filepath.Join(tmp, "agent-data")
	convDir := filepath.Join(defaultDir, "conversations", "chat-a")
	s := New(true, provider.StaticDataDirProvider{
		DataDir:        convDir,
		DefaultDataDir: defaultDir,
		ConversationID: "chat-a",
	})
	t.Setenv("GEMINI_FAKE_SESSION_ID", "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
	err := s.ExecutePromptStreaming(context.Background(), "hello", "pro", func(string) {}, &provider.StreamingCallbacks{
		OnTool:          func(e provider.ToolEvent) { tools = append(tools, e) },
		OnUsage:         func(u types.TokenUsage) { usages = append(usages, u) },
		OnProviderUsage: func(sn types.ProviderUsageSnapshot) { snapshots = append(snapshots, sn) },
		OnPlan:          func(p any) { plans = append(plans, p) },
	}, "", nil)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(defaultDir, "gemini_workspace"), s.GetWorkingDir())
	require.Len(t, tools, 2)
	require.Equal(t, "run_shell_command", tools[0].Name)
	require.Equal(t, "pwd", tools[0].Command)
	require.Len(t, plans, 1)
	require.Equal(t, []types.TokenUsage{{InputTokens: 20, OutputTokens: 4}}, usages)
	require.Len(t, snapshots, 1)
	require.Equal(t, "api_key_usage", snapshots[0].Kind)
	require.NotNil(t, snapshots[0].SessionUsage)
	require.Equal(t, int64(3), snapshots[0].SessionUsage.CachedInputTokens)
	require.True(t, s.HasNativeSessionSupport())

	// Second turn resumes saved UUID and includes steered message without interrupting
	argsFile := filepath.Join(tmp, "args.txt")
	t.Setenv("GEMINI_FAKE_ARGS_PATH", argsFile)
	t.Setenv("GEMINI_FAKE_MODE", "")
	res, err := s.SteerAgent(context.Background(), "operator note", true, false)
	require.NoError(t, err)
	require.Equal(t, provider.SteerQueued, res)
	require.NoError(t, s.ExecutePromptStreaming(context.Background(), "continue", "pro", func(string) {}, nil, "", nil))
	rawArgs, err := os.ReadFile(argsFile)
	require.NoError(t, err)
	require.Contains(t, string(rawArgs), "--resume\naaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
	require.Contains(t, string(rawArgs), "-p=[Operator Interruption]\noperator note\n\ncontinue")

	// 2. Missing session clears stored marker
	t.Setenv("GEMINI_FAKE_MODE", "missing-session")
	err = s.ExecutePromptStreaming(context.Background(), "again", "pro", func(string) {}, nil, "", nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "No conversation found")
	require.False(t, s.HasNativeSessionSupport())

	// 3. JSONL recovery when stdout empty and stderr has transient 403 warning
	t.Setenv("GEMINI_FAKE_MODE", "")
	t.Setenv("GEMINI_FAKE_SESSION_FORMAT", "jsonl")
	t.Setenv("GEMINI_FAKE_STDOUT_EMPTY", "1")
	t.Setenv("GEMINI_FAKE_OLD_PROMPT", "previous turn")
	t.Setenv("GEMINI_FAKE_OLD_MESSAGE", "old recovered")
	t.Setenv("GEMINI_FAKE_MESSAGE", "current recovered response")
	t.Setenv("GEMINI_FAKE_STDERR", "warning: transient status 403")
	var chunks []string
	require.NoError(t, s.ExecutePromptStreaming(context.Background(), "current turn", "flash", func(c string) { chunks = append(chunks, c) }, nil, "", nil))
	require.Equal(t, []string{"current recovered response"}, chunks)

	// Neither another chat with the same prompt nor our own previous answer
	// can supply a response if this invocation did not write its turn.
	t.Setenv("GEMINI_FAKE_SKIP_SESSION_WRITE", "1")
	t.Setenv("GEMINI_FAKE_STDERR", "")
	for _, sid := range []string{
		"aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
		"bbbbbbbb-bbbb-4ccc-8ddd-eeeeeeeeeeee",
	} {
		require.NoError(t, s.ClearSession())
		t.Setenv("GEMINI_FAKE_SESSION_ID", sid)
		chunks = nil
		err = s.ExecutePromptStreaming(context.Background(), "current turn", "flash", func(c string) { chunks = append(chunks, c) }, nil, "", nil)
		require.ErrorContains(t, err, "returned no output")
		require.Empty(t, chunks)
		require.False(t, s.HasNativeSessionSupport())
	}
	t.Setenv("GEMINI_FAKE_SKIP_SESSION_WRITE", "")

	// 4. Quota exhaustion emits exhausted provider usage snapshot
	t.Setenv("GEMINI_FAKE_STDOUT_EMPTY", "")
	t.Setenv("GEMINI_FAKE_STDERR", "")
	t.Setenv("GEMINI_FAKE_MODE", "quota")
	snapshots = nil
	err = s.ExecutePromptStreaming(context.Background(), "hi", "pro", func(string) {}, &provider.StreamingCallbacks{
		OnProviderUsage: func(sn types.ProviderUsageSnapshot) { snapshots = append(snapshots, sn) },
	}, "", nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "Provider quota or rate limit exhausted")
	require.Len(t, snapshots, 1)
	require.Equal(t, "exhausted", snapshots[0].Status)

	// 5. Model not found
	t.Setenv("GEMINI_FAKE_MODE", "model-not-found")
	err = s.ExecutePromptStreaming(context.Background(), "hi", "bad-model", func(string) {}, nil, "", nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "Invalid model specified")

	// 6. Missing result rejected
	t.Setenv("GEMINI_FAKE_MODE", "missing-result")
	err = s.ExecutePromptStreaming(context.Background(), "hi", "pro", func(string) {}, nil, "", nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "successful result")

	// 7. With an API key a sign-in link in the output leaves the turn running.
	t.Setenv("GEMINI_FAKE_MODE", "quoted-auth-url")
	require.NoError(t, s.ExecutePromptStreaming(context.Background(), "hi", "pro", func(string) {}, nil, "", nil))

	// Without one, the CLI printing the link asks for sign-in.
	t.Setenv("GEMINI_API_KEY", "")
	s.UseAPITokenMode = false
	require.NoError(t, s.ExecutePromptStreaming(context.Background(), "hi", "pro", func(string) {}, nil, "", nil))
	t.Setenv("GEMINI_FAKE_MODE", "auth-url")
	var authRequiredURL string
	err = s.ExecutePromptStreaming(context.Background(), "hi", "pro", func(string) {}, &provider.StreamingCallbacks{
		OnAuthRequired: func(u string) { authRequiredURL = u },
	}, "", nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "Authentication required")
	require.Equal(t, "https://accounts.google.com/o/oauth2/v2/auth?x=1", authRequiredURL)
	t.Setenv("GEMINI_API_KEY", "test-key")
	s.UseAPITokenMode = true

	// 8. InterruptAgent returns ErrInterrupted
	t.Setenv("GEMINI_FAKE_MODE", "hang")
	errCh := make(chan error, 1)
	go func() {
		errCh <- s.ExecutePromptStreaming(context.Background(), "hi", "pro", func(string) {}, nil, "", nil)
	}()
	time.Sleep(100 * time.Millisecond)
	s.InterruptAgent()
	require.True(t, provider.IsInterrupted(<-errCh))
}

func TestGeminiEnvPrecedenceSettingsAndLegacyMarkerIsolation(t *testing.T) {
	tmp := t.TempDir()
	binDir := filepath.Join(tmp, "bin")
	require.NoError(t, os.MkdirAll(binDir, 0o755))
	writeFakeGeminiCLI(t, filepath.Join(binDir, "gemini"))

	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GEMINI_API_KEY", "test-key")
	t.Setenv("PROVIDER_ARGS", "")

	// 1. Overwrites stale oauth-personal with gemini-api-key while preserving theme
	geminiHome := filepath.Join(tmp, "stale-gemini-home")
	settingsDir := filepath.Join(geminiHome, ".gemini")
	require.NoError(t, os.MkdirAll(settingsDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(settingsDir, "settings.json"), []byte(`{"security":{"auth":{"selectedType":"oauth-personal"}},"theme":"dark"}`), 0o644))
	t.Setenv("GEMINI_CLI_HOME", geminiHome)
	t.Setenv("SESSION_DIR", "")
	t.Setenv("NO_BROWSER", "fibe-set")

	envFile := filepath.Join(tmp, "env.txt")
	t.Setenv("GEMINI_FAKE_ENV_PATH", envFile)

	s := New(true, provider.StaticDataDirProvider{DataDir: filepath.Join(tmp, "conv-env")})
	require.NoError(t, s.ExecutePromptStreaming(context.Background(), "hello", "pro", func(string) {}, nil, "", nil))

	rawSettings, err := os.ReadFile(filepath.Join(settingsDir, "settings.json"))
	require.NoError(t, err)
	var settings map[string]any
	require.NoError(t, json.Unmarshal(rawSettings, &settings))
	require.Equal(t, "dark", settings["theme"])
	sec := settings["security"].(map[string]any)
	auth := sec["auth"].(map[string]any)
	require.Equal(t, "gemini-api-key", auth["selectedType"])

	rawEnv, err := os.ReadFile(envFile)
	require.NoError(t, err)
	require.Contains(t, string(rawEnv), "NO_BROWSER=fibe-set")
	require.Contains(t, string(rawEnv), "GEMINI_CLI_TRUST_WORKSPACE=true")

	// 2. New UUID conversation does not inherit legacy empty workspace marker, while default does
	defaultDir := filepath.Join(tmp, "agent-data")
	sharedWS := filepath.Join(defaultDir, "gemini_workspace")
	require.NoError(t, os.MkdirAll(sharedWS, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(sharedWS, ".gemini_session"), []byte(""), 0o600))

	uuidStrat := New(true, provider.StaticDataDirProvider{
		DataDir:        filepath.Join(defaultDir, "conversations", "chat-b"),
		DefaultDataDir: defaultDir,
		ConversationID: "chat-b",
	})
	require.False(t, uuidStrat.HasNativeSessionSupport())

	defStrat := New(true, provider.StaticDataDirProvider{
		DataDir:        defaultDir,
		DefaultDataDir: defaultDir,
		ConversationID: "default",
	})
	require.True(t, defStrat.HasNativeSessionSupport())
}

func TestGeminiQuotaRefresh(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SESSION_DIR", dir)
	t.Setenv("GEMINI_API_KEY", "")

	var gotAuth, gotBody string
	statusCode := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		b, _ := json.Marshal(payload)
		gotBody = string(b)
		if statusCode != http.StatusOK {
			w.WriteHeader(statusCode)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"buckets":[{"remainingFraction":0.5},{"remainingFraction":0.1,"resetTime":"2033-05-18T03:33:20.000Z"}]}`))
	}))
	defer srv.Close()

	origURL := quotaEndpointURL
	quotaEndpointURL = srv.URL
	defer func() { quotaEndpointURL = origURL }()

	s := New(false, nil)
	credsPath := filepath.Join(dir, "oauth_creds.json")

	// Expired token -> status_only without hitting endpoint
	require.NoError(t, os.WriteFile(credsPath, []byte(`{"access_token":"tok","expiry_date":0,"project_id":"fixture-project"}`), 0o600))
	snap, err := s.RefreshProviderUsage(context.Background(), nil, nil)
	require.NoError(t, err)
	require.Equal(t, "status_only", snap.Kind)
	require.Empty(t, snap.Windows)
	require.Empty(t, gotAuth)
	require.Equal(t, "auth_required", snap.Status)

	// Valid token -> picks most constraining daily bucket (90% used)
	futureMs := time.Now().Add(time.Minute).UnixMilli()
	rawCreds, _ := json.Marshal(map[string]any{
		"access_token": "fixture-google-token",
		"expiry_date":  futureMs,
		"project_id":   "fixture-project",
	})
	require.NoError(t, os.WriteFile(credsPath, rawCreds, 0o600))
	snap, err = s.RefreshProviderUsage(context.Background(), nil, nil)
	require.NoError(t, err)
	require.Equal(t, "Bearer fixture-google-token", gotAuth)
	require.Equal(t, `{"project":"fixture-project"}`, gotBody)
	require.Equal(t, "subscription", snap.Kind)
	require.Len(t, snap.Windows, 1)
	require.Equal(t, "daily", snap.Windows[0].ID)
	require.Equal(t, 90.0, snap.Windows[0].UsedPercent)
	require.NotNil(t, snap.Windows[0].ResetsAt)
	require.Equal(t, "2033-05-18T03:33:20.000Z", *snap.Windows[0].ResetsAt)

	statusCode = http.StatusUnauthorized
	snap, err = s.RefreshProviderUsage(context.Background(), nil, nil)
	require.NoError(t, err)
	require.Equal(t, "auth_required", snap.Status)
	require.Empty(t, snap.Windows)

	// 403 degrades gracefully
	statusCode = http.StatusForbidden
	snap, err = s.RefreshProviderUsage(context.Background(), nil, nil)
	require.NoError(t, err)
	require.Equal(t, "status_only", snap.Kind)
	require.Empty(t, snap.Windows)

	// API key mode skips OAuth quota probe
	t.Setenv("GEMINI_API_KEY", "fixture-key")
	snap, err = s.RefreshProviderUsage(context.Background(), nil, nil)
	require.NoError(t, err)
	require.Equal(t, "api_key_usage", snap.Kind)
	require.Equal(t, "healthy", snap.Status)
}

func TestRecoverGeminiSessionOutputTiesAnswerToNewDecodedTurn(t *testing.T) {
	const prompt = "system\nthis turn"
	session := geminiSessionFile{sessionID: "ours", filePath: "a", content: `{"messages":[
		{"type":"user","content":"system\nthis turn"},
		{"type":"gemini","content":"previous response"},
		{"type":"user","content":"system\nthis turn"},
		{"type":"gemini","content":"current "},
		{"type":"message","role":"assistant","content":"response"}
	]}`}
	before := map[string]int{"a": 2}
	other := geminiSessionFile{sessionID: "other", filePath: "b", content: session.content}
	sessions := []geminiSessionFile{other, session}
	require.Equal(t, "current response", recoverGeminiSessionOutput(sessions, before, "ours", prompt))
	require.Empty(t, recoverGeminiSessionOutput(sessions, before, "", prompt))
	require.Empty(t, recoverGeminiSessionOutput(sessions, before, "missing", prompt))
	require.Empty(t, recoverGeminiSessionOutput(sessions, before, "ours", "this turn"))
	require.Empty(t, recoverGeminiSessionOutput(sessions, map[string]int{"a": 5}, "ours", prompt))
	other.sessionID = "ours"
	require.Empty(t, recoverGeminiSessionOutput([]geminiSessionFile{session, other}, before, "ours", prompt))
}

func TestRestartingLoginRetiresOnlyTheSupersededProcess(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "gemini")
	require.NoError(t, os.WriteFile(bin, []byte("#!/bin/sh\nexec sleep 30\n"), 0700))
	t.Setenv("SESSION_DIR", root)
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GEMINI_API_KEY", "")
	s := New(false, nil)
	defer s.CancelAuth()
	start := func() *os.Process {
		s.ExecuteAuth(newFakeGeminiAuthConn())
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
