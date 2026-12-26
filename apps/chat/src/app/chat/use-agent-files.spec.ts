import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { renderHook, act } from '@testing-library/react';
import { useAgentFiles } from './use-agent-files';

const { mockApiRequest } = vi.hoisted(() => ({
  mockApiRequest: vi.fn(),
}));

vi.mock('../api-url', () => ({
  apiRequest: mockApiRequest,
}));

vi.mock('@shared/api-paths', () => ({
  API_PATHS: {
    AGENT_FILES: '/agent/files',
    AGENT_FILES_STATS: '/agent/files/stats',
  },
}));

vi.mock('../layout-constants', () => ({
  REFETCH_WHEN_EMPTY_MS: 500,
  getInitialSidebarCollapsed: () => false,
  getInitialRightSidebarCollapsed: () => false,
  persistSidebarCollapsed: vi.fn(),
  persistRightSidebarCollapsed: vi.fn(),
}));

async function flushAll() {
  await act(async () => {
    await Promise.resolve();
    await Promise.resolve();
    await Promise.resolve();
    await Promise.resolve();
  });
}

describe('useAgentFiles', () => {
  beforeEach(() => {
    // Use real timers to avoid deadlock with waitFor + fake timers
    mockApiRequest.mockReset();
  });

  afterEach(() => {
    vi.clearAllMocks();
  });

  it('starts with loading=true and empty tree', () => {
    mockApiRequest.mockResolvedValue({
      ok: true,
      status: 200,
      json: async () => [],
    });
    const { result } = renderHook(() => useAgentFiles());
    expect(result.current.loading).toBe(true);
    expect(result.current.tree).toEqual([]);
  });

  it('loads tree data from API', async () => {
    const fakeTree = [
      { name: 'file.ts', path: 'file.ts', type: 'file' as const },
    ];
    mockApiRequest.mockResolvedValue({
      ok: true,
      status: 200,
      json: async () => fakeTree,
    });

    const { result } = renderHook(() => useAgentFiles());
    await flushAll();

    expect(result.current.tree).toEqual(fakeTree);
    expect(result.current.hasFiles).toBe(true);
    expect(result.current.loading).toBe(false);
  });

  it('returns hasFiles=false when tree is empty', async () => {
    mockApiRequest.mockResolvedValue({
      ok: true,
      status: 200,
      json: async () => [],
    });

    const { result } = renderHook(() => useAgentFiles());
    await flushAll();

    expect(result.current.hasFiles).toBe(false);
  });

  it('clears tree on 401 response', async () => {
    mockApiRequest.mockResolvedValue({ ok: false, status: 401 });

    const { result } = renderHook(() => useAgentFiles());
    await flushAll();

    expect(result.current.tree).toEqual([]);
    expect(result.current.loading).toBe(false);
  });

  it('sets error and leaves tree empty on initial network failure', async () => {
    mockApiRequest.mockRejectedValue(new Error('Network error'));

    const { result } = renderHook(() => useAgentFiles());
    await flushAll();

    expect(result.current.error).toBe('Network error');
    expect(result.current.tree).toEqual([]);
    expect(result.current.loading).toBe(false);
  });

  it('does not clear existing tree on network failure', async () => {
    const fakeTree = [
      { name: 'file.ts', path: 'file.ts', type: 'file' as const },
    ];
    mockApiRequest.mockResolvedValueOnce({
      ok: true,
      status: 200,
      json: async () => fakeTree,
    });

    const { result } = renderHook(() => useAgentFiles());
    await flushAll();

    expect(result.current.tree).toEqual(fakeTree);

    mockApiRequest.mockRejectedValueOnce(new Error('Network error'));
    await act(async () => {
      await result.current.refetch();
    });

    expect(result.current.error).toBe('Network error');
    expect(result.current.tree).toEqual(fakeTree);
  });

  it('sets error message for non-Error throws', async () => {
    mockApiRequest.mockRejectedValue('string error');

    const { result } = renderHook(() => useAgentFiles());
    await flushAll();

    expect(result.current.error).toBe('Failed to load');
  });

  it('sets error on non-ok non-401 response', async () => {
    mockApiRequest.mockResolvedValue({ ok: false, status: 500 });

    const { result } = renderHook(() => useAgentFiles());
    await flushAll();

    expect(result.current.error).toBeTruthy();
  });

  it('fetchStats updates stats when API returns ok', async () => {
    const fakeTree = [{ name: 'a.ts', path: 'a.ts', type: 'file' as const }];
    mockApiRequest
      .mockResolvedValueOnce({
        ok: true,
        status: 200,
        json: async () => fakeTree,
      })
      .mockResolvedValue({
        ok: true,
        json: async () => ({ fileCount: 5, totalLines: 100 }),
      });

    const { result } = renderHook(() => useAgentFiles());
    await flushAll();

    expect(result.current.stats.fileCount).toBe(5);
  });

  it('exposes workspace availability from stats', async () => {
    mockApiRequest
      .mockResolvedValueOnce({ ok: true, status: 200, json: async () => [] })
      .mockResolvedValue({
        ok: true,
        json: async () => ({
          fileCount: 0,
          totalLines: 0,
          workspaceAvailable: true,
        }),
      });

    const { result } = renderHook(() => useAgentFiles('thread-a'));
    await flushAll();

    expect(result.current.hasFiles).toBe(false);
    expect(result.current.workspaceAvailable).toBe(true);
  });

  it('resets workspace availability when switching conversations', async () => {
    mockApiRequest
      .mockResolvedValueOnce({ ok: true, status: 200, json: async () => [] })
      .mockResolvedValueOnce({
        ok: true,
        json: async () => ({
          fileCount: 0,
          totalLines: 0,
          workspaceAvailable: true,
        }),
      })
      .mockResolvedValue({ ok: true, status: 200, json: async () => [] });

    const { result, rerender } = renderHook(
      ({ conversationId }) => useAgentFiles(conversationId),
      { initialProps: { conversationId: 'thread-a' } },
    );
    await flushAll();
    expect(result.current.workspaceAvailable).toBe(true);

    rerender({ conversationId: 'thread-b' });

    expect(result.current.workspaceAvailable).toBe(false);
  });

  it('handles stats fetch failure gracefully', async () => {
    mockApiRequest
      .mockResolvedValueOnce({ ok: true, status: 200, json: async () => [] })
      .mockRejectedValue(new Error('Stats failed'));

    const { result } = renderHook(() => useAgentFiles());
    await flushAll();

    expect(result.current.stats.fileCount).toBe(0);
  });

  it('exposes a refetch function', async () => {
    mockApiRequest.mockResolvedValue({
      ok: true,
      status: 200,
      json: async () => [],
    });

    const { result } = renderHook(() => useAgentFiles());
    await flushAll();

    expect(typeof result.current.refetch).toBe('function');
  });

  it('refetches on visibilitychange when visible', async () => {
    mockApiRequest.mockResolvedValue({
      ok: true,
      status: 200,
      json: async () => [],
    });

    renderHook(() => useAgentFiles());
    await flushAll();

    const callsBefore = mockApiRequest.mock.calls.length;

    Object.defineProperty(document, 'visibilityState', {
      value: 'visible',
      configurable: true,
    });
    act(() => {
      document.dispatchEvent(new Event('visibilitychange'));
    });
    await flushAll();

    expect(mockApiRequest.mock.calls.length).toBeGreaterThan(callsBefore);
  });
});

