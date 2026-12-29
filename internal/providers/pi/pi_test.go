package pi

import (
	"context"
	"encoding/json"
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

type fakePiAuthConn struct {
	mu     sync.Mutex
	events []string
}

func (f *fakePiAuthConn) record(s string) {
	f.mu.Lock()
	f.events = append(f.events, s)
	f.mu.Unlock()
}
func (f *fakePiAuthConn) SendAuthURLGenerated(string) {}
func (f *fakePiAuthConn) SendDeviceCode(string)       {}
func (f *fakePiAuthConn) SendAuthManualToken()        { f.record("prompt") }
func (f *fakePiAuthConn) SendAuthSuccess()            { f.record("ok") }
func (f *fakePiAuthConn) SendAuthStatus(s string)     { f.record("status:" + s) }
func (f *fakePiAuthConn) SendError(m string)          { f.record("error:" + m) }

type fakePiLogoutConn struct {
	done bool
}

func (f *fakePiLogoutConn) SendLogoutOutput(string) {}
func (f *fakePiLogoutConn) SendLogoutSuccess()      { f.done = true }
func (f *fakePiLogoutConn) SendError(string)        {}

// writeFakePi creates a pure-Python3 (or POSIX) mock `pi` binary for RPC testing.
// Using python3 (standard on macOS & Linux) gives exact JSON parsing with zero Node/Bun startup overhead.
func writeFakePi(t *testing.T, binPath string) {
	t.Helper()
	script := `#!/usr/bin/env python3
import json, os, sys, uuid

args = sys.argv[1:]
session_file = ""
if "--session" in args:
    session_file = args[args.index("--session") + 1]

if session_file and os.path.exists(session_file):
    with open(session_file, "r", encoding="utf-8") as f:
        header = json.loads(f.readline())
else:
    header = {"type": "session", "id": str(uuid.uuid4()), "cwd": os.getcwd()}

def emit(obj):
    sys.stdout.write(json.dumps(obj) + "\n")
    sys.stdout.flush()

def emit_msg(stop_reason, body):
    emit({
        "type": "message_end",
        "message": {
            "role": "assistant",
            "provider": "openrouter",
            "stopReason": stop_reason,
            "errorMessage": "429 Bearer secret-test",
            "content": [{"type": "text", "text": body}],
            "usage": {"input": 3, "output": 2, "cacheRead": 1, "cost": {"total": 0.03}},
        },
    })

for raw_line in sys.stdin:
    line = raw_line.strip()
    if not line:
        continue
    cmd = json.loads(line)
    rpc_log = os.path.join(os.environ["HOME"], "rpc")
    with open(rpc_log, "a", encoding="utf-8") as f:
        log_row = dict(cmd)
        log_row["pid"] = os.getpid()
        log_row["conversation"] = os.environ.get("FIBE_CHAT_CONVERSATION_ID", "")
        f.write(json.dumps(log_row) + "\n")

    t = cmd.get("type")
    cid = cmd.get("id")

    def reply(data):
        emit({"id": cid, "type": "response", "success": True, "data": data})

    if t == "get_available_models":
        reply({"models": [
            {"provider": "openrouter", "id": "openai/slug:free"},
            {"provider": "openrouter", "id": "openai/slug:free"},
            {"provider": "anthropic", "id": "claude-sonnet-4"},
        ]})
    elif t == "get_state":
        reply({"sessionFile": session_file, "sessionId": header["id"]})
    elif t == "get_available_thinking_levels":
        reply({"levels": ["off", "low", "high"]})
    elif t == "clone":
        clone_path = os.path.join(os.path.dirname(session_file), "clone-" + str(uuid.uuid4())[:8] + ".jsonl")
        new_hdr = {"type": "session", "id": str(uuid.uuid4()), "cwd": os.getcwd()}
        with open(clone_path, "w", encoding="utf-8") as f:
            f.write(json.dumps(new_hdr) + "\n")
        session_file = clone_path
        header = new_hdr
        reply({"cancelled": False})
    elif t == "compact":
        with open(session_file, "a", encoding="utf-8") as f:
            f.write('{"type":"compaction"}\n')
        reply({})
    elif t == "prompt":
        inp = cmd.get("message", "")
        if inp == "handled":
            reply({"disposition": "handled"})
            continue
        if inp == "denied":
            emit({"id": cid, "type": "response", "success": False, "error": "401 API key private-secret"})
            continue
        if inp == "crash":
            sys.exit(1)
        if inp != "fast":
            reply({"disposition": "started"})
        if inp == "malformed":
            sys.stdout.write("broken\n")
            sys.stdout.flush()
            continue
        if inp == "ui-req":
            emit({"type": "extension_ui_request", "id": "ui-1", "method": "confirm"})
            # Settle only after the child has consumed the answer. Otherwise
            # the parent can inspect the log before this process writes it.
            answer = json.loads(next(sys.stdin))
            assert answer == {"type": "extension_ui_response", "id": "ui-1", "cancelled": True}
            with open(rpc_log, "a", encoding="utf-8") as f:
                f.write(json.dumps(answer) + "\n")
        emit({"type": "message_start", "message": {"role": "assistant"}})
        emit({"type": "message_update", "assistantMessageEvent": {"type": "thinking_delta", "delta": "reason"}})
        if inp == "tools":
            emit({"type": "tool_execution_start", "toolCallId": "tc-1", "toolName": "write", "args": {"path": "out.txt"}})
            emit({"type": "tool_execution_end", "toolCallId": "tc-1", "toolName": "write", "args": {"path": "out.txt"}, "isError": False, "durationMs": 12, "result": {"content": [{"text": "wrote"}]}})
        emit({"type": "message_update", "assistantMessageEvent": {"type": "text_delta", "delta": "hel"}})
        if inp == "hang":
            continue
        if inp == "retry":
            emit_msg("error", "hel")
            emit({"type": "agent_end", "willRetry": True})
            emit({"type": "message_start", "message": {"role": "assistant"}})
        if inp == "error":
            emit_msg("error", "hel")
        elif inp == "empty":
            emit_msg("stop", "")
        elif inp == "partial":
            emit_msg("length", "hel")
        else:
            with open(session_file, "w", encoding="utf-8") as f:
                f.write(json.dumps(header) + "\n")
            emit_msg("stop", "lo" if inp == "retry" else "hello")
        emit({"type": "agent_end", "willRetry": False})
        emit({"type": "agent_settled", "aborted": inp == "aborted"})
        if inp == "fast":
            reply({"disposition": "started"})
    elif t == "abort":
        emit({"type": "agent_settled", "aborted": True})
        reply({})
    elif t == "extension_ui_response":
        continue
    else:
        reply({})
`
	require.NoError(t, os.WriteFile(binPath, []byte(script), 0o700))
}

func TestPiLiteralAndConfig(t *testing.T) {
	require.Equal(t, "$!echo $$HOME", PiLiteral("!echo $HOME"))
	require.Equal(t, "plain$$val", PiLiteral("plain$val"))
	require.Equal(t, "mid!bang", PiLiteral("mid!bang"))

	dir := t.TempDir()
	missing, err := ReadPiConfig(filepath.Join(dir, "missing.json"))
	require.NoError(t, err)
	require.Empty(t, missing)

	cfgPath := filepath.Join(dir, "sub", "auth.json")
	require.NoError(t, WritePiFile(cfgPath, `{"a":1}`))
	info, err := os.Stat(cfgPath)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	parsed, err := ReadPiConfig(cfgPath)
	require.NoError(t, err)
	require.Equal(t, float64(1), parsed["a"])

	require.NoError(t, os.WriteFile(cfgPath, []byte(`[]`), 0o600))
	_, err = ReadPiConfig(cfgPath)
	require.Error(t, err)
}

func TestResolvePi(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", root)
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("PI_VERSION", "")

	npmScript := `#!/bin/sh
set -eu
[ "$1" = install ] && [ "$2" = --prefix ] && [ "$3" -ef . ] || exit 1
case "$*" in *--ignore-scripts*) ;; *) exit 2 ;; esac
for pkg do :; done
echo "$pkg" >> "$XDG_CACHE_HOME/installs"
[ "$pkg" != '@earendil-works/pi-coding-agent@9.9.9' ] || exit 3
dir=node_modules/@earendil-works/pi-coding-agent
mkdir -p "$dir" node_modules/.bin
printf '{"name":"@earendil-works/pi-coding-agent","version":"%s"}' "${pkg##*@}" > "$dir/package.json"
touch node_modules/.bin/pi
chmod +x node_modules/.bin/pi
`
	require.NoError(t, os.WriteFile(filepath.Join(root, "npm"), []byte(npmScript), 0o700))

	// Unset PI_VERSION -> "pi"
	p, err := ResolvePi(context.Background())
	require.NoError(t, err)
	require.Equal(t, "pi", p)

	// Invalid versions fail closed
	for _, bad := range []string{"latest", "^1.0.0", "1.2.3;exit", "../1.2.3"} {
		t.Setenv("PI_VERSION", bad)
		_, err = ResolvePi(context.Background())
		require.Error(t, err)
		require.Contains(t, err.Error(), "PI_VERSION")
	}

	// Failed npm install fails closed
	t.Setenv("PI_VERSION", "9.9.9")
	_, err = ResolvePi(context.Background())
	require.Error(t, err)
	require.Contains(t, err.Error(), "Could not install requested Pi version")

	// Concurrent resolves single-flight install once; second version gets separate cache
	t.Setenv("PI_VERSION", "2.3.4")
	var wg sync.WaitGroup
	paths := make([]string, 2)
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			paths[idx], errs[idx] = ResolvePi(context.Background())
		}(i)
	}
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	require.Equal(t, paths[0], paths[1])
	require.True(t, strings.HasSuffix(paths[0], "/2.3.4/node_modules/.bin/pi"))

	t.Setenv("PI_VERSION", "2.3.5")
	p2, err := ResolvePi(context.Background())
	require.NoError(t, err)
	require.True(t, strings.HasSuffix(p2, "/2.3.5/node_modules/.bin/pi"))

	t.Setenv("PI_VERSION", "2.3.4")
	p3, err := ResolvePi(context.Background())
	require.NoError(t, err)
	require.Equal(t, paths[0], p3)

	rawInstalls, err := os.ReadFile(filepath.Join(root, "installs"))
	require.NoError(t, err)
	require.Equal(t, []string{
		"@earendil-works/pi-coding-agent@9.9.9",
		"@earendil-works/pi-coding-agent@2.3.4",
		"@earendil-works/pi-coding-agent@2.3.5",
	}, strings.Split(strings.TrimSpace(string(rawInstalls)), "\n"))
}

