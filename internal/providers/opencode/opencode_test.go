package opencode

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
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

// TestFakeOpencodeHelper runs as a child process when GO_WANT_OPENCODE_HELPER=1,
// implementing fake `opencode serve`, `opencode run`, and `opencode models --refresh`.
func TestFakeOpencodeHelper(t *testing.T) {
	if os.Getenv("GO_WANT_OPENCODE_HELPER") != "1" {
		return
	}
	var args []string
	for i, a := range os.Args {
		if a == "--" {
			args = os.Args[i+1:]
			break
		}
	}
	runFakeOpencodeCLI(args)
	os.Exit(0)
}

func runFakeOpencodeCLI(args []string) {
	if p := os.Getenv("OPENCODE_FAKE_ARGS_PATH"); p != "" {
		b, _ := json.Marshal(args)
		_ = os.WriteFile(p, b, 0o600)
	}
	if p := os.Getenv("OPENCODE_FAKE_ENV_PATH"); p != "" {
		_ = os.WriteFile(p, []byte(os.Getenv("OPENCODE_CONFIG_CONTENT")), 0o600)
	}

	if len(args) > 0 && args[0] == "models" {
		_, _ = fmt.Fprintln(os.Stdout, "\x1b[32mopenai/gpt-5.4\x1b[0m")
		_, _ = fmt.Fprintln(os.Stdout, "anthropic/claude-sonnet-4")
		_, _ = fmt.Fprintln(os.Stdout, "openai/gpt-5.4")
		_, _ = fmt.Fprintln(os.Stdout, "not-a-model-line")
		os.Exit(0)
	}

	if len(args) > 0 && args[0] == "serve" {
		runFakeOpencodeServe(args)
		return
	}

	// `opencode run` fallback
	switch os.Getenv("OPENCODE_FAKE_MODE") {
	case "missing-session":
		_, _ = fmt.Fprintln(os.Stderr, "No conversation found with session ID: stale-opencode-session")
		os.Exit(1)
	case "empty":
		os.Exit(0)
	}
	msg := os.Getenv("OPENCODE_FAKE_MESSAGE")
	if msg == "" {
		msg = "fake response"
	}
	b, _ := json.Marshal(map[string]any{"type": "text", "part": map[string]any{"text": msg}})
	_, _ = fmt.Println(string(b))
	_, _ = fmt.Print(`{"type":"step_finish","part":{"tokens":{"input":5,"output":6,"cache":{"read":3}},"cost":0.03}}`)
}

type sseClient struct {
	ch chan string
}

