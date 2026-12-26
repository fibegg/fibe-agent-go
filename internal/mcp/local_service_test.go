package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/types"
	"github.com/stretchr/testify/require"
)

func strPtr(s string) *string { return &s }
func boolPtr(b bool) *bool    { return &b }

type eventRecorder struct {
	mu     sync.Mutex
	events []OutboundEvent
}

func (r *eventRecorder) record(ev OutboundEvent) {
	r.mu.Lock()
	r.events = append(r.events, ev)
	r.mu.Unlock()
}

func (r *eventRecorder) all() []OutboundEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]OutboundEvent, len(r.events))
	copy(out, r.events)
	return out
}

func (r *eventRecorder) countType(eventType string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, ev := range r.events {
		if ev.Type == eventType {
			n++
		}
	}
	return n
}

func newTestLocalService(timeout time.Duration) (*LocalMCPService, *eventRecorder) {
	rec := &eventRecorder{}
	svc := NewLocalMCPService(LocalMCPConfig{
		AskTimeout: timeout,
		OnEvent:    rec.record,
	})
	return svc, rec
}

func TestLocalMCPService_AttachFile(t *testing.T) {
	t.Parallel()

	t.Run("binds to one live conversation and never broadcasts bytes", func(t *testing.T) {
		svc, rec := newTestLocalService(500 * time.Millisecond)
		defer svc.Close()

		call := func(convID string, args map[string]any) LocalToolCallResponse {
			return svc.HandleToolCall(context.Background(), LocalToolCallRequest{
				RequestID:      "r",
				Tool:           ToolAttachFile,
				Args:           args,
				ConversationID: convID,
			})
		}

		unbind, err := svc.BindAttachments("a", func(_ context.Context, path, caption string) (any, error) {
			return map[string]any{"file": path, "caption": caption}, nil
		})
		require.NoError(t, err)

		// Duplicate bind on same conversation fails.
		_, dupErr := svc.BindAttachments("a", func(_ context.Context, _, _ string) (any, error) {
			return nil, nil
		})
		require.EqualError(t, dupErr, "A reply is already running")

		res := call("a", map[string]any{"path": "horse.glb", "caption": "Horse"})
		require.True(t, res.OK)
		require.Equal(t, map[string]any{"file": "horse.glb", "caption": "Horse"}, res.Result)

		// Unscoped / wrong conversation / bad args fail.
		require.False(t, call("", map[string]any{"path": "horse.glb"}).OK)
		require.False(t, call("b", map[string]any{"path": "horse.glb"}).OK)
		badArgs := call("a", map[string]any{"url": "https://example.com"})
		require.False(t, badArgs.OK)
		require.Contains(t, badArgs.Error, "Expected a workspace path")
		badCaption := call("a", map[string]any{"path": "horse.glb", "caption": 123})
		require.False(t, badCaption.OK)
		require.Contains(t, badCaption.Error, "Expected a workspace path")

		unbind()
		afterUnbind := call("a", map[string]any{"path": "horse.glb"})
		require.False(t, afterUnbind.OK)
		require.Equal(t, "No active reply for this conversation", afterUnbind.Error)
		require.Empty(t, rec.all())
	})

	t.Run("delegates to injected AttachFileFunc hook when set", func(t *testing.T) {
		var gotConv, gotPath, gotCaption string
		svc := NewLocalMCPService(LocalMCPConfig{
			AttachFile: func(_ context.Context, conversationID, path, caption string) (any, error) {
				gotConv, gotPath, gotCaption = conversationID, path, caption
				return map[string]any{"attached": "report.pdf", "mediaType": "application/pdf", "size": 42}, nil
			},
		})
		defer svc.Close()

		res := svc.HandleToolCall(context.Background(), LocalToolCallRequest{
			RequestID:      "r-hook",
			Tool:           ToolAttachFile,
			ConversationID: "conv-1",
			Args:           map[string]any{"path": "out/report.pdf", "caption": "Final report"},
		})
		require.True(t, res.OK)
		require.Equal(t, "conv-1", gotConv)
		require.Equal(t, "out/report.pdf", gotPath)
		require.Equal(t, "Final report", gotCaption)
		require.Equal(t, map[string]any{"attached": "report.pdf", "mediaType": "application/pdf", "size": 42}, res.Result)
	})
}

