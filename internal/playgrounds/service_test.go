package playgrounds

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/trustedfs"
	"github.com/stretchr/testify/require"
)

func initTestGitRepo(t *testing.T, dir string) {
	t.Helper()
	runGit := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v failed: %s", args, string(out))
	}
	runGit("init", "-b", "main")
	runGit("config", "user.name", "Test")
	runGit("config", "user.email", "test@example.com")
}

func makeRepoEntry(repoRoot string, service string) LocalPlaygroundRepo {
	if service == "" {
		service = "web"
	}
	return LocalPlaygroundRepo{
		ID:         "1",
		Service:    service,
		Repository: service,
		Branch:     "main",
		LinkPath:   repoRoot,
		Target:     repoRoot,
		RepoRoot:   repoRoot,
	}
}

type busyGuard struct {
	busy  bool
	calls atomic.Int32
}

func (g *busyGuard) Mutation(ctx context.Context, fn func(context.Context) error) error {
	g.calls.Add(1)
	if g.busy {
		return NewConflictError("AGENT_BUSY")
	}
	return fn(ctx)
}

func TestPlaygroundsTreeStatsAndCycles(t *testing.T) {
	ctx := context.Background()

	t.Run("dirs first sorted, hidden rules, node_modules/.git skipped, git status badges", func(t *testing.T) {
		dir := t.TempDir()
		initTestGitRepo(t, dir)

		require.NoError(t, os.MkdirAll(filepath.Join(dir, "dir"), 0o755))
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".claude"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".claude", "settings.json"), []byte("{}"), 0o644))
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".dotdir"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".hidden"), []byte("x"), 0o644))
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "node_modules"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "node_modules", "pkg.js"), []byte("x"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "b.txt"), []byte("tracked"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("modified"), 0o644))

		cmd := exec.Command("git", "add", "a.txt", "b.txt")
		cmd.Dir = dir
		require.NoError(t, cmd.Run())
		cmd = exec.Command("git", "commit", "-m", "init")
		cmd.Dir = dir
		require.NoError(t, cmd.Run())

		require.NoError(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("modified-changed"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "untracked.txt"), []byte("new"), 0o644))

		cfg := StaticConfig{PlaygroundsDir: dir}
		svc := NewPlaygroundsService(cfg, nil, NewLocalPlaygroundsRunner(cfg, &mockCommandRunner{}), nil)

		tree, err := svc.GetTree(ctx)
		require.NoError(t, err)
		require.Len(t, tree, 5) // .claude, dir, a.txt, b.txt, untracked.txt
		require.Equal(t, ".claude", tree[0].Name)
		require.Equal(t, "directory", tree[0].Type)
		require.Equal(t, "dir", tree[1].Name)
		require.Equal(t, "directory", tree[1].Type)
		require.Empty(t, tree[1].Children)
		require.Equal(t, "a.txt", tree[2].Name)
		require.Equal(t, GitStatusModified, tree[2].GitStatus)
		require.Equal(t, "b.txt", tree[3].Name)
		require.Empty(t, tree[3].GitStatus)
		require.Equal(t, "untracked.txt", tree[4].Name)
		require.Equal(t, GitStatusUntracked, tree[4].GitStatus)

		// Empty directory JSON must include `"children":[]`.
		raw, err := json.Marshal(tree[1])
		require.NoError(t, err)
		require.Contains(t, string(raw), `"children":[]`)

		// File JSON must omit `"children"`.
		rawFile, err := json.Marshal(tree[2])
		require.NoError(t, err)
		require.NotContains(t, string(rawFile), `"children"`)

		// GetTreeWithOptions: hidden toggle and MaxEntries cap.
		showHidden := true
		withHidden, err := svc.GetTreeWithOptions(ctx, TreeOptions{IncludeHidden: &showHidden})
		require.NoError(t, err)
		var hiddenNames []string
		for _, e := range withHidden {
			hiddenNames = append(hiddenNames, e.Name)
		}
		require.Contains(t, hiddenNames, ".hidden")
		require.Contains(t, hiddenNames, ".dotdir")

		capped, err := svc.GetTreeWithOptions(ctx, TreeOptions{MaxEntries: 2})
		require.NoError(t, err)
		countNodes := func(nodes []PlaygroundEntry) int {
			var walk func([]PlaygroundEntry) int
			walk = func(ns []PlaygroundEntry) int {
				n := 0
				for _, x := range ns {
					n += 1 + walk(x.Children)
				}
				return n
			}
			return walk(nodes)
		}
		require.Equal(t, 2, countNodes(capped))
	})

	t.Run("bounds recursive symlink cycles and preserves sibling repository aliases", func(t *testing.T) {
		fixture := t.TempDir()
		workspace := filepath.Join(fixture, "workspace")
		repo := filepath.Join(fixture, "selected-repo")
		require.NoError(t, os.MkdirAll(filepath.Join(workspace, "cycle"), 0o755))
		require.NoError(t, os.MkdirAll(repo, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(workspace, "ordinary.txt"), []byte("ordinary"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(workspace, "cycle", "note.txt"), []byte("one line"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(repo, "source.txt"), []byte("repository"), 0o644))
		require.NoError(t, os.Symlink(filepath.Join(workspace, "cycle"), filepath.Join(workspace, "cycle", "self")))
		require.NoError(t, os.Symlink(workspace, filepath.Join(repo, "back")))
		require.NoError(t, os.Symlink(repo, filepath.Join(workspace, "linked-repo")))
		require.NoError(t, os.Symlink(repo, filepath.Join(workspace, "second-repo")))

		cfg := StaticConfig{PlaygroundsDir: workspace}
		svc := NewPlaygroundsService(cfg, nil, nil, nil)
		svc.getReposOverride = func(context.Context, time.Duration) ([]LocalPlaygroundRepo, error) {
			return []LocalPlaygroundRepo{makeRepoEntry(repo, "repo")}, nil
		}

		tree, err := svc.GetTree(ctx)
		require.NoError(t, err)

		find := func(entries []PlaygroundEntry, name string) *PlaygroundEntry {
			for i := range entries {
				if entries[i].Name == name {
					return &entries[i]
				}
			}
			return nil
		}
		cycle := find(tree, "cycle")
		require.NotNil(t, cycle)
		self := find(cycle.Children, "self")
		require.NotNil(t, self)
		require.Empty(t, self.Children)

		for _, alias := range []string{"linked-repo", "second-repo"} {
			node := find(tree, alias)
			require.NotNil(t, node)
			require.NotNil(t, find(node.Children, "source.txt"))
			back := find(node.Children, "back")
			require.NotNil(t, back)
			require.Empty(t, back.Children)
		}

		stats, err := svc.GetStats(ctx)
		require.NoError(t, err)
		require.Equal(t, 4, stats.FileCount)
		require.True(t, stats.HasGitRepo)

		folder, err := svc.GetFolderFileContents(ctx, "cycle")
		require.NoError(t, err)
		require.Len(t, folder, 1)
		require.Equal(t, "cycle/note.txt", folder[0].Path)
	})

	t.Run("generated paths pruned from tree and stats while directly readable", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "ordinary.txt"), []byte("ordinary"), 0o644))
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "android", "build"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "android", "build", "generated.txt"), []byte("generated"), 0o644))

		cfg := StaticConfig{PlaygroundsDir: dir}
		svc := NewPlaygroundsService(cfg, nil, NewLocalPlaygroundsRunner(cfg, &mockCommandRunner{}), nil)

		stats, err := svc.GetStats(ctx)
		require.NoError(t, err)
		require.Equal(t, 1, stats.FileCount)

		tree, err := svc.GetTree(ctx)
		require.NoError(t, err)
		require.Equal(t, "android", tree[0].Name)
		require.Empty(t, tree[0].Children)

		content, err := svc.GetFileContent(ctx, "android/build/generated.txt")
		require.NoError(t, err)
		require.Equal(t, "generated", content)
	})

	t.Run("stats count text lines excluding binaries and coalesce concurrent calls", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "ordinary.txt"), []byte("ordinary"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "text.txt"), []byte("a\nb\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "photo.png"), []byte{0, 10, 10, 10}, 0o644))

		var repoCalls atomic.Int32
		cfg := StaticConfig{PlaygroundsDir: dir}
		svc := NewPlaygroundsService(cfg, nil, nil, nil)
		svc.getReposOverride = func(context.Context, time.Duration) ([]LocalPlaygroundRepo, error) {
			repoCalls.Add(1)
			time.Sleep(40 * time.Millisecond)
			return nil, nil
		}

		var wg sync.WaitGroup
		results := make([]PlaygroundStats, 2)
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				st, err := svc.GetStats(ctx)
				require.NoError(t, err)
				results[idx] = st
			}(i)
		}
		wg.Wait()
		require.Equal(t, results[0], results[1])
		require.Equal(t, 3, results[0].FileCount)
		require.Equal(t, 4, results[0].TotalLines) // 1 + 3 + 0
		// Only one buildStats ran (2 GetRepos calls: one in FileScope, one in buildStats).
		require.Equal(t, int32(2), repoCalls.Load())
	})
}

