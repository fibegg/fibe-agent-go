package usage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/logger"
	"github.com/fibegg/fibe-agent-go/internal/provider"
	"github.com/fibegg/fibe-agent-go/internal/types"
	"github.com/google/uuid"
)

const (
	// DefaultProvider matches strategy-registry.service.ts DEFAULT_PROVIDER.
	DefaultProvider = "claude-code"

	// DefaultRefreshCooldown is the 15-second cooldown between non-forced manual refreshes.
	DefaultRefreshCooldown = 15 * time.Second

	// DefaultRefreshTimeout is the 5-second ceiling on a single strategy usage probe.
	DefaultRefreshTimeout = 5 * time.Second

	// maxTimerDuration matches JS setTimeout's 2^31 - 1 ms ceiling.
	maxTimerDuration = time.Duration(math.MaxInt32) * time.Millisecond
)

var relevantEnvRe = regexp.MustCompile(`^(?:FIBE_AGENT_ID|AGENT_(?:PROVIDER|AUTH_MODE|CREDENTIALS_JSON|RUNTIME_FILES_JSON)|PROVIDER_ARGS|(?:CLAUDE|ANTHROPIC|OPENAI|CODEX|GEMINI|GOOGLE|ANTIGRAVITY|AGY|CURSOR|OPENCODE|OPENROUTER|DEEPSEEK)_.+|.*_API_KEY|SESSION_DIR)$`)

// UsageResponse is the exact JSON envelope for GET /api/provider-usage and POST /api/provider-usage/refresh.
type UsageResponse struct {
	ProviderUsage *types.ProviderUsageSnapshot `json:"providerUsage"`
}

// StrategyProvider is the minimal subset of provider.Strategy required by ProviderUsageService.
// Every provider.Strategy satisfies this interface directly.
type StrategyProvider interface {
	ProviderUsageCredentialFiles() []string
	RefreshProviderUsage(ctx context.Context, cached *types.ProviderUsageSnapshot, refreshCtx *provider.UsageRefreshContext) (*types.ProviderUsageSnapshot, error)
}

// Options configures ProviderUsageService.
type Options struct {
	DataDir         string
	ResolveStrategy func() StrategyProvider
	GetModel        func() string
	Now             func() time.Time
	RefreshCooldown time.Duration
	RefreshTimeout  time.Duration
}

type usageIdentityRecord struct {
	Credential     string `json:"credential"`
	NotBeforeMs    int64  `json:"notBeforeMs"`
	SnapshotDigest string `json:"snapshotDigest"`
}

type inFlightRefresh struct {
	done   chan struct{}
	result *types.ProviderUsageSnapshot
}

// Listener receives provider usage snapshot updates (or nil when cleared/rotated).
type Listener func(snapshot *types.ProviderUsageSnapshot)

// ApplyWindowRollover rolls over expired windows on snap and clears quota_error when all windows reset.
func ApplyWindowRollover(snap types.ProviderUsageSnapshot, nowMs int64) types.ProviderUsageSnapshot {
	return provider.ApplyWindowRollover(snap, nowMs)
}

// CredentialIdentity computes the SHA-256 identity hash over relevant process environment
// variables, optional OpenCode provider config, and the active strategy's credential files.
func CredentialIdentity(files []string) string {
	return CredentialIdentityFromEnv(files, os.Environ())
}

// CredentialIdentityFromEnv computes the SHA-256 identity hash from an explicit environ slice.
func CredentialIdentityFromEnv(files []string, environ []string) string {
	h := sha256.New()

	envMap := make(map[string]string, len(environ))
	var matchedKeys []string
	for _, kv := range environ {
		eq := strings.IndexByte(kv, '=')
		if eq <= 0 {
			continue
		}
		k := kv[:eq]
		v := kv[eq+1:]
		envMap[k] = v
		if k != "OPENCODE_CONFIG_CONTENT" && relevantEnvRe.MatchString(k) {
			matchedKeys = append(matchedKeys, k)
		}
	}
	sort.Strings(matchedKeys)
	for _, k := range matchedKeys {
		pairJSON, _ := marshalJSONNoEscape([]string{k, envMap[k]})
		_, _ = h.Write(pairJSON)
	}

	// OpenCode regenerates its MCP config independently of credentials.
	if p := envMap["AGENT_PROVIDER"]; p == "opencode" || p == "opencodex" {
		raw := envMap["OPENCODE_CONFIG_CONTENT"]
		if raw == "" {
			raw = "{}"
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(raw), &parsed); err == nil {
			providers := parsed["provider"]
			if providers == nil {
				providers = map[string]any{}
			}
			if b, err := marshalJSONNoEscape(providers); err == nil {
				_, _ = h.Write(b)
			}
		}
	}

	unique := make(map[string]struct{}, len(files))
	var sortedFiles []string
	for _, f := range files {
		if f == "" {
			continue
		}
		if _, seen := unique[f]; !seen {
			unique[f] = struct{}{}
			sortedFiles = append(sortedFiles, f)
		}
	}
	sort.Strings(sortedFiles)
	for _, file := range sortedFiles {
		data, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		_, _ = h.Write([]byte(file))
		_, _ = h.Write(data)
	}

	return hex.EncodeToString(h.Sum(nil))
}

