package security

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/logger"
)

var auditLogger = logger.New("AuditService")

// AuditEntry matches the JSON-line format written by apps/api/src/app/audit/audit.service.ts.
type AuditEntry struct {
	Timestamp string         `json:"timestamp"`
	Action    string         `json:"action"`
	Resource  string         `json:"resource"`
	Actor     string         `json:"actor"`
	Details   map[string]any `json:"details,omitempty"`
}

// AuditService appends sanitized JSON-line audit events to <conversationDataDir>/audit.log.
type AuditService struct {
	mu                     sync.Mutex
	getConversationDataDir func() string
	now                    func() time.Time
}

// NewAuditService constructs an AuditService resolving the conversation data dir via fn.
func NewAuditService(getConversationDataDir func() string) *AuditService {
	return &AuditService{
		getConversationDataDir: getConversationDataDir,
		now:                    time.Now,
	}
}

// NewAuditServiceForDir constructs an AuditService writing to filepath.Join(dir, "audit.log").
func NewAuditServiceForDir(dir string) *AuditService {
	return NewAuditService(func() string { return dir })
}

// LogPath returns the path of the audit.log file.
func (a *AuditService) LogPath() string {
	if a == nil || a.getConversationDataDir == nil {
		return ""
	}
	return filepath.Join(a.getConversationDataDir(), "audit.log")
}

// LogEvent appends one sanitized JSON line to audit.log.
// Filesystem errors are logged and swallowed so audit failures never break requests.
func (a *AuditService) LogEvent(action, resource, actor string, details map[string]any) {
	if a == nil || a.getConversationDataDir == nil {
		return
	}
	nowFn := a.now
	if nowFn == nil {
		nowFn = time.Now
	}

	entry := AuditEntry{
		Timestamp: nowFn().UTC().Format("2006-01-02T15:04:05.000Z"),
		Action:    action,
		Resource:  logger.SanitizeRequestURL(resource),
		Actor:     actor,
	}
	if len(details) > 0 {
		entry.Details = details
	}

	line, err := json.Marshal(entry)
	if err != nil {
		auditLogger.Error("Failed to serialize audit log entry", map[string]any{"error": err.Error()})
		return
	}
	line = append(line, '\n')

	dir := a.getConversationDataDir()
	logPath := filepath.Join(dir, "audit.log")

	a.mu.Lock()
	defer a.mu.Unlock()

	_ = os.MkdirAll(dir, 0o755)
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		auditLogger.Error("Failed to write to audit log: " + err.Error())
		return
	}
	_, writeErr := f.Write(line)
	closeErr := f.Close()
	if writeErr != nil {
		auditLogger.Error("Failed to write to audit log: " + writeErr.Error())
	} else if closeErr != nil {
		auditLogger.Error("Failed to close audit log: " + closeErr.Error())
	}
}

// AuditMiddleware audits mutating HTTP requests (POST, PUT, DELETE, PATCH)
// matching apps/api/src/app/audit/audit.interceptor.ts.
// Mount AFTER RateLimiter and AuthGuard so rejected requests are not audited and
// IsAuthenticated(r) reflects validated credentials.
func AuditMiddleware(audit *AuditService) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if audit != nil && isAuditedMethod(r.Method) {
				actor := "Anonymous"
				if IsAuthenticated(r) {
					actor = "AuthenticatedUser"
				}
				resource := r.RequestURI
				if resource == "" && r.URL != nil {
					resource = r.URL.RequestURI()
				}
				audit.LogEvent(r.Method, resource, actor, nil)
			}
			next.ServeHTTP(w, r)
		})
	}
}

func isAuditedMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch:
		return true
	default:
		return false
	}
}
