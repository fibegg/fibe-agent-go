package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/fibegg/fibe-agent-go/internal/config"
	"github.com/fibegg/fibe-agent-go/internal/fibesync"
	"github.com/fibegg/fibe-agent-go/internal/types"
)

type testHarness struct {
	app        *App
	srv        *httptest.Server
	baseURL    string
	wsBaseURL  string
	dataDir    string
	playDir    string
	chatDir    string
	password   string
	authToken  string
	httpClient *http.Client
}

func newTestHarness(t *testing.T, env map[string]string, chatFiles map[string]string) *testHarness {
	t.Helper()

	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	playDir := filepath.Join(root, "playground")
	chatDir := filepath.Join(root, "chat")
	require.NoError(t, os.MkdirAll(dataDir, 0o755))
	require.NoError(t, os.MkdirAll(playDir, 0o755))
	require.NoError(t, os.MkdirAll(chatDir, 0o755))

	for rel, content := range chatFiles {
		full := filepath.Join(chatDir, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte(content), 0o644))
	}

	// Clear potentially inherited host environment variables so tests are deterministic.
	defaults := map[string]string{
		"DATA_DIR":                  dataDir,
		"PLAYGROUNDS_DIR":           playDir,
		"CHAT_DIST_DIR":             chatDir,
		"AGENT_PROVIDER":            "mock",
		"AGENT_PASSWORD":            "",
		"FIBE_SETTINGS_JSON":        "",
		"CORS_ORIGINS":              "",
		"FRAME_ANCESTORS":           "",
		"AGENT_BASE_PATH":           "",
		"WEBSOCKET_MAX_CONNECTIONS": "5",
		"DEFAULT_MODEL":             "",
		"CLAUDE_EFFORT":             "",
		"MODEL_OPTIONS":             "",
		"LOCK_CHAT_MODEL":           "",
		"SIMPLICATE":                "",
		"USER_AVATAR_URL":           "",
		"ASSISTANT_AVATAR_URL":      "",
		"FIBE_SYNC_ENABLED":         "false",
		"PROVIDER_TRAFFIC_CAPTURE":  "false",
		"FIBE_DOMAIN":               "",
		"FIBE_API_KEY":              "",
		"FIBE_AGENT_ID":             "",
		"CONVERSATION_ID":           "default",
	}
	for k, v := range defaults {
		t.Setenv(k, v)
	}
	// Populate FIBE_SETTINGS_JSON with dataDir and optional agentPassword (since ConfigService
	// reads agentPassword/dataDir from FibeSettings, matching NestJS ConfigService).
	settingsMap := map[string]any{
		"dataDir": dataDir,
	}
	if pw := env["AGENT_PASSWORD"]; pw != "" {
		settingsMap["agentPassword"] = pw
	}
	settingsJSON, err := json.Marshal(settingsMap)
	require.NoError(t, err)
	t.Setenv("FIBE_SETTINGS_JSON", string(settingsJSON))
	for k, v := range env {
		t.Setenv(k, v)
	}

	// Chdir to a clean temp dir without fibe.yml so workspace files cannot bleed in.
	origWd, err := os.Getwd()
	require.NoError(t, err)
	cleanCwd := filepath.Join(root, "cwd")
	require.NoError(t, os.MkdirAll(cleanCwd, 0o755))
	require.NoError(t, os.Chdir(cleanCwd))
	t.Cleanup(func() { _ = os.Chdir(origWd) })

	require.NoError(t, config.ApplyFibeSettings())
	cfg, err := config.NewConfigService()
	require.NoError(t, err)

	app, err := NewApp(Options{
		Config:             cfg,
		ChatDistDir:        chatDir,
		SkipWriteMCPConfig: true,
		DisableWatchers:    true,
	})
	require.NoError(t, err)
	require.NoError(t, app.Init(context.Background()))

	srv := httptest.NewServer(app.Handler())
	t.Cleanup(func() {
		srv.Close()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = app.Shutdown(shutCtx)
	})

	h := &testHarness{
		app:        app,
		srv:        srv,
		baseURL:    srv.URL,
		wsBaseURL:  "ws" + strings.TrimPrefix(srv.URL, "http"),
		dataDir:    dataDir,
		playDir:    playDir,
		chatDir:    chatDir,
		password:   env["AGENT_PASSWORD"],
		httpClient: srv.Client(),
	}

	if h.password != "" {
		res := h.doJSON(t, http.MethodPost, "/api/auth/login", map[string]string{"password": h.password}, "")
		require.Equal(t, http.StatusCreated, res.StatusCode)
		var body struct {
			Success bool   `json:"success"`
			Token   string `json:"token"`
		}
		require.NoError(t, json.NewDecoder(res.Body).Decode(&body))
		_ = res.Body.Close()
		require.True(t, body.Success)
		require.NotEmpty(t, body.Token)
		h.authToken = body.Token
	}

	return h
}

