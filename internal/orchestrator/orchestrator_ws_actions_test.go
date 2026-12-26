package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/config"
	"github.com/fibegg/fibe-agent-go/internal/conversation"
	"github.com/fibegg/fibe-agent-go/internal/fibesync"
	"github.com/fibegg/fibe-agent-go/internal/mcp"
	"github.com/fibegg/fibe-agent-go/internal/provider"
	"github.com/fibegg/fibe-agent-go/internal/stores"
	"github.com/fibegg/fibe-agent-go/internal/types"
	"github.com/fibegg/fibe-agent-go/internal/uploads"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConnectSession_SnapshotOrderAndActivityNone(t *testing.T) {
	h := newTestHarness(t)

	// Full snapshot sends exact 6-event sequence in order.
	sessFull, err := h.orch.SessionRegistry().Create(conversation.InboxConversationID, true)
	require.NoError(t, err)
	sessFull.SetSendActivitySnapshot(true)
	subFull := sessFull.Subscribe(32)
	defer subFull.Unsubscribe()

	h.orch.HandleClientConnected(sessFull)

	expectedFull := []string{
		types.WSEventAuthStatus,
		types.WSEventActivitySnapshot,
		types.WSEventAgentModeUpdated,
		types.WSEventModelUpdated,
		types.WSEventEffortUpdated,
		types.WSEventProviderUsageUpdated,
	}
	for i, wantType := range expectedFull {
		select {
		case ev := <-subFull.Events:
			assert.Equal(t, wantType, ev.Type, "connect snapshot index %d", i)
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for connect event %d (%s)", i, wantType)
		}
	}

	// activity=none omits activity_snapshot (5 events).
	sessNone, err := h.orch.SessionRegistry().Create(conversation.InboxConversationID, true)
	require.NoError(t, err)
	sessNone.SetSendActivitySnapshot(false)
	subNone := sessNone.Subscribe(32)
	defer subNone.Unsubscribe()

	h.orch.HandleClientConnected(sessNone)

	expectedNone := []string{
		types.WSEventAuthStatus,
		types.WSEventAgentModeUpdated,
		types.WSEventModelUpdated,
		types.WSEventEffortUpdated,
		types.WSEventProviderUsageUpdated,
	}
	for i, wantType := range expectedNone {
		select {
		case ev := <-subNone.Events:
			assert.Equal(t, wantType, ev.Type, "activity=none connect event %d", i)
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for activity=none connect event %d (%s)", i, wantType)
		}
	}
	assert.Empty(t, drainEvents(subNone, 50*time.Millisecond))
}

func TestWSActions_AuthModelEffortModeUsageResetAndPrompts(t *testing.T) {
	submittedCode := ""
	h := newTestHarness(t, func(s *fakeStrategy) {
		s.submitAuthCodeFn = func(code string) {
			submittedCode = code
		}
	})

	sess, err := h.orch.SessionRegistry().Create(conversation.InboxConversationID, true)
	require.NoError(t, err)
	sub := sess.Subscribe(128)
	defer sub.Unsubscribe()

	// 1. check_auth_status
	require.NoError(t, h.orch.HandleClientMessage(sess, WSClientMessage{Action: types.WSActionCheckAuthStatus}))
	ev, _ := waitForEvent(t, sub, types.WSEventAuthStatus, 2*time.Second)
	assert.Equal(t, "authenticated", ev.Data["status"])

	// 2. initiate_auth (when unauthenticated triggers ExecuteAuth -> auth_url_generated + auth_success)
	h.strat.mu.Lock()
	h.strat.authenticated = false
	h.strat.mu.Unlock()
	require.NoError(t, h.orch.HandleClientMessage(sess, WSClientMessage{Action: types.WSActionInitiateAuth}))
	evURL, _ := waitForEvent(t, sub, types.WSEventAuthURLGenerated, 2*time.Second)
	assert.Equal(t, "https://auth.example.test/login", evURL.Data["url"])

	// 3. submit_auth_code
	require.NoError(t, h.orch.HandleClientMessage(sess, WSClientMessage{Action: types.WSActionSubmitAuthCode, Code: "123456"}))
	assert.Equal(t, "123456", submittedCode)

	// 4. cancel_auth
	require.NoError(t, h.orch.HandleClientMessage(sess, WSClientMessage{Action: types.WSActionCancelAuth}))
	assert.GreaterOrEqual(t, h.strat.cancelCount, 1)

	// 5. logout
	require.NoError(t, h.orch.HandleClientMessage(sess, WSClientMessage{Action: types.WSActionLogout}))
	assert.GreaterOrEqual(t, h.strat.logoutCount, 1)
	_ = drainEvents(sub, 50*time.Millisecond)

	// 6. reauthenticate
	require.NoError(t, h.orch.HandleClientMessage(sess, WSClientMessage{Action: types.WSActionReauthenticate}))
	_, _ = waitForEvent(t, sub, types.WSEventAuthURLGenerated, 2*time.Second)
	_ = drainEvents(sub, 50*time.Millisecond)

	// 7. refresh_provider_usage
	require.NoError(t, h.orch.HandleClientMessage(sess, WSClientMessage{Action: types.WSActionRefreshProviderUsage}))
	_, _ = waitForEvent(t, sub, types.WSEventProviderUsageUpdated, 2*time.Second)

	// 8. set_model & get_model
	require.NoError(t, h.orch.HandleClientMessage(sess, WSClientMessage{Action: types.WSActionSetModel, Model: "fake-model-2"}))
	evModel, _ := waitForEvent(t, sub, types.WSEventModelUpdated, 2*time.Second)
	assert.Equal(t, "fake-model-2", evModel.Data["model"])

	require.NoError(t, h.orch.HandleClientMessage(sess, WSClientMessage{Action: types.WSActionGetModel}))
	evGetModel, _ := waitForEvent(t, sub, types.WSEventModelUpdated, 2*time.Second)
	assert.Equal(t, "fake-model-2", evGetModel.Data["model"])

	// 9. set_effort & get_effort
	require.NoError(t, h.orch.HandleClientMessage(sess, WSClientMessage{Action: types.WSActionSetEffort, Effort: "high"}))
	evEffort, _ := waitForEvent(t, sub, types.WSEventEffortUpdated, 2*time.Second)
	assert.Equal(t, "high", evEffort.Data["effort"])

	require.NoError(t, h.orch.HandleClientMessage(sess, WSClientMessage{Action: types.WSActionGetEffort}))
	evGetEffort, _ := waitForEvent(t, sub, types.WSEventEffortUpdated, 2*time.Second)
	assert.Equal(t, "high", evGetEffort.Data["effort"])

	// 10. set_agent_mode
	require.NoError(t, h.orch.HandleClientMessage(sess, WSClientMessage{Action: types.WSActionSetAgentMode, Mode: types.AgentModes["build"]}))
	evMode, _ := waitForEvent(t, sub, types.WSEventAgentModeUpdated, 2*time.Second)
	assert.Equal(t, types.AgentModes["build"], evMode.Data["mode"])

	// 11. answer_user_question (valid prompt + stale prompt 409)
	askRespCh := make(chan mcp.LocalToolCallResponse, 1)
	go func() {
		resp := h.localMCP.HandleToolCall(context.Background(), mcp.LocalToolCallRequest{
			Tool:           mcp.ToolAskUser,
			ConversationID: conversation.InboxConversationID,
			Args: map[string]any{
				"question":    "Pick color?",
				"suggestions": []any{"red", "blue"},
			},
		})
		askRespCh <- resp
	}()
	evAsk, _ := waitForEvent(t, sub, types.WSEventAskUserPrompt, 2*time.Second)
	promptID := evAsk.Data["promptId"].(string)
	blue := "blue"
	require.NoError(t, h.orch.HandleClientMessage(sess, WSClientMessage{
		Action:     types.WSActionAnswerUserQuestion,
		QuestionID: promptID,
		Answer:     &blue,
	}))
	askResp := <-askRespCh
	assert.True(t, askResp.OK)

	// Duplicate/stale answer emits 409 error.
	red := "red"
	require.NoError(t, h.orch.HandleClientMessage(sess, WSClientMessage{
		Action:     types.WSActionAnswerUserQuestion,
		QuestionID: promptID,
		Answer:     &red,
	}))
	evStale, _ := waitForEvent(t, sub, types.WSEventError, 2*time.Second)
	assert.Equal(t, 409, evStale.Data["statusCode"])
	assert.Equal(t, "stale_prompt", evStale.Data["error"])

	// 12. confirm_action_response
	confirmRespCh := make(chan mcp.LocalToolCallResponse, 1)
	go func() {
		resp := h.localMCP.HandleToolCall(context.Background(), mcp.LocalToolCallRequest{
			Tool:           mcp.ToolConfirmAction,
			ConversationID: conversation.InboxConversationID,
			Args: map[string]any{
				"message": "Deploy?",
			},
		})
		confirmRespCh <- resp
	}()
	evConfirm, _ := waitForEvent(t, sub, types.WSEventConfirmActionPrompt, 2*time.Second)
	confirmID := evConfirm.Data["promptId"].(string)
	confirmed := true
	require.NoError(t, h.orch.HandleClientMessage(sess, WSClientMessage{
		Action:    types.WSActionConfirmActionResponse,
		PromptID:  confirmID,
		Confirmed: &confirmed,
	}))
	confirmResp := <-confirmRespCh
	assert.True(t, confirmResp.OK)

	// 13. reset_conversation (idle succeeds; busy refused).
	_, _ = h.convMgr.Get(conversation.InboxConversationID).MessageStore.Add(stores.AddMessageOptions{Role: "user", Body: "to clear"})
	h.strat.mu.Lock()
	h.strat.clearSessionFn = func() error { return errors.New("read-only file system") }
	h.strat.mu.Unlock()
	require.Error(t, h.orch.HandleClientMessage(sess, WSClientMessage{Action: types.WSActionResetConversation}))
	evNotReset, _ := waitForEvent(t, sub, types.WSEventError, 2*time.Second)
	assert.Contains(t, evNotReset.Data["message"], "was not reset")
	assert.NotEmpty(t, h.convMgr.Get(conversation.InboxConversationID).MessageStore.All())

	h.strat.mu.Lock()
	h.strat.clearSessionFn = nil
	h.strat.mu.Unlock()
	require.NoError(t, h.orch.HandleClientMessage(sess, WSClientMessage{Action: types.WSActionResetConversation}))
	_, _ = waitForEvent(t, sub, types.WSEventConversationReset, 2*time.Second)
	assert.Empty(t, h.convMgr.Get(conversation.InboxConversationID).MessageStore.All())
	assert.False(t, sess.Strategy.HasNativeSessionSupport(), "a reset forgets the session of the provider")

	sess.SetProcessing(true, nil)
	require.NoError(t, h.orch.HandleClientMessage(sess, WSClientMessage{Action: types.WSActionResetConversation}))
	evResetErr, _ := waitForEvent(t, sub, types.WSEventError, 2*time.Second)
	assert.Contains(t, evResetErr.Data["message"], "processing")
	sess.SetProcessing(false, nil)

	// Between two turns the next message is still in the queue.
	sess.PushQueuedTurn(&QueuedAgentTurn{ID: "q1", MessageID: "m1", Text: "next"})
	_, err = h.orch.ResetConversation(context.Background(), conversation.InboxConversationID)
	assert.ErrorIs(t, err, ErrResetWhileProcessing)
	sess.ShiftQueuedTurn()
	_, err = h.orch.ResetConversation(context.Background(), conversation.InboxConversationID)
	assert.NoError(t, err)
}

