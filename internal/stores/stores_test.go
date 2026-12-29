package stores

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/fibegg/fibe-agent-go/internal/crypto"
	"github.com/fibegg/fibe-agent-go/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestModelStore(t *testing.T) {
	t.Run("default fallback, trim, cache, flush and close", func(t *testing.T) {
		dir := t.TempDir()
		s := NewModelStore(ModelStoreOptions{
			DataDir:      dir,
			DefaultModel: "flash",
		})
		defer s.Close()

		require.Equal(t, "flash", s.Get())
		require.Equal(t, "", s.Stored())

		// Setting empty string persists "" and Get still falls back to default.
		require.Equal(t, "", s.Set(""))
		require.Equal(t, "flash", s.Get())

		require.Equal(t, "gemini-1.5", s.Set("  gemini-1.5  "))
		require.Equal(t, "gemini-1.5", s.Get())
		require.Equal(t, "gemini-1.5", s.Get()) // cached

		require.NoError(t, s.Flush())
		raw, err := os.ReadFile(filepath.Join(dir, "model.json"))
		require.NoError(t, err)
		var parsed map[string]string
		require.NoError(t, json.Unmarshal(raw, &parsed))
		require.Equal(t, map[string]string{"model": "gemini-1.5"}, parsed)

		// Reload from disk.
		s2 := NewModelStore(ModelStoreOptions{DataDir: dir, DefaultModel: "other"})
		defer s2.Close()
		require.Equal(t, "gemini-1.5", s2.Get())
	})

	t.Run("close flushes pending writes and clean close does not create file", func(t *testing.T) {
		cleanDir := t.TempDir()
		clean := NewModelStore(ModelStoreOptions{DataDir: cleanDir, DefaultModel: "default"})
		require.Equal(t, "default", clean.Get())
		require.NoError(t, clean.Close())
		_, err := os.Stat(filepath.Join(cleanDir, "model.json"))
		require.True(t, os.IsNotExist(err))

		dir := t.TempDir()
		s := NewModelStore(ModelStoreOptions{DataDir: dir})
		s.Set("sonnet")
		require.NoError(t, s.Close())
		raw, err := os.ReadFile(filepath.Join(dir, "model.json"))
		require.NoError(t, err)
		var parsed map[string]string
		require.NoError(t, json.Unmarshal(raw, &parsed))
		require.Equal(t, "sonnet", parsed["model"])
	})

	t.Run("encrypted round trip and corrupt fallback", func(t *testing.T) {
		dir := t.TempDir()
		key := "model-secret-key"
		s := NewModelStore(ModelStoreOptions{DataDir: dir, EncryptionKey: key, DefaultModel: "fallback"})
		s.Set("gpt-5.4")
		require.NoError(t, s.Flush())
		require.NoError(t, s.Close())

		raw, err := os.ReadFile(filepath.Join(dir, "model.json"))
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(string(raw), "ENC:"))
		require.NotContains(t, string(raw), "gpt-5.4")

		s2 := NewModelStore(ModelStoreOptions{DataDir: dir, EncryptionKey: key, DefaultModel: "fallback"})
		defer s2.Close()
		require.Equal(t, "gpt-5.4", s2.Get())

		// Wrong/missing key falls back gracefully to default.
		sBadKey := NewModelStore(ModelStoreOptions{DataDir: dir, EncryptionKey: "", DefaultModel: "fallback"})
		defer sBadKey.Close()
		require.Equal(t, "fallback", sBadKey.Get())

		// Corrupt JSON falls back gracefully.
		corruptDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(corruptDir, "model.json"), []byte("{corrupt"), 0o600))
		sCorrupt := NewModelStore(ModelStoreOptions{DataDir: corruptDir, DefaultModel: "fallback"})
		defer sCorrupt.Close()
		require.Equal(t, "fallback", sCorrupt.Get())
	})
}

