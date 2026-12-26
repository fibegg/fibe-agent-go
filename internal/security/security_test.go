package security

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/fibegg/fibe-agent-go/internal/logger"
)

func TestClientIPTrustedProxyResolution(t *testing.T) {
	mkReq := func(remoteAddr, xff string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/ip", nil)
		r.RemoteAddr = remoteAddr
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		return r
	}

	// Matches http-adapter.test.ts exactly:
	// Proxied over Docker private bridge: uses the address the proxy appended.
	require.Equal(t, "203.0.113.7", ClientIP(mkReq("172.18.0.2:41234", "203.0.113.7")))
	// Spoofed earlier entry from client is ignored (right-to-left stops at first untrusted hop).
	require.Equal(t, "203.0.113.7", ClientIP(mkReq("172.18.0.2:41234", "198.51.100.9, 203.0.113.7")))
	// Multi-hop trusted chain walks through trusted hops to first untrusted client IP.
	require.Equal(t, "203.0.113.7", ClientIP(mkReq("172.18.0.2:41234", "198.51.100.9, 203.0.113.7, 10.0.0.5")))
	// All trusted hops resolves to leftmost trusted hop.
	require.Equal(t, "10.0.0.1", ClientIP(mkReq("172.18.0.2:41234", "10.0.0.1, 192.168.1.5")))
	// Public direct peer cannot spoof X-Forwarded-For.
	require.Equal(t, "203.0.113.50", ClientIP(mkReq("203.0.113.50:5555", "10.0.0.1")))
	// Direct loopback without XFF keeps loopback IP.
	require.Equal(t, "127.0.0.1", ClientIP(mkReq("127.0.0.1:8080", "")))
	// IPv6 loopback and IPv4-mapped IPv6 addresses.
	require.Equal(t, "203.0.113.7", ClientIP(mkReq("[::1]:8080", "203.0.113.7")))
	require.Equal(t, "203.0.113.7", ClientIP(mkReq("[::ffff:127.0.0.1]:8080", "203.0.113.7")))
	// Link-local proxy trusted.
	require.Equal(t, "198.51.100.4", ClientIP(mkReq("169.254.1.2:80", "198.51.100.4")))

	// Custom TRUSTED_PROXY_CIDRS extends trust to an external reverse proxy CIDR.
	t.Setenv("TRUSTED_PROXY_CIDRS", "203.0.113.0/24, 198.51.100.10")
	require.Equal(t, "192.0.2.55", ClientIP(mkReq("203.0.113.50:443", "192.0.2.55")))
	require.Equal(t, "192.0.2.55", ClientIP(mkReq("198.51.100.10:443", "192.0.2.55")))

	// Loopback detection ignores X-Forwarded-For (cannot be spoofed).
	req := mkReq("203.0.113.50:5555", "127.0.0.1")
	require.False(t, IsLoopbackRequest(req))
	require.True(t, IsLoopbackRequest(mkReq("127.0.0.1:1234", "")))
	require.True(t, IsLoopbackRequest(mkReq("[::1]:1234", "")))
}

