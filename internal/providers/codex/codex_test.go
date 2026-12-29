package codex

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/provider"
	"github.com/fibegg/fibe-agent-go/internal/types"
	"github.com/stretchr/testify/require"
)

// TestFakeCodexHelper runs as a child process when GO_WANT_CODEX_HELPER=1,
// implementing fake `codex exec`, `codex app-server`, `codex login`, and `codex logout`.
func TestFakeCodexHelper(t *testing.T) {
	if os.Getenv("GO_WANT_CODEX_HELPER") != "1" {
		return
	}
	// Args after "--"
	var args []string
	for i, a := range os.Args {
		if a == "--" {
			args = os.Args[i+1:]
			break
		}
	}
	runFakeCodexCLI(args)
	os.Exit(0)
}

func runFakeCodexCLI(args []string) {
	if p := os.Getenv("CODEX_FAKE_ARGS_PATH"); p != "" {
		b, _ := json.Marshal(args)
		_ = os.WriteFile(p, b, 0o600)
	}
	if p := os.Getenv("CODEX_FAKE_CWD_PATH"); p != "" {
		cwd, _ := os.Getwd()
		_ = os.WriteFile(p, []byte(cwd), 0o600)
	}
	if p := os.Getenv("CODEX_FAKE_ENV_PATH"); p != "" {
		b, _ := json.Marshal(map[string]string{"CODEX_HOME": os.Getenv("CODEX_HOME")})
		_ = os.WriteFile(p, b, 0o600)
	}

	if len(args) > 0 && args[0] == "login" {
		_, _ = fmt.Fprintln(os.Stdout, "\x1b[32mOpen https://auth.openai.com/device?test=1 and enter code ABCD-1234\x1b[0m")
		if os.Getenv("CODEX_FAKE_MODE") == "login-wait-stdin" {
			sc := bufio.NewScanner(os.Stdin)
			if sc.Scan() && strings.TrimSpace(sc.Text()) == "confirm-code" {
				os.Exit(0)
			}
			os.Exit(1)
		}
		if os.Getenv("CODEX_FAKE_MODE") == "login-fail" {
			os.Exit(1)
		}
		os.Exit(0)
	}

	if len(args) > 0 && args[0] == "logout" {
		_, _ = fmt.Fprint(os.Stdout, "Logged out of Codex\n")
		os.Exit(0)
	}

	if len(args) > 0 && args[0] == "app-server" {
		runFakeCodexAppServer()
		return
	}

	// Default: `codex exec` mode
	mode := os.Getenv("CODEX_FAKE_MODE")
	if mode == "error" {
		_, _ = fmt.Fprintln(os.Stderr, "fake codex failed")
		os.Exit(7)
	}
	if mode == "missing-session" {
		tid := os.Getenv("CODEX_FAKE_THREAD_ID")
		if tid == "" {
			tid = "stale-thread-id"
		}
		_, _ = fmt.Fprintln(os.Stderr, "No conversation found with session ID: "+tid)
		os.Exit(7)
	}
	if mode == "empty" {
		_, _ = fmt.Println(`{"type":"thread.started","thread_id":"thread-empty"}`)
		os.Exit(0)
	}
	if os.Getenv("CODEX_FAKE_EMIT_THREAD") != "false" {
		tid := os.Getenv("CODEX_FAKE_THREAD_ID")
		if tid == "" {
			tid = "thread-123"
		}
		b, _ := json.Marshal(map[string]any{"type": "thread.started", "thread_id": tid})
		_, _ = fmt.Println(string(b))
	}
	_, _ = fmt.Println(`{"type":"turn.started"}`)
	msg := os.Getenv("CODEX_FAKE_MESSAGE")
	if msg == "" {
		msg = "fake response"
	}
	b, _ := json.Marshal(map[string]any{
		"type": "item.completed",
		"item": map[string]any{"type": "agent_message", "text": msg},
	})
	_, _ = fmt.Println(string(b))
	_, _ = fmt.Println(`{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":2}}`)
}

