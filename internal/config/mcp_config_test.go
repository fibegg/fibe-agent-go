package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/require"
)

func setupMcpTestEnv(t *testing.T) string {
	t.Helper()
	clearManagedEnv(t,
		"HOME",
		"SESSION_DIR",
		"CURSOR_CONFIG_HOME",
		"DATA_DIR",
		"AGENT_PROVIDER",
		"MCP_CONFIG_JSON",
		"FIBE_AGENT_ID",
		"CONVERSATION_ID",
		"OPENCODE_CONFIG_CONTENT",
		"FIBE_DEFAULT_MCP_BIN_DIR",
		"FIBE_PRESET_INPUT_TOKEN",
		"ASK_USER_TIMEOUT_MS",
		"PI_CODING_AGENT_DIR",
	)
	SetManagedFibeMcpOverride(nil)
	t.Cleanup(func() { SetManagedFibeMcpOverride(nil) })

	testHome := t.TempDir()
	t.Setenv("HOME", testHome)
	return testHome
}

func readJSONMap(t *testing.T, p string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(p)
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(b, &m))
	return m
}

func TestWriteMcpConfigBasicAndProviders(t *testing.T) {
	t.Run("does nothing when MCP_CONFIG_JSON is not set", func(t *testing.T) {
		home := setupMcpTestEnv(t)
		t.Setenv("AGENT_PROVIDER", "gemini")
		WriteMcpConfig()
		_, err := os.Stat(filepath.Join(home, ".gemini", "settings.json"))
		require.True(t, os.IsNotExist(err))
	})

	t.Run("defaults to claude-code when AGENT_PROVIDER is unset and normalizes underscores", func(t *testing.T) {
		home := setupMcpTestEnv(t)
		t.Setenv("DATA_DIR", filepath.Join(home, "data"))
		t.Setenv("MCP_CONFIG_JSON", `{"mcpServers":{"fibe":{"serverUrl":"https://app.fibe.gg","authHeader":"Bearer test123"}}}`)

		WriteMcpConfig()
		_, err := os.Stat(filepath.Join(home, ".claude", "settings.json"))
		require.NoError(t, err)
		_, err = os.Stat(filepath.Join(home, ".gemini"))
		require.True(t, os.IsNotExist(err))

		t.Setenv("AGENT_PROVIDER", "claude_code")
		WriteMcpConfig()
		cfg := readJSONMap(t, filepath.Join(home, ".claude", "settings.json"))
		servers := cfg["mcpServers"].(map[string]any)
		require.Equal(t, map[string]any{
			"command": "mcp-remote-wrapper",
			"args":    []any{"https://app.fibe.gg", "--header", "Authorization:Bearer test123"},
		}, servers["fibe"])
	})

	t.Run("gemini provider preserves existing keys, handles http allow-http, legacy flat format, and extraServers", func(t *testing.T) {
		home := setupMcpTestEnv(t)
		t.Setenv("AGENT_PROVIDER", "gemini")
		geminiDir := filepath.Join(home, ".gemini")
		require.NoError(t, os.MkdirAll(geminiDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(geminiDir, "settings.json"), []byte(`{"theme":"dark"}`), 0o644))

		t.Setenv("MCP_CONFIG_JSON", `{"mcpServers":{"local-dev":{"serverUrl":"http://fibe.test/mcp","authHeader":"Bearer dev_key"}}}`)
		WriteMcpConfig(map[string]McpServerEntry{
			"docker": {Command: "uvx", Args: []string{"mcp-server-docker"}},
		})

		cfg := readJSONMap(t, filepath.Join(geminiDir, "settings.json"))
		require.Equal(t, "dark", cfg["theme"])
		servers := cfg["mcpServers"].(map[string]any)
		require.Equal(t, map[string]any{
			"command": "mcp-remote-wrapper",
			"args":    []any{"http://fibe.test/mcp", "--allow-http", "--header", "Authorization:Bearer dev_key"},
		}, servers["local-dev"])
		require.Equal(t, map[string]any{
			"command": "uvx",
			"args":    []any{"mcp-server-docker"},
		}, servers["docker"])

		// Legacy single-server flat format
		t.Setenv("MCP_CONFIG_JSON", `{"serverUrl":"https://app.fibe.gg","authHeader":"Bearer legacy_key"}`)
		WriteMcpConfig()
		cfg = readJSONMap(t, filepath.Join(geminiDir, "settings.json"))
		servers = cfg["mcpServers"].(map[string]any)
		require.Equal(t, map[string]any{
			"command": "mcp-remote-wrapper",
			"args":    []any{"https://app.fibe.gg", "--header", "Authorization:Bearer legacy_key"},
		}, servers["fibe"])
	})

	t.Run("antigravity provider writes config/mcp_config.json and replaces empty file", func(t *testing.T) {
		home := setupMcpTestEnv(t)
		t.Setenv("AGENT_PROVIDER", "antigravity")
		t.Setenv("SESSION_DIR", filepath.Join(home, ".gemini"))
		configDir := filepath.Join(home, ".gemini", "config")
		require.NoError(t, os.MkdirAll(configDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(configDir, "mcp_config.json"), []byte(""), 0o644))

		t.Setenv("MCP_CONFIG_JSON", `{"mcpServers":{"fibe":{"command":"fibe","args":["mcp","serve"],"env":{"FIBE_API_KEY":"k"}},"Sentry":{"serverUrl":"https://mcp.sentry.dev/mcp"}}}`)
		WriteMcpConfig(map[string]McpServerEntry{
			"docker": {Command: "uvx", Args: []string{"mcp-server-docker"}},
		})

		cfg := readJSONMap(t, filepath.Join(configDir, "mcp_config.json"))
		servers := cfg["mcpServers"].(map[string]any)
		require.Equal(t, map[string]any{
			"command": "fibe",
			"args":    []any{"mcp", "serve"},
			"env":     map[string]any{"FIBE_API_KEY": "k"},
		}, servers["fibe"])
		require.Equal(t, map[string]any{"serverUrl": "https://mcp.sentry.dev/mcp"}, servers["Sentry"])
		require.Equal(t, map[string]any{"command": "uvx", "args": []any{"mcp-server-docker"}}, servers["docker"])
	})

	t.Run("claude-code writes both project .mcp.json (with type stdio) and user settings.json", func(t *testing.T) {
		home := setupMcpTestEnv(t)
		t.Setenv("AGENT_PROVIDER", "claude-code")
		t.Setenv("DATA_DIR", filepath.Join(home, "data"))
		t.Setenv("FIBE_AGENT_ID", "agent/claude")
		t.Setenv("MCP_CONFIG_JSON", `{"mcpServers":{"fibe":{"command":"fibe","args":["mcp","serve"],"env":{"FIBE_API_KEY":"k"}}}}`)

		WriteMcpConfig()

		projectPath := filepath.Join(home, "data", "agent_claude", "claude_workspace", ".mcp.json")
		projectCfg := readJSONMap(t, projectPath)
		require.Equal(t, map[string]any{
			"type":    "stdio",
			"command": "fibe",
			"args":    []any{"mcp", "serve"},
			"env":     map[string]any{"FIBE_API_KEY": "k"},
		}, projectCfg["mcpServers"].(map[string]any)["fibe"])

		userCfg := readJSONMap(t, filepath.Join(home, ".claude", "settings.json"))
		require.Equal(t, map[string]any{
			"command": "fibe",
			"args":    []any{"mcp", "serve"},
			"env":     map[string]any{"FIBE_API_KEY": "k"},
		}, userCfg["mcpServers"].(map[string]any)["fibe"])
	})

	t.Run("openai-codex writes valid TOML, preserves non-MCP sections, escapes quotes, and derives bearer_token_env_var", func(t *testing.T) {
		home := setupMcpTestEnv(t)
		t.Setenv("AGENT_PROVIDER", "openai-codex")
		codexDir := filepath.Join(home, ".codex")
		require.NoError(t, os.MkdirAll(codexDir, 0o755))
		configPath := filepath.Join(codexDir, "config.toml")
		require.NoError(t, os.WriteFile(configPath, []byte("[mcp_servers.\"old-server\"]\nurl = \"https://old.com\"\n\n[general]\nmodel = \"gpt-4\"\n"), 0o644))

		t.Setenv("MCP_CONFIG_JSON", `{
			"mcpServers": {
				"old-server": {"serverUrl": "https://new.com", "authHeader": "Bearer ${env:FIBE_API_KEY}"},
				"quoted": {"command": "node", "args": ["script.js", "arg with \"quotes\""], "env": {"TOKEN": "val"}},
				"fibe-local": {"command": "fibe-local", "args": []}
			}
		}`)

		WriteMcpConfig()
		WriteMcpConfig() // idempotency check

		raw, err := os.ReadFile(configPath)
		require.NoError(t, err)
		content := string(raw)

		require.Contains(t, content, "[general]")
		require.Contains(t, content, `model = "gpt-4"`)
		require.Contains(t, content, `bearer_token_env_var = "FIBE_API_KEY"`)
		require.Contains(t, content, `args = ["script.js", "arg with \"quotes\""]`)
		require.Contains(t, content, `env = { TOKEN = "val" }`)
		require.Contains(t, content, `env_vars = ["FIBE_CHAT_CONVERSATION_ID"]`)
		require.Equal(t, 1, strings.Count(content, `[mcp_servers."old-server"]`))

		// Validate emitted TOML parses cleanly with BurntSushi/toml
		var decoded map[string]any
		_, err = toml.Decode(content, &decoded)
		require.NoError(t, err)
		mcpServers := decoded["mcp_servers"].(map[string]any)
		require.Equal(t, "https://new.com", mcpServers["old-server"].(map[string]any)["url"])
		require.Equal(t, "FIBE_API_KEY", mcpServers["old-server"].(map[string]any)["bearer_token_env_var"])
		require.Equal(t, []any{"script.js", `arg with "quotes"`}, mcpServers["quoted"].(map[string]any)["args"])
	})

	t.Run("cursor writes workspace .cursor/mcp.json with conversation id and SESSION_DIR without", func(t *testing.T) {
		home := setupMcpTestEnv(t)
		t.Setenv("AGENT_PROVIDER", "cursor")
		t.Setenv("DATA_DIR", filepath.Join(home, "data"))
		t.Setenv("FIBE_AGENT_ID", "agent/123")
		t.Setenv("MCP_CONFIG_JSON", `{"mcpServers":{"fibe":{"command":"fibe","args":["mcp","serve"],"env":{"FIBE_API_KEY":"k"}}}}`)

		WriteMcpConfig()
		wsPath := filepath.Join(home, "data", "agent_123", "cursor_workspace", ".cursor", "mcp.json")
		cfg := readJSONMap(t, wsPath)
		require.Contains(t, cfg["mcpServers"].(map[string]any), "fibe")

		_ = os.Unsetenv("FIBE_AGENT_ID")
		t.Setenv("SESSION_DIR", filepath.Join(home, ".cursor-session"))
		WriteMcpConfig()
		sessPath := filepath.Join(home, ".cursor-session", "mcp.json")
		cfg = readJSONMap(t, sessPath)
		require.Contains(t, cfg["mcpServers"].(map[string]any), "fibe")
	})

	t.Run("opencode writes local and remote MCP entries into OPENCODE_CONFIG_CONTENT", func(t *testing.T) {
		setupMcpTestEnv(t)
		t.Setenv("AGENT_PROVIDER", "opencode")
		t.Setenv("OPENCODE_CONFIG_CONTENT", `{"permission":"ask","share":"manual"}`)
		t.Setenv("MCP_CONFIG_JSON", `{
			"mcpServers": {
				"fibe": {"command": "fibe", "args": ["mcp", "serve"], "env": {"FIBE_API_KEY": "k"}},
				"raw-auth": {"serverUrl": "https://raw.example.test/mcp", "authHeader": "Bearer raw-token"},
				"explicit-env": {"serverUrl": "https://env.example.test/mcp", "bearerTokenEnvVar": "MCP_TOKEN"},
				"legacy-env": {"serverUrl": "https://legacy-env.example.test/mcp", "authHeader": "Bearer ${env:LEGACY_TOKEN}"},
				"legacy-raw": {"serverUrl": "https://legacy-raw.example.test/mcp", "authHeader": "Bearer ${RAW_TOKEN}"}
			}
		}`)

		WriteMcpConfig()

		var cfg map[string]any
		require.NoError(t, json.Unmarshal([]byte(os.Getenv("OPENCODE_CONFIG_CONTENT")), &cfg))
		require.Equal(t, "ask", cfg["permission"])
		mcp := cfg["mcp"].(map[string]any)
		require.Equal(t, map[string]any{
			"type":        "local",
			"enabled":     true,
			"command":     []any{"fibe", "mcp", "serve"},
			"environment": map[string]any{"FIBE_API_KEY": "k"},
		}, mcp["fibe"])
		require.Equal(t, "Bearer raw-token", mcp["raw-auth"].(map[string]any)["headers"].(map[string]any)["Authorization"])
		require.Equal(t, "Bearer {env:MCP_TOKEN}", mcp["explicit-env"].(map[string]any)["headers"].(map[string]any)["Authorization"])
		require.Equal(t, "Bearer {env:LEGACY_TOKEN}", mcp["legacy-env"].(map[string]any)["headers"].(map[string]any)["Authorization"])
		require.Equal(t, "Bearer {env:RAW_TOKEN}", mcp["legacy-raw"].(map[string]any)["headers"].(map[string]any)["Authorization"])
	})

	t.Run("pi writer scopes fibe-local, escapes literals, retires builtins, and writes 0600", func(t *testing.T) {
		home := setupMcpTestEnv(t)
		t.Setenv("AGENT_PROVIDER", "pi")
		t.Setenv("SESSION_DIR", home)
		mcpPath := filepath.Join(home, "mcp.json")
		require.NoError(t, os.WriteFile(mcpPath, []byte(`{"mcpServers":{"github":{"command":"old"},"other":{"command":"keep"}}}`), 0o600))

		t.Setenv("MCP_CONFIG_JSON", `{
			"mcpServers": {
				"remote": {"serverUrl": "http://localhost/mcp", "bearerTokenEnvVar": "FIBE_TOKEN", "headers": {"Custom": "!test $X"}},
				"stdio": {"command": "tool", "env": {"KEY": "!test $KEY"}}
			}
		}`)

		WriteMcpConfig(map[string]McpServerEntry{
			"fibe-local": {Command: "node", Env: map[string]string{"CONVERSATION_ID": "old"}},
		})

		cfg := readJSONMap(t, mcpPath)
		servers := cfg["mcpServers"].(map[string]any)
		require.NotContains(t, servers, "github")
		require.Equal(t, "keep", servers["other"].(map[string]any)["command"])
		require.Equal(t, "$!test $$KEY", servers["stdio"].(map[string]any)["env"].(map[string]any)["KEY"])
		require.Equal(t, map[string]any{
			"Authorization": "Bearer $FIBE_TOKEN",
			"Custom":        "$!test $$X",
		}, servers["remote"].(map[string]any)["headers"])

		local := servers["fibe-local"].(map[string]any)
		require.Equal(t, float64(310), local["timeout"])
		require.Equal(t, "direct", local["exposure"])
		require.Equal(t, map[string]any{
			"CONVERSATION_ID":           "$FIBE_CHAT_CONVERSATION_ID",
			"FIBE_CHAT_CONVERSATION_ID": "$FIBE_CHAT_CONVERSATION_ID",
		}, local["env"])

		info, err := os.Stat(mcpPath)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	})
}

