package types

import (
	"bytes"
	"encoding/json"
)

// StoredStoryEntry represents one item in an activity's story timeline.
type StoredStoryEntry struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	Message   string `json:"message"`
	Timestamp string `json:"timestamp"`
	Details   string `json:"details,omitempty"`
	Command   string `json:"command,omitempty"`
	Path      string `json:"path,omitempty"`
}

// TokenUsage holds input and output token counts for a turn.
type TokenUsage struct {
	InputTokens  int `json:"inputTokens"`
	OutputTokens int `json:"outputTokens"`
}

// PlanStep represents a step in a live turn plan.
type PlanStep struct {
	Text   string `json:"text"`
	Status string `json:"status"` // "pending" | "in_progress" | "completed" | "cancelled"
}

// ToolActivity represents a tool execution item in turn progress.
type ToolActivity struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Status     string `json:"status"` // "running" | "completed" | "failed"
	Query      string `json:"query,omitempty"`
	Diff       string `json:"diff,omitempty"`
	Command    string `json:"command,omitempty"`
	Path       string `json:"path,omitempty"`
	Output     string `json:"output,omitempty"`
	ExitCode   *int   `json:"exitCode,omitempty"`
	DurationMs *int64 `json:"durationMs,omitempty"`
	ParentID   string `json:"parentId,omitempty"`
	Role       string `json:"role,omitempty"`
	Model      string `json:"model,omitempty"`
}

// TurnProgress tracks live plan steps and tool calls for an activity entry.
type TurnProgress struct {
	Plan  []PlanStep     `json:"plan"`
	Tools []ToolActivity `json:"tools"`
}

// StoredActivityEntry represents a persisted activity record in activity.json.
type StoredActivityEntry struct {
	ID        string             `json:"id"`
	CreatedAt string             `json:"created_at"`
	Story     []StoredStoryEntry `json:"story"`
	Progress  *TurnProgress      `json:"progress,omitempty"`
	Usage     *TokenUsage        `json:"usage,omitempty"`
}

// AttachmentMetadata describes an uploaded or reply-attached file.
type AttachmentMetadata struct {
	Caption          string `json:"caption,omitempty"`
	StoredFilename   string `json:"storedFilename"`
	OriginalFilename string `json:"originalFilename"`
	MediaType        string `json:"mediaType,omitempty"`
	Size             *int64 `json:"size,omitempty"`
	Kind             string `json:"kind"` // "image" | "document"
}

// FormOption is a selectable choice in a FormQuestion.
type FormOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// FormQuestion is a single structured question in an interactive form.
type FormQuestion struct {
	ID              string       `json:"id"`
	Header          string       `json:"header,omitempty"`
	Prompt          string       `json:"prompt"`
	Options         []FormOption `json:"options"`
	MultiSelect     bool         `json:"multiSelect"`
	AllowCustomText bool         `json:"allowCustomText"`
}

// PromptAnswer carries a client response to a question or confirmation prompt.
type PromptAnswer struct {
	Answer    *string    `json:"answer,omitempty"`
	Confirmed *bool      `json:"confirmed,omitempty"`
	Answers   [][]string `json:"answers,omitempty"`
	Skipped   *bool      `json:"skipped,omitempty"`
}

// PendingPrompt represents an active ask_user or confirm_action prompt exposed on /live and WS.
type PendingPrompt struct {
	PromptID       string         `json:"promptId"`
	QuestionID     string         `json:"questionId"`
	ConversationID string         `json:"conversationId,omitempty"`
	Kind           string         `json:"kind"` // "question" | "confirmation"
	Question       string         `json:"question,omitempty"`
	Placeholder    *string        `json:"placeholder,omitempty"`
	Suggestions    []string       `json:"suggestions,omitempty"`
	Questions      []FormQuestion `json:"questions,omitempty"`
	Message        string         `json:"message,omitempty"`
	ConfirmLabel   string         `json:"confirmLabel,omitempty"`
	CancelLabel    string         `json:"cancelLabel,omitempty"`
}

