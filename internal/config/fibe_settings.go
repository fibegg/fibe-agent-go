package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/fibegg/fibe-agent-go/internal/logger"
	"gopkg.in/yaml.v3"
)

var fibeSettingsLog = logger.New("fibe-settings")

// RemovedFibeKeyError is returned when a removed legacy Marquee/Playspec/Prop key is encountered.
type RemovedFibeKeyError struct {
	Message string
}

func (e *RemovedFibeKeyError) Error() string {
	return e.Message
}

// RemovedFibeEnv maps renamed environment variables that fail at startup to their canonical replacements.
var RemovedFibeEnv = map[string]string{
	"MARQUEE_ROOT":        "HOST_ROOT",
	"MARQUEE_ROOT_DOMAIN": "HOST_ROOT_DOMAIN",
	"FIBE_MARQUEE_ID":     "FIBE_HOST_ID",
	"FIBE_PLAYSPEC_ID":    "FIBE_SPEC_ID",
	"FIBE_PROP_ID":        "FIBE_REPOSITORY_ID",
}

var removedFibeEnvOrder = []string{
	"MARQUEE_ROOT",
	"MARQUEE_ROOT_DOMAIN",
	"FIBE_MARQUEE_ID",
	"FIBE_PLAYSPEC_ID",
	"FIBE_PROP_ID",
}

var removedFibeSettings = map[string]string{
	"marqueeRoot":       "hostRoot",
	"marqueeRootDomain": "hostRootDomain",
}

var removedFibeSettingsOrder = []string{
	"marqueeRoot",
	"marqueeRootDomain",
}

// FibeSettings holds optional camelCase settings accepted from fibe.yml and FIBE_SETTINGS_JSON.
type FibeSettings struct {
	AgentPassword            *string           `json:"agentPassword,omitempty"`
	AgentProvider            *string           `json:"agentProvider,omitempty"`
	AgentAuthMode            *string           `json:"agentAuthMode,omitempty"`
	ModelOptions             any               `json:"modelOptions,omitempty"` // string or []string
	DefaultModel             *string           `json:"defaultModel,omitempty"`
	ClaudeEffort             *string           `json:"claudeEffort,omitempty"`
	DataDir                  *string           `json:"dataDir,omitempty"`
	SessionDir               *string           `json:"sessionDir,omitempty"`
	SystemPrompt             *string           `json:"systemPrompt,omitempty"`
	EncryptionKey            *string           `json:"encryptionKey,omitempty"`
	FibeAgentID              *string           `json:"fibeAgentId,omitempty"`
	ConversationID           *string           `json:"conversationId,omitempty"`
	HostRoot                 *string           `json:"hostRoot,omitempty"`
	HostRootDomain           *string           `json:"hostRootDomain,omitempty"`
	FibeAPIKey               *string           `json:"fibeApiKey,omitempty"`
	FibeOwnerType            *string           `json:"fibeOwnerType,omitempty"`
	FibeOwnerID              *string           `json:"fibeOwnerId,omitempty"`
	FibePrincipalType        *string           `json:"fibePrincipalType,omitempty"`
	FibePrincipalID          *string           `json:"fibePrincipalId,omitempty"`
	FibeAuthorizationVersion *string           `json:"fibeAuthorizationVersion,omitempty"`
	FibeSyncEnabled          *bool             `json:"fibeSyncEnabled,omitempty"`
	PostInitScript           *string           `json:"postInitScript,omitempty"`
	CORSOrigins              *string           `json:"corsOrigins,omitempty"`
	FrameAncestors           *string           `json:"frameAncestors,omitempty"`
	CliVersion               *string           `json:"cliVersion,omitempty"`
	PiVersion                *string           `json:"piVersion,omitempty"`
	ProviderArgs             map[string]any    `json:"providerArgs,omitempty"`
	SubagentModels           map[string]string `json:"subagentModels,omitempty"`
	SkillToggles             map[string]any    `json:"skillToggles,omitempty"`
	SyscheckEnabled          *bool             `json:"syscheckEnabled,omitempty"`

	AgentCredentialsJSON  *string           `json:"agentCredentialsJson,omitempty"`
	AgentCredentials      map[string]any    `json:"agentCredentials,omitempty"`
	AgentRuntimeFilesJSON *string           `json:"agentRuntimeFilesJson,omitempty"`
	AgentRuntimeFiles     map[string]any    `json:"agentRuntimeFiles,omitempty"`
	CredentialEnv         map[string]string `json:"credentialEnv,omitempty"`
	OpencodeConfig        map[string]any    `json:"opencodeConfig,omitempty"`
	OpencodeConfigJSON    *string           `json:"opencodeConfigJson,omitempty"`

	McpConfig        map[string]any `json:"mcpConfig,omitempty"`
	McpConfigJSON    *string        `json:"mcpConfigJson,omitempty"`
	AskUserTimeoutMs any            `json:"askUserTimeoutMs,omitempty"` // number or string

	WebsocketMaxConnections     any     `json:"websocketMaxConnections,omitempty"`     // number or string
	OCRConversionMaxBytes       any     `json:"ocrConversionMaxBytes,omitempty"`       // number or string
	OCRConversionMaxOutputBytes any     `json:"ocrConversionMaxOutputBytes,omitempty"` // number or string
	UserAvatarURL               *string `json:"userAvatarUrl,omitempty"`
	UserAvatarBase64            *string `json:"userAvatarBase64,omitempty"`
	AssistantAvatarURL          *string `json:"assistantAvatarUrl,omitempty"`
	AssistantAvatarBase64       *string `json:"assistantAvatarBase64,omitempty"`
	LockChatModel               *bool   `json:"lockChatModel,omitempty"`
	Simplicate                  *bool   `json:"simplicate,omitempty"`

	// Preserves YAML / JSON key insertion order for PROVIDER_ARGS promotion.
	providerArgsJSON string
}

