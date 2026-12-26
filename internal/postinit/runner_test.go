package postinit

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
)

func TestReadWritePostInitState(t *testing.T) {
	t.Run("returns nil when state file does not exist", func(t *testing.T) {
		dir := t.TempDir()
		require.Nil(t, ReadPostInitState(dir))
	})

	t.Run("fails closed when file is invalid JSON or invalid state", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, StateFilename), []byte("not json"), 0o600))
		state := ReadPostInitState(dir)
		require.NotNil(t, state)
		require.Equal(t, StateFailed, state.State)
		require.Contains(t, state.Error, "unreadable")

		require.NoError(t, os.WriteFile(filepath.Join(dir, StateFilename), []byte(`{"state":"bogus"}`), 0o600))
		state = ReadPostInitState(dir)
		require.NotNil(t, state)
		require.Equal(t, StateFailed, state.State)
	})

	t.Run("normalizes legacy done state to succeeded", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, StateFilename), []byte(`{"state":"done","output":"ok"}`), 0o600))
		state := ReadPostInitState(dir)
		require.NotNil(t, state)
		require.Equal(t, StateSucceeded, state.State)
		require.Equal(t, "ok", state.Output)
	})

	t.Run("write creates nested directories with mode 0600 and reads back", func(t *testing.T) {
		nested := filepath.Join(t.TempDir(), "a", "b", "c")
		expected := PostInitStateFile{
			State:      StateSucceeded,
			Output:     "ok",
			FinishedAt: "2026-03-18T12:00:00.000Z",
		}
		require.NoError(t, WritePostInitState(nested, expected))
		got := ReadPostInitState(nested)
		require.NotNil(t, got)
		require.Equal(t, expected, *got)

		info, err := os.Stat(filepath.Join(nested, StateFilename))
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	})
}

func TestBuildInitStatusResponse(t *testing.T) {
	require.Equal(t, InitStatusResponse{
		State:           StateSucceeded,
		NoSetupRequired: true,
	}, BuildInitStatusResponse("", "", nil))

	require.Equal(t, InitStatusResponse{
		State: StatePending,
	}, BuildInitStatusResponse("echo hi", "", nil))

	require.Equal(t, InitStatusResponse{
		State: StateRunning,
	}, BuildInitStatusResponse("echo hi", "", &PostInitStateFile{State: StateRunning}))

	require.Equal(t, InitStatusResponse{
		State:      StateSucceeded,
		Output:     "hello",
		FinishedAt: "2026-03-18T12:00:00.000Z",
	}, BuildInitStatusResponse("echo hi", "", &PostInitStateFile{
		State:      StateSucceeded,
		Output:     "hello",
		FinishedAt: "2026-03-18T12:00:00.000Z",
	}))

	require.Equal(t, InitStatusResponse{
		State:           StateSucceeded,
		NoSetupRequired: true,
		SystemPrompt:    "my custom prompt",
	}, BuildInitStatusResponse("", "my custom prompt", nil))

	// Check JSON omits empty fields
	b, err := json.Marshal(BuildInitStatusResponse("echo hi", "", &PostInitStateFile{State: StateRunning}))
	require.NoError(t, err)
	require.JSONEq(t, `{"state":"running"}`, string(b))
}

