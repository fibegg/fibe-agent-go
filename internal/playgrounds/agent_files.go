package playgrounds

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/fibegg/fibe-agent-go/internal/trustedfs"
)

// DefaultConversationID matches conversation-manager.service.ts.
const DefaultConversationID = "default"

// AgentFileEntry models one node in GET /api/agent-files.
type AgentFileEntry struct {
	Name     string           `json:"name"`
	Path     string           `json:"path"`
	Type     string           `json:"type"` // "file" | "directory"
	Mtime    *float64         `json:"mtime,omitempty"`
	Children []AgentFileEntry `json:"children,omitempty"`
}

// MarshalJSON ensures directories always serialize `"children": [...]` and files omit it.
func (e AgentFileEntry) MarshalJSON() ([]byte, error) {
	if e.Type == "directory" {
		children := e.Children
		if children == nil {
			children = []AgentFileEntry{}
		}
		type dirEntry struct {
			Name     string           `json:"name"`
			Path     string           `json:"path"`
			Type     string           `json:"type"`
			Children []AgentFileEntry `json:"children"`
		}
		return json.Marshal(dirEntry{
			Name:     e.Name,
			Path:     e.Path,
			Type:     e.Type,
			Children: children,
		})
	}
	type fileEntry struct {
		Name  string   `json:"name"`
		Path  string   `json:"path"`
		Type  string   `json:"type"`
		Mtime *float64 `json:"mtime,omitempty"`
	}
	return json.Marshal(fileEntry{
		Name:  e.Name,
		Path:  e.Path,
		Type:  e.Type,
		Mtime: e.Mtime,
	})
}

// AgentWorkspaceStats models GET /api/agent-files/stats.
type AgentWorkspaceStats struct {
	FileCount          int  `json:"fileCount"`
	TotalLines         int  `json:"totalLines"`
	WorkspaceAvailable bool `json:"workspaceAvailable"`
}

// WorkspaceResolver resolves and prepares the agent working directory for a conversation.
// Returning "" indicates no workspace is available (e.g. mock provider or unknown conversation).
type WorkspaceResolver interface {
	ResolveWorkingDir(conversationID string) string
}

// WorkspaceResolverFunc adapts a function to WorkspaceResolver.
type WorkspaceResolverFunc func(conversationID string) string

func (f WorkspaceResolverFunc) ResolveWorkingDir(conversationID string) string {
	return f(conversationID)
}

// DefaultWorkspaceResolver resolves provider workspace paths following ProviderConversationPaths
// and Spec Section 4.1.
type DefaultWorkspaceResolver struct {
	// Provider is AGENT_PROVIDER (defaults to "claude-code").
	Provider string
	// DataDir is the root data directory (e.g. "<cwd>/data").
	DataDir string
	// DefaultConversationDataDir is `<dataDir>/<sanitizedAgentId>`.
	DefaultConversationDataDir string
	// ConversationExists, when non-nil, checks if conversationID is known before preparing directories.
	ConversationExists func(conversationID string) bool
}

// ResolveWorkingDir computes and best-effort prepares the workspace directory for conversationID.
func (r *DefaultWorkspaceResolver) ResolveWorkingDir(conversationID string) string {
	if conversationID == "" {
		conversationID = DefaultConversationID
	}
	if r.ConversationExists != nil && !r.ConversationExists(conversationID) {
		return ""
	}

	provider := strings.ToLower(strings.TrimSpace(r.Provider))
	if provider == "" {
		provider = "claude-code"
	}

	sharedDir := r.DefaultConversationDataDir
	if sharedDir == "" {
		sharedDir = filepath.Join(r.DataDir, DefaultConversationID)
	}

	convDir := sharedDir
	if conversationID != "" && conversationID != DefaultConversationID {
		convDir = filepath.Join(r.DataDir, "conversations", conversationID)
	}

	var dir string
	prepare := true
	switch provider {
	case "claude-code":
		dir = filepath.Join(sharedDir, "claude_workspace")
	case "openai", "openai-codex":
		dir = filepath.Join(sharedDir, "codex_workspace")
	case "gemini":
		dir = filepath.Join(sharedDir, "gemini_workspace")
	case "antigravity":
		dir = filepath.Join(sharedDir, "antigravity_workspace")
	case "opencode", "opencodex":
		dir = filepath.Join(sharedDir, "opencode_workspace")
	case "pi":
		joined := filepath.Join(sharedDir, "pi_workspace")
		if abs, err := filepath.Abs(joined); err == nil {
			dir = abs
		} else {
			dir = joined
		}
	case "cursor":
		dir = filepath.Join(convDir, "cursor_workspace")
		prepare = false // cursor creates workspace on session/file write
	case "mock":
		return ""
	default:
		dir = filepath.Join(sharedDir, "claude_workspace")
	}

	if prepare && dir != "" {
		_ = os.MkdirAll(dir, 0o755)
	}
	return dir
}

