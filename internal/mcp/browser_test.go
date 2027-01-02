package mcp

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBrowserToolsFollowRuntimeAvailabilityAndPreserveMCPContent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(b), "chat-id") {
			w.WriteHeader(400)
			return
		}
		io.WriteString(w, `{"ok":true,"result":{"content":[{"type":"text","text":"shared page"}]}}`)
	}))
	defer srv.Close()
	for _, enabled := range []bool{false, true} {
		var out bytes.Buffer
		cfg := StdioServerConfig{In: strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}
{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"browser_open","arguments":{}}}
`), Out: &out, ToolCallURL: srv.URL, ManagedBrowser: enabled, ChatConversationID: "chat-id"}
		require.NoError(t, RunStdioServerWithConfig(t.Context(), cfg))
		responses := decodeNewlineResponses(t, out.String())
		require.Len(t, responses, 2)
		if !enabled {
			require.NotContains(t, out.String(), "browser_request_takeover")
			continue
		}
		require.Contains(t, out.String(), "browser_request_takeover")
		result := responses[1]["result"].(map[string]any)
		content := result["content"].([]any)
		require.Equal(t, "shared page", content[0].(map[string]any)["text"])
	}
}