func runFakeOpencodeServe(args []string) {
	port := "0"
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--port" {
			port = args[i+1]
		}
	}

	reqPath := os.Getenv("OPENCODE_FAKE_REQUESTS_PATH")
	var recMu sync.Mutex
	record := func(v any) {
		if reqPath == "" {
			return
		}
		b, _ := json.Marshal(v)
		recMu.Lock()
		f, err := os.OpenFile(reqPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err == nil {
			_, _ = f.Write(append(b, '\n'))
			_ = f.Close()
		}
		recMu.Unlock()
	}

	record(map[string]any{"type": "spawn", "pid": os.Getpid()})

	stallsSessionChecks := false
	if os.Getenv("OPENCODE_FAKE_MODE") == "first-server-stalls-session-check" && reqPath != "" {
		f, err := os.OpenFile(reqPath+".stalled", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_, _ = f.WriteString(strconv.Itoa(os.Getpid()))
			_ = f.Close()
			stallsSessionChecks = true
		}
	}

	sessionID := os.Getenv("OPENCODE_FAKE_SESSION_ID")
	if sessionID == "" {
		sessionID = "ses_fakeOpenCodeSession"
	}

	var clientMu sync.Mutex
	clients := make(map[*sseClient]struct{})
	sendEvent := func(ev map[string]any) {
		b, _ := json.Marshal(ev)
		line := "data: " + string(b) + "\n\n"
		clientMu.Lock()
		for c := range clients {
			select {
			case c.ch <- line:
			default:
			}
		}
		clientMu.Unlock()
	}

	var msgCounterMu sync.Mutex
	messageCounter := 0
	answerCh := make(chan struct{}, 1)

	sessionRe := regexp.MustCompile(`^/session/([^/]+)$`)
	abortRe := regexp.MustCompile(`^/session/([^/]+)/abort$`)
	promptAsyncRe := regexp.MustCompile(`^/session/([^/]+)/prompt_async$`)
	messageRe := regexp.MustCompile(`^/session/([^/]+)/message$`)

	syncMessageModes := map[string]bool{
		"empty-no-idle":                 true,
		"null":                          true,
		"null-before-events":            true,
		"hang-after-events":             true,
		"response-before-idle":          true,
		"response-before-session-error": true,
		"slow-tool":                     true,
	}

	sendJSON := func(w http.ResponseWriter, status int, payload any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		b, _ := json.Marshal(payload)
		_, _ = w.Write(b)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		qMap := make(map[string]string)
		for k, vals := range r.URL.Query() {
			if len(vals) > 0 {
				qMap[k] = vals[0]
			}
		}
		record(map[string]any{
			"method":     r.Method,
			"path":       r.URL.Path,
			"connection": strings.ToLower(r.Header.Get("Connection")),
			"query":      qMap,
		})

		if r.Method == http.MethodGet && r.URL.Path == "/global/health" {
			if os.Getenv("OPENCODE_FAKE_MODE") == "stall-health" {
				<-r.Context().Done()
				return
			}
			sendJSON(w, 200, map[string]any{"healthy": true, "version": "fake"})
			return
		}

		if r.Method == http.MethodGet && r.URL.Path == "/event" {
			flusher, ok := w.(http.Flusher)
			if !ok {
				http.Error(w, "no flusher", 500)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.WriteHeader(200)

			c := &sseClient{ch: make(chan string, 64)}
			clientMu.Lock()
			clients[c] = struct{}{}
			clientMu.Unlock()
			defer func() {
				clientMu.Lock()
				delete(clients, c)
				clientMu.Unlock()
			}()

			_, _ = w.Write([]byte("data: {\"type\":\"server.connected\",\"properties\":{}}\n\n"))
			if os.Getenv("OPENCODE_FAKE_REPLAY_PREVIOUS_EVENTS") == "1" {
				for _, ev := range []map[string]any{
					{"type": "message.updated", "properties": map[string]any{"info": map[string]any{"id": "msg_old_assistant", "sessionID": sessionID, "role": "assistant"}}},
					{"type": "message.part.updated", "properties": map[string]any{"part": map[string]any{"id": "prt_old_text", "sessionID": sessionID, "messageID": "msg_old_assistant", "type": "text", "text": "stale replay response"}}},
					{"type": "session.idle", "properties": map[string]any{"sessionID": sessionID}},
				} {
					b, _ := json.Marshal(ev)
					_, _ = w.Write([]byte("data: " + string(b) + "\n\n"))
				}
			}
			flusher.Flush()

			for {
				select {
				case msg := <-c.ch:
					if os.Getenv("OPENCODE_FAKE_MODE") == "drop-events" {
						return
					}
					_, _ = w.Write([]byte(msg))
					flusher.Flush()
				case <-r.Context().Done():
					return
				}
			}
		}

		if r.Method == http.MethodPost && r.URL.Path == "/session/"+sessionID+"/fork" {
			sendJSON(w, 200, map[string]any{"id": "ses_forked"})
			return
		}

		if r.Method == http.MethodPost && r.URL.Path == "/session/"+sessionID+"/summarize" {
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			ok := body["providerID"] == "openai" && body["modelID"] == "gpt-5.4"
			sendJSON(w, 200, ok)
			return
		}

		if r.Method == http.MethodPost && (r.URL.Path == "/question/q1/reply" || r.URL.Path == "/question/q1/reject") {
			raw, _ := io.ReadAll(r.Body)
			var body any
			_ = json.Unmarshal(raw, &body)
			record(map[string]any{"type": "form-answer", "path": r.URL.Path, "body": body})
			select {
			case answerCh <- struct{}{}:
			default:
			}
			sendJSON(w, 200, true)
			return
		}

		if r.Method == http.MethodPost && r.URL.Path == "/session" {
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			record(map[string]any{"type": "create-session-body", "query": qMap, "body": body})
			sendJSON(w, 200, map[string]any{
				"id":        sessionID,
				"slug":      "fake",
				"directory": qMap["directory"],
				"title":     body["title"],
			})
			sendEvent(map[string]any{"type": "session.created", "properties": map[string]any{"info": map[string]any{"id": sessionID}}})
			return
		}

		if m := sessionRe.FindStringSubmatch(r.URL.Path); r.Method == http.MethodGet && len(m) == 2 {
			if stallsSessionChecks {
				<-r.Context().Done()
				return
			}
			if os.Getenv("OPENCODE_FAKE_MODE") == "missing-session" {
				sendJSON(w, 404, map[string]any{"error": "No conversation found with session ID: " + m[1]})
				return
			}
			sendJSON(w, 200, map[string]any{"id": m[1], "title": "existing"})
			return
		}

		if m := abortRe.FindStringSubmatch(r.URL.Path); r.Method == http.MethodPost && len(m) == 2 {
			record(map[string]any{"type": "abort", "sessionID": m[1], "query": qMap})
			sendJSON(w, 200, true)
			return
		}

		pAsync := promptAsyncRe.FindStringSubmatch(r.URL.Path)
		pMsg := messageRe.FindStringSubmatch(r.URL.Path)
		fakeRespMode := os.Getenv("OPENCODE_FAKE_MESSAGE_RESPONSE")
		if r.Method == http.MethodPost && len(pAsync) == 2 && syncMessageModes[fakeRespMode] {
			sendJSON(w, 404, map[string]any{"error": "not found"})
			return
		}

		if r.Method == http.MethodPost && (len(pAsync) == 2 || len(pMsg) == 2) {
			isPromptAsync := len(pAsync) == 2
			targetSessionID := ""
			if isPromptAsync {
				targetSessionID = pAsync[1]
			} else {
				targetSessionID = pMsg[1]
			}
			if os.Getenv("OPENCODE_FAKE_MODE") == "missing-session" {
				sendJSON(w, 404, map[string]any{"error": "No conversation found with session ID: " + targetSessionID})
				return
			}

			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			ep := "message"
			if isPromptAsync {
				ep = "prompt_async"
			}
			record(map[string]any{"type": "message-body", "endpoint": ep, "sessionID": targetSessionID, "query": qMap, "body": body})

			msgCounterMu.Lock()
			messageCounter++
			turnNumber := messageCounter
			msgCounterMu.Unlock()

			rawMessage := os.Getenv("OPENCODE_FAKE_MESSAGE")
			if rawMessage == "" {
				rawMessage = "fake app-server response"
			}
			text := rawMessage
			if rawMessage == "per-turn" {
				text = fmt.Sprintf("reply-%d", turnNumber)
			}

			promptText := "hello"
			if parts, ok := body["parts"].([]any); ok && len(parts) > 0 {
				if p0, ok := parts[0].(map[string]any); ok {
					if t, ok := p0["text"].(string); ok && t != "" {
						promptText = t
					}
				}
			}

			userMsgID := fmt.Sprintf("msg_user_%d", turnNumber)
			asstMsgID := fmt.Sprintf("msg_assistant_%d", turnNumber)
			userPartID := fmt.Sprintf("prt_user_%d", turnNumber)
			reasonPartID := fmt.Sprintf("prt_reason_%d", turnNumber)
			textPartID := fmt.Sprintf("prt_text_%d", turnNumber)

			if fakeRespMode == "empty-no-idle" {
				sendEvent(map[string]any{"type": "message.updated", "properties": map[string]any{"info": map[string]any{"id": userMsgID, "sessionID": targetSessionID, "role": "user"}}})
				sendEvent(map[string]any{"type": "message.updated", "properties": map[string]any{"info": map[string]any{"id": asstMsgID, "sessionID": targetSessionID, "role": "assistant"}}})
				sendJSON(w, 200, map[string]any{
					"info":  map[string]any{"id": asstMsgID, "sessionID": targetSessionID, "role": "assistant", "tokens": map[string]any{"input": 3, "output": 0}},
					"parts": []any{},
				})
				return
			}

			if fakeRespMode == "session-error" {
				if isPromptAsync {
					w.WriteHeader(204)
				} else {
					sendJSON(w, 200, nil)
				}
				go func() {
					time.Sleep(25 * time.Millisecond)
					sendEvent(map[string]any{"type": "session.error", "properties": map[string]any{"sessionID": targetSessionID, "error": map[string]any{"message": "fake provider failure"}}})
				}()
				return
			}

			if fakeRespMode == "structured-session-quota" {
				if isPromptAsync {
					w.WriteHeader(204)
				} else {
					sendJSON(w, 200, nil)
				}
				go func() {
					time.Sleep(25 * time.Millisecond)
					sendEvent(map[string]any{
						"type": "session.error",
						"properties": map[string]any{
							"sessionID": targetSessionID,
							"error": map[string]any{
								"message":    "Provider authentication failed",
								"statusCode": 429,
								"responseBody": map[string]any{
									"error": map[string]any{
										"status":  "RESOURCE_EXHAUSTED",
										"message": "Quota exceeded for prompt-body-that-must-not-leak sk-test-secret",
									},
								},
							},
						},
					})
				}()
				return
			}

			if fakeRespMode == "provider-log-quota" {
				if isPromptAsync {
					w.WriteHeader(204)
				}
				_, _ = fmt.Fprintln(os.Stderr, `ERROR service=llm error={"name":"AI_APICallError","statusCode":429,"responseBody":{"error":{"status":"RESOURCE_EXHAUSTED","message":"Quota exceeded for prompt-body-that-must-not-leak sk-test-secret"}}} stream error`)
				return
			}

			if fakeRespMode == "provider-log-credits-exhausted" {
				if isPromptAsync {
					w.WriteHeader(204)
				}
				// Split across two writes to verify partial stream-error lines wait for the full line.
				_, _ = fmt.Fprint(os.Stderr, `timestamp=2026-12-24T14:28:18.000Z level=ERROR run=b75e2106 message="stream error" providerID=openai modelID=gpt-4o-mini `)
				time.Sleep(15 * time.Millisecond)
				_, _ = fmt.Fprintln(os.Stderr, `error.error="AI_APICallError: You have no credits remaining. Add credits to continue."`)
				return
			}

			if fakeRespMode == "plain-provider-error" {
				if isPromptAsync {
					w.WriteHeader(204)
				}
				_, _ = fmt.Fprintln(os.Stderr, "provider request failed: helper exit code 127; Bearer private-token-value; x-api-key=header-key-value; configured "+os.Getenv("ANTHROPIC_API_KEY")+"; native native-opaque-value "+strings.Repeat("padding ", 60)+"too-far")
				return
			}

			emitTurnEvents := func() {
				if os.Getenv("OPENCODE_FAKE_EVENT_ORDER") == "part-before-user-no-mode" {
					sendEvent(map[string]any{"type": "message.updated", "properties": map[string]any{"info": map[string]any{"id": asstMsgID, "sessionID": targetSessionID, "parentID": userMsgID, "role": "assistant"}}})
					sendEvent(map[string]any{"type": "message.part.updated", "properties": map[string]any{"part": map[string]any{"id": userPartID, "sessionID": targetSessionID, "messageID": userMsgID, "type": "text", "text": promptText}}})
					sendEvent(map[string]any{"type": "message.updated", "properties": map[string]any{"info": map[string]any{"id": userMsgID, "sessionID": targetSessionID, "role": "user"}}})
				} else {
					sendEvent(map[string]any{"type": "message.updated", "properties": map[string]any{"info": map[string]any{"id": userMsgID, "sessionID": targetSessionID, "role": "user"}}})
					sendEvent(map[string]any{"type": "message.part.updated", "properties": map[string]any{"part": map[string]any{"id": userPartID, "sessionID": targetSessionID, "messageID": userMsgID, "type": "text", "text": "[MODE]Casting...[/MODE]\n" + promptText}}})
					sendEvent(map[string]any{"type": "message.updated", "properties": map[string]any{"info": map[string]any{"id": asstMsgID, "sessionID": targetSessionID, "role": "assistant"}}})
				}
				if body["format"] != nil {
					sendEvent(map[string]any{"type": "message.updated", "properties": map[string]any{"info": map[string]any{"id": asstMsgID, "sessionID": targetSessionID, "role": "assistant", "structured": map[string]any{"answer": "ok"}}}})
				}
				sendEvent(map[string]any{"type": "message.part.updated", "properties": map[string]any{"part": map[string]any{"id": reasonPartID, "sessionID": targetSessionID, "messageID": asstMsgID, "type": "reasoning", "text": "thinking"}}})

				if strings.Contains(promptText, "progress-probe") {
					sendEvent(map[string]any{
						"type": "question.asked",
						"properties": map[string]any{
							"id":        "q1",
							"sessionID": targetSessionID,
							"questions": []any{map[string]any{"question": "Choose", "options": []any{map[string]any{"label": "A"}}}},
						},
					})
					<-answerCh
					sendEvent(map[string]any{"type": "todo.updated", "properties": map[string]any{"sessionID": "other", "todos": []any{}}})
					sendEvent(map[string]any{"type": "todo.updated", "properties": map[string]any{"sessionID": targetSessionID, "todos": []any{map[string]any{"content": "Build", "status": "completed"}}}})
					for _, st := range []string{"running", "completed"} {
						sendEvent(map[string]any{"type": "message.part.updated", "properties": map[string]any{"part": map[string]any{
							"id": "tool-part", "sessionID": targetSessionID, "messageID": asstMsgID, "type": "tool",
							"tool": "bash", "callID": "command-id", "state": map[string]any{"status": st, "input": map[string]any{"command": "pwd"}, "output": "ok"},
						}}})
					}
				}

				snapshotFirst := os.Getenv("OPENCODE_FAKE_EVENT_ORDER") == "snapshot-first"
				if snapshotFirst {
					sendEvent(map[string]any{"type": "message.part.updated", "properties": map[string]any{"part": map[string]any{"id": textPartID, "sessionID": targetSessionID, "messageID": asstMsgID, "type": "text", "text": text}}})
				}
				mid := (len(text) + 1) / 2
				sendEvent(map[string]any{"type": "message.part.delta", "properties": map[string]any{"sessionID": targetSessionID, "messageID": asstMsgID, "partID": textPartID, "field": "text", "delta": text[:mid]}})
				if fakeRespMode == "output-no-idle" || (fakeRespMode == "second-turn-hangs" && turnNumber == 2) {
					return
				}
				sendEvent(map[string]any{"type": "message.part.delta", "properties": map[string]any{"sessionID": targetSessionID, "messageID": asstMsgID, "partID": textPartID, "field": "text", "delta": text[mid:]}})
				if !snapshotFirst {
					sendEvent(map[string]any{"type": "message.part.updated", "properties": map[string]any{"part": map[string]any{"id": textPartID, "sessionID": targetSessionID, "messageID": asstMsgID, "type": "text", "text": text}}})
				}
				sendEvent(map[string]any{"type": "message.part.updated", "properties": map[string]any{"part": map[string]any{
					"id": "step-" + asstMsgID, "sessionID": targetSessionID, "messageID": asstMsgID,
					"type": "step-finish", "tokens": map[string]any{"input": 3, "output": 4, "cache": map[string]any{"read": 2}}, "cost": 0.02,
				}}})
				sendEvent(map[string]any{"type": "message.updated", "properties": map[string]any{"info": map[string]any{
					"id": asstMsgID, "sessionID": targetSessionID, "role": "assistant",
					"tokens": map[string]any{"input": 3, "output": 4, "cache": map[string]any{"read": 2}}, "cost": 0.02,
				}}})
				if fakeRespMode != "response-before-idle" && fakeRespMode != "response-before-session-error" {
					sendEvent(map[string]any{"type": "session.idle", "properties": map[string]any{"sessionID": targetSessionID}})
				}
			}

			if isPromptAsync {
				w.WriteHeader(204)
				go func() {
					time.Sleep(5 * time.Millisecond)
					emitTurnEvents()
				}()
				return
			}

			if fakeRespMode == "null-before-events" {
				sendJSON(w, 200, nil)
				go func() {
					time.Sleep(25 * time.Millisecond)
					emitTurnEvents()
				}()
				return
			}

			if fakeRespMode == "slow-tool" {
				sendEvent(map[string]any{"type": "message.updated", "properties": map[string]any{"info": map[string]any{"id": userMsgID, "sessionID": targetSessionID, "role": "user"}}})
				sendEvent(map[string]any{"type": "message.part.updated", "properties": map[string]any{"part": map[string]any{"id": userPartID, "sessionID": targetSessionID, "messageID": userMsgID, "type": "text", "text": promptText}}})
				sendEvent(map[string]any{"type": "message.updated", "properties": map[string]any{"info": map[string]any{"id": asstMsgID, "sessionID": targetSessionID, "role": "assistant"}}})
				sendEvent(map[string]any{"type": "message.part.updated", "properties": map[string]any{"part": map[string]any{
					"id": "prt_slow_tool", "sessionID": targetSessionID, "messageID": asstMsgID, "type": "tool",
					"tool": "bash", "callID": "slow", "state": map[string]any{"status": "running", "input": map[string]any{"command": "make"}},
				}}})
				time.Sleep(900 * time.Millisecond)
			}
			emitTurnEvents()
			if fakeRespMode == "hang-after-events" {
				<-r.Context().Done()
				return
			}
			if fakeRespMode == "null" {
				sendJSON(w, 200, nil)
				return
			}
			infoObj := map[string]any{
				"id":        asstMsgID,
				"sessionID": targetSessionID,
				"role":      "assistant",
				"tokens":    map[string]any{"input": 3, "output": 4, "cache": map[string]any{"read": 2, "write": 0}},
				"cost":      0.02,
			}
			if body["format"] != nil {
				infoObj["structured"] = map[string]any{"answer": "ok"}
			}
			sendJSON(w, 200, map[string]any{
				"info": infoObj,
				"parts": []any{
					map[string]any{"id": reasonPartID, "sessionID": targetSessionID, "messageID": asstMsgID, "type": "reasoning", "text": "thinking"},
					map[string]any{"id": textPartID, "sessionID": targetSessionID, "messageID": asstMsgID, "type": "text", "text": text},
				},
			})
			if fakeRespMode == "response-before-idle" {
				go func() {
					time.Sleep(75 * time.Millisecond)
					sendEvent(map[string]any{"type": "session.idle", "properties": map[string]any{"sessionID": targetSessionID}})
				}()
			}
			if fakeRespMode == "response-before-session-error" {
				go func() {
					time.Sleep(25 * time.Millisecond)
					sendEvent(map[string]any{"type": "session.error", "properties": map[string]any{"sessionID": targetSessionID, "error": map[string]any{"message": "delayed provider failure"}}})
				}()
			}
			return
		}

		sendJSON(w, 404, map[string]any{"error": "not found"})
	})

	srv := &http.Server{Addr: "127.0.0.1:" + port, Handler: mux}
	_ = srv.ListenAndServe()
}

