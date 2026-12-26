package orchestrator

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/conversation"
	"github.com/fibegg/fibe-agent-go/internal/provider"
	"github.com/fibegg/fibe-agent-go/internal/stores"
	"github.com/fibegg/fibe-agent-go/internal/types"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestScheduledDelivery_IdempotencyNormalizationConflictsAndGeneration(t *testing.T) {
	releaseTurn := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseTurn) }) }
	t.Cleanup(release)
	turnStarted := make(chan struct{})
	var startOnce sync.Once

	h := newTestHarness(t, func(s *fakeStrategy) {
		s.executeFn = func(ctx context.Context, prompt, model string, onChunk func(string), cb *provider.StreamingCallbacks, systemPrompt string, opts *provider.RuntimeOptions) error {
			startOnce.Do(func() { close(turnStarted) })
			<-releaseTurn
			onChunk("settled response")
			return nil
		}
	})

	scope := h.orch.ResolveDeliveryScope(conversation.InboxConversationID, true)
	require.True(t, scope.Accepted)
	require.NotEmpty(t, scope.StoreGeneration)

	upperID := "AAAAAAAA-1111-4222-8333-444444444444"
	lowerID := "aaaaaaaa-1111-4222-8333-444444444444"

	// Wrong storeGeneration rejected immediately.
	wrongGen, err := h.orch.SendMessageFromAPI(context.Background(), SendMessageRequest{
		Text:            "hello",
		ConversationID:  conversation.InboxConversationID,
		RequestID:       upperID,
		StoreGeneration: uuid.NewString(),
	})
	require.NoError(t, err)
	assert.False(t, wrongGen.Accepted)
	assert.Equal(t, "STORE_GENERATION_CHANGED", wrongGen.Error)

	// First valid request starts turn and normalizes requestId to lowercase.
	res1, err := h.orch.SendMessageFromAPI(context.Background(), SendMessageRequest{
		Text:            "hello world",
		ConversationID:  conversation.InboxConversationID,
		RequestID:       upperID,
		StoreGeneration: scope.StoreGeneration,
	})
	require.NoError(t, err)
	require.True(t, res1.Accepted, "unexpected rejection: %+v", res1)
	assert.Equal(t, lowerID, res1.MessageID)
	assert.Equal(t, "started", res1.Resolution)
	assert.Equal(t, "running", res1.ExecutionState)

	<-turnStarted

	// Idempotent retry while running returns stored receipt with executionState="running".
	resRunning, err := h.orch.SendMessageFromAPI(context.Background(), SendMessageRequest{
		Text:            "hello world",
		ConversationID:  conversation.InboxConversationID,
		RequestID:       lowerID,
		StoreGeneration: scope.StoreGeneration,
	})
	require.NoError(t, err)
	assert.True(t, resRunning.Accepted)
	assert.Equal(t, lowerID, resRunning.MessageID)
	assert.Equal(t, "started", resRunning.Resolution)
	assert.Equal(t, "running", resRunning.ExecutionState)

	// Same requestId with different text produces REQUEST_ID_CONFLICT.
	conflict, err := h.orch.SendMessageFromAPI(context.Background(), SendMessageRequest{
		Text:            "different text",
		ConversationID:  conversation.InboxConversationID,
		RequestID:       lowerID,
		StoreGeneration: scope.StoreGeneration,
	})
	require.NoError(t, err)
	assert.False(t, conflict.Accepted)
	assert.Equal(t, "REQUEST_ID_CONFLICT", conflict.Error)

	// Finish turn and wait for settlement.
	release()
	bundle := h.convMgr.Get(conversation.InboxConversationID)
	require.NotNil(t, bundle)
	waitForCondition(t, 5*time.Second, "request completed", func() bool {
		st, ok := bundle.MessageStore.GetCommittedRequestState(lowerID, scope.StoreGeneration)
		return ok && st.ExecutionState == "completed" && !h.orch.IsProcessing()
	})

	// Idempotent retry after completion returns stored receipt with executionState="completed".
	resCompleted, err := h.orch.SendMessageFromAPI(context.Background(), SendMessageRequest{
		Text:            "hello world",
		ConversationID:  conversation.InboxConversationID,
		RequestID:       upperID,
		StoreGeneration: scope.StoreGeneration,
	})
	require.NoError(t, err)
	assert.True(t, resCompleted.Accepted)
	assert.Equal(t, "completed", resCompleted.ExecutionState)
	assert.Len(t, h.strat.getExecuteCalls(), 1, "idempotent replay must not re-run provider")

	// After reset, old storeGeneration fails with STORE_GENERATION_CHANGED.
	_, err = h.orch.ResetConversation(context.Background(), conversation.InboxConversationID)
	require.NoError(t, err)
	afterReset, err := h.orch.SendMessageFromAPI(context.Background(), SendMessageRequest{
		Text:            "hello world",
		ConversationID:  conversation.InboxConversationID,
		RequestID:       lowerID,
		StoreGeneration: scope.StoreGeneration,
	})
	require.NoError(t, err)
	assert.False(t, afterReset.Accepted)
	assert.Equal(t, "STORE_GENERATION_CHANGED", afterReset.Error)
}

func TestScheduledDelivery_ConcurrentInFlightCoalesceAndConflict(t *testing.T) {
	authGate := make(chan struct{})
	authEntered := make(chan struct{})
	var enteredOnce sync.Once

	h := newTestHarness(t, func(s *fakeStrategy) {
		s.checkAuthFn = func(ctx context.Context) (bool, error) {
			enteredOnce.Do(func() { close(authEntered) })
			<-authGate
			return true, nil
		}
	})

	scope := h.orch.ResolveDeliveryScope(conversation.InboxConversationID, true)
	require.True(t, scope.Accepted)
	reqID := uuid.NewString()

	var wg sync.WaitGroup
	var res1, res2, resConflict APISendResult
	var err1, err2, errConflict error

	wg.Add(1)
	go func() {
		defer wg.Done()
		res1, err1 = h.orch.SendMessageFromAPI(context.Background(), SendMessageRequest{
			Text:            "same payload",
			ConversationID:  conversation.InboxConversationID,
			RequestID:       reqID,
			StoreGeneration: scope.StoreGeneration,
		})
	}()

	<-authEntered

	// Concurrent same-fingerprint request coalesces onto in-flight admission.
	wg.Add(1)
	go func() {
		defer wg.Done()
		res2, err2 = h.orch.SendMessageFromAPI(context.Background(), SendMessageRequest{
			Text:            "same payload",
			ConversationID:  conversation.InboxConversationID,
			RequestID:       reqID,
			StoreGeneration: scope.StoreGeneration,
		})
	}()

	// Concurrent mismatched-fingerprint request immediately gets REQUEST_ID_CONFLICT.
	resConflict, errConflict = h.orch.SendMessageFromAPI(context.Background(), SendMessageRequest{
		Text:            "other payload",
		ConversationID:  conversation.InboxConversationID,
		RequestID:       reqID,
		StoreGeneration: scope.StoreGeneration,
	})
	require.NoError(t, errConflict)
	assert.False(t, resConflict.Accepted)
	assert.Equal(t, "REQUEST_ID_CONFLICT", resConflict.Error)

	close(authGate)
	wg.Wait()

	require.NoError(t, err1)
	require.NoError(t, err2)
	assert.True(t, res1.Accepted)
	assert.Equal(t, res1, res2)
}

func TestScheduledDelivery_RejectedReceiptCacheAndTransientRetry(t *testing.T) {
	authed := false
	var mu sync.Mutex
	h := newTestHarness(t, func(s *fakeStrategy) {
		s.checkAuthFn = func(ctx context.Context) (bool, error) {
			mu.Lock()
			v := authed
			mu.Unlock()
			return v, nil
		}
	})

	scope := h.orch.ResolveDeliveryScope(conversation.InboxConversationID, true)
	require.True(t, scope.Accepted)

	// 1. Permanent validation failure ("Uploaded file not found") is cached in RejectedReceiptCache.
	permID := uuid.NewString()
	r1, err := h.orch.SendMessageFromAPI(context.Background(), SendMessageRequest{
		Text:                "",
		ConversationID:      conversation.InboxConversationID,
		AttachmentFilenames: []string{"missing.pdf"},
		RequestID:           permID,
		StoreGeneration:     scope.StoreGeneration,
	})
	require.NoError(t, err)
	assert.False(t, r1.Accepted)
	assert.Equal(t, "Uploaded file not found", r1.Error)

	// Replay with same fingerprint returns cached rejection even if file is later uploaded.
	_, err = h.uploadsSvc.SaveFileFromBuffer([]byte("pdf"), "application/pdf", conversation.InboxConversationID, "missing.pdf")
	require.NoError(t, err)
	r1Replay, err := h.orch.SendMessageFromAPI(context.Background(), SendMessageRequest{
		Text:                "",
		ConversationID:      conversation.InboxConversationID,
		AttachmentFilenames: []string{"missing.pdf"},
		RequestID:           permID,
		StoreGeneration:     scope.StoreGeneration,
	})
	require.NoError(t, err)
	assert.False(t, r1Replay.Accepted)
	assert.Equal(t, "Uploaded file not found", r1Replay.Error)

	// Same requestId with different fingerprint returns REQUEST_ID_CONFLICT.
	r1Conflict, err := h.orch.SendMessageFromAPI(context.Background(), SendMessageRequest{
		Text:            "something else",
		ConversationID:  conversation.InboxConversationID,
		RequestID:       permID,
		StoreGeneration: scope.StoreGeneration,
	})
	require.NoError(t, err)
	assert.False(t, r1Conflict.Accepted)
	assert.Equal(t, "REQUEST_ID_CONFLICT", r1Conflict.Error)

	// 2. Transient rejection (NEED_AUTH) is NOT cached and succeeds on retry once authenticated.
	transientID := uuid.NewString()
	t1, err := h.orch.SendMessageFromAPI(context.Background(), SendMessageRequest{
		Text:            "needs auth first",
		ConversationID:  conversation.InboxConversationID,
		RequestID:       transientID,
		StoreGeneration: scope.StoreGeneration,
	})
	require.NoError(t, err)
	assert.False(t, t1.Accepted)
	assert.Equal(t, types.ErrorCodeNeedAuth, t1.Error)

	mu.Lock()
	authed = true
	mu.Unlock()

	t2, err := h.orch.SendMessageFromAPI(context.Background(), SendMessageRequest{
		Text:            "needs auth first",
		ConversationID:  conversation.InboxConversationID,
		RequestID:       transientID,
		StoreGeneration: scope.StoreGeneration,
	})
	require.NoError(t, err)
	assert.True(t, t2.Accepted)
	assert.Equal(t, transientID, t2.MessageID)
}

