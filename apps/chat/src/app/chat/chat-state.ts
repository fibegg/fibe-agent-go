import type { AttachmentMetadata, PendingPrompt, ProviderUsageSnapshot, StoredActivityEntry } from '@shared/types';
import { detectProviderFailure, isProviderAuthFailureMessage } from '@shared/provider-auth-errors';
import { translate, type TranslationKey } from '../i18n';

export type { StoredStoryEntry, StoredActivityEntry } from '@shared/types';
export { WS_CLOSE } from '@shared/ws-constants';

export const CHAT_STATES = {
  INITIALIZING: 'INITIALIZING',
  AGENT_OFFLINE: 'AGENT_OFFLINE',
  UNAUTHENTICATED: 'UNAUTHENTICATED',
  AUTH_PENDING: 'AUTH_PENDING',
  AUTHENTICATED: 'AUTHENTICATED',
  AWAITING_RESPONSE: 'AWAITING_RESPONSE',
  LOGGING_OUT: 'LOGGING_OUT',
  ERROR: 'ERROR',
} as const;

export type ChatState = (typeof CHAT_STATES)[keyof typeof CHAT_STATES];

export const STATE_LABELS: Record<ChatState, string> = {
  [CHAT_STATES.INITIALIZING]: 'Connecting…',
  [CHAT_STATES.AGENT_OFFLINE]: 'Agent offline',
  [CHAT_STATES.UNAUTHENTICATED]: 'Authentication required',
  [CHAT_STATES.AUTH_PENDING]: 'Authentication in progress…',
  [CHAT_STATES.AUTHENTICATED]: 'Ready',
  [CHAT_STATES.AWAITING_RESPONSE]: 'Working…',
  [CHAT_STATES.LOGGING_OUT]: 'Logging out…',
  [CHAT_STATES.ERROR]: 'Error',
};

export const STATE_LABEL_KEYS: Record<ChatState, TranslationKey> = {
  [CHAT_STATES.INITIALIZING]: 'chat.state.connecting',
  [CHAT_STATES.AGENT_OFFLINE]: 'chat.state.agentOffline',
  [CHAT_STATES.UNAUTHENTICATED]: 'chat.state.authRequired',
  [CHAT_STATES.AUTH_PENDING]: 'chat.state.authPending',
  [CHAT_STATES.AUTHENTICATED]: 'chat.state.ready',
  [CHAT_STATES.AWAITING_RESPONSE]: 'chat.state.working',
  [CHAT_STATES.LOGGING_OUT]: 'chat.state.loggingOut',
  [CHAT_STATES.ERROR]: 'chat.state.error',
};

export const CHAT_INPUT_PLACEHOLDER = {
  AUTH_REQUIRED: 'Authenticate to start chatting…',
  READY: 'Talk to Fibe…',
  WORKING: 'Queue a message…',
} as const;

export function getChatInputPlaceholder(state: ChatState): string {
  if (state === CHAT_STATES.AWAITING_RESPONSE)
    return translate('chat.input.working');
  if (state === CHAT_STATES.AUTHENTICATED) return translate('chat.input.ready');
  return translate('chat.input.authRequired');
}

export function getChatInputPlaceholderWithT(
  state: ChatState,
  t: (key: TranslationKey) => string,
): string {
  if (state === CHAT_STATES.AWAITING_RESPONSE) return t('chat.input.working');
  if (state === CHAT_STATES.AUTHENTICATED) return t('chat.input.ready');
  return t('chat.input.authRequired');
}

export function getChatStateLabel(
  state: ChatState,
  t: (key: TranslationKey) => string,
): string {
  return t(STATE_LABEL_KEYS[state] ?? 'chat.state.error');
}

export const RESPONSE_TIMEOUT_MS = 600_000;
export const RECONNECT_INTERVAL_MS = 500;

export const ERROR_MESSAGES_NO_RETRY: ReadonlySet<string> = new Set([
  'Another session is already active',
  'Your session was taken over by another client',
]);

export const ERROR_MESSAGE_MAX_DISPLAY_LENGTH = 280;

export function truncateError(
  message: string | null,
  maxLen = ERROR_MESSAGE_MAX_DISPLAY_LENGTH,
): string {
  if (!message) return '';
  if (message.length <= maxLen) return message;
  return message.slice(0, maxLen).trim() + '...';
}

export function providerIssue(message: string | null) {
  if (!message) return;
  if (message === 'NEED_AUTH' || isProviderAuthFailureMessage(message)) return 'auth';
  const kind = detectProviderFailure(message)?.kind;
  if (kind === 'rate_limit' || kind === 'quota') return 'limit';
  if (kind === 'auth' || kind === 'missing_credentials') return 'auth';
  return;
}

export function isRetryableError(errorMessage: string | null): boolean {
  if (providerIssue(errorMessage)) return false;
  return !!errorMessage && !ERROR_MESSAGES_NO_RETRY.has(errorMessage);
}

export interface QueuedMessage {
  id: string;
  messageId?: string;
  text: string;
  policy: 'queue' | 'steer';
  canSteer?: boolean;
  imageUrls?: string[];
  attachmentFilenames?: string[];
}

export interface ServerMessage {
  type: string;
  queue?: QueuedMessage[];
  removedMessageId?: string;
  streamId?: string;
  revision?: number;
  status?: string;
  isProcessing?: boolean;
  url?: string;
  code?: string;
  message?: string;
  accepted?: boolean;
  reason?: string;
  error?: string;
  action?: string;
  conversationId?: string;
  role?: string;
  body?: string;
  created_at?: string;
  text?: string;
  model?: string;
  effort?: string;
  imageUrls?: string[];
  attachmentFilenames?: string[];
  attachments?: AttachmentMetadata[];
  id?: string;
  title?: string;
  mode?: string;
  details?: string;
  timestamp?: string;
  startedAt?: string | null;
  name?: string;
  path?: string;
  summary?: string;
  kind?: 'file_created' | 'tool_call';
  command?: string;
  activity?: StoredActivityEntry[];
  entry?: StoredActivityEntry;
  activityId?: string;
  progress?: StoredActivityEntry['progress'];
  count?: number;
  usage?: { inputTokens: number; outputTokens: number };
  providerUsage?: ProviderUsageSnapshot | null;
  questionId?: string;
  promptId?: string;
  pendingPrompts?: PendingPrompt[];
  suggestions?: string[];
  questions?: import('@shared/types').FormQuestion[];
  statusCode?: number;
  question?: string;
  placeholder?: string;
  confirmLabel?: string;
  cancelLabel?: string;
  messageId?: string;
  level?: string;
  /** Live snapshot: the running reply so far. */
  streamText?: string;
  /** Set by the client on a stream_end whose turn this tab did not see in full. */
  resumed?: boolean;
  /** Included in the conversation_reset event payload. */
  resetAt?: string;
  /** True if any active session is currently processing a request (sessions_updated event). */
  anyProcessing?: boolean;
}