func TestLocalMCPService_NotifyAndSetTitle(t *testing.T) {
	t.Parallel()

	t.Run("notify emits event with level and invokes mobile/notify hook", func(t *testing.T) {
		svc, rec := newTestLocalService(500 * time.Millisecond)
		defer svc.Close()

		var hookConv, hookMsg, hookLevel string
		svc.SetOnNotify(func(conversationID, message, level string) {
			hookConv, hookMsg, hookLevel = conversationID, message, level
		})

		res := svc.HandleToolCall(context.Background(), LocalToolCallRequest{
			RequestID:      "r4",
			Tool:           ToolNotify,
			ConversationID: "conv-9",
			Args:           map[string]any{"message": "Deploy done", "level": "success"},
		})
		require.True(t, res.OK)
		require.Equal(t, map[string]any{"ok": true}, res.Result)
		require.Equal(t, "conv-9", hookConv)
		require.Equal(t, "Deploy done", hookMsg)
		require.Equal(t, "success", hookLevel)

		events := rec.all()
		require.Len(t, events, 1)
		require.Equal(t, types.WSEventNotify, events[0].Type)
		require.Equal(t, "Deploy done", events[0].Data["message"])
		require.Equal(t, "success", events[0].Data["level"])
		require.Equal(t, "conv-9", events[0].Data["conversationId"])
	})

	t.Run("notify defaults level to info", func(t *testing.T) {
		svc, rec := newTestLocalService(500 * time.Millisecond)
		defer svc.Close()

		res := svc.HandleToolCall(context.Background(), LocalToolCallRequest{
			RequestID: "r5",
			Tool:      ToolNotify,
			Args:      map[string]any{"message": "Hello"},
		})
		require.True(t, res.OK)
		events := rec.all()
		require.Len(t, events, 1)
		require.Equal(t, "info", events[0].Data["level"])
		_, hasConv := events[0].Data["conversationId"]
		require.False(t, hasConv)
	})

	t.Run("set_title updates title hook and emits set_title and conversations_updated", func(t *testing.T) {
		svc, rec := newTestLocalService(500 * time.Millisecond)
		defer svc.Close()

		var setConv, setTitle string
		svc.SetTitleSetter(func(conversationID, title string) {
			setConv, setTitle = conversationID, title
		})

		res := svc.HandleToolCall(context.Background(), LocalToolCallRequest{
			RequestID:      "r6",
			Tool:           ToolSetTitle,
			ConversationID: "thread-7",
			Args:           map[string]any{"title": "My run"},
		})
		require.True(t, res.OK)
		require.Equal(t, map[string]any{"ok": true}, res.Result)
		require.Equal(t, "thread-7", setConv)
		require.Equal(t, "My run", setTitle)

		events := rec.all()
		require.Len(t, events, 2)
		require.Equal(t, types.WSEventSetTitle, events[0].Type)
		require.Equal(t, "My run", events[0].Data["title"])
		require.Equal(t, "thread-7", events[0].Data["conversationId"])
		require.Equal(t, types.WSEventConversationsUpdated, events[1].Type)
		require.Equal(t, map[string]any{}, events[1].Data)
	})
}