func TestPlaygroundsURLsAndRepos(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	t.Run("getUrls explicit, current, sole, multiple, and unavailable", func(t *testing.T) {
		mock := &mockCommandRunner{}
		cfg := StaticConfig{PlaygroundsDir: dir, HostRoot: "/opt/fibe", HostRootDomain: "example.test"}
		cli := NewLocalPlaygroundsRunner(cfg, mock)
		browser := NewPlaygroundBrowserService(cfg, cli)
		svc := NewPlaygroundsService(cfg, browser, cli, nil)

		// Explicit playground with duplicate URLs.
		mock.handler = func(_ context.Context, _ string, _ []string, _ CommandOptions) (CommandResult, error) {
			return CommandResult{Stdout: `[
				{"service":"api","url":"api.example.test"},
				{"service":"api","url":"api.example.test"},
				{"service":"frontend","url":"frontend.example.test"}
			]`}, nil
		}
		require.Equal(t, []string{"api|api.example.test", "frontend|frontend.example.test"}, svc.GetURLs(ctx, "alice"))

		// Current playground from state file.
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".current_playground.json"), []byte(`{"name":"project"}`), 0o644))
		mock.calls = nil
		require.Equal(t, []string{"api|api.example.test", "frontend|frontend.example.test"}, svc.GetURLs(ctx, ""))
		require.Equal(t, []string{"--output", "json", "local", "playgrounds", "info", "--view", "urls", "--playground", "project"}, mock.calls[0].args)

		// No current link + single playground -> resolves its URLs.
		require.NoError(t, os.Remove(filepath.Join(dir, ".current_playground.json")))
		step := 0
		mock.handler = func(_ context.Context, _ string, _ []string, _ CommandOptions) (CommandResult, error) {
			step++
			if step == 1 {
				return CommandResult{Stdout: `[{"id":"1","name":"pg1","spec":"spec1"}]`}, nil
			}
			return CommandResult{Stdout: `[{"service":"web","url":"web1.example.test"}]`}, nil
		}
		require.Equal(t, []string{"web|web1.example.test"}, svc.GetURLs(ctx, ""))

		// Multiple playgrounds without current link -> empty.
		mock.handler = func(_ context.Context, _ string, _ []string, _ CommandOptions) (CommandResult, error) {
			return CommandResult{Stdout: `[{"id":"1","name":"pg1"},{"id":"2","name":"pg2"}]`}, nil
		}
		require.Empty(t, svc.GetURLs(ctx, ""))

		// CLI failure -> empty.
		mock.handler = func(_ context.Context, _ string, _ []string, _ CommandOptions) (CommandResult, error) {
			return CommandResult{}, errors.New("boom")
		}
		require.Empty(t, svc.GetURLs(ctx, ""))
	})

	t.Run("getRepos returns empty on unavailable and propagates other errors", func(t *testing.T) {
		dir := t.TempDir()
		mock := &mockCommandRunner{
			handler: func(_ context.Context, _ string, _ []string, _ CommandOptions) (CommandResult, error) {
				return CommandResult{}, &CommandError{
					Name:     "fibe",
					ExitCode: 1,
					Stderr:   `{"error":{"code":"LOCAL_PLAYGROUNDS_DIR_MISSING"}}`,
				}
			},
		}
		cfg := StaticConfig{PlaygroundsDir: dir}
		svc := NewPlaygroundsService(cfg, nil, NewLocalPlaygroundsRunner(cfg, mock), nil)
		repos, err := svc.GetRepos(ctx)
		require.NoError(t, err)
		require.Equal(t, []LocalPlaygroundRepo{}, repos)
		require.Empty(t, mock.calls)

		require.NoError(t, os.WriteFile(filepath.Join(dir, ".current_playground.json"), []byte("{}"), 0o600))
		repos, err = svc.GetRepos(ctx)
		require.Len(t, mock.calls, 1)
		require.NoError(t, err)
		require.Empty(t, repos)

		mock.handler = func(_ context.Context, _ string, _ []string, _ CommandOptions) (CommandResult, error) {
			return CommandResult{}, errors.New("unexpected failure")
		}
		_, err = svc.GetRepos(ctx)
		require.Error(t, err)
	})
}

