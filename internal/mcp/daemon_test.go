package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func writeFakeScript(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o755))
}

func makeFibeMCPConfigJSON(t *testing.T, command string, args []string, env map[string]string) string {
	t.Helper()
	entry := map[string]any{
		"command": command,
		"args":    args,
	}
	if env != nil {
		entry["env"] = env
	}
	b, err := json.Marshal(map[string]any{
		"mcpServers": map[string]any{
			"fibe": entry,
			"playwright": map[string]any{
				"command": "playwright-mcp",
				"args":    []string{"--no-sandbox"},
			},
		},
	})
	require.NoError(t, err)
	return string(b)
}

func TestExtractStdioFibeMCPEntry(t *testing.T) {
	t.Parallel()

	valid := ExtractStdioFibeMCPEntry(`{
		"mcpServers": {
			"fibe": {
				"command": "/usr/local/bin/fibe",
				"args": ["mcp", "serve", "--tools", "agent", "--yolo"],
				"env": {"FIBE_API_KEY": "k", "FIBE_DOMAIN": "https://fibe.test"}
			}
		}
	}`)
	require.NotNil(t, valid)
	require.Equal(t, "/usr/local/bin/fibe", valid.Command)
	require.Equal(t, []string{"mcp", "serve", "--tools", "agent", "--yolo"}, valid.Args)

	// Already URL-backed -> nil.
	require.Nil(t, ExtractStdioFibeMCPEntry(`{"mcpServers":{"fibe":{"serverUrl":"http://127.0.0.1:9999/mcp"}}}`))
	// Wrong server name -> nil.
	require.Nil(t, ExtractStdioFibeMCPEntry(`{"mcpServers":{"other":{"command":"fibe","args":["mcp","serve"]}}}`))
	// Not mcp serve -> nil.
	require.Nil(t, ExtractStdioFibeMCPEntry(`{"mcpServers":{"fibe":{"command":"fibe","args":["status"]}}}`))
	// Invalid JSON -> nil.
	require.Nil(t, ExtractStdioFibeMCPEntry(`{not-json`))
	// Empty -> nil.
	require.Nil(t, ExtractStdioFibeMCPEntry(""))
}

func TestBuildStreamableHTTPDaemonArgs(t *testing.T) {
	t.Parallel()

	got := BuildStreamableHTTPDaemonArgs(
		[]string{"mcp", "serve", "--tools", "agent", "--yolo", "--http", ":8080", "--http=127.0.0.1:9", "--streamable", "--allow-local-access"},
		"127.0.0.1:0",
	)
	require.Equal(t, []string{
		"mcp", "serve", "--tools", "agent", "--yolo",
		"--http", "127.0.0.1:0", "--streamable", "--allow-local-access",
	}, got)
}

func TestRewriteMCPConfigJSON(t *testing.T) {
	t.Parallel()

	raw := makeFibeMCPConfigJSON(t, "/usr/local/bin/fibe", []string{"mcp", "serve", "--tools", "agent"}, map[string]string{"FIBE_API_KEY": "k"})
	rewritten, changed := RewriteMCPConfigJSON(raw, "http://127.0.0.1:43210/mcp")
	require.True(t, changed)

	var parsed map[string]any
	require.NoError(t, json.Unmarshal([]byte(rewritten), &parsed))
	servers := parsed["mcpServers"].(map[string]any)
	require.Equal(t, map[string]any{
		"serverUrl": "http://127.0.0.1:43210/mcp",
		"type":      "http",
	}, servers["fibe"])
	// Other servers preserved intact.
	require.NotNil(t, servers["playwright"])

	// Empty daemonURL or already HTTP -> unchanged.
	same, ok := RewriteMCPConfigJSON(raw, "")
	require.False(t, ok)
	require.Equal(t, raw, same)
	same2, ok2 := RewriteMCPConfigJSON(rewritten, "http://127.0.0.1:43210/mcp")
	require.False(t, ok2)
	require.Equal(t, rewritten, same2)
}