func TestValidateRawRequestURLAndPathParams(t *testing.T) {
	require.NoError(t, ValidateRawRequestURL("/api/conversations/thread-1/requests/abc?foo=1"))
	require.NoError(t, ValidateRawRequestURL("/api/uploads/hello%20world.png"))

	// Malformed percent encoding -> 400 Invalid URL.
	for _, bad := range []string{"/api/conversations/a/requests/%zz", "/api/foo/%2", "/api/foo/%", "/api/foo/%C0%AF"} {
		err := ValidateRawRequestURL(bad)
		require.Error(t, err)
		var httpErr *HTTPError
		require.ErrorAs(t, err, &httpErr)
		require.Equal(t, http.StatusBadRequest, httpErr.StatusCode)
		require.Equal(t, "Invalid URL", httpErr.Message)
		require.Equal(t, "BadRequestException", httpErr.ErrorName)
	}

	// ValidatePathParam <= 128 passes, > 128 fails with 400.
	require.NoError(t, ValidatePathParam(strings.Repeat("x", 128)))
	err := ValidatePathParam(strings.Repeat("x", 129))
	require.Error(t, err)
	var httpErr *HTTPError
	require.ErrorAs(t, err, &httpErr)
	require.Equal(t, http.StatusBadRequest, httpErr.StatusCode)
	require.Equal(t, "BadRequestException", httpErr.ErrorName)

	// Special case: GET /api/conversations/:c/requests/:r with len(c)<=128 && len(r)>128 -> 400 Invalid requestId.
	overReqPath := "/api/conversations/thread-a/requests/" + strings.Repeat("x", 129) + "?storeGeneration=abc"
	require.True(t, IsOverlengthRequestStatePath(overReqPath))

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://localhost/", nil)
	req.RequestURI = overReqPath
	URLValidationMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("handler should not be called")
	})).ServeHTTP(rr, req)
	require.Equal(t, http.StatusBadRequest, rr.Code)
	var body map[string]any
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
	require.Equal(t, map[string]any{
		"statusCode": float64(400),
		"message":    "Invalid requestId",
		"error":      "BadRequestException",
	}, body)

	// Other overlength API param -> 414 URL parameter too long.
	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "http://localhost/", nil)
	req.RequestURI = "/api/conversations/" + strings.Repeat("y", 129)
	URLValidationMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("handler should not be called")
	})).ServeHTTP(rr, req)
	require.Equal(t, http.StatusRequestURITooLong, rr.Code)
	body = nil
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
	require.Equal(t, map[string]any{
		"statusCode": float64(414),
		"message":    "URL parameter too long",
		"error":      "BadRequestException",
	}, body)

	// Malformed %zz in middleware -> 400 Invalid URL.
	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "http://localhost/", nil)
	req.RequestURI = "/api/conversations/thread-a/requests/%zz?token=secret"
	URLValidationMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("handler should not be called")
	})).ServeHTTP(rr, req)
	require.Equal(t, http.StatusBadRequest, rr.Code)
	body = nil
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
	require.Equal(t, map[string]any{
		"statusCode": float64(400),
		"message":    "Invalid URL",
		"error":      "BadRequestException",
	}, body)
}

