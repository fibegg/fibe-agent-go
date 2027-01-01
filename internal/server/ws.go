package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/fibegg/fibe-agent-go/internal/browser"
	"github.com/fibegg/fibe-agent-go/internal/conversation"
	"github.com/fibegg/fibe-agent-go/internal/logger"
	"github.com/fibegg/fibe-agent-go/internal/security"
	"github.com/fibegg/fibe-agent-go/internal/types"
)

const (
	wsReadLimitBytes  = 25 * 1024 * 1024 // 25 MiB: accommodates 20 MiB base64 media attachments over WS
	wsWriteTimeout    = 10 * time.Second
	wsMessageLimit    = 60
	wsRateLimitWindow = 60 * time.Second
)

type wsClient struct {
	sessionID      string
	conn           *websocket.Conn
	cancel         context.CancelFunc
	closedByServer atomic.Bool
	closeOnce      sync.Once
}

func (c *wsClient) closeWithStatus(code websocket.StatusCode, reason string) {
	c.closeOnce.Do(func() {
		c.closedByServer.Store(true)
		_ = c.conn.Close(code, reason)
		if c.cancel != nil {
			c.cancel()
		}
	})
}

func (c *wsClient) closeNow() {
	c.closeOnce.Do(func() {
		_ = c.conn.CloseNow()
		if c.cancel != nil {
			c.cancel()
		}
	})
}

type wsConnectionParams struct {
	token                string
	conversationID       string
	sendActivitySnapshot bool
}

func parseWSConnectionParams(r *http.Request) wsConnectionParams {
	if r == nil || r.URL == nil {
		return wsConnectionParams{
			conversationID:       conversation.DefaultConversationID,
			sendActivitySnapshot: true,
		}
	}
	q := r.URL.Query()
	convID := strings.TrimSpace(q.Get("conversation_id"))
	if convID == "" {
		convID = strings.TrimSpace(q.Get("c"))
	}
	if convID == "" {
		convID = conversation.DefaultConversationID
	}
	return wsConnectionParams{
		token:                q.Get("token"),
		conversationID:       convID,
		sendActivitySnapshot: q.Get("activity") != "none",
	}
}

// handleWebSocketUpgrade routes /ws and /ws-terminal upgrades and immediately destroys
// raw TCP sockets on any other upgrade pathname (matching attach-websocket-server.ts).
func (a *App) handleWebSocketUpgrade(w http.ResponseWriter, r *http.Request) {
	pathname := ""
	if r.URL != nil {
		pathname = r.URL.Path
	}
	switch pathname {
	case browser.StreamPath:
		if a.localMCP != nil && a.localMCP.Browser != nil && a.authGuard.RequiredPassword() != "" {
			a.localMCP.Browser.Stream(w, r)
		} else {
			w.WriteHeader(http.StatusForbidden)
		}
	case "/ws":
		a.handleChatWS(w, r)
	case "/ws-terminal":
		a.terminal.HandleWebSocket(w, r)
	default:
		if hj, ok := w.(http.Hijacker); ok {
			if netConn, _, err := hj.Hijack(); err == nil {
				_ = netConn.Close()
				return
			}
		}
		w.WriteHeader(http.StatusBadRequest)
	}
}

func (a *App) registerWSClient(sessionID string, client *wsClient) {
	a.wsMu.Lock()
	a.wsClients[sessionID] = client
	a.wsMu.Unlock()
}

func (a *App) isActiveWSClient(sessionID string, client *wsClient) bool {
	a.wsMu.Lock()
	defer a.wsMu.Unlock()
	return a.wsClients[sessionID] == client
}

func (a *App) detachWSSocket(sessionID string, client *wsClient) {
	a.wsMu.Lock()
	if a.wsClients[sessionID] != client {
		a.wsMu.Unlock()
		return
	}
	delete(a.wsClients, sessionID)
	a.wsMu.Unlock()
	a.sessions.Detach(sessionID)
}