func TestPiStrategyEndToEnd(t *testing.T) {
	root := t.TempDir()
	writeFakePi(t, filepath.Join(root, "pi"))

	t.Setenv("HOME", root)
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("SESSION_DIR", root)
	t.Setenv("PI_VERSION", "")
	t.Setenv("PI_API_PROVIDER", "")
	t.Setenv("PI_TURN_TIMEOUT_MS", "")
	for _, k := range piAPIKeyEnvVars {
		t.Setenv(k, "")
	}

	runtimes := make(map[string]*PiRuntime)
	var rtMu sync.Mutex
	stopAll := func() {
		rtMu.Lock()
		list := make([]*PiRuntime, 0, len(runtimes))
		for _, r := range runtimes {
			list = append(list, r)
		}
		rtMu.Unlock()
		for _, r := range list {
			_ = r.Stop(true)
		}
	}
	defer stopAll()

	makeStrategy := func(id string) *Strategy {
		rtMu.Lock()
		rt, ok := runtimes[id]
		if !ok {
			rt = NewRuntime()
			runtimes[id] = rt
		}
		rtMu.Unlock()
		return New(provider.StaticDataDirProvider{
			DataDir:        filepath.Join(root, id),
			DefaultDataDir: filepath.Join(root, "shared"),
			ConversationID: id,
		}, rt, stopAll)
	}

	const model = "openrouter/openai/slug:free"

	// 1. Rejects structured output before spawning
	err := makeStrategy("a").ExecutePromptStreaming(context.Background(), "test", model, func(string) {}, nil, "", &provider.RuntimeOptions{
		ResponseFormat: &types.ResponseFormat{Type: "json_schema", Schema: map[string]any{"type": "object"}},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "does not support responseFormat")
	_, statErr := os.Stat(filepath.Join(root, "rpc"))
	require.True(t, os.IsNotExist(statErr))

	// 2. API key auth escapes literals, cancels cleanly, logs out cleanly
	pi := makeStrategy("a")
	conn := &fakePiAuthConn{}
	pi.ExecuteAuth(conn)
	pi.SubmitAuthCode("!echo $HOME")
	require.Equal(t, []string{"prompt", "ok"}, conn.events)

	rawAuth, err := os.ReadFile(filepath.Join(root, "auth.json"))
	require.NoError(t, err)
	var authObj map[string]any
	require.NoError(t, json.Unmarshal(rawAuth, &authObj))
	require.Equal(t, map[string]any{
		"openrouter": map[string]any{"type": "api_key", "key": "$!echo $$HOME"},
	}, authObj)

	ok, err := makeStrategy("a").CheckAuthStatus(context.Background())
	require.NoError(t, err)
	require.True(t, ok)

	logoutConn := &fakePiLogoutConn{}
	pi.ExecuteLogout(logoutConn)
	require.True(t, logoutConn.done)
	ok, err = pi.CheckAuthStatus(context.Background())
	require.NoError(t, err)
	require.False(t, ok)

	pi.ExecuteAuth(conn)
	pi.CancelAuth()
	pi.SubmitAuthCode("ignored")
	_, statErr = os.Stat(filepath.Join(root, "auth.json"))
	require.True(t, os.IsNotExist(statErr))

	// 3. ListModels deduplicates provider/id
	models, err := makeStrategy("a").ListModels(context.Background())
	require.NoError(t, err)
	require.Equal(t, []string{"openrouter/openai/slug:free", "anthropic/claude-sonnet-4"}, models)

	// 4. Parallel sessions share workspace, reuse warm process, rotate on auth.json change
	a := makeStrategy("a")
	b := makeStrategy("b")
	require.Equal(t, a.GetWorkingDir(), b.GetWorkingDir())

	var wg sync.WaitGroup
	wg.Add(2)
	var errA, errB error
	go func() {
		defer wg.Done()
		errA = a.ExecutePromptStreaming(context.Background(), "a", model, func(string) {}, nil, "", nil)
	}()
	go func() {
		defer wg.Done()
		errB = b.ExecutePromptStreaming(context.Background(), "b", model, func(string) {}, nil, "", &provider.RuntimeOptions{Effort: "auto"})
	}()
	wg.Wait()
	require.NoError(t, errA)
	require.NoError(t, errB)

	// Idle interruptAgent does NOT stop warm process
	a.InterruptAgent()
	require.NoError(t, makeStrategy("a").ExecutePromptStreaming(context.Background(), "fast", model, func(string) {}, nil, "", &provider.RuntimeOptions{Effort: "max"}))

	// Updating auth.json rotates fingerprint and spawns a fresh PID
	require.NoError(t, os.WriteFile(filepath.Join(root, "auth.json"), []byte("{}"), 0o600))
	require.NoError(t, makeStrategy("a").ExecutePromptStreaming(context.Background(), "rotated", model, func(string) {}, nil, "", nil))

	rpcRaw, err := os.ReadFile(filepath.Join(root, "rpc"))
	require.NoError(t, err)
	var promptsA []map[string]any
	var foundThinkingLevel string
	var pidB float64
	for _, line := range strings.Split(strings.TrimSpace(string(rpcRaw)), "\n") {
		var row map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &row))
		if row["type"] == "prompt" && row["conversation"] == "a" {
			promptsA = append(promptsA, row)
		}
		if row["conversation"] == "b" {
			pidB, _ = row["pid"].(float64)
			require.NotEqual(t, "get_available_thinking_levels", row["type"])
			require.NotEqual(t, "set_thinking_level", row["type"])
		}
		if row["type"] == "set_thinking_level" {
			foundThinkingLevel, _ = row["level"].(string)
		}
	}
	require.Len(t, promptsA, 3)
	require.Equal(t, promptsA[0]["pid"], promptsA[1]["pid"])
	require.NotEqual(t, promptsA[0]["pid"], promptsA[2]["pid"])
	require.NotEqual(t, pidB, promptsA[0]["pid"])
	require.Equal(t, "high", foundThinkingLevel)

	// 5. Reasoning, retries, usage accumulation, tool events, extension_ui_request auto-cancel
	var chunks, steps []string
	var snaps []types.ProviderUsageSnapshot
	var tools []provider.ToolEvent
	var progress []provider.ToolProgressUpdate
	require.NoError(t, makeStrategy("a").ExecutePromptStreaming(context.Background(), "retry", model, func(c string) { chunks = append(chunks, c) }, &provider.StreamingCallbacks{
		OnReasoningStart: func() { steps = append(steps, "start") },
		OnReasoningChunk: func(r string) { steps = append(steps, r) },
		OnReasoningEnd:   func() { steps = append(steps, "end") },
		OnProviderUsage:  func(sn types.ProviderUsageSnapshot) { snaps = append(snaps, sn) },
	}, "", nil))
	require.Equal(t, []string{"start", "reason", "end"}, steps)
	require.Equal(t, "hello", strings.Join(chunks, ""))
	require.Len(t, snaps, 1)
	require.Equal(t, "pi", snaps[0].Provider)
	require.NotNil(t, snaps[0].Subprovider)
	require.Equal(t, "openrouter", *snaps[0].Subprovider)
	require.False(t, snaps[0].Refreshable)
	require.Equal(t, int64(6), snaps[0].SessionUsage.InputTokens)
	require.Equal(t, int64(4), snaps[0].SessionUsage.OutputTokens)
	require.Equal(t, int64(2), snaps[0].SessionUsage.CachedInputTokens)

	// Tool events + write file_created
	require.NoError(t, makeStrategy("a").ExecutePromptStreaming(context.Background(), "tools", model, func(string) {}, &provider.StreamingCallbacks{
		OnTool:         func(e provider.ToolEvent) { tools = append(tools, e) },
		OnToolProgress: func(p provider.ToolProgressUpdate) { progress = append(progress, p) },
	}, "", nil))
	require.Len(t, tools, 2)
	require.Equal(t, "tool_call", tools[0].Kind)
	require.Equal(t, "file_created", tools[1].Kind)
	require.Len(t, progress, 2)
	require.Equal(t, "completed", progress[1].Status)

	// extension_ui_request auto-cancel
	require.NoError(t, makeStrategy("a").ExecutePromptStreaming(context.Background(), "ui-req", model, func(string) {}, nil, "", nil))
	rpcRaw, _ = os.ReadFile(filepath.Join(root, "rpc"))
	require.Contains(t, string(rpcRaw), "extension_ui_response")

	// 6. Fork (clone) + Adopt + Compact
	source := makeStrategy("a")
	require.True(t, source.SessionReady())
	clonedPath, err := source.ForkSession(context.Background(), model)
	require.NoError(t, err)
	require.Error(t, source.DiscardFork(source.sessionFilePath()))
	require.Error(t, source.DiscardFork(filepath.Join(t.TempDir(), "other.jsonl")))
	require.NoError(t, source.DiscardFork(clonedPath))
	require.NoFileExists(t, clonedPath)
	require.True(t, source.SessionReady())
	clonedPath, err = source.ForkSession(context.Background(), model)
	require.NoError(t, err)
	forked := makeStrategy("forked")
	require.NoError(t, forked.AdoptSession(clonedPath))
	require.True(t, forked.SessionReady())
	require.NoError(t, forked.CompactSession(context.Background(), model))
	compactedRaw, err := os.ReadFile(filepath.Join(root, "forked", ".pi-session.jsonl"))
	require.NoError(t, err)
	require.Contains(t, string(compactedRaw), `"type":"compaction"`)

	// 7. Queued steer does not interrupt; explicit interrupt sends clear_queue + abort
	piSteer := makeStrategy("steer")
	err = piSteer.ExecutePromptStreaming(context.Background(), "hang", model, func(string) {
		res, sErr := piSteer.SteerAgent(context.Background(), "later", false, false)
		require.NoError(t, sErr)
		require.Equal(t, provider.SteerQueued, res)
		piSteer.InterruptAgent()
	}, nil, "", nil)
	require.True(t, provider.IsInterrupted(err))
	rpcRaw, _ = os.ReadFile(filepath.Join(root, "rpc"))
	require.Contains(t, string(rpcRaw), "clear_queue")
	require.Contains(t, string(rpcRaw), `"abort"`)

	// 8. Safe failure cases hide secrets
	t.Setenv("PI_TURN_TIMEOUT_MS", "350")
	cases := [][2]string{
		{"error", "quota"},
		{"denied", "authentication"},
		{"partial", "complete response"},
		{"empty", "complete response"},
		{"aborted", "INTERRUPTED"},
		{"handled", "did not start"},
		{"crash", "exited"},
		{"malformed", "Invalid Pi event"},
		{"hang", "timed out"},
	}
	for _, tc := range cases {
		err := makeStrategy("err-"+tc[0]).ExecutePromptStreaming(context.Background(), tc[0], model, func(string) {}, nil, "", nil)
		require.Error(t, err, "case %s", tc[0])
		require.Contains(t, err.Error(), tc[1], "case %s", tc[0])
		require.NotContains(t, err.Error(), "secret", "case %s", tc[0])
	}

	// 9. Rejects foreign workspace session file
	foreignStrat := makeStrategy("foreign")
	require.NoError(t, os.MkdirAll(filepath.Join(root, "foreign"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(root, "foreign", ".pi-session.jsonl"), []byte(`{"type":"session","id":"foreign","cwd":"`+root+`"}`+"\n"), 0o600))
	require.False(t, foreignStrat.HasNativeSessionSupport())
	err = foreignStrat.ExecutePromptStreaming(context.Background(), "sensitive", model, func(string) {}, nil, "", nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "different workspace")

	// 10. Missing binary fails immediately with launch error
	require.NoError(t, os.Remove(filepath.Join(root, "pi")))
	t.Setenv("PATH", root)
	err = makeStrategy("missing").ExecutePromptStreaming(context.Background(), "hello", model, func(string) {}, nil, "", nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "Could not launch Pi")
}

