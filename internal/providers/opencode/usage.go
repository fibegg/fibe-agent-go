package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/provider"
	"github.com/fibegg/fibe-agent-go/internal/types"
)

const (
	usageProbeTimeout = 4500 * time.Millisecond
	maxUsageBodyBytes = 1024 * 1024
)

var (
	usageClientMu     sync.RWMutex
	openRouterBaseURL = "https://openrouter.ai"
	deepseekBaseURL   = "https://api.deepseek.com"
	usageHTTPClient   = &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("redirects are not allowed")
		},
	}
)

type balanceResponse struct {
	status int
	body   any
}

func balanceRequest(ctx context.Context, targetURL, key string) balanceResponse {
	reqCtx, cancel := context.WithTimeout(ctx, usageProbeTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, targetURL, nil)
	if err != nil {
		return balanceResponse{}
	}
	req.Header.Set("Authorization", "Bearer "+key)

	usageClientMu.RLock()
	client := usageHTTPClient
	usageClientMu.RUnlock()

	resp, err := client.Do(req)
	if err != nil {
		return balanceResponse{}
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return balanceResponse{status: resp.StatusCode}
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxUsageBodyBytes))
	if err != nil {
		return balanceResponse{}
	}
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return balanceResponse{}
	}
	return balanceResponse{status: resp.StatusCode, body: parsed}
}

// OpencodeTokens converts OpenCode token/cost payloads into SessionUsageMetrics.
func OpencodeTokens(tokens any, cost any) *types.SessionUsageMetrics {
	values := provider.AsRecord(tokens)
	cache := provider.AsRecord(values["cache"])
	return provider.BuildSessionUsage(
		values["input"],
		values["output"],
		cache["read"],
		cost,
	)
}

func strPtr(s string) *string {
	return &s
}

func firstNonNil(vals ...any) any {
	for _, v := range vals {
		if v != nil {
			return v
		}
	}
	return nil
}

// RefreshOpenRouterUsage queries OpenRouter's read-only /api/v1/key and /api/v1/credits endpoints.
func RefreshOpenRouterUsage(ctx context.Context, key string) *types.ProviderUsageSnapshot {
	usageClientMu.RLock()
	base := openRouterBaseURL
	usageClientMu.RUnlock()

	var keyResult, creditsResult balanceResponse
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		keyResult = balanceRequest(ctx, base+"/api/v1/key", key)
	}()
	go func() {
		defer wg.Done()
		creditsResult = balanceRequest(ctx, base+"/api/v1/credits", key)
	}()
	wg.Wait()

	limits := provider.AsRecord(provider.AsRecord(keyResult.body)["data"])
	credits := provider.AsRecord(provider.AsRecord(creditsResult.body)["data"])

	limit := provider.NonnegativeFloat(limits["limit"])
	used := provider.NonnegativeFloat(limits["usage"])
	totalCredits := provider.NonnegativeFloat(credits["total_credits"])
	totalUsage := provider.NonnegativeFloat(credits["total_usage"])

	var wallet *float64
	if totalCredits != nil && totalUsage != nil {
		w := math.Max(0, *totalCredits-*totalUsage)
		wallet = &w
	}

	rawLimit, hasLimitKey := limits["limit"]
	uncapped := hasLimitKey && rawLimit == nil

	var keyRemaining *float64
	if !uncapped {
		if lr := provider.NonnegativeFloat(limits["limit_remaining"]); lr != nil {
			keyRemaining = lr
		} else if limit != nil && used != nil {
			r := math.Max(0, *limit-*used)
			keyRemaining = &r
		}
	}

	var remaining *float64
	switch {
	case keyRemaining == nil:
		remaining = wallet
	case wallet == nil:
		remaining = keyRemaining
	default:
		m := math.Min(*keyRemaining, *wallet)
		remaining = &m
	}

	unlimited := uncapped && wallet == nil
	if !unlimited && remaining == nil {
		if keyResult.status == http.StatusUnauthorized || keyResult.status == http.StatusForbidden {
			snap := provider.NewUsageSnapshot("opencode", "api_key")
			snap.Subprovider = strPtr("openrouter")
			snap.Status = "auth_required"
			return &snap
		}
		return nil
	}

	effectiveUsed := used
	if effectiveUsed == nil {
		effectiveUsed = totalUsage
	}

	bal := provider.BalanceDefaults()
	bal.Limit = limit
	bal.Used = effectiveUsed
	bal.Remaining = remaining
	bal.Unlimited = unlimited
	bal.IsFreeTier = limits["is_free_tier"] == true
	bal.ResetsAt = provider.ISODate(firstNonNil(limits["resets_at"], limits["limit_reset_at"]))

	snap := provider.NewUsageSnapshot("opencode", "api_key")
	snap.Subprovider = strPtr("openrouter")
	snap.Kind = "prepaid_balance"
	snap.Balance = &bal
	normalized := provider.NormalizeUsage(snap)
	return &normalized
}

