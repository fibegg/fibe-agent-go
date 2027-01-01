package orchestrator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/browser"
	"github.com/fibegg/fibe-agent-go/internal/checkpoints"
	"github.com/fibegg/fibe-agent-go/internal/config"
	"github.com/fibegg/fibe-agent-go/internal/conversation"
	"github.com/fibegg/fibe-agent-go/internal/fibesync"
	"github.com/fibegg/fibe-agent-go/internal/logger"
	"github.com/fibegg/fibe-agent-go/internal/mcp"
	"github.com/fibegg/fibe-agent-go/internal/provider"
	"github.com/fibegg/fibe-agent-go/internal/registry"
	"github.com/fibegg/fibe-agent-go/internal/stores"
	"github.com/fibegg/fibe-agent-go/internal/types"
	"github.com/fibegg/fibe-agent-go/internal/uploads"
	"github.com/fibegg/fibe-agent-go/internal/usage"
	"github.com/google/uuid"
)

// Sentinel errors returned by Orchestrator methods for HTTP controller status mapping.
var (
	ErrConversationNotFound        = errors.New("Conversation not found")
	ErrSessionActionUnavailable    = errors.New("Session action unavailable")
	ErrProviderSessionActionFailed = errors.New("Provider session action failed")
	ErrAgentBusy                   = errors.New(types.ErrorCodeAgentBusy)
	ErrStrategyUnavailable         = errors.New("Strategy registry unavailable")
	ErrResetWhileProcessing        = errors.New("Cannot reset while the agent is processing a request.")
	ErrInvalidAgentMode            = errors.New("Invalid agent mode")
)

const messageNotSaved = "Your message was not saved, so the Agent did not receive it. Send it again. If this keeps happening, check the free disk space on the Host of the Agent."

// Options configures Orchestrator dependencies.
type Options struct {
	Config              *config.ConfigService
	ConversationManager *conversation.ConversationManager
	SessionRegistry     *SessionRegistry
	StrategyRegistry    StrategyRegistry
	Uploads             *uploads.UploadsService
	Playgrounds         PlaygroundsReader
	FibeSync            *fibesync.FibeSyncService
	LocalMCP            *mcp.LocalMCPService
	FibeMCPDaemon       *mcp.FibeMCPDaemonService
	HoldProviderTurn    func() func()
	ProviderUsage       *usage.ProviderUsageService
	Checkpoints         *checkpoints.FileCheckpointsService
	AgentModeStore      *stores.AgentModeStore

	// SkipWriteMCPConfig disables writing provider MCP config files during Init (for isolated tests).
	SkipWriteMCPConfig bool
}

// SendMessageRequest holds inputs to SendMessageFromAPI.
type SendMessageRequest struct {
	Text                string          `json:"text"`
	ConversationID      string          `json:"conversationId,omitempty"`
	Images              []string        `json:"images,omitempty"`
	AttachmentFilenames []string        `json:"attachmentFilenames,omitempty"`
	BusyPolicy          BusyPolicy      `json:"busyPolicy,omitempty"`
	RequestID           string          `json:"requestId,omitempty"`
	StoreGeneration     string          `json:"storeGeneration,omitempty"`
	ResponseFormat      json.RawMessage `json:"responseFormat,omitempty"`
}

// APISendResult is the outcome of SendMessageFromAPI.
type APISendResult struct {
	Accepted       bool   `json:"accepted"`
	MessageID      string `json:"messageId,omitempty"`
	Error          string `json:"error,omitempty"`
	Reason         string `json:"reason,omitempty"`
	ConversationID string `json:"conversationId,omitempty"`
	ResolvedPolicy string `json:"resolvedPolicy,omitempty"`
	QueueCount     *int   `json:"queueCount,omitempty"`
	ExecutionState string `json:"executionState,omitempty"`
	Resolution     string `json:"resolution,omitempty"` // "started" | "steered" | "queued"
	FallbackReason string `json:"fallbackReason,omitempty"`
}

// AgentControlAction identifies an active-turn control operation.
type AgentControlAction string

const (
	ControlActionInterrupt AgentControlAction = "interrupt"
	ControlActionQueue     AgentControlAction = "queue"
	ControlActionSteer     AgentControlAction = "steer"
)

// AgentControlResult is returned by InterruptFromAPI and emitted as WS control_result.
type AgentControlResult struct {
	Accepted       bool               `json:"accepted"`
	Action         AgentControlAction `json:"action"`
	ConversationID string             `json:"conversationId,omitempty"`
	Interrupted    *bool              `json:"interrupted,omitempty"`
	MessageID      string             `json:"messageId,omitempty"`
	ResolvedPolicy string             `json:"resolvedPolicy,omitempty"`
	QueueCount     *int               `json:"queueCount,omitempty"`
	Error          string             `json:"error,omitempty"`
	Reason         string             `json:"reason,omitempty"`
}

// QueueDeleteResult is returned by DeleteQueuedTurn.
type QueueDeleteResult struct {
	Removed        bool   `json:"removed"`
	ConversationID string `json:"conversationId,omitempty"`
	QueueCount     *int   `json:"queueCount,omitempty"`
	MessageID      string `json:"messageId,omitempty"`
}

// QueueUpdateRequest holds fields for PATCH .../queue/:turnId.
type QueueUpdateRequest struct {
	Text   string     `json:"text,omitempty"`
	Policy BusyPolicy `json:"policy,omitempty"`
}

// QueueUpdateResult is returned by UpdateQueuedTurn.
type QueueUpdateResult struct {
	Updated        bool   `json:"updated"`
	ConversationID string `json:"conversationId,omitempty"`
	QueueCount     *int   `json:"queueCount,omitempty"`
	MessageID      string `json:"messageId,omitempty"`
}

// QueueReorderResult is returned by ReorderQueue.
type QueueReorderResult struct {
	Reordered      bool   `json:"reordered"`
	ConversationID string `json:"conversationId,omitempty"`
	QueueCount     *int   `json:"queueCount,omitempty"`
}

// SessionActions describes whether fork and compact actions are currently available for a conversation.
type SessionActions struct {
	Fork    bool `json:"fork"`
	Compact bool `json:"compact"`
}

// WSClientMessage represents any inbound JSON frame sent by a chat WebSocket client.
type WSClientMessage struct {
	Action              string                   `json:"action"`
	Code                string                   `json:"code,omitempty"`
	Text                string                   `json:"text,omitempty"`
	Model               string                   `json:"model,omitempty"`
	Effort              string                   `json:"effort,omitempty"`
	Mode                string                   `json:"mode,omitempty"`
	Images              []string                 `json:"images,omitempty"`
	Audio               string                   `json:"audio,omitempty"`
	AudioFilename       string                   `json:"audioFilename,omitempty"`
	AttachmentFilenames []string                 `json:"attachmentFilenames,omitempty"`
	ResponseFormat      json.RawMessage          `json:"responseFormat,omitempty"`
	BusyPolicy          BusyPolicy               `json:"busyPolicy,omitempty"`
	Story               []types.StoredStoryEntry `json:"story,omitempty"`
	ActivityID          string                   `json:"activityId,omitempty"` // turn that Story belongs to
	PromptID            string                   `json:"promptId,omitempty"`
	QuestionID          string                   `json:"questionId,omitempty"`
	Answer              *string                  `json:"answer,omitempty"`
	Answers             [][]string               `json:"answers,omitempty"`
	Skipped             *bool                    `json:"skipped,omitempty"`
	Confirmed           *bool                    `json:"confirmed,omitempty"`
}

type requestReceiptKey struct {
	store      *stores.MessageStore
	id         string
	generation string
	createdAt  string
}

type requestDelivery struct {
	id             string
	store          *stores.MessageStore
	generation     string
	fingerprint    string
	createdAt      string
	conversationID string
	queuedFallback bool
}

func (d *requestDelivery) key() requestReceiptKey {
	return requestReceiptKey{
		store:      d.store,
		id:         d.id,
		generation: d.generation,
		createdAt:  d.createdAt,
	}
}

type apiAdmission struct {
	delivery *requestDelivery
	metadata types.StoredApiRequest
	existing *types.StoredMessage
}

type queuedReply struct {
	owner     *requestDelivery
	promoting bool
}

type activeRun struct {
	mu    sync.Mutex
	state string // "" | "completed" | "failed"
}

func (r *activeRun) getState() string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state
}

func (r *activeRun) setState(s string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.state = s
	r.mu.Unlock()
}

type inFlightAdmission struct {
	fingerprint string
	done        chan struct{}
	result      APISendResult
	err         error
}

type preparedUserMessage struct {
	messageID           string
	text                string
	imageURLs           []string
	audioFilename       string
	attachmentFilenames []string
	createdAt           string
}

// Orchestrator coordinates provider runs, scheduled delivery idempotency, queueing/steering,
// two-phase reply settlement, local MCP runtime tools, session fork/compact, and WS dispatch.
type Orchestrator struct {
	log              *logger.Logger
	config           *config.ConfigService
	conversations    *conversation.ConversationManager
	sessions         *SessionRegistry
	strategyRegistry StrategyRegistry
	uploads          *uploads.UploadsService
	promptContext    *ChatPromptContext
	fibeSync         *fibesync.FibeSyncService
	localMCP         *mcp.LocalMCPService
	fibeMCPDaemon    *mcp.FibeMCPDaemonService
	holdProviderTurn func() func()
	providerUsage    *usage.ProviderUsageService
	checkpoints      *checkpoints.FileCheckpointsService
	agentModeStore   *stores.AgentModeStore
	skipWriteMCP     bool

	authMu                sync.RWMutex
	sharedIsAuthenticated bool

	sysPromptMu                sync.RWMutex
	sharedSystemPromptFromFile string
	hasSharedSystemPrompt      bool

	// Serializes checking idle vs busy and claiming ctx.isProcessing across REST, WS, and queue drain.
	reserveMu sync.Mutex
	closing   atomic.Bool

	// Protects acceptedRequests (pending receipts already accepted in this process lifetime).
	deliveryMu       sync.Mutex
	acceptedRequests map[requestReceiptKey]struct{}

	// Protects rejectedReceipts & requestAdmissions (process-global requestId dedup).
	admissionsMu      sync.Mutex
	rejectedReceipts  *stores.RejectedReceiptCache
	requestAdmissions map[string]*inFlightAdmission

	// Protects activeRuns, steeredRequests, checkpointStarts, queueOperations, queuedReplies, nextQueuePos.
	runsMu           sync.Mutex
	activeRuns       map[*SessionContext]*activeRun
	steeredRequests  map[*SessionContext][]*requestDelivery
	checkpointStarts map[*SessionContext]context.CancelFunc
	queueOperations  map[*QueuedAgentTurn]struct{}
	queuedReplies    map[*QueuedAgentTurn]*queuedReply
	nextQueuePos     map[*stores.MessageStore]int

	usageBroadcastSeq atomic.Uint64

	// Serialize changes and broadcasts so a slow write cannot announce an
	// older preference after a newer one has already been applied.
	preferenceMu sync.Mutex

	unsubMu      sync.Mutex
	unsubscribes []func()

	bgWG sync.WaitGroup
}

// New constructs an Orchestrator from Options. Call Init(ctx) to start daemons, wire MCP hooks,
// hydrate remote state, and run crash/pending-delivery recovery.
func New(opts Options) *Orchestrator {
	sessions := opts.SessionRegistry
	if sessions == nil {
		sessions = NewSessionRegistry(opts.StrategyRegistry)
	}
	modeStore := opts.AgentModeStore
	if modeStore == nil && opts.ConversationManager != nil {
		modeStore = opts.ConversationManager.AgentModeStore()
	}

	return &Orchestrator{
		log:               logger.New("OrchestratorService"),
		config:            opts.Config,
		conversations:     opts.ConversationManager,
		sessions:          sessions,
		strategyRegistry:  opts.StrategyRegistry,
		uploads:           opts.Uploads,
		promptContext:     NewChatPromptContext(opts.Uploads, opts.Playgrounds),
		fibeSync:          opts.FibeSync,
		localMCP:          opts.LocalMCP,
		fibeMCPDaemon:     opts.FibeMCPDaemon,
		holdProviderTurn:  opts.HoldProviderTurn,
		providerUsage:     opts.ProviderUsage,
		checkpoints:       opts.Checkpoints,
		agentModeStore:    modeStore,
		skipWriteMCP:      opts.SkipWriteMCPConfig,
		acceptedRequests:  make(map[requestReceiptKey]struct{}),
		rejectedReceipts:  stores.NewRejectedReceiptCache(stores.MaxRejectedReceipts),
		requestAdmissions: make(map[string]*inFlightAdmission),
		activeRuns:        make(map[*SessionContext]*activeRun),
		steeredRequests:   make(map[*SessionContext][]*requestDelivery),
		checkpointStarts:  make(map[*SessionContext]context.CancelFunc),
		queueOperations:   make(map[*QueuedAgentTurn]struct{}),
		queuedReplies:     make(map[*QueuedAgentTurn]*queuedReply),
		nextQueuePos:      make(map[*stores.MessageStore]int),
	}
}

// Init executes the startup lifecycle: usage subscription, Fibe MCP daemon startup, MCP config
// generation, system prompt fallback, LocalMCP callbacks, optional remote hydration, publication
// reconciliation, interrupted turn recovery, and pending API request re-admission.
func (o *Orchestrator) Init(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	// 1. Provider usage subscription + initial sync.
	if o.providerUsage != nil {
		unsub := o.providerUsage.Subscribe(func(snap *types.ProviderUsageSnapshot) {
			o.usageBroadcastSeq.Add(1)
			o.sessions.Broadcast(types.WSEventProviderUsageUpdated, map[string]any{
				"providerUsage": snap,
			})
			if o.fibeSync != nil {
				o.fibeSync.SyncProviderUsage(snap)
			}
		})
		o.addUnsubscribe(unsub)
		if o.fibeSync != nil {
			o.fibeSync.SyncProviderUsage(o.ProviderUsageSnapshot())
		}
	}

	// 2. Start persistent loopback Streamable HTTP Fibe MCP daemon before writing provider configs.
	if o.fibeMCPDaemon != nil {
		_, _ = o.fibeMCPDaemon.EnsureStarted(ctx)
		if ov := o.fibeMCPDaemon.Override(); ov != nil {
			config.SetManagedFibeMcpOverride(&config.McpServerEntry{
				ServerURL: ov.ServerURL,
				Type:      ov.Type,
			})
		}
	}

	// 3. Write provider MCP config including fibe-local stdio launch.
	if !o.skipWriteMCP && o.localMCP != nil {
		launch := o.localMCP.GetServerLaunch()
		envCopy := make(map[string]string, len(launch.Env))
		for k, v := range launch.Env {
			envCopy[k] = v
		}
		config.WriteMcpConfig(map[string]config.McpServerEntry{
			"fibe-local": {
				Command: launch.Command,
				Args:    append([]string(nil), launch.Args...),
				Env:     envCopy,
			},
		})
	}

	// 4. Embedded default system prompt fallback when config system prompt is unset.
	if o.config == nil || o.config.GetSystemPrompt() == "" {
		o.sysPromptMu.Lock()
		o.sharedSystemPromptFromFile = config.DefaultSystemPrompt()
		o.hasSharedSystemPrompt = true
		o.sysPromptMu.Unlock()
	}

	// 5. Wire LocalMCP callbacks and outbound event router.
	if o.localMCP != nil {
		o.localMCP.SetHasListener(func(id string) bool {
			return id != conversation.InboxConversationID && o.sessions.HasConnectedListener(id)
		})
		o.localMCP.SetIsProcessing(func(id string) bool {
			return o.sessions.ProcessingForConversation(id) != nil
		})
		o.localMCP.SetTitleSetter(func(convID, title string) {
			if convID != "" && o.conversations != nil {
				o.conversations.SetTitle(convID, title)
			}
		})
		o.localMCP.SetOnMobilePush(func(kind, convID string) {
			if o.fibeSync != nil && convID != "" {
				o.fibeSync.NotifyMobile(fibesync.MobileEvent(kind), convID, "")
			}
		})
		o.localMCP.SetOnNotify(func(convID, message, level string) {
			o.log.Debug(fmt.Sprintf("Local MCP notify (%s, %s): %s", convID, level, message))
		})
		o.localMCP.RegisterModeAccessors(
			func() string { return o.GetAgentMode() },
			func(mode string) string { return o.SetAgentMode(mode) },
		)

		unsub := o.localMCP.Subscribe(func(ev mcp.OutboundEvent) {
			convID, _ := ev.Data["conversationId"].(string)
			if convID != "" {
				o.sessions.BroadcastToConversation(convID, ev.Type, ev.Data)
				if ev.Type == types.WSEventAskUserPrompt ||
					ev.Type == types.WSEventConfirmActionPrompt ||
					ev.Type == types.WSEventPromptClosed {
					o.sessions.Broadcast(types.WSEventConversationsUpdated, map[string]any{})
				}
			} else {
				o.sessions.Broadcast(ev.Type, ev.Data)
			}
		})
		o.addUnsubscribe(unsub)
	}

	if o.conversations == nil {
		return nil
	}

	// 6. Optional remote hydration for default conversation when FIBE_HYDRATE_ON_INIT=true.
	defaultBundle, err := o.conversations.GetOrCreate(conversation.DefaultConversationID)
	if err != nil {
		return err
	}
	if o.config != nil && o.config.IsFibeHydrateEnabled() && o.fibeSync != nil {
		if msgContent, ok := o.fibeSync.Hydrate(ctx, fibesync.SyncTypeMessages); ok && msgContent != "" {
			var parsed []types.StoredMessage
			if uErr := json.Unmarshal([]byte(msgContent), &parsed); uErr != nil {
				o.log.Warn(fmt.Sprintf("Failed to parse hydrated messages: %v", uErr))
			} else if mErr := defaultBundle.MessageStore.MergeHydratedHistory(parsed); mErr != nil {
				o.log.Warn(fmt.Sprintf("Failed to merge hydrated messages: %v", mErr))
			}
		}
		if actContent, ok := o.fibeSync.Hydrate(ctx, fibesync.SyncTypeActivity); ok && actContent != "" {
			var parsed []types.StoredActivityEntry
			if uErr := json.Unmarshal([]byte(actContent), &parsed); uErr != nil {
				o.log.Warn(fmt.Sprintf("Failed to parse hydrated activity: %v", uErr))
			} else {
				defaultBundle.ActivityStore.MergeHydratedActivities(parsed)
				_ = defaultBundle.ActivityStore.Flush()
			}
		}
	}

	// 7. Reconcile any unconfirmed Phase-1 delivery publications across all conversations.
	for convID, recErr := range o.conversations.ReconcileInterruptedPublications() {
		o.log.Warn(fmt.Sprintf("Could not reconcile delivery publication for %s: %v", convID, recErr))
	}

	// 8. Recover interrupted turns from turn-in-progress.json markers.
	recovered, _ := o.conversations.RecoverInterruptedTurns()

	// Copy to FIBE what it did not get before the stop.
	resend := func(conversationID string) {
		if b := o.conversations.Get(conversationID); b != nil {
			o.syncConversation(conversationID, b.MessageStore, b.ActivityStore)
		}
	}
	for _, conversationID := range recovered {
		resend(conversationID)
	}
	if o.fibeSync != nil {
		o.fibeSync.ResendUnsent(resend)
	}

	// 9. Recover running (mark outcome_unknown) and pending (re-admit in queue order) API requests.
	return o.RecoverPendingApiRequests(ctx, true)
}

// BeginShutdown stops new admissions before interrupting the active providers.
// Their completion callbacks must leave pending delivery receipts for restart.
func (o *Orchestrator) BeginShutdown() {
	o.reserveMu.Lock()
	if o.closing.Swap(true) {
		o.reserveMu.Unlock()
		return
	}
	active := o.processingSessions()
	o.reserveMu.Unlock()
	for _, sess := range active {
		o.interruptSession(sess)
	}
}

// Close unsubscribes internal listeners and waits for background turn goroutines to finish.
func (o *Orchestrator) Close() {
	o.BeginShutdown()
	o.unsubMu.Lock()
	unsubs := o.unsubscribes
	o.unsubscribes = nil
	o.unsubMu.Unlock()
	for _, fn := range unsubs {
		if fn != nil {
			fn()
		}
	}
	o.bgWG.Wait()
}

// WaitForBackgroundTasks blocks until all async API/queue-drain goroutines finish.
func (o *Orchestrator) WaitForBackgroundTasks() {
	o.bgWG.Wait()
}

