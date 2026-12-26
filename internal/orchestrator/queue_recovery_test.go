package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/conversation"
	"github.com/fibegg/fibe-agent-go/internal/provider"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestInterruptedRecoveryKeepsDurableQueuePositions(t *testing.T) {
	const conv = conversation.InboxConversationID
	for _, manual := range []bool{false, true} {
		for cut := 1; cut <= 4; cut++ {
			t.Run(fmt.Sprintf("manual_%t_after_%d", manual, cut), func(t *testing.T) {
				ctx := context.Background()
				order := []string{"A", "edited", "C", "D"}
				if manual {
					order = []string{"D", "edited", "A", "C"}
				}
				ids := make(map[string]string)
				for _, label := range []string{"busy", "A", "edited", "C", "D", "tail"} {
					ids[label] = uuid.NewString()
				}

				// Move the entire persisted inbox while the provider is blocked. Its
				// directory identity is part of the receipt proof. A prior harness's
				// eventual cleanup can only write under its old root.
				handoff := func(h *testHarness) string {
					t.Helper()
					from := h.convMgr.DataDirFor(conv)
					relative, err := filepath.Rel(h.sessionDir, from)
					require.NoError(t, err)
					dir := t.TempDir()
					to := filepath.Join(dir, relative)
					require.NoError(t, os.MkdirAll(filepath.Dir(to), 0o755))
					require.NoError(t, os.Rename(from, to))
					return dir
				}
				boot := func(dir, stopBefore string) (*testHarness, func(string), func()) {
					t.Helper()
					calls := make(chan string, 10)
					gate := make(chan struct{})
					release := sync.OnceFunc(func() { close(gate) })
					h := newTestHarnessIn(t, dir, func(o *Orchestrator) {
						if stopBefore == "" {
							return
						}
						// A transient admission failure stops recovery for this conversation.
						// No write is made for that receipt or any later one.
						id := ids[stopBefore]
						msg, found := o.conversations.Get(conv).MessageStore.GetByID(id)
						require.True(t, found)
						f := &inFlightAdmission{fingerprint: msg.ApiRequest.Fingerprint, done: make(chan struct{}), err: errors.New("admission interrupted")}
						close(f.done)
						o.requestAdmissions[id] = f
					}, func(s *fakeStrategy) {
						s.executeFn = func(ctx context.Context, prompt, model string, onChunk func(string), cb *provider.StreamingCallbacks, systemPrompt string, opts *provider.RuntimeOptions) error {
							calls <- prompt
							select {
							case <-gate:
								onChunk("ack")
								return nil
							case <-ctx.Done():
								return ctx.Err()
							}
						}
					})
					t.Cleanup(release)
					return h, func(want string) {
						t.Helper()
						select {
						case got := <-calls:
							require.Contains(t, got, "turn-"+want+"!")
						case <-time.After(5 * time.Second):
							t.Fatalf("missing provider call %s", want)
						}
					}, release
				}
				send := func(h *testHarness, label, text string) {
					t.Helper()
					gen := h.orch.ResolveDeliveryScope(conv, true).StoreGeneration
					res, err := h.orch.SendMessageFromAPI(ctx, SendMessageRequest{Text: "turn-" + text + "!", ConversationID: conv, BusyPolicy: BusyPolicyQueue, RequestID: ids[label], StoreGeneration: gen})
					require.NoError(t, err)
					require.True(t, res.Accepted, res.Error)
				}
				queued := func(h *testHarness, labels []string) map[string]int {
					t.Helper()
					saved := h.convMgr.Get(conv).MessageStore.GetQueuedMessages()
					require.Len(t, saved, len(labels))
					positions := make(map[string]int)
					for i, label := range labels {
						require.Equal(t, ids[label], saved[i].ID)
						require.NotNil(t, saved[i].ApiRequest.QueueOrder)
						require.NotNil(t, saved[i].ApiRequest.QueuedText)
						require.Equal(t, "turn-"+label+"!", *saved[i].ApiRequest.QueuedText)
						positions[label] = *saved[i].ApiRequest.QueueOrder
					}
					return positions
				}
				first, expectFirst, _ := boot(t.TempDir(), "")
				send(first, "busy", "busy")
				expectFirst("busy")
				send(first, "A", "A")
				send(first, "edited", "B")
				send(first, "C", "C")
				send(first, "D", "D")
				live, err := first.orch.GetLiveState(conv)
				require.NoError(t, err)
				q := live.Queue
				require.Len(t, q, 4)
				edit, err := first.orch.UpdateQueuedTurn(ctx, conv, q[1].ID, QueueUpdateRequest{Text: "turn-edited!"})
				require.NoError(t, err)
				require.True(t, edit.Updated)
				if manual {
					moved, err := first.orch.ReorderQueue(ctx, conv, []string{q[3].ID, q[1].ID, q[0].ID, q[2].ID})
					require.NoError(t, err)
					require.True(t, moved.Reordered)
				}
				positions := queued(first, order)
				stopBefore := ""
				if cut < len(order) {
					stopBefore = order[cut]
				}
				second, expectSecond, _ := boot(handoff(first), stopBefore)
				expectSecond(order[0])
				during, err := second.orch.GetLiveState(conv)
				require.NoError(t, err)
				require.Len(t, during.Queue, cut-1, "the recovery cut must actually interrupt the selected prefix")
				delete(positions, order[0])
				require.Equal(t, positions, queued(second, order[1:]))

				final, expect, release := boot(handoff(second), "")
				expect(order[1])
				send(final, "tail", "tail")
				remaining := queued(final, []string{order[2], order[3], "tail"})
				require.Greater(t, remaining["tail"], positions[order[3]])
				release()
				expect(order[2])
				expect(order[3])
				expect("tail")
				store := final.convMgr.Get(conv).MessageStore
				waitForCondition(t, 5*time.Second, "both interrupted turns fenced and all survivors complete", func() bool {
					for label, id := range ids {
						state, ok := store.GetRequestReceipt(id)
						want := "completed"
						if label == "busy" || label == order[0] {
							want = "outcome_unknown"
						}
						if !ok || state.State != want {
							return false
						}
					}
					return !final.orch.IsProcessing()
				})
				require.Len(t, final.strat.getExecuteCalls(), 4)
				require.Empty(t, store.GetQueuedMessages())
			})
		}
	}
}
