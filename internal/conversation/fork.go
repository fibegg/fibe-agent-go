package conversation

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/fibegg/fibe-agent-go/internal/stores"
	"github.com/fibegg/fibe-agent-go/internal/types"
)

// ForkUploads copies only regular upload files (and companion .attachment.json metadata)
// referenced by messages from <sourceDir>/uploads into <destinationDir>/uploads.
// Symlinks, path traversal segments, and unreferenced files are never copied.
// The caller supplies a cloned transcript. Drop references to missing upload
// bytes from that copy so it never offers files the new conversation lacks.
func ForkUploads(sourceDir, destinationDir string, messages []types.StoredMessage) error {
	names := make(map[string]struct{})
	order := make([]string, 0)
	addName := func(name string) {
		if _, exists := names[name]; !exists {
			names[name] = struct{}{}
			order = append(order, name)
		}
	}
	for _, row := range messages {
		for _, n := range row.ImageURLs {
			addName(n)
		}
		for _, n := range row.AttachmentFilenames {
			addName(n)
		}
		for _, att := range row.Attachments {
			addName(att.StoredFilename)
		}
	}
	if len(order) == 0 {
		return nil
	}

	fromDir := filepath.Join(sourceDir, "uploads")
	toDir := filepath.Join(destinationDir, "uploads")

	copied := make(map[string]bool, len(order))
	retainCopied := func() {
		missing := func(name string) bool { return !copied[name] }
		for i := range messages {
			row := &messages[i]
			row.ImageURLs = slices.DeleteFunc(row.ImageURLs, missing)
			row.AttachmentFilenames = slices.DeleteFunc(row.AttachmentFilenames, missing)
			row.Attachments = slices.DeleteFunc(row.Attachments, func(att types.AttachmentMetadata) bool {
				return missing(att.StoredFilename)
			})
		}
	}
	fi, err := os.Lstat(fromDir)
	if err != nil {
		if os.IsNotExist(err) {
			retainCopied()
			return nil
		}
		return err
	}
	if !fi.IsDir() {
		retainCopied()
		return nil
	}

	if err := os.Mkdir(toDir, 0o700); err != nil {
		return err
	}

	for _, name := range order {
		if name == "" || strings.Contains(name, "..") || strings.ContainsAny(name, `/\`) {
			continue
		}
		for _, file := range []string{name, name + ".attachment.json"} {
			if file != name && !copied[name] {
				continue
			}
			original := filepath.Join(fromDir, file)
			st, err := os.Lstat(original)
			if err != nil {
				if os.IsNotExist(err) {
					continue
				}
				return err
			}
			// Never follow symlinks or copy directories/special files.
			if !st.Mode().IsRegular() {
				continue
			}
			if err := copyFileExclusive(original, filepath.Join(toDir, file), st.Mode().Perm()); err != nil {
				return err
			}
			if file == name {
				copied[name] = true
			}
		}
	}
	retainCopied()
	return nil
}

func copyFileExclusive(srcPath, dstPath string, perm os.FileMode) error {
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer src.Close()

	if perm == 0 {
		perm = 0o600
	}
	dst, err := os.OpenFile(dstPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		_ = os.Remove(dstPath)
		return err
	}
	if err := dst.Close(); err != nil {
		_ = os.Remove(dstPath)
		return err
	}
	return nil
}

// ForkConversation clones sourceID into a new conversation, copying messages (with apiRequest
// and replyRequestId stripped), activities, referenced uploads, and any per-conversation model/effort
// overrides, without copying turn-in-progress.json or mutating sourceID.
func (m *ConversationManager) ForkConversation(sourceID string, title ...string) (types.ConversationMeta, error) {
	source := m.Get(sourceID)
	if source == nil {
		return types.ConversationMeta{}, fmt.Errorf("Conversation not found: %s", sourceID)
	}
	sourceMeta := m.bundleMetaSnapshot(source)
	if sourceID == InboxConversationID || sourceMeta.Readonly || m.IsRetiring(sourceID) || source.MessageStore.HasUnsettledRequests() {
		return types.ConversationMeta{}, fmt.Errorf("Conversation cannot be forked: %s", sourceID)
	}

	forkTitle := sourceMeta.Title + " (fork)"
	if len(title) > 0 && strings.TrimSpace(title[0]) != "" {
		forkTitle = strings.TrimSpace(title[0])
	}

	targetMeta, err := m.Create(forkTitle)
	if err != nil {
		return types.ConversationMeta{}, err
	}
	targetID := targetMeta.ID
	cleanupOnErr := func(origErr error) (types.ConversationMeta, error) {
		m.Delete(targetID, nil)
		return types.ConversationMeta{}, origErr
	}

	target := m.Get(targetID)
	if target == nil {
		return cleanupOnErr(fmt.Errorf("Fork target not found: %s", targetID))
	}

	// Deep-clone messages and strip delivery receipts/attribution (belong to source store only).
	srcMessages := source.MessageStore.All()
	clonedMessages := make([]types.StoredMessage, len(srcMessages))
	for i, msg := range srcMessages {
		cp := stores.CloneStoredMessage(msg)
		cp.ApiRequest = nil
		cp.ReplyRequestID = ""
		clonedMessages[i] = cp
	}

	if err := ForkUploads(m.DataDirFor(sourceID), m.DataDirFor(targetID), clonedMessages); err != nil {
		return cleanupOnErr(err)
	}

	target.MessageStore.Hydrate(clonedMessages)
	target.ActivityStore.Hydrate(source.ActivityStore.All())

	// Clone per-conversation model and effort overrides if explicitly persisted on source.
	if storedModel := source.storedModelIfPresent(); storedModel != "" {
		target.ModelStore().Set(storedModel)
		if err := target.ModelStore().Flush(); err != nil {
			return cleanupOnErr(err)
		}
	}
	if storedEffort := source.storedEffortIfPresent(); storedEffort != "" {
		target.EffortStore().Set(storedEffort)
		if err := target.EffortStore().Flush(); err != nil {
			return cleanupOnErr(err)
		}
	}

	// Ensure forked conversation never inherits an active turn marker.
	m.ClearTurnMarker(targetID)

	if err := target.MessageStore.Flush(true); err != nil {
		return cleanupOnErr(err)
	}
	if err := target.ActivityStore.FlushStrict(true); err != nil {
		return cleanupOnErr(err)
	}

	m.mu.RLock()
	enriched := m.enrichedMetaLocked(target)
	m.mu.RUnlock()
	return enriched, nil
}