func (o *Orchestrator) addUnsubscribe(fn func()) {
	if fn == nil {
		return
	}
	o.unsubMu.Lock()
	o.unsubscribes = append(o.unsubscribes, fn)
	o.unsubMu.Unlock()
}

// SessionRegistry returns the orchestrator's SessionRegistry.
func (o *Orchestrator) SessionRegistry() *SessionRegistry {
	return o.sessions
}

// ConversationManager returns the orchestrator's ConversationManager.
func (o *Orchestrator) ConversationManager() *conversation.ConversationManager {
	return o.conversations
}

// Messages returns the default conversation's MessageStore.
func (o *Orchestrator) Messages() *stores.MessageStore {
	if o.conversations == nil {
		return nil
	}
	b, err := o.conversations.GetOrCreate(conversation.DefaultConversationID)
	if err != nil || b == nil {
		return nil
	}
	return b.MessageStore
}

// EnsureStrategySettings ensures strategy settings (no-op in multi-session mode).
func (o *Orchestrator) EnsureStrategySettings() {}

// IsAuthenticated reports the shared provider authentication state.
func (o *Orchestrator) IsAuthenticated() bool {
	o.authMu.RLock()
	defer o.authMu.RUnlock()
	return o.sharedIsAuthenticated
}

// SetAuthenticated updates the shared provider authentication state.
func (o *Orchestrator) SetAuthenticated(v bool) {
	o.authMu.Lock()
	o.sharedIsAuthenticated = v
	o.authMu.Unlock()
}

// IsProcessing reports whether any active session is currently processing a turn.
func (o *Orchestrator) IsProcessing() bool {
	for _, s := range o.sessions.All() {
		if s.IsProcessing() {
			return true
		}
	}
	return false
}

// QueueCount returns the total number of queued turns across all sessions.
func (o *Orchestrator) QueueCount() int {
	total := 0
	for _, s := range o.sessions.All() {
		total += s.QueuedTurnsCount()
	}
	return total
}

// LastError returns the first non-empty session lastError across active sessions.
func (o *Orchestrator) LastError() string {
	for _, s := range o.sessions.All() {
		if msg := strings.TrimSpace(s.LastError()); msg != "" {
			return s.LastError()
		}
	}
	return ""
}

// ProviderUsageSnapshot returns the current cached ProviderUsageSnapshot (or nil).
func (o *Orchestrator) ProviderUsageSnapshot() *types.ProviderUsageSnapshot {
	if o.providerUsage == nil {
		return nil
	}
	return o.providerUsage.GetSnapshot()
}

// GetRuntimeStatus constructs the GET /api/agent/status payload.
func (o *Orchestrator) GetRuntimeStatus(includeDeliveryScope bool, conversationID string) types.RuntimeStatusResponse {
	resp := types.RuntimeStatusResponse{
		Authenticated: o.IsAuthenticated(),
		IsProcessing:  o.IsProcessing(),
		QueueCount:    o.QueueCount(),
		LastError:     o.LastError(),
		ProviderUsage: provider.UsageForAPI(o.ProviderUsageSnapshot()),
	}
	if includeDeliveryScope {
		scope := o.ResolveDeliveryScope(conversationID, true)
		resp.DeliveryScope = &scope
	}
	return resp
}

// GetLiveState returns GET /api/conversations/:id/live (live state + pendingPrompts).
func (o *Orchestrator) GetLiveState(conversationID string) (LiveConversationResponse, error) {
	if _, err := o.requireBundle(conversationID); err != nil {
		return LiveConversationResponse{}, err
	}
	prompts := o.PendingPrompts(conversationID)
	if prompts == nil {
		prompts = []types.PendingPrompt{}
	}
	return LiveConversationResponse{
		ConversationLiveState: o.sessions.LiveConversationState(conversationID),
		PendingPrompts:        prompts,
	}, nil
}

// WaitingConversationIDs returns the set of conversation IDs currently waiting on interactive prompts.
func (o *Orchestrator) WaitingConversationIDs() map[string]bool {
	if o.localMCP == nil {
		return map[string]bool{}
	}
	waiting := o.localMCP.WaitingConversationIDs()
	if m := o.localMCP.Browser; m != nil {
		if id := m.WaitingConversation(); id != "" {
			if waiting == nil {
				waiting = make(map[string]bool)
			}
			waiting[id] = true
		}
	}
	return waiting
}

// PendingPrompts returns all active interactive prompts visible to conversationID.
func (o *Orchestrator) PendingPrompts(conversationID string) []types.PendingPrompt {
	if o.localMCP == nil {
		return []types.PendingPrompt{}
	}
	return o.localMCP.PendingPrompts(conversationID)
}

// AnswerPrompt validates conversation existence and resolves an active prompt by ID.
func (o *Orchestrator) AnswerPrompt(conversationID, promptID string, payload types.PromptAnswer) error {
	if _, err := o.requireBundle(conversationID); err != nil {
		return err
	}
	if o.localMCP == nil {
		return mcp.ErrStalePrompt
	}
	return o.localMCP.AnswerPrompt(conversationID, promptID, payload)
}

// GetAgentMode returns the current canonical agent mode display string.
func (o *Orchestrator) GetAgentMode() string {
	if o.agentModeStore == nil {
		return types.DefaultAgentMode
	}
	return o.agentModeStore.Get()
}

// SetAgentMode validates, persists, and broadcasts a new agent mode. Returns "" if invalid.
func (o *Orchestrator) SetAgentMode(mode string) string {
	o.preferenceMu.Lock()
	defer o.preferenceMu.Unlock()
	if o.agentModeStore == nil {
		resolved := types.ResolveAgentMode(mode)
		if resolved == "" {
			return ""
		}
		o.sessions.Broadcast(types.WSEventAgentModeUpdated, map[string]any{"mode": resolved})
		return resolved
	}
	resolved, ok := o.agentModeStore.Set(mode)
	if !ok || resolved == "" {
		return ""
	}
	err := o.agentModeStore.Flush()
	o.sessions.Broadcast(types.WSEventAgentModeUpdated, map[string]any{"mode": resolved})
	o.reportPreferenceWrite("Agent mode", err)
	return resolved
}

// A preference still takes effect in memory following a failed write. Keep
// clients in sync and warn them without forwarding disk paths or raw errors.
func (o *Orchestrator) reportPreferenceWrite(label string, err error) {
	if err != nil {
		o.sessions.Broadcast(types.WSEventNotify, map[string]any{
			"level":   "warning",
			"message": label + " changed but could not be saved. Try again before restarting the Agent.",
		})
	}
}

// modelStore and effortStore ask for the store on each use, because erasing the default conversation replaces it.
func (o *Orchestrator) modelStore() *stores.ModelStore {
	if o.conversations == nil {
		return nil
	}
	return o.conversations.ModelStore()
}

func (o *Orchestrator) effortStore() *stores.EffortStore {
	if o.conversations == nil {
		return nil
	}
	return o.conversations.EffortStore()
}

// EffectiveModel returns the currently selected model or default model.
func (o *Orchestrator) EffectiveModel() string {
	if store := o.modelStore(); store != nil {
		return store.Get()
	}
	if o.config != nil {
		return o.config.GetDefaultModel()
	}
	return ""
}

// EffectiveEffort returns the currently selected reasoning effort or default effort.
func (o *Orchestrator) EffectiveEffort() string {
	if store := o.effortStore(); store != nil {
		return store.Get()
	}
	if o.config != nil {
		return o.config.GetDefaultEffort()
	}
	return types.DefaultEffort
}

// GetModelOptions returns configured MODEL_OPTIONS if non-empty, otherwise refreshes from provider.
func (o *Orchestrator) GetModelOptions(ctx context.Context) ([]string, error) {
	if o.config != nil {
		if configured := o.config.GetModelOptions(); len(configured) > 0 {
			return configured, nil
		}
	}
	return o.RefreshModelOptions(ctx)
}

// RefreshModelOptions returns the deduplicated union of configured MODEL_OPTIONS (first)
// followed by models discovered from the active provider strategy.
func (o *Orchestrator) RefreshModelOptions(ctx context.Context) ([]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var envModels []string
	if o.config != nil {
		envModels = o.config.GetModelOptions()
	}

	var providerModels []string
	if o.strategyRegistry != nil {
		if strat, err := o.strategyRegistry.GetStrategy(conversation.DefaultConversationID); err == nil && strat != nil {
			listed, listErr := strat.ListModels(ctx)
			if listErr != nil {
				o.log.Warn("Failed to list models from provider: " + listErr.Error())
			} else {
				providerModels = listed
			}
		} else if err != nil {
			o.log.Warn("Failed to list models from provider: " + err.Error())
		}
	}

	seen := make(map[string]struct{}, len(envModels)+len(providerModels))
	merged := make([]string, 0, len(envModels)+len(providerModels))
	for _, m := range envModels {
		if _, dup := seen[m]; !dup {
			seen[m] = struct{}{}
			merged = append(merged, m)
		}
	}
	for _, m := range providerModels {
		if _, dup := seen[m]; !dup {
			seen[m] = struct{}{}
			merged = append(merged, m)
		}
	}
	return merged, nil
}

// --- Session Actions (Fork / Compact) ---

type sessionForkSupport interface {
	SupportsSessionFork() bool
}

type sessionCompactSupport interface {
	SupportsSessionCompact() bool
}

// GetSessionActions reports whether fork and compact actions are currently available for conversationID.
func (o *Orchestrator) GetSessionActions(conversationID string) (SessionActions, error) {
	source, err := o.requireBundle(conversationID)
	if err != nil {
		return SessionActions{}, err
	}
	if conversationID == conversation.InboxConversationID ||
		source.Meta.Readonly ||
		source.MessageStore.Count() == 0 ||
		source.MessageStore.HasUnsettledRequests() ||
		o.conversations.IsRetiring(conversationID) ||
		o.sessions.HasSessionAction(conversationID) ||
		o.sessions.ReservedForConversation(conversationID) != nil ||
		len(o.PendingPrompts(conversationID)) > 0 {
		return SessionActions{Fork: false, Compact: false}, nil
	}
	strat, err := o.sessions.StrategyFor(conversationID)
	if err != nil || strat == nil {
		return SessionActions{Fork: false, Compact: false}, nil
	}
	ready := strat.SessionReady()
	var providerName string
	if o.config != nil {
		providerName = o.config.GetAgentProvider()
	}
	provFork, provCompact := registry.ProviderSupportsSessionActions(providerName)
	forkOK := ready && provFork
	if fs, ok := strat.(sessionForkSupport); ok {
		forkOK = ready && fs.SupportsSessionFork()
	}
	compactOK := ready && provCompact
	if cs, ok := strat.(sessionCompactSupport); ok {
		compactOK = ready && cs.SupportsSessionCompact()
	}
	return SessionActions{Fork: forkOK, Compact: compactOK}, nil
}

// Provider children inherit the proxy address. Turning capture off stops
// recording immediately, but the transport must live until the call returns.
func (o *Orchestrator) retainProviderTransport() func() {
	if o.holdProviderTurn == nil {
		return func() {}
	}
	return o.holdProviderTurn()
}

// ForkConversation forks a provider session and clones history, activities, and referenced uploads
// (stripping apiRequest/replyRequestId delivery attribution) into a new conversation.
func (o *Orchestrator) ForkConversation(ctx context.Context, conversationID string) (types.ConversationMeta, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	source, err := o.requireBundle(conversationID)
	if err != nil {
		return types.ConversationMeta{}, err
	}
	actions, err := o.GetSessionActions(conversationID)
	if err != nil {
		return types.ConversationMeta{}, err
	}
	if !actions.Fork {
		return types.ConversationMeta{}, ErrSessionActionUnavailable
	}
	if !o.sessions.TryAddSessionAction(conversationID) {
		return types.ConversationMeta{}, ErrSessionActionUnavailable
	}
	defer o.sessions.DeleteSessionAction(conversationID)

	var targetID string
	var discardFork func() error
	cleanupFailed := func() (types.ConversationMeta, error) {
		if targetID != "" {
			failed := targetID
			o.conversations.Delete(failed, func() {
				o.sessions.DestroyConversation(failed)
			})
		}
		if discardFork != nil {
			if err := discardFork(); err != nil {
				o.log.Warn("Could not discard the unused provider session after fork failure")
			}
		}
		return types.ConversationMeta{}, ErrProviderSessionActionFailed
	}

	// Re-check reservation after acquiring session action lock.
	if o.sessions.ReservedForConversation(conversationID) != nil || o.conversations.IsRetiring(conversationID) ||
		source.MessageStore.HasUnsettledRequests() {
		return types.ConversationMeta{}, ErrSessionActionUnavailable
	}

	strat, err := o.sessions.StrategyFor(conversationID)
	if err != nil || strat == nil {
		return cleanupFailed()
	}
	release := o.retainProviderTransport()
	defer release()
	model := o.EffectiveModel()
	nativeID, err := strat.ForkSession(ctx, model)
	if err != nil || nativeID == "" {
		return cleanupFailed()
	}
	if local, ok := strat.(provider.ForkDiscarder); ok {
		discardFork = func() error { return local.DiscardFork(nativeID) }
	}
	if o.conversations.Get(conversationID) != source ||
		o.conversations.IsRetiring(conversationID) {
		return cleanupFailed()
	}

	meta, err := o.conversations.Create(source.Meta.Title + " (fork)")
	if err != nil {
		return cleanupFailed()
	}
	targetID = meta.ID
	o.sessions.AddSessionAction(targetID)
	defer o.sessions.DeleteSessionAction(targetID)

	dest, err := o.requireBundle(targetID)
	if err != nil {
		return cleanupFailed()
	}
	forkStrat, err := o.sessions.StrategyFor(targetID)
	if err != nil || forkStrat == nil {
		return cleanupFailed()
	}

	srcMessages := source.MessageStore.All()
	clonedMessages := make([]types.StoredMessage, len(srcMessages))
	for i, msg := range srcMessages {
		cp := stores.CloneStoredMessage(msg)
		cp.ApiRequest = nil
		cp.ReplyRequestID = ""
		clonedMessages[i] = cp
	}

	if err := conversation.ForkUploads(
		o.conversations.DataDirFor(conversationID),
		o.conversations.DataDirFor(targetID),
		clonedMessages,
	); err != nil {
		return cleanupFailed()
	}

	dest.MessageStore.Hydrate(clonedMessages)
	dest.ActivityStore.Hydrate(source.ActivityStore.All())
	if err := dest.MessageStore.Flush(true); err != nil {
		return cleanupFailed()
	}
	if err := dest.ActivityStore.FlushStrict(true); err != nil {
		return cleanupFailed()
	}

	if err := forkStrat.AdoptSession(nativeID); err != nil {
		return cleanupFailed()
	}

	o.sessions.Broadcast(types.WSEventConversationsUpdated, map[string]any{})
	meta.MessageCount = dest.MessageStore.Count()
	return meta, nil
}

// CompactConversation compacts the provider's native session context window without altering chat history.
func (o *Orchestrator) CompactConversation(ctx context.Context, conversationID string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	source, err := o.requireBundle(conversationID)
	if err != nil {
		return err
	}
	actions, err := o.GetSessionActions(conversationID)
	if err != nil {
		return err
	}
	if !actions.Compact {
		return ErrSessionActionUnavailable
	}
	if !o.sessions.TryAddSessionAction(conversationID) {
		return ErrSessionActionUnavailable
	}
	defer o.sessions.DeleteSessionAction(conversationID)

	if o.sessions.ReservedForConversation(conversationID) != nil || o.conversations.IsRetiring(conversationID) ||
		source.MessageStore.HasUnsettledRequests() {
		return ErrSessionActionUnavailable
	}

	strat, err := o.sessions.StrategyFor(conversationID)
	if err != nil || strat == nil {
		return ErrProviderSessionActionFailed
	}
	release := o.retainProviderTransport()
	defer release()
	if err := strat.CompactSession(ctx, o.EffectiveModel()); err != nil {
		return ErrProviderSessionActionFailed
	}
	return nil
}

// --- WebSocket Connection & Action Dispatch ---

// HandleClientConnected emits the exact connect-time outbound frame sequence to ctx:
// auth_status -> optional activity_snapshot -> agent_mode_updated -> model_updated -> effort_updated -> optional provider_usage_updated.
func (o *Orchestrator) HandleClientConnected(ctx *SessionContext) {
	if ctx == nil {
		return
	}
	auth := o.IsAuthenticated()
	ctx.SetAuthenticated(auth)

	o.sysPromptMu.RLock()
	sysPrompt := o.sharedSystemPromptFromFile
	hasSysPrompt := o.hasSharedSystemPrompt
	o.sysPromptMu.RUnlock()
	if hasSysPrompt {
		ctx.SetCachedSystemPromptFromFile(sysPrompt, true)
	}

	anyProcessing := o.IsProcessing()
	convID := ctx.ConversationID()
	isConvProcessing := ctx.IsProcessing() || o.sessions.IsConversationProcessing(convID, ctx.SessionID)
	var startedAt any
	if isConvProcessing {
		live := o.sessions.LiveConversationState(convID)
		if live.StartedAt != nil {
			startedAt = *live.StartedAt
		}
	}

	statusStr := types.AuthStatusUnauthenticated
	if auth {
		statusStr = types.AuthStatusAuthenticated
	}
	ctx.Send(types.WSEventAuthStatus, map[string]any{
		"status":        statusStr,
		"isProcessing":  isConvProcessing,
		"anyProcessing": anyProcessing,
		"startedAt":     startedAt,
	})

	if ctx.SendActivitySnapshot() {
		if bundle, err := o.sessionBundle(ctx); err == nil {
			ctx.Send(types.WSEventActivitySnapshot, map[string]any{
				"activity": bundle.ActivityStore.All(),
			})
		}
	}

	ctx.Send(types.WSEventAgentModeUpdated, map[string]any{"mode": o.GetAgentMode()})
	ctx.Send(types.WSEventModelUpdated, map[string]any{"model": o.EffectiveModel()})
	ctx.Send(types.WSEventEffortUpdated, map[string]any{"effort": o.EffectiveEffort()})
	if o.providerUsage != nil {
		ctx.Send(types.WSEventProviderUsageUpdated, map[string]any{"providerUsage": o.ProviderUsageSnapshot()})
	}
}

// HandleWSMessage parses a raw JSON WebSocket message and dispatches it via HandleClientMessage.
// Malformed JSON frames are silently ignored per Section 6.2.
func (o *Orchestrator) HandleWSMessage(ctx *SessionContext, raw []byte) error {
	var msg WSClientMessage
	if err := json.Unmarshal(raw, &msg); err != nil {
		return nil
	}
	return o.HandleClientMessage(ctx, msg)
}