func TestSecurityHeadersAndCORSConfig(t *testing.T) {
	// cors-frame.config.test.ts parity for GetCORSOrigin:
	require.True(t, GetCORSOrigin("").AllowAll)
	require.True(t, GetCORSOrigin("   ").AllowAll)
	require.True(t, GetCORSOrigin("*").AllowAll)
	require.Equal(t, []string{"https://a.com", "https://b.com"}, GetCORSOrigin("https://a.com, https://b.com").Origins)
	require.Equal(t, []string{"a", "b"}, GetCORSOrigin("  a , , b ,").Origins)
	require.Equal(t, []string{"http://localhost:3100", "http://localhost:4300"}, GetCORSOrigin(", ,").Origins)

	// cors-frame.config.test.ts parity for GetFrameAncestors:
	require.Equal(t, []string{"*"}, GetFrameAncestors(""))
	require.Equal(t, []string{"*"}, GetFrameAncestors("   "))
	require.Equal(t, []string{"https://parent.com", "https://other.com"}, GetFrameAncestors("https://parent.com, https://other.com"))
	require.Equal(t, []string{"x", "y"}, GetFrameAncestors("  x , , y ,"))
	require.Equal(t, []string{"*"}, GetFrameAncestors(", ,"))

	// Default Helmet headers (no http:// frame ancestor -> includes HSTS + upgrade-insecure-requests, omits X-Frame-Options).
	t.Setenv("FRAME_ANCESTORS", "")
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	ApplySecurityHeaders(rr, req)
	require.Equal(t,
		"default-src 'self';base-uri 'self';font-src 'self' https: data:;form-action 'self';frame-ancestors *;img-src 'self' data: https: blob:;object-src 'none';script-src 'self' 'unsafe-inline';script-src-attr 'none';style-src 'self' https: 'unsafe-inline';upgrade-insecure-requests;connect-src 'self' blob:",
		rr.Header().Get("Content-Security-Policy"),
	)
	require.Equal(t, "max-age=31536000; includeSubDomains", rr.Header().Get("Strict-Transport-Security"))
	require.Empty(t, rr.Header().Get("X-Frame-Options"))
	require.Equal(t, "same-origin", rr.Header().Get("Cross-Origin-Opener-Policy"))
	require.Equal(t, "same-origin", rr.Header().Get("Cross-Origin-Resource-Policy"))
	require.Equal(t, "?1", rr.Header().Get("Origin-Agent-Cluster"))
	require.Equal(t, "no-referrer", rr.Header().Get("Referrer-Policy"))
	require.Equal(t, "nosniff", rr.Header().Get("X-Content-Type-Options"))
	require.Equal(t, "off", rr.Header().Get("X-DNS-Prefetch-Control"))
	require.Equal(t, "noopen", rr.Header().Get("X-Download-Options"))
	require.Equal(t, "none", rr.Header().Get("X-Permitted-Cross-Domain-Policies"))
	require.Equal(t, "0", rr.Header().Get("X-XSS-Protection"))

	// With http:// frame ancestor -> omits HSTS and upgrade-insecure-requests.
	t.Setenv("FRAME_ANCESTORS", "http://localhost:3000, https://host.example")
	rr = httptest.NewRecorder()
	ApplySecurityHeaders(rr, req)
	require.Equal(t,
		"default-src 'self';base-uri 'self';font-src 'self' https: data:;form-action 'self';frame-ancestors http://localhost:3000 https://host.example;img-src 'self' data: https: blob:;object-src 'none';script-src 'self' 'unsafe-inline';script-src-attr 'none';style-src 'self' https: 'unsafe-inline';connect-src 'self' blob:",
		rr.Header().Get("Content-Security-Policy"),
	)
	require.Empty(t, rr.Header().Get("Strict-Transport-Security"))

	// CORS allow-all vs allowlist & preflight.
	t.Setenv("CORS_ORIGINS", "https://allowed.test")
	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/health", nil)
	req.Header.Set("Origin", "https://allowed.test")
	require.False(t, HandleCORS(rr, req))
	require.Equal(t, "https://allowed.test", rr.Header().Get("Access-Control-Allow-Origin"))
	require.Equal(t, "true", rr.Header().Get("Access-Control-Allow-Credentials"))
	require.Equal(t, "Origin", rr.Header().Get("Vary"))

	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/health", nil)
	req.Header.Set("Origin", "https://blocked.test")
	require.False(t, HandleCORS(rr, req))
	require.Empty(t, rr.Header().Get("Access-Control-Allow-Origin"))
	require.Equal(t, "true", rr.Header().Get("Access-Control-Allow-Credentials"))

	// Preflight OPTIONS.
	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodOptions, "/api/messages", nil)
	req.Header.Set("Origin", "https://allowed.test")
	req.Header.Set("Access-Control-Request-Method", "POST")
	req.Header.Set("Access-Control-Request-Headers", "authorization, content-type")
	require.True(t, HandleCORS(rr, req))
	require.Equal(t, http.StatusNoContent, rr.Code)
	require.Equal(t, "https://allowed.test", rr.Header().Get("Access-Control-Allow-Origin"))
	require.Equal(t, "authorization, content-type", rr.Header().Get("Access-Control-Allow-Headers"))
	require.Contains(t, rr.Header().Get("Access-Control-Allow-Methods"), "POST")
	require.Contains(t, rr.Header().Get("Vary"), "Access-Control-Request-Headers")
}