// ProviderUsageService tracks, persists, merges, rolls over, and refreshes provider usage snapshots
// with automatic credential-identity invalidation and secret-safe error handling.
type ProviderUsageService struct {
	log             *logger.Logger
	directory       string
	snapshotFile    string
	identityFile    string
	resolveStrategy func() StrategyProvider
	getModel        func() string
	now             func() time.Time
	refreshCooldown time.Duration
	refreshTimeout  time.Duration

	mu                         sync.Mutex
	closed                     bool
	listeners                  map[uint64]Listener
	nextListenerID             uint64
	snapshot                   *types.ProviderUsageSnapshot
	identity                   string
	notBeforeMs                int64
	generation                 int64
	lastRefreshAt              time.Time
	hasLastRefresh             bool
	inFlight                   *inFlightRefresh
	rolloverTimer              *time.Timer
	persistencePending         bool
	credentialChangeInProgress bool
}

// NewService constructs a ProviderUsageService and hydrates cached usage from disk if
// the persisted credential identity still matches.
func NewService(opts Options) *ProviderUsageService {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	cooldown := opts.RefreshCooldown
	if cooldown <= 0 {
		cooldown = DefaultRefreshCooldown
	}
	timeout := opts.RefreshTimeout
	if timeout <= 0 {
		timeout = DefaultRefreshTimeout
	}

	s := &ProviderUsageService{
		log:             logger.New("ProviderUsageService"),
		directory:       opts.DataDir,
		snapshotFile:    filepath.Join(opts.DataDir, "provider-usage.json"),
		identityFile:    filepath.Join(opts.DataDir, ".provider-usage-identity.json"),
		resolveStrategy: opts.ResolveStrategy,
		getModel:        opts.GetModel,
		now:             nowFn,
		refreshCooldown: cooldown,
		refreshTimeout:  timeout,
		listeners:       make(map[uint64]Listener),
	}

	s.identity = s.currentIdentity()
	var loadedIdentity *usageIdentityRecord
	if rawID, err := os.ReadFile(s.identityFile); err == nil {
		var rec usageIdentityRecord
		if json.Unmarshal(rawID, &rec) == nil {
			loadedIdentity = &rec
			if rec.Credential == s.identity {
				s.notBeforeMs = rec.NotBeforeMs
				if rawSnap, err := os.ReadFile(s.snapshotFile); err == nil {
					if cached := readCachedSnapshot(rawSnap); cached != nil &&
						cached.SchemaVersion == 1 &&
						cached.Windows != nil &&
						snapshotDigest(cached) == rec.SnapshotDigest {
						s.snapshot = cached
					}
				}
			}
		}
	}

	if loadedIdentity == nil || loadedIdentity.Credential != s.identity {
		_, snapErr := os.Stat(s.snapshotFile)
		if loadedIdentity != nil || snapErr == nil {
			s.notBeforeMs = s.now().UnixMilli()
		} else {
			s.notBeforeMs = 0
		}
		s.persistLocked()
	}

	s.GetSnapshot()
	return s
}

// Close stops the rollover timer, clears listeners, and invalidates in-flight probes.
func (s *ProviderUsageService) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	if s.rolloverTimer != nil {
		s.rolloverTimer.Stop()
		s.rolloverTimer = nil
	}
	clear(s.listeners)
	s.generation++
}

// Destroy is an alias for Close matching NestJS OnModuleDestroy.
func (s *ProviderUsageService) Destroy() {
	s.Close()
}

// Subscribe registers a callback invoked whenever the published snapshot changes.
// Returns an unsubscribe function.
func (s *ProviderUsageService) Subscribe(listener Listener) func() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || listener == nil {
		return func() {}
	}
	s.nextListenerID++
	id := s.nextListenerID
	s.listeners[id] = listener
	return func() {
		s.mu.Lock()
		delete(s.listeners, id)
		s.mu.Unlock()
	}
}

// GetGeneration checks for credential changes and returns the current generation counter.
func (s *ProviderUsageService) GetGeneration() int64 {
	s.mu.Lock()
	listeners, snap := s.checkCredentialsLocked()
	gen := s.generation
	s.mu.Unlock()
	notifyListeners(listeners, snap)
	return gen
}

