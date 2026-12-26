package playgrounds

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/config"
	"github.com/stretchr/testify/require"
)

// The coalescer consults Done after deciding which computation to wait on.
type playgroundReadWaiter struct {
	context.Context
	release func()
}

func (w playgroundReadWaiter) Done() <-chan struct{} {
	w.release()
	return w.Context.Done()
}

func TestPlaygroundReadsFollowTheCurrentLink(t *testing.T) {
	for _, kind := range []string{"tree", "stats"} {
		for _, change := range []bool{false, true} {
			for _, cancel := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/switch=%t/cancel=%t", kind, change, cancel), func(t *testing.T) {
					checkOverlappingPlaygroundReads(t, kind, change, cancel)
				})
			}
		}
	}
}

func checkOverlappingPlaygroundReads(t *testing.T, kind string, change, cancelFirst bool) {
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	dir, oldRepo, newRepo := t.TempDir(), t.TempDir(), t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(oldRepo, "before.txt"), []byte("before"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(newRepo, "after.txt"), []byte("one\ntwo"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(newRepo, "added.txt"), []byte("three"), 0600))
	require.NoError(t, os.Symlink(oldRepo, filepath.Join(dir, "old")))
	require.NoError(t, os.Symlink(newRepo, filepath.Join(dir, "new")))
	link := filepath.Join(dir, ".current_playground.json")
	require.NoError(t, os.WriteFile(link, []byte(`{"name":"old"}`), 0600))
	cfg := StaticConfig{PlaygroundsDir: dir}
	svc := NewPlaygroundsService(cfg, nil, nil, &mockCommandRunner{})
	// The first discovery has selected the old Repository. Keep it in flight
	// until the next public read joins or starts a separate computation.
	ready, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	var discoveries atomic.Int32
	svc.getReposOverride = func(run context.Context, _ time.Duration) ([]LocalPlaygroundRepo, error) {
		name, _ := svc.Browser().GetCurrentLink(run)
		if discoveries.Add(1) == 1 {
			close(ready)
			select {
			case <-resume:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if name == "old" {
			return []LocalPlaygroundRepo{makeRepoEntry(oldRepo, "old")}, nil
		}
		return []LocalPlaygroundRepo{makeRepoEntry(newRepo, "new")}, nil
	}

	early, cancel := context.WithCancel(ctx)
	defer cancel()
	finished := make(chan error, 1)
	go func() {
		if kind == "tree" {
			_, err := svc.GetTree(early)
			finished <- err
		} else {
			_, err := svc.GetStats(early)
			finished <- err
		}
	}()
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal("first read did not reach Repository discovery")
	}
	if cancelFirst {
		cancel()
		require.ErrorIs(t, <-finished, context.Canceled)
	}
	wantPaths := []string{"old/before.txt"}
	wantLines := 1
	wantDiscoveryCount := int32(1)
	if kind == "stats" {
		// Stats also checks for linked Repositories independently of the walk.
		wantDiscoveryCount++
	}
	if change {
		// A same-size update changes only the link marker. The two Repository
		// directories stay put so a stale scope would expose the previous list.
		require.NoError(t, os.WriteFile(link, []byte(`{"name":"new"}`), 0600))
		current, ok := svc.Browser().GetCurrentLink(ctx)
		require.True(t, ok)
		require.Equal(t, "new", current)
		body, err := svc.GetFileContent(ctx, "new/after.txt")
		require.NoError(t, err)
		require.Equal(t, "one\ntwo", body)
		wantPaths = []string{"new/after.txt", "new/added.txt"}
		wantLines = 3
		wantDiscoveryCount = 2*wantDiscoveryCount + 1 // separate builders plus the direct read
	}
	late := playgroundReadWaiter{Context: ctx, release: release}
	if kind == "tree" {
		tree, err := svc.GetTree(late)
		require.NoError(t, err)
		var paths []string
		for _, repo := range tree {
			for _, file := range repo.Children {
				paths = append(paths, file.Path)
			}
		}
		require.ElementsMatch(t, wantPaths, paths)
	} else {
		stats, err := svc.GetStats(late)
		require.NoError(t, err)
		require.Equal(t, len(wantPaths), stats.FileCount)
		require.Equal(t, wantLines, stats.TotalLines)
	}
	if !cancelFirst {
		require.NoError(t, <-finished)
	}
	// Cancelled subscribers leave a bounded computation behind. Let it drain
	// before the test removes its fixture.
	require.Eventually(t, func() bool {
		svc.inflight.mu.Lock()
		defer svc.inflight.mu.Unlock()
		return len(svc.inflight.inflight) == 0
	}, 3*time.Second, time.Millisecond)
	require.Equal(t, wantDiscoveryCount, discoveries.Load())
}

func TestPlaygroundDirectoryPrecedence(t *testing.T) {
	data := t.TempDir()
	t.Chdir(data)
	for _, tc := range []struct {
		name, agent, conversation, override, want, helper string
	}{
		{"missing Agent", "unset", "chat-2", "", "chat-2", "chat-2"},
		{"missing both", "unset", "", "", "default", "default"},
		{"blank Agent", "", "chat-2", "", "default", "chat-2"},
		{"spaces Agent", "  ", "chat-2", "  ", "default", "chat-2"},
		{"Agent wins", "agent-77", "chat-2", "", "agent-77", "agent-77"},
		{"override wins", " ", "chat-2", "links", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agent := tc.agent
			t.Setenv("FIBE_AGENT_ID", agent)
			if agent == "unset" {
				agent = ""
				require.NoError(t, os.Unsetenv("FIBE_AGENT_ID"))
			}
			t.Setenv("CONVERSATION_ID", tc.conversation)
			t.Setenv("PLAYGROUNDS_DIR", tc.override)
			settings := config.NewConfigServiceWithSettings(config.FibeSettings{DataDir: &data})
			expected := func(id string) string {
				if id == "" {
					return filepath.Join(data, "links")
				}
				return filepath.Join(data, id, "playground")
			}
			require.Equal(t, expected(tc.want), settings.GetPlaygroundsDir())
			// This string-only helper cannot distinguish a missing variable from a blank one.
			require.Equal(t, expected(tc.helper), ResolvePlaygroundsDir(tc.override, data, agent, tc.conversation))
		})
	}
}
