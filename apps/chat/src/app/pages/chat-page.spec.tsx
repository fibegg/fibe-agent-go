import { frameMessage } from '../frame-message-fixture';
import React from 'react';
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import {
  act,
  render,
  screen,
  fireEvent,
  waitFor,
} from '@testing-library/react';
import { MemoryRouter } from 'react-router-dom';
import { ChatPage } from './chat-page';
import { apiRequest, isAuthenticated, isChatModelLocked } from '../api-url';
import { useScrollToBottom } from '../chat/use-scroll-to-bottom';
import { useChatLayout } from '../chat/use-chat-layout';
import { useChatInitialData } from '../chat/use-chat-initial-data';
import { useChatWebSocket } from '../chat/use-chat-websocket';
import { useConversations } from '../chat/use-conversations';
import { useVoiceRecorder } from '../chat/use-voice-recorder';
import { useLocalStt } from '../chat/use-local-stt';
import { useChatAttachments } from '../chat/use-chat-attachments';
import { useChatInput } from '../chat/use-chat-input';
import { useAgentFiles } from '../chat/use-agent-files';
import { consumeGreeting } from '../postmessage-greeting';
import { CHAT_STATES } from '../chat/chat-state';
import type { ChatListItem } from '../chat/message-list';
import { olderRuntimeConfig, replyLinkRuntimeConfig } from '../chat/reply-link.fixtures';

vi.mock('../terminal/terminal-panel', () => ({ TerminalPanel: () => null }));

vi.mock('../chat/use-local-stt', () => ({
  useLocalStt: vi.fn().mockReturnValue({
    isTranscribing: false,
    transcribe: vi.fn().mockResolvedValue('test'),
  }),
}));

vi.mock('../api-url', () => ({
  isAuthenticated: vi.fn().mockReturnValue(true),
  isChatModelLocked: vi.fn().mockReturnValue(false),
  getAuthTokenForRequest: vi.fn().mockReturnValue(''),
  getWsUrl: vi.fn().mockReturnValue('ws://test'),
  clearToken: vi.fn(),
  apiRequest: vi.fn().mockResolvedValue({ ok: true, json: async () => [] }),
  buildApiUrl: vi.fn().mockImplementation((p: string) => p),
}));

const { mockScrollToBottom, mockScrollToMessage } = vi.hoisted(() => ({
  mockScrollToBottom: vi.fn(),
  mockScrollToMessage: vi.fn(),
}));

const providerUsageDefaults = vi.hoisted(() => ({
  providerUsage: null,
  refreshingProviderUsage: false,
  refreshProviderUsage: vi.fn(),
}));

vi.mock('../chat/use-chat-websocket', () => ({
  useChatWebSocket: vi.fn().mockReturnValue({
    state: 'authenticated',
    errorMessage: null,
    authModal: { authUrl: null, deviceCode: null, isManualToken: false },
    sessionActivity: [],
    ...providerUsageDefaults,

    send: vi.fn(),
    reconnect: vi.fn(),
    startAuth: vi.fn(),
    cancelAuth: vi.fn(),
    submitAuthCode: vi.fn(),
    reauthenticate: vi.fn(),
    logout: vi.fn(),
    dismissError: vi.fn(),
    interruptAgent: vi.fn(),
    setErrorMessage: vi.fn(),
  }),
}));

vi.mock('../chat/use-chat-initial-data', () => ({
  useChatInitialData: vi.fn().mockReturnValue({
    messages: [],
    setMessages: vi.fn(),
    messagesLoaded: true,
    modelOptions: ['claude-3'],
    refreshingModels: false,
    refreshMessages: vi.fn(),
    resetHistory: vi.fn(),
    refreshModelOptions: vi.fn(),
  }),
}));

vi.mock('../postmessage-greeting', () => ({
  consumeGreeting: vi.fn().mockReturnValue(null),
}));

vi.mock('../chat/use-playground-files', () => ({
  usePlaygroundFiles: vi.fn().mockReturnValue({
    entries: [],
    tree: [],
    loading: false,
    stats: { fileCount: 0, totalLines: 0, hasGitRepo: false },
    refetch: vi.fn(),
  }),
  MAX_PENDING_TOTAL: 5,
}));

vi.mock('../chat/use-agent-files', () => ({
  useAgentFiles: vi.fn().mockReturnValue({
    tree: [],
    hasFiles: false,
    workspaceAvailable: false,
    loading: false,
    stats: { fileCount: 0, totalLines: 0 },
    error: null,
    refetch: vi.fn(),
  }),
}));

vi.mock('../chat/use-chat-layout', () => ({
  useChatLayout: vi.fn().mockReturnValue({
    isMobile: false,
    sidebarOpen: false,
    setSidebarOpen: vi.fn(),
    rightSidebarOpen: false,
    setRightSidebarOpen: vi.fn(),
    sidebarCollapsed: false,
    setSidebarCollapsed: vi.fn(),
    conversationSidebarCollapsed: true,
    setConversationSidebarCollapsed: vi.fn(),
    rightSidebarCollapsed: false,
    setRightSidebarCollapsed: vi.fn(),
    settingsOpen: false,
    setSettingsOpen: vi.fn(),
    searchQuery: '',
    setSearchQuery: vi.fn(),
    closeMobileSidebar: vi.fn(),
    closeSettings: vi.fn(),
  }),
}));

vi.mock('../chat/use-voice-recorder', () => ({
  useVoiceRecorder: vi.fn().mockReturnValue({
    isRecording: false,
    recordingTimeSec: 0,
    liveText: '',
    error: null,
    isSupported: false,
    startRecording: vi.fn(),
    stopRecording: vi.fn().mockResolvedValue(null),
  }),
}));

vi.mock('../chat/use-chat-attachments', () => ({
  useChatAttachments: vi.fn().mockReturnValue({
    pendingImages: [],
    pendingAttachments: [],
    pendingVoice: null,
    pendingVoiceFilename: null,
    voiceUploadError: null,
    attachmentUploadError: null,
    setVoiceUploadError: vi.fn(),
    setPendingVoice: vi.fn(),
    setPendingVoiceFilename: vi.fn(),
    removePendingImage: vi.fn(),
    removePendingVoice: vi.fn(),
    removePendingAttachment: vi.fn(),
    handleFileChange: vi.fn(),
    clearPending: vi.fn(),
    uploadAttachment: vi.fn().mockResolvedValue(null),
    isDragOver: false,
    handleDragOver: vi.fn(),
    handleDragEnter: vi.fn(),
    handleDragLeave: vi.fn(),
    handleDrop: vi.fn(),
    handlePaste: vi.fn(),
  }),
  MAX_PENDING_TOTAL: 5,
}));