func TestScheduledDelivery_TwoPhaseSettlementBeforeStreamEnd(t *testing.T) {
	h := newTestHarness(t, func(s *fakeStrategy) {
		s.executeFn = func(ctx context.Context, prompt, model string, onChunk func(string), cb *provider.StreamingCallbacks, systemPrompt string, opts *provider.RuntimeOptions) error {
			onChunk("two-phase verified answer")
			return nil
		}
	})

	sess, err := h.orch.SessionRegistry().Create(conversation.InboxConversationID, true)
	require.NoError(t, err)
	sub := sess.Subscribe(64)
	defer sub.Unsubscribe()

	scope := h.orch.ResolveDeliveryScope(conversation.InboxConversationID, true)
	require.True(t, scope.Accepted)
	reqID := uuid.NewString()

	res, err := h.orch.SendMessageFromAPI(context.Background(), SendMessageRequest{
		Text:            "prove settlement order",
		ConversationID:  conversation.InboxConversationID,
		RequestID:       reqID,
		StoreGeneration: scope.StoreGeneration,
	})
	require.NoError(t, err)
	require.True(t, res.Accepted)

	// Wait specifically for stream_end.
	_, _ = waitForEvent(t, sub, types.WSEventStreamEnd, 5*time.Second)

	// IMMEDIATELY upon receiving stream_end, committed reply proof MUST ALREADY be persisted
	// and turn-in-progress.json MUST ALREADY be cleared!
	bundle := h.convMgr.Get(conversation.InboxConversationID)
	require.NotNil(t, bundle)

	committed, ok := bundle.MessageStore.GetCommittedRequestState(reqID, scope.StoreGeneration)
	require.True(t, ok, "request state must already be committed before stream_end")
	assert.Equal(t, "completed", committed.ExecutionState)
	require.NotNil(t, committed.ReplyMessageID, "replyMessageId must already be linked before stream_end")

	replyMsg, exists := bundle.MessageStore.GetByID(*committed.ReplyMessageID)
	require.True(t, exists)
	assert.Equal(t, "assistant", replyMsg.Role)
	assert.Equal(t, "two-phase verified answer", replyMsg.Body)
	assert.Equal(t, reqID, replyMsg.ReplyRequestID)

	_, markerErr := os.Stat(filepath.Join(h.convMgr.DataDirFor(conversation.InboxConversationID), "turn-in-progress.json"))
	assert.True(t, os.IsNotExist(markerErr), "turn-in-progress.json must be cleared before stream_end")
}

func TestScheduledDelivery_InterruptPartialAndEmptyReply(t *testing.T) {
	// Part 1: Interrupt AFTER partial output saves partial reply AND marks request failed WITH replyMessageId.
	t.Run("partial output keeps replyMessageId on failed state", func(t *testing.T) {
		interruptedCh := make(chan struct{})
		chunkSent := make(chan struct{})
		h := newTestHarness(t, func(s *fakeStrategy) {
			s.executeFn = func(ctx context.Context, prompt, model string, onChunk func(string), cb *provider.StreamingCallbacks, systemPrompt string, opts *provider.RuntimeOptions) error {
				onChunk("partial output")
				close(chunkSent)
				<-interruptedCh
				return provider.ErrInterrupted
			}
			s.interruptFn = func() {
				select {
				case <-interruptedCh:
				default:
					close(interruptedCh)
				}
			}
		})

		scope := h.orch.ResolveDeliveryScope(conversation.InboxConversationID, true)
		reqID := uuid.NewString()
		res, err := h.orch.SendMessageFromAPI(context.Background(), SendMessageRequest{
			Text:            "start long turn",
			ConversationID:  conversation.InboxConversationID,
			RequestID:       reqID,
			StoreGeneration: scope.StoreGeneration,
		})
		require.NoError(t, err)
		require.True(t, res.Accepted)

		<-chunkSent
		intRes := h.orch.InterruptFromAPI(conversation.InboxConversationID)
		assert.True(t, intRes.Accepted)
		require.NotNil(t, intRes.Interrupted)
		assert.True(t, *intRes.Interrupted)

		bundle := h.convMgr.Get(conversation.InboxConversationID)
		waitForCondition(t, 5*time.Second, "partial interrupted settlement", func() bool {
			st, ok := bundle.MessageStore.GetCommittedRequestState(reqID, scope.StoreGeneration)
			return ok && st.ExecutionState == "failed"
		})
		st, ok := bundle.MessageStore.GetCommittedRequestState(reqID, scope.StoreGeneration)
		require.True(t, ok)
		assert.Equal(t, "failed", st.ExecutionState)
		require.NotNil(t, st.ReplyMessageID)
		msg, exists := bundle.MessageStore.GetByID(*st.ReplyMessageID)
		require.True(t, exists)
		assert.Equal(t, "partial output", msg.Body)
	})

	// Part 2: Interrupt BEFORE any output saves NO assistant message and replyMessageId is empty.
	t.Run("before output saves no assistant message", func(t *testing.T) {
		interruptedCh := make(chan struct{})
		startedCh := make(chan struct{})
		h := newTestHarness(t, func(s *fakeStrategy) {
			s.executeFn = func(ctx context.Context, prompt, model string, onChunk func(string), cb *provider.StreamingCallbacks, systemPrompt string, opts *provider.RuntimeOptions) error {
				close(startedCh)
				<-interruptedCh
				return provider.ErrInterrupted
			}
			s.interruptFn = func() {
				select {
				case <-interruptedCh:
				default:
					close(interruptedCh)
				}
			}
		})

		sess, err := h.orch.SessionRegistry().Create(conversation.InboxConversationID, true)
		require.NoError(t, err)
		sub := sess.Subscribe(64)
		defer sub.Unsubscribe()

		scope := h.orch.ResolveDeliveryScope(conversation.InboxConversationID, true)
		reqID := uuid.NewString()
		_, err = h.orch.SendMessageFromAPI(context.Background(), SendMessageRequest{
			Text:            "interrupt immediately",
			ConversationID:  conversation.InboxConversationID,
			RequestID:       reqID,
			StoreGeneration: scope.StoreGeneration,
		})
		require.NoError(t, err)

		<-startedCh
		intRes := h.orch.InterruptFromAPI("")
		assert.True(t, intRes.Accepted)

		errEv, _ := waitForEvent(t, sub, types.WSEventError, 5*time.Second)
		assert.Equal(t, "Interrupted before producing output.", errEv.Data["message"])

		bundle := h.convMgr.Get(conversation.InboxConversationID)
		waitForCondition(t, 5*time.Second, "empty interrupted settlement", func() bool {
			st, ok := bundle.MessageStore.GetCommittedRequestState(reqID, scope.StoreGeneration)
			return ok && st.ExecutionState == "failed"
		})
		st, _ := bundle.MessageStore.GetCommittedRequestState(reqID, scope.StoreGeneration)
		assert.Nil(t, st.ReplyMessageID)
		for _, m := range bundle.MessageStore.All() {
			assert.NotEqual(t, "assistant", m.Role)
		}
	})
}

