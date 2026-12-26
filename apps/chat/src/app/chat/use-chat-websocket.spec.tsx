import React from 'react';
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { renderHook, act } from '@testing-library/react';
import { MemoryRouter } from 'react-router-dom';
import { useChatWebSocket } from './use-chat-websocket';
import { apiRequest } from '../api-url';
import { CHAT_STATES, RESPONSE_TIMEOUT_MS, WS_CLOSE } from './chat-state';

vi.mock('../api-url', () => ({
  isAuthenticated: vi.fn(() => true),
  getAuthTokenForRequest: vi.fn(() => ''),
  getWsUrl: vi.fn(() => 'ws://test'),
  clearToken: vi.fn(),
  apiRequest: vi.fn().mockResolvedValue({ ok: true, json: async () => ({ pendingPrompts: [] }) }),
}));

describe('useChatWebSocket', () => {
  beforeEach(() => {
    vi.stubGlobal(
      'WebSocket',
      class MockWebSocket {
        close = vi.fn();
        addEventListener = vi.fn();
        removeEventListener = vi.fn();
      },
    );
  });

  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it('keeps the newest scoped queue when a live snapshot arrives late', async () => {
    const socket: { onopen?: () => void; onmessage?: (event: MessageEvent) => void } = {};
    vi.stubGlobal('WebSocket', class {
      static OPEN = 1;
      readyState = 1;
      close = vi.fn();
      send = vi.fn();
      set onopen(handler: () => void) { socket.onopen = handler; }
      set onmessage(handler: (event: MessageEvent) => void) { socket.onmessage = handler; }
    });
    const update = vi.fn();
    const wrapper = ({ children }: { children: React.ReactNode }) => <MemoryRouter>{children}</MemoryRouter>;
    renderHook(() => useChatWebSocket(update), { wrapper });
    vi.mocked(apiRequest).mockResolvedValueOnce(Response.json({ streamId: 's', revision: 1, queue: [] }));
    const send = (conversationId: string, revision: number) => socket.onmessage?.(
      new MessageEvent('message', { data: JSON.stringify({ type: 'queue_updated', conversationId,
        streamId: 's', revision, queue: [{ id: 'turn', text: 'revision ' + revision }] }) }),
    );
    await act(async () => {
      socket.onopen?.();
      send('default', 3);
      send('default', 2);
      send('other', 4);
    });
    expect(update).toHaveBeenCalledTimes(1);
    expect(update).toHaveBeenCalledWith(expect.objectContaining({ queue: [{ id: 'turn', text: 'revision 3' }] }));
  });

  it('refreshes pending prompts on a stale_prompt 409 without aborting the stream', async () => {
    const socket: { onmessage?: (event: MessageEvent) => void } = {};
    vi.stubGlobal('WebSocket', class {
      close = vi.fn();
      set onmessage(handler: (event: MessageEvent) => void) { socket.onmessage = handler; }
    });
    const onLocal = vi.fn();
    const abort = vi.fn();
    const wrapper = ({ children }: { children: React.ReactNode }) => <MemoryRouter>{children}</MemoryRouter>;
    const { result } = renderHook(() => useChatWebSocket(undefined, undefined, undefined, undefined, undefined, undefined, onLocal, undefined, 'thread-a', abort), { wrapper });
    await act(async () => { socket.onmessage?.({ data: JSON.stringify({ type: 'error', error: 'stale_prompt', statusCode: 409 }) } as MessageEvent); });
    expect(apiRequest).toHaveBeenCalledWith('/api/conversations/thread-a/live');
    expect(onLocal).toHaveBeenCalledWith({ type: 'pending_prompts_snapshot', pendingPrompts: [] });
    expect(abort).not.toHaveBeenCalled();
    expect(result.current.errorMessage).toBeNull();
  });

  it.each(['open', 'stale response'])('uses the authoritative prompt snapshot on %s', async (trigger) => {
    const socket: { onopen?: () => void; onmessage?: (event: MessageEvent) => void } = {};
    vi.stubGlobal('WebSocket', class {
      static OPEN = 1;
      readyState = 1;
      close = vi.fn();
      send = vi.fn();
      set onopen(handler: () => void) { socket.onopen = handler; }
      set onmessage(handler: (event: MessageEvent) => void) { socket.onmessage = handler; }
    });
    let resolveSnapshot!: (response: Response) => void;
    vi.mocked(apiRequest).mockReturnValueOnce(new Promise<Response>((resolve) => {
      resolveSnapshot = resolve;
    }));
    const onLocal = vi.fn();
    const wrapper = ({ children }: { children: React.ReactNode }) => <MemoryRouter>{children}</MemoryRouter>;
    renderHook(
      () => useChatWebSocket(undefined, undefined, undefined, undefined, undefined, undefined, onLocal),
      { wrapper },
    );
    const emit = (event: Record<string, unknown>) => {
      socket.onmessage?.(new MessageEvent('message', { data: JSON.stringify(event) }));
    };
    const prompt = {
      type: 'ask_user_prompt',
      promptId: 'answered-elsewhere',
      questionId: 'answered-elsewhere',
      question: 'Choose a result',
      placeholder: '',
    };
    act(() => {
      if (trigger === 'open') socket.onopen?.();
      else emit({ type: 'error', statusCode: 409, error: 'stale_prompt' });
      emit(prompt);
    });
    expect(onLocal).toHaveBeenLastCalledWith(prompt);

    await act(async () => {
      resolveSnapshot(Response.json({ pendingPrompts: [] }));
    });
    expect(onLocal.mock.calls).toEqual([
      [prompt],
      [{ type: 'pending_prompts_snapshot', pendingPrompts: [] }],
    ]);
  });

  it('refreshes provider usage on the socket and forwards snapshots and clears to the Bridge origin', () => {
    const socket: { onmessage?: (event: MessageEvent) => void } = {};
    const send = vi.fn();
    const bridge = vi.fn();
    vi.stubGlobal('parent', { postMessage: bridge });
    const referrer = vi.spyOn(document, 'referrer', 'get').mockReturnValue('https://bridge.example/work');
    vi.stubGlobal('WebSocket', class {
      static OPEN = 1;
      readyState = 1;
      close = vi.fn();
      send = send;
      set onmessage(handler: (event: MessageEvent) => void) { socket.onmessage = handler; }
    });
    try {
      const wrapper = ({ children }: { children: React.ReactNode }) => <MemoryRouter>{children}</MemoryRouter>;
      const { result } = renderHook(() => useChatWebSocket(), { wrapper });
      act(() => result.current.refreshProviderUsage());
      expect(send).toHaveBeenCalledWith(JSON.stringify({ action: 'refresh_provider_usage' }));
      expect(result.current.refreshingProviderUsage).toBe(true);
      const providerUsage = { schema_version: 1, provider: 'claude-code' };
      const emit = (value: typeof providerUsage | null) => act(() => socket.onmessage?.(new MessageEvent('message', {
        data: JSON.stringify({ type: 'provider_usage_updated', providerUsage: value }),
      })));
      emit(providerUsage);
      expect(result.current.providerUsage).toEqual(providerUsage);
      expect(result.current.refreshingProviderUsage).toBe(false);
      expect(bridge).toHaveBeenCalledWith({ type: 'fibe_provider_usage_updated', providerUsage }, 'https://bridge.example');
      emit(null);
      expect(result.current.providerUsage).toBeNull();
      expect(bridge).toHaveBeenLastCalledWith({
        type: 'fibe_provider_usage_updated', providerUsage: null,
      }, 'https://bridge.example');
    } finally {
      referrer.mockRestore();
    }
  });

  it('returns state, send, reconnect, interruptAgent, and other expected fields', () => {
    const wrapper = ({ children }: { children: React.ReactNode }) => (
      <MemoryRouter>{children}</MemoryRouter>
    );
    const { result } = renderHook(() => useChatWebSocket(), { wrapper });
    expect(result.current.state).toBeDefined();
    expect(typeof result.current.send).toBe('function');
    expect(typeof result.current.reconnect).toBe('function');
    expect(typeof result.current.interruptAgent).toBe('function');
    expect(typeof result.current.startAuth).toBe('function');
    expect(typeof result.current.dismissError).toBe('function');
    expect(result.current.errorMessage).toBeNull();
    expect(result.current.authModal).toEqual({
      authUrl: null,
      deviceCode: null,
      isManualToken: false,
    });
  });

  it('reconnect can be called without throwing', () => {
    const wrapper = ({ children }: { children: React.ReactNode }) => (
      <MemoryRouter>{children}</MemoryRouter>
    );
    const { result } = renderHook(() => useChatWebSocket(), { wrapper });
    expect(() => {
      act(() => {
        result.current.reconnect();
      });
    }).not.toThrow();
  });

  it('initial state is INITIALIZING', () => {
    const wrapper = ({ children }: { children: React.ReactNode }) => (
      <MemoryRouter>{children}</MemoryRouter>
    );
    const { result } = renderHook(() => useChatWebSocket(), { wrapper });
    expect(result.current.state).toBe(CHAT_STATES.INITIALIZING);
  });
});