func rejectRemovedKeys(settings map[string]any, source string) error {
	for _, removed := range removedFibeSettingsOrder {
		if _, exists := settings[removed]; exists {
			replacement := removedFibeSettings[removed]
			return &RemovedFibeKeyError{
				Message: fmt.Sprintf("%s: %s was removed; use %s", source, removed, replacement),
			}
		}
	}
	return nil
}

func normalizeYAMLValue(v any) any {
	switch val := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, item := range val {
			out[k] = normalizeYAMLValue(item)
		}
		return out
	case map[any]any:
		out := make(map[string]any, len(val))
		for k, item := range val {
			out[fmt.Sprint(k)] = normalizeYAMLValue(item)
		}
		return out
	case []any:
		out := make([]any, len(val))
		for i, item := range val {
			out[i] = normalizeYAMLValue(item)
		}
		return out
	default:
		return v
	}
}

// ParseYAML parses fibe.yml content into a generic map and validates that no removed keys exist.
// Non-object / empty / unparseable YAML returns an empty map and nil error; removed keys return *RemovedFibeKeyError.
func ParseYAML(content string) (map[string]any, error) {
	var raw any
	if err := yaml.Unmarshal([]byte(content), &raw); err != nil {
		return map[string]any{}, nil
	}
	normalized := normalizeYAMLValue(raw)
	if m, ok := normalized.(map[string]any); ok && m != nil {
		if err := rejectRemovedKeys(m, "fibe.yml"); err != nil {
			return nil, err
		}
		return m, nil
	}
	return map[string]any{}, nil
}

func yamlCandidates() []string {
	cwd, err := os.Getwd()
	if err != nil {
		return []string{"/app/fibe.yml"}
	}
	localPath := filepath.Join(cwd, "fibe.yml")
	if localPath == "/app/fibe.yml" {
		return []string{localPath}
	}
	return []string{localPath, "/app/fibe.yml"}
}

func readYAMLSettings() (map[string]any, string, error) {
	for _, p := range yamlCandidates() {
		if _, err := os.Stat(p); err != nil {
			continue
		}
		data, err := os.ReadFile(p)
		if err != nil {
			fibeSettingsLog.Warn(fmt.Sprintf("[fibe-settings] Cannot parse %s: %v", p, err))
			continue
		}
		raw := string(data)
		parsed, err := ParseYAML(raw)
		if err != nil {
			var removedErr *RemovedFibeKeyError
			if errors.As(err, &removedErr) {
				return nil, "", err
			}
			fibeSettingsLog.Warn(fmt.Sprintf("[fibe-settings] Cannot parse %s: %v", p, err))
			continue
		}
		return parsed, raw, nil
	}
	return map[string]any{}, "", nil
}