func TestFibeMCPDaemonService_LifecycleAndStop(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	fakeFibe := filepath.Join(tmp, "bin", "fibe")
	argsLog := filepath.Join(tmp, "args.txt")
	envLog := filepath.Join(tmp, "env.txt")

	writeFakeScript(t, fakeFibe, fmt.Sprintf(`#!/bin/sh
echo "$@" > %q
printf "ALLOW=%%s\nKEY=%%s\nPATH=%%s\n" "$FIBE_MCP_ALLOW_LOCAL_ACCESS" "$FIBE_API_KEY" "$PATH" > %q
echo "fibe-mcp listening on http://127.0.0.1:43210/mcp" >&2
sleep 30
`, argsLog, envLog))

	rawCfg := makeFibeMCPConfigJSON(t, fakeFibe, []string{"mcp", "serve", "--tools", "agent", "--yolo"}, map[string]string{
		"FIBE_API_KEY": "pk_test",
	})

	var mu sync.Mutex
	var overrides []*MCPServerEntry
	daemon := NewFibeMCPDaemonService(DaemonConfig{
		StartupTimeout: 3 * time.Second,
		DataDir:        tmp,
		MCPConfigJSON:  rawCfg,
		OnOverrideChange: func(ov *MCPServerEntry) {
			mu.Lock()
			overrides = append(overrides, ov)
			mu.Unlock()
		},
	})
	defer daemon.Stop()

	// Concurrent EnsureStarted calls share one spawn.
	var wg sync.WaitGroup
	urls := make([]string, 3)
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			u, err := daemon.EnsureStarted(context.Background(), EnsureStartedOptions{Force: true})
			require.NoError(t, err)
			urls[idx] = u
		}(i)
	}
	wg.Wait()

	for _, u := range urls {
		require.Equal(t, "http://127.0.0.1:43210/mcp", u)
	}
	require.Equal(t, "http://127.0.0.1:43210/mcp", daemon.URL())
	require.Equal(t, 43210, daemon.Port())
	require.Equal(t, &MCPServerEntry{ServerURL: "http://127.0.0.1:43210/mcp", Type: "http"}, daemon.Override())

	argsBytes, err := os.ReadFile(argsLog)
	require.NoError(t, err)
	require.Contains(t, string(argsBytes), "--http 127.0.0.1:0 --streamable --allow-local-access")

	envBytes, err := os.ReadFile(envLog)
	require.NoError(t, err)
	require.Contains(t, string(envBytes), "ALLOW=1")
	require.Contains(t, string(envBytes), "KEY=pk_test")
	require.Contains(t, string(envBytes), tmp+"/.fibe/bin")

	rewritten, changed := daemon.RewriteConfig(rawCfg)
	require.True(t, changed)
	require.Contains(t, rewritten, `"serverUrl":"http://127.0.0.1:43210/mcp"`)

	daemon.Stop()
	require.Equal(t, "", daemon.URL())
	require.Nil(t, daemon.Override())
	_, changedAfterStop := daemon.RewriteConfig(rawCfg)
	require.False(t, changedAfterStop)

	mu.Lock()
	require.Len(t, overrides, 2)
	require.Equal(t, "http://127.0.0.1:43210/mcp", overrides[0].ServerURL)
	require.Nil(t, overrides[1])
	mu.Unlock()
}

func TestFibeMCPDaemonService_EarlyExitAndTimeoutFallback(t *testing.T) {
	t.Parallel()

	t.Run("exits before listening falls back to stdio", func(t *testing.T) {
		tmp := t.TempDir()
		fakeFibe := filepath.Join(tmp, "fibe")
		writeFakeScript(t, fakeFibe, "#!/bin/sh\nexit 1\n")

		daemon := NewFibeMCPDaemonService(DaemonConfig{
			StartupTimeout: 2 * time.Second,
			MCPConfigJSON:  makeFibeMCPConfigJSON(t, fakeFibe, []string{"mcp", "serve"}, nil),
		})
		defer daemon.Stop()

		url, err := daemon.EnsureStarted(context.Background(), EnsureStartedOptions{Force: true})
		require.NoError(t, err)
		require.Equal(t, "", url)
		require.Equal(t, "", daemon.URL())
		require.Nil(t, daemon.Override())
	})

	t.Run("startup timeout kills child and falls back to stdio", func(t *testing.T) {
		tmp := t.TempDir()
		fakeFibe := filepath.Join(tmp, "fibe")
		writeFakeScript(t, fakeFibe, "#!/bin/sh\nsleep 30\n")

		daemon := NewFibeMCPDaemonService(DaemonConfig{
			StartupTimeout: 100 * time.Millisecond,
			MCPConfigJSON:  makeFibeMCPConfigJSON(t, fakeFibe, []string{"mcp", "serve"}, nil),
		})
		defer daemon.Stop()

		url, err := daemon.EnsureStarted(context.Background(), EnsureStartedOptions{Force: true})
		require.NoError(t, err)
		require.Equal(t, "", url)
		require.Equal(t, "", daemon.URL())
	})
}

