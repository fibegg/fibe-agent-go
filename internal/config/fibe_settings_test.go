package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fibegg/fibe-agent-go/internal/logger"
	"github.com/stretchr/testify/require"
)

// withTempCwd switches process cwd to a fresh temp directory for the duration of a test.
func withTempCwd(t *testing.T) string {
	t.Helper()
	origCwd, err := os.Getwd()
	require.NoError(t, err)
	dir := t.TempDir()
	require.NoError(t, os.Chdir(dir))
	resolved, err := os.Getwd()
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = os.Chdir(origCwd)
	})
	return resolved
}

// clearManagedEnv clears env vars and restores their original values on cleanup.
func clearManagedEnv(t *testing.T, keys ...string) {
	t.Helper()
	type saved struct {
		val string
		ok  bool
	}
	orig := make(map[string]saved, len(keys))
	for _, k := range keys {
		v, ok := os.LookupEnv(k)
		orig[k] = saved{val: v, ok: ok}
		_ = os.Unsetenv(k)
	}
	t.Cleanup(func() {
		for k, s := range orig {
			if s.ok {
				_ = os.Setenv(k, s.val)
			} else {
				_ = os.Unsetenv(k)
			}
		}
	})
}

var allSettingsEnvKeys = []string{
	"FIBE_SETTINGS_JSON",
	"AGENT_PROVIDER",
	"PI_VERSION",
	"AGENT_PASSWORD",
	"AGENT_AUTH_MODE",
	"MODEL_OPTIONS",
	"DEFAULT_MODEL",
	"CLAUDE_EFFORT",
	"DATA_DIR",
	"SESSION_DIR",
	"SYSTEM_PROMPT",
	"ENCRYPTION_KEY",
	"FIBE_AGENT_ID",
	"CONVERSATION_ID",
	"HOST_ROOT",
	"HOST_ROOT_DOMAIN",
	"HOST_URL_SCHEME",
	"PLAYGROUNDS_DIR",
	"FIBE_API_KEY",
	"FIBE_DOMAIN",
	"FIBE_OWNER_TYPE",
	"FIBE_OWNER_ID",
	"FIBE_PRINCIPAL_TYPE",
	"FIBE_PRINCIPAL_ID",
	"FIBE_AUTHORIZATION_VERSION",
	"POST_INIT_SCRIPT",
	"USER_AVATAR_URL",
	"USER_AVATAR_BASE64",
	"ASSISTANT_AVATAR_URL",
	"ASSISTANT_AVATAR_BASE64",
	"LOCK_CHAT_MODEL",
	"SIMPLICATE",
	"WEBSOCKET_MAX_CONNECTIONS",
	"ASK_USER_TIMEOUT_MS",
	"MCP_CONFIG_JSON",
	"OPENCODE_CONFIG_CONTENT",
	"FIBE_SYNC_ENABLED",
	"FIBE_HYDRATE_ON_INIT",
	"CORS_ORIGINS",
	"FRAME_ANCESTORS",
	"FIBE_OCR_CONVERSION_MAX_BYTES",
	"FIBE_OCR_CONVERSION_MAX_OUTPUT_BYTES",
	"FIBE_CLI_VERSION",
	"PROVIDER_ARGS",
	"SUBAGENT_MODELS",
	"SKILL_TOGGLES",
	"SYSCHECK_ENABLED",
	"AGENT_CREDENTIALS_JSON",
	"AGENT_RUNTIME_FILES_JSON",
	"GEMINI_API_KEY",
	"GOOGLE_GENERATIVE_AI_API_KEY",
	"GOOGLE_API_KEY",
	"CLAUDE_CODE_OAUTH_TOKEN",
	"OPENAI_API_KEY",
	"CURSOR_API_KEY",
	"ANTHROPIC_API_KEY",
	"ANTHROPIC_BASE_URL",
	"ANTHROPIC_AUTH_TOKEN",
	"MARQUEE_ROOT",
	"MARQUEE_ROOT_DOMAIN",
	"FIBE_MARQUEE_ID",
	"FIBE_PLAYSPEC_ID",
	"FIBE_PROP_ID",
	"NODE_ENV",
	"PORT",
}

func TestDefaultSystemPrompt(t *testing.T) {
	prompt := DefaultSystemPrompt()
	require.NotEmpty(t, strings.TrimSpace(prompt))
	require.Contains(t, prompt, "current directory")
	require.Contains(t, strings.ToLower(prompt), "code playground")
}