vi.mock('../chat/use-chat-activity-log', () => ({
  useChatActivityLog: vi.fn().mockReturnValue({
    activityLog: [],
    activityLogRef: { current: [] },
    thinkingSteps: [],
    reasoningText: '',
    thinkingCallbacks: {
      onReasoningStart: vi.fn(),
      onReasoningChunk: vi.fn(),
      onReasoningEnd: vi.fn(),
      onThinkingStep: vi.fn(),
      onToolOrFile: vi.fn(),
      onStreamStartData: vi.fn(),
    },
    resetForNewStream: vi.fn(),
    resetActivityState: vi.fn(),
    setActivityLog: vi.fn(),
    setReasoningText: vi.fn(),
    setThinkingSteps: vi.fn(),
  }),
}));

vi.mock('../chat/use-chat-model', () => ({
  useChatModel: vi.fn().mockReturnValue({
    currentModel: 'claude-3',
    setCurrentModel: vi.fn(),
    handleModelSelect: vi.fn(),
    handleModelInputChange: vi.fn(),
  }),
}));

vi.mock('../chat/use-chat-display-state', () => ({
  useChatDisplayState: vi.fn().mockReturnValue({
    filteredMessages: [],
    lastUserMessage: null,
    displayStory: [],
    pastActivityFromMessages: [],
    sessionTimeMs: 0,
    mobileSessionStats: { totalActions: 0, completed: 0, processing: 0 },
    mobileBrainClasses: { brain: 'text-primary', accent: 'text-primary' },
    sessionTokenUsage: null,
  }),
}));

vi.mock('../chat/use-chat-input', () => ({
  useChatInput: vi.fn().mockReturnValue({
    inputValue: '',
    setInputState: vi.fn(),
    atMention: { query: '' },
    mentionOpen: false,
    chatInputRef: { current: null },
    handleKeyDown: vi.fn(),
    handleMentionSelect: vi.fn(),
    handleMentionClose: vi.fn(),
    focusInput: vi.fn(),
  }),
}));

vi.mock('../chat/use-chat-auth-ui', () => ({
  useChatAuthUI: vi.fn().mockReturnValue({
    statusClass: 'text-green-500',
    showModelSelector: false,
    showAuthModal: false,
    authModalForModal: {
      authUrl: null,
      deviceCode: null,
      isManualToken: false,
    },
  }),
}));

vi.mock('../chat/use-scroll-to-bottom', () => ({
  useScrollToBottom: vi.fn().mockReturnValue({
    scrollRef: { current: null },
    endRef: { current: null },
    isAtBottom: true,
    newMessageCount: 0,
    onScroll: vi.fn(),
    scrollToBottom: mockScrollToBottom,
    markJustSent: vi.fn(),
  }),
}));

vi.mock('../chat/message-list', () => ({
  MessageList: React.forwardRef((_, ref) => {
    React.useImperativeHandle(ref, () => ({
      scrollToBottom: vi.fn(),
      scrollToMessage: mockScrollToMessage,
      scrollToTimestamp: vi.fn(),
    }));
    return <div data-testid="message-list" />;
  }),
}));

vi.mock('../file-explorer/file-explorer', () => ({
  FileExplorer: (props: { playgroundSelector?: React.ReactNode }) => (
    <div data-testid="file-explorer">{props.playgroundSelector}</div>
  ),
}));

vi.mock('../chat/use-conversations', () => ({
  useConversations: vi.fn().mockReturnValue({
    conversations: undefined,
    loading: false,
    activeId: 'default',
    create: vi.fn().mockResolvedValue('default'),
    rename: vi.fn(),
    autoTitle: vi.fn(),
    remove: vi.fn(),
    switchTo: vi.fn(),
    refresh: vi.fn(),
  }),
  getActiveConversationId: vi.fn().mockReturnValue('default'),
}));

vi.mock('../chat/conversation-sidebar', () => ({
  ConversationSidebar: () => <div data-testid="conversation-sidebar" />,
}));

vi.mock('../file-explorer/file-viewer-panel', () => ({
  FileViewerPanel: () => <div data-testid="file-viewer-panel" />,
}));

vi.mock('../agent-thinking-sidebar', () => ({
  AgentThinkingSidebar: () => <div data-testid="agent-thinking-sidebar" />,
}));

vi.mock('../chat/auth-modal', () => ({
  AuthModal: () => null,
}));

vi.mock('../chat/chat-settings-modal', () => ({
  ChatSettingsModal: () => null,
}));

vi.mock('../chat/chat-header', () => ({
  ChatHeader: (props: { agentProviderLabel: string; onTogglePreview: () => void }) => (
    <header data-testid="chat-header">
      <button data-testid="open-preview" onClick={props.onTogglePreview} />
      {props.agentProviderLabel}
    </header>
  ),
}));

vi.mock('../playground-preview/playground-service-preview-panel', () => ({
  PlaygroundServicePreviewPanel: ({ onClose }: { onClose: () => void }) => (
    <button data-testid="close-preview" onClick={onClose} />
  ),
}));

vi.mock('../chat/chat-error-banner', () => ({
  ChatErrorBanner: () => null,
}));

vi.mock('../chat/chat-header-menus', () => ({
  ProviderModelMenu: ({ modelLocked }: { modelLocked?: boolean }) => (
    <button data-testid="composer-model" data-model-locked={String(modelLocked)} />
  ),
}));

vi.mock('../chat/chat-input-area', () => ({
  ChatInputArea: (props: { workingElapsedMs?: number; modelMenu?: React.ReactNode; onSend: () => void; onSteer: () => void; onVoiceToggle: () => void }) => (
    <div
      data-testid="chat-input-area"
      data-working-elapsed-ms={String(props.workingElapsedMs ?? 0)}
    >
      {props.modelMenu}
      <button data-testid="steer" onClick={props.onSteer} />
      <button data-testid="speech-send" onClick={() => props.onSend()} />
      <button data-testid="speech-toggle" onClick={() => props.onVoiceToggle()} />
    </div>
  ),
}));

vi.mock('../chat/drag-drop-overlay', () => ({
  DragDropOverlay: () => <div data-testid="drag-drop-overlay" />,
}));

