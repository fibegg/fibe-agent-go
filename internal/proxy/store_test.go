package proxy

import (
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func sampleRecord(id string, prov ProviderName) CapturedProviderRequest {
	reqBody := `{"model":"claude"}`
	resBody := `{"ok":true}`
	return CapturedProviderRequest{
		ID:        id,
		Timestamp: "2026-12-20T18:00:00.000Z",
		Provider:  prov,
		Request: CapturedRequest{
			Method:  "POST",
			URL:     "https://api.anthropic.com/v1/messages",
			Headers: map[string]string{"content-type": "application/json"},
			Body:    &reqBody,
		},
		Response: CapturedResponse{
			StatusCode:    200,
			StatusMessage: "OK",
			Headers:       map[string]string{"content-type": "application/json"},
			Body:          &resBody,
		},
		DurationMs:    120,
		BytesReceived: 100,
		BytesSent:     50,
	}
}

func TestProviderTrafficStoreBoundedRingEncryptedAndSync(t *testing.T) {
	dir := t.TempDir()
	var mu sync.Mutex
	var syncedConv string
	var syncedContent string

	store := NewProviderTrafficStore(StoreOptions{
		DefaultDataDir:            dir,
		EncryptionKey:             "test-secret-key",
		MaxRecordsPerConversation: 3,
		WriteDebounce:             10 * time.Millisecond,
		OnSyncRawProviders: func(getContent func() string, conversationID string) {
			mu.Lock()
			syncedConv = conversationID
			syncedContent = getContent()
			mu.Unlock()
		},
	})
	defer func() { _ = store.Close() }()

	require.Empty(t, store.All(""))

	for i := 1; i <= 5; i++ {
		store.Append(sampleRecord("id-"+strconv.Itoa(i), ProviderAnthropic), "conv-1")
	}

	// Bounded ring retains the latest 3 records.
	all := store.All("conv-1")
	require.Len(t, all, 3)
	require.Equal(t, []string{"id-3", "id-4", "id-5"}, []string{all[0].ID, all[1].ID, all[2].ID})

	mu.Lock()
	require.Equal(t, "conv-1", syncedConv)
	require.Contains(t, syncedContent, `"id-5"`)
	mu.Unlock()

	require.NoError(t, store.Flush())

	// Disk file is AES-256-GCM encrypted.
	raw, err := os.ReadFile(filepath.Join(dir, "raw-providers.json"))
	require.NoError(t, err)
	require.Contains(t, string(raw), "ENC:")

	// Reload from disk with same key recovers all 3 records.
	store2 := NewProviderTrafficStore(StoreOptions{
		DefaultDataDir: dir,
		EncryptionKey:  "test-secret-key",
	})
	defer func() { _ = store2.Close() }()
	reloaded := store2.All("conv-1")
	require.Len(t, reloaded, 3)
	require.Equal(t, "id-3", reloaded[0].ID)

	// Clear empties records and persists.
	store.Clear("conv-1")
	require.Empty(t, store.All("conv-1"))
	require.NoError(t, store.Flush())
}

func TestProviderTrafficStoreForgetsAnErasedConversation(t *testing.T) {
	dir := t.TempDir()
	store := NewProviderTrafficStore(StoreOptions{DefaultDataDir: dir, WriteDebounce: time.Hour})
	defer func() { _ = store.Close() }()

	earlier := sampleRecord("earlier", ProviderAnthropic)
	store.Append(earlier, "")
	store.Forget("")
	require.Empty(t, store.All(""))

	// An exchange that began before the erase is not kept either.
	store.Append(earlier, "")
	require.Empty(t, store.All(""))
	require.NoError(t, store.Flush())
	require.NoFileExists(t, filepath.Join(dir, "raw-providers.json"))
}

func TestProviderTrafficStoreKeepsNothingForAMissingConversation(t *testing.T) {
	dir := t.TempDir()
	exists := map[string]bool{"default": true, "gone": true}
	var synced []string
	store := NewProviderTrafficStore(StoreOptions{
		DefaultDataDir:     dir,
		DataDirFor:         func(id string) string { return filepath.Join(dir, id) },
		ConversationExists: func(id string) bool { return exists[id] },
		OnSyncRawProviders: func(_ func() string, id string) { synced = append(synced, id) },
		WriteDebounce:      time.Hour,
	})
	defer func() { _ = store.Close() }()

	exists["gone"] = false
	store.Forget("gone")
	// The process of the deleted conversation sends one more request.
	late := sampleRecord("late", ProviderAnthropic)
	late.Timestamp = time.Now().Add(time.Minute).UTC().Format(timestampLayout)
	store.Append(late, "gone")
	store.Append(late, "")
	require.NoError(t, store.Flush())
	require.Equal(t, []string{"default"}, synced)
	require.NoDirExists(t, filepath.Join(dir, "gone"))
}

func TestProviderTrafficReadMissSkipsUnmanagedState(t *testing.T) {
	dir := t.TempDir()
	var resolved []string
	store := NewProviderTrafficStore(StoreOptions{
		ConversationExists: func(id string) bool { return id == "default" },
		DataDirFor: func(id string) string {
			resolved = append(resolved, id)
			return filepath.Join(dir, id)
		},
	})
	defer store.Close()
	require.Equal(t, []CapturedProviderRequest{}, store.All("absent"))
	require.Empty(t, resolved)
	require.Empty(t, store.states)
	require.Empty(t, store.All(""))
	require.Equal(t, []string{"default"}, resolved)
	require.Len(t, store.states, 1)
}
