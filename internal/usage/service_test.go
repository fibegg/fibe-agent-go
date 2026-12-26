package usage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/logger"
	"github.com/fibegg/fibe-agent-go/internal/provider"
	"github.com/fibegg/fibe-agent-go/internal/types"
	"github.com/stretchr/testify/require"
)

type stubUsageStrategy struct {
	mu      sync.Mutex
	files   []string
	refresh func(ctx context.Context, cached *types.ProviderUsageSnapshot, refreshCtx *provider.UsageRefreshContext) (*types.ProviderUsageSnapshot, error)
}

func (s *stubUsageStrategy) setRefresh(fn func(ctx context.Context, cached *types.ProviderUsageSnapshot, refreshCtx *provider.UsageRefreshContext) (*types.ProviderUsageSnapshot, error)) {
	s.mu.Lock()
	s.refresh = fn
	s.mu.Unlock()
}

func (s *stubUsageStrategy) ProviderUsageCredentialFiles() []string { return s.files }
func (s *stubUsageStrategy) RefreshProviderUsage(ctx context.Context, cached *types.ProviderUsageSnapshot, refreshCtx *provider.UsageRefreshContext) (*types.ProviderUsageSnapshot, error) {
	s.mu.Lock()
	fn := s.refresh
	s.mu.Unlock()
	if fn == nil {
		return nil, nil
	}
	return fn(ctx, cached, refreshCtx)
}

func strPtr(s string) *string     { return &s }
func floatPtr(f float64) *float64 { return &f }

func makeSubscription(windows ...types.UsageWindow) types.ProviderUsageSnapshot {
	snap := provider.NewUsageSnapshot("claude-code", "oauth")
	snap.Kind = "subscription"
	snap.Windows = windows
	return snap
}

func TestWindowRolloverAndPrimaryTieBreaking(t *testing.T) {
	now := time.Date(2026, 12, 9, 15, 10, 12, 0, time.UTC)
	reset := func(offset time.Duration) *string {
		s := now.Add(offset).UTC().Format("2006-01-02T15:04:05.000Z")
		return &s
	}

	initial := makeSubscription(
		provider.BuildUsageWindow(300, 100, reset(0), "", ""),
		provider.BuildUsageWindow(10080, 85, reset(time.Second), "", ""),
	)
	initial.QuotaError = strPtr("rate limit reached")

	first := ApplyWindowRollover(initial, now.UnixMilli())
	require.Equal(t, 0.0, first.Windows[0].UsedPercent)
	require.Equal(t, 100.0, first.Windows[0].RemainingPercent)
	require.Equal(t, "allowed", first.Windows[0].Status)
	require.Nil(t, first.Windows[0].ResetsAt)
	require.Equal(t, "seven_day", *first.PrimaryWindowID)
	require.NotNil(t, first.QuotaError)

	second := ApplyWindowRollover(first, now.Add(time.Second).UnixMilli())
	require.Equal(t, "five_hour", *second.PrimaryWindowID)
	require.Equal(t, "healthy", second.Status)
	require.Nil(t, second.QuotaError)
	// Original slice not mutated.
	require.Equal(t, 100.0, initial.Windows[0].UsedPercent)
}

