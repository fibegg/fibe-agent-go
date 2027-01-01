package config

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/BurntSushi/toml"
	"github.com/fibegg/fibe-agent-go/internal/logger"
	"golang.org/x/sys/unix"
)

const (
	claudeWorkspaceSubdir        = "claude_workspace"
	cursorWorkspaceSubdir        = "cursor_workspace"
	bundledPlaywrightBrowsersDir = "/usr/local/share/ms-playwright"
	DefaultAskTimeoutMs          = 5 * 60 * 1000 // 5 minutes
)

var (
	mcpLog = logger.New("McpConfigWriter")

	// BuiltinCredentialServers are reserved by the Fibe MCP builder; a supplied full manifest
	// retires their persisted credentials while unrelated on-volume servers stay intact.
	BuiltinCredentialServers = []string{
		"fibe",
		"fibe-gg",
		"fibe-sdk",
		"github",
		"gitea",
	}

	bearerEnvPlaceholderRe = regexp.MustCompile(`^Bearer\s+\$\{env:([A-Za-z_][A-Za-z0-9_]*)\}$`)
	bearerRawPlaceholderRe = regexp.MustCompile(`^Bearer\s+\$\{([A-Za-z_][A-Za-z0-9_]*)\}$`)
	codexHeaderRe          = regexp.MustCompile(`^\[mcp_servers\."((?:[^"\\]|\\.)+)"\]\s*$`)
	tomlBareKeyRe          = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	piEnvVarRe             = regexp.MustCompile(`^[A-Za-z_][A-Za-z_0-9]*$`)

	writeMCPMu             sync.Mutex
	managedOverrideMu      sync.RWMutex
	managedFibeMcpOverride *McpServerEntry
)

// McpServerEntry represents a stdio (Command + Args) or remote HTTP/SSE (ServerURL) MCP server.
type McpServerEntry struct {
	ServerURL         string            `json:"serverUrl,omitempty"`
	AuthHeader        string            `json:"authHeader,omitempty"`
	BearerTokenEnvVar string            `json:"bearerTokenEnvVar,omitempty"`
	Type              string            `json:"type,omitempty"`
	Command           string            `json:"command,omitempty"`
	Args              []string          `json:"args,omitempty"`
	Env               map[string]string `json:"env,omitempty"`
	Headers           map[string]string `json:"headers,omitempty"`
	EnvHeaders        map[string]string `json:"envHeaders,omitempty"`
}

func cloneMcpEntry(e McpServerEntry) McpServerEntry {
	cp := e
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
	return cp
}

// SetManagedFibeMcpOverride registers or clears a runtime override for the built-in `fibe` MCP server
// (used by FibeMcpDaemonService to point provider configs at the persistent loopback Streamable HTTP daemon).
func SetManagedFibeMcpOverride(entry *McpServerEntry) {
	managedOverrideMu.Lock()
	defer managedOverrideMu.Unlock()
	if entry == nil {
		managedFibeMcpOverride = nil
		return
	}
	cp := cloneMcpEntry(*entry)
	managedFibeMcpOverride = &cp
}

func getManagedFibeMcpOverride() *McpServerEntry {
	managedOverrideMu.RLock()
	defer managedOverrideMu.RUnlock()
	if managedFibeMcpOverride == nil {
		return nil
	}
	cp := cloneMcpEntry(*managedFibeMcpOverride)
	return &cp
}

func mcpHomeDir() string {
	if h, ok := os.LookupEnv("HOME"); ok {
		return h
	}
	return "/home/node"
}

func mcpSessionDir() string {
	return os.Getenv("SESSION_DIR")
}

func mcpDataDir() string {
	if d, ok := os.LookupEnv("DATA_DIR"); ok {
		return d
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "data"
	}
	return filepath.Join(cwd, "data")
}

func mcpConversationID() string {
	if id := strings.TrimSpace(os.Getenv("FIBE_AGENT_ID")); id != "" {
		return id
	}
	if id := strings.TrimSpace(os.Getenv("CONVERSATION_ID")); id != "" {
		return id
	}
	return "default"
}

func claudeProjectMcpConfigPath() string {
	return filepath.Join(
		mcpDataDir(),
		SanitizeConversationID(mcpConversationID()),
		claudeWorkspaceSubdir,
		".mcp.json",
	)
}

