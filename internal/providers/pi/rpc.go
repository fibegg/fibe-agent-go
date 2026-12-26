package pi

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/provider"
)

const (
	piLaunchError   = "Could not launch Pi. Set PI_VERSION or install pi on PATH."
	piMaxBufferSize = 64 * 1024 * 1024
)

var (
	piQuotaErrRe   = regexp.MustCompile(`(?i)429|rate.limit|quota|insufficient (funds|credits)`)
	piAuthErrRe    = regexp.MustCompile(`(?i)401|403|unauthori[sz]ed|api.key|authentication`)
	piModelErrRe   = regexp.MustCompile(`(?i)model not found|no model`)
	piConnectErrRe = regexp.MustCompile(`(?i)ECONNREFUSED|fetch failed|connect timeout`)
)

// PiError maps raw upstream Pi errors to sanitized user-safe errors without leaking secrets or payloads.
func PiError(detail any) error {
	message, _ := detail.(string)
	switch {
	case piQuotaErrRe.MatchString(message):
		return errors.New("Pi provider quota or rate limit exceeded")
	case piAuthErrRe.MatchString(message):
		return errors.New("Pi provider authentication failed. Check your API key.")
	case piModelErrRe.MatchString(message):
		return errors.New("Pi model unavailable. Refresh models or check credentials.")
	case piConnectErrRe.MatchString(message):
		return errors.New("Pi could not connect to the model endpoint")
	default:
		return errors.New("Pi provider request failed")
	}
}

type pendingPiReq struct {
	resCh chan piReply
}

type piReply struct {
	data map[string]any
	err  error
}

type activePiTurn struct {
	onEvent func(map[string]any)
	onFail  func(error)
}

// PiRPCProcess manages a persistent `pi --mode rpc` stdio JSONL child process.
type PiRPCProcess struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	writeMu sync.Mutex

	mu        sync.Mutex
	pending   map[string]*pendingPiReq
	turn      *activePiTurn
	unsettled bool
	sequence  int64
	closed    bool
	failErr   error
	exited    chan struct{}
	closeOnce sync.Once
}

// NewPiRPCProcess spawns `command --mode rpc <args...>` in cwd with env.
func NewPiRPCProcess(command, cwd string, env []string, args []string) *PiRPCProcess {
	p := &PiRPCProcess{
		pending: make(map[string]*pendingPiReq),
		exited:  make(chan struct{}),
	}

	fullArgs := make([]string, 0, len(args)+2)
	fullArgs = append(fullArgs, "--mode", "rpc")
	fullArgs = append(fullArgs, args...)

	cmd := exec.Command(command, fullArgs...)
	cmd.Dir = cwd
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		p.closed = true
		p.failErr = errors.New(piLaunchError)
		close(p.exited)
		return p
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		p.closed = true
		p.failErr = errors.New(piLaunchError)
		close(p.exited)
		return p
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		p.closed = true
		p.failErr = errors.New(piLaunchError)
		close(p.exited)
		return p
	}

	p.cmd = cmd
	p.stdin = stdin

	go func() {
		defer close(p.exited)
		p.readLoop(stdout)
		_ = cmd.Wait()
		p.fail(errors.New("Pi exited before completing the request"))
	}()

	return p
}

// Alive reports whether the RPC process has not been closed or failed.
func (p *PiRPCProcess) Alive() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.closed
}

func (p *PiRPCProcess) readLoop(stdout io.Reader) {
	p.readRecords(stdout, piMaxBufferSize)
}

// readRecords consumes LF-delimited frames, preserving Unicode separators
// inside JSON. Append partial records once and cap even the final fragment.
func (p *PiRPCProcess) readRecords(stdout io.Reader, limit int) {
	reader := bufio.NewReaderSize(stdout, 4096)
	var carry []byte
	for p.Alive() {
		fragment, err := reader.ReadSlice('\n')
		if err == nil {
			fragment = fragment[:len(fragment)-1]
		}
		if len(fragment) > limit-len(carry) {
			p.fail(errors.New("Pi record too large"))
			return
		}
		switch err {
		case bufio.ErrBufferFull:
			carry = append(carry, fragment...)
			continue
		case io.EOF:
			// A partial final line is not a committed frame.
			return
		case nil:
			if len(carry) > 0 {
				fragment = append(carry, fragment...)
				carry = nil
			}
			line := string(fragment)
			if strings.TrimSpace(line) != "" {
				p.handleLine(line)
			}
		default:
			p.fail(errors.New("Pi output closed"))
			return
		}
	}
}

