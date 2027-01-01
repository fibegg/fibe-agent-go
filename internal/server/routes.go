package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/conversation"
	"github.com/fibegg/fibe-agent-go/internal/fibesync"
	"github.com/fibegg/fibe-agent-go/internal/mcp"
	"github.com/fibegg/fibe-agent-go/internal/orchestrator"
	"github.com/fibegg/fibe-agent-go/internal/postinit"
	"github.com/fibegg/fibe-agent-go/internal/registry"
	"github.com/fibegg/fibe-agent-go/internal/security"
	"github.com/fibegg/fibe-agent-go/internal/stores"
	"github.com/fibegg/fibe-agent-go/internal/types"
)

const maxJSONBodyBytes = 25 * 1024 * 1024 // 25 MiB (supports inline base64 images/audio)

var (
	requestIDUUIDRe       = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	storeGenerationUUIDRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	anyUUIDRe             = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

// RuntimeConfig matches RuntimeConfigController's exact JSON schema for GET /api/runtime-config.
type RuntimeConfig struct {
	QuestionForms         bool    `json:"questionForms"`
	FileCheckpoints       bool    `json:"fileCheckpoints"`
	SessionActions        bool    `json:"sessionActions"`
	UserAvatarURL         *string `json:"userAvatarUrl"`
	UserAvatarBase64      *string `json:"userAvatarBase64"`
	AssistantAvatarURL    *string `json:"assistantAvatarUrl"`
	AssistantAvatarBase64 *string `json:"assistantAvatarBase64"`
	AgentProvider         *string `json:"agentProvider"`
	AgentProviderLabel    *string `json:"agentProviderLabel"`
	Simplicate            bool    `json:"simplicate"`
	LockChatModel         bool    `json:"lockChatModel"`
	StructuredOutput      bool    `json:"structuredOutput"`
	RequestReplyLink      bool    `json:"requestReplyLink"`
}

type sendMessageSuccess struct {
	Accepted       bool   `json:"accepted"`
	Resolution     string `json:"resolution,omitempty"`
	FallbackReason string `json:"fallbackReason,omitempty"`
	MessageID      string `json:"messageId"`
	ConversationID string `json:"conversationId,omitempty"`
	ResolvedPolicy string `json:"resolvedPolicy,omitempty"`
	ExecutionState string `json:"executionState,omitempty"`
}

type queueDeleteResponse struct {
	Accepted       bool   `json:"accepted"`
	Removed        bool   `json:"removed"`
	ConversationID string `json:"conversationId,omitempty"`
	QueueCount     *int   `json:"queueCount,omitempty"`
	MessageID      string `json:"messageId,omitempty"`
}

type queueUpdateResponse struct {
	Accepted       bool   `json:"accepted"`
	Updated        bool   `json:"updated"`
	ConversationID string `json:"conversationId,omitempty"`
	QueueCount     *int   `json:"queueCount,omitempty"`
	MessageID      string `json:"messageId,omitempty"`
}

type queueReorderResponse struct {
	Accepted       bool   `json:"accepted"`
	Reordered      bool   `json:"reordered"`
	ConversationID string `json:"conversationId,omitempty"`
	QueueCount     *int   `json:"queueCount,omitempty"`
}

func (a *App) buildMux() *http.ServeMux {
	mux := http.NewServeMux()

	// Helper wrappers matching NestJS guard/interceptor order:
	//   RateLimiter -> (optional AuthGuard) -> AuditMiddleware -> Handler
	unguarded := func(bucket string, limit int, h http.HandlerFunc) http.Handler {
		var chain http.Handler = h
		chain = security.AuditMiddleware(a.audit)(chain)
		chain = a.rateLimiter.Middleware(bucket, limit, security.RateLimitWindow, chain)
		return chain
	}
	guardedWithLimit := func(bucket string, limit int, h http.HandlerFunc) http.Handler {
		var chain http.Handler = h
		chain = security.AuditMiddleware(a.audit)(chain)
		chain = a.authGuard.Middleware(chain)
		chain = a.rateLimiter.Middleware(bucket, limit, security.RateLimitWindow, chain)
		return chain
	}
	guarded := func(bucket string, h http.HandlerFunc) http.Handler {
		return guardedWithLimit(bucket, security.RateLimitDefault, h)
	}

	// --- Unguarded Routes ---
	mux.Handle("GET /api/health", unguarded("GET:/api/health", security.RateLimitPolling, a.handleHealth))
	mux.Handle("POST /api/auth/login", unguarded("POST:/api/auth/login", security.RateLimitLogin, security.LoginHandler(a.cfg.GetAgentPassword)))
	mux.Handle("GET /api/runtime-config", unguarded("GET:/api/runtime-config", security.RateLimitDefault, a.handleRuntimeConfig))

	// --- Init Status ---
	mux.Handle("GET /api/init-status", guarded("GET:/api/init-status", a.handleGetInitStatus))
	mux.Handle("POST /api/init-status/retry", guarded("POST:/api/init-status/retry", a.handleRetryInitStatus))

	// --- Data Privacy ---
	mux.Handle("GET /api/data-privacy/export", guarded("GET:/api/data-privacy/export", a.handleDataPrivacyExport))
	mux.Handle("DELETE /api/data-privacy", guarded("DELETE:/api/data-privacy", a.handleDataPrivacyDelete))

	// --- Agent Mode ---
	mux.Handle("GET /api/agent-mode", guarded("GET:/api/agent-mode", a.handleGetAgentMode))
	mux.Handle("POST /api/agent-mode", guarded("POST:/api/agent-mode", a.handleSetAgentMode))

	// --- Model Options ---
	mux.Handle("GET /api/model-options", guarded("GET:/api/model-options", a.handleGetModelOptions))
	mux.Handle("POST /api/model-options/refresh", guarded("POST:/api/model-options/refresh", a.handleRefreshModelOptions))

	// --- Legacy Root Messages ---
	mux.Handle("GET /api/messages", guarded("GET:/api/messages", a.handleGetMessages))

	// --- Legacy Root Activities ---
	mux.Handle("GET /api/activities", guarded("GET:/api/activities", a.handleGetActivities))
	mux.Handle("GET /api/activities/by-entry/{entryId}", guarded("GET:/api/activities/by-entry/:entryId", a.handleGetActivityByStoryEntry))
	mux.Handle("GET /api/activities/{activityId}/{storyId}", guarded("GET:/api/activities/:activityId/:storyId", a.handleGetActivityAndStory))
	mux.Handle("GET /api/activities/{activityId}", guarded("GET:/api/activities/:activityId", a.handleGetActivityByID))

	// --- Root Agent Controls ---
	mux.Handle("GET /api/agent/status", guardedWithLimit("GET:/api/agent/status", security.RateLimitPolling, a.handleAgentStatus))
	mux.Handle("POST /api/agent/send-message", guarded("POST:/api/agent/send-message", a.handleRootSendMessage))
	mux.Handle("POST /api/agent/interrupt", guarded("POST:/api/agent/interrupt", a.handleRootInterrupt))
	mux.Handle("DELETE /api/agent/queue/{turnId}", guarded("DELETE:/api/agent/queue/:turnId", a.handleRootDeleteQueuedTurn))
	mux.Handle("PATCH /api/agent/queue/{turnId}", guarded("PATCH:/api/agent/queue/:turnId", a.handleRootUpdateQueuedTurn))
	mux.Handle("POST /api/agent/queue/reorder", guarded("POST:/api/agent/queue/reorder", a.handleRootReorderQueue))

	// --- Conversations ---
	mux.Handle("GET /api/conversations", guarded("GET:/api/conversations", a.handleListConversations))
	mux.Handle("POST /api/conversations", guarded("POST:/api/conversations", a.handleCreateConversation))
	mux.Handle("PATCH /api/conversations/{id}/title", guarded("PATCH:/api/conversations/:id/title", a.handleSetConversationTitle))
	mux.Handle("PATCH /api/conversations/{id}", guarded("PATCH:/api/conversations/:id", a.handleUpdateConversation))
	mux.Handle("DELETE /api/conversations/{id}", guarded("DELETE:/api/conversations/:id", a.handleDeleteConversation))
	mux.Handle("GET /api/conversations/{id}/messages", guarded("GET:/api/conversations/:id/messages", a.handleConversationMessages))
	mux.Handle("GET /api/conversations/{id}/activities", guarded("GET:/api/conversations/:id/activities", a.handleConversationActivities))
	mux.Handle("GET /api/conversations/{id}/requests/{requestId}", guarded("GET:/api/conversations/:id/requests/:requestId", a.handleConversationRequestState))
	mux.Handle("GET /api/conversations/{id}/live", guarded("GET:/api/conversations/:id/live", a.handleConversationLive))
	mux.Handle("POST /api/conversations/{id}/prompts/{promptId}/answer", guarded("POST:/api/conversations/:id/prompts/:promptId/answer", a.handleConversationAnswerPrompt))
	mux.Handle("GET /api/conversations/{id}/session-actions", guarded("GET:/api/conversations/:id/session-actions", a.handleConversationSessionActions))
	mux.Handle("POST /api/conversations/{id}/fork", guarded("POST:/api/conversations/:id/fork", a.handleConversationFork))
	mux.Handle("POST /api/conversations/{id}/compact", guarded("POST:/api/conversations/:id/compact", a.handleConversationCompact))
	mux.Handle("GET /api/conversations/{id}/provider-traffic", guarded("GET:/api/conversations/:id/provider-traffic", a.handleConversationProviderTraffic))
	mux.Handle("POST /api/conversations/{id}/agent/send-message", guarded("POST:/api/conversations/:id/agent/send-message", a.handleConversationSendMessage))
	mux.Handle("POST /api/conversations/{id}/agent/interrupt", guarded("POST:/api/conversations/:id/agent/interrupt", a.handleConversationInterrupt))
	mux.Handle("DELETE /api/conversations/{id}/queue/{turnId}", guarded("DELETE:/api/conversations/:id/queue/:turnId", a.handleConversationDeleteQueuedTurn))
	mux.Handle("PATCH /api/conversations/{id}/queue/{turnId}", guarded("PATCH:/api/conversations/:id/queue/:turnId", a.handleConversationUpdateQueuedTurn))
	mux.Handle("POST /api/conversations/{id}/queue/reorder", guarded("POST:/api/conversations/:id/queue/reorder", a.handleConversationReorderQueue))

	// --- Uploads ---
	mux.Handle("POST /api/uploads", guarded("POST:/api/uploads", a.uploads.HandleUploadHTTP))
	mux.Handle("GET /api/uploads/{filename}", guarded("GET:/api/uploads/:filename", func(w http.ResponseWriter, r *http.Request) {
		a.uploads.HandleDownloadHTTP(w, r, r.PathValue("filename"))
	}))

	// --- Local MCP Loopback Tool Endpoint ---
	mux.Handle("POST /api/local-tool-call", guarded("POST:/api/local-tool-call", a.handleLocalToolCall))

	// --- Fibe Sync Settings ---
	mux.Handle("GET /api/fibe-sync-settings", guarded("GET:/api/fibe-sync-settings", a.handleGetFibeSyncSettings))
	mux.Handle("PATCH /api/fibe-sync-settings", guarded("PATCH:/api/fibe-sync-settings", a.handlePatchFibeSyncSettings))

	// --- Provider Traffic & Provider Usage ---
	mux.Handle("GET /api/provider-traffic", guarded("GET:/api/provider-traffic", a.handleGetProviderTraffic))
	mux.Handle("GET /api/provider-usage", guarded("GET:/api/provider-usage", a.handleGetProviderUsage))
	mux.Handle("POST /api/provider-usage/refresh", guarded("POST:/api/provider-usage/refresh", a.handleRefreshProviderUsage))

	// --- Playgrounds & Checkpoints ---
	mux.Handle("GET /api/playgrounds", guarded("GET:/api/playgrounds", a.playgroundsHandler.HandleGetTree))
	mux.Handle("GET /api/playgrounds/stats", guarded("GET:/api/playgrounds/stats", a.playgroundsHandler.HandleGetStats))
	mux.Handle("GET /api/playgrounds/urls", guarded("GET:/api/playgrounds/urls", a.playgroundsHandler.HandleGetURLs))
	mux.Handle("GET /api/playgrounds/repos", guarded("GET:/api/playgrounds/repos", a.playgroundsHandler.HandleGetRepos))
	mux.Handle("GET /api/playgrounds/preview-diagnostics", guarded("GET:/api/playgrounds/preview-diagnostics", a.playgroundsHandler.HandlePreviewDiagnostics))
	mux.Handle("POST /api/playgrounds/checkpoints", guarded("POST:/api/playgrounds/checkpoints", a.checkpoints.HandleHTTP))
	mux.Handle("GET /api/playgrounds/diff", guarded("GET:/api/playgrounds/diff", a.playgroundsHandler.HandleGetDiff))
	mux.Handle("POST /api/playgrounds/git-stage", guarded("POST:/api/playgrounds/git-stage", a.playgroundsHandler.HandleGitStage))
	mux.Handle("POST /api/playgrounds/git-unstage", guarded("POST:/api/playgrounds/git-unstage", a.playgroundsHandler.HandleGitUnstage))
	mux.Handle("POST /api/playgrounds/git-commit", guarded("POST:/api/playgrounds/git-commit", a.playgroundsHandler.HandleGitCommit))
	mux.Handle("POST /api/playgrounds/git-branch", guarded("POST:/api/playgrounds/git-branch", a.playgroundsHandler.HandleGitBranch))
	mux.Handle("POST /api/playgrounds/git-push", guarded("POST:/api/playgrounds/git-push", a.playgroundsHandler.HandleGitPush))
	mux.Handle("POST /api/playgrounds/git-pr", guarded("POST:/api/playgrounds/git-pr", a.playgroundsHandler.HandleGitPR))
	mux.Handle("GET /api/playgrounds/file", guarded("GET:/api/playgrounds/file", a.playgroundsHandler.HandleGetFile))
	mux.Handle("GET /api/playgrounds/file/raw", guarded("GET:/api/playgrounds/file/raw", a.playgroundsHandler.HandleGetRawFile))
	mux.Handle("PUT /api/playgrounds/file", guarded("PUT:/api/playgrounds/file", a.playgroundsHandler.HandleSaveFile))
	mux.Handle("POST /api/playgrounds/upload", guarded("POST:/api/playgrounds/upload", a.playgroundsHandler.HandleUpload))
	mux.Handle("GET /api/playgrounds/browse", guarded("GET:/api/playgrounds/browse", a.playgroundsHandler.HandleBrowse))
	mux.Handle("POST /api/playgrounds/link", guarded("POST:/api/playgrounds/link", a.playgroundsHandler.HandleLink))
	mux.Handle("POST /api/playgrounds/unlink", guarded("POST:/api/playgrounds/unlink", a.playgroundsHandler.HandleUnlink))
	mux.Handle("GET /api/playgrounds/current", guarded("GET:/api/playgrounds/current", a.playgroundsHandler.HandleCurrent))

	// --- Agent Files ---
	mux.Handle("GET /api/agent-files", guarded("GET:/api/agent-files", a.agentFilesHandler.HandleGetTree))
	mux.Handle("GET /api/agent-files/stats", guarded("GET:/api/agent-files/stats", a.agentFilesHandler.HandleGetStats))
	mux.Handle("GET /api/agent-files/file", guarded("GET:/api/agent-files/file", a.agentFilesHandler.HandleGetFile))
	mux.Handle("GET /api/agent-files/file/raw", guarded("GET:/api/agent-files/file/raw", a.agentFilesHandler.HandleGetRawFile))
	mux.Handle("PUT /api/agent-files/file", guarded("PUT:/api/agent-files/file", a.agentFilesHandler.HandleSaveFile))
	mux.Handle("POST /api/agent-files/upload", guarded("POST:/api/agent-files/upload", a.agentFilesHandler.HandleUpload))

	a.browserRoutes(mux)
	// --- Static files, SPA index fallback, and unmatched /api/* 404 ---
	mux.HandleFunc("/", a.handleStaticOrSPA)

	return mux
}

// --- Handlers ---

func (a *App) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (a *App) handleRuntimeConfig(w http.ResponseWriter, _ *http.Request) {
	agentProvider := strings.TrimSpace(os.Getenv("AGENT_PROVIDER"))
	if agentProvider == "" {
		agentProvider = registry.DefaultProvider
	}

	forkOK, compactOK := registry.ProviderSupportsSessionActions(agentProvider)
	sessionActions := forkOK || compactOK
	structuredOutput := false
	if a.strategyRegistry != nil {
		if strat, err := a.strategyRegistry.GetStrategy(conversation.DefaultConversationID); err == nil && strat != nil {
			structuredOutput = strat.SupportsStructuredOutput()
		}
	}

	label := providerLabel(agentProvider)
	writeJSON(w, http.StatusOK, RuntimeConfig{
		QuestionForms:         true,
		FileCheckpoints:       true,
		SessionActions:        sessionActions,
		UserAvatarURL:         optTrimmedEnv("USER_AVATAR_URL"),
		UserAvatarBase64:      optTrimmedEnv("USER_AVATAR_BASE64"),
		AssistantAvatarURL:    optTrimmedEnv("ASSISTANT_AVATAR_URL"),
		AssistantAvatarBase64: optTrimmedEnv("ASSISTANT_AVATAR_BASE64"),
		AgentProvider:         &agentProvider,
		AgentProviderLabel:    label,
		Simplicate:            isTruthyEnv(os.Getenv("SIMPLICATE")),
		LockChatModel:         isTruthyEnv(os.Getenv("LOCK_CHAT_MODEL")),
		StructuredOutput:      structuredOutput,
		RequestReplyLink:      true,
	})
}

func (a *App) handleGetInitStatus(w http.ResponseWriter, _ *http.Request) {
	resp := postinit.GetInitStatusResponse(
		a.cfg.GetConversationDataDir(),
		a.cfg.GetPostInitScript(),
		a.cfg.GetSystemPrompt(),
	)
	writeJSON(w, http.StatusOK, resp)
}

func (a *App) handleRetryInitStatus(w http.ResponseWriter, _ *http.Request) {
	_, err := postinit.StartRetryPostInitFailed(
		a.cfg.GetConversationDataDir(),
		a.cfg.GetPostInitScript(),
		a.cfg.GetPlaygroundsDir(),
	)
	if err != nil {
		if errors.Is(err, postinit.ErrPostInitConflict) {
			security.WriteHTTPError(w, http.StatusConflict, err.Error())
			return
		}
		security.WriteUnhandledError(w, err)
		return
	}
	resp := postinit.GetInitStatusResponse(
		a.cfg.GetConversationDataDir(),
		a.cfg.GetPostInitScript(),
		a.cfg.GetSystemPrompt(),
	)
	writeJSON(w, http.StatusCreated, resp)
}

func (a *App) handleDataPrivacyExport(w http.ResponseWriter, _ *http.Request) {
	bundle, err := a.conversations.GetOrCreate(conversation.DefaultConversationID)
	if err != nil {
		security.WriteUnhandledError(w, err)
		return
	}
	storedMsgs := bundle.MessageStore.All()
	publicMsgs := make([]types.PublicMessage, len(storedMsgs))
	for i, m := range storedMsgs {
		publicMsgs[i] = types.ToPublicMessage(m)
	}
	activities := bundle.ActivityStore.All()
	if activities == nil {
		activities = []types.StoredActivityEntry{}
	}

	w.Header().Set("Content-Disposition", `attachment; filename="fibe_agent_data_export.json"`)
	writeJSON(w, http.StatusOK, map[string]any{
		"messages":    publicMsgs,
		"activities":  activities,
		"model":       a.orch.EffectiveModel(),
		"effort":      a.orch.EffectiveEffort(),
		"exported_at": time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
		"agent_id":    a.cfg.GetConversationID(),
	})
}

func (a *App) handleDataPrivacyDelete(w http.ResponseWriter, _ *http.Request) {
	erased := a.conversations.EraseDefault(func() {
		if a.checkpoints != nil {
			a.checkpoints.Clear(conversation.DefaultConversationID)
		}
		a.sessions.DestroyConversation(conversation.DefaultConversationID)
		a.fibeSync.Forget(conversation.DefaultConversationID)
		a.trafficStore.Forget(conversation.DefaultConversationID)
	})
	// Again after removal: a read in between would have reloaded the old file.
	a.trafficStore.Forget(conversation.DefaultConversationID)
	if !erased {
		security.WriteHTTPError(w, http.StatusInternalServerError, "Failed to delete conversation data")
		return
	}
	// The model and effort of the Agent are kept with the default conversation, so they are back at their defaults.
	a.sessions.Broadcast(types.WSEventModelUpdated, map[string]any{"model": a.orch.EffectiveModel()})
	a.sessions.Broadcast(types.WSEventEffortUpdated, map[string]any{"effort": a.orch.EffectiveEffort()})
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"message": "Data deleted successfully",
	})
}

