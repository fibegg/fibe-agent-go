package claude

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/provider"
	"github.com/fibegg/fibe-agent-go/internal/types"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type fakeClaudeCallLog struct {
	Args              []string         `json:"args"`
	Env               map[string]string `json:"env"`
	InitRequest       map[string]any   `json:"initRequest"`
	UserMessages      []map[string]any `json:"userMessages"`
	ControlResponses  []map[string]any `json:"controlResponses"`
	InterruptReceived bool             `json:"interruptReceived"`
}

func TestFakeClaudeCLI(t *testing.T) {
	if os.Getenv("FIBE_TEST_FAKE_CLAUDE") != "1" {
		return
	}

	// Extract args after "--".
	var cliArgs []string
	for i, arg := range os.Args {
		if arg == "--" {
			cliArgs = os.Args[i+1:]
			break
		}
	}

	logDir := os.Getenv("FIBE_FAKE_CLAUDE_LOG_DIR")
	mode := os.Getenv("FIBE_FAKE_CLAUDE_MODE")

	var logPath string
	if logDir != "" {
		_ = os.MkdirAll(logDir, 0o755)
		// Atomically pick a unique call-XX.json filename.
		for idx := 0; idx < 1000; idx++ {
			candidate := filepath.Join(logDir, fmt.Sprintf("call-%02d.json", idx))
			f, oErr := os.OpenFile(candidate, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if oErr == nil {
				_ = f.Close()
				logPath = candidate
				break
			}
		}
	}
	saveLog := func(entry fakeClaudeCallLog) {
		if logPath == "" {
			return
		}
		b, _ := json.MarshalIndent(entry, "", "  ")
		tmpPath := logPath + ".tmp"
		if wErr := os.WriteFile(tmpPath, b, 0o600); wErr == nil {
			_ = os.Rename(tmpPath, logPath)
		}
	}

	envSnap := map[string]string{
		"HOME":                              os.Getenv("HOME"),
		"CONVERSATION_ID":                   os.Getenv("CONVERSATION_ID"),
		"CLAUDE_AGENT_SDK_CLIENT_APP":       os.Getenv("CLAUDE_AGENT_SDK_CLIENT_APP"),
		"CLAUDE_CODE_ENTRYPOINT":            os.Getenv("CLAUDE_CODE_ENTRYPOINT"),
		"CLAUDE_AGENT_SDK_VERSION":          os.Getenv("CLAUDE_AGENT_SDK_VERSION"),
		"CLAUDE_CODE_SDK_READS_SESSION_STATE": os.Getenv("CLAUDE_CODE_SDK_READS_SESSION_STATE"),
		"ANTHROPIC_API_KEY":                 os.Getenv("ANTHROPIC_API_KEY"),
		"CLAUDE_CODE_OAUTH_TOKEN":           os.Getenv("CLAUDE_CODE_OAUTH_TOKEN"),
		"NODE_OPTIONS":                      os.Getenv("NODE_OPTIONS"),
		"DEBUG":                             os.Getenv("DEBUG"),
		"BUN_ENABLE_CRASH_REPORTING":        os.Getenv("BUN_ENABLE_CRASH_REPORTING"),
	}
	callLog := fakeClaudeCallLog{Args: cliArgs, Env: envSnap}

	// Subcommands: auth status / auth logout.
	if len(cliArgs) >= 2 && cliArgs[0] == "auth" && cliArgs[1] == "status" {
		saveLog(callLog)
		if os.Getenv("FIBE_FAKE_AUTH_LOGGED_IN") == "0" {
			fmt.Print("\x1b[31m{\"loggedIn\":false}\x1b[0m\r\n")
			os.Exit(0)
		}
		fmt.Print("\x1b[32m{\"loggedIn\":true,\"authMethod\":\"claude.ai\",\"subscriptionType\":\"max\"}\x1b[0m\r\n")
		os.Exit(0)
	}
	if len(cliArgs) >= 2 && cliArgs[0] == "auth" && cliArgs[1] == "logout" {
		saveLog(callLog)
		fmt.Print("Logged out successfully\n")
		os.Exit(0)
	}

	// Simulate older Claude CLI rejecting --await-initialize.
	if mode == "reject_await_init" && slices.Contains(cliArgs, "--await-initialize") {
		saveLog(callLog)
		fmt.Fprint(os.Stderr, "error: unknown option '--await-initialize'\n")
		os.Exit(1)
	}

	// Like the real CLI, "sessions_on_disk" keeps every session it started and starts no second one with the same ID.
	sessionFile := func(id string) string { return filepath.Join(logDir, "session-"+id) }
	if mode == "sessions_on_disk" {
		for _, arg := range cliArgs {
			id, found := strings.CutPrefix(arg, "--session-id=")
			if !found {
				continue
			}
			if _, statErr := os.Stat(sessionFile(id)); statErr == nil {
				saveLog(callLog)
				fmt.Fprintf(os.Stderr, "Error: Session ID %s is already in use.\n", id)
				os.Exit(1)
			}
		}
	}

	reader := bufio.NewReaderSize(os.Stdin, 4096)
	writeLine := func(v any) {
		b, _ := json.Marshal(v)
		fmt.Println(string(b))
	}
	readLine := func() (map[string]any, error) {
		line, err := reader.ReadBytes('\n')
		if len(line) == 0 && err != nil {
			return nil, err
		}
		var m map[string]any
		if uErr := json.Unmarshal(line, &m); uErr != nil {
			return nil, uErr
		}
		return m, nil
	}

	// Step 1: Expect initialize control_request.
	initEnv, err := readLine()
	if err != nil {
		saveLog(callLog)
		os.Exit(1)
	}
	initReqID, _ := initEnv["request_id"].(string)
	initReq, _ := initEnv["request"].(map[string]any)
	callLog.InitRequest = initReq

	initResp := map[string]any{
		"models": []map[string]string{
			{"value": "sonnet"},
			{"value": "opus"},
			{"value": "sonnet"},
			{"value": ""},
		},
		"mcp_servers_applied": true,
	}
	if mode == "old_cli_no_mcp_applied" {
		delete(initResp, "mcp_servers_applied")
		initResp["claude_code_version"] = "2.1.100"
	}
	saveLog(callLog)
	if mode == "slow_start" {
		time.Sleep(500 * time.Millisecond)
	}
	writeLine(map[string]any{
		"type": "control_response",
		"response": map[string]any{
			"subtype":    "success",
			"request_id": initReqID,
			"response":   initResp,
		},
	})

	// Step 2: Wait for user prompt (or EOF for listModels).
	userMsg, err := readLine()
	if err != nil {
		saveLog(callLog)
		os.Exit(0)
	}
	callLog.UserMessages = append(callLog.UserMessages, userMsg)
	rawUserBytes, _ := json.Marshal(userMsg)
	promptText := string(rawUserBytes)

	resumeID := ""
	for _, a := range cliArgs {
		if strings.HasPrefix(a, "--resume=") {
			resumeID = strings.TrimPrefix(a, "--resume=")
		}
	}

	switch mode {
	case "hang":
		saveLog(callLog)
		time.Sleep(30 * time.Second)
		os.Exit(0)

	case "resume_fail_once":
		if resumeID != "" && logDir != "" {
			marker := filepath.Join(logDir, "failed_once")
			if _, statErr := os.Stat(marker); os.IsNotExist(statErr) {
				_ = os.WriteFile(marker, []byte("1"), 0o600)
				saveLog(callLog)
				writeLine(map[string]any{
					"type":       "result",
					"session_id": resumeID,
					"subtype":    "error",
					"is_error":   true,
					"errors":     []string{"No conversation found with session ID: " + resumeID},
				})
				os.Exit(0)
			}
		}
		saveLog(callLog)
		writeLine(map[string]any{
			"type":       "assistant",
			"session_id": "recovered-sess-1",
			"message": map[string]any{
				"role":    "assistant",
				"content": []map[string]any{{"type": "text", "text": "recovered ok"}},
			},
		})
		writeLine(map[string]any{
			"type":       "result",
			"session_id": "recovered-sess-1",
			"subtype":    "success",
			"is_error":   false,
			"result":     "",
			"usage":      map[string]any{"input_tokens": 5, "output_tokens": 2},
		})
		os.Exit(0)

	case "stream_full":
		sessID := "sess-stream-1"
		if resumeID != "" {
			sessID = resumeID
		}
		writeLine(map[string]any{"type": "keep_alive"})
		writeLine(map[string]any{"type": "system", "subtype": "session_state_changed", "state": "running", "sdk_host_only": true})
		writeLine(map[string]any{
			"type": "stream_event", "session_id": sessID,
			"event": map[string]any{"type": "message_start", "message": map[string]any{"usage": map[string]any{"input_tokens": 12, "output_tokens": 0}}},
		})
		writeLine(map[string]any{
			"type": "stream_event", "session_id": sessID,
			"event": map[string]any{"type": "content_block_delta", "delta": map[string]any{"type": "thinking_delta", "thinking": "plan A "}},
		})
		writeLine(map[string]any{
			"type": "stream_event", "session_id": sessID,
			"event": map[string]any{"type": "content_block_delta", "delta": map[string]any{"type": "thinking_delta", "thinking": "plan B"}},
		})
		writeLine(map[string]any{
			"type": "stream_event", "session_id": sessID,
			"event": map[string]any{"type": "content_block_delta", "delta": map[string]any{"type": "text_delta", "text": "Hello "}},
		})
		writeLine(map[string]any{
			"type": "stream_event", "session_id": sessID,
			"event": map[string]any{"type": "content_block_delta", "delta": map[string]any{"type": "text_delta", "text": "world!"}},
		})
		writeLine(map[string]any{
			"type": "stream_event", "session_id": sessID,
			"event": map[string]any{"type": "content_block_start", "content_block": map[string]any{"type": "tool_use", "name": "bash"}},
		})
		writeLine(map[string]any{
			"type": "stream_event", "session_id": sessID,
			"event": map[string]any{"type": "content_block_delta", "delta": map[string]any{"type": "input_json_delta", "partial_json": `{"command":"echo`}},
		})
		writeLine(map[string]any{
			"type": "stream_event", "session_id": sessID,
			"event": map[string]any{"type": "content_block_delta", "delta": map[string]any{"type": "input_json_delta", "partial_json": ` hi"}`}},
		})
		writeLine(map[string]any{
			"type": "stream_event", "session_id": sessID,
			"event": map[string]any{"type": "content_block_stop"},
		})
		writeLine(map[string]any{
			"type": "stream_event", "session_id": sessID,
			"event": map[string]any{"type": "message_delta", "usage": map[string]any{"output_tokens": 8}},
		})
		writeLine(map[string]any{
			"type": "stream_event", "session_id": sessID,
			"event": map[string]any{"type": "message_stop"},
		})
		// Duplicate assistant snapshot should be suppressed because text_delta already emitted!
		writeLine(map[string]any{
			"type": "assistant", "session_id": sessID,
			"message": map[string]any{"role": "assistant", "content": []map[string]any{{"type": "text", "text": "Hello world!"}}},
		})
		writeLine(map[string]any{
			"type": "rate_limit_event",
			"rate_limit_info": map[string]any{
				"rateLimitType": "five_hour",
				"utilization":   0.8,
				"status":        "allowed_warning",
			},
		})
		totalCost := 0.05
		if resumeID != "" {
			totalCost = 0.08
		}
		saveLog(callLog)
		writeLine(map[string]any{
			"type":           "result",
			"session_id":     sessID,
			"subtype":        "success",
			"is_error":       false,
			"result":         "Hello world!",
			"usage":          map[string]any{"input_tokens": 12, "output_tokens": 8, "cache_read_input_tokens": 4},
			"total_cost_usd": totalCost,
		})
		os.Exit(0)

	case "questions_and_hooks":
		// 1. PreToolUse hook_callback for Agent with subagent_type=Explore.
		writeLine(map[string]any{
			"type":       "control_request",
			"request_id": "srv_hook_1",
			"request": map[string]any{
				"subtype":     "hook_callback",
				"callback_id": "hook_0",
				"tool_use_id": "toolu_agent_1",
				"input": map[string]any{
					"hook_event_name": "PreToolUse",
					"tool_name":       "Agent",
					"tool_input":      map[string]any{"subagent_type": "Explore", "prompt": "read"},
				},
			},
		})
		if resp, rErr := readLine(); rErr == nil {
			callLog.ControlResponses = append(callLog.ControlResponses, resp)
		}

		// 2. AskUserQuestion can_use_tool.
		writeLine(map[string]any{
			"type":       "control_request",
			"request_id": "srv_ask_1",
			"request": map[string]any{
				"subtype":     "can_use_tool",
				"tool_name":   "AskUserQuestion",
				"tool_use_id": "toolu_ask_1",
				"input": map[string]any{
					"questions": []map[string]any{
						{
							"question":    "Checks?",
							"multiSelect": true,
							"options":     []map[string]any{{"label": "Tests"}, {"label": "Lint"}},
						},
					},
				},
			},
		})
		if resp, rErr := readLine(); rErr == nil {
			callLog.ControlResponses = append(callLog.ControlResponses, resp)
		}

		// 3. Regular tool auto-allow can_use_tool.
		writeLine(map[string]any{
			"type":       "control_request",
			"request_id": "srv_allow_1",
			"request": map[string]any{
				"subtype":     "can_use_tool",
				"tool_name":   "Read",
				"tool_use_id": "toolu_read_1",
				"input":       map[string]any{"file_path": "/tmp/a.txt"},
			},
		})
		if resp, rErr := readLine(); rErr == nil {
			callLog.ControlResponses = append(callLog.ControlResponses, resp)
		}

		// 4. MCP elicitation.
		writeLine(map[string]any{
			"type":       "control_request",
			"request_id": "srv_elicit_1",
			"request": map[string]any{
				"subtype":         "elicitation",
				"mcp_server_name": "demo",
				"message":         "Select env",
				"mode":            "form",
				"requested_schema": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"env": map[string]any{"type": "string", "title": "Environment", "enum": []string{"dev", "prod"}},
					},
				},
			},
		})
		if resp, rErr := readLine(); rErr == nil {
			callLog.ControlResponses = append(callLog.ControlResponses, resp)
		}

		// 5. Silent subtype (must NOT receive a reply) followed by unknown subtype (must receive unsupported_request).
		writeLine(map[string]any{
			"type":       "control_request",
			"request_id": "srv_silent_1",
			"request":    map[string]any{"subtype": "request_user_dialog", "dialog_kind": "confirm"},
		})
		writeLine(map[string]any{
			"type":       "control_request",
			"request_id": "srv_unknown_1",
			"request":    map[string]any{"subtype": "future_unknown_req"},
		})
		if resp, rErr := readLine(); rErr == nil {
			callLog.ControlResponses = append(callLog.ControlResponses, resp)
		}

		// Emit tasks + nested child messages + final parent result.
		writeLine(map[string]any{
			"type": "assistant", "session_id": "sess-hooks-1",
			"message": map[string]any{
				"role": "assistant",
				"content": []map[string]any{
					{"type": "tool_use", "id": "todo", "name": "TaskCreate", "input": map[string]any{"subject": "Verify"}},
					{"type": "tool_use", "id": "agent", "name": "Agent", "input": map[string]any{"subagent_type": "Explore"}},
				},
			},
		})
		writeLine(map[string]any{
			"type": "user", "session_id": "sess-hooks-1",
			"tool_use_result": map[string]any{"task": map[string]any{"id": "7"}},
			"message": map[string]any{
				"role":    "user",
				"content": []map[string]any{{"type": "tool_result", "tool_use_id": "todo", "content": "ok"}},
			},
		})
		// Nested child text & TodoWrite must NOT leak to parent!
		writeLine(map[string]any{
			"type": "assistant", "parent_tool_use_id": "agent",
			"message": map[string]any{
				"role": "assistant",
				"content": []map[string]any{
					{"type": "text", "text": "child secret answer"},
					{"type": "tool_use", "id": "nested_todo", "name": "TodoWrite", "input": map[string]any{"todos": []any{}}},
				},
			},
		})
		writeLine(map[string]any{
			"type": "assistant", "session_id": "sess-hooks-1",
			"message": map[string]any{
				"role": "assistant",
				"content": []map[string]any{
					{"type": "tool_use", "id": "upd", "name": "TaskUpdate", "input": map[string]any{"taskId": "7", "status": "completed"}},
				},
			},
		})
		writeLine(map[string]any{
			"type": "user", "session_id": "sess-hooks-1",
			"message": map[string]any{
				"role":    "user",
				"content": []map[string]any{{"type": "tool_result", "tool_use_id": "upd", "content": "ok"}},
			},
		})
		writeLine(map[string]any{
			"type": "assistant", "session_id": "sess-hooks-1",
			"message": map[string]any{
				"role":    "assistant",
				"content": []map[string]any{{"type": "text", "text": "parent done"}},
			},
		})
		saveLog(callLog)
		writeLine(map[string]any{
			"type": "result", "session_id": "sess-hooks-1",
			"subtype": "success", "is_error": false, "result": "",
			"usage": map[string]any{"input_tokens": 1, "output_tokens": 1},
		})
		os.Exit(0)

	case "structured_output":
		saveLog(callLog)
		if strings.Contains(promptText, "schema_fail") {
			writeLine(map[string]any{
				"type": "result", "session_id": "sess-struct",
				"subtype": "error_max_structured_output_retries", "is_error": true,
				"errors":            []string{"schema failed"},
				"structured_output": map[string]any{},
			})
			os.Exit(0)
		}
		out := map[string]any{"answer": 42}
		if strings.Contains(promptText, "empty_obj") {
			out = map[string]any{}
		}
		writeLine(map[string]any{
			"type": "result", "session_id": "sess-struct",
			"subtype": "success", "is_error": false,
			"structured_output": out,
			"usage":             map[string]any{"input_tokens": 3, "output_tokens": 4},
		})
		os.Exit(0)

	case "interruptible":
		writeLine(map[string]any{
			"type": "assistant", "session_id": "sess-interrupted",
			"message": map[string]any{
				"role":    "assistant",
				"content": []map[string]any{{"type": "text", "text": "partial before interrupt"}},
			},
		})
		nextMsg, nErr := readLine()
		if nErr == nil && nextMsg["type"] == "control_request" {
			req, _ := nextMsg["request"].(map[string]any)
			if req["subtype"] == "interrupt" {
				callLog.InterruptReceived = true
				saveLog(callLog)
				rid, _ := nextMsg["request_id"].(string)
				writeLine(map[string]any{
					"type": "control_response",
					"response": map[string]any{
						"subtype":    "success",
						"request_id": rid,
						"response":   map[string]any{},
					},
				})
				writeLine(map[string]any{
					"type": "result", "session_id": "sess-interrupted",
					"subtype": "error", "is_error": true,
					"errors": []string{"AbortError"},
				})
			}
		}
		saveLog(callLog)
		os.Exit(0)

	case "compact":
		saveLog(callLog)
		if strings.Contains(promptText, "/compact") {
			writeLine(map[string]any{"type": "system", "subtype": "compact_boundary"})
			writeLine(map[string]any{"type": "result", "session_id": resumeID, "subtype": "success", "is_error": false})
		} else {
			writeLine(map[string]any{"type": "result", "session_id": resumeID, "subtype": "error", "is_error": true, "errors": []string{"unexpected prompt"}})
		}
		os.Exit(0)

	case "auth_401":
		saveLog(callLog)
		writeLine(map[string]any{
			"type": "result", "session_id": "sess-unauth",
			"subtype": "error", "is_error": true,
			"errors": []string{"HTTP 401 Unauthorized: invalid_api_key"},
		})
		os.Exit(0)

	case "incomplete_stream":
		saveLog(callLog)
		writeLine(map[string]any{
			"type": "assistant", "session_id": "sess-inc",
			"message": map[string]any{"role": "assistant", "content": []map[string]any{{"type": "text", "text": "cut off"}}},
		})
		os.Exit(0)

	case "sessions_on_disk":
		saveLog(callLog)
		sessID := resumeID
		for _, arg := range cliArgs {
			if id, found := strings.CutPrefix(arg, "--session-id="); found {
				sessID = id
			}
		}
		if sessID == "" {
			sessID = "session-chosen-by-claude"
		}
		_ = os.WriteFile(sessionFile(sessID), nil, 0o600)
		writeLine(map[string]any{"type": "system", "subtype": "init", "session_id": sessID})
		if strings.Contains(promptText, "provider is down") {
			writeLine(map[string]any{
				"type": "result", "session_id": sessID,
				"subtype": "success", "is_error": true,
				"errors": []string{"API Error: 529 Overloaded"},
			})
			os.Exit(0)
		}
		writeLine(map[string]any{
			"type": "assistant", "session_id": sessID,
			"message": map[string]any{"role": "assistant", "content": []map[string]any{{"type": "text", "text": "answer"}}},
		})
		writeLine(map[string]any{"type": "result", "session_id": sessID, "subtype": "success", "is_error": false, "result": ""})
		os.Exit(0)

	case "empty_success":
		saveLog(callLog)
		writeLine(map[string]any{
			"type": "result", "session_id": "sess-empty",
			"subtype": "success", "is_error": false, "result": "",
		})
		os.Exit(0)

	default:
		// Echo mode: supports multi-turn, reject_await_init retry, steer verification, etc.
		saveLog(callLog)
		sessID := "sess-default-0"
		if resumeID != "" {
			sessID = resumeID
		}
		writeLine(map[string]any{
			"type": "assistant", "session_id": sessID,
			"message": map[string]any{
				"role":    "assistant",
				"content": []map[string]any{{"type": "text", "text": "reply:" + promptText}},
			},
		})
		writeLine(map[string]any{
			"type": "result", "session_id": sessID,
			"subtype": "success", "is_error": false, "result": "",
			"usage": map[string]any{"input_tokens": 2, "output_tokens": 3},
		})
		os.Exit(0)
	}
}

