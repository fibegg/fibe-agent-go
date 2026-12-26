package trustedfs

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/stretchr/testify/require"
)

func waitForCondition(t *testing.T, timeout time.Duration, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("condition not reached before timeout")
}

func TestWorkspaceWatchMaxPathsEnv(t *testing.T) {
	mapEnv := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}
	require.Equal(t, DefaultWorkspaceWatchMaxPaths, WorkspaceWatchMaxPaths(mapEnv(map[string]string{})))
	require.Equal(t, 500, WorkspaceWatchMaxPaths(mapEnv(map[string]string{WorkspaceWatchMaxPathsEnv: "500"})))
	require.Equal(t, DefaultWorkspaceWatchMaxPaths, WorkspaceWatchMaxPaths(mapEnv(map[string]string{WorkspaceWatchMaxPathsEnv: "0"})))
	require.Equal(t, DefaultWorkspaceWatchMaxPaths, WorkspaceWatchMaxPaths(mapEnv(map[string]string{WorkspaceWatchMaxPathsEnv: "lots"})))
}

func TestWorkspacePruner(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "a", "b"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".fibe"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".gitignore"), []byte("*.log\n!keep.log\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "a", ".gitignore"), []byte("secret/\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".fibe", "settings.json"), []byte(`{"fileBrowser":{"exclude":["vendor"]}}`), 0o644))

	pruner := NewWorkspacePruner(root, nil)
	require.False(t, pruner.Prunes(root))
	require.True(t, pruner.Prunes(filepath.Join(root, "debug.log")))
	require.False(t, pruner.Prunes(filepath.Join(root, "keep.log")))
	require.True(t, pruner.Prunes(filepath.Join(root, "a", "b", "trace.log")))
	require.True(t, pruner.Prunes(filepath.Join(root, "a", "secret", "deep", "x.ts")))
	require.False(t, pruner.Prunes(filepath.Join(root, "secret")))
	require.True(t, pruner.Prunes(filepath.Join(root, "a", "vendor", "lib.js")))
	require.True(t, pruner.Prunes(filepath.Join(root, "a", "b", "node_modules", "x")))
	require.False(t, pruner.Prunes(filepath.Join(root, "a", "b", "main.ts")))

	require.NoError(t, os.WriteFile(filepath.Join(root, "a", "b", ".gitignore"), []byte("main.ts\n"), 0o644))
	require.False(t, pruner.Prunes(filepath.Join(root, "a", "b", "main.ts")))
	pruner.Invalidate(filepath.Join(root, "a", "b"))
	require.True(t, pruner.Prunes(filepath.Join(root, "a", "b", "main.ts")))
}

func TestWatcherPrunesGeneratedAndCoalescesAndCancelsOnClose(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, "src"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(repo, "android", "build", "deep"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(repo, "node_modules", "package"), 0o755))
	require.NoError(t, os.Symlink(repo, filepath.Join(root, "linked")))

	var count atomic.Int32
	refresh := 250 * time.Millisecond
	w, err := NewWorkspaceWatcher(root, func() { count.Add(1) }, WorkspaceWatcherOptions{
		RefreshInterval: refresh,
	})
	require.NoError(t, err)
	defer w.Close()

	watched := w.WatchedDirs()
	for _, d := range watched {
		require.NotContains(t, d, "/build")
		require.NotContains(t, d, "/node_modules")
	}
	require.False(t, slices.Contains(watched, filepath.Join(root, "linked")))
	require.True(t, slices.Contains(watched, filepath.Join(repo, "src")))

	// Build storm under generated dir triggers zero refreshes.
	for i := 0; i < 50; i++ {
		require.NoError(t, os.WriteFile(filepath.Join(repo, "android", "build", "deep", fmt.Sprintf("%d.txt", i)), []byte("build"), 0o644))
	}
	time.Sleep(refresh + 150*time.Millisecond)
	require.Equal(t, int32(0), count.Load())

	// Multiple source edits coalesce into a single refresh.
	for i := 0; i < 10; i++ {
		require.NoError(t, os.WriteFile(filepath.Join(repo, "src", fmt.Sprintf("%d.ts", i)), []byte("source"), 0o644))
	}
	waitForCondition(t, 2*time.Second, func() bool { return count.Load() == 1 })
	time.Sleep(refresh + 100*time.Millisecond)
	require.Equal(t, int32(1), count.Load())

	// Close cancels pending refresh.
	require.NoError(t, os.WriteFile(filepath.Join(repo, "src", "last.ts"), []byte("source"), 0o644))
	require.NoError(t, w.Close())
	time.Sleep(refresh + 150*time.Millisecond)
	require.Equal(t, int32(1), count.Load())
}