func TestWSInvalidFormAnswersAcknowledgeThePromptAndAllowRetry(t *testing.T) {
	h := newTestHarness(t)
	conv, err := h.convMgr.Create("Form")
	require.NoError(t, err)
	sess, err := h.orch.SessionRegistry().Create(conv.ID, true)
	require.NoError(t, err)
	sub := sess.Subscribe(32)
	defer sub.Unsubscribe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan types.PromptAnswer, 1)
	go func() {
		done <- h.localMCP.AskForm(ctx, []types.FormQuestion{{
			ID: "db", Prompt: "Database?", Options: []types.FormOption{{Label: "SQLite"}},
		}}, conv.ID)
	}()
	ask, _ := waitForEvent(t, sub, types.WSEventAskUserPrompt, 2*time.Second)
	id := ask.Data["promptId"].(string)
	reply := WSClientMessage{Action: types.WSActionAnswerUserQuestion, PromptID: id, Answers: [][]string{{"unlisted"}}}
	require.NoError(t, h.orch.HandleClientMessage(sess, reply))
	rejected, _ := waitForEvent(t, sub, types.WSEventError, 2*time.Second)
	require.Equal(t, "invalid_answers", rejected.Data["error"])
	require.Equal(t, 400, rejected.Data["statusCode"])
	require.Equal(t, id, rejected.Data["promptId"])
	require.Len(t, h.orch.PendingPrompts(conv.ID), 1)
	reply.Answers = [][]string{{"SQLite"}}
	require.NoError(t, h.orch.HandleClientMessage(sess, reply))
	select {
	case answer := <-done:
		require.Equal(t, reply.Answers, answer.Answers)
	case <-time.After(2 * time.Second):
		t.Fatal("corrected answer did not reach provider")
	}
	require.Empty(t, h.orch.PendingPrompts(conv.ID))
}

func TestWSActions_ChatQueueSteerSubmitStoryAndInterrupt(t *testing.T) {
	turnStarted := make(chan struct{})
	releaseTurn := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseTurn) }) }
	t.Cleanup(release)
	var mu sync.Mutex
	turnCount := 0

	h := newTestHarness(t, func(s *fakeStrategy) {
		s.executeFn = func(ctx context.Context, prompt, model string, onChunk func(string), cb *provider.StreamingCallbacks, systemPrompt string, opts *provider.RuntimeOptions) error {
			mu.Lock()
			turnCount++
			n := turnCount
			mu.Unlock()
			if n == 1 {
				close(turnStarted)
				<-releaseTurn
				onChunk("first ws reply")
				return nil
			}
			onChunk("queued ws reply")
			return nil
		}
		s.steerFn = func(ctx context.Context, text string, queueFallback, reportUnknown bool) (provider.SteerResult, error) {
			return provider.SteerHandled, nil
		}
	})

	sess, err := h.orch.SessionRegistry().Create(conversation.InboxConversationID, true)
	require.NoError(t, err)
	sess.SetAuthenticated(true)
	sub := sess.Subscribe(128)
	defer sub.Unsubscribe()

	// send_chat_message via HandleWSMessage raw JSON entrypoint.
	rawChat, err := json.Marshal(WSClientMessage{
		Action: types.WSActionSendChatMessage,
		Text:   "hello via ws",
	})
	require.NoError(t, err)
	chatDone := make(chan error, 1)
	go func() {
		chatDone <- h.orch.HandleWSMessage(sess, rawChat)
	}()
	<-turnStarted

	// queue_message while active
	require.NoError(t, h.orch.HandleClientMessage(sess, WSClientMessage{
		Action: types.WSActionQueueMessage,
		Text:   "queued via ws",
	}))
	evCtrlQ, _ := waitForEvent(t, sub, types.WSEventControlResult, 2*time.Second)
	assert.Equal(t, true, evCtrlQ.Data["accepted"])
	assert.Equal(t, "queue", evCtrlQ.Data["action"])

	// steer_message while active
	require.NoError(t, h.orch.HandleClientMessage(sess, WSClientMessage{
		Action: types.WSActionSteerMessage,
		Text:   "steer via ws",
	}))
	evCtrlS, _ := waitForEvent(t, sub, types.WSEventControlResult, 2*time.Second)
	assert.Equal(t, true, evCtrlS.Data["accepted"])
	assert.Equal(t, "steer", evCtrlS.Data["action"])
	assert.Equal(t, "steer", evCtrlS.Data["resolvedPolicy"])

	// submit_story updates current activity story when longer than backend story.
	require.NoError(t, h.orch.HandleClientMessage(sess, WSClientMessage{
		Action: types.WSActionSubmitStory,
		Story: []types.StoredStoryEntry{
			{ID: "s1", Type: "stream_start", Message: "Started", Timestamp: isoNow()},
			{ID: "s2", Type: "thinking_step", Message: "Step 1", Timestamp: isoNow()},
			{ID: "s3", Type: "thinking_step", Message: "Step 2", Timestamp: isoNow()},
		},
	}))
	_, _ = waitForEvent(t, sub, types.WSEventActivityUpdated, 2*time.Second)

	// interrupt_agent while active
	require.NoError(t, h.orch.HandleClientMessage(sess, WSClientMessage{
		Action: types.WSActionInterruptAgent,
	}))
	evCtrlI, _ := waitForEvent(t, sub, types.WSEventControlResult, 2*time.Second)
	assert.Equal(t, true, evCtrlI.Data["accepted"])
	assert.Equal(t, true, evCtrlI.Data["interrupted"])

	release()
	require.NoError(t, <-chatDone)

	waitForCondition(t, 5*time.Second, "queued ws turn finished", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return turnCount == 2 && !h.orch.IsProcessing()
	})
}