// UsageWindow describes one rate-limit or subscription window in ProviderUsageSnapshot.
type UsageWindow struct {
	// Later restrictions for this same duration. Only the active one is public.
	AfterReset       []UsageWindow `json:"-"`
	ID               string        `json:"id"`
	Label            string        `json:"label"`
	WindowSeconds    int64         `json:"window_seconds"`
	UsedPercent      float64       `json:"used_percent"`
	RemainingPercent float64       `json:"remaining_percent"`
	ResetsAt         *string       `json:"resets_at"`
	Status           string        `json:"status"` // "allowed" | "allowed_warning" | "rejected"
}

// UsageBalance describes prepaid credit balance in ProviderUsageSnapshot.
type UsageBalance struct {
	Currency    string   `json:"currency"` // "USD" | "CNY"
	Remaining   *float64 `json:"remaining"`
	Limit       *float64 `json:"limit"`
	Used        *float64 `json:"used"`
	Granted     *float64 `json:"granted"`
	ToppedUp    *float64 `json:"topped_up"`
	Unlimited   bool     `json:"unlimited"`
	IsFreeTier  bool     `json:"is_free_tier"`
	IsAvailable *bool    `json:"is_available,omitempty"`
	ResetsAt    *string  `json:"resets_at"`
}

// SessionUsageMetrics holds passive per-turn token and cost metrics.
type SessionUsageMetrics struct {
	InputTokens       int64    `json:"input_tokens"`
	OutputTokens      int64    `json:"output_tokens"`
	CachedInputTokens int64    `json:"cached_input_tokens"`
	TotalCostUSD      *float64 `json:"total_cost_usd"`
}

// ProviderUsageSnapshot matches shared/types.ts ProviderUsageSnapshot exactly.
type ProviderUsageSnapshot struct {
	SchemaVersion   int                  `json:"schema_version"`
	Kind            string               `json:"kind"` // "subscription" | "prepaid_balance" | "api_key_usage" | "status_only"
	Provider        string               `json:"provider"`
	Subprovider     *string              `json:"subprovider"`
	AuthMode        string               `json:"auth_mode"` // "oauth" | "api_key" | "unknown"
	PlanLabel       *string              `json:"plan_label"`
	Status          string               `json:"status"` // "healthy" | "warning" | "exhausted" | "auth_required" | "unknown"
	PrimaryWindowID *string              `json:"primary_window_id"`
	Windows         []UsageWindow        `json:"windows"`
	OverageStatus   *string              `json:"overage_status"`
	UsingOverage    bool                 `json:"using_overage"`
	Balance         *UsageBalance        `json:"balance"`
	SessionUsage    *SessionUsageMetrics `json:"session_usage"`
	QuotaError      *string              `json:"quota_error"`
	Source          string               `json:"source"`
	ObservedAt      string               `json:"observed_at"`
	Refreshable     bool                 `json:"refreshable"`
}

// DeliveryScopeResult is returned inside GET /api/agent/status?deliveryScope=true.
type DeliveryScopeResult struct {
	Accepted        bool   `json:"accepted"`
	ConversationID  string `json:"conversationId,omitempty"`
	StoreGeneration string `json:"storeGeneration,omitempty"`
	Error           string `json:"error,omitempty"`
}

// RuntimeStatusResponse matches GET /api/agent/status.
type RuntimeStatusResponse struct {
	Authenticated bool                   `json:"authenticated"`
	IsProcessing  bool                   `json:"isProcessing"`
	QueueCount    int                    `json:"queueCount"`
	LastError     string                 `json:"lastError,omitempty"`
	ProviderUsage *ProviderUsageSnapshot `json:"providerUsage"`
	DeliveryScope *DeliveryScopeResult   `json:"deliveryScope,omitempty"`
}

// FileCheckpoint represents a saved worktree checkpoint metadata item.
type FileCheckpoint struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"` // "turn" | "manual" | "restore"
	CreatedAt string `json:"createdAt"`
}

// CheckpointPreviewFile is a single file entry in CheckpointPreview.
type CheckpointPreviewFile struct {
	Path   string `json:"path"`
	Action string `json:"action"` // "delete" | "replace" | "recreate" | "blocked"
}

