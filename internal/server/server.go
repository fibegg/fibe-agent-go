package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/browser"
	"github.com/fibegg/fibe-agent-go/internal/checkpoints"
	"github.com/fibegg/fibe-agent-go/internal/config"
	"github.com/fibegg/fibe-agent-go/internal/conversation"
	"github.com/fibegg/fibe-agent-go/internal/fibesync"
	"github.com/fibegg/fibe-agent-go/internal/github"
	"github.com/fibegg/fibe-agent-go/internal/logger"
	"github.com/fibegg/fibe-agent-go/internal/mcp"
	"github.com/fibegg/fibe-agent-go/internal/orchestrator"
	"github.com/fibegg/fibe-agent-go/internal/playgrounds"
	"github.com/fibegg/fibe-agent-go/internal/postinit"
	"github.com/fibegg/fibe-agent-go/internal/provider"
	"github.com/fibegg/fibe-agent-go/internal/proxy"
	"github.com/fibegg/fibe-agent-go/internal/registry"
	"github.com/fibegg/fibe-agent-go/internal/security"
	"github.com/fibegg/fibe-agent-go/internal/terminal"
	"github.com/fibegg/fibe-agent-go/internal/types"
	"github.com/fibegg/fibe-agent-go/internal/uploads"
	"github.com/fibegg/fibe-agent-go/internal/usage"
)

// Options configures server.App construction.
type Options struct {
	Config              *config.ConfigService
	ChatDistDir         string
	CredentialsInjected bool
	SkipWriteMCPConfig  bool
	DisableWatchers     bool
}

// App owns the fully wired fibe-agent HTTP/WebSocket server and all runtime subsystems.
type App struct {
	log                 *logger.Logger
	cfg                 *config.ConfigService
	chatDir             string
	credentialsInjected bool
	disableWatchers     bool

	conversations        *conversation.ConversationManager
	strategyRegistry     *registry.Registry
	sessions             *orchestrator.SessionRegistry
	uploads              *uploads.UploadsService
	playgroundBrowser    *playgrounds.PlaygroundBrowserService
	playgrounds          *playgrounds.PlaygroundsService
	playgroundWatcher    *playgrounds.PlaygroundWatcher
	agentFiles           *playgrounds.AgentFilesService
	playgroundsHandler   *playgrounds.PlaygroundsHandler
	agentFilesHandler    *playgrounds.AgentFilesHandler
	checkpoints          *checkpoints.FileCheckpointsService
	fibeSyncSettings     *fibesync.FibeSyncSettingsStore
	fibeSyncSettingsCtrl *fibesync.SettingsController
	fibeSync             *fibesync.FibeSyncService
	trafficStore         *proxy.ProviderTrafficStore
	proxy                *proxy.ProxyService
	providerUsage        *usage.ProviderUsageService
	localMCP             *mcp.LocalMCPService
	fibeMCPDaemon        *mcp.FibeMCPDaemonService
	githubTokens         *github.GithubTokenRefreshService
	terminal             *terminal.Manager
	orch                 *orchestrator.Orchestrator

	authGuard   *security.AuthGuard
	audit       *security.AuditService
	rateLimiter *security.RateLimiter

	httpHandler http.Handler
	httpServer  *http.Server

	bgCtx    context.Context
	bgCancel context.CancelFunc

	unsubPlayground func()

	wsConnectMu sync.Mutex
	wsClosed    bool // guarded by wsConnectMu
	wsMu        sync.Mutex
	wsClients   map[string]*wsClient
	wsWG        sync.WaitGroup

	shutdownOnce sync.Once
}