func TestPlaygroundsFileOperationsAndRawStreaming(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	cfg := StaticConfig{PlaygroundsDir: dir}
	svc := NewPlaygroundsService(cfg, nil, NewLocalPlaygroundsRunner(cfg, &mockCommandRunner{}), nil)

	require.NoError(t, svc.SaveFileContent(ctx, "new-dir/sub/file.txt", "hello world"))
	got, err := svc.GetFileContent(ctx, "new-dir/sub/file.txt")
	require.NoError(t, err)
	require.Equal(t, "hello world", got)

	// ReadFile metadata + binary detection.
	readRes, err := svc.ReadFile(ctx, "new-dir/sub/file.txt")
	require.NoError(t, err)
	require.False(t, readRes.Binary)
	require.Equal(t, "hello world", readRes.Content)
	require.Equal(t, "text/plain", readRes.ContentType)

	// OpenRawFile zero-copy streaming handle + headers.
	raw, err := svc.OpenRawFile(ctx, "new-dir/sub/file.txt")
	require.NoError(t, err)
	defer raw.Close()
	require.Equal(t, "text/plain", raw.ContentType)
	require.Equal(t, `inline; filename="file.txt"`, raw.ContentDisposition)
	rawBytes, err := io.ReadAll(raw.File)
	require.NoError(t, err)
	require.Equal(t, "hello world", string(rawBytes))

	// Upload sanitizes filename and rejects traversal.
	savedPath, err := svc.UploadFile(ctx, "sub", "../../../unsafe/file!name.txt", []byte("uploaded"))
	require.NoError(t, err)
	require.Equal(t, "sub/file_name.txt", savedPath)
	got, err = svc.GetFileContent(ctx, "sub/file_name.txt")
	require.NoError(t, err)
	require.Equal(t, "uploaded", got)

	_, err = svc.UploadFile(ctx, "../outside", "file.txt", []byte("x"))
	require.True(t, trustedfs.IsNotFound(err))

	// FolderContents skips node_modules and .git and rejects ignored folder.
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "nested"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "node_modules"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "docs", "a.md"), []byte("# A"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "docs", "nested", "c.txt"), []byte("C"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "docs", "node_modules", "x.js"), []byte("ignored"), 0o644))

	folder, err := svc.GetFolderFileContents(ctx, "docs")
	require.NoError(t, err)
	var paths []string
	for _, e := range folder {
		paths = append(paths, e.Path)
	}
	sort.Strings(paths)
	require.Equal(t, []string{"docs/a.md", "docs/nested/c.txt"}, paths)

	_, err = svc.GetFolderFileContents(ctx, "docs/a.md")
	require.True(t, trustedfs.IsNotFound(err))

	// MutationGuard blocks writes when busy.
	guard := &busyGuard{busy: true}
	svc.SetMutationGuard(guard)
	err = svc.SaveFileContent(ctx, "blocked.txt", "nope")
	code, _, msg, _ := StatusCodeOf(err)
	require.Equal(t, http.StatusConflict, code)
	require.Equal(t, "AGENT_BUSY", msg)
}