func TestLocalMCPService_ModesAndUnknownTool(t *testing.T) {
	t.Parallel()

	t.Run("get_mode uses injected getter and falls back to Exploring...", func(t *testing.T) {
		svc, _ := newTestLocalService(500 * time.Millisecond)
		defer svc.Close()

		res := svc.HandleToolCall(context.Background(), LocalToolCallRequest{
			RequestID: "r8", Tool: ToolGetMode, Args: map[string]any{},
		})
		require.True(t, res.OK)
		require.Equal(t, map[string]any{"mode": "Exploring..."}, res.Result)

		svc.RegisterModeAccessors(func() string { return "Casting..." }, nil)
		res = svc.HandleToolCall(context.Background(), LocalToolCallRequest{
			RequestID: "r7", Tool: ToolGetMode, Args: map[string]any{},
		})
		require.True(t, res.OK)
		require.Equal(t, map[string]any{"mode": "Casting..."}, res.Result)
	})

	t.Run("set_mode calls setter, accepts MODE:BUILD triggers, and validates errors", func(t *testing.T) {
		svc, _ := newTestLocalService(500 * time.Millisecond)
		defer svc.Close()

		svc.RegisterModeAccessors(
			func() string { return "Exploring..." },
			func(mode string) string { return types.ResolveAgentMode(mode) },
		)

		res := svc.HandleToolCall(context.Background(), LocalToolCallRequest{
			RequestID: "r9", Tool: ToolSetMode, Args: map[string]any{"mode": "casting"},
		})
		require.True(t, res.OK)
		require.Equal(t, map[string]any{"ok": true, "mode": "Casting..."}, res.Result)

		res = svc.HandleToolCall(context.Background(), LocalToolCallRequest{
			RequestID: "r9b", Tool: ToolSetMode, Args: map[string]any{"mode": "MODE:BUILD"},
		})
		require.True(t, res.OK)
		require.Equal(t, map[string]any{"ok": true, "mode": "Building..."}, res.Result)

		bad := svc.HandleToolCall(context.Background(), LocalToolCallRequest{
			RequestID: "r10", Tool: ToolSetMode, Args: map[string]any{"mode": "hacking"},
		})
		require.False(t, bad.OK)
		require.Equal(t, `Invalid mode "hacking". Valid values: exploring, casting, overseeing, build`, bad.Error)

		svc.RegisterModeAccessors(
			func() string { return "Exploring..." },
			func(string) string { return "" },
		)
		failed := svc.HandleToolCall(context.Background(), LocalToolCallRequest{
			RequestID: "r11", Tool: ToolSetMode, Args: map[string]any{"mode": "casting"},
		})
		require.False(t, failed.OK)
		require.Equal(t, `Failed to resolve mode "casting"`, failed.Error)
	})

	t.Run("standalone set_mode updates fallback mode and emits agent_mode_updated", func(t *testing.T) {
		svc, rec := newTestLocalService(500 * time.Millisecond)
		defer svc.Close()

		res := svc.HandleToolCall(context.Background(), LocalToolCallRequest{
			RequestID: "r-standalone", Tool: ToolSetMode, Args: map[string]any{"mode": "overseeing"},
		})
		require.True(t, res.OK)
		require.Equal(t, map[string]any{"ok": true, "mode": "Overseeing..."}, res.Result)

		got := svc.HandleToolCall(context.Background(), LocalToolCallRequest{
			RequestID: "r-get", Tool: ToolGetMode, Args: map[string]any{},
		})
		require.Equal(t, map[string]any{"mode": "Overseeing..."}, got.Result)

		events := rec.all()
		require.Len(t, events, 1)
		require.Equal(t, types.WSEventAgentModeUpdated, events[0].Type)
		require.Equal(t, "Overseeing...", events[0].Data["mode"])
	})

	t.Run("unknown tool returns error", func(t *testing.T) {
		svc, _ := newTestLocalService(500 * time.Millisecond)
		defer svc.Close()

		res := svc.HandleToolCall(context.Background(), LocalToolCallRequest{
			RequestID: "r12", Tool: "no_such_tool", Args: map[string]any{},
		})
		require.False(t, res.OK)
		require.Equal(t, "Unknown local tool: no_such_tool", res.Error)
	})
}

