package terminal

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	"github.com/google/uuid"
)

// Session represents one active PTY child shell session.
type Session struct {
	ID        string
	Cols      int
	Rows      int
	CreatedAt time.Time

	ptmx *os.File
	cmd  *exec.Cmd

	mu      sync.Mutex
	closed  bool
	exited  bool
	exitErr error
	done    chan struct{}
}

// Read reads output from the PTY master FD, normalizing Linux EIO on slave close to io.EOF.
func (s *Session) Read(p []byte) (int, error) {
	n, err := s.ptmx.Read(p)
	if err != nil {
		if errors.Is(err, syscall.EIO) || errors.Is(err, os.ErrClosed) {
			return n, io.EOF
		}
	}
	return n, err
}

// Write writes input bytes to the PTY master FD.
func (s *Session) Write(p []byte) (int, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return 0, os.ErrClosed
	}
	f := s.ptmx
	s.mu.Unlock()
	return f.Write(p)
}

// Resize updates the PTY window size (clamped to safe bounds).
func (s *Session) Resize(cols, rows int) error {
	c, r := ClampDimensions(cols, rows)
	s.mu.Lock()
	if s.closed || s.exited {
		s.mu.Unlock()
		return nil
	}
	defer s.mu.Unlock()
	s.Cols = c
	s.Rows = r
	// Setsize extracts the raw descriptor. Keep Kill from closing it
	// until the ioctl has completed.
	return pty.Setsize(s.ptmx, &pty.Winsize{
		Cols: uint16(c),
		Rows: uint16(r),
	})
}

// Done is closed once the PTY child process has been reaped by cmd.Wait().
func (s *Session) Done() <-chan struct{} {
	return s.done
}

// ExitErr returns the child process exit error after Done() is closed.
func (s *Session) ExitErr() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exitErr
}

// Kill terminates the PTY child process group (SIGHUP -> SIGTERM -> SIGKILL),
// closes the master FD, and waits for process reaping so no zombies or FDs leak.
// Safe to call multiple times concurrently.
func (s *Session) Kill() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		<-s.done
		return nil
	}
	s.closed = true
	exited := s.exited
	var pid int
	if !exited && s.cmd != nil && s.cmd.Process != nil {
		pid = s.cmd.Process.Pid
	}
	ptmx := s.ptmx
	if pid > 0 {
		// pty.StartWithSize starts the shell in its own session / process group (pgid == pid).
		_ = syscall.Kill(-pid, syscall.SIGHUP)
		_ = syscall.Kill(-pid, syscall.SIGTERM)
	}
	s.mu.Unlock()

	var closeErr error
	if ptmx != nil {
		closeErr = ptmx.Close()
	}

	if pid > 0 {
		select {
		case <-s.done:
		case <-time.After(300 * time.Millisecond):
			s.mu.Lock()
			if !s.exited {
				_ = syscall.Kill(-pid, syscall.SIGKILL)
			}
			s.mu.Unlock()
			select {
			case <-s.done:
			case <-time.After(2 * time.Second):
			}
		}
	} else {
		<-s.done
	}

	if errors.Is(closeErr, os.ErrClosed) {
		return nil
	}
	return closeErr
}

// ManagerOptions configures a terminal Manager.
type ManagerOptions struct {
	MaxSessions       int
	GetPlaygroundsDir func() string
	GetAgentPassword  func() string
	FlushInterval     time.Duration
	ShellOverride     string
	BaseEnv           []string
}

// Manager owns active PTY terminal sessions and serves /ws-terminal WebSocket connections.
type Manager struct {
	opts ManagerOptions

	mu       sync.RWMutex
	sessions map[string]*Session
}

// TerminalManager is an alias for Manager for caller convenience.
type TerminalManager = Manager

// NewManager creates a new PTY terminal Manager.
func NewManager(opts ...ManagerOptions) *Manager {
	var o ManagerOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	if o.FlushInterval <= 0 {
		o.FlushInterval = DefaultFlushInterval
	}
	return &Manager{
		opts:     o,
		sessions: make(map[string]*Session),
	}
}

