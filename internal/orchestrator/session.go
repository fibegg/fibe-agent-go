package orchestrator

import (
	"bytes"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/checkpoints"
	"github.com/fibegg/fibe-agent-go/internal/logger"
	"github.com/fibegg/fibe-agent-go/internal/provider"
	"github.com/fibegg/fibe-agent-go/internal/types"
	"github.com/google/uuid"
)

const (
	// RecentStreamRetention is how long a finished turn's stream text remains visible in /live snapshots.
	RecentStreamRetention = 30 * time.Second

	// DefaultSubscriberBufferSize bounds each per-session outbound subscriber channel
	// so slow WebSocket clients cannot stall turns or leak memory.
	DefaultSubscriberBufferSize = 256
)

// BusyPolicy controls how a send behaves when a conversation already has an active or reserved turn.
type BusyPolicy string

const (
	BusyPolicyReject BusyPolicy = "reject"
	BusyPolicyQueue  BusyPolicy = "queue"
	BusyPolicySteer  BusyPolicy = "steer"
)

// StrategyRegistry resolves per-conversation provider strategies and manages provider runtime lifecycles.
type StrategyRegistry interface {
	GetStrategy(conversationID string) (provider.Strategy, error)
	StopConversationRuntime(conversationID string, removed bool)
	Shutdown()
}

// OutboundEvent is a single event pushed to WebSocket subscribers.
type OutboundEvent struct {
	Type string         `json:"type"`
	Data map[string]any `json:"data"`
}

// MarshalWireJSON encodes the event as the flat wire JSON object `{"type": ..., ...data}`.
func (e OutboundEvent) MarshalWireJSON() ([]byte, error) {
	payload := make(map[string]any, len(e.Data)+1)
	for k, v := range e.Data {
		payload[k] = v
	}
	payload["type"] = e.Type
	return marshalCompactNoEscape(payload)
}

// QueuedAgentTurn represents a user turn buffered behind an active turn on a session.
type QueuedAgentTurn struct {
	ID                  string
	MessageID           string
	Text                string
	DisplayText         string
	ImageURLs           []string
	AudioFilename       string
	AttachmentFilenames []string
	Policy              BusyPolicy // "queue" | "steer"
	CreatedAt           string
	ResponseFormat      json.RawMessage
	Identified          bool
}

// LiveQueueItem is the wire representation of a queued turn in /live and queue_updated events.
type LiveQueueItem struct {
	ID                  string   `json:"id,omitempty"`
	MessageID           string   `json:"messageId,omitempty"`
	Text                string   `json:"text"`
	Policy              string   `json:"policy"`
	CanSteer            bool     `json:"canSteer,omitempty"`
	ImageURLs           []string `json:"imageUrls"`
	AttachmentFilenames []string `json:"attachmentFilenames,omitempty"`
	CreatedAt           string   `json:"createdAt,omitempty"`
}

// ConversationLiveState is the live turn/stream/queue snapshot for a conversation.
type ConversationLiveState struct {
	ConversationID    string          `json:"conversationId"`
	StreamID          string          `json:"streamId"`
	Revision          int             `json:"revision"`
	IsProcessing      bool            `json:"isProcessing"`
	StreamText        string          `json:"streamText"`
	StructuredOutput  bool            `json:"structuredOutput"`
	CurrentActivityID *string         `json:"currentActivityId"`
	QueuedTurns       int             `json:"queuedTurns"`
	Queue             []LiveQueueItem `json:"queue"`
	StartedAt         *string         `json:"startedAt"`
	FinishedAt        *string         `json:"finishedAt"`
}

// LiveConversationResponse is the full JSON response for GET /api/conversations/:id/live.
type LiveConversationResponse struct {
	ConversationLiveState
	PendingPrompts []types.PendingPrompt `json:"pendingPrompts"`
}

// ConversationSequence tracks monotonic stream revision numbers per conversation.
type ConversationSequence struct {
	StreamID string
	Revision int
}

type sessionSubscriber struct {
	id uint64
	ch chan OutboundEvent
}

// SessionSubscription receives outbound events for a SessionContext over a bounded non-blocking channel.
type SessionSubscription struct {
	Events <-chan OutboundEvent
	ctx    *SessionContext
	id     uint64
	once   sync.Once
}

// Unsubscribe detaches this subscription from the session and closes its Events channel.
func (s *SessionSubscription) Unsubscribe() {
	if s == nil {
		return
	}
	s.once.Do(func() {
		s.ctx.unsubscribe(s.id)
	})
}

// IsSessionDestroyed reports whether the owning SessionContext was destroyed (e.g. close code 4004).
func (s *SessionSubscription) IsSessionDestroyed() bool {
	if s == nil || s.ctx == nil {
		return true
	}
	return s.ctx.IsDestroyed()
}

