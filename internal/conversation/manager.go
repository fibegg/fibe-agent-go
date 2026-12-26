package conversation

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/logger"
	"github.com/fibegg/fibe-agent-go/internal/persistence"
	"github.com/fibegg/fibe-agent-go/internal/stores"
	"github.com/fibegg/fibe-agent-go/internal/types"
	"github.com/google/uuid"
)

const (
	TurnMarkerFile           = "turn-in-progress.json"
	InterruptedTurnNotice    = "My last reply was cut off because the Agent restarted. Send your message again to continue."
	DefaultConversationID    = "default"
	DefaultConversationTitle = "Default"
	InboxConversationID      = "inbox"
	InboxConversationTitle   = "INBOX"

	registrationFile = ".conversation.json"
	retiredPrefix    = ".retired-conversation-"
)

// historyFiles hold what was said in a conversation.
var historyFiles = []string{"messages.json", "messages.previous.json", "activity.json", "raw-providers.json"}

var (
	// ExternalConversationIDPattern validates 1-128 URL-safe external conversation IDs.
	ExternalConversationIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)

	retiredUUIDPattern   = regexp.MustCompile(`^[0-9a-f-]{36}$`)
	sanitizeInvalidRe    = regexp.MustCompile(`[^a-zA-Z0-9_-]`)
	sanitizeUnderscoreRe = regexp.MustCompile(`_+`)
)

// SanitizeConversationID sanitizes legacy root default conversation IDs
// (replaces non-[a-zA-Z0-9_-] with '_', collapses '_+', trims leading/trailing '_', defaults to "default").
func SanitizeConversationID(id string) string {
	s := sanitizeInvalidRe.ReplaceAllString(id, "_")
	s = sanitizeUnderscoreRe.ReplaceAllString(s, "_")
	s = strings.Trim(s, "_")
	if s == "" {
		return DefaultConversationID
	}
	return s
}

// Options configures ConversationManager.
type Options struct {
	DataDir         string
	DefaultConvDir  string
	EncryptionKey   string
	DefaultModel    string
	DefaultModelFn  func() string
	DefaultEffort   string
	DefaultEffortFn func() string
	AgentModeStore  *stores.AgentModeStore
	MountInfoPath   string
}

// ConversationDataDirProvider exposes directory paths for a conversation to provider strategies.
type ConversationDataDirProvider struct {
	GetConversationDataDir        func() string
	GetDefaultConversationDataDir func() string
	GetConversationID             func() string
}

// ConversationBundle groups per-conversation metadata and stores.
// MessageStore and ActivityStore are initialized with the bundle; ModelStore and EffortStore
// are lazily created per conversation on first access; AgentModeStore is shared globally at DataDir/mode.json.
type ConversationBundle struct {
	Meta          types.ConversationMeta
	Dir           string
	MessageStore  *stores.MessageStore
	ActivityStore *stores.ActivityStore

	registrationID string // durable publication paired with the cached index row
	storeMu        sync.Mutex
	modelStore     *stores.ModelStore
	effortStore    *stores.EffortStore
	agentModeStore *stores.AgentModeStore
	managerOpts    Options
}

// ModelStore returns the conversation's ModelStore, initializing it lazily on first access.
func (b *ConversationBundle) ModelStore() *stores.ModelStore {
	b.storeMu.Lock()
	defer b.storeMu.Unlock()
	if b.modelStore == nil {
		b.modelStore = stores.NewModelStore(stores.ModelStoreOptions{
			DataDir:        b.Dir,
			EncryptionKey:  b.managerOpts.EncryptionKey,
			DefaultModel:   b.managerOpts.DefaultModel,
			DefaultModelFn: b.managerOpts.DefaultModelFn,
		})
	}
	return b.modelStore
}

// EffortStore returns the conversation's EffortStore, initializing it lazily on first access.
func (b *ConversationBundle) EffortStore() *stores.EffortStore {
	b.storeMu.Lock()
	defer b.storeMu.Unlock()
	if b.effortStore == nil {
		b.effortStore = stores.NewEffortStore(stores.EffortStoreOptions{
			DataDir:         b.Dir,
			EncryptionKey:   b.managerOpts.EncryptionKey,
			DefaultEffort:   b.managerOpts.DefaultEffort,
			DefaultEffortFn: b.managerOpts.DefaultEffortFn,
		})
	}
	return b.effortStore
}

// AgentModeStore returns the shared global AgentModeStore (backed by <DataDir>/mode.json).
func (b *ConversationBundle) AgentModeStore() *stores.AgentModeStore {
	return b.agentModeStore
}

func (b *ConversationBundle) storedModelIfPresent() string {
	b.storeMu.Lock()
	ms := b.modelStore
	b.storeMu.Unlock()
	if ms != nil {
		return ms.Stored()
	}
	if _, err := os.Stat(filepath.Join(b.Dir, "model.json")); err != nil {
		return ""
	}
	return b.ModelStore().Stored()
}

func (b *ConversationBundle) storedEffortIfPresent() string {
	b.storeMu.Lock()
	es := b.effortStore
	b.storeMu.Unlock()
	if es != nil {
		return es.Stored()
	}
	if _, err := os.Stat(filepath.Join(b.Dir, "effort.json")); err != nil {
		return ""
	}
	return b.EffortStore().Stored()
}

func (b *ConversationBundle) closeAuxiliaryStores() {
	b.storeMu.Lock()
	ms := b.modelStore
	es := b.effortStore
	b.modelStore = nil
	b.effortStore = nil
	b.storeMu.Unlock()
	if ms != nil {
		_ = ms.Close()
	}
	if es != nil {
		_ = es.Close()
	}
}

type persistedConversationMeta struct {
	RegistrationID  string `json:"registrationId,omitempty"`
	ID              string `json:"id"`
	Title           string `json:"title"`
	CreatedAt       string `json:"createdAt"`
	LastMessageAt   string `json:"lastMessageAt"`
	Readonly        bool   `json:"readonly"`
	System          bool   `json:"system"`
	HiddenWhenEmpty bool   `json:"hiddenWhenEmpty"`
}