func TestPiCrossDeviceSessionInstall(t *testing.T) {
	dir := t.TempDir()
	source, target := filepath.Join(dir, "fork.jsonl"), filepath.Join(dir, "session.jsonl")
	move := func(string, string) error {
		return &os.LinkError{Op: "rename", Old: source, New: target, Err: syscall.EXDEV}
	}
	require.NoError(t, os.WriteFile(source, []byte("original"), 0644))
	require.NoError(t, installSession(source, target, move))
	require.NoFileExists(t, source)
	info, err := os.Stat(target)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), info.Mode().Perm())
	require.NoError(t, os.WriteFile(source, []byte("late"), 0600))
	require.ErrorIs(t, installSession(source, target, move), os.ErrExist)
	for file, want := range map[string]string{source: "late", target: "original"} {
		data, err := os.ReadFile(file)
		require.NoError(t, err)
		require.Equal(t, want, string(data))
	}
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, files, 2)
}

func TestPiRepeatedEndDoesNotDuplicateTextOrUsage(t *testing.T) {
	type row = map[string]any
	var text strings.Builder
	var usage types.TokenUsage
	var files []string
	turn := NewPiTurn(func(s string) { text.WriteString(s) }, &provider.StreamingCallbacks{
		OnUsage: func(u types.TokenUsage) { usage = u },
		OnTool: func(evt provider.ToolEvent) {
			if evt.Kind == "file_created" {
				files = append(files, evt.Path)
			}
		},
	})
	for _, id := range []string{"a", "b"} {
		turn.Event(row{"type": "tool_execution_start", "toolCallId": id, "toolName": "write", "args": row{"path": id + ".txt"}})
	}
	for _, id := range []string{"b", "a"} {
		turn.Event(row{"type": "tool_execution_end", "toolCallId": id, "toolName": "write"})
	}
	turn.Event(row{"type": "compaction_end", "result": row{"usage": row{"input": float64(2)}}})
	for _, reason := range []string{"toolUse", "stop"} {
		turn.Event(row{"type": "message_start", "message": row{"role": "assistant"}})
		turn.Event(row{"type": "message_update", "assistantMessageEvent": row{"type": "text_delta", "delta": "a"}})
		for range 2 {
			turn.Event(row{"type": "message_end", "message": row{"role": "assistant", "stopReason": reason, "content": []any{row{"text": "ab"}}, "usage": row{"input": float64(4), "output": float64(1)}}})
		}
	}
	require.NoError(t, turn.Finish())
	require.Equal(t, "abab", text.String())
	require.Equal(t, 10, usage.InputTokens)
	require.Equal(t, 2, usage.OutputTokens)
	require.Equal(t, []string{"b.txt", "a.txt"}, files)
}

