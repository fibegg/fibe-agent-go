package browser

import (
	"context"
	"errors"
	"net/http"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func testManager(t *testing.T) *Manager {
	t.Helper()
	o := Options{ID: "10", Host: "1", Data: t.TempDir(), Startup: time.Second * 5, Ticket: time.Minute, Handoff: time.Minute}
	require.NoError(t, os.MkdirAll(o.dir(), 0700))
	m := New(o, nil)
	m.state.Available = true
	m.start = func(context.Context) (*instance, error) { return &instance{web: &http.Transport{}}, nil }
	m.stop = func(*instance) error { return nil }
	t.Cleanup(m.Shutdown)
	return m
}

func phase(t *testing.T, m *Manager, p string) State {
	t.Helper()
	require.Eventually(t, func() bool { return m.State("a").Phase == p }, 2*time.Second, time.Millisecond)
	return m.State("a")
}
func act(t *testing.T, m *Manager, a string) {
	t.Helper()
	require.NoError(t, m.control("a", m.State("a").Revision, a))
}
func agentTurn(t *testing.T, m *Manager) func() {
	t.Helper()
	end := m.BeginTurn("a")
	done, err := m.open("a", m.State("a").Revision, m.turns["a"])
	require.NoError(t, err)
	if done != nil {
		<-done
	}
	phase(t, m, "agent")
	return end
}

func TestBrowserAvailabilityAndBinding(t *testing.T) {
	t.Setenv("FIBE_AGENT_ID", "1")
	t.Setenv("FIBE_HOST_ID", "2")
	t.Setenv("DATA_DIR", "/app/data")
	t.Setenv("AGENT_PASSWORD", "synthetic")
	for _, tc := range []struct {
		name, owner, agentPolicy, deploymentPolicy string
		available                                  bool
	}{
		{"personal by default", "Player", "", "", true},
		{"Team by default", "Team", "", "", true},
		{"owner unspecified", "", "", "", true},
		{"invalid owner", "Unknown", "", "", false},
		{"personal disabled", "Player", "disabled", "", false},
		{"Team disabled", "Team", "disabled", "", false},
		{"deployment disabled", "Team", "", "disabled", false},
		{"explicit personal policy", "Player", "trusted_single_user", "", true},
		{"explicit personal policy excludes Team", "Team", "trusted_single_user", "", false},
		{"deployment overrides Agent", "Player", "trusted_single_user", "disabled", false},
		{"invalid Agent policy", "Player", "typo", "", false},
		{"invalid deployment policy", "Team", "", "typo", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("FIBE_OWNER_TYPE", tc.owner)
			t.Setenv("AGENT_BROWSER_POLICY", tc.agentPolicy)
			t.Setenv("FIBE_BROWSER_POLICY", tc.deploymentPolicy)
			require.Equal(t, tc.available, FromEnvironment("1", "/app/data").enabled())
			require.Equal(t, tc.available, EnabledForProcess())
		})
	}

	t.Setenv("FIBE_BROWSER_POLICY", "")
	t.Setenv("AGENT_BROWSER_POLICY", "")
	t.Setenv("FIBE_OWNER_TYPE", "Player")
	require.False(t, FromEnvironment("../1", "/app/data").enabled())
	require.False(t, FromEnvironment("1", "/tmp").enabled())
	t.Setenv("AGENT_PASSWORD", "")
	require.False(t, EnabledForProcess())
	t.Setenv("FIBE_HOST_ID", "")
	require.False(t, FromEnvironment("1", "/app/data").enabled())
}

func TestColdStartCoalescingAndStopFence(t *testing.T) {
	m := testManager(t)
	called := atomic.Int32{}
	stopped := atomic.Bool{}
	m.start = func(ctx context.Context) (*instance, error) { called.Add(1); <-ctx.Done(); return &instance{}, nil }
	m.stop = func(*instance) error { stopped.Store(true); return nil }
	s := m.State("a")
	require.True(t, s.Available)
	require.Equal(t, "off", s.Phase)
	end := m.BeginTurn("a")
	status, err := m.Call(t.Context(), "a", "browser_status", nil)
	require.NoError(t, err)
	require.Equal(t, s, status)
	end()
	require.Equal(t, s, m.State("a"))
	require.Zero(t, called.Load())
	_, err = m.Call(t.Context(), "a", "browser_open", nil)
	require.ErrorIs(t, err, errInactive)
	first, err := m.open("a", s.Revision, "")
	require.NoError(t, err)
	second, err := m.open("a", s.Revision, "")
	require.NoError(t, err)
	require.True(t, first == second)
	_, err = m.open("b", m.State("b").Revision, "")
	require.ErrorIs(t, err, errBusy)
	require.ErrorIs(t, m.control("a", s.Revision, "stop"), errConflict)
	act(t, m, "stop")
	phase(t, m, "off")
	require.Equal(t, int32(1), called.Load())
	require.True(t, stopped.Load())
}