func TestParseYAML(t *testing.T) {
	t.Run("rejects removed FIBE settings with canonical replacement", func(t *testing.T) {
		_, err := ParseYAML("marqueeRoot: /opt/fibe\n")
		var removedErr *RemovedFibeKeyError
		require.ErrorAs(t, err, &removedErr)
		require.Equal(t, "fibe.yml: marqueeRoot was removed; use hostRoot", err.Error())

		_, err = ParseYAML("marqueeRootDomain: example.test\n")
		require.ErrorAs(t, err, &removedErr)
		require.Equal(t, "fibe.yml: marqueeRootDomain was removed; use hostRootDomain", err.Error())

		got, err := ParseYAML("hostRoot: /opt/fibe\nhostRootDomain: example.test\n")
		require.NoError(t, err)
		require.Equal(t, map[string]any{"hostRoot": "/opt/fibe", "hostRootDomain": "example.test"}, got)
	})

	t.Run("parses scalars, nulls, comments, arrays, and deeply nested objects", func(t *testing.T) {
		got, err := ParseYAML("agentProvider: gemini\ndefaultModel: gemini-2.5-pro\n")
		require.NoError(t, err)
		require.Equal(t, map[string]any{"agentProvider": "gemini", "defaultModel": "gemini-2.5-pro"}, got)

		got, err = ParseYAML("fibeSyncEnabled: true\nlockChatModel: false\nsimplicate: true\n")
		require.NoError(t, err)
		require.Equal(t, map[string]any{"fibeSyncEnabled": true, "lockChatModel": false, "simplicate": true}, got)

		got, err = ParseYAML("askUserTimeoutMs: 300000\nsampleRate: 0.75\n")
		require.NoError(t, err)
		require.Equal(t, map[string]any{"askUserTimeoutMs": 300000, "sampleRate": 0.75}, got)

		got, err = ParseYAML("agentPassword: null\ndefaultModel: ~\n")
		require.NoError(t, err)
		require.Equal(t, map[string]any{"agentPassword": nil, "defaultModel": nil}, got)

		got, err = ParseYAML("# comment\nagentProvider: mock # inline\n")
		require.NoError(t, err)
		require.Equal(t, map[string]any{"agentProvider": "mock"}, got)

		got, err = ParseYAML("modelOptions:\n  - flash-lite\n  - flash\n  - pro\n")
		require.NoError(t, err)
		require.Equal(t, map[string]any{"modelOptions": []any{"flash-lite", "flash", "pro"}}, got)

		got, err = ParseYAML("")
		require.NoError(t, err)
		require.Equal(t, map[string]any{}, got)

		got, err = ParseYAML("   \n  \n")
		require.NoError(t, err)
		require.Equal(t, map[string]any{}, got)

		got, err = ParseYAML("systemPrompt: \"You are a TypeScript expert.\"\n")
		require.NoError(t, err)
		require.Equal(t, map[string]any{"systemPrompt": "You are a TypeScript expert."}, got)

		deepYAML := strings.Join([]string{
			"mcpConfig:",
			"  mcpServers:",
			"    fibe:",
			"      command: fibe",
			"      args:",
			"        - mcp",
			"        - serve",
			"      env:",
			"        FIBE_API_KEY: test-key",
			"        FIBE_DOMAIN: https://app.fibe.gg",
			"    docker:",
			"      command: uvx",
			"      args:",
			"        - mcp-server-docker",
			"agentProvider: gemini",
		}, "\n")
		got, err = ParseYAML(deepYAML)
		require.NoError(t, err)
		require.Equal(t, "gemini", got["agentProvider"])
		mcpCfg := got["mcpConfig"].(map[string]any)
		servers := mcpCfg["mcpServers"].(map[string]any)
		fibe := servers["fibe"].(map[string]any)
		require.Equal(t, "fibe", fibe["command"])
		require.Equal(t, []any{"mcp", "serve"}, fibe["args"])
		env := fibe["env"].(map[string]any)
		require.Equal(t, "test-key", env["FIBE_API_KEY"])
		require.Equal(t, "https://app.fibe.gg", env["FIBE_DOMAIN"])
	})
}

