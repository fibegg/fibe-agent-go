package checkpoints

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/fibegg/fibe-agent-go/internal/types"
	"github.com/stretchr/testify/require"
)

// --- Test Fakes ---

type fakePlaygrounds struct {
	mu    sync.RWMutex
	repos []RepoInfo
	dirs  map[string]string
}

func (f *fakePlaygrounds) GetRepos(_ context.Context) ([]RepoInfo, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	out := make([]RepoInfo, len(f.repos))
	copy(out, f.repos)
	return out, nil
}

func (f *fakePlaygrounds) RequireRepoDir(_ context.Context, repo string) (string, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	dir, ok := f.dirs[repo]
	if !ok || dir == "" {
		return "", errors.New("repo not found")
	}
	return dir, nil
}

type fakeConversations struct {
	mu       sync.RWMutex
	missing  map[string]bool
	readonly map[string]bool
	retiring map[string]bool
}

func newFakeConversations() *fakeConversations {
	return &fakeConversations{
		missing:  map[string]bool{"missing": true},
		readonly: map[string]bool{"locked": true},
		retiring: map[string]bool{},
	}
}

func (f *fakeConversations) GetConversation(id string) (ConversationInfo, bool) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if f.missing[id] {
		return ConversationInfo{}, false
	}
	return ConversationInfo{Readonly: f.readonly[id]}, true
}

func (f *fakeConversations) IsRetiring(id string) bool {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.retiring[id]
}

type fakeSessions struct {
	mu      sync.RWMutex
	states  []SessionState
	actions map[string]struct{}
}

func newFakeSessions() *fakeSessions {
	return &fakeSessions{
		actions: make(map[string]struct{}),
	}
}

func (f *fakeSessions) AllSessions() []SessionState {
	f.mu.RLock()
	defer f.mu.RUnlock()
	out := make([]SessionState, len(f.states))
	copy(out, f.states)
	return out
}

func (f *fakeSessions) SetSessions(states []SessionState) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.states = states
}

func (f *fakeSessions) HasSessionActions() bool {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return len(f.actions) > 0
}

func (f *fakeSessions) AddSessionAction(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.actions[id] = struct{}{}
}

func (f *fakeSessions) DeleteSessionAction(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.actions, id)
}

// --- Fixture Helpers ---

type testEnv struct {
	t        *testing.T
	root     string
	pg       *fakePlaygrounds
	convs    *fakeConversations
	sessions *fakeSessions
	svc      *FileCheckpointsService
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	root := t.TempDir()
	e := &testEnv{
		t:        t,
		root:     root,
		pg:       &fakePlaygrounds{repos: []RepoInfo{{Service: "app", RepoRoot: root}}, dirs: map[string]string{"app": root}},
		convs:    newFakeConversations(),
		sessions: newFakeSessions(),
	}
	e.git("init", "-q", "-b", "main")
	e.put(".gitignore", "private/\nignored\n")
	e.put("dirty", "original")
	e.put("removed", "old")
	e.git("add", ".")
	e.git("-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-qm", "initial")
	e.put("dirty", "staged")
	e.git("add", "dirty")
	e.put("dirty", "my draft")
	e.svc = NewFileCheckpointsService(e.pg, e.convs, e.sessions)
	return e
}

func (e *testEnv) path(name string) string {
	return filepath.Join(e.root, name)
}

func (e *testEnv) put(name, value string) {
	e.t.Helper()
	p := e.path(name)
	require.NoError(e.t, os.MkdirAll(filepath.Dir(p), 0o755))
	require.NoError(e.t, os.WriteFile(p, []byte(value), 0o644))
}

func (e *testEnv) read(name string) string {
	e.t.Helper()
	b, err := os.ReadFile(e.path(name))
	require.NoError(e.t, err)
	return string(b)
}

func (e *testEnv) git(args ...string) string {
	e.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = e.root
	out, err := cmd.CombinedOutput()
	require.NoError(e.t, err, "git %v failed: %s", args, string(out))
	return strings.TrimSpace(string(out))
}

func requireHTTPError(t *testing.T, err error, status int, msgSubstr string) {
	t.Helper()
	require.Error(t, err)
	var httpErr *HTTPError
	require.ErrorAs(t, err, &httpErr)
	require.Equal(t, status, httpErr.StatusCode)
	if msgSubstr != "" {
		require.Contains(t, httpErr.Message, msgSubstr)
	}
}

// --- Ported Tests from file-checkpoints.service.test.ts ---

