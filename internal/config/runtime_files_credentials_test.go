package config

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWriteRuntimeFiles(t *testing.T) {
	setup := func(t *testing.T) string {
		t.Helper()
		clearManagedEnv(t, "HOME", "DATA_DIR", "AGENT_RUNTIME_FILES_JSON")
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("DATA_DIR", filepath.Join(home, "data"))
		return home
	}

	t.Run("returns 0 when AGENT_RUNTIME_FILES_JSON is unset or invalid", func(t *testing.T) {
		setup(t)
		require.Equal(t, 0, WriteRuntimeFiles())

		t.Setenv("AGENT_RUNTIME_FILES_JSON", "not-json")
		require.Equal(t, 0, WriteRuntimeFiles())
	})

	t.Run("deep-merges JSON runtime files with exact mode", func(t *testing.T) {
		home := setup(t)
		target := filepath.Join(home, ".gemini", "settings.json")
		require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
		require.NoError(t, os.WriteFile(target, []byte(`{"theme":"dark","security":{"old":true}}`), 0o644))

		payload, err := json.Marshal(map[string]any{
			"version": 1,
			"files": []map[string]any{
				{
					"path":      target,
					"format":    "json",
					"operation": "deep_merge",
					"content":   map[string]any{"security": map[string]any{"auth": map[string]any{"selectedType": "oauth-personal"}}},
					"mode":      "0600",
				},
			},
		})
		require.NoError(t, err)
		t.Setenv("AGENT_RUNTIME_FILES_JSON", string(payload))

		require.Equal(t, 1, WriteRuntimeFiles())

		raw, err := os.ReadFile(target)
		require.NoError(t, err)
		require.True(t, len(raw) > 0 && raw[len(raw)-1] == '\n')

		var written map[string]any
		require.NoError(t, json.Unmarshal(raw, &written))
		require.Equal(t, "dark", written["theme"])
		sec := written["security"].(map[string]any)
		require.Equal(t, true, sec["old"])
		require.Equal(t, "oauth-personal", sec["auth"].(map[string]any)["selectedType"])

		info, err := os.Stat(target)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	})

	t.Run("overwrite operation replaces JSON instead of deep merging", func(t *testing.T) {
		home := setup(t)
		target := filepath.Join(home, ".gemini", "settings.json")
		require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
		require.NoError(t, os.WriteFile(target, []byte(`{"old":true}`), 0o644))

		payload, _ := json.Marshal(map[string]any{
			"files": []map[string]any{
				{"path": target, "format": "json", "operation": "overwrite", "content": map[string]any{"fresh": true}},
			},
		})
		t.Setenv("AGENT_RUNTIME_FILES_JSON", string(payload))
		require.Equal(t, 1, WriteRuntimeFiles())

		raw, err := os.ReadFile(target)
		require.NoError(t, err)
		require.JSONEq(t, `{"fresh":true}`, string(raw))
	})

	t.Run("writes text runtime files only when missing", func(t *testing.T) {
		home := setup(t)
		target := filepath.Join(home, "data", "agent-1", "opencode_workspace", "opencode.json")
		payload, _ := json.Marshal(map[string]any{
			"version": 1,
			"files": []map[string]any{
				{
					"path":      target,
					"format":    "text",
					"operation": "write_if_missing",
					"content":   `{"permission":"allow"}`,
					"mode":      "0644",
				},
			},
		})
		t.Setenv("AGENT_RUNTIME_FILES_JSON", string(payload))
		require.Equal(t, 1, WriteRuntimeFiles())

		got, err := os.ReadFile(target)
		require.NoError(t, err)
		require.Equal(t, `{"permission":"allow"}`, string(got))
		info, err := os.Stat(target)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o644), info.Mode().Perm())

		payload2, _ := json.Marshal(map[string]any{
			"version": 1,
			"files": []map[string]any{
				{
					"path":      target,
					"format":    "text",
					"operation": "write_if_missing",
					"content":   `{"permission":"deny"}`,
				},
			},
		})
		t.Setenv("AGENT_RUNTIME_FILES_JSON", string(payload2))
		require.Equal(t, 0, WriteRuntimeFiles())

		got, err = os.ReadFile(target)
		require.NoError(t, err)
		require.Equal(t, `{"permission":"allow"}`, string(got))
	})

	t.Run("skips unsafe paths outside allowed roots and non-matching content types", func(t *testing.T) {
		home := setup(t)
		outsideDir := t.TempDir()
		outside := filepath.Join(outsideDir, "outside.json")
		badJSON := filepath.Join(home, "bad-json.json")
		badText := filepath.Join(home, "bad-text.txt")

		payload, _ := json.Marshal(map[string]any{
			"version": 1,
			"files": []map[string]any{
				{"path": outside, "format": "json", "content": map[string]any{"unsafe": true}},
				{"path": "relative/path.txt", "format": "text", "content": "nope"},
				{"path": badJSON, "format": "json", "content": "not-an-object"},
				{"path": badText, "format": "text", "content": map[string]any{"not": "string"}},
			},
		})
		t.Setenv("AGENT_RUNTIME_FILES_JSON", string(payload))
		require.Equal(t, 0, WriteRuntimeFiles())

		_, err := os.Stat(outside)
		require.True(t, os.IsNotExist(err))
		_, err = os.Stat(badJSON)
		require.True(t, os.IsNotExist(err))
		_, err = os.Stat(badText)
		require.True(t, os.IsNotExist(err))
	})
}

