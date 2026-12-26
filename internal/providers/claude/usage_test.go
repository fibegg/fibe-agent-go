package claude

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestClaudePlanLabel(t *testing.T) {
	require.Equal(t, "Claude Max", *ClaudePlanLabel("max"))
	require.Equal(t, "Claude Pro", *ClaudePlanLabel("Claude Pro"))
	require.Equal(t, "Claude Enterprise", *ClaudePlanLabel("claude_enterprise"))
	require.Equal(t, "Claude Team", *ClaudePlanLabel("  claude-team "))
	require.Equal(t, "Claude Free", *ClaudePlanLabel("free"))
	require.Nil(t, ClaudePlanLabel("unknown"))
	require.Nil(t, ClaudePlanLabel(123))
}

func TestClaudeRateLimitsAndRollover(t *testing.T) {
	const futureSec = 2_000_000_000
	const resetISO = "2033-05-18T03:33:20.000Z"

	weekly := ClaudeRateLimits(map[string]any{
		"unifiedWindows": map[string]any{
			"seven_day": map[string]any{
				"utilization": 0.824,
				"resetsAt":    futureSec,
			},
		},
		"overageStatus":  "allowed",
		"isUsingOverage": true,
	})
	require.NotNil(t, weekly)
	require.Equal(t, "subscription", weekly.Kind)
	require.True(t, weekly.UsingOverage)
	require.NotNil(t, weekly.OverageStatus)
	require.Equal(t, "allowed", *weekly.OverageStatus)
	require.Len(t, weekly.Windows, 1)
	require.Equal(t, "seven_day", weekly.Windows[0].ID)
	require.Equal(t, 82.4, weekly.Windows[0].UsedPercent)
	require.Equal(t, 17.6, weekly.Windows[0].RemainingPercent)
	require.NotNil(t, weekly.Windows[0].ResetsAt)
	require.Equal(t, resetISO, *weekly.Windows[0].ResetsAt)

	combined := ClaudeRateLimits(map[string]any{
		"unifiedWindows": map[string]any{
			"five_hour": map[string]any{"utilization": 0.32},
		},
		"rateLimitType": "seven_day",
		"utilization":   1.0,
		"status":        "rejected",
		"resetsAt":      futureSec,
	})
	require.NotNil(t, combined)
	require.Len(t, combined.Windows, 2)
	require.Equal(t, "five_hour", combined.Windows[0].ID)
	require.Equal(t, 32.0, combined.Windows[0].UsedPercent)
	require.Nil(t, combined.Windows[0].ResetsAt)
	require.Equal(t, "seven_day", combined.Windows[1].ID)
	require.Equal(t, "rejected", combined.Windows[1].Status)
	require.Equal(t, 0.0, combined.Windows[1].RemainingPercent)

	// Unknown rateLimitType with no windows or overage flags returns nil.
	require.Nil(t, ClaudeRateLimits(map[string]any{
		"rateLimitType": "overage",
		"utilization":   1.0,
	}))

	// Exact boundary rollover resets expired five_hour while keeping live seven_day.
	resetTime, err := time.Parse(time.RFC3339Nano, resetISO)
	require.NoError(t, err)
	rolled := claudeRateLimitsAt(map[string]any{
		"unifiedWindows": map[string]any{
			"five_hour": map[string]any{
				"utilization": 0.95,
				"resetsAt":    futureSec,
				"status":      "allowed_warning",
			},
			"seven_day": map[string]any{
				"utilization": 0.25,
				"resetsAt":    futureSec + 1,
			},
		},
	}, resetTime.UnixMilli())
	require.NotNil(t, rolled)
	require.Equal(t, "healthy", rolled.Status)
	require.NotNil(t, rolled.PrimaryWindowID)
	require.Equal(t, "seven_day", *rolled.PrimaryWindowID)
	require.Equal(t, 0.0, rolled.Windows[0].UsedPercent)
	require.Equal(t, 100.0, rolled.Windows[0].RemainingPercent)
	require.Equal(t, "allowed", rolled.Windows[0].Status)
	require.Nil(t, rolled.Windows[0].ResetsAt)
	require.Equal(t, 25.0, rolled.Windows[1].UsedPercent)
}

func TestClaudeRateLimitHeaders(t *testing.T) {
	const futureSec = "2000000000"
	const resetISO = "2033-05-18T03:33:20.000Z"

	// Weekly-only headers (lowercase map literal tests case-insensitive lookup).
	weeklyOnly := ClaudeRateLimitHeaders(http.Header{
		"anthropic-ratelimit-unified-7d-utilization": {"0.97"},
		"anthropic-ratelimit-unified-7d-reset":       {futureSec},
		"anthropic-ratelimit-unified-7d-status":      {"allowed_warning"},
		"anthropic-ratelimit-unified-overage-status": {"rejected"},
	})
	require.NotNil(t, weeklyOnly)
	require.Equal(t, "subscription", weeklyOnly.Kind)
	require.Equal(t, "warning", weeklyOnly.Status)
	require.NotNil(t, weeklyOnly.PrimaryWindowID)
	require.Equal(t, "seven_day", *weeklyOnly.PrimaryWindowID)
	require.Len(t, weeklyOnly.Windows, 1)
	require.Equal(t, 97.0, weeklyOnly.Windows[0].UsedPercent)
	require.Equal(t, 3.0, weeklyOnly.Windows[0].RemainingPercent)
	require.Equal(t, resetISO, *weeklyOnly.Windows[0].ResetsAt)

	// Picks more constraining 7d variant (7d-sonnet vs 7d).
	multi7d := ClaudeRateLimitHeaders(http.Header{
		"Anthropic-Ratelimit-Unified-7d-Utilization":        {"0.2"},
		"Anthropic-Ratelimit-Unified-7d-Sonnet-Utilization": {"0.85"},
		"Anthropic-Ratelimit-Unified-Overage-In-Use":        {"true"},
	})
	require.NotNil(t, multi7d)
	require.True(t, multi7d.UsingOverage)
	require.Len(t, multi7d.Windows, 1)
	require.Equal(t, 85.0, multi7d.Windows[0].UsedPercent)
}

