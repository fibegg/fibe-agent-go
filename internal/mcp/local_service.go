package mcp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/browser"
	"github.com/fibegg/fibe-agent-go/internal/logger"
	"github.com/fibegg/fibe-agent-go/internal/provider"
	"github.com/fibegg/fibe-agent-go/internal/types"
	"github.com/google/uuid"
)

// AttachFileFunc handles attach_file tool invocations for an active conversation reply.
type AttachFileFunc func(ctx context.Context, conversationID, path, caption string) (any, error)

// LocalMCPConfig configures hooks and timeouts for LocalMCPService.
type LocalMCPConfig struct {
	// AskTimeout overrides ASK_USER_TIMEOUT_MS / DefaultAskTimeout when > 0.
	AskTimeout time.Duration
	// ModeGetter returns the current conversation/agent mode display string.
	ModeGetter func() string
	// ModeSetter persists a new agent mode and returns the canonical display label (or "" on failure).
	// When set, ModeSetter is expected to handle persistence and mode broadcast (matching Orchestrator.setAgentMode).
	ModeSetter func(mode string) string
	// TitleSetter optionally persists a new conversation title on set_title tool calls.
	TitleSetter func(conversationID, title string)
	// AttachFile is a service-level fallback attach_file handler used when no per-turn binding is active.
	AttachFile AttachFileFunc
	// HasListener reports whether an interactive WebSocket client is currently listening on conversationID.
	HasListener func(conversationID string) bool
	// IsProcessing reports whether conversationID currently has an active processing turn (for mobile push on prompt close).
	IsProcessing func(conversationID string) bool
	// OnEvent receives outbound WS events emitted by local tools and prompt lifecycle transitions.
	OnEvent func(event OutboundEvent)
	// OnNotify is an optional hook invoked on notify tool calls (e.g. for mobile push).
	OnNotify func(conversationID, message, level string)
	// OnMobilePush is an optional hook invoked for prompt mobile push transitions
	// ("input_needed", "approval_needed", "working", "idle").
	OnMobilePush func(kind, conversationID string)
}

type promptResult struct {
	value any
	err   error
}

type promptPush struct {
	kind   string
	openID string // empty for an idle/working transition
}

type pendingEntry struct {
	seq      uint64
	prompt   types.PendingPrompt
	resultCh chan promptResult
	timer    *time.Timer
}

type turnAttachmentBinding struct {
	id     uint64
	attach func(ctx context.Context, path, caption string) (any, error)
}

type eventSubscriber struct {
	id uint64
	fn func(OutboundEvent)
}

// LocalMCPService executes the 7 fibe-agent-local runtime MCP tools, manages interactive
// ask_user / confirm_action prompts, and feeds StreamingCallbacks.AskQuestions.
type LocalMCPService struct {
	Browser    *browser.Manager
	log        *logger.Logger
	askTimeout time.Duration

	mu              sync.Mutex
	nextSeq         uint64
	pending         map[string]*pendingEntry
	promptPushes    map[string][]promptPush
	attachmentTurns map[string]*turnAttachmentBinding
	subscribers     []eventSubscriber
	fallbackMode    string
	modeGetter      func() string
	modeSetter      func(mode string) string
	titleSetter     func(conversationID, title string)
	attachFileHook  AttachFileFunc
	hasListener     func(conversationID string) bool
	isProcessing    func(conversationID string) bool
	onNotify        func(conversationID, message, level string)
	onMobilePush    func(kind, conversationID string)
}

// NewLocalMCPService creates a LocalMCPService with optional configuration.
func NewLocalMCPService(cfgs ...LocalMCPConfig) *LocalMCPService {
	var cfg LocalMCPConfig
	if len(cfgs) > 0 {
		cfg = cfgs[0]
	}

	timeout := cfg.AskTimeout
	if timeout <= 0 {
		if raw := strings.TrimSpace(os.Getenv("ASK_USER_TIMEOUT_MS")); raw != "" {
			if ms, err := strconv.Atoi(raw); err == nil && ms > 0 {
				timeout = time.Duration(ms) * time.Millisecond
			}
		}
	}
	if timeout <= 0 {
		timeout = DefaultAskTimeout
	}

	svc := &LocalMCPService{
		log:             logger.New("LocalMcpService"),
		askTimeout:      timeout,
		pending:         make(map[string]*pendingEntry),
		promptPushes:    make(map[string][]promptPush),
		attachmentTurns: make(map[string]*turnAttachmentBinding),
		fallbackMode:    types.DefaultAgentMode,
		modeGetter:      cfg.ModeGetter,
		modeSetter:      cfg.ModeSetter,
		titleSetter:     cfg.TitleSetter,
		attachFileHook:  cfg.AttachFile,
		hasListener:     cfg.HasListener,
		isProcessing:    cfg.IsProcessing,
		onNotify:        cfg.OnNotify,
		onMobilePush:    cfg.OnMobilePush,
	}
	if cfg.OnEvent != nil {
		svc.Subscribe(cfg.OnEvent)
	}
	return svc
}

