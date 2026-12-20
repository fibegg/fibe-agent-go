package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/types"
	"github.com/stretchr/testify/require"
)

func decodeNewlineResponses(t *testing.T, raw string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var obj map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &obj), "line=%q", line)
		out = append(out, obj)
	}
	return out
}

func frameContentLength(payload string) string {
	return fmt.Sprintf("Content-Length: %d\r\n\r\n%s", len(payload), payload)
}

func decodeFramedResponses(t *testing.T, raw []byte) []map[string]any {
	t.Helper()
	r := bufio.NewReader(bytes.NewReader(raw))
	var out []map[string]any
	for {
		body, mode, err := readNextMessage(r)
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		require.Equal(t, framingContentLength, mode)
		var obj map[string]any
		require.NoError(t, json.Unmarshal(body, &obj))
		out = append(out, obj)
	}
	return out
}

func TestStdioServer_ProtocolAndToolsList(t *testing.T) {
	t.Parallel()

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":null,"method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":"abc-123","method":"ping"}`,
		`{"jsonrpc":"2.0","id":null,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"nonexistent_tool","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"no_such_method"}`,
		`not valid json`,
	}, "\n") + "\n"

	var out bytes.Buffer
	err := RunStdioServerWithConfig(context.Background(), StdioServerConfig{
		In:          strings.NewReader(input),
		Out:         &out,
		ToolCallURL: "http://127.0.0.1:1/unused",
	})
	require.NoError(t, err)

	resps := decodeNewlineResponses(t, out.String())
	// notifications/initialized emits no response, so 10 lines -> 8 responses.
	require.Len(t, resps, 8)

	// 1. initialize
	require.Equal(t, float64(1), resps[0]["id"])
	initRes := resps[0]["result"].(map[string]any)
	require.Equal(t, "2024-11-05", initRes["protocolVersion"])
	require.Equal(t, map[string]any{"name": "fibe-agent-local", "version": "1.0.0"}, initRes["serverInfo"])
	require.Equal(t, map[string]any{"tools": map[string]any{"listChanged": false}}, initRes["capabilities"])

	// 2-4. ping preserves int, string, and null IDs
	require.Equal(t, float64(2), resps[1]["id"])
	require.Equal(t, map[string]any{}, resps[1]["result"])
	require.Equal(t, "abc-123", resps[2]["id"])
	require.Equal(t, map[string]any{}, resps[2]["result"])
	require.Nil(t, resps[3]["id"])
	require.Equal(t, map[string]any{}, resps[3]["result"])

	// 5. tools/list returns exact 7 tools
	require.Equal(t, float64(3), resps[4]["id"])
	listRes := resps[4]["result"].(map[string]any)
	tools := listRes["tools"].([]any)
	require.Len(t, tools, 7)

	names := make([]string, 0, len(tools))
	byName := make(map[string]map[string]any, len(tools))
	for _, raw := range tools {
		tool := raw.(map[string]any)
		n := tool["name"].(string)
		names = append(names, n)
		byName[n] = tool
	}
	require.Equal(t, []string{
		"ask_user",
		"confirm_action",
		"attach_file",
		"set_mode",
		"get_mode",
		"notify",
		"set_title",
	}, names)

	// Spot-check critical schema constraints matching local-mcp.server.ts
	attachSchema := byName["attach_file"]["inputSchema"].(map[string]any)
	require.Equal(t, false, attachSchema["additionalProperties"])
	require.Equal(t, []any{"path"}, attachSchema["required"])

	setModeProps := byName["set_mode"]["inputSchema"].(map[string]any)["properties"].(map[string]any)
	require.Equal(t, []any{"exploring", "casting", "overseeing", "build"}, setModeProps["mode"].(map[string]any)["enum"])

	askProps := byName["ask_user"]["inputSchema"].(map[string]any)["properties"].(map[string]any)
	require.Contains(t, askProps, "questions")
	require.Contains(t, askProps, "suggestions")
	require.Contains(t, askProps, "placeholder")

	// 6. unknown tool -> -32601
	require.Equal(t, float64(4), resps[5]["id"])
	errObj := resps[5]["error"].(map[string]any)
	require.Equal(t, float64(-32601), errObj["code"])
	require.Equal(t, "Unknown tool: nonexistent_tool", errObj["message"])

	// 7. unknown method -> -32601
	require.Equal(t, float64(5), resps[6]["id"])
	errObj = resps[6]["error"].(map[string]any)
	require.Equal(t, float64(-32601), errObj["code"])
	require.Equal(t, "Method not found: no_such_method", errObj["message"])

	// 8. invalid JSON -> -32700 Parse error
	require.Nil(t, resps[7]["id"])
	errObj = resps[7]["error"].(map[string]any)
	require.Equal(t, float64(-32700), errObj["code"])
	require.Equal(t, "Parse error", errObj["message"])
}

