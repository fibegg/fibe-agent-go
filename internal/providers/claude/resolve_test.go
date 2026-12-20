package claude

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func makeFakeExecutable(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o755))
	require.NoError(t, os.Chmod(path, 0o755))
}

func TestResolveClaudeOverrideAndCache(t *testing.T) {
	ResetResolveClaudeCache()
	t.Cleanup(ResetResolveClaudeCache)

	tmp := t.TempDir()
	fakeBin := filepath.Join(tmp, "override-bin", "claude")
	makeFakeExecutable(t, fakeBin)

	t.Setenv("CLAUDE_PATH", fakeBin)
	got, err := ResolveClaude()
	require.NoError(t, err)
	require.Equal(t, fakeBin, got)

	// Cached value persists even if CLAUDE_PATH changes.
	t.Setenv("CLAUDE_PATH", filepath.Join(tmp, "missing"))
	got2, err := ResolveClaude()
	require.NoError(t, err)
	require.Equal(t, fakeBin, got2)

	// After reset, non-existent override fails closed.
	ResetResolveClaudeCache()
	_, err = ResolveClaude()
	require.Error(t, err)
	require.Contains(t, err.Error(), "CLAUDE_PATH is set but does not exist")

	// Non-executable override fails closed.
	nonExec := filepath.Join(tmp, "non-exec", "claude")
	require.NoError(t, os.MkdirAll(filepath.Dir(nonExec), 0o755))
	require.NoError(t, os.WriteFile(nonExec, []byte("#!/bin/sh\nexit 0\n"), 0o644))
	require.NoError(t, os.Chmod(nonExec, 0o644))
	t.Setenv("CLAUDE_PATH", nonExec)
	ResetResolveClaudeCache()
	_, err = ResolveClaude()
	require.Error(t, err)
	require.Contains(t, err.Error(), "CLAUDE_PATH is set but is not executable")
}

func TestResolveClaudePathLookup(t *testing.T) {
	ResetResolveClaudeCache()
	t.Cleanup(ResetResolveClaudeCache)

	tmp := t.TempDir()
	fakeBin := filepath.Join(tmp, "claude")
	makeFakeExecutable(t, fakeBin)

	t.Setenv("CLAUDE_PATH", "")
	t.Setenv("PATH", tmp)
	got, err := ResolveClaude()
	require.NoError(t, err)
	require.Equal(t, fakeBin, got)
}

func TestNVMSemverDescendingAndEnrichedPath(t *testing.T) {
	tmp := t.TempDir()
	nvmDir := filepath.Join(tmp, ".nvm")
	for _, v := range []string{"v18.12.1", "v22.2.0", "v20.19.0", "v22.14.0", "v22.14.3", "not-a-version"} {
		require.NoError(t, os.MkdirAll(filepath.Join(nvmDir, "versions", "node", v, "bin"), 0o755))
	}

	dirs := nvmBinDirsFrom(nvmDir)
	require.Equal(t, []string{
		filepath.Join(nvmDir, "versions", "node", "v22.14.3", "bin"),
		filepath.Join(nvmDir, "versions", "node", "v22.14.0", "bin"),
		filepath.Join(nvmDir, "versions", "node", "v22.2.0", "bin"),
		filepath.Join(nvmDir, "versions", "node", "v20.19.0", "bin"),
		filepath.Join(nvmDir, "versions", "node", "v18.12.1", "bin"),
	}, dirs)

	overrideDir := filepath.Join(tmp, "custom-bin")
	t.Setenv("CLAUDE_PATH", filepath.Join(overrideDir, "claude"))
	enriched := getEnrichedPathFrom("/usr/bin:/bin", nvmDir)
	parts := strings.Split(enriched, ":")
	require.Equal(t, overrideDir, parts[0])
	require.Equal(t, dirs[0], parts[1])
	require.True(t, strings.HasSuffix(enriched, ":/usr/bin:/bin"))

	// Does not duplicate existing directories.
	enrichedNoDup := getEnrichedPathFrom(overrideDir+":/usr/bin", nvmDir)
	count := 0
	for _, p := range strings.Split(enrichedNoDup, ":") {
		if p == overrideDir {
			count++
		}
	}
	require.Equal(t, 1, count)

	// Handles empty PATH cleanly.
	t.Setenv("CLAUDE_PATH", "")
	require.Equal(t, "", getEnrichedPathFrom("", filepath.Join(tmp, "nonexistent")))
}

func TestLaunchCommand(t *testing.T) {
	bin, args := LaunchCommand("/usr/local/bin/claude", []string{"--verbose"})
	require.Equal(t, "/usr/local/bin/claude", bin)
	require.Equal(t, []string{"--verbose"}, args)

	for _, ext := range []string{".js", ".mjs", ".ts", ".tsx", ".jsx"} {
		script := "/opt/claude/cli" + ext
		bin, args := LaunchCommand(script, []string{"--output-format", "stream-json"})
		require.Equal(t, "node", bin)
		require.Equal(t, []string{script, "--output-format", "stream-json"}, args)
	}
}