func TestTurnRestoresSelectedFilesAndUndoWithoutStaging(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	end := env.svc.BeforeTurn(ctx, "default")
	require.NotNil(t, end, "expected turn capture callback")

	env.put("dirty", "result")
	env.put("new file", "new")
	env.put("later", "created")
	require.NoError(t, os.Remove(env.path("removed")))
	end(ctx)

	env.put("later", "edited by me")

	entries, err := env.svc.List(ctx, "default", "app")
	require.NoError(t, err)
	require.Len(t, entries, 1)
	entry := entries[0]
	require.Equal(t, KindTurn, entry.Kind)
	require.NotEmpty(t, entry.ID)
	require.NotEmpty(t, entry.CreatedAt)

	prev, err := env.svc.Preview(ctx, "default", "app", entry.ID)
	require.NoError(t, err)
	require.Len(t, prev.Revision, 64)
	require.Contains(t, prev.Files, types.CheckpointPreviewFile{Path: "later", Action: "blocked"})
	require.Contains(t, prev.Files, types.CheckpointPreviewFile{Path: "removed", Action: "recreate"})
	require.Contains(t, prev.Files, types.CheckpointPreviewFile{Path: "new file", Action: "delete"})
	require.Contains(t, prev.Files, types.CheckpointPreviewFile{Path: "dirty", Action: "replace"})

	rawFiles, err := json.Marshal(prev.Files)
	require.NoError(t, err)
	require.NotContains(t, string(rawFiles), "my draft")

	// Blocked file cannot be restored.
	_, err = env.svc.RestoreFiles(ctx, "default", "app", entry.ID, prev.Revision, []string{"later"}, true)
	requireHTTPError(t, err, http.StatusConflict, "Preview changed")

	// Selective restore of unblocked files creates an undo "restore" checkpoint.
	afterRestore, err := env.svc.RestoreFiles(ctx, "default", "app", entry.ID, prev.Revision, []string{"new file", "removed", "dirty"}, true)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(afterRestore), 2)
	undo := afterRestore[0]
	require.Equal(t, KindRestore, undo.Kind)

	require.Equal(t, "my draft", env.read("dirty"))
	require.Equal(t, "staged", env.git("show", ":dirty"))
	require.Equal(t, "old", env.read("removed"))
	_, statErr := os.Stat(env.path("new file"))
	require.True(t, os.IsNotExist(statErr))
	require.Equal(t, "edited by me", env.read("later"))

	// Undo restores selected files back to post-turn state while keeping untouched ones.
	undoPrev, err := env.svc.Preview(ctx, "default", "app", undo.ID)
	require.NoError(t, err)
	_, err = env.svc.RestoreFiles(ctx, "default", "app", undo.ID, undoPrev.Revision, []string{"new file", "dirty"}, true)
	require.NoError(t, err)

	require.Equal(t, "result", env.read("dirty"))
	require.Equal(t, "new", env.read("new file"))
	require.Equal(t, "old", env.read("removed"))
}

func TestManualPreviewBoundToLiveContentBranchIndexAndAdmittedPaths(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.put("untracked", "hello")
	require.NoError(t, os.Chmod(env.path("untracked"), 0o755))

	saved, err := env.svc.Save(ctx, "default", "app")
	require.NoError(t, err)
	require.Len(t, saved, 1)
	id := saved[0].ID
	require.Equal(t, KindManual, saved[0].Kind)

	require.NoError(t, os.Chmod(env.path("untracked"), 0o644))
	env.put("dirty", "edit")

	prev, err := env.svc.Preview(ctx, "default", "app", id)
	require.NoError(t, err)

	// Disallowed / non-previewed paths are rejected.
	_, err = env.svc.RestoreFiles(ctx, "default", "app", id, prev.Revision, []string{"../other"}, true)
	requireHTTPError(t, err, http.StatusConflict, "Preview changed")
	_, err = env.svc.RestoreFiles(ctx, "default", "app", id, prev.Revision, []string{".git/config"}, true)
	requireHTTPError(t, err, http.StatusConflict, "Preview changed")

	// Stale revision after concurrent edit fails with 409 and mutates nothing.
	env.put("dirty", "changed after preview")
	_, err = env.svc.RestoreFiles(ctx, "default", "app", id, prev.Revision, []string{"dirty", "untracked"}, true)
	requireHTTPError(t, err, http.StatusConflict, "Preview changed")
	require.Equal(t, "changed after preview", env.read("dirty"))
	st, err := os.Stat(env.path("untracked"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o644), st.Mode().Perm())

	// Refreshing preview restores executable mode bit 0755.
	freshPrev, err := env.svc.Preview(ctx, "default", "app", id)
	require.NoError(t, err)
	_, err = env.svc.RestoreFiles(ctx, "default", "app", id, freshPrev.Revision, []string{"untracked"}, true)
	require.NoError(t, err)
	st, err = os.Stat(env.path("untracked"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o755), st.Mode().Perm())

	// Switching branches expires the checkpoint.
	env.git("checkout", "-qb", "other")
	_, err = env.svc.Preview(ctx, "default", "app", id)
	requireHTTPError(t, err, http.StatusConflict, "Checkpoint expired")

	// Returning to main and staging changes into index also expires the checkpoint.
	env.git("checkout", "-q", "main")
	env.git("add", "dirty")
	_, err = env.svc.Preview(ctx, "default", "app", id)
	requireHTTPError(t, err, http.StatusConflict, "Checkpoint expired")
}

func TestSkipsSecretsIgnoredOversizedBinaryAndLinkedFiles(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.put("ignored", "before")
	saved, err := env.svc.Save(ctx, "default", "app")
	require.NoError(t, err)
	id := saved[0].ID

	env.put("ignored", "value")
	env.put(".env.local", "SECRET=1")
	env.put(".env", "SECRET=2")
	env.put("certs/server.pem", "pem")
	env.put("certs/server.key", "key")
	env.put("certs/bundle.p12", "p12")
	env.put("certs/bundle.pfx", "pfx")
	env.put(".ssh/id_rsa", "rsa")
	env.put(".aws/credentials", "aws")
	env.put(".npmrc", "token")
	env.put("sub/credentials.json", "{}")
	env.put("big", strings.Repeat("x", maxFileBytes+1))
	env.put("binary", "a\x00b")
	require.NoError(t, os.WriteFile(env.path("invalid-utf8"), []byte{0xff, 0xfe, 0xfd}, 0o644))
	require.NoError(t, os.Symlink("dirty", env.path("alias")))
	require.NoError(t, os.Link(env.path("dirty"), env.path("hard")))

	prev, err := env.svc.Preview(ctx, "default", "app", id)
	require.NoError(t, err)
	require.Empty(t, prev.Files)

	require.NoError(t, os.Remove(env.path("hard")))
	env.put("dirty", "new")
	prev, err = env.svc.Preview(ctx, "default", "app", id)
	require.NoError(t, err)
	require.Len(t, prev.Files, 1)

	// Swap target leaf with symlink pointing to `removed`; restore must fail and keep `removed` intact.
	require.NoError(t, os.Remove(env.path("dirty")))
	require.NoError(t, os.Symlink("removed", env.path("dirty")))
	_, err = env.svc.RestoreFiles(ctx, "default", "app", id, prev.Revision, []string{"dirty"}, true)
	requireHTTPError(t, err, http.StatusConflict, "Preview changed")
	require.Equal(t, "old", env.read("removed"))
}