describe('useChatWebSocket thinking callbacks', () => {
  let messageHandler: ((e: MessageEvent) => void) | null = null;

  beforeEach(() => {
    messageHandler = null;
    vi.stubGlobal(
      'WebSocket',
      class MockWebSocket {
        readyState = 1;
        send = vi.fn();
        close = vi.fn();
        addEventListener = vi.fn();
        removeEventListener = vi.fn();
        set onmessage(handler: (e: MessageEvent) => void) {
          messageHandler = handler;
        }
        get onmessage(): (e: MessageEvent) => void {
          return messageHandler ?? (() => undefined);
        }
      },
    );
  });

  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it('invokes onReasoningChunk when reasoning_chunk is received', async () => {
    const onReasoningChunk = vi.fn();
    const wrapper = ({ children }: { children: React.ReactNode }) => (
      <MemoryRouter>{children}</MemoryRouter>
    );
    renderHook(
      () =>
        useChatWebSocket(undefined, undefined, undefined, undefined, {
          onReasoningChunk,
        }),
      { wrapper },
    );
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });
    expect(messageHandler).not.toBeNull();
    act(() => {
      messageHandler?.({
        data: JSON.stringify({ type: 'reasoning_chunk', text: 'hello' }),
      } as MessageEvent);
    });
    expect(onReasoningChunk).toHaveBeenCalledWith('hello');
  });

  it('invokes onThinkingStep when thinking_step is received', async () => {
    const onThinkingStep = vi.fn();
    const wrapper = ({ children }: { children: React.ReactNode }) => (
      <MemoryRouter>{children}</MemoryRouter>
    );
    renderHook(
      () =>
        useChatWebSocket(undefined, undefined, undefined, undefined, {
          onThinkingStep,
        }),
      { wrapper },
    );
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });
    expect(messageHandler).not.toBeNull();
    act(() => {
      messageHandler?.({
        data: JSON.stringify({
          type: 'thinking_step',
          id: '1',
          title: 'Generating',
          status: 'processing',
          timestamp: new Date().toISOString(),
        }),
      } as MessageEvent);
    });
    expect(onThinkingStep).toHaveBeenCalledTimes(1);
    expect(onThinkingStep.mock.calls[0][0].id).toBe('1');
    expect(onThinkingStep.mock.calls[0][0].title).toBe('Generating');
    expect(onThinkingStep.mock.calls[0][0].status).toBe('processing');
  });
});

describe('useChatWebSocket close codes', () => {
  let lastWs: {
    onclose?: (e: CloseEvent) => void;
    onopen?: () => void;
  } | null = null;

  beforeEach(() => {
    lastWs = null;
    vi.stubGlobal(
      'WebSocket',
      class MockWebSocket {
        readyState = 0;
        close = vi.fn();
        addEventListener = vi.fn();
        removeEventListener = vi.fn();
        send = vi.fn();
        set onclose(handler: (e: CloseEvent) => void) {
          (this as unknown as { _onclose: (e: CloseEvent) => void })._onclose =
            handler;
        }
        get onclose() {
          return (this as unknown as { _onclose: (e: CloseEvent) => void })
            ._onclose;
        }
        set onopen(handler: () => void) {
          (this as unknown as { _onopen: () => void })._onopen = handler;
        }
        get onopen() {
          return (this as unknown as { _onopen: () => void })._onopen;
        }
        constructor() {
          lastWs = this as unknown as typeof lastWs;
        }
      },
    );
  });

  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it('sets ERROR and message when closed with 4000', async () => {
    const wrapper = ({ children }: { children: React.ReactNode }) => (
      <MemoryRouter>{children}</MemoryRouter>
    );
    const { result } = renderHook(() => useChatWebSocket(), { wrapper });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });
    const ws = lastWs as unknown as { _onclose: (e: CloseEvent) => void };
    act(() => {
      ws._onclose({ code: WS_CLOSE.ANOTHER_SESSION_ACTIVE } as CloseEvent);
    });
    expect(result.current.state).toBe(CHAT_STATES.ERROR);
    expect(result.current.errorMessage).toBe(
      'Another session is already active',
    );
  });

  it('sets ERROR and message when closed with 4002', async () => {
    const wrapper = ({ children }: { children: React.ReactNode }) => (
      <MemoryRouter>{children}</MemoryRouter>
    );
    const { result } = renderHook(() => useChatWebSocket(), { wrapper });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });
    const ws = lastWs as unknown as { _onclose: (e: CloseEvent) => void };
    act(() => {
      ws._onclose({ code: WS_CLOSE.SESSION_TAKEN_OVER } as CloseEvent);
    });
    expect(result.current.state).toBe(CHAT_STATES.ERROR);
    expect(result.current.errorMessage).toBe(
      'Your session was taken over by another client',
    );
  });

  it('clears token when closed with 4001', async () => {
    const { clearToken } = await import('../api-url');
    const wrapper = ({ children }: { children: React.ReactNode }) => (
      <MemoryRouter>{children}</MemoryRouter>
    );
    renderHook(() => useChatWebSocket(), { wrapper });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });
    const ws = lastWs as unknown as { _onclose: (e: CloseEvent) => void };
    act(() => {
      ws._onclose({ code: WS_CLOSE.UNAUTHORIZED } as CloseEvent);
    });
    expect(clearToken).toHaveBeenCalled();
  });
});