func TestStopFailureRetryAndEndOfTask(t *testing.T) {
	m := testManager(t)
	calls := 0
	m.stop = func(*instance) error {
		calls++
		if calls == 1 {
			return errors.New("stop failed")
		}
		return nil
	}
	end := agentTurn(t, m)
	act(t, m, "keep")
	end()
	phase(t, m, "ready")
	end = agentTurn(t, m)
	act(t, m, "keep")
	end()
	phase(t, m, "error")
	_, err := m.open("a", m.State("a").Revision, "")
	require.ErrorIs(t, err, errConflict)
	act(t, m, "stop")
	phase(t, m, "off")
	require.Equal(t, 2, calls)
}

func TestHandbackIsExclusiveAndRequiresActiveTurn(t *testing.T) {
	m := testManager(t)
	end := agentTurn(t, m)
	defer end()
	returned := make(chan error, 1)
	go func() {
		_, err := m.Call(t.Context(), "a", "browser_request_takeover", map[string]any{"reason": "Confirm"})
		returned <- err
	}()
	phase(t, m, "waiting")
	require.Empty(t, m.State("b").Reason)
	require.Equal(t, "busy", m.State("b").Phase)
	for _, tool := range []string{"browser_open", "browser_action", "browser_release"} {
		_, err := m.Call(t.Context(), "a", tool, map[string]any{"action": "snapshot"})
		require.Error(t, err)
	}
	act(t, m, "take")
	s := phase(t, m, "human")
	key, err := m.grant("a", s.Revision)
	require.NoError(t, err)
	id := m.admit(key)
	require.NotEmpty(t, id)
	require.Empty(t, m.admit(key))
	m.disconnect(id, m.sessions[id])
	require.Equal(t, "human", m.State("a").Phase)
	act(t, m, "return")
	require.NoError(t, <-returned)
	require.ErrorIs(t, m.control("a", s.Revision, "return"), errConflict)
	require.NoFileExists(t, m.marker())
	act(t, m, "stop")
	phase(t, m, "off")
	_, err = m.Call(t.Context(), "a", "browser_open", nil)
	require.ErrorIs(t, err, errInactive)
}

func TestInterruptedHandoffReopensWithoutAutomaticInput(t *testing.T) {
	m := testManager(t)
	end := agentTurn(t, m)
	act(t, m, "take")
	phase(t, m, "human")
	end()
	m.Shutdown()
	replacement := testManager(t)
	replacement.opts = m.opts
	replacement.restore()
	phase(t, replacement, "interrupted")
	done, err := replacement.open("a", replacement.State("a").Revision, "")
	require.NoError(t, err)
	<-done
	phase(t, replacement, "human")
	act(t, replacement, "return")
	s := phase(t, replacement, "ready")
	require.True(t, s.Resume)
	var ids []string
	replacement.SetResume(func(_ context.Context, conv, id string) error {
		require.Equal(t, "a", conv)
		ids = append(ids, id)
		if len(ids) == 1 {
			return errBusy
		}
		return nil
	})
	require.ErrorIs(t, replacement.resumeTask(t.Context(), "a", s.Revision), errBusy)
	rev := replacement.State("a").Revision
	require.NoError(t, replacement.resumeTask(t.Context(), "a", rev))
	require.ErrorIs(t, replacement.resumeTask(t.Context(), "a", rev), errConflict)
	require.Len(t, ids, 2)
	require.Equal(t, ids[0], ids[1])
	require.NoFileExists(t, replacement.marker())
	replacement.ForgetConversation("a")
	phase(t, replacement, "off")
}

func TestBrowserActionBoundaries(t *testing.T) {
	for _, url := range []string{"file:///app/data", "javascript:alert(1)", "https://user@site", "https://"} {
		_, _, err := browserArgs("browser_open", map[string]any{"url": url})
		require.Error(t, err)
	}
	for _, args := range []map[string]any{{"action": "evaluate"}, {"action": "run_code"}, {"action": "snapshot", "arguments": `{"filename":"example"}`}, {"action": "type", "arguments": "null"}} {
		_, _, err := browserArgs("browser_action", args)
		require.Error(t, err)
	}
	name, args, err := browserArgs("browser_action", map[string]any{"action": "click", "arguments": `{"target":"e3"}`})
	require.NoError(t, err)
	require.Equal(t, "browser_click", name)
	require.Equal(t, "e3", args["target"])
}