func TestLoadFibeSettings(t *testing.T) {
	t.Run("empty when no sources configured", func(t *testing.T) {
		clearManagedEnv(t, allSettingsEnvKeys...)
		withTempCwd(t)

		raw, err := LoadFibeSettingsRaw()
		require.NoError(t, err)
		require.Empty(t, raw)
	})

	t.Run("rejects obsolete YAML even when JSON supplies replacement", func(t *testing.T) {
		clearManagedEnv(t, allSettingsEnvKeys...)
		dir := withTempCwd(t)

		require.NoError(t, os.WriteFile(filepath.Join(dir, "fibe.yml"), []byte("marqueeRoot: /legacy\n"), 0o644))
		t.Setenv("FIBE_SETTINGS_JSON", `{"hostRoot":"/canonical"}`)

		_, err := LoadFibeSettings()
		require.Error(t, err)
		require.Contains(t, err.Error(), "marqueeRoot was removed; use hostRoot")
	})

	t.Run("rejects obsolete JSON keys and renamed env vars (including empty value)", func(t *testing.T) {
		clearManagedEnv(t, allSettingsEnvKeys...)
		withTempCwd(t)

		t.Setenv("FIBE_SETTINGS_JSON", `{"marqueeRootDomain":"private-value"}`)
		_, err := LoadFibeSettings()
		require.Error(t, err)
		require.Equal(t, "FIBE_SETTINGS_JSON: marqueeRootDomain was removed; use hostRootDomain", err.Error())
		require.NotContains(t, err.Error(), "private-value")

		t.Setenv("FIBE_SETTINGS_JSON", `{}`)
		for _, pair := range [][2]string{
			{"MARQUEE_ROOT", "HOST_ROOT"},
			{"MARQUEE_ROOT_DOMAIN", "HOST_ROOT_DOMAIN"},
			{"FIBE_MARQUEE_ID", "FIBE_HOST_ID"},
			{"FIBE_PLAYSPEC_ID", "FIBE_SPEC_ID"},
			{"FIBE_PROP_ID", "FIBE_REPOSITORY_ID"},
		} {
			require.NoError(t, os.Setenv(pair[0], ""))
			_, err := LoadFibeSettings()
			require.Error(t, err)
			require.Equal(t, pair[0]+" was removed; use "+pair[1], err.Error())
			_ = os.Unsetenv(pair[0])
		}
	})

	t.Run("rejects obsolete credentialEnv in both YAML and JSON sources", func(t *testing.T) {
		clearManagedEnv(t, allSettingsEnvKeys...)
		dir := withTempCwd(t)
		localYml := filepath.Join(dir, "fibe.yml")

		require.NoError(t, os.WriteFile(localYml, []byte("credentialEnv:\n  FIBE_MARQUEE_ID: 21\n"), 0o644))
		_, err := LoadFibeSettings()
		require.Error(t, err)
		require.Equal(t, "credentialEnv: FIBE_MARQUEE_ID was removed; use FIBE_HOST_ID", err.Error())

		require.NoError(t, os.WriteFile(localYml, []byte(""), 0o644))
		t.Setenv("FIBE_SETTINGS_JSON", `{"credentialEnv":{"MARQUEE_ROOT":"/legacy"}}`)
		_, err = LoadFibeSettings()
		require.Error(t, err)
		require.Equal(t, "credentialEnv: MARQUEE_ROOT was removed; use HOST_ROOT", err.Error())
	})

	t.Run("JSON settings win over YAML on conflict", func(t *testing.T) {
		clearManagedEnv(t, allSettingsEnvKeys...)
		dir := withTempCwd(t)

		require.NoError(t, os.WriteFile(filepath.Join(dir, "fibe.yml"), []byte("agentProvider: gemini\naskUserTimeoutMs: 5000\nwebsocketMaxConnections: 6\n"), 0o644))
		t.Setenv("FIBE_SETTINGS_JSON", `{"agentProvider":"mock","websocketMaxConnections":8}`)

		s, err := LoadFibeSettings()
		require.NoError(t, err)
		require.NotNil(t, s.AgentProvider)
		require.Equal(t, "mock", *s.AgentProvider)
		require.Equal(t, 5000, s.AskUserTimeoutMs)
		require.Equal(t, json.Number("8"), s.WebsocketMaxConnections)
	})

	t.Run("handles invalid FIBE_SETTINGS_JSON gracefully", func(t *testing.T) {
		clearManagedEnv(t, allSettingsEnvKeys...)
		withTempCwd(t)

		var stderrBuf bytes.Buffer
		logger.SetWritersForTests(&bytes.Buffer{}, &stderrBuf)
		t.Cleanup(func() { logger.SetWritersForTests(nil, nil) })

		t.Setenv("FIBE_SETTINGS_JSON", "not-valid-json")
		raw, err := LoadFibeSettingsRaw()
		require.NoError(t, err)
		require.Empty(t, raw)
		require.Contains(t, stderrBuf.String(), "Cannot parse FIBE_SETTINGS_JSON")

		stderrBuf.Reset()
		t.Setenv("FIBE_SETTINGS_JSON", "[1,2,3]")
		raw, err = LoadFibeSettingsRaw()
		require.NoError(t, err)
		require.Empty(t, raw)
		require.Contains(t, stderrBuf.String(), "must be a JSON object")
	})
}

