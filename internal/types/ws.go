package types

// Client -> Server WebSocket actions.
const (
	WSActionCheckAuthStatus       = "check_auth_status"
	WSActionInitiateAuth          = "initiate_auth"
	WSActionSubmitAuthCode        = "submit_auth_code"
	WSActionCancelAuth            = "cancel_auth"
	WSActionReauthenticate        = "reauthenticate"
	WSActionLogout                = "logout"
	WSActionRefreshProviderUsage  = "refresh_provider_usage"
	WSActionSendChatMessage       = "send_chat_message"
	WSActionQueueMessage          = "queue_message"
	WSActionSteerMessage          = "steer_message"
	WSActionSubmitStory           = "submit_story"
	WSActionGetModel              = "get_model"
	WSActionSetModel              = "set_model"
	WSActionGetEffort             = "get_effort"
	WSActionSetEffort             = "set_effort"
	WSActionInterruptAgent        = "interrupt_agent"
	WSActionSetAgentMode          = "set_agent_mode"
	WSActionAnswerUserQuestion    = "answer_user_question"
	WSActionConfirmActionResponse = "confirm_action_response"
	WSActionResetConversation     = "reset_conversation"
)

// Server -> Client WebSocket event types.
const (
	WSEventAuthStatus           = "auth_status"
	WSEventAuthURLGenerated     = "auth_url_generated"
	WSEventAuthDeviceCode       = "auth_device_code"
	WSEventAuthManualToken      = "auth_manual_token"
	WSEventAuthSuccess          = "auth_success"
	WSEventLogoutOutput         = "logout_output"
	WSEventLogoutSuccess        = "logout_success"
	WSEventProviderUsageUpdated = "provider_usage_updated"
	WSEventError                = "error"
	WSEventControlResult        = "control_result"
	WSEventMessage              = "message"
	WSEventStreamStart          = "stream_start"
	WSEventStreamChunk          = "stream_chunk"
	WSEventStreamEnd            = "stream_end"
	WSEventStructuredOutput     = "structured_output"
	WSEventQueueUpdated         = "queue_updated"
	WSEventModelUpdated         = "model_updated"
	WSEventEffortUpdated        = "effort_updated"
	WSEventReasoningStart       = "reasoning_start"
	WSEventReasoningChunk       = "reasoning_chunk"
	WSEventReasoningEnd         = "reasoning_end"
	WSEventThinkingStep         = "thinking_step"
	WSEventToolCall             = "tool_call"
	WSEventFileCreated          = "file_created"
	WSEventActivitySnapshot     = "activity_snapshot"
	WSEventActivityAppended     = "activity_appended"
	WSEventActivityUpdated      = "activity_updated"
	WSEventTurnProgress         = "turn_progress"
	WSEventPlaygroundChanged    = "playground_changed"
	WSEventAgentModeUpdated     = "agent_mode_updated"
	WSEventAskUserPrompt        = "ask_user_prompt"
	WSEventConfirmActionPrompt  = "confirm_action_prompt"
	WSEventPromptClosed         = "prompt_closed"
	WSEventConversationsUpdated = "conversations_updated"
	WSEventNotify               = "notify"
	WSEventSetTitle             = "set_title"
	WSEventConversationReset    = "conversation_reset"
	WSEventSessionsUpdated      = "sessions_updated"
	WSEventConversationID       = "conversation_id"
	WSEventConversationDeleted  = "conversation_deleted"
)

// Auth status values.
const (
	AuthStatusAuthenticated   = "authenticated"
	AuthStatusUnauthenticated = "unauthenticated"
)

// Error codes.
const (
	ErrorCodeNeedAuth  = "NEED_AUTH"
	ErrorCodeAgentBusy = "AGENT_BUSY"
	ErrorCodeBlocked   = "BLOCKED"
)

// WebSocket close codes.
const (
	WSCloseAnotherSessionActive = 4000
	WSCloseUnauthorized         = 4001
	WSCloseSessionTakenOver     = 4002
	WSCloseUnknownConversation  = 4004
)
