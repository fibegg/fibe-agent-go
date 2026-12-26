package playgrounds

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/trustedfs"
	"github.com/stretchr/testify/require"
)

func TestDefaultWorkspaceResolver(t *testing.T) {
	dataDir := t.TempDir()
	defaultDir := filepath.Join(dataDir, "agent-1")

	cases := []struct {
		provider string
		convID   string
		expected string
		created  bool
	}{
		{"claude-code", "default", filepath.Join(defaultDir, "claude_workspace"), true},
		{"openai-codex", "conv-2", filepath.Join(defaultDir, "codex_workspace"), true},
		{"gemini", "conv-2", filepath.Join(defaultDir, "gemini_workspace"), true},
		{"antigravity", "default", filepath.Join(defaultDir, "antigravity_workspace"), true},
		{"opencode", "default", filepath.Join(defaultDir, "opencode_workspace"), true},
		{"pi", "default", filepath.Join(defaultDir, "pi_workspace"), true},
		{"cursor", "conv-2", filepath.Join(dataDir, "conversations", "conv-2", "cursor_workspace"), false},
		{"mock", "default", "", false},
	}

	for _, tc := range cases {
		r := &DefaultWorkspaceResolver{
			Provider:                   tc.provider,
			DataDir:                    dataDir,
			DefaultConversationDataDir: defaultDir,
		}
		got := r.ResolveWorkingDir(tc.convID)
		require.Equal(t, tc.expected, got, tc.provider)
		if tc.created {
			info, err := os.Stat(got)
			require.NoError(t, err, tc.provider)
			require.True(t, info.IsDir())
		}
	}

	// Unknown conversation returns "" without preparing directories.
	r := &DefaultWorkspaceResolver{
		Provider:                   "claude-code",
		DataDir:                    dataDir,
		DefaultConversationDataDir: filepath.Join(dataDir, "unused"),
		ConversationExists:         func(id string) bool { return id == "thread-a" },
	}
	require.Empty(t, r.ResolveWorkingDir("missing-thread"))
	_, err := os.Stat(filepath.Join(dataDir, "unused"))
	require.True(t, os.IsNotExist(err))
}