func TestPlaygroundsGitOperations(t *testing.T) {
	ctx := context.Background()

	t.Run("unborn HEAD, untracked diff, stage, unstage, commit, branches, checkout", func(t *testing.T) {
		dir := t.TempDir()
		initTestGitRepo(t, dir)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "file.ts"), []byte("hello"), 0o644))

		cfg := StaticConfig{PlaygroundsDir: dir}
		svc := NewPlaygroundsService(cfg, nil, nil, nil)
		svc.getReposOverride = func(context.Context, time.Duration) ([]LocalPlaygroundRepo, error) {
			return []LocalPlaygroundRepo{makeRepoEntry(dir, "web")}, nil
		}

		// Unborn HEAD includes untracked diff.
		diff, err := svc.GetDiff(ctx, "")
		require.NoError(t, err)
		require.True(t, diff.IsGitRepo)
		require.True(t, diff.HasDiff)
		require.Contains(t, diff.Diff, "+hello")
		require.NotNil(t, diff.Counts)
		require.Equal(t, 1, diff.Counts.Untracked)
		require.NotNil(t, diff.Upstream)
		require.Nil(t, diff.Upstream.Value)

		// Stage + unstage on unborn HEAD.
		_, err = svc.StageGitFiles(ctx, []string{"file.ts"}, false, "")
		require.ErrorContains(t, err, "confirm=true")
		stageRes, err := svc.StageGitFiles(ctx, []string{"file.ts"}, true, "")
		require.NoError(t, err)
		require.True(t, stageRes.OK)

		unstageRes, err := svc.UnstageGitFiles(ctx, []string{"file.ts"}, true, "")
		require.NoError(t, err)
		require.True(t, unstageRes.OK)

		// Stage & commit.
		_, err = svc.CommitGit(ctx, "init", true, "")
		require.ErrorContains(t, err, "staged files")
		_, err = svc.StageGitFiles(ctx, []string{"file.ts"}, true, "")
		require.NoError(t, err)
		commitRes, err := svc.CommitGit(ctx, "initial commit", true, "")
		require.NoError(t, err)
		require.Equal(t, "Committed 1 file(s)", commitRes.Message)

		// Modify and add an untracked file; test single-file diff and selective stage/commit.
		require.NoError(t, os.WriteFile(filepath.Join(dir, "file.ts"), []byte("updated"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "skip.ts"), []byte("skip"), 0o644))

		singleDiff, err := svc.GetGitFileDiff(ctx, "skip.ts", "")
		require.NoError(t, err)
		require.True(t, singleDiff.HasDiff)
		require.Contains(t, singleDiff.Diff, "+skip")
		require.Nil(t, singleDiff.Upstream)

		_, err = svc.GetGitFileDiff(ctx, "../outside.ts", "")
		require.ErrorContains(t, err, "Unsafe git path")

		// Stage file.ts, unstage on normal HEAD, restage and commit.
		_, err = svc.StageGitFiles(ctx, []string{"file.ts"}, true, "")
		require.NoError(t, err)
		_, err = svc.UnstageGitFiles(ctx, []string{"file.ts"}, true, "")
		require.NoError(t, err)
		_, err = svc.StageGitFiles(ctx, []string{"file.ts"}, true, "")
		require.NoError(t, err)
		_, err = svc.CommitGit(ctx, "update file", true, "")
		require.NoError(t, err)

		// Branch listing, creation, and checkout.
		curBranch, err := svc.BranchGit(ctx, "", "")
		require.NoError(t, err)
		require.Equal(t, "main", curBranch.Branch)

		created, err := svc.GitCreateBranch(ctx, "feat/test-branch", "")
		require.NoError(t, err)
		require.Equal(t, "feat/test-branch", created.Branch)

		branches, err := svc.GitBranches(ctx, "")
		require.NoError(t, err)
		require.Equal(t, "feat/test-branch", branches.Current)
		require.Contains(t, branches.Branches, "main")
		require.Contains(t, branches.Branches, "feat/test-branch")

		switched, err := svc.GitCheckout(ctx, "main", "")
		require.NoError(t, err)
		require.Equal(t, "main", switched.Branch)

		// Unsafe branch name rejected.
		_, err = svc.BranchGit(ctx, "-evil", "")
		require.ErrorContains(t, err, "Unsafe branch name")
	})

	t.Run("multi-repo selector resolution, push, and gh draft PR", func(t *testing.T) {
		dir := t.TempDir()
		web := filepath.Join(dir, "web")
		api := filepath.Join(dir, "api")
		require.NoError(t, os.MkdirAll(web, 0o755))
		require.NoError(t, os.MkdirAll(api, 0o755))

		mockCmd := &mockCommandRunner{
			handler: func(_ context.Context, name string, args []string, _ CommandOptions) (CommandResult, error) {
				if name == "git" && len(args) > 0 && args[0] == "branch" {
					return CommandResult{Stdout: "feat/demo\n"}, nil
				}
				return CommandResult{Stdout: "ok\n"}, nil
			},
		}
		cfg := StaticConfig{PlaygroundsDir: dir}
		svc := NewPlaygroundsService(cfg, nil, nil, mockCmd)
		svc.getReposOverride = func(context.Context, time.Duration) ([]LocalPlaygroundRepo, error) {
			return []LocalPlaygroundRepo{
				{ID: "web-id", Service: "web", Repository: "org/web", LinkPath: web, RepoRoot: web},
				{ID: "api-id", Service: "api", Repository: "backend-repository", LinkPath: api, RepoRoot: api},
			}, nil
		}

		_, err := svc.GetDiff(ctx, "")
		require.ErrorContains(t, err, "Multiple repositories")

		_, err = svc.GetDiff(ctx, "unknown-repo")
		require.ErrorContains(t, err, "did not match")

		diff, err := svc.GetDiff(ctx, "backend-repository")
		require.NoError(t, err)
		require.Equal(t, api, diff.RepoRoot)
		require.Equal(t, "api", diff.Repo.Service)

		// Push with confirm=true.
		_, err = svc.PushGit(ctx, false, "origin", "", "api")
		require.ErrorContains(t, err, "confirm=true")
		mockCmd.calls = nil
		pushRes, err := svc.PushGit(ctx, true, "origin", "", "api")
		require.NoError(t, err)
		require.Equal(t, "Pushed origin/feat/demo", pushRes.Message)
		require.Equal(t, []string{"push", "-u", "origin", "feat/demo"}, mockCmd.calls[len(mockCmd.calls)-1].args)

		// Create draft PR with gh.
		_, err = svc.CreateDraftPRWithGh(ctx, false, "Title", "Body", "api")
		require.ErrorContains(t, err, "confirm=true")
		mockCmd.calls = nil
		prRes, err := svc.CreateDraftPRWithGh(ctx, true, "My Title", "My Body", "api")
		require.NoError(t, err)
		require.Equal(t, "Draft PR created", prRes.Message)
		require.Equal(t, "gh", mockCmd.calls[0].name)
		require.Equal(t, []string{"pr", "create", "--draft", "--fill", "--title", "My Title", "--body", "My Body"}, mockCmd.calls[0].args)
		require.Equal(t, api, mockCmd.calls[0].opts.Dir)
	})
}