func TestLocalMCPService_AskUserPlainAndSuggestions(t *testing.T) {
	t.Parallel()

	t.Run("sanitizes suggestions, survives reconnect snapshot, and accepts arbitrary text", func(t *testing.T) {
		svc, rec := newTestLocalService(5 * time.Second)
		defer svc.Close()

		done := make(chan LocalToolCallResponse, 1)
		go func() {
			done <- svc.HandleToolCall(context.Background(), LocalToolCallRequest{
				RequestID:      "choices",
				Tool:           ToolAskUser,
				ConversationID: "thread-a",
				Args: map[string]any{
					"question": "Which database?",
					"suggestions": []any{
						" SQLite ", "", "SQLite", 7, "Postgres", strings.Repeat("a", 81), "extra",
					},
				},
			})
		}()

		var prompt types.PendingPrompt
		require.Eventually(t, func() bool {
			ps := svc.PendingPrompts("thread-a")
			if len(ps) == 1 {
				prompt = ps[0]
				return true
			}
			return false
		}, time.Second, 5*time.Millisecond)

		require.Equal(t, "question", prompt.Kind)
		require.Equal(t, "Which database?", prompt.Question)
		require.Equal(t, []string{"SQLite", "Postgres"}, prompt.Suggestions)
		require.NotNil(t, prompt.Placeholder)
		require.Equal(t, "", *prompt.Placeholder)
		require.True(t, svc.WaitingConversationIDs()["thread-a"])

		events := rec.all()
		require.NotEmpty(t, events)
		require.Equal(t, types.WSEventAskUserPrompt, events[0].Type)
		require.Equal(t, []string{"SQLite", "Postgres"}, events[0].Data["suggestions"])

		require.NoError(t, svc.AnswerPrompt("thread-a", prompt.PromptID, types.PromptAnswer{
			Answer: strPtr("Use an in-memory store"),
		}))

		res := <-done
		require.True(t, res.OK)
		require.Equal(t, map[string]any{"answer": "Use an in-memory store"}, res.Result)
		require.Empty(t, svc.PendingPrompts("thread-a"))
		require.Empty(t, svc.WaitingConversationIDs())
	})

	t.Run("plain ask_user omits suggestions when unset and includes placeholder", func(t *testing.T) {
		svc, rec := newTestLocalService(5 * time.Second)
		defer svc.Close()

		done := make(chan LocalToolCallResponse, 1)
		go func() {
			done <- svc.HandleToolCall(context.Background(), LocalToolCallRequest{
				RequestID: "rq1",
				Tool:      ToolAskUser,
				Args:      map[string]any{"question": "What is your name?", "placeholder": "e.g. Alice"},
			})
		}()

		var ev OutboundEvent
		require.Eventually(t, func() bool {
			evs := rec.all()
			if len(evs) > 0 {
				ev = evs[0]
				return true
			}
			return false
		}, time.Second, 5*time.Millisecond)

		require.Equal(t, types.WSEventAskUserPrompt, ev.Type)
		require.Equal(t, "What is your name?", ev.Data["question"])
		require.Equal(t, "e.g. Alice", ev.Data["placeholder"])
		_, hasSuggestions := ev.Data["suggestions"]
		require.False(t, hasSuggestions)
		qid, ok := ev.Data["questionId"].(string)
		require.True(t, ok)
		require.Equal(t, qid, ev.Data["promptId"])

		require.NoError(t, svc.AnswerPrompt("", qid, types.PromptAnswer{Answer: strPtr("Bob")}))
		res := <-done
		require.True(t, res.OK)
		require.Equal(t, map[string]any{"answer": "Bob"}, res.Result)
	})

	t.Run("empty question fails immediately", func(t *testing.T) {
		svc, _ := newTestLocalService(500 * time.Millisecond)
		defer svc.Close()

		res := svc.HandleToolCall(context.Background(), LocalToolCallRequest{
			RequestID: "rq2", Tool: ToolAskUser, Args: map[string]any{"question": "   "},
		})
		require.False(t, res.OK)
		require.Equal(t, "ask_user: question must not be empty", res.Error)
	})

	t.Run("times out after AskTimeout and closes prompt", func(t *testing.T) {
		svc, rec := newTestLocalService(50 * time.Millisecond)
		defer svc.Close()

		done := make(chan LocalToolCallResponse, 1)
		go func() {
			done <- svc.HandleToolCall(context.Background(), LocalToolCallRequest{
				RequestID: "rt1",
				Tool:      ToolAskUser,
				Args:      map[string]any{"question": "Still there?"},
			})
		}()

		var prompt types.PendingPrompt
		require.Eventually(t, func() bool {
			ps := svc.PendingPrompts("default")
			if len(ps) == 1 {
				prompt = ps[0]
				return true
			}
			return false
		}, time.Second, 2*time.Millisecond)

		res := <-done
		require.False(t, res.OK)
		require.Contains(t, res.Error, "Timed out waiting for operator reply")
		require.Empty(t, svc.PendingPrompts("default"))

		err := svc.AnswerPrompt("", prompt.PromptID, types.PromptAnswer{Answer: strPtr("Too late")})
		require.ErrorIs(t, err, ErrStalePrompt)

		events := rec.all()
		last := events[len(events)-1]
		require.Equal(t, types.WSEventPromptClosed, last.Type)
		require.Equal(t, map[string]any{"promptId": prompt.PromptID}, last.Data)
	})
}

