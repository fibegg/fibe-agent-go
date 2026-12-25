package orchestrator

import (
	"context"
	"errors"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"

	"github.com/fibegg/fibe-agent-go/internal/fibesync"
	"github.com/fibegg/fibe-agent-go/internal/provider"
	"github.com/fibegg/fibe-agent-go/internal/stores"
	"github.com/fibegg/fibe-agent-go/internal/trustedfs"
	"github.com/fibegg/fibe-agent-go/internal/types"
	"github.com/fibegg/fibe-agent-go/internal/uploads"
)

const (
	maxReplyAttachments   = 5
	maxReplyAttachmentLen = 20 * 1024 * 1024 // 20 MiB
	maxReplyPathLen       = 1024
	maxReplyBasenameLen   = 255
	maxReplyCaptionLen    = 500
	defaultProviderName   = "claude-code"
)

// ReplyFiles owns private upload snapshots attached via the built-in attach_file tool during
// a single ExecutePromptStreaming invocation.
type ReplyFiles struct {
	uploads      *uploads.UploadsService
	conversation string
	workspace    func() string
	current      func() bool

	mu      sync.Mutex
	files   []types.AttachmentMetadata
	closed  bool
	pending int
}

// NewReplyFiles constructs a ReplyFiles container bound to one conversation turn.
func NewReplyFiles(
	uploadsSvc *uploads.UploadsService,
	conversationID string,
	workspace func() string,
	current func() bool,
) *ReplyFiles {
	return &ReplyFiles{
		uploads:      uploadsSvc,
		conversation: conversationID,
		workspace:    workspace,
		current:      current,
	}
}

// Attach validates relPath and caption, reads the workspace file safely via O_NOFOLLOW descriptor walk,
// enforces MIME/size/GLB rules, copies it into conversation uploads, and records AttachmentMetadata.
func (r *ReplyFiles) Attach(ctx context.Context, relPath string, caption string) (map[string]any, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var root string
	if r.workspace != nil {
		root = r.workspace()
	}
	if r.uploads == nil || root == "" || r.isInactive() {
		return nil, errors.New("No active workspace reply")
	}

	if !isValidReplyPathAndCaption(relPath, caption) {
		return nil, errors.New("Expected a relative workspace path and a short caption")
	}

	mediaType := uploads.ContentTypeFromFilename(relPath)
	if err := uploads.ValidateReplyAttachmentMimetype(mediaType); err != nil {
		return nil, err
	}

	r.mu.Lock()
	if r.closed || (r.current != nil && !r.current()) {
		r.mu.Unlock()
		return nil, errors.New("No active workspace reply")
	}
	if len(r.files)+r.pending >= maxReplyAttachments {
		r.mu.Unlock()
		return nil, errors.New("Up to five attachments per reply")
	}
	r.pending++
	r.mu.Unlock()

	defer func() {
		r.mu.Lock()
		r.pending--
		r.mu.Unlock()
	}()

	scope := trustedfs.Scope{
		Root:         root,
		TrustedRoots: nil,
		IgnoredNames: []string{".git", "node_modules"},
	}
	data, err := trustedfs.ReadTrustedFile(ctx, scope, relPath)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 || len(data) > maxReplyAttachmentLen {
		return nil, errors.New("Expected a nonempty file up to 20 MiB")
	}
	if mediaType == "model/gltf-binary" {
		if err := types.CheckGLB(data); err != nil {
			return nil, err
		}
	}
	if r.isInactive() {
		return nil, errors.New("Reply ended")
	}

	originalFilename := path.Base(relPath)
	storedFilename, err := r.uploads.SaveFileFromBuffer(data, mediaType, r.conversation, originalFilename)
	if err != nil {
		return nil, err
	}

	r.mu.Lock()
	if r.closed || (r.current != nil && !r.current()) {
		r.mu.Unlock()
		r.removeStored(storedFilename)
		return nil, errors.New("Reply ended")
	}
	size := int64(len(data))
	kind := "document"
	if strings.HasPrefix(mediaType, "image/") {
		kind = "image"
	}
	meta := types.AttachmentMetadata{
		StoredFilename:   storedFilename,
		OriginalFilename: originalFilename,
		MediaType:        mediaType,
		Size:             &size,
		Kind:             kind,
		Caption:          strings.TrimSpace(caption),
	}
	r.files = append(r.files, meta)
	r.mu.Unlock()

	return map[string]any{
		"attached":  originalFilename,
		"mediaType": mediaType,
		"size":      len(data),
	}, nil
}

// Files returns a cloned slice of all attachments successfully recorded for this turn.
func (r *ReplyFiles) Files() []types.AttachmentMetadata {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]types.AttachmentMetadata, len(r.files))
	for i, f := range r.files {
		cp := f
		if f.Size != nil {
			sz := *f.Size
			cp.Size = &sz
		}
		out[i] = cp
	}
	return out
}

// Close prevents any further files from being attached to this turn.
func (r *ReplyFiles) Close() {
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
}

// Discard closes the turn and deletes all stored upload snapshots and sidecars recorded by this turn.
func (r *ReplyFiles) Discard() {
	r.mu.Lock()
	r.closed = true
	names := make([]string, len(r.files))
	for i, f := range r.files {
		names[i] = f.StoredFilename
	}
	r.mu.Unlock()

	for _, name := range names {
		r.removeStored(name)
	}
}

func (r *ReplyFiles) isInactive() bool {
	r.mu.Lock()
	closed := r.closed
	r.mu.Unlock()
	return closed || (r.current != nil && !r.current())
}