// Subscribe registers a listener for outbound events and returns an idempotent unsubscribe function.
func (s *LocalMCPService) Subscribe(fn func(OutboundEvent)) func() {
	if fn == nil {
		return func() {}
	}
	s.mu.Lock()
	s.nextSeq++
	id := s.nextSeq
	s.subscribers = append(s.subscribers, eventSubscriber{id: id, fn: fn})
	s.mu.Unlock()

	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		for i, sub := range s.subscribers {
			if sub.id == id {
				s.subscribers = append(s.subscribers[:i], s.subscribers[i+1:]...)
				break
			}
		}
	}
}

// RegisterModeAccessors wires external agent mode get/set hooks (matching LocalMcpService.registerModeAccessors).
func (s *LocalMCPService) RegisterModeAccessors(getter func() string, setter func(mode string) string) {
	s.mu.Lock()
	s.modeGetter = getter
	s.modeSetter = setter
	s.mu.Unlock()
}

// SetHasListener sets the callback used to determine if a conversation has a connected interactive UI client.
func (s *LocalMCPService) SetHasListener(fn func(conversationID string) bool) {
	s.mu.Lock()
	s.hasListener = fn
	s.mu.Unlock()
}

// SetAttachFileFunc sets the service-level attach_file handler.
func (s *LocalMCPService) SetAttachFileFunc(fn AttachFileFunc) {
	s.mu.Lock()
	s.attachFileHook = fn
	s.mu.Unlock()
}

// SetTitleSetter sets the callback invoked when set_title updates a conversation title.
func (s *LocalMCPService) SetTitleSetter(fn func(conversationID, title string)) {
	s.mu.Lock()
	s.titleSetter = fn
	s.mu.Unlock()
}

// SetOnNotify sets the hook invoked when the notify tool runs.
func (s *LocalMCPService) SetOnNotify(fn func(conversationID, message, level string)) {
	s.mu.Lock()
	s.onNotify = fn
	s.mu.Unlock()
}

// SetOnMobilePush sets the hook invoked for mobile push notifications on prompt open/close.
func (s *LocalMCPService) SetOnMobilePush(fn func(kind, conversationID string)) {
	s.mu.Lock()
	s.onMobilePush = fn
	s.mu.Unlock()
}

// SetIsProcessing sets the callback used to determine whether a conversation is processing when a prompt closes.
func (s *LocalMCPService) SetIsProcessing(fn func(conversationID string) bool) {
	s.mu.Lock()
	s.isProcessing = fn
	s.mu.Unlock()
}

// BindAttachments binds an active reply attachment handler for one conversation turn.
// Returns an error if a reply is already bound for conversationID, and an idempotent unbind closure.
func (s *LocalMCPService) BindAttachments(
	conversationID string,
	attach func(ctx context.Context, path, caption string) (any, error),
) (func(), error) {
	if attach == nil {
		return nil, errors.New("attach callback is required")
	}
	s.mu.Lock()
	if _, exists := s.attachmentTurns[conversationID]; exists {
		s.mu.Unlock()
		return nil, errors.New("A reply is already running")
	}
	s.nextSeq++
	binding := &turnAttachmentBinding{
		id:     s.nextSeq,
		attach: attach,
	}
	s.attachmentTurns[conversationID] = binding
	s.mu.Unlock()

	return func() {
		s.mu.Lock()
		if cur, ok := s.attachmentTurns[conversationID]; ok && cur == binding {
			delete(s.attachmentTurns, conversationID)
		}
		s.mu.Unlock()
	}, nil
}