func TestOutputCaptureUTF8AndSecretBoundaries(t *testing.T) {
	t.Run("handles multi-byte UTF-8 sequences split across chunks", func(t *testing.T) {
		secret := "super-secret-🔑-token"
		cap := NewOutputCapture([]string{secret}, len(secret))
		input := []byte("prefix-😀-" + secret + "-€-suffix")
		// Feed 1 byte at a time to exercise every UTF-8 and secret boundary!
		for i := range input {
			cap.Append(input[i : i+1])
		}
		got := cap.Finish()
		require.True(t, utf8.ValidString(got))
		require.Equal(t, "prefix-😀-[REDACTED]-€-suffix", got)
	})

	t.Run("redacts before truncation at the capture boundary without leaking secret prefix", func(t *testing.T) {
		secret := "fixture-boundary-secret"
		cap := NewOutputCaptureWithLimit([]string{secret}, len(secret), 32)
		cap.Append([]byte(strings.Repeat("x", 26)))
		cap.Append([]byte(secret))
		cap.Append([]byte("trailing"))
		got := cap.Finish()
		require.LessOrEqual(t, utf8.RuneCountInString(got), 32)
		require.NotContains(t, got, "fixture")
		require.True(t, strings.HasPrefix(got, strings.Repeat("x", 26)+"[REDAC"))
	})

	t.Run("handles very large stream without unbounded growth", func(t *testing.T) {
		cap := NewOutputCaptureWithLimit([]string{"secret-xyz"}, 10, 64)
		chunk := []byte(strings.Repeat("a", 4096))
		for i := 0; i < 200; i++ {
			cap.Append(chunk)
		}
		got := cap.Finish()
		require.Equal(t, 64, len(got))
		require.Equal(t, strings.Repeat("a", 64), got)
	})
}

func isolateSecretEnv(t *testing.T) {
	t.Helper()
	saved := make(map[string]string)
	for _, kv := range os.Environ() {
		eq := strings.IndexByte(kv, '=')
		if eq <= 0 {
			continue
		}
		k, v := kv[:eq], kv[eq+1:]
		if strings.HasPrefix(k, "FIBE_PRESET_INPUT_") || secretEnvKeyRe.MatchString(k) {
			saved[k] = v
			_ = os.Unsetenv(k)
		}
	}
	t.Cleanup(func() {
		for k, v := range saved {
			_ = os.Setenv(k, v)
		}
	})
}