func TestPlaygroundWatcherEmitsEvents(t *testing.T) {
	dir := t.TempDir()
	cfg := StaticConfig{PlaygroundsDir: dir}
	pw := NewPlaygroundWatcher(cfg, trustedfs.WorkspaceWatcherOptions{RefreshInterval: 150 * time.Millisecond})

	var fired atomic.Int32
	unsub := pw.Subscribe(func() { fired.Add(1) })
	defer unsub()

	require.NoError(t, pw.Start())
	defer pw.Close()

	require.NoError(t, os.WriteFile(filepath.Join(dir, "changed.txt"), []byte("hi"), 0o644))
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && fired.Load() == 0 {
		time.Sleep(25 * time.Millisecond)
	}
	require.GreaterOrEqual(t, fired.Load(), int32(1))
}

func TestSaveFileContentRefusesAStaleVersion(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "notes.txt")
	require.NoError(t, os.WriteFile(path, []byte("opened"), 0o644))
	cfg := StaticConfig{PlaygroundsDir: root}
	svc := NewPlaygroundsService(cfg, nil, NewLocalPlaygroundsRunner(cfg, &mockCommandRunner{}), nil)
	ctx := context.Background()

	require.NoError(t, os.WriteFile(path, []byte("changed by the agent"), 0o644))
	err := svc.SaveFileContent(ctx, "notes.txt", "from the editor", contentVersion([]byte("opened")))
	status, _, _, _ := StatusCodeOf(err)
	require.Equal(t, http.StatusConflict, status)
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "changed by the agent", string(got))

	require.NoError(t, svc.SaveFileContent(ctx, "notes.txt", "from the editor", contentVersion(got)))
}