// GetServerLaunch returns the command, args, and env used to launch this binary as the stdio MCP server.
func (s *LocalMCPService) GetServerLaunch() LocalMCPLaunch {
	launch := ResolveLocalMCPLaunch()
	if s.Browser != nil {
		launch.Env["FIBE_MANAGED_BROWSER"] = "1"
	}
	return launch
}

// HandleToolCall executes one local runtime MCP tool call and wraps errors in LocalToolCallResponse.
func (s *LocalMCPService) HandleToolCall(ctx context.Context, req LocalToolCallRequest) LocalToolCallResponse {
	if ctx == nil {
		ctx = context.Background()
	}
	res, err := s.dispatch(ctx, req.Tool, req.Args, req.ConversationID)
	if err != nil {
		s.log.Warn(fmt.Sprintf("Local tool '%s' failed: %s", req.Tool, err.Error()))
		return LocalToolCallResponse{
			RequestID: req.RequestID,
			OK:        false,
			Error:     err.Error(),
		}
	}
	return LocalToolCallResponse{
		RequestID: req.RequestID,
		OK:        true,
		Result:    res,
	}
}

func (s *LocalMCPService) dispatch(
	ctx context.Context,
	tool string,
	args map[string]any,
	conversationID string,
) (any, error) {
	switch tool {
	case ToolAskUser:
		if args != nil {
			if rawQuestions, hasQuestions := args["questions"]; hasQuestions {
				questions := parseFormQuestionsArg(rawQuestions)
				if len(questions) == 0 || conversationID == "" {
					return nil, errors.New("Invalid or unscoped form")
				}
				return s.AskForm(ctx, questions, conversationID), nil
			}
		}
		question, _ := argString(args, "question")
		placeholder, _ := argString(args, "placeholder")
		var suggestions any
		if args != nil {
			suggestions = args["suggestions"]
		}
		return s.askUser(ctx, question, placeholder, conversationID, suggestions)

	case ToolConfirmAction:
		message, _ := argString(args, "message")
		confirmLabel, hasConfirm := argString(args, "confirmLabel")
		if !hasConfirm {
			confirmLabel = "Yes"
		}
		cancelLabel, hasCancel := argString(args, "cancelLabel")
		if !hasCancel {
			cancelLabel = "No"
		}
		return s.confirmAction(ctx, message, confirmLabel, cancelLabel, conversationID)

	case "browser_status", "browser_open", "browser_action", "browser_release", "browser_request_takeover":
		if s.Browser == nil {
			return nil, errors.New("browser unavailable")
		}
		return s.Browser.Call(ctx, conversationID, tool, args)
	case ToolAttachFile:
		return s.attachFile(ctx, conversationID, args)

	case ToolSetMode:
		return s.setMode(args)

	case ToolGetMode:
		return s.getMode(), nil

	case ToolNotify:
		return s.notify(conversationID, args), nil

	case ToolSetTitle:
		return s.setTitle(conversationID, args), nil

	default:
		return nil, fmt.Errorf("Unknown local tool: %s", tool)
	}
}

func (s *LocalMCPService) attachFile(ctx context.Context, conversationID string, args map[string]any) (any, error) {
	var (
		bound *turnAttachmentBinding
		hook  AttachFileFunc
	)
	if conversationID != "" {
		s.mu.Lock()
		bound = s.attachmentTurns[conversationID]
		hook = s.attachFileHook
		s.mu.Unlock()
	}
	if bound == nil && hook == nil {
		return nil, errors.New("No active reply for this conversation")
	}
	if args == nil {
		return nil, errors.New("Expected a workspace path and an optional caption")
	}
	pathVal, ok := args["path"].(string)
	if !ok {
		return nil, errors.New("Expected a workspace path and an optional caption")
	}
	var caption string
	if rawCap, exists := args["caption"]; exists && rawCap != nil {
		capStr, isStr := rawCap.(string)
		if !isStr {
			return nil, errors.New("Expected a workspace path and an optional caption")
		}
		caption = capStr
	}
	if bound != nil {
		return bound.attach(ctx, pathVal, caption)
	}
	return hook(ctx, conversationID, pathVal, caption)
}

