package github

import (
	"context"
	"encoding/json"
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

type staticGitConfig struct {
	apiURL string
	apiKey string
	owner  map[string]string
}

func (c staticGitConfig) GetFibeApiUrl() string                       { return c.apiURL }
func (c staticGitConfig) GetFibeApiKey() string                       { return c.apiKey }
func (c staticGitConfig) GetFibeOwnerProofHeaders() map[string]string { return c.owner }

type stubRepoProvider struct {
	mu    sync.Mutex
	repos []PlaygroundRepo
	err   error
}

func (p *stubRepoProvider) set(repos []PlaygroundRepo, err error) {
	p.mu.Lock()
	p.repos = repos
	p.err = err
	p.mu.Unlock()
}

func (p *stubRepoProvider) GetRepos(_ context.Context) ([]PlaygroundRepo, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.repos, p.err
}

func readMcpGithubToken(t *testing.T) string {
	t.Helper()
	raw := os.Getenv("MCP_CONFIG_JSON")
	require.NotEmpty(t, raw)
	var cfg map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &cfg))
	servers := cfg["mcpServers"].(map[string]any)
	gh := servers["github"].(map[string]any)
	env := gh["env"].(map[string]any)
	return env["GITHUB_PERSONAL_ACCESS_TOKEN"].(string)
}

func TestSingleInstallationRefreshFailureExpiryAndCoalescing(t *testing.T) {
	t.Setenv("FIBE_GITHUB_CONNECTION_IDS", "")
	t.Setenv("FIBE_GITHUB_CONNECTION_ID", "42")
	t.Setenv("FIBE_GITHUB_CONNECTION_OWNER", "")
	t.Setenv("MCP_CONFIG_JSON", "")
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")

	var status atomic.Int32
	status.Store(http.StatusOK)
	var tokenVal atomic.Value
	tokenVal.Store("ghs_fresh_token")
	var expiresIn atomic.Int64
	expiresIn.Store(900)
	var calls atomic.Int32
	var lastPath atomic.Value
	var lastOwnerHeader atomic.Value

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		lastPath.Store(r.URL.Path)
		lastOwnerHeader.Store(r.Header.Get("X-Fibe-Expected-Owner-ID"))
		st := int(status.Load())
		w.WriteHeader(st)
		if st == http.StatusOK {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":      tokenVal.Load().(string),
				"expires_in": expiresIn.Load(),
			})
		}
	}))
	defer srv.Close()

	var clockMu sync.Mutex
	now := time.Date(2026, 12, 20, 18, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}

	var mcpWrites atomic.Int32
	var kills atomic.Int32
	svc := NewService(staticGitConfig{
		apiURL: srv.URL,
		apiKey: "fibe_test123",
		owner:  map[string]string{"X-Fibe-Expected-Owner-ID": "99"},
	}, Options{
		WriteMCPConfig: func() { mcpWrites.Add(1) },
		KillGithubMCP:  func() { kills.Add(1) },
		Now:            getNow,
	})
	defer svc.Close()

	// Init does not kill MCP server, schedules 900s - 300s = 600s.
	svc.Init(context.Background())
	require.Equal(t, "/api/installations/42/token", lastPath.Load())
	require.Equal(t, "99", lastOwnerHeader.Load())
	require.Equal(t, "ghs_fresh_token", readMcpGithubToken(t))
	require.Equal(t, 600*time.Second, svc.NextRefreshDelay())
	require.Equal(t, int32(0), kills.Load())

	// Subsequent refresh restarts MCP server.
	tokenVal.Store("ghs_second_token")
	require.Equal(t, "ghs_second_token", svc.RefreshToken(context.Background()))
	require.Equal(t, "ghs_second_token", readMcpGithubToken(t))
	require.Equal(t, int32(1), kills.Load())

	// Team owner routes to team_git_installations.
	t.Setenv("FIBE_GITHUB_CONNECTION_OWNER", "Team")
	require.Equal(t, "ghs_second_token", svc.RefreshToken(context.Background()))
	require.Equal(t, "/api/team_git_installations/42/token", lastPath.Load())

	// 503 preserves unexpired token without killing MCP.
	killsBefore := kills.Load()
	status.Store(http.StatusServiceUnavailable)
	require.Equal(t, "", svc.RefreshToken(context.Background()))
	require.Equal(t, "ghs_second_token", readMcpGithubToken(t))
	require.Equal(t, killsBefore, kills.Load())

	// 401/403/404 clears token immediately and kills MCP.
	status.Store(http.StatusForbidden)
	require.Equal(t, "", svc.RefreshToken(context.Background()))
	require.Equal(t, "", readMcpGithubToken(t))
	require.Equal(t, killsBefore+1, kills.Load())

	// Invalid owner marker clears without contacting endpoint.
	callsBefore := calls.Load()
	t.Setenv("FIBE_GITHUB_CONNECTION_OWNER", "another-team")
	require.Equal(t, "", svc.RefreshToken(context.Background()))
	require.Equal(t, callsBefore, calls.Load())
	require.Equal(t, "", readMcpGithubToken(t))

	// Expired token cleared on transient 503 once now >= expiresAt.
	t.Setenv("FIBE_GITHUB_CONNECTION_OWNER", "")
	status.Store(http.StatusOK)
	tokenVal.Store("ghs_temp")
	require.Equal(t, "ghs_temp", svc.RefreshToken(context.Background()))
	clockMu.Lock()
	now = now.Add(2 * time.Hour)
	clockMu.Unlock()
	status.Store(http.StatusServiceUnavailable)
	require.Equal(t, "", svc.RefreshToken(context.Background()))
	require.Equal(t, "", readMcpGithubToken(t))
}