func (a *App) handleGetAgentMode(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"mode": a.orch.GetAgentMode()})
}

func (a *App) handleSetAgentMode(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Mode string `json:"mode"`
	}
	if err := decodeOptionalJSONBody(r, &body); err != nil {
		security.WriteHTTPError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	resolved := a.orch.SetAgentMode(body.Mode)
	if resolved == "" {
		security.WriteHTTPError(
			w,
			http.StatusBadRequest,
			fmt.Sprintf(`Invalid mode "%s". Valid keys: exploring, casting, overseeing, build`, body.Mode),
		)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"mode":    resolved,
	})
}

func (a *App) handleGetModelOptions(w http.ResponseWriter, r *http.Request) {
	opts, err := a.orch.GetModelOptions(r.Context())
	if err != nil {
		security.WriteUnhandledError(w, err)
		return
	}
	if opts == nil {
		opts = []string{}
	}
	writeJSON(w, http.StatusOK, opts)
}

func (a *App) handleRefreshModelOptions(w http.ResponseWriter, r *http.Request) {
	opts, err := a.orch.RefreshModelOptions(r.Context())
	if err != nil {
		security.WriteUnhandledError(w, err)
		return
	}
	if opts == nil {
		opts = []string{}
	}
	writeJSON(w, http.StatusOK, opts)
}

