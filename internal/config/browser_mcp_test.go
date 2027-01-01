package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestManagedBrowserProviderManifests(t *testing.T) {
	for _, tc := range [][2]string{{"gemini", "settings.json"}, {"antigravity", "config/mcp_config.json"}, {"claude-code", "settings.json"}, {"openai-codex", "config.toml"}, {"cursor", "mcp.json"}, {"opencode", ""}, {"pi", "mcp.json"}} {
		t.Run(tc[0], func(t *testing.T) {
			home := setupMcpTestEnv(t)
			t.Setenv("SESSION_DIR", home)
			t.Setenv("DATA_DIR", home)
			t.Setenv("AGENT_PROVIDER", tc[0])
			t.Setenv("MCP_CONFIG_JSON", `{"mcpServers":{"playwright":{"command":"npx","args":["-y","@playwright/mcp@latest"]},"custom":{"command":"custom-example"}}}`)
			read := func() string {
				if tc[1] == "" {
					return os.Getenv("OPENCODE_CONFIG_CONTENT")
				}
				data, err := os.ReadFile(filepath.Join(home, tc[1]))
				require.NoError(t, err)
				return string(data)
			}
			WriteMcpConfig()
			require.Contains(t, read(), "@playwright/mcp")
			extra := map[string]McpServerEntry{"fibe-local": {Command: "/test/agent", Env: map[string]string{"FIBE_MANAGED_BROWSER": "1", "FIBE_LOCAL_MCP_SERVER": "1"}}}
			WriteMcpConfig(extra)
			out := read()
			require.Contains(t, out, "FIBE_MANAGED_BROWSER")
			require.Contains(t, out, "custom-example")
			require.NotContains(t, out, "@playwright/mcp")
			t.Setenv("MCP_CONFIG_JSON", `{"mcpServers":{"playwright":{"command":"custom-playwright"}}}`)
			WriteMcpConfig(extra)
			require.Contains(t, read(), "custom-playwright")
		})
	}
}
