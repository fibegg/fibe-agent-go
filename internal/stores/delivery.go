package stores

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strings"
	"sync"

	"github.com/fibegg/fibe-agent-go/internal/types"
)

const (
	// MaxRejectedReceipts is the FIFO capacity of the process-memory permanent validation rejection cache.
	MaxRejectedReceipts = 1000
)

var (
	// RequestIDPattern matches UUID v1-v8 case-insensitively.
	RequestIDPattern = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

	// StoreGenerationPattern matches lowercase UUID v4 strictly.
	StoreGenerationPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
)

// NormalizeRequestID validates and lowercases a caller-supplied requestId (UUID v1-v8).
func NormalizeRequestID(raw string) (string, bool) {
	if !RequestIDPattern.MatchString(raw) {
		return "", false
	}
	return strings.ToLower(raw), true
}

// IsValidStoreGeneration reports whether s is a valid lowercase UUID v4 store generation.
func IsValidStoreGeneration(s string) bool {
	return StoreGenerationPattern.MatchString(s)
}

// RequestFingerprint computes the exact SHA-256 hex digest matching orchestrator.service.ts:
// sha256(JSON.stringify([text.trim(), conversationId?.trim() || null, images ?? [], attachmentFilenames ?? [], busyPolicy, ...(responseFormat ? [responseFormat] : [])]))
// preserving exact caller key order in responseFormat and avoiding HTML escaping of '<', '>', '&'.
func RequestFingerprint(
	text string,
	conversationID string,
	images []string,
	attachmentFilenames []string,
	busyPolicy string,
	responseFormat json.RawMessage,
) (string, error) {
	if busyPolicy == "" {
		busyPolicy = "reject"
	}
	var convVal any
	if trimmedConv := strings.TrimSpace(conversationID); trimmedConv != "" {
		convVal = trimmedConv
	}
	if images == nil {
		images = []string{}
	}
	if attachmentFilenames == nil {
		attachmentFilenames = []string{}
	}
	elems := []any{
		strings.TrimSpace(text),
		convVal,
		images,
		attachmentFilenames,
		busyPolicy,
	}
	trimmedRF := bytes.TrimSpace(responseFormat)
	if len(trimmedRF) > 0 && !bytes.Equal(trimmedRF, []byte("null")) {
		var compacted bytes.Buffer
		if err := json.Compact(&compacted, trimmedRF); err != nil {
			return "", err
		}
		elems = append(elems, json.RawMessage(compacted.Bytes()))
	}
	payload, err := marshalCompactNoEscape(elems)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:]), nil
}

// IsPermanentValidationRejection reports whether an API send error belongs in the permanent rejection cache.
// Transient failures (AGENT_BUSY, NEED_AUTH, Conversation not found, etc.) are never cached.
func IsPermanentValidationRejection(errMsg string) bool {
	return errMsg == "text is required and must be non-empty" || errMsg == "Uploaded file not found"
}

type rejectedReceiptEntry struct {
	fingerprint string
	outcome     types.StoredApiRequestOutcome
}

// RejectedReceiptCache is a bounded FIFO ordered map caching permanent payload validation rejections
// keyed by normalized lowercase requestId (max 1000 entries by default).
type RejectedReceiptCache struct {
	mu         sync.Mutex
	maxEntries int
	entries    map[string]rejectedReceiptEntry
	order      []string
}

// NewRejectedReceiptCache creates a RejectedReceiptCache capped at maxEntries (defaults to 1000 if <= 0).
func NewRejectedReceiptCache(maxEntries int) *RejectedReceiptCache {
	if maxEntries <= 0 {
		maxEntries = MaxRejectedReceipts
	}
	return &RejectedReceiptCache{
		maxEntries: maxEntries,
		entries:    make(map[string]rejectedReceiptEntry),
		order:      make([]string, 0),
	}
}

// Check looks up requestID in the rejection cache.
// If present with matching fingerprint, returns (clonedOutcome, true, nil).
// If present with a different fingerprint, returns (nil, false, ErrRequestIDConflict).
// If absent, returns (nil, false, nil).
func (c *RejectedReceiptCache) Check(requestID, fingerprint string) (*types.StoredApiRequestOutcome, bool, error) {
	id := strings.ToLower(requestID)
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[id]
	if !ok {
		return nil, false, nil
	}
	if entry.fingerprint != fingerprint {
		return nil, false, ErrRequestIDConflict
	}
	return cloneOutcome(&entry.outcome), true, nil
}

// Record stores a permanent validation rejection, evicting the oldest entry FIFO if size exceeds maxEntries.
func (c *RejectedReceiptCache) Record(requestID, fingerprint string, outcome types.StoredApiRequestOutcome) {
	id := strings.ToLower(requestID)
	c.mu.Lock()
	defer c.mu.Unlock()
	_, existed := c.entries[id]
	c.entries[id] = rejectedReceiptEntry{
		fingerprint: fingerprint,
		outcome:     *cloneOutcome(&outcome),
	}
	if !existed {
		c.order = append(c.order, id)
		for len(c.entries) > c.maxEntries && len(c.order) > 0 {
			oldest := c.order[0]
			c.order = c.order[1:]
			delete(c.entries, oldest)
		}
	}
}

// Len returns the number of cached rejections.
func (c *RejectedReceiptCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// Clear empties the cache.
func (c *RejectedReceiptCache) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = make(map[string]rejectedReceiptEntry)
	c.order = c.order[:0]
}