func runFakeCodexAppServer() {
	requestsPath := os.Getenv("CODEX_FAKE_REQUESTS_PATH")
	threadID := os.Getenv("CODEX_FAKE_THREAD_ID")
	if threadID == "" {
		threadID = "thread-app"
	}
	turnID := os.Getenv("CODEX_FAKE_TURN_ID")
	if turnID == "" {
		turnID = "turn-app"
	}
	delayMs, _ := strconv.Atoi(os.Getenv("CODEX_FAKE_TURN_DELAY_MS"))
	message := os.Getenv("CODEX_FAKE_MESSAGE")
	if message == "" {
		message = "app response"
	}
	mode := os.Getenv("CODEX_FAKE_MODE")
	resumeAttempts := 0

	var outMu sync.Mutex
	writeJSON := func(v any) {
		b, _ := json.Marshal(v)
		outMu.Lock()
		_, _ = os.Stdout.Write(append(b, '\n'))
		outMu.Unlock()
	}
	record := func(raw string) {
		if requestsPath == "" {
			return
		}
		f, err := os.OpenFile(requestsPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err == nil {
			_, _ = f.WriteString(raw + "\n")
			_ = f.Close()
		}
	}
	respond := func(id any, result any) {
		writeJSON(map[string]any{"id": id, "result": result})
	}
	notify := func(method string, params any) {
		writeJSON(map[string]any{"method": method, "params": params})
	}

	completeTurn := func(activeThreadID string) {
		if mode != "failed-with-usage" {
			notify("account/rateLimits/updated", map[string]any{
				"rateLimits": map[string]any{
					"primary":   map[string]any{"windowDurationMins": 10080, "usedPercent": 81},
					"secondary": nil,
				},
			})
		}
		notify("thread/tokenUsage/updated", map[string]any{
			"threadId": activeThreadID,
			"turnId":   turnID,
			"tokenUsage": map[string]any{
				"last": map[string]any{"inputTokens": 3, "outputTokens": 4},
			},
		})
		turnObj := map[string]any{
			"id":    turnID,
			"items": []any{},
			"error": nil,
		}
		switch mode {
		case "failed-with-usage":
			turnObj["status"] = "failed"
			turnObj["error"] = map[string]any{"message": "HTTP 401 unauthorized"}
		case "unknown-terminal":
			turnObj["status"] = "mystery"
		case "missing-terminal":
			// omit status
		default:
			turnObj["status"] = "completed"
		}
		notify("turn/completed", map[string]any{
			"threadId": activeThreadID,
			"turn":     turnObj,
		})
	}

	reader := bufio.NewScanner(os.Stdin)
	reader.Buffer(make([]byte, 4096), 4*1024*1024)
	for reader.Scan() {
		line := strings.TrimSpace(reader.Text())
		if line == "" {
			continue
		}
		record(line)
		var msg map[string]any
		if json.Unmarshal([]byte(line), &msg) != nil {
			continue
		}

		if idStr, ok := msg["id"].(string); ok && msg["result"] != nil {
			if idStr == "input" {
				writeJSON(map[string]any{
					"id":     "form",
					"method": "mcpServer/elicitation/request",
					"params": map[string]any{
						"threadId": threadID,
						"turnId":   turnID,
						"mode":     "form",
						"requestedSchema": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"city": map[string]any{"type": "string"},
							},
						},
					},
				})
				continue
			}
			if idStr == "form" {
				completeTurn(threadID)
				continue
			}
		}

		method, _ := msg["method"].(string)
		params, _ := msg["params"].(map[string]any)
		if params == nil {
			params = map[string]any{}
		}

		switch method {
		case "initialize":
			respond(msg["id"], map[string]any{
				"userAgent":      "fake-codex-app-server",
				"codexHome":      os.Getenv("CODEX_HOME"),
				"platformFamily": "unix",
				"platformOs":     "linux",
			})
		case "initialized":
			// notification
		case "account/rateLimits/read":
			respond(msg["id"], map[string]any{
				"rateLimits": map[string]any{
					"primary": map[string]any{"windowDurationMins": 10080, "usedPercent": 32},
				},
			})
		case "account/read":
			if mode == "account-unauth" {
				respond(msg["id"], map[string]any{
					"account":            nil,
					"requiresOpenaiAuth": true,
				})
			} else {
				respond(msg["id"], map[string]any{
					"account": map[string]any{
						"type":     "chatgpt",
						"planType": "self_serve_business_prolite",
					},
				})
			}
		case "model/list":
			switch mode {
			case "model-error":
				writeJSON(map[string]any{"id": msg["id"], "error": map[string]any{"message": "catalog unavailable"}})
			case "model-loop":
				respond(msg["id"], map[string]any{"data": []any{}, "nextCursor": "same"})
			default:
				if params["cursor"] != nil && params["cursor"] != "" {
					respond(msg["id"], map[string]any{
						"data":       []any{map[string]any{"model": "gpt-6-luna"}, map[string]any{"model": "gpt-6.1-sol"}},
						"nextCursor": nil,
					})
				} else {
					respond(msg["id"], map[string]any{
						"data": []any{
							map[string]any{"model": "gpt-6.1-sol", "isDefault": true},
							map[string]any{"model": "hidden-model", "hidden": true},
						},
						"nextCursor": "page-2",
					})
				}
			}
		case "thread/start":
			respond(msg["id"], map[string]any{
				"thread": map[string]any{
					"id":     threadID,
					"status": map[string]any{"type": "idle"},
					"cwd":    params["cwd"],
					"turns":  []any{},
				},
			})
			notify("thread/started", map[string]any{
				"thread": map[string]any{
					"id":     threadID,
					"status": map[string]any{"type": "idle"},
					"cwd":    params["cwd"],
					"turns":  []any{},
				},
			})
		case "thread/fork":
			respond(msg["id"], map[string]any{"thread": map[string]any{"id": "forked-thread"}})
		case "thread/compact/start":
			tid, _ := params["threadId"].(string)
			respond(msg["id"], map[string]any{})
			notify("turn/completed", map[string]any{"threadId": "unrelated", "turn": map[string]any{"status": "failed"}})
			go func(target string) {
				time.Sleep(10 * time.Millisecond)
				notify("turn/completed", map[string]any{"threadId": target, "turn": map[string]any{"status": "completed"}})
			}(tid)
		case "thread/resume":
			tid, _ := params["threadId"].(string)
			if mode == "writer-busy" && resumeAttempts == 0 {
				resumeAttempts++
				writeJSON(map[string]any{
					"id":    msg["id"],
					"error": map[string]any{"code": -32600, "message": "thread " + tid + " already has an active writer"},
				})
				continue
			}
			respond(msg["id"], map[string]any{
				"thread": map[string]any{
					"id":     tid,
					"status": map[string]any{"type": "idle"},
					"cwd":    params["cwd"],
					"turns":  []any{},
				},
			})
		case "turn/start":
			tid, _ := params["threadId"].(string)
			respond(msg["id"], map[string]any{
				"turn": map[string]any{"id": turnID, "items": []any{}, "status": "inProgress", "error": nil},
			})
			notify("turn/started", map[string]any{
				"threadId": tid,
				"turn":     map[string]any{"id": turnID, "items": []any{}, "status": "inProgress", "error": nil},
			})
			notify("item/agentMessage/delta", map[string]any{
				"threadId": tid,
				"turnId":   turnID,
				"itemId":   "assistant-1",
				"delta":    message,
			})
			notify("item/completed", map[string]any{
				"threadId": tid,
				"turnId":   turnID,
				"item":     map[string]any{"id": "assistant-1", "type": "agentMessage", "phase": "final_answer", "text": message},
			})
			switch mode {
			case "interactive":
				notify("turn/plan/updated", map[string]any{"threadId": tid, "turnId": "other", "plan": []any{}})
				notify("turn/plan/updated", map[string]any{"threadId": tid, "turnId": turnID, "plan": []any{map[string]any{"step": "Run tests", "status": "inProgress"}}})
				notify("item/started", map[string]any{
					"threadId": tid, "turnId": turnID,
					"item": map[string]any{"id": "cmd", "type": "commandExecution", "command": "npm test"},
				})
				notify("item/completed", map[string]any{
					"threadId": tid, "turnId": turnID,
					"item": map[string]any{"id": "cmd", "type": "commandExecution", "command": "npm test", "durationMs": 42, "exitCode": 1, "aggregatedOutput": "failed"},
				})
				notify("item/completed", map[string]any{
					"threadId": tid, "turnId": turnID,
					"item": map[string]any{"id": "edit", "type": "fileChange", "changes": []any{map[string]any{"path": "example.ts", "diff": "+test"}}},
				})
				notify("item/completed", map[string]any{
					"threadId": tid, "turnId": turnID,
					"item": map[string]any{"id": "search", "type": "webSearch", "query": "example"},
				})
				notify("item/completed", map[string]any{
					"threadId": tid, "turnId": turnID,
					"item": map[string]any{"id": "delegate", "type": "collabAgentToolCall", "tool": "spawnAgent", "model": "small", "prompt": "private"},
				})
				writeJSON(map[string]any{
					"id":     "input",
					"method": "item/tool/requestUserInput",
					"params": map[string]any{
						"threadId": tid,
						"turnId":   turnID,
						"questions": []any{
							map[string]any{
								"id":       "db",
								"question": "Database?",
								"options":  []any{map[string]any{"label": "SQLite"}},
							},
						},
					},
				})
			case "complete-on-steer", "wait-for-interrupt":
				// wait for turn/steer or turn/interrupt
			default:
				go func(target string) {
					if delayMs > 0 {
						time.Sleep(time.Duration(delayMs) * time.Millisecond)
					}
					completeTurn(target)
				}(tid)
			}
		case "turn/steer":
			tid, _ := params["threadId"].(string)
			respond(msg["id"], map[string]any{"turnId": turnID})
			if mode == "complete-on-steer" {
				completeTurn(tid)
			}
		case "turn/interrupt":
			respond(msg["id"], map[string]any{})
			os.Exit(0)
		}
	}
}

func writeFakeCodexWrapper(t *testing.T, dir string) string {
	t.Helper()
	binPath := filepath.Join(dir, "fake-codex")
	script := fmt.Sprintf("#!/bin/sh\nexport GO_WANT_CODEX_HELPER=1\nexec %q -test.run=^TestFakeCodexHelper$ -- \"$@\"\n", os.Args[0])
	require.NoError(t, os.WriteFile(binPath, []byte(script), 0o755))
	return binPath
}

func readJSONL(t *testing.T, filePath string) []map[string]any {
	t.Helper()
	b, err := os.ReadFile(filePath)
	require.NoError(t, err)
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var m map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &m))
		out = append(out, m)
	}
	return out
}