func TestApplyFibeSettings(t *testing.T) {
	t.Run("promotes complete fibe.yml settings object to runtime env vars", func(t *testing.T) {
		clearManagedEnv(t, allSettingsEnvKeys...)
		dir := withTempCwd(t)

		yamlContent := strings.Join([]string{
			"agentPassword: pass",
			"agentProvider: gemini",
			"agentAuthMode: api-token",
			"modelOptions:",
			"  - flash-lite",
			"  - flash",
			"defaultModel: flash",
			"claudeEffort: high",
			"dataDir: /app/data",
			"sessionDir: /app/data/42/.gemini",
			"systemPrompt: Use the repo rules.",
			"encryptionKey: enc-key",
			"fibeAgentId: agent-42",
			"conversationId: conversation-42",
			"hostRoot: /opt/fibe",
			"hostRootDomain: example.test",
			"fibeApiKey: fibe-key",
			"fibeOwnerType: Team",
			"fibeOwnerId: \"19\"",
			"fibePrincipalType: TeamServicePrincipal",
			"fibePrincipalId: \"31\"",
			"fibeAuthorizationVersion: \"2\"",
			"fibeSyncEnabled: true",
			"postInitScript: echo ready",
			"corsOrigins: https://app.example.test",
			"frameAncestors: https://frame.example.test",
			"cliVersion: v1.2.3",
			"piVersion: 2.3.4",
			"subagentModels:",
			"  Explore: haiku",
			"providerArgs:",
			"  sandbox: false",
			"  max-tokens: 4096",
			"  temperature: 0.2",
			"  config: value with spaces",
			"  c: never",
			"skillToggles:",
			"  example-skill.md: false",
			"syscheckEnabled: false",
			"agentCredentials:",
			"  auth.json: \"{}\"",
			"agentRuntimeFiles:",
			"  version: 1",
			"  files:",
			"    - path: /app/data/42/.gemini/settings.json",
			"      format: json",
			"      content:",
			"        theme: monokai",
			"credentialEnv:",
			"  GEMINI_API_KEY: gemini-key",
			"mcpConfig:",
			"  mcpServers:",
			"    fibe:",
			"      command: fibe",
			"askUserTimeoutMs: 1234",
			"websocketMaxConnections: 10",
			"ocrConversionMaxBytes: 1048576",
			"ocrConversionMaxOutputBytes: 4194304",
			"userAvatarUrl: https://example.test/user.png",
			"userAvatarBase64: user-base64",
			"assistantAvatarUrl: https://example.test/bot.png",
			"assistantAvatarBase64: assistant-base64",
			"lockChatModel: true",
			"simplicate: true",
		}, "\n") + "\n"
		require.NoError(t, os.WriteFile(filepath.Join(dir, "fibe.yml"), []byte(yamlContent), 0o644))

		require.NoError(t, ApplyFibeSettings())

		require.Equal(t, "pass", os.Getenv("AGENT_PASSWORD"))
		require.Equal(t, "gemini", os.Getenv("AGENT_PROVIDER"))
		require.Equal(t, "api-token", os.Getenv("AGENT_AUTH_MODE"))
		require.Equal(t, "flash-lite,flash", os.Getenv("MODEL_OPTIONS"))
		require.Equal(t, "flash", os.Getenv("DEFAULT_MODEL"))
		require.Equal(t, "high", os.Getenv("CLAUDE_EFFORT"))
		require.Equal(t, "/app/data", os.Getenv("DATA_DIR"))
		require.Equal(t, "/app/data/42/.gemini", os.Getenv("SESSION_DIR"))
		require.Equal(t, "Use the repo rules.", os.Getenv("SYSTEM_PROMPT"))
		require.Equal(t, "enc-key", os.Getenv("ENCRYPTION_KEY"))
		require.Equal(t, "agent-42", os.Getenv("FIBE_AGENT_ID"))
		require.Equal(t, "conversation-42", os.Getenv("CONVERSATION_ID"))
		require.Equal(t, "/opt/fibe", os.Getenv("HOST_ROOT"))
		require.Equal(t, "example.test", os.Getenv("HOST_ROOT_DOMAIN"))
		require.Equal(t, "fibe-key", os.Getenv("FIBE_API_KEY"))
		require.Equal(t, "Team", os.Getenv("FIBE_OWNER_TYPE"))
		require.Equal(t, "19", os.Getenv("FIBE_OWNER_ID"))
		require.Equal(t, "TeamServicePrincipal", os.Getenv("FIBE_PRINCIPAL_TYPE"))
		require.Equal(t, "31", os.Getenv("FIBE_PRINCIPAL_ID"))
		require.Equal(t, "2", os.Getenv("FIBE_AUTHORIZATION_VERSION"))
		require.Equal(t, "true", os.Getenv("FIBE_SYNC_ENABLED"))
		require.Equal(t, "echo ready", os.Getenv("POST_INIT_SCRIPT"))
		require.Equal(t, "https://app.example.test", os.Getenv("CORS_ORIGINS"))
		require.Equal(t, "https://frame.example.test", os.Getenv("FRAME_ANCESTORS"))
		require.Equal(t, "v1.2.3", os.Getenv("FIBE_CLI_VERSION"))
		require.Equal(t, "2.3.4", os.Getenv("PI_VERSION"))
		require.JSONEq(t, `{"Explore":"haiku"}`, os.Getenv("SUBAGENT_MODELS"))
		require.JSONEq(t, `{"sandbox":false,"max-tokens":4096,"temperature":0.2,"config":"value with spaces","c":"never"}`, os.Getenv("PROVIDER_ARGS"))
		require.JSONEq(t, `{"example-skill.md":false}`, os.Getenv("SKILL_TOGGLES"))
		require.Equal(t, "false", os.Getenv("SYSCHECK_ENABLED"))
		require.JSONEq(t, `{"auth.json":"{}"}`, os.Getenv("AGENT_CREDENTIALS_JSON"))
		require.JSONEq(t, `{"version":1,"files":[{"path":"/app/data/42/.gemini/settings.json","format":"json","content":{"theme":"monokai"}}]}`, os.Getenv("AGENT_RUNTIME_FILES_JSON"))
		require.Equal(t, "gemini-key", os.Getenv("GEMINI_API_KEY"))
		require.JSONEq(t, `{"mcpServers":{"fibe":{"command":"fibe"}}}`, os.Getenv("MCP_CONFIG_JSON"))
		require.Equal(t, "1234", os.Getenv("ASK_USER_TIMEOUT_MS"))
		require.Equal(t, "10", os.Getenv("WEBSOCKET_MAX_CONNECTIONS"))
		require.Equal(t, "1048576", os.Getenv("FIBE_OCR_CONVERSION_MAX_BYTES"))
		require.Equal(t, "4194304", os.Getenv("FIBE_OCR_CONVERSION_MAX_OUTPUT_BYTES"))
		require.Equal(t, "https://example.test/user.png", os.Getenv("USER_AVATAR_URL"))
		require.Equal(t, "user-base64", os.Getenv("USER_AVATAR_BASE64"))
		require.Equal(t, "https://example.test/bot.png", os.Getenv("ASSISTANT_AVATAR_URL"))
		require.Equal(t, "assistant-base64", os.Getenv("ASSISTANT_AVATAR_BASE64"))
		require.Equal(t, "true", os.Getenv("LOCK_CHAT_MODEL"))
		require.Equal(t, "true", os.Getenv("SIMPLICATE"))
	})

	t.Run("does not overwrite existing env vars and does not promote YAML null", func(t *testing.T) {
		clearManagedEnv(t, allSettingsEnvKeys...)
		dir := withTempCwd(t)

		t.Setenv("AGENT_PROVIDER", "claude-code")
		t.Setenv("GEMINI_API_KEY", "already-set")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "fibe.yml"), []byte("agentProvider: mock\nsystemPrompt: null\ncredentialEnv:\n  GEMINI_API_KEY: from-yaml\n"), 0o644))

		require.NoError(t, ApplyFibeSettings())
		require.Equal(t, "claude-code", os.Getenv("AGENT_PROVIDER"))
		require.Equal(t, "already-set", os.Getenv("GEMINI_API_KEY"))
		_, hasPrompt := os.LookupEnv("SYSTEM_PROMPT")
		require.False(t, hasPrompt)
	})

	t.Run("logs promoted credentialEnv keys sorted without logging secret values", func(t *testing.T) {
		clearManagedEnv(t, allSettingsEnvKeys...)
		withTempCwd(t)

		var stdoutBuf bytes.Buffer
		logger.SetWritersForTests(&stdoutBuf, &bytes.Buffer{})
		t.Cleanup(func() { logger.SetWritersForTests(nil, nil) })

		t.Setenv("FIBE_SETTINGS_JSON", `{"credentialEnv":{"GEMINI_API_KEY":"AIza-test","GOOGLE_API_KEY":"AIza-test","ANTHROPIC_API_KEY":"sk-ant-test"}}`)
		require.NoError(t, ApplyFibeSettings())

		require.Equal(t, "AIza-test", os.Getenv("GEMINI_API_KEY"))
		require.Equal(t, "AIza-test", os.Getenv("GOOGLE_API_KEY"))
		require.Equal(t, "sk-ant-test", os.Getenv("ANTHROPIC_API_KEY"))
		require.Contains(t, stdoutBuf.String(), "ANTHROPIC_API_KEY, GEMINI_API_KEY, GOOGLE_API_KEY")
		require.NotContains(t, stdoutBuf.String(), "AIza-test")
		require.NotContains(t, stdoutBuf.String(), "sk-ant-test")
	})

	t.Run("Json string fields take precedence over object forms", func(t *testing.T) {
		clearManagedEnv(t, allSettingsEnvKeys...)
		withTempCwd(t)

		t.Setenv("FIBE_SETTINGS_JSON", `{
			"mcpConfigJson": "{\"mcpServers\":{\"fibe\":{\"from\":\"string\"}}}",
			"mcpConfig": {"mcpServers": {"fibe": {"from": "object"}}},
			"agentCredentialsJson": "{\"token.txt\":\"from-string\"}",
			"agentCredentials": {"token.txt": "from-object"},
			"agentRuntimeFilesJson": "{\"version\":1,\"files\":[]}",
			"agentRuntimeFiles": {"version":2,"files":[]}
		}`)
		require.NoError(t, ApplyFibeSettings())
		require.Equal(t, `{"mcpServers":{"fibe":{"from":"string"}}}`, os.Getenv("MCP_CONFIG_JSON"))
		require.Equal(t, `{"token.txt":"from-string"}`, os.Getenv("AGENT_CREDENTIALS_JSON"))
		require.Equal(t, `{"version":1,"files":[]}`, os.Getenv("AGENT_RUNTIME_FILES_JSON"))
	})

	t.Run("deep-merges opencodeConfig into OPENCODE_CONFIG_CONTENT with existing env winning leaf conflicts", func(t *testing.T) {
		clearManagedEnv(t, allSettingsEnvKeys...)
		withTempCwd(t)

		t.Setenv("OPENCODE_CONFIG_CONTENT", `{"permission":"allow","provider":{"anthropic":{"options":{"timeout":5000}}}}`)
		t.Setenv("FIBE_SETTINGS_JSON", `{
			"opencodeConfig": {
				"permission": "deny",
				"provider": {
					"anthropic": {
						"options": {
							"baseURL": "https://anthropic.example.test/v1",
							"timeout": 1000
						}
					}
				}
			}
		}`)

		require.NoError(t, ApplyFibeSettings())

		var got map[string]any
		require.NoError(t, json.Unmarshal([]byte(os.Getenv("OPENCODE_CONFIG_CONTENT")), &got))
		require.Equal(t, "allow", got["permission"])
		opts := got["provider"].(map[string]any)["anthropic"].(map[string]any)["options"].(map[string]any)
		require.Equal(t, "https://anthropic.example.test/v1", opts["baseURL"])
		require.Equal(t, float64(5000), opts["timeout"])
	})
}

