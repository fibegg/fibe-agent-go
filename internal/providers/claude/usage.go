package claude

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/provider"
	"github.com/fibegg/fibe-agent-go/internal/types"
)

const (
	defaultClaudeProbeModel    = "claude-haiku-4-5"
	defaultAnthropicMessagesEP = "https://api.anthropic.com/v1/messages"
)

var (
	sevenDayIDs = []string{
		"seven_day",
		"seven_day_opus",
		"seven_day_sonnet",
		"seven_day_overage_included",
	}

	sevenDayHeaderPrefixes = []string{
		"7d",
		"7d_opus",
		"7d-opus",
		"7d_sonnet",
		"7d-sonnet",
		"7d_overage_included",
		"7d-overage-included",
	}

	knownClaudePlans = map[string]string{
		"free":       "Claude Free",
		"pro":        "Claude Pro",
		"max":        "Claude Max",
		"team":       "Claude Team",
		"enterprise": "Claude Enterprise",
	}

	claudePlanPrefixRe = regexp.MustCompile(`^claude[\s_-]+`)
)

func isSevenDayID(v string) bool {
	for _, id := range sevenDayIDs {
		if v == id {
			return true
		}
	}
	return false
}

// ClaudePlanLabel maps a Claude subscriptionType value into its display label.
func ClaudePlanLabel(raw any) *string {
	s, ok := raw.(string)
	if !ok {
		return nil
	}
	normalized := claudePlanPrefixRe.ReplaceAllString(strings.ToLower(strings.TrimSpace(s)), "")
	label, exists := knownClaudePlans[normalized]
	if !exists {
		return nil
	}
	return &label
}

func moreConstrainingWindow(candidate types.UsageWindow, prev *types.UsageWindow) bool {
	if prev == nil {
		return true
	}
	candRej := candidate.Status == "rejected" || candidate.RemainingPercent <= 0
	prevRej := prev.Status == "rejected" || prev.RemainingPercent <= 0
	if candRej != prevRej {
		return candRej
	}
	if candidate.RemainingPercent != prev.RemainingPercent {
		return candidate.RemainingPercent < prev.RemainingPercent
	}
	return prev.ResetsAt == nil && candidate.ResetsAt != nil
}

// ClaudeRateLimits parses passive Claude SDK rate_limit_event payloads into a ProviderUsageSnapshot.
func ClaudeRateLimits(value any) *types.ProviderUsageSnapshot {
	return claudeRateLimitsAt(value, time.Now().UnixMilli())
}

func claudeRateLimitsAt(value any, nowMs int64) *types.ProviderUsageSnapshot {
	limits := provider.AsRecord(value)
	unified := provider.AsRecord(limits["unifiedWindows"])

	winMap := make(map[string]types.UsageWindow, 2)
	var winOrder []string
	setWindow := func(id string, w types.UsageWindow) {
		if prev, exists := winMap[id]; exists {
			if !moreConstrainingWindow(w, &prev) {
				return
			}
			winMap[id] = w
			return
		}
		winOrder = append(winOrder, id)
		winMap[id] = w
	}

	consider := func(minutes int64, windowID string, candidates []map[string]any) {
		for _, w := range candidates {
			status := provider.WindowStatus(w["status"])
			used, ok := provider.NumericFloat(w["utilization"])
			if !ok && status == "rejected" {
				used = 1
				ok = true
			}
			if !ok {
				continue
			}
			parsed := provider.BuildUsageWindow(
				minutes,
				used*100,
				provider.EpochSeconds(w["resetsAt"]),
				status,
				windowID,
			)
			setWindow(windowID, parsed)
		}
	}

	fiveHourCandidates := []map[string]any{provider.AsRecord(unified["five_hour"])}
	if rt, _ := limits["rateLimitType"].(string); rt == "five_hour" {
		fiveHourCandidates = append(fiveHourCandidates, limits)
	}
	consider(300, "five_hour", fiveHourCandidates)

	sevenDayCandidates := make([]map[string]any, 0, len(sevenDayIDs)+1)
	for _, id := range sevenDayIDs {
		sevenDayCandidates = append(sevenDayCandidates, provider.AsRecord(unified[id]))
	}
	if rt, _ := limits["rateLimitType"].(string); isSevenDayID(rt) {
		sevenDayCandidates = append(sevenDayCandidates, limits)
	}
	consider(10080, "seven_day", sevenDayCandidates)

	overageStatus := provider.WindowStatus(limits["overageStatus"])
	isUsingOverageVal, hasIsUsingOverage := limits["isUsingOverage"].(bool)
	overageInUseVal, hasOverageInUse := limits["overageInUse"].(bool)
	usingOverage := (hasIsUsingOverage && isUsingOverageVal) || (hasOverageInUse && overageInUseVal)

	if len(winMap) == 0 && overageStatus == "" && !hasIsUsingOverage && !hasOverageInUse {
		return nil
	}

	windows := make([]types.UsageWindow, 0, len(winOrder))
	for _, id := range winOrder {
		windows = append(windows, winMap[id])
	}

	snap := provider.NewUsageSnapshot("claude-code", "oauth")
	snap.Kind = "subscription"
	snap.Windows = windows
	if overageStatus != "" {
		st := overageStatus
		snap.OverageStatus = &st
	}
	snap.UsingOverage = usingOverage
	rolled := provider.ApplyWindowRollover(snap, nowMs)
	return &rolled
}

