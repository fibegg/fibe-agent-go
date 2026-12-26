import {
  useCallback,
  useEffect,
  useRef,
  useState,
  type SetStateAction,
} from 'react';
import { useNavigate } from 'react-router-dom';
import { apiRequest, buildApiUrl } from '../api-url';
import { API_PATHS, API_PATH_CONVERSATION_MESSAGES } from '@shared/api-paths';
import type { ChatListItem, ChatMessage } from './message-list';

function messagesPathForConversation(conversationId: string): string {
  return conversationId === 'default'
    ? API_PATHS.MESSAGES
    : API_PATH_CONVERSATION_MESSAGES(conversationId);
}

// Puts the saved history in place of what the tab showed when it asked for it.
// What this tab sent or received since then stays, unless the history has it.
function mergeHistory(
  saved: ChatListItem[],
  shown: ChatListItem[],
  current: ChatListItem[],
): ChatListItem[] {
  const idOf = (item: ChatListItem) => ('kind' in item ? undefined : item.id);
  const shownIds = new Set(shown.map(idOf));
  const savedById = new Map(saved.map((item) => [idOf(item), item]));
  const fresh = saved.filter((item) => !shownIds.has(idOf(item)));
  const matched = new Map<ChatListItem, ChatMessage>();
  const kept = current.filter((entry) => {
    if ('kind' in entry) return !shown.includes(entry);
    const twin = entry.id
      ? savedById.get(entry.id)
      : fresh.find(
          (item) =>
            !('kind' in item) &&
            !matched.has(item) &&
            item.role === entry.role &&
            item.body.trim() === entry.body.trim(),
        );
    if (twin) {
      matched.set(twin, entry);
      return false;
    }
    if (entry.optimistic) return true;
    return entry.id ? !shownIds.has(entry.id) : !shown.includes(entry);
  });
  const history = saved.map((item) => {
    const old = matched.get(item);
    return old?.queued ? { ...item, queued: true, queueStatus: old.queueStatus } : item;
  });
  return [...history, ...kept];
}

export function useChatInitialData(
  authenticated: boolean,
  conversationId = 'default',
) {
  const navigate = useNavigate();
  const [messages, setMessagesState] = useState<ChatListItem[]>([]);
  const [modelOptions, setModelOptions] = useState<string[]>([]);
  const [refreshingModels, setRefreshingModels] = useState(false);
  const [messagesLoaded, setMessagesLoaded] = useState(false);
  const [messagesLoadError, setMessagesLoadError] = useState(false);
  const [agentProvider, setAgentProvider] = useState<string | null>(null);
  const loadSeqRef = useRef(0);
  const historyRequestId = useRef(0);
  const appliedHistoryId = useRef(0);
  const modelRequestId = useRef(0);
  const latestRefreshId = useRef(0);
  const appliedModelId = useRef(0);
  const messageCacheRef = useRef(new Map<string, ChatListItem[]>());

  const setMessages = useCallback(
    (value: SetStateAction<ChatListItem[]>) => {
      setMessagesState((prev) => {
        const next =
          typeof value === 'function'
            ? (value as (prevState: ChatListItem[]) => ChatListItem[])(prev)
            : value;
        messageCacheRef.current.set(conversationId, next);
        return next;
      });
    },
    [conversationId],
  );

  const resetHistory = useCallback((resetAt: string) => {
    // A reconnect may start before a pre-reset response arrives. Invalidate
    // both initial and background reads before accepting any new history.
    ++loadSeqRef.current;
    setMessages([{ kind: 'reset_separator', resetAt }]);
    setMessagesLoadError(false);
    setMessagesLoaded(true);
  }, [setMessages]);

  const loadMessages = useCallback(async () => {
    const loadSeq = loadSeqRef.current + 1;
    loadSeqRef.current = loadSeq;
    const requestId = ++historyRequestId.current;
    const shown = messageCacheRef.current.get(conversationId) ?? [];
    setMessagesState(shown);
    setMessagesLoaded(false);
    setMessagesLoadError(false);

    try {
      const res = await apiRequest(messagesPathForConversation(conversationId));
      if (loadSeq !== loadSeqRef.current) return;
      if (res.status === 401) {
        navigate('/login', { replace: true });
        return;
      }
      if (!res.ok) {
        throw new Error(`Failed to load messages: ${res.status}`);
      }
      const data = (await res.json()) as ChatListItem[];
      if (loadSeq !== loadSeqRef.current) return;
      if (requestId > appliedHistoryId.current) {
        appliedHistoryId.current = requestId;
        setMessages((prev) => mergeHistory(Array.isArray(data) ? data : [], shown, prev));
      }
      setMessagesLoadError(false);
      setMessagesLoaded(true);
    } catch {
      // Fall back to cached messages when loading fails.
      if (loadSeq !== loadSeqRef.current) return;
      setMessagesLoadError(requestId > appliedHistoryId.current);
      setMessagesLoaded(true);
    }
  }, [conversationId, navigate, setMessages]);

  // Reads the history again without blanking the list, for a tab that missed messages.
  const refreshMessages = useCallback(async () => {
    const loadSeq = loadSeqRef.current;
    const requestId = ++historyRequestId.current;
    const shown = messageCacheRef.current.get(conversationId) ?? [];
    try {
      const res = await apiRequest(messagesPathForConversation(conversationId));
      if (!res.ok) return;
      const data = (await res.json()) as ChatListItem[];
      if (loadSeq !== loadSeqRef.current || requestId < appliedHistoryId.current || !Array.isArray(data)) return;
      appliedHistoryId.current = requestId;
      setMessages((prev) => mergeHistory(data, shown, prev));
    } catch {
      // Keep what is shown; the next reconnect reads again.
    }
  }, [conversationId, setMessages]);

  const loadModelOptions = useCallback(async (refresh = false) => {
    const requestId = ++modelRequestId.current;
    if (refresh) {
      latestRefreshId.current = requestId;
      setRefreshingModels(true);
    }
    try {
      const res = refresh
        ? await apiRequest(API_PATHS.REFRESH_MODEL_OPTIONS, { method: 'POST' })
        : await apiRequest(API_PATHS.MODEL_OPTIONS);
      if (!res.ok) return;
      const data = (await res.json()) as string[];
      if (requestId < appliedModelId.current || !Array.isArray(data)) return;
      appliedModelId.current = requestId;
      setModelOptions(data);
    } catch {
      // Keep the last successfully loaded model list.
    } finally {
      if (refresh && latestRefreshId.current === requestId) setRefreshingModels(false);
    }
  }, []);

  const refreshModelOptions = useCallback(() => loadModelOptions(true), [loadModelOptions]);

  const loadRuntimeConfig = useCallback(async () => {
    try {
      const res = await fetch(buildApiUrl('/api/runtime-config'));
      if (res.ok) {
        const data = (await res.json()) as { agentProvider: string | null };
        setAgentProvider(data.agentProvider);
      }
    } catch {
      // Runtime configuration is optional in standalone builds.
    }
  }, []);

  useEffect(() => {
    loadRuntimeConfig();
  }, [loadRuntimeConfig]);

  useEffect(() => {
    if (authenticated) {
      loadMessages();
      loadModelOptions();
    }
  }, [authenticated, loadMessages, loadModelOptions]);

  return {
    messages,
    setMessages,
    messagesLoaded,
    messagesLoadError,
    modelOptions,
    refreshingModels,
    loadMessages,
    resetHistory,
    refreshMessages,
    refreshModelOptions,
    agentProvider,
  };
}
