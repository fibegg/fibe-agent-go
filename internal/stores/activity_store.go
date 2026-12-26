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
	"github.com/google/uuid"
)

// ActivityStoreOptions configures an ActivityStore.
type ActivityStoreOptions struct {
	DataDir       string
	EncryptionKey string
}

// ActivityStore persists turn activity timelines in <DataDir>/activity.json via SequentialJSONWriter.
type ActivityStore struct {
	opts         ActivityStoreOptions
	activityPath string
	log          *logger.Logger
	writer       *persistence.SequentialJSONWriter

	schedMu        sync.Mutex
	mu             sync.RWMutex
	activities     []*types.StoredActivityEntry
	indexByID      map[string]*types.StoredActivityEntry
	writeSeq       uint64
	flushedSeq     uint64
	suspended      bool
	retired        bool
	closed         bool
	corruptHistory bool
}

func dedupeStoryByID(story []types.StoredStoryEntry) []types.StoredStoryEntry {
	if len(story) == 0 {
		return []types.StoredStoryEntry{}
	}
	seen := make(map[string]struct{}, len(story))
	out := make([]types.StoredStoryEntry, 0, len(story))
	for _, e := range story {
		if e.ID == "" {
			continue
		}
		if _, exists := seen[e.ID]; exists {
			continue
		}
		seen[e.ID] = struct{}{}
		out = append(out, e)
	}
	return out
}

// NewActivityStore constructs an ActivityStore, ensures its directory exists, and loads activity.json.
func NewActivityStore(opts ActivityStoreOptions) *ActivityStore {
	_ = os.MkdirAll(opts.DataDir, 0o755)
	s := &ActivityStore{
		opts:         opts,
		activityPath: filepath.Join(opts.DataDir, "activity.json"),
		log:          logger.New("ActivityStoreService"),
		activities:   make([]*types.StoredActivityEntry, 0),
		indexByID:    make(map[string]*types.StoredActivityEntry),
	}
	s.writer = persistence.NewSequentialJSONWriter(persistence.Options{
		FilePath:      s.activityPath,
		Debounce:      0,
		EncryptionKey: opts.EncryptionKey,
		GetSnapshot: func() any {
			s.mu.Lock()
			snap := make([]types.StoredActivityEntry, len(s.activities))
			for i, a := range s.activities {
				snap[i] = CloneStoredActivity(*a)
			}
			s.flushedSeq = s.writeSeq
			s.mu.Unlock()
			return snap
		},
		OnWriteFailure: func(error) {
			s.mu.Lock()
			s.flushedSeq = 0
			s.mu.Unlock()
		},
	})
	if err := s.load(); err != nil {
		s.corruptHistory = true
		s.log.Error(fmt.Sprintf("Cannot load activity.json: %v", err))
	}
	s.rebuildIndexLocked()
	return s
}

// Path returns the full path to activity.json.
func (s *ActivityStore) Path() string {
	return s.activityPath
}

func (s *ActivityStore) load() error {
	raw, err := os.ReadFile(s.activityPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	decrypted, err := crypto.DecryptData(string(raw), s.opts.EncryptionKey)
	if err != nil {
		return err
	}
	data := []byte(decrypted)
	if !isJSONArray(data) {
		return ErrHistoryUnavailable
	}
	var loaded []types.StoredActivityEntry
	if err := json.Unmarshal(data, &loaded); err != nil {
		return err
	}
	s.activities = make([]*types.StoredActivityEntry, 0, len(loaded))
	for _, entry := range loaded {
		cp := CloneStoredActivity(entry)
		cp.Story = dedupeStoryByID(cp.Story)
		s.activities = append(s.activities, &cp)
	}
	return nil
}

func (s *ActivityStore) rebuildIndexLocked() {
	s.indexByID = make(map[string]*types.StoredActivityEntry, len(s.activities))
	for _, entry := range s.activities {
		s.indexByID[entry.ID] = entry
	}
}

func (s *ActivityStore) scheduleWrite() {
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

// All returns a deep-cloned slice of all stored activity entries.
func (s *ActivityStore) All() []types.StoredActivityEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]types.StoredActivityEntry, len(s.activities))
	for i, a := range s.activities {
		out[i] = CloneStoredActivity(*a)
	}
	return out
}