func (a *App) handleGetMessages(w http.ResponseWriter, r *http.Request) {
	var bundle *conversation.ConversationBundle
	vals, hasConvID := r.URL.Query()["conversationId"]
	if hasConvID {
		if len(vals) != 1 || strings.TrimSpace(vals[0]) == "" {
			security.WriteHTTPError(w, http.StatusBadRequest, "conversationId must be a non-empty string")
			return
		}
		bundle = a.conversations.Get(vals[0])
		if bundle == nil {
			security.WriteHTTPError(w, http.StatusNotFound, "Conversation not found")
			return
		}
	} else {
		var err error
		bundle, err = a.conversations.GetOrCreate(conversation.DefaultConversationID)
		if err != nil {
			security.WriteUnhandledError(w, err)
			return
		}
		if bundle.MessageStore.Count() == 0 {
			if inbox := a.conversations.Get(conversation.InboxConversationID); inbox != nil {
				bundle = inbox
			}
		}
	}

	enriched := stores.EnrichMessagesWithActivityUsage(bundle.MessageStore.All(), bundle.ActivityStore.All())
	if enriched == nil {
		enriched = []types.PublicMessage{}
	}
	writeJSON(w, http.StatusOK, enriched)
}

func (a *App) defaultActivityStore() (*stores.ActivityStore, error) {
	b, err := a.conversations.GetOrCreate(conversation.DefaultConversationID)
	if err != nil {
		return nil, err
	}
	return b.ActivityStore, nil
}

