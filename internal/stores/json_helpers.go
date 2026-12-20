package stores

import (
	"bytes"
	"encoding/json"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/types"
)

func isoNow() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
}

// marshalCompactNoEscape serializes v as compact JSON without escaping '<', '>', '&',
// matching JavaScript's JSON.stringify(v).
func marshalCompactNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	b := buf.Bytes()
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	return b, nil
}

// marshalIndentNoEscape serializes v as 2-space pretty JSON without escaping '<', '>', '&',
// matching JavaScript's JSON.stringify(v, null, 2).
func marshalIndentNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	b := buf.Bytes()
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	return b, nil
}

func isJSONArray(data []byte) bool {
	trimmed := bytes.TrimSpace(data)
	return len(trimmed) > 0 && trimmed[0] == '['
}

func cloneStrings(src []string) []string {
	if src == nil {
		return nil
	}
	dst := make([]string, len(src))
	copy(dst, src)
	return dst
}

func cloneStory(src []types.StoredStoryEntry) []types.StoredStoryEntry {
	if src == nil {
		return nil
	}
	dst := make([]types.StoredStoryEntry, len(src))
	copy(dst, src)
	return dst
}

func cloneAttachments(src []types.AttachmentMetadata) []types.AttachmentMetadata {
	if src == nil {
		return nil
	}
	dst := make([]types.AttachmentMetadata, len(src))
	for i, a := range src {
		if a.Size != nil {
			sz := *a.Size
			a.Size = &sz
		}
		dst[i] = a
	}
	return dst
}

func cloneOutcome(src *types.StoredApiRequestOutcome) *types.StoredApiRequestOutcome {
	if src == nil {
		return nil
	}
	cp := *src
	if src.QueueCount != nil {
		qc := *src.QueueCount
		cp.QueueCount = &qc
	}
	return &cp
}

func cloneApiRequest(src *types.StoredApiRequest) *types.StoredApiRequest {
	if src == nil {
		return nil
	}
	cp := *src
	if src.ResponseFormat != nil {
		cp.ResponseFormat = append(json.RawMessage(nil), src.ResponseFormat...)
	}
	cp.Images = cloneStrings(src.Images)
	if src.QueueOrder != nil {
		qo := *src.QueueOrder
		cp.QueueOrder = &qo
	}
	if src.QueuedText != nil {
		qt := *src.QueuedText
		cp.QueuedText = &qt
	}
	cp.Outcome = cloneOutcome(src.Outcome)
	return &cp
}

func cloneAny(v any) any {
	if v == nil {
		return nil
	}
	switch val := v.(type) {
	case map[string]any:
		cp := make(map[string]any, len(val))
		for k, elem := range val {
			cp[k] = cloneAny(elem)
		}
		return cp
	case []any:
		cp := make([]any, len(val))
		for i, elem := range val {
			cp[i] = cloneAny(elem)
		}
		return cp
	default:
		return v
	}
}

// CloneStoredMessage returns a deep copy of m safe for mutation across goroutines.
func CloneStoredMessage(m types.StoredMessage) types.StoredMessage {
	cp := m
	cp.StructuredOutput = cloneAny(m.StructuredOutput)
	cp.Story = cloneStory(m.Story)
	cp.ImageURLs = cloneStrings(m.ImageURLs)
	cp.AttachmentFilenames = cloneStrings(m.AttachmentFilenames)
	cp.Attachments = cloneAttachments(m.Attachments)
	cp.ApiRequest = cloneApiRequest(m.ApiRequest)
	return cp
}

func cloneTurnProgress(src *types.TurnProgress) *types.TurnProgress {
	if src == nil {
		return nil
	}
	cp := &types.TurnProgress{
		Plan:  make([]types.PlanStep, len(src.Plan)),
		Tools: make([]types.ToolActivity, len(src.Tools)),
	}
	copy(cp.Plan, src.Plan)
	for i, t := range src.Tools {
		if t.ExitCode != nil {
			ec := *t.ExitCode
			t.ExitCode = &ec
		}
		if t.DurationMs != nil {
			dm := *t.DurationMs
			t.DurationMs = &dm
		}
		cp.Tools[i] = t
	}
	return cp
}

func cloneTokenUsage(src *types.TokenUsage) *types.TokenUsage {
	if src == nil {
		return nil
	}
	cp := *src
	return &cp
}

// CloneStoredActivity returns a deep copy of a safe for mutation across goroutines.
func CloneStoredActivity(a types.StoredActivityEntry) types.StoredActivityEntry {
	cp := a
	if a.Story == nil {
		cp.Story = []types.StoredStoryEntry{}
	} else {
		cp.Story = cloneStory(a.Story)
	}
	cp.Progress = cloneTurnProgress(a.Progress)
	cp.Usage = cloneTokenUsage(a.Usage)
	return cp
}