func (s *LocalMCPService) setMode(args map[string]any) (any, error) {
	raw, _ := argString(args, "mode")
	canonical := types.ResolveAgentMode(raw)
	if canonical == "" {
		return nil, fmt.Errorf(`Invalid mode "%s". Valid values: exploring, casting, overseeing, build`, raw)
	}

	s.mu.Lock()
	setter := s.modeSetter
	if setter == nil {
		s.fallbackMode = canonical
	}
	s.mu.Unlock()

	if setter != nil {
		resolved := setter(raw)
		if resolved == "" {
			return nil, fmt.Errorf(`Failed to resolve mode "%s"`, raw)
		}
		return map[string]any{"ok": true, "mode": resolved}, nil
	}

	s.emit(OutboundEvent{
		Type: types.WSEventAgentModeUpdated,
		Data: map[string]any{"mode": canonical},
	})
	return map[string]any{"ok": true, "mode": canonical}, nil
}

func (s *LocalMCPService) getMode() map[string]any {
	s.mu.Lock()
	getter := s.modeGetter
	fallback := s.fallbackMode
	s.mu.Unlock()

	if getter != nil {
		if m := getter(); m != "" {
			return map[string]any{"mode": m}
		}
	}
	if fallback == "" {
		fallback = types.DefaultAgentMode
	}
	return map[string]any{"mode": fallback}
}

func (s *LocalMCPService) notify(conversationID string, args map[string]any) map[string]any {
	message, _ := argString(args, "message")
	level, hasLevel := argString(args, "level")
	if !hasLevel {
		level = "info"
	}

	data := map[string]any{
		"message": message,
		"level":   level,
	}
	if conversationID != "" {
		data["conversationId"] = conversationID
	}
	s.emit(OutboundEvent{
		Type: types.WSEventNotify,
		Data: data,
	})

	s.mu.Lock()
	onNotify := s.onNotify
	s.mu.Unlock()
	if onNotify != nil {
		onNotify(conversationID, message, level)
	}

	return map[string]any{"ok": true}
}

func (s *LocalMCPService) setTitle(conversationID string, args map[string]any) map[string]any {
	title, _ := argString(args, "title")

	s.mu.Lock()
	setter := s.titleSetter
	s.mu.Unlock()
	if setter != nil {
		setter(conversationID, title)
	}

	data := map[string]any{
		"title": title,
	}
	if conversationID != "" {
		data["conversationId"] = conversationID
	}
	s.emit(OutboundEvent{
		Type: types.WSEventSetTitle,
		Data: data,
	})
	s.emit(OutboundEvent{
		Type: types.WSEventConversationsUpdated,
		Data: map[string]any{},
	})

	return map[string]any{"ok": true}
}

func (s *LocalMCPService) askUser(
	ctx context.Context,
	question string,
	placeholder string,
	conversationID string,
	rawSuggestions any,
) (map[string]any, error) {
	if strings.TrimSpace(question) == "" {
		return nil, errors.New("ask_user: question must not be empty")
	}

	suggestions := sanitizeSuggestions(rawSuggestions)
	questionID := uuid.NewString()
	ph := placeholder
	prompt := types.PendingPrompt{
		PromptID:       questionID,
		QuestionID:     questionID,
		ConversationID: conversationID,
		Kind:           "question",
		Question:       question,
		Placeholder:    &ph,
		Suggestions:    suggestions,
	}

	entry := s.registerPending(prompt)
	s.emit(OutboundEvent{
		Type: types.WSEventAskUserPrompt,
		Data: promptToEventData(prompt),
	})
	s.notifyMobile(conversationID, promptPush{kind: "input_needed", openID: prompt.PromptID})

	res, err := s.awaitPending(ctx, entry, false)
	if err != nil {
		return nil, err
	}
	if m, ok := res.(map[string]any); ok {
		return m, nil
	}
	return map[string]any{"answer": fmt.Sprint(res)}, nil
}

func (s *LocalMCPService) confirmAction(
	ctx context.Context,
	message string,
	confirmLabel string,
	cancelLabel string,
	conversationID string,
) (map[string]any, error) {
	if strings.TrimSpace(message) == "" {
		return nil, errors.New("confirm_action: message must not be empty")
	}

	questionID := uuid.NewString()
	prompt := types.PendingPrompt{
		PromptID:       questionID,
		QuestionID:     questionID,
		ConversationID: conversationID,
		Kind:           "confirmation",
		Message:        message,
		ConfirmLabel:   confirmLabel,
		CancelLabel:    cancelLabel,
	}

	entry := s.registerPending(prompt)
	s.emit(OutboundEvent{
		Type: types.WSEventConfirmActionPrompt,
		Data: promptToEventData(prompt),
	})
	s.notifyMobile(conversationID, promptPush{kind: "approval_needed", openID: prompt.PromptID})

	res, err := s.awaitPending(ctx, entry, false)
	if err != nil {
		return nil, err
	}
	if m, ok := res.(map[string]any); ok {
		return m, nil
	}
	return map[string]any{"confirmed": false}, nil
}

