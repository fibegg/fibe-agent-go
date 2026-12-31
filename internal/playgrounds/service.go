package playgrounds

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/logger"
	"github.com/fibegg/fibe-agent-go/internal/trustedfs"
	"github.com/google/uuid"
	"golang.org/x/sys/unix"
)

const (
	// MaxTraversalDepth bounds directory recursion to prevent pathological trees.
	MaxTraversalDepth = 50
	// MaxUploadBytes matches Fastify's 20 MiB multipart upload cap.
	MaxUploadBytes = 20 * 1024 * 1024
	// DefaultMaxTreeEntries bounds tree entries if a caller sets a custom truncation cap.
	defaultGitDiffMaxBuffer = 5 * 1024 * 1024
)

// GitStatus represents per-file git working-tree status badges in tree listings.
type GitStatus string

const (
	GitStatusModified  GitStatus = "modified"
	GitStatusUntracked GitStatus = "untracked"
	GitStatusDeleted   GitStatus = "deleted"
	GitStatusAdded     GitStatus = "added"
	GitStatusRenamed   GitStatus = "renamed"
)

// PlaygroundEntry models one node in GET /api/playgrounds.
type PlaygroundEntry struct {
	Name      string            `json:"name"`
	Path      string            `json:"path"`
	Type      string            `json:"type"` // "file" | "directory"
	Mtime     *float64          `json:"mtime,omitempty"`
	Children  []PlaygroundEntry `json:"children,omitempty"`
	GitStatus GitStatus         `json:"gitStatus,omitempty"`
}

// MarshalJSON ensures directory entries always include `"children": [...]` (even when empty),
// while file entries omit `"children"`, matching playgrounds.service.ts.
func (e PlaygroundEntry) MarshalJSON() ([]byte, error) {
	if e.Type == "directory" {
		children := e.Children
		if children == nil {
			children = []PlaygroundEntry{}
		}
		type dirEntry struct {
			Name     string            `json:"name"`
			Path     string            `json:"path"`
			Type     string            `json:"type"`
			Children []PlaygroundEntry `json:"children"`
		}
		return json.Marshal(dirEntry{
			Name:     e.Name,
			Path:     e.Path,
			Type:     e.Type,
			Children: children,
		})
	}
	type fileEntry struct {
		Name      string    `json:"name"`
		Path      string    `json:"path"`
		Type      string    `json:"type"`
		Mtime     *float64  `json:"mtime,omitempty"`
		GitStatus GitStatus `json:"gitStatus,omitempty"`
	}
	return json.Marshal(fileEntry{
		Name:      e.Name,
		Path:      e.Path,
		Type:      e.Type,
		Mtime:     e.Mtime,
		GitStatus: e.GitStatus,
	})
}

// PlaygroundStats models GET /api/playgrounds/stats.
type PlaygroundStats struct {
	FileCount  int  `json:"fileCount"`
	TotalLines int  `json:"totalLines"`
	HasGitRepo bool `json:"hasGitRepo"`
}

// FileContentEntry is returned by GetFolderFileContents.
type FileContentEntry struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// FileReadResult provides text/base64 content and metadata for a file read.
type FileReadResult struct {
	Path        string    `json:"path"`
	Content     string    `json:"content,omitempty"`
	Base64      string    `json:"base64,omitempty"`
	Binary      bool      `json:"binary"`
	Size        int64     `json:"size"`
	ModTime     time.Time `json:"modTime"`
	ContentType string    `json:"contentType"`
}

// RawFileResponse wraps a descriptor-walk-opened *os.File and response headers for zero-copy streaming.
type RawFileResponse struct {
	File               *os.File
	Size               int64
	ModTime            time.Time
	ContentType        string
	ContentDisposition string
	CacheControl       string
}

// Close closes the underlying file handle.
func (r *RawFileResponse) Close() error {
	if r == nil || r.File == nil {
		return nil
	}
	return r.File.Close()
}

// ChangedFile models one line of `git status --short`.
type ChangedFile struct {
	renamedFrom string
	Path        string `json:"path"`
	Index       string `json:"index"`
	Worktree    string `json:"worktree"`
}

// DiffCounts summarizes staged, unstaged, and untracked file counts.
type DiffCounts struct {
	Staged    int `json:"staged"`
	Unstaged  int `json:"unstaged"`
	Untracked int `json:"untracked"`
}

// NullableString marshals as JSON string or JSON null (when explicitly present on a struct via pointer).
type NullableString struct {
	Value *string
}

func (n NullableString) MarshalJSON() ([]byte, error) {
	if n.Value == nil {
		return []byte("null"), nil
	}
	return json.Marshal(*n.Value)
}

// PlaygroundDiffResult models GET /api/playgrounds/diff.
type PlaygroundDiffResult struct {
	Files           []ChangedFile         `json:"files"`
	Diff            string                `json:"diff"`
	HasDiff         bool                  `json:"hasDiff"`
	IsGitRepo       bool                  `json:"isGitRepo"`
	RepoRoot        string                `json:"repoRoot,omitempty"`
	FileCheckpoints *bool                 `json:"fileCheckpoints,omitempty"`
	Branch          string                `json:"branch,omitempty"`
	Upstream        *NullableString       `json:"upstream,omitempty"`
	Counts          *DiffCounts           `json:"counts,omitempty"`
	Repo            *LocalPlaygroundRepo  `json:"repo,omitempty"`
	Repos           []LocalPlaygroundRepo `json:"repos,omitempty"`
}

// GitOperationResult models POST /api/playgrounds/git-*.
type GitOperationResult struct {
	OK      bool   `json:"ok"`
	Message string `json:"message"`
	Stdout  string `json:"stdout,omitempty"`
	Stderr  string `json:"stderr,omitempty"`
	Branch  string `json:"branch,omitempty"`
}

// GitBranchesResult models local branch listings.
type GitBranchesResult struct {
	Current  string   `json:"current"`
	Branches []string `json:"branches"`
}

// TreeOptions allows optional caller overrides for hidden/ignored toggles and truncation caps.
type TreeOptions struct {
	IncludeHidden  *bool
	IncludeIgnored bool
	MaxEntries     int // 0 means unlimited (bounded by trustedfs.MaxListEntries per dir and MaxTraversalDepth)
}

var (
	extToMIME = map[string]string{
		"png":  "image/png",
		"jpg":  "image/jpeg",
		"jpeg": "image/jpeg",
		"gif":  "image/gif",
		"webp": "image/webp",
		"webm": "audio/webm",
		"ogg":  "audio/ogg",
		"m4a":  "audio/mp4",
		"glb":  "model/gltf-binary",
		"pdf":  "application/pdf",
		"zip":  "application/zip",
		"json": "application/json",
		"txt":  "text/plain",
		"csv":  "text/csv",
		"md":   "text/markdown",
		"html": "text/html",
		"rtf":  "application/rtf",
		"doc":  "application/msword",
		"docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
		"xls":  "application/vnd.ms-excel",
		"xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	}

	safeHeaderFilenameRe = regexp.MustCompile(`[^\w.-]`)
	safeBranchNameRe     = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)
	safeRemoteNameRe     = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
)

