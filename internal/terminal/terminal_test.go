package terminal

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/fibegg/fibe-agent-go/internal/types"
)

func TestClampDimensionsShellEnvAndCwd(t *testing.T) {
	c, r := ClampDimensions(2, 24)
	require.Equal(t, MinCols, c)
	require.Equal(t, 24, r)

	c, r = ClampDimensions(80, 1)
	require.Equal(t, 80, c)
	require.Equal(t, MinRows, r)

	c, r = ClampDimensions(5000, 9000)
	require.Equal(t, MaxCols, c)
	require.Equal(t, MaxRows, r)

	// Shell resolution honors SHELL env var and falls back cleanly.
	require.Equal(t, "/bin/zsh", ResolveShellFromEnv("/bin/zsh"))
	fallback := ResolveShellFromEnv("")
	require.True(t, strings.HasSuffix(fallback, "bash") || strings.HasSuffix(fallback, "zsh") || strings.HasSuffix(fallback, "sh"), "got %q", fallback)

	// BuildEnv prepends <DATA_DIR>/.fibe/bin, /usr/local/bin, and FIBE_GH_WRAPPER_DIR.
	env := BuildEnv([]string{
		"PATH=/usr/bin:/bin",
		"DATA_DIR=/custom/data",
		"FIBE_GH_WRAPPER_DIR=/tmp/gh-wrap",
		"HOME=/home/test",
	})
	envMap := make(map[string]string)
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		require.True(t, ok)
		envMap[k] = v
	}
	require.Equal(t, "/tmp/gh-wrap:/custom/data/.fibe/bin:/usr/local/bin:/usr/bin:/bin", envMap["PATH"])
	require.Equal(t, "xterm-256color", envMap["TERM"])
	require.Equal(t, "truecolor", envMap["COLORTERM"])
	require.Equal(t, "/home/test", envMap["HOME"])

	// ResolveCwd creates missing directory.
	missingDir := filepath.Join(t.TempDir(), "nested-playground")
	resolved := ResolveCwd(missingDir)
	require.Equal(t, missingDir, resolved)
	require.DirExists(t, missingDir)
}

func TestSplitValidUTF8BoundarySafety(t *testing.T) {
	// Fast path: valid UTF-8 returns input slice directly with nil carry.
	valid := []byte("hello 🚀 €\r\n")
	flush, carry := SplitValidUTF8(valid, false)
	require.Equal(t, valid, flush)
	require.Nil(t, carry)

	// Multi-byte rune split across two PTY reads: '€' = E2 82 AC, '🚀' = F0 9F 9A 80.
	euro := []byte("€")
	part1 := append([]byte("price: "), euro[0], euro[1])
	flush, carry = SplitValidUTF8(part1, false)
	require.Equal(t, []byte("price: "), flush)
	require.Equal(t, euro[:2], carry)

	part2 := append(append([]byte(nil), carry...), euro[2])
	flush, carry = SplitValidUTF8(part2, false)
	require.Equal(t, euro, flush)
	require.Nil(t, carry)

	// 4-byte emoji split at byte 1, 2, 3.
	rocket := []byte("🚀")
	for splitAt := 1; splitAt < len(rocket); splitAt++ {
		f, c := SplitValidUTF8(rocket[:splitAt], false)
		require.Empty(t, f)
		require.Equal(t, rocket[:splitAt], c)
		combined := append(append([]byte(nil), c...), rocket[splitAt:]...)
		f2, c2 := SplitValidUTF8(combined, false)
		require.Equal(t, rocket, f2)
		require.Nil(t, c2)
	}

	// EOF flushes trailing incomplete bytes safely as valid UTF-8 replacement rune.
	f, c := SplitValidUTF8(append([]byte("abc"), euro[0]), true)
	require.True(t, utf8.Valid(f))
	require.Equal(t, "abc\uFFFD", string(f))
	require.Nil(t, c)

	// Embedded invalid byte is sanitized so WebSocket text frames are always valid UTF-8.
	f, c = SplitValidUTF8([]byte{'a', 0xff, 'b'}, false)
	require.True(t, utf8.Valid(f))
	require.Equal(t, "a\uFFFDb", string(f))
	require.Nil(t, c)
}

func TestParseResizeMessage(t *testing.T) {
	cols, rows, ok := ParseResizeMessage([]byte(`{"type":"resize","cols":120,"rows":40}`))
	require.True(t, ok)
	require.Equal(t, 120, cols)
	require.Equal(t, 40, rows)

	// Invalid JSON or non-resize falls through to raw PTY stdin.
	_, _, ok = ParseResizeMessage([]byte(`{not json`))
	require.False(t, ok)
	_, _, ok = ParseResizeMessage([]byte(`{"type":"other","cols":80,"rows":24}`))
	require.False(t, ok)
	_, _, ok = ParseResizeMessage([]byte(`{"type":"resize","cols":80}`))
	require.False(t, ok)
	_, _, ok = ParseResizeMessage([]byte(`ls -la`))
	require.False(t, ok)
}

