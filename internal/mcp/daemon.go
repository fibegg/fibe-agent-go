package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/logger"
	"github.com/fibegg/fibe-agent-go/internal/provider"
)

const (
	defaultDaemonStartupTimeout     = 4 * time.Second
	defaultDaemonRestartDelay       = 1 * time.Second
	defaultDaemonMaxRestartDelay    = 16 * time.Second
	defaultDaemonMaxRestarts        = 5
	defaultDaemonHealthCheckTimeout = 2 * time.Second
	defaultDaemonStabilityWindow    = 10 * time.Second
)

var daemonListeningPattern = regexp.MustCompile(`fibe-mcp listening on (http://127\.0\.0\.1:(\d+)/mcp)`)

// ExtractStdioFibeMCPEntry extracts a built-in stdio `fibe mcp serve` entry from MCP_CONFIG_JSON.
// Returns nil if `fibe` is absent, already URL-backed, or not `fibe mcp serve`.
func ExtractStdioFibeMCPEntry(rawJSON string) *MCPServerEntry {
	if strings.TrimSpace(rawJSON) == "" {
		return nil
	}
	var parsed struct {
		MCPServers map[string]json.RawMessage `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(rawJSON), &parsed); err != nil {
		return nil
	}
	rawFibe, ok := parsed.MCPServers["fibe"]
	if !ok || len(rawFibe) == 0 {
		return nil
	}
	var entry MCPServerEntry
	if err := json.Unmarshal(rawFibe, &entry); err != nil {
		return nil
	}
	if entry.Command == "" || entry.ServerURL != "" {
		return nil
	}
	if lastPathSegment(entry.Command) != "fibe" {
		return nil
	}
	if len(entry.Args) < 2 || entry.Args[0] != "mcp" || entry.Args[1] != "serve" {
		return nil
	}
	return &entry
}

func lastPathSegment(p string) string {
	idx := strings.LastIndexAny(p, `/\`)
	if idx < 0 {
		return p
	}
	return p[idx+1:]
}

// BuildStreamableHTTPDaemonArgs strips conflicting HTTP/streamable flags from stdio args
// and appends loopback Streamable HTTP flags.
func BuildStreamableHTTPDaemonArgs(stdioArgs []string, listenAddr string) []string {
	out := make([]string, 0, len(stdioArgs)+4)
	for i := 0; i < len(stdioArgs); i++ {
		arg := stdioArgs[i]
		if arg == "--http" {
			i++
			continue
		}
		if strings.HasPrefix(arg, "--http=") || arg == "--streamable" || arg == "--allow-local-access" {
			continue
		}
		out = append(out, arg)
	}
	out = append(out, "--http", listenAddr, "--streamable", "--allow-local-access")
	return out
}

// RewriteMCPConfigJSON replaces a stdio `fibe mcp serve` entry in MCP_CONFIG_JSON with a shared
// Streamable HTTP URL entry pointing at daemonURL, preserving all other servers and fields.
// Returns (rawJSON, false) unchanged if daemonURL is empty or rawJSON does not contain a stdio fibe entry.
func RewriteMCPConfigJSON(rawJSON string, daemonURL string) (string, bool) {
	if daemonURL == "" || ExtractStdioFibeMCPEntry(rawJSON) == nil {
		return rawJSON, false
	}
	var doc map[string]any
	decoder := json.NewDecoder(strings.NewReader(rawJSON))
	decoder.UseNumber()
	if err := decoder.Decode(&doc); err != nil || doc == nil {
		return rawJSON, false
	}
	servers, ok := doc["mcpServers"].(map[string]any)
	if !ok || servers == nil {
		return rawJSON, false
	}
	servers["fibe"] = map[string]any{
		"serverUrl": daemonURL,
		"type":      "http",
	}
	encoded, err := json.Marshal(doc)
	if err != nil {
		return rawJSON, false
	}
	return string(encoded), true
}

// DaemonConfig configures FibeMCPDaemonService.
type DaemonConfig struct {
	StartupTimeout         time.Duration
	RestartDelay           time.Duration
	MaxRestartDelay        time.Duration
	MaxConsecutiveRestarts int
	StabilityWindow        time.Duration
	HealthCheckInterval    time.Duration
	HealthCheckTimeout     time.Duration
	RequireHTTPProbe       bool
	DataDir                string
	MCPConfigJSON          string
	OnOverrideChange       func(override *MCPServerEntry)
	OnRewriteConfigs       func()
	HTTPClient             *http.Client
}

// EnsureStartedOptions configures a single EnsureStarted call.
type EnsureStartedOptions struct {
	Force          bool
	StartupTimeout time.Duration
}

type daemonProcess struct {
	cmd     *exec.Cmd
	done    chan struct{}
	exitErr error
}

// FibeMCPDaemonService supervises one persistent loopback Streamable HTTP `fibe mcp serve`
// daemon inside the agent container so provider CLIs share warm caches and avoid spawning
// duplicate per-session stdio processes. Falls back cleanly to stdio if startup fails.
type FibeMCPDaemonService struct {
	log                    *logger.Logger
	startupTimeout         time.Duration
	restartDelay           time.Duration
	maxRestartDelay        time.Duration
	maxConsecutiveRestarts int
	stabilityWindow        time.Duration
	healthCheckInterval    time.Duration
	healthCheckTimeout     time.Duration
	requireHTTPProbe       bool
	dataDir                string
	mcpConfigJSON          string
	onOverrideChange       func(override *MCPServerEntry)
	onRewriteConfigs       func()
	httpClient             *http.Client

	mu                  sync.Mutex
	proc                *daemonProcess
	boundURL            string
	boundPort           int
	sourceEntry         *MCPServerEntry
	consecutiveFailures int
	stopping            bool
	startDone           chan struct{}
	startCancel         context.CancelFunc
	superviseCancel     context.CancelFunc
	wg                  sync.WaitGroup
}

// NewFibeMCPDaemonService creates a FibeMCPDaemonService with optional configuration.
func NewFibeMCPDaemonService(cfgs ...DaemonConfig) *FibeMCPDaemonService {
	var cfg DaemonConfig
	if len(cfgs) > 0 {
		cfg = cfgs[0]
	}
	if cfg.StartupTimeout <= 0 {
		cfg.StartupTimeout = defaultDaemonStartupTimeout
	}
	if cfg.RestartDelay <= 0 {
		cfg.RestartDelay = defaultDaemonRestartDelay
	}
	if cfg.MaxRestartDelay <= 0 {
		cfg.MaxRestartDelay = defaultDaemonMaxRestartDelay
	}
	if cfg.MaxRestartDelay < cfg.RestartDelay {
		cfg.MaxRestartDelay = cfg.RestartDelay
	}
	if cfg.MaxConsecutiveRestarts <= 0 {
		cfg.MaxConsecutiveRestarts = defaultDaemonMaxRestarts
	}
	if cfg.StabilityWindow <= 0 {
		cfg.StabilityWindow = defaultDaemonStabilityWindow
	}
	if cfg.HealthCheckTimeout <= 0 {
		cfg.HealthCheckTimeout = defaultDaemonHealthCheckTimeout
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: cfg.HealthCheckTimeout}
	}
	return &FibeMCPDaemonService{
		log:                    logger.New("FibeMcpDaemonService"),
		startupTimeout:         cfg.StartupTimeout,
		restartDelay:           cfg.RestartDelay,
		maxRestartDelay:        cfg.MaxRestartDelay,
		maxConsecutiveRestarts: cfg.MaxConsecutiveRestarts,
		stabilityWindow:        cfg.StabilityWindow,
		healthCheckInterval:    cfg.HealthCheckInterval,
		healthCheckTimeout:     cfg.HealthCheckTimeout,
		requireHTTPProbe:       cfg.RequireHTTPProbe,
		dataDir:                cfg.DataDir,
		mcpConfigJSON:          cfg.MCPConfigJSON,
		onOverrideChange:       cfg.OnOverrideChange,
		onRewriteConfigs:       cfg.OnRewriteConfigs,
		httpClient:             cfg.HTTPClient,
	}
}

// URL returns the active loopback Streamable HTTP MCP URL, or "" if not running.
func (d *FibeMCPDaemonService) URL() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.boundURL
}

// Port returns the active loopback TCP port, or 0 if not running.
func (d *FibeMCPDaemonService) Port() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.boundPort
}

// Override returns the active managed MCP override entry, or nil if the daemon is inactive.
func (d *FibeMCPDaemonService) Override() *MCPServerEntry {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.boundURL == "" {
		return nil
	}
	return &MCPServerEntry{
		ServerURL: d.boundURL,
		Type:      "http",
	}
}

// RewriteConfig rewrites rawJSON using the daemon's active loopback URL if running.
func (d *FibeMCPDaemonService) RewriteConfig(rawJSON string) (string, bool) {
	return RewriteMCPConfigJSON(rawJSON, d.URL())
}

// EnsureStarted starts the loopback Streamable HTTP daemon if configured in MCP_CONFIG_JSON
// and not disabled via FIBE_MCP_HTTP_DAEMON. Returns ("", nil) on silent fallback to stdio.
func (d *FibeMCPDaemonService) EnsureStarted(ctx context.Context, opts ...EnsureStartedOptions) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var opt EnsureStartedOptions
	if len(opts) > 0 {
		opt = opts[0]
	}

	d.mu.Lock()
	if d.boundURL != "" {
		u := d.boundURL
		d.mu.Unlock()
		return u, nil
	}
	if d.startDone != nil {
		waitCh := d.startDone
		d.mu.Unlock()
		select {
		case <-waitCh:
			return d.URL(), nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	if !opt.Force && isDaemonDisabled() {
		d.mu.Unlock()
		return "", nil
	}

	rawConfig := d.mcpConfigJSON
	if rawConfig == "" {
		rawConfig = os.Getenv("MCP_CONFIG_JSON")
	}
	entry := ExtractStdioFibeMCPEntry(rawConfig)
	if entry == nil {
		d.mu.Unlock()
		return "", nil
	}

	d.sourceEntry = cloneMCPEntry(entry)
	d.stopping = false
	d.consecutiveFailures = 0
	startDone := make(chan struct{})
	d.startDone = startDone
	// All callers wait on the same bounded startup. A departing browser
	// cancels its own wait, never the service being started for others.
	startCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	d.startCancel = cancel
	d.wg.Add(1)
	d.mu.Unlock()

	go func() {
		defer d.wg.Done()
		defer cancel()
		defer func() {
			d.mu.Lock()
			if d.startDone == startDone {
				d.startDone = nil
				d.startCancel = nil
			}
			d.mu.Unlock()
			close(startDone)
		}()

		timeout := opt.StartupTimeout
		if timeout <= 0 {
			timeout = d.startupTimeout
		}

		proc, url, port, ok := d.spawnAndWait(startCtx, entry, "127.0.0.1:0", timeout)
		if !ok {
			return
		}

		supCtx, supCancel := context.WithCancel(context.Background())
		d.mu.Lock()
		if d.stopping {
			d.mu.Unlock()
			supCancel()
			terminateDaemonProcess(proc)
			return
		}
		d.proc = proc
		d.boundURL = url
		d.boundPort = port
		d.superviseCancel = supCancel
		d.wg.Add(1)
		d.mu.Unlock()

		d.notifyOverride(&MCPServerEntry{ServerURL: url, Type: "http"})
		go d.supervise(supCtx, proc)

	}()
	select {
	case <-startDone:
		return d.URL(), nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// ProbeHealth performs a live HTTP readiness/health check against the running daemon URL.
func (d *FibeMCPDaemonService) ProbeHealth(ctx context.Context) error {
	url := d.URL()
	if url == "" {
		return errors.New("fibe mcp daemon not running")
	}
	return d.probeURL(ctx, url)
}

func (d *FibeMCPDaemonService) probeURL(ctx context.Context, targetURL string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	probeCtx, cancel := context.WithTimeout(ctx, d.healthCheckTimeout)
	defer cancel()

	body := []byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	req, err := http.NewRequestWithContext(probeCtx, http.MethodPost, targetURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()

	if resp.StatusCode >= 500 {
		return fmt.Errorf("fibe mcp daemon unhealthy: HTTP %d", resp.StatusCode)
	}
	return nil
}

// Stop terminates the daemon process, halts restart supervision, and clears the managed override.
func (d *FibeMCPDaemonService) Stop() {
	d.mu.Lock()
	d.stopping = true
	startup := d.startCancel
	cancel := d.superviseCancel
	d.superviseCancel = nil
	proc := d.proc
	d.proc = nil
	d.boundURL = ""
	d.boundPort = 0
	d.mu.Unlock()

	if startup != nil {
		startup()
	}
	if cancel != nil {
		cancel()
	}
	if proc != nil {
		terminateDaemonProcess(proc)
	}
	d.wg.Wait()
	d.notifyOverride(nil)
}

func isDaemonDisabled() bool {
	flag := strings.ToLower(strings.TrimSpace(os.Getenv("FIBE_MCP_HTTP_DAEMON")))
	return flag == "0" || flag == "false" || flag == "no"
}

func (d *FibeMCPDaemonService) buildEnv(entry *MCPServerEntry) []string {
	dataDir := d.dataDir
	if dataDir == "" {
		dataDir = os.Getenv("DATA_DIR")
	}
	if dataDir == "" {
		dataDir = "/app/data"
	}
	currentPath := os.Getenv("PATH")
	fibeBin := dataDir + "/.fibe/bin"
	mergedPath := currentPath
	if !strings.Contains(currentPath, fibeBin) {
		if currentPath == "" {
			mergedPath = fibeBin + ":/usr/local/bin"
		} else {
			mergedPath = fibeBin + ":/usr/local/bin:" + currentPath
		}
	}

	overrides := make(map[string]string, len(entry.Env)+2)
	for k, v := range entry.Env {
		overrides[k] = v
	}
	overrides["PATH"] = mergedPath
	overrides["FIBE_MCP_ALLOW_LOCAL_ACCESS"] = "1"
	return provider.MergeEnv(os.Environ(), overrides)
}

func (d *FibeMCPDaemonService) spawnAndWait(
	ctx context.Context,
	entry *MCPServerEntry,
	listenAddr string,
	timeout time.Duration,
) (*daemonProcess, string, int, bool) {
	command := entry.Command
	if command == "" {
		command = "fibe"
	}
	baseArgs := entry.Args
	if len(baseArgs) == 0 {
		baseArgs = []string{"mcp", "serve"}
	}
	args := BuildStreamableHTTPDaemonArgs(baseArgs, listenAddr)

	cmd := exec.Command(command, args...)
	cmd.Env = d.buildEnv(entry)
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		d.log.Warn(fmt.Sprintf("Failed to create stderr pipe for persistent Fibe MCP HTTP daemon; falling back to stdio: %s", err.Error()))
		return nil, "", 0, false
	}

	if err := cmd.Start(); err != nil {
		d.log.Warn(fmt.Sprintf("Failed to spawn persistent Fibe MCP HTTP daemon; falling back to stdio: %s", err.Error()))
		return nil, "", 0, false
	}

	type listenMatch struct {
		url  string
		port int
	}
	listenCh := make(chan listenMatch, 1)
	proc := &daemonProcess{
		cmd:  cmd,
		done: make(chan struct{}),
	}

	go func() {
		buf := make([]byte, 4096)
		var accum strings.Builder
		matched := false
		for {
			n, readErr := stderrPipe.Read(buf)
			if n > 0 {
				text := string(buf[:n])
				if !matched {
					accum.WriteString(text)
					if m := daemonListeningPattern.FindStringSubmatch(accum.String()); len(m) == 3 {
						matched = true
						port, _ := strconv.Atoi(m[2])
						listenCh <- listenMatch{url: m[1], port: port}
					}
				} else {
					line := strings.TrimSpace(text)
					if line != "" {
						d.log.Debug("[fibe-mcp-daemon] " + line)
					}
				}
			}
			if readErr != nil {
				break
			}
		}
		proc.exitErr = cmd.Wait()
		close(proc.done)
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case m := <-listenCh:
		if d.requireHTTPProbe {
			if err := d.probeURL(ctx, m.url); err != nil {
				d.log.Warn(fmt.Sprintf("Persistent Fibe MCP HTTP daemon failed readiness probe (%s); falling back to stdio", err.Error()))
				terminateDaemonProcess(proc)
				return nil, "", 0, false
			}
		}
		pid := 0
		if cmd.Process != nil {
			pid = cmd.Process.Pid
		}
		d.log.Log(fmt.Sprintf("Persistent Fibe MCP Streamable HTTP daemon listening on %s (PID %d)", m.url, pid))
		return proc, m.url, m.port, true

	case <-proc.done:
		d.log.Warn(fmt.Sprintf("Persistent Fibe MCP HTTP daemon exited before listening (%v); falling back to stdio", proc.exitErr))
		return nil, "", 0, false

	case <-timer.C:
		d.log.Warn("Timed out waiting for persistent Fibe MCP HTTP daemon; falling back to stdio")
		terminateDaemonProcess(proc)
		return nil, "", 0, false

	case <-ctx.Done():
		terminateDaemonProcess(proc)
		return nil, "", 0, false
	}
}

func (d *FibeMCPDaemonService) supervise(ctx context.Context, current *daemonProcess) {
	defer d.wg.Done()

	startedAt := time.Now()

	for {
		var exitErr error
		if d.healthCheckInterval > 0 {
			exitErr = d.waitWithHealthChecks(ctx, current)
		} else {
			select {
			case <-current.done:
				exitErr = current.exitErr
			case <-ctx.Done():
				return
			}
		}

		if ctx.Err() != nil {
			return
		}

		d.mu.Lock()
		if d.stopping {
			d.mu.Unlock()
			return
		}
		if d.proc == current {
			d.proc = nil
		}
		if time.Since(startedAt) >= d.stabilityWindow {
			d.consecutiveFailures = 0
		}
		d.consecutiveFailures++
		failures := d.consecutiveFailures
		entry := cloneMCPEntry(d.sourceEntry)
		prevURL := d.boundURL
		prevPort := d.boundPort
		d.mu.Unlock()

		d.log.Warn(fmt.Sprintf("Persistent Fibe MCP HTTP daemon exited unexpectedly (%v)", exitErr))

		if entry == nil || failures > d.maxConsecutiveRestarts {
			d.log.Error(fmt.Sprintf("Persistent Fibe MCP HTTP daemon exceeded %d consecutive restarts; reverting to stdio", d.maxConsecutiveRestarts))
			d.revertToStdio()
			return
		}

		backoff := d.backoffDelay(failures)
		timer := time.NewTimer(backoff)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return
		}

		if d.isStopping() {
			return
		}

		preferredAddr := "127.0.0.1:0"
		if prevPort > 0 {
			preferredAddr = fmt.Sprintf("127.0.0.1:%d", prevPort)
		}

		nextProc, nextURL, nextPort, ok := d.spawnAndWait(ctx, entry, preferredAddr, d.startupTimeout)
		if !ok && !d.isStopping() && preferredAddr != "127.0.0.1:0" {
			nextProc, nextURL, nextPort, ok = d.spawnAndWait(ctx, entry, "127.0.0.1:0", d.startupTimeout)
		}
		if d.isStopping() || ctx.Err() != nil {
			if ok {
				terminateDaemonProcess(nextProc)
			}
			return
		}
		if !ok {
			d.revertToStdio()
			return
		}

		d.mu.Lock()
		if d.stopping {
			d.mu.Unlock()
			terminateDaemonProcess(nextProc)
			return
		}
		d.proc = nextProc
		d.boundURL = nextURL
		d.boundPort = nextPort
		d.mu.Unlock()

		d.notifyOverride(&MCPServerEntry{ServerURL: nextURL, Type: "http"})
		if nextURL != prevURL {
			d.notifyRewriteConfigs()
		}

		current = nextProc
		startedAt = time.Now()
	}
}

func (d *FibeMCPDaemonService) waitWithHealthChecks(ctx context.Context, current *daemonProcess) error {
	ticker := time.NewTicker(d.healthCheckInterval)
	defer ticker.Stop()

	for {
		select {
		case <-current.done:
			return current.exitErr
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			url := d.URL()
			if url == "" {
				continue
			}
			if err := d.probeURL(ctx, url); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				d.log.Warn(fmt.Sprintf("Persistent Fibe MCP HTTP daemon health probe failed (%s); restarting", err.Error()))
				terminateDaemonProcess(current)
				return err
			}
		}
	}
}

func (d *FibeMCPDaemonService) backoffDelay(failures int) time.Duration {
	if failures <= 1 {
		return d.restartDelay
	}
	delay := d.restartDelay
	for i := 1; i < failures; i++ {
		if delay >= d.maxRestartDelay/2 {
			return d.maxRestartDelay
		}
		delay *= 2
	}
	if delay > d.maxRestartDelay {
		return d.maxRestartDelay
	}
	return delay
}

func (d *FibeMCPDaemonService) isStopping() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.stopping
}

func (d *FibeMCPDaemonService) revertToStdio() {
	d.mu.Lock()
	d.boundURL = ""
	d.boundPort = 0
	d.mu.Unlock()

	d.notifyOverride(nil)
	d.notifyRewriteConfigs()
}

func (d *FibeMCPDaemonService) notifyOverride(override *MCPServerEntry) {
	if d.onOverrideChange != nil {
		d.onOverrideChange(override)
	}
}

func (d *FibeMCPDaemonService) notifyRewriteConfigs() {
	if d.onRewriteConfigs != nil {
		d.onRewriteConfigs()
	}
}

func terminateDaemonProcess(proc *daemonProcess) {
	if proc == nil || proc.cmd == nil || proc.cmd.Process == nil {
		return
	}
	select {
	case <-proc.done:
		return
	default:
	}
	pid := proc.cmd.Process.Pid
	if pid > 0 {
		if err := syscall.Kill(-pid, syscall.SIGTERM); err != nil {
			_ = proc.cmd.Process.Signal(syscall.SIGTERM)
		}
	}
	timer := time.NewTimer(500 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-proc.done:
		return
	case <-timer.C:
		if pid > 0 {
			if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil {
				_ = proc.cmd.Process.Kill()
			}
		}
		<-proc.done
	}
}

func cloneMCPEntry(e *MCPServerEntry) *MCPServerEntry {
	if e == nil {
		return nil
	}
	cp := *e
	if e.Args != nil {
		cp.Args = make([]string, len(e.Args))
		copy(cp.Args, e.Args)
	}
	if e.Env != nil {
		cp.Env = make(map[string]string, len(e.Env))
		for k, v := range e.Env {
			cp.Env[k] = v
		}
	}
	if e.Headers != nil {
		cp.Headers = make(map[string]string, len(e.Headers))
		for k, v := range e.Headers {
			cp.Headers[k] = v
		}
	}
	if e.EnvHeaders != nil {
		cp.EnvHeaders = make(map[string]string, len(e.EnvHeaders))
		for k, v := range e.EnvHeaders {
			cp.EnvHeaders[k] = v
		}
	}
	return &cp
}
