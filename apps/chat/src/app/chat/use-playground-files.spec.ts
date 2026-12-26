import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { renderHook, act, waitFor } from '@testing-library/react';
import { usePlaygroundFiles } from './use-playground-files';

vi.mock('../api-url', () => ({
  apiRequest: vi.fn((path: string, options?: RequestInit) => fetch(path, options)),
}));

describe('usePlaygroundFiles', () => {
  beforeEach(() => {
    vi.stubGlobal('fetch', vi.fn());
  });

  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it('returns entries, tree, loading, error, and refetch', () => {
    (fetch as ReturnType<typeof vi.fn>).mockImplementation(
      () => new Promise<Response>(() => undefined)
    );
    const { result } = renderHook(() => usePlaygroundFiles());
    expect(Array.isArray(result.current.entries)).toBe(true);
    expect(Array.isArray(result.current.tree)).toBe(true);
    expect(typeof result.current.loading).toBe('boolean');
    expect(result.current.error).toBeNull();
    expect(typeof result.current.refetch).toBe('function');
  });

  it('fetches on mount and sets entries when API returns data', async () => {
    (fetch as ReturnType<typeof vi.fn>).mockImplementation((url: string) => {
      if (url.includes('stats')) {
        return Promise.resolve({ ok: true, status: 200, json: async () => ({ fileCount: 2, totalLines: 10 }) });
      }
      return Promise.resolve({
        ok: true,
        status: 200,
        json: async () => [
          { name: 'a', path: 'a', type: 'file' },
          { name: 'b', path: 'b', type: 'directory', children: [] },
        ],
      });
    });
    const { result } = renderHook(() => usePlaygroundFiles());
    await waitFor(() => {
      expect(result.current.loading).toBe(false);
    });
    expect(result.current.entries).toHaveLength(2);
    expect(result.current.error).toBeNull();
  });

  it('does not clear existing entries when fetch fails on subsequent refetch', async () => {
    let callCount = 0;
    (fetch as ReturnType<typeof vi.fn>).mockImplementation((url: string) => {
      if (url.includes('stats')) {
        return Promise.resolve({ ok: true, status: 200, json: async () => ({ fileCount: 1, totalLines: 5 }) });
      }
      callCount++;
      if (callCount === 1) {
        return Promise.resolve({
          ok: true,
          status: 200,
          json: async () => [{ name: 'a', path: 'a', type: 'file' }],
        });
      }
      return Promise.reject(new Error('Network error'));
    });
    const { result } = renderHook(() => usePlaygroundFiles());
    await waitFor(() => {
      expect(result.current.loading).toBe(false);
    });
    expect(result.current.entries).toHaveLength(1);
    
    await act(async () => {
      await result.current.refetch();
    });
    
    expect(result.current.error).toBe('Network error');
    expect(result.current.entries).toHaveLength(1);
  });

  it('sets error when initial fetch fails', async () => {
    (fetch as ReturnType<typeof vi.fn>).mockRejectedValueOnce(new Error('Network error'));
    const { result } = renderHook(() => usePlaygroundFiles());
    await waitFor(() => {
      expect(result.current.loading).toBe(false);
    });
    expect(result.current.entries).toHaveLength(0);
    expect(result.current.error).toBe('Network error');
  });

  it('refetch updates entries when called', async () => {
    let callCount = 0;
    (fetch as ReturnType<typeof vi.fn>).mockImplementation((url: string) => {
      if (url.includes('stats')) {
        return Promise.resolve({ ok: true, status: 200, json: async () => ({ fileCount: 0, totalLines: 0 }) });
      }
      callCount++;
      if (callCount === 1) {
        return Promise.resolve({ ok: true, status: 200, json: async () => [] });
      }
      return Promise.resolve({
        ok: true,
        status: 200,
        json: async () => [{ name: 'new', path: 'new', type: 'file' }],
      });
    });
    const { result } = renderHook(() => usePlaygroundFiles());
    await waitFor(() => {
      expect(result.current.loading).toBe(false);
    });
    expect(result.current.entries).toHaveLength(0);
    await act(async () => {
      await result.current.refetch();
    });
    expect(result.current.entries).toHaveLength(1);
    expect(result.current.entries[0].name).toBe('new');
  });

  it('refetches when document becomes visible', async () => {
    (fetch as ReturnType<typeof vi.fn>).mockImplementation((url: string) => {
      if (url.includes('stats')) {
        return Promise.resolve({ ok: true, status: 200, json: async () => ({ fileCount: 0, totalLines: 0 }) });
      }
      return Promise.resolve({ ok: true, status: 200, json: async () => [] });
    });
    const { result } = renderHook(() => usePlaygroundFiles());
    await waitFor(() => {
      expect(result.current.loading).toBe(false);
    });
    const callCountAfterMount = (fetch as ReturnType<typeof vi.fn>).mock.calls.length;
    act(() => {
      Object.defineProperty(document, 'visibilityState', {
        value: 'visible',
        writable: true,
        configurable: true,
      });
      document.dispatchEvent(new Event('visibilitychange'));
    });
    await waitFor(() => {
      expect((fetch as ReturnType<typeof vi.fn>).mock.calls.length).toBeGreaterThan(callCountAfterMount);
    });
  });
  it('discards an old tree after a newer refresh, even during JSON decoding', async () => {
    let finish!: (data: unknown) => void;
    const slowBody = new Promise((resolve) => { finish = resolve; });
    const decode = vi.fn(() => slowBody);
    let count = 0;
    vi.mocked(fetch).mockImplementation(async (url) => {
      if (String(url).includes('stats')) return Response.json({ fileCount: 1 });
      if (++count === 1) return { ok: true, json: decode } as unknown as Response;
      return Response.json([{ path: 'current', name: 'current', type: 'file' }]);
    });
    const { result } = renderHook(usePlaygroundFiles);
    await waitFor(() => expect(decode).toHaveBeenCalled());
    await act(async () => { await result.current.refetch(); });
    await act(async () => {
      finish([{ path: 'old', name: 'old', type: 'file' }]);
    });
    expect(result.current.entries.map((entry) => entry.path)).toEqual(['current']);
    expect(result.current.loading).toBe(false);
    expect(result.current.error).toBeNull();
  });

  it.each([200, 401])('clears counts on unlink and ignores late stats (%i)', async (status) => {
    let finish!: (response: Response) => void;
    const late = new Promise<Response>((resolve) => { finish = resolve; });
    let mode: 'initial' | 'late' | 'empty' = 'initial';
    vi.mocked(fetch).mockImplementation(async (url) => {
      if (String(url).includes('stats')) {
        return mode === 'initial'
          ? Response.json({ fileCount: 3, totalLines: 5, hasGitRepo: true })
          : late;
      }
      return mode === 'empty'
        ? Response.json([], { status })
        : Response.json([{ path: 'ok', name: 'ok', type: 'file' }]);
    });
    const { result } = renderHook(usePlaygroundFiles);
    await waitFor(() => expect(result.current.stats.fileCount).toBe(3));
    mode = 'late';
    await act(async () => { await result.current.refetch(); });
    mode = 'empty';
    await act(async () => { await result.current.refetch(); });
    await act(async () => { finish(Response.json({ fileCount: 22, totalLines: 109 })); });
    expect(result.current.entries).toEqual([]);
    expect(result.current.stats).toEqual({ fileCount: 0, totalLines: 0, hasGitRepo: false });
    expect(result.current.loading).toBe(false);
  });
});
