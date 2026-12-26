package registry

import (
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/fibegg/fibe-agent-go/internal/config"
	"github.com/fibegg/fibe-agent-go/internal/provider"
	"github.com/fibegg/fibe-agent-go/internal/providers/antigravity"
	"github.com/fibegg/fibe-agent-go/internal/providers/claude"
	"github.com/fibegg/fibe-agent-go/internal/providers/codex"
	"github.com/fibegg/fibe-agent-go/internal/providers/cursor"
	"github.com/fibegg/fibe-agent-go/internal/providers/gemini"
	"github.com/fibegg/fibe-agent-go/internal/providers/mock"
	"github.com/fibegg/fibe-agent-go/internal/providers/opencode"
	"github.com/fibegg/fibe-agent-go/internal/providers/pi"
)

const DefaultProvider = "claude-code"

var providerNames = []string{
	"mock",
	"gemini",
	"antigravity",
	"claude-code",
	"cursor",
	"openai",
	"openai-codex",
	"opencode",
	"opencodex",
	"pi",
}

// DataDirResolver resolves a ConversationDataDirProvider for a conversation ID.
type DataDirResolver func(conversationID string) provider.ConversationDataDirProvider

// Registry resolves per-conversation Strategy instances and manages shared warm provider runtimes.
type Registry struct {
	cfg      *config.ConfigService
	resolver DataDirResolver

	mu              sync.Mutex
	piRuntimes      map[string]*pi.PiRuntime
	opencodeServers map[string]*opencode.OpencodeAppServer
}

func New(cfg *config.ConfigService, resolver DataDirResolver) *Registry {
	return &Registry{
		cfg:             cfg,
		resolver:        resolver,
		piRuntimes:      make(map[string]*pi.PiRuntime),
		opencodeServers: make(map[string]*opencode.OpencodeAppServer),
	}
}

func resolveAuthMode() string {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv("AGENT_AUTH_MODE")))
	if raw == "api-token" {
		return "api-token"
	}
	return "oauth"
}

func activeProviderName() string {
	if raw := strings.TrimSpace(os.Getenv("AGENT_PROVIDER")); raw != "" {
		return raw
	}
	return DefaultProvider
}

// CanonicalProviderName normalizes underscore aliases (e.g. claude_code -> claude-code) while preserving error messages for unknown names.
func CanonicalProviderName(raw string) string {
	switch raw {
	case "claude_code":
		return "claude-code"
	case "openai_codex":
		return "openai-codex"
	default:
		return raw
	}
}

// ProviderSupportsSessionActions reports whether the active provider implements forkSession and compactSession
// (matching !!strategy.forkSession and !!strategy.compactSession in TypeScript).
func ProviderSupportsSessionActions(providerName ...string) (fork bool, compact bool) {
	name := activeProviderName()
	if len(providerName) > 0 && strings.TrimSpace(providerName[0]) != "" {
		name = strings.TrimSpace(providerName[0])
	}
	switch CanonicalProviderName(name) {
	case "mock", "claude-code", "openai", "openai-codex", "opencode", "opencodex", "pi":
		return true, true
	default:
		return false, false
	}
}

func (r *Registry) defaultDataDir() provider.ConversationDataDirProvider {
	if r.cfg == nil {
		return provider.StaticDataDirProvider{}
	}
	return provider.StaticDataDirProvider{
		DataDir:        r.cfg.GetConversationDataDir(),
		DefaultDataDir: r.cfg.GetConversationDataDir(),
		ConversationID: r.cfg.GetConversationID(),
	}
}

// GetStrategy resolves a provider.Strategy for conversationID.
func (r *Registry) GetStrategy(conversationID string) (provider.Strategy, error) {
	var dataDir provider.ConversationDataDirProvider
	if r.resolver != nil && conversationID != "" {
		dataDir = r.resolver(conversationID)
	}
	if dataDir == nil {
		dataDir = r.defaultDataDir()
	}
	return r.ResolveStrategy(dataDir)
}

