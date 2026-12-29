package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func newConfigWithJSON(t *testing.T, payload map[string]any) *ConfigService {
	t.Helper()
	b, err := json.Marshal(payload)
	require.NoError(t, err)
	t.Setenv("FIBE_SETTINGS_JSON", string(b))
	cfg, err := NewConfigService()
	require.NoError(t, err)
	return cfg
}

func TestConfigService(t *testing.T) {
	t.Run("rejects removed env variables at construction", func(t *testing.T) {
		clearManagedEnv(t, allSettingsEnvKeys...)
		withTempCwd(t)

		for _, removed := range removedFibeEnvOrder {
			require.NoError(t, os.Setenv(removed, "legacy-value"))
			_, err := NewConfigService()
			require.Error(t, err)
			require.Equal(t, removed+" was removed; use "+RemovedFibeEnv[removed], err.Error())
			_ = os.Unsetenv(removed)
		}
	})

	t.Run("password, models, and effort getters", func(t *testing.T) {
		clearManagedEnv(t, allSettingsEnvKeys...)
		withTempCwd(t)

		emptyCfg, err := NewConfigService()
		require.NoError(t, err)
		require.Equal(t, "", emptyCfg.GetAgentPassword())
		require.Equal(t, []string{}, emptyCfg.GetModelOptions())
		require.Equal(t, "", emptyCfg.GetDefaultModel())
		require.Equal(t, "auto", emptyCfg.GetDefaultEffort())
		require.Equal(t, 3000, emptyCfg.GetPort())
		require.Equal(t, "claude-code", emptyCfg.GetAgentProvider())

		cfg := newConfigWithJSON(t, map[string]any{
			"agentPassword": "secret",
			"modelOptions":  " a , , b ",
		})
		require.Equal(t, "secret", cfg.GetAgentPassword())
		require.Equal(t, []string{"a", "b"}, cfg.GetModelOptions())
		require.Equal(t, "a", cfg.GetDefaultModel())

		cfg = newConfigWithJSON(t, map[string]any{
			"defaultModel": "pro",
			"modelOptions": "flash,flash-lite",
			"claudeEffort": "high",
		})
		require.Equal(t, "pro", cfg.GetDefaultModel())
		require.Equal(t, "high", cfg.GetDefaultEffort())

		cfg = newConfigWithJSON(t, map[string]any{"claudeEffort": "turbo"})
		require.Equal(t, "auto", cfg.GetDefaultEffort())

		t.Setenv("CLAUDE_EFFORT", "medium")
		cfg = newConfigWithJSON(t, map[string]any{})
		require.Equal(t, "medium", cfg.GetDefaultEffort())

		cfg = newConfigWithJSON(t, map[string]any{"claudeEffort": " AUTO "})
		require.Equal(t, "auto", cfg.GetDefaultEffort())
		cfg = newConfigWithJSON(t, map[string]any{"claudeEffort": "max"})
		require.Equal(t, "max", cfg.GetDefaultEffort())

		t.Setenv("PORT", "4123")
		require.Equal(t, 4123, cfg.GetPort())
	})

	t.Run("data dir, conversation id, sanitization, and playgrounds dir", func(t *testing.T) {
		clearManagedEnv(t, allSettingsEnvKeys...)
		dir := withTempCwd(t)

		cfg, err := NewConfigService()
		require.NoError(t, err)
		require.Equal(t, filepath.Join(dir, "data"), cfg.GetDataDir())
		require.Equal(t, "default", cfg.GetConversationID())
		require.Equal(t, "/opt/fibe", cfg.GetHostRoot())
		require.Equal(t, "", cfg.GetSystemPrompt())
		require.Equal(t, "", cfg.GetPostInitScript())

		cfg = newConfigWithJSON(t, map[string]any{
			"dataDir":        "/custom/data",
			"hostRoot":       "/custom/host",
			"systemPrompt":   "You are a helpful assistant",
			"postInitScript": "echo hello",
		})
		require.Equal(t, "/custom/data", cfg.GetDataDir())
		require.Equal(t, "/custom/host", cfg.GetHostRoot())
		require.Equal(t, "You are a helpful assistant", cfg.GetSystemPrompt())
		require.Equal(t, "echo hello", cfg.GetPostInitScript())

		cfg = newConfigWithJSON(t, map[string]any{"postInitScript": "   "})
		require.Equal(t, "", cfg.GetPostInitScript())

		// FIBE_AGENT_ID precedence and whitespace semantics
		t.Setenv("CONVERSATION_ID", "conv-456")
		require.Equal(t, "conv-456", cfg.GetConversationID())

		t.Setenv("FIBE_AGENT_ID", "  id-with-spaces  ")
		require.Equal(t, "id-with-spaces", cfg.GetConversationID())

		// Blank FIBE_AGENT_ID still stops ?? fallback and resolves to "default"
		t.Setenv("FIBE_AGENT_ID", "   ")
		require.Equal(t, "default", cfg.GetConversationID())

		t.Setenv("FIBE_AGENT_ID", "agent/with..slashes")
		cfg = newConfigWithJSON(t, map[string]any{"dataDir": "/base"})
		require.Equal(t, "/base/agent_with_slashes", cfg.GetConversationDataDir())

		t.Setenv("FIBE_AGENT_ID", "../..")
		require.Equal(t, "/base/default", cfg.GetConversationDataDir())

		t.Setenv("FIBE_AGENT_ID", "abc-123_XYZ")
		require.Equal(t, "/base/abc-123_XYZ", cfg.GetConversationDataDir())

		// Playgrounds dir
		t.Setenv("FIBE_AGENT_ID", "agent-77")
		cfg = newConfigWithJSON(t, map[string]any{"dataDir": "/persistent/data"})
		require.Equal(t, "/persistent/data/agent-77/playground", cfg.GetPlaygroundsDir())

		t.Setenv("PLAYGROUNDS_DIR", "/custom/playground")
		require.Equal(t, "/custom/playground", cfg.GetPlaygroundsDir())

		t.Setenv("PLAYGROUNDS_DIR", "shared/playground")
		require.Equal(t, filepath.Join(dir, "shared", "playground"), cfg.GetPlaygroundsDir())

		t.Setenv("PLAYGROUNDS_DIR", "   ")
		t.Setenv("FIBE_AGENT_ID", "agent/unsafe")
		cfg = newConfigWithJSON(t, map[string]any{"dataDir": "/persistent"})
		require.Equal(t, "/persistent/agent_unsafe/playground", cfg.GetPlaygroundsDir())
	})

	t.Run("FIBE API URL derivation", func(t *testing.T) {
		clearManagedEnv(t, allSettingsEnvKeys...)
		withTempCwd(t)

		cfg, err := NewConfigService()
		require.NoError(t, err)
		require.Equal(t, "", cfg.GetFibeAPIURL())

		cases := [][2]string{
			{"app.fibe.gg", "https://app.fibe.gg"},
			{"fibe.test:3000", "http://fibe.test:3000"},
			{"localhost:3000", "http://localhost:3000"},
			{"app-playwright-web:3001", "http://app-playwright-web:3001"},
			{"192.168.97.42:3001", "http://192.168.97.42:3001"},
			{"http://fibe.test:3000", "http://fibe.test:3000"},
			{"https://app.fibe.gg/", "https://app.fibe.gg"},
		}
		for _, tc := range cases {
			t.Setenv("FIBE_DOMAIN", tc[0])
			require.Equal(t, tc[1], cfg.GetFibeAPIURL(), "domain=%s", tc[0])
		}
	})

	t.Run("sync, hydrate, limits, and metadata getters", func(t *testing.T) {
		clearManagedEnv(t, allSettingsEnvKeys...)
		withTempCwd(t)

		cfg, err := NewConfigService()
		require.NoError(t, err)
		require.False(t, cfg.IsFibeSyncEnabled())
		require.False(t, cfg.IsFibeHydrateEnabled())
		require.True(t, cfg.IsSyscheckEnabled())
		require.Equal(t, 5, cfg.GetWebsocketMaxConnections())
		require.Equal(t, 10*1024*1024, cfg.GetOCRConversionMaxBytes())
		require.Equal(t, 25*1024*1024, cfg.GetOCRConversionMaxOutputBytes())

		cfg = newConfigWithJSON(t, map[string]any{
			"fibeSyncEnabled":             true,
			"syscheckEnabled":             false,
			"websocketMaxConnections":     10,
			"ocrConversionMaxBytes":       1048576,
			"ocrConversionMaxOutputBytes": "4194304",
			"encryptionKey":               "enc-key",
			"sessionDir":                  "/app/data/42/.codex",
			"hostRootDomain":              "host.example.test",
			"cliVersion":                  "v1.2.3",
			"providerArgs":                map[string]any{"sandbox": false},
			"skillToggles":                map[string]any{"example-skill.md": false},
			"mcpConfig":                   map[string]any{"mcpServers": map[string]any{"fibe": map[string]any{"command": "fibe"}}},
		})
		require.True(t, cfg.IsFibeSyncEnabled())
		require.False(t, cfg.IsSyscheckEnabled())
		require.Equal(t, 10, cfg.GetWebsocketMaxConnections())
		require.Equal(t, 1048576, cfg.GetOCRConversionMaxBytes())
		require.Equal(t, 4194304, cfg.GetOCRConversionMaxOutputBytes())
		require.Equal(t, "enc-key", cfg.GetEncryptionKey())
		require.Equal(t, "/app/data/42/.codex", cfg.GetSessionDir())
		require.Equal(t, "host.example.test", cfg.GetHostRootDomain())
		require.Equal(t, "v1.2.3", cfg.GetCliVersion())
		require.Equal(t, map[string]any{"sandbox": false}, cfg.GetProviderArgs())
		require.Equal(t, map[string]any{"example-skill.md": false}, cfg.GetSkillToggles())
		require.NotNil(t, cfg.GetMcpConfig())

		// Individual env overrides win
		t.Setenv("WEBSOCKET_MAX_CONNECTIONS", "12")
		t.Setenv("FIBE_OCR_CONVERSION_MAX_BYTES", "2097152")
		t.Setenv("FIBE_OCR_CONVERSION_MAX_OUTPUT_BYTES", "8388608")
		require.Equal(t, 12, cfg.GetWebsocketMaxConnections())
		require.Equal(t, 2097152, cfg.GetOCRConversionMaxBytes())
		require.Equal(t, 8388608, cfg.GetOCRConversionMaxOutputBytes())

		// Invalid env var falls back to default (NOT settings)
		t.Setenv("WEBSOCKET_MAX_CONNECTIONS", "-1")
		t.Setenv("FIBE_OCR_CONVERSION_MAX_BYTES", "-1")
		require.Equal(t, 5, cfg.GetWebsocketMaxConnections())
		require.Equal(t, 10*1024*1024, cfg.GetOCRConversionMaxBytes())

		// Invalid settings values fall back to default
		_ = os.Unsetenv("WEBSOCKET_MAX_CONNECTIONS")
		_ = os.Unsetenv("FIBE_OCR_CONVERSION_MAX_BYTES")
		_ = os.Unsetenv("FIBE_OCR_CONVERSION_MAX_OUTPUT_BYTES")
		badCfg := newConfigWithJSON(t, map[string]any{
			"websocketMaxConnections":     0,
			"ocrConversionMaxBytes":       0,
			"ocrConversionMaxOutputBytes": "abc",
		})
		require.Equal(t, 5, badCfg.GetWebsocketMaxConnections())
		require.Equal(t, 10*1024*1024, badCfg.GetOCRConversionMaxBytes())
		require.Equal(t, 25*1024*1024, badCfg.GetOCRConversionMaxOutputBytes())
	})
}