func TestScopeConfirmationBusySessionsOverlappingTurnsAndReset(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	// Overlapping turns: starting "other" increments generation and cancels "default"'s capture.
	end := env.svc.BeforeTurn(ctx, "default")
	other := env.svc.BeforeTurn(ctx, "other")
	require.NotNil(t, end)
	require.NotNil(t, other)
	env.put("dirty", "changed")
	end(ctx)
	other(ctx)

	listDefault, err := env.svc.List(ctx, "default", "app")
	require.NoError(t, err)
	require.Empty(t, listDefault)
	listOther, err := env.svc.List(ctx, "other", "app")
	require.NoError(t, err)
	require.Len(t, listOther, 1)

	saved, err := env.svc.Save(ctx, "default", "app")
	require.NoError(t, err)
	id := saved[0].ID

	// Scope checks across other, readonly, missing, inbox, retiring conversations.
	_, err = env.svc.Preview(ctx, "other", "app", id)
	requireHTTPError(t, err, http.StatusConflict, "Checkpoint expired")

	for _, cid := range []string{"locked", "missing", "inbox"} {
		_, err = env.svc.Preview(ctx, cid, "app", id)
		requireHTTPError(t, err, http.StatusNotFound, "Checkpoint unavailable")
	}

	env.convs.mu.Lock()
	env.convs.retiring["retiring-conv"] = true
	env.convs.mu.Unlock()
	_, err = env.svc.Preview(ctx, "retiring-conv", "app", id)
	requireHTTPError(t, err, http.StatusNotFound, "Checkpoint unavailable")

	// Path traversal repo name rejected with 404.
	_, err = env.svc.List(ctx, "default", "../foo")
	requireHTTPError(t, err, http.StatusNotFound, "Checkpoint unavailable")

	env.put("dirty", "new")
	prev, err := env.svc.Preview(ctx, "default", "app", id)
	require.NoError(t, err)

	// Confirm must be true; files must be non-empty, unique, <= 100.
	_, err = env.svc.RestoreFiles(ctx, "default", "app", id, prev.Revision, []string{"dirty"}, false)
	requireHTTPError(t, err, http.StatusBadRequest, "Select up to 100 files")

	_, err = env.svc.RestoreFiles(ctx, "default", "app", id, prev.Revision, nil, true)
	requireHTTPError(t, err, http.StatusBadRequest, "Select up to 100 files")

	_, err = env.svc.RestoreFiles(ctx, "default", "app", id, prev.Revision, []string{"dirty", "dirty"}, true)
	requireHTTPError(t, err, http.StatusBadRequest, "Select up to 100 files")

	tooMany := make([]string, 101)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("f%d", i)
	}
	_, err = env.svc.RestoreFiles(ctx, "default", "app", id, prev.Revision, tooMany, true)
	requireHTTPError(t, err, http.StatusBadRequest, "Select up to 100 files")

	// Busy sessions reject exclusive actions with 409 AGENT_BUSY.
	env.sessions.SetSessions([]SessionState{{IsProcessing: true}})
	_, err = env.svc.RestoreFiles(ctx, "default", "app", id, prev.Revision, []string{"dirty"}, true)
	requireHTTPError(t, err, http.StatusConflict, types.ErrorCodeAgentBusy)
	require.Equal(t, "new", env.read("dirty"))

	env.sessions.SetSessions([]SessionState{{QueuePreparations: 1}})
	_, err = env.svc.Save(ctx, "default", "app")
	requireHTTPError(t, err, http.StatusConflict, types.ErrorCodeAgentBusy)

	env.sessions.SetSessions([]SessionState{{QueuedTurnsCount: 2}})
	_, err = env.svc.Save(ctx, "default", "app")
	requireHTTPError(t, err, http.StatusConflict, types.ErrorCodeAgentBusy)

	// Preview is allowed even while a session is processing (only blocked while restoring).
	_, err = env.svc.Preview(ctx, "default", "app", id)
	require.NoError(t, err)

	env.sessions.SetSessions(nil)
	env.sessions.AddSessionAction("other")
	_, err = env.svc.Save(ctx, "default", "app")
	requireHTTPError(t, err, http.StatusConflict, types.ErrorCodeAgentBusy)
	env.sessions.DeleteSessionAction("other")

	// Clear resets history for conversation.
	env.svc.Clear("default")
	listAfterClear, err := env.svc.List(ctx, "default", "app")
	require.NoError(t, err)
	require.Empty(t, listAfterClear)
	// Other conversation entries remain intact.
	listOtherAfter, err := env.svc.List(ctx, "other", "app")
	require.NoError(t, err)
	require.Len(t, listOtherAfter, 1)
}

// --- Worktree Security, Descriptor Walk, Nested .git, and Edge Cases ---