// CheckpointPreview is returned by POST /api/playgrounds/checkpoints with action="preview".
type CheckpointPreview struct {
	Revision string                  `json:"revision"`
	Files    []CheckpointPreviewFile `json:"files"`
}

// StoredApiRequestOutcome stores the admitted send outcome on a user message.
type StoredApiRequestOutcome struct {
	Accepted       bool   `json:"accepted"`
	MessageID      string `json:"messageId,omitempty"`
	ConversationID string `json:"conversationId,omitempty"`
	ResolvedPolicy string `json:"resolvedPolicy,omitempty"`
	Resolution     string `json:"resolution,omitempty"`
	FallbackReason string `json:"fallbackReason,omitempty"`
	ExecutionState string `json:"executionState,omitempty"`
	QueueCount     *int   `json:"queueCount,omitempty"`
	Error          string `json:"error,omitempty"`
	Reason         string `json:"reason,omitempty"`
}

// StoredApiRequest holds durable scheduled-delivery metadata on a StoredMessage.
type StoredApiRequest struct {
	ResponseFormat   json.RawMessage          `json:"responseFormat,omitempty"`
	StoreGeneration  string                   `json:"storeGeneration,omitempty"`
	Fingerprint      string                   `json:"fingerprint"`
	Text             string                   `json:"text"`
	ConversationID   string                   `json:"conversationId,omitempty"`
	BusyPolicy       string                   `json:"busyPolicy"`
	Images           []string                 `json:"images,omitempty"`
	QueueOrder       *int                     `json:"queueOrder,omitempty"`
	QueuedText       *string                  `json:"queuedText,omitempty"`
	QueuedPolicy     string                   `json:"queuedPolicy,omitempty"`
	QueuedFallback   bool                     `json:"queuedFallback,omitempty"`
	Outcome          *StoredApiRequestOutcome `json:"outcome,omitempty"`
	State            string                   `json:"state"` // "pending" | "running" | "completed" | "failed" | "outcome_unknown"
	ReplyMessageID   string                   `json:"replyMessageId,omitempty"`
	ReplyCommitEpoch string                   `json:"replyCommitEpoch,omitempty"`
	ReplyPublication any                      `json:"replyPublication,omitempty"` // bool(true) or string epoch UUID
}

// StoredMessage represents a persisted message in messages.json.
type StoredMessage struct {
	ID                  string               `json:"id"`
	Role                string               `json:"role"` // "user" | "assistant"
	Body                string               `json:"body"`
	CreatedAt           string               `json:"created_at"`
	StructuredOutput    any                  `json:"structuredOutput,omitempty"`
	Story               []StoredStoryEntry   `json:"story,omitempty"`
	Model               string               `json:"model,omitempty"`
	ActivityID          string               `json:"activityId,omitempty"`
	ImageURLs           []string             `json:"imageUrls,omitempty"`
	AttachmentFilenames []string             `json:"attachmentFilenames,omitempty"`
	Attachments         []AttachmentMetadata `json:"attachments,omitempty"`
	ApiRequest          *StoredApiRequest    `json:"apiRequest,omitempty"`
	ReplyRequestID      string               `json:"replyRequestId,omitempty"`
}

// UnmarshalJSON keeps structured numbers exact on reload and hydration.
// The receipt, visible body and structured value describe the same reply.
func (m *StoredMessage) UnmarshalJSON(data []byte) error {
	type storedMessage StoredMessage
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	return dec.Decode((*storedMessage)(m))
}

// PublicApiRequest omits internal reply-proof fields from StoredApiRequest.
type PublicApiRequest struct {
	ResponseFormat  json.RawMessage          `json:"responseFormat,omitempty"`
	StoreGeneration string                   `json:"storeGeneration,omitempty"`
	Fingerprint     string                   `json:"fingerprint"`
	Text            string                   `json:"text"`
	ConversationID  string                   `json:"conversationId,omitempty"`
	BusyPolicy      string                   `json:"busyPolicy"`
	Images          []string                 `json:"images,omitempty"`
	QueueOrder      *int                     `json:"queueOrder,omitempty"`
	QueuedText      *string                  `json:"queuedText,omitempty"`
	QueuedPolicy    string                   `json:"queuedPolicy,omitempty"`
	QueuedFallback  bool                     `json:"queuedFallback,omitempty"`
	Outcome         *StoredApiRequestOutcome `json:"outcome,omitempty"`
	State           string                   `json:"state"`
}