func TestMultiInstallationModePrimaryPromotionAndPlaygroundMCPSelection(t *testing.T) {
	// Snapshot and restore GIT_CONFIG_*, PATH, GH_TOKEN, FIBE_GH_WRAPPER_DIR.
	origPath := os.Getenv("PATH")
	origGitCount := os.Getenv("GIT_CONFIG_COUNT")
	t.Cleanup(func() {
		_ = os.Setenv("PATH", origPath)
		_ = os.Unsetenv("GH_TOKEN")
		_ = os.Unsetenv(GHWrapperDirEnv)
		if origGitCount == "" {
			_ = os.Unsetenv("GIT_CONFIG_COUNT")
		} else {
			_ = os.Setenv("GIT_CONFIG_COUNT", origGitCount)
		}
		for _, kv := range os.Environ() {
			if strings.HasPrefix(kv, "GIT_CONFIG_KEY_") || strings.HasPrefix(kv, "GIT_CONFIG_VALUE_") {
				k := kv[:strings.IndexByte(kv, '=')]
				_ = os.Unsetenv(k)
			}
		}
	})
	_ = os.Unsetenv("GH_TOKEN")
	_ = os.Unsetenv("GITHUB_TOKEN")
	_ = os.Unsetenv("GIT_CONFIG_COUNT")
	_ = os.Unsetenv(GHWrapperDirEnv)

	root := t.TempDir()
	fakeBin := filepath.Join(root, "fakebin")
	require.NoError(t, os.MkdirAll(fakeBin, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(fakeBin, "gh"), []byte("#!/bin/sh\necho \"$GH_TOKEN\"\n"), 0o755))
	_ = os.Setenv("PATH", fakeBin+":"+origPath)

	t.Setenv("FIBE_GITHUB_CONNECTION_ID", "7")
	t.Setenv("FIBE_GITHUB_CONNECTION_IDS", "7, 9, -3, 7")
	t.Setenv("FIBE_GITHUB_CONNECTION_OWNER", "Team")
	t.Setenv("MCP_CONFIG_JSON", "")

	var mu sync.Mutex
	replies := map[string]func(http.ResponseWriter){
		"7": func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "ghs_seven", "expires_in": 900, "account": "VibrezUniverse"})
		},
		"9": func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "ghs_nine", "expires_in": 3000, "account": "Project-VU"})
		},
		"-3": func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusServiceUnavailable)
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		// api/team_git_installations/<id>/token
		id := parts[len(parts)-2]
		mu.Lock()
		fn := replies[id]
		mu.Unlock()
		if fn == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		fn(w)
	}))
	defer srv.Close()

	repos := &stubRepoProvider{}
	var kills atomic.Int32
	svc := NewService(staticGitConfig{apiURL: srv.URL, apiKey: "key"}, Options{
		Playgrounds:   repos,
		KillGithubMCP: func() { kills.Add(1) },
		StoreRootDir:  root,
	})
	defer svc.Close()

	svc.Init(context.Background())

	// Primary is installation 7; GH_TOKEN and MCP token get ghs_seven; delays match 600s, 2700s, 60s.
	require.Equal(t, "ghs_seven", os.Getenv("GH_TOKEN"))
	require.Equal(t, "ghs_seven", readMcpGithubToken(t))
	require.Equal(t, int32(0), kills.Load())
	delays := svc.InstallationNextRefreshDelays()
	require.Equal(t, 600*time.Second, delays["7"])
	require.Equal(t, 2700*time.Second, delays["9"])
	require.Equal(t, 60*time.Second, delays["-3"])
	require.NotEmpty(t, os.Getenv(GHWrapperDirEnv))
	require.True(t, strings.HasPrefix(os.Getenv("PATH"), os.Getenv(GHWrapperDirEnv)))

	// Linking a Playground repo owned by Project-VU switches MCP token to ghs_nine and restarts MCP once!
	repos.set([]PlaygroundRepo{{Repository: "project-vu/app"}}, nil)
	require.Equal(t, "ghs_seven", svc.RefreshToken(context.Background()))
	require.Equal(t, "ghs_nine", readMcpGithubToken(t))
	require.Equal(t, "ghs_seven", os.Getenv("GH_TOKEN"))
	require.Equal(t, int32(1), kills.Load())

	// Withdrawing non-MCP installation 7 promotes 9 as primary, leaves MCP running (already ghs_nine!).
	mu.Lock()
	replies["7"] = func(w http.ResponseWriter) { w.WriteHeader(http.StatusNotFound) }
	mu.Unlock()
	require.Equal(t, "ghs_nine", svc.RefreshToken(context.Background()))
	require.Equal(t, "ghs_nine", os.Getenv("GH_TOKEN"))
	require.Equal(t, "ghs_nine", readMcpGithubToken(t))
	require.Equal(t, int32(1), kills.Load())

	// Withdrawing all installations clears GH_TOKEN, MCP token, and restarts MCP.
	mu.Lock()
	replies["9"] = func(w http.ResponseWriter) { w.WriteHeader(http.StatusForbidden) }
	replies["-3"] = func(w http.ResponseWriter) { w.WriteHeader(http.StatusNotFound) }
	mu.Unlock()
	require.Equal(t, "", svc.RefreshToken(context.Background()))
	require.Equal(t, "", os.Getenv("GH_TOKEN"))
	require.Equal(t, "", readMcpGithubToken(t))
	require.Equal(t, int32(2), kills.Load())
}