func TestBusyPolicy_RejectQueueSteerAndFallbacks(t *testing.T) {
	turn1Started := make(chan struct{})
	releaseTurn1 := make(chan struct{})
	var release1Once sync.Once
	release1 := func() { release1Once.Do(func() { close(releaseTurn1) }) }
	t.Cleanup(release1)
	var callNum int
	var mu sync.Mutex
	steerMode := provider.SteerHandled

	h := newTestHarness(t, func(s *fakeStrategy) {
		s.executeFn = func(ctx context.Context, prompt, model string, onChunk func(string), cb *provider.StreamingCallbacks, systemPrompt string, opts *provider.RuntimeOptions) error {
			mu.Lock()
			callNum++
			n := callNum
			mu.Unlock()
			if n == 1 {
				close(turn1Started)
				<-releaseTurn1
				onChunk("reply-1")
				return nil
			}
			onChunk("reply-" + itoa(n))
			return nil
		}
		s.steerFn = func(ctx context.Context, text string, queueFallback, reportUnknown bool) (provider.SteerResult, error) {
			mu.Lock()
			res := steerMode
			mu.Unlock()
			return res, nil
		}
	})

	scope := h.orch.ResolveDeliveryScope(conversation.InboxConversationID, true)
	req1 := uuid.NewString()
	_, err := h.orch.SendMessageFromAPI(context.Background(), SendMessageRequest{
		Text:            "turn 1",
		ConversationID:  conversation.InboxConversationID,
		RequestID:       req1,
		StoreGeneration: scope.StoreGeneration,
	})
	require.NoError(t, err)
	<-turn1Started

	// 1. BusyPolicyReject validates responseFormat BEFORE returning AGENT_BUSY.
	badSchema, err := h.orch.SendMessageFromAPI(context.Background(), SendMessageRequest{
		Text:           "bad schema while busy",
		ConversationID: conversation.InboxConversationID,
		BusyPolicy:     BusyPolicyReject,
		ResponseFormat: json.RawMessage(`{"type":"not-a-valid-type"}`),
	})
	require.NoError(t, err)
	assert.False(t, badSchema.Accepted)
	assert.Equal(t, types.ErrCodeInvalidResponseFormat, badSchema.Error)

	// 2. BusyPolicyReject with valid payload returns AGENT_BUSY.
	rej, err := h.orch.SendMessageFromAPI(context.Background(), SendMessageRequest{
		Text:           "rejected",
		ConversationID: conversation.InboxConversationID,
		BusyPolicy:     BusyPolicyReject,
	})
	require.NoError(t, err)
	assert.False(t, rej.Accepted)
	assert.Equal(t, types.ErrorCodeAgentBusy, rej.Error)

	// 3. BusyPolicySteer immediate success (SteerHandled) settles alongside turn 1 with nil replyMessageId.
	steerReqID := uuid.NewString()
	steered, err := h.orch.SendMessageFromAPI(context.Background(), SendMessageRequest{
		Text:            "steer now",
		ConversationID:  conversation.InboxConversationID,
		BusyPolicy:      BusyPolicySteer,
		RequestID:       steerReqID,
		StoreGeneration: scope.StoreGeneration,
	})
	require.NoError(t, err)
	assert.True(t, steered.Accepted)
	assert.Equal(t, "steer", steered.ResolvedPolicy)
	assert.Equal(t, "steered", steered.Resolution)

	// 4. BusyPolicySteer with structured responseFormat falls back with structured_output_requires_new_turn.
	structFallback, err := h.orch.SendMessageFromAPI(context.Background(), SendMessageRequest{
		Text:           "structured steer",
		ConversationID: conversation.InboxConversationID,
		BusyPolicy:     BusyPolicySteer,
		ResponseFormat: mustRawJSON(t, map[string]any{
			"type": "json_schema",
			"schema": map[string]any{
				"type":                 "object",
				"properties":           map[string]any{"ok": map[string]any{"type": "boolean"}},
				"required":             []string{"ok"},
				"additionalProperties": false,
			},
		}),
	})
	require.NoError(t, err)
	assert.True(t, structFallback.Accepted)
	assert.Equal(t, "queue", structFallback.ResolvedPolicy)
	assert.Equal(t, "queued", structFallback.Resolution)
	assert.Equal(t, "structured_output_requires_new_turn", structFallback.FallbackReason)

	// Remove that structured turn so later drain doesn't fail validation on fake plain reply.
	liveBefore, err := h.orch.GetLiveState(conversation.InboxConversationID)
	require.NoError(t, err)
	require.Equal(t, 1, liveBefore.QueuedTurns)

	// Neither does it join the running turn when the user asks for that later.
	steersBefore := len(h.strat.getSteerCalls())
	_, err = h.orch.UpdateQueuedTurn(context.Background(), conversation.InboxConversationID, liveBefore.Queue[0].ID, QueueUpdateRequest{
		Policy: BusyPolicySteer,
	})
	require.NoError(t, err)
	assert.Len(t, h.strat.getSteerCalls(), steersBefore)
	liveBefore, err = h.orch.GetLiveState(conversation.InboxConversationID)
	require.NoError(t, err)
	require.Equal(t, 1, liveBefore.QueuedTurns)
	assert.Equal(t, "queue", liveBefore.Queue[0].Policy)

	delRes, err := h.orch.DeleteQueuedTurn(context.Background(), conversation.InboxConversationID, liveBefore.Queue[0].ID)
	require.NoError(t, err)
	assert.True(t, delRes.Removed)

	// 5. BusyPolicySteer with SteerQueued -> steer_queued.
	mu.Lock()
	steerMode = provider.SteerQueued
	mu.Unlock()
	steerQueuedID := uuid.NewString()
	sqRes, err := h.orch.SendMessageFromAPI(context.Background(), SendMessageRequest{
		Text:            "fallback queued steer",
		ConversationID:  conversation.InboxConversationID,
		BusyPolicy:      BusyPolicySteer,
		RequestID:       steerQueuedID,
		StoreGeneration: scope.StoreGeneration,
	})
	require.NoError(t, err)
	assert.True(t, sqRes.Accepted)
	assert.Equal(t, "queued", sqRes.Resolution)
	assert.Equal(t, "steer_queued", sqRes.FallbackReason)

	// 6. BusyPolicySteer with attachment when !SupportsSteerContent -> steer_unsupported_content.
	docName, err := h.uploadsSvc.SaveFileFromBuffer([]byte("hello"), "text/plain", conversation.InboxConversationID, "note.txt")
	require.NoError(t, err)
	h.strat.mu.Lock()
	h.strat.supportsSteerContent = false
	h.strat.mu.Unlock()
	unsupContent, err := h.orch.SendMessageFromAPI(context.Background(), SendMessageRequest{
		Text:                "with doc",
		ConversationID:      conversation.InboxConversationID,
		AttachmentFilenames: []string{docName},
		BusyPolicy:          BusyPolicySteer,
	})
	require.NoError(t, err)
	assert.True(t, unsupContent.Accepted)
	assert.Equal(t, "steer_unsupported_content", unsupContent.FallbackReason)

	// 7. BusyPolicySteer when !SupportsSteer -> steer_unsupported.
	h.strat.mu.Lock()
	h.strat.supportsSteer = false
	h.strat.mu.Unlock()
	unsupSteer, err := h.orch.SendMessageFromAPI(context.Background(), SendMessageRequest{
		Text:           "unsupported steer",
		ConversationID: conversation.InboxConversationID,
		BusyPolicy:     BusyPolicySteer,
	})
	require.NoError(t, err)
	assert.True(t, unsupSteer.Accepted)
	assert.Equal(t, "steer_unsupported", unsupSteer.FallbackReason)

	// 8. BusyPolicySteer with SteerOutcomeUnknown on identified request -> REQUEST_OUTCOME_UNKNOWN.
	h.strat.mu.Lock()
	h.strat.supportsSteer = true
	h.strat.mu.Unlock()
	mu.Lock()
	steerMode = provider.SteerOutcomeUnknown
	mu.Unlock()
	unknownID := uuid.NewString()
	unkRes, err := h.orch.SendMessageFromAPI(context.Background(), SendMessageRequest{
		Text:            "unknown steer",
		ConversationID:  conversation.InboxConversationID,
		BusyPolicy:      BusyPolicySteer,
		RequestID:       unknownID,
		StoreGeneration: scope.StoreGeneration,
	})
	require.NoError(t, err)
	assert.False(t, unkRes.Accepted)
	assert.Equal(t, "REQUEST_OUTCOME_UNKNOWN", unkRes.Error)

	// 9. Ordinary BusyPolicyQueue with identified request gets replyMessageId when drained!
	queuedID := uuid.NewString()
	qRes, err := h.orch.SendMessageFromAPI(context.Background(), SendMessageRequest{
		Text:            "queued turn with reply",
		ConversationID:  conversation.InboxConversationID,
		BusyPolicy:      BusyPolicyQueue,
		RequestID:       queuedID,
		StoreGeneration: scope.StoreGeneration,
	})
	require.NoError(t, err)
	assert.True(t, qRes.Accepted)
	assert.Equal(t, "queue", qRes.ResolvedPolicy)
	assert.Equal(t, "queued", qRes.Resolution)

	// Release turn 1 and let queue drain.
	release1()
	bundle := h.convMgr.Get(conversation.InboxConversationID)
	waitForCondition(t, 5*time.Second, "all queued turns drained", func() bool {
		st, ok := bundle.MessageStore.GetCommittedRequestState(queuedID, scope.StoreGeneration)
		return ok && st.ExecutionState == "completed" && !h.orch.IsProcessing()
	})

	// Steered request settled as completed WITHOUT replyMessageId.
	stSteer, ok := bundle.MessageStore.GetCommittedRequestState(steerReqID, scope.StoreGeneration)
	require.True(t, ok)
	assert.Equal(t, "completed", stSteer.ExecutionState)
	assert.Nil(t, stSteer.ReplyMessageID)

	// Queued fallback from attempted steer also settles as completed WITHOUT replyMessageId (promoting=true).
	stFallback, ok := bundle.MessageStore.GetCommittedRequestState(steerQueuedID, scope.StoreGeneration)
	require.True(t, ok)
	assert.Equal(t, "completed", stFallback.ExecutionState)
	assert.Nil(t, stFallback.ReplyMessageID)

	// Pure queued turn settles as completed WITH its own replyMessageId!
	stQueued, ok := bundle.MessageStore.GetCommittedRequestState(queuedID, scope.StoreGeneration)
	require.True(t, ok)
	assert.Equal(t, "completed", stQueued.ExecutionState)
	assert.NotNil(t, stQueued.ReplyMessageID)
}