func (h *testHarness) doJSON(t *testing.T, method, path string, payload any, token string) *http.Response {
	t.Helper()
	var bodyReader io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		require.NoError(t, err)
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, h.baseURL+path, bodyReader)
	require.NoError(t, err)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := h.httpClient.Do(req)
	require.NoError(t, err)
	return res
}

func readJSONBody(t *testing.T, res *http.Response, out any) {
	t.Helper()
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(b, out), "raw body: %s", string(b))
}

func TestHealthSecurityHeadersCORSAndURLValidation(t *testing.T) {
	h := newTestHarness(t, map[string]string{
		"CORS_ORIGINS":    "http://app.example.test:3000",
		"FRAME_ANCESTORS": "'self',http://app.example.test:3000",
	}, nil)

	// Health with allowed CORS origin + http frame ancestor (HSTS omitted).
	req, err := http.NewRequest(http.MethodGet, h.baseURL+"/api/health", nil)
	require.NoError(t, err)
	req.Header.Set("Origin", "http://app.example.test:3000")
	res, err := h.httpClient.Do(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, res.StatusCode)
	require.Equal(t, "nosniff", res.Header.Get("X-Content-Type-Options"))
	require.Equal(t, "http://app.example.test:3000", res.Header.Get("Access-Control-Allow-Origin"))
	require.Equal(t, "true", res.Header.Get("Access-Control-Allow-Credentials"))
	require.Contains(t, res.Header.Get("Content-Security-Policy"), "frame-ancestors 'self' http://app.example.test:3000")
	require.Empty(t, res.Header.Get("Strict-Transport-Security"), "HSTS must be omitted with http:// frame ancestor")

	var health map[string]string
	readJSONBody(t, res, &health)
	require.Equal(t, "ok", health["status"])

	// Preflight OPTIONS for allowed origin.
	preReq, err := http.NewRequest(http.MethodOptions, h.baseURL+"/api/conversations", nil)
	require.NoError(t, err)
	preReq.Header.Set("Origin", "http://app.example.test:3000")
	preReq.Header.Set("Access-Control-Request-Method", "POST")
	preRes, err := h.httpClient.Do(preReq)
	require.NoError(t, err)
	_ = preRes.Body.Close()
	require.Equal(t, http.StatusNoContent, preRes.StatusCode)
	require.Equal(t, "http://app.example.test:3000", preRes.Header.Get("Access-Control-Allow-Origin"))

	// Disallowed origin does not receive ACAO.
	badOriginReq, err := http.NewRequest(http.MethodGet, h.baseURL+"/api/health", nil)
	require.NoError(t, err)
	badOriginReq.Header.Set("Origin", "https://evil.example")
	badOriginRes, err := h.httpClient.Do(badOriginReq)
	require.NoError(t, err)
	_ = badOriginRes.Body.Close()
	require.Empty(t, badOriginRes.Header.Get("Access-Control-Allow-Origin"))

	// Malformed percent encoding -> 400 Invalid URL (via handler directly, since net/http's
	// HTTP/1.1 parser also rejects malformed request-targets with 400 before invoking handlers).
	malReq := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	malReq.RequestURI = "/api/%zz"
	malRR := httptest.NewRecorder()
	h.app.Handler().ServeHTTP(malRR, malReq)
	require.Equal(t, http.StatusBadRequest, malRR.Code)
	var urlErr map[string]any
	require.NoError(t, json.Unmarshal(malRR.Body.Bytes(), &urlErr))
	require.Equal(t, "Invalid URL", urlErr["message"])

	// Overlength requestId (>128 chars) -> 400 Invalid requestId.
	longReqID := strings.Repeat("a", 129)
	res = h.doJSON(t, http.MethodGet, "/api/conversations/default/requests/"+longReqID, nil, "")
	require.Equal(t, http.StatusBadRequest, res.StatusCode)
	var reqIDErr map[string]any
	readJSONBody(t, res, &reqIDErr)
	require.Equal(t, "Invalid requestId", reqIDErr["message"])

	// Overlength API path segment (>512 chars) -> 414.
	longSeg := strings.Repeat("x", 513)
	res = h.doJSON(t, http.MethodGet, "/api/conversations/"+longSeg, nil, "")
	_ = res.Body.Close()
	require.Equal(t, http.StatusRequestURITooLong, res.StatusCode)
}

