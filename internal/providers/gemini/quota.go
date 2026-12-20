package gemini

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/provider"
	"github.com/fibegg/fibe-agent-go/internal/types"
)

var (
	quotaEndpointURL = "https://cloudcode-pa.googleapis.com/v1internal:retrieveUserQuota"
	quotaHTTPClient  = &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("redirects are disabled")
		},
	}
	planLabelRe = regexp.MustCompile(`(?i)^[a-z0-9][a-z0-9 _.-]{0,40}$`)
)

func firstNonNil(vals ...any) any {
	for _, v := range vals {
		if v != nil {
			return v
		}
	}
	return nil
}

// GoogleQuotaUsage parses Google Code Assist / Antigravity quota payloads into a ProviderUsageSnapshot.
func GoogleQuotaUsage(payload any, providerName string) types.ProviderUsageSnapshot {
	root := provider.AsRecord(payload)
	rawQuota := firstNonNil(root["quota"], root["usage"])
	quota := provider.AsRecord(rawQuota)
	buckets := firstNonNil(
		root["buckets"],
		root["quotaBuckets"],
		root["quota_buckets"],
		quota["buckets"],
		quota["quotaBuckets"],
		quota["quota_buckets"],
		rawQuota,
	)

	type bucketEntry struct {
		key string
		val any
	}
	var entries []bucketEntry
	switch b := buckets.(type) {
	case []any:
		entries = make([]bucketEntry, 0, len(b))
		for i, item := range b {
			entries = append(entries, bucketEntry{key: strconv.Itoa(i), val: item})
		}
	case map[string]any:
		keys := make([]string, 0, len(b))
		for k := range b {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		entries = make([]bucketEntry, 0, len(keys))
		for _, k := range keys {
			entries = append(entries, bucketEntry{key: k, val: b[k]})
		}
	}

	windowsByID := make(map[string]types.UsageWindow)
	var windowOrder []string

	for _, entry := range entries {
		bucket := provider.AsRecord(entry.val)
		used, hasUsed := provider.NumericFloat(firstNonNil(bucket["usedPercent"], bucket["used_percent"]))
		fraction, hasFraction := provider.NumericFloat(firstNonNil(bucket["remainingFraction"], bucket["remaining_fraction"]))
		remaining, hasRemaining := provider.NumericFloat(firstNonNil(bucket["remainingPercent"], bucket["remaining_percent"]))
		limit, hasLimit := provider.NumericFloat(firstNonNil(bucket["limit"], bucket["total"]))
		count, hasCount := provider.NumericFloat(firstNonNil(bucket["remainingAmount"], bucket["remaining_amount"]))

		var usage float64
		hasUsage := false
		switch {
		case hasUsed:
			usage = used
			hasUsage = true
		case hasFraction:
			usage = (1 - fraction) * 100
			hasUsage = true
		case hasRemaining:
			usage = 100 - remaining
			hasUsage = true
		case hasLimit && limit > 0 && hasCount:
			usage = 100 * (1 - count/limit)
			hasUsage = true
		}

		status := provider.WindowStatus(bucket["status"])
		if !hasUsage && status != "rejected" {
			continue
		}

		duration, hasDuration := provider.NumericFloat(firstNonNil(
			bucket["windowMinutes"],
			bucket["window_minutes"],
			bucket["windowDurationMins"],
		))
		seconds, hasSeconds := provider.NumericFloat(firstNonNil(
			bucket["windowSeconds"],
			bucket["window_seconds"],
			bucket["windowDurationSeconds"],
		))

		idRaw := firstNonNil(
			bucket["windowId"],
			bucket["window_id"],
			bucket["id"],
			bucket["period"],
			entry.key,
		)
		idStr, _ := idRaw.(string)

		var minutes float64
		hasMinutes := false
		switch {
		case hasDuration:
			minutes = duration
			hasMinutes = true
		case hasSeconds:
			minutes = seconds / 60
			hasMinutes = true
		case idStr == "five_hour" || idStr == "5h":
			minutes = 300
			hasMinutes = true
		case idStr == "seven_day" || idStr == "7d":
			minutes = 10080
			hasMinutes = true
		case idStr == "daily" || idStr == "24h" || providerName == "gemini":
			minutes = 1440
			hasMinutes = true
		}
		if !hasMinutes || minutes < 1 {
			continue
		}

		resetRaw := firstNonNil(
			bucket["resetTime"],
			bucket["reset_time"],
			bucket["resets_at"],
			bucket["resetsAt"],
			bucket["resetAt"],
		)
		resetsAt := provider.ISODate(resetRaw)
		if resetsAt == nil {
			resetsAt = provider.EpochSeconds(resetRaw)
		}

		usedPct := 100.0
		if hasUsage {
			usedPct = usage
		}

		win := provider.BuildUsageWindow(int64(math.Trunc(minutes)), usedPct, resetsAt, status, "")
		prev, exists := windowsByID[win.ID]
		if !exists {
			windowOrder = append(windowOrder, win.ID)
			windowsByID[win.ID] = win
		} else if (win.Status == "rejected" && prev.Status != "rejected") ||
			((win.Status == prev.Status || prev.Status != "rejected") && win.RemainingPercent < prev.RemainingPercent) {
			windowsByID[win.ID] = win
		}
	}

	windows := make([]types.UsageWindow, 0, len(windowOrder))
	for _, id := range windowOrder {
		windows = append(windows, windowsByID[id])
	}

	tier := firstNonNil(root["tier"], root["plan"], root["userTier"], quota["tier"])
	var tierName any
	if s, ok := tier.(string); ok {
		tierName = s
	} else {
		tierObj := provider.AsRecord(tier)
		tierName = firstNonNil(tierObj["displayName"], tierObj["name"])
	}
	var planLabel *string
	if s, ok := tierName.(string); ok && planLabelRe.MatchString(s) {
		val := s
		planLabel = &val
	}

	snap := provider.NewUsageSnapshot(providerName, "oauth")
	if len(windows) > 0 {
		snap.Kind = "subscription"
	} else {
		snap.Kind = "status_only"
	}
	snap.PlanLabel = planLabel
	if loggedIn, ok := root["loggedIn"].(bool); ok && !loggedIn {
		snap.Status = "auth_required"
	} else if authenticated, ok := root["authenticated"].(bool); ok && !authenticated {
		snap.Status = "auth_required"
	} else if len(windows) > 0 {
		snap.Status = "healthy"
	} else {
		snap.Status = "unknown"
	}
	snap.Windows = windows
	return snap
}

// FetchGeminiQuota queries Google's Cloud Code internal quota endpoint with a 4s timeout.
func FetchGeminiQuota(ctx context.Context, credentials any, project string) types.ProviderUsageSnapshot {
	if ctx == nil {
		ctx = context.Background()
	}
	creds := provider.AsRecord(credentials)
	accessToken, ok := creds["access_token"].(string)
	if !ok || strings.TrimSpace(accessToken) == "" {
		return GoogleQuotaUsage(nil, "gemini")
	}
	if expiry, ok := provider.NumericFloat(creds["expiry_date"]); ok {
		if expiry <= float64(time.Now().UnixMilli()) {
			return GoogleQuotaUsage(nil, "gemini")
		}
	}

	bodyPayload := map[string]any{}
	if project != "" {
		bodyPayload["project"] = project
	}
	bodyBytes, err := json.Marshal(bodyPayload)
	if err != nil {
		return GoogleQuotaUsage(nil, "gemini")
	}

	reqCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, quotaEndpointURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return GoogleQuotaUsage(nil, "gemini")
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Type", "application/json")

	resp, err := quotaHTTPClient.Do(req)
	if err != nil {
		return GoogleQuotaUsage(nil, "gemini")
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return GoogleQuotaUsage(nil, "gemini")
	}
	var parsed any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1024*1024)).Decode(&parsed); err != nil {
		return GoogleQuotaUsage(nil, "gemini")
	}
	return GoogleQuotaUsage(parsed, "gemini")
}
