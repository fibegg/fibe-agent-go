package config

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/fibegg/fibe-agent-go/internal/types"
)

const (
	DefaultPort                        = 3000
	DefaultWebsocketMaxConnections     = 5
	DefaultOCRConversionMaxBytes       = 10 * 1024 * 1024
	DefaultOCRConversionMaxOutputBytes = 25 * 1024 * 1024
	maxSafeInteger                     = 9007199254740991 // 2^53 - 1
)

var (
	nonSafeIDCharRe   = regexp.MustCompile(`[^a-zA-Z0-9_-]`)
	multiUnderscoreRe = regexp.MustCompile(`_+`)
	ipv4LiteralRe     = regexp.MustCompile(`^(\d{1,3}\.){3}\d{1,3}$`)
	ipv6BracketRe     = regexp.MustCompile(`(?i)^\[[0-9a-f:]+\]$`)
	ipv6BareRe        = regexp.MustCompile(`(?i)^[0-9a-f:]+$`)
	schemePrefixRe    = regexp.MustCompile(`(?i)^(https?)://`)
	portSuffixRe      = regexp.MustCompile(`:\d+$`)
)

// SanitizeConversationID replaces path-unsafe characters with underscores, collapses runs,
// trims edge underscores, and defaults to "default".
func SanitizeConversationID(id string) string {
	sanitized := nonSafeIDCharRe.ReplaceAllString(id, "_")
	sanitized = multiUnderscoreRe.ReplaceAllString(sanitized, "_")
	sanitized = strings.Trim(sanitized, "_")
	if sanitized == "" {
		return "default"
	}
	return sanitized
}

func parsePositiveInteger(value any) (int, bool) {
	str, ok := formatScalarValue(value)
	if !ok {
		return 0, false
	}
	str = strings.TrimSpace(str)
	if !positiveIntIDRe.MatchString(str) {
		return 0, false
	}
	parsed, err := strconv.ParseInt(str, 10, 64)
	if err != nil || parsed <= 0 || parsed > maxSafeInteger {
		return 0, false
	}
	return int(parsed), true
}

func isIPLiteral(host string) bool {
	return ipv4LiteralRe.MatchString(host) ||
		ipv6BracketRe.MatchString(host) ||
		ipv6BareRe.MatchString(host)
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// ConfigService provides read-only configuration access from a frozen FibeSettings snapshot
// combined with dynamic Go SDK / runtime environment variables.
type ConfigService struct {
	settings FibeSettings
}

// NewConfigService loads and freezes FibeSettings at construction.
func NewConfigService() (*ConfigService, error) {
	settings, err := LoadFibeSettings()
	if err != nil {
		return nil, err
	}
	return &ConfigService{settings: settings}, nil
}

// NewConfigServiceWithSettings constructs a ConfigService from an explicit FibeSettings value.
func NewConfigServiceWithSettings(settings FibeSettings) *ConfigService {
	return &ConfigService{settings: settings}
}

// Settings returns a shallow copy of the frozen FibeSettings snapshot.
func (c *ConfigService) Settings() FibeSettings {
	return c.settings
}

// GetPort parses PORT from environment, falling back to DefaultPort (3000).
func (c *ConfigService) GetPort() int {
	if raw := strings.TrimSpace(os.Getenv("PORT")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			return n
		}
	}
	return DefaultPort
}

// GetAgentProvider returns AGENT_PROVIDER from environment, settings, or "claude-code".
func (c *ConfigService) GetAgentProvider() string {
	if v := os.Getenv("AGENT_PROVIDER"); v != "" {
		return v
	}
	if c.settings.AgentProvider != nil && *c.settings.AgentProvider != "" {
		return *c.settings.AgentProvider
	}
	return "claude-code"
}

// GetAgentAuthMode returns AGENT_AUTH_MODE from environment or settings.
func (c *ConfigService) GetAgentAuthMode() string {
	if v := os.Getenv("AGENT_AUTH_MODE"); v != "" {
		return v
	}
	return derefString(c.settings.AgentAuthMode)
}

