package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/types"
)

// NewUsageSnapshot returns a default ProviderUsageSnapshot initialized with schema_version=1.
func NewUsageSnapshot(providerName, authMode string) types.ProviderUsageSnapshot {
	kind := "status_only"
	if authMode == "api_key" {
		kind = "api_key_usage"
	}
	return types.ProviderUsageSnapshot{
		SchemaVersion: 1,
		Kind:          kind,
		Provider:      providerName,
		AuthMode:      authMode,
		Status:        "unknown",
		Windows:       []types.UsageWindow{},
		Source:        "passive_turn",
		ObservedAt:    time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
		Refreshable:   true,
	}
}

// AsRecord safely casts an arbitrary value to map[string]any or returns an empty map.
func AsRecord(v any) map[string]any {
	if m, ok := v.(map[string]any); ok && m != nil {
		return m
	}
	return map[string]any{}
}

// NumericFloat parses finite numbers or numeric strings.
func NumericFloat(v any) (float64, bool) {
	switch val := v.(type) {
	case float64:
		if math.IsNaN(val) || math.IsInf(val, 0) {
			return 0, false
		}
		return val, true
	case float32:
		f := float64(val)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	case int:
		return float64(val), true
	case int64:
		return float64(val), true
	case json.Number:
		f, err := val.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	case string:
		s := strings.TrimSpace(val)
		if s == "" {
			return 0, false
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	default:
		return 0, false
	}
}

// NonnegativeFloat returns max(0, NumericFloat(v)).
func NonnegativeFloat(v any) *float64 {
	f, ok := NumericFloat(v)
	if !ok {
		return nil
	}
	if f < 0 {
		f = 0
	}
	return &f
}

// ISODate normalizes an ISO-8601/RFC3339 date string to UTC millisecond ISO format.
func ISODate(v any) *string {
	s, ok := v.(string)
	if !ok || strings.TrimSpace(s) == "" {
		return nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05Z0700", "2006-01-02 15:04:05"} {
		if t, err := time.Parse(layout, strings.TrimSpace(s)); err == nil {
			iso := t.UTC().Format("2006-01-02T15:04:05.000Z")
			return &iso
		}
	}
	return nil
}

// EpochSeconds converts Unix epoch seconds (int/float/string) to UTC millisecond ISO format.
func EpochSeconds(v any) *string {
	sec, ok := NumericFloat(v)
	if !ok || sec <= 0 {
		return nil
	}
	ms := int64(math.Round(sec * 1000))
	iso := time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
	return &iso
}

// WindowStatus validates a UsageWindow status value or returns "".
func WindowStatus(v any) string {
	s, _ := v.(string)
	switch s {
	case "allowed", "allowed_warning", "rejected":
		return s
	default:
		return ""
	}
}

func round10(v float64) float64 {
	const scale = 1e10
	return math.Round(v*scale) / scale
}

// BuildUsageWindow builds a normalized UsageWindow matching usageWindow() in provider-usage.snapshot.ts.
func BuildUsageWindow(minutes int64, used float64, resetsAt *string, status string, idOverride string) types.UsageWindow {
	duration := minutes
	if duration < 1 {
		duration = 1
	}
	clamped := used
	if clamped < 0 {
		clamped = 0
	} else if clamped > 100 {
		clamped = 100
	}
	usedPct := round10(clamped)
	remPct := round10(100 - usedPct)

	id := idOverride
	if id == "" {
		switch duration {
		case 300:
			id = "five_hour"
		case 1440:
			id = "daily"
		case 10080:
			id = "seven_day"
		default:
			id = fmt.Sprintf("window_%dm", duration)
		}
	}
	var label string
	switch id {
	case "five_hour":
		label = "5h"
	case "daily":
		label = "24h"
	case "seven_day":
		label = "7d"
	default:
		if duration%60 == 0 {
			label = fmt.Sprintf("%dh", duration/60)
		} else {
			label = fmt.Sprintf("%dm", duration)
		}
	}
	st := status
	if st == "" {
		if usedPct == 100 {
			st = "rejected"
		} else if usedPct >= 80 {
			st = "allowed_warning"
		} else {
			st = "allowed"
		}
	}
	return types.UsageWindow{
		ID:               id,
		Label:            label,
		WindowSeconds:    duration * 60,
		UsedPercent:      usedPct,
		RemainingPercent: remPct,
		ResetsAt:         resetsAt,
		Status:           st,
	}
}

// BuildSessionUsage builds SessionUsageMetrics with truncated non-negative token counts.
func BuildSessionUsage(input, output, cached, cost any) *types.SessionUsageMetrics {
	inVal := int64(0)
	if f := NonnegativeFloat(input); f != nil {
		inVal = int64(math.Trunc(*f))
	}
	outVal := int64(0)
	if f := NonnegativeFloat(output); f != nil {
		outVal = int64(math.Trunc(*f))
	}
	cachedVal := int64(0)
	if f := NonnegativeFloat(cached); f != nil {
		cachedVal = int64(math.Trunc(*f))
	}
	return &types.SessionUsageMetrics{
		InputTokens:       inVal,
		OutputTokens:      outVal,
		CachedInputTokens: cachedVal,
		TotalCostUSD:      NonnegativeFloat(cost),
	}
}

// AddSessionUsage sums two SessionUsageMetrics increments.
func AddSessionUsage(prev, next *types.SessionUsageMetrics) *types.SessionUsageMetrics {
	if prev == nil {
		return next
	}
	if next == nil {
		return prev
	}
	var cost any
	if prev.TotalCostUSD != nil || next.TotalCostUSD != nil {
		sum := 0.0
		if prev.TotalCostUSD != nil {
			sum += *prev.TotalCostUSD
		}
		if next.TotalCostUSD != nil {
			sum += *next.TotalCostUSD
		}
		cost = sum
	}
	return BuildSessionUsage(
		prev.InputTokens+next.InputTokens,
		prev.OutputTokens+next.OutputTokens,
		prev.CachedInputTokens+next.CachedInputTokens,
		cost,
	)
}

// BalanceDefaults returns a default USD UsageBalance struct.
func BalanceDefaults() types.UsageBalance {
	return types.UsageBalance{
		Currency: "USD",
	}
}

func isWindowExhausted(w types.UsageWindow) bool {
	return w.Status == "rejected" || w.RemainingPercent <= 0
}

func windowSortOrder(id string) int {
	switch id {
	case "five_hour":
		return 0
	case "daily":
		return 1
	case "seven_day":
		return 2
	default:
		return 3
	}
}

func higherPriorityWindow(a, b types.UsageWindow) bool {
	exA, exB := isWindowExhausted(a), isWindowExhausted(b)
	if exA != exB {
		return exA
	}
	if a.RemainingPercent != b.RemainingPercent {
		return a.RemainingPercent < b.RemainingPercent
	}
	ordA, ordB := windowSortOrder(a.ID), windowSortOrder(b.ID)
	if ordA != ordB {
		return ordA < ordB
	}
	return a.WindowSeconds < b.WindowSeconds
}

// UsageForAPI applies the Fibe API's eight-window limit to runtime responses
// and callbacks. Keep the highest-priority restrictions and retain the whole
// observation in the Agent so a later reset can promote another window.
func UsageForAPI(snap *types.ProviderUsageSnapshot) *types.ProviderUsageSnapshot {
	const maxWindows = 8
	if snap == nil || len(snap.Windows) <= maxWindows {
		return snap
	}
	out := *snap
	ranked := append([]types.UsageWindow(nil), snap.Windows...)
	sort.SliceStable(ranked, func(i, j int) bool { return higherPriorityWindow(ranked[i], ranked[j]) })
	out.Windows = ranked[:maxWindows:maxWindows]
	id := out.Windows[0].ID
	out.PrimaryWindowID = &id
	return &out
}

// NormalizeUsage selects primary_window_id and derives overall status.
func NormalizeUsage(snap types.ProviderUsageSnapshot) types.ProviderUsageSnapshot {
	if snap.Windows == nil {
		snap.Windows = []types.UsageWindow{}
	}
	snap.PrimaryWindowID = nil
	if len(snap.Windows) > 0 {
		primary := snap.Windows[0]
		for _, w := range snap.Windows[1:] {
			if higherPriorityWindow(w, primary) {
				primary = w
			}
		}
		id := primary.ID
		snap.PrimaryWindowID = &id
	}

	status := snap.Status
	if status != "auth_required" {
		if snap.QuotaError != nil && *snap.QuotaError != "" {
			if snap.OverageStatus != nil && *snap.OverageStatus == "allowed" && snap.UsingOverage {
				status = "warning"
			} else {
				status = "exhausted"
			}
		} else if snap.Kind == "subscription" {
			anyExhausted := false
			anyWarning := false
			for _, w := range snap.Windows {
				if isWindowExhausted(w) {
					anyExhausted = true
				}
				if w.Status == "allowed_warning" || w.RemainingPercent <= 20 {
					anyWarning = true
				}
			}
			if anyExhausted {
				if snap.OverageStatus != nil && *snap.OverageStatus == "allowed" && snap.UsingOverage {
					status = "warning"
				} else {
					status = "exhausted"
				}
			} else if anyWarning {
				status = "warning"
			} else {
				status = "healthy"
			}
		} else if snap.Kind == "prepaid_balance" && snap.Balance != nil {
			b := snap.Balance
			if b.IsAvailable != nil && !*b.IsAvailable {
				status = "exhausted"
			} else {
				status = "healthy"
			}
			if status == "healthy" && !b.Unlimited && b.Remaining != nil {
				rem := *b.Remaining
				if rem <= 0 {
					status = "exhausted"
				} else if (b.Limit != nil && *b.Limit > 0 && rem/(*b.Limit) <= 0.15) || (b.Limit == nil && rem < 2) {
					status = "warning"
				}
			}
		}
	}
	snap.Status = status
	return snap
}

// GroupUsageWindows collapses raw provider buckets with the same duration.
// Keep a later bucket only if it can become the active restriction when the
// current one resets. Input reset dates are normalized UTC millisecond strings.
func GroupUsageWindows(raw []types.UsageWindow) []types.UsageWindow {
	byID := make(map[string][]types.UsageWindow)
	var order []string
	for _, w := range raw {
		if _, ok := byID[w.ID]; !ok {
			order = append(order, w.ID)
		}
		byID[w.ID] = append(byID[w.ID], w)
	}
	out := make([]types.UsageWindow, 0, len(order))
	for _, id := range order {
		group := byID[id]
		sort.SliceStable(group, func(i, j int) bool {
			a, b := group[i], group[j]
			if (a.Status == "rejected") != (b.Status == "rejected") {
				return a.Status == "rejected"
			}
			if a.RemainingPercent != b.RemainingPercent {
				return a.RemainingPercent < b.RemainingPercent
			}
			return a.ResetsAt != nil && b.ResetsAt == nil
		})
		active := group[0]
		until := active.ResetsAt
		for _, next := range group[1:] {
			if until == nil {
				break
			}
			if next.ResetsAt == nil || *next.ResetsAt > *until {
				active.AfterReset = append(active.AfterReset, next)
				until = next.ResetsAt
			}
		}
		out = append(out, active)
	}
	return out
}

// RolloverUsageWindow advances through any restrictions whose resets_at <= nowMs.
func RolloverUsageWindow(w types.UsageWindow, nowMs int64) (types.UsageWindow, bool) {
	changed := false
	for w.ResetsAt != nil {
		iso := ISODate(*w.ResetsAt)
		if iso == nil {
			break
		}
		t, err := time.Parse(time.RFC3339Nano, *iso)
		if err != nil || t.UnixMilli() > nowMs {
			break
		}
		changed = true
		if len(w.AfterReset) > 0 {
			later := w.AfterReset
			w = later[0]
			if len(later) > 1 {
				w.AfterReset = later[1:]
			}
			continue
		}
		w.UsedPercent = 0
		w.RemainingPercent = 100
		w.Status = "allowed"
		w.ResetsAt = nil
	}
	return w, changed
}

// ApplyWindowRollover rolls over all expired windows on snapshot and clears quota_error if all windows reset.
func ApplyWindowRollover(snap types.ProviderUsageSnapshot, nowMs int64) types.ProviderUsageSnapshot {
	rolledOver := 0
	windows := make([]types.UsageWindow, len(snap.Windows))
	for i, w := range snap.Windows {
		updated, changed := RolloverUsageWindow(w, nowMs)
		if changed {
			rolledOver++
		}
		windows[i] = updated
	}
	snap.Windows = windows
	if rolledOver > 0 && len(windows) > 0 {
		allReset := true
		for _, w := range windows {
			if w.ResetsAt != nil || w.Status != "allowed" || w.UsedPercent != 0 {
				allReset = false
				break
			}
		}
		if allReset {
			snap.QuotaError = nil
		}
	}
	return NormalizeUsage(snap)
}

type cappedBuffer struct {
	buf      bytes.Buffer
	maxBytes int
	exceeded bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if c.buf.Len()+len(p) > c.maxBytes {
		c.exceeded = true
		rem := c.maxBytes - c.buf.Len()
		if rem > 0 {
			c.buf.Write(p[:rem])
		}
		return 0, io.ErrShortBuffer
	}
	return c.buf.Write(p)
}

// ReadUsageCommand runs a short-lived usage CLI command with a 256 KiB output cap and timeout,
// slicing stdout from first '{' to last '}' even on non-zero exit codes (matching readUsageCommand in TS).
func ReadUsageCommand(parentCtx context.Context, command string, args []string, dir string, env []string, timeout time.Duration) any {
	ctx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, command, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	if len(env) > 0 {
		cmd.Env = env
	}
	outBuf := &cappedBuffer{maxBytes: 256 * 1024}
	cmd.Stdout = outBuf
	cmd.Stderr = io.Discard

	err := cmd.Run()
	if ctx.Err() != nil || outBuf.exceeded {
		return nil
	}
	if err != nil {
		var execErr *exec.Error
		if errors.As(err, &execErr) {
			return nil
		}
	}
	raw := outBuf.buf.Bytes()
	start := bytes.IndexByte(raw, '{')
	end := bytes.LastIndexByte(raw, '}')
	if start < 0 || end < start {
		return nil
	}
	var parsed any
	if err := json.Unmarshal(raw[start:end+1], &parsed); err != nil {
		return nil
	}
	return parsed
}
