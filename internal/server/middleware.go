package server

import (
	"bufio"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/logger"
	"github.com/google/uuid"
)

// statusRecorder captures the HTTP response status code while preserving
// http.Flusher, http.Hijacker, and http.ResponseController Unwrap() compatibility.
type statusRecorder struct {
	http.ResponseWriter
	statusCode  int
	wroteHeader bool
}

func (r *statusRecorder) WriteHeader(code int) {
	if !r.wroteHeader {
		r.statusCode = code
		r.wroteHeader = true
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if !r.wroteHeader {
		r.statusCode = http.StatusOK
		r.wroteHeader = true
	}
	return r.ResponseWriter.Write(b)
}

func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (r *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hj, ok := r.ResponseWriter.(http.Hijacker); ok {
		return hj.Hijack()
	}
	return nil, nil, http.ErrNotSupported
}

func (r *statusRecorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

// requestLoggingMiddleware mirrors Fastify's onRequest / onResponse hooks in main.ts,
// generating or forwarding X-Request-Id and emitting sanitized JSON access logs.
func requestLoggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		reqID := r.Header.Get("X-Request-Id")
		if reqID == "" {
			reqID = uuid.NewString()
		}

		rec := &statusRecorder{
			ResponseWriter: w,
			statusCode:     http.StatusOK,
		}
		next.ServeHTTP(rec, r)

		rawURL := r.RequestURI
		if rawURL == "" && r.URL != nil {
			rawURL = r.URL.RequestURI()
		}
		logger.LogRequest(logger.RequestLogParams{
			RequestID:  reqID,
			Method:     r.Method,
			URL:        rawURL,
			StatusCode: rec.statusCode,
			DurationMs: time.Since(start).Milliseconds(),
		})
	})
}

// isWebSocketUpgrade reports whether r is an HTTP/1.1 WebSocket upgrade request.
func isWebSocketUpgrade(r *http.Request) bool {
	if r == nil || !strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket") {
		return false
	}
	for _, val := range r.Header.Values("Connection") {
		for _, tok := range strings.Split(val, ",") {
			if strings.EqualFold(strings.TrimSpace(tok), "upgrade") {
				return true
			}
		}
	}
	return false
}