func TestEffortStore(t *testing.T) {
	t.Run("explicit auto overrides a fixed default after restart", func(t *testing.T) {
		opts := EffortStoreOptions{DataDir: t.TempDir(), DefaultEffort: "max"}
		s := NewEffortStore(opts)
		require.Equal(t, "max", s.Get())
		require.Equal(t, "auto", s.Set(" AUTO "))
		require.NoError(t, s.Close())

		reopened := NewEffortStore(opts)
		defer reopened.Close()
		require.Equal(t, "auto", reopened.Get())
	})

	t.Run("default, normalization, invalid fallback, flush and close", func(t *testing.T) {
		dir := t.TempDir()
		s := NewEffortStore(EffortStoreOptions{DataDir: dir, DefaultEffort: "high"})
		defer s.Close()

		require.Equal(t, "high", s.Get())
		require.Equal(t, "xhigh", s.Set("  XHIGH  "))
		require.Equal(t, "xhigh", s.Get())

		s2 := NewEffortStore(EffortStoreOptions{DataDir: t.TempDir(), DefaultEffort: "medium"})
		defer s2.Close()
		require.Equal(t, "medium", s2.Set("invalid"))
		require.Equal(t, "medium", s2.Get())

		require.NoError(t, s.Flush())
		raw, err := os.ReadFile(filepath.Join(dir, "effort.json"))
		require.NoError(t, err)
		var parsed map[string]string
		require.NoError(t, json.Unmarshal(raw, &parsed))
		require.Equal(t, map[string]string{"effort": "xhigh"}, parsed)
	})

	t.Run("encrypted round trip and clean close", func(t *testing.T) {
		cleanDir := t.TempDir()
		clean := NewEffortStore(EffortStoreOptions{DataDir: cleanDir})
		require.Equal(t, types.DefaultEffort, clean.Get())
		require.NoError(t, clean.Close())
		_, err := os.Stat(filepath.Join(cleanDir, "effort.json"))
		require.True(t, os.IsNotExist(err))

		dir := t.TempDir()
		key := "effort-secret-key"
		s := NewEffortStore(EffortStoreOptions{DataDir: dir, EncryptionKey: key})
		s.Set("low")
		require.NoError(t, s.Close())

		raw, err := os.ReadFile(filepath.Join(dir, "effort.json"))
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(string(raw), "ENC:"))

		reloaded := NewEffortStore(EffortStoreOptions{DataDir: dir, EncryptionKey: key})
		defer reloaded.Close()
		require.Equal(t, "low", reloaded.Get())
	})
}

func TestAgentModeStore(t *testing.T) {
	t.Run("mode resolution, trigger words, rejection and persistence to mode.json", func(t *testing.T) {
		dir := t.TempDir()
		s := NewAgentModeStore(AgentModeStoreOptions{DataDir: dir})
		defer s.Close()

		require.Equal(t, filepath.Join(dir, "mode.json"), s.Path())
		require.Equal(t, types.DefaultAgentMode, s.Get())

		// Retired / unknown triggers rejected without mutating or creating mode.json.
		val, ok := s.Set("MODE:GREENFIELD")
		require.False(t, ok)
		require.Empty(t, val)
		val, ok = s.Set("MODE:BROWNFIELD")
		require.False(t, ok)
		require.Empty(t, val)
		val, ok = s.Set("hacking")
		require.False(t, ok)
		require.Empty(t, val)
		require.Equal(t, types.DefaultAgentMode, s.Get())
		require.NoError(t, s.Flush())
		_, err := os.Stat(filepath.Join(dir, "mode.json"))
		require.True(t, os.IsNotExist(err))

		// Canonical keys, display labels, triggers, whitespace.
		val, ok = s.Set("casting")
		require.True(t, ok)
		require.Equal(t, "Casting...", val)
		require.Equal(t, "Casting...", s.Get())

		val, ok = s.Set("MODE:BUILD")
		require.True(t, ok)
		require.Equal(t, "Building...", val)

		val, ok = s.Set("  exploring  ")
		require.True(t, ok)
		require.Equal(t, "Exploring...", val)

		val, ok = s.Set("Overseeing...")
		require.True(t, ok)
		require.Equal(t, "Overseeing...", val)

		require.NoError(t, s.Flush())
		raw, err := os.ReadFile(filepath.Join(dir, "mode.json"))
		require.NoError(t, err)
		var parsed map[string]string
		require.NoError(t, json.Unmarshal(raw, &parsed))
		require.Equal(t, map[string]string{"mode": "Overseeing..."}, parsed)

		// Reload from disk.
		s2 := NewAgentModeStore(AgentModeStoreOptions{DataDir: dir})
		defer s2.Close()
		require.Equal(t, "Overseeing...", s2.Get())
	})

	t.Run("encrypted mode.json and uncached missing file behavior", func(t *testing.T) {
		dir := t.TempDir()
		key := "mode-secret-key"

		reader := NewAgentModeStore(AgentModeStoreOptions{DataDir: dir, EncryptionKey: key})
		defer reader.Close()
		// File doesn't exist yet -> returns default without caching.
		require.Equal(t, types.DefaultAgentMode, reader.Get())

		writer := NewAgentModeStore(AgentModeStoreOptions{DataDir: dir, EncryptionKey: key})
		_, ok := writer.Set("build")
		require.True(t, ok)
		require.NoError(t, writer.Close())

		raw, err := os.ReadFile(filepath.Join(dir, "mode.json"))
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(string(raw), "ENC:"))
		dec, err := crypto.DecryptData(string(raw), key)
		require.NoError(t, err)
		require.Contains(t, dec, "Building...")

		// Reader picks up newly written mode.json because missing file was not cached.
		require.Equal(t, "Building...", reader.Get())
	})
}

