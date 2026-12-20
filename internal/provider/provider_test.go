package provider

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/fibegg/fibe-agent-go/internal/types"
	"github.com/stretchr/testify/require"
)

func TestBuildProviderArgsAndSubagentModels(t *testing.T) {
	t.Setenv("PROVIDER_ARGS", `{"temperature":0.2,"verbose":true,"blocked-flag":"bad","remove-me":"bye"}`)
	args := BuildProviderArgs(ProviderArgsConfig{
		DefaultArgs: []ArgEntry{
			{Flag: "model", Value: "default-m"},
			{Flag: "remove-me", Value: "init"},
		},
		BlockedArgs: []ArgEntry{
			{Flag: "blocked-flag", Value: "enforced"},
			{Flag: "remove-me", Value: false},
			{Flag: "y", Value: true},
		},
	})
	require.Equal(t, []string{"--model", "default-m", "--temperature", "0.2", "--verbose", "--blocked-flag", "enforced", "-y"}, args)

	models := SubagentModels(`{"reviewer":"anthropic/claude-sonnet-4-5","enabled":"bad","build":"openai/gpt-5"}`)
	require.Len(t, models, 2)
	require.Equal(t, "reviewer", models[0].Role)

	ocRoles := OpencodeRoles(models)
	require.Contains(t, ocRoles, "reviewer")
	require.NotContains(t, ocRoles, "build")

	hookRes := ApplyClaudeRoleHook(models, "PreToolUse", "Task", map[string]any{"subagent_type": "reviewer", "prompt": "hi"})
	hso, ok := hookRes["hookSpecificOutput"].(map[string]any)
	require.True(t, ok)
	upd := hso["updatedInput"].(map[string]any)
	require.Equal(t, "anthropic/claude-sonnet-4-5", upd["model"])

	codexArgs := CodexRoleArgs(models)
	require.Len(t, codexArgs, 4)
	CleanupCodexRoleArgsDir()
}

func TestConversationPathsAndQuestionForms(t *testing.T) {
	tmp := t.TempDir()
	defDir := filepath.Join(tmp, "default")
	convDir := filepath.Join(tmp, "conversations", "c1")

	defPaths := NewConversationPaths(ConversationPathsOptions{
		ConversationDataDir: StaticDataDirProvider{
			DataDir:        defDir,
			DefaultDataDir: defDir,
			ConversationID: "default",
		},
		WorkspaceSubdir:   ".claude-ws",
		SessionMarkerFile: ".session",
	})
	c1Paths := NewConversationPaths(ConversationPathsOptions{
		ConversationDataDir: StaticDataDirProvider{
			DataDir:        convDir,
			DefaultDataDir: defDir,
			ConversationID: "c1",
		},
		WorkspaceSubdir:   ".claude-ws",
		SessionMarkerFile: ".session",
	})
	require.Equal(t, defPaths.GetWorkspaceDir(), c1Paths.GetWorkspaceDir())
	require.NotEqual(t, defPaths.GetSessionMarkerPath(), c1Paths.GetSessionMarkerPath())
	require.NoError(t, c1Paths.WriteSessionMarker("sess-123"))
	require.Equal(t, "sess-123", c1Paths.ReadSessionMarker())
	require.Equal(t, "", defPaths.ReadSessionMarker())

	qs := FormQuestions([]any{
		map[string]any{
			"id":       "db",
			"question": "Which DB?",
			"options":  []any{map[string]any{"label": "Postgres"}, map[string]any{"label": "SQLite"}},
		},
	})
	require.Len(t, qs, 1)
	rep := FormReply(qs, types.PromptAnswer{Answers: [][]string{{"Postgres"}}})
	require.NotNil(t, rep)
	require.Equal(t, "Postgres", rep.Answer)

	elicitRes := Elicit(context.Background(), json.RawMessage(`{
		"mode":"form",
		"message":"Pick env",
		"requestedSchema":{"type":"object","properties":{"env":{"type":"string","enum":["dev","prod"]}}}
	}`), func(_ context.Context, q []types.FormQuestion) ([][]string, error) {
		return [][]string{{"prod"}}, nil
	})
	require.Equal(t, "accept", elicitRes["action"])
}

func TestUsageSnapshotAndSanitize(t *testing.T) {
	snap := NewUsageSnapshot("claude-code", "oauth")
	snap.Kind = "subscription"
	snap.Windows = []types.UsageWindow{
		BuildUsageWindow(300, 85, nil, "", ""),
		BuildUsageWindow(10080, 20, nil, "", ""),
	}
	norm := NormalizeUsage(snap)
	require.Equal(t, "warning", norm.Status)
	require.NotNil(t, norm.PrimaryWindowID)
	require.Equal(t, "five_hour", *norm.PrimaryWindowID)

	san := SanitizeLogValue(`Authorization: Bearer secret-tok-123 https://user:pass@example.com sk-1234567890abcdef`)
	require.NotContains(t, san, "secret-tok-123")
	require.NotContains(t, san, "user:pass")
	require.NotContains(t, san, "sk-1234567890abcdef")
}