func TestRuntimeConfigAndSessionActionsByProvider(t *testing.T) {
	cases := []struct {
		provider       string
		wantLabel      string
		wantSessionAct bool
	}{
		{"mock", "Mock", true},
		{"claude-code", "Claude", true},
		{"gemini", "Gemini", false},
		{"antigravity", "Antigravity", false},
		{"cursor", "Cursor", false},
	}

	for _, tc := range cases {
		t.Run(tc.provider, func(t *testing.T) {
			h := newTestHarness(t, map[string]string{
				"AGENT_PROVIDER":       tc.provider,
				"AGENT_PASSWORD":       "top-secret",
				"USER_AVATAR_URL":      "https://example.test/u.png",
				"ASSISTANT_AVATAR_URL": "https://example.test/a.png",
				"LOCK_CHAT_MODEL":      "true",
				"SIMPLICATE":           "true",
			}, nil)

			// Unguarded: no token required.
			res := h.doJSON(t, http.MethodGet, "/api/runtime-config", nil, "")
			require.Equal(t, http.StatusOK, res.StatusCode)
			var cfg map[string]any
			readJSONBody(t, res, &cfg)
			require.Equal(t, tc.provider, cfg["agentProvider"])
			require.Equal(t, tc.wantLabel, cfg["agentProviderLabel"])
			require.Equal(t, tc.wantSessionAct, cfg["sessionActions"])
			require.Equal(t, "https://example.test/u.png", cfg["userAvatarUrl"])
			require.Equal(t, "https://example.test/a.png", cfg["assistantAvatarUrl"])
			require.Equal(t, true, cfg["lockChatModel"])
			require.Equal(t, true, cfg["simplicate"])
		})
	}
}

func TestAuthGuardLoginRateLimitAndAuditLog(t *testing.T) {
	h := newTestHarness(t, map[string]string{
		"AGENT_PASSWORD": "correct-horse-battery",
	}, nil)

	// Unauthenticated request to guarded endpoint -> 401.
	res := h.doJSON(t, http.MethodGet, "/api/model-options", nil, "")
	_ = res.Body.Close()
	require.Equal(t, http.StatusUnauthorized, res.StatusCode)

	// Wrong password -> 401.
	res = h.doJSON(t, http.MethodPost, "/api/auth/login", map[string]string{"password": "wrong"}, "")
	_ = res.Body.Close()
	require.Equal(t, http.StatusUnauthorized, res.StatusCode)

	// Valid Bearer token -> 200.
	res = h.doJSON(t, http.MethodGet, "/api/model-options", nil, h.authToken)
	require.Equal(t, http.StatusOK, res.StatusCode)
	_ = res.Body.Close()

	// Valid query token -> 200.
	res = h.doJSON(t, http.MethodGet, "/api/agent-mode?token="+h.authToken, nil, "")
	require.Equal(t, http.StatusOK, res.StatusCode)
	_ = res.Body.Close()

	// Audit log exists from harness login POST; GET and 401 requests must NOT append entries.
	auditPath := filepath.Join(h.app.cfg.GetConversationDataDir(), "audit.log")
	beforeAudit, err := os.ReadFile(auditPath)
	require.NoError(t, err)
	beforeLines := len(strings.Split(strings.TrimSpace(string(beforeAudit)), "\n"))

	// Another GET and rejected 401 should keep audit log identical.
	res = h.doJSON(t, http.MethodGet, "/api/agent-mode", nil, h.authToken)
	require.Equal(t, http.StatusOK, res.StatusCode)
	_ = res.Body.Close()
	res = h.doJSON(t, http.MethodPost, "/api/agent-mode", map[string]string{"mode": "casting"}, "")
	require.Equal(t, http.StatusUnauthorized, res.StatusCode)
	_ = res.Body.Close()

	afterReadOnly, err := os.ReadFile(auditPath)
	require.NoError(t, err)
	require.Equal(t, beforeLines, len(strings.Split(strings.TrimSpace(string(afterReadOnly)), "\n")), "GET and 401 requests must not write audit entries")

	res = h.doJSON(t, http.MethodPost, "/api/agent-mode", map[string]string{"mode": "casting"}, h.authToken)
	require.Equal(t, http.StatusOK, res.StatusCode)
	_ = res.Body.Close()

	auditData, err := os.ReadFile(auditPath)
	require.NoError(t, err)
	require.Greater(t, len(strings.Split(strings.TrimSpace(string(auditData)), "\n")), beforeLines)
	require.Contains(t, string(auditData), `"/api/agent-mode"`)
	require.Contains(t, string(auditData), `"POST"`)

	// Auth login rate limit: 10 requests per 60s (we already made 2: 1 in harness + 1 wrong password).
	saw429 := false
	for i := 0; i < 12; i++ {
		r := h.doJSON(t, http.MethodPost, "/api/auth/login", map[string]string{"password": "wrong"}, "")
		code := r.StatusCode
		_ = r.Body.Close()
		if code == http.StatusTooManyRequests {
			saw429 = true
			break
		}
	}
	require.True(t, saw429, "expected 429 Too Many Requests after exceeding login rate limit")
}