// Create spawns a new PTY shell session clamped to safe dimensions in cwd (or playground fallback).
func (m *Manager) Create(id string, cols, rows int, cwd string) (*Session, error) {
	if id == "" {
		id = uuid.NewString()
	}
	if cols <= 0 {
		cols = DefaultCols
	}
	if rows <= 0 {
		rows = DefaultRows
	}
	c, r := ClampDimensions(cols, rows)

	shell := m.opts.ShellOverride
	if shell == "" {
		shell = ResolveShell()
	}
	sessionCwd := ResolveCwd(cwd)

	// Reserve capacity before starting a process. Concurrent upgrades must
	// not both claim the last slot, or outlive CloseAll while spawning.
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, replacing := m.sessions[id]; !replacing && m.opts.MaxSessions > 0 && len(m.sessions) >= m.opts.MaxSessions {
		return nil, errors.New("terminal session limit reached")
	}
	cmd := exec.Command(shell)
	cmd.Dir = sessionCwd
	cmd.Env = BuildEnv(m.opts.BaseEnv)

	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{
		Cols: uint16(c),
		Rows: uint16(r),
	})
	if err != nil {
		return nil, err
	}

	sess := &Session{
		ID:        id,
		Cols:      c,
		Rows:      r,
		CreatedAt: time.Now(),
		ptmx:      ptmx,
		cmd:       cmd,
		done:      make(chan struct{}),
	}

	// Reap the child process exactly once so zombies never accumulate.
	go func() {
		waitErr := cmd.Wait()
		sess.mu.Lock()
		sess.exitErr = waitErr
		sess.exited = true
		sess.mu.Unlock()
		close(sess.done)
	}()

	if existing, exists := m.sessions[id]; exists {
		delete(m.sessions, id)
		go func() { _ = existing.Kill() }()
	}
	m.sessions[id] = sess

	return sess, nil
}

// Get looks up an active PTY session by ID.
func (m *Manager) Get(id string) (*Session, bool) {
	m.mu.RLock()
	s, ok := m.sessions[id]
	m.mu.RUnlock()
	return s, ok
}

// Write forwards raw bytes to session id. No-op if session does not exist.
func (m *Manager) Write(id string, data []byte) error {
	s, ok := m.Get(id)
	if !ok {
		return nil
	}
	_, err := s.Write(data)
	return err
}

// WriteString forwards string input to session id.
func (m *Manager) WriteString(id, text string) error {
	return m.Write(id, []byte(text))
}

// Resize updates the window size of session id, swallowing errors if the PTY has already exited.
func (m *Manager) Resize(id string, cols, rows int) {
	s, ok := m.Get(id)
	if !ok {
		return
	}
	_ = s.Resize(cols, rows)
}

// Kill terminates and removes session id. No-op if session does not exist.
func (m *Manager) Kill(id string) {
	m.mu.Lock()
	s, ok := m.sessions[id]
	if ok {
		delete(m.sessions, id)
	}
	m.mu.Unlock()
	if !ok {
		return
	}
	_ = s.Kill()
}

// SessionCount returns the number of currently tracked PTY sessions.
func (m *Manager) SessionCount() int {
	m.mu.RLock()
	n := len(m.sessions)
	m.mu.RUnlock()
	return n
}

// CloseAll kills and reaps every active PTY session.
func (m *Manager) CloseAll() {
	m.mu.Lock()
	all := make([]*Session, 0, len(m.sessions))
	for id, s := range m.sessions {
		all = append(all, s)
		delete(m.sessions, id)
	}
	m.mu.Unlock()

	var wg sync.WaitGroup
	for _, s := range all {
		wg.Add(1)
		go func(sess *Session) {
			defer wg.Done()
			_ = sess.Kill()
		}(s)
	}
	wg.Wait()
}

// Shutdown aliases CloseAll for server graceful shutdown hooks.
func (m *Manager) Shutdown() {
	m.CloseAll()
}
