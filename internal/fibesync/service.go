package fibesync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/logger"
	"github.com/fibegg/fibe-agent-go/internal/persistence"
	"github.com/fibegg/fibe-agent-go/internal/provider"
	"github.com/fibegg/fibe-agent-go/internal/types"
	"github.com/google/uuid"
)

// MobileEvent identifies one of the push notification event kinds accepted by Fibe API.
type MobileEvent string

const (
	MobileEventReplyReady     MobileEvent = "reply_ready"
	MobileEventInputNeeded    MobileEvent = "input_needed"
	MobileEventApprovalNeeded MobileEvent = "approval_needed"
	MobileEventFailed         MobileEvent = "failed"
	MobileEventWorking        MobileEvent = "working"
	MobileEventQueued         MobileEvent = "queued"
	MobileEventStopped        MobileEvent = "stopped"
	MobileEventIdle           MobileEvent = "idle"
)

const (
	defaultDebounce       = 500 * time.Millisecond
	defaultRetryInitial   = 1000 * time.Millisecond
	defaultRetryMax       = 30 * time.Second
	defaultOversizedRetry = 10 * time.Minute
	defaultRequestTimeout = 30 * time.Second
	defaultMobileTimeout  = 5 * time.Second
	maxMobilePending      = 128
	// After an outage or a start many conversations can wait to be copied.
	maxParallelUploads = 4
	// How long a deletion waits for an upload of the same conversation before it breaks the upload off. Fibe waits two
	// seconds for the answer to the deletion.
	forgetTimeout = time.Second
	// How long after a change the state file is written.
	stateWriteDelay = 50 * time.Millisecond
)

// Config supplies Fibe API target and sync feature flags to FibeSyncService.
type Config interface {
	IsFibeSyncEnabled() bool
	IsFibeHydrateEnabled() bool
	GetFibeApiUrl() string
	GetFibeApiKey() string
	GetFibeAgentId() string
	GetFibeOwnerProofHeaders() map[string]string
}

// StaticConfig is a simple value implementation of Config useful for standalone tools and tests.
type StaticConfig struct {
	SyncEnabled       bool
	HydrateEnabled    bool
	APIURL            string
	APIKey            string
	AgentID           string
	OwnerProofHeaders map[string]string
}

func (c StaticConfig) IsFibeSyncEnabled() bool    { return c.SyncEnabled }
func (c StaticConfig) IsFibeHydrateEnabled() bool { return c.HydrateEnabled }
func (c StaticConfig) GetFibeApiUrl() string      { return c.APIURL }
func (c StaticConfig) GetFibeApiKey() string      { return c.APIKey }
func (c StaticConfig) GetFibeAgentId() string     { return c.AgentID }
func (c StaticConfig) GetFibeOwnerProofHeaders() map[string]string {
	if len(c.OwnerProofHeaders) == 0 {
		return nil
	}
	out := make(map[string]string, len(c.OwnerProofHeaders))
	for k, v := range c.OwnerProofHeaders {
		out[k] = v
	}
	return out
}

var (
	positiveIntRe   = regexp.MustCompile(`^[1-9]\d*$`)
	schemePrefixRe  = regexp.MustCompile(`(?i)^https?://`)
	trailingPortRe  = regexp.MustCompile(`:\d+$`)
	trailingSlashRe = regexp.MustCompile(`/+$`)
)

// OwnerContext holds validated FIBE owner/principal environment metadata.
type OwnerContext struct {
	OwnerType            string
	OwnerID              string
	PrincipalType        string
	PrincipalID          string
	AuthorizationVersion int
}

// ReadOwnerContext parses and validates FIBE_OWNER_* / FIBE_PRINCIPAL_* / FIBE_AUTHORIZATION_VERSION
// from getenv (matching owner-context.ts).
func ReadOwnerContext(getenv func(string) string) (*OwnerContext, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	ownerType := getenv("FIBE_OWNER_TYPE")
	ownerID := getenv("FIBE_OWNER_ID")
	if ownerType == "" && ownerID == "" {
		return nil, nil
	}
	if (ownerType != "Player" && ownerType != "Team") || !positiveIntRe.MatchString(ownerID) {
		return nil, errors.New("Invalid FIBE owner context")
	}
	principalType := getenv("FIBE_PRINCIPAL_TYPE")
	principalID := getenv("FIBE_PRINCIPAL_ID")
	if (principalType != "" || principalID != "") &&
		((principalType != "Player" && principalType != "TeamServicePrincipal") || !positiveIntRe.MatchString(principalID)) {
		return nil, errors.New("Invalid FIBE principal context")
	}
	versionStr := getenv("FIBE_AUTHORIZATION_VERSION")
	version := 0
	if versionStr != "" {
		if versionStr != "1" && versionStr != "2" {
			return nil, errors.New("Invalid FIBE authorization version")
		}
		if versionStr == "1" {
			version = 1
		} else {
			version = 2
		}
	}
	return &OwnerContext{
		OwnerType:            ownerType,
		OwnerID:              ownerID,
		PrincipalType:        principalType,
		PrincipalID:          principalID,
		AuthorizationVersion: version,
	}, nil
}

// OwnerProofHeaders returns X-Fibe-Expected-Owner-* headers for ctx, or nil if ctx is nil.
func OwnerProofHeaders(ctx *OwnerContext) map[string]string {
	if ctx == nil {
		return nil
	}
	return map[string]string{
		"X-Fibe-Expected-Owner-Type": ctx.OwnerType,
		"X-Fibe-Expected-Owner-ID":   ctx.OwnerID,
	}
}

