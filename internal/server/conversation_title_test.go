package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/fibegg/fibe-agent-go/internal/conversation"
)

func TestConversationTitleReceiptsMatchTheReopenedList(t *testing.T) {
	dir := t.TempDir()
	open := func() *App {
		manager, err := conversation.NewConversationManager(conversation.Options{DataDir: dir})
		require.NoError(t, err)
		return &App{conversations: manager}
	}
	app := open()
	t.Cleanup(func() { require.NoError(t, app.conversations.Close()) })
	create := func(body string) map[string]any {
		req := httptest.NewRequest(http.MethodPost, "/api/conversations", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		app.handleCreateConversation(response, req)
		require.Equal(t, http.StatusCreated, response.Code)
		var row map[string]any
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &row))
		return row
	}
	created := create(`{"conversation_id":"thread","title":"First 🧭"}`)
	require.Equal(t, "First 🧭", created["title"])
	require.NotEmpty(t, created["createdAt"])
	require.NotEmpty(t, created["lastMessageAt"])
	for _, step := range []struct {
		id, suffix, title string
		acknowledged      bool
	}{
		{"default", "", "Reserved", false},
		{"inbox", "/title", "Reserved", false},
		{"thread", "", "Edited", true},
		{"thread", "/title", "Manual 🧭", true},
	} {
		body, err := json.Marshal(map[string]string{"title": step.title})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPatch, "/api/conversations/"+step.id+step.suffix, bytes.NewReader(body))
		req.SetPathValue("id", step.id)
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		if step.suffix == "" {
			app.handleUpdateConversation(response, req)
		} else {
			app.handleSetConversationTitle(response, req)
		}
		require.Equal(t, http.StatusOK, response.Code)
		expected, err := json.Marshal(map[string]bool{"ok": step.acknowledged})
		require.NoError(t, err)
		require.JSONEq(t, string(expected), response.Body.String())
	}
	// A repeated create with no title keeps the edit. A supplied title is an update.
	require.Equal(t, "Manual 🧭", create(`{"id":"thread"}`)["title"])
	require.Equal(t, "Manual 🧭", create(`{"id":"thread","title":"   "}`)["title"])
	require.Equal(t, "Latest", create(`{"id":"thread","title":"  Latest  "}`)["title"])
	require.NoError(t, app.conversations.Close())
	app = open()
	require.Equal(t, "Latest", app.conversations.Get("thread").Meta.Title)
	require.NotEqual(t, "Reserved", app.conversations.Get("default").Meta.Title)
	require.NotEqual(t, "Reserved", app.conversations.Get("inbox").Meta.Title)
	var matches int
	for _, row := range app.conversations.List() {
		if row.ID == "thread" {
			matches++
			require.Equal(t, "Latest", row.Title)
			require.Equal(t, created["createdAt"], row.CreatedAt)
			require.Equal(t, created["lastMessageAt"], row.LastMessageAt)
		}
	}
	require.Equal(t, 1, matches)
}