// NewApp wires all fibe-agent services, middleware, HTTP routes, and WebSocket handlers.
// Call Init(ctx) before serving requests.
func NewApp(opts Options) (*App, error) {
	cfg := opts.Config
	if cfg == nil {
		var err error
		cfg, err = config.NewConfigService()
		if err != nil {
			return nil, err
		}
	}

	_ = os.MkdirAll(cfg.GetDataDir(), 0o755)
	_ = os.MkdirAll(cfg.GetConversationDataDir(), 0o755)
	_ = os.MkdirAll(cfg.GetPlaygroundsDir(), 0o755)

	convMgr, err := conversation.NewConversationManager(conversation.Options{
		DataDir:         cfg.GetDataDir(),
		DefaultConvDir:  cfg.GetConversationDataDir(),
		EncryptionKey:   cfg.GetEncryptionKey(),
		DefaultModelFn:  cfg.GetDefaultModel,
		DefaultEffortFn: cfg.GetDefaultEffort,
	})
	if err != nil {
		return nil, fmt.Errorf("init conversation manager: %w", err)
	}

	stratReg := registry.New(cfg, func(convID string) provider.ConversationDataDirProvider {
		return &convDataDirAdapter{mgr: convMgr, convID: convID}
	})
	sessionReg := orchestrator.NewSessionRegistry(stratReg)

	uploadsSvc := uploads.NewUploadsService(uploads.Options{
		DefaultConversationDataDir: cfg.GetConversationDataDir,
		ConversationDataDir:        convMgr.DataDirFor,
		ConversationExists:         func(id string) bool { return convMgr.Get(id) != nil },
		DataDir:                    cfg.GetDataDir,
		OCRConversionMaxBytes: func() int64 {
			return int64(cfg.GetOCRConversionMaxBytes())
		},
		OCRConversionMaxOutputBytes: func() int64 {
			return int64(cfg.GetOCRConversionMaxOutputBytes())
		},
	})

	cliRunner := playgrounds.NewLocalPlaygroundsRunner(cfg, nil)
	browserSvc := playgrounds.NewPlaygroundBrowserService(cfg, cliRunner)
	playgroundsSvc := playgrounds.NewPlaygroundsService(cfg, browserSvc, cliRunner, nil)

	checkpointsSvc := checkpoints.NewFileCheckpointsService(
		&checkpointsPlaygroundsAdapter{svc: playgroundsSvc},
		&checkpointsConversationsAdapter{mgr: convMgr},
		sessionReg,
	)
	playgroundsSvc.SetMutationGuard(checkpointsSvc)
	browserSvc.SetMutationGuard(checkpointsSvc)

	agentFilesSvc := playgrounds.NewAgentFilesService(
		&playgrounds.DefaultWorkspaceResolver{
			Provider:                   cfg.GetAgentProvider(),
			DataDir:                    cfg.GetDataDir(),
			DefaultConversationDataDir: cfg.GetConversationDataDir(),
			ConversationExists: func(id string) bool {
				if id == conversation.DefaultConversationID || id == conversation.InboxConversationID {
					return true
				}
				return convMgr.Get(id) != nil
			},
		},
		playgroundsSvc,
	)

	playgroundWatcher := playgrounds.NewPlaygroundWatcher(cfg)

	fibeCfg := &fibeConfigAdapter{cfg: cfg}
	syncSettingsStore, err := fibesync.NewSettingsStore(cfg)
	if err != nil {
		_ = convMgr.Close()
		return nil, fmt.Errorf("init fibe sync settings store: %w", err)
	}
	fibeSyncSvc := fibesync.NewService(fibeCfg, fibesync.Options{
		SettingsStore: syncSettingsStore,
		StateFile:     filepath.Join(cfg.GetDataDir(), "fibe-sync-unsent.json"),
	})

	trafficStore := proxy.NewProviderTrafficStore(proxy.StoreOptions{
		DefaultDataDir: cfg.GetConversationDataDir(),
		DataDirFor:     convMgr.DataDirFor,
		ConversationExists: func(id string) bool {
			return convMgr.Get(id) != nil && !convMgr.IsRetiring(id)
		},
		EncryptionKey:      cfg.GetEncryptionKey(),
		OnSyncRawProviders: fibeSyncSvc.SyncRawProviders,
	})
	proxySvc := proxy.NewProxyService(trafficStore, proxy.ProxyServiceOptions{
		Settings: &captureSettingsAdapter{store: syncSettingsStore},
	})
	syncSettingsCtrl := fibesync.NewSettingsController(syncSettingsStore, proxySvc)

	providerUsageSvc := usage.NewService(usage.Options{
		DataDir: cfg.GetDataDir(),
		ResolveStrategy: func() usage.StrategyProvider {
			s, err := stratReg.GetStrategy(conversation.DefaultConversationID)
			if err != nil {
				return nil
			}
			return s
		},
		GetModel: func() string {
			if ms := convMgr.ModelStore(); ms != nil {
				return ms.Get()
			}
			return cfg.GetDefaultModel()
		},
	})

	localMCP := mcp.NewLocalMCPService()
	browserOpts := browser.FromEnvironment(cfg.GetFibeAgentID(), cfg.GetDataDir())
	if cfg.GetAgentPassword() != "" {
		manager := browser.New(browserOpts, func(conv string) {
			sessionReg.BroadcastToConversation(conv, "browser_updated", map[string]any{})
		})
		if manager.State("").Available {
			localMCP.Browser = manager
		}
	}

	rewriteMCPConfigs := func() {
		if opts.SkipWriteMCPConfig {
			return
		}
		launch := localMCP.GetServerLaunch()
		envCopy := make(map[string]string, len(launch.Env))
		for k, v := range launch.Env {
			envCopy[k] = v
		}
		config.WriteMcpConfig(map[string]config.McpServerEntry{
			"fibe-local": {
				Command: launch.Command,
				Args:    append([]string(nil), launch.Args...),
				Env:     envCopy,
			},
		})
	}

	fibeMCPDaemon := mcp.NewFibeMCPDaemonService(mcp.DaemonConfig{
		DataDir: cfg.GetDataDir(),
		OnOverrideChange: func(ov *mcp.MCPServerEntry) {
			if ov == nil {
				config.SetManagedFibeMcpOverride(nil)
				return
			}
			config.SetManagedFibeMcpOverride(&config.McpServerEntry{
				ServerURL: ov.ServerURL,
				Type:      ov.Type,
			})
		},
		OnRewriteConfigs: rewriteMCPConfigs,
	})

	githubTokensSvc := github.NewService(fibeCfg, github.Options{
		Playgrounds:    &githubRepoAdapter{svc: playgroundsSvc},
		WriteMCPConfig: rewriteMCPConfigs,
	})

	terminalMgr := terminal.NewManager(terminal.ManagerOptions{
		MaxSessions:       cfg.GetWebsocketMaxConnections(),
		GetPlaygroundsDir: cfg.GetPlaygroundsDir,
		GetAgentPassword:  cfg.GetAgentPassword,
	})

	orch := orchestrator.New(orchestrator.Options{
		Config:              cfg,
		ConversationManager: convMgr,
		SessionRegistry:     sessionReg,
		StrategyRegistry:    stratReg,
		Uploads:             uploadsSvc,
		Playgrounds:         playgroundsSvc,
		FibeSync:            fibeSyncSvc,
		LocalMCP:            localMCP,
		FibeMCPDaemon:       fibeMCPDaemon,
		HoldProviderTurn:    proxySvc.HoldProviderTurn,
		ProviderUsage:       providerUsageSvc,
		Checkpoints:         checkpointsSvc,
		SkipWriteMCPConfig:  opts.SkipWriteMCPConfig,
	})

	chatDir := opts.ChatDistDir
	if chatDir == "" {
		chatDir = ResolveChatDistDir()
	}

	bgCtx, bgCancel := context.WithCancel(context.Background())

	app := &App{
		log:                  logger.New("Bootstrap"),
		cfg:                  cfg,
		chatDir:              chatDir,
		credentialsInjected:  opts.CredentialsInjected,
		disableWatchers:      opts.DisableWatchers,
		conversations:        convMgr,
		strategyRegistry:     stratReg,
		sessions:             sessionReg,
		uploads:              uploadsSvc,
		playgroundBrowser:    browserSvc,
		playgrounds:          playgroundsSvc,
		playgroundWatcher:    playgroundWatcher,
		agentFiles:           agentFilesSvc,
		playgroundsHandler:   playgrounds.NewPlaygroundsHandler(playgroundsSvc, browserSvc),
		agentFilesHandler:    playgrounds.NewAgentFilesHandler(agentFilesSvc),
		checkpoints:          checkpointsSvc,
		fibeSyncSettings:     syncSettingsStore,
		fibeSyncSettingsCtrl: syncSettingsCtrl,
		fibeSync:             fibeSyncSvc,
		trafficStore:         trafficStore,
		proxy:                proxySvc,
		providerUsage:        providerUsageSvc,
		localMCP:             localMCP,
		fibeMCPDaemon:        fibeMCPDaemon,
		githubTokens:         githubTokensSvc,
		terminal:             terminalMgr,
		orch:                 orch,
		authGuard:            security.NewAuthGuard(cfg.GetAgentPassword),
		audit:                security.NewAuditService(cfg.GetConversationDataDir),
		rateLimiter:          security.NewRateLimiter(),
		bgCtx:                bgCtx,
		bgCancel:             bgCancel,
		wsClients:            make(map[string]*wsClient),
	}

	// Wire HTTP middleware stack (matching main.ts):
	//   requestLogging -> SecurityHeaders+CORS -> URLValidation -> ServeMux
	hdrCfg := security.NewSecurityHeadersFromEnv()
	corsCfg := security.GetCORSOriginFromEnv()

	var handler http.Handler = app.buildMux()
	handler = security.URLValidationMiddleware(handler)
	handler = security.SecurityMiddleware(hdrCfg, corsCfg)(handler)
	handler = requestLoggingMiddleware(handler)
	app.httpHandler = handler

	return app, nil
}

