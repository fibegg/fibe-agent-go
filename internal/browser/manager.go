package browser

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/google/uuid"
)

type State struct {
	Available    bool   `json:"available"`
	Phase        string `json:"phase"`
	Revision     string `json:"revision"`
	Conversation string `json:"conversationId,omitempty"`
	RetryStop    bool   `json:"retryStop,omitempty"`
	Error        string `json:"error,omitempty"`
	Reason       string `json:"reason,omitempty"`
	Resume       bool   `json:"resume,omitempty"`
	Stage        string `json:"stage,omitempty"`
	Keep         bool   `json:"keepOpen"`
}

type ticket struct {
	until    time.Time
	revision string
}
type session struct {
	cancel     context.CancelFunc
	closed     chan struct{}
	busy       bool
	controller bool
}
type Manager struct {
	opts       Options
	mu         sync.Mutex
	state      State
	live       *instance
	actor      *automation
	tickets    map[string]ticket
	sessions   map[string]*session
	job        context.CancelFunc
	done       chan struct{}
	returned   chan bool
	turns      map[string]string
	owningTurn string
	start      func(context.Context) (*instance, error)
	stop       func(*instance) error
	notify     func(string)
	pending    string
	closing    bool
	resume     func(context.Context, string, string) error
}

var (
	errConflict = errors.New("browser state changed, refresh and try again")
	errBusy     = errors.New("browser in use by another conversation")
	errPaused   = errors.New("browser paused for user control")
	errInactive = errors.New("browser requires an active user turn")
)

func New(o Options, notify func(string)) *Manager {
	m := &Manager{opts: o, notify: notify, stop: func(i *instance) error { return i.stop(o) }, turns: map[string]string{}, tickets: map[string]ticket{}, sessions: map[string]*session{}}
	o.progress = func(stage string) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.state.Phase == "starting" {
			m.state.Stage = stage
			m.change("starting")
		}
	}
	m.start = o.start
	m.state = State{Available: o.enabled(), Phase: "off", Revision: uuid.NewString()}
	if m.state.Available {
		m.restore()
	}
	return m
}

func (m *Manager) WaitingConversation() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pending != "" {
		return m.state.Conversation
	}
	return ""
}

func (m *Manager) State(conv string) State {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.state
	if s.Conversation != "" && s.Conversation != conv {
		s.Phase = "busy"
		s.Conversation = ""
		s.Reason = ""
		s.Error = ""
		s.RetryStop = false
		s.Keep = false
		s.Stage = ""
		s.Resume = false
	}
	return s
}

func (m *Manager) change(phase string) {
	m.state.Phase = phase
	if phase != "starting" {
		m.state.Stage = ""
	}
	m.state.Revision = uuid.NewString()
	clear(m.tickets)
	if m.notify != nil && m.state.Conversation != "" {
		m.notify(m.state.Conversation)
	}
}

func (m *Manager) revoke() {
	for _, s := range m.sessions {
		if s.cancel != nil {
			s.cancel()
			// The relay closes both sockets before trying to reacquire m.mu.
			<-s.closed
		}
	}
	clear(m.sessions)
	clear(m.tickets)
}

func (m *Manager) wake(ok bool) {
	if m.returned != nil {
		m.returned <- ok
		close(m.returned)
		m.returned = nil
	}
	m.state.Reason = ""
}

func (m *Manager) validate(conv, revision string) error {
	if m.closing || !m.state.Available || conv == "" {
		return errInactive
	}
	if m.state.Conversation != "" && m.state.Conversation != conv {
		return errBusy
	}
	if revision != m.state.Revision {
		return errConflict
	}
	return nil
}

// Start only once. The request returning or the panel closing must not
// cancel a pending image pull. Stop fences a late completion.
func (m *Manager) open(conv, revision, turn string) (<-chan struct{}, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if turn != "" && m.turns[conv] != turn {
		return nil, errInactive
	}
	if m.state.Conversation == conv && m.state.Phase == "starting" && turn == m.owningTurn {
		return m.done, nil
	}
	if err := m.validate(conv, revision); err != nil {
		return nil, err
	}
	if m.state.Resume && turn != "" {
		return nil, errPaused
	}
	if m.state.Phase == "ready" && turn != "" {
		m.revoke()
		m.change("agent")
	}
	if m.state.Phase == "agent" && turn != "" {
		m.owningTurn = turn
		m.forget()
		return nil, nil
	}
	if m.live != nil || m.state.Phase != "off" && m.state.Phase != "error" && m.state.Phase != "interrupted" {
		return nil, errConflict
	}
	m.state.Conversation = conv
	m.owningTurn = turn
	m.state.Error = ""
	m.state.Keep = turn == ""
	m.state.Stage = "preparing"
	m.change("starting")
	ctx, cancel := context.WithTimeout(context.Background(), m.opts.Startup)
	done := make(chan struct{})
	m.done = done
	m.job = cancel
	go func() {
		defer close(done)
		defer cancel()
		live, err := m.start(ctx)
		m.mu.Lock()
		defer m.mu.Unlock()
		m.live = live
		if m.state.Phase != "starting" {
			return
		}
		m.job = nil
		if err != nil {
			m.state.Error = err.Error()
			m.change("error")
			if m.pending == "" {
				m.state.Conversation = ""
			}
		} else if turn == "" {
			m.change("human")
		} else {
			m.change("agent")
		}
	}()
	return done, nil
}