func TestWatcherNestedGitignorePrunesSubtreeBeforeWatchOpens(t *testing.T) {
	root := t.TempDir()
	web := filepath.Join(root, "repo", "apps", "web")
	require.NoError(t, os.MkdirAll(filepath.Join(web, "src"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "repo", "dist", "deep"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "repo", ".gitignore"), []byte("*.log\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(web, ".gitignore"), []byte("# local runtime\n.sites-runtime/\n"), 0o644))
	for d := 0; d < 20; d++ {
		dir := filepath.Join(web, ".sites-runtime", "pnpm-store", fmt.Sprintf("pkg-%d", d))
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}

	w, err := NewWorkspaceWatcher(root, nil, WorkspaceWatcherOptions{RefreshInterval: 200 * time.Millisecond})
	require.NoError(t, err)
	defer w.Close()

	watched := w.WatchedDirs()
	require.True(t, slices.Contains(watched, filepath.Join(web, "src")))
	for _, d := range watched {
		require.NotContains(t, d, ".sites-runtime")
		require.NotContains(t, d, "/dist")
	}
	require.Less(t, len(watched), 10)
}

func TestWatcherGitignoreChangeAppliesToNewDirectories(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "src"), 0o755))

	gitignoreSeen := make(chan struct{}, 1)
	w, err := NewWorkspaceWatcher(root, nil, WorkspaceWatcherOptions{
		RefreshInterval: 200 * time.Millisecond,
		OnEvent: func(_ fsnotify.Op, p string) {
			if p == filepath.Join(root, ".gitignore") {
				select {
				case gitignoreSeen <- struct{}{}:
				default:
				}
			}
		},
	})
	require.NoError(t, err)
	defer w.Close()

	require.NoError(t, os.WriteFile(filepath.Join(root, ".gitignore"), []byte("out/\n"), 0o644))
	select {
	case <-gitignoreSeen:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for .gitignore event")
	}
	// Small pause so observe() finishes invalidating pruner before creating out/.
	time.Sleep(50 * time.Millisecond)

	require.NoError(t, os.MkdirAll(filepath.Join(root, "out", "deep"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "kept"), 0o755))
	waitForCondition(t, 3*time.Second, func() bool {
		return slices.Contains(w.WatchedDirs(), filepath.Join(root, "kept"))
	})
	for _, d := range w.WatchedDirs() {
		require.False(t, strings.HasPrefix(d, filepath.Join(root, "out")), "unexpected watch under pruned out/: %s", d)
	}
}