func (r *ReplyFiles) removeStored(name string) {
	if r.uploads == nil || name == "" {
		return
	}
	dir := r.uploads.GetUploadsDir(r.conversation)
	full := filepath.Join(dir, name)
	_ = os.Remove(full)
	_ = os.Remove(full + ".attachment.json")
}

func isValidReplyPathAndCaption(relPath, caption string) bool {
	if relPath == "" || len([]rune(relPath)) > maxReplyPathLen {
		return false
	}
	if strings.HasPrefix(relPath, "/") {
		return false
	}
	for _, ch := range relPath {
		if ch < 32 || ch == '\\' || ch == ':' {
			return false
		}
	}
	for _, seg := range strings.Split(relPath, "/") {
		if seg == ".." {
			return false
		}
	}
	if len([]rune(path.Base(relPath))) > maxReplyBasenameLen {
		return false
	}
	if len([]rune(caption)) > maxReplyCaptionLen {
		return false
	}
	return true
}

// FinishAgentStreamDeps supplies stores, sync, and event callbacks for FinishAgentStream.
type FinishAgentStreamDeps struct {
	MessageStore         *stores.MessageStore
	ModelStore           *stores.ModelStore
	ActivityStore        *stores.ActivityStore
	FibeSync             *fibesync.FibeSyncService
	Send                 func(eventType string, data map[string]any)
	GetCurrentActivityID func() string
	ClearLastStreamUsage func()
	ClearReasoningText   func()
	ConversationID       string
	ReplyRequestID       string
	Attachments          []types.AttachmentMetadata
}

// FinishAgentStream saves the final assistant message, syncs messages/activity, updates usage,
// emits thinking_step(complete) and stream_end (which Orchestrator captures until settleRun commits).
func FinishAgentStream(
	deps FinishAgentStreamDeps,
	accumulated string,
	stepID string,
	step provider.ThinkingStep,
	usage *types.TokenUsage,
	structuredOutput any,
) types.StoredMessage {
	files := deps.Attachments
	finalText := accumulated
	if finalText == "" {
		if len(files) > 0 {
			names := make([]string, len(files))
			for i, f := range files {
				names[i] = f.OriginalFilename
			}
			finalText = "Attached " + strings.Join(names, ", ")
		} else {
			finalText = "The agent produced no visible output."
		}
	}

	storedModel := ""
	if deps.ModelStore != nil {
		storedModel = strings.TrimSpace(deps.ModelStore.Get())
	}
	model := storedModel
	if model == "" {
		model = os.Getenv("AGENT_PROVIDER")
	}
	if model == "" {
		model = defaultProviderName
	}

	addOpts := stores.AddMessageOptions{
		Role:             "assistant",
		Body:             finalText,
		Model:            model,
		StructuredOutput: structuredOutput,
		ReplyRequestID:   deps.ReplyRequestID,
	}
	if len(files) > 0 {
		var imgURLs, attNames []string
		for _, f := range files {
			if f.Kind == "image" {
				imgURLs = append(imgURLs, f.StoredFilename)
			} else {
				attNames = append(attNames, f.StoredFilename)
			}
		}
		addOpts.ImageURLs = imgURLs
		addOpts.AttachmentFilenames = attNames
		addOpts.Attachments = files
	}

	currentID := ""
	if deps.GetCurrentActivityID != nil {
		currentID = deps.GetCurrentActivityID()
	}
	message, addErr := deps.MessageStore.Add(addOpts)
	// Link the reply to its turn now: a queued turn can start before any client
	// reports the story back.
	if addErr == nil && currentID != "" && deps.ActivityStore != nil {
		if entry, ok := deps.ActivityStore.GetByID(currentID); ok && entry != nil {
			_ = deps.MessageStore.FinalizeLastAssistant(entry.Story, currentID)
		}
	}
	if deps.FibeSync != nil {
		msgStore := deps.MessageStore
		deps.FibeSync.SyncMessages(func() string {
			b, _ := marshalCompactNoEscape(msgStore.All())
			return string(b)
		}, deps.ConversationID)
	}

	stepData := map[string]any{
		"id":        stepID,
		"title":     step.Title,
		"status":    "complete",
		"timestamp": isoNow(),
	}
	if step.Details != "" {
		stepData["details"] = step.Details
	}
	deps.Send(types.WSEventThinkingStep, stepData)

	streamEndData := map[string]any{
		"model": model,
	}
	if usage != nil {
		streamEndData["usage"] = *usage
	}
	if len(files) > 0 {
		streamEndData["attachments"] = files
		streamEndData["messageId"] = message.ID
		streamEndData["body"] = finalText
	}
	if currentID != "" {
		streamEndData["activityId"] = currentID
	}
	deps.Send(types.WSEventStreamEnd, streamEndData)

	if currentID != "" && usage != nil && deps.ActivityStore != nil {
		deps.ActivityStore.SetUsage(currentID, *usage)
		if entry, ok := deps.ActivityStore.GetByID(currentID); ok && entry != nil {
			deps.Send(types.WSEventActivityUpdated, map[string]any{"entry": *entry})
		}
	}

	if deps.FibeSync != nil && deps.ActivityStore != nil {
		actStore := deps.ActivityStore
		deps.FibeSync.SyncActivity(func() string {
			b, _ := marshalCompactNoEscape(actStore.All())
			return string(b)
		}, deps.ConversationID)
	}

	if deps.ClearLastStreamUsage != nil {
		deps.ClearLastStreamUsage()
	}
	if deps.ClearReasoningText != nil {
		deps.ClearReasoningText()
	}
	return message
}
