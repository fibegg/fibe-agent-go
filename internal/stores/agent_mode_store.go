package stores

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"

	"github.com/fibegg/fibe-agent-go/internal/crypto"
	"github.com/fibegg/fibe-agent-go/internal/persistence"
	"github.com/fibegg/fibe-agent-go/internal/types"
)

// AgentModeStoreOptions configures an AgentModeStore.
// Mode is a global runtime signal stored at <DataDir>/mode.json (not per-conversation).
type AgentModeStoreOptions struct {
	DataDir       string
	EncryptionKey string
}

type modeFilePayload struct {
	Mode string `json:"mode"`
}

// AgentModeStore persists the global agent work mode in <DataDir>/mode.json via SequentialJSONWriter.
type AgentModeStore struct {
	opts     AgentModeStoreOptions
	modePath string
	writer   *persistence.SequentialJSONWriter

	schedMu    sync.Mutex
	mu         sync.Mutex
	hasCached  bool
	cached     string
	writeSeq   uint64
	flushedSeq uint64
	closed     bool
}

// NewAgentModeStore constructs an AgentModeStore and ensures its data directory exists.
func NewAgentModeStore(opts AgentModeStoreOptions) *AgentModeStore {
	_ = os.MkdirAll(opts.DataDir, 0o755)
	s := &AgentModeStore{
		opts:     opts,
		modePath: filepath.Join(opts.DataDir, "mode.json"),
	}
	s.writer = persistence.NewSequentialJSONWriter(persistence.Options{
		FilePath:      s.modePath,
		Debounce:      0,
		EncryptionKey: opts.EncryptionKey,
		GetSnapshot: func() any {
			s.mu.Lock()
			val := s.cached
			if !s.hasCached || val == "" {
				val = types.DefaultAgentMode
			}
			s.flushedSeq = s.writeSeq
			s.mu.Unlock()
			return modeFilePayload{Mode: val}
		},
		OnWriteFailure: func(error) {
			s.mu.Lock()
			s.flushedSeq = 0
			s.mu.Unlock()
		},
	})
	return s
}

// Path returns the full path to mode.json.
func (s *AgentModeStore) Path() string {
	return s.modePath
}

// Get returns the current display mode label, defaulting to types.DefaultAgentMode ("Exploring...").
func (s *AgentModeStore) Get() string {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.hasCached {
		return s.cached
	}
	raw, err := os.ReadFile(s.modePath)
	if err != nil {
		if os.IsNotExist(err) {
			// Match TS: do not cache when mode.json does not exist yet.
			return types.DefaultAgentMode
		}
		s.cached = types.DefaultAgentMode
		s.hasCached = true
		return s.cached
	}
	decrypted, err := crypto.DecryptData(string(raw), s.opts.EncryptionKey)
	if err != nil {
		s.cached = types.DefaultAgentMode
		s.hasCached = true
		return s.cached
	}
	var payload modeFilePayload
	if err := json.Unmarshal([]byte(decrypted), &payload); err != nil {
		s.cached = types.DefaultAgentMode
		s.hasCached = true
		return s.cached
	}
	resolved := types.ResolveAgentMode(payload.Mode)
	if resolved == "" {
		resolved = types.DefaultAgentMode
	}
	s.cached = resolved
	s.hasCached = true
	return s.cached
}

// Set resolves a canonical key, display label, or MODE:* trigger, persists it to mode.json,
// and returns (resolved, true). Invalid inputs leave state untouched and return ("", false).
func (s *AgentModeStore) Set(raw string) (string, bool) {
	resolved := types.ResolveAgentMode(raw)
	if resolved == "" {
		return "", false
	}
	s.schedMu.Lock()
	defer s.schedMu.Unlock()

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return "", false
	}
	s.cached = resolved
	s.hasCached = true
	s.writeSeq++
	s.mu.Unlock()

	s.writer.Schedule()
	return resolved, true
}

// Flush waits for any scheduled mode writes to reach disk.
func (s *AgentModeStore) Flush() error {
	s.mu.Lock()
	closed := s.closed
	dirty := s.writeSeq > s.flushedSeq
	s.mu.Unlock()
	if closed {
		return nil
	}
	if dirty {
		return s.writer.Flush(true)
	}
	return s.writer.Drain(true)
}

// Close flushes pending mode writes and stops the background writer goroutine.
func (s *AgentModeStore) Close() error {
	s.schedMu.Lock()
	err := s.Flush()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		s.schedMu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()
	s.writer.Retire()
	s.schedMu.Unlock()

	s.writer.Close()
	return err
}