func TestFibeMCPDaemonService_OptOutEnv(t *testing.T) {
	t.Setenv("FIBE_MCP_HTTP_DAEMON", "false")
	tmp := t.TempDir()
	fakeFibe := filepath.Join(tmp, "fibe")
	writeFakeScript(t, fakeFibe, "#!/bin/sh\necho 'fibe-mcp listening on http://127.0.0.1:41111/mcp' >&2\nsleep 30\n")

	daemon := NewFibeMCPDaemonService(DaemonConfig{
		StartupTimeout: 2 * time.Second,
		MCPConfigJSON:  makeFibeMCPConfigJSON(t, fakeFibe, []string{"mcp", "serve"}, nil),
	})
	defer daemon.Stop()

	url, err := daemon.EnsureStarted(context.Background())
	require.NoError(t, err)
	require.Equal(t, "", url)
}

func TestFibeMCPDaemonService_CrashRecoveryAndPortFallback(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	fakeFibe := filepath.Join(tmp, "fibe")
	counterFile := filepath.Join(tmp, "runs.txt")
	addrLog := filepath.Join(tmp, "addrs.txt")

	// Run 1: announces port 43221 then exits quickly (crash).
	// Run 2 (preferred 127.0.0.1:43221): simulates port-in-use by exiting 1 immediately.
	// Run 3 (fallback 127.0.0.1:0): announces new port 43222 and stays alive.
	writeFakeScript(t, fakeFibe, fmt.Sprintf(`#!/bin/sh
echo "$@" >> %q
count=0
if [ -f %q ]; then
  count=$(cat %q)
fi
count=$((count + 1))
echo "$count" > %q
if [ "$count" -eq 1 ]; then
  echo "fibe-mcp listening on http://127.0.0.1:43221/mcp" >&2
  sleep 0.05
  exit 1
fi
if [ "$count" -eq 2 ]; then
  exit 1
fi
echo "fibe-mcp listening on http://127.0.0.1:43222/mcp" >&2
sleep 30
`, addrLog, counterFile, counterFile, counterFile))

	var rewrites atomic.Int32
	daemon := NewFibeMCPDaemonService(DaemonConfig{
		StartupTimeout:         2 * time.Second,
		RestartDelay:           30 * time.Millisecond,
		MaxRestartDelay:        120 * time.Millisecond,
		MaxConsecutiveRestarts: 5,
		MCPConfigJSON:          makeFibeMCPConfigJSON(t, fakeFibe, []string{"mcp", "serve"}, nil),
		OnRewriteConfigs: func() {
			rewrites.Add(1)
		},
	})
	defer daemon.Stop()

	url, err := daemon.EnsureStarted(context.Background(), EnsureStartedOptions{Force: true})
	require.NoError(t, err)
	require.Equal(t, "http://127.0.0.1:43221/mcp", url)

	// Wait for supervisor to recover onto new port 43222 and trigger config rewrite.
	require.Eventually(t, func() bool {
		return daemon.URL() == "http://127.0.0.1:43222/mcp" && rewrites.Load() >= 1
	}, 3*time.Second, 20*time.Millisecond)

	addrs, err := os.ReadFile(addrLog)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(addrs)), "\n")
	require.GreaterOrEqual(t, len(lines), 3)
	require.Contains(t, lines[0], "--http 127.0.0.1:0")
	require.Contains(t, lines[1], "--http 127.0.0.1:43221")
	require.Contains(t, lines[2], "--http 127.0.0.1:0")
}

func TestFibeMCPDaemonService_MaxRestartsRevertsToStdio(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	fakeFibe := filepath.Join(tmp, "fibe")
	runsFile := filepath.Join(tmp, "runs.txt")

	// Crash-loops right after printing listening line.
	writeFakeScript(t, fakeFibe, fmt.Sprintf(`#!/bin/sh
echo "run" >> %q
echo "fibe-mcp listening on http://127.0.0.1:43299/mcp" >&2
exit 1
`, runsFile))

	var rewrites atomic.Int32
	daemon := NewFibeMCPDaemonService(DaemonConfig{
		StartupTimeout:         2 * time.Second,
		RestartDelay:           15 * time.Millisecond,
		MaxRestartDelay:        60 * time.Millisecond,
		MaxConsecutiveRestarts: 2,
		StabilityWindow:        10 * time.Second,
		MCPConfigJSON:          makeFibeMCPConfigJSON(t, fakeFibe, []string{"mcp", "serve"}, nil),
		OnRewriteConfigs: func() {
			rewrites.Add(1)
		},
	})
	defer daemon.Stop()

	url, err := daemon.EnsureStarted(context.Background(), EnsureStartedOptions{Force: true})
	require.NoError(t, err)
	require.Equal(t, "http://127.0.0.1:43299/mcp", url)

	// After initial start + 2 restarts (3 total runs), the 3rd crash exceeds MaxConsecutiveRestarts=2 and reverts to stdio.
	require.Eventually(t, func() bool {
		return daemon.URL() == "" && rewrites.Load() >= 1
	}, 3*time.Second, 20*time.Millisecond)

	rawRuns, err := os.ReadFile(runsFile)
	require.NoError(t, err)
	require.Len(t, strings.Split(strings.TrimSpace(string(rawRuns)), "\n"), 3)
}