func TestQueuedTurnGetsTheReplyBeforeItAsHistory(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	h := newTestHarness(t, func(s *fakeStrategy) {
		s.hasNativeSession = false
		s.executeFn = func(_ context.Context, prompt, _ string, onChunk func(string), _ *provider.StreamingCallbacks, _ string, _ *provider.RuntimeOptions) error {
			if strings.HasSuffix(prompt, "first question") {
				close(started)
				<-release
				onChunk("first answer")
				return nil
			}
			onChunk("second answer")
			return nil
		}
	})
	sess, err := h.orch.SessionRegistry().Create(conversation.InboxConversationID, true)
	require.NoError(t, err)
	sess.SetAuthenticated(true)

	chatDone := make(chan error, 1)
	go func() {
		chatDone <- h.orch.HandleClientMessage(sess, WSClientMessage{Action: types.WSActionSendChatMessage, Text: "first question"})
	}()
	<-started
	require.NoError(t, h.orch.HandleClientMessage(sess, WSClientMessage{Action: types.WSActionQueueMessage, Text: "second question"}))
	close(release)
	require.NoError(t, <-chatDone)
	waitForCondition(t, 5*time.Second, "queued turn finished", func() bool {
		return len(h.strat.getExecuteCalls()) == 2 && !h.orch.IsProcessing()
	})

	calls := h.strat.getExecuteCalls()
	assert.Contains(t, calls[1].Prompt, "[Conversation History: 2 prior messages]\nUser: first question\nAssistant: first answer\n")
	assert.Equal(t, 1, strings.Count(calls[1].Prompt, "second question"))
}

func TestWSActions_StopWhileTheTurnStarts(t *testing.T) {
	h := newTestHarness(t, func(s *fakeStrategy) {
		s.executeFn = func(ctx context.Context, prompt, model string, onChunk func(string), cb *provider.StreamingCallbacks, systemPrompt string, opts *provider.RuntimeOptions) error {
			s.mu.Lock()
			interrupted := s.interrupted
			s.mu.Unlock()
			if interrupted {
				return provider.ErrInterrupted
			}
			onChunk("the reply")
			return nil
		}
	})
	sess, err := h.orch.SessionRegistry().Create(conversation.InboxConversationID, true)
	require.NoError(t, err)
	sess.SetAuthenticated(true)
	sub := sess.Subscribe(128)
	defer sub.Unsubscribe()
	replies := func() []string {
		var out []string
		for _, m := range h.convMgr.Get(conversation.InboxConversationID).MessageStore.All() {
			if m.Role == "assistant" {
				out = append(out, m.Body)
			}
		}
		return out
	}

	var once sync.Once
	h.strat.mu.Lock()
	h.strat.turnStartFn = func() {
		once.Do(func() {
			res := h.orch.InterruptFromAPI(conversation.InboxConversationID)
			assert.True(t, res.Accepted)
		})
	}
	h.strat.mu.Unlock()

	require.NoError(t, h.orch.HandleClientMessage(sess, WSClientMessage{Action: types.WSActionSendChatMessage, Text: "stop this"}))
	ev, _ := waitForEvent(t, sub, types.WSEventError, 2*time.Second)
	assert.Contains(t, ev.Data["message"], "Interrupted")
	assert.Empty(t, replies())

	require.NoError(t, h.orch.HandleClientMessage(sess, WSClientMessage{Action: types.WSActionSendChatMessage, Text: "run this"}))
	assert.Equal(t, []string{"the reply"}, replies())
}

func TestStopReachesTheProviderWhenTheFileCheckpointHasJustEnded(t *testing.T) {
	h := newTestHarness(t)
	sess, err := h.orch.SessionRegistry().Create(conversation.InboxConversationID, true)
	require.NoError(t, err)
	sess.SetProcessing(true, nil)
	cancelled := false
	h.orch.setCheckpointCancel(sess, func() { cancelled = true })

	require.True(t, h.orch.InterruptFromAPI(conversation.InboxConversationID).Accepted)
	assert.True(t, cancelled)
	h.strat.mu.Lock()
	assert.Equal(t, 1, h.strat.interruptCount)
	h.strat.mu.Unlock()
}

func TestUnfinishedSignInCheckKeepsTheKnownState(t *testing.T) {
	h := newTestHarness(t, func(s *fakeStrategy) {
		s.checkAuthFn = func(ctx context.Context) (bool, error) { return false, ctx.Err() }
	})
	sess, err := h.orch.SessionRegistry().Create(conversation.InboxConversationID, true)
	require.NoError(t, err)
	h.orch.setAllSessionsAuthenticated(true)
	sub := sess.Subscribe(16)
	defer sub.Unsubscribe()

	gone, leave := context.WithCancel(context.Background())
	leave()
	h.orch.checkAndSendAuthStatus(gone, sess)
	ev, _ := waitForEvent(t, sub, types.WSEventAuthStatus, 2*time.Second)
	assert.Equal(t, types.AuthStatusAuthenticated, ev.Data["status"])
	assert.True(t, h.orch.IsAuthenticated())
	assert.True(t, sess.IsAuthenticated())

	h.orch.checkAndSendAuthStatus(context.Background(), sess)
	ev, _ = waitForEvent(t, sub, types.WSEventAuthStatus, 2*time.Second)
	assert.Equal(t, types.AuthStatusUnauthenticated, ev.Data["status"])
	assert.False(t, sess.IsAuthenticated())
}

func TestWSActions_LogoutStopsTheRunningTurn(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	turns, running, mostRunning := 0, 0, 0
	h := newTestHarness(t, func(s *fakeStrategy) {
		s.executeFn = func(ctx context.Context, prompt, model string, onChunk func(string), cb *provider.StreamingCallbacks, systemPrompt string, opts *provider.RuntimeOptions) error {
			mu.Lock()
			turns++
			turn := turns
			running++
			mostRunning = max(mostRunning, running)
			mu.Unlock()
			defer func() {
				mu.Lock()
				running--
				mu.Unlock()
			}()
			if turn == 1 {
				close(started)
				<-release
				return provider.ErrInterrupted
			}
			onChunk("the second reply")
			return nil
		}
	})
	sess, err := h.orch.SessionRegistry().Create(conversation.InboxConversationID, true)
	require.NoError(t, err)
	sess.SetAuthenticated(true)
	sub := sess.Subscribe(128)
	defer sub.Unsubscribe()

	chatDone := make(chan error, 1)
	go func() {
		chatDone <- h.orch.HandleClientMessage(sess, WSClientMessage{Action: types.WSActionSendChatMessage, Text: "first"})
	}()
	<-started

	require.NoError(t, h.orch.HandleClientMessage(sess, WSClientMessage{Action: types.WSActionLogout}))
	h.strat.mu.Lock()
	assert.Equal(t, 1, h.strat.interruptCount)
	h.strat.mu.Unlock()
	ev, _ := waitForEvent(t, sub, types.WSEventAuthStatus, 2*time.Second)
	assert.Equal(t, types.AuthStatusUnauthenticated, ev.Data["status"])
	assert.Equal(t, true, ev.Data["isProcessing"], "the turn is shown until its provider has stopped")
	assert.True(t, h.orch.InterruptFromAPI(conversation.InboxConversationID).Accepted, "the turn can still be stopped")

	h.orch.setAllSessionsAuthenticated(true)
	require.NoError(t, h.orch.HandleClientMessage(sess, WSClientMessage{Action: types.WSActionSendChatMessage, Text: "second"}))
	close(release)
	require.NoError(t, <-chatDone)

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, 2, turns)
	assert.Equal(t, 1, mostRunning, "the second turn waits for the end of the first")
	assert.False(t, h.orch.IsProcessing())
}

