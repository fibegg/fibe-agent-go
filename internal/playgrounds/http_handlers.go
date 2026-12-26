package playgrounds

import (
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"strings"

	"github.com/fibegg/fibe-agent-go/internal/trustedfs"
)

// PlaygroundsHandler exposes HTTP handlers matching PlaygroundsController (`/api/playgrounds/*`).
type PlaygroundsHandler struct {
	service    *PlaygroundsService
	browser    *PlaygroundBrowserService
	httpClient *http.Client
}

// NewPlaygroundsHandler constructs HTTP handlers for `/api/playgrounds/*`.
func NewPlaygroundsHandler(service *PlaygroundsService, browser *PlaygroundBrowserService) *PlaygroundsHandler {
	if browser == nil && service != nil {
		browser = service.Browser()
	}
	return &PlaygroundsHandler{
		service: service,
		browser: browser,
	}
}

// SetDiagnosticsClient sets an optional HTTP client used by GET /api/playgrounds/preview-diagnostics.
func (h *PlaygroundsHandler) SetDiagnosticsClient(c *http.Client) {
	h.httpClient = c
}

// RegisterRoutes mounts all `/api/playgrounds/*` routes onto mux using Go 1.22+ method+path patterns.
func (h *PlaygroundsHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/playgrounds", h.HandleGetTree)
	mux.HandleFunc("GET /api/playgrounds/stats", h.HandleGetStats)
	mux.HandleFunc("GET /api/playgrounds/urls", h.HandleGetURLs)
	mux.HandleFunc("GET /api/playgrounds/repos", h.HandleGetRepos)
	mux.HandleFunc("GET /api/playgrounds/preview-diagnostics", h.HandlePreviewDiagnostics)
	mux.HandleFunc("GET /api/playgrounds/diff", h.HandleGetDiff)
	mux.HandleFunc("POST /api/playgrounds/git-stage", h.HandleGitStage)
	mux.HandleFunc("POST /api/playgrounds/git-unstage", h.HandleGitUnstage)
	mux.HandleFunc("POST /api/playgrounds/git-commit", h.HandleGitCommit)
	mux.HandleFunc("POST /api/playgrounds/git-branch", h.HandleGitBranch)
	mux.HandleFunc("POST /api/playgrounds/git-push", h.HandleGitPush)
	mux.HandleFunc("POST /api/playgrounds/git-pr", h.HandleGitPR)
	mux.HandleFunc("GET /api/playgrounds/file", h.HandleGetFile)
	mux.HandleFunc("GET /api/playgrounds/file/raw", h.HandleGetRawFile)
	mux.HandleFunc("PUT /api/playgrounds/file", h.HandleSaveFile)
	mux.HandleFunc("POST /api/playgrounds/upload", h.HandleUpload)
	mux.HandleFunc("GET /api/playgrounds/browse", h.HandleBrowse)
	mux.HandleFunc("POST /api/playgrounds/link", h.HandleLink)
	mux.HandleFunc("POST /api/playgrounds/unlink", h.HandleUnlink)
	mux.HandleFunc("GET /api/playgrounds/current", h.HandleCurrent)
}

func (h *PlaygroundsHandler) HandleGetTree(w http.ResponseWriter, r *http.Request) {
	tree, err := h.service.GetTree(r.Context())
	if err != nil {
		WriteErrorJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, tree)
}

func (h *PlaygroundsHandler) HandleGetStats(w http.ResponseWriter, r *http.Request) {
	stats, err := h.service.GetStats(r.Context())
	if err != nil {
		WriteErrorJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, stats)
}

func (h *PlaygroundsHandler) HandleGetURLs(w http.ResponseWriter, r *http.Request) {
	urls := h.service.GetURLs(r.Context(), r.URL.Query().Get("playground"))
	writeJSON(w, http.StatusOK, map[string]any{"urls": urls})
}

func (h *PlaygroundsHandler) HandleGetRepos(w http.ResponseWriter, r *http.Request) {
	repos, err := h.service.GetRepos(r.Context())
	if err != nil {
		WriteErrorJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"repos": repos})
}