func (b *ConversationBundle) persistedMeta() persistedConversationMeta {
	m := b.Meta
	return persistedConversationMeta{
		RegistrationID:  b.registrationID,
		ID:              m.ID,
		Title:           m.Title,
		CreatedAt:       m.CreatedAt,
		LastMessageAt:   m.LastMessageAt,
		Readonly:        m.Readonly,
		System:          m.System,
		HiddenWhenEmpty: m.HiddenWhenEmpty,
	}
}

func fromPersistedMeta(p persistedConversationMeta) types.ConversationMeta {
	return types.ConversationMeta{
		ID:              p.ID,
		Title:           p.Title,
		CreatedAt:       p.CreatedAt,
		LastMessageAt:   p.LastMessageAt,
		Readonly:        p.Readonly,
		System:          p.System,
		HiddenWhenEmpty: p.HiddenWhenEmpty,
	}
}

type conversationTombstone struct {
	ID           string `json:"id"`
	Dir          string `json:"dir"`
	TombstonedAt string `json:"tombstonedAt"`
}

type turnMarker struct {
	StartedAt     string `json:"startedAt"`
	UserMessageID string `json:"userMessageId,omitempty"`
}

// managerFSOps enables targeted fault injection in package conversation unit tests.
type managerFSOps struct {
	rename    func(oldpath, newpath string) error
	syncDir   func(dir string) error
	removeAll func(path string) error
	unlink    func(path string) error
	rmdir     func(path string) error
}

func defaultManagerFSOps() managerFSOps {
	return managerFSOps{
		rename:    os.Rename,
		syncDir:   persistence.SyncDir,
		removeAll: os.RemoveAll,
		unlink:    os.Remove,
		rmdir:     os.Remove,
	}
}

// ConversationManager manages default, inbox, and named conversations on disk.
type ConversationManager struct {
	opts             Options
	log              *logger.Logger
	defaultConvDir   string
	conversationsDir string
	indexPath        string
	tombstonesPath   string
	indexWriter      *persistence.SequentialJSONWriter
	fs               managerFSOps

	agentModeStore     *stores.AgentModeStore
	ownsAgentModeStore bool

	schedMu    sync.Mutex
	mu         sync.RWMutex
	bundles    map[string]*ConversationBundle
	retiring   map[string]chan struct{}
	retryTimer *time.Timer
	indexSeq   uint64
	indexFlush uint64
	closed     bool
}

// Manager is an alias for ConversationManager.
type Manager = ConversationManager

// Bundle is an alias for ConversationBundle.
type Bundle = ConversationBundle

func isoNow() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
}

func marshalCompactNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	b := buf.Bytes()
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	return b, nil
}

// NewConversationManager initializes a ConversationManager, loading index.json,
// durable .conversation.json registrations, ensuring default and inbox conversations,
// reconciling legacy tombstones, and retrying retired directory cleanup.
func NewConversationManager(opts Options) (*ConversationManager, error) {
	if opts.DataDir == "" {
		return nil, errors.New("DataDir is required")
	}
	defaultDir := opts.DefaultConvDir
	if defaultDir == "" {
		defaultDir = filepath.Join(opts.DataDir, DefaultConversationID)
	}
	convDir := filepath.Join(opts.DataDir, "conversations")
	if err := os.MkdirAll(convDir, 0o755); err != nil {
		return nil, err
	}

	modeStore := opts.AgentModeStore
	ownsMode := false
	if modeStore == nil {
		modeStore = stores.NewAgentModeStore(stores.AgentModeStoreOptions{
			DataDir:       opts.DataDir,
			EncryptionKey: opts.EncryptionKey,
		})
		ownsMode = true
	}

	m := &ConversationManager{
		opts:               opts,
		log:                logger.New("ConversationManagerService"),
		defaultConvDir:     defaultDir,
		conversationsDir:   convDir,
		indexPath:          filepath.Join(convDir, "index.json"),
		tombstonesPath:     filepath.Join(convDir, "tombstones.json"),
		fs:                 defaultManagerFSOps(),
		agentModeStore:     modeStore,
		ownsAgentModeStore: ownsMode,
		bundles:            make(map[string]*ConversationBundle),
		retiring:           make(map[string]chan struct{}),
	}

	m.indexWriter = persistence.NewSequentialJSONWriter(persistence.Options{
		FilePath:      m.indexPath,
		Debounce:      300 * time.Millisecond,
		EncryptionKey: "",
		GetSnapshot: func() any {
			m.mu.Lock()
			out := make([]persistedConversationMeta, 0, len(m.bundles))
			for _, b := range m.bundles {
				out = append(out, b.persistedMeta())
			}
			m.indexFlush = m.indexSeq
			m.mu.Unlock()
			return out
		},
	})

	m.loadIndex()
	m.loadRegistrations()
	if err := m.ensureDefaultConversation(); err != nil {
		_ = m.Close()
		return nil, err
	}

	// Legacy tombstones name live paths without incarnation identity: preserve them on disk,
	// dropping only entries that now have a live owner again.
	legacy := m.readTombstones()
	if len(legacy) > 0 {
		m.mu.RLock()
		reserved := make([]conversationTombstone, 0, len(legacy))
		for _, entry := range legacy {
			if _, live := m.bundles[entry.ID]; !live {
				reserved = append(reserved, entry)
			}
		}
		m.mu.RUnlock()
		if len(reserved) != len(legacy) {
			m.writeTombstones(reserved)
		}
	}

	if m.retryRetiredCleanup() > 0 {
		m.scheduleTombstoneRetry()
	}

	return m, nil
}

// NewManager is an alias for NewConversationManager.
func NewManager(opts Options) (*ConversationManager, error) {
	return NewConversationManager(opts)
}