func TestStaticAssetsAndSPAFallback(t *testing.T) {
	h := newTestHarness(t, nil, map[string]string{
		"index.html":    "<!doctype html><html><head><title>Fibe Chat</title></head><body><div id='root'></div></body></html>",
		"assets/app.js": "console.log('fibe-chat-ok');",
	})

	// Static JS asset served directly via http.ServeContent.
	res := h.doJSON(t, http.MethodGet, "/assets/app.js", nil, "")
	require.Equal(t, http.StatusOK, res.StatusCode)
	jsBody, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	_ = res.Body.Close()
	require.Equal(t, "console.log('fibe-chat-ok');", string(jsBody))

	// Root "/", SPA route "/c/thread-1", and "/index.html" all render via IndexServer with base injection.
	for _, p := range []string{"/", "/c/thread-1", "/index.html"} {
		req, err := http.NewRequest(http.MethodGet, h.baseURL+p, nil)
		require.NoError(t, err)
		req.Header.Set("X-Forwarded-Prefix", "/agent/42")
		r, err := h.httpClient.Do(req)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, r.StatusCode, "path %s", p)
		require.Equal(t, "text/html", r.Header.Get("Content-Type"), "path %s", p)
		html, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		_ = r.Body.Close()
		require.Contains(t, string(html), `<base href="/agent/42/" />`, "path %s", p)
		require.Contains(t, string(html), `window.__BASENAME__ = "/agent/42";`, "path %s", p)
	}

	// Missing static asset with extension -> 404 JSON (not index.html).
	res = h.doJSON(t, http.MethodGet, "/assets/missing.js", nil, "")
	require.Equal(t, http.StatusNotFound, res.StatusCode)
	_ = res.Body.Close()

	// Unknown /api/* route -> NestJS-style 404 JSON envelope.
	res = h.doJSON(t, http.MethodGet, "/api/nonexistent-endpoint", nil, "")
	require.Equal(t, http.StatusNotFound, res.StatusCode)
	var notFound map[string]any
	readJSONBody(t, res, &notFound)
	require.Equal(t, float64(404), notFound["statusCode"])
	require.Equal(t, "Cannot GET /api/nonexistent-endpoint", notFound["message"])
	require.Equal(t, "NotFoundException", notFound["error"])
}

func TestCoreHTTPRoutesAndEndpoints(t *testing.T) {
	h := newTestHarness(t, map[string]string{
		"AGENT_PASSWORD": "pw",
	}, nil)

	// Conversations CRUD.
	res := h.doJSON(t, http.MethodPost, "/api/conversations", map[string]string{
		"id":    "thread-a",
		"title": "Thread A",
	}, h.authToken)
	require.Equal(t, http.StatusCreated, res.StatusCode)
	var created map[string]any
	readJSONBody(t, res, &created)
	require.Equal(t, "thread-a", created["id"])
	require.Equal(t, "Thread A", created["title"])

	res = h.doJSON(t, http.MethodGet, "/api/conversations", nil, h.authToken)
	require.Equal(t, http.StatusOK, res.StatusCode)
	var convList []map[string]any
	readJSONBody(t, res, &convList)
	require.GreaterOrEqual(t, len(convList), 2)

	res = h.doJSON(t, http.MethodPatch, "/api/conversations/thread-a", map[string]string{"title": "Renamed"}, h.authToken)
	require.Equal(t, http.StatusOK, res.StatusCode)
	var renamed map[string]any
	readJSONBody(t, res, &renamed)
	require.Equal(t, true, renamed["ok"])

	res = h.doJSON(t, http.MethodGet, "/api/conversations", nil, h.authToken)
	require.Equal(t, http.StatusOK, res.StatusCode)
	var afterRename []map[string]any
	readJSONBody(t, res, &afterRename)
	foundRenamed := false
	for _, c := range afterRename {
		if c["id"] == "thread-a" && c["title"] == "Renamed" {
			foundRenamed = true
		}
	}
	require.True(t, foundRenamed, "expected thread-a title to be updated to Renamed")

	// Messages endpoints: legacy /api/messages and paginated /api/conversations/:id/messages with X-Has-More.
	res = h.doJSON(t, http.MethodGet, "/api/messages", nil, h.authToken)
	require.Equal(t, http.StatusOK, res.StatusCode)
	_ = res.Body.Close()

	res = h.doJSON(t, http.MethodGet, "/api/conversations/default/messages?limit=10", nil, h.authToken)
	require.Equal(t, http.StatusOK, res.StatusCode)
	require.Equal(t, "false", res.Header.Get("X-Has-More"))
	_ = res.Body.Close()

	// Activities, init-status, sync-settings, provider-usage, provider-traffic.
	for _, ep := range []string{
		"/api/activities",
		"/api/init-status",
		"/api/fibe-sync-settings",
		"/api/provider-usage",
		"/api/provider-traffic",
	} {
		r := h.doJSON(t, http.MethodGet, ep, nil, h.authToken)
		require.Equal(t, http.StatusOK, r.StatusCode, "GET %s", ep)
		_ = r.Body.Close()
	}

	// PATCH /api/fibe-sync-settings persists update.
	res = h.doJSON(t, http.MethodPatch, "/api/fibe-sync-settings", map[string]any{
		"messages": true,
	}, h.authToken)
	require.Equal(t, http.StatusOK, res.StatusCode)
	var syncBody map[string]any
	readJSONBody(t, res, &syncBody)
	require.Equal(t, true, syncBody["messages"])

	// POST /api/playgrounds/checkpoints delegates to FileCheckpointsService ("Checkpoint unavailable" 404).
	res = h.doJSON(t, http.MethodPost, "/api/playgrounds/checkpoints", map[string]any{}, h.authToken)
	require.Equal(t, http.StatusNotFound, res.StatusCode)
	var cpErr map[string]any
	readJSONBody(t, res, &cpErr)
	require.Equal(t, "Checkpoint unavailable", cpErr["message"])

	// POST /api/local-tool-call returns 200 LocalToolCallResponse with ok=false on unknown tool name.
	res = h.doJSON(t, http.MethodPost, "/api/local-tool-call", map[string]any{"tool": "unknown_tool"}, h.authToken)
	require.Equal(t, http.StatusOK, res.StatusCode)
	var toolRes map[string]any
	readJSONBody(t, res, &toolRes)
	require.Equal(t, false, toolRes["ok"])
	require.Contains(t, toolRes["error"], "Unknown local tool")

	// Data privacy export + delete.
	res = h.doJSON(t, http.MethodGet, "/api/data-privacy/export", nil, h.authToken)
	require.Equal(t, http.StatusOK, res.StatusCode)
	require.Contains(t, res.Header.Get("Content-Disposition"), "attachment; filename=")
	var exported map[string]any
	readJSONBody(t, res, &exported)
	require.Contains(t, exported, "exported_at")
	require.Contains(t, exported, "messages")

	res = h.doJSON(t, http.MethodDelete, "/api/data-privacy", nil, h.authToken)
	require.Equal(t, http.StatusOK, res.StatusCode)
	var delRes map[string]any
	readJSONBody(t, res, &delRes)
	require.Equal(t, true, delRes["success"])

	// Delete custom conversation.
	res = h.doJSON(t, http.MethodDelete, "/api/conversations/thread-a", nil, h.authToken)
	require.Equal(t, http.StatusOK, res.StatusCode)
	_ = res.Body.Close()
}