// HandleClientMessage dispatches all 20 chat WebSocket actions with exact busy guards and error handling.
func (o *Orchestrator) HandleClientMessage(ctx *SessionContext, msg WSClientMessage) error {
	if ctx == nil {
		return nil
	}
	convID := ctx.ConversationID()
	// An erased conversation comes back empty and takes the message. The sessions of a deleted one are destroyed.
	o.waitRetirement(convID)
	if ctx.IsDestroyed() {
		return nil
	}

	isMutatingAction := msg.Action == types.WSActionSendChatMessage ||
		msg.Action == types.WSActionQueueMessage ||
		msg.Action == types.WSActionSteerMessage ||
		msg.Action == types.WSActionResetConversation
	if isMutatingAction && o.hasSessionAction(convID) {
		ctx.Send(types.WSEventError, map[string]any{"message": types.ErrorCodeAgentBusy})
		return nil
	}

	var err error
	switch msg.Action {
	case types.WSActionCheckAuthStatus:
		o.checkAndSendAuthStatus(context.Background(), ctx)
	case types.WSActionInitiateAuth:
		o.handleInitiateAuth(context.Background(), ctx)
	case types.WSActionSubmitAuthCode:
		ctx.Strategy.SubmitAuthCode(msg.Code)
	case types.WSActionCancelAuth:
		o.handleCancelAuth(ctx)
	case types.WSActionReauthenticate:
		o.handleReauthenticate(ctx)
	case types.WSActionLogout:
		o.handleLogout(ctx)
	case types.WSActionRefreshProviderUsage:
		o.handleRefreshProviderUsage(context.Background(), ctx)
	case types.WSActionSendChatMessage:
		err = o.handleWSSendChatMessage(context.Background(), ctx, msg)
	case types.WSActionQueueMessage, types.WSActionSteerMessage:
		action := ControlActionQueue
		if msg.Action == types.WSActionSteerMessage {
			action = ControlActionSteer
		}
		err = o.handleControlMessage(context.Background(), action, ctx, busyPayload{
			text:                msg.Text,
			images:              msg.Images,
			audio:               msg.Audio,
			audioFilename:       msg.AudioFilename,
			attachmentFilenames: msg.AttachmentFilenames,
			responseFormat:      msg.ResponseFormat,
		})
	case types.WSActionSubmitStory:
		err = o.handleSubmitStory(ctx, msg.ActivityID, msg.Story)
	case types.WSActionGetModel:
		ctx.Send(types.WSEventModelUpdated, map[string]any{"model": o.EffectiveModel()})
	case types.WSActionSetModel:
		err = o.handleSetModel(msg.Model)
	case types.WSActionGetEffort:
		ctx.Send(types.WSEventEffortUpdated, map[string]any{"effort": o.EffectiveEffort()})
	case types.WSActionSetEffort:
		err = o.handleSetEffort(msg.Effort)
	case types.WSActionInterruptAgent:
		o.handleInterruptControl(ctx)
	case types.WSActionSetAgentMode:
		if resolved := o.SetAgentMode(msg.Mode); resolved == "" {
			o.log.Warn(fmt.Sprintf(`SET_AGENT_MODE: invalid mode "%s": ignoring`, msg.Mode))
		}
	case types.WSActionAnswerUserQuestion:
		promptID := msg.PromptID
		if promptID == "" {
			promptID = msg.QuestionID
		}
		var ans types.PromptAnswer
		if msg.Answers != nil || (msg.Skipped != nil && *msg.Skipped) {
			ans = types.PromptAnswer{Answers: msg.Answers, Skipped: msg.Skipped}
		} else {
			a := ""
			if msg.Answer != nil {
				a = *msg.Answer
			}
			ans = types.PromptAnswer{Answer: &a}
		}
		if o.localMCP != nil {
			err = o.localMCP.AnswerPrompt(convID, promptID, ans)
		} else {
			err = mcp.ErrStalePrompt
		}
	case types.WSActionConfirmActionResponse:
		promptID := msg.PromptID
		if promptID == "" {
			promptID = msg.QuestionID
		}
		confirmed := msg.Confirmed != nil && *msg.Confirmed
		if o.localMCP != nil {
			err = o.localMCP.AnswerPrompt(convID, promptID, types.PromptAnswer{Confirmed: &confirmed})
		} else {
			err = mcp.ErrStalePrompt
		}
	case types.WSActionResetConversation:
		err = o.handleResetConversationWS(ctx)
	default:
		o.log.Warn("Unknown action: " + msg.Action)
		return nil
	}

	if err != nil {
		var soErr *types.StructuredOutputError
		if errors.As(err, &soErr) {
			ctx.Send(types.WSEventError, map[string]any{
				"code":    soErr.Code,
				"message": soErr.Message,
			})
			return nil
		}
		if errors.Is(err, mcp.ErrInvalidAnswers) && msg.Action == types.WSActionAnswerUserQuestion {
			id := msg.PromptID
			if id == "" {
				id = msg.QuestionID
			}
			ctx.Send(types.WSEventError, map[string]any{
				"error": "invalid_answers", "statusCode": 400, "promptId": id,
			})
			return nil
		}
		if errors.Is(err, mcp.ErrStalePrompt) &&
			(msg.Action == types.WSActionAnswerUserQuestion || msg.Action == types.WSActionConfirmActionResponse) {
			ctx.Send(types.WSEventError, map[string]any{
				"error":      "stale_prompt",
				"statusCode": 409,
			})
			return nil
		}
		switch msg.Action {
		case types.WSActionSendChatMessage, types.WSActionQueueMessage, types.WSActionSteerMessage:
			ctx.Send(types.WSEventError, map[string]any{"message": messageNotSaved})
		}
		return err
	}
	return nil
}

func (o *Orchestrator) checkAndSendAuthStatus(ctx context.Context, sess *SessionContext) {
	authenticated := false
	if sess != nil && sess.Strategy != nil {
		ok, err := sess.Strategy.CheckAuthStatus(ctx)
		if err != nil {
			// The client left before the provider answered, which says nothing about the account.
			authenticated = o.IsAuthenticated()
		} else if ok {
			authenticated = true
			if o.providerUsage != nil {
				o.providerUsage.FinishCredentialChange()
			}
		}
	}
	o.SetAuthenticated(authenticated)
	sessions := o.sessions.All()
	anyProcessing := false
	for _, s := range sessions {
		s.SetAuthenticated(authenticated)
		if s.IsProcessing() {
			anyProcessing = true
		}
	}
	statusStr := types.AuthStatusUnauthenticated
	if authenticated {
		statusStr = types.AuthStatusAuthenticated
	}
	for _, s := range sessions {
		convID := s.ConversationID()
		isConvProc := s.IsProcessing() || o.sessions.IsConversationProcessing(convID, s.SessionID)
		var startedAt any
		if isConvProc {
			live := o.sessions.LiveConversationState(convID)
			if live.StartedAt != nil {
				startedAt = *live.StartedAt
			}
		}
		s.Send(types.WSEventAuthStatus, map[string]any{
			"status":        statusStr,
			"isProcessing":  isConvProc,
			"anyProcessing": anyProcessing,
			"startedAt":     startedAt,
		})
	}
}

func (o *Orchestrator) handleInitiateAuth(ctx context.Context, sess *SessionContext) {
	authed := false
	if sess.Strategy != nil {
		ok, err := sess.Strategy.CheckAuthStatus(ctx)
		if err == nil && ok {
			authed = true
		}
	}
	if authed {
		o.setAllSessionsAuthenticated(true)
		o.sessions.Broadcast(types.WSEventAuthSuccess, map[string]any{})
		return
	}
	if sess.Strategy != nil {
		sess.Strategy.ExecuteAuth(o.createAuthConnection(sess))
	}
}

func (o *Orchestrator) handleCancelAuth(sess *SessionContext) {
	if sess.Strategy != nil {
		sess.Strategy.CancelAuth()
	}
	o.setAllSessionsAuthenticated(false)
	o.sessions.Broadcast(types.WSEventAuthStatus, map[string]any{
		"status":        types.AuthStatusUnauthenticated,
		"anyProcessing": false,
	})
}

func (o *Orchestrator) handleReauthenticate(sess *SessionContext) {
	if sess.Strategy != nil {
		sess.Strategy.CancelAuth()
		sess.Strategy.ClearCredentials()
	}
	if o.providerUsage != nil {
		o.providerUsage.BeginCredentialChange()
	}
	o.setAllSessionsAuthenticated(false)
	o.sessions.Broadcast(types.WSEventAuthStatus, map[string]any{
		"status":        types.AuthStatusUnauthenticated,
		"anyProcessing": false,
	})
	if sess.Strategy != nil {
		sess.Strategy.ExecuteAuth(o.createAuthConnection(sess))
	}
}

func (o *Orchestrator) handleLogout(sess *SessionContext) {
	if sess.Strategy != nil {
		sess.Strategy.CancelAuth()
	}
	if o.providerUsage != nil {
		o.providerUsage.BeginCredentialChange()
	}
	o.setAllSessionsAuthenticated(false)
	// Each turn frees its conversation when its provider has stopped, so no second turn starts beside it.
	for _, s := range o.processingSessions() {
		o.interruptSession(s)
	}
	o.sessions.BroadcastAuthStatus(types.AuthStatusUnauthenticated, nil)
	if sess.Strategy != nil {
		sess.Strategy.ExecuteLogout(o.createLogoutConnection(sess))
	}
}

func (o *Orchestrator) handleRefreshProviderUsage(ctx context.Context, sess *SessionContext) {
	beforeSeq := o.usageBroadcastSeq.Load()
	var snap *types.ProviderUsageSnapshot
	if o.providerUsage != nil {
		snap = o.providerUsage.Refresh(ctx, false)
	}
	if o.usageBroadcastSeq.Load() == beforeSeq {
		sess.Send(types.WSEventProviderUsageUpdated, map[string]any{
			"providerUsage": snap,
		})
	}
}

func (o *Orchestrator) setAllSessionsAuthenticated(authenticated bool) {
	o.SetAuthenticated(authenticated)
	for _, s := range o.sessions.All() {
		s.SetAuthenticated(authenticated)
	}
	if authenticated {
		if o.providerUsage != nil {
			o.providerUsage.FinishCredentialChange()
		}
		o.bgWG.Add(1)
		go func() {
			defer o.bgWG.Done()
			if err := o.RecoverPendingApiRequests(context.Background(), false); err != nil {
				o.log.Warn("Pending caller request recovery failed")
			}
		}()
	}
}

type authConnectionAdapter struct {
	orch *Orchestrator
	ctx  *SessionContext
}

func (a authConnectionAdapter) SendAuthURLGenerated(url string) {
	a.ctx.Send(types.WSEventAuthURLGenerated, map[string]any{"url": url})
}
func (a authConnectionAdapter) SendDeviceCode(code string) {
	a.ctx.Send(types.WSEventAuthDeviceCode, map[string]any{"code": code})
}
func (a authConnectionAdapter) SendAuthManualToken() {
	a.ctx.Send(types.WSEventAuthManualToken, map[string]any{})
}
func (a authConnectionAdapter) SendAuthSuccess() {
	a.orch.setAllSessionsAuthenticated(true)
	a.orch.sessions.Broadcast(types.WSEventAuthSuccess, map[string]any{})
}
func (a authConnectionAdapter) SendAuthStatus(status string) {
	a.ctx.Send(types.WSEventAuthStatus, map[string]any{
		"status":       status,
		"isProcessing": a.ctx.IsProcessing(),
	})
}
func (a authConnectionAdapter) SendError(message string) {
	a.ctx.Send(types.WSEventError, map[string]any{"message": message})
}

func (o *Orchestrator) createAuthConnection(ctx *SessionContext) provider.AuthConnection {
	return authConnectionAdapter{orch: o, ctx: ctx}
}

type logoutConnectionAdapter struct {
	orch *Orchestrator
	ctx  *SessionContext
}

func (a logoutConnectionAdapter) SendLogoutOutput(text string) {
	a.ctx.Send(types.WSEventLogoutOutput, map[string]any{"text": text})
}
func (a logoutConnectionAdapter) SendLogoutSuccess() {
	if a.orch.providerUsage != nil {
		a.orch.providerUsage.Clear()
	}
	a.orch.setAllSessionsAuthenticated(false)
	a.orch.sessions.Broadcast(types.WSEventLogoutSuccess, map[string]any{})
}
func (a logoutConnectionAdapter) SendError(message string) {
	a.ctx.Send(types.WSEventError, map[string]any{"message": message})
}

func (o *Orchestrator) createLogoutConnection(ctx *SessionContext) provider.LogoutConnection {
	return logoutConnectionAdapter{orch: o, ctx: ctx}
}

// --- Scheduled Delivery & REST API Send Pipeline ---

// ResolveDeliveryScope resolves the target conversation and optionally creates/fetches its storeGeneration.
func (o *Orchestrator) ResolveDeliveryScope(conversationID string, createGeneration bool) types.DeliveryScopeResult {
	target := strings.TrimSpace(conversationID)
	if target == "" {
		active := o.processingSessions()
		if len(active) > 1 {
			return types.DeliveryScopeResult{
				Accepted: false,
				Error:    "Multiple active agent runs; provide conversationId.",
			}
		}
		if len(active) == 1 {
			target = active[0].ConversationID()
		} else {
			target = conversation.InboxConversationID
		}
	}
	if o.conversations == nil {
		return types.DeliveryScopeResult{Accepted: false, Error: "Conversation not found"}
	}
	bundle := o.conversations.Get(target)
	if bundle == nil || o.conversations.IsRetiring(target) {
		return types.DeliveryScopeResult{Accepted: false, Error: "Conversation not found"}
	}
	res := types.DeliveryScopeResult{
		Accepted:       true,
		ConversationID: target,
	}
	if createGeneration {
		gen, err := bundle.MessageStore.DeliveryGeneration()
		if err != nil {
			return types.DeliveryScopeResult{Accepted: false, Error: err.Error()}
		}
		res.StoreGeneration = gen
	}
	return res
}

// RecoverPendingApiRequests marks interrupted running receipts as outcome_unknown (when interrupted=true)
// and re-admits pending receipts in deterministic (conversationId, queueOrder, created_at) order.
func (o *Orchestrator) RecoverPendingApiRequests(ctx context.Context, interrupted bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	records := o.apiRequestMessages()
	blocked := make(map[string]bool)

	for _, rec := range records {
		req := rec.message.ApiRequest
		if interrupted && req != nil && req.State == "running" && req.StoreGeneration != "" &&
			rec.store.CanAcceptDelivery(req.StoreGeneration) {
			if err := rec.store.UpdateRequestState(rec.message.ID, "outcome_unknown", nil); err != nil {
				blocked[rec.conversationID] = true
				o.log.Warn(fmt.Sprintf("Could not recover execution receipts in %s: %v", rec.conversationID, err))
			}
		}
	}

	// Re-snapshot after pass 1 so we have fresh states, sorted identically to TS.
	records = o.apiRequestMessages()
	sort.SliceStable(records, func(i, j int) bool {
		if records[i].conversationID != records[j].conversationID {
			return records[i].conversationID < records[j].conversationID
		}
		oi, oj := -1, -1
		if records[i].message.ApiRequest != nil && records[i].message.ApiRequest.QueueOrder != nil {
			oi = *records[i].message.ApiRequest.QueueOrder
		}
		if records[j].message.ApiRequest != nil && records[j].message.ApiRequest.QueueOrder != nil {
			oj = *records[j].message.ApiRequest.QueueOrder
		}
		if oi != oj {
			return oi < oj
		}
		return records[i].message.CreatedAt < records[j].message.CreatedAt
	})

	for _, rec := range records {
		req := rec.message.ApiRequest
		if req == nil || req.State != "pending" || req.StoreGeneration == "" || blocked[rec.conversationID] {
			continue
		}
		if !rec.store.CanAcceptDelivery(req.StoreGeneration) {
			continue
		}
		if _, err := o.SendMessageFromAPI(ctx, SendMessageRequest{
			Text:                req.Text,
			ConversationID:      rec.conversationID,
			Images:              req.Images,
			AttachmentFilenames: rec.message.AttachmentFilenames,
			BusyPolicy:          BusyPolicy(req.BusyPolicy),
			RequestID:           rec.message.ID,
			StoreGeneration:     req.StoreGeneration,
			ResponseFormat:      req.ResponseFormat,
		}); err != nil {
			blocked[rec.conversationID] = true
			o.log.Warn(fmt.Sprintf("Could not re-admit pending work in %s: %v", rec.conversationID, err))
		}
	}
	return nil
}

type apiRequestRecord struct {
	store          *stores.MessageStore
	message        types.StoredMessage
	conversationID string
}

func (o *Orchestrator) apiRequestMessages() []apiRequestRecord {
	if o.conversations == nil {
		return nil
	}
	idSet := map[string]struct{}{
		conversation.DefaultConversationID: {},
		conversation.InboxConversationID:   {},
	}
	ids := []string{conversation.DefaultConversationID, conversation.InboxConversationID}
	for _, meta := range o.conversations.List() {
		if _, exists := idSet[meta.ID]; !exists {
			idSet[meta.ID] = struct{}{}
			ids = append(ids, meta.ID)
		}
	}
	var out []apiRequestRecord
	for _, convID := range ids {
		b := o.conversations.Get(convID)
		if b == nil {
			continue
		}
		for _, m := range b.MessageStore.GetApiRequestMessages() {
			out = append(out, apiRequestRecord{
				store:          b.MessageStore,
				message:        m,
				conversationID: convID,
			})
		}
	}
	return out
}

func (o *Orchestrator) findMessageByIDAcrossConversations(id string) (*apiRequestRecord, bool) {
	if o.conversations == nil {
		return nil, false
	}
	idSet := map[string]struct{}{
		conversation.DefaultConversationID: {},
		conversation.InboxConversationID:   {},
	}
	ids := []string{conversation.DefaultConversationID, conversation.InboxConversationID}
	for _, meta := range o.conversations.List() {
		if _, exists := idSet[meta.ID]; !exists {
			idSet[meta.ID] = struct{}{}
			ids = append(ids, meta.ID)
		}
	}
	var owner *apiRequestRecord
	found := false
	for _, convID := range ids {
		b := o.conversations.Get(convID)
		if b == nil {
			continue
		}
		if msg, ok := b.MessageStore.GetByID(id); ok && msg != nil {
			found = true
			// A fork retains the visible message ID, but only the original owns
			// the delivery receipt. Recency must never break ties between owners.
			if msg.ApiRequest == nil {
				continue
			}
			if owner != nil {
				return nil, true
			}
			owner = &apiRequestRecord{
				store:          b.MessageStore,
				message:        *msg,
				conversationID: convID,
			}
		}
	}
	return owner, found
}

