package trustedfs

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGitignoreUtils(t *testing.T) {
	setup := func(t *testing.T, content string) string {
		t.Helper()
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(content), 0o644))
		return dir
	}

	t.Run("simple patterns", func(t *testing.T) {
		dir := setup(t, "node_modules\n*.log\n")
		f := LoadGitignore(dir, nil, nil)
		require.True(t, f.Ignores("node_modules"))
		require.True(t, f.Ignores("error.log"))
		require.False(t, f.Ignores("src/app.ts"))
	})

	t.Run("comments and blank lines", func(t *testing.T) {
		dir := setup(t, "# comment\n\nnode_modules\n")
		f := LoadGitignore(dir, nil, nil)
		require.True(t, f.Ignores("node_modules"))
		require.False(t, f.Ignores("# comment"))
	})

	t.Run("negation patterns", func(t *testing.T) {
		dir := setup(t, "*.log\n!important.log\n")
		f := LoadGitignore(dir, nil, nil)
		require.True(t, f.Ignores("error.log"))
		require.False(t, f.Ignores("important.log"))
	})

	t.Run("directory patterns ending with /", func(t *testing.T) {
		dir := setup(t, "build/\n")
		f := LoadGitignore(dir, nil, nil)
		require.True(t, f.Ignores("build"))
		require.True(t, f.Ignores("build/output.js"))
	})

	t.Run("path patterns with / and **", func(t *testing.T) {
		dir := setup(t, "src/generated\nfoo/**/bar.txt\n")
		f := LoadGitignore(dir, nil, nil)
		require.True(t, f.Ignores("src/generated"))
		require.False(t, f.Ignores("other/generated"))
		require.True(t, f.Ignores("foo/a/b/bar.txt"))
	})

	t.Run("missing .gitignore returns empty filter", func(t *testing.T) {
		f := LoadGitignore(t.TempDir(), nil, nil)
		require.False(t, f.Ignores("anything"))
	})

	t.Run("combines with parent filter", func(t *testing.T) {
		dir := setup(t, "local-only\n!from-parent\n")
		parent := ParseGitignore("from-parent\n")
		f := LoadGitignore(dir, parent, nil)
		require.True(t, f.Ignores("from-parent"))
		require.True(t, f.Ignores("local-only"))
		require.False(t, f.Ignores("neither"))
	})

	t.Run("glob wildcards", func(t *testing.T) {
		dir := setup(t, "*.tmp\ntest-*\n")
		f := LoadGitignore(dir, nil, nil)
		require.True(t, f.Ignores("file.tmp"))
		require.True(t, f.Ignores("test-output"))
		require.False(t, f.Ignores("file.ts"))
	})
}

func TestIgnoreEntriesRespectRuleDirectoryTypeAndPrecedence(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "nested")
	sub := filepath.Join(nested, "sub")
	require.NoError(t, os.MkdirAll(sub, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".gitignore"), []byte("*.log\nnested/filtered.txt\nnested/sub/deep\nfolderOnly/\n"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(nested, ".gitignore"), []byte("!allow.log\n"), 0644))
	parent := LoadGitignore(root, nil, nil)
	child := LoadGitignore(nested, parent, nil)
	grandchild := LoadGitignore(sub, child, nil)
	require.True(t, IgnoresEntry(parent, "folderOnly", true))
	require.False(t, IgnoresEntry(parent, "folderOnly", false))
	require.True(t, IgnoresEntry(parent, "allow.log", false))
	require.False(t, IgnoresEntry(child, "allow.log", false))
	require.True(t, IgnoresEntry(child, "other.log", false))
	require.True(t, IgnoresEntry(child, "filtered.txt", false))
	require.False(t, IgnoresEntry(grandchild, "filtered.txt", false))
	require.True(t, IgnoresEntry(grandchild, "deep", true))
	p := NewWorkspacePruner(root, nil)
	require.True(t, p.Prunes(filepath.Join(sub, "deep")))
	require.False(t, p.Prunes(filepath.Join(nested, "allow.log")))
	require.True(t, p.Prunes(filepath.Join(nested, "filtered.txt")))
}