func (c *ConfigService) GetAgentPassword() string {
	return derefString(c.settings.AgentPassword)
}

func (c *ConfigService) GetModelOptions() []string {
	var str string
	switch opts := c.settings.ModelOptions.(type) {
	case string:
		str = opts
	case []string:
		str = strings.Join(opts, ",")
	default:
		return []string{}
	}
	if str == "" {
		return []string{}
	}
	parts := strings.Split(str, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func (c *ConfigService) GetDefaultModel() string {
	if c.settings.DefaultModel != nil {
		if trimmed := strings.TrimSpace(*c.settings.DefaultModel); trimmed != "" {
			return trimmed
		}
	}
	options := c.GetModelOptions()
	if len(options) > 0 {
		return options[0]
	}
	return ""
}

func (c *ConfigService) GetDefaultEffort() string {
	if c.settings.ClaudeEffort != nil {
		if norm := types.NormalizeEffort(*c.settings.ClaudeEffort); norm != "" {
			return norm
		}
	}
	return types.ResolveEffort(os.Getenv("CLAUDE_EFFORT"), types.DefaultEffort)
}

func (c *ConfigService) GetDataDir() string {
	if c.settings.DataDir != nil {
		return *c.settings.DataDir
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "data"
	}
	return filepath.Join(cwd, "data")
}

func (c *ConfigService) GetConversationID() string {
	if raw, ok := os.LookupEnv("FIBE_AGENT_ID"); ok {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return "default"
		}
		return trimmed
	}
	if raw, ok := os.LookupEnv("CONVERSATION_ID"); ok {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return "default"
		}
		return trimmed
	}
	return "default"
}

func (c *ConfigService) GetConversationDataDir() string {
	return filepath.Join(c.GetDataDir(), SanitizeConversationID(c.GetConversationID()))
}

func (c *ConfigService) GetSystemPrompt() string {
	return derefString(c.settings.SystemPrompt)
}

func (c *ConfigService) GetPlaygroundsDir() string {
	configured := strings.TrimSpace(os.Getenv("PLAYGROUNDS_DIR"))
	target := configured
	if target == "" {
		target = filepath.Join(c.GetConversationDataDir(), "playground")
	}
	abs, err := filepath.Abs(target)
	if err != nil {
		return filepath.Clean(target)
	}
	return abs
}

func (c *ConfigService) GetHostRoot() string {
	if c.settings.HostRoot != nil {
		return *c.settings.HostRoot
	}
	return "/opt/fibe"
}

// GetFibeAPIKey reads FIBE_API_KEY from process env (shared with CLI binary).
func (c *ConfigService) GetFibeAPIKey() string {
	return os.Getenv("FIBE_API_KEY")
}

func (c *ConfigService) GetFibeOwnerContext() (*FibeOwnerContext, error) {
	return ReadFibeOwnerContextFromEnv()
}

func (c *ConfigService) GetFibeOwnerProofHeaders() (map[string]string, error) {
	ctx, err := c.GetFibeOwnerContext()
	if err != nil {
		return nil, err
	}
	return FibeOwnerProofHeaders(ctx), nil
}

func (c *ConfigService) GetFibeAPIURL() string {
	domain := strings.TrimSpace(os.Getenv("FIBE_DOMAIN"))
	if domain == "" {
		return ""
	}
	explicitScheme := ""
	if m := schemePrefixRe.FindStringSubmatch(domain); len(m) == 2 {
		explicitScheme = m[1]
	}
	withoutScheme := strings.TrimRight(schemePrefixRe.ReplaceAllString(domain, ""), "/")
	host := portSuffixRe.ReplaceAllString(withoutScheme, "")
	localHost := host == "localhost" ||
		strings.HasSuffix(host, ".test") ||
		!strings.Contains(host, ".") ||
		isIPLiteral(host)
	protocol := explicitScheme
	if protocol == "" {
		if localHost {
			protocol = "http"
		} else {
			protocol = "https"
		}
	}
	return protocol + "://" + withoutScheme
}