func writeFakeOpencodeWrapper(t *testing.T, binDir string) string {
	t.Helper()
	require.NoError(t, os.MkdirAll(binDir, 0o755))
	binPath := filepath.Join(binDir, "opencode")
	script := fmt.Sprintf("#!/bin/sh\nexport GO_WANT_OPENCODE_HELPER=1\nexec %q -test.run=^TestFakeOpencodeHelper$ -- \"$@\"\n", os.Args[0])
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

func setupOpencodeTestEnv(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, k := range []string{
		"SESSION_DIR", "XDG_DATA_HOME", "XDG_CONFIG_HOME", "OPENCODE_CONFIG_DIR",
		"OPENCODE_CONFIG", "OPENCODE_CONFIG_CONTENT", "OPENCODE_DISABLE_PROJECT_CONFIG",
		"OPENCODE_BIN", "OPENCODE_AGENT_TRANSPORT", "OPENCODE_USE_APP_SERVER",
		"OPENCODE_APP_SERVER_TURN_TIMEOUT_MS", "SUBAGENT_MODELS", "PROVIDER_ARGS",
		"ANTHROPIC_API_KEY", "OPENAI_API_KEY", "GEMINI_API_KEY",
		"GOOGLE_GENERATIVE_AI_API_KEY", "GOOGLE_API_KEY", "OPENROUTER_API_KEY", "DEEPSEEK_API_KEY",
		"OPENCODE_FAKE_ARGS_PATH", "OPENCODE_FAKE_ENV_PATH", "OPENCODE_FAKE_REQUESTS_PATH",
		"OPENCODE_FAKE_MODE", "OPENCODE_FAKE_MESSAGE", "OPENCODE_FAKE_MESSAGE_RESPONSE",
		"OPENCODE_FAKE_EVENT_ORDER", "OPENCODE_FAKE_REPLAY_PREVIOUS_EVENTS", "OPENCODE_FAKE_SESSION_ID",
	} {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}
	return home
}

// --- Auth, Env, Model Args, Run Args & Guards tests ---

type mockAuthConn struct {
	calls []string
}

func (m *mockAuthConn) SendAuthURLGenerated(u string) { m.calls = append(m.calls, "url:"+u) }
func (m *mockAuthConn) SendDeviceCode(c string)       { m.calls = append(m.calls, "device:"+c) }
func (m *mockAuthConn) SendAuthManualToken()          { m.calls = append(m.calls, "manual_token") }
func (m *mockAuthConn) SendAuthSuccess()              { m.calls = append(m.calls, "auth_success") }
func (m *mockAuthConn) SendAuthStatus(s string)       { m.calls = append(m.calls, "status:"+s) }
func (m *mockAuthConn) SendError(msg string)          { m.calls = append(m.calls, "error:"+msg) }

type mockLogoutConn struct {
	calls []string
}

func (m *mockLogoutConn) SendLogoutOutput(s string) { m.calls = append(m.calls, "output:"+s) }
func (m *mockLogoutConn) SendLogoutSuccess()        { m.calls = append(m.calls, "logout_success") }
func (m *mockLogoutConn) SendError(msg string)      { m.calls = append(m.calls, "error:"+msg) }

func TestOpencodeAuthEnvModelsAndRunArgs(t *testing.T) {
	home := setupOpencodeTestEnv(t)
	ctx := context.Background()

	s := NewOpencodeStrategy(nil, nil, nil)
	defer s.Shutdown()

	ok, err := s.CheckAuthStatus(ctx)
	require.NoError(t, err)
	require.False(t, ok)

	conn := &mockAuthConn{}
	s.ExecuteAuth(conn)
	require.Equal(t, []string{"manual_token"}, conn.calls)

	s.SubmitAuthCode("   ")
	require.Contains(t, conn.calls, "status:unauthenticated")

	s.SubmitAuthCode("sk-or-test-key")
	require.Contains(t, conn.calls, "auth_success")
	ok, _ = s.CheckAuthStatus(ctx)
	require.True(t, ok)

	// Auto-prefix openrouter/ when stored OpenRouter key active
	require.Equal(t, []string{"--model", "openrouter/openai/gpt-5.4"}, s.GetModelArgs("openai/gpt-5.4"))
	require.Equal(t, []string{"--model", "openrouter/openai/gpt-5.4"}, s.GetModelArgs("openrouter/openai/gpt-5.4"))
	require.Nil(t, s.GetModelArgs(""))
	require.Nil(t, s.GetModelArgs("undefined"))

	// Logout clears credentials
	lConn := &mockLogoutConn{}
	s.ExecuteLogout(lConn)
	require.Equal(t, []string{"logout_success"}, lConn.calls)
	ok, _ = s.CheckAuthStatus(ctx)
	require.False(t, ok)

	// Custom provider baseURL + subagent roles + XDG symlink alias
	customSession := filepath.Join(home, "custom-session")
	t.Setenv("SESSION_DIR", customSession)
	require.NoError(t, os.MkdirAll(customSession, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(customSession, "auth.json"), []byte(`{"api_key":"custom-ant","provider":"custom-anthropic","base_url":"https://proxy.example/v1"}`), 0o600))
	t.Setenv("OPENCODE_CONFIG_CONTENT", `{"agent":{"explore":{"description":"Existing"},"build":{"model":"main"}}}`)
	t.Setenv("SUBAGENT_MODELS", `{"explore":"openai/small","build":"bad/change","reviewer":"not-qualified"}`)

	env := s.buildOpencodeEnv()
	require.Equal(t, "custom-ant", env["ANTHROPIC_API_KEY"])
	resolvedAlias, err := filepath.EvalSymlinks(filepath.Join(env["XDG_DATA_HOME"], "opencode"))
	require.NoError(t, err)
	resolvedSession, err := filepath.EvalSymlinks(customSession)
	require.NoError(t, err)
	require.Equal(t, resolvedSession, resolvedAlias)

	var cfg map[string]any
	require.NoError(t, json.Unmarshal([]byte(env["OPENCODE_CONFIG_CONTENT"]), &cfg))
	require.Equal(t, "allow", cfg["permission"])
	require.Equal(t, "https://proxy.example/v1", cfg["provider"].(map[string]any)["anthropic"].(map[string]any)["options"].(map[string]any)["baseURL"])
	require.Equal(t, map[string]any{
		"explore": map[string]any{"description": "Existing", "mode": "subagent", "model": "openai/small"},
		"build":   map[string]any{"model": "main"},
	}, cfg["agent"])

	// BuildOpencodeRunArgs
	require.Equal(t, []string{"run", "--model", "openai/gpt-5.4", "--thinking", "--format", "json", "--", "- dash"},
		BuildOpencodeRunArgs("- dash", []string{"--model", "openai/gpt-5.4"}, ""))
	require.Equal(t, []string{"run", "--continue", "--thinking", "--format", "json", "--", "hi"},
		BuildOpencodeRunArgs("hi", nil, "legacy"))
	require.Equal(t, []string{"run", "--session", "ses_123", "--thinking", "--format", "json", "--", "hi"},
		BuildOpencodeRunArgs("hi", nil, "ses_123"))

	// Timeout resolver
	require.Equal(t, 60*time.Second, ResolveOpencodeAppServerTurnTimeout())
	t.Setenv("OPENCODE_APP_SERVER_TURN_TIMEOUT_MS", "180000")
	require.Equal(t, 180*time.Second, ResolveOpencodeAppServerTurnTimeout())
	t.Setenv("OPENCODE_APP_SERVER_TURN_TIMEOUT_MS", "0")
	require.Equal(t, 60*time.Second, ResolveOpencodeAppServerTurnTimeout())

	// ListModels
	binDir := filepath.Join(home, "fake-bin")
	t.Setenv("OPENCODE_BIN", writeFakeOpencodeWrapper(t, binDir))
	models, err := s.ListModels(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"openai/gpt-5.4", "anthropic/claude-sonnet-4"}, models)
}

