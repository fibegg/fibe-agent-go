package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/fibegg/fibe-agent-go/internal/browser"
	"github.com/fibegg/fibe-agent-go/internal/config"
	"github.com/fibegg/fibe-agent-go/internal/logger"
	"github.com/fibegg/fibe-agent-go/internal/mcp"
	"github.com/fibegg/fibe-agent-go/internal/server"
	"github.com/fibegg/fibe-agent-go/internal/terminal"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--browser-link" {
		exe, err := os.Executable()
		if err != nil || exe != "/fibe-link-agent" || os.Geteuid() != 0 || os.Getpid() == 1 {
			os.Exit(1)
		}
		if st, err := os.Stat("/fibe-link/owner"); err != nil || st.Mode()&os.ModeSocket == 0 {
			os.Exit(1)
		}
		if browser.RunLink() != nil {
			os.Exit(1)
		}
		return
	}
	// Fast path 1: stdio local MCP server mode (no HTTP server, no stores, sub-5ms startup).
	if os.Getenv("FIBE_LOCAL_MCP_SERVER") == "1" {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		if err := mcp.RunStdioServer(ctx); err != nil && ctx.Err() == nil {
			fmt.Fprintln(os.Stderr, err.Error())
			os.Exit(1)
		}
		return
	}

	// Fast path 2: standalone PTY smoke self-test replacing node-pty smoke checks.
	if len(os.Args) > 1 && os.Args[1] == "--smoke-pty" {
		if err := terminal.SmokePTY(); err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			os.Exit(1)
		}
		fmt.Fprint(os.Stdout, "fibe-pty-ok\n")
		return
	}

	// Standard server bootstrap sequence (main.ts parity).
	config.LoadDevEnv()
	if err := config.LoadFibeEnv(); err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		os.Exit(1)
	}

	cfg, err := config.NewConfigService()
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		os.Exit(1)
	}

	_ = os.MkdirAll(cfg.GetPlaygroundsDir(), 0o755)

	bootLog := logger.New("Bootstrap")
	if count := config.WriteRuntimeFiles(); count > 0 {
		bootLog.Log(fmt.Sprintf("Runtime config files written: %d.", count))
	}

	injected := config.LoadInjectedCredentials()
	if injected {
		bootLog.Log("Stored agent credentials loaded: skipping manual auth.")
	}

	app, err := server.NewApp(server.Options{
		Config:              cfg,
		CredentialsInjected: injected,
	})
	if err != nil {
		bootLog.Error(fmt.Sprintf("Failed to initialize server: %v", err))
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := app.Init(ctx); err != nil {
		bootLog.Error(fmt.Sprintf("Failed to start services: %v", err))
		_ = app.Shutdown(context.Background())
		os.Exit(1)
	}

	if err := app.ListenAndServe(ctx); err != nil {
		bootLog.Error(fmt.Sprintf("Server exited with error: %v", err))
		os.Exit(1)
	}
}