func TestQueueCRUD_DeleteUpdatePromoteSteerAndReorder(t *testing.T) {
	turn1Started := make(chan struct{})
	releaseTurn1 := make(chan struct{})
	var release1Once sync.Once
	release1 := func() { release1Once.Do(func() { close(releaseTurn1) }) }
	t.Cleanup(release1)
	var executed []string
	var mu sync.Mutex

	h := newTestHarness(t, func(s *fakeStrategy) {
		s.executeFn = func(ctx context.Context, prompt, model string, onChunk func(string), cb *provider.StreamingCallbacks, systemPrompt string, opts *provider.RuntimeOptions) error {
			mu.Lock()
			executed = append(executed, prompt)
			n := len(executed)
			mu.Unlock()
			if n == 1 {
				close(turn1Started)
				<-releaseTurn1
			}
			onChunk("ok-" + itoa(n))
			return nil
		}
		s.steerFn = func(ctx context.Context, text string, queueFallback, reportUnknown bool) (provider.SteerResult, error) {
			return provider.SteerHandled, nil
		}
	})

	scope := h.orch.ResolveDeliveryScope(conversation.InboxConversationID, true)
	_, err := h.orch.SendMessageFromAPI(context.Background(), SendMessageRequest{
		Text:            "active",
		ConversationID:  conversation.InboxConversationID,
		RequestID:       uuid.NewString(),
		StoreGeneration: scope.StoreGeneration,
	})
	require.NoError(t, err)
	<-turn1Started

	idA, idB, idC, idD := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	for _, item := range []struct{ id, text string }{
		{idA, "turn-A"},
		{idB, "turn-B"},
		{idC, "turn-C"},
		{idD, "turn-D"},
	} {
		r, err := h.orch.SendMessageFromAPI(context.Background(), SendMessageRequest{
			Text:            item.text,
			ConversationID:  conversation.InboxConversationID,
			BusyPolicy:      BusyPolicyQueue,
			RequestID:       item.id,
			StoreGeneration: scope.StoreGeneration,
		})
		require.NoError(t, err)
		require.True(t, r.Accepted)
	}

	live, err := h.orch.GetLiveState(conversation.InboxConversationID)
	require.NoError(t, err)
	require.Len(t, live.Queue, 4)

	// Delete turn-B by base-10 index ("1") and verify its durable request becomes outcome_unknown.
	delRes, err := h.orch.DeleteQueuedTurn(context.Background(), conversation.InboxConversationID, "1")
	require.NoError(t, err)
	assert.True(t, delRes.Removed)
	assert.Equal(t, idB, delRes.MessageID)

	replayDeleted, err := h.orch.SendMessageFromAPI(context.Background(), SendMessageRequest{
		Text:            "turn-B",
		ConversationID:  conversation.InboxConversationID,
		BusyPolicy:      BusyPolicyQueue,
		RequestID:       idB,
		StoreGeneration: scope.StoreGeneration,
	})
	require.NoError(t, err)
	assert.False(t, replayDeleted.Accepted)
	assert.Equal(t, "REQUEST_OUTCOME_UNKNOWN", replayDeleted.Error)

	// Update turn-A text in place.
	live, err = h.orch.GetLiveState(conversation.InboxConversationID)
	require.NoError(t, err)
	require.Len(t, live.Queue, 3) // A, C, D
	updRes, err := h.orch.UpdateQueuedTurn(context.Background(), conversation.InboxConversationID, live.Queue[0].ID, QueueUpdateRequest{
		Text: "turn-A-edited",
	})
	require.NoError(t, err)
	assert.True(t, updRes.Updated)

	// Promote turn-D to steer -> SteerHandled removes it from queue immediately.
	promoRes, err := h.orch.UpdateQueuedTurn(context.Background(), conversation.InboxConversationID, live.Queue[2].ID, QueueUpdateRequest{
		Policy: BusyPolicySteer,
	})
	require.NoError(t, err)
	assert.True(t, promoRes.Updated)
	require.NotNil(t, promoRes.QueueCount)
	assert.Equal(t, 2, *promoRes.QueueCount)

	// Reorder remaining [A-edited, C] -> [C, A-edited] with duplicate C ID deduplicated.
	live, err = h.orch.GetLiveState(conversation.InboxConversationID)
	require.NoError(t, err)
	require.Len(t, live.Queue, 2)
	idTurnA := live.Queue[0].ID
	idTurnC := live.Queue[1].ID
	reordRes, err := h.orch.ReorderQueue(context.Background(), conversation.InboxConversationID, []string{idTurnC, idTurnC, idTurnA})
	require.NoError(t, err)
	assert.True(t, reordRes.Reordered)

	release1()
	waitForCondition(t, 5*time.Second, "reordered turns executed", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(executed) == 3 && !h.orch.IsProcessing()
	})

	mu.Lock()
	defer mu.Unlock()
	assert.Contains(t, executed[1], "turn-C")
	assert.Contains(t, executed[2], "turn-A-edited")
}

func TestModeTriggerStreaming_InlineAndLeadingStrip(t *testing.T) {
	h := newTestHarness(t, func(s *fakeStrategy) {
		s.executeFn = func(ctx context.Context, prompt, model string, onChunk func(string), cb *provider.StreamingCallbacks, systemPrompt string, opts *provider.RuntimeOptions) error {
			// Emit leading mode marker + inline mode trigger split across chunks.
			onChunk("[MODE]Exploring...[/MODE]\n")
			onChunk("Plan ready. [MO")
			onChunk("DE:BU")
			onChunk("ILD] Starting work.")
			return nil
		}
	})

	// Start in Exploring... mode so [MODE:BUILD] switches to Building...
	h.orch.SetAgentMode(types.DefaultAgentMode)

	sess, err := h.orch.SessionRegistry().Create(conversation.InboxConversationID, true)
	require.NoError(t, err)
	sub := sess.Subscribe(64)
	defer sub.Unsubscribe()

	_, err = h.orch.SendMessageFromAPI(context.Background(), SendMessageRequest{
		Text:           "switch mode please",
		ConversationID: conversation.InboxConversationID,
	})
	require.NoError(t, err)

	_, events := waitForEvent(t, sub, types.WSEventStreamEnd, 5*time.Second)

	assert.Equal(t, types.AgentModes["build"], h.orch.GetAgentMode())

	// Verify agent_mode_updated("Building...") was broadcast and visible chunks have no [MODE:BUILD].
	sawModeUpdated := false
	combinedChunks := ""
	for _, ev := range events {
		if ev.Type == types.WSEventAgentModeUpdated && ev.Data["mode"] == types.AgentModes["build"] {
			sawModeUpdated = true
		}
		if ev.Type == types.WSEventStreamChunk {
			if txt, ok := ev.Data["text"].(string); ok {
				combinedChunks += txt
			}
		}
	}
	assert.True(t, sawModeUpdated)
	assert.NotContains(t, combinedChunks, "[MODE:BUILD]")

	// Saved assistant message strips leading [MODE]Exploring...[/MODE] too.
	bundle := h.convMgr.Get(conversation.InboxConversationID)
	msgs := bundle.MessageStore.All()
	require.GreaterOrEqual(t, len(msgs), 2)
	last := msgs[len(msgs)-1]
	assert.Equal(t, "assistant", last.Role)
	assert.Equal(t, "Plan ready.  Starting work.", last.Body)
	assert.Equal(t, last.Body, combinedChunks)
}

func TestModeExamplesRemainInStreamAndHistoryWithoutSwitchingAgent(t *testing.T) {
	const reply = "Use `[MODE:BUILD]` outside code.\n~~~~\n[MODE:CASTING]\n~~~~"
	h := newTestHarness(t, func(s *fakeStrategy) {
		s.executeFn = func(ctx context.Context, prompt, model string, onChunk func(string), cb *provider.StreamingCallbacks, systemPrompt string, opts *provider.RuntimeOptions) error {
			for i := range len(reply) {
				onChunk(reply[i : i+1])
			}
			return nil
		}
	})
	startMode := h.orch.GetAgentMode()
	sess, err := h.orch.SessionRegistry().Create(conversation.InboxConversationID, true)
	require.NoError(t, err)
	sub := sess.Subscribe(128)
	defer sub.Unsubscribe()
	_, err = h.orch.SendMessageFromAPI(context.Background(), SendMessageRequest{
		Text:           "show a mode example",
		ConversationID: conversation.InboxConversationID,
	})
	require.NoError(t, err)
	_, events := waitForEvent(t, sub, types.WSEventStreamEnd, 5*time.Second)
	var streamed string
	for _, ev := range events {
		require.NotEqual(t, types.WSEventAgentModeUpdated, ev.Type)
		if ev.Type == types.WSEventStreamChunk {
			streamed += ev.Data["text"].(string)
		}
	}
	require.Equal(t, startMode, h.orch.GetAgentMode())
	require.Equal(t, reply, streamed)
	msgs := h.convMgr.Get(conversation.InboxConversationID).MessageStore.All()
	require.GreaterOrEqual(t, len(msgs), 2)
	require.Equal(t, reply, msgs[len(msgs)-1].Body)
}

