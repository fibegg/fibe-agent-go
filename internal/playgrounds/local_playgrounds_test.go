package playgrounds

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type mockCall struct {
	name string
	args []string
	opts CommandOptions
}

type mockCommandRunner struct {
	mu      sync.Mutex
	calls   []mockCall
	handler func(ctx context.Context, name string, args []string, opts CommandOptions) (CommandResult, error)
}

func (m *mockCommandRunner) Run(ctx context.Context, name string, args []string, opts CommandOptions) (CommandResult, error) {
	m.mu.Lock()
	m.calls = append(m.calls, mockCall{name: name, args: append([]string(nil), args...), opts: opts})
	h := m.handler
	m.mu.Unlock()
	if h != nil {
		return h(ctx, name, args, opts)
	}
	return CommandResult{Stdout: "[]"}, nil
}

func envValue(env []string, key string) string {
	prefix := key + "="
	val := ""
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			val = strings.TrimPrefix(entry, prefix)
		}
	}
	return val
}

func TestLocalPlaygroundsRunnerEnvAndArgs(t *testing.T) {
	mock := &mockCommandRunner{
		handler: func(_ context.Context, _ string, _ []string, _ CommandOptions) (CommandResult, error) {
			return CommandResult{Stdout: `[{"name":"p1"}]`}, nil
		},
	}
	cfg := StaticConfig{
		PlaygroundsDir: "/data/default/playground",
		HostRoot:       "/opt/fibe",
		HostRootDomain: "example.test",
	}
	runner := NewLocalPlaygroundsRunner(cfg, mock)

	out, err := runner.Run(context.Background(), []string{"info", "--view", "names"}, 1500*time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, `[{"name":"p1"}]`, out)
	require.Len(t, mock.calls, 1)
	require.Equal(t, "fibe", mock.calls[0].name)
	require.Equal(t, []string{"--output", "json", "local", "playgrounds", "info", "--view", "names"}, mock.calls[0].args)
	require.Equal(t, filepath.Join("/opt/fibe", "playgrounds"), envValue(mock.calls[0].opts.Env, "HOST_ROOT"))
	require.Equal(t, "example.test", envValue(mock.calls[0].opts.Env, "HOST_ROOT_DOMAIN"))
	require.Equal(t, 1500*time.Millisecond, mock.calls[0].opts.Timeout)
}

func TestIsLocalPlaygroundsUnavailableError(t *testing.T) {
	require.False(t, IsLocalPlaygroundsUnavailableError(nil))
	require.True(t, IsLocalPlaygroundsUnavailableError(exec.ErrNotFound))
	require.True(t, IsLocalPlaygroundsUnavailableError(&CommandError{
		Name:     "fibe",
		ExitCode: 1,
		Stderr:   `{"error":{"code":"LOCAL_PLAYGROUNDS_DIR_MISSING","status":404,"message":"missing"}}`,
	}))
	require.False(t, IsLocalPlaygroundsUnavailableError(&CommandError{
		Name:     "fibe",
		ExitCode: 1,
		Stderr:   `{"error":{"code":"OTHER_ERROR"}}`,
	}))
	require.False(t, IsLocalPlaygroundsUnavailableError(errors.New("boom")))
}