func (a *App) closeAllChatWebSockets() {
	// Complete registration of any admitted client before taking the
	// snapshot. No new handler may join the wait group after this point.
	a.wsConnectMu.Lock()
	a.wsClosed = true
	a.wsMu.Lock()
	clients := make([]*wsClient, 0, len(a.wsClients))
	for id, c := range a.wsClients {
		clients = append(clients, c)
		delete(a.wsClients, id)
	}
	a.wsMu.Unlock()
	a.wsConnectMu.Unlock()

	for _, c := range clients {
		c.closeWithStatus(websocket.StatusGoingAway, "Server shutting down")
	}
	a.wsWG.Wait()
}

func (a *App) handleChatWS(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		OriginPatterns: security.WebSocketOrigins(),
	})
	if err != nil {
		return
	}
	conn.SetReadLimit(wsReadLimitBytes)

	params := parseWSConnectionParams(r)

	// 1. Auth check (?token=).
	if !a.authGuard.VerifyToken(params.token) {
		logger.LogWs(logger.WsLogParams{
			Event:     "disconnect",
			CloseCode: types.WSCloseUnauthorized,
			Error:     "Unauthorized",
		})
		_ = conn.Close(websocket.StatusCode(types.WSCloseUnauthorized), "Unauthorized")
		return
	}

	// Serialize max-connection eviction, conversation validation, and session creation.
	a.wsConnectMu.Lock()

	if a.wsClosed {
		a.wsConnectMu.Unlock()
		_ = conn.Close(websocket.StatusGoingAway, "Server shutting down")
		return
	}

	// 2. Unknown non-default conversation check.
	convID := params.conversationID
	if convID != conversation.DefaultConversationID && a.conversations.Get(convID) == nil {
		a.wsConnectMu.Unlock()
		logger.LogWs(logger.WsLogParams{
			Event:     "disconnect",
			CloseCode: types.WSCloseUnknownConversation,
			Error:     "Unknown conversation_id: " + convID,
		})
		_ = conn.Close(websocket.StatusCode(types.WSCloseUnknownConversation), "Unknown conversation")
		return
	}

	// 3. Max connections oldest eviction (WEBSOCKET_MAX_CONNECTIONS, default 5).
	maxConnections := a.cfg.GetWebsocketMaxConnections()
	connected := a.sessions.Connected()
	if len(connected) >= maxConnections && len(connected) > 0 {
		oldest := connected[0]
		logger.LogWs(logger.WsLogParams{
			Event:     "disconnect",
			CloseCode: types.WSCloseSessionTakenOver,
			Error:     "Max connections reached: oldest session evicted",
		})

		a.wsMu.Lock()
		oldestClient := a.wsClients[oldest.SessionID]
		if oldestClient != nil {
			delete(a.wsClients, oldest.SessionID)
		}
		a.wsMu.Unlock()

		if oldestClient != nil {
			oldestClient.closeWithStatus(
				websocket.StatusCode(types.WSCloseSessionTakenOver),
				"Session taken over by another client",
			)
		}
		a.sessions.Detach(oldest.SessionID)
	}

	// 4. Create or reattach SessionContext.
	sess, err := a.sessions.Create(convID, true)
	if err != nil {
		a.wsConnectMu.Unlock()
		logger.LogWs(logger.WsLogParams{
			Event: "disconnect",
			Error: err.Error(),
		})
		_ = conn.Close(websocket.StatusInternalError, "Failed to initialize session")
		return
	}
	// A reattached session adopts the connecting client's activity snapshot preference.
	sess.SetSendActivitySnapshot(params.sendActivitySnapshot)

	connCtx, connCancel := context.WithCancel(r.Context())
	client := &wsClient{
		sessionID: sess.SessionID,
		conn:      conn,
		cancel:    connCancel,
	}
	a.registerWSClient(sess.SessionID, client)
	a.wsWG.Add(1)
	a.wsConnectMu.Unlock()

	defer a.wsWG.Done()

	logger.LogWs(logger.WsLogParams{Event: "connect"})

	// 5. Send initial {"type":"conversation_id","conversationId":...} BEFORE subscribing outbound events.
	initFrame, _ := json.Marshal(map[string]string{
		"type":           types.WSEventConversationID,
		"conversationId": convID,
	})
	initWriteCtx, initCancel := context.WithTimeout(connCtx, wsWriteTimeout)
	initErr := conn.Write(initWriteCtx, websocket.MessageText, initFrame)
	initCancel()
	if initErr != nil {
		a.detachWSSocket(sess.SessionID, client)
		connCancel()
		client.closeNow()
		logger.LogWs(logger.WsLogParams{Event: "disconnect", Error: initErr.Error()})
		return
	}

	// 6. Subscribe to outbound events, then trigger HandleClientConnected so the exact
	//    connect-time sequence (auth_status, optional activity_snapshot, agent_mode_updated,
	//    model_updated, effort_updated, optional provider_usage_updated) is queued in order.
	sub := sess.Subscribe()
	a.orch.HandleClientConnected(sess)

	// Single outbound writer goroutine.
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for {
			select {
			case <-connCtx.Done():
				return
			case ev, ok := <-sub.Events:
				if !ok {
					if sub.IsSessionDestroyed() && !client.closedByServer.Load() {
						client.closeWithStatus(
							websocket.StatusCode(types.WSCloseUnknownConversation),
							"Conversation closed",
						)
					} else {
						connCancel()
					}
					return
				}
				wire, marshalErr := ev.MarshalWireJSON()
				if marshalErr != nil {
					continue
				}
				wCtx, wCancel := context.WithTimeout(connCtx, wsWriteTimeout)
				writeErr := conn.Write(wCtx, websocket.MessageText, wire)
				wCancel()
				if writeErr != nil {
					connCancel()
					return
				}
			}
		}
	}()

	// 7. Inbound read loop with 60 messages / 60s fixed-window rate limit.
	rateWindowStart := time.Now()
	messageCount := 0
	var readCloseCode int
	var readErrMsg string

	for {
		_, data, readErr := conn.Read(connCtx)
		if readErr != nil {
			if st := websocket.CloseStatus(readErr); st != -1 {
				readCloseCode = int(st)
			} else if connCtx.Err() == nil {
				readErrMsg = readErr.Error()
			}
			break
		}
		if sess.IsDestroyed() || !a.isActiveWSClient(sess.SessionID, client) {
			continue
		}

		now := time.Now()
		if now.Sub(rateWindowStart) >= wsRateLimitWindow {
			rateWindowStart = now
			messageCount = 0
		}
		messageCount++
		if messageCount > wsMessageLimit {
			logger.LogWs(logger.WsLogParams{
				Event: "rate_limited",
				Count: messageCount,
			})
			continue
		}

		var envelope struct {
			Action string `json:"action"`
		}
		if err := json.Unmarshal(data, &envelope); err != nil {
			// Silently ignore malformed client JSON frames.
			continue
		}
		logger.LogWs(logger.WsLogParams{
			Event:  "action",
			Action: envelope.Action,
		})

		if isAsyncWSAction(envelope.Action) {
			payload := append([]byte(nil), data...)
			a.wsWG.Add(1)
			go func() {
				defer a.wsWG.Done()
				_ = a.orch.HandleWSMessage(sess, payload)
			}()
		} else {
			_ = a.orch.HandleWSMessage(sess, data)
		}
	}

	// 8. Cleanup on disconnect.
	connCancel()
	sub.Unsubscribe()
	<-writerDone
	a.detachWSSocket(sess.SessionID, client)
	client.closeNow()

	if !client.closedByServer.Load() {
		logger.LogWs(logger.WsLogParams{
			Event:     "disconnect",
			CloseCode: readCloseCode,
			Error:     readErrMsg,
		})
	}
}

// isAsyncWSAction returns true for actions that may run long I/O or subprocess turns so
// they never block the WS read loop from receiving interrupt_agent, steer_message,
// submit_story, or prompt answers on the same connection.
func isAsyncWSAction(action string) bool {
	switch action {
	case types.WSActionSendChatMessage,
		types.WSActionQueueMessage,
		types.WSActionSteerMessage,
		types.WSActionCheckAuthStatus,
		types.WSActionInitiateAuth,
		types.WSActionReauthenticate,
		types.WSActionLogout,
		types.WSActionRefreshProviderUsage,
		types.WSActionResetConversation:
		return true
	default:
		return false
	}
}