func TestSmokePTY(t *testing.T) {
	require.NoError(t, SmokePTY())
}

func TestManagerRealPTYSpawnIOResizeAndCleanup(t *testing.T) {
	cwd := t.TempDir()
	mgr := NewManager(ManagerOptions{
		ShellOverride: "/bin/sh",
	})
	defer mgr.CloseAll()

	sess, err := mgr.Create("s1", 80, 24, cwd)
	require.NoError(t, err)
	require.Equal(t, 1, mgr.SessionCount())

	// Resize to clamped and normal sizes.
	mgr.Resize("s1", 1, 1)
	require.Equal(t, MinCols, sess.Cols)
	require.Equal(t, MinRows, sess.Rows)
	mgr.Resize("s1", 110, 35)
	require.Equal(t, 110, sess.Cols)
	require.Equal(t, 35, sess.Rows)

	// Send command and read marker from PTY.
	require.NoError(t, mgr.WriteString("s1", "printf 'PTY_MARKER_123\\n'\n"))

	got := make(chan string, 1)
	go func() {
		buf := make([]byte, 4096)
		var out strings.Builder
		for {
			n, rErr := sess.Read(buf)
			if n > 0 {
				out.Write(buf[:n])
				if strings.Contains(out.String(), "PTY_MARKER_123") {
					got <- out.String()
					return
				}
			}
			if rErr != nil {
				got <- out.String()
				return
			}
		}
	}()

	select {
	case out := <-got:
		require.Contains(t, out, "PTY_MARKER_123")
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for PTY output")
	}

	// Kill cleanly reaps child and decrements count.
	mgr.Kill("s1")
	require.Equal(t, 0, mgr.SessionCount())
	select {
	case <-sess.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("PTY child was not reaped promptly")
	}
	// Idempotent kill on missing session.
	mgr.Kill("ghost")
}

func TestTerminalWebSocketAuthIOResizeAndExit(t *testing.T) {
	cwd := t.TempDir()
	password := "term-secret-pw"
	mgr := NewManager(ManagerOptions{
		GetPlaygroundsDir: func() string { return cwd },
		GetAgentPassword:  func() string { return password },
		ShellOverride:     "/bin/sh",
		FlushInterval:     16 * time.Millisecond,
	})
	defer mgr.CloseAll()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mgr.HandleWebSocket(w, r)
	}))
	defer srv.Close()

	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")

	// 1. Wrong token closes with exact 4001 Unauthorized without spawning a PTY.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	connBad, _, err := websocket.Dial(ctx, wsBase+"/ws-terminal?token=wrong", nil)
	require.NoError(t, err)
	_, _, err = connBad.Read(ctx)
	require.Error(t, err)
	require.Equal(t, websocket.StatusCode(types.WSCloseUnauthorized), websocket.CloseStatus(err))
	_ = connBad.CloseNow()
	require.Equal(t, 0, mgr.SessionCount())

	// 2. Valid token connects, handles resize JSON, executes shell command, and closes cleanly on shell exit.
	conn, _, err := websocket.Dial(ctx, wsBase+"/ws-terminal?token="+password, nil)
	require.NoError(t, err)
	defer func() { _ = conn.CloseNow() }()

	// Send resize frame (must NOT be written to shell stdin).
	require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(`{"type":"resize","cols":100,"rows":30}`)))
	// The same bytes sent as binary are literal user input. Read into a
	// variable so a pasted object is never interpreted as a shell command.
	require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte("IFS= read -r pasted; printf 'RECEIVED=%s\\n' \"$pasted\"\n")))
	literal := `{"type":"resize","cols":1,"rows":501}`
	require.NoError(t, conn.Write(ctx, websocket.MessageBinary, []byte(literal)))
	require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte("\n")))
	// Send command outputting UTF-8 and exiting cleanly.
	require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte("printf 'WS_OK_€_🚀\\n'; exit 0\n")))

	var collected strings.Builder
	for {
		msgType, data, rErr := conn.Read(ctx)
		if rErr != nil {
			// Expect normal closure when PTY exits.
			require.Equal(t, websocket.StatusNormalClosure, websocket.CloseStatus(rErr))
			break
		}
		require.Equal(t, websocket.MessageText, msgType)
		require.True(t, utf8.Valid(data))
		collected.Write(data)
	}
	require.Contains(t, collected.String(), "WS_OK_€_🚀")
	require.Contains(t, collected.String(), "RECEIVED="+literal)

	// Wait briefly for server goroutine defer cleanup.
	require.Eventually(t, func() bool {
		return mgr.SessionCount() == 0
	}, 2*time.Second, 20*time.Millisecond)

	// 3. Client disconnect cleans up active PTY cleanly.
	conn2, _, err := websocket.Dial(ctx, wsBase+"/ws-terminal?token="+password, nil)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return mgr.SessionCount() == 1
	}, 2*time.Second, 20*time.Millisecond)
	require.NoError(t, conn2.Close(websocket.StatusNormalClosure, "bye"))
	require.Eventually(t, func() bool {
		return mgr.SessionCount() == 0
	}, 3*time.Second, 20*time.Millisecond)

	// A frame above the library's 32 KiB default keeps the session. A padded
	// resize frame stays out of the PTY, whose input buffer differs by OS.
	conn3, _, err := websocket.Dial(ctx, wsBase+"/ws-terminal?token="+password, nil)
	require.NoError(t, err)
	defer func() { _ = conn3.CloseNow() }()
	large := `{"type":"resize","cols":100,"rows":30,"pad":"` + strings.Repeat("x", 48*1024) + `"}`
	require.NoError(t, conn3.Write(ctx, websocket.MessageText, []byte(large)))
	require.NoError(t, conn3.Write(ctx, websocket.MessageText, []byte("exit 0\n")))
	for {
		if _, _, rErr := conn3.Read(ctx); rErr != nil {
			require.Equal(t, websocket.StatusNormalClosure, websocket.CloseStatus(rErr))
			break
		}
	}

	// 4. PTY spawn error sends red ANSI error frame and closes cleanly.
	badMgr := NewManager(ManagerOptions{
		GetPlaygroundsDir: func() string { return cwd },
		ShellOverride:     "/nonexistent-fibe-shell-binary",
	})
	badSrv := httptest.NewServer(badMgr)
	defer badSrv.Close()
	badWS := "ws" + strings.TrimPrefix(badSrv.URL, "http")
	connErr, _, err := websocket.Dial(ctx, badWS+"/ws-terminal", nil)
	require.NoError(t, err)
	defer func() { _ = connErr.CloseNow() }()
	mt, frame, err := connErr.Read(ctx)
	require.NoError(t, err)
	require.Equal(t, websocket.MessageText, mt)
	require.Contains(t, string(frame), "Failed to start terminal:")
	_, _, err = connErr.Read(ctx)
	require.Error(t, err)

	// Verify file in temp dir still accessible (sanity).
	_, statErr := os.Stat(cwd)
	require.NoError(t, statErr)
}