// SendMessageFromAPI implements identified & unidentified REST message admission with exact
// fingerprinting, 1000-entry permanent rejection cache, in-flight dedup, storeGeneration fences,
// busyPolicy routing, and durable outcome checkpoints.
func (o *Orchestrator) SendMessageFromAPI(ctx context.Context, req SendMessageRequest) (APISendResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	busyPolicy := normalizeBusyPolicy(req.BusyPolicy)

	// 1. Validate responseFormat schema first.
	if _, err := types.CompileResponseFormat(req.ResponseFormat); err != nil {
		var soErr *types.StructuredOutputError
		if errors.As(err, &soErr) {
			return APISendResult{Accepted: false, Error: soErr.Code, Reason: soErr.Message}, nil
		}
		return APISendResult{}, err
	}

	o.waitRetirement(strings.TrimSpace(req.ConversationID))

	// 2. Unidentified send bypasses receipt & generation fences.
	if req.RequestID == "" {
		return o.sendApiMessage(ctx, req.Text, req.ConversationID, req.Images, req.AttachmentFilenames, busyPolicy, nil, req.ResponseFormat)
	}

	// 3. Canonicalize & validate UUID v1-v8 requestId.
	requestID, ok := stores.NormalizeRequestID(req.RequestID)
	if !ok {
		return APISendResult{Accepted: false, Error: "Invalid requestId"}, nil
	}

	// A retry without a conversation must follow its original receipt even
	// when that conversation is idle or a different conversation is busy.
	// Keep the generation, cancellation and fingerprint fences below.
	targetID := strings.TrimSpace(req.ConversationID)
	if targetID == "" {
		if owner, found := o.findMessageByIDAcrossConversations(requestID); found {
			if owner == nil {
				return APISendResult{Accepted: false, Error: "REQUEST_ID_CONFLICT"}, nil
			}
			targetID = owner.conversationID
		}
	}
	scope := o.ResolveDeliveryScope(targetID, false)
	if !scope.Accepted {
		return APISendResult{Accepted: false, Error: scope.Error}, nil
	}
	scopedBundle := o.conversations.Get(scope.ConversationID)
	if scopedBundle == nil {
		return APISendResult{Accepted: false, Error: "Conversation not found"}, nil
	}
	scopedStore := scopedBundle.MessageStore

	// 5. Generation & cancellation fence.
	if req.StoreGeneration == "" || !scopedStore.PrepareDelivery(req.StoreGeneration) {
		return APISendResult{Accepted: false, MessageID: requestID, Error: "STORE_GENERATION_CHANGED"}, nil
	}
	if scopedStore.WasRequestCancelled(requestID) {
		return APISendResult{Accepted: false, Error: "REQUEST_OUTCOME_UNKNOWN"}, nil
	}

	convID := scope.ConversationID

	// 6. Compute exact request fingerprint preserving responseFormat key order.
	fingerprint, err := stores.RequestFingerprint(
		req.Text,
		convID,
		req.Images,
		req.AttachmentFilenames,
		string(busyPolicy),
		req.ResponseFormat,
	)
	if err != nil {
		return APISendResult{}, err
	}

	// 7. Atomically inspect rejection cache, in-flight admissions, and retained receipts.
	o.admissionsMu.Lock()
	if cachedOutcome, hit, checkErr := o.rejectedReceipts.Check(requestID, fingerprint); checkErr != nil {
		o.admissionsMu.Unlock()
		return APISendResult{Accepted: false, Error: "REQUEST_ID_CONFLICT"}, nil
	} else if hit && cachedOutcome != nil {
		o.admissionsMu.Unlock()
		return apiSendResultFromStored(*cachedOutcome, cachedOutcome.ExecutionState), nil
	}

	if inFlight, exists := o.requestAdmissions[requestID]; exists {
		o.admissionsMu.Unlock()
		if inFlight.fingerprint != fingerprint {
			return APISendResult{Accepted: false, Error: "REQUEST_ID_CONFLICT"}, nil
		}
		select {
		case <-inFlight.done:
			return inFlight.result, inFlight.err
		case <-ctx.Done():
			return APISendResult{}, ctx.Err()
		}
	}

	existing, found := o.findMessageByIDAcrossConversations(requestID)
	if found {
		if existing == nil || existing.conversationID != convID || existing.message.ApiRequest.Fingerprint != fingerprint {
			o.admissionsMu.Unlock()
			return APISendResult{Accepted: false, Error: "REQUEST_ID_CONFLICT"}, nil
		}
		storedReq := existing.message.ApiRequest
		if storedReq.StoreGeneration != req.StoreGeneration {
			o.admissionsMu.Unlock()
			return APISendResult{Accepted: false, MessageID: requestID, Error: "REQUEST_OUTCOME_UNKNOWN"}, nil
		}
		if storedReq.State == "outcome_unknown" {
			o.admissionsMu.Unlock()
			return APISendResult{
				Accepted:       false,
				MessageID:      requestID,
				Error:          "REQUEST_OUTCOME_UNKNOWN",
				ConversationID: existing.conversationID,
				ExecutionState: storedReq.State,
			}, nil
		}
		key := requestReceiptKey{
			store:      existing.store,
			id:         requestID,
			generation: req.StoreGeneration,
			createdAt:  existing.message.CreatedAt,
		}
		accepted := o.isAcceptedRequest(key)
		if storedReq.Outcome != nil && (storedReq.State != "pending" || accepted) {
			o.admissionsMu.Unlock()
			return apiSendResultFromStored(*storedReq.Outcome, storedReq.State), nil
		}
		if storedReq.State != "pending" || accepted {
			o.admissionsMu.Unlock()
			return APISendResult{
				Accepted:       true,
				MessageID:      requestID,
				ConversationID: existing.conversationID,
				ExecutionState: storedReq.State,
			}, nil
		}
	}

	flight := &inFlightAdmission{
		fingerprint: fingerprint,
		done:        make(chan struct{}),
	}
	o.requestAdmissions[requestID] = flight
	o.admissionsMu.Unlock()

	var (
		finalRes APISendResult
		finalErr error
	)
	defer func() {
		o.admissionsMu.Lock()
		if finalErr == nil && !finalRes.Accepted && stores.IsPermanentValidationRejection(finalRes.Error) {
			o.rejectedReceipts.Record(requestID, fingerprint, storedOutcomeFromAPISend(finalRes))
		}
		flight.result = finalRes
		flight.err = finalErr
		delete(o.requestAdmissions, requestID)
		close(flight.done)
		o.admissionsMu.Unlock()
	}()

	var metadata types.StoredApiRequest
	var existingMsg *types.StoredMessage
	effectiveText := req.Text
	effectiveConvID := convID
	effectivePolicy := busyPolicy
	var existingCreatedAt string

	if existing != nil && existing.message.ApiRequest != nil {
		msgCopy := existing.message
		existingMsg = &msgCopy
		metadata = *existing.message.ApiRequest
		existingCreatedAt = existing.message.CreatedAt
		effectiveConvID = existing.conversationID
		if metadata.QueuedText != nil {
			effectiveText = *metadata.QueuedText
		}
		if metadata.QueuedFallback {
			effectivePolicy = BusyPolicyQueue
		} else if metadata.QueuedPolicy != "" {
			effectivePolicy = BusyPolicy(metadata.QueuedPolicy)
		}
	} else {
		initOrder := -1
		metadata = types.StoredApiRequest{
			StoreGeneration: req.StoreGeneration,
			Fingerprint:     fingerprint,
			Text:            strings.TrimSpace(req.Text),
			ConversationID:  strings.TrimSpace(convID),
			BusyPolicy:      string(busyPolicy),
			Images:          cloneStringSlice(req.Images),
			ResponseFormat:  cloneRawMessage(req.ResponseFormat),
			QueueOrder:      &initOrder,
			State:           "pending",
		}
	}

	delivery := &requestDelivery{
		id:             requestID,
		store:          scopedStore,
		generation:     req.StoreGeneration,
		fingerprint:    fingerprint,
		createdAt:      existingCreatedAt,
		conversationID: effectiveConvID,
		queuedFallback: metadata.QueuedFallback,
	}
	admission := &apiAdmission{
		delivery: delivery,
		metadata: metadata,
		existing: existingMsg,
	}

	outcome, sendErr := o.sendApiMessage(
		ctx,
		effectiveText,
		effectiveConvID,
		req.Images,
		req.AttachmentFilenames,
		effectivePolicy,
		admission,
		req.ResponseFormat,
	)
	if sendErr != nil {
		if errors.Is(sendErr, stores.ErrStoreGenerationChanged) {
			finalRes = APISendResult{Accepted: false, MessageID: requestID, Error: "STORE_GENERATION_CHANGED"}
			return finalRes, nil
		}
		finalErr = sendErr
		return APISendResult{}, sendErr
	}

	if outcome.Accepted {
		liveMsg, exists := scopedStore.GetByID(requestID)
		if !exists || liveMsg.ApiRequest == nil ||
			liveMsg.ApiRequest.StoreGeneration != req.StoreGeneration ||
			liveMsg.ApiRequest.Fingerprint != fingerprint ||
			!scopedStore.CanAcceptDelivery(req.StoreGeneration) {
			finalRes = APISendResult{Accepted: false, MessageID: requestID, Error: "STORE_GENERATION_CHANGED"}
			return finalRes, nil
		}

		key := requestReceiptKey{
			store:      scopedStore,
			id:         requestID,
			generation: req.StoreGeneration,
			createdAt:  liveMsg.CreatedAt,
		}
		o.deliveryMu.Lock()
		freshReq, hasFresh := scopedStore.GetRequestReceipt(requestID)
		curState := liveMsg.ApiRequest.State
		if hasFresh {
			curState = freshReq.State
		}
		if curState == "pending" {
			o.acceptedRequests[key] = struct{}{}
		}
		o.deliveryMu.Unlock()

		var receipt types.StoredApiRequestOutcome
		if liveMsg.ApiRequest.Outcome != nil {
			receipt = *liveMsg.ApiRequest.Outcome
		} else {
			receipt = storedOutcomeFromAPISend(outcome)
			receipt.ExecutionState = curState
		}

		if err := scopedStore.SaveRequestOutcome(requestID, receipt); err != nil {
			if errors.Is(err, stores.ErrStoreGenerationChanged) {
				finalRes = APISendResult{Accepted: false, MessageID: requestID, Error: "STORE_GENERATION_CHANGED"}
				return finalRes, nil
			}
			finalErr = err
			return APISendResult{}, err
		}

		latestState := curState
		if latest, ok := scopedStore.GetRequestReceipt(requestID); ok && latest != nil {
			latestState = latest.State
		}
		finalRes = apiSendResultFromStored(receipt, latestState)
		return finalRes, nil
	}

	finalRes = outcome
	return finalRes, nil
}

const missingUpload = "Uploaded file not found"

// A turn with text is still a request to process every named upload. Check
// new admissions before recording a user message or choosing a busy route.
func (o *Orchestrator) uploadsReady(id string, images, files []string, audioFile string) bool {
	if len(images) == 0 && len(files) == 0 && audioFile == "" {
		return true
	}
	if o.uploads == nil {
		return false
	}
	for _, image := range images {
		if !uploads.IsImageDataURL(image) && o.uploads.GetPath(image, id) == "" {
			return false
		}
	}
	for _, file := range files {
		if o.uploads.GetPath(file, id) == "" {
			return false
		}
	}
	return audioFile == "" || o.uploads.GetPath(audioFile, id) != ""
}

func (o *Orchestrator) sendApiMessage(
	ctx context.Context,
	text string,
	conversationID string,
	images []string,
	attachmentFilenames []string,
	busyPolicy BusyPolicy,
	admission *apiAdmission,
	responseFormat json.RawMessage,
) (APISendResult, error) {
	trimmedText := strings.TrimSpace(text)
	if trimmedText == "" && len(images) == 0 && len(attachmentFilenames) == 0 {
		return APISendResult{Accepted: false, Error: "text is required and must be non-empty"}, nil
	}
	if len(images) > 0 || len(attachmentFilenames) > 0 {
		scope := o.ResolveDeliveryScope(conversationID, false)
		if !scope.Accepted {
			return APISendResult{Accepted: false, Error: scope.Error}, nil
		}
		if !o.uploadsReady(scope.ConversationID, images, attachmentFilenames, "") {
			return APISendResult{Accepted: false, Error: missingUpload}, nil
		}
	}

	requestedConvID := strings.TrimSpace(conversationID)
	payload := busyPayload{
		text: text, images: images, attachmentFilenames: attachmentFilenames,
		busyPolicy: busyPolicy, admission: admission, responseFormat: responseFormat,
		fromAPI: true,
	}

	// Fast-path busy check before auth.
	o.reserveMu.Lock()
	busyTarget, busyErr := o.inspectBusyRouteLocked(requestedConvID, busyPolicy)
	if busyErr != nil {
		o.reserveMu.Unlock()
		return *busyErr, nil
	}
	if busyTarget != nil {
		busyTarget.IncQueuePreparations()
		o.reserveMu.Unlock()
		res, err := o.acceptBusyMessageWithPrepHeld(ctx, busyTarget, busyTarget, payload)
		if err != nil {
			return APISendResult{}, err
		}
		qc := busyTarget.QueuedTurnsCount()
		res.ConversationID = busyTarget.ConversationID()
		res.QueueCount = &qc
		return res, nil
	}
	o.reserveMu.Unlock()

	targetConvID := requestedConvID
	if targetConvID == "" {
		targetConvID = conversation.InboxConversationID
	}
	if o.conversations.Get(targetConvID) == nil {
		return APISendResult{Accepted: false, Error: "Conversation not found"}, nil
	}

	sess, err := o.sessions.acquireForAPI(targetConvID)
	if err != nil {
		return APISendResult{}, err
	}
	defer o.sessions.releaseForAPI(sess)

	compiled, err := types.CompileResponseFormat(responseFormat)
	if err != nil {
		var soErr *types.StructuredOutputError
		if errors.As(err, &soErr) {
			return APISendResult{Accepted: false, Error: soErr.Code, Reason: soErr.Message}, nil
		}
		return APISendResult{}, err
	}
	if err := types.AssertStructuredOutputSupport(sess.Strategy != nil && sess.Strategy.SupportsStructuredOutput(), compiled); err != nil {
		var soErr *types.StructuredOutputError
		if errors.As(err, &soErr) {
			return APISendResult{Accepted: false, Error: soErr.Code, Reason: soErr.Message}, nil
		}
		return APISendResult{}, err
	}

	o.checkAndSendAuthStatus(ctx, sess)
	if !sess.IsAuthenticated() {
		return APISendResult{Accepted: false, Error: types.ErrorCodeNeedAuth}, nil
	}

	// Re-check and atomically claim idle session OR route to busy under reserveMu.
	o.reserveMu.Lock()
	busyTarget, busyErr = o.inspectBusyRouteLocked(requestedConvID, busyPolicy)
	if busyErr != nil {
		o.reserveMu.Unlock()
		return *busyErr, nil
	}
	if busyTarget != nil {
		busyTarget.IncQueuePreparations()
		o.reserveMu.Unlock()
		res, err := o.acceptBusyMessageWithPrepHeld(ctx, busyTarget, busyTarget, payload)
		if err != nil {
			return APISendResult{}, err
		}
		qc := busyTarget.QueuedTurnsCount()
		res.ConversationID = busyTarget.ConversationID()
		res.QueueCount = &qc
		return res, nil
	}

	// Atomically reserve sess and register activeRun so immediate steer/interrupt sees it.
	run := o.tryBeginTurnLocked(sess, responseFormat)
	o.reserveMu.Unlock()
	if run == nil {
		return APISendResult{Accepted: false, Error: types.ErrorCodeAgentBusy}, nil
	}

	return o.startReservedAPIMessage(sess, run, payload)
}

// Both idle admission and a busy-to-idle handoff acknowledge the saved user
// message before the response finishes. The response outlives the HTTP request.
func (o *Orchestrator) startReservedAPIMessage(sess *SessionContext, run *activeRun, payload busyPayload) (APISendResult, error) {
	admission := payload.admission
	prepared, err := o.addUserMessageAndEmit(sess, payload.text, payload.images, "", "", payload.attachmentFilenames, admission)
	if err != nil {
		o.clearActiveRun(sess, run)
		sess.SetProcessing(false, nil)
		// Preserve any queued turn that arrived during preparation.
		o.scheduleQueueDrain(sess)
		return APISendResult{}, err
	}

	var reqMsgID string
	var owner *requestDelivery
	replyEligible := true
	alreadyMarkedRunning := false
	if admission != nil {
		reqMsgID = admission.delivery.id
		owner = admission.delivery
		replyEligible = !owner.queuedFallback

		bundle, bErr := o.sessionBundle(sess)
		if bErr != nil || !o.isCurrentStore(sess, bundle.MessageStore, false) ||
			owner.store != bundle.MessageStore || !bundle.MessageStore.CanAcceptDelivery(owner.generation) {
			o.clearActiveRun(sess, run)
			sess.SetProcessing(false, nil)
			o.clearAcceptedRequest(owner.key())
			o.scheduleQueueDrain(sess)
			return APISendResult{}, stores.ErrStoreGenerationChanged
		}
		curReceipt, ok := bundle.MessageStore.GetRequestReceipt(reqMsgID)
		if !ok || curReceipt.State != "pending" {
			o.clearActiveRun(sess, run)
			sess.SetProcessing(false, nil)
			o.clearAcceptedRequest(owner.key())
			o.scheduleQueueDrain(sess)
			return APISendResult{}, stores.ErrStoreGenerationChanged
		}
		if err := bundle.MessageStore.UpdateRequestState(reqMsgID, "running", nil); err != nil {
			o.clearActiveRun(sess, run)
			sess.SetProcessing(false, nil)
			o.clearAcceptedRequest(owner.key())
			o.scheduleQueueDrain(sess)
			return APISendResult{}, err
		}
		o.clearAcceptedRequest(owner.key())
		alreadyMarkedRunning = true
	}

	o.bgWG.Add(1)
	go func() {
		defer o.bgWG.Done()
		if runErr := o.runAgentResponse(
			context.Background(),
			sess,
			prepared.messageID,
			prepared.text,
			prepared.imageURLs,
			prepared.audioFilename,
			prepared.attachmentFilenames,
			reqMsgID,
			payload.responseFormat,
			owner,
			replyEligible,
			run,
			alreadyMarkedRunning,
		); runErr != nil {
			o.log.Warn(fmt.Sprintf("REST send-message agent run failed: %v", runErr))
		}
		o.drainQueuedTurns(sess)
	}()

	return APISendResult{
		Accepted:       true,
		MessageID:      prepared.messageID,
		ConversationID: sess.ConversationID(),
		Resolution:     "started",
	}, nil
}

// inspectBusyRouteLocked inspects whether the send target is busy or blocked.
// Caller must hold o.reserveMu.
func (o *Orchestrator) inspectBusyRouteLocked(
	requestedConvID string,
	busyPolicy BusyPolicy,
) (*SessionContext, *APISendResult) {
	if o.closing.Load() || (o.checkpoints != nil && o.checkpoints.IsRestoring()) {
		return nil, &APISendResult{Accepted: false, Error: types.ErrorCodeAgentBusy}
	}
	activeProcessing := o.processingSessions()

	if requestedConvID != "" {
		if o.conversations.Get(requestedConvID) == nil || o.conversations.IsRetiring(requestedConvID) {
			return nil, &APISendResult{Accepted: false, Error: "Conversation not found"}
		}
		if o.sessions.HasSessionAction(requestedConvID) {
			return nil, &APISendResult{Accepted: false, Error: types.ErrorCodeAgentBusy}
		}
		return o.sessions.ReservedForConversation(requestedConvID), nil
	}

	if (busyPolicy == BusyPolicyQueue || busyPolicy == BusyPolicySteer) && len(activeProcessing) > 0 {
		target, failRes := o.resolveControlTarget("", AgentControlAction(busyPolicy))
		if target == nil {
			res := controlFailureForSendMessage(failRes)
			return nil, &res
		}
		return target, nil
	}

	if len(activeProcessing) > 0 {
		if len(activeProcessing) == 1 {
			return nil, &APISendResult{
				Accepted:       false,
				Error:          types.ErrorCodeAgentBusy,
				Reason:         "Agent run is active; provide conversationId or a queue/steer busyPolicy.",
				ConversationID: activeProcessing[0].ConversationID(),
			}
		}
		return nil, &APISendResult{
			Accepted: false,
			Error:    types.ErrorCodeAgentBusy,
			Reason:   "Multiple active agent runs; provide conversationId.",
		}
	}

	if o.conversations.Get(conversation.InboxConversationID) == nil {
		return nil, &APISendResult{Accepted: false, Error: "Conversation not found"}
	}
	return o.sessions.ReservedForConversation(conversation.InboxConversationID), nil
}

// --- Interrupt & Queue Management Endpoints ---

func (o *Orchestrator) interruptSession(ctx *SessionContext) {
	o.runsMu.Lock()
	cancelCheckpoint := o.checkpointStarts[ctx]
	o.runsMu.Unlock()
	if cancelCheckpoint != nil {
		cancelCheckpoint()
	}
	// Also with a checkpoint: it can end just now, and the provider is asked next.
	if ctx.Strategy != nil {
		ctx.Strategy.InterruptAgent()
	}
}

// InterruptFromAPI interrupts the active turn for conversationID (or sole active turn if omitted).
func (o *Orchestrator) InterruptFromAPI(conversationID string) AgentControlResult {
	target, failRes := o.resolveControlTarget(strings.TrimSpace(conversationID), ControlActionInterrupt)
	if target == nil {
		f := false
		failRes.Interrupted = &f
		return failRes
	}
	o.interruptSession(target)
	t := true
	return AgentControlResult{
		Accepted:       true,
		Action:         ControlActionInterrupt,
		Interrupted:    &t,
		ConversationID: target.ConversationID(),
	}
}

// DeleteQueuedTurn removes a queued turn by ID or base-10 index.
func (o *Orchestrator) DeleteQueuedTurn(ctx context.Context, conversationID, turnID string) (QueueDeleteResult, error) {
	normalizedTurnID := strings.TrimSpace(turnID)
	if normalizedTurnID == "" {
		return QueueDeleteResult{Removed: false}, nil
	}

	sess := o.findQueueTargetSession(conversationID)
	if sess == nil {
		return QueueDeleteResult{Removed: false}, nil
	}

	removed := findQueuedTurn(sess, normalizedTurnID)
	if removed == nil {
		qc := sess.QueuedTurnsCount()
		return QueueDeleteResult{
			Removed:        false,
			ConversationID: sess.ConversationID(),
			QueueCount:     &qc,
		}, nil
	}

	bundle, err := o.sessionBundle(sess)
	if err != nil || !o.isCurrentStore(sess, bundle.MessageStore, false) || !o.tryLockQueuedTurn(sess, removed) {
		qc := sess.QueuedTurnsCount()
		return QueueDeleteResult{
			Removed:        false,
			ConversationID: sess.ConversationID(),
			QueueCount:     &qc,
		}, nil
	}
	defer func() {
		o.unlockQueueTurn(removed)
		o.scheduleQueueDrain(sess)
	}()

	msgStore := bundle.MessageStore
	if msg, ok := msgStore.GetByID(removed.MessageID); ok && msg.ApiRequest != nil {
		cancelled, cancelErr := msgStore.CancelQueuedRequest(removed.MessageID)
		if cancelErr != nil {
			return QueueDeleteResult{}, cancelErr
		}
		if !cancelled {
			qc := sess.QueuedTurnsCount()
			return QueueDeleteResult{
				Removed:        false,
				ConversationID: sess.ConversationID(),
				QueueCount:     &qc,
			}, nil
		}
		key := requestReceiptKey{
			store:      msgStore,
			id:         removed.MessageID,
			generation: msg.ApiRequest.StoreGeneration,
			createdAt:  msg.CreatedAt,
		}
		o.clearAcceptedRequest(key)
	} else {
		_, _ = msgStore.RemoveByID(removed.MessageID)
	}

	sess.RemoveQueuedTurn(removed)
	o.deleteQueuedReply(removed)
	o.emitQueueUpdate(sess, removed.MessageID)

	qc := sess.QueuedTurnsCount()
	return QueueDeleteResult{
		Removed:        true,
		ConversationID: sess.ConversationID(),
		QueueCount:     &qc,
		MessageID:      removed.MessageID,
	}, nil
}