func TestRateLimiterBucketsWindowSweepAndConcurrency(t *testing.T) {
	now := time.Date(2026, 12, 20, 18, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	rl := NewRateLimiter(RateLimiterOptions{
		MaxEntries:    5,
		SweepInterval: 60 * time.Second,
		Now:           clock,
	})

	// Login bucket: 10 allowed, 11th rejected.
	for i := 0; i < RateLimitLogin; i++ {
		require.True(t, rl.AllowLogin("203.0.113.1"), "attempt %d", i+1)
	}
	require.False(t, rl.AllowLogin("203.0.113.1"))
	// Different IP still allowed.
	require.True(t, rl.AllowLogin("203.0.113.2"))
	// Polling bucket is independent of login bucket.
	require.True(t, rl.AllowPolling("GET:/api/health", "203.0.113.1"))

	// After 60s window expires, requests are allowed again and sweep reclaims expired entries.
	advance(60 * time.Second)
	require.Equal(t, 3, rl.Sweep(clock()))
	require.Equal(t, 0, rl.Len())
	require.True(t, rl.AllowLogin("203.0.113.1"))

	// Memory bound: adding more unique IPs than MaxEntries keeps map bounded.
	for i := 0; i < 25; i++ {
		rl.AllowDefault("GET:/api/test", "198.51.100."+string(rune('0'+i%10))+string(rune('a'+i)))
	}
	require.LessOrEqual(t, rl.Len(), 5)

	// Middleware returns exact 429 ThrottlerException JSON.
	mwRL := NewRateLimiter(RateLimiterOptions{Now: clock})
	handler := mwRL.Middleware("POST:/api/auth/login", 2, RateLimitWindow, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}))
	for i := 0; i < 2; i++ {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
		req.RemoteAddr = "172.18.0.2:1234"
		req.Header.Set("X-Forwarded-For", "203.0.113.9")
		handler.ServeHTTP(rr, req)
		require.Equal(t, http.StatusCreated, rr.Code)
	}
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
	req.RemoteAddr = "172.18.0.2:1234"
	req.Header.Set("X-Forwarded-For", "203.0.113.9")
	handler.ServeHTTP(rr, req)
	require.Equal(t, http.StatusTooManyRequests, rr.Code)
	var body map[string]any
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
	require.Equal(t, map[string]any{
		"statusCode": float64(429),
		"message":    "ThrottlerException: Too Many Requests",
		"error":      "ThrottlerException",
	}, body)

	// Concurrency + periodic sweep under -race.
	ctx, cancel := context.WithCancel(context.Background())
	concRL := NewRateLimiter(RateLimiterOptions{SweepInterval: 5 * time.Millisecond})
	concRL.StartPeriodicSweep(ctx)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				concRL.AllowDefault("GET:/api/messages", "203.0.113.10")
			}
		}(g)
	}
	wg.Wait()
	cancel()
}