func TestPassiveMergeSessionAccumulationAndPersistenceReload(t *testing.T) {
	dir := t.TempDir()
	credFile := filepath.Join(dir, "auth.json")
	now := time.Date(2026, 12, 9, 15, 10, 12, 0, time.UTC)
	reset := func(offset time.Duration) *string {
		s := now.Add(offset).UTC().Format("2006-01-02T15:04:05.000Z")
		return &s
	}

	strat := &stubUsageStrategy{files: []string{credFile}}
	makeSvc := func() *ProviderUsageService {
		return NewService(Options{
			DataDir:         dir,
			ResolveStrategy: func() StrategyProvider { return strat },
			Now:             func() time.Time { return now },
		})
	}

	svc := makeSvc()
	defer svc.Close()

	svc.RecordPassiveUpdate(makeSubscription(provider.BuildUsageWindow(300, 25, reset(time.Minute), "", "")))
	svc.RecordPassiveUpdate(makeSubscription(provider.BuildUsageWindow(10080, 85, reset(2*time.Minute), "", "")))
	svc.AccumulateSessionUsage(*provider.BuildSessionUsage(10, 2, 4, nil))
	svc.AccumulateSessionUsage(*provider.BuildSessionUsage(14, 3, 5, 0.02))

	snap := svc.GetSnapshot()
	require.NotNil(t, snap)
	require.Equal(t, "subscription", snap.Kind)
	require.Equal(t, "seven_day", *snap.PrimaryWindowID)
	require.Equal(t, "warning", snap.Status)
	require.Len(t, snap.Windows, 2)
	require.NotNil(t, snap.SessionUsage)
	require.Equal(t, int64(24), snap.SessionUsage.InputTokens)
	require.Equal(t, int64(5), snap.SessionUsage.OutputTokens)
	require.Equal(t, int64(9), snap.SessionUsage.CachedInputTokens)
	require.InDelta(t, 0.02, *snap.SessionUsage.TotalCostUSD, 1e-9)

	// No leftover .tmp files in directory.
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, e := range entries {
		require.False(t, strings.HasSuffix(e.Name(), ".tmp"))
	}

	// Disk snapshot equals in-memory snapshot and reloads identically across restart.
	raw, err := os.ReadFile(filepath.Join(dir, "provider-usage.json"))
	require.NoError(t, err)
	var diskSnap types.ProviderUsageSnapshot
	require.NoError(t, json.Unmarshal(raw, &diskSnap))
	require.Equal(t, *snap, diskSnap)

	restarted := makeSvc()
	defer restarted.Close()
	require.Equal(t, *snap, *restarted.GetSnapshot())
}