func TestPostInitRunnerExecutionAndClaims(t *testing.T) {
	isolateSecretEnv(t)

	t.Run("runs script and records succeeded state with stdout and stderr", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, RunPostInitOnce(dir, "echo hello; echo stderr-msg >&2", dir))
		state := ReadPostInitState(dir)
		require.NotNil(t, state)
		require.Equal(t, StateSucceeded, state.State)
		require.Contains(t, state.Output, "hello")
		require.Contains(t, state.Output, "stderr-msg")
		require.NotEmpty(t, state.FinishedAt)
		require.NotEmpty(t, state.RunID)
		require.Len(t, state.ScriptDigest, 64)
	})

	t.Run("skips run when state already succeeded, failed, or running", func(t *testing.T) {
		for _, initial := range []PostInitStateFile{
			{State: StateSucceeded, FinishedAt: "2026-01-01T00:00:00.000Z"},
			{State: StateFailed, Error: "previous", FinishedAt: "2026-01-01T00:00:00.000Z"},
			{State: StateRunning},
		} {
			dir := t.TempDir()
			require.NoError(t, WritePostInitState(dir, initial))
			require.NoError(t, RunPostInitOnce(dir, "echo should-not-run", dir))
			got := ReadPostInitState(dir)
			require.NotNil(t, got)
			require.Equal(t, initial, *got)
		}
	})

	t.Run("succeeds when the script leaves a service running", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("FIBE_PRESET_INPUT_MARKER", filepath.Join(dir, "alive"))
		script := `(sleep 1.5; echo late; printf alive > "$FIBE_PRESET_INPUT_MARKER") & echo started`
		done, err := StartPostInitOnce(dir, script, dir)
		require.NoError(t, err)
		<-done
		state := ReadPostInitState(dir)
		require.NotNil(t, state)
		require.Equal(t, StateSucceeded, state.State)
		require.Contains(t, state.Output, "started")
		// The service can still write its output after the script has finished.
		require.Eventually(t, func() bool {
			_, err := os.Stat(filepath.Join(dir, "alive"))
			return err == nil
		}, 5*time.Second, 20*time.Millisecond)
	})

	t.Run("records failed state on non-zero exit code and spawn error", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, RunPostInitOnce(dir, "exit 1", dir))
		state := ReadPostInitState(dir)
		require.NotNil(t, state)
		require.Equal(t, StateFailed, state.State)
		require.Contains(t, state.Error, "Exit code 1")
		require.NotEmpty(t, state.FinishedAt)

		dir2 := t.TempDir()
		require.NoError(t, RunPostInitOnce(dir2, "echo test", "/nonexistent-dir-12345-xyz"))
		state2 := ReadPostInitState(dir2)
		require.NotNil(t, state2)
		require.Equal(t, StateFailed, state2.State)
		require.Equal(t, "Setup process could not be started", state2.Error)
	})

	t.Run("signal exit never reports success", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, RunPostInitOnce(dir, "kill -TERM $$", dir))
		state := ReadPostInitState(dir)
		require.NotNil(t, state)
		require.Equal(t, StateFailed, state.State)
		require.Contains(t, state.Error, "signal")
		require.Contains(t, state.Error, "SIGTERM")
	})

	t.Run("timeout remains terminal after late callbacks and kills descendants ignoring TERM", func(t *testing.T) {
		dir := t.TempDir()
		marker := filepath.Join(dir, "late-effect.txt")
		require.NoError(t, RunPostInitOnce(
			dir,
			`trap "" TERM; (sleep 0.25; printf survived > "$FIBE_PRESET_INPUT_MARKER") & wait`,
			dir,
			PostInitOptions{
				TimeoutMs:   40,
				KillGraceMs: 40,
				Env:         map[string]string{"FIBE_PRESET_INPUT_MARKER": marker},
			},
		))
		state := ReadPostInitState(dir)
		require.NotNil(t, state)
		require.Equal(t, StateFailed, state.State)
		require.Contains(t, state.Error, "timed out")

		time.Sleep(300 * time.Millisecond)
		_, err := os.Stat(marker)
		require.True(t, os.IsNotExist(err), "descendant process should have been killed by SIGKILL")
		require.Equal(t, *state, *ReadPostInitState(dir))
	})

	t.Run("two concurrent startup claims launch only one child", func(t *testing.T) {
		dir := t.TempDir()
		done1, err1 := StartPostInitOnce(dir, "sleep 0.05; echo first", dir)
		require.NoError(t, err1)
		done2, err2 := StartPostInitOnce(dir, "echo duplicate", dir)
		require.NoError(t, err2)
		<-done1
		<-done2
		state := ReadPostInitState(dir)
		require.NotNil(t, state)
		require.Contains(t, state.Output, "first")
		require.NotContains(t, state.Output, "duplicate")
	})

	t.Run("failed-only retry records new run synchronously and rejects concurrent retry with ErrPostInitConflict", func(t *testing.T) {
		dir := t.TempDir()
		runner := NewPostInitRunner()
		require.NoError(t, runner.RunOnce(dir, "exit 1", dir))
		previous := runner.ReadState(dir).RunID

		done, err := runner.StartRetryFailed(dir, "sleep 0.05; echo recovered", dir)
		require.NoError(t, err)

		// Synchronous running state visible immediately
		inFlight := runner.GetInitStatusResponse(dir, "sleep 0.05; echo recovered", "prompt")
		require.Equal(t, StateRunning, inFlight.State)
		require.NotEqual(t, previous, inFlight.RunID)
		require.Equal(t, "prompt", inFlight.SystemPrompt)

		// Concurrent retry fails synchronously with PostInitConflict
		_, errConflict := runner.StartRetryFailed(dir, "echo duplicate", dir)
		require.True(t, errors.Is(errConflict, ErrPostInitConflict))
		var conflictTyped *PostInitConflictError
		require.ErrorAs(t, errConflict, &conflictTyped)

		<-done
		final := runner.ReadState(dir)
		require.Equal(t, StateSucceeded, final.State)
		require.NotEqual(t, previous, final.RunID)

		// Retrying after succeeded fails with PostInitConflict
		_, errAfterSuccess := runner.StartRetryFailed(dir, "echo invalid", dir)
		require.True(t, errors.Is(errAfterSuccess, ErrPostInitConflict))
	})

	t.Run("retry runs deployed script with captured inputs, actual digest, and redacts secrets", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, RunPostInitOnce(dir, "exit 1", dir, PostInitOptions{
			Env: map[string]string{"FIBE_PRESET_INPUT_TOKEN": "captured-fixture-token"},
		}))
		originalRunID := ReadPostInitState(dir).RunID

		currentScript := `printf "%s" "$FIBE_PRESET_INPUT_TOKEN"; exit 4`
		require.NoError(t, RetryPostInitFailed(dir, currentScript, dir, PostInitOptions{
			Env: map[string]string{"FIBE_PRESET_INPUT_TOKEN": "captured-fixture-token"},
		}))

		result := ReadPostInitState(dir)
		require.NotNil(t, result)
		require.Equal(t, StateFailed, result.State)
		require.NotEqual(t, originalRunID, result.RunID)
		sum := sha256.Sum256([]byte(currentScript))
		require.Equal(t, hex.EncodeToString(sum[:]), result.ScriptDigest)
		require.Equal(t, "[REDACTED]", result.Output)
	})

	t.Run("boot recovery marks interrupted running/pending as failed and blocks auto-rerun", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, WritePostInitState(dir, PostInitStateFile{
			State:        StateRunning,
			RunID:        "interrupted",
			ScriptDigest: "fixture-digest",
		}))
		recovered := RecoverPostInitOnBoot(dir)
		require.NotNil(t, recovered)
		require.Equal(t, StateFailed, recovered.State)
		require.Contains(t, recovered.Error, "restart")

		require.NoError(t, RunPostInitOnce(dir, "echo forbidden-auto-retry", dir))
		after := ReadPostInitState(dir)
		require.Equal(t, StateFailed, after.State)
		require.Contains(t, after.Error, "restart")
		require.Empty(t, after.Output)
	})

	t.Run("boot recovery leaves active live claim untouched", func(t *testing.T) {
		dir := t.TempDir()
		releaseFile := filepath.Join(dir, "release")
		done, err := StartPostInitOnce(
			dir,
			`while [ ! -f "$FIBE_PRESET_INPUT_RELEASE" ]; do sleep 0.01; done; echo done`,
			dir,
			PostInitOptions{
				TimeoutMs: 5000,
				Env:       map[string]string{"FIBE_PRESET_INPUT_RELEASE": releaseFile},
			},
		)
		require.NoError(t, err)

		// RecoverPostInitOnBoot sees live claim and must NOT kill/fail it
		recovered := RecoverPostInitOnBoot(dir)
		require.NotNil(t, recovered)
		require.Equal(t, StateRunning, recovered.State)

		require.NoError(t, os.WriteFile(releaseFile, []byte("go"), 0o600))
		<-done
		final := ReadPostInitState(dir)
		require.Equal(t, StateSucceeded, final.State)
	})

	t.Run("empty script succeeds without spawning and retains real sha256 digest", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, RunPostInitOnce(dir, "", dir))
		state := ReadPostInitState(dir)
		require.NotNil(t, state)
		require.Equal(t, StateSucceeded, state.State)
		require.True(t, state.NoSetupRequired)
		require.Len(t, state.ScriptDigest, 64)
	})

	t.Run("redacts multiline secret values and secrets spanning 64 KiB boundary", func(t *testing.T) {
		dir := t.TempDir()
		multiline := "fixture \"quoted\" secret\nwith newline"
		require.NoError(t, RunPostInitOnce(dir, `printf "%s" "$FIBE_PRESET_INPUT_VALUE"`, dir, PostInitOptions{
			Env: map[string]string{"FIBE_PRESET_INPUT_VALUE": multiline},
		}))
		require.Equal(t, "[REDACTED]", ReadPostInitState(dir).Output)

		dir2 := t.TempDir()
		boundarySecret := "fixture-boundary-secret"
		require.NoError(t, RunPostInitOnce(
			dir2,
			`head -c 65530 /dev/zero | tr "\0" x; printf "%s" "$FIBE_PRESET_INPUT_VALUE"`,
			dir2,
			PostInitOptions{
				Env: map[string]string{"FIBE_PRESET_INPUT_VALUE": boundarySecret},
			},
		))
		out := ReadPostInitState(dir2).Output
		require.LessOrEqual(t, utf8.RuneCountInString(out), OutputLimit)
		require.NotContains(t, out, "fixture")
	})
}