// ResolveStrategy constructs a provider.Strategy bound to dataDir.
func (r *Registry) ResolveStrategy(dataDir provider.ConversationDataDirProvider) (provider.Strategy, error) {
	if dataDir == nil {
		dataDir = r.defaultDataDir()
	}
	rawName := activeProviderName()
	name := CanonicalProviderName(rawName)
	useAPIToken := resolveAuthMode() == "api-token"

	switch name {
	case "mock":
		return mock.New(r.defaultDataDir()), nil
	case "gemini":
		return gemini.New(useAPIToken, dataDir), nil
	case "antigravity":
		return antigravity.New(useAPIToken, dataDir), nil
	case "claude-code":
		return claude.NewClaudeStrategy(useAPIToken, dataDir), nil
	case "cursor":
		return cursor.New(useAPIToken, dataDir), nil
	case "openai", "openai-codex":
		return codex.NewOpenaiCodexStrategy(useAPIToken, dataDir), nil
	case "pi":
		convID := dataDir.GetConversationID()
		if convID == "" {
			convID = "default"
		}
		r.mu.Lock()
		rt, ok := r.piRuntimes[convID]
		if !ok {
			rt = pi.NewRuntime()
			r.piRuntimes[convID] = rt
		}
		r.mu.Unlock()
		return pi.New(dataDir, rt, r.stopAllPiRuntimes), nil
	case "opencode", "opencodex":
		convID := dataDir.GetConversationID()
		var srv *opencode.OpencodeAppServer
		if convID != "" {
			r.mu.Lock()
			srv = r.opencodeServers[convID]
			if srv == nil {
				srv = opencode.NewOpencodeAppServer()
				r.opencodeServers[convID] = srv
			}
			r.mu.Unlock()
		}
		return opencode.NewOpencodeStrategy(dataDir, srv, r.stopAllOpencodeServers), nil
	default:
		return nil, fmt.Errorf("Unknown AGENT_PROVIDER: '%s'. Available: %s", rawName, strings.Join(providerNames, ", "))
	}
}

func (r *Registry) stopAllPiRuntimes() {
	r.mu.Lock()
	list := make([]*pi.PiRuntime, 0, len(r.piRuntimes))
	for _, rt := range r.piRuntimes {
		list = append(list, rt)
	}
	r.mu.Unlock()
	var wg sync.WaitGroup
	for _, rt := range list {
		wg.Add(1)
		go func(runtime *pi.PiRuntime) {
			defer wg.Done()
			_ = runtime.Stop(true)
		}(rt)
	}
	wg.Wait()
}

func (r *Registry) stopAllOpencodeServers() {
	r.mu.Lock()
	list := make([]*opencode.OpencodeAppServer, 0, len(r.opencodeServers))
	for _, srv := range r.opencodeServers {
		list = append(list, srv)
	}
	r.mu.Unlock()
	var wg sync.WaitGroup
	for _, srv := range list {
		wg.Add(1)
		go func(server *opencode.OpencodeAppServer) {
			defer wg.Done()
			server.Stop()
		}(srv)
	}
	wg.Wait()
}

// StopConversationRuntime stops warm servers and fences Claude on removal.
func (r *Registry) StopConversationRuntime(conversationID string, removed bool) {
	r.mu.Lock()
	piRt := r.piRuntimes[conversationID]
	if removed {
		delete(r.piRuntimes, conversationID)
	}
	ocSrv := r.opencodeServers[conversationID]
	if removed {
		delete(r.opencodeServers, conversationID)
	}
	r.mu.Unlock()

	if removed {
		claude.RetireConversation(conversationID)
	}
	if piRt != nil {
		_ = piRt.Stop(true)
	}
	if ocSrv != nil {
		ocSrv.Stop()
	}
}

// Shutdown stops all warm Pi runtimes and OpenCode app-servers concurrently.
func (r *Registry) Shutdown() {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		r.stopAllPiRuntimes()
	}()
	go func() {
		defer wg.Done()
		r.stopAllOpencodeServers()
	}()
	wg.Wait()
	provider.CleanupCodexRoleArgsDir()
}