// CursorConfigHome is shared by the Cursor CLI processes in this Agent.
// Unlike the working directory it is independent of the current conversation.
func CursorConfigHome() string {
	if dir := os.Getenv("CURSOR_CONFIG_HOME"); dir != "" {
		return dir
	}
	if dir := mcpSessionDir(); dir != "" {
		return dir
	}
	if dir := mcpHomeDir(); dir != "" {
		return filepath.Join(dir, ".cursor")
	}
	return "/home/node/.cursor"
}

func cursorMcpConfigPath() string {
	hasConversationID := strings.TrimSpace(os.Getenv("FIBE_AGENT_ID")) != "" ||
		strings.TrimSpace(os.Getenv("CONVERSATION_ID")) != ""
	if !hasConversationID {
		return filepath.Join(CursorConfigHome(), "mcp.json")
	}
	return filepath.Join(
		mcpDataDir(),
		SanitizeConversationID(mcpConversationID()),
		cursorWorkspaceSubdir,
		".cursor",
		"mcp.json",
	)
}

func collectHTTPHeaders(entry McpServerEntry) map[string]string {
	headers := make(map[string]string)
	if entry.AuthHeader != "" {
		headers["Authorization"] = entry.AuthHeader
	}
	for name, value := range entry.Headers {
		headers[name] = value
	}
	for name, variable := range entry.EnvHeaders {
		if value, ok := os.LookupEnv(variable); ok {
			headers[name] = value
		}
	}
	return headers
}

func isNativeStreamableHTTP(entry McpServerEntry) bool {
	return entry.Command == "" && entry.ServerURL != "" && entry.Type == "http"
}

func sortedMapKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func sortedServerKeys(m map[string]McpServerEntry) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func toNativeJSONEntry(entry McpServerEntry) map[string]any {
	if entry.Command != "" {
		args := entry.Args
		if args == nil {
			args = []string{}
		}
		res := map[string]any{
			"command": entry.Command,
			"args":    args,
		}
		if entry.Env != nil {
			res["env"] = entry.Env
		}
		return res
	}

	url := entry.ServerURL
	args := []string{url}
	if entry.ServerURL != "" && !strings.HasPrefix(entry.ServerURL, "https://") {
		args = append(args, "--allow-http")
	}
	if entry.AuthHeader != "" {
		args = append(args, "--header", "Authorization:"+entry.AuthHeader)
	}
	for _, name := range sortedMapKeys(entry.Headers) {
		args = append(args, "--header", name+":"+entry.Headers[name])
	}
	for _, name := range sortedMapKeys(entry.EnvHeaders) {
		if value, ok := os.LookupEnv(entry.EnvHeaders[name]); ok {
			args = append(args, "--header", name+":"+value)
		}
	}
	return map[string]any{
		"command": "mcp-remote-wrapper",
		"args":    args,
	}
}

func toClaudeProjectJSONEntry(entry McpServerEntry) map[string]any {
	if isNativeStreamableHTTP(entry) {
		headers := collectHTTPHeaders(entry)
		res := map[string]any{
			"type": "http",
			"url":  entry.ServerURL,
		}
		if len(headers) > 0 {
			res["headers"] = headers
		}
		return res
	}
	native := toNativeJSONEntry(entry)
	if _, hasCmd := native["command"]; hasCmd {
		typ := entry.Type
		if typ == "" {
			typ = "stdio"
		}
		res := make(map[string]any, len(native)+1)
		res["type"] = typ
		for k, v := range native {
			res[k] = v
		}
		return res
	}
	return native
}

func toGeminiJSONEntry(entry McpServerEntry) map[string]any {
	if isNativeStreamableHTTP(entry) {
		headers := collectHTTPHeaders(entry)
		res := map[string]any{
			"httpUrl": entry.ServerURL,
		}
		if len(headers) > 0 {
			res["headers"] = headers
		}
		return res
	}
	return toNativeJSONEntry(entry)
}

func toCursorJSONEntry(entry McpServerEntry) map[string]any {
	if isNativeStreamableHTTP(entry) {
		headers := collectHTTPHeaders(entry)
		res := map[string]any{
			"url": entry.ServerURL,
		}
		if len(headers) > 0 {
			res["headers"] = headers
		}
		return res
	}
	return toNativeJSONEntry(entry)
}

func toAntigravityJSONEntry(entry McpServerEntry) map[string]any {
	res := make(map[string]any)
	if entry.ServerURL != "" {
		res["serverUrl"] = entry.ServerURL
	}
	if entry.AuthHeader != "" {
		res["authHeader"] = entry.AuthHeader
	}
	if entry.BearerTokenEnvVar != "" {
		res["bearerTokenEnvVar"] = entry.BearerTokenEnvVar
	}
	if entry.Type != "" {
		res["type"] = entry.Type
	}
	if entry.Command != "" {
		res["command"] = entry.Command
	}
	if entry.Args != nil {
		res["args"] = entry.Args
	}
	if entry.Env != nil {
		res["env"] = entry.Env
	}
	return res
}