// ModelStore returns the default conversation's ModelStore.
func (m *ConversationManager) ModelStore() *stores.ModelStore {
	b, err := m.GetOrCreate(DefaultConversationID)
	if err != nil || b == nil {
		return nil
	}
	return b.ModelStore()
}

// EffortStore returns the default conversation's EffortStore.
func (m *ConversationManager) EffortStore() *stores.EffortStore {
	b, err := m.GetOrCreate(DefaultConversationID)
	if err != nil || b == nil {
		return nil
	}
	return b.EffortStore()
}

// AgentModeStore returns the shared global AgentModeStore.
func (m *ConversationManager) AgentModeStore() *stores.AgentModeStore {
	return m.agentModeStore
}

// FlushIndex waits for any scheduled index.json write to complete.
func (m *ConversationManager) FlushIndex() error {
	m.mu.RLock()
	closed := m.closed
	dirty := m.indexSeq > m.indexFlush
	m.mu.RUnlock()
	if closed {
		return nil
	}
	if dirty {
		return m.indexWriter.Flush(false)
	}
	return m.indexWriter.ScheduleCheckpoint(func() error { return nil })
}

// Close flushes index.json and shuts down all conversation stores and timers cleanly.
func (m *ConversationManager) Close() error {
	_ = m.FlushIndex()

	m.schedMu.Lock()
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		m.schedMu.Unlock()
		return nil
	}
	m.closed = true
	if m.retryTimer != nil {
		m.retryTimer.Stop()
		m.retryTimer = nil
	}
	bundles := make([]*ConversationBundle, 0, len(m.bundles))
	for _, b := range m.bundles {
		bundles = append(bundles, b)
	}
	m.mu.Unlock()
	m.indexWriter.Retire()
	m.schedMu.Unlock()

	m.indexWriter.Close()

	var wg sync.WaitGroup
	for _, b := range bundles {
		bundle := b
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = bundle.MessageStore.Close()
			_ = bundle.ActivityStore.Close()
			bundle.closeAuxiliaryStores()
		}()
	}
	wg.Wait()

	if m.ownsAgentModeStore && m.agentModeStore != nil {
		_ = m.agentModeStore.Close()
	}
	return nil
}

// List returns visible conversations enriched with messageCount, sorted descending by lastMessageAt.
func (m *ConversationManager) List() []types.ConversationMeta {
	m.mu.RLock()
	result := make([]types.ConversationMeta, 0, len(m.bundles))
	for _, b := range m.bundles {
		meta := m.enrichedMetaLocked(b)
		if meta.HiddenWhenEmpty && meta.MessageCount == 0 {
			continue
		}
		result = append(result, meta)
	}
	m.mu.RUnlock()

	sort.SliceStable(result, func(i, j int) bool {
		if result[i].LastMessageAt != result[j].LastMessageAt {
			return result[i].LastMessageAt > result[j].LastMessageAt
		}
		return result[i].ID < result[j].ID
	})
	return result
}

// Get returns the live ConversationBundle for id, or nil if it does not exist.
func (m *ConversationManager) Get(id string) *ConversationBundle {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.bundles[id]
}

// IsRetiring reports whether id is currently being retired/deleted.
func (m *ConversationManager) IsRetiring(id string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, ok := m.retiring[id]
	return ok
}

// WaitForRetirement returns a channel closed when an in-progress retirement of id finishes,
// or nil if id is not currently retiring.
func (m *ConversationManager) WaitForRetirement(id string) <-chan struct{} {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.retiring[id]
}

// GetOrCreate returns the existing bundle for id or creates a new one. A protected conversation that is being
// erased comes back empty, so the call waits for that.
func (m *ConversationManager) GetOrCreate(id string) (*ConversationBundle, error) {
	for {
		if existing := m.Get(id); existing != nil {
			return existing, nil
		}
		erased := m.WaitForRetirement(id)
		if erased == nil || !isProtected(id) {
			return m.createBundle(id, nil, false)
		}
		<-erased
	}
}

// Messages returns all messages for id (auto-creating default/inbox if needed, erroring for unknown named IDs).
func (m *ConversationManager) Messages(id string) ([]types.StoredMessage, error) {
	b, err := m.requireExistingOrDefault(id)
	if err != nil {
		return nil, err
	}
	return b.MessageStore.All(), nil
}

// Activities returns all activities for id (auto-creating default/inbox if needed, erroring for unknown named IDs).
func (m *ConversationManager) Activities(id string) ([]types.StoredActivityEntry, error) {
	b, err := m.requireExistingOrDefault(id)
	if err != nil {
		return nil, err
	}
	return b.ActivityStore.All(), nil
}

// DataDirProvider builds a ConversationDataDirProvider for id.
func (m *ConversationManager) DataDirProvider(id string) ConversationDataDirProvider {
	return ConversationDataDirProvider{
		GetConversationDataDir:        func() string { return m.convDir(id) },
		GetDefaultConversationDataDir: func() string { return m.defaultConvDir },
		GetConversationID:             func() string { return id },
	}
}

// DataDirFor returns the on-disk directory path for conversation id.
func (m *ConversationManager) DataDirFor(id string) string {
	return m.convDir(id)
}

// Create creates a new UUID conversation with an optional title (default "New chat").
func (m *ConversationManager) Create(title ...string) (types.ConversationMeta, error) {
	t := ""
	if len(title) > 0 {
		t = title[0]
	}
	return m.CreateWithID(uuid.NewString(), t)
}