// ResolveFibeAPIURL resolves FIBE_DOMAIN into a normalized base URL matching ConfigService.getFibeApiUrl.
func ResolveFibeAPIURL(domain string) string {
	domain = strings.TrimSpace(domain)
	if domain == "" {
		return ""
	}
	explicitScheme := schemePrefixRe.FindString(domain)
	withoutScheme := schemePrefixRe.ReplaceAllString(domain, "")
	withoutScheme = trailingSlashRe.ReplaceAllString(withoutScheme, "")
	host := trailingPortRe.ReplaceAllString(withoutScheme, "")
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	localHost := host == "localhost" ||
		strings.HasSuffix(host, ".test") ||
		!strings.Contains(host, ".") ||
		net.ParseIP(host) != nil
	var protocol string
	if explicitScheme != "" {
		protocol = strings.TrimSuffix(explicitScheme, "://")
	} else if localHost {
		protocol = "http"
	} else {
		protocol = "https"
	}
	return protocol + "://" + withoutScheme
}

// NewConfigFromEnv constructs a StaticConfig from standard FIBE_* environment variables.
func NewConfigFromEnv() (StaticConfig, error) {
	ownerCtx, err := ReadOwnerContext(os.Getenv)
	if err != nil {
		return StaticConfig{}, err
	}
	return StaticConfig{
		SyncEnabled:       os.Getenv("FIBE_SYNC_ENABLED") == "true",
		HydrateEnabled:    os.Getenv("FIBE_HYDRATE_ON_INIT") == "true",
		APIURL:            ResolveFibeAPIURL(os.Getenv("FIBE_DOMAIN")),
		APIKey:            os.Getenv("FIBE_API_KEY"),
		AgentID:           os.Getenv("FIBE_AGENT_ID"),
		OwnerProofHeaders: OwnerProofHeaders(ownerCtx),
	}, nil
}

// Options configures optional dependencies and timing parameters for FibeSyncService.
type Options struct {
	SettingsStore *FibeSyncSettingsStore
	// StateFile keeps the IDs of conversations with changes that Fibe has not received, for ResendUnsent after a
	// restart. Empty keeps them in memory only.
	StateFile      string
	HTTPClient     *http.Client
	Now            func() time.Time
	Debounce       time.Duration
	RetryInitial   time.Duration
	RetryMax       time.Duration
	OversizedRetry time.Duration
	RequestTimeout time.Duration
	MobileTimeout  time.Duration
	PaceFunc       func(nBytes int) time.Duration
}

type putOutcome int

const (
	outcomeOK putOutcome = iota
	outcomeUnauthorized
	outcomeRefused
	outcomeFailed
)

type syncStatus int

const (
	syncDone syncStatus = iota
	syncRetry
	// syncRetryLater is for a refused API key: it can be accepted again, but not within seconds.
	syncRetryLater
)

type syncResult struct {
	status syncStatus
	bytes  int
}

type syncedItem struct {
	digest  string
	retryAt time.Time
}

type pendingSync struct {
	syncType         SyncType
	conversationID   string
	getContent       func() string
	timer            *time.Timer
	syncing          bool
	uploadCtx        context.Context
	abortUpload      context.CancelFunc
	flushed          chan struct{} // closed when the upload that syncing stands for has ended
	version          uint64
	attemptedVersion uint64
	retryCount       int
}

type mobileJob struct {
	preview        *pendingSync
	previewVersion uint64
	url            string
	apiKey         string
	owner          map[string]string
	body           []byte
}

type mobileQueue struct {
	jobs    []mobileJob
	running bool
}

// FibeSyncService manages debounced, paced, delta-batched background sync,
// remote hydration, provider usage syncing, and mobile push notifications.
type FibeSyncService struct {
	cfg            Config
	settingsStore  *FibeSyncSettingsStore
	log            *logger.Logger
	httpClient     *http.Client
	noRedirClient  *http.Client
	now            func() time.Time
	debounce       time.Duration
	retryInitial   time.Duration
	retryMax       time.Duration
	oversizedRetry time.Duration
	requestTimeout time.Duration
	mobileTimeout  time.Duration
	paceFunc       func(int) time.Duration

	rootCtx    context.Context
	rootCancel context.CancelFunc

	mu             sync.Mutex
	stopped        bool
	pendingSyncs   map[string]*pendingSync
	synced         map[string]map[string]syncedItem
	notBefore      map[string]time.Time
	pendingUsage   []byte
	syncingUsage   bool
	mobileQueues   map[string]*mobileQueue
	mobilePending  int
	activeUploads  int
	uploadFinished chan struct{}
	activeWorkers  int
	workersIdle    chan struct{}

	// stateWriter is nil without a state file. savedUnsent is what the file holds, and unsent what it held at the
	// start until ResendUnsent has run.
	stateWriter *persistence.SequentialJSONWriter
	savedUnsent map[string]struct{}
	unsent      []string
}