func TestLocalMCPService_ConfirmActionAndScoping(t *testing.T) {
	t.Parallel()

	t.Run("confirm_action emits defaults, custom labels, and mobile push transitions", func(t *testing.T) {
		var pushMu sync.Mutex
		var pushes [][2]string
		svc := NewLocalMCPService(LocalMCPConfig{
			AskTimeout:   5 * time.Second,
			IsProcessing: func(string) bool { return true },
			OnMobilePush: func(kind, convID string) {
				pushMu.Lock()
				pushes = append(pushes, [2]string{kind, convID})
				pushMu.Unlock()
			},
		})
		defer svc.Close()
		rec := &eventRecorder{}
		unsub := svc.Subscribe(rec.record)
		defer unsub()

		done := make(chan LocalToolCallResponse, 1)
		go func() {
			done <- svc.HandleToolCall(context.Background(), LocalToolCallRequest{
				RequestID:      "rc1",
				Tool:           ToolConfirmAction,
				ConversationID: "thread-c",
				Args: map[string]any{
					"message":      "Delete all data?",
					"confirmLabel": "Delete",
					"cancelLabel":  "Cancel",
				},
			})
		}()

		var prompt types.PendingPrompt
		require.Eventually(t, func() bool {
			ps := svc.PendingPrompts("thread-c")
			if len(ps) == 1 {
				prompt = ps[0]
				return true
			}
			return false
		}, time.Second, 5*time.Millisecond)

		require.Equal(t, "confirmation", prompt.Kind)
		require.Equal(t, "Delete all data?", prompt.Message)
		require.Equal(t, "Delete", prompt.ConfirmLabel)
		require.Equal(t, "Cancel", prompt.CancelLabel)
		require.Nil(t, prompt.Placeholder)

		// Wrong kind returns ErrStalePrompt without closing prompt.
		require.ErrorIs(t, svc.AnswerPrompt("thread-c", prompt.PromptID, types.PromptAnswer{
			Answer: strPtr("yes"),
		}), ErrStalePrompt)
		require.Len(t, svc.PendingPrompts("thread-c"), 1)

		// Wrong conversation returns ErrStalePrompt without closing prompt.
		require.ErrorIs(t, svc.AnswerPrompt("thread-other", prompt.PromptID, types.PromptAnswer{
			Confirmed: boolPtr(false),
		}), ErrStalePrompt)

		// Valid confirmation closes prompt.
		require.NoError(t, svc.AnswerPrompt("thread-c", prompt.PromptID, types.PromptAnswer{
			Confirmed: boolPtr(false),
		}))

		res := <-done
		require.True(t, res.OK)
		require.Equal(t, map[string]any{"confirmed": false}, res.Result)

		// Duplicate answer returns ErrStalePrompt.
		require.ErrorIs(t, svc.AnswerPrompt("thread-c", prompt.PromptID, types.PromptAnswer{
			Confirmed: boolPtr(true),
		}), ErrStalePrompt)

		pushMu.Lock()
		require.Equal(t, [][2]string{{"approval_needed", "thread-c"}, {"working", "thread-c"}}, pushes)
		pushMu.Unlock()
	})

	t.Run("confirm_action defaults labels and rejects empty message", func(t *testing.T) {
		svc, _ := newTestLocalService(5 * time.Second)
		defer svc.Close()

		empty := svc.HandleToolCall(context.Background(), LocalToolCallRequest{
			RequestID: "rc2", Tool: ToolConfirmAction, Args: map[string]any{"message": ""},
		})
		require.False(t, empty.OK)
		require.Equal(t, "confirm_action: message must not be empty", empty.Error)

		done := make(chan LocalToolCallResponse, 1)
		go func() {
			done <- svc.HandleToolCall(context.Background(), LocalToolCallRequest{
				RequestID: "rc3", Tool: ToolConfirmAction, Args: map[string]any{"message": "Proceed?"},
			})
		}()

		var prompt types.PendingPrompt
		require.Eventually(t, func() bool {
			ps := svc.PendingPrompts("thread-a")
			if len(ps) == 1 {
				prompt = ps[0]
				return true
			}
			return false
		}, time.Second, 5*time.Millisecond)
		require.Equal(t, "Yes", prompt.ConfirmLabel)
		require.Equal(t, "No", prompt.CancelLabel)
		// Conversation-less prompts appear across conversations and accept answers from any conversation.
		require.Equal(t, prompt, svc.PendingPrompts("thread-b")[0])
		require.NoError(t, svc.AnswerPrompt("thread-b", prompt.PromptID, types.PromptAnswer{Confirmed: boolPtr(true)}))

		res := <-done
		require.True(t, res.OK)
		require.Equal(t, map[string]any{"confirmed": true}, res.Result)
	})
}