// Init runs module initialization hooks in exact startup order:
// rate-limiter sweep, MITM proxy (if enabled), playground watcher, GitHub token refresh,
// and Orchestrator.Init (MCP daemon, MCP configs, hydration, crash recovery).
func (a *App) Init(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	a.rateLimiter.StartPeriodicSweep(a.bgCtx)

	if err := a.proxy.Init(ctx); err != nil {
		a.log.Warn(fmt.Sprintf("Failed to initialize provider traffic capture proxy: %v", err))
	}

	a.unsubPlayground = a.playgroundWatcher.Subscribe(func() {
		a.sessions.Broadcast(types.WSEventPlaygroundChanged, nil)
	})
	if !a.disableWatchers {
		if err := a.playgroundWatcher.Start(); err != nil {
			a.log.Warn(fmt.Sprintf("Failed to start playground watcher: %v", err))
		}
	}

	a.githubTokens.Init(ctx)

	if err := a.orch.Init(ctx); err != nil {
		return err
	}

	if a.credentialsInjected {
		a.orch.SetAuthenticated(true)
		a.orch.EnsureStrategySettings()
	}

	return nil
}

// ServeHTTP dispatches WebSocket upgrades directly (preserving raw TCP hijacking for
// /ws, /ws-terminal, and destroying unknown upgrade sockets) and forwards normal HTTP
// requests through the full security/logging/validation middleware pipeline.
func (a *App) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if isWebSocketUpgrade(r) {
		a.handleWebSocketUpgrade(w, r)
		return
	}
	a.httpHandler.ServeHTTP(w, r)
}