func TestScheduledRolloverTimerNotifiesSubscribers(t *testing.T) {
	dir := t.TempDir()
	svc := NewService(Options{DataDir: dir})
	defer svc.Close()

	notified := make(chan *types.ProviderUsageSnapshot, 4)
	unsub := svc.Subscribe(func(s *types.ProviderUsageSnapshot) {
		notified <- s
	})
	defer unsub()

	resetStr := time.Now().Add(40 * time.Millisecond).UTC().Format("2006-01-02T15:04:05.000Z")
	svc.RecordPassiveUpdate(makeSubscription(provider.BuildUsageWindow(300, 100, &resetStr, "", "")))

	require.Equal(t, "exhausted", svc.GetResponse().ProviderUsage.Status)

	// Wait for rollover timer to fire automatically and publish "healthy".
	deadline := time.After(2 * time.Second)
	for {
		select {
		case snap := <-notified:
			if snap != nil && snap.Status == "healthy" {
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for automatic rollover notification")
		}
	}
}

func TestRefreshCoalescingCooldownTimeoutSecretSafetyAndPassivePreservation(t *testing.T) {
	dir := t.TempDir()
	var clockMu sync.Mutex
	now := time.Date(2026, 12, 9, 15, 10, 12, 0, time.UTC)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	var calls atomic.Int32
	gate := make(chan struct{})
	var probeResult *types.ProviderUsageSnapshot
	var probeErr error
	var probeMu sync.Mutex

	strat := &stubUsageStrategy{
		refresh: func(_ context.Context, _ *types.ProviderUsageSnapshot, _ *provider.UsageRefreshContext) (*types.ProviderUsageSnapshot, error) {
			calls.Add(1)
			<-gate
			probeMu.Lock()
			defer probeMu.Unlock()
			return probeResult, probeErr
		},
	}

	svc := NewService(Options{
		DataDir:         dir,
		ResolveStrategy: func() StrategyProvider { return strat },
		Now:             getNow,
		RefreshCooldown: 15 * time.Second,
		RefreshTimeout:  80 * time.Millisecond,
	})
	defer svc.Close()

	// 1. Concurrent calls (even with force=true) coalesce into a single probe.
	resetStr := getNow().Add(time.Minute).UTC().Format("2006-01-02T15:04:05.000Z")
	resSnap := makeSubscription(provider.BuildUsageWindow(300, 40, &resetStr, "", ""))
	probeMu.Lock()
	probeResult = &resSnap
	probeMu.Unlock()

	var wg sync.WaitGroup
	results := make([]*types.ProviderUsageSnapshot, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		results[0] = svc.Refresh(context.Background(), false)
	}()
	require.Eventually(t, func() bool { return calls.Load() == 1 }, time.Second, 2*time.Millisecond)
	go func() {
		defer wg.Done()
		results[1] = svc.Refresh(context.Background(), true)
	}()
	time.Sleep(10 * time.Millisecond)
	close(gate)
	wg.Wait()

	require.Equal(t, int32(1), calls.Load())
	require.Equal(t, "manual_refresh", results[0].Source)
	require.Equal(t, "manual_refresh", results[1].Source)

	// 2. Cooldown blocks non-forced refresh for 15s, force bypasses cooldown.
	gate = make(chan struct{})
	close(gate)
	_ = svc.Refresh(context.Background(), false)
	require.Equal(t, int32(1), calls.Load())

	advance(14999 * time.Millisecond)
	_ = svc.Refresh(context.Background(), false)
	require.Equal(t, int32(1), calls.Load())

	_ = svc.Refresh(context.Background(), true)
	require.Equal(t, int32(2), calls.Load())

	advance(15 * time.Second)
	_ = svc.Refresh(context.Background(), false)
	require.Equal(t, int32(3), calls.Load())

	// 3. Timeout discards late probe result and returns cached snapshot.
	lateGate := make(chan struct{})
	strat.setRefresh(func(_ context.Context, _ *types.ProviderUsageSnapshot, _ *provider.UsageRefreshContext) (*types.ProviderUsageSnapshot, error) {
		<-lateGate
		late := makeSubscription(provider.BuildUsageWindow(300, 95, &resetStr, "", ""))
		return &late, nil
	})
	timedOut := svc.Refresh(context.Background(), true)
	require.NotNil(t, timedOut)
	require.Equal(t, 60.0, timedOut.Windows[0].RemainingPercent)
	close(lateGate)
	time.Sleep(15 * time.Millisecond)
	require.Equal(t, 60.0, svc.GetSnapshot().Windows[0].RemainingPercent)

	// 4. Refresh error NEVER leaks into logger or disk cache.
	var stderrBuf bytes.Buffer
	logger.SetWritersForTests(nil, &stderrBuf)
	defer logger.SetWritersForTests(nil, nil)

	svc.Clear()
	strat.setRefresh(func(_ context.Context, _ *types.ProviderUsageSnapshot, _ *provider.UsageRefreshContext) (*types.ProviderUsageSnapshot, error) {
		return nil, errors.New("Authorization: Bearer fixture-opaque-api-key")
	})
	require.Nil(t, svc.Refresh(context.Background(), true))
	require.Empty(t, stderrBuf.String())
	rawDisk, err := os.ReadFile(filepath.Join(dir, "provider-usage.json"))
	require.NoError(t, err)
	require.Equal(t, "null", string(rawDisk))

	// 5. Passive update arriving while refresh is in-flight is preserved when refresh resolves.
	probeStarted := make(chan struct{})
	probeRelease := make(chan struct{})
	strat.setRefresh(func(_ context.Context, _ *types.ProviderUsageSnapshot, _ *provider.UsageRefreshContext) (*types.ProviderUsageSnapshot, error) {
		close(probeStarted)
		<-probeRelease
		stale := makeSubscription(provider.BuildUsageWindow(300, 20, &resetStr, "", ""))
		return &stale, nil
	})
	svc.RecordPassiveUpdate(makeSubscription(provider.BuildUsageWindow(300, 10, &resetStr, "", "")))
	doneCh := make(chan *types.ProviderUsageSnapshot, 1)
	go func() {
		doneCh <- svc.Refresh(context.Background(), true)
	}()
	<-probeStarted
	newer := makeSubscription(provider.BuildUsageWindow(300, 30, &resetStr, "", ""))
	newer.SessionUsage = provider.BuildSessionUsage(20, 2, 0, nil)
	svc.RecordPassiveUpdate(newer)
	close(probeRelease)
	merged := <-doneCh
	require.NotNil(t, merged)
	require.Equal(t, 30.0, merged.Windows[0].UsedPercent)
	require.Equal(t, int64(20), merged.SessionUsage.InputTokens)
}

func TestCredentialRotationInvalidatesLiveAndAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	credFile := filepath.Join(dir, "fixture-auth.json")
	t.Setenv("ANTHROPIC_API_KEY", "fixture-api-key-one")

	strat := &stubUsageStrategy{files: []string{credFile}}
	makeSvc := func() *ProviderUsageService {
		return NewService(Options{
			DataDir:         dir,
			ResolveStrategy: func() StrategyProvider { return strat },
		})
	}

	svc := makeSvc()
	defer svc.Close()

	snap := provider.NewUsageSnapshot("claude-code", "api_key")
	snap.SessionUsage = provider.BuildSessionUsage(1, 2, 0, nil)
	svc.RecordPassiveUpdate(snap)
	require.NotNil(t, svc.GetSnapshot())
	require.Equal(t, int64(0), svc.NotBeforeMs())

	// Rotating env var clears snapshot and advances notBeforeMs.
	t.Setenv("ANTHROPIC_API_KEY", "fixture-api-key-two")
	require.Nil(t, svc.GetSnapshot())
	require.Greater(t, svc.NotBeforeMs(), int64(0))

	// Modifying credential file invalidates both live and restarted services.
	require.NoError(t, os.WriteFile(credFile, []byte("oauth-one"), 0o600))
	svc.RecordPassiveUpdate(makeSubscription(provider.BuildUsageWindow(300, 10, nil, "", "")))
	require.NotNil(t, svc.GetSnapshot())

	require.NoError(t, os.WriteFile(credFile, []byte("oauth-two"), 0o600))
	restarted := makeSvc()
	defer restarted.Close()
	require.Nil(t, restarted.GetSnapshot())
	require.Nil(t, svc.GetSnapshot())
	require.Greater(t, restarted.NotBeforeMs(), int64(0))
}