func TestErasedConversationKeepsNoFileCheckpoint(t *testing.T) {
	h := newTestHarness(t, map[string]string{"AGENT_PASSWORD": "pw"}, nil)
	repo := filepath.Join(h.playDir, "app")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"-c", "user.email=test@example.com", "-c", "user.name=Test", "commit", "-q", "--allow-empty", "-m", "start"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
	}
	require.NoError(t, os.WriteFile(filepath.Join(repo, "notes.txt"), []byte("private"), 0o644))
	// The Agent checks for the link before asking the CLI for repositories.
	require.NoError(t, os.WriteFile(filepath.Join(h.playDir, ".current_playground.json"), []byte("{}"), 0o600))
	linked, err := json.Marshal([]map[string]string{{"service": "app", "repo_root": repo}})
	require.NoError(t, err)
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "fibe"), []byte("#!/bin/sh\necho '"+string(linked)+"'\n"), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	saved, err := h.app.checkpoints.Save(context.Background(), "default", "app")
	require.NoError(t, err)
	require.NotEmpty(t, saved)

	res := h.doJSON(t, http.MethodDelete, "/api/data-privacy", nil, h.authToken)
	require.Equal(t, http.StatusOK, res.StatusCode)
	_ = res.Body.Close()
	left, err := h.app.checkpoints.List(context.Background(), "default", "app")
	require.NoError(t, err)
	require.Empty(t, left)
}

func TestDeletedConversationIsNotUploadedAgain(t *testing.T) {
	h := newTestHarness(t, map[string]string{"AGENT_PASSWORD": "pw"}, nil)
	var uploads atomic.Int32
	fibe := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { uploads.Add(1) }))
	defer fibe.Close()
	h.app.fibeSync.Close()
	h.app.fibeSync = fibesync.NewService(fibesync.StaticConfig{
		SyncEnabled: true, APIURL: fibe.URL, APIKey: "key", AgentID: "7",
	}, fibesync.Options{Debounce: time.Hour})

	_, err := h.app.conversations.CreateWithID("thread-a", "Thread A")
	require.NoError(t, err)
	content := func() string { return `[{"id":"m1"}]` }
	h.app.fibeSync.SyncMessages(content, "thread-a")
	h.app.fibeSync.SyncMessages(content, "default")
	for _, path := range []string{"/api/conversations/thread-a", "/api/data-privacy"} {
		res := h.doJSON(t, http.MethodDelete, path, nil, h.authToken)
		require.Equal(t, http.StatusOK, res.StatusCode)
		_ = res.Body.Close()
	}

	require.NoError(t, h.app.fibeSync.Flush(context.Background()))
	require.Zero(t, uploads.Load())
}

func readWSEvent(t *testing.T, ctx context.Context, conn *websocket.Conn) map[string]any {
	t.Helper()
	_, raw, err := conn.Read(ctx)
	require.NoError(t, err)
	var ev map[string]any
	require.NoError(t, json.Unmarshal(raw, &ev))
	return ev
}