func TestOpencodeGitBoundaryAndLockfileOOMGuard(t *testing.T) {
	home := setupOpencodeTestEnv(t)

	// Git boundary: initializes .git in non-repo workspace, preserves ancestor .git
	workspace := filepath.Join(home, "opencode_workspace")
	repoRoot := filepath.Join(home, "existing_repo")
	nestedWS := filepath.Join(repoRoot, "subdir")
	require.NoError(t, os.MkdirAll(workspace, 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(repoRoot, ".git"), 0o755))
	require.NoError(t, os.MkdirAll(nestedWS, 0o755))

	s := NewOpencodeStrategy(nil, nil, nil)
	s.ensureYoloConfig(workspace)
	require.True(t, pathExists(filepath.Join(workspace, "opencode.json")))
	require.True(t, pathExists(filepath.Join(workspace, ".git")))

	s.ensureYoloConfig(nestedWS)
	require.True(t, pathExists(filepath.Join(nestedWS, "opencode.json")))
	require.False(t, pathExists(filepath.Join(nestedWS, ".git")))

	// Config dir dependency settlement
	pristineDir := filepath.Join(home, "pristine", "opencode")
	require.True(t, SettleOpencodeConfigDirDependencies(pristineDir))
	require.True(t, pathExists(filepath.Join(pristineDir, "node_modules")))
	require.False(t, SettleOpencodeConfigDirDependencies(pristineDir))

	// Half-finished plugin-only dir preserves existing lock entries
	partialDir := filepath.Join(home, "partial")
	require.NoError(t, os.MkdirAll(filepath.Join(partialDir, "node_modules"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(partialDir, "package.json"), []byte(`{"dependencies":{"@opencode-ai/plugin":"1.18.34"}}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(partialDir, "package-lock.json"), []byte(`{"lockfileVersion":3,"packages":{"node_modules/zod":{"version":"4.0.0"}}}`), 0o644))
	require.True(t, SettleOpencodeConfigDirDependencies(partialDir))
	rawLock, err := os.ReadFile(filepath.Join(partialDir, "package-lock.json"))
	require.NoError(t, err)
	var lock map[string]any
	require.NoError(t, json.Unmarshal(rawLock, &lock))
	pkgs := lock["packages"].(map[string]any)
	require.Equal(t, map[string]any{"version": "4.0.0"}, pkgs["node_modules/zod"])
	require.Equal(t, map[string]any{"@opencode-ai/plugin": "*"}, pkgs[""].(map[string]any)["dependencies"])

	// User-managed dependencies & broken lockfiles are left untouched
	userDir := filepath.Join(home, "user-managed")
	brokenDir := filepath.Join(home, "broken")
	require.NoError(t, os.MkdirAll(userDir, 0o755))
	require.NoError(t, os.MkdirAll(brokenDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(userDir, "package.json"), []byte(`{"dependencies":{"opencode-foo":"1.0.0"}}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(brokenDir, "package-lock.json"), []byte(`{not json`), 0o644))
	require.False(t, SettleOpencodeConfigDirDependencies(userDir))
	require.False(t, pathExists(filepath.Join(userDir, "node_modules")))
	require.False(t, SettleOpencodeConfigDirDependencies(brokenDir))

	// OpencodeConfigInstallDirs respects .git boundary and OPENCODE_DISABLE_PROJECT_CONFIG
	wsBounded := filepath.Join(home, "data", "conv", "opencode_workspace")
	require.NoError(t, os.MkdirAll(filepath.Join(wsBounded, ".git"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(wsBounded, ".opencode"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(home, "data", ".opencode"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".opencode"), 0o755))

	dirs := OpencodeConfigInstallDirs(wsBounded, map[string]string{
		"HOME":                home,
		"OPENCODE_CONFIG_DIR": filepath.Join(home, "extra"),
	})
	require.Equal(t, []string{
		filepath.Join(home, ".config", "opencode"),
		filepath.Join(wsBounded, ".opencode"),
		filepath.Join(home, ".opencode"),
		filepath.Join(home, "extra"),
	}, dirs)

	dirsDisabled := OpencodeConfigInstallDirs(wsBounded, map[string]string{
		"HOME":                            home,
		"XDG_CONFIG_HOME":                 filepath.Join(home, "xdg"),
		"OPENCODE_DISABLE_PROJECT_CONFIG": "1",
	})
	require.Equal(t, []string{
		filepath.Join(home, "xdg", "opencode"),
		filepath.Join(home, ".opencode"),
	}, dirsDisabled)
}

// --- `opencode run` fallback transport tests ---

func TestOpencodeRunFallbackTransport(t *testing.T) {
	home := setupOpencodeTestEnv(t)
	binDir := filepath.Join(home, "fake-bin")
	t.Setenv("OPENCODE_BIN", writeFakeOpencodeWrapper(t, binDir))
	t.Setenv("OPENCODE_AGENT_TRANSPORT", "run")
	t.Setenv("OPENAI_API_KEY", "fixture-openai-key")
	ctx := context.Background()

	convDir := filepath.Join(home, "run-conv")
	s := NewOpencodeStrategy(provider.StaticDataDirProvider{DataDir: convDir}, nil, nil)
	defer s.Shutdown()

	require.False(t, s.SupportsStructuredOutput())

	var chunks []string
	var snapshots []types.ProviderUsageSnapshot
	err := s.ExecutePromptStreaming(ctx, "hello", "openai/gpt-5.4", func(c string) { chunks = append(chunks, c) }, &provider.StreamingCallbacks{
		OnProviderUsage: func(snap types.ProviderUsageSnapshot) { snapshots = append(snapshots, snap) },
	}, "", nil)
	require.NoError(t, err)
	require.Equal(t, []string{"fake response"}, chunks)
	require.Len(t, snapshots, 1)
	require.Equal(t, "openai", *snapshots[0].Subprovider)
	require.Equal(t, "api_key_usage", snapshots[0].Kind)
	require.Equal(t, int64(5), snapshots[0].SessionUsage.InputTokens)
	require.Equal(t, int64(6), snapshots[0].SessionUsage.OutputTokens)
	require.Equal(t, int64(3), snapshots[0].SessionUsage.CachedInputTokens)
	require.InDelta(t, 0.03, *snapshots[0].SessionUsage.TotalCostUSD, 1e-9)

	marker, err := os.ReadFile(filepath.Join(convDir, ".opencode_session"))
	require.NoError(t, err)
	require.Equal(t, "legacy", string(marker))
	require.True(t, s.HasNativeSessionSupport())

	// Missing session clears marker
	t.Setenv("OPENCODE_FAKE_MODE", "missing-session")
	err = s.ExecutePromptStreaming(ctx, "continue", "openai/gpt-5.4", func(string) {}, nil, "", nil)
	require.ErrorContains(t, err, "No conversation found with session ID: stale-opencode-session")
	require.False(t, pathExists(filepath.Join(convDir, ".opencode_session")))
	require.False(t, s.HasNativeSessionSupport())

	// Structured output unsupported on CLI transport
	err = s.ExecutePromptStreaming(ctx, "extract", "", func(string) {}, nil, "", &provider.RuntimeOptions{
		ResponseFormat: &types.ResponseFormat{Type: "json_schema", Schema: map[string]any{"type": "object"}},
	})
	var soErr *types.StructuredOutputError
	require.ErrorAs(t, err, &soErr)
	require.Equal(t, types.ErrCodeStructuredOutputUnsupported, soErr.Code)
}

// --- `opencode serve` HTTP + SSE App-Server tests ---

func TestOpencodeAppServerInteractiveForkCompactAndStructuredOutput(t *testing.T) {
	home := setupOpencodeTestEnv(t)
	binDir := filepath.Join(home, "fake-bin")
	t.Setenv("OPENCODE_BIN", writeFakeOpencodeWrapper(t, binDir))
	t.Setenv("OPENCODE_AGENT_TRANSPORT", "app-server")
	t.Setenv("OPENAI_API_KEY", "test-key")
	reqPath := filepath.Join(home, "opencode-reqs.jsonl")
	t.Setenv("OPENCODE_FAKE_REQUESTS_PATH", reqPath)
	ctx := context.Background()

	defaultDir := filepath.Join(home, "default-data")
	convDir := filepath.Join(home, "conv-data")
	s := NewOpencodeStrategy(provider.StaticDataDirProvider{
		DataDir:        convDir,
		DefaultDataDir: defaultDir,
		ConversationID: "conversation-a",
	}, nil, nil)
	defer s.Shutdown()

	require.True(t, s.SupportsStructuredOutput())

	var chunks, reasoning []string
	var plans []any
	var tools []provider.ToolProgressUpdate
	var usageSnaps []types.ProviderUsageSnapshot

	err := s.ExecutePromptStreaming(ctx, "hello progress-probe", "openai/gpt-5.4",
		func(c string) { chunks = append(chunks, c) },
		&provider.StreamingCallbacks{
			OnReasoningChunk: func(c string) { reasoning = append(reasoning, c) },
			OnPlan:           func(p any) { plans = append(plans, p) },
			OnToolProgress:   func(tp provider.ToolProgressUpdate) { tools = append(tools, tp) },
			OnProviderUsage:  func(snap types.ProviderUsageSnapshot) { usageSnaps = append(usageSnaps, snap) },
			AskQuestions: func(_ context.Context, qs []types.FormQuestion) ([][]string, error) {
				require.Len(t, qs, 1)
				require.Equal(t, "Choose", qs[0].Prompt)
				return [][]string{{"A"}}, nil
			},
		}, "", &provider.RuntimeOptions{Effort: "auto"})
	require.NoError(t, err)

	require.Equal(t, "fake app-server response", strings.Join(chunks, ""))
	require.Contains(t, strings.Join(reasoning, ""), "thinking")
	require.Len(t, plans, 1)
	require.Len(t, tools, 2)
	require.Equal(t, "running", tools[0].Status)
	require.Equal(t, "completed", tools[1].Status)
	require.Len(t, usageSnaps, 1)
	require.Equal(t, int64(3), usageSnaps[0].SessionUsage.InputTokens)
	require.Equal(t, int64(2), usageSnaps[0].SessionUsage.CachedInputTokens)
	require.InDelta(t, 0.02, *usageSnaps[0].SessionUsage.TotalCostUSD, 1e-9)

	marker, err := os.ReadFile(filepath.Join(convDir, ".opencode_session"))
	require.NoError(t, err)
	require.Equal(t, "ses_fakeOpenCodeSession", string(marker))
	require.True(t, s.SessionReady())
	require.True(t, pathExists(filepath.Join(defaultDir, "opencode_workspace", "opencode.json")))
	require.False(t, pathExists(filepath.Join(convDir, "opencode_workspace")))

	rawReqs, _ := os.ReadFile(reqPath)
	require.Contains(t, string(rawReqs), `"answers":[["A"]]`)
	require.NotContains(t, string(rawReqs), `"variant"`)

	// Native Fork & Compact
	forked, err := s.ForkSession(ctx, "openai/gpt-5.4")
	require.NoError(t, err)
	require.Equal(t, "ses_forked", forked)
	require.NoError(t, s.CompactSession(ctx, "openai/gpt-5.4"))
	marker, _ = os.ReadFile(filepath.Join(convDir, ".opencode_session"))
	require.Equal(t, "ses_fakeOpenCodeSession", string(marker))

	// Structured output across json & null responses
	rf := &types.ResponseFormat{Type: "json_schema", Schema: map[string]any{"type": "object"}}
	for _, respMode := range []string{"json", "null"} {
		t.Setenv("OPENCODE_FAKE_MESSAGE_RESPONSE", respMode)
		var structured any
		err := s.ExecutePromptStreaming(ctx, "extract", "openai/gpt-5.4", func(string) {}, &provider.StreamingCallbacks{
			OnStructuredOutput: func(v any) { structured = v },
		}, "", &provider.RuntimeOptions{ResponseFormat: rf, Effort: "high"})
		require.NoError(t, err)
		require.Equal(t, map[string]any{"answer": "ok"}, structured)
	}
	rawReqs, err = os.ReadFile(reqPath)
	require.NoError(t, err)
	require.Contains(t, string(rawReqs), `"variant":"high"`)
}

func TestOpencodeAppServerLifecycleReuseRestartInterruptAndFiltering(t *testing.T) {
	home := setupOpencodeTestEnv(t)
	binDir := filepath.Join(home, "fake-bin")
	t.Setenv("OPENCODE_BIN", writeFakeOpencodeWrapper(t, binDir))
	t.Setenv("OPENCODE_AGENT_TRANSPORT", "app-server")
	t.Setenv("OPENAI_API_KEY", "test-key")
	ctx := context.Background()

	// 1. Reuse one warm server across two strategy instances sharing OpencodeAppServer + 6 turns with part-before-user-no-mode
	reqPath := filepath.Join(home, "reuse-reqs.jsonl")
	t.Setenv("OPENCODE_FAKE_REQUESTS_PATH", reqPath)
	t.Setenv("OPENCODE_FAKE_EVENT_ORDER", "part-before-user-no-mode")
	t.Setenv("OPENCODE_FAKE_MESSAGE", "per-turn")
	t.Setenv("OPENCODE_APP_SERVER_TURN_TIMEOUT_MS", "2000")

	sharedServer := NewOpencodeAppServer()
	defer sharedServer.Stop()
	dataDir := provider.StaticDataDirProvider{
		DataDir:        filepath.Join(home, "reuse-conv"),
		ConversationID: "reuse",
	}
	s1 := NewOpencodeStrategy(dataDir, sharedServer, nil)
	s2 := NewOpencodeStrategy(dataDir, sharedServer, nil)

	for turn := 1; turn <= 6; turn++ {
		st := s1
		if turn%2 == 0 {
			st = s2
		}
		var chunks []string
		err := st.ExecutePromptStreaming(ctx, fmt.Sprintf("Follow-up %d", turn), "openai/gpt-4o-mini", func(c string) { chunks = append(chunks, c) }, nil, "", nil)
		require.NoError(t, err)
		require.Equal(t, fmt.Sprintf("reply-%d", turn), strings.Join(chunks, ""))
		if turn == 1 {
			// Idle InterruptAgent must leave warm server reusable
			s1.InterruptAgent()
			s1.ResetStreamInterrupted()
		}
	}

	reqs := readJSONL(t, reqPath)
	var pids []int
	for _, r := range reqs {
		if r["type"] == "spawn" {
			pids = append(pids, int(r["pid"].(float64)))
		}
		if r["path"] != nil {
			require.Equal(t, "close", r["connection"])
		}
	}
	require.Len(t, pids, 1)

	// 2. Restart on model change, MCP config change, and crashed server
	require.NoError(t, s1.ExecutePromptStreaming(ctx, "new model", "openai/gpt-5.4", func(string) {}, nil, "", nil))
	reqs = readJSONL(t, reqPath)
	pids = nil
	for _, r := range reqs {
		if r["type"] == "spawn" {
			pids = append(pids, int(r["pid"].(float64)))
		}
	}
	require.Len(t, pids, 2)

	// Crash server with SIGKILL -> next turn spawns fresh server and resumes session
	require.NoError(t, syscall.Kill(pids[1], syscall.SIGKILL))
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !sharedServer.current.proc.IsRunning() {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	require.NoError(t, s1.ExecutePromptStreaming(ctx, "after crash", "openai/gpt-5.4", func(string) {}, nil, "", nil))
	reqs = readJSONL(t, reqPath)
	spawnCount := 0
	for _, r := range reqs {
		if r["type"] == "spawn" {
			spawnCount++
		}
	}
	require.Equal(t, 3, spawnCount)

	// 3. Interrupt active turn sends /abort and rejects with ErrInterrupted
	sharedServer.Stop()
	intReqs := filepath.Join(home, "interrupt-reqs.jsonl")
	t.Setenv("OPENCODE_FAKE_REQUESTS_PATH", intReqs)
	t.Setenv("OPENCODE_FAKE_EVENT_ORDER", "")
	t.Setenv("OPENCODE_FAKE_MESSAGE", "partial")
	t.Setenv("OPENCODE_FAKE_MESSAGE_RESPONSE", "second-turn-hangs")
	t.Setenv("OPENCODE_APP_SERVER_TURN_TIMEOUT_MS", "5000")

	sInt := NewOpencodeStrategy(provider.StaticDataDirProvider{
		DataDir:        filepath.Join(home, "int-conv"),
		ConversationID: "int",
	}, nil, nil)
	defer sInt.Shutdown()

	require.NoError(t, sInt.ExecutePromptStreaming(ctx, "first", "openai/gpt-4o-mini", func(string) {}, nil, "", nil))
	gotOut := make(chan struct{}, 1)
	errCh := make(chan error, 1)
	go func() {
		errCh <- sInt.ExecutePromptStreaming(ctx, "second", "openai/gpt-4o-mini", func(string) {
			select {
			case gotOut <- struct{}{}:
			default:
			}
		}, nil, "", nil)
	}()
	select {
	case <-gotOut:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for visible output before interrupt")
	}
	sInt.InterruptAgent()
	require.True(t, provider.IsInterrupted(<-errCh))
	rawIntReqs, _ := os.ReadFile(intReqs)
	require.Contains(t, string(rawIntReqs), `"type":"abort"`)

	// 4. SteerAgent queues without interrupting and prepends [Operator Interruption]
	steerReqs := filepath.Join(home, "steer-reqs.jsonl")
	t.Setenv("OPENCODE_FAKE_REQUESTS_PATH", steerReqs)
	t.Setenv("OPENCODE_FAKE_MESSAGE_RESPONSE", "")
	t.Setenv("OPENCODE_FAKE_MESSAGE", "steered reply")
	sSteer := NewOpencodeStrategy(provider.StaticDataDirProvider{
		DataDir:        filepath.Join(home, "steer-conv"),
		ConversationID: "steer",
	}, nil, nil)
	defer sSteer.Shutdown()
	res, err := sSteer.SteerAgent(ctx, "adjust course", true, false)
	require.NoError(t, err)
	require.Equal(t, provider.SteerQueued, res)
	require.NoError(t, sSteer.ExecutePromptStreaming(ctx, "continue", "openai/gpt-5.4", func(string) {}, nil, "", nil))
	rawSteerReqs, _ := os.ReadFile(steerReqs)
	require.Contains(t, string(rawSteerReqs), "[Operator Interruption]")
	require.Contains(t, string(rawSteerReqs), "adjust course")

	// 5. SSE edge cases: snapshot-first dedup, hang-after-events, replayed stale events, structured-session-quota, plain-provider-error redaction
	t.Setenv("OPENCODE_FAKE_EVENT_ORDER", "snapshot-first")
	t.Setenv("OPENCODE_FAKE_REPLAY_PREVIOUS_EVENTS", "1")
	t.Setenv("OPENCODE_FAKE_MESSAGE", "clean current response")
	sSnap := NewOpencodeStrategy(provider.StaticDataDirProvider{DataDir: filepath.Join(home, "snap-conv")}, nil, nil)
	defer sSnap.Shutdown()
	var snapChunks []string
	require.NoError(t, sSnap.ExecutePromptStreaming(ctx, "unique-secret-prompt", "openai/gpt-5.4", func(c string) { snapChunks = append(snapChunks, c) }, nil, "", nil))
	require.Equal(t, "clean current response", strings.Join(snapChunks, ""))

	t.Setenv("OPENCODE_FAKE_EVENT_ORDER", "")
	t.Setenv("OPENCODE_FAKE_REPLAY_PREVIOUS_EVENTS", "")
	t.Setenv("OPENCODE_FAKE_MESSAGE_RESPONSE", "hang-after-events")
	t.Setenv("OPENCODE_FAKE_MESSAGE", "sse post hang response")
	sHang := NewOpencodeStrategy(provider.StaticDataDirProvider{DataDir: filepath.Join(home, "hang-conv")}, nil, nil)
	defer sHang.Shutdown()
	var hangChunks []string
	require.NoError(t, sHang.ExecutePromptStreaming(ctx, "hello", "openai/gpt-5.4", func(c string) { hangChunks = append(hangChunks, c) }, nil, "", nil))
	require.Equal(t, "sse post hang response", strings.Join(hangChunks, ""))

	t.Setenv("OPENCODE_FAKE_MESSAGE_RESPONSE", "structured-session-quota")
	sQuota := NewOpencodeStrategy(provider.StaticDataDirProvider{DataDir: filepath.Join(home, "quota-conv")}, nil, nil)
	defer sQuota.Shutdown()
	err = sQuota.ExecutePromptStreaming(ctx, "hello", "google/gemini-2.5-flash-lite", func(string) {}, nil, "", nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "OpenCode provider quota/rate limit exhausted")
	require.NotContains(t, err.Error(), "prompt-body-that-must-not-leak")
	require.NotContains(t, err.Error(), "sk-test-secret")

	t.Setenv("OPENCODE_FAKE_MESSAGE_RESPONSE", "provider-log-credits-exhausted")
	sCredits := NewOpencodeStrategy(provider.StaticDataDirProvider{DataDir: filepath.Join(home, "credits-conv")}, nil, nil)
	defer sCredits.Shutdown()
	err = sCredits.ExecutePromptStreaming(ctx, "hello", "openai/gpt-4o-mini", func(string) {}, nil, "", nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "OpenCode provider quota/rate limit exhausted")

	t.Setenv("OPENCODE_FAKE_MESSAGE_RESPONSE", "plain-provider-error")
	t.Setenv("ANTHROPIC_API_KEY", "configured-opaque-value")
	nativeAuthDir := filepath.Join(home, "plain-auth")
	t.Setenv("SESSION_DIR", nativeAuthDir)
	require.NoError(t, os.MkdirAll(nativeAuthDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(nativeAuthDir, "auth.json"), []byte(`{"openai":{"type":"oauth","access":"native-opaque-value"}}`), 0o600))
	sPlain := NewOpencodeStrategy(provider.StaticDataDirProvider{DataDir: filepath.Join(home, "plain-conv")}, nil, nil)
	defer sPlain.Shutdown()
	err = sPlain.ExecutePromptStreaming(ctx, "hello", "openai/gpt-5.4", func(string) {}, nil, "", nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "OpenCode provider app-server request failed")
	require.Contains(t, err.Error(), "helper exit code 127; Bearer [redacted]; x-api-key=[redacted]; configured [redacted]; native [redacted]")
	for _, hidden := range []string{"private-token-value", "header-key-value", "configured-opaque-value", "native-opaque-value", "too-far"} {
		require.NotContains(t, err.Error(), hidden)
	}
}

func TestOpencodeTurnEndsAfterSilenceAndNotAfterAge(t *testing.T) {
	const timeout = 200 * time.Millisecond
	toolEvent := func(status string) string {
		return fmt.Sprintf(`{"type":"message.part.updated","properties":{"part":{"id":"prt_tool","sessionID":"ses_1","messageID":"msg_1","type":"tool","tool":"bash","state":{"status":%q}}}}`, status)
	}
	const textEvent = `{"type":"message.part.delta","properties":{"sessionID":"ses_1","messageID":"msg_1","partID":"prt_text","field":"text","delta":"working "}}`

	start := func() (*OpencodeStrategy, *openCodeEventState, chan error) {
		s := NewOpencodeStrategy(provider.StaticDataDirProvider{DataDir: t.TempDir()}, nil, nil)
		state := newOpenCodeEventState(resolvedAppServerTurn{}, "work", nil, nil)
		state.sessionID = "ses_1"
		state.messagePostStarted = true
		state.currentAssistantIDs["msg_1"] = true
		ended := make(chan error, 1)
		go func() { ended <- s.waitForAppServerTurnEvents(context.Background(), state, timeout, true) }()
		return s, state, ended
	}
	requireRunning := func(ended chan error) {
		t.Helper()
		select {
		case err := <-ended:
			t.Fatalf("the turn ended while it was busy: %v", err)
		default:
		}
	}
	requireTimeout := func(ended chan error) {
		t.Helper()
		select {
		case err := <-ended:
			var timeoutErr *OpenCodeAppServerTurnTimeoutError
			require.ErrorAs(t, err, &timeoutErr)
		case <-time.After(5 * time.Second):
			t.Fatal("a silent turn did not end")
		}
	}

	t.Run("output keeps the turn going", func(t *testing.T) {
		s, state, ended := start()
		for range 20 {
			time.Sleep(timeout / 5)
			s.handleOpenCodeEvent(state, textEvent)
		}
		requireRunning(ended)
		requireTimeout(ended)
	})

	t.Run("a silent tool keeps the turn going", func(t *testing.T) {
		s, state, ended := start()
		s.handleOpenCodeEvent(state, toolEvent("running"))
		time.Sleep(4 * timeout)
		requireRunning(ended)
		s.handleOpenCodeEvent(state, toolEvent("completed"))
		requireTimeout(ended)
	})
}

// --- OpenRouter & DeepSeek Provider Usage Refresh tests ---

func TestOpencodeProviderUsageOpenRouterAndDeepSeek(t *testing.T) {
	home := setupOpencodeTestEnv(t)
	ctx := context.Background()

	// Preserve package-level base URLs
	origOR, origDS := openRouterBaseURL, deepseekBaseURL
	defer func() {
		usageClientMu.Lock()
		openRouterBaseURL = origOR
		deepseekBaseURL = origDS
		usageClientMu.Unlock()
	}()

	// 1. OpenRouter test server
	var mu sync.Mutex
	keyStatus := 200
	creditsStatus := 403
	var keyBody any = map[string]any{"data": map[string]any{"limit": 20, "usage": 18, "limit_remaining": 2, "is_free_tier": false}}
	var creditsBody any
	var requestedPaths []string

	orServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requestedPaths = append(requestedPaths, r.URL.Path)
		ks, cs, kb, cb := keyStatus, creditsStatus, keyBody, creditsBody
		mu.Unlock()

		require.Equal(t, "Bearer fixture-openrouter-key", r.Header.Get("Authorization"))
		if strings.HasSuffix(r.URL.Path, "/credits") {
			w.WriteHeader(cs)
			if cs == 200 {
				_ = json.NewEncoder(w).Encode(cb)
			}
			return
		}
		w.WriteHeader(ks)
		if ks == 200 {
			_ = json.NewEncoder(w).Encode(kb)
		}
	}))
	defer orServer.Close()

	usageClientMu.Lock()
	openRouterBaseURL = orServer.URL
	usageClientMu.Unlock()

	t.Setenv("OPENROUTER_API_KEY", "fixture-openrouter-key")
	s := NewOpencodeStrategy(nil, nil, nil)

	// Child key with 403 credits
	snap, err := s.RefreshProviderUsage(ctx, nil, nil)
	require.NoError(t, err)
	require.Equal(t, "prepaid_balance", snap.Kind)
	require.Equal(t, "openrouter", *snap.Subprovider)
	require.InDelta(t, 2.0, *snap.Balance.Remaining, 1e-9)
	require.InDelta(t, 20.0, *snap.Balance.Limit, 1e-9)
	require.InDelta(t, 18.0, *snap.Balance.Used, 1e-9)
	require.False(t, snap.Balance.Unlimited)
	require.Equal(t, "warning", snap.Status) // 2/20 = 0.10 <= 0.15

	// Uncapped key (limit: null) + wallet credits + free-tier flag
	mu.Lock()
	creditsStatus = 200
	keyBody = map[string]any{"data": map[string]any{"limit": nil, "limit_remaining": nil, "is_free_tier": true}}
	creditsBody = map[string]any{"data": map[string]any{"total_credits": 20, "total_usage": 19}}
	mu.Unlock()

	snap, err = s.RefreshProviderUsage(ctx, nil, nil)
	require.NoError(t, err)
	require.True(t, snap.Balance.IsFreeTier)
	require.False(t, snap.Balance.Unlimited)
	require.Nil(t, snap.Balance.Limit)
	require.InDelta(t, 1.0, *snap.Balance.Remaining, 1e-9)

	// Exhausted wallet
	mu.Lock()
	creditsBody = map[string]any{"data": map[string]any{"total_credits": 20, "total_usage": 20}}
	mu.Unlock()
	snap, err = s.RefreshProviderUsage(ctx, nil, nil)
	require.NoError(t, err)
	require.Equal(t, "exhausted", snap.Status)
	require.InDelta(t, 0.0, *snap.Balance.Remaining, 1e-9)

	// Uncapped key with 403 credits -> unlimited: true, remaining: nil
	mu.Lock()
	creditsStatus = 403
	keyBody = map[string]any{"data": map[string]any{"limit": nil, "usage": 8, "limit_remaining": nil}}
	mu.Unlock()
	snap, err = s.RefreshProviderUsage(ctx, nil, nil)
	require.NoError(t, err)
	require.True(t, snap.Balance.Unlimited)
	require.Nil(t, snap.Balance.Remaining)

	// NaN / Infinity strings produce nil balance safely
	mu.Lock()
	creditsStatus = 200
	keyBody = map[string]any{"data": map[string]any{"limit": "NaN", "usage": "Infinity", "limit_remaining": "Infinity"}}
	creditsBody = map[string]any{"data": map[string]any{"total_credits": "Infinity", "total_usage": "NaN"}}
	mu.Unlock()
	snap, err = s.RefreshProviderUsage(ctx, nil, nil)
	require.NoError(t, err)
	require.Nil(t, snap.Balance)

	// 401 -> auth_required
	mu.Lock()
	keyStatus = 401
	creditsStatus = 401
	mu.Unlock()
	snap, err = s.RefreshProviderUsage(ctx, nil, nil)
	require.NoError(t, err)
	require.Equal(t, "auth_required", snap.Status)

	// 2. DeepSeek test server
	_ = os.Unsetenv("OPENROUTER_API_KEY")
	t.Setenv("DEEPSEEK_API_KEY", "fixture-deepseek-key")

	dsStatus := 200
	var dsBody any = map[string]any{
		"balance_infos": []any{
			map[string]any{"currency": "CNY", "total_balance": "12.25", "granted_balance": "2.25", "topped_up_balance": "10"},
			map[string]any{"currency": "USD", "total_balance": "0"},
		},
	}
	dsCalls := 0
	dsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		dsCalls++
		st, b := dsStatus, dsBody
		mu.Unlock()
		if st == 401 {
			w.WriteHeader(401)
			_, _ = w.Write([]byte("Authorization: Bearer fixture-deepseek-key"))
			return
		}
		w.WriteHeader(st)
		_ = json.NewEncoder(w).Encode(b)
	}))
	defer dsServer.Close()

	usageClientMu.Lock()
	deepseekBaseURL = dsServer.URL
	usageClientMu.Unlock()

	// Prefers funded CNY when USD=0
	snap, err = s.RefreshProviderUsage(ctx, nil, nil)
	require.NoError(t, err)
	require.Equal(t, "deepseek", *snap.Subprovider)
	require.Equal(t, "CNY", snap.Balance.Currency)
	require.InDelta(t, 12.25, *snap.Balance.Remaining, 1e-9)
	require.InDelta(t, 2.25, *snap.Balance.Granted, 1e-9)
	require.InDelta(t, 10.0, *snap.Balance.ToppedUp, 1e-9)

	// Prefers USD when both funded
	mu.Lock()
	dsBody = map[string]any{
		"balance_infos": []any{
			map[string]any{"currency": "CNY", "total_balance": "12.25"},
			map[string]any{"currency": "USD", "total_balance": "5.10"},
		},
	}
	mu.Unlock()
	snap, err = s.RefreshProviderUsage(ctx, nil, nil)
	require.NoError(t, err)
	require.Equal(t, "USD", snap.Balance.Currency)
	require.InDelta(t, 5.10, *snap.Balance.Remaining, 1e-9)

	// is_available: false -> exhausted even with empty balance_infos
	mu.Lock()
	dsBody = map[string]any{"is_available": false, "balance_infos": []any{}}
	mu.Unlock()
	snap, err = s.RefreshProviderUsage(ctx, nil, nil)
	require.NoError(t, err)
	require.Equal(t, "exhausted", snap.Status)
	require.Nil(t, snap.Balance)

	// 401 discards body containing credentials
	mu.Lock()
	dsStatus = 401
	mu.Unlock()
	snap, err = s.RefreshProviderUsage(ctx, nil, nil)
	require.NoError(t, err)
	require.Equal(t, "auth_required", snap.Status)
	b, _ := json.Marshal(snap)
	require.NotContains(t, string(b), "fixture-deepseek-key")
	require.NotContains(t, string(b), "Authorization")

	// Custom baseURL never hits balance endpoint
	callsBefore := dsCalls
	t.Setenv("OPENCODE_CONFIG_CONTENT", `{"provider":{"deepseek":{"options":{"baseURL":"https://proxy.example"}}}}`)
	snap, err = s.RefreshProviderUsage(ctx, nil, &provider.UsageRefreshContext{Model: "deepseek/deepseek-chat"})
	require.NoError(t, err)
	require.Equal(t, "api_key_usage", snap.Kind)
	require.Equal(t, "healthy", snap.Status)
	require.Nil(t, snap.Balance)
	require.Equal(t, callsBefore, dsCalls)

	// Non-balance providers never send keys to balance endpoints
	_ = os.Unsetenv("DEEPSEEK_API_KEY")
	_ = os.Unsetenv("OPENCODE_CONFIG_CONTENT")
	sessDir := filepath.Join(home, "non-balance")
	t.Setenv("SESSION_DIR", sessDir)
	require.NoError(t, os.MkdirAll(sessDir, 0o755))
	for _, prov := range []string{"anthropic", "openai", "gemini", "custom-anthropic", "custom-openai-compatible", "custom-gemini"} {
		require.NoError(t, os.WriteFile(filepath.Join(sessDir, "auth.json"), []byte(fmt.Sprintf(`{"api_key":"k","provider":%q}`, prov)), 0o600))
		snap, err := s.RefreshProviderUsage(ctx, nil, nil)
		require.NoError(t, err)
		require.Equal(t, prov, *snap.Subprovider)
		require.Equal(t, "api_key_usage", snap.Kind)
		require.Nil(t, snap.Balance)
		require.Equal(t, "healthy", snap.Status)
	}
}

