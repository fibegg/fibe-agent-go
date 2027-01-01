package browser

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/coder/websocket"
)

const cookieName = "fibe_browser_session"
const StreamPath = "/browser/api/websockets"

var staticAsset = regexp.MustCompile(`^/(?:assets/[a-zA-Z0-9_][a-zA-Z0-9._-]*|selkies-core\.js|icon(?:-512)?\.png|favicon\.ico|manifest\.json)?$`)

// The Agent may be behind TLS termination. Do not infer identity or
// permission from forwarded headers. Only a loopback test may use HTTP.
func SameOrigin(r *http.Request) bool {
	// The Agent's no-referrer policy causes same-origin form submissions
	// to send Origin: null. Require the browser's protected Fetch Metadata.
	if r.Method == "POST" && r.Header.Get("Origin") == "null" && r.Header.Get("Sec-Fetch-Site") == "same-origin" {
		return true
	}
	origin, err := url.Parse(r.Header.Get("Origin"))
	if err != nil || origin.User != nil || origin.Path != "" || origin.RawQuery != "" || origin.Fragment != "" || !strings.EqualFold(origin.Host, r.Host) {
		return false
	}
	return origin.Scheme == "https" || origin.Scheme == "http" && net.ParseIP(origin.Hostname()).IsLoopback()
}

func sessionID(r *http.Request) string {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return ""
	}
	return c.Value
}

func (m *Manager) Viewer(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Del("Access-Control-Allow-Origin")
	w.Header().Del("Access-Control-Allow-Credentials")
	if r.URL.Path == "/browser" && r.Method == "GET" {
		http.Redirect(w, r, "/browser/", http.StatusTemporaryRedirect)
		return
	}
	if r.URL.Path == "/browser/admit" && r.Method == "POST" && SameOrigin(r) {
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		sid := m.admit(r.PostFormValue("ticket"))
		if sid != "" {
			cookie := &http.Cookie{Name: cookieName, Value: sid, HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode, Path: "/browser/"}
			if r.PostFormValue("embed") == "1" {
				cookie.Partitioned = true
				cookie.SameSite = http.SameSiteNoneMode
			}
			http.SetCookie(w, cookie)
			dest := "./"
			if r.PostFormValue("window") == "1" {
				dest = "window"
			}
			w.Header().Set("Location", dest)
			w.WriteHeader(303)
			return
		}
	}
	sid := sessionID(r)
	transport, allowed := m.transport(sid)
	if !allowed {
		http.Error(w, "Open the browser again from the Agent chat.", 403)
		return
	}
	if r.URL.Path == "/browser/control" && r.Method == "POST" && SameOrigin(r) {
		m.mu.Lock()
		s := m.sessions[sid]
		if s == nil || !s.controller {
			m.mu.Unlock()
			w.WriteHeader(403)
			return
		}
		conv, rev := m.state.Conversation, m.state.Revision
		m.mu.Unlock()
		if m.control(conv, rev, "return") != nil {
			w.WriteHeader(409)
			return
		}
		w.WriteHeader(204)
		return
	}
	if r.Method == "GET" && r.URL.Path == "/browser/api/status" && r.URL.RawQuery == "" {
		// The client uses this for mode selection. Only expose the desktop.
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"enable_dual_mode":false}`)
		return
	}
	if r.Method != "GET" || r.URL.RawQuery != "" {
		w.WriteHeader(404)
		return
	}
	if r.URL.Path == "/browser/window" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		m.mu.Lock()
		s := m.sessions[sid]
		canReturn := s != nil && s.controller
		m.mu.Unlock()
		io.WriteString(w, windowStart)
		if canReturn {
			io.WriteString(w, returnButton)
		}
		io.WriteString(w, windowEnd)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/browser")
	if !staticAsset.MatchString(path) {
		w.WriteHeader(404)
		return
	}
	// Construct a clean request. Never pass the chat bearer, cookies or
	// response headers from the container through to the other side.
	req, _ := http.NewRequestWithContext(r.Context(), "GET", "http://127.0.0.1:3000"+path, nil)
	res, err := transport.RoundTrip(req)
	if err != nil {
		w.WriteHeader(502)
		return
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		w.WriteHeader(404)
		return
	}
	w.Header().Set("Content-Type", res.Header.Get("Content-Type"))
	if strings.Contains(res.Header.Get("Content-Type"), "text/html") {
		// The outer Bridge remains restricted to configured ancestors. The
		// immediate parent of the desktop is the Agent chat on this origin.
		policy := w.Header().Get("Content-Security-Policy")
		policy = strings.Replace(policy, "frame-ancestors ", "frame-ancestors 'self' ", 1)
		policy = strings.Replace(policy, "script-src 'self'", "script-src 'self' 'wasm-unsafe-eval'", 1)
		if policy != "" {
			w.Header().Set("Content-Security-Policy", policy+";worker-src 'self' blob:;media-src 'self' blob:")
		}
	}
	_, _ = io.Copy(w, res.Body)
}

const windowStart = `<!doctype html><meta name="viewport" content="width=device-width,initial-scale=1"><title>Agent browser</title><style>body{display:flex;flex-direction:column;height:100dvh;margin:0;background:#17191d;color:white;font:14px system-ui}header{display:flex;justify-content:space-between;padding:10px 16px;align-items:center}iframe{flex:1;border:0}button{background:#fff;color:#161719;padding:8px 14px;border:0;border-radius:8px}</style><header>Agent browser`
const returnButton = `<button>Return to Agent</button><script>document.querySelector('button').onclick=async()=>{const r=await fetch('control',{method:'POST'});if(r.ok)window.close();document.body.textContent=r.ok?'Control returned. You can close this window.':'Reopen from chat to return control.'}</script>`
const windowEnd = `</header><iframe src="./" title="Remote browser"></iframe>`

func (m *Manager) Stream(w http.ResponseWriter, r *http.Request) {
	if !SameOrigin(r) || r.Method != "GET" || r.URL.Path != StreamPath || r.URL.Query().Has("token") {
		w.WriteHeader(403)
		return
	}
	sid := sessionID(r)
	m.mu.Lock()
	s := m.sessions[sid]
	if s == nil || s.busy || m.live == nil {
		m.mu.Unlock()
		w.WriteHeader(403)
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	s.busy = true
	s.cancel = cancel
	s.closed = make(chan struct{})
	live := m.live
	token := live.viewer
	if s.controller {
		token = live.controller
	}
	m.mu.Unlock()
	defer m.disconnect(sid, s)
	defer close(s.closed)
	defer cancel()

	sub := "selkies.token." + base64.RawURLEncoding.EncodeToString([]byte(token))
	upstream, _, err := websocket.Dial(ctx, "ws://127.0.0.1:3000/api/websockets", &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: live.web}, Subprotocols: []string{"selkies", sub},
	})
	if err != nil {
		http.Error(w, "Viewer unavailable", 502)
		return
	}
	defer upstream.CloseNow()
	client, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"selkies"}})
	if err != nil {
		return
	}
	defer client.CloseNow()
	upstream.SetReadLimit(16 << 20)
	client.SetReadLimit(1 << 20)
	relay := func(src, dst *websocket.Conn) {
		defer cancel()
		for ctx.Err() == nil {
			kind, data, err := src.Read(ctx)
			if err != nil || ctx.Err() != nil || dst.Write(ctx, kind, data) != nil {
				return
			}
		}
	}
	go relay(upstream, client)
	relay(client, upstream)
}