// ContentTypeFromFilename returns the MIME type matching uploads-handler.ts.
func ContentTypeFromFilename(filename string) string {
	lower := strings.ToLower(filename)
	idx := strings.LastIndexByte(lower, '.')
	if idx < 0 || idx == len(lower)-1 {
		return "application/octet-stream"
	}
	ext := lower[idx+1:]
	if ct, ok := extToMIME[ext]; ok {
		return ct
	}
	return "application/octet-stream"
}

// SafeHeaderFilename sanitizes a filename for Content-Disposition matching `/[^\w.-]/g -> "_"`.
func SafeHeaderFilename(filename string) string {
	return safeHeaderFilenameRe.ReplaceAllString(filename, "_")
}

// ContentDispositionInline builds `inline; filename="<safe>"` matching playgrounds.controller.ts.
func ContentDispositionInline(relPath string) string {
	name := relPath
	if idx := strings.LastIndexByte(relPath, '/'); idx >= 0 {
		name = relPath[idx+1:]
	}
	if name == "" {
		name = "file"
	}
	return fmt.Sprintf(`inline; filename="%s"`, SafeHeaderFilename(name))
}

// PlaygroundsService provides workspace tree, stats, URLs, repos, file CRUD/streaming,
// and git operations for the configured playgrounds directory.
type PlaygroundsService struct {
	config  ConfigProvider
	browser *PlaygroundBrowserService
	cli     *LocalPlaygroundsRunner
	cmd     CommandRunner
	guard   MutationGuard
	log     *logger.Logger

	inflight *coalescer

	// getReposOverride allows unit tests to stub GetRepos without mocking CLI commands.
	getReposOverride func(ctx context.Context, timeout time.Duration) ([]LocalPlaygroundRepo, error)
}

// NewPlaygroundsService constructs a PlaygroundsService with optional browser, CLI runner, and command runner.
func NewPlaygroundsService(
	config ConfigProvider,
	browser *PlaygroundBrowserService,
	cli *LocalPlaygroundsRunner,
	cmd CommandRunner,
) *PlaygroundsService {
	if cmd == nil {
		cmd = ExecCommandRunner{}
	}
	if cli == nil {
		cli = NewLocalPlaygroundsRunner(config, cmd)
	}
	if browser == nil {
		browser = NewPlaygroundBrowserService(config, cli)
	}
	return &PlaygroundsService{
		config:   config,
		browser:  browser,
		cli:      cli,
		cmd:      cmd,
		log:      logger.New("PlaygroundsService"),
		inflight: newCoalescer(),
	}
}

// SetMutationGuard installs an optional checkpoint MutationGuard for mutating operations.
func (s *PlaygroundsService) SetMutationGuard(guard MutationGuard) {
	s.guard = guard
	if s.browser != nil {
		s.browser.SetMutationGuard(guard)
	}
}

// Browser returns the associated PlaygroundBrowserService.
func (s *PlaygroundsService) Browser() *PlaygroundBrowserService {
	return s.browser
}

// mutationTimeLimit bounds a write that no longer follows its request.
const mutationTimeLimit = 10 * time.Minute

func (s *PlaygroundsService) mutate(ctx context.Context, fn func(context.Context) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// A write that has started finishes even if the browser that asked for it leaves.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), mutationTimeLimit)
	defer cancel()
	if s.guard != nil {
		return s.guard.Mutation(ctx, fn)
	}
	return fn(ctx)
}

// A shared read may outlive its first caller. Scope it to the directory and
// current link so a later caller cannot inherit the previous Repository list.
// Directory changes cover relinking the top-level mounts without a marker.
// The marker may also change in place without changing the directory.
func (s *PlaygroundsService) readKey(ctx context.Context, kind string) string {
	dir := s.config.GetPlaygroundsDir()
	if strings.TrimSpace(dir) == "" {
		return kind
	}
	var root unix.Stat_t
	if err := unix.Stat(dir, &root); err != nil {
		return kind + ":" + uuid.NewString()
	}
	key := fmt.Sprintf("%s:%s:%d:%d:%v", kind, dir, root.Dev, root.Ino, root.Ctim)
	file, err := trustedfs.OpenTrustedFile(ctx, trustedfs.Scope{Root: dir}, ".current_playground.json")
	if trustedfs.IsNotFound(err) {
		return key
	}
	if err == nil {
		defer file.Close()
		const limit = 64 << 10
		data, err := io.ReadAll(io.LimitReader(file.File, limit+1))
		if err == nil && len(data) <= limit {
			return fmt.Sprintf("%s:%x", key, sha256.Sum256(data))
		}
	}
	// A missing identity only disables sharing. It must not reject a read.
	return kind + ":" + uuid.NewString()
}

// GetTree returns the full directory tree of playgroundsDir with git statuses.
// Concurrent identical calls share one in-flight execution.
func (s *PlaygroundsService) GetTree(ctx context.Context) ([]PlaygroundEntry, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	return coalesceDo(ctx, s.inflight, s.readKey(ctx, "tree"), func(runCtx context.Context) ([]PlaygroundEntry, error) {
		return s.buildTree(runCtx, TreeOptions{})
	})
}

// GetTreeWithOptions returns the directory tree with optional hidden/ignored toggles and entry cap.
func (s *PlaygroundsService) GetTreeWithOptions(ctx context.Context, opts TreeOptions) ([]PlaygroundEntry, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	return s.buildTree(ctx, opts)
}

func (s *PlaygroundsService) buildTree(ctx context.Context, opts TreeOptions) ([]PlaygroundEntry, error) {
	dir := s.config.GetPlaygroundsDir()
	if strings.TrimSpace(dir) == "" {
		return []PlaygroundEntry{}, nil
	}
	scope := s.FileScope(ctx)
	readFn := trustedReadStringFunc(ctx, scope)
	settings := trustedfs.LoadWorkspaceSettings(scope.Root, readFn)
	if opts.IncludeHidden != nil {
		settings.ShowHidden = *opts.IncludeHidden
	}
	ig := trustedfs.EmptyGitignoreFilter
	statuses := s.getGitStatuses(ctx, dir)
	var remaining *int
	if opts.MaxEntries > 0 {
		rem := opts.MaxEntries
		remaining = &rem
	}
	return s.readDir(ctx, dir, "", ig, statuses, settings, scope, opts.IncludeIgnored, remaining, 0, nil), nil
}

// GetStats counts files and non-binary lines in playgroundsDir and reports whether a git repo is linked.
// Concurrent identical calls share one in-flight execution.
func (s *PlaygroundsService) GetStats(ctx context.Context) (PlaygroundStats, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	return coalesceDo(ctx, s.inflight, s.readKey(ctx, "stats"), func(runCtx context.Context) (PlaygroundStats, error) {
		return s.buildStats(runCtx), nil
	})
}

func (s *PlaygroundsService) buildStats(ctx context.Context) PlaygroundStats {
	dir := s.config.GetPlaygroundsDir()
	if strings.TrimSpace(dir) == "" {
		return PlaygroundStats{}
	}
	scope := s.FileScope(ctx)
	readFn := trustedReadStringFunc(ctx, scope)
	settings := trustedfs.LoadWorkspaceSettings(dir, readFn)
	ig := trustedfs.EmptyGitignoreFilter

	var (
		fileCount  int
		totalLines int
		hasGitRepo bool
		wg         sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		fileCount, totalLines = s.countStats(ctx, dir, ig, settings, scope, 0, nil)
	}()
	go func() {
		defer wg.Done()
		repos, err := s.GetRepos(ctx)
		if err == nil && len(repos) > 0 {
			hasGitRepo = true
		}
	}()
	wg.Wait()

	return PlaygroundStats{
		FileCount:  fileCount,
		TotalLines: totalLines,
		HasGitRepo: hasGitRepo,
	}
}

