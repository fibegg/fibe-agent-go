package fibesync

import (
	"bytes"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"math"
	"strings"
	"time"
	"unicode"
)

const (
	// SyncBodyBudgetBytes is the packing target for one sync request in UTF-8 bytes
	// of the final JSON envelope. Items are never altered: an item larger than this
	// goes alone at full size.
	SyncBodyBudgetBytes = 900 * 1024

	// FibeAPIBodyLimitBytes is the legacy Fibe API body limit (1 MiB) that older
	// deployments enforce with 413/422.
	FibeAPIBodyLimitBytes = 1024 * 1024

	paceMinMs    = 500.0
	paceMaxMs    = 10_000.0
	paceMsPerMiB = 2_000.0

	// MaxIDBytes is the maximum UTF-8 byte length accepted for an item id.
	MaxIDBytes = 255
)

// SyncEntry records one item's id and SHA-1 base64 digest within a SyncBatch.
type SyncEntry struct {
	ID     string
	Digest string
}

// SyncBatch is one HTTP PUT payload assembled from already-escaped JSON items.
type SyncBatch struct {
	// Parts holds each item's compact JSON escaped for embedding inside a JSON string literal.
	Parts   []string
	Entries []SyncEntry
	// Bytes is the exact UTF-8 byte length of SyncBody(Parts, conversationID).
	Bytes int
}

// SyncPlan describes the ordered batches to transmit for a local item array.
type SyncPlan struct {
	// Batches within the budget first, followed by one single-item batch per oversized item.
	// Never empty: when nothing needs to be sent it contains one empty batch.
	Batches []SyncBatch
	// PresentIDs is the set of accepted ids present in the local content (used to forget vanished ids).
	PresentIDs map[string]struct{}
	// RefusedIDs counts plain-object items skipped because the receiver would refuse their id.
	RefusedIDs int
}

// ParseSyncItems parses content as a JSON array of raw items, returning (nil, false)
// when content is not valid JSON or not a JSON array.
func ParseSyncItems(content string) ([]json.RawMessage, bool) {
	trimmed := bytes.TrimSpace([]byte(content))
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, false
	}
	var items []json.RawMessage
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return nil, false
	}
	if items == nil {
		return nil, false
	}
	return items, true
}

// EncodeSyncItems marshals arbitrary Go values into []json.RawMessage without HTML escaping,
// suitable for passing to PlanSyncBatches.
func EncodeSyncItems(items []any) ([]json.RawMessage, error) {
	out := make([]json.RawMessage, len(items))
	for i, item := range items {
		b, err := marshalJSONNoEscape(item)
		if err != nil {
			return nil, err
		}
		out[i] = json.RawMessage(b)
	}
	return out, nil
}

// SyncBody produces the exact JSON envelope:
// {"content":"[<parts joined by ','>]","conversation_id":<json string>}
// byte-identical to marshaling {content: "[" + items.join(",") + "]", conversation_id}.
func SyncBody(parts []string, conversationID string) string {
	var b strings.Builder
	// Pre-size accurately to avoid reallocations on large batches.
	partsLen := 0
	for i, p := range parts {
		if i > 0 {
			partsLen++
		}
		partsLen += len(p)
	}
	convJSON := encodeJSONString(conversationID)
	b.Grow(len(`{"content":"[]","conversation_id":}`) + partsLen + len(convJSON))
	b.WriteString(`{"content":"[`)
	for i, p := range parts {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(p)
	}
	b.WriteString(`]","conversation_id":`)
	b.WriteString(convJSON)
	b.WriteByte('}')
	return b.String()
}

// SyncPaceMs computes the minimum wait in milliseconds before the next flush of the
// same type and conversation after sending bytes: 2s per MiB, clamped to [500ms, 10s].
func SyncPaceMs(nBytes int) float64 {
	proportional := (paceMsPerMiB * float64(nBytes)) / (1024.0 * 1024.0)
	if proportional < paceMinMs {
		return paceMinMs
	}
	if proportional > paceMaxMs {
		return paceMaxMs
	}
	return proportional
}

// SyncPaceDuration returns SyncPaceMs as a time.Duration.
func SyncPaceDuration(nBytes int) time.Duration {
	return time.Duration(math.Round(SyncPaceMs(nBytes) * float64(time.Millisecond)))
}

// ItemDigest computes base64(sha1(compactItemJSON)) matching fibe-sync-batches.ts.
func ItemDigest(compactJSON []byte) string {
	sum := sha1.Sum(compactJSON)
	return base64.StdEncoding.EncodeToString(sum[:])
}

