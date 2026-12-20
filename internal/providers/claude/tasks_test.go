package claude

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestClaudeTasksOutOfOrderFailuresAndDeletion(t *testing.T) {
	tasks := NewClaudeTasks()
	tasks.Start("a", "TaskCreate", map[string]any{"subject": "First"})
	tasks.Start("b", "TaskCreate", map[string]any{"subject": "Second"})
	tasks.Start("ignored", "Bash", map[string]any{"command": "ls"})

	// Out-of-order completion using regex fallback ID from text.
	steps, ok := tasks.Finish("b", false, nil, "Task #2 created successfully")
	require.True(t, ok)
	require.Equal(t, []TaskStep{{Content: "Second", Status: "pending"}}, steps)

	// Failed call is ignored and removed from pending.
	steps, ok = tasks.Finish("a", true, nil, "Task #1 created")
	require.False(t, ok)
	require.Nil(t, steps)

	// Repeated finish for already-consumed call returns nothing.
	steps, ok = tasks.Finish("a", false, nil, "Task #1 created")
	require.False(t, ok)
	require.Nil(t, steps)

	// TaskList replaces current steps.
	tasks.Start("list", "TaskList", map[string]any{})
	steps, ok = tasks.Finish("list", false, map[string]any{
		"tasks": []any{
			map[string]any{"id": "2", "subject": "New title", "status": "in_progress"},
			map[string]any{"id": 3, "subject": "Third"},
		},
	}, nil)
	require.True(t, ok)
	require.Equal(t, []TaskStep{
		{Content: "New title", Status: "in_progress"},
		{Content: "Third", Status: "pending"},
	}, steps)

	// TaskUpdate preserves existing subject and order.
	tasks.Start("u1", "TaskUpdate", map[string]any{"taskId": "2", "status": "completed"})
	steps, ok = tasks.Finish("u1", false, map[string]any{}, nil)
	require.True(t, ok)
	require.Equal(t, []TaskStep{
		{Content: "New title", Status: "completed"},
		{Content: "Third", Status: "pending"},
	}, steps)

	// Deleting tasks eventually yields an empty non-nil slice with ok=true.
	tasks.Start("d1", "TaskUpdate", map[string]any{"taskId": "2", "status": "deleted"})
	steps, ok = tasks.Finish("d1", false, map[string]any{}, nil)
	require.True(t, ok)
	require.Equal(t, []TaskStep{{Content: "Third", Status: "pending"}}, steps)

	tasks.Start("d2", "TaskUpdate", map[string]any{"taskId": "3", "status": "deleted"})
	steps, ok = tasks.Finish("d2", false, map[string]any{}, nil)
	require.True(t, ok)
	require.NotNil(t, steps)
	require.Empty(t, steps)
}
