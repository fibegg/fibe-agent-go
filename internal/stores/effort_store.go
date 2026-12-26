package stores

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/fibegg/fibe-agent-go/internal/crypto"
	"github.com/fibegg/fibe-agent-go/internal/logger"
	"github.com/fibegg/fibe-agent-go/internal/persistence"
	"github.com/fibegg/fibe-agent-go/internal/types"
)

// EffortStoreOptions configures an EffortStore.
type EffortStoreOptions struct {
	DataDir         string
	EncryptionKey   string
	DefaultEffort   string
	DefaultEffortFn func() string
}

type effortFilePayload struct {
	Effort string `json:"effort"`
}

// EffortStore persists the selected reasoning effort in <DataDir>/effort.json via SequentialJSONWriter.
type EffortStore struct {
	opts       EffortStoreOptions
	effortPath string
	log        *logger.Logger
	writer     *persistence.SequentialJSONWriter

	schedMu    sync.Mutex
	mu         sync.Mutex
	loaded     bool
	cached     string
	writeSeq   uint64
	flushedSeq uint64
	closed     bool
}

// NewEffortStore constructs an EffortStore and ensures its data directory exists.
func NewEffortStore(opts EffortStoreOptions) *EffortStore {
	_ = os.MkdirAll(opts.DataDir, 0o755)
	s := &EffortStore{
		opts:       opts,
		effortPath: filepath.Join(opts.DataDir, "effort.json"),
		log:        logger.New("EffortStoreService"),
	}
	s.writer = persistence.NewSequentialJSONWriter(persistence.Options{
		FilePath:      s.effortPath,
		Debounce:      0,
		EncryptionKey: opts.EncryptionKey,
		GetSnapshot: func() any {
			s.mu.Lock()
			val := s.cached
			s.flushedSeq = s.writeSeq
			s.mu.Unlock()
			if val == "" {
				val = s.defaultEffort()
			}
			return effortFilePayload{Effort: val}
		},
		OnWriteFailure: func(error) {
			s.mu.Lock()
			s.flushedSeq = 0
			s.mu.Unlock()
		},
	})
	return s
}

// Path returns the full path to effort.json.
func (s *EffortStore) Path() string {
	return s.effortPath
}

// Get returns the normalized stored effort or falls back to the resolved default effort.
func (s *EffortStore) Get() string {
	stored := s.Stored()
	if stored != "" {
		return stored
	}
	return s.defaultEffort()
}

// Stored returns the explicitly persisted normalized effort without falling back to the default effort.
func (s *EffortStore) Stored() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.getStoredLocked()
}

func (s *EffortStore) getStoredLocked() string {
	if s.loaded {
		return s.cached
	}
	raw, err := os.ReadFile(s.effortPath)
	if err != nil {
		if !os.IsNotExist(err) {
			s.log.Error(fmt.Sprintf("Failed to read effort.json: %v", err))
		}
		s.cached = ""
		s.loaded = true
		return ""
	}
	decrypted, err := crypto.DecryptData(string(raw), s.opts.EncryptionKey)
	if err != nil {
		s.log.Error(fmt.Sprintf("Failed to decrypt effort.json: %v", err))
		s.cached = ""
		s.loaded = true
		return ""
	}
	var payload effortFilePayload
	if err := json.Unmarshal([]byte(decrypted), &payload); err != nil {
		s.log.Error(fmt.Sprintf("Failed to parse effort.json: %v", err))
		s.cached = ""
		s.loaded = true
		return ""
	}
	s.cached = types.NormalizeEffort(payload.Effort)
	s.loaded = true
	return s.cached
}

func (s *EffortStore) defaultEffort() string {
	raw := s.opts.DefaultEffort
	if s.opts.DefaultEffortFn != nil {
		raw = s.opts.DefaultEffortFn()
	}
	return types.ResolveEffort(raw, types.DefaultEffort)
}

// Set normalizes effort (falling back to the resolved default if invalid), schedules persistence,
// and returns the effective canonical effort value.
func (s *EffortStore) Set(effort string) string {
	value := types.NormalizeEffort(effort)
	if value == "" {
		value = s.defaultEffort()
	}
	s.schedMu.Lock()
	defer s.schedMu.Unlock()

	s.mu.Lock()
	if s.closed {
		previous := s.cached
		s.mu.Unlock()
		return previous
	}
	s.cached = value
	s.loaded = true
	s.writeSeq++
	s.mu.Unlock()

	s.writer.Schedule()
	return value
}

// Flush waits for any scheduled effort writes to reach disk.
func (s *EffortStore) Flush() error {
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

// Close flushes pending effort writes and stops the background writer goroutine.
func (s *EffortStore) Close() error {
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