describe('useChatWebSocket actions (startAuth, cancelAuth, submitAuthCode, dismissError, logout, reauthenticate)', () => {
  let lastWs: {
    send: ReturnType<typeof vi.fn>;
    readyState: number;
    onmessage?: ((e: MessageEvent) => void) | null;
    onclose?: ((e: CloseEvent) => void) | null;
  } | null = null;

  beforeEach(() => {
    lastWs = null;
    vi.stubGlobal(
      'WebSocket',
      class MockWebSocket {
        readyState = WebSocket.OPEN;
        send = vi.fn();
        close = vi.fn();
        addEventListener = vi.fn();
        removeEventListener = vi.fn();
        onmessage: ((e: MessageEvent) => void) | null = null;
        onclose: ((e: CloseEvent) => void) | null = null;
        constructor() {
          lastWs = this as typeof lastWs;
        }
      },
    );
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  const wrapper = ({ children }: { children: React.ReactNode }) => (
    <MemoryRouter>{children}</MemoryRouter>
  );

  it('startAuth sends initiate_auth and sets AUTH_PENDING state', async () => {
    const { result } = renderHook(() => useChatWebSocket(), { wrapper });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    act(() => {
      result.current.startAuth();
    });

    expect(lastWs?.send).toHaveBeenCalledWith(
      JSON.stringify({ action: 'initiate_auth' }),
    );
    expect(result.current.state).toBe(CHAT_STATES.AUTH_PENDING);
  });

  it('cancelAuth clears authModal and sends cancel_auth', async () => {
    const { result } = renderHook(() => useChatWebSocket(), { wrapper });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    act(() => {
      result.current.cancelAuth();
    });

    expect(lastWs?.send).toHaveBeenCalledWith(
      JSON.stringify({ action: 'cancel_auth' }),
    );
    expect(result.current.authModal).toEqual({
      authUrl: null,
      deviceCode: null,
      isManualToken: false,
    });
    expect(result.current.state).toBe(CHAT_STATES.UNAUTHENTICATED);
  });

  it('submitAuthCode sends submit_auth_code with trimmed code', async () => {
    const { result } = renderHook(() => useChatWebSocket(), { wrapper });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    act(() => {
      result.current.submitAuthCode('  mycode  ');
    });

    expect(lastWs?.send).toHaveBeenCalledWith(
      JSON.stringify({ action: 'submit_auth_code', code: 'mycode' }),
    );
  });

  it('dismissError clears errorMessage and sets AUTHENTICATED state', async () => {
    const { result } = renderHook(() => useChatWebSocket(), { wrapper });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    act(() => {
      result.current.setErrorMessage('Some error');
    });
    act(() => {
      result.current.dismissError();
    });

    expect(result.current.errorMessage).toBeNull();
    expect(result.current.state).toBe(CHAT_STATES.AUTHENTICATED);
  });

  it('interruptAgent sends interrupt_agent', async () => {
    const { result } = renderHook(() => useChatWebSocket(), { wrapper });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    act(() => {
      result.current.interruptAgent();
    });

    expect(lastWs?.send).toHaveBeenCalledWith(
      JSON.stringify({ action: 'interrupt_agent' }),
    );
  });

  it('reauthenticate sends reauthenticate when user confirms', async () => {
    vi.stubGlobal('confirm', vi.fn().mockReturnValue(true));
    const { result } = renderHook(() => useChatWebSocket(), { wrapper });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    act(() => {
      result.current.reauthenticate();
    });

    expect(lastWs?.send).toHaveBeenCalledWith(
      JSON.stringify({ action: 'reauthenticate' }),
    );
    expect(result.current.state).toBe(CHAT_STATES.AUTH_PENDING);
  });

  it('reauthenticate does nothing when user cancels confirm', async () => {
    vi.stubGlobal('confirm', vi.fn().mockReturnValue(false));
    const { result } = renderHook(() => useChatWebSocket(), { wrapper });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    const callCountBefore = (lastWs?.send as ReturnType<typeof vi.fn>).mock
      .calls.length;
    act(() => {
      result.current.reauthenticate();
    });
    const callCountAfter = (lastWs?.send as ReturnType<typeof vi.fn>).mock.calls
      .length;
    expect(callCountAfter).toBe(callCountBefore);
  });

  it('logout sends logout when user confirms', async () => {
    vi.stubGlobal('confirm', vi.fn().mockReturnValue(true));
    const { result } = renderHook(() => useChatWebSocket(), { wrapper });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    act(() => {
      result.current.logout();
    });

    expect(lastWs?.send).toHaveBeenCalledWith(
      JSON.stringify({ action: 'logout' }),
    );
    expect(result.current.state).toBe(CHAT_STATES.LOGGING_OUT);
  });

  it('logout does nothing when user cancels confirm', async () => {
    vi.stubGlobal('confirm', vi.fn().mockReturnValue(false));
    const { result } = renderHook(() => useChatWebSocket(), { wrapper });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    const initState = result.current.state;
    act(() => {
      result.current.logout();
    });
    expect(result.current.state).toBe(initState);
  });
});

describe('useChatWebSocket message handlers', () => {
  let messageHandler: ((e: MessageEvent) => void) | null = null;
  let wsSendMock: ReturnType<typeof vi.fn>;

  beforeEach(() => {
    messageHandler = null;
    wsSendMock = vi.fn();
    vi.stubGlobal(
      'WebSocket',
      class MockWebSocket {
        static CONNECTING = 0;
        static OPEN = 1;
        static CLOSING = 2;
        static CLOSED = 3;
        readyState = 1;
        send = wsSendMock;
        close = vi.fn();
        addEventListener = vi.fn();
        removeEventListener = vi.fn();
        set onmessage(handler: (e: MessageEvent) => void) {
          messageHandler = handler;
        }
        get onmessage(): (e: MessageEvent) => void {
          return messageHandler ?? (() => undefined);
        }
        set onopen(handler: () => void) {
          handler(); // Auto-call open to trigger setup
        }
      },
    );
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    vi.useRealTimers();
  });

  const wrapper = ({ children }: { children: React.ReactNode }) => (
    <MemoryRouter>{children}</MemoryRouter>
  );

  it('handles auth_status authenticated (processing and not processing)', async () => {
    const onStreamAbort = vi.fn();
    const onProcessingState = vi.fn();
    const { result } = renderHook(
      () =>
        useChatWebSocket(
          undefined,
          undefined,
          undefined,
          undefined,
          undefined,
          undefined,
          undefined,
          undefined,
          'default',
          onStreamAbort,
          undefined,
          onProcessingState,
        ),
      { wrapper },
    );
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    act(() =>
      messageHandler?.({
        data: JSON.stringify({ type: 'error', message: 'stale error' }),
      } as MessageEvent),
    );
    expect(result.current.errorMessage).toBe('stale error');

    act(() => {
      messageHandler?.({
        data: JSON.stringify({
          type: 'auth_status',
          status: 'authenticated',
          isProcessing: false,
        }),
      } as MessageEvent);
    });
    expect(result.current.state).toBe(CHAT_STATES.AUTHENTICATED);
    expect(result.current.errorMessage).toBeNull();
    expect(onProcessingState).toHaveBeenCalledWith({
      isProcessing: false,
      startedAt: null,
    });
    expect(onStreamAbort).toHaveBeenCalled();

    act(() => {
      messageHandler?.({
        data: JSON.stringify({
          type: 'auth_status',
          status: 'authenticated',
          isProcessing: true,
          startedAt: '2026-06-15T06:26:11.125Z',
        }),
      } as MessageEvent);
    });
    expect(result.current.state).toBe(CHAT_STATES.AWAITING_RESPONSE);
    expect(onProcessingState).toHaveBeenCalledWith({
      isProcessing: true,
      startedAt: '2026-06-15T06:26:11.125Z',
    });
  });

  it('triggers response timeout if isProcessing but no response', async () => {
    vi.useFakeTimers();
    const { result } = renderHook(() => useChatWebSocket(), { wrapper });
    await act(async () => {
      await new Promise((r) => process.nextTick(r));
    });

    act(() => {
      messageHandler?.({
        data: JSON.stringify({
          type: 'auth_status',
          status: 'authenticated',
          isProcessing: true,
        }),
      } as MessageEvent);
    });
    expect(result.current.state).toBe(CHAT_STATES.AWAITING_RESPONSE);

    await act(async () => {
      await vi.runAllTimersAsync();
    });

    expect(result.current.state).toBe(CHAT_STATES.ERROR);
    expect(result.current.errorMessage).toContain('timed out');
  });

  it('keeps waiting while the server still runs a long turn', async () => {
    vi.useFakeTimers();
    vi.mocked(apiRequest).mockImplementation(async () => Response.json({ isProcessing: true }));
    const { result } = renderHook(() => useChatWebSocket(), { wrapper });

    act(() => {
      messageHandler?.({
        data: JSON.stringify({ type: 'stream_start' }),
      } as MessageEvent);
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(RESPONSE_TIMEOUT_MS * 2);
    });

    expect(result.current.state).toBe(CHAT_STATES.AWAITING_RESPONSE);
    expect(result.current.errorMessage).toBeNull();
    vi.mocked(apiRequest).mockResolvedValue({ ok: true, json: async () => ({ pendingPrompts: [] }) } as Response);
  });

  it('names the finished turn and reloads what a reopened tab missed', async () => {
    vi.useFakeTimers();
    vi.mocked(apiRequest).mockImplementation(async () =>
      Response.json({ isProcessing: true, streamText: 'Hello wor', streamId: 's', revision: 4 }),
    );
    const resume = { onHistoryStale: vi.fn(), onStreamText: vi.fn() };
    const onStreamEnd = vi.fn();
    const { result } = renderHook(
      () => useChatWebSocket(undefined, undefined, undefined, onStreamEnd, undefined, undefined,
        undefined, undefined, 'default', undefined, undefined, undefined, resume),
      { wrapper },
    );
    await act(async () => {
      await vi.advanceTimersByTimeAsync(0);
    });
    expect(resume.onStreamText).toHaveBeenLastCalledWith('Hello wor');
    expect(resume.onHistoryStale).not.toHaveBeenCalled();

    await act(async () => {
      result.current.reconnect();
      await vi.advanceTimersByTimeAsync(0);
    });
    expect(resume.onHistoryStale).toHaveBeenCalledTimes(1);

    act(() => {
      messageHandler?.({
        data: JSON.stringify({ type: 'stream_end', activityId: 'turn-1' }),
      } as MessageEvent);
    });
    expect(resume.onHistoryStale).toHaveBeenCalledTimes(2);
    expect(onStreamEnd).toHaveBeenCalledWith(
      undefined,
      undefined,
      expect.objectContaining({ activityId: 'turn-1', resumed: true }),
    );
    vi.mocked(apiRequest).mockResolvedValue({ ok: true, json: async () => ({ pendingPrompts: [] }) } as Response);
  });

  it('handles auth_status unauthenticated', async () => {
    const { result } = renderHook(() => useChatWebSocket(), { wrapper });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });
    act(() => {
      messageHandler?.({
        data: JSON.stringify({
          type: 'auth_status',
          status: 'unauthenticated',
        }),
      } as MessageEvent);
    });
    expect(result.current.state).toBe(CHAT_STATES.UNAUTHENTICATED);
    expect(wsSendMock).toHaveBeenCalledWith(
      JSON.stringify({ action: 'initiate_auth' }),
    );
  });

  it('routes invalid form answers back to the affected prompt without aborting the turn', async () => {
    const onLocal = vi.fn();
    const { result } = renderHook(
      () => useChatWebSocket(undefined, undefined, undefined, undefined, undefined, undefined, onLocal),
      { wrapper },
    );
    await act(async () => { await Promise.resolve(); });
    const error = { type: 'error', statusCode: 400, error: 'invalid_answers', promptId: 'db' };
    act(() => {
      messageHandler?.({ data: JSON.stringify({ type: 'stream_start' }) } as MessageEvent);
      messageHandler?.({ data: JSON.stringify(error) } as MessageEvent);
    });
    expect(onLocal).toHaveBeenLastCalledWith(error);
    expect(result.current.state).toBe(CHAT_STATES.AWAITING_RESPONSE);
  });

  it('attempts automatic sign-in once and honors cancellation and explicit retries', async () => {
    const { result } = renderHook(() => useChatWebSocket(), { wrapper });
    await act(async () => { await Promise.resolve(); });
    const receive = (type: string, extra = {}) => act(() => {
      messageHandler?.({ data: JSON.stringify({ type, ...extra }) } as MessageEvent);
    });
    const unauthenticated = () => receive('auth_status', { status: 'unauthenticated' });
    const attempts = () => wsSendMock.mock.calls.filter(([body]) => JSON.parse(body).action === 'initiate_auth');
    unauthenticated();
    unauthenticated();
    expect(attempts()).toHaveLength(1);
    receive('auth_url_generated', { url: 'https://auth.example/first' });
    act(() => result.current.cancelAuth());
    unauthenticated();
    receive('auth_url_generated', { url: 'https://auth.example/stale' });
    receive('auth_manual_token');
    expect(attempts()).toHaveLength(1);
    expect(result.current.state).toBe(CHAT_STATES.UNAUTHENTICATED);
    expect(result.current.authModal.authUrl).toBeNull();
    act(() => result.current.startAuth());
    receive('auth_url_generated', { url: 'https://auth.example/new' });
    expect(attempts()).toHaveLength(2);
    expect(result.current.authModal.authUrl).toBe('https://auth.example/new');
  });

  it.each(['logout', 'reauthenticate'] as const)('does not start an extra sign-in during %s', async (action) => {
    vi.stubGlobal('confirm', vi.fn(() => true));
    const { result } = renderHook(() => useChatWebSocket(), { wrapper });
    await act(async () => { await Promise.resolve(); });
    act(() => result.current[action]());
    act(() => {
      messageHandler?.({ data: JSON.stringify({ type: 'auth_status', status: 'unauthenticated' }) } as MessageEvent);
    });
    expect(wsSendMock).toHaveBeenCalledWith(JSON.stringify({ action }));
    expect(wsSendMock).not.toHaveBeenCalledWith(JSON.stringify({ action: 'initiate_auth' }));
  });

  it('does not abort stream state on initial conversation binding', async () => {
    const onStreamAbort = vi.fn();
    const { rerender } = renderHook(
      ({ conversationId }) =>
        useChatWebSocket(
          undefined,
          undefined,
          undefined,
          undefined,
          undefined,
          undefined,
          undefined,
          undefined,
          conversationId,
          onStreamAbort,
        ),
      { wrapper, initialProps: { conversationId: 'thread-a' } },
    );

    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    expect(onStreamAbort).not.toHaveBeenCalled();

    rerender({ conversationId: 'thread-b' });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    expect(onStreamAbort).toHaveBeenCalledTimes(1);
  });

  it('ignores messages from a superseded websocket after conversation switch', async () => {
    const sockets: Array<{
      readyState: number;
      send: ReturnType<typeof vi.fn>;
      close: ReturnType<typeof vi.fn>;
      _onmessage?: (e: MessageEvent) => void;
      _onopen?: () => void;
    }> = [];
    vi.stubGlobal(
      'WebSocket',
      class MockWebSocket {
        static OPEN = 1;
        readyState = 1;
        send = vi.fn();
        close = vi.fn();
        addEventListener = vi.fn();
        removeEventListener = vi.fn();
        constructor() {
          sockets.push(this as unknown as (typeof sockets)[number]);
        }
        set onmessage(handler: (e: MessageEvent) => void) {
          (this as unknown as (typeof sockets)[number])._onmessage = handler;
        }
        set onopen(handler: () => void) {
          (this as unknown as (typeof sockets)[number])._onopen = handler;
        }
      },
    );
    const onStreamStart = vi.fn();
    const { result, rerender } = renderHook(
      ({ conversationId }) =>
        useChatWebSocket(
          undefined,
          undefined,
          onStreamStart,
          undefined,
          undefined,
          undefined,
          undefined,
          undefined,
          conversationId,
        ),
      { wrapper, initialProps: { conversationId: 'thread-a' } },
    );

    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });
    expect(sockets).toHaveLength(1);

    rerender({ conversationId: 'thread-b' });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });
    expect(sockets).toHaveLength(2);

    act(() => {
      sockets[0]._onmessage?.({
        data: JSON.stringify({ type: 'stream_start' }),
      } as MessageEvent);
    });

    expect(onStreamStart).not.toHaveBeenCalled();
    expect(result.current.state).not.toBe(CHAT_STATES.AWAITING_RESPONSE);
  });

  it('drops queued outbound messages when switching conversations', async () => {
    const sockets: Array<{
      readyState: number;
      send: ReturnType<typeof vi.fn>;
      close: ReturnType<typeof vi.fn>;
      _onopen?: () => void;
    }> = [];
    vi.stubGlobal(
      'WebSocket',
      class MockWebSocket {
        static OPEN = 1;
        readyState = 0;
        send = vi.fn();
        close = vi.fn();
        addEventListener = vi.fn();
        removeEventListener = vi.fn();
        constructor() {
          sockets.push(this as unknown as (typeof sockets)[number]);
        }
        set onopen(handler: () => void) {
          (this as unknown as (typeof sockets)[number])._onopen = handler;
        }
      },
    );
    const { result, rerender } = renderHook(
      ({ conversationId }) =>
        useChatWebSocket(
          undefined,
          undefined,
          undefined,
          undefined,
          undefined,
          undefined,
          undefined,
          undefined,
          conversationId,
        ),
      { wrapper, initialProps: { conversationId: 'thread-a' } },
    );

    act(() => {
      result.current.send({
        action: 'send_chat_message',
        text: 'belongs to thread-a',
      });
    });

    rerender({ conversationId: 'thread-b' });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });
    sockets[1].readyState = 1;

    act(() => {
      sockets[1]._onopen?.();
    });

    expect(sockets[1].send).not.toHaveBeenCalledWith(
      JSON.stringify({
        action: 'send_chat_message',
        text: 'belongs to thread-a',
      }),
    );
  });

  it('handles auth_url_generated, auth_device_code, auth_manual_token, auth_success', async () => {
    const { result } = renderHook(() => useChatWebSocket(), { wrapper });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    act(() =>
      messageHandler?.({
        data: JSON.stringify({
          type: 'auth_url_generated',
          url: 'http://test',
        }),
      } as MessageEvent),
    );
    expect(result.current.state).toBe(CHAT_STATES.AUTH_PENDING);
    expect(result.current.authModal.authUrl).toBe('http://test');

    act(() =>
      messageHandler?.({
        data: JSON.stringify({ type: 'auth_device_code', code: '123' }),
      } as MessageEvent),
    );
    expect(result.current.authModal.deviceCode).toBe('123');

    act(() =>
      messageHandler?.({
        data: JSON.stringify({ type: 'auth_manual_token' }),
      } as MessageEvent),
    );
    expect(result.current.authModal.isManualToken).toBe(true);

    act(() =>
      messageHandler?.({
        data: JSON.stringify({ type: 'auth_success' }),
      } as MessageEvent),
    );
    expect(result.current.state).toBe(CHAT_STATES.AUTHENTICATED);
    expect(result.current.authModal.isManualToken).toBe(false);
  });

  it('handles logout_success', async () => {
    const { result } = renderHook(() => useChatWebSocket(), { wrapper });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });
    act(() =>
      messageHandler?.({
        data: JSON.stringify({ type: 'logout_success' }),
      } as MessageEvent),
    );
    expect(result.current.state).toBe(CHAT_STATES.UNAUTHENTICATED);
  });

  it('handles error events', async () => {
    const onStreamAbort = vi.fn();
    const onStreamEnd = vi.fn();
    const { result } = renderHook(
      () =>
        useChatWebSocket(
          undefined,
          undefined,
          undefined,
          onStreamEnd,
          undefined,
          undefined,
          undefined,
          undefined,
          'default',
          onStreamAbort,
        ),
      { wrapper },
    );
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });
    act(() =>
      messageHandler?.({
        data: JSON.stringify({ type: 'error', message: 'test error' }),
      } as MessageEvent),
    );
    expect(result.current.state).toBe(CHAT_STATES.ERROR);
    expect(result.current.errorMessage).toBe('test error');
    expect(onStreamAbort).toHaveBeenCalled();
    expect(onStreamEnd).not.toHaveBeenCalled();
  });

  it('distinguishes limit errors from a rejected control that needs auth', async () => {
    const { result } = renderHook(() => useChatWebSocket(), { wrapper });
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    const emit = (event: unknown) => act(() => messageHandler?.({ data: JSON.stringify(event) } as MessageEvent));
    emit({ type: 'error', statusCode: 429, message: 'Unavailable' });
    expect(result.current.errorMessage).toContain('429');
    act(() => result.current.dismissError());
    expect(result.current.state).toBe(CHAT_STATES.AUTHENTICATED);
    emit({ type: 'control_result', accepted: false, error: 'NEED_AUTH', reason: 'Rejected' });
    expect(result.current.errorMessage).toBe('NEED_AUTH');
    act(() => result.current.dismissError());
    expect(result.current.state).toBe(CHAT_STATES.UNAUTHENTICATED);
  });

  it('dismisses provider authentication failures back to unauthenticated state', async () => {
    const { result } = renderHook(() => useChatWebSocket(), { wrapper });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });
    act(() =>
      messageHandler?.({
        data: JSON.stringify({
          type: 'error',
          message:
            'Authentication failed for Claude Code: the API key or token is invalid. Check the configured Claude Code credentials, then reconnect or re-authenticate.',
        }),
      } as MessageEvent),
    );
    expect(result.current.state).toBe(CHAT_STATES.ERROR);
    act(() => result.current.dismissError());
    expect(result.current.state).toBe(CHAT_STATES.UNAUTHENTICATED);
    expect(result.current.errorMessage).toBeNull();
  });

  it('handles message events (assistant sets AUTHENTICATED)', async () => {
    const onMessage = vi.fn();
    const { result } = renderHook(() => useChatWebSocket(onMessage), {
      wrapper,
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });
    act(() =>
      messageHandler?.({
        data: JSON.stringify({
          type: 'message',
          role: 'assistant',
          text: 'hi',
        }),
      } as MessageEvent),
    );
    expect(result.current.state).toBe(CHAT_STATES.AUTHENTICATED);
    expect(onMessage).toHaveBeenCalled();
  });

  it('handles stream events', async () => {
    const onStreamStart = vi.fn();
    const onStreamChunk = vi.fn();
    const onStreamEnd = vi.fn();
    const thinkingCb = { onStreamStartData: vi.fn() };
    const { result } = renderHook(
      () =>
        useChatWebSocket(
          undefined,
          onStreamChunk,
          onStreamStart,
          onStreamEnd,
          thinkingCb,
        ),
      { wrapper },
    );
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    act(() =>
      messageHandler?.({
        data: JSON.stringify({ type: 'error', message: 'stale error' }),
      } as MessageEvent),
    );
    expect(result.current.errorMessage).toBe('stale error');

    act(() =>
      messageHandler?.({
        data: JSON.stringify({
          type: 'stream_start',
          model: 'gpt',
          startedAt: '2026-06-15T06:26:11.125Z',
        }),
      } as MessageEvent),
    );
    expect(result.current.state).toBe(CHAT_STATES.AWAITING_RESPONSE);
    expect(result.current.errorMessage).toBeNull();
    expect(onStreamStart).toHaveBeenCalledWith({
      model: 'gpt',
      startedAt: '2026-06-15T06:26:11.125Z',
    });
    expect(thinkingCb.onStreamStartData).toHaveBeenCalledWith({ model: 'gpt' });

    act(() =>
      messageHandler?.({
        data: JSON.stringify({ type: 'stream_chunk', text: 'hi' }),
      } as MessageEvent),
    );
    expect(onStreamChunk).toHaveBeenCalledWith('hi');

    act(() =>
      messageHandler?.({
        data: JSON.stringify({
          type: 'stream_end',
          usage: { inputTokens: 10, outputTokens: 20 },
          model: 'gpt',
        }),
      } as MessageEvent),
    );
    expect(result.current.state).toBe(CHAT_STATES.AUTHENTICATED);
    expect(onStreamEnd).toHaveBeenCalledWith(
      { inputTokens: 10, outputTokens: 20 },
      'gpt',
    );

    // Also test stream_end missing variables properly handles fallback
    act(() =>
      messageHandler?.({
        data: JSON.stringify({ type: 'stream_end' }),
      } as MessageEvent),
    );
    expect(onStreamEnd).toHaveBeenCalledWith(undefined, undefined);
  });

  it('handles tool_call, file_created, and other thinking callbacks', async () => {
    const thinkingCb = {
      onReasoningStart: vi.fn(),
      onReasoningEnd: vi.fn(),
      onToolOrFile: vi.fn(),
    };
    renderHook(
      () =>
        useChatWebSocket(
          undefined,
          undefined,
          undefined,
          undefined,
          thinkingCb,
        ),
      { wrapper },
    );
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    act(() =>
      messageHandler?.({
        data: JSON.stringify({ type: 'reasoning_start' }),
      } as MessageEvent),
    );
    expect(thinkingCb.onReasoningStart).toHaveBeenCalled();

    act(() =>
      messageHandler?.({
        data: JSON.stringify({ type: 'reasoning_end' }),
      } as MessageEvent),
    );
    expect(thinkingCb.onReasoningEnd).toHaveBeenCalled();

    act(() =>
      messageHandler?.({
        data: JSON.stringify({ type: 'tool_call', name: 'myTool' }),
      } as MessageEvent),
    );
    expect(thinkingCb.onToolOrFile).toHaveBeenCalledWith(
      expect.objectContaining({ kind: 'tool_call', name: 'myTool' }),
    );

    act(() =>
      messageHandler?.({
        data: JSON.stringify({ type: 'file_created', name: 'myFile' }),
      } as MessageEvent),
    );
    expect(thinkingCb.onToolOrFile).toHaveBeenCalledWith(
      expect.objectContaining({ kind: 'file_created', name: 'myFile' }),
    );
  });

  it('handles activity events and queue_updated', async () => {
    const onPlaygroundChanged = vi.fn();
    const { result } = renderHook(
      () =>
        useChatWebSocket(
          undefined,
          undefined,
          undefined,
          undefined,
          undefined,
          onPlaygroundChanged,
        ),
      { wrapper },
    );
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    act(() =>
      messageHandler?.({
        data: JSON.stringify({
          type: 'activity_snapshot',
          activity: [{ id: '1' }],
        }),
      } as MessageEvent),
    );
    expect(result.current.sessionActivity).toEqual([{ id: '1' }]);

    act(() =>
      messageHandler?.({
        data: JSON.stringify({ type: 'activity_snapshot', activity: {} }),
      } as MessageEvent),
    );
    expect(result.current.sessionActivity).toEqual([]);

    act(() =>
      messageHandler?.({
        data: JSON.stringify({ type: 'activity_appended', entry: { id: '2' } }),
      } as MessageEvent),
    );
    expect(result.current.sessionActivity).toEqual([{ id: '2' }]);

    act(() =>
      messageHandler?.({
        data: JSON.stringify({
          type: 'activity_updated',
          entry: { id: '2', val: 'updated' },
        }),
      } as MessageEvent),
    );
    expect(result.current.sessionActivity).toEqual([
      { id: '2', val: 'updated' },
    ]);

    act(() =>
      messageHandler?.({
        data: JSON.stringify({
          type: 'activity_updated',
          entry: { id: '3', val: 'new' },
        }),
      } as MessageEvent),
    );
    expect(result.current.sessionActivity).toEqual([
      { id: '2', val: 'updated' },
      { id: '3', val: 'new' },
    ]);

    act(() =>
      messageHandler?.({
        data: JSON.stringify({ type: 'playground_changed' }),
      } as MessageEvent),
    );
    expect(onPlaygroundChanged).toHaveBeenCalled();
  });

  it('handles model_updated', async () => {
    const onMessage = vi.fn();
    renderHook(() => useChatWebSocket(onMessage), { wrapper });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });
    act(() =>
      messageHandler?.({
        data: JSON.stringify({ type: 'model_updated', model: 'gpt-4' }),
      } as MessageEvent),
    );
    expect(onMessage).toHaveBeenCalled();
  });

  it('handles effort_updated', async () => {
    const onMessage = vi.fn();
    renderHook(() => useChatWebSocket(onMessage), { wrapper });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });
    act(() =>
      messageHandler?.({
        data: JSON.stringify({ type: 'effort_updated', effort: 'high' }),
      } as MessageEvent),
    );
    expect(onMessage).toHaveBeenCalled();
  });

  it('handles invalid json payload safely', async () => {
    renderHook(() => useChatWebSocket(), { wrapper });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });
    expect(() => {
      act(() => messageHandler?.({ data: 'invalid json' } as MessageEvent));
    }).not.toThrow();
  });

  it('handles connect edge case where we are not authenticated', async () => {
    const { isAuthenticated } = await import('../api-url');
    // @ts-expect-error Mock
    isAuthenticated.mockReturnValue(false);

    let constructed = false;
    vi.stubGlobal(
      'WebSocket',
      class MockWS {
        close = vi.fn();
        constructor() {
          constructed = true;
        }
      },
    );

    renderHook(() => useChatWebSocket(), { wrapper });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });

    expect(constructed).toBe(false); // It won't have created a WebSocket because isAuthenticated is false
    // @ts-expect-error Reset mock
    isAuthenticated.mockReturnValue(true);
  });

  it('can schedule both timers again after switching while disconnected', () => {
    vi.useFakeTimers();
    const sockets: MockWS[] = [];
    class MockWS {
      close = vi.fn();
      onclose?: (event: { code: number }) => void;
      constructor() {
        sockets.push(this);
      }
    }
    vi.stubGlobal('WebSocket', MockWS);
    const { result, rerender, unmount } = renderHook(
      (id: string) => useChatWebSocket(
        undefined, undefined, undefined, undefined, undefined,
        undefined, undefined, undefined, id,
      ),
      { wrapper, initialProps: 'first' },
    );
    try {
      act(() => sockets[0].onclose?.({ code: 1006 }));
      rerender('second');
      expect(sockets).toHaveLength(2);
      act(() => sockets[1].onclose?.({ code: 1006 }));
      act(() => { vi.runAllTimers(); });
      expect(sockets).toHaveLength(3);
      expect(result.current.state).toBe(CHAT_STATES.AGENT_OFFLINE);
    } finally {
      unmount();
      vi.useRealTimers();
    }
  });

  it('schedules reconnect on unknown close code, and clears timer on open/unmount/reconnect', () => {
    vi.useFakeTimers();

    class MockWS {
      readyState = 1;
      send = vi.fn();
      close = vi.fn();
      addEventListener = vi.fn();
      removeEventListener = vi.fn();
      _onopen?: () => void;
      _onclose?: (e: { code: number }) => void;
      constructor() {
        // eslint-disable-next-line @typescript-eslint/no-this-alias
        createdWs = this;
      }
      set onopen(handler: () => void) {
        this._onopen = handler;
      }
      set onclose(handler: (e: { code: number }) => void) {
        this._onclose = handler;
      }
    }
    let createdWs: MockWS | undefined;

    vi.stubGlobal('WebSocket', MockWS);

    const { result, unmount } = renderHook(() => useChatWebSocket(), {
      wrapper,
    });

    // Unknown close -> triggers reconnect timeout
    act(() => {
      createdWs?._onclose?.({ code: 1006 });
    });
    expect(result.current.state).toBe(CHAT_STATES.INITIALIZING);

    act(() => {
      result.current.reconnect();
    });

    act(() => {
      createdWs?._onclose?.({ code: 1006 });
    });

    act(() => {
      vi.runAllTimers();
    });

    expect(result.current.state).toBe(CHAT_STATES.AGENT_OFFLINE);

    act(() => {
      createdWs?._onclose?.({ code: 1006 }); // Trigger again
    });

    act(() => {
      createdWs?._onopen?.();
    });

    act(() => {
      createdWs?._onclose?.({ code: 1006 });
    });

    unmount();

    vi.useRealTimers();
  });

  it('connects with token if getAuthTokenForRequest returns a token', async () => {
    const { getAuthTokenForRequest } = await import('../api-url');
    // @ts-expect-error Mock
    getAuthTokenForRequest.mockReturnValueOnce('mock-token');

    let capturedUrl = '';
    vi.stubGlobal(
      'WebSocket',
      class MockWS {
        constructor(url: string) {
          capturedUrl = url;
        }
        close = vi.fn();
        addEventListener = vi.fn();
        removeEventListener = vi.fn();
      },
    );

    renderHook(() => useChatWebSocket(), { wrapper });

    expect(capturedUrl).toContain('token=mock-token');
  });

  it('connects with conversation_id for non-default conversations', () => {
    let capturedUrl = '';
    vi.stubGlobal(
      'WebSocket',
      class MockWS {
        constructor(url: string) {
          capturedUrl = url;
        }
        close = vi.fn();
        addEventListener = vi.fn();
        removeEventListener = vi.fn();
      },
    );

    renderHook(
      () =>
        useChatWebSocket(
          undefined,
          undefined,
          undefined,
          undefined,
          undefined,
          undefined,
          undefined,
          undefined,
          'thread-123',
        ),
      { wrapper },
    );

    expect(capturedUrl).toBe('ws://test/ws?conversation_id=thread-123');
  });

  it('handles optional chaining and state fallbacks gracefully', () => {
    let messageHandler: ((event: MessageEvent) => void) | null = null;
    let closeHandler: ((event: CloseEvent) => void) | null = null;
    vi.stubGlobal(
      'WebSocket',
      class MockWS {
        readyState = 1;
        send = vi.fn();
        close = vi.fn();
        addEventListener = vi.fn();
        removeEventListener = vi.fn();
        set onmessage(handler: ((event: MessageEvent) => void) | null) {
          messageHandler = handler;
        }
        set onclose(handler: ((event: CloseEvent) => void) | null) {
          closeHandler = handler;
        }
      },
    );
    const onMessage = vi.fn();
    const onStreamEnd = vi.fn();
    const onThinkingCallbacks = {
      onReasoningStart: vi.fn(),
      onReasoningChunk: vi.fn(),
      onReasoningEnd: vi.fn(),
      onThinkingStep: vi.fn(),
      onToolOrFile: vi.fn(),
    };

    const { result } = renderHook(
      () =>
        useChatWebSocket(
          onMessage,
          undefined,
          undefined,
          onStreamEnd,
          onThinkingCallbacks,
          vi.fn(),
        ),
      { wrapper },
    );

    act(() => {
      messageHandler?.({
        data: JSON.stringify({ type: 'auth_url_generated' }),
      } as MessageEvent);
      messageHandler?.({
        data: JSON.stringify({ type: 'auth_device_code' }),
      } as MessageEvent);
      messageHandler?.({
        data: JSON.stringify({ type: 'error' }),
      } as MessageEvent);
      messageHandler?.({
        data: JSON.stringify({ type: 'stream_chunk' }),
      } as MessageEvent);
      messageHandler?.({
        data: JSON.stringify({ type: 'reasoning_start' }),
      } as MessageEvent);
      messageHandler?.({
        data: JSON.stringify({ type: 'reasoning_end' }),
      } as MessageEvent);
      messageHandler?.({
        data: JSON.stringify({ type: 'reasoning_chunk', text: 'chunk' }),
      } as MessageEvent);
      messageHandler?.({
        data: JSON.stringify({ type: 'reasoning_chunk' }),
      } as MessageEvent); // branch: d.text ?? ''
      messageHandler?.({
        data: JSON.stringify({ type: 'thinking_step', id: '1' }),
      } as MessageEvent);
      messageHandler?.({
        data: JSON.stringify({ type: 'thinking_step' }),
      } as MessageEvent); // branch: d.id ?? ''
      messageHandler?.({
        data: JSON.stringify({ type: 'tool_call', name: 'tool' }),
      } as MessageEvent);
      messageHandler?.({
        data: JSON.stringify({ type: 'tool_call' }),
      } as MessageEvent); // branch: d.name ?? ''
      messageHandler?.({
        data: JSON.stringify({ type: 'file_created', name: 'file' }),
      } as MessageEvent);
      messageHandler?.({
        data: JSON.stringify({ type: 'file_created' }),
      } as MessageEvent); // branch: d.name ?? ''
      messageHandler?.({
        data: JSON.stringify({
          type: 'activity_snapshot',
          activity: [{ id: '1' }],
        }),
      } as MessageEvent);
      messageHandler?.({
        data: JSON.stringify({ type: 'stream_end' }),
      } as MessageEvent);
      messageHandler?.({
        data: JSON.stringify({ type: 'activity_appended', entry: { id: '2' } }),
      } as MessageEvent);
      messageHandler?.({
        data: JSON.stringify({ type: 'activity_appended' }),
      } as MessageEvent); // no entry branch
      messageHandler?.({
        data: JSON.stringify({ type: 'activity_updated' }),
      } as MessageEvent); // no entry
      messageHandler?.({
        data: JSON.stringify({
          type: 'activity_updated',
          entry: { id: '1', updated: true },
        }),
      } as MessageEvent); // matched ID
      messageHandler?.({
        data: JSON.stringify({
          type: 'activity_updated',
          entry: { id: 'unknown' },
        }),
      } as MessageEvent); // unmatched ID
      messageHandler?.({
        data: JSON.stringify({ type: 'message', role: 'assistant' }),
      } as MessageEvent); // test role assistant
      messageHandler?.({
        data: JSON.stringify({ type: 'message', role: 'user' }),
      } as MessageEvent); // test role user
      messageHandler?.({
        data: JSON.stringify({ type: 'playground_changed' }),
      } as MessageEvent);
      messageHandler?.({
        data: JSON.stringify({
          type: 'activity_snapshot',
          activity: 'not-an-array',
        }),
      } as MessageEvent); // snapshot not array branch
    });

    act(() => {
      closeHandler?.({ code: 1006 } as CloseEvent);
      closeHandler?.({ code: 1006 } as CloseEvent); // already has reconnectTimerRef
    });

    act(() => {
      messageHandler?.({
        data: JSON.stringify({ type: 'auth_url_generated' }),
      } as MessageEvent);
      messageHandler?.({
        data: JSON.stringify({
          type: 'auth_status',
          status: 'unauthenticated',
        }),
      } as MessageEvent);
    });
    expect(result.current.state).toBe(CHAT_STATES.AUTH_PENDING);

    // Server auth status is authoritative on reconnect and clears stale awaiting state.
    act(() => {
      messageHandler?.({
        data: JSON.stringify({ type: 'stream_start' }),
      } as MessageEvent);
      messageHandler?.({
        data: JSON.stringify({
          type: 'auth_status',
          status: 'authenticated',
          isProcessing: false,
        }),
      } as MessageEvent);
    });
    expect(result.current.state).toBe(CHAT_STATES.AUTHENTICATED);
  });
});