// CreateWithID idempotently creates a conversation with a caller-provided URL-safe ID.
func (m *ConversationManager) CreateWithID(id string, title ...string) (types.ConversationMeta, error) {
	normalizedID := strings.TrimSpace(id)
	if !ExternalConversationIDPattern.MatchString(normalizedID) {
		return types.ConversationMeta{}, errors.New("conversation id must be 1-128 URL-safe characters")
	}
	hasTitle := len(title) > 0
	rawTitle := ""
	if hasTitle {
		rawTitle = title[0]
	}

	m.mu.Lock()
	if existing, ok := m.bundles[normalizedID]; ok {
		changed := false
		if !isProtected(normalizedID) && strings.TrimSpace(rawTitle) != "" {
			if err := m.registerTitleLocked(existing, strings.TrimSpace(rawTitle)); err != nil {
				m.mu.Unlock()
				return types.ConversationMeta{}, err
			}
			changed = true
		}
		enriched := m.enrichedMetaLocked(existing)
		m.mu.Unlock()
		if changed {
			m.scheduleIndexFlush()
		}
		return enriched, nil
	}
	m.mu.Unlock()

	now := isoNow()
	resolvedTitle := "New chat"
	if hasTitle && rawTitle != "" {
		resolvedTitle = rawTitle
	}
	meta := persistedConversationMeta{
		ID:              normalizedID,
		Title:           resolvedTitle,
		CreatedAt:       now,
		LastMessageAt:   now,
		Readonly:        false,
		System:          false,
		HiddenWhenEmpty: false,
	}
	bundle, err := m.createBundle(normalizedID, &meta, false)
	if err != nil {
		return types.ConversationMeta{}, err
	}
	m.log.Log(fmt.Sprintf("Conversation created: %s", normalizedID))

	m.mu.RLock()
	enriched := m.enrichedMetaLocked(bundle)
	m.mu.RUnlock()
	return enriched, nil
}

// registerTitleLocked publishes a new registration before acknowledging a create
// or rename. Its ID changes even when two publications share a timestamp.
func (m *ConversationManager) registerTitleLocked(bundle *ConversationBundle, title string) error {
	if m.closed || m.retiring[bundle.Meta.ID] != nil {
		return errors.New("conversation no longer writable")
	}
	next := bundle.persistedMeta()
	next.RegistrationID = uuid.NewString()
	next.Title = title
	if err := m.writeRegistrationDurably(bundle.Dir, next); err != nil {
		return err
	}
	bundle.registrationID = next.RegistrationID
	bundle.Meta.Title = title
	return nil
}

// SetTitle returns true only after a non-protected conversation's title is saved.
func (m *ConversationManager) SetTitle(id, title string) bool {
	if isProtected(id) {
		return false
	}
	m.mu.Lock()
	bundle, ok := m.bundles[id]
	if !ok {
		m.mu.Unlock()
		return false
	}
	err := m.registerTitleLocked(bundle, title)
	m.mu.Unlock()
	if err != nil {
		m.log.Warn(fmt.Sprintf("Failed to save conversation title for %s: %v", id, err))
		return false
	}

	m.scheduleIndexFlush()
	return true
}

// UpdateTitle is an alias for SetTitle.
func (m *ConversationManager) UpdateTitle(id, title string) bool {
	return m.SetTitle(id, title)
}

// Touch updates lastMessageAt on an existing conversation and schedules an index flush.
func (m *ConversationManager) Touch(id string) {
	m.mu.Lock()
	bundle, ok := m.bundles[id]
	if !ok {
		m.mu.Unlock()
		return
	}
	bundle.Meta.LastMessageAt = isoNow()
	m.mu.Unlock()

	m.scheduleIndexFlush()
}

// GetClaudeSessionMarker reads .claude_session (with legacy claude_workspace fallback for default).
func (m *ConversationManager) GetClaudeSessionMarker(id string) string {
	if v := readSessionMarker(filepath.Join(m.convDir(id), ".claude_session")); v != "" {
		return v
	}
	if id == DefaultConversationID {
		return readSessionMarker(filepath.Join(m.claudeWorkspaceDir(id), ".claude_session"))
	}
	return ""
}

// SetClaudeSessionMarker writes or clears .claude_session (clearing legacy workspace marker for default).
func (m *ConversationManager) SetClaudeSessionMarker(id string, sessionID string) bool {
	dir := m.convDir(id)
	markerPath := filepath.Join(dir, ".claude_session")
	trimmed := strings.TrimSpace(sessionID)
	if trimmed != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			m.log.Warn(fmt.Sprintf("Failed to update Claude session marker for %s: %v", id, err))
			return false
		}
		if err := os.WriteFile(markerPath, []byte(trimmed), 0o644); err != nil {
			m.log.Warn(fmt.Sprintf("Failed to update Claude session marker for %s: %v", id, err))
			return false
		}
		return true
	}

	if err := os.Remove(markerPath); err != nil && !os.IsNotExist(err) {
		m.log.Warn(fmt.Sprintf("Failed to update Claude session marker for %s: %v", id, err))
		return false
	}
	if id == DefaultConversationID {
		legacyPath := filepath.Join(m.claudeWorkspaceDir(id), ".claude_session")
		if err := os.Remove(legacyPath); err != nil && !os.IsNotExist(err) {
			m.log.Warn(fmt.Sprintf("Failed to update Claude session marker for %s: %v", id, err))
			return false
		}
	}
	return true
}

// Delete retires a non-protected conversation atomically, runs beforeCleanup, and deletes its directory.
func (m *ConversationManager) Delete(id string, beforeCleanup func()) bool {
	if isProtected(id) {
		return false
	}
	retired, ok := m.retireBundle(id, beforeCleanup, nil)
	if !ok {
		return false
	}
	if !m.removeConversationDir(id, retired) {
		m.scheduleTombstoneRetry()
	}
	m.log.Log(fmt.Sprintf("Conversation deleted: %s", id))
	return true
}

