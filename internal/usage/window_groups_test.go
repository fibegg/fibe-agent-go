package usage

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/provider"
	"github.com/fibegg/fibe-agent-go/internal/providers/antigravity"
	"github.com/fibegg/fibe-agent-go/internal/providers/codex"
	"github.com/fibegg/fibe-agent-go/internal/providers/gemini"
	"github.com/fibegg/fibe-agent-go/internal/types"
	"github.com/stretchr/testify/require"
)

func TestOverlappingQuotaWindows(t *testing.T) {
	first := time.Date(2033, 1, 2, 0, 0, 0, 0, time.UTC)
	last := first.Add(24 * time.Hour)
	window := func(used int, at time.Time) any {
		return map[string]any{"windowMinutes": 300, "usedPercent": used, "resetsAt": at.Format(time.RFC3339)}
	}
	for name, parse := range map[string]func(any, string) types.ProviderUsageSnapshot{
		"gemini":      gemini.GoogleQuotaUsage,
		"antigravity": antigravity.GoogleQuotaUsage,
	} {
		t.Run(name, func(t *testing.T) {
			// A weaker restriction that expires early must never win, even when
			// its payload appears before a more restrictive one.
			a := window(100, first)
			b := window(92, last)
			c := window(30, first.Add(time.Hour))
			for _, entries := range [][]any{{a, b, c}, {c, b, a}, {b, a, c}} {
				snap := parse(map[string]any{"buckets": entries}, name)
				checkQuotaRollover(t, snap, first, last)
			}
		})
	}
	t.Run("codex", func(t *testing.T) {
		snap := codex.CodexRateLimits(map[string]any{
			"primary":   map[string]any{"windowDurationMins": 300, "usedPercent": 100, "resetsAt": first.Unix()},
			"secondary": map[string]any{"windowDurationMins": 300, "usedPercent": 92, "resetsAt": last.Unix()},
		})
		checkQuotaRollover(t, snap, first, last)
	})
}

func checkQuotaRollover(t *testing.T, snap types.ProviderUsageSnapshot, first, last time.Time) {
	t.Helper()
	before := provider.ApplyWindowRollover(snap, first.UnixMilli()-1)
	require.Len(t, before.Windows, 1)
	require.Equal(t, "exhausted", before.Status)
	require.Equal(t, 100.0, before.Windows[0].UsedPercent)
	data, err := json.Marshal(before)
	require.NoError(t, err)
	require.NotContains(t, string(data), last.Format("2006-01-02"))
	at := provider.ApplyWindowRollover(before, first.UnixMilli())
	require.Len(t, at.Windows, 1)
	require.Equal(t, 92.0, at.Windows[0].UsedPercent)
	require.Equal(t, "warning", at.Status)
	require.Equal(t, last.Format("2006-01-02T15:04:05.000Z"), *at.Windows[0].ResetsAt)
	require.Equal(t, 100.0, before.Windows[0].UsedPercent)
	after := provider.ApplyWindowRollover(at, last.UnixMilli())
	require.Equal(t, 0.0, after.Windows[0].UsedPercent)
	require.Equal(t, "healthy", after.Status)
	require.Equal(t, after, provider.ApplyWindowRollover(before, last.UnixMilli()))
}

func TestOverlappingQuotaWindowsSurviveUpdatesAndRestart(t *testing.T) {
	dir := t.TempDir()
	first := time.Date(2033, 1, 2, 0, 0, 0, 0, time.UTC)
	last := first.Add(24 * time.Hour)
	makeService := func(now time.Time) *ProviderUsageService {
		return NewService(Options{DataDir: dir, Now: func() time.Time { return now }})
	}
	prepare := func(used int) types.ProviderUsageSnapshot {
		snap := gemini.GoogleQuotaUsage(map[string]any{"buckets": []any{
			map[string]any{"windowMinutes": 300, "usedPercent": 100, "resetsAt": first.Format(time.RFC3339)},
			map[string]any{"windowMinutes": 300, "usedPercent": used, "resetsAt": last.Format(time.RFC3339)},
		}}, "gemini")
		snap.ObservedAt = first.Add(-time.Hour).Format(time.RFC3339)
		return snap
	}
	svc := makeService(first.Add(-time.Hour))
	svc.RecordPassiveUpdate(prepare(82))
	// Same visible observation, updated later restriction.
	svc.RecordPassiveUpdate(prepare(92))
	gotCopy := svc.GetSnapshot()
	require.Len(t, gotCopy.Windows[0].AfterReset, 1)
	later := &gotCopy.Windows[0].AfterReset[0]
	later.UsedPercent = 1
	*later.ResetsAt = first.Format(time.RFC3339)
	checkQuotaRollover(t, *svc.GetSnapshot(), first, last)
	svc.Close()
	reloaded := makeService(first)
	defer reloaded.Close()
	got := reloaded.GetSnapshot()
	require.NotNil(t, got)
	require.Equal(t, "warning", got.Status)
	require.Equal(t, 92.0, got.Windows[0].UsedPercent)
}
