package stores

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/fibegg/fibe-agent-go/internal/crypto"
	"github.com/fibegg/fibe-agent-go/internal/types"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func openTestMessageStore(t *testing.T, dir string, encKey ...string) *MessageStore {
	t.Helper()
	key := ""
	if len(encKey) > 0 {
		key = encKey[0]
	}
	s := NewMessageStore(MessageStoreOptions{
		DataDir:       dir,
		EncryptionKey: key,
	})
	t.Cleanup(func() {
		_ = s.Close()
		ClearUnavailablePathForTests(filepath.Join(dir, "messages.json"))
	})
	return s
}

func readDurableHistory(t *testing.T, dir string, encKey ...string) []types.StoredMessage {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "messages.json"))
	require.NoError(t, err)
	text := string(raw)
	if len(encKey) > 0 && encKey[0] != "" {
		text, err = crypto.DecryptData(text, encKey[0])
		require.NoError(t, err)
	}
	var msgs []types.StoredMessage
	require.NoError(t, json.Unmarshal([]byte(text), &msgs))
	return msgs
}

func admitHelper(t *testing.T, s *MessageStore, gen, text string) (string, types.StoredApiRequest) {
	t.Helper()
	id := uuid.NewString()
	meta := types.StoredApiRequest{
		StoreGeneration: gen,
		Text:            text,
		Fingerprint:     text,
		BusyPolicy:      "queue",
		State:           "pending",
	}
	_, err := s.Add(AddMessageOptions{
		Role:    "user",
		Body:    text,
		Request: &RequestAddition{ID: id, Metadata: meta},
	})
	require.NoError(t, err)
	return id, meta
}

func TestMessageStoreBasicAndGeneration(t *testing.T) {
	t.Run("legacy arrays remain arrays and generation persists with 0600 permissions", func(t *testing.T) {
		dir := t.TempDir()
		legacy := `[{"id":"legacy","role":"user","body":"history","created_at":"old"}]`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "messages.json"), []byte(legacy), 0o600))

		s := openTestMessageStore(t, dir)
		_, err := os.Stat(filepath.Join(dir, "message-store-generation.json"))
		require.True(t, os.IsNotExist(err))

		gen, err := s.DeliveryGeneration()
		require.NoError(t, err)
		require.True(t, IsValidStoreGeneration(gen))

		s2 := openTestMessageStore(t, dir)
		gen2, err := s2.DeliveryGeneration()
		require.NoError(t, err)
		require.Equal(t, gen, gen2)

		info, err := os.Stat(filepath.Join(dir, "message-store-generation.json"))
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

		require.NoError(t, s.Reset())
		require.NoError(t, s.Flush(true))

		prevRaw, err := os.ReadFile(filepath.Join(dir, "messages.previous.json"))
		require.NoError(t, err)
		require.True(t, isJSONArray(prevRaw))
		curRaw, err := os.ReadFile(filepath.Join(dir, "messages.json"))
		require.NoError(t, err)
		require.True(t, isJSONArray(curRaw))
		require.False(t, s.MatchesGeneration(gen))
	})

	t.Run("encrypted reset archives encrypted messages.previous.json", func(t *testing.T) {
		dir := t.TempDir()
		key := "archive-fixture-key"
		s := openTestMessageStore(t, dir, key)
		msg := s.AddSimple("user", "local archive fixture")
		require.NoError(t, s.Flush(true))

		require.NoError(t, s.Reset())
		archiveRaw, err := os.ReadFile(filepath.Join(dir, "messages.previous.json"))
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(string(archiveRaw), "ENC:"))
		require.NotContains(t, string(archiveRaw), msg.Body)

		dec, err := crypto.DecryptData(string(archiveRaw), key)
		require.NoError(t, err)
		var archived []types.StoredMessage
		require.NoError(t, json.Unmarshal([]byte(dec), &archived))
		require.Len(t, archived, 1)
		require.Equal(t, msg.ID, archived[0].ID)
		require.Equal(t, msg.Body, archived[0].Body)
	})

	t.Run("deleting caller receipt rotates generation while ordinary message deletion keeps it", func(t *testing.T) {
		dir := t.TempDir()
		s := openTestMessageStore(t, dir)
		gen, err := s.DeliveryGeneration()
		require.NoError(t, err)

		ordinary := s.AddSimple("user", "manual")
		removed, err := s.RemoveByID(ordinary.ID)
		require.NoError(t, err)
		require.True(t, removed)
		require.True(t, s.MatchesGeneration(gen))

		reqID, _ := admitHelper(t, s, gen, "caller")
		removed, err = s.RemoveByID(reqID)
		require.NoError(t, err)
		require.True(t, removed)
		require.False(t, s.MatchesGeneration(gen))
	})

	t.Run("orphaned sidecar rotates scope and corrupt history fails closed until clear", func(t *testing.T) {
		dir := t.TempDir()
		s := openTestMessageStore(t, dir)
		origGen, err := s.DeliveryGeneration()
		require.NoError(t, err)

		require.NoError(t, os.Remove(filepath.Join(dir, "messages.json")))
		require.False(t, s.MatchesGeneration(origGen))
		s2 := openTestMessageStore(t, dir)
		nextGen, err := s2.DeliveryGeneration()
		require.NoError(t, err)
		require.NotEqual(t, origGen, nextGen)

		require.NoError(t, os.WriteFile(filepath.Join(dir, "messages.json"), []byte("{broken"), 0o600))
		corrupt := openTestMessageStore(t, dir)
		_, err = corrupt.DeliveryGeneration()
		require.ErrorIs(t, err, ErrHistoryUnavailable)
		require.False(t, corrupt.CanAcceptDelivery(origGen))

		require.NoError(t, corrupt.Clear())
		require.NoError(t, corrupt.Flush(true))
		freshGen, err := corrupt.DeliveryGeneration()
		require.NoError(t, err)
		require.True(t, IsValidStoreGeneration(freshGen))
	})

	t.Run("tracks attribution through add, reopen, remove, hydrate and merge", func(t *testing.T) {
		dir := t.TempDir()
		s := openTestMessageStore(t, dir)
		plain := s.AddSimple("assistant", "plain")
		require.False(t, s.HasAttributionMetadata())

		reply, err := s.Add(AddMessageOptions{
			Role:           "assistant",
			Body:           "attributed",
			ReplyRequestID: uuid.NewString(),
		})
		require.NoError(t, err)
		require.True(t, s.HasAttributionMetadata())
		require.NoError(t, s.Flush(true))

		reopened := openTestMessageStore(t, dir)
		require.True(t, reopened.HasAttributionMetadata())
		_, err = reopened.RemoveByID(reply.ID)
		require.NoError(t, err)
		require.False(t, reopened.HasAttributionMetadata())

		reopened.Hydrate([]types.StoredMessage{plain, reply})
		require.True(t, reopened.HasAttributionMetadata())
		reopened.Hydrate([]types.StoredMessage{plain})
		require.False(t, reopened.HasAttributionMetadata())

		// MergeHydratedHistory ignores remote attributed rows and prepends missing plain rows.
		require.NoError(t, reopened.MergeHydratedHistory([]types.StoredMessage{
			{ID: "remote-plain", Role: "user", Body: "earlier", CreatedAt: "2025-01-01T00:00:00.000Z"},
			{ID: "remote-attr", Role: "assistant", Body: "skip", CreatedAt: "2025-01-01T00:00:01.000Z", ReplyRequestID: uuid.NewString()},
		}))
		all := reopened.All()
		require.Len(t, all, 2)
		require.Equal(t, "remote-plain", all[0].ID)
		require.Equal(t, plain.ID, all[1].ID)
	})

	t.Run("lagging hydrate preserves local apiRequest receipts", func(t *testing.T) {
		dir := t.TempDir()
		s := openTestMessageStore(t, dir)
		gen, err := s.DeliveryGeneration()
		require.NoError(t, err)
		id, _ := admitHelper(t, s, gen, "local occurrence")
		require.NoError(t, s.FlushRequestAdmission(gen))
		require.NoError(t, s.MarkRequestRunning(id))

		s.Hydrate([]types.StoredMessage{
			{
				ID: id, Role: "user", Body: "stale remote", CreatedAt: "old",
				ApiRequest: &types.StoredApiRequest{Fingerprint: "local occurrence", Text: "local occurrence", BusyPolicy: "queue", State: "pending"},
			},
			{ID: "another", Role: "user", Body: "other history", CreatedAt: "old"},
		})
		got, ok := s.GetByID(id)
		require.True(t, ok)
		require.Equal(t, "running", got.ApiRequest.State)
		require.Equal(t, "local occurrence", got.Body)
	})
}