func (a *App) handleGetActivities(w http.ResponseWriter, _ *http.Request) {
	st, err := a.defaultActivityStore()
	if err != nil {
		security.WriteUnhandledError(w, err)
		return
	}
	all := st.All()
	if all == nil {
		all = []types.StoredActivityEntry{}
	}
	writeJSON(w, http.StatusOK, all)
}

func (a *App) handleGetActivityByStoryEntry(w http.ResponseWriter, r *http.Request) {
	st, err := a.defaultActivityStore()
	if err != nil {
		security.WriteUnhandledError(w, err)
		return
	}
	entry, ok := st.FindByStoryEntryID(r.PathValue("entryId"))
	if !ok || entry == nil {
		security.WriteHTTPError(w, http.StatusNotFound, "Activity not found")
		return
	}
	writeJSON(w, http.StatusOK, entry)
}

func (a *App) handleGetActivityAndStory(w http.ResponseWriter, r *http.Request) {
	st, err := a.defaultActivityStore()
	if err != nil {
		security.WriteUnhandledError(w, err)
		return
	}
	activity, ok := st.GetByID(r.PathValue("activityId"))
	if !ok || activity == nil {
		security.WriteHTTPError(w, http.StatusNotFound, "Activity not found")
		return
	}
	storyID := r.PathValue("storyId")
	found := false
	for _, s := range activity.Story {
		if s.ID == storyID {
			found = true
			break
		}
	}
	if !found {
		security.WriteHTTPError(w, http.StatusNotFound, "Story not found in activity")
		return
	}
	writeJSON(w, http.StatusOK, activity)
}