func TestStdioServer_ContentLengthFraming(t *testing.T) {
	t.Parallel()

	var receivedReq LocalToolCallRequest
	var receivedAuth string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedAuth = r.Header.Get("Authorization")
		require.NoError(t, json.NewDecoder(r.Body).Decode(&receivedReq))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(LocalToolCallResponse{
			RequestID: receivedReq.RequestID,
			OK:        true,
			Result:    map[string]any{"mode": "Casting..."},
		})
	}))
	defer ts.Close()

	initPayload := `{"jsonrpc":"2.0","id":1,"method":"initialize"}`
	callPayload := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"get_mode","arguments":{}}}`

	// Include Content-Type header on first message to verify multi-header LSP/MCP parsing.
	input := fmt.Sprintf("Content-Type: application/vscode-jsonrpc; charset=utf-8\r\nContent-Length: %d\r\n\r\n%s", len(initPayload), initPayload) +
		frameContentLength(callPayload)

	var out bytes.Buffer
	err := RunStdioServerWithConfig(context.Background(), StdioServerConfig{
		In:             strings.NewReader(input),
		Out:            &out,
		ToolCallURL:    ts.URL + "/api/local-tool-call",
		AuthToken:      "mcp-secret",
		ConversationID: "conv-1",
	})
	require.NoError(t, err)

	resps := decodeFramedResponses(t, out.Bytes())
	require.Len(t, resps, 2)
	require.Equal(t, float64(1), resps[0]["id"])
	require.Equal(t, float64(2), resps[1]["id"])
	require.Equal(t, "Bearer mcp-secret", receivedAuth)
	require.Equal(t, "get_mode", receivedReq.Tool)
	require.Equal(t, "conv-1", receivedReq.ConversationID)

	callRes := resps[1]["result"].(map[string]any)
	require.Equal(t, false, callRes["isError"])
	content := callRes["content"].([]any)[0].(map[string]any)
	require.JSONEq(t, `{"mode":"Casting..."}`, content["text"].(string))
}

func TestStdioServer_ToolsCallForwardingAndConversationRouting(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var calls []LocalToolCallRequest
	var authHeaders []string

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req LocalToolCallRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		mu.Lock()
		calls = append(calls, req)
		authHeaders = append(authHeaders, r.Header.Get("Authorization"))
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch req.Tool {
		case ToolNotify:
			_ = json.NewEncoder(w).Encode(LocalToolCallResponse{
				RequestID: req.RequestID,
				OK:        false,
				Error:     "notify failed",
			})
		case ToolSetTitle:
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("unauthorized"))
		default:
			_ = json.NewEncoder(w).Encode(LocalToolCallResponse{
				RequestID: req.RequestID,
				OK:        true,
				Result:    map[string]any{"conversationId": req.ConversationID, "tool": req.Tool},
			})
		}
	}))
	defer ts.Close()

	// Send one request at a time in separate sessions or check by id so async tools/call ordering is deterministic.
	messages := []string{
		// attach_file prefers FIBE_CHAT_CONVERSATION_ID
		`{"jsonrpc":"2.0","id":"attach","method":"tools/call","params":{"name":"attach_file","arguments":{"path":"chart.png"}}}`,
		// ask_user with questions prefers FIBE_CHAT_CONVERSATION_ID
		`{"jsonrpc":"2.0","id":"form","method":"tools/call","params":{"name":"ask_user","arguments":{"question":"Pick","questions":[{"prompt":"Color?"}]}}}`,
		// plain ask_user uses CONVERSATION_ID
		`{"jsonrpc":"2.0","id":"plain","method":"tools/call","params":{"name":"ask_user","arguments":{"question":"Name?"}}}`,
		// ok=false maps to isError=true
		`{"jsonrpc":"2.0","id":"err_ok","method":"tools/call","params":{"name":"notify","arguments":{"message":"hi"}}}`,
		// HTTP 401 maps to isError=true with HTTP status message
		`{"jsonrpc":"2.0","id":"err_http","method":"tools/call","params":{"name":"set_title","arguments":{"title":"t"}}}`,
	}

	var out bytes.Buffer
	err := RunStdioServerWithConfig(context.Background(), StdioServerConfig{
		In:                 strings.NewReader(strings.Join(messages, "\n") + "\n"),
		Out:                &out,
		ToolCallURL:        ts.URL + "/api/local-tool-call",
		AuthToken:          "pw-123",
		ConversationID:     "container-conv",
		ChatConversationID: "tab-conv-42",
	})
	require.NoError(t, err)

	resps := decodeNewlineResponses(t, out.String())
	require.Len(t, resps, 5)

	byID := make(map[string]map[string]any, len(resps))
	for _, r := range resps {
		byID[r["id"].(string)] = r["result"].(map[string]any)
	}

	// Verify attach_file used FIBE_CHAT_CONVERSATION_ID.
	require.Equal(t, false, byID["attach"]["isError"])
	require.JSONEq(t, `{"conversationId":"tab-conv-42","tool":"attach_file"}`,
		byID["attach"]["content"].([]any)[0].(map[string]any)["text"].(string))

	// Verify structured ask_user used FIBE_CHAT_CONVERSATION_ID.
	require.Equal(t, false, byID["form"]["isError"])
	require.JSONEq(t, `{"conversationId":"tab-conv-42","tool":"ask_user"}`,
		byID["form"]["content"].([]any)[0].(map[string]any)["text"].(string))

	// Verify plain ask_user used CONVERSATION_ID.
	require.Equal(t, false, byID["plain"]["isError"])
	require.JSONEq(t, `{"conversationId":"container-conv","tool":"ask_user"}`,
		byID["plain"]["content"].([]any)[0].(map[string]any)["text"].(string))

	// Verify ok=false -> isError=true.
	require.Equal(t, true, byID["err_ok"]["isError"])
	require.Equal(t, "notify failed", byID["err_ok"]["content"].([]any)[0].(map[string]any)["text"])

	// Verify HTTP 401 -> isError=true with status text.
	require.Equal(t, true, byID["err_http"]["isError"])
	require.Equal(t, "Local tool call failed (HTTP 401): unauthorized",
		byID["err_http"]["content"].([]any)[0].(map[string]any)["text"])

	mu.Lock()
	for _, h := range authHeaders {
		require.Equal(t, "Bearer pw-123", h)
	}
	mu.Unlock()
}

func TestStdioServer_EndToEndWithLocalMCPServiceBlockingPrompt(t *testing.T) {
	t.Parallel()

	svc := NewLocalMCPService(LocalMCPConfig{AskTimeout: 5 * time.Second})
	defer svc.Close()

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/api/local-tool-call", r.URL.Path)
		require.Equal(t, "Bearer test-token", r.Header.Get("Authorization"))
		var req LocalToolCallRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		resp := svc.HandleToolCall(r.Context(), req)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer ts.Close()

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	serverDone := make(chan error, 1)
	go func() {
		serverDone <- RunStdioServerWithConfig(context.Background(), StdioServerConfig{
			In:             inR,
			Out:            outW,
			ToolCallURL:    ts.URL + "/api/local-tool-call",
			AuthToken:      "test-token",
			ConversationID: "conv-live",
		})
		_ = outW.Close()
	}()

	reader := bufio.NewReader(outR)

	// Send blocking ask_user tool call.
	_, err := io.WriteString(inW, `{"jsonrpc":"2.0","id":"ask-1","method":"tools/call","params":{"name":"ask_user","arguments":{"question":"Approve deploy?"}}}`+"\n")
	require.NoError(t, err)

	// Wait for prompt to register in LocalMCPService.
	var prompt types.PendingPrompt
	require.Eventually(t, func() bool {
		ps := svc.PendingPrompts("conv-live")
		if len(ps) == 1 {
			prompt = ps[0]
			return true
		}
		return false
	}, time.Second, 5*time.Millisecond)

	// While ask_user is still blocked, ping must still succeed immediately!
	_, err = io.WriteString(inW, `{"jsonrpc":"2.0","id":"ping-1","method":"ping"}`+"\n")
	require.NoError(t, err)

	line1, err := reader.ReadString('\n')
	require.NoError(t, err)
	var pingResp map[string]any
	require.NoError(t, json.Unmarshal([]byte(line1), &pingResp))
	require.Equal(t, "ping-1", pingResp["id"])

	// Now answer the prompt and read the ask_user response.
	require.NoError(t, svc.AnswerPrompt("conv-live", prompt.PromptID, types.PromptAnswer{
		Answer: strPtr("Ship it"),
	}))

	line2, err := reader.ReadString('\n')
	require.NoError(t, err)
	var askResp map[string]any
	require.NoError(t, json.Unmarshal([]byte(line2), &askResp))
	require.Equal(t, "ask-1", askResp["id"])
	askResult := askResp["result"].(map[string]any)
	require.Equal(t, false, askResult["isError"])
	require.JSONEq(t, `{"answer":"Ship it"}`, askResult["content"].([]any)[0].(map[string]any)["text"].(string))

	require.NoError(t, inW.Close())
	require.NoError(t, <-serverDone)
}
