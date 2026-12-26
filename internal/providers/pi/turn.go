package pi

import (
	"errors"
	"math"
	"strings"
	"sync"

	"github.com/fibegg/fibe-agent-go/internal/provider"
	"github.com/fibegg/fibe-agent-go/internal/types"
)

func strVal(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func contentText(content any) string {
	arr, ok := content.([]any)
	if !ok {
		return ""
	}
	var b strings.Builder
	for _, part := range arr {
		b.WriteString(strVal(provider.AsRecord(part)["text"]))
	}
	return b.String()
}

func lastRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[len(r)-max:])
}

// PiTurn translates Pi RPC session events into StreamingCallbacks and validates turn completion.
type PiTurn struct {
	onChunk   func(string)
	callbacks *provider.StreamingCallbacks

	mu        sync.Mutex
	thinking  bool
	streamed  string
	final     map[string]any
	usage     *types.SessionUsageMetrics
	toolPaths map[string]string
}

// NewPiTurn creates a turn accumulator.
func NewPiTurn(onChunk func(string), callbacks *provider.StreamingCallbacks) *PiTurn {
	return &PiTurn{
		onChunk:   onChunk,
		callbacks: callbacks,
	}
}

func (t *PiTurn) setReasoningLocked(active bool) func() {
	if active == t.thinking {
		return nil
	}
	t.thinking = active
	if t.callbacks == nil {
		return nil
	}
	if active {
		return t.callbacks.OnReasoningStart
	}
	return t.callbacks.OnReasoningEnd
}

// Event processes one untagged Pi session event.
func (t *PiTurn) Event(event map[string]any) {
	evType := strVal(event["type"])
	message := provider.AsRecord(event["message"])

	switch evType {
	case "message_start":
		if strVal(message["role"]) == "assistant" {
			t.mu.Lock()
			t.streamed = ""
			t.final = nil
			t.mu.Unlock()
		}

	case "message_update":
		update := provider.AsRecord(event["assistantMessageEvent"])
		uType := strVal(update["type"])
		switch uType {
		case "text_delta":
			delta := strVal(update["delta"])
			t.mu.Lock()
			endFn := t.setReasoningLocked(false)
			t.streamed += delta
			t.mu.Unlock()
			if endFn != nil {
				endFn()
			}
			if delta != "" && t.onChunk != nil {
				t.onChunk(delta)
			}
		case "thinking_start", "thinking_delta":
			t.mu.Lock()
			startFn := t.setReasoningLocked(true)
			t.mu.Unlock()
			if startFn != nil {
				startFn()
			}
			if uType == "thinking_delta" && t.callbacks != nil && t.callbacks.OnReasoningChunk != nil {
				t.callbacks.OnReasoningChunk(strVal(update["delta"]))
			}
		case "thinking_end":
			t.mu.Lock()
			endFn := t.setReasoningLocked(false)
			t.mu.Unlock()
			if endFn != nil {
				endFn()
			}
		}

	case "message_end":
		role := strVal(message["role"])
		if role == "assistant" {
			complete := contentText(message["content"])
			t.mu.Lock()
			// A repeated end for this message is not another billed step.
			// The next assistant message_start resets final, including after tools.
			if t.final != nil {
				t.mu.Unlock()
				return
			}
			endFn := t.setReasoningLocked(false)
			t.final = message
			var missing string
			if strings.HasPrefix(complete, t.streamed) && len(complete) > len(t.streamed) {
				missing = complete[len(t.streamed):]
			}
			t.mu.Unlock()
			if endFn != nil {
				endFn()
			}
			if missing != "" && t.onChunk != nil {
				t.onChunk(missing)
			}
		}
		if role == "assistant" || role == "toolResult" {
			t.countUsage(message["usage"])
		}

	case "compaction_end":
		t.countUsage(provider.AsRecord(event["result"])["usage"])

	case "tool_execution_start", "tool_execution_update", "tool_execution_end":
		args := provider.AsRecord(event["args"])
		name := strVal(event["toolName"])
		id := strVal(event["toolCallId"])
		if id == "" || name == "" {
			return
		}
		pathVal := strVal(args["path"])
		cmdVal := strVal(args["command"])
		queryVal := strVal(args["pattern"])
		ended := evType == "tool_execution_end"
		t.mu.Lock()
		if evType == "tool_execution_start" {
			if t.toolPaths == nil {
				t.toolPaths = make(map[string]string)
			}
			t.toolPaths[id] = pathVal
		} else if pathVal == "" {
			pathVal = t.toolPaths[id]
		}
		if ended {
			delete(t.toolPaths, id)
		}
		t.mu.Unlock()
		isError, _ := event["isError"].(bool)

		if t.callbacks != nil {
			if evType == "tool_execution_start" && t.callbacks.OnTool != nil {
				t.callbacks.OnTool(provider.ToolEvent{
					Kind:    "tool_call",
					Name:    name,
					Path:    pathVal,
					Command: cmdVal,
				})
			}
			if ended && !isError && name == "write" && pathVal != "" && t.callbacks.OnTool != nil {
				t.callbacks.OnTool(provider.ToolEvent{
					Kind: "file_created",
					Name: name,
					Path: pathVal,
				})
			}
			if t.callbacks.OnToolProgress != nil {
				status := "running"
				if ended {
					if isError {
						status = "failed"
					} else {
						status = "completed"
					}
				}
				var dur *int64
				if d, ok := provider.NumericFloat(event["durationMs"]); ok {
					ms := int64(math.Trunc(d))
					dur = &ms
				}
				resObj := event["result"]
				if resObj == nil {
					resObj = event["partialResult"]
				}
				outStr := lastRunes(contentText(provider.AsRecord(resObj)["content"]), 4096)
				t.callbacks.OnToolProgress(provider.ToolProgressUpdate{
					ID:         id,
					Name:       name,
					Path:       pathVal,
					Command:    cmdVal,
					Query:      queryVal,
					Status:     status,
					DurationMs: dur,
					Output:     outStr,
				})
			}
		}
	}
}