func TestLocalMCPService_StructuredQuestionForms(t *testing.T) {
	t.Parallel()

	t.Run("validates form answers per conversation and supports legacy 1-at-a-time replies", func(t *testing.T) {
		svc, rec := newTestLocalService(5 * time.Second)
		defer svc.Close()

		done := make(chan LocalToolCallResponse, 1)
		go func() {
			done <- svc.HandleToolCall(context.Background(), LocalToolCallRequest{
				RequestID:      "form",
				ConversationID: "a",
				Tool:           ToolAskUser,
				Args: map[string]any{
					"question": "Review",
					"questions": []any{
						map[string]any{
							"prompt":  "Database?",
							"options": []any{map[string]any{"label": "SQLite"}},
						},
						map[string]any{
							"prompt":          "Checks?",
							"multiSelect":     true,
							"allowCustomText": false,
							"options":         []any{map[string]any{"label": "Test"}},
						},
					},
				},
			})
		}()

		var first types.PendingPrompt
		require.Eventually(t, func() bool {
			ps := svc.PendingPrompts("a")
			if len(ps) == 1 {
				first = ps[0]
				return true
			}
			return false
		}, time.Second, 5*time.Millisecond)

		require.Equal(t, "question", first.Kind)
		require.Equal(t, "1. Database? (SQLite)\n2. Checks? (Test)", first.Question)
		require.Empty(t, svc.PendingPrompts("b"))

		// Wrong conversation -> 409 stale_prompt.
		require.ErrorIs(t, svc.AnswerPrompt("b", first.PromptID, types.PromptAnswer{
			Answers: [][]string{{"X"}, {"Test"}},
		}), ErrStalePrompt)

		// Invalid custom option when allowCustomText=false -> 400 invalid_answers (keeps prompt open).
		require.ErrorIs(t, svc.AnswerPrompt("a", first.PromptID, types.PromptAnswer{
			Answers: [][]string{{"X"}, {"Unknown"}},
		}), ErrInvalidAnswers)

		// Too many selections for single-select question -> 400 invalid_answers (keeps prompt open).
		require.ErrorIs(t, svc.AnswerPrompt("a", first.PromptID, types.PromptAnswer{
			Answers: [][]string{{"X", "Y"}, {"Test"}},
		}), ErrInvalidAnswers)

		// Legacy single-line answer completes question 1 and opens follow-up prompt for question 2.
		require.NoError(t, svc.AnswerPrompt("a", first.PromptID, types.PromptAnswer{
			Answer: strPtr("SQLite"),
		}))

		var next types.PendingPrompt
		require.Eventually(t, func() bool {
			ps := svc.PendingPrompts("a")
			if len(ps) == 1 && ps[0].PromptID != first.PromptID {
				next = ps[0]
				return true
			}
			return false
		}, time.Second, 5*time.Millisecond)
		require.Equal(t, "Checks? (Test)", next.Question)

		// First prompt is now stale.
		require.ErrorIs(t, svc.AnswerPrompt("a", first.PromptID, types.PromptAnswer{
			Answer: strPtr("stale"),
		}), ErrStalePrompt)

		// Answer second prompt.
		require.NoError(t, svc.AnswerPrompt("a", next.PromptID, types.PromptAnswer{
			Answer: strPtr("Test"),
		}))

		res := <-done
		require.True(t, res.OK)
		raw, err := json.Marshal(res.Result)
		require.NoError(t, err)
		var parsed map[string]any
		require.NoError(t, json.Unmarshal(raw, &parsed))
		require.Equal(t, "SQLite\nTest", parsed["answer"])
		require.Equal(t, []any{[]any{"SQLite"}, []any{"Test"}}, parsed["answers"])
		require.Equal(t, 2, rec.countType(types.WSEventPromptClosed))
	})

	t.Run("rejects invalid or unscoped form", func(t *testing.T) {
		svc, _ := newTestLocalService(500 * time.Millisecond)
		defer svc.Close()

		unscoped := svc.HandleToolCall(context.Background(), LocalToolCallRequest{
			RequestID: "f1",
			Tool:      ToolAskUser,
			Args: map[string]any{
				"question":  "Pick",
				"questions": []any{map[string]any{"prompt": "Pick one"}},
			},
		})
		require.False(t, unscoped.OK)
		require.Equal(t, "Invalid or unscoped form", unscoped.Error)

		secret := svc.HandleToolCall(context.Background(), LocalToolCallRequest{
			RequestID:      "f2",
			ConversationID: "chat",
			Tool:           ToolAskUser,
			Args: map[string]any{
				"question":  "Token",
				"questions": []any{map[string]any{"prompt": "API key?", "isSecret": true}},
			},
		})
		require.False(t, secret.OK)
		require.Equal(t, "Invalid or unscoped form", secret.Error)
	})

	t.Run("unattended, inbox, cancelled, and timed-out forms never grant an answer", func(t *testing.T) {
		svc, rec := newTestLocalService(40 * time.Millisecond)
		defer svc.Close()

		questions := []types.FormQuestion{
			{ID: "x", Prompt: "Pick", Options: []types.FormOption{}, MultiSelect: false, AllowCustomText: true},
		}

		// No listener -> skipped immediately without emitting any events.
		svc.SetHasListener(func(string) bool { return false })
		reply := svc.AskForm(context.Background(), questions, "chat")
		require.NotNil(t, reply.Skipped)
		require.True(t, *reply.Skipped)
		require.NotNil(t, reply.Answer)
		require.Equal(t, "", *reply.Answer)
		require.Empty(t, rec.all())

		// Inbox conversation -> skipped immediately even when listener returns true.
		svc.SetHasListener(func(string) bool { return true })
		inboxReply := svc.AskForm(context.Background(), questions, InboxConversationID)
		require.NotNil(t, inboxReply.Skipped)
		require.True(t, *inboxReply.Skipped)
		require.Empty(t, rec.all())

		// Context cancel while waiting -> skipped cleanly.
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan types.PromptAnswer, 1)
		go func() {
			done <- svc.AskForm(ctx, questions, "chat")
		}()
		require.Eventually(t, func() bool {
			return len(svc.PendingPrompts("chat")) == 1
		}, time.Second, 2*time.Millisecond)
		cancel()
		cancelledReply := <-done
		require.NotNil(t, cancelledReply.Skipped)
		require.True(t, *cancelledReply.Skipped)

		// Timeout -> skipped cleanly.
		timedOut := svc.AskForm(context.Background(), questions, "chat")
		require.NotNil(t, timedOut.Skipped)
		require.True(t, *timedOut.Skipped)
		require.Empty(t, svc.PendingPrompts("chat"))
	})

	t.Run("AskProviderQuestions adapts AskForm for provider StreamingCallbacks", func(t *testing.T) {
		svc, _ := newTestLocalService(5 * time.Second)
		defer svc.Close()

		questions := []types.FormQuestion{
			{
				ID:              "q1",
				Prompt:          "Environment?",
				Options:         []types.FormOption{{Label: "staging"}, {Label: "prod"}},
				MultiSelect:     false,
				AllowCustomText: false,
			},
		}

		done := make(chan [][]string, 1)
		go func() {
			ans, err := svc.AskProviderQuestions(context.Background(), "conv-p", questions)
			require.NoError(t, err)
			done <- ans
		}()

		var prompt types.PendingPrompt
		require.Eventually(t, func() bool {
			ps := svc.PendingPrompts("conv-p")
			if len(ps) == 1 {
				prompt = ps[0]
				return true
			}
			return false
		}, time.Second, 5*time.Millisecond)

		require.NoError(t, svc.AnswerPrompt("conv-p", prompt.PromptID, types.PromptAnswer{
			Answers: [][]string{{"staging"}},
		}))

		answers := <-done
		require.Equal(t, [][]string{{"staging"}}, answers)

		// Skipped form returns (nil, nil).
		svc.SetHasListener(func(string) bool { return false })
		skippedAns, err := svc.AskProviderQuestions(context.Background(), "conv-p", questions)
		require.NoError(t, err)
		require.Nil(t, skippedAns)
	})
}