// EraseDefault erases the default conversation in place without renaming its root directory,
// respecting mount points and bind-mount sources from /proc/self/mountinfo and EBUSY responses.
func (m *ConversationManager) EraseDefault(beforeCleanup func()) bool {
	var mounts MountTable
	cleared := false
	_, ok := m.retireBundle(DefaultConversationID, beforeCleanup, func(dir string) {
		mounts = ReadMountTable(m.opts.MountInfoPath)
		realDir, err := filepath.EvalSymlinks(dir)
		if err != nil {
			realDir = dir
		}
		// The history first: after a crash in between, none of it may be loaded again.
		for _, name := range historyFiles {
			if p := filepath.Join(realDir, name); !mounts.IsMountPoint(p) {
				_ = m.fs.unlink(p)
			}
		}
		syncErr := m.fs.syncDir(realDir)
		if syncErr != nil {
			m.log.Warn(fmt.Sprintf("Failed to save the erasure of %s: %v", realDir, syncErr))
		}
		cleared = m.clearInPlace(realDir, mounts) && syncErr == nil
	})
	if !ok {
		return false
	}
	if err := m.ensureDefaultConversation(); err != nil {
		m.log.Warn(fmt.Sprintf("Failed to recreate default conversation after erasure: %v", err))
		return false
	}
	retiredCleared := m.clearRetiredDefault(mounts)
	return retiredCleared && cleared
}

// retireBundle closes a conversation for good. It moves the directory away, or, when eraseInPlace is given, runs that
// while nobody can load the conversation again.
func (m *ConversationManager) retireBundle(id string, beforeCleanup func(), eraseInPlace func(dir string)) (string, bool) {
	inPlace := eraseInPlace != nil
	m.mu.Lock()
	bundle, exists := m.bundles[id]
	_, alreadyRetiring := m.retiring[id]
	if !exists || alreadyRetiring {
		m.mu.Unlock()
		return "", false
	}
	done := make(chan struct{})
	m.retiring[id] = done
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		if m.bundles[id] == bundle {
			bundle.MessageStore.Resume()
			bundle.ActivityStore.Resume()
		}
		delete(m.retiring, id)
		m.mu.Unlock()
		close(done)
	}()

	var qwg sync.WaitGroup
	qwg.Add(2)
	go func() {
		defer qwg.Done()
		_ = bundle.MessageStore.Quiesce()
	}()
	go func() {
		defer qwg.Done()
		_ = bundle.ActivityStore.Quiesce()
	}()
	qwg.Wait()

	dir := m.convDir(id)
	parent := filepath.Dir(dir)
	retired := dir
	if !inPlace {
		retired = filepath.Join(parent, retiredPrefixFor(id)+uuid.NewString())
	}

	moved := false
	if !inPlace {
		if err := m.fs.rename(dir, retired); err != nil {
			m.log.Warn(fmt.Sprintf("Failed to retire conversation %s: %v", id, err))
			return "", false
		}
		moved = true
		if err := m.fs.syncDir(parent); err != nil {
			// Roll back directory rename so the live bundle, history, and generation stay intact.
			rollbackErr := m.fs.rename(retired, dir)
			if rollbackErr == nil {
				rollbackErr = m.fs.syncDir(parent)
			}
			if rollbackErr != nil {
				if _, statErr := os.Stat(dir); os.IsNotExist(statErr) {
					bundle.MessageStore.Retire()
					bundle.ActivityStore.Retire()
					m.mu.Lock()
					delete(m.bundles, id)
					m.mu.Unlock()
					_ = bundle.MessageStore.Close()
					_ = bundle.ActivityStore.Close()
					bundle.closeAuxiliaryStores()
					m.scheduleTombstoneRetry()
				}
			}
			_ = moved
			m.log.Warn(fmt.Sprintf("Failed to retire conversation %s: %v", id, err))
			return "", false
		}
	}

	// Retired stores refuse every subsequent write, fencing in-place directories as well.
	bundle.MessageStore.Retire()
	bundle.ActivityStore.Retire()

	if beforeCleanup != nil {
		func() {
			defer func() {
				if r := recover(); r != nil {
					m.log.Warn(fmt.Sprintf("Failed to interrupt retired conversation %s: %v", id, r))
				}
			}()
			beforeCleanup()
		}()
	}

	m.mu.Lock()
	delete(m.bundles, id)
	m.mu.Unlock()

	_ = bundle.MessageStore.Close()
	_ = bundle.ActivityStore.Close()
	bundle.closeAuxiliaryStores()

	if inPlace {
		eraseInPlace(dir)
	}

	m.scheduleIndexFlush()
	return retired, true
}

func retiredPrefixFor(id string) string {
	return retiredPrefix + base64.RawURLEncoding.EncodeToString([]byte(id)) + "."
}

func (m *ConversationManager) convDir(id string) string {
	if id == DefaultConversationID {
		return m.defaultConvDir
	}
	return filepath.Join(m.conversationsDir, id)
}

func (m *ConversationManager) claudeWorkspaceDir(id string) string {
	return filepath.Join(m.convDir(id), "claude_workspace")
}

func (m *ConversationManager) turnMarkerPath(id string) string {
	return filepath.Join(m.convDir(id), TurnMarkerFile)
}

// MarkTurnStarted writes an atomic turn-in-progress.json marker for id.
func (m *ConversationManager) MarkTurnStarted(id string, userMessageID ...string) {
	uid := ""
	if len(userMessageID) > 0 {
		uid = userMessageID[0]
	}
	dir := m.convDir(id)
	markerPath := m.turnMarkerPath(id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		m.log.Warn(fmt.Sprintf("Could not write turn marker for %s: %v", id, err))
		return
	}
	payload, err := marshalCompactNoEscape(turnMarker{
		StartedAt:     isoNow(),
		UserMessageID: uid,
	})
	if err != nil {
		m.log.Warn(fmt.Sprintf("Could not write turn marker for %s: %v", id, err))
		return
	}
	tmp := fmt.Sprintf("%s.%d.%s.tmp", markerPath, os.Getpid(), uuid.NewString())
	if err := os.WriteFile(tmp, payload, 0o644); err != nil {
		m.log.Warn(fmt.Sprintf("Could not write turn marker for %s: %v", id, err))
		return
	}
	if err := os.Rename(tmp, markerPath); err != nil {
		_ = os.Remove(tmp)
		m.log.Warn(fmt.Sprintf("Could not write turn marker for %s: %v", id, err))
	}
}