func TestMessageStoreTwoPhaseCheckpointsAndProofs(t *testing.T) {
	t.Run("admission invisible until checkpoint acknowledged and ordinary replacement carries committed state", func(t *testing.T) {
		dir := t.TempDir()
		s := openTestMessageStore(t, dir)
		_, ok := s.GetCommittedRequestState(uuid.NewString(), uuid.NewString())
		require.False(t, ok)
		_, err := os.Stat(filepath.Join(dir, "messages.json"))
		require.True(t, os.IsNotExist(err))

		gen, err := s.DeliveryGeneration()
		require.NoError(t, err)
		reqID, _ := admitHelper(t, s, gen, "first admission")

		entered := make(chan struct{})
		release := make(chan struct{})
		s.fs.beforeCheckpoint = func() {
			close(entered)
			<-release
		}

		done := make(chan error, 1)
		go func() {
			done <- s.FlushRequestAdmission(gen)
		}()

		<-entered
		_, ok = s.GetCommittedRequestState(reqID, gen)
		require.False(t, ok)
		close(release)
		require.NoError(t, <-done)
		s.fs.beforeCheckpoint = nil

		// Uppercase requestId canonicalized to lowercase.
		st, ok := s.GetCommittedRequestState(strings.ToUpper(reqID), gen)
		require.True(t, ok)
		require.Equal(t, reqID, st.RequestID)
		require.Equal(t, "pending", st.ExecutionState)
		require.Nil(t, st.ReplyMessageID)

		// Ordinary replacement carries committed receipt forward without admitting uncertified pending receipt.
		uncommittedID, _ := admitHelper(t, s, gen, "not checkpointed")
		require.NoError(t, s.Flush(true))

		for _, reader := range []*MessageStore{s, openTestMessageStore(t, dir)} {
			st, ok := reader.GetCommittedRequestState(reqID, gen)
			require.True(t, ok)
			require.Equal(t, "pending", st.ExecutionState)
			require.Nil(t, st.ReplyMessageID)

			_, ok = reader.GetCommittedRequestState(uncommittedID, gen)
			require.False(t, ok)
		}
	})

	t.Run("legacy publication without receiptStates retains acknowledged receipt after ordinary write", func(t *testing.T) {
		dir := t.TempDir()
		s := openTestMessageStore(t, dir)
		gen, err := s.DeliveryGeneration()
		require.NoError(t, err)
		reqID, _ := admitHelper(t, s, gen, "legacy ack")
		require.NoError(t, s.FlushRequestAdmission(gen))
		require.NoError(t, s.SaveRequestOutcome(reqID, types.StoredApiRequestOutcome{Accepted: true}))

		// Strip receiptStates from message-store-generation.json to simulate older writer format.
		genPath := filepath.Join(dir, "message-store-generation.json")
		raw, err := os.ReadFile(genPath)
		require.NoError(t, err)
		var meta map[string]any
		require.NoError(t, json.Unmarshal(raw, &meta))
		delete(meta["publication"].(map[string]any), "receiptStates")
		updated, err := json.Marshal(meta)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(genPath, updated, 0o600))

		s.AddSimple("assistant", "ordinary answer")
		require.NoError(t, s.Flush(true))

		st, ok := s.GetCommittedRequestState(reqID, gen)
		require.True(t, ok)
		require.Equal(t, "pending", st.ExecutionState)
		require.Nil(t, st.ReplyMessageID)
	})

	t.Run("primary vs steer reply ownership and mismatched replyRequestId", func(t *testing.T) {
		dir := t.TempDir()
		s := openTestMessageStore(t, dir)
		gen, err := s.DeliveryGeneration()
		require.NoError(t, err)
		ownerID, _ := admitHelper(t, s, gen, "owner")
		steerID, _ := admitHelper(t, s, gen, "steer")
		require.NoError(t, s.FlushRequestAdmission(gen))
		require.NoError(t, s.MarkRequestRunning(ownerID))
		require.NoError(t, s.MarkRequestRunning(steerID))

		reply, err := s.Add(AddMessageOptions{
			Role:           "assistant",
			Body:           "shared answer",
			ReplyRequestID: ownerID,
		})
		require.NoError(t, err)

		require.NoError(t, s.CommitScheduledReply(ownerID, reply.ID, func() bool { return s.MatchesGeneration(gen) }))
		require.NoError(t, s.CommitScheduledReply(steerID, reply.ID, func() bool { return s.MatchesGeneration(gen) }))

		ownerState, ok := s.GetCommittedRequestState(ownerID, gen)
		require.True(t, ok)
		require.Equal(t, "completed", ownerState.ExecutionState)
		require.NotNil(t, ownerState.ReplyMessageID)
		require.Equal(t, reply.ID, *ownerState.ReplyMessageID)

		steerState, ok := s.GetCommittedRequestState(steerID, gen)
		require.True(t, ok)
		require.Equal(t, "completed", steerState.ExecutionState)
		require.Nil(t, steerState.ReplyMessageID)

		// Reload verifies exact persisted reply association.
		reopened := openTestMessageStore(t, dir)
		reOwner, ok := reopened.GetCommittedRequestState(ownerID, gen)
		require.True(t, ok)
		require.NotNil(t, reOwner.ReplyMessageID)
		require.Equal(t, reply.ID, *reOwner.ReplyMessageID)

		// FinalizeLastAssistant updates story via checkpoint without breaking reply proof.
		require.NoError(t, reopened.FinalizeLastAssistant([]types.StoredStoryEntry{
			{ID: "st1", Type: "step", Message: "Done"},
		}, "act-1"))
		reOwnerAfter, ok := reopened.GetCommittedRequestState(ownerID, gen)
		require.True(t, ok)
		require.NotNil(t, reOwnerAfter.ReplyMessageID)
		require.Equal(t, reply.ID, *reOwnerAfter.ReplyMessageID)
	})

	t.Run("directory fsync EIO fault rolls back memory and boot reconciliation marks outcome_unknown while keeping sibling pending", func(t *testing.T) {
		dir := t.TempDir()
		s := openTestMessageStore(t, dir)
		gen, err := s.DeliveryGeneration()
		require.NoError(t, err)
		reqID, _ := admitHelper(t, s, gen, "dir-sync-fail")
		siblingID, _ := admitHelper(t, s, gen, "sibling-pending")
		require.NoError(t, s.FlushRequestAdmission(gen))
		require.NoError(t, s.MarkRequestRunning(reqID))

		reply, err := s.Add(AddMessageOptions{
			Role:           "assistant",
			Body:           "reply with failed dir sync",
			ReplyRequestID: reqID,
		})
		require.NoError(t, err)

		// Fail the directory fsync on Step 8 (the 2nd syncDir inside checkpoint: 1st is Phase 1 guard, 2nd is Step 8 messages.json).
		syncCalls := 0
		origSyncDir := s.fs.syncDir
		s.fs.syncDir = func(d string) error {
			syncCalls++
			if syncCalls == 2 {
				return fmt.Errorf("injected directory fsync failure: %w", syscall.EIO)
			}
			return origSyncDir(d)
		}

		err = s.CommitScheduledReply(reqID, reply.ID, func() bool { return s.MatchesGeneration(gen) })
		require.Error(t, err)
		s.fs.syncDir = origSyncDir

		// In-memory state was rolled back to running with no reply link.
		receipt, ok := s.GetRequestReceipt(reqID)
		require.True(t, ok)
		require.Equal(t, "running", receipt.State)
		require.Empty(t, receipt.ReplyMessageID)

		// Disk messages.json has completed, but lookup fails closed.
		diskHistory := readDurableHistory(t, dir)
		var diskReq *types.StoredMessage
		for i := range diskHistory {
			if diskHistory[i].ID == reqID {
				diskReq = &diskHistory[i]
			}
		}
		require.NotNil(t, diskReq)
		require.Equal(t, "completed", diskReq.ApiRequest.State)
		_, ok = s.GetCommittedRequestState(reqID, gen)
		require.False(t, ok)

		// Simulate process restart clearing in-memory latch.
		ClearUnavailablePathForTests(filepath.Join(dir, "messages.json"))
		reopened := openTestMessageStore(t, dir)
		require.False(t, reopened.CanAcceptDelivery(gen))
		_, ok = reopened.GetCommittedRequestState(reqID, gen)
		require.False(t, ok)

		// Crash reconciliation marks interrupted request outcome_unknown while keeping sibling pending and preserving generation.
		ClearUnavailablePathForTests(filepath.Join(dir, "messages.json"))
		reopened2 := openTestMessageStore(t, dir)
		require.NoError(t, reopened2.ReconcileInterruptedPublications())

		reqState, ok := reopened2.GetCommittedRequestState(reqID, gen)
		require.True(t, ok)
		require.Equal(t, "outcome_unknown", reqState.ExecutionState)
		require.Nil(t, reqState.ReplyMessageID)

		sibState, ok := reopened2.GetCommittedRequestState(siblingID, gen)
		require.True(t, ok)
		require.Equal(t, "pending", sibState.ExecutionState)
		require.Nil(t, sibState.ReplyMessageID)

		gotGen, err := reopened2.DeliveryGeneration()
		require.NoError(t, err)
		require.Equal(t, gen, gotGen)
	})

	t.Run("Phase 1 guard open failure aborts before mutation and preserves independently scheduled web write", func(t *testing.T) {
		dir := t.TempDir()
		s := openTestMessageStore(t, dir)
		gen, err := s.DeliveryGeneration()
		require.NoError(t, err)
		reqID, _ := admitHelper(t, s, gen, "guard-fail")
		require.NoError(t, s.FlushRequestAdmission(gen))
		require.NoError(t, s.MarkRequestRunning(reqID))
		reply, err := s.Add(AddMessageOptions{Role: "assistant", Body: "reply", ReplyRequestID: reqID})
		require.NoError(t, err)
		webMsg := s.AddSimple("user", "independent web chat message")

		origOpen := s.fs.openExclusive
		s.fs.openExclusive = func(p string, perm os.FileMode) (*os.File, error) {
			if strings.HasPrefix(p, filepath.Join(dir, "message-store-generation.json.")) {
				return nil, errors.New("guard open failed")
			}
			return origOpen(p, perm)
		}
		err = s.CommitScheduledReply(reqID, reply.ID, func() bool { return true })
		require.ErrorContains(t, err, "guard open failed")
		s.fs.openExclusive = origOpen

		// Request stayed running in memory.
		rec, ok := s.GetRequestReceipt(reqID)
		require.True(t, ok)
		require.Equal(t, "running", rec.State)

		// Independently scheduled web write still persists on Flush(true).
		require.NoError(t, s.Flush(true))
		reopened := openTestMessageStore(t, dir)
		gotWeb, ok := reopened.GetByID(webMsg.ID)
		require.True(t, ok)
		require.Equal(t, webMsg.Body, gotWeb.Body)
		gotReq, ok := reopened.GetByID(reqID)
		require.True(t, ok)
		require.Equal(t, "running", gotReq.ApiRequest.State)
	})

	t.Run("Phase 2 confirmation omits directory sync after proof rename", func(t *testing.T) {
		dir := t.TempDir()
		s := openTestMessageStore(t, dir)
		gen, err := s.DeliveryGeneration()
		require.NoError(t, err)
		reqID, _ := admitHelper(t, s, gen, "no-post-proof-sync")
		require.NoError(t, s.FlushRequestAdmission(gen))
		require.NoError(t, s.MarkRequestRunning(reqID))
		reply, err := s.Add(AddMessageOptions{Role: "assistant", Body: "ok", ReplyRequestID: reqID})
		require.NoError(t, err)

		sidecar := filepath.Join(dir, "message-store-generation.json")
		priorProof, err := os.ReadFile(sidecar)
		require.NoError(t, err)

		recoveryGuardSeen := false
		proofExposedDuringSync := false
		origSyncDir := s.fs.syncDir
		s.fs.syncDir = func(d string) error {
			cur, rErr := os.ReadFile(sidecar)
			if rErr == nil {
				var m map[string]any
				_ = json.Unmarshal(cur, &m)
				if m["unconfirmed"] == true {
					recoveryGuardSeen = true
				} else if string(cur) != string(priorProof) && m["publication"] != nil {
					proofExposedDuringSync = true
				}
			}
			return origSyncDir(d)
		}
		require.NoError(t, s.CommitScheduledReply(reqID, reply.ID, func() bool { return true }))
		s.fs.syncDir = origSyncDir

		require.True(t, recoveryGuardSeen)
		require.False(t, proofExposedDuringSync)
		st, ok := s.GetCommittedRequestState(reqID, gen)
		require.True(t, ok)
		require.NotNil(t, st.ReplyMessageID)
		require.Equal(t, reply.ID, *st.ReplyMessageID)
	})

	t.Run("boot reconciliation retires unconfirmed generation without receiptStates", func(t *testing.T) {
		dir := t.TempDir()
		s := openTestMessageStore(t, dir)
		oldGen, err := s.DeliveryGeneration()
		require.NoError(t, err)

		guard := fmt.Sprintf(`{"generation":%q,"unconfirmed":true}`, oldGen)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "message-store-generation.json"), []byte(guard), 0o600))

		reopened := openTestMessageStore(t, dir)
		require.False(t, reopened.CanAcceptDelivery(oldGen))
		require.NoError(t, reopened.ReconcileInterruptedPublication())

		freshGen, err := reopened.DeliveryGeneration()
		require.NoError(t, err)
		require.NotEqual(t, oldGen, freshGen)
	})

	t.Run("tombstone, directory replacement, and invalidation refuse linked receipts", func(t *testing.T) {
		for _, condition := range []string{"tombstone", "directory replacement", "delivery invalidation"} {
			t.Run(condition, func(t *testing.T) {
				root := t.TempDir()
				parent := filepath.Join(root, "conversations")
				dir := filepath.Join(parent, "project")
				require.NoError(t, os.MkdirAll(dir, 0o755))

				s := openTestMessageStore(t, dir)
				gen, err := s.DeliveryGeneration()
				require.NoError(t, err)
				reqID, _ := admitHelper(t, s, gen, "scoped")
				require.NoError(t, s.FlushRequestAdmission(gen))
				require.NoError(t, s.MarkRequestRunning(reqID))
				reply, err := s.Add(AddMessageOptions{Role: "assistant", Body: "reply", ReplyRequestID: reqID})
				require.NoError(t, err)
				require.NoError(t, s.CommitScheduledReply(reqID, reply.ID, func() bool { return true }))
				st, ok := s.GetCommittedRequestState(reqID, gen)
				require.True(t, ok)
				require.NotNil(t, st.ReplyMessageID)

				switch condition {
				case "tombstone":
					tomb := fmt.Sprintf(`[{"id":"project","dir":%q,"tombstonedAt":"now"}]`, dir)
					require.NoError(t, os.WriteFile(filepath.Join(parent, "tombstones.json"), []byte(tomb), 0o600))
				case "directory replacement":
					retired := filepath.Join(parent, "retired")
					require.NoError(t, os.Rename(dir, retired))
					require.NoError(t, os.MkdirAll(dir, 0o755))
					for _, name := range []string{"message-store-generation.json", "messages.json"} {
						data, rErr := os.ReadFile(filepath.Join(retired, name))
						require.NoError(t, rErr)
						require.NoError(t, os.WriteFile(filepath.Join(dir, name), data, 0o600))
					}
				case "delivery invalidation":
					require.NoError(t, s.InvalidateDeliveryGeneration())
				}

				reused := openTestMessageStore(t, dir)
				_, ok = reused.GetCommittedRequestState(reqID, gen)
				require.False(t, ok)
			})
		}
	})

	t.Run("concurrent GetCommittedRequestState during healthy checkpoints never latches", func(t *testing.T) {
		dir := t.TempDir()
		s := openTestMessageStore(t, dir)
		gen, err := s.DeliveryGeneration()
		require.NoError(t, err)

		reqID, _ := admitHelper(t, s, gen, "concurrent")
		require.NoError(t, s.FlushRequestAdmission(gen))

		stop := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
						st, ok := s.GetCommittedRequestState(reqID, gen)
						if ok {
							_ = st.ExecutionState
						}
					}
				}
			}()
		}

		for i := 0; i < 10; i++ {
			order := i
			require.NoError(t, s.SaveQueuedRequest(reqID, fmt.Sprintf("text-%d", i), "queue", false, &order))
		}
		require.NoError(t, s.MarkRequestRunning(reqID))
		reply, err := s.Add(AddMessageOptions{Role: "assistant", Body: "done", ReplyRequestID: reqID})
		require.NoError(t, err)
		require.NoError(t, s.CommitScheduledReply(reqID, reply.ID, func() bool { return s.MatchesGeneration(gen) }))
		close(stop)
		wg.Wait()

		st, ok := s.GetCommittedRequestState(reqID, gen)
		require.True(t, ok)
		require.Equal(t, "completed", st.ExecutionState)
		require.NotNil(t, st.ReplyMessageID)
		require.Equal(t, reply.ID, *st.ReplyMessageID)
	})

	t.Run("encrypted two-phase checkpoint, reply proof and crash reconciliation round-trip", func(t *testing.T) {
		dir := t.TempDir()
		key := "two-phase-enc-key"
		s := openTestMessageStore(t, dir, key)
		gen, err := s.DeliveryGeneration()
		require.NoError(t, err)

		reqID, _ := admitHelper(t, s, gen, "secret prompt")
		require.NoError(t, s.FlushRequestAdmission(gen))
		require.NoError(t, s.MarkRequestRunning(reqID))
		reply, err := s.Add(AddMessageOptions{Role: "assistant", Body: "secret reply", ReplyRequestID: reqID})
		require.NoError(t, err)
		require.NoError(t, s.CommitScheduledReply(reqID, reply.ID, func() bool { return s.MatchesGeneration(gen) }))

		// messages.json is encrypted while message-store-generation.json remains plain JSON.
		rawHist, err := os.ReadFile(filepath.Join(dir, "messages.json"))
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(string(rawHist), "ENC:"))
		require.NotContains(t, string(rawHist), "secret reply")

		rawGen, err := os.ReadFile(filepath.Join(dir, "message-store-generation.json"))
		require.NoError(t, err)
		require.False(t, strings.HasPrefix(string(rawGen), "ENC:"))

		reopened := openTestMessageStore(t, dir, key)
		st, ok := reopened.GetCommittedRequestState(reqID, gen)
		require.True(t, ok)
		require.Equal(t, "completed", st.ExecutionState)
		require.NotNil(t, st.ReplyMessageID)
		require.Equal(t, reply.ID, *st.ReplyMessageID)

		// Unconfirmed guard with cancelled ID removes cancelled row on recovery.
		cancelID, _ := admitHelper(t, reopened, gen, "will-cancel")
		require.NoError(t, reopened.FlushRequestAdmission(gen))
		var meta generationMetadata
		genBytes, err := os.ReadFile(filepath.Join(dir, "message-store-generation.json"))
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(genBytes, &meta))
		meta.Unconfirmed = true
		meta.Cancelled = []string{cancelID}
		guardBytes, err := json.Marshal(meta)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "message-store-generation.json"), guardBytes, 0o600))

		recovered := openTestMessageStore(t, dir, key)
		require.NoError(t, recovered.ReconcileInterruptedPublication())
		_, exists := recovered.GetByID(cancelID)
		require.False(t, exists)
		require.True(t, recovered.WasRequestCancelled(cancelID))
	})

	t.Run("hydration retains receipt without inventing link for decoy reply with identical body", func(t *testing.T) {
		dir := t.TempDir()
		s := openTestMessageStore(t, dir)
		gen, err := s.DeliveryGeneration()
		require.NoError(t, err)
		reqID, _ := admitHelper(t, s, gen, "hydrate this")
		require.NoError(t, s.FlushRequestAdmission(gen))
		require.NoError(t, s.MarkRequestRunning(reqID))
		reply, err := s.Add(AddMessageOptions{Role: "assistant", Body: "same text", ReplyRequestID: reqID})
		require.NoError(t, err)
		require.NoError(t, s.CommitScheduledReply(reqID, reply.ID, func() bool { return s.MatchesGeneration(gen) }))

		hydratingWriter := openTestMessageStore(t, dir)
		decoy := reply
		decoy.ID = uuid.NewString()
		decoy.ReplyRequestID = uuid.NewString()
		hydratingWriter.Hydrate([]types.StoredMessage{decoy})
		require.NoError(t, hydratingWriter.Flush(true))

		reopened := openTestMessageStore(t, dir)
		_, hasOrigReply := reopened.GetByID(reply.ID)
		require.False(t, hasOrigReply)
		for _, reader := range []*MessageStore{s, hydratingWriter, reopened} {
			st, ok := reader.GetCommittedRequestState(reqID, gen)
			require.True(t, ok)
			require.Equal(t, "completed", st.ExecutionState)
			require.Nil(t, st.ReplyMessageID)
		}
	})

	t.Run("failed ordinary write latches canonical path for another live store", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("chmod read-only does not block root")
		}
		dir := t.TempDir()
		defer os.Chmod(dir, 0o755)

		s := openTestMessageStore(t, dir)
		gen, err := s.DeliveryGeneration()
		require.NoError(t, err)
		reqID, _ := admitHelper(t, s, gen, "latch-check")
		require.NoError(t, s.FlushRequestAdmission(gen))
		require.NoError(t, s.MarkRequestRunning(reqID))
		reply, err := s.Add(AddMessageOptions{Role: "assistant", Body: "reply", ReplyRequestID: reqID})
		require.NoError(t, err)
		require.NoError(t, s.CommitScheduledReply(reqID, reply.ID, func() bool { return s.MatchesGeneration(gen) }))

		other := openTestMessageStore(t, dir)
		other.AddSimple("user", "triggers write failure")
		require.NoError(t, os.Chmod(dir, 0o500))
		err = other.Flush(true)
		require.NoError(t, os.Chmod(dir, 0o755))
		require.Error(t, err)

		// Process-global latch refuses committed lookup on both existing and newly opened stores.
		_, ok := s.GetCommittedRequestState(reqID, gen)
		require.False(t, ok)
		sameProc := openTestMessageStore(t, dir)
		_, ok = sameProc.GetCommittedRequestState(reqID, gen)
		require.False(t, ok)
	})
}