func (c *ConfigService) GetFibeAgentID() string {
	return os.Getenv("FIBE_AGENT_ID")
}

func (c *ConfigService) IsFibeSyncEnabled() bool {
	return (c.settings.FibeSyncEnabled != nil && *c.settings.FibeSyncEnabled) ||
		os.Getenv("FIBE_SYNC_ENABLED") == "true"
}

func (c *ConfigService) IsFibeHydrateEnabled() bool {
	return os.Getenv("FIBE_HYDRATE_ON_INIT") == "true"
}

func (c *ConfigService) GetPostInitScript() string {
	if c.settings.PostInitScript != nil && strings.TrimSpace(*c.settings.PostInitScript) != "" {
		return *c.settings.PostInitScript
	}
	return ""
}

func (c *ConfigService) GetEncryptionKey() string {
	return derefString(c.settings.EncryptionKey)
}

func (c *ConfigService) GetSessionDir() string {
	return derefString(c.settings.SessionDir)
}

func (c *ConfigService) GetHostRootDomain() string {
	return derefString(c.settings.HostRootDomain)
}

func (c *ConfigService) GetMcpConfig() map[string]any {
	return c.settings.McpConfig
}

func (c *ConfigService) GetProviderArgs() map[string]any {
	return c.settings.ProviderArgs
}

func (c *ConfigService) GetCliVersion() string {
	return derefString(c.settings.CliVersion)
}

func (c *ConfigService) GetPiVersion() string {
	return derefString(c.settings.PiVersion)
}

func (c *ConfigService) GetSkillToggles() map[string]any {
	return c.settings.SkillToggles
}

func (c *ConfigService) IsSyscheckEnabled() bool {
	return c.settings.SyscheckEnabled == nil || *c.settings.SyscheckEnabled
}

func (c *ConfigService) GetWebsocketMaxConnections() int {
	if raw, ok := os.LookupEnv("WEBSOCKET_MAX_CONNECTIONS"); ok {
		if n, valid := parsePositiveInteger(raw); valid {
			return n
		}
		return DefaultWebsocketMaxConnections
	}
	if n, valid := parsePositiveInteger(c.settings.WebsocketMaxConnections); valid {
		return n
	}
	return DefaultWebsocketMaxConnections
}

func (c *ConfigService) GetOCRConversionMaxBytes() int {
	if raw, ok := os.LookupEnv("FIBE_OCR_CONVERSION_MAX_BYTES"); ok {
		if n, valid := parsePositiveInteger(raw); valid {
			return n
		}
		return DefaultOCRConversionMaxBytes
	}
	if n, valid := parsePositiveInteger(c.settings.OCRConversionMaxBytes); valid {
		return n
	}
	return DefaultOCRConversionMaxBytes
}

func (c *ConfigService) GetOCRConversionMaxOutputBytes() int {
	if raw, ok := os.LookupEnv("FIBE_OCR_CONVERSION_MAX_OUTPUT_BYTES"); ok {
		if n, valid := parsePositiveInteger(raw); valid {
			return n
		}
		return DefaultOCRConversionMaxOutputBytes
	}
	if n, valid := parsePositiveInteger(c.settings.OCRConversionMaxOutputBytes); valid {
		return n
	}
	return DefaultOCRConversionMaxOutputBytes
}

func (c *ConfigService) IsLockChatModel() bool {
	return (c.settings.LockChatModel != nil && *c.settings.LockChatModel) ||
		os.Getenv("LOCK_CHAT_MODEL") == "true"
}

func (c *ConfigService) IsSimplicate() bool {
	return (c.settings.Simplicate != nil && *c.settings.Simplicate) ||
		os.Getenv("SIMPLICATE") == "true"
}