// NewService constructs a FibeSyncService with a bounded memory-lean HTTP connection pool.
func NewService(cfg Config, opts ...Options) *FibeSyncService {
	var o Options
	if len(opts) > 0 {
		o = opts[0]
	}
	client := o.HTTPClient
	if client == nil {
		transport := &http.Transport{
			MaxIdleConns:        8,
			MaxIdleConnsPerHost: 4,
			IdleConnTimeout:     30 * time.Second,
			DialContext: (&net.Dialer{
				Timeout:   15 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ForceAttemptHTTP2: true,
		}
		client = &http.Client{Transport: transport}
	}
	noRedir := &http.Client{
		Transport: client.Transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("redirects are not allowed")
		},
	}

	nowFn := o.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	debounce := o.Debounce
	if debounce <= 0 {
		debounce = defaultDebounce
	}
	retryInitial := o.RetryInitial
	if retryInitial <= 0 {
		retryInitial = defaultRetryInitial
	}
	retryMax := o.RetryMax
	if retryMax <= 0 {
		retryMax = defaultRetryMax
	}
	oversizedRetry := o.OversizedRetry
	if oversizedRetry <= 0 {
		oversizedRetry = defaultOversizedRetry
	}
	reqTimeout := o.RequestTimeout
	if reqTimeout <= 0 {
		reqTimeout = defaultRequestTimeout
	}
	mobileTimeout := o.MobileTimeout
	if mobileTimeout <= 0 {
		mobileTimeout = defaultMobileTimeout
	}
	paceFn := o.PaceFunc
	if paceFn == nil {
		paceFn = SyncPaceDuration
	}

	rootCtx, rootCancel := context.WithCancel(context.Background())

	s := &FibeSyncService{
		cfg:            cfg,
		settingsStore:  o.SettingsStore,
		log:            logger.New("FibeSyncService"),
		httpClient:     client,
		noRedirClient:  noRedir,
		now:            nowFn,
		debounce:       debounce,
		retryInitial:   retryInitial,
		retryMax:       retryMax,
		oversizedRetry: oversizedRetry,
		requestTimeout: reqTimeout,
		mobileTimeout:  mobileTimeout,
		paceFunc:       paceFn,
		rootCtx:        rootCtx,
		rootCancel:     rootCancel,
		pendingSyncs:   make(map[string]*pendingSync),
		synced:         make(map[string]map[string]syncedItem),
		notBefore:      make(map[string]time.Time),
		mobileQueues:   make(map[string]*mobileQueue),
	}
	if o.StateFile != "" {
		s.openState(o.StateFile)
	}
	return s
}

func (s *FibeSyncService) openState(path string) {
	raw, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(raw, &s.unsent)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		s.log.Warn(fmt.Sprintf("Could not read which conversations wait for Fibe sync: %v", err))
	}
	s.savedUnsent = make(map[string]struct{}, len(s.unsent))
	for _, id := range s.unsent {
		s.savedUnsent[id] = struct{}{}
	}
	s.stateWriter = persistence.NewSequentialJSONWriter(persistence.Options{
		FilePath:    path,
		Debounce:    stateWriteDelay,
		GetSnapshot: s.saveUnsent,
		OnWriteFailure: func(error) {
			// The next change has to write again.
			s.mu.Lock()
			clear(s.savedUnsent)
			s.mu.Unlock()
		},
	})
}

// saveUnsent returns the conversations with messages or activity that Fibe has not received yet.
func (s *FibeSyncService) saveUnsent() any {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.savedUnsent)
	for _, id := range s.unsent {
		s.savedUnsent[id] = struct{}{}
	}
	for _, p := range s.pendingSyncs {
		if p.syncType != SyncTypeProviderTraffic {
			s.savedUnsent[p.conversationID] = struct{}{}
		}
	}
	ids := slices.AppendSeq(make([]string, 0, len(s.savedUnsent)), maps.Keys(s.savedUnsent))
	slices.Sort(ids)
	return ids
}

// ResendUnsent calls resend for every conversation with changes that Fibe had not received when the Agent stopped.
// Conversations that Fibe has are not sent again: a copy that a person removed there would come back.
func (s *FibeSyncService) ResendUnsent(resend func(conversationID string)) {
	// Leave each ID in the restart snapshot until its callback has had a
	// chance to queue the live work. Forget may remove later IDs meanwhile.
	s.mu.Lock()
	for len(s.unsent) > 0 {
		id := s.unsent[0]
		s.mu.Unlock()
		resend(id)
		s.mu.Lock()
		if len(s.unsent) > 0 && s.unsent[0] == id {
			s.unsent = s.unsent[1:]
		}
	}
	s.unsent = nil
	s.mu.Unlock()
}

// NotifyMobile enqueues an ordered per-conversation mobile push callback to Fibe API.
// Not gated by FIBE_SYNC_ENABLED; retries once on 429/5xx/network error and drops if >= 128 pending.
func (s *FibeSyncService) NotifyMobile(kind MobileEvent, conversationID string, messageID string) {
	if conversationID == "" {
		return
	}
	apiUrl := s.cfg.GetFibeApiUrl()
	apiKey := s.cfg.GetFibeApiKey()
	agentID := s.cfg.GetFibeAgentId()
	if apiUrl == "" || apiKey == "" || agentID == "" {
		return
	}

	payload := struct {
		Kind           MobileEvent `json:"kind"`
		ConversationID string      `json:"conversation_id"`
		EventID        string      `json:"event_id"`
		OccurredAt     int64       `json:"occurred_at"`
		MessageID      string      `json:"message_id,omitempty"`
	}{
		Kind:           kind,
		ConversationID: conversationID,
		EventID:        uuid.NewString(),
		OccurredAt:     s.now().Unix(),
		MessageID:      messageID,
	}
	body, err := marshalJSONNoEscape(payload)
	if err != nil {
		return
	}

	job := mobileJob{
		url:    fmt.Sprintf("%s/api/agents/%s/mobile-push", apiUrl, encodeURIComponent(agentID)),
		apiKey: apiKey,
		owner:  s.cfg.GetFibeOwnerProofHeaders(),
		body:   body,
	}

	s.mu.Lock()
	if s.stopped || s.mobilePending >= maxMobilePending {
		s.mu.Unlock()
		return
	}
	if kind == MobileEventReplyReady && messageID != "" {
		if p := s.pendingSyncs[syncKey(SyncTypeMessages, conversationID)]; p != nil {
			job.preview = p
			job.previewVersion = p.version
		}
	}
	s.mobilePending++
	q, exists := s.mobileQueues[conversationID]
	if !exists {
		q = &mobileQueue{}
		s.mobileQueues[conversationID] = q
	}
	q.jobs = append(q.jobs, job)
	if !q.running {
		q.running = true
		s.beginWorkerLocked()
		go s.drainMobileQueue(conversationID, q)
	}
	s.mu.Unlock()
}