func TestTerminalBurstSplitsFramesAndPreservesOutput(t *testing.T) {
	dir := t.TempDir()
	mgr := NewManager(ManagerOptions{
		GetPlaygroundsDir: func() string { return dir },
		ShellOverride:     "/bin/sh",
		FlushInterval:     time.Second,
	})
	defer mgr.CloseAll()
	srv := httptest.NewServer(mgr)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/ws-terminal", nil)
	require.NoError(t, err)
	defer conn.CloseNow()
	conn.SetReadLimit(maxBufferedBeforeImmediateFlush)
	require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte("printf '%0262144d🚀' 0; exit 0\n")))
	var output strings.Builder
	frames := 0
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			require.Equal(t, websocket.StatusNormalClosure, websocket.CloseStatus(err))
			break
		}
		require.LessOrEqual(t, len(data), maxBufferedBeforeImmediateFlush)
		require.True(t, utf8.Valid(data))
		output.Write(data)
		frames++
	}
	require.GreaterOrEqual(t, frames, 5)
	require.True(t, strings.Contains(output.String(), strings.Repeat("0", 262144)+"🚀"), "output length %d", output.Len())
}

func TestConcurrentTerminalResizeAndKill(t *testing.T) {
	dir := t.TempDir()
	mgr := NewManager(ManagerOptions{GetPlaygroundsDir: func() string { return dir }, ShellOverride: "/bin/sh"})
	defer mgr.CloseAll()
	s, err := mgr.Create("resize", 80, 24, dir)
	require.NoError(t, err)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 500 {
			_ = s.Resize(80+i%20, 24)
		}
	}()
	mgr.Kill("resize")
	<-done
	require.NoError(t, s.Resize(80, 24))
	require.Zero(t, mgr.SessionCount())
}

func TestTerminalCapacityReservesBeforeStartingProcess(t *testing.T) {
	mgr := NewManager(ManagerOptions{MaxSessions: 1})
	defer mgr.CloseAll()
	dir := t.TempDir()
	results := make(chan *Session, 2)
	for _, id := range []string{"one", "two"} {
		go func() { s, _ := mgr.Create(id, 80, 24, dir); results <- s }()
	}
	a, b := <-results, <-results
	require.NotEqual(t, a == nil, b == nil)
	require.Equal(t, 1, mgr.SessionCount())
	if a == nil {
		a = b
	}
	mgr.Kill(a.ID)
	_, err := mgr.Create("three", 80, 24, dir)
	require.NoError(t, err)
}