func encodeYAMLNodeAsOrderedJSON(node *yaml.Node) (string, error) {
	if node == nil {
		return "null", nil
	}
	if node.Kind == yaml.AliasNode && node.Alias != nil {
		node = node.Alias
	}
	switch node.Kind {
	case yaml.DocumentNode:
		if len(node.Content) == 0 {
			return "null", nil
		}
		return encodeYAMLNodeAsOrderedJSON(node.Content[0])
	case yaml.MappingNode:
		var buf bytes.Buffer
		buf.WriteByte('{')
		first := true
		for i := 0; i+1 < len(node.Content); i += 2 {
			kNode := node.Content[i]
			vNode := node.Content[i+1]
			var keyStr string
			if err := kNode.Decode(&keyStr); err != nil {
				keyStr = kNode.Value
			}
			keyJSON, err := marshalJSON(keyStr)
			if err != nil {
				return "", err
			}
			valJSON, err := encodeYAMLNodeAsOrderedJSON(vNode)
			if err != nil {
				return "", err
			}
			if !first {
				buf.WriteByte(',')
			}
			first = false
			buf.Write(keyJSON)
			buf.WriteByte(':')
			buf.WriteString(valJSON)
		}
		buf.WriteByte('}')
		return buf.String(), nil
	case yaml.SequenceNode:
		var buf bytes.Buffer
		buf.WriteByte('[')
		for i, item := range node.Content {
			if i > 0 {
				buf.WriteByte(',')
			}
			itemJSON, err := encodeYAMLNodeAsOrderedJSON(item)
			if err != nil {
				return "", err
			}
			buf.WriteString(itemJSON)
		}
		buf.WriteByte(']')
		return buf.String(), nil
	default:
		var val any
		if err := node.Decode(&val); err != nil {
			return "", err
		}
		b, err := marshalJSON(val)
		if err != nil {
			return "", err
		}
		return string(b), nil
	}
}

func extractOrderedYAMLObjectJSON(content, key string) (string, bool) {
	if strings.TrimSpace(content) == "" {
		return "", false
	}
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(content), &doc); err != nil {
		return "", false
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return "", false
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return "", false
	}
	for i := 0; i+1 < len(root.Content); i += 2 {
		kNode := root.Content[i]
		vNode := root.Content[i+1]
		if kNode.Value == key {
			if vNode.Kind != yaml.MappingNode {
				return "", false
			}
			encoded, err := encodeYAMLNodeAsOrderedJSON(vNode)
			if err != nil {
				return "", false
			}
			return encoded, true
		}
	}
	return "", false
}

func extractOrderedJSONObjectField(rawJSON, key string) (string, bool) {
	if strings.TrimSpace(rawJSON) == "" {
		return "", false
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(rawJSON), &fields); err != nil {
		return "", false
	}
	val, exists := fields[key]
	if !exists {
		return "", false
	}
	trimmed := bytes.TrimSpace(val)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return "", false
	}
	var compacted bytes.Buffer
	if err := json.Compact(&compacted, trimmed); err != nil {
		return "", false
	}
	return compacted.String(), true
}

func readJSONSettings() map[string]any {
	raw := os.Getenv("FIBE_SETTINGS_JSON")
	if raw == "" {
		return map[string]any{}
	}
	v, err := decodeJSONAny([]byte(raw))
	if err != nil {
		fibeSettingsLog.Warn(fmt.Sprintf("[fibe-settings] Cannot parse FIBE_SETTINGS_JSON: %v", err))
		return map[string]any{}
	}
	if m, ok := v.(map[string]any); ok && m != nil {
		return m
	}
	fibeSettingsLog.Warn("[fibe-settings] FIBE_SETTINGS_JSON must be a JSON object: ignored")
	return map[string]any{}
}