func (t *PiTurn) countUsage(value any) {
	usage := provider.AsRecord(value)
	if len(usage) == 0 {
		return
	}
	inc := provider.BuildSessionUsage(
		usage["input"],
		usage["output"],
		usage["cacheRead"],
		provider.AsRecord(usage["cost"])["total"],
	)
	t.mu.Lock()
	t.usage = provider.AddSessionUsage(t.usage, inc)
	t.mu.Unlock()
}

// EndReasoning closes any open reasoning span.
func (t *PiTurn) EndReasoning() {
	t.mu.Lock()
	endFn := t.setReasoningLocked(false)
	t.mu.Unlock()
	if endFn != nil {
		endFn()
	}
}

// Finish validates the final assistant message and emits accumulated usage callbacks.
func (t *PiTurn) Finish() error {
	t.mu.Lock()
	message := t.final
	usage := t.usage
	t.mu.Unlock()

	stopReason := strVal(message["stopReason"])
	if stopReason == "aborted" {
		return provider.ErrInterrupted
	}
	if stopReason == "error" {
		return PiError(message["errorMessage"])
	}
	if stopReason != "stop" || strings.TrimSpace(contentText(message["content"])) == "" {
		return errors.New("Pi did not return a complete response")
	}
	if usage != nil && t.callbacks != nil {
		if t.callbacks.OnUsage != nil {
			t.callbacks.OnUsage(types.TokenUsage{
				InputTokens:  int(usage.InputTokens),
				OutputTokens: int(usage.OutputTokens),
			})
		}
		if t.callbacks.OnProviderUsage != nil {
			snap := provider.NewUsageSnapshot("pi", "api_key")
			if sp := strVal(message["provider"]); sp != "" {
				snap.Subprovider = &sp
			}
			snap.SessionUsage = usage
			snap.Refreshable = false
			t.callbacks.OnProviderUsage(snap)
		}
	}
	return nil
}
