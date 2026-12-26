package stores

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/crypto"
	"github.com/fibegg/fibe-agent-go/internal/logger"
	"github.com/fibegg/fibe-agent-go/internal/persistence"
	"github.com/fibegg/fibe-agent-go/internal/types"
	"github.com/google/uuid"
)

var (
	unavailablePathsMu sync.RWMutex
	// A nil value is a permanent proof failure. A normal snapshot failure can
	// only be recovered by its original writer in the same directory and generation.
	unavailablePaths = make(map[string]*snapshotFailure)
)

type snapshotFailure struct {
	writer     string
	directory  string
	generation string
	checkpoint *failedCheckpoint
}

// Retain the exact pre-write proof and distinguish a new request that
// must be removed from an interrupted settlement that must never replay.
type failedCheckpoint struct {
	newRequestID  string
	interruptedID string
	guard         *generationMetadata
	priorHistory  *[sha256.Size]byte
}

func canonicalStorePath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	return abs
}

// ClearUnavailablePathForTests clears the process-global delivery latch for storePath
// (used in unit tests to simulate a fresh process restart).
func ClearUnavailablePathForTests(storePath string) {
	key := canonicalStorePath(storePath)
	unavailablePathsMu.Lock()
	delete(unavailablePaths, key)
	unavailablePathsMu.Unlock()
}

// MessageStoreOptions configures a MessageStore.
type MessageStoreOptions struct {
	DataDir       string
	EncryptionKey string
}

// RequestAddition attaches a caller requestId and durable StoredApiRequest receipt on Add.
type RequestAddition struct {
	ID       string
	Metadata types.StoredApiRequest
}

// AddMessageOptions holds all fields accepted when appending a message to MessageStore.
type AddMessageOptions struct {
	Role                string
	Body                string
	ImageURLs           []string
	Model               string
	AttachmentFilenames []string
	Request             *RequestAddition
	Attachments         []types.AttachmentMetadata
	StructuredOutput    any
	ReplyRequestID      string
}

// ReplyProof describes the assistant reply candidate being atomically bound to a terminal request state.
type ReplyProof struct {
	ReplyMessageID string
	// IsCurrent is invoked inside the serialized checkpoint queue before Phase 1 writes the recovery guard.
	// If nil, treated as true.
	IsCurrent func() bool
}

// ScheduledRequestAdmission holds parameters for AdmitScheduledRequest.
type ScheduledRequestAdmission struct {
	RequestID           string
	StoreGeneration     string
	ConversationID      string
	Text                string
	Fingerprint         string
	BusyPolicy          string
	Images              []string
	AttachmentFilenames []string
	Attachments         []types.AttachmentMetadata
	ResponseFormat      json.RawMessage
}

type publicationMeta struct {
	File          string    `json:"file"`
	Directory     string    `json:"directory"`
	Epoch         string    `json:"epoch,omitempty"`
	ReceiptStates *[]string `json:"receiptStates,omitempty"`
}

type generationMetadata struct {
	Generation  string           `json:"generation"`
	Publication *publicationMeta `json:"publication,omitempty"`
	Unconfirmed bool             `json:"unconfirmed,omitempty"`
	Cancelled   []string         `json:"cancelled,omitempty"`
}

type checkpointOptions struct {
	newRequestID       string
	retryWrite         bool
	interruptedID      string
	cancelID           string
	requirePublication bool
}

// messageStoreFSOps allows unit tests in package stores to inject atomic file/sync faults
// without altering production stdlib paths.
type messageStoreFSOps struct {
	openExclusive    func(path string, perm os.FileMode) (*os.File, error)
	syncFile         func(f *os.File) error
	syncDir          func(dir string) error
	rename           func(oldpath, newpath string) error
	beforeCheckpoint func()
}

func defaultMessageStoreFSOps() messageStoreFSOps {
	return messageStoreFSOps{
		openExclusive: func(path string, perm os.FileMode) (*os.File, error) {
			return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
		},
		syncFile: func(f *os.File) error {
			return f.Sync()
		},
		syncDir: func(dir string) error {
			return persistence.SyncDir(dir)
		},
		rename: os.Rename,
	}
}

// MessageStore persists per-conversation message history in messages.json with
// message-store-generation.json two-phase delivery checkpoints and reply publication proofs.
type MessageStore struct {
	opts                 MessageStoreOptions
	storePath            string
	previousMessagesPath string
	generationPath       string
	writerID             string
	log                  *logger.Logger
	writer               *persistence.SequentialJSONWriter
	fs                   messageStoreFSOps

	// Lock ordering invariant:
	//   schedMu -> mu
	//   proofMu -> mu -> unavailablePathsMu
	// schedMu and proofMu are never nested; writer blocking methods are never called while holding any lock.
	schedMu sync.Mutex
	proofMu sync.Mutex
	mu      sync.RWMutex

	// Protected by proofMu. An ordinary write can retain a current publication
	// only if it preserves every attributed request and reply from that file.
	attributionFile   string
	attributionDigest string

	messages            []*types.StoredMessage
	indexByID           map[string]*types.StoredMessage
	corruptHistory      bool
	containsAttribution bool
	suspended           bool
	retired             bool
	closed              bool
	writeSeq            uint64
	flushedSeq          uint64
}

func hasAttribution(msg *types.StoredMessage) bool {
	return msg.ApiRequest != nil || msg.ReplyRequestID != ""
}

func receiptStateDigest(msg *types.StoredMessage, receipt *types.StoredApiRequest) string {
	payload, _ := marshalCompactNoEscape([]any{
		msg.ID,
		msg.CreatedAt,
		receipt.Fingerprint,
		receipt.State,
	})
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

func expectedReplyEpoch(pub *publicationMeta) any {
	if pub != nil && pub.Epoch != "" {
		return pub.Epoch
	}
	return true
}

func isTruthyReplyPublication(v any) bool {
	switch val := v.(type) {
	case bool:
		return val
	case string:
		return val != ""
	default:
		return false
	}
}

// NewMessageStore initializes a MessageStore for opts.DataDir and loads existing messages.json if present.
// Does not create messages.json or message-store-generation.json on disk.
func NewMessageStore(opts MessageStoreOptions) *MessageStore {
	s := &MessageStore{
		opts:                 opts,
		writerID:             uuid.NewString(),
		storePath:            filepath.Join(opts.DataDir, "messages.json"),
		previousMessagesPath: filepath.Join(opts.DataDir, "messages.previous.json"),
		generationPath:       filepath.Join(opts.DataDir, "message-store-generation.json"),
		log:                  logger.New("MessageStoreService"),
		fs:                   defaultMessageStoreFSOps(),
		messages:             make([]*types.StoredMessage, 0),
		indexByID:            make(map[string]*types.StoredMessage),
	}
	s.writer = persistence.NewSequentialJSONWriter(persistence.Options{
		FilePath:      s.storePath,
		Debounce:      200 * time.Millisecond,
		WriteSnapshot: s.writeOrdinarySnapshot,
		OnWriteFailure: func(error) {
			// The snapshot did not reach the disk, so the next flush has to write again.
			s.mu.Lock()
			s.flushedSeq = 0
			s.mu.Unlock()
			s.latchSnapshotFailure()
		},
	})

	if _, err := os.Stat(s.storePath); err == nil || !os.IsNotExist(err) {
		if err := s.loadInitial(); err != nil {
			s.messages = make([]*types.StoredMessage, 0)
			s.indexByID = make(map[string]*types.StoredMessage)
			s.containsAttribution = false
			s.corruptHistory = true
			s.log.Error(fmt.Sprintf("Failed to parse messages.json: %v", err))
		}
	}
	return s
}

func (s *MessageStore) loadInitial() error {
	f, err := os.Open(s.storePath)
	if err != nil {
		return err
	}
	defer f.Close()
	file, _ := FDFileVersion(f.Fd())
	raw, err := io.ReadAll(f)
	if err != nil {
		return err
	}
	decrypted, err := crypto.DecryptData(string(raw), s.opts.EncryptionKey)
	if err != nil {
		return err
	}
	data := []byte(decrypted)
	if !isJSONArray(data) {
		return errors.New("messages.json must contain an array")
	}
	var loaded []types.StoredMessage
	if err := json.Unmarshal(data, &loaded); err != nil {
		return err
	}
	s.messages = make([]*types.StoredMessage, 0, len(loaded))
	for _, m := range loaded {
		cp := CloneStoredMessage(m)
		s.messages = append(s.messages, &cp)
	}
	s.rebuildIndexLocked()
	if current, err := FDFileVersion(f.Fd()); err == nil && current == file {
		s.attributionFile = file
		s.attributionDigest = s.attributionDigestLocked()
	}
	return nil
}

// Hash whole rows, including reply ownership, body and structured payload.
// Only histories with reply links need the extra check.
func (s *MessageStore) attributionDigestLocked() string {
	if !s.containsAttribution {
		return ""
	}
	h := sha256.New()
	enc := json.NewEncoder(h)
	linked := false
	for _, m := range s.messages {
		if !hasAttribution(m) {
			continue
		}
		if m.ApiRequest != nil && m.ApiRequest.ReplyMessageID != "" {
			linked = true
		}
		if err := enc.Encode(m); err != nil {
			return ""
		}
	}
	if !linked {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

// A failed ordinary write can leave a perfectly current publication on
// disk. Its original writer may carry that same proof onto a replacement,
// without reopening delivery. PrepareDelivery alone can clear the latch.
func (s *MessageStore) mayCarrySnapshot(meta *generationMetadata) bool {
	s.mu.RLock()
	blocked := s.retired || s.closed || s.corruptHistory
	s.mu.RUnlock()
	if blocked || s.tombstoned() {
		return false
	}
	key := canonicalStorePath(s.storePath)
	unavailablePathsMu.RLock()
	failure, latched := unavailablePaths[key]
	unavailablePathsMu.RUnlock()
	return !latched || (failure != nil && failure.checkpoint == nil &&
		failure.writer == s.writerID && failure.generation == meta.Generation &&
		failure.directory == meta.Publication.Directory)
}

// A plain web turn or a debounced edit does not certify any new receipt.
// Rebind a proven, unchanged set of attributed rows to the replacement file
// only after the history and its containing directory have been synced.
func (s *MessageStore) writeOrdinarySnapshot() error {
	s.proofMu.Lock()
	defer s.proofMu.Unlock()

	s.mu.RLock()
	if s.retired || s.closed {
		s.mu.RUnlock()
		return ErrStoreRetired
	}
	if s.corruptHistory {
		s.mu.RUnlock()
		return ErrHistoryUnavailable
	}
	data, err := json.MarshalIndent(s.messages, "", "  ")
	digest := s.attributionDigestLocked()
	seq := s.writeSeq
	s.mu.RUnlock()
	if err != nil {
		return err
	}
	payload := string(data)
	if s.opts.EncryptionKey != "" {
		payload, err = crypto.EncryptData(payload, s.opts.EncryptionKey)
		if err != nil {
			return err
		}
	}

	var carry *generationMetadata
	if digest != "" && digest == s.attributionDigest {
		meta, err := s.readGenerationMetadataNoLock()
		if err == nil && meta != nil && !meta.Unconfirmed && meta.Publication != nil &&
			meta.Publication.File == s.attributionFile && meta.Publication.ReceiptStates != nil && s.mayCarrySnapshot(meta) {
			if ok, err := s.matchesPublication(meta.Publication); err == nil && ok {
				carry = meta
			}
		}
	}
	file, err := s.writeDurably(s.storePath, payload, digest != "", true)
	if err != nil {
		return err
	}
	s.attributionFile, s.attributionDigest = file, digest
	if carry != nil {
		current, err := s.readGenerationMetadataNoLock()
		if err != nil {
			return err
		}
		if reflect.DeepEqual(current, carry) && s.mayCarrySnapshot(carry) {
			carry.Publication.File = file
			if ok, err := s.matchesPublication(carry.Publication); err != nil || !ok {
				return ErrHistoryUnavailable
			}
			proof, err := marshalCompactNoEscape(carry)
			if err != nil {
				return err
			}
			if _, err := s.writeDurably(s.generationPath, string(proof), false, false); err != nil {
				return err
			}
		}
	}
	s.mu.Lock()
	if seq > s.flushedSeq {
		s.flushedSeq = seq
	}
	s.mu.Unlock()
	return nil
}

// StorePath returns the path to messages.json.
func (s *MessageStore) StorePath() string {
	return s.storePath
}

// GenerationPath returns the path to message-store-generation.json.
func (s *MessageStore) GenerationPath() string {
	return s.generationPath
}

// PreviousMessagesPath returns the path to messages.previous.json.
func (s *MessageStore) PreviousMessagesPath() string {
	return s.previousMessagesPath
}

func (s *MessageStore) scheduleWrite() {
	s.schedMu.Lock()
	defer s.schedMu.Unlock()

	s.mu.Lock()
	if s.retired || s.suspended || s.closed || s.corruptHistory {
		s.mu.Unlock()
		return
	}
	s.writeSeq++
	s.mu.Unlock()

	s.writer.Schedule()
}

func (s *MessageStore) rearmIfDirty() {
	s.schedMu.Lock()
	defer s.schedMu.Unlock()

	s.mu.RLock()
	shouldRearm := !s.retired && !s.suspended && !s.closed && s.writeSeq > s.flushedSeq
	s.mu.RUnlock()

	if shouldRearm {
		s.writer.Schedule()
	}
}

// All returns a deep-cloned slice of all stored messages (chronological, oldest first).
func (s *MessageStore) All() []types.StoredMessage {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]types.StoredMessage, len(s.messages))
	for i, m := range s.messages {
		out[i] = CloneStoredMessage(*m)
	}
	return out
}

// HasAttributionMetadata reports whether any stored message carries apiRequest or replyRequestId.
func (s *MessageStore) HasAttributionMetadata() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.containsAttribution
}