func TestScheduledDeliveryAdmissionQueueAndRejectionCache(t *testing.T) {
	t.Run("AdmitScheduledRequest, conflict detection, cancellation, queue reorder and pop", func(t *testing.T) {
		dir := t.TempDir()
		s := openTestMessageStore(t, dir)
		gen, err := s.DeliveryGeneration()
		require.NoError(t, err)

		fp1, err := RequestFingerprint("hello <world> & friends", "conv-1", nil, nil, "queue", json.RawMessage(`{"schema": {"type": "object"}, "type": "json_schema"}`))
		require.NoError(t, err)
		// Verify exact JSON.stringify parity (no HTML escaping, caller key order preserved).
		expectedRaw := `["hello <world> & friends","conv-1",[],[],"queue",{"schema":{"type":"object"},"type":"json_schema"}]`
		sum := sha256.Sum256([]byte(expectedRaw))
		require.Equal(t, hex.EncodeToString(sum[:]), fp1)

		reqID1 := uuid.NewString()
		msg1, err := s.AdmitScheduledRequest(ScheduledRequestAdmission{
			RequestID:       strings.ToUpper(reqID1),
			StoreGeneration: gen,
			ConversationID:  "conv-1",
			Text:            "hello <world> & friends",
			Fingerprint:     fp1,
			BusyPolicy:      "queue",
		})
		require.NoError(t, err)
		require.Equal(t, reqID1, msg1.ID)

		// Idempotent replay with same fingerprint succeeds.
		replay, err := s.AdmitScheduledRequest(ScheduledRequestAdmission{
			RequestID:       reqID1,
			StoreGeneration: gen,
			ConversationID:  "conv-1",
			Text:            "hello <world> & friends",
			Fingerprint:     fp1,
			BusyPolicy:      "queue",
		})
		require.NoError(t, err)
		require.Equal(t, msg1.ID, replay.ID)

		// Reusing requestId with different fingerprint -> ErrRequestIDConflict.
		_, err = s.AdmitScheduledRequest(ScheduledRequestAdmission{
			RequestID:       reqID1,
			StoreGeneration: gen,
			ConversationID:  "conv-1",
			Text:            "different",
			Fingerprint:     "different-fp",
			BusyPolicy:      "queue",
		})
		require.ErrorIs(t, err, ErrRequestIDConflict)

		// Wrong generation -> ErrStoreGenerationChanged.
		_, err = s.AdmitScheduledRequest(ScheduledRequestAdmission{
			RequestID:       uuid.NewString(),
			StoreGeneration: uuid.NewString(),
			ConversationID:  "conv-1",
			Text:            "wrong gen",
			Fingerprint:     "fp",
			BusyPolicy:      "queue",
		})
		require.ErrorIs(t, err, ErrStoreGenerationChanged)

		// Add second queued request, save orders, reorder, pop, and cancel.
		reqID2 := uuid.NewString()
		_, err = s.AdmitScheduledRequest(ScheduledRequestAdmission{
			RequestID:       reqID2,
			StoreGeneration: gen,
			ConversationID:  "conv-1",
			Text:            "second",
			Fingerprint:     "fp2",
			BusyPolicy:      "queue",
		})
		require.NoError(t, err)

		o0 := s.NextQueueOrder()
		require.Equal(t, 0, o0)
		require.NoError(t, s.SaveQueuedRequest(reqID1, "first-edited", "queue", false, &o0))
		o1 := s.NextQueueOrder()
		require.Equal(t, 1, o1)
		require.NoError(t, s.SaveQueuedRequest(reqID2, "second-edited", "queue", false, &o1))

		// Reorder: reqID2 before reqID1.
		require.NoError(t, s.ReorderQueue([]string{reqID2, reqID1}))
		queued := s.GetQueuedMessages()
		require.Len(t, queued, 2)
		require.Equal(t, reqID2, queued[0].ID)
		require.Equal(t, reqID1, queued[1].ID)

		// Cancel reqID1 removes it and prevents re-admission.
		cancelled, err := s.CancelQueuedRequest(reqID1)
		require.NoError(t, err)
		require.True(t, cancelled)
		require.True(t, s.WasRequestCancelled(reqID1))
		_, err = s.AdmitScheduledRequest(ScheduledRequestAdmission{
			RequestID:       reqID1,
			StoreGeneration: gen,
			ConversationID:  "conv-1",
			Text:            "retry cancelled",
			Fingerprint:     fp1,
			BusyPolicy:      "queue",
		})
		require.ErrorIs(t, err, ErrRequestOutcomeUnknown)

		// PopNextQueued transitions reqID2 to running.
		popped, err := s.PopNextQueued()
		require.NoError(t, err)
		require.NotNil(t, popped)
		require.Equal(t, reqID2, popped.ID)
		require.Equal(t, "running", popped.ApiRequest.State)
		require.Len(t, s.GetRunningRequestsForRecovery(), 1)
		require.Empty(t, s.GetPendingRequestsForRecovery())

		// MarkRequestFailed with partial reply proof links partial reply.
		partial, err := s.Add(AddMessageOptions{Role: "assistant", Body: "partial", ReplyRequestID: reqID2})
		require.NoError(t, err)
		require.NoError(t, s.MarkRequestFailed(reqID2, &ReplyProof{ReplyMessageID: partial.ID}))
		st, ok := s.GetCommittedRequestState(reqID2, gen)
		require.True(t, ok)
		require.Equal(t, "failed", st.ExecutionState)
		require.NotNil(t, st.ReplyMessageID)
		require.Equal(t, partial.ID, *st.ReplyMessageID)

		// MarkRequestOutcomeUnknown.
		reqID3 := uuid.NewString()
		_, err = s.AdmitScheduledRequest(ScheduledRequestAdmission{
			RequestID:       reqID3,
			StoreGeneration: gen,
			ConversationID:  "conv-1",
			Text:            "unknown-target",
			Fingerprint:     "fp3",
			BusyPolicy:      "steer",
		})
		require.NoError(t, err)
		require.NoError(t, s.MarkRequestOutcomeUnknown(reqID3))
		_, err = s.AdmitScheduledRequest(ScheduledRequestAdmission{
			RequestID:       reqID3,
			StoreGeneration: gen,
			ConversationID:  "conv-1",
			Text:            "unknown-target",
			Fingerprint:     "fp3",
			BusyPolicy:      "steer",
		})
		require.ErrorIs(t, err, ErrRequestOutcomeUnknown)
	})

	t.Run("1000-entry permanent rejection cache FIFO eviction and conflict detection", func(t *testing.T) {
		require.True(t, IsPermanentValidationRejection("text is required and must be non-empty"))
		require.True(t, IsPermanentValidationRejection("Uploaded file not found"))
		require.False(t, IsPermanentValidationRejection("AGENT_BUSY"))
		require.False(t, IsPermanentValidationRejection("NEED_AUTH"))

		cache := NewRejectedReceiptCache(0) // defaults to 1000
		firstID := uuid.NewString()
		cache.Record(firstID, "fp-0", types.StoredApiRequestOutcome{Accepted: false, Error: "Uploaded file not found"})

		// Replay with same fingerprint (case-insensitive ID).
		out, hit, err := cache.Check(strings.ToUpper(firstID), "fp-0")
		require.NoError(t, err)
		require.True(t, hit)
		require.Equal(t, "Uploaded file not found", out.Error)

		// Conflict with different fingerprint.
		_, hit, err = cache.Check(firstID, "fp-other")
		require.False(t, hit)
		require.ErrorIs(t, err, ErrRequestIDConflict)

		// Fill beyond 1000 entries -> FIFO evicts firstID.
		for i := 1; i <= MaxRejectedReceipts; i++ {
			cache.Record(uuid.NewString(), fmt.Sprintf("fp-%d", i), types.StoredApiRequestOutcome{
				Accepted: false,
				Error:    "Uploaded file not found",
			})
		}
		require.Equal(t, MaxRejectedReceipts, cache.Len())
		_, hit, err = cache.Check(firstID, "fp-0")
		require.NoError(t, err)
		require.False(t, hit)
	})
}