func installFakeClaude(t *testing.T, mode string) string {
	t.Helper()
	ClearRecordsForTest()
	ResetResolveClaudeCache()
	t.Cleanup(func() {
		ClearRecordsForTest()
		ResetResolveClaudeCache()
	})

	tmp := t.TempDir()
	logDir := filepath.Join(tmp, "logs")
	require.NoError(t, os.MkdirAll(logDir, 0o755))

	wrapperPath := filepath.Join(tmp, "claude")
	testBin, err := os.Executable()
	require.NoError(t, err)
	script := fmt.Sprintf("#!/bin/sh\nexec %q -test.run=^TestFakeClaudeCLI$ -- \"$@\"\n", testBin)
	require.NoError(t, os.WriteFile(wrapperPath, []byte(script), 0o755))
	require.NoError(t, os.Chmod(wrapperPath, 0o755))

	t.Setenv("CLAUDE_PATH", wrapperPath)
	t.Setenv("FIBE_TEST_FAKE_CLAUDE", "1")
	t.Setenv("FIBE_FAKE_CLAUDE_LOG_DIR", logDir)
	t.Setenv("FIBE_FAKE_CLAUDE_MODE", mode)
	return logDir
}

func readCallLogs(t *testing.T, logDir string) []fakeClaudeCallLog {
	t.Helper()
	entries, err := os.ReadDir(logDir)
	require.NoError(t, err)
	var out []fakeClaudeCallLog
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "call-") || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, rErr := os.ReadFile(filepath.Join(logDir, e.Name()))
		require.NoError(t, rErr)
		var entry fakeClaudeCallLog
		require.NoError(t, json.Unmarshal(raw, &entry))
		out = append(out, entry)
	}
	return out
}

