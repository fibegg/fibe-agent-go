package opencode

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/fibegg/fibe-agent-go/internal/provider"
	"github.com/fibegg/fibe-agent-go/internal/types"
)

const (
	opencodeWorkspaceSubdir           = "opencode_workspace"
	sessionMarkerFile                 = ".opencode_session"
	opencodeConfigFile                = "opencode.json"
	dockerMCPBinary                   = "/usr/local/bin/mcp-server-docker"
	opencodePluginPackage             = "@opencode-ai/plugin"
	opencodeAppServerRequestTimeout   = 120 * time.Second
	opencodeAppServerTurnTimeout      = 60 * time.Second
	opencodeAppServerTurnTimeoutEnv   = "OPENCODE_APP_SERVER_TURN_TIMEOUT_MS"
	opencodeAppServerEventLogLimit    = 5
	opencodeAppServerRecentEventLimit = 12
	opencodeListModelsTimeout         = 15 * time.Second
	opencodeSessionActionTimeout      = 180 * time.Second
	opencodeAppServerStartupTimeout   = 20 * time.Second
	opencodePostStepFinishIdleDelay   = 1500 * time.Millisecond
	opencodeNoRequestTimeout          = time.Duration(math.MaxInt64)
)

const yoloConfigJSON = `{
  "$schema": "https://opencode.ai/config.json",
  "permission": "allow",
  "autoupdate": false,
  "share": "disabled",
  "snapshot": false
}`

var (
	apiKeyEnvVars = []string{
		"ANTHROPIC_API_KEY",
		"OPENAI_API_KEY",
		"GEMINI_API_KEY",
		"GOOGLE_GENERATIVE_AI_API_KEY",
		"GOOGLE_API_KEY",
		"OPENROUTER_API_KEY",
		"DEEPSEEK_API_KEY",
	}

	storedProvidersOrder = []string{
		"openrouter",
		"anthropic",
		"openai",
		"gemini",
		"deepseek",
		"custom-openai-compatible",
		"custom-anthropic",
		"custom-gemini",
	}

	storedProviderEnvKeys = map[string][]string{
		"openrouter":               {"OPENROUTER_API_KEY"},
		"anthropic":                {"ANTHROPIC_API_KEY"},
		"openai":                   {"OPENAI_API_KEY"},
		"gemini":                   {"GEMINI_API_KEY", "GOOGLE_GENERATIVE_AI_API_KEY", "GOOGLE_API_KEY"},
		"deepseek":                 {"DEEPSEEK_API_KEY"},
		"custom-openai-compatible": {"OPENAI_API_KEY"},
		"custom-anthropic":         {"ANTHROPIC_API_KEY"},
		"custom-gemini":            {"GEMINI_API_KEY", "GOOGLE_GENERATIVE_AI_API_KEY", "GOOGLE_API_KEY"},
	}

	opencodeProviderIDs = map[string]string{
		"openrouter":               "openrouter",
		"anthropic":                "anthropic",
		"openai":                   "openai",
		"gemini":                   "google",
		"deepseek":                 "deepseek",
		"custom-openai-compatible": "openai",
		"custom-anthropic":         "anthropic",
		"custom-gemini":            "google",
	}

	opencodeProviderArgsConfig = provider.ProviderArgsConfig{
		DefaultArgs: []provider.ArgEntry{
			{Flag: "--thinking", Value: true},
		},
		BlockedArgs: []provider.ArgEntry{
			{Flag: "--format", Value: "json"},
		},
	}

	opencodeSessionPermissionAllowAll = []map[string]string{
		{"permission": "*", "pattern": "*", "action": "allow"},
	}

	yoloEnv = map[string]string{
		"OPENCODE_DISABLE_AUTOUPDATE":      "1",
		"OPENCODE_DISABLE_DEFAULT_PLUGINS": "1",
		"OPENCODE_DISABLE_MODELS_FETCH":    "1",
		"OPENCODE_DISABLE_LSP_DOWNLOAD":    "1",
		"OPENCODE_DISABLE_PRUNE":           "1",
	}

	yoloConfigMap = map[string]any{
		"permission": "allow",
		"autoupdate": false,
		"share":      "disabled",
		"snapshot":   false,
	}

	ansiCSIRe           = regexp.MustCompile(`\x1b\[[0-9;]*[a-zA-Z]`)
	modelListLineRe     = regexp.MustCompile(`^[a-z0-9_.-]+/\S+$`)
	envRefRe            = regexp.MustCompile(`(?i)^\{env:([A-Z0-9_]+)\}$`)
	modeBlockRe         = regexp.MustCompile(`(?s)\[MODE\].*?\[/MODE\]`)
	multiSpaceRe        = regexp.MustCompile(`\s+`)
	timeoutMsgRe        = regexp.MustCompile(`(?i)\b(?:timed out|timeout)\b`)
	abortMsgRe          = regexp.MustCompile(`(?i)\babort(?:ed)?\b`)
	promptAsync404MsgRe = regexp.MustCompile(`(?i)\b404\b|\bnot found\b`)
)

// OpenCodeAppServerTurnTimeoutError represents a startup, connect, POST, or turn-idle timeout.
type OpenCodeAppServerTurnTimeoutError struct {
	Msg string
}

func (e *OpenCodeAppServerTurnTimeoutError) Error() string { return e.Msg }

var _ provider.Strategy = (*OpencodeStrategy)(nil)

func getOpencodeCommand() string {
	if v := strings.TrimSpace(os.Getenv("OPENCODE_BIN")); v != "" {
		return v
	}
	return "opencode"
}

func opencodeDataDir() string {
	if v := os.Getenv("SESSION_DIR"); v != "" {
		return v
	}
	home := os.Getenv("HOME")
	if home == "" {
		home = "/home/node"
	}
	return filepath.Join(home, ".local", "share", "opencode")
}

func opencodeAuthFile() string {
	return filepath.Join(opencodeDataDir(), "auth.json")
}

func hasEnvAPIKey() bool {
	for _, k := range apiKeyEnvVars {
		if strings.TrimSpace(os.Getenv(k)) != "" {
			return true
		}
	}
	return false
}

func useAppServerTransport() bool {
	explicit := strings.ToLower(strings.TrimSpace(os.Getenv("OPENCODE_AGENT_TRANSPORT")))
	switch explicit {
	case "run", "cli":
		return false
	case "app-server", "appserver":
		return true
	}
	flag := strings.ToLower(strings.TrimSpace(os.Getenv("OPENCODE_USE_APP_SERVER")))
	switch flag {
	case "1", "true", "yes":
		return true
	case "0", "false", "no":
		return false
	}
	return true
}

// BuildOpencodeRunArgs builds CLI arguments for `opencode run`, placing `--` immediately before the prompt.
func BuildOpencodeRunArgs(effectivePrompt string, modelArgs []string, sessionID string) []string {
	args := []string{"run"}
	if sessionID == "legacy" {
		args = append(args, "--continue")
	} else if sessionID != "" {
		args = append(args, "--session", sessionID)
	}
	args = append(args, modelArgs...)
	args = append(args, provider.BuildProviderArgs(opencodeProviderArgsConfig)...)
	args = append(args, "--", effectivePrompt)
	return args
}

// ResolveOpencodeAppServerTurnTimeout returns the configured app-server turn timeout or the 60s default.
func ResolveOpencodeAppServerTurnTimeout() time.Duration {
	raw := strings.TrimSpace(os.Getenv(opencodeAppServerTurnTimeoutEnv))
	if raw == "" {
		return opencodeAppServerTurnTimeout
	}
	parsed, err := strconv.Atoi(raw)
	if err != nil || parsed <= 0 {
		return opencodeAppServerTurnTimeout
	}
	return time.Duration(parsed) * time.Millisecond
}

type parsedModel struct {
	ProviderID string `json:"providerID"`
	ModelID    string `json:"modelID"`
}

func parseOpencodeModel(model string) *parsedModel {
	if model == "" || model == "undefined" {
		return nil
	}
	slash := strings.IndexByte(model, '/')
	if slash <= 0 || slash == len(model)-1 {
		return nil
	}
	return &parsedModel{
		ProviderID: model[:slash],
		ModelID:    model[slash+1:],
	}
}

func normalizeStoredProvider(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "custom-openai" {
		return "custom-openai-compatible"
	}
	for _, p := range storedProvidersOrder {
		if trimmed == p {
			return p
		}
	}
	return "openrouter"
}

type storedAuth struct {
	apiKey   string
	provider string
	baseURL  string
}

func envSliceToMap(envSlice []string) map[string]string {
	m := make(map[string]string, len(envSlice))
	for _, kv := range envSlice {
		if eq := strings.IndexByte(kv, '='); eq > 0 {
			m[kv[:eq]] = kv[eq+1:]
		}
	}
	return m
}

func envMapToSlice(envMap map[string]string) []string {
	keys := make([]string, 0, len(envMap))
	for k := range envMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+envMap[k])
	}
	return out
}

func pathExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// OpencodeConfigInstallDirs lists the config directories OpenCode 1.18+ installs dependencies into,
// bounded upward by the workspace `.git` directory.
func OpencodeConfigInstallDirs(workspaceDir string, envMap map[string]string) []string {
	if envMap == nil {
		envMap = envSliceToMap(os.Environ())
	}
	home := envMap["HOME"]
	if home == "" {
		if h, err := os.UserHomeDir(); err == nil {
			home = h
		}
	}
	xdgConfig := envMap["XDG_CONFIG_HOME"]
	if xdgConfig == "" {
		xdgConfig = filepath.Join(home, ".config")
	}

	seen := make(map[string]bool)
	var dirs []string
	add := func(d string) {
		if d != "" && !seen[d] {
			seen[d] = true
			dirs = append(dirs, d)
		}
	}

	add(filepath.Join(xdgConfig, "opencode"))
	if envMap["OPENCODE_DISABLE_PROJECT_CONFIG"] == "" {
		absWS, err := filepath.Abs(workspaceDir)
		if err != nil {
			absWS = workspaceDir
		}
		for dir := absWS; ; dir = filepath.Dir(dir) {
			if pathExists(filepath.Join(dir, ".opencode")) {
				add(filepath.Join(dir, ".opencode"))
			}
			parent := filepath.Dir(dir)
			if pathExists(filepath.Join(dir, ".git")) || dir == parent {
				break
			}
		}
	}
	if home != "" && pathExists(filepath.Join(home, ".opencode")) {
		add(filepath.Join(home, ".opencode"))
	}
	if cfgDir := envMap["OPENCODE_CONFIG_DIR"]; cfgDir != "" {
		if absCfg, err := filepath.Abs(cfgDir); err == nil {
			add(absCfg)
		} else {
			add(cfgDir)
		}
	}
	return dirs
}

func readJSONRecord(filePath string) (map[string]any, bool, bool) {
	// Returns (record, exists, valid)
	raw, err := os.ReadFile(filePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, true
		}
		return nil, true, false
	}
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, true, false
	}
	m, ok := parsed.(map[string]any)
	if !ok || m == nil {
		return nil, true, false
	}
	return m, true, true
}

func isDirWritable(dir string) bool {
	f, err := os.CreateTemp(dir, ".fibe-write-check-*")
	if err != nil {
		return false
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return true
}

// SettleOpencodeConfigDirDependencies marks a Fibe-owned config directory's `@opencode-ai/plugin`
// dependency as settled so OpenCode 1.18+ skips its in-process Arborist npm install (OOM guard).
// Returns whether the directory was modified.
func SettleOpencodeConfigDirDependencies(dir string) bool {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false
	}
	if !isDirWritable(dir) {
		return false
	}

	manifest, manifestExists, manifestValid := readJSONRecord(filepath.Join(dir, "package.json"))
	if manifestExists && !manifestValid {
		return false
	}
	declared := make(map[string]bool)
	if manifest != nil {
		for _, field := range []string{"dependencies", "devDependencies", "peerDependencies", "optionalDependencies"} {
			if deps, ok := manifest[field].(map[string]any); ok {
				for name := range deps {
					declared[name] = true
				}
			}
		}
	}
	delete(declared, opencodePluginPackage)
	if len(declared) > 0 {
		return false
	}

	lockPath := filepath.Join(dir, "package-lock.json")
	lock, lockExists, lockValid := readJSONRecord(lockPath)
	if lockExists && !lockValid {
		return false
	}

	packages := map[string]any{}
	if lock != nil {
		if p, ok := lock["packages"].(map[string]any); ok && p != nil {
			for k, v := range p {
				packages[k] = v
			}
		}
	}
	root := map[string]any{}
	if r, ok := packages[""].(map[string]any); ok && r != nil {
		for k, v := range r {
			root[k] = v
		}
	}
	rootDeps := map[string]any{}
	if rd, ok := root["dependencies"].(map[string]any); ok && rd != nil {
		for k, v := range rd {
			rootDeps[k] = v
		}
	}

	changed := false
	nodeModulesPath := filepath.Join(dir, "node_modules")
	if !pathExists(nodeModulesPath) {
		if err := os.MkdirAll(nodeModulesPath, 0o755); err != nil {
			return false
		}
		changed = true
	}

	if _, hasPlugin := rootDeps[opencodePluginPackage]; !hasPlugin {
		rootDeps[opencodePluginPackage] = "*"
		root["dependencies"] = rootDeps
		packages[""] = root

		next := map[string]any{
			"lockfileVersion": 3,
			"requires":        true,
		}
		for k, v := range lock {
			next[k] = v
		}
		next["packages"] = packages

		b, err := json.MarshalIndent(next, "", "  ")
		if err != nil {
			return changed
		}
		b = append(b, '\n')
		if err := os.WriteFile(lockPath, b, 0o644); err != nil {
			return changed
		}
		changed = true
	}
	return changed
}