func TestMessagePagingAndUsageEnrichment(t *testing.T) {
	t.Run("ParseMessagePageQuery validation", func(t *testing.T) {
		q, err := ParseMessagePageQuery(nil, nil)
		require.NoError(t, err)
		require.Nil(t, q)

		q, err = ParseMessagePageQuery([]string{"20"}, nil)
		require.NoError(t, err)
		require.Equal(t, 20, *q.Limit)
		require.Nil(t, q.Before)

		q, err = ParseMessagePageQuery([]string{"1"}, []string{"m3"})
		require.NoError(t, err)
		require.Equal(t, 1, *q.Limit)
		require.Equal(t, "m3", *q.Before)

		q, err = ParseMessagePageQuery([]string{"500"}, nil)
		require.NoError(t, err)
		require.Equal(t, 500, *q.Limit)

		for _, bad := range []string{"0", "501", "2.5", "-1", "+5", "1e2", "abc", "", " 5", "99999999999999999999"} {
			_, err := ParseMessagePageQuery([]string{bad}, nil)
			require.ErrorIs(t, err, ErrInvalidPageLimit, "limit=%q", bad)
		}
		_, err = ParseMessagePageQuery([]string{"1", "2"}, nil)
		require.ErrorIs(t, err, ErrInvalidPageLimit)

		_, err = ParseMessagePageQuery(nil, []string{""})
		require.ErrorIs(t, err, ErrInvalidPageBefore)
		_, err = ParseMessagePageQuery(nil, []string{"m1", "m2"})
		require.ErrorIs(t, err, ErrInvalidPageBefore)
	})

	t.Run("SliceMessagePage and MessageStore.Page", func(t *testing.T) {
		dir := t.TempDir()
		s := openTestMessageStore(t, dir)
		ids := make([]string, 5)
		for i := 0; i < 5; i++ {
			ids[i] = s.AddSimple("user", fmt.Sprintf("m%d", i+1)).ID
		}

		lim2 := 2
		msgs, hasMore, found := s.Page(&lim2, nil)
		require.True(t, found)
		require.True(t, hasMore)
		require.Equal(t, []string{ids[3], ids[4]}, []string{msgs[0].ID, msgs[1].ID})

		msgs, hasMore, found = s.Page(&lim2, &ids[3])
		require.True(t, found)
		require.True(t, hasMore)
		require.Equal(t, []string{ids[1], ids[2]}, []string{msgs[0].ID, msgs[1].ID})

		msgs, hasMore, found = s.Page(&lim2, &ids[0])
		require.True(t, found)
		require.False(t, hasMore)
		require.Empty(t, msgs)

		missing := "missing"
		_, _, found = s.Page(&lim2, &missing)
		require.False(t, found)
	})

	t.Run("EnrichMessagesWithActivityUsage attaches usage and strips internal proof fields", func(t *testing.T) {
		msgs := []types.StoredMessage{
			{
				ID: "req-1", Role: "user", Body: "hi", CreatedAt: "t1",
				ApiRequest: &types.StoredApiRequest{
					Fingerprint:      "fp",
					Text:             "hi",
					BusyPolicy:       "reject",
					State:            "completed",
					ReplyMessageID:   "rep-1",
					ReplyCommitEpoch: "old",
					ReplyPublication: "epoch-1",
				},
			},
			{
				ID: "rep-1", Role: "assistant", Body: "hey", CreatedAt: "t2",
				ActivityID:     "act-1",
				ReplyRequestID: "req-1",
			},
			{
				ID: "rep-2", Role: "assistant", Body: "no-act", CreatedAt: "t3",
			},
		}
		acts := []types.StoredActivityEntry{
			{ID: "act-1", CreatedAt: "t2", Story: []types.StoredStoryEntry{}, Usage: &types.TokenUsage{InputTokens: 100, OutputTokens: 200}},
		}
		pub := EnrichMessagesWithActivityUsage(msgs, acts)
		require.Len(t, pub, 3)
		require.Nil(t, pub[0].Usage)
		require.NotNil(t, pub[0].ApiRequest)
		require.Equal(t, "completed", pub[0].ApiRequest.State)
		require.Equal(t, "req-1", pub[1].RequestID)
		require.Equal(t, &types.TokenUsage{InputTokens: 100, OutputTokens: 200}, pub[1].Usage)
		require.Nil(t, pub[2].Usage)
	})
}