// NotBeforeMs returns the credential-rotation floor timestamp in Unix milliseconds.
func (s *ProviderUsageService) NotBeforeMs() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.notBeforeMs
}

// GetSnapshot checks for credential changes, rolls over expired windows, retries pending
// persistence if needed, and returns a deep copy of the current snapshot (or nil).
func (s *ProviderUsageService) GetSnapshot() *types.ProviderUsageSnapshot {
	s.mu.Lock()
	var pending []pendingNotification
	if ls, snap := s.checkCredentialsLocked(); len(ls) > 0 {
		pending = append(pending, pendingNotification{listeners: ls, snapshot: snap})
	}
	if s.snapshot != nil {
		rolled := provider.ApplyWindowRollover(*s.snapshot, s.now().UnixMilli())
		if ls, snap := s.publishLocked(&rolled, false); len(ls) > 0 {
			pending = append(pending, pendingNotification{listeners: ls, snapshot: snap})
		}
	}
	if s.persistencePending {
		s.persistLocked()
	}
	out := cloneSnapshot(s.snapshot)
	s.mu.Unlock()

	for _, n := range pending {
		notifyListeners(n.listeners, n.snapshot)
	}
	return out
}

// GetResponse returns the HTTP response envelope for GET /api/provider-usage.
func (s *ProviderUsageService) GetResponse() UsageResponse {
	return UsageResponse{ProviderUsage: provider.UsageForAPI(s.GetSnapshot())}
}

// RecordPassiveUpdate merges a passive provider usage snapshot into the current state,
// accumulating session token/cost usage and preserving sparse fields across updates.
func (s *ProviderUsageService) RecordPassiveUpdate(update types.ProviderUsageSnapshot, generation ...int64) {
	s.mu.Lock()
	var pending []pendingNotification
	if ls, snap := s.checkCredentialsLocked(); len(ls) > 0 {
		pending = append(pending, pendingNotification{listeners: ls, snapshot: snap})
	}
	expectedGen := s.generation
	if len(generation) > 0 {
		expectedGen = generation[0]
	}
	if expectedGen != s.generation || s.credentialChangeInProgress {
		s.mu.Unlock()
		for _, n := range pending {
			notifyListeners(n.listeners, n.snapshot)
		}
		return
	}

	// Ensure current snapshot has rollover applied before merging.
	if s.snapshot != nil {
		rolled := provider.ApplyWindowRollover(*s.snapshot, s.now().UnixMilli())
		if ls, snap := s.publishLocked(&rolled, false); len(ls) > 0 {
			pending = append(pending, pendingNotification{listeners: ls, snapshot: snap})
		}
	}
	current := s.snapshot
	var previous *types.ProviderUsageSnapshot
	if current != nil && sameScope(*current, update) {
		previous = current
	}

	mergedWindows := mergeWindows(previous, update.Windows)

	kind := update.Kind
	if kind == "status_only" && previous != nil {
		kind = previous.Kind
	}

	quotaError := cloneStrPtr(update.QuotaError)
	if quotaError == nil {
		if len(update.Windows) > 0 || update.Status == "healthy" {
			quotaError = nil
		} else if previous != nil {
			quotaError = cloneStrPtr(previous.QuotaError)
		}
	}

	authMode := update.AuthMode
	if authMode == "unknown" && previous != nil {
		authMode = previous.AuthMode
	}

	planLabel := cloneStrPtr(update.PlanLabel)
	if planLabel == nil && previous != nil {
		planLabel = cloneStrPtr(previous.PlanLabel)
	}

	overageStatus := cloneStrPtr(update.OverageStatus)
	if overageStatus == nil && previous != nil {
		overageStatus = cloneStrPtr(previous.OverageStatus)
	}

	usingOverage := update.UsingOverage
	if update.Kind != "subscription" && previous != nil {
		usingOverage = previous.UsingOverage
	}

	status := update.Status
	if status == "unknown" && previous != nil {
		status = previous.Status
	}
	if quotaError != nil && *quotaError != "" && status != "auth_required" {
		status = "exhausted"
	}

	balance := cloneBalance(update.Balance)
	if balance == nil && previous != nil {
		balance = cloneBalance(previous.Balance)
	}

	var prevSession *types.SessionUsageMetrics
	if previous != nil {
		prevSession = previous.SessionUsage
	}

	merged := update
	merged.Kind = kind
	merged.AuthMode = authMode
	merged.Windows = mergedWindows
	merged.PlanLabel = planLabel
	merged.OverageStatus = overageStatus
	merged.UsingOverage = usingOverage
	merged.Status = status
	merged.QuotaError = quotaError
	merged.Balance = balance
	merged.SessionUsage = provider.AddSessionUsage(prevSession, update.SessionUsage)

	finalSnap := provider.ApplyWindowRollover(merged, s.now().UnixMilli())
	if ls, snap := s.publishLocked(&finalSnap, false); len(ls) > 0 {
		pending = append(pending, pendingNotification{listeners: ls, snapshot: snap})
	}
	s.mu.Unlock()

	for _, n := range pending {
		notifyListeners(n.listeners, n.snapshot)
	}
}