// GetAll is an alias for All.
func (s *ActivityStore) GetAll() []types.StoredActivityEntry {
	return s.All()
}

// GetByID returns a deep clone of the activity entry with the given id.
func (s *ActivityStore) GetByID(id string) (*types.StoredActivityEntry, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	entry, ok := s.indexByID[id]
	if !ok {
		return nil, false
	}
	cp := CloneStoredActivity(*entry)
	return &cp, true
}

// FindByStoryEntryID returns the first activity containing a story item with entryID.
func (s *ActivityStore) FindByStoryEntryID(entryID string) (*types.StoredActivityEntry, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, a := range s.activities {
		for _, item := range a.Story {
			if item.ID == entryID {
				cp := CloneStoredActivity(*a)
				return &cp, true
			}
		}
	}
	return nil, false
}

// Append creates a new activity entry with deduplicated story items and schedules persistence.
func (s *ActivityStore) Append(story []types.StoredStoryEntry) types.StoredActivityEntry {
	entry := &types.StoredActivityEntry{
		ID:        uuid.NewString(),
		CreatedAt: isoNow(),
		Story:     dedupeStoryByID(story),
	}
	s.mu.Lock()
	if s.corruptHistory {
		s.mu.Unlock()
		return types.StoredActivityEntry{}
	}
	s.activities = append(s.activities, entry)
	s.indexByID[entry.ID] = entry
	cp := CloneStoredActivity(*entry)
	s.mu.Unlock()

	s.scheduleWrite()
	return cp
}

// CreateWithEntry creates a new activity containing a single initial story entry.
func (s *ActivityStore) CreateWithEntry(firstEntry types.StoredStoryEntry) types.StoredActivityEntry {
	entry := &types.StoredActivityEntry{
		ID:        uuid.NewString(),
		CreatedAt: isoNow(),
		Story:     []types.StoredStoryEntry{firstEntry},
	}
	s.mu.Lock()
	if s.corruptHistory {
		s.mu.Unlock()
		return types.StoredActivityEntry{}
	}
	s.activities = append(s.activities, entry)
	s.indexByID[entry.ID] = entry
	cp := CloneStoredActivity(*entry)
	s.mu.Unlock()

	s.scheduleWrite()
	return cp
}

// AppendEntry appends a story entry to an existing activity if its ID is non-empty and not already present.
func (s *ActivityStore) AppendEntry(activityID string, storyEntry types.StoredStoryEntry) {
	if storyEntry.ID == "" {
		return
	}
	s.mu.Lock()
	activity, ok := s.indexByID[activityID]
	if !ok {
		s.mu.Unlock()
		return
	}
	for _, existing := range activity.Story {
		if existing.ID == storyEntry.ID {
			s.mu.Unlock()
			return
		}
	}
	activity.Story = append(activity.Story, storyEntry)
	s.mu.Unlock()

	s.scheduleWrite()
}

// ReplaceStory overwrites an activity's story slice (deduplicated by entry ID).
func (s *ActivityStore) ReplaceStory(activityID string, story []types.StoredStoryEntry) {
	s.mu.Lock()
	activity, ok := s.indexByID[activityID]
	if !ok {
		s.mu.Unlock()
		return
	}
	activity.Story = dedupeStoryByID(story)
	s.mu.Unlock()

	s.scheduleWrite()
}

// UpdateStory is an alias for ReplaceStory.
func (s *ActivityStore) UpdateStory(activityID string, story []types.StoredStoryEntry) {
	s.ReplaceStory(activityID, story)
}

// SetProgress sets live plan/tool turn progress on an existing activity.
func (s *ActivityStore) SetProgress(activityID string, progress types.TurnProgress) {
	s.mu.Lock()
	activity, ok := s.indexByID[activityID]
	if !ok {
		s.mu.Unlock()
		return
	}
	activity.Progress = cloneTurnProgress(&progress)
	s.mu.Unlock()

	s.scheduleWrite()
}

// UpdateProgress is an alias for SetProgress.
func (s *ActivityStore) UpdateProgress(activityID string, progress types.TurnProgress) {
	s.SetProgress(activityID, progress)
}