func TestWSActions_NoTurnStartsBesideASessionAction(t *testing.T) {
	h := newTestHarness(t)
	sess, err := h.orch.SessionRegistry().Create(conversation.InboxConversationID, true)
	require.NoError(t, err)
	sess.SetAuthenticated(true)
	sub := sess.Subscribe(128)
	defer sub.Unsubscribe()
	send := func(text string) {
		require.NoError(t, h.orch.handleChatMessage(context.Background(), sess, busyPayload{text: text, busyPolicy: BusyPolicyQueue}))
	}

	// The action begins after the message passed the first check.
	require.True(t, h.orch.sessions.TryAddSessionAction(conversation.InboxConversationID))
	send("too early")
	ev, _ := waitForEvent(t, sub, types.WSEventError, 2*time.Second)
	assert.Equal(t, types.ErrorCodeAgentBusy, ev.Data["message"])
	assert.False(t, sess.IsProcessing())
	assert.Nil(t, h.orch.getActiveRun(sess))
	assert.Empty(t, h.strat.getExecuteCalls())

	h.orch.sessions.DeleteSessionAction(conversation.InboxConversationID)
	send("now")
	assert.Len(t, h.strat.getExecuteCalls(), 1)
}

func TestQueuedTurnCannotBeEditedOnceItRuns(t *testing.T) {
	h := newTestHarness(t)
	sess, err := h.orch.SessionRegistry().Create(conversation.InboxConversationID, true)
	require.NoError(t, err)
	turn := &QueuedAgentTurn{ID: "q1", MessageID: "m1", Text: "wait"}
	sess.PushQueuedTurn(turn)

	require.True(t, h.orch.tryLockQueuedTurn(sess, turn))
	require.False(t, h.orch.tryLockQueuedTurn(sess, turn), "one edit at a time")
	h.orch.unlockQueueTurn(turn)

	// The queue takes the entry after an edit or delete has looked it up.
	require.Same(t, turn, sess.ShiftQueuedTurn())
	require.False(t, h.orch.tryLockQueuedTurn(sess, turn))
}

func TestWSActions_EveryClientHearsHowATurnEnds(t *testing.T) {
	for name, tc := range map[string]struct {
		err     error
		message string
	}{
		"failed":  {errors.New("the provider is not available"), "the provider is not available"},
		"stopped": {provider.ErrInterrupted, "Interrupted before producing output."},
	} {
		t.Run(name, func(t *testing.T) {
			h := newTestHarness(t, func(s *fakeStrategy) {
				s.executeFn = func(_ context.Context, _, _ string, _ func(string), cb *provider.StreamingCallbacks, _ string, _ *provider.RuntimeOptions) error {
					cb.OnReasoningStart()
					cb.OnReasoningChunk("thinking")
					return tc.err
				}
			})
			sender, err := h.orch.SessionRegistry().Create(conversation.InboxConversationID, true)
			require.NoError(t, err)
			sender.SetAuthenticated(true)
			other, err := h.orch.SessionRegistry().Create(conversation.InboxConversationID, true)
			require.NoError(t, err)
			sub := other.Subscribe(128)
			defer sub.Unsubscribe()

			require.NoError(t, h.orch.HandleClientMessage(sender, WSClientMessage{Action: types.WSActionSendChatMessage, Text: "hello"}))

			end, seen := waitForEvent(t, sub, types.WSEventError, 2*time.Second)
			assert.Equal(t, tc.message, end.Data["message"])
			assert.Equal(t, conversation.InboxConversationID, end.Data["conversationId"])
			var stepStatus any
			reasoningEnded := false
			for _, ev := range seen {
				switch ev.Type {
				case types.WSEventThinkingStep:
					stepStatus = ev.Data["status"]
				case types.WSEventReasoningEnd:
					reasoningEnded = true
				}
			}
			assert.Equal(t, "complete", stepStatus)
			assert.True(t, reasoningEnded)
		})
	}
}

func TestWSActions_FailedSaveIsReportedAndDoesNotBlockLaterMessages(t *testing.T) {
	h := newTestHarness(t)
	sess, err := h.orch.SessionRegistry().Create(conversation.InboxConversationID, true)
	require.NoError(t, err)
	sess.SetAuthenticated(true)
	sub := sess.Subscribe(128)
	defer sub.Unsubscribe()
	send := func(text string) error {
		return h.orch.HandleClientMessage(sess, WSClientMessage{Action: types.WSActionSendChatMessage, Text: text})
	}
	require.NoError(t, send("first"))
	require.Len(t, h.strat.getExecuteCalls(), 1)
	_ = drainEvents(sub, 50*time.Millisecond)

	// A directory in place of messages.json makes the save fail.
	bundle := h.convMgr.Get(conversation.InboxConversationID)
	require.NotNil(t, bundle)
	require.NoError(t, bundle.MessageStore.Flush(true))
	storePath := filepath.Join(h.convMgr.DataDirFor(conversation.InboxConversationID), "messages.json")
	require.NoError(t, os.Remove(storePath))
	require.NoError(t, os.MkdirAll(filepath.Join(storePath, "blocked"), 0o755))
	before := bundle.MessageStore.All()
	require.Error(t, send("lost"))
	ev, _ := waitForEvent(t, sub, types.WSEventError, 2*time.Second)
	assert.Equal(t, messageNotSaved, ev.Data["message"])
	assert.Len(t, bundle.MessageStore.All(), len(before))
	assert.False(t, h.orch.IsProcessing())

	require.NoError(t, os.RemoveAll(storePath))
	require.NoError(t, send("second"))
	calls := h.strat.getExecuteCalls()
	require.Len(t, calls, 2)
	assert.Contains(t, calls[1].Prompt, "second")
}

func TestForkAdoptionFailureRollsBackAndCanBeRetried(t *testing.T) {
	h := newTestHarness(t)
	source, err := h.convMgr.Create("Original")
	require.NoError(t, err)
	_, err = h.convMgr.Get(source.ID).MessageStore.Add(stores.AddMessageOptions{Role: "user", Body: "Original message"})
	require.NoError(t, err)
	before := h.convMgr.List()
	h.strat.mu.Lock()
	h.strat.adoptErr = errors.New("marker write failed")
	h.strat.mu.Unlock()
	failed, err := h.orch.ForkConversation(context.Background(), source.ID)
	require.ErrorIs(t, err, ErrProviderSessionActionFailed)
	require.Empty(t, failed.ID)
	require.Equal(t, before, h.convMgr.List())
	require.Equal(t, []string{"forked-session-id"}, h.strat.discardedIDs)
	h.strat.mu.Lock()
	h.strat.adoptErr = nil
	h.strat.mu.Unlock()
	retried, err := h.orch.ForkConversation(context.Background(), source.ID)
	require.NoError(t, err)
	require.NotEmpty(t, retried.ID)
	require.NotNil(t, h.convMgr.Get(retried.ID))
	require.Equal(t, []string{"forked-session-id"}, h.strat.discardedIDs)
}