func TestOpenParentNoFollowRejectsSymlinksAndNestedGit(t *testing.T) {
	env := newTestEnv(t)
	realRoot, err := resolveRealRoot(env.root)
	require.NoError(t, err)

	// Symlink directory traversal must be rejected.
	outside := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(outside, "escape.txt"), []byte("secret"), 0o644))
	require.NoError(t, os.Symlink(outside, env.path("linked-dir")))

	_, _, err = openParentNoFollow(realRoot, "linked-dir/escape.txt", false)
	require.Error(t, err)
	_, _, err = openParentNoFollow(realRoot, "linked-dir/new.txt", true)
	require.Error(t, err)

	// Nested .git directory (sub-repo) must be rejected.
	require.NoError(t, os.MkdirAll(env.path("subrepo/.git"), 0o755))
	env.put("subrepo/inside.txt", "nested")
	_, _, err = openParentNoFollow(realRoot, "subrepo/inside.txt", false)
	require.ErrorIs(t, err, errNestedGitRepo)

	// Nested .git file (git worktree/submodule link) must be rejected.
	require.NoError(t, os.MkdirAll(env.path("submod"), 0o755))
	env.put("submod/.git", "gitdir: ../.git/modules/submod\n")
	env.put("submod/inside.txt", "nested")
	_, _, err = openParentNoFollow(realRoot, "submod/inside.txt", false)
	require.ErrorIs(t, err, errNestedGitRepo)

	// Control chars and >= 64 path depth must be rejected.
	require.False(t, isAllowedPath("bad\x01name"))
	require.False(t, isAllowedPath("bad\x7fname"))
	require.False(t, isAllowedPath(strings.Repeat("a/", 64)+"file.txt"))
	require.True(t, isAllowedPath(strings.Repeat("a/", 62)+"file.txt"))

	// ScanWorktree treats files inside nested .git subrepos as excluded, never failing whole scan.
	snap, err := ScanWorktree(context.Background(), env.root)
	require.NoError(t, err)
	if v, ok := snap.Files["submod/inside.txt"]; ok {
		require.Equal(t, VersionExcluded, v.Kind)
	}
}

func TestDirectRestoreWorktreeSymlinkTOCTOUAndNestedRecreate(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	// Create a tracked nested file, commit it, snapshot, then delete the whole nested directory.
	env.put("nested/deep/file.txt", "deep content")
	require.NoError(t, os.Chmod(env.path("nested/deep/file.txt"), 0o755))
	env.git("add", "nested/deep/file.txt")
	env.git("-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-qm", "add nested")

	before, err := ScanWorktree(ctx, env.root)
	require.NoError(t, err)
	// Clean committed file reuses Git blob OID with no inline Data.
	nestedVer := before.Files["nested/deep/file.txt"]
	require.Equal(t, VersionPresent, nestedVer.Kind)
	require.NotEmpty(t, nestedVer.File.Blob)
	require.Empty(t, nestedVer.File.Data)

	require.NoError(t, os.RemoveAll(env.path("nested")))
	after, err := ScanWorktree(ctx, env.root)
	require.NoError(t, err)
	require.Equal(t, VersionAbsent, after.Files["nested/deep/file.txt"].Kind)

	changes := ChangesBetween(before, after)
	require.Len(t, changes, 1)

	// If a symlink appears at leaf before Linkat, RestoreWorktree must reject and not clobber target.
	require.NoError(t, os.MkdirAll(env.path("nested/deep"), 0o755))
	require.NoError(t, os.Symlink(env.path("removed"), env.path("nested/deep/file.txt")))
	err = RestoreWorktree(ctx, env.root, after.Identity, changes)
	require.Error(t, err)
	require.Equal(t, "old", env.read("removed"))

	// Clean up symlink + dir and restore normally -> recreates nested dirs & 0755 file from Git blob.
	require.NoError(t, os.RemoveAll(env.path("nested")))
	err = RestoreWorktree(ctx, env.root, after.Identity, changes)
	require.NoError(t, err)
	require.Equal(t, "deep content", env.read("nested/deep/file.txt"))
	st, err := os.Stat(env.path("nested/deep/file.txt"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o755), st.Mode().Perm())
}

func TestRestoreTransactionalRollbackOnPartialFailure(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	// Prepare 3 changes in one restore batch:
	// 1. replace: "a.txt" ("before-a" 0755 -> "after-a" 0644)
	// 2. delete:  "b.txt" (absent -> "created-b" 0644)
	// 3. recreate: "c.txt" ("before-c" 0644 -> deleted)
	env.put("a.txt", "before-a")
	require.NoError(t, os.Chmod(env.path("a.txt"), 0o755))
	env.put("c.txt", "before-c")
	before, err := ScanWorktree(ctx, env.root)
	require.NoError(t, err)

	env.put("a.txt", "after-a")
	require.NoError(t, os.Chmod(env.path("a.txt"), 0o644))
	env.put("b.txt", "created-b")
	require.NoError(t, os.Remove(env.path("c.txt")))
	after, err := ScanWorktree(ctx, env.root)
	require.NoError(t, err)

	changes := ChangesBetween(before, after)
	require.Len(t, changes, 3)

	// Simulate concurrent mutation on the 3rd file right before Phase 2 applies it.
	// This lets real replaceFileAt verification fail on index 2 after index 0 and index 1 already succeeded!
	err = restoreWorktreeWithHook(ctx, env.root, after.Identity, changes, func(index int, path string) error {
		if index == 2 {
			env.put(path, "concurrently created before linkat")
		}
		return nil
	})
	require.Error(t, err)

	// Index 0 ("a.txt") MUST be rolled back to "after-a" with mode 0644.
	require.Equal(t, "after-a", env.read("a.txt"))
	stA, statErr := os.Stat(env.path("a.txt"))
	require.NoError(t, statErr)
	require.Equal(t, os.FileMode(0o644), stA.Mode().Perm())

	// Index 1 ("b.txt") was deleted in Phase 2 and MUST be rolled back (recreated with "created-b").
	require.Equal(t, "created-b", env.read("b.txt"))

	// Index 2 ("c.txt") keeps the concurrent edit untouched (Linkat failed with EEXIST / verify failed).
	require.Equal(t, "concurrently created before linkat", env.read("c.txt"))

	// Verify no leftover .fibe-* temporary files remain in root.
	entries, err := os.ReadDir(env.root)
	require.NoError(t, err)
	for _, entry := range entries {
		require.False(t, strings.HasPrefix(entry.Name(), ".fibe-"), "leftover temp file %s", entry.Name())
	}
}