func TestAuthGuardLoginAndLocalMCP(t *testing.T) {
	// No password required -> allowed, NOT marked authenticated.
	openGuard := NewAuthGuard(func() string { return "" })
	req := httptest.NewRequest(http.MethodPost, "/api/x", nil)
	req.Header.Set("Authorization", "Bearer arbitrary")
	authed, err := openGuard.Authenticate(req)
	require.NoError(t, err)
	require.False(t, IsAuthenticated(authed))

	// Password required.
	secret := strings.Repeat("a", 100)
	guard := NewAuthGuard(func() string { return secret })

	// Bearer token match.
	req = httptest.NewRequest(http.MethodGet, "/api/messages", nil)
	req.Header.Set("Authorization", "Bearer "+secret)
	authed, err = guard.Authenticate(req)
	require.NoError(t, err)
	require.True(t, IsAuthenticated(authed))

	// X-Agent-Password header match.
	req = httptest.NewRequest(http.MethodGet, "/api/messages", nil)
	req.Header.Set("X-Agent-Password", secret)
	authed, err = guard.Authenticate(req)
	require.NoError(t, err)
	require.True(t, IsAuthenticated(authed))

	// Cookie token match.
	req = httptest.NewRequest(http.MethodGet, "/api/messages", nil)
	req.AddCookie(&http.Cookie{Name: "fibe_agent_token", Value: secret})
	authed, err = guard.Authenticate(req)
	require.NoError(t, err)
	require.True(t, IsAuthenticated(authed))

	// Query token match (when allowed) and rejection (when query token disabled).
	req = httptest.NewRequest(http.MethodGet, "/api/uploads/foo.png?token="+secret, nil)
	authed, err = guard.Authenticate(req)
	require.NoError(t, err)
	require.True(t, IsAuthenticated(authed))
	_, err = guard.AuthenticateWithOptions(req, false)
	require.Error(t, err)

	// Repeated query token rejected (matches Fastify array query behavior).
	req = httptest.NewRequest(http.MethodGet, "/api/uploads/foo.png?token="+secret+"&token="+secret, nil)
	_, err = guard.Authenticate(req)
	require.Error(t, err)

	// Wrong Bearer does NOT fall back to valid query token.
	req = httptest.NewRequest(http.MethodGet, "/api/messages?token="+secret, nil)
	req.Header.Set("Authorization", "Bearer wrong")
	_, err = guard.Authenticate(req)
	require.Error(t, err)

	// Equal-length mismatches at start and end rejected.
	for _, bad := range []string{"b" + strings.Repeat("a", 99), strings.Repeat("a", 99) + "b"} {
		req = httptest.NewRequest(http.MethodGet, "/api/messages", nil)
		req.Header.Set("Authorization", "Bearer "+bad)
		_, err = guard.Authenticate(req)
		require.Error(t, err)
	}

	// Local MCP enforces loopback peer + password.
	req = httptest.NewRequest(http.MethodPost, "/api/local-tool-call", nil)
	req.RemoteAddr = "203.0.113.10:5555"
	req.Header.Set("Authorization", "Bearer "+secret)
	_, err = guard.ValidateLocalMCP(req)
	require.Error(t, err)
	var httpErr *HTTPError
	require.ErrorAs(t, err, &httpErr)
	require.Equal(t, http.StatusForbidden, httpErr.StatusCode)

	req.RemoteAddr = "127.0.0.1:5555"
	authed, err = guard.ValidateLocalMCP(req)
	require.NoError(t, err)
	require.True(t, IsAuthenticated(authed))

	// LoginHandler contract (201 Created, exact token = password, 400 non-string, 401 wrong password).
	h := LoginHandler(func() string { return "my-secret-password" })
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"password":"my-secret-password","extra":"ignored"}`)))
	require.Equal(t, http.StatusCreated, rr.Code)
	var loginResp LoginResult
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &loginResp))
	require.Equal(t, LoginResult{Success: true, Token: "my-secret-password"}, loginResp)

	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"password":"wrong"}`)))
	require.Equal(t, http.StatusUnauthorized, rr.Code)
	var errBody map[string]any
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &errBody))
	require.Equal(t, map[string]any{
		"statusCode": float64(401),
		"message":    "Invalid password",
		"error":      "UnauthorizedException",
	}, errBody)

	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"password":123}`)))
	require.Equal(t, http.StatusBadRequest, rr.Code)

	openH := LoginHandler(func() string { return "" })
	rr = httptest.NewRecorder()
	openH.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{}`)))
	require.Equal(t, http.StatusCreated, rr.Code)
	loginResp = LoginResult{}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &loginResp))
	require.Equal(t, LoginResult{Success: true, Message: "No authentication required"}, loginResp)
}

func TestWriteHTTPErrorExactEnvelopes(t *testing.T) {
	// 1. Special 409 stale_prompt -> bare {"error":"stale_prompt"} (no statusCode or message).
	rr := httptest.NewRecorder()
	WriteHTTPError(rr, http.StatusConflict, "stale_prompt")
	require.Equal(t, http.StatusConflict, rr.Code)
	require.Equal(t, `{"error":"stale_prompt"}`, rr.Body.String())

	// 2. Opaque 409 delivery conflict codes -> exact masked envelope without details.
	for _, code := range []string{"STORE_GENERATION_CHANGED", "REQUEST_ID_CONFLICT", "REQUEST_OUTCOME_UNKNOWN"} {
		rr = httptest.NewRecorder()
		WriteHTTPError(rr, http.StatusConflict, code, map[string]string{"messageId": "original-identity"})
		require.Equal(t, http.StatusConflict, rr.Code)
		require.Equal(t, `{"statusCode":409,"message":"Unknown error","error":"ConflictException"}`, rr.Body.String())
	}

	// 3. Validation array details takes first element.
	rr = httptest.NewRecorder()
	WriteHTTPError(rr, http.StatusBadRequest, "", []string{"field is required", "field must be string"})
	require.Equal(t, http.StatusBadRequest, rr.Code)
	require.Equal(t, `{"statusCode":400,"message":"field is required","error":"BadRequestException"}`, rr.Body.String())

	// 4. Unhandled internal error logs to stderr and returns generic 500.
	var stdout, stderr bytes.Buffer
	logger.SetWritersForTests(&stdout, &stderr)
	defer logger.SetWritersForTests(nil, nil)
	rr = httptest.NewRecorder()
	WriteError(rr, errors.New("database exploded"))
	require.Equal(t, http.StatusInternalServerError, rr.Code)
	require.Equal(t, `{"statusCode":500,"message":"Internal server error","error":"Internal Server Error"}`, rr.Body.String())
	require.Contains(t, stderr.String(), "database exploded")
}