func TestFibeOwnerContext(t *testing.T) {
	t.Run("retains exact 64-bit identities and exposes only owner proof headers", func(t *testing.T) {
		ctx, err := ReadFibeOwnerContext(map[string]string{
			"FIBE_OWNER_TYPE":            "Team",
			"FIBE_OWNER_ID":              "9223372036854775806",
			"FIBE_PRINCIPAL_TYPE":        "TeamServicePrincipal",
			"FIBE_PRINCIPAL_ID":          "31",
			"FIBE_AUTHORIZATION_VERSION": "2",
			"FIBE_API_KEY":               "fixture-opaque",
		})
		require.NoError(t, err)
		require.NotNil(t, ctx)
		require.Equal(t, "Team", ctx.OwnerType)
		require.Equal(t, "9223372036854775806", ctx.OwnerID)
		require.Equal(t, "TeamServicePrincipal", ctx.PrincipalType)
		require.Equal(t, "31", ctx.PrincipalID)
		require.Equal(t, 2, ctx.AuthorizationVersion)
		require.Equal(t, map[string]string{
			"X-Fibe-Expected-Owner-Type": "Team",
			"X-Fibe-Expected-Owner-ID":   "9223372036854775806",
		}, FibeOwnerProofHeaders(ctx))
	})

	t.Run("keeps unset metadata compatible and rejects partial or forged fields", func(t *testing.T) {
		ctx, err := ReadFibeOwnerContext(map[string]string{})
		require.NoError(t, err)
		require.Nil(t, ctx)
		require.Equal(t, map[string]string{}, FibeOwnerProofHeaders(nil))

		badEnvs := []struct {
			env map[string]string
			msg string
		}{
			{map[string]string{"FIBE_OWNER_TYPE": "Team"}, "Invalid FIBE owner context"},
			{map[string]string{"FIBE_OWNER_TYPE": "Player", "FIBE_OWNER_ID": "-1"}, "Invalid FIBE owner context"},
			{map[string]string{"FIBE_OWNER_TYPE": "Player", "FIBE_OWNER_ID": "0"}, "Invalid FIBE owner context"},
			{map[string]string{"FIBE_OWNER_TYPE": "Other", "FIBE_OWNER_ID": "4"}, "Invalid FIBE owner context"},
			{map[string]string{"FIBE_OWNER_TYPE": "Team", "FIBE_OWNER_ID": "4", "FIBE_PRINCIPAL_TYPE": "Player"}, "Invalid FIBE principal context"},
			{map[string]string{"FIBE_OWNER_TYPE": "Team", "FIBE_OWNER_ID": "4", "FIBE_AUTHORIZATION_VERSION": "3"}, "Invalid FIBE authorization version"},
		}
		for _, tc := range badEnvs {
			_, err := ReadFibeOwnerContext(tc.env)
			require.EqualError(t, err, tc.msg)
		}
	})

	t.Run("matches shared cross-repository credential metadata fixture when present", func(t *testing.T) {
		fixturePath := filepath.Join("..", "..", "..", "fibe-agent", "apps", "api", "src", "app", "config", "fixtures", "owner-context-metadata-v1.json")
		raw, err := os.ReadFile(fixturePath)
		if err != nil {
			t.Skip("sibling fibe-agent fixture not present")
		}
		sum := sha256.Sum256(raw)
		require.Equal(t, "4aecc6625d01c2566752c3e33819ed91aa286988411d09d5b59433ab9b5a772b", hex.EncodeToString(sum[:]))

		var fixture struct {
			Cases []struct {
				Name       string `json:"name"`
				Credential struct {
					OwnerType            string `json:"owner_type"`
					PrincipalType        string `json:"principal_type"`
					AuthorizationVersion int    `json:"authorization_version"`
				} `json:"credential"`
				ContainerEnv map[string]string `json:"container_env"`
				ProofHeaders map[string]string `json:"proof_headers"`
			} `json:"cases"`
		}
		require.NoError(t, json.Unmarshal(raw, &fixture))
		require.Len(t, fixture.Cases, 4)

		for _, entry := range fixture.Cases {
			ctx, err := ReadFibeOwnerContext(entry.ContainerEnv)
			require.NoError(t, err, entry.Name)
			require.NotNil(t, ctx, entry.Name)
			require.Equal(t, entry.Credential.OwnerType, ctx.OwnerType, entry.Name)
			require.Equal(t, entry.ContainerEnv["FIBE_OWNER_ID"], ctx.OwnerID, entry.Name)
			require.Equal(t, entry.Credential.PrincipalType, ctx.PrincipalType, entry.Name)
			require.Equal(t, entry.ContainerEnv["FIBE_PRINCIPAL_ID"], ctx.PrincipalID, entry.Name)
			require.Equal(t, entry.Credential.AuthorizationVersion, ctx.AuthorizationVersion, entry.Name)
			require.Equal(t, entry.ProofHeaders, FibeOwnerProofHeaders(ctx), entry.Name)
		}
	})
}

