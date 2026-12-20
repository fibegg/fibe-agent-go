package logger

import (
	"encoding/json"
	"io"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

var (
	redactedQueryKeyRe = regexp.MustCompile(`(?i)(?:token|password|secret|credential|authorization|api[-_]?key)`)

	mu             sync.RWMutex
	cachedLevel    int = -1
	stdoutOverride io.Writer
	stderrOverride io.Writer
)

const (
	levelError   = 0
	levelWarn    = 1
	levelLog     = 2
	levelDebug   = 3
	levelVerbose = 4
)

func parseLevelOrder(raw string) int {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "error":
		return levelError
	case "warn":
		return levelWarn
	case "debug":
		return levelDebug
	case "verbose":
		return levelVerbose
	case "info", "log", "":
		return levelLog
	default:
		return levelLog
	}
}

func currentLevelOrder() int {
	mu.RLock()
	lvl := cachedLevel
	mu.RUnlock()
	if lvl >= 0 {
		return lvl
	}
	mu.Lock()
	defer mu.Unlock()
	if cachedLevel < 0 {
		cachedLevel = parseLevelOrder(os.Getenv("LOG_LEVEL"))
	}
	return cachedLevel
}

// ResetLogLevelCacheForTests clears the cached LOG_LEVEL value.
func ResetLogLevelCacheForTests() {
	mu.Lock()
	cachedLevel = -1
	mu.Unlock()
}

// SetWritersForTests overrides stdout and stderr writers in unit tests.
func SetWritersForTests(stdout, stderr io.Writer) {
	mu.Lock()
	stdoutOverride = stdout
	stderrOverride = stderr
	mu.Unlock()
}

func shouldLog(order int) bool {
	return order <= currentLevelOrder()
}

func emitLine(isErrStream bool, payload map[string]any) {
	b, err := json.Marshal(payload)
	if err != nil {
		return
	}
	b = append(b, '\n')
	mu.RLock()
	var w io.Writer
	if isErrStream {
		w = stderrOverride
		if w == nil {
			w = os.Stderr
		}
	} else {
		w = stdoutOverride
		if w == nil {
			w = os.Stdout
		}
	}
	mu.RUnlock()
	_, _ = w.Write(b)
}

func isoTimestamp() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
}

// SanitizeRequestURL strips fragments and redacts credential-bearing query parameters,
// including percent-encoded parameter names and repeated occurrences, matching request-url.ts.
func SanitizeRequestURL(resource string) string {
	if idx := strings.IndexByte(resource, '#'); idx >= 0 {
		resource = resource[:idx]
	}
	qIdx := strings.IndexByte(resource, '?')
	if qIdx < 0 {
		return resource
	}
	pathPart := resource[:qIdx]
	rawQuery := resource[qIdx+1:]
	if rawQuery == "" {
		return pathPart
	}

	type kv struct {
		key string
		val string
	}
	var pairs []kv
	seenRedacted := make(map[string]bool)

	for _, part := range strings.Split(rawQuery, "&") {
		if part == "" {
			continue
		}
		var rawK, rawV string
		if eq := strings.IndexByte(part, '='); eq >= 0 {
			rawK, rawV = part[:eq], part[eq+1:]
		} else {
			rawK, rawV = part, ""
		}
		k, errK := url.QueryUnescape(rawK)
		if errK != nil {
			k = rawK
		}
		v, errV := url.QueryUnescape(rawV)
		if errV != nil {
			v = rawV
		}
		if redactedQueryKeyRe.MatchString(k) {
			lower := strings.ToLower(k)
			if seenRedacted[lower] {
				continue
			}
			seenRedacted[lower] = true
			pairs = append(pairs, kv{key: k, val: "[REDACTED]"})
		} else {
			pairs = append(pairs, kv{key: k, val: v})
		}
	}

	if len(pairs) == 0 {
		return pathPart
	}
	var b strings.Builder
	for i, p := range pairs {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(url.QueryEscape(p.key))
		b.WriteByte('=')
		b.WriteString(url.QueryEscape(p.val))
	}
	return pathPart + "?" + b.String()
}

// Logger emits structured container JSON lines with an optional context field.
type Logger struct {
	Context string
}

func New(context string) *Logger {
	return &Logger{Context: context}
}

func (l *Logger) write(level string, order int, isErr bool, msg string, extra map[string]any) {
	if !shouldLog(order) {
		return
	}
	entry := make(map[string]any, 4+len(extra))
	for k, v := range extra {
		entry[k] = v
	}
	entry["timestamp"] = isoTimestamp()
	entry["level"] = level
	if l != nil && l.Context != "" {
		entry["context"] = l.Context
	}
	entry["message"] = msg
	emitLine(isErr, entry)
}

func (l *Logger) Log(msg string, extra ...map[string]any) {
	var ex map[string]any
	if len(extra) > 0 {
		ex = extra[0]
	}
	l.write("log", levelLog, false, msg, ex)
}

func (l *Logger) Info(msg string, extra ...map[string]any) {
	l.Log(msg, extra...)
}

func (l *Logger) Warn(msg string, extra ...map[string]any) {
	var ex map[string]any
	if len(extra) > 0 {
		ex = extra[0]
	}
	l.write("warn", levelWarn, true, msg, ex)
}

func (l *Logger) Error(msg string, extra ...map[string]any) {
	var ex map[string]any
	if len(extra) > 0 {
		ex = extra[0]
	}
	l.write("error", levelError, true, msg, ex)
}

func (l *Logger) Debug(msg string, extra ...map[string]any) {
	var ex map[string]any
	if len(extra) > 0 {
		ex = extra[0]
	}
	l.write("debug", levelDebug, false, msg, ex)
}

func (l *Logger) Verbose(msg string, extra ...map[string]any) {
	var ex map[string]any
	if len(extra) > 0 {
		ex = extra[0]
	}
	l.write("verbose", levelVerbose, false, msg, ex)
}

// RequestLogParams holds fields logged for each HTTP response.
type RequestLogParams struct {
	RequestID  string
	Method     string
	URL        string
	StatusCode int
	DurationMs int64
}

// LogRequest logs a completed HTTP request with sanitized query parameters.
func LogRequest(p RequestLogParams) {
	if !shouldLog(levelLog) {
		return
	}
	emitLine(false, map[string]any{
		"timestamp":  isoTimestamp(),
		"level":      "log",
		"context":    "http",
		"message":    "request",
		"requestId":  p.RequestID,
		"method":     p.Method,
		"url":        SanitizeRequestURL(p.URL),
		"statusCode": p.StatusCode,
		"durationMs": p.DurationMs,
	})
}

// WsLogParams holds fields logged for WebSocket lifecycle events.
type WsLogParams struct {
	Event     string
	Action    string
	CloseCode int
	Count     int
	Error     string
}

// LogWs logs a WebSocket connect/disconnect/action/rate_limited event.
func LogWs(p WsLogParams) {
	if !shouldLog(levelLog) {
		return
	}
	entry := map[string]any{
		"timestamp": isoTimestamp(),
		"level":     "log",
		"context":   "ws",
		"message":   p.Event,
		"event":     p.Event,
	}
	if p.Action != "" {
		entry["action"] = p.Action
	}
	if p.CloseCode != 0 {
		entry["closeCode"] = p.CloseCode
	}
	if p.Count != 0 {
		entry["count"] = p.Count
	}
	if p.Error != "" {
		entry["error"] = p.Error
	}
	emitLine(false, entry)
}