func (s *FibeSyncService) drainMobileQueue(conversationID string, q *mobileQueue) {
	defer s.endWorker()
	for {
		s.mu.Lock()
		if s.stopped || len(q.jobs) == 0 {
			s.mobilePending -= len(q.jobs)
			q.jobs = nil
			q.running = false
			if s.mobileQueues[conversationID] == q {
				delete(s.mobileQueues, conversationID)
			}
			s.mu.Unlock()
			return
		}
		job := q.jobs[0]
		q.jobs = q.jobs[1:]
		s.mu.Unlock()

		if job.preview != nil {
			s.flushReplyPreview(job)
		}
		if err := s.sendMobileJob(job); err != nil {
			// Retry once immediately.
			_ = s.sendMobileJob(job)
		}

		s.mu.Lock()
		s.mobilePending--
		s.mu.Unlock()
	}
}

// The API builds a reply preview from synced history. Wait for one upload
// attempt covering this reply, including a newer edit behind an in-flight
// version. A failed transfer keeps its retry timer and cannot suppress push.
// This runs inside a mobile worker, so a service-wide Flush would wait on itself.
func (s *FibeSyncService) flushReplyPreview(job mobileJob) {
	ctx, cancel := context.WithTimeout(s.rootCtx, s.requestTimeout)
	defer cancel()
	p := job.preview
	key := syncKey(SyncTypeMessages, p.conversationID)
	for ctx.Err() == nil {
		s.mu.Lock()
		if s.stopped || s.pendingSyncs[key] != p || (!p.syncing && p.attemptedVersion >= job.previewVersion) {
			s.mu.Unlock()
			return
		}
		var done <-chan struct{}
		switch {
		case p.syncing:
			done = p.flushed
		case s.activeUploads >= maxParallelUploads:
			if s.uploadFinished == nil {
				s.uploadFinished = make(chan struct{})
			}
			done = s.uploadFinished
		default:
			if p.timer != nil {
				p.timer.Stop()
			}
			s.beginFlushLocked(p)
			done = p.flushed
			go s.runPendingFlush(key, p)
		}
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-done:
		}
	}
}

func (s *FibeSyncService) sendMobileJob(job mobileJob) error {
	if s.isStopped() {
		return nil
	}
	ctx, cancel := context.WithTimeout(s.rootCtx, s.mobileTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, job.url, bytes.NewReader(job.body))
	if err != nil {
		return err
	}
	for k, v := range job.owner {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+job.apiKey)

	resp, err := s.noRedirClient.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return errors.New("Temporary failure")
	}
	return nil
}

// SyncMessages schedules a debounced delta sync of conversation messages.
func (s *FibeSyncService) SyncMessages(getContent func() string, conversationID string) {
	s.scheduleSync(SyncTypeMessages, getContent, conversationID)
}

// SyncActivity schedules a debounced delta sync of conversation activity entries.
func (s *FibeSyncService) SyncActivity(getContent func() string, conversationID string) {
	s.scheduleSync(SyncTypeActivity, getContent, conversationID)
}

// SyncRawProviders schedules a debounced delta sync of captured provider traffic.
func (s *FibeSyncService) SyncRawProviders(getContent func() string, conversationID string) {
	s.scheduleSync(SyncTypeProviderTraffic, getContent, conversationID)
}

// SyncProviderUsage coalesces and pushes the latest ProviderUsageSnapshot (or nil on clear) to Fibe API.
func (s *FibeSyncService) SyncProviderUsage(snapshot *types.ProviderUsageSnapshot) {
	if !s.cfg.IsFibeSyncEnabled() {
		return
	}
	// Freeze the body before enqueueing. An encoding error must never replace
	// a pending observation with an explicit null (credential change).
	body, err := marshalJSONNoEscape(struct {
		ProviderUsage *types.ProviderUsageSnapshot `json:"provider_usage"`
	}{ProviderUsage: provider.UsageForAPI(snapshot)})
	if err != nil {
		return
	}

	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	s.pendingUsage = body
	if !s.syncingUsage {
		s.syncingUsage = true
		s.beginWorkerLocked()
		go s.flushProviderUsageLoop()
	}
	s.mu.Unlock()
}