func TestProviderArgsPreservesKeyOrder(t *testing.T) {
	t.Run("preserves YAML insertion order in PROVIDER_ARGS", func(t *testing.T) {
		tmp := t.TempDir()
		yamlContent := `providerArgs:
  sandbox: workspace-write
  approval-mode: never
  max-turns: 7
  temperature: 0.2
  dry-run: false
  c: never
  verbose: true
  retries: -3
`
		require.NoError(t, os.WriteFile(filepath.Join(tmp, "fibe.yml"), []byte(yamlContent), 0o600))
		origDir, err := os.Getwd()
		require.NoError(t, err)
		require.NoError(t, os.Chdir(tmp))
		t.Cleanup(func() { _ = os.Chdir(origDir) })

		t.Setenv("PROVIDER_ARGS", "")
		t.Setenv("FIBE_SETTINGS_JSON", "")
		require.NoError(t, ApplyFibeSettings())
		require.Equal(
			t,
			`{"sandbox":"workspace-write","approval-mode":"never","max-turns":7,"temperature":0.2,"dry-run":false,"c":"never","verbose":true,"retries":-3}`,
			os.Getenv("PROVIDER_ARGS"),
		)
	})

	t.Run("preserves FIBE_SETTINGS_JSON insertion order and overrides fibe.yml", func(t *testing.T) {
		tmp := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(tmp, "fibe.yml"), []byte("providerArgs:\n  a: 1\n  b: 2\n"), 0o600))
		origDir, err := os.Getwd()
		require.NoError(t, err)
		require.NoError(t, os.Chdir(tmp))
		t.Cleanup(func() { _ = os.Chdir(origDir) })

		t.Setenv("PROVIDER_ARGS", "")
		t.Setenv("FIBE_SETTINGS_JSON", `{"providerArgs":{"zeta":true,"alpha":"first","mid":-5}}`)
		require.NoError(t, ApplyFibeSettings())
		require.Equal(
			t,
			`{"zeta":true,"alpha":"first","mid":-5}`,
			os.Getenv("PROVIDER_ARGS"),
		)
	})
}

