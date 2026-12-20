package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/config"
	"github.com/fibegg/fibe-agent-go/internal/playgrounds"
	"golang.org/x/sys/unix"
)

func must(err error) {
	if err != nil {
		fmt.Fprintf(os.Stderr, "FATAL: %v\n", err)
		os.Exit(1)
	}
}

func assertEqual[T comparable](got, want T, label string) {
	if got != want {
		fmt.Fprintf(os.Stderr, "ASSERTION FAILED (%s): got %v, want %v\n", label, got, want)
		os.Exit(1)
	}
}

func main() {
	assertEqual(os.Getuid(), 0, "initial uid must be 0")

	const source = "/host/playgrounds/app--77/repositories/team--app--1/main"
	must(os.MkdirAll(source, 0o755))
	must(os.WriteFile(source+"/source.txt", []byte("preserved edit"), 0o644))
	must(os.Chown(source, 1000, 1000))
	must(os.Chown(source+"/source.txt", 1000, 1000))

	composeYAML := fmt.Sprintf("services:\n  web:\n    labels:\n      fibe.gg/spec: app\n    volumes:\n      - %q\n", source+":/app")
	must(os.WriteFile("/host/playgrounds/app--77/compose.yml", []byte(composeYAML), 0o644))

	for _, dir := range []string{"/app/playground", "/app/data", "/app/custom-data", "/tmp/provider-cwd"} {
		must(os.MkdirAll(dir, 0o755))
		must(os.Chown(dir, 1000, 1000))
	}

	must(syscall.Setgid(1000))
	must(syscall.Setuid(1000))
	assertEqual(os.Getuid(), 1000, "dropped uid must be 1000")

	var st syscall.Stat_t
	must(syscall.Stat("/app", &st))
	assertEqual(st.Uid, uint32(0), "/app uid")
	must(unix.Access("/app/playground", unix.W_OK))
	if err := unix.Access("/app", unix.W_OK); err != syscall.EACCES {
		fmt.Fprintf(os.Stderr, "expected EACCES on /app, got %v\n", err)
		os.Exit(1)
	}

	// Demonstrate that creating a new link directory under root-owned /app still
	// fails with permission denied as UID 1000 (fibe v0.4+ updates an existing
	// directory in place, while a new directory must be staged in /app).
	failCmd := exec.Command("fibe", "--output", "json", "local", "playgrounds", "link", "77", "--link-dir", "/app/new-playground")
	failCmd.Env = append(os.Environ(), "HOST_ROOT=/host")
	out, err := failCmd.CombinedOutput()
	if err == nil || !strings.Contains(strings.ToLower(string(out)), "permission denied") {
		fmt.Fprintf(os.Stderr, "expected permission denied on /app/new-playground link, err=%v out=%s\n", err, string(out))
		os.Exit(1)
	}
	fmt.Println("PASS reproduced parent-directory permission failure under root-owned /app as UID 1000")

	type scenario struct {
		id          string
		hasID       bool
		data        string
		override    string
		hasOverride bool
		expected    string
	}
	cases := []scenario{
		{id: "agent-77", hasID: true, data: "/app/data", expected: "/app/data/agent-77/playground"},
		{id: "agent-205", hasID: true, data: "/app/custom-data", override: "  ", hasOverride: true, expected: "/app/custom-data/agent-205/playground"},
		{hasID: false, data: "/app/data", expected: "/app/data/default/playground"},
		{id: "agent-77", hasID: true, data: "/app/data", override: "/app/data/existing-links", hasOverride: true, expected: "/app/data/existing-links"},
		{id: "agent-77", hasID: true, data: "/app/data", override: "data/relative-links", hasOverride: true, expected: "/app/data/relative-links"},
	}

	ctx := context.Background()
	for _, sc := range cases {
		must(os.Chdir("/app"))
		for _, k := range []string{"PLAYGROUNDS_DIR", "FIBE_AGENT_ID", "CONVERSATION_ID", "DATA_DIR", "HOST_ROOT", "MCP_CONFIG_JSON"} {
			_ = os.Unsetenv(k)
		}
		settingsObj := map[string]any{
			"dataDir":  sc.data,
			"hostRoot": "/host",
			"mcpConfig": map[string]any{
				"mcpServers": map[string]any{
					"fibe": map[string]any{
						"command": "fibe",
						"args":    []string{"mcp", "serve", "--tools", "full", "--yolo"},
					},
				},
			},
		}
		if sc.hasID {
			settingsObj["fibeAgentId"] = sc.id
		}
		settingsBytes, _ := json.Marshal(settingsObj)
		must(os.Setenv("FIBE_SETTINGS_JSON", string(settingsBytes)))
		if sc.hasOverride {
			must(os.Setenv("PLAYGROUNDS_DIR", sc.override))
		}

		must(config.LoadFibeEnv())
		cfg, err := config.NewConfigService()
		must(err)
		assertEqual(cfg.GetPlaygroundsDir(), sc.expected, "cfg.GetPlaygroundsDir()")
		assertEqual(os.Getenv("PLAYGROUNDS_DIR"), sc.expected, "env PLAYGROUNDS_DIR")
		must(os.MkdirAll(cfg.GetPlaygroundsDir(), 0o755))

		must(os.Chdir("/tmp/provider-cwd"))
		runCLI := func(args ...string) string {
			full := append([]string{"--output", "json", "local", "playgrounds"}, args...)
			c := exec.Command("fibe", full...)
			b, cErr := c.Output()
			if cErr != nil {
				if ee, ok := cErr.(*exec.ExitError); ok {
					fmt.Fprintf(os.Stderr, "fibe %v failed: %s\n", full, string(ee.Stderr))
				}
				must(cErr)
			}
			return string(b)
		}
		runCLI("link", "77")

		var state struct {
			ID      string `json:"id"`
			LinkDir string `json:"link_dir"`
		}
		must(json.Unmarshal([]byte(runCLI("info", "--view", "current")), &state))
		assertEqual(state.ID, "77", "state.id")
		assertEqual(state.LinkDir, sc.expected, "state.link_dir")

		var repos []playgrounds.LocalPlaygroundRepo
		must(json.Unmarshal([]byte(runCLI("info", "--view", "repos")), &repos))
		assertEqual(len(repos), 1, "repos length")
		assertEqual(repos[0].LinkPath, sc.expected+"/app", "repos[0].link_path")

		// Verify filtered MCP stdio transport (inherits ONLY default safe env + mcpServers.fibe.env)
		var mcpManifest struct {
			McpServers map[string]struct {
				Command string            `json:"command"`
				Args    []string          `json:"args"`
				Env     map[string]string `json:"env"`
			} `json:"mcpServers"`
		}
		must(json.Unmarshal([]byte(os.Getenv("MCP_CONFIG_JSON")), &mcpManifest))
		fibeEntry := mcpManifest.McpServers["fibe"]
		must(callFilteredStdioMCP(fibeEntry.Command, fibeEntry.Args, fibeEntry.Env))

		browser := playgrounds.NewPlaygroundBrowserService(cfg, nil)
		ui := playgrounds.NewPlaygroundsService(cfg, browser, nil, nil)
		curLink, ok := browser.GetCurrentLink(ctx)
		assertEqual(ok, true, "browser.GetCurrentLink ok")
		assertEqual(curLink, "app--77", "browser.GetCurrentLink")

		uiRepos, err := ui.GetRepos(ctx)
		must(err)
		assertEqual(len(uiRepos), 1, "ui.GetRepos len")
		assertEqual(uiRepos[0].LinkPath, repos[0].LinkPath, "ui.GetRepos[0].LinkPath")

		tree, err := ui.GetTree(ctx)
		must(err)
		if len(tree) == 0 || tree[0].Name != "app" || len(tree[0].Children) == 0 || tree[0].Children[0].Path != "app/source.txt" {
			fmt.Fprintf(os.Stderr, "unexpected tree: %+v\n", tree)
			os.Exit(1)
		}
		content, err := ui.GetFileContent(ctx, "app/source.txt")
		must(err)
		assertEqual(content, "preserved edit", "ui.GetFileContent")

		_, err = browser.LinkPlayground(ctx, "77")
		must(err)
		runCLI("link", "77")

		content2, err := ui.GetFileContent(ctx, "app/source.txt")
		must(err)
		assertEqual(content2, "preserved edit", "ui.GetFileContent after relink")
		hostBytes, err := os.ReadFile(source + "/source.txt")
		must(err)
		assertEqual(string(hostBytes), "preserved edit", "host source.txt preserved")

		fmt.Printf("PASS non-root CLI, filtered MCP transport and UI share %s\n", sc.expected)
	}

	must(syscall.Stat("/app", &st))
	assertEqual(st.Uid, uint32(0), "final /app uid")
	assertEqual(uint32(st.Mode)&0o777, uint32(0o755), "final /app mode")
}