func TestReviewPatchesMatchStatusAcrossFirstCommit(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	ctx := context.Background()
	for _, file := range []string{"plain.txt", "two words.txt", "folder/item.txt", "тест.txt"} {
		t.Run(file, func(t *testing.T) {
			root := t.TempDir()
			initTestGitRepo(t, root)
			svc := NewPlaygroundsService(StaticConfig{PlaygroundsDir: root}, nil, nil, nil)
			svc.getReposOverride = func(context.Context, time.Duration) ([]LocalPlaygroundRepo, error) {
				return []LocalPlaygroundRepo{makeRepoEntry(root, "web")}, nil
			}
			git := func(args ...string) {
				t.Helper()
				cmd := exec.Command("git", args...)
				cmd.Dir = root
				out, err := cmd.CombinedOutput()
				require.NoError(t, err, "git %v failed: %s", args, string(out))
			}
			check := func(phase, change string) {
				t.Helper()
				for _, single := range []bool{false, true} {
					var got PlaygroundDiffResult
					var err error
					if single {
						got, err = svc.GetGitFileDiff(ctx, file, "")
					} else {
						got, err = svc.GetDiff(ctx, "")
					}
					require.NoError(t, err)
					require.True(t, got.HasDiff, phase)
					require.Len(t, got.Files, 1, phase)
					require.Equal(t, file, got.Files[0].Path, phase)
					require.Equal(t, 1, strings.Count(got.Diff, "diff --git "), phase)
					require.Contains(t, got.Diff, change, phase)
					require.NotContains(t, got.Diff, "ignored content")
				}
			}
			full := filepath.Join(root, file)
			require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(root, ".git", "info", "exclude"), []byte("ignored.txt\n"), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(full), "ignored.txt"), []byte("ignored content\n"), 0o644))
			write := func(data string) { require.NoError(t, os.WriteFile(full, []byte(data), 0o644)) }
			write("new file\n")
			check("untracked", "+new file")
			git("add", "--", file)
			check("staged before first commit", "+new file")
			write("edited before commit\n")
			check("unstaged over unborn index", "+edited before commit")
			git("commit", "-m", "first")
			check("unstaged after first commit", "+edited before commit")
			write("-- old\n")
			git("add", "--", file)
			check("staged after first commit", "+-- old")
			git("commit", "-m", "second")
			write("++ b/other.txt\nend\n")
			check("header-like changes", "--- old\n+++ b/other.txt\n+end")
			require.NoError(t, os.Remove(full))
			check("deleted", "--- old")
		})
	}
}