// Handler returns the top-level http.Handler for the server.
func (a *App) Handler() http.Handler {
	return a
}

// ListenAndServe binds HOST:PORT (default 0.0.0.0:3000), runs post-init recovery & startup,
// and serves until ctx is canceled, then performs graceful shutdown.
func (a *App) ListenAndServe(ctx context.Context) error {
	host := strings.TrimSpace(os.Getenv("HOST"))
	if host == "" {
		host = "0.0.0.0"
	}
	port := a.cfg.GetPort()
	addr := net.JoinHostPort(host, strconv.Itoa(port))

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}

	srv := &http.Server{
		Handler:           a,
		ReadHeaderTimeout: 30 * time.Second,
	}
	a.httpServer = srv

	a.log.Log(fmt.Sprintf("Application is running on: http://localhost:%d/api", port))
	a.log.Log("WebSocket server listening on paths /ws and /ws-terminal")

	postinit.RecoverPostInitOnBoot(a.cfg.GetConversationDataDir())
	_, _ = postinit.StartPostInitOnce(
		a.cfg.GetConversationDataDir(),
		a.cfg.GetPostInitScript(),
		a.cfg.GetPlaygroundsDir(),
	)

	errCh := make(chan error, 1)
	go func() {
		if serveErr := srv.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
			return
		}
		errCh <- nil
	}()

	select {
	case serveErr := <-errCh:
		shutCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		_ = a.Shutdown(shutCtx)
		return serveErr
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		_ = a.Shutdown(shutCtx)
		<-errCh
		return nil
	}
}

// Shutdown gracefully stops the HTTP server, WebSockets, PTYs, watchers, MCP daemons,
// provider runtimes, proxy, sync workers, and stores without leaking goroutines or children.
func (a *App) Shutdown(ctx context.Context) error {
	var firstErr error
	a.shutdownOnce.Do(func() {
		a.orch.BeginShutdown()
		if ctx == nil {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
		}

		if a.httpServer != nil {
			if err := a.httpServer.Shutdown(ctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
				firstErr = err
			}
		}

		a.closeAllChatWebSockets()
		a.terminal.Shutdown()

		if a.unsubPlayground != nil {
			a.unsubPlayground()
		}
		if a.playgroundWatcher != nil {
			_ = a.playgroundWatcher.Close()
		}

		if a.localMCP.Browser != nil {
			a.localMCP.Browser.Shutdown()
		}
		a.localMCP.Close()
		a.orch.Close()
		a.strategyRegistry.Shutdown()
		a.fibeMCPDaemon.Stop()
		a.githubTokens.Close()
		a.providerUsage.Close()
		_ = a.proxy.Close(ctx)
		_ = a.trafficStore.Close()
		a.fibeSync.Close()
		if err := a.conversations.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		a.bgCancel()
	})
	return firstErr
}