// SessionContext holds mutable runtime state for one WebSocket/API session bound to a conversation.
// Messages, activity, model, and effort remain conversation-scoped; provider processes and outbound
// event streams stay session-scoped.
type SessionContext struct {
	SessionID string
	Strategy  provider.Strategy

	mu sync.RWMutex

	isAuthenticated            bool
	isProcessing               bool
	activeResponseFormat       json.RawMessage
	lastError                  string
	isClientConnected          bool
	destroyWhenIdle            bool
	sendActivitySnapshot       bool
	currentActivityID          string
	reasoningTextAccumulated   string
	streamTextAccumulated      string
	streamStartedAt            string
	lastStreamText             string
	lastStreamStructuredOutput bool
	lastStreamStartedAt        string
	lastStreamFinishedAt       string
	lastStreamUsage            *types.TokenUsage
	queuedTurns                []*QueuedAgentTurn
	queuePreparations          int
	apiAdmissions              int
	pendingSteerRestart        bool
	cachedSystemPromptFromFile string
	hasCachedSystemPrompt      bool
	conversationID             string

	// subMu strictly separates subscriber delivery from state mu (never acquire mu under subMu).
	subMu       sync.Mutex
	destroyed   bool
	destroyedCh chan struct{}
	nextSubID   uint64
	subscribers map[uint64]*sessionSubscriber
}

// NewSessionContext constructs a SessionContext bound to conversationID.
func NewSessionContext(sessionID string, strategy provider.Strategy, conversationID string) *SessionContext {
	if conversationID == "" {
		conversationID = "default"
	}
	return &SessionContext{
		SessionID:            sessionID,
		Strategy:             strategy,
		isClientConnected:    true,
		sendActivitySnapshot: true,
		conversationID:       conversationID,
		destroyedCh:          make(chan struct{}),
		subscribers:          make(map[uint64]*sessionSubscriber),
	}
}

// Subscribe attaches a bounded non-blocking subscriber to this session's outbound stream.
// If the session is already destroyed, returns a subscription whose Events channel is already closed.
func (c *SessionContext) Subscribe(bufSize ...int) *SessionSubscription {
	size := DefaultSubscriberBufferSize
	if len(bufSize) > 0 && bufSize[0] > 0 {
		size = bufSize[0]
	}
	ch := make(chan OutboundEvent, size)

	c.subMu.Lock()
	if c.destroyed {
		c.subMu.Unlock()
		close(ch)
		return &SessionSubscription{Events: ch, ctx: c}
	}
	c.nextSubID++
	id := c.nextSubID
	c.subscribers[id] = &sessionSubscriber{id: id, ch: ch}
	c.subMu.Unlock()

	return &SessionSubscription{
		Events: ch,
		ctx:    c,
		id:     id,
	}
}

func (c *SessionContext) unsubscribe(id uint64) {
	c.subMu.Lock()
	sub, ok := c.subscribers[id]
	if ok {
		delete(c.subscribers, id)
		close(sub.ch)
	}
	c.subMu.Unlock()
}

// Send emits an outbound event to all active subscribers without blocking slow clients.
func (c *SessionContext) Send(eventType string, data map[string]any) {
	if data == nil {
		data = map[string]any{}
	}
	c.emitEvent(OutboundEvent{Type: eventType, Data: data})
}

func (c *SessionContext) emitEvent(ev OutboundEvent) {
	c.subMu.Lock()
	if c.destroyed || len(c.subscribers) == 0 {
		c.subMu.Unlock()
		return
	}
	for _, sub := range c.subscribers {
		select {
		case sub.ch <- ev:
		default:
			// Slow consumer: evict oldest buffered frame so latest lifecycle frames are not stalled.
			select {
			case <-sub.ch:
			default:
			}
			select {
			case sub.ch <- ev:
			default:
			}
		}
	}
	c.subMu.Unlock()
}

// Destroy marks the session destroyed, interrupts any in-flight strategy, and closes all subscriber channels.
func (c *SessionContext) Destroy() {
	c.subMu.Lock()
	if c.destroyed {
		c.subMu.Unlock()
		return
	}
	c.destroyed = true
	for id, sub := range c.subscribers {
		delete(c.subscribers, id)
		close(sub.ch)
	}
	close(c.destroyedCh)
	c.subMu.Unlock()

	if c.Strategy != nil {
		func() {
			defer func() { _ = recover() }()
			c.Strategy.InterruptAgent()
		}()
	}
}

// DestroyedCh returns a channel that is closed when Destroy is called.
func (c *SessionContext) DestroyedCh() <-chan struct{} {
	return c.destroyedCh
}

// IsDestroyed reports whether Destroy has been called on this session.
func (c *SessionContext) IsDestroyed() bool {
	c.subMu.Lock()
	defer c.subMu.Unlock()
	return c.destroyed
}

func (c *SessionContext) ConversationID() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.conversationID
}

func (c *SessionContext) SetConversationID(id string) {
	c.mu.Lock()
	c.conversationID = id
	c.mu.Unlock()
}

func (c *SessionContext) IsAuthenticated() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.isAuthenticated
}

func (c *SessionContext) SetAuthenticated(v bool) {
	c.mu.Lock()
	c.isAuthenticated = v
	c.mu.Unlock()
}

func (c *SessionContext) IsProcessing() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.isProcessing
}

func (c *SessionContext) SetProcessing(v bool, responseFormat json.RawMessage) {
	c.mu.Lock()
	c.isProcessing = v
	if len(responseFormat) > 0 {
		c.activeResponseFormat = append(json.RawMessage(nil), responseFormat...)
	} else {
		c.activeResponseFormat = nil
	}
	c.mu.Unlock()
}

func (c *SessionContext) SetActiveResponseFormat(responseFormat json.RawMessage) {
	c.mu.Lock()
	if len(responseFormat) > 0 {
		c.activeResponseFormat = append(json.RawMessage(nil), responseFormat...)
	} else {
		c.activeResponseFormat = nil
	}
	c.mu.Unlock()
}