func setupCodexTestEnv(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SESSION_DIR", filepath.Join(home, ".codex"))
	t.Setenv("CODEX_AGENT_TRANSPORT", "exec")
	t.Setenv("CODEX_TRANSPORT", "")
	t.Setenv("CODEX_USE_APP_SERVER", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("CODEX_HOME", "")
	_ = os.Unsetenv("CODEX_HOME")
	_ = os.Unsetenv("OPENAI_API_KEY")
	t.Setenv("CODEX_BIN", "")
	t.Setenv("CODEX_FAKE_ARGS_PATH", "")
	t.Setenv("CODEX_FAKE_CWD_PATH", "")
	t.Setenv("CODEX_FAKE_ENV_PATH", "")
	t.Setenv("CODEX_FAKE_REQUESTS_PATH", "")
	t.Setenv("CODEX_FAKE_MODE", "")
	t.Setenv("CODEX_FAKE_THREAD_ID", "")
	t.Setenv("CODEX_FAKE_TURN_ID", "")
	t.Setenv("CODEX_FAKE_TURN_DELAY_MS", "")
	t.Setenv("CODEX_FAKE_EMIT_THREAD", "")
	t.Setenv("CODEX_FAKE_MESSAGE", "")
	t.Setenv("SUBAGENT_MODELS", "")
	t.Setenv("PROVIDER_ARGS", "")
	return home
}

// --- HandleCodexExecJSONLine tests ---

func TestHandleCodexExecJSONLine(t *testing.T) {
	mkEvent := func(obj map[string]any) string {
		b, err := json.Marshal(obj)
		require.NoError(t, err)
		return string(b)
	}

	t.Run("ignores empty and whitespace lines", func(t *testing.T) {
		state := &CodexExecJSONState{}
		var chunks, reasoning []string
		h := CodexExecJSONHandlers{
			OnChunk:          func(s string) { chunks = append(chunks, s) },
			OnReasoningChunk: func(s string) { reasoning = append(reasoning, s) },
		}
		HandleCodexExecJSONLine("", state, h)
		HandleCodexExecJSONLine("   \t ", state, h)
		HandleCodexExecJSONLine("\n", state, h)
		require.Empty(t, chunks)
		require.Empty(t, reasoning)
	})

	t.Run("full turn flow and long preview truncation", func(t *testing.T) {
		state := &CodexExecJSONState{}
		var chunks, reasoning []string
		var startCount, endCount int
		var gotUsage *types.TokenUsage
		var threadIDs []string
		var plans []any
		var tools []provider.ToolEvent
		var progress []provider.ToolProgressUpdate

		h := CodexExecJSONHandlers{
			OnChunk:          func(s string) { chunks = append(chunks, s) },
			OnReasoningStart: func() { startCount++ },
			OnReasoningChunk: func(s string) { reasoning = append(reasoning, s) },
			OnReasoningEnd:   func() { endCount++ },
			OnUsage:          func(u types.TokenUsage) { gotUsage = &u },
			OnThreadID:       func(id string) { threadIDs = append(threadIDs, id) },
			OnPlan:           func(p any) { plans = append(plans, p) },
			OnTool:           func(e provider.ToolEvent) { tools = append(tools, e) },
			OnToolProgress:   func(p provider.ToolProgressUpdate) { progress = append(progress, p) },
		}

		HandleCodexExecJSONLine(mkEvent(map[string]any{"type": "thread.started", "thread_id": "abc"}), state, h)
		require.Equal(t, []string{"abc"}, threadIDs)
		require.Equal(t, 0, startCount)

		HandleCodexExecJSONLine(mkEvent(map[string]any{"type": "turn.started"}), state, h)
		HandleCodexExecJSONLine(mkEvent(map[string]any{"type": "turn.started"}), state, h)
		require.Equal(t, 1, startCount)

		HandleCodexExecJSONLine(mkEvent(map[string]any{
			"type": "item.completed",
			"item": map[string]any{"type": "reasoning", "text": "thinking"},
		}), state, h)

		HandleCodexExecJSONLine(mkEvent(map[string]any{
			"type": "item.completed",
			"item": map[string]any{
				"type": "todo_list",
				"items": []any{
					map[string]any{"text": "Step 1", "completed": true},
					map[string]any{"text": "Step 2", "completed": false},
				},
			},
		}), state, h)
		require.Len(t, plans, 1)

		HandleCodexExecJSONLine(mkEvent(map[string]any{
			"type": "item.completed",
			"item": map[string]any{
				"id":                "cmd1",
				"type":              "command_execution",
				"command":           "npm test",
				"aggregated_output": strings.Repeat("x", 250),
				"exit_code":         0,
			},
		}), state, h)
		require.Len(t, tools, 1)
		require.Equal(t, strings.Repeat("x", 200), tools[0].Summary)
		require.Len(t, progress, 1)
		require.Equal(t, "completed", progress[0].Status)

		HandleCodexExecJSONLine(mkEvent(map[string]any{
			"type": "item.completed",
			"item": map[string]any{
				"id":   "fc1",
				"type": "file_change",
				"changes": []any{
					map[string]any{"path": "src/a.ts", "kind": "add"},
					map[string]any{"kind": "modify"}, // missing path skipped
				},
			},
		}), state, h)
		require.Len(t, tools, 2)
		require.Equal(t, "file_created", tools[1].Kind)
		require.Equal(t, "a.ts", tools[1].Name)

		longText := strings.Repeat("a", 300)
		HandleCodexExecJSONLine(mkEvent(map[string]any{
			"type": "item.completed",
			"item": map[string]any{"type": "agent_message", "text": longText},
		}), state, h)
		require.Equal(t, 1, endCount)
		require.Equal(t, []string{longText}, chunks)
		require.Equal(t, strings.Repeat("a", 200)+"…", reasoning[len(reasoning)-1])

		HandleCodexExecJSONLine(mkEvent(map[string]any{
			"type":  "turn.completed",
			"usage": map[string]any{"input_tokens": 100, "output_tokens": 50},
		}), state, h)
		require.NotNil(t, gotUsage)
		require.Equal(t, types.TokenUsage{InputTokens: 100, OutputTokens: 50}, *gotUsage)
	})

	t.Run("errors and non-JSON ANSI stripping", func(t *testing.T) {
		state := &CodexExecJSONState{InReasoning: true}
		var chunks []string
		endCount := 0
		h := CodexExecJSONHandlers{
			OnChunk:        func(s string) { chunks = append(chunks, s) },
			OnReasoningEnd: func() { endCount++ },
		}

		HandleCodexExecJSONLine(mkEvent(map[string]any{"type": "turn.failed", "error": map[string]any{"message": "rate limited"}}), state, h)
		HandleCodexExecJSONLine(mkEvent(map[string]any{"type": "error", "message": " boom"}), state, h)
		HandleCodexExecJSONLine(mkEvent(map[string]any{"type": "error"}), state, h)
		HandleCodexExecJSONLine("\x1b[31mplain text\x1b[0m", state, h)
		HandleCodexExecJSONLine("\x1b[31m\x1b[0m", state, h)

		require.Equal(t, 1, endCount)
		require.Equal(t, []string{"⚠️ rate limited", "⚠️  boom", "⚠️ Unknown codex error", "plain text"}, chunks)
		require.Equal(t, "rate limited boomUnknown codex error", state.ErrorResult)
	})
}

// --- Settings, Auth & Logout tests ---

type mockAuthConn struct {
	mu      sync.Mutex
	urls    []string
	codes   []string
	manual  int
	success int
	status  []string
	errs    []string
	doneCh  chan struct{}
}

func newMockAuthConn() *mockAuthConn {
	return &mockAuthConn{doneCh: make(chan struct{}, 4)}
}
func (m *mockAuthConn) SendAuthURLGenerated(u string) {
	m.mu.Lock()
	m.urls = append(m.urls, u)
	m.mu.Unlock()
}
func (m *mockAuthConn) SendDeviceCode(c string) {
	m.mu.Lock()
	m.codes = append(m.codes, c)
	m.mu.Unlock()
	select {
	case m.doneCh <- struct{}{}:
	default:
	}
}
func (m *mockAuthConn) SendAuthManualToken() {
	m.mu.Lock()
	m.manual++
	m.mu.Unlock()
}
func (m *mockAuthConn) SendAuthSuccess() {
	m.mu.Lock()
	m.success++
	m.mu.Unlock()
	select {
	case m.doneCh <- struct{}{}:
	default:
	}
}
func (m *mockAuthConn) SendAuthStatus(s string) {
	m.mu.Lock()
	m.status = append(m.status, s)
	m.mu.Unlock()
	select {
	case m.doneCh <- struct{}{}:
	default:
	}
}
func (m *mockAuthConn) SendError(msg string) {
	m.mu.Lock()
	m.errs = append(m.errs, msg)
	m.mu.Unlock()
	select {
	case m.doneCh <- struct{}{}:
	default:
	}
}

type mockLogoutConn struct {
	mu      sync.Mutex
	output  string
	success int
	errs    []string
	doneCh  chan struct{}
}

func (m *mockLogoutConn) SendLogoutOutput(s string) {
	m.mu.Lock()
	m.output += s
	m.mu.Unlock()
}
func (m *mockLogoutConn) SendLogoutSuccess() {
	m.mu.Lock()
	m.success++
	m.mu.Unlock()
	select {
	case m.doneCh <- struct{}{}:
	default:
	}
}
func (m *mockLogoutConn) SendError(s string) {
	m.mu.Lock()
	m.errs = append(m.errs, s)
	m.mu.Unlock()
}

func TestCodexSettingsAndAuth(t *testing.T) {
	home := setupCodexTestEnv(t)
	codexDir := filepath.Join(home, ".codex")
	ctx := context.Background()

	// EnsureSettings creates directory
	s := NewOpenaiCodexStrategy(false, nil)
	s.EnsureSettings()
	_, err := os.Stat(codexDir)
	require.NoError(t, err)

	// CheckAuthStatus variants
	ok, err := s.CheckAuthStatus(ctx)
	require.NoError(t, err)
	require.False(t, ok)

	authPath := filepath.Join(codexDir, "auth.json")
	require.NoError(t, os.WriteFile(authPath, []byte(`{"auth_mode":"chatgpt","tokens":{"access_token":"tok"}}`), 0o600))
	ok, _ = s.CheckAuthStatus(ctx)
	require.True(t, ok)

	require.NoError(t, os.WriteFile(authPath, []byte(`{"auth_mode":"chatgpt","tokens":{"access_token":"   "}}`), 0o600))
	ok, _ = s.CheckAuthStatus(ctx)
	require.False(t, ok)

	require.NoError(t, os.WriteFile(authPath, []byte(`not json`), 0o600))
	ok, _ = s.CheckAuthStatus(ctx)
	require.False(t, ok)

	// Legacy api_key migration in api-token mode
	require.NoError(t, os.WriteFile(authPath, []byte(`{"api_key":"sk-legacy"}`), 0o600))
	sAPI := NewOpenaiCodexStrategy(true, nil)
	sAPI.EnsureSettings()
	raw, err := os.ReadFile(authPath)
	require.NoError(t, err)
	var migrated map[string]string
	require.NoError(t, json.Unmarshal(raw, &migrated))
	require.Equal(t, map[string]string{"auth_mode": "apikey", "OPENAI_API_KEY": "sk-legacy"}, migrated)

	// OPENAI_API_KEY in api-token mode
	t.Setenv("OPENAI_API_KEY", "sk-env-key")
	sAPI.EnsureSettings()
	raw, _ = os.ReadFile(authPath)
	require.NoError(t, json.Unmarshal(raw, &migrated))
	require.Equal(t, "sk-env-key", migrated["OPENAI_API_KEY"])

	conn := newMockAuthConn()
	sAPI.ExecuteAuth(conn)
	require.Equal(t, 1, conn.success)

	// ClearCredentials
	s.ClearCredentials()
	_, err = os.Stat(authPath)
	require.True(t, os.IsNotExist(err))

	// Device-code OAuth flow with fake codex login
	_ = os.Unsetenv("OPENAI_API_KEY")
	fakeBin := writeFakeCodexWrapper(t, home)
	t.Setenv("CODEX_BIN", fakeBin)
	t.Setenv("CODEX_FAKE_MODE", "login-wait-stdin")

	oauthConn := newMockAuthConn()
	s.ExecuteAuth(oauthConn)
	// Wait for device code
	select {
	case <-oauthConn.doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for device code")
	}
	oauthConn.mu.Lock()
	require.Equal(t, []string{"ABCD-1234"}, oauthConn.codes)
	require.Contains(t, oauthConn.urls, "https://auth.openai.com/device")
	require.Contains(t, oauthConn.urls, "https://auth.openai.com/device?test=1")
	oauthConn.mu.Unlock()

	s.SubmitAuthCode("confirm-code")
	select {
	case <-oauthConn.doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for auth success")
	}
	oauthConn.mu.Lock()
	require.Equal(t, 1, oauthConn.success)
	oauthConn.mu.Unlock()

	// A sign-in that is started again reports its own result, also over the same browser connection.
	againConn := newMockAuthConn()
	waitForAgain := func(what string) {
		t.Helper()
		select {
		case <-againConn.doneCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for " + what)
		}
	}
	s.ExecuteAuth(againConn)
	waitForAgain("the first device code")
	s.CancelAuth()
	s.ExecuteAuth(againConn)
	waitForAgain("the second device code")
	s.SubmitAuthCode("confirm-code")
	waitForAgain("the result of the second sign-in")
	againConn.mu.Lock()
	require.Equal(t, 1, againConn.success)
	require.Empty(t, againConn.status)
	againConn.mu.Unlock()

	// ExecuteLogout
	require.NoError(t, os.WriteFile(authPath, []byte(`{"token":"t"}`), 0o600))
	logoutConn := &mockLogoutConn{doneCh: make(chan struct{}, 1)}
	s.ExecuteLogout(logoutConn)
	select {
	case <-logoutConn.doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for logout")
	}
	require.Equal(t, 1, logoutConn.success)
	require.Contains(t, logoutConn.output, "Logged out of Codex")
	_, err = os.Stat(authPath)
	require.True(t, os.IsNotExist(err))
}

// --- Exec Fallback Transport tests ---

func TestCodexExecFallbackTransport(t *testing.T) {
	home := setupCodexTestEnv(t)
	fakeBin := writeFakeCodexWrapper(t, home)
	t.Setenv("CODEX_BIN", fakeBin)
	ctx := context.Background()

	argsPath := filepath.Join(home, "codex-args.json")
	envPath := filepath.Join(home, "codex-env.json")
	t.Setenv("CODEX_FAKE_ARGS_PATH", argsPath)
	t.Setenv("CODEX_FAKE_ENV_PATH", envPath)
	t.Setenv("CODEX_FAKE_THREAD_ID", "thread-new")
	t.Setenv("CODEX_HOME", filepath.Join(home, "custom-codex-home"))

	convDir := filepath.Join(home, "new-session-conv")
	dataDir := provider.StaticDataDirProvider{DataDir: convDir}
	s := NewOpenaiCodexStrategy(false, dataDir)

	require.False(t, s.HasNativeSessionSupport())
	require.False(t, s.SupportsStructuredOutput())
	require.False(t, s.SupportsImmediateSteer())
	require.True(t, s.SupportsSteerContent())

	var chunks []string
	err := s.ExecutePromptStreaming(ctx, "- dash prompt", "gpt-5.4", func(c string) { chunks = append(chunks, c) }, nil, "", nil)
	require.NoError(t, err)
	require.Equal(t, []string{"fake response"}, chunks)

	var recordedArgs []string
	rawArgs, err := os.ReadFile(argsPath)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(rawArgs, &recordedArgs))
	require.Equal(t, []string{
		"exec", "-m", "gpt-5.4", "--color", "never",
		"--dangerously-bypass-approvals-and-sandbox", "--json", "--", "- dash prompt",
	}, recordedArgs)

	var recordedEnv map[string]string
	rawEnv, err := os.ReadFile(envPath)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(rawEnv, &recordedEnv))
	require.Equal(t, filepath.Join(home, "custom-codex-home"), recordedEnv["CODEX_HOME"])

	marker, err := os.ReadFile(filepath.Join(convDir, ".codex_session"))
	require.NoError(t, err)
	require.Equal(t, "thread-new", string(marker))
	require.True(t, s.HasNativeSessionSupport())

	// Resume existing session when no new thread ID emitted
	t.Setenv("CODEX_FAKE_EMIT_THREAD", "false")
	err = s.ExecutePromptStreaming(ctx, "continue", "gpt-5.4", func(string) {}, nil, "", nil)
	require.NoError(t, err)
	rawArgs, _ = os.ReadFile(argsPath)
	require.NoError(t, json.Unmarshal(rawArgs, &recordedArgs))
	require.Equal(t, []string{
		"exec", "resume", "-m", "gpt-5.4", "--color", "never",
		"--dangerously-bypass-approvals-and-sandbox", "--json", "thread-new", "--", "continue",
	}, recordedArgs)

	// Missing session clears marker
	t.Setenv("CODEX_FAKE_MODE", "missing-session")
	t.Setenv("CODEX_FAKE_THREAD_ID", "thread-new")
	err = s.ExecutePromptStreaming(ctx, "continue", "gpt-5.4", func(string) {}, nil, "", nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "No conversation found with session ID: thread-new")
	_, statErr := os.Stat(filepath.Join(convDir, ".codex_session"))
	require.True(t, os.IsNotExist(statErr))

	// Empty output on fresh turn fails without writing marker
	t.Setenv("CODEX_FAKE_MODE", "empty")
	err = s.ExecutePromptStreaming(ctx, "hello", "", func(string) {}, nil, "", nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "returned no output")
	_, statErr = os.Stat(filepath.Join(convDir, ".codex_session"))
	require.True(t, os.IsNotExist(statErr))

	// Structured output unsupported in exec mode
	err = s.ExecutePromptStreaming(ctx, "extract", "", func(string) {}, nil, "", &provider.RuntimeOptions{
		ResponseFormat: &types.ResponseFormat{Type: "json_schema", Schema: map[string]any{"type": "object"}},
	})
	var soErr *types.StructuredOutputError
	require.ErrorAs(t, err, &soErr)
	require.Equal(t, types.ErrCodeStructuredOutputUnsupported, soErr.Code)
}