func (m *Manager) stopLocked() <-chan struct{} {
	if m.state.Phase == "stopping" {
		return m.done
	}
	old := m.done
	if !m.closing {
		m.forget()
	}
	m.change("stopping")
	m.revoke()
	m.wake(false)
	if m.job != nil {
		m.job()
	}
	done := make(chan struct{})
	m.done = done
	go func() {
		defer close(done)
		if old != nil {
			<-old
		}
		m.mu.Lock()
		live, actor := m.live, m.actor
		m.live = nil
		m.actor = nil
		m.mu.Unlock()
		if actor != nil {
			actor.close()
		}
		var err error
		if live != nil {
			err = m.stop(live)
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		m.state.Error = ""
		m.state.RetryStop = false
		m.state.Keep = false
		m.job = nil
		m.owningTurn = ""
		if err != nil {
			m.state.RetryStop = true
			m.state.Error = "Could not stop browser. Retry stop."
			m.live = live
			m.change("error")
			return
		}
		m.change("off")
		m.state.Conversation = ""
	}()
	return done
}

func (m *Manager) Shutdown() {
	m.mu.Lock()
	m.closing = true
	var done <-chan struct{}
	if m.state.Phase != "off" {
		done = m.stopLocked()
	}
	m.mu.Unlock()
	if done != nil {
		<-done
	}
}

// Never switch to a writable stream until the MCP process and its
// debugging channel have both detached.
func (m *Manager) pauseLocked(next string) {
	m.change("pausing")
	m.revoke()
	if m.job != nil {
		m.job()
	}
	old := m.done
	actor := m.actor
	m.actor = nil
	done := make(chan struct{})
	m.done = done
	go func() {
		defer close(done)
		if old != nil {
			<-old
		}
		if actor != nil {
			actor.close()
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.state.Phase == "pausing" {
			m.change(next)
		}
	}()
}

func (m *Manager) control(conv, revision, action string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.validate(conv, revision); err != nil {
		return err
	}
	phase := m.state.Phase
	switch action {
	case "stop", "cancel":
		if phase != "off" {
			// A human stop fences later browser calls by the interrupted provider.
			delete(m.turns, conv)
			m.stopLocked()
		}
		return nil
	case "take":
		if phase == "agent" {
			if err := m.remember(); err != nil {
				return err
			}
			m.pauseLocked("human")
			return nil
		}
		if phase == "waiting" || phase == "human" || phase == "ready" {
			m.revoke()
			m.change("human")
			return nil
		}
	case "return":
		if phase != "human" {
			break
		}
		m.revoke()
		// Do not return control to a turn that ended while the user was away.
		if m.owningTurn == "" || m.turns[conv] != m.owningTurn || m.returned == nil && m.pending != "" && m.state.Resume {
			m.state.Resume = m.pending != ""
			m.wake(false)
			m.owningTurn = ""
			m.state.Keep = true
			m.change("ready")
		} else {
			m.forget()
			m.change("agent")
			m.wake(true)
		}
		return nil
	case "keep":
		if m.live != nil && (phase == "agent" || phase == "human") {
			m.state.Keep = !m.state.Keep
			m.change(phase)
			return nil
		}
	case "clear":
		if phase != "off" {
			break
		}
		// The directory is fixed by the authenticated deployment, never by
		// a request parameter. Refuse deletion while Docker still owns it.
		ctx, cancel := context.WithTimeout(context.Background(), m.opts.Shutdown)
		defer cancel()
		lock, err := m.opts.lockVolume(ctx)
		if err != nil {
			return errConflict
		}
		defer lock.Close()
		if id, err := m.opts.existing(ctx); err != nil || id != "" {
			return errConflict
		}
		root, err := os.OpenRoot(filepath.Join(m.opts.Data, m.opts.ID))
		if err != nil {
			return errors.New("profile could not be opened")
		}
		defer root.Close()
		if err := root.RemoveAll("browser/profile"); err != nil {
			return errors.New("profile could not be cleared")
		}
		m.change("off")
		return nil
	}
	return errConflict
}

func (m *Manager) grant(conv, revision string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.validate(conv, revision); err != nil {
		return "", err
	}
	if m.live == nil || !(m.state.Phase == "human" || m.state.Phase == "agent" || m.state.Phase == "ready") {
		return "", errConflict
	}
	now := time.Now()
	for k, t := range m.tickets {
		if !t.until.After(now) {
			delete(m.tickets, k)
		}
	}
	key := uuid.NewString()
	m.tickets[key] = ticket{now.Add(m.opts.Ticket), revision}
	return key, nil
}

func (m *Manager) admit(key string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tickets[key]
	delete(m.tickets, key)
	if !ok || t.revision != m.state.Revision || time.Now().After(t.until) {
		return ""
	}
	// One admitted surface at a time, including desktop pop-outs.
	m.revoke()
	sid := uuid.NewString()
	m.sessions[sid] = &session{controller: m.state.Phase == "human"}
	return sid
}

func (m *Manager) BeginTurn(conv string) func() {
	m.mu.Lock()
	id := uuid.NewString()
	m.turns[conv] = id
	m.mu.Unlock()
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.turns[conv] != id {
			return
		}
		delete(m.turns, conv)
		if m.state.Conversation != conv || m.owningTurn != id {
			return
		}
		m.owningTurn = ""
		switch m.state.Phase {
		case "human", "waiting", "pausing":
			m.state.Resume = m.pending != ""
			m.wake(false)
			m.change(m.state.Phase)
		case "agent":
			if m.state.Keep {
				m.pauseLocked("ready")
			} else {
				m.stopLocked()
			}
		case "starting":
			m.stopLocked()
		}
	}
}

func (m *Manager) disconnect(sid string, s *session) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sessions[sid] == s {
		delete(m.sessions, sid)
	}
}

func (m *Manager) transport(sid string) (*http.Transport, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sessions[sid] == nil || m.live == nil {
		return nil, false
	}
	return m.live.web, true
}