func TestLoadDevEnv(t *testing.T) {
	t.Run("does nothing in production", func(t *testing.T) {
		clearManagedEnv(t, "NODE_ENV", "TEST_DEV_ENV_A")
		dir := withTempCwd(t)
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".env"), []byte("TEST_DEV_ENV_A=from-file\n"), 0o644))
		t.Setenv("NODE_ENV", "production")

		LoadDevEnv()
		_, exists := os.LookupEnv("TEST_DEV_ENV_A")
		require.False(t, exists)
	})

	t.Run("loads unset env vars from cwd .env and preserves existing vars", func(t *testing.T) {
		clearManagedEnv(t, "NODE_ENV", "TEST_DEV_ENV_A", "TEST_DEV_ENV_B", "TEST_DEV_ENV_C", "TEST_DEV_ENV_D")
		dir := withTempCwd(t)
		t.Setenv("NODE_ENV", "development")
		t.Setenv("TEST_DEV_ENV_B", "already-set")

		envContent := strings.Join([]string{
			"# leading comment",
			"TEST_DEV_ENV_A=hello # inline comment",
			"export TEST_DEV_ENV_B=from-file",
			`TEST_DEV_ENV_C="line1\nline2"`,
			`TEST_DEV_ENV_D='literal $VAR # not comment'`,
		}, "\n") + "\n"
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".env"), []byte(envContent), 0o644))

		LoadDevEnv()
		require.Equal(t, "hello", os.Getenv("TEST_DEV_ENV_A"))
		require.Equal(t, "already-set", os.Getenv("TEST_DEV_ENV_B"))
		require.Equal(t, "line1\nline2", os.Getenv("TEST_DEV_ENV_C"))
		require.Equal(t, "literal $VAR # not comment", os.Getenv("TEST_DEV_ENV_D"))
	})
}