func TestBuildCLIArgsOrderAndProviderArgs(t *testing.T) {
	t.Setenv("PROVIDER_ARGS", `{"--max-turns":"5","--model":"override-model","--effort":"low","--no-chrome":false,"--dangerously-skip-permissions":true}`)

	// When turn model is set, --model from PROVIDER_ARGS is blocked; --no-chrome stays enforced.
	tokensWithModel := provider.BuildProviderArgs(claudeProviderArgsConfig("opus"))
	extraWithModel := ProviderTokensToExtraArgs(tokensWithModel)

	args, err := BuildCLIArgs(WireOptions{
		Effort:                 "high",
		Model:                  "opus",
		JSONSchema:             map[string]any{"type": "object"},
		EnableCanUseTool:       true,
		Resume:                 "sess-1",
		BypassPermissions:      true,
		IncludePartialMessages: true,
		AdditionalDirs:         []string{"/pg/a", "/pg/b"},
		MCPServers:             map[string]any{"fibe-local": map[string]any{"type": "stdio"}},
		SessionID:              "ignored-because-resume",
		ExtraArgs:              extraWithModel,
	})
	require.NoError(t, err)
	require.Equal(t, []string{
		"--output-format", "stream-json",
		"--verbose",
		"--input-format", "stream-json",
		"--effort=high",
		"--model=opus",
		`--json-schema={"type":"object"}`,
		"--permission-prompt-tool=stdio",
		"--resume=sess-1",
		"--permission-mode=bypassPermissions",
		"--allow-dangerously-skip-permissions",
		"--include-partial-messages",
		"--add-dir=/pg/a",
		"--add-dir=/pg/b",
		"--await-initialize",
		"--max-turns", "5",
		"--no-chrome",
	}, args)

	// When turn model is empty, --model from PROVIDER_ARGS is allowed; --session-id emitted when Resume is empty.
	tokensNoModel := provider.BuildProviderArgs(claudeProviderArgsConfig(""))
	extraNoModel := ProviderTokensToExtraArgs(tokensNoModel)
	args2, err := BuildCLIArgs(WireOptions{
		Effort:    "max",
		SessionID: "550e8400-e29b-41d4-a716-446655440000",
		ExtraArgs: extraNoModel,
	})
	require.NoError(t, err)
	require.Contains(t, args2, "--session-id=550e8400-e29b-41d4-a716-446655440000")
	require.Contains(t, args2, "--model")
	require.Contains(t, args2, "override-model")
	require.Contains(t, args2, "--no-chrome")
	require.NotContains(t, args2, "--dangerously-skip-permissions")
}