func (p *PiRPCProcess) handleLine(line string) {
	var parsed any
	if err := json.Unmarshal([]byte(line), &parsed); err != nil {
		p.fail(errors.New("Invalid Pi event stream"))
		return
	}
	record := provider.AsRecord(parsed)
	recType, _ := record["type"].(string)

	switch recType {
	case "response":
		idKey := stringifyID(record["id"])
		p.mu.Lock()
		req, ok := p.pending[idKey]
		if ok {
			delete(p.pending, idKey)
		}
		p.mu.Unlock()
		if !ok {
			return
		}
		if success, _ := record["success"].(bool); success {
			req.resCh <- piReply{data: provider.AsRecord(record["data"])}
		} else {
			req.resCh <- piReply{err: PiError(record["error"])}
		}
	case "extension_ui_request":
		method, _ := record["method"].(string)
		switch method {
		case "input", "select", "editor", "confirm":
			_ = p.send(map[string]any{
				"type":      "extension_ui_response",
				"id":        record["id"],
				"cancelled": true,
			})
		}
	default:
		p.mu.Lock()
		turn := p.turn
		p.mu.Unlock()
		if turn != nil {
			turn.onEvent(record)
		}
	}
}

func stringifyID(v any) string {
	switch val := v.(type) {
	case string:
		return val
	case float64:
		return strconv.FormatFloat(val, 'f', -1, 64)
	case int:
		return strconv.Itoa(val)
	case int64:
		return strconv.FormatInt(val, 10)
	case json.Number:
		return val.String()
	default:
		return ""
	}
}

func (p *PiRPCProcess) send(record map[string]any) error {
	p.mu.Lock()
	if p.cmd == nil || p.cmd.Process == nil {
		err := p.failErr
		p.mu.Unlock()
		if err != nil {
			return err
		}
		return errors.New(piLaunchError)
	}
	if p.closed || p.stdin == nil {
		p.mu.Unlock()
		return errors.New("Pi process is unavailable")
	}
	stdin := p.stdin
	p.mu.Unlock()

	encoded, err := json.Marshal(record)
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')

	p.writeMu.Lock()
	_, err = stdin.Write(encoded)
	p.writeMu.Unlock()
	if err != nil {
		p.fail(errors.New("Pi input closed"))
		return err
	}
	return nil
}

// Request sends a typed JSONL request to Pi and awaits its matching response.
func (p *PiRPCProcess) Request(ctx context.Context, cmdType string, fields map[string]any, timeout time.Duration) (map[string]any, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}

	p.mu.Lock()
	if p.closed {
		err := p.failErr
		p.mu.Unlock()
		if err != nil {
			return nil, err
		}
		return nil, errors.New("Pi process is unavailable")
	}
	p.sequence++
	id := strconv.FormatInt(p.sequence, 10)
	req := &pendingPiReq{resCh: make(chan piReply, 1)}
	p.pending[id] = req
	p.mu.Unlock()

	payload := make(map[string]any, len(fields)+2)
	for k, v := range fields {
		payload[k] = v
	}
	payload["type"] = cmdType
	payload["id"] = id

	if err := p.send(payload); err != nil {
		p.mu.Lock()
		delete(p.pending, id)
		p.mu.Unlock()
		return nil, err
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case rep := <-req.resCh:
		return rep.data, rep.err
	case <-timer.C:
		p.mu.Lock()
		delete(p.pending, id)
		p.mu.Unlock()
		return nil, errors.New("Pi timed out waiting for " + cmdType)
	case <-ctx.Done():
		p.mu.Lock()
		delete(p.pending, id)
		p.mu.Unlock()
		return nil, ctx.Err()
	}
}

