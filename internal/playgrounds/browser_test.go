package playgrounds

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPlaygroundBrowserService(t *testing.T) {
	ctx := context.Background()

	t.Run("browse returns empty for subdir, deduplicates names, and maps CLI failure to 404", func(t *testing.T) {
		rootDir := t.TempDir()
		pgDir := t.TempDir()
		mock := &mockCommandRunner{}
		cfg := StaticConfig{PlaygroundsDir: pgDir, HostRoot: rootDir}
		svc := NewPlaygroundBrowserService(cfg, NewLocalPlaygroundsRunner(cfg, mock))

		entries, err := svc.Browse(ctx, "sub")
		require.NoError(t, err)
		require.Empty(t, entries)
		require.Empty(t, mock.calls)

		mock.handler = func(_ context.Context, _ string, _ []string, _ CommandOptions) (CommandResult, error) {
			return CommandResult{Stdout: `[
				{"id":"1","name":"alice2","spec":"eotm-2"},
				{"id":"1","name":"alice2","spec":"eotm-2"},
				{"id":"2","name":"","spec":"eotm-2"},
				{"id":"3","name":"alice3","spec":"eotm-2"}
			]`}, nil
		}
		entries, err = svc.Browse(ctx, "")
		require.NoError(t, err)
		require.Equal(t, []BrowseEntry{
			{Name: "alice2", Path: "alice2", Type: "directory"},
			{Name: "alice3", Path: "alice3", Type: "directory"},
		}, entries)
		require.Equal(t, []string{"--output", "json", "local", "playgrounds", "info", "--view", "names"}, mock.calls[0].args)
		require.Equal(t, filepath.Join(rootDir, "playgrounds"), envValue(mock.calls[0].opts.Env, "HOST_ROOT"))

		mock.handler = func(_ context.Context, _ string, _ []string, _ CommandOptions) (CommandResult, error) {
			return CommandResult{}, errors.New("script failed")
		}
		_, err = svc.Browse(ctx, "")
		require.Error(t, err)
		code, errName, msg, ok := StatusCodeOf(err)
		require.True(t, ok)
		require.Equal(t, http.StatusNotFound, code)
		require.Equal(t, "NotFoundException", errName)
		require.Equal(t, "Cannot execute Fibe local playgrounds command.", msg)
	})

	t.Run("link validates path and runs fibe local playgrounds link", func(t *testing.T) {
		rootDir := t.TempDir()
		pgDir := t.TempDir()
		mock := &mockCommandRunner{
			handler: func(_ context.Context, _ string, _ []string, _ CommandOptions) (CommandResult, error) {
				return CommandResult{Stdout: "Linked"}, nil
			},
		}
		cfg := StaticConfig{PlaygroundsDir: pgDir, HostRoot: rootDir}
		svc := NewPlaygroundBrowserService(cfg, NewLocalPlaygroundsRunner(cfg, mock))

		_, err := svc.Link(ctx, "   ")
		code, _, msg, _ := StatusCodeOf(err)
		require.Equal(t, http.StatusBadRequest, code)
		require.Equal(t, "Path is required", msg)

		res, err := svc.Link(ctx, "project")
		require.NoError(t, err)
		require.Equal(t, "project", res.LinkedPath)
		require.Equal(t, []string{
			"--output", "json", "local", "playgrounds", "link", "project", "--link-dir", pgDir,
		}, mock.calls[0].args)

		mock.handler = func(_ context.Context, _ string, _ []string, _ CommandOptions) (CommandResult, error) {
			return CommandResult{}, errors.New("linking failed")
		}
		_, err = svc.Link(ctx, "project")
		code, _, msg, _ = StatusCodeOf(err)
		require.Equal(t, http.StatusBadRequest, code)
		require.Contains(t, msg, "Failed to link playground via Fibe CLI")
	})

	t.Run("unlink requires confirm, preserves dir, files and symlink targets, rejects symlink/file root", func(t *testing.T) {
		rootDir := t.TempDir()
		pgDir := t.TempDir()
		target := filepath.Join(rootDir, "playgrounds", "project", "backend")
		require.NoError(t, os.MkdirAll(target, 0o755))
		require.NoError(t, os.Symlink(target, filepath.Join(pgDir, "backend")))
		require.NoError(t, os.WriteFile(filepath.Join(pgDir, ".current_playground.json"), []byte("{}"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(pgDir, "stale.txt"), []byte("old"), 0o644))
		require.NoError(t, os.MkdirAll(filepath.Join(pgDir, "stale-dir"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(pgDir, "stale-dir", "nested.txt"), []byte("old"), 0o644))

		cfg := StaticConfig{PlaygroundsDir: pgDir, HostRoot: rootDir}
		svc := NewPlaygroundBrowserService(cfg, NewLocalPlaygroundsRunner(cfg, &mockCommandRunner{}))

		err := svc.Unlink(ctx, false)
		code, _, msg, _ := StatusCodeOf(err)
		require.Equal(t, http.StatusBadRequest, code)
		require.Equal(t, "unlink requires confirm=true", msg)

		require.NoError(t, svc.Unlink(ctx, true))
		entries, err := os.ReadDir(pgDir)
		require.NoError(t, err)
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		// Uploaded files stay, marked so the directory can be linked again.
		require.ElementsMatch(t, []string{".fibe-playground-links", "stale.txt", "stale-dir"}, names)
		require.FileExists(t, filepath.Join(pgDir, "stale-dir", "nested.txt"))
		_, err = os.Stat(target)
		require.NoError(t, err)

		// Symlink root rejected.
		realDir := filepath.Join(rootDir, "real-pg")
		linkDir := filepath.Join(rootDir, "link-pg")
		require.NoError(t, os.MkdirAll(realDir, 0o755))
		require.NoError(t, os.Symlink(realDir, linkDir))
		svcLink := NewPlaygroundBrowserService(StaticConfig{PlaygroundsDir: linkDir, HostRoot: rootDir}, nil)
		err = svcLink.Unlink(ctx, true)
		code, _, msg, _ = StatusCodeOf(err)
		require.Equal(t, http.StatusBadRequest, code)
		require.Contains(t, msg, "is not a directory")

		// Regular file root rejected.
		fileRoot := filepath.Join(rootDir, "file-pg")
		require.NoError(t, os.WriteFile(fileRoot, []byte("x"), 0o644))
		svcFile := NewPlaygroundBrowserService(StaticConfig{PlaygroundsDir: fileRoot, HostRoot: rootDir}, nil)
		err = svcFile.Unlink(ctx, true)
		code, _, msg, _ = StatusCodeOf(err)
		require.Equal(t, http.StatusBadRequest, code)
		require.Contains(t, msg, "is not a directory")
	})

	t.Run("current reads .current_playground.json and falls back to mounted target inference", func(t *testing.T) {
		rootDir := t.TempDir()
		pgDir := t.TempDir()
		mock := &mockCommandRunner{}
		cfg := StaticConfig{PlaygroundsDir: pgDir, HostRoot: rootDir}
		svc := NewPlaygroundBrowserService(cfg, NewLocalPlaygroundsRunner(cfg, mock))

		// Empty directory -> nil.
		cur, err := svc.Current(ctx)
		require.NoError(t, err)
		require.Nil(t, cur)

		// State file present -> name wins over id.
		require.NoError(t, os.WriteFile(filepath.Join(pgDir, ".current_playground.json"), []byte(`{"id":"42","name":"my-project"}`), 0o644))
		cur, err = svc.Current(ctx)
		require.NoError(t, err)
		require.NotNil(t, cur)
		require.Equal(t, "my-project", *cur)

		// Remove state file and test mount target inference.
		require.NoError(t, os.Remove(filepath.Join(pgDir, ".current_playground.json")))
		aliceBackend := filepath.Join(rootDir, "playgrounds", "alice--10", "backend")
		aliceFrontend := filepath.Join(rootDir, "playgrounds", "alice--10", "frontend")
		bobBackend := filepath.Join(rootDir, "playgrounds", "bob--11", "backend")
		bobFrontend := filepath.Join(rootDir, "playgrounds", "bob--11", "frontend")
		for _, d := range []string{aliceBackend, aliceFrontend, bobBackend, bobFrontend} {
			require.NoError(t, os.MkdirAll(d, 0o755))
		}
		require.NoError(t, os.Symlink(aliceBackend, filepath.Join(pgDir, "backend")))
		require.NoError(t, os.Symlink(aliceFrontend, filepath.Join(pgDir, "frontend")))

		step := 0
		mock.handler = func(_ context.Context, _ string, _ []string, _ CommandOptions) (CommandResult, error) {
			step++
			switch step {
			case 1:
				b, _ := json.Marshal([]LocalPlaygroundName{
					{ID: "10", Name: "alice", Spec: "eotm-2"},
					{ID: "11", Name: "bob", Spec: "eotm-2"},
				})
				return CommandResult{Stdout: string(b)}, nil
			case 2:
				b, _ := json.Marshal([]LocalPlaygroundMount{
					{Service: "api", Mount: aliceBackend},
					{Service: "frontend", Mount: aliceFrontend},
				})
				return CommandResult{Stdout: string(b)}, nil
			default:
				b, _ := json.Marshal([]LocalPlaygroundMount{
					{Service: "api", Mount: bobBackend},
					{Service: "frontend", Mount: bobFrontend},
				})
				return CommandResult{Stdout: string(b)}, nil
			}
		}

		cur, err = svc.Current(ctx)
		require.NoError(t, err)
		require.NotNil(t, cur)
		require.Equal(t, "alice", *cur)
		require.Len(t, mock.calls, 3)
	})
}

func TestMountInfoAndResolvePlaygroundsDir(t *testing.T) {
	sampleMountInfo := `22 1 0:20 / / rw,relatime - overlay overlay rw
45 22 8:1 /srv/fibe/playgrounds /host/playgrounds rw,relatime - ext4 /dev/sda1 rw
46 22 8:1 /var/lib/fibe/with\040space /app/data rw,relatime - ext4 /dev/sda1 rw
`
	mt := ParseMountInfo(sampleMountInfo)
	require.True(t, mt.IsMountPoint("/host/playgrounds"))
	require.True(t, mt.IsMountPoint("/app/data"))
	require.False(t, mt.IsMountPoint("/nope"))

	require.Equal(t, "/srv/fibe/playgrounds/app--77/web", mt.InferHostPath("/host/playgrounds/app--77/web", nil))
	require.Equal(t, "/var/lib/fibe/with space/agent-1", mt.InferHostPath("/app/data/agent-1", nil))

	// Env fallback when mountinfo has no matching bind mount.
	emptyMT := ParseMountInfo("")
	require.Equal(t, "/host-machine/fibe/app--77", emptyMT.InferHostPath("/host/app--77", map[string]string{
		"CONTAINER_HOST_ROOT": "/host",
		"HOST_ROOT":           "/host-machine/fibe",
	}))

	// Matches all 5 scenarios in scripts/ci/playground-link-path.fixture.ts.
	require.Equal(t, "/app/data/agent-77/playground", ResolvePlaygroundsDir("", "/app/data", "agent-77", ""))
	require.Equal(t, "/app/custom-data/agent-205/playground", ResolvePlaygroundsDir("  ", "/app/custom-data", "agent-205", ""))
	require.Equal(t, "/app/data/default/playground", ResolvePlaygroundsDir("", "/app/data", "", ""))
	require.Equal(t, "/app/data/existing-links", ResolvePlaygroundsDir("/app/data/existing-links", "/app/data", "agent-77", ""))
	relResolved := ResolvePlaygroundsDir("data/relative-links", "/app/data", "agent-77", "")
	require.True(t, filepath.IsAbs(relResolved))
	require.True(t, filepath.Base(relResolved) == "relative-links")
}
