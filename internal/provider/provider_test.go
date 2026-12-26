package provider

import (
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"testing"
	"time"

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

func TestClaudeQuestionsRejectDuplicateWireKeysBeforeAsking(t *testing.T) {
	for _, second := range []string{"Target", "  Target\t", "Destination"} {
		raw := []any{
			map[string]any{"id": "one", "header": "First", "question": "Target"},
			map[string]any{"id": "two", "header": "Second", "question": second},
		}
		calls := 0
		ask := func(_ context.Context, questions []types.FormQuestion) ([][]string, error) {
			calls++
			require.Len(t, questions, 2)
			return [][]string{{"blue"}, {"red"}}, nil
		}
		result := ClaudeAnswers(context.Background(), map[string]any{"questions": raw}, ask)
		if second == "Destination" {
			require.Equal(t, "allow", result["behavior"])
			require.Equal(t, map[string]string{"Target": "blue", "Destination": "red"}, result["updatedInput"].(map[string]any)["answers"])
			require.Equal(t, 1, calls)
		} else {
			require.Equal(t, "deny", result["behavior"])
			require.Zero(t, calls)
		}
		codex := CodexAnswers(context.Background(), raw, ask)["answers"].(map[string]any)
		require.Equal(t, map[string]any{"answers": []string{"blue"}}, codex["one"])
		require.Equal(t, map[string]any{"answers": []string{"red"}}, codex["two"])
	}
}

func TestClaudeMultipleAnswersDistinguishLiteralDelimiters(t *testing.T) {
	for _, tc := range []struct {
		values []string
		want   string
	}{
		{[]string{"red", "blue"}, "red, blue"},
		{[]string{"red, blue"}, `"red, blue"`},
		{[]string{`"red, blue"`}, `"\"red, blue\""`},
		{[]string{"red, blue", "white"}, `"red, blue", white`},
	} {
		raw := map[string]any{"questions": []any{map[string]any{"question": "Colors?", "multiSelect": true, "options": []any{
			map[string]any{"label": "red"}, map[string]any{"label": "blue"}, map[string]any{"label": "red, blue"},
			map[string]any{"label": "white"}, map[string]any{"label": `"red, blue"`},
		}}}}
		result := ClaudeAnswers(context.Background(), raw, func(_ context.Context, questions []types.FormQuestion) ([][]string, error) {
			reply := FormReply(questions, types.PromptAnswer{Answers: [][]string{tc.values}})
			require.NotNil(t, reply)
			return reply.Answers, nil
		})
		require.Equal(t, "allow", result["behavior"])
		require.Equal(t, tc.want, result["updatedInput"].(map[string]any)["answers"].(map[string]string)["Colors?"])
	}
}

func TestCancellationOnlyClosesThePrivateTurnGroup(t *testing.T) {
	otherCtx, stopOther := context.WithCancel(context.Background())
	defer stopOther()
	other := NewStreamCommand(otherCtx, "/bin/sh", "-c", "read value && echo \"$value\"")
	input, err := other.StdinPipe()
	require.NoError(t, err)
	output, err := other.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, other.Start())
	defer func() { stopOther(); _ = other.Wait() }()

	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	cmd := NewStreamCommand(ctx, "/bin/sh", "-c", "sleep 2 & printf x; wait")
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	first := make([]byte, 1)
	_, err = io.ReadFull(stdout, first)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { _, _ = io.Copy(io.Discard, stdout); done <- cmd.Wait() }()
	stop()
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(750 * time.Millisecond):
		t.Fatal("the helper retained stdout after context cancellation")
	}

	_, err = io.WriteString(input, "still-active\n")
	require.NoError(t, err)
	require.NoError(t, input.Close())
	remaining, err := io.ReadAll(output)
	require.NoError(t, err)
	require.Equal(t, "still-active\n", string(remaining))
}