// AccumulateSessionUsage adds per-turn token/cost accounting onto the active usage snapshot.
func (s *ProviderUsageService) AccumulateSessionUsage(usage types.SessionUsageMetrics, generation ...int64) {
	current := s.GetSnapshot()
	provName := activeProviderName(current)
	authMode := "unknown"
	var subprovider *string
	if current != nil {
		authMode = current.AuthMode
		subprovider = cloneStrPtr(current.Subprovider)
	}
	snap := provider.NewUsageSnapshot(provName, authMode)
	snap.Subprovider = subprovider
	snap.SessionUsage = cloneSessionUsage(&usage)
	// Token counts convey neither balance type nor authentication status.
	if current != nil {
		snap.Kind = "status_only"
		snap.Status = "unknown"
	} else {
		snap.Status = "healthy"
	}
	snap.ObservedAt = s.now().UTC().Format("2006-01-02T15:04:05.000Z")
	s.RecordPassiveUpdate(snap, generation...)
}

// RecordQuotaFailure classifies raw provider error output into a fixed, secret-free quota
// or auth_required status without persisting any raw provider text.
func (s *ProviderUsageService) RecordQuotaFailure(output string, generation ...int64) {
	s.mu.Lock()
	var pending []pendingNotification
	if ls, snap := s.checkCredentialsLocked(); len(ls) > 0 {
		pending = append(pending, pendingNotification{listeners: ls, snapshot: snap})
	}
	expectedGen := s.generation
	if len(generation) > 0 {
		expectedGen = generation[0]
	}
	if expectedGen != s.generation || s.credentialChangeInProgress {
		s.mu.Unlock()
		for _, n := range pending {
			notifyListeners(n.listeners, n.snapshot)
		}
		return
	}

	failure := types.DetectProviderFailure(output)
	isAuth := (failure != nil && (failure.Kind == "auth" || failure.Kind == "missing_credentials")) ||
		types.IsProviderAuthFailureMessage(output)

	var quotaErr *string
	if failure != nil {
		switch failure.Kind {
		case "quota":
			msg := "quota exhausted"
			quotaErr = &msg
		case "rate_limit":
			msg := "rate limit reached"
			quotaErr = &msg
		}
	}
	if !isAuth && quotaErr == nil {
		s.mu.Unlock()
		for _, n := range pending {
			notifyListeners(n.listeners, n.snapshot)
		}
		return
	}

	if s.snapshot != nil {
		rolled := provider.ApplyWindowRollover(*s.snapshot, s.now().UnixMilli())
		if ls, snap := s.publishLocked(&rolled, false); len(ls) > 0 {
			pending = append(pending, pendingNotification{listeners: ls, snapshot: snap})
		}
	}

	var current types.ProviderUsageSnapshot
	if s.snapshot != nil {
		current = *cloneSnapshot(s.snapshot)
	} else {
		current = provider.NewUsageSnapshot(activeProviderName(nil), "unknown")
	}

	status := "exhausted"
	if isAuth {
		status = "auth_required"
	} else if current.OverageStatus != nil && *current.OverageStatus == "allowed" && current.UsingOverage {
		status = "warning"
	}

	if equalStrPtr(current.QuotaError, quotaErr) && current.Status == status {
		s.mu.Unlock()
		for _, n := range pending {
			notifyListeners(n.listeners, n.snapshot)
		}
		return
	}

	current.QuotaError = quotaErr
	current.Status = status
	current.Source = "quota_failure"
	current.ObservedAt = s.now().UTC().Format("2006-01-02T15:04:05.000Z")
	if ls, snap := s.publishLocked(&current, false); len(ls) > 0 {
		pending = append(pending, pendingNotification{listeners: ls, snapshot: snap})
	}
	s.mu.Unlock()

	for _, n := range pending {
		notifyListeners(n.listeners, n.snapshot)
	}
}

// BeginCredentialChange suspends passive/refresh writes and clears cached usage while credentials rotate.
func (s *ProviderUsageService) BeginCredentialChange() {
	s.mu.Lock()
	s.credentialChangeInProgress = true
	ls, snap := s.clearLocked()
	s.mu.Unlock()
	notifyListeners(ls, snap)
}

// FinishCredentialChange re-enables usage recording after credential rotation completes.
func (s *ProviderUsageService) FinishCredentialChange() {
	s.mu.Lock()
	s.credentialChangeInProgress = false
	s.mu.Unlock()
}