func TestWriteMcpConfigRetiringCredentialsBundledAndPlaywrightSandbox(t *testing.T) {
	builtinJSON := `{
		"mcpServers": {
			"github": {"command": "mcp-github", "env": {"GITHUB_PERSONAL_ACCESS_TOKEN": "old-github"}},
			"gitea": {"command": "gitea-mcp", "env": {"GITEA_ACCESS_TOKEN": "old-gitea"}},
			"fibe": {"command": "fibe", "env": {"FIBE_API_KEY": "old-fibe"}},
			"fibe_sdk_custom": {"command": "custom-tool"}
		}
	}`

	for _, tc := range [][2]string{
		{"gemini", "settings.json"},
		{"antigravity", "config/mcp_config.json"},
		{"claude-code", "settings.json"},
		{"openai-codex", "config.toml"},
		{"cursor", "mcp.json"},
	} {
		t.Run("retires reserved credentials for "+tc[0], func(t *testing.T) {
			home := setupMcpTestEnv(t)
			t.Setenv("AGENT_PROVIDER", tc[0])
			t.Setenv("SESSION_DIR", home)
			t.Setenv("DATA_DIR", home)
			t.Setenv("MCP_CONFIG_JSON", builtinJSON)
			WriteMcpConfig()

			t.Setenv("MCP_CONFIG_JSON", `{"mcpServers":{}}`)
			WriteMcpConfig()

			outBytes, err := os.ReadFile(filepath.Join(home, tc[1]))
			require.NoError(t, err)
			out := string(outBytes)
			require.NotContains(t, out, "old-github")
			require.NotContains(t, out, "old-gitea")
			require.NotContains(t, out, "old-fibe")
			require.Contains(t, out, "custom-tool")
		})
	}

	t.Run("retires reserved credentials for opencode", func(t *testing.T) {
		setupMcpTestEnv(t)
		t.Setenv("AGENT_PROVIDER", "opencode")
		t.Setenv("MCP_CONFIG_JSON", builtinJSON)
		WriteMcpConfig()

		t.Setenv("MCP_CONFIG_JSON", `{"mcpServers":{}}`)
		WriteMcpConfig()

		content := os.Getenv("OPENCODE_CONFIG_CONTENT")
		require.NotContains(t, content, "old-github")
		require.NotContains(t, content, "old-gitea")
		require.NotContains(t, content, "old-fibe")
		require.Contains(t, content, "custom-tool")
	})

	t.Run("uses bundled binaries when executable and keeps npx when missing or pinned", func(t *testing.T) {
		home := setupMcpTestEnv(t)
		binDir := filepath.Join(home, "bin")
		require.NoError(t, os.MkdirAll(binDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(binDir, "context7-mcp"), []byte("#!/bin/sh\n"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(binDir, "playwright-mcp"), []byte("#!/bin/sh\n"), 0o755))

		t.Setenv("AGENT_PROVIDER", "opencode")
		t.Setenv("FIBE_DEFAULT_MCP_BIN_DIR", binDir)
		t.Setenv("MCP_CONFIG_JSON", `{
			"mcpServers": {
				"context7": {"command": "npx", "args": ["-y", "@upstash/context7-mcp@latest"], "env": {"CONTEXT7_API_KEY": "test-key"}},
				"playwright": {"command": "npx", "args": ["-y", "@playwright/mcp@latest", "--headless"]},
				"userContext7": {"command": "npx", "args": ["-y", "@upstash/context7-mcp@latest"]}
			}
		}`)

		WriteMcpConfig()

		var cfg map[string]any
		require.NoError(t, json.Unmarshal([]byte(os.Getenv("OPENCODE_CONFIG_CONTENT")), &cfg))
		mcp := cfg["mcp"].(map[string]any)
		require.Equal(t, []any{filepath.Join(binDir, "context7-mcp")}, mcp["context7"].(map[string]any)["command"])
		require.Equal(t, []any{filepath.Join(binDir, "playwright-mcp"), "--headless", "--no-sandbox"}, mcp["playwright"].(map[string]any)["command"])
		require.Equal(t, map[string]any{"PLAYWRIGHT_BROWSERS_PATH": "/usr/local/share/ms-playwright"}, mcp["playwright"].(map[string]any)["environment"])
		require.Equal(t, []any{"npx", "-y", "@upstash/context7-mcp@latest"}, mcp["userContext7"].(map[string]any)["command"])

		// Pinned version keeps npx
		WriteMcpConfig(map[string]McpServerEntry{
			"context7": {Command: "npx", Args: []string{"-y", "@upstash/context7-mcp@4.8.0"}},
		})
		require.NoError(t, json.Unmarshal([]byte(os.Getenv("OPENCODE_CONFIG_CONTENT")), &cfg))
		require.Equal(t, []any{"npx", "-y", "@upstash/context7-mcp@4.8.0"}, cfg["mcp"].(map[string]any)["context7"].(map[string]any)["command"])

		// Non-executable playwright-mcp falls back to npx with --no-sandbox
		require.NoError(t, os.Chmod(filepath.Join(binDir, "playwright-mcp"), 0o644))
		t.Setenv("AGENT_PROVIDER", "claude-code")
		t.Setenv("DATA_DIR", filepath.Join(home, "data"))
		WriteMcpConfig()
		claudeCfg := readJSONMap(t, filepath.Join(home, ".claude", "settings.json"))
		servers := claudeCfg["mcpServers"].(map[string]any)
		require.Equal(t, "npx", servers["playwright"].(map[string]any)["command"])
		require.Equal(t, []any{"-y", "@playwright/mcp@latest", "--headless", "--no-sandbox"}, servers["playwright"].(map[string]any)["args"])
	})

	t.Run("managed fibe override switches fibe to native streamable HTTP across providers", func(t *testing.T) {
		home := setupMcpTestEnv(t)
		t.Setenv("DATA_DIR", filepath.Join(home, "data"))
		t.Setenv("MCP_CONFIG_JSON", `{"mcpServers":{"fibe":{"command":"fibe","args":["mcp","serve"]}}}`)
		SetManagedFibeMcpOverride(&McpServerEntry{
			ServerURL: "http://127.0.0.1:43210/mcp",
			Type:      "http",
		})

		t.Setenv("AGENT_PROVIDER", "claude-code")
		WriteMcpConfig()
		claudeCfg := readJSONMap(t, filepath.Join(home, ".claude", "settings.json"))
		require.Equal(t, map[string]any{"type": "http", "url": "http://127.0.0.1:43210/mcp"}, claudeCfg["mcpServers"].(map[string]any)["fibe"])

		t.Setenv("AGENT_PROVIDER", "gemini")
		WriteMcpConfig()
		geminiCfg := readJSONMap(t, filepath.Join(home, ".gemini", "settings.json"))
		require.Equal(t, map[string]any{"httpUrl": "http://127.0.0.1:43210/mcp"}, geminiCfg["mcpServers"].(map[string]any)["fibe"])

		t.Setenv("AGENT_PROVIDER", "cursor")
		WriteMcpConfig()
		cursorCfg := readJSONMap(t, filepath.Join(home, ".cursor", "mcp.json"))
		require.Equal(t, map[string]any{"url": "http://127.0.0.1:43210/mcp"}, cursorCfg["mcpServers"].(map[string]any)["fibe"])

		// Clearing override reverts to stdio
		SetManagedFibeMcpOverride(nil)
		t.Setenv("AGENT_PROVIDER", "gemini")
		WriteMcpConfig()
		geminiCfg = readJSONMap(t, filepath.Join(home, ".gemini", "settings.json"))
		require.Equal(t, "fibe", geminiCfg["mcpServers"].(map[string]any)["fibe"].(map[string]any)["command"])
	})

	t.Run("does not mutate caller extraServers args slice", func(t *testing.T) {
		home := setupMcpTestEnv(t)
		t.Setenv("AGENT_PROVIDER", "claude-code")
		t.Setenv("DATA_DIR", filepath.Join(home, "data"))
		t.Setenv("MCP_CONFIG_JSON", `{"mcpServers":{}}`)

		extra := map[string]McpServerEntry{
			"bin": {Command: "playwright-mcp", Args: []string{"--headless"}},
		}
		WriteMcpConfig(extra)
		require.Equal(t, []string{"--headless"}, extra["bin"].Args)
	})
}

func TestPiConfigHelpers(t *testing.T) {
	require.Equal(t, "$!echo $$HOME", PiLiteral("!echo $HOME"))
	require.Equal(t, "$$!foo", PiLiteral("$!foo"))

	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.json")
	cfg, err := ReadPiConfig(missing)
	require.NoError(t, err)
	require.Empty(t, cfg)

	bad := filepath.Join(dir, "bad.json")
	require.NoError(t, os.WriteFile(bad, []byte("not-json"), 0o600))
	_, err = ReadPiConfig(bad)
	require.EqualError(t, err, "Invalid Pi configuration")

	arr := filepath.Join(dir, "arr.json")
	require.NoError(t, os.WriteFile(arr, []byte("[1,2]"), 0o600))
	_, err = ReadPiConfig(arr)
	require.EqualError(t, err, "Invalid Pi configuration")

	out := filepath.Join(dir, "sub", "auth.json")
	require.NoError(t, WritePiFile(out, `{"ok":true}`))
	got, err := ReadPiConfig(out)
	require.NoError(t, err)
	require.Equal(t, true, got["ok"])
	info, err := os.Stat(out)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

func TestPresetProviderContract(t *testing.T) {
	contractPath := filepath.Join("..", "..", "contracts", "presets", "provider-mcp-v1.json")
	raw, err := os.ReadFile(contractPath)
	require.NoError(t, err)

	var fixture struct {
		Format    int `json:"format"`
		Providers map[string]struct {
			AgentProvider     string            `json:"agentProvider"`
			DefaultModel      string            `json:"defaultModel"`
			PostInitScript    string            `json:"postInitScript"`
			McpConfig         json.RawMessage   `json:"mcpConfig"`
			PresetEnvironment map[string]string `json:"presetEnvironment"`
		} `json:"providers"`
	}
	require.NoError(t, json.Unmarshal(raw, &fixture))
	require.Equal(t, 1, fixture.Format)
	require.NotEmpty(t, fixture.Providers)

	for provider, row := range fixture.Providers {
		t.Run("actual "+provider+" writer accepts Rails-generated preset transport", func(t *testing.T) {
			setupMcpTestEnv(t)
			dir := t.TempDir()
			t.Setenv("AGENT_PROVIDER", provider)
			t.Setenv("SESSION_DIR", filepath.Join(dir, "session"))
			t.Setenv("DATA_DIR", dir)
			t.Setenv("FIBE_AGENT_ID", "fixture")
			t.Setenv("FIBE_PRESET_INPUT_TOKEN", row.PresetEnvironment["FIBE_PRESET_INPUT_TOKEN"])
			t.Setenv("MCP_CONFIG_JSON", string(row.McpConfig))

			WriteMcpConfig()

			switch provider {
			case "openai-codex":
				b, err := os.ReadFile(filepath.Join(dir, "session", "config.toml"))
				require.NoError(t, err)
				text := string(b)
				require.Contains(t, text, `bearer_token_env_var = "FIBE_PRESET_INPUT_TOKEN"`)
				require.Contains(t, text, `http_headers = { "User-Agent" = "Fixture preset" }`)
				parts := strings.Split(text, `[mcp_servers."remote_fixture"]`)
				require.Len(t, parts, 2)
				require.NotContains(t, parts[1], "preset-fixture-token")

				var decoded map[string]any
				_, err = toml.Decode(text, &decoded)
				require.NoError(t, err)

			case "opencode":
				var parsed map[string]any
				require.NoError(t, json.Unmarshal([]byte(os.Getenv("OPENCODE_CONFIG_CONTENT")), &parsed))
				servers := parsed["mcp"].(map[string]any)
				remoteHeaders := servers["remote_fixture"].(map[string]any)["headers"].(map[string]any)
				require.Equal(t, "Bearer preset-fixture-token", remoteHeaders["Authorization"])
				require.Equal(t, "Fixture preset", remoteHeaders["User-Agent"])
				localEnv := servers["local_fixture"].(map[string]any)["environment"].(map[string]any)
				require.Equal(t, "preset-fixture-token", localEnv["TOKEN"])

			default:
				var filename string
				switch provider {
				case "antigravity":
					filename = filepath.Join(dir, "session", "config", "mcp_config.json")
				case "cursor":
					filename = filepath.Join(dir, "fixture", "cursor_workspace", ".cursor", "mcp.json")
				default:
					filename = filepath.Join(dir, "session", "settings.json")
				}
				cfg := readJSONMap(t, filename)
				servers := cfg["mcpServers"].(map[string]any)
				localEnv := servers["local_fixture"].(map[string]any)["env"].(map[string]any)
				require.Equal(t, "preset-fixture-token", localEnv["TOKEN"])
				if provider == "antigravity" {
					require.Equal(t, "Bearer preset-fixture-token", servers["remote_fixture"].(map[string]any)["authHeader"])
				} else {
					args := servers["remote_fixture"].(map[string]any)["args"].([]any)
					require.Contains(t, args, "Authorization:Bearer preset-fixture-token")
					require.Contains(t, args, "User-Agent:Fixture preset")
				}
			}
		})
	}
}

func TestOnlyLocalToolsReceiveOperatorResponseDeadline(t *testing.T) {
	for _, tc := range []struct {
		setting      string
		milliseconds int
		seconds      int64
	}{
		{"", 310000, 310},
		{"-1", 310000, 310},
		{"600001", 610001, 611},
	} {
		t.Run(tc.setting, func(t *testing.T) {
			setupMcpTestEnv(t)
			t.Setenv("ASK_USER_TIMEOUT_MS", tc.setting)
			t.Setenv("OPENCODE_CONFIG_CONTENT", "")
			entry := McpServerEntry{Command: "agent"}
			require.NoError(t, writeOpencodeMcpConfig(map[string]McpServerEntry{
				"fibe-local": entry,
				"external":   entry,
			}, false))
			var cfg map[string]any
			require.NoError(t, json.Unmarshal([]byte(os.Getenv("OPENCODE_CONFIG_CONTENT")), &cfg))
			open := cfg["mcp"].(map[string]any)
			require.Equal(t, float64(tc.milliseconds), open["fibe-local"].(map[string]any)["timeout"])
			require.NotContains(t, open["external"], "timeout")
			var tomlCfg map[string]any
			_, err := toml.Decode(toTomlBlock("fibe-local", entry)+"\n"+toTomlBlock("external", entry), &tomlCfg)
			require.NoError(t, err)
			codex := tomlCfg["mcp_servers"].(map[string]any)
			require.Equal(t, tc.seconds, codex["fibe-local"].(map[string]any)["tool_timeout_sec"])
			require.NotContains(t, codex["external"], "tool_timeout_sec")
		})
	}
}

func TestCursorManagedToolsReachOtherChatsWithoutSharingProjectSettings(t *testing.T) {
	home := setupMcpTestEnv(t)
	t.Setenv("FIBE_AGENT_ID", "agent-1")
	t.Setenv("AGENT_PROVIDER", "cursor")
	t.Setenv("DATA_DIR", home)
	t.Setenv("SESSION_DIR", filepath.Join(home, "other"))
	t.Setenv("CURSOR_CONFIG_HOME", filepath.Join(home, "cursor"))
	project := filepath.Join(home, "agent-1", "cursor_workspace", ".cursor", "mcp.json")
	shared := filepath.Join(home, "cursor", "mcp.json")
	require.NoError(t, writePrivateConfig(project, `{"mcpServers":{"project-only":{"command":"project"}}}`))
	require.NoError(t, writePrivateConfig(shared, `{"mcpServers":{"home-only":{"command":"home"},"github":{"command":"retired"}}}`))
	t.Setenv("MCP_CONFIG_JSON", `{"mcpServers":{"fibe":{"command":"fibe"}}}`)
	WriteMcpConfig()
	for _, filename := range []string{shared, project} {
		servers := readJSONMap(t, filename)["mcpServers"]
		require.Contains(t, servers, "fibe")
		require.NotContains(t, servers, "github")
		info, err := os.Stat(filename)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0600), info.Mode().Perm())
	}
	require.NotContains(t, readJSONMap(t, shared)["mcpServers"], "project-only")
	require.Contains(t, readJSONMap(t, shared)["mcpServers"], "home-only")
	require.NotContains(t, readJSONMap(t, project)["mcpServers"], "home-only")
	require.NoFileExists(t, filepath.Join(home, "other", "mcp.json"))
}