// callFilteredStdioMCP replicates @modelcontextprotocol/sdk StdioClientTransport environment filtering:
// only HOME, LOGNAME, PATH, SHELL, TERM, USER plus explicit server.env are passed to the child process.
func callFilteredStdioMCP(command string, args []string, explicitEnv map[string]string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	var filtered []string
	for _, k := range []string{"HOME", "LOGNAME", "PATH", "SHELL", "TERM", "USER"} {
		if v, ok := os.LookupEnv(k); ok {
			filtered = append(filtered, k+"="+v)
		}
	}
	for k, v := range explicitEnv {
		filtered = append(filtered, k+"="+v)
	}

	cmd := exec.CommandContext(ctx, command, args...)
	cmd.Env = filtered
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	defer func() {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	reader := bufio.NewReader(stdout)
	callRPC := func(id int, method string, params any) (map[string]any, error) {
		req := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
		if params != nil {
			req["params"] = params
		}
		b, _ := json.Marshal(req)
		if _, err := stdin.Write(append(b, '\n')); err != nil {
			return nil, err
		}
		for {
			line, err := reader.ReadBytes('\n')
			if err != nil {
				return nil, err
			}
			var msg map[string]any
			if json.Unmarshal(line, &msg) == nil {
				if gotID, ok := msg["id"].(float64); ok && int(gotID) == id {
					return msg, nil
				}
			}
		}
	}

	if _, err := callRPC(1, "initialize", map[string]any{
		"protocolVersion": "2025-03-26",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "path-contract", "version": "1.0.0"},
	}); err != nil {
		return err
	}
	_, _ = stdin.Write([]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n"))

	for idx, call := range []struct {
		name string
		args map[string]any
	}{
		{"fibe_local_playgrounds_link", map[string]any{"id_or_name": "77"}},
		{"fibe_local_playgrounds_info", map[string]any{"view": "current"}},
	} {
		resp, err := callRPC(2+idx, "tools/call", map[string]any{"name": call.name, "arguments": call.args})
		if err != nil {
			return err
		}
		res, _ := resp["result"].(map[string]any)
		if res == nil || res["isError"] == true {
			return fmt.Errorf("MCP tool %s failed: %v", call.name, resp)
		}
	}
	return nil
}
