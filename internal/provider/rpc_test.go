package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Restart the actual stdio protocol without running a provider CLI.
func TestRPCChild(t *testing.T) {
	if os.Getenv("FIBE_RPC_TEST_CHILD") != "yes" {
		return
	}
	in, out := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)
	var writes []string
	for {
		var m JSONLineRPCMessage
		if in.Decode(&m) != nil {
			os.Exit(0)
		}
		switch m.Method {
		case "diagnostic":
			fmt.Fprintln(os.Stderr, "first child diagnostic")
			os.Exit(3)
		case "quiet":
			os.Exit(4)
		case "prompt":
			_ = out.Encode(JSONLineRPCMessage{ID: 27, Method: "input"})
		case "writes":
			value, _ := json.Marshal(writes)
			_ = out.Encode(JSONLineRPCMessage{ID: m.ID, Result: value})
		case "oversized":
			fmt.Fprintln(os.Stdout, strings.Repeat("x", 8192))
		case "":
			writes = append(writes, string(m.Result))
		default:
			writes = append(writes, m.Method)
		}
	}
}

func rpcFixture(t *testing.T, opts JSONLineRPCOptions) *JSONLineRPCProcess {
	t.Helper()
	opts.Dir = t.TempDir()
	opts.Env = []string{"FIBE_RPC_TEST_CHILD=yes"}
	opts.RequestTimeout = 6 * time.Second
	p := NewJSONLineRPCProcess(os.Args[0], []string{"-test.run=^TestRPCChild$"}, opts)
	t.Cleanup(func() { p.Close() })
	return p
}

func TestRPCReplacementGetsFreshDiagnostics(t *testing.T) {
	p := rpcFixture(t, JSONLineRPCOptions{})
	exits := make(chan error, 2)
	defer p.OnClose(func(err error) { exits <- err })()
	for method, want := range []string{"first child diagnostic", "exit status 4"} {
		_, err := p.Request(t.Context(), []string{"diagnostic", "quiet"}[method], nil)
		require.ErrorContains(t, err, want)
		select {
		case actual := <-exits:
			require.EqualError(t, actual, err.Error())
		case <-time.After(5 * time.Second):
			t.Fatal("missing process exit")
		}
	}
}

func TestRPCCanceledRequestNeverReachesChild(t *testing.T) {
	p := rpcFixture(t, JSONLineRPCOptions{})
	_, err := p.Request(t.Context(), "writes", nil)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = p.Request(ctx, "canceled", nil)
	require.ErrorIs(t, err, context.Canceled)
	writes, err := p.Request(t.Context(), "writes", nil)
	require.NoError(t, err)
	require.JSONEq(t, "null", string(writes))
}

func TestRPCPromptEndsWithOriginatingProcess(t *testing.T) {
	started := make(chan context.Context, 1)
	release, returned := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	p := rpcFixture(t, JSONLineRPCOptions{HandleRequest: func(ctx context.Context, _ string, _ json.RawMessage) (any, bool, error) {
		started <- ctx
		<-release
		defer close(returned)
		return "old answer", true, nil
	}})
	require.NoError(t, p.Notify("prompt", nil))
	var first context.Context
	select {
	case first = <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("no server prompt")
	}
	_, err := p.Request(t.Context(), "quiet", nil)
	require.ErrorContains(t, err, "exit status 4")
	require.ErrorIs(t, first.Err(), context.Canceled)
	_, err = p.Request(t.Context(), "writes", nil)
	require.NoError(t, err)
	close(release)
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("prompt did not return")
	}
	writes, err := p.Request(t.Context(), "writes", nil)
	require.NoError(t, err)
	require.JSONEq(t, "null", string(writes))
}

func TestRPCScannerFailureReapsChild(t *testing.T) {
	p := rpcFixture(t, JSONLineRPCOptions{MaxLineBytes: 250})
	_, err := p.Request(t.Context(), "oversized", nil)
	require.ErrorContains(t, err, "too long")
	writes, err := p.Request(t.Context(), "writes", nil)
	require.NoError(t, err)
	require.JSONEq(t, "null", string(writes))
}