func (c *SessionContext) HasActiveResponseFormat() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(bytes.TrimSpace(c.activeResponseFormat)) > 0
}

func (c *SessionContext) LastError() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.lastError
}

func (c *SessionContext) SetLastError(msg string) {
	c.mu.Lock()
	c.lastError = msg
	c.mu.Unlock()
}

func (c *SessionContext) IsClientConnected() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.isClientConnected
}

func (c *SessionContext) DestroyWhenIdle() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.destroyWhenIdle
}

func (c *SessionContext) SendActivitySnapshot() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.sendActivitySnapshot
}

func (c *SessionContext) SetSendActivitySnapshot(v bool) {
	c.mu.Lock()
	c.sendActivitySnapshot = v
	c.mu.Unlock()
}

func (c *SessionContext) CurrentActivityID() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.currentActivityID
}

func (c *SessionContext) SetCurrentActivityID(id string) {
	c.mu.Lock()
	c.currentActivityID = id
	c.mu.Unlock()
}

// ClearCurrentActivityID clears the current activity only while it is still id.
func (c *SessionContext) ClearCurrentActivityID(id string) {
	c.mu.Lock()
	if c.currentActivityID == id {
		c.currentActivityID = ""
	}
	c.mu.Unlock()
}

func (c *SessionContext) ReasoningTextAccumulated() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.reasoningTextAccumulated
}

func (c *SessionContext) AppendReasoningText(text string) {
	c.mu.Lock()
	c.reasoningTextAccumulated += text
	c.mu.Unlock()
}

func (c *SessionContext) ClearReasoningText() {
	c.mu.Lock()
	c.reasoningTextAccumulated = ""
	c.mu.Unlock()
}

func (c *SessionContext) StreamTextAccumulated() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.streamTextAccumulated
}

func (c *SessionContext) SetStreamTextAccumulated(text string) {
	c.mu.Lock()
	c.streamTextAccumulated = text
	c.mu.Unlock()
}

func (c *SessionContext) AppendStreamText(chunk string) {
	c.mu.Lock()
	c.streamTextAccumulated += chunk
	c.mu.Unlock()
}

func (c *SessionContext) StreamStartedAt() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.streamStartedAt
}

func (c *SessionContext) BeginStreamState(startedAt string) {
	c.mu.Lock()
	c.streamTextAccumulated = ""
	c.streamStartedAt = startedAt
	c.lastStreamText = ""
	c.lastStreamStructuredOutput = false
	c.lastStreamStartedAt = ""
	c.lastStreamFinishedAt = ""
	c.lastStreamUsage = nil
	c.reasoningTextAccumulated = ""
	c.mu.Unlock()
}

func (c *SessionContext) FinishStreamState(finishedAt string) {
	c.mu.Lock()
	c.isProcessing = false
	if strings.TrimSpace(c.streamTextAccumulated) != "" {
		c.lastStreamText = c.streamTextAccumulated
		c.lastStreamStructuredOutput = len(bytes.TrimSpace(c.activeResponseFormat)) > 0
		c.lastStreamStartedAt = c.streamStartedAt
		c.lastStreamFinishedAt = finishedAt
	} else {
		c.lastStreamText = ""
		c.lastStreamStructuredOutput = false
		c.lastStreamStartedAt = ""
		c.lastStreamFinishedAt = ""
	}
	c.streamTextAccumulated = ""
	c.streamStartedAt = ""
	c.activeResponseFormat = nil
	c.mu.Unlock()
}

func (c *SessionContext) SetRecentCompletedStream(text string, structured bool, startedAt, finishedAt string) {
	c.mu.Lock()
	c.lastStreamText = text
	c.lastStreamStructuredOutput = structured
	c.lastStreamStartedAt = startedAt
	c.lastStreamFinishedAt = finishedAt
	c.mu.Unlock()
}

func (c *SessionContext) LastStreamUsage() *types.TokenUsage {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.lastStreamUsage == nil {
		return nil
	}
	cp := *c.lastStreamUsage
	return &cp
}

func (c *SessionContext) SetLastStreamUsage(u *types.TokenUsage) {
	c.mu.Lock()
	if u == nil {
		c.lastStreamUsage = nil
	} else {
		cp := *u
		c.lastStreamUsage = &cp
	}
	c.mu.Unlock()
}

func (c *SessionContext) PendingSteerRestart() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.pendingSteerRestart
}

func (c *SessionContext) SetPendingSteerRestart(v bool) {
	c.mu.Lock()
	c.pendingSteerRestart = v
	c.mu.Unlock()
}

func (c *SessionContext) CachedSystemPromptFromFile() (string, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cachedSystemPromptFromFile, c.hasCachedSystemPrompt
}

func (c *SessionContext) SetCachedSystemPromptFromFile(prompt string, has bool) {
	c.mu.Lock()
	c.cachedSystemPromptFromFile = prompt
	c.hasCachedSystemPrompt = has
	c.mu.Unlock()
}

func (c *SessionContext) QueuePreparations() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.queuePreparations
}

func (c *SessionContext) IncQueuePreparations() {
	c.mu.Lock()
	c.queuePreparations++
	c.mu.Unlock()
}

