package conversation

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/stores"
	"github.com/fibegg/fibe-agent-go/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestManager(t *testing.T, opts Options) *ConversationManager {
	t.Helper()
	m, err := NewConversationManager(opts)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = m.Close()
	})
	return m
}

func createLinkedConversation(t *testing.T, m *ConversationManager, id string) (string, string, *ConversationBundle) {
	t.Helper()
	requestID := "c1111111-1111-4111-8111-111111111111"
	_, err := m.CreateWithID(id)
	require.NoError(t, err)
	bundle := m.Get(id)
	require.NotNil(t, bundle)

	store := bundle.MessageStore
	gen, err := store.DeliveryGeneration()
	require.NoError(t, err)
	_, err = store.Add(stores.AddMessageOptions{
		Role: "user",
		Body: "request",
		Request: &stores.RequestAddition{
			ID: requestID,
			Metadata: types.StoredApiRequest{
				State:           "running",
				StoreGeneration: gen,
				Text:            "request",
				Fingerprint:     "request",
				BusyPolicy:      "reject",
			},
		},
	})
	require.NoError(t, err)
	require.NoError(t, store.FlushRequestAdmission(gen))

	reply, err := store.Add(stores.AddMessageOptions{
		Role:           "assistant",
		Body:           "reply",
		ReplyRequestID: requestID,
	})
	require.NoError(t, err)
	require.NoError(t, store.CommitScheduledReply(requestID, reply.ID, func() bool {
		return store.MatchesGeneration(gen)
	}))
	st, ok := store.GetCommittedRequestState(requestID, gen)
	require.True(t, ok)
	require.NotNil(t, st.ReplyMessageID)
	require.Equal(t, reply.ID, *st.ReplyMessageID)
	return requestID, gen, bundle
}

func TestConversationManagerSystemConversationsAndCRUD(t *testing.T) {
	dir := t.TempDir()
	m := newTestManager(t, Options{DataDir: dir, DefaultConvDir: dir})

	// Default is always listed, inbox is hidden while empty.
	list := m.List()
	require.Len(t, list, 1)
	require.Equal(t, DefaultConversationID, list[0].ID)
	require.Equal(t, DefaultConversationTitle, list[0].Title)
	require.False(t, list[0].Readonly)
	require.False(t, list[0].System)
	require.False(t, list[0].HiddenWhenEmpty)

	inbox := m.Get(InboxConversationID)
	require.NotNil(t, inbox)
	require.Equal(t, InboxConversationTitle, inbox.Meta.Title)
	require.True(t, inbox.Meta.Readonly)
	require.True(t, inbox.Meta.System)
	require.True(t, inbox.Meta.HiddenWhenEmpty)

	// Once inbox has a message, it appears in List().
	inbox.MessageStore.AddSimple("user", "scheduled")
	var foundInbox bool
	for _, item := range m.List() {
		if item.ID == InboxConversationID {
			foundInbox = true
			require.Equal(t, 1, item.MessageCount)
		}
	}
	require.True(t, foundInbox)

	// Protected conversations refuse delete & rename.
	require.False(t, m.Delete(DefaultConversationID, nil))
	require.False(t, m.Delete(InboxConversationID, nil))
	require.False(t, m.SetTitle(DefaultConversationID, "Renamed"))
	require.False(t, m.UpdateTitle(InboxConversationID, "Renamed"))

	// CreateWithID is idempotent and updates title.
	created, err := m.CreateWithID("likeable-123", "Likeable Project")
	require.NoError(t, err)
	require.Equal(t, "likeable-123", created.ID)
	require.Equal(t, "Likeable Project", created.Title)

	again, err := m.CreateWithID("likeable-123", "Updated Project")
	require.NoError(t, err)
	require.Equal(t, "Updated Project", again.Title)

	// UpdateTitle updates title.
	require.True(t, m.UpdateTitle("likeable-123", "Final Title"))
	require.Equal(t, "Final Title", m.Get("likeable-123").Meta.Title)
	require.False(t, m.UpdateTitle("does-not-exist", "Nope"))

	// Rejects unsafe IDs.
	_, err = m.CreateWithID("../escape", "bad")
	require.ErrorContains(t, err, "conversation id")
	_, err = m.CreateWithID(strings.Repeat("x", 129))
	require.ErrorContains(t, err, "conversation id")
	maxMeta, err := m.CreateWithID(strings.Repeat("x", 128))
	require.NoError(t, err)
	require.Len(t, maxMeta.ID, 128)

	// Delete removes directory from disk.
	convDir := filepath.Join(dir, "conversations", "likeable-123")
	_, err = os.Stat(convDir)
	require.NoError(t, err)
	require.True(t, m.Delete("likeable-123", nil))
	_, err = os.Stat(convDir)
	require.True(t, os.IsNotExist(err))
	require.Nil(t, m.Get("likeable-123"))

	// SanitizeConversationID.
	require.Equal(t, "default", SanitizeConversationID("///"))
	require.Equal(t, "abc_123-x", SanitizeConversationID("  abc///123-x  "))
}