func TestStructuredOutput_ValidInvalidUnsupportedAndInterrupted(t *testing.T) {
	schema := mustRawJSON(t, map[string]any{
		"type": "json_schema",
		"schema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"answer": map[string]any{"type": "string"},
				"score":  map[string]any{"type": "integer"},
			},
			"required":             []string{"answer", "score"},
			"additionalProperties": false,
		},
	})

	// 1. Unsupported provider -> STRUCTURED_OUTPUT_UNSUPPORTED.
	t.Run("unsupported strategy", func(t *testing.T) {
		h := newTestHarness(t, func(s *fakeStrategy) { s.supportsStructured = false })
		res, err := h.orch.SendMessageFromAPI(context.Background(), SendMessageRequest{
			Text:           "json please",
			ConversationID: conversation.InboxConversationID,
			ResponseFormat: schema,
		})
		require.NoError(t, err)
		assert.False(t, res.Accepted)
		assert.Equal(t, types.ErrCodeStructuredOutputUnsupported, res.Error)
	})

	// 2. Valid structured output suppresses prose, strips announcedMode, emits single JSON chunk + structured_output event.
	t.Run("valid structured output", func(t *testing.T) {
		h := newTestHarness(t, func(s *fakeStrategy) {
			s.executeFn = func(ctx context.Context, prompt, model string, onChunk func(string), cb *provider.StreamingCallbacks, systemPrompt string, opts *provider.RuntimeOptions) error {
				onChunk("some noisy prose that must not leak")
				if cb != nil && cb.OnStructuredOutput != nil {
					cb.OnStructuredOutput(map[string]any{
						"answer": "42",
						"score":  100,
					})
				}
				return nil
			}
		})

		sess, err := h.orch.SessionRegistry().Create(conversation.InboxConversationID, true)
		require.NoError(t, err)
		sub := sess.Subscribe(64)
		defer sub.Unsubscribe()

		scope := h.orch.ResolveDeliveryScope(conversation.InboxConversationID, true)
		reqID := uuid.NewString()
		res, err := h.orch.SendMessageFromAPI(context.Background(), SendMessageRequest{
			Text:            "give structured json",
			ConversationID:  conversation.InboxConversationID,
			RequestID:       reqID,
			StoreGeneration: scope.StoreGeneration,
			ResponseFormat:  schema,
		})
		require.NoError(t, err)
		require.True(t, res.Accepted)

		_, events := waitForEvent(t, sub, types.WSEventStreamEnd, 5*time.Second)

		var chunks []string
		var sawStructured bool
		for _, ev := range events {
			if ev.Type == types.WSEventStreamChunk {
				chunks = append(chunks, ev.Data["text"].(string))
			}
			if ev.Type == types.WSEventStructuredOutput {
				sawStructured = true
			}
		}
		require.Len(t, chunks, 1)
		assert.NotContains(t, chunks[0], "noisy prose")
		assert.JSONEq(t, `{"answer":"42","score":100}`, chunks[0])
		assert.True(t, sawStructured)

		bundle := h.convMgr.Get(conversation.InboxConversationID)
		st, ok := bundle.MessageStore.GetCommittedRequestState(reqID, scope.StoreGeneration)
		require.True(t, ok)
		assert.Equal(t, "completed", st.ExecutionState)
		require.NotNil(t, st.ReplyMessageID)
		msg, exists := bundle.MessageStore.GetByID(*st.ReplyMessageID)
		require.True(t, exists)
		assert.NotNil(t, msg.StructuredOutput)
	})

	// 3. Invalid structured output -> STRUCTURED_OUTPUT_INVALID error, no assistant message, failed request.
	t.Run("invalid structured output saves no assistant message", func(t *testing.T) {
		h := newTestHarness(t, func(s *fakeStrategy) {
			s.executeFn = func(ctx context.Context, prompt, model string, onChunk func(string), cb *provider.StreamingCallbacks, systemPrompt string, opts *provider.RuntimeOptions) error {
				if cb != nil && cb.OnStructuredOutput != nil {
					cb.OnStructuredOutput(map[string]any{"answer": "missing score"})
				}
				return nil
			}
		})

		sess, err := h.orch.SessionRegistry().Create(conversation.InboxConversationID, true)
		require.NoError(t, err)
		sub := sess.Subscribe(64)
		defer sub.Unsubscribe()

		scope := h.orch.ResolveDeliveryScope(conversation.InboxConversationID, true)
		reqID := uuid.NewString()
		_, err = h.orch.SendMessageFromAPI(context.Background(), SendMessageRequest{
			Text:            "give bad json",
			ConversationID:  conversation.InboxConversationID,
			RequestID:       reqID,
			StoreGeneration: scope.StoreGeneration,
			ResponseFormat:  schema,
		})
		require.NoError(t, err)

		errEv, _ := waitForEvent(t, sub, types.WSEventError, 5*time.Second)
		assert.Equal(t, types.ErrCodeStructuredOutputInvalid, errEv.Data["code"])

		bundle := h.convMgr.Get(conversation.InboxConversationID)
		waitForCondition(t, 5*time.Second, "invalid structured request failed", func() bool {
			st, ok := bundle.MessageStore.GetCommittedRequestState(reqID, scope.StoreGeneration)
			return ok && st.ExecutionState == "failed"
		})
		for _, m := range bundle.MessageStore.All() {
			assert.NotEqual(t, "assistant", m.Role)
		}
	})

	// 4. Interrupted structured output -> STRUCTURED_OUTPUT_INTERRUPTED error, no assistant message.
	t.Run("interrupted structured output", func(t *testing.T) {
		h := newTestHarness(t, func(s *fakeStrategy) {
			s.executeFn = func(ctx context.Context, prompt, model string, onChunk func(string), cb *provider.StreamingCallbacks, systemPrompt string, opts *provider.RuntimeOptions) error {
				onChunk("ignored prose")
				return provider.ErrInterrupted
			}
		})

		sess, err := h.orch.SessionRegistry().Create(conversation.InboxConversationID, true)
		require.NoError(t, err)
		sub := sess.Subscribe(64)
		defer sub.Unsubscribe()

		_, err = h.orch.SendMessageFromAPI(context.Background(), SendMessageRequest{
			Text:           "interrupt json",
			ConversationID: conversation.InboxConversationID,
			ResponseFormat: schema,
		})
		require.NoError(t, err)

		errEv, _ := waitForEvent(t, sub, types.WSEventError, 5*time.Second)
		assert.Equal(t, types.ErrCodeStructuredOutputInterrupted, errEv.Data["code"])
		bundle := h.convMgr.Get(conversation.InboxConversationID)
		waitForCondition(t, 5*time.Second, "not processing", func() bool { return !h.orch.IsProcessing() })
		for _, m := range bundle.MessageStore.All() {
			assert.NotEqual(t, "assistant", m.Role)
		}
	})

	// 5. RejectedReceiptCache 1000-entry eviction verified directly.
	t.Run("rejected receipt cache bounds at 1000", func(t *testing.T) {
		cache := stores.NewRejectedReceiptCache(1000)
		for i := 0; i < 1005; i++ {
			cache.Record("id-"+itoa(i), "fp-"+itoa(i), types.StoredApiRequestOutcome{Accepted: false, Error: "Uploaded file not found"})
		}
		assert.Equal(t, 1000, cache.Len())
		_, okOld, errOld := cache.Check("id-0", "fp-0")
		require.NoError(t, errOld)
		assert.False(t, okOld)
		_, okNew, errNew := cache.Check("id-1004", "fp-1004")
		require.NoError(t, errNew)
		assert.True(t, okNew)
	})
}

func TestForksDoNotShadowTheOriginalDelivery(t *testing.T) {
	h := newTestHarness(t)
	ctx := context.Background()
	original, err := h.convMgr.Create("Original")
	require.NoError(t, err)
	id := uuid.NewString()
	store := h.convMgr.Get(original.ID).MessageStore
	gen, err := store.DeliveryGeneration()
	require.NoError(t, err)
	send := SendMessageRequest{RequestID: id, Text: "remember this", ConversationID: original.ID, StoreGeneration: gen, BusyPolicy: BusyPolicyQueue}
	fp, err := stores.RequestFingerprint(send.Text, original.ID, nil, nil, "queue", nil)
	require.NoError(t, err)
	seed := func(target *stores.MessageStore, conv, generation string) {
		t.Helper()
		_, err := target.Add(stores.AddMessageOptions{Role: "user", Body: send.Text, Request: &stores.RequestAddition{ID: id, Metadata: types.StoredApiRequest{
			StoreGeneration: generation, State: "completed", Text: send.Text, ConversationID: conv, Fingerprint: fp, BusyPolicy: "queue",
		}}})
		require.NoError(t, err)
		require.NoError(t, target.SaveRequestOutcome(id, types.StoredApiRequestOutcome{Accepted: true, ConversationID: conv, MessageID: id, ExecutionState: "completed"}))
	}
	seed(store, original.ID, gen)
	check := func(req SendMessageRequest, wantErr string) {
		t.Helper()
		res, err := h.orch.SendMessageFromAPI(ctx, req)
		require.NoError(t, err)
		require.Equal(t, wantErr, res.Error)
		require.Equal(t, wantErr == "", res.Accepted)
		if wantErr == "" {
			require.Equal(t, id, res.MessageID)
			require.Equal(t, "completed", res.ExecutionState)
			require.Equal(t, original.ID, res.ConversationID)
		}
		require.Len(t, store.All(), 1)
		require.Empty(t, h.strat.getExecuteCalls())
	}
	check(send, "")
	implicit := send
	implicit.ConversationID = ""
	check(implicit, "")
	invalidGeneration := implicit
	invalidGeneration.StoreGeneration = uuid.NewString()
	check(invalidGeneration, "STORE_GENERATION_CHANGED")
	parent := original.ID
	for range 2 {
		fork, err := h.orch.ForkConversation(ctx, parent)
		require.NoError(t, err)
		forkStore := h.convMgr.Get(fork.ID).MessageStore
		_, attributed := forkStore.GetRequestReceipt(id)
		require.False(t, attributed)
		require.Len(t, forkStore.All(), 1)
		for _, newest := range []string{fork.ID, original.ID} {
			require.Eventually(t, func() bool {
				h.convMgr.Touch(newest)
				order := h.convMgr.List()
				return order[0].ID == newest && order[0].LastMessageAt > order[1].LastMessageAt
			}, time.Second, time.Millisecond)
			check(send, "")
		}
		other := send
		other.ConversationID = fork.ID
		other.StoreGeneration, err = forkStore.DeliveryGeneration()
		require.NoError(t, err)
		check(other, "REQUEST_ID_CONFLICT")
		parent = fork.ID
	}
	changed := send
	changed.Text = "different"
	check(changed, "REQUEST_ID_CONFLICT")
	changed = send
	changed.StoreGeneration = uuid.NewString()
	check(changed, "STORE_GENERATION_CHANGED")

	// Two attributed histories are ambiguous, even if a stale import kept the fingerprint.
	other, err := h.convMgr.Create("Another owner")
	require.NoError(t, err)
	otherStore := h.convMgr.Get(other.ID).MessageStore
	otherGen, err := otherStore.DeliveryGeneration()
	require.NoError(t, err)
	seed(otherStore, other.ID, otherGen)
	check(send, "REQUEST_ID_CONFLICT")
}

