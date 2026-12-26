package checkpoints

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/types"
	"github.com/google/uuid"
)

const (
	// InboxConversationID is the system inbox conversation ID excluded from file checkpoints.
	InboxConversationID = "inbox"

	// Checkpoint kinds matching shared/file-checkpoints.ts.
	KindTurn    = "turn"
	KindManual  = "manual"
	KindRestore = "restore"

	maxHistoryEntries = 20
	maxHistoryBytes   = 32 * 1024 * 1024 // 32 MiB
	maxRestoreFiles   = 100
	maxTurnRepos      = 4
	getReposTimeout   = 1500 * time.Millisecond
)

// HTTPError represents an HTTP error matching the NestJS GlobalHttpExceptionFilter envelope.
type HTTPError struct {
	StatusCode int    `json:"statusCode"`
	Message    string `json:"message"`
	ErrName    string `json:"error"`
}

func (e *HTTPError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return e.ErrName
}

func badRequestError(msg string) *HTTPError {
	if msg == "" {
		msg = "Bad Request"
	}
	return &HTTPError{
		StatusCode: http.StatusBadRequest,
		Message:    msg,
		ErrName:    "BadRequestException",
	}
}

func notFoundError(msg string) *HTTPError {
	if msg == "" {
		msg = "Not Found"
	}
	return &HTTPError{
		StatusCode: http.StatusNotFound,
		Message:    msg,
		ErrName:    "NotFoundException",
	}
}

func conflictError(msg string) *HTTPError {
	if msg == "" {
		msg = "Conflict"
	}
	return &HTTPError{
		StatusCode: http.StatusConflict,
		Message:    msg,
		ErrName:    "ConflictException",
	}
}

// RepoInfo identifies a git repository discovered under the playgrounds workspace.
type RepoInfo struct {
	Service  string `json:"service,omitempty"`
	RepoRoot string `json:"repo_root"`
	Branch   string `json:"branch,omitempty"`
}

// PlaygroundProvider supplies playground repository discovery and resolution.
type PlaygroundProvider interface {
	GetRepos(ctx context.Context) ([]RepoInfo, error)
	RequireRepoDir(ctx context.Context, repo string) (string, error)
}

// ConversationInfo describes conversation state needed for checkpoint eligibility.
type ConversationInfo struct {
	Readonly bool
}

// ConversationProvider checks conversation existence, readonly state, and retirement status.
type ConversationProvider interface {
	GetConversation(id string) (ConversationInfo, bool)
	IsRetiring(id string) bool
}

// SessionState describes active turn and queue activity for a conversation session.
type SessionState struct {
	IsProcessing      bool
	QueuePreparations int
	QueuedTurnsCount  int
}

// SessionProvider tracks active turn processing and exclusive session actions.
type SessionProvider interface {
	AllSessions() []SessionState
	HasSessionActions() bool
	AddSessionAction(conversationID string)
	DeleteSessionAction(conversationID string)
}

// CheckpointRequest matches shared/file-checkpoints.ts CheckpointRequest.
type CheckpointRequest struct {
	ConversationID string   `json:"conversationId"`
	Repo           string   `json:"repo"`
	Action         string   `json:"action"` // "list" | "save" | "preview" | "restore"
	ID             string   `json:"id,omitempty"`
	Revision       string   `json:"revision,omitempty"`
	Files          []string `json:"files,omitempty"`
	Confirm        bool     `json:"confirm,omitempty"`
}

type entryContent struct {
	Snapshot *Snapshot    `json:"snapshot,omitempty"`
	Changes  []FileChange `json:"changes,omitempty"`
}

type checkpointEntry struct {
	meta           types.FileCheckpoint
	conversationID string
	root           string
	identity       string
	bytes          int
	snapshot       *Snapshot
	changes        []FileChange
}

// FileCheckpointsService manages per-conversation, per-repo in-memory file checkpoints
// with automatic turn capture, manual snapshots, previews, and atomic verified restores.
type FileCheckpointsService struct {
	playgrounds   PlaygroundProvider
	conversations ConversationProvider
	sessions      SessionProvider

	mu         sync.Mutex
	history    []checkpointEntry
	generation uint64
	mutations  int
	restoring  bool
}

// NewFileCheckpointsService creates a FileCheckpointsService wired to its providers.
func NewFileCheckpointsService(
	playgrounds PlaygroundProvider,
	conversations ConversationProvider,
	sessions SessionProvider,
) *FileCheckpointsService {
	return &FileCheckpointsService{
		playgrounds:   playgrounds,
		conversations: conversations,
		sessions:      sessions,
	}
}

