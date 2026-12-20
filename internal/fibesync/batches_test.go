package fibesync

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPlanSyncBatchesByteIdenticalEnvelope(t *testing.T) {
	items := []any{
		map[string]any{"id": "a", "body": "quote \" backslash \\ newline \n tab \t é 😀 \u0001 <tag>&"},
		map[string]any{"id": "b", "nested": map[string]any{"list": []any{1, nil, true, "x"}}},
	}
	rawItems, err := EncodeSyncItems(items)
	require.NoError(t, err)

	convID := `conv "1"`
	plan := PlanSyncBatches(rawItems, convID, nil, SyncBodyBudgetBytes)
	require.Len(t, plan.Batches, 1)

	body := SyncBody(plan.Batches[0].Parts, convID)

	itemsJSON, err := marshalJSONNoEscape(items)
	require.NoError(t, err)
	expected, err := marshalJSONNoEscape(struct {
		Content        string `json:"content"`
		ConversationID string `json:"conversation_id"`
	}{
		Content:        string(itemsJSON),
		ConversationID: convID,
	})
	require.NoError(t, err)

	require.Equal(t, string(expected), body)
	require.Equal(t, len(body), plan.Batches[0].Bytes)
}

func TestPlanSyncBatchesFiltersDeduplicatesAndSkipsSynced(t *testing.T) {
	rawJSON := `[
		{"id":"keep","body":"old"},
		{"body":"no id"},
		{"id":"","body":"empty id"},
		{"id":null},
		"not an object",
		{"id":42},
		{"id":"` + strings.Repeat("x", 256) + `"},
		{"id":"bad\u0007id"},
		{"id":"same","body":"unchanged"},
		{"id":"keep","body":"new"}
	]`
	items, ok := ParseSyncItems(rawJSON)
	require.True(t, ok)

	sameDigest := ItemDigest([]byte(`{"id":"same","body":"unchanged"}`))
	synced := map[string]string{"same": sameDigest}

	plan := PlanSyncBatches(items, "default", func(id, d string) bool {
		return synced[id] == d
	}, SyncBodyBudgetBytes)

	require.Equal(t, 3, plan.RefusedIDs)
	require.Len(t, plan.PresentIDs, 2)
	require.Contains(t, plan.PresentIDs, "keep")
	require.Contains(t, plan.PresentIDs, "same")
	require.Len(t, plan.Batches, 1)
	require.Equal(t, []string{"keep"}, []string{plan.Batches[0].Entries[0].ID})

	var env struct {
		Content string `json:"content"`
	}
	require.NoError(t, json.Unmarshal([]byte(SyncBody(plan.Batches[0].Parts, "default")), &env))
	var decoded []map[string]any
	require.NoError(t, json.Unmarshal([]byte(env.Content), &decoded))
	require.Equal(t, []map[string]any{{"id": "keep", "body": "new"}}, decoded)
}

func TestPlanSyncBatchesEmptyYieldsSingleEmptyBatch(t *testing.T) {
	plan := PlanSyncBatches(nil, "default", nil, SyncBodyBudgetBytes)
	require.Len(t, plan.Batches, 1)
	body := SyncBody(plan.Batches[0].Parts, "default")
	require.Equal(t, `{"content":"[]","conversation_id":"default"}`, body)
	require.Equal(t, len(body), plan.Batches[0].Bytes)
}

func TestParseSyncItemsOnlyAcceptsArrays(t *testing.T) {
	items, ok := ParseSyncItems(`[{"id":"a"}]`)
	require.True(t, ok)
	require.Len(t, items, 1)

	_, ok = ParseSyncItems(`{"data":"test"}`)
	require.False(t, ok)

	_, ok = ParseSyncItems(`null`)
	require.False(t, ok)

	_, ok = ParseSyncItems(`not json`)
	require.False(t, ok)
}

func TestPlanSyncBatchesPacksBudgetAndSendsOversizedLast(t *testing.T) {
	makeItem := func(id string, size int) any {
		return map[string]string{"id": id, "body": strings.Repeat("b", size)}
	}
	items := []any{
		makeItem("s1", 400_000),
		makeItem("big1", 1_000_000),
		makeItem("s2", 400_000),
		makeItem("s3", 400_000),
		makeItem("big2", 2_000_000),
	}
	rawItems, err := EncodeSyncItems(items)
	require.NoError(t, err)

	plan := PlanSyncBatches(rawItems, "default", nil, SyncBodyBudgetBytes)
	gotIDs := make([][]string, len(plan.Batches))
	for i, b := range plan.Batches {
		ids := make([]string, len(b.Entries))
		for j, e := range b.Entries {
			ids[j] = e.ID
		}
		gotIDs[i] = ids
	}
	require.Equal(t, [][]string{
		{"s1", "s2"},
		{"s3"},
		{"big1"},
		{"big2"},
	}, gotIDs)

	for _, b := range plan.Batches[:2] {
		require.LessOrEqual(t, b.Bytes, SyncBodyBudgetBytes)
	}
	big2 := plan.Batches[3]
	body := SyncBody(big2.Parts, "default")
	require.Equal(t, len(body), big2.Bytes)
	var env struct {
		Content string `json:"content"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &env))
	expectedBig2, err := marshalJSONNoEscape([]any{items[4]})
	require.NoError(t, err)
	require.Equal(t, string(expectedBig2), env.Content)
}

func TestSyncPaceMs(t *testing.T) {
	require.Equal(t, 500.0, SyncPaceMs(0))
	require.Equal(t, 500.0, SyncPaceMs(100*1024))
	require.Equal(t, 2000.0, SyncPaceMs(1024*1024))
	require.Equal(t, 6000.0, SyncPaceMs(3*1024*1024))
	require.Equal(t, 10000.0, SyncPaceMs(50*1024*1024))
}