// SetUsage sets token usage on an existing activity.
func (s *ActivityStore) SetUsage(activityID string, usage types.TokenUsage) {
	s.mu.Lock()
	activity, ok := s.indexByID[activityID]
	if !ok {
		s.mu.Unlock()
		return
	}
	activity.Usage = cloneTokenUsage(&usage)
	s.mu.Unlock()

	s.scheduleWrite()
}

// UpdateUsage is an alias for SetUsage.
func (s *ActivityStore) UpdateUsage(activityID string, usage types.TokenUsage) {
	s.SetUsage(activityID, usage)
}

// Clear removes all stored activities and schedules persistence.
func (s *ActivityStore) Clear() {
	s.mu.Lock()
	s.corruptHistory = false
	s.activities = make([]*types.StoredActivityEntry, 0)
	s.indexByID = make(map[string]*types.StoredActivityEntry)
	s.mu.Unlock()

	s.scheduleWrite()
}

// Hydrate replaces all activities when len(activities) > 0, deduplicating stories and rebuilding the index.
func (s *ActivityStore) Hydrate(activities []types.StoredActivityEntry) {
	if len(activities) == 0 {
		return
	}
	s.mu.Lock()
	if s.corruptHistory {
		s.mu.Unlock()
		return
	}
	next := make([]*types.StoredActivityEntry, 0, len(activities))
	for _, a := range activities {
		cp := CloneStoredActivity(a)
		cp.Story = dedupeStoryByID(cp.Story)
		next = append(next, &cp)
	}
	s.activities = next
	s.rebuildIndexLocked()
	s.mu.Unlock()

	s.scheduleWrite()
}

// MergeHydratedActivities prepends missing remote activities and missing remote story items
// without deleting or overwriting local entries.
func (s *ActivityStore) MergeHydratedActivities(remote []types.StoredActivityEntry) {
	if len(remote) == 0 {
		return
	}
	s.mu.Lock()
	if s.corruptHistory {
		s.mu.Unlock()
		return
	}
	missing := make([]*types.StoredActivityEntry, 0)
	changed := false
	for _, entry := range remote {
		story := dedupeStoryByID(entry.Story)
		local, exists := s.indexByID[entry.ID]
		if !exists {
			imported := CloneStoredActivity(entry)
			imported.Story = story
			ptr := &imported
			missing = append(missing, ptr)
			s.indexByID[ptr.ID] = ptr
			changed = true
			continue
		}
		localIDs := make(map[string]struct{}, len(local.Story))
		for _, item := range local.Story {
			localIDs[item.ID] = struct{}{}
		}
		remoteOnly := make([]types.StoredStoryEntry, 0)
		for _, item := range story {
			if _, has := localIDs[item.ID]; !has {
				remoteOnly = append(remoteOnly, item)
			}
		}
		if len(remoteOnly) > 0 {
			local.Story = append(remoteOnly, local.Story...)
			changed = true
		}
	}
	if changed && len(missing) > 0 {
		s.activities = append(missing, s.activities...)
	}
	s.mu.Unlock()

	if changed {
		s.scheduleWrite()
	}
}

// Flush waits for pending activity writes to complete.
func (s *ActivityStore) Flush() error {
	return s.FlushStrict(false)
}

// FlushStrict waits for pending activity writes and returns any write error when strict is true.
func (s *ActivityStore) FlushStrict(strict bool) error {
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

// Quiesce flushes pending activity writes and suspends future scheduled writes until Resume or Retire.
func (s *ActivityStore) Quiesce() error {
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
func (s *ActivityStore) Resume() {
	s.schedMu.Lock()
	s.mu.Lock()
	if !s.retired && !s.closed {
		s.suspended = false
	}
	s.mu.Unlock()
	s.schedMu.Unlock()
}

// Retire permanently fences this store against any further writes.
func (s *ActivityStore) Retire() {
	s.schedMu.Lock()
	s.mu.Lock()
	s.retired = true
	s.suspended = true
	s.mu.Unlock()
	s.writer.Retire()
	s.schedMu.Unlock()
}

// Retired reports whether this store is closed for good, because its conversation was deleted or erased.
func (s *ActivityStore) Retired() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.retired
}

// Close flushes pending writes and stops the background writer goroutine.
func (s *ActivityStore) Close() error {
	_ = s.Flush()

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