func TestFibeMCPDaemonService_HealthProbeAndAutoRestart(t *testing.T) {
	t.Parallel()

	var failNextProbes atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failNextProbes.Load() > 0 {
			failNextProbes.Add(-1)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
	}))
	defer ts.Close()

	mcpURL := ts.URL + "/mcp"
	tmp := t.TempDir()
	fakeFibe := filepath.Join(tmp, "fibe")
	runsFile := filepath.Join(tmp, "runs.txt")

	writeFakeScript(t, fakeFibe, fmt.Sprintf(`#!/bin/sh
echo "run" >> %q
echo "fibe-mcp listening on %s" >&2
sleep 30
`, runsFile, mcpURL))

	daemon := NewFibeMCPDaemonService(DaemonConfig{
		StartupTimeout:      2 * time.Second,
		RestartDelay:        20 * time.Millisecond,
		HealthCheckInterval: 30 * time.Millisecond,
		HealthCheckTimeout:  500 * time.Millisecond,
		RequireHTTPProbe:    true,
		MCPConfigJSON:       makeFibeMCPConfigJSON(t, fakeFibe, []string{"mcp", "serve"}, nil),
	})
	defer daemon.Stop()

	url, err := daemon.EnsureStarted(context.Background(), EnsureStartedOptions{Force: true})
	require.NoError(t, err)
	require.Equal(t, mcpURL, url)
	require.NoError(t, daemon.ProbeHealth(context.Background()))

	// Fail the explicit ProbeHealth call plus the next periodic health check, then recover cleanly.
	failNextProbes.Store(2)
	require.Error(t, daemon.ProbeHealth(context.Background()))

	require.Eventually(t, func() bool {
		b, err := os.ReadFile(runsFile)
		if err != nil {
			return false
		}
		return len(strings.Split(strings.TrimSpace(string(b)), "\n")) >= 2 && daemon.ProbeHealth(context.Background()) == nil
	}, 3*time.Second, 20*time.Millisecond)
}

func TestRewriteMCPConfigPreservesExactNumbers(t *testing.T) {
	const raw = `{"revision":9007199254740993,"mcpServers":{"fibe":{"command":"fibe","args":["mcp","serve"]},"other":{"settings":{"id":9007199254740995}}}}`
	updated, changed := RewriteMCPConfigJSON(raw, "http://127.0.0.1:1234/mcp")
	require.True(t, changed)
	require.Contains(t, updated, `"revision":9007199254740993`)
	require.Contains(t, updated, `"id":9007199254740995`)
	again, changed := RewriteMCPConfigJSON(updated, "http://127.0.0.1:1235/mcp")
	require.False(t, changed)
	require.Equal(t, updated, again)
}

func TestDaemonSharedStartupOutlivesFirstWaiter(t *testing.T) {
	dir := t.TempDir()
	fake := filepath.Join(dir, "fibe")
	ready, release := filepath.Join(dir, "started"), filepath.Join(dir, "release")
	writeFakeScript(t, fake, fmt.Sprintf(`#!/bin/sh
echo ready > %q
while [ ! -f %q ]; do sleep 0.02; done
echo "fibe-mcp listening on http://127.0.0.1:43210/mcp" >&2
sleep 30
`, ready, release))
	daemon := NewFibeMCPDaemonService(DaemonConfig{StartupTimeout: 5 * time.Second, MCPConfigJSON: makeFibeMCPConfigJSON(t, fake, []string{"mcp", "serve"}, nil)})
	defer daemon.Stop()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	opts := EnsureStartedOptions{Force: true}
	go func() { _, err := daemon.EnsureStarted(ctx, opts); done <- err }()
	require.Eventually(t, func() bool { _, err := os.Stat(ready); return err == nil }, 3*time.Second, 10*time.Millisecond)
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("canceled caller did not return")
	}
	daemon.mu.Lock()
	starting := daemon.startDone != nil
	daemon.mu.Unlock()
	require.True(t, starting)
	require.NoError(t, os.WriteFile(release, nil, 0600))
	url, err := daemon.EnsureStarted(t.Context(), opts)
	require.NoError(t, err)
	require.Equal(t, "http://127.0.0.1:43210/mcp", url)
}