func TestGitPanelHandlesNamesWithSpacesAccentsAndRenames(t *testing.T) {
	root := t.TempDir()
	initTestGitRepo(t, root)
	git := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v failed: %s", args, string(out))
	}
	require.NoError(t, os.WriteFile(filepath.Join(root, "old.txt"), []byte("same content\n"), 0o644))
	git("add", "old.txt")
	git("commit", "-m", "add")
	git("mv", "old.txt", "new name.txt")
	require.NoError(t, os.WriteFile(filepath.Join(root, "café.txt"), []byte("x\n"), 0o644))

	cmd := exec.Command("git", "status", "--porcelain", "-unormal", "-z")
	cmd.Dir = root
	out, err := cmd.Output()
	require.NoError(t, err)

	paths := []string{}
	for _, f := range parseGitStatus(string(out)) {
		paths = append(paths, f.Path)
	}
	require.Contains(t, paths, "new name.txt")
	require.Contains(t, paths, "café.txt")
	require.NotContains(t, paths, "old.txt")
}

func TestGitWritesOutliveTheirRequest(t *testing.T) {
	cfg := StaticConfig{PlaygroundsDir: t.TempDir()}
	svc := NewPlaygroundsService(cfg, nil, NewLocalPlaygroundsRunner(cfg, &mockCommandRunner{}), nil)
	ctx, leave := context.WithCancel(context.Background())

	require.NoError(t, svc.mutate(ctx, func(mctx context.Context) error {
		leave()
		return mctx.Err()
	}))
	require.ErrorIs(t, svc.mutate(ctx, func(context.Context) error { return nil }), context.Canceled)
}