func TestWebSocketChatAuthEvictionLifecycleAndRateLimit(t *testing.T) {
	h := newTestHarness(t, map[string]string{
		"AGENT_PASSWORD":            "ws-secret",
		"WEBSOCKET_MAX_CONNECTIONS": "2",
	}, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// 1. Unauthorized token -> close 4001.
	badConn, _, err := websocket.Dial(ctx, h.wsBaseURL+"/ws?token=bad-token", nil)
	require.NoError(t, err)
	_, _, err = badConn.Read(ctx)
	require.Equal(t, websocket.StatusCode(types.WSCloseUnauthorized), websocket.CloseStatus(err))
	_ = badConn.CloseNow()

	// 2. Unknown non-default conversation -> close 4004.
	unkConn, _, err := websocket.Dial(ctx, h.wsBaseURL+"/ws?token="+h.authToken+"&conversation_id=does-not-exist", nil)
	require.NoError(t, err)
	_, _, err = unkConn.Read(ctx)
	require.Equal(t, websocket.StatusCode(types.WSCloseUnknownConversation), websocket.CloseStatus(err))
	_ = unkConn.CloseNow()

	// 3. Unknown WS upgrade path -> raw TCP socket destroyed immediately (no 101).
	rawConn, err := net.Dial("tcp", strings.TrimPrefix(h.baseURL, "http://"))
	require.NoError(t, err)
	defer func() { _ = rawConn.Close() }()
	_, err = fmt.Fprintf(rawConn, "GET /ws-unknown HTTP/1.1\r\nHost: localhost\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n")
	require.NoError(t, err)
	_ = rawConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 64)
	n, readErr := rawConn.Read(buf)
	require.Equal(t, 0, n)
	require.Error(t, readErr)

	// 4. Connect to /ws with activity=none and verify connect-time sequence omits activity_snapshot.
	c1, _, err := websocket.Dial(ctx, h.wsBaseURL+"/ws?token="+h.authToken+"&activity=none", nil)
	require.NoError(t, err)
	defer func() { _ = c1.CloseNow() }()

	firstEv := readWSEvent(t, ctx, c1)
	require.Equal(t, types.WSEventConversationID, firstEv["type"])
	require.Equal(t, "default", firstEv["conversationId"])

	seenTypes := map[string]bool{}
	for len(seenTypes) < 4 {
		ev := readWSEvent(t, ctx, c1)
		typ, _ := ev["type"].(string)
		require.NotEqual(t, types.WSEventActivitySnapshot, typ, "activity=none must omit activity_snapshot")
		if typ == types.WSEventEffortUpdated {
			require.Equal(t, "auto", ev["effort"])
		}
		seenTypes[typ] = true
		if seenTypes[types.WSEventAuthStatus] &&
			seenTypes[types.WSEventAgentModeUpdated] &&
			seenTypes[types.WSEventModelUpdated] &&
			seenTypes[types.WSEventEffortUpdated] {
			break
		}
	}

	require.True(t, seenTypes[types.WSEventEffortUpdated])

	// 5. Run check_auth_status, then dispatch set_agent_mode + send_chat_message over WS.
	require.NoError(t, c1.Write(ctx, websocket.MessageText, []byte(`{"action":"check_auth_status"}`)))
	authed := false
	authDeadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(authDeadline) && !authed {
		ev := readWSEvent(t, ctx, c1)
		if ev["type"] == types.WSEventAuthStatus && ev["status"] == types.AuthStatusAuthenticated {
			authed = true
		}
	}
	require.True(t, authed, "expected auth_status=authenticated after check_auth_status")

	require.NoError(t, c1.Write(ctx, websocket.MessageText, []byte(`{"action":"set_agent_mode","mode":"casting"}`)))
	require.NoError(t, c1.Write(ctx, websocket.MessageText, []byte(`{"action":"send_chat_message","text":"hello over ws"}`)))

	gotStreamEnd := false
	gotCastingMode := false
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) && (!gotStreamEnd || !gotCastingMode) {
		ev := readWSEvent(t, ctx, c1)
		switch ev["type"] {
		case types.WSEventAgentModeUpdated:
			if ev["mode"] == "Casting..." {
				gotCastingMode = true
			}
		case types.WSEventStreamEnd, types.WSEventMessage:
			gotStreamEnd = true
		}
	}
	require.True(t, gotCastingMode, "expected agent_mode_updated=Casting...")
	require.True(t, gotStreamEnd, "expected assistant stream_end/message over WS")

	// 6. WEBSOCKET_MAX_CONNECTIONS=2: connect c2 (fits), then c3 (evicts c1 with 4002).
	c2, _, err := websocket.Dial(ctx, h.wsBaseURL+"/ws?token="+h.authToken, nil)
	require.NoError(t, err)
	defer func() { _ = c2.CloseNow() }()
	ev2 := readWSEvent(t, ctx, c2)
	require.Equal(t, types.WSEventConversationID, ev2["type"])

	c3, _, err := websocket.Dial(ctx, h.wsBaseURL+"/ws?token="+h.authToken, nil)
	require.NoError(t, err)
	defer func() { _ = c3.CloseNow() }()
	ev3 := readWSEvent(t, ctx, c3)
	require.Equal(t, types.WSEventConversationID, ev3["type"])

	// c1 must be closed with 4002 ("Session taken over by another client").
	c1Closed4002 := false
	evictDeadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(evictDeadline) {
		_, _, err := c1.Read(ctx)
		if err != nil {
			require.Equal(t, websocket.StatusCode(types.WSCloseSessionTakenOver), websocket.CloseStatus(err))
			c1Closed4002 = true
			break
		}
	}
	require.True(t, c1Closed4002, "expected oldest client c1 to be evicted with 4002")

	// 7. Inbound 60 msg / 60s rate limit silently drops excess messages without disconnecting c3.
	drainCtx, drainCancel := context.WithCancel(ctx)
	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		for {
			if _, _, err := c3.Read(drainCtx); err != nil {
				return
			}
		}
	}()
	for i := 0; i < 60; i++ {
		require.NoError(t, c3.Write(ctx, websocket.MessageText, []byte(`{"action":"set_effort","effort":"high"}`)))
	}
	for i := 0; i < 5; i++ {
		require.NoError(t, c3.Write(ctx, websocket.MessageText, []byte(`{"action":"set_effort","effort":"low"}`)))
	}
	// Connection remains alive and usable (no server-side disconnect), and the rate-limited "low" updates were dropped.
	require.NoError(t, c3.Ping(ctx))
	require.Equal(t, "high", h.app.orch.EffectiveEffort())
	drainCancel()
	_ = c3.CloseNow()
	<-drainDone
}