func formatScalarValue(v any) (string, bool) {
	if v == nil {
		return "", false
	}
	switch val := v.(type) {
	case string:
		return val, true
	case bool:
		if val {
			return "true", true
		}
		return "false", true
	case int:
		return strconv.Itoa(val), true
	case int64:
		return strconv.FormatInt(val, 10), true
	case uint64:
		return strconv.FormatUint(val, 10), true
	case json.Number:
		return val.String(), true
	case float64:
		if math.IsNaN(val) || math.IsInf(val, 0) {
			return "", false
		}
		if math.Trunc(val) == val && math.Abs(val) < 1e16 {
			return strconv.FormatInt(int64(val), 10), true
		}
		return strconv.FormatFloat(val, 'f', -1, 64), true
	default:
		return fmt.Sprint(val), true
	}
}

func optString(m map[string]any, key string) *string {
	raw, exists := m[key]
	if !exists || raw == nil {
		return nil
	}
	if s, ok := raw.(string); ok {
		return &s
	}
	if s, ok := formatScalarValue(raw); ok {
		return &s
	}
	return nil
}

func optBool(m map[string]any, key string) *bool {
	raw, exists := m[key]
	if !exists || raw == nil {
		return nil
	}
	if b, ok := raw.(bool); ok {
		return &b
	}
	return nil
}

func optMap(m map[string]any, key string) map[string]any {
	raw, exists := m[key]
	if !exists || raw == nil {
		return nil
	}
	if obj, ok := raw.(map[string]any); ok {
		return obj
	}
	return nil
}

func optStringMap(m map[string]any, key string) map[string]string {
	raw := optMap(m, key)
	if raw == nil {
		return nil
	}
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		if s, ok := formatScalarValue(v); ok {
			out[k] = s
		}
	}
	return out
}