// GetRepos returns linked repositories from `fibe local playgrounds info --view repos`.
func (s *PlaygroundsService) GetRepos(ctx context.Context, timeout ...time.Duration) ([]LocalPlaygroundRepo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var t time.Duration
	if len(timeout) > 0 {
		t = timeout[0]
	}
	if s.getReposOverride != nil {
		return s.getReposOverride(ctx, t)
	}
	// The CLI reads the current link for --view repos. A new Agent has no link
	// until the user chooses a Playground. Leave invalid or unreadable links to the CLI.
	linkDir := s.config.GetPlaygroundsDir()
	if _, err := os.Lstat(filepath.Join(linkDir, ".current_playground.json")); errors.Is(err, os.ErrNotExist) {
		return []LocalPlaygroundRepo{}, nil
	}
	stdout, err := s.cli.Run(ctx, []string{
		"info",
		"--view",
		"repos",
		"--link-dir",
		linkDir,
	}, t)
	if err != nil {
		if IsLocalPlaygroundsUnavailableError(err) {
			return []LocalPlaygroundRepo{}, nil
		}
		return nil, err
	}
	var parsed []LocalPlaygroundRepo
	if err := json.Unmarshal([]byte(stdout), &parsed); err != nil {
		return nil, err
	}
	repos := make([]LocalPlaygroundRepo, 0, len(parsed))
	for _, repo := range parsed {
		if repo.RepoRoot != "" {
			repos = append(repos, repo)
		}
	}
	return repos, nil
}

// GetURLs resolves preview service URLs for an explicit playground, the current linked playground,
// or the sole local playground when exactly one exists. Errors are logged and return [].
func (s *PlaygroundsService) GetURLs(ctx context.Context, playground string) []string {
	if ctx == nil {
		ctx = context.Background()
	}
	urls, err := s.fetchURLs(ctx, playground)
	if err != nil {
		firstLine := strings.SplitN(err.Error(), "\n", 2)[0]
		if IsLocalPlaygroundsUnavailableError(err) {
			s.log.Debug("getUrls: playgrounds CLI unavailable: " + firstLine)
		} else {
			s.log.Warn("getUrls: unexpected error: " + firstLine)
		}
		return []string{}
	}
	return urls
}

func (s *PlaygroundsService) fetchURLs(ctx context.Context, playground string) ([]string, error) {
	selected := strings.TrimSpace(playground)
	if selected != "" {
		stdout, err := s.cli.Run(ctx, []string{"info", "--view", "urls", "--playground", selected}, 0)
		if err != nil {
			return nil, err
		}
		return parseLocalPlaygroundURLs(stdout)
	}

	if s.browser != nil {
		if currentLink, ok := s.browser.GetCurrentLink(ctx); ok && currentLink != "" {
			stdout, err := s.cli.Run(ctx, []string{"info", "--view", "urls", "--playground", currentLink}, 0)
			if err != nil {
				return nil, err
			}
			return parseLocalPlaygroundURLs(stdout)
		}
	}

	listStdout, err := s.cli.Run(ctx, []string{"info", "--view", "names"}, 0)
	if err != nil {
		return nil, err
	}
	var names []LocalPlaygroundName
	if err := json.Unmarshal([]byte(listStdout), &names); err != nil {
		return nil, err
	}
	var ids []string
	for _, pg := range names {
		key := pg.ID
		if key == "" {
			key = pg.Name
		}
		if key != "" {
			ids = append(ids, key)
		}
	}
	if len(ids) != 1 {
		return []string{}, nil
	}

	stdout, err := s.cli.Run(ctx, []string{"info", "--view", "urls", "--playground", ids[0]}, 0)
	if err != nil {
		return nil, err
	}
	return parseLocalPlaygroundURLs(stdout)
}

func parseLocalPlaygroundURLs(stdout string) ([]string, error) {
	var entries []LocalPlaygroundURL
	if err := json.Unmarshal([]byte(stdout), &entries); err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(entries))
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.Service == "" || entry.URL == "" {
			continue
		}
		formatted := entry.Service + "|" + entry.URL
		if seen[formatted] {
			continue
		}
		seen[formatted] = true
		out = append(out, formatted)
	}
	return out, nil
}

// FileScope constructs the trustedfs.Scope rooted at playgroundsDir, with `.fibe/settings.json`
// exclusions and CLI-selected repository roots as the only external trustedRoots.
func (s *PlaygroundsService) FileScope(ctx context.Context) trustedfs.Scope {
	root := s.config.GetPlaygroundsDir()
	settings := trustedfs.LoadWorkspaceSettingsTrusted(ctx, root)
	repos, err := s.GetRepos(ctx)
	if err != nil {
		repos = nil
	}
	trustedRoots := make([]string, 0, len(repos))
	for _, repo := range repos {
		if repo.RepoRoot != "" {
			trustedRoots = append(trustedRoots, repo.RepoRoot)
		}
	}
	return trustedfs.Scope{
		Root:         root,
		TrustedRoots: trustedRoots,
		IgnoredNames: settings.IgnoredNamesSlice(),
	}
}

// GetFileBuffer reads raw file bytes through trustedfs descriptor walk.
func (s *PlaygroundsService) GetFileBuffer(ctx context.Context, relPath string) ([]byte, error) {
	return trustedfs.ReadTrustedFile(ctx, s.FileScope(ctx), relPath)
}

// GetFileContent reads a UTF-8 file string through trustedfs descriptor walk.
func (s *PlaygroundsService) GetFileContent(ctx context.Context, relPath string) (string, error) {
	buf, err := s.GetFileBuffer(ctx, relPath)
	if err != nil {
		return "", err
	}
	return string(buf), nil
}

// ReadFile returns text or base64 content alongside binary detection and metadata.
func (s *PlaygroundsService) ReadFile(ctx context.Context, relPath string) (FileReadResult, error) {
	opened, err := trustedfs.OpenTrustedFile(ctx, s.FileScope(ctx), relPath)
	if err != nil {
		return FileReadResult{}, err
	}
	defer opened.Close()

	data, err := io.ReadAll(io.LimitReader(opened.File, trustedfs.MaxFileBytes+1))
	if err != nil {
		return FileReadResult{}, err
	}
	if len(data) > trustedfs.MaxFileBytes {
		return FileReadResult{}, NewPayloadTooLargeError("File operation exceeds the size limit")
	}

	isBin := trustedfs.IsBinary(data)
	res := FileReadResult{
		Path:        relPath,
		Binary:      isBin,
		Size:        int64(len(data)),
		ModTime:     opened.ModTime,
		ContentType: ContentTypeFromFilename(relPath),
	}
	if isBin {
		res.Base64 = base64.StdEncoding.EncodeToString(data)
	} else {
		res.Content = string(data)
	}
	return res, nil
}

