package opencode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/logger"
)

const (
	outputTailLength = 8192
	stopGracePeriod  = 1 * time.Second
	maxErrorBodyRead = 64 * 1024
	maxJSONBodyRead  = 32 * 1024 * 1024
)

// HTTPAppServerOutput represents a stdout or stderr chunk emitted by an HTTPAppServerProcess.
type HTTPAppServerOutput struct {
	Stream string // "stdout" | "stderr"
	Text   string
}

// HTTPAppServerOptions configures an HTTPAppServerProcess.
type HTTPAppServerOptions struct {
	Dir                   string
	Env                   []string
	Host                  string
	HealthPath            string
	Logger                *logger.Logger
	StartupTimeout        time.Duration
	HealthRequestTimeout  time.Duration
	RequestTimeout        time.Duration
	TerminateProcessGroup bool
}

// JSONRequestOptions configures HTTPAppServerProcess.DoJSON.
type JSONRequestOptions struct {
	Method  string
	Query   map[string]string
	Body    any
	HasBody bool
	Timeout time.Duration
}

// HTTPAppServerProcess manages a local loopback HTTP server child process (e.g. `opencode serve`).
type HTTPAppServerProcess struct {
	command string
	argsFn  func(port int) []string
	opts    HTTPAppServerOptions

	transport  *http.Transport
	httpClient *http.Client

	mu             sync.Mutex
	cmd            *exec.Cmd
	pid            int
	port           int
	starting       bool
	stopping       bool
	exited         bool
	closedCh       chan struct{}
	killTimer      *time.Timer
	stdoutTail     string
	stderrTail     string
	nextHandlerID  int
	closeHandlers  map[int]func()
	outputHandlers map[int]func(HTTPAppServerOutput)
}

// NewHTTPAppServerProcess constructs a new HTTPAppServerProcess.
func NewHTTPAppServerProcess(command string, argsFn func(port int) []string, opts HTTPAppServerOptions) *HTTPAppServerProcess {
	if opts.Host == "" {
		opts.Host = "127.0.0.1"
	}
	if opts.HealthPath == "" {
		opts.HealthPath = "/global/health"
	}
	if opts.StartupTimeout <= 0 {
		opts.StartupTimeout = 15 * time.Second
	}
	if opts.HealthRequestTimeout <= 0 {
		opts.HealthRequestTimeout = 1 * time.Second
	}
	if opts.RequestTimeout <= 0 {
		opts.RequestTimeout = 120 * time.Second
	}

	transport := &http.Transport{
		DisableKeepAlives: true,
		MaxConnsPerHost:   16,
		DialContext: (&net.Dialer{
			Timeout: 5 * time.Second,
		}).DialContext,
	}
	closedCh := make(chan struct{})
	close(closedCh)

	return &HTTPAppServerProcess{
		command:        command,
		argsFn:         argsFn,
		opts:           opts,
		transport:      transport,
		httpClient:     &http.Client{Transport: transport},
		closedCh:       closedCh,
		closeHandlers:  make(map[int]func()),
		outputHandlers: make(map[int]func(HTTPAppServerOutput)),
	}
}

// IsRunning reports whether the server process is currently alive and not stopping.
func (p *HTTPAppServerProcess) IsRunning() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.stopping && !p.exited && p.cmd != nil && p.pid > 0
}