// --- App-Server Protocol tests ---

func TestCodexAppServerListModels(t *testing.T) {
	home := setupCodexTestEnv(t)
	t.Setenv("CODEX_AGENT_TRANSPORT", "app-server")
	fakeBin := writeFakeCodexWrapper(t, home)
	reqPath := filepath.Join(home, "model-reqs.jsonl")
	t.Setenv("CODEX_BIN", fakeBin)
	t.Setenv("CODEX_FAKE_REQUESTS_PATH", reqPath)

	s := NewOpenaiCodexStrategy(false, provider.StaticDataDirProvider{DataDir: filepath.Join(home, "models-conv")})
	models, err := s.ListModels(context.Background())
	require.NoError(t, err)
	require.Equal(t, []string{"gpt-6.1-sol", "gpt-6-luna"}, models)

	reqs := readJSONL(t, reqPath)
	require.Len(t, reqs, 4)
	require.Equal(t, "initialize", reqs[0]["method"])
	require.Equal(t, "initialized", reqs[1]["method"])
	require.Equal(t, "model/list", reqs[2]["method"])
	require.Nil(t, reqs[2]["params"].(map[string]any)["cursor"])
	require.Equal(t, "page-2", reqs[3]["params"].(map[string]any)["cursor"])

	// Error case
	t.Setenv("CODEX_FAKE_MODE", "model-error")
	_, err = s.ListModels(context.Background())
	require.ErrorContains(t, err, "catalog unavailable")

	// Repeated cursor case
	t.Setenv("CODEX_FAKE_MODE", "model-loop")
	_, err = s.ListModels(context.Background())
	require.ErrorContains(t, err, "repeated a cursor")
}