// Count returns the number of stored messages in O(1).
func (s *MessageStore) Count() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.messages)
}

// GetByID returns a deep clone of the stored message with id in O(1).
func (s *MessageStore) GetByID(id string) (*types.StoredMessage, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	msg, ok := s.indexByID[id]
	if !ok {
		return nil, false
	}
	cp := CloneStoredMessage(*msg)
	return &cp, true
}

// Page slices a chronological message page by optional limit and before cursor.
func (s *MessageStore) Page(limit *int, before *string) ([]types.StoredMessage, bool, bool) {
	all := s.All()
	page, ok := SliceMessagePage(all, MessagePageQuery{Limit: limit, Before: before})
	if !ok {
		return nil, false, false
	}
	return page.Messages, page.HasMore, true
}

// GetRequestReceipt returns a deep clone of the StoredApiRequest receipt on message requestID (lowercased).
func (s *MessageStore) GetRequestReceipt(requestID string) (*types.StoredApiRequest, bool) {
	id := strings.ToLower(requestID)
	s.mu.RLock()
	defer s.mu.RUnlock()
	msg, ok := s.indexByID[id]
	if !ok || msg.ApiRequest == nil {
		return nil, false
	}
	return cloneApiRequest(msg.ApiRequest), true
}

// GetCommittedRequestState verifies disk proof and returns the committed execution state and verified replyMessageId.
// Returns (nil, false) on any mismatch, unconfirmed publication, latched path, or verification failure.
func (s *MessageStore) GetCommittedRequestState(
	requestID string,
	storeGeneration string,
	conversationID ...string,
) (*types.CommittedRequestState, bool) {
	requestID = strings.ToLower(requestID)
	convID := ""
	if len(conversationID) > 0 {
		convID = conversationID[0]
	}

	s.proofMu.Lock()
	defer s.proofMu.Unlock()

	if s.lookupUnavailable() {
		return nil, false
	}

	var live *types.StoredMessage
	s.mu.RLock()
	for _, m := range s.messages {
		if m.ID == requestID {
			cp := CloneStoredMessage(*m)
			live = &cp
			break
		}
	}
	s.mu.RUnlock()

	if live == nil || live.Role != "user" || live.ApiRequest == nil ||
		live.ApiRequest.StoreGeneration != storeGeneration ||
		(convID != "" && live.ApiRequest.ConversationID != "" && live.ApiRequest.ConversationID != convID) {
		return nil, false
	}

	metadata, err := s.readGenerationMetadataNoLock()
	if err != nil {
		s.LatchDeliveryLookup()
		return nil, false
	}
	if metadata == nil || metadata.Generation != storeGeneration {
		return nil, false
	}
	if metadata.Unconfirmed {
		s.LatchDeliveryLookup()
		return nil, false
	}
	pub := metadata.Publication
	if pub == nil {
		return nil, false
	}
	dirMatches, dirErr := s.matchesPublicationDirectory(pub)
	if dirErr != nil || !dirMatches {
		s.LatchDeliveryLookup()
		return nil, false
	}

	f, err := os.Open(s.storePath)
	if err != nil {
		s.LatchDeliveryLookup()
		return nil, false
	}
	activeFile, statErr := FDFileVersion(f.Fd())
	rawBytes, readErr := io.ReadAll(f)
	_ = f.Close()
	if statErr != nil || readErr != nil {
		s.LatchDeliveryLookup()
		return nil, false
	}

	decrypted, err := crypto.DecryptData(string(rawBytes), s.opts.EncryptionKey)
	if err != nil {
		s.LatchDeliveryLookup()
		return nil, false
	}
	decBytes := []byte(decrypted)

	matchesActive, err := s.matchesPublication(&publicationMeta{
		File:      activeFile,
		Directory: pub.Directory,
	})
	if err != nil {
		s.LatchDeliveryLookup()
		return nil, false
	}
	if !matchesActive {
		return nil, false
	}

	if !isJSONArray(decBytes) {
		s.LatchDeliveryLookup()
		return nil, false
	}
	var history []types.StoredMessage
	if err := json.Unmarshal(decBytes, &history); err != nil {
		s.LatchDeliveryLookup()
		return nil, false
	}

	var saved *types.StoredMessage
	for i := range history {
		if history[i].ID == requestID {
			saved = &history[i]
			break
		}
	}
	if saved == nil || saved.Role != "user" || saved.CreatedAt != live.CreatedAt ||
		saved.ApiRequest == nil || saved.ApiRequest.StoreGeneration != storeGeneration ||
		saved.ApiRequest.Fingerprint != live.ApiRequest.Fingerprint ||
		(convID != "" && saved.ApiRequest.ConversationID != "" && saved.ApiRequest.ConversationID != convID) {
		return nil, false
	}

	receipt := saved.ApiRequest
	executionState := receipt.State
	if activeFile != pub.File {
		// An ordinary healthy snapshot carried the receipt forward without renewing reply proof.
		var committed bool
		if pub.ReceiptStates != nil {
			digest := receiptStateDigest(saved, receipt)
			for _, d := range *pub.ReceiptStates {
				if d == digest {
					committed = true
					break
				}
			}
		} else {
			committed = (receipt.Outcome != nil && receipt.Outcome.Accepted) || isTruthyReplyPublication(receipt.ReplyPublication)
		}
		if !committed {
			return nil, false
		}
		return &types.CommittedRequestState{
			RequestID:      requestID,
			ExecutionState: executionState,
			ReplyMessageID: nil,
		}, true
	}

	var replyMessageID *string
	if (executionState == "completed" || executionState == "failed") &&
		receipt.ReplyPublication == expectedReplyEpoch(pub) &&
		receipt.ReplyMessageID != "" {
		var reply *types.StoredMessage
		s.mu.RLock()
		for _, m := range s.messages {
			if m.ID == receipt.ReplyMessageID {
				cp := CloneStoredMessage(*m)
				reply = &cp
				break
			}
		}
		s.mu.RUnlock()

		var persisted *types.StoredMessage
		for i := range history {
			if history[i].ID == receipt.ReplyMessageID {
				persisted = &history[i]
				break
			}
		}
		if reply != nil && persisted != nil &&
			reply.Role == "assistant" && reply.ReplyRequestID == requestID &&
			persisted.Role == "assistant" && persisted.ReplyRequestID == requestID &&
			reply.Body == persisted.Body && reply.CreatedAt == persisted.CreatedAt {
			rid := reply.ID
			replyMessageID = &rid
		}
	}

	return &types.CommittedRequestState{
		RequestID:      requestID,
		ExecutionState: executionState,
		ReplyMessageID: replyMessageID,
	}, true
}

