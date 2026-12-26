package claude

import (
	"encoding/json"
	"math"
	"regexp"
	"strconv"

	"github.com/fibegg/fibe-agent-go/internal/provider"
)

// TaskStep represents one plan item tracked from Claude TaskCreate/TaskUpdate/TaskList tools.
type TaskStep struct {
	Content string `json:"content"`
	Status  string `json:"status"`
}

type taskChange struct {
	listID     uint64
	name       string
	id         string
	subject    string
	hasSubject bool
	status     string
	hasStatus  bool
}

var taskCreatedIDRe = regexp.MustCompile(`^Task #(\d+) created`)

func extractTaskID(v any) string {
	switch val := v.(type) {
	case string:
		return val
	case float64:
		if math.IsNaN(val) || math.IsInf(val, 0) {
			return ""
		}
		return strconv.FormatFloat(val, 'f', -1, 64)
	case int:
		return strconv.Itoa(val)
	case int64:
		return strconv.FormatInt(val, 10)
	case json.Number:
		return val.String()
	default:
		return ""
	}
}

// ClaudeTasks pairs TaskCreate/TaskUpdate/TaskList tool_use calls with their
// corresponding tool_result payloads and emits insertion-ordered plan snapshots.
type ClaudeTasks struct {
	nextList       uint64
	appliedThrough uint64
	pending        map[string]taskChange
	steps          map[string]TaskStep
	order          []string
}

// NewClaudeTasks returns an initialized ClaudeTasks tracker.
func NewClaudeTasks() *ClaudeTasks {
	return &ClaudeTasks{
		pending: make(map[string]taskChange),
		steps:   make(map[string]TaskStep),
	}
}

// Start records a pending TaskCreate, TaskUpdate, or TaskList tool call.
func (t *ClaudeTasks) Start(call, name string, input map[string]any) {
	if name != "TaskCreate" && name != "TaskUpdate" && name != "TaskList" {
		return
	}
	if t.pending == nil {
		t.pending = make(map[string]taskChange)
	}
	change := taskChange{
		name: name,
		id:   extractTaskID(input["taskId"]),
	}
	if subj, ok := input["subject"].(string); ok {
		change.subject = subj
		change.hasSubject = true
	}
	if st, ok := input["status"].(string); ok {
		change.status = st
		change.hasStatus = true
	}
	if change.name == "TaskList" {
		t.nextList++
		change.listID = t.nextList
	}
	t.pending[call] = change
}

// Finish completes a pending task call on its matching tool_result.
// Returns (steps, true) when a plan update should be published (including an empty slice
// when the final task is deleted), or (nil, false) when no plan update applies.
func (t *ClaudeTasks) Finish(call string, failed bool, result any, text any) ([]TaskStep, bool) {
	if t == nil || t.pending == nil {
		return nil, false
	}
	change, ok := t.pending[call]
	delete(t.pending, call)
	if !ok || failed {
		return nil, false
	}
	if t.steps == nil {
		t.steps = make(map[string]TaskStep)
	}

	data := provider.AsRecord(result)
	if change.name == "TaskList" {
		rawTasks, isArr := data["tasks"].([]any)
		if !isArr || change.listID <= t.appliedThrough {
			return nil, false
		}
		t.appliedThrough = change.listID
		t.steps = make(map[string]TaskStep, len(rawTasks))
		t.order = t.order[:0]
		for _, raw := range rawTasks {
			task := provider.AsRecord(raw)
			id := extractTaskID(task["id"])
			subj, okSubj := task["subject"].(string)
			if id != "" && okSubj {
				status := "pending"
				if st, okSt := task["status"].(string); okSt {
					status = st
				}
				t.upsert(id, TaskStep{Content: subj, Status: status})
			}
		}
	} else {
		task := provider.AsRecord(data["task"])
		id := change.id
		if id == "" {
			id = extractTaskID(task["id"])
		}
		if id == "" {
			if textStr, okStr := text.(string); okStr {
				if m := taskCreatedIDRe.FindStringSubmatch(textStr); len(m) == 2 {
					id = m[1]
				}
			}
		}
		if id == "" {
			return nil, false
		}
		if change.hasStatus && change.status == "deleted" {
			t.remove(id)
		} else {
			prior, hadPrior := t.steps[id]
			content := ""
			if change.hasSubject {
				content = change.subject
			} else if hadPrior {
				content = prior.Content
			}
			if content == "" {
				return nil, false
			}
			status := "pending"
			if change.hasStatus {
				status = change.status
			} else if hadPrior {
				status = prior.Status
			}
			t.upsert(id, TaskStep{Content: content, Status: status})
		}
		// In-flight lists may predate the change we just applied. A new
		// list issued after this result can reconcile the entire plan.
		t.appliedThrough = t.nextList
	}

	out := make([]TaskStep, 0, len(t.order))
	for _, id := range t.order {
		if step, exists := t.steps[id]; exists {
			out = append(out, step)
		}
	}
	return out, true
}

func (t *ClaudeTasks) upsert(id string, step TaskStep) {
	if _, exists := t.steps[id]; !exists {
		t.order = append(t.order, id)
	}
	t.steps[id] = step
}

func (t *ClaudeTasks) remove(id string) {
	if _, exists := t.steps[id]; !exists {
		return
	}
	delete(t.steps, id)
	for i, k := range t.order {
		if k == id {
			t.order = append(t.order[:i], t.order[i+1:]...)
			break
		}
	}
}

func taskStepsToAny(steps []TaskStep) []any {
	out := make([]any, len(steps))
	for i, s := range steps {
		out[i] = map[string]any{
			"content": s.Content,
			"status":  s.Status,
		}
	}
	return out
}