func appServerFingerprint(cwd, model string, env map[string]string) string {
	home := env["HOME"]
	if home == "" {
		home = "/home/node"
	}
	xdgConfig := env["XDG_CONFIG_HOME"]
	if xdgConfig == "" {
		xdgConfig = filepath.Join(home, ".config")
	}
	xdgData := env["XDG_DATA_HOME"]
	if xdgData == "" {
		xdgData = filepath.Join(home, ".local", "share")
	}
	userConfig := filepath.Join(xdgConfig, "opencode")
	userData := filepath.Join(xdgData, "opencode")

	fileSet := make(map[string]bool)
	addFile := func(p string) {
		if p != "" {
			fileSet[p] = true
		}
	}
	addFile(opencodeAuthFile())
	addFile(filepath.Join(userData, "auth.json"))
	addFile(filepath.Join(userData, "mcp-auth.json"))
	addFile(filepath.Join(userConfig, "config.json"))

	configDirs := []string{userConfig}
	if d := env["OPENCODE_CONFIG_DIR"]; d != "" {
		configDirs = append(configDirs, d)
	}
	absCwd, err := filepath.Abs(cwd)
	if err != nil {
		absCwd = cwd
	}
	for dir := absCwd; dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		configDirs = append(configDirs, dir, filepath.Join(dir, ".opencode"))
	}
	for _, dir := range configDirs {
		if dir == "" {
			continue
		}
		resolvedDir := dir
		if !filepath.IsAbs(resolvedDir) {
			resolvedDir = filepath.Join(absCwd, resolvedDir)
		}
		addFile(filepath.Join(resolvedDir, opencodeConfigFile))
		addFile(filepath.Join(resolvedDir, "opencode.jsonc"))
	}
	if cfg := env["OPENCODE_CONFIG"]; cfg != "" {
		if !filepath.IsAbs(cfg) {
			cfg = filepath.Join(absCwd, cfg)
		}
		addFile(cfg)
	}

	envKeys := make([]string, 0, len(env))
	for k := range env {
		envKeys = append(envKeys, k)
	}
	sort.Strings(envKeys)
	sortedEnv := make([][2]string, 0, len(envKeys))
	for _, k := range envKeys {
		sortedEnv = append(sortedEnv, [2]string{k, env[k]})
	}

	h := sha256.New()
	headerBytes, _ := json.Marshal([]any{cwd, model, sortedEnv})
	h.Write(headerBytes)

	files := make([]string, 0, len(fileSet))
	for f := range fileSet {
		files = append(files, f)
	}
	sort.Strings(files)
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		fh := sha256.Sum256(raw)
		entryBytes, _ := json.Marshal([]string{f, hex.EncodeToString(fh[:])})
		h.Write(entryBytes)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func mergeRecords(base, patch map[string]any) map[string]any {
	merged := make(map[string]any, len(base)+len(patch))
	for k, v := range base {
		merged[k] = v
	}
	for k, pv := range patch {
		bv, hasBase := merged[k]
		bm, baseIsMap := bv.(map[string]any)
		pm, patchIsMap := pv.(map[string]any)
		if hasBase && baseIsMap && bm != nil && patchIsMap && pm != nil {
			merged[k] = mergeRecords(bm, pm)
		} else {
			merged[k] = pv
		}
	}
	return merged
}

func readConfigContent(env map[string]string) map[string]any {
	raw := env["OPENCODE_CONFIG_CONTENT"]
	if raw == "" {
		return map[string]any{}
	}
	var parsed any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return map[string]any{}
	}
	if m, ok := parsed.(map[string]any); ok && m != nil {
		return m
	}
	return map[string]any{}
}

func mergeConfigContent(env map[string]string, patch map[string]any) {
	merged := mergeRecords(readConfigContent(env), patch)
	if b, err := json.Marshal(merged); err == nil {
		env["OPENCODE_CONFIG_CONTENT"] = string(b)
	}
}

func useInstalledDockerMCP(env map[string]string) {
	if !pathExists(dockerMCPBinary) {
		return
	}
	cfg := readConfigContent(env)
	mcpMap, ok := cfg["mcp"].(map[string]any)
	if !ok || mcpMap == nil {
		return
	}
	for _, v := range mcpMap {
		srv, ok := v.(map[string]any)
		if !ok || srv == nil || srv["type"] != "local" {
			continue
		}
		cmdSlice, ok := srv["command"].([]any)
		if !ok || len(cmdSlice) < 2 {
			continue
		}
		c0, _ := cmdSlice[0].(string)
		c1, _ := cmdSlice[1].(string)
		if c0 == "uvx" && c1 == "mcp-server-docker" {
			nextCmd := make([]any, 0, len(cmdSlice)-1)
			nextCmd = append(nextCmd, dockerMCPBinary)
			nextCmd = append(nextCmd, cmdSlice[2:]...)
			srv["command"] = nextCmd
		}
	}
	if b, err := json.Marshal(cfg); err == nil {
		env["OPENCODE_CONFIG_CONTENT"] = string(b)
	}
}

func errorObjectMessage(v any) string {
	switch val := v.(type) {
	case nil:
		return ""
	case error:
		return val.Error()
	case string:
		return val
	case map[string]any:
		if s, ok := val["message"].(string); ok && s != "" {
			return s
		}
		if s, ok := val["name"].(string); ok && s != "" {
			return s
		}
		if data, ok := val["data"].(map[string]any); ok {
			if s, ok := data["message"].(string); ok && s != "" {
				return s
			}
		}
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func errorDetectionText(v any) string {
	msg := errorObjectMessage(v)
	if _, isErr := v.(error); !isErr {
		if _, isStr := v.(string); !isStr && v != nil {
			if b, err := json.Marshal(v); err == nil {
				return msg + "\n" + string(b)
			}
		}
	}
	return msg
}

func isAbortError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return true
	}
	return abortMsgRe.MatchString(err.Error())
}

func sliceRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

// --- OpenCode HTTP+SSE wire structs ---

type openCodeSession struct {
	ID    string `json:"id"`
	Title string `json:"title,omitempty"`
}

type openCodeTokensPayload struct {
	Input  *float64 `json:"input,omitempty"`
	Output *float64 `json:"output,omitempty"`
	Total  *float64 `json:"total,omitempty"`
	Cache  *struct {
		Read  *float64 `json:"read,omitempty"`
		Write *float64 `json:"write,omitempty"`
	} `json:"cache,omitempty"`
}

type openCodeMessage struct {
	Structured    any             `json:"structured,omitempty"`
	HasStructured bool            `json:"-"`
	ID            string          `json:"id"`
	SessionID     string          `json:"sessionID"`
	ParentID      string          `json:"parentID,omitempty"`
	Role          string          `json:"role"`
	Cost          *float64        `json:"cost,omitempty"`
	Tokens        json.RawMessage `json:"tokens,omitempty"`
	Error         any             `json:"error,omitempty"`
	HasError      bool            `json:"-"`
}

func decodeOpenCodeMessage(raw json.RawMessage) (*openCodeMessage, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return nil, false
	}
	var m openCodeMessage
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		return nil, false
	}
	if s, ok := fields["structured"]; ok && len(s) > 0 {
		m.HasStructured = true
	}
	if e, ok := fields["error"]; ok && len(e) > 0 && string(e) != "null" {
		m.HasError = true
	}
	return &m, true
}

type openCodePartState struct {
	Status   string          `json:"status,omitempty"`
	Input    any             `json:"input,omitempty"`
	Output   any             `json:"output,omitempty"`
	Error    any             `json:"error,omitempty"`
	Title    string          `json:"title,omitempty"`
	Metadata any             `json:"metadata,omitempty"`
	Raw      json.RawMessage `json:"-"`
}

type openCodePart struct {
	ID        string             `json:"id"`
	SessionID string             `json:"sessionID"`
	MessageID string             `json:"messageID"`
	Type      string             `json:"type"`
	Reason    string             `json:"reason,omitempty"`
	Cost      *float64           `json:"cost,omitempty"`
	Text      string             `json:"text,omitempty"`
	Tool      string             `json:"tool,omitempty"`
	CallID    string             `json:"callID,omitempty"`
	StateRaw  json.RawMessage    `json:"state,omitempty"`
	State     *openCodePartState `json:"-"`
	Tokens    json.RawMessage    `json:"tokens,omitempty"`
	Raw       json.RawMessage    `json:"-"`
}

func decodeOpenCodePart(raw json.RawMessage) (*openCodePart, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, false
	}
	var p openCodePart
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, false
	}
	p.Raw = append(json.RawMessage(nil), raw...)
	if len(p.StateRaw) > 0 && string(p.StateRaw) != "null" {
		var st openCodePartState
		if json.Unmarshal(p.StateRaw, &st) == nil {
			st.Raw = p.StateRaw
			p.State = &st
		}
	}
	return &p, true
}

type openCodeMessageResponse struct {
	Info  *openCodeMessage
	Parts []*openCodePart
}

func decodeOpenCodeMessageResponse(raw json.RawMessage) *openCodeMessageResponse {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	var env struct {
		Info  json.RawMessage   `json:"info"`
		Parts []json.RawMessage `json:"parts"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil
	}
	info, _ := decodeOpenCodeMessage(env.Info)
	parts := make([]*openCodePart, 0, len(env.Parts))
	for _, pr := range env.Parts {
		if p, ok := decodeOpenCodePart(pr); ok {
			parts = append(parts, p)
		}
	}
	if info == nil && len(parts) == 0 {
		return nil
	}
	return &openCodeMessageResponse{Info: info, Parts: parts}
}

type openCodeEvent struct {
	Type       string          `json:"type"`
	Properties json.RawMessage `json:"properties"`
}

type openCodeEventProps struct {
	Todos     any             `json:"todos"`
	ID        string          `json:"id"`
	Questions any             `json:"questions"`
	RequestID string          `json:"requestID"`
	SessionID string          `json:"sessionID"`
	MessageID string          `json:"messageID"`
	PartID    string          `json:"partID"`
	Field     string          `json:"field"`
	Delta     string          `json:"delta"`
	Part      json.RawMessage `json:"part"`
	Info      json.RawMessage `json:"info"`
	Status    *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"status"`
	Error any `json:"error"`
}

type turnSignalResult struct {
	signal string // "visible_output" | "idle"
	err    error
}

type stepUsageEntry struct {
	messageID string
	usage     *types.SessionUsageMetrics
}

type openCodeEventState struct {
	mu     sync.Mutex
	emitMu sync.Mutex

	questions           map[string]context.CancelFunc
	runningTools        map[string]bool
	progressCh          chan struct{}
	structuredOutput    any
	hasStructuredOutput bool
	usageByMessage      map[string]*types.SessionUsageMetrics
	usageByStep         map[string]stepUsageEntry
	sessionID           string
	startedAt           time.Time
	promptText          string
	providerID          string
	modelID             string
	resolvedModel       string
	onChunk             func(string)
	callbacks           *provider.StreamingCallbacks
	errorResult         string
	reasoningOpen       bool
	hasVisibleOutput    bool
	idle                bool
	turnDone            bool
	idleDone            bool
	turnCh              chan turnSignalResult
	idleCh              chan error
	processOutputBuffer string
	eventTypes          []string
	recentEventTypes    []string
	eventCount          int
	postStepIdleTimer   *time.Timer
	retireAfterTurn     bool
	messagePostStarted  bool
	idleObservedAfter   bool
	currentTurnObserved bool
	currentUserMsgID    string
	preCurrentTurnIDs   map[string]bool
	postStartMsgIDs     map[string]bool
	currentAssistantIDs map[string]bool
	assistantByParent   map[string]map[string]bool
	textPartsByMsgID    map[string]*openCodePart
	textByPartID        map[string]string
	rawTextByPartID     map[string]string
	partTypeByID        map[string]string
	emittedToolByPartID map[string]string
	messageRoleByID     map[string]string
}

func newOpenCodeEventState(
	turn resolvedAppServerTurn,
	promptText string,
	onChunk func(string),
	callbacks *provider.StreamingCallbacks,
) *openCodeEventState {
	return &openCodeEventState{
		questions:           make(map[string]context.CancelFunc),
		runningTools:        make(map[string]bool),
		progressCh:          make(chan struct{}, 1),
		usageByMessage:      make(map[string]*types.SessionUsageMetrics),
		usageByStep:         make(map[string]stepUsageEntry),
		startedAt:           time.Now(),
		promptText:          promptText,
		providerID:          turn.providerID,
		modelID:             turn.modelID,
		resolvedModel:       turn.resolvedModel,
		onChunk:             onChunk,
		callbacks:           callbacks,
		turnCh:              make(chan turnSignalResult, 1),
		idleCh:              make(chan error, 1),
		preCurrentTurnIDs:   make(map[string]bool),
		postStartMsgIDs:     make(map[string]bool),
		currentAssistantIDs: make(map[string]bool),
		assistantByParent:   make(map[string]map[string]bool),
		textPartsByMsgID:    make(map[string]*openCodePart),
		textByPartID:        make(map[string]string),
		rawTextByPartID:     make(map[string]string),
		partTypeByID:        make(map[string]string),
		emittedToolByPartID: make(map[string]string),
		messageRoleByID:     make(map[string]string),
	}
}

func (st *openCodeEventState) signalProgress() {
	select {
	case st.progressCh <- struct{}{}:
	default:
	}
}

// isWaiting reports whether the turn waits for something that can be silent for long: an answer or a tool.
func (st *openCodeEventState) isWaiting() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return len(st.questions) > 0 || len(st.runningTools) > 0
}

// silenceTimer fires when a turn sent nothing for timeout. It stands still while the turn waits.
type silenceTimer struct {
	state   *openCodeEventState
	timeout time.Duration
	timer   *time.Timer
	C       <-chan time.Time
}

// restart must follow every signal on progressCh.
func (t *silenceTimer) restart() {
	t.stop()
	if !t.state.isWaiting() {
		t.timer = time.NewTimer(t.timeout)
		t.C = t.timer.C
	}
}

func (t *silenceTimer) stop() {
	if t.timer != nil {
		t.timer.Stop()
	}
	t.timer, t.C = nil, nil
}

func (st *openCodeEventState) resolveTurnLocked(signal string) {
	if st.turnDone {
		return
	}
	st.turnDone = true
	select {
	case st.turnCh <- turnSignalResult{signal: signal}:
	default:
	}
}

func (st *openCodeEventState) rejectTurnLocked(err error) {
	if st.turnDone {
		return
	}
	st.turnDone = true
	select {
	case st.turnCh <- turnSignalResult{err: err}:
	default:
	}
}

func (st *openCodeEventState) resolveIdleLocked() {
	if st.postStepIdleTimer != nil {
		st.postStepIdleTimer.Stop()
		st.postStepIdleTimer = nil
	}
	if st.idleDone {
		return
	}
	st.idleDone = true
	select {
	case st.idleCh <- nil:
	default:
	}
}

func (st *openCodeEventState) rejectIdleLocked(err error) {
	if st.postStepIdleTimer != nil {
		st.postStepIdleTimer.Stop()
		st.postStepIdleTimer = nil
	}
	if st.idleDone {
		return
	}
	st.idleDone = true
	select {
	case st.idleCh <- err:
	default:
	}
}

func (st *openCodeEventState) rejectBoth(err error) {
	st.mu.Lock()
	st.rejectTurnLocked(err)
	st.rejectIdleLocked(err)
	st.mu.Unlock()
}