func headerLookup(headers http.Header, name string) (string, bool) {
	if headers == nil {
		return "", false
	}
	lower := strings.ToLower(name)
	for k, vals := range headers {
		if strings.ToLower(k) == lower && len(vals) > 0 {
			return vals[0], true
		}
	}
	return "", false
}

// ClaudeRateLimitHeaders parses Anthropic anthropic-ratelimit-unified-* response headers.
func ClaudeRateLimitHeaders(headers http.Header) *types.ProviderUsageSnapshot {
	return claudeRateLimitHeadersAt(headers, time.Now().UnixMilli())
}

func claudeRateLimitHeadersAt(headers http.Header, nowMs int64) *types.ProviderUsageSnapshot {
	get := func(name string) string {
		v, _ := headerLookup(headers, name)
		return v
	}

	winMap := make(map[string]types.UsageWindow, 2)
	var winOrder []string
	setWindow := func(id string, w types.UsageWindow) {
		if prev, exists := winMap[id]; exists {
			if !moreConstrainingWindow(w, &prev) {
				return
			}
			winMap[id] = w
			return
		}
		winOrder = append(winOrder, id)
		winMap[id] = w
	}

	claim := get("anthropic-ratelimit-unified-representative-claim")
	topStatus := provider.WindowStatus(get("anthropic-ratelimit-unified-status"))
	topReset := provider.EpochSeconds(get("anthropic-ratelimit-unified-reset"))

	addHeaderBucket := func(prefix string, minutes int64, windowID string, matchesClaim bool) {
		status := provider.WindowStatus(get("anthropic-ratelimit-unified-" + prefix + "-status"))
		if status == "" && matchesClaim {
			status = topStatus
		}
		used, ok := provider.NumericFloat(get("anthropic-ratelimit-unified-" + prefix + "-utilization"))
		if !ok && status == "rejected" {
			used = 1
			ok = true
		}
		if !ok {
			return
		}
		resetsAt := provider.EpochSeconds(get("anthropic-ratelimit-unified-" + prefix + "-reset"))
		if resetsAt == nil && matchesClaim {
			resetsAt = topReset
		}
		parsed := provider.BuildUsageWindow(minutes, used*100, resetsAt, status, windowID)
		setWindow(windowID, parsed)
	}

	addHeaderBucket("5h", 300, "five_hour", claim == "five_hour")
	claimIsSevenDay := isSevenDayID(claim)
	for _, prefix := range sevenDayHeaderPrefixes {
		addHeaderBucket(prefix, 10080, "seven_day", claimIsSevenDay)
	}

	overageStatus := provider.WindowStatus(get("anthropic-ratelimit-unified-overage-status"))
	overageInUseVal, hasOverageInUse := headerLookup(headers, "anthropic-ratelimit-unified-overage-in-use")
	usingOverage := overageInUseVal == "true"

	if len(winMap) == 0 && overageStatus == "" && !hasOverageInUse {
		return nil
	}

	windows := make([]types.UsageWindow, 0, len(winOrder))
	for _, id := range winOrder {
		windows = append(windows, winMap[id])
	}

	snap := provider.NewUsageSnapshot("claude-code", "oauth")
	snap.Kind = "subscription"
	snap.Windows = windows
	if overageStatus != "" {
		st := overageStatus
		snap.OverageStatus = &st
	}
	snap.UsingOverage = usingOverage
	rolled := provider.ApplyWindowRollover(snap, nowMs)
	return &rolled
}

// OAuthUsageOptions configures FetchClaudeOAuthUsage.
type OAuthUsageOptions struct {
	Model      string
	Timeout    time.Duration
	Endpoint   string
	HTTPClient *http.Client
}

var errRedirectDisabled = errors.New("redirects are disabled")

func defaultOAuthHTTPClient() *http.Client {
	return &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errRedirectDisabled
		},
	}
}

