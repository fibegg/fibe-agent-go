package orchestrator

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/provider"
	"github.com/fibegg/fibe-agent-go/internal/stores"
	"github.com/fibegg/fibe-agent-go/internal/types"
	"github.com/fibegg/fibe-agent-go/internal/uploads"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSanitizeLogValue(t *testing.T) {
	raw := "\x1b[31mAuthorization: Bearer secret_tok_12345\x1b[0m x-api-key=abc12345 sk-live1234567890 AIzaSyA1234567890 https://alice:pass@example.com/path"
	out := SanitizeLogValue(raw)
	assert.NotContains(t, out, "\x1b[")
	assert.NotContains(t, out, "secret_tok_12345")
	assert.NotContains(t, out, "abc12345")
	assert.NotContains(t, out, "sk-live1234567890")
	assert.NotContains(t, out, "AIzaSyA1234567890")
	assert.NotContains(t, out, "alice:pass")
	assert.Contains(t, out, "https://[redacted]@example.com/path")

	long := strings.Repeat("z", 800)
	assert.Len(t, []rune(SanitizeLogValue(long)), 500)
}

func TestCreateProgressCallbacks(t *testing.T) {
	var published []types.TurnProgress
	onPlan, onTool := CreateProgressCallbacks(func(p types.TurnProgress) {
		published = append(published, p)
	})

	// Plan normalization, 50-step cap, and deduplication.
	steps := make([]map[string]any, 55)
	for i := range steps {
		status := "pending"
		if i == 0 {
			status = "done"
		} else if i == 1 {
			status = "inprogress"
		} else if i == 2 {
			status = "canceled"
		}
		steps[i] = map[string]any{"step": "Step " + itoa(i), "status": status}
	}
	onPlan(steps)
	require.Len(t, published, 1)
	require.Len(t, published[0].Plan, 50)
	assert.Equal(t, "completed", published[0].Plan[0].Status)
	assert.Equal(t, "in_progress", published[0].Plan[1].Status)
	assert.Equal(t, "cancelled", published[0].Plan[2].Status)
	assert.Equal(t, "pending", published[0].Plan[3].Status)

	// Identical plan does not re-publish.
	onPlan(steps)
	assert.Len(t, published, 1)

	// Tool lifecycle: running -> completed with output/exitCode, no status regression back to running.
	onTool(provider.ToolProgressUpdate{
		ID:      "t1",
		Name:    "Bash",
		Status:  "running",
		Command: "echo -----BEGIN RSA PRIVATE KEY-----",
	})
	require.Len(t, published, 2)
	require.Len(t, published[1].Tools, 1)
	assert.Equal(t, "[redacted]", published[1].Tools[0].Command)

	exitCode := 0
	dur := int64(42)
	onTool(provider.ToolProgressUpdate{
		ID:         "t1",
		Status:     "completed",
		ExitCode:   &exitCode,
		DurationMs: &dur,
		Output:     "Authorization: Bearer topsecret123",
	})
	require.Len(t, published, 3)
	lastTool := published[2].Tools[0]
	assert.Equal(t, "completed", lastTool.Status)
	require.NotNil(t, lastTool.ExitCode)
	assert.Equal(t, 0, *lastTool.ExitCode)
	require.NotNil(t, lastTool.DurationMs)
	assert.Equal(t, int64(42), *lastTool.DurationMs)
	assert.NotContains(t, lastTool.Output, "topsecret123")

	// Status regression completed -> running is ignored.
	onTool(provider.ToolProgressUpdate{ID: "t1", Status: "running"})
	assert.Len(t, published, 3)

	// Diff only populated when Path is set.
	onTool(provider.ToolProgressUpdate{ID: "t-edit", Name: "Edit", Status: "completed", Path: "a.go", Diff: "+line"})
	require.Len(t, published, 4)
	assert.Equal(t, "+line", published[3].Tools[1].Diff)

	// Tool FIFO cap at 24 items.
	for i := 0; i < 30; i++ {
		onTool(provider.ToolProgressUpdate{ID: "fifo-" + itoa(i), Name: "Read", Status: "completed"})
	}
	latest := published[len(published)-1]
	assert.Len(t, latest.Tools, 24)
	assert.Equal(t, "fifo-6", latest.Tools[0].ID)
	assert.Equal(t, "fifo-29", latest.Tools[23].ID)
}