func TestLocalMCPService_CancelConversationPromptsAndClose(t *testing.T) {
	t.Parallel()

	t.Run("CancelConversationPrompts cancels only target conversation prompts", func(t *testing.T) {
		svc, rec := newTestLocalService(5 * time.Second)
		defer svc.Close()

		resA := make(chan LocalToolCallResponse, 1)
		resB := make(chan LocalToolCallResponse, 1)
		formA := make(chan types.PromptAnswer, 1)

		go func() {
			resA <- svc.HandleToolCall(context.Background(), LocalToolCallRequest{
				RequestID: "a1", ConversationID: "conv-a", Tool: ToolConfirmAction, Args: map[string]any{"message": "Run?"},
			})
		}()
		go func() {
			formA <- svc.AskForm(context.Background(), []types.FormQuestion{
				{ID: "1", Prompt: "Choice?", AllowCustomText: true},
			}, "conv-a")
		}()
		go func() {
			resB <- svc.HandleToolCall(context.Background(), LocalToolCallRequest{
				RequestID: "b1", ConversationID: "conv-b", Tool: ToolAskUser, Args: map[string]any{"question": "Name?"},
			})
		}()

		require.Eventually(t, func() bool {
			return len(svc.PendingPrompts("conv-a")) == 2 && len(svc.PendingPrompts("conv-b")) == 1
		}, time.Second, 5*time.Millisecond)

		svc.CancelConversationPrompts("conv-a")

		outA := <-resA
		require.False(t, outA.OK)
		require.Equal(t, ErrPromptCancelled.Error(), outA.Error)

		outFormA := <-formA
		require.NotNil(t, outFormA.Skipped)
		require.True(t, *outFormA.Skipped)

		require.Empty(t, svc.PendingPrompts("conv-a"))
		require.Equal(t, 2, rec.countType(types.WSEventPromptClosed))

		// conv-b is untouched and can still be answered.
		promptsB := svc.PendingPrompts("conv-b")
		require.Len(t, promptsB, 1)
		require.NoError(t, svc.AnswerPrompt("conv-b", promptsB[0].PromptID, types.PromptAnswer{Answer: strPtr("Zoe")}))
		outB := <-resB
		require.True(t, outB.OK)
		require.Equal(t, map[string]any{"answer": "Zoe"}, outB.Result)
	})

	t.Run("Close shuts down all pending prompts with Server shutting down", func(t *testing.T) {
		svc, _ := newTestLocalService(5 * time.Second)

		done := make(chan LocalToolCallResponse, 1)
		go func() {
			done <- svc.HandleToolCall(context.Background(), LocalToolCallRequest{
				RequestID: "shutdown", Tool: ToolConfirmAction, Args: map[string]any{"message": "Continue?"},
			})
		}()

		var prompt types.PendingPrompt
		require.Eventually(t, func() bool {
			ps := svc.PendingPrompts("default")
			if len(ps) == 1 {
				prompt = ps[0]
				return true
			}
			return false
		}, time.Second, 5*time.Millisecond)

		svc.Close()
		res := <-done
		require.False(t, res.OK)
		require.Equal(t, "Server shutting down", res.Error)
		require.Empty(t, svc.PendingPrompts("default"))
		require.ErrorIs(t, svc.AnswerPrompt("default", prompt.PromptID, types.PromptAnswer{
			Confirmed: boolPtr(true),
		}), ErrStalePrompt)
	})

	t.Run("ResolveLocalMCPLaunchFromEnv produces single-binary launch spec", func(t *testing.T) {
		envMap := map[string]string{
			"PORT":                 "4444",
			"AGENT_PASSWORD":       "secret",
			"FIBE_LOCAL_MCP_TOKEN": "tok-1",
			"CONVERSATION_ID":      "conv-1",
		}
		launch := ResolveLocalMCPLaunchFromEnv("/usr/local/bin/fibe-agent", func(k string) string {
			return envMap[k]
		})
		require.Equal(t, "/usr/local/bin/fibe-agent", launch.Command)
		require.Empty(t, launch.Args)
		require.Equal(t, map[string]string{
			"FIBE_LOCAL_MCP_SERVER": "1",
			"PORT":                  "4444",
			"AGENT_PASSWORD":        "secret",
			"FIBE_LOCAL_MCP_TOKEN":  "tok-1",
			"CONVERSATION_ID":       "conv-1",
		}, launch.Env)

		// Verify sentinel errors don't accidentally match each other.
		require.False(t, errors.Is(ErrStalePrompt, ErrInvalidAnswers))
	})
}

