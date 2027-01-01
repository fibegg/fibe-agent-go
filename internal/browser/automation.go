package browser

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

//go:embed SKILL.md
var Skill string

// Only this broker holds a live CDP channel. The provider gets scoped
// browser actions, never a debugging address or a permanent MCP process.
type automation struct {
	cmd    *exec.Cmd
	server *http.Server
	input  io.WriteCloser
	output *bufio.Scanner
	seq    int
	once   sync.Once
	dir    string
}

func (a *automation) close() {
	a.once.Do(func() {
		a.server.Close()
		if a.cmd.Process != nil {
			a.input.Close()
			_ = a.cmd.Process.Kill()
			_ = a.cmd.Wait()
		}
		os.RemoveAll(a.dir)
	})
}

func attach(ctx context.Context, i *instance) (*automation, error) {
	target, err := i.endpoint(ctx)
	if err != nil {
		return nil, errors.New("browser disconnected, stop and reopen")
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	// A fresh path per attachment. Never offer discovery or forward to
	// arbitrary destinations. The transport dials a fixed private socket.
	path := "/" + uuid.NewString()
	proxy := &httputil.ReverseProxy{Transport: i.cdp, Rewrite: func(p *httputil.ProxyRequest) {
		p.Out.URL, _ = url.Parse("http" + strings.TrimPrefix(target, "ws"))
		p.Out.Host = "127.0.0.1:9222"
		p.Out.Header.Del("Origin")
	}}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path || r.Header.Get("Origin") != "" || r.Method != "GET" || !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			w.WriteHeader(403)
			return
		}
		proxy.ServeHTTP(w, r)
	})}
	go srv.Serve(ln)
	dir, err := os.MkdirTemp("", "fibe-playwright-")
	if err != nil {
		srv.Close()
		return nil, err
	}
	cmd := exec.Command("playwright-mcp", "--cdp-endpoint", "ws://"+ln.Addr().String()+path, "--output-dir", dir)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "TMPDIR=" + dir}
	a := &automation{cmd: cmd, server: srv, dir: dir}
	fail := func() (*automation, error) {
		a.close()
		return nil, errors.New("managed Playwright unavailable, retry browser attachment")
	}
	if a.input, err = cmd.StdinPipe(); err != nil {
		return fail()
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return fail()
	}
	a.output = bufio.NewScanner(out)
	a.output.Buffer(make([]byte, 8192), 8<<20)
	if cmd.Start() != nil {
		return fail()
	}
	_, err = a.send(ctx, "initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]string{"name": "fibe-agent", "version": "1"}})
	if err != nil {
		return fail()
	}
	if _, err = io.WriteString(a.input, "{\"jsonrpc\":\"2.0\",\"method\":\"notifications/initialized\"}\n"); err != nil {
		return fail()
	}
	return a, nil
}

func (a *automation) send(ctx context.Context, method string, params any) (json.RawMessage, error) {
	a.seq++
	abort := context.AfterFunc(ctx, func() { _ = a.cmd.Process.Kill() })
	defer abort()
	err := json.NewEncoder(a.input).Encode(map[string]any{"jsonrpc": "2.0", "method": method, "id": a.seq, "params": params})
	for err == nil && a.output.Scan() {
		var response struct {
			ID     int
			Result json.RawMessage
			Error  json.RawMessage
		}
		if err = json.Unmarshal(a.output.Bytes(), &response); err != nil {
			break
		}
		if response.ID != a.seq {
			continue
		}
		if response.Error != nil {
			return nil, errors.New("invalid browser action or arguments")
		}
		return response.Result, nil
	}
	return nil, errors.New("browser action interrupted, get a fresh snapshot before continuing")
}

func browserArgs(tool string, args map[string]any) (string, map[string]any, error) {
	invalid := errors.New("unsupported browser action or invalid arguments")
	if tool == "browser_open" {
		if raw, _ := args["url"].(string); raw != "" {
			u, e := url.Parse(raw)
			if e != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") {
				return "", nil, invalid
			}
			return "browser_navigate", map[string]any{"url": raw}, nil
		}
		return "browser_snapshot", map[string]any{}, nil
	}
	if tool != "browser_action" {
		return "", nil, invalid
	}
	action, _ := args["action"].(string)
	raw, _ := args["arguments"].(string)
	values := map[string]any{}
	if raw != "" && (json.Unmarshal([]byte(raw), &values) != nil || values == nil) {
		return "", nil, invalid
	}
	// Avoid file-system parameters and unrestricted evaluation.
	switch action {
	case "snapshot", "click", "type", "press_key", "select_option", "tabs", "hover", "navigate_back", "wait_for", "fill_form", "take_screenshot":
	default:
		return "", nil, invalid
	}
	for _, key := range []string{"filename", "path", "paths", "code", "function"} {
		if _, present := values[key]; present {
			return "", nil, invalid
		}
	}
	return "browser_" + action, values, nil
}