func (c *SessionContext) DecQueuePreparations() {
	c.mu.Lock()
	if c.queuePreparations > 0 {
		c.queuePreparations--
	}
	c.mu.Unlock()
}

func (c *SessionContext) QueuedTurnsCount() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.queuedTurns)
}

func (c *SessionContext) QueuedTurnsSnapshot() []*QueuedAgentTurn {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]*QueuedAgentTurn, len(c.queuedTurns))
	copy(out, c.queuedTurns)
	return out
}

func (c *SessionContext) PushQueuedTurn(turn *QueuedAgentTurn) {
	c.mu.Lock()
	c.queuedTurns = append(c.queuedTurns, turn)
	c.mu.Unlock()
}

func (c *SessionContext) PeekQueuedTurn() *QueuedAgentTurn {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if len(c.queuedTurns) == 0 {
		return nil
	}
	return c.queuedTurns[0]
}

func (c *SessionContext) ShiftQueuedTurn() *QueuedAgentTurn {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.queuedTurns) == 0 {
		return nil
	}
	first := c.queuedTurns[0]
	c.queuedTurns = c.queuedTurns[1:]
	return first
}

func (c *SessionContext) RemoveQueuedTurn(target *QueuedAgentTurn) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, t := range c.queuedTurns {
		if t == target {
			c.queuedTurns = append(c.queuedTurns[:i], c.queuedTurns[i+1:]...)
			return true
		}
	}
	return false
}

func (c *SessionContext) ReplaceQueuedTurnsPrefix(reordered []*QueuedAgentTurn) {
	c.mu.Lock()
	defer c.mu.Unlock()
	inReordered := make(map[*QueuedAgentTurn]struct{}, len(reordered))
	for _, t := range reordered {
		inReordered[t] = struct{}{}
	}
	next := make([]*QueuedAgentTurn, 0, len(c.queuedTurns))
	next = append(next, reordered...)
	for _, t := range c.queuedTurns {
		if _, ok := inReordered[t]; !ok {
			next = append(next, t)
		}
	}
	c.queuedTurns = next
}

func (c *SessionContext) isReservedLocked() bool {
	return c.isProcessing || c.queuePreparations > 0 || len(c.queuedTurns) > 0
}

func (c *SessionContext) IsReserved() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.isReservedLocked()
}

func (c *SessionContext) isDetachableReattachCandidate() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return !c.isClientConnected && c.isReservedLocked()
}

func (c *SessionContext) liveQueueItems(isProcessing bool) []LiveQueueItem {
	c.mu.RLock()
	defer c.mu.RUnlock()
	items := make([]LiveQueueItem, 0, len(c.queuedTurns))
	activeStructured := len(bytes.TrimSpace(c.activeResponseFormat)) > 0
	supportsImmediateSteer := c.Strategy != nil && c.Strategy.SupportsImmediateSteer()
	supportsSteerContent := c.Strategy != nil && c.Strategy.SupportsSteerContent()

	for _, turn := range c.queuedTurns {
		text := turn.DisplayText
		if text == "" {
			text = turn.Text
		}
		imgURLs := make([]string, len(turn.ImageURLs))
		copy(imgURLs, turn.ImageURLs)

		hasContent := len(turn.ImageURLs) > 0 || len(turn.AttachmentFilenames) > 0 || turn.AudioFilename != ""
		canSteer := isProcessing &&
			turn.Policy == BusyPolicyQueue &&
			strings.TrimSpace(turn.Text) != "" &&
			len(bytes.TrimSpace(turn.ResponseFormat)) == 0 &&
			!activeStructured &&
			supportsImmediateSteer &&
			(supportsSteerContent || !hasContent)

		item := LiveQueueItem{
			ID:        turn.ID,
			MessageID: turn.MessageID,
			Text:      text,
			Policy:    string(turn.Policy),
			CanSteer:  canSteer,
			ImageURLs: imgURLs,
			CreatedAt: turn.CreatedAt,
		}
		if len(turn.AttachmentFilenames) > 0 {
			att := make([]string, len(turn.AttachmentFilenames))
			copy(att, turn.AttachmentFilenames)
			item.AttachmentFilenames = att
		}
		items = append(items, item)
	}
	return items
}

// SessionRegistry owns all active SessionContexts, per-conversation sequence counters,
// and exclusive session-action locks (fork/compact/checkpoint restore).
// It also directly satisfies checkpoints.SessionProvider.
type SessionRegistry struct {
	log              *logger.Logger
	strategyRegistry StrategyRegistry
	now              func() time.Time

	// streamMu orders published chunks and sequence snapshots. Always take
	// it before acquiring registry or session locks.
	streamMu       sync.RWMutex
	mu             sync.RWMutex
	sequences      map[string]*ConversationSequence
	sessions       map[string]*SessionContext
	sessionOrder   []string // FIFO insertion order for oldest-connection eviction
	byConversation map[string][]*SessionContext
	sessionActions map[string]struct{}
}

// NewSessionRegistry creates a SessionRegistry backed by strategyRegistry.
func NewSessionRegistry(strategyRegistry StrategyRegistry) *SessionRegistry {
	return &SessionRegistry{
		log:              logger.New("SessionRegistryService"),
		strategyRegistry: strategyRegistry,
		now:              time.Now,
		sequences:        make(map[string]*ConversationSequence),
		sessions:         make(map[string]*SessionContext),
		sessionOrder:     make([]string, 0),
		byConversation:   make(map[string][]*SessionContext),
		sessionActions:   make(map[string]struct{}),
	}
}