func TestConversationManagerRegistrationAliasesTombstonesAndRetirement(t *testing.T) {
	t.Run("durable .conversation.json registration survives restart before index.json flush", func(t *testing.T) {
		dir := t.TempDir()
		m := newTestManager(t, Options{DataDir: dir, DefaultConvDir: dir})
		reqID, gen, _ := createLinkedConversation(t, m, "durable-reg")

		// Intentionally do NOT wait for 300ms index.json debounce — open fresh manager immediately.
		reopened := newTestManager(t, Options{DataDir: dir, DefaultConvDir: dir})
		b := reopened.Get("durable-reg")
		require.NotNil(t, b)
		st, ok := b.MessageStore.GetCommittedRequestState(reqID, gen)
		require.True(t, ok)
		require.NotNil(t, st.ReplyMessageID)
	})

	t.Run("recreated conversation cannot link request from deleted conversation", func(t *testing.T) {
		dir := t.TempDir()
		m := newTestManager(t, Options{DataDir: dir, DefaultConvDir: dir})
		reqID, gen, oldBundle := createLinkedConversation(t, m, "linked-project")

		var order []string
		require.True(t, m.Delete("linked-project", func() {
			order = append(order, fmt.Sprintf("gen-active=%v", oldBundle.MessageStore.MatchesGeneration(gen)))
			order = append(order, "beforeCleanup")
		}))
		require.Equal(t, []string{"gen-active=false", "beforeCleanup"}, order)
		require.Nil(t, m.Get("linked-project"))
		_, ok := oldBundle.MessageStore.GetCommittedRequestState(reqID, gen)
		require.False(t, ok)

		_, err := m.CreateWithID("linked-project")
		require.NoError(t, err)
		recreated := m.Get("linked-project").MessageStore
		newGen, err := recreated.DeliveryGeneration()
		require.NoError(t, err)
		require.NotEqual(t, gen, newGen)
		require.Empty(t, recreated.All())
		_, ok = recreated.GetCommittedRequestState(reqID, gen)
		require.False(t, ok)
	})

	t.Run("symlink and physical directory alias rejection", func(t *testing.T) {
		dir := t.TempDir()
		m := newTestManager(t, Options{DataDir: dir, DefaultConvDir: dir})

		upper := "Case-Thread"
		lower := strings.ToLower(upper)
		_, err := m.CreateWithID(upper)
		require.NoError(t, err)

		if _, statErr := os.Stat(m.DataDirFor(lower)); statErr == nil {
			// Case-insensitive filesystem (e.g. macOS APFS): lower aliases upper.
			_, err = m.CreateWithID(lower)
			require.ErrorContains(t, err, "directory is already in use")
		} else {
			// Case-sensitive filesystem (e.g. Linux ext4): distinct directories allowed.
			_, err = m.CreateWithID(lower)
			require.NoError(t, err)
			require.NotEqual(t, m.Get(upper), m.Get(lower))
		}

		// Explicit symlink pointing to upper's directory is rejected.
		alias := "thread-alias"
		require.NoError(t, os.Symlink(m.DataDirFor(upper), m.DataDirFor(alias)))
		_, err = m.CreateWithID(alias)
		require.ErrorContains(t, err, "directory is already in use")
		require.Nil(t, m.Get(alias))

		// Symlink pointing to an external directory is rejected as symbolic link.
		extTarget := t.TempDir()
		symID := "sym-conv"
		require.NoError(t, os.Symlink(extTarget, m.DataDirFor(symID)))
		_, err = m.CreateWithID(symID)
		require.ErrorContains(t, err, "symbolic link")
	})

	t.Run("failed delete rollback preserves live bundle, history and generation after rename or dir-sync faults", func(t *testing.T) {
		for _, phase := range []string{"rename", "directory sync"} {
			t.Run(phase, func(t *testing.T) {
				dir := t.TempDir()
				m := newTestManager(t, Options{DataDir: dir, DefaultConvDir: dir})
				reqID, gen, bundle := createLinkedConversation(t, m, "fault-conv")
				convDir := m.DataDirFor("fault-conv")
				histBefore, err := os.ReadFile(filepath.Join(convDir, "messages.json"))
				require.NoError(t, err)

				origRename := m.fs.rename
				origSync := m.fs.syncDir
				renamed := false
				m.fs.rename = func(from, to string) error {
					if from == convDir {
						if phase == "rename" {
							return errors.New("injected rename failure")
						}
						renamed = true
					}
					return origRename(from, to)
				}
				m.fs.syncDir = func(d string) error {
					if phase == "directory sync" && renamed {
						renamed = false
						return errors.New("injected directory sync failure")
					}
					return origSync(d)
				}

				called := false
				ok := m.Delete("fault-conv", func() { called = true })
				m.fs.rename = origRename
				m.fs.syncDir = origSync

				require.False(t, ok)
				require.False(t, called)
				require.Equal(t, bundle, m.Get("fault-conv"))
				histAfter, err := os.ReadFile(filepath.Join(convDir, "messages.json"))
				require.NoError(t, err)
				require.Equal(t, string(histBefore), string(histAfter))
				require.True(t, bundle.MessageStore.MatchesGeneration(gen))
				st, ok := bundle.MessageStore.GetCommittedRequestState(reqID, gen)
				require.True(t, ok)
				require.NotNil(t, st.ReplyMessageID)
			})
		}
	})

	t.Run("failed retired cleanup retries only retired dir and stale index cannot restore deleted bundle", func(t *testing.T) {
		dir := t.TempDir()
		m := newTestManager(t, Options{DataDir: dir, DefaultConvDir: dir})
		reqID, gen, _ := createLinkedConversation(t, m, "stale-idx")
		require.NoError(t, m.FlushIndex())
		indexPath := filepath.Join(dir, "conversations", "index.json")
		staleIndex, err := os.ReadFile(indexPath)
		require.NoError(t, err)

		origRemoveAll := m.fs.removeAll
		m.fs.removeAll = func(p string) error {
			if strings.Contains(p, retiredPrefix) {
				return errors.New("injected cleanup failure")
			}
			return origRemoveAll(p)
		}
		require.True(t, m.Delete("stale-idx", nil))
		m.fs.removeAll = origRemoveAll

		// Overwrite index.json with stale index pointing to deleted ID.
		require.NoError(t, os.WriteFile(indexPath, staleIndex, 0o600))
		reopened := newTestManager(t, Options{DataDir: dir, DefaultConvDir: dir})
		require.Nil(t, reopened.Get("stale-idx"))

		// Recreate same ID cleanly.
		_, err = reopened.CreateWithID("stale-idx")
		require.NoError(t, err)
		rep := reopened.Get("stale-idx").MessageStore
		_, ok := rep.GetCommittedRequestState(reqID, gen)
		require.False(t, ok)
		row := rep.AddSimple("user", "replacement")
		require.NoError(t, rep.Flush(true))
		require.Equal(t, 0, reopened.retryRetiredCleanup())

		raw, err := os.ReadFile(filepath.Join(reopened.DataDirFor("stale-idx"), "messages.json"))
		require.NoError(t, err)
		require.Contains(t, string(raw), row.ID)
	})

	t.Run("legacy tombstones preserved on disk and live indexed owner clears its tombstone", func(t *testing.T) {
		dir := t.TempDir()
		root := filepath.Join(dir, "conversations")
		ids := []string{"reserved-deletion", "replacement"}
		createdAt := "2025-01-01T00:00:00.000Z"
		for _, id := range ids {
			d := filepath.Join(root, id)
			require.NoError(t, os.MkdirAll(d, 0o755))
			msgJSON := fmt.Sprintf(`[{"id":%q,"role":"user","body":%q,"created_at":%q}]`, id, id, createdAt)
			require.NoError(t, os.WriteFile(filepath.Join(d, "messages.json"), []byte(msgJSON), 0o600))
		}
		tombs := []conversationTombstone{
			{ID: ids[0], Dir: filepath.Join(root, ids[0]), TombstonedAt: createdAt},
			{ID: ids[1], Dir: filepath.Join(root, ids[1]), TombstonedAt: createdAt},
		}
		tombBytes, err := json.Marshal(tombs)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(root, "tombstones.json"), tombBytes, 0o600))

		idxBytes, err := json.Marshal([]persistedConversationMeta{
			{ID: ids[1], Title: ids[1], CreatedAt: createdAt, LastMessageAt: createdAt},
		})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(root, "index.json"), idxBytes, 0o600))

		m := newTestManager(t, Options{DataDir: dir, DefaultConvDir: dir})
		require.NotNil(t, m.Get(ids[1]))
		require.Equal(t, ids[1], m.Get(ids[1]).MessageStore.All()[0].Body)
		require.Nil(t, m.Get(ids[0]))
		_, err = m.CreateWithID(ids[0])
		require.ErrorContains(t, err, "pending removal")

		// Legacy tombstone directories are NOT deleted on disk.
		for _, id := range ids {
			_, statErr := os.Stat(filepath.Join(root, id, "messages.json"))
			require.NoError(t, statErr)
		}
	})
}