// AgentFilesService implements `/api/agent-files/*` matching agent-files.service.ts.
type AgentFilesService struct {
	resolver    WorkspaceResolver
	playgrounds *PlaygroundsService
	inflight    *coalescer
}

// NewAgentFilesService constructs an AgentFilesService.
// playgrounds may be nil when no linked playground repositories are needed.
func NewAgentFilesService(resolver WorkspaceResolver, playgrounds *PlaygroundsService) *AgentFilesService {
	return &AgentFilesService{
		resolver:    resolver,
		playgrounds: playgrounds,
		inflight:    newCoalescer(),
	}
}

func normalizeConvID(conversationID string) string {
	if conversationID == "" {
		return DefaultConversationID
	}
	return conversationID
}

// GetAgentWorkingDir resolves and prepares the working directory for conversationID ("" if unavailable).
func (s *AgentFilesService) GetAgentWorkingDir(conversationID string) string {
	if s.resolver == nil {
		return ""
	}
	return s.resolver.ResolveWorkingDir(normalizeConvID(conversationID))
}

// GetTree returns the file tree of the agent workspace, coalesced per conversationId.
func (s *AgentFilesService) GetTree(ctx context.Context, conversationID string) ([]AgentFileEntry, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	convID := normalizeConvID(conversationID)
	return coalesceDo(ctx, s.inflight, "tree:"+convID, func(runCtx context.Context) ([]AgentFileEntry, error) {
		return s.buildTree(runCtx, convID)
	})
}

func (s *AgentFilesService) buildTree(ctx context.Context, convID string) ([]AgentFileEntry, error) {
	dir := s.GetAgentWorkingDir(convID)
	if dir == "" {
		return []AgentFileEntry{}, nil
	}
	scope, err := s.fileScope(ctx, convID, dir)
	if err != nil {
		return []AgentFileEntry{}, nil
	}
	readFn := trustedReadStringFunc(ctx, scope)
	settings := trustedfs.LoadWorkspaceSettings(dir, readFn)
	ig := trustedfs.EmptyGitignoreFilter
	return s.readDir(ctx, dir, "", ig, settings, scope, 0, nil), nil
}

// GetStats returns fileCount, totalLines, and workspaceAvailable, coalesced per conversationId.
func (s *AgentFilesService) GetStats(ctx context.Context, conversationID string) (AgentWorkspaceStats, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	convID := normalizeConvID(conversationID)
	return coalesceDo(ctx, s.inflight, "stats:"+convID, func(runCtx context.Context) (AgentWorkspaceStats, error) {
		return s.buildStats(runCtx, convID)
	})
}

func (s *AgentFilesService) buildStats(ctx context.Context, convID string) (AgentWorkspaceStats, error) {
	dir := s.GetAgentWorkingDir(convID)
	if dir == "" {
		return AgentWorkspaceStats{FileCount: 0, TotalLines: 0, WorkspaceAvailable: false}, nil
	}
	scope, err := s.fileScope(ctx, convID, dir)
	if err != nil {
		return AgentWorkspaceStats{FileCount: 0, TotalLines: 0, WorkspaceAvailable: false}, nil
	}
	readFn := trustedReadStringFunc(ctx, scope)
	settings := trustedfs.LoadWorkspaceSettings(dir, readFn)
	ig := trustedfs.EmptyGitignoreFilter
	fileCount, totalLines := countDirectoryStats(ctx, dir, ig, settings, scope, 0, nil)
	return AgentWorkspaceStats{
		FileCount:          fileCount,
		TotalLines:         totalLines,
		WorkspaceAvailable: true,
	}, nil
}

func (s *AgentFilesService) fileScope(ctx context.Context, convID, preparedRoot string) (trustedfs.Scope, error) {
	root := preparedRoot
	if root == "" {
		root = s.GetAgentWorkingDir(convID)
	}
	if root == "" {
		return trustedfs.Scope{}, NewNotFoundError("No agent working directory")
	}
	settings := trustedfs.LoadWorkspaceSettingsTrusted(ctx, root)
	var trustedRoots []string
	if s.playgrounds != nil {
		if repos, err := s.playgrounds.GetRepos(ctx); err == nil {
			trustedRoots = make([]string, 0, len(repos))
			for _, repo := range repos {
				if repo.RepoRoot != "" {
					trustedRoots = append(trustedRoots, repo.RepoRoot)
				}
			}
		}
	}
	return trustedfs.Scope{
		Root:         root,
		TrustedRoots: trustedRoots,
		IgnoredNames: settings.IgnoredNamesSlice(),
	}, nil
}