// ClearTurnMarker removes turn-in-progress.json for id if present.
func (m *ConversationManager) ClearTurnMarker(id string) {
	if err := os.Remove(m.turnMarkerPath(id)); err != nil && !os.IsNotExist(err) {
		m.log.Warn(fmt.Sprintf("Could not clear turn marker for %s: %v", id, err))
	}
}

// ReconcileInterruptedPublications runs ReconcileInterruptedPublication across default, inbox,
// and all loaded conversations before RecoverInterruptedTurns.
func (m *ConversationManager) ReconcileInterruptedPublications() map[string]error {
	m.mu.RLock()
	ids := make([]string, 0, len(m.bundles))
	for id := range m.bundles {
		ids = append(ids, id)
	}
	m.mu.RUnlock()

	errs := make(map[string]error)
	for _, id := range ids {
		b := m.Get(id)
		if b == nil {
			continue
		}
		if err := b.MessageStore.ReconcileInterruptedPublication(); err != nil {
			errs[id] = err
		}
	}
	return errs
}

// RecoverInterruptedTurns appends InterruptedTurnNotice to every conversation with an active
// turn-in-progress.json marker whose identified request is not already durably completed or failed.
func (m *ConversationManager) RecoverInterruptedTurns() ([]string, error) {
	m.mu.RLock()
	type entry struct {
		id     string
		bundle *ConversationBundle
	}
	snapshot := make([]entry, 0, len(m.bundles))
	for id, b := range m.bundles {
		snapshot = append(snapshot, entry{id: id, bundle: b})
	}
	m.mu.RUnlock()

	recovered := make([]string, 0)
	for _, item := range snapshot {
		markerPath := m.turnMarkerPath(item.id)
		if _, err := os.Stat(markerPath); err != nil {
			continue
		}
		var userMessageID string
		if raw, err := os.ReadFile(markerPath); err == nil {
			var parsed turnMarker
			if json.Unmarshal(raw, &parsed) == nil {
				userMessageID = parsed.UserMessageID
			}
		}
		if userMessageID != "" {
			if msg, ok := item.bundle.MessageStore.GetByID(userMessageID); ok &&
				msg.ApiRequest != nil && msg.ApiRequest.StoreGeneration != "" {
				if state, committed := item.bundle.MessageStore.GetCommittedRequestState(
					userMessageID,
					msg.ApiRequest.StoreGeneration,
					item.id,
				); committed && (state.ExecutionState == "completed" || state.ExecutionState == "failed") {
					m.ClearTurnMarker(item.id)
					continue
				}
			}
		}

		item.bundle.MessageStore.AddSimple("assistant", InterruptedTurnNotice)
		if err := item.bundle.MessageStore.Flush(true); err != nil {
			m.log.Warn(fmt.Sprintf("Could not record interrupted turn for %s: %v", item.id, err))
			continue
		}
		m.ClearTurnMarker(item.id)
		m.Touch(item.id)
		recovered = append(recovered, item.id)
	}
	return recovered, nil
}

func (m *ConversationManager) createBundle(
	id string,
	meta *persistedConversationMeta,
	restoring bool,
) (*ConversationBundle, error) {
	dir := m.convDir(id)

	m.mu.RLock()
	_, retiring := m.retiring[id]
	existingIDs := make([]string, 0, len(m.bundles))
	for k := range m.bundles {
		existingIDs = append(existingIDs, k)
	}
	m.mu.RUnlock()

	if retiring {
		return nil, errors.New("Conversation directory is pending removal")
	}
	if !restoring {
		for _, entry := range m.readTombstones() {
			if entry.ID == id || (entry.Dir == m.convDir(entry.ID) && stores.SameDirectory(entry.Dir, dir)) {
				return nil, errors.New("Conversation directory is pending removal")
			}
		}
	}
	for _, existing := range existingIDs {
		if existing != id && stores.SameDirectory(m.convDir(existing), dir) {
			return nil, errors.New("Conversation directory is already in use")
		}
	}
	if !isProtected(id) {
		if fi, err := os.Lstat(dir); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			return nil, errors.New("Conversation directory is a symbolic link")
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}

	msgStore := stores.NewMessageStore(stores.MessageStoreOptions{
		DataDir:       dir,
		EncryptionKey: m.opts.EncryptionKey,
	})
	actStore := stores.NewActivityStore(stores.ActivityStoreOptions{
		DataDir:       dir,
		EncryptionKey: m.opts.EncryptionKey,
	})

	now := isoNow()
	var resolvedMeta types.ConversationMeta
	var registrationID string
	if meta != nil {
		resolvedMeta = fromPersistedMeta(*meta)
		registrationID = meta.RegistrationID
	} else {
		resolvedMeta = types.ConversationMeta{
			ID:            id,
			Title:         defaultTitleFor(id),
			CreatedAt:     now,
			LastMessageAt: now,
		}
	}
	applySystemFlags(&resolvedMeta)

	bundle := &ConversationBundle{
		Meta:           resolvedMeta,
		registrationID: registrationID,
		Dir:            dir,
		MessageStore:   msgStore,
		ActivityStore:  actStore,
		agentModeStore: m.agentModeStore,
		managerOpts:    m.opts,
	}

	m.mu.Lock()
	// Guard against concurrent creation of the same ID.
	if raceExisting, ok := m.bundles[id]; ok {
		m.mu.Unlock()
		_ = msgStore.Close()
		_ = actStore.Close()
		return raceExisting, nil
	}
	if _, retiring := m.retiring[id]; retiring {
		m.mu.Unlock()
		_ = msgStore.Close()
		_ = actStore.Close()
		return nil, errors.New("Conversation directory is pending removal")
	}
	// A losing concurrent create must not replace the winner's registration.
	if !restoring && !isProtected(id) {
		if err := m.registerTitleLocked(bundle, resolvedMeta.Title); err != nil {
			m.mu.Unlock()
			_ = msgStore.Close()
			_ = actStore.Close()
			return nil, err
		}
	}
	m.bundles[id] = bundle
	m.mu.Unlock()

	m.scheduleIndexFlush()
	return bundle, nil
}

