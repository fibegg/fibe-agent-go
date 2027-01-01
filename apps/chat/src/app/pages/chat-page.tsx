import { isParentMessage, parentMessageTarget } from '../parent-message';
import {
  ChevronDown,
  GitCompareArrows,
  Loader2,
  TerminalSquare,
} from 'lucide-react';
import {
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  lazy,
  Suspense,
} from 'react';
import { useNavigate } from 'react-router-dom';
import { useAgentBrowser } from '../chat/agent-browser';
import { AuthModal } from '../chat/auth-modal';
import {
  MessageList,
  type MessageListHandle,
  type ConversationResetSeparator,
  type ChatMessage,
  type ChatListItem,
} from '../chat/message-list';
import { WS_ACTION } from '@shared/ws-constants';
import { useChatWebSocket } from '../chat/use-chat-websocket';
import { useConversations } from '../chat/use-conversations';
import { ConversationSidebar } from '../chat/conversation-sidebar';
import { PlaygroundSelector } from '../chat/playground-selector';
import { useScrollToBottom } from '../chat/use-scroll-to-bottom';
import { usePlaygroundFiles } from '../chat/use-playground-files';
import { usePlaygroundSelector } from '../chat/use-playground-selector';
import { useAgentFiles } from '../chat/use-agent-files';
import { useChatLayout } from '../chat/use-chat-layout';
import { useVoiceRecorder } from '../chat/use-voice-recorder';
import { useLocalStt } from '../chat/use-local-stt';
import { useVisualViewport } from '../chat/use-visual-viewport';
import {
  useChatAttachments,
  MAX_PENDING_TOTAL,
} from '../chat/use-chat-attachments';
import { useChatActivityLog } from '../chat/use-chat-activity-log';
import { useChatInitialData } from '../chat/use-chat-initial-data';
import { useChatModel } from '../chat/use-chat-model';
import { useChatEffort } from '../chat/use-chat-effort';
import { useChatDisplayState } from '../chat/use-chat-display-state';
import { useChatInput } from '../chat/use-chat-input';
import { useChatAuthUI } from '../chat/use-chat-auth-ui';
import { useChatStreaming } from '../chat/use-chat-streaming';
import { assistantReplyText } from '../chat/display-answer';
import {
  FileExplorer,
  type PlaygroundEntry,
} from '../file-explorer/file-explorer';
import { API_PATHS } from '@shared/api-paths';
import type { FileTab } from '../file-explorer/file-explorer-tabs';
import { ChatLeftPanel } from './chat-left-panel';
import { ChatRightPanel } from './chat-right-panel';
import { CHAT_STATES, getChatInputPlaceholderWithT } from '../chat/chat-state';
import type { QueuedMessage, ServerMessage } from '../chat/chat-state';
import { MessageQueue, reconcileQueue } from '../chat/message-queue';
import { apiRequest, isAuthenticated, isChatModelLocked } from '../api-url';
import { consumeGreeting } from '../postmessage-greeting';
import { isStandaloneMode } from '../embed-config';
import { ChatLayout } from './chat-layout';
import { AgentThinkingSidebar } from '../agent-thinking-sidebar';
import { usePanelResize } from '../use-panel-resize';
import {
  SIDEBAR_MIN_WIDTH_PX,
  SIDEBAR_MAX_WIDTH_PX,
  SIDEBAR_WIDTH_PX,
  SIDEBAR_WIDTH_STORAGE_KEY,
  RIGHT_SIDEBAR_MIN_WIDTH_PX,
  RIGHT_SIDEBAR_MAX_WIDTH_PX,
  RIGHT_SIDEBAR_WIDTH_PX,
  RIGHT_SIDEBAR_WIDTH_STORAGE_KEY,
} from '../layout-constants';

import { getActivityPath } from '../activity-path';
import { ChatSettingsModal } from '../chat/chat-settings-modal';
import { QuestionForm } from '../chat/components/question-form';
import { ChatHeader } from '../chat/chat-header';
import { ChatErrorBanner } from '../chat/chat-error-banner';
import { TurnProgressRow } from '../chat/turn-progress-row';
import { ChatInputArea } from '../chat/chat-input-area';
import { ProviderModelMenu } from '../chat/chat-header-menus';
import { DragDropOverlay } from '../chat/drag-drop-overlay';
import { MODAL_OVERLAY_DARK, MOBILE_SHEET_PANEL } from '../ui-classes';
import { useTerminalPanel } from '../terminal/use-terminal-panel';
import { useDiffPanel } from '../diff/use-diff-panel';
import type { DiffComment } from '../diff/diff-comments';
import { RightDrawer } from '../right-drawer';
import { makeClientId } from '../browser-compat';
import { usePlaygroundServices } from '../playground-preview/use-playground-services';
import { PlaygroundServicePreviewPanel } from '../playground-preview/playground-service-preview-panel';
import type { PlaygroundPreviewService } from '../playground-preview/playground-services';
import {
  QuestionCard,
  ConfirmCard,
  NotifyToastContainer,
  type ToastItem,
} from '../chat/components/local-tool-cards';
import { CliDrawerContent } from '../chat/components/cli-drawer';
import { Command } from 'lucide-react';
import { useT } from '../i18n';

const LazyFileViewerPanel = lazy(() =>
  import('../file-explorer/file-viewer-panel').then((m) => ({
    default: m.FileViewerPanel,
  })),
);
const LazyTerminalPanel = lazy(() =>
  import('../terminal/terminal-panel').then((m) => ({
    default: m.TerminalPanel,
  })),
);
const LazyDiffPanel = lazy(() =>
  import('../diff/diff-panel').then((m) => ({ default: m.DiffPanel })),
);

interface RuntimeConfigResponse {
  sessionActions?: boolean;
  agentProviderLabel?: string | null;
  simplicate?: boolean;
  lockChatModel?: boolean;
}

function timestampMs(value: string | null | undefined): number | null {
  if (!value) return null;
  const parsed = Date.parse(value);
  return Number.isNaN(parsed) ? null : parsed;
}

interface PendingMessageFocus {
  messageId?: string;
  timestamp?: string;
  conversationId: string;
  requestId?: string;
}

function isConversationResetSeparator(
  item: ChatListItem,
): item is ConversationResetSeparator {
  return (item as ConversationResetSeparator).kind === 'reset_separator';
}

function visibleChatItemCount(
  messages: ChatListItem[],
  isStreaming: boolean,
): number {
  return (
    messages.reduce(
      (count, item) => count + (isConversationResetSeparator(item) ? 0 : 1),
      0,
    ) + (isStreaming ? 1 : 0)
  );
}

