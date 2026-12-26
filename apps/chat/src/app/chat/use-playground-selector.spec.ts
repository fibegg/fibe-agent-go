import { describe, it, expect, vi, beforeEach } from 'vitest';
import { renderHook, act, waitFor } from '@testing-library/react';
import { usePlaygroundSelector } from './use-playground-selector';

const mockApiRequest = vi.fn();
vi.mock('../api-url', () => ({
  apiRequest: (...args: unknown[]) => mockApiRequest(...args),
}));

describe('usePlaygroundSelector', () => {
  beforeEach(() => {
    mockApiRequest.mockReset();
  });

  it('initializes with empty state', () => {
    const { result } = renderHook(() => usePlaygroundSelector());
    expect(result.current.entries).toEqual([]);
    expect(result.current.loading).toBe(false);
    expect(result.current.error).toBeNull();
    expect(result.current.currentLink).toBeNull();
    expect(result.current.canGoBack).toBe(false);
    expect(result.current.breadcrumbs).toEqual([]);
  });

  it('open() fetches root entries and current link', async () => {
    const mockEntries = [
      { name: 'project', path: 'project', type: 'directory' },
    ];
    mockApiRequest
      .mockResolvedValueOnce({
        ok: true,
        json: () => Promise.resolve(mockEntries),
      })
      .mockResolvedValueOnce({
        ok: true,
        json: () => Promise.resolve({ current: 'some/link' }),
      });

    const { result } = renderHook(() => usePlaygroundSelector());

    await act(async () => {
      result.current.open();
    });

    expect(result.current.entries).toEqual(mockEntries);
    expect(result.current.currentLink).toBe('some/link');
  });

  it('refreshCurrentLink fetches the linked playground without opening the selector', async () => {
    mockApiRequest.mockResolvedValueOnce({
      ok: true,
      json: () => Promise.resolve({ current: 'alice' }),
    });

    const { result } = renderHook(() => usePlaygroundSelector());

    await act(async () => {
      await result.current.refreshCurrentLink();
    });

    expect(result.current.currentLink).toBe('alice');
    expect(result.current.entries).toEqual([]);
    expect(mockApiRequest).toHaveBeenCalledWith('/api/playgrounds/current');
  });

  it.each([new Response(null, {status: 503}), Response.json({}), Response.json({current: 1})])(
    'keeps the existing link and never auto-links on an inconclusive lookup %#', async failed => {
      const first = [{name: 'first', type: 'directory', path: 'first'}];
      mockApiRequest.mockResolvedValueOnce(Response.json({current: 'second'}))
        .mockResolvedValueOnce(Response.json(first))
        .mockResolvedValueOnce(failed)
        .mockResolvedValueOnce(Response.json(first))
        .mockResolvedValueOnce(Response.json({ok: true}));
      const { result } = renderHook(usePlaygroundSelector);
      await act(async () => { await result.current.refreshCurrentLink(); });
      await act(async () => { await result.current.open(); });
      expect(result.current.currentLink).toBe('second');
      expect(result.current.entries).toEqual(first);
      expect(mockApiRequest).toHaveBeenCalledTimes(3);
    },
  );

  it('cannot auto-link based on a lookup predating a manual selection', async () => {
    const first = [{name: 'first', type: 'directory', path: 'first'}];
    let finish!: () => void;
    mockApiRequest.mockResolvedValueOnce(Response.json(first))
      .mockImplementationOnce(() => new Promise(resolve => {
        finish = () => resolve(Response.json({current: null}));
      }))
      .mockResolvedValueOnce(Response.json({ok: true}))
      .mockResolvedValueOnce(Response.json(first))
      .mockResolvedValueOnce(Response.json({ok: true}));
    const { result } = renderHook(usePlaygroundSelector);
    let opening!: Promise<void>;
    act(() => { opening = result.current.open(); });
    await act(async () => { await result.current.linkPlayground('selected'); });
    await act(async () => { finish(); await opening; });
    expect(result.current.currentLink).toBe('selected');
    expect(mockApiRequest).toHaveBeenCalledTimes(3);
  });

  it.each(['link', 'unlink', 'smart'] as const)(
    'allows only one write across both selectors during a pending %s',
    async (operation) => {
      const { result } = renderHook(() => usePlaygroundSelector());
      let finish!: (response: Response) => void;
      const waiting = new Promise<Response>((resolve) => { finish = resolve; });
      if (operation === 'smart') {
        mockApiRequest.mockResolvedValueOnce(Response.json([
          { type: 'directory', name: 'auto', path: 'auto' },
        ]));
      }
      mockApiRequest.mockReturnValueOnce(waiting).mockResolvedValue({ ok: false });
      let write!: Promise<boolean>;
      await act(async () => {
        const selector = result.current;
        write = operation === 'link' ? selector.linkPlayground('selected') :
          operation === 'unlink' ? selector.unlinkPlayground() : selector.smartMount();
        if (operation === 'smart') {
          await waitFor(() => expect(mockApiRequest).toHaveBeenCalledTimes(2));
        }
        // Same-render calls from a second control must not race the first.
        expect(await selector.linkPlayground('late')).toBe(false);
        expect(await selector.unlinkPlayground()).toBe(false);
        expect(await selector.smartMount()).toBe(false);
        await selector.refreshCurrentLink();
      });
      expect(mockApiRequest).toHaveBeenCalledTimes(operation === 'smart' ? 2 : 1);
      expect(result.current.unlinking).toBe(operation === 'unlink');
      expect(result.current.linking).toBe(operation !== 'unlink');
      mockApiRequest.mockResolvedValueOnce(Response.json([]));
      await act(async () => {
        finish(Response.json({}));
        expect(await write).toBe(true);
      });
      expect(result.current.currentLink).toBe(
        operation === 'link' ? 'selected' : operation === 'smart' ? 'auto' : null,
      );
      expect(result.current.linking || result.current.unlinking).toBe(false);
      mockApiRequest.mockReset().mockResolvedValueOnce(Response.json({}));
      await act(async () => {
        expect(await result.current.linkPlayground('next')).toBe(true);
      });
      expect(result.current.currentLink).toBe('next');
    },
  );

  it('unlocks the selector after an unsuccessful unlink and clears the error on retry', async () => {
    const { result } = renderHook(() => usePlaygroundSelector());
    mockApiRequest.mockRejectedValueOnce(new Error('interrupted'));
    await act(async () => {
      expect(await result.current.unlinkPlayground()).toBe(false);
    });
    expect(result.current.error).toBe('interrupted');
    mockApiRequest.mockResolvedValueOnce(Response.json({}));
    await act(async () => {
      expect(await result.current.linkPlayground('next')).toBe(true);
    });
    expect(result.current.error).toBeNull();
    expect(result.current.currentLink).toBe('next');
  });

  it('browseTo navigates to a subdirectory and updates breadcrumbs', async () => {
    const rootEntries = [{ name: 'sub', path: 'sub', type: 'directory' }];
    const subEntries = [{ name: 'file.ts', path: 'sub/file.ts', type: 'file' }];

    mockApiRequest
      .mockResolvedValueOnce({
        ok: true,
        json: () => Promise.resolve(rootEntries),
      })
      .mockResolvedValueOnce({
        ok: true,
        json: () => Promise.resolve({ current: null }),
      });

    const { result } = renderHook(() => usePlaygroundSelector());

    await act(async () => {
      result.current.open();
    });

    mockApiRequest.mockResolvedValueOnce({
      ok: true,
      json: () => Promise.resolve(subEntries),
    });

    await act(async () => {
      result.current.browseTo('sub');
    });

    expect(result.current.entries).toEqual(subEntries);
    expect(result.current.breadcrumbs).toEqual(['sub']);
    expect(result.current.canGoBack).toBe(true);
  });

  it('goBack navigates to previous directory', async () => {
    const rootEntries = [{ name: 'sub', path: 'sub', type: 'directory' }];

    mockApiRequest
      .mockResolvedValueOnce({
        ok: true,
        json: () => Promise.resolve(rootEntries),
      })
      .mockResolvedValueOnce({
        ok: true,
        json: () => Promise.resolve({ current: null }),
      });

    const { result } = renderHook(() => usePlaygroundSelector());

    await act(async () => {
      result.current.open();
    });

    mockApiRequest.mockResolvedValueOnce({
      ok: true,
      json: () => Promise.resolve([]),
    });

    await act(async () => {
      result.current.browseTo('sub');
    });

    mockApiRequest.mockResolvedValueOnce({
      ok: true,
      json: () => Promise.resolve(rootEntries),
    });

    await act(async () => {
      result.current.goBack();
    });

    expect(result.current.breadcrumbs).toEqual([]);
    expect(result.current.canGoBack).toBe(false);
  });

  it('linkPlayground sends POST and updates currentLink', async () => {
    mockApiRequest.mockResolvedValueOnce({
      ok: true,
      json: () =>
        Promise.resolve({ ok: true, linkedPath: '/opt/fibe/project' }),
    });

    const { result } = renderHook(() => usePlaygroundSelector());

    let success: boolean | undefined;
    await act(async () => {
      success = await result.current.linkPlayground('project');
    });

    expect(success).toBe(true);
    expect(result.current.currentLink).toBe('project');
    expect(mockApiRequest).toHaveBeenCalledWith(
      '/api/playgrounds/link',
      expect.objectContaining({
        method: 'POST',
        body: JSON.stringify({ path: 'project' }),
      }),
    );
  });

  it('linkPlayground sets error on failure', async () => {
    mockApiRequest.mockResolvedValueOnce({ ok: false, status: 500 });

    const { result } = renderHook(() => usePlaygroundSelector());

    let success: boolean | undefined;
    await act(async () => {
      success = await result.current.linkPlayground('bad');
    });

    expect(success).toBe(false);
    expect(result.current.error).toBeTruthy();
  });

  it('unlinkPlayground sends POST and clears currentLink', async () => {
    mockApiRequest
      .mockResolvedValueOnce({
        ok: true,
        json: () => Promise.resolve({ ok: true, linkedPath: 'project' }),
      })
      .mockResolvedValueOnce({
        ok: true,
        json: () => Promise.resolve({ ok: true }),
      })
      .mockResolvedValueOnce({
        ok: true,
        json: () => Promise.resolve([]),
      });

    const { result } = renderHook(() => usePlaygroundSelector());

    await act(async () => {
      await result.current.linkPlayground('project');
    });

    expect(result.current.currentLink).toBe('project');

    let success: boolean | undefined;
    await act(async () => {
      success = await result.current.unlinkPlayground();
    });

    expect(success).toBe(true);
    expect(result.current.currentLink).toBeNull();
    expect(mockApiRequest).toHaveBeenCalledWith(
      '/api/playgrounds/unlink',
      expect.objectContaining({
        method: 'POST',
        body: JSON.stringify({ confirm: true }),
      }),
    );
  });

  it('unlinkPlayground sets error on failure', async () => {
    mockApiRequest.mockResolvedValueOnce({ ok: false, status: 500 });

    const { result } = renderHook(() => usePlaygroundSelector());

    let success: boolean | undefined;
    await act(async () => {
      success = await result.current.unlinkPlayground();
    });

    expect(success).toBe(false);
    expect(result.current.error).toBe('Failed to unlink playground');
  });

  it('sets error when browse request fails', async () => {
    mockApiRequest
      .mockResolvedValueOnce({ ok: false, status: 404 }) // fetchEntries -> browse
      .mockResolvedValueOnce({
        ok: true,
        json: () => Promise.resolve({ current: 'existing' }),
      }); // fetchCurrentLink

    const { result } = renderHook(() => usePlaygroundSelector());

    await act(async () => {
      result.current.open();
    });

    expect(result.current.error).toBe('Path not found');
  });

  it('smartMount fetches root and links the first directory', async () => {
    const rootEntries = [
      { name: 'file.ts', path: 'file.ts', type: 'file' },
      { name: 'dir', path: 'dir', type: 'directory' },
    ];

    mockApiRequest
      .mockResolvedValueOnce({
        ok: true,
        json: () => Promise.resolve(rootEntries),
      }) // browse
      .mockResolvedValueOnce({
        ok: true,
        json: () => Promise.resolve({ ok: true }),
      }) // link
      .mockResolvedValueOnce({
        ok: true,
        json: () => Promise.resolve(rootEntries),
      }); // fetchEntries

    const { result } = renderHook(() => usePlaygroundSelector());

    let success: boolean | undefined;
    await act(async () => {
      success = await result.current.smartMount();
    });

    expect(success).toBe(true);
    expect(result.current.currentLink).toBe('dir');
    expect(mockApiRequest).toHaveBeenCalledWith(
      '/api/playgrounds/link',
      expect.objectContaining({
        method: 'POST',
        body: JSON.stringify({ path: 'dir' }),
      }),
    );
  });

  it('smartMount returns false if no directories found', async () => {
    const rootEntries = [{ name: 'file.ts', path: 'file.ts', type: 'file' }];

    mockApiRequest.mockResolvedValueOnce({
      ok: true,
      json: () => Promise.resolve(rootEntries),
    });

    const { result } = renderHook(() => usePlaygroundSelector());

    let success: boolean | undefined;
    await act(async () => {
      success = await result.current.smartMount();
    });

    expect(success).toBe(false);
    expect(result.current.error).toBe('No available playgrounds found');
  });

  it('open() calls smartMount if currentLink is null on first open', async () => {
    const rootEntries = [{ name: 'dir', path: 'dir', type: 'directory' }];

    mockApiRequest
      .mockResolvedValueOnce({ ok: true, json: () => Promise.resolve([]) }) // open -> fetchEntries
      .mockResolvedValueOnce({
        ok: true,
        json: () => Promise.resolve({ current: null }),
      }) // fetchCurrentLink
      .mockResolvedValueOnce({
        ok: true,
        json: () => Promise.resolve(rootEntries),
      }) // smartMount -> browse
      .mockResolvedValueOnce({
        ok: true,
        json: () => Promise.resolve({ ok: true }),
      }) // smartMount -> link
      .mockResolvedValueOnce({
        ok: true,
        json: () => Promise.resolve(rootEntries),
      }); // smartMount -> fetchEntries

    const { result } = renderHook(() => usePlaygroundSelector());

    await act(async () => {
      await result.current.open();
    });

    expect(result.current.currentLink).toBe('dir');
  });

  it('open() does not smartMount after a manual unlink', async () => {
    mockApiRequest
      .mockResolvedValueOnce({
        ok: true,
        json: () => Promise.resolve({ ok: true, linkedPath: 'project' }),
      })
      .mockResolvedValueOnce({
        ok: true,
        json: () => Promise.resolve({ ok: true }),
      })
      .mockResolvedValueOnce({
        ok: true,
        json: () => Promise.resolve([]),
      });

    const { result } = renderHook(() => usePlaygroundSelector());

    await act(async () => {
      await result.current.linkPlayground('project');
      await result.current.unlinkPlayground();
    });

    mockApiRequest.mockClear();
    mockApiRequest
      .mockResolvedValueOnce({
        ok: true,
        json: () =>
          Promise.resolve([{ name: 'dir', path: 'dir', type: 'directory' }]),
      })
      .mockResolvedValueOnce({
        ok: true,
        json: () => Promise.resolve({ current: null }),
      });

    await act(async () => {
      await result.current.open();
    });

    expect(result.current.currentLink).toBeNull();
    expect(mockApiRequest).not.toHaveBeenCalledWith(
      '/api/playgrounds/link',
      expect.anything(),
    );
  });

  it('goToRoot resets path history and fetches root', async () => {
    const rootEntries = [{ name: 'a', path: 'a', type: 'directory' }];

    mockApiRequest
      .mockResolvedValueOnce({
        ok: true,
        json: () => Promise.resolve(rootEntries),
      })
      .mockResolvedValueOnce({
        ok: true,
        json: () => Promise.resolve({ current: null }),
      });

    const { result } = renderHook(() => usePlaygroundSelector());

    await act(async () => {
      result.current.open();
    });

    mockApiRequest.mockResolvedValueOnce({
      ok: true,
      json: () => Promise.resolve([]),
    });

    await act(async () => {
      result.current.browseTo('a');
    });

    mockApiRequest.mockResolvedValueOnce({
      ok: true,
      json: () => Promise.resolve(rootEntries),
    });

    await act(async () => {
      result.current.goToRoot();
    });

    expect(result.current.breadcrumbs).toEqual([]);
    expect(result.current.canGoBack).toBe(false);
  });

  it('browseTo with a symlink entry updates breadcrumbs like a directory', async () => {
    const rootEntries = [
      { name: 'playzones', path: 'playzones', type: 'directory' },
    ];
    const symlinkEntries = [
      {
        name: 'example-backend',
        path: 'playzones/example-backend',
        type: 'symlink',
      },
    ];

    mockApiRequest
      .mockResolvedValueOnce({
        ok: true,
        json: () => Promise.resolve(rootEntries),
      })
      .mockResolvedValueOnce({
        ok: true,
        json: () => Promise.resolve({ current: null }),
      });

    const { result } = renderHook(() => usePlaygroundSelector());

    await act(async () => {
      result.current.open();
    });

    mockApiRequest.mockResolvedValueOnce({
      ok: true,
      json: () => Promise.resolve(symlinkEntries),
    });

    await act(async () => {
      result.current.browseTo('playzones');
    });

    expect(result.current.entries).toEqual(symlinkEntries);
    expect(result.current.breadcrumbs).toEqual(['playzones']);
    expect(result.current.canGoBack).toBe(true);
  });
});