func TestWebSocketTerminalAuthAndPTY(t *testing.T) {
	h := newTestHarness(t, map[string]string{
		"AGENT_PASSWORD": "term-secret",
	}, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Unauthenticated /ws-terminal -> close 4001.
	badTerm, _, err := websocket.Dial(ctx, h.wsBaseURL+"/ws-terminal?token=nope", nil)
	require.NoError(t, err)
	_, _, err = badTerm.Read(ctx)
	require.Equal(t, websocket.StatusCode(types.WSCloseUnauthorized), websocket.CloseStatus(err))
	_ = badTerm.CloseNow()

	// Authenticated /ws-terminal -> spawns real PTY, accepts resize + command, echoes marker.
	termConn, _, err := websocket.Dial(ctx, h.wsBaseURL+"/ws-terminal?token="+h.authToken, nil)
	require.NoError(t, err)
	defer func() { _ = termConn.CloseNow() }()

	require.NoError(t, termConn.Write(ctx, websocket.MessageText, []byte(`{"type":"resize","cols":100,"rows":30}`)))
	require.NoError(t, termConn.Write(ctx, websocket.MessageText, []byte("echo fibe-pty-ws-ok\r")))

	var out strings.Builder
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		readCtx, rCancel := context.WithDeadline(ctx, deadline)
		_, data, err := termConn.Read(readCtx)
		rCancel()
		if err != nil {
			break
		}
		out.Write(data)
		if strings.Contains(out.String(), "fibe-pty-ws-ok") {
			break
		}
	}
	require.Contains(t, out.String(), "fibe-pty-ws-ok")
	_ = termConn.Close(websocket.StatusNormalClosure, "done")
}

func TestLocalToolCallRequiresLoopbackPeerEvenWithCredentials(t *testing.T) {
	h := newTestHarness(t, nil, nil)
	req := httptest.NewRequest(http.MethodPost, "/api/local-tool-call", strings.NewReader(`{"tool":"unknown_tool"}`))
	req.RemoteAddr = "192.0.2.1:5000"
	req.Header.Set("Authorization", "Bearer "+h.authToken)
	rec := httptest.NewRecorder()
	h.app.ServeHTTP(rec, req)
	require.Equal(t, http.StatusForbidden, rec.Code)
}