func TestActivityStore(t *testing.T) {
	t.Run("CRUD, deduplication, progress, usage, merge, reload and encryption", func(t *testing.T) {
		dir := t.TempDir()
		key := "activity-secret-key"
		s := NewActivityStore(ActivityStoreOptions{DataDir: dir, EncryptionKey: key})
		defer s.Close()

		require.Empty(t, s.All())
		require.Empty(t, s.GetAll())

		// Append deduplicates story IDs and skips empty IDs.
		created := s.Append([]types.StoredStoryEntry{
			{ID: "s1", Type: "step", Message: "First", Timestamp: "2026-01-01T00:00:00.000Z"},
			{ID: "s1", Type: "step", Message: "Duplicate", Timestamp: "2026-01-01T00:00:01.000Z"},
			{ID: "", Type: "step", Message: "NoID", Timestamp: "2026-01-01T00:00:02.000Z"},
			{ID: "s2", Type: "step", Message: "Second", Timestamp: "2026-01-01T00:00:03.000Z"},
		})
		require.NotEmpty(t, created.ID)
		require.Len(t, created.Story, 2)
		require.Equal(t, "First", created.Story[0].Message)
		require.Equal(t, "s2", created.Story[1].ID)

		// AppendEntry ignores duplicates and unknown IDs.
		s.AppendEntry(created.ID, types.StoredStoryEntry{ID: "s1", Type: "step", Message: "Dup"})
		s.AppendEntry(created.ID, types.StoredStoryEntry{ID: "s3", Type: "step", Message: "Third"})
		s.AppendEntry("missing", types.StoredStoryEntry{ID: "s4", Type: "step", Message: "Ignored"})

		got, ok := s.GetByID(created.ID)
		require.True(t, ok)
		require.Len(t, got.Story, 3)

		found, ok := s.FindByStoryEntryID("s3")
		require.True(t, ok)
		require.Equal(t, created.ID, found.ID)
		_, ok = s.FindByStoryEntryID("unknown")
		require.False(t, ok)

		// Progress and Usage.
		exitZero := 0
		dur := int64(42)
		s.UpdateProgress(created.ID, types.TurnProgress{
			Plan:  []types.PlanStep{{Text: "Inspect", Status: "completed"}},
			Tools: []types.ToolActivity{{ID: "t1", Name: "bash", Status: "completed", ExitCode: &exitZero, DurationMs: &dur}},
		})
		s.UpdateUsage(created.ID, types.TokenUsage{InputTokens: 100, OutputTokens: 250})

		// ReplaceStory / UpdateStory deduplicates.
		s.UpdateStory(created.ID, []types.StoredStoryEntry{
			{ID: "a", Type: "step", Message: "A"},
			{ID: "b", Type: "step", Message: "B"},
			{ID: "a", Type: "step", Message: "A-dup"},
		})
		got, ok = s.GetByID(created.ID)
		require.True(t, ok)
		require.Len(t, got.Story, 2)
		require.Equal(t, &types.TokenUsage{InputTokens: 100, OutputTokens: 250}, got.Usage)
		require.NotNil(t, got.Progress)
		require.Len(t, got.Progress.Tools, 1)

		// MergeHydratedActivities prepends missing remote entries and story items without losing local.
		localOnly := s.CreateWithEntry(types.StoredStoryEntry{ID: "local-only", Type: "step", Message: "Local"})
		remoteStory := types.StoredStoryEntry{ID: "remote", Type: "step", Message: "Remote"}
		s.MergeHydratedActivities([]types.StoredActivityEntry{
			{ID: created.ID, CreatedAt: created.CreatedAt, Story: []types.StoredStoryEntry{remoteStory, {ID: "a", Type: "step", Message: "Stale"}}},
			{ID: "remote-only", CreatedAt: created.CreatedAt, Story: []types.StoredStoryEntry{remoteStory}},
		})

		require.NoError(t, s.Flush())
		raw, err := os.ReadFile(filepath.Join(dir, "activity.json"))
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(string(raw), "ENC:"))

		reopened := NewActivityStore(ActivityStoreOptions{DataDir: dir, EncryptionKey: key})
		defer reopened.Close()
		reopenedCur, ok := reopened.GetByID(created.ID)
		require.True(t, ok)
		require.Equal(t, []string{"remote", "a", "b"}, []string{reopenedCur.Story[0].ID, reopenedCur.Story[1].ID, reopenedCur.Story[2].ID})
		require.Equal(t, "A", reopenedCur.Story[1].Message)
		_, ok = reopened.GetByID(localOnly.ID)
		require.True(t, ok)
		_, ok = reopened.GetByID("remote-only")
		require.True(t, ok)

		// Clear & Hydrate.
		s.Clear()
		require.Empty(t, s.All())
		s.Hydrate([]types.StoredActivityEntry{
			{ID: "hyd-1", CreatedAt: "now", Story: []types.StoredStoryEntry{{ID: "h1", Type: "step", Message: "Hydrated"}}},
		})
		require.Len(t, s.All(), 1)
		h, ok := s.GetByID("hyd-1")
		require.True(t, ok)
		require.Equal(t, "Hydrated", h.Story[0].Message)
	})

	t.Run("quiesce, resume, retire, corrupt fallback and race safety", func(t *testing.T) {
		corruptDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(corruptDir, "activity.json"), []byte(`{"not":"array"}`), 0o600))
		corrupt := NewActivityStore(ActivityStoreOptions{DataDir: corruptDir})
		require.Empty(t, corrupt.All())
		require.NoError(t, corrupt.Close())

		dir := t.TempDir()
		s := NewActivityStore(ActivityStoreOptions{DataDir: dir})
		a := s.CreateWithEntry(types.StoredStoryEntry{ID: "e1", Type: "step", Message: "Initial"})
		require.NoError(t, s.Quiesce())
		s.Resume()

		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := 0; j < 20; j++ {
					s.AppendEntry(a.ID, types.StoredStoryEntry{ID: "e2", Type: "step", Message: "Concurrent"})
					s.SetUsage(a.ID, types.TokenUsage{InputTokens: j, OutputTokens: j * 2})
					_ = s.All()
				}
			}()
		}
		wg.Wait()
		require.NoError(t, s.Flush())

		s.Retire()
		s.Clear()
		require.NoError(t, s.Close())
	})
}

