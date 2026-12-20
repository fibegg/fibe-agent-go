package codex

import (
	"encoding/json"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/provider"
	"github.com/fibegg/fibe-agent-go/internal/types"
)

const rolloutTailBytes = 2 * 1024 * 1024

var codexPlanLabels = map[string]string{
	"free":                            "ChatGPT Free",
	"go":                              "ChatGPT Go",
	"plus":                            "ChatGPT Plus",
	"pro":                             "ChatGPT Pro",
	"prolite":                         "ChatGPT Pro Lite",
	"promax":                          "ChatGPT Pro Max",
	"team":                            "ChatGPT Team",
	"self_serve_business_prolite":     "ChatGPT Business Pro Lite",
	"self_serve_business_usage_based": "ChatGPT Business",
	"business":                        "ChatGPT Business",
	"enterprise":                      "ChatGPT Enterprise",
	"ent26":                           "ChatGPT Enterprise",
	"enterprise_cbp_automation":       "ChatGPT Enterprise",
	"enterprise_cbp_usage_based":      "ChatGPT Enterprise",
	"edu":                             "ChatGPT Edu",
	"edu_plus":                        "ChatGPT Edu Plus",
	"edu_pro":                         "ChatGPT Edu Pro",
}

func firstNonNil(vals ...any) any {
	for _, v := range vals {
		if v != nil {
			return v
		}
	}
	return nil
}

// CodexTokenUsage parses Codex token usage objects (camelCase or snake_case) into SessionUsageMetrics.
func CodexTokenUsage(value any) *types.SessionUsageMetrics {
	tokens := provider.AsRecord(value)
	inVal, inOK := provider.NumericFloat(firstNonNil(tokens["inputTokens"], tokens["input_tokens"]))
	outVal, outOK := provider.NumericFloat(firstNonNil(tokens["outputTokens"], tokens["output_tokens"]))
	if !inOK && !outOK {
		return nil
	}
	var inArg, outArg any
	if inOK {
		inArg = inVal
	}
	if outOK {
		outArg = outVal
	}
	return provider.BuildSessionUsage(
		inArg,
		outArg,
		firstNonNil(tokens["cachedInputTokens"], tokens["cached_input_tokens"]),
		nil,
	)
}

// CodexUsageDelta computes the non-negative token delta between current and baseline totals.
func CodexUsageDelta(current, baseline *types.SessionUsageMetrics) *types.SessionUsageMetrics {
	if current == nil || baseline == nil {
		return current
	}
	return provider.BuildSessionUsage(
		current.InputTokens-baseline.InputTokens,
		current.OutputTokens-baseline.OutputTokens,
		current.CachedInputTokens-baseline.CachedInputTokens,
		nil,
	)
}

func codexPlanLabel(value any) *string {
	s, ok := value.(string)
	if !ok {
		return nil
	}
	label, exists := codexPlanLabels[s]
	if !exists {
		return nil
	}
	return &label
}

// CodexRateLimits parses Codex app-server or rollout rate-limit payloads into a normalized ProviderUsageSnapshot.
func CodexRateLimits(value any, accountPlan ...any) types.ProviderUsageSnapshot {
	var planArg any
	if len(accountPlan) > 0 {
		planArg = accountPlan[0]
	}
	return codexRateLimitsAt(value, planArg, time.Now().UnixMilli())
}

func codexRateLimitsAt(value any, accountPlan any, nowMs int64) types.ProviderUsageSnapshot {
	root := provider.AsRecord(value)
	buckets := provider.AsRecord(root["rateLimitsByLimitId"])
	limits := provider.AsRecord(firstNonNil(buckets["codex"], root["rateLimits"], value))

	windowsMap := make(map[string]types.UsageWindow)
	var windowsOrder []string

	for _, raw := range []any{limits["primary"], limits["secondary"]} {
		win := provider.AsRecord(raw)
		minutesFloat, minOK := provider.NumericFloat(firstNonNil(win["windowDurationMins"], win["window_minutes"]))
		used, usedOK := provider.NumericFloat(firstNonNil(win["usedPercent"], win["used_percent"]))
		if !minOK || minutesFloat < 1 || !usedOK {
			continue
		}
		var id string
		switch {
		case minutesFloat <= 360:
			id = "five_hour"
		case minutesFloat >= 1200 && minutesFloat <= 1680:
			id = "daily"
		case minutesFloat >= 9000 && minutesFloat <= 11520:
			id = "seven_day"
		}
		candidate := provider.BuildUsageWindow(
			int64(math.Round(minutesFloat)),
			used,
			provider.EpochSeconds(firstNonNil(win["resetsAt"], win["resets_at"])),
			"",
			id,
		)
		parsed, _ := provider.RolloverUsageWindow(candidate, nowMs)
		previous, exists := windowsMap[parsed.ID]
		if !exists {
			windowsOrder = append(windowsOrder, parsed.ID)
			windowsMap[parsed.ID] = parsed
		} else if parsed.RemainingPercent < previous.RemainingPercent ||
			(parsed.RemainingPercent == previous.RemainingPercent && previous.ResetsAt == nil && parsed.ResetsAt != nil) {
			windowsMap[parsed.ID] = parsed
		}
	}

	windows := make([]types.UsageWindow, 0, len(windowsOrder))
	for _, id := range windowsOrder {
		windows = append(windows, windowsMap[id])
	}

	credits := provider.AsRecord(limits["credits"])
	remaining := provider.NonnegativeFloat(credits["balance"])
	unlimited := credits["unlimited"] == true
	hasCreditsFalse := credits["hasCredits"] == false || credits["has_credits"] == false

	var balance *types.UsageBalance
	if unlimited || remaining != nil || hasCreditsFalse {
		b := provider.BalanceDefaults()
		b.Unlimited = unlimited
		if unlimited {
			b.Remaining = nil
		} else if remaining != nil {
			b.Remaining = remaining
		} else {
			zero := 0.0
			b.Remaining = &zero
		}
		balance = &b
	}

	plan := codexPlanLabel(accountPlan)
	if plan == nil {
		plan = codexPlanLabel(firstNonNil(limits["planType"], limits["plan_type"]))
	}

	snap := provider.NewUsageSnapshot("openai-codex", "oauth")
	switch {
	case len(windows) > 0 || plan != nil:
		snap.Kind = "subscription"
	case balance != nil:
		snap.Kind = "prepaid_balance"
	default:
		snap.Kind = "status_only"
	}
	snap.PlanLabel = plan
	snap.Balance = balance
	snap.Windows = windows
	return provider.NormalizeUsage(snap)
}