// Start allocates a free loopback port, spawns the server process, and waits for its health endpoint.
func (p *HTTPAppServerProcess) Start(ctx context.Context) error {
	p.mu.Lock()
	if p.starting {
		p.mu.Unlock()
		return errors.New("HTTP app-server is starting")
	}
	if p.cmd != nil {
		p.mu.Unlock()
		return nil
	}
	if p.opts.TerminateProcessGroup && p.stopping {
		p.mu.Unlock()
		return errors.New("HTTP app-server was stopped")
	}
	p.starting = true
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.starting = false
		p.mu.Unlock()
	}()

	port, err := findFreePort(p.opts.Host)
	if err != nil {
		return err
	}

	p.mu.Lock()
	if p.opts.TerminateProcessGroup && p.stopping {
		p.mu.Unlock()
		return errors.New("HTTP app-server was stopped")
	}
	p.port = port
	p.stopping = false
	p.exited = false
	p.stdoutTail = ""
	p.stderrTail = ""
	p.mu.Unlock()

	var args []string
	if p.argsFn != nil {
		args = p.argsFn(port)
	}
	cmd := exec.Command(p.command, args...)
	if p.opts.Dir != "" {
		cmd.Dir = p.opts.Dir
	}
	if len(p.opts.Env) > 0 {
		cmd.Env = p.opts.Env
	}
	if p.opts.TerminateProcessGroup && runtime.GOOS != "windows" {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	}

	// Close must either cancel the launch or observe the published process
	// and its completion channel. Never spawn between these two states.
	p.mu.Lock()
	if p.stopping || ctx.Err() != nil {
		p.mu.Unlock()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("HTTP app-server was stopped")
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		p.mu.Unlock()
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		p.mu.Unlock()
		_ = stdout.Close()
		_ = cmd.Stdout.(io.Closer).Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		p.mu.Unlock()
		if p.opts.Logger != nil {
			p.opts.Logger.Warn("HTTP app-server process error: " + err.Error())
		}
		return err
	}

	closedCh := make(chan struct{})
	pid := cmd.Process.Pid
	p.cmd = cmd
	p.pid = pid
	p.closedCh = closedCh
	p.mu.Unlock()

	var ioWg sync.WaitGroup
	ioWg.Add(2)

	readPipe := func(stream string, r io.Reader) {
		defer ioWg.Done()
		buf := make([]byte, 4096)
		for {
			n, rErr := r.Read(buf)
			if n > 0 {
				text := string(buf[:n])
				p.mu.Lock()
				if stream == "stdout" {
					p.stdoutTail = tailString(p.stdoutTail+text, outputTailLength)
				} else {
					p.stderrTail = tailString(p.stderrTail+text, outputTailLength)
				}
				p.mu.Unlock()
				p.emitOutput(HTTPAppServerOutput{Stream: stream, Text: text})
			}
			if rErr != nil {
				return
			}
		}
	}
	go readPipe("stdout", stdout)
	go readPipe("stderr", stderr)

	go func() {
		ioWg.Wait()
		waitErr := cmd.Wait()

		p.mu.Lock()
		if p.opts.TerminateProcessGroup {
			if p.killTimer != nil {
				p.killTimer.Stop()
				p.killTimer = nil
			}
			// Leader can exit before a local MCP child in its process group.
			signalProcessGroup(pid, syscall.SIGKILL, p.opts.TerminateProcessGroup)
		}
		unexpected := !p.stopping
		var detail string
		if !p.opts.TerminateProcessGroup {
			detail = strings.TrimSpace(p.stderrTail)
			if detail == "" {
				detail = strings.TrimSpace(p.stdoutTail)
			}
		}
		if p.cmd == cmd {
			p.cmd = nil
			p.pid = 0
			p.exited = true
			p.stopping = true
		}
		handlers := make([]func(), 0, len(p.closeHandlers))
		for _, h := range p.closeHandlers {
			handlers = append(handlers, h)
		}
		p.mu.Unlock()

		if unexpected {
			p.warnUnexpectedExit(waitErr, detail)
		}
		close(closedCh)
		for _, h := range handlers {
			h()
		}
	}()

	return p.waitForHealthy(ctx)
}

// OnOutput registers a handler for server stdout/stderr chunks and returns an unsubscribe func.
func (p *HTTPAppServerProcess) OnOutput(fn func(HTTPAppServerOutput)) func() {
	p.mu.Lock()
	id := p.nextHandlerID
	p.nextHandlerID++
	p.outputHandlers[id] = fn
	p.mu.Unlock()
	return func() {
		p.mu.Lock()
		delete(p.outputHandlers, id)
		p.mu.Unlock()
	}
}

// OnClose registers a handler invoked when the server process exits and returns an unsubscribe func.
func (p *HTTPAppServerProcess) OnClose(fn func()) func() {
	p.mu.Lock()
	id := p.nextHandlerID
	p.nextHandlerID++
	p.closeHandlers[id] = fn
	p.mu.Unlock()
	return func() {
		p.mu.Lock()
		delete(p.closeHandlers, id)
		p.mu.Unlock()
	}
}

// BaseURL returns http://<host>:<port> once started.
func (p *HTTPAppServerProcess) BaseURL() (string, error) {
	p.mu.Lock()
	port := p.port
	p.mu.Unlock()
	if port == 0 {
		return "", errors.New("HTTP app-server has not started")
	}
	return fmt.Sprintf("http://%s:%d", p.opts.Host, port), nil
}

// URL builds a full request URL from path and optional query parameters.
func (p *HTTPAppServerProcess) URL(reqPath string, query map[string]string) (string, error) {
	base, err := p.BaseURL()
	if err != nil {
		return "", err
	}
	baseURL, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	rel, err := url.Parse(reqPath)
	if err != nil {
		return "", err
	}
	u := baseURL.ResolveReference(rel)
	if len(query) > 0 {
		q := u.Query()
		for k, v := range query {
			q.Set(k, v)
		}
		u.RawQuery = q.Encode()
	}
	return u.String(), nil
}

// HTTPClient returns the process's bounded loopback HTTP client (with Connection: close transport).
func (p *HTTPAppServerProcess) HTTPClient() *http.Client {
	return p.httpClient
}