// DeliveryGeneration returns the active store generation UUID, creating messages.json and
// message-store-generation.json durably if absent (rotating generation when messages.json was missing).
func (s *MessageStore) DeliveryGeneration() (string, error) {
	s.proofMu.Lock()
	defer s.proofMu.Unlock()

	s.mu.RLock()
	retired := s.retired
	corrupt := s.corruptHistory
	s.mu.RUnlock()
	if retired || corrupt {
		return "", ErrHistoryUnavailable
	}

	existing, err := s.readGenerationNoLock()
	if err != nil {
		s.LatchDeliveryLookup()
		return "", err
	}
	if _, statErr := os.Stat(s.storePath); statErr == nil {
		if existing != "" {
			return existing, nil
		}
		gen, wErr := s.writeGenerationNoLock()
		if wErr != nil {
			s.LatchDeliveryLookup()
			return "", wErr
		}
		return gen, nil
	}

	// Sidecar without history is incomplete recovery, not the previous scope.
	s.mu.Lock()
	if existing != "" {
		s.messages = make([]*types.StoredMessage, 0)
		s.indexByID = make(map[string]*types.StoredMessage)
		s.containsAttribution = false
	}
	historyBytes, mErr := marshalCompactNoEscape(s.messages)
	snapSeq := s.writeSeq
	s.mu.Unlock()
	if mErr != nil {
		s.LatchDeliveryLookup()
		return "", mErr
	}

	payload := string(historyBytes)
	if s.opts.EncryptionKey != "" {
		payload, err = crypto.EncryptData(payload, s.opts.EncryptionKey)
		if err != nil {
			s.LatchDeliveryLookup()
			return "", err
		}
	}
	if _, err := s.writeDurably(s.storePath, payload, false, true); err != nil {
		s.LatchDeliveryLookup()
		return "", err
	}
	s.mu.Lock()
	if snapSeq > s.flushedSeq {
		s.flushedSeq = snapSeq
	}
	s.mu.Unlock()

	gen, err := s.writeGenerationNoLock()
	if err != nil {
		s.LatchDeliveryLookup()
		return "", err
	}
	return gen, nil
}

// ReconcileInterruptedPublication reconciles an unconfirmed Phase-1 checkpoint guard after a crash/restart.
func (s *MessageStore) ReconcileInterruptedPublication() error {
	s.proofMu.Lock()
	defer s.proofMu.Unlock()

	if s.deliveryLookupLatched() {
		return nil
	}
	s.mu.RLock()
	corrupt := s.corruptHistory
	s.mu.RUnlock()
	if corrupt {
		return nil
	}

	guard, err := s.readGenerationMetadataNoLock()
	if err != nil {
		s.LatchDeliveryLookup()
		return err
	}
	if guard == nil || !guard.Unconfirmed {
		return nil
	}
	guarded := guard.Publication
	_, storeStatErr := os.Stat(s.storePath)
	dirMatches := false
	if guarded != nil {
		dirMatches, _ = s.matchesPublicationDirectory(guarded)
	}
	if guarded == nil || guarded.ReceiptStates == nil || storeStatErr != nil || !dirMatches {
		if _, wErr := s.writeGenerationNoLock(); wErr != nil {
			s.LatchDeliveryLookup()
			return wErr
		}
		return nil
	}

	committedStates := make(map[string]struct{}, len(*guarded.ReceiptStates))
	for _, d := range *guarded.ReceiptStates {
		committedStates[d] = struct{}{}
	}
	cancelled := make(map[string]struct{}, len(guard.Cancelled))
	for _, id := range guard.Cancelled {
		cancelled[id] = struct{}{}
	}

	s.mu.Lock()
	kept := make([]*types.StoredMessage, 0, len(s.messages))
	for _, msg := range s.messages {
		if _, isCancelled := cancelled[msg.ID]; isCancelled {
			continue
		}
		if receipt := msg.ApiRequest; receipt != nil && receipt.StoreGeneration == guard.Generation {
			if receipt.State == "running" {
				receipt.State = "outcome_unknown"
			} else if _, ok := committedStates[receiptStateDigest(msg, receipt)]; !ok {
				receipt.State = "outcome_unknown"
			}
			receipt.ReplyMessageID = ""
			receipt.ReplyPublication = nil
		}
		kept = append(kept, msg)
	}
	s.messages = kept
	s.rebuildIndexLocked()
	historyBytes, mErr := marshalIndentNoEscape(s.messages)
	digests := s.receiptDigestsLocked(guard.Generation)
	snapSeq := s.writeSeq
	s.mu.Unlock()

	if mErr != nil {
		s.LatchDeliveryLookup()
		return mErr
	}

	payload := string(historyBytes)
	if s.opts.EncryptionKey != "" {
		payload, err = crypto.EncryptData(payload, s.opts.EncryptionKey)
		if err != nil {
			s.LatchDeliveryLookup()
			return err
		}
	}
	file, err := s.writeDurably(s.storePath, payload, true, true)
	if err != nil {
		s.LatchDeliveryLookup()
		return err
	}
	okPub, pubErr := s.matchesPublication(&publicationMeta{File: file, Directory: guarded.Directory})
	if pubErr != nil || file == "" || !okPub {
		s.LatchDeliveryLookup()
		return errors.New("Cannot confirm recovered history")
	}

	s.mu.Lock()
	if snapSeq > s.flushedSeq {
		s.flushedSeq = snapSeq
	}
	s.mu.Unlock()

	pub := &publicationMeta{
		File:          file,
		Directory:     guarded.Directory,
		Epoch:         uuid.NewString(),
		ReceiptStates: &digests,
	}
	confirmed := generationMetadata{
		Generation:  guard.Generation,
		Publication: pub,
		Cancelled:   guard.Cancelled,
	}
	confirmedJSON, err := marshalCompactNoEscape(confirmed)
	if err != nil {
		s.LatchDeliveryLookup()
		return err
	}
	if _, err := s.writeDurably(s.generationPath, string(confirmedJSON), false, true); err != nil {
		s.LatchDeliveryLookup()
		return err
	}
	return nil
}

// ReconcileInterruptedPublications is an alias for ReconcileInterruptedPublication.
func (s *MessageStore) ReconcileInterruptedPublications() error {
	return s.ReconcileInterruptedPublication()
}

func (s *MessageStore) receiptDigestsLocked(generation string) []string {
	digests := make([]string, 0)
	for _, msg := range s.messages {
		if msg.Role == "user" && msg.ApiRequest != nil && msg.ApiRequest.StoreGeneration == generation {
			digests = append(digests, receiptStateDigest(msg, msg.ApiRequest))
		}
	}
	return digests
}

func (s *MessageStore) latchSnapshotFailure() {
	dir, err := PathIdentity(filepath.Dir(s.storePath))
	if err != nil {
		s.LatchDeliveryLookup()
		return
	}
	gen, err := s.readGenerationNoLock()
	if err != nil {
		s.LatchDeliveryLookup()
		return
	}
	s.rememberFailure(snapshotFailure{writer: s.writerID, directory: dir, generation: gen})
}

func (s *MessageStore) rememberFailure(failure snapshotFailure) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.retired {
		return
	}
	key := canonicalStorePath(s.storePath)
	unavailablePathsMu.Lock()
	defer unavailablePathsMu.Unlock()
	if prior, exists := unavailablePaths[key]; exists {
		if prior == nil || prior.writer != failure.writer || prior.directory != failure.directory ||
			prior.generation != failure.generation || failure.checkpoint != nil {
			unavailablePaths[key] = nil
			return
		}
		// A failed retry still needs the original checkpoint guard.
		failure.checkpoint = prior.checkpoint
	}
	unavailablePaths[key] = &failure
}

// rollbackDigest identifies the exact plaintext of an open history file. The
// ordinary writer escapes HTML characters, whereas the checkpoint writer does
// not. Both writers encrypt with fresh randomness. During interrupted
// settlement, compare all rows except the affected request and its unproven
// answers. That request can only become outcome_unknown, without a reply.
func (s *MessageStore) rollbackDigest(f *os.File, interruptedID string) (string, *[sha256.Size]byte) {
	version, err := FDFileVersion(f.Fd())
	if err != nil {
		return "", nil
	}
	raw, err := io.ReadAll(f)
	if err != nil {
		return "", nil
	}
	if after, err := FDFileVersion(f.Fd()); err != nil || after != version {
		return "", nil
	}
	data := raw
	if s.opts.EncryptionKey != "" {
		plain, err := crypto.DecryptData(string(raw), s.opts.EncryptionKey)
		if err != nil {
			return "", nil
		}
		data = []byte(plain)
	}
	if interruptedID != "" {
		var rows []json.RawMessage
		if err := json.Unmarshal(data, &rows); err != nil {
			return "", nil
		}
		kept := rows[:0]
		for _, raw := range rows {
			var row types.StoredMessage
			if err := json.Unmarshal(raw, &row); err != nil {
				return "", nil
			}
			if (row.ID == interruptedID && row.Role == "user") ||
				(row.ReplyRequestID == interruptedID && row.Role == "assistant") {
				continue
			}
			kept = append(kept, raw)
		}
		data, err = json.Marshal(kept)
		if err != nil {
			return "", nil
		}
	}
	if bytes.ContainsAny(data, "<>&") {
		var escaped bytes.Buffer
		json.HTMLEscape(&escaped, data)
		data = escaped.Bytes()
	}
	digest := sha256.Sum256(data)
	return version, &digest
}

// recoverReceiptSet allows the original writer to re-save only the approved
// set of receipts. For a failed settlement, retire the running receipt as
// unknown before the retry flush. Never publish its unconfirmed answer.
func (s *MessageStore) recoverReceiptSet(failure *failedCheckpoint, meta *generationMetadata, restore bool) bool {
	if failure.newRequestID != "" {
		return true // Caller has already verified removal.
	}
	if meta.Publication == nil || meta.Publication.ReceiptStates == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	approved := func() bool {
		return reflect.DeepEqual(s.receiptDigestsLocked(meta.Generation), *meta.Publication.ReceiptStates)
	}
	if failure.interruptedID == "" {
		return approved()
	}
	target := s.indexByID[failure.interruptedID]
	if target == nil || target.Role != "user" || target.ApiRequest == nil {
		return false
	}
	request := target.ApiRequest
	if request.StoreGeneration != meta.Generation || request.ReplyMessageID != "" || request.ReplyPublication != nil ||
		(request.State != "running" && request.State != "outcome_unknown") {
		return false
	}
	// A repeated flush may already have the conservative state in memory.
	// Verify its original running state against the same immutable guard.
	current := request.State
	request.State = "running"
	matched := approved()
	request.State = current
	if !matched || (restore && current != "outcome_unknown") {
		return false
	}
	if current == "running" {
		request.State = "outcome_unknown"
		s.writeSeq++
	}
	if restore {
		updated := s.receiptDigestsLocked(meta.Generation)
		meta.Publication.ReceiptStates = &updated
	}
	return true
}

