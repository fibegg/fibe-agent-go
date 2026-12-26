package playgrounds

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// ConfigProvider supplies workspace and host path configuration to playground services.
type ConfigProvider interface {
	GetPlaygroundsDir() string
	GetHostRoot() string
	GetHostRootDomain() string
}

// StaticConfig is a simple ConfigProvider value implementation useful for wiring and tests.
type StaticConfig struct {
	PlaygroundsDir string
	HostRoot       string
	HostRootDomain string
}

func (c StaticConfig) GetPlaygroundsDir() string { return c.PlaygroundsDir }
func (c StaticConfig) GetHostRoot() string {
	if c.HostRoot == "" {
		return "/opt/fibe"
	}
	return c.HostRoot
}
func (c StaticConfig) GetHostRootDomain() string { return c.HostRootDomain }

// MutationGuard gates mutating playground operations (provided by FileCheckpointsService).
// When nil, operations execute directly.
type MutationGuard interface {
	Mutation(ctx context.Context, fn func(context.Context) error) error
}

// CommandOptions controls external process execution.
type CommandOptions struct {
	Dir          string
	Env          []string
	Timeout      time.Duration
	MaxBuffer    int
	AllowNonZero bool
}

// CommandResult captures stdout, stderr, and exit status from an external command.
type CommandResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// CommandError describes a failed external command execution while preserving stdout/stderr.
type CommandError struct {
	Name     string
	Args     []string
	ExitCode int
	Stdout   string
	Stderr   string
	Err      error
}

func (e *CommandError) Error() string {
	if e.Stderr != "" {
		return fmt.Sprintf("%s failed (exit %d): %s", e.Name, e.ExitCode, e.Stderr)
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return fmt.Sprintf("%s failed (exit %d)", e.Name, e.ExitCode)
}

func (e *CommandError) Unwrap() error {
	return e.Err
}

// CommandRunner executes external CLI binaries (fibe, git, gh).
type CommandRunner interface {
	Run(ctx context.Context, name string, args []string, opts CommandOptions) (CommandResult, error)
}

// ExecCommandRunner is the default CommandRunner backed by os/exec.
type ExecCommandRunner struct{}

const defaultMaxCommandBuffer = 10 * 1024 * 1024

type cappedBuffer struct {
	buf      bytes.Buffer
	limit    int
	overflow bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if c.limit <= 0 {
		return c.buf.Write(p)
	}
	rem := c.limit - c.buf.Len()
	if len(p) > rem {
		if rem > 0 {
			_, _ = c.buf.Write(p[:rem])
		}
		c.overflow = true
		return 0, fmt.Errorf("command output exceeded max buffer of %d bytes", c.limit)
	}
	return c.buf.Write(p)
}

// commandStopGrace is how long a stopped command has to clean up before SIGKILL.
const commandStopGrace = 5 * time.Second

// Run executes name with args using exec.CommandContext.
func (ExecCommandRunner) Run(ctx context.Context, name string, args []string, opts CommandOptions) (CommandResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx := ctx
	var cancel context.CancelFunc
	if opts.Timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
	}

	cmd := exec.CommandContext(runCtx, name, args...)
	// SIGTERM lets Git remove its lock files.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = commandStopGrace
	if opts.Dir != "" {
		cmd.Dir = opts.Dir
	}
	if opts.Env != nil {
		cmd.Env = opts.Env
	}

	limit := opts.MaxBuffer
	if limit <= 0 {
		limit = defaultMaxCommandBuffer
	}
	stdout := &cappedBuffer{limit: limit}
	stderr := &cappedBuffer{limit: limit}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	err := cmd.Run()
	// The command succeeded; only a process it left behind still holds the output.
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
			if opts.AllowNonZero && !stdout.overflow && !stderr.overflow {
				return CommandResult{
					Stdout:   stdout.buf.String(),
					Stderr:   stderr.buf.String(),
					ExitCode: exitCode,
				}, nil
			}
		} else {
			exitCode = -1
		}
		return CommandResult{
			Stdout:   stdout.buf.String(),
			Stderr:   stderr.buf.String(),
			ExitCode: exitCode,
		}, &CommandError{
			Name:     name,
			Args:     append([]string(nil), args...),
			ExitCode: exitCode,
			Stdout:   stdout.buf.String(),
			Stderr:   stderr.buf.String(),
			Err:      err,
		}
	}

	return CommandResult{
		Stdout:   stdout.buf.String(),
		Stderr:   stderr.buf.String(),
		ExitCode: 0,
	}, nil
}

// coalescer shares a single in-flight execution per key across concurrent callers
// and removes the entry immediately upon settlement (no TTL cache).
type coalescer struct {
	mu       sync.Mutex
	inflight map[string]*inflightCall
}

type inflightCall struct {
	done chan struct{}
	val  any
	err  error
}

func newCoalescer() *coalescer {
	return &coalescer{
		inflight: make(map[string]*inflightCall),
	}
}

func coalesceDo[T any](ctx context.Context, c *coalescer, key string, fn func(context.Context) (T, error)) (T, error) {
	c.mu.Lock()
	if existing, ok := c.inflight[key]; ok {
		c.mu.Unlock()
		select {
		case <-existing.done:
			if existing.err != nil {
				var zero T
				return zero, existing.err
			}
			return existing.val.(T), nil
		case <-ctx.Done():
			var zero T
			return zero, ctx.Err()
		}
	}

	call := &inflightCall{done: make(chan struct{})}
	c.inflight[key] = call
	c.mu.Unlock()

	go func() {
		// Detach cancellation from the first caller so canceling one waiter does not
		// abort the shared result for other concurrent waiters.
		// Tree and stats reads must still terminate when all callers go away.
		runCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		val, err := fn(runCtx)
		call.val = val
		call.err = err

		c.mu.Lock()
		if c.inflight[key] == call {
			delete(c.inflight, key)
		}
		c.mu.Unlock()
		close(call.done)
	}()

	select {
	case <-call.done:
		if call.err != nil {
			var zero T
			return zero, call.err
		}
		return call.val.(T), nil
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}