// Clear resets cached usage, increments generation, sets notBeforeMs to now, persists null, and notifies subscribers.
func (s *ProviderUsageService) Clear() {
	s.mu.Lock()
	s.credentialChangeInProgress = false
	ls, snap := s.clearLocked()
	s.mu.Unlock()
	notifyListeners(ls, snap)
}

func (s *ProviderUsageService) clearLocked() ([]Listener, *types.ProviderUsageSnapshot) {
	s.generation++
	s.inFlight = nil
	s.hasLastRefresh = false
	s.lastRefreshAt = time.Time{}
	s.notBeforeMs = s.now().UnixMilli()
	return s.publishLocked(nil, true)
}

// Refresh probes the active strategy for fresh provider usage, coalescing concurrent callers
// (even when force is true), enforcing the 15s cooldown (unless force is true) and 5s timeout,
// and suppressing all strategy error messages to prevent credential leaks.
func (s *ProviderUsageService) Refresh(ctx context.Context, force bool) *types.ProviderUsageSnapshot {
	cached := s.GetSnapshot()

	s.mu.Lock()
	if s.credentialChangeInProgress {
		s.mu.Unlock()
		return nil
	}
	if s.inFlight != nil {
		call := s.inFlight
		s.mu.Unlock()
		if ctx != nil {
			select {
			case <-call.done:
			case <-ctx.Done():
				return s.GetSnapshot()
			}
		} else {
			<-call.done
		}
		return cloneSnapshot(call.result)
	}
	now := s.now()
	if !force && s.hasLastRefresh && now.Sub(s.lastRefreshAt) < s.refreshCooldown {
		s.mu.Unlock()
		return cached
	}

	gen := s.generation
	notBefore := s.notBeforeMs
	s.lastRefreshAt = now
	s.hasLastRefresh = true
	cachedCopy := cloneSnapshot(s.snapshot)

	call := &inFlightRefresh{done: make(chan struct{})}
	s.inFlight = call
	s.mu.Unlock()

	go s.runRefreshProbe(call, gen, notBefore, cachedCopy)

	if ctx != nil {
		select {
		case <-call.done:
		case <-ctx.Done():
			return s.GetSnapshot()
		}
	} else {
		<-call.done
	}
	return cloneSnapshot(call.result)
}

// RefreshResponse returns the HTTP response envelope for POST /api/provider-usage/refresh.
func (s *ProviderUsageService) RefreshResponse(ctx context.Context, force bool) UsageResponse {
	return UsageResponse{ProviderUsage: provider.UsageForAPI(s.Refresh(ctx, force))}
}