// PrepareDelivery retries a failed snapshot or a proven rollback.
// Reads and background workers never lift a latch.
func (s *MessageStore) PrepareDelivery(generation string) bool {
	key := canonicalStorePath(s.storePath)
	unavailablePathsMu.RLock()
	failure := unavailablePaths[key]
	unavailablePathsMu.RUnlock()
	if failure == nil || failure.writer != s.writerID {
		return s.CanAcceptDelivery(generation)
	}
	if failure.generation != "" && failure.generation != generation {
		return false
	}
	valid := func(restore bool) bool {
		s.proofMu.Lock()
		defer s.proofMu.Unlock()
		s.mu.RLock()
		blocked := s.suspended || s.closed || (failure.checkpoint != nil && failure.checkpoint.newRequestID != "" && s.indexByID[failure.checkpoint.newRequestID] != nil)
		s.mu.RUnlock()
		if blocked || !s.matchesGenerationNoLock(generation) || s.tombstoned() {
			return false
		}
		dir, err := PathIdentity(filepath.Dir(s.storePath))
		if err != nil || dir != failure.directory {
			return false
		}
		// Flush replaced the file. Only a live rollback to the entire previously
		// confirmed history can carry its reply proof onto that replacement.
		var recoveredFile string
		if restore && failure.checkpoint != nil && failure.checkpoint.priorHistory != nil {
			f, err := os.Open(s.storePath)
			if err != nil {
				return false
			}
			version, digest := s.rollbackDigest(f, failure.checkpoint.interruptedID)
			_ = f.Close()
			if digest == nil {
				return false
			}
			if *digest == *failure.checkpoint.priorHistory {
				recoveredFile = version
			}
		}
		meta, err := s.readGenerationMetadataNoLock()
		if err != nil || meta == nil || meta.Generation != generation || (meta.Publication != nil && meta.Publication.Directory != dir) {
			return false
		}
		if failure.checkpoint == nil {
			return !meta.Unconfirmed
		}

		// The phase-one guard may or may not have reached disk. The generation,
		// receipt proofs and cancellation fence must match the pre-send state.
		expected := *failure.checkpoint.guard
		expected.Unconfirmed = meta.Unconfirmed
		if !reflect.DeepEqual(&expected, meta) {
			return false
		}
		unavailablePathsMu.RLock()
		current := unavailablePaths[key] == failure
		unavailablePathsMu.RUnlock()
		if !current || !s.recoverReceiptSet(failure.checkpoint, meta, restore) {
			return false
		}
		if !restore {
			return true
		}

		if recoveredFile != "" && meta.Publication != nil {
			meta.Publication.File = recoveredFile
			if ok, err := s.matchesPublication(meta.Publication); err != nil || !ok {
				return false
			}
		} else if !meta.Unconfirmed && failure.checkpoint.interruptedID == "" {
			return true
		}
		meta.Unconfirmed = false
		data, err := marshalCompactNoEscape(meta)
		if err != nil {
			return false
		}
		_, err = s.writeDurably(s.generationPath, string(data), false, true)
		return err == nil
	}
	if !valid(false) || s.writer.Flush(true) != nil || !valid(true) {
		return false
	}
	unavailablePathsMu.Lock()
	// A later failure, including a failed directory sync, supersedes this attempt.
	if unavailablePaths[key] == failure {
		delete(unavailablePaths, key)
	}
	unavailablePathsMu.Unlock()
	return s.CanAcceptDelivery(generation)
}

// CanAcceptDelivery reports whether generation is active, confirmed, and not latched/unavailable.
func (s *MessageStore) CanAcceptDelivery(generation string) bool {
	s.proofMu.Lock()
	defer s.proofMu.Unlock()
	if !s.matchesGenerationNoLock(generation) || s.lookupUnavailable() {
		return false
	}
	meta, err := s.readGenerationMetadataNoLock()
	if err != nil || meta == nil || meta.Unconfirmed {
		return false
	}
	return true
}

// WasRequestCancelled reports whether id appears in the cancelled list of message-store-generation.json.
func (s *MessageStore) WasRequestCancelled(id string) bool {
	s.proofMu.Lock()
	defer s.proofMu.Unlock()
	meta, err := s.readGenerationMetadataNoLock()
	if err != nil || meta == nil {
		return false
	}
	for _, c := range meta.Cancelled {
		if c == id {
			return true
		}
	}
	return false
}

// MatchesGeneration reports whether expected matches the current on-disk generation while the store is healthy.
// Intentionally does not acquire proofMu so caller-supplied isCurrent() callbacks during checkpoint never deadlock.
func (s *MessageStore) MatchesGeneration(expected string) bool {
	return s.matchesGenerationNoLock(expected)
}

func (s *MessageStore) matchesGenerationNoLock(expected string) bool {
	if expected == "" {
		return false
	}
	s.mu.RLock()
	retired := s.retired
	corrupt := s.corruptHistory
	s.mu.RUnlock()
	if retired || corrupt {
		return false
	}
	if _, err := os.Stat(s.storePath); err != nil {
		return false
	}
	gen, err := s.readGenerationNoLock()
	return err == nil && gen == expected
}

// AssertGeneration returns ErrStoreGenerationChanged if expected does not match the current generation.
func (s *MessageStore) AssertGeneration(expected string) error {
	if !s.MatchesGeneration(expected) {
		return ErrStoreGenerationChanged
	}
	return nil
}

// AssertRequestGeneration verifies that request id exists and its generation matches the current store generation.
func (s *MessageStore) AssertRequestGeneration(id string) error {
	s.mu.RLock()
	msg, ok := s.indexByID[id]
	var gen string
	if ok && msg.ApiRequest != nil {
		gen = msg.ApiRequest.StoreGeneration
	}
	s.mu.RUnlock()
	if !ok || msg.ApiRequest == nil {
		return ErrStoreGenerationChanged
	}
	return s.AssertGeneration(gen)
}

// MatchesReplyScope verifies generation and directory publication continuity, latching on directory mismatch or unconfirmed state.
func (s *MessageStore) MatchesReplyScope(expected string) bool {
	s.proofMu.Lock()
	defer s.proofMu.Unlock()
	if s.lookupUnavailable() || !s.matchesGenerationNoLock(expected) {
		return false
	}
	meta, err := s.readGenerationMetadataNoLock()
	if err != nil {
		s.LatchDeliveryLookup()
		return false
	}
	if meta != nil && meta.Unconfirmed {
		s.LatchDeliveryLookup()
		return false
	}
	if meta != nil && meta.Publication != nil {
		ok, dirErr := s.matchesPublicationDirectory(meta.Publication)
		if dirErr != nil || !ok {
			s.LatchDeliveryLookup()
			return false
		}
	}
	return true
}

// LatchDeliveryLookup permanently marks this store's canonical path unavailable in process memory (unless retired).
func (s *MessageStore) LatchDeliveryLookup() {
	s.mu.RLock()
	retired := s.retired
	s.mu.RUnlock()
	if retired {
		return
	}
	key := canonicalStorePath(s.storePath)
	unavailablePathsMu.Lock()
	unavailablePaths[key] = nil
	unavailablePathsMu.Unlock()
}

func (s *MessageStore) deliveryLookupLatched() bool {
	key := canonicalStorePath(s.storePath)
	unavailablePathsMu.RLock()
	_, exists := unavailablePaths[key]
	unavailablePathsMu.RUnlock()
	return exists
}

func (s *MessageStore) lookupUnavailable() bool {
	s.mu.RLock()
	retired := s.retired
	corrupt := s.corruptHistory
	s.mu.RUnlock()
	return retired || corrupt || s.deliveryLookupLatched() || s.tombstoned()
}

func (s *MessageStore) tombstoned() bool {
	dir := filepath.Dir(s.storePath)
	parent := filepath.Dir(dir)
	if filepath.Base(parent) != "conversations" {
		return false
	}
	tombstonesPath := filepath.Join(parent, "tombstones.json")
	raw, err := os.ReadFile(tombstonesPath)
	if err != nil {
		if os.IsNotExist(err) {
			return false
		}
		s.LatchDeliveryLookup()
		return true
	}
	if !isJSONArray(raw) {
		s.LatchDeliveryLookup()
		return true
	}
	var entries []map[string]any
	if err := json.Unmarshal(raw, &entries); err != nil {
		s.LatchDeliveryLookup()
		return true
	}
	convName := filepath.Base(dir)
	for _, entry := range entries {
		if entry == nil {
			s.LatchDeliveryLookup()
			return true
		}
		idVal, ok := entry["id"].(string)
		if !ok || idVal == convName {
			s.LatchDeliveryLookup()
			return true
		}
	}
	return false
}

func (s *MessageStore) matchesPublicationDirectory(pub *publicationMeta) (bool, error) {
	dirID, err := PathIdentity(filepath.Dir(s.storePath))
	if err != nil {
		return false, err
	}
	return pub.Directory == dirID, nil
}

func (s *MessageStore) matchesPublication(pub *publicationMeta) (bool, error) {
	dirOK, err := s.matchesPublicationDirectory(pub)
	if err != nil || !dirOK {
		return false, err
	}
	fv, err := PathFileVersion(s.storePath)
	if err != nil {
		return false, err
	}
	return pub.File == fv, nil
}

func (s *MessageStore) readGenerationNoLock() (string, error) {
	meta, err := s.readGenerationMetadataNoLock()
	if err != nil || meta == nil {
		return "", err
	}
	return meta.Generation, nil
}

func (s *MessageStore) readGenerationMetadataNoLock() (*generationMetadata, error) {
	raw, err := os.ReadFile(s.generationPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var meta generationMetadata
	if err := json.Unmarshal(raw, &meta); err != nil {
		return nil, err
	}
	if !IsValidStoreGeneration(meta.Generation) {
		return nil, errors.New("Invalid message store generation metadata")
	}
	return &meta, nil
}

func (s *MessageStore) writeGenerationNoLock() (string, error) {
	gen := uuid.NewString()
	data, err := marshalCompactNoEscape(generationMetadata{Generation: gen})
	if err != nil {
		return "", err
	}
	if _, err := s.writeDurably(s.generationPath, string(data), false, true); err != nil {
		return "", err
	}
	return gen, nil
}

func (s *MessageStore) writeDurably(targetPath string, content string, identify bool, syncDirectory bool) (string, error) {
	dir := filepath.Dir(targetPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	tempPath := fmt.Sprintf("%s.%s.tmp", targetPath, uuid.NewString())
	var version string
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tempPath)
		}
	}()

	f, err := s.fs.openExclusive(tempPath, 0o600)
	if err != nil {
		return "", err
	}
	writeErr := func() error {
		if _, err := io.WriteString(f, content); err != nil {
			return err
		}
		if err := s.fs.syncFile(f); err != nil {
			return err
		}
		if identify {
			v, err := FDFileVersion(f.Fd())
			if err != nil {
				return err
			}
			version = v
		}
		return f.Close()
	}()
	if writeErr != nil {
		_ = f.Close()
		return "", writeErr
	}

	if err := s.fs.rename(tempPath, targetPath); err != nil {
		return "", err
	}
	renamed = true

	if syncDirectory {
		if err := s.fs.syncDir(dir); err != nil {
			return "", err
		}
	}
	return version, nil
}