// OpenRawFile opens a regular file via O_NOFOLLOW descriptor walk and returns the live *os.File
// and HTTP headers ready for zero-copy http.ServeContent (never reopening metadata paths).
func (s *PlaygroundsService) OpenRawFile(ctx context.Context, relPath string) (*RawFileResponse, error) {
	opened, err := trustedfs.OpenTrustedFile(ctx, s.FileScope(ctx), relPath)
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
func (s *PlaygroundsService) GetFilePath(ctx context.Context, relPath string) (string, error) {
	return trustedfs.InspectTrustedFile(ctx, s.FileScope(ctx), relPath)
}

// SaveFileContent writes UTF-8 content to relPath inside the mutation guard.
// openedVersion, when given, refuses the save if the file changed since.
func (s *PlaygroundsService) SaveFileContent(ctx context.Context, relPath, content string, openedVersion ...string) error {
	return s.mutate(ctx, func(mctx context.Context) error {
		return writeIfUnchanged(mctx, s.FileScope(mctx), relPath, content, openedVersion)
	})
}

// UploadFile writes buffer bytes to relDir/sanitized(filename) inside the mutation guard.
func (s *PlaygroundsService) UploadFile(ctx context.Context, relDir, filename string, content []byte) (string, error) {
	return s.UploadFileStream(ctx, relDir, filename, bytes.NewReader(content), trustedfs.MaxFileBytes)
}

// UploadFileStream streams r directly to disk under relDir/sanitized(filename) up to maxBytes.
func (s *PlaygroundsService) UploadFileStream(ctx context.Context, relDir, filename string, r io.Reader, maxBytes int64) (string, error) {
	var savedPath string
	err := s.mutate(ctx, func(mctx context.Context) error {
		p, uerr := trustedfs.UploadTrustedFile(mctx, s.FileScope(mctx), relDir, filename, r, maxBytes)
		if uerr != nil {
			return uerr
		}
		savedPath = p
		return nil
	})
	return savedPath, err
}

// GetFolderFileContents returns all non-ignored, non-generated, non-hidden file contents under relPath.
func (s *PlaygroundsService) GetFolderFileContents(ctx context.Context, relPath string) ([]FileContentEntry, error) {
	scope := s.FileScope(ctx)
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

// trackedDiff compares the worktree to HEAD, including staged changes.
// An unborn branch needs an empty base. Ask Git for the empty tree ID in the
// repository's object format without writing a tree or changing the index.
func (s *PlaygroundsService) trackedDiff(ctx context.Context, repoDir string, files ...string) string {
	opts := CommandOptions{Dir: repoDir, MaxBuffer: defaultGitDiffMaxBuffer}
	diff := func(base string) (CommandResult, error) {
		args := append([]string{"diff", base, "--"}, files...)
		return s.cmd.Run(ctx, "git", args, opts)
	}
	if res, err := diff("HEAD"); err == nil {
		return res.Stdout
	}
	if _, err := s.cmd.Run(ctx, "git", []string{"rev-parse", "--verify", "--quiet", "HEAD"}, opts); err == nil || ctx.Err() != nil {
		return ""
	}
	empty, err := s.cmd.Run(ctx, "git", []string{"hash-object", "-t", "tree", "--stdin"}, opts)
	if err != nil {
		return ""
	}
	if res, err := diff(strings.TrimSpace(empty.Stdout)); err == nil {
		return res.Stdout
	}
	return ""
}

// GetDiff returns full repository status, unified diff (including untracked files), branch, upstream, and counts.
func (s *PlaygroundsService) GetDiff(ctx context.Context, repo string) (PlaygroundDiffResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	empty := PlaygroundDiffResult{
		Files:     []ChangedFile{},
		Diff:      "",
		HasDiff:   false,
		IsGitRepo: false,
	}
	if strings.TrimSpace(s.config.GetPlaygroundsDir()) == "" {
		return empty, nil
	}

	resolvedRepo, repos, err := s.resolveRepo(ctx, repo)
	if err != nil {
		return empty, err
	}
	if resolvedRepo == nil {
		return empty, nil
	}
	repoDir := resolvedRepo.RepoRoot

	var (
		statusOut   string
		diffOut     string
		branchOut   string
		upstreamOut string
		wg          sync.WaitGroup
	)
	wg.Add(4)
	go func() {
		defer wg.Done()
		if res, rerr := s.cmd.Run(ctx, "git", []string{"status", "--porcelain", "-uall", "-z"}, CommandOptions{Dir: repoDir}); rerr == nil {
			statusOut = res.Stdout
		}
	}()
	go func() {
		defer wg.Done()
		diffOut = s.trackedDiff(ctx, repoDir)
	}()
	go func() {
		defer wg.Done()
		if res, rerr := s.cmd.Run(ctx, "git", []string{"branch", "--show-current"}, CommandOptions{Dir: repoDir}); rerr == nil {
			branchOut = res.Stdout
		}
	}()
	go func() {
		defer wg.Done()
		if res, rerr := s.cmd.Run(ctx, "git", []string{"rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}"}, CommandOptions{Dir: repoDir}); rerr == nil {
			upstreamOut = res.Stdout
		}
	}()
	wg.Wait()

	files := parseGitStatus(statusOut)
	untracked, err := s.untrackedDiff(ctx, repoDir, files)
	if err != nil {
		return empty, err
	}
	diff := joinNonEmpty("\n", diffOut, untracked)

	counts := &DiffCounts{}
	for _, f := range files {
		if f.Index != "" && f.Index != " " && f.Index != "?" {
			counts.Staged++
		}
		if f.Worktree != "" && f.Worktree != " " {
			counts.Unstaged++
		}
		if f.Index == "?" || f.Worktree == "?" {
			counts.Untracked++
		}
	}

	branch := strings.TrimSpace(branchOut)
	if branch == "" {
		branch = "HEAD"
	}
	var upstreamPtr *string
	if u := strings.TrimSpace(upstreamOut); u != "" {
		upstreamPtr = &u
	}
	fc := true
	repoCopy := *resolvedRepo
	return PlaygroundDiffResult{
		Files:           files,
		Diff:            diff,
		HasDiff:         len(files) > 0 || len(diff) > 0,
		IsGitRepo:       true,
		RepoRoot:        repoDir,
		FileCheckpoints: &fc,
		Branch:          branch,
		Upstream:        &NullableString{Value: upstreamPtr},
		Counts:          counts,
		Repo:            &repoCopy,
		Repos:           repos,
	}, nil
}

// GetGitFileDiff returns status and unified diff for a single file (or full repo diff when file is empty).
func (s *PlaygroundsService) GetGitFileDiff(ctx context.Context, file, repo string) (PlaygroundDiffResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if file == "" {
		return s.GetDiff(ctx, repo)
	}
	empty := PlaygroundDiffResult{
		Files:     []ChangedFile{},
		Diff:      "",
		HasDiff:   false,
		IsGitRepo: false,
	}
	resolvedRepo, repos, err := s.resolveRepo(ctx, repo)
	if err != nil {
		return empty, err
	}
	if resolvedRepo == nil {
		return empty, nil
	}
	repoDir := resolvedRepo.RepoRoot
	safePath, err := requireSafeGitPath(file)
	if err != nil {
		return empty, err
	}

	var (
		statusOut string
		diffOut   string
		wg        sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		if res, rerr := s.cmd.Run(ctx, "git", []string{"status", "--porcelain", "-uall", "-z", "--", safePath}, CommandOptions{Dir: repoDir}); rerr == nil {
			statusOut = res.Stdout
		}
	}()
	go func() {
		defer wg.Done()
		diffOut = s.trackedDiff(ctx, repoDir, safePath)
	}()
	wg.Wait()

	files := parseGitStatus(statusOut)
	untracked, err := s.untrackedDiff(ctx, repoDir, files)
	if err != nil {
		return empty, err
	}
	diff := joinNonEmpty("\n", diffOut, untracked)
	repoCopy := *resolvedRepo
	return PlaygroundDiffResult{
		Files:     files,
		Diff:      diff,
		HasDiff:   len(files) > 0 || len(diff) > 0,
		IsGitRepo: true,
		RepoRoot:  repoDir,
		Repo:      &repoCopy,
		Repos:     repos,
	}, nil
}

// StageGitFiles stages the specified files in the selected repository.
func (s *PlaygroundsService) StageGitFiles(ctx context.Context, files []string, confirm bool, repo string) (GitOperationResult, error) {
	var out GitOperationResult
	err := s.mutate(ctx, func(mctx context.Context) error {
		if !confirm {
			return errors.New("stage requires confirm=true")
		}
		if len(files) == 0 {
			return errors.New("stage requires at least one file")
		}
		repoDir, err := s.RequireRepoDir(mctx, repo)
		if err != nil {
			return err
		}
		safeFiles := make([]string, 0, len(files))
		for _, f := range files {
			sf, err := requireSafeGitPath(f)
			if err != nil {
				return err
			}
			safeFiles = append(safeFiles, sf)
		}
		args := append([]string{"--literal-pathspecs", "add", "--"}, safeFiles...)
		res, err := s.cmd.Run(mctx, "git", args, CommandOptions{Dir: repoDir})
		if err != nil {
			return err
		}
		out = GitOperationResult{
			OK:      true,
			Message: fmt.Sprintf("Staged %d file(s)", len(safeFiles)),
			Stdout:  res.Stdout,
			Stderr:  res.Stderr,
		}
		return nil
	})
	return out, err
}

// GitStage is an alias for StageGitFiles.
func (s *PlaygroundsService) GitStage(ctx context.Context, files []string, confirm bool, repo string) (GitOperationResult, error) {
	return s.StageGitFiles(ctx, files, confirm, repo)
}

// UnstageGitFiles removes the specified files from the git staging area (handling both normal and unborn HEAD).
func (s *PlaygroundsService) UnstageGitFiles(ctx context.Context, files []string, confirm bool, repo string) (GitOperationResult, error) {
	var out GitOperationResult
	err := s.mutate(ctx, func(mctx context.Context) error {
		if !confirm {
			return errors.New("unstage requires confirm=true")
		}
		if len(files) == 0 {
			return errors.New("unstage requires at least one file")
		}
		repoDir, err := s.RequireRepoDir(mctx, repo)
		if err != nil {
			return err
		}
		safeFiles := make([]string, 0, len(files))
		for _, f := range files {
			sf, err := requireSafeGitPath(f)
			if err != nil {
				return err
			}
			safeFiles = append(safeFiles, sf)
		}
		// Path-limited reset defaults to HEAD (or Git's empty tree before
		// the initial commit). Never retry a failed reset by deleting entries.
		args := append([]string{"--literal-pathspecs", "reset", "--"}, safeFiles...)
		res, err := s.cmd.Run(mctx, "git", args, CommandOptions{Dir: repoDir})
		if err != nil {
			return err
		}
		out = GitOperationResult{
			OK:      true,
			Message: fmt.Sprintf("Unstaged %d file(s)", len(safeFiles)),
			Stdout:  res.Stdout,
			Stderr:  res.Stderr,
		}
		return nil
	})
	return out, err
}

// GitUnstage is an alias for UnstageGitFiles.
func (s *PlaygroundsService) GitUnstage(ctx context.Context, files []string, confirm bool, repo string) (GitOperationResult, error) {
	return s.UnstageGitFiles(ctx, files, confirm, repo)
}

// CommitGit commits staged files with the given message.
func (s *PlaygroundsService) CommitGit(ctx context.Context, message string, confirm bool, repo string) (GitOperationResult, error) {
	return s.commitGit(ctx, message, confirm, repo, nil)
}

// Without files the API commits the index. The interactive Diff panel names
// its exact selection, leaving other staged changes in the index.
func (s *PlaygroundsService) commitGit(ctx context.Context, message string, confirm bool, repo string, files []string) (GitOperationResult, error) {
	var out GitOperationResult
	err := s.mutate(ctx, func(mctx context.Context) error {
		if !confirm {
			return errors.New("commit requires confirm=true")
		}
		trimmed := strings.TrimSpace(message)
		if trimmed == "" {
			return errors.New("commit requires a non-empty message")
		}
		repoDir, err := s.RequireRepoDir(mctx, repo)
		if err != nil {
			return err
		}
		statusRes, err := s.cmd.Run(mctx, "git", []string{"status", "--porcelain", "-unormal", "-z"}, CommandOptions{Dir: repoDir})
		if err != nil {
			return err
		}
		staged := make(map[string]ChangedFile)
		for _, f := range parseGitStatus(statusRes.Stdout) {
			if f.Index != "" && f.Index != " " && f.Index != "?" {
				staged[f.Path] = f
			}
		}
		stagedCount := len(staged)
		args := []string{"commit", "-m", trimmed}
		if files != nil {
			selected, err := selectedGitPaths(staged, files)
			if err != nil {
				return err
			}
			stagedCount = len(selected)
			args = []string{"--literal-pathspecs", "commit", "-m", trimmed, "--only", "--"}
			for _, f := range selected {
				args = append(args, f.Path)
				if f.renamedFrom != "" {
					args = append(args, f.renamedFrom)
				}
			}
		}
		if stagedCount == 0 {
			return errors.New("commit requires staged files")
		}
		res, err := s.cmd.Run(mctx, "git", args, CommandOptions{
			Dir:       repoDir,
			MaxBuffer: 1024 * 1024,
		})
		if err != nil {
			return err
		}
		out = GitOperationResult{
			OK:      true,
			Message: fmt.Sprintf("Committed %d file(s)", stagedCount),
			Stdout:  res.Stdout,
			Stderr:  res.Stderr,
		}
		return nil
	})
	return out, err
}

func selectedGitPaths(staged map[string]ChangedFile, paths []string) ([]ChangedFile, error) {
	selected := make([]ChangedFile, 0, len(paths))
	for _, file := range paths {
		safe, err := requireSafeGitPath(file)
		if err != nil {
			return nil, err
		}
		if safe != file {
			return nil, errors.New("invalid git selection")
		}
		start := len(selected)
		if f, ok := staged[file]; ok {
			selected = append(selected, f)
		} else if strings.HasSuffix(file, "/") {
			// Status groups untracked directories until their files are staged.
			for name, f := range staged {
				if strings.HasPrefix(name, file) {
					selected = append(selected, f)
				}
			}
		}
		if len(selected) == start {
			return nil, errors.New("selected file is no longer staged")
		}
		// --only uses working-tree contents. Reject changes made since stage.
		for _, f := range selected[start:] {
			if f.Worktree != " " {
				return nil, errors.New("selected file changed after staging")
			}
		}
	}
	return selected, nil
}

// GitCommit is an alias for CommitGit.
func (s *PlaygroundsService) GitCommit(ctx context.Context, message string, confirm bool, repo string) (GitOperationResult, error) {
	return s.CommitGit(ctx, message, confirm, repo)
}

// BranchGit creates and switches to `create` when non-empty, otherwise returns the current branch.
func (s *PlaygroundsService) BranchGit(ctx context.Context, create, repo string) (GitOperationResult, error) {
	var out GitOperationResult
	err := s.mutate(ctx, func(mctx context.Context) error {
		repoDir, err := s.RequireRepoDir(mctx, repo)
		if err != nil {
			return err
		}
		if strings.TrimSpace(create) != "" {
			branch, err := requireSafeBranchName(create)
			if err != nil {
				return err
			}
			res, err := s.cmd.Run(mctx, "git", []string{"switch", "-c", branch}, CommandOptions{Dir: repoDir})
			if err != nil {
				return err
			}
			out = GitOperationResult{
				OK:      true,
				Message: "Created and switched to " + branch,
				Branch:  branch,
				Stdout:  res.Stdout,
				Stderr:  res.Stderr,
			}
			return nil
		}
		res, branch, err := s.currentBranch(mctx, repoDir)
		if err != nil {
			return err
		}
		out = GitOperationResult{
			OK:      true,
			Message: branch,
			Branch:  branch,
			Stdout:  res.Stdout,
			Stderr:  res.Stderr,
		}
		return nil
	})
	return out, err
}

// GitCreateBranch creates and switches to a new branch.
func (s *PlaygroundsService) GitCreateBranch(ctx context.Context, branch, repo string) (GitOperationResult, error) {
	if strings.TrimSpace(branch) == "" {
		return GitOperationResult{}, errors.New("branch name is required")
	}
	return s.BranchGit(ctx, branch, repo)
}

// GitBranches lists local branches and the active branch name.
func (s *PlaygroundsService) GitBranches(ctx context.Context, repo string) (GitBranchesResult, error) {
	repoDir, err := s.RequireRepoDir(ctx, repo)
	if err != nil {
		return GitBranchesResult{}, err
	}
	_, current, err := s.currentBranch(ctx, repoDir)
	if err != nil {
		return GitBranchesResult{}, err
	}
	res, err := s.cmd.Run(ctx, "git", []string{"branch", "--format=%(refname:short)"}, CommandOptions{Dir: repoDir})
	if err != nil {
		return GitBranchesResult{}, err
	}
	branches := make([]string, 0)
	for _, line := range strings.Split(res.Stdout, "\n") {
		if b := strings.TrimSpace(line); b != "" {
			branches = append(branches, b)
		}
	}
	return GitBranchesResult{
		Current:  current,
		Branches: branches,
	}, nil
}

// GitCheckout switches to an existing branch.
func (s *PlaygroundsService) GitCheckout(ctx context.Context, branch, repo string) (GitOperationResult, error) {
	var out GitOperationResult
	err := s.mutate(ctx, func(mctx context.Context) error {
		safeBranch, err := requireSafeBranchName(branch)
		if err != nil {
			return err
		}
		repoDir, err := s.RequireRepoDir(mctx, repo)
		if err != nil {
			return err
		}
		res, err := s.cmd.Run(mctx, "git", []string{"switch", safeBranch}, CommandOptions{Dir: repoDir})
		if err != nil {
			return err
		}
		out = GitOperationResult{
			OK:      true,
			Message: "Switched to " + safeBranch,
			Branch:  safeBranch,
			Stdout:  res.Stdout,
			Stderr:  res.Stderr,
		}
		return nil
	})
	return out, err
}

func (s *PlaygroundsService) currentBranch(ctx context.Context, repoDir string) (CommandResult, string, error) {
	res, err := s.cmd.Run(ctx, "git", []string{"branch", "--show-current"}, CommandOptions{Dir: repoDir})
	if err != nil {
		return res, "", err
	}
	branch := strings.TrimSpace(res.Stdout)
	if branch == "" {
		branch = "HEAD"
	}
	return res, branch, nil
}

// PushGit pushes the specified (or current) branch to the remote with `-u`.
func (s *PlaygroundsService) PushGit(ctx context.Context, confirm bool, remote, branch, repo string) (GitOperationResult, error) {
	var out GitOperationResult
	err := s.mutate(ctx, func(mctx context.Context) error {
		if !confirm {
			return errors.New("push requires confirm=true")
		}
		repoDir, err := s.RequireRepoDir(mctx, repo)
		if err != nil {
			return err
		}
		if strings.TrimSpace(remote) == "" {
			remote = "origin"
		}
		safeRemote, err := requireSafeRemoteName(remote)
		if err != nil {
			return err
		}
		targetBranch := strings.TrimSpace(branch)
		if targetBranch == "" {
			_, cur, err := s.currentBranch(mctx, repoDir)
			if err != nil {
				return err
			}
			targetBranch = cur
		}
		safeBranch, err := requireSafeBranchName(targetBranch)
		if err != nil {
			return err
		}
		res, err := s.cmd.Run(mctx, "git", []string{"push", "-u", safeRemote, safeBranch}, CommandOptions{
			Dir:       repoDir,
			MaxBuffer: 2 * 1024 * 1024,
		})
		if err != nil {
			return err
		}
		out = GitOperationResult{
			OK:      true,
			Message: fmt.Sprintf("Pushed %s/%s", safeRemote, safeBranch),
			Branch:  safeBranch,
			Stdout:  res.Stdout,
			Stderr:  res.Stderr,
		}
		return nil
	})
	return out, err
}

// GitPush is an alias for PushGit.
func (s *PlaygroundsService) GitPush(ctx context.Context, confirm bool, remote, branch, repo string) (GitOperationResult, error) {
	return s.PushGit(ctx, confirm, remote, branch, repo)
}

// CreateDraftPRWithGh runs `gh pr create --draft --fill` in the selected repo.
func (s *PlaygroundsService) CreateDraftPRWithGh(ctx context.Context, confirm bool, title, body, repo string) (GitOperationResult, error) {
	var out GitOperationResult
	err := s.mutate(ctx, func(mctx context.Context) error {
		if !confirm {
			return errors.New("PR handoff requires confirm=true")
		}
		repoDir, err := s.RequireRepoDir(mctx, repo)
		if err != nil {
			return err
		}
		args := []string{"pr", "create", "--draft", "--fill"}
		if t := strings.TrimSpace(title); t != "" {
			args = append(args, "--title", t)
		}
		if b := strings.TrimSpace(body); b != "" {
			args = append(args, "--body", b)
		}
		res, err := s.cmd.Run(mctx, "gh", args, CommandOptions{
			Dir:       repoDir,
			MaxBuffer: 2 * 1024 * 1024,
		})
		if err != nil {
			return err
		}
		out = GitOperationResult{
			OK:      true,
			Message: "Draft PR created",
			Stdout:  res.Stdout,
			Stderr:  res.Stderr,
		}
		return nil
	})
	return out, err
}

// GitCreatePR is an alias for CreateDraftPRWithGh.
func (s *PlaygroundsService) GitCreatePR(ctx context.Context, confirm bool, title, body, repo string) (GitOperationResult, error) {
	return s.CreateDraftPRWithGh(ctx, confirm, title, body, repo)
}

// RequireRepoDir resolves selector to a single linked repository root or returns an error.
func (s *PlaygroundsService) RequireRepoDir(ctx context.Context, selector string) (string, error) {
	repo, _, err := s.resolveRepo(ctx, selector)
	if err != nil {
		return "", err
	}
	if repo == nil {
		return "", errors.New("No git repository found in current playground state")
	}
	return repo.RepoRoot, nil
}

func (s *PlaygroundsService) resolveRepo(ctx context.Context, selector string) (*LocalPlaygroundRepo, []LocalPlaygroundRepo, error) {
	repos, err := s.GetRepos(ctx)
	if err != nil {
		return nil, nil, err
	}
	if len(repos) == 0 {
		return nil, nil, nil
	}
	trimmed := strings.TrimSpace(selector)
	if trimmed == "" {
		if len(repos) == 1 {
			return &repos[0], repos, nil
		}
		return nil, nil, errors.New("Multiple repositories are linked; pass repo as service, repository, id, link path, or repo root")
	}
	var matches []LocalPlaygroundRepo
	for _, r := range repos {
		if repoMatches(r, trimmed) {
			matches = append(matches, r)
		}
	}
	if len(matches) == 1 {
		return &matches[0], repos, nil
	}
	if len(matches) > 1 {
		return nil, nil, fmt.Errorf("Repository selector %q is ambiguous", trimmed)
	}
	return nil, nil, fmt.Errorf("Repository selector %q did not match any linked repository", trimmed)
}

func repoMatches(repo LocalPlaygroundRepo, selector string) bool {
	normalized := strings.TrimSpace(selector)
	candidates := []string{
		repo.ID,
		repo.Service,
		repo.Repository,
		repo.Branch,
		repo.LinkPath,
		repo.Target,
		repo.RepoRoot,
	}
	if repo.LinkPath != "" {
		candidates = append(candidates, filepath.Base(repo.LinkPath))
	}
	if repo.RepoRoot != "" {
		candidates = append(candidates, filepath.Base(repo.RepoRoot))
	}
	for _, v := range candidates {
		if v != "" && v == normalized {
			return true
		}
	}
	return false
}

func requireSafeGitPath(file string) (string, error) {
	normalized := strings.ReplaceAll(strings.TrimSpace(file), "\\", "/")
	if normalized == "" || strings.HasPrefix(normalized, "/") || strings.ContainsRune(normalized, 0) {
		return "", fmt.Errorf("Unsafe git path: %s", file)
	}
	for _, seg := range strings.Split(normalized, "/") {
		if seg == ".." {
			return "", fmt.Errorf("Unsafe git path: %s", file)
		}
	}
	return normalized, nil
}

func requireSafeBranchName(branch string) (string, error) {
	trimmed := strings.TrimSpace(branch)
	if !safeBranchNameRe.MatchString(trimmed) || strings.HasPrefix(trimmed, "-") || strings.Contains(trimmed, "..") {
		return "", fmt.Errorf("Unsafe branch name: %s", branch)
	}
	return trimmed, nil
}

func requireSafeRemoteName(remote string) (string, error) {
	trimmed := strings.TrimSpace(remote)
	if !safeRemoteNameRe.MatchString(trimmed) || strings.HasPrefix(trimmed, "-") {
		return "", fmt.Errorf("Unsafe remote name: %s", remote)
	}
	return trimmed, nil
}

// parseGitStatus reads `git status --porcelain -z`, which leaves names unquoted.
// A rename or copy is followed by its old name as a separate field.
func parseGitStatus(stdout string) []ChangedFile {
	files := make([]ChangedFile, 0)
	entries := strings.Split(stdout, "\x00")
	for i := 0; i < len(entries); i++ {
		entry := entries[i]
		if len(entry) <= 3 {
			continue
		}
		files = append(files, ChangedFile{
			Path:     entry[3:],
			Index:    string(entry[0]),
			Worktree: string(entry[1]),
		})
		if strings.ContainsAny(entry[:2], "RC") {
			i++
			if entry[0] == 'R' && i < len(entries) {
				files[len(files)-1].renamedFrom = entries[i]
			}
		}
	}
	return files
}

func (s *PlaygroundsService) untrackedDiff(ctx context.Context, repoDir string, files []ChangedFile) (string, error) {
	var chunks []string
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if f.Index != "?" && f.Worktree != "?" {
			continue
		}
		safePath, err := requireSafeGitPath(f.Path)
		if err != nil {
			return "", err
		}
		info, err := os.Stat(filepath.Join(repoDir, safePath))
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		res, err := s.cmd.Run(ctx, "git", []string{"diff", "--no-index", "--", "/dev/null", safePath}, CommandOptions{
			Dir:          repoDir,
			MaxBuffer:    defaultGitDiffMaxBuffer,
			AllowNonZero: true,
		})
		if err == nil && strings.TrimSpace(res.Stdout) != "" {
			chunks = append(chunks, res.Stdout)
		}
	}
	return strings.Join(chunks, "\n"), nil
}

func (s *PlaygroundsService) getGitStatuses(ctx context.Context, dir string) map[string]GitStatus {
	statuses := make(map[string]GitStatus)
	tlRes, err := s.cmd.Run(ctx, "git", []string{"rev-parse", "--show-toplevel"}, CommandOptions{Dir: dir})
	if err != nil {
		return statuses
	}
	topLevel, err := filepath.EvalSymlinks(strings.TrimSpace(tlRes.Stdout))
	if err != nil {
		return statuses
	}
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return statuses
	}

	stRes, err := s.cmd.Run(ctx, "git", []string{"status", "--porcelain", "-unormal", "-z"}, CommandOptions{Dir: dir})
	if err != nil {
		return statuses
	}

	entries := strings.Split(stRes.Stdout, "\x00")
	for i := 0; i < len(entries); {
		entry := entries[i]
		if len(entry) < 3 {
			i++
			continue
		}
		statusStr := entry[:2]
		relPath := entry[3:]

		var st GitStatus
		switch {
		case strings.Contains(statusStr, "M"):
			st = GitStatusModified
		case strings.Contains(statusStr, "?"):
			st = GitStatusUntracked
		case strings.Contains(statusStr, "A"):
			st = GitStatusAdded
		case strings.Contains(statusStr, "D"):
			st = GitStatusDeleted
		case strings.Contains(statusStr, "R"):
			st = GitStatusRenamed
		}

		if st != "" {
			absPath := filepath.Join(topLevel, relPath)
			if rel, rerr := filepath.Rel(realDir, absPath); rerr == nil {
				statuses[filepath.ToSlash(rel)] = st
			}
		}

		if strings.Contains(statusStr, "R") {
			i += 2
		} else {
			i++
		}
	}
	return statuses
}

