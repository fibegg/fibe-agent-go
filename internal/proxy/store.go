package proxy

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/crypto"
	"github.com/fibegg/fibe-agent-go/internal/logger"
	"github.com/fibegg/fibe-agent-go/internal/persistence"
)

const (
	defaultConversationID     = "default"
	defaultMaxRecordsPerConv  = 1000
	defaultStoreWriteDebounce = 100 * time.Millisecond
)

// StoreOptions configures ProviderTrafficStore.
type StoreOptions struct {
	DefaultDataDir            string
	DataDirFor                func(conversationID string) string
	EncryptionKey             string
	OnSyncRawProviders        func(getContent func() string, conversationID string)
	MaxRecordsPerConversation int
	WriteDebounce             time.Duration
}

type trafficState struct {
	writer  *persistence.SequentialJSONWriter
	records []CapturedProviderRequest
}

// ProviderTrafficStore persists a bounded per-conversation ring of CapturedProviderRequest
// entries to <convDir>/raw-providers.json with optional AES-256-GCM encryption and Fibe sync.
type ProviderTrafficStore struct {
	opts   StoreOptions
	log    *logger.Logger
	mu     sync.Mutex
	states map[string]*trafficState
}

// NewProviderTrafficStore creates a ProviderTrafficStore.
func NewProviderTrafficStore(opts StoreOptions) *ProviderTrafficStore {
	if opts.MaxRecordsPerConversation <= 0 {
		opts.MaxRecordsPerConversation = defaultMaxRecordsPerConv
	}
	if opts.WriteDebounce <= 0 {
		opts.WriteDebounce = defaultStoreWriteDebounce
	}
	return &ProviderTrafficStore{
		opts:   opts,
		log:    logger.New("ProviderTrafficStore"),
		states: make(map[string]*trafficState),
	}
}

// Append adds a captured record to the conversation's bounded ring, schedules atomic disk persistence,
// and triggers raw-provider sync if configured.
func (s *ProviderTrafficStore) Append(record CapturedProviderRequest, conversationID string) {
	id := normalizeConversationID(conversationID)

	s.mu.Lock()
	state := s.stateForLocked(id)
	state.records = append(state.records, record)
	if len(state.records) > s.opts.MaxRecordsPerConversation {
		excess := len(state.records) - s.opts.MaxRecordsPerConversation
		// Shift into a fresh slice so dropped entries can be garbage collected.
		trimmed := make([]CapturedProviderRequest, s.opts.MaxRecordsPerConversation)
		copy(trimmed, state.records[excess:])
		state.records = trimmed
	}
	writer := state.writer
	syncFn := s.opts.OnSyncRawProviders
	s.mu.Unlock()

	if writer != nil {
		writer.Schedule()
	}
	if syncFn != nil {
		syncFn(func() string {
			recs := s.All(id)
			b, err := json.Marshal(recs)
			if err != nil {
				return "[]"
			}
			return string(b)
		}, id)
	}
}

// All returns a snapshot copy of all captured records for conversationID.
func (s *ProviderTrafficStore) All(conversationID string) []CapturedProviderRequest {
	id := normalizeConversationID(conversationID)
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.stateForLocked(id)
	out := make([]CapturedProviderRequest, len(state.records))
	copy(out, state.records)
	return out
}

// Clear removes all captured records for conversationID and schedules a disk write.
func (s *ProviderTrafficStore) Clear(conversationID string) {
	id := normalizeConversationID(conversationID)
	s.mu.Lock()
	state := s.stateForLocked(id)
	state.records = []CapturedProviderRequest{}
	writer := state.writer
	s.mu.Unlock()
	if writer != nil {
		writer.Schedule()
	}
}

// Flush flushes all pending disk writes across all conversations.
func (s *ProviderTrafficStore) Flush() error {
	s.mu.Lock()
	writers := make([]*persistence.SequentialJSONWriter, 0, len(s.states))
	for _, st := range s.states {
		if st.writer != nil {
			writers = append(writers, st.writer)
		}
	}
	s.mu.Unlock()

	var firstErr error
	for _, w := range writers {
		if err := w.Flush(true); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// Close flushes and shuts down all per-conversation writers.
func (s *ProviderTrafficStore) Close() error {
	err := s.Flush()
	s.mu.Lock()
	writers := make([]*persistence.SequentialJSONWriter, 0, len(s.states))
	for _, st := range s.states {
		if st.writer != nil {
			writers = append(writers, st.writer)
		}
	}
	s.mu.Unlock()
	for _, w := range writers {
		w.Close()
	}
	return err
}

func (s *ProviderTrafficStore) stateForLocked(id string) *trafficState {
	if st, exists := s.states[id]; exists {
		return st
	}
	dir := s.opts.DefaultDataDir
	if s.opts.DataDirFor != nil {
		dir = s.opts.DataDirFor(id)
	}
	if dir != "" {
		_ = os.MkdirAll(dir, 0o755)
	}
	filePath := filepath.Join(dir, "raw-providers.json")
	records := s.load(filePath)
	if len(records) > s.opts.MaxRecordsPerConversation {
		records = records[len(records)-s.opts.MaxRecordsPerConversation:]
	}
	st := &trafficState{records: records}
	st.writer = persistence.NewSequentialJSONWriter(persistence.Options{
		FilePath:      filePath,
		Debounce:      s.opts.WriteDebounce,
		EncryptionKey: s.opts.EncryptionKey,
		GetSnapshot: func() any {
			s.mu.Lock()
			defer s.mu.Unlock()
			out := make([]CapturedProviderRequest, len(st.records))
			copy(out, st.records)
			return out
		},
	})
	s.states[id] = st
	return st
}

func (s *ProviderTrafficStore) load(filePath string) []CapturedProviderRequest {
	raw, err := os.ReadFile(filePath)
	if err != nil {
		return []CapturedProviderRequest{}
	}
	decrypted, err := crypto.DecryptData(string(raw), s.opts.EncryptionKey)
	if err != nil {
		s.log.Error(fmt.Sprintf("Failed to decrypt raw-providers.json: %v", err))
		return []CapturedProviderRequest{}
	}
	var records []CapturedProviderRequest
	if err := json.Unmarshal([]byte(decrypted), &records); err != nil {
		s.log.Error(fmt.Sprintf("Failed to parse raw-providers.json: %v", err))
		return []CapturedProviderRequest{}
	}
	if records == nil {
		return []CapturedProviderRequest{}
	}
	return records
}

func normalizeConversationID(id string) string {
	if id == "" {
		return defaultConversationID
	}
	return id
}