// InvalidateDeliveryGeneration rotates message-store-generation.json if the sidecar exists on disk
// or if any in-memory message holds an apiRequest receipt. Latches delivery lookup on failure.
func (s *MessageStore) InvalidateDeliveryGeneration() error {
	s.proofMu.Lock()
	defer s.proofMu.Unlock()
	return s.invalidateDeliveryGenerationNoLock()
}

func (s *MessageStore) invalidateDeliveryGenerationNoLock() error {
	_, statErr := os.Stat(s.generationPath)
	hasSidecar := statErr == nil
	hasReq := false
	if !hasSidecar {
		s.mu.RLock()
		for _, m := range s.messages {
			if m.ApiRequest != nil {
				hasReq = true
				break
			}
		}
		s.mu.RUnlock()
	}
	if hasSidecar || hasReq {
		if _, err := s.writeGenerationNoLock(); err != nil {
			s.LatchDeliveryLookup()
			return err
		}
	}
	return nil
}

// Add appends a new message to the store and schedules debounced persistence.
func (s *MessageStore) Add(opts AddMessageOptions) (types.StoredMessage, error) {
	s.mu.Lock()
	if s.corruptHistory {
		s.mu.Unlock()
		return types.StoredMessage{}, ErrHistoryUnavailable
	}
	if opts.Request != nil {
		if _, exists := s.indexByID[opts.Request.ID]; exists {
			s.mu.Unlock()
			return types.StoredMessage{}, ErrRequestMessageExists
		}
	}
	id := uuid.NewString()
	if opts.Request != nil {
		id = opts.Request.ID
	}
	msg := &types.StoredMessage{
		ID:        id,
		Role:      opts.Role,
		Body:      opts.Body,
		CreatedAt: isoNow(),
	}
	if opts.StructuredOutput != nil {
		msg.StructuredOutput = cloneAny(opts.StructuredOutput)
	}
	if len(opts.Attachments) > 0 {
		msg.Attachments = cloneAttachments(opts.Attachments)
	}
	if opts.Request != nil {
		msg.ApiRequest = cloneApiRequest(&opts.Request.Metadata)
		s.containsAttribution = true
	}
	if len(opts.ImageURLs) > 0 {
		msg.ImageURLs = cloneStrings(opts.ImageURLs)
	}
	if opts.Model != "" {
		msg.Model = opts.Model
	}
	if len(opts.AttachmentFilenames) > 0 {
		msg.AttachmentFilenames = cloneStrings(opts.AttachmentFilenames)
	}
	if opts.Role == "assistant" && opts.ReplyRequestID != "" {
		msg.ReplyRequestID = opts.ReplyRequestID
		s.containsAttribution = true
	}
	s.messages = append(s.messages, msg)
	s.indexByID[msg.ID] = msg
	cp := CloneStoredMessage(*msg)
	s.mu.Unlock()

	s.scheduleWrite()
	return cp, nil
}

// AddSimple appends a plain role/body message.
func (s *MessageStore) AddSimple(role, body string) types.StoredMessage {
	msg, _ := s.Add(AddMessageOptions{Role: role, Body: body})
	return msg
}

// UpdateBody updates a message's body in O(1) and schedules debounced persistence.
func (s *MessageStore) UpdateBody(id, body string) bool {
	s.mu.Lock()
	msg, ok := s.indexByID[id]
	if !ok {
		s.mu.Unlock()
		return false
	}
	msg.Body = body
	s.mu.Unlock()

	s.scheduleWrite()
	return true
}

// RemoveByID removes a message by ID. By default (rotateGeneration omitted or true),
// removing a message carrying an apiRequest rotates the store generation.
func (s *MessageStore) RemoveByID(id string, rotateGeneration ...bool) (bool, error) {
	rotate := true
	if len(rotateGeneration) > 0 {
		rotate = rotateGeneration[0]
	}

	s.proofMu.Lock()
	s.mu.RLock()
	msg, ok := s.indexByID[id]
	hasReq := ok && msg.ApiRequest != nil
	s.mu.RUnlock()
	if !ok {
		s.proofMu.Unlock()
		return false, nil
	}
	if rotate && hasReq {
		if err := s.invalidateDeliveryGenerationNoLock(); err != nil {
			s.proofMu.Unlock()
			return false, err
		}
	}
	s.mu.Lock()
	msg, ok = s.indexByID[id]
	if !ok {
		s.mu.Unlock()
		s.proofMu.Unlock()
		return false, nil
	}
	hadAttr := hasAttribution(msg)
	delete(s.indexByID, id)
	next := make([]*types.StoredMessage, 0, len(s.messages)-1)
	for _, m := range s.messages {
		if m.ID != id {
			next = append(next, m)
		}
	}
	s.messages = next
	if hadAttr {
		s.containsAttribution = false
		for _, m := range s.messages {
			if hasAttribution(m) {
				s.containsAttribution = true
				break
			}
		}
	}
	s.mu.Unlock()
	s.proofMu.Unlock()

	s.scheduleWrite()
	return true, nil
}

// CancelQueuedRequest durably removes a pending identified queued request and records it in cancelled.
func (s *MessageStore) CancelQueuedRequest(id string) (bool, error) {
	s.mu.RLock()
	message, ok := s.indexByID[id]
	if !ok || message.ApiRequest == nil || message.ApiRequest.State != "pending" {
		s.mu.RUnlock()
		return false, nil
	}
	gen := message.ApiRequest.StoreGeneration
	s.mu.RUnlock()

	err := s.checkpoint(gen, func(_ any) (func() func(), error) {
		if err := s.AssertRequestGeneration(id); err != nil {
			return nil, err
		}
		s.mu.RLock()
		cur := s.indexByID[id]
		valid := cur == message && cur.ApiRequest != nil && cur.ApiRequest.State == "pending"
		s.mu.RUnlock()
		if !valid {
			return nil, ErrStoreGenerationChanged
		}
		return func() func() {
			previous := s.messages
			filtered := make([]*types.StoredMessage, 0, len(previous))
			for _, row := range previous {
				if row != message {
					filtered = append(filtered, row)
				}
			}
			s.messages = filtered
			s.rebuildIndexLocked()
			return func() {
				s.messages = previous
				s.rebuildIndexLocked()
			}
		}, nil
	}, checkpointOptions{cancelID: id, requirePublication: true})
	if err != nil {
		return false, err
	}
	return true, nil
}

// SaveQueuedRequest durably updates a queued request's body, policy, fallback flag, and optional queue order.
func (s *MessageStore) SaveQueuedRequest(id, text, policy string, fallback bool, order *int) error {
	s.mu.RLock()
	message, ok := s.indexByID[id]
	if !ok || message.ApiRequest == nil {
		s.mu.RUnlock()
		return ErrStoreGenerationChanged
	}
	request := message.ApiRequest
	gen := request.StoreGeneration
	s.mu.RUnlock()

	return s.checkpoint(gen, func(_ any) (func() func(), error) {
		if err := s.AssertRequestGeneration(id); err != nil {
			return nil, err
		}
		s.mu.RLock()
		cur := s.indexByID[id]
		valid := cur == message && cur.ApiRequest == request &&
			(request.State == "pending" || (fallback && request.State == "running"))
		s.mu.RUnlock()
		if !valid {
			return nil, ErrStoreGenerationChanged
		}
		return func() func() {
			prevBody := message.Body
			var prevQueuedText *string
			if request.QueuedText != nil {
				cp := *request.QueuedText
				prevQueuedText = &cp
			}
			prevQueuedPolicy := request.QueuedPolicy
			prevQueuedFallback := request.QueuedFallback
			prevState := request.State
			var prevOrder *int
			if request.QueueOrder != nil {
				cp := *request.QueueOrder
				prevOrder = &cp
			}

			message.Body = text
			if order != nil {
				v := *order
				request.QueueOrder = &v
			}
			qt := text
			request.QueuedText = &qt
			request.QueuedPolicy = policy
			request.QueuedFallback = fallback
			request.State = "pending"

			return func() {
				message.Body = prevBody
				request.QueuedText = prevQueuedText
				request.QueuedPolicy = prevQueuedPolicy
				request.QueuedFallback = prevQueuedFallback
				request.State = prevState
				request.QueueOrder = prevOrder
			}
		}, nil
	}, checkpointOptions{requirePublication: true})
}

// Clear rotates the delivery generation (if active), clears corruptHistory and messages, and schedules persistence.
func (s *MessageStore) Clear() error {
	s.proofMu.Lock()
	if err := s.invalidateDeliveryGenerationNoLock(); err != nil {
		s.proofMu.Unlock()
		return err
	}
	s.mu.Lock()
	s.corruptHistory = false
	s.messages = make([]*types.StoredMessage, 0)
	s.indexByID = make(map[string]*types.StoredMessage)
	s.containsAttribution = false
	s.mu.Unlock()
	s.proofMu.Unlock()

	s.scheduleWrite()
	return nil
}

