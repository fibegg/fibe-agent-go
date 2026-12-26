package orchestrator

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/conversation"
	"github.com/fibegg/fibe-agent-go/internal/provider"
	"github.com/stretchr/testify/require"
)

// Validation runs between the initial route check and the final reservation.
// Change the active turn right there, without racing a sleep against a provider.
type handoffStrategy struct {
	provider.Strategy
	duringValidation func()
}

func (s handoffStrategy) SupportsStructuredOutput() bool {
	s.duringValidation()
	return s.Strategy.SupportsStructuredOutput()
}

func TestAPIBusyHandoffReturnsSavedIDAndOutlivesRequest(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	h := newTestHarness(t, func(s *fakeStrategy) {
		s.executeFn = func(ctx context.Context, prompt, model string, onChunk func(string), cb *provider.StreamingCallbacks, systemPrompt string, opts *provider.RuntimeOptions) error {
			close(started)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-release:
				if err := ctx.Err(); err != nil {
					return err
				}
				onChunk("completed handoff")
				return nil
			}
		}
	})
	defer finish()
	sess, err := h.orch.SessionRegistry().Create(conversation.InboxConversationID, true)
	require.NoError(t, err)
	sess.SetAuthenticated(true)
	sess.SetProcessing(true, nil)
	sess.Strategy = handoffStrategy{sess.Strategy, sync.OnceFunc(func() {
		sess.FinishStreamState(isoNow())
	})}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	returned := make(chan struct{})
	var res APISendResult
	var sendErr error
	go func() {
		defer close(returned)
		res, sendErr = h.orch.SendMessageFromAPI(ctx, SendMessageRequest{Text: "follow up", BusyPolicy: BusyPolicyQueue, ConversationID: conversation.InboxConversationID})
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("handoff did not start")
	}
	select {
	case <-returned:
	case <-time.After(2 * time.Second):
		t.Error("an accepted API send waited for the response")
		finish()
		<-returned
	}
	require.NoError(t, sendErr)
	require.True(t, res.Accepted)
	require.Equal(t, "started", res.Resolution)
	require.NotEmpty(t, res.MessageID)
	store := h.convMgr.Get(conversation.InboxConversationID).MessageStore
	messages := store.All()
	require.Len(t, messages, 1)
	require.Equal(t, messages[0].ID, res.MessageID)
	require.Equal(t, "follow up", messages[0].Body)
	require.Zero(t, sess.QueuePreparations())
	require.True(t, sess.IsProcessing())
	cancel()
	finish()
	h.orch.bgWG.Wait()
	messages = store.All()
	require.Len(t, messages, 2)
	require.Equal(t, "completed handoff", messages[1].Body)
	require.Len(t, h.strat.getExecuteCalls(), 1)
	require.False(t, sess.IsProcessing())
	require.Zero(t, sess.QueuedTurnsCount())
}

func TestWSBusyRecheckPreservesSteer(t *testing.T) {
	h := newTestHarness(t)
	sess, err := h.orch.SessionRegistry().Create(conversation.InboxConversationID, true)
	require.NoError(t, err)
	sess.SetAuthenticated(true)
	var run *activeRun
	sess.Strategy = handoffStrategy{sess.Strategy, sync.OnceFunc(func() {
		h.orch.reserveMu.Lock()
		defer h.orch.reserveMu.Unlock()
		run = h.orch.beginTurnLocked(sess, nil)
	})}
	defer func() {
		h.orch.clearActiveRun(sess, run)
		sess.FinishStreamState(isoNow())
	}()
	err = h.orch.HandleWSMessage(sess, []byte(`{"action":"send_chat_message","busyPolicy":"steer","text":"use the current turn"}`))
	require.NoError(t, err)
	require.NotNil(t, run)
	steers := h.strat.getSteerCalls()
	require.Len(t, steers, 1)
	require.Equal(t, "use the current turn", steers[0].Text)
	require.Zero(t, sess.QueuedTurnsCount())
	require.Zero(t, sess.QueuePreparations())
	require.Empty(t, h.strat.getExecuteCalls())
	require.Len(t, h.convMgr.Get(conversation.InboxConversationID).MessageStore.All(), 1)
}