func TestFetchClaudeOAuthUsage(t *testing.T) {
	var calls atomic.Int32
	var seenModels []string
	var seenBeta, seenAuth string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		seenBeta = r.Header.Get("anthropic-beta")
		seenAuth = r.Header.Get("Authorization")
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		seenModels = append(seenModels, body.Model)

		if n == 1 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("anthropic-ratelimit-unified-5h-utilization", "0.58")
		w.Header().Set("anthropic-ratelimit-unified-5h-reset", "2000000000")
		w.Header().Set("anthropic-ratelimit-unified-5h-status", "allowed")
		w.Header().Set("anthropic-ratelimit-unified-7d-utilization", "0.96")
		w.Header().Set("anthropic-ratelimit-unified-7d-reset", "2000000000")
		w.Header().Set("anthropic-ratelimit-unified-7d-status", "allowed_warning")
		w.Header().Set("anthropic-ratelimit-unified-overage-status", "rejected")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"msg_fixture"}`))
	}))
	defer srv.Close()

	snap := FetchClaudeOAuthUsage(context.Background(), "fixture-oauth-token", &OAuthUsageOptions{
		Model:    "claude-sonnet-4-6",
		Endpoint: srv.URL,
	})
	require.NotNil(t, snap)
	require.Equal(t, []string{"claude-haiku-4-5", "claude-sonnet-4-6"}, seenModels)
	require.Equal(t, "Bearer fixture-oauth-token", seenAuth)
	require.Equal(t, "oauth-2025-04-20,claude-code-20250219", seenBeta)
	require.Equal(t, "subscription", snap.Kind)
	require.Equal(t, "warning", snap.Status)
	require.Equal(t, "seven_day", *snap.PrimaryWindowID)
	require.Len(t, snap.Windows, 2)

	// 401 -> auth_required.
	srv401 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv401.Close()
	unauth := FetchClaudeOAuthUsage(context.Background(), "bad-token", &OAuthUsageOptions{Endpoint: srv401.URL})
	require.NotNil(t, unauth)
	require.Equal(t, "auth_required", unauth.Status)

	// 403 with authentication_error -> auth_required; other 403 -> nil.
	srv403Auth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"type":"authentication_error"}}`))
	}))
	defer srv403Auth.Close()
	forbidAuth := FetchClaudeOAuthUsage(context.Background(), "bad-token", &OAuthUsageOptions{Endpoint: srv403Auth.URL})
	require.NotNil(t, forbidAuth)
	require.Equal(t, "auth_required", forbidAuth.Status)

	srv403Other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"type":"permission_error"}}`))
	}))
	defer srv403Other.Close()
	require.Nil(t, FetchClaudeOAuthUsage(context.Background(), "tok", &OAuthUsageOptions{Endpoint: srv403Other.URL}))

	// Redirects are refused.
	srvRedir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL, http.StatusFound)
	}))
	defer srvRedir.Close()
	require.Nil(t, FetchClaudeOAuthUsage(context.Background(), "tok", &OAuthUsageOptions{Endpoint: srvRedir.URL}))
}

func TestClaudeAuthUsageRechecksCachedRestrictionsAfterLogin(t *testing.T) {
	for used, want := range map[float64]string{0.25: "healthy", 0.9: "warning", 1: "exhausted"} {
		cached := ClaudeRateLimits(map[string]any{"rateLimitType": "five_hour", "utilization": used, "resetsAt": 2_000_000_000})
		cached.Status = "auth_required"
		require.Equal(t, "auth_required", ClaudeAuthUsage(map[string]any{}, cached).Status)
		require.Equal(t, "auth_required", ClaudeAuthUsage(map[string]any{"loggedIn": false}, cached).Status)
		got := ClaudeAuthUsage(map[string]any{"loggedIn": true}, cached)
		require.Equal(t, want, got.Status)
		require.Equal(t, cached.Windows, got.Windows)
		require.Equal(t, "auth_required", cached.Status)
	}
}

func TestClaudeAuthUsage(t *testing.T) {
	apiSnap := ClaudeAuthUsage(map[string]any{"authMethod": "api_key", "loggedIn": true}, nil)
	require.Equal(t, "api_key", apiSnap.AuthMode)
	require.Equal(t, "healthy", apiSnap.Status)

	loggedOut := ClaudeAuthUsage(map[string]any{"loggedIn": false}, nil)
	require.Equal(t, "auth_required", loggedOut.Status)

	cached := ClaudeRateLimits(map[string]any{
		"rateLimitType": "five_hour",
		"utilization":   0.4,
		"resetsAt":      2_000_000_000,
	})
	preserved := ClaudeAuthUsage(map[string]any{
		"loggedIn":         true,
		"authMethod":       "claude.ai",
		"subscriptionType": "max",
	}, cached)
	require.NotNil(t, preserved.PlanLabel)
	require.Equal(t, "Claude Max", *preserved.PlanLabel)
	require.Equal(t, cached.Windows, preserved.Windows)
}