it('rejects late trees, failures and statistics across conversation switches and manual refreshes', async () => {
  const pending: Array<{
    url: string;
    signal: AbortSignal;
    resolve: (value: Response) => void;
  }> = [];
  mockApiRequest.mockImplementation((url: string, opts: RequestInit) =>
    new Promise<Response>((resolve) => {
      pending.push({ url, signal: opts.signal!, resolve });
    }),
  );
  const { result, rerender, unmount } = renderHook(
    (id) => useAgentFiles(id), { initialProps: 'a' },
  );
  rerender('b');
  expect(pending[0].signal.aborted).toBe(true);
  expect(pending[1].signal.aborted).toBe(true);
  pending[2].resolve(Response.json([{ name: 'b.md', type: 'file', path: 'b.md' }]));
  await flushAll();
  const currentStats = pending[pending.length - 1];
  expect(currentStats.url).toContain('/stats?conversationId=b');
  currentStats.resolve(Response.json({ fileCount: 1, totalLines: 5, workspaceAvailable: true }));
  await flushAll();
  pending[0].resolve(Response.json([{ name: 'a.md', type: 'file', path: 'a.md' }]));
  pending[1].resolve(Response.json({ fileCount: 9, totalLines: 99 }));
  await flushAll();
  expect(result.current.tree[0].path).toBe('b.md');
  expect(result.current.stats.fileCount).toBe(1);
  expect(result.current.workspaceAvailable).toBe(true);
  act(() => {
    void result.current.refetch();
    void result.current.refetch();
  });
  const [stale, newest] = pending.slice(-2);
  expect(stale.signal.aborted).toBe(true);
  newest.resolve(Response.json([]));
  await flushAll();
  stale.resolve(new Response('', { status: 503 }));
  await flushAll();
  expect(result.current.tree).toEqual([]);
  expect(result.current.error).toBeNull();
  expect(result.current.loading).toBe(false);
  unmount();
  expect(newest.signal.aborted).toBe(true);
});