// CodexRollout holds parsed rate-limit and token usage records from a local Codex rollout JSONL file.
type CodexRollout struct {
	Limits   *types.ProviderUsageSnapshot
	Total    *types.SessionUsageMetrics
	Baseline *types.SessionUsageMetrics
	Last     *types.SessionUsageMetrics
}

func walkRollouts(dir string, depth int, visit func(string)) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		child := filepath.Join(dir, entry.Name())
		if depth > 0 {
			if entry.IsDir() {
				walkRollouts(child, depth-1, visit)
			}
			continue
		}
		if entry.Type().IsRegular() &&
			strings.HasPrefix(entry.Name(), "rollout-") &&
			strings.HasSuffix(entry.Name(), ".jsonl") {
			visit(child)
		}
	}
}

func parseTimestampMs(raw any) (int64, bool) {
	s, ok := raw.(string)
	if !ok {
		return 0, false
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05.000Z", "2006-01-02T15:04:05Z0700"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UnixMilli(), true
		}
	}
	return 0, false
}

// ReadCodexRollout tails up to 2 MiB of the newest rollout-*.jsonl under <home>/sessions/*/*/*
// and extracts rate limits and token counts observed at or after sinceMs (plus baseline before sinceMs).
func ReadCodexRollout(home string, sinceMs int64, threadID ...string) CodexRollout {
	var out CodexRollout
	tid := ""
	if len(threadID) > 0 {
		tid = threadID[0]
	}

	type newestFile struct {
		path    string
		mtimeMs int64
	}
	var newest *newestFile

	walkRollouts(filepath.Join(home, "sessions"), 3, func(p string) {
		if tid != "" && !strings.HasSuffix(p, "-"+tid+".jsonl") {
			return
		}
		info, err := os.Stat(p)
		if err != nil {
			return
		}
		mtimeMs := info.ModTime().UnixMilli()
		if newest == nil || mtimeMs > newest.mtimeMs {
			newest = &newestFile{path: p, mtimeMs: mtimeMs}
		}
	})

	if newest == nil {
		return out
	}

	f, err := os.Open(newest.path)
	if err != nil {
		return out
	}
	defer func() { _ = f.Close() }()

	stat, err := f.Stat()
	if err != nil {
		return out
	}
	size := stat.Size()
	if size <= 0 {
		return out
	}

	readLen := size
	if readLen > rolloutTailBytes {
		readLen = rolloutTailBytes
	}
	buf := make([]byte, readLen)
	n, err := f.ReadAt(buf, size-readLen)
	if err != nil && err != io.EOF {
		return out
	}
	buf = buf[:n]

	lines := strings.Split(string(buf), "\n")
	if size > int64(len(buf)) && len(lines) > 0 {
		lines = lines[1:]
	}

	for i := len(lines) - 1; i >= 0; i-- {
		line := lines[i]
		if !strings.Contains(line, "token_count") && !strings.Contains(line, `"rate_limits"`) {
			continue
		}
		var event map[string]any
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			continue
		}
		payload := provider.AsRecord(firstNonNil(event["payload"], event))
		info := provider.AsRecord(payload["info"])

		tsMs, ok := parseTimestampMs(event["timestamp"])
		if !ok {
			tsMs = newest.mtimeMs
		}
		total := CodexTokenUsage(firstNonNil(info["total_token_usage"], payload["total_token_usage"]))
		if tsMs < sinceMs {
			if total != nil && out.Baseline == nil {
				out.Baseline = total
			}
			continue
		}
		if out.Limits == nil && payload["rate_limits"] != nil {
			snap := CodexRateLimits(payload["rate_limits"])
			if len(snap.Windows) > 0 || snap.Balance != nil || snap.PlanLabel != nil {
				obsMs := tsMs
				if obsMs == 0 {
					obsMs = newest.mtimeMs
				}
				snap.ObservedAt = time.UnixMilli(obsMs).UTC().Format("2006-01-02T15:04:05.000Z")
				out.Limits = &snap
			}
		}
		if total != nil && out.Total == nil {
			out.Total = total
			out.Last = CodexTokenUsage(firstNonNil(info["last_token_usage"], payload["last_token_usage"]))
		}
		if out.Limits != nil && out.Total != nil && (sinceMs == 0 || out.Baseline != nil) {
			break
		}
	}

	return out
}