func TestFileStatIdentityAndSameDirectory(t *testing.T) {
	dir := t.TempDir()
	filePath := filepath.Join(dir, "sample.txt")
	require.NoError(t, os.WriteFile(filePath, []byte("hello"), 0o600))

	dev, ino, btime, mtime, size, err := FileStatIdentity(filePath)
	require.NoError(t, err)
	require.NotZero(t, ino)
	require.NotZero(t, btime)
	require.NotZero(t, mtime)
	require.Equal(t, int64(5), size)

	f, err := os.Open(filePath)
	require.NoError(t, err)
	fDev, fIno, fBtime, fMtime, fSize, err := FDStatIdentity(f.Fd())
	require.NoError(t, f.Close())
	require.NoError(t, err)
	require.Equal(t, dev, fDev)
	require.Equal(t, ino, fIno)
	require.Equal(t, btime, fBtime)
	require.Equal(t, mtime, fMtime)
	require.Equal(t, size, fSize)

	idStr, err := IdentityString(dev, ino, btime)
	require.NoError(t, err)
	require.NotEmpty(t, idStr)
	_, err = IdentityString(dev, 0, btime)
	require.Error(t, err)
	_, err = IdentityString(dev, ino, 0)
	require.Error(t, err)

	dirA := filepath.Join(dir, "a")
	dirB := filepath.Join(dir, "b")
	linkA := filepath.Join(dir, "link-a")
	require.NoError(t, os.MkdirAll(dirA, 0o755))
	require.NoError(t, os.MkdirAll(dirB, 0o755))
	require.NoError(t, os.Symlink(dirA, linkA))

	require.True(t, SameDirectory(dirA, dirA))
	require.True(t, SameDirectory(dirA, linkA))
	require.False(t, SameDirectory(dirA, dirB))
	require.False(t, SameDirectory(dirA, filepath.Join(dir, "missing")))
}