func TestBuildSDKEnv(t *testing.T) {
	env := BuildSDKEnv([]string{
		"PATH=/usr/bin",
		"NODE_OPTIONS=--max-old-space-size=4096",
		"DEBUG=express:*",
	})
	m := make(map[string]string)
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		m[k] = v
	}
	require.Equal(t, "sdk-ts", m["CLAUDE_CODE_ENTRYPOINT"])
	require.Equal(t, claudeSDKVersion, m["CLAUDE_AGENT_SDK_VERSION"])
	require.Equal(t, "1", m["CLAUDE_CODE_SDK_READS_SESSION_STATE"])
	require.Equal(t, "0", m["BUN_ENABLE_CRASH_REPORTING"])
	require.NotContains(t, m, "NODE_OPTIONS")
	require.NotContains(t, m, "DEBUG")

	envDbg := BuildSDKEnv([]string{"DEBUG_CLAUDE_AGENT_SDK=true"})
	mDbg := make(map[string]string)
	for _, kv := range envDbg {
		k, v, _ := strings.Cut(kv, "=")
		mDbg[k] = v
	}
	require.Equal(t, "1", mDbg["DEBUG"])
}

func TestClaudeStrategyFullStreamingAndAPIKeyTurnCostDelta(t *testing.T) {
	logDir := installFakeClaude(t, "stream_full")
	dataDir := t.TempDir()
	convUUID := uuid.NewString()

	t.Setenv("AGENT_PASSWORD", "super-secret-agent-pw")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("CLAUDE_API_KEY", "")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "oauth-tok-1")

	strat := NewClaudeStrategy(false, provider.StaticDataDirProvider{
		DataDir:        dataDir,
		ConversationID: convUUID,
	})

	var chunks []string
	var reasoningStarts, reasoningEnds int
	var reasoningChunks []string
	var tools []provider.ToolEvent
	var usages []types.TokenUsage
	var provUsages []types.ProviderUsageSnapshot

	err := strat.ExecutePromptStreaming(
		context.Background(),
		"hello claude",
		"opus",
		func(c string) { chunks = append(chunks, c) },
		&provider.StreamingCallbacks{
			OnReasoningStart: func() { reasoningStarts++ },
			OnReasoningChunk: func(s string) { reasoningChunks = append(reasoningChunks, s) },
			OnReasoningEnd:   func() { reasoningEnds++ },
			OnTool:           func(ev provider.ToolEvent) { tools = append(tools, ev) },
			OnUsage:          func(u types.TokenUsage) { usages = append(usages, u) },
			OnProviderUsage:  func(s types.ProviderUsageSnapshot) { provUsages = append(provUsages, s) },
		},
		"Custom system instructions",
		&provider.RuntimeOptions{Effort: "high"},
	)
	require.NoError(t, err)

	require.Equal(t, []string{"Hello ", "world!"}, chunks)
	require.Equal(t, 1, reasoningStarts)
	require.Equal(t, 1, reasoningEnds)
	require.Equal(t, []string{"plan A ", "plan B"}, reasoningChunks)
	require.Len(t, tools, 1)
	require.Equal(t, "tool_call", tools[0].Kind)
	require.Equal(t, "bash", tools[0].Name)
	require.Equal(t, "echo hi", tools[0].Command)
	require.NotEmpty(t, usages)
	require.Equal(t, 12, usages[len(usages)-1].InputTokens)
	require.Equal(t, 8, usages[len(usages)-1].OutputTokens)

	// Rate limit event + result turn usage emitted.
	require.Len(t, provUsages, 2)
	require.Equal(t, "subscription", provUsages[0].Kind)
	require.Equal(t, 20.0, provUsages[0].Windows[0].RemainingPercent)
	require.Equal(t, "oauth", provUsages[1].AuthMode)
	require.NotNil(t, provUsages[1].SessionUsage)
	require.Nil(t, provUsages[1].SessionUsage.TotalCostUSD)

	// Verify initialize handshake payload, UUID --session-id, and secret hygiene.
	logs := readCallLogs(t, logDir)
	require.Len(t, logs, 1)
	require.Contains(t, logs[0].Args, "--session-id="+convUUID)
	require.Contains(t, logs[0].Args, "--await-initialize")
	require.Contains(t, logs[0].Args, "--effort=high")
	require.Contains(t, logs[0].Args, "--model=opus")
	require.Contains(t, logs[0].Args, "--no-chrome")
	require.Equal(t, "Custom system instructions", logs[0].InitRequest["appendSystemPrompt"])
	require.Nil(t, logs[0].InitRequest["systemPrompt"])
	mcpJSON, _ := json.Marshal(logs[0].InitRequest["mcpServers"])
	require.Contains(t, string(mcpJSON), `"fibe-local"`)
	require.Contains(t, string(mcpJSON), `"FIBE_LOCAL_MCP_SERVER":"1"`)
	require.NotContains(t, string(mcpJSON), "super-secret-agent-pw")
	require.Equal(t, convUUID, logs[0].Env["CONVERSATION_ID"])
	require.Equal(t, "fibe-agent/claude-sdk", logs[0].Env["CLAUDE_AGENT_SDK_CLIENT_APP"])

	// Session marker persisted.
	marker, err := os.ReadFile(filepath.Join(dataDir, ".claude_session"))
	require.NoError(t, err)
	require.Equal(t, "sess-stream-1", string(marker))

	// API-key mode: first turn saves cost baseline (0.05); second resumed turn reports delta (0.08 - 0.05 = 0.03).
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-api-test")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "stale-oauth")
	apiDataDir := t.TempDir()
	apiStrat := NewClaudeStrategy(true, provider.StaticDataDirProvider{
		DataDir:        apiDataDir,
		ConversationID: "conv-api",
	})

	var apiSnaps []types.ProviderUsageSnapshot
	t.Setenv("CLAUDE_EFFORT", "")
	require.NoError(t, apiStrat.ExecutePromptStreaming(context.Background(), "t1", "opus", func(string) {}, &provider.StreamingCallbacks{
		OnProviderUsage: func(s types.ProviderUsageSnapshot) { apiSnaps = append(apiSnaps, s) },
	}, "", nil))
	t.Setenv("CLAUDE_EFFORT", "max")
	require.NoError(t, apiStrat.ExecutePromptStreaming(context.Background(), "t2", "opus", func(string) {}, &provider.StreamingCallbacks{
		OnProviderUsage: func(s types.ProviderUsageSnapshot) { apiSnaps = append(apiSnaps, s) },
	}, "", &provider.RuntimeOptions{Effort: "auto"}))

	require.Len(t, apiSnaps, 2)
	require.Equal(t, "api_key_usage", apiSnaps[0].Kind)
	require.NotNil(t, apiSnaps[0].SessionUsage.TotalCostUSD)
	require.InDelta(t, 0.05, *apiSnaps[0].SessionUsage.TotalCostUSD, 1e-9)
	require.NotNil(t, apiSnaps[1].SessionUsage.TotalCostUSD)
	require.InDelta(t, 0.03, *apiSnaps[1].SessionUsage.TotalCostUSD, 1e-9)

	// Verify API-token mode strips CLAUDE_CODE_OAUTH_TOKEN from child env.
	logs = readCallLogs(t, logDir)
	require.Equal(t, "sk-ant-api-test", logs[1].Env["ANTHROPIC_API_KEY"])
	require.Equal(t, "", logs[1].Env["CLAUDE_CODE_OAUTH_TOKEN"])
	require.Contains(t, logs[2].Args, "--resume=sess-stream-1")
	for _, call := range logs[1:] {
		require.NotContains(t, strings.Join(call.Args, " "), "--effort")
	}
}