func TestUnreadableHistorySurvivesFailedAdmissionHydrationAndShutdown(t *testing.T) {
	for _, wrong := range []string{"", "wrong"} {
		t.Run("reader-"+wrong, func(t *testing.T) {
			dir := t.TempDir()
			const key = "original-key"
			writer := openTestMessageStore(t, dir, key)
			m := writer.AddSimple("user", "private")
			require.NoError(t, writer.Close())
			activity := NewActivityStore(ActivityStoreOptions{DataDir: dir, EncryptionKey: key})
			entry := activity.Append([]types.StoredStoryEntry{{ID: "event", Message: "private"}})
			require.NoError(t, activity.Close())
			before, err := os.ReadFile(writer.StorePath())
			require.NoError(t, err)
			events, err := os.ReadFile(activity.Path())
			require.NoError(t, err)
			reader := openTestMessageStore(t, dir, wrong)
			_, err = reader.Add(AddMessageOptions{Role: "user", Body: "overwrite"})
			require.ErrorIs(t, err, ErrHistoryUnavailable)
			reader.Hydrate([]types.StoredMessage{{ID: "other", Role: "user"}})
			require.ErrorIs(t, reader.FlushCompletedTurn(), ErrHistoryUnavailable)
			require.NoError(t, reader.Close())
			unreadable := NewActivityStore(ActivityStoreOptions{DataDir: dir, EncryptionKey: wrong})
			unreadable.Append(nil)
			unreadable.Hydrate([]types.StoredActivityEntry{{ID: "other"}})
			require.NoError(t, unreadable.Close())
			after, err := os.ReadFile(writer.StorePath())
			require.NoError(t, err)
			require.Equal(t, before, after)
			after, err = os.ReadFile(activity.Path())
			require.NoError(t, err)
			require.Equal(t, events, after)
			require.Equal(t, []types.StoredMessage{m}, openTestMessageStore(t, dir, key).All())
			reopened := NewActivityStore(ActivityStoreOptions{DataDir: dir, EncryptionKey: key})
			defer reopened.Close()
			require.Equal(t, []types.StoredActivityEntry{entry}, reopened.All())
		})
	}
}