// AskForm displays a structured multi-question form for conversationID and blocks until answered,
// skipped, cancelled, or timed out. Supports legacy single-line clients answering one question at a time.
func (s *LocalMCPService) AskForm(
	ctx context.Context,
	questions []types.FormQuestion,
	conversationID string,
) types.PromptAnswer {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(questions) == 0 || ctx.Err() != nil || conversationID == "" || conversationID == InboxConversationID {
		return skippedFormAnswer()
	}

	s.mu.Lock()
	hasListener := s.hasListener
	s.mu.Unlock()
	if hasListener != nil && !hasListener(conversationID) {
		return skippedFormAnswer()
	}

	questionID := uuid.NewString()
	emptyPlaceholder := ""
	clonedQuestions := cloneFormQuestions(questions)
	prompt := types.PendingPrompt{
		PromptID:       questionID,
		QuestionID:     questionID,
		ConversationID: conversationID,
		Kind:           "question",
		Question:       provider.FlatQuestion(clonedQuestions),
		Questions:      clonedQuestions,
		Placeholder:    &emptyPlaceholder,
	}

	entry := s.registerPending(prompt)
	s.emit(OutboundEvent{
		Type: types.WSEventAskUserPrompt,
		Data: promptToEventData(prompt),
	})
	s.notifyMobile(conversationID, promptPush{kind: "input_needed", openID: prompt.PromptID})

	val, err := s.awaitPending(ctx, entry, true)
	if err != nil {
		return skippedFormAnswer()
	}
	result, ok := val.(types.PromptAnswer)
	if !ok {
		return skippedFormAnswer()
	}
	if result.Skipped != nil && *result.Skipped {
		return skippedFormAnswer()
	}
	if len(result.Answers) > 0 && len(result.Answers) < len(clonedQuestions) {
		rest := s.AskForm(ctx, clonedQuestions[len(result.Answers):], conversationID)
		if len(rest.Answers) == 0 {
			return rest
		}
		combinedAnswers := make([][]string, 0, len(result.Answers)+len(rest.Answers))
		combinedAnswers = append(combinedAnswers, result.Answers...)
		combinedAnswers = append(combinedAnswers, rest.Answers...)
		combinedText := derefString(result.Answer) + "\n" + derefString(rest.Answer)
		return types.PromptAnswer{
			Answers: combinedAnswers,
			Answer:  &combinedText,
		}
	}
	return result
}

// AskProviderQuestions adapts AskForm to provider.StreamingCallbacks.AskQuestions.
// Returns (nil, nil) when skipped, unattended, cancelled, or timed out.
func (s *LocalMCPService) AskProviderQuestions(
	ctx context.Context,
	conversationID string,
	questions []types.FormQuestion,
) ([][]string, error) {
	if len(questions) == 0 {
		return nil, nil
	}
	reply := s.AskForm(ctx, questions, conversationID)
	if (reply.Skipped != nil && *reply.Skipped) || len(reply.Answers) == 0 {
		return nil, nil
	}
	return reply.Answers, nil
}

// PendingPrompts returns deep-copied snapshots of all active prompts visible to conversationID
// (prompts scoped to conversationID plus conversation-less prompts), ordered by creation time.
func (s *LocalMCPService) PendingPrompts(conversationID string) []types.PendingPrompt {
	s.mu.Lock()
	matched := make([]*pendingEntry, 0, len(s.pending))
	for _, entry := range s.pending {
		if entry.prompt.ConversationID == "" || entry.prompt.ConversationID == conversationID {
			matched = append(matched, entry)
		}
	}
	sort.Slice(matched, func(i, j int) bool {
		return matched[i].seq < matched[j].seq
	})
	out := make([]types.PendingPrompt, len(matched))
	for i, entry := range matched {
		out[i] = clonePendingPrompt(entry.prompt)
	}
	s.mu.Unlock()
	return out
}