// Reset rotates the delivery generation, archives non-empty history to messages.previous.json,
// clears the active store, and schedules persistence.
func (s *MessageStore) Reset() error {
	s.proofMu.Lock()
	if err := s.invalidateDeliveryGenerationNoLock(); err != nil {
		s.proofMu.Unlock()
		return err
	}

	s.mu.Lock()
	s.corruptHistory = false
	hasMessages := len(s.messages) > 0
	hasReplyReq := false
	var archiveBytes []byte
	var mErr error
	if hasMessages {
		for _, m := range s.messages {
			if m.ReplyRequestID != "" {
				hasReplyReq = true
				break
			}
		}
		archiveBytes, mErr = marshalIndentNoEscape(s.messages)
	}
	s.messages = make([]*types.StoredMessage, 0)
	s.indexByID = make(map[string]*types.StoredMessage)
	s.containsAttribution = false
	s.mu.Unlock()

	if hasMessages {
		writeErr := mErr
		if writeErr == nil {
			payload := string(archiveBytes)
			if s.opts.EncryptionKey != "" {
				payload, writeErr = crypto.EncryptData(payload, s.opts.EncryptionKey)
			}
			if writeErr == nil {
				_, writeErr = s.writeDurably(s.previousMessagesPath, payload, false, true)
			}
		}
		if writeErr != nil {
			if hasReplyReq {
				s.LatchDeliveryLookup()
			}
			s.log.Error(fmt.Sprintf("Failed to archive messages to previous: %v", writeErr))
		}
	}
	s.proofMu.Unlock()

	s.scheduleWrite()
	return nil
}

// MergeHydratedHistory merges missing unattributed messages in chronological order and strictly flushes.
func (s *MessageStore) MergeHydratedHistory(messages []types.StoredMessage) error {
	if len(messages) == 0 {
		return nil
	}
	s.mu.Lock()
	if s.corruptHistory {
		s.mu.Unlock()
		return ErrHistoryUnavailable
	}
	localIDs := make(map[string]struct{}, len(s.messages))
	for _, m := range s.messages {
		localIDs[m.ID] = struct{}{}
	}
	missing := make([]*types.StoredMessage, 0)
	for _, m := range messages {
		if _, exists := localIDs[m.ID]; exists {
			continue
		}
		if m.ApiRequest != nil || m.ReplyRequestID != "" {
			continue
		}
		cp := CloneStoredMessage(m)
		localIDs[m.ID] = struct{}{}
		missing = append(missing, &cp)
	}
	if len(missing) == 0 {
		s.mu.Unlock()
		return nil
	}
	// The API returns recent messages first, without a boundary at the
	// oldest local entry. A restored volume can lag behind the remote copy.
	sort.SliceStable(missing, func(i, j int) bool {
		a, _ := time.Parse(time.RFC3339Nano, missing[i].CreatedAt)
		b, _ := time.Parse(time.RFC3339Nano, missing[j].CreatedAt)
		return a.Before(b)
	})
	// Preserve the relative order and identity of local rows, including
	// receipts. For ties or unknown dates keep remote rows before local ones.
	local := s.messages
	merged := make([]*types.StoredMessage, 0, len(local)+len(missing))
	for _, remote := range missing {
		remoteAt, _ := time.Parse(time.RFC3339Nano, remote.CreatedAt)
		for len(local) > 0 {
			localAt, err := time.Parse(time.RFC3339Nano, local[0].CreatedAt)
			if err != nil || !localAt.Before(remoteAt) {
				break
			}
			merged = append(merged, local[0])
			local = local[1:]
		}
		merged = append(merged, remote)
	}
	s.messages = append(merged, local...)
	s.rebuildIndexLocked()
	s.mu.Unlock()

	s.scheduleWrite()
	return s.Flush(true)
}

// Hydrate replaces history with messages while preserving local apiRequest receipts so lagging remote
// history cannot erase or rewind local delivery state.
func (s *MessageStore) Hydrate(messages []types.StoredMessage) {
	if len(messages) == 0 {
		return
	}
	s.mu.Lock()
	if s.corruptHistory {
		s.mu.Unlock()
		return
	}
	localOrder := make([]*types.StoredMessage, 0)
	localRequests := make(map[string]*types.StoredMessage)
	for _, m := range s.messages {
		if m.ApiRequest != nil {
			localRequests[m.ID] = m
			localOrder = append(localOrder, m)
		}
	}
	next := make([]*types.StoredMessage, 0, len(messages)+len(localRequests))
	for _, m := range messages {
		if local, ok := localRequests[m.ID]; ok {
			delete(localRequests, m.ID)
			next = append(next, local)
		} else {
			cp := CloneStoredMessage(m)
			next = append(next, &cp)
		}
	}
	for _, local := range localOrder {
		if _, remaining := localRequests[local.ID]; remaining {
			next = append(next, local)
		}
	}
	s.messages = next
	s.rebuildIndexLocked()
	s.mu.Unlock()

	s.scheduleWrite()
}

// FinalizeLastAssistant attaches story and optional activityID to the last message if it is an assistant row.
// When that row is a committed reply, updates it via the two-phase checkpoint protocol.
func (s *MessageStore) FinalizeLastAssistant(story []types.StoredStoryEntry, activityID string) error {
	s.mu.RLock()
	if len(s.messages) == 0 {
		s.mu.RUnlock()
		return nil
	}
	last := s.messages[len(s.messages)-1]
	if last.Role != "assistant" {
		s.mu.RUnlock()
		return nil
	}
	lastID := last.ID
	reqID := last.ReplyRequestID
	var gen string
	if reqID != "" {
		if reqMsg, ok := s.indexByID[reqID]; ok && reqMsg.ApiRequest != nil {
			gen = reqMsg.ApiRequest.StoreGeneration
		}
	}
	s.mu.RUnlock()

	storyCopy := cloneStory(story)
	applyLocked := func() func() {
		prevStory := last.Story
		prevActivityID := last.ActivityID
		last.Story = storyCopy
		if activityID != "" {
			last.ActivityID = activityID
		}
		return func() {
			last.Story = prevStory
			last.ActivityID = prevActivityID
		}
	}

	if reqID != "" && gen != "" {
		if committed, ok := s.GetCommittedRequestState(reqID, gen); ok &&
			committed.ReplyMessageID != nil && *committed.ReplyMessageID == lastID {
			return s.checkpoint(gen, func(_ any) (func() func(), error) {
				s.mu.RLock()
				cur := s.indexByID[lastID]
				s.mu.RUnlock()
				if cur != last {
					return nil, nil
				}
				return applyLocked, nil
			}, checkpointOptions{})
		}
	}

	s.mu.Lock()
	applyLocked()
	s.mu.Unlock()
	s.scheduleWrite()
	return nil
}

// Flush waits for pending writes to reach disk. When strict is true, returns any write error.
func (s *MessageStore) Flush(strict bool) error {
	s.mu.RLock()
	closed := s.closed
	retired := s.retired
	dirty := s.writeSeq > s.flushedSeq
	s.mu.RUnlock()
	if closed || retired {
		return nil
	}
	if dirty {
		return s.writer.Flush(strict)
	}
	return s.writer.Drain(strict)
}

// FlushNewRequestAdmission is only for a newly inserted request, before
// acceptance or dispatch. The caller must remove that request on failure.
func (s *MessageStore) FlushNewRequestAdmission(generation, requestID string) error {
	return s.checkpoint(generation, nil, checkpointOptions{
		requirePublication: true, newRequestID: requestID,
	})
}

// FlushRequestAdmission durably checkpoints an admitted identified request under generation.
func (s *MessageStore) FlushRequestAdmission(generation string) error {
	return s.checkpoint(generation, nil, checkpointOptions{
		requirePublication: generation != "",
		retryWrite:         generation != "",
	})
}

// FlushCompletedTurn persists an ordinary turn without admitting a request.
func (s *MessageStore) FlushCompletedTurn() error {
	s.mu.RLock()
	blocked := s.retired || s.suspended || s.closed
	corrupt := s.corruptHistory
	s.mu.RUnlock()
	if corrupt {
		return ErrHistoryUnavailable
	}
	if blocked {
		return ErrStoreClosed
	}
	return s.writer.Flush(true)
}

// SaveRequestOutcome durably persists outcome onto request id's receipt.
func (s *MessageStore) SaveRequestOutcome(id string, outcome types.StoredApiRequestOutcome) error {
	s.mu.RLock()
	msg, ok := s.indexByID[id]
	if !ok || msg.ApiRequest == nil {
		s.mu.RUnlock()
		return ErrStoreGenerationChanged
	}
	request := msg.ApiRequest
	gen := request.StoreGeneration
	s.mu.RUnlock()

	if err := s.AssertGeneration(gen); err != nil {
		return err
	}
	outcomeCopy := cloneOutcome(&outcome)
	return s.checkpoint(gen, func(_ any) (func() func(), error) {
		s.mu.RLock()
		cur := s.indexByID[id]
		same := cur != nil && cur.ApiRequest == request
		s.mu.RUnlock()
		if !same {
			return nil, ErrStoreGenerationChanged
		}
		return func() func() {
			previous := request.Outcome
			request.Outcome = cloneOutcome(outcomeCopy)
			return func() {
				request.Outcome = previous
			}
		}, nil
	}, checkpointOptions{requirePublication: true, retryWrite: true})
}

// UpdateRequestState transitions request id to state via a two-phase durable checkpoint,
// optionally binding an exact assistant reply proof on "completed" or "failed".
func (s *MessageStore) UpdateRequestState(id string, state string, reply *ReplyProof) error {
	s.mu.RLock()
	msg, ok := s.indexByID[id]
	if !ok || msg.ApiRequest == nil {
		s.mu.RUnlock()
		if state == "running" {
			return ErrStoreGenerationChanged
		}
		return nil
	}
	request := msg.ApiRequest
	gen := request.StoreGeneration
	s.mu.RUnlock()

	if state == "running" {
		if err := s.AssertGeneration(gen); err != nil {
			return err
		}
	}

	var interruptedID string
	if state != "running" {
		interruptedID = id
	}
	err := s.checkpoint(gen, func(replyEpoch any) (func() func(), error) {
		s.mu.RLock()
		cur := s.indexByID[id]
		same := cur != nil && cur.ApiRequest == request
		s.mu.RUnlock()
		if !same {
			if state == "running" {
				return nil, ErrStoreGenerationChanged
			}
			return nil, nil
		}
		if state == "running" {
			if err := s.AssertGeneration(gen); err != nil {
				return nil, err
			}
		}

		ownsReply := false
		var replyMsgID string
		if replyEpoch != nil && (state == "completed" || state == "failed") && reply != nil && reply.ReplyMessageID != "" {
			s.mu.RLock()
			var replyRow *types.StoredMessage
			for _, m := range s.messages {
				if m.ID == reply.ReplyMessageID {
					replyRow = m
					break
				}
			}
			replyMatches := replyRow != nil && replyRow.Role == "assistant" && replyRow.ReplyRequestID == id
			s.mu.RUnlock()
			if replyMatches && (reply.IsCurrent == nil || reply.IsCurrent()) {
				ownsReply = true
				replyMsgID = reply.ReplyMessageID
			}
		}

		return func() func() {
			prevState := request.State
			prevReply := request.ReplyMessageID
			prevPub := request.ReplyPublication

			request.State = state
			if ownsReply {
				request.ReplyMessageID = replyMsgID
				request.ReplyPublication = replyEpoch
			} else if state != prevState {
				request.ReplyMessageID = ""
				request.ReplyPublication = nil
			}
			return func() {
				request.State = prevState
				request.ReplyMessageID = prevReply
				request.ReplyPublication = prevPub
			}
		}, nil
	}, checkpointOptions{
		requirePublication: state == "running" || reply != nil,
		retryWrite:         true,
		interruptedID:      interruptedID,
	})
	if err != nil {
		return err
	}

	if state == "running" {
		if err := s.AssertGeneration(gen); err != nil {
			return err
		}
		s.mu.RLock()
		cur := s.indexByID[id]
		same := cur != nil && cur.ApiRequest == request
		s.mu.RUnlock()
		if !same {
			return ErrStoreGenerationChanged
		}
	}
	return nil
}