func (m *Manager) Call(ctx context.Context, conv, tool string, args map[string]any) (any, error) {
	if tool == "browser_status" {
		return m.State(conv), nil
	}
	m.mu.Lock()
	turn := m.turns[conv]
	state := m.state
	m.mu.Unlock()
	if turn == "" || !state.Available {
		return nil, errInactive
	}
	if state.Conversation != "" && state.Conversation != conv {
		return nil, errBusy
	}
	if tool == "browser_request_takeover" {
		return m.handoff(ctx, conv, turn, args)
	}
	if tool == "browser_release" {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.owningTurn != turn || m.state.Phase != "agent" {
			return nil, errPaused
		}
		if m.state.Keep {
			m.pauseLocked("ready")
		} else {
			m.stopLocked()
		}
		return "Browser released", nil
	}
	name, values, err := browserArgs(tool, args)
	if err != nil {
		return nil, err
	}
	if tool == "browser_open" {
		done, err := m.open(conv, state.Revision, turn)
		if err != nil {
			return nil, err
		}
		if done != nil {
			select {
			case <-done:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
	m.mu.Lock()
	if m.turns[conv] != turn || m.owningTurn != turn || m.state.Phase != "agent" || m.live == nil {
		failure := m.state.Error
		m.mu.Unlock()
		if failure != "" {
			return nil, errors.New(failure)
		}
		return nil, errPaused
	}
	if m.job != nil {
		m.mu.Unlock()
		return nil, errConflict
	}
	callCtx, cancel := context.WithTimeout(ctx, m.opts.Startup)
	m.job = cancel
	done := make(chan struct{})
	m.done = done
	actor, live := m.actor, m.live
	m.mu.Unlock()

	defer close(done)
	defer cancel()
	if actor == nil {
		actor, err = attach(callCtx, live)
	}
	var result json.RawMessage
	if err == nil {
		result, err = actor.send(callCtx, "tools/call", map[string]any{"name": name, "arguments": values})
		// The bundled MCP can return a link to a private snapshot file on
		// navigation. Provide the inline snapshot to the provider instead.
		if name == "browser_navigate" && err == nil && bytes.Contains(result, []byte("[Snapshot](")) {
			result, err = actor.send(callCtx, "tools/call", map[string]any{"name": "browser_snapshot", "arguments": map[string]any{}})
		}
	}
	m.mu.Lock()
	m.job = nil
	if m.state.Phase != "agent" || m.owningTurn != turn || callCtx.Err() != nil {
		err = errPaused
	}
	if err == nil {
		m.actor = actor
	} else {
		m.actor = nil
	}
	m.mu.Unlock()
	if err != nil && actor != nil {
		actor.close()
	}
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (m *Manager) handoff(ctx context.Context, conv, turn string, args map[string]any) (any, error) {
	m.mu.Lock()
	if m.state.Conversation != conv || m.owningTurn != turn || m.returned != nil || (m.state.Phase != "agent" && m.state.Phase != "human") {
		m.mu.Unlock()
		return nil, errConflict
	}
	reason, _ := args["reason"].(string)
	if len(reason) > 256 || strings.TrimSpace(reason) == "" {
		m.mu.Unlock()
		return nil, errors.New("provide a brief reason without secrets")
	}
	if err := m.remember(); err != nil {
		m.mu.Unlock()
		return nil, err
	}
	m.state.Reason = reason
	result := make(chan bool, 1)
	m.returned = result
	if m.state.Phase == "agent" {
		m.pauseLocked("waiting")
	} else {
		m.change("human")
	}
	m.mu.Unlock()
	timer := time.NewTimer(m.opts.Handoff)
	defer timer.Stop()
	select {
	case ok := <-result:
		if ok {
			return "User returned control. Use a fresh snapshot before continuing. Never repeat a submission without checking.", nil
		}
		return nil, errPaused
	case <-ctx.Done():
	case <-timer.C:
	}
	m.mu.Lock()
	if m.returned == result {
		m.state.Resume = true
		m.wake(false)
		m.change(m.state.Phase)
	} else if ok := <-result; ok {
		m.mu.Unlock()
		return "User returned control. Refresh your snapshot.", nil
	}
	m.mu.Unlock()
	return nil, errors.New("handoff still paused, ask the user to return control in chat")
}