func TestClaudeStrategyAwaitInitializeFallback(t *testing.T) {
	logDir := installFakeClaude(t, "reject_await_init")
	dataDir := t.TempDir()

	strat := NewClaudeStrategy(false, provider.StaticDataDirProvider{
		DataDir:        dataDir,
		ConversationID: "conv-fallback",
	})
	var out strings.Builder
	err := strat.ExecutePromptStreaming(context.Background(), "hello old cli", "", func(c string) { out.WriteString(c) }, nil, "", nil)
	require.NoError(t, err)
	require.Contains(t, out.String(), "hello old cli")

	logs := readCallLogs(t, logDir)
	require.Len(t, logs, 2)
	require.Contains(t, logs[0].Args, "--await-initialize")
	require.NotContains(t, logs[1].Args, "--await-initialize")
	require.Contains(t, logs[1].Args, "--mcp-config")
	require.Nil(t, logs[1].InitRequest["mcpServers"])
}

func TestClaudeStrategyQuestionsHooksElicitationAndNestedIsolation(t *testing.T) {
	logDir := installFakeClaude(t, "questions_and_hooks")
	dataDir := t.TempDir()

	t.Setenv("SUBAGENT_MODELS", `{"Explore":"haiku"}`)
	// Short event timeout verifies watchdog is paused while AskUserQuestion is pending!
	t.Setenv("CLAUDE_SDK_EVENT_TIMEOUT_MS", "80")

	strat := NewClaudeStrategy(false, provider.StaticDataDirProvider{
		DataDir:        dataDir,
		ConversationID: "conv-qh",
	})

	var chunks []string
	var plans []any
	var toolProg []provider.ToolProgressUpdate
	askCount := 0

	err := strat.ExecutePromptStreaming(
		context.Background(),
		"role probe",
		"opus",
		func(c string) { chunks = append(chunks, c) },
		&provider.StreamingCallbacks{
			AskQuestions: func(_ context.Context, qs []types.FormQuestion) ([][]string, error) {
				askCount++
				if askCount == 1 {
					// Sleep longer than CLAUDE_SDK_EVENT_TIMEOUT_MS to prove watchdog pauses!
					time.Sleep(130 * time.Millisecond)
					return [][]string{{"Tests", "Lint"}}, nil
				}
				// Elicitation response.
				return [][]string{{"prod"}}, nil
			},
			OnPlan:         func(steps any) { plans = append(plans, steps) },
			OnToolProgress: func(u provider.ToolProgressUpdate) { toolProg = append(toolProg, u) },
		},
		"",
		nil,
	)
	require.NoError(t, err)

	// Child text was NOT leaked; parent answer was emitted.
	require.Equal(t, []string{"parent done"}, chunks)
	// Parent task list was NOT clobbered by nested child TodoWrite!
	require.Len(t, plans, 2)
	require.Equal(t, []any{map[string]any{"content": "Verify", "status": "pending"}}, plans[0])
	require.Equal(t, []any{map[string]any{"content": "Verify", "status": "completed"}}, plans[1])

	// Verify Agent tool progress has role=Explore and model=haiku.
	foundAgent := false
	for _, u := range toolProg {
		if u.ID == "agent" {
			foundAgent = true
			require.Equal(t, "Explore", u.Role)
			require.Equal(t, "haiku", u.Model)
		}
	}
	require.True(t, foundAgent)

	// Verify all 5 control responses recorded by fake CLI.
	logs := readCallLogs(t, logDir)
	require.Len(t, logs, 1)
	require.NotNil(t, logs[0].InitRequest["hooks"])

	respsByID := make(map[string]map[string]any)
	for _, env := range logs[0].ControlResponses {
		resp := env["response"].(map[string]any)
		respsByID[resp["request_id"].(string)] = resp
	}
	require.NotContains(t, respsByID, "srv_silent_1")

	// 1. PreToolUse hook returned haiku model override.
	hookResp := respsByID["srv_hook_1"]["response"].(map[string]any)
	hso := hookResp["hookSpecificOutput"].(map[string]any)
	require.Equal(t, "PreToolUse", hso["hookEventName"])
	require.Equal(t, "haiku", hso["updatedInput"].(map[string]any)["model"])

	// 2. AskUserQuestion answered.
	askResp := respsByID["srv_ask_1"]["response"].(map[string]any)
	require.Equal(t, "allow", askResp["behavior"])
	require.Equal(t, "toolu_ask_1", askResp["toolUseID"])
	require.Equal(t, "Tests, Lint", askResp["updatedInput"].(map[string]any)["answers"].(map[string]any)["Checks?"])

	// 3. Read auto-allowed.
	allowResp := respsByID["srv_allow_1"]["response"].(map[string]any)
	require.Equal(t, "allow", allowResp["behavior"])
	require.Equal(t, "toolu_read_1", allowResp["toolUseID"])

	// 4. Elicitation accepted.
	elicitResp := respsByID["srv_elicit_1"]["response"].(map[string]any)
	require.Equal(t, "accept", elicitResp["action"])
	require.Equal(t, "prod", elicitResp["content"].(map[string]any)["env"])

	// 5. Unknown control request returned unsupported_request error.
	unkResp := respsByID["srv_unknown_1"]
	require.Equal(t, "error", unkResp["subtype"])
	require.Equal(t, "unsupported_request", unkResp["error_code"])
}

func TestClaudeStrategyStructuredOutput(t *testing.T) {
	logDir := installFakeClaude(t, "structured_output")
	dataDir := t.TempDir()
	strat := NewClaudeStrategy(false, provider.StaticDataDirProvider{
		DataDir:        dataDir,
		ConversationID: "conv-struct",
	})

	var outputs []any
	rf := &types.ResponseFormat{
		Type:   "json_schema",
		Schema: map[string]any{"type": "object"},
	}

	// Empty object structured output counts as visible output and forwards {}.
	err := strat.ExecutePromptStreaming(context.Background(), "empty_obj", "", func(string) {}, &provider.StreamingCallbacks{
		OnStructuredOutput: func(v any) { outputs = append(outputs, v) },
	}, "", &provider.RuntimeOptions{ResponseFormat: rf})
	require.NoError(t, err)
	require.Equal(t, []any{map[string]any{}}, outputs)

	// Error structured output does NOT fire OnStructuredOutput and returns error.
	err = strat.ExecutePromptStreaming(context.Background(), "schema_fail", "", func(string) {}, &provider.StreamingCallbacks{
		OnStructuredOutput: func(v any) { outputs = append(outputs, v) },
	}, "", &provider.RuntimeOptions{ResponseFormat: rf})
	require.Error(t, err)
	require.Contains(t, err.Error(), "schema failed")
	require.Len(t, outputs, 1)

	logs := readCallLogs(t, logDir)
	require.Contains(t, logs[0].Args, `--json-schema={"type":"object"}`)
	require.NotNil(t, logs[0].InitRequest["jsonSchema"])
}