func (m *ConversationManager) writeRegistrationDurably(dir string, meta persistedConversationMeta) error {
	regPath := filepath.Join(dir, registrationFile)
	tmpPath := fmt.Sprintf("%s.%s.tmp", regPath, uuid.NewString())
	payload, err := marshalCompactNoEscape(meta)
	if err != nil {
		return err
	}

	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmpPath)
		}
	}()

	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	writeErr := func() error {
		if _, err := io.WriteString(f, string(payload)); err != nil {
			return err
		}
		if err := f.Sync(); err != nil {
			return err
		}
		return f.Close()
	}()
	if writeErr != nil {
		_ = f.Close()
		return writeErr
	}
	if err := m.fs.rename(tmpPath, regPath); err != nil {
		return err
	}
	renamed = true

	if err := m.fs.syncDir(dir); err != nil {
		return err
	}
	return m.fs.syncDir(m.conversationsDir)
}

func (m *ConversationManager) loadIndex() {
	raw, err := os.ReadFile(m.indexPath)
	if err != nil {
		return
	}
	var metas []persistedConversationMeta
	if err := json.Unmarshal(raw, &metas); err != nil {
		m.log.Warn("Failed to parse conversations index, starting fresh")
		return
	}
	for _, p := range metas {
		if !ExternalConversationIDPattern.MatchString(p.ID) {
			continue
		}
		info, err := os.Lstat(m.convDir(p.ID))
		if err != nil {
			continue
		}
		if !isProtected(p.ID) {
			if !info.IsDir() {
				continue
			}
			// A matching checkpoint may contain newer activity. Older installations
			// kept renames only in the index, so preserve matching legacy rows too.
			if reg, ok := m.readRegistration(p.ID); ok && (reg.RegistrationID != p.RegistrationID || reg.CreatedAt != p.CreatedAt) {
				p = reg
			}
		}
		m.restoreBundle(p)
	}
}

func (m *ConversationManager) readRegistration(id string) (persistedConversationMeta, bool) {
	var p persistedConversationMeta
	raw, err := os.ReadFile(filepath.Join(m.convDir(id), registrationFile))
	if err != nil {
		return p, false
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		m.log.Warn(fmt.Sprintf("Failed to read registration for %s", id))
		return p, false
	}
	return p, p.ID == id
}

func (m *ConversationManager) loadRegistrations() {
	entries, err := os.ReadDir(m.conversationsDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() || !ExternalConversationIDPattern.MatchString(entry.Name()) {
			continue
		}
		if m.Get(entry.Name()) != nil {
			continue
		}
		if p, ok := m.readRegistration(entry.Name()); ok {
			m.restoreBundle(p)
		}
	}
}

func (m *ConversationManager) restoreBundle(meta persistedConversationMeta) {
	if m.Get(meta.ID) != nil {
		return
	}
	if _, err := m.createBundle(meta.ID, &meta, true); err != nil {
		m.log.Warn(fmt.Sprintf("Skipping unavailable conversation %s", meta.ID))
	}
}

func (m *ConversationManager) ensureDefaultConversation() error {
	if err := m.ensureSystemConversation(DefaultConversationID, DefaultConversationTitle); err != nil {
		return err
	}
	return m.ensureSystemConversation(InboxConversationID, InboxConversationTitle)
}

func (m *ConversationManager) ensureSystemConversation(id, title string) error {
	m.mu.Lock()
	if existing, ok := m.bundles[id]; ok {
		changed := existing.Meta.Title != title
		existing.Meta.Title = title
		applySystemFlags(&existing.Meta)
		m.mu.Unlock()
		if changed {
			m.scheduleIndexFlush()
		}
		return nil
	}
	m.mu.Unlock()

	now := isoNow()
	meta := persistedConversationMeta{
		ID:            id,
		Title:         title,
		CreatedAt:     now,
		LastMessageAt: now,
	}
	_, err := m.createBundle(id, &meta, false)
	return err
}

func (m *ConversationManager) requireExistingOrDefault(id string) (*ConversationBundle, error) {
	if id == DefaultConversationID || id == InboxConversationID {
		return m.GetOrCreate(id)
	}
	bundle := m.Get(id)
	if bundle == nil {
		return nil, fmt.Errorf("Conversation not found: %s", id)
	}
	return bundle, nil
}

func (m *ConversationManager) bundleMetaSnapshot(b *ConversationBundle) types.ConversationMeta {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.enrichedMetaLocked(b)
}

func (m *ConversationManager) enrichedMetaLocked(b *ConversationBundle) types.ConversationMeta {
	meta := b.Meta
	applySystemFlags(&meta)
	meta.MessageCount = b.MessageStore.Count()
	return meta
}

func applySystemFlags(meta *types.ConversationMeta) {
	switch meta.ID {
	case DefaultConversationID:
		meta.Title = DefaultConversationTitle
		meta.Readonly = false
		meta.System = false
		meta.HiddenWhenEmpty = false
	case InboxConversationID:
		meta.Title = InboxConversationTitle
		meta.Readonly = true
		meta.System = true
		meta.HiddenWhenEmpty = true
	default:
		meta.Readonly = false
		meta.System = false
		meta.HiddenWhenEmpty = false
	}
}

func defaultTitleFor(id string) string {
	switch id {
	case DefaultConversationID:
		return DefaultConversationTitle
	case InboxConversationID:
		return InboxConversationTitle
	default:
		return "New chat"
	}
}

func isProtected(id string) bool {
	return id == DefaultConversationID || id == InboxConversationID
}