// PlanSyncBatches splits items that are not yet synced into consecutive batches whose
// bodies fit budget (default SyncBodyBudgetBytes). An item bigger than budget goes alone,
// unchanged, after all in-budget batches. Items without an id are ignored; items with an
// invalid id increment RefusedIDs; duplicate ids keep the last occurrence at the first
// insertion position.
func PlanSyncBatches(
	items []json.RawMessage,
	conversationID string,
	isSynced func(id, digest string) bool,
	budget int,
) SyncPlan {
	if budget <= 0 {
		budget = SyncBodyBudgetBytes
	}

	var order []string
	latest := make(map[string][]byte, len(items))
	refusedIDs := 0

	for _, raw := range items {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			// Not a plain JSON object.
			continue
		}

		id, status := extractObjectID(trimmed)
		switch status {
		case idIgnored:
			continue
		case idRefused:
			refusedIDs++
			continue
		case idAccepted:
			compact := compactJSONBytes(trimmed)
			if _, exists := latest[id]; !exists {
				order = append(order, id)
			}
			latest[id] = compact
		}
	}

	overhead := len(SyncBody(nil, conversationID))
	batches := make([]SyncBatch, 0, 1)
	var oversized []SyncBatch
	current := SyncBatch{
		Parts:   []string{},
		Entries: []SyncEntry{},
		Bytes:   overhead,
	}

	for _, id := range order {
		compact := latest[id]
		digest := ItemDigest(compact)
		if isSynced != nil && isSynced(id, digest) {
			continue
		}

		part := escapeForBody(string(compact))
		partBytes := len(part)
		if overhead+partBytes > budget {
			oversized = append(oversized, SyncBatch{
				Parts:   []string{part},
				Entries: []SyncEntry{{ID: id, Digest: digest}},
				Bytes:   overhead + partBytes,
			})
			continue
		}
		if len(current.Parts) > 0 && current.Bytes+1+partBytes > budget {
			batches = append(batches, current)
			current = SyncBatch{
				Parts:   []string{},
				Entries: []SyncEntry{},
				Bytes:   overhead,
			}
		}
		if len(current.Parts) > 0 {
			current.Bytes++
		}
		current.Bytes += partBytes
		current.Parts = append(current.Parts, part)
		current.Entries = append(current.Entries, SyncEntry{ID: id, Digest: digest})
	}

	if len(current.Parts) > 0 {
		batches = append(batches, current)
	}
	batches = append(batches, oversized...)
	if len(batches) == 0 {
		batches = append(batches, current)
	}

	presentIDs := make(map[string]struct{}, len(latest))
	for id := range latest {
		presentIDs[id] = struct{}{}
	}

	return SyncPlan{
		Batches:    batches,
		PresentIDs: presentIDs,
		RefusedIDs: refusedIDs,
	}
}

type idCheckStatus int

const (
	idIgnored idCheckStatus = iota
	idRefused
	idAccepted
)

func extractObjectID(objBytes []byte) (string, idCheckStatus) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(objBytes, &fields); err != nil {
		return "", idIgnored
	}
	rawID, exists := fields["id"]
	if !exists {
		return "", idIgnored
	}
	trimmedID := bytes.TrimSpace(rawID)
	if len(trimmedID) == 0 || bytes.Equal(trimmedID, []byte("null")) {
		return "", idIgnored
	}
	if trimmedID[0] != '"' {
		// Non-string id (number, bool, object, array): refused.
		return "", idRefused
	}
	var id string
	if err := json.Unmarshal(trimmedID, &id); err != nil {
		return "", idRefused
	}
	if id == "" {
		return "", idIgnored
	}
	if !isAcceptedID(id) {
		return "", idRefused
	}
	return id, idAccepted
}

func isAcceptedID(id string) bool {
	if len(id) > MaxIDBytes {
		return false
	}
	for _, r := range id {
		if unicode.Is(unicode.Cc, r) {
			return false
		}
	}
	return true
}

func compactJSONBytes(raw []byte) []byte {
	var buf bytes.Buffer
	buf.Grow(len(raw))
	if err := json.Compact(&buf, raw); err != nil {
		return raw
	}
	return buf.Bytes()
}

// escapeForBody returns JSON text escaped for embedding inside a JSON string literal,
// matching JSON.stringify(json).slice(1, -1) in JavaScript without escaping HTML characters.
func escapeForBody(rawJSON string) string {
	encoded := encodeJSONString(rawJSON)
	if len(encoded) >= 2 {
		return encoded[1 : len(encoded)-1]
	}
	return encoded
}

func encodeJSONString(s string) string {
	b, _ := marshalJSONNoEscape(s)
	return string(b)
}

func marshalJSONNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	out := buf.Bytes()
	if len(out) > 0 && out[len(out)-1] == '\n' {
		out = out[:len(out)-1]
	}
	return out, nil
}