func TestModeFlushRetriesFailedWriteAndRejectsLateSet(t *testing.T) {
	opts := AgentModeStoreOptions{DataDir: t.TempDir()}
	s := NewAgentModeStore(opts)
	defer s.Close()
	require.NoError(t, os.Mkdir(s.Path(), 0700))
	value, ok := s.Set("build")
	require.True(t, ok)
	require.Error(t, s.Flush())
	require.NoError(t, os.Remove(s.Path()))
	require.NoError(t, s.Flush())
	readback := NewAgentModeStore(opts)
	defer readback.Close()
	require.Equal(t, value, readback.Get())
	require.NoError(t, s.Close())
	_, ok = s.Set("Overseeing...")
	require.False(t, ok)
	require.Equal(t, value, s.Get())
}

func TestUnavailableBirthTimeKeepsFileVersionFences(t *testing.T) {
	version := func(dev, ino uint64, birth, mtime, size int64) string {
		t.Helper()
		value, err := FileVersionString(dev, ino, stableBirthTime(birth), mtime, size)
		require.NoError(t, err)
		return value
	}
	before := version(3, 5, 0, 10, 9)
	require.Equal(t, before, version(3, 5, 0, 10, 9))
	require.NotEqual(t, before, version(4, 5, 0, 10, 9))
	require.NotEqual(t, before, version(3, 6, 0, 10, 9))
	require.NotEqual(t, before, version(3, 5, 0, 11, 9))
	require.NotEqual(t, before, version(3, 5, 0, 10, 10))
	require.NotEqual(t, before, version(3, 5, 7, 10, 9))
	_, err := FileVersionString(3, 0, birthTimeUnavailable, 10, 9)
	require.Error(t, err)
}

func TestPreferencesRetryAWriteAfterStorageIsRepairedWithoutReediting(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	require.NoError(t, os.WriteFile(root, []byte("temporarily unavailable"), 0o600))
	type setting interface {
		Get() string
		Flush() error
		Close() error
	}
	model := func() *ModelStore { return NewModelStore(ModelStoreOptions{DataDir: root, DefaultModel: "baseline"}) }
	effort := func() *EffortStore { return NewEffortStore(EffortStoreOptions{DataDir: root, DefaultEffort: "medium"}) }
	mode := func() *AgentModeStore { return NewAgentModeStore(AgentModeStoreOptions{DataDir: root}) }
	m, e, a := model(), effort(), mode()
	defer m.Close()
	defer e.Close()
	defer a.Close()
	m.Set("  next-model  ")
	e.Set(" HIGH ")
	label, ok := a.Set("casting")
	require.True(t, ok)
	active := []setting{m, e, a}
	want := []string{"next-model", "high", label}
	for i, store := range active {
		assert.Error(t, store.Flush())
		require.Equal(t, want[i], store.Get())
	}
	require.NoError(t, os.Remove(root))
	require.NoError(t, os.Mkdir(root, 0o700))
	for _, store := range active {
		require.NoError(t, store.Flush())
		require.NoError(t, store.Close())
	}
	m.Set("late")
	e.Set("low")
	a.Set("exploring")
	for i, store := range []setting{model(), effort(), mode()} {
		defer store.Close()
		assert.Equal(t, want[i], active[i].Get())
		assert.Equal(t, want[i], store.Get())
	}
}
