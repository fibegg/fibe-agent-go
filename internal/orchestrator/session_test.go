package orchestrator

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/checkpoints"
	"github.com/fibegg/fibe-agent-go/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSessionRegistry_CreateDetachReattachAndEvict(t *testing.T) {
	strat := newFakeStrategy()
	stratReg := newFakeStrategyRegistry(strat)
	reg := NewSessionRegistry(stratReg)

	// Compile-time check that SessionRegistry satisfies checkpoints.SessionProvider.
	var _ checkpoints.SessionProvider = reg

	s1, err := reg.Create("conv-1", true)
	require.NoError(t, err)
	assert.Equal(t, 1, reg.Size())
	assert.True(t, reg.HasConnectedListener("conv-1"))

	// Detaching an idle session destroys it immediately.
	reg.Detach(s1.SessionID)
	assert.Nil(t, reg.Get(s1.SessionID))
	assert.True(t, s1.IsDestroyed())
	assert.Equal(t, 0, reg.Size())

	// Detaching a processing session keeps it alive in background for reattachment.
	s2, err := reg.Create("conv-1", true)
	require.NoError(t, err)
	s2.SetProcessing(true, nil)
	reg.Detach(s2.SessionID)
	assert.NotNil(t, reg.Get(s2.SessionID))
	assert.False(t, s2.IsDestroyed())
	assert.False(t, s2.IsClientConnected())
	assert.True(t, s2.DestroyWhenIdle())
	assert.Equal(t, 0, reg.Size())

	// Reattaching returns the same session and clears destroyWhenIdle.
	reattached, err := reg.Create("conv-1", true)
	require.NoError(t, err)
	assert.Equal(t, s2.SessionID, reattached.SessionID)
	assert.True(t, reattached.IsClientConnected())
	assert.False(t, reattached.DestroyWhenIdle())
	assert.Equal(t, 1, reg.Size())

	// Detach while queued (not processing, but queuedTurns > 0) also reattaches.
	reattached.SetProcessing(false, nil)
	reattached.PushQueuedTurn(&QueuedAgentTurn{ID: "q1", Text: "hello", Policy: BusyPolicyQueue})
	reg.Detach(reattached.SessionID)
	assert.NotNil(t, reg.Get(reattached.SessionID))
	assert.False(t, reattached.IsDestroyed())

	// Once idle and empty, DestroyIfDetachedAndIdle destroys it.
	reattached.ShiftQueuedTurn()
	reg.DestroyIfDetachedAndIdle(reattached.SessionID)
	assert.Nil(t, reg.Get(reattached.SessionID))
	assert.True(t, reattached.IsDestroyed())

	// EvictOldestIfAtCapacity enforces FIFO oldest eviction.
	c1, err := reg.Create("conv-a", true)
	require.NoError(t, err)
	c2, err := reg.Create("conv-b", true)
	require.NoError(t, err)
	assert.Nil(t, reg.EvictOldestIfAtCapacity(3))

	evicted := reg.EvictOldestIfAtCapacity(2)
	require.NotNil(t, evicted)
	assert.Equal(t, c1.SessionID, evicted.SessionID)
	assert.True(t, c1.IsDestroyed())
	assert.NotNil(t, reg.Get(c2.SessionID))
}