func TestOnlyTheFailedWriterCanReproveAnOrdinaryWrite(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod cannot make a temporary directory unwritable to root")
	}
	for _, tc := range []string{"recover", "rotated", "hard-failure", "unconfirmed"} {
		t.Run(tc, func(t *testing.T) {
			dir := t.TempDir()
			s := openTestMessageStore(t, dir, "encrypted")
			gen, err := s.DeliveryGeneration()
			require.NoError(t, err)
			id, _ := admitHelper(t, s, gen, "completed")
			require.NoError(t, s.FlushRequestAdmission(gen))
			require.NoError(t, s.MarkRequestRunning(id))
			reply, err := s.Add(AddMessageOptions{Role: "assistant", Body: "reply", ReplyRequestID: id})
			require.NoError(t, err)
			require.NoError(t, s.CommitScheduledReply(id, reply.ID, func() bool { return s.MatchesGeneration(gen) }))
			peer := openTestMessageStore(t, dir, "encrypted")
			require.NoError(t, os.Chmod(dir, 0500))
			defer os.Chmod(dir, 0700)
			s.AddSimple("user", "write failed")
			require.Error(t, s.Flush(true))
			require.False(t, s.PrepareDelivery(gen))
			require.NoError(t, os.Chmod(dir, 0700))
			require.False(t, peer.PrepareDelivery(gen))
			require.False(t, s.PrepareDelivery(uuid.NewString()))
			require.False(t, s.CanAcceptDelivery(gen))
			switch tc {
			case "rotated":
				require.NoError(t, s.InvalidateDeliveryGeneration())
			case "hard-failure":
				peer.LatchDeliveryLookup()
			case "unconfirmed":
				proof, err := s.readGenerationMetadataNoLock()
				require.NoError(t, err)
				proof.Unconfirmed = true
				data, err := json.Marshal(proof)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(s.GenerationPath(), data, 0600))
			}
			if tc != "recover" {
				require.False(t, s.PrepareDelivery(gen))
				require.True(t, s.deliveryLookupLatched())
				return
			}
			require.True(t, s.PrepareDelivery(gen))
			require.True(t, s.CanAcceptDelivery(gen))
			require.Len(t, readDurableHistory(t, dir, "encrypted"), 3)
			state, ok := s.GetCommittedRequestState(id, gen)
			require.True(t, ok)
			require.Equal(t, "completed", state.ExecutionState)
			next, _ := admitHelper(t, s, gen, "next")
			require.NoError(t, s.FlushRequestAdmission(gen))
			require.NoError(t, s.MarkRequestRunning(next))
		})
	}
}

func TestHydrationOrdersMissingRemoteHistoryAndPreservesLocalAuthority(t *testing.T) {
	dir := t.TempDir()
	s := openTestMessageStore(t, dir)
	local := s.AddSimple("user", "my copy")
	remote := []types.StoredMessage{
		{ID: "last", CreatedAt: "2026-03-19T13:00:00Z"},
		{ID: local.ID, Body: "outdated"},
		{ID: "middle", CreatedAt: "2026-03-19T14:00:00+02:00"},
		{ID: "first", CreatedAt: "2026-03-19T11:00:00Z"},
		{ID: "first", Body: "duplicate"},
		{ID: "remote-receipt", ApiRequest: &types.StoredApiRequest{}},
	}
	require.NoError(t, s.MergeHydratedHistory(remote))
	require.NoError(t, s.MergeHydratedHistory(remote))
	require.Equal(t, []types.StoredMessage{remote[3], remote[2], remote[0], local}, readDurableHistory(t, dir))
	require.Equal(t, "last", remote[0].ID)
}