func optModelOptions(m map[string]any) any {
	raw, exists := m["modelOptions"]
	if !exists || raw == nil {
		return nil
	}
	switch val := raw.(type) {
	case string:
		return val
	case []string:
		cp := make([]string, len(val))
		copy(cp, val)
		return cp
	case []any:
		out := make([]string, 0, len(val))
		for _, item := range val {
			if s, ok := formatScalarValue(item); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		if s, ok := formatScalarValue(val); ok {
			return s
		}
		return nil
	}
}

func decodeFibeSettings(m map[string]any) FibeSettings {
	var s FibeSettings
	s.AgentPassword = optString(m, "agentPassword")
	s.AgentProvider = optString(m, "agentProvider")
	s.AgentAuthMode = optString(m, "agentAuthMode")
	s.ModelOptions = optModelOptions(m)
	s.DefaultModel = optString(m, "defaultModel")
	s.ClaudeEffort = optString(m, "claudeEffort")
	s.DataDir = optString(m, "dataDir")
	s.SessionDir = optString(m, "sessionDir")
	s.SystemPrompt = optString(m, "systemPrompt")
	s.EncryptionKey = optString(m, "encryptionKey")
	s.FibeAgentID = optString(m, "fibeAgentId")
	s.ConversationID = optString(m, "conversationId")
	s.HostRoot = optString(m, "hostRoot")
	s.HostRootDomain = optString(m, "hostRootDomain")
	s.FibeAPIKey = optString(m, "fibeApiKey")
	s.FibeOwnerType = optString(m, "fibeOwnerType")
	s.FibeOwnerID = optString(m, "fibeOwnerId")
	s.FibePrincipalType = optString(m, "fibePrincipalType")
	s.FibePrincipalID = optString(m, "fibePrincipalId")
	s.FibeAuthorizationVersion = optString(m, "fibeAuthorizationVersion")
	s.FibeSyncEnabled = optBool(m, "fibeSyncEnabled")
	s.PostInitScript = optString(m, "postInitScript")
	s.CORSOrigins = optString(m, "corsOrigins")
	s.FrameAncestors = optString(m, "frameAncestors")
	s.CliVersion = optString(m, "cliVersion")
	s.PiVersion = optString(m, "piVersion")
	s.ProviderArgs = optMap(m, "providerArgs")
	s.SubagentModels = optStringMap(m, "subagentModels")
	s.SkillToggles = optMap(m, "skillToggles")
	s.SyscheckEnabled = optBool(m, "syscheckEnabled")
	s.AgentCredentialsJSON = optString(m, "agentCredentialsJson")
	s.AgentCredentials = optMap(m, "agentCredentials")
	s.AgentRuntimeFilesJSON = optString(m, "agentRuntimeFilesJson")
	s.AgentRuntimeFiles = optMap(m, "agentRuntimeFiles")
	s.CredentialEnv = optStringMap(m, "credentialEnv")
	s.OpencodeConfig = optMap(m, "opencodeConfig")
	s.OpencodeConfigJSON = optString(m, "opencodeConfigJson")
	s.McpConfig = optMap(m, "mcpConfig")
	s.McpConfigJSON = optString(m, "mcpConfigJson")
	if v, exists := m["askUserTimeoutMs"]; exists && v != nil {
		s.AskUserTimeoutMs = v
	}
	if v, exists := m["websocketMaxConnections"]; exists && v != nil {
		s.WebsocketMaxConnections = v
	}
	if v, exists := m["ocrConversionMaxBytes"]; exists && v != nil {
		s.OCRConversionMaxBytes = v
	}
	if v, exists := m["ocrConversionMaxOutputBytes"]; exists && v != nil {
		s.OCRConversionMaxOutputBytes = v
	}
	s.UserAvatarURL = optString(m, "userAvatarUrl")
	s.UserAvatarBase64 = optString(m, "userAvatarBase64")
	s.AssistantAvatarURL = optString(m, "assistantAvatarUrl")
	s.AssistantAvatarBase64 = optString(m, "assistantAvatarBase64")
	s.LockChatModel = optBool(m, "lockChatModel")
	s.Simplicate = optBool(m, "simplicate")
	return s
}

func loadFibeSettingsWithSources() (map[string]any, string, string, map[string]any, error) {
	for _, removed := range removedFibeEnvOrder {
		if _, exists := os.LookupEnv(removed); exists {
			return nil, "", "", nil, &RemovedFibeKeyError{
				Message: fmt.Sprintf("%s was removed; use %s", removed, RemovedFibeEnv[removed]),
			}
		}
	}

	yamlMap, yamlRaw, err := readYAMLSettings()
	if err != nil {
		return nil, "", "", nil, err
	}
	jsonRaw := os.Getenv("FIBE_SETTINGS_JSON")
	jsonMap := readJSONSettings()

	// Validate both sources independently: an override cannot conceal an obsolete key.
	if err := rejectRemovedKeys(yamlMap, "fibe.yml"); err != nil {
		return nil, "", "", nil, err
	}
	if err := rejectRemovedKeys(jsonMap, "FIBE_SETTINGS_JSON"); err != nil {
		return nil, "", "", nil, err
	}
	for _, src := range []map[string]any{yamlMap, jsonMap} {
		if credEnv, ok := src["credentialEnv"].(map[string]any); ok && credEnv != nil {
			for _, removed := range removedFibeEnvOrder {
				if _, exists := credEnv[removed]; exists {
					return nil, "", "", nil, &RemovedFibeKeyError{
						Message: fmt.Sprintf("credentialEnv: %s was removed; use %s", removed, RemovedFibeEnv[removed]),
					}
				}
			}
		}
	}

	merged := make(map[string]any, len(yamlMap)+len(jsonMap))
	for k, v := range yamlMap {
		merged[k] = v
	}
	for k, v := range jsonMap {
		merged[k] = v
	}
	return merged, yamlRaw, jsonRaw, jsonMap, nil
}

// LoadFibeSettingsRaw loads and validates merged settings from fibe.yml and FIBE_SETTINGS_JSON
// without mutating process environment variables.
func LoadFibeSettingsRaw() (map[string]any, error) {
	merged, _, _, _, err := loadFibeSettingsWithSources()
	if err != nil {
		return nil, err
	}
	return merged, nil
}

// LoadFibeSettings loads merged settings into a typed FibeSettings struct without changing process env.
func LoadFibeSettings() (FibeSettings, error) {
	merged, yamlRaw, jsonRaw, jsonMap, err := loadFibeSettingsWithSources()
	if err != nil {
		return FibeSettings{}, err
	}
	s := decodeFibeSettings(merged)
	if s.ProviderArgs != nil {
		if _, inJSON := jsonMap["providerArgs"]; inJSON {
			if ordered, ok := extractOrderedJSONObjectField(jsonRaw, "providerArgs"); ok {
				s.providerArgsJSON = ordered
			}
		} else if ordered, ok := extractOrderedYAMLObjectJSON(yamlRaw, "providerArgs"); ok {
			s.providerArgsJSON = ordered
		}
	}
	return s, nil
}

func jsonRecordFromAny(value any) map[string]any {
	if value == nil {
		return map[string]any{}
	}
	switch v := value.(type) {
	case map[string]any:
		return v
	case string:
		if v == "" {
			return map[string]any{}
		}
		parsed, err := decodeJSONAny([]byte(v))
		if err != nil {
			return map[string]any{}
		}
		if m, ok := parsed.(map[string]any); ok && m != nil {
			return m
		}
		return map[string]any{}
	default:
		return map[string]any{}
	}
}

func deepMergeRecords(base, patch map[string]any) map[string]any {
	merged := make(map[string]any, len(base)+len(patch))
	for k, v := range base {
		merged[k] = v
	}
	for k, patchVal := range patch {
		baseRec, baseOK := merged[k].(map[string]any)
		patchRec, patchOK := patchVal.(map[string]any)
		if baseOK && baseRec != nil && patchOK && patchRec != nil {
			merged[k] = deepMergeRecords(baseRec, patchRec)
		} else {
			merged[k] = patchVal
		}
	}
	return merged
}

func mergeJSONEnv(key string, value any) {
	existing := jsonRecordFromAny(os.Getenv(key))
	incoming := jsonRecordFromAny(value)
	merged := deepMergeRecords(incoming, existing)
	if b, err := marshalJSON(merged); err == nil {
		_ = os.Setenv(key, string(b))
	}
}

func promoteToEnv(s FibeSettings) []string {
	var promotedCredentialEnvKeys []string

	setStr := func(key string, val *string) bool {
		if val != nil && os.Getenv(key) == "" {
			_ = os.Setenv(key, *val)
			return true
		}
		return false
	}
	setRaw := func(key, val string) bool {
		if os.Getenv(key) == "" {
			_ = os.Setenv(key, val)
			return true
		}
		return false
	}
	setBool := func(key string, val *bool) {
		if val == nil {
			return
		}
		if *val {
			setRaw(key, "true")
		} else {
			setRaw(key, "false")
		}
	}
	setJSON := func(key string, obj any) {
		if b, err := marshalJSON(obj); err == nil {
			setRaw(key, string(b))
		}
	}

	setStr("AGENT_PASSWORD", s.AgentPassword)
	setStr("AGENT_PROVIDER", s.AgentProvider)
	setStr("AGENT_AUTH_MODE", s.AgentAuthMode)
	if s.ModelOptions != nil {
		switch opts := s.ModelOptions.(type) {
		case []string:
			setRaw("MODEL_OPTIONS", strings.Join(opts, ","))
		case string:
			setRaw("MODEL_OPTIONS", opts)
		}
	}
	setStr("DEFAULT_MODEL", s.DefaultModel)
	setStr("CLAUDE_EFFORT", s.ClaudeEffort)
	setStr("DATA_DIR", s.DataDir)
	setStr("SESSION_DIR", s.SessionDir)
	setStr("SYSTEM_PROMPT", s.SystemPrompt)
	setStr("ENCRYPTION_KEY", s.EncryptionKey)
	setStr("FIBE_AGENT_ID", s.FibeAgentID)
	setStr("CONVERSATION_ID", s.ConversationID)
	setStr("HOST_ROOT", s.HostRoot)
	setStr("HOST_ROOT_DOMAIN", s.HostRootDomain)
	setStr("FIBE_API_KEY", s.FibeAPIKey)
	setStr("FIBE_OWNER_TYPE", s.FibeOwnerType)
	setStr("FIBE_OWNER_ID", s.FibeOwnerID)
	setStr("FIBE_PRINCIPAL_TYPE", s.FibePrincipalType)
	setStr("FIBE_PRINCIPAL_ID", s.FibePrincipalID)
	setStr("FIBE_AUTHORIZATION_VERSION", s.FibeAuthorizationVersion)
	setBool("FIBE_SYNC_ENABLED", s.FibeSyncEnabled)
	setStr("POST_INIT_SCRIPT", s.PostInitScript)
	setStr("CORS_ORIGINS", s.CORSOrigins)
	setStr("FRAME_ANCESTORS", s.FrameAncestors)

	setStr("FIBE_CLI_VERSION", s.CliVersion)
	setStr("PI_VERSION", s.PiVersion)
	if s.SubagentModels != nil {
		setJSON("SUBAGENT_MODELS", s.SubagentModels)
	}
	if s.ProviderArgs != nil {
		if s.providerArgsJSON != "" {
			setRaw("PROVIDER_ARGS", s.providerArgsJSON)
		} else {
			setJSON("PROVIDER_ARGS", s.ProviderArgs)
		}
	}
	if s.SkillToggles != nil {
		setJSON("SKILL_TOGGLES", s.SkillToggles)
	}
	setBool("SYSCHECK_ENABLED", s.SyscheckEnabled)

	if s.AgentCredentialsJSON != nil {
		setStr("AGENT_CREDENTIALS_JSON", s.AgentCredentialsJSON)
	} else if s.AgentCredentials != nil {
		setJSON("AGENT_CREDENTIALS_JSON", s.AgentCredentials)
	}
	if s.AgentRuntimeFilesJSON != nil {
		setStr("AGENT_RUNTIME_FILES_JSON", s.AgentRuntimeFilesJSON)
	} else if s.AgentRuntimeFiles != nil {
		setJSON("AGENT_RUNTIME_FILES_JSON", s.AgentRuntimeFiles)
	}

	if s.CredentialEnv != nil {
		for k, v := range s.CredentialEnv {
			if setRaw(k, v) {
				promotedCredentialEnvKeys = append(promotedCredentialEnvKeys, k)
			}
		}
	}

	if s.OpencodeConfigJSON != nil {
		mergeJSONEnv("OPENCODE_CONFIG_CONTENT", *s.OpencodeConfigJSON)
	} else if s.OpencodeConfig != nil {
		mergeJSONEnv("OPENCODE_CONFIG_CONTENT", s.OpencodeConfig)
	}

	if s.McpConfigJSON != nil {
		setStr("MCP_CONFIG_JSON", s.McpConfigJSON)
	} else if s.McpConfig != nil {
		setJSON("MCP_CONFIG_JSON", s.McpConfig)
	}
	if v, ok := formatScalarValue(s.AskUserTimeoutMs); ok {
		setRaw("ASK_USER_TIMEOUT_MS", v)
	}
	if v, ok := formatScalarValue(s.WebsocketMaxConnections); ok {
		setRaw("WEBSOCKET_MAX_CONNECTIONS", v)
	}
	if v, ok := formatScalarValue(s.OCRConversionMaxBytes); ok {
		setRaw("FIBE_OCR_CONVERSION_MAX_BYTES", v)
	}
	if v, ok := formatScalarValue(s.OCRConversionMaxOutputBytes); ok {
		setRaw("FIBE_OCR_CONVERSION_MAX_OUTPUT_BYTES", v)
	}

	setStr("USER_AVATAR_URL", s.UserAvatarURL)
	setStr("USER_AVATAR_BASE64", s.UserAvatarBase64)
	setStr("ASSISTANT_AVATAR_URL", s.AssistantAvatarURL)
	setStr("ASSISTANT_AVATAR_BASE64", s.AssistantAvatarBase64)
	setBool("LOCK_CHAT_MODEL", s.LockChatModel)
	setBool("SIMPLICATE", s.Simplicate)

	sort.Strings(promotedCredentialEnvKeys)
	return promotedCredentialEnvKeys
}

// ApplyFibeSettings promotes merged settings into unset environment variables.
// Existing variables override FIBE_SETTINGS_JSON, which overrides fibe.yml. Repeated calls are safe.
func ApplyFibeSettings() error {
	settings, err := LoadFibeSettings()
	if err != nil {
		return err
	}
	promotedCredentialEnvKeys := promoteToEnv(settings)
	if len(promotedCredentialEnvKeys) > 0 {
		fibeSettingsLog.Info(fmt.Sprintf(
			"[fibe-settings] Promoted credential env keys: %s",
			strings.Join(promotedCredentialEnvKeys, ", "),
		))
	}
	return nil
}
