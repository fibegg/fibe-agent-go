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
    <MemoryRouter future={{ v7_startTransition: true, v7_relativeSplatPath: true }}>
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
