import { useCallback, useEffect, useRef, useState } from 'react';
import { useNavigate } from 'react-router-dom';
import type { ProviderUsageSnapshot } from '@shared/types';
import { WS_ACTION, WS_EVENT } from '@shared/ws-constants';
import {
  apiRequest,
  clearToken,
  getAuthTokenForRequest,
  getWsUrl,
  isAuthenticated,
} from '../api-url';
import {
  CHAT_STATES,
  providerIssue,
  RESPONSE_TIMEOUT_MS,
  RECONNECT_INTERVAL_MS,
  WS_CLOSE,
  type ChatState,
  type ServerMessage,
  type StoredActivityEntry,
} from './chat-state';
import type { ThinkingStep } from './thinking-types';
import type { ToolOrFileEvent } from './thinking-types';
import { useStableRef } from '../hooks/use-stable-ref';
import { useChatAuth, type AuthModalState } from './use-chat-auth';

const AUTO_AUTH_SUCCESS_EVENT = 'fibe:auto-auth-success';

function failureMessage(event: ServerMessage, fallback: string) {
  if (event.code === 'NEED_AUTH' || event.error === 'NEED_AUTH') return 'NEED_AUTH';
  if (event.statusCode === 429) return 'HTTP 429 rate limited';
  return fallback;
}

export interface UseChatWebSocketResult {
  state: ChatState;
  agentMode: string;
  errorMessage: string | null;
  authModal: AuthModalState;
  sessionActivity: StoredActivityEntry[];
  sessionCount: number;
  anyProcessing: boolean;
  providerUsage: ProviderUsageSnapshot | null;
  refreshingProviderUsage: boolean;
  refreshProviderUsage: () => void;
  send: (msg: Record<string, unknown>) => void;
  reconnect: () => void;
  startAuth: () => void;
  reauthenticate: () => void;
  logout: () => void;
  cancelAuth: () => void;
  submitAuthCode: (code: string) => void;
  dismissError: () => void;
  interruptAgent: () => void;
  setState: React.Dispatch<React.SetStateAction<ChatState>>;
  setErrorMessage: React.Dispatch<React.SetStateAction<string | null>>;
  setAuthModal: React.Dispatch<React.SetStateAction<AuthModalState>>;
}

export interface ThinkingCallbacks {
  onStreamStartData?: (data: { model?: string }) => void;
  onReasoningStart?: () => void;
  onReasoningChunk?: (text: string) => void;
  onReasoningEnd?: () => void;
  onThinkingStep?: (step: ThinkingStep) => void;
  onToolOrFile?: (event: ToolOrFileEvent) => void;
}

