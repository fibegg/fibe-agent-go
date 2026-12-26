import { act, renderHook, waitFor } from '@testing-library/react';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { getActiveConversationId, useConversations, type ConversationMeta } from './use-conversations';

const mockApiRequest = vi.fn();

vi.mock('../api-url', () => ({
  apiRequest: (path: string, opts?: RequestInit) => mockApiRequest(path, opts),
}));

const DEFAULT_CONV: ConversationMeta = {
  id: 'default',
  title: 'Default',
  createdAt: '2026-01-01T00:00:00.000Z',
  lastMessageAt: '2026-01-01T00:00:00.000Z',
};

const THREAD_CONV: ConversationMeta = {
  id: 'thread-1',
  title: 'Thread one',
  createdAt: '2026-01-01T00:00:00.000Z',
  lastMessageAt: '2026-01-01T00:00:01.000Z',
};

function okJson(data: unknown) {
  return { ok: true, status: 200, json: async () => data };
}

describe('useConversations', () => {
  beforeEach(() => {
    mockApiRequest.mockReset();
    localStorage.clear();
    window.history.replaceState(null, '', '/');
  });

  it('prefers the URL conversation over localStorage on page load', () => {
    localStorage.setItem('fibe:activeConversationId', 'default');
    window.history.replaceState(null, '', '/?c=thread-1');

    expect(getActiveConversationId()).toBe('thread-1');
  });

  it('validates the URL-selected conversation without falling back to stored default', async () => {
    localStorage.setItem('fibe:activeConversationId', 'default');
    window.history.replaceState(null, '', '/?c=thread-1');
    mockApiRequest.mockResolvedValue(okJson([DEFAULT_CONV, THREAD_CONV]));

    const { result } = renderHook(() => useConversations());

    await waitFor(() => expect(result.current.loading).toBe(false));
    expect(result.current.activeId).toBe('thread-1');
    expect(localStorage.getItem('fibe:activeConversationId')).toBe('thread-1');
    expect(window.location.search).toBe('?c=thread-1');
  });

  it('falls back to default when the active conversation no longer exists', async () => {
    localStorage.setItem('fibe:activeConversationId', 'thread-missing');
    window.history.replaceState(null, '', '/?c=thread-missing');
    mockApiRequest.mockResolvedValue(okJson([DEFAULT_CONV]));

    const { result } = renderHook(() => useConversations());

    await waitFor(() => expect(result.current.loading).toBe(false));
    expect(result.current.activeId).toBe('default');
    expect(localStorage.getItem('fibe:activeConversationId')).toBe('default');
    expect(window.location.search).toBe('');
  });

  it('switches conversations through the same state, storage, and URL path', async () => {
    mockApiRequest.mockResolvedValue(okJson([DEFAULT_CONV, THREAD_CONV]));
    const { result } = renderHook(() => useConversations());
    await waitFor(() => expect(result.current.loading).toBe(false));

    act(() => {
      result.current.switchTo('thread-1');
    });

    expect(result.current.activeId).toBe('thread-1');
    expect(localStorage.getItem('fibe:activeConversationId')).toBe('thread-1');
    expect(window.location.search).toBe('?c=thread-1');
  });

  it.each([
    { ...okJson({ id: 'error' }), ok: false },
    okJson({}),
    okJson({ id: ' ' }),
    okJson({ id: 123 }),
  ])('leaves selection, storage and history intact on invalid create response %#', async (response) => {
    window.history.replaceState(null, '', '/?c=thread-1');
    mockApiRequest.mockResolvedValueOnce(okJson([DEFAULT_CONV, THREAD_CONV]))
      .mockResolvedValueOnce(response);
    const { result } = renderHook(useConversations);
    await waitFor(() => expect(result.current.loading).toBe(false));
    await act(async () => { await expect(result.current.create()).rejects.toThrow(); });
    expect(mockApiRequest).toHaveBeenCalledTimes(2);
    expect(result.current.activeId).toBe(THREAD_CONV.id);
    expect(localStorage.getItem('fibe:activeConversationId')).toBe(THREAD_CONV.id);
    expect(window.location.search).toBe('?c=thread-1');
  });

  it.each([true, false])('lists the new conversation and respects navigation during create, navigated=%s', async navigated => {
    const created = { ...THREAD_CONV, id: 'thread-2' };
    let respond!: () => void;
    mockApiRequest.mockResolvedValueOnce(okJson([DEFAULT_CONV, THREAD_CONV]))
      .mockImplementationOnce(() => new Promise(resolve => {
        respond = () => resolve(okJson(created));
      }))
      .mockResolvedValueOnce(okJson([DEFAULT_CONV, THREAD_CONV, created]));
    const { result } = renderHook(useConversations);
    await waitFor(() => expect(result.current.loading).toBe(false));
    await act(async () => {
      const request = result.current.create();
      if (navigated) {
        result.current.switchTo(THREAD_CONV.id);
        result.current.switchTo(DEFAULT_CONV.id);
      }
      respond();
      await request;
    });
    const expected = navigated ? DEFAULT_CONV.id : created.id;
    expect(result.current.conversations).toContainEqual(created);
    expect(result.current.activeId).toBe(expected);
    expect(localStorage.getItem('fibe:activeConversationId')).toBe(expected);
    expect(window.location.search).toBe(navigated ? '' : '?c=thread-2');
  });

  it('rejects refused manual renames and retries a refused automatic title without splitting Unicode', async () => {
    const original = { ...THREAD_CONV, title: 'New chat' };
    const prefix = 'a'.repeat(58);
    const prompt = prefix + '🧭 more';
    const renamed = { ...original, title: prefix + '🧭…' };
    mockApiRequest.mockResolvedValueOnce(okJson([DEFAULT_CONV, original]))
      .mockResolvedValueOnce(okJson({ ok: false }))
      .mockResolvedValueOnce(okJson({ ok: false }))
      .mockResolvedValueOnce(okJson({ ok: true }))
      .mockResolvedValueOnce(okJson([DEFAULT_CONV, renamed]));
    const { result } = renderHook(useConversations);
    await waitFor(() => expect(result.current.loading).toBe(false));
    await act(async () => {
      await expect(result.current.rename(original.id, 'manual')).rejects.toThrow();
      result.current.autoTitle(original.id, prompt);
      result.current.autoTitle(original.id, 'duplicate');
    });
    expect(mockApiRequest).toHaveBeenCalledTimes(3);
    expect(result.current.conversations[1]).toEqual(original);
    await act(async () => result.current.autoTitle(original.id, prompt));
    expect(mockApiRequest).toHaveBeenCalledTimes(5);
    expect(JSON.parse(mockApiRequest.mock.calls[3][1].body).title).toBe(renamed.title);
    expect(result.current.conversations[1]).toEqual(renamed);
  });
});