func (s *FibeSyncService) flushProviderUsageLoop() {
	defer s.endWorker()
	for {
		s.mu.Lock()
		if s.stopped || s.pendingUsage == nil {
			s.syncingUsage = false
			s.mu.Unlock()
			return
		}
		body := s.pendingUsage
		s.pendingUsage = nil
		s.mu.Unlock()

		apiUrl := s.cfg.GetFibeApiUrl()
		apiKey := s.cfg.GetFibeApiKey()
		agentID := s.cfg.GetFibeAgentId()
		if apiUrl == "" || apiKey == "" || agentID == "" {
			continue
		}

		ctx, cancel := context.WithTimeout(s.rootCtx, s.requestTimeout)
		endpoint := fmt.Sprintf("%s/api/agents/%s/provider_usage", apiUrl, encodeURIComponent(agentID))
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, bytes.NewReader(body))
		if err == nil {
			for k, v := range s.cfg.GetFibeOwnerProofHeaders() {
				req.Header.Set(k, v)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+apiKey)
			if resp, reqErr := s.noRedirClient.Do(req); reqErr == nil {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
				_ = resp.Body.Close()
			}
		}
		cancel()
	}
}

// A worker may start just as the last one finishes. Watching the current
// interval under mu avoids racing a WaitGroup wait with a new Add at zero.
func (s *FibeSyncService) beginWorkerLocked() {
	if s.activeWorkers == 0 {
		s.workersIdle = make(chan struct{})
	}
	s.activeWorkers++
}

func (s *FibeSyncService) endWorker() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.activeWorkers--
	if s.activeWorkers == 0 {
		close(s.workersIdle)
		s.workersIdle = nil
	}
}

// Flush triggers any debounced pending syncs immediately and waits for all active
// sync, usage, and mobile workers to settle or for ctx to expire.
func (s *FibeSyncService) Flush(ctx context.Context) error {
	// Retry timers for a failed or oversized version retain their backoff.
	// An edit arriving during an upload needs its own attempt before returning.
	for first := true; ; first = false {
		s.mu.Lock()
		if s.stopped {
			s.mu.Unlock()
			return nil
		}
		for key, p := range s.pendingSyncs {
			if p.syncing {
				continue
			}
			if !first && p.attemptedVersion == p.version {
				continue
			}
			if p.timer != nil {
				p.timer.Stop()
			}
			s.beginFlushLocked(p)
			go s.runPendingFlush(key, p)
		}
		done := s.workersIdle
		s.mu.Unlock()
		if done == nil {
			return nil
		}
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Close aborts all in-flight HTTP requests, clears timers and in-memory state, and refuses new work.
func (s *FibeSyncService) Close() {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	s.stopped = true
	for _, p := range s.pendingSyncs {
		if p.timer != nil {
			p.timer.Stop()
			p.timer = nil
		}
	}
	s.pendingUsage = nil
	stateChanged := len(s.savedUnsent)+len(s.unsent)+len(s.pendingSyncs) > 0
	done := s.workersIdle
	s.mu.Unlock()

	s.rootCancel()
	if done != nil {
		<-done
	}
	if s.stateWriter != nil {
		if !stateChanged {
			s.stateWriter.Retire()
		}
		s.stateWriter.Close()
	}

	s.mu.Lock()
	clear(s.pendingSyncs)
	clear(s.synced)
	clear(s.notBefore)
	s.mu.Unlock()
}

// Destroy is an alias for Close matching NestJS OnModuleDestroy.
func (s *FibeSyncService) Destroy() {
	s.Close()
}

// Forget drops the uploads of a conversation that is deleted, and waits for one that is already being sent. Fibe
// removes its copy after the Agent answered, and an upload that arrives later would bring the conversation back.
func (s *FibeSyncService) Forget(conversationID string) {
	type upload struct {
		done  chan struct{}
		abort context.CancelFunc
	}
	var sending []upload
	s.mu.Lock()
	for key, p := range s.pendingSyncs {
		if p.conversationID != conversationID {
			continue
		}
		if p.timer != nil {
			p.timer.Stop()
			p.timer = nil
		}
		if p.syncing {
			sending = append(sending, upload{done: p.flushed, abort: p.abortUpload})
		}
		delete(s.pendingSyncs, key)
	}
	for _, syncType := range []SyncType{SyncTypeMessages, SyncTypeActivity, SyncTypeProviderTraffic} {
		key := syncKey(syncType, conversationID)
		delete(s.notBefore, key)
		delete(s.synced, key)
	}
	_, persisted := s.savedUnsent[conversationID]
	s.unsent = slices.DeleteFunc(s.unsent, func(id string) bool { return id == conversationID })
	s.mu.Unlock()

	// A crash after deletion must not reschedule this ID from the last
	// restart snapshot. Flush after dropping the mutex used by saveUnsent.
	if persisted && s.stateWriter != nil {
		_ = s.stateWriter.Flush(true) // The writer reports any persistence error.
	}

	timeout := time.NewTimer(forgetTimeout)
	defer timeout.Stop()
	for i, current := range sending {
		select {
		case <-current.done:
		case <-timeout.C:
			for _, late := range sending[i:] {
				late.abort()
			}
			for _, late := range sending[i:] {
				<-late.done
			}
			return
		}
	}
}

// isPending is false once the service stopped or the conversation was forgotten.
func (s *FibeSyncService) isPending(key string, p *pendingSync) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.stopped && s.pendingSyncs[key] == p
}

func (s *FibeSyncService) isStopped() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopped
}

type syncTargetInfo struct {
	apiUrl  string
	apiKey  string
	agentID string
}