func TestPromptPushSkipsOpenAnsweredBySubscriber(t *testing.T) {
	var pushes []string
	svc := NewLocalMCPService(LocalMCPConfig{
		OnMobilePush: func(kind, id string) { pushes = append(pushes, kind) },
	})
	defer svc.Close()
	defer svc.Subscribe(func(ev OutboundEvent) {
		if ev.Type == types.WSEventAskUserPrompt {
			require.NoError(t, svc.AnswerPrompt("chat", ev.Data["promptId"].(string), types.PromptAnswer{Answer: strPtr("ok")}))
		}
	})()
	result, err := svc.askUser(context.Background(), "Question?", "", "chat", nil)
	require.NoError(t, err)
	require.Equal(t, "ok", result["answer"])
	require.Empty(t, svc.PendingPrompts("chat"))
	require.Equal(t, []string{"idle"}, pushes)
}

func TestPromptPushSkipsCloseSupersededByConfirmation(t *testing.T) {
	pushed := make(chan string, 8)
	svc := NewLocalMCPService(LocalMCPConfig{
		OnMobilePush: func(kind, id string) { pushed <- kind },
	})
	defer svc.Close()
	done := make(chan error, 1)
	entry := svc.registerPending(types.PendingPrompt{PromptID: "earlier", ConversationID: "chat", Kind: "question", Question: "Question?"})
	defer svc.Subscribe(func(ev OutboundEvent) {
		if ev.Type != types.WSEventPromptClosed || ev.Data["promptId"] != entry.prompt.PromptID {
			return
		}
		go func() {
			_, err := svc.confirmAction(context.Background(), "Proceed?", "yes", "no", "chat")
			done <- err
		}()
		select {
		case kind := <-pushed:
			require.Equal(t, "approval_needed", kind)
		case <-time.After(2 * time.Second):
			t.Fatal("confirmation did not open")
		}
	})()
	require.NoError(t, svc.AnswerPrompt("chat", "earlier", types.PromptAnswer{Answer: strPtr("yes")}))
	prompts := svc.PendingPrompts("chat")
	require.Len(t, prompts, 1)
	require.Equal(t, "confirmation", prompts[0].Kind)
	require.Empty(t, pushed, "stale close cannot report idle over another pending decision")
	require.NoError(t, svc.AnswerPrompt("chat", prompts[0].PromptID, types.PromptAnswer{Confirmed: boolPtr(true)}))
	require.NoError(t, <-done)
	require.Len(t, pushed, 1)
	require.Equal(t, "idle", <-pushed)
}

func TestPromptPushSerializesReentrantAnswerWithoutLockingService(t *testing.T) {
	svc := NewLocalMCPService()
	defer svc.Close()
	var pushes []string
	svc.SetOnMobilePush(func(kind, id string) {
		if kind == "input_needed" {
			prompts := svc.PendingPrompts(id)
			require.Len(t, prompts, 1)
			require.NoError(t, svc.AnswerPrompt(id, prompts[0].PromptID, types.PromptAnswer{Answer: strPtr("ok")}))
		}
		pushes = append(pushes, kind)
	})
	_, err := svc.askUser(context.Background(), "Question?", "", "chat", nil)
	require.NoError(t, err)
	require.Empty(t, svc.PendingPrompts("chat"))
	require.Equal(t, []string{"input_needed", "idle"}, pushes)
}
