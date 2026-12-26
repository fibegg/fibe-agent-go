package stores

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/types"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type settledTurn struct {
	id, state, reply string
}

func settleCarryTurn(t *testing.T, s *MessageStore, gen, state string, linked bool) settledTurn {
	t.Helper()
	id := uuid.NewString()
	_, err := s.AdmitScheduledRequest(ScheduledRequestAdmission{
		RequestID: id, StoreGeneration: gen, ConversationID: "chat", Text: "question", Fingerprint: id, BusyPolicy: "queue",
	})
	require.NoError(t, err)
	require.NoError(t, s.MarkRequestRunning(id))
	require.NoError(t, s.SaveRequestOutcome(id, types.StoredApiRequestOutcome{Accepted: true, ConversationID: "chat", MessageID: id, ExecutionState: "running"}))
	owner := ""
	if linked {
		owner = id
	}
	reply, err := s.Add(AddMessageOptions{Role: "assistant", Body: "same <reply> & text", ReplyRequestID: owner})
	require.NoError(t, err)
	require.NoError(t, s.UpdateRequestState(id, state, &ReplyProof{ReplyMessageID: reply.ID}))
	turn := settledTurn{id: id, state: state}
	if linked {
		turn.reply = reply.ID
	}
	return turn
}

func checkCarriedTurns(t *testing.T, s *MessageStore, gen string, turns []settledTurn) {
	t.Helper()
	for _, turn := range turns {
		receipt, ok := s.GetCommittedRequestState(turn.id, gen, "chat")
		require.True(t, ok)
		wire, err := json.Marshal(receipt)
		require.NoError(t, err)
		var replyID any
		if turn.reply != "" {
			row, ok := s.GetByID(turn.reply)
			require.True(t, ok)
			require.Equal(t, turn.id, row.ReplyRequestID)
			require.Equal(t, "same <reply> & text", row.Body)
			replyID = turn.reply
		}
		expected, err := json.Marshal(map[string]any{"requestId": turn.id, "executionState": turn.state, "replyMessageId": replyID})
		require.NoError(t, err)
		require.JSONEq(t, string(expected), string(wire))
	}
}

func TestOrdinaryWritesPreserveSettledReplyAssociations(t *testing.T) {
	for _, write := range []string{"flush", "turn", "debounced", "close", "reopened"} {
		t.Run(write, func(t *testing.T) {
			dir := t.TempDir()
			key := ""
			if write == "close" || write == "reopened" {
				key = "encrypted"
			}
			s := openTestMessageStore(t, dir, key)
			gen, err := s.DeliveryGeneration()
			require.NoError(t, err)
			turns := []settledTurn{
				settleCarryTurn(t, s, gen, "completed", true),
				settleCarryTurn(t, s, gen, "failed", true),
				settleCarryTurn(t, s, gen, "completed", false),
				settleCarryTurn(t, s, gen, "failed", false),
			}
			checkCarriedTurns(t, s, gen, turns)
			if write == "reopened" {
				require.NoError(t, s.Close())
				s = openTestMessageStore(t, dir, key)
			}
			s.AddSimple("user", "independent web message")
			ordinary := s.AddSimple("assistant", "ordinary answer")
			switch write {
			case "turn":
				require.NoError(t, s.FlushCompletedTurn())
			case "debounced":
				require.Eventually(t, func() bool {
					s.mu.RLock()
					defer s.mu.RUnlock()
					return s.writeSeq == s.flushedSeq
				}, 4*time.Second, 5*time.Millisecond)
				require.NoError(t, s.writer.Drain(true))
			case "close":
				require.NoError(t, s.Close())
				s = openTestMessageStore(t, dir, key)
			default:
				require.NoError(t, s.Flush(true))
			}
			checkCarriedTurns(t, s, gen, turns)
			require.NoError(t, s.FlushCompletedTurn())
			checkCarriedTurns(t, s, gen, turns)
			turns = append(turns, settleCarryTurn(t, s, gen, "completed", true))
			require.NoError(t, s.Close())
			reopened := openTestMessageStore(t, dir, key)
			row, ok := reopened.GetByID(ordinary.ID)
			require.True(t, ok)
			require.Equal(t, ordinary.Body, row.Body)
			checkCarriedTurns(t, reopened, gen, turns)
		})
	}
}

func TestOrdinaryWriteCannotProveChangedOrUnpublishedHistory(t *testing.T) {
	for _, change := range []string{"edited reply", "replaced file", "unpublished request"} {
		t.Run(change, func(t *testing.T) {
			dir := t.TempDir()
			s := openTestMessageStore(t, dir)
			gen, err := s.DeliveryGeneration()
			require.NoError(t, err)
			turn := settleCarryTurn(t, s, gen, "completed", true)
			var pending string
			switch change {
			case "edited reply":
				require.True(t, s.UpdateBody(turn.reply, "changed"))
			case "replaced file":
				raw, err := os.ReadFile(s.StorePath())
				require.NoError(t, err)
				tmp := filepath.Join(dir, "replace.json")
				require.NoError(t, os.WriteFile(tmp, raw, 0600))
				require.NoError(t, os.Rename(tmp, s.StorePath()))
			case "unpublished request":
				pending, _ = admitHelper(t, s, gen, "pending")
			}
			s.AddSimple("user", "unrelated")
			require.NoError(t, s.Flush(true))
			reopened := openTestMessageStore(t, dir)
			state, ok := reopened.GetCommittedRequestState(turn.id, gen, "chat")
			require.True(t, ok)
			require.Equal(t, "completed", state.ExecutionState)
			if pending != "" {
				_, ok = reopened.GetCommittedRequestState(pending, gen)
				require.False(t, ok)
			} else {
				require.Nil(t, state.ReplyMessageID)
				require.NoError(t, reopened.UpdateRequestState(turn.id, "completed", &ReplyProof{ReplyMessageID: turn.reply}))
				state, ok = reopened.GetCommittedRequestState(turn.id, gen, "chat")
				require.True(t, ok)
				require.Equal(t, &turn.reply, state.ReplyMessageID)
			}
		})
	}
}

