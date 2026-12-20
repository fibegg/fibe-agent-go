package registry

import (
	"testing"

	"github.com/fibegg/fibe-agent-go/internal/config"
	"github.com/fibegg/fibe-agent-go/internal/provider"
	"github.com/stretchr/testify/require"
)

func TestRegistryResolvesAllProviders(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("DATA_DIR", tmp)
	cfg, err := config.NewConfigService()
	require.NoError(t, err)
	reg := New(cfg, func(convID string) provider.ConversationDataDirProvider {
		return provider.StaticDataDirProvider{
			DataDir:        tmp + "/" + convID,
			DefaultDataDir: tmp + "/default",
			ConversationID: convID,
		}
	})
	defer reg.Shutdown()

	for _, name := range []string{
		"mock", "gemini", "antigravity", "claude-code", "claude_code",
		"cursor", "openai", "openai-codex", "openai_codex",
		"opencode", "opencodex", "pi",
	} {
		t.Setenv("AGENT_PROVIDER", name)
		st, err := reg.GetStrategy("conv-1")
		require.NoError(t, err, "provider %s", name)
		require.NotNil(t, st)
	}

	t.Setenv("AGENT_PROVIDER", "bogus-provider")
	_, err = reg.GetStrategy("default")
	require.Error(t, err)
	require.Contains(t, err.Error(), "Unknown AGENT_PROVIDER: 'bogus-provider'")

	fork, compact := ProviderSupportsSessionActions("mock")
	require.True(t, fork)
	require.True(t, compact)

	fork, compact = ProviderSupportsSessionActions("gemini")
	require.False(t, fork)
	require.False(t, compact)
}