// UpdateQueuedTurn edits a queued turn's text and/or policy, supporting promote-to-steer.
func (o *Orchestrator) UpdateQueuedTurn(
	ctx context.Context,
	conversationID string,
	turnID string,
	payload QueueUpdateRequest,
) (QueueUpdateResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	normalizedTurnID := strings.TrimSpace(turnID)
	if normalizedTurnID == "" {
		return QueueUpdateResult{Updated: false}, nil
	}

	sess := o.findQueueTargetSession(conversationID)
	if sess == nil {
		return QueueUpdateResult{Updated: false}, nil
	}

	turn := findQueuedTurn(sess, normalizedTurnID)
	if turn == nil {
		qc := sess.QueuedTurnsCount()
		return QueueUpdateResult{
			Updated:        false,
			ConversationID: sess.ConversationID(),
			QueueCount:     &qc,
		}, nil
	}

	bundle, err := o.sessionBundle(sess)
	if err != nil || !o.isCurrentStore(sess, bundle.MessageStore, false) || !o.tryLockQueuedTurn(sess, turn) {
		return QueueUpdateResult{Updated: false}, nil
	}
	defer func() {
		o.unlockQueueTurn(turn)
		o.scheduleQueueDrain(sess)
	}()

	msgStore := bundle.MessageStore
	nextText := strings.TrimSpace(payload.Text)
	if nextText == "" {
		if turn.DisplayText != "" {
			nextText = turn.DisplayText
		} else {
			nextText = turn.Text
		}
	}

	delivery := o.requestDeliveryFromStore(sess, turn.MessageID, msgStore)
	requestedPolicy := payload.Policy
	if requestedPolicy == "" {
		requestedPolicy = turn.Policy
	}
	policy := requestedPolicy
	if policy == BusyPolicySteer &&
		(len(bytes.TrimSpace(turn.ResponseFormat)) > 0 || sess.HasActiveResponseFormat()) {
		policy = BusyPolicyQueue
	}

	if delivery != nil {
		if err := msgStore.SaveQueuedRequest(turn.MessageID, nextText, string(policy), delivery.queuedFallback, nil); err != nil {
			return QueueUpdateResult{}, err
		}
	} else if strings.TrimSpace(payload.Text) != "" {
		msgStore.UpdateBody(turn.MessageID, nextText)
	}
	if !o.isCurrentStore(sess, msgStore, false) {
		return QueueUpdateResult{Updated: false}, nil
	}

	promote := policy == BusyPolicySteer && turn.Policy != BusyPolicySteer
	sess.mu.Lock()
	turn.Text = nextText
	turn.DisplayText = nextText
	turn.Policy = policy
	hasContent := len(turn.ImageURLs) > 0 || len(turn.AttachmentFilenames) > 0 || turn.AudioFilename != ""
	imgCopy := cloneStringSlice(turn.ImageURLs)
	attCopy := cloneStringSlice(turn.AttachmentFilenames)
	audioCopy := turn.AudioFilename
	sess.mu.Unlock()

	if promote && sess.IsProcessing() && strategySupportsSteer(sess.Strategy) && nextText != "" &&
		(!hasContent || sess.Strategy.SupportsSteerContent()) {
		run := o.getActiveRun(sess)
		steerText := nextText
		if hasContent {
			steerText = o.promptContext.BuildFullPrompt(ctx, nextText, imgCopy, audioCopy, attCopy, nil, sess.ConversationID())
		}
		if o.isCurrentStore(sess, msgStore, false) && sess.IsProcessing() && o.getActiveRun(sess) == run {
			if delivery != nil {
				if err := msgStore.UpdateRequestState(turn.MessageID, "running", nil); err != nil {
					return QueueUpdateResult{}, err
				}
			}
			var outcome provider.SteerResult
			if o.isCurrentStore(sess, msgStore, false) && sess.IsProcessing() && o.getActiveRun(sess) == run {
				outcome, _ = sess.Strategy.SteerAgent(ctx, steerText, false, delivery != nil)
			}
			switch {
			case outcome == provider.SteerOutcomeUnknown && delivery != nil:
				o.waitRetirement(sess.ConversationID())
				if o.matchesReplyDelivery(sess, delivery) {
					_ = msgStore.UpdateRequestState(turn.MessageID, "outcome_unknown", nil)
				}
				sess.RemoveQueuedTurn(turn)
				o.deleteQueuedReply(turn)
			case outcome == provider.SteerHandled:
				if delivery != nil {
					_ = o.settleHandledSteer(sess, delivery, run)
				}
				sess.RemoveQueuedTurn(turn)
				o.deleteQueuedReply(turn)
			case delivery != nil && o.isCurrentStore(sess, msgStore, false):
				if err := msgStore.SaveQueuedRequest(turn.MessageID, nextText, string(policy), true, nil); err != nil {
					return QueueUpdateResult{}, err
				}
				o.markQueuedReplyPromoting(turn)
			}
		}
	}

	o.emitQueueUpdate(sess, "")
	qc := sess.QueuedTurnsCount()
	return QueueUpdateResult{
		Updated:        true,
		ConversationID: sess.ConversationID(),
		QueueCount:     &qc,
		MessageID:      turn.MessageID,
	}, nil
}

// ReorderQueue reorders queued turns according to turnIDs (deduplicating repeated IDs and appending
// unmentioned turns in their original order) and durably checkpoints queueOrder.
func (o *Orchestrator) ReorderQueue(ctx context.Context, conversationID string, turnIDs []string) (QueueReorderResult, error) {
	sess := o.findQueueTargetSession(conversationID)
	if sess == nil {
		return QueueReorderResult{Reordered: false}, nil
	}

	snapshot := sess.QueuedTurnsSnapshot()
	byID := make(map[string]*QueuedAgentTurn, len(snapshot))
	for i, turn := range snapshot {
		key := turn.ID
		if key == "" {
			key = strconv.Itoa(i)
		}
		byID[key] = turn
	}

	used := make(map[string]bool, len(snapshot))
	ordered := make([]*QueuedAgentTurn, 0, len(snapshot))
	for _, id := range turnIDs {
		turn, ok := byID[id]
		if !ok || used[id] {
			continue
		}
		used[id] = true
		ordered = append(ordered, turn)
	}
	for i, turn := range snapshot {
		key := turn.ID
		if key == "" {
			key = strconv.Itoa(i)
		}
		if !used[key] {
			ordered = append(ordered, turn)
		}
	}

	if !o.tryLockQueuePrefix(sess, snapshot) {
		return QueueReorderResult{Reordered: false}, nil
	}
	defer func() {
		o.unlockQueueTurns(ordered)
		o.scheduleQueueDrain(sess)
	}()

	bundle, err := o.sessionBundle(sess)
	if err != nil || !o.isCurrentStore(sess, bundle.MessageStore, false) {
		return QueueReorderResult{Reordered: false}, nil
	}

	msgIDs := make([]string, len(ordered))
	for i, t := range ordered {
		msgIDs[i] = t.MessageID
	}
	if err := bundle.MessageStore.SaveQueueOrder(msgIDs); err != nil {
		return QueueReorderResult{}, err
	}
	if !o.isCurrentStore(sess, bundle.MessageStore, false) {
		return QueueReorderResult{Reordered: false}, nil
	}

	sess.ReplaceQueuedTurnsPrefix(ordered)
	o.emitQueueUpdate(sess, "")
	qc := sess.QueuedTurnsCount()
	return QueueReorderResult{
		Reordered:      true,
		ConversationID: sess.ConversationID(),
		QueueCount:     &qc,
	}, nil
}

func (o *Orchestrator) findQueueTargetSession(conversationID string) *SessionContext {
	targetConvID := strings.TrimSpace(conversationID)
	if targetConvID != "" {
		return o.sessions.ProcessingForConversation(targetConvID)
	}
	for _, s := range o.sessions.All() {
		if s.IsProcessing() && s.QueuedTurnsCount() > 0 {
			return s
		}
	}
	return nil
}

func findQueuedTurn(ctx *SessionContext, turnID string) *QueuedAgentTurn {
	turns := ctx.QueuedTurnsSnapshot()
	numIdx, numErr := strconv.Atoi(turnID)
	isExactInt := numErr == nil && strconv.Itoa(numIdx) == turnID
	for i, turn := range turns {
		if turn.ID == turnID || (isExactInt && i == numIdx) {
			return turn
		}
	}
	return nil
}

// --- Chat, Busy Routing, Streaming Turn Execution & Queue Draining ---

type busyPayload struct {
	text                string
	images              []string
	audio               string
	audioFilename       string
	attachmentFilenames []string
	responseFormat      json.RawMessage
	busyPolicy          BusyPolicy
	admission           *apiAdmission
	fromAPI             bool
}

func (o *Orchestrator) handleWSSendChatMessage(ctx context.Context, sess *SessionContext, msg WSClientMessage) error {
	if !o.uploadsReady(sess.ConversationID(), msg.Images, msg.AttachmentFilenames, msg.AudioFilename) {
		sess.Send(types.WSEventError, map[string]any{"message": missingUpload})
		return nil
	}
	policy := msg.BusyPolicy
	if policy == "" {
		policy = BusyPolicyQueue
	}
	payload := busyPayload{
		text: msg.Text, images: msg.Images, audio: msg.Audio, audioFilename: msg.AudioFilename,
		attachmentFilenames: msg.AttachmentFilenames, busyPolicy: policy, responseFormat: msg.ResponseFormat,
	}
	o.reserveMu.Lock()
	processing := o.sessions.ReservedForConversation(sess.ConversationID())
	if processing != nil {
		processing.IncQueuePreparations()
		o.reserveMu.Unlock()
		return o.handleBusyMessageWithPrepHeld(ctx, processing, sess, payload)
	}
	o.reserveMu.Unlock()

	return o.handleChatMessage(ctx, sess, payload)
}

func (o *Orchestrator) handleChatMessage(ctx context.Context, sess *SessionContext, payload busyPayload) error {
	responseFormat := payload.responseFormat
	compiled, err := types.CompileResponseFormat(responseFormat)
	if err != nil {
		return err
	}
	if err := types.AssertStructuredOutputSupport(sess.Strategy != nil && sess.Strategy.SupportsStructuredOutput(), compiled); err != nil {
		return err
	}
	if !sess.IsAuthenticated() {
		sess.Send(types.WSEventError, map[string]any{"message": types.ErrorCodeNeedAuth})
		return nil
	}

	o.reserveMu.Lock()
	if processing := o.sessions.ReservedForConversation(sess.ConversationID()); processing != nil {
		processing.IncQueuePreparations()
		o.reserveMu.Unlock()
		return o.handleBusyMessageWithPrepHeld(ctx, processing, sess, payload)
	}
	run := o.tryBeginTurnLocked(sess, responseFormat)
	o.reserveMu.Unlock()
	if run == nil {
		sess.Send(types.WSEventError, map[string]any{"message": types.ErrorCodeAgentBusy})
		return nil
	}

	return o.runReservedChatMessage(ctx, sess, run, payload.text, payload.images, payload.audio, payload.audioFilename, payload.attachmentFilenames, responseFormat)
}

func (o *Orchestrator) runReservedChatMessage(
	ctx context.Context,
	sess *SessionContext,
	run *activeRun,
	text string,
	images []string,
	audio, audioFilenameFromClient string,
	attachmentFilenames []string,
	responseFormat json.RawMessage,
) error {
	o.sessions.Broadcast(types.WSEventSessionsUpdated, map[string]any{
		"count":         o.sessions.Size(),
		"anyProcessing": true,
	})

	prepared, err := o.addUserMessageAndEmit(sess, text, images, audio, audioFilenameFromClient, attachmentFilenames, nil)
	if err != nil {
		o.clearActiveRun(sess, run)
		sess.SetProcessing(false, nil)
		o.sessions.Broadcast(types.WSEventSessionsUpdated, map[string]any{
			"count":         o.sessions.Size(),
			"anyProcessing": o.IsProcessing(),
		})
		o.drainQueuedTurns(sess)
		return err
	}
	_ = o.runAgentResponse(
		ctx,
		sess,
		prepared.messageID,
		prepared.text,
		prepared.imageURLs,
		prepared.audioFilename,
		prepared.attachmentFilenames,
		"",
		responseFormat,
		nil,
		true,
		run,
		false,
	)
	o.drainQueuedTurns(sess)
	return nil
}

func (o *Orchestrator) handleBusyMessageWithPrepHeld(
	ctx context.Context,
	processingCtx *SessionContext,
	requesterCtx *SessionContext,
	payload busyPayload,
) error {
	res, err := o.acceptBusyMessageWithPrepHeld(ctx, processingCtx, requesterCtx, payload)
	if err != nil {
		return err
	}
	if !res.Accepted {
		errData := map[string]any{
			"message": firstNonEmpty(res.Reason, res.Error, types.ErrorCodeAgentBusy),
		}
		if strings.HasPrefix(res.Error, "STRUCTURED_OUTPUT_") || res.Error == types.ErrCodeInvalidResponseFormat {
			errData["code"] = res.Error
		}
		requesterCtx.Send(types.WSEventError, errData)
	}
	return nil
}

func (o *Orchestrator) handleControlMessage(
	ctx context.Context,
	action AgentControlAction,
	requesterCtx *SessionContext,
	payload busyPayload,
) error {
	if !o.uploadsReady(requesterCtx.ConversationID(), payload.images, payload.attachmentFilenames, payload.audioFilename) {
		o.emitControlResult(requesterCtx, AgentControlResult{Action: action, ConversationID: requesterCtx.ConversationID(), Error: missingUpload, Reason: missingUpload})
		return nil
	}
	o.reserveMu.Lock()
	target, failRes := o.resolveControlTarget(requesterCtx.ConversationID(), action)
	// The browser may have queued its message just as the reply finished.
	// Use the same idle handoff as a queue preparation that outlives a turn.
	if target == nil && action == ControlActionQueue && failRes.Error == types.ErrorCodeAgentBusy &&
		requesterCtx.IsAuthenticated() && !requesterCtx.IsDestroyed() && !o.hasSessionAction(requesterCtx.ConversationID()) {
		target = requesterCtx
	}
	if target == nil {
		o.reserveMu.Unlock()
		o.emitControlResult(requesterCtx, failRes)
		return nil
	}

	target.IncQueuePreparations()
	o.reserveMu.Unlock()
	payload.busyPolicy = BusyPolicy(action)
	res, err := o.acceptBusyMessageWithPrepHeld(ctx, target, requesterCtx, payload)
	if err != nil {
		return err
	}
	qc := target.QueuedTurnsCount()
	o.emitControlResult(requesterCtx, AgentControlResult{
		Accepted:       res.Accepted,
		Action:         action,
		ConversationID: target.ConversationID(),
		MessageID:      res.MessageID,
		ResolvedPolicy: res.ResolvedPolicy,
		QueueCount:     &qc,
		Error:          res.Error,
		Reason:         firstNonEmpty(res.Reason, res.Error),
	})
	return nil
}

func (o *Orchestrator) handleInterruptControl(requesterCtx *SessionContext) {
	target, failRes := o.resolveControlTarget(requesterCtx.ConversationID(), ControlActionInterrupt)
	if target == nil {
		f := false
		failRes.Interrupted = &f
		o.emitControlResult(requesterCtx, failRes)
		return
	}
	o.interruptSession(target)
	t := true
	o.emitControlResult(requesterCtx, AgentControlResult{
		Accepted:       true,
		Action:         ControlActionInterrupt,
		Interrupted:    &t,
		ConversationID: target.ConversationID(),
	})
}

func (o *Orchestrator) emitControlResult(requesterCtx *SessionContext, res AgentControlResult) {
	data := map[string]any{
		"accepted": res.Accepted,
		"action":   string(res.Action),
	}
	if res.ConversationID != "" {
		data["conversationId"] = res.ConversationID
	}
	if res.Interrupted != nil {
		data["interrupted"] = *res.Interrupted
	}
	if res.MessageID != "" {
		data["messageId"] = res.MessageID
	}
	if res.ResolvedPolicy != "" {
		data["resolvedPolicy"] = res.ResolvedPolicy
	}
	if res.QueueCount != nil {
		data["queueCount"] = *res.QueueCount
	}
	if res.Error != "" {
		data["error"] = res.Error
	}
	if res.Reason != "" {
		data["reason"] = res.Reason
	}
	requesterCtx.Send(types.WSEventControlResult, data)
	if !res.Accepted {
		errData := map[string]any{
			"message": firstNonEmpty(res.Reason, res.Error, types.ErrorCodeAgentBusy),
		}
		if strings.HasPrefix(res.Error, "STRUCTURED_OUTPUT_") || res.Error == types.ErrCodeInvalidResponseFormat {
			errData["code"] = res.Error
		}
		requesterCtx.Send(types.WSEventError, errData)
	}
}