func TestClaudeStrategyMissingSessionRetryOnce(t *testing.T) {
	logDir := installFakeClaude(t, "resume_fail_once")
	dataDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, ".claude_session"), []byte("stale-session-99"), 0o600))

	strat := NewClaudeStrategy(false, provider.StaticDataDirProvider{
		DataDir:        dataDir,
		ConversationID: "conv-recover",
	})
	var chunks []string
	err := strat.ExecutePromptStreaming(context.Background(), "recover turn", "opus", func(c string) { chunks = append(chunks, c) }, nil, "", nil)
	require.NoError(t, err)
	require.Equal(t, []string{"recovered ok"}, chunks)

	logs := readCallLogs(t, logDir)
	require.Len(t, logs, 2)
	require.Contains(t, logs[0].Args, "--resume=stale-session-99")
	for _, a := range logs[1].Args {
		require.False(t, strings.HasPrefix(a, "--resume="))
	}
	marker, err := os.ReadFile(filepath.Join(dataDir, ".claude_session"))
	require.NoError(t, err)
	require.Equal(t, "recovered-sess-1", string(marker))
}

func TestClaudeStrategyContinuesAfterFailedFirstTurn(t *testing.T) {
	logDir := installFakeClaude(t, "sessions_on_disk")
	conversationID := uuid.NewString()
	strat := NewClaudeStrategy(false, provider.StaticDataDirProvider{DataDir: t.TempDir(), ConversationID: conversationID})
	send := func(prompt string) error {
		return strat.ExecutePromptStreaming(context.Background(), prompt, "", func(string) {}, nil, "", nil)
	}

	require.False(t, strat.HasNativeSessionSupport())
	require.ErrorContains(t, send("the provider is down"), "Overloaded")
	require.True(t, strat.HasNativeSessionSupport())
	require.NoError(t, send("try again"))

	logs := readCallLogs(t, logDir)
	require.Len(t, logs, 2)
	require.Contains(t, logs[0].Args, "--session-id="+conversationID)
	require.Contains(t, logs[1].Args, "--resume="+conversationID)
}

func TestClaudeStrategyStartsNewSessionWhenConversationIDIsTaken(t *testing.T) {
	logDir := installFakeClaude(t, "sessions_on_disk")
	conversationID := uuid.NewString()
	dataDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(logDir, "session-"+conversationID), nil, 0o600))
	strat := NewClaudeStrategy(false, provider.StaticDataDirProvider{DataDir: dataDir, ConversationID: conversationID})

	for _, prompt := range []string{"hello", "and again"} {
		require.NoError(t, strat.ExecutePromptStreaming(context.Background(), prompt, "", func(string) {}, nil, "", nil))
	}

	logs := readCallLogs(t, logDir)
	require.Len(t, logs, 3)
	require.Contains(t, logs[0].Args, "--session-id="+conversationID)
	for _, arg := range logs[1].Args {
		require.False(t, strings.HasPrefix(arg, "--session-id=") || strings.HasPrefix(arg, "--resume="), arg)
	}
	require.Contains(t, logs[2].Args, "--resume=session-chosen-by-claude")
}

func TestClaudeStrategySteerInterruptAndWatchdog(t *testing.T) {
	logDir := installFakeClaude(t, "interruptible")
	dataDir := t.TempDir()
	strat := NewClaudeStrategy(false, provider.StaticDataDirProvider{
		DataDir:        dataDir,
		ConversationID: "conv-int",
	})

	firstChunk := make(chan struct{})
	var once sync.Once
	errCh := make(chan error, 1)
	go func() {
		errCh <- strat.ExecutePromptStreaming(context.Background(), "long turn", "opus", func(c string) {
			once.Do(func() { close(firstChunk) })
		}, nil, "", nil)
	}()

	<-firstChunk
	res, err := strat.SteerAgent(context.Background(), "change direction", true, false)
	require.NoError(t, err)
	require.Equal(t, provider.SteerQueued, res)

	turnErr := <-errCh
	require.True(t, provider.IsInterrupted(turnErr))

	// Interrupted session ID is preserved so the next turn resumes it!
	marker, err := os.ReadFile(filepath.Join(dataDir, ".claude_session"))
	require.NoError(t, err)
	require.Equal(t, "sess-interrupted", string(marker))

	logs := readCallLogs(t, logDir)
	require.Len(t, logs, 1)
	require.True(t, logs[0].InterruptReceived)

	// Next turn folds pending steer text with [Operator Interruption] and resumes sess-interrupted.
	t.Setenv("FIBE_FAKE_CLAUDE_MODE", "echo")
	strat.ResetStreamInterrupted()
	var nextOut strings.Builder
	require.NoError(t, strat.ExecutePromptStreaming(context.Background(), "continue work", "opus", func(c string) { nextOut.WriteString(c) }, nil, "", nil))
	require.Contains(t, nextOut.String(), "[Operator Interruption]")
	require.Contains(t, nextOut.String(), "change direction")
	require.Contains(t, nextOut.String(), "continue work")

	// Watchdog timeout on hung CLI.
	installFakeClaude(t, "hang")
	t.Setenv("CLAUDE_SDK_EVENT_TIMEOUT_MS", "30")
	hangDir := t.TempDir()
	hangStrat := NewClaudeStrategy(false, provider.StaticDataDirProvider{
		DataDir:        hangDir,
		ConversationID: "conv-hang",
	})
	hangErr := hangStrat.ExecutePromptStreaming(context.Background(), "stuck", "", func(string) {}, nil, "", nil)
	require.Error(t, hangErr)
	require.Contains(t, hangErr.Error(), "Claude Code produced no SDK events for 30ms")
	_, statErr := os.Stat(filepath.Join(hangDir, ".claude_session"))
	require.True(t, os.IsNotExist(statErr))
}

func TestClaudeStrategyStopAndSteerWhileTheTurnStarts(t *testing.T) {
	start := func(t *testing.T) (*ClaudeStrategy, string, *strings.Builder, chan error) {
		logDir := installFakeClaude(t, "slow_start")
		strat := NewClaudeStrategy(false, provider.StaticDataDirProvider{
			DataDir:        t.TempDir(),
			ConversationID: "conv-start",
		})
		var out strings.Builder
		errCh := make(chan error, 1)
		go func() {
			errCh <- strat.ExecutePromptStreaming(context.Background(), "do the work", "opus", func(c string) { out.WriteString(c) }, nil, "", nil)
		}()
		require.Eventually(t, func() bool {
			entries, err := os.ReadDir(logDir)
			return err == nil && len(entries) > 0
		}, 10*time.Second, 10*time.Millisecond, "the CLI did not start")
		return strat, logDir, &out, errCh
	}

	t.Run("a stop ends the turn before Claude gets the message", func(t *testing.T) {
		strat, logDir, out, errCh := start(t)
		strat.InterruptAgent()
		require.True(t, provider.IsInterrupted(<-errCh))
		require.Empty(t, out.String())
		for _, call := range readCallLogs(t, logDir) {
			require.Empty(t, call.UserMessages)
		}

		strat.ResetStreamInterrupted()
		require.NoError(t, strat.ExecutePromptStreaming(context.Background(), "next message", "opus", func(c string) { out.WriteString(c) }, nil, "", nil))
		require.Contains(t, out.String(), "next message")
	})

	t.Run("a steer does not drop the message", func(t *testing.T) {
		strat, _, out, errCh := start(t)
		res, err := strat.SteerAgent(context.Background(), "change direction", false, false)
		require.NoError(t, err)
		require.Equal(t, provider.SteerQueued, res)
		require.NoError(t, <-errCh)
		require.Contains(t, out.String(), "do the work")
	})
}