// DoJSON issues a JSON HTTP request against the running server with Connection: close and bounded timeout.
func (p *HTTPAppServerProcess) DoJSON(ctx context.Context, reqPath string, opts JSONRequestOptions) (json.RawMessage, int, error) {
	if p.opts.TerminateProcessGroup {
		if !p.IsRunning() {
			return nil, 0, errors.New("HTTP app-server is not running")
		}
	} else {
		if err := p.Start(ctx); err != nil {
			return nil, 0, err
		}
	}

	targetURL, err := p.URL(reqPath, opts.Query)
	if err != nil {
		return nil, 0, err
	}

	hasBody := opts.HasBody || opts.Body != nil
	method := opts.Method
	if method == "" {
		if hasBody {
			method = http.MethodPost
		} else {
			method = http.MethodGet
		}
	}

	var bodyReader io.Reader
	if hasBody {
		b, err := json.Marshal(opts.Body)
		if err != nil {
			return nil, 0, err
		}
		bodyReader = bytes.NewReader(b)
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = p.opts.RequestTimeout
	}

	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var timedOut atomic.Bool
	timer := time.AfterFunc(timeout, func() {
		timedOut.Store(true)
		cancel()
	})
	defer timer.Stop()

	req, err := http.NewRequestWithContext(reqCtx, method, targetURL, bodyReader)
	if err != nil {
		return nil, 0, err
	}
	req.Close = true
	req.Header.Set("Connection", "close")
	if hasBody {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := p.httpClient.Do(req)
	if err != nil {
		if timedOut.Load() {
			return nil, 0, fmt.Errorf("HTTP app-server request timed out after %dms: %s %s", timeout.Milliseconds(), method, reqPath)
		}
		return nil, 0, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBytes, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyRead))
		text := strings.TrimSpace(string(errBytes))
		if text == "" {
			text = fmt.Sprintf("HTTP app-server request failed with %d: %s %s", resp.StatusCode, method, reqPath)
		}
		return nil, resp.StatusCode, errors.New(text)
	}
	if resp.StatusCode == http.StatusNoContent {
		return nil, resp.StatusCode, nil
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxJSONBodyRead))
	if err != nil {
		if timedOut.Load() {
			return nil, resp.StatusCode, fmt.Errorf("HTTP app-server request timed out after %dms: %s %s", timeout.Milliseconds(), method, reqPath)
		}
		return nil, resp.StatusCode, err
	}
	return json.RawMessage(data), resp.StatusCode, nil
}

// Close terminates the server process (and its entire process group when TerminateProcessGroup is enabled)
// and waits for shutdown to finish.
func (p *HTTPAppServerProcess) Close(sig ...syscall.Signal) {
	signalToSend := syscall.SIGTERM
	if len(sig) > 0 {
		signalToSend = sig[0]
	}

	if !p.opts.TerminateProcessGroup {
		p.mu.Lock()
		p.stopping = true
		cmd := p.cmd
		p.cmd = nil
		p.pid = 0
		p.mu.Unlock()
		if cmd != nil && cmd.Process != nil {
			_ = cmd.Process.Signal(signalToSend)
		}
		return
	}

	p.mu.Lock()
	closedCh := p.closedCh
	if !p.stopping {
		p.stopping = true
		pid := p.pid
		if pid > 0 {
			signalProcessGroup(pid, signalToSend, true)
			p.killTimer = time.AfterFunc(stopGracePeriod, func() {
				signalProcessGroup(pid, syscall.SIGKILL, true)
			})
		}
	}
	p.mu.Unlock()

	<-closedCh
}

func (p *HTTPAppServerProcess) waitForHealthy(ctx context.Context) error {
	deadline := time.Now().Add(p.opts.StartupTimeout)
	var lastErr error

	for time.Now().Before(deadline) {
		p.mu.Lock()
		alive := p.cmd != nil && (!p.opts.TerminateProcessGroup || (!p.stopping && !p.exited))
		p.mu.Unlock()
		if !alive {
			break
		}
		if ctx.Err() != nil {
			lastErr = ctx.Err()
			break
		}

		remaining := time.Until(deadline)
		reqTimeout := p.opts.HealthRequestTimeout
		if remaining < reqTimeout {
			reqTimeout = remaining
		}
		if reqTimeout < time.Millisecond {
			reqTimeout = time.Millisecond
		}

		healthURL, err := p.URL(p.opts.HealthPath, nil)
		if err != nil {
			lastErr = err
			break
		}
		status, err := p.fetchHealth(ctx, healthURL, reqTimeout)
		if err == nil && status >= 200 && status < 300 {
			if !p.opts.TerminateProcessGroup || p.IsRunning() {
				return nil
			}
			break
		}
		if err != nil {
			lastErr = err
		} else {
			lastErr = fmt.Errorf("health check returned %d", status)
		}

		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			lastErr = ctx.Err()
			goto fail
		}
	}