// WaitingConversationIDs returns the set of conversation IDs that currently have at least one pending prompt.
func (s *LocalMCPService) WaitingConversationIDs() map[string]bool {
	s.mu.Lock()
	ids := make(map[string]bool)
	for _, entry := range s.pending {
		if entry.prompt.ConversationID != "" {
			ids[entry.prompt.ConversationID] = true
		}
	}
	s.mu.Unlock()
	return ids
}

// AnswerPrompt validates and resolves an active prompt by promptID.
// Returns ErrStalePrompt (HTTP 409) when the prompt is unknown, already closed, scoped to another
// conversation, or has a mismatched kind payload.
// Returns ErrInvalidAnswers (HTTP 400) when a structured question form receives invalid answers
// (leaving the prompt open so the client can resubmit).
func (s *LocalMCPService) AnswerPrompt(conversationID, promptID string, body types.PromptAnswer) error {
	s.mu.Lock()
	entry, ok := s.pending[promptID]
	if !ok || (conversationID != "" && entry.prompt.ConversationID != "" && entry.prompt.ConversationID != conversationID) {
		s.mu.Unlock()
		return ErrStalePrompt
	}

	var resolved any
	if entry.prompt.Kind == "question" && len(entry.prompt.Questions) > 0 {
		formRes := provider.FormReply(entry.prompt.Questions, body)
		if formRes == nil {
			s.mu.Unlock()
			return ErrInvalidAnswers
		}
		if formRes.Skipped {
			resolved = skippedFormAnswer()
		} else {
			ans := formRes.Answer
			resolved = types.PromptAnswer{
				Answers: formRes.Answers,
				Answer:  &ans,
			}
		}
	} else if entry.prompt.Kind == "question" {
		if body.Answer == nil {
			s.mu.Unlock()
			return ErrStalePrompt
		}
		resolved = map[string]any{"answer": *body.Answer}
	} else {
		if body.Confirmed == nil {
			s.mu.Unlock()
			return ErrStalePrompt
		}
		resolved = map[string]any{"confirmed": *body.Confirmed}
	}

	delete(s.pending, promptID)
	if entry.timer != nil {
		entry.timer.Stop()
	}
	prompt := entry.prompt
	stillWaiting := s.hasPendingForConversationLocked(prompt.ConversationID)
	s.mu.Unlock()

	s.emitPromptClosed(prompt, stillWaiting)
	deliverResult(entry.resultCh, promptResult{value: resolved})
	return nil
}

// CancelConversationPrompts cancels all in-flight prompts scoped to conversationID (e.g. on turn end,
// interrupt, or conversation reset), closing them and emitting prompt_closed events.
func (s *LocalMCPService) CancelConversationPrompts(conversationID string) {
	if conversationID == "" {
		return
	}
	s.mu.Lock()
	var cancelled []*pendingEntry
	for id, entry := range s.pending {
		if entry.prompt.ConversationID == conversationID {
			delete(s.pending, id)
			if entry.timer != nil {
				entry.timer.Stop()
			}
			cancelled = append(cancelled, entry)
		}
	}
	sort.Slice(cancelled, func(i, j int) bool {
		return cancelled[i].seq < cancelled[j].seq
	})
	s.mu.Unlock()

	for i, entry := range cancelled {
		stillWaiting := i < len(cancelled)-1
		s.emitPromptClosed(entry.prompt, stillWaiting)
		if entry.prompt.Kind == "question" && len(entry.prompt.Questions) > 0 {
			deliverResult(entry.resultCh, promptResult{value: skippedFormAnswer()})
		} else {
			deliverResult(entry.resultCh, promptResult{err: ErrPromptCancelled})
		}
	}
}

// Close terminates all pending prompts with ErrServerShuttingDown (matching onModuleDestroy cleanup).
func (s *LocalMCPService) Close() {
	s.mu.Lock()
	entries := make([]*pendingEntry, 0, len(s.pending))
	for id, entry := range s.pending {
		delete(s.pending, id)
		if entry.timer != nil {
			entry.timer.Stop()
		}
		entries = append(entries, entry)
	}
	s.mu.Unlock()

	for _, entry := range entries {
		deliverResult(entry.resultCh, promptResult{err: ErrServerShuttingDown})
	}
}