func TestFailedRestoreThatChangedNothingAddsNoCheckpoint(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores folder permissions")
	}
	env := newTestEnv(t)
	ctx := context.Background()
	require.NoError(t, os.MkdirAll(env.path("locked"), 0o755))
	env.put("locked/file", "before")
	end := env.svc.BeforeTurn(ctx, "default")
	require.NotNil(t, end)
	env.put("locked/file", "after")
	end(ctx)

	entries, err := env.svc.List(ctx, "default", "app")
	require.NoError(t, err)
	require.Len(t, entries, 1)
	prev, err := env.svc.Preview(ctx, "default", "app", entries[0].ID)
	require.NoError(t, err)

	require.NoError(t, os.Chmod(env.path("locked"), 0o555))
	t.Cleanup(func() { _ = os.Chmod(env.path("locked"), 0o755) })
	_, err = env.svc.RestoreFiles(ctx, "default", "app", entries[0].ID, prev.Revision, []string{"locked/file"}, true)
	requireHTTPError(t, err, http.StatusConflict, "Check files and refresh the preview")
	require.Equal(t, "after", env.read("locked/file"))

	remaining, err := env.svc.List(ctx, "default", "app")
	require.NoError(t, err)
	require.Equal(t, entries, remaining)
}

func TestRestoreReportsFilesItCouldNotPutBack(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	env.put("a.txt", "before-a")
	env.put("b.txt", "before-b")
	before, err := ScanWorktree(ctx, env.root)
	require.NoError(t, err)
	env.put("a.txt", "after-a")
	env.put("b.txt", "after-b")
	after, err := ScanWorktree(ctx, env.root)
	require.NoError(t, err)

	failed := errors.New("stopped")
	err = restoreWorktreeWithHook(ctx, env.root, after.Identity, ChangesBetween(before, after), func(index int, _ string) error {
		if index == 0 {
			return nil
		}
		env.put("a.txt", "edited meanwhile")
		return failed
	})
	require.ErrorIs(t, err, failed)
	require.ErrorIs(t, err, errRestoreIncomplete)
	require.Equal(t, "edited meanwhile", env.read("a.txt"))
}

func TestIgnoredPrefixGitignoreChangeAndEmptyFilesAndUnbornHead(t *testing.T) {
	// Test 1: .gitignore change must not make previously ignored files look like creations.
	env := newTestEnv(t)
	ctx := context.Background()

	env.put("private/secret.txt", "do not delete")
	saved, err := env.svc.Save(ctx, "default", "app")
	require.NoError(t, err)

	env.put(".gitignore", "ignored\n") // un-ignore private/
	prev, err := env.svc.Preview(ctx, "default", "app", saved[0].ID)
	require.NoError(t, err)
	for _, f := range prev.Files {
		require.NotEqual(t, "private/secret.txt", f.Path, "previously ignored file must never appear as delete")
	}

	// Test 2: Empty 0-byte untracked file scans and restores cleanly.
	env.put("empty.txt", "")
	saved2, err := env.svc.Save(ctx, "default", "app")
	require.NoError(t, err)
	env.put("empty.txt", "not empty")
	prev2, err := env.svc.Preview(ctx, "default", "app", saved2[0].ID)
	require.NoError(t, err)
	_, err = env.svc.RestoreFiles(ctx, "default", "app", saved2[0].ID, prev2.Revision, []string{"empty.txt"}, true)
	require.NoError(t, err)
	require.Equal(t, "", env.read("empty.txt"))

	// Test 3: Unborn HEAD repo (git init with no commits).
	unbornDir := t.TempDir()
	cmd := exec.Command("git", "init", "-q", "-b", "main")
	cmd.Dir = unbornDir
	require.NoError(t, cmd.Run())
	require.NoError(t, os.WriteFile(filepath.Join(unbornDir, "draft.txt"), []byte("v1"), 0o644))

	snap1, err := ScanWorktree(ctx, unbornDir)
	require.NoError(t, err)
	require.Equal(t, VersionPresent, snap1.Files["draft.txt"].Kind)

	require.NoError(t, os.WriteFile(filepath.Join(unbornDir, "draft.txt"), []byte("v2"), 0o644))
	snap2, err := ScanWorktree(ctx, unbornDir)
	require.NoError(t, err)
	require.Equal(t, snap1.Identity, snap2.Identity)

	changes := ChangesBetween(snap1, snap2)
	require.NoError(t, RestoreWorktree(ctx, unbornDir, snap2.Identity, changes))
	got, err := os.ReadFile(filepath.Join(unbornDir, "draft.txt"))
	require.NoError(t, err)
	require.Equal(t, "v1", string(got))
}