func TestRecordQuotaFailureFixedMessagesAndRecovery(t *testing.T) {
	dir := t.TempDir()
	svc := NewService(Options{DataDir: dir})
	defer svc.Close()

	svc.RecordQuotaFailure("HTTP 429 insufficient_quota Authorization: Bearer fixture-sensitive-details")
	snap := svc.GetSnapshot()
	require.NotNil(t, snap)
	require.Equal(t, "quota_failure", snap.Source)
	require.Equal(t, "exhausted", snap.Status)
	require.NotNil(t, snap.QuotaError)
	require.Equal(t, "quota exhausted", *snap.QuotaError)

	raw, err := os.ReadFile(filepath.Join(dir, "provider-usage.json"))
	require.NoError(t, err)
	require.NotContains(t, string(raw), "Authorization")
	require.NotContains(t, string(raw), "fixture-sensitive-details")

	// Healthy passive update clears quota_error.
	healthy := provider.NewUsageSnapshot("claude-code", "api_key")
	healthy.Status = "healthy"
	healthy.SessionUsage = provider.BuildSessionUsage(3, 4, 0, nil)
	svc.RecordPassiveUpdate(healthy)
	recovered := svc.GetSnapshot()
	require.Equal(t, "healthy", recovered.Status)
	require.Nil(t, recovered.QuotaError)

	// Auth failure sets auth_required.
	svc.RecordQuotaFailure("HTTP 401 unauthorized")
	require.Equal(t, "auth_required", svc.GetSnapshot().Status)
}