func TestCreateStreamingCallbacks(t *testing.T) {
	actStore := stores.NewActivityStore(stores.ActivityStoreOptions{DataDir: t.TempDir()})
	t.Cleanup(func() { _ = actStore.Flush() })
	act := actStore.CreateWithEntry(types.StoredStoryEntry{ID: "e1", Type: "stream_start", Message: "Started", Timestamp: isoNow()})

	var (
		events       []OutboundEvent
		reasoningBuf string
		lastUsage    *types.TokenUsage
		currentID    = act.ID
	)
	cb := CreateStreamingCallbacks(StreamingCallbacksDeps{
		Send:                 func(evType string, data map[string]any) { events = append(events, OutboundEvent{Type: evType, Data: data}) },
		ActivityStore:        actStore,
		GetCurrentActivityID: func() string { return currentID },
		GetReasoningText:     func() string { return reasoningBuf },
		AppendReasoningText:  func(s string) { reasoningBuf += s },
		ClearReasoningText:   func() { reasoningBuf = "" },
		SetLastStreamUsage:   func(u *types.TokenUsage) { lastUsage = u },
	})

	cb.OnReasoningStart()
	cb.OnReasoningChunk("thinking hard")
	cb.OnReasoningEnd()
	cb.OnStep(provider.ThinkingStep{ID: "s1", Title: "Plan", Status: "complete", Timestamp: time.Now()})
	cb.OnTool(provider.ToolEvent{Kind: "tool_call", Name: "Bash", Command: "ls"})
	cb.OnTool(provider.ToolEvent{Kind: "file_created", Path: "out.txt", Summary: "created out.txt"})
	cb.OnUsage(types.TokenUsage{InputTokens: 10, OutputTokens: 20})
	cb.OnPlan([]types.PlanStep{{Text: "Do work", Status: "in_progress"}})

	require.NotNil(t, lastUsage)
	assert.Equal(t, 10, lastUsage.InputTokens)
	assert.Equal(t, 20, lastUsage.OutputTokens)

	storedAct, ok := actStore.GetByID(act.ID)
	require.True(t, ok)
	require.NotNil(t, storedAct.Progress)
	require.Len(t, storedAct.Progress.Plan, 1)
	assert.Equal(t, "Do work", storedAct.Progress.Plan[0].Text)
	// Reasoning entry persisted to story
	foundReasoning := false
	for _, entry := range storedAct.Story {
		if entry.Type == "reasoning_start" && entry.Details == "thinking hard" {
			foundReasoning = true
		}
	}
	assert.True(t, foundReasoning)

	// Changing currentActivityID ignores stale turn_progress updates.
	prevEvents := len(events)
	currentID = "other-activity"
	cb.OnPlan([]types.PlanStep{{Text: "Stale", Status: "completed"}})
	assert.Equal(t, prevEvents, len(events))
}

func TestReplyFiles_AttachValidateLimitsAndDiscard(t *testing.T) {
	workspace := t.TempDir()
	uploadsDir := t.TempDir()
	outsideDir := t.TempDir()
	uploadsSvc := uploads.NewUploadsService(uploads.Options{
		DefaultConversationDataDir: func() string { return uploadsDir },
	})

	require.NoError(t, os.WriteFile(filepath.Join(workspace, "chart.png"), makeMinimalPNG(), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "model.glb"), makeMinimalGLB(), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "bad.glb"), []byte("not-a-glb-file-at-all"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "index.html"), []byte("<h1>xss</h1>"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "script.js"), []byte("alert(1)"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "empty.txt"), []byte(""), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(outsideDir, "secret.txt"), []byte("secret"), 0o644))
	require.NoError(t, os.Symlink(filepath.Join(outsideDir, "secret.txt"), filepath.Join(workspace, "escape.txt")))

	for i := 0; i < 6; i++ {
		require.NoError(t, os.WriteFile(filepath.Join(workspace, "doc"+itoa(i)+".txt"), []byte("doc-"+itoa(i)), 0o644))
	}

	active := true
	rf := NewReplyFiles(uploadsSvc, "default", func() string { return workspace }, func() bool { return active })

	// Valid PNG and GLB succeed.
	resPNG, err := rf.Attach(context.Background(), "chart.png", "Sales chart")
	require.NoError(t, err)
	assert.Equal(t, "chart.png", resPNG["attached"])
	assert.Equal(t, "image/png", resPNG["mediaType"])

	resGLB, err := rf.Attach(context.Background(), "model.glb", "3D preview")
	require.NoError(t, err)
	assert.Equal(t, "model/gltf-binary", resGLB["mediaType"])

	// Invalid GLB, HTML, JS, empty, traversal, symlink escape all rejected.
	_, err = rf.Attach(context.Background(), "bad.glb", "")
	assert.Error(t, err)
	_, err = rf.Attach(context.Background(), "index.html", "")
	assert.Error(t, err)
	_, err = rf.Attach(context.Background(), "script.js", "")
	assert.Error(t, err)
	_, err = rf.Attach(context.Background(), "empty.txt", "")
	assert.Error(t, err)
	_, err = rf.Attach(context.Background(), "../secret.txt", "")
	assert.Error(t, err)
	_, err = rf.Attach(context.Background(), "/etc/passwd", "")
	assert.Error(t, err)
	_, err = rf.Attach(context.Background(), "escape.txt", "")
	assert.Error(t, err)

	// Up to 5 total attachments allowed (2 already attached + 3 more = 5; 6th fails).
	for i := 0; i < 3; i++ {
		_, err := rf.Attach(context.Background(), "doc"+itoa(i)+".txt", "")
		require.NoError(t, err)
	}
	_, err = rf.Attach(context.Background(), "doc3.txt", "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Up to five attachments per reply")

	files := rf.Files()
	require.Len(t, files, 5)
	assert.Equal(t, "image", files[0].Kind)
	assert.Equal(t, "Sales chart", files[0].Caption)
	assert.Equal(t, "document", files[1].Kind)

	// Stored upload files exist before Discard, and are removed by Discard.
	storedPath := uploadsSvc.GetPath(files[0].StoredFilename, "default")
	require.NotEmpty(t, storedPath)
	rf.Discard()
	assert.Empty(t, uploadsSvc.GetPath(files[0].StoredFilename, "default"))

	// Attaching after Close/Discard fails.
	_, err = rf.Attach(context.Background(), "doc4.txt", "")
	require.Error(t, err)
}

