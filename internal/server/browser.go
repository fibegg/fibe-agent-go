package server

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/fibegg/fibe-agent-go/internal/browser"
	"github.com/fibegg/fibe-agent-go/internal/conversation"
	"github.com/fibegg/fibe-agent-go/internal/orchestrator"
	"github.com/fibegg/fibe-agent-go/internal/security"
)

func (a *App) browserRoutes(mux *http.ServeMux) {
	unavailable := func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) }
	if a.localMCP == nil || a.localMCP.Browser == nil {
		mux.HandleFunc("/browser", unavailable)
		mux.HandleFunc("/browser/", unavailable)
		return
	}
	m := a.localMCP.Browser
	m.SetResume(func(ctx context.Context, conv, id string) error {
		scope := a.orch.ResolveDeliveryScope(conv, true)
		if !scope.Accepted || scope.ConversationID != conv || scope.StoreGeneration == "" {
			return errors.New("conversation no longer available")
		}
		result, err := a.orch.SendMessageFromAPI(ctx, orchestrator.SendMessageRequest{
			StoreGeneration: scope.StoreGeneration,
			ConversationID:  conv, RequestID: id, BusyPolicy: orchestrator.BusyPolicyQueue,
			Text: "Resume the browser task I handed back. Inspect the active tab first and verify what already happened. Never repeat an uncertain submission.",
		})
		if err != nil || !result.Accepted {
			return errors.New("could not resume, retry when the Agent is idle")
		}
		return nil
	})
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") || !security.IsAuthenticated(r) || !a.authGuard.VerifyToken(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")) ||
			(r.Header.Get("Origin") != "" && !browser.SameOrigin(r)) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		m.API(w, r, func(id string) bool { return id != conversation.InboxConversationID && a.conversations.Get(id) != nil })
	})
	for _, route := range []string{"GET /api/browser", "POST /api/browser/start", "POST /api/browser/stop", "POST /api/browser/admissions", "POST /api/browser/control", "POST /api/browser/clear-data"} {
		h := a.authGuard.MiddlewareWithOptions(false, security.AuditMiddleware(a.audit)(api))
		mux.Handle(route, a.rateLimiter.Middleware(route, security.RateLimitPolling, security.RateLimitWindow, h))
	}
	mux.HandleFunc("/browser", m.Viewer)
	mux.HandleFunc("/browser/", m.Viewer)
}