export function ChatPage() {
  const t = useT();
  const navigate = useNavigate();
  const sendRef = useRef<(payload: Record<string, unknown>) => void>(
    () => undefined,
  );
  const handleSendRef = useRef<() => void>(() => undefined);

  // Keep --vh CSS variable in sync with the visual viewport for iOS keyboard handling
  useVisualViewport();

  const authenticated = isAuthenticated();
  const {
    conversations: rawConversations,
    loading: conversationsLoading,
    activeId: activeConversationId,
    create: createConversation,
    rename: renameConversation,
    autoTitle: autoTitleConversation,
    remove: deleteConversation,
    switchTo: switchConversation,
    refresh: refreshConversations,
  } = useConversations();
  const conversations = useMemo(
    () => (Array.isArray(rawConversations) ? rawConversations : []),
    [rawConversations],
  );
  const [sessionControls, setSessionControls] = useState(false);
  const [sessionRevision, setSessionRevision] = useState(0);
  const [operation, setOperation] = useState<{id: string; action: 'fork' | 'compact'}>();
  const [available, setAvailable] = useState<{id: string; fork: boolean; compact: boolean}>();
  const activeConversationReadonly =
    activeConversationId === 'inbox' ||
    conversations.find((c) => c.id === activeConversationId)?.readonly === true;
  const {
    messages,
    setMessages,
    messagesLoaded,
    messagesLoadError,
    modelOptions,
    refreshingModels,
    refreshMessages,
    resetHistory,
    refreshModelOptions,
    agentProvider,
  } = useChatInitialData(authenticated, activeConversationId);

  const {
    entries: playgroundEntries,
    tree: playgroundTree,
    loading: playgroundLoading,
    stats: playgroundStats,
    refetch: refetchPlaygrounds,
  } = usePlaygroundFiles();
  const {
    tree: agentFileTree,
    hasFiles: hasAgentFiles,
    workspaceAvailable: hasAgentWorkspace,
    stats: agentStats,
    refetch: refetchAgentFiles,
  } = useAgentFiles(activeConversationId);
  const hasPlaygroundFiles = playgroundEntries.length > 0;
  const hasAnyFiles = hasPlaygroundFiles || hasAgentFiles || hasAgentWorkspace;
  const layout = useChatLayout(hasAnyFiles, playgroundLoading);
  const [activeFileTab, setActiveFileTab] = useState<FileTab>('playground');
  const {
    isMobile,
    sidebarOpen,
    setSidebarOpen,
    rightSidebarOpen,
    setRightSidebarOpen,
    sidebarCollapsed,
    setSidebarCollapsed,
    conversationSidebarCollapsed,
    setConversationSidebarCollapsed,
    rightSidebarCollapsed,
    setRightSidebarCollapsed,
    settingsOpen,
    setSettingsOpen,
    searchQuery,
    setSearchQuery,
    closeMobileSidebar,
    closeSettings,
  } = layout;

  const [lastSentMessage, setLastSentMessage] = useState<string | null>(null);
  const [viewingFile, setViewingFile] = useState<PlaygroundEntry | null>(null);
  const [servicePreviewOpen, setServicePreviewOpen] = useState(false);
  const [selectedPreviewServiceId, setSelectedPreviewServiceId] = useState<
    string | null
  >(null);
  const [pageDirtyPaths, setPageDirtyPaths] = useState<Set<string>>(new Set());
  const { terminalOpen, toggleTerminal, closeTerminal } = useTerminalPanel();
  const { diffOpen, toggleDiff, closeDiff } = useDiffPanel();
  const [reviews, setReviews] = useState<Record<string, DiffComment[]>>({});
  const [cliOpen, setCliOpen] = useState(false);
  const closeCli = useCallback(() => setCliOpen(false), []);
  const pgSelector = usePlaygroundSelector();
  const {
    services: previewServices,
    loading: previewServicesLoading,
    refresh: refreshPreviewServices,
  } = usePlaygroundServices(pgSelector.currentLink);
  const playgroundSelector = (
    <PlaygroundSelector
      entries={pgSelector.entries}
      loading={pgSelector.loading}
      error={pgSelector.error}
      currentLink={pgSelector.currentLink}
      linking={pgSelector.linking}
      unlinking={pgSelector.unlinking}
      onOpen={pgSelector.open}
      onLink={pgSelector.linkPlayground}
      onUnlink={pgSelector.unlinkPlayground}
      onLinked={refetchPlaygrounds}
      onUnlinked={refetchPlaygrounds}
      visible={true}
      variant="icon"
    />
  );

  useEffect(() => {
    void pgSelector.refreshCurrentLink();
  }, [pgSelector.refreshCurrentLink]);

  const [standaloneMode, setStandaloneMode] = useState(() =>
    isStandaloneMode(),
  );
  const [agentProviderLabel, setAgentProviderLabel] = useState('Agent');
  const [runtimeModelLock, setRuntimeModelLock] = useState<boolean | undefined>();
  const supportsImmediateSteer = useMemo(() => {
    const provider =
      `${agentProvider ?? ''} ${agentProviderLabel ?? ''}`.toLowerCase();
    return provider.includes('codex') || provider.includes('claude');
  }, [agentProvider, agentProviderLabel]);
  const canShowDiff = playgroundStats.hasGitRepo;
  const drawerOpen = terminalOpen || cliOpen || (canShowDiff && diffOpen);
  const openServicePreview = useCallback(
    (service?: PlaygroundPreviewService) => {
      setViewingFile(null);
      if (service) setSelectedPreviewServiceId(service.id);
      setServicePreviewOpen(true);
    },
    [],
  );

  type LocalToolItem =
    | {
        kind: 'ask';
        revision?: number;
        questionId: string;
        question: string;
        placeholder?: string;
        suggestions?: string[];
        questions?: import('@shared/types').FormQuestion[];
      }
    | {
        kind: 'confirm';
        questionId: string;
        message: string;
        confirmLabel?: string;
        cancelLabel?: string;
      };

  const promptRevision = useRef(0);
  const [localToolItems, setLocalToolItems] = useState<LocalToolItem[]>([]);
  const [toasts, setToasts] = useState<ToastItem[]>([]);

  const handleLocalToolEvent = useCallback((data: ServerMessage) => {
    if (data.type === 'prompt_closed' && data.promptId) {
      setLocalToolItems(prev => prev.filter(i => !('questionId' in i) || i.questionId !== data.promptId));
    } else if (data.type === 'error' && data.error === 'invalid_answers' && data.promptId) {
      const revision = ++promptRevision.current;
      setLocalToolItems((prev) => prev.map((item) =>
        item.kind === 'ask' && item.questionId === data.promptId ? { ...item, revision } : item,
      ));
    } else if (data.type === 'pending_prompts_snapshot') {
      const revision = ++promptRevision.current;
      setLocalToolItems([
        ...(data.pendingPrompts ?? []).map(prompt => prompt.kind === 'question'
          ? { kind: 'ask' as const, revision, questionId: prompt.promptId, question: prompt.question, placeholder: prompt.placeholder, suggestions: prompt.suggestions, questions: prompt.questions }
          : { kind: 'confirm' as const, questionId: prompt.promptId, message: prompt.message, confirmLabel: prompt.confirmLabel, cancelLabel: prompt.cancelLabel }),
      ]);
    } else if (data.type === 'ask_user_prompt' && data.questionId && data.question) {
      const questionId = data.promptId ?? data.questionId;
      const question = data.question;
      setLocalToolItems((prev) => [
        ...prev.filter(i => !('questionId' in i) || i.questionId !== questionId),
        { kind: 'ask', questionId, question, placeholder: data.placeholder, suggestions: data.suggestions, questions: data.questions },
      ]);
    } else if (
      data.type === 'confirm_action_prompt' &&
      data.questionId &&
      data.message
    ) {
      const questionId = data.promptId ?? data.questionId;
      const message = data.message;
      setLocalToolItems((prev) => [
        ...prev.filter(i => !('questionId' in i) || i.questionId !== questionId),
        {
          kind: 'confirm',
          questionId,
          message,
          confirmLabel: data.confirmLabel,
          cancelLabel: data.cancelLabel,
        },
      ]);
    } else if (data.type === 'notify' && data.message) {
      const message = data.message;
      setToasts((prev) => [
        ...prev,
        { id: makeClientId('toast'), message, level: data.level ?? 'info' },
      ]);
    }
  }, []);

  const handleConversationReset = useCallback(
    (resetAt: string) => {
      resetHistory(resetAt);
      setTimeout(() => messageListRef.current?.scrollToBottom('auto'), 50);
    },
    [resetHistory],
  );

  const handleAnswerQuestion = useCallback(
    (questionId: string, answer: string) => {
      sendRef.current({ action: 'answer_user_question', questionId, promptId: questionId, answer });
      setLocalToolItems((prev) =>
        prev.filter((i) => !('questionId' in i) || i.questionId !== questionId),
      );
    },
    [],
  );

  const handleConfirmQuestion = useCallback(
    (questionId: string, confirmed: boolean) => {
      sendRef.current({
        action: 'confirm_action_response',
        questionId,
        promptId: questionId,
        confirmed,
      });
      setLocalToolItems((prev) =>
        prev.filter((i) => !('questionId' in i) || i.questionId !== questionId),
      );
    },
    [],
  );

  const handleDismissToast = useCallback((id: string) => {
    setToasts((prev) => prev.filter((t) => t.id !== id));
  }, []);

  const [tonyStarkMode, setTonyStarkMode] = useState(
    () => localStorage.getItem('tony-stark-mode') === 'true',
  );
  const handleToggleTonyStarkMode = useCallback(() => {
    setTonyStarkMode((prev) => {
      const next = !prev;
      localStorage.setItem('tony-stark-mode', String(next));
      return next;
    });
  }, []);

  const leftResize = usePanelResize({
    initialWidth: SIDEBAR_WIDTH_PX,
    minWidth: SIDEBAR_MIN_WIDTH_PX,
    maxWidth: SIDEBAR_MAX_WIDTH_PX,
    storageKey: SIDEBAR_WIDTH_STORAGE_KEY,
    side: 'left',
  });

  const rightResize = usePanelResize({
    initialWidth: RIGHT_SIDEBAR_WIDTH_PX,
    minWidth: RIGHT_SIDEBAR_MIN_WIDTH_PX,
    maxWidth: RIGHT_SIDEBAR_MAX_WIDTH_PX,
    storageKey: RIGHT_SIDEBAR_WIDTH_STORAGE_KEY,
    side: 'right',
  });

  const isPanelResizing = leftResize.isDragging || rightResize.isDragging;

  const handlePageDirtyChange = useCallback(
    (path: string, isDirty: boolean) => {
      setPageDirtyPaths((prev) => {
        const next = new Set(prev);
        if (isDirty) next.add(path);
        else next.delete(path);
        return next;
      });
    },
    [],
  );

  const {
    currentModel,
    setCurrentModel,
    handleModelSelect,
    handleModelInputChange,
  } = useChatModel(sendRef);
  const { currentEffort, setCurrentEffort, handleEffortSelect } =
    useChatEffort(sendRef);

  useEffect(() => {
    setStandaloneMode(isStandaloneMode());
    if (!authenticated) return;

    let cancelled = false;
    apiRequest(API_PATHS.RUNTIME_CONFIG)
      .then((r) => (r.ok ? r.json() : null))
      .then((config: RuntimeConfigResponse | null) => {
        if (cancelled) return;
        setAgentProviderLabel(config?.agentProviderLabel?.trim() || 'Agent');
        setSessionControls(config?.sessionActions === true);
        const modelLock = config?.lockChatModel;
        setRuntimeModelLock(typeof modelLock === 'boolean' ? modelLock : undefined);
      })
      .catch(() => {
        if (cancelled) return;
        setAgentProviderLabel('Agent');
        setRuntimeModelLock(undefined);
      });

    return () => {
      cancelled = true;
    };
  }, [authenticated]);

  useEffect(() => {
    if (!canShowDiff && diffOpen) {
      closeDiff();
    }
  }, [canShowDiff, diffOpen, closeDiff]);

  useEffect(() => {
    const conversation = conversations.find(
      (c) => c.id === activeConversationId,
    );
    try {
      window.parent.postMessage(
        {
          type: 'fibe_conversation_changed',
          conversationId: activeConversationId,
          title: conversation?.title ?? activeConversationId,
        },
        parentMessageTarget(),
      );
    } catch {
      // Parent may be unavailable outside the Rails iframe.
    }
  }, [activeConversationId, conversations]);

  const {
    activityLog,
    activityLogRef,
    thinkingSteps,
    reasoningText,
    thinkingCallbacks,
    resetForNewStream,
    resetActivityState,
  } = useChatActivityLog(refetchPlaygrounds);
  const {
    inputValue,
    setInputState,
    atMention,
    mentionOpen,
    chatInputRef,
    handleKeyDown,
    handleMentionSelect,
    handleMentionClose,
    focusInput,
  } = useChatInput({ playgroundEntries, onSendRef: handleSendRef });
  const messageListRef = useRef<MessageListHandle | null>(null);
  const activeConversationIdRef = useRef(activeConversationId);
  const conversationsRef = useRef(conversations);
  const attemptedFocus = useRef<PendingMessageFocus | null>(null);
  const [pendingMessageFocus, setPendingMessageFocus] =
    useState<PendingMessageFocus | null>(null);
  const [workingStartedAt, setWorkingStartedAt] = useState<number | null>(null);
  const [workingNow, setWorkingNow] = useState(() => Date.now());

  useEffect(() => {
    activeConversationIdRef.current = activeConversationId;
  }, [activeConversationId]);
  useEffect(() => {
    conversationsRef.current = conversations;
  }, [conversations]);

  useEffect(() => {
    if (!authenticated) {
      navigate('/login', { replace: true });
    }
  }, [authenticated, navigate]);

  const [queuedMessages, setQueuedMessages] = useState<QueuedMessage[]>([]);
  const handleMessage = useCallback(
    (data: ServerMessage) => {
      if (data.type === 'queue_updated' && data.queue) {
        const queue = data.queue;
        setQueuedMessages(queue);
        setMessages(prev => reconcileQueue(prev, queue, data.removedMessageId));
        return;
      }
      // stream_end can precede the final store flush. Recheck availability
      // when the Agent has actually released the turn reservation.
      if (data.type === 'sessions_updated') setSessionRevision(value => value + 1);
      if (data.type === 'conversations_updated') void refreshConversations();
      if (data.type === 'message' && data.role && data.body !== undefined) {
        const payload = data as {
          id?: string;
          imageUrls?: string[];
          attachmentFilenames?: string[];
          attachments?: ChatMessage['attachments'];
          model?: string;
        };
        const role = data.role as string;
        const body = data.body ?? '';
        const created_at =
          (data.created_at as string) ?? new Date().toISOString();
        const serverMsg = {
          id: payload.id,
          role,
          body,
          created_at,
          ...(payload.imageUrls?.length
            ? { imageUrls: payload.imageUrls }
            : {}),
          ...(payload.attachmentFilenames?.length ? { attachmentFilenames: payload.attachmentFilenames } : {}),
          ...(payload.attachments?.length ? { attachments: payload.attachments } : {}),
          ...(payload.model ? { model: payload.model } : {}),
        };
        setMessages((prev) => {
          // The history read after a reconnect can already hold this message.
          if (serverMsg.id && prev.some((m) => !('kind' in m) && m.id === serverMsg.id)) {
            return prev.map((m) =>
              !('kind' in m) && m.id === serverMsg.id ? { ...m, ...serverMsg } : m,
            );
          }
          const last = prev[prev.length - 1];
          const lastMsg =
            last && !('kind' in last) ? (last as ChatMessage) : null;
          if (
            lastMsg?.role === 'user' &&
            lastMsg?.optimistic &&
            lastMsg.body === body
          ) {
            return [
              ...prev.slice(0, -1),
              {
                ...serverMsg,
                ...(lastMsg.queued ? { queued: true } : {}),
                ...(lastMsg.queueStatus
                  ? { queueStatus: lastMsg.queueStatus }
                  : {}),
              },
            ];
          }
          return [...prev, serverMsg];
        });
      }
      if (data.type === 'model_updated' && data.model !== undefined) {
        setCurrentModel(data.model);
      }
      if (data.type === 'effort_updated' && data.effort !== undefined) {
        setCurrentEffort(data.effort);
      }
    },
    [refreshConversations, setCurrentEffort, setCurrentModel, setMessages],
  );

  const handleConversationDeleted = useCallback(
    (conversationId: string) => {
      if (conversationId === activeConversationId) {
        switchConversation('default');
      }
      void refreshConversations();
    },
    [activeConversationId, refreshConversations, switchConversation],
  );

  const voiceRecorder = useVoiceRecorder(activeConversationId);
  // A transcription can outlive an A → B → A navigation. A conversation
  // ID alone cannot distinguish the two visits.
  const voiceOperation = useRef(0);
  useLayoutEffect(() => () => {
    voiceOperation.current += 1;
  }, [activeConversationId]);
  const localStt = useLocalStt();
  const voiceRecorderRef = useRef(voiceRecorder);
  useEffect(() => {
    voiceRecorderRef.current = voiceRecorder;
  });
  const localSttRef = useRef(localStt);
  useEffect(() => {
    localSttRef.current = localStt;
  });

  const onStreamEndCallback = useCallback(
    (
      finalText: string,
      usage?: { inputTokens: number; outputTokens: number },
      model?: string,
      streamModel?: string | null,
      reply?: ServerMessage,
    ) => {
      const text = reply?.body || finalText?.trim() || t('chat.noOutput');
      const log = activityLogRef.current;
      const storyForApi = log.map(
        ({ id, type, message, timestamp, details, command, path }) => ({
          id,
          type,
          message,
          timestamp:
            timestamp instanceof Date
              ? timestamp.toISOString()
              : String(timestamp),
          ...(details !== undefined ? { details } : {}),
          ...(command !== undefined ? { command } : {}),
          ...(path !== undefined ? { path } : {}),
        }),
      );
      const modelForMessage = model ?? streamModel ?? undefined;
      setMessages((m) => [
        ...m,
        {
          role: 'assistant',
          body: text,
          ...(reply?.attachments?.length ? { id: reply.messageId, attachments: reply.attachments } : {}),
          created_at: new Date().toISOString(),
          story: storyForApi,
          ...(usage ? { usage } : {}),
          ...(modelForMessage ? { model: modelForMessage } : {}),
        },
      ]);
      // A tab that missed part of the turn has no full story to report.
      if (!reply?.resumed) {
        sendRef.current({
          action: 'submit_story',
          story: storyForApi,
          ...(reply?.activityId ? { activityId: reply.activityId } : {}),
        });
      }
      setLastSentMessage(null);
      refetchPlaygrounds();
    },
    [setMessages, refetchPlaygrounds, activityLogRef, t],
  );

  const {
    streamingText,
    handleStreamStart,
    handleStreamChunk,
    handleStreamEnd,
    handleStreamAbort,
    restorePersistedStream,
    replaceStreamText,
  } = useChatStreaming({
    onStreamEndCallback,
    resetForNewStream,
    persistenceKey: `conversation:${activeConversationId}`,
  });
  // The Activity panel shows reply text while no reasoning arrived; a display answer shows its text.
  const streamingReplyText = useMemo(
    () => assistantReplyText(streamingText),
    [streamingText],
  );

  const handleStreamStartWithTimer = useCallback(
    (data?: { model?: string; startedAt?: string }) => {
      const now = Date.now();
      setWorkingStartedAt(timestampMs(data?.startedAt) ?? now);
      setWorkingNow(now);
      handleStreamStart(data);
    },
    [handleStreamStart],
  );

  const handleStreamEndWithTimer = useCallback(
    (usage?: { inputTokens: number; outputTokens: number }, model?: string, reply?: ServerMessage) => {
      setWorkingNow(Date.now());
      handleStreamEnd(usage, model, reply);
    },
    [handleStreamEnd],
  );

  const handleStreamAbortWithTimer = useCallback(() => {
    setWorkingStartedAt(null);
    setWorkingNow(Date.now());
    handleStreamAbort();
  }, [handleStreamAbort]);

  const handleProcessingState = useCallback(
    (data: { isProcessing: boolean; startedAt: string | null }) => {
      if (!data.isProcessing) {
        setWorkingStartedAt(null);
        setWorkingNow(Date.now());
        return;
      }

      const now = Date.now();
      restorePersistedStream();
      const serverStartedAt = timestampMs(data.startedAt);
      setWorkingStartedAt((current) => serverStartedAt ?? current ?? now);
      setWorkingNow(now);
    },
    [restorePersistedStream],
  );

  const resumeCallbacks = useMemo(
    () => ({
      onHistoryStale: () => void refreshMessages(),
      onStreamText: replaceStreamText,
    }),
    [refreshMessages, replaceStreamText],
  );

  const {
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
    cancelAuth,
    submitAuthCode,
    reauthenticate,
    logout,
    dismissError,
    interruptAgent,
  } = useChatWebSocket(
    handleMessage,
    handleStreamChunk,
    handleStreamStartWithTimer,
    handleStreamEndWithTimer,
    thinkingCallbacks,
    refetchPlaygrounds,
    handleLocalToolEvent,
    handleConversationReset,
    activeConversationId,
    handleStreamAbortWithTimer,
    handleConversationDeleted,
    handleProcessingState,
    resumeCallbacks,
  );

  const agentIsStreaming = state === CHAT_STATES.AWAITING_RESPONSE;
  const agentBrowser = useAgentBrowser(activeConversationId, !activeConversationReadonly && (agentIsStreaming || state === CHAT_STATES.AUTHENTICATED));
  const latestActivity = sessionActivity[sessionActivity.length - 1];
  const workingElapsedMs =
    agentIsStreaming && workingStartedAt !== null
      ? Math.max(0, workingNow - workingStartedAt)
      : 0;
  const progressRow = latestActivity?.progress && (
    <TurnProgressRow
      key={latestActivity.id}
      progress={latestActivity.progress}
      live={agentIsStreaming}
      elapsedMs={workingElapsedMs}
    />
  );
  const visibleMessageCount = useMemo(
    () => visibleChatItemCount(messages, agentIsStreaming),
    [messages, agentIsStreaming],
  );
  const scrollVersion = `${messages.length}:${streamingText.length}:${agentIsStreaming ? 1 : 0}`;
  const scroll = useScrollToBottom(
    scrollVersion,
    visibleMessageCount,
    activeConversationId,
    agentIsStreaming || streamingText.length > 0,
  );

  useEffect(() => {
    sendRef.current = send;
  }, [send]);

  useEffect(() => {
    void refreshConversations();
  }, [anyProcessing, refreshConversations]);

  useEffect(() => {
    if (state !== CHAT_STATES.AWAITING_RESPONSE) {
      setWorkingStartedAt(null);
      setWorkingNow(Date.now());
      return;
    }

    const now = Date.now();
    setWorkingStartedAt((startedAt) => startedAt ?? now);
    setWorkingNow(now);
    const timer = window.setInterval(() => setWorkingNow(Date.now()), 1000);
    return () => window.clearInterval(timer);
  }, [state]);

  useEffect(() => {
    setWorkingStartedAt(null);
    setWorkingNow(Date.now());
    resetActivityState();
    setLastSentMessage(null);
    setLocalToolItems([]);
    setQueuedMessages([]);
  }, [activeConversationId, resetActivityState]);

  const handleConversationSelect = useCallback(
    (id: string): void => {
      if (id === activeConversationId) return;
      setSearchQuery('');
      setViewingFile(null);
      setServicePreviewOpen(false);
      switchConversation(id);
    },
    [activeConversationId, setSearchQuery, switchConversation],
  );

  const sessionIdle = sessionControls && !activeConversationReadonly && state === CHAT_STATES.AUTHENTICATED &&
    messagesLoaded && messages.length > 0 && !queuedMessages.length && !operation;

  useEffect(() => {
    setAvailable(undefined);
    if (!sessionIdle) return;
    let active = true;
    const id = activeConversationId;
    void apiRequest('/api/conversations/' + encodeURIComponent(id) + '/session-actions')
      .then(res => res.ok ? res.json() : null)
      .then(actions => {
        if (active && (actions?.fork || actions?.compact)) setAvailable({id, fork: actions.fork === true, compact: actions.compact === true});
      }).catch(() => undefined);
    return () => { active = false; };
  }, [sessionIdle, activeConversationId, sessionRevision]);

  const runSessionAction = async (action: 'fork' | 'compact') => {
    const id = activeConversationId;
    if (!sessionIdle || available?.id !== id || !available[action]) return;
    if (action === 'compact' && !window.confirm(t('session.compactHint'))) return;
    closeSettings();
    setOperation({id, action});
    const notify = (message: string, level: string) =>
      setToasts(prev => [...prev, {id: makeClientId('toast'), message, level}]);
    try {
      const response = await apiRequest('/api/conversations/' + encodeURIComponent(id) + '/' + action, {method: 'POST'});
      if (response.status === 409) return notify(t('session.busy'), 'info');
      if (!response.ok) throw new Error();
      const result = await response.json();
      if (action === 'fork') {
        if (!result?.id) throw new Error();
        await refreshConversations();
        if (activeConversationIdRef.current === id) handleConversationSelect(result.id);
      } else {
        if (!result?.ok) throw new Error();
        notify(t('session.compacted'), 'info');
      }
    } catch {
      notify(t('session.failed'), 'error');
    } finally { setOperation(undefined); }
  };
  const sessionActions = sessionIdle && available?.id === activeConversationId ? {
    fork: available.fork ? () => void runSessionAction('fork') : undefined,
    compact: available.compact ? () => void runSessionAction('compact') : undefined,
  } : undefined;

  const handleConversationCreate = useCallback(async (): Promise<void> => {
    try {
      if (!(await createConversation())) return;
      setSearchQuery('');
      setViewingFile(null);
      setServicePreviewOpen(false);
    } catch {
      setToasts(prev => [...prev, {id: makeClientId('toast'), message: t('conversation.createFailed'), level: 'error'}]);
    }
  }, [createConversation, setSearchQuery, t]);

  const handleConversationRename = useCallback(async (id: string, title: string) => {
    try {
      await renameConversation(id, title);
    } catch {
      setToasts(prev => [...prev, {id: makeClientId('toast'), message: t('conversation.renameFailed'), level: 'error'}]);
    }
  }, [renameConversation, t]);

  useEffect(() => {
    const onMessage = (event: MessageEvent) => {
      if (!isParentMessage(event)) return;
      const data = event.data;
      if (!data || data.type !== 'fibe_focus_message_by_timestamp') return;

      const timestamp =
        typeof data.timestamp === 'string' ? data.timestamp : '';
      const messageId =
        typeof data.messageId === 'string' ? data.messageId.trim() : '';
      if (!messageId && !Number.isFinite(Date.parse(timestamp))) return;

      const requestedConversationId =
        typeof data.conversationId === 'string' && data.conversationId.trim()
          ? data.conversationId.trim()
          : activeConversationIdRef.current;
      const knownConversations = conversationsRef.current;
      if (
        knownConversations.length > 0 &&
        !knownConversations.some((c) => c.id === requestedConversationId)
      )
        return;

      setSearchQuery('');
      setViewingFile(null);
      setServicePreviewOpen(false);
      setPendingMessageFocus({
        messageId: messageId || undefined,
        timestamp: timestamp || undefined,
        conversationId: requestedConversationId,
        requestId:
          typeof data.requestId === 'string' ? data.requestId : undefined,
      });
      if (requestedConversationId !== activeConversationIdRef.current) {
        switchConversation(requestedConversationId);
      }
    };

    window.addEventListener('message', onMessage);
    return () => window.removeEventListener('message', onMessage);
  }, [setSearchQuery, switchConversation]);

  useEffect(() => {
    if (!pendingMessageFocus) return;

    const conversationKnown = conversations.some(
      (c) => c.id === pendingMessageFocus.conversationId,
    );
    if (
      !conversationsLoading &&
      conversations.length > 0 &&
      !conversationKnown
    ) {
      setPendingMessageFocus(null);
      return;
    }

    if (activeConversationId !== pendingMessageFocus.conversationId) {
      // Do not switch a user back after they left a still-loading target.
      if (attemptedFocus.current === pendingMessageFocus) {
        setPendingMessageFocus(null);
        return;
      }
      switchConversation(pendingMessageFocus.conversationId);
      return;
    }

    if (messagesLoadError) {
      setPendingMessageFocus(null);
      return;
    }
    if (!messagesLoaded) return;

    attemptedFocus.current = pendingMessageFocus;
    const focused = messageListRef.current?.scrollToMessage({
      messageId: pendingMessageFocus.messageId,
      timestamp: pendingMessageFocus.timestamp,
    });
    if (focused) setPendingMessageFocus(null);
  }, [
    activeConversationId,
    conversations,
    conversationsLoading,
    messages,
    messagesLoaded,
    messagesLoadError,
    pendingMessageFocus,
    switchConversation,
  ]);

  useEffect(() => {
    const notifyParent = () => {
      try {
        window.parent.postMessage(
          {
            type: 'agent_status_update',
            isWorking: state === CHAT_STATES.AWAITING_RESPONSE,
          },
          parentMessageTarget(),
        );
      } catch {
        // ignore across cross-origin if parent is unavailable
      }
    };
    notifyParent();
    const interval = setInterval(notifyParent, 1000);
    return () => clearInterval(interval);
  }, [state]);

  const initialGreetingConversationIdRef = useRef(activeConversationId);
  // Auto-send initial greeting when chat is authenticated with empty history.
  const greetingSentRef = useRef(false);
  useEffect(() => {
    if (greetingSentRef.current) return;
    if (state !== CHAT_STATES.AUTHENTICATED) return;
    if (!messagesLoaded) return; // Wait for history fetch to complete
    if (messagesLoadError) return; // Do not treat a failed history load as an empty conversation.
    if (activeConversationId !== initialGreetingConversationIdRef.current)
      return;

    const greeting = consumeGreeting();
    if (!greeting) return;

    greetingSentRef.current = true;
    if (messages.length > 0) return; // Has existing conversation; discard stale greeting.

    send({ action: 'send_chat_message', text: greeting });
    setMessages((prev) => [
      ...prev,
      {
        role: 'user',
        body: greeting,
        created_at: new Date().toISOString(),
        optimistic: true,
      },
    ]);
    scroll.markJustSent();
  }, [
    activeConversationId,
    state,
    messagesLoaded,
    messagesLoadError,
    messages,
    send,
    setMessages,
    scroll,
  ]);

  const {
    pendingImages,
    pendingAttachments,
    pendingVoice,
    pendingVoiceFilename,
    voiceUploadError,
    attachmentUploadError,
    removePendingImage,
    removePendingVoice,
    removePendingAttachment,
    handleFileChange,
    clearPending,
    isDragOver,
    handleDragOver,
    handleDragEnter,
    handleDragLeave,
    handleDrop,
    handlePaste,
  } = useChatAttachments({
    isAuthenticated: state === CHAT_STATES.AUTHENTICATED,
    conversationId: activeConversationId,
  });

  const {
    filteredMessages,
    lastUserMessage,
    displayStory,
    pastActivityFromMessages,
    sessionTimeMs,
    mobileSessionStats,
    mobileBrainClasses,
    sessionTokenUsage,
  } = useChatDisplayState({
    messages,
    searchQuery,
    state,
    activityLog,
    sessionActivity,
    lastSentMessage,
  });

  /**
   * Stops the active voice recording and resolves the final transcript.
   * Falls back to the local STT worker when Web Speech returns no text.
   * Extracted to avoid duplicating the stop→transcribe→fallback flow in
   * both handleSend and handleVoiceToggle.
   */
  const stopAndTranscribe = useCallback(async (operation: number): Promise<string> => {
    // Capture liveText BEFORE stopping: final Web Speech onresult may arrive after onstop resolves
    const liveTextSnapshot = voiceRecorderRef.current.liveText;
    const result = await voiceRecorderRef.current.stopRecording();
    if (operation !== voiceOperation.current || !result) return '';
    let transcript = result.transcript || liveTextSnapshot || '';
    if (!transcript && result.blob.size > 0) {
      transcript = await localSttRef.current
        .transcribe(result.blob)
        .catch((err: unknown) => {
          console.error('Local STT Error:', err);
          return '';
        });
    }
    return transcript;
  }, []);

  const handleSend = useCallback(
    async (busyPolicy: 'queue' | 'steer' = 'queue') => {
      let currentInput = inputValue.trim();
      const isQueuing = state === CHAT_STATES.AWAITING_RESPONSE;
      const currentPendingImages = [...pendingImages];
      const currentPendingVoiceFilename = pendingVoiceFilename;
      const currentPendingVoice = pendingVoice;
      const currentPendingAttachments = [...pendingAttachments];

      if (voiceRecorderRef.current.isRecording) {
        const operation = ++voiceOperation.current;
        const transcript = await stopAndTranscribe(operation);
        if (operation !== voiceOperation.current) return;
        if (transcript) {
          currentInput = currentInput
            ? `${currentInput} ${transcript}`
            : transcript;
        }
      }

      const hasVoice = !!currentPendingVoiceFilename || !!currentPendingVoice;
      const hasContent =
        currentInput ||
        currentPendingImages.length > 0 ||
        hasVoice ||
        currentPendingAttachments.length > 0;

      if (!hasContent) return;
      if (!isQueuing && state !== CHAT_STATES.AUTHENTICATED) return;

      send({
        // Send the whole turn with a Steer preference. The server may
        // finish the current reply before this frame arrives.
        action: isQueuing && busyPolicy === 'queue'
          ? WS_ACTION.QUEUE_MESSAGE
          : WS_ACTION.SEND_CHAT_MESSAGE,
        text: currentInput || '',
        ...(isQueuing ? { busyPolicy } : {}),
        ...(currentPendingImages.length
          ? { images: currentPendingImages.map((img) => img.filename) }
          : {}),
        ...(currentPendingVoiceFilename
          ? { audioFilename: currentPendingVoiceFilename }
          : currentPendingVoice
            ? { audio: currentPendingVoice }
            : {}),
        ...(currentPendingAttachments.length
          ? {
              attachmentFilenames: currentPendingAttachments.map(
                (a) => a.filename,
              ),
            }
          : {}),
      });

      try {
        window.parent.postMessage({ type: 'player_message_sent' }, parentMessageTarget());
      } catch {
        // ignore across cross-origin if parent is unavailable
      }

      if (currentInput) {
        const queueStatus = !isQueuing
          ? undefined
          : busyPolicy === 'steer'
            ? supportsImmediateSteer
              ? 'steering'
              : 'next'
            : 'queued';
        setMessages((prev) => [
          ...prev,
          {
            role: 'user',
            body: currentInput,
            created_at: new Date().toISOString(),
            optimistic: true,
            ...(queueStatus ? { queued: true, queueStatus } : {}),
          },
        ]);
        if (!isQueuing) {
          autoTitleConversation(activeConversationId, currentInput);
        }
      }
      setLastSentMessage(currentInput || null);
      setInputState({ value: '', cursor: 0 });
      clearPending();
      scroll.markJustSent();
      focusInput({ persistent: true });
    },
    [
      send,
      state,
      inputValue,
      pendingImages,
      pendingVoice,
      pendingVoiceFilename,
      pendingAttachments,
      scroll,
      clearPending,
      focusInput,
      setInputState,
      setMessages,
      stopAndTranscribe,
      autoTitleConversation,
      activeConversationId,
      supportsImmediateSteer,
    ],
  );

  const handleSteer = useCallback(() => {
    void handleSend('steer');
  }, [handleSend]);

  const handleSendContinue = useCallback(() => {
    send({
      action: 'send_chat_message',
      text: t('chat.continue'),
    });
    setMessages((prev) => [
      ...prev,
      {
        role: 'user',
        body: t('chat.continue'),
        created_at: new Date().toISOString(),
        optimistic: true,
      },
    ]);
    setLastSentMessage(t('chat.continue'));
    scroll.markJustSent();
  }, [send, scroll, setMessages, t]);

  const handleRetryFromError = useCallback(() => {
    dismissError();
    handleSendContinue();
  }, [dismissError, handleSendContinue]);

  useEffect(() => {
    handleSendRef.current = () => {
      void handleSend();
    };
  }, [handleSend]);

  useEffect(() => {
    if (state !== CHAT_STATES.AWAITING_RESPONSE) {
      setMessages((prev) => {
        if (!prev.some((m) => !('kind' in m) && (m.queued || m.queueStatus)))
          return prev;
        return prev.map((m) =>
          !('kind' in m) && (m.queued || m.queueStatus)
            ? { ...m, queued: false, queueStatus: undefined }
            : m,
        );
      });
    }
  }, [state, setMessages]);

  const handleVoiceToggle = useCallback(async () => {
    if (
      voiceRecorderRef.current.isRecording ||
      localSttRef.current.isTranscribing
    ) {
      if (voiceRecorderRef.current.isRecording) {
        const operation = ++voiceOperation.current;
        const transcript = await stopAndTranscribe(operation);
        if (operation !== voiceOperation.current) return;
        if (transcript) {
          setInputState((prev) => ({
            ...prev,
            value: prev.value ? `${prev.value} ${transcript}` : transcript,
          }));
        }
      }
    } else {
      voiceOperation.current += 1;
      await voiceRecorderRef.current.startRecording();
    }
  }, [setInputState, stopAndTranscribe]);

  const { statusClass, showModelSelector, showAuthModal, authModalForModal } =
    useChatAuthUI(state, authModal);
  const chatModelLocked = runtimeModelLock ?? isChatModelLocked();
  const showComposer = !viewingFile && !servicePreviewOpen &&
    !activeConversationReadonly && operation?.id !== activeConversationId;
  const modelControls = {
    currentEffort,
    onEffortSelect: handleEffortSelect,
    showModelSelector,
    modelOptions,
    onModelSelect: handleModelSelect,
    onModelInputChange: handleModelInputChange,
    modelLocked: chatModelLocked,
    onRefreshModels: refreshModelOptions,
    refreshingModels,
  };

  const openSettings = useCallback(() => {
    if (isMobile) {
      closeMobileSidebar();
      setRightSidebarOpen(false);
    }
    setSettingsOpen(true);
  }, [isMobile, closeMobileSidebar, setRightSidebarOpen, setSettingsOpen]);

  if (!authenticated) {
    return null;
  }

  return (
    <ChatLayout
      isDragOver={isDragOver}
      onDragOver={handleDragOver}
      onDragEnter={handleDragEnter}
      onDragLeave={handleDragLeave}
      onDrop={handleDrop}
      isPanelResizing={isPanelResizing}
      dragOverlay={<DragDropOverlay />}
      modals={
        <>
          <AuthModal
            open={showAuthModal}
            authModal={authModalForModal}
            onClose={cancelAuth}
            onSubmitCode={(code) => {
              if (state === CHAT_STATES.UNAUTHENTICATED)
                send({ action: 'initiate_auth' });
              submitAuthCode(code);
            }}
          />
          <ChatSettingsModal
            open={settingsOpen}
            onClose={closeSettings}
            state={state}
            isStandalone={standaloneMode}
            onStartAuth={startAuth}
            onReauthenticate={reauthenticate}
            onLogout={logout}
          />
        </>
      }
      mobileSidebar={
        isMobile && sidebarOpen ? (
          <>
            <div
              className={`${MODAL_OVERLAY_DARK} lg:hidden`}
              aria-hidden
              onClick={closeMobileSidebar}
            />
            <div
              className={`${MOBILE_SHEET_PANEL} left-0 bg-background border border-primary/20 flex flex-col`}
            >
              <div className="flex-1 min-h-0 overflow-hidden flex flex-col">
                <FileExplorer
                  tree={playgroundTree}
                  agentTree={agentFileTree as PlaygroundEntry[]}
                  activeTab={activeFileTab}
                  onTabChange={setActiveFileTab}
                  agentFileApiPath={`agent-files/file?conversationId=${encodeURIComponent(activeConversationId)}`}
                  agentFileUploadApiPath={`${API_PATHS.AGENT_FILES_UPLOAD}?conversationId=${encodeURIComponent(activeConversationId)}`}
                  agentWorkspaceAvailable={hasAgentWorkspace}
                  playgroundStats={playgroundStats}
                  agentStats={agentStats}
                  onSettingsClick={openSettings}
                  onClose={closeMobileSidebar}
                  onFileSelect={(entry) => {
                    setViewingFile(entry);
                    setServicePreviewOpen(false);
                    closeMobileSidebar();
                  }}
                  selectedPath={viewingFile?.path ?? null}
                  selectedSource={viewingFile?.source}
                  dirtyPaths={pageDirtyPaths}
                  onPlaygroundUploaded={refetchPlaygrounds}
                  onAgentUploaded={refetchAgentFiles}
                  agentProviderLabel={agentProviderLabel}
                  currentModel={currentModel}
                  playgroundSelector={playgroundSelector}
                  playgroundServices={previewServices}
                  onServicePreview={(service) => {
                    openServicePreview(service);
                    closeMobileSidebar();
                  }}
                />
              </div>
              {/* Conversations: always visible at bottom on mobile too */}
              <div
                className="shrink-0 border-t border-border overflow-hidden flex flex-col"
                style={
                  conversationSidebarCollapsed
                    ? undefined
                    : { height: '40%', minHeight: 200 }
                }
              >
                <ConversationSidebar
                  conversations={conversations}
                  activeId={activeConversationId}
                  loading={conversationsLoading}
                  onSelect={(id) => {
                    switchConversation(id);
                    closeMobileSidebar();
                  }}
                  onCreate={handleConversationCreate}
                  onRename={handleConversationRename}
                  onDelete={deleteConversation}
                  collapsed={conversationSidebarCollapsed}
                  onCollapsedChange={setConversationSidebarCollapsed}
                />
              </div>
            </div>
          </>
        ) : null
      }
      mobileActivity={
        isMobile ? (
          <RightDrawer
            open={rightSidebarOpen}
            onClose={() => setRightSidebarOpen(false)}
            title={t('activity.activity')}
          >
            <AgentThinkingSidebar
              isCollapsed={false}
              onToggle={() => setRightSidebarOpen(false)}
              isStreaming={state === CHAT_STATES.AWAITING_RESPONSE}
              reasoningText={reasoningText}
              streamingResponseText={streamingReplyText}
              thinkingSteps={thinkingSteps}
              storyItems={displayStory}
              sessionActivity={sessionActivity}
              pastActivityFromMessages={pastActivityFromMessages}
              sessionTokenUsage={sessionTokenUsage}
              mobileOverlay
              onActivityClick={(payload) => navigate(getActivityPath(payload))}
            />
          </RightDrawer>
        ) : null
      }
      leftPanel={
        !isMobile ? (
          <ChatLeftPanel
            hasAnyFiles={hasAnyFiles}
            sidebarCollapsed={sidebarCollapsed}
            width={leftResize.width}
            isDraggingResize={leftResize.isDragging}
            panelRef={leftResize.panelRef}
            playgroundTree={playgroundTree}
            agentFileTree={agentFileTree as PlaygroundEntry[]}
            activeFileTab={activeFileTab}
            onTabChange={setActiveFileTab}
            playgroundStats={playgroundStats}
            agentStats={agentStats}
            onSettingsClick={openSettings}
            hideToggle={drawerOpen}
            onToggleCollapse={() => setSidebarCollapsed((v) => !v)}
            onFileSelect={(entry) => {
              setViewingFile(entry);
              setServicePreviewOpen(false);
            }}
            onResizeStart={leftResize.startResize}
            selectedPath={viewingFile?.path ?? null}
            selectedSource={viewingFile?.source}
            dirtyPaths={pageDirtyPaths}
            onPlaygroundUploaded={refetchPlaygrounds}
            onAgentUploaded={refetchAgentFiles}
            agentFileApiPath={`agent-files/file?conversationId=${encodeURIComponent(activeConversationId)}`}
            agentFileUploadApiPath={`${API_PATHS.AGENT_FILES_UPLOAD}?conversationId=${encodeURIComponent(activeConversationId)}`}
            agentWorkspaceAvailable={hasAgentWorkspace}
            agentProviderLabel={agentProviderLabel}
            currentModel={currentModel}
            playgroundSelector={playgroundSelector}
            playgroundServices={previewServices}
            onServicePreview={openServicePreview}
            conversations={conversations}
            conversationsLoading={conversationsLoading}
            activeConversationId={activeConversationId}
            onConversationSelect={handleConversationSelect}
            onConversationCreate={handleConversationCreate}
            onConversationRename={handleConversationRename}
            onConversationDelete={deleteConversation}
            conversationsCollapsed={conversationSidebarCollapsed}
            onConversationsCollapsedChange={setConversationSidebarCollapsed}
          />
        ) : null
      }
      rightPanel={
        !isMobile ? (
          <ChatRightPanel
            rightSidebarCollapsed={rightSidebarCollapsed}
            onToggle={() => setRightSidebarCollapsed((v) => !v)}
            isStreaming={state === CHAT_STATES.AWAITING_RESPONSE}
            reasoningText={reasoningText}
            streamingResponseText={streamingReplyText}
            thinkingSteps={thinkingSteps}
            storyItems={displayStory}
            sessionActivity={sessionActivity}
            pastActivityFromMessages={pastActivityFromMessages}
            sessionTokenUsage={sessionTokenUsage}
            width={rightResize.width}
            isDraggingResize={rightResize.isDragging}
            hideToggle={drawerOpen}
            panelRef={rightResize.panelRef}
            onResizeStart={rightResize.startResize}
          />
        ) : null
      }
    >
      <div className="relative flex-1 min-h-0 flex flex-col min-w-0 overflow-hidden">
        {!viewingFile && !servicePreviewOpen && (
          <>
            <ChatHeader
              sessionActions={sessionActions}
              isMobile={isMobile}
              agentProvider={agentProvider}
              agentProviderLabel={agentProviderLabel}
              currentModel={showComposer ? undefined : currentModel}
              state={state}
              agentMode={agentMode}
              errorMessage={errorMessage}
              sessionTimeMs={
                workingElapsedMs > 0 ? workingElapsedMs : sessionTimeMs
              }
              mobileSessionStats={mobileSessionStats}
              sessionTokenUsage={sessionTokenUsage}
              providerUsage={providerUsage}
              refreshingProviderUsage={refreshingProviderUsage}
              onRefreshProviderUsage={refreshProviderUsage}
              mobileBrainClasses={mobileBrainClasses}
              statusClass={statusClass}
              searchQuery={searchQuery}
              filteredMessagesCount={filteredMessages.length}
              onSearchChange={setSearchQuery}
              onReconnect={reconnect}
              onStartAuth={startAuth}
              onOpenMenu={() => setSidebarOpen(true)}
              onOpenActivity={() => setRightSidebarOpen(true)}
              browserButton={agentBrowser.button}
              onToggleTerminal={toggleTerminal}
              terminalOpen={terminalOpen}
              onToggleDiff={canShowDiff ? toggleDiff : undefined}
              diffOpen={diffOpen}
              onTogglePreview={() => {
                setViewingFile(null);
                setServicePreviewOpen((open) => !open);
              }}
              previewOpen={servicePreviewOpen}
              previewAvailable
              cliOpen={cliOpen}
              {...(!showComposer && modelControls)}
              tonyStarkMode={tonyStarkMode}
              onToggleTonyStarkMode={handleToggleTonyStarkMode}
              onResetConversation={
                !anyProcessing
                  ? () => send({ action: WS_ACTION.RESET_CONVERSATION })
                  : undefined
              }
              sessionCount={sessionCount}
              anyProcessing={anyProcessing}
              playgroundEntries={pgSelector.entries}
              playgroundLoading={pgSelector.loading}
              playgroundError={pgSelector.error}
              playgroundCurrentLink={pgSelector.currentLink}
              playgroundLinking={pgSelector.linking}
              playgroundUnlinking={pgSelector.unlinking}
              onPlaygroundOpen={pgSelector.open}
              onPlaygroundLink={pgSelector.linkPlayground}
              onPlaygroundUnlink={pgSelector.unlinkPlayground}
              onPlaygroundLinked={refetchPlaygrounds}
              onPlaygroundUnlinked={refetchPlaygrounds}
            />
            {agentBrowser.panel}
            <ChatErrorBanner
              errorMessage={errorMessage}
              state={state}
              usage={providerUsage}
              onSignIn={startAuth}
              onRefresh={refreshProviderUsage}
              refreshing={refreshingProviderUsage}
              onRetry={handleRetryFromError}
              onDismiss={dismissError}
            />
            {agentIsStreaming && progressRow && (
              <div className="shrink-0 px-3 sm:px-4 md:px-6">{progressRow}</div>
            )}
          </>
        )}
        <div className="relative flex-1 min-h-0 flex flex-col min-w-0">
          {!servicePreviewOpen && (
            <div
              ref={scroll.scrollRef}
              onScroll={scroll.onScroll}
              className="chat-messages-scroll flex-1 min-h-0 overflow-y-auto overflow-x-hidden px-3 sm:px-4 md:px-6 py-4 sm:pt-6 md:pt-8"
            >
              <div className="mx-auto min-w-0 max-w-[760px]">
                <MessageList
                  ref={messageListRef}
                  messages={filteredMessages}
                  streamingText={streamingText}
                  isStreaming={agentIsStreaming}
                  lastUserMessage={agentIsStreaming ? lastUserMessage : null}
                  scrollRef={scroll.scrollRef}
                  bothSidebarsCollapsed={
                    !isMobile && sidebarCollapsed && rightSidebarCollapsed
                  }
                  noOutputBody={t('chat.noOutput')}
                  onRetry={handleSendContinue}
                  conversationId={activeConversationId}
                />
                {!agentIsStreaming && !searchQuery && progressRow}
                <div ref={scroll.endRef} />
              </div>
            </div>
          )}
          {!servicePreviewOpen && !scroll.isAtBottom && (
            <button
              type="button"
              onClick={() => scroll.scrollToBottom('smooth')}
              className="absolute bottom-2 left-1/2 -translate-x-1/2 z-10 flex items-center gap-1.5 px-3 py-2 rounded-full bg-card border border-border shadow-lg text-sm font-medium text-foreground hover:bg-primary hover:text-primary-foreground hover:border-primary focus:outline-none focus:ring-2 focus:ring-primary/40 focus:ring-offset-2 focus:ring-offset-background transition-colors"
              aria-label={t('header.jumpLatest')}
            >
              <ChevronDown className="size-4 shrink-0" aria-hidden />
              <span className="sr-only">{t('header.latest')}</span>
              {scroll.newMessageCount > 0 && (
                <span className="ml-0.5 flex h-5 min-w-5 items-center justify-center rounded-full bg-primary px-1 text-[10px] font-bold text-white animate-pulse">
                  {scroll.newMessageCount > 99 ? '99+' : scroll.newMessageCount}
                </span>
              )}
            </button>
          )}
        </div>
        {/* Local MCP tool cards: rendered below message list, above input */}
        {localToolItems.length > 0 && (
          <div
            hidden={servicePreviewOpen}
            className={servicePreviewOpen ? 'hidden' : 'mx-auto w-full max-w-[808px] max-h-[min(45dvh,50%)] shrink-0 overflow-y-auto overscroll-contain px-3 sm:px-4 md:px-6 flex flex-col gap-1'}
          >
            {localToolItems.map((item) => {
              if (item.kind === 'ask') {
                if (item.questions?.length) return (
                  <QuestionForm key={item.questionId} questions={item.questions} id={item.questionId} revision={item.revision}
                    onAnswer={answers => send({
                      action: WS_ACTION.ANSWER_USER_QUESTION, questionId: item.questionId, promptId: item.questionId,
                      ...(answers ? { answers } : { skipped: true }),
                    })} />
                );
                return (
                  <QuestionCard
                    key={item.questionId}
                    questionId={item.questionId}
                    question={item.question}
                    placeholder={item.placeholder}
                    suggestions={item.suggestions}
                    onAnswer={handleAnswerQuestion}
                  />
                );
              }
              if (item.kind === 'confirm') {
                return (
                  <ConfirmCard
                    key={item.questionId}
                    questionId={item.questionId}
                    message={item.message}
                    confirmLabel={item.confirmLabel}
                    cancelLabel={item.cancelLabel}
                    onConfirm={handleConfirmQuestion}
                  />
                );
              }
              return null;
            })}
          </div>
        )}
        {viewingFile && (
          <Suspense
            fallback={
              <div className="absolute inset-0 z-10 flex items-center justify-center bg-background rounded-xl border border-border">
                <Loader2 className="size-5 animate-spin text-muted-foreground mr-2" />
                <span className="text-sm text-muted-foreground">
                  {t('common.loading')}
                </span>
              </div>
            }
          >
            <div
              className="absolute inset-0 z-10 flex flex-col min-h-0 bg-background"
              role="dialog"
              aria-modal="true"
              aria-label={t('header.files')}
            >
              <LazyFileViewerPanel
                entry={viewingFile}
                onClose={() => setViewingFile(null)}
                inline
                apiBasePath={
                  viewingFile.source === 'agent'
                    ? `${API_PATHS.AGENT_FILES_FILE}?conversationId=${encodeURIComponent(activeConversationId)}`
                    : undefined
                }
                rawApiBasePath={
                  viewingFile.source === 'agent'
                    ? `${API_PATHS.AGENT_FILES_FILE_RAW}?conversationId=${encodeURIComponent(activeConversationId)}`
                    : undefined
                }
                onDirtyChange={handlePageDirtyChange}
              />
            </div>
          </Suspense>
        )}
        {servicePreviewOpen && !viewingFile && (
          <div
            className="absolute inset-0 z-10 flex min-h-0 flex-col bg-background"
            role="dialog"
            aria-modal="true"
            aria-label={t('preview.title')}
          >
            <PlaygroundServicePreviewPanel
              services={previewServices}
              initialServiceId={selectedPreviewServiceId}
              loading={previewServicesLoading}
              onClose={() => setServicePreviewOpen(false)}
              onRefresh={() => void refreshPreviewServices()}
            />
          </div>
        )}
      </div>
      {!viewingFile && !servicePreviewOpen && !activeConversationReadonly && queuedMessages.length > 0 && (
        <MessageQueue key={activeConversationId} conversationId={activeConversationId} queue={queuedMessages} />
      )}
      {operation?.id === activeConversationId && (
        <p role="status" className="shrink-0 p-3 text-center text-sm text-muted-foreground">
          {t(operation.action === 'fork' ? 'session.forking' : 'session.compacting')}
        </p>
      )}
      {showComposer && (
        <ChatInputArea
          state={state}
          emptyThread={messagesLoaded && !messagesLoadError && !messages.length &&
            !queuedMessages.length && !localToolItems.length && !searchQuery &&
            !agentIsStreaming && !progressRow && state === CHAT_STATES.AUTHENTICATED}
          modelMenu={
            <ProviderModelMenu
              {...modelControls}
              currentModel={currentModel}
              placement="above"
              panelLabel={t('header.changeModelEffort')}
              triggerClassName="inline-flex min-w-0 max-w-[min(55%,calc(100%_-_148px))] items-center gap-1.5 px-2 h-11 sm:h-9 text-[13px]"
            >
              <span
                className="min-w-0 truncate font-medium"
                title={currentModel ? t('header.modelTitle', { model: currentModel }) : undefined}
              >
                {currentModel?.trim() || t('modelSelector.default')}
              </span>
              <span className="shrink-0 capitalize text-muted-foreground">{t(`effort.${currentEffort}`)}</span>
              <ChevronDown className="size-3.5 shrink-0 text-muted-foreground" aria-hidden />
            </ProviderModelMenu>
          }
          inputValue={inputValue}
          onInputChange={(v, c) => setInputState({ value: v, cursor: c })}
          onCursorChange={(c) =>
            setInputState((prev) => ({ ...prev, cursor: c }))
          }
          onKeyDown={handleKeyDown}
          onPaste={handlePaste}
          placeholder={getChatInputPlaceholderWithT(state, t)}
          chatInputRef={chatInputRef}
          mentionOpen={mentionOpen}
          atMentionQuery={atMention.query}
          playgroundEntries={playgroundEntries}
          onMentionSelect={handleMentionSelect}
          onMentionClose={handleMentionClose}
          pendingImages={pendingImages}
          pendingAttachments={pendingAttachments}
          pendingVoice={pendingVoice}
          voiceRecorder={voiceRecorder}
          voiceUploadError={voiceUploadError}
          attachmentUploadError={attachmentUploadError}
          onRemovePendingImage={removePendingImage}
          onRemovePendingAttachment={removePendingAttachment}
          onRemovePendingVoice={removePendingVoice}
          onFileChange={handleFileChange}
          onSend={handleSend}
          onSteer={handleSteer}
          onRequestInputFocus={() => focusInput({ persistent: true })}
          onInterrupt={interruptAgent}
          onVoiceToggle={handleVoiceToggle}
          maxPendingTotal={MAX_PENDING_TOTAL}
          workingElapsedMs={workingElapsedMs}
          steerMode={supportsImmediateSteer ? 'live' : 'next'}
        />
      )}
      <RightDrawer
        open={terminalOpen}
        onClose={closeTerminal}
        title={t('drawer.shell')}
        icon={<TerminalSquare />}
        width="min(90vw, 680px)"
        className="font-mono"
        expandable={!isMobile}
      >
        <Suspense
          fallback={
            <div className="flex-1 flex items-center justify-center bg-[#0d0d14]">
              <Loader2 className="size-5 animate-spin text-primary mr-2" />
              <span className="text-sm text-muted-foreground">
                {t('drawer.startingTerminal')}
              </span>
            </div>
          }
        >
          <LazyTerminalPanel open={terminalOpen} />
        </Suspense>
      </RightDrawer>
      <RightDrawer
        open={canShowDiff && diffOpen}
        onClose={closeDiff}
        title={t('drawer.playgroundDiff')}
        icon={<GitCompareArrows className="size-4" />}
        width="min(90vw, 720px)"
        className="font-mono"
      >
        <Suspense
          fallback={
            <div className="flex-1 flex items-center justify-center bg-[#0d0d14]">
              <Loader2 className="size-5 animate-spin text-emerald-400 mr-2" />
              <span className="text-sm text-muted-foreground">
                {t('drawer.loadingDiff')}
              </span>
            </div>
          }
        >
          {diffOpen && <LazyDiffPanel
            key={activeConversationId}
            conversationId={activeConversationReadonly ? undefined : activeConversationId}
            comments={reviews[activeConversationId]}
            onComments={activeConversationReadonly ? undefined : comments =>
              setReviews(prev => ({ ...prev, [activeConversationId]: comments }))}
            onReview={activeConversationReadonly ? undefined : message => {
              setInputState(prev => {
                const value = prev.value ? prev.value + '\n\n' + message : message;
                return { value, cursor: value.length };
              });
              setReviews(prev => ({ ...prev, [activeConversationId]: [] }));
              closeDiff();
              focusInput({ persistent: true });
            }}
          />}
        </Suspense>
      </RightDrawer>
      <RightDrawer
        open={cliOpen}
        onClose={closeCli}
        title={t('header.commands')}
        icon={<Command className="size-4" />}
        width="min(90vw, 520px)"
      >
        <CliDrawerContent
          onSelectCommand={(cmd) => {
            setInputState({ value: cmd, cursor: cmd.length });
            closeCli();
            chatInputRef.current?.focus();
          }}
        />
      </RightDrawer>
      <NotifyToastContainer toasts={toasts} onDismiss={handleDismissToast} />
    </ChatLayout>
  );
}
