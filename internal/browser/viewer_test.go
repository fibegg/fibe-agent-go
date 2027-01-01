package browser

import (
	"context"
	"encoding/base64"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
)

func TestViewerOriginAndSingleUseAdmission(t *testing.T) {
	m := testManager(t)
	end := agentTurn(t, m)
	defer end()
	rev := m.State("a").Revision
	key, err := m.grant("a", rev)
	require.NoError(t, err)
	post := func(origin string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "https://agent.example/browser/admit", strings.NewReader(url.Values{"ticket": {key}}.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", origin)
		w := httptest.NewRecorder()
		m.Viewer(w, r)
		return w
	}
	require.Equal(t, 403, post("https://other.example").Code)
	require.Equal(t, 403, post("null").Code)
	w := post("https://agent.example")
	require.Equal(t, 303, w.Code)
	require.NotContains(t, w.Header().Get("Location"), key)
	c := w.Result().Cookies()[0]
	require.True(t, c.HttpOnly && c.Secure)
	require.Equal(t, "/browser/", c.Path)
	require.Empty(t, c.Domain)
	require.Equal(t, 403, post("https://agent.example").Code)
	for _, path := range []string{"api/tokens", "json/version", "devtools/browser", "?token=bogus"} {
		req := httptest.NewRequest("GET", "https://agent.example/browser/"+path, nil)
		req.AddCookie(c)
		res := httptest.NewRecorder()
		m.Viewer(res, req)
		require.Equal(t, 404, res.Code)
	}
	req := httptest.NewRequest("POST", "https://agent.example/browser/control", nil)
	req.AddCookie(c)
	req.Header.Set("Origin", "https://agent.example")
	res := httptest.NewRecorder()
	m.Viewer(res, req)
	require.Equal(t, 403, res.Code)
	key, err = m.grant("a", rev)
	require.NoError(t, err)
	act(t, m, "take")
	require.Empty(t, m.admit(key))
	_, ok := m.transport(c.Value)
	require.False(t, ok)
	phase(t, m, "human")
	m.opts.Ticket = -time.Second
	key, err = m.grant("a", m.State("a").Revision)
	require.NoError(t, err)
	require.Empty(t, m.admit(key))
}

func TestStreamUsesPrivateRoleAndDetachesOnTakeover(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := base64.RawURLEncoding.EncodeToString([]byte("viewer-role"))
		if r.URL.Path != "/api/websockets" || !strings.Contains(r.Header.Get("Sec-WebSocket-Protocol"), "selkies.token."+token) || r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
			w.WriteHeader(403)
			return
		}
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"selkies"}})
		if err != nil {
			return
		}
		defer c.CloseNow()
		if c.Write(r.Context(), websocket.MessageText, []byte("video")) == nil {
			_, _, _ = c.Read(r.Context())
		}
	}))
	defer upstream.Close()
	m := testManager(t)
	end := agentTurn(t, m)
	defer end()
	m.live.viewer = "viewer-role"
	m.live.controller = "human-role"
	m.live.web.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", upstream.Listener.Addr().String())
	}
	key, err := m.grant("a", m.State("a").Revision)
	require.NoError(t, err)
	sid := m.admit(key)
	server := httptest.NewServer(http.HandlerFunc(m.Stream))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	dial := func(origin string) (*websocket.Conn, error) {
		c, _, e := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+StreamPath, &websocket.DialOptions{HTTPHeader: http.Header{"Cookie": {cookieName + "=" + sid}, "Origin": {origin}}, Subprotocols: []string{"selkies"}})
		return c, e
	}
	_, err = dial("https://different.example")
	require.Error(t, err)
	client, err := dial(server.URL)
	require.NoError(t, err)
	defer client.CloseNow()
	_, data, err := client.Read(ctx)
	require.NoError(t, err)
	require.Equal(t, "video", string(data))
	_, err = dial(server.URL)
	require.Error(t, err)
	act(t, m, "take")
	phase(t, m, "human")
	_, _, err = client.Read(ctx)
	require.Error(t, err)
	require.NoError(t, ctx.Err())
	_, err = dial(server.URL)
	require.Error(t, err)
}

func TestAPIRejectsMissingRevisionAndUnknownConversation(t *testing.T) {
	m := testManager(t)
	for _, tc := range []struct {
		path, body string
		status     int
	}{
		{"start", `{"conversationId":"a"}`, 400},
		{"start", `{"conversationId":"a","revision":"old"}`, 409},
		{"start", `{"conversationId":"absent","revision":"r"}`, 404},
		{"clear-data", `{"conversationId":"a","revision":"r"}`, 400},
		{"control", `{"conversationId":"a","action":"clear","revision":"r"}`, 400},
		{"start", `{"conversationId":"a","revision":"r","image":"arbitrary"}`, 400},
	} {
		w := httptest.NewRecorder()
		m.API(w, httptest.NewRequest("POST", "/api/browser/"+tc.path, strings.NewReader(tc.body)), func(id string) bool { return id == "a" })
		require.Equal(t, tc.status, w.Code)
	}
	require.Equal(t, "off", m.State("a").Phase)
}