func TestOpencodeHTTPAppServerProcessAndEdgeCases(t *testing.T) {
	home := setupOpencodeTestEnv(t)
	binDir := filepath.Join(home, "fake-bin")
	fakeBin := writeFakeOpencodeWrapper(t, binDir)
	t.Setenv("OPENCODE_BIN", fakeBin)
	t.Setenv("OPENCODE_AGENT_TRANSPORT", "app-server")
	t.Setenv("OPENAI_API_KEY", "test-key")
	ctx := context.Background()

	// 1. HTTPAppServerProcess unit checks: BaseURL before start, stalled health timeout
	stalled := NewHTTPAppServerProcess(fakeBin, func(port int) []string {
		return []string{"serve", "--hostname", "127.0.0.1", "--port", strconv.Itoa(port)}
	}, HTTPAppServerOptions{
		Env:                   append(os.Environ(), "OPENCODE_FAKE_MODE=stall-health"),
		StartupTimeout:        120 * time.Millisecond,
		HealthRequestTimeout:  40 * time.Millisecond,
		TerminateProcessGroup: true,
	})
	_, err := stalled.BaseURL()
	require.ErrorContains(t, err, "has not started")
	err = stalled.Start(ctx)
	require.ErrorContains(t, err, "Timed out waiting for HTTP app-server health")
	require.False(t, stalled.IsRunning())

	// 2. Stalled reused server replaced cleanly on session check without exit failing turn
	stallReqs := filepath.Join(home, "stall-reqs.jsonl")
	t.Setenv("OPENCODE_FAKE_REQUESTS_PATH", stallReqs)
	t.Setenv("OPENCODE_FAKE_MODE", "first-server-stalls-session-check")
	t.Setenv("OPENCODE_FAKE_MESSAGE", "per-turn")
	sStall := NewOpencodeStrategy(provider.StaticDataDirProvider{
		DataDir:        filepath.Join(home, "stall-conv"),
		ConversationID: "stall",
	}, nil, nil)
	defer sStall.Shutdown()
	var stallChunks []string
	require.NoError(t, sStall.ExecutePromptStreaming(ctx, "turn 1", "openai/gpt-4o-mini", func(c string) { stallChunks = append(stallChunks, c) }, nil, "", nil))
	require.NoError(t, sStall.ExecutePromptStreaming(ctx, "turn 2", "openai/gpt-4o-mini", func(c string) { stallChunks = append(stallChunks, c) }, nil, "", nil))
	require.Equal(t, "reply-1reply-1", strings.Join(stallChunks, ""))

	// 3. Question reject when no AskQuestions callback provided
	rejectReqs := filepath.Join(home, "reject-reqs.jsonl")
	t.Setenv("OPENCODE_FAKE_MODE", "")
	t.Setenv("OPENCODE_FAKE_MESSAGE", "after reject")
	t.Setenv("OPENCODE_FAKE_REQUESTS_PATH", rejectReqs)
	sRej := NewOpencodeStrategy(provider.StaticDataDirProvider{DataDir: filepath.Join(home, "reject-conv")}, nil, nil)
	defer sRej.Shutdown()
	require.NoError(t, sRej.ExecutePromptStreaming(ctx, "hello progress-probe", "openai/gpt-5.4", func(string) {}, nil, "", nil))
	rawRej, _ := os.ReadFile(rejectReqs)
	require.Contains(t, string(rawRej), "/question/q1/reject")

	// 4. Synchronous /message response edge cases: null-before-events, response-before-idle, response-before-session-error, output-no-idle, empty-no-idle, missing-session
	t.Setenv("OPENCODE_FAKE_REQUESTS_PATH", "")
	t.Setenv("OPENCODE_FAKE_MESSAGE_RESPONSE", "null-before-events")
	t.Setenv("OPENCODE_FAKE_MESSAGE", "delayed sse response")
	sNullBefore := NewOpencodeStrategy(provider.StaticDataDirProvider{DataDir: filepath.Join(home, "null-before")}, nil, nil)
	defer sNullBefore.Shutdown()
	var c1 []string
	require.NoError(t, sNullBefore.ExecutePromptStreaming(ctx, "hello", "openai/gpt-5.4", func(c string) { c1 = append(c1, c) }, nil, "", nil))
	require.Equal(t, "delayed sse response", strings.Join(c1, ""))

	t.Setenv("OPENCODE_FAKE_MESSAGE_RESPONSE", "response-before-idle")
	t.Setenv("OPENCODE_FAKE_MESSAGE", "json response before idle")
	sRespIdle := NewOpencodeStrategy(provider.StaticDataDirProvider{DataDir: filepath.Join(home, "resp-idle")}, nil, nil)
	defer sRespIdle.Shutdown()
	started := time.Now()
	var c2 []string
	require.NoError(t, sRespIdle.ExecutePromptStreaming(ctx, "hello", "openai/gpt-5.4", func(c string) { c2 = append(c2, c) }, nil, "", nil))
	require.Equal(t, "json response before idle", strings.Join(c2, ""))
	require.GreaterOrEqual(t, time.Since(started), 50*time.Millisecond)

	t.Setenv("OPENCODE_FAKE_MESSAGE_RESPONSE", "response-before-session-error")
	t.Setenv("OPENCODE_FAKE_MESSAGE", "json before err")
	sRespErr := NewOpencodeStrategy(provider.StaticDataDirProvider{DataDir: filepath.Join(home, "resp-err")}, nil, nil)
	defer sRespErr.Shutdown()
	err = sRespErr.ExecutePromptStreaming(ctx, "hello", "openai/gpt-5.4", func(string) {}, nil, "", nil)
	require.ErrorContains(t, err, "delayed provider failure")

	t.Setenv("OPENCODE_FAKE_MESSAGE_RESPONSE", "output-no-idle")
	t.Setenv("OPENCODE_FAKE_MESSAGE", "partial output without idle")
	t.Setenv("OPENCODE_APP_SERVER_TURN_TIMEOUT_MS", "80")
	sNoIdle := NewOpencodeStrategy(provider.StaticDataDirProvider{DataDir: filepath.Join(home, "no-idle")}, nil, nil)
	defer sNoIdle.Shutdown()
	err = sNoIdle.ExecutePromptStreaming(ctx, "hello", "openai/gpt-5.4", func(string) {}, nil, "", nil)
	require.ErrorContains(t, err, "no session.idle or session.error received after assistant output")

	t.Setenv("OPENCODE_FAKE_MESSAGE_RESPONSE", "slow-tool")
	t.Setenv("OPENCODE_FAKE_MESSAGE", "after a slow tool")
	t.Setenv("OPENCODE_APP_SERVER_TURN_TIMEOUT_MS", "300")
	sSlow := NewOpencodeStrategy(provider.StaticDataDirProvider{DataDir: filepath.Join(home, "slow-tool")}, nil, nil)
	defer sSlow.Shutdown()
	var c3 []string
	require.NoError(t, sSlow.ExecutePromptStreaming(ctx, "hello", "openai/gpt-5.4", func(c string) { c3 = append(c3, c) }, nil, "", nil))
	require.Equal(t, "after a slow tool", strings.Join(c3, ""))
	require.True(t, sSlow.HasNativeSessionSupport())

	t.Setenv("OPENCODE_APP_SERVER_TURN_TIMEOUT_MS", "80")
	t.Setenv("OPENCODE_FAKE_MESSAGE_RESPONSE", "empty-no-idle")
	emptyConv := filepath.Join(home, "empty-no-idle")
	require.NoError(t, os.MkdirAll(emptyConv, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(emptyConv, ".opencode_session"), []byte("ses_existing"), 0o600))
	sEmpty := NewOpencodeStrategy(provider.StaticDataDirProvider{DataDir: emptyConv}, nil, nil)
	defer sEmpty.Shutdown()
	err = sEmpty.ExecutePromptStreaming(ctx, "hello", "openai/gpt-5.4", func(string) {}, nil, "", nil)
	require.ErrorContains(t, err, "OpenCode app-server turn timed out after 80ms")
	require.False(t, pathExists(filepath.Join(emptyConv, ".opencode_session")))
	require.False(t, sEmpty.HasNativeSessionSupport())

	// Missing session on app-server clears marker
	t.Setenv("OPENCODE_FAKE_MESSAGE_RESPONSE", "")
	t.Setenv("OPENCODE_APP_SERVER_TURN_TIMEOUT_MS", "2000")
	t.Setenv("OPENCODE_FAKE_MODE", "missing-session")
	staleConv := filepath.Join(home, "stale-app-conv")
	require.NoError(t, os.MkdirAll(staleConv, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(staleConv, ".opencode_session"), []byte("ses_staleOpenCodeSession"), 0o600))
	sStale := NewOpencodeStrategy(provider.StaticDataDirProvider{DataDir: staleConv}, nil, nil)
	defer sStale.Shutdown()
	err = sStale.ExecutePromptStreaming(ctx, "hello", "openai/gpt-5.4", func(string) {}, nil, "", nil)
	require.ErrorContains(t, err, "No conversation found with session ID: ses_staleOpenCodeSession")
	require.False(t, pathExists(filepath.Join(staleConv, ".opencode_session")))
}