func TestQueueReorderRequiresTheOriginalPrefix(t *testing.T) {
	h := newTestHarness(t)
	sess, err := h.orch.SessionRegistry().Create(conversation.InboxConversationID, true)
	require.NoError(t, err)
	a := &QueuedAgentTurn{ID: "a", MessageID: "one"}
	b := &QueuedAgentTurn{ID: "b", MessageID: "two"}
	c := &QueuedAgentTurn{ID: "c", MessageID: "three"}
	sess.PushQueuedTurn(a)
	sess.PushQueuedTurn(b)
	before := sess.QueuedTurnsSnapshot()
	// An unrelated enqueue may finish while the caller builds its permutation.
	sess.PushQueuedTurn(c)
	require.True(t, h.orch.tryLockQueuePrefix(sess, before))
	require.False(t, h.orch.tryLockQueuedTurn(sess, b))
	sess.ReplaceQueuedTurnsPrefix([]*QueuedAgentTurn{b, a})
	h.orch.unlockQueueTurns(before)
	require.Equal(t, []*QueuedAgentTurn{b, a, c}, sess.QueuedTurnsSnapshot())
	require.False(t, h.orch.tryLockQueuePrefix(sess, before), "another reorder won")

	before = sess.QueuedTurnsSnapshot()
	require.True(t, sess.RemoveQueuedTurn(a))
	require.False(t, h.orch.tryLockQueuePrefix(sess, before), "cannot revive a cancelled turn")
	sess.PushQueuedTurn(&QueuedAgentTurn{ID: "a", MessageID: "one"})
	require.False(t, h.orch.tryLockQueuePrefix(sess, before), "matching IDs do not prove identity")
	before = sess.QueuedTurnsSnapshot()
	require.Same(t, b, sess.ShiftQueuedTurn())
	require.False(t, h.orch.tryLockQueuePrefix(sess, before), "cannot requeue a running turn")
	require.True(t, h.orch.tryLockQueuedTurn(sess, c), "failed reorders must release every reservation")
	h.orch.unlockQueueTurn(c)
}

func TestShutdownInterruptsOnlyActiveTurnAndLeavesQueuePending(t *testing.T) {
	started, stopped := make(chan struct{}, 1), make(chan struct{})
	var once sync.Once
	stop := func() { once.Do(func() { close(stopped) }) }
	h := newTestHarness(t, func(s *fakeStrategy) {
		s.interruptFn = stop
		s.executeFn = func(ctx context.Context, prompt, model string, onChunk func(string), cb *provider.StreamingCallbacks, systemPrompt string, opts *provider.RuntimeOptions) error {
			started <- struct{}{}
			<-stopped
			return provider.ErrInterrupted
		}
	})
	defer stop()
	id := conversation.InboxConversationID
	scope := h.orch.ResolveDeliveryScope(id, true)
	send := func(text string) APISendResult {
		t.Helper()
		res, err := h.orch.SendMessageFromAPI(context.Background(), SendMessageRequest{Text: text, ConversationID: id, RequestID: uuid.NewString(), StoreGeneration: scope.StoreGeneration, BusyPolicy: BusyPolicyQueue})
		require.NoError(t, err)
		return res
	}
	require.True(t, send("running").Accepted)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("turn never started")
	}
	next := send("later")
	require.True(t, next.Accepted)
	require.Equal(t, "pending", next.ExecutionState)
	h.orch.BeginShutdown()
	h.orch.BeginShutdown()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("provider not interrupted")
	}
	h.orch.WaitForBackgroundTasks()
	late := send("too late")
	require.False(t, late.Accepted)
	require.Equal(t, types.ErrorCodeAgentBusy, late.Error)
	require.Len(t, h.strat.getExecuteCalls(), 1)
	store := h.convMgr.Get(id).MessageStore
	current, ok := store.GetCommittedRequestState(next.MessageID, scope.StoreGeneration, id)
	require.True(t, ok)
	require.Equal(t, "pending", current.ExecutionState)
}

func TestScheduledDeliveryTabClosesDuringAuthentication(t *testing.T) {
	for _, authenticated := range []bool{false, true} {
		t.Run(map[bool]string{true: "accepted", false: "denied"}[authenticated], func(t *testing.T) {
			h := newTestHarness(t)
			scope := h.orch.ResolveDeliveryScope(conversation.InboxConversationID, true)
			require.True(t, scope.Accepted)
			tab, err := h.orch.sessions.Create(conversation.InboxConversationID, true)
			require.NoError(t, err)
			h.strat.mu.Lock()
			h.strat.checkAuthFn = func(context.Context) (bool, error) {
				h.orch.sessions.Detach(tab.SessionID)
				return authenticated, nil
			}
			h.strat.mu.Unlock()
			req := SendMessageRequest{
				Text: "survives tab close", ConversationID: conversation.InboxConversationID,
				RequestID: uuid.NewString(), StoreGeneration: scope.StoreGeneration,
			}
			res, err := h.orch.SendMessageFromAPI(context.Background(), req)
			require.NoError(t, err)
			if authenticated {
				require.True(t, res.Accepted, res.Error)
				bundle := h.convMgr.Get(conversation.InboxConversationID)
				waitForCondition(t, 5*time.Second, "request completed", func() bool {
					st, ok := bundle.MessageStore.GetCommittedRequestState(req.RequestID, scope.StoreGeneration)
					return ok && st.ExecutionState == "completed"
				})
				replay, err := h.orch.SendMessageFromAPI(context.Background(), req)
				require.NoError(t, err)
				require.Equal(t, "completed", replay.ExecutionState)
				require.Len(t, h.strat.getExecuteCalls(), 1)
			} else {
				require.False(t, res.Accepted)
				require.Equal(t, types.ErrorCodeNeedAuth, res.Error)
				require.Empty(t, h.strat.getExecuteCalls())
			}
			waitForCondition(t, 5*time.Second, "detached session released", tab.IsDestroyed)
		})
	}
}

func TestImplicitQueueRejectsRetiringConversationBeforePreparation(t *testing.T) {
	h := newTestHarness(t)
	conv, err := h.convMgr.Create("retiring")
	require.NoError(t, err)
	sess, err := h.orch.sessions.Create(conv.ID, true)
	require.NoError(t, err)
	sess.SetProcessing(true, nil)
	defer sess.SetProcessing(false, nil)
	var result APISendResult
	var sendErr error
	called := false
	deleted := h.convMgr.Delete(conv.ID, func() {
		called = true
		result, sendErr = h.orch.SendMessageFromAPI(t.Context(), SendMessageRequest{Text: "follow up", BusyPolicy: BusyPolicyQueue})
	})
	require.True(t, deleted)
	require.True(t, called)
	require.NoError(t, sendErr)
	require.False(t, result.Accepted)
	require.Equal(t, "Conversation not found", result.Error)
	require.Zero(t, sess.QueuePreparations())
	require.Empty(t, h.convMgr.Get(conversation.InboxConversationID).MessageStore.All())
}