func TestAuditServiceAndMiddleware(t *testing.T) {
	dir := t.TempDir()
	subDir := filepath.Join(dir, "nested-conv")
	audit := NewAuditServiceForDir(subDir)
	guard := NewAuthGuard(func() string { return "synthetic-private-token" })

	chain := guard.Middleware(AuditMiddleware(audit)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})))

	// GET is NOT audited.
	req := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	req.Header.Set("Authorization", "Bearer synthetic-private-token")
	rr := httptest.NewRecorder()
	chain.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)
	_, statErr := os.Stat(audit.LogPath())
	require.True(t, os.IsNotExist(statErr))

	// Rejected 401 POST is NOT audited.
	req = httptest.NewRequest(http.MethodPost, "/api/files", nil)
	rr = httptest.NewRecorder()
	chain.ServeHTTP(rr, req)
	require.Equal(t, http.StatusUnauthorized, rr.Code)
	_, statErr = os.Stat(audit.LogPath())
	require.True(t, os.IsNotExist(statErr))

	// Authenticated POST redacts token, %74oken, TOKEN, access_token while keeping view=tree.
	secret := "synthetic-private-token"
	rawURL := "/files?token=" + secret + "&%74oken=" + secret + "&TOKEN=" + secret + "&access_token=" + secret + "&view=tree"
	req = httptest.NewRequest(http.MethodPost, "http://localhost"+rawURL, nil)
	req.RequestURI = rawURL
	req.Header.Set("Authorization", "Bearer "+secret)
	rr = httptest.NewRecorder()
	chain.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)

	rawLog, err := os.ReadFile(audit.LogPath())
	require.NoError(t, err)
	require.NotContains(t, string(rawLog), secret)
	require.True(t, strings.HasSuffix(string(rawLog), "\n"))

	var entry map[string]any
	require.NoError(t, json.Unmarshal(bytes.TrimSpace(rawLog), &entry))
	require.Equal(t, "POST", entry["action"])
	require.Equal(t, "AuthenticatedUser", entry["actor"])
	require.Contains(t, entry["resource"], "view=tree")
	require.NotContains(t, entry, "details")

	// Open route with unvalidated Authorization header still logs actor=Anonymous.
	openDir := filepath.Join(dir, "open")
	openAudit := NewAuditServiceForDir(openDir)
	openGuard := NewAuthGuard(func() string { return "" })
	openChain := openGuard.Middleware(AuditMiddleware(openAudit)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})))
	req = httptest.NewRequest(http.MethodPatch, "/api/fibe-sync-settings", nil)
	req.Header.Set("Authorization", "Bearer arbitrary")
	openChain.ServeHTTP(httptest.NewRecorder(), req)
	rawOpen, err := os.ReadFile(openAudit.LogPath())
	require.NoError(t, err)
	entry = nil
	require.NoError(t, json.Unmarshal(bytes.TrimSpace(rawOpen), &entry))
	require.Equal(t, "Anonymous", entry["actor"])

	// Details are included when provided.
	openAudit.LogEvent("POST", "/uploads", "Anonymous", map[string]any{"filename": "test.png"})
	lines := strings.Split(strings.TrimSpace(mustReadFile(t, openAudit.LogPath())), "\n")
	require.Len(t, lines, 2)
	var second AuditEntry
	require.NoError(t, json.Unmarshal([]byte(lines[1]), &second))
	require.Equal(t, map[string]any{"filename": "test.png"}, second.Details)
}