func TestSessionActions_ForkAndCompact(t *testing.T) {
	h := newTestHarness(t)

	// Inbox ("default") cannot fork or compact.
	inboxActs, err := h.orch.GetSessionActions(conversation.InboxConversationID)
	require.NoError(t, err)
	assert.False(t, inboxActs.Fork)
	assert.False(t, inboxActs.Compact)
	_, err = h.orch.ForkConversation(context.Background(), conversation.InboxConversationID)
	assert.ErrorIs(t, err, ErrSessionActionUnavailable)
	err = h.orch.CompactConversation(context.Background(), conversation.InboxConversationID)
	assert.ErrorIs(t, err, ErrSessionActionUnavailable)

	// Create a regular conversation with an uploaded image + identified message + reply.
	meta, err := h.convMgr.Create("Feature Alpha")
	require.NoError(t, err)
	bundle := h.convMgr.Get(meta.ID)
	require.NotNil(t, bundle)

	imgName, err := h.uploadsSvc.SaveFileFromBuffer(makeMinimalPNG(), "image/png", meta.ID, "ui.png")
	require.NoError(t, err)
	gen, err := bundle.MessageStore.DeliveryGeneration()
	require.NoError(t, err)
	_, err = bundle.MessageStore.Add(stores.AddMessageOptions{
		Role:      "user",
		Body:      "Build feature",
		ImageURLs: []string{imgName},
		Request: &stores.RequestAddition{
			ID: uuid.NewString(),
			Metadata: types.StoredApiRequest{
				StoreGeneration: gen,
				Fingerprint:     "fp",
				Text:            "Build feature",
				BusyPolicy:      "reject",
				State:           "completed",
			},
		},
	})
	require.NoError(t, err)
	_, err = bundle.MessageStore.Add(stores.AddMessageOptions{
		Role:           "assistant",
		Body:           "Built it",
		ReplyRequestID: "orig-req",
	})
	require.NoError(t, err)

	acts, err := h.orch.GetSessionActions(meta.ID)
	require.NoError(t, err)
	assert.True(t, acts.Fork)
	assert.True(t, acts.Compact)

	// ForkConversation copies messages stripping apiRequest & replyRequestId, and copies referenced upload.
	forked, err := h.orch.ForkConversation(context.Background(), meta.ID)
	require.NoError(t, err)
	assert.Equal(t, "Feature Alpha (fork)", forked.Title)
	assert.NotEqual(t, meta.ID, forked.ID)
	assert.Contains(t, h.strat.adoptedIDs, "forked-session-id")

	forkedBundle := h.convMgr.Get(forked.ID)
	require.NotNil(t, forkedBundle)
	forkedMsgs := forkedBundle.MessageStore.All()
	require.Len(t, forkedMsgs, 2)
	assert.Nil(t, forkedMsgs[0].ApiRequest, "fork must strip apiRequest")
	assert.Equal(t, "", forkedMsgs[1].ReplyRequestID, "fork must strip replyRequestId")
	assert.NotEmpty(t, h.uploadsSvc.GetPath(imgName, forked.ID), "fork must copy referenced uploads")

	// Failed fork cleans up partial conversation.
	h.strat.mu.Lock()
	h.strat.forkFn = func(ctx context.Context, model string) (string, error) {
		return "", errors.New("provider fork failed")
	}
	h.strat.mu.Unlock()
	beforeCount := len(h.convMgr.List())
	_, err = h.orch.ForkConversation(context.Background(), meta.ID)
	require.Error(t, err)
	assert.Equal(t, beforeCount, len(h.convMgr.List()), "failed fork must clean up child conversation")

	// CompactConversation succeeds on idle regular conversation.
	require.NoError(t, h.orch.CompactConversation(context.Background(), meta.ID))
	assert.Equal(t, 1, h.strat.compactCount)
}

func TestBootRecovery_InterruptedTurnPendingRequestsAndAttachFileMCP(t *testing.T) {
	sessionDir := t.TempDir()
	workspaceDir := t.TempDir()
	t.Setenv("DATA_DIR", sessionDir)
	t.Setenv("SESSION_DIR", sessionDir)
	t.Setenv("WORKSPACE_DIR", workspaceDir)
	t.Setenv("AGENT_PROVIDER", "claude-code")
	t.Setenv("FIBE_HYDRATE_ON_INIT", "false")
	t.Setenv("FIBE_SYNC_URL", "")

	// Seed pre-crash disk state:
	// 1. Interrupted turn marker on conv-interrupted (no committed assistant message).
	// 2. One "running" API request and two "pending" API requests (queueOrder 1 and 0) on Inbox.
	seedMgr, err := conversation.NewConversationManager(conversation.Options{DataDir: sessionDir})
	require.NoError(t, err)

	interruptedMeta, err := seedMgr.Create("Crashed Conv")
	require.NoError(t, err)
	interruptedBundle := seedMgr.Get(interruptedMeta.ID)
	require.NotNil(t, interruptedBundle)
	_, err = interruptedBundle.MessageStore.Add(stores.AddMessageOptions{Role: "user", Body: "before crash"})
	require.NoError(t, err)
	require.NoError(t, interruptedBundle.MessageStore.Flush(true))
	seedMgr.MarkTurnStarted(interruptedMeta.ID, "")

	inboxBundle := seedMgr.Get(conversation.InboxConversationID)
	require.NotNil(t, inboxBundle)
	gen, err := inboxBundle.MessageStore.DeliveryGeneration()
	require.NoError(t, err)

	runningID := uuid.NewString()
	pendingSecondID := uuid.NewString()
	pendingFirstID := uuid.NewString()
	order0 := 0
	order1 := 1

	_, err = inboxBundle.MessageStore.Add(stores.AddMessageOptions{
		Role: "user",
		Body: "was running when crashed",
		Request: &stores.RequestAddition{
			ID: runningID,
			Metadata: types.StoredApiRequest{
				StoreGeneration: gen,
				Fingerprint:     "fp-running",
				Text:            "was running when crashed",
				ConversationID:  conversation.InboxConversationID,
				BusyPolicy:      "queue",
				State:           "running",
			},
		},
	})
	require.NoError(t, err)

	fpSecond, err := stores.RequestFingerprint("pending-second", conversation.InboxConversationID, nil, nil, "queue", nil)
	require.NoError(t, err)
	fpFirst, err := stores.RequestFingerprint("pending-first", conversation.InboxConversationID, nil, nil, "queue", nil)
	require.NoError(t, err)

	// Add queueOrder 1 BEFORE queueOrder 0 to verify recovery sorts ascending by queueOrder!
	_, err = inboxBundle.MessageStore.Add(stores.AddMessageOptions{
		Role: "user",
		Body: "pending-second",
		Request: &stores.RequestAddition{
			ID: pendingSecondID,
			Metadata: types.StoredApiRequest{
				StoreGeneration: gen,
				Fingerprint:     fpSecond,
				Text:            "pending-second",
				ConversationID:  conversation.InboxConversationID,
				BusyPolicy:      "queue",
				QueueOrder:      &order1,
				State:           "pending",
			},
		},
	})
	require.NoError(t, err)

	_, err = inboxBundle.MessageStore.Add(stores.AddMessageOptions{
		Role: "user",
		Body: "pending-first",
		Request: &stores.RequestAddition{
			ID: pendingFirstID,
			Metadata: types.StoredApiRequest{
				StoreGeneration: gen,
				Fingerprint:     fpFirst,
				Text:            "pending-first",
				ConversationID:  conversation.InboxConversationID,
				BusyPolicy:      "queue",
				QueueOrder:      &order0,
				State:           "pending",
			},
		},
	})
	require.NoError(t, err)
	require.NoError(t, inboxBundle.MessageStore.Flush(true))

	// Write a workspace artifact to exercise local MCP attach_file during turn execution.
	require.NoError(t, os.WriteFile(filepath.Join(workspaceDir, "report.png"), makeMinimalPNG(), 0o644))

	// Boot a fresh Orchestrator against the same sessionDir!
	cfg, err := config.NewConfigService()
	require.NoError(t, err)
	convMgr, err := conversation.NewConversationManager(conversation.Options{DataDir: sessionDir})
	require.NoError(t, err)
	uploadsSvc := uploads.NewUploadsService(uploads.Options{
		DefaultConversationDataDir: func() string { return convMgr.DataDirFor(conversation.DefaultConversationID) },
		ConversationDataDir:        func(id string) string { return convMgr.DataDirFor(id) },
	})
	localMCP := mcp.NewLocalMCPService()

	var mu sync.Mutex
	var prompts []string
	strat := newFakeStrategy()
	strat.workingDir = workspaceDir
	strat.executeFn = func(ctx context.Context, prompt, model string, onChunk func(string), cb *provider.StreamingCallbacks, systemPrompt string, opts *provider.RuntimeOptions) error {
		mu.Lock()
		prompts = append(prompts, prompt)
		n := len(prompts)
		mu.Unlock()
		if n == 1 {
			// Exercise bound local MCP attach_file hook during the live turn!
			resp := localMCP.HandleToolCall(ctx, mcp.LocalToolCallRequest{
				Tool:           mcp.ToolAttachFile,
				ConversationID: conversation.InboxConversationID,
				Args: map[string]any{
					"path":    "report.png",
					"caption": "Generated report",
				},
			})
			if !resp.OK {
				return errors.New(resp.Error)
			}
		}
		onChunk("recovered-" + itoa(n))
		return nil
	}

	stratReg := newFakeStrategyRegistry(strat)
	sessReg := NewSessionRegistry(stratReg)
	orch := New(Options{
		Config:              cfg,
		SessionRegistry:     sessReg,
		StrategyRegistry:    stratReg,
		ConversationManager: convMgr,
		Uploads:             uploadsSvc,
		LocalMCP:            localMCP,
		SkipWriteMCPConfig:  true,
	})
	t.Cleanup(func() {
		orch.Close()
		_ = convMgr.Close()
		_ = seedMgr.Close()
	})

	require.NoError(t, orch.Init(context.Background()))

	// 1. Interrupted turn received recovery notice and cleared turn-in-progress.json.
	reloadedInterrupted := convMgr.Get(interruptedMeta.ID)
	require.NotNil(t, reloadedInterrupted)
	intMsgs := reloadedInterrupted.MessageStore.All()
	require.Len(t, intMsgs, 2)
	assert.Equal(t, "assistant", intMsgs[1].Role)
	assert.Contains(t, intMsgs[1].Body, "cut off because the Agent restarted")

	// 2. Previously running API request was transitioned to outcome_unknown.
	reloadedInbox := convMgr.Get(conversation.InboxConversationID)
	runReceipt, ok := reloadedInbox.MessageStore.GetRequestReceipt(runningID)
	require.True(t, ok)
	assert.Equal(t, "outcome_unknown", runReceipt.State)

	// 3. Both pending requests were re-admitted in queueOrder (pending-first BEFORE pending-second)
	// WITHOUT duplicating user rows!
	waitForCondition(t, 5*time.Second, "recovered pending requests completed", func() bool {
		st1, ok1 := reloadedInbox.MessageStore.GetCommittedRequestState(pendingFirstID, gen)
		st2, ok2 := reloadedInbox.MessageStore.GetCommittedRequestState(pendingSecondID, gen)
		return ok1 && ok2 && st1.ExecutionState == "completed" && st2.ExecutionState == "completed"
	})

	mu.Lock()
	require.Len(t, prompts, 2)
	assert.Contains(t, prompts[0], "pending-first")
	assert.Contains(t, prompts[1], "pending-second")
	mu.Unlock()

	// Verify no duplicate user rows were created during recovery.
	userCount := 0
	for _, m := range reloadedInbox.MessageStore.All() {
		if m.Role == "user" {
			userCount++
		}
	}
	assert.Equal(t, 3, userCount)

	// Verify attach_file from local MCP attached report.png to the first recovered assistant reply!
	st1, ok := reloadedInbox.MessageStore.GetCommittedRequestState(pendingFirstID, gen)
	require.True(t, ok)
	require.NotNil(t, st1.ReplyMessageID)
	reply1, exists := reloadedInbox.MessageStore.GetByID(*st1.ReplyMessageID)
	require.True(t, exists)
	require.Len(t, reply1.Attachments, 1)
	assert.Equal(t, "report.png", reply1.Attachments[0].OriginalFilename)
	assert.Equal(t, "Generated report", reply1.Attachments[0].Caption)
}