func (s *FibeSyncService) syncTarget(syncType SyncType) (syncTargetInfo, bool) {
	enabled := s.cfg.IsFibeSyncEnabled()
	if s.settingsStore != nil {
		enabled = s.settingsStore.IsEnabled(syncType)
	}
	if !enabled {
		return syncTargetInfo{}, false
	}
	apiUrl := s.cfg.GetFibeApiUrl()
	apiKey := s.cfg.GetFibeApiKey()
	agentID := s.cfg.GetFibeAgentId()
	if apiUrl == "" || apiKey == "" || agentID == "" {
		return syncTargetInfo{}, false
	}
	return syncTargetInfo{apiUrl: apiUrl, apiKey: apiKey, agentID: agentID}, true
}

func syncKey(syncType SyncType, conversationID string) string {
	return string(syncType) + ":" + conversationID
}

func (s *FibeSyncService) scheduleSync(syncType SyncType, getContent func() string, conversationID string) {
	if _, ok := s.syncTarget(syncType); !ok {
		return
	}
	if conversationID == "" {
		conversationID = "default"
	}
	key := syncKey(syncType, conversationID)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return
	}
	p, exists := s.pendingSyncs[key]
	if !exists {
		p = &pendingSync{
			syncType:       syncType,
			conversationID: conversationID,
			getContent:     getContent,
		}
		s.pendingSyncs[key] = p
		// A conversation leaves the file with the next write only, so after a crash Fibe can get it once more.
		if _, saved := s.savedUnsent[conversationID]; !saved && s.stateWriter != nil && syncType != SyncTypeProviderTraffic {
			s.stateWriter.Schedule()
		}
	}
	p.getContent = getContent
	p.version++
	p.retryCount = 0
	if p.timer != nil {
		p.timer.Stop()
		p.timer = nil
	}
	if !p.syncing {
		s.scheduleFlushLocked(key, p, s.debounce)
	}
}

func (s *FibeSyncService) scheduleFlushLocked(key string, p *pendingSync, minimum time.Duration) {
	if s.stopped {
		return
	}
	now := s.now()
	delay := minimum
	if delay < 0 {
		delay = 0
	}
	if nb, exists := s.notBefore[key]; exists {
		if !nb.After(now) {
			delete(s.notBefore, key)
		} else if rem := nb.Sub(now); rem > delay {
			delay = rem
		}
	}
	if p.timer != nil {
		p.timer.Stop()
	}
	p.timer = time.AfterFunc(delay, func() {
		s.triggerFlushFromTimer(key, p)
	})
}

func (s *FibeSyncService) triggerFlushFromTimer(key string, expected *pendingSync) {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	current := s.pendingSyncs[key]
	if current == nil || current != expected || current.syncing {
		s.mu.Unlock()
		return
	}
	if s.activeUploads >= maxParallelUploads {
		s.scheduleFlushLocked(key, current, s.debounce)
		s.mu.Unlock()
		return
	}
	s.beginFlushLocked(current)
	s.mu.Unlock()

	s.runPendingFlush(key, current)
}

// beginFlushLocked must be followed by runPendingFlush.
func (s *FibeSyncService) beginFlushLocked(p *pendingSync) {
	p.timer = nil
	p.syncing = true
	p.uploadCtx, p.abortUpload = context.WithCancel(s.rootCtx)
	p.flushed = make(chan struct{})
	s.activeUploads++
	s.beginWorkerLocked()
}

func (s *FibeSyncService) runPendingFlush(key string, p *pendingSync) {
	defer s.endWorker()
	flushed, uploadCtx, abort := p.flushed, p.uploadCtx, p.abortUpload
	defer close(flushed)
	defer abort()
	s.flushPending(uploadCtx, key, p)
	s.mu.Lock()
	s.activeUploads--
	if s.uploadFinished != nil {
		close(s.uploadFinished)
		s.uploadFinished = nil
	}
	s.mu.Unlock()
}

func (s *FibeSyncService) flushPending(ctx context.Context, key string, p *pendingSync) {
	s.mu.Lock()
	if s.stopped || s.pendingSyncs[key] != p {
		s.mu.Unlock()
		return
	}
	syncType := p.syncType
	getContent := p.getContent
	version := p.version
	p.attemptedVersion = version
	s.mu.Unlock()

	var content string
	var getErr any
	func() {
		defer func() {
			if r := recover(); r != nil {
				getErr = r
			}
		}()
		content = getContent()
	}()
	if getErr != nil {
		s.log.Error(fmt.Sprintf("Error resolving %s content for sync: %v", syncType, getErr))
		s.mu.Lock()
		if s.pendingSyncs[key] == p {
			delete(s.pendingSyncs, key)
		}
		s.mu.Unlock()
		return
	}

	// Empty content comes from a conversation that was deleted or erased since the upload was asked for.
	var result syncResult
	if content != "" {
		result = s.sync(ctx, p, content)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return
	}
	current := s.pendingSyncs[key]
	if current != p {
		return
	}
	current.syncing = false
	if result.bytes > 0 {
		s.notBefore[key] = s.now().Add(s.paceFunc(result.bytes))
	}
	if result.status == syncRetry {
		s.scheduleRetryLocked(key, current)
		return
	}
	if current.version != version {
		s.scheduleFlushLocked(key, current, s.debounce)
		return
	}
	if result.status == syncRetryLater {
		s.scheduleFlushLocked(key, current, s.oversizedRetry)
		return
	}
	if retryAt, ok := s.nextOversizedRetryLocked(key); ok {
		s.scheduleFlushLocked(key, current, retryAt.Sub(s.now()))
		return
	}
	delete(s.pendingSyncs, key)
}