func TestRenderIndexHTMLAndIndexServer(t *testing.T) {
	html := []byte(`<html><head></head><body>hello</body></html>`)

	// No prefix.
	t.Setenv("AGENT_BASE_PATH", "")
	require.Equal(t,
		`<html><head>`+"\n"+`    <base href="/" />`+"\n"+`    <script>window.__BASENAME__ = "";</script></head><body>hello</body></html>`,
		string(RenderIndexHTML(html, "")),
	)

	// X-Forwarded-Prefix with XSS characters sanitized.
	require.Equal(t,
		`<html><head>`+"\n"+`    <base href="/tab1/" />`+"\n"+`    <script>window.__BASENAME__ = "/tab1";</script></head><body>hello</body></html>`,
		string(RenderIndexHTML(html, `/tab1"><script>`[:5])),
	)
	require.Equal(t,
		`<html><head>`+"\n"+`    <base href="/tab1script/" />`+"\n"+`    <script>window.__BASENAME__ = "/tab1script";</script></head><body>hello</body></html>`,
		string(RenderIndexHTML(html, `/tab1"><script>`)),
	)

	// Trailing slash normalized cleanly.
	require.Equal(t,
		`<html><head>`+"\n"+`    <base href="/tab1/" />`+"\n"+`    <script>window.__BASENAME__ = "/tab1";</script></head><body>hello</body></html>`,
		string(RenderIndexHTML(html, "/tab1/")),
	)

	for raw, normalized := range map[string]string{
		"/": "", "//": "", "////": "", "///tab//a//": "/tab/a",
		"tab": "/tab", "tab/": "/tab", "/!//tab": "/tab",
	} {
		want := string(RenderIndexHTML(html, normalized))
		require.Equal(t, want, string(RenderIndexHTMLWithBasePath(html, "", raw)), raw)
		require.Equal(t, want, string(RenderIndexHTMLWithBasePath(html, raw, "/unused")), raw)
		require.NotContains(t, want, `<base href="//`)
		require.NotContains(t, want, `window.__BASENAME__ = "/"`)
	}

	// AGENT_BASE_PATH takes precedence over X-Forwarded-Prefix.
	t.Setenv("AGENT_BASE_PATH", "/tab2")
	require.Equal(t,
		`<html><head>`+"\n"+`    <base href="/tab2/" />`+"\n"+`    <script>window.__BASENAME__ = "/tab2";</script></head><body>hello</body></html>`,
		string(RenderIndexHTML(html, "/tab1")),
	)
	t.Setenv("AGENT_BASE_PATH", "")

	// ShouldServeIndex route exclusions.
	require.False(t, ShouldServeIndex("/api/health"))
	require.False(t, ShouldServeIndex("/ws"))
	require.False(t, ShouldServeIndex("/ws-terminal"))
	require.False(t, ShouldServeIndex("/assets/main.js"))
	require.False(t, ShouldServeIndex("/favicon.ico"))
	require.True(t, ShouldServeIndex("/"))
	require.True(t, ShouldServeIndex("/conversations/thread-1"))

	// IndexServer 404 when missing, then serves & caches when created.
	pubDir := t.TempDir()
	srv := NewIndexServer(pubDir)
	rr := httptest.NewRecorder()
	srv.ServeIndex(rr, httptest.NewRequest(http.MethodGet, "/", nil), nil)
	require.Equal(t, http.StatusNotFound, rr.Code)
	require.Equal(t, "Not Found", rr.Body.String())

	require.NoError(t, os.WriteFile(filepath.Join(pubDir, "index.html"), html, 0o644))
	rr = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/chat", nil)
	req.Header.Set("X-Forwarded-Prefix", "/agent-1")
	t.Setenv("TRUSTED_PROXY_CIDRS", "")
	req.RemoteAddr = "192.0.2.1:8000"
	req.Header.Set("X-Forwarded-For", "127.0.0.1")
	srv.ServeIndex(rr, req, nil)
	require.NotContains(t, rr.Body.String(), "/agent-1")
	rr = httptest.NewRecorder()
	t.Setenv("TRUSTED_PROXY_CIDRS", "192.0.2.1")
	srv.ServeIndex(rr, req, nil)
	require.Equal(t, http.StatusOK, rr.Code)
	require.Equal(t, "text/html", rr.Header().Get("Content-Type"))
	require.Contains(t, rr.Body.String(), `<base href="/agent-1/" />`)
	require.Contains(t, rr.Body.String(), `window.__BASENAME__ = "/agent-1";`)

	// Modify file on disk -> cached HTML is still served until ClearCache.
	require.NoError(t, os.WriteFile(filepath.Join(pubDir, "index.html"), []byte("<html><head></head><body>changed</body></html>"), 0o644))
	rr = httptest.NewRecorder()
	srv.ServeIndex(rr, httptest.NewRequest(http.MethodGet, "/chat", nil), nil)
	require.Contains(t, rr.Body.String(), "hello")

	srv.ClearCache()
	rr = httptest.NewRecorder()
	srv.ServeIndex(rr, httptest.NewRequest(http.MethodGet, "/chat", nil), nil)
	require.Contains(t, rr.Body.String(), "changed")
}

func mustReadFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	require.NoError(t, err)
	return string(b)
}

func TestExplicitAuthorizationNeverFallsBackToAmbientCredentials(t *testing.T) {
	guard := NewAuthGuard(func() string { return "valid" })
	for _, headers := range [][]string{{""}, {"Basic ignored"}, {"Bearer valid", "Bearer valid"}} {
		req := httptest.NewRequest(http.MethodGet, "/api/messages?token=valid", nil)
		req.Header.Set("X-Agent-Password", "valid")
		req.AddCookie(&http.Cookie{Name: "agent_token", Value: "valid"})
		for _, header := range headers {
			req.Header.Add("Authorization", header)
		}
		_, err := guard.Authenticate(req)
		require.Error(t, err)
	}
}

func TestLoginLimitRetainsWindowsAtCapacity(t *testing.T) {
	now := time.Now()
	rl := NewRateLimiter(RateLimiterOptions{MaxEntries: 2, Now: func() time.Time { return now }})
	require.True(t, rl.AllowLogin("client"))
	for i := 1; i < RateLimitLogin; i++ {
		require.True(t, rl.AllowLogin("client"))
	}
	now = now.Add(time.Second)
	require.True(t, rl.AllowDefault("route", "first"))
	require.True(t, rl.AllowDefault("route", "second"))
	require.False(t, rl.AllowLogin("client"))
	require.True(t, rl.AllowLogin("other"))
	ok, _, retry := rl.Allow(loginBucket, "new", RateLimitLogin, RateLimitWindow)
	require.False(t, ok)
	require.Equal(t, 2, rl.Len())
	now = retry
	require.True(t, rl.AllowLogin("new"))
}

func TestLoginForwardingTrustIsExplicit(t *testing.T) {
	for _, trusted := range []string{"", "172.18.0.2/32"} {
		t.Setenv("TRUSTED_PROXY_CIDRS", trusted)
		rl := NewRateLimiter()
		handler := rl.Middleware(loginBucket, 1, RateLimitWindow, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
		check := func(client string) int {
			req := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
			req.RemoteAddr = "172.18.0.2:5012"
			req.Header.Set("X-Forwarded-For", client)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, req)
			return response.Code
		}
		require.Equal(t, http.StatusNoContent, check("192.0.2.1"))
		expected := http.StatusTooManyRequests
		if trusted != "" {
			expected = http.StatusNoContent
		}
		require.Equal(t, expected, check("192.0.2.2"))
		require.Equal(t, http.StatusTooManyRequests, check("192.0.2.1"))
	}
}

func TestAbsoluteFormAPIRequestsUseSameParameterLimits(t *testing.T) {
	h := URLValidationMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	for _, base := range []string{"", "http://example.test"} {
		for length, want := range map[int]int{MaxParamLength: http.StatusNoContent, MaxParamLength + 1: http.StatusRequestURITooLong} {
			req := httptest.NewRequest(http.MethodGet, base+"/api/items/"+strings.Repeat("x", length)+"?query=1", nil)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			require.Equal(t, want, w.Code)
		}
	}
}