func TestCrossWatcherSymlinkDeduplicationAndHandover(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "real", "repo")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, "src"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "src", "0.ts"), []byte("x"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(base, "playgrounds"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(base, "work", "playground"), 0o755))

	playgroundLink := filepath.Join(base, "playgrounds", "repo")
	agentLink := filepath.Join(base, "work", "playground", "repo")
	require.NoError(t, os.Symlink(repo, playgroundLink))
	require.NoError(t, os.Symlink(repo, agentLink))

	var playgroundRefreshes atomic.Int32
	var agentRefreshes atomic.Int32
	refresh := 250 * time.Millisecond

	playground, err := NewWorkspaceWatcher(filepath.Join(base, "playgrounds"), func() {
		playgroundRefreshes.Add(1)
	}, WorkspaceWatcherOptions{RefreshInterval: refresh})
	require.NoError(t, err)
	defer playground.Close()

	agent, err := NewWorkspaceWatcher(filepath.Join(base, "work"), func() {
		agentRefreshes.Add(1)
	}, WorkspaceWatcherOptions{RefreshInterval: refresh})
	require.NoError(t, err)
	defer agent.Close()

	// Playground owns the repo watch; agent does not open duplicate watches under agentLink.
	require.True(t, slices.Contains(playground.WatchedDirs(), filepath.Join(playgroundLink, "src")))
	for _, d := range agent.WatchedDirs() {
		require.False(t, d == agentLink || strings.HasPrefix(d, agentLink+string(os.PathSeparator)),
			"agent should not duplicate watch under %s, got %s", agentLink, d)
	}
	require.True(t, slices.Contains(agent.WatchedDirs(), filepath.Join(base, "work", "playground")))

	// Writing inside repo refreshes BOTH playground and follower agent.
	require.NoError(t, os.WriteFile(filepath.Join(repo, "src", "new.ts"), []byte("x"), 0o644))
	waitForCondition(t, 3*time.Second, func() bool {
		return playgroundRefreshes.Load() == 1 && agentRefreshes.Load() == 1
	})

	// Closing playground hands over ownership to agent (with a handover refresh).
	require.NoError(t, playground.Close())
	waitForCondition(t, 3*time.Second, func() bool {
		return slices.Contains(agent.WatchedDirs(), filepath.Join(agentLink, "src"))
	})
	// Wait for handover refresh to fire.
	waitForCondition(t, 3*time.Second, func() bool {
		return agentRefreshes.Load() >= 2
	})
	beforeLater := agentRefreshes.Load()

	// Subsequent edits refresh agent directly and do NOT refresh closed playground.
	require.NoError(t, os.WriteFile(filepath.Join(repo, "src", "later.ts"), []byte("x"), 0o644))
	waitForCondition(t, 3*time.Second, func() bool {
		return agentRefreshes.Load() == beforeLater+1
	})
	require.Equal(t, int32(1), playgroundRefreshes.Load())
}

func TestWatchBudgetCapsDirectoriesAndWarnsOnce(t *testing.T) {
	root := t.TempDir()
	for d := 0; d < 6; d++ {
		require.NoError(t, os.MkdirAll(filepath.Join(root, fmt.Sprintf("dir-%d", d)), 0o755))
	}

	var warnMu sync.Mutex
	var warnings []string
	w, err := NewWorkspaceWatcher(root, nil, WorkspaceWatcherOptions{
		MaxPaths:        3,
		RefreshInterval: 200 * time.Millisecond,
		Warn: func(msg string) {
			warnMu.Lock()
			warnings = append(warnings, msg)
			warnMu.Unlock()
		},
	})
	require.NoError(t, err)
	defer w.Close()

	require.LessOrEqual(t, len(w.WatchedDirs()), 3)
	warnMu.Lock()
	require.Len(t, warnings, 1)
	require.Contains(t, warnings[0], root)
	require.Contains(t, warnings[0], "3")
	warnMu.Unlock()

	// Adding more directories still stays capped and never emits a second warning.
	require.NoError(t, os.MkdirAll(filepath.Join(root, "dir-extra"), 0o755))
	time.Sleep(200 * time.Millisecond)
	require.LessOrEqual(t, len(w.WatchedDirs()), 3)
	warnMu.Lock()
	require.Len(t, warnings, 1)
	warnMu.Unlock()
}