func TestFailedCodexTurnReportsUsageWithoutClaimingHealthyCredentials(t *testing.T) {
	home := setupCodexTestEnv(t)
	t.Setenv("CODEX_AGENT_TRANSPORT", "app-server")
	t.Setenv("CODEX_BIN", writeFakeCodexWrapper(t, home))
	t.Setenv("CODEX_FAKE_MODE", "failed-with-usage")
	s := NewOpenaiCodexStrategy(false, provider.StaticDataDirProvider{DataDir: home})
	var snapshots []types.ProviderUsageSnapshot
	err := s.ExecutePromptStreaming(context.Background(), "hello", "gpt-5.4", func(string) {}, &provider.StreamingCallbacks{
		OnProviderUsage: func(snap types.ProviderUsageSnapshot) { snapshots = append(snapshots, snap) },
	}, "", nil)
	require.Error(t, err)
	require.Len(t, snapshots, 1)
	require.NotNil(t, snapshots[0].SessionUsage)
	require.Equal(t, int64(3), snapshots[0].SessionUsage.InputTokens)
	require.Equal(t, "auth_required", snapshots[0].Status)
}

func TestCodexAppServerTurnEffortInteractiveForkCompact(t *testing.T) {
	home := setupCodexTestEnv(t)
	t.Setenv("CODEX_AGENT_TRANSPORT", "app-server")
	fakeBin := writeFakeCodexWrapper(t, home)
	reqPath := filepath.Join(home, "app-reqs.jsonl")
	t.Setenv("CODEX_BIN", fakeBin)
	t.Setenv("CODEX_FAKE_REQUESTS_PATH", reqPath)
	t.Setenv("CODEX_FAKE_THREAD_ID", "thread-app-new")
	t.Setenv("CODEX_FAKE_MESSAGE", "from app server")
	ctx := context.Background()

	defaultDir := filepath.Join(home, "default-data")
	convDir := filepath.Join(home, "conversations", "app-new")
	s := NewOpenaiCodexStrategy(false, provider.StaticDataDirProvider{
		DataDir:        convDir,
		DefaultDataDir: defaultDir,
		ConversationID: "app-new",
	})

	require.True(t, s.SupportsStructuredOutput())
	require.True(t, s.SupportsImmediateSteer())

	var chunks []string
	var usages []types.TokenUsage
	var snapshots []types.ProviderUsageSnapshot
	err := s.ExecutePromptStreaming(ctx, "hello", "gpt-5.4", func(c string) { chunks = append(chunks, c) }, &provider.StreamingCallbacks{
		OnUsage:         func(u types.TokenUsage) { usages = append(usages, u) },
		OnProviderUsage: func(snap types.ProviderUsageSnapshot) { snapshots = append(snapshots, snap) },
	}, "", &provider.RuntimeOptions{Effort: "ultra"})
	require.NoError(t, err)
	require.Equal(t, []string{"from app server"}, chunks)
	require.Equal(t, []types.TokenUsage{{InputTokens: 3, OutputTokens: 4}}, usages)
	require.Len(t, snapshots, 2)
	require.Equal(t, "subscription", snapshots[0].Kind)
	require.Equal(t, "seven_day", snapshots[0].Windows[0].ID)
	require.Equal(t, float64(81), snapshots[0].Windows[0].UsedPercent)
	require.NotNil(t, snapshots[1].SessionUsage)
	require.Equal(t, int64(3), snapshots[1].SessionUsage.InputTokens)
	require.Equal(t, int64(4), snapshots[1].SessionUsage.OutputTokens)

	marker, err := os.ReadFile(filepath.Join(convDir, ".codex_session"))
	require.NoError(t, err)
	require.Equal(t, "thread-app-new", string(marker))
	require.True(t, s.SessionReady())

	reqs := readJSONL(t, reqPath)
	var turnStartParams map[string]any
	for _, r := range reqs {
		if r["method"] == "turn/start" {
			turnStartParams = r["params"].(map[string]any)
		}
	}
	require.Equal(t, filepath.Join(defaultDir, "codex_workspace"), turnStartParams["cwd"])
	require.Equal(t, "ultra", turnStartParams["effort"])

	// Interactive questions + elicitation + tool progress + plan + fork + compact
	reqPath2 := filepath.Join(home, "interactive-reqs.jsonl")
	t.Setenv("CODEX_FAKE_REQUESTS_PATH", reqPath2)
	t.Setenv("CODEX_FAKE_MODE", "interactive")

	var plans []any
	var tools []provider.ToolProgressUpdate
	err = s.ExecutePromptStreaming(ctx, "hello", "gpt-5.4", func(string) {}, &provider.StreamingCallbacks{
		OnPlan:         func(p any) { plans = append(plans, p) },
		OnToolProgress: func(tp provider.ToolProgressUpdate) { tools = append(tools, tp) },
		AskQuestions: func(_ context.Context, qs []types.FormQuestion) ([][]string, error) {
			if qs[0].ID == "db" {
				return [][]string{{"SQLite"}}, nil
			}
			return [][]string{{"Warsaw"}}, nil
		},
	}, "", nil)
	require.NoError(t, err)

	require.Len(t, plans, 1)
	require.Len(t, tools, 5)
	require.Equal(t, "running", tools[0].Status)
	require.Equal(t, "failed", tools[1].Status)
	require.NotNil(t, tools[1].ExitCode)
	require.Equal(t, 1, *tools[1].ExitCode)
	require.Equal(t, "+test", tools[2].Diff)
	require.Equal(t, "example", tools[3].Query)
	require.Equal(t, "collabAgentToolCall", tools[4].Name)
	require.Equal(t, "small", tools[4].Model)
	toolsJSON, _ := json.Marshal(tools)
	require.NotContains(t, string(toolsJSON), "private")

	forkedID, err := s.ForkSession(ctx, "gpt-5.4")
	require.NoError(t, err)
	require.Equal(t, "forked-thread", forkedID)

	require.NoError(t, s.CompactSession(ctx, "gpt-5.4"))

	reqs2 := readJSONL(t, reqPath2)
	var sawInputReply, sawFormReply, sawFork, sawCompact bool
	for _, r := range reqs2 {
		if r["id"] == "input" {
			res := r["result"].(map[string]any)
			ans := res["answers"].(map[string]any)["db"].(map[string]any)["answers"].([]any)
			require.Equal(t, []any{"SQLite"}, ans)
			sawInputReply = true
		}
		if r["id"] == "form" {
			res := r["result"].(map[string]any)
			require.Equal(t, "accept", res["action"])
			require.Equal(t, "Warsaw", res["content"].(map[string]any)["city"])
			_, hasMeta := res["_meta"]
			require.True(t, hasMeta)
			sawFormReply = true
		}
		if r["method"] == "thread/fork" {
			require.Equal(t, "never", r["params"].(map[string]any)["approvalPolicy"])
			sawFork = true
		}
		if r["method"] == "thread/compact/start" {
			require.Equal(t, "thread-app-new", r["params"].(map[string]any)["threadId"])
			sawCompact = true
		}
	}
	require.True(t, sawInputReply)
	require.True(t, sawFormReply)
	require.True(t, sawFork)
	require.True(t, sawCompact)

	// Headless interactive turn (no AskQuestions callback)
	reqPath3 := filepath.Join(home, "headless-reqs.jsonl")
	t.Setenv("CODEX_FAKE_REQUESTS_PATH", reqPath3)
	err = s.ExecutePromptStreaming(ctx, "hello", "gpt-5.4", func(string) {}, nil, "", nil)
	require.NoError(t, err)
	reqs3 := readJSONL(t, reqPath3)
	var sawEmptyAnswers, sawCancelForm bool
	for _, r := range reqs3 {
		if r["id"] == "input" {
			res := r["result"].(map[string]any)
			require.Empty(t, res["answers"].(map[string]any))
			sawEmptyAnswers = true
		}
		if r["id"] == "form" {
			res := r["result"].(map[string]any)
			require.Equal(t, "cancel", res["action"])
			require.Nil(t, res["content"])
			sawCancelForm = true
		}
	}
	require.True(t, sawEmptyAnswers)
	require.True(t, sawCancelForm)
}

