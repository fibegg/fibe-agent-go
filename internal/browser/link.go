// Package browser manages the single interactive browser of an Agent.
package browser

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// RunLink runs inside the browser container. Only the two fixed browser
// endpoints are reachable on this mount, never the Agent's network namespace.
// A parent death closes the lifetime socket even on SIGKILL.
func RunLink() error {
	const dir = "/fibe-link"
	defer syscall.Kill(1, syscall.SIGTERM)
	parent, err := net.Dial("unix", dir+"/owner")
	if err != nil {
		return err
	}
	defer parent.Close()
	for name, target := range map[string]string{"viewer": "127.0.0.1:3000", "cdp": "127.0.0.1:9222"} {
		socket := filepath.Join(dir, name)
		listener, err := net.Listen("unix", socket)
		if err != nil {
			return err
		}
		defer listener.Close()
		if err := os.Chown(socket, 1000, 1000); err != nil {
			return err
		}
		if err := os.Chmod(socket, 0600); err != nil {
			return err
		}
		go func() {
			for {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				go func() {
					defer conn.Close()
					remote, err := net.Dial("tcp", target)
					if err != nil {
						return
					}
					defer remote.Close()
					go func() { _, _ = io.Copy(remote, conn); remote.Close() }()
					_, _ = io.Copy(conn, remote)
				}()
			}
		}()
	}
	_, err = io.Copy(io.Discard, parent)
	return err
}

func socketDial(dir, name string) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{KeepAlive: 30 * time.Second}).DialContext(ctx, "unix", filepath.Join(dir, name))
	}
}
