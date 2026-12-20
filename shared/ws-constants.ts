export const WS_ACTION = {
  CHECK_AUTH_STATUS: 'check_auth_status',
  INITIATE_AUTH: 'initiate_auth',
  SUBMIT_AUTH_CODE: 'submit_auth_code',
  CANCEL_AUTH: 'cancel_auth',
  REAUTHENTICATE: 'reauthenticate',
  LOGOUT: 'logout',
  REFRESH_PROVIDER_USAGE: 'refresh_provider_usage',
  SEND_CHAT_MESSAGE: 'send_chat_message',
  QUEUE_MESSAGE: 'queue_message',
  STEER_MESSAGE: 'steer_message',
  SUBMIT_STORY: 'submit_story',
  GET_MODEL: 'get_model',
  SET_MODEL: 'set_model',
  GET_EFFORT: 'get_effort',
  SET_EFFORT: 'set_effort',
  INTERRUPT_AGENT: 'interrupt_agent',
  SET_AGENT_MODE: 'set_agent_mode',
  /** Reply to an ask_user_prompt from the agent. */
  ANSWER_USER_QUESTION: 'answer_user_question',
  /** Reply to a confirm_action_prompt from the agent (yes/no). */
  CONFIRM_ACTION_RESPONSE: 'confirm_action_response',
  /** Reset the conversation: archives current messages and starts fresh. */
  RESET_CONVERSATION: 'reset_conversation',
} as const;

export const WS_EVENT = {
  AUTH_STATUS: 'auth_status',
  AUTH_URL_GENERATED: 'auth_url_generated',
  AUTH_DEVICE_CODE: 'auth_device_code',
  AUTH_MANUAL_TOKEN: 'auth_manual_token',
  AUTH_SUCCESS: 'auth_success',
  LOGOUT_OUTPUT: 'logout_output',
  LOGOUT_SUCCESS: 'logout_success',
  PROVIDER_USAGE_UPDATED: 'provider_usage_updated',
  ERROR: 'error',
  CONTROL_RESULT: 'control_result',
  MESSAGE: 'message',
  STREAM_START: 'stream_start',
  STREAM_CHUNK: 'stream_chunk',
  STREAM_END: 'stream_end',
  STRUCTURED_OUTPUT: 'structured_output',
  QUEUE_UPDATED: 'queue_updated',
  MODEL_UPDATED: 'model_updated',
  EFFORT_UPDATED: 'effort_updated',
  REASONING_START: 'reasoning_start',
  REASONING_CHUNK: 'reasoning_chunk',
  REASONING_END: 'reasoning_end',
  THINKING_STEP: 'thinking_step',
  TOOL_CALL: 'tool_call',
  FILE_CREATED: 'file_created',
  ACTIVITY_SNAPSHOT: 'activity_snapshot',
  ACTIVITY_APPENDED: 'activity_appended',
  ACTIVITY_UPDATED: 'activity_updated',
  TURN_PROGRESS: 'turn_progress',
  PLAYGROUND_CHANGED: 'playground_changed',
  AGENT_MODE_UPDATED: 'agent_mode_updated',
  /** Agent is asking the operator a question: display an inline input card. */
  ASK_USER_PROMPT: 'ask_user_prompt',
  /** Agent needs a yes/no confirmation: display confirm card. */
  CONFIRM_ACTION_PROMPT: 'confirm_action_prompt',
  PROMPT_CLOSED: 'prompt_closed',
  CONVERSATIONS_UPDATED: 'conversations_updated',
  /** Agent sends a non-blocking notification/toast. */
  NOTIFY: 'notify',
  SET_TITLE: 'set_title',
  /** Conversation was reset: all clients should clear their message list and show a separator. */
  CONVERSATION_RESET: 'conversation_reset',
  /** Emitted to all sessions whenever a client connects or disconnects: carries active session count. */
  SESSIONS_UPDATED: 'sessions_updated',
  /** Sent to a client right after WS connect to identify which conversation this session is for. */
  CONVERSATION_ID: 'conversation_id',
  /** Conversation was deleted by another client or API caller. */
  CONVERSATION_DELETED: 'conversation_deleted',
} as const;

export const AUTH_STATUS = {
  AUTHENTICATED: 'authenticated',
  UNAUTHENTICATED: 'unauthenticated',
} as const;

export const ERROR_CODE = {
  NEED_AUTH: 'NEED_AUTH',
  AGENT_BUSY: 'AGENT_BUSY',
  BLOCKED: 'BLOCKED',
} as const;

export const WS_CLOSE = {
  ANOTHER_SESSION_ACTIVE: 4000,
  UNAUTHORIZED: 4001,
  SESSION_TAKEN_OVER: 4002,
} as const;
