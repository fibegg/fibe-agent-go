package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/logger"
)

// JSONLineRPCMessage represents a bidirectional JSON-RPC message over newline-delimited stdio.
type JSONLineRPCMessage struct {
	ID     any             `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  json.RawMessage `json:"error,omitempty"`
}

// JSONLineRPCResponseError wraps an error response payload returned by the peer.
type JSONLineRPCResponseError struct {
	Msg      string
	Response json.RawMessage
}

func (e *JSONLineRPCResponseError) Error() string { return e.Msg }

// JSONLineRPCOptions configures a JSONLineRPCProcess.
type JSONLineRPCOptions struct {
	Dir              string
	Env              []string
	Logger           *logger.Logger
	RequestTimeout   time.Duration
	MaxLineBytes     int
	StderrTailBytes  int
	HandleRequest    func(ctx context.Context, method string, params json.RawMessage) (any, bool, error)
}

type pendingRPC struct {
	resCh chan rpcReply
}

type rpcReply struct {
	result json.RawMessage
	err    error
}

// JSONLineRPCProcess manages a long-lived or per-turn newline-delimited JSON-RPC child process.
// Memory-conscious: uses a 4 KiB initial scanner buffer (growing only when needed) and caps stderr tail to 8 KiB.
type JSONLineRPCProcess struct {
	command string
	args    []string
	opts    JSONLineRPCOptions

	mu            sync.Mutex
	cmd           *exec.Cmd
	stdin         io.WriteCloser
	writeMu       sync.Mutex
	nextID        int64
	closed        bool
	started       bool
	stderrTail    []byte
	pending       map[string]*pendingRPC
	notifHandlers map[int]func(JSONLineRPCMessage)
	closeHandlers map[int]func(error)
	nextHandlerID int
	procCtx       context.Context
	procCancel    context.CancelFunc
}

func NewJSONLineRPCProcess(command string, args []string, opts JSONLineRPCOptions) *JSONLineRPCProcess {
	if opts.RequestTimeout <= 0 {
		opts.RequestTimeout = 60 * time.Second
	}
	if opts.MaxLineBytes <= 0 {
		opts.MaxLineBytes = 32 * 1024 * 1024 // 32 MiB max line, 4 KiB initial allocation
	}
	if opts.StderrTailBytes <= 0 {
		opts.StderrTailBytes = 8 * 1024
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &JSONLineRPCProcess{
		command:       command,
		args:          args,
		opts:          opts,
		nextID:        1,
		pending:       make(map[string]*pendingRPC),
		notifHandlers: make(map[int]func(JSONLineRPCMessage)),
		closeHandlers: make(map[int]func(error)),
		procCtx:       ctx,
		procCancel:    cancel,
	}
}

func normalizeRPCIDKey(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var s string
	if json.Unmarshal(trimmed, &s) == nil {
		return "s:" + s
	}
	var n json.Number
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if dec.Decode(&n) == nil {
		return "n:" + n.String()
	}
	return string(trimmed)
}

func (p *JSONLineRPCProcess) ensureStarted() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return errors.New("app-server process is closed")
	}
	if p.started {
		return nil
	}

	cmd := exec.Command(p.command, p.args...)
	if p.opts.Dir != "" {
		cmd.Dir = p.opts.Dir
	}
	if len(p.opts.Env) > 0 {
		cmd.Env = p.opts.Env
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}

	p.cmd = cmd
	p.stdin = stdin
	p.started = true

	var ioWg sync.WaitGroup
	ioWg.Add(2)

	go func() {
		defer ioWg.Done()
		buf := make([]byte, 2048)
		for {
			n, rErr := stderr.Read(buf)
			if n > 0 {
				p.mu.Lock()
				p.stderrTail = append(p.stderrTail, buf[:n]...)
				if len(p.stderrTail) > p.opts.StderrTailBytes {
					p.stderrTail = append([]byte(nil), p.stderrTail[len(p.stderrTail)-p.opts.StderrTailBytes:]...)
				}
				p.mu.Unlock()
			}
			if rErr != nil {
				return
			}
		}
	}()

	go func() {
		defer ioWg.Done()
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 4096), p.opts.MaxLineBytes)
		for scanner.Scan() {
			p.handleLine(scanner.Bytes())
		}
	}()

	go func() {
		ioWg.Wait()
		waitErr := cmd.Wait()
		p.mu.Lock()
		detail := strings.TrimSpace(string(p.stderrTail))
		var exitErr error
		if detail != "" {
			exitErr = errors.New(detail)
		} else if waitErr != nil {
			exitErr = fmt.Errorf("app-server exited: %w", waitErr)
		} else {
			exitErr = errors.New("app-server exited with code 0")
		}
		p.cmd = nil
		p.stdin = nil
		p.started = false
		pendings := make([]*pendingRPC, 0, len(p.pending))
		for k, pr := range p.pending {
			pendings = append(pendings, pr)
			delete(p.pending, k)
		}
		handlers := make([]func(error), 0, len(p.closeHandlers))
		for _, h := range p.closeHandlers {
			handlers = append(handlers, h)
		}
		p.mu.Unlock()

		for _, pr := range pendings {
			pr.resCh <- rpcReply{err: exitErr}
		}
		for _, h := range handlers {
			h(exitErr)
		}
	}()

	return nil
}

func (p *JSONLineRPCProcess) writeJSON(msg any) error {
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	p.mu.Lock()
	stdin := p.stdin
	closed := p.closed
	p.mu.Unlock()
	if closed || stdin == nil {
		return errors.New("app-server stdin is not writable")
	}
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	_, err = stdin.Write(b)
	return err
}

// Request sends a JSON-RPC request and awaits the matching response or timeout/ctx cancellation.
func (p *JSONLineRPCProcess) Request(ctx context.Context, method string, params any, timeout ...time.Duration) (json.RawMessage, error) {
	if err := p.ensureStarted(); err != nil {
		return nil, err
	}
	to := p.opts.RequestTimeout
	if len(timeout) > 0 && timeout[0] > 0 {
		to = timeout[0]
	}

	p.mu.Lock()
	id := p.nextID
	p.nextID++
	key := fmt.Sprintf("n:%d", id)
	pr := &pendingRPC{resCh: make(chan rpcReply, 1)}
	p.pending[key] = pr
	p.mu.Unlock()

	payload := map[string]any{
		"method": method,
		"id":     id,
	}
	if params != nil {
		payload["params"] = params
	}
	if err := p.writeJSON(payload); err != nil {
		p.mu.Lock()
		delete(p.pending, key)
		p.mu.Unlock()
		return nil, err
	}

	reqCtx, cancel := context.WithTimeout(ctx, to)
	defer cancel()

	select {
	case rep := <-pr.resCh:
		return rep.result, rep.err
	case <-reqCtx.Done():
		p.mu.Lock()
		delete(p.pending, key)
		p.mu.Unlock()
		if errors.Is(reqCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			return nil, fmt.Errorf("Timed out waiting for app-server response to %s", method)
		}
		return nil, reqCtx.Err()
	}
}

// Notify sends a JSON-RPC notification without expecting a response.
func (p *JSONLineRPCProcess) Notify(method string, params any) error {
	if err := p.ensureStarted(); err != nil {
		return err
	}
	payload := map[string]any{"method": method}
	if params != nil {
		payload["params"] = params
	}
	return p.writeJSON(payload)
}

// OnNotification registers a handler for server notifications and returns an unsubscribe function.
func (p *JSONLineRPCProcess) OnNotification(fn func(JSONLineRPCMessage)) func() {
	p.mu.Lock()
	id := p.nextHandlerID
	p.nextHandlerID++
	p.notifHandlers[id] = fn
	p.mu.Unlock()
	return func() {
		p.mu.Lock()
		delete(p.notifHandlers, id)
		p.mu.Unlock()
	}
}

// OnClose registers a handler invoked when the process terminates and returns an unsubscribe function.
func (p *JSONLineRPCProcess) OnClose(fn func(error)) func() {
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

// Close terminates the process and rejects any pending requests.
func (p *JSONLineRPCProcess) Close(sig ...syscall.Signal) {
	signalToUse := syscall.SIGTERM
	if len(sig) > 0 {
		signalToUse = sig[0]
	}
	p.procCancel()
	p.mu.Lock()
	p.closed = true
	cmd := p.cmd
	stdin := p.stdin
	p.cmd = nil
	p.stdin = nil
	pendings := make([]*pendingRPC, 0, len(p.pending))
	for k, pr := range p.pending {
		pendings = append(pendings, pr)
		delete(p.pending, k)
	}
	p.mu.Unlock()

	if stdin != nil {
		_ = stdin.Close()
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Signal(signalToUse)
	}
	closeErr := errors.New("app-server process closed")
	for _, pr := range pendings {
		pr.resCh <- rpcReply{err: closeErr}
	}
}

func (p *JSONLineRPCProcess) handleLine(rawLine []byte) {
	trimmed := bytes.TrimSpace(rawLine)
	if len(trimmed) == 0 {
		return
	}
	var rawFields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &rawFields); err != nil {
		if p.opts.Logger != nil {
			p.opts.Logger.Debug("Ignoring non-JSON app-server output: " + string(trimmed))
		}
		return
	}

	rawID, hasID := rawFields["id"]
	rawMethod, hasMethod := rawFields["method"]
	var methodStr string
	if hasMethod {
		_ = json.Unmarshal(rawMethod, &methodStr)
	}

	// Server-initiated request (both id and method present — note server IDs can collide with client IDs).
	if hasID && len(bytes.TrimSpace(rawID)) > 0 && !bytes.Equal(bytes.TrimSpace(rawID), []byte("null")) && methodStr != "" {
		params := rawFields["params"]
		idCopy := append(json.RawMessage(nil), rawID...)
		go p.replyToServerRequest(idCopy, methodStr, params)
		return
	}

	_, hasResult := rawFields["result"]
	rawErr, hasError := rawFields["error"]
	if hasID && (hasResult || hasError) {
		key := normalizeRPCIDKey(rawID)
		p.mu.Lock()
		pr, ok := p.pending[key]
		if ok {
			delete(p.pending, key)
		}
		p.mu.Unlock()
		if !ok {
			return
		}
		if hasError && len(bytes.TrimSpace(rawErr)) > 0 && !bytes.Equal(bytes.TrimSpace(rawErr), []byte("null")) {
			pr.resCh <- rpcReply{
				err: &JSONLineRPCResponseError{
					Msg:      extractRPCErrorMessage(rawErr),
					Response: append(json.RawMessage(nil), rawErr...),
				},
			}
		} else {
			pr.resCh <- rpcReply{
				result: append(json.RawMessage(nil), rawFields["result"]...),
			}
		}
		return
	}

	if methodStr != "" {
		var parsedID any
		if hasID {
			_ = json.Unmarshal(rawID, &parsedID)
		}
		msg := JSONLineRPCMessage{
			ID:     parsedID,
			Method: methodStr,
			Params: append(json.RawMessage(nil), rawFields["params"]...),
		}
		p.mu.Lock()
		handlers := make([]func(JSONLineRPCMessage), 0, len(p.notifHandlers))
		for _, h := range p.notifHandlers {
			handlers = append(handlers, h)
		}
		p.mu.Unlock()
		for _, h := range handlers {
			h(msg)
		}
	}
}

func (p *JSONLineRPCProcess) replyToServerRequest(rawID json.RawMessage, method string, params json.RawMessage) {
	p.mu.Lock()
	closed := p.closed
	p.mu.Unlock()
	if closed {
		return
	}

	var resp map[string]any
	if p.opts.HandleRequest == nil {
		resp = map[string]any{
			"id":    rawID,
			"error": map[string]any{"code": -32601, "message": "Method not found"},
		}
	} else {
		res, handled, err := p.opts.HandleRequest(p.procCtx, method, params)
		if err != nil {
			resp = map[string]any{
				"id":    rawID,
				"error": map[string]any{"code": -32603, "message": "Internal error"},
			}
		} else if !handled {
			resp = map[string]any{
				"id":    rawID,
				"error": map[string]any{"code": -32601, "message": "Method not found"},
			}
		} else {
			resp = map[string]any{
				"id":     rawID,
				"result": res,
			}
		}
	}

	if err := p.writeJSON(resp); err != nil {
		p.Close()
	}
}

func extractRPCErrorMessage(rawErr json.RawMessage) string {
	var s string
	if json.Unmarshal(rawErr, &s) == nil {
		return s
	}
	var obj struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(rawErr, &obj) == nil && obj.Message != "" {
		return obj.Message
	}
	return string(rawErr)
}