func (h *PlaygroundsHandler) HandlePreviewDiagnostics(w http.ResponseWriter, r *http.Request) {
	rawURL := r.URL.Query().Get("url")
	if rawURL == "" {
		WriteErrorJSON(w, NewBadRequestError("Preview URL is required"))
		return
	}
	res, err := DiagnosePreviewURLWithClient(r.Context(), rawURL, h.httpClient)
	if err != nil {
		WriteErrorJSON(w, NewBadRequestError(err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *PlaygroundsHandler) HandleGetDiff(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	res, err := h.service.GetGitFileDiff(r.Context(), q.Get("file"), q.Get("repo"))
	if err != nil {
		WriteErrorJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *PlaygroundsHandler) HandleGitStage(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Files   []string `json:"files"`
		Confirm bool     `json:"confirm"`
		Repo    string   `json:"repo"`
	}
	if !decodeOptionalJSON(w, r, &body, maxActionBytes) {
		return
	}
	res, err := h.service.StageGitFiles(r.Context(), body.Files, body.Confirm, body.Repo)
	if err != nil {
		WriteErrorJSON(w, NewBadRequestError(err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *PlaygroundsHandler) HandleGitUnstage(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Files   []string `json:"files"`
		Confirm bool     `json:"confirm"`
		Repo    string   `json:"repo"`
	}
	if !decodeOptionalJSON(w, r, &body, maxActionBytes) {
		return
	}
	res, err := h.service.UnstageGitFiles(r.Context(), body.Files, body.Confirm, body.Repo)
	if err != nil {
		WriteErrorJSON(w, NewBadRequestError(err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *PlaygroundsHandler) HandleGitCommit(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Files   []string `json:"files"`
		Message string   `json:"message"`
		Confirm bool     `json:"confirm"`
		Repo    string   `json:"repo"`
	}
	if !decodeOptionalJSON(w, r, &body, maxActionBytes) {
		return
	}
	res, err := h.service.commitGit(r.Context(), body.Message, body.Confirm, body.Repo, body.Files)
	if err != nil {
		WriteErrorJSON(w, NewBadRequestError(err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *PlaygroundsHandler) HandleGitBranch(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Create string `json:"create"`
		Repo   string `json:"repo"`
	}
	if !decodeOptionalJSON(w, r, &body, maxActionBytes) {
		return
	}
	res, err := h.service.BranchGit(r.Context(), body.Create, body.Repo)
	if err != nil {
		WriteErrorJSON(w, NewBadRequestError(err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *PlaygroundsHandler) HandleGitPush(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Remote  string `json:"remote"`
		Branch  string `json:"branch"`
		Confirm bool   `json:"confirm"`
		Repo    string `json:"repo"`
	}
	if !decodeOptionalJSON(w, r, &body, maxActionBytes) {
		return
	}
	res, err := h.service.PushGit(r.Context(), body.Confirm, body.Remote, body.Branch, body.Repo)
	if err != nil {
		WriteErrorJSON(w, NewBadRequestError(err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *PlaygroundsHandler) HandleGitPR(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Title   string `json:"title"`
		Body    string `json:"body"`
		Confirm bool   `json:"confirm"`
		Repo    string `json:"repo"`
	}
	if !decodeOptionalJSON(w, r, &body, maxActionBytes) {
		return
	}
	res, err := h.service.CreateDraftPRWithGh(r.Context(), body.Confirm, body.Title, body.Body, body.Repo)
	if err != nil {
		WriteErrorJSON(w, NewBadRequestError(err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *PlaygroundsHandler) HandleGetFile(w http.ResponseWriter, r *http.Request) {
	relPath := r.URL.Query().Get("path")
	if relPath == "" {
		writeJSON(w, http.StatusOK, map[string]string{"content": ""})
		return
	}
	content, err := h.service.GetFileContent(r.Context(), relPath)
	if err != nil {
		WriteErrorJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"content": content, "version": contentVersion([]byte(content))})
}

func (h *PlaygroundsHandler) HandleGetRawFile(w http.ResponseWriter, r *http.Request) {
	relPath := r.URL.Query().Get("path")
	if relPath == "" {
		WriteErrorJSON(w, NewNotFoundError("Invalid path"))
		return
	}
	raw, err := h.service.OpenRawFile(r.Context(), relPath)
	if err != nil {
		WriteErrorJSON(w, err)
		return
	}
	defer raw.Close()
	serveRawFile(w, r, relPath, raw)
}

func (h *PlaygroundsHandler) HandleSaveFile(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path    *string `json:"path"`
		Content *string `json:"content"`
		Version string  `json:"version"`
	}
	if !decodeOptionalJSON(w, r, &body, maxFileMutationBytes) {
		return
	}
	if body.Path == nil || *body.Path == "" {
		WriteErrorJSON(w, NewNotFoundError("Invalid path"))
		return
	}
	if body.Content == nil {
		WriteErrorJSON(w, NewNotFoundError("Invalid content"))
		return
	}
	if err := h.service.SaveFileContent(r.Context(), *body.Path, *body.Content, body.Version); err != nil {
		WriteErrorJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "version": contentVersion([]byte(*body.Content))})
}

func (h *PlaygroundsHandler) HandleUpload(w http.ResponseWriter, r *http.Request) {
	part, err := readFirstMultipartFile(r)
	if err != nil {
		WriteErrorJSON(w, err)
		return
	}
	defer part.Close()

	dir := r.URL.Query().Get("dir")
	savedPath, err := h.service.UploadFileStream(r.Context(), dir, part.FileName(), part, MaxUploadBytes)
	if err != nil {
		WriteErrorJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": savedPath})
}

func (h *PlaygroundsHandler) HandleBrowse(w http.ResponseWriter, r *http.Request) {
	entries, err := h.browser.Browse(r.Context(), r.URL.Query().Get("path"))
	if err != nil {
		WriteErrorJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, entries)
}

func (h *PlaygroundsHandler) HandleLink(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path *string `json:"path"`
	}
	if !decodeOptionalJSON(w, r, &body, maxActionBytes) {
		return
	}
	if body.Path == nil || *body.Path == "" {
		WriteErrorJSON(w, NewNotFoundError("Invalid path"))
		return
	}
	res, err := h.browser.LinkPlayground(r.Context(), *body.Path)
	if err != nil {
		WriteErrorJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "linkedPath": res.LinkedPath})
}

func (h *PlaygroundsHandler) HandleUnlink(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Confirm bool `json:"confirm"`
	}
	if !decodeOptionalJSON(w, r, &body, maxActionBytes) {
		return
	}
	if err := h.browser.UnlinkPlayground(r.Context(), body.Confirm); err != nil {
		WriteErrorJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *PlaygroundsHandler) HandleCurrent(w http.ResponseWriter, r *http.Request) {
	cur, err := h.browser.Current(r.Context())
	if err != nil {
		WriteErrorJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"current": cur})
}

// AgentFilesHandler exposes HTTP handlers matching AgentFilesController (`/api/agent-files/*`).
type AgentFilesHandler struct {
	service *AgentFilesService
}

// NewAgentFilesHandler constructs HTTP handlers for `/api/agent-files/*`.
func NewAgentFilesHandler(service *AgentFilesService) *AgentFilesHandler {
	return &AgentFilesHandler{service: service}
}

// RegisterRoutes mounts all `/api/agent-files/*` routes onto mux.
func (h *AgentFilesHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/agent-files", h.HandleGetTree)
	mux.HandleFunc("GET /api/agent-files/stats", h.HandleGetStats)
	mux.HandleFunc("GET /api/agent-files/file", h.HandleGetFile)
	mux.HandleFunc("GET /api/agent-files/file/raw", h.HandleGetRawFile)
	mux.HandleFunc("PUT /api/agent-files/file", h.HandleSaveFile)
	mux.HandleFunc("POST /api/agent-files/upload", h.HandleUpload)
}

func (h *AgentFilesHandler) HandleGetTree(w http.ResponseWriter, r *http.Request) {
	tree, err := h.service.GetTree(r.Context(), r.URL.Query().Get("conversationId"))
	if err != nil {
		WriteErrorJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, tree)
}

func (h *AgentFilesHandler) HandleGetStats(w http.ResponseWriter, r *http.Request) {
	stats, err := h.service.GetStats(r.Context(), r.URL.Query().Get("conversationId"))
	if err != nil {
		WriteErrorJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, stats)
}

func (h *AgentFilesHandler) HandleGetFile(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	relPath := q.Get("path")
	if relPath == "" {
		writeJSON(w, http.StatusOK, map[string]string{"content": ""})
		return
	}
	content, err := h.service.GetFileContent(r.Context(), relPath, q.Get("conversationId"))
	if err != nil {
		WriteErrorJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"content": content, "version": contentVersion([]byte(content))})
}

func (h *AgentFilesHandler) HandleGetRawFile(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	relPath := q.Get("path")
	if relPath == "" {
		WriteErrorJSON(w, NewNotFoundError("Invalid path"))
		return
	}
	raw, err := h.service.OpenRawFile(r.Context(), relPath, q.Get("conversationId"))
	if err != nil {
		WriteErrorJSON(w, err)
		return
	}
	defer raw.Close()
	serveRawFile(w, r, relPath, raw)
}

func (h *AgentFilesHandler) HandleSaveFile(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path    *string `json:"path"`
		Content *string `json:"content"`
		Version string  `json:"version"`
	}
	if !decodeOptionalJSON(w, r, &body, maxFileMutationBytes) {
		return
	}
	if body.Path == nil || *body.Path == "" {
		WriteErrorJSON(w, NewNotFoundError("Invalid path"))
		return
	}
	if body.Content == nil {
		WriteErrorJSON(w, NewNotFoundError("Invalid content"))
		return
	}
	if err := h.service.SaveFileContent(r.Context(), *body.Path, *body.Content, r.URL.Query().Get("conversationId"), body.Version); err != nil {
		WriteErrorJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "version": contentVersion([]byte(*body.Content))})
}

func (h *AgentFilesHandler) HandleUpload(w http.ResponseWriter, r *http.Request) {
	part, err := readFirstMultipartFile(r)
	if err != nil {
		WriteErrorJSON(w, err)
		return
	}
	defer part.Close()

	q := r.URL.Query()
	savedPath, err := h.service.UploadFileStream(r.Context(), q.Get("dir"), part.FileName(), part, MaxUploadBytes, q.Get("conversationId"))
	if err != nil {
		WriteErrorJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": savedPath})
}

func serveRawFile(w http.ResponseWriter, r *http.Request, relPath string, raw *RawFileResponse) {
	w.Header().Set("Content-Type", raw.ContentType)
	disposition := raw.ContentDisposition
	// HTML previews are rendered in a sandboxed frame. A direct navigation
	// must not turn a workspace document into an Agent-origin page.
	if r.Header.Get("Sec-Fetch-Dest") == "document" && (raw.ContentType == "text/html" || raw.ContentType == "image/svg+xml") {
		disposition = strings.Replace(disposition, "inline;", "attachment;", 1)
	}
	w.Header().Set("Content-Disposition", disposition)
	if raw.CacheControl != "" {
		w.Header().Set("Cache-Control", raw.CacheControl)
	}
	http.ServeContent(w, r, relPath, raw.ModTime, raw.File)
}

const (
	maxActionBytes = 1 << 20
	// Each byte of an allowed text file can expand to six bytes in a JSON
	// Unicode escape. Reserve separate space for the path and version.
	maxFileMutationBytes = 6*trustedfs.MaxFileBytes + maxActionBytes
)

func decodeOptionalJSON(w http.ResponseWriter, r *http.Request, dst any, limit int64) bool {
	if r.Body == nil {
		return true
	}
	tooLarge := func() bool {
		WriteErrorJSON(w, NewPayloadTooLargeError("Request body is too large"))
		return false
	}
	if r.ContentLength > limit {
		return tooLarge()
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	dec := json.NewDecoder(r.Body)
	err := dec.Decode(dst)
	if errors.Is(err, io.EOF) {
		return true
	}
	if err == nil {
		// Enforce the limit even when the first object is followed by more
		// bytes. A mutation can never use a partially decoded request.
		err = dec.Decode(new(struct{}))
		if errors.Is(err, io.EOF) {
			return true
		}
	}
	var overflow *http.MaxBytesError
	if errors.As(err, &overflow) {
		return tooLarge()
	}
	WriteErrorJSON(w, NewBadRequestError("Invalid request body"))
	return false
}

func readFirstMultipartFile(r *http.Request) (*multipart.Part, error) {
	mr, err := r.MultipartReader()
	if err != nil {
		return nil, NewNotFoundError("No file uploaded")
	}
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			return nil, NewNotFoundError("No file uploaded")
		}
		if err != nil {
			return nil, NewBadRequestError(err.Error())
		}
		if strings.TrimSpace(part.FileName()) != "" {
			return part, nil
		}
		_ = part.Close()
	}
}