// IsRestoring reports whether an exclusive save or restore operation is currently active.
func (s *FileCheckpointsService) IsRestoring() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.restoring
}

// Clear deletes all checkpoint entries belonging to conversationID.
func (s *FileCheckpointsService) Clear(conversationID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := s.history[:0]
	for _, e := range s.history {
		if e.conversationID != conversationID {
			kept = append(kept, e)
		}
	}
	clear(s.history[len(kept):])
	s.history = kept
}

// Mutation wraps a playground write/git mutation so concurrent turn checkpointing does not
// attribute external edits to a turn, and rejects mutations with 409 AGENT_BUSY during restore.
func (s *FileCheckpointsService) Mutation(ctx context.Context, run func(context.Context) error) error {
	s.mu.Lock()
	if s.restoring {
		s.mu.Unlock()
		return conflictError(types.ErrorCodeAgentBusy)
	}
	s.generation++
	s.mutations++
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		s.mutations--
		s.mu.Unlock()
	}()
	return run(ctx)
}

// MutationFunc is a generic helper wrapping Mutation for functions returning a value.
func MutationFunc[T any](s *FileCheckpointsService, ctx context.Context, run func(context.Context) (T, error)) (T, error) {
	var zero T
	var out T
	err := s.Mutation(ctx, func(c context.Context) error {
		var runErr error
		out, runErr = run(c)
		return runErr
	})
	if err != nil {
		return zero, err
	}
	return out, nil
}

func (s *FileCheckpointsService) eligible(id string) bool {
	if id == "" || id == InboxConversationID {
		return false
	}
	if s.conversations == nil {
		return true
	}
	info, ok := s.conversations.GetConversation(id)
	return ok && !info.Readonly && !s.conversations.IsRetiring(id)
}

func (s *FileCheckpointsService) conversationExists(id string) bool {
	if s.conversations == nil {
		return true
	}
	_, ok := s.conversations.GetConversation(id)
	return ok
}

func (s *FileCheckpointsService) processingSessionCount() int {
	if s.sessions == nil {
		return 0
	}
	count := 0
	for _, sess := range s.sessions.AllSessions() {
		if sess.IsProcessing {
			count++
		}
	}
	return count
}

func (s *FileCheckpointsService) isSessionBusy() bool {
	if s.sessions == nil {
		return false
	}
	if s.sessions.HasSessionActions() {
		return true
	}
	for _, sess := range s.sessions.AllSessions() {
		if sess.IsProcessing || sess.QueuePreparations > 0 || sess.QueuedTurnsCount > 0 {
			return true
		}
	}
	return false
}

func isoNow() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
}

func (s *FileCheckpointsService) remember(
	conversationID string,
	root string,
	identity string,
	kind string,
	createdAt string,
	content entryContent,
) {
	meta := types.FileCheckpoint{
		ID:        uuid.NewString(),
		Kind:      kind,
		CreatedAt: createdAt,
	}
	raw, _ := json.Marshal(content)
	entry := checkpointEntry{
		meta:           meta,
		conversationID: conversationID,
		root:           root,
		identity:       identity,
		bytes:          len(raw),
		snapshot:       content.Snapshot,
		changes:        content.Changes,
	}

	// Collect existing conversation IDs from history before querying ConversationProvider
	// so s.mu is never held across calls into external providers.
	s.mu.Lock()
	s.history = append([]checkpointEntry{entry}, s.history...)
	if len(s.history) > maxHistoryEntries {
		clear(s.history[maxHistoryEntries:])
		s.history = s.history[:maxHistoryEntries]
	}
	convIDs := make(map[string]struct{}, len(s.history))
	for _, e := range s.history {
		convIDs[e.conversationID] = struct{}{}
	}
	s.mu.Unlock()

	exists := make(map[string]bool, len(convIDs))
	for cid := range convIDs {
		exists[cid] = s.conversationExists(cid)
	}

	s.mu.Lock()
	if len(s.history) > maxHistoryEntries {
		clear(s.history[maxHistoryEntries:])
		s.history = s.history[:maxHistoryEntries]
	}
	total := 0
	kept := s.history[:0]
	for _, e := range s.history {
		total += e.bytes
		alive, known := exists[e.conversationID]
		if !known {
			alive = true
		}
		if total <= maxHistoryBytes && alive {
			kept = append(kept, e)
		}
	}
	clear(s.history[len(kept):])
	s.history = kept
	s.mu.Unlock()
}

func (s *FileCheckpointsService) listLocked(conversationID, root string) []types.FileCheckpoint {
	out := make([]types.FileCheckpoint, 0)
	for _, e := range s.history {
		if e.conversationID == conversationID && e.root == root {
			out = append(out, e.meta)
		}
	}
	return out
}