func TestPostInitMultiProcessAtomicClaimHelper(t *testing.T) {
	if os.Getenv("FIBE_TEST_POSTINIT_HELPER") != "1" {
		return
	}
	dir := os.Getenv("FIBE_TEST_POSTINIT_DIR")
	marker := os.Getenv("FIBE_TEST_POSTINIT_MARKER")
	err := RunPostInitOnce(
		dir,
		`printf claimed >> "$FIBE_PRESET_INPUT_MARKER"; sleep 0.08`,
		dir,
		PostInitOptions{
			Env: map[string]string{"FIBE_PRESET_INPUT_MARKER": marker},
		},
	)
	if err != nil {
		t.Fatalf("helper failed: %v", err)
	}
}

func TestPostInitMultiProcessAtomicClaim(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "claimed.txt")

	exe, err := os.Executable()
	require.NoError(t, err)

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			cmd := exec.Command(exe, "-test.run=^TestPostInitMultiProcessAtomicClaimHelper$")
			cmd.Env = append(os.Environ(),
				"FIBE_TEST_POSTINIT_HELPER=1",
				"FIBE_TEST_POSTINIT_DIR="+dir,
				"FIBE_TEST_POSTINIT_MARKER="+marker,
			)
			errs[idx] = cmd.Run()
		}(i)
	}
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])

	raw, err := os.ReadFile(marker)
	require.NoError(t, err)
	require.Equal(t, "claimed", string(raw))
	require.Equal(t, StateSucceeded, ReadPostInitState(dir).State)
}