func TestOrdinaryWriteDoesNotOverwriteNewerDeliveryEvidence(t *testing.T) {
	for _, fault := range []string{"publication failed", "cancellation arrived"} {
		t.Run(fault, func(t *testing.T) {
			dir := t.TempDir()
			s := openTestMessageStore(t, dir)
			gen, err := s.DeliveryGeneration()
			require.NoError(t, err)
			turn := settleCarryTurn(t, s, gen, "completed", true)
			cancelled := uuid.NewString()
			rename := s.fs.rename
			s.fs.rename = func(from, to string) error {
				if fault == "publication failed" && to == s.GenerationPath() {
					return os.ErrPermission
				}
				if fault == "cancellation arrived" && to == s.StorePath() {
					// Another publication changed the cancellation fence after
					// this writer selected its previous proof.
					current, err := s.readGenerationMetadataNoLock()
					if err != nil {
						return err
					}
					current.Cancelled = []string{cancelled}
					data, err := json.Marshal(current)
					if err != nil {
						return err
					}
					if err = os.WriteFile(s.GenerationPath(), data, 0600); err != nil {
						return err
					}
				}
				return rename(from, to)
			}
			ordinary := s.AddSimple("user", "other message")
			err = s.Flush(true)
			s.fs.rename = rename
			if fault == "publication failed" {
				require.ErrorIs(t, err, os.ErrPermission)
				_, ok := s.GetCommittedRequestState(turn.id, gen)
				require.False(t, ok)
			} else {
				require.NoError(t, err)
				require.True(t, s.WasRequestCancelled(cancelled))
			}
			s.Retire()
			reopened := openTestMessageStore(t, dir)
			_, ok := reopened.GetByID(ordinary.ID)
			require.True(t, ok)
			state, ok := reopened.GetCommittedRequestState(turn.id, gen)
			require.True(t, ok)
			require.Equal(t, "completed", state.ExecutionState)
			require.Nil(t, state.ReplyMessageID)
		})
	}
}

func TestOrdinarySnapshotRecoveryPreservesOnlyUnchangedReplyLinks(t *testing.T) {
	for _, step := range []string{"direct retry", "ordinary flush before retry", "reply edited", "file replaced"} {
		t.Run(step, func(t *testing.T) {
			dir := t.TempDir()
			s := openTestMessageStore(t, dir, "encrypted")
			gen, err := s.DeliveryGeneration()
			require.NoError(t, err)
			turns := []settledTurn{
				settleCarryTurn(t, s, gen, "completed", true),
				settleCarryTurn(t, s, gen, "failed", true),
			}
			checkCarriedTurns(t, s, gen, turns)

			// Fail the temporary history rename, while the verified history,
			// receipt metadata and attribution still refer to the same file.
			rename := s.fs.rename
			s.fs.rename = func(from, to string) error {
				if to == s.StorePath() {
					return os.ErrPermission
				}
				return rename(from, to)
			}
			ordinary := s.AddSimple("user", "still waiting to be saved")
			require.ErrorIs(t, s.Flush(true), os.ErrPermission)
			s.fs.rename = rename
			require.False(t, s.CanAcceptDelivery(gen))
			require.False(t, openTestMessageStore(t, dir, "encrypted").PrepareDelivery(gen))
			require.False(t, s.PrepareDelivery(uuid.NewString()))
			switch step {
			case "ordinary flush before retry":
				require.NoError(t, s.Flush(true))
				require.False(t, s.CanAcceptDelivery(gen), "a background flush cannot reopen delivery")
			case "reply edited":
				require.True(t, s.UpdateBody(turns[0].reply, "answer changed"))
			case "file replaced":
				copy, err := os.ReadFile(s.StorePath())
				require.NoError(t, err)
				replacement := filepath.Join(dir, "other.json")
				require.NoError(t, os.WriteFile(replacement, copy, 0o600))
				require.NoError(t, os.Rename(replacement, s.StorePath()))
			}
			require.True(t, s.PrepareDelivery(gen))
			require.True(t, s.CanAcceptDelivery(gen))
			if step == "direct retry" || step == "ordinary flush before retry" {
				checkCarriedTurns(t, s, gen, turns)
			} else {
				for i := range turns {
					turns[i].reply = ""
				}
			}
			require.NoError(t, s.Close())
			reopened := openTestMessageStore(t, dir, "encrypted")
			checkCarriedTurns(t, reopened, gen, turns)
			saved, ok := reopened.GetByID(ordinary.ID)
			require.True(t, ok)
			require.Equal(t, ordinary.Body, saved.Body)
		})
	}
}