func TestScanRejectsNonRepoSubdirAndUnmergedConflict(t *testing.T) {
	ctx := context.Background()

	// Non-git directory fails scan and returns 400 from HandleRequest("save").
	nonGit := t.TempDir()
	_, err := ScanWorktree(ctx, nonGit)
	require.Error(t, err)

	pg := &fakePlaygrounds{dirs: map[string]string{"plain": nonGit}}
	svc := NewFileCheckpointsService(pg, newFakeConversations(), newFakeSessions())
	_, err = svc.Save(ctx, "default", "plain")
	requireHTTPError(t, err, http.StatusBadRequest, "Checkpoint unavailable")

	// Subdirectory inside a git repo is rejected (toplevel != realRoot).
	env := newTestEnv(t)
	sub := env.path("subdir")
	require.NoError(t, os.MkdirAll(sub, 0o755))
	_, err = ScanWorktree(ctx, sub)
	require.Error(t, err)

	// Unmerged index conflict (stage 1/2/3) aborts ScanWorktree.
	env.git("checkout", "--", "dirty")
	env.git("reset", "-q", "HEAD", "dirty")
	env.git("checkout", "--", "dirty")
	env.git("checkout", "-qb", "side")
	env.put("removed", "side-change")
	env.git("add", "removed")
	env.git("-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-qm", "side")
	env.git("checkout", "-q", "main")
	env.put("removed", "main-change")
	env.git("add", "removed")
	env.git("-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-qm", "main")
	mergeCmd := exec.Command("git", "-c", "user.name=Test", "-c", "user.email=test@example.com", "merge", "side")
	mergeCmd.Dir = env.root
	err = mergeCmd.Run()
	require.Error(t, err, "expected merge conflict")
	_, err = ScanWorktree(ctx, env.root)
	require.Error(t, err)
}

func TestEdgeCasesStickyModeDirtyBudgetSymlinkRootAndTurnBlocked(t *testing.T) {
	ctx := context.Background()

	// 1. Sticky bit (01000) file is excluded from scan/preview.
	env := newTestEnv(t)
	saved, err := env.svc.Save(ctx, "default", "app")
	require.NoError(t, err)
	env.put("sticky.txt", "special")
	require.NoError(t, os.Chmod(env.path("sticky.txt"), os.ModeSticky|0o644))
	prev, err := env.svc.Preview(ctx, "default", "app", saved[0].ID)
	require.NoError(t, err)
	require.Empty(t, prev.Files, "sticky-bit file must be excluded")
	require.NoError(t, os.Remove(env.path("sticky.txt")))

	// 2. Turn checkpoint: reverting a file to pre-turn content omits it from preview,
	//    while replacing a turn-edited file with a symlink marks it "blocked".
	end := env.svc.BeforeTurn(ctx, "default")
	require.NotNil(t, end)
	env.put("dirty", "turn-edit")
	env.put("removed", "turn-edit-removed")
	end(ctx)
	entries, err := env.svc.List(ctx, "default", "app")
	require.NoError(t, err)
	turnID := entries[0].ID
	require.Equal(t, KindTurn, entries[0].Kind)

	// Revert `dirty` back to exact pre-turn content -> disappears from preview.
	env.put("dirty", "my draft")
	// Swap `removed` with a symlink -> appears as "blocked" in turn preview.
	require.NoError(t, os.Remove(env.path("removed")))
	require.NoError(t, os.Symlink("dirty", env.path("removed")))

	turnPrev, err := env.svc.Preview(ctx, "default", "app", turnID)
	require.NoError(t, err)
	require.Equal(t, []types.CheckpointPreviewFile{{Path: "removed", Action: "blocked"}}, turnPrev.Files)
	require.NoError(t, os.Remove(env.path("removed")))
	env.put("removed", "old")

	// 3. Symlinked root path passed into ScanWorktree and RestoreWorktree works cleanly.
	linkParent := t.TempDir()
	symlinkedRoot := filepath.Join(linkParent, "repo-link")
	require.NoError(t, os.Symlink(env.root, symlinkedRoot))
	snapViaLink, err := ScanWorktree(ctx, symlinkedRoot)
	require.NoError(t, err)
	require.Equal(t, VersionPresent, snapViaLink.Files["dirty"].Kind)

	// 4. Dirty text budget (> 6 MiB) aborts ScanWorktree.
	chunk := strings.Repeat("Z", maxFileBytes)
	for i := 0; i < 7; i++ {
		env.put(fmt.Sprintf("overbudget-%d.txt", i), chunk)
	}
	_, err = ScanWorktree(ctx, env.root)
	require.ErrorIs(t, err, errBudgetExceeded)
}

func TestRingBufferRetentionAndByteBudgetPruning(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	// 1. Max 20 entries cap (newest first).
	var ids []string
	for i := 0; i < 25; i++ {
		entries, err := env.svc.Save(ctx, "default", "app")
		require.NoError(t, err)
		ids = append(ids, entries[0].ID)
	}
	entries, err := env.svc.List(ctx, "default", "app")
	require.NoError(t, err)
	require.Len(t, entries, maxHistoryEntries)
	require.Equal(t, ids[24], entries[0].ID)
	require.Equal(t, ids[5], entries[19].ID)

	// 2. Deleted conversation pruning on next remember.
	_, err = env.svc.Save(ctx, "ephemeral", "app")
	require.NoError(t, err)
	env.convs.mu.Lock()
	env.convs.missing["ephemeral"] = true
	env.convs.mu.Unlock()
	_, err = env.svc.Save(ctx, "default", "app")
	require.NoError(t, err)
	env.svc.mu.Lock()
	for _, e := range env.svc.history {
		require.NotEqual(t, "ephemeral", e.conversationID, "deleted conversation entry should be pruned")
	}
	env.svc.mu.Unlock()

	// 3. 32 MiB byte budget pruning.
	env.svc.Clear("default")
	// Create 5 MiB of dirty untracked text (5 x 1 MiB files -> ~6.67 MiB base64 JSON per snapshot).
	bigChunk := strings.Repeat("A", maxFileBytes)
	for i := 0; i < 5; i++ {
		env.put(fmt.Sprintf("chunk-%d.txt", i), bigChunk)
	}
	// Saving 7 manual snapshots (~46.7 MiB total) must prune to <= 32 MiB (~4 snapshots).
	for i := 0; i < 7; i++ {
		_, err := env.svc.Save(ctx, "default", "app")
		require.NoError(t, err)
	}
	entries, err = env.svc.List(ctx, "default", "app")
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(entries), 1)
	require.Less(t, len(entries), 7)

	env.svc.mu.Lock()
	totalBytes := 0
	for _, e := range env.svc.history {
		totalBytes += e.bytes
	}
	env.svc.mu.Unlock()
	require.LessOrEqual(t, totalBytes, maxHistoryBytes)
}

