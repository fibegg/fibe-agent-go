package orchestrator

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/provider"
	"github.com/fibegg/fibe-agent-go/internal/stores"
	"github.com/fibegg/fibe-agent-go/internal/types"
	"github.com/google/uuid"
)

const (
	maxPlanSteps     = 50
	maxProgressTools = 24
	maxToolIDLen     = 200
	maxPreviewInput  = 2048
	maxSanitizedLen  = 500
)

var (
	privateKeyPattern     = regexp.MustCompile(`-----BEGIN [^-]*PRIVATE KEY-----`)
	apiKeyLogPattern      = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{8,}|AIza[A-Za-z0-9_-]{8,})\b`)
	secretFieldLogPattern = regexp.MustCompile(`(?i)(\b(?:authorization|x-api-key|[\w-]*(?:api[-_]?key|token|password|secret))["']?\s*[:=]\s*)(?:"[^"\r\n]*"|'[^'\r\n]*'|(?:(?:Bearer|Basic)\s+)?(?:\[redacted\]|[^\s,;}\]]+))`)
	authSchemeLogPattern  = regexp.MustCompile(`(?i)\b(Bearer|Basic)\s+[A-Za-z0-9._~+/-]+=*`)
	urlCredLogPattern     = regexp.MustCompile(`(?i)\b(https?://)[^/\s@]+@`)
)

// SanitizeLogValue strips terminal control sequences, redacts credentials/tokens/API keys,
// and truncates to 500 characters (matching sanitize-log-value.ts).
func SanitizeLogValue(value string) string {
	s := types.StripANSI(value)
	s = secretFieldLogPattern.ReplaceAllString(s, `${1}[redacted]`)
	s = authSchemeLogPattern.ReplaceAllString(s, `${1} [redacted]`)
	s = urlCredLogPattern.ReplaceAllString(s, `${1}[redacted]@`)
	s = apiKeyLogPattern.ReplaceAllString(s, `[redacted]`)
	return sliceRunes(s, maxSanitizedLen)
}

func previewString(value any) string {
	s, ok := value.(string)
	if !ok {
		return ""
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return ""
	}
	if privateKeyPattern.MatchString(s) {
		return "[redacted]"
	}
	return SanitizeLogValue(sliceRunes(trimmed, maxPreviewInput))
}

func sliceRunes(s string, max int) string {
	if len(s) <= max {
		return s
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

func normalizePlanStatus(raw any) string {
	s := ""
	if raw != nil {
		s = fmt.Sprint(raw)
	}
	norm := strings.ToLower(strings.ReplaceAll(s, "_", ""))
	switch norm {
	case "completed", "done":
		return "completed"
	case "inprogress", "running":
		return "in_progress"
	case "cancelled", "canceled":
		return "cancelled"
	default:
		return "pending"
	}
}

func parsePlanSteps(value any) ([]types.PlanStep, bool) {
	switch arr := value.(type) {
	case []types.PlanStep:
		limit := len(arr)
		if limit > maxPlanSteps {
			limit = maxPlanSteps
		}
		steps := make([]types.PlanStep, 0, limit)
		for _, item := range arr[:limit] {
			text := previewString(item.Text)
			if text == "" {
				continue
			}
			steps = append(steps, types.PlanStep{
				Text:   text,
				Status: normalizePlanStatus(item.Status),
			})
		}
		if len(arr) > 0 && len(steps) == 0 {
			return nil, false
		}
		return steps, true

	case []map[string]any:
		limit := len(arr)
		if limit > maxPlanSteps {
			limit = maxPlanSteps
		}
		steps := make([]types.PlanStep, 0, limit)
		for _, raw := range arr[:limit] {
			if raw == nil {
				continue
			}
			text := extractPlanStepText(raw)
			if text == "" {
				continue
			}
			steps = append(steps, types.PlanStep{
				Text:   text,
				Status: normalizePlanStatus(raw["status"]),
			})
		}
		if len(arr) > 0 && len(steps) == 0 {
			return nil, false
		}
		return steps, true

	case []any:
		limit := len(arr)
		if limit > maxPlanSteps {
			limit = maxPlanSteps
		}
		steps := make([]types.PlanStep, 0, limit)
		for _, item := range arr[:limit] {
			m, ok := item.(map[string]any)
			if !ok || m == nil {
				continue
			}
			text := extractPlanStepText(m)
			if text == "" {
				continue
			}
			steps = append(steps, types.PlanStep{
				Text:   text,
				Status: normalizePlanStatus(m["status"]),
			})
		}
		if len(arr) > 0 && len(steps) == 0 {
			return nil, false
		}
		return steps, true

	default:
		return nil, false
	}
}

func extractPlanStepText(m map[string]any) string {
	for _, key := range []string{"step", "content", "text", "description"} {
		if v, exists := m[key]; exists && v != nil {
			return previewString(v)
		}
	}
	return ""
}

func cloneToolActivity(t types.ToolActivity) types.ToolActivity {
	cp := t
	if t.ExitCode != nil {
		v := *t.ExitCode
		cp.ExitCode = &v
	}
	if t.DurationMs != nil {
		v := *t.DurationMs
		cp.DurationMs = &v
	}
	return cp
}

// CreateProgressCallbacks builds per-turn onPlan and onToolProgress callbacks that sanitize
// presentation fields, cap plan steps (50) and tool items (24 FIFO), deduplicate snapshots,
// and publish complete TurnProgress snapshots.
func CreateProgressCallbacks(
	publish func(progress types.TurnProgress),
) (onPlan func(any), onToolProgress func(provider.ToolProgressUpdate)) {
	var (
		mu        sync.Mutex
		plan      = []types.PlanStep{}
		toolOrder = make([]string, 0, maxProgressTools)
		tools     = make(map[string]types.ToolActivity)
		started   = make(map[string]int64)
	)

	snapshotLocked := func() types.TurnProgress {
		planCopy := make([]types.PlanStep, len(plan))
		copy(planCopy, plan)
		toolsCopy := make([]types.ToolActivity, 0, len(toolOrder))
		for _, id := range toolOrder {
			if t, ok := tools[id]; ok {
				toolsCopy = append(toolsCopy, cloneToolActivity(t))
			}
		}
		return types.TurnProgress{
			Plan:  planCopy,
			Tools: toolsCopy,
		}
	}

	onPlan = func(value any) {
		next, ok := parsePlanSteps(value)
		if !ok {
			return
		}
		mu.Lock()
		prevJSON, _ := json.Marshal(plan)
		nextJSON, _ := json.Marshal(next)
		if string(prevJSON) == string(nextJSON) {
			mu.Unlock()
			return
		}
		plan = next
		snap := snapshotLocked()
		mu.Unlock()

		if publish != nil {
			publish(snap)
		}
	}

	onToolProgress = func(update provider.ToolProgressUpdate) {
		id := update.ID
		if id == "" || len([]rune(id)) > maxToolIDLen {
			return
		}
		mu.Lock()
		prev, hasPrev := tools[id]
		name := previewString(update.Name)
		if name == "" && hasPrev {
			name = prev.Name
		}
		if name == "" || (hasPrev && prev.Status != "running" && update.Status == "running") {
			mu.Unlock()
			return
		}

		var tool types.ToolActivity
		if hasPrev {
			tool = cloneToolActivity(prev)
		}
		tool.ID = id
		tool.Name = name
		tool.Status = update.Status

		if v := previewString(update.Path); v != "" {
			tool.Path = v
		}
		if v := previewString(update.Command); v != "" {
			tool.Command = v
		}
		if v := previewString(update.Query); v != "" {
			tool.Query = v
		}
		if v := previewString(update.ParentID); v != "" {
			tool.ParentID = v
		}
		if v := previewString(update.Role); v != "" {
			tool.Role = v
		}
		if v := previewString(update.Model); v != "" {
			tool.Model = v
		}

		nowMs := time.Now().UnixMilli()
		if update.Status == "running" {
			if _, exists := started[id]; !exists {
				started[id] = nowMs
			}
		} else {
			start, hadStart := started[id]
			delete(started, id)
			if update.DurationMs != nil && *update.DurationMs >= 0 {
				d := *update.DurationMs
				tool.DurationMs = &d
			} else if hadStart {
				d := nowMs - start
				if d < 0 {
					d = 0
				}
				tool.DurationMs = &d
			}
			if update.ExitCode != nil {
				ec := *update.ExitCode
				tool.ExitCode = &ec
			}
			if tool.Command != "" && update.Output != "" {
				tool.Output = previewString(update.Output)
			}
			if tool.Path != "" && update.Diff != "" {
				tool.Diff = previewString(update.Diff)
			}
		}

		if hasPrev {
			prevJSON, _ := json.Marshal(prev)
			toolJSON, _ := json.Marshal(tool)
			if string(prevJSON) == string(toolJSON) {
				mu.Unlock()
				return
			}
		}

		if !hasPrev {
			toolOrder = append(toolOrder, id)
		}
		tools[id] = tool
		for len(tools) > maxProgressTools && len(toolOrder) > 0 {
			oldest := toolOrder[0]
			toolOrder = toolOrder[1:]
			delete(tools, oldest)
			delete(started, oldest)
		}
		snap := snapshotLocked()
		mu.Unlock()

		if publish != nil {
			publish(snap)
		}
	}

	return onPlan, onToolProgress
}

// StreamingCallbacksDeps provides the session & store hooks consumed by CreateStreamingCallbacks.
type StreamingCallbacksDeps struct {
	Send                 func(eventType string, data map[string]any)
	ActivityStore        *stores.ActivityStore
	GetCurrentActivityID func() string
	GetReasoningText     func() string
	AppendReasoningText  func(text string)
	ClearReasoningText   func()
	SetLastStreamUsage   func(u *types.TokenUsage)
}

// CreateStreamingCallbacks wires provider streaming callbacks (plan, tool progress, reasoning,
// thinking steps, tool/file events, auth URL, token usage) to ActivityStore and WS broadcast.
func CreateStreamingCallbacks(deps StreamingCallbacksDeps) *provider.StreamingCallbacks {
	pinnedActivityID := deps.GetCurrentActivityID()
	onPlan, onToolProgress := CreateProgressCallbacks(func(progress types.TurnProgress) {
		if pinnedActivityID == "" || deps.GetCurrentActivityID() != pinnedActivityID {
			return
		}
		if deps.ActivityStore != nil {
			deps.ActivityStore.SetProgress(pinnedActivityID, progress)
		}
		deps.Send(types.WSEventTurnProgress, map[string]any{
			"activityId": pinnedActivityID,
			"progress":   progress,
		})
	})

	return &provider.StreamingCallbacks{
		OnPlan:         onPlan,
		OnToolProgress: onToolProgress,
		OnReasoningStart: func() {
			deps.Send(types.WSEventReasoningStart, map[string]any{})
		},
		OnReasoningChunk: func(reasoningText string) {
			deps.AppendReasoningText(reasoningText)
			deps.Send(types.WSEventReasoningChunk, map[string]any{"text": reasoningText})
		},
		OnReasoningEnd: func() {
			deps.Send(types.WSEventReasoningEnd, map[string]any{})
			activityID := deps.GetCurrentActivityID()
			buf := strings.TrimSpace(deps.GetReasoningText())
			if activityID != "" && buf != "" && deps.ActivityStore != nil {
				deps.ActivityStore.AppendEntry(activityID, types.StoredStoryEntry{
					ID:        uuid.NewString(),
					Type:      "reasoning_start",
					Message:   "Reasoning",
					Timestamp: isoNow(),
					Details:   buf,
				})
			}
			deps.ClearReasoningText()
		},
		OnStep: func(step provider.ThinkingStep) {
			ts := isoNow()
			if !step.Timestamp.IsZero() {
				ts = step.Timestamp.UTC().Format("2006-01-02T15:04:05.000Z")
			}
			stepData := map[string]any{
				"id":        step.ID,
				"title":     step.Title,
				"status":    step.Status,
				"timestamp": ts,
			}
			if step.Details != "" {
				stepData["details"] = step.Details
			}
			deps.Send(types.WSEventThinkingStep, stepData)
			activityID := deps.GetCurrentActivityID()
			if activityID != "" && deps.ActivityStore != nil {
				deps.ActivityStore.AppendEntry(activityID, types.StoredStoryEntry{
					ID:        step.ID,
					Type:      "step",
					Message:   step.Title,
					Timestamp: ts,
					Details:   step.Details,
				})
			}
		},
		OnAuthRequired: func(url string) {
			deps.Send(types.WSEventAuthURLGenerated, map[string]any{"url": url})
		},
		OnUsage: func(u types.TokenUsage) {
			cp := u
			deps.SetLastStreamUsage(&cp)
		},
		OnTool: func(event provider.ToolEvent) {
			msg := event.Summary
			if msg == "" {
				msg = event.Name
			}
			if event.Kind == "file_created" {
				evData := map[string]any{
					"name": event.Name,
				}
				if event.Path != "" {
					evData["path"] = event.Path
				}
				if event.Summary != "" {
					evData["summary"] = event.Summary
				}
				deps.Send(types.WSEventFileCreated, evData)
				activityID := deps.GetCurrentActivityID()
				if activityID != "" && deps.ActivityStore != nil {
					deps.ActivityStore.AppendEntry(activityID, types.StoredStoryEntry{
						ID:        uuid.NewString(),
						Type:      "file_created",
						Message:   msg,
						Timestamp: isoNow(),
						Path:      event.Path,
					})
				}
			} else {
				evData := map[string]any{
					"name": event.Name,
				}
				if event.Path != "" {
					evData["path"] = event.Path
				}
				if event.Summary != "" {
					evData["summary"] = event.Summary
				}
				if event.Command != "" {
					evData["command"] = event.Command
				}
				if event.Details != "" {
					evData["details"] = event.Details
				}
				deps.Send(types.WSEventToolCall, evData)
				activityID := deps.GetCurrentActivityID()
				if activityID != "" && deps.ActivityStore != nil {
					deps.ActivityStore.AppendEntry(activityID, types.StoredStoryEntry{
						ID:        uuid.NewString(),
						Type:      "tool_call",
						Message:   msg,
						Timestamp: isoNow(),
						Command:   event.Command,
						Details:   event.Details,
					})
				}
			}
		},
	}
}