type resolvedAppServerTurn struct {
	resolvedModel string
	providerID    string
	modelID       string
}

// OpencodeStrategy implements provider.Strategy for OpenCode via warm HTTP+SSE app-server and `opencode run` fallback.
type OpencodeStrategy struct {
	provider.BaseCLI
	paths                    *provider.ConversationPaths
	appServer                *OpencodeAppServer
	stopAuthenticatedServers func()

	mu                    sync.Mutex
	currentConnection     provider.AuthConnection
	activeAppServer       *HTTPAppServerProcess
	activeAppServerState  *openCodeEventState
	activeAppServerSessID string
	activeSSECancel       context.CancelFunc
	activePromptCancel    context.CancelFunc
	appServerAbortDone    chan struct{}
}

// NewOpencodeStrategy constructs a new OpencodeStrategy.
// Pass a shared per-conversation OpencodeAppServer and shutdown callback from the registry, or nil for standalone use.
func NewOpencodeStrategy(
	dataDir provider.ConversationDataDirProvider,
	appServer *OpencodeAppServer,
	stopAuthenticatedServers func(),
) *OpencodeStrategy {
	cwd, err := os.Getwd()
	if err != nil {
		cwd = "."
	}
	if appServer == nil {
		appServer = NewOpencodeAppServer()
	}
	s := &OpencodeStrategy{
		BaseCLI: provider.NewBaseCLI("OpencodeStrategy", false, dataDir),
		paths: provider.NewConversationPaths(provider.ConversationPathsOptions{
			ConversationDataDir:  dataDir,
			WorkspaceSubdir:      opencodeWorkspaceSubdir,
			FallbackWorkspaceDir: filepath.Join(cwd, "playground"),
			SessionMarkerFile:    sessionMarkerFile,
		}),
		appServer: appServer,
	}
	if stopAuthenticatedServers != nil {
		s.stopAuthenticatedServers = stopAuthenticatedServers
	} else {
		s.stopAuthenticatedServers = func() { s.Shutdown() }
	}
	return s
}

func (s *OpencodeStrategy) GetWorkingDir() string {
	return s.paths.GetWorkspaceDir()
}

func (s *OpencodeStrategy) PrepareWorkingDir() {
	s.paths.PrepareWorkspace()
}

// HasNativeSessionSupport is false when the next turn starts a new session, so the history is added to the prompt.
func (s *OpencodeStrategy) HasNativeSessionSupport() bool {
	if useAppServerTransport() {
		return s.SessionReady()
	}
	return s.readStoredSession() != ""
}

func (s *OpencodeStrategy) SessionReady() bool {
	return useAppServerTransport() && strings.HasPrefix(s.readStoredSession(), "ses_")
}

func (s *OpencodeStrategy) AdoptSession(id string) error {
	return s.writeStoredSession(id)
}

func (s *OpencodeStrategy) SupportsStructuredOutput() bool {
	return useAppServerTransport()
}

// Shutdown stops the warm OpencodeAppServer associated with this strategy.
func (s *OpencodeStrategy) Shutdown() {
	s.appServer.Stop()
}

func (s *OpencodeStrategy) readStoredSession() string {
	return s.paths.ReadSessionMarker()
}

func (s *OpencodeStrategy) writeStoredSession(sessionID string) error {
	return s.paths.WriteSessionMarker(sessionID)
}

func (s *OpencodeStrategy) clearStoredSession() {
	_ = s.paths.ClearSessionMarker()
}

func (s *OpencodeStrategy) ClearSession() error {
	s.ConsumePendingMessages()
	return s.paths.ClearSessionMarker()
}

func (s *OpencodeStrategy) ForkSession(ctx context.Context, model string) (string, error) {
	return s.sessionAction(ctx, "fork", model)
}

func (s *OpencodeStrategy) CompactSession(ctx context.Context, model string) error {
	_, err := s.sessionAction(ctx, "summarize", model)
	return err
}

func (s *OpencodeStrategy) sessionAction(ctx context.Context, action, model string) (string, error) {
	id := s.readStoredSession()
	if !s.SessionReady() || id == "" {
		return "", errors.New("No OpenCode session")
	}
	s.appServer.Stop()
	server := s.createAppServer(s.GetWorkingDir(), s.buildOpencodeEnv())
	defer server.Close()

	if err := server.Start(ctx); err != nil {
		return "", err
	}
	turn := s.resolveAppServerTurn(model)
	var body any
	if action == "fork" {
		body = map[string]any{}
	} else {
		body = map[string]any{
			"providerID": turn.providerID,
			"modelID":    turn.modelID,
			"auto":       false,
		}
	}
	raw, _, err := server.DoJSON(ctx, "/session/"+url.PathEscape(id)+"/"+action, JSONRequestOptions{
		Method:  http.MethodPost,
		Query:   s.appServerQuery(),
		Timeout: opencodeSessionActionTimeout,
		Body:    body,
		HasBody: true,
	})
	if err != nil {
		return "", err
	}
	if action == "summarize" {
		var ok bool
		if json.Unmarshal(raw, &ok) == nil && ok {
			return id, nil
		}
		return "", errors.New("OpenCode session action failed")
	}
	var sess openCodeSession
	if json.Unmarshal(raw, &sess) == nil && strings.HasPrefix(sess.ID, "ses_") && sess.ID != id {
		return sess.ID, nil
	}
	return "", errors.New("OpenCode session action failed")
}

func (s *OpencodeStrategy) ProviderUsageCredentialFiles() []string {
	if os.Getenv("SESSION_DIR") == "" {
		if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" {
			return []string{filepath.Join(xdg, "opencode", "auth.json"), opencodeAuthFile()}
		}
	}
	return []string{opencodeAuthFile()}
}

func (s *OpencodeStrategy) readNativeProviderAuth() map[string]any {
	for _, file := range s.ProviderUsageCredentialFiles() {
		raw, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		var parsed any
		if json.Unmarshal(raw, &parsed) == nil {
			return provider.AsRecord(parsed)
		}
	}
	return map[string]any{}
}

