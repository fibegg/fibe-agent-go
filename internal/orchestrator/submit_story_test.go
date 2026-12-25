package orchestrator

import (
	"testing"

	"github.com/fibegg/fibe-agent-go/internal/conversation"
	"github.com/fibegg/fibe-agent-go/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSubmitStory_LeavesTheRunningTurnAlone(t *testing.T) {
	h := newTestHarness(t)
	sess, err := h.orch.SessionRegistry().Create(conversation.InboxConversationID, true)
	require.NoError(t, err)
	activities := h.convMgr.Get(conversation.InboxConversationID).ActivityStore

	entry := func(id string) types.StoredStoryEntry {
		return types.StoredStoryEntry{ID: id, Type: "step", Message: id, Timestamp: isoNow()}
	}
	finished := activities.CreateWithEntry(entry("first"))
	running := activities.CreateWithEntry(entry("second"))
	sess.SetCurrentActivityID(running.ID)

	require.NoError(t, h.orch.handleSubmitStory(sess, finished.ID, []types.StoredStoryEntry{entry("a"), entry("b")}))

	assert.Equal(t, running.ID, sess.CurrentActivityID())
	stored, ok := activities.GetByID(running.ID)
	require.True(t, ok)
	require.Len(t, stored.Story, 1)
	assert.Equal(t, "second", stored.Story[0].ID)
}