func TestCommitOnlyCheckedLiteralPathsAndRename(t *testing.T) {
	root := t.TempDir()
	initTestGitRepo(t, root)
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, output)
		return string(output)
	}
	svc := NewPlaygroundsService(StaticConfig{PlaygroundsDir: root}, nil, nil, nil)
	svc.getReposOverride = func(context.Context, time.Duration) ([]LocalPlaygroundRepo, error) {
		return []LocalPlaygroundRepo{makeRepoEntry(root, "web")}, nil
	}
	write := func(file, content string) {
		require.NoError(t, os.WriteFile(filepath.Join(root, file), []byte(content), 0600))
	}
	write("old", "old")
	git("add", "old")
	git("commit", "-m", "base")
	git("mv", "old", "new file")
	write("keep.txt", "unrelated")
	git("add", "keep.txt")
	write("*.txt", "selected")
	write("other.txt", "untracked")
	selected := []string{"*.txt", "new file"}
	_, err := svc.StageGitFiles(t.Context(), selected, true, "")
	require.NoError(t, err)
	require.NotContains(t, git("diff", "--cached", "--name-only"), "other.txt")
	_, err = svc.commitGit(t.Context(), "empty", true, "", []string{})
	require.ErrorContains(t, err, "requires staged")
	write("*.txt", "changed after staging")
	_, err = svc.commitGit(t.Context(), "stale", true, "", selected)
	require.ErrorContains(t, err, "changed after staging")
	write("*.txt", "selected")
	res, err := svc.commitGit(t.Context(), "selected", true, "", selected)
	require.NoError(t, err)
	require.Equal(t, "Committed 2 file(s)", res.Message)
	require.Equal(t, "*.txt\nnew file\n", git("ls-tree", "--name-only", "HEAD"))
	require.Equal(t, "keep.txt\n", git("diff", "--cached", "--name-only"))
}

func TestUnstageOnlyResetsSelectedLiteralPaths(t *testing.T) {
	for _, unborn := range []bool{false, true} {
		name := "committed"
		if unborn {
			name = "unborn"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			initTestGitRepo(t, dir)
			svc := NewPlaygroundsService(StaticConfig{PlaygroundsDir: dir}, nil, nil, nil)
			svc.getReposOverride = func(context.Context, time.Duration) ([]LocalPlaygroundRepo, error) {
				return []LocalPlaygroundRepo{makeRepoEntry(dir, "web")}, nil
			}
			gitOutput := func(args ...string) string {
				t.Helper()
				cmd := exec.Command("git", args...)
				cmd.Dir = dir
				out, err := cmd.CombinedOutput()
				require.NoError(t, err, "git %v: %s", args, out)
				return string(out)
			}
			stage := func(value string) {
				t.Helper()
				for _, file := range []string{"[id].txt", "i.txt"} {
					require.NoError(t, os.WriteFile(filepath.Join(dir, file), []byte(value), 0600))
				}
				gitOutput("add", "--all")
			}
			if !unborn {
				stage("original")
				gitOutput("commit", "-m", "original")
			}
			stage("modified")
			res, err := svc.UnstageGitFiles(t.Context(), []string{"[id].txt"}, true, "")
			require.NoError(t, err)
			require.True(t, res.OK)
			require.Equal(t, "i.txt\n", gitOutput("diff", "--cached", "--name-only"))
			contents, err := os.ReadFile(filepath.Join(dir, "[id].txt"))
			require.NoError(t, err)
			require.Equal(t, "modified", string(contents))
		})
	}
}

func TestUnstageDoesNotRetryFailedResetAsRemoval(t *testing.T) {
	dir := t.TempDir()
	initTestGitRepo(t, dir)
	resetFailure := errors.New("index write failed")
	runner := &mockCommandRunner{handler: func(_ context.Context, _ string, args []string, _ CommandOptions) (CommandResult, error) {
		for _, arg := range args {
			if arg == "reset" {
				return CommandResult{}, resetFailure
			}
		}
		return CommandResult{}, nil
	}}
	svc := NewPlaygroundsService(StaticConfig{PlaygroundsDir: dir}, nil, nil, runner)
	svc.getReposOverride = func(context.Context, time.Duration) ([]LocalPlaygroundRepo, error) {
		return []LocalPlaygroundRepo{makeRepoEntry(dir, "web")}, nil
	}
	res, err := svc.UnstageGitFiles(t.Context(), []string{"tracked.txt"}, true, "")
	require.ErrorIs(t, err, resetFailure)
	require.False(t, res.OK)
	require.Len(t, runner.calls, 1)
}
