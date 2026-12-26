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
	timestampLayout           = "2006-01-02T15:04:05.000Z"
)

// StoreOptions configures ProviderTrafficStore.
type StoreOptions struct {
	DefaultDataDir            string
	DataDirFor                func(conversationID string) string
	ConversationExists        func(conversationID string) bool // nil means always
	EncryptionKey             string
	OnSyncRawProviders        func(getContent func() string, conversationID string)
	MaxRecordsPerConversation int
	WriteDebounce             time.Duration
}

type trafficState struct {
	filePath string
	writer   *persistence.SequentialJSONWriter
	records  []CapturedProviderRequest
	dirty    bool
}

// ProviderTrafficStore persists a bounded per-conversation ring of CapturedProviderRequest
// entries to <convDir>/raw-providers.json with optional AES-256-GCM encryption and Fibe sync.
type ProviderTrafficStore struct {
	opts   StoreOptions
	log    *logger.Logger
	mu     sync.Mutex
	states map[string]*trafficState
	// forgotten holds when a conversation was last erased or deleted.
	forgotten map[string]string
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
		opts:      opts,
		log:       logger.New("ProviderTrafficStore"),
		states:    make(map[string]*trafficState),
		forgotten: make(map[string]string),
	}
}

// Append adds a captured record to the conversation's bounded ring, schedules atomic disk persistence,
// and triggers raw-provider sync if configured.
func (s *ProviderTrafficStore) Append(record CapturedProviderRequest, conversationID string) {
	id := normalizeConversationID(conversationID)
	// A provider process can outlive its conversation for a moment. Its traffic must not create the conversation again.
	if s.opts.ConversationExists != nil && !s.opts.ConversationExists(id) {
		return
	}

	s.mu.Lock()
	// An exchange that began before the erase belongs to the erased history.
	if record.Timestamp < s.forgotten[id] {
		s.mu.Unlock()
		return
	}
	state := s.stateForLocked(id)
	state.records = append(state.records, record)
	if len(state.records) > s.opts.MaxRecordsPerConversation {
		excess := len(state.records) - s.opts.MaxRecordsPerConversation
		// Shift into a fresh slice so dropped entries can be garbage collected.
		trimmed := make([]CapturedProviderRequest, s.opts.MaxRecordsPerConversation)
		copy(trimmed, state.records[excess:])
		state.records = trimmed
	}
	state.dirty = true
	writer := s.ensureWriterLocked(state)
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
	// A conversation may have retired since route validation. Avoid loading
	// or caching a state that no longer has a live owner.
	if s.opts.ConversationExists != nil && !s.opts.ConversationExists(id) {
		return []CapturedProviderRequest{}
	}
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
	state.dirty = true
	writer := s.ensureWriterLocked(state)
	s.mu.Unlock()
	if writer != nil {
		writer.Schedule()
	}
}

// Forget drops a conversation's captures from memory and stops pending writes,
// for a conversation whose files are being erased or deleted.
func (s *ProviderTrafficStore) Forget(conversationID string) {
	id := normalizeConversationID(conversationID)
	s.mu.Lock()
	_, filePath := s.filePathFor(id)
	state := s.states[filePath]
	delete(s.states, filePath)
	s.forgotten[id] = time.Now().UTC().Format(timestampLayout)
	var writer *persistence.SequentialJSONWriter
	if state != nil {
		writer = state.writer
	}
	s.mu.Unlock()
	if writer != nil {
		writer.Retire()
		writer.Close()
	}
}

// Flush flushes all pending disk writes across all dirty conversation states.
func (s *ProviderTrafficStore) Flush() error {
	s.mu.Lock()
	dirtyStates := make([]*trafficState, 0, len(s.states))
	for _, st := range s.states {
		if st.dirty && st.writer != nil {
			st.dirty = false
			dirtyStates = append(dirtyStates, st)
		}
	}
	s.mu.Unlock()

	var firstErr error
	for _, st := range dirtyStates {
		if err := st.writer.Flush(true); err != nil {
			s.mu.Lock()
			st.dirty = true
			s.mu.Unlock()
			if firstErr == nil {
				firstErr = err
			}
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

func (s *ProviderTrafficStore) filePathFor(id string) (string, string) {
	dir := s.opts.DefaultDataDir
	if s.opts.DataDirFor != nil {
		dir = s.opts.DataDirFor(id)
	}
	return dir, filepath.Clean(filepath.Join(dir, "raw-providers.json"))
}

func (s *ProviderTrafficStore) stateForLocked(id string) *trafficState {
	_, filePath := s.filePathFor(id)
	if st, exists := s.states[filePath]; exists {
		return st
	}
	records := s.load(filePath)
	if len(records) > s.opts.MaxRecordsPerConversation {
		records = records[len(records)-s.opts.MaxRecordsPerConversation:]
	}
	st := &trafficState{
		filePath: filePath,
		records:  records,
	}
	s.states[filePath] = st
	return st
}

func (s *ProviderTrafficStore) ensureWriterLocked(st *trafficState) *persistence.SequentialJSONWriter {
	if st.writer != nil {
		return st.writer
	}
	st.writer = persistence.NewSequentialJSONWriter(persistence.Options{
		FilePath:      st.filePath,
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
	return st.writer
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