func (m *ConversationManager) scheduleIndexFlush() {
	m.schedMu.Lock()
	defer m.schedMu.Unlock()

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.indexSeq++
	m.mu.Unlock()

	m.indexWriter.Schedule()
}

func (m *ConversationManager) removeConversationDir(id, dir string) bool {
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return true
	}
	if err := m.fs.removeAll(dir); err != nil {
		m.log.Warn(fmt.Sprintf("Failed to remove conversation dir %s for %s: %v", dir, id, err))
		return false
	}
	_, err := os.Stat(dir)
	return os.IsNotExist(err)
}

// clearInPlace removes Agent-owned children under dir while keeping exact mount points untouched
// and emptying (without rmdir) directories that are mounted elsewhere.
func (m *ConversationManager) clearInPlace(dir string, mounts MountTable) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		m.log.Warn(fmt.Sprintf("Failed to read directory %s: %v", dir, err))
		return false
	}
	clean := true
	for _, entry := range entries {
		p := filepath.Join(dir, entry.Name())
		if mounts.IsMountPoint(p) {
			continue
		}
		if !entry.IsDir() {
			if err := m.fs.unlink(p); err != nil {
				if errors.Is(err, syscall.EBUSY) {
					continue
				}
				clean = false
				m.log.Warn(fmt.Sprintf("Failed to remove %s: %v", p, err))
			}
			continue
		}
		if !m.clearInPlace(p, mounts) {
			clean = false
			continue
		}
		if !mounts.IsMounted(p) {
			remaining, rErr := os.ReadDir(p)
			if rErr != nil {
				clean = false
				m.log.Warn(fmt.Sprintf("Failed to read %s: %v", p, rErr))
				continue
			}
			if len(remaining) == 0 {
				if err := m.fs.rmdir(p); err != nil {
					if errors.Is(err, syscall.EBUSY) {
						continue
					}
					clean = false
					m.log.Warn(fmt.Sprintf("Failed to remove %s: %v", p, err))
				}
			}
		}
	}
	return clean
}

func (m *ConversationManager) clearRetiredDefault(mounts MountTable) bool {
	parent := filepath.Dir(m.convDir(DefaultConversationID))
	prefix := retiredPrefixFor(DefaultConversationID)
	entries, err := os.ReadDir(parent)
	if err != nil {
		return false
	}
	realParent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		realParent = parent
	}
	clean := true
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), prefix) {
			continue
		}
		suffix := entry.Name()[len(prefix):]
		if !retiredUUIDPattern.MatchString(suffix) {
			continue
		}
		p := filepath.Join(realParent, entry.Name())
		if !m.clearInPlace(p, mounts) {
			clean = false
			continue
		}
		remaining, rErr := os.ReadDir(p)
		if rErr != nil {
			clean = false
			m.log.Warn(fmt.Sprintf("Failed to read retired conversation dir %s: %v", p, rErr))
			continue
		}
		if len(remaining) == 0 {
			if err := m.fs.rmdir(p); err != nil {
				clean = false
				m.log.Warn(fmt.Sprintf("Failed to remove retired conversation dir %s: %v", p, err))
			}
		}
	}
	return clean
}

func (m *ConversationManager) retryRetiredCleanup() int {
	return m.cleanupRetired(m.conversationsDir, retiredPrefix)
}

func (m *ConversationManager) cleanupRetired(parent, prefix string) int {
	entries, err := os.ReadDir(parent)
	if err != nil {
		return 0
	}
	remaining := 0
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), prefix) {
			continue
		}
		dot := strings.LastIndexByte(entry.Name(), '.')
		if dot < 0 || !retiredUUIDPattern.MatchString(entry.Name()[dot+1:]) {
			continue
		}
		if !m.removeConversationDir(filepath.Base(entry.Name()), filepath.Join(parent, entry.Name())) {
			remaining++
		}
	}
	return remaining
}

func (m *ConversationManager) scheduleTombstoneRetry() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.retryTimer != nil {
		return
	}
	m.retryTimer = time.AfterFunc(30*time.Second, func() {
		m.mu.Lock()
		m.retryTimer = nil
		closed := m.closed
		m.mu.Unlock()
		if closed {
			return
		}
		if m.retryRetiredCleanup() > 0 {
			m.scheduleTombstoneRetry()
		}
	})
}

func (m *ConversationManager) readTombstones() []conversationTombstone {
	raw, err := os.ReadFile(m.tombstonesPath)
	if err != nil {
		if !os.IsNotExist(err) {
			m.log.Warn(fmt.Sprintf("Failed to read conversation tombstones: %v", err))
		}
		return nil
	}
	var parsed []map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		m.log.Warn(fmt.Sprintf("Failed to read conversation tombstones: %v", err))
		return nil
	}
	out := make([]conversationTombstone, 0, len(parsed))
	for _, item := range parsed {
		id, ok1 := item["id"].(string)
		dir, ok2 := item["dir"].(string)
		ts, ok3 := item["tombstonedAt"].(string)
		if ok1 && ok2 && ok3 {
			out = append(out, conversationTombstone{
				ID:           id,
				Dir:          dir,
				TombstonedAt: ts,
			})
		}
	}
	return out
}

func (m *ConversationManager) writeTombstones(tombstones []conversationTombstone) {
	if len(tombstones) == 0 {
		if err := os.Remove(m.tombstonesPath); err != nil && !os.IsNotExist(err) {
			m.log.Warn(fmt.Sprintf("Failed to write conversation tombstones: %v", err))
		}
		return
	}
	data, err := json.MarshalIndent(tombstones, "", "  ")
	if err != nil {
		m.log.Warn(fmt.Sprintf("Failed to write conversation tombstones: %v", err))
		return
	}
	if err := persistence.WriteAtomically(m.tombstonesPath, data, nil); err != nil {
		m.log.Warn(fmt.Sprintf("Failed to write conversation tombstones: %v", err))
	}
}

func readSessionMarker(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}