// --- Accessors for tests and diagnostics ---

func (a *App) Config() *config.ConfigService                          { return a.cfg }
func (a *App) Orchestrator() *orchestrator.Orchestrator               { return a.orch }
func (a *App) SessionRegistry() *orchestrator.SessionRegistry         { return a.sessions }
func (a *App) ConversationManager() *conversation.ConversationManager { return a.conversations }
func (a *App) LocalMCP() *mcp.LocalMCPService                         { return a.localMCP }
func (a *App) Terminal() *terminal.Manager                            { return a.terminal }
func (a *App) Checkpoints() *checkpoints.FileCheckpointsService       { return a.checkpoints }

// --- Cross-package wiring adapters ---

type convDataDirAdapter struct {
	mgr    *conversation.ConversationManager
	convID string
}

func (a *convDataDirAdapter) GetConversationDataDir() string {
	return a.mgr.DataDirFor(a.convID)
}

func (a *convDataDirAdapter) GetDefaultConversationDataDir() string {
	return a.mgr.DataDirFor(conversation.DefaultConversationID)
}

func (a *convDataDirAdapter) GetConversationID() string {
	return a.convID
}

type fibeConfigAdapter struct {
	cfg *config.ConfigService
}

func (a *fibeConfigAdapter) IsFibeSyncEnabled() bool    { return a.cfg.IsFibeSyncEnabled() }
func (a *fibeConfigAdapter) IsFibeHydrateEnabled() bool { return a.cfg.IsFibeHydrateEnabled() }
func (a *fibeConfigAdapter) GetFibeApiUrl() string      { return a.cfg.GetFibeAPIURL() }
func (a *fibeConfigAdapter) GetFibeApiKey() string      { return a.cfg.GetFibeAPIKey() }
func (a *fibeConfigAdapter) GetFibeAgentId() string     { return a.cfg.GetFibeAgentID() }
func (a *fibeConfigAdapter) GetFibeOwnerProofHeaders() map[string]string {
	h, err := a.cfg.GetFibeOwnerProofHeaders()
	if err != nil {
		return nil
	}
	return h
}

type captureSettingsAdapter struct {
	store *fibesync.FibeSyncSettingsStore
}

func (a *captureSettingsAdapter) GetRawProviderCapture() bool {
	return a.store.Get().RawProviderCapture
}

type checkpointsPlaygroundsAdapter struct {
	svc *playgrounds.PlaygroundsService
}

func (a *checkpointsPlaygroundsAdapter) GetRepos(ctx context.Context) ([]checkpoints.RepoInfo, error) {
	repos, err := a.svc.GetRepos(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]checkpoints.RepoInfo, len(repos))
	for i, r := range repos {
		out[i] = checkpoints.RepoInfo{
			Service:  r.Service,
			RepoRoot: r.RepoRoot,
			Branch:   r.Branch,
		}
	}
	return out, nil
}

func (a *checkpointsPlaygroundsAdapter) RequireRepoDir(ctx context.Context, repo string) (string, error) {
	return a.svc.RequireRepoDir(ctx, repo)
}

type checkpointsConversationsAdapter struct {
	mgr *conversation.ConversationManager
}

func (a *checkpointsConversationsAdapter) GetConversation(id string) (checkpoints.ConversationInfo, bool) {
	b := a.mgr.Get(id)
	if b == nil {
		return checkpoints.ConversationInfo{}, false
	}
	return checkpoints.ConversationInfo{Readonly: b.Meta.Readonly}, true
}

func (a *checkpointsConversationsAdapter) IsRetiring(id string) bool {
	return a.mgr.IsRetiring(id)
}

type githubRepoAdapter struct {
	svc *playgrounds.PlaygroundsService
}

func (a *githubRepoAdapter) GetRepos(ctx context.Context) ([]github.PlaygroundRepo, error) {
	repos, err := a.svc.GetRepos(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]github.PlaygroundRepo, len(repos))
	for i, r := range repos {
		out[i] = github.PlaygroundRepo{
			Repository: r.Repository,
			RepoRoot:   r.RepoRoot,
		}
	}
	return out, nil
}
