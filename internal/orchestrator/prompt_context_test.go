package orchestrator

import (
	"context"
	"strings"
	"testing"

	"github.com/fibegg/fibe-agent-go/internal/playgrounds"
	"github.com/fibegg/fibe-agent-go/internal/uploads"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChatPromptContext_ModeHintAndSystemPrompt(t *testing.T) {
	ctxSvc := NewChatPromptContext(nil, nil)

	assert.Equal(t, "[MODE]plan[/MODE]\nhello", ctxSvc.InjectModeHint("hello", "plan"))
	assert.Equal(t, "hello", ctxSvc.InjectModeHint("hello", ""))

	assert.Equal(t, RemoteFileDeliveryInstruction, BuildSystemPrompt("   "))
	assert.Equal(t, "Base prompt\n\n"+RemoteFileDeliveryInstruction, BuildSystemPrompt("  Base prompt  "))
	assert.Contains(t, RemoteFileDeliveryInstruction, "attach_file")
}

func TestChatPromptContext_HistoryTruncationAndCaps(t *testing.T) {
	ctxSvc := NewChatPromptContext(nil, nil)

	assert.Equal(t, "", ctxSvc.BuildHistoryContext(nil))

	// More than 50 messages keeps only the last 50.
	msgs := make([]HistoryMessage, 60)
	for i := 0; i < 60; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		msgs[i] = HistoryMessage{Role: role, Body: "msg-" + itoa(i)}
	}
	hist := ctxSvc.BuildHistoryContext(msgs)
	assert.Contains(t, hist, "[Conversation History: 50 prior messages]")
	assert.NotContains(t, hist, "msg-9\n")
	assert.Contains(t, hist, "User: msg-10")
	assert.Contains(t, hist, "Assistant: msg-59")
	assert.Contains(t, hist, "[End of Conversation History]")

	// Single message > 2000 runes gets truncated with U+2026 ellipsis.
	longBody := strings.Repeat("a", 2500)
	longHist := ctxSvc.BuildHistoryContext([]HistoryMessage{{Role: "user", Body: longBody}})
	assert.Contains(t, longHist, "User: "+strings.Repeat("a", 2000)+"…")
	assert.NotContains(t, longHist, strings.Repeat("a", 2001))

	// Total history character budget caps at 30,000 characters.
	hugeMsgs := make([]HistoryMessage, 25)
	for i := range hugeMsgs {
		hugeMsgs[i] = HistoryMessage{Role: "user", Body: strings.Repeat("x", 1998) + itoa(10+i)}
	}
	capped := ctxSvc.BuildHistoryContext(hugeMsgs)
	// Each line is "User: " (6) + 2000 = 2006 chars -> floor(30000 / 2006) = 14 messages fit.
	assert.Contains(t, capped, "[Conversation History: 14 prior messages]")
	// The newest ones, in the order they were written.
	assert.NotContains(t, capped, "x20\n")
	assert.Less(t, strings.Index(capped, "x21\n"), strings.Index(capped, "x34\n"))
	assert.Contains(t, capped, "x21\n")
}

func TestChatPromptContext_FileAndFullPromptAssembly(t *testing.T) {
	tmp := t.TempDir()
	uploadsSvc := uploads.NewUploadsService(uploads.Options{
		DefaultConversationDataDir: func() string { return tmp },
	})

	imgName, err := uploadsSvc.SaveFileFromBuffer(makeMinimalPNG(), "image/png", "default", "shot.png")
	require.NoError(t, err)
	docName, err := uploadsSvc.SaveFileFromBuffer([]byte("hello csv\n1,2"), "text/csv", "default", "data.csv")
	require.NoError(t, err)

	pg := &fakePlaygroundsReader{
		files: map[string]string{
			"src/app.go": "package main",
		},
		folders: map[string][]playgrounds.FileContentEntry{
			"docs": {
				{Path: "docs/a.md", Content: "# A"},
				{Path: "docs/b.md", Content: "# B"},
			},
		},
	}

	ctxSvc := NewChatPromptContext(uploadsSvc, pg)

	// Deduplicates repeated @src/app.go and resolves @docs folder, ignoring @missing.
	fileCtx := ctxSvc.BuildFileContext(context.Background(), "check @src/app.go and @src/app.go plus @docs and @missing")
	assert.Equal(t, 1, strings.Count(fileCtx, "--- src/app.go ---"))
	assert.Contains(t, fileCtx, "package main")
	assert.Contains(t, fileCtx, "--- docs/a.md ---\n# A\n---")
	assert.Contains(t, fileCtx, "--- docs/b.md ---\n# B\n---")

	full := ctxSvc.BuildFullPrompt(
		context.Background(),
		"[MODE]build[/MODE]\nInspect @src/app.go",
		[]string{imgName},
		"",
		[]string{docName},
		[]HistoryMessage{{Role: "user", Body: "prev question"}},
		"default",
	)
	histIdx := strings.Index(full, "[Conversation History: 1 prior messages]")
	fileIdx := strings.Index(full, "--- src/app.go ---")
	imgIdx := strings.Index(full, imgName)
	docIdx := strings.Index(full, docName)
	textIdx := strings.Index(full, "[MODE]build[/MODE]\nInspect @src/app.go")

	assert.GreaterOrEqual(t, histIdx, 0)
	assert.Greater(t, fileIdx, histIdx)
	assert.Greater(t, imgIdx, fileIdx)
	assert.Greater(t, docIdx, imgIdx)
	assert.Greater(t, textIdx, docIdx)
}