func TestPostInitKeepsServerSettingsPrivateAndRedactsConfigLeaves(t *testing.T) {
	isolateSecretEnv(t)
	t.Setenv("FIBE_SETTINGS_JSON", `{"agentPassword":"settings-pass"}`)
	t.Setenv("MCP_CONFIG_JSON", `{"mcpServers":{"remote":{"headers":{"Authorization":"Bearer private-value"}}}}`)
	t.Setenv("OPENCODE_CONFIG_CONTENT", `{"mcp":{"local":{"environment":{"CUSTOM":"config-value"}}}}`)
	t.Setenv("ENCRYPTION_KEY", "storage-key")
	t.Setenv("FIBE_PRESET_INPUT_REPO", "preset-input")
	dir := t.TempDir()
	require.NoError(t, RunPostInitOnce(dir, `
		test -z "$FIBE_SETTINGS_JSON$OPENCODE_CONFIG_CONTENT$ENCRYPTION_KEY" || exit 1
		test -n "$FIBE_PRESET_INPUT_REPO" || exit 2
		test -n "$MCP_CONFIG_JSON" || exit 3
		printf '%s' "$MCP_CONFIG_JSON"
		printf '%s' 'settings-pass private-value config-value storage-key'
		printf '%s' "$FIBE_PRESET_INPUT_REPO" >&2
	`, dir))
	state := ReadPostInitState(dir)
	require.NotNil(t, state)
	require.Equal(t, StateSucceeded, state.State)
	require.Equal(t, 6, strings.Count(state.Output, "[REDACTED]"))
	for _, value := range []string{"settings-pass", "private-value", "config-value", "storage-key", "preset-input"} {
		require.NotContains(t, state.Output, value)
	}
}