func TestLoadFibeEnvAndShareLocalMcpEnvironment(t *testing.T) {
	t.Run("exports PLAYGROUNDS_DIR and passes local paths into fibe mcp serve only", func(t *testing.T) {
		clearManagedEnv(t, allSettingsEnvKeys...)
		dir := withTempCwd(t)

		t.Setenv("FIBE_SETTINGS_JSON", `{
			"dataDir": "runtime-data",
			"fibeAgentId": "agent-77",
			"hostRoot": "/custom-host",
			"mcpConfig": {
				"mcpServers": {
					"fibe": {
						"command": "fibe",
						"args": ["mcp", "serve"],
						"env": {"FIBE_API_KEY": "synthetic-fibe"}
					},
					"docs": {
						"command": "docs-mcp",
						"env": {"TOKEN": "synthetic-docs"}
					}
				}
			}
		}`)
		t.Setenv("HOST_ROOT_DOMAIN", "fixture.test")
		t.Setenv("HOST_URL_SCHEME", "http")

		require.NoError(t, LoadFibeEnv())

		expectedPlayground := filepath.Join(dir, "runtime-data", "agent-77", "playground")
		require.Equal(t, expectedPlayground, os.Getenv("PLAYGROUNDS_DIR"))

		var parsed map[string]any
		require.NoError(t, json.Unmarshal([]byte(os.Getenv("MCP_CONFIG_JSON")), &parsed))
		servers := parsed["mcpServers"].(map[string]any)
		fibeEnv := servers["fibe"].(map[string]any)["env"].(map[string]any)
		require.Equal(t, map[string]any{
			"FIBE_API_KEY":     "synthetic-fibe",
			"PLAYGROUNDS_DIR":  expectedPlayground,
			"HOST_ROOT":        "/custom-host",
			"HOST_ROOT_DOMAIN": "fixture.test",
			"HOST_URL_SCHEME":  "http",
		}, fibeEnv)
		require.Equal(t, map[string]any{
			"command": "docs-mcp",
			"env":     map[string]any{"TOKEN": "synthetic-docs"},
		}, servers["docs"])

		// Idempotent second call
		first := os.Getenv("MCP_CONFIG_JSON")
		require.NoError(t, LoadFibeEnv())
		require.Equal(t, first, os.Getenv("MCP_CONFIG_JSON"))
	})

	t.Run("preserves explicit MCP path overrides and supports flat manifests", func(t *testing.T) {
		clearManagedEnv(t, allSettingsEnvKeys...)
		dir := withTempCwd(t)

		t.Setenv("FIBE_SETTINGS_JSON", `{"dataDir":"runtime-data","fibeAgentId":"agent-77"}`)
		t.Setenv("MCP_CONFIG_JSON", `{"fibe":{"command":"/usr/local/bin/fibe","args":["mcp","serve"],"env":{"PLAYGROUNDS_DIR":"/explicit/mcp","HOST_ROOT":"/explicit/host"}}}`)
		t.Setenv("PLAYGROUNDS_DIR", "existing-linked-playground")

		require.NoError(t, LoadFibeEnv())
		require.Equal(t, filepath.Join(dir, "existing-linked-playground"), os.Getenv("PLAYGROUNDS_DIR"))

		var parsed map[string]any
		require.NoError(t, json.Unmarshal([]byte(os.Getenv("MCP_CONFIG_JSON")), &parsed))
		fibeEnv := parsed["fibe"].(map[string]any)["env"].(map[string]any)
		require.Equal(t, map[string]any{
			"PLAYGROUNDS_DIR": "/explicit/mcp",
			"HOST_ROOT":       "/explicit/host",
		}, fibeEnv)
	})

	t.Run("leaves malformed MCP_CONFIG_JSON untouched", func(t *testing.T) {
		clearManagedEnv(t, allSettingsEnvKeys...)
		withTempCwd(t)

		t.Setenv("MCP_CONFIG_JSON", "invalid-json")
		require.NoError(t, LoadFibeEnv())
		require.Equal(t, "invalid-json", os.Getenv("MCP_CONFIG_JSON"))
	})
}