func TestCaptureTurnCheckpointWithPlaygroundsDirAndMutationLock(t *testing.T) {
	ctx := context.Background()
	playgroundsDir := t.TempDir()

	// Create one direct child repo and one symlinked repo inside playgroundsDir.
	repoA := filepath.Join(playgroundsDir, "repo-a")
	require.NoError(t, os.MkdirAll(repoA, 0o755))
	initGitRepo := func(dir string) {
		run := func(args ...string) {
			cmd := exec.Command("git", args...)
			cmd.Dir = dir
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "git %v: %s", args, string(out))
		}
		run("init", "-q", "-b", "main")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644))
		run("add", ".")
		run("-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-qm", "init")
	}
	initGitRepo(repoA)

	externalRepoB := t.TempDir()
	initGitRepo(externalRepoB)
	repoBLink := filepath.Join(playgroundsDir, "repo-b")
	require.NoError(t, os.Symlink(externalRepoB, repoBLink))

	pg := &fakePlaygrounds{
		dirs: map[string]string{
			"repo-a": repoA,
			"repo-b": repoBLink,
		},
	}
	svc := NewFileCheckpointsService(pg, newFakeConversations(), newFakeSessions())

	end := svc.CaptureTurnCheckpoint(ctx, "default", playgroundsDir)
	require.NotNil(t, end)
	require.NoError(t, os.WriteFile(filepath.Join(repoA, "main.go"), []byte("package main // edited A\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repoBLink, "main.go"), []byte("package main // edited B\n"), 0o644))
	end(ctx)

	listA, err := svc.List(ctx, "default", "repo-a")
	require.NoError(t, err)
	require.Len(t, listA, 1)
	require.Equal(t, KindTurn, listA[0].Kind)

	listB, err := svc.List(ctx, "default", "repo-b")
	require.NoError(t, err)
	require.Len(t, listB, 1)
	require.Equal(t, KindTurn, listB[0].Kind)

	// Verify Mutation invalidates an in-flight turn capture and blocks exclusive saves with AGENT_BUSY.
	end2 := svc.CaptureTurnCheckpoint(ctx, "default", playgroundsDir)
	require.NotNil(t, end2)
	err = svc.Mutation(ctx, func(c context.Context) error {
		_, saveErr := svc.Save(c, "default", "repo-a")
		requireHTTPError(t, saveErr, http.StatusConflict, types.ErrorCodeAgentBusy)
		return os.WriteFile(filepath.Join(repoA, "main.go"), []byte("package main // user edit\n"), 0o644)
	})
	require.NoError(t, err)
	end2(ctx)

	listAAfter, err := svc.List(ctx, "default", "repo-a")
	require.NoError(t, err)
	require.Len(t, listAAfter, 1, "turn overlapping with Mutation must not record a checkpoint")
}

func TestHandleHTTPWireEnvelopesAndStatusCodes(t *testing.T) {
	env := newTestEnv(t)

	doPost := func(rawBody string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/playgrounds/checkpoints", bytes.NewBufferString(rawBody))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		env.svc.HandleHTTP(rec, req)
		return rec
	}

	// Empty body -> 400 BadRequestException.
	rec := doPost("")
	require.Equal(t, http.StatusBadRequest, rec.Code)
	var errEnv HTTPError
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errEnv))
	require.Equal(t, 400, errEnv.StatusCode)
	require.Equal(t, "BadRequestException", errEnv.ErrName)

	// Unknown action -> 400 BadRequestException.
	rec = doPost(`{"conversationId":"default","repo":"app","action":"bogus"}`)
	require.Equal(t, http.StatusBadRequest, rec.Code)

	// List when empty -> 200 JSON array `[]` (never `null`).
	rec = doPost(`{"conversationId":"default","repo":"app","action":"list"}`)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "[]", strings.TrimSpace(rec.Body.String()))

	// Save -> 200 JSON array of FileCheckpoint.
	rec = doPost(`{"conversationId":"default","repo":"app","action":"save"}`)
	require.Equal(t, http.StatusOK, rec.Code)
	var saved []types.FileCheckpoint
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &saved))
	require.Len(t, saved, 1)
	require.Equal(t, KindManual, saved[0].Kind)

	// Preview with no changes -> 200 with non-null `"files":[]`.
	rec = doPost(fmt.Sprintf(`{"conversationId":"default","repo":"app","action":"preview","id":%q}`, saved[0].ID))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), `"files":[]`)

	// Modify a file, preview, then restore via HTTP.
	env.put("dirty", "http-modified")
	rec = doPost(fmt.Sprintf(`{"conversationId":"default","repo":"app","action":"preview","id":%q}`, saved[0].ID))
	require.Equal(t, http.StatusOK, rec.Code)
	var prev types.CheckpointPreview
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &prev))
	require.Equal(t, []types.CheckpointPreviewFile{{Path: "dirty", Action: "replace"}}, prev.Files)

	rec = doPost(fmt.Sprintf(
		`{"conversationId":"default","repo":"app","action":"restore","id":%q,"revision":%q,"files":["dirty"],"confirm":true}`,
		saved[0].ID, prev.Revision,
	))
	require.Equal(t, http.StatusOK, rec.Code)
	var afterRestore []types.FileCheckpoint
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &afterRestore))
	require.Len(t, afterRestore, 2)
	require.Equal(t, KindRestore, afterRestore[0].Kind)
	require.Equal(t, "my draft", env.read("dirty"))

	// Missing repo -> 404 NotFoundException envelope.
	rec = doPost(`{"conversationId":"default","repo":"nope","action":"list"}`)
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errEnv))
	require.Equal(t, 404, errEnv.StatusCode)
	require.Equal(t, "Checkpoint unavailable", errEnv.Message)
	require.Equal(t, "NotFoundException", errEnv.ErrName)
}