// AdmitScheduledRequest validates requestId, storeGeneration, cancellation fence, and conflicts,
// adds the identified user message, and checkpoints admission durably (rolling back on flush error).
func (s *MessageStore) AdmitScheduledRequest(req ScheduledRequestAdmission) (types.StoredMessage, error) {
	id, ok := NormalizeRequestID(req.RequestID)
	if !ok {
		return types.StoredMessage{}, errors.New("Invalid requestId")
	}
	if req.StoreGeneration == "" || !s.PrepareDelivery(req.StoreGeneration) {
		return types.StoredMessage{}, &DeliveryError{Err: ErrStoreGenerationChanged, MessageID: id}
	}
	if s.WasRequestCancelled(id) {
		return types.StoredMessage{}, &DeliveryError{Err: ErrRequestOutcomeUnknown, MessageID: id}
	}

	if existing, exists := s.GetByID(id); exists {
		if existing.ApiRequest == nil || existing.ApiRequest.Fingerprint != req.Fingerprint {
			return types.StoredMessage{}, &DeliveryError{Err: ErrRequestIDConflict, MessageID: id}
		}
		if existing.ApiRequest.StoreGeneration != req.StoreGeneration {
			return types.StoredMessage{}, &DeliveryError{Err: ErrRequestOutcomeUnknown, MessageID: id}
		}
		if existing.ApiRequest.State == "outcome_unknown" {
			return types.StoredMessage{}, &DeliveryError{
				Err:            ErrRequestOutcomeUnknown,
				MessageID:      id,
				ConversationID: existing.ApiRequest.ConversationID,
				ExecutionState: existing.ApiRequest.State,
			}
		}
		return *existing, nil
	}

	busyPolicy := req.BusyPolicy
	if busyPolicy == "" {
		busyPolicy = "reject"
	}
	initialOrder := -1
	meta := types.StoredApiRequest{
		ResponseFormat:  append(json.RawMessage(nil), req.ResponseFormat...),
		StoreGeneration: req.StoreGeneration,
		Fingerprint:     req.Fingerprint,
		Text:            strings.TrimSpace(req.Text),
		ConversationID:  strings.TrimSpace(req.ConversationID),
		BusyPolicy:      busyPolicy,
		Images:          cloneStrings(req.Images),
		QueueOrder:      &initialOrder,
		State:           "pending",
	}
	msg, err := s.Add(AddMessageOptions{
		Role:                "user",
		Body:                strings.TrimSpace(req.Text),
		ImageURLs:           req.Images,
		AttachmentFilenames: req.AttachmentFilenames,
		Attachments:         req.Attachments,
		Request:             &RequestAddition{ID: id, Metadata: meta},
	})
	if err != nil {
		return types.StoredMessage{}, err
	}
	if err := s.FlushNewRequestAdmission(req.StoreGeneration, id); err != nil {
		_, _ = s.RemoveByID(id, false)
		return types.StoredMessage{}, err
	}
	return msg, nil
}

// MarkRequestRunning transitions an admitted request to "running" via a durable checkpoint.
func (s *MessageStore) MarkRequestRunning(requestID string) error {
	return s.UpdateRequestState(strings.ToLower(requestID), "running", nil)
}

// CommitScheduledReply transitions requestID to "completed" with an atomic two-phase reply proof.
func (s *MessageStore) CommitScheduledReply(requestID, replyMessageID string, isCurrent func() bool) error {
	id := strings.ToLower(requestID)
	var proof *ReplyProof
	if replyMessageID != "" {
		proof = &ReplyProof{ReplyMessageID: replyMessageID, IsCurrent: isCurrent}
	}
	return s.UpdateRequestState(id, "completed", proof)
}

// MarkRequestFailed transitions requestID to "failed", optionally linking a partial assistant reply proof.
func (s *MessageStore) MarkRequestFailed(requestID string, reply *ReplyProof) error {
	return s.UpdateRequestState(strings.ToLower(requestID), "failed", reply)
}

// MarkRequestOutcomeUnknown transitions requestID to "outcome_unknown" via a durable checkpoint.
func (s *MessageStore) MarkRequestOutcomeUnknown(requestID string) error {
	return s.UpdateRequestState(strings.ToLower(requestID), "outcome_unknown", nil)
}

// HasUnsettledRequests includes durable work awaiting recovery, even when
// no provider session has been reserved yet.
func (s *MessageStore) HasUnsettledRequests() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, m := range s.messages {
		if m.Role == "user" && m.ApiRequest != nil &&
			(m.ApiRequest.State == "pending" || m.ApiRequest.State == "running") {
			return true
		}
	}
	return false
}

// GetApiRequestMessages returns deep clones of all user messages carrying an apiRequest receipt.
func (s *MessageStore) GetApiRequestMessages() []types.StoredMessage {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]types.StoredMessage, 0)
	for _, m := range s.messages {
		if m.Role == "user" && m.ApiRequest != nil {
			out = append(out, CloneStoredMessage(*m))
		}
	}
	return out
}

// GetRunningRequestsForRecovery returns all user requests in "running" state whose generation can accept delivery.
func (s *MessageStore) GetRunningRequestsForRecovery() []types.StoredMessage {
	all := s.GetApiRequestMessages()
	out := make([]types.StoredMessage, 0)
	for _, m := range all {
		if m.ApiRequest.State == "running" && s.CanAcceptDelivery(m.ApiRequest.StoreGeneration) {
			out = append(out, m)
		}
	}
	return out
}

// GetPendingRequestsForRecovery returns pending user requests whose generation can accept delivery,
// sorted by (queueOrder ?? -1 ASC, created_at ASC).
func (s *MessageStore) GetPendingRequestsForRecovery() []types.StoredMessage {
	all := s.GetApiRequestMessages()
	out := make([]types.StoredMessage, 0)
	for _, m := range all {
		if m.ApiRequest.State == "pending" && s.CanAcceptDelivery(m.ApiRequest.StoreGeneration) {
			out = append(out, m)
		}
	}
	sortQueuedMessages(out)
	return out
}

// GetQueuedMessages returns all user messages with an apiRequest in "pending" state,
// ordered by (queueOrder ?? -1 ASC, created_at ASC).
func (s *MessageStore) GetQueuedMessages() []types.StoredMessage {
	all := s.GetApiRequestMessages()
	out := make([]types.StoredMessage, 0)
	for _, m := range all {
		if m.ApiRequest.State == "pending" {
			out = append(out, m)
		}
	}
	sortQueuedMessages(out)
	return out
}

// NextQueueOrder computes max(queueOrder across all messages, -1) + 1.
func (s *MessageStore) NextQueueOrder() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	maxOrder := -1
	for _, m := range s.messages {
		if m.ApiRequest != nil && m.ApiRequest.QueueOrder != nil && *m.ApiRequest.QueueOrder > maxOrder {
			maxOrder = *m.ApiRequest.QueueOrder
		}
	}
	return maxOrder + 1
}

// PopNextQueued selects the earliest pending queued request, durably marks it "running",
// and returns the updated message (or nil, nil if no pending requests exist).
func (s *MessageStore) PopNextQueued() (*types.StoredMessage, error) {
	queued := s.GetQueuedMessages()
	if len(queued) == 0 {
		return nil, nil
	}
	next := queued[0]
	if err := s.UpdateRequestState(next.ID, "running", nil); err != nil {
		return nil, err
	}
	updated, ok := s.GetByID(next.ID)
	if !ok {
		return nil, nil
	}
	return updated, nil
}

func sortQueuedMessages(msgs []types.StoredMessage) {
	sort.SliceStable(msgs, func(i, j int) bool {
		oi, oj := -1, -1
		if msgs[i].ApiRequest != nil && msgs[i].ApiRequest.QueueOrder != nil {
			oi = *msgs[i].ApiRequest.QueueOrder
		}
		if msgs[j].ApiRequest != nil && msgs[j].ApiRequest.QueueOrder != nil {
			oj = *msgs[j].ApiRequest.QueueOrder
		}
		if oi != oj {
			return oi < oj
		}
		return msgs[i].CreatedAt < msgs[j].CreatedAt
	})
}

// SaveQueueOrder durably assigns queueOrder = index (matching the position in ids) for every
// identified pending request in ids.
func (s *MessageStore) SaveQueueOrder(ids []string) error {
	type item struct {
		id      string
		request *types.StoredApiRequest
		index   int
	}
	s.mu.RLock()
	receipts := make([]item, 0, len(ids))
	for i, id := range ids {
		if msg, ok := s.indexByID[id]; ok && msg.ApiRequest != nil {
			receipts = append(receipts, item{id: id, request: msg.ApiRequest, index: i})
		}
	}
	s.mu.RUnlock()
	if len(receipts) == 0 {
		return nil
	}
	gen := receipts[0].request.StoreGeneration
	if gen == "" {
		return nil
	}

	return s.checkpoint(gen, func(_ any) (func() func(), error) {
		if err := s.AssertGeneration(gen); err != nil {
			return nil, err
		}
		s.mu.RLock()
		for _, r := range receipts {
			cur := s.indexByID[r.id]
			if cur == nil || cur.ApiRequest != r.request || r.request.State != "pending" {
				s.mu.RUnlock()
				return nil, ErrStoreGenerationChanged
			}
		}
		s.mu.RUnlock()

		return func() func() {
			previous := make([]*int, len(receipts))
			for i, r := range receipts {
				if r.request.QueueOrder != nil {
					cp := *r.request.QueueOrder
					previous[i] = &cp
				}
				idx := r.index
				r.request.QueueOrder = &idx
			}
			return func() {
				for i, r := range receipts {
					r.request.QueueOrder = previous[i]
				}
			}
		}, nil
	}, checkpointOptions{requirePublication: true})
}