// acceptBusyMessageWithPrepHeld handles a busy send where caller has already incremented
// processingCtx.IncQueuePreparations() so the session cannot go idle before preparation finishes.
func (o *Orchestrator) acceptBusyMessageWithPrepHeld(
	ctx context.Context,
	processingCtx *SessionContext,
	requesterCtx *SessionContext,
	payload busyPayload,
) (APISendResult, error) {
	releasedPrep := false
	releasePrep := func() {
		if !releasedPrep {
			releasedPrep = true
			processingCtx.DecQueuePreparations()
			o.scheduleQueueDrain(processingCtx)
			o.sessions.DestroyIfDetachedAndIdle(processingCtx.SessionID)
		}
	}
	defer releasePrep()

	// A reply can finish between finding the busy target and incrementing
	// preparations. An exclusive action may have claimed that gap. Once a
	// preparation is visible, later actions will see the reservation.
	if processingCtx.IsDestroyed() || o.hasSessionAction(processingCtx.ConversationID()) {
		return APISendResult{Accepted: false, Error: types.ErrorCodeAgentBusy}, nil
	}
	compiled, err := types.CompileResponseFormat(payload.responseFormat)
	if err != nil {
		var soErr *types.StructuredOutputError
		if errors.As(err, &soErr) {
			return APISendResult{Accepted: false, Error: soErr.Code, Reason: soErr.Message}, nil
		}
		return APISendResult{}, err
	}
	if err := types.AssertStructuredOutputSupport(
		processingCtx.Strategy != nil && processingCtx.Strategy.SupportsStructuredOutput(),
		compiled,
	); err != nil {
		var soErr *types.StructuredOutputError
		if errors.As(err, &soErr) {
			return APISendResult{Accepted: false, Error: soErr.Code, Reason: soErr.Message}, nil
		}
		return APISendResult{}, err
	}

	text := strings.TrimSpace(payload.text)
	if text == "" && len(payload.images) == 0 && len(payload.attachmentFilenames) == 0 && payload.audio == "" && payload.audioFilename == "" {
		return APISendResult{Accepted: false, Error: "text is required and must be non-empty"}, nil
	}

	policy := normalizeBusyPolicy(payload.busyPolicy)
	// If the previous turn ended, transfer this preparation to a new turn
	// before releasing it. Exclusive actions must see a continuous reservation.
	o.reserveMu.Lock()
	if payload.admission == nil && !processingCtx.IsProcessing() && processingCtx.QueuePreparations() == 1 &&
		processingCtx.QueuedTurnsCount() == 0 {
		if !processingCtx.IsAuthenticated() {
			o.reserveMu.Unlock()
			return APISendResult{Accepted: false, Error: types.ErrorCodeNeedAuth}, nil
		}
		run := o.tryBeginTurnLocked(processingCtx, payload.responseFormat)
		if run == nil {
			o.reserveMu.Unlock()
			return APISendResult{Accepted: false, Error: types.ErrorCodeAgentBusy}, nil
		}
		releasedPrep = true
		processingCtx.DecQueuePreparations()
		o.reserveMu.Unlock()
		if requesterCtx != processingCtx {
			o.sessions.RebindConversation(requesterCtx, processingCtx.ConversationID())
		}
		if payload.fromAPI {
			payload.text = text
			o.sessions.Broadcast(types.WSEventSessionsUpdated, map[string]any{
				"count": o.sessions.Size(), "anyProcessing": true,
			})
			res, err := o.startReservedAPIMessage(processingCtx, run, payload)
			if err != nil {
				o.sessions.Broadcast(types.WSEventSessionsUpdated, map[string]any{
					"count": o.sessions.Size(), "anyProcessing": o.IsProcessing(),
				})
				return APISendResult{}, err
			}
			res.ResolvedPolicy = res.Resolution
			return res, nil
		}
		if err := o.runReservedChatMessage(
			ctx, processingCtx, run, text, payload.images, payload.audio, payload.audioFilename, payload.attachmentFilenames, payload.responseFormat,
		); err != nil {
			return APISendResult{}, err
		}
		return APISendResult{Accepted: true, ResolvedPolicy: "started", Resolution: "started"}, nil
	}
	o.reserveMu.Unlock()

	if policy == BusyPolicyReject {
		return APISendResult{Accepted: false, Error: types.ErrorCodeAgentBusy}, nil
	}

	run := o.getActiveRun(processingCtx)
	bundle, err := o.sessionBundle(processingCtx)
	if err != nil {
		return APISendResult{}, err
	}
	msgStore := bundle.MessageStore

	saved, err := o.addUserMessageAndEmit(
		processingCtx,
		text,
		payload.images,
		payload.audio,
		payload.audioFilename,
		payload.attachmentFilenames,
		payload.admission,
	)
	if err != nil {
		return APISendResult{}, err
	}

	hasContent := len(saved.imageURLs) > 0 || len(saved.attachmentFilenames) > 0 || saved.audioFilename != ""
	unsupportedContent := hasContent && (processingCtx.Strategy == nil || !processingCtx.Strategy.SupportsSteerContent())
	structuredTurn := len(bytes.TrimSpace(payload.responseFormat)) > 0 || processingCtx.HasActiveResponseFormat()
	canSteer := func() bool {
		return o.isCurrentStore(processingCtx, msgStore, false) &&
			processingCtx.IsProcessing() &&
			o.getActiveRun(processingCtx) == run
	}

	attemptedSteer := false
	if policy == BusyPolicySteer && !structuredTurn && !unsupportedContent && canSteer() &&
		strategySupportsSteer(processingCtx.Strategy) {
		steerText := saved.text
		if hasContent {
			steerText = o.promptContext.BuildFullPrompt(
				ctx,
				saved.text,
				saved.imageURLs,
				saved.audioFilename,
				saved.attachmentFilenames,
				nil,
				processingCtx.ConversationID(),
			)
		}
		if canSteer() {
			if payload.admission != nil {
				if err := msgStore.UpdateRequestState(saved.messageID, "running", nil); err != nil {
					return APISendResult{}, err
				}
			}
			attemptedSteer = true
			if canSteer() {
				processingCtx.SetPendingSteerRestart(true)
				res, _ := processingCtx.Strategy.SteerAgent(ctx, steerText, false, payload.admission != nil)
				if res == provider.SteerOutcomeUnknown && payload.admission != nil {
					o.waitRetirement(processingCtx.ConversationID())
					if o.matchesReplyDelivery(processingCtx, payload.admission.delivery) {
						_ = msgStore.UpdateRequestState(saved.messageID, "outcome_unknown", nil)
					}
					processingCtx.SetPendingSteerRestart(false)
					return APISendResult{Accepted: false, MessageID: saved.messageID, Error: "REQUEST_OUTCOME_UNKNOWN"}, nil
				}
				if res == provider.SteerHandled {
					if payload.admission != nil {
						if err := o.settleHandledSteer(processingCtx, payload.admission.delivery, run); err != nil {
							processingCtx.SetPendingSteerRestart(false)
							return APISendResult{}, err
						}
					}
					processingCtx.SetPendingSteerRestart(false)
					return APISendResult{
						Accepted:       true,
						MessageID:      saved.messageID,
						ResolvedPolicy: "steer",
						Resolution:     "steered",
					}, nil
				}
			}
		}
	}

	if !o.isCurrentStore(processingCtx, msgStore, false) {
		return APISendResult{}, stores.ErrStoreGenerationChanged
	}

	resolvedPolicy := BusyPolicyQueue
	if attemptedSteer {
		resolvedPolicy = BusyPolicySteer
	}

	fallbackFlag := attemptedSteer
	if payload.admission != nil {
		fallbackFlag = attemptedSteer || payload.admission.delivery.queuedFallback
		// Appending an already queued receipt would rotate a partially recovered
		// queue on a second restart. Leave its durable position intact.
		var order *int
		if savedOrder := payload.admission.metadata.QueueOrder; savedOrder == nil || *savedOrder < 0 {
			next := o.nextQueueOrder(msgStore)
			order = &next
		}
		if err := msgStore.SaveQueuedRequest(saved.messageID, saved.text, string(resolvedPolicy), fallbackFlag, order); err != nil {
			return APISendResult{}, err
		}
		payload.admission.delivery.queuedFallback = fallbackFlag
	}

	if !o.isCurrentStore(processingCtx, msgStore, false) {
		return APISendResult{}, stores.ErrStoreGenerationChanged
	}

	turn := &QueuedAgentTurn{
		ID:                  uuid.NewString(),
		MessageID:           saved.messageID,
		ResponseFormat:      cloneRawMessage(payload.responseFormat),
		Identified:          payload.admission != nil,
		Text:                saved.text,
		DisplayText:         saved.text,
		ImageURLs:           cloneStringSlice(saved.imageURLs),
		AudioFilename:       saved.audioFilename,
		AttachmentFilenames: cloneStringSlice(saved.attachmentFilenames),
		Policy:              resolvedPolicy,
		CreatedAt:           isoNow(),
	}
	if payload.admission != nil {
		o.setQueuedReply(turn, &queuedReply{
			owner:     payload.admission.delivery,
			promoting: fallbackFlag,
		})
	}
	processingCtx.PushQueuedTurn(turn)
	o.emitQueueUpdate(processingCtx, "")

	out := APISendResult{
		Accepted:       true,
		MessageID:      saved.messageID,
		ResolvedPolicy: string(resolvedPolicy),
		Resolution:     "queued",
	}
	if policy == BusyPolicySteer {
		switch {
		case structuredTurn:
			out.FallbackReason = "structured_output_requires_new_turn"
		case unsupportedContent:
			out.FallbackReason = "steer_unsupported_content"
		case strategySupportsSteer(processingCtx.Strategy):
			out.FallbackReason = "steer_queued"
		default:
			out.FallbackReason = "steer_unsupported"
		}
	}
	return out, nil
}

func (o *Orchestrator) addUserMessageAndEmit(
	ctx *SessionContext,
	text string,
	images []string,
	audio string,
	audioFilenameFromClient string,
	attachmentFilenames []string,
	admission *apiAdmission,
) (preparedUserMessage, error) {
	bundle, err := o.sessionBundle(ctx)
	if err != nil {
		return preparedUserMessage{}, err
	}
	msgStore := bundle.MessageStore
	convID := ctx.ConversationID()

	check := func() error {
		if !o.isCurrentStore(ctx, msgStore, false) || (admission != nil && admission.delivery.store != msgStore) {
			return stores.ErrStoreGenerationChanged
		}
		return nil
	}
	if err := check(); err != nil {
		return preparedUserMessage{}, err
	}

	var imageURLs []string
	if admission != nil && admission.existing != nil {
		imageURLs = cloneStringSlice(admission.existing.ImageURLs)
	} else if len(images) > 0 && o.uploads != nil {
		imageURLs = make([]string, 0, len(images))
		for _, dataURL := range images {
			if err := check(); err != nil {
				return preparedUserMessage{}, err
			}
			savedImg, saveErr := o.uploads.SaveImage(dataURL, convID)
			if saveErr != nil {
				o.log.Warn("Failed to save one image, skipping")
				continue
			}
			imageURLs = append(imageURLs, savedImg)
		}
	}

	audioFilename := audioFilenameFromClient
	if audioFilename == "" && audio != "" && o.uploads != nil {
		if err := check(); err != nil {
			return preparedUserMessage{}, err
		}
		savedAudio, saveErr := o.uploads.SaveAudio(audio, convID)
		if saveErr != nil {
			o.log.Warn("Failed to save voice recording, skipping")
		} else {
			audioFilename = savedAudio
		}
	}

	if err := check(); err != nil {
		return preparedUserMessage{}, err
	}
	if admission != nil {
		if err := msgStore.AssertGeneration(admission.metadata.StoreGeneration); err != nil {
			return preparedUserMessage{}, err
		}
	}

	var userMsg types.StoredMessage
	if admission != nil && admission.existing != nil {
		userMsg = *admission.existing
	} else {
		var attachments []types.AttachmentMetadata
		if o.uploads != nil && (len(imageURLs) > 0 || len(attachmentFilenames) > 0) {
			attachments = make([]types.AttachmentMetadata, 0, len(imageURLs)+len(attachmentFilenames))
			for _, fn := range imageURLs {
				attachments = append(attachments, o.uploads.GetAttachmentMetadata(fn, convID, "image"))
			}
			for _, fn := range attachmentFilenames {
				attachments = append(attachments, o.uploads.GetAttachmentMetadata(fn, convID, "document"))
			}
		}
		addOpts := stores.AddMessageOptions{
			Role:                "user",
			Body:                text,
			ImageURLs:           imageURLs,
			AttachmentFilenames: attachmentFilenames,
			Attachments:         attachments,
		}
		if admission != nil {
			addOpts.Request = &stores.RequestAddition{
				ID:       admission.delivery.id,
				Metadata: admission.metadata,
			}
		}
		var addErr error
		userMsg, addErr = msgStore.Add(addOpts)
		if addErr != nil {
			return preparedUserMessage{}, addErr
		}
	}

	if admission != nil {
		admission.delivery.createdAt = userMsg.CreatedAt
	}

	var flushErr error
	if admission != nil && admission.existing == nil {
		flushErr = msgStore.FlushNewRequestAdmission(admission.delivery.generation, userMsg.ID)
	} else if admission != nil {
		flushErr = msgStore.FlushRequestAdmission(admission.delivery.generation)
	} else {
		flushErr = msgStore.Flush(true)
	}
	if flushErr == nil {
		flushErr = check()
	}
	if flushErr == nil && admission != nil {
		flushErr = msgStore.AssertGeneration(admission.metadata.StoreGeneration)
		if flushErr == nil {
			live, ok := msgStore.GetByID(userMsg.ID)
			if !ok || live.CreatedAt != userMsg.CreatedAt || live.ApiRequest == nil ||
				live.ApiRequest.StoreGeneration != admission.delivery.generation ||
				live.ApiRequest.Fingerprint != admission.delivery.fingerprint {
				flushErr = stores.ErrStoreGenerationChanged
			}
		}
	}
	if flushErr != nil {
		// The sender is told that the message was not saved, so it must not show up later without an answer.
		if admission == nil || admission.existing == nil {
			_, _ = msgStore.RemoveByID(userMsg.ID, false)
		}
		return preparedUserMessage{}, flushErr
	}

	syncMessages(o.fibeSync, msgStore, convID)

	pubMsg := types.ToPublicMessage(userMsg)
	o.sessions.BroadcastToConversation(convID, types.WSEventMessage, publicMessageToMap(pubMsg))
	if o.conversations != nil {
		o.conversations.Touch(convID)
	}

	return preparedUserMessage{
		messageID:           userMsg.ID,
		text:                userMsg.Body,
		imageURLs:           imageURLs,
		audioFilename:       audioFilename,
		attachmentFilenames: attachmentFilenames,
		createdAt:           userMsg.CreatedAt,
	}, nil
}