// Prompt sends a prompt command and streams untagged session events until agent_settled.
func (p *PiRPCProcess) Prompt(ctx context.Context, message string, onEvent func(map[string]any), timeout time.Duration) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}

	p.mu.Lock()
	if p.turn != nil || p.unsettled {
		p.mu.Unlock()
		return errors.New("Pi is already processing a turn")
	}
	if p.closed {
		err := p.failErr
		p.mu.Unlock()
		if err != nil {
			return err
		}
		return errors.New("Pi process is unavailable")
	}

	var turnMu sync.Mutex
	accepted := false
	settled := false
	finished := false
	doneCh := make(chan error, 1)

	finish := func(err error) {
		turnMu.Lock()
		if finished {
			turnMu.Unlock()
			return
		}
		if err == nil && !(accepted && settled) {
			turnMu.Unlock()
			return
		}
		finished = true
		turnMu.Unlock()

		p.mu.Lock()
		p.turn = nil
		p.mu.Unlock()
		doneCh <- err
	}

	p.unsettled = true
	p.turn = &activePiTurn{
		onEvent: func(data map[string]any) {
			if data["type"] != "agent_settled" {
				if onEvent != nil {
					onEvent(data)
				}
				return
			}
			p.mu.Lock()
			p.unsettled = false
			p.mu.Unlock()

			turnMu.Lock()
			settled = true
			turnMu.Unlock()

			if aborted, _ := data["aborted"].(bool); aborted {
				finish(provider.ErrInterrupted)
			} else {
				finish(nil)
			}
		},
		onFail: finish,
	}
	p.mu.Unlock()

	go func() {
		data, err := p.Request(ctx, "prompt", map[string]any{"message": message}, 30*time.Second)
		if err != nil {
			finish(err)
			return
		}
		ok := data["disposition"] == "started"
		if !ok {
			p.mu.Lock()
			p.unsettled = false
			p.mu.Unlock()
			finish(errors.New("Pi did not start a model turn"))
			return
		}
		turnMu.Lock()
		accepted = true
		turnMu.Unlock()
		finish(nil)
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case err := <-doneCh:
		return err
	case <-timer.C:
		finish(errors.New("Pi turn timed out"))
		return <-doneCh
	case <-ctx.Done():
		finish(ctx.Err())
		return <-doneCh
	}
}

func (p *PiRPCProcess) fail(err error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	p.failErr = err
	pendings := make([]*pendingPiReq, 0, len(p.pending))
	for k, req := range p.pending {
		pendings = append(pendings, req)
		delete(p.pending, k)
	}
	turn := p.turn
	p.turn = nil
	p.mu.Unlock()

	for _, req := range pendings {
		req.resCh <- piReply{err: err}
	}
	if turn != nil {
		turn.onFail(err)
	}
}

// Close gracefully stops the Pi process, sending clear_queue + abort when interrupting an unsettled turn.
func (p *PiRPCProcess) Close(interrupt bool) error {
	p.mu.Lock()
	needInterrupt := !p.closed && interrupt && p.unsettled
	p.mu.Unlock()

	if needInterrupt {
		// Fibe owns the queue. Pi's abort resumes any pending native follow-ups.
		_, _ = p.Request(context.Background(), "clear_queue", nil, 1*time.Second)
		_, _ = p.Request(context.Background(), "abort", nil, 2*time.Second)
	}

	if interrupt {
		p.fail(provider.ErrInterrupted)
	} else {
		p.fail(errors.New("Pi process stopped"))
	}

	p.closeOnce.Do(func() {
		p.mu.Lock()
		stdin := p.stdin
		p.stdin = nil
		p.mu.Unlock()
		if stdin != nil {
			p.writeMu.Lock()
			_ = stdin.Close()
			p.writeMu.Unlock()
		}
	})

	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	select {
	case <-p.exited:
		return nil
	case <-timer.C:
		p.mu.Lock()
		cmd := p.cmd
		p.mu.Unlock()
		if cmd != nil && cmd.Process != nil {
			// Descendants can outlive the leader while holding its output pipe.
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		<-p.exited
		return nil
	}
}