// BeforeTurn snapshots eligible playground repositories before an agent turn and returns
// a finish callback that records a "turn" checkpoint if any tracked/untracked files changed.
// Returns nil if automatic checkpointing is skipped for this turn.
func (s *FileCheckpointsService) BeforeTurn(ctx context.Context, conversationID string) func(context.Context) {
	return s.captureTurnForRoots(ctx, conversationID, func(c context.Context) []string {
		if s.playgrounds == nil {
			return nil
		}
		repoCtx, cancel := context.WithTimeout(c, getReposTimeout)
		defer cancel()
		repos, err := s.playgrounds.GetRepos(repoCtx)
		if err != nil {
			return nil
		}
		roots := make([]string, 0, len(repos))
		for _, r := range repos {
			if r.RepoRoot != "" {
				roots = append(roots, r.RepoRoot)
			}
		}
		return roots
	})
}

// CaptureTurnCheckpoint performs automatic pre-turn checkpoint capture across git repositories
// under playgroundsDir (or via the configured PlaygroundProvider when playgroundsDir is empty).
func (s *FileCheckpointsService) CaptureTurnCheckpoint(
	ctx context.Context,
	conversationID string,
	playgroundsDir string,
) func(context.Context) {
	if strings.TrimSpace(playgroundsDir) == "" {
		return s.BeforeTurn(ctx, conversationID)
	}
	return s.captureTurnForRoots(ctx, conversationID, func(c context.Context) []string {
		return discoverGitRepos(playgroundsDir)
	})
}

func discoverGitRepos(dir string) []string {
	cleanDir := filepath.Clean(dir)
	if _, err := os.Lstat(filepath.Join(cleanDir, ".git")); err == nil {
		return []string{cleanDir}
	}
	entries, err := os.ReadDir(cleanDir)
	if err != nil {
		return nil
	}
	roots := make([]string, 0)
	for _, entry := range entries {
		sub := filepath.Join(cleanDir, entry.Name())
		info, statErr := os.Stat(sub)
		if statErr != nil || !info.IsDir() {
			continue
		}
		if _, err := os.Lstat(filepath.Join(sub, ".git")); err == nil {
			roots = append(roots, sub)
		}
	}
	sort.Strings(roots)
	return roots
}

func (s *FileCheckpointsService) captureTurnForRoots(
	ctx context.Context,
	conversationID string,
	resolveRoots func(context.Context) []string,
) func(context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}

	s.mu.Lock()
	s.generation++
	gen := s.generation
	muts := s.mutations
	s.mu.Unlock()

	if !s.eligible(conversationID) || muts > 0 || s.processingSessionCount() > 1 {
		return nil
	}

	createdAt := isoNow()
	rawRoots := resolveRoots(ctx)

	s.mu.Lock()
	if gen != s.generation {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()

	// Deduplicate roots preserving order, capped at 4 repositories.
	seen := make(map[string]struct{}, maxTurnRepos)
	roots := make([]string, 0, maxTurnRepos)
	for _, r := range rawRoots {
		if r == "" {
			continue
		}
		if _, dup := seen[r]; dup {
			continue
		}
		seen[r] = struct{}{}
		roots = append(roots, r)
		if len(roots) >= maxTurnRepos {
			break
		}
	}

	snapshots := make([]*Snapshot, len(roots))
	var wg sync.WaitGroup
	for i, root := range roots {
		wg.Add(1)
		go func(idx int, repoRoot string) {
			defer wg.Done()
			snap, err := ScanWorktree(ctx, repoRoot)
			if err == nil {
				snapshots[idx] = snap
			}
		}(i, root)
	}
	wg.Wait()

	return func(finishCtx context.Context) {
		if finishCtx == nil {
			finishCtx = context.Background()
		}
		s.mu.Lock()
		curGen := s.generation
		s.mu.Unlock()
		if curGen != gen || !s.eligible(conversationID) {
			return
		}

		var finishWG sync.WaitGroup
		for i, before := range snapshots {
			if before == nil {
				continue
			}
			finishWG.Add(1)
			go func(repoRoot string, pre *Snapshot) {
				defer finishWG.Done()
				after, err := ScanWorktree(finishCtx, repoRoot)
				if err != nil || after == nil || after.Identity != pre.Identity {
					return
				}
				if !s.eligible(conversationID) {
					return
				}
				changes := ChangesBetween(pre, after)
				if len(changes) == 0 {
					return
				}
				// Store post-turn fingerprint only; undo uses a fresh verified read.
				for j := range changes {
					if changes[j].Current.Kind == VersionPresent && changes[j].Current.File != nil {
						fv := *changes[j].Current.File
						fv.Data = ""
						changes[j].Current.File = &fv
					}
				}
				s.mu.Lock()
				stillCurrent := gen == s.generation
				s.mu.Unlock()
				if stillCurrent && s.eligible(conversationID) {
					s.remember(conversationID, repoRoot, pre.Identity, KindTurn, createdAt, entryContent{
						Changes: changes,
					})
				}
			}(roots[i], before)
		}
		finishWG.Wait()
	}
}