func (a *App) handleGetActivityByID(w http.ResponseWriter, r *http.Request) {
	st, err := a.defaultActivityStore()
	if err != nil {
		security.WriteUnhandledError(w, err)
		return
	}
	entry, ok := st.GetByID(r.PathValue("activityId"))
	if !ok || entry == nil {
		security.WriteHTTPError(w, http.StatusNotFound, "Activity not found")
		return
	}
	writeJSON(w, http.StatusOK, entry)
}

func (a *App) handleAgentStatus(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	resp := a.orch.GetRuntimeStatus(q.Get("deliveryScope") == "true", q.Get("conversationId"))
	writeJSON(w, http.StatusOK, resp)
}

func (a *App) handleRootSendMessage(w http.ResponseWriter, r *http.Request) {
	req, err := parseSendMessageBody(r)
	if err != nil {
		security.WriteHTTPError(w, http.StatusBadRequest, err.Error())
		return
	}
	a.executeSendMessage(w, r, req, http.StatusAccepted)
}

func (a *App) handleConversationSendMessage(w http.ResponseWriter, r *http.Request) {
	convID := r.PathValue("id")
	if _, err := a.requireConversationBundle(convID); err != nil {
		security.WriteHTTPError(w, http.StatusNotFound, "Conversation not found")
		return
	}
	req, err := parseSendMessageBody(r)
	if err != nil {
		security.WriteHTTPError(w, http.StatusBadRequest, err.Error())
		return
	}
	req.ConversationID = convID
	a.executeSendMessage(w, r, req, http.StatusCreated)
}

func (a *App) executeSendMessage(w http.ResponseWriter, r *http.Request, req orchestrator.SendMessageRequest, successStatus int) {
	req.Text = strings.TrimSpace(req.Text)
	if req.Text == "" && len(req.Images) == 0 && len(req.AttachmentFilenames) == 0 {
		security.WriteHTTPError(w, http.StatusBadRequest, "text is required and must be non-empty")
		return
	}
	res, err := a.orch.SendMessageFromAPI(r.Context(), req)
	if err != nil {
		security.WriteUnhandledError(w, err)
		return
	}
	writeSendMessageResult(w, res, successStatus)
}

func writeSendMessageResult(w http.ResponseWriter, res orchestrator.APISendResult, successStatus int) {
	if !res.Accepted {
		switch res.Error {
		case types.ErrCodeInvalidResponseFormat, types.ErrCodeStructuredOutputUnsupported:
			msg := res.Reason
			if msg == "" {
				msg = res.Error
			}
			security.WriteHTTPError(w, http.StatusBadRequest, msg)
		case types.ErrorCodeNeedAuth:
			security.WriteHTTPError(w, http.StatusForbidden, types.ErrorCodeNeedAuth)
		case types.ErrorCodeAgentBusy:
			msg := res.Reason
			if msg == "" {
				msg = types.ErrorCodeAgentBusy
			}
			security.WriteHTTPError(w, http.StatusConflict, msg)
		case "REQUEST_ID_CONFLICT", "REQUEST_OUTCOME_UNKNOWN", "STORE_GENERATION_CHANGED":
			security.WriteHTTPError(w, http.StatusConflict, res.Error)
		case "Conversation not found":
			security.WriteHTTPError(w, http.StatusNotFound, "Conversation not found")
		default:
			msg := res.Error
			if msg == "" {
				msg = "Unknown error"
			}
			security.WriteHTTPError(w, http.StatusBadRequest, msg)
		}
		return
	}
	if res.MessageID == "" {
		security.WriteHTTPError(w, http.StatusBadRequest, "messageId missing")
		return
	}
	writeJSON(w, successStatus, sendMessageSuccess{
		Accepted:       true,
		Resolution:     res.Resolution,
		FallbackReason: res.FallbackReason,
		MessageID:      res.MessageID,
		ConversationID: res.ConversationID,
		ResolvedPolicy: res.ResolvedPolicy,
		ExecutionState: res.ExecutionState,
	})
}

func (a *App) handleRootInterrupt(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ConversationID string `json:"conversationId"`
	}
	if err := decodeOptionalJSONBody(r, &body); err != nil {
		security.WriteHTTPError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	writeJSON(w, http.StatusAccepted, a.orch.InterruptFromAPI(body.ConversationID))
}

func (a *App) handleConversationInterrupt(w http.ResponseWriter, r *http.Request) {
	convID := r.PathValue("id")
	if _, err := a.requireConversationBundle(convID); err != nil {
		security.WriteHTTPError(w, http.StatusNotFound, "Conversation not found")
		return
	}
	var body struct {
		ConversationID string `json:"conversationId"`
	}
	_ = decodeOptionalJSONBody(r, &body)
	writeJSON(w, http.StatusAccepted, a.orch.InterruptFromAPI(convID))
}

func (a *App) handleRootDeleteQueuedTurn(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ConversationID  string `json:"conversationId"`
		ConversationID2 string `json:"conversation_id"`
	}
	_ = decodeOptionalJSONBody(r, &body)
	convID := body.ConversationID
	if convID == "" {
		convID = body.ConversationID2
	}
	res, err := a.orch.DeleteQueuedTurn(r.Context(), convID, r.PathValue("turnId"))
	if err != nil {
		security.WriteUnhandledError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, queueDeleteResponse{
		Accepted:       true,
		Removed:        res.Removed,
		ConversationID: res.ConversationID,
		QueueCount:     res.QueueCount,
		MessageID:      res.MessageID,
	})
}

func (a *App) handleConversationDeleteQueuedTurn(w http.ResponseWriter, r *http.Request) {
	convID := r.PathValue("id")
	if _, err := a.requireConversationBundle(convID); err != nil {
		security.WriteHTTPError(w, http.StatusNotFound, "Conversation not found")
		return
	}
	res, err := a.orch.DeleteQueuedTurn(r.Context(), convID, r.PathValue("turnId"))
	if err != nil {
		security.WriteUnhandledError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, queueDeleteResponse{
		Accepted:       true,
		Removed:        res.Removed,
		ConversationID: res.ConversationID,
		QueueCount:     res.QueueCount,
		MessageID:      res.MessageID,
	})
}