type Action struct {
	Conversation string `json:"conversationId"`
	Revision     string `json:"revision"`
	Action       string `json:"action"`
	Confirm      bool   `json:"confirm"`
}

func (m *Manager) API(w http.ResponseWriter, r *http.Request, exists func(string) bool) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Type", "application/json")
	a := Action{Conversation: r.URL.Query().Get("conversationId")}
	if r.Method == "POST" {
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&a) != nil || a.Revision == "" {
			w.WriteHeader(400)
			return
		}
	}
	if a.Conversation == "" || !exists(a.Conversation) {
		w.WriteHeader(404)
		return
	}
	var err error
	switch r.Method + " " + r.URL.Path {
	case "GET /api/browser":
	case "POST /api/browser/start":
		_, err = m.open(a.Conversation, a.Revision, "")
	case "POST /api/browser/admissions":
		var key string
		key, err = m.grant(a.Conversation, a.Revision)
		if err == nil {
			json.NewEncoder(w).Encode(map[string]string{"ticket": key})
			return
		}
	case "POST /api/browser/control":
		if a.Action == "clear" || a.Action == "stop" {
			w.WriteHeader(400)
			return
		}
		if a.Action == "resume" {
			err = m.resumeTask(r.Context(), a.Conversation, a.Revision)
		} else {
			err = m.control(a.Conversation, a.Revision, a.Action)
		}
	case "POST /api/browser/stop":
		err = m.control(a.Conversation, a.Revision, "stop")
	case "POST /api/browser/clear-data":
		if !a.Confirm {
			w.WriteHeader(400)
			return
		}
		err = m.control(a.Conversation, a.Revision, "clear")
	default:
		w.WriteHeader(404)
		return
	}
	if err != nil {
		w.WriteHeader(409)
	}
	json.NewEncoder(w).Encode(m.State(a.Conversation))
}