// StrategyFor resolves a provider.Strategy for conversationID.
func (r *SessionRegistry) StrategyFor(conversationID string) (provider.Strategy, error) {
	if r.strategyRegistry == nil {
		return nil, ErrStrategyUnavailable
	}
	return r.strategyRegistry.GetStrategy(conversationID)
}

// Create creates a new SessionContext for conversationID or reattaches a detached active/queued session.
func (r *SessionRegistry) Create(conversationID string, clientConnected bool) (*SessionContext, error) {
	if conversationID == "" {
		conversationID = "default"
	}

	// Reattachment rule: reuse a detached session for this conversation that is still processing,
	// preparing a queued message, or holding queued turns.
	r.mu.Lock()
	if list := r.byConversation[conversationID]; len(list) > 0 {
		for _, s := range list {
			s.mu.Lock()
			canReattach := clientConnected && !s.isClientConnected && s.isReservedLocked()
			if canReattach {
				s.isClientConnected = true
				s.destroyWhenIdle = false
				s.mu.Unlock()
				r.mu.Unlock()
				r.log.Log("Session reattached: " + s.SessionID + " conversation:" + conversationID)
				r.broadcastSessionCount()
				return s, nil
			}
			s.mu.Unlock()
		}
	}
	r.mu.Unlock()

	strategy, err := r.StrategyFor(conversationID)
	if err != nil {
		return nil, err
	}

	sessionID := uuid.NewString()
	ctx := NewSessionContext(sessionID, strategy, conversationID)
	ctx.mu.Lock()
	ctx.isClientConnected = clientConnected
	ctx.mu.Unlock()

	r.mu.Lock()
	r.sessions[sessionID] = ctx
	r.sessionOrder = append(r.sessionOrder, sessionID)
	r.byConversation[conversationID] = append(r.byConversation[conversationID], ctx)
	total := len(r.sessions)
	r.mu.Unlock()

	r.log.Log("Session created: " + sessionID + " conversation:" + conversationID + " (total: " + itoa(total) + ")")
	r.broadcastSessionCount()
	return ctx, nil
}

// Keep a selected session alive through the authentication round trip and
// reservation. This hold does not count as a busy turn or prevent a real reset.
func (r *SessionRegistry) acquireForAPI(conversationID string) (*SessionContext, error) {
	r.mu.RLock()
	for _, s := range r.byConversation[conversationID] {
		s.mu.Lock()
		if !s.isProcessing && !s.destroyWhenIdle {
			s.apiAdmissions++
			s.mu.Unlock()
			r.mu.RUnlock()
			return s, nil
		}
		s.mu.Unlock()
	}
	r.mu.RUnlock()
	s, err := r.Create(conversationID, false)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.apiAdmissions++
	s.mu.Unlock()
	return s, nil
}

func (r *SessionRegistry) releaseForAPI(s *SessionContext) {
	s.mu.Lock()
	s.apiAdmissions--
	s.mu.Unlock()
	r.DestroyIfDetachedAndIdle(s.SessionID)
}

// RebindConversation moves ctx to conversationID while keeping byConversation consistent.
func (r *SessionRegistry) RebindConversation(ctx *SessionContext, conversationID string) {
	if ctx == nil {
		return
	}
	if conversationID == "" {
		conversationID = "default"
	}
	r.mu.Lock()
	if _, exists := r.sessions[ctx.SessionID]; exists {
		oldID := ctx.ConversationID()
		if oldID != conversationID {
			r.removeFromConversationLocked(ctx)
			ctx.SetConversationID(conversationID)
			r.byConversation[conversationID] = append(r.byConversation[conversationID], ctx)
		}
	} else {
		ctx.SetConversationID(conversationID)
	}
	r.mu.Unlock()
}

// Get returns the SessionContext for sessionID, or nil if unknown.
func (r *SessionRegistry) Get(sessionID string) *SessionContext {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.sessions[sessionID]
}

// All returns all active sessions in FIFO insertion order.
func (r *SessionRegistry) All() []*SessionContext {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*SessionContext, 0, len(r.sessionOrder))
	for _, id := range r.sessionOrder {
		if ctx, ok := r.sessions[id]; ok {
			out = append(out, ctx)
		}
	}
	return out
}

// Connected returns all client-connected sessions in FIFO insertion order.
func (r *SessionRegistry) Connected() []*SessionContext {
	all := r.All()
	out := make([]*SessionContext, 0, len(all))
	for _, s := range all {
		if s.IsClientConnected() {
			out = append(out, s)
		}
	}
	return out
}

// HasConnectedListener reports whether at least one connected client is listening on conversationID.
func (r *SessionRegistry) HasConnectedListener(conversationID string) bool {
	for _, s := range r.SessionsForConversation(conversationID) {
		if s.IsClientConnected() {
			return true
		}
	}
	return false
}

// Size returns the count of connected client sessions.
func (r *SessionRegistry) Size() int {
	return len(r.Connected())
}

