package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func newMockFibeServer(t *testing.T, edition string) (*httptest.Server, *sync.Mutex, map[string]bool) {
	t.Helper()
	var mu sync.Mutex
	state := map[string]bool{}
	synced := map[string][]map[string]any{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/ui-api/v1/bootstrap":
			http.SetCookie(w, &http.Cookie{Name: "fibe_session", Value: "sess-1"})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"csrf_token": "csrf-tok",
					"viewer":     map[string]any{"id": 11},
				},
			})

		case r.Method == http.MethodPost && r.URL.Path == "/ui-api/v1/session":
			require.Equal(t, "csrf-tok", r.Header.Get("X-CSRF-Token"))
			state["logged_in"] = true
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})

		case r.Method == http.MethodPost && r.URL.Path == "/ui-api/v1/security/sudo":
			require.Equal(t, "csrf-tok", r.Header.Get("X-CSRF-Token"))
			require.Equal(t, "Player", r.Header.Get("X-Fibe-Owner-Type"))
			require.Equal(t, "11", r.Header.Get("X-Fibe-Owner-Id"))
			state["sudo"] = true
			w.WriteHeader(http.StatusNoContent)

		case r.Method == http.MethodPost && r.URL.Path == "/ui-api/v1/api_keys":
			require.Equal(t, "community", edition)
			state["fixture_key_created"] = true
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"key":   map[string]any{"id": 501},
					"token": "owner-community-key",
				},
			})

		case r.Method == http.MethodDelete && r.URL.Path == "/ui-api/v1/api_keys/501":
			state["fixture_key_deleted"] = true
			w.WriteHeader(http.StatusNoContent)

		case r.Method == http.MethodPost && r.URL.Path == "/api/agents":
			state["agent_created"] = true
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":         901,
				"api_key_id": 701,
			})

		case r.Method == http.MethodPost && r.URL.Path == "/ui-api/v1/api_keys/701/reveal":
			require.True(t, state["sudo"])
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"token": "managed-runtime-key"},
			})

		case r.Method == http.MethodPut && (r.URL.Path == "/api/agents/901/messages" || r.URL.Path == "/api/agents/901/activity"):
			require.Equal(t, "Bearer managed-runtime-key", r.Header.Get("Authorization"))
			body, _ := io.ReadAll(r.Body)
			var env struct {
				Content string `json:"content"`
			}
			require.NoError(t, json.Unmarshal(body, &env))
			var items []map[string]any
			require.NoError(t, json.Unmarshal([]byte(env.Content), &items))
			for _, it := range items {
				it["client_id"] = it["id"]
			}
			synced[r.URL.Path] = items
			w.WriteHeader(http.StatusOK)

		case r.Method == http.MethodGet && (r.URL.Path == "/api/agents/901/messages" || r.URL.Path == "/api/agents/901/activity"):
			require.Equal(t, "Bearer managed-runtime-key", r.Header.Get("Authorization"))
			_ = json.NewEncoder(w).Encode(map[string]any{
				"content": synced[r.URL.Path],
			})

		case r.Method == http.MethodPost && r.URL.Path == "/api/artefacts":
			require.Equal(t, "enterprise", edition)
			require.Equal(t, "Bearer managed-runtime-key", r.Header.Get("Authorization"))
			state["artefact_created"] = true
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 1})

		case r.Method == http.MethodPost && r.URL.Path == "/api/agents/901/mutter":
			require.Equal(t, "enterprise", edition)
			require.Equal(t, "Bearer managed-runtime-key", r.Header.Get("Authorization"))
			state["mutter_created"] = true
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 2})

		case r.Method == http.MethodDelete && r.URL.Path == "/api/agents/901":
			state["agent_deleted"] = true
			w.WriteHeader(http.StatusNoContent)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	return srv, &mu, state
}

func TestRunDriverCommunity4Cases(t *testing.T) {
	srv, mu, state := newMockFibeServer(t, "community")
	defer srv.Close()

	dir := t.TempDir()
	credsPath := filepath.Join(dir, "agent.json")
	reportPath := filepath.Join(dir, "report.json")
	require.NoError(t, os.WriteFile(credsPath, []byte(`{"FIBE_NATIVE_EMAIL":"u@test","FIBE_NATIVE_PASSWORD":"pw"}`), 0o600))

	cases, err := runDriver(context.Background(), driverConfig{
		Edition:         "community",
		BaseURL:         srv.URL,
		CredentialsPath: credsPath,
		ReportPath:      reportPath,
		RoundtripLimit:  5 * time.Second,
		PollInterval:    20 * time.Millisecond,
		SyncDebounce:    20 * time.Millisecond,
	})
	require.NoError(t, err)
	require.Len(t, cases, 4)

	expectedNames := []string{
		"managed-key-reveal",
		"pinned-sync-service-import",
		"pinned-sync-messages-roundtrip",
		"pinned-sync-activity-roundtrip",
	}
	for i, name := range expectedNames {
		require.Equal(t, name, cases[i].Test)
		require.Equal(t, "pass", cases[i].Status)
	}

	info, err := os.Stat(reportPath)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	mu.Lock()
	require.True(t, state["fixture_key_created"])
	require.True(t, state["fixture_key_deleted"])
	require.True(t, state["agent_deleted"])
	mu.Unlock()
}

func TestRunDriverEnterprise6Cases(t *testing.T) {
	srv, mu, state := newMockFibeServer(t, "enterprise")
	defer srv.Close()

	dir := t.TempDir()
	credsPath := filepath.Join(dir, "agent.json")
	reportPath := filepath.Join(dir, "report.json")
	require.NoError(t, os.WriteFile(credsPath, []byte(`{"FIBE_NATIVE_EMAIL":"u@test","FIBE_NATIVE_PASSWORD":"pw","FIBE_API_KEY":"ent-owner-key"}`), 0o600))

	cases, err := runDriver(context.Background(), driverConfig{
		Edition:         "enterprise",
		BaseURL:         srv.URL,
		CredentialsPath: credsPath,
		ReportPath:      reportPath,
		RoundtripLimit:  5 * time.Second,
		PollInterval:    20 * time.Millisecond,
		SyncDebounce:    20 * time.Millisecond,
	})
	require.NoError(t, err)
	require.Len(t, cases, 6)

	expectedNames := []string{
		"managed-key-reveal",
		"pinned-sync-service-import",
		"pinned-sync-messages-roundtrip",
		"pinned-sync-activity-roundtrip",
		"managed-key-artefacts",
		"managed-key-mutter",
	}
	for i, name := range expectedNames {
		require.Equal(t, name, cases[i].Test)
		require.Equal(t, "pass", cases[i].Status)
	}

	mu.Lock()
	require.True(t, state["artefact_created"])
	require.True(t, state["mutter_created"])
	require.True(t, state["agent_deleted"])
	require.False(t, state["fixture_key_created"])
	mu.Unlock()
}