func (s *ProviderUsageService) runRefreshProbe(
	call *inFlightRefresh,
	gen int64,
	notBeforeMs int64,
	cachedCopy *types.ProviderUsageSnapshot,
) {
	var result *types.ProviderUsageSnapshot
	defer func() {
		s.mu.Lock()
		if s.inFlight == call {
			s.inFlight = nil
		}
		call.result = cloneSnapshot(result)
		close(call.done)
		s.mu.Unlock()
	}()

	if gen != s.GetGeneration() {
		result = s.GetSnapshot()
		return
	}

	var strat StrategyProvider
	if s.resolveStrategy != nil {
		strat = s.resolveStrategy()
	}
	if strat == nil {
		result = s.GetSnapshot()
		return
	}

	model := ""
	if s.getModel != nil {
		model = s.getModel()
	}

	probeCtx, cancel := context.WithTimeout(context.Background(), s.refreshTimeout)
	defer cancel()

	type probeOutcome struct {
		snap *types.ProviderUsageSnapshot
		err  error
	}
	ch := make(chan probeOutcome, 1)
	go func() {
		defer func() {
			if recover() != nil {
				ch <- probeOutcome{}
			}
		}()
		up, err := strat.RefreshProviderUsage(probeCtx, cloneSnapshot(cachedCopy), &provider.UsageRefreshContext{
			NotBeforeMs: notBeforeMs,
			Model:       model,
		})
		ch <- probeOutcome{snap: up, err: err}
	}()

	var update *types.ProviderUsageSnapshot
	select {
	case out := <-ch:
		// Never log errors from RefreshProviderUsage: they may carry bearer tokens or API keys.
		if out.err == nil && out.snap != nil {
			update = out.snap
		}
	case <-probeCtx.Done():
		update = nil
	}

	if update == nil || gen != s.GetGeneration() {
		result = s.GetSnapshot()
		return
	}

	s.mu.Lock()
	var pending []pendingNotification
	if ls, snap := s.checkCredentialsLocked(); len(ls) > 0 {
		pending = append(pending, pendingNotification{listeners: ls, snapshot: snap})
	}
	if gen != s.generation {
		result = cloneSnapshot(s.snapshot)
		s.mu.Unlock()
		for _, n := range pending {
			notifyListeners(n.listeners, n.snapshot)
		}
		return
	}

	// Compare both snapshots on the same clock. A reset calculated by
	// GetSnapshot, the timer or this refresh is not a newer passive reading.
	nowMs := s.now().UnixMilli()
	if cachedCopy != nil {
		rolled := provider.ApplyWindowRollover(*cachedCopy, nowMs)
		cachedCopy = &rolled
	}
	if s.snapshot != nil {
		rolled := provider.ApplyWindowRollover(*s.snapshot, nowMs)
		if ls, snap := s.publishLocked(&rolled, false); len(ls) > 0 {
			pending = append(pending, pendingNotification{listeners: ls, snapshot: snap})
		}
	}
	latest := s.snapshot
	latestChanged := !reflect.DeepEqual(latest, cachedCopy)
	var previous *types.ProviderUsageSnapshot
	if latest != nil && sameScope(*latest, *update) {
		previous = latest
	}
	if latest != nil && latestChanged && previous == nil {
		result = cloneSnapshot(latest)
		s.mu.Unlock()
		for _, n := range pending {
			notifyListeners(n.listeners, n.snapshot)
		}
		return
	}

	winOrder := make([]string, 0, len(update.Windows))
	winMap := make(map[string]types.UsageWindow, len(update.Windows))
	for _, w := range update.Windows {
		if _, exists := winMap[w.ID]; !exists {
			winOrder = append(winOrder, w.ID)
		}
		winMap[w.ID] = w
	}

	if previous != nil && latestChanged && update.Status != "auth_required" {
		for _, w := range previous.Windows {
			var before *types.UsageWindow
			if cachedCopy != nil {
				for i := range cachedCopy.Windows {
					if cachedCopy.Windows[i].ID == w.ID {
						before = &cachedCopy.Windows[i]
						break
					}
				}
			}
			_, inUpdate := winMap[w.ID]
			if !inUpdate || !reflect.DeepEqual(before, &w) {
				if !inUpdate {
					winOrder = append(winOrder, w.ID)
				}
				winMap[w.ID] = w
			}
		}
	}

	finalWindows := make([]types.UsageWindow, 0, len(winOrder))
	for _, id := range winOrder {
		finalWindows = append(finalWindows, winMap[id])
	}

	quotaError := cloneStrPtr(update.QuotaError)
	if len(update.Windows) == 0 && update.Balance == nil && update.Status != "auth_required" {
		if previous != nil && previous.QuotaError != nil {
			quotaError = cloneStrPtr(previous.QuotaError)
		}
	}

	sessionUsage := cloneSessionUsage(update.SessionUsage)
	if previous != nil && previous.SessionUsage != nil {
		sessionUsage = cloneSessionUsage(previous.SessionUsage)
	}

	merged := *cloneSnapshot(update)
	if previous != nil && previous.Status == "auth_required" && update.Status == "unknown" && len(update.Windows) == 0 && update.Balance == nil {
		// A failed or inconclusive probe cannot establish a fresh login.
		merged.Status = "auth_required"
	}
	merged.Windows = finalWindows
	merged.SessionUsage = sessionUsage
	merged.QuotaError = quotaError
	merged.Source = "manual_refresh"

	finalSnap := provider.ApplyWindowRollover(merged, nowMs)
	if ls, snap := s.publishLocked(&finalSnap, false); len(ls) > 0 {
		pending = append(pending, pendingNotification{listeners: ls, snapshot: snap})
	}
	result = cloneSnapshot(s.snapshot)
	s.mu.Unlock()

	for _, n := range pending {
		notifyListeners(n.listeners, n.snapshot)
	}
}

type pendingNotification struct {
	listeners []Listener
	snapshot  *types.ProviderUsageSnapshot
}

func (s *ProviderUsageService) currentIdentity() string {
	var files []string
	if s.resolveStrategy != nil {
		func() {
			defer func() { _ = recover() }()
			if strat := s.resolveStrategy(); strat != nil {
				files = strat.ProviderUsageCredentialFiles()
			}
		}()
	}
	return CredentialIdentity(files)
}

func (s *ProviderUsageService) checkCredentialsLocked() ([]Listener, *types.ProviderUsageSnapshot) {
	id := s.currentIdentity()
	if id != s.identity {
		s.identity = id
		return s.clearLocked()
	}
	return nil, nil
}