func escapeTomlString(value string) string {
	r := strings.NewReplacer(
		`\`, `\\`,
		`"`, `\"`,
		"\n", `\n`,
		"\r", `\r`,
		"\t", `\t`,
	)
	return r.Replace(value)
}

func quotedTomlString(value string) string {
	return `"` + escapeTomlString(value) + `"`
}

func codexBearerTokenEnvVar(entry McpServerEntry) string {
	if entry.BearerTokenEnvVar != "" {
		return entry.BearerTokenEnvVar
	}
	if entry.AuthHeader == "" {
		return ""
	}
	if m := bearerEnvPlaceholderRe.FindStringSubmatch(entry.AuthHeader); len(m) == 2 {
		return m[1]
	}
	if m := bearerRawPlaceholderRe.FindStringSubmatch(entry.AuthHeader); len(m) == 2 {
		return m[1]
	}
	return ""
}

func opencodeAuthorizationHeader(entry McpServerEntry) string {
	if entry.BearerTokenEnvVar != "" {
		return "Bearer {env:" + entry.BearerTokenEnvVar + "}"
	}
	if entry.AuthHeader == "" {
		return ""
	}
	if m := bearerEnvPlaceholderRe.FindStringSubmatch(entry.AuthHeader); len(m) == 2 {
		return "Bearer {env:" + m[1] + "}"
	}
	if m := bearerRawPlaceholderRe.FindStringSubmatch(entry.AuthHeader); len(m) == 2 {
		return "Bearer {env:" + m[1] + "}"
	}
	return entry.AuthHeader
}

func stripManagedCodexBlocks(content string, serverNames []string) string {
	if strings.TrimSpace(content) == "" {
		return ""
	}
	names := make(map[string]bool, len(serverNames)*2)
	for _, n := range serverNames {
		names[n] = true
		names[escapeTomlString(n)] = true
	}

	lines := strings.Split(content, "\n")
	kept := make([]string, 0, len(lines))
	skipping := false

	for _, line := range lines {
		if m := codexHeaderRe.FindStringSubmatch(line); len(m) == 2 {
			skipping = names[m[1]]
			if skipping {
				continue
			}
		} else if skipping && strings.HasPrefix(line, "[") {
			skipping = false
		}

		if !skipping {
			kept = append(kept, line)
		}
	}

	return strings.TrimSpace(strings.Join(kept, "\n"))
}

func tomlEnvKey(k string) string {
	if tomlBareKeyRe.MatchString(k) {
		return k
	}
	return quotedTomlString(k)
}

func toTomlBlock(name string, entry McpServerEntry) string {
	if entry.Command != "" {
		quotedArgs := make([]string, 0, len(entry.Args))
		for _, a := range entry.Args {
			quotedArgs = append(quotedArgs, quotedTomlString(a))
		}
		lines := []string{
			fmt.Sprintf(`[mcp_servers.%s]`, quotedTomlString(name)),
			`type = "stdio"`,
			fmt.Sprintf(`command = %s`, quotedTomlString(entry.Command)),
			fmt.Sprintf(`args = [%s]`, strings.Join(quotedArgs, ", ")),
		}
		if name == "fibe-local" {
			lines = append(lines, `env_vars = ["FIBE_CHAT_CONVERSATION_ID"]`,
				fmt.Sprintf("tool_timeout_sec = %d", localToolTimeoutSec()))
		}
		if len(entry.Env) > 0 {
			keys := sortedMapKeys(entry.Env)
			parts := make([]string, 0, len(keys))
			for _, k := range keys {
				parts = append(parts, fmt.Sprintf("%s = %s", tomlEnvKey(k), quotedTomlString(entry.Env[k])))
			}
			lines = append(lines, fmt.Sprintf("env = { %s }", strings.Join(parts, ", ")))
		}
		return strings.Join(lines, "\n")
	}

	lines := []string{
		fmt.Sprintf(`[mcp_servers.%s]`, quotedTomlString(name)),
		fmt.Sprintf(`url = %s`, quotedTomlString(entry.ServerURL)),
	}
	if bearerVar := codexBearerTokenEnvVar(entry); bearerVar != "" {
		lines = append(lines, fmt.Sprintf(`bearer_token_env_var = %s`, quotedTomlString(bearerVar)))
	}
	if len(entry.Headers) > 0 {
		keys := sortedMapKeys(entry.Headers)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s = %s", quotedTomlString(k), quotedTomlString(entry.Headers[k])))
		}
		lines = append(lines, fmt.Sprintf("http_headers = { %s }", strings.Join(parts, ", ")))
	}
	if len(entry.EnvHeaders) > 0 {
		keys := sortedMapKeys(entry.EnvHeaders)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s = %s", quotedTomlString(k), quotedTomlString(entry.EnvHeaders[k])))
		}
		lines = append(lines, fmt.Sprintf("env_http_headers = { %s }", strings.Join(parts, ", ")))
	}
	return strings.Join(lines, "\n")
}