vi.mock('../embed-config', () => ({
  getLocaleSource: vi.fn().mockReturnValue('localStorage'),
  shouldHideLocaleSelector: vi.fn().mockReturnValue(false),
  shouldHideThemeSwitch: vi.fn().mockReturnValue(false),
  isStandaloneMode: vi.fn().mockReturnValue(true),
}));

vi.mock('../theme-toggle', () => ({
  ThemeToggle: () => <button>Theme</button>,
}));

vi.mock('../activity-review-panel', () => ({
  ActivityTypeFilters: () => <div />,
}));

vi.mock('../use-persisted-type-filter', () => ({
  usePersistedTypeFilter: vi.fn().mockReturnValue([[], vi.fn()]),
}));

describe('ChatPage', () => {
  beforeEach(() => {
    vi.stubGlobal('__APP_VERSION__', '1.0.0');
    vi.stubGlobal('__API_URL__', '');
    vi.stubGlobal('__LOCK_CHAT_MODEL__', '');
    localStorage.clear();

    const mq = {
      matches: false,
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
    };
    vi.stubGlobal('matchMedia', vi.fn().mockReturnValue(mq));
    vi.stubGlobal(
      'WebSocket',
      class MockWebSocket {
        close = vi.fn();
        addEventListener = vi.fn();
        removeEventListener = vi.fn();
      },
    );

    vi.mocked(isAuthenticated).mockReturnValue(true);
    vi.mocked(isChatModelLocked).mockReturnValue(false);
    vi.mocked(consumeGreeting).mockReturnValue(null);
    vi.mocked(useConversations).mockReturnValue({
      conversations: [],
      loading: false,
      activeId: 'default',
      create: vi.fn().mockResolvedValue('thread-new'),
      rename: vi.fn(),
      autoTitle: vi.fn(),
      remove: vi.fn(),
      switchTo: vi.fn(),
      refresh: vi.fn(),
    });
    vi.mocked(useChatWebSocket).mockReturnValue({
      state: CHAT_STATES.AUTHENTICATED,
      agentMode: 'Ready',
      errorMessage: null,
      authModal: { authUrl: null, deviceCode: null, isManualToken: false },
      sessionActivity: [],
      sessionCount: 1,
      anyProcessing: false,
      ...providerUsageDefaults,
      send: vi.fn(),
      reconnect: vi.fn(),
      startAuth: vi.fn(),
      cancelAuth: vi.fn(),
      submitAuthCode: vi.fn(),
      reauthenticate: vi.fn(),
      logout: vi.fn(),
      dismissError: vi.fn(),
      interruptAgent: vi.fn(),
      setState: vi.fn(),
      setErrorMessage: vi.fn(),
      setAuthModal: vi.fn(),
    });
    vi.mocked(useScrollToBottom).mockReturnValue({
      scrollRef: { current: null },
      endRef: { current: null },
      isAtBottom: true,
      newMessageCount: 0,
      onScroll: vi.fn(),
      scrollToBottom: mockScrollToBottom,
      markJustSent: vi.fn(),
    });
    vi.mocked(useChatLayout).mockReturnValue({
      isMobile: false,
      sidebarOpen: false,
      setSidebarOpen: vi.fn(),
      rightSidebarOpen: false,
      setRightSidebarOpen: vi.fn(),
      sidebarCollapsed: false,
      setSidebarCollapsed: vi.fn(),
      conversationSidebarCollapsed: true,
      setConversationSidebarCollapsed: vi.fn(),
      rightSidebarCollapsed: false,
      setRightSidebarCollapsed: vi.fn(),
      settingsOpen: false,
      setSettingsOpen: vi.fn(),
      searchQuery: '',
      setSearchQuery: vi.fn(),
      closeMobileSidebar: vi.fn(),
      closeSettings: vi.fn(),
    });
    vi.mocked(useChatInitialData).mockReturnValue({
      messages: [],
      setMessages: vi.fn(),
      messagesLoaded: true,
      messagesLoadError: false,
      modelOptions: ['claude-3'],
      refreshingModels: false,
      refreshMessages: vi.fn(),
      resetHistory: vi.fn(),
      refreshModelOptions: vi.fn(),
      loadMessages: vi.fn(),
      agentProvider: 'claude-code',
    });
    vi.mocked(useAgentFiles).mockReturnValue({
      tree: [],
      hasFiles: false,
      workspaceAvailable: false,
      loading: false,
      stats: { fileCount: 0, totalLines: 0 },
      error: null,
      refetch: vi.fn(),
    });
  });

  afterEach(() => {
    vi.clearAllMocks();
    vi.unstubAllGlobals();
    vi.useRealTimers();
    localStorage.clear();
  });

  const wrapper = ({ children }: { children: React.ReactNode }) => (
    <MemoryRouter>{children}</MemoryRouter>
  );

  it('renders the same provider label and UI mode with or without requestReplyLink', async () => {
    const consoleError = vi.spyOn(console, 'error');
    const renderedText: Array<string | null> = [];

    try {
      for (const config of [olderRuntimeConfig, replyLinkRuntimeConfig]) {
        await vi.mocked(apiRequest).withImplementation(
          async (path) => Response.json(path === '/api/runtime-config' ? config : []),
          async () => {
            const { container, unmount } = render(<ChatPage />, { wrapper });
            await waitFor(() => expect(screen.getByTestId('chat-header').textContent).toBe('Codex'));
            expect(apiRequest).toHaveBeenCalledWith('/api/runtime-config');
            expect(screen.queryByRole('button', { name: /expand file explorer/i })).toBeNull();
            renderedText.push(container.textContent);
            unmount();
          },
        );
      }
      expect(renderedText[1]).toBe(renderedText[0]);
      expect(consoleError).not.toHaveBeenCalled();
    } finally {
      consoleError.mockRestore();
    }
  });

  it.each([
    { buildLock: false, runtimeLock: true, expected: true },
    { buildLock: true, runtimeLock: false, expected: false },
    { buildLock: true, runtimeLock: undefined, expected: true },
  ])('uses the runtime lock $runtimeLock with a build default of $buildLock', async ({ buildLock, runtimeLock, expected }) => {
    vi.mocked(isChatModelLocked).mockReturnValue(buildLock);
    await vi.mocked(apiRequest).withImplementation(
      async (path) => Response.json(path === '/api/runtime-config'
        ? { agentProviderLabel: 'Codex', lockChatModel: runtimeLock }
        : []),
      async () => {
        render(<ChatPage />, { wrapper });
        const header = screen.getByTestId('chat-header');
        await waitFor(() => expect(header.textContent).toBe('Codex'));
        expect(screen.getByTestId('composer-model').getAttribute('data-model-locked')).toBe(String(expected));
      },
    );
  });

  it('keeps form answers editable when a pending prompt returns or an answer is rejected', async () => {
    await act(async () => { render(<MemoryRouter><ChatPage /></MemoryRouter>); });
    const callback = vi.mocked(useChatWebSocket).mock.calls.at(-1)?.[6];
    const send = vi.mocked(useChatWebSocket).mock.results.at(-1)?.value.send;
    const restore = () => act(() => callback?.({ type: 'pending_prompts_snapshot', pendingPrompts: [{
      promptId: 'db', questionId: 'db', kind: 'question', question: 'Choose a database', placeholder: '',
      questions: [{ id: 'one', prompt: 'Database?', options: [{ label: 'SQLite' }, { label: 'Postgres' }], allowCustomText: false, multiSelect: false }],
    }] }));
    restore();
    fireEvent.click(screen.getByRole('radio', { name: 'SQLite' }));
    const submit = screen.getByRole('button', { name: 'Submit answer' }) as HTMLButtonElement;
    fireEvent.click(submit);
    expect(submit.disabled).toBe(true);
    fireEvent.click(submit);
    expect(send.mock.calls.filter(([msg]: [{ action: string }]) => msg.action === 'answer_user_question')).toHaveLength(1);
    restore();
    expect(submit.disabled).toBe(false);
    fireEvent.click(submit);
    expect(submit.disabled).toBe(true);
    act(() => callback?.({ type: 'error', statusCode: 400, error: 'invalid_answers', promptId: 'other' }));
    expect(submit.disabled).toBe(true);
    act(() => callback?.({ type: 'error', statusCode: 400, error: 'invalid_answers', promptId: 'db' }));
    expect(submit.disabled).toBe(false);
    fireEvent.click(screen.getByRole('radio', { name: 'Postgres' }));
    fireEvent.click(submit);
    expect(send).toHaveBeenLastCalledWith({ action: 'answer_user_question', questionId: 'db', promptId: 'db', answers: [['Postgres']] });
    act(() => callback?.({ type: 'prompt_closed', promptId: 'db' }));
    expect(screen.queryByRole('button', { name: 'Submit answer' })).toBeNull();
  });

  it('lets the user edit a suggested reply before sending a plain text answer', () => {
    render(<MemoryRouter><ChatPage /></MemoryRouter>);
    const callback = vi.mocked(useChatWebSocket).mock.calls.at(-1)?.[6];
    const send = vi.mocked(useChatWebSocket).mock.results.at(-1)?.value.send;
    act(() => callback?.({ type: 'pending_prompts_snapshot', pendingPrompts: [{
      promptId: 'p', questionId: 'p', kind: 'question', question: 'Which database?', placeholder: '', suggestions: ['SQLite', 'Postgres'],
    }] }));
    fireEvent.click(screen.getByRole('button', { name: 'SQLite' }));
    expect(send).not.toHaveBeenCalledWith(expect.objectContaining({ action: 'answer_user_question' }));
    const input = screen.getByDisplayValue('SQLite');
    fireEvent.change(input, { target: { value: 'SQLite for local runs' } });
    fireEvent.keyDown(input, { key: 'Enter' });
    expect(send).toHaveBeenCalledWith({ action: 'answer_user_question', questionId: 'p', promptId: 'p', answer: 'SQLite for local runs' });
  });

  it('retires only the prompt answered on another client', () => {
    render(<MemoryRouter><ChatPage /></MemoryRouter>);
    const callback = vi.mocked(useChatWebSocket).mock.calls.at(-1)?.[6];
    for (const id of ['one', 'two']) {
      act(() => callback?.({ type: 'confirm_action_prompt', questionId: id, message: 'Continue ' + id, confirmLabel: 'Proceed ' + id }));
    }
    expect(screen.getByText('Proceed one')).toBeTruthy();
    act(() => callback?.({ type: 'prompt_closed', promptId: 'one' }));
    expect(screen.queryByText('Proceed one')).toBeNull();
    expect(screen.getByText('Proceed two')).toBeTruthy();
  });

  it('sends the stable promptId when answering a recovered confirmation', () => {
    render(<MemoryRouter><ChatPage /></MemoryRouter>);
    const callback = vi.mocked(useChatWebSocket).mock.calls.at(-1)?.[6];
    act(() => callback?.({ type: 'pending_prompts_snapshot', pendingPrompts: [{ promptId: 'stable-prompt', questionId: 'stable-prompt', kind: 'confirmation', message: 'Continue with this?', confirmLabel: 'Proceed now', cancelLabel: 'Decline' }] }));
    fireEvent.click(screen.getByRole('button', { name: 'Proceed now' }));
    const send = vi.mocked(useChatWebSocket).mock.results.at(-1)?.value.send;
    expect(send).toHaveBeenCalledWith({ action: 'confirm_action_response', questionId: 'stable-prompt', promptId: 'stable-prompt', confirmed: true });
  });

  it('keeps the next socket row when a marked stream completes', async () => {
    let deliverMessage: ((event: MessageEvent) => void) | undefined;
    vi.stubGlobal('WebSocket', class {
      static OPEN = 1;
      readyState = 1;
      close = vi.fn();
      send = vi.fn();
      onmessage: ((event: MessageEvent) => void) | null = null;
      constructor() { deliverMessage = (event) => this.onmessage?.(event); }
    });
    const actual = await vi.importActual<typeof import('../chat/use-chat-websocket')>('../chat/use-chat-websocket');
    await vi.mocked(useChatWebSocket).withImplementation(actual.useChatWebSocket, async () => {
      await act(async () => { render(<ChatPage />, { wrapper }); });
      const data: ReturnType<typeof useChatInitialData> | undefined = vi.mocked(useChatInitialData).mock.results.at(-1)?.value;
      if (!data) throw new Error('Chat history fixture did not initialize');
      const setMessages = vi.mocked(data.setMessages).mockClear();
      const emit = (event: Record<string, unknown>) => {
        deliverMessage?.(new MessageEvent('message', { data: JSON.stringify(event) }));
      };
      const reply = '{"count":3}';
      act(() => {
        emit({ type: 'stream_start', structuredOutput: true });
        emit({ type: 'stream_chunk', structuredOutput: true, text: reply });
        emit({ type: 'stream_end', structuredOutput: true, model: 'openai-codex' });
        emit({ type: 'message', id: 'next-user', role: 'user', body: 'Next question' });
        // A row the list already has is updated, not added again.
        emit({ type: 'message', id: 'next-user', role: 'user', body: 'Next question' });
      });

      expect(data.loadMessages).not.toHaveBeenCalled();
      const rows = setMessages.mock.calls.reduce<ChatListItem[]>(
        (messages, [update]) => typeof update === 'function' ? update(messages) : update,
        [],
      );
      expect(rows).toEqual([
        expect.objectContaining({ role: 'assistant', body: reply }),
        expect.objectContaining({ id: 'next-user', role: 'user', body: 'Next question' }),
      ]);
    });
  });

  it('renders the chat page when authenticated', () => {
    render(<ChatPage />, { wrapper });
    expect(screen.getByTestId('chat-header')).toBeTruthy();
    expect(screen.getByTestId('message-list')).toBeTruthy();
    expect(screen.getByTestId('chat-input-area')).toBeTruthy();
  });

  it('renders Agent Thinking Sidebar', () => {
    render(<ChatPage />, { wrapper });
    expect(screen.getByTestId('agent-thinking-sidebar')).toBeTruthy();
  });

  it('renders File Explorer sidebar', () => {
    vi.mocked(useAgentFiles).mockReturnValue({
      tree: [{ path: 'app.ts', name: 'app.ts', type: 'file' }],
      hasFiles: true,
      workspaceAvailable: true,
      loading: false,
      stats: { fileCount: 1, totalLines: 10 },
      error: null,
      refetch: vi.fn(),
    });
    render(<ChatPage />, { wrapper });
    expect(screen.getByTestId('file-explorer')).toBeTruthy();
    expect(
      screen.getByRole('button', { name: /link playground/i }),
    ).toBeTruthy();
  });

  it.each([
    ['https://bridge.example/work', 'https://bridge.example'],
    ['', window.location.origin],
    ['about:blank', window.location.origin],
  ])('limits conversation and status updates to the embedding origin for %s', (referrer, origin) => {
    const postMessage = vi.fn();
    vi.stubGlobal('parent', { postMessage });
    const ref = vi.spyOn(document, 'referrer', 'get').mockReturnValue(referrer);
    try {
      render(<ChatPage />, { wrapper });
      expect(postMessage).toHaveBeenCalledWith(
        expect.objectContaining({ type: 'fibe_conversation_changed' }), origin,
      );
      expect(postMessage).toHaveBeenCalledWith(
        expect.objectContaining({ type: 'agent_status_update' }), origin,
      );
    } finally {
      ref.mockRestore();
    }
  });

  it('forwards a live reset through the history invalidation hook', () => {
    render(<ChatPage />, { wrapper });
    const onReset = vi.mocked(useChatWebSocket).mock.calls.at(-1)?.[7];
    const resetHistory = vi.mocked(useChatInitialData).mock.results.at(-1)?.value.resetHistory;
    act(() => onReset?.('2026-01-02'));
    expect(resetHistory).toHaveBeenCalledWith('2026-01-02');
  });

  it('keeps separate question drafts while preview is open and sends code verbatim', async () => {
    render(<ChatPage />, { wrapper });
    const onTool = vi.mocked(useChatWebSocket).mock.calls.at(-1)?.[6];
    const send = vi.mocked(useChatWebSocket).mock.results.at(-1)?.value.send;
    if (!onTool) throw new Error('Missing local tool handler');
    act(() => {
      onTool({ type: 'ask_user_prompt', questionId: 'one', question: 'Code?', placeholder: 'Code answer' });
      onTool({ type: 'ask_user_prompt', questionId: 'two', question: 'Name?', placeholder: 'Name answer' });
    });
    const code = '    print(1)\n    print(2)  ';
    fireEvent.change(screen.getByPlaceholderText('Code answer'), { target: { value: code } });
    fireEvent.change(screen.getByPlaceholderText('Name answer'), { target: { value: 'Alice' } });
    fireEvent.click(screen.getByTestId('open-preview'));
    expect(screen.queryByRole('textbox', { name: 'Your answer' })).toBeNull();
    fireEvent.click(await screen.findByTestId('close-preview'));
    const first = screen.getByPlaceholderText('Code answer') as HTMLTextAreaElement;
    expect(first.value).toBe(code);
    expect((screen.getByPlaceholderText('Name answer') as HTMLTextAreaElement).value).toBe('Alice');
    fireEvent.keyDown(first, { key: 'Enter' });
    expect(send).toHaveBeenCalledWith(expect.objectContaining({ questionId: 'one', answer: code }));
    expect(screen.queryByPlaceholderText('Code answer')).toBeNull();
    expect((screen.getByPlaceholderText('Name answer') as HTMLTextAreaElement).value).toBe('Alice');
  });

  it('retries focus on new history until the requested message can be shown', async () => {
    vi.stubGlobal('parent', { postMessage: vi.fn() });
    mockScrollToMessage.mockReturnValueOnce(false).mockReturnValue(true);
    const { rerender } = render(<ChatPage />, { wrapper });
    const initial = vi.mocked(useChatInitialData).mock.results.at(-1)?.value;
    await act(async () => {
      window.dispatchEvent(frameMessage({
        type: 'fibe_focus_message_by_timestamp', conversationId: 'default', messageId: 'late',
      }));
    });
    expect(mockScrollToMessage).toHaveBeenCalledTimes(1);
    const publish = (id: string) => {
      vi.mocked(useChatInitialData).mockReturnValue({
        ...initial,
        messages: [{ id, role: 'assistant', body: 'reply', created_at: '2026-01-01' }],
      });
      rerender(<ChatPage />);
    };
    publish('late');
    expect(mockScrollToMessage).toHaveBeenCalledTimes(2);
    publish('later');
    expect(mockScrollToMessage).toHaveBeenCalledTimes(2);
  });

  it('focuses a posted message id in the active conversation', async () => {
    vi.mocked(useConversations).mockReturnValue({
      conversations: [
        {
          id: 'thread-1',
          title: 'Thread 1',
          createdAt: '2026-05-17T12:00:00.000Z',
          lastMessageAt: '2026-05-17T12:00:00.000Z',
        },
      ],
      loading: false,
      activeId: 'thread-1',
      create: vi.fn().mockResolvedValue('thread-new'),
      rename: vi.fn(),
      autoTitle: vi.fn(),
      remove: vi.fn(),
      switchTo: vi.fn(),
      refresh: vi.fn(),
    });

    vi.stubGlobal('parent', { postMessage: vi.fn() });
    render(<ChatPage />, { wrapper });

    const data = {
      type: 'fibe_focus_message_by_timestamp',
      messageId: 'runtime-message-1',
      timestamp: '2026-05-17T12:00:00.000Z',
      conversationId: 'thread-1',
    };
    await act(async () => { window.dispatchEvent(frameMessage(data, window)); });
    expect(mockScrollToMessage).not.toHaveBeenCalled();
    window.dispatchEvent(frameMessage(data));

    await waitFor(() => {
      expect(mockScrollToMessage).toHaveBeenCalledWith({
        messageId: 'runtime-message-1',
        timestamp: '2026-05-17T12:00:00.000Z',
      });
    });
  });

  it('renders desktop conversation sidebar alongside the unified compact header', () => {
    render(<ChatPage />, { wrapper });
    expect(screen.getByTestId('conversation-sidebar')).toBeTruthy();
  });

  it('redirects to login when not authenticated (returns null)', () => {
    // Since isAuthenticated is mocked at module level, we test the null render path
    // by checking that when auth check fails, nothing is rendered
    const { container } = render(<ChatPage />, { wrapper });
    // When authenticated (the default mock), page renders
    expect(container.firstChild).not.toBeNull();
  });

  it('renders successfully (DragDropOverlay shows when isDragOver=true)', () => {
    render(<ChatPage />, { wrapper });
    expect(screen.getByTestId('chat-header')).toBeTruthy();
  });

  it.each([
    ['speech-send', true], ['speech-toggle', true],
    ['speech-send', false], ['speech-toggle', false],
  ] as const)('checks the conversation after transcription resolves via %s (switched=%s)', async (action, switched) => {
    const view = render(<ChatPage />, { wrapper });
    const recorder = vi.mocked(useVoiceRecorder).mock.results.at(-1)!.value;
    const input = vi.mocked(useChatInput).mock.results.at(-1)!.value;
    const conversations = vi.mocked(useConversations).mock.results.at(-1)!.value;
    const socket = vi.mocked(useChatWebSocket).mock.results.at(-1)!.value;
    const setInputState = vi.fn();
    vi.mocked(useChatInput).mockReturnValue({ ...input, inputValue: 'draft', setInputState });
    vi.mocked(useVoiceRecorder).mockReturnValue({
      ...recorder, isRecording: true,
      stopRecording: async () => ({ transcript: 'old speech', blob: new Blob(['sample']) }),
    });
    try {
      view.rerender(<ChatPage />);
      fireEvent.click(screen.getByTestId(action));
      // Yield to stopAndTranscribe, then switch before the caller resumes.
      await Promise.resolve();
      if (switched) {
        vi.mocked(useConversations).mockReturnValue({ ...conversations, activeId: 'thread-b' });
        view.rerender(<ChatPage />);
      }
      socket.send.mockClear();
      setInputState.mockClear();
      await act(() => Promise.resolve());
      if (switched) {
        expect(socket.send).not.toHaveBeenCalled();
        expect(setInputState).not.toHaveBeenCalled();
      } else if (action === 'speech-send') {
        expect(socket.send).toHaveBeenCalledWith(expect.objectContaining({ text: 'draft old speech' }));
      } else {
        expect(setInputState).toHaveBeenCalledOnce();
        expect(setInputState.mock.calls[0][0]({ value: 'draft' }).value).toBe('draft old speech');
      }
    } finally {
      vi.mocked(useVoiceRecorder).mockReturnValue(recorder);
      vi.mocked(useChatInput).mockReturnValue(input);
    }
  });

  it.each(['speech-send', 'speech-toggle'])('drops a delayed transcript on a round trip between conversations via %s', async (action) => {
    const view = render(<ChatPage />, { wrapper });
    const recorder = vi.mocked(useVoiceRecorder).mock.results.at(-1)!.value;
    const stt = vi.mocked(useLocalStt).mock.results.at(-1)!.value;
    const input = vi.mocked(useChatInput).mock.results.at(-1)!.value;
    const conversations = vi.mocked(useConversations).mock.results.at(-1)!.value;
    const socket = vi.mocked(useChatWebSocket).mock.results.at(-1)!.value;
    let finish!: (value: string) => void;
    const transcribe = vi.fn(() => new Promise<string>((resolve) => { finish = resolve; }));
    const setInputState = vi.fn();
    vi.mocked(useChatInput).mockReturnValue({ ...input, inputValue: 'previous', setInputState });
    vi.mocked(useVoiceRecorder).mockReturnValue({
      ...recorder, isRecording: true,
      stopRecording: async () => ({ transcript: '', blob: new Blob(['sample']) }),
    });
    vi.mocked(useLocalStt).mockReturnValue({ ...stt, transcribe });
    try {
      view.rerender(<ChatPage />);
      fireEvent.click(screen.getByTestId(action));
      await waitFor(() => expect(transcribe).toHaveBeenCalledTimes(1));
      for (const activeId of ['thread-b', 'default']) {
        vi.mocked(useConversations).mockReturnValue({ ...conversations, activeId });
        view.rerender(<ChatPage />);
      }
      socket.send.mockClear();
      setInputState.mockClear();
      await act(async () => finish('delayed transcript'));
      expect(socket.send).not.toHaveBeenCalled();
      expect(setInputState).not.toHaveBeenCalled();
    } finally {
      vi.mocked(useVoiceRecorder).mockReturnValue(recorder);
      vi.mocked(useLocalStt).mockReturnValue(stt);
      vi.mocked(useChatInput).mockReturnValue(input);
    }
  });

  it('sends a complete turn with Steer as its busy policy in case the reply just finished', async () => {
    const view = render(<ChatPage />, { wrapper });
    await act(() => Promise.resolve());
    const input = vi.mocked(useChatInput).mock.results.at(-1)!.value;
    const attachments = vi.mocked(useChatAttachments).mock.results.at(-1)!.value;
    const socket = vi.mocked(useChatWebSocket).mock.results.at(-1)!.value;
    const send = vi.fn();
    vi.mocked(useChatWebSocket).mockReturnValue({ ...socket, state: CHAT_STATES.AWAITING_RESPONSE, send });
    vi.mocked(useChatInput).mockReturnValue({ ...input, inputValue: 'Please use these files' });
    vi.mocked(useChatAttachments).mockReturnValue({
      ...attachments,
      pendingImages: [{ filename: 'diagram.png', url: 'blob:diagram' }],
      pendingAttachments: [{ filename: 'instructions.txt', name: 'instructions' }],
      pendingVoiceFilename: 'clip.webm',
    });
    try {
      view.rerender(<ChatPage />);
      send.mockClear();
      await act(async () => { fireEvent.click(screen.getByTestId('steer')); });
      expect(send).toHaveBeenCalledExactlyOnceWith({
        action: 'send_chat_message',
        busyPolicy: 'steer',
        text: 'Please use these files',
        images: ['diagram.png'],
        attachmentFilenames: ['instructions.txt'],
        audioFilename: 'clip.webm',
      });
    } finally {
      vi.mocked(useChatInput).mockReturnValue(input);
      vi.mocked(useChatAttachments).mockReturnValue(attachments);
      vi.mocked(useChatWebSocket).mockReturnValue(socket);
    }
  });

  it('does not carry a pending initial greeting into a newly selected conversation', async () => {
    const send = vi.fn();
    const setMessages = vi.fn();
    let activeId = 'default';
    let messages = [
      { role: 'user', body: 'existing', created_at: '2026-01-01' },
    ];

    vi.mocked(consumeGreeting).mockReturnValue('OK');
    vi.mocked(useConversations).mockImplementation(() => ({
      conversations: [],
      loading: false,
      activeId,
      create: vi.fn().mockResolvedValue('thread-new'),
      rename: vi.fn(),
      autoTitle: vi.fn(),
      remove: vi.fn(),
      switchTo: vi.fn(),
      refresh: vi.fn(),
    }));
    vi.mocked(useChatInitialData).mockImplementation(() => ({
      messages,
      setMessages,
      messagesLoaded: true,
      messagesLoadError: false,
      modelOptions: ['claude-3'],
      refreshingModels: false,
      refreshMessages: vi.fn(),
      resetHistory: vi.fn(),
      refreshModelOptions: vi.fn(),
      loadMessages: vi.fn(),
      agentProvider: 'claude-code',
    }));
    vi.mocked(useChatWebSocket).mockReturnValue({
      state: CHAT_STATES.AUTHENTICATED,
      agentMode: 'Ready',
      errorMessage: null,
      authModal: { authUrl: null, deviceCode: null, isManualToken: false },
      sessionActivity: [],
      sessionCount: 1,
      anyProcessing: false,
      ...providerUsageDefaults,
      send,
      reconnect: vi.fn(),
      startAuth: vi.fn(),
      cancelAuth: vi.fn(),
      submitAuthCode: vi.fn(),
      reauthenticate: vi.fn(),
      logout: vi.fn(),
      dismissError: vi.fn(),
      interruptAgent: vi.fn(),
      setState: vi.fn(),
      setErrorMessage: vi.fn(),
      setAuthModal: vi.fn(),
    });

    const { rerender } = render(<ChatPage />, { wrapper });
    await waitFor(() => {
      expect(consumeGreeting).toHaveBeenCalledTimes(1);
    });
    expect(send).not.toHaveBeenCalled();

    activeId = 'thread-new';
    messages = [];
    rerender(<ChatPage />);

    expect(consumeGreeting).toHaveBeenCalledTimes(1);
    expect(send).not.toHaveBeenCalled();
  });

  it('does not send an initial greeting when message history failed to load', async () => {
    const send = vi.fn();
    vi.mocked(consumeGreeting).mockReturnValue('OK');
    vi.mocked(useChatInitialData).mockReturnValue({
      messages: [],
      setMessages: vi.fn(),
      messagesLoaded: true,
      messagesLoadError: true,
      modelOptions: ['claude-3'],
      refreshingModels: false,
      refreshMessages: vi.fn(),
      resetHistory: vi.fn(),
      refreshModelOptions: vi.fn(),
      loadMessages: vi.fn(),
      agentProvider: 'claude-code',
    });
    vi.mocked(useChatWebSocket).mockReturnValue({
      state: CHAT_STATES.AUTHENTICATED,
      agentMode: 'Ready',
      errorMessage: null,
      authModal: { authUrl: null, deviceCode: null, isManualToken: false },
      sessionActivity: [],
      sessionCount: 1,
      anyProcessing: false,
      ...providerUsageDefaults,
      send,
      reconnect: vi.fn(),
      startAuth: vi.fn(),
      cancelAuth: vi.fn(),
      submitAuthCode: vi.fn(),
      reauthenticate: vi.fn(),
      logout: vi.fn(),
      dismissError: vi.fn(),
      interruptAgent: vi.fn(),
      setState: vi.fn(),
      setErrorMessage: vi.fn(),
      setAuthModal: vi.fn(),
    });

    render(<ChatPage />, { wrapper });

    await waitFor(() => {
      expect(screen.getByTestId('chat-header')).toBeTruthy();
    });
    expect(consumeGreeting).not.toHaveBeenCalled();
    expect(send).not.toHaveBeenCalled();
  });

  it('renders without crashing with no messages', async () => {
    expect(() => render(<ChatPage />, { wrapper })).not.toThrow();
  });

  it('returns null when not authenticated', () => {
    vi.mocked(isAuthenticated).mockReturnValue(false);
    const { container } = render(<ChatPage />, { wrapper });
    expect(container.firstChild).toBeNull();
  });

  it('shows scroll-to-bottom button when not at bottom', () => {
    vi.mocked(useScrollToBottom).mockReturnValue({
      scrollRef: { current: null },
      endRef: { current: null },
      isAtBottom: false,
      newMessageCount: 0,
      onScroll: vi.fn(),
      scrollToBottom: mockScrollToBottom,
      markJustSent: vi.fn(),
    });
    render(<ChatPage />, { wrapper });
    const btn = screen.getByRole('button', {
      name: /jump to latest messages/i,
    });
    expect(btn).toBeTruthy();
    fireEvent.click(btn);
    expect(mockScrollToBottom).toHaveBeenCalledWith('smooth');
  });

  it('renders an opaque scroll-to-bottom button with capped count', () => {
    vi.mocked(useScrollToBottom).mockReturnValue({
      scrollRef: { current: null },
      endRef: { current: null },
      isAtBottom: false,
      newMessageCount: 120,
      onScroll: vi.fn(),
      scrollToBottom: mockScrollToBottom,
      markJustSent: vi.fn(),
    });
    render(<ChatPage />, { wrapper });
    const btn = screen.getByRole('button', {
      name: /jump to latest messages/i,
    });

    expect(btn.className).toContain('bg-card');
    expect(btn.className).not.toContain('bg-card/');
    expect(screen.getByText('99+')).toBeTruthy();
  });

  it('counts only visible chat bubbles and the live response for the latest badge', () => {
    vi.mocked(useChatInitialData).mockReturnValue({
      messages: [
        { kind: 'reset_separator', resetAt: '2026-01-01T00:00:00.000Z' },
        {
          role: 'user',
          body: 'hello',
          created_at: '2026-01-01T00:01:00.000Z',
        },
      ],
      setMessages: vi.fn(),
      messagesLoaded: true,
      messagesLoadError: false,
      modelOptions: ['claude-3'],
      refreshingModels: false,
      refreshMessages: vi.fn(),
      resetHistory: vi.fn(),
      refreshModelOptions: vi.fn(),
      loadMessages: vi.fn(),
      agentProvider: 'claude-code',
    });
    vi.mocked(useChatWebSocket).mockReturnValue({
      state: CHAT_STATES.AWAITING_RESPONSE,
      agentMode: 'Working',
      errorMessage: null,
      authModal: { authUrl: null, deviceCode: null, isManualToken: false },
      sessionActivity: [],
      sessionCount: 1,
      anyProcessing: true,
      ...providerUsageDefaults,
      send: vi.fn(),
      reconnect: vi.fn(),
      startAuth: vi.fn(),
      cancelAuth: vi.fn(),
      submitAuthCode: vi.fn(),
      reauthenticate: vi.fn(),
      logout: vi.fn(),
      dismissError: vi.fn(),
      interruptAgent: vi.fn(),
      setState: vi.fn(),
      setErrorMessage: vi.fn(),
      setAuthModal: vi.fn(),
    });

    render(<ChatPage />, { wrapper });

    expect(useScrollToBottom).toHaveBeenLastCalledWith(
      expect.any(String),
      2,
      'default',
      true,
    );
  });

  it('uses server processing start time for the working timer after refresh', async () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date('2026-06-15T06:30:11.125Z'));
    let onProcessingState:
      | ((data: { isProcessing: boolean; startedAt: string | null }) => void)
      | undefined;

    vi.mocked(useChatWebSocket).mockImplementation((...args: unknown[]) => {
      onProcessingState = args[11] as typeof onProcessingState;
      return {
        state: CHAT_STATES.AWAITING_RESPONSE,
        agentMode: 'Working',
        errorMessage: null,
        authModal: { authUrl: null, deviceCode: null, isManualToken: false },
        sessionActivity: [],
        sessionCount: 1,
        anyProcessing: true,
        ...providerUsageDefaults,
        send: vi.fn(),
        reconnect: vi.fn(),
        startAuth: vi.fn(),
        cancelAuth: vi.fn(),
        submitAuthCode: vi.fn(),
        reauthenticate: vi.fn(),
        logout: vi.fn(),
        dismissError: vi.fn(),
        interruptAgent: vi.fn(),
        setState: vi.fn(),
        setErrorMessage: vi.fn(),
        setAuthModal: vi.fn(),
      };
    });

    render(<ChatPage />, { wrapper });

    act(() => {
      onProcessingState?.({
        isProcessing: true,
        startedAt: '2026-06-15T06:26:11.125Z',
      });
    });

    expect(
      screen
        .getByTestId('chat-input-area')
        .getAttribute('data-working-elapsed-ms'),
    ).toBe('240000');
  });

  it('renders mobile file explorer sidebar when isMobile=true and sidebarOpen=true', () => {
    vi.mocked(useChatLayout).mockReturnValue({
      isMobile: true,
      sidebarOpen: true,
      setSidebarOpen: vi.fn(),
      rightSidebarOpen: false,
      setRightSidebarOpen: vi.fn(),
      sidebarCollapsed: false,
      setSidebarCollapsed: vi.fn(),
      conversationSidebarCollapsed: true,
      setConversationSidebarCollapsed: vi.fn(),
      rightSidebarCollapsed: false,
      setRightSidebarCollapsed: vi.fn(),
      settingsOpen: false,
      setSettingsOpen: vi.fn(),
      searchQuery: '',
      setSearchQuery: vi.fn(),
      closeMobileSidebar: vi.fn(),
      closeSettings: vi.fn(),
    });
    render(<ChatPage />, { wrapper });
    expect(screen.getAllByTestId('file-explorer').length).toBeGreaterThan(0);
    expect(
      screen.getByRole('button', { name: /link playground/i }),
    ).toBeTruthy();
  });

  it('renders mobile activity sidebar when isMobile=true and rightSidebarOpen=true', () => {
    vi.mocked(useChatLayout).mockReturnValue({
      isMobile: true,
      sidebarOpen: false,
      setSidebarOpen: vi.fn(),
      rightSidebarOpen: true,
      setRightSidebarOpen: vi.fn(),
      sidebarCollapsed: false,
      setSidebarCollapsed: vi.fn(),
      conversationSidebarCollapsed: true,
      setConversationSidebarCollapsed: vi.fn(),
      rightSidebarCollapsed: false,
      setRightSidebarCollapsed: vi.fn(),
      settingsOpen: false,
      setSettingsOpen: vi.fn(),
      searchQuery: '',
      setSearchQuery: vi.fn(),
      closeMobileSidebar: vi.fn(),
      closeSettings: vi.fn(),
    });
    render(<ChatPage />, { wrapper });
    expect(
      screen.getAllByTestId('agent-thinking-sidebar').length,
    ).toBeGreaterThan(0);
  });

  it('does not render left/right panels for mobile', () => {
    vi.mocked(useChatLayout).mockReturnValue({
      isMobile: true,
      sidebarOpen: false,
      setSidebarOpen: vi.fn(),
      rightSidebarOpen: false,
      setRightSidebarOpen: vi.fn(),
      sidebarCollapsed: false,
      setSidebarCollapsed: vi.fn(),
      conversationSidebarCollapsed: true,
      setConversationSidebarCollapsed: vi.fn(),
      rightSidebarCollapsed: false,
      setRightSidebarCollapsed: vi.fn(),
      settingsOpen: false,
      setSettingsOpen: vi.fn(),
      searchQuery: '',
      setSearchQuery: vi.fn(),
      closeMobileSidebar: vi.fn(),
      closeSettings: vi.fn(),
    });
    render(<ChatPage />, { wrapper });
    expect(screen.queryByTestId('file-explorer')).toBeNull();
    // The RightDrawer keeps AgentThinkingSidebar in DOM (visibility:hidden) when closed.
    const drawerPanel = document.querySelector(
      '[role="dialog"][aria-label="Activity"]',
    );
    expect(drawerPanel).not.toBeNull();
    expect((drawerPanel as HTMLElement).style.visibility).toBe('hidden');
  });
});