// EvictOldestIfAtCapacity checks whether connected sessions >= maxConnections; if so,
// returns the oldest connected session and detaches it (preserving active/queued turns in background,
// destroying idle ones). The caller should close the oldest WebSocket with code 4002.
func (r *SessionRegistry) EvictOldestIfAtCapacity(maxConnections int) *SessionContext {
	if maxConnections <= 0 {
		return nil
	}
	connected := r.Connected()
	if len(connected) < maxConnections {
		return nil
	}
	oldest := connected[0]
	r.Detach(oldest.SessionID)
	return oldest
}

// SessionsForConversation returns all sessions currently bound to conversationID.
func (r *SessionRegistry) SessionsForConversation(conversationID string) []*SessionContext {
	r.mu.RLock()
	list := r.byConversation[conversationID]
	out := make([]*SessionContext, len(list))
	copy(out, list)
	r.mu.RUnlock()
	return out
}

// ProcessingForConversation returns the session actively processing conversationID, if any.
func (r *SessionRegistry) ProcessingForConversation(conversationID string) *SessionContext {
	inIndex := r.SessionsForConversation(conversationID)
	if len(inIndex) > 0 {
		for _, s := range inIndex {
			if s.IsProcessing() {
				return s
			}
		}
		return nil
	}
	for _, s := range r.All() {
		if s.ConversationID() == conversationID && s.IsProcessing() {
			return s
		}
	}
	return nil
}

// ReservedForConversation returns a session for conversationID that is processing, preparing a queue
// entry, or holding queued turns.
func (r *SessionRegistry) ReservedForConversation(conversationID string) *SessionContext {
	if proc := r.ProcessingForConversation(conversationID); proc != nil {
		return proc
	}
	for _, s := range r.SessionsForConversation(conversationID) {
		if s.IsReserved() {
			return s
		}
	}
	return nil
}

// IsConversationProcessing reports whether conversationID has an active processing session
// (optionally excluding excludeSessionID).
func (r *SessionRegistry) IsConversationProcessing(conversationID string, excludeSessionID ...string) bool {
	exclude := ""
	if len(excludeSessionID) > 0 {
		exclude = excludeSessionID[0]
	}
	inIndex := r.SessionsForConversation(conversationID)
	if len(inIndex) > 0 {
		for _, s := range inIndex {
			if s.SessionID != exclude && s.IsProcessing() {
				return true
			}
		}
		return false
	}
	for _, s := range r.All() {
		if s.ConversationID() == conversationID && s.SessionID != exclude && s.IsProcessing() {
			return true
		}
	}
	return false
}

// LiveConversationState computes the current live streaming & queue state snapshot for conversationID.
func (r *SessionRegistry) LiveConversationState(conversationID string) ConversationLiveState {
	r.streamMu.RLock()
	defer r.streamMu.RUnlock()
	seq := r.sequenceSnapshot(conversationID)
	if processing := r.ProcessingForConversation(conversationID); processing != nil {
		processing.mu.RLock()
		streamText := processing.streamTextAccumulated
		structured := len(bytes.TrimSpace(processing.activeResponseFormat)) > 0
		var actID *string
		if processing.currentActivityID != "" {
			v := processing.currentActivityID
			actID = &v
		}
		var startedAt *string
		if processing.streamStartedAt != "" {
			v := processing.streamStartedAt
			startedAt = &v
		}
		queuedCount := len(processing.queuedTurns)
		processing.mu.RUnlock()

		return ConversationLiveState{
			ConversationID:    conversationID,
			StreamID:          seq.StreamID,
			Revision:          seq.Revision,
			IsProcessing:      true,
			StreamText:        streamText,
			StructuredOutput:  structured,
			CurrentActivityID: actID,
			QueuedTurns:       queuedCount,
			Queue:             processing.liveQueueItems(true),
			StartedAt:         startedAt,
			FinishedAt:        nil,
		}
	}

	completed := r.recentCompletedStreamForConversation(conversationID)
	if completed != nil {
		completed.mu.RLock()
		text := completed.lastStreamText
		structured := completed.lastStreamStructuredOutput
		var startedAt *string
		if completed.lastStreamStartedAt != "" {
			v := completed.lastStreamStartedAt
			startedAt = &v
		}
		var finishedAt *string
		if completed.lastStreamFinishedAt != "" {
			v := completed.lastStreamFinishedAt
			finishedAt = &v
		}
		queuedCount := len(completed.queuedTurns)
		completed.mu.RUnlock()

		return ConversationLiveState{
			ConversationID:    conversationID,
			StreamID:          seq.StreamID,
			Revision:          seq.Revision,
			IsProcessing:      false,
			StreamText:        text,
			StructuredOutput:  structured,
			CurrentActivityID: nil,
			QueuedTurns:       queuedCount,
			Queue:             completed.liveQueueItems(false),
			StartedAt:         startedAt,
			FinishedAt:        finishedAt,
		}
	}

	queuedCount := 0
	queueItems := []LiveQueueItem{}
	for _, s := range r.SessionsForConversation(conversationID) {
		if s.QueuedTurnsCount() > 0 {
			queuedCount = s.QueuedTurnsCount()
			queueItems = s.liveQueueItems(false)
			break
		}
	}

	return ConversationLiveState{
		ConversationID:    conversationID,
		StreamID:          seq.StreamID,
		Revision:          seq.Revision,
		IsProcessing:      false,
		StreamText:        "",
		StructuredOutput:  false,
		CurrentActivityID: nil,
		QueuedTurns:       queuedCount,
		Queue:             queueItems,
		StartedAt:         nil,
		FinishedAt:        nil,
	}
}