// Remove an earlier generated Playwright entry when converting a stored
// provider session. Preserve custom commands, arguments and environments.
func generatedPlaywright(value any) bool {
	data, err := json.Marshal(value)
	if err != nil {
		return false
	}
	var entry struct {
		Command          any
		Args             []string
		Env, Environment map[string]string
	}
	if json.Unmarshal(data, &entry) != nil {
		return false
	}
	for _, env := range []map[string]string{entry.Env, entry.Environment} {
		for k, v := range env {
			if k != "PLAYWRIGHT_BROWSERS_PATH" || v != bundledPlaywrightBrowsersDir {
				return false
			}
		}
	}
	cmd, _ := entry.Command.(string)
	if list, ok := entry.Command.([]any); ok && len(list) > 0 {
		cmd, _ = list[0].(string)
		for _, v := range list[1:] {
			arg, _ := v.(string)
			entry.Args = append(entry.Args, arg)
		}
	}
	args := entry.Args
	if len(args) > 0 && args[len(args)-1] == "--no-sandbox" {
		args = args[:len(args)-1]
	}
	if dir := os.Getenv("FIBE_DEFAULT_MCP_BIN_DIR"); dir != "" && cmd == filepath.Join(dir, "playwright-mcp") {
		return len(args) == 0
	}
	return cmd == "npx" && len(args) == 2 && args[0] == "-y" && (args[1] == "@playwright/mcp" || args[1] == "@playwright/mcp@latest")
}

func managedBrowser(servers map[string]McpServerEntry) bool {
	return servers["fibe-local"].Env["FIBE_MANAGED_BROWSER"] == "1"
}

func mergeMcpServers(existing any, incoming map[string]any, fullManifest bool, servers map[string]McpServerEntry) map[string]any {
	retained := make(map[string]any)
	if existingMap, ok := existing.(map[string]any); ok && existingMap != nil {
		for k, v := range existingMap {
			retained[k] = v
		}
	}
	if fullManifest {
		for _, name := range BuiltinCredentialServers {
			delete(retained, name)
		}
	}
	if managedBrowser(servers) && generatedPlaywright(retained["playwright"]) {
		delete(retained, "playwright")
	}
	for k, v := range incoming {
		retained[k] = v
	}
	return retained
}

func readJSONObjectBestEffort(p string) map[string]any {
	data, err := os.ReadFile(p)
	if err != nil {
		return map[string]any{}
	}
	parsed, err := decodeJSONAny(data)
	if err != nil {
		return map[string]any{}
	}
	if obj, ok := parsed.(map[string]any); ok && obj != nil {
		return obj
	}
	return map[string]any{}
}

func writeIndentedJSONFile(p string, payload map[string]any) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	b, err := marshalJSONIndent(payload)
	if err != nil {
		return err
	}
	return writePrivateConfig(p, string(b))
}

type providerWriterFunc func(servers map[string]McpServerEntry, fullManifest bool) error

var providerWriters = map[string]providerWriterFunc{
	"gemini":       writeGeminiMcpConfig,
	"antigravity":  writeAntigravityMcpConfig,
	"claude-code":  writeClaudeCodeMcpConfig,
	"openai-codex": writeCodexMcpConfig,
	"pi":           writePiMcpConfig,
	"opencode":     writeOpencodeMcpConfig,
	"cursor":       writeCursorMcpConfig,
}

func writeGeminiMcpConfig(servers map[string]McpServerEntry, fullManifest bool) error {
	dir := mcpSessionDir()
	if dir == "" {
		dir = filepath.Join(mcpHomeDir(), ".gemini")
	}
	configPath := filepath.Join(dir, "settings.json")
	existing := readJSONObjectBestEffort(configPath)

	nativeServers := make(map[string]any, len(servers))
	for name, entry := range servers {
		nativeServers[name] = toGeminiJSONEntry(entry)
	}
	existing["mcpServers"] = mergeMcpServers(existing["mcpServers"], nativeServers, fullManifest, servers)
	if err := writeIndentedJSONFile(configPath, existing); err != nil {
		return err
	}
	mcpLog.Log(fmt.Sprintf("Wrote Gemini MCP config to %s", configPath))
	return nil
}