func TestCloseWhilePreparingServerCancelsTheLaunch(t *testing.T) {
	preparing, resume := make(chan struct{}), make(chan struct{})
	p := NewHTTPAppServerProcess(filepath.Join(t.TempDir(), "must-not-run"), func(int) []string {
		close(preparing)
		<-resume
		return nil
	}, HTTPAppServerOptions{TerminateProcessGroup: true})
	done := make(chan error, 1)
	go func() { done <- p.Start(context.Background()) }()
	select {
	case <-preparing:
	case err := <-done:
		t.Fatalf("startup never reached argument preparation: %v", err)
	case <-time.After(time.Second):
		t.Fatal("startup stalled")
	}
	require.ErrorContains(t, p.Start(context.Background()), "starting")
	p.Close()
	close(resume)
	select {
	case err := <-done:
		require.ErrorContains(t, err, "was stopped")
	case <-time.After(time.Second):
		t.Fatal("stopped startup did not return")
	}
	require.False(t, p.IsRunning())
	require.ErrorContains(t, p.Start(context.Background()), "was stopped")
}

func TestOpenCodeEventStreamDisconnectIsNotSessionLoss(t *testing.T) {
	home := setupOpencodeTestEnv(t)
	t.Setenv("OPENCODE_BIN", writeFakeOpencodeWrapper(t, filepath.Join(home, "fake-bin")))
	t.Setenv("OPENCODE_AGENT_TRANSPORT", "app-server")
	t.Setenv("OPENAI_API_KEY", "test-key")
	t.Setenv("OPENCODE_FAKE_MODE", "drop-events")
	t.Setenv("OPENCODE_FAKE_MESSAGE_RESPONSE", "hang-after-events")
	t.Setenv("OPENCODE_APP_SERVER_TURN_TIMEOUT_MS", "1500")
	s := NewOpencodeStrategy(provider.StaticDataDirProvider{DataDir: home}, nil, nil)
	defer s.Shutdown()
	require.NoError(t, s.writeStoredSession("ses_existing"))
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	err := s.ExecutePromptStreaming(ctx, "hello", "openai/gpt-5.4", func(string) {}, nil, "", nil)
	require.ErrorContains(t, err, "event stream ended")
	require.Equal(t, "ses_existing", s.readStoredSession())
}