export function useChatWebSocket(
  onMessage?: (data: ServerMessage) => void,
  onStreamChunk?: (text: string) => void,
  onStreamStart?: (data?: { model?: string; startedAt?: string }) => void,
  onStreamEnd?: (
    usage?: { inputTokens: number; outputTokens: number },
    model?: string,
    reply?: ServerMessage,
  ) => void,
  thinkingCallbacks?: ThinkingCallbacks,
  onPlaygroundChanged?: () => void,
  onLocalToolEvent?: (data: ServerMessage) => void,
  onConversationReset?: (resetAt: string) => void,
  conversationId = 'default',
  onStreamAbort?: () => void,
  onConversationDeleted?: (conversationId: string) => void,
  onProcessingState?: (data: {
    isProcessing: boolean;
    startedAt: string | null;
  }) => void,
): UseChatWebSocketResult {
  const navigate = useNavigate();
  const [state, setState] = useState<ChatState>(CHAT_STATES.INITIALIZING);
  const [agentMode, setAgentMode] = useState<string>('Exploring...');
  const [errorMessage, setErrorMessage] = useState<string | null>(null);
  const [sessionActivity, setSessionActivity] = useState<StoredActivityEntry[]>(
    [],
  );
  const [sessionCount, setSessionCount] = useState<number>(1);
  const [anyProcessing, setAnyProcessing] = useState<boolean>(false);

  const [providerUsage, setProviderUsage] = useState<ProviderUsageSnapshot | null>(null);
  const [refreshingProviderUsage, setRefreshingProviderUsage] = useState(false);
  const providerUsageTimer = useRef<ReturnType<typeof setTimeout> | null>(null);
  const wsRef = useRef<WebSocket | null>(null);
  const reconnectTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const responseTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const offlineTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const messageQueueRef = useRef<Record<string, unknown>[]>([]);
  // Stable callback refs: always reflect the latest value without becoming
  // stale inside long-lived WebSocket handlers.
  const onMessageRef = useStableRef(onMessage);
  const onStreamChunkRef = useStableRef(onStreamChunk);
  const onStreamStartRef = useStableRef(onStreamStart);
  const onStreamEndRef = useStableRef(onStreamEnd);
  const thinkingRef = useStableRef(thinkingCallbacks);
  const onPlaygroundChangedRef = useStableRef(onPlaygroundChanged);
  const onLocalToolEventRef = useStableRef(onLocalToolEvent);
  const onConversationResetRef = useStableRef(onConversationReset);
  const onConversationDeletedRef = useStableRef(onConversationDeleted);
  const onStreamAbortRef = useStableRef(onStreamAbort);
  const onProcessingStateRef = useStableRef(onProcessingState);
  const previousConversationIdRef = useRef(conversationId);

  const clearResponseTimer = useCallback(() => {
    if (responseTimerRef.current) {
      clearTimeout(responseTimerRef.current);
      responseTimerRef.current = null;
    }
  }, []);

  const startResponseTimer = useCallback(() => {
    clearResponseTimer();
    responseTimerRef.current = setTimeout(() => {
      setErrorMessage('Response timed out. The AI took too long to respond.');
      setState(CHAT_STATES.ERROR);
    }, RESPONSE_TIMEOUT_MS);
  }, [clearResponseTimer]);
  const send = useCallback((msg: Record<string, unknown>) => {
    const ws = wsRef.current;
    if (ws && ws.readyState === WebSocket.OPEN) {
      ws.send(JSON.stringify(msg));
    } else {
      messageQueueRef.current.push(msg);
    }
  }, []);

  const finishProviderUsageRefresh = useCallback(() => {
    if (providerUsageTimer.current !== null) clearTimeout(providerUsageTimer.current);
    providerUsageTimer.current = null;
    setRefreshingProviderUsage(false);
  }, []);

  const refreshProviderUsage = useCallback(() => {
    if (wsRef.current?.readyState !== WebSocket.OPEN || providerUsageTimer.current !== null) return;
    setRefreshingProviderUsage(true);
    providerUsageTimer.current = setTimeout(finishProviderUsageRefresh, 7000);
    send({ action: WS_ACTION.REFRESH_PROVIDER_USAGE });
  }, [finishProviderUsageRefresh, send]);

  const {
    authModal,
    setAuthModal,
    startAuth,
    reauthenticate,
    logout,
    cancelAuth,
    submitAuthCode,
  } = useChatAuth(send, setState);

  const connect = useCallback(() => {
    if (!isAuthenticated()) {
      navigate('/login', { replace: true });
      return;
    }

    const wsBase = getWsUrl();
    const params = new URLSearchParams();
    const token = getAuthTokenForRequest();
    if (token) params.set('token', token);
    if (conversationId !== 'default')
      params.set('conversation_id', conversationId);
    const query = params.toString();
    const url = query ? `${wsBase}/ws?${query}` : `${wsBase}/ws`;
    const ws = new WebSocket(url);
    wsRef.current = ws;

    // Both live reads and socket updates carry the complete queue. A delayed
    // live read must never undo a newer edit, removal or drain.
    let queueRevision = -1;
    let queueStream: string | undefined;
    const acceptQueue = (data: ServerMessage, snapshot = false) => {
      if (!Array.isArray(data.queue)) return;
      if (data.conversationId && data.conversationId !== conversationId) return;
      if (snapshot && queueStream && queueStream !== data.streamId) return;
      if (queueStream === data.streamId && (data.revision ?? -1) < queueRevision) return;
      queueRevision = data.revision ?? -1;
      queueStream = data.streamId;
      onMessageRef.current?.({
        type: WS_EVENT.QUEUE_UPDATED, conversationId, queue: data.queue,
        removedMessageId: data.removedMessageId,
      });
    };
    let promptSnapshot = 0;
    let loadingPrompts = false;
    const refreshPrompts = async () => {
      const request = ++promptSnapshot;
      loadingPrompts = true;
      try {
        const res = await apiRequest(`/api/conversations/${encodeURIComponent(conversationId)}/live`);
        if (!res.ok) return;
        const snapshot = await res.json() as ServerMessage;
        if (wsRef.current !== ws || request !== promptSnapshot) return;
        acceptQueue(snapshot, true);
        if (!Array.isArray(snapshot.pendingPrompts)) return;
        onLocalToolEventRef.current?.({ type: 'pending_prompts_snapshot', pendingPrompts: snapshot.pendingPrompts });
      } catch { /* A later reconnect can recover pending prompts. */ }
      finally {
        if (request === promptSnapshot) loadingPrompts = false;
      }
    };
    const forwardPrompt = (event: ServerMessage) => {
      onLocalToolEventRef.current?.(event);
      // Prompt events have no revision. Supersede any overlapping snapshot.
      if (loadingPrompts) void refreshPrompts();
    };
    ws.onopen = () => {
      if (wsRef.current !== ws) return;
      if (reconnectTimerRef.current) {
        clearTimeout(reconnectTimerRef.current);
        reconnectTimerRef.current = null;
      }
      if (offlineTimerRef.current) {
        clearTimeout(offlineTimerRef.current);
        offlineTimerRef.current = null;
      }
      setErrorMessage(null);
      void refreshPrompts();
      send({ action: 'get_model' });
      send({ action: 'get_effort' });

      const queue = messageQueueRef.current;
      messageQueueRef.current = [];
      queue.forEach((msg) => {
        if (wsRef.current?.readyState === WebSocket.OPEN) {
          wsRef.current.send(JSON.stringify(msg));
        } else {
          messageQueueRef.current.push(msg);
        }
      });
    };

    const handlers: Record<string, (d: ServerMessage) => void> = {
      [WS_EVENT.QUEUE_UPDATED]: (d) => acceptQueue(d),
      auth_status: (d) => {
        if (d.status === 'authenticated') {
          setErrorMessage(null);
          if (d.isProcessing) {
            onProcessingStateRef.current?.({
              isProcessing: true,
              startedAt: typeof d.startedAt === 'string' ? d.startedAt : null,
            });
            setState(CHAT_STATES.AWAITING_RESPONSE);
            startResponseTimer();
          } else {
            clearResponseTimer();
            onProcessingStateRef.current?.({
              isProcessing: false,
              startedAt: null,
            });
            onStreamAbortRef.current?.();
            setState(CHAT_STATES.AUTHENTICATED);
          }
        } else {
          setState((s) =>
            s !== CHAT_STATES.AUTH_PENDING ? CHAT_STATES.UNAUTHENTICATED : s,
          );
          if (wsRef.current?.readyState === WebSocket.OPEN) {
            wsRef.current.send(JSON.stringify({ action: 'initiate_auth' }));
          }
        }
      },
      auth_url_generated: (d) => {
        setAuthModal((a) => ({
          ...a,
          authUrl: d.url ?? null,
          isManualToken: false,
        }));
        setState(CHAT_STATES.AUTH_PENDING);
      },
      auth_device_code: (d) =>
        setAuthModal((a) => ({
          ...a,
          deviceCode: d.code ?? null,
          isManualToken: false,
        })),
      auth_manual_token: () => {
        setAuthModal({ authUrl: null, deviceCode: null, isManualToken: true });
        setState(CHAT_STATES.AUTH_PENDING);
      },
      auth_success: () => {
        setAuthModal({ authUrl: null, deviceCode: null, isManualToken: false });
        setErrorMessage(null);
        setState(CHAT_STATES.AUTHENTICATED);
      },
      logout_success: () => setState(CHAT_STATES.UNAUTHENTICATED),
      error: (d) => {
        if (d.statusCode === 409 && d.error === 'stale_prompt') {
          void refreshPrompts();
          return;
        }
        clearResponseTimer();
        setErrorMessage(failureMessage(d, d.message ?? 'An unexpected error occurred'));
        setState(CHAT_STATES.ERROR);
        onStreamAbortRef.current?.();
      },
      control_result: (d) => {
        if (d.accepted === false) {
          clearResponseTimer();
          setErrorMessage(
            failureMessage(d, d.reason ?? d.error ?? 'Agent control was not accepted'),
          );
          setState(CHAT_STATES.ERROR);
          onStreamAbortRef.current?.();
        }
      },
      message: (d) => {
        clearResponseTimer();
        if (d.role === 'assistant') {
          setErrorMessage(null);
          setState(CHAT_STATES.AUTHENTICATED);
        }
        onMessageRef.current?.(d);
      },
      stream_start: (d) => {
        setErrorMessage(null);
        setState(CHAT_STATES.AWAITING_RESPONSE);
        startResponseTimer();
        const streamStartData =
          typeof d.startedAt === 'string'
            ? { model: d.model, startedAt: d.startedAt }
            : { model: d.model };
        onProcessingStateRef.current?.({
          isProcessing: true,
          startedAt: typeof d.startedAt === 'string' ? d.startedAt : null,
        });
        onStreamStartRef.current?.(streamStartData);
        thinkingRef.current?.onStreamStartData?.({ model: d.model });
      },
      stream_chunk: (d) => {
        const chunk = d.text ?? '';
        onStreamChunkRef.current?.(chunk);
      },
      stream_end: (d) => {
        clearResponseTimer();
        setErrorMessage(null);
        const usage =
          d.usage &&
          typeof d.usage.inputTokens === 'number' &&
          typeof d.usage.outputTokens === 'number'
            ? {
                inputTokens: d.usage.inputTokens,
                outputTokens: d.usage.outputTokens,
              }
            : undefined;
        onStreamEndRef.current?.(
          usage,
          typeof d.model === 'string' ? d.model : undefined,
          ...(d.attachments?.length ? [d] : []),
        );
        setState(CHAT_STATES.AUTHENTICATED);
      },
      reasoning_start: () => thinkingRef.current?.onReasoningStart?.(),
      reasoning_chunk: (d) =>
        thinkingRef.current?.onReasoningChunk?.(d.text ?? ''),
      reasoning_end: () => thinkingRef.current?.onReasoningEnd?.(),
      thinking_step: (d) =>
        thinkingRef.current?.onThinkingStep?.({
          id: d.id ?? '',
          title: d.title ?? '',
          status: (d.status as ThinkingStep['status']) ?? 'pending',
          details: d.details,
          timestamp: d.timestamp ? new Date(d.timestamp) : new Date(),
        }),
      tool_call: (d) =>
        thinkingRef.current?.onToolOrFile?.({
          kind: 'tool_call',
          name: d.name ?? '',
          path: d.path,
          summary: d.summary,
          command: d.command,
          details: d.details,
        }),
      file_created: (d) =>
        thinkingRef.current?.onToolOrFile?.({
          kind: 'file_created',
          name: d.name ?? '',
          path: d.path,
          summary: d.summary,
        }),
      [WS_EVENT.TURN_PROGRESS]: (d) => {
        if (!d.activityId || !d.progress || (d.conversationId && d.conversationId !== conversationId)) return;
        const progress = d.progress;
        setSessionActivity(prev => prev.map(entry =>
          entry.id === d.activityId ? { ...entry, progress } : entry));
      },
      activity_snapshot: (d) =>
        setSessionActivity(Array.isArray(d.activity) ? d.activity : []),
      activity_appended: (d) => {
        if (d.entry)
          setSessionActivity((prev) => [
            ...prev,
            d.entry as StoredActivityEntry,
          ]);
      },
      activity_updated: (d) => {
        if (d.entry) {
          const updated = d.entry as StoredActivityEntry;
          setSessionActivity((prev) =>
            prev.some((a) => a.id === updated.id)
              ? prev.map((a) => (a.id === updated.id ? updated : a))
              : [...prev, updated],
          );
        }
      },
      model_updated: (d) => onMessageRef.current?.(d),
      effort_updated: (d) => onMessageRef.current?.(d),
      playground_changed: () => onPlaygroundChangedRef.current?.(),
      agent_mode_updated: (d) => {
        if (d.mode) setAgentMode(d.mode);
      },
      ask_user_prompt: forwardPrompt,
      confirm_action_prompt: forwardPrompt,
      [WS_EVENT.PROMPT_CLOSED]: forwardPrompt,
      [WS_EVENT.CONVERSATIONS_UPDATED]: (d) => onMessageRef.current?.(d),
      notify: (d) => onLocalToolEventRef.current?.(d),
      [WS_EVENT.PROVIDER_USAGE_UPDATED]: ({ providerUsage }) => {
        if (providerUsage !== null && providerUsage?.schema_version !== 1) return;
        setProviderUsage(providerUsage);
        finishProviderUsageRefresh();
        if (window.parent === window) return;
        try {
          const targetOrigin = window.location.ancestorOrigins?.[0] ??
            new URL(document.referrer || window.location.href).origin;
          window.parent.postMessage({ type: 'fibe_provider_usage_updated', providerUsage }, targetOrigin);
        } catch { /* The embedding parent may have navigated. */ }
      },
      sessions_updated: (d) => {
        if (typeof d.count === 'number') setSessionCount(d.count);
        if (typeof d.anyProcessing === 'boolean') {
          setAnyProcessing(d.anyProcessing);
          onMessageRef.current?.(d);
        }
      },
      conversation_id: (_d) => {
        /* acknowledged */
      },
      conversation_reset: (d) => {
        setSessionActivity([]);
        onConversationResetRef.current?.(
          typeof d.resetAt === 'string' ? d.resetAt : new Date().toISOString(),
        );
      },
      conversation_deleted: (d) =>
        onConversationDeletedRef.current?.(
          typeof d.id === 'string' ? d.id : conversationId,
        ),
    };

    ws.onmessage = (event: MessageEvent) => {
      if (wsRef.current !== ws) return;
      try {
        const data = JSON.parse(event.data as string) as ServerMessage;
        handlers[data.type]?.(data);
      } catch {
        return;
      }
    };

    ws.onclose = (event: CloseEvent) => {
      if (wsRef.current !== ws) return;
      finishProviderUsageRefresh();

      if (event.code === WS_CLOSE.UNAUTHORIZED) {
        clearToken();
        navigate('/login', { replace: true });
        return;
      }
      if (event.code === WS_CLOSE.ANOTHER_SESSION_ACTIVE) {
        setErrorMessage('Another session is already active');
        setState(CHAT_STATES.ERROR);
        return;
      }
      if (event.code === WS_CLOSE.SESSION_TAKEN_OVER) {
        setErrorMessage('Your session was taken over by another client');
        setState(CHAT_STATES.ERROR);
        return;
      }
      if (!offlineTimerRef.current) {
        offlineTimerRef.current = setTimeout(() => {
          clearResponseTimer();
          onStreamAbortRef.current?.();
          setState(CHAT_STATES.AGENT_OFFLINE);
          offlineTimerRef.current = null;
        }, 3000);
      }
      if (!reconnectTimerRef.current) {
        reconnectTimerRef.current = setTimeout(() => {
          reconnectTimerRef.current = null;
          connect();
        }, RECONNECT_INTERVAL_MS);
      }
    };

    ws.onerror = () => {
      /* ignore */
    };
  }, [
    conversationId,
    navigate,
    send,
    clearResponseTimer,
    startResponseTimer,
    finishProviderUsageRefresh,
    setAuthModal,
    onProcessingStateRef,
    onMessageRef,
    onStreamChunkRef,
    onStreamStartRef,
    onStreamEndRef,
    thinkingRef,
    onPlaygroundChangedRef,
    onLocalToolEventRef,
    onConversationResetRef,
    onConversationDeletedRef,
    onStreamAbortRef,
  ]);

  const dismissError = useCallback(() => {
    const shouldRequireAuth = providerIssue(errorMessage) === 'auth';
    setErrorMessage(null);
    setState(
      shouldRequireAuth
        ? CHAT_STATES.UNAUTHENTICATED
        : CHAT_STATES.AUTHENTICATED,
    );
  }, [errorMessage]);

  const interruptAgent = useCallback(() => {
    send({ action: 'interrupt_agent' });
  }, [send]);

  const reconnect = useCallback(() => {
    if (reconnectTimerRef.current) {
      clearTimeout(reconnectTimerRef.current);
      reconnectTimerRef.current = null;
    }
    if (offlineTimerRef.current) {
      clearTimeout(offlineTimerRef.current);
      offlineTimerRef.current = null;
    }
    clearResponseTimer();
    wsRef.current?.close();
    wsRef.current = null;
    setErrorMessage(null);
    setState(CHAT_STATES.INITIALIZING);
    connect();
  }, [connect, clearResponseTimer]);

  useEffect(() => {
    const conversationChanged =
      previousConversationIdRef.current !== conversationId;
    previousConversationIdRef.current = conversationId;
    messageQueueRef.current = [];
    setSessionActivity([]);
    setErrorMessage(null);
    clearResponseTimer();
    if (conversationChanged) {
      onStreamAbortRef.current?.();
    }
    setState(CHAT_STATES.INITIALIZING);
  }, [conversationId, clearResponseTimer, onStreamAbortRef]);

  useEffect(() => {
    const handleAutoAuthSuccess = () => reconnect();
    window.addEventListener(AUTO_AUTH_SUCCESS_EVENT, handleAutoAuthSuccess);

    connect();
    return () => {
      window.removeEventListener(
        AUTO_AUTH_SUCCESS_EVENT,
        handleAutoAuthSuccess,
      );
      if (reconnectTimerRef.current) {
        clearTimeout(reconnectTimerRef.current);
      }
      if (offlineTimerRef.current) {
        clearTimeout(offlineTimerRef.current);
      }
      clearResponseTimer();
      wsRef.current?.close();
      wsRef.current = null;
      finishProviderUsageRefresh();
    };
  }, [connect, clearResponseTimer, reconnect, finishProviderUsageRefresh]);

  return {
    state,
    agentMode,
    errorMessage,
    authModal,
    sessionActivity,
    sessionCount,
    anyProcessing,
    providerUsage,
    refreshingProviderUsage,
    refreshProviderUsage,
    send,
    reconnect,
    startAuth,
    reauthenticate,
    logout,
    cancelAuth,
    submitAuthCode,
    dismissError,
    interruptAgent,
    setState,
    setErrorMessage,
    setAuthModal,
  };
}