fail:
	p.mu.Lock()
	detail := strings.TrimSpace(p.stderrTail)
	if detail == "" {
		detail = strings.TrimSpace(p.stdoutTail)
	}
	p.mu.Unlock()

	p.Close()

	if detail != "" {
		return fmt.Errorf("Timed out waiting for HTTP app-server health: %s", detail)
	}
	if lastErr != nil {
		return fmt.Errorf("Timed out waiting for HTTP app-server health: %s", lastErr.Error())
	}
	return errors.New("Timed out waiting for HTTP app-server health")
}

func (p *HTTPAppServerProcess) fetchHealth(ctx context.Context, targetURL string, timeout time.Duration) (int, error) {
	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var timedOut atomic.Bool
	timer := time.AfterFunc(timeout, func() {
		timedOut.Store(true)
		cancel()
	})
	defer timer.Stop()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, targetURL, nil)
	if err != nil {
		return 0, err
	}
	req.Close = true
	req.Header.Set("Connection", "close")

	resp, err := p.httpClient.Do(req)
	if err != nil {
		if timedOut.Load() {
			return 0, fmt.Errorf("health check request timed out after %dms", timeout.Milliseconds())
		}
		return 0, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

func (p *HTTPAppServerProcess) emitOutput(out HTTPAppServerOutput) {
	p.mu.Lock()
	handlers := make([]func(HTTPAppServerOutput), 0, len(p.outputHandlers))
	for _, h := range p.outputHandlers {
		handlers = append(handlers, h)
	}
	p.mu.Unlock()
	for _, h := range handlers {
		h(out)
	}
}

func (p *HTTPAppServerProcess) warnUnexpectedExit(waitErr error, detail string) {
	if p.opts.Logger == nil {
		return
	}
	reason := "code 0"
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() {
				reason = status.Signal().String()
			} else {
				reason = "code " + strconv.Itoa(exitErr.ExitCode())
			}
		} else {
			reason = waitErr.Error()
		}
	}
	msg := "HTTP app-server exited unexpectedly with " + reason
	if detail != "" {
		msg += ": " + detail
	}
	p.opts.Logger.Warn(msg)
}

func tailString(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[len(s)-max:]
}

func signalProcessGroup(pid int, sig syscall.Signal, useGroup bool) {
	if pid <= 0 {
		return
	}
	if runtime.GOOS == "windows" || !useGroup {
		_ = syscall.Kill(pid, sig)
		return
	}
	_ = syscall.Kill(-pid, sig)
}

func findFreePort(host string) (int, error) {
	ln, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
	if err != nil {
		return 0, err
	}
	addr, ok := ln.Addr().(*net.TCPAddr)
	_ = ln.Close()
	if !ok || addr.Port <= 0 {
		return 0, errors.New("Unable to allocate HTTP app-server port")
	}
	return addr.Port, nil
}

// OpencodeAppServer owns the reusable warm HTTPAppServerProcess across turns for one conversation.
type OpencodeAppServer struct {
	mu      sync.Mutex
	current *warmOpencodeServer
}

type warmOpencodeServer struct {
	fingerprint string
	proc        *HTTPAppServerProcess
}

// NewOpencodeAppServer constructs an empty warm OpencodeAppServer container.
func NewOpencodeAppServer() *OpencodeAppServer {
	return &OpencodeAppServer{}
}

// Reuse returns the currently running HTTPAppServerProcess if its fingerprint matches.
func (s *OpencodeAppServer) Reuse(fingerprint string) *HTTPAppServerProcess {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current != nil && s.current.fingerprint == fingerprint && s.current.proc.IsRunning() {
		return s.current.proc
	}
	return nil
}

// Replace stops any previous warm process and installs proc under fingerprint.
func (s *OpencodeAppServer) Replace(fingerprint string, proc *HTTPAppServerProcess) {
	s.mu.Lock()
	prev := s.current
	s.current = &warmOpencodeServer{fingerprint: fingerprint, proc: proc}
	s.mu.Unlock()
	if prev != nil && prev.proc != nil && prev.proc != proc {
		prev.proc.Close()
	}
}

// Stop shuts down the active warm process (or only proc if provided and still current).
func (s *OpencodeAppServer) Stop(procs ...*HTTPAppServerProcess) {
	s.mu.Lock()
	var target *HTTPAppServerProcess
	if len(procs) > 0 {
		want := procs[0]
		if want != nil && s.current != nil && s.current.proc == want {
			target = s.current.proc
			s.current = nil
		}
	} else if s.current != nil {
		target = s.current.proc
		s.current = nil
	}
	s.mu.Unlock()

	if target != nil {
		target.Close()
	}
}