func TestLiveIgnoreChangesReallocateWatchBudget(t *testing.T) {
	for _, config := range []string{".gitignore", ".fibe/settings.json"} {
		t.Run(config, func(t *testing.T) {
			root := t.TempDir()
			for _, name := range []string{"before", "after"} {
				require.NoError(t, os.MkdirAll(filepath.Join(root, name, "deep"), 0755))
			}
			target := filepath.Join(root, config)
			require.NoError(t, os.MkdirAll(filepath.Dir(target), 0755))
			hide := func(name string) {
				content := name + "/\n"
				if config != ".gitignore" {
					content = fmt.Sprintf(`{"fileBrowser":{"exclude":[%q]}}`, name)
				}
				require.NoError(t, os.WriteFile(target, []byte(content), 0600))
			}
			hide("after")
			change := make(chan string, 32)
			limit := 3
			if config != ".gitignore" {
				limit++
			}
			w, err := NewWorkspaceWatcher(root, nil, WorkspaceWatcherOptions{
				MaxPaths: limit, RefreshInterval: 20 * time.Millisecond,
				OnEvent: func(_ fsnotify.Op, name string) {
					select {
					case change <- name:
					default:
					}
				},
			})
			require.NoError(t, err)
			defer w.Close()
			before := filepath.Join(root, "before", "deep")
			after := filepath.Join(root, "after", "deep")
			require.Contains(t, w.WatchedDirs(), before)
			require.NotContains(t, w.WatchedDirs(), after)
			hide("before")
			waitForCondition(t, 3*time.Second, func() bool { return slices.Contains(w.WatchedDirs(), after) })
			require.NotContains(t, w.WatchedDirs(), before)
			require.LessOrEqual(t, len(w.WatchedDirs()), limit)
			file := filepath.Join(after, "edited.txt")
			require.NoError(t, os.WriteFile(file, []byte("visible"), 0600))
			timeout := time.After(3 * time.Second)
			for {
				select {
				case name := <-change:
					if name == file {
						return
					}
				case <-timeout:
					t.Fatal("newly visible file has no registered watch")
				}
			}
		})
	}
}

func TestIgnoreChangeHandsSharedDirectoryToFollower(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "project")
	require.NoError(t, os.MkdirAll(filepath.Join(sub, "deep"), 0755))
	first, err := NewWorkspaceWatcher(root, nil, WorkspaceWatcherOptions{})
	require.NoError(t, err)
	defer first.Close()
	second, err := NewWorkspaceWatcher(sub, nil, WorkspaceWatcherOptions{})
	require.NoError(t, err)
	defer second.Close()
	require.Empty(t, second.WatchedDirs())
	require.NoError(t, os.WriteFile(filepath.Join(root, ".gitignore"), []byte("project/\n"), 0600))
	waitForCondition(t, 3*time.Second, func() bool { return slices.Contains(second.WatchedDirs(), filepath.Join(sub, "deep")) })
	require.NotContains(t, first.WatchedDirs(), sub)
}

func TestRetargetedClaimHandsOldTreeToFollower(t *testing.T) {
	for _, alreadyOwned := range []bool{false, true} {
		t.Run(fmt.Sprintf("newTargetOwned=%t", alreadyOwned), func(t *testing.T) {
			oldTarget, newTarget := t.TempDir(), t.TempDir()
			deep := filepath.Join(oldTarget, "nested")
			require.NoError(t, os.Mkdir(deep, 0755))
			link := filepath.Join(t.TempDir(), "workspace")
			require.NoError(t, os.Symlink(oldTarget, link))
			first, err := NewWorkspaceWatcher(link, nil, WorkspaceWatcherOptions{})
			require.NoError(t, err)
			defer first.Close()
			second, err := NewWorkspaceWatcher(oldTarget, nil, WorkspaceWatcherOptions{})
			require.NoError(t, err)
			defer second.Close()
			require.Empty(t, second.WatchedDirs())
			if alreadyOwned {
				third, err := NewWorkspaceWatcher(newTarget, nil, WorkspaceWatcherOptions{})
				require.NoError(t, err)
				defer third.Close()
			}
			// A coalesced filesystem event can report only the new target.
			require.NoError(t, os.Remove(link))
			require.NoError(t, os.Symlink(newTarget, link))
			first.handleEvent(fsnotify.Event{Name: link, Op: fsnotify.Create})
			if alreadyOwned {
				require.Empty(t, first.WatchedDirs())
			} else {
				require.Equal(t, []string{link}, first.WatchedDirs())
			}
			require.Contains(t, second.WatchedDirs(), deep)
			fourth, err := NewWorkspaceWatcher(oldTarget, nil, WorkspaceWatcherOptions{})
			require.NoError(t, err)
			defer fourth.Close()
			require.Empty(t, fourth.WatchedDirs())
			require.NoError(t, second.Close())
			require.Contains(t, fourth.WatchedDirs(), deep)
		})
	}
}