func TestConcurrentInstallationsPrepareOneSharedStore(t *testing.T) {
	// No network, tokens, user configuration or real executables are needed.
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "gh"), nil, 0700))
	t.Setenv("PATH", bin)
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv(GHWrapperDirEnv, "")
	t.Setenv("GIT_CONFIG_COUNT", "0")
	for _, name := range []string{"GIT_CONFIG_KEY_0", "GIT_CONFIG_KEY_1", "GIT_CONFIG_VALUE_0", "GIT_CONFIG_VALUE_1"} {
		t.Setenv(name, "")
	}
	root := t.TempDir()
	svc := NewService(staticGitConfig{}, Options{StoreRootDir: root})
	defer svc.Close()
	start := make(chan struct{})
	var group sync.WaitGroup
	for range 16 {
		group.Go(func() { <-start; svc.prepareGitCredentials() })
	}
	close(start)
	group.Wait()
	store := svc.Store()
	require.NotNil(t, store)
	dirs, err := os.ReadDir(root)
	require.NoError(t, err)
	require.Len(t, dirs, 1)
	require.Equal(t, store.Dir(), filepath.Join(root, dirs[0].Name()))
	require.Equal(t, []string{filepath.Join(store.Dir(), "bin"), bin}, filepath.SplitList(os.Getenv("PATH")))
	require.Equal(t, "2", os.Getenv("GIT_CONFIG_COUNT"))
	svc.Close()
	svc.prepareGitCredentials()
	dirs, err = os.ReadDir(root)
	require.NoError(t, err)
	require.Empty(t, dirs)
	require.Equal(t, "2", os.Getenv("GIT_CONFIG_COUNT"))
}