func TestConcurrentAccessRaceFree(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	saved, err := env.svc.Save(ctx, "default", "app")
	require.NoError(t, err)
	id := saved[0].ID

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				_, _ = env.svc.List(ctx, "default", "app")
				_, _ = env.svc.Preview(ctx, "default", "app", id)
				_ = env.svc.IsRestoring()
				switch (worker + j) % 4 {
				case 0:
					_, _ = env.svc.Save(ctx, "default", "app")
				case 1:
					if end := env.svc.BeforeTurn(ctx, "default"); end != nil {
						end(ctx)
					}
				case 2:
					_ = env.svc.Mutation(ctx, func(context.Context) error { return nil })
				case 3:
					env.svc.Clear("transient-conv")
				}
			}
		}(i)
	}
	wg.Wait()
}

// Both the captured tree and the current tree fit independently. A selection
// combining them must leave enough room for a subsequent Before Restore scan.
func TestSelectedRestoreKeepsTheRecoveryEntryPreviewable(t *testing.T) {
	for _, scenario := range []string{"manual", "turn-extra-after-preview"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			env := newTestEnv(t)
			env.put("dirty", "staged")
			paths := []string{"one", "two", "three", "four", "five", "six"}
			for _, name := range paths {
				env.put(name, strings.Repeat("x", maxFileBytes))
			}
			isTurn := scenario != "manual"
			var end func(context.Context)
			if isTurn {
				end = env.svc.BeforeTurn(ctx, "default")
				require.NotNil(t, end)
			} else {
				_, err := env.svc.Save(ctx, "default", "app")
				require.NoError(t, err)
			}
			for _, name := range paths {
				require.NoError(t, os.Remove(env.path(name)))
			}
			if isTurn {
				end(ctx)
			} else {
				env.put("keep", "!")
			}
			history, err := env.svc.List(ctx, "default", "app")
			require.NoError(t, err)
			require.Len(t, history, 1)
			id := history[0].ID
			preview, err := env.svc.Preview(ctx, "default", "app", id)
			require.NoError(t, err)
			if isTurn {
				env.put("keep", "!")
			}
			_, err = env.svc.RestoreFiles(ctx, "default", "app", id, preview.Revision, paths, true)
			requireHTTPError(t, err, http.StatusConflict, "limit")
			require.Equal(t, "!", env.read("keep"))
			for _, name := range paths {
				require.NoFileExists(t, env.path(name))
			}
			after, err := env.svc.List(ctx, "default", "app")
			require.NoError(t, err)
			require.Equal(t, history, after)

			// A smaller selection, or deleting the extra byte in the same
			// selection, reaches exactly the dirty limit and can be undone.
			selected := append(append([]string(nil), paths...), "keep")
			if isTurn {
				env.put("keep", strings.Repeat("!", maxFileBytes))
				selected = paths[:5]
			}
			restored, err := env.svc.RestoreFiles(ctx, "default", "app", id, preview.Revision, selected, true)
			require.NoError(t, err)
			require.Equal(t, KindRestore, restored[0].Kind)
			undo, err := env.svc.Preview(ctx, "default", "app", restored[0].ID)
			require.NoError(t, err)
			require.Len(t, undo.Files, len(selected))
			_, err = env.svc.RestoreFiles(ctx, "default", "app", restored[0].ID, undo.Revision, selected, true)
			require.NoError(t, err)
			for _, name := range paths {
				require.NoFileExists(t, env.path(name))
			}
			require.FileExists(t, env.path("keep"))
		})
	}
}

func TestRestoreProjectionDistinguishesIndexedDeletionsAndUntrackedEntries(t *testing.T) {
	clean := PresentVersion(&FileVersion{size: maxFileBytes, Blob: "existing", indexed: true})
	dirty := PresentVersion(&FileVersion{size: 1, indexed: true})
	newFile := PresentVersion(&FileVersion{size: 1})
	full := &Snapshot{Files: map[string]Version{"tracked": dirty, "missing": AbsentVersion()}, Ignored: make([]string, maxEntries-2)}
	create := FileChange{Path: "new", Current: AbsentVersion(), Target: newFile}
	remove := FileChange{Path: "tracked", Current: dirty, Target: AbsentVersion()}
	require.False(t, fitsAfterRestore(full, []FileChange{create, remove}), "deleting an indexed file does not free an entry")
	require.True(t, fitsAfterRestore(full, []FileChange{{Path: "missing", Current: AbsentVersion(), Target: clean}}))
	full.Files["tracked"] = newFile
	remove.Current = newFile
	require.True(t, fitsAfterRestore(full, []FileChange{create, remove}), "moving an untracked entry does not increase the count")
	files := map[string]Version{}
	for i := 0; i < maxTotalBytes/maxFileBytes; i++ {
		files[fmt.Sprint(i)] = clean
	}
	tree := &Snapshot{Files: files}
	require.False(t, fitsAfterRestore(tree, []FileChange{create}))
	require.True(t, fitsAfterRestore(tree, []FileChange{create, {Path: "0", Current: clean, Target: dirty}}))
}