func TestBrowserWebSocketOriginAndTokenAreIndependent(t *testing.T) {
	h := newTestHarness(t, map[string]string{"AGENT_PASSWORD": "required", "CORS_ORIGINS": "https://chat.example.test"}, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for _, endpoint := range []string{"/ws", "/ws-terminal"} {
		for _, origin := range []string{"https://other.example.test", "http://chat.example.test", "null", "https://chat.example.test", strings.Replace(h.wsBaseURL, "ws:", "http:", 1)} {
			conn, res, err := websocket.Dial(ctx, h.wsBaseURL+endpoint, &websocket.DialOptions{HTTPHeader: http.Header{"Origin": []string{origin}}})
			if origin == "https://chat.example.test" || origin == strings.Replace(h.wsBaseURL, "ws:", "http:", 1) {
				require.NoError(t, err)
				_, _, err = conn.Read(ctx)
				require.Equal(t, websocket.StatusCode(types.WSCloseUnauthorized), websocket.CloseStatus(err))
				_ = conn.CloseNow()
			} else {
				require.Error(t, err)
				require.NotNil(t, res)
				require.Equal(t, http.StatusForbidden, res.StatusCode)
			}
		}
	}
}

func TestProviderTrafficUsesOnlyLiveConversations(t *testing.T) {
	h := newTestHarness(t, nil, nil)
	const query = "/api/provider-traffic?conversationId=thread-a"
	const nested = "/api/conversations/thread-a/provider-traffic"
	status := func(url string) int {
		res := httptest.NewRecorder()
		h.app.Handler().ServeHTTP(res, httptest.NewRequest(http.MethodGet, url, nil))
		return res.Code
	}
	for _, url := range []string{"/api/provider-traffic", "/api/provider-traffic?conversationId=", "/api/provider-traffic?conversationId=default"} {
		require.Equal(t, http.StatusOK, status(url), url)
	}
	require.Equal(t, http.StatusNotFound, status(query))
	require.Nil(t, h.app.conversations.Get("thread-a"))
	_, err := h.app.conversations.CreateWithID("thread-a", "A")
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status(query))
	require.Equal(t, http.StatusOK, status(nested))
	var retiring []int
	require.True(t, h.app.conversations.Delete("thread-a", func() {
		retiring = []int{status(query), status(nested)}
	}))
	require.Equal(t, []int{http.StatusNotFound, http.StatusNotFound}, retiring)
	require.Equal(t, http.StatusNotFound, status(query))
	require.Equal(t, http.StatusNotFound, status(nested))
}

func TestChatRejectsMissingConversationBeforeReplacingConnectedClient(t *testing.T) {
	h := newTestHarness(t, map[string]string{"WEBSOCKET_MAX_CONNECTIONS": "1"}, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	active, _, err := websocket.Dial(ctx, h.wsBaseURL+"/ws", nil)
	require.NoError(t, err)
	defer active.CloseNow()
	require.Equal(t, "default", readWSEvent(t, ctx, active)["conversationId"])
	initial := h.app.sessions.Connected()
	require.Len(t, initial, 1)
	done := make(chan websocket.StatusCode, 1)
	go func() {
		for {
			if _, _, err := active.Read(ctx); err != nil {
				done <- websocket.CloseStatus(err)
				return
			}
		}
	}()
	missing, _, err := websocket.Dial(ctx, h.wsBaseURL+"/ws?conversation_id=removed-chat", nil)
	require.NoError(t, err)
	defer missing.CloseNow()
	_, _, err = missing.Read(ctx)
	require.Equal(t, websocket.StatusCode(types.WSCloseUnknownConversation), websocket.CloseStatus(err))
	connected := h.app.sessions.Connected()
	require.Len(t, connected, 1)
	require.Same(t, initial[0], connected[0])
	h.app.closeAllChatWebSockets()
	require.Equal(t, websocket.StatusGoingAway, <-done)
}

func TestChatCannotRegisterAfterShutdownDrain(t *testing.T) {
	h := newTestHarness(t, nil, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	h.app.closeAllChatWebSockets()
	// A handler may still have an upgraded connection after HTTP shutdown.
	late, _, err := websocket.Dial(ctx, h.wsBaseURL+"/ws", nil)
	require.NoError(t, err)
	defer late.CloseNow()
	_, _, err = late.Read(ctx)
	require.Equal(t, websocket.StatusGoingAway, websocket.CloseStatus(err))
	require.Empty(t, h.app.sessions.Connected())
	h.app.wsMu.Lock()
	remaining := len(h.app.wsClients)
	h.app.wsMu.Unlock()
	require.Zero(t, remaining)
}

func TestStaticPageTracksCurrentChatBundle(t *testing.T) {
	h := newTestHarness(t, nil, nil)
	read := func(url string, status int) string {
		t.Helper()
		res := h.doJSON(t, http.MethodGet, url, nil, "")
		defer res.Body.Close()
		require.Equal(t, status, res.StatusCode, url)
		body, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		return string(body)
	}
	require.Equal(t, "Not Found", read("/", http.StatusNotFound))
	t.Setenv("AGENT_BASE_PATH", "/work/agent")
	for _, name := range []string{"old", "new"} {
		bundle := name + ".js"
		require.NoError(t, os.WriteFile(filepath.Join(h.chatDir, bundle), []byte(name), 0600))
		document := `<html><head><script type="module" src="./` + bundle + `"></script></head></html>`
		require.NoError(t, os.WriteFile(filepath.Join(h.chatDir, "index.html"), []byte(document), 0600))
		if name == "new" {
			require.NoError(t, os.Remove(filepath.Join(h.chatDir, "old.js")))
			read("/old.js", http.StatusNotFound)
		}
		for _, url := range []string{"/", "/index.html", "/c/chat"} {
			page := read(url, http.StatusOK)
			require.Contains(t, page, `<base href="/work/agent/" />`)
			require.Contains(t, page, `src="./`+bundle+`"`, url)
		}
		require.Equal(t, name, read("/"+bundle, http.StatusOK))
	}
}