func TestModelAndEffortAreSavedAfterTheDefaultConversationWasErased(t *testing.T) {
	h := newTestHarness(t)
	require.NoError(t, h.orch.handleSetModel("model-before"))
	require.NoError(t, h.orch.handleSetEffort("low"))
	require.Equal(t, "model-before", h.orch.EffectiveModel())

	require.True(t, h.convMgr.EraseDefault(nil))
	assert.NotEqual(t, "model-before", h.orch.EffectiveModel())

	require.NoError(t, h.orch.handleSetModel("model-after"))
	require.NoError(t, h.orch.handleSetEffort("high"))
	assert.Equal(t, "model-after", h.orch.EffectiveModel())

	// What a restarted Agent reads.
	dir := h.convMgr.DataDirFor(conversation.DefaultConversationID)
	assert.Equal(t, "model-after", stores.NewModelStore(stores.ModelStoreOptions{DataDir: dir}).Get())
	assert.Equal(t, "high", stores.NewEffortStore(stores.EffortStoreOptions{DataDir: dir}).Get())
}

func TestInitCopiesToFibeWhatItDidNotGet(t *testing.T) {
	h := newTestHarness(t)
	idle, err := h.convMgr.Create("Idle")
	require.NoError(t, err)
	_, err = h.convMgr.Get(idle.ID).MessageStore.Add(stores.AddMessageOptions{Role: "user", Body: "not copied before the stop"})
	require.NoError(t, err)
	h.convMgr.Get(idle.ID).ActivityStore.CreateWithEntry(types.StoredStoryEntry{ID: "s1", Type: "step", Message: "worked", Timestamp: isoNow()})
	copiedBefore, err := h.convMgr.Create("Copied before the stop")
	require.NoError(t, err)
	_, err = h.convMgr.Get(copiedBefore.ID).MessageStore.Add(stores.AddMessageOptions{Role: "user", Body: "copied before the stop"})
	require.NoError(t, err)
	stateFile := filepath.Join(t.TempDir(), "unsent.json")
	require.NoError(t, os.WriteFile(stateFile, []byte(`["`+idle.ID+`","deleted-meanwhile"]`), 0o600))

	var mu sync.Mutex
	copied := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var body struct {
			Content        string `json:"content"`
			ConversationID string `json:"conversation_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if strings.HasSuffix(r.URL.Path, "/provider_usage") {
			return // belongs to the Agent, not to a conversation, and is sent at every start
		}
		mu.Lock()
		copied[r.URL.Path+" "+body.ConversationID] = body.Content
		mu.Unlock()
	}))
	defer srv.Close()
	h.orch.fibeSync = fibesync.NewService(fibesync.StaticConfig{
		SyncEnabled: true, APIURL: srv.URL, APIKey: "key", AgentID: "7",
	}, fibesync.Options{StateFile: stateFile})
	defer h.orch.fibeSync.Close()

	require.NoError(t, h.orch.Init(context.Background()))
	require.NoError(t, h.orch.fibeSync.Flush(context.Background()))

	mu.Lock()
	defer mu.Unlock()
	assert.Len(t, copied, 2)
	assert.Contains(t, copied["/api/agents/7/messages "+idle.ID], "not copied before the stop")
	assert.Contains(t, copied["/api/agents/7/activity "+idle.ID], "worked")
}

func TestNothingOfADeletedConversationIsCopiedToFibe(t *testing.T) {
	h := newTestHarness(t)
	conv, err := h.convMgr.Create("Deleted")
	require.NoError(t, err)
	bundle := h.convMgr.Get(conv.ID)
	_, err = bundle.MessageStore.Add(stores.AddMessageOptions{Role: "user", Body: "private"})
	require.NoError(t, err)

	var sent atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { sent.Add(1) }))
	defer srv.Close()
	h.orch.fibeSync = fibesync.NewService(fibesync.StaticConfig{
		SyncEnabled: true, APIURL: srv.URL, APIKey: "key", AgentID: "7",
	})
	defer h.orch.fibeSync.Close()

	require.True(t, h.convMgr.Delete(conv.ID, func() { h.orch.fibeSync.Forget(conv.ID) }))
	// A turn that ends in the same moment still asks for the copy.
	h.orch.syncConversation(conv.ID, bundle.MessageStore, bundle.ActivityStore)
	require.NoError(t, h.orch.fibeSync.Flush(context.Background()))
	assert.Zero(t, sent.Load())
}

func TestUsageHTTPResponsesFitAPIWindowLimit(t *testing.T) {
	h := newTestHarness(t)
	snap := provider.NewUsageSnapshot("gemini", "oauth")
	snap.Kind = "subscription"
	for i := 1; i <= 9; i++ {
		snap.Windows = append(snap.Windows, provider.BuildUsageWindow(int64(i*15), float64(i), nil, "", ""))
	}
	snap.Windows[8].Status = "rejected"
	h.usageSvc.RecordPassiveUpdate(snap)
	for _, got := range []*types.ProviderUsageSnapshot{
		h.orch.GetRuntimeStatus(false, "").ProviderUsage,
		h.usageSvc.GetResponse().ProviderUsage,
		h.usageSvc.RefreshResponse(context.Background(), false).ProviderUsage,
	} {
		require.NotNil(t, got)
		require.Len(t, got.Windows, 8)
		require.Equal(t, "exhausted", got.Status)
		require.Equal(t, "window_135m", *got.PrimaryWindowID)
		require.Equal(t, *got.PrimaryWindowID, got.Windows[0].ID)
	}
	stored := h.usageSvc.GetSnapshot()
	require.Len(t, stored.Windows, 9)
	require.Equal(t, "window_15m", stored.Windows[0].ID)
}

func TestRuntimeStatusLiveStateAndModelOptions(t *testing.T) {
	h := newTestHarness(t)

	// Ordinary GetRuntimeStatus does NOT include deliveryScope.
	plain := h.orch.GetRuntimeStatus(false, "")
	assert.False(t, plain.IsProcessing)
	assert.Equal(t, 0, plain.QueueCount)
	assert.Nil(t, plain.DeliveryScope)
	assert.Equal(t, types.DefaultAgentMode, h.orch.GetAgentMode())

	// GetRuntimeStatus with deliveryScope=true pins conversation & creates storeGeneration.
	scoped := h.orch.GetRuntimeStatus(true, conversation.InboxConversationID)
	require.NotNil(t, scoped.DeliveryScope)
	assert.Equal(t, conversation.InboxConversationID, scoped.DeliveryScope.ConversationID)
	assert.NotEmpty(t, scoped.DeliveryScope.StoreGeneration)

	// GetLiveState returns live snapshot + pendingPrompts array (non-nil JSON array).
	live, err := h.orch.GetLiveState(conversation.InboxConversationID)
	require.NoError(t, err)
	assert.Equal(t, conversation.InboxConversationID, live.ConversationID)
	assert.NotNil(t, live.PendingPrompts)
	rawLive, err := json.Marshal(live)
	require.NoError(t, err)
	assert.Contains(t, string(rawLive), `"pendingPrompts":[]`)

	// GetModelOptions & RefreshModelOptions
	opts, err := h.orch.GetModelOptions(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []string{"fake-model-1", "fake-model-2"}, opts)

	refreshed, err := h.orch.RefreshModelOptions(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []string{"fake-model-1", "fake-model-2"}, refreshed)

	// Non-native strategy receives prior conversation history in ExecutePromptStreaming.
	h.strat.mu.Lock()
	h.strat.hasNativeSession = false
	h.strat.mu.Unlock()
	_, err = h.orch.SendMessageFromAPI(context.Background(), SendMessageRequest{
		Text:           "first message",
		ConversationID: conversation.InboxConversationID,
	})
	require.NoError(t, err)
	waitForCondition(t, 5*time.Second, "first non-native turn", func() bool {
		return len(h.strat.getExecuteCalls()) == 1 && !h.orch.IsProcessing()
	})
	_, err = h.orch.SendMessageFromAPI(context.Background(), SendMessageRequest{
		Text:           "second message",
		ConversationID: conversation.InboxConversationID,
	})
	require.NoError(t, err)
	waitForCondition(t, 5*time.Second, "second non-native turn", func() bool {
		return len(h.strat.getExecuteCalls()) == 2 && !h.orch.IsProcessing()
	})
	calls := h.strat.getExecuteCalls()
	assert.Contains(t, calls[1].Prompt, "[Conversation History:")
	assert.Contains(t, calls[1].Prompt, "User: first message")
	assert.Contains(t, calls[1].SystemPrompt, RemoteFileDeliveryInstruction)
}

func TestWSControlPreservesMediaDuringBusyTurn(t *testing.T) {
	h := newTestHarness(t, func(s *fakeStrategy) {
		s.supportsSteerContent = false // media must fall back to the queue
	})
	id := conversation.InboxConversationID
	sess, err := h.orch.SessionRegistry().Create(id, true)
	require.NoError(t, err)
	sess.SetAuthenticated(true)
	sess.SetProcessing(true, nil)
	defer sess.SetProcessing(false, nil)
	doc, err := h.uploadsSvc.SaveFileFromBuffer([]byte("note"), "text/plain", id, "note.txt")
	require.NoError(t, err)
	provided, err := h.uploadsSvc.SaveAudioFromBuffer([]byte("audio"), "audio/webm", id)
	require.NoError(t, err)
	for _, msg := range []WSClientMessage{
		{Action: types.WSActionQueueMessage, Images: []string{"data:image/png;base64,eA=="}},
		{Action: types.WSActionSteerMessage, AttachmentFilenames: []string{doc}, AudioFilename: provided},
		{Action: types.WSActionQueueMessage, Audio: "data:audio/webm;base64,eA=="},
	} {
		require.NoError(t, h.orch.HandleClientMessage(sess, msg))
	}
	queue := sess.QueuedTurnsSnapshot()
	require.Len(t, queue, 3)
	require.Len(t, queue[0].ImageURLs, 1)
	require.Equal(t, []string{doc}, queue[1].AttachmentFilenames)
	require.Equal(t, provided, queue[1].AudioFilename)
	require.NotEmpty(t, queue[2].AudioFilename)
}

func TestWSQueueAfterReplyStartsExactlyOnceAndSteerStillRequiresRun(t *testing.T) {
	h := newTestHarness(t)
	sess, err := h.orch.SessionRegistry().Create(conversation.InboxConversationID, true)
	require.NoError(t, err)
	sess.SetAuthenticated(true)
	sub := sess.Subscribe(128)
	defer sub.Unsubscribe()
	require.NoError(t, h.orch.HandleClientMessage(sess, WSClientMessage{Action: types.WSActionQueueMessage, Text: "next question"}))
	ev, _ := waitForEvent(t, sub, types.WSEventControlResult, 2*time.Second)
	require.Equal(t, true, ev.Data["accepted"])
	require.Equal(t, "started", ev.Data["resolvedPolicy"])
	require.NoError(t, h.orch.HandleClientMessage(sess, WSClientMessage{Action: types.WSActionSteerMessage, Text: "steer only"}))
	ev, _ = waitForEvent(t, sub, types.WSEventControlResult, 2*time.Second)
	require.Equal(t, false, ev.Data["accepted"])
	calls := h.strat.getExecuteCalls()
	require.Len(t, calls, 1)
	require.Contains(t, calls[0].Prompt, "next question")
}

func TestPreferencePersistenceFailuresNotifyWithoutExposingPathsOrDiscardingActiveChoices(t *testing.T) {
	h := newTestHarness(t)
	sess, err := h.orch.SessionRegistry().Create(conversation.InboxConversationID, true)
	require.NoError(t, err)
	sub := sess.Subscribe(16)
	defer sub.Unsubscribe()

	type preference interface {
		Get() string
		Path() string
		Flush() error
	}
	for _, tc := range []struct {
		setting preference
		msg     WSClientMessage
		want    string
		event   string
	}{
		{h.orch.modelStore(), WSClientMessage{Action: types.WSActionSetModel, Model: "next-model"}, "next-model", types.WSEventModelUpdated},
		{h.orch.effortStore(), WSClientMessage{Action: types.WSActionSetEffort, Effort: " HIGH "}, "high", types.WSEventEffortUpdated},
		{h.orch.agentModeStore, WSClientMessage{Action: types.WSActionSetAgentMode, Mode: "casting"}, types.AgentModes["casting"], types.WSEventAgentModeUpdated},
	} {
		t.Run(tc.msg.Action, func(t *testing.T) {
			dest := tc.setting.Path()
			require.NoError(t, os.Mkdir(dest, 0o700))
			require.NoError(t, h.orch.HandleClientMessage(sess, tc.msg))
			assert.Equal(t, tc.want, tc.setting.Get())
			events := drainEvents(sub, 10*time.Millisecond)
			require.NoError(t, os.Remove(dest))
			require.NoError(t, tc.setting.Flush())
			require.FileExists(t, dest)
			require.Len(t, events, 2)
			require.Equal(t, tc.event, events[0].Type)
			require.Equal(t, types.WSEventNotify, events[1].Type)
			assert.Equal(t, "warning", events[1].Data["level"])
			assert.Contains(t, events[1].Data["message"], "could not be saved")
			assert.NotContains(t, events[1].Data["message"], filepath.Dir(dest))
		})
	}
}

func TestSessionActionsRejectDurableWorkBeforeALiveReservationExists(t *testing.T) {
	for _, state := range []string{"pending", "running"} {
		t.Run(state, func(t *testing.T) {
			h := newTestHarness(t)
			meta, err := h.convMgr.Create("Recovery")
			require.NoError(t, err)
			store := h.convMgr.Get(meta.ID).MessageStore
			gen, err := store.DeliveryGeneration()
			require.NoError(t, err)
			requestID := uuid.NewString()
			_, err = store.Add(stores.AddMessageOptions{
				Role: "user", Body: "unsent", Request: &stores.RequestAddition{ID: requestID, Metadata: types.StoredApiRequest{
					StoreGeneration: gen, Fingerprint: "fingerprint", Text: "unsent", BusyPolicy: "queue", State: state,
				}},
			})
			require.NoError(t, err)
			require.NoError(t, store.Flush(true))
			require.Nil(t, h.orch.SessionRegistry().ReservedForConversation(meta.ID))
			actions, err := h.orch.GetSessionActions(meta.ID)
			require.NoError(t, err)
			assert.False(t, actions.Fork)
			assert.False(t, actions.Compact)
			_, err = h.orch.ForkConversation(context.Background(), meta.ID)
			assert.ErrorIs(t, err, ErrSessionActionUnavailable)
			assert.ErrorIs(t, h.orch.CompactConversation(context.Background(), meta.ID), ErrSessionActionUnavailable)
			_, err = h.convMgr.ForkConversation(meta.ID)
			assert.Error(t, err)
			assert.Empty(t, h.strat.adoptedIDs)
			require.Equal(t, state, store.All()[0].ApiRequest.State)
			require.NoError(t, store.UpdateRequestState(requestID, "failed", nil))
			actions, err = h.orch.GetSessionActions(meta.ID)
			require.NoError(t, err)
			assert.True(t, actions.Fork)
			assert.True(t, actions.Compact)
		})
	}
}

func TestWebSocketRejectsStaleUploadsBeforeQueueOrSteer(t *testing.T) {
	h := newTestHarness(t)
	id := conversation.InboxConversationID
	sess, err := h.orch.SessionRegistry().Create(id, true)
	require.NoError(t, err)
	sess.SetAuthenticated(true)
	sub := sess.Subscribe(32)
	defer sub.Unsubscribe()
	valid, err := h.uploadsSvc.SaveFileFromBuffer([]byte("ok"), "text/plain", id, "valid.txt")
	require.NoError(t, err)
	sess.SetProcessing(true, nil)
	defer sess.SetProcessing(false, nil)
	for _, msg := range []WSClientMessage{
		{Action: types.WSActionSendChatMessage, Text: "review", AttachmentFilenames: []string{valid, "missing.pdf"}},
		{Action: types.WSActionQueueMessage, Text: "review", Images: []string{"missing.png"}},
		{Action: types.WSActionSteerMessage, Text: "review", AudioFilename: "missing.wav"},
	} {
		require.NoError(t, h.orch.HandleClientMessage(sess, msg))
		require.Empty(t, sess.QueuedTurnsSnapshot())
		if msg.Action == types.WSActionSendChatMessage {
			event, _ := waitForEvent(t, sub, types.WSEventError, 2*time.Second)
			require.Equal(t, "Uploaded file not found", event.Data["message"])
		} else {
			event, _ := waitForEvent(t, sub, types.WSEventControlResult, 2*time.Second)
			require.Equal(t, false, event.Data["accepted"])
			require.Equal(t, "Uploaded file not found", event.Data["reason"])
		}
	}
	require.Empty(t, h.strat.getSteerCalls())
	require.Empty(t, h.strat.getExecuteCalls())
}

func TestProviderActionsRetainTransportUntilNativeCallReturns(t *testing.T) {
	for _, action := range []string{"compact", "fork"} {
		for _, fail := range []bool{false, true} {
			name := action
			if fail {
				name += " failure"
			}
			t.Run(name, func(t *testing.T) {
				var active, started, released int
				call := func(ctx context.Context, model string) error {
					assert.Equal(t, 1, active, "native action lost its transport")
					assert.Zero(t, released)
					if fail {
						return context.Canceled
					}
					return nil
				}
				h := newTestHarness(t, func(s *fakeStrategy) {
					s.compactFn = call
					s.forkFn = func(ctx context.Context, model string) (string, error) {
						return "new-native-id", call(ctx, model)
					}
				})
				h.orch.holdProviderTurn = func() func() {
					started++
					active++
					return func() { active--; released++ }
				}
				meta, err := h.convMgr.Create("Provider action")
				require.NoError(t, err)
				run := func() error {
					if action == "compact" {
						return h.orch.CompactConversation(t.Context(), meta.ID)
					}
					_, err := h.orch.ForkConversation(t.Context(), meta.ID)
					return err
				}
				require.ErrorIs(t, run(), ErrSessionActionUnavailable)
				require.Zero(t, started)
				h.convMgr.Get(meta.ID).MessageStore.AddSimple("user", "first")
				if fail {
					require.ErrorIs(t, run(), ErrProviderSessionActionFailed)
				} else {
					require.NoError(t, run())
				}
				assert.Equal(t, 1, started)
				assert.Equal(t, 1, released)
				assert.Zero(t, active)
				assert.False(t, h.orch.sessions.HasSessionAction(meta.ID))
			})
		}
	}
}

func TestQueueReservationLostBetweenLookupAndPreparation(t *testing.T) {
	for _, transport := range []string{"WebSocket", "identified API"} {
		t.Run(transport, func(t *testing.T) {
			entered := make(chan struct{})
			release := make(chan struct{})
			finish := sync.OnceFunc(func() { close(release) })
			h := newTestHarness(t, func(s *fakeStrategy) {
				s.compactFn = func(ctx context.Context, model string) error {
					close(entered)
					<-release
					return nil
				}
			})
			defer finish()
			meta, err := h.convMgr.Create("Compaction")
			require.NoError(t, err)
			sess, err := h.orch.SessionRegistry().Create(meta.ID, true)
			require.NoError(t, err)
			sess.SetAuthenticated(true)
			store := h.convMgr.Get(meta.ID).MessageStore
			store.AddSimple("assistant", "finished")
			gen, err := store.DeliveryGeneration()
			require.NoError(t, err)
			payload := busyPayload{text: "late", busyPolicy: BusyPolicyQueue}
			if transport == "identified API" {
				payload.admission = &apiAdmission{
					delivery: &requestDelivery{id: uuid.NewString(), store: store, generation: gen, fingerprint: "fp", conversationID: meta.ID},
					metadata: types.StoredApiRequest{StoreGeneration: gen, Text: "late", Fingerprint: "fp", State: "pending", BusyPolicy: "queue", ConversationID: meta.ID},
				}
			}

			// The prior reply ends just after the sender has read the busy target.
			sess.SetProcessing(true, nil)
			target := h.orch.sessions.ReservedForConversation(meta.ID)
			require.Same(t, sess, target)
			sess.FinishStreamState(isoNow())
			done := make(chan error, 1)
			go func() { done <- h.orch.CompactConversation(t.Context(), meta.ID) }()
			select {
			case <-entered:
			case <-time.After(2 * time.Second):
				t.Fatal("native compact did not start")
			}
			target.IncQueuePreparations()
			res, err := h.orch.acceptBusyMessageWithPrepHeld(t.Context(), target, sess, payload)
			require.NoError(t, err)
			require.False(t, res.Accepted)
			require.Equal(t, types.ErrorCodeAgentBusy, res.Error)
			require.Zero(t, sess.QueuePreparations())
			require.Zero(t, sess.QueuedTurnsCount())
			require.False(t, sess.IsProcessing())
			require.Equal(t, 1, store.Count())
			require.Empty(t, h.strat.getExecuteCalls())

			finish()
			require.NoError(t, <-done)
			require.NoError(t, h.orch.handleWSSendChatMessage(t.Context(), sess, WSClientMessage{Text: "after compact"}))
			require.Len(t, h.strat.getExecuteCalls(), 1)
		})
	}
}

func TestChatSteerPolicyCrossesEndOfTurnExactlyOnce(t *testing.T) {
	started := make(chan struct{})
	done := make(chan error, 1)
	release := make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	h := newTestHarness(t, func(s *fakeStrategy) {
		once := sync.Once{}
		s.executeFn = func(ctx context.Context, prompt, model string, onChunk func(string), cb *provider.StreamingCallbacks, systemPrompt string, opts *provider.RuntimeOptions) error {
			once.Do(func() { close(started); <-release })
			onChunk("answer")
			return nil
		}
	})
	defer finish()
	sess, err := h.orch.SessionRegistry().Create(conversation.InboxConversationID, true)
	require.NoError(t, err)
	sess.SetAuthenticated(true)
	go func() { done <- h.orch.HandleWSMessage(sess, []byte(`{"action":"send_chat_message","text":"first"}`)) }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("first turn did not start")
	}
	require.NoError(t, h.orch.HandleWSMessage(sess, []byte(`{"action":"send_chat_message","busyPolicy":"steer","text":"during"}`)))
	steers := h.strat.getSteerCalls()
	require.Len(t, steers, 1)
	require.Equal(t, "during", steers[0].Text)
	finish()
	require.NoError(t, <-done)
	require.NoError(t, h.orch.HandleWSMessage(sess, []byte(`{"action":"send_chat_message","busyPolicy":"steer","text":"just after"}`)))
	require.Len(t, h.strat.getSteerCalls(), 1)
	calls := h.strat.getExecuteCalls()
	require.Len(t, calls, 2)
	require.Contains(t, calls[1].Prompt, "just after")
	require.Zero(t, sess.QueuedTurnsCount())
	require.False(t, sess.IsProcessing())
}
