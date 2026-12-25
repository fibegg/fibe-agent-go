package persistence

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/crypto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSequentialJSONWriterEncryptedAndCheckpoint(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "messages.json")

	var mu sync.Mutex
	items := []string{"first"}

	w := NewSequentialJSONWriter(Options{
		FilePath:      target,
		Debounce:      50 * time.Millisecond,
		EncryptionKey: "enc-secret",
		GetSnapshot: func() any {
			mu.Lock()
			defer mu.Unlock()
			out := make([]string, len(items))
			copy(out, items)
			return out
		},
	})
	defer w.Close()

	w.Schedule()
	mu.Lock()
	items = append(items, "second")
	mu.Unlock()
	w.Schedule()

	require.NoError(t, w.Flush(true))

	raw, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Contains(t, string(raw), "ENC:")

	dec, err := crypto.DecryptData(string(raw), "enc-secret")
	require.NoError(t, err)
	assert.Contains(t, dec, `"first"`)
	assert.Contains(t, dec, `"second"`)

	var order []string
	err = w.ScheduleCheckpoint(func() error {
		order = append(order, "cp1")
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"cp1"}, order)

	w.Retire()
	mu.Lock()
	items = append(items, "after-retire")
	mu.Unlock()
	w.Schedule()
	require.NoError(t, w.Flush(false))

	rawAfter, err := os.ReadFile(target)
	require.NoError(t, err)
	decAfter, err := crypto.DecryptData(string(rawAfter), "enc-secret")
	require.NoError(t, err)
	assert.NotContains(t, decAfter, "after-retire")
}

func TestSequentialJSONWriterForgetsFailureAfterSuccessfulWrite(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "conversation")
	target := filepath.Join(dir, "messages.json")
	failures := 0
	w := NewSequentialJSONWriter(Options{
		FilePath:       target,
		GetSnapshot:    func() any { return []string{"message"} },
		OnWriteFailure: func(error) { failures++ },
	})
	defer w.Close()

	// A file in place of the directory makes the write fail.
	require.NoError(t, os.WriteFile(dir, nil, 0o600))
	require.Error(t, w.Flush(true))
	assert.Equal(t, 1, failures)

	require.NoError(t, os.Remove(dir))
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, w.Flush(true))
	assert.FileExists(t, target)
}