func TestSessionRegistry_SequencingAndDestroyConversation(t *testing.T) {
	stratReg := newFakeStrategyRegistry(newFakeStrategy())
	reg := NewSessionRegistry(stratReg)

	sA, err := reg.Create("conv-a", true)
	require.NoError(t, err)
	sB, err := reg.Create("conv-b", true)
	require.NoError(t, err)

	subA := sA.Subscribe(32)
	defer subA.Unsubscribe()
	subB := sB.Subscribe(32)
	defer subB.Unsubscribe()

	// Non-sequenced events do not bump revision.
	reg.BroadcastToConversation("conv-a", types.WSEventMessage, map[string]any{"body": "hi"})
	evMsg := <-subA.Events
	assert.Equal(t, types.WSEventMessage, evMsg.Type)
	assert.Nil(t, evMsg.Data["revision"])
	assert.Nil(t, evMsg.Data["streamId"])

	// Sequenced events increment monotonically and share streamId.
	sA.SetProcessing(true, json.RawMessage(`{"type":"object"}`))
	reg.BroadcastToConversation("conv-a", types.WSEventStreamStart, map[string]any{"model": "m1"})
	evStart := <-subA.Events
	streamIDA, ok := evStart.Data["streamId"].(string)
	require.True(t, ok && streamIDA != "")
	assert.Equal(t, 1, evStart.Data["revision"])
	assert.Equal(t, true, evStart.Data["structuredOutput"])

	reg.BroadcastToConversation("conv-a", types.WSEventStreamChunk, map[string]any{"text": "a"})
	evChunk := <-subA.Events
	assert.Equal(t, streamIDA, evChunk.Data["streamId"])
	assert.Equal(t, 2, evChunk.Data["revision"])
	assert.Equal(t, true, evChunk.Data["structuredOutput"])

	// queue_updated increments revision and OMITS structuredOutput.
	reg.BroadcastToConversation("conv-a", types.WSEventQueueUpdated, map[string]any{"queuedTurns": 1})
	evQueue := <-subA.Events
	assert.Equal(t, streamIDA, evQueue.Data["streamId"])
	assert.Equal(t, 3, evQueue.Data["revision"])
	_, hasStructured := evQueue.Data["structuredOutput"]
	assert.False(t, hasStructured, "queue_updated must omit structuredOutput")

	reg.BroadcastToConversation("conv-a", types.WSEventStreamEnd, map[string]any{"model": "m1"})
	evEnd := <-subA.Events
	assert.Equal(t, 4, evEnd.Data["revision"])

	// Sibling conversation has independent sequence.
	reg.BroadcastToConversation("conv-b", types.WSEventStreamStart, map[string]any{"model": "m1"})
	evB := <-subB.Events
	streamIDB := evB.Data["streamId"].(string)
	assert.NotEqual(t, streamIDA, streamIDB)
	assert.Equal(t, 1, evB.Data["revision"])

	// DestroyConversation resets conv-a sequence without disturbing conv-b.
	reg.DestroyConversation("conv-a")
	assert.True(t, sA.IsDestroyed())
	assert.False(t, sB.IsDestroyed())

	liveA := reg.LiveConversationState("conv-a")
	assert.NotEqual(t, streamIDA, liveA.StreamID)
	assert.Equal(t, 0, liveA.Revision)

	liveB := reg.LiveConversationState("conv-b")
	assert.Equal(t, streamIDB, liveB.StreamID)
	assert.Equal(t, 1, liveB.Revision)
}

func TestSessionRegistry_RecentStreamRetentionAndIdleQueueLiveState(t *testing.T) {
	strat := newFakeStrategy()
	stratReg := newFakeStrategyRegistry(strat)
	reg := NewSessionRegistry(stratReg)

	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	reg.now = func() time.Time { return now }

	s, err := reg.Create("conv-1", true)
	require.NoError(t, err)

	started := now.Add(-5 * time.Second).Format("2006-01-02T15:04:05.000Z")
	finished := now.Format("2006-01-02T15:04:05.000Z")
	s.SetProcessing(true, json.RawMessage(`{"type":"object"}`))
	s.BeginStreamState(started)
	s.AppendStreamText(`{"ok":true}`)
	s.FinishStreamState(finished)

	// Within 30s retention window, lastStreamText is exposed.
	now = now.Add(29 * time.Second)
	live := reg.LiveConversationState("conv-1")
	assert.False(t, live.IsProcessing)
	assert.Equal(t, `{"ok":true}`, live.StreamText)
	assert.True(t, live.StructuredOutput)
	require.NotNil(t, live.StartedAt)
	require.NotNil(t, live.FinishedAt)
	assert.Equal(t, started, *live.StartedAt)
	assert.Equal(t, finished, *live.FinishedAt)

	// Past 30s retention window, streamText clears.
	now = now.Add(2 * time.Second)
	expired := reg.LiveConversationState("conv-1")
	assert.Equal(t, "", expired.StreamText)
	assert.False(t, expired.StructuredOutput)
	assert.Nil(t, expired.StartedAt)
	assert.Nil(t, expired.FinishedAt)

	// Idle session holding queued turns still reports them in LiveConversationState with canSteer=false.
	s.PushQueuedTurn(&QueuedAgentTurn{
		ID:        "turn-1",
		MessageID: "msg-1",
		Text:      "next up",
		Policy:    BusyPolicyQueue,
	})
	liveIdleQueue := reg.LiveConversationState("conv-1")
	assert.Equal(t, 1, liveIdleQueue.QueuedTurns)
	require.Len(t, liveIdleQueue.Queue, 1)
	assert.Equal(t, "turn-1", liveIdleQueue.Queue[0].ID)
	assert.False(t, liveIdleQueue.Queue[0].CanSteer)

	// While processing (non-structured), queued turn has canSteer=true.
	s.SetProcessing(true, nil)
	liveBusyQueue := reg.LiveConversationState("conv-1")
	require.Len(t, liveBusyQueue.Queue, 1)
	assert.True(t, liveBusyQueue.Queue[0].CanSteer)
}