func TestInterruptRetiresPiGenerationBeforeAnotherTurnCanEnter(t *testing.T) {
	runtime := NewRuntime()
	s := New(provider.StaticDataDirProvider{DataDir: t.TempDir()}, runtime, nil)
	s.active = true
	s.InterruptAgent()
	runtime.mu.Lock()
	generation := runtime.generation
	runtime.mu.Unlock()
	require.Equal(t, uint64(1), generation)
	s.active = false
	s.InterruptAgent()
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	require.Equal(t, generation, runtime.generation)
}

func TestDispatchedIdleCallbackCannotRetireAnAcquiredPiProcess(t *testing.T) {
	r := NewRuntime()
	rpc := &PiRPCProcess{exited: make(chan struct{})}
	close(rpc.exited)
	r.current = &runtimeEntry{rpc: rpc, fingerprint: "same"}
	defer r.Stop(false)
	r.Release(rpc)
	old := r.idleTimer
	require.NotNil(t, old)
	actual, err := r.Acquire(context.Background(), "same", nil)
	require.NoError(t, err)
	require.Same(t, rpc, actual)
	// Replay an already-dispatched callback after reacquisition and again
	// after the second turn releases its own timer.
	expire := func(timer *time.Timer) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.expireIdleLocked(timer)
	}
	expire(old)
	require.True(t, rpc.Alive())
	require.NotNil(t, r.current)
	r.Release(actual)
	latest := r.idleTimer
	require.NotSame(t, old, latest)
	expire(old)
	require.Same(t, latest, r.idleTimer)
	require.NotNil(t, r.current)
	expire(latest)
	<-r.closing
	require.Nil(t, r.current)
	require.False(t, rpc.Alive())
}