func TestClaudeStrategyErrorsListModelsCompactAndFork(t *testing.T) {
	// 1. ListModels discovers deduplicated models without sending a user prompt.
	logDir := installFakeClaude(t, "stream_full")
	dataDir := t.TempDir()
	strat := NewClaudeStrategy(false, provider.StaticDataDirProvider{
		DataDir:        dataDir,
		ConversationID: "conv-models",
	})
	models, err := strat.ListModels(context.Background())
	require.NoError(t, err)
	require.Equal(t, []string{"sonnet", "opus"}, models)
	logs := readCallLogs(t, logDir)
	require.Len(t, logs, 1)
	require.Empty(t, logs[0].UserMessages)
	require.Equal(t, []any{""}, logs[0].InitRequest["systemPrompt"])
	require.False(t, strat.SessionReady())

	// 2. Auth 401 maps to *types.ProviderAuthError.
	installFakeClaude(t, "auth_401")
	err = strat.ExecutePromptStreaming(context.Background(), "hi", "", func(string) {}, nil, "", nil)
	var authErr *types.ProviderAuthError
	require.ErrorAs(t, err, &authErr)

	// 3. An incomplete stream is an error, and the next message continues the session Claude reported.
	installFakeClaude(t, "incomplete_stream")
	err = strat.ExecutePromptStreaming(context.Background(), "hi", "", func(string) {}, nil, "", nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "without a terminal result")
	require.True(t, strat.SessionReady())

	// 4. A turn without an answer is an error.
	installFakeClaude(t, "empty_success")
	err = strat.ExecutePromptStreaming(context.Background(), "hi", "", func(string) {}, nil, "", nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "returned no output")

	// 5. CompactSession requires sessionReady, sends /compact, verifies compact_boundary + result.
	installFakeClaude(t, "compact")
	strat.clearSessionMarker(strat.GetWorkingDir())
	require.Error(t, strat.CompactSession(context.Background(), ""))
	sourceUUID := uuid.NewString()
	require.NoError(t, strat.AdoptSession(sourceUUID))
	require.True(t, strat.SessionReady())
	require.NoError(t, strat.CompactSession(context.Background(), "sonnet"))

	// 6. ForkSession forks real on-disk .jsonl transcript via CLAUDE_CONFIG_DIR!
	cfgDir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfgDir)
	strat.PrepareWorkingDir()
	realWork, err := filepath.EvalSymlinks(strat.GetWorkingDir())
	require.NoError(t, err)
	projDir := filepath.Join(cfgDir, "projects", SanitizeProjectDirName(realWork, filepath.Join(cfgDir, "projects")))
	require.NoError(t, os.MkdirAll(projDir, 0o755))
	msgLine := fmt.Sprintf(`{"type":"user","uuid":%q,"parentUuid":null,"sessionId":%q,"timestamp":"2026-01-01T00:00:00.000Z","message":{"role":"user","content":"hello"}}`+"\n", uuid.NewString(), sourceUUID)
	require.NoError(t, os.WriteFile(filepath.Join(projDir, sourceUUID+".jsonl"), []byte(msgLine), 0o600))

	forkedID, err := strat.ForkSession(context.Background(), "")
	require.NoError(t, err)
	require.NotEqual(t, sourceUUID, forkedID)
	require.FileExists(t, filepath.Join(projDir, forkedID+".jsonl"))
	require.Error(t, strat.DiscardFork(sourceUUID))
	require.NoError(t, strat.DiscardFork(forkedID))
	require.NoFileExists(t, filepath.Join(projDir, forkedID+".jsonl"))
	require.FileExists(t, filepath.Join(projDir, sourceUUID+".jsonl"))
	marker := strat.getSessionMarkerPath()
	require.NoError(t, os.Remove(marker))
	require.NoError(t, os.Mkdir(marker, 0700))
	require.Error(t, strat.AdoptSession(forkedID))
}

type mockAuthConn struct {
	mu     sync.Mutex
	events []string
}

func (m *mockAuthConn) SendAuthURLGenerated(u string) { m.add("url:" + u) }
func (m *mockAuthConn) SendDeviceCode(c string)       { m.add("code:" + c) }
func (m *mockAuthConn) SendAuthManualToken()          { m.add("manual") }
func (m *mockAuthConn) SendAuthSuccess()              { m.add("success") }
func (m *mockAuthConn) SendAuthStatus(s string)       { m.add("status:" + s) }
func (m *mockAuthConn) SendError(e string)            { m.add("error:" + e) }
func (m *mockAuthConn) add(s string) {
	m.mu.Lock()
	m.events = append(m.events, s)
	m.mu.Unlock()
}

type mockLogoutConn struct {
	mu      sync.Mutex
	outputs []string
	done    chan struct{}
}

func (m *mockLogoutConn) SendLogoutOutput(text string) {
	m.mu.Lock()
	m.outputs = append(m.outputs, text)
	m.mu.Unlock()
}
func (m *mockLogoutConn) SendLogoutSuccess() { close(m.done) }
func (m *mockLogoutConn) SendError(string)   {}