func TestSessionContext_SlowSubscriberNonBlockingEviction(t *testing.T) {
	s := NewSessionContext("sess-1", newFakeStrategy(), "conv-1")
	sub := s.Subscribe(2)
	defer sub.Unsubscribe()

	// Emit 5 events without reading — must never block and must retain latest events.
	for i := 1; i <= 5; i++ {
		s.Send("ev", map[string]any{"n": i})
	}
	first := <-sub.Events
	second := <-sub.Events
	assert.Equal(t, 4, first.Data["n"])
	assert.Equal(t, 5, second.Data["n"])

	// Wire JSON encoding produces flat {"type":..., ...data} without HTML escaping.
	wire, err := (OutboundEvent{Type: "stream_chunk", Data: map[string]any{"text": "a < b & c"}}).MarshalWireJSON()
	require.NoError(t, err)
	assert.Equal(t, `{"text":"a < b & c","type":"stream_chunk"}`, string(wire))
}

func TestSessionRegistry_SessionActionsAndRebind(t *testing.T) {
	reg := NewSessionRegistry(newFakeStrategyRegistry(newFakeStrategy()))
	assert.False(t, reg.HasSessionActions())
	assert.True(t, reg.TryAddSessionAction("conv-1"))
	assert.False(t, reg.TryAddSessionAction("conv-1"))
	assert.True(t, reg.HasSessionAction("conv-1"))
	assert.True(t, reg.HasSessionActions())
	reg.DeleteSessionAction("conv-1")
	assert.False(t, reg.HasSessionActions())

	s, err := reg.Create("conv-1", true)
	require.NoError(t, err)
	assert.Len(t, reg.SessionsForConversation("conv-1"), 1)
	reg.RebindConversation(s, "conv-2")
	assert.Empty(t, reg.SessionsForConversation("conv-1"))
	assert.Len(t, reg.SessionsForConversation("conv-2"), 1)
	assert.Equal(t, "conv-2", s.ConversationID())
}

func TestLiveStreamRevisionMatchesEveryConcurrentChunkSnapshot(t *testing.T) {
	reg := NewSessionRegistry(newFakeStrategyRegistry(newFakeStrategy()))
	sess, err := reg.Create("chat", true)
	require.NoError(t, err)
	sess.SetProcessing(true, nil)
	sess.BeginStreamState(isoNow())
	const count = 512
	sub := sess.Subscribe(count)
	defer sub.Unsubscribe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range count {
			reg.PublishStreamChunk(sess, "chat", "x")
		}
	}()
	for i := 1; i <= count; i++ {
		event := <-sub.Events
		require.Equal(t, i, event.Data["revision"])
		live := reg.LiveConversationState("chat")
		require.Equal(t, event.Data["streamId"], live.StreamID)
		require.GreaterOrEqual(t, live.Revision, i)
		require.Equal(t, len(live.StreamText), live.Revision)
	}
	<-done
	require.Len(t, reg.LiveConversationState("chat").StreamText, count)
}
