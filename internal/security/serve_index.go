package security

import (
	"bytes"
	"errors"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"

	"github.com/fibegg/fibe-agent-go/internal/logger"
)

var indexLogger = logger.New("ServeIndex")

// ShouldServeIndex matches serve-index.util.ts: returns false for /api/, /ws,
// /assets/, or paths containing a dot (static assets with extensions).
func ShouldServeIndex(urlPath string) bool {
	if strings.HasPrefix(urlPath, "/api/") ||
		strings.HasPrefix(urlPath, "/ws") ||
		strings.HasPrefix(urlPath, "/assets/") ||
		strings.ContainsRune(urlPath, '.') {
		return false
	}
	return true
}

// RenderIndexHTML ports serveIndexLogic from apps/api/src/app/serve-index.util.ts,
// using AGENT_BASE_PATH when set, else forwardedPrefix (from X-Forwarded-Prefix).
func RenderIndexHTML(indexBytes []byte, forwardedPrefix string) []byte {
	return RenderIndexHTMLWithBasePath(indexBytes, os.Getenv("AGENT_BASE_PATH"), forwardedPrefix)
}

// RenderIndexHTMLWithBasePath injects <base href="..."> and window.__BASENAME__
// immediately after the first "<head>" tag using sanitized prefix characters [a-zA-Z0-9/_-].
func RenderIndexHTMLWithBasePath(indexBytes []byte, agentBasePath, forwardedPrefix string) []byte {
	rawPrefix := agentBasePath
	if rawPrefix == "" {
		rawPrefix = forwardedPrefix
	}
	prefix := sanitizeBasePrefix(rawPrefix)

	var injection string
	if prefix != "" {
		baseHref := prefix
		if !strings.HasSuffix(baseHref, "/") {
			baseHref += "/"
		}
		basename := strings.TrimSuffix(prefix, "/")
		injection = "<head>\n    <base href=\"" + baseHref + "\" />\n    <script>window.__BASENAME__ = \"" + basename + "\";</script>"
	} else {
		injection = "<head>\n    <base href=\"/\" />\n    <script>window.__BASENAME__ = \"\";</script>"
	}

	headTag := []byte("<head>")
	idx := bytes.Index(indexBytes, headTag)
	if idx < 0 {
		out := make([]byte, len(indexBytes))
		copy(out, indexBytes)
		return out
	}

	out := make([]byte, 0, len(indexBytes)-len(headTag)+len(injection))
	out = append(out, indexBytes[:idx]...)
	out = append(out, injection...)
	out = append(out, indexBytes[idx+len(headTag):]...)
	return out
}

func sanitizeBasePrefix(raw string) string {
	if raw == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '/' || c == '_' || c == '-' {
			b.WriteByte(c)
		}
	}
	// A basename plus an API path must resolve on the Agent origin. A
	// double slash would instead be a network-path reference.
	return path.Clean("/" + b.String())
}

// IndexServer caches and serves SPA index.html from a public directory.
type IndexServer struct {
	publicDir string

	mu       sync.RWMutex
	cached   []byte
	hasCache bool
}

// NewIndexServer creates an IndexServer reading index.html from publicDir.
func NewIndexServer(publicDir string) *IndexServer {
	return &IndexServer{publicDir: publicDir}
}

// ClearCache clears the cached index.html contents (primarily for tests).
func (s *IndexServer) ClearCache() {
	s.mu.Lock()
	s.cached = nil
	s.hasCache = false
	s.mu.Unlock()
}

// ServeIndex serves SPA index.html if ShouldServeIndex(r.URL.Path) is true;
// otherwise calls next (or writes 404 Not Found if next is nil).
func (s *IndexServer) ServeIndex(w http.ResponseWriter, r *http.Request, next http.Handler) {
	if !ShouldServeIndex(r.URL.Path) {
		if next != nil {
			next.ServeHTTP(w, r)
			return
		}
		http.NotFound(w, r)
		return
	}

	raw, err := s.loadIndexHTML()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("Not Found"))
			return
		}
		indexLogger.Error("Error serving index.html: " + err.Error())
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("Internal Server Error"))
		return
	}

	var prefix string
	if peer, ok := parseAddrFromHostPort(r.RemoteAddr); ok && isAddrInPrefixes(peer.Unmap(), TrustedProxiesFromEnv()) {
		prefix = r.Header.Get("X-Forwarded-Prefix")
	}
	rendered := RenderIndexHTML(raw, prefix)
	w.Header().Set("Content-Type", "text/html")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(rendered)
}

func (s *IndexServer) loadIndexHTML() ([]byte, error) {
	s.mu.RLock()
	if s.hasCache {
		cached := s.cached
		s.mu.RUnlock()
		return cached, nil
	}
	s.mu.RUnlock()

	indexPath := filepath.Join(s.publicDir, "index.html")
	raw, err := os.ReadFile(indexPath)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	s.cached = raw
	s.hasCache = true
	s.mu.Unlock()
	return raw, nil
}