// List returns saved checkpoints for conversationID and repo ordered newest-first.
func (s *FileCheckpointsService) List(ctx context.Context, conversationID, repo string) ([]types.FileCheckpoint, error) {
	res, err := s.HandleRequest(ctx, &CheckpointRequest{
		ConversationID: conversationID,
		Repo:           repo,
		Action:         "list",
	})
	if err != nil {
		return nil, err
	}
	return res.([]types.FileCheckpoint), nil
}

// Save captures a manual checkpoint of repo and returns updated checkpoints newest-first.
func (s *FileCheckpointsService) Save(ctx context.Context, conversationID, repo string) ([]types.FileCheckpoint, error) {
	res, err := s.HandleRequest(ctx, &CheckpointRequest{
		ConversationID: conversationID,
		Repo:           repo,
		Action:         "save",
	})
	if err != nil {
		return nil, err
	}
	return res.([]types.FileCheckpoint), nil
}

// Preview computes a live restore preview for checkpointID in repo.
func (s *FileCheckpointsService) Preview(ctx context.Context, conversationID, repo, checkpointID string) (types.CheckpointPreview, error) {
	res, err := s.HandleRequest(ctx, &CheckpointRequest{
		ConversationID: conversationID,
		Repo:           repo,
		Action:         "preview",
		ID:             checkpointID,
	})
	if err != nil {
		return types.CheckpointPreview{}, err
	}
	return res.(types.CheckpointPreview), nil
}

// RestoreFiles verifies confirm, expectedRevision, and selected files, records an automatic
// "restore" undo checkpoint, atomically applies the restore with rollback on failure,
// and returns the updated checkpoint list newest-first.
func (s *FileCheckpointsService) RestoreFiles(
	ctx context.Context,
	conversationID string,
	repo string,
	checkpointID string,
	expectedRevision string,
	files []string,
	confirm bool,
) ([]types.FileCheckpoint, error) {
	res, err := s.HandleRequest(ctx, &CheckpointRequest{
		ConversationID: conversationID,
		Repo:           repo,
		Action:         "restore",
		ID:             checkpointID,
		Revision:       expectedRevision,
		Files:          files,
		Confirm:        confirm,
	})
	if err != nil {
		return nil, err
	}
	return res.([]types.FileCheckpoint), nil
}