func TestCodexAppServerStructuredOutputWriterRetryAndSteer(t *testing.T) {
	home := setupCodexTestEnv(t)
	t.Setenv("CODEX_AGENT_TRANSPORT", "app-server")
	fakeBin := writeFakeCodexWrapper(t, home)
	reqPath := filepath.Join(home, "structured.jsonl")
	t.Setenv("CODEX_BIN", fakeBin)
	t.Setenv("CODEX_FAKE_REQUESTS_PATH", reqPath)
	t.Setenv("CODEX_FAKE_MESSAGE", `{"answer":"ok"}`)
	ctx := context.Background()

	convDir := filepath.Join(home, "structured")
	s := NewOpenaiCodexStrategy(false, provider.StaticDataDirProvider{DataDir: convDir})
	rf := &types.ResponseFormat{Type: "json_schema", Schema: map[string]any{"type": "object"}}

	var gotOutput any
	err := s.ExecutePromptStreaming(ctx, "extract", "", func(string) {}, &provider.StreamingCallbacks{
		OnStructuredOutput: func(v any) { gotOutput = v },
	}, "", &provider.RuntimeOptions{ResponseFormat: rf})
	require.NoError(t, err)
	require.Equal(t, map[string]any{"answer": "ok"}, gotOutput)

	// Invalid JSON output
	t.Setenv("CODEX_FAKE_MESSAGE", "not JSON")
	err = s.ExecutePromptStreaming(ctx, "extract", "", func(string) {}, nil, "", &provider.RuntimeOptions{ResponseFormat: rf})
	require.ErrorContains(t, err, "valid final JSON")

	// Unknown / missing terminal status
	for _, mode := range []string{"unknown-terminal", "missing-terminal"} {
		t.Setenv("CODEX_FAKE_MODE", mode)
		t.Setenv("CODEX_FAKE_MESSAGE", "partial result")
		badDir := filepath.Join(home, mode)
		sb := NewOpenaiCodexStrategy(false, provider.StaticDataDirProvider{DataDir: badDir})
		var chunks []string
		err := sb.ExecutePromptStreaming(ctx, "hello", "gpt-5.4", func(c string) { chunks = append(chunks, c) }, nil, "", nil)
		require.ErrorContains(t, err, "unrecognized terminal status")
		require.Contains(t, strings.Join(chunks, ""), "partial result")
		_, statErr := os.Stat(filepath.Join(badDir, ".codex_session"))
		require.True(t, os.IsNotExist(statErr))
	}

	// Writer-busy resume retry
	writerDir := filepath.Join(home, "writer")
	require.NoError(t, os.MkdirAll(writerDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(writerDir, ".codex_session"), []byte("existing-writer"), 0o600))
	writerReqs := filepath.Join(home, "writer-reqs.jsonl")
	t.Setenv("CODEX_FAKE_REQUESTS_PATH", writerReqs)
	t.Setenv("CODEX_FAKE_MODE", "writer-busy")
	t.Setenv("CODEX_FAKE_MESSAGE", "resumed ok")
	sw := NewOpenaiCodexStrategy(false, provider.StaticDataDirProvider{DataDir: writerDir})
	require.NoError(t, sw.ExecutePromptStreaming(ctx, "continue", "gpt-5.4", func(string) {}, nil, "", &provider.RuntimeOptions{Effort: "auto"}))
	wReqs := readJSONL(t, writerReqs)
	resumeCount, startCount, turnStartCount := 0, 0, 0
	for _, r := range wReqs {
		switch r["method"] {
		case "thread/resume":
			resumeCount++
		case "thread/start":
			startCount++
		case "turn/start":
			turnStartCount++
			require.Nil(t, r["params"].(map[string]any)["effort"])
		}
	}
	require.Equal(t, 2, resumeCount)
	require.Equal(t, 0, startCount)
	require.Equal(t, 1, turnStartCount)

	// Live in-flight turn/steer
	steerReqs := filepath.Join(home, "steer-reqs.jsonl")
	t.Setenv("CODEX_FAKE_REQUESTS_PATH", steerReqs)
	t.Setenv("CODEX_FAKE_MODE", "complete-on-steer")
	t.Setenv("CODEX_FAKE_THREAD_ID", "thread-app")
	t.Setenv("CODEX_FAKE_TURN_ID", "turn-app")
	ss := NewOpenaiCodexStrategy(false, provider.StaticDataDirProvider{DataDir: filepath.Join(home, "steer")})
	gotDelta := make(chan struct{}, 1)
	turnErrCh := make(chan error, 1)
	go func() {
		turnErrCh <- ss.ExecutePromptStreaming(ctx, "hello", "gpt-5.4", func(string) {
			select {
			case gotDelta <- struct{}{}:
			default:
			}
		}, nil, "", nil)
	}()
	select {
	case <-gotDelta:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for assistant delta")
	}
	res, err := ss.SteerAgent(ctx, "adjust course", true, false)
	require.NoError(t, err)
	require.Equal(t, provider.SteerHandled, res)
	require.NoError(t, <-turnErrCh)

	sReqs := readJSONL(t, steerReqs)
	var sawSteer bool
	for _, r := range sReqs {
		if r["method"] == "turn/steer" {
			p := r["params"].(map[string]any)
			require.Equal(t, "thread-app", p["threadId"])
			require.Equal(t, "turn-app", p["expectedTurnId"])
			sawSteer = true
		}
	}
	require.True(t, sawSteer)

	// Interrupt in-flight turn
	t.Setenv("CODEX_FAKE_MODE", "wait-for-interrupt")
	si := NewOpenaiCodexStrategy(false, provider.StaticDataDirProvider{DataDir: filepath.Join(home, "interrupt")})
	gotDelta2 := make(chan struct{}, 1)
	intErrCh := make(chan error, 1)
	go func() {
		intErrCh <- si.ExecutePromptStreaming(ctx, "hello", "gpt-5.4", func(string) {
			select {
			case gotDelta2 <- struct{}{}:
			default:
			}
		}, nil, "", nil)
	}()
	select {
	case <-gotDelta2:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for delta before interrupt")
	}
	si.InterruptAgent()
	intErr := <-intErrCh
	require.True(t, provider.IsInterrupted(intErr), "expected ErrInterrupted, got %v", intErr)
}