func TestSettingsJSONRequiresOneCompleteValue(t *testing.T) {
	const doc = `{"websocketMaxConnections":9007199254740991}`
	parsed, err := decodeJSONAny([]byte(doc + " \n\t"))
	require.NoError(t, err)
	require.Equal(t, json.Number("9007199254740991"), parsed.(map[string]any)["websocketMaxConnections"])
	for _, suffix := range []string{" {}", " false", " !", " {", "\ntrailing", " /* comment */"} {
		t.Run(suffix, func(t *testing.T) {
			raw := doc + suffix
			_, err := decodeJSONAny([]byte(raw))
			require.Error(t, err)
			t.Setenv("FIBE_SETTINGS_JSON", raw)
			require.Empty(t, readJSONSettings())
			require.Empty(t, jsonRecordFromAny(raw))
		})
	}
}

func TestSettingsNumericBoundariesBeforeAndAfterPromotion(t *testing.T) {
	const limit = 9007199254740991
	for _, value := range []json.Number{"9007199254740991", "9007199254740992", "9223372036854775807"} {
		t.Run(value.String(), func(t *testing.T) {
			clearManagedEnv(t, allSettingsEnvKeys...)
			withTempCwd(t)
			cfg := newConfigWithJSON(t, map[string]any{
				"websocketMaxConnections":     value,
				"ocrConversionMaxBytes":       value,
				"ocrConversionMaxOutputBytes": value,
			})
			limits := func() []int {
				return []int{cfg.GetWebsocketMaxConnections(), cfg.GetOCRConversionMaxBytes(), cfg.GetOCRConversionMaxOutputBytes()}
			}
			want := []int{5, 10 * 1024 * 1024, 25 * 1024 * 1024}
			if value == "9007199254740991" {
				want = []int{limit, limit, limit}
			}
			require.Equal(t, want, limits())
			require.NoError(t, ApplyFibeSettings())
			require.Equal(t, want, limits())
			t.Setenv("WEBSOCKET_MAX_CONNECTIONS", "11")
			t.Setenv("FIBE_OCR_CONVERSION_MAX_BYTES", "12")
			t.Setenv("FIBE_OCR_CONVERSION_MAX_OUTPUT_BYTES", "13")
			require.NoError(t, ApplyFibeSettings())
			require.Equal(t, []int{11, 12, 13}, limits())
		})
	}
}