// ReorderQueue is an alias for SaveQueueOrder.
func (s *MessageStore) ReorderQueue(ids []string) error {
	return s.SaveQueueOrder(ids)
}

func (s *MessageStore) checkpoint(
	generation string,
	prepare func(replyEpoch any) (func() func(), error),
	opts checkpointOptions,
) error {
	s.mu.RLock()
	if s.corruptHistory {
		s.mu.RUnlock()
		return ErrHistoryUnavailable
	}
	closedOrSuspended := s.retired || s.suspended || s.closed
	s.mu.RUnlock()
	if closedOrSuspended {
		return ErrStoreClosed
	}

	err := s.writer.ScheduleCheckpoint(func() error {
		if s.fs.beforeCheckpoint != nil {
			s.fs.beforeCheckpoint()
		}
		s.mu.RLock()
		retired := s.retired
		s.mu.RUnlock()
		if retired {
			return ErrStoreRetired
		}

		var rollback func()
		var recoveryGuard *generationMetadata
		var priorFile *os.File
		var retryWrite bool
		var directory string

		fail := func(err error, holdingProofMu bool) error {
			if rollback != nil {
				s.mu.Lock()
				rollback()
				s.mu.Unlock()
			}
			if errors.Is(err, ErrStoreGenerationChanged) && rollback == nil {
				return err
			}
			if holdingProofMu && recoveryGuard != nil && (retryWrite || (opts.newRequestID != "" && rollback == nil)) {
				checkpoint := &failedCheckpoint{newRequestID: opts.newRequestID, interruptedID: opts.interruptedID, guard: recoveryGuard}
				if priorFile != nil {
					if version, digest := s.rollbackDigest(priorFile, opts.interruptedID); version == recoveryGuard.Publication.File {
						checkpoint.priorHistory = digest
					}
				}
				s.rememberFailure(snapshotFailure{
					writer: s.writerID, directory: directory, generation: generation,
					checkpoint: checkpoint,
				})
				return err
			}
			s.LatchDeliveryLookup()
			// Best-effort recovery guard persistence; in-process latch remains closed regardless.
			if generation != "" {
				if curGen, gErr := s.readGenerationNoLock(); gErr == nil && curGen == generation {
					guard := recoveryGuard
					if guard == nil {
						guard = &generationMetadata{Generation: generation, Unconfirmed: true}
					}
					if guardBytes, mErr := marshalCompactNoEscape(guard); mErr == nil {
						_, _ = s.writeDurably(s.generationPath, string(guardBytes), false, true)
					}
				}
			}
			return err
		}

		directory, err := PathIdentity(filepath.Dir(s.storePath))
		if err != nil {
			return fail(err, false)
		}

		var metadata *generationMetadata
		if generation != "" {
			metadata, err = s.readGenerationMetadataNoLock()
			if err != nil {
				return fail(err, false)
			}
		}
		var previous *publicationMeta
		if metadata != nil {
			previous = metadata.Publication
		}
		if previous != nil && previous.Directory != directory {
			s.LatchDeliveryLookup()
		}
		canPublish := metadata != nil && metadata.Generation == generation && !metadata.Unconfirmed && !s.lookupUnavailable()
		if opts.requirePublication && !canPublish {
			return fail(ErrStoreGenerationChanged, false)
		}

		var replyEpoch any
		if canPublish {
			if previous != nil {
				if matched, _ := s.matchesPublication(previous); matched {
					replyEpoch = expectedReplyEpoch(previous)
				} else {
					replyEpoch = uuid.NewString()
				}
			} else {
				replyEpoch = uuid.NewString()
			}
		}

		var apply func() func()
		if prepare != nil {
			apply, err = prepare(replyEpoch)
			if err != nil {
				return fail(err, false)
			}
		}
		if canPublish && s.deliveryLookupLatched() {
			return fail(errors.New("Cannot confirm the active history scope"), false)
		}

		// Hold proofMu across Phase 1 -> apply -> durable messages.json -> Phase 2
		// so concurrent readers never observe the transient Phase-1 unconfirmed guard.
		s.proofMu.Lock()
		defer s.proofMu.Unlock()

		if canPublish {
			freshMeta, rErr := s.readGenerationMetadataNoLock()
			if rErr != nil {
				return fail(rErr, true)
			}
			if freshMeta == nil || freshMeta.Generation != generation || freshMeta.Unconfirmed || s.lookupUnavailable() {
				if opts.requirePublication {
					return fail(ErrStoreGenerationChanged, true)
				}
				canPublish = false
			} else {
				metadata = freshMeta
				previous = metadata.Publication
			}
		}

		var cancelled []string
		if metadata != nil && len(metadata.Cancelled) > 0 {
			cancelled = cloneStrings(metadata.Cancelled)
		}
		if opts.cancelID != "" {
			cancelled = append(cancelled, opts.cancelID)
		}

		if canPublish {
			// A failed confirmation can leave the new file at the active path.
			// Keep the previous inode available until this checkpoint finishes.
			if (opts.newRequestID != "" || opts.retryWrite) && previous != nil {
				if f, err := os.Open(s.storePath); err == nil {
					priorFile = f
					defer f.Close()
				}
			}
			recoveryGuard = &generationMetadata{
				Generation:  metadata.Generation,
				Publication: previous,
				Unconfirmed: true,
				Cancelled:   cancelled,
			}
			guardJSON, mErr := marshalCompactNoEscape(recoveryGuard)
			if mErr != nil {
				return fail(mErr, true)
			}
			if _, wErr := s.writeDurably(s.generationPath, string(guardJSON), false, true); wErr != nil {
				retryWrite = opts.retryWrite
				return fail(wErr, true)
			}
		}

		s.mu.Lock()
		if apply != nil {
			rollback = apply()
		}
		jsonBytes, mErr := marshalIndentNoEscape(s.messages)
		digest := s.attributionDigestLocked()
		snapSeq := s.writeSeq
		s.mu.Unlock()
		if mErr != nil {
			return fail(mErr, true)
		}

		payload := string(jsonBytes)
		if s.opts.EncryptionKey != "" {
			payload, err = crypto.EncryptData(payload, s.opts.EncryptionKey)
			if err != nil {
				return fail(err, true)
			}
		}

		file, err := s.writeDurably(s.storePath, payload, canPublish, true)
		if err != nil {
			retryWrite = opts.retryWrite
			return fail(err, true)
		}
		s.mu.Lock()
		if snapSeq > s.flushedSeq {
			s.flushedSeq = snapSeq
		}
		s.mu.Unlock()

		if canPublish {
			pubOK, pubErr := s.matchesPublication(&publicationMeta{File: file, Directory: directory})
			curGen, genErr := s.readGenerationNoLock()
			if pubErr != nil || genErr != nil || file == "" || !pubOK || curGen != generation {
				return fail(errors.New("Cannot confirm the active history publication"), true)
			}
			epochStr, _ := replyEpoch.(string)
			s.mu.RLock()
			digests := s.receiptDigestsLocked(metadata.Generation)
			s.mu.RUnlock()
			pub := &publicationMeta{
				File:          file,
				Directory:     directory,
				Epoch:         epochStr,
				ReceiptStates: &digests,
			}
			confirmed := generationMetadata{
				Generation:  generation,
				Publication: pub,
				Cancelled:   cancelled,
			}
			confirmedJSON, mErr := marshalCompactNoEscape(confirmed)
			if mErr != nil {
				return fail(mErr, true)
			}
			// History and directory are already synced. Omit dir sync on the final proof rename
			// so a post-proof dir sync failure can never reject an exposed settlement.
			if _, wErr := s.writeDurably(s.generationPath, string(confirmedJSON), false, false); wErr != nil {
				retryWrite = opts.retryWrite
				return fail(wErr, true)
			}
			s.attributionFile, s.attributionDigest = file, digest
		}
		return nil
	})
	if err != nil {
		// Preserve any independently scheduled debounced write whose timer was cancelled by ScheduleCheckpoint.
		s.rearmIfDirty()
		return err
	}
	return nil
}

// Quiesce flushes pending message writes and suspends future scheduled writes until Resume or Retire.
func (s *MessageStore) Quiesce() error {
	s.schedMu.Lock()
	s.mu.Lock()
	if s.closed || s.retired {
		s.suspended = true
		s.mu.Unlock()
		s.schedMu.Unlock()
		return nil
	}
	dirty := s.writeSeq > s.flushedSeq
	s.suspended = true
	s.mu.Unlock()
	s.schedMu.Unlock()

	if dirty {
		return s.writer.Flush(false)
	}
	return s.writer.Drain(false)
}

// Resume re-enables scheduled writes after a rolled-back retirement.
func (s *MessageStore) Resume() {
	s.schedMu.Lock()
	s.mu.Lock()
	if !s.retired && !s.closed {
		s.suspended = false
	}
	s.mu.Unlock()
	s.schedMu.Unlock()
}

// Retire permanently fences this store against further writes and clears its process latch entry.
func (s *MessageStore) Retire() {
	s.schedMu.Lock()
	s.mu.Lock()
	s.retired = true
	s.suspended = true
	s.mu.Unlock()
	s.writer.Retire()
	s.schedMu.Unlock()

	key := canonicalStorePath(s.storePath)
	unavailablePathsMu.Lock()
	delete(unavailablePaths, key)
	unavailablePathsMu.Unlock()
}

// Retired reports whether this store is closed for good, because its conversation was deleted or erased.
func (s *MessageStore) Retired() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.retired
}

// Close flushes pending writes and stops the background writer goroutine.
func (s *MessageStore) Close() error {
	_ = s.Flush(false)

	s.schedMu.Lock()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		s.schedMu.Unlock()
		return nil
	}
	s.closed = true
	s.retired = true
	s.suspended = true
	s.mu.Unlock()
	s.writer.Retire()
	s.schedMu.Unlock()

	s.writer.Close()
	return nil
}

func (s *MessageStore) rebuildIndexLocked() {
	s.indexByID = make(map[string]*types.StoredMessage, len(s.messages))
	s.containsAttribution = false
	for _, msg := range s.messages {
		s.indexByID[msg.ID] = msg
		if !s.containsAttribution && hasAttribution(msg) {
			s.containsAttribution = true
		}
	}
}