func TestModeChunkSettlementPublishesAndStoresTheSameText(t *testing.T) {
	for _, tc := range []struct {
		name, first, second, want string
		interrupt                 bool
	}{
		{"leading marker", "[MODE:BUILD", "ING] Ready", "Ready", false},
		{"interrupted with announcement", "[MODE:BUILD]", " Use RAM", "Use RAM", true},
		{"wrapped leading announcement", "**[MODE]Exploring...", "[/MODE]**\n\nReady", "Ready", false},
		{"several announcements", "[MODE:BUILD]  \n[M", "ODE:CASTING] Answer", "Answer", false},
		{"longer marker", "Now [MODE:BUILD", "ING] Ready", "Now  Ready", false},
		{"interrupted with partial marker", "Use RAM and [MO", "", "Use RAM and [MO", true},
		{"interrupted word", "Use RAM", "", "Use RAM", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHarness(t, func(s *fakeStrategy) {
				s.executeFn = func(_ context.Context, _, _ string, chunk func(string), _ *provider.StreamingCallbacks, _ string, _ *provider.RuntimeOptions) error {
					chunk(tc.first)
					chunk(tc.second)
					if tc.interrupt {
						return provider.ErrInterrupted
					}
					return nil
				}
			})
			const id = conversation.InboxConversationID
			sess, err := h.orch.SessionRegistry().Create(id, true)
			require.NoError(t, err)
			sub := sess.Subscribe(64)
			defer sub.Unsubscribe()
			req := SendMessageRequest{Text: "test", ConversationID: id, RequestID: uuid.NewString(), StoreGeneration: h.orch.ResolveDeliveryScope(id, true).StoreGeneration}
			_, err = h.orch.SendMessageFromAPI(context.Background(), req)
			require.NoError(t, err)
			_, events := waitForEvent(t, sub, types.WSEventStreamEnd, 5*time.Second)
			var live string
			for _, event := range events {
				if event.Type == types.WSEventStreamChunk {
					live += event.Data["text"].(string)
				}
			}
			assert.Equal(t, tc.want, live)
			store := h.convMgr.Get(id).MessageStore
			msgs := store.All()
			require.Len(t, msgs, 2)
			require.Equal(t, tc.want, msgs[1].Body)
			state := "completed"
			if tc.interrupt {
				state = "failed"
			}
			waitForCondition(t, 5*time.Second, state, func() bool {
				receipt, ok := store.GetCommittedRequestState(req.RequestID, req.StoreGeneration)
				return ok && receipt.ExecutionState == state
			})
		})
	}
}

func TestStructuredOutputValidatesTheActualPublishedValue(t *testing.T) {
	const raw = "[MODE:BUILD] Go"
	for _, constraint := range []string{"minLength", "const", "unrestricted"} {
		t.Run(constraint, func(t *testing.T) {
			text := map[string]any{"type": "string"}
			switch constraint {
			case "minLength":
				text["minLength"] = 10
			case "const":
				text["const"] = raw
			}
			format := mustRawJSON(t, map[string]any{"type": "json_schema", "schema": map[string]any{
				"type": "object", "additionalProperties": false,
				"properties": map[string]any{"version": map[string]any{"type": "integer"}, "text": text, "a2uiMessages": map[string]any{"type": "array", "items": map[string]any{"type": "object"}}},
				"required":   []string{"version", "text", "a2uiMessages"},
			}})
			payload := map[string]any{"version": float64(2), "text": raw, "a2uiMessages": []any{}}
			validator, err := types.CompileResponseFormat(format)
			require.NoError(t, err)
			require.NoError(t, validator.Validate(payload))
			h := newTestHarness(t, func(s *fakeStrategy) {
				s.executeFn = func(_ context.Context, _, _ string, _ func(string), cb *provider.StreamingCallbacks, _ string, _ *provider.RuntimeOptions) error {
					cb.OnStructuredOutput(payload)
					return nil
				}
			})
			const id = conversation.InboxConversationID
			sess, err := h.orch.SessionRegistry().Create(id, true)
			require.NoError(t, err)
			sub := sess.Subscribe(64)
			defer sub.Unsubscribe()
			req := SendMessageRequest{Text: "answer", ConversationID: id, ResponseFormat: format, RequestID: uuid.NewString(), StoreGeneration: h.orch.ResolveDeliveryScope(id, true).StoreGeneration}
			res, err := h.orch.SendMessageFromAPI(context.Background(), req)
			require.NoError(t, err)
			require.True(t, res.Accepted)
			store := h.convMgr.Get(id).MessageStore
			waitForCondition(t, 5*time.Second, "receipt settled", func() bool {
				receipt, ok := store.GetCommittedRequestState(req.RequestID, req.StoreGeneration)
				return ok && (receipt.ExecutionState == "completed" || receipt.ExecutionState == "failed") && !h.orch.IsProcessing()
			})
			receipt, _ := store.GetCommittedRequestState(req.RequestID, req.StoreGeneration)
			var chunks, outputs, invalid int
			for _, event := range drainEvents(sub, 10*time.Millisecond) {
				switch event.Type {
				case types.WSEventStreamChunk:
					chunks++
				case types.WSEventStructuredOutput:
					outputs++
					assert.NoError(t, validator.Validate(event.Data["output"]))
				case types.WSEventError:
					if event.Data["code"] == types.ErrCodeStructuredOutputInvalid {
						invalid++
					}
				}
			}
			if constraint != "unrestricted" {
				require.Equal(t, "failed", receipt.ExecutionState)
				require.Equal(t, 1, invalid)
				require.Zero(t, chunks+outputs)
				require.Nil(t, receipt.ReplyMessageID)
				require.Len(t, store.All(), 1)
				return
			}
			require.Equal(t, "completed", receipt.ExecutionState)
			require.Equal(t, 1, chunks)
			require.Equal(t, 1, outputs)
			require.NotNil(t, receipt.ReplyMessageID)
			msg, ok := store.GetByID(*receipt.ReplyMessageID)
			require.True(t, ok)
			require.NoError(t, validator.Validate(msg.StructuredOutput))
			require.JSONEq(t, `{"version":2,"text":"Go","a2uiMessages":[]}`, msg.Body)
		})
	}
}

func TestModelAttributionFollowsProviderInvocationAcrossSharedSelectionChanges(t *testing.T) {
	started := make(chan string, 2)
	release := make(chan struct{})
	var once sync.Once
	finish := func() { once.Do(func() { close(release) }) }
	h := newTestHarness(t, func(s *fakeStrategy) {
		s.executeFn = func(ctx context.Context, _ string, model string, emit func(string), _ *provider.StreamingCallbacks, _ string, _ *provider.RuntimeOptions) error {
			started <- model
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-release:
			}
			emit("reply")
			return nil
		}
	})
	defer finish()
	const id = conversation.InboxConversationID
	require.NoError(t, h.orch.handleSetModel("original"))
	sess, err := h.orch.SessionRegistry().Create(id, true)
	require.NoError(t, err)
	other, err := h.orch.SessionRegistry().Create(conversation.DefaultConversationID, true)
	require.NoError(t, err)
	sub := sess.Subscribe(64)
	defer sub.Unsubscribe()
	store := h.convMgr.Get(id).MessageStore
	for n, want := range []string{"original", "next"} {
		req := SendMessageRequest{Text: "test", ConversationID: id, RequestID: uuid.NewString(), StoreGeneration: h.orch.ResolveDeliveryScope(id, true).StoreGeneration}
		res, err := h.orch.SendMessageFromAPI(context.Background(), req)
		require.NoError(t, err)
		require.True(t, res.Accepted)
		select {
		case model := <-started:
			require.Equal(t, want, model)
		case <-time.After(5 * time.Second):
			t.Fatal("provider did not start")
		}
		if n == 0 {
			require.NoError(t, h.orch.HandleClientMessage(other, WSClientMessage{Action: types.WSActionSetModel, Model: "next"}))
			require.Equal(t, "next", h.orch.EffectiveModel())
			finish()
		}
		end, events := waitForEvent(t, sub, types.WSEventStreamEnd, 5*time.Second)
		assert.Equal(t, want, end.Data["model"])
		receipt, ok := store.GetCommittedRequestState(req.RequestID, req.StoreGeneration)
		require.True(t, ok)
		require.NotNil(t, receipt.ReplyMessageID)
		reply, ok := store.GetByID(*receipt.ReplyMessageID)
		require.True(t, ok)
		assert.Equal(t, want, reply.Model)
		assert.Equal(t, reply.ActivityID, end.Data["activityId"])
		require.NotEmpty(t, reply.ActivityID)
		for _, ev := range events {
			if ev.Type == types.WSEventStreamStart {
				assert.Equal(t, want, ev.Data["model"])
			}
		}
		waitForCondition(t, 5*time.Second, "turn settled", func() bool { return !h.orch.IsProcessing() })
	}
}

func TestDeliveryValidatesEveryUploadBeforeRecordingOrStarting(t *testing.T) {
	for _, media := range []string{"document", "image"} {
		for _, text := range []string{"", "review both"} {
			t.Run(media+"/"+text, func(t *testing.T) {
				h := newTestHarness(t)
				id := conversation.InboxConversationID
				scope := h.orch.ResolveDeliveryScope(id, true)
				require.True(t, scope.Accepted)
				bundle := h.convMgr.Get(id)
				one, err := h.uploadsSvc.SaveFileFromBuffer([]byte("one"), "text/plain", id, "one.txt")
				require.NoError(t, err)
				two, err := h.uploadsSvc.SaveFileFromBuffer([]byte("two"), "text/plain", id, "two.txt")
				require.NoError(t, err)
				req := SendMessageRequest{Text: text, ConversationID: id, RequestID: uuid.NewString(), StoreGeneration: scope.StoreGeneration, AttachmentFilenames: []string{one, two}}
				if media == "image" {
					one, err = h.uploadsSvc.SaveImage("data:image/png;base64,b25l", id)
					require.NoError(t, err)
					req.Images = []string{one}
					req.AttachmentFilenames = []string{two}
				}
				source := h.uploadsSvc.GetPath(one, id)
				require.NotEmpty(t, source)
				require.NoError(t, os.Remove(source))
				send := func() APISendResult {
					r, err := h.orch.SendMessageFromAPI(context.Background(), req)
					require.NoError(t, err)
					return r
				}
				result := send()
				require.False(t, result.Accepted)
				require.Equal(t, "Uploaded file not found", result.Error)
				_, exists := bundle.MessageStore.GetByID(req.RequestID)
				require.False(t, exists)
				require.Empty(t, h.strat.getExecuteCalls())
				require.NoError(t, os.WriteFile(source, []byte("one"), 0600))
				retry := send()
				require.False(t, retry.Accepted)
				require.Equal(t, result.Error, retry.Error)
				require.Empty(t, h.strat.getExecuteCalls())

				req.RequestID = uuid.NewString()
				require.True(t, send().Accepted)
				waitForCondition(t, 5*time.Second, "both uploads reach provider", func() bool {
					state, ok := bundle.MessageStore.GetCommittedRequestState(req.RequestID, scope.StoreGeneration)
					return ok && state.ExecutionState == "completed" && !h.orch.IsProcessing()
				})
				saved, exists := bundle.MessageStore.GetByID(req.RequestID)
				require.True(t, exists)
				require.Equal(t, req.AttachmentFilenames, saved.AttachmentFilenames)
				require.Equal(t, req.Images, saved.ImageURLs)
				calls := h.strat.getExecuteCalls()
				require.Len(t, calls, 1)
				require.Contains(t, calls[0].Prompt, one)
				require.Contains(t, calls[0].Prompt, two)
				require.NoError(t, os.Remove(source))
				require.True(t, send().Accepted, "accepted receipts survive later file removal")
				require.Len(t, h.strat.getExecuteCalls(), 1)
			})
		}
	}
}

