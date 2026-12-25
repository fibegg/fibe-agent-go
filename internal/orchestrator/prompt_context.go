package orchestrator

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/fibegg/fibe-agent-go/internal/logger"
	"github.com/fibegg/fibe-agent-go/internal/playgrounds"
	"github.com/fibegg/fibe-agent-go/internal/uploads"
)

const (
	// MaxHistoryMessages is the maximum number of prior messages injected when a strategy lacks native sessions.
	MaxHistoryMessages = 50
	// MaxHistoryChars caps the total characters in the injected conversation history block.
	MaxHistoryChars = 30_000
	// MaxHistoryBodyChars caps each individual history message body before truncating with U+2026.
	MaxHistoryBodyChars = 2000

	// RemoteFileDeliveryInstruction is appended to every provider's system prompt so files are
	// delivered via the built-in attach_file tool rather than unreachable local/container URLs.
	RemoteFileDeliveryInstruction = "FIBE chat runs on a different device from your workspace. " +
		"Never send local links in replies, Markdown, images or widgets. This includes file:// and sandbox: URLs, absolute or relative filesystem links, localhost, loopback and container-only URLs. " +
		"To deliver a file, save it in the workspace and call the built-in attach_file tool with its relative path. Only say it is attached after the tool succeeds. " +
		"If a file cannot be attached, explain that. For web links use a real HTTP(S) URL reachable by the user. Never invent a public URL or publish a private file just to get a link. " +
		"When discussing source files you may mention a repository-relative path as inline code."
)

var atPathPattern = regexp.MustCompile(`@([^\s@]+)`)

// HistoryMessage holds a role and body pair for non-native conversation history injection.
type HistoryMessage struct {
	Role string
	Body string
}

// PlaygroundsReader is the subset of playgrounds.PlaygroundsService used to resolve @file/@folder mentions.
type PlaygroundsReader interface {
	GetFileContent(ctx context.Context, relPath string) (string, error)
	GetFolderFileContents(ctx context.Context, relPath string) ([]playgrounds.FileContentEntry, error)
}

// ChatPromptContext builds provider prompts with mode hints, bounded history, @file references,
// uploaded images (with OCR/metadata), voice recordings, and file attachments.
type ChatPromptContext struct {
	log         *logger.Logger
	uploads     *uploads.UploadsService
	playgrounds PlaygroundsReader
}

// NewChatPromptContext creates a ChatPromptContext wired to UploadsService and PlaygroundsReader.
func NewChatPromptContext(uploadsSvc *uploads.UploadsService, playgroundsSvc PlaygroundsReader) *ChatPromptContext {
	return &ChatPromptContext{
		log:         logger.New("ChatPromptContextService"),
		uploads:     uploadsSvc,
		playgrounds: playgroundsSvc,
	}
}

// InjectModeHint prepends "[MODE]<mode>[/MODE]\n" on primary turns (never on steerAgent calls).
func (c *ChatPromptContext) InjectModeHint(text, mode string) string {
	if mode == "" {
		return text
	}
	return "[MODE]" + mode + "[/MODE]\n" + text
}

// BuildSystemPrompt combines baseSystemPrompt (if non-empty) with the mandatory remote-device
// file delivery instruction paragraph.
func BuildSystemPrompt(baseSystemPrompt string) string {
	trimmed := strings.TrimSpace(baseSystemPrompt)
	if trimmed == "" {
		return RemoteFileDeliveryInstruction
	}
	return trimmed + "\n\n" + RemoteFileDeliveryInstruction
}

// BuildHistoryContext formats up to 50 prior messages (each body truncated at 2000 runes with "…",
// total capped at 30,000 runes, the newest ones first) for providers without native session continuity.
func (c *ChatPromptContext) BuildHistoryContext(messages []HistoryMessage) string {
	if len(messages) == 0 {
		return ""
	}
	recent := messages
	if len(recent) > MaxHistoryMessages {
		recent = recent[len(recent)-MaxHistoryMessages:]
	}

	lines := make([]string, 0, len(recent))
	totalChars := 0
	for _, msg := range slices.Backward(recent) {
		role := "Assistant"
		if msg.Role == "user" {
			role = "User"
		}
		body := msg.Body
		bodyRunes := []rune(body)
		if len(bodyRunes) > MaxHistoryBodyChars {
			body = string(bodyRunes[:MaxHistoryBodyChars]) + "…"
		}
		line := role + ": " + body
		lineLen := len([]rune(line))
		if totalChars+lineLen > MaxHistoryChars {
			break
		}
		lines = append(lines, line)
		totalChars += lineLen
	}
	if len(lines) == 0 {
		return ""
	}
	slices.Reverse(lines)
	return fmt.Sprintf(
		"\n\n[Conversation History: %d prior messages]\n%s\n[End of Conversation History]\n\n",
		len(lines),
		strings.Join(lines, "\n"),
	)
}

// BuildFileContext resolves deduplicated @file / @folder mentions in text via PlaygroundsReader.
func (c *ChatPromptContext) BuildFileContext(ctx context.Context, text string) string {
	if c.playgrounds == nil || text == "" {
		return ""
	}
	matches := atPathPattern.FindAllStringSubmatch(text, -1)
	if len(matches) == 0 {
		return ""
	}
	seen := make(map[string]struct{}, len(matches))
	atPaths := make([]string, 0, len(matches))
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		p := m[1]
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		atPaths = append(atPaths, p)
	}
	if len(atPaths) == 0 {
		return ""
	}

	blocks := make([]string, 0, len(atPaths))
	for _, relPath := range atPaths {
		content, err := c.playgrounds.GetFileContent(ctx, relPath)
		if err == nil {
			blocks = append(blocks, fmt.Sprintf("--- %s ---\n%s\n---", relPath, content))
			continue
		}
		files, folderErr := c.playgrounds.GetFolderFileContents(ctx, relPath)
		if folderErr == nil {
			for _, f := range files {
				blocks = append(blocks, fmt.Sprintf("--- %s ---\n%s\n---", f.Path, f.Content))
			}
			continue
		}
		c.log.Warn("Playground file or folder not found: " + relPath)
	}
	if len(blocks) == 0 {
		return ""
	}
	return "\n\nThe user referenced the following playground file(s)/folder(s). Contents:\n\n" +
		strings.Join(blocks, "\n\n") + "\n\n"
}

// BuildFullPrompt concatenates historyContext, fileContext, imageContext, voiceContext,
// attachmentContext, and the user prompt in exact contract order.
func (c *ChatPromptContext) BuildFullPrompt(
	ctx context.Context,
	text string,
	imageURLs []string,
	audioFilename string,
	attachmentFilenames []string,
	historyMessages []HistoryMessage,
	conversationID string,
) string {
	if ctx == nil {
		ctx = context.Background()
	}
	historyContext := c.BuildHistoryContext(historyMessages)
	var imageContext, voiceContext, attachmentContext string
	if c.uploads != nil {
		imageContext, voiceContext, attachmentContext = c.uploads.ResolvePromptAttachments(
			ctx,
			imageURLs,
			audioFilename,
			attachmentFilenames,
			conversationID,
		)
	}
	fileContext := c.BuildFileContext(ctx, text)
	combined := historyContext + fileContext + imageContext + voiceContext + attachmentContext + "\n" + text
	return strings.TrimSpace(combined)
}