func TestFailedNewAdmissionRequiresRollbackAndOriginalProof(t *testing.T) {
	for _, tc := range []struct {
		name  string
		phase int
	}{
		{"guard", 1}, {"history", 2}, {"confirmation", 3}, {"fence added", 3}, {"another failure", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			s := openTestMessageStore(t, dir, "encrypted")
			gen, err := s.DeliveryGeneration()
			require.NoError(t, err)
			id, _ := admitHelper(t, s, gen, "completed")
			require.NoError(t, s.FlushRequestAdmission(gen))
			require.NoError(t, s.MarkRequestRunning(id))
			reply, err := s.Add(AddMessageOptions{Role: "assistant", Body: "answer", ReplyRequestID: id})
			require.NoError(t, err)
			require.NoError(t, s.CommitScheduledReply(id, reply.ID, func() bool { return s.MatchesGeneration(gen) }))
			peer := openTestMessageStore(t, dir, "encrypted")
			req := ScheduledRequestAdmission{RequestID: uuid.NewString(), Text: "retry", Fingerprint: "retry", StoreGeneration: gen}
			var calls int
			rename := s.fs.rename
			s.fs.rename = func(oldPath, newPath string) error {
				calls++
				if calls == tc.phase {
					return errors.New("injected rename fault")
				}
				return rename(oldPath, newPath)
			}
			_, err = s.AdmitScheduledRequest(req)
			require.ErrorContains(t, err, "injected rename fault")
			s.fs.rename = rename
			_, ok := s.GetByID(req.RequestID)
			require.False(t, ok)
			require.False(t, s.CanAcceptDelivery(gen))
			require.False(t, peer.PrepareDelivery(gen))
			require.False(t, s.PrepareDelivery(uuid.NewString()))
			switch tc.name {
			case "history":
				s.fs.rename = func(oldPath, newPath string) error { return errors.New("proof unavailable") }
				require.False(t, s.PrepareDelivery(gen))
				require.False(t, s.CanAcceptDelivery(gen))
				s.fs.rename = rename
			case "fence added":
				meta, err := s.readGenerationMetadataNoLock()
				require.NoError(t, err)
				meta.Cancelled = []string{req.RequestID}
				data, err := json.Marshal(meta)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(s.GenerationPath(), data, 0600))
				require.False(t, s.PrepareDelivery(gen))
				require.True(t, s.WasRequestCancelled(req.RequestID))
				return
			case "another failure":
				peer.LatchDeliveryLookup()
				require.False(t, s.PrepareDelivery(gen))
				return
			}
			require.True(t, s.PrepareDelivery(gen))
			require.Len(t, readDurableHistory(t, dir, "encrypted"), 2)
			prior, ok := s.GetCommittedRequestState(id, gen)
			require.True(t, ok)
			require.Equal(t, "completed", prior.ExecutionState)
			msg, err := s.AdmitScheduledRequest(req)
			require.NoError(t, err)
			require.Equal(t, req.RequestID, msg.ID)
			require.Len(t, readDurableHistory(t, dir, "encrypted"), 3)
		})
	}
}

func TestAdmissionRecoveryPreservesRepliesAcrossRestart(t *testing.T) {
	for phase, name := range []string{"success", "guard", "history", "confirmation"} {
		for _, prior := range []bool{false, true} {
			for _, suspend := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/prior=%t/suspend=%t", name, prior, suspend), func(t *testing.T) {
					checkAdmissionRestart(t, phase, prior, suspend)
				})
			}
		}
	}
}

func checkAdmissionRestart(t *testing.T, phase int, prior, suspend bool) {
	t.Helper()
	dir := t.TempDir()
	var key string
	if suspend {
		key = "encrypted"
	}
	s := openTestMessageStore(t, dir, key)
	gen, err := s.DeliveryGeneration()
	require.NoError(t, err)
	var replies []types.StoredMessage
	complete := func(id, body string) {
		t.Helper()
		require.NoError(t, s.MarkRequestRunning(id))
		reply, err := s.Add(AddMessageOptions{Role: "assistant", Body: body, ReplyRequestID: id})
		require.NoError(t, err)
		require.NoError(t, s.CommitScheduledReply(id, reply.ID, func() bool { return s.MatchesGeneration(gen) }))
		replies = append(replies, reply)
	}
	if prior {
		id, _ := admitHelper(t, s, gen, "first")
		require.NoError(t, s.FlushRequestAdmission(gen))
		complete(id, "first <reply> & text")
		if suspend {
			require.NoError(t, s.Close())
			s = openTestMessageStore(t, dir, key)
		}
	}
	peer := openTestMessageStore(t, dir, key)
	req := ScheduledRequestAdmission{RequestID: uuid.NewString(), StoreGeneration: gen, Text: "next", Fingerprint: "next", BusyPolicy: "queue"}

	rename := s.fs.rename
	var calls int
	s.fs.rename = func(from, to string) error {
		calls++
		if calls == phase {
			return errors.New("publication interrupted")
		}
		return rename(from, to)
	}
	msg, err := s.AdmitScheduledRequest(req)
	s.fs.rename = rename
	if phase != 0 {
		require.ErrorContains(t, err, "publication interrupted")
		_, found := s.GetByID(req.RequestID)
		require.False(t, found)
		_, committed := s.GetCommittedRequestState(req.RequestID, gen)
		require.False(t, committed)
		require.False(t, peer.PrepareDelivery(gen))
		require.False(t, s.PrepareDelivery(uuid.NewString()))
		if suspend {
			// A rolled-back retirement may resume the writer, but a paused one cannot recover.
			require.NoError(t, s.Quiesce())
			require.False(t, s.PrepareDelivery(gen))
			s.Resume()
		}
		require.False(t, s.CanAcceptDelivery(gen))
		require.True(t, s.PrepareDelivery(gen))
		require.True(t, s.PrepareDelivery(gen))
		history := readDurableHistory(t, dir, key)
		require.Len(t, history, 2*len(replies))
		for _, row := range history {
			require.NotEqual(t, req.RequestID, row.ID)
		}
		for _, reply := range replies {
			state, ok := s.GetCommittedRequestState(reply.ReplyRequestID, gen)
			require.True(t, ok)
			require.Equal(t, &reply.ID, state.ReplyMessageID)
		}
		msg, err = s.AdmitScheduledRequest(req)
	}
	require.NoError(t, err)
	require.Equal(t, req.RequestID, msg.ID)
	replay := req
	replay.RequestID = strings.ToUpper(req.RequestID)
	duplicate, err := s.AdmitScheduledRequest(replay)
	require.NoError(t, err)
	require.Equal(t, msg.ID, duplicate.ID)
	replay.Fingerprint = "different"
	_, err = s.AdmitScheduledRequest(replay)
	require.ErrorIs(t, err, ErrRequestIDConflict)
	replay.StoreGeneration = uuid.NewString()
	_, err = s.AdmitScheduledRequest(replay)
	require.ErrorIs(t, err, ErrStoreGenerationChanged)

	complete(msg.ID, "next response")
	if suspend {
		require.NoError(t, s.Quiesce())
	}
	require.NoError(t, s.Close())
	reopened := openTestMessageStore(t, dir, key)
	require.Len(t, readDurableHistory(t, dir, key), 2*len(replies))
	for _, reply := range replies {
		state, ok := reopened.GetCommittedRequestState(reply.ReplyRequestID, gen)
		require.True(t, ok)
		require.Equal(t, "completed", state.ExecutionState)
		require.Equal(t, &reply.ID, state.ReplyMessageID)
		saved, ok := reopened.GetByID(reply.ID)
		require.True(t, ok)
		require.Equal(t, reply.ReplyRequestID, saved.ReplyRequestID)
		require.Equal(t, reply.Body, saved.Body)
	}
}