func writeAntigravityMcpConfig(servers map[string]McpServerEntry, fullManifest bool) error {
	dir := mcpSessionDir()
	if dir == "" {
		dir = filepath.Join(mcpHomeDir(), ".gemini")
	}
	configPath := filepath.Join(dir, "config", "mcp_config.json")
	existing := readJSONObjectBestEffort(configPath)

	nativeServers := make(map[string]any, len(servers))
	for name, entry := range servers {
		nativeServers[name] = toAntigravityJSONEntry(entry)
	}
	existing["mcpServers"] = mergeMcpServers(existing["mcpServers"], nativeServers, fullManifest, servers)
	if err := writeIndentedJSONFile(configPath, existing); err != nil {
		return err
	}
	mcpLog.Log(fmt.Sprintf("Wrote Antigravity MCP config to %s", configPath))
	return nil
}

func writeClaudeCodeMcpConfig(servers map[string]McpServerEntry, fullManifest bool) error {
	nativeServers := make(map[string]any, len(servers))
	projectServers := make(map[string]any, len(servers))
	for name, entry := range servers {
		if isNativeStreamableHTTP(entry) {
			httpEntry := toClaudeProjectJSONEntry(entry)
			nativeServers[name] = httpEntry
			projectServers[name] = httpEntry
		} else {
			nativeServers[name] = toNativeJSONEntry(entry)
			projectServers[name] = toClaudeProjectJSONEntry(entry)
		}
	}

	projectPath := claudeProjectMcpConfigPath()
	projectExisting := readJSONObjectBestEffort(projectPath)
	projectExisting["mcpServers"] = mergeMcpServers(projectExisting["mcpServers"], projectServers, fullManifest, servers)
	if err := writeIndentedJSONFile(projectPath, projectExisting); err != nil {
		return err
	}
	mcpLog.Log(fmt.Sprintf("Wrote Claude project MCP config to %s", projectPath))

	settingsDir := mcpSessionDir()
	if settingsDir == "" {
		settingsDir = filepath.Join(mcpHomeDir(), ".claude")
	}
	settingsPath := filepath.Join(settingsDir, "settings.json")
	settingsExisting := readJSONObjectBestEffort(settingsPath)
	settingsExisting["mcpServers"] = mergeMcpServers(settingsExisting["mcpServers"], nativeServers, fullManifest, servers)
	if err := writeIndentedJSONFile(settingsPath, settingsExisting); err != nil {
		return err
	}
	mcpLog.Log(fmt.Sprintf("Wrote Claude MCP config to %s", settingsPath))
	return nil
}

func writeCodexMcpConfig(servers map[string]McpServerEntry, fullManifest bool) error {
	dir := mcpSessionDir()
	if dir == "" {
		dir = filepath.Join(mcpHomeDir(), ".codex")
	}
	configPath := filepath.Join(dir, "config.toml")
	existingContent := ""
	if data, err := os.ReadFile(configPath); err == nil {
		existingContent = string(data)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}

	keys := sortedServerKeys(servers)
	for _, name := range keys {
		entry := servers[name]
		if entry.ServerURL != "" && entry.AuthHeader != "" && codexBearerTokenEnvVar(entry) == "" {
			mcpLog.Warn(fmt.Sprintf(
				`Codex MCP server "%s" uses authHeader, but Codex only supports bearer_token_env_var for remote servers; skipping auth header`,
				name,
			))
		}
	}

	namesToStrip := make([]string, 0, len(keys)+len(BuiltinCredentialServers))
	namesToStrip = append(namesToStrip, keys...)
	if fullManifest {
		namesToStrip = append(namesToStrip, BuiltinCredentialServers...)
	}
	if managedBrowser(servers) {
		var prior struct {
			MCP map[string]any `toml:"mcp_servers"`
		}
		if _, err := toml.Decode(existingContent, &prior); err == nil && generatedPlaywright(prior.MCP["playwright"]) {
			namesToStrip = append(namesToStrip, "playwright")
		}
	}
	cleaned := stripManagedCodexBlocks(existingContent, namesToStrip)

	blocks := make([]string, 0, len(keys))
	for _, name := range keys {
		blocks = append(blocks, toTomlBlock(name, servers[name]))
	}
	tomlBlocks := strings.Join(blocks, "\n\n")

	var finalContent string
	if cleaned != "" {
		finalContent = cleaned + "\n\n" + tomlBlocks + "\n"
	} else {
		finalContent = tomlBlocks + "\n"
	}
	if err := writePrivateConfig(configPath, finalContent); err != nil {
		return err
	}
	mcpLog.Log(fmt.Sprintf("Wrote Codex MCP config (TOML) to %s", configPath))
	return nil
}

