import React from 'react';
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { renderHook, waitFor, act } from '@testing-library/react';
import { MemoryRouter } from 'react-router-dom';
import { useChatInitialData } from './use-chat-initial-data';
import type { ChatListItem } from './message-list';
import { olderRuntimeConfig, replyLinkRuntimeConfig } from './reply-link.fixtures';

const mockApiRequest = vi.fn();
vi.mock('../api-url', async () => ({
  ...await vi.importActual<typeof import('../api-url')>('../api-url'),
  apiRequest: (path: string, opts?: RequestInit) => mockApiRequest(path, opts),
}));

function wrapper({ children }: { children: React.ReactNode }) {
  return (
    <MemoryRouter>
      {children}
    </MemoryRouter>
  );
}

describe('useChatInitialData', () => {
  afterEach(() => {
    delete (window as Window & { __BASENAME__?: string }).__BASENAME__;
    vi.unstubAllGlobals();
  });

  it.each(['', '/agents/first', '/agents/second%20agent'])('loads optional runtime configuration through prefix %s', async (prefix) => {
    (window as Window & { __BASENAME__?: string }).__BASENAME__ = prefix;
    const fetchMock = vi.fn().mockResolvedValue({ ok: true, json: async () => ({ agentProvider: 'mock' }) });
    vi.stubGlobal('fetch', fetchMock);
    const { result } = renderHook(() => useChatInitialData(false), { wrapper });
    await waitFor(() => expect(result.current.agentProvider).toBe('mock'));
    expect(fetchMock).toHaveBeenCalledWith(`${prefix}/api/runtime-config`);
    expect(mockApiRequest).not.toHaveBeenCalled();
  });

  it('keeps runtime configuration optional when the request fails', async () => {
    vi.stubGlobal('fetch', vi.fn().mockRejectedValue(new Error('offline')));
    const { result } = renderHook(() => useChatInitialData(false), { wrapper });
    await act(async () => { await Promise.resolve(); });
    expect(result.current.agentProvider).toBeNull();
  });

  it('stores the same provider identity with or without requestReplyLink', async () => {
    const consoleError = vi.spyOn(console, 'error');
    try {
      for (const config of [olderRuntimeConfig, replyLinkRuntimeConfig]) {
        const fetchMock = vi.fn().mockResolvedValue(Response.json(config));
        vi.stubGlobal('fetch', fetchMock);
        const { result, unmount } = renderHook(() => useChatInitialData(false), { wrapper });

        await waitFor(() => expect(result.current.agentProvider).toBe('openai-codex'));
        expect(fetchMock).toHaveBeenCalledWith('/api/runtime-config');
        expect(result.current).not.toHaveProperty('requestReplyLink');
        unmount();
      }
      expect(consoleError).not.toHaveBeenCalled();
    } finally {
      consoleError.mockRestore();
    }
  });
  beforeEach(() => {
    mockApiRequest.mockReset();
  });

  it('returns messages and modelOptions and loadMessages', () => {
    mockApiRequest.mockImplementation(() => new Promise(() => undefined));
    const { result } = renderHook(() => useChatInitialData(false), { wrapper });
    expect(result.current.messages).toEqual([]);
    expect(result.current.modelOptions).toEqual([]);
    expect(typeof result.current.loadMessages).toBe('function');
  });

  it('when authenticated fetches messages and model options', async () => {
    mockApiRequest
      .mockResolvedValueOnce({ ok: true, status: 200, json: async () => [] })
      .mockResolvedValueOnce({
        ok: true,
        status: 200,
        json: async () => ['gpt-4', 'claude'],
      });
    const { result } = renderHook(() => useChatInitialData(true), { wrapper });
    await waitFor(() => {
      expect(mockApiRequest).toHaveBeenCalled();
    });
    await waitFor(() => {
      expect(result.current.messages).toEqual([]);
      expect(result.current.modelOptions).toEqual(['gpt-4', 'claude']);
    });
  });

  it('fetches conversation-scoped messages for non-default conversations', async () => {
    mockApiRequest
      .mockResolvedValueOnce({
        ok: true,
        status: 200,
        json: async () => [
          { role: 'user', body: 'thread body', created_at: '2026-01-01' },
        ],
      })
      .mockResolvedValueOnce({ ok: true, status: 200, json: async () => [] });

    const { result } = renderHook(
      () => useChatInitialData(true, 'thread-123'),
      { wrapper },
    );

    await waitFor(() => {
      expect(mockApiRequest).toHaveBeenCalledWith(
        '/api/conversations/thread-123/messages',
        undefined,
      );
    });
    await waitFor(() => {
      expect(result.current.messages).toHaveLength(1);
    });
  });

  it('when not authenticated does not fetch', () => {
    const { result } = renderHook(() => useChatInitialData(false), { wrapper });
    expect(mockApiRequest).not.toHaveBeenCalled();
    expect(result.current.messages).toEqual([]);
  });

  it('setMessages updates messages', async () => {
    mockApiRequest.mockResolvedValue({
      ok: true,
      status: 200,
      json: async () => [],
    });
    const { result } = renderHook(() => useChatInitialData(true), { wrapper });
    await waitFor(() => {
      expect(mockApiRequest).toHaveBeenCalled();
    });
    result.current.setMessages([
      { role: 'user', body: 'hi', created_at: '2020-01-01' },
    ] as ChatListItem[]);
    await waitFor(() => {
      expect(result.current.messages).toHaveLength(1);
      const first = result.current.messages[0];
      expect(!('kind' in first) && first.body).toBe('hi');
    });
  });

  it('keeps cached conversation messages when a reload fails', async () => {
    mockApiRequest
      .mockResolvedValueOnce({
        ok: true,
        status: 200,
        json: async () => [
          { role: 'user', body: 'persisted', created_at: '2026-01-01' },
        ],
      })
      .mockResolvedValueOnce({ ok: true, status: 200, json: async () => [] });

    const { result } = renderHook(() => useChatInitialData(true, 'thread-1'), {
      wrapper,
    });
    await waitFor(() => {
      expect(result.current.messages).toHaveLength(1);
    });

    act(() => {
      result.current.setMessages(
        (prev) =>
          [
            ...prev,
            {
              role: 'assistant',
              body: 'local response',
              created_at: '2026-01-01',
            },
          ] as ChatListItem[],
      );
    });
    expect(result.current.messages).toHaveLength(2);

    mockApiRequest.mockRejectedValueOnce(new Error('network'));

    await act(async () => {
      await result.current.loadMessages();
    });

    expect(result.current.messages).toHaveLength(2);
    const second = result.current.messages[1];
    expect(!('kind' in second) && second.body).toBe('local response');
    expect(result.current.messagesLoadError).toBe(true);
  });

  it('exposes whether the latest message history load failed', async () => {
    mockApiRequest
      .mockRejectedValueOnce(new Error('network'))
      .mockResolvedValueOnce({ ok: true, status: 200, json: async () => [] });

    const { result } = renderHook(() => useChatInitialData(true, 'thread-1'), {
      wrapper,
    });

    await waitFor(() => {
      expect(result.current.messagesLoaded).toBe(true);
    });
    expect(result.current.messagesLoadError).toBe(true);
  });

  describe('refreshMessages', () => {
    const row = (id: string | undefined, role: string, body: string): ChatListItem => ({
      ...(id ? { id } : {}),
      role,
      body,
      created_at: '2026-01-01',
    });
    const response = (rows: unknown[]) => ({ ok: true, status: 200, json: async () => rows });
    const shown = (items: ChatListItem[]) =>
      items.map((item) => ('kind' in item ? item.kind : [item.id, item.body]));

    async function renderHistory(rows: ChatListItem[]) {
      mockApiRequest
        .mockResolvedValueOnce(response(rows))
        .mockResolvedValueOnce(response([]));
      const { result } = renderHook(() => useChatInitialData(true, 'thread-1'), { wrapper });
      await waitFor(() => expect(result.current.messagesLoaded).toBe(true));
      return result;
    }

    async function refreshWhile(
      result: Awaited<ReturnType<typeof renderHistory>>,
      arrive: ChatListItem[],
      rows: ChatListItem[],
    ) {
      let respond: (value: unknown) => void = () => undefined;
      mockApiRequest.mockReturnValueOnce(new Promise((resolve) => { respond = resolve; }));
      let done: Promise<void> = Promise.resolve();
      act(() => { done = result.current.refreshMessages(); });
      act(() => { result.current.setMessages((prev) => [...prev, ...arrive]); });
      await act(async () => {
        respond(response(rows));
        await done;
      });
    }

    it('keeps a live append through a stale successful reload, then a failed reload', async () => {
      const first = row('u1', 'user', 'First');
      const reply = row('a1', 'assistant', 'A live reply');
      const result = await renderHistory([first]);
      let finish!: () => void;
      mockApiRequest.mockImplementationOnce(() => new Promise(resolve => {
        finish = () => resolve(response([first]));
      }));
      let done!: Promise<void>;
      act(() => { done = result.current.loadMessages(); });
      act(() => { result.current.setMessages(prev => [...prev, reply]); });
      await act(async () => { finish(); await done; });
      expect(result.current.messages).toEqual([first, reply]);
      mockApiRequest.mockRejectedValueOnce(new Error('offline'));
      await act(async () => { await result.current.loadMessages(); });
      expect(result.current.messagesLoadError).toBe(true);
      expect(result.current.messages).toEqual([first, reply]);
    });

    it('ignores a stale reconnect snapshot after a newer server correction', async () => {
      const first = row('u1', 'user', 'First');
      const result = await renderHistory([first]);
      let finish!: () => void;
      mockApiRequest.mockImplementationOnce(() => new Promise(resolve => {
        finish = () => resolve(response([first]));
      }));
      const corrected = row('u1', 'user', 'Correction');
      mockApiRequest.mockResolvedValueOnce(response([corrected]));
      let done!: Promise<void>;
      act(() => { done = result.current.refreshMessages(); });
      await act(async () => { await result.current.refreshMessages(); });
      expect(result.current.messages).toEqual([corrected]);
      await act(async () => { finish(); await done; });
      expect(result.current.messages).toEqual([corrected]);
    });

    it.each(['initial', 'reconnect'])('fences the pre-reset %s read before an empty refresh', async (source) => {
      const first = row('old', 'assistant', 'Previous history');
      const live = row('new', 'user', 'After reset');
      const result = await renderHistory([first]);
      let finishOld!: () => void;
      let finishNew!: () => void;
      mockApiRequest
        .mockImplementationOnce(() => new Promise(resolve => {
          finishOld = () => resolve(response([first]));
        }))
        .mockImplementationOnce(() => new Promise(resolve => {
          finishNew = () => resolve(response([]));
        }));
      let old!: Promise<void>;
      let fresh!: Promise<void>;
      act(() => {
        old = source === 'initial' ? result.current.loadMessages() : result.current.refreshMessages();
      });
      act(() => { result.current.resetHistory('2026-01-02'); });
      expect(shown(result.current.messages)).toEqual(['reset_separator']);
      expect(result.current.messagesLoaded).toBe(true);
      act(() => { fresh = result.current.refreshMessages(); });
      await act(async () => { finishOld(); await old; });
      expect(shown(result.current.messages)).toEqual(['reset_separator']);
      act(() => { result.current.setMessages(prev => [...prev, live]); });
      await act(async () => { finishNew(); await fresh; });
      expect(result.current.messages).toEqual([live]);
      expect(result.current.messagesLoadError).toBe(false);
    });

    it('keeps what arrives while the history is read', async () => {
      const result = await renderHistory([row('u1', 'user', 'First')]);
      await refreshWhile(
        result,
        [row('u2', 'user', 'Second'), row(undefined, 'assistant', 'Second reply'), row('u3', 'user', 'Third')],
        [row('u1', 'user', 'First'), row('a1', 'assistant', 'First reply'), row('u2', 'user', 'Second')],
      );
      expect(shown(result.current.messages)).toEqual([
        ['u1', 'First'],
        ['a1', 'First reply'],
        ['u2', 'Second'],
        [undefined, 'Second reply'],
        ['u3', 'Third'],
      ]);
    });

    it('replaces an incomplete reply and keeps an unsent repeat of an earlier message', async () => {
      const result = await renderHistory([row('u1', 'user', 'Continue')]);
      const repeat = { ...row(undefined, 'user', 'Continue'), optimistic: true } as ChatListItem;
      act(() => {
        result.current.setMessages((prev) => [...prev, row(undefined, 'assistant', 'one,'), repeat]);
      });
      const saved = [row('u1', 'user', 'Continue'), row('a1', 'assistant', 'one, two')];
      await refreshWhile(result, [], saved);
      expect(shown(result.current.messages)).toEqual([
        ['u1', 'Continue'],
        ['a1', 'one, two'],
        [undefined, 'Continue'],
      ]);

      await refreshWhile(result, [], [...saved, row('u2', 'user', 'Continue')]);
      expect(shown(result.current.messages)).toEqual([
        ['u1', 'Continue'],
        ['a1', 'one, two'],
        ['u2', 'Continue'],
      ]);
    });
  });

  it('protects the refreshed options from a delayed initial GET and earlier refresh', async () => {
    let finishInitial!: () => void;
    let finishFirst!: () => void;
    let finishLatest!: () => void;
    const pending = (label: string, register: (finish: () => void) => void) =>
      new Promise(resolve => register(() => resolve(Response.json([label]))));
    mockApiRequest.mockResolvedValueOnce(Response.json([]))
      .mockImplementationOnce(() => pending('initial', f => { finishInitial = f; }))
      .mockImplementationOnce(() => pending('first', f => { finishFirst = f; }))
      .mockImplementationOnce(() => pending('latest', f => { finishLatest = f; }));
    const { result } = renderHook(() => useChatInitialData(true), { wrapper });
    let older!: Promise<void>;
    let latest!: Promise<void>;
    act(() => {
      older = result.current.refreshModelOptions();
      latest = result.current.refreshModelOptions();
    });
    await act(async () => { finishFirst(); await older; });
    expect(result.current.refreshingModels).toBe(true);
    await act(async () => { finishLatest(); await latest; });
    expect(result.current.refreshingModels).toBe(false);
    await act(async () => { finishInitial(); });
    expect(result.current.modelOptions).toEqual(['latest']);
  });

  it('refreshModelOptions calls POST and updates modelOptions', async () => {
    mockApiRequest
      .mockResolvedValueOnce({ ok: true, status: 200, json: async () => [] })
      .mockResolvedValueOnce({ ok: true, status: 200, json: async () => [] });
    const { result } = renderHook(() => useChatInitialData(true), { wrapper });
    await waitFor(() => {
      expect(mockApiRequest).toHaveBeenCalledTimes(2);
    });
    expect(result.current.modelOptions).toEqual([]);

    mockApiRequest.mockResolvedValueOnce({
      ok: true,
      status: 200,
      json: async () => ['model-a', 'model-b'],
    });

    await act(async () => {
      await result.current.refreshModelOptions();
    });

    expect(mockApiRequest).toHaveBeenCalledWith('/api/model-options/refresh', {
      method: 'POST',
    });
    expect(result.current.modelOptions).toEqual(['model-a', 'model-b']);
    expect(result.current.refreshingModels).toBe(false);
  });

  it('refreshModelOptions keeps existing options on error', async () => {
    mockApiRequest
      .mockResolvedValueOnce({ ok: true, status: 200, json: async () => [] })
      .mockResolvedValueOnce({
        ok: true,
        status: 200,
        json: async () => ['existing'],
      });
    const { result } = renderHook(() => useChatInitialData(true), { wrapper });
    await waitFor(() => {
      expect(result.current.modelOptions).toEqual(['existing']);
    });

    mockApiRequest.mockRejectedValueOnce(new Error('network'));

    await act(async () => {
      await result.current.refreshModelOptions();
    });

    expect(result.current.modelOptions).toEqual(['existing']);
  });
});