func TestClaudeStrategyAuthLogoutStatusAndRefreshUsage(t *testing.T) {
	installFakeClaude(t, "echo")
	sessDir := t.TempDir()
	t.Setenv("SESSION_DIR", sessDir)
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("CLAUDE_API_KEY", "")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")
	t.Setenv("FIBE_FAKE_AUTH_LOGGED_IN", "1")

	// API token mode auth & checkAuthStatus.
	apiStrat := NewClaudeStrategy(true, nil)
	ok, err := apiStrat.CheckAuthStatus(context.Background())
	require.NoError(t, err)
	require.False(t, ok)

	conn := &mockAuthConn{}
	apiStrat.ExecuteAuth(conn)
	require.Equal(t, []string{"manual"}, conn.events)

	apiStrat.SubmitAuthCode("   ")
	require.Contains(t, conn.events, "status:unauthenticated")

	apiStrat.SubmitAuthCode("sk-ant-saved-key")
	require.Contains(t, conn.events, "success")
	ok, err = apiStrat.CheckAuthStatus(context.Background())
	require.NoError(t, err)
	require.True(t, ok)

	// OAuth mode CheckAuthStatus parses ANSI-wrapped JSON + deduplicates concurrent checks.
	oauthStrat := NewClaudeStrategy(false, nil)
	var wg sync.WaitGroup
	results := make([]bool, 4)
	for i := range results {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			r, rErr := oauthStrat.CheckAuthStatus(context.Background())
			require.NoError(t, rErr)
			results[idx] = r
		}(i)
	}
	wg.Wait()
	require.Equal(t, []bool{true, true, true, true}, results)

	// A caller that leaves before the answer gets an error, not "signed out".
	gone, leave := context.WithCancel(context.Background())
	leave()
	_, err = oauthStrat.CheckAuthStatus(gone)
	require.ErrorIs(t, err, context.Canceled)

	// RefreshProviderUsage: live OAuth header probe + auth status plan label merge!
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("anthropic-ratelimit-unified-5h-utilization", "0.42")
		w.Header().Set("anthropic-ratelimit-unified-5h-reset", "2000000000")
		w.Header().Set("anthropic-ratelimit-unified-5h-status", "allowed")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"msg_1"}`))
	}))
	defer srv.Close()
	oauthStrat.oauthUsageEndpoint = srv.URL

	snap, err := oauthStrat.RefreshProviderUsage(context.Background(), nil, nil)
	require.NoError(t, err)
	require.NotNil(t, snap)
	require.Equal(t, "subscription", snap.Kind)
	require.Equal(t, "oauth", snap.AuthMode)
	require.NotNil(t, snap.PlanLabel)
	require.Equal(t, "Claude Max", *snap.PlanLabel)
	require.Len(t, snap.Windows, 1)
	require.Equal(t, 42.0, snap.Windows[0].UsedPercent)

	// Logout clears agent_token.txt and emits output + success.
	logoutConn := &mockLogoutConn{done: make(chan struct{})}
	oauthStrat.ExecuteLogout(logoutConn)
	select {
	case <-logoutConn.done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for ExecuteLogout")
	}
	require.Contains(t, strings.Join(logoutConn.outputs, ""), "Logged out")
	_, statErr := os.Stat(filepath.Join(sessDir, "agent_token.txt"))
	require.True(t, os.IsNotExist(statErr))

	// Raw API key skips OAuth probe and CLI.
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-raw")
	rawSnap, err := oauthStrat.RefreshProviderUsage(context.Background(), snap, nil)
	require.NoError(t, err)
	require.Equal(t, "api_key_usage", rawSnap.Kind)
	require.Equal(t, "api_key", rawSnap.AuthMode)
	require.Equal(t, "healthy", rawSnap.Status)
	require.Empty(t, rawSnap.Windows)
	require.Nil(t, rawSnap.Balance)
}

func TestClaudeStrategyFailClosedOldCLIMissingMCPServersApplied(t *testing.T) {
	installFakeClaude(t, "old_cli_no_mcp_applied")
	dataDir := t.TempDir()
	strat := NewClaudeStrategy(false, provider.StaticDataDirProvider{
		DataDir:        dataDir,
		ConversationID: "conv-old-cli",
	})
	err := strat.ExecutePromptStreaming(context.Background(), "hello", "", func(string) {}, nil, "", nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "too old to read MCP servers over stdin")
}

func TestClaudeStrategyHandleSDKMessageAndStreamEdgeCases(t *testing.T) {
	strat := NewClaudeStrategy(false, nil)
	state := &streamTurnState{}

	var chunks []string
	var toolProgress []provider.ToolProgressUpdate
	var toolEvents []provider.ToolEvent
	var reasoningChunks []string
	var reasoningEnds int

	cbs := &provider.StreamingCallbacks{
		OnToolProgress:   func(u provider.ToolProgressUpdate) { toolProgress = append(toolProgress, u) },
		OnTool:           func(ev provider.ToolEvent) { toolEvents = append(toolEvents, ev) },
		OnReasoningChunk: func(s string) { reasoningChunks = append(reasoningChunks, s) },
		OnReasoningEnd:   func() { reasoningEnds++ },
	}

	t.Setenv("SUBAGENT_MODELS", `{"researcher":"sonnet"}`)

	// System task_started emits running Agent tool progress with role & mapped model.
	strat.handleSDKMessage(SDKMessage{
		Type:         "system",
		Subtype:      "task_started",
		ToolUseID:    "toolu_sub_1",
		SubagentType: "researcher",
	}, state, func(c string) { chunks = append(chunks, c) }, cbs)
	require.Len(t, toolProgress, 1)
	require.Equal(t, provider.ToolProgressUpdate{
		ID:     "toolu_sub_1",
		Name:   "Agent",
		Status: "running",
		Role:   "researcher",
		Model:  "sonnet",
	}, toolProgress[0])

	// thinking_delta with fallback text field does NOT count as visible output.
	strat.handleStreamEvent(map[string]any{
		"type":  "content_block_delta",
		"delta": map[string]any{"type": "thinking_delta", "text": "hidden thought"},
	}, state, func(c string) { chunks = append(chunks, c) }, cbs)
	require.Equal(t, []string{"hidden thought"}, reasoningChunks)
	require.False(t, state.emittedVisibleOutput)

	// content_block_stop closes thinking.
	strat.handleStreamEvent(map[string]any{"type": "content_block_stop"}, state, func(c string) { chunks = append(chunks, c) }, cbs)
	require.Equal(t, 1, reasoningEnds)
	require.False(t, state.inThinking)

	// Tool block with malformed JSON still emits onTool without panicking.
	strat.handleStreamEvent(map[string]any{
		"type":          "content_block_start",
		"content_block": map[string]any{"type": "tool_use", "name": "bash"},
	}, state, nil, cbs)
	strat.handleStreamEvent(map[string]any{
		"type":  "content_block_delta",
		"delta": map[string]any{"type": "input_json_delta", "partial_json": "{malformed"},
	}, state, nil, cbs)
	strat.handleStreamEvent(map[string]any{"type": "content_block_stop"}, state, nil, cbs)
	require.Len(t, toolEvents, 1)
	require.Equal(t, "bash", toolEvents[0].Name)

	// Result emits fallback text when only hidden thinking occurred before it.
	strat.handleSDKMessage(SDKMessage{
		Type:    "result",
		Subtype: "success",
		Result:  "Visible answer",
	}, state, func(c string) { chunks = append(chunks, c) }, cbs)
	require.Equal(t, []string{"Visible answer"}, chunks)
	require.True(t, state.emittedVisibleOutput)
}

func TestWireControlCancelRequestCancelsInFlightHandler(t *testing.T) {
	started := make(chan struct{})
	cancelled := make(chan struct{})

	// Build a minimal wireSession with an in-memory stdin pipe to test dispatchControlRequestEnvelope + handleControlCancel.
	rPipe, wPipe, err := os.Pipe()
	require.NoError(t, err)
	defer rPipe.Close()
	defer wPipe.Close()

	procCtx, procCancel := context.WithCancel(context.Background())
	defer procCancel()

	sess := &wireSession{
		opts: WireOptions{
			CanUseTool: func(ctx context.Context, _ string, _ map[string]any, _ string) (map[string]any, error) {
				close(started)
				<-ctx.Done()
				close(cancelled)
				return map[string]any{"behavior": "allow"}, nil
			},
		},
		stdin:         wPipe,
		initWrittenCh: make(chan struct{}),
		initDoneCh:    make(chan struct{}),
		pendingReqs:   make(map[string]chan wireControlReply),
		inFlightReqs:  make(map[string]context.CancelFunc),
		hookCallbacks: make(map[string]func(context.Context, map[string]any, string) map[string]any),
		msgCh:         make(chan SDKMessage, 4),
		doneCh:        make(chan struct{}),
		procCtx:       procCtx,
		procCancel:    procCancel,
	}

	reqRaw := []byte(`{"type":"control_request","request_id":"req_cancel_1","request":{"subtype":"can_use_tool","tool_name":"AskUserQuestion","input":{},"tool_use_id":"tu1"}}`)
	sess.dispatchControlRequestEnvelope(reqRaw)
	// Duplicate request_id while in-flight is ignored cleanly.
	sess.dispatchControlRequestEnvelope(reqRaw)

	<-started
	sess.handleControlCancel([]byte(`{"type":"control_cancel_request","request_id":"req_cancel_1"}`))
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("expected in-flight control_request handler context to be cancelled")
	}
	// Close write side and verify no late control_response was written.
	_ = wPipe.Close()
	buf := make([]byte, 64)
	n, _ := rPipe.Read(buf)
	require.Equal(t, 0, n)
}

func TestRetireConversationFencesFirstAndSubsequentSessionReports(t *testing.T) {
	for _, reported := range []bool{false, true} {
		t.Run(fmt.Sprint("reported=", reported), func(t *testing.T) {
			id := "erase-during-turn"
			s := NewClaudeStrategy(false, provider.StaticDataDirProvider{DataDir: t.TempDir(), ConversationID: id})
			rec := &claudeConversationRecord{recordKey: id, workspaceDir: s.GetWorkingDir()}
			recordsMu.Lock()
			globalRecords[id] = rec
			recordsMu.Unlock()
			state := &streamTurnState{sessionID: "old"}
			if reported {
				s.saveReportedSession(rec, state)
				require.Equal(t, "old", s.readSessionMarker(rec.workspaceDir))
			}
			RetireConversation(id)
			require.NoError(t, s.ClearSession())
			s.saveReportedSession(rec, state)
			require.Empty(t, s.readSessionMarker(rec.workspaceDir))
			s.writeSessionMarker(rec.workspaceDir, "replacement")
			state.sessionID = "late"
			s.saveReportedSession(rec, state)
			require.Equal(t, "replacement", s.readSessionMarker(rec.workspaceDir))
		})
	}
}

func TestClaudeReservesDuringInitializeAndCancelsOnRemoval(t *testing.T) {
	logs := installFakeClaude(t, "slow_start")
	id := "one-initializer"
	s := NewClaudeStrategy(false, provider.StaticDataDirProvider{DataDir: t.TempDir(), ConversationID: id})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.ExecutePromptStreaming(ctx, "work", "opus", func(string) {}, nil, "", nil) }()
	require.Eventually(t, func() bool {
		entries, err := os.ReadDir(logs)
		if err != nil || len(entries) != 1 {
			return false
		}
		raw, err := os.ReadFile(filepath.Join(logs, entries[0].Name()))
		return err == nil && json.Valid(raw)
	}, 3*time.Second, time.Millisecond)
	_, err := s.getOrCreateRecord(ctx, s.GetWorkingDir(), "opus", "", nil, nil)
	require.EqualError(t, err, "AGENT_BUSY")
	RetireConversation(id)
	require.Error(t, <-done)
	recordsMu.Lock()
	record := globalRecords[id]
	recordsMu.Unlock()
	require.Nil(t, record)
	require.Empty(t, s.readSessionMarker(s.GetWorkingDir()))
	for _, call := range readCallLogs(t, logs) {
		require.Empty(t, call.UserMessages)
	}
}

func TestStructuredNumbersSurviveSDKMessage(t *testing.T) {
	const output = `{"scores":[9007199254740993,0.1234567890123456789]}`
	msg, _ := parseSDKMessage([]byte(`{"type":"result","structured_output":` + output + `}`))
	require.True(t, msg.HasStructuredOutput)
	raw, err := json.Marshal(msg.StructuredOutput)
	require.NoError(t, err)
	require.Equal(t, output, string(raw))
}
