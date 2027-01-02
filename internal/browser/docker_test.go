package browser

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBrowserImageCoversAgentPlatforms(t *testing.T) {
	// Preserve the registry bytes from docker buildx imagetools inspect --raw.
	// Pinning a child manifest instead would break the other Host architecture.
	raw, err := os.ReadFile("testdata/chromium-index.json")
	require.NoError(t, err)
	require.Equal(t, fmt.Sprintf("lscr.io/linuxserver/chromium@sha256:%x", sha256.Sum256(raw)), image)
	var index struct {
		Manifests []struct {
			Platform struct{ OS, Architecture string }
		}
	}
	require.NoError(t, json.Unmarshal(raw, &index))
	var platforms []string
	for _, entry := range index.Manifests {
		platforms = append(platforms, entry.Platform.OS+"/"+entry.Platform.Architecture)
	}
	require.Contains(t, platforms, "linux/amd64")
	require.Contains(t, platforms, "linux/arm64")
}

func stubBrowserDocker(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "docker"), []byte(`#!/bin/sh
case "$*" in
  "wait current")
    case "$BROWSER_TEST_STATE" in
      crashed) echo 255 ;;
      stopped) echo 0 ;;
      *) exit 1 ;;
    esac ;;
  "ps -q --no-trunc --filter id=current")
    case "$BROWSER_TEST_STATE" in
      removed) exit 0 ;;
      running) echo current ;;
      *) exit 1 ;;
    esac ;;
  *) exit 2 ;;
esac
`), 0700))
	t.Setenv("PATH", dir)
}

func TestBrowserExitNeedsConfirmation(t *testing.T) {
	stubBrowserDocker(t)
	i := &instance{id: "current"}
	for _, state := range []string{"crashed", "stopped", "removed", "running", "unavailable"} {
		t.Run(state, func(t *testing.T) {
			t.Setenv("BROWSER_TEST_STATE", state)
			require.Equal(t, state != "running" && state != "unavailable", i.exited(t.Context()))
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.False(t, i.exited(ctx))
}

func TestBrowserExitDuringStartupCanRetry(t *testing.T) {
	stubBrowserDocker(t)
	t.Setenv("BROWSER_TEST_STATE", "removed")
	m := testManager(t)
	start := m.start
	m.start = func(ctx context.Context) (*instance, error) {
		i := &instance{id: "current", cdp: &http.Transport{DialContext: socketDial(m.opts.dir(), "missing")}}
		return nil, i.waitReady(ctx)
	}
	_, err := m.open("a", m.State("a").Revision, "")
	require.NoError(t, err)
	failed := phase(t, m, "error")
	require.Equal(t, errBrowserExited.Error(), failed.Error)
	require.False(t, failed.RetryStop)
	m.start = start
	_, err = m.open("a", failed.Revision, "")
	require.NoError(t, err)
	require.Empty(t, phase(t, m, "human").Error)
}