func (s *LocalMCPService) registerPending(prompt types.PendingPrompt) *pendingEntry {
	entry := &pendingEntry{
		prompt:   prompt,
		resultCh: make(chan promptResult, 1),
	}

	s.mu.Lock()
	s.nextSeq++
	entry.seq = s.nextSeq
	s.pending[prompt.PromptID] = entry
	entry.timer = time.AfterFunc(s.askTimeout, func() {
		s.timeoutPending(prompt.PromptID, entry)
	})
	s.mu.Unlock()

	return entry
}

func (s *LocalMCPService) timeoutPending(promptID string, entry *pendingEntry) {
	s.mu.Lock()
	cur, ok := s.pending[promptID]
	if !ok || cur != entry {
		s.mu.Unlock()
		return
	}
	delete(s.pending, promptID)
	prompt := entry.prompt
	stillWaiting := s.hasPendingForConversationLocked(prompt.ConversationID)
	s.mu.Unlock()

	s.emitPromptClosed(prompt, stillWaiting)
	deliverResult(entry.resultCh, promptResult{
		err: fmt.Errorf("Timed out waiting for operator reply (questionId=%s)", promptID),
	})
}

func (s *LocalMCPService) awaitPending(ctx context.Context, entry *pendingEntry, isForm bool) (any, error) {
	select {
	case res := <-entry.resultCh:
		return res.value, res.err
	case <-ctx.Done():
		s.mu.Lock()
		cur, stillPresent := s.pending[entry.prompt.PromptID]
		var stillWaiting bool
		if stillPresent && cur == entry {
			delete(s.pending, entry.prompt.PromptID)
			if entry.timer != nil {
				entry.timer.Stop()
			}
			stillWaiting = s.hasPendingForConversationLocked(entry.prompt.ConversationID)
		}
		s.mu.Unlock()

		if stillPresent && cur == entry {
			s.emitPromptClosed(entry.prompt, stillWaiting)
			if isForm {
				return skippedFormAnswer(), nil
			}
			return nil, ctx.Err()
		}
		// Another goroutine already resolved/closed this entry right before ctx.Done.
		select {
		case res := <-entry.resultCh:
			return res.value, res.err
		default:
			if isForm {
				return skippedFormAnswer(), nil
			}
			return nil, ctx.Err()
		}
	}
}

func (s *LocalMCPService) hasPendingForConversationLocked(conversationID string) bool {
	if conversationID == "" {
		return false
	}
	for _, entry := range s.pending {
		if entry.prompt.ConversationID == conversationID {
			return true
		}
	}
	return false
}

func (s *LocalMCPService) emitPromptClosed(prompt types.PendingPrompt, stillWaiting bool) {
	data := map[string]any{
		"promptId": prompt.PromptID,
	}
	if prompt.ConversationID != "" {
		data["conversationId"] = prompt.ConversationID
	}
	s.emit(OutboundEvent{
		Type: types.WSEventPromptClosed,
		Data: data,
	})
	if prompt.ConversationID != "" && !stillWaiting {
		s.mu.Lock()
		isProcessing := s.isProcessing
		s.mu.Unlock()
		kind := "idle"
		if isProcessing != nil && isProcessing(prompt.ConversationID) {
			kind = "working"
		}
		s.notifyMobile(prompt.ConversationID, promptPush{kind: kind})
	}
}

// Subscriptions and mobile callbacks may synchronously answer a question
// or open another. Recheck pending state after subscribers run, and let one
// caller drain each conversation without holding the service lock on hooks.
func (s *LocalMCPService) notifyMobile(conversationID string, update promptPush) {
	if conversationID == "" {
		return
	}
	s.mu.Lock()
	if s.onMobilePush == nil {
		s.mu.Unlock()
		return
	}
	pending := s.promptPushes[conversationID]
	s.promptPushes[conversationID] = append(pending, update)
	if len(pending) > 0 {
		s.mu.Unlock()
		return
	}
	for len(s.promptPushes[conversationID]) > 0 {
		next := s.promptPushes[conversationID][0]
		valid := s.pending[next.openID] != nil
		if next.openID == "" {
			valid = !s.hasPendingForConversationLocked(conversationID)
		}
		if fn := s.onMobilePush; valid && fn != nil {
			s.mu.Unlock()
			fn(next.kind, conversationID)
			s.mu.Lock()
		}
		s.promptPushes[conversationID] = s.promptPushes[conversationID][1:]
	}
	delete(s.promptPushes, conversationID)
	s.mu.Unlock()
}