// HandleRequest processes POST /api/playgrounds/checkpoints actions ("list" | "save" | "preview" | "restore"),
// returning []types.FileCheckpoint for list/save/restore and types.CheckpointPreview for preview.
func (s *FileCheckpointsService) HandleRequest(ctx context.Context, req *CheckpointRequest) (any, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req == nil {
		return nil, badRequestError("")
	}
	id := req.ConversationID
	repo := req.Repo
	action := req.Action
	if id == "" || strings.TrimSpace(repo) == "" || !s.eligible(id) {
		return nil, notFoundError("Checkpoint unavailable")
	}
	if s.playgrounds == nil {
		return nil, notFoundError("Checkpoint unavailable")
	}
	root, err := s.playgrounds.RequireRepoDir(ctx, repo)
	if err != nil || root == "" || !s.eligible(id) {
		return nil, notFoundError("Checkpoint unavailable")
	}

	if action == "list" {
		s.mu.Lock()
		res := s.listLocked(id, root)
		s.mu.Unlock()
		return res, nil
	}
	if action != "preview" && action != "save" && action != "restore" {
		return nil, badRequestError("")
	}

	exclusive := action != "preview"
	s.mu.Lock()
	if s.restoring || (exclusive && s.mutations > 0) {
		s.mu.Unlock()
		return nil, conflictError(types.ErrorCodeAgentBusy)
	}
	if exclusive {
		s.restoring = true
	}
	s.mu.Unlock()

	if exclusive {
		if s.isSessionBusy() {
			s.mu.Lock()
			s.restoring = false
			s.mu.Unlock()
			return nil, conflictError(types.ErrorCodeAgentBusy)
		}
		if s.sessions != nil {
			s.sessions.AddSessionAction(id)
		}
		defer func() {
			if s.sessions != nil {
				s.sessions.DeleteSessionAction(id)
			}
			s.mu.Lock()
			s.restoring = false
			s.mu.Unlock()
		}()
	}

	now, err := ScanWorktree(ctx, root)
	if err != nil || now == nil {
		return nil, badRequestError("Checkpoint unavailable")
	}

	if action == "save" {
		s.remember(id, root, now.Identity, KindManual, isoNow(), entryContent{
			Snapshot: now,
		})
		s.mu.Lock()
		res := s.listLocked(id, root)
		s.mu.Unlock()
		return res, nil
	}

	var foundEntry *checkpointEntry
	s.mu.Lock()
	for i := range s.history {
		e := &s.history[i]
		if e.conversationID == id && e.root == root && e.meta.ID == req.ID {
			cp := *e
			foundEntry = &cp
			break
		}
	}
	s.mu.Unlock()

	if foundEntry == nil || foundEntry.identity != now.Identity {
		return nil, conflictError("Checkpoint expired")
	}

	previewRes, available := PreviewRestore(foundEntry.meta.ID, foundEntry.snapshot, foundEntry.changes, now)
	if action == "preview" {
		return previewRes, nil
	}

	if !req.Confirm || len(req.Files) == 0 || len(req.Files) > maxRestoreFiles || !allUniqueStrings(req.Files) {
		return nil, badRequestError("Select up to 100 files")
	}
	if req.Revision != previewRes.Revision {
		return nil, conflictError("Preview changed")
	}

	changes := make([]FileChange, 0, len(req.Files))
	for _, p := range req.Files {
		ch, ok := available[p]
		if !ok {
			return nil, conflictError("Preview changed")
		}
		changes = append(changes, ch)
	}

	if !fitsAfterRestore(now, changes) {
		return nil, conflictError("Selection exceeds the checkpoint limit. Select fewer files or reduce unsaved changes.")
	}

	undo := make([]FileChange, len(changes))
	for i, ch := range changes {
		undo[i] = FileChange{
			Path:    ch.Path,
			Target:  ch.Current,
			Current: ch.Target,
		}
	}
	// Keep recovery data even if the filesystem fails halfway through. A restore that changed
	// nothing adds no entry, because the full history would drop an older checkpoint for it.
	restoreErr := RestoreWorktree(ctx, root, now.Identity, changes)
	if restoreErr == nil || errors.Is(restoreErr, errRestoreIncomplete) {
		s.remember(id, root, now.Identity, KindRestore, isoNow(), entryContent{
			Changes: undo,
		})
	}
	if restoreErr != nil {
		return nil, conflictError("Check files and refresh the preview")
	}

	s.mu.Lock()
	res := s.listLocked(id, root)
	s.mu.Unlock()
	return res, nil
}

func allUniqueStrings(items []string) bool {
	seen := make(map[string]struct{}, len(items))
	for _, item := range items {
		if _, dup := seen[item]; dup {
			return false
		}
		seen[item] = struct{}{}
	}
	return true
}

// HandleHTTP serves POST /api/playgrounds/checkpoints with exact NestJS JSON envelopes.
func (s *FileCheckpointsService) HandleHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	var req *CheckpointRequest
	body, err := io.ReadAll(io.LimitReader(r.Body, 4*1024*1024))
	if err != nil || len(bytesTrimSpace(body)) == 0 {
		writeHTTPError(w, badRequestError(""))
		return
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeHTTPError(w, badRequestError(""))
		return
	}

	res, err := s.HandleRequest(r.Context(), req)
	if err != nil {
		var httpErr *HTTPError
		if errors.As(err, &httpErr) {
			writeHTTPError(w, httpErr)
			return
		}
		writeHTTPError(w, &HTTPError{
			StatusCode: http.StatusInternalServerError,
			Message:    "Internal server error",
			ErrName:    "Internal Server Error",
		})
		return
	}

	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(res)
}

func bytesTrimSpace(b []byte) []byte {
	start := 0
	for start < len(b) && (b[start] == ' ' || b[start] == '\t' || b[start] == '\n' || b[start] == '\r') {
		start++
	}
	end := len(b)
	for end > start && (b[end-1] == ' ' || b[end-1] == '\t' || b[end-1] == '\n' || b[end-1] == '\r') {
		end--
	}
	return b[start:end]
}

func writeHTTPError(w http.ResponseWriter, e *HTTPError) {
	w.WriteHeader(e.StatusCode)
	_ = json.NewEncoder(w).Encode(e)
}