func (s *ProviderUsageService) publishLocked(snapshot *types.ProviderUsageSnapshot, force bool) ([]Listener, *types.ProviderUsageSnapshot) {
	var normalized *types.ProviderUsageSnapshot
	if snapshot != nil {
		normalized = cloneSnapshot(snapshot)
		if normalized.Windows == nil {
			normalized.Windows = []types.UsageWindow{}
		}
	}
	changed := snapshotJSONString(s.snapshot) != snapshotJSONString(normalized)
	if !changed && !force {
		if s.rolloverTimer == nil {
			s.scheduleRolloverLocked()
		}
		return nil, nil
	}
	s.snapshot = normalized
	s.persistLocked()
	s.scheduleRolloverLocked()
	if len(s.listeners) == 0 {
		return nil, nil
	}
	ls := make([]Listener, 0, len(s.listeners))
	for _, fn := range s.listeners {
		ls = append(ls, fn)
	}
	return ls, cloneSnapshot(s.snapshot)
}

func (s *ProviderUsageService) persistLocked() {
	if s.directory == "" {
		return
	}
	if err := os.MkdirAll(s.directory, 0o755); err != nil {
		s.persistencePending = true
		s.log.Warn("Could not persist provider usage")
		return
	}
	// With a changed credential, clear the old data before binding the new identity.
	if err := atomicWriteJSON(s.snapshotFile, cachedSnapshot(s.snapshot)); err != nil {
		s.persistencePending = true
		s.log.Warn("Could not persist provider usage")
		return
	}
	rec := usageIdentityRecord{
		Credential:     s.identity,
		NotBeforeMs:    s.notBeforeMs,
		SnapshotDigest: snapshotDigest(s.snapshot),
	}
	if err := atomicWriteJSON(s.identityFile, rec); err != nil {
		s.persistencePending = true
		s.log.Warn("Could not persist provider usage")
		return
	}
	s.persistencePending = false
}

func (s *ProviderUsageService) scheduleRolloverLocked() {
	if s.rolloverTimer != nil {
		s.rolloverTimer.Stop()
		s.rolloverTimer = nil
	}
	if s.closed || s.snapshot == nil || len(s.snapshot.Windows) == 0 {
		return
	}
	var earliestMs int64
	found := false
	for _, w := range s.snapshot.Windows {
		if w.ResetsAt == nil || *w.ResetsAt == "" {
			continue
		}
		iso := provider.ISODate(*w.ResetsAt)
		if iso == nil {
			continue
		}
		t, err := time.Parse(time.RFC3339Nano, *iso)
		if err != nil {
			continue
		}
		ms := t.UnixMilli()
		if !found || ms < earliestMs {
			earliestMs = ms
			found = true
		}
	}
	if !found {
		return
	}

	delayMs := earliestMs - s.now().UnixMilli()
	delay := time.Duration(delayMs) * time.Millisecond
	if delay < time.Millisecond {
		delay = time.Millisecond
	}
	if delay > maxTimerDuration {
		delay = maxTimerDuration
	}

	gen := s.generation
	s.rolloverTimer = time.AfterFunc(delay, func() {
		s.mu.Lock()
		if s.closed || s.generation != gen {
			s.mu.Unlock()
			return
		}
		s.rolloverTimer = nil
		s.mu.Unlock()
		s.GetSnapshot()
	})
}

func notifyListeners(listeners []Listener, snap *types.ProviderUsageSnapshot) {
	for _, fn := range listeners {
		fn(cloneSnapshot(snap))
	}
}

func sameScope(a, b types.ProviderUsageSnapshot) bool {
	return a.Provider == b.Provider &&
		equalStrPtr(a.Subprovider, b.Subprovider) &&
		(a.AuthMode == b.AuthMode || a.AuthMode == "unknown" || b.AuthMode == "unknown")
}

func mergeWindows(previous *types.ProviderUsageSnapshot, updates []types.UsageWindow) []types.UsageWindow {
	order := make([]string, 0, len(updates))
	byID := make(map[string]types.UsageWindow, len(updates))
	if previous != nil {
		for _, w := range previous.Windows {
			if _, exists := byID[w.ID]; !exists {
				order = append(order, w.ID)
			}
			byID[w.ID] = w
		}
	}
	for _, w := range updates {
		if _, exists := byID[w.ID]; !exists {
			order = append(order, w.ID)
		}
		byID[w.ID] = w
	}
	out := make([]types.UsageWindow, 0, len(order))
	for _, id := range order {
		out = append(out, byID[id])
	}
	return out
}

func activeProviderName(current *types.ProviderUsageSnapshot) string {
	if current != nil && current.Provider != "" {
		return current.Provider
	}
	if p := os.Getenv("AGENT_PROVIDER"); p != "" {
		return p
	}
	return DefaultProvider
}

// Include later restrictions in the private cache and its digest, while
// keeping the public usage contract to one active window per duration.
type snapshotCache struct {
	*types.ProviderUsageSnapshot
	AfterReset map[string][]types.UsageWindow `json:"after_reset,omitempty"`
}

