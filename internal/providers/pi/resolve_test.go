package pi

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const fixtureVersion = "1.2.3"

func setupPiCache(t *testing.T, home string) string {
	t.Helper()
	tools := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", home)
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("PI_VERSION", fixtureVersion)
	log := filepath.Join(tools, "calls")
	t.Setenv("PI_TEST_LOG", log)
	t.Setenv("PI_TEST_FAIL", "")
	// npm interprets --prefix from its own working directory.
	const npm = `#!/bin/sh
set -eu
[ "$1" = install ] && [ "$2" = --prefix ] && [ "$3" -ef . ] || exit 1
for pkg do :; done
printf '%s\n' "$pkg" >> "$PI_TEST_LOG"
dir=node_modules/@earendil-works/pi-coding-agent
mkdir -p "$dir" node_modules/.bin
printf '{"name":"@earendil-works/pi-coding-agent","version":"%s"}' "${pkg##*@}" > "$dir/package.json"
[ "$PI_TEST_FAIL" != incomplete ] || exit 0
touch node_modules/.bin/pi
chmod +x node_modules/.bin/pi
`
	require.NoError(t, os.WriteFile(filepath.Join(tools, "npm"), []byte(npm), 0o700))
	return log
}

func TestResolvePiReplacesCorruptCacheOnlyAfterAUsableInstall(t *testing.T) {
	home := t.TempDir()
	log := setupPiCache(t, home)
	root := filepath.Join(home, "fibe", "pi", nodePlatformArch())
	target := filepath.Join(root, fixtureVersion)
	require.NoError(t, os.MkdirAll(target, 0o700))
	old := filepath.Join(target, "incomplete")
	require.NoError(t, os.WriteFile(old, []byte("old"), 0o600))
	t.Setenv("PI_TEST_FAIL", "incomplete")
	_, err := ResolvePi(t.Context())
	require.Error(t, err)
	require.FileExists(t, old)

	// Retry immediately after failure. The completed task must no longer own
	// this version and an incomplete target must not block publication.
	t.Setenv("PI_TEST_FAIL", "")
	bin, err := ResolvePi(t.Context())
	require.NoError(t, err)
	require.Equal(t, filepath.Join(target, "node_modules", ".bin", "pi"), bin)
	require.NoFileExists(t, old)
	require.Equal(t, bin, installedPi(target, fixtureVersion))
	again, err := ResolvePi(t.Context())
	require.NoError(t, err)
	require.Equal(t, bin, again)
	calls, err := os.ReadFile(log)
	require.NoError(t, err)
	require.Equal(t, []string{piPackageName + "@" + fixtureVersion, piPackageName + "@" + fixtureVersion}, strings.Fields(string(calls)))
	entries, err := os.ReadDir(root)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, fixtureVersion, entries[0].Name())
}

func TestResolvePiRelativeCacheUsesTheOriginalDirectory(t *testing.T) {
	t.Chdir(t.TempDir())
	cwd, err := os.Getwd()
	require.NoError(t, err)
	setupPiCache(t, "cache")
	bin, err := ResolvePi(t.Context())
	require.NoError(t, err)
	require.Equal(t, filepath.Join(cwd, "cache", "fibe", "pi", nodePlatformArch(), fixtureVersion, "node_modules", ".bin", "pi"), bin)
	require.FileExists(t, bin)
	t.Chdir(t.TempDir())
	require.FileExists(t, bin)
}

func TestResolvePiConcurrentPublisherKeepsValidTarget(t *testing.T) {
	home := t.TempDir()
	setupPiCache(t, home)
	first, err := ResolvePi(t.Context())
	require.NoError(t, err)
	info, err := os.Stat(first)
	require.NoError(t, err)
	// A second process may already be staging the same exact version.
	root := filepath.Join(home, "fibe", "pi", nodePlatformArch())
	second, err := installPi(root, filepath.Join(root, fixtureVersion), fixtureVersion)
	require.NoError(t, err)
	require.Equal(t, first, second)
	after, err := os.Stat(second)
	require.NoError(t, err)
	require.True(t, os.SameFile(info, after))
}