func TestEraseDefaultAndMountTable(t *testing.T) {
	t.Run("preserves root dir inode, mount points, bind-mounted sources and cleans retired copies", func(t *testing.T) {
		rawDir := t.TempDir()
		dir, err := filepath.EvalSymlinks(rawDir)
		require.NoError(t, err)
		root := filepath.Join(dir, "default")
		mountInfoFile := filepath.Join(dir, "fake-mountinfo")

		m := newTestManager(t, Options{
			DataDir:        dir,
			DefaultConvDir: root,
			MountInfoPath:  mountInfoFile,
		})
		defStore := m.Get(DefaultConversationID).MessageStore
		gen, err := defStore.DeliveryGeneration()
		require.NoError(t, err)
		defStore.AddSimple("assistant", "live reply")
		require.NoError(t, defStore.Flush(true))

		writeRel := func(rel, body string) {
			p := filepath.Join(root, rel)
			require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
			require.NoError(t, os.WriteFile(p, []byte(body), 0o600))
		}
		writeRel("workspace/main file.md", "delivered instructions")
		writeRel("workspace/notes.txt", "agent notes")
		writeRel("native-home/node/.credentials", "provider login")
		writeRel("uploads/a.bin", "upload")

		home := filepath.Join(dir, "home-node")
		require.NoError(t, os.Symlink(filepath.Join(root, "native-home", "node"), home))

		// Legacy retired copy of default from an earlier release.
		legacyRetired := filepath.Join(dir, fmt.Sprintf("%s%s.11111111-1111-4111-8111-111111111111",
			retiredPrefix, base64.RawURLEncoding.EncodeToString([]byte(DefaultConversationID))))
		require.NoError(t, os.MkdirAll(filepath.Join(legacyRetired, "workspace"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(legacyRetired, "messages.json"), []byte(`[{"body":"old"}]`), 0o600))

		escapedMountFile := strings.ReplaceAll(filepath.Join(root, "workspace", "main file.md"), " ", `\040`)
		mountInfo := strings.Join([]string{
			fmt.Sprintf("36 25 0:38 /volume %s rw - ext4 /dev/vda1 rw", dir),
			fmt.Sprintf("37 36 0:37 /delivered %s ro - ext4 /dev/vda1 ro", escapedMountFile),
			fmt.Sprintf("38 25 0:38 /volume/default/native-home/node %s rw - ext4 /dev/vda1 rw", home),
		}, "\n")
		require.NoError(t, os.WriteFile(mountInfoFile, []byte(mountInfo), 0o600))

		_, inoBefore, _, _, _, err := stores.FileStatIdentity(root)
		require.NoError(t, err)

		destroyed := false
		ok := m.EraseDefault(func() { destroyed = true })
		require.True(t, ok)
		require.True(t, destroyed)

		// Default root directory stayed in place (same inode).
		_, inoAfter, _, _, _, err := stores.FileStatIdentity(root)
		require.NoError(t, err)
		require.Equal(t, inoBefore, inoAfter)

		// Exact mount point kept untouched; ordinary sibling removed.
		kept, err := os.ReadFile(filepath.Join(root, "workspace", "main file.md"))
		require.NoError(t, err)
		require.Equal(t, "delivered instructions", string(kept))
		wsEntries, err := os.ReadDir(filepath.Join(root, "workspace"))
		require.NoError(t, err)
		require.Len(t, wsEntries, 1)
		require.Equal(t, "main file.md", wsEntries[0].Name())

		// Bind-mounted directory emptied but NOT removed.
		homeEntries, err := os.ReadDir(home)
		require.NoError(t, err)
		require.Empty(t, homeEntries)

		// Uploads removed.
		_, err = os.Stat(filepath.Join(root, "uploads"))
		require.True(t, os.IsNotExist(err))

		// Legacy retired copy removed.
		_, err = os.Stat(legacyRetired)
		require.True(t, os.IsNotExist(err))

		// Fresh default store is empty and has a new generation.
		fresh := m.Get(DefaultConversationID)
		require.NotNil(t, fresh)
		require.Empty(t, fresh.MessageStore.All())
		newGen, err := fresh.MessageStore.DeliveryGeneration()
		require.NoError(t, err)
		require.NotEqual(t, gen, newGen)
	})

	t.Run("the history is gone before anything else, so a crash cannot bring it back", func(t *testing.T) {
		dir := t.TempDir()
		root := filepath.Join(dir, "default")
		m := newTestManager(t, Options{DataDir: dir, DefaultConvDir: root})
		bundle := m.Get(DefaultConversationID)
		bundle.MessageStore.AddSimple("user", "private note")
		require.NoError(t, bundle.MessageStore.Flush(true))
		bundle.ActivityStore.CreateWithEntry(types.StoredStoryEntry{ID: "s1", Type: "step", Message: "private step"})
		require.NoError(t, bundle.ActivityStore.Flush())
		require.NoError(t, os.WriteFile(filepath.Join(root, "messages.previous.json"), []byte(`[]`), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(root, "a-large-file.bin"), []byte("x"), 0o600))

		origUnlink := m.fs.unlink
		var left []string
		m.fs.unlink = func(p string) error {
			if filepath.Base(p) == "a-large-file.bin" {
				for _, name := range historyFiles {
					if _, err := os.Stat(filepath.Join(root, name)); err == nil {
						left = append(left, name)
					}
				}
			}
			return origUnlink(p)
		}
		require.True(t, m.EraseDefault(nil))
		require.Empty(t, left)
		require.NoFileExists(t, filepath.Join(root, "a-large-file.bin"))
	})

	t.Run("a reader during the erase waits and sees the empty conversation", func(t *testing.T) {
		dir := t.TempDir()
		m := newTestManager(t, Options{DataDir: dir, DefaultConvDir: filepath.Join(dir, "default")})
		old := m.Get(DefaultConversationID).MessageStore
		old.AddSimple("user", "private note")
		require.NoError(t, old.Flush(true))

		unlinking := make(chan struct{})
		release := make(chan struct{})
		origUnlink := m.fs.unlink
		m.fs.unlink = func(p string) error {
			if filepath.Base(p) == "messages.json" {
				close(unlinking)
				<-release
			}
			return origUnlink(p)
		}
		erased := make(chan bool, 1)
		go func() { erased <- m.EraseDefault(nil) }()
		<-unlinking

		read := make(chan []types.StoredMessage, 1)
		go func() {
			msgs, _ := m.Messages(DefaultConversationID)
			read <- msgs
		}()
		select {
		case msgs := <-read:
			t.Fatalf("read %d messages while the conversation was erased", len(msgs))
		case <-time.After(100 * time.Millisecond):
		}
		close(release)
		require.True(t, <-erased)
		require.Empty(t, <-read)
		require.Empty(t, m.Get(DefaultConversationID).MessageStore.All())
	})

	t.Run("ignores EBUSY errors and propagates non-EBUSY removal failures", func(t *testing.T) {
		dir := t.TempDir()
		root := filepath.Join(dir, "default")
		m := newTestManager(t, Options{DataDir: dir, DefaultConvDir: root})
		busyFile := filepath.Join(root, "workspace", "main.md")
		require.NoError(t, os.MkdirAll(filepath.Dir(busyFile), 0o755))
		require.NoError(t, os.WriteFile(busyFile, []byte("busy"), 0o600))

		origUnlink := m.fs.unlink
		m.fs.unlink = func(p string) error {
			if strings.HasSuffix(p, "main.md") {
				return &os.PathError{Op: "remove", Path: p, Err: syscall.EBUSY}
			}
			return origUnlink(p)
		}
		require.True(t, m.EraseDefault(nil))
		m.fs.unlink = origUnlink
		data, err := os.ReadFile(busyFile)
		require.NoError(t, err)
		require.Equal(t, "busy", string(data))

		// Non-EBUSY failure returns false while still recreating a clean default store.
		stuckFile := filepath.Join(root, "uploads", "stuck.bin")
		require.NoError(t, os.MkdirAll(filepath.Dir(stuckFile), 0o755))
		require.NoError(t, os.WriteFile(stuckFile, []byte("stuck"), 0o600))
		m.fs.unlink = func(p string) error {
			if strings.HasSuffix(p, "stuck.bin") {
				return errors.New("injected unlink failure")
			}
			return origUnlink(p)
		}
		require.False(t, m.EraseDefault(nil))
		m.fs.unlink = origUnlink
		require.NotNil(t, m.Get(DefaultConversationID))
		require.Empty(t, m.Get(DefaultConversationID).MessageStore.All())
	})
}

func TestForkConversationAndUploads(t *testing.T) {
	dir := t.TempDir()
	m := newTestManager(t, Options{DataDir: dir, DefaultConvDir: filepath.Join(dir, "default")})

	meta, err := m.CreateWithID("source", "Review")
	require.NoError(t, err)
	require.Equal(t, "source", meta.ID)

	src := m.Get("source")
	gen, err := src.MessageStore.DeliveryGeneration()
	require.NoError(t, err)

	reqID := "a1111111-1111-4111-8111-111111111111"
	_, err = src.MessageStore.Add(stores.AddMessageOptions{
		Role:      "user",
		Body:      "question",
		ImageURLs: []string{"image.png", "symlink", "../escape"},
		Attachments: []types.AttachmentMetadata{
			{StoredFilename: "doc.pdf", OriginalFilename: "Doc.pdf", Kind: "document"},
		},
		Request: &stores.RequestAddition{
			ID: reqID,
			Metadata: types.StoredApiRequest{
				StoreGeneration: gen,
				Fingerprint:     "private",
				Text:            "question",
				BusyPolicy:      "reject",
				State:           "completed",
			},
		},
	})
	require.NoError(t, err)
	_, err = src.MessageStore.Add(stores.AddMessageOptions{
		Role:           "assistant",
		Body:           "reply",
		ReplyRequestID: reqID,
	})
	require.NoError(t, err)
	src.ActivityStore.CreateWithEntry(types.StoredStoryEntry{ID: "st1", Type: "step", Message: "Thinking"})
	src.ModelStore().Set("gpt-5.4")
	src.EffortStore().Set("high")
	require.NoError(t, src.ModelStore().Flush())
	require.NoError(t, src.EffortStore().Flush())
	m.MarkTurnStarted("source", reqID)

	uploadsDir := filepath.Join(m.DataDirFor("source"), "uploads")
	require.NoError(t, os.MkdirAll(uploadsDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(uploadsDir, "image.png"), []byte("photo"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(uploadsDir, "image.png.attachment.json"), []byte(`{"ok":true}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(uploadsDir, "doc.pdf"), []byte("pdfdata"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(uploadsDir, "other"), []byte("unreferenced"), 0o600))
	require.NoError(t, os.Symlink(filepath.Join(uploadsDir, "other"), filepath.Join(uploadsDir, "symlink")))

	forkMeta, err := m.ForkConversation("source")
	require.NoError(t, err)
	require.Equal(t, "Review (fork)", forkMeta.Title)
	require.Equal(t, 2, forkMeta.MessageCount)

	forked := m.Get(forkMeta.ID)
	require.NotNil(t, forked)
	forkMsgs := forked.MessageStore.All()
	require.Len(t, forkMsgs, 2)
	require.Nil(t, forkMsgs[0].ApiRequest)
	require.Empty(t, forkMsgs[1].ReplyRequestID)
	require.False(t, forked.MessageStore.HasAttributionMetadata())

	// Source was NOT mutated.
	srcMsgs := src.MessageStore.All()
	require.NotNil(t, srcMsgs[0].ApiRequest)
	require.Equal(t, reqID, srcMsgs[1].ReplyRequestID)

	// Activities, model, and effort were cloned.
	require.Len(t, forked.ActivityStore.All(), 1)
	require.Equal(t, "gpt-5.4", forked.ModelStore().Get())
	require.Equal(t, "high", forked.EffortStore().Get())

	// Only referenced regular uploads (+ .attachment.json) were copied.
	copiedUploads := filepath.Join(m.DataDirFor(forkMeta.ID), "uploads")
	imgData, err := os.ReadFile(filepath.Join(copiedUploads, "image.png"))
	require.NoError(t, err)
	require.Equal(t, "photo", string(imgData))
	_, err = os.Stat(filepath.Join(copiedUploads, "image.png.attachment.json"))
	require.NoError(t, err)
	pdfData, err := os.ReadFile(filepath.Join(copiedUploads, "doc.pdf"))
	require.NoError(t, err)
	require.Equal(t, "pdfdata", string(pdfData))
	_, err = os.Stat(filepath.Join(copiedUploads, "other"))
	require.True(t, os.IsNotExist(err))
	_, err = os.Stat(filepath.Join(copiedUploads, "symlink"))
	require.True(t, os.IsNotExist(err))

	// Fork does not inherit turn-in-progress.json.
	_, err = os.Stat(filepath.Join(m.DataDirFor(forkMeta.ID), TurnMarkerFile))
	require.True(t, os.IsNotExist(err))

	// Inbox and missing conversations cannot be forked.
	_, err = m.ForkConversation(InboxConversationID)
	require.Error(t, err)
	_, err = m.ForkConversation("unknown")
	require.Error(t, err)
}

func TestTurnMarkersRecoveryAndClaudeSessionMarkers(t *testing.T) {
	t.Run("turn marker recovery appends once and skips already settled identified turn", func(t *testing.T) {
		dir := t.TempDir()
		m1 := newTestManager(t, Options{DataDir: dir, DefaultConvDir: dir})

		meta, err := m1.Create("interrupted")
		require.NoError(t, err)
		m1.MarkTurnStarted(meta.ID)
		markerPath := filepath.Join(m1.DataDirFor(meta.ID), TurnMarkerFile)
		_, err = os.Stat(markerPath)
		require.NoError(t, err)

		// Also create an identified settled turn with a stale turn marker -> must NOT append notice.
		reqID, gen, settledBundle := createLinkedConversation(t, m1, "settled-conv")
		m1.MarkTurnStarted("settled-conv", reqID)

		require.NoError(t, m1.Close())

		m2 := newTestManager(t, Options{DataDir: dir, DefaultConvDir: dir})
		recovered, err := m2.RecoverInterruptedTurns()
		require.NoError(t, err)
		require.Equal(t, []string{meta.ID}, recovered)

		msgs, err := m2.Messages(meta.ID)
		require.NoError(t, err)
		require.Len(t, msgs, 1)
		require.Equal(t, "assistant", msgs[0].Role)
		require.Equal(t, InterruptedTurnNotice, msgs[0].Body)
		_, err = os.Stat(markerPath)
		require.True(t, os.IsNotExist(err))

		// Settled conversation marker was cleared with no extra notice.
		_, err = os.Stat(filepath.Join(m2.DataDirFor("settled-conv"), TurnMarkerFile))
		require.True(t, os.IsNotExist(err))
		settledMsgs, err := m2.Messages("settled-conv")
		require.NoError(t, err)
		require.Len(t, settledMsgs, 2)
		st, ok := m2.Get("settled-conv").MessageStore.GetCommittedRequestState(reqID, gen)
		require.True(t, ok)
		require.NotNil(t, st.ReplyMessageID)
		_ = settledBundle
		require.NoError(t, m2.Close())

		// Second startup adds nothing.
		m3 := newTestManager(t, Options{DataDir: dir, DefaultConvDir: dir})
		recovered2, err := m3.RecoverInterruptedTurns()
		require.NoError(t, err)
		require.Empty(t, recovered2)
	})

	t.Run("Claude session markers with default legacy workspace fallback", func(t *testing.T) {
		dir := t.TempDir()
		m := newTestManager(t, Options{DataDir: dir, DefaultConvDir: dir})
		meta, err := m.Create("claude-test")
		require.NoError(t, err)

		require.Empty(t, m.GetClaudeSessionMarker(meta.ID))
		require.True(t, m.SetClaudeSessionMarker(meta.ID, "abc-123-native-session"))
		require.Equal(t, "abc-123-native-session", m.GetClaudeSessionMarker(meta.ID))
		require.True(t, m.SetClaudeSessionMarker(meta.ID, ""))
		require.Empty(t, m.GetClaudeSessionMarker(meta.ID))

		legacyDir := filepath.Join(dir, "claude_workspace")
		require.NoError(t, os.MkdirAll(legacyDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(legacyDir, ".claude_session"), []byte("legacy-default-session"), 0o600))
		require.Equal(t, "legacy-default-session", m.GetClaudeSessionMarker(DefaultConversationID))
		require.True(t, m.SetClaudeSessionMarker(DefaultConversationID, ""))
		require.Empty(t, m.GetClaudeSessionMarker(DefaultConversationID))
		_, err = os.Stat(filepath.Join(legacyDir, ".claude_session"))
		require.True(t, os.IsNotExist(err))
	})

	t.Run("shared global AgentModeStore and list ordering by lastMessageAt", func(t *testing.T) {
		dir := t.TempDir()
		m := newTestManager(t, Options{DataDir: dir, DefaultConvDir: filepath.Join(dir, "default")})
		c1, err := m.CreateWithID("c1", "First")
		require.NoError(t, err)
		time.Sleep(5 * time.Millisecond)
		c2, err := m.CreateWithID("c2", "Second")
		require.NoError(t, err)
		time.Sleep(5 * time.Millisecond)
		m.Touch(c1.ID)

		listed := m.List()
		require.Equal(t, c1.ID, listed[0].ID)
		require.Equal(t, c2.ID, listed[1].ID)

		// Shared global mode.json at DataDir root.
		mode, ok := m.Get(c1.ID).AgentModeStore().Set("casting")
		require.True(t, ok)
		require.Equal(t, "Casting...", mode)
		require.Equal(t, "Casting...", m.Get(c2.ID).AgentModeStore().Get())
		require.Equal(t, filepath.Join(dir, "mode.json"), m.AgentModeStore().Path())
	})

	t.Run("IsRetiring, WaitForRetirement barrier and ReconcileInterruptedPublications", func(t *testing.T) {
		dir := t.TempDir()
		m := newTestManager(t, Options{DataDir: dir, DefaultConvDir: dir})
		_, err := m.CreateWithID("retire-barrier")
		require.NoError(t, err)

		entered := make(chan struct{})
		release := make(chan struct{})
		done := make(chan bool, 1)
		go func() {
			done <- m.Delete("retire-barrier", func() {
				close(entered)
				<-release
			})
		}()

		<-entered
		require.True(t, m.IsRetiring("retire-barrier"))
		waitCh := m.WaitForRetirement("retire-barrier")
		require.NotNil(t, waitCh)
		// Second concurrent delete while retiring returns false immediately.
		require.False(t, m.Delete("retire-barrier", nil))
		close(release)
		<-waitCh
		require.True(t, <-done)
		require.False(t, m.IsRetiring("retire-barrier"))
		require.Nil(t, m.WaitForRetirement("retire-barrier"))

		errs := m.ReconcileInterruptedPublications()
		require.Empty(t, errs)
	})
}

func TestForkExcludesMissingUploadReferencesAndOrphanedSidecars(t *testing.T) {
	dir := t.TempDir()
	m := newTestManager(t, Options{DataDir: dir, DefaultConvDir: filepath.Join(dir, "default")})
	source, err := m.Create("Source")
	require.NoError(t, err)
	uploads := filepath.Join(m.DataDirFor(source.ID), "uploads")
	require.NoError(t, os.MkdirAll(uploads, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(uploads, "kept.png"), []byte("existing"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(uploads, "missing.pdf.attachment.json"), []byte("{}"), 0o600))
	src := m.Get(source.ID).MessageStore
	_, err = src.Add(stores.AddMessageOptions{
		Role: "user", Body: "history", ImageURLs: []string{"missing.png", "kept.png"},
		AttachmentFilenames: []string{"missing.pdf"},
		Attachments:         []types.AttachmentMetadata{{StoredFilename: "missing.pdf", OriginalFilename: "Report.pdf", Kind: "document"}, {StoredFilename: "kept.png", Kind: "image"}},
	})
	require.NoError(t, err)
	fork, err := m.ForkConversation(source.ID)
	require.NoError(t, err)
	copied := m.Get(fork.ID).MessageStore.All()
	require.Len(t, copied, 1)
	require.Equal(t, "history", copied[0].Body)
	assert.Equal(t, []string{"kept.png"}, copied[0].ImageURLs)
	assert.Empty(t, copied[0].AttachmentFilenames)
	require.Len(t, copied[0].Attachments, 1)
	require.Equal(t, "kept.png", copied[0].Attachments[0].StoredFilename)
	assert.NoFileExists(t, filepath.Join(m.DataDirFor(fork.ID), "uploads", "missing.pdf.attachment.json"))
	assert.Len(t, src.All()[0].Attachments, 2)
	assert.FileExists(t, filepath.Join(uploads, "missing.pdf.attachment.json"))
}