func TestPassiveMetricsPreserveBalanceAndAuthThroughCredentialReset(t *testing.T) {
	svc := NewService(Options{DataDir: t.TempDir()})
	defer svc.Close()
	snap := provider.NewUsageSnapshot("claude-code", "api_key")
	snap.Kind = "prepaid_balance"
	snap.Status = "auth_required"
	svc.RecordPassiveUpdate(snap)
	svc.AccumulateSessionUsage(*provider.BuildSessionUsage(12, 5, 0, nil))
	got := svc.GetSnapshot()
	require.NotNil(t, got)
	require.Equal(t, "auth_required", got.Status)
	require.Equal(t, "prepaid_balance", got.Kind)
	require.Equal(t, int64(12), got.SessionUsage.InputTokens)
	svc.BeginCredentialChange()
	svc.RecordPassiveUpdate(snap)
	require.Nil(t, svc.GetSnapshot())
	svc.Clear()
	svc.AccumulateSessionUsage(*provider.BuildSessionUsage(1, 0, 0, nil))
	require.NotNil(t, svc.GetSnapshot())
	require.Equal(t, int64(1), svc.GetSnapshot().SessionUsage.InputTokens)
}

func TestInconclusiveRefreshCannotClearAuthenticationFailure(t *testing.T) {
	strat := &stubUsageStrategy{}
	svc := NewService(Options{DataDir: t.TempDir(), ResolveStrategy: func() StrategyProvider { return strat }})
	defer svc.Close()
	snap := provider.NewUsageSnapshot("gemini", "oauth")
	snap.Status = "auth_required"
	svc.RecordPassiveUpdate(snap)
	strat.setRefresh(func(context.Context, *types.ProviderUsageSnapshot, *provider.UsageRefreshContext) (*types.ProviderUsageSnapshot, error) {
		unknown := provider.NewUsageSnapshot("gemini", "oauth")
		return &unknown, nil
	})
	require.Equal(t, "auth_required", svc.Refresh(context.Background(), true).Status)
	strat.setRefresh(func(context.Context, *types.ProviderUsageSnapshot, *provider.UsageRefreshContext) (*types.ProviderUsageSnapshot, error) {
		healthy := provider.NewUsageSnapshot("gemini", "oauth")
		healthy.Status = "healthy"
		return &healthy, nil
	})
	require.Equal(t, "healthy", svc.Refresh(context.Background(), true).Status)
}

func TestRefreshDoesNotTreatCalculatedRolloverAsProviderObservation(t *testing.T) {
	for _, concurrent := range []string{"none", "snapshot", "session", "provider"} {
		t.Run(concurrent, func(t *testing.T) {
			base := time.Now().UTC().Truncate(time.Millisecond)
			var seconds atomic.Int64
			now := func() time.Time { return base.Add(time.Duration(seconds.Load()) * time.Second) }
			oldReset := base.Add(time.Second).Format(time.RFC3339Nano)
			newReset := base.Add(5 * time.Hour).Format(time.RFC3339Nano)
			reading := func(used float64, reset string) types.ProviderUsageSnapshot {
				return makeSubscription(provider.BuildUsageWindow(300, used, &reset, "", ""))
			}
			strat := &stubUsageStrategy{}
			opts := Options{DataDir: t.TempDir(), ResolveStrategy: func() StrategyProvider { return strat }, Now: now}
			svc := NewService(opts)
			defer svc.Close()
			svc.RecordPassiveUpdate(reading(90, oldReset))
			var probes atomic.Int32
			strat.setRefresh(func(_ context.Context, _ *types.ProviderUsageSnapshot, _ *provider.UsageRefreshContext) (*types.ProviderUsageSnapshot, error) {
				probes.Add(1)
				seconds.Store(2)
				switch concurrent {
				case "snapshot":
					svc.GetSnapshot()
				case "session":
					tokens := provider.NewUsageSnapshot("claude-code", "oauth")
					tokens.SessionUsage = provider.BuildSessionUsage(33, 7, nil, nil)
					svc.RecordPassiveUpdate(tokens)
				case "provider":
					svc.RecordPassiveUpdate(reading(63, newReset))
				}
				fresh := reading(27, newReset)
				return &fresh, nil
			})
			expected := 27.0
			if concurrent == "provider" {
				expected = 63
			}
			snap := svc.Refresh(context.Background(), false)
			require.NotNil(t, snap)
			require.Len(t, snap.Windows, 1)
			require.Equal(t, expected, snap.Windows[0].UsedPercent)
			require.NotNil(t, snap.Windows[0].ResetsAt)
			if concurrent == "session" {
				require.NotNil(t, snap.SessionUsage)
				require.Equal(t, int64(33), snap.SessionUsage.InputTokens)
			}
			require.Equal(t, snap, svc.Refresh(context.Background(), false))
			require.Equal(t, int32(1), probes.Load())
			restarted := NewService(opts)
			defer restarted.Close()
			require.Equal(t, snap, restarted.GetSnapshot())
		})
	}
}