// FetchClaudeOAuthUsage probes Anthropic's /v1/messages endpoint using an OAuth token
// and extracts unified rate-limit headers (retrying with opts.Model on HTTP 404).
func FetchClaudeOAuthUsage(ctx context.Context, token string, opts *OAuthUsageOptions) *types.ProviderUsageSnapshot {
	trimmed := strings.TrimSpace(token)
	if trimmed == "" {
		return nil
	}
	timeout := 3800 * time.Millisecond
	endpoint := defaultAnthropicMessagesEP
	var client *http.Client
	var extraModel string
	if opts != nil {
		if opts.Timeout > 0 {
			timeout = opts.Timeout
		}
		if opts.Endpoint != "" {
			endpoint = opts.Endpoint
		}
		client = opts.HTTPClient
		extraModel = strings.TrimSpace(opts.Model)
	}
	if client == nil {
		client = defaultOAuthHTTPClient()
	}

	deadline := time.Now().Add(timeout)
	candidateModels := []string{defaultClaudeProbeModel}
	if extraModel != "" && extraModel != defaultClaudeProbeModel {
		candidateModels = append(candidateModels, extraModel)
	}

	for i, model := range candidateModels {
		remaining := time.Until(deadline)
		if remaining < 250*time.Millisecond {
			break
		}
		reqCtx, cancel := context.WithTimeout(ctx, remaining)
		bodyBytes, err := json.Marshal(map[string]any{
			"model":      model,
			"max_tokens": 1,
			"messages": []map[string]string{
				{"role": "user", "content": "."},
			},
		})
		if err != nil {
			cancel()
			return nil
		}
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
		if err != nil {
			cancel()
			return nil
		}
		req.Header.Set("Authorization", "Bearer "+trimmed)
		req.Header.Set("anthropic-version", "2023-06-01")
		req.Header.Set("anthropic-beta", "oauth-2025-04-20,claude-code-20250219")
		req.Header.Set("content-type", "application/json")
		req.Header.Set("user-agent", "claude-code/2.1.0")

		resp, err := client.Do(req)
		if err != nil {
			cancel()
			return nil
		}

		parsed := ClaudeRateLimitHeaders(resp.Header)
		if parsed != nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			cancel()
			return parsed
		}

		if resp.StatusCode == http.StatusUnauthorized {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			cancel()
			snap := provider.NewUsageSnapshot("claude-code", "oauth")
			snap.Status = "auth_required"
			norm := provider.NormalizeUsage(snap)
			return &norm
		}

		if resp.StatusCode == http.StatusForbidden {
			rawBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
			_ = resp.Body.Close()
			cancel()
			var decoded any
			if json.Unmarshal(rawBody, &decoded) == nil {
				bodyRec := provider.AsRecord(decoded)
				errRec := provider.AsRecord(bodyRec["error"])
				if errRec["type"] == "authentication_error" {
					snap := provider.NewUsageSnapshot("claude-code", "oauth")
					snap.Status = "auth_required"
					norm := provider.NormalizeUsage(snap)
					return &norm
				}
			}
			return nil
		}

		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		cancel()

		if resp.StatusCode == http.StatusNotFound && i+1 < len(candidateModels) {
			continue
		}
		return nil
	}
	return nil
}

// ClaudeAuthUsage converts the JSON output of `claude auth status` into a ProviderUsageSnapshot,
// preserving cached OAuth windows when available.
func ClaudeAuthUsage(payload any, cached *types.ProviderUsageSnapshot) types.ProviderUsageSnapshot {
	status := provider.AsRecord(payload)
	planLabel := ClaudePlanLabel(status["subscriptionType"])
	authMethod, _ := status["authMethod"].(string)
	switch strings.ToLower(authMethod) {
	case "api_key", "apikey", "api-key", "console":
		snap := provider.NewUsageSnapshot("claude-code", "api_key")
		if loggedIn, ok := status["loggedIn"].(bool); ok && !loggedIn {
			snap.Status = "auth_required"
		} else {
			snap.Status = "healthy"
		}
		return provider.NormalizeUsage(snap)
	}

	loggedInVal, hasLoggedIn := status["loggedIn"].(bool)
	if hasLoggedIn && !loggedInVal {
		snap := provider.NewUsageSnapshot("claude-code", "oauth")
		snap.Status = "auth_required"
		return provider.NormalizeUsage(snap)
	}

	if cached != nil && cached.AuthMode == "oauth" && (cached.Kind == "subscription" || !(hasLoggedIn && loggedInVal)) {
		cloned := *cached
		if len(cached.Windows) > 0 {
			cloned.Windows = append([]types.UsageWindow(nil), cached.Windows...)
		} else {
			cloned.Windows = []types.UsageWindow{}
		}
		if planLabel != nil {
			cloned.PlanLabel = planLabel
		}
		cloned.ObservedAt = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
		if hasLoggedIn && loggedInVal && cloned.Status == "auth_required" {
			cloned.Status = "healthy"
			return provider.NormalizeUsage(cloned)
		}
		return cloned
	}

	snap := provider.NewUsageSnapshot("claude-code", "oauth")
	if planLabel != nil {
		snap.Kind = "subscription"
		snap.PlanLabel = planLabel
	} else {
		snap.Kind = "status_only"
	}
	if hasLoggedIn && loggedInVal {
		snap.Status = "healthy"
	} else {
		snap.Status = "unknown"
	}
	return provider.NormalizeUsage(snap)
}
