package stores

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/fibegg/fibe-agent-go/internal/crypto"
	"github.com/fibegg/fibe-agent-go/internal/logger"
	"github.com/fibegg/fibe-agent-go/internal/persistence"
)

// ModelStoreOptions configures a ModelStore.
type ModelStoreOptions struct {
	DataDir        string
	EncryptionKey  string
	DefaultModel   string
	DefaultModelFn func() string
}

type modelFilePayload struct {
	Model string `json:"model"`
}

// ModelStore persists the selected model string in <DataDir>/model.json via SequentialJSONWriter.
type ModelStore struct {
	opts      ModelStoreOptions
	modelPath string
	log       *logger.Logger
	writer    *persistence.SequentialJSONWriter

	schedMu    sync.Mutex
	mu         sync.Mutex
	loaded     bool
	cached     string
	writeSeq   uint64
	flushedSeq uint64
	closed     bool
}

// NewModelStore constructs a ModelStore and ensures its data directory exists.
func NewModelStore(opts ModelStoreOptions) *ModelStore {
	_ = os.MkdirAll(opts.DataDir, 0o755)
	s := &ModelStore{
		opts:      opts,
		modelPath: filepath.Join(opts.DataDir, "model.json"),
		log:       logger.New("ModelStoreService"),
	}
	s.writer = persistence.NewSequentialJSONWriter(persistence.Options{
		FilePath:      s.modelPath,
		Debounce:      0,
		EncryptionKey: opts.EncryptionKey,
		GetSnapshot: func() any {
			s.mu.Lock()
			val := s.cached
			s.flushedSeq = s.writeSeq
			s.mu.Unlock()
			return modelFilePayload{Model: val}
		},
		OnWriteFailure: func(error) {
			s.mu.Lock()
			s.flushedSeq = 0
			s.mu.Unlock()
		},
	})
	return s
}

// Path returns the full path to model.json.
func (s *ModelStore) Path() string {
	return s.modelPath
}

// Get returns the stored model or falls back to the configured default model.
func (s *ModelStore) Get() string {
	stored := s.Stored()
	if stored != "" {
		return stored
	}
	return s.defaultModel()
}

// Stored returns the explicitly persisted model value without falling back to the default model.
func (s *ModelStore) Stored() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.getStoredLocked()
}

func (s *ModelStore) getStoredLocked() string {
	if s.loaded {
		return s.cached
	}
	raw, err := os.ReadFile(s.modelPath)
	if err != nil {
		if !os.IsNotExist(err) {
			s.log.Error(fmt.Sprintf("Failed to read model.json: %v", err))
		}
		s.cached = ""
		s.loaded = true
		return ""
	}
	decrypted, err := crypto.DecryptData(string(raw), s.opts.EncryptionKey)
	if err != nil {
		s.log.Error(fmt.Sprintf("Failed to decrypt model.json: %v", err))
		s.cached = ""
		s.loaded = true
		return ""
	}
	var payload modelFilePayload
	if err := json.Unmarshal([]byte(decrypted), &payload); err != nil {
		s.log.Error(fmt.Sprintf("Failed to parse model.json: %v", err))
		s.cached = ""
		s.loaded = true
		return ""
	}
	s.cached = payload.Model
	s.loaded = true
	return s.cached
}

func (s *ModelStore) defaultModel() string {
	if s.opts.DefaultModelFn != nil {
		return s.opts.DefaultModelFn()
	}
	return s.opts.DefaultModel
}

// Set trims and caches model, schedules an asynchronous write to model.json, and returns the stored value.
func (s *ModelStore) Set(model string) string {
	value := strings.TrimSpace(model)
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

// Flush waits for any scheduled model writes to reach disk.
func (s *ModelStore) Flush() error {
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

// Close flushes pending model writes and stops the background writer goroutine.
func (s *ModelStore) Close() error {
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