// RefreshDeepseekUsage queries DeepSeek's read-only /user/balance endpoint.
func RefreshDeepseekUsage(ctx context.Context, key string) *types.ProviderUsageSnapshot {
	usageClientMu.RLock()
	base := deepseekBaseURL
	usageClientMu.RUnlock()

	result := balanceRequest(ctx, base+"/user/balance", key)
	if result.status == http.StatusUnauthorized || result.status == http.StatusForbidden {
		snap := provider.NewUsageSnapshot("opencode", "api_key")
		snap.Subprovider = strPtr("deepseek")
		snap.Status = "auth_required"
		return &snap
	}

	body := provider.AsRecord(result.body)
	rawIsAvail, hasIsAvail := body["is_available"]
	var isAvailable *bool
	if hasIsAvail {
		if b, ok := rawIsAvail.(bool); ok {
			isAvailable = &b
		}
	}

	rawInfos, _ := body["balance_infos"].([]any)
	var supported []types.UsageBalance
	for _, rawEntry := range rawInfos {
		entry := provider.AsRecord(rawEntry)
		currency, _ := entry["currency"].(string)
		remaining := provider.NonnegativeFloat(entry["total_balance"])
		if (currency != "USD" && currency != "CNY") || remaining == nil {
			continue
		}
		b := provider.BalanceDefaults()
		b.Currency = currency
		b.Remaining = remaining
		b.Granted = provider.NonnegativeFloat(entry["granted_balance"])
		b.ToppedUp = provider.NonnegativeFloat(entry["topped_up_balance"])
		if isAvailable != nil {
			val := *isAvailable
			b.IsAvailable = &val
		}
		supported = append(supported, b)
	}

	// Prefer a funded balance, and prefer USD when both currencies share the same funded state.
	sort.SliceStable(supported, func(i, j int) bool {
		fundI := supported[i].Remaining != nil && *supported[i].Remaining > 0
		fundJ := supported[j].Remaining != nil && *supported[j].Remaining > 0
		if fundI != fundJ {
			return fundI
		}
		usdI := supported[i].Currency == "USD"
		usdJ := supported[j].Currency == "USD"
		if usdI != usdJ {
			return usdI
		}
		return false
	})

	var selected *types.UsageBalance
	if len(supported) > 0 {
		b := supported[0]
		selected = &b
	}

	availFalse := isAvailable != nil && !*isAvailable
	if selected == nil && !availFalse {
		return nil
	}

	snap := provider.NewUsageSnapshot("opencode", "api_key")
	snap.Subprovider = strPtr("deepseek")
	if selected != nil {
		snap.Kind = "prepaid_balance"
		snap.Balance = selected
	} else {
		snap.Kind = "status_only"
	}
	if availFalse {
		snap.Status = "exhausted"
	} else {
		snap.Status = "unknown"
	}
	normalized := provider.NormalizeUsage(snap)
	return &normalized
}