func TestOpenCodeInterleavedSnapshotsAndDeltas(t *testing.T) {
	for _, tc := range []struct{ events, want string }{
		{"AbC", "abc"}, {"BA", "ab"}, {"aBC", "abc"}, {"AAa", "a"}, {"abcABC", "abc"}, {"AbcdD", "abcd"},
	} {
		var text strings.Builder
		strategy := &OpencodeStrategy{}
		state := newOpenCodeEventState(resolvedAppServerTurn{}, "prompt", func(chunk string) { text.WriteString(chunk) }, nil)
		state.sessionID = "active"
		state.messagePostStarted = true
		state.messageRoleByID["msg"] = "assistant"
		state.currentAssistantIDs["msg"] = true
		for _, ev := range tc.events {
			if ev >= 'A' && ev <= 'D' {
				strategy.handleOpenCodePart(state, &openCodePart{SessionID: "active", MessageID: "msg", ID: "part", Type: "text", Text: "abcd"[:ev-'A'+1]})
			} else {
				strategy.handleOpenCodePartDelta(state, openCodeEventProps{SessionID: "active", MessageID: "msg", PartID: "part", Field: "text", Delta: string(ev)})
			}
		}
		require.Equal(t, tc.want, text.String(), tc.events)
	}
}

func TestStructuredNumbersSurviveServerMessage(t *testing.T) {
	const output = `{"scores":[9007199254740993,0.1234567890123456789]}`
	msg, ok := decodeOpenCodeMessage(json.RawMessage(`{"role":"assistant","structured":` + output + `}`))
	require.True(t, ok)
	require.True(t, msg.HasStructured)
	raw, err := json.Marshal(msg.Structured)
	require.NoError(t, err)
	require.Equal(t, output, string(raw))
}