func cachedSnapshot(snap *types.ProviderUsageSnapshot) *snapshotCache {
	if snap == nil {
		return nil
	}
	cache := &snapshotCache{ProviderUsageSnapshot: snap}
	for _, w := range snap.Windows {
		if len(w.AfterReset) > 0 {
			if cache.AfterReset == nil {
				cache.AfterReset = make(map[string][]types.UsageWindow)
			}
			cache.AfterReset[w.ID] = w.AfterReset
		}
	}
	return cache
}

func readCachedSnapshot(raw []byte) *types.ProviderUsageSnapshot {
	var cache snapshotCache
	if json.Unmarshal(raw, &cache) != nil || cache.ProviderUsageSnapshot == nil {
		return nil
	}
	for i, w := range cache.Windows {
		cache.Windows[i].AfterReset = cache.AfterReset[w.ID]
	}
	return cache.ProviderUsageSnapshot
}

func snapshotJSONString(snap *types.ProviderUsageSnapshot) string {
	b, _ := marshalJSONNoEscape(cachedSnapshot(snap))
	return string(b)
}

func snapshotDigest(snap *types.ProviderUsageSnapshot) string {
	sum := sha256.Sum256([]byte(snapshotJSONString(snap)))
	return hex.EncodeToString(sum[:])
}

func atomicWriteJSON(filePath string, value any) error {
	data, err := marshalJSONNoEscape(value)
	if err != nil {
		return err
	}
	tmpPath := filePath + "." + uuid.NewString() + ".tmp"
	defer func() { _ = os.Remove(tmpPath) }()
	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, filePath)
}

func marshalJSONNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	out := buf.Bytes()
	if len(out) > 0 && out[len(out)-1] == '\n' {
		out = out[:len(out)-1]
	}
	return out, nil
}

func equalStrPtr(a, b *string) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func cloneStrPtr(s *string) *string {
	if s == nil {
		return nil
	}
	c := *s
	return &c
}

func cloneFloatPtr(f *float64) *float64 {
	if f == nil {
		return nil
	}
	c := *f
	return &c
}

func cloneBoolPtr(b *bool) *bool {
	if b == nil {
		return nil
	}
	c := *b
	return &c
}

func cloneBalance(b *types.UsageBalance) *types.UsageBalance {
	if b == nil {
		return nil
	}
	return &types.UsageBalance{
		Currency:    b.Currency,
		Remaining:   cloneFloatPtr(b.Remaining),
		Limit:       cloneFloatPtr(b.Limit),
		Used:        cloneFloatPtr(b.Used),
		Granted:     cloneFloatPtr(b.Granted),
		ToppedUp:    cloneFloatPtr(b.ToppedUp),
		Unlimited:   b.Unlimited,
		IsFreeTier:  b.IsFreeTier,
		IsAvailable: cloneBoolPtr(b.IsAvailable),
		ResetsAt:    cloneStrPtr(b.ResetsAt),
	}
}

func cloneSessionUsage(u *types.SessionUsageMetrics) *types.SessionUsageMetrics {
	if u == nil {
		return nil
	}
	return &types.SessionUsageMetrics{
		InputTokens:       u.InputTokens,
		OutputTokens:      u.OutputTokens,
		CachedInputTokens: u.CachedInputTokens,
		TotalCostUSD:      cloneFloatPtr(u.TotalCostUSD),
	}
}

func cloneSnapshot(s *types.ProviderUsageSnapshot) *types.ProviderUsageSnapshot {
	if s == nil {
		return nil
	}
	wins := make([]types.UsageWindow, len(s.Windows))
	for i, w := range s.Windows {
		wins[i] = w
		wins[i].ResetsAt = cloneStrPtr(w.ResetsAt)
		wins[i].AfterReset = append([]types.UsageWindow(nil), w.AfterReset...)
		for j, next := range w.AfterReset {
			wins[i].AfterReset[j].ResetsAt = cloneStrPtr(next.ResetsAt)
		}
	}
	return &types.ProviderUsageSnapshot{
		SchemaVersion:   s.SchemaVersion,
		Kind:            s.Kind,
		Provider:        s.Provider,
		Subprovider:     cloneStrPtr(s.Subprovider),
		AuthMode:        s.AuthMode,
		PlanLabel:       cloneStrPtr(s.PlanLabel),
		Status:          s.Status,
		PrimaryWindowID: cloneStrPtr(s.PrimaryWindowID),
		Windows:         wins,
		OverageStatus:   cloneStrPtr(s.OverageStatus),
		UsingOverage:    s.UsingOverage,
		Balance:         cloneBalance(s.Balance),
		SessionUsage:    cloneSessionUsage(s.SessionUsage),
		QuotaError:      cloneStrPtr(s.QuotaError),
		Source:          s.Source,
		ObservedAt:      s.ObservedAt,
		Refreshable:     s.Refreshable,
	}
}