// GetFileBuffer reads raw file bytes from the agent workspace.
func (s *AgentFilesService) GetFileBuffer(ctx context.Context, relPath, conversationID string) ([]byte, error) {
	scope, err := s.fileScope(ctx, normalizeConvID(conversationID), "")
	if err != nil {
		return nil, err
	}
	return trustedfs.ReadTrustedFile(ctx, scope, relPath)
}

// GetFileContent reads a UTF-8 file string from the agent workspace.
func (s *AgentFilesService) GetFileContent(ctx context.Context, relPath, conversationID string) (string, error) {
	buf, err := s.GetFileBuffer(ctx, relPath, conversationID)
	if err != nil {
		return "", err
	}
	return string(buf), nil
}

// OpenRawFile opens an agent workspace file via O_NOFOLLOW descriptor walk for zero-copy streaming.
func (s *AgentFilesService) OpenRawFile(ctx context.Context, relPath, conversationID string) (*RawFileResponse, error) {
	scope, err := s.fileScope(ctx, normalizeConvID(conversationID), "")
	if err != nil {
		return nil, err
	}
	opened, err := trustedfs.OpenTrustedFile(ctx, scope, relPath)
	if err != nil {
		return nil, err
	}
	return &RawFileResponse{
		File:               opened.File,
		Size:               opened.Size,
		ModTime:            opened.ModTime,
		ContentType:        ContentTypeFromFilename(relPath),
		ContentDisposition: ContentDispositionInline(relPath),
		CacheControl:       "no-cache",
	}, nil
}

// GetFilePath returns the canonical path for metadata only; never reopen for content I/O.
func (s *AgentFilesService) GetFilePath(ctx context.Context, relPath, conversationID string) (string, error) {
	scope, err := s.fileScope(ctx, normalizeConvID(conversationID), "")
	if err != nil {
		return "", err
	}
	return trustedfs.InspectTrustedFile(ctx, scope, relPath)
}

// SaveFileContent writes UTF-8 content to relPath in the agent workspace.
func (s *AgentFilesService) SaveFileContent(ctx context.Context, relPath, content, conversationID string, openedVersion ...string) error {
	scope, err := s.fileScope(ctx, normalizeConvID(conversationID), "")
	if err != nil {
		return err
	}
	return writeIfUnchanged(ctx, scope, relPath, content, openedVersion)
}

// UploadFile writes buffer bytes into relDir/sanitized(filename) in the agent workspace.
func (s *AgentFilesService) UploadFile(ctx context.Context, relDir, filename string, content []byte, conversationID string) (string, error) {
	return s.UploadFileStream(ctx, relDir, filename, bytes.NewReader(content), trustedfs.MaxFileBytes, conversationID)
}

// UploadFileStream streams r into relDir/sanitized(filename) up to maxBytes in the agent workspace.
func (s *AgentFilesService) UploadFileStream(ctx context.Context, relDir, filename string, r io.Reader, maxBytes int64, conversationID string) (string, error) {
	scope, err := s.fileScope(ctx, normalizeConvID(conversationID), "")
	if err != nil {
		return "", err
	}
	return trustedfs.UploadTrustedFile(ctx, scope, relDir, filename, r, maxBytes)
}

// GetFolderFileContents returns all accessible non-ignored, non-generated, non-hidden files under relPath.
func (s *AgentFilesService) GetFolderFileContents(ctx context.Context, relPath, conversationID string) ([]FileContentEntry, error) {
	scope, err := s.fileScope(ctx, normalizeConvID(conversationID), "")
	if err != nil {
		return nil, err
	}
	readFn := trustedReadStringFunc(ctx, scope)
	settings := trustedfs.LoadWorkspaceSettings(scope.Root, readFn)

	base, err := filepath.Abs(scope.Root)
	if err != nil {
		return nil, NewNotFoundError("Folder not found")
	}
	absPath := filepath.Clean(filepath.Join(base, relPath))
	rel, err := filepath.Rel(base, absPath)
	if err != nil || rel == "" || rel == "." || strings.HasPrefix(rel, "..") {
		return nil, NewNotFoundError("Folder not found")
	}
	if _, err := trustedfs.ListTrustedDirectory(ctx, scope, rel); err != nil {
		return nil, err
	}
	return collectFolderContents(ctx, absPath, filepath.ToSlash(rel), settings, scope, 0, nil), nil
}