func TestFinishAgentStream(t *testing.T) {
	tmp := t.TempDir()
	msgStore := stores.NewMessageStore(stores.MessageStoreOptions{DataDir: tmp})
	actStore := stores.NewActivityStore(stores.ActivityStoreOptions{DataDir: tmp})
	modelStore := stores.NewModelStore(stores.ModelStoreOptions{DataDir: tmp})
	t.Cleanup(func() {
		_ = msgStore.Flush(true)
		_ = actStore.Flush()
		_ = modelStore.Flush()
	})
	modelStore.Set("claude-opus-4")

	act := actStore.CreateWithEntry(types.StoredStoryEntry{ID: "e1", Type: "stream_start", Message: "Started", Timestamp: isoNow()})

	var sent []OutboundEvent
	clearedUsage := false
	clearedReasoning := false
	baseDeps := FinishAgentStreamDeps{
		MessageStore:         msgStore,
		ModelStore:           modelStore,
		ActivityStore:        actStore,
		Send:                 func(ev string, d map[string]any) { sent = append(sent, OutboundEvent{Type: ev, Data: d}) },
		GetCurrentActivityID: func() string { return act.ID },
		ClearLastStreamUsage: func() { clearedUsage = true },
		ClearReasoningText:   func() { clearedReasoning = true },
		ConversationID:       "default",
		ReplyRequestID:       "req-1",
	}

	// 1. File-only fallback when accumulated is empty.
	size := int64(12)
	depsWithFiles := baseDeps
	depsWithFiles.Attachments = []types.AttachmentMetadata{
		{StoredFilename: "s1.png", OriginalFilename: "chart.png", MediaType: "image/png", Size: &size, Kind: "image"},
		{StoredFilename: "s2.glb", OriginalFilename: "box.glb", MediaType: "model/gltf-binary", Size: &size, Kind: "document"},
	}
	usage := &types.TokenUsage{InputTokens: 5, OutputTokens: 15}
	msg1 := FinishAgentStream(depsWithFiles, "", "gen", provider.ThinkingStep{Title: "Generating response"}, usage, nil)
	assert.Equal(t, "Attached chart.png, box.glb", msg1.Body)
	assert.Equal(t, "claude-opus-4", msg1.Model)
	assert.Equal(t, "req-1", msg1.ReplyRequestID)
	assert.Equal(t, []string{"s1.png"}, msg1.ImageURLs)
	assert.Equal(t, []string{"s2.glb"}, msg1.AttachmentFilenames)
	assert.True(t, clearedUsage)
	assert.True(t, clearedReasoning)

	// Verify stream_end contains attachments, messageId, body, model, usage.
	var streamEnd map[string]any
	for _, ev := range sent {
		if ev.Type == types.WSEventStreamEnd {
			streamEnd = ev.Data
		}
	}
	require.NotNil(t, streamEnd)
	assert.Equal(t, "claude-opus-4", streamEnd["model"])
	assert.Equal(t, msg1.ID, streamEnd["messageId"])
	assert.Equal(t, "Attached chart.png, box.glb", streamEnd["body"])
	assert.NotNil(t, streamEnd["usage"])
	// The saved reply and stream_end name the turn's activity.
	assert.Equal(t, act.ID, streamEnd["activityId"])
	saved := msgStore.All()
	require.NotEmpty(t, saved)
	assert.Equal(t, act.ID, saved[len(saved)-1].ActivityID)

	// 2. Empty output fallback when no text and no attachments.
	sent = nil
	msg2 := FinishAgentStream(baseDeps, "", "gen", provider.ThinkingStep{Title: "Generating response"}, nil, nil)
	assert.Equal(t, "The agent produced no visible output.", msg2.Body)
}