func (s *PlaygroundsService) readDir(
	ctx context.Context,
	absPath string,
	relativePath string,
	parentIg trustedfs.GitignoreFilter,
	statuses map[string]GitStatus,
	settings trustedfs.ResolvedWorkspaceSettings,
	scope trustedfs.Scope,
	includeIgnored bool,
	remaining *int,
	depth int,
	ancestors map[string]bool,
) []PlaygroundEntry {
	if depth > MaxTraversalDepth || settings.IgnoredNames[filepath.Base(absPath)] {
		return []PlaygroundEntry{}
	}
	relFromRoot := relOrEmpty(scope.Root, absPath)
	ig := parentIg
	if !includeIgnored {
		ig = trustedfs.LoadGitignore(absPath, parentIg, trustedReadStringFunc(ctx, scope))
	}
	snap, err := trustedfs.ReadTrustedDir(ctx, scope, relFromRoot)
	if err != nil {
		return []PlaygroundEntry{}
	}
	if ancestors[snap.Identity] {
		return []PlaygroundEntry{}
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
		if !includeIgnored && trustedfs.IgnoresEntry(ig, name, e.Type == trustedfs.EntryTypeDirectory) {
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

	result := make([]PlaygroundEntry, 0, len(dirs)+len(files))
	for _, d := range dirs {
		if remaining != nil {
			if *remaining <= 0 {
				return result
			}
			*remaining--
			if *remaining == 0 {
				result = append(result, PlaygroundEntry{
					Name:     d.name,
					Path:     d.rel,
					Type:     "directory",
					Children: []PlaygroundEntry{},
				})
				return result
			}
		}
		children := s.readDir(ctx, d.abs, d.rel, ig, statuses, settings, scope, includeIgnored, remaining, depth+1, nextAncestors)
		result = append(result, PlaygroundEntry{
			Name:     d.name,
			Path:     d.rel,
			Type:     "directory",
			Children: children,
		})
	}
	for _, f := range files {
		if remaining != nil {
			if *remaining <= 0 {
				return result
			}
			*remaining--
		}
		mt := f.mtime
		result = append(result, PlaygroundEntry{
			Name:      f.name,
			Path:      f.rel,
			Type:      "file",
			Mtime:     &mt,
			GitStatus: statuses[f.rel],
		})
	}
	return result
}

func (s *PlaygroundsService) countStats(
	ctx context.Context,
	absPath string,
	parentIg trustedfs.GitignoreFilter,
	settings trustedfs.ResolvedWorkspaceSettings,
	scope trustedfs.Scope,
	depth int,
	ancestors map[string]bool,
) (int, int) {
	return countDirectoryStats(ctx, absPath, parentIg, settings, scope, depth, ancestors)
}

func countDirectoryStats(
	ctx context.Context,
	absPath string,
	parentIg trustedfs.GitignoreFilter,
	settings trustedfs.ResolvedWorkspaceSettings,
	scope trustedfs.Scope,
	depth int,
	ancestors map[string]bool,
) (int, int) {
	if depth > MaxTraversalDepth {
		return 0, 0
	}
	ig := trustedfs.LoadGitignore(absPath, parentIg, trustedReadStringFunc(ctx, scope))
	snap, err := trustedfs.ReadTrustedDir(ctx, scope, relOrEmpty(scope.Root, absPath))
	if err != nil {
		return 0, 0
	}
	if ancestors[snap.Identity] {
		return 0, 0
	}
	nextAncestors := cloneAncestors(ancestors, snap.Identity)

	fileCount := 0
	totalLines := 0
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
		childAbs := filepath.Join(absPath, name)
		switch e.Type {
		case trustedfs.EntryTypeFile:
			fileCount++
			if res, lerr := trustedfs.CountTrustedFileLines(ctx, scope, relOrEmpty(scope.Root, childAbs)); lerr == nil {
				totalLines += res.Lines
			}
		case trustedfs.EntryTypeDirectory:
			fc, tl := countDirectoryStats(ctx, childAbs, ig, settings, scope, depth+1, nextAncestors)
			fileCount += fc
			totalLines += tl
		}
	}
	return fileCount, totalLines
}

func collectFolderContents(
	ctx context.Context,
	absPath string,
	relPath string,
	settings trustedfs.ResolvedWorkspaceSettings,
	scope trustedfs.Scope,
	depth int,
	ancestors map[string]bool,
) []FileContentEntry {
	if depth > MaxTraversalDepth || settings.IgnoredNames[filepath.Base(absPath)] {
		return []FileContentEntry{}
	}
	snap, err := trustedfs.ReadTrustedDir(ctx, scope, relPath)
	if err != nil {
		return []FileContentEntry{}
	}
	if ancestors[snap.Identity] {
		return []FileContentEntry{}
	}
	nextAncestors := cloneAncestors(ancestors, snap.Identity)

	result := make([]FileContentEntry, 0)
	for _, e := range snap.Entries {
		name := e.Name
		if e.Type == trustedfs.EntryTypeDirectory && trustedfs.IsGeneratedWorkspacePath(scope.Root, filepath.Join(absPath, name)) {
			continue
		}
		if settings.ShouldSkipEntry(name) {
			continue
		}
		childRel := name
		if relPath != "" {
			childRel = relPath + "/" + name
		}
		childAbs := filepath.Join(absPath, name)
		switch e.Type {
		case trustedfs.EntryTypeFile:
			if data, rerr := trustedfs.ReadTrustedFile(ctx, scope, childRel); rerr == nil {
				result = append(result, FileContentEntry{
					Path:    childRel,
					Content: string(data),
				})
			}
		case trustedfs.EntryTypeDirectory:
			sub := collectFolderContents(ctx, childAbs, childRel, settings, scope, depth+1, nextAncestors)
			result = append(result, sub...)
		}
	}
	return result
}

func trustedReadStringFunc(ctx context.Context, scope trustedfs.Scope) func(path string) (string, error) {
	return func(targetPath string) (string, error) {
		rel := relOrEmpty(scope.Root, targetPath)
		b, err := trustedfs.ReadTrustedFile(ctx, scope, rel)
		if err != nil {
			return "", err
		}
		return string(b), nil
	}
}

func relOrEmpty(root, target string) string {
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == "." {
		return ""
	}
	return rel
}

func cloneAncestors(src map[string]bool, add string) map[string]bool {
	dst := make(map[string]bool, len(src)+1)
	for k, v := range src {
		dst[k] = v
	}
	dst[add] = true
	return dst
}

func joinNonEmpty(sep string, parts ...string) string {
	var nonEmpty []string
	for _, p := range parts {
		if p != "" {
			nonEmpty = append(nonEmpty, p)
		}
	}
	return strings.Join(nonEmpty, sep)
}

// PlaygroundWatcher wraps a trustedfs.WorkspaceWatcher on playgroundsDir and notifies
// subscribers (e.g. WebSocket broadcaster emitting `playground_changed`).
type PlaygroundWatcher struct {
	config ConfigProvider
	opts   []trustedfs.WorkspaceWatcherOptions

	mu          sync.Mutex
	watcher     *trustedfs.WorkspaceWatcher
	subscribers map[int]func()
	nextSubID   int
}

// NewPlaygroundWatcher creates a lifecycle watcher for playgroundsDir.
func NewPlaygroundWatcher(config ConfigProvider, opts ...trustedfs.WorkspaceWatcherOptions) *PlaygroundWatcher {
	return &PlaygroundWatcher{
		config:      config,
		opts:        opts,
		subscribers: make(map[int]func()),
	}
}

// Subscribe registers a callback invoked on each coalesced playground change and returns an unsubscribe func.
func (w *PlaygroundWatcher) Subscribe(fn func()) func() {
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

// Start begins watching playgroundsDir if it exists on disk.
func (w *PlaygroundWatcher) Start() error {
	dir := ""
	if w.config != nil {
		dir = w.config.GetPlaygroundsDir()
	}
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

// Close stops watching playgroundsDir.
func (w *PlaygroundWatcher) Close() error {
	w.mu.Lock()
	ww := w.watcher
	w.watcher = nil
	w.mu.Unlock()
	if ww != nil {
		return ww.Close()
	}
	return nil
}

func (w *PlaygroundWatcher) emit() {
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