func (s *AgentFilesService) readDir(
	ctx context.Context,
	absPath string,
	relativePath string,
	parentIg trustedfs.GitignoreFilter,
	settings trustedfs.ResolvedWorkspaceSettings,
	scope trustedfs.Scope,
	depth int,
	ancestors map[string]bool,
) []AgentFileEntry {
	if depth > MaxTraversalDepth || settings.IgnoredNames[filepath.Base(absPath)] {
		return []AgentFileEntry{}
	}
	ig := trustedfs.LoadGitignore(absPath, parentIg, trustedReadStringFunc(ctx, scope))
	snap, err := trustedfs.ReadTrustedDir(ctx, scope, relOrEmpty(scope.Root, absPath))
	if err != nil {
		return []AgentFileEntry{}
	}
	if ancestors[snap.Identity] {
		return []AgentFileEntry{}
	}
	nextAncestors := cloneAncestors(ancestors, snap.Identity)

	type dirItem struct {
		name string
		abs  string
		rel  string
	}
	type fileItem struct {
		name  string
		rel   string
		mtime float64
	}
	var dirs []dirItem
	var files []fileItem

	for _, e := range snap.Entries {
		name := e.Name
		if e.Type == trustedfs.EntryTypeDirectory && trustedfs.IsGeneratedWorkspacePath(scope.Root, filepath.Join(absPath, name)) {
			continue
		}
		if settings.ShouldSkipEntry(name) {
			continue
		}
		if trustedfs.IgnoresEntry(ig, name, e.Type == trustedfs.EntryTypeDirectory) {
			continue
		}
		rel := name
		if relativePath != "" {
			rel = relativePath + "/" + name
		}
		switch e.Type {
		case trustedfs.EntryTypeDirectory:
			dirs = append(dirs, dirItem{name: name, abs: filepath.Join(absPath, name), rel: rel})
		case trustedfs.EntryTypeFile:
			files = append(files, fileItem{name: name, rel: rel, mtime: e.Mtime})
		}
	}

	sort.Slice(dirs, func(i, j int) bool { return dirs[i].name < dirs[j].name })
	sort.Slice(files, func(i, j int) bool { return files[i].name < files[j].name })

	result := make([]AgentFileEntry, 0, len(dirs)+len(files))
	for _, d := range dirs {
		result = append(result, AgentFileEntry{
			Name:     d.name,
			Path:     d.rel,
			Type:     "directory",
			Children: s.readDir(ctx, d.abs, d.rel, ig, settings, scope, depth+1, nextAncestors),
		})
	}
	for _, f := range files {
		mt := f.mtime
		result = append(result, AgentFileEntry{
			Name:  f.name,
			Path:  f.rel,
			Type:  "file",
			Mtime: &mt,
		})
	}
	return result
}

// AgentFilesWatcher mirrors AgentFilesWatcherService: watches the default agent working dir.
type AgentFilesWatcher struct {
	agentFiles *AgentFilesService
	opts       []trustedfs.WorkspaceWatcherOptions

	mu          sync.Mutex
	watcher     *trustedfs.WorkspaceWatcher
	subscribers map[int]func()
	nextSubID   int
}

// NewAgentFilesWatcher creates a lifecycle watcher for the default agent working directory.
func NewAgentFilesWatcher(agentFiles *AgentFilesService, opts ...trustedfs.WorkspaceWatcherOptions) *AgentFilesWatcher {
	return &AgentFilesWatcher{
		agentFiles:  agentFiles,
		opts:        opts,
		subscribers: make(map[int]func()),
	}
}

// Subscribe registers a callback invoked on coalesced agent-workspace changes.
func (w *AgentFilesWatcher) Subscribe(fn func()) func() {
	if fn == nil {
		return func() {}
	}
	w.mu.Lock()
	id := w.nextSubID
	w.nextSubID++
	w.subscribers[id] = fn
	w.mu.Unlock()
	return func() {
		w.mu.Lock()
		delete(w.subscribers, id)
		w.mu.Unlock()
	}
}

// Start begins watching the agent working directory if available and present on disk.
func (w *AgentFilesWatcher) Start() error {
	if w.agentFiles == nil {
		return nil
	}
	dir := w.agentFiles.GetAgentWorkingDir(DefaultConversationID)
	if dir == "" {
		return nil
	}
	if _, err := os.Stat(dir); err != nil {
		return nil
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	if w.watcher != nil {
		return nil
	}
	ww, err := trustedfs.NewWorkspaceWatcher(dir, w.emit, w.opts...)
	if err != nil {
		return err
	}
	w.watcher = ww
	return nil
}

// Close stops watching the agent working directory.
func (w *AgentFilesWatcher) Close() error {
	w.mu.Lock()
	ww := w.watcher
	w.watcher = nil
	w.mu.Unlock()
	if ww != nil {
		return ww.Close()
	}
	return nil
}

func (w *AgentFilesWatcher) emit() {
	w.mu.Lock()
	cbs := make([]func(), 0, len(w.subscribers))
	for _, cb := range w.subscribers {
		cbs = append(cbs, cb)
	}
	w.mu.Unlock()
	for _, cb := range cbs {
		cb()
	}
}