func (s *OpencodeStrategy) getStoredAuth() *storedAuth {
	raw, err := os.ReadFile(opencodeAuthFile())
	if err != nil {
		return nil
	}
	var parsed struct {
		APIKey   string `json:"api_key"`
		Provider string `json:"provider"`
		BaseURL  string `json:"base_url"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil
	}
	key := strings.TrimSpace(parsed.APIKey)
	if key == "" {
		return nil
	}
	return &storedAuth{
		apiKey:   key,
		provider: normalizeStoredProvider(parsed.Provider),
		baseURL:  strings.TrimSpace(parsed.BaseURL),
	}
}

func (s *OpencodeStrategy) getStoredAPIKey() string {
	if a := s.getStoredAuth(); a != nil {
		return a.apiKey
	}
	return ""
}

func (s *OpencodeStrategy) hasNativeCredentials() bool {
	raw, err := os.ReadFile(opencodeAuthFile())
	if err != nil {
		return false
	}
	var auth map[string]struct {
		Type    string `json:"type"`
		Key     string `json:"key"`
		Access  string `json:"access"`
		Refresh string `json:"refresh"`
	}
	if err := json.Unmarshal(raw, &auth); err != nil {
		return false
	}
	for _, entry := range auth {
		if entry.Type == "api" && strings.TrimSpace(entry.Key) != "" {
			return true
		}
		if entry.Type == "oauth" && (strings.TrimSpace(entry.Access) != "" || strings.TrimSpace(entry.Refresh) != "") {
			return true
		}
	}
	return false
}

type usageProviderInfo struct {
	id      string
	key     string
	oauth   bool
	baseURL string
}

func (s *OpencodeStrategy) usageProvider(modelProvider string) usageProviderInfo {
	stored := s.getStoredAuth()
	native := s.readNativeProviderAuth()

	enabled := ""
	for _, p := range storedProvidersOrder {
		for _, envName := range storedProviderEnvKeys[p] {
			if strings.TrimSpace(os.Getenv(envName)) != "" {
				enabled = p
				break
			}
		}
		if enabled != "" {
			break
		}
	}

	nativeProvider := ""
	// Deterministic key scan for native credentials
	nativeKeys := make([]string, 0, len(native))
	for k := range native {
		nativeKeys = append(nativeKeys, k)
	}
	sort.Strings(nativeKeys)
	for _, id := range nativeKeys {
		t, _ := provider.AsRecord(native[id])["type"].(string)
		if t == "api" || t == "oauth" {
			nativeProvider = id
			break
		}
	}

	selected := ""
	if modelProvider != "" && modelProvider != "(default)" {
		selected = modelProvider
	} else if stored != nil {
		selected = stored.provider
	} else if enabled != "" {
		selected = enabled
	} else if nativeProvider != "" {
		selected = nativeProvider
	}
	if selected == "" {
		return usageProviderInfo{}
	}

	normalized := selected
	if normalized == "google" {
		normalized = "gemini"
	}
	id := normalized
	if stored != nil && normalized == opencodeProviderIDs[stored.provider] {
		id = stored.provider
	}

	envKey := ""
	for _, envName := range storedProviderEnvKeys[id] {
		if v := strings.TrimSpace(os.Getenv(envName)); v != "" {
			envKey = v
			break
		}
	}

	var authObj any
	if v, ok := native[selected]; ok && v != nil {
		authObj = v
	} else if v, ok := native[id]; ok && v != nil {
		authObj = v
	} else if id == "gemini" {
		authObj = native["google"]
	}
	auth := provider.AsRecord(authObj)

	providersCfg := map[string]any{}
	if rawCfg := os.Getenv("OPENCODE_CONFIG_CONTENT"); rawCfg != "" {
		var parsed map[string]any
		if json.Unmarshal([]byte(rawCfg), &parsed) == nil {
			providersCfg = provider.AsRecord(parsed["provider"])
		}
	}
	configured := provider.AsRecord(provider.AsRecord(firstNonNil(providersCfg[selected], providersCfg[id]))["options"])
	configuredKey, _ := configured["apiKey"].(string)
	configuredKey = strings.TrimSpace(configuredKey)
	explicitKey := ""
	if m := envRefRe.FindStringSubmatch(configuredKey); len(m) >= 2 {
		explicitKey = strings.TrimSpace(os.Getenv(m[1]))
	} else if !strings.HasPrefix(configuredKey, "{") {
		explicitKey = configuredKey
	}

	key := explicitKey
	if key == "" {
		key = envKey
	}
	if key == "" && stored != nil && stored.provider == id {
		key = stored.apiKey
	}
	if key == "" && auth["type"] == "api" {
		if kStr, ok := auth["key"].(string); ok {
			key = strings.TrimSpace(kStr)
		}
	}

	baseURL := ""
	if bu, ok := configured["baseURL"].(string); ok && bu != "" {
		baseURL = bu
	} else if stored != nil && stored.provider == id {
		baseURL = stored.baseURL
	}

	return usageProviderInfo{
		id:      id,
		key:     key,
		oauth:   key == "" && auth["type"] == "oauth",
		baseURL: baseURL,
	}
}

func (s *OpencodeStrategy) passiveUsage(providerID string, usage *types.SessionUsageMetrics) types.ProviderUsageSnapshot {
	info := s.usageProvider(providerID)
	raw := info.key != "" || strings.HasPrefix(info.id, "custom-")
	balanceProvider := info.id == "openrouter" || info.id == "deepseek"
	authMode := "unknown"
	if raw {
		authMode = "api_key"
	} else if info.oauth {
		authMode = "oauth"
	}
	snap := provider.NewUsageSnapshot("opencode", authMode)
	if info.id != "" {
		snap.Subprovider = strPtr(info.id)
	}
	snap.SessionUsage = usage
	snap.Status = "healthy"
	if raw && !balanceProvider {
		snap.Kind = "api_key_usage"
	} else {
		snap.Kind = "status_only"
	}
	return snap
}

func (s *OpencodeStrategy) RefreshProviderUsage(
	ctx context.Context,
	cached *types.ProviderUsageSnapshot,
	refreshCtx *provider.UsageRefreshContext,
) (*types.ProviderUsageSnapshot, error) {
	selected := ""
	if refreshCtx != nil && refreshCtx.Model != "" {
		if pm := parseOpencodeModel(s.resolveModelForAPI(refreshCtx.Model)); pm != nil {
			selected = pm.ProviderID
		}
	}
	if selected == "" && cached != nil && cached.Subprovider != nil {
		selected = *cached.Subprovider
	}
	info := s.usageProvider(selected)

	authMode := "unknown"
	status := "unknown"
	if info.key != "" {
		authMode = "api_key"
		status = "healthy"
	} else if info.oauth {
		authMode = "oauth"
	}
	base := provider.NewUsageSnapshot("opencode", authMode)
	if info.id != "" {
		base.Subprovider = strPtr(info.id)
	}
	base.Status = status

	if info.key == "" || (info.id != "openrouter" && info.id != "deepseek") {
		return &base, nil
	}

	vendorOrigin := "https://api.deepseek.com"
	if info.id == "openrouter" {
		vendorOrigin = "https://openrouter.ai"
	}
	if info.baseURL != "" {
		parsed, err := url.Parse(info.baseURL)
		if err != nil || parsed.Scheme == "" || parsed.Host == "" {
			return &base, nil
		}
		origin := strings.ToLower(parsed.Scheme) + "://" + strings.ToLower(parsed.Host)
		if origin != vendorOrigin {
			return &base, nil
		}
	}

	var balance *types.ProviderUsageSnapshot
	if info.id == "openrouter" {
		balance = RefreshOpenRouterUsage(ctx, info.key)
	} else {
		balance = RefreshDeepseekUsage(ctx, info.key)
	}
	if balance != nil {
		return balance, nil
	}
	if cached != nil && cached.Subprovider != nil && *cached.Subprovider == info.id {
		return cached, nil
	}
	base.Kind = "status_only"
	base.Status = "unknown"
	return &base, nil
}

func (s *OpencodeStrategy) CheckAuthStatus(_ context.Context) (bool, error) {
	return hasEnvAPIKey() || s.getStoredAPIKey() != "" || s.hasNativeCredentials(), nil
}

func (s *OpencodeStrategy) ExecuteAuth(conn provider.AuthConnection) {
	s.mu.Lock()
	s.currentConnection = conn
	s.mu.Unlock()

	if hasEnvAPIKey() || s.getStoredAPIKey() != "" || s.hasNativeCredentials() {
		s.Log.Log("API key found in environment: skipping auth modal")
		conn.SendAuthSuccess()
		return
	}
	conn.SendAuthManualToken()
}

func (s *OpencodeStrategy) SubmitAuthCode(code string) {
	trimmed := strings.TrimSpace(code)
	s.mu.Lock()
	conn := s.currentConnection
	s.mu.Unlock()

	if trimmed != "" {
		dataDir := opencodeDataDir()
		_ = os.MkdirAll(dataDir, 0o755)
		b, _ := json.Marshal(map[string]string{
			"api_key":  trimmed,
			"provider": "openrouter",
		})
		_ = os.WriteFile(opencodeAuthFile(), b, 0o600)
		if conn != nil {
			conn.SendAuthSuccess()
		}
	} else if conn != nil {
		conn.SendAuthStatus("unauthenticated")
	}
}

func (s *OpencodeStrategy) CancelAuth() {
	s.mu.Lock()
	s.currentConnection = nil
	s.mu.Unlock()
}

func (s *OpencodeStrategy) ClearCredentials() {
	_ = os.Remove(opencodeAuthFile())
	if s.stopAuthenticatedServers != nil {
		s.stopAuthenticatedServers()
	}
}

func (s *OpencodeStrategy) ExecuteLogout(conn provider.LogoutConnection) {
	s.ClearCredentials()
	conn.SendLogoutSuccess()
}

func (s *OpencodeStrategy) isOpenRouterActive() bool {
	if strings.TrimSpace(os.Getenv("OPENROUTER_API_KEY")) != "" {
		return true
	}
	if hasEnvAPIKey() {
		return false
	}
	auth := s.getStoredAuth()
	return auth != nil && auth.provider == "openrouter"
}

func (s *OpencodeStrategy) GetModelArgs(model string) []string {
	if model == "" || model == "undefined" {
		return nil
	}
	resolved := model
	if !strings.HasPrefix(resolved, "openrouter/") && s.isOpenRouterActive() {
		resolved = "openrouter/" + resolved
	}
	return []string{"--model", resolved}
}

func (s *OpencodeStrategy) resolveModelForAPI(model string) string {
	args := s.GetModelArgs(model)
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--model" && args[i+1] != "" {
			return args[i+1]
		}
	}
	return model
}

func (s *OpencodeStrategy) resolveAppServerTurn(model string) resolvedAppServerTurn {
	resolved := s.resolveModelForAPI(model)
	pm := parseOpencodeModel(resolved)
	display := "(default)"
	if resolved != "" && resolved != "undefined" {
		display = resolved
	}
	providerID := "(default)"
	modelID := display
	if pm != nil {
		providerID = pm.ProviderID
		modelID = pm.ModelID
	}
	return resolvedAppServerTurn{
		resolvedModel: resolved,
		providerID:    providerID,
		modelID:       modelID,
	}
}

func (s *OpencodeStrategy) buildOpencodeEnv() map[string]string {
	env := envSliceToMap(os.Environ())
	for k, v := range s.GetProviderRuntimeEnv() {
		env[k] = v
	}
	for k, v := range yoloEnv {
		env[k] = v
	}

	if os.Getenv("SESSION_DIR") != "" {
		dataDir, err := filepath.Abs(opencodeDataDir())
		if err != nil {
			dataDir = opencodeDataDir()
		}
		if filepath.Base(dataDir) == "opencode" {
			env["XDG_DATA_HOME"] = filepath.Dir(dataDir)
		} else {
			xdgDir := filepath.Join(dataDir, ".fibe-xdg-data")
			env["XDG_DATA_HOME"] = xdgDir
			_ = os.MkdirAll(xdgDir, 0o755)
			alias := filepath.Join(xdgDir, "opencode")
			if _, err := os.Lstat(alias); os.IsNotExist(err) {
				_ = os.Symlink(dataDir, alias)
			}
		}
	}

	mergeConfigContent(env, yoloConfigMap)

	roles := provider.OpencodeRoles(provider.SubagentModels(env["SUBAGENT_MODELS"]))
	if len(roles) > 0 {
		agentMap := make(map[string]any, len(roles))
		for role, cfg := range roles {
			m := make(map[string]any, len(cfg))
			for k, v := range cfg {
				m[k] = v
			}
			agentMap[role] = m
		}
		mergeConfigContent(env, map[string]any{"agent": agentMap})
	}

	useInstalledDockerMCP(env)

	if auth := s.getStoredAuth(); auth != nil {
		for _, envKey := range storedProviderEnvKeys[auth.provider] {
			if strings.TrimSpace(env[envKey]) == "" {
				env[envKey] = auth.apiKey
			}
		}
		if auth.baseURL != "" {
			mergeConfigContent(env, map[string]any{
				"provider": map[string]any{
					opencodeProviderIDs[auth.provider]: map[string]any{
						"options": map[string]any{
							"baseURL": auth.baseURL,
						},
					},
				},
			})
		}
	}

	return env
}

func (s *OpencodeStrategy) ListModels(ctx context.Context) ([]string, error) {
	runCtx, cancel := context.WithTimeout(ctx, opencodeListModelsTimeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, getOpencodeCommand(), "models", "--refresh")
	cmd.Env = envMapToSlice(s.buildOpencodeEnv())

	out, err := cmd.Output()
	if err != nil {
		if runCtx.Err() != nil {
			s.Log.Warn("opencode models timed out")
		} else {
			s.Log.Warn("opencode models failed: " + err.Error())
		}
		return []string{}, nil
	}

	seen := make(map[string]bool)
	models := make([]string, 0)
	for _, line := range strings.Split(string(out), "\n") {
		cleaned := strings.TrimSpace(ansiCSIRe.ReplaceAllString(line, ""))
		if modelListLineRe.MatchString(cleaned) && !seen[cleaned] {
			seen[cleaned] = true
			models = append(models, cleaned)
		}
	}
	return models, nil
}

func (s *OpencodeStrategy) InterruptAgent() {
	s.MarkStreamInterrupted()

	s.mu.Lock()
	sseCancel := s.activeSSECancel
	promptCancel := s.activePromptCancel
	state := s.activeAppServerState
	srv := s.activeAppServer
	sessionID := s.activeAppServerSessID
	abortAlreadyStarted := s.appServerAbortDone != nil
	var abortCh chan struct{}
	if srv != nil && sessionID != "" && !abortAlreadyStarted {
		abortCh = make(chan struct{})
		s.appServerAbortDone = abortCh
	}
	s.mu.Unlock()

	if sseCancel != nil {
		sseCancel()
	}
	if promptCancel != nil {
		promptCancel()
	}
	if state != nil {
		state.rejectBoth(provider.ErrInterrupted)
	}
	if abortCh != nil {
		go func() {
			defer close(abortCh)
			reqCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, _, _ = srv.DoJSON(reqCtx, "/session/"+url.PathEscape(sessionID)+"/abort", JSONRequestOptions{
				Method:  http.MethodPost,
				Query:   s.appServerQuery(),
				Timeout: 5 * time.Second,
			})
		}()
	} else if srv != nil && sessionID == "" {
		go s.appServer.Stop(srv)
	}

	s.BaseCLI.InterruptAgent()
}

func (s *OpencodeStrategy) SteerAgent(_ context.Context, message string, queueFallback bool, _ bool) (provider.SteerResult, error) {
	trimmed := strings.TrimSpace(message)
	if trimmed == "" {
		return provider.SteerQueued, nil
	}
	// OpenCode cannot steer a turn in flight; queue this for the next prompt without killing the turn.
	if queueFallback {
		s.PushPendingSteer(trimmed)
	}
	return provider.SteerQueued, nil
}

func (s *OpencodeStrategy) ensureYoloConfig(workspaceDir string) {
	configPath := filepath.Join(workspaceDir, opencodeConfigFile)
	if !pathExists(configPath) {
		if err := os.WriteFile(configPath, []byte(yoloConfigJSON), 0o644); err != nil {
			s.Log.Warn("Failed to write opencode.json config: " + err.Error())
		} else {
			s.Log.Log("Wrote yolo opencode.json config")
		}
	}
	s.ensureWorkspaceGitBoundary(workspaceDir)
	s.ensureConfigDirDependenciesSettled(workspaceDir)
}

func (s *OpencodeStrategy) ensureConfigDirDependenciesSettled(workspaceDir string) {
	for _, dir := range OpencodeConfigInstallDirs(workspaceDir, nil) {
		SettleOpencodeConfigDirDependencies(dir)
	}
}

func (s *OpencodeStrategy) ensureWorkspaceGitBoundary(workspaceDir string) {
	absDir, err := filepath.Abs(workspaceDir)
	if err != nil {
		absDir = workspaceDir
	}
	for dir := absDir; dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if pathExists(filepath.Join(dir, ".git")) {
			return
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "init", "-q")
	cmd.Dir = workspaceDir
	if err := cmd.Run(); err != nil {
		s.Log.Warn("Failed to initialize git boundary in OpenCode workspace: " + err.Error())
	}
}

func (s *OpencodeStrategy) ExecutePromptStreaming(
	ctx context.Context,
	prompt string,
	model string,
	onChunk func(chunk string),
	callbacks *provider.StreamingCallbacks,
	systemPrompt string,
	runtimeOpts *provider.RuntimeOptions,
) error {
	if runtimeOpts != nil && runtimeOpts.ResponseFormat != nil && !s.SupportsStructuredOutput() {
		return &types.StructuredOutputError{
			Code:    types.ErrCodeStructuredOutputUnsupported,
			Message: "The active provider or transport does not support responseFormat. Use Claude SDK, Codex app-server, or OpenCode server.",
		}
	}
	if useAppServerTransport() {
		return s.executePromptStreamingAppServer(ctx, prompt, model, onChunk, callbacks, systemPrompt, runtimeOpts)
	}
	s.appServer.Stop()
	return s.executePromptStreamingRun(ctx, prompt, model, onChunk, callbacks, systemPrompt)
}

func (s *OpencodeStrategy) executePromptStreamingRun(
	ctx context.Context,
	prompt string,
	model string,
	onChunk func(chunk string),
	callbacks *provider.StreamingCallbacks,
	systemPrompt string,
) error {
	if s.WasStreamInterrupted() {
		return provider.ErrInterrupted
	}
	workspaceDir := s.GetWorkingDir()
	s.PrepareWorkingDir()
	s.ensureYoloConfig(workspaceDir)

	sessionID := s.readStoredSession()
	effectivePrompt := s.BuildPromptWithPending(prompt, systemPrompt)
	opencodeArgs := BuildOpencodeRunArgs(effectivePrompt, s.GetModelArgs(model), sessionID)
	env := s.buildOpencodeEnv()

	if !hasEnvAPIKey() && s.getStoredAPIKey() == "" && !s.hasNativeCredentials() {
		return errors.New("Not authenticated. Please provide an API key first.")
	}

	displayModel := model
	if displayModel == "" {
		displayModel = "(default)"
	}
	s.Log.Log("Spawning opencode: model=" + displayModel)

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	cmd := provider.NewStreamCommand(runCtx, getOpencodeCommand(), opencodeArgs...)
	cmd.Dir = workspaceDir
	cmd.Env = envMapToSlice(env)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		s.Log.Error("OpenCode process error", map[string]any{"error": err.Error()})
		return err
	}

	s.SetStreamProcess(cmd, cancel)
	defer s.ClearStreamProcess(cmd)

	providerID := ""
	if pm := parseOpencodeModel(s.resolveModelForAPI(model)); pm != nil {
		providerID = pm.ProviderID
	}

	var mu sync.Mutex
	var errorResult strings.Builder
	var turnUsage *types.SessionUsageMetrics
	hasEmittedOutput := false

	readLine := func(line string) {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			return
		}
		var ev struct {
			Type  string `json:"type"`
			Error *struct {
				Name string `json:"name"`
				Data *struct {
					Message string `json:"message"`
				} `json:"data"`
			} `json:"error"`
			Part json.RawMessage `json:"part"`
		}
		if err := json.Unmarshal([]byte(trimmed), &ev); err != nil {
			mu.Lock()
			hasEmittedOutput = true
			mu.Unlock()
			if onChunk != nil {
				onChunk(trimmed)
			}
			return
		}

		switch ev.Type {
		case "text":
			var part struct {
				Text string `json:"text"`
			}
			if json.Unmarshal(ev.Part, &part) == nil && part.Text != "" {
				if strings.TrimSpace(part.Text) != "" {
					mu.Lock()
					hasEmittedOutput = true
					mu.Unlock()
				}
				if onChunk != nil {
					onChunk(part.Text)
				}
			}
		case "tool_call":
			if callbacks != nil && callbacks.OnTool != nil && len(ev.Part) > 0 && string(ev.Part) != "null" {
				var part struct {
					Name    string `json:"name"`
					Path    string `json:"path"`
					Summary string `json:"summary"`
				}
				_ = json.Unmarshal(ev.Part, &part)
				name := part.Name
				if name == "" {
					name = "tool"
				}
				mu.Lock()
				hasEmittedOutput = true
				mu.Unlock()
				callbacks.OnTool(provider.ToolEvent{
					Kind:    "tool_call",
					Name:    name,
					Path:    part.Path,
					Summary: part.Summary,
					Details: string(ev.Part),
				})
			}
		case "step_start":
			mu.Lock()
			hasEmittedOutput = true
			mu.Unlock()
			if callbacks != nil && callbacks.OnReasoningChunk != nil {
				callbacks.OnReasoningChunk("Thinking…\n")
			}
		case "thinking":
			var part struct {
				Text string `json:"text"`
			}
			if json.Unmarshal(ev.Part, &part) == nil && part.Text != "" && callbacks != nil && callbacks.OnReasoningChunk != nil {
				mu.Lock()
				hasEmittedOutput = true
				mu.Unlock()
				callbacks.OnReasoningChunk(part.Text)
			}
		case "step-finish", "step_finish":
			var part struct {
				Tokens any      `json:"tokens"`
				Cost   *float64 `json:"cost"`
			}
			if json.Unmarshal(ev.Part, &part) == nil && (part.Tokens != nil || part.Cost != nil) {
				var costArg any
				if part.Cost != nil {
					costArg = *part.Cost
				}
				mu.Lock()
				turnUsage = provider.AddSessionUsage(turnUsage, OpencodeTokens(part.Tokens, costArg))
				mu.Unlock()
			}
			mu.Lock()
			hasEmittedOutput = true
			mu.Unlock()
			if callbacks != nil && callbacks.OnReasoningEnd != nil {
				callbacks.OnReasoningEnd()
			}
		case "error":
			msg := "Unknown opencode error"
			if ev.Error != nil {
				if ev.Error.Data != nil && ev.Error.Data.Message != "" {
					msg = ev.Error.Data.Message
				} else if ev.Error.Name != "" {
					msg = ev.Error.Name
				}
			}
			mu.Lock()
			errorResult.WriteString(msg)
			mu.Unlock()
			if onChunk != nil {
				onChunk("⚠️ " + msg)
			}
		}
	}

	var ioWg sync.WaitGroup
	ioWg.Add(2)

	go func() {
		defer ioWg.Done()
		reader := bufio.NewReaderSize(stdout, 4096)
		for {
			line, rErr := reader.ReadString('\n')
			if line != "" {
				readLine(line)
			}
			if rErr != nil {
				return
			}
		}
	}()

	go func() {
		defer ioWg.Done()
		buf := make([]byte, 4096)
		for {
			n, rErr := stderr.Read(buf)
			if n > 0 {
				text := ansiCSIRe.ReplaceAllString(string(buf[:n]), "")
				mu.Lock()
				errorResult.WriteString(text)
				mu.Unlock()
				if callbacks != nil && callbacks.OnReasoningChunk != nil {
					callbacks.OnReasoningChunk(text)
				}
			}
			if rErr != nil {
				return
			}
		}
	}()

	ioWg.Wait()
	waitErr := cmd.Wait()

	if turnUsage != nil && callbacks != nil && callbacks.OnProviderUsage != nil {
		callbacks.OnProviderUsage(s.passiveUsage(providerID, turnUsage))
	}
	if callbacks != nil && callbacks.OnReasoningEnd != nil {
		callbacks.OnReasoningEnd()
	}
	if s.WasStreamInterrupted() {
		return provider.ErrInterrupted
	}

	errText := errorResult.String()
	exitCode := 0
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}

	shouldInspectFailure := waitErr != nil || !hasEmittedOutput || strings.TrimSpace(errText) != ""
	if shouldInspectFailure {
		if authErr := types.DetectProviderAuthFailure("OpenCode", errText); authErr != nil {
			return authErr
		}
	}
	if waitErr == nil && !hasEmittedOutput {
		s.clearStoredSession()
		msg := strings.TrimSpace(errText)
		if msg == "" {
			msg = "Agent process completed successfully but returned no output. Session not saved to prevent corruption."
		}
		return errors.New(msg)
	}
	if waitErr != nil {
		if types.IsMissingSessionError(errText) {
			s.clearStoredSession()
		}
		msg := strings.TrimSpace(errText)
		if msg == "" {
			msg = fmt.Sprintf("Process exited with code %d", exitCode)
		}
		return errors.New(msg)
	}
	_ = s.writeStoredSession("legacy")
	return nil
}

// --- HTTP + SSE App-Server Turn Execution ---

type sseStreamHandle struct {
	stop func()
	done <-chan struct{}
}

func (s *OpencodeStrategy) executePromptStreamingAppServer(
	ctx context.Context,
	prompt string,
	model string,
	onChunk func(chunk string),
	callbacks *provider.StreamingCallbacks,
	systemPrompt string,
	runtimeOpts *provider.RuntimeOptions,
) error {
	if s.WasStreamInterrupted() {
		return provider.ErrInterrupted
	}
	s.PrepareWorkingDir()
	workspaceDir := s.GetWorkingDir()
	s.ensureYoloConfig(workspaceDir)

	if !hasEnvAPIKey() && s.getStoredAPIKey() == "" && !s.hasNativeCredentials() {
		return errors.New("Not authenticated. Please provide an API key first.")
	}

	pendingMessages := s.ConsumePendingMessages()
	finalPrompt := prompt
	if pendingMessages != "" {
		finalPrompt = "[Operator Interruption]\n" + pendingMessages + "\n\n" + prompt
	}

	turn := s.resolveAppServerTurn(model)
	turnTimeout := ResolveOpencodeAppServerTurnTimeout()
	env := s.buildOpencodeEnv()
	fingerprint := appServerFingerprint(workspaceDir, turn.resolvedModel, env)
	reusedServer := s.appServer.Reuse(fingerprint)
	initialServer := reusedServer
	if initialServer == nil {
		initialServer = s.createAppServer(workspaceDir, env)
	}

	state := newOpenCodeEventState(turn, finalPrompt, onChunk, callbacks)

	s.mu.Lock()
	s.activeAppServer = initialServer
	s.activeAppServerState = state
	s.activeAppServerSessID = ""
	s.appServerAbortDone = nil
	s.mu.Unlock()

	completed := false
	var eventStream *sseStreamHandle
	var unbindMu sync.Mutex
	unbindAppServerHandlers := func() {}

	bindAppServerHandlers := func(server *HTTPAppServerProcess) {
		unbindMu.Lock()
		unbindAppServerHandlers()
		unsubOut := server.OnOutput(func(out HTTPAppServerOutput) {
			s.handleAppServerOutput(state, out)
		})
		unsubClose := server.OnClose(func() {
			state.mu.Lock()
			buf := state.processOutputBuffer
			state.mu.Unlock()
			err := errors.New(s.withAppServerErrorExcerpt("OpenCode app-server exited during the turn", buf))
			state.rejectBoth(err)
		})
		unbindAppServerHandlers = func() {
			unsubOut()
			unsubClose()
		}
		unbindMu.Unlock()
	}

	bindAppServerHandlers(initialServer)
	existingSessionID := s.readStoredSession()

	defer func() {
		unbindMu.Lock()
		unbindAppServerHandlers()
		unbindMu.Unlock()

		if eventStream != nil {
			eventStream.stop()
			<-eventStream.done
		}

		if callbacks != nil && callbacks.OnProviderUsage != nil {
			state.mu.Lock()
			var usage *types.SessionUsageMetrics
			for id, msgUsage := range state.usageByMessage {
				if s.assistantMessageBelongsToCurrentTurnLocked(state, id) {
					usage = provider.AddSessionUsage(usage, msgUsage)
				}
			}
			for _, step := range state.usageByStep {
				if _, hasMsg := state.usageByMessage[step.messageID]; !hasMsg &&
					s.assistantMessageBelongsToCurrentTurnLocked(state, step.messageID) {
					usage = provider.AddSessionUsage(usage, step.usage)
				}
			}
			provID := state.providerID
			state.mu.Unlock()
			if usage != nil {
				callbacks.OnProviderUsage(s.passiveUsage(provID, usage))
			}
		}

		state.mu.Lock()
		if state.postStepIdleTimer != nil {
			state.postStepIdleTimer.Stop()
			state.postStepIdleTimer = nil
		}
		retire := state.retireAfterTurn
		qCancels := make([]context.CancelFunc, 0, len(state.questions))
		for _, c := range state.questions {
			qCancels = append(qCancels, c)
		}
		state.mu.Unlock()

		for _, c := range qCancels {
			c()
		}

		s.mu.Lock()
		s.activeSSECancel = nil
		s.activePromptCancel = nil
		abortDone := s.appServerAbortDone
		s.appServerAbortDone = nil
		s.activeAppServerSessID = ""
		s.activeAppServerState = nil
		activeSrv := s.activeAppServer
		s.mu.Unlock()

		if abortDone != nil {
			<-abortDone
		}

		if !completed || s.WasStreamInterrupted() || retire {
			target := activeSrv
			if target == nil {
				target = initialServer
			}
			s.appServer.Stop(target)
		}

		s.mu.Lock()
		s.activeAppServer = nil
		s.mu.Unlock()
	}()

	err := func() error {
		if s.WasStreamInterrupted() {
			return provider.ErrInterrupted
		}
		if reusedServer != nil {
			s.logAppServerPhase(state, "reused", "")
		} else {
			s.logAppServerPhase(state, "starting", "")
		}
		if reusedServer == nil {
			s.appServer.Replace(fingerprint, initialServer)
			if err := initialServer.Start(ctx); err != nil {
				msg := err.Error()
				if timeoutMsgRe.MatchString(msg) {
					return &OpenCodeAppServerTurnTimeoutError{
						Msg: fmt.Sprintf("OpenCode app-server startup timed out for %s: %s", s.describeAppServerTurn(state), provider.SanitizeLogValue(msg)),
					}
				}
				return fmt.Errorf("OpenCode app-server startup failed for %s: %s", s.describeAppServerTurn(state), provider.SanitizeLogValue(msg))
			}
			s.logAppServerPhase(state, "started", "")
		}

		activeServer := initialServer
		usingReusedServer := reusedServer != nil

		restartFreshServer := func(phase string, cause error) error {
			s.logAppServerPhase(state, phase, "reason="+provider.SanitizeLogValue(cause.Error()))
			if eventStream != nil {
				eventStream.stop()
				<-eventStream.done
				eventStream = nil
			}
			freshServer := s.createAppServer(workspaceDir, env)
			s.mu.Lock()
			s.activeAppServer = freshServer
			s.mu.Unlock()
			// Unbind old handlers BEFORE stopping old server so its exit does not fail the turn.
			bindAppServerHandlers(freshServer)
			s.appServer.Replace(fingerprint, freshServer)
			if err := freshServer.Start(ctx); err != nil {
				return err
			}
			activeServer = freshServer
			usingReusedServer = false
			s.logAppServerPhase(state, "started", "")
			var err error
			eventStream, err = s.openAppServerEventStream(ctx, activeServer, state, opencodeAppServerRequestTimeout)
			return err
		}

		sseTimeout := opencodeAppServerRequestTimeout
		if usingReusedServer {
			sseTimeout = 3 * time.Second
		}
		var err error
		eventStream, err = s.openAppServerEventStream(ctx, activeServer, state, sseTimeout)
		if err != nil {
			if !usingReusedServer || s.WasStreamInterrupted() {
				return err
			}
			if rErr := restartFreshServer("reused_event_stream_fallback_restart", err); rErr != nil {
				return rErr
			}
		}
		s.logAppServerPhase(state, "event_stream_connected", "")

		sessTimeout := 15 * time.Second
		if usingReusedServer {
			sessTimeout = 5 * time.Second
		}
		sessionID, sessStatus, err := s.ensureAppServerSession(ctx, activeServer, existingSessionID, sessTimeout)
		if err != nil {
			msg := err.Error()
			if !usingReusedServer || s.WasStreamInterrupted() || types.IsMissingSessionError(msg) || sessStatus == http.StatusNotFound || strings.Contains(msg, "404") {
				return err
			}
			if rErr := restartFreshServer("reused_session_check_fallback_restart", err); rErr != nil {
				return rErr
			}
			sessionID, _, err = s.ensureAppServerSession(ctx, activeServer, existingSessionID, 15*time.Second)
			if err != nil {
				return err
			}
		}
		if s.WasStreamInterrupted() {
			return provider.ErrInterrupted
		}

		state.mu.Lock()
		state.sessionID = sessionID
		state.mu.Unlock()
		s.mu.Lock()
		s.activeAppServerSessID = sessionID
		s.mu.Unlock()
		s.logAppServerPhase(state, "session_ready", "")

		s.logAppServerPhase(state, "message_post_start", "")
		response, err := s.postAppServerMessage(ctx, activeServer, state, sessionID, finalPrompt, systemPrompt, runtimeOpts)
		if err != nil {
			return err
		}
		respType := "null"
		partsLen := 0
		if response != nil {
			respType = "json"
			partsLen = len(response.Parts)
		}
		s.logAppServerPhase(state, "message_post_complete", fmt.Sprintf("response=%s parts=%d", respType, partsLen))

		if response != nil {
			if response.Info != nil {
				state.mu.Lock()
				s.markCurrentAssistantMessageLocked(state, response.Info.ID)
				state.mu.Unlock()
			}
			for _, part := range response.Parts {
				s.handleOpenCodePart(state, part)
			}
			s.handleOpenCodeMessageInfo(state, response.Info)

			var shouldEndReasoning bool
			state.mu.Lock()
			if state.idleObservedAfter && !state.idle && (state.hasVisibleOutput || state.hasStructuredOutput) {
				state.idle = true
				shouldEndReasoning = true
				state.resolveIdleLocked()
				state.resolveTurnLocked("idle")
			}
			state.mu.Unlock()
			if shouldEndReasoning {
				s.endReasoning(state)
			}
		}

		state.mu.Lock()
		hasErr := strings.TrimSpace(state.errorResult) != ""
		state.mu.Unlock()
		if response == nil || !hasErr {
			if err := s.waitForAppServerTurnEvents(ctx, state, turnTimeout, true); err != nil {
				return err
			}
		}
		s.endReasoning(state)

		if s.WasStreamInterrupted() {
			return provider.ErrInterrupted
		}

		state.mu.Lock()
		errText := strings.TrimSpace(state.errorResult)
		hasVisible := state.hasVisibleOutput
		structuredVal := state.structuredOutput
		state.mu.Unlock()

		if errText != "" {
			if authErr := types.DetectProviderAuthFailure("OpenCode", errText); authErr != nil {
				return authErr
			}
			return errors.New(errText)
		}
		if !hasVisible {
			s.clearStoredSession()
			return errors.New("Agent process completed successfully but returned no output. Session not saved to prevent corruption.")
		}
		if runtimeOpts != nil && runtimeOpts.ResponseFormat != nil && callbacks != nil && callbacks.OnStructuredOutput != nil {
			callbacks.OnStructuredOutput(structuredVal)
		}
		_ = s.writeStoredSession(sessionID)
		completed = true
		s.logAppServerPhase(state, "turn_complete", "")
		return nil
	}()

	if err != nil {
		if s.WasStreamInterrupted() {
			return provider.ErrInterrupted
		}
		msg := err.Error()
		s.logAppServerPhase(state, "turn_failed", "error="+provider.SanitizeLogValue(msg))
		if authErr := types.DetectProviderAuthFailure("OpenCode", msg); authErr != nil {
			return authErr
		}
		var timeoutErr *OpenCodeAppServerTurnTimeoutError
		state.mu.Lock()
		hasVisible := state.hasVisibleOutput
		state.mu.Unlock()
		if errors.As(err, &timeoutErr) && !hasVisible {
			s.clearStoredSession()
		}
		if existingSessionID != "" && types.IsMissingSessionError(msg) {
			s.clearStoredSession()
		}
		return err
	}
	return nil
}

func (s *OpencodeStrategy) createAppServer(cwd string, env map[string]string) *HTTPAppServerProcess {
	return NewHTTPAppServerProcess(
		getOpencodeCommand(),
		func(port int) []string {
			return []string{
				"serve",
				"--hostname", "127.0.0.1",
				"--port", strconv.Itoa(port),
				"--log-level", "ERROR",
				"--print-logs",
			}
		},
		HTTPAppServerOptions{
			Dir:                   cwd,
			Env:                   envMapToSlice(env),
			Logger:                s.Log,
			HealthPath:            "/global/health",
			TerminateProcessGroup: true,
			StartupTimeout:        opencodeAppServerStartupTimeout,
			RequestTimeout:        opencodeAppServerRequestTimeout,
		},
	)
}

func (s *OpencodeStrategy) appServerQuery() map[string]string {
	return map[string]string{"directory": s.GetWorkingDir()}
}

func (s *OpencodeStrategy) ensureAppServerSession(
	ctx context.Context,
	appServer *HTTPAppServerProcess,
	existingSessionID string,
	timeout time.Duration,
) (string, int, error) {
	if strings.HasPrefix(existingSessionID, "ses_") {
		raw, status, err := appServer.DoJSON(ctx, "/session/"+url.PathEscape(existingSessionID), JSONRequestOptions{
			Method:  http.MethodGet,
			Query:   s.appServerQuery(),
			Timeout: timeout,
		})
		if err != nil {
			msg := err.Error()
			if types.IsMissingSessionError(msg) || status == http.StatusNotFound || strings.Contains(msg, "404") {
				s.clearStoredSession()
			}
			return "", status, err
		}
		var sess openCodeSession
		if err := json.Unmarshal(raw, &sess); err != nil {
			return "", status, err
		}
		return sess.ID, status, nil
	}

	convID := s.ConversationID()
	if convID == "" {
		convID = "conversation"
	}
	raw, status, err := appServer.DoJSON(ctx, "/session", JSONRequestOptions{
		Method:  http.MethodPost,
		Query:   s.appServerQuery(),
		Timeout: timeout,
		Body: map[string]any{
			"title":      "Fibe " + convID,
			"permission": opencodeSessionPermissionAllowAll,
		},
		HasBody: true,
	})
	if err != nil {
		return "", status, err
	}
	var sess openCodeSession
	if err := json.Unmarshal(raw, &sess); err != nil {
		return "", status, err
	}
	_ = s.writeStoredSession(sess.ID)
	return sess.ID, status, nil
}

func (s *OpencodeStrategy) postAppServerMessage(
	ctx context.Context,
	appServer *HTTPAppServerProcess,
	state *openCodeEventState,
	sessionID string,
	prompt string,
	systemPrompt string,
	runtimeOpts *provider.RuntimeOptions,
) (*openCodeMessageResponse, error) {
	postCtx, cancel := context.WithCancel(ctx)
	s.mu.Lock()
	s.activePromptCancel = cancel
	s.mu.Unlock()
	defer func() {
		cancel()
		s.mu.Lock()
		s.activePromptCancel = nil
		s.mu.Unlock()
	}()

	timeout := ResolveOpencodeAppServerTurnTimeout()
	body := map[string]any{
		"parts": []map[string]any{{"type": "text", "text": prompt}},
	}
	if runtimeOpts != nil && runtimeOpts.ResponseFormat != nil {
		body["format"] = runtimeOpts.ResponseFormat
	}
	state.mu.Lock()
	resolvedModel := state.resolvedModel
	state.mu.Unlock()
	if pm := parseOpencodeModel(resolvedModel); pm != nil {
		body["model"] = pm
	}
	if systemPrompt != "" {
		body["system"] = systemPrompt
	}
	if runtimeOpts != nil {
		if variant := types.EffortOverride(runtimeOpts.Effort); variant != "" {
			body["variant"] = variant
		}
	}

	state.mu.Lock()
	state.messagePostStarted = true
	state.mu.Unlock()

	_, status, asyncErr := appServer.DoJSON(postCtx, "/session/"+url.PathEscape(sessionID)+"/prompt_async", JSONRequestOptions{
		Method:  http.MethodPost,
		Query:   s.appServerQuery(),
		Body:    body,
		HasBody: true,
		Timeout: timeout,
	})
	if asyncErr == nil {
		s.logAppServerPhase(state, "prompt_async_accepted", "")
		return nil, nil
	}

	asyncMsg := asyncErr.Error()
	promptAsyncUnsupported := !s.WasStreamInterrupted() &&
		!isAbortError(asyncErr) &&
		!types.IsMissingSessionError(asyncMsg) &&
		(status == http.StatusNotFound || promptAsync404MsgRe.MatchString(asyncMsg))

	if !promptAsyncUnsupported {
		return nil, s.classifyPostError(state, asyncErr, timeout)
	}

	// Fallback to synchronous POST /session/:id/message, racing against idle signal + 150ms grace.
	type msgResult struct {
		raw json.RawMessage
		err error
	}
	respCh := make(chan msgResult, 1)
	go func() {
		raw, _, err := appServer.DoJSON(postCtx, "/session/"+url.PathEscape(sessionID)+"/message", JSONRequestOptions{
			Method:  http.MethodPost,
			Query:   s.appServerQuery(),
			Body:    body,
			HasBody: true,
			Timeout: opencodeNoRequestTimeout,
		})
		respCh <- msgResult{raw: raw, err: err}
	}()

	// This request stays open for the whole turn, so silence ends it and not its age.
	silence := silenceTimer{state: state, timeout: timeout}
	silence.restart()
	defer silence.stop()

	var graceCh <-chan time.Time
	var graceTimer *time.Timer
	defer func() {
		if graceTimer != nil {
			graceTimer.Stop()
		}
	}()

	idleCh := state.idleCh
	for {
		select {
		case res := <-respCh:
			if res.err != nil {
				return nil, s.classifyPostError(state, res.err, timeout)
			}
			return decodeOpenCodeMessageResponse(res.raw), nil

		case <-state.progressCh:
			silence.restart()

		case <-silence.C:
			return nil, s.classifyPostError(state, fmt.Errorf("request timed out after %dms", timeout.Milliseconds()), timeout)

		case idleErr := <-idleCh:
			// Re-publish idle result onto state.idleCh so waitForAppServerTurnEvents sees it if needed,
			// or rely on state.idle / state.errorResult.
			idleCh = nil
			if idleErr != nil {
				cancel()
				return nil, s.classifyPostError(state, idleErr, timeout)
			}
			silence.stop()
			graceTimer = time.NewTimer(150 * time.Millisecond)
			graceCh = graceTimer.C

		case <-graceCh:
			cancel()
			s.logAppServerPhase(state, "message_post_aborted_after_turn_signal", "reason=idle")
			return nil, nil
		}
	}
}

func (s *OpencodeStrategy) classifyPostError(state *openCodeEventState, err error, timeout time.Duration) error {
	if s.WasStreamInterrupted() {
		return provider.ErrInterrupted
	}
	msg := err.Error()
	if isAbortError(err) || timeoutMsgRe.MatchString(msg) {
		s.mu.Lock()
		pCancel := s.activePromptCancel
		sseCancel := s.activeSSECancel
		s.mu.Unlock()
		if pCancel != nil {
			pCancel()
		}
		if sseCancel != nil {
			sseCancel()
		}
		events := s.describeAppServerEvents(state)
		state.mu.Lock()
		hasVisible := state.hasVisibleOutput
		state.mu.Unlock()
		detail := provider.SanitizeLogValue(msg)
		if hasVisible {
			detail = "no session.idle or session.error received after assistant output; events=" + events
		}
		return &OpenCodeAppServerTurnTimeoutError{
			Msg: fmt.Sprintf("OpenCode app-server message POST timed out after %dms for %s: %s", timeout.Milliseconds(), s.describeAppServerTurn(state), detail),
		}
	}
	return err
}

func (s *OpencodeStrategy) describeAppServerTurn(state *openCodeEventState) string {
	state.mu.Lock()
	provID := state.providerID
	modID := state.modelID
	sessID := state.sessionID
	elapsed := time.Since(state.startedAt).Milliseconds()
	state.mu.Unlock()
	if sessID == "" {
		sessID = "(pending)"
	}
	return fmt.Sprintf("provider=%s model=%s session=%s elapsed_ms=%d", provID, modID, sessID, elapsed)
}

func (s *OpencodeStrategy) logAppServerPhase(state *openCodeEventState, phase, detail string) {
	msg := "OpenCode app-server " + phase + ": " + s.describeAppServerTurn(state)
	if detail != "" {
		msg += " " + detail
	}
	s.Log.Log(msg)
}

func (s *OpencodeStrategy) describeAppServerEvents(state *openCodeEventState) string {
	state.mu.Lock()
	count := state.eventCount
	firstSlice := append([]string(nil), state.eventTypes...)
	recentSlice := append([]string(nil), state.recentEventTypes...)
	state.mu.Unlock()

	if count == 0 {
		return "none"
	}
	first := strings.Join(firstSlice, ",")
	if count <= len(firstSlice) {
		return first
	}
	return fmt.Sprintf("%s ... recent=%s total=%d", first, strings.Join(recentSlice, ","), count)
}

func (s *OpencodeStrategy) markAppServerVisibleOutputLocked(state *openCodeEventState) bool {
	state.hasVisibleOutput = true
	state.resolveTurnLocked("visible_output")
	if state.idleObservedAfter && !state.idle {
		state.idle = true
		state.resolveIdleLocked()
		state.resolveTurnLocked("idle")
		return true
	}
	return false
}

func (s *OpencodeStrategy) markCurrentUserMessageLocked(state *openCodeEventState, messageID string) {
	if messageID == "" || state.currentUserMsgID != "" {
		return
	}
	delete(state.preCurrentTurnIDs, messageID)
	state.currentUserMsgID = messageID
	state.currentTurnObserved = true
	if children, ok := state.assistantByParent[messageID]; ok {
		for assistantID := range children {
			s.markCurrentAssistantMessageLocked(state, assistantID)
		}
	}
}

func (s *OpencodeStrategy) markCurrentAssistantMessageLocked(state *openCodeEventState, messageID string) {
	if messageID == "" {
		return
	}
	delete(state.preCurrentTurnIDs, messageID)
	state.currentAssistantIDs[messageID] = true
	state.currentTurnObserved = true
}

func (s *OpencodeStrategy) userPartMatchesCurrentPromptLocked(state *openCodeEventState, part *openCodePart) bool {
	if !state.messagePostStarted || part.MessageID == state.currentUserMsgID {
		return false
	}
	if part.Text == "" {
		return false
	}
	if strings.Contains(part.Text, state.promptText) {
		return true
	}
	normPart := strings.TrimSpace(multiSpaceRe.ReplaceAllString(part.Text, " "))
	normPrompt := strings.TrimSpace(multiSpaceRe.ReplaceAllString(state.promptText, " "))
	return normPrompt != "" && strings.Contains(normPart, normPrompt)
}

func (s *OpencodeStrategy) assistantMessageBelongsToCurrentTurnLocked(state *openCodeEventState, messageID string) bool {
	if messageID == "" {
		return false
	}
	if state.currentAssistantIDs[messageID] {
		return true
	}
	if state.preCurrentTurnIDs[messageID] {
		return false
	}
	if state.currentUserMsgID == "" || messageID == state.currentUserMsgID {
		return false
	}
	s.markCurrentAssistantMessageLocked(state, messageID)
	return true
}

func (s *OpencodeStrategy) failAppServerTurn(state *openCodeEventState, message string) {
	state.mu.Lock()
	if state.errorResult != "" {
		state.errorResult += "\n" + message
	} else {
		state.errorResult = message
	}
	err := errors.New(message)
	state.rejectTurnLocked(err)
	state.rejectIdleLocked(err)
	state.mu.Unlock()
}

func (s *OpencodeStrategy) failAppServerProviderError(state *openCodeEventState, rawErr any) string {
	failure := types.DetectProviderFailure(errorDetectionText(rawErr))
	var msg string
	if failure != nil {
		msg = s.appServerProviderFailureMessage(state, failure)
	} else {
		msg = s.appServerErrorExcerpt(errorObjectMessage(rawErr))
		if msg == "" {
			msg = "OpenCode app-server request failed"
		}
	}
	s.failAppServerTurn(state, msg)
	return msg
}

func (s *OpencodeStrategy) handleAppServerOutput(state *openCodeEventState, out HTTPAppServerOutput) {
	state.mu.Lock()
	state.processOutputBuffer = tailString(state.processOutputBuffer+out.Text, 16*1024)
	buf := state.processOutputBuffer
	state.mu.Unlock()

	evalBuf := buf
	if idx := strings.LastIndexByte(buf, '\n'); idx >= 0 {
		evalBuf = buf[:idx+1]
	} else if f := types.DetectProviderFailure(buf); f != nil && f.Kind == "provider_error" {
		// Wait for the rest of a split log line before classifying as generic provider_error,
		// because structured error details (e.g. error.error="AI_APICallError: You have no credits remaining...")
		// can follow message="stream error" later on the same line.
		return
	}

	failure := types.DetectProviderFailure(evalBuf)
	if failure == nil {
		return
	}
	msg := s.appServerProviderFailureMessage(state, failure)
	state.mu.Lock()
	alreadyRecorded := strings.Contains(state.errorResult, msg)
	state.mu.Unlock()
	if alreadyRecorded {
		return
	}
	s.logAppServerPhase(state, "provider_failure", fmt.Sprintf("stream=%s kind=%s reason=%s", out.Stream, failure.Kind, provider.SanitizeLogValue(failure.Reason)))
	s.failAppServerTurn(state, s.withAppServerErrorExcerpt(msg, evalBuf))
}

func (s *OpencodeStrategy) appServerErrorExcerpt(output string) string {
	var secrets []string
	if k := s.getStoredAPIKey(); k != "" {
		secrets = append(secrets, k)
	}
	for _, envKey := range apiKeyEnvVars {
		if v := strings.TrimSpace(os.Getenv(envKey)); v != "" {
			secrets = append(secrets, v)
		}
	}
	for _, entry := range s.readNativeProviderAuth() {
		rec := provider.AsRecord(entry)
		for _, field := range []string{"access", "key", "refresh"} {
			if v, ok := rec[field].(string); ok && strings.TrimSpace(v) != "" {
				secrets = append(secrets, strings.TrimSpace(v))
			}
		}
	}
	sort.Slice(secrets, func(i, j int) bool { return len(secrets[i]) > len(secrets[j]) })

	redacted := types.StripANSI(output)
	for _, secret := range secrets {
		redacted = strings.ReplaceAll(redacted, secret, "[redacted]")
	}
	sanitized := provider.SanitizeLogValue(redacted)
	collapsed := strings.TrimSpace(multiSpaceRe.ReplaceAllString(sanitized, " "))
	return sliceRunes(collapsed, 160)
}

func (s *OpencodeStrategy) withAppServerErrorExcerpt(message, output string) string {
	// Keep provider JSON bodies out of the excerpt, including incomplete objects.
	if strings.Contains(output, "{") {
		return message
	}
	trimmed := strings.TrimSpace(output)
	if trimmed == "" {
		return message
	}
	lines := regexp.MustCompile(`\r?\n`).Split(trimmed, -1)
	lastLine := lines[len(lines)-1]
	excerpt := s.appServerErrorExcerpt(lastLine)
	if excerpt == "" {
		return message
	}
	return message + " " + excerpt
}

func (s *OpencodeStrategy) appServerProviderFailureMessage(state *openCodeEventState, failure *types.ProviderFailure) string {
	turn := s.describeAppServerTurn(state)
	reason := provider.SanitizeLogValue(failure.Reason)
	switch failure.Kind {
	case "quota":
		return fmt.Sprintf("OpenCode provider quota/rate limit exhausted for %s (%s).", turn, reason)
	case "rate_limit":
		return fmt.Sprintf("OpenCode provider rate limited for %s (%s).", turn, reason)
	case "auth", "missing_credentials":
		return fmt.Sprintf("OpenCode provider authentication failed for %s (%s).", turn, reason)
	case "model_not_found":
		return fmt.Sprintf("OpenCode provider model not found for %s (%s).", turn, reason)
	case "missing_session":
		return fmt.Sprintf("OpenCode app-server session failed for %s (%s).", turn, reason)
	default:
		return fmt.Sprintf("OpenCode provider app-server request failed for %s (%s).", turn, reason)
	}
}

// waitForAppServerTurnEvents waits for the end of the turn. A turn may take any time while it is busy; one that sends
// nothing for timeout and waits for nothing fails.
func (s *OpencodeStrategy) waitForAppServerTurnEvents(
	ctx context.Context,
	state *openCodeEventState,
	timeout time.Duration,
	requireIdle bool,
) error {
	state.mu.Lock()
	if strings.TrimSpace(state.errorResult) != "" {
		state.mu.Unlock()
		return nil
	}
	if requireIdle && state.idle {
		state.mu.Unlock()
		return nil
	}
	if !requireIdle && (state.idle || state.hasVisibleOutput) {
		state.mu.Unlock()
		return nil
	}
	state.mu.Unlock()

	if s.WasStreamInterrupted() {
		return provider.ErrInterrupted
	}

	silence := silenceTimer{state: state, timeout: timeout}
	silence.restart()
	defer silence.stop()

	for {
		var turnCh <-chan turnSignalResult
		var idleCh <-chan error
		if requireIdle {
			idleCh = state.idleCh
		} else {
			turnCh = state.turnCh
		}

		select {
		case err := <-idleCh:
			return err
		case res := <-turnCh:
			return res.err
		case <-state.progressCh:
			silence.restart()
		case <-silence.C:
			s.mu.Lock()
			pCancel := s.activePromptCancel
			sseCancel := s.activeSSECancel
			s.mu.Unlock()
			if pCancel != nil {
				pCancel()
			}
			if sseCancel != nil {
				sseCancel()
			}
			events := s.describeAppServerEvents(state)
			state.mu.Lock()
			hasVisible := state.hasVisibleOutput
			state.mu.Unlock()
			reason := "no assistant output, session.idle, or session.error received"
			if requireIdle && hasVisible {
				reason = "no session.idle or session.error received after assistant output"
			}
			return &OpenCodeAppServerTurnTimeoutError{
				Msg: fmt.Sprintf("OpenCode app-server turn timed out after %dms for %s: %s; events=%s", timeout.Milliseconds(), s.describeAppServerTurn(state), reason, events),
			}
		case <-ctx.Done():
			s.InterruptAgent()
			if s.WasStreamInterrupted() {
				return provider.ErrInterrupted
			}
			return ctx.Err()
		}
	}
}

func (s *OpencodeStrategy) openAppServerEventStream(
	ctx context.Context,
	appServer *HTTPAppServerProcess,
	state *openCodeEventState,
	connectTimeout time.Duration,
) (*sseStreamHandle, error) {
	streamURL, err := appServer.URL("/event", s.appServerQuery())
	if err != nil {
		return nil, err
	}

	streamCtx, streamCancel := context.WithCancel(ctx)
	s.mu.Lock()
	s.activeSSECancel = streamCancel
	s.mu.Unlock()

	var timedOut atomic.Bool
	connectTimer := time.AfterFunc(connectTimeout, func() {
		timedOut.Store(true)
		streamCancel()
	})

	req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, streamURL, nil)
	if err != nil {
		connectTimer.Stop()
		streamCancel()
		return nil, err
	}
	req.Close = true
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Connection", "close")

	resp, err := appServer.HTTPClient().Do(req)
	connectTimer.Stop()
	if err != nil {
		streamCancel()
		if s.WasStreamInterrupted() {
			return nil, provider.ErrInterrupted
		}
		if timedOut.Load() || isAbortError(err) {
			return nil, &OpenCodeAppServerTurnTimeoutError{
				Msg: fmt.Sprintf("OpenCode app-server event stream did not connect after %dms for %s: %s", connectTimeout.Milliseconds(), s.describeAppServerTurn(state), provider.SanitizeLogValue(err.Error())),
			}
		}
		return nil, err
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyRead))
		_ = resp.Body.Close()
		streamCancel()
		msg := fmt.Sprintf("OpenCode event stream failed with %d: %s", resp.StatusCode, string(errBody))
		s.Log.Error(msg)
		return nil, errors.New(msg)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = resp.Body.Close() }()
		err := s.consumeAppServerEvents(streamCtx, resp.Body, state)
		if streamCtx.Err() != nil {
			return
		}
		if err != nil {
			s.Log.Warn("OpenCode event stream ended unexpectedly: " + err.Error())
		}
		// EOF before idle loses the only source of turn completion. Wake
		// both the pending POST and the event waiter, even if a prompt or
		// tool paused the silence timer. Transport loss is not a missing session.
		state.rejectBoth(errors.New("OpenCode event stream ended before turn completion"))
	}()

	return &sseStreamHandle{
		stop: streamCancel,
		done: done,
	}, nil
}

func (s *OpencodeStrategy) consumeAppServerEvents(ctx context.Context, body io.Reader, state *openCodeEventState) error {
	reader := bufio.NewReaderSize(body, 4096)
	for {
		if ctx.Err() != nil {
			return nil
		}
		line, err := reader.ReadString('\n')
		if line != "" {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "data:") {
				s.handleOpenCodeEvent(state, strings.TrimSpace(trimmed[len("data:"):]))
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) || ctx.Err() != nil {
				return nil
			}
			return err
		}
	}
}

func (s *OpencodeStrategy) handleOpenCodeEvent(state *openCodeEventState, data string) {
	if data == "" {
		return
	}
	var ev openCodeEvent
	if err := json.Unmarshal([]byte(data), &ev); err != nil {
		return
	}
	var props openCodeEventProps
	if len(ev.Properties) > 0 {
		_ = json.Unmarshal(ev.Properties, &props)
	}

	shouldLogEvent := false
	if ev.Type != "" {
		state.mu.Lock()
		state.eventCount++
		if ev.Type != "message.part.delta" {
			state.recentEventTypes = append(state.recentEventTypes, ev.Type)
			if len(state.recentEventTypes) > opencodeAppServerRecentEventLimit {
				state.recentEventTypes = state.recentEventTypes[len(state.recentEventTypes)-opencodeAppServerRecentEventLimit:]
			}
		}
		if len(state.eventTypes) < opencodeAppServerEventLogLimit {
			state.eventTypes = append(state.eventTypes, ev.Type)
			shouldLogEvent = true
		}
		state.mu.Unlock()
	}
	if shouldLogEvent {
		s.logAppServerPhase(state, "event", "type="+ev.Type)
	}

	switch ev.Type {
	case "question.asked":
		s.handleOpenCodeQuestionAsked(state, props)

	case "question.replied", "question.rejected":
		state.mu.Lock()
		var cancel context.CancelFunc
		if props.SessionID == state.sessionID {
			qID := props.RequestID
			if qID == "" {
				qID = props.ID
			}
			cancel = state.questions[qID]
		}
		state.mu.Unlock()
		if cancel != nil {
			cancel()
		}

	case "todo.updated":
		state.mu.Lock()
		sameSession := props.SessionID == state.sessionID
		state.mu.Unlock()
		if sameSession && state.callbacks != nil && state.callbacks.OnPlan != nil {
			state.emitMu.Lock()
			state.callbacks.OnPlan(props.Todos)
			state.emitMu.Unlock()
		}
		if sameSession {
			state.signalProgress()
		}

	case "message.updated":
		if info, ok := decodeOpenCodeMessage(props.Info); ok {
			s.handleOpenCodeMessageInfo(state, info)
		}
		state.signalProgress()

	case "message.part.updated":
		if part, ok := decodeOpenCodePart(props.Part); ok {
			s.handleOpenCodePart(state, part)
		}
		state.signalProgress()

	case "message.part.delta":
		s.handleOpenCodePartDelta(state, props)
		state.signalProgress()

	case "session.error":
		state.mu.Lock()
		match := props.SessionID == state.sessionID && state.messagePostStarted && props.Error != nil
		state.mu.Unlock()
		if match {
			msg := s.failAppServerProviderError(state, props.Error)
			s.emitChunk(state, "⚠️ "+msg)
		}

	case "session.status":
		if props.Status != nil {
			if props.Status.Type != "idle" {
				state.mu.Lock()
				sameSession := props.SessionID == state.sessionID
				state.mu.Unlock()
				if sameSession {
					state.signalProgress()
				}
			}
			switch props.Status.Type {
			case "idle":
				s.handleOpenCodeSessionIdle(state, props.SessionID)
			case "retry":
				if msgText := strings.TrimSpace(props.Status.Message); msgText != "" {
					state.mu.Lock()
					match := props.SessionID == state.sessionID && state.messagePostStarted
					state.mu.Unlock()
					if match {
						if failure := types.DetectProviderFailure(msgText); failure != nil &&
							(failure.Kind == "quota" || failure.Kind == "auth" || failure.Kind == "missing_credentials" || failure.Kind == "model_not_found") {
							msg := s.failAppServerProviderError(state, msgText)
							s.emitChunk(state, "⚠️ "+msg)
						}
					}
				}
			}
		}

	case "session.idle":
		s.handleOpenCodeSessionIdle(state, props.SessionID)
	}
}

func (s *OpencodeStrategy) handleOpenCodeQuestionAsked(state *openCodeEventState, props openCodeEventProps) {
	s.mu.Lock()
	server := s.activeAppServer
	s.mu.Unlock()

	id := props.ID
	state.mu.Lock()
	valid := server != nil && id != "" && state.sessionID != "" && props.SessionID == state.sessionID && state.messagePostStarted
	if valid {
		if _, dup := state.questions[id]; dup {
			valid = false
		}
	}
	if !valid {
		state.mu.Unlock()
		return
	}
	qCtx, qCancel := context.WithCancel(context.Background())
	state.questions[id] = qCancel
	state.mu.Unlock()
	state.signalProgress()

	questions := provider.FormQuestions(props.Questions)
	go func() {
		defer func() {
			qCancel()
			state.mu.Lock()
			delete(state.questions, id)
			state.mu.Unlock()
			state.signalProgress()
		}()

		var answers [][]string
		var askErr error
		if len(questions) > 0 && state.callbacks != nil && state.callbacks.AskQuestions != nil {
			answers, askErr = state.callbacks.AskQuestions(qCtx, questions)
		}

		if qCtx.Err() != nil {
			return
		}
		state.mu.Lock()
		isIdle := state.idle
		state.mu.Unlock()
		s.mu.Lock()
		sameServer := server == s.activeAppServer
		s.mu.Unlock()
		if isIdle || !sameServer {
			return
		}

		actionPath := "/question/" + url.PathEscape(id) + "/reject"
		var body any = map[string]any{}
		if askErr == nil && answers != nil {
			actionPath = "/question/" + url.PathEscape(id) + "/reply"
			body = map[string]any{"answers": answers}
		}

		_, _, reqErr := server.DoJSON(qCtx, actionPath, JSONRequestOptions{
			Method:  http.MethodPost,
			Query:   s.appServerQuery(),
			Body:    body,
			HasBody: true,
		})
		if reqErr != nil && qCtx.Err() == nil {
			state.rejectBoth(errors.New("OpenCode could not accept the answer"))
		}
	}()
}

func (s *OpencodeStrategy) handleOpenCodeSessionIdle(state *openCodeEventState, sessionID string) {
	shouldEndReasoning := false
	state.mu.Lock()
	if sessionID != state.sessionID {
		state.mu.Unlock()
		return
	}
	if state.currentTurnObserved {
		state.idle = true
		shouldEndReasoning = true
		state.resolveIdleLocked()
		state.resolveTurnLocked("idle")
	} else if state.messagePostStarted && len(state.postStartMsgIDs) > 0 {
		state.idleObservedAfter = true
	}
	state.mu.Unlock()

	if shouldEndReasoning {
		s.endReasoning(state)
	}
}

func (s *OpencodeStrategy) handleOpenCodeMessageInfo(state *openCodeEventState, info *openCodeMessage) {
	if info == nil {
		return
	}

	var (
		shouldEndReasoning bool
		emitError          bool
		emitUsage          bool
		usageVal           types.TokenUsage
	)

	state.mu.Lock()
	if info.SessionID != state.sessionID {
		state.mu.Unlock()
		return
	}
	if info.ID != "" && info.Role != "" {
		state.messageRoleByID[info.ID] = info.Role
	}
	if info.ID != "" && state.messagePostStarted && !state.preCurrentTurnIDs[info.ID] {
		state.postStartMsgIDs[info.ID] = true
	}
	if info.Role == "assistant" && info.ID != "" && info.ParentID != "" {
		children, ok := state.assistantByParent[info.ParentID]
		if !ok {
			children = make(map[string]bool)
			state.assistantByParent[info.ParentID] = children
		}
		children[info.ID] = true
		if state.currentUserMsgID != "" && info.ParentID == state.currentUserMsgID {
			s.markCurrentAssistantMessageLocked(state, info.ID)
		}
	}
	if info.Role == "user" && info.ID != "" && state.currentUserMsgID == "" {
		if seenPart, ok := state.textPartsByMsgID[info.ID]; ok && s.userPartMatchesCurrentPromptLocked(state, seenPart) {
			s.markCurrentUserMessageLocked(state, info.ID)
		}
	}
	if info.ID != "" && state.currentUserMsgID == "" {
		state.preCurrentTurnIDs[info.ID] = true
	}

	hasTokens := len(info.Tokens) > 0 && string(info.Tokens) != "null"
	if info.Role == "assistant" && (hasTokens || info.Cost != nil) {
		var tokObj any
		if hasTokens {
			_ = json.Unmarshal(info.Tokens, &tokObj)
		}
		var costArg any
		if info.Cost != nil {
			costArg = *info.Cost
		}
		state.usageByMessage[info.ID] = OpencodeTokens(tokObj, costArg)
	}

	if info.Role == "assistant" && info.HasStructured && s.assistantMessageBelongsToCurrentTurnLocked(state, info.ID) {
		state.structuredOutput = info.Structured
		state.hasStructuredOutput = true
		shouldEndReasoning = s.markAppServerVisibleOutputLocked(state)
	}

	if info.HasError {
		if info.Role == "assistant" && !s.assistantMessageBelongsToCurrentTurnLocked(state, info.ID) {
			state.mu.Unlock()
			if shouldEndReasoning {
				s.endReasoning(state)
			}
			return
		}
		emitError = true
	}

	if info.Role == "assistant" && hasTokens && state.callbacks != nil && state.callbacks.OnUsage != nil &&
		s.assistantMessageBelongsToCurrentTurnLocked(state, info.ID) {
		var tok openCodeTokensPayload
		if json.Unmarshal(info.Tokens, &tok) == nil {
			emitUsage = true
			usageVal = tokensFromPayload(tok)
		}
	}
	state.mu.Unlock()

	if shouldEndReasoning {
		s.endReasoning(state)
	}
	if emitError {
		msg := s.failAppServerProviderError(state, info.Error)
		s.emitChunk(state, "⚠️ "+msg)
	}
	if emitUsage {
		state.emitMu.Lock()
		state.callbacks.OnUsage(usageVal)
		state.emitMu.Unlock()
	}
}

func (s *OpencodeStrategy) handleOpenCodePart(state *openCodeEventState, part *openCodePart) {
	if part == nil {
		return
	}

	state.mu.Lock()
	if part.SessionID != state.sessionID {
		state.mu.Unlock()
		return
	}
	state.partTypeByID[part.ID] = part.Type
	if part.MessageID != "" && state.messagePostStarted && !state.preCurrentTurnIDs[part.MessageID] {
		state.postStartMsgIDs[part.MessageID] = true
	}
	if state.currentUserMsgID == "" && part.MessageID != "" {
		state.preCurrentTurnIDs[part.MessageID] = true
	}

	switch part.Type {
	case "text":
		if part.MessageID != "" {
			state.textPartsByMsgID[part.MessageID] = part
		}
		parentRole := state.messageRoleByID[part.MessageID]
		if parentRole == "user" {
			if s.userPartMatchesCurrentPromptLocked(state, part) {
				s.markCurrentUserMessageLocked(state, part.MessageID)
			}
			state.mu.Unlock()
			return
		}
		// Identify echoed user text before role metadata arrives, even without a [MODE] prefix.
		if parentRole != "assistant" &&
			(strings.HasPrefix(part.Text, "[MODE]") ||
				(state.currentUserMsgID == "" && s.userPartMatchesCurrentPromptLocked(state, part))) {
			if s.userPartMatchesCurrentPromptLocked(state, part) {
				s.markCurrentUserMessageLocked(state, part.MessageID)
			}
			state.mu.Unlock()
			return
		}
		if !s.assistantMessageBelongsToCurrentTurnLocked(state, part.MessageID) {
			state.mu.Unlock()
			return
		}
		state.mu.Unlock()
		s.emitPartTextDelta(state, part, "assistant")

	case "reasoning":
		if !s.assistantMessageBelongsToCurrentTurnLocked(state, part.MessageID) {
			state.mu.Unlock()
			return
		}
		state.mu.Unlock()
		s.emitPartTextDelta(state, part, "reasoning")

	case "tool":
		if !s.assistantMessageBelongsToCurrentTurnLocked(state, part.MessageID) {
			state.mu.Unlock()
			return
		}
		if state.postStepIdleTimer != nil {
			state.postStepIdleTimer.Stop()
			state.postStepIdleTimer = nil
		}
		// "pending" counts too: the model can write a long input without an event.
		if part.State != nil && (part.State.Status == "running" || part.State.Status == "pending") {
			state.runningTools[part.ID] = true
		} else {
			delete(state.runningTools, part.ID)
		}
		state.mu.Unlock()
		s.emitToolPart(state, part)

	case "step-start":
		if state.postStepIdleTimer != nil {
			state.postStepIdleTimer.Stop()
			state.postStepIdleTimer = nil
		}
		state.mu.Unlock()
		s.startReasoning(state)

	case "step-finish":
		hasTokens := len(part.Tokens) > 0 && string(part.Tokens) != "null"
		if hasTokens || part.Cost != nil {
			var tokObj any
			if hasTokens {
				_ = json.Unmarshal(part.Tokens, &tokObj)
			}
			var costArg any
			if part.Cost != nil {
				costArg = *part.Cost
			}
			state.usageByStep[part.ID] = stepUsageEntry{
				messageID: part.MessageID,
				usage:     OpencodeTokens(tokObj, costArg),
			}
		}
		var emitUsage bool
		var usageVal types.TokenUsage
		if hasTokens && state.callbacks != nil && state.callbacks.OnUsage != nil {
			var tok openCodeTokensPayload
			if json.Unmarshal(part.Tokens, &tok) == nil {
				emitUsage = true
				usageVal = tokensFromPayload(tok)
			}
		}

		if !state.idle &&
			part.Reason != "" &&
			part.Reason != "tool-calls" &&
			part.Reason != "tool_calls" &&
			s.assistantMessageBelongsToCurrentTurnLocked(state, part.MessageID) &&
			(state.hasVisibleOutput || state.hasStructuredOutput) {
			if state.postStepIdleTimer != nil {
				state.postStepIdleTimer.Stop()
			}
			state.postStepIdleTimer = time.AfterFunc(opencodePostStepFinishIdleDelay, func() {
				state.mu.Lock()
				state.postStepIdleTimer = nil
				if state.idle || strings.TrimSpace(state.errorResult) != "" || s.WasStreamInterrupted() {
					state.mu.Unlock()
					return
				}
				state.idle = true
				state.retireAfterTurn = true
				state.resolveIdleLocked()
				state.resolveTurnLocked("idle")
				state.mu.Unlock()
				s.endReasoning(state)
			})
		}
		state.mu.Unlock()

		if emitUsage {
			state.emitMu.Lock()
			state.callbacks.OnUsage(usageVal)
			state.emitMu.Unlock()
		}
		s.endReasoning(state)

	default:
		state.mu.Unlock()
	}
}

func (s *OpencodeStrategy) handleOpenCodePartDelta(state *openCodeEventState, props openCodeEventProps) {
	if props.Field != "text" || props.PartID == "" || props.Delta == "" {
		return
	}

	var (
		delta              string
		partType           string
		shouldEndReasoning bool
	)

	state.mu.Lock()
	if props.SessionID != state.sessionID {
		state.mu.Unlock()
		return
	}
	partType = state.partTypeByID[props.PartID]
	if props.MessageID != "" && state.messageRoleByID[props.MessageID] == "user" {
		state.mu.Unlock()
		return
	}
	if !s.assistantMessageBelongsToCurrentTurnLocked(state, props.MessageID) {
		state.mu.Unlock()
		return
	}

	rawAccumulated := state.rawTextByPartID[props.PartID] + props.Delta
	state.rawTextByPartID[props.PartID] = rawAccumulated

	// [MODE] identifies an echoed user part when no role event arrived.
	if strings.HasPrefix(rawAccumulated, "[MODE]") {
		state.mu.Unlock()
		return
	}

	clean := rawAccumulated
	if modeEnd := strings.LastIndex(rawAccumulated, "[/MODE]"); modeEnd >= 0 {
		clean = strings.TrimLeftFunc(rawAccumulated[modeEnd+len("[/MODE]"):], unicode.IsSpace)
	} else if strings.Contains(rawAccumulated, "[MODE]") {
		state.mu.Unlock()
		return
	}

	previousClean := state.textByPartID[props.PartID]
	if strings.HasPrefix(previousClean, clean) {
		state.mu.Unlock()
		return
	}
	if strings.HasPrefix(clean, previousClean) {
		delta = clean[len(previousClean):]
	} else {
		// A snapshot can precede the first delta. Keep its prefix when
		// recording a continuation so the next cumulative snapshot only
		// contributes its new suffix.
		delta = clean
		clean = previousClean + delta
		state.rawTextByPartID[props.PartID] = clean
	}
	state.textByPartID[props.PartID] = clean
	if delta == "" {
		state.mu.Unlock()
		return
	}
	if partType != "reasoning" {
		shouldEndReasoning = s.markAppServerVisibleOutputLocked(state)
	}
	state.mu.Unlock()

	if partType == "reasoning" {
		s.startReasoning(state)
		s.emitReasoningChunk(state, delta)
	} else {
		if shouldEndReasoning {
			s.endReasoning(state)
		}
		s.emitChunk(state, delta)
	}
}

func (s *OpencodeStrategy) emitPartTextDelta(state *openCodeEventState, part *openCodePart, target string) {
	text := strings.TrimLeftFunc(modeBlockRe.ReplaceAllString(part.Text, ""), unicode.IsSpace)

	var (
		delta              string
		shouldEndReasoning bool
	)
	state.mu.Lock()
	previous := state.textByPartID[part.ID]
	if strings.HasPrefix(previous, text) {
		state.mu.Unlock()
		return
	}
	if strings.HasPrefix(text, previous) {
		delta = text[len(previous):]
	} else {
		delta = text
	}
	state.textByPartID[part.ID] = text
	if delta == "" {
		state.mu.Unlock()
		return
	}
	if target != "reasoning" {
		shouldEndReasoning = s.markAppServerVisibleOutputLocked(state)
	}
	state.mu.Unlock()

	if target == "reasoning" {
		s.startReasoning(state)
		s.emitReasoningChunk(state, delta)
	} else {
		if shouldEndReasoning {
			s.endReasoning(state)
		}
		s.emitChunk(state, delta)
	}
}

func (s *OpencodeStrategy) emitToolPart(state *openCodeEventState, part *openCodePart) {
	serialized := string(part.Raw)
	if len(part.StateRaw) > 0 && string(part.StateRaw) != "null" {
		serialized = string(part.StateRaw)
	}

	state.mu.Lock()
	if state.emittedToolByPartID[part.ID] == serialized {
		state.mu.Unlock()
		return
	}
	state.emittedToolByPartID[part.ID] = serialized
	shouldEndReasoning := s.markAppServerVisibleOutputLocked(state)
	state.mu.Unlock()

	if shouldEndReasoning {
		s.endReasoning(state)
	}

	var input map[string]any
	var status, title, output string
	if part.State != nil {
		input = provider.AsRecord(part.State.Input)
		status = part.State.Status
		title = part.State.Title
		output, _ = part.State.Output.(string)
	} else {
		input = map[string]any{}
	}

	query, _ := firstNonNil(input["query"], input["pattern"]).(string)
	role := ""
	if part.Tool == "task" {
		role, _ = input["subagent_type"].(string)
	}
	model := ""
	if role != "" {
		roles := provider.OpencodeRoles(provider.SubagentModels())
		if cfg, ok := roles[role]; ok {
			model = cfg["model"]
		}
	}

	if part.Tool == "todowrite" && status != "error" && state.callbacks != nil && state.callbacks.OnPlan != nil {
		state.emitMu.Lock()
		state.callbacks.OnPlan(input["todos"])
		state.emitMu.Unlock()
	}

	progressID := part.CallID
	if progressID == "" {
		progressID = part.ID
	}
	toolName := part.Tool
	if toolName == "" {
		toolName = title
	}
	progressStatus := "running"
	if status == "error" || status == "failed" {
		progressStatus = "failed"
	} else if status == "completed" {
		progressStatus = "completed"
	}
	cmdStr, _ := input["command"].(string)
	filePath, _ := input["filePath"].(string)

	if state.callbacks != nil && state.callbacks.OnToolProgress != nil {
		state.emitMu.Lock()
		state.callbacks.OnToolProgress(provider.ToolProgressUpdate{
			ID:      progressID,
			Name:    toolName,
			Role:    role,
			Model:   model,
			Query:   query,
			Status:  progressStatus,
			Command: cmdStr,
			Path:    filePath,
			Output:  output,
		})
		state.emitMu.Unlock()
	}

	if state.callbacks != nil && state.callbacks.OnTool != nil {
		evName := toolName
		if evName == "" {
			evName = "tool"
		}
		summary := title
		if summary == "" {
			summary = status
		}
		state.emitMu.Lock()
		state.callbacks.OnTool(provider.ToolEvent{
			Kind:    "tool_call",
			Name:    evName,
			Summary: summary,
			Details: string(part.Raw),
		})
		state.emitMu.Unlock()
	}
}

func (s *OpencodeStrategy) emitChunk(state *openCodeEventState, text string) {
	if state.onChunk == nil {
		return
	}
	state.emitMu.Lock()
	state.onChunk(text)
	state.emitMu.Unlock()
}

func (s *OpencodeStrategy) emitReasoningChunk(state *openCodeEventState, text string) {
	if state.callbacks == nil || state.callbacks.OnReasoningChunk == nil {
		return
	}
	state.emitMu.Lock()
	state.callbacks.OnReasoningChunk(text)
	state.emitMu.Unlock()
}

func (s *OpencodeStrategy) startReasoning(state *openCodeEventState) {
	state.mu.Lock()
	if state.reasoningOpen {
		state.mu.Unlock()
		return
	}
	state.reasoningOpen = true
	state.mu.Unlock()
	if state.callbacks != nil && state.callbacks.OnReasoningStart != nil {
		state.emitMu.Lock()
		state.callbacks.OnReasoningStart()
		state.emitMu.Unlock()
	}
}

func (s *OpencodeStrategy) endReasoning(state *openCodeEventState) {
	state.mu.Lock()
	if !state.reasoningOpen {
		state.mu.Unlock()
		return
	}
	state.reasoningOpen = false
	state.mu.Unlock()
	if state.callbacks != nil && state.callbacks.OnReasoningEnd != nil {
		state.emitMu.Lock()
		state.callbacks.OnReasoningEnd()
		state.emitMu.Unlock()
	}
}

func tokensFromPayload(tok openCodeTokensPayload) types.TokenUsage {
	inTok, outTok := 0, 0
	if tok.Input != nil {
		inTok = int(*tok.Input)
	}
	if tok.Output != nil {
		outTok = int(*tok.Output)
	}
	return types.TokenUsage{
		InputTokens:  inTok,
		OutputTokens: outTok,
	}
}

var _ = runtime.GOOS