func TestLoadFileBrowserSettings(t *testing.T) {
	t.Run("returns defaults when missing", func(t *testing.T) {
		dir := t.TempDir()
		s := LoadFileBrowserSettings(dir)
		require.True(t, s.IgnoredNames["node_modules"])
		require.True(t, s.IgnoredNames[".git"])
		require.True(t, s.VisibleHidden[".claude"])
		require.True(t, s.VisibleHidden[".opencode"])
		require.False(t, s.ShowHidden)
	})

	t.Run("returns defaults on invalid JSON without throwing", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".fibe"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".fibe", "settings.json"), []byte("invalid json"), 0o644))

		s := LoadFileBrowserSettings(dir)
		require.True(t, s.IgnoredNames["node_modules"])
		require.False(t, s.ShowHidden)
	})

	t.Run("merges excludes, visibleHidden, and showHidden", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".fibe"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".fibe", "settings.json"), []byte(`{
			"fileBrowser": {
				"exclude": ["my_secret"],
				"visibleHidden": [".vscode"],
				"showHidden": true
			}
		}`), 0o644))

		s := LoadFileBrowserSettings(dir)
		require.True(t, s.IgnoredNames["node_modules"])
		require.True(t, s.IgnoredNames[".git"])
		require.True(t, s.IgnoredNames["my_secret"])
		require.True(t, s.VisibleHidden[".claude"])
		require.True(t, s.VisibleHidden[".opencode"])
		require.True(t, s.VisibleHidden[".vscode"])
		require.True(t, s.ShowHidden)
	})

	t.Run("custom reader errors other than ENOENT fall back to defaults", func(t *testing.T) {
		s := LoadFileBrowserSettings("/ignored", func(string) (string, error) {
			return "", errors.New("boom")
		})
		require.True(t, s.IgnoredNames[".git"])
		require.False(t, s.ShowHidden)
	})
}