func (a *App) handleRootUpdateQueuedTurn(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ConversationID  string                  `json:"conversationId"`
		ConversationID2 string                  `json:"conversation_id"`
		Text            string                  `json:"text"`
		Policy          orchestrator.BusyPolicy `json:"policy"`
	}
	if err := decodeOptionalJSONBody(r, &body); err != nil {
		security.WriteHTTPError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	convID := body.ConversationID
	if convID == "" {
		convID = body.ConversationID2
	}
	res, err := a.orch.UpdateQueuedTurn(r.Context(), convID, r.PathValue("turnId"), orchestrator.QueueUpdateRequest{
		Text:   body.Text,
		Policy: body.Policy,
	})
	if err != nil {
		security.WriteUnhandledError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, queueUpdateResponse{
		Accepted:       true,
		Updated:        res.Updated,
		ConversationID: res.ConversationID,
		QueueCount:     res.QueueCount,
		MessageID:      res.MessageID,
	})
}

func (a *App) handleConversationUpdateQueuedTurn(w http.ResponseWriter, r *http.Request) {
	convID := r.PathValue("id")
	if _, err := a.requireConversationBundle(convID); err != nil {
		security.WriteHTTPError(w, http.StatusNotFound, "Conversation not found")
		return
	}
	var body orchestrator.QueueUpdateRequest
	if err := decodeOptionalJSONBody(r, &body); err != nil {
		security.WriteHTTPError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	res, err := a.orch.UpdateQueuedTurn(r.Context(), convID, r.PathValue("turnId"), body)
	if err != nil {
		security.WriteUnhandledError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, queueUpdateResponse{
		Accepted:       true,
		Updated:        res.Updated,
		ConversationID: res.ConversationID,
		QueueCount:     res.QueueCount,
		MessageID:      res.MessageID,
	})
}

func (a *App) handleRootReorderQueue(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ConversationID  string   `json:"conversationId"`
		ConversationID2 string   `json:"conversation_id"`
		TurnIDs         []string `json:"turnIds"`
		TurnIDs2        []string `json:"turn_ids"`
	}
	if err := decodeOptionalJSONBody(r, &body); err != nil {
		security.WriteHTTPError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	convID := body.ConversationID
	if convID == "" {
		convID = body.ConversationID2
	}
	turnIDs := body.TurnIDs
	if turnIDs == nil {
		turnIDs = body.TurnIDs2
	}
	res, err := a.orch.ReorderQueue(r.Context(), convID, turnIDs)
	if err != nil {
		security.WriteUnhandledError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, queueReorderResponse{
		Accepted:       true,
		Reordered:      res.Reordered,
		ConversationID: res.ConversationID,
		QueueCount:     res.QueueCount,
	})
}

func (a *App) handleConversationReorderQueue(w http.ResponseWriter, r *http.Request) {
	convID := r.PathValue("id")
	if _, err := a.requireConversationBundle(convID); err != nil {
		security.WriteHTTPError(w, http.StatusNotFound, "Conversation not found")
		return
	}
	var body struct {
		TurnIDs  []string `json:"turnIds"`
		TurnIDs2 []string `json:"turn_ids"`
	}
	if err := decodeOptionalJSONBody(r, &body); err != nil {
		security.WriteHTTPError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	turnIDs := body.TurnIDs
	if turnIDs == nil {
		turnIDs = body.TurnIDs2
	}
	res, err := a.orch.ReorderQueue(r.Context(), convID, turnIDs)
	if err != nil {
		security.WriteUnhandledError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, queueReorderResponse{
		Accepted:       true,
		Reordered:      res.Reordered,
		ConversationID: res.ConversationID,
		QueueCount:     res.QueueCount,
	})
}

func (a *App) handleListConversations(w http.ResponseWriter, _ *http.Request) {
	waiting := a.orch.WaitingConversationIDs()
	list := a.conversations.List()
	out := make([]types.ConversationMeta, len(list))
	for i, meta := range list {
		isProc := a.sessions.IsConversationProcessing(meta.ID)
		meta.IsProcessing = &isProc
		if waiting[meta.ID] {
			meta.WaitingForInput = true
		}
		out[i] = meta
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *App) handleCreateConversation(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID              *string `json:"id"`
		ConversationID  *string `json:"conversationId"`
		ConversationID2 *string `json:"conversation_id"`
		Title           *string `json:"title"`
	}
	if err := decodeOptionalJSONBody(r, &body); err != nil {
		security.WriteHTTPError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}

	var requestedID string
	switch {
	case body.ID != nil:
		requestedID = *body.ID
	case body.ConversationID != nil:
		requestedID = *body.ConversationID
	case body.ConversationID2 != nil:
		requestedID = *body.ConversationID2
	}

	var titleArgs []string
	if body.Title != nil {
		titleArgs = []string{*body.Title}
	}

	if strings.TrimSpace(requestedID) != "" {
		meta, err := a.conversations.CreateWithID(requestedID, titleArgs...)
		if err != nil {
			security.WriteHTTPError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusCreated, meta)
		return
	}

	meta, err := a.conversations.Create(titleArgs...)
	if err != nil {
		security.WriteUnhandledError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, meta)
}

func (a *App) handleSetConversationTitle(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Title string `json:"title"`
	}
	if err := decodeOptionalJSONBody(r, &body); err != nil {
		security.WriteHTTPError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	ok := a.conversations.SetTitle(r.PathValue("id"), body.Title)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": ok})
}

func (a *App) handleUpdateConversation(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if a.conversations.Get(id) == nil {
		security.WriteHTTPError(w, http.StatusNotFound, "Conversation not found")
		return
	}
	var body struct {
		Title *string `json:"title"`
	}
	if err := decodeOptionalJSONBody(r, &body); err != nil {
		security.WriteHTTPError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	if body.Title != nil {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": a.conversations.SetTitle(id, *body.Title)})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *App) handleDeleteConversation(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if a.sessions.HasSessionAction(id) {
		security.WriteHTTPError(w, http.StatusConflict, types.ErrorCodeAgentBusy)
		return
	}
	if id == conversation.DefaultConversationID || id == conversation.InboxConversationID {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": false})
		return
	}
	if a.conversations.Get(id) == nil {
		security.WriteHTTPError(w, http.StatusNotFound, "Conversation not found")
		return
	}
	ok := a.conversations.Delete(id, func() {
		if a.localMCP != nil && a.localMCP.Browser != nil {
			a.localMCP.Browser.ForgetConversation(id)
		}
		a.sessions.Broadcast(types.WSEventConversationDeleted, map[string]any{"id": id})
		if a.checkpoints != nil {
			a.checkpoints.Clear(id)
		}
		a.sessions.DestroyConversation(id)
		a.fibeSync.Forget(id)
		a.trafficStore.Forget(id)
	})
	if ok {
		a.trafficStore.Forget(id)
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": ok})
}

func (a *App) handleConversationMessages(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	pageQuery, err := stores.ParseMessagePageQuery(q["limit"], q["before"])
	if err != nil {
		security.WriteHTTPError(w, http.StatusBadRequest, err.Error())
		return
	}

	bundle, err := a.requireConversationBundle(r.PathValue("id"))
	if err != nil {
		security.WriteHTTPError(w, http.StatusNotFound, "Conversation not found")
		return
	}

	allMessages := bundle.MessageStore.All()
	allActivities := bundle.ActivityStore.All()
	if pageQuery == nil {
		enriched := stores.EnrichMessagesWithActivityUsage(allMessages, allActivities)
		if enriched == nil {
			enriched = []types.PublicMessage{}
		}
		writeJSON(w, http.StatusOK, enriched)
		return
	}

	page, ok := stores.SliceMessagePage(allMessages, *pageQuery)
	if !ok {
		security.WriteHTTPError(w, http.StatusNotFound, "Message not found")
		return
	}
	if page.HasMore {
		w.Header().Set("X-Has-More", "true")
	} else {
		w.Header().Set("X-Has-More", "false")
	}
	enriched := stores.EnrichMessagesWithActivityUsage(page.Messages, allActivities)
	if enriched == nil {
		enriched = []types.PublicMessage{}
	}
	writeJSON(w, http.StatusOK, enriched)
}

func (a *App) handleConversationActivities(w http.ResponseWriter, r *http.Request) {
	bundle, err := a.requireConversationBundle(r.PathValue("id"))
	if err != nil {
		security.WriteHTTPError(w, http.StatusNotFound, "Conversation not found")
		return
	}
	all := bundle.ActivityStore.All()
	if all == nil {
		all = []types.StoredActivityEntry{}
	}
	writeJSON(w, http.StatusOK, all)
}

func (a *App) handleConversationRequestState(w http.ResponseWriter, r *http.Request) {
	convID := r.PathValue("id")
	requestID := r.PathValue("requestId")
	if !requestIDUUIDRe.MatchString(requestID) {
		security.WriteHTTPError(w, http.StatusBadRequest, "Invalid requestId")
		return
	}
	genVals := r.URL.Query()["storeGeneration"]
	if len(genVals) != 1 || !storeGenerationUUIDRe.MatchString(genVals[0]) {
		security.WriteHTTPError(w, http.StatusBadRequest, "storeGeneration must be a UUID")
		return
	}
	bundle := a.conversations.Get(convID)
	if bundle == nil {
		security.WriteHTTPError(w, http.StatusNotFound, "Request not found")
		return
	}
	state, ok := bundle.MessageStore.GetCommittedRequestState(strings.ToLower(requestID), genVals[0], convID)
	if !ok || state == nil {
		security.WriteHTTPError(w, http.StatusNotFound, "Request not found")
		return
	}
	writeJSON(w, http.StatusOK, state)
}

func (a *App) handleConversationLive(w http.ResponseWriter, r *http.Request) {
	live, err := a.orch.GetLiveState(r.PathValue("id"))
	if err != nil {
		if errors.Is(err, orchestrator.ErrConversationNotFound) {
			security.WriteHTTPError(w, http.StatusNotFound, "Conversation not found")
			return
		}
		security.WriteUnhandledError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, live)
}

func (a *App) handleConversationAnswerPrompt(w http.ResponseWriter, r *http.Request) {
	var body types.PromptAnswer
	if err := decodeOptionalJSONBody(r, &body); err != nil {
		security.WriteHTTPError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	err := a.orch.AnswerPrompt(r.PathValue("id"), r.PathValue("promptId"), body)
	if err != nil {
		switch {
		case errors.Is(err, orchestrator.ErrConversationNotFound):
			security.WriteHTTPError(w, http.StatusNotFound, "Conversation not found")
		case errors.Is(err, mcp.ErrStalePrompt):
			security.WriteHTTPError(w, http.StatusConflict, "stale_prompt")
		case errors.Is(err, mcp.ErrInvalidAnswers):
			security.WriteHTTPError(w, http.StatusBadRequest, "Unknown error")
		default:
			security.WriteUnhandledError(w, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"accepted": true})
}

func (a *App) handleConversationSessionActions(w http.ResponseWriter, r *http.Request) {
	actions, err := a.orch.GetSessionActions(r.PathValue("id"))
	if err != nil {
		if errors.Is(err, orchestrator.ErrConversationNotFound) {
			security.WriteHTTPError(w, http.StatusNotFound, "Conversation not found")
			return
		}
		security.WriteUnhandledError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, actions)
}

func (a *App) handleConversationFork(w http.ResponseWriter, r *http.Request) {
	meta, err := a.orch.ForkConversation(r.Context(), r.PathValue("id"))
	if err != nil {
		writeSessionActionError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, meta)
}

func (a *App) handleConversationCompact(w http.ResponseWriter, r *http.Request) {
	if err := a.orch.CompactConversation(r.Context(), r.PathValue("id")); err != nil {
		writeSessionActionError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func writeSessionActionError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, orchestrator.ErrConversationNotFound):
		security.WriteHTTPError(w, http.StatusNotFound, "Conversation not found")
	case errors.Is(err, orchestrator.ErrSessionActionUnavailable):
		security.WriteHTTPError(w, http.StatusConflict, "Session action unavailable")
	case errors.Is(err, orchestrator.ErrProviderSessionActionFailed):
		security.WriteHTTPError(w, http.StatusBadGateway, "Provider session action failed")
	default:
		security.WriteUnhandledError(w, err)
	}
}

func (a *App) handleConversationProviderTraffic(w http.ResponseWriter, r *http.Request) {
	a.writeProviderTraffic(w, r.PathValue("id"))
}

func (a *App) handleLocalToolCall(w http.ResponseWriter, r *http.Request) {
	if !security.IsLoopbackRequest(r) {
		security.WriteHTTPError(w, http.StatusForbidden, "Forbidden")
		return
	}
	var req mcp.LocalToolCallRequest
	if err := decodeOptionalJSONBody(r, &req); err != nil {
		security.WriteHTTPError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	resp := a.localMCP.HandleToolCall(r.Context(), req)
	writeJSON(w, http.StatusOK, resp)
}

func (a *App) handleGetFibeSyncSettings(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, a.fibeSyncSettingsCtrl.GetSettings())
}

func (a *App) handlePatchFibeSyncSettings(w http.ResponseWriter, r *http.Request) {
	raw, err := readBodyLimited(r)
	if err != nil {
		security.WriteHTTPError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	var patch fibesync.FibeSyncSettingsPatch
	if len(bytes.TrimSpace(raw)) > 0 {
		patch, err = fibesync.ParseSettingsPatch(raw)
		if err != nil {
			security.WriteHTTPError(w, http.StatusBadRequest, "Invalid JSON body")
			return
		}
	}
	updated, err := a.fibeSyncSettingsCtrl.UpdateSettings(r.Context(), patch)
	if err != nil {
		security.WriteUnhandledError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (a *App) handleGetProviderTraffic(w http.ResponseWriter, r *http.Request) {
	convID := r.URL.Query().Get("conversationId")
	if convID == "" {
		convID = conversation.DefaultConversationID
	}
	a.writeProviderTraffic(w, convID)
}

func (a *App) writeProviderTraffic(w http.ResponseWriter, convID string) {
	if _, err := a.requireConversationBundle(convID); err != nil || a.conversations.IsRetiring(convID) {
		security.WriteHTTPError(w, http.StatusNotFound, "Conversation not found")
		return
	}
	writeJSON(w, http.StatusOK, a.trafficStore.All(convID))
}

func (a *App) handleGetProviderUsage(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, a.providerUsage.GetResponse())
}

func (a *App) handleRefreshProviderUsage(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, a.providerUsage.RefreshResponse(r.Context(), false))
}

// --- Helpers ---

func (a *App) requireConversationBundle(id string) (*conversation.ConversationBundle, error) {
	if id == conversation.DefaultConversationID || id == conversation.InboxConversationID {
		b, err := a.conversations.GetOrCreate(id)
		if err != nil || b == nil {
			return nil, orchestrator.ErrConversationNotFound
		}
		return b, nil
	}
	b := a.conversations.Get(id)
	if b == nil {
		return nil, orchestrator.ErrConversationNotFound
	}
	return b, nil
}

func parseSendMessageBody(r *http.Request) (orchestrator.SendMessageRequest, error) {
	var out orchestrator.SendMessageRequest
	raw, err := readBodyLimited(r)
	if err != nil {
		return out, errors.New("Invalid request body")
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return out, nil
	}

	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
		return out, errors.New("Invalid JSON body")
	}

	if v, ok := obj["text"]; ok && !isJSONNull(v) {
		if err := json.Unmarshal(v, &out.Text); err != nil {
			return out, errors.New("text must be a string")
		}
	}
	if v, ok := obj["requestId"]; ok && !isJSONNull(v) {
		if err := json.Unmarshal(v, &out.RequestID); err != nil || !anyUUIDRe.MatchString(out.RequestID) {
			return out, errors.New("requestId must be a UUID")
		}
	}
	if v, ok := obj["storeGeneration"]; ok && !isJSONNull(v) {
		if err := json.Unmarshal(v, &out.StoreGeneration); err != nil || !anyUUIDRe.MatchString(out.StoreGeneration) {
			return out, errors.New("storeGeneration must be a UUID")
		}
	}
	if v, ok := obj["conversationId"]; ok && !isJSONNull(v) {
		if err := json.Unmarshal(v, &out.ConversationID); err != nil {
			return out, errors.New("conversationId must be a string")
		}
	}
	if v, ok := obj["busyPolicy"]; ok && !isJSONNull(v) {
		var bp string
		if err := json.Unmarshal(v, &bp); err != nil {
			return out, errors.New("busyPolicy must be a string")
		}
		out.BusyPolicy = orchestrator.BusyPolicy(bp)
	}
	if v, ok := obj["images"]; ok && !isJSONNull(v) {
		if err := json.Unmarshal(v, &out.Images); err != nil {
			return out, errors.New("each value in images must be a string")
		}
	}
	if v, ok := obj["attachmentFilenames"]; ok && !isJSONNull(v) {
		if err := json.Unmarshal(v, &out.AttachmentFilenames); err != nil {
			return out, errors.New("each value in attachmentFilenames must be a string")
		}
	}
	if v, ok := obj["responseFormat"]; ok && !isJSONNull(v) {
		out.ResponseFormat = append(json.RawMessage(nil), v...)
	}

	return out, nil
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func readBodyLimited(r *http.Request) ([]byte, error) {
	if r == nil || r.Body == nil {
		return nil, nil
	}
	return io.ReadAll(io.LimitReader(r.Body, maxJSONBodyBytes))
}

func decodeOptionalJSONBody(r *http.Request, dst any) error {
	raw, err := readBodyLimited(r)
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	return json.Unmarshal(raw, dst)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(payload); err != nil {
		security.WriteUnhandledError(w, err)
		return
	}
	b := buf.Bytes()
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

func providerLabel(providerName string) *string {
	trimmed := strings.TrimSpace(providerName)
	if trimmed == "" {
		return nil
	}
	var label string
	switch strings.ToLower(trimmed) {
	case "claude-code", "claude":
		label = "Claude"
	case "openai-codex", "openai", "codex":
		label = "Codex"
	case "gemini":
		label = "Gemini"
	case "antigravity":
		label = "Antigravity"
	case "pi":
		label = "Pi"
	case "opencode", "opencodex":
		label = "OpenCode"
	case "cursor":
		label = "Cursor"
	case "mock":
		label = "Mock"
	default:
		label = trimmed
	}
	return &label
}

func optTrimmedEnv(key string) *string {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return nil
	}
	return &v
}

func isTruthyEnv(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}