func (s *LocalMCPService) emit(event OutboundEvent) {
	s.mu.Lock()
	subs := make([]func(OutboundEvent), len(s.subscribers))
	for i, sub := range s.subscribers {
		subs[i] = sub.fn
	}
	s.mu.Unlock()

	for _, fn := range subs {
		fn(event)
	}
}

func deliverResult(ch chan promptResult, res promptResult) {
	select {
	case ch <- res:
	default:
	}
}

func skippedFormAnswer() types.PromptAnswer {
	skipped := true
	empty := ""
	return types.PromptAnswer{
		Skipped: &skipped,
		Answer:  &empty,
	}
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func argString(args map[string]any, key string) (string, bool) {
	if args == nil {
		return "", false
	}
	v, ok := args[key]
	if !ok || v == nil {
		return "", false
	}
	if s, isStr := v.(string); isStr {
		return s, true
	}
	return fmt.Sprint(v), true
}

func sanitizeSuggestions(raw any) []string {
	var items []any
	switch v := raw.(type) {
	case []any:
		items = v
	case []string:
		items = make([]any, len(v))
		for i, s := range v {
			items[i] = s
		}
	default:
		return nil
	}
	if len(items) > 6 {
		items = items[:6]
	}
	seen := make(map[string]bool, len(items))
	var out []string
	for _, item := range items {
		s, ok := item.(string)
		if !ok {
			continue
		}
		trimmed := strings.TrimSpace(s)
		if trimmed == "" || len([]rune(s)) > 80 {
			continue
		}
		if seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		out = append(out, trimmed)
	}
	return out
}

func parseFormQuestionsArg(raw any) []types.FormQuestion {
	if typed, ok := raw.([]types.FormQuestion); ok {
		asAny := make([]any, len(typed))
		for i, q := range typed {
			opts := make([]any, len(q.Options))
			for j, o := range q.Options {
				opts[j] = map[string]any{
					"label":       o.Label,
					"description": o.Description,
				}
			}
			asAny[i] = map[string]any{
				"id":              q.ID,
				"header":          q.Header,
				"prompt":          q.Prompt,
				"options":         opts,
				"multiSelect":     q.MultiSelect,
				"allowCustomText": q.AllowCustomText,
			}
		}
		return provider.FormQuestions(asAny)
	}
	return provider.FormQuestions(raw)
}

func cloneFormQuestions(questions []types.FormQuestion) []types.FormQuestion {
	if questions == nil {
		return nil
	}
	out := make([]types.FormQuestion, len(questions))
	for i, q := range questions {
		out[i] = q
		if q.Options != nil {
			opts := make([]types.FormOption, len(q.Options))
			copy(opts, q.Options)
			out[i].Options = opts
		} else {
			out[i].Options = []types.FormOption{}
		}
	}
	return out
}

func clonePendingPrompt(p types.PendingPrompt) types.PendingPrompt {
	cp := p
	if p.Placeholder != nil {
		ph := *p.Placeholder
		cp.Placeholder = &ph
	}
	if p.Suggestions != nil {
		cp.Suggestions = make([]string, len(p.Suggestions))
		copy(cp.Suggestions, p.Suggestions)
	}
	if p.Questions != nil {
		cp.Questions = cloneFormQuestions(p.Questions)
	}
	return cp
}

func promptToEventData(p types.PendingPrompt) map[string]any {
	data := map[string]any{
		"promptId":   p.PromptID,
		"questionId": p.QuestionID,
		"kind":       p.Kind,
	}
	if p.ConversationID != "" {
		data["conversationId"] = p.ConversationID
	}
	if p.Kind == "question" {
		data["question"] = p.Question
		if p.Placeholder != nil {
			data["placeholder"] = *p.Placeholder
		} else {
			data["placeholder"] = ""
		}
		if len(p.Suggestions) > 0 {
			cp := make([]string, len(p.Suggestions))
			copy(cp, p.Suggestions)
			data["suggestions"] = cp
		}
		if len(p.Questions) > 0 {
			data["questions"] = cloneFormQuestions(p.Questions)
		}
	} else {
		data["message"] = p.Message
		data["confirmLabel"] = p.ConfirmLabel
		data["cancelLabel"] = p.CancelLabel
	}
	return data
}