func (o *Orchestrator) runAgentResponse(
	turnCtx context.Context,
	sess *SessionContext,
	messageID string,
	text string,
	imageURLs []string,
	audioFilename string,
	attachmentFilenames []string,
	requestMessageID string,
	responseFormat json.RawMessage,
	owner *requestDelivery,
	replyEligible bool,
	run *activeRun,
	alreadyMarkedRunning bool,
) error {
	release := o.retainProviderTransport()
	defer release()
	if turnCtx == nil {
		turnCtx = context.Background()
	}
	convID := sess.ConversationID()
	o.waitRetirement(convID)

	bundle := o.conversations.Get(convID)
	if bundle == nil || !o.isCurrentStore(sess, bundle.MessageStore, false) {
		o.clearActiveRun(sess, run)
		sess.SetProcessing(false, nil)
		return nil
	}

	requestStore := bundle.MessageStore
	activityStore := bundle.ActivityStore
	primary := owner
	if primary == nil && requestMessageID != "" {
		primary = o.requestDeliveryFromStore(sess, requestMessageID, requestStore)
	}

	if run == nil {
		run = &activeRun{}
	}
	o.setActiveRun(sess, run)

	isCurrent := func() bool {
		if !o.isCurrentStore(sess, requestStore, true) {
			return false
		}
		if primary == nil {
			return true
		}
		if primary.store != requestStore {
			return false
		}
		msg, ok := requestStore.GetByID(primary.id)
		if !ok || msg.ApiRequest == nil {
			return false
		}
		if msg.ApiRequest.StoreGeneration != primary.generation ||
			msg.ApiRequest.Fingerprint != primary.fingerprint ||
			(primary.createdAt != "" && msg.CreatedAt != primary.createdAt) {
			return false
		}
		return requestStore.MatchesGeneration(primary.generation)
	}

	replyFiles := NewReplyFiles(
		o.uploads,
		convID,
		func() string {
			if sess.Strategy == nil {
				return ""
			}
			return sess.Strategy.GetWorkingDir()
		},
		isCurrent,
	)

	var streamEnd map[string]any
	var model string // Pin the invocation model through settlement and interruption.
	finishDeps := func() FinishAgentStreamDeps {
		var replyOwner *requestDelivery
		if replyEligible {
			replyOwner = primary
		}
		deps := o.finishStreamDeps(sess, bundle, replyOwner)
		deps.Model = model
		deps.Attachments = replyFiles.Files()
		origSend := deps.Send
		deps.Send = func(eventType string, data map[string]any) {
			if eventType == types.WSEventStreamEnd {
				if data == nil {
					data = map[string]any{}
				}
				streamEnd = data
				return
			}
			if isCurrent() {
				origSend(eventType, data)
			}
		}
		return deps
	}

	// Failure here leaves a recoverable pending turn and prevents every provider effect.
	if requestMessageID != "" && requestStore != nil && !alreadyMarkedRunning {
		curReceipt, ok := requestStore.GetRequestReceipt(requestMessageID)
		if primary == nil || !ok || curReceipt.State != "pending" || !isCurrent() ||
			!requestStore.CanAcceptDelivery(primary.generation) {
			o.clearActiveRun(sess, run)
			sess.SetProcessing(false, nil)
			if primary != nil {
				o.clearAcceptedRequest(primary.key())
			}
			return stores.ErrStoreGenerationChanged
		}
		if err := requestStore.UpdateRequestState(requestMessageID, "running", nil); err != nil {
			o.clearActiveRun(sess, run)
			sess.SetProcessing(false, nil)
			o.clearAcceptedRequest(primary.key())
			return err
		}
		o.clearAcceptedRequest(primary.key())
	}

	hasResponseFormat := len(bytes.TrimSpace(responseFormat)) > 0
	// Every client of the conversation saw the turn start, so all of them hear how it ended.
	sendRunError := func(data map[string]any) {
		o.sessions.BroadcastToConversation(convID, types.WSEventError, data)
	}

	var usageGen int64
	if o.providerUsage != nil {
		usageGen = o.providerUsage.GetGeneration()
	}

	requestState := "completed"
	var replyMessage *types.StoredMessage
	interrupted := false
	accumulated := ""

	settleRun := func() {
		o.waitRetirement(convID)
		settledRequests := o.finishActiveRun(sess, run, requestState)
		if primary != nil {
			settledRequests = appendUniqueDelivery(settledRequests, primary)
		}
		if !isCurrent() {
			sess.SetProcessing(false, nil)
			return
		}

		settleErr := func() error {
			for _, delivery := range settledRequests {
				o.waitRetirement(convID)
				if !isCurrent() {
					return nil
				}
				if !o.matchesReplyDelivery(sess, delivery) {
					return stores.ErrStoreGenerationChanged
				}
				var proof *stores.ReplyProof
				if replyMessage != nil && delivery == primary && replyEligible {
					d := delivery
					proof = &stores.ReplyProof{
						ReplyMessageID: replyMessage.ID,
						IsCurrent:      func() bool { return o.matchesReplyDelivery(sess, d) },
					}
				}
				if err := delivery.store.UpdateRequestState(delivery.id, requestState, proof); err != nil {
					return err
				}
			}

			o.waitRetirement(convID)
			if !isCurrent() {
				return nil
			}
			if replyMessage != nil && len(settledRequests) == 0 {
				if err := requestStore.FlushCompletedTurn(); err != nil {
					return err
				}
			}
			if err := requestStore.Flush(true); err != nil {
				return err
			}

			o.waitRetirement(convID)
			if isCurrent() {
				o.conversations.ClearTurnMarker(convID)
				if o.fibeSync != nil {
					outcomeKind := fibesync.MobileEventIdle
					if interrupted {
						outcomeKind = fibesync.MobileEventStopped
					} else if requestState == "failed" {
						outcomeKind = fibesync.MobileEventFailed
					} else if replyMessage != nil {
						outcomeKind = fibesync.MobileEventReplyReady
					}
					replyID := ""
					if replyMessage != nil {
						replyID = replyMessage.ID
					}
					o.fibeSync.NotifyMobile(outcomeKind, convID, replyID)
				}
				if streamEnd != nil {
					o.sessions.BroadcastToConversation(convID, types.WSEventStreamEnd, streamEnd)
				}
			}
			return nil
		}()

		if !isCurrent() {
			sess.SetProcessing(false, nil)
			return
		}

		if settleErr != nil {
			const persistErrMsg = "Caller request execution receipt could not be persisted"
			sess.SetLastError(persistErrMsg)
			o.log.Warn(fmt.Sprintf("%s: %v", persistErrMsg, settleErr))
			if isCurrent() {
				sendRunError(map[string]any{"message": persistErrMsg})
			}
		}

		if isCurrent() {
			o.flushStores(sess)
		}
		sess.FinishStreamState(isoNow())
		o.sessions.Broadcast(types.WSEventSessionsUpdated, map[string]any{
			"count":         o.sessions.Size(),
			"anyProcessing": o.IsProcessing(),
		})
		o.sessions.DestroyIfDetachedAndIdle(sess.SessionID)
	}

	const syntheticStepID = "generating-response"
	syntheticStep := provider.ThinkingStep{
		ID:        syntheticStepID,
		Title:     "Generating response",
		Status:    "processing",
		Timestamp: time.Now(),
	}

	sess.SetLastError("")
	sess.SetActiveResponseFormat(responseFormat)

	defer func() {
		if replyMessage == nil {
			replyFiles.Discard()
		}
		settleRun()
	}()

	runErr := func() error {
		o.waitRetirement(convID)
		if !isCurrent() {
			return nil
		}

		o.conversations.MarkTurnStarted(convID, requestMessageID)

		compiled, err := types.CompileResponseFormat(responseFormat)
		if err != nil {
			return err
		}
		if err := types.AssertStructuredOutputSupport(
			sess.Strategy != nil && sess.Strategy.SupportsStructuredOutput(),
			compiled,
		); err != nil {
			return err
		}

		var structuredMu sync.Mutex
		var structuredOutput any

		baseSystemPrompt := ""
		if o.config != nil && o.config.GetSystemPrompt() != "" {
			baseSystemPrompt = o.config.GetSystemPrompt()
		} else if cached, ok := sess.CachedSystemPromptFromFile(); ok {
			baseSystemPrompt = cached
		} else {
			o.sysPromptMu.RLock()
			if o.hasSharedSystemPrompt {
				baseSystemPrompt = o.sharedSystemPromptFromFile
			}
			o.sysPromptMu.RUnlock()
		}
		interactiveBrowser := o.localMCP != nil && o.localMCP.Browser != nil && convID != conversation.InboxConversationID && o.sessions.HasConnectedListener(convID)
		if interactiveBrowser {
			baseSystemPrompt += "\n\n" + browser.Skill
		}
		systemPrompt := BuildSystemPrompt(baseSystemPrompt)

		var historyMessages []HistoryMessage
		if sess.Strategy == nil || !sess.Strategy.HasNativeSessionSupport() {
			// A queued message was saved before the reply to the turn it waited for, so it is not always the last one.
			for _, m := range requestStore.All() {
				if m.ID != messageID {
					historyMessages = append(historyMessages, HistoryMessage{Role: m.Role, Body: m.Body})
				}
			}
		}

		routedText := o.promptContext.InjectModeHint(text, o.GetAgentMode())
		fullPrompt := o.promptContext.BuildFullPrompt(
			turnCtx,
			routedText,
			imageURLs,
			audioFilename,
			attachmentFilenames,
			historyMessages,
			convID,
		)

		o.waitRetirement(convID)
		if !isCurrent() {
			return nil
		}

		model = o.EffectiveModel()
		effort := o.EffectiveEffort()
		allForPrev := requestStore.All()
		var previousAssistantMessages []string
		for _, m := range allForPrev {
			if m.Role == "assistant" {
				previousAssistantMessages = append(previousAssistantMessages, m.Body)
			}
		}

		streamStartedAt := isoNow()
		sess.BeginStreamState(streamStartedAt)

		o.sessions.BroadcastToConversation(convID, types.WSEventStreamStart, map[string]any{
			"model":     model,
			"startedAt": streamStartedAt,
		})
		if o.fibeSync != nil {
			o.fibeSync.NotifyMobile(fibesync.MobileEventWorking, convID, "")
		}

		streamStartEntry := types.StoredStoryEntry{
			ID:        uuid.NewString(),
			Type:      "stream_start",
			Message:   "Response started",
			Timestamp: streamStartedAt,
		}
		if model != "" {
			streamStartEntry.Details = "Model: " + model
		}
		currentActivity := activityStore.CreateWithEntry(streamStartEntry)
		sess.SetCurrentActivityID(currentActivity.ID)

		o.sessions.BroadcastToConversation(convID, types.WSEventActivityAppended, map[string]any{
			"entry": currentActivity,
		})
		o.sessions.BroadcastToConversation(convID, types.WSEventThinkingStep, map[string]any{
			"id":        syntheticStep.ID,
			"title":     syntheticStep.Title,
			"status":    syntheticStep.Status,
			"timestamp": syntheticStep.Timestamp.UTC().Format("2006-01-02T15:04:05.000Z"),
		})

		bcastConv := func(eventType string, data map[string]any) {
			if isCurrent() {
				o.sessions.BroadcastToConversation(convID, eventType, data)
			}
		}

		callbacks := CreateStreamingCallbacks(StreamingCallbacksDeps{
			Send:          bcastConv,
			ActivityStore: activityStore,
			GetCurrentActivityID: func() string {
				if isCurrent() && !o.conversations.IsRetiring(convID) {
					return sess.CurrentActivityID()
				}
				return ""
			},
			GetReasoningText:    sess.ReasoningTextAccumulated,
			AppendReasoningText: sess.AppendReasoningText,
			ClearReasoningText:  sess.ClearReasoningText,
			SetLastStreamUsage:  sess.SetLastStreamUsage,
		})
		if o.providerUsage != nil {
			callbacks.OnProviderUsage = func(snap types.ProviderUsageSnapshot) {
				o.providerUsage.RecordPassiveUpdate(snap, usageGen)
			}
		}
		if compiled != nil {
			callbacks.OnStructuredOutput = func(val any) {
				structuredMu.Lock()
				structuredOutput = val
				structuredMu.Unlock()
			}
		}

		promptCtx, promptCancel := context.WithCancel(turnCtx)
		defer promptCancel()

		if o.localMCP != nil {
			callbacks.AskQuestions = func(qCtx context.Context, questions []types.FormQuestion) ([][]string, error) {
				if !isCurrent() || len(questions) == 0 {
					return nil, nil
				}
				mergedCtx, cancel := mergeCancelContexts(qCtx, promptCtx)
				defer cancel()
				return o.localMCP.AskProviderQuestions(mergedCtx, convID, questions)
			}
		}

		// Pre-turn file checkpoint; failures must never abort or retry a provider turn.
		var finishCheckpoint func(context.Context)
		if o.checkpoints != nil {
			o.setCheckpointCancel(sess, promptCancel)
			finishCheckpoint = o.checkpoints.BeforeTurn(promptCtx, convID)
			o.clearCheckpointCancel(sess)
			if promptCtx.Err() != nil {
				return provider.ErrInterrupted
			}
		}

		var unbindFiles func()
		if o.localMCP != nil {
			unbindFiles, _ = o.localMCP.BindAttachments(convID, func(aCtx context.Context, filePath, caption string) (any, error) {
				return replyFiles.Attach(aCtx, filePath, caption)
			})
		}

		modeTriggerStream := types.NewReplyModeStream(func(mode string) {
			o.SetAgentMode(mode)
		})
		emitVisibleChunk := func(chunk string) {
			if chunk == "" || !isCurrent() {
				return
			}
			accumulated += chunk
			o.sessions.PublishStreamChunk(sess, convID, chunk)
		}

		var execErr error
		func() {
			if interactiveBrowser {
				endBrowserTurn := o.localMCP.Browser.BeginTurn(convID)
				defer endBrowserTurn()
			}
			defer func() {
				if unbindFiles != nil {
					unbindFiles()
				}
				replyFiles.Close()
				promptCancel()
				if isCurrent() && finishCheckpoint != nil {
					finishCheckpoint(context.Background())
				}
			}()

			if !isCurrent() {
				return
			}
			if requestMessageID != "" {
				if err := requestStore.AssertRequestGeneration(requestMessageID); err != nil {
					execErr = err
					return
				}
			}

			runtimeOpts := &provider.RuntimeOptions{
				Effort:                    effort,
				PreviousAssistantMessages: previousAssistantMessages,
			}
			if compiled != nil {
				rf := compiled.Format
				runtimeOpts.ResponseFormat = &rf
			}

			execErr = sess.Strategy.ExecutePromptStreaming(
				turnCtx,
				fullPrompt,
				model,
				func(chunk string) {
					if compiled != nil || !isCurrent() {
						return
					}
					emitVisibleChunk(modeTriggerStream.Push(chunk))
				},
				callbacks,
				systemPrompt,
				runtimeOpts,
			)
		}()
		if execErr != nil {
			if compiled == nil && provider.IsInterrupted(execErr) && isCurrent() {
				emitVisibleChunk(modeTriggerStream.Flush())
			}
			return execErr
		}

		o.waitRetirement(convID)
		if !isCurrent() {
			return nil
		}
		sess.SetPendingSteerRestart(false)

		var finalStructured any
		if compiled != nil {
			structuredMu.Lock()
			val := structuredOutput
			structuredMu.Unlock()

			if err := compiled.Validate(val); err != nil {
				return err
			}
			val = types.WithoutAnnouncedMode(val)
			// A custom schema can constrain the exact text. Validate the
			// normalized object before any chunk, event or receipt publishes it.
			if err := compiled.Validate(val); err != nil {
				return err
			}
			finalStructured = val
			encoded, mErr := marshalCompactNoEscape(val)
			if mErr != nil {
				return mErr
			}
			emitVisibleChunk(string(encoded))
			bcastConv(types.WSEventStructuredOutput, map[string]any{"output": val})
		} else {
			emitVisibleChunk(modeTriggerStream.Flush())
		}

		savedMsg := FinishAgentStream(
			finishDeps(),
			accumulated,
			syntheticStepID,
			syntheticStep,
			sess.LastStreamUsage(),
			finalStructured,
		)
		replyMessage = &savedMsg
		return nil
	}()

	if runErr != nil {
		requestState = "failed"
		o.waitRetirement(convID)
		if !isCurrent() {
			return nil
		}
		raw := runErr.Error()
		if o.providerUsage != nil {
			o.providerUsage.RecordQuotaFailure(raw, usageGen)
		}

		if provider.IsInterrupted(runErr) {
			interrupted = true
			if strings.TrimSpace(accumulated) != "" {
				savedMsg := FinishAgentStream(
					finishDeps(),
					accumulated,
					syntheticStepID,
					syntheticStep,
					sess.LastStreamUsage(),
					nil,
				)
				replyMessage = &savedMsg
			} else if sess.PendingSteerRestart() {
				o.sessions.BroadcastToConversation(convID, types.WSEventThinkingStep, map[string]any{
					"id":        syntheticStep.ID,
					"title":     syntheticStep.Title,
					"status":    "complete",
					"details":   "Restarting with operator steering.",
					"timestamp": isoNow(),
				})
				if sess.ReasoningTextAccumulated() != "" {
					o.sessions.BroadcastToConversation(convID, types.WSEventReasoningEnd, map[string]any{})
					sess.ClearReasoningText()
				}
				sess.SetCurrentActivityID("")
				sess.SetLastStreamUsage(nil)
				sess.SetPendingSteerRestart(false)
			} else {
				o.sessions.BroadcastToConversation(convID, types.WSEventThinkingStep, map[string]any{
					"id":        syntheticStep.ID,
					"title":     syntheticStep.Title,
					"status":    "complete",
					"details":   "Interrupted before producing output.",
					"timestamp": isoNow(),
				})
				if sess.ReasoningTextAccumulated() != "" {
					o.sessions.BroadcastToConversation(convID, types.WSEventReasoningEnd, map[string]any{})
					sess.ClearReasoningText()
				}
				sess.SetCurrentActivityID("")
				sess.SetLastStreamUsage(nil)
				errData := map[string]any{
					"message": "Interrupted before producing output.",
				}
				if hasResponseFormat {
					errData["code"] = types.ErrCodeStructuredOutputInterrupted
				}
				sendRunError(errData)
			}
		} else {
			message := raw
			if len([]rune(raw)) > 500 {
				message = strings.TrimSpace(sliceRunes(raw, 500)) + "..."
			}
			sess.SetLastError(message)
			if types.IsProviderAuthFailureMessage(message) {
				o.SetAuthenticated(false)
			}
			o.sessions.BroadcastToConversation(convID, types.WSEventThinkingStep, map[string]any{
				"id":        syntheticStep.ID,
				"title":     syntheticStep.Title,
				"status":    "complete",
				"details":   message,
				"timestamp": isoNow(),
			})
			o.persistAgentErrorActivity(sess, message)
			if sess.ReasoningTextAccumulated() != "" {
				o.sessions.BroadcastToConversation(convID, types.WSEventReasoningEnd, map[string]any{})
				sess.ClearReasoningText()
			}
			sess.SetCurrentActivityID("")
			sess.SetLastStreamUsage(nil)

			errData := map[string]any{"message": message}
			var soErr *types.StructuredOutputError
			if errors.As(runErr, &soErr) {
				errData["code"] = soErr.Code
			} else if hasResponseFormat {
				errData["code"] = types.ErrCodeStructuredOutputFailed
			}
			sendRunError(errData)
		}
	}
	return nil
}

func (o *Orchestrator) persistAgentErrorActivity(sess *SessionContext, message string) {
	bundle, err := o.sessionBundle(sess)
	if err != nil {
		return
	}
	activityID := sess.CurrentActivityID()
	if activityID == "" {
		return
	}
	bundle.ActivityStore.AppendEntry(activityID, types.StoredStoryEntry{
		ID:        uuid.NewString(),
		Type:      "error",
		Message:   "Provider turn failed",
		Timestamp: isoNow(),
		Details:   message,
	})
	if entry, ok := bundle.ActivityStore.GetByID(activityID); ok && entry != nil {
		o.sessions.BroadcastToConversation(sess.ConversationID(), types.WSEventActivityUpdated, map[string]any{
			"entry": *entry,
		})
	}
	syncActivity(o.fibeSync, bundle.ActivityStore, sess.ConversationID())
}

func (o *Orchestrator) emitQueueUpdate(sess *SessionContext, removedMessageID string) {
	convID := sess.ConversationID()
	live := o.sessions.LiveConversationState(convID)
	if !live.IsProcessing && o.fibeSync != nil {
		kind := fibesync.MobileEventIdle
		if live.QueuedTurns > 0 {
			kind = fibesync.MobileEventQueued
		}
		o.fibeSync.NotifyMobile(kind, convID, "")
	}
	data := map[string]any{
		"queue":       live.Queue,
		"queuedTurns": live.QueuedTurns,
	}
	if removedMessageID != "" {
		data["removedMessageId"] = removedMessageID
	}
	o.sessions.BroadcastToConversation(convID, types.WSEventQueueUpdated, data)
}

func (o *Orchestrator) scheduleQueueDrain(sess *SessionContext) {
	if o.closing.Load() || sess.IsProcessing() || sess.IsDestroyed() || sess.QueuedTurnsCount() == 0 {
		return
	}
	o.bgWG.Add(1)
	go func() {
		defer o.bgWG.Done()
		o.drainQueuedTurns(sess)
	}()
}

func (o *Orchestrator) drainQueuedTurns(sess *SessionContext) {
	for {
		if sess.IsDestroyed() {
			return
		}
		convID := sess.ConversationID()
		if ch := o.conversations.WaitForRetirement(convID); ch != nil {
			<-ch
			continue
		}

		o.reserveMu.Lock()
		if o.closing.Load() || sess.IsProcessing() || sess.IsDestroyed() || sess.QueuedTurnsCount() == 0 {
			o.reserveMu.Unlock()
			return
		}
		next := sess.PeekQueuedTurn()
		if next == nil || o.isQueueTurnLocked(next) || o.sessions.IsConversationProcessing(convID, sess.SessionID) {
			o.reserveMu.Unlock()
			return
		}

		bundle, err := o.sessionBundle(sess)
		if err != nil {
			o.reserveMu.Unlock()
			return
		}
		msgStore := bundle.MessageStore
		reqReceipt, hasReq := msgStore.GetRequestReceipt(next.MessageID)
		var reply *queuedReply
		if next.Identified || hasReq {
			reply = o.popQueuedReply(next)
		}
		// Before the entry leaves the queue, so the conversation is never free in between.
		run := o.beginTurnLocked(sess, next.ResponseFormat)
		sess.ShiftQueuedTurn()

		if (next.Identified || hasReq) &&
			(reply == nil || !hasReq || reqReceipt.State != "pending" || !o.matchesReplyDelivery(sess, reply.owner)) {
			o.clearActiveRun(sess, run)
			sess.SetProcessing(false, nil)
			o.reserveMu.Unlock()
			o.emitQueueUpdate(sess, "")
			continue
		}

		o.reserveMu.Unlock()

		o.emitQueueUpdate(sess, "")
		o.sessions.Broadcast(types.WSEventSessionsUpdated, map[string]any{
			"count":         o.sessions.Size(),
			"anyProcessing": true,
		})

		reqID := ""
		var owner *requestDelivery
		replyEligible := true
		if hasReq {
			reqID = next.MessageID
		}
		if reply != nil {
			owner = reply.owner
			replyEligible = !reply.promoting
		}

		if runErr := o.runAgentResponse(
			context.Background(),
			sess,
			next.MessageID,
			next.Text,
			next.ImageURLs,
			next.AudioFilename,
			next.AttachmentFilenames,
			reqID,
			next.ResponseFormat,
			owner,
			replyEligible,
			run,
			false,
		); runErr != nil {
			o.log.Warn(fmt.Sprintf("Could not dispatch queued turn %s: %v", next.ID, runErr))
		}
	}
}

// --- Story, Model, Effort, Reset ---

func (o *Orchestrator) handleSubmitStory(sess *SessionContext, activityID string, story []types.StoredStoryEntry) error {
	bundle, err := o.sessionBundle(sess)
	if err != nil {
		return err
	}
	msgStore := bundle.MessageStore
	actStore := bundle.ActivityStore
	convID := sess.ConversationID()

	actID := sess.CurrentActivityID()
	if activityID != "" && actID != "" && activityID != actID {
		// A later turn is already running; its activity is not this story's.
		o.log.Debug("Ignoring submit_story for an earlier turn.")
		return nil
	}

	if actID != "" {
		entry, ok := actStore.GetByID(actID)
		var backendStory []types.StoredStoryEntry
		if ok && entry != nil {
			backendStory = entry.Story
		}
		useClientStory := len(story) > len(backendStory)
		storyToUse := backendStory
		if useClientStory {
			storyToUse = story
			if ok && entry != nil {
				actStore.ReplaceStory(actID, story)
			}
		}
		if err := msgStore.FinalizeLastAssistant(storyToUse, actID); err != nil {
			return err
		}
		if finalEntry, ok := actStore.GetByID(actID); ok && finalEntry != nil {
			o.sessions.BroadcastToConversation(convID, types.WSEventActivityUpdated, map[string]any{
				"entry": *finalEntry,
			})
		}
		sess.ClearCurrentActivityID(actID)
	} else {
		o.log.Debug("Received submit_story but currentActivityId is null (possible duplicate from another tab).")
		allMsgs := msgStore.All()
		if len(allMsgs) > 0 {
			lastMsg := allMsgs[len(allMsgs)-1]
			if lastMsg.Role == "assistant" && len(story) > len(lastMsg.Story) &&
				(activityID == "" || activityID == lastMsg.ActivityID) {
				if err := msgStore.FinalizeLastAssistant(story, lastMsg.ActivityID); err != nil {
					return err
				}
				if lastMsg.ActivityID != "" {
					actStore.ReplaceStory(lastMsg.ActivityID, story)
				}
			}
		}
	}

	o.syncConversation(convID, msgStore, actStore)
	_ = msgStore.Flush(false)
	_ = actStore.Flush()
	return nil
}

func (o *Orchestrator) syncConversation(conversationID string, messages *stores.MessageStore, activities *stores.ActivityStore) {
	syncMessages(o.fibeSync, messages, conversationID)
	syncActivity(o.fibeSync, activities, conversationID)
}

// syncMessages copies the messages of a conversation to FIBE. A retired store gives nothing: FIBE would create the
// deleted conversation again.
func syncMessages(target *fibesync.FibeSyncService, store *stores.MessageStore, conversationID string) {
	if target == nil {
		return
	}
	target.SyncMessages(func() string {
		b, _ := marshalCompactNoEscape(store.All())
		if store.Retired() {
			return ""
		}
		return string(b)
	}, conversationID)
}

// syncActivity is syncMessages for the activity log.
func syncActivity(target *fibesync.FibeSyncService, store *stores.ActivityStore, conversationID string) {
	if target == nil {
		return
	}
	target.SyncActivity(func() string {
		b, _ := marshalCompactNoEscape(store.All())
		if store.Retired() {
			return ""
		}
		return string(b)
	}, conversationID)
}

func (o *Orchestrator) handleSetModel(model string) error {
	o.preferenceMu.Lock()
	defer o.preferenceMu.Unlock()
	var err error
	value := strings.TrimSpace(model)
	if store := o.modelStore(); store != nil {
		value = store.Set(model)
		err = store.Flush()
	}
	o.sessions.Broadcast(types.WSEventModelUpdated, map[string]any{"model": value})
	o.reportPreferenceWrite("Model", err)
	return nil
}

func (o *Orchestrator) handleSetEffort(effort string) error {
	o.preferenceMu.Lock()
	defer o.preferenceMu.Unlock()
	var err error
	value := types.ResolveEffort(effort)
	if store := o.effortStore(); store != nil {
		value = store.Set(effort)
		err = store.Flush()
	}
	o.sessions.Broadcast(types.WSEventEffortUpdated, map[string]any{"effort": value})
	o.reportPreferenceWrite("Effort", err)
	return nil
}

func (o *Orchestrator) handleResetConversationWS(sess *SessionContext) error {
	_, err := o.ResetConversation(context.Background(), sess.ConversationID())
	if errors.Is(err, ErrResetWhileProcessing) {
		sess.Send(types.WSEventError, map[string]any{
			"message": ErrResetWhileProcessing.Error(),
		})
		return nil
	}
	if err != nil {
		sess.Send(types.WSEventError, map[string]any{
			"message": "The conversation was not reset. Try again.",
		})
	}
	return err
}