func TestUsageNotificationsKeepPublicationOrderDuringSlowListener(t *testing.T) {
	svc := NewService(Options{DataDir: t.TempDir()})
	defer svc.Close()
	firstSeen := make(chan struct{})
	resume := make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	delivered := make(chan float64, 4)
	svc.Subscribe(func(snap *types.ProviderUsageSnapshot) {
		if snap == nil {
			delivered <- -1
			return
		}
		remaining := snap.Windows[0].RemainingPercent
		if remaining == 90 {
			close(firstSeen)
			<-resume
		}
		delivered <- remaining
		if remaining == 0 {
			// A listener may re-enter the service. Clear must follow this event.
			svc.Clear()
		}
	})
	first := makeSubscription(provider.BuildUsageWindow(300, 10, nil, "", ""))
	first.ObservedAt = "2026-02-11T00:00:00Z"
	last := makeSubscription(provider.BuildUsageWindow(300, 100, nil, "", ""))
	last.ObservedAt = "2026-02-11T00:00:01Z"
	var workers sync.WaitGroup
	workers.Go(func() { svc.RecordPassiveUpdate(first) })
	select {
	case <-firstSeen:
	case <-time.After(3 * time.Second):
		t.Fatal("missing first observation")
	}
	secondDone := make(chan struct{})
	workers.Go(func() { svc.RecordPassiveUpdate(last); close(secondDone) })
	select {
	case <-secondDone:
	case <-time.After(3 * time.Second):
		t.Fatal("blocked update behind listener")
	}
	release()
	workers.Wait()
	close(delivered)
	var values []float64
	for v := range delivered {
		values = append(values, v)
	}
	require.Equal(t, []float64{90, 0, -1}, values)
	require.Nil(t, svc.GetSnapshot())
}

func TestOlderPassiveQuotaCannotReplaceNewerWindowOrLoseUsage(t *testing.T) {
	svc := NewService(Options{DataDir: t.TempDir()})
	defer svc.Close()
	current := makeSubscription(provider.BuildUsageWindow(300, 100, nil, "", ""))
	current.ObservedAt = "2026-02-11T00:00:01Z"
	current.SessionUsage = provider.BuildSessionUsage(3, 2, 0, nil)
	svc.RecordPassiveUpdate(current)
	older := makeSubscription(provider.BuildUsageWindow(300, 10, nil, "", ""), provider.BuildUsageWindow(10080, 20, nil, "", ""))
	older.ObservedAt = "2026-02-11T00:00:00Z"
	older.SessionUsage = provider.BuildSessionUsage(4, 1, 0, nil)
	svc.RecordPassiveUpdate(older)
	snap := svc.GetSnapshot()
	require.NotNil(t, snap)
	require.Equal(t, current.ObservedAt, snap.ObservedAt)
	require.Equal(t, "exhausted", snap.Status)
	require.Len(t, snap.Windows, 2)
	require.Zero(t, snap.Windows[0].RemainingPercent)
	require.Equal(t, float64(80), snap.Windows[1].RemainingPercent)
	require.Equal(t, int64(7), snap.SessionUsage.InputTokens)
	tied := makeSubscription(provider.BuildUsageWindow(300, 25, nil, "", ""))
	tied.ObservedAt = current.ObservedAt
	svc.RecordPassiveUpdate(tied)
	require.Equal(t, float64(75), svc.GetSnapshot().Windows[0].RemainingPercent)
}
