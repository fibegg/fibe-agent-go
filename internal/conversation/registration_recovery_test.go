package conversation

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// Freeze the last completed index checkpoint, leaving the durable per-directory
// files exactly as a restart would find them. No race with the debounce timer.
func TestConversationRegistrationWinsAcrossIndexCheckpoints(t *testing.T) {
	for mask := 0; mask < 8; mask++ {
		t.Run(fmt.Sprintf("after_delete_%t_create_%t_rename_%t", mask&1 != 0, mask&2 != 0, mask&4 != 0), func(t *testing.T) {
			opts := Options{DataDir: t.TempDir()}
			m := newTestManager(t, opts)
			_, err := m.CreateWithID("named", "Old")
			require.NoError(t, err)
			_, err = m.CreateWithID("peer", "Peer")
			require.NoError(t, err)
			m.mu.Lock()
			m.bundles["named"].Meta.LastMessageAt = "2000-01-01T00:00:00.000Z"
			m.bundles["peer"].Meta.LastMessageAt = "2001-01-01T00:00:00.000Z"
			m.mu.Unlock()
			checkpoint := func() {
				m.indexWriter.Resume()
				require.NoError(t, m.indexWriter.Quiesce())
			}
			checkpoint()
			require.True(t, m.Delete("named", nil))
			if mask&1 != 0 {
				checkpoint()
			}
			created, err := m.CreateWithID("named", "Replacement")
			require.NoError(t, err)
			store := m.Get("named").MessageStore
			store.AddSimple("user", "fresh")
			require.NoError(t, store.Flush(true))
			if mask&2 != 0 {
				checkpoint()
			}
			require.True(t, m.SetTitle("named", "Edited"))
			if mask&4 != 0 {
				checkpoint()
			}
			require.NoError(t, m.Close())

			reopened := newTestManager(t, opts)
			got := reopened.Get("named")
			require.NotNil(t, got)
			require.Equal(t, "Edited", got.Meta.Title)
			require.Equal(t, created.CreatedAt, got.Meta.CreatedAt)
			require.Equal(t, created.LastMessageAt, got.Meta.LastMessageAt)
			var ids []string
			for _, meta := range reopened.List() {
				if meta.ID == "named" || meta.ID == "peer" {
					ids = append(ids, meta.ID)
				}
			}
			require.Equal(t, []string{"named", "peer"}, ids)
			messages := got.MessageStore.All()
			require.Len(t, messages, 1)
			require.Equal(t, "fresh", messages[0].Body)
		})
	}
}

func TestSameIDRegistrationSurvivesTiedCreationTimesAndIndexedActivity(t *testing.T) {
	opts := Options{DataDir: t.TempDir()}
	m := newTestManager(t, opts)
	_, err := m.CreateWithID("same", "Old")
	require.NoError(t, err)
	require.NoError(t, m.indexWriter.Quiesce())
	require.True(t, m.Delete("same", nil))
	fresh, err := m.CreateWithID("same", "Replacement")
	require.NoError(t, err)
	require.NoError(t, m.Close())

	// The persisted clock has millisecond resolution. Keep the old checkpoint
	// but force both timestamps to tie with the new publication.
	disk, err := os.ReadFile(m.indexPath)
	require.NoError(t, err)
	var index []persistedConversationMeta
	require.NoError(t, json.Unmarshal(disk, &index))
	found := false
	for i := range index {
		if index[i].ID == "same" {
			require.Equal(t, "Old", index[i].Title)
			index[i].CreatedAt = fresh.CreatedAt
			index[i].LastMessageAt = fresh.LastMessageAt
			found = true
		}
	}
	require.True(t, found)
	disk, err = json.Marshal(index)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(m.indexPath, disk, 0o600))

	current := newTestManager(t, opts)
	require.Equal(t, "Replacement", current.Get("same").Meta.Title)
	require.NoError(t, current.indexWriter.Quiesce())
	meta, err := current.CreateWithID("same", "  Renamed by create  ")
	require.NoError(t, err)
	require.Equal(t, "Renamed by create", meta.Title)
	require.NoError(t, current.Close())

	renamed := newTestManager(t, opts)
	require.Equal(t, meta.Title, renamed.Get("same").Meta.Title)
	// A matching index may carry more recent activity than the registration.
	renamed.mu.Lock()
	renamed.bundles["same"].Meta.LastMessageAt = "2099-01-01T00:00:00.000Z"
	renamed.mu.Unlock()
	require.NoError(t, renamed.indexWriter.Quiesce())
	require.NoError(t, renamed.Close())
	final := newTestManager(t, opts)
	require.Equal(t, "2099-01-01T00:00:00.000Z", final.Get("same").Meta.LastMessageAt)
}

func TestConversationTitleDoesNotAcknowledgeAFailedRegistration(t *testing.T) {
	opts := Options{DataDir: t.TempDir()}
	m := newTestManager(t, opts)
	_, err := m.CreateWithID("named", "Original")
	require.NoError(t, err)
	publishErr := errors.New("registration not published")
	rename := m.fs.rename
	m.fs.rename = func(from, to string) error {
		if filepath.Base(to) == registrationFile {
			return publishErr
		}
		return rename(from, to)
	}
	require.False(t, m.SetTitle("named", "Unstored"))
	_, err = m.CreateWithID("named", "Unstored by create")
	require.ErrorIs(t, err, publishErr)
	require.Equal(t, "Original", m.Get("named").Meta.Title)
	require.NoError(t, m.Close())
	require.Equal(t, "Original", newTestManager(t, opts).Get("named").Meta.Title)
}

func TestLegacyIndexedTitleSurvivesUntilANewRegistrationIsPublished(t *testing.T) {
	opts := Options{DataDir: t.TempDir()}
	root := filepath.Join(opts.DataDir, "conversations")
	require.NoError(t, os.MkdirAll(filepath.Join(root, "named"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "named", registrationFile), []byte(`{"id":"named","title":"Created","createdAt":"2020","lastMessageAt":"2020"}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "index.json"), []byte(`[{"id":"named","title":"Legacy rename","createdAt":"2020","lastMessageAt":"2021"}]`), 0o600))
	m := newTestManager(t, opts)
	require.Equal(t, "Legacy rename", m.Get("named").Meta.Title)
	require.NoError(t, m.indexWriter.Quiesce())
	require.True(t, m.SetTitle("named", "Edited"))
	require.NoError(t, m.Close())
	got := newTestManager(t, opts).Get("named").Meta
	require.Equal(t, "Edited", got.Title)
	require.Equal(t, "2021", got.LastMessageAt)
}
