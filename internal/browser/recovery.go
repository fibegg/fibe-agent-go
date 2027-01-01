package browser

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/google/uuid"
)

// Persist only the pending operation and its scope, never a site URL, prompt,
// role, grant, password, or a decision to resume automation.
type pendingHandoff struct {
	Owner        string `json:"owner"`
	Conversation string `json:"conversation"`
	Request      string `json:"request"`
}

func (m *Manager) marker() string { return filepath.Join(m.opts.dir(), "handoff.json") }

func (m *Manager) remember() error {
	if m.pending != "" {
		return nil
	}
	id := uuid.NewString()
	data, _ := json.Marshal(pendingHandoff{m.opts.owner(), m.state.Conversation, id})
	tmp := m.marker() + "." + id
	if os.WriteFile(tmp, data, 0600) != nil || os.Rename(tmp, m.marker()) != nil {
		_ = os.Remove(tmp)
		return errors.New("cannot save handoff, retry or stop the browser")
	}
	m.pending = id
	return nil
}

func (m *Manager) forget() {
	if m.pending != "" {
		_ = os.Remove(m.marker())
	}
	m.pending = ""
	m.state.Resume = false
}

func (m *Manager) restore() {
	var p pendingHandoff
	data, err := os.ReadFile(m.marker())
	if err != nil || json.Unmarshal(data, &p) != nil || p.Owner != m.opts.owner() || p.Conversation == "" || uuid.Validate(p.Request) != nil {
		return
	}
	m.pending = p.Request
	m.state.Phase = "interrupted"
	m.state.Resume = true
	m.state.Conversation = p.Conversation
}

// SetResume is wired once during server construction, before handling requests.
func (m *Manager) SetResume(send func(context.Context, string, string) error) { m.resume = send }

// A disconnected provider cannot observe the handback. Require an explicit
// Resume and reuse one request ID with the ordinary chat deduplication path.
func (m *Manager) resumeTask(ctx context.Context, conv, revision string) error {
	m.mu.Lock()
	if m.validate(conv, revision) != nil || m.state.Phase != "ready" || !m.state.Resume || m.pending == "" || m.returned != nil || m.resume == nil || m.turns[conv] != "" {
		m.mu.Unlock()
		return errConflict
	}
	id := m.pending
	m.state.Resume = false
	m.change("ready")
	m.mu.Unlock()
	err := m.resume(ctx, conv, id)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pending == id && m.state.Phase == "ready" {
		if err != nil {
			m.state.Resume = true
		} else {
			m.forget()
		}
		m.change("ready")
	}
	return err
}

// ForgetConversation also invalidates active calls when a chat is deleted or reset.
func (m *Manager) ForgetConversation(conv string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.turns, conv)
	if m.state.Conversation == conv {
		m.stopLocked()
	}
}