type fakeRPCErrorClient struct {
	err error
}

func (f fakeRPCErrorClient) Request(context.Context, string, any, ...time.Duration) (json.RawMessage, error) {
	return nil, f.err
}
func (f fakeRPCErrorClient) Notify(string, any) error { return nil }
func (f fakeRPCErrorClient) OnNotification(func(provider.JSONLineRPCMessage)) func() {
	return func() {}
}
func (f fakeRPCErrorClient) OnClose(func(error)) func() { return func() {} }
func (f fakeRPCErrorClient) Close(...syscall.Signal)    {}

// fakeExitingRPCClient accepts a turn and exits before it answers the request.
type fakeExitingRPCClient struct {
	fakeRPCErrorClient
	exit func(error)
}

func (f *fakeExitingRPCClient) OnClose(fn func(error)) func() {
	f.exit = fn
	return func() {}
}

func (f *fakeExitingRPCClient) Request(context.Context, string, any, ...time.Duration) (json.RawMessage, error) {
	if f.exit != nil {
		f.exit(errors.New("app-server exited with code 0"))
	}
	return json.RawMessage(`{"turn":{"id":"turn-1"}}`), nil
}

func TestCodexTurnEndsWhenTheAppServerExitsRightAfterItsStart(t *testing.T) {
	run := func(s *OpenaiCodexStrategy) error {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return s.runAppServerTurn(ctx, &fakeExitingRPCClient{}, "thread-1", "hi", "", func(string) {}, nil, nil)
	}
	require.EqualError(t, run(NewOpenaiCodexStrategy(false, nil)), "app-server exited with code 0")

	// The turn was completed before the exit.
	done := NewOpenaiCodexStrategy(false, nil)
	done.pendingAppServerNotifications = []provider.JSONLineRPCMessage{{
		Method: "turn/completed",
		Params: json.RawMessage(`{"threadId":"thread-1","turn":{"id":"turn-1","status":"interrupted"}}`),
	}}
	require.True(t, provider.IsInterrupted(run(done)))
}

func TestCodexSteerReportUnknownDiscrimination(t *testing.T) {
	ctx := context.Background()
	s := NewOpenaiCodexStrategy(false, nil)
	s.activeAppServerThreadID = "thread"
	s.activeAppServerTurnID = "turn"

	// Timeout -> SteerOutcomeUnknown
	s.appServer = fakeRPCErrorClient{err: errors.New("Timed out waiting for app-server response to turn/steer")}
	res, err := s.SteerAgent(ctx, "keep this unique", false, true)
	require.NoError(t, err)
	require.Equal(t, provider.SteerOutcomeUnknown, res)

	// Protocol-level Invalid Params (-32602) -> SteerQueued
	s.appServer = fakeRPCErrorClient{err: &provider.JSONLineRPCResponseError{
		Msg:      "Invalid params",
		Response: json.RawMessage(`{"code":-32602,"message":"Invalid params"}`),
	}}
	res, err = s.SteerAgent(ctx, "rejected before dispatch", false, true)
	require.NoError(t, err)
	require.Equal(t, provider.SteerQueued, res)
}

// --- Rate Limits, Rollout Reader & RefreshProviderUsage tests ---

func TestCodexRateLimitsKeepDistinctDurations(t *testing.T) {
	for _, tt := range []struct {
		short, standard            int64
		shortID, label, standardID string
	}{
		{60, 300, "window_60m", "1h", "five_hour"},
		{1200, 1440, "window_1200m", "20h", "daily"},
		{9000, 10080, "window_9000m", "150h", "seven_day"},
	} {
		t.Run(tt.shortID, func(t *testing.T) {
			snap := CodexRateLimits(map[string]any{
				"primary":   map[string]any{"windowDurationMins": tt.short, "usedPercent": 21},
				"secondary": map[string]any{"window_minutes": tt.standard, "used_percent": 14},
			})
			require.Len(t, snap.Windows, 2)
			require.Equal(t, tt.shortID, snap.Windows[0].ID)
			require.Equal(t, tt.label, snap.Windows[0].Label)
			require.Equal(t, tt.short*60, snap.Windows[0].WindowSeconds)
			require.Equal(t, tt.standardID, snap.Windows[1].ID)
			require.Equal(t, tt.standard*60, snap.Windows[1].WindowSeconds)
			require.Equal(t, tt.shortID, *snap.PrimaryWindowID)
		})
	}
}