func (r *SessionRegistry) sequenceSnapshot(conversationID string) ConversationSequence {
	r.mu.Lock()
	defer r.mu.Unlock()
	seq, ok := r.sequences[conversationID]
	if !ok {
		seq = &ConversationSequence{StreamID: uuid.NewString(), Revision: 0}
		r.sequences[conversationID] = seq
	}
	return *seq
}

func (r *SessionRegistry) nextSequenceLocked(conversationID string) ConversationSequence {
	seq, ok := r.sequences[conversationID]
	if !ok {
		seq = &ConversationSequence{StreamID: uuid.NewString(), Revision: 0}
		r.sequences[conversationID] = seq
	}
	seq.Revision++
	return *seq
}

func (r *SessionRegistry) recentCompletedStreamForConversation(conversationID string) *SessionContext {
	cutoff := r.now().Add(-RecentStreamRetention)
	var best *SessionContext
	var bestFinished time.Time

	for _, s := range r.SessionsForConversation(conversationID) {
		s.mu.RLock()
		text := s.lastStreamText
		finishedStr := s.lastStreamFinishedAt
		s.mu.RUnlock()

		if text == "" || finishedStr == "" {
			continue
		}
		finishedAt, err := time.Parse(time.RFC3339Nano, finishedStr)
		if err != nil {
			continue
		}
		if finishedAt.Before(cutoff) {
			continue
		}
		if best == nil || finishedAt.After(bestFinished) {
			best = s
			bestFinished = finishedAt
		}
	}
	return best
}

// Destroy terminates and removes sessionID from the registry and broadcasts sessions_updated.
func (r *SessionRegistry) Destroy(sessionID string) {
	r.mu.Lock()
	ctx, ok := r.sessions[sessionID]
	if !ok {
		r.mu.Unlock()
		return
	}
	delete(r.sessions, sessionID)
	r.removeOrderLocked(sessionID)
	r.removeFromConversationLocked(ctx)
	total := len(r.sessions)
	r.mu.Unlock()

	ctx.Destroy()
	r.log.Log("Session destroyed: " + sessionID + " (total: " + itoa(total) + ")")
	r.broadcastSessionCount()
}

// StopConversationRuntime stops warm provider runtimes for conversationID without destroying sessions.
func (r *SessionRegistry) StopConversationRuntime(conversationID string) {
	if r.strategyRegistry != nil {
		r.strategyRegistry.StopConversationRuntime(conversationID, false)
	}
}

// DestroyConversation destroys every session on conversationID, stops its runtime as removed,
// and releases its per-conversation sequence counter.
func (r *SessionRegistry) DestroyConversation(conversationID string) {
	for _, ctx := range r.SessionsForConversation(conversationID) {
		r.Destroy(ctx.SessionID)
	}
	if r.strategyRegistry != nil {
		r.strategyRegistry.StopConversationRuntime(conversationID, true)
	}
	r.mu.Lock()
	delete(r.sequences, conversationID)
	r.mu.Unlock()
}

// Detach marks the browser disconnected. Active or queued sessions stay alive in the background
// until DestroyIfDetachedAndIdle cleans them up; idle sessions are destroyed immediately.
func (r *SessionRegistry) Detach(sessionID string) {
	ctx := r.Get(sessionID)
	if ctx == nil {
		return
	}
	ctx.mu.Lock()
	ctx.isClientConnected = false
	ctx.destroyWhenIdle = true
	keepAlive := ctx.isReservedLocked() || ctx.apiAdmissions > 0
	ctx.mu.Unlock()

	if keepAlive {
		r.log.Log("Session detached while processing: " + sessionID)
		r.broadcastSessionCount()
		return
	}
	r.Destroy(sessionID)
}

// DestroyIfDetachedAndIdle destroys sessionID if its client disconnected and it is now completely idle.
func (r *SessionRegistry) DestroyIfDetachedAndIdle(sessionID string) {
	ctx := r.Get(sessionID)
	if ctx == nil {
		return
	}
	ctx.mu.RLock()
	shouldDestroy := !ctx.isClientConnected && !ctx.isReservedLocked() && ctx.apiAdmissions == 0 && ctx.destroyWhenIdle
	ctx.mu.RUnlock()
	if !shouldDestroy {
		return
	}
	r.Destroy(sessionID)
}

// Broadcast emits an event to all active sessions.
func (r *SessionRegistry) Broadcast(eventType string, data map[string]any) {
	if data == nil {
		data = map[string]any{}
	}
	ev := OutboundEvent{Type: eventType, Data: data}
	for _, ctx := range r.All() {
		ctx.emitEvent(ev)
	}
}

func isSequencedEvent(eventType string) bool {
	switch eventType {
	case types.WSEventStreamStart, types.WSEventStreamChunk, types.WSEventStreamEnd, types.WSEventQueueUpdated:
		return true
	default:
		return false
	}
}

// PublishStreamChunk makes the text and the revision visible together.
// A reconnect must either replay this event or already have it in /live.
func (r *SessionRegistry) PublishStreamChunk(sess *SessionContext, conversationID, text string) {
	r.streamMu.Lock()
	defer r.streamMu.Unlock()
	sess.AppendStreamText(text)
	r.broadcastToConversation(conversationID, types.WSEventStreamChunk, map[string]any{"text": text})
}

