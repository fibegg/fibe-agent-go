package trustedfs

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLoadWorkspaceSettings(t *testing.T) {
	t.Run("defaults when file missing", func(t *testing.T) {
		dir := t.TempDir()
		s := LoadWorkspaceSettings(dir, nil)
		require.True(t, s.IgnoredNames["node_modules"])
		require.True(t, s.IgnoredNames[".git"])
		require.True(t, s.VisibleHidden[".claude"])
		require.True(t, s.VisibleHidden[".opencode"])
		require.False(t, s.ShowHidden)
		require.True(t, s.IsHidden(".env"))
		require.False(t, s.IsHidden(".claude"))
		require.False(t, s.IsHidden("README.md"))
	})

	t.Run("defaults on invalid JSON without throwing", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".fibe"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".fibe", "settings.json"), []byte("invalid json"), 0o644))
		s := LoadWorkspaceSettings(dir, nil)
		require.True(t, s.IgnoredNames["node_modules"])
		require.False(t, s.ShowHidden)
	})

	t.Run("merges exclude, visibleHidden, and showHidden", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".fibe"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".fibe", "settings.json"), []byte(`{
			"fileBrowser": {
				"exclude": ["my_secret"],
				"visibleHidden": [".vscode"],
				"showHidden": true
			}
		}`), 0o644))

		s := LoadWorkspaceSettingsTrusted(context.Background(), dir)
		require.True(t, s.IgnoredNames["node_modules"])
		require.True(t, s.IgnoredNames[".git"])
		require.True(t, s.IgnoredNames["my_secret"])
		require.True(t, s.VisibleHidden[".claude"])
		require.True(t, s.VisibleHidden[".opencode"])
		require.True(t, s.VisibleHidden[".vscode"])
		require.True(t, s.ShowHidden)
		require.False(t, s.IsHidden(".env"))
		require.True(t, s.ShouldSkipEntry("my_secret"))
	})
}

func TestGeneratedWorkspacePaths(t *testing.T) {
	for _, name := range []string{
		"node_modules", ".git", "build", ".gradle", ".expo", ".next",
		"dist", ".cache", "cache", "caches", ".turbo", ".parcel-cache", "coverage",
	} {
		require.True(t, IsGeneratedWorkspaceName(name), name)
		require.True(t, IsGeneratedWorkspacePath("/root", "/root/repo/android/"+name+"/file"), name)
	}
	require.False(t, IsGeneratedWorkspacePath("/root", "/root/repo/src/build.ts"))
}