func TestCORSAndFrameAncestors(t *testing.T) {
	allowAll, origins := GetCORSOrigin(map[string]string{})
	require.True(t, allowAll)
	require.Nil(t, origins)

	allowAll, _ = GetCORSOrigin(map[string]string{"CORS_ORIGINS": "   "})
	require.True(t, allowAll)

	allowAll, _ = GetCORSOrigin(map[string]string{"CORS_ORIGINS": "*"})
	require.True(t, allowAll)

	allowAll, origins = GetCORSOrigin(map[string]string{"CORS_ORIGINS": "https://a.com, https://b.com"})
	require.False(t, allowAll)
	require.Equal(t, []string{"https://a.com", "https://b.com"}, origins)

	allowAll, origins = GetCORSOrigin(map[string]string{"CORS_ORIGINS": ", ,"})
	require.False(t, allowAll)
	require.Equal(t, DefaultCORSOrigins, origins)

	require.Equal(t, []string{"*"}, GetFrameAncestors(map[string]string{}))
	require.Equal(t, []string{"*"}, GetFrameAncestors(map[string]string{"FRAME_ANCESTORS": "   "}))
	require.Equal(t, []string{"*"}, GetFrameAncestors(map[string]string{"FRAME_ANCESTORS": ", ,"}))
	require.Equal(t, []string{"https://parent.com", "https://other.com"}, GetFrameAncestors(map[string]string{"FRAME_ANCESTORS": "https://parent.com, https://other.com"}))
}
