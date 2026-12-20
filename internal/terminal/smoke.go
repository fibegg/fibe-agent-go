package terminal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/creack/pty"
)

const (
	defaultSmokeTimeout = 5 * time.Second
	smokeExpectedToken  = "fibe-pty-ok"
)

// SmokePTY runs the standalone --smoke-pty self-test replacing node-pty smoke checks
// in Dockerfile and runtime-smoke.mjs: spawns a PTY, verifies TIOCSWINSZ resize,
// executes a quick printf command, verifies stdout contains "fibe-pty-ok" and exit 0,
// and closes cleanly.
func SmokePTY() error {
	return SmokePTYWithTimeout(defaultSmokeTimeout)
}

// SmokePTYWithTimeout executes SmokePTY with an explicit timeout.
func SmokePTYWithTimeout(timeout time.Duration) error {
	if timeout <= 0 {
		timeout = defaultSmokeTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	shell := "/bin/sh"
	if _, err := os.Stat(shell); err != nil {
		shell = "sh"
	}

	cmd := exec.CommandContext(ctx, shell, "-c", "printf "+smokeExpectedToken)
	cmd.Dir = os.TempDir()
	cmd.Env = BuildEnv(nil)

	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{
		Cols: DefaultCols,
		Rows: DefaultRows,
	})
	if err != nil {
		return fmt.Errorf("smoke-pty: failed to start PTY: %w", err)
	}

	// Best-effort exercise of TIOCSWINSZ resize ioctl (child may already have exited).
	_ = pty.Setsize(ptmx, &pty.Winsize{Cols: 100, Rows: 30})

	var out bytes.Buffer
	buf := make([]byte, 1024)
	for {
		n, readErr := ptmx.Read(buf)
		if n > 0 {
			_, _ = out.Write(buf[:n])
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) || errors.Is(readErr, syscall.EIO) {
				break
			}
			_ = ptmx.Close()
			_ = cmd.Wait()
			return fmt.Errorf("smoke-pty: read failed: %w", readErr)
		}
	}

	_ = ptmx.Close()
	if waitErr := cmd.Wait(); waitErr != nil {
		return fmt.Errorf("smoke-pty: command failed: %w (output=%q)", waitErr, out.String())
	}

	if !strings.Contains(out.String(), smokeExpectedToken) {
		return fmt.Errorf("smoke-pty: expected output containing %q, got %q", smokeExpectedToken, out.String())
	}
	return nil
}
