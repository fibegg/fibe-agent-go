package registry

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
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

func TestClearSessionForgetsTheSessionOfEveryProvider(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("DATA_DIR", tmp)
	t.Setenv("OPENCODE_AGENT_TRANSPORT", "")
	cfg, err := config.NewConfigService()
	require.NoError(t, err)

	markers := map[string]string{
		"gemini":       ".gemini_session",
		"antigravity":  ".antigravity_session",
		"claude-code":  ".claude_session",
		"cursor":       filepath.Join("cursor_workspace", ".cursor_session"),
		"openai-codex": ".codex_session",
		"opencode":     ".opencode_session",
		"pi":           ".pi-session.jsonl",
	}
	for name, marker := range markers {
		t.Run(name, func(t *testing.T) {
			t.Setenv("AGENT_PROVIDER", name)
			dataDir := t.TempDir()
			reg := New(cfg, func(convID string) provider.ConversationDataDirProvider {
				return provider.StaticDataDirProvider{
					DataDir:        filepath.Join(dataDir, convID),
					DefaultDataDir: filepath.Join(dataDir, "default"),
					ConversationID: convID,
				}
			})
			defer reg.Shutdown()
			strategy, err := reg.GetStrategy("conv-1")
			require.NoError(t, err)
			strategy.PrepareWorkingDir()

			session := "ses_1"
			if name == "pi" {
				session = fmt.Sprintf(`{"type":"session","id":"ses_1","cwd":%q}`, strategy.GetWorkingDir())
			}
			write := func(convID string) string {
				path := filepath.Join(dataDir, convID, marker)
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, []byte(session), 0o600))
				return path
			}
			own, other := write("conv-1"), write("conv-2")
			require.True(t, strategy.HasNativeSessionSupport())
			steer, ok := strategy.(interface {
				PushPendingSteer(string)
				ConsumePendingMessages() string
			})
			require.True(t, ok)
			steer.PushPendingSteer("from before the reset")

			require.NoError(t, strategy.ClearSession())
			require.Empty(t, steer.ConsumePendingMessages())
			require.False(t, strategy.HasNativeSessionSupport())
			require.NoFileExists(t, own)
			require.FileExists(t, other)
			require.NoError(t, strategy.ClearSession(), "a conversation without a session can be reset too")
		})
	}
}

func TestStopBeforeTheTurnStartsEndsItForEveryProvider(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("DATA_DIR", tmp)
	cfg, err := config.NewConfigService()
	require.NoError(t, err)
	reg := New(cfg, func(convID string) provider.ConversationDataDirProvider {
		return provider.StaticDataDirProvider{
			DataDir:        filepath.Join(tmp, convID),
			DefaultDataDir: filepath.Join(tmp, "default"),
			ConversationID: convID,
		}
	})
	defer reg.Shutdown()

	for _, name := range []string{"mock", "gemini", "antigravity", "claude-code", "cursor", "openai-codex", "opencode", "pi"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("AGENT_PROVIDER", name)
			strategy, err := reg.GetStrategy("conv-1")
			require.NoError(t, err)
			strategy.ResetStreamInterrupted()
			strategy.InterruptAgent()
			err = strategy.ExecutePromptStreaming(context.Background(), "do the work", "", func(string) {}, nil, "", nil)
			require.True(t, provider.IsInterrupted(err), "got %v", err)
		})
	}
}