func TestLoadInjectedCredentials(t *testing.T) {
	t.Run("returns false when unset, empty, missing SESSION_DIR, or invalid JSON", func(t *testing.T) {
		clearManagedEnv(t, "AGENT_CREDENTIALS_JSON", "SESSION_DIR")
		dir := t.TempDir()
		t.Setenv("SESSION_DIR", dir)

		require.False(t, LoadInjectedCredentials())

		t.Setenv("AGENT_CREDENTIALS_JSON", "")
		require.False(t, LoadInjectedCredentials())

		t.Setenv("AGENT_CREDENTIALS_JSON", "not-json")
		require.False(t, LoadInjectedCredentials())

		t.Setenv("AGENT_CREDENTIALS_JSON", `["a","b"]`)
		require.False(t, LoadInjectedCredentials())

		t.Setenv("AGENT_CREDENTIALS_JSON", `{}`)
		require.False(t, LoadInjectedCredentials())

		t.Setenv("AGENT_CREDENTIALS_JSON", `{"token.txt":"abc"}`)
		_ = os.Unsetenv("SESSION_DIR")
		require.False(t, LoadInjectedCredentials())
	})

	t.Run("writes plain, nested, and base64 credential files with 0600 and blocks traversal", func(t *testing.T) {
		clearManagedEnv(t, "AGENT_CREDENTIALS_JSON", "SESSION_DIR")
		parent := t.TempDir()
		sessionDir := filepath.Join(parent, "nested", "session")
		t.Setenv("SESSION_DIR", sessionDir)

		rawBinary := []byte{0, 1, 2, 3, 255}
		payload, err := json.Marshal(map[string]string{
			"agent_token.txt":                               "sk-ant-123",
			"antigravity-cli/cache/last_conversations.json": `{"workspace":"session-1"}`,
			".local/share/keyrings/login.keyring":           "__fibe_base64__:" + base64.StdEncoding.EncodeToString(rawBinary),
			"../../../etc/passwd":                           "malicious",
			"../bad.txt":                                    "traversal",
			"/abs/path.txt":                                 "abs",
		})
		require.NoError(t, err)
		t.Setenv("AGENT_CREDENTIALS_JSON", string(payload))

		require.True(t, LoadInjectedCredentials())

		tokenPath := filepath.Join(sessionDir, "agent_token.txt")
		got, err := os.ReadFile(tokenPath)
		require.NoError(t, err)
		require.Equal(t, "sk-ant-123", string(got))
		info, err := os.Stat(tokenPath)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

		nestedPath := filepath.Join(sessionDir, "antigravity-cli", "cache", "last_conversations.json")
		got, err = os.ReadFile(nestedPath)
		require.NoError(t, err)
		require.Equal(t, `{"workspace":"session-1"}`, string(got))

		binPath := filepath.Join(sessionDir, ".local", "share", "keyrings", "login.keyring")
		got, err = os.ReadFile(binPath)
		require.NoError(t, err)
		require.Equal(t, rawBinary, got)

		_, err = os.Stat(filepath.Join(parent, "nested", "bad.txt"))
		require.True(t, os.IsNotExist(err))
	})

	t.Run("rejects pure traversal payload and handles write failure gracefully", func(t *testing.T) {
		clearManagedEnv(t, "AGENT_CREDENTIALS_JSON", "SESSION_DIR")
		dir := t.TempDir()
		t.Setenv("SESSION_DIR", dir)
		t.Setenv("AGENT_CREDENTIALS_JSON", `{"../../../etc/passwd":"malicious"}`)
		require.False(t, LoadInjectedCredentials())

		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		require.Empty(t, entries)

		blockingFile := filepath.Join(dir, "not-a-dir")
		require.NoError(t, os.WriteFile(blockingFile, []byte("block"), 0o644))
		t.Setenv("SESSION_DIR", blockingFile)
		t.Setenv("AGENT_CREDENTIALS_JSON", `{"file.txt":"content"}`)
		require.False(t, LoadInjectedCredentials())
	})
}