// BroadcastToConversation emits an event only to sessions bound to conversationID, attaching
// monotonic `{streamId, revision}` sequencing for stream_start, stream_chunk, stream_end, and queue_updated.
func (r *SessionRegistry) BroadcastToConversation(conversationID, eventType string, data map[string]any) {
	if isSequencedEvent(eventType) {
		r.streamMu.Lock()
		defer r.streamMu.Unlock()
	}
	r.broadcastToConversation(conversationID, eventType, data)
}

func (r *SessionRegistry) broadcastToConversation(conversationID, eventType string, data map[string]any) {
	payload := make(map[string]any, len(data)+4)
	payload["conversationId"] = conversationID
	for k, v := range data {
		payload[k] = v
	}

	if isSequencedEvent(eventType) {
		r.mu.Lock()
		seq := r.nextSequenceLocked(conversationID)
		r.mu.Unlock()

		payload["streamId"] = seq.StreamID
		payload["revision"] = seq.Revision

		if eventType != types.WSEventQueueUpdated {
			structured := false
			if proc := r.ProcessingForConversation(conversationID); proc != nil {
				structured = proc.HasActiveResponseFormat()
			} else if completed := r.recentCompletedStreamForConversation(conversationID); completed != nil {
				completed.mu.RLock()
				structured = completed.lastStreamStructuredOutput
				completed.mu.RUnlock()
			}
			payload["structuredOutput"] = structured
		}
	}

	ev := OutboundEvent{Type: eventType, Data: payload}
	for _, ctx := range r.SessionsForConversation(conversationID) {
		ctx.emitEvent(ev)
	}
}

// BroadcastAuthStatus pushes auth_status with per-conversation isProcessing and global anyProcessing.
func (r *SessionRegistry) BroadcastAuthStatus(status string, extraData map[string]any) {
	sessions := r.All()
	anyProcessing := false
	for _, s := range sessions {
		if s.IsProcessing() {
			anyProcessing = true
			break
		}
	}
	for _, s := range sessions {
		convID := s.ConversationID()
		isProc := s.IsProcessing() || r.IsConversationProcessing(convID, s.SessionID)
		var startedAt any
		if isProc {
			live := r.LiveConversationState(convID)
			if live.StartedAt != nil {
				startedAt = *live.StartedAt
			}
		}
		payload := map[string]any{
			"status":        status,
			"isProcessing":  isProc,
			"anyProcessing": anyProcessing,
			"startedAt":     startedAt,
		}
		for k, v := range extraData {
			payload[k] = v
		}
		s.Send(types.WSEventAuthStatus, payload)
	}
}

func (r *SessionRegistry) broadcastSessionCount() {
	r.Broadcast(types.WSEventSessionsUpdated, map[string]any{"count": r.Size()})
}

// --- Session actions & checkpoints.SessionProvider implementation ---

// AllSessions implements checkpoints.SessionProvider.
func (r *SessionRegistry) AllSessions() []checkpoints.SessionState {
	all := r.All()
	out := make([]checkpoints.SessionState, len(all))
	for i, s := range all {
		s.mu.RLock()
		out[i] = checkpoints.SessionState{
			IsProcessing:      s.isProcessing,
			QueuePreparations: s.queuePreparations,
			QueuedTurnsCount:  len(s.queuedTurns),
		}
		s.mu.RUnlock()
	}
	return out
}

// HasSessionActions implements checkpoints.SessionProvider.
func (r *SessionRegistry) HasSessionActions() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.sessionActions) > 0
}

// HasSessionAction reports whether conversationID currently has an exclusive session action in progress.
func (r *SessionRegistry) HasSessionAction(conversationID string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.sessionActions[conversationID]
	return ok
}

// AddSessionAction implements checkpoints.SessionProvider.
func (r *SessionRegistry) AddSessionAction(conversationID string) {
	r.mu.Lock()
	r.sessionActions[conversationID] = struct{}{}
	r.mu.Unlock()
}

// TryAddSessionAction atomically marks conversationID as having an exclusive session action,
// returning false if one is already in progress.
func (r *SessionRegistry) TryAddSessionAction(conversationID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.sessionActions[conversationID]; exists {
		return false
	}
	r.sessionActions[conversationID] = struct{}{}
	return true
}

// DeleteSessionAction implements checkpoints.SessionProvider.
func (r *SessionRegistry) DeleteSessionAction(conversationID string) {
	r.mu.Lock()
	delete(r.sessionActions, conversationID)
	r.mu.Unlock()
}

func (r *SessionRegistry) removeOrderLocked(sessionID string) {
	for i, id := range r.sessionOrder {
		if id == sessionID {
			r.sessionOrder = append(r.sessionOrder[:i], r.sessionOrder[i+1:]...)
			return
		}
	}
}

func (r *SessionRegistry) removeFromConversationLocked(ctx *SessionContext) {
	convID := ctx.ConversationID()
	list := r.byConversation[convID]
	for i, item := range list {
		if item == ctx {
			list = append(list[:i], list[i+1:]...)
			break
		}
	}
	if len(list) == 0 {
		delete(r.byConversation, convID)
	} else {
		r.byConversation[convID] = list
	}
}

func marshalCompactNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	b := buf.Bytes()
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	return b, nil
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := false
	if n < 0 {
		neg = true
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func isoNow() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
}