func TestCodexRateLimitsRolloutAndRefresh(t *testing.T) {
	const future int64 = 2_000_000_000
	const resetISO = "2033-05-18T03:33:20.000Z"

	snap1 := CodexRateLimits(map[string]any{
		"primary":   map[string]any{"window_minutes": 10080, "used_percent": 86, "resets_at": future},
		"secondary": nil,
		"plan_type": "self_serve_business_prolite",
		"credits":   map[string]any{"has_credits": true, "balance": "3.50"},
	})
	require.NotNil(t, snap1.PlanLabel)
	require.Equal(t, "ChatGPT Business Pro Lite", *snap1.PlanLabel)
	require.Len(t, snap1.Windows, 1)
	require.Equal(t, "seven_day", snap1.Windows[0].ID)
	require.Equal(t, int64(604800), snap1.Windows[0].WindowSeconds)
	require.Equal(t, float64(86), snap1.Windows[0].UsedPercent)
	require.NotNil(t, snap1.Windows[0].ResetsAt)
	require.Equal(t, resetISO, *snap1.Windows[0].ResetsAt)
	require.NotNil(t, snap1.Balance)
	require.Equal(t, "USD", snap1.Balance.Currency)
	require.InDelta(t, 3.5, *snap1.Balance.Remaining, 1e-9)

	snap2 := CodexRateLimits(map[string]any{
		"rateLimits": map[string]any{
			"primary":   map[string]any{"windowDurationMins": 1440, "usedPercent": 77},
			"secondary": map[string]any{"windowDurationMins": 720, "usedPercent": 18},
			"credits":   map[string]any{"unlimited": true},
		},
	})
	require.Len(t, snap2.Windows, 2)
	require.Equal(t, "daily", snap2.Windows[0].ID)
	require.Equal(t, "24h", snap2.Windows[0].Label)
	require.Equal(t, "window_720m", snap2.Windows[1].ID)
	require.Equal(t, "12h", snap2.Windows[1].Label)
	require.True(t, snap2.Balance.Unlimited)
	require.Nil(t, snap2.Balance.Remaining)

	// Window rollover & clamping at exact boundary
	nowMs := future * 1000
	snap3 := codexRateLimitsAt(map[string]any{
		"rateLimitsByLimitId": map[string]any{
			"codex": map[string]any{
				"primary":   map[string]any{"windowDurationMins": 300, "usedPercent": 95, "resetsAt": future - 1},
				"secondary": map[string]any{"windowDurationMins": 10080, "usedPercent": 101, "resetsAt": future + 1},
			},
		},
	}, nil, nowMs)
	require.Equal(t, "exhausted", snap3.Status)
	require.Equal(t, "seven_day", *snap3.PrimaryWindowID)
	require.Equal(t, float64(0), snap3.Windows[0].UsedPercent)
	require.Equal(t, float64(100), snap3.Windows[0].RemainingPercent)
	require.Nil(t, snap3.Windows[0].ResetsAt)
	require.Equal(t, float64(100), snap3.Windows[1].UsedPercent)
	require.Equal(t, "rejected", snap3.Windows[1].Status)

	// Rollout tail reader & notBeforeMs baseline
	home := setupCodexTestEnv(t)
	codexHome := filepath.Join(home, "codex-rollout-home")
	t.Setenv("CODEX_HOME", codexHome)
	writeRollout := func(thread, ts string, used int, mtime time.Time) string {
		dir := filepath.Join(codexHome, "sessions", "2026", "12", "09")
		require.NoError(t, os.MkdirAll(dir, 0o755))
		p := filepath.Join(dir, "rollout-2026-12-09-"+thread+".jsonl")
		rec, _ := json.Marshal(map[string]any{
			"timestamp": ts,
			"type":      "event_msg",
			"payload": map[string]any{
				"type": "token_count",
				"rate_limits": map[string]any{
					"primary": map[string]any{"window_minutes": 10080, "used_percent": used},
				},
				"info": map[string]any{
					"total_token_usage": map[string]any{"input_tokens": 70, "output_tokens": 11, "cached_input_tokens": 42},
					"last_token_usage":  map[string]any{"input_tokens": 7, "output_tokens": 2, "cached_input_tokens": 4},
				},
			},
		})
		require.NoError(t, os.WriteFile(p, append(rec, []byte("\n{\"incomplete\"")...), 0o600))
		require.NoError(t, os.Chtimes(p, mtime, mtime))
		return p
	}
	writeRollout("older", "2026-12-09T14:00:00Z", 20, time.Unix(10, 0))
	writeRollout("newer", "2026-12-09T15:00:00Z", 83, time.Unix(20, 0))

	r := ReadCodexRollout(codexHome, 0)
	require.NotNil(t, r.Limits)
	require.Equal(t, float64(83), r.Limits.Windows[0].UsedPercent)
	require.Equal(t, int64(70), r.Total.InputTokens)
	require.Equal(t, int64(42), r.Total.CachedInputTokens)

	rOlder := ReadCodexRollout(codexHome, 0, "older")
	require.NotNil(t, rOlder.Limits)
	require.Equal(t, float64(20), rOlder.Limits.Windows[0].UsedPercent)

	cutoff, _ := time.Parse(time.RFC3339, "2026-12-09T16:00:00Z")
	rAfter := ReadCodexRollout(codexHome, cutoff.UnixMilli())
	require.Nil(t, rAfter.Limits)
	require.Nil(t, rAfter.Total)
	require.NotNil(t, rAfter.Baseline)
	require.Equal(t, int64(70), rAfter.Baseline.InputTokens)

	// RefreshProviderUsage via live app-server RPC
	fakeBin := writeFakeCodexWrapper(t, home)
	reqPath := filepath.Join(home, "usage-reqs.jsonl")
	t.Setenv("CODEX_BIN", fakeBin)
	t.Setenv("CODEX_FAKE_REQUESTS_PATH", reqPath)

	s := NewOpenaiCodexStrategy(false, nil)
	ctx := context.Background()
	refreshed, err := s.RefreshProviderUsage(ctx, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, refreshed.PlanLabel)
	require.Equal(t, "ChatGPT Business Pro Lite", *refreshed.PlanLabel)
	require.Len(t, refreshed.Windows, 1)
	require.Equal(t, float64(32), refreshed.Windows[0].UsedPercent)

	// Fallback to rollout when binary missing
	t.Setenv("CODEX_BIN", filepath.Join(home, "missing-codex"))
	writeRollout("offline", time.Now().UTC().Format(time.RFC3339), 91, time.Now().Add(time.Minute))
	offlineSnap, err := s.RefreshProviderUsage(ctx, nil, nil)
	require.NoError(t, err)
	require.Len(t, offlineSnap.Windows, 1)
	require.Equal(t, float64(91), offlineSnap.Windows[0].UsedPercent)
	require.NotNil(t, offlineSnap.SessionUsage)
	require.Equal(t, int64(70), offlineSnap.SessionUsage.InputTokens)

	// Raw OPENAI_API_KEY skips app-server and returns api_key_usage
	t.Setenv("OPENAI_API_KEY", "sk-fixture")
	apiSnap, err := s.RefreshProviderUsage(ctx, nil, nil)
	require.NoError(t, err)
	require.Equal(t, "api_key_usage", apiSnap.Kind)
	require.Empty(t, apiSnap.Windows)
	require.Nil(t, apiSnap.Balance)

	// account: null + requiresOpenaiAuth: true -> auth_required
	_ = os.Unsetenv("OPENAI_API_KEY")
	t.Setenv("CODEX_BIN", fakeBin)
	t.Setenv("CODEX_FAKE_MODE", "account-unauth")
	unauthSnap, err := s.RefreshProviderUsage(ctx, nil, nil)
	require.NoError(t, err)
	require.Equal(t, "oauth", unauthSnap.AuthMode)
	require.Equal(t, "auth_required", unauthSnap.Status)
}

func TestCodexSequentialTurnsSubagentRoleArgsAndTransportSwitches(t *testing.T) {
	home := setupCodexTestEnv(t)
	fakeBin := writeFakeCodexWrapper(t, home)
	reqPath := filepath.Join(home, "seq-reqs.jsonl")
	argsPath := filepath.Join(home, "seq-args.json")
	t.Setenv("CODEX_BIN", fakeBin)
	t.Setenv("CODEX_FAKE_REQUESTS_PATH", reqPath)
	t.Setenv("CODEX_FAKE_ARGS_PATH", argsPath)
	t.Setenv("CODEX_AGENT_TRANSPORT", "")
	t.Setenv("CODEX_TRANSPORT", "exec")
	require.False(t, useAppServerTransport())

	t.Setenv("CODEX_TRANSPORT", "")
	t.Setenv("CODEX_USE_APP_SERVER", "false")
	require.False(t, useAppServerTransport())

	t.Setenv("CODEX_USE_APP_SERVER", "")
	require.True(t, useAppServerTransport())

	t.Setenv("SUBAGENT_MODELS", `{"researcher":"gpt-5.4-mini"}`)
	defer provider.CleanupCodexRoleArgsDir()

	convDir := filepath.Join(home, "seq-conv")
	s := NewOpenaiCodexStrategy(false, provider.StaticDataDirProvider{
		DataDir:        convDir,
		DefaultDataDir: filepath.Join(home, "default-data"),
		ConversationID: "seq",
	})
	ctx := context.Background()

	var chunks []string
	t.Setenv("CODEX_FAKE_MESSAGE", "first app response")
	require.NoError(t, s.ExecutePromptStreaming(ctx, "first turn", "gpt-5.4", func(c string) { chunks = append(chunks, c) }, nil, "", nil))

	var spawnedArgs []string
	rawArgs, err := os.ReadFile(argsPath)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(rawArgs, &spawnedArgs))
	require.Contains(t, spawnedArgs, "-c")
	foundRoleArg := false
	for _, a := range spawnedArgs {
		if strings.HasPrefix(a, "agents.researcher.config_file=") {
			foundRoleArg = true
		}
	}
	require.True(t, foundRoleArg, "expected codexRoleArgs in app-server args: %v", spawnedArgs)

	t.Setenv("CODEX_FAKE_MESSAGE", "second app response")
	require.NoError(t, s.ExecutePromptStreaming(ctx, "second turn", "gpt-5.4", func(c string) { chunks = append(chunks, c) }, nil, "", nil))
	require.Equal(t, []string{"first app response", "second app response"}, chunks)

	reqs := readJSONL(t, reqPath)
	starts, resumes, turns := 0, 0, 0
	for _, r := range reqs {
		switch r["method"] {
		case "thread/start":
			starts++
		case "thread/resume":
			resumes++
		case "turn/start":
			turns++
		}
	}
	require.Equal(t, 1, starts)
	require.Equal(t, 1, resumes)
	require.Equal(t, 2, turns)
}

type cancellingDeviceConnection struct {
	*mockAuthConn
	cancel func()
}

func (c *cancellingDeviceConnection) SendAuthURLGenerated(string) {
	c.cancel()
}

func TestCodexAuthCancellationBeforeDeviceProcessStartup(t *testing.T) {
	home := setupCodexTestEnv(t)
	t.Setenv("CODEX_BIN", writeFakeCodexWrapper(t, home))
	t.Setenv("CODEX_FAKE_MODE", "login-wait-stdin")
	s := NewOpenaiCodexStrategy(false, nil)
	defer s.CancelAuth()
	s.ExecuteAuth(&cancellingDeviceConnection{newMockAuthConn(), s.CancelAuth})
	s.mu.Lock()
	defer s.mu.Unlock()
	require.Nil(t, s.authStdin)
	require.Nil(t, s.currentConnection)
}
