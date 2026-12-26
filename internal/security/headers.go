package security

import (
	"net/http"
	"net/url"
	"os"
	"strings"
)

var defaultCORSOrigins = []string{
	"http://localhost:3100",
	"http://localhost:4300",
}

const defaultCORSMethods = "GET,HEAD,PUT,PATCH,POST,DELETE"

// CORSConfig represents parsed CORS_ORIGINS policy matching cors-frame.config.ts.
type CORSConfig struct {
	AllowAll bool
	Origins  []string
}

// SecurityHeadersConfig holds precomputed Helmet v8.3.1 response headers.
type SecurityHeadersConfig struct {
	FrameAncestors       []string
	HasHTTPFrameAncestor bool
	CSP                  string
}

func parseCommaList(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// GetCORSOrigin parses a CORS_ORIGINS value matching cors-frame.config.ts:
//   - empty / whitespace / "*" -> AllowAll: true
//   - comma-separated list -> exact Origins list
//   - only commas/whitespace (e.g. ", ,") -> default localhost origins
func GetCORSOrigin(raw string) CORSConfig {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "*" {
		return CORSConfig{AllowAll: true}
	}
	list := parseCommaList(trimmed)
	if len(list) == 0 {
		out := make([]string, len(defaultCORSOrigins))
		copy(out, defaultCORSOrigins)
		return CORSConfig{Origins: out}
	}
	return CORSConfig{Origins: list}
}

// GetCORSOriginFromEnv reads CORS_ORIGINS (falling back to CORS_ORIGIN if CORS_ORIGINS is unset).
func GetCORSOriginFromEnv() CORSConfig {
	raw, ok := os.LookupEnv("CORS_ORIGINS")
	if !ok {
		raw = os.Getenv("CORS_ORIGIN")
	}
	return GetCORSOrigin(raw)
}

// GetFrameAncestors parses a FRAME_ANCESTORS value matching cors-frame.config.ts.
func GetFrameAncestors(raw string) []string {
	list := parseCommaList(raw)
	if len(list) == 0 {
		return []string{"*"}
	}
	return list
}

// GetFrameAncestorsFromEnv reads FRAME_ANCESTORS (falling back to ALLOWED_FRAME_ANCESTORS if unset).
func GetFrameAncestorsFromEnv() []string {
	raw, ok := os.LookupEnv("FRAME_ANCESTORS")
	if !ok {
		raw = os.Getenv("ALLOWED_FRAME_ANCESTORS")
	}
	return GetFrameAncestors(raw)
}

// NewSecurityHeadersConfig builds precomputed Helmet v8.3.1 headers for the given frame ancestors.
func NewSecurityHeadersConfig(ancestors []string) SecurityHeadersConfig {
	if len(ancestors) == 0 {
		ancestors = []string{"*"}
	}
	hasHTTP := false
	for _, a := range ancestors {
		if strings.HasPrefix(a, "http://") {
			hasHTTP = true
			break
		}
	}

	var b strings.Builder
	b.Grow(280)
	b.WriteString("default-src 'self';base-uri 'self';font-src 'self' https: data:;form-action 'self';frame-ancestors ")
	b.WriteString(strings.Join(ancestors, " "))
	b.WriteString(";img-src 'self' data: https: blob:;object-src 'none';script-src 'self' 'unsafe-inline';script-src-attr 'none';style-src 'self' https: 'unsafe-inline'")
	if !hasHTTP {
		b.WriteString(";upgrade-insecure-requests")
	}
	b.WriteString(";connect-src 'self' blob:")

	outAncestors := make([]string, len(ancestors))
	copy(outAncestors, ancestors)
	return SecurityHeadersConfig{
		FrameAncestors:       outAncestors,
		HasHTTPFrameAncestor: hasHTTP,
		CSP:                  b.String(),
	}
}

// NewSecurityHeadersFromEnv reads FRAME_ANCESTORS (or ALLOWED_FRAME_ANCESTORS) and builds Helmet headers.
func NewSecurityHeadersFromEnv() SecurityHeadersConfig {
	return NewSecurityHeadersConfig(GetFrameAncestorsFromEnv())
}

// ApplySecurityHeaders applies exact Helmet v8.3.1 headers using live environment configuration.
func ApplySecurityHeaders(w http.ResponseWriter, r *http.Request) {
	ApplySecurityHeadersWithConfig(w, r, NewSecurityHeadersFromEnv())
}

// ApplySecurityHeadersWithConfig applies precomputed Helmet v8.3.1 headers to w.
// X-Frame-Options is intentionally omitted (frameguard: false), and Strict-Transport-Security
// is omitted whenever any configured frame-ancestor uses plain http://.
func ApplySecurityHeadersWithConfig(w http.ResponseWriter, _ *http.Request, cfg SecurityHeadersConfig) {
	h := w.Header()
	h.Set("Content-Security-Policy", cfg.CSP)
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("Origin-Agent-Cluster", "?1")
	h.Set("Referrer-Policy", "no-referrer")
	if !cfg.HasHTTPFrameAncestor {
		h.Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
	}
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-DNS-Prefetch-Control", "off")
	h.Set("X-Download-Options", "noopen")
	h.Set("X-Permitted-Cross-Domain-Policies", "none")
	h.Set("X-XSS-Protection", "0")
}

// IsOriginAllowed reports whether origin is permitted under cfg.
func (cfg CORSConfig) IsOriginAllowed(origin string) bool {
	if origin == "" {
		return false
	}
	if cfg.AllowAll {
		return true
	}
	for _, allowed := range cfg.Origins {
		if allowed == origin {
			return true
		}
	}
	return false
}

// HandleCORS applies exact CORS headers from live env config and answers OPTIONS preflight requests.
// Returns handledPreflight=true when it wrote a 204 No Content preflight response.
func HandleCORS(w http.ResponseWriter, r *http.Request) (handledPreflight bool) {
	return HandleCORSWithConfig(w, r, GetCORSOriginFromEnv())
}

// HandleCORSWithConfig applies exact CORS headers using cfg and answers OPTIONS preflight requests.
func HandleCORSWithConfig(w http.ResponseWriter, r *http.Request, cfg CORSConfig) (handledPreflight bool) {
	h := w.Header()
	origin := r.Header.Get("Origin")

	h.Set("Access-Control-Allow-Credentials", "true")
	if cfg.IsOriginAllowed(origin) {
		h.Set("Access-Control-Allow-Origin", origin)
		appendVary(h, "Origin")
	}

	if r.Method == http.MethodOptions {
		h.Set("Access-Control-Allow-Methods", defaultCORSMethods)
		if reqHeaders := r.Header.Get("Access-Control-Request-Headers"); reqHeaders != "" {
			h.Set("Access-Control-Allow-Headers", reqHeaders)
			appendVary(h, "Access-Control-Request-Headers")
		}
		if origin != "" || r.Header.Get("Access-Control-Request-Method") != "" {
			w.WriteHeader(http.StatusNoContent)
			return true
		}
	}

	return false
}

// SecurityMiddleware applies Helmet security headers and CORS handling to every HTTP request.
func SecurityMiddleware(hdrCfg SecurityHeadersConfig, corsCfg CORSConfig) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ApplySecurityHeadersWithConfig(w, r, hdrCfg)
			if HandleCORSWithConfig(w, r, corsCfg) {
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func appendVary(h http.Header, token string) {
	existing := h.Get("Vary")
	if existing == "" {
		h.Set("Vary", token)
		return
	}
	for _, part := range strings.Split(existing, ",") {
		if strings.EqualFold(strings.TrimSpace(part), token) {
			return
		}
	}
	h.Set("Vary", existing+", "+token)
}

// WebSocketOrigins allows additional browser origins only when explicitly
// named. The HTTP wildcard does not grant cross-site shell access. The
// WebSocket library always accepts the request host and non-browser clients
// without Origin independently of this list.
func WebSocketOrigins() []string {
	var origins []string
	for _, origin := range GetCORSOriginFromEnv().Origins {
		u, err := url.Parse(origin)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.Scheme+"://"+u.Host != origin || strings.ContainsAny(origin, "*?") {
			continue
		}
		// AcceptOptions interprets square brackets as glob operators.
		origins = append(origins, strings.NewReplacer("[", `\[`, "]", `\]`).Replace(origin))
	}
	return origins
}