func TestAdmissionRecoveryDoesNotRenewUnprovedReplies(t *testing.T) {
	for _, name := range []string{"previous file replaced", "reply edited during rollback", "restart with unconfirmed guard"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			s := openTestMessageStore(t, dir)
			gen, err := s.DeliveryGeneration()
			require.NoError(t, err)
			id, _ := admitHelper(t, s, gen, "first")
			require.NoError(t, s.FlushRequestAdmission(gen))
			require.NoError(t, s.MarkRequestRunning(id))
			reply, err := s.Add(AddMessageOptions{Role: "assistant", Body: "answer", ReplyRequestID: id})
			require.NoError(t, err)
			require.NoError(t, s.CommitScheduledReply(id, reply.ID, func() bool { return s.MatchesGeneration(gen) }))
			if name == "previous file replaced" {
				// Even byte-identical history no longer has a current publication.
				original, err := os.ReadFile(s.StorePath())
				require.NoError(t, err)
				other := filepath.Join(dir, "other.json")
				require.NoError(t, os.WriteFile(other, original, 0600))
				require.NoError(t, os.Rename(other, s.StorePath()))
			}
			req := ScheduledRequestAdmission{RequestID: uuid.NewString(), StoreGeneration: gen, Text: "again", Fingerprint: "again"}
			rename := s.fs.rename
			s.fs.rename = func(from, to string) error {
				if to == s.StorePath() {
					return errors.New("publication interrupted")
				}
				return rename(from, to)
			}
			_, err = s.AdmitScheduledRequest(req)
			s.fs.rename = rename
			require.ErrorContains(t, err, "publication interrupted")
			switch name {
			case "reply edited during rollback":
				require.True(t, s.UpdateBody(reply.ID, "revised text"))
			case "restart with unconfirmed guard":
				require.NoError(t, s.Close())
				ClearUnavailablePathForTests(s.StorePath())
				s = openTestMessageStore(t, dir)
				require.NoError(t, s.ReconcileInterruptedPublication())
			}
			require.True(t, s.PrepareDelivery(gen))
			_, err = s.AdmitScheduledRequest(req)
			require.NoError(t, err)
			state, ok := openTestMessageStore(t, dir).GetCommittedRequestState(id, gen)
			require.True(t, ok)
			require.Equal(t, "completed", state.ExecutionState)
			require.Nil(t, state.ReplyMessageID)
		})
	}
}

func TestRetryLaterDeliveryCheckpoints(t *testing.T) {
	for _, step := range []string{"readmit", "start", "outcome", "completion", "failed"} {
		for phase, label := range []string{"guard", "history", "confirmation"} {
			t.Run(step+"/"+label, func(t *testing.T) {
				dir := t.TempDir()
				s := openTestMessageStore(t, dir, "encrypted")
				gen, err := s.DeliveryGeneration()
				require.NoError(t, err)
				first, _ := admitHelper(t, s, gen, "first")
				id, _ := admitHelper(t, s, gen, "interrupted")
				sibling, _ := admitHelper(t, s, gen, "waiting")
				cancelled, _ := admitHelper(t, s, gen, "cancelled")
				require.NoError(t, s.FlushRequestAdmission(gen))
				cancelledOK, err := s.CancelQueuedRequest(cancelled)
				require.NoError(t, err)
				require.True(t, cancelledOK)
				require.NoError(t, s.MarkRequestRunning(first))
				answer, err := s.Add(AddMessageOptions{Role: "assistant", Body: "earlier <reply> & text", ReplyRequestID: first})
				require.NoError(t, err)
				require.NoError(t, s.CommitScheduledReply(first, answer.ID, nil))
				want := "pending"
				var affectedReply types.StoredMessage
				if step == "completion" || step == "failed" {
					want = "outcome_unknown"
					require.NoError(t, s.MarkRequestRunning(id))
					affectedReply, err = s.Add(AddMessageOptions{Role: "assistant", Body: "uncertain reply", ReplyRequestID: id})
					require.NoError(t, err)
				}
				rename := s.fs.rename
				calls := 0
				s.fs.rename = func(from, to string) error {
					calls++
					if calls == phase+1 {
						return errors.New("short disk failure")
					}
					return rename(from, to)
				}
				switch step {
				case "readmit":
					err = s.FlushRequestAdmission(gen)
				case "start":
					err = s.MarkRequestRunning(id)
				case "outcome":
					err = s.SaveRequestOutcome(id, types.StoredApiRequestOutcome{Accepted: true})
				case "completion":
					err = s.CommitScheduledReply(id, affectedReply.ID, nil)
				case "failed":
					err = s.MarkRequestFailed(id, &ReplyProof{ReplyMessageID: affectedReply.ID})
				}
				s.fs.rename = rename
				require.ErrorContains(t, err, "short disk failure")
				require.False(t, s.CanAcceptDelivery(gen))
				peer := openTestMessageStore(t, dir, "encrypted")
				require.False(t, peer.PrepareDelivery(gen))
				require.False(t, s.PrepareDelivery(uuid.NewString()))
				_, ok := s.GetCommittedRequestState(id, gen)
				require.False(t, ok)
				require.True(t, s.PrepareDelivery(gen))

				check := func(store *MessageStore) {
					t.Helper()
					require.True(t, store.WasRequestCancelled(cancelled))
					earlier, ok := store.GetCommittedRequestState(first, gen)
					require.True(t, ok)
					require.NotNil(t, earlier.ReplyMessageID)
					require.Equal(t, answer.ID, *earlier.ReplyMessageID)
					interrupted, ok := store.GetCommittedRequestState(id, gen)
					require.True(t, ok)
					require.Equal(t, want, interrupted.ExecutionState)
					require.Nil(t, interrupted.ReplyMessageID)
					queued, ok := store.GetCommittedRequestState(sibling, gen)
					require.True(t, ok)
					require.Equal(t, "pending", queued.ExecutionState)
				}
				retry, err := s.AdmitScheduledRequest(ScheduledRequestAdmission{
					RequestID: id, Text: "interrupted", Fingerprint: "interrupted", StoreGeneration: gen,
				})
				if want == "pending" {
					require.NoError(t, err)
					require.Equal(t, id, retry.ID)
				} else {
					require.ErrorIs(t, err, ErrRequestOutcomeUnknown)
				}
				check(s)
				fresh := ScheduledRequestAdmission{RequestID: uuid.NewString(), Text: "later", Fingerprint: "later", StoreGeneration: gen}
				_, err = s.AdmitScheduledRequest(fresh)
				require.NoError(t, err)
				require.NoError(t, s.MarkRequestRunning(fresh.RequestID))
				require.NoError(t, s.Close())
				check(openTestMessageStore(t, dir, "encrypted"))
			})
		}
	}
}

func TestInterruptedSettlementStillRequiresTheOriginalProof(t *testing.T) {
	for _, name := range []string{"another outage", "earlier reply edited", "receipt set changed", "cancellation changed"} {
		t.Run(name, func(t *testing.T) {
			s := openTestMessageStore(t, t.TempDir())
			gen, err := s.DeliveryGeneration()
			require.NoError(t, err)
			earlier, _ := admitHelper(t, s, gen, "done")
			id, _ := admitHelper(t, s, gen, "interrupted")
			require.NoError(t, s.FlushRequestAdmission(gen))
			require.NoError(t, s.MarkRequestRunning(earlier))
			answer, err := s.Add(AddMessageOptions{Role: "assistant", ReplyRequestID: earlier, Body: "original"})
			require.NoError(t, err)
			require.NoError(t, s.CommitScheduledReply(earlier, answer.ID, nil))
			require.NoError(t, s.MarkRequestRunning(id))
			rename := s.fs.rename
			s.fs.rename = func(from, to string) error {
				if to == s.StorePath() {
					return errors.New("unavailable")
				}
				return rename(from, to)
			}
			err = s.MarkRequestFailed(id, nil)
			require.ErrorContains(t, err, "unavailable")
			if name == "another outage" {
				require.False(t, s.PrepareDelivery(gen))
				require.False(t, s.CanAcceptDelivery(gen))
			}
			s.fs.rename = rename
			switch name {
			case "earlier reply edited":
				require.True(t, s.UpdateBody(answer.ID, "revised"))
			case "receipt set changed":
				admitHelper(t, s, gen, "new unconfirmed request")
				require.False(t, s.PrepareDelivery(gen))
				return
			case "cancellation changed":
				meta, err := s.readGenerationMetadataNoLock()
				require.NoError(t, err)
				meta.Cancelled = []string{id}
				data, err := json.Marshal(meta)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(s.GenerationPath(), data, 0600))
				require.False(t, s.PrepareDelivery(gen))
				require.True(t, s.WasRequestCancelled(id))
				return
			}
			require.True(t, s.PrepareDelivery(gen))
			state, ok := s.GetCommittedRequestState(id, gen)
			require.True(t, ok)
			require.Equal(t, "outcome_unknown", state.ExecutionState)
			require.Nil(t, state.ReplyMessageID)
			prior, ok := s.GetCommittedRequestState(earlier, gen)
			require.True(t, ok)
			require.Equal(t, "completed", prior.ExecutionState)
			if name == "earlier reply edited" {
				require.Nil(t, prior.ReplyMessageID)
			} else {
				require.NotNil(t, prior.ReplyMessageID)
			}
		})
	}
}