// ResetConversation stops the conversation runtime, forgets the provider's session, clears checkpoints, archives and
// resets message & activity stores, flushes stores, and broadcasts conversation_reset.
// Refuses while any session is processing or this conversation has messages in or on the way to its queue.
func (o *Orchestrator) ResetConversation(_ context.Context, conversationID string) (string, error) {
	if conversationID == "" {
		conversationID = conversation.DefaultConversationID
	}
	if !o.sessions.TryAddSessionAction(conversationID) {
		return "", ErrResetWhileProcessing
	}
	defer o.sessions.DeleteSessionAction(conversationID)
	for _, s := range o.sessions.All() {
		// Between two turns only the queue shows that the next one is about to start.
		if s.IsProcessing() || (s.ConversationID() == conversationID && s.IsReserved()) {
			return "", ErrResetWhileProcessing
		}
	}

	bundle := o.conversations.Get(conversationID)
	if bundle == nil {
		return "", ErrConversationNotFound
	}

	if o.localMCP != nil && o.localMCP.Browser != nil {
		o.localMCP.Browser.ForgetConversation(conversationID)
	}
	o.sessions.StopConversationRuntime(conversationID)
	if err := o.clearProviderSession(conversationID); err != nil {
		return "", fmt.Errorf("clear the provider session: %w", err)
	}
	resetAt := isoNow()
	if o.checkpoints != nil {
		o.checkpoints.Clear(conversationID)
	}
	if err := bundle.MessageStore.Reset(); err != nil {
		return "", err
	}
	bundle.ActivityStore.Clear()
	o.flushBundleStores(bundle)

	o.log.Log(fmt.Sprintf("Conversation reset at %s (conversation: %s)", resetAt, conversationID))
	o.sessions.BroadcastToConversation(conversationID, types.WSEventConversationReset, map[string]any{
		"resetAt": resetAt,
	})
	return resetAt, nil
}

// clearProviderSession covers every open session, because each one keeps its own unsent steer text.
func (o *Orchestrator) clearProviderSession(conversationID string) error {
	open := o.sessions.SessionsForConversation(conversationID)
	if len(open) == 0 {
		strategy, err := o.sessions.StrategyFor(conversationID)
		if err != nil {
			return err
		}
		return strategy.ClearSession()
	}
	for _, s := range open {
		if s.Strategy == nil {
			continue
		}
		if err := s.Strategy.ClearSession(); err != nil {
			return err
		}
	}
	return nil
}

// --- Helpers & Concurrency Primitives ---

func (o *Orchestrator) requireBundle(id string) (*conversation.ConversationBundle, error) {
	if o.conversations == nil {
		return nil, ErrConversationNotFound
	}
	if id == conversation.DefaultConversationID || id == conversation.InboxConversationID {
		b, err := o.conversations.GetOrCreate(id)
		if err != nil || b == nil {
			return nil, ErrConversationNotFound
		}
		return b, nil
	}
	b := o.conversations.Get(id)
	if b == nil {
		return nil, ErrConversationNotFound
	}
	return b, nil
}

func (o *Orchestrator) sessionBundle(ctx *SessionContext) (*conversation.ConversationBundle, error) {
	if ctx == nil || ctx.IsDestroyed() || o.conversations == nil {
		return nil, stores.ErrStoreGenerationChanged
	}
	b := o.conversations.Get(ctx.ConversationID())
	if b == nil {
		return nil, stores.ErrStoreGenerationChanged
	}
	return b, nil
}

func (o *Orchestrator) isCurrentStore(ctx *SessionContext, store *stores.MessageStore, allowRetiring bool) bool {
	if ctx == nil || ctx.IsDestroyed() || o.conversations == nil {
		return false
	}
	convID := ctx.ConversationID()
	if !allowRetiring && o.conversations.IsRetiring(convID) {
		return false
	}
	b := o.conversations.Get(convID)
	return b != nil && b.MessageStore == store
}

func (o *Orchestrator) matchesReplyDelivery(ctx *SessionContext, d *requestDelivery) bool {
	if ctx == nil || d == nil || ctx.ConversationID() != d.conversationID || !o.isCurrentStore(ctx, d.store, false) {
		return false
	}
	msg, ok := d.store.GetByID(d.id)
	if !ok || msg.ApiRequest == nil {
		return false
	}
	if msg.ApiRequest.StoreGeneration != d.generation ||
		msg.ApiRequest.Fingerprint != d.fingerprint ||
		(d.createdAt != "" && msg.CreatedAt != d.createdAt) {
		return false
	}
	return d.store.MatchesReplyScope(d.generation)
}

func (o *Orchestrator) finishStreamDeps(
	ctx *SessionContext,
	bundle *conversation.ConversationBundle,
	owner *requestDelivery,
) FinishAgentStreamDeps {
	convID := ctx.ConversationID()
	replyReqID := ""
	if owner != nil && owner.store == bundle.MessageStore && o.matchesReplyDelivery(ctx, owner) {
		replyReqID = owner.id
	}
	return FinishAgentStreamDeps{
		MessageStore:  bundle.MessageStore,
		ActivityStore: bundle.ActivityStore,
		FibeSync:      o.fibeSync,
		Send: func(eventType string, data map[string]any) {
			o.sessions.BroadcastToConversation(convID, eventType, data)
		},
		GetCurrentActivityID: ctx.CurrentActivityID,
		ClearLastStreamUsage: func() { ctx.SetLastStreamUsage(nil) },
		ClearReasoningText:   ctx.ClearReasoningText,
		ConversationID:       convID,
		ReplyRequestID:       replyReqID,
	}
}

func (o *Orchestrator) flushStores(sess *SessionContext) {
	if sess != nil {
		if b, err := o.sessionBundle(sess); err == nil {
			o.flushBundleStores(b)
		}
		return
	}
	if o.conversations != nil {
		if b, err := o.conversations.GetOrCreate(conversation.DefaultConversationID); err == nil && b != nil {
			o.flushBundleStores(b)
		}
	}
}

func (o *Orchestrator) flushBundleStores(bundle *conversation.ConversationBundle) {
	if bundle == nil {
		return
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_ = bundle.MessageStore.Flush(false)
	}()
	go func() {
		defer wg.Done()
		_ = bundle.ActivityStore.Flush()
	}()
	if store := o.modelStore(); store != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = store.Flush()
		}()
	}
	if store := o.effortStore(); store != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = store.Flush()
		}()
	}
	wg.Wait()
}

func (o *Orchestrator) waitRetirement(conversationID string) {
	if o.conversations == nil {
		return
	}
	if ch := o.conversations.WaitForRetirement(conversationID); ch != nil {
		<-ch
	}
}

func (o *Orchestrator) processingSessions() []*SessionContext {
	all := o.sessions.All()
	var out []*SessionContext
	for _, s := range all {
		if s.IsProcessing() {
			out = append(out, s)
		}
	}
	return out
}

func (o *Orchestrator) resolveControlTarget(conversationID string, action AgentControlAction) (*SessionContext, AgentControlResult) {
	targetConvID := strings.TrimSpace(conversationID)
	if targetConvID != "" {
		var sess *SessionContext
		if action == ControlActionInterrupt {
			sess = o.sessions.ProcessingForConversation(targetConvID)
		} else {
			sess = o.sessions.ReservedForConversation(targetConvID)
		}
		if sess != nil {
			return sess, AgentControlResult{}
		}
		if o.conversations == nil || o.conversations.Get(targetConvID) == nil {
			return nil, AgentControlResult{
				Accepted:       false,
				Action:         action,
				ConversationID: targetConvID,
				Error:          "Conversation not found",
				Reason:         "Conversation not found",
			}
		}
		return nil, AgentControlResult{
			Accepted:       false,
			Action:         action,
			ConversationID: targetConvID,
			Error:          types.ErrorCodeAgentBusy,
			Reason:         fmt.Sprintf("No active agent run for conversation %s.", targetConvID),
		}
	}

	active := o.processingSessions()
	if len(active) == 1 {
		id := active[0].ConversationID()
		// During deletion the session can outlive its store. Never redirect
		// that message into the Inbox or attempt a write on the retired store.
		if o.conversations == nil || o.conversations.Get(id) == nil || o.conversations.IsRetiring(id) {
			return nil, AgentControlResult{
				Action:         action,
				ConversationID: id,
				Error:          "Conversation not found",
				Reason:         "Conversation not found",
			}
		}
		return active[0], AgentControlResult{}
	}
	reason := "Multiple active agent runs; provide conversationId."
	if len(active) == 0 {
		reason = "No active agent run."
	}
	return nil, AgentControlResult{
		Accepted: false,
		Action:   action,
		Error:    types.ErrorCodeAgentBusy,
		Reason:   reason,
	}
}

func controlFailureForSendMessage(res AgentControlResult) APISendResult {
	errStr := res.Error
	if errStr == "" {
		errStr = types.ErrorCodeAgentBusy
	}
	reason := res.Reason
	if reason == "" {
		reason = errStr
	}
	return APISendResult{
		Accepted:       false,
		Error:          errStr,
		Reason:         reason,
		ConversationID: res.ConversationID,
	}
}

func (o *Orchestrator) requestDeliveryFromStore(sess *SessionContext, id string, store *stores.MessageStore) *requestDelivery {
	msg, ok := store.GetByID(id)
	if !ok || msg.ApiRequest == nil || msg.ApiRequest.StoreGeneration == "" {
		return nil
	}
	return &requestDelivery{
		id:             id,
		store:          store,
		generation:     msg.ApiRequest.StoreGeneration,
		fingerprint:    msg.ApiRequest.Fingerprint,
		createdAt:      msg.CreatedAt,
		conversationID: sess.ConversationID(),
		queuedFallback: msg.ApiRequest.QueuedFallback,
	}
}

func (o *Orchestrator) settleHandledSteer(sess *SessionContext, delivery *requestDelivery, run *activeRun) error {
	o.waitRetirement(sess.ConversationID())
	if !o.matchesReplyDelivery(sess, delivery) {
		return nil
	}

	o.runsMu.Lock()
	runState := run.getState()
	if runState == "" && run != nil && o.activeRuns[sess] == run && sess.IsProcessing() {
		o.steeredRequests[sess] = appendUniqueDelivery(o.steeredRequests[sess], delivery)
		o.runsMu.Unlock()
		return nil
	}
	o.runsMu.Unlock()

	if runState == "" {
		runState = "outcome_unknown"
	}
	return delivery.store.UpdateRequestState(delivery.id, runState, nil)
}

func (o *Orchestrator) setActiveRun(sess *SessionContext, run *activeRun) {
	o.runsMu.Lock()
	o.activeRuns[sess] = run
	o.runsMu.Unlock()
}

// beginTurnLocked reserves sess for a turn. The caller holds reserveMu.
func (o *Orchestrator) beginTurnLocked(sess *SessionContext, responseFormat json.RawMessage) *activeRun {
	// Before the session shows as processing: a stop from then on is meant for this turn.
	if sess.Strategy != nil {
		sess.Strategy.ResetStreamInterrupted()
	}
	sess.SetProcessing(true, responseFormat)
	run := &activeRun{}
	o.setActiveRun(sess, run)
	return run
}

// tryBeginTurnLocked is beginTurnLocked for a new message. It returns nil while a fork, compaction, checkpoint restore
// or reset runs. Those are registered before they look for a running turn, so one of the two always sees the other.
func (o *Orchestrator) tryBeginTurnLocked(sess *SessionContext, responseFormat json.RawMessage) *activeRun {
	run := o.beginTurnLocked(sess, responseFormat)
	if o.hasSessionAction(sess.ConversationID()) {
		o.clearActiveRun(sess, run)
		sess.SetProcessing(false, nil)
		return nil
	}
	return run
}

func (o *Orchestrator) hasSessionAction(conversationID string) bool {
	return o.closing.Load() || (o.checkpoints != nil && o.checkpoints.IsRestoring()) || o.sessions.HasSessionAction(conversationID)
}

func (o *Orchestrator) getActiveRun(sess *SessionContext) *activeRun {
	o.runsMu.Lock()
	defer o.runsMu.Unlock()
	return o.activeRuns[sess]
}

func (o *Orchestrator) clearActiveRun(sess *SessionContext, run *activeRun) {
	o.runsMu.Lock()
	if o.activeRuns[sess] == run {
		delete(o.activeRuns, sess)
	}
	o.runsMu.Unlock()
}

func (o *Orchestrator) finishActiveRun(sess *SessionContext, run *activeRun, state string) []*requestDelivery {
	o.runsMu.Lock()
	run.setState(state)
	if o.activeRuns[sess] == run {
		delete(o.activeRuns, sess)
	}
	steered := o.steeredRequests[sess]
	delete(o.steeredRequests, sess)
	o.runsMu.Unlock()
	return steered
}

func (o *Orchestrator) setCheckpointCancel(sess *SessionContext, cancel context.CancelFunc) {
	o.runsMu.Lock()
	o.checkpointStarts[sess] = cancel
	o.runsMu.Unlock()
}

func (o *Orchestrator) clearCheckpointCancel(sess *SessionContext) {
	o.runsMu.Lock()
	delete(o.checkpointStarts, sess)
	o.runsMu.Unlock()
}

// tryLockQueuedTurn locks an entry that still waits. It fails for one that began to run since it was looked up.
func (o *Orchestrator) tryLockQueuedTurn(sess *SessionContext, turn *QueuedAgentTurn) bool {
	o.reserveMu.Lock()
	defer o.reserveMu.Unlock()
	o.runsMu.Lock()
	defer o.runsMu.Unlock()
	return slices.Contains(sess.QueuedTurnsSnapshot(), turn) && o.tryLockQueueTurnsLocked([]*QueuedAgentTurn{turn})
}

// A drain checks reservations before shifting under reserveMu. Editors release
// their reservation under runsMu after removal. Keep both fences while checking
// the original snapshot, allowing only appends during the reorder.
func (o *Orchestrator) tryLockQueuePrefix(sess *SessionContext, snapshot []*QueuedAgentTurn) bool {
	o.reserveMu.Lock()
	defer o.reserveMu.Unlock()
	o.runsMu.Lock()
	defer o.runsMu.Unlock()
	live := sess.QueuedTurnsSnapshot()
	return len(live) >= len(snapshot) && slices.Equal(live[:len(snapshot)], snapshot) && o.tryLockQueueTurnsLocked(snapshot)
}

func (o *Orchestrator) unlockQueueTurn(turn *QueuedAgentTurn) {
	o.runsMu.Lock()
	delete(o.queueOperations, turn)
	o.runsMu.Unlock()
}

func (o *Orchestrator) tryLockQueueTurnsLocked(turns []*QueuedAgentTurn) bool {
	for _, t := range turns {
		if _, busy := o.queueOperations[t]; busy {
			return false
		}
	}
	for _, t := range turns {
		o.queueOperations[t] = struct{}{}
	}
	return true
}

func (o *Orchestrator) unlockQueueTurns(turns []*QueuedAgentTurn) {
	o.runsMu.Lock()
	for _, t := range turns {
		delete(o.queueOperations, t)
	}
	o.runsMu.Unlock()
}

func (o *Orchestrator) isQueueTurnLocked(turn *QueuedAgentTurn) bool {
	o.runsMu.Lock()
	defer o.runsMu.Unlock()
	_, busy := o.queueOperations[turn]
	return busy
}

func (o *Orchestrator) setQueuedReply(turn *QueuedAgentTurn, qr *queuedReply) {
	o.runsMu.Lock()
	o.queuedReplies[turn] = qr
	o.runsMu.Unlock()
}

func (o *Orchestrator) popQueuedReply(turn *QueuedAgentTurn) *queuedReply {
	o.runsMu.Lock()
	defer o.runsMu.Unlock()
	qr := o.queuedReplies[turn]
	delete(o.queuedReplies, turn)
	return qr
}

func (o *Orchestrator) deleteQueuedReply(turn *QueuedAgentTurn) {
	o.runsMu.Lock()
	delete(o.queuedReplies, turn)
	o.runsMu.Unlock()
}

func (o *Orchestrator) markQueuedReplyPromoting(turn *QueuedAgentTurn) {
	o.runsMu.Lock()
	if qr := o.queuedReplies[turn]; qr != nil {
		qr.promoting = true
	}
	o.runsMu.Unlock()
}

func (o *Orchestrator) nextQueueOrder(store *stores.MessageStore) int {
	o.runsMu.Lock()
	defer o.runsMu.Unlock()
	if cur, ok := o.nextQueuePos[store]; ok {
		next := cur + 1
		o.nextQueuePos[store] = next
		return next
	}
	next := store.NextQueueOrder()
	o.nextQueuePos[store] = next
	return next
}

func (o *Orchestrator) isAcceptedRequest(key requestReceiptKey) bool {
	o.deliveryMu.Lock()
	defer o.deliveryMu.Unlock()
	_, ok := o.acceptedRequests[key]
	return ok
}

func (o *Orchestrator) clearAcceptedRequest(key requestReceiptKey) {
	o.deliveryMu.Lock()
	delete(o.acceptedRequests, key)
	o.deliveryMu.Unlock()
}

type steerCapable interface {
	SupportsSteer() bool
}

func strategySupportsSteer(s provider.Strategy) bool {
	if s == nil {
		return false
	}
	if sc, ok := s.(steerCapable); ok {
		return sc.SupportsSteer()
	}
	return true
}

func normalizeBusyPolicy(policy BusyPolicy) BusyPolicy {
	switch policy {
	case BusyPolicyReject, BusyPolicyQueue, BusyPolicySteer:
		return policy
	default:
		return BusyPolicyReject
	}
}

func appendUniqueDelivery(list []*requestDelivery, item *requestDelivery) []*requestDelivery {
	for _, existing := range list {
		if existing == item || (existing.store == item.store && existing.id == item.id) {
			return list
		}
	}
	return append(list, item)
}

func storedOutcomeFromAPISend(res APISendResult) types.StoredApiRequestOutcome {
	var qc *int
	if res.QueueCount != nil {
		v := *res.QueueCount
		qc = &v
	}
	return types.StoredApiRequestOutcome{
		Accepted:       res.Accepted,
		MessageID:      res.MessageID,
		ConversationID: res.ConversationID,
		ResolvedPolicy: res.ResolvedPolicy,
		Resolution:     res.Resolution,
		FallbackReason: res.FallbackReason,
		ExecutionState: res.ExecutionState,
		QueueCount:     qc,
		Error:          res.Error,
		Reason:         res.Reason,
	}
}

func apiSendResultFromStored(o types.StoredApiRequestOutcome, executionState string) APISendResult {
	var qc *int
	if o.QueueCount != nil {
		v := *o.QueueCount
		qc = &v
	}
	state := executionState
	if state == "" {
		state = o.ExecutionState
	}
	return APISendResult{
		Accepted:       o.Accepted,
		MessageID:      o.MessageID,
		ConversationID: o.ConversationID,
		ResolvedPolicy: o.ResolvedPolicy,
		Resolution:     o.Resolution,
		FallbackReason: o.FallbackReason,
		ExecutionState: state,
		QueueCount:     qc,
		Error:          o.Error,
		Reason:         o.Reason,
	}
}

func publicMessageToMap(m types.PublicMessage) map[string]any {
	out := map[string]any{
		"id":         m.ID,
		"role":       m.Role,
		"body":       m.Body,
		"created_at": m.CreatedAt,
	}
	if m.StructuredOutput != nil {
		out["structuredOutput"] = m.StructuredOutput
	}
	if len(m.Story) > 0 {
		out["story"] = m.Story
	}
	if m.Model != "" {
		out["model"] = m.Model
	}
	if m.ActivityID != "" {
		out["activityId"] = m.ActivityID
	}
	if m.Usage != nil {
		out["usage"] = *m.Usage
	}
	if len(m.ImageURLs) > 0 {
		out["imageUrls"] = m.ImageURLs
	}
	if len(m.AttachmentFilenames) > 0 {
		out["attachmentFilenames"] = m.AttachmentFilenames
	}
	if len(m.Attachments) > 0 {
		out["attachments"] = m.Attachments
	}
	if m.ApiRequest != nil {
		out["apiRequest"] = m.ApiRequest
	}
	if m.RequestID != "" {
		out["requestId"] = m.RequestID
	}
	return out
}

func cloneStringSlice(src []string) []string {
	if src == nil {
		return nil
	}
	cp := make([]string, len(src))
	copy(cp, src)
	return cp
}

func cloneRawMessage(src json.RawMessage) json.RawMessage {
	if len(src) == 0 {
		return nil
	}
	cp := make(json.RawMessage, len(src))
	copy(cp, src)
	return cp
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func mergeCancelContexts(a, b context.Context) (context.Context, context.CancelFunc) {
	if a == nil {
		a = context.Background()
	}
	if b == nil {
		return context.WithCancel(a)
	}
	merged, cancel := context.WithCancel(a)
	stop := context.AfterFunc(b, cancel)
	return merged, func() {
		stop()
		cancel()
	}
}