// PublicMessage is the wire representation returned by message endpoints and WS events.
type PublicMessage struct {
	ID                  string               `json:"id"`
	Role                string               `json:"role"`
	Body                string               `json:"body"`
	CreatedAt           string               `json:"created_at"`
	StructuredOutput    any                  `json:"structuredOutput,omitempty"`
	Story               []StoredStoryEntry   `json:"story,omitempty"`
	Model               string               `json:"model,omitempty"`
	ActivityID          string               `json:"activityId,omitempty"`
	Usage               *TokenUsage          `json:"usage,omitempty"`
	ImageURLs           []string             `json:"imageUrls,omitempty"`
	AttachmentFilenames []string             `json:"attachmentFilenames,omitempty"`
	Attachments         []AttachmentMetadata `json:"attachments,omitempty"`
	ApiRequest          *PublicApiRequest    `json:"apiRequest,omitempty"`
	RequestID           string               `json:"requestId,omitempty"`
}

// ToPublicMessage projects a StoredMessage into a PublicMessage, stripping internal proof fields.
func ToPublicMessage(m StoredMessage) PublicMessage {
	pub := PublicMessage{
		ID:                  m.ID,
		Role:                m.Role,
		Body:                m.Body,
		CreatedAt:           m.CreatedAt,
		StructuredOutput:    m.StructuredOutput,
		Story:               m.Story,
		Model:               m.Model,
		ActivityID:          m.ActivityID,
		ImageURLs:           m.ImageURLs,
		AttachmentFilenames: m.AttachmentFilenames,
		Attachments:         m.Attachments,
	}
	if m.ApiRequest != nil {
		pub.ApiRequest = &PublicApiRequest{
			ResponseFormat:  m.ApiRequest.ResponseFormat,
			StoreGeneration: m.ApiRequest.StoreGeneration,
			Fingerprint:     m.ApiRequest.Fingerprint,
			Text:            m.ApiRequest.Text,
			ConversationID:  m.ApiRequest.ConversationID,
			BusyPolicy:      m.ApiRequest.BusyPolicy,
			Images:          m.ApiRequest.Images,
			QueueOrder:      m.ApiRequest.QueueOrder,
			QueuedText:      m.ApiRequest.QueuedText,
			QueuedPolicy:    m.ApiRequest.QueuedPolicy,
			QueuedFallback:  m.ApiRequest.QueuedFallback,
			Outcome:         m.ApiRequest.Outcome,
			State:           m.ApiRequest.State,
		}
	}
	if m.Role == "assistant" && m.ReplyRequestID != "" {
		pub.RequestID = m.ReplyRequestID
	}
	return pub
}

// CommittedRequestState is returned by GET /api/conversations/:id/requests/:requestId.
type CommittedRequestState struct {
	RequestID      string  `json:"requestId"`
	ExecutionState string  `json:"executionState"`
	ReplyMessageID *string `json:"replyMessageId"`
}

// ConversationMeta represents conversation metadata stored in index.json and returned by /api/conversations.
type ConversationMeta struct {
	ID              string `json:"id"`
	Title           string `json:"title"`
	CreatedAt       string `json:"createdAt"`
	LastMessageAt   string `json:"lastMessageAt"`
	MessageCount    int    `json:"messageCount"`
	Readonly        bool   `json:"readonly"`
	System          bool   `json:"system"`
	HiddenWhenEmpty bool   `json:"hiddenWhenEmpty"`
	IsProcessing    *bool  `json:"isProcessing,omitempty"`
	WaitingForInput bool   `json:"waitingForInput,omitempty"`
}