func (s *FibeSyncService) scheduleRetryLocked(key string, p *pendingSync) {
	shift := p.retryCount
	if shift > 5 {
		shift = 5
	}
	delay := s.retryInitial * time.Duration(1<<shift)
	if delay > s.retryMax {
		delay = s.retryMax
	}
	p.retryCount++
	s.scheduleFlushLocked(key, p, delay)
}

func (s *FibeSyncService) nextOversizedRetryLocked(key string) (time.Time, bool) {
	known := s.synced[key]
	if len(known) == 0 {
		return time.Time{}, false
	}
	var earliest time.Time
	found := false
	for _, item := range known {
		if !item.retryAt.IsZero() && (!found || item.retryAt.Before(earliest)) {
			earliest = item.retryAt
			found = true
		}
	}
	return earliest, found
}

func (s *FibeSyncService) sync(ctx context.Context, p *pendingSync, content string) syncResult {
	syncType, conversationID := p.syncType, p.conversationID
	target, ok := s.syncTarget(syncType)
	if !ok {
		return syncResult{status: syncDone, bytes: 0}
	}
	endpoint := fmt.Sprintf("%s/api/agents/%s/%s", target.apiUrl, encodeURIComponent(target.agentID), syncType)

	items, isArray := ParseSyncItems(content)
	if !isArray {
		bodyBytes, err := marshalJSONNoEscape(struct {
			Content        string `json:"content"`
			ConversationID string `json:"conversation_id"`
		}{Content: content, ConversationID: conversationID})
		if err != nil {
			return syncResult{status: syncDone, bytes: 0}
		}
		nBytes := len(bodyBytes)
		outcome, detail := s.put(ctx, syncType, endpoint, target.apiKey, bodyBytes)
		if outcome == outcomeRefused {
			s.log.Warn(fmt.Sprintf("Fibe sync %s refused: %s (non-array content, %d bytes); not retried until it changes", syncType, detail, nBytes))
		}
		if outcome == outcomeUnauthorized {
			return syncResult{status: syncRetryLater, bytes: nBytes}
		}
		if outcome == outcomeFailed {
			return syncResult{status: syncRetry, bytes: nBytes}
		}
		return syncResult{status: syncDone, bytes: nBytes}
	}

	key := syncKey(syncType, conversationID)
	now := s.now()

	// Take a read snapshot of known digests for this key under lock.
	s.mu.Lock()
	knownSnapshot := make(map[string]syncedItem, len(s.synced[key]))
	for id, item := range s.synced[key] {
		knownSnapshot[id] = item
	}
	s.mu.Unlock()

	plan := PlanSyncBatches(items, conversationID, func(id, digest string) bool {
		item, exists := knownSnapshot[id]
		return exists && item.digest == digest && (item.retryAt.IsZero() || item.retryAt.After(now))
	}, SyncBodyBudgetBytes)

	// Forget vanished ids to bound memory (nothing is deleted remotely).
	s.mu.Lock()
	if known, exists := s.synced[key]; exists {
		for id := range known {
			if _, present := plan.PresentIDs[id]; !present {
				delete(known, id)
			}
		}
		if len(known) == 0 {
			delete(s.synced, key)
		}
	}
	s.mu.Unlock()

	if plan.RefusedIDs > 0 {
		s.log.Warn(fmt.Sprintf("Fibe sync %s skipped %d item(s) whose id the Fibe API refuses (conversation %s)", syncType, plan.RefusedIDs, conversationID))
	}

	totalBytes := 0
	for _, batch := range plan.Batches {
		if !s.isPending(key, p) {
			return syncResult{status: syncRetry, bytes: totalBytes}
		}
		totalBytes += batch.Bytes
		bodyStr := SyncBody(batch.Parts, conversationID)
		outcome, detail := s.put(ctx, syncType, endpoint, target.apiKey, []byte(bodyStr))
		if outcome == outcomeUnauthorized {
			return syncResult{status: syncRetryLater, bytes: totalBytes}
		}
		if outcome == outcomeFailed {
			return syncResult{status: syncRetry, bytes: totalBytes}
		}

		var retryAt time.Time
		if outcome == outcomeRefused {
			retryAt = s.recordRefusal(syncType, conversationID, batch, detail)
		}

		if len(batch.Entries) > 0 {
			s.mu.Lock()
			if s.pendingSyncs[key] == p {
				known, exists := s.synced[key]
				if !exists {
					known = make(map[string]syncedItem, len(batch.Entries))
					s.synced[key] = known
				}
				for _, entry := range batch.Entries {
					known[entry.ID] = syncedItem{digest: entry.Digest, retryAt: retryAt}
				}
			}
			s.mu.Unlock()
		}
	}

	return syncResult{status: syncDone, bytes: totalBytes}
}

func (s *FibeSyncService) recordRefusal(syncType SyncType, conversationID string, batch SyncBatch, detail string) time.Time {
	if len(batch.Entries) == 1 && batch.Bytes > FibeAPIBodyLimitBytes {
		mins := int(s.oversizedRetry / time.Minute)
		s.log.Warn(fmt.Sprintf(
			"Fibe sync %s item %s (conversation %s) was refused: %s. Its sync request is %d bytes and this Fibe API refuses request bodies over %d bytes; upgrade the Fibe API to sync it. Retrying when the item changes or every %d minutes.",
			syncType, batch.Entries[0].ID, conversationID, detail, batch.Bytes, FibeAPIBodyLimitBytes, mins,
		))
		return s.now().Add(s.oversizedRetry)
	}
	s.log.Warn(fmt.Sprintf(
		"Fibe sync %s refused: %s (%d item(s), %d bytes, conversation %s); not retried until those items change",
		syncType, detail, len(batch.Entries), batch.Bytes, conversationID,
	))
	return time.Time{}
}