func TestFailedNewAdmissionRetryRunsOnceAfterStorageRecovers(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod cannot make a temporary directory unwritable to root")
	}
	calls := make(chan string, 4)
	h := newTestHarness(t, func(s *fakeStrategy) {
		s.executeFn = func(ctx context.Context, prompt, model string, onChunk func(string), cb *provider.StreamingCallbacks, systemPrompt string, opts *provider.RuntimeOptions) error {
			calls <- prompt
			onChunk("answer")
			return nil
		}
	})
	const conv = conversation.InboxConversationID
	scope := h.orch.ResolveDeliveryScope(conv, true)
	require.True(t, scope.Accepted)
	store := h.convMgr.Get(conv).MessageStore
	dir := filepath.Dir(store.StorePath())
	req := SendMessageRequest{Text: "test", ConversationID: conv, RequestID: uuid.NewString(), StoreGeneration: scope.StoreGeneration}
	require.NoError(t, os.Chmod(dir, 0500))
	defer os.Chmod(dir, 0700)
	result, err := h.orch.SendMessageFromAPI(context.Background(), req)
	require.True(t, err != nil || !result.Accepted)
	require.Empty(t, calls)
	_, ok := store.GetByID(req.RequestID)
	require.False(t, ok)
	require.False(t, store.PrepareDelivery(scope.StoreGeneration))
	require.NoError(t, os.Chmod(dir, 0700))
	retry, err := h.orch.SendMessageFromAPI(context.Background(), req)
	require.NoError(t, err)
	require.True(t, retry.Accepted, "%+v", retry)
	waitForCondition(t, 5*time.Second, "request completed", func() bool {
		state, ok := store.GetCommittedRequestState(req.RequestID, req.StoreGeneration)
		return ok && state.ExecutionState == "completed" && !h.orch.IsProcessing()
	})
	replay, err := h.orch.SendMessageFromAPI(context.Background(), req)
	require.NoError(t, err)
	require.True(t, replay.Accepted)
	require.Equal(t, "completed", replay.ExecutionState)
	require.Len(t, calls, 1)
}

func TestStructuredNumbersAcrossValidationPublicationReloadAndReplay(t *testing.T) {
	const output = `{"score":9007199254740993}`
	for _, tc := range []struct{ name, constraint, state string }{
		{"adjacent integer", `"const":9007199254740992`, "failed"},
		{"exact integer", `"const":9007199254740993`, "completed"},
		{"no constraint", `"type":"integer"`, "completed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			format := json.RawMessage(`{"type":"json_schema","schema":{"type":"object","properties":{"score":{` + tc.constraint + `}},"required":["score"]}}`)
			h := newTestHarness(t, func(s *fakeStrategy) {
				s.executeFn = func(_ context.Context, _, _ string, _ func(string), cb *provider.StreamingCallbacks, _ string, opts *provider.RuntimeOptions) error {
					value, err := types.ParseStructuredOutput(output)
					if err != nil {
						return err
					}
					cb.OnStructuredOutput(value)
					return nil
				}
			})
			const id = conversation.InboxConversationID
			sess, err := h.orch.SessionRegistry().Create(id, true)
			require.NoError(t, err)
			sub := sess.Subscribe(64)
			defer sub.Unsubscribe()
			store := h.convMgr.Get(id).MessageStore
			req := SendMessageRequest{Text: "score", ConversationID: id, ResponseFormat: format, RequestID: uuid.NewString(), StoreGeneration: h.orch.ResolveDeliveryScope(id, true).StoreGeneration}
			res, err := h.orch.SendMessageFromAPI(t.Context(), req)
			require.NoError(t, err)
			require.True(t, res.Accepted)
			waitForCondition(t, 5*time.Second, "settlement", func() bool {
				receipt, ok := store.GetCommittedRequestState(req.RequestID, req.StoreGeneration)
				return ok && (receipt.ExecutionState == "completed" || receipt.ExecutionState == "failed") && !h.orch.IsProcessing()
			})
			replay, err := h.orch.SendMessageFromAPI(t.Context(), req)
			require.NoError(t, err)
			require.Equal(t, tc.state, replay.ExecutionState)
			require.Len(t, h.strat.getExecuteCalls(), 1)
			var chunks, events []string
			for _, event := range drainEvents(sub, 10*time.Millisecond) {
				switch event.Type {
				case types.WSEventStreamChunk:
					chunks = append(chunks, event.Data["text"].(string))
				case types.WSEventStructuredOutput:
					events = append(events, string(mustRawJSON(t, event.Data["output"])))
				}
			}
			receipt, _ := store.GetCommittedRequestState(req.RequestID, req.StoreGeneration)
			require.Equal(t, tc.state, receipt.ExecutionState)
			if tc.state == "failed" {
				require.Nil(t, receipt.ReplyMessageID)
				require.Empty(t, chunks)
				require.Empty(t, events)
				require.Len(t, store.All(), 1)
				return
			}
			require.Equal(t, []string{output}, chunks)
			require.Equal(t, []string{output}, events)
			require.NotNil(t, receipt.ReplyMessageID)
			reopened := stores.NewMessageStore(stores.MessageStoreOptions{DataDir: filepath.Dir(store.StorePath())})
			defer reopened.Close()
			for _, history := range []*stores.MessageStore{store, reopened} {
				msg, ok := history.GetByID(*receipt.ReplyMessageID)
				require.True(t, ok)
				require.Equal(t, output, msg.Body)
				require.Equal(t, output, string(mustRawJSON(t, msg.StructuredOutput)))
			}
		})
	}
}

func TestFailedSettlementDoesNotReplayOrBlockTheNextRequest(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod cannot make a temporary directory unwritable to root")
	}
	calls := make(chan string, 4)
	finish := make(chan struct{})
	release := sync.OnceFunc(func() { close(finish) })
	defer release()
	h := newTestHarness(t, func(s *fakeStrategy) {
		s.executeFn = func(ctx context.Context, prompt, model string, onChunk func(string), cb *provider.StreamingCallbacks, systemPrompt string, opts *provider.RuntimeOptions) error {
			calls <- prompt
			select {
			case <-finish:
				onChunk("answer")
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	})
	const conv = conversation.InboxConversationID
	scope := h.orch.ResolveDeliveryScope(conv, true)
	require.True(t, scope.Accepted)
	store := h.convMgr.Get(conv).MessageStore
	dir := filepath.Dir(store.StorePath())
	first := SendMessageRequest{Text: "first", ConversationID: conv, RequestID: uuid.NewString(), StoreGeneration: scope.StoreGeneration}
	result, err := h.orch.SendMessageFromAPI(t.Context(), first)
	require.NoError(t, err)
	require.True(t, result.Accepted)
	waitForCondition(t, 5*time.Second, "provider started", func() bool { return len(calls) == 1 })
	require.NoError(t, os.Chmod(dir, 0500))
	defer os.Chmod(dir, 0700)
	release()
	waitForCondition(t, 5*time.Second, "settlement rejected", func() bool {
		return !h.orch.IsProcessing() && !store.CanAcceptDelivery(scope.StoreGeneration)
	})
	require.NoError(t, os.Chmod(dir, 0700))
	replay, err := h.orch.SendMessageFromAPI(t.Context(), first)
	require.NoError(t, err)
	require.False(t, replay.Accepted)
	require.Equal(t, "REQUEST_OUTCOME_UNKNOWN", replay.Error)
	require.Len(t, calls, 1)

	next := first
	next.Text = "next"
	next.RequestID = uuid.NewString()
	result, err = h.orch.SendMessageFromAPI(t.Context(), next)
	require.NoError(t, err)
	require.True(t, result.Accepted)
	waitForCondition(t, 5*time.Second, "next request completed", func() bool {
		state, ok := store.GetCommittedRequestState(next.RequestID, next.StoreGeneration)
		return ok && state.ExecutionState == "completed" && state.ReplyMessageID != nil && !h.orch.IsProcessing()
	})
	require.Len(t, calls, 2)
	// The Agent may prefix the user's prompt with the current mode.
	require.True(t, strings.HasSuffix(<-calls, first.Text))
	require.True(t, strings.HasSuffix(<-calls, next.Text))
}