func parseAskTimeoutMs() int {
	raw := strings.TrimSpace(os.Getenv("ASK_USER_TIMEOUT_MS"))
	if raw == "" {
		return DefaultAskTimeoutMs
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 || n > math.MaxInt-10_000 {
		return DefaultAskTimeoutMs
	}
	return n
}

// Keep the tool transport open through the full operator response window,
// including time to send the answer or the Agent's own timeout response.
func localToolTimeoutMs() int {
	return parseAskTimeoutMs() + 10_000
}

func localToolTimeoutSec() int {
	return int(math.Ceil(float64(localToolTimeoutMs()) / 1000))
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func piLiteralMap(values map[string]string) map[string]string {
	out := make(map[string]string, len(values))
	for k, v := range values {
		out[k] = PiLiteral(v)
	}
	return out
}

func writePiMcpConfig(servers map[string]McpServerEntry, fullManifest bool) error {
	file := filepath.Join(PiAgentDir(), "mcp.json")
	cfg, err := ReadPiConfig(file)
	if err != nil {
		return err
	}

	native := make(map[string]any, len(servers))

	for name, entry := range servers {
		local := name == "fibe-local"
		if entry.Command != "" {
			env := piLiteralMap(entry.Env)
			docker := entry.Command == "uvx" &&
				len(entry.Args) > 0 &&
				entry.Args[0] == "mcp-server-docker" &&
				fileExists("/usr/local/bin/mcp-server-docker")
			if local {
				// One config file, resolved in the child of the owning conversation.
				env["CONVERSATION_ID"] = "$FIBE_CHAT_CONVERSATION_ID"
				env["FIBE_CHAT_CONVERSATION_ID"] = "$FIBE_CHAT_CONVERSATION_ID"
			}
			cmd := entry.Command
			args := entry.Args
			if docker {
				cmd = "/usr/local/bin/mcp-server-docker"
				args = entry.Args[1:]
			}
			if args == nil {
				args = []string{}
			}
			item := map[string]any{
				"command":  cmd,
				"args":     args,
				"env":      env,
				"exposure": "direct",
			}
			if local {
				item["timeout"] = localToolTimeoutSec()
			}
			native[name] = item
			continue
		}

		if entry.Type == "sse" {
			item := toNativeJSONEntry(entry)
			item["exposure"] = "direct"
			native[name] = item
			continue
		}

		headers := piLiteralMap(collectHTTPHeaders(entry))
		if entry.BearerTokenEnvVar != "" && piEnvVarRe.MatchString(entry.BearerTokenEnvVar) {
			headers["Authorization"] = "Bearer $" + entry.BearerTokenEnvVar
		}
		native[name] = map[string]any{
			"url":      entry.ServerURL,
			"headers":  headers,
			"exposure": "direct",
		}
	}

	cfg["mcpServers"] = mergeMcpServers(cfg["mcpServers"], native, fullManifest, servers)
	encoded, err := marshalJSON(cfg)
	if err != nil {
		return err
	}
	return WritePiFile(file, string(encoded))
}

func writeOpencodeMcpConfig(servers map[string]McpServerEntry, fullManifest bool) error {
	existing := jsonRecordFromAny(os.Getenv("OPENCODE_CONFIG_CONTENT"))

	nativeServers := make(map[string]any, len(servers))
	for name, entry := range servers {
		if entry.Command != "" {
			cmd := make([]string, 0, 1+len(entry.Args))
			cmd = append(cmd, entry.Command)
			cmd = append(cmd, entry.Args...)
			item := map[string]any{
				"type":    "local",
				"enabled": true,
				"command": cmd,
			}
			if name == "fibe-local" {
				item["timeout"] = localToolTimeoutMs()
			}
			if entry.Env != nil {
				item["environment"] = entry.Env
			}
			nativeServers[name] = item
		} else if entry.ServerURL != "" {
			auth := opencodeAuthorizationHeader(entry)
			headers := make(map[string]string, len(entry.Headers)+len(entry.EnvHeaders)+1)
			for k, v := range entry.Headers {
				headers[k] = v
			}
			for k, variable := range entry.EnvHeaders {
				if val, ok := os.LookupEnv(variable); ok {
					headers[k] = val
				}
			}
			if auth != "" {
				headers["Authorization"] = auth
			}
			item := map[string]any{
				"type":    "remote",
				"enabled": true,
				"url":     entry.ServerURL,
			}
			if len(headers) > 0 {
				item["headers"] = headers
			}
			nativeServers[name] = item
		}
	}

	existing["mcp"] = mergeMcpServers(existing["mcp"], nativeServers, fullManifest, servers)
	encoded, err := marshalJSON(existing)
	if err != nil {
		return err
	}
	_ = os.Setenv("OPENCODE_CONFIG_CONTENT", string(encoded))
	mcpLog.Log("Injected MCP servers into OPENCODE_CONFIG_CONTENT env var")
	return nil
}

func writeCursorMcpConfig(servers map[string]McpServerEntry, fullManifest bool) error {
	// Continue managing the existing default project config. Publish only
	// managed entries to the Agent's session home so other conversations
	// receive tools without inheriting project-specific additions.
	configPath := cursorMcpConfigPath()
	paths := []string{configPath}
	homePath := filepath.Join(CursorConfigHome(), "mcp.json")
	if strings.TrimSpace(os.Getenv("FIBE_AGENT_ID")) != "" && homePath != configPath {
		paths = append(paths, homePath)
	}
	for _, filename := range paths {
		existing := make(map[string]any)
		raw, err := os.ReadFile(filename)
		if err == nil {
			if err := json.Unmarshal(raw, &existing); err != nil || existing == nil {
				return fmt.Errorf("invalid Cursor MCP configuration in %s", filename)
			}
		} else if !os.IsNotExist(err) {
			return err
		}
		nativeServers := make(map[string]any, len(servers))
		for name, entry := range servers {
			nativeServers[name] = toCursorJSONEntry(entry)
		}
		existing["mcpServers"] = mergeMcpServers(existing["mcpServers"], nativeServers, fullManifest, servers)
		encoded, err := marshalJSONIndent(existing)
		if err != nil {
			return err
		}
		if err := writePrivateConfig(filename, string(encoded)); err != nil {
			return err
		}
		mcpLog.Log(fmt.Sprintf("Wrote Cursor MCP config to %s", filename))
	}
	return nil
}

type defaultNpmMcpServer struct {
	packageName string
	binary      string
}

var defaultNpmMcpServers = map[string]defaultNpmMcpServer{
	"context7":   {packageName: "@upstash/context7-mcp", binary: "context7-mcp"},
	"playwright": {packageName: "@playwright/mcp", binary: "playwright-mcp"},
}

func isExecutableFile(p string) bool {
	info, err := os.Stat(p)
	if err != nil || info.IsDir() {
		return false
	}
	return unix.Access(p, unix.X_OK) == nil
}

func useBundledDefaultMcpServers(servers map[string]McpServerEntry) map[string]McpServerEntry {
	binDir := os.Getenv("FIBE_DEFAULT_MCP_BIN_DIR")
	if binDir == "" {
		return servers
	}

	result := make(map[string]McpServerEntry, len(servers))
	for k, v := range servers {
		result[k] = cloneMcpEntry(v)
	}

	for name, def := range defaultNpmMcpServers {
		entry, exists := servers[name]
		if !exists || entry.Command != "npx" || len(entry.Args) < 2 {
			continue
		}
		yes, spec := entry.Args[0], entry.Args[1]
		if yes != "-y" || (spec != def.packageName && spec != def.packageName+"@latest") {
			continue
		}
		command := filepath.Join(binDir, def.binary)
		if !isExecutableFile(command) {
			mcpLog.Warn(fmt.Sprintf("Bundled MCP server %s is unavailable or not executable; %s uses npx", command, name))
			continue
		}
		next := cloneMcpEntry(entry)
		next.Command = command
		next.Args = append([]string{}, entry.Args[2:]...)
		if name == "playwright" {
			env := make(map[string]string, len(entry.Env)+1)
			env["PLAYWRIGHT_BROWSERS_PATH"] = bundledPlaywrightBrowsersDir
			for k, v := range entry.Env {
				env[k] = v
			}
			next.Env = env
		}
		result[name] = next
	}
	return result
}

func isPlaywrightMcp(entry McpServerEntry) bool {
	if entry.Command == "" {
		return false
	}
	base := entry.Command
	if idx := strings.LastIndexAny(base, `/\`); idx >= 0 {
		base = base[idx+1:]
	}
	if base == "playwright-mcp" || base == "mcp-server-playwright" {
		return true
	}
	for _, arg := range entry.Args {
		if arg == "@playwright/mcp" || strings.HasPrefix(arg, "@playwright/mcp@") {
			return true
		}
	}
	return false
}

func withPlaywrightSandboxDefault(servers map[string]McpServerEntry) map[string]McpServerEntry {
	result := make(map[string]McpServerEntry, len(servers))
	for name, entry := range servers {
		cp := cloneMcpEntry(entry)
		if !isPlaywrightMcp(cp) {
			result[name] = cp
			continue
		}
		chosen := false
		for _, arg := range cp.Args {
			if arg == "--sandbox" || arg == "--no-sandbox" {
				chosen = true
				break
			}
		}
		if !chosen && cp.Env != nil {
			if _, ok := cp.Env["PLAYWRIGHT_MCP_SANDBOX"]; ok {
				chosen = true
			}
		}
		if !chosen {
			cp.Args = append(cp.Args, "--no-sandbox")
		}
		result[name] = cp
	}
	return result
}

func parseServersFromJSON(raw string) (map[string]McpServerEntry, bool, bool) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &top); err != nil || top == nil {
		return nil, false, false
	}

	if mcpServersRaw, exists := top["mcpServers"]; exists {
		var nested map[string]McpServerEntry
		if err := json.Unmarshal(mcpServersRaw, &nested); err == nil && nested != nil {
			return nested, true, true
		}
	}

	// Legacy single-server format: treat it as the built-in Fibe MCP.
	if serverURLRaw, exists := top["serverUrl"]; exists {
		var urlStr string
		if err := json.Unmarshal(serverURLRaw, &urlStr); err == nil && urlStr != "" {
			var entry McpServerEntry
			if err := json.Unmarshal([]byte(raw), &entry); err == nil {
				return map[string]McpServerEntry{"fibe": entry}, false, true
			}
		}
	}

	return nil, false, false
}

// WriteMcpConfig writes provider MCP configuration from MCP_CONFIG_JSON,
// with any supplied extraServers taking priority.
func WriteMcpConfig(extraServers ...map[string]McpServerEntry) {
	writeMCPMu.Lock()
	defer writeMCPMu.Unlock()
	rawProvider := os.Getenv("AGENT_PROVIDER")
	if rawProvider == "" {
		rawProvider = "claude-code"
	}
	provider := strings.ReplaceAll(rawProvider, "_", "-")

	writer, ok := providerWriters[provider]
	if !ok {
		mcpLog.Warn(fmt.Sprintf("No MCP config writer for provider: %s (raw: %s)", provider, rawProvider))
		return
	}

	allServers := make(map[string]McpServerEntry)
	fullManifest := false

	if mcpRaw := os.Getenv("MCP_CONFIG_JSON"); mcpRaw != "" {
		servers, isFull, parsed := parseServersFromJSON(mcpRaw)
		if parsed {
			for k, v := range servers {
				allServers[k] = cloneMcpEntry(v)
			}
			fullManifest = isFull
		} else {
			mcpLog.Warn("MCP_CONFIG_JSON could not be parsed")
		}
	}

	if override := getManagedFibeMcpOverride(); override != nil {
		if _, hasFibe := allServers["fibe"]; hasFibe {
			allServers["fibe"] = *override
		}
	}

	for _, extra := range extraServers {
		for k, v := range extra {
			allServers[k] = cloneMcpEntry(v)
		}
	}

	if len(allServers) == 0 && !fullManifest {
		mcpLog.Log("No MCP servers configured: skipping config write")
		return
	}

	// Keep explicit user MCP servers. The stock launch would open a different
	// profile and bypass human handoff in managed browser sessions.
	if managedBrowser(allServers) {
		if p, ok := allServers["playwright"]; ok && p.Command == "npx" && len(p.Args) == 2 && p.Args[0] == "-y" && (p.Args[1] == "@playwright/mcp" || p.Args[1] == "@playwright/mcp@latest") && len(p.Env) == 0 {
			delete(allServers, "playwright")
		}
	}
	prepared := withPlaywrightSandboxDefault(useBundledDefaultMcpServers(allServers))
	if err := writer(prepared, fullManifest); err != nil {
		mcpLog.Error(fmt.Sprintf("Failed to write MCP config: %v", err))
	}
}
