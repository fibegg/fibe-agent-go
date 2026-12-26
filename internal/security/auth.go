package security

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
)

type authContextKey struct{}

// SafeCompare compares two credential strings in constant time when lengths match.
func SafeCompare(a, b string) bool {
	if len(a) != len(b) || len(a) == 0 {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// MarkAuthenticated returns a shallow clone of r whose context records that
// AgentAuthGuard validated a credential on this request.
func MarkAuthenticated(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), authContextKey{}, true))
}

// IsAuthenticated reports whether AgentAuthGuard validated a credential on r.
// Returns false on unguarded routes or when AGENT_PASSWORD is unset, even if the
// client sent an Authorization header.
func IsAuthenticated(r *http.Request) bool {
	if r == nil {
		return false
	}
	v, _ := r.Context().Value(authContextKey{}).(bool)
	return v
}

// AuthGuard enforces AGENT_PASSWORD authentication matching apps/api/src/app/auth/agent-auth.guard.ts.
type AuthGuard struct {
	getAgentPassword func() string
}

// NewAuthGuard constructs an AuthGuard backed by getAgentPassword.
func NewAuthGuard(getAgentPassword func() string) *AuthGuard {
	return &AuthGuard{getAgentPassword: getAgentPassword}
}

// RequiredPassword returns the configured password, or "" if authentication is disabled.
func (g *AuthGuard) RequiredPassword() string {
	if g == nil || g.getAgentPassword == nil {
		return ""
	}
	return g.getAgentPassword()
}

// Authenticate validates r according to AgentAuthGuard rules:
//  1. If AGENT_PASSWORD is unset/empty, allows r WITHOUT calling MarkAuthenticated.
//  2. Checks Authorization: Bearer <pw>, then X-Agent-Password, then auth cookie
//     (fibe_agent_token / agent_token), then single-valued query ?token= (when enabled).
//     If an explicit header/cookie credential is present, it does NOT fall back to query ?token=.
//  3. Compares in constant time via SafeCompare.
//  4. On success, returns MarkAuthenticated(r), nil; else returns r, 401 UnauthorizedException.
func (g *AuthGuard) Authenticate(r *http.Request) (*http.Request, error) {
	return g.AuthenticateWithOptions(r, true)
}

// AuthenticateWithOptions validates r, optionally disabling query ?token= extraction
// for routes that only accept header/cookie credentials.
func (g *AuthGuard) AuthenticateWithOptions(r *http.Request, allowQueryToken bool) (*http.Request, error) {
	required := g.RequiredPassword()
	if required == "" {
		return r, nil
	}

	token := extractRequestToken(r, allowQueryToken)
	if token != "" && SafeCompare(token, required) {
		return MarkAuthenticated(r), nil
	}

	return r, &HTTPError{
		StatusCode: http.StatusUnauthorized,
		Message:    "Unauthorized",
		ErrorName:  "UnauthorizedException",
	}
}

// Middleware protects next with AgentAuthGuard.
func (g *AuthGuard) Middleware(next http.Handler) http.Handler {
	return g.MiddlewareWithOptions(true, next)
}

// MiddlewareWithOptions protects next with AgentAuthGuard and configurable query-token support.
func (g *AuthGuard) MiddlewareWithOptions(allowQueryToken bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authedReq, err := g.AuthenticateWithOptions(r, allowQueryToken)
		if err != nil {
			WriteError(w, err)
			return
		}
		next.ServeHTTP(w, authedReq)
	})
}

// ValidateLocalMCP enforces loopback peer origin (when RemoteAddr is present) plus AuthGuard.
func (g *AuthGuard) ValidateLocalMCP(r *http.Request) (*http.Request, error) {
	if r != nil && strings.TrimSpace(r.RemoteAddr) != "" && !IsLoopbackRequest(r) {
		return r, &HTTPError{
			StatusCode: http.StatusForbidden,
			Message:    "Forbidden",
			ErrorName:  "ForbiddenException",
		}
	}
	return g.Authenticate(r)
}

// VerifyWebSocketToken validates a WebSocket ?token= credential in constant time.
func VerifyWebSocketToken(token, requiredPassword string) bool {
	if requiredPassword == "" {
		return true
	}
	return SafeCompare(token, requiredPassword)
}

// VerifyToken validates token against the guard's configured password.
func (g *AuthGuard) VerifyToken(token string) bool {
	return VerifyWebSocketToken(token, g.RequiredPassword())
}

func extractRequestToken(r *http.Request, allowQueryToken bool) string {
	if r == nil {
		return ""
	}
	if headers := r.Header.Values("Authorization"); len(headers) > 0 {
		if len(headers) != 1 || !strings.HasPrefix(headers[0], "Bearer ") {
			return ""
		}
		return headers[0][len("Bearer "):]
	}
	if pwdHeader := r.Header.Get("X-Agent-Password"); pwdHeader != "" {
		return pwdHeader
	}
	for _, cookieName := range []string{"fibe_agent_token", "agent_token"} {
		if c, err := r.Cookie(cookieName); err == nil && c != nil && c.Value != "" {
			return c.Value
		}
	}
	if allowQueryToken && r.URL != nil {
		vals := r.URL.Query()["token"]
		if len(vals) == 1 {
			return vals[0]
		}
	}
	return ""
}

// LoginRequest is the POST /api/auth/login JSON payload.
type LoginRequest struct {
	Password string `json:"password,omitempty"`
}

// LoginResult is the exact POST /api/auth/login JSON response.
type LoginResult struct {
	Success bool   `json:"success"`
	Message string `json:"message,omitempty"`
	Token   string `json:"token,omitempty"`
}

// HandleLogin matches apps/api/src/app/auth/auth-login.handler.ts.
func HandleLogin(password string, getRequiredPassword func() string) (LoginResult, error) {
	var required string
	if getRequiredPassword != nil {
		required = getRequiredPassword()
	}
	if required == "" {
		return LoginResult{
			Success: true,
			Message: "No authentication required",
		}, nil
	}
	if SafeCompare(password, required) {
		return LoginResult{
			Success: true,
			Token:   password,
		}, nil
	}
	return LoginResult{}, &HTTPError{
		StatusCode: http.StatusUnauthorized,
		Message:    "Invalid password",
		ErrorName:  "UnauthorizedException",
	}
}

// LoginHandler returns an http.HandlerFunc implementing POST /api/auth/login (201 Created).
func LoginHandler(getRequiredPassword func() string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var providedPassword string
		if r.Body != nil {
			limited := io.LimitReader(r.Body, 64*1024)
			raw, err := io.ReadAll(limited)
			if err != nil {
				WriteHTTPError(w, http.StatusBadRequest, "Invalid request body")
				return
			}
			if len(strings.TrimSpace(string(raw))) > 0 {
				var obj map[string]json.RawMessage
				if err := json.Unmarshal(raw, &obj); err != nil {
					WriteHTTPError(w, http.StatusBadRequest, "Invalid JSON body")
					return
				}
				if rawPw, exists := obj["password"]; exists && string(rawPw) != "null" {
					var pw string
					if err := json.Unmarshal(rawPw, &pw); err != nil {
						WriteHTTPError(w, http.StatusBadRequest, "password must be a string")
						return
					}
					providedPassword = pw
				}
			}
		}

		res, err := HandleLogin(providedPassword, getRequiredPassword)
		if err != nil {
			var httpErr *HTTPError
			if errors.As(err, &httpErr) {
				WriteError(w, httpErr)
				return
			}
			WriteUnhandledError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, res)
	}
}