func (s *FibeSyncService) put(ctx context.Context, syncType SyncType, endpoint, apiKey string, body []byte) (putOutcome, string) {
	if s.isStopped() {
		return outcomeFailed, "Fibe sync is stopped"
	}
	ctx, cancel := context.WithTimeout(ctx, s.requestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, bytes.NewReader(body))
	if err != nil {
		s.log.Warn(fmt.Sprintf("Fibe sync %s error: %v", syncType, err))
		return outcomeFailed, err.Error()
	}
	for k, v := range s.cfg.GetFibeOwnerProofHeaders() {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)

	resp, err := s.httpClient.Do(req)
	if err != nil {
		s.log.Warn(fmt.Sprintf("Fibe sync %s error: %v", syncType, err))
		return outcomeFailed, err.Error()
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return outcomeOK, ""
	}

	textBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	text := string(textBytes)
	if len(text) > 200 {
		text = text[:200]
	}
	statusText := http.StatusText(resp.StatusCode)
	detail := fmt.Sprintf("%d %s", resp.StatusCode, statusText)
	if text != "" {
		detail += " " + text
	}

	if resp.StatusCode == http.StatusRequestEntityTooLarge || resp.StatusCode == http.StatusUnprocessableEntity {
		return outcomeRefused, detail
	}
	s.log.Warn(fmt.Sprintf("Fibe sync %s failed: %s", syncType, detail))
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return outcomeUnauthorized, detail
	}
	return outcomeFailed, detail
}

// HydrateRaw fetches GET /api/agents/{agentId}/{type} and returns the raw JSON value
// of the "content" field (whether JSON string or JSON array), or (nil, false) if disabled,
// missing, 404, non-2xx, null, or errored.
func (s *FibeSyncService) HydrateRaw(ctx context.Context, syncType SyncType) (json.RawMessage, bool) {
	if s.isStopped() || !s.cfg.IsFibeSyncEnabled() || !s.cfg.IsFibeHydrateEnabled() {
		return nil, false
	}
	apiUrl := s.cfg.GetFibeApiUrl()
	apiKey := s.cfg.GetFibeApiKey()
	agentID := s.cfg.GetFibeAgentId()
	if apiUrl == "" || apiKey == "" || agentID == "" {
		return nil, false
	}

	reqCtx, cancel := context.WithTimeout(s.rootCtx, s.requestTimeout)
	defer cancel()
	if ctx != nil {
		stop := context.AfterFunc(ctx, cancel)
		defer stop()
	}

	endpoint := fmt.Sprintf("%s/api/agents/%s/%s", apiUrl, encodeURIComponent(agentID), syncType)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		s.log.Warn(fmt.Sprintf("Fibe hydrate %s error: %v", syncType, err))
		return nil, false
	}
	for k, v := range s.cfg.GetFibeOwnerProofHeaders() {
		req.Header.Set(k, v)
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)

	resp, err := s.httpClient.Do(req)
	if err != nil {
		s.log.Warn(fmt.Sprintf("Fibe hydrate %s error: %v", syncType, err))
		return nil, false
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		if resp.StatusCode != http.StatusNotFound {
			s.log.Warn(fmt.Sprintf("Fibe hydrate %s failed: %d %s", syncType, resp.StatusCode, http.StatusText(resp.StatusCode)))
		}
		return nil, false
	}

	// Read body within the request deadline context.
	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		s.log.Warn(fmt.Sprintf("Fibe hydrate %s error: %v", syncType, err))
		return nil, false
	}

	var envelope struct {
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(bodyBytes, &envelope); err != nil {
		s.log.Warn(fmt.Sprintf("Fibe hydrate %s error: %v", syncType, err))
		return nil, false
	}
	trimmed := bytes.TrimSpace(envelope.Content)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, false
	}
	return trimmed, true
}

// Hydrate fetches remote content for messages or activity as a JSON string.
// If the API returns {"content": "<json string>"}, the string is unquoted;
// if the API returns {"content": [...]}, the raw JSON array string is returned.
func (s *FibeSyncService) Hydrate(ctx context.Context, syncType SyncType) (string, bool) {
	raw, ok := s.HydrateRaw(ctx, syncType)
	if !ok {
		return "", false
	}
	if len(raw) > 0 && raw[0] == '"' {
		var decoded string
		if err := json.Unmarshal(raw, &decoded); err != nil {
			return "", false
		}
		return decoded, true
	}
	return string(raw), true
}

// HydrateFromRemote is an alias for Hydrate.
func (s *FibeSyncService) HydrateFromRemote(ctx context.Context, syncType SyncType) (string, bool) {
	return s.Hydrate(ctx, syncType)
}

func encodeURIComponent(s string) string {
	escaped := url.QueryEscape(s)
	escaped = strings.ReplaceAll(escaped, "+", "%20")
	escaped = strings.ReplaceAll(escaped, "%21", "!")
	escaped = strings.ReplaceAll(escaped, "%27", "'")
	escaped = strings.ReplaceAll(escaped, "%28", "(")
	escaped = strings.ReplaceAll(escaped, "%29", ")")
	escaped = strings.ReplaceAll(escaped, "%2A", "*")
	escaped = strings.ReplaceAll(escaped, "%7E", "~")
	return escaped
}