func TestAgentFilesServiceCRUDAndTrustBoundary(t *testing.T) {
	ctx := context.Background()
	fixture := t.TempDir()
	agentDir := filepath.Join(fixture, "workspace")
	repo := filepath.Join(fixture, "repo")
	outside := filepath.Join(fixture, "outside")
	for _, d := range []string{agentDir, repo, outside} {
		require.NoError(t, os.MkdirAll(d, 0o755))
	}
	require.NoError(t, os.WriteFile(filepath.Join(repo, "source.txt"), []byte("repo-data"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0o644))
	require.NoError(t, os.Symlink(repo, filepath.Join(agentDir, "linked-repo")))
	require.NoError(t, os.Symlink(outside, filepath.Join(agentDir, "escape")))

	pgSvc := NewPlaygroundsService(StaticConfig{PlaygroundsDir: agentDir}, nil, nil, nil)
	pgSvc.getReposOverride = func(context.Context, time.Duration) ([]LocalPlaygroundRepo, error) {
		return []LocalPlaygroundRepo{makeRepoEntry(repo, "repo")}, nil
	}

	svc := NewAgentFilesService(WorkspaceResolverFunc(func(convID string) string {
		if convID == "missing" {
			return ""
		}
		return agentDir
	}), pgSvc)

	// Unknown conversation -> empty tree, unavailable stats, 404 on writes.
	tree, err := svc.GetTree(ctx, "missing")
	require.NoError(t, err)
	require.Empty(t, tree)

	stats, err := svc.GetStats(ctx, "missing")
	require.NoError(t, err)
	require.Equal(t, AgentWorkspaceStats{FileCount: 0, TotalLines: 0, WorkspaceAvailable: false}, stats)

	err = svc.SaveFileContent(ctx, "a.txt", "x", "missing")
	code, _, msg, _ := StatusCodeOf(err)
	require.Equal(t, http.StatusNotFound, code)
	require.Equal(t, "No agent working directory", msg)

	// Save, read, raw, upload, folder contents, and linked repo access.
	require.NoError(t, svc.SaveFileContent(ctx, "nested/zoo.html", "<h1>Zoo</h1>", ""))
	content, err := svc.GetFileContent(ctx, "nested/zoo.html", "")
	require.NoError(t, err)
	require.Equal(t, "<h1>Zoo</h1>", content)

	raw, err := svc.OpenRawFile(ctx, "nested/zoo.html", "")
	require.NoError(t, err)
	require.Equal(t, "text/html", raw.ContentType)
	require.NoError(t, raw.Close())

	saved, err := svc.UploadFile(ctx, "assets", "safe-name.txt", []byte("agent file content"), "")
	require.NoError(t, err)
	require.Equal(t, "assets/safe-name.txt", saved)

	// Traversal & escape denied.
	_, err = svc.UploadFile(ctx, "../outside", "test.txt", []byte("x"), "")
	require.True(t, trustedfs.IsNotFound(err))
	err = svc.SaveFileContent(ctx, "../outside.html", "x", "")
	require.True(t, trustedfs.IsNotFound(err))
	_, err = svc.GetFileContent(ctx, "escape/secret.txt", "")
	require.True(t, trustedfs.IsNotFound(err))

	// Linked playground repo is readable through agent-files!
	repoContent, err := svc.GetFileContent(ctx, "linked-repo/source.txt", "")
	require.NoError(t, err)
	require.Equal(t, "repo-data", repoContent)

	stats, err = svc.GetStats(ctx, "")
	require.NoError(t, err)
	require.True(t, stats.WorkspaceAvailable)
	require.Equal(t, 3, stats.FileCount) // zoo.html, safe-name.txt, linked-repo/source.txt

	folder, err := svc.GetFolderFileContents(ctx, "nested", "")
	require.NoError(t, err)
	require.Equal(t, []FileContentEntry{{Path: "nested/zoo.html", Content: "<h1>Zoo</h1>"}}, folder)

	// Watcher lifecycle smoke test.
	w := NewAgentFilesWatcher(svc, trustedfs.WorkspaceWatcherOptions{RefreshInterval: 150 * time.Millisecond})
	var fired atomic.Int32
	unsub := w.Subscribe(func() { fired.Add(1) })
	defer unsub()
	require.NoError(t, w.Start())
	defer w.Close()

	require.NoError(t, os.WriteFile(filepath.Join(agentDir, "watch-ping.txt"), []byte("ping"), 0o644))
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && fired.Load() == 0 {
		time.Sleep(25 * time.Millisecond)
	}
	require.GreaterOrEqual(t, fired.Load(), int32(1))
}

func TestAgentTreeAndStatsUseNestedIgnoreRules(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, "nested"), 0755))
	for file, contents := range map[string]string{
		".gitignore":          "*.log\nnested/filtered.txt\nfolderOnly/\n",
		"nested/.gitignore":   "!allow.log\n",
		"nested/filtered.txt": "excluded", "nested/allow.log": "allowed", "nested/drop.log": "ignored", "folderOnly": "file",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(root, file), []byte(contents), 0644))
	}
	pg := NewPlaygroundsService(StaticConfig{PlaygroundsDir: root}, nil, nil, nil)
	svc := NewAgentFilesService(WorkspaceResolverFunc(func(string) string { return root }), pg)
	tree, err := svc.GetTree(t.Context(), "default")
	require.NoError(t, err)
	require.Len(t, tree, 2)
	require.Equal(t, "nested", tree[0].Name)
	require.Len(t, tree[0].Children, 1)
	require.Equal(t, "allow.log", tree[0].Children[0].Name)
	require.Equal(t, "folderOnly", tree[1].Name)
	stats, err := svc.GetStats(t.Context(), "default")
	require.NoError(t, err)
	require.Equal(t, 2, stats.FileCount)
}
