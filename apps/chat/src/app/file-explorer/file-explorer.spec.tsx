import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import {
  act,
  render,
  screen,
  fireEvent,
  waitFor,
} from '@testing-library/react';
import { FileExplorer, type PlaygroundEntry } from './file-explorer';
import { FileViewerPanel } from './file-viewer-panel';

vi.mock('../api-url', () => ({
  getAuthTokenForRequest: vi.fn(() => ''),
  apiRequest: (path: string, options?: RequestInit) => {
    if (path.includes('/urls')) {
      return Promise.resolve({
        ok: true,
        status: 200,
        json: async () => ({ urls: [] }),
      });
    }
    return fetch(path, options);
  },
}));

vi.mock('@tanstack/react-virtual', () => ({
  useVirtualizer: (options: { count: number }) => ({
    getVirtualItems: () =>
      Array.from({ length: options.count }).map((_, i) => ({
        index: i,
        size: 28,
        start: i * 28,
      })),
    getTotalSize: () => options.count * 28,
  }),
}));

describe('FileExplorer', () => {
  beforeEach(() => {
    vi.stubGlobal('fetch', vi.fn());
    if (typeof Range !== 'undefined') {
      Range.prototype.getClientRects = () => [] as unknown as DOMRectList;
      Range.prototype.getBoundingClientRect = () =>
        ({
          width: 0,
          height: 0,
          top: 0,
          left: 0,
          right: 0,
          bottom: 0,
          x: 0,
          y: 0,
          toJSON: () => undefined,
        }) as DOMRect;
    }
  });

  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it('shows empty playground message when tree is loaded with no files', async () => {
    (fetch as ReturnType<typeof vi.fn>).mockResolvedValueOnce({
      ok: true,
      status: 200,
      json: async () => [] as PlaygroundEntry[],
    });
    render(<FileExplorer />);
    await waitFor(() => {
      expect(screen.queryByText('Loading…')).toBeNull();
    });
    expect(screen.getByText('Playground has no files.')).toBeTruthy();
  });

  it('shows loading state initially', () => {
    (fetch as ReturnType<typeof vi.fn>).mockImplementation(
      () => new Promise<Response>(() => undefined),
    );
    render(<FileExplorer />);
    expect(screen.getByText('Loading…')).toBeTruthy();
  });

  it('shows provider label in the explorer header without duplicating the model name', () => {
    render(
      <FileExplorer
        tree={[]}
        agentTree={[]}
        agentProviderLabel="Claude"
        currentModel="haiku"
      />,
    );
    expect(screen.getByText('Claude')).toBeTruthy();
    expect(screen.queryByText('haiku')).toBeNull();
  });

  it('renders the playground selector in the explorer header', () => {
    render(
      <FileExplorer
        tree={[]}
        agentTree={[]}
        playgroundSelector={<button type="button">Link Playground</button>}
      />,
    );
    expect(
      screen.getByRole('button', { name: /link playground/i }),
    ).toBeTruthy();
  });

  it('shows empty playground message when API returns empty array', async () => {
    (fetch as ReturnType<typeof vi.fn>).mockResolvedValueOnce({
      ok: true,
      status: 200,
      json: async () => [] as PlaygroundEntry[],
    });
    render(<FileExplorer />);
    await waitFor(() => {
      expect(screen.queryByText('Loading…')).toBeNull();
    });
    expect(screen.getByText('Playground has no files.')).toBeTruthy();
  });

  it('does not render expand/collapse button when tree is empty', async () => {
    (fetch as ReturnType<typeof vi.fn>).mockResolvedValueOnce({
      ok: true,
      status: 200,
      json: async () => [] as PlaygroundEntry[],
    });
    render(<FileExplorer collapsed onToggleCollapse={vi.fn()} />);
    await waitFor(() => {
      expect(screen.queryByText('Loading…')).toBeNull();
    });
    expect(
      screen.queryByRole('button', { name: 'Expand file explorer' }),
    ).toBeNull();
  });

  it('shows error when fetch fails', async () => {
    (fetch as ReturnType<typeof vi.fn>).mockRejectedValueOnce(
      new Error('Network error'),
    );
    render(<FileExplorer />);
    await waitFor(() => {
      expect(screen.getByText('Network error')).toBeTruthy();
    });
  });

  it('shows error when response is not ok', async () => {
    (fetch as ReturnType<typeof vi.fn>).mockResolvedValueOnce({
      ok: false,
      status: 500,
    });
    render(<FileExplorer />);
    await waitFor(() => {
      expect(screen.getByText('Failed to load playgrounds')).toBeTruthy();
    });
  });

  it('shows tree with single top-level directory when tree has one dir', async () => {
    const tree: PlaygroundEntry[] = [
      {
        name: 'zcss',
        path: 'zcss',
        type: 'directory',
        children: [{ name: 'build.zig', path: 'zcss/build.zig', type: 'file' }],
      },
    ];
    (fetch as ReturnType<typeof vi.fn>).mockResolvedValueOnce({
      ok: true,
      status: 200,
      json: async () => tree,
    });
    render(<FileExplorer />);
    await waitFor(() => {
      expect(screen.getByText('zcss')).toBeTruthy();
    });
    expect(screen.getByText('build.zig')).toBeTruthy();
  });

  it('shows file tree when refetching and tree already has files', async () => {
    const tree: PlaygroundEntry[] = [
      { name: 'src', path: 'src', type: 'directory', children: [] },
    ];
    (fetch as ReturnType<typeof vi.fn>)
      .mockResolvedValueOnce({
        ok: true,
        status: 200,
        json: async () => tree,
      })
      .mockImplementation(() => new Promise(() => undefined));
    const { rerender } = render(<FileExplorer refreshTrigger={0} />);
    await waitFor(() => {
      expect(screen.getByText('src')).toBeTruthy();
    });
    rerender(<FileExplorer refreshTrigger={1} />);
    await act(() => Promise.resolve());
    expect(screen.getByText('src')).toBeTruthy();
    expect(screen.queryByText('Loading…')).toBeNull();
  });

  it('keeps the explorer header compact without version clutter', async () => {
    (fetch as ReturnType<typeof vi.fn>).mockResolvedValueOnce({
      ok: true,
      status: 200,
      json: async () => [] as PlaygroundEntry[],
    });
    render(<FileExplorer />);
    await waitFor(() => {
      expect(screen.queryByText('Loading…')).toBeNull();
    });
    expect(screen.getByRole('button', { name: 'Search files' })).toBeTruthy();
    expect(screen.queryByPlaceholderText('Search all files...')).toBeNull();
  });

  it('renders file and directory entries from API', async () => {
    const tree: PlaygroundEntry[] = [
      { name: 'readme.md', path: 'readme.md', type: 'file' },
      {
        name: 'src',
        path: 'src',
        type: 'directory',
        children: [{ name: 'index.ts', path: 'src/index.ts', type: 'file' }],
      },
    ];
    (fetch as ReturnType<typeof vi.fn>).mockResolvedValueOnce({
      ok: true,
      status: 200,
      json: async () => tree,
    });
    render(<FileExplorer />);
    await waitFor(() => {
      expect(screen.getByText('readme.md')).toBeTruthy();
    });
    expect(screen.getByText('src')).toBeTruthy();
  });

  it('tags selected files with agent source when only the agent tree is visible', () => {
    const onFileSelect = vi.fn();
    const agentTree: PlaygroundEntry[] = [
      { name: 'CLAUDE.md', path: 'CLAUDE.md', type: 'file' },
    ];

    render(
      <FileExplorer
        tree={[]}
        agentTree={agentTree}
        onFileSelect={onFileSelect}
      />,
    );

    fireEvent.click(screen.getByText('CLAUDE.md'));

    expect(onFileSelect).toHaveBeenCalledWith(
      expect.objectContaining({
        path: 'CLAUDE.md',
        source: 'agent',
      }),
    );
  });

  describe('workspace changes while a removal is animating', () => {
    const file = (name: string): PlaygroundEntry => ({
      name,
      path: name,
      type: 'file',
      mtime: 10,
    });
    const readme = file('readme.txt');
    const old = file('old.txt');
    const added = file('new.txt');

    beforeEach(() => {
      vi.useFakeTimers();
    });

    afterEach(() => {
      vi.useRealTimers();
    });

    it('expires the removed Agent row on its original deadline across equal refreshes', async () => {
      const view = (agentTree: PlaygroundEntry[]) => (
        <FileExplorer tree={[readme]} activeTab="agent" agentTree={agentTree} />
      );
      const { rerender } = render(view([readme, old]));
      rerender(view([readme]));
      act(() => {
        vi.advanceTimersByTime(300);
      });
      rerender(view([{ ...readme }]));
      act(() => {
        vi.advanceTimersByTime(299);
      });
      expect(screen.getByText('old.txt')).toBeTruthy();
      rerender(view([{ ...readme }]));
      act(() => {
        vi.advanceTimersByTime(1);
      });
      await act(() => Promise.resolve());
      expect(screen.queryByText('old.txt')).toBeNull();
      expect(screen.getByText('readme.txt')).toBeTruthy();
    });

    it('switches tabs without displaying or selecting files from the departing workspace', async () => {
      const onFileSelect = vi.fn();
      const view = (activeTab: 'playground' | 'agent') => (
        <FileExplorer
          tree={[readme, old]}
          agentTree={[readme, added]}
          activeTab={activeTab}
          onFileSelect={onFileSelect}
        />
      );
      const { rerender } = render(view('playground'));
      expect(screen.getByText('old.txt')).toBeTruthy();
      rerender(view('agent'));
      await act(() => Promise.resolve());
      expect(screen.queryByText('old.txt')).toBeNull();
      rerender(view('agent'));
      act(() => {
        vi.advanceTimersByTime(600);
      });
      expect(screen.queryByText('old.txt')).toBeNull();
      fireEvent.click(screen.getByText('readme.txt'));
      expect(onFileSelect).toHaveBeenLastCalledWith({
        ...readme,
        source: 'agent',
      });
      rerender(view('playground'));
      await act(() => Promise.resolve());
      expect(screen.queryByText('new.txt')).toBeNull();
      fireEvent.click(screen.getByText('readme.txt'));
      expect(onFileSelect).toHaveBeenLastCalledWith({
        ...readme,
        source: 'playground',
      });
    });

    it('never merges a pending removal into global search or another tab', async () => {
      const view = (
        tree: PlaygroundEntry[],
        activeTab: 'playground' | 'agent',
      ) => (
        <FileExplorer tree={tree} agentTree={[added]} activeTab={activeTab} />
      );
      const { rerender } = render(view([readme, old], 'playground'));
      rerender(view([readme], 'playground'));
      await act(() => Promise.resolve());
      expect(screen.getByText('old.txt')).toBeTruthy();
      fireEvent.click(screen.getByRole('button', { name: 'Search files' }));
      const query = screen.getByPlaceholderText('Search all files...');
      fireEvent.change(query, { target: { value: 'txt' } });
      expect(screen.queryByText('old.txt')).toBeNull();
      expect(screen.getByText('new.txt')).toBeTruthy();
      fireEvent.change(query, { target: { value: '' } });
      expect(screen.getByText('old.txt')).toBeTruthy();
      rerender(view([readme], 'agent'));
      expect(screen.queryByText('old.txt')).toBeNull();
      expect(screen.queryByText('readme.txt')).toBeNull();
      rerender(view([readme], 'playground'));
      await act(() => Promise.resolve());
      expect(screen.queryByText('old.txt')).toBeNull();
    });
  });

  it('marks a shared search path only in the selected workspace, even off the active tab', async () => {
    const readme: PlaygroundEntry = {
      name: 'readme.txt',
      path: 'readme.txt',
      type: 'file',
    };
    const onFileSelect = vi.fn();
    const view = (selectedSource?: 'agent' | 'playground') => (
      <FileExplorer
        tree={[readme]}
        agentTree={[readme]}
        activeTab="playground"
        selectedPath={readme.path}
        selectedSource={selectedSource}
        dirtyPaths={new Set([readme.path])}
        onFileSelect={onFileSelect}
      />
    );
    const { rerender } = render(view());
    fireEvent.click(screen.getByRole('button', { name: 'Search files' }));
    fireEvent.change(screen.getByPlaceholderText('Search all files...'), {
      target: { value: 'readme' },
    });
    await act(() => Promise.resolve());
    const rows = () => screen.getAllByRole('button', { name: 'readme.txt' });
    const checkMarker = (index: number) => {
      const hits = rows();
      expect(hits).toHaveLength(2);
      expect(hits[index].className).toContain('bg-primary/10');
      expect(hits[1 - index].className).not.toContain('bg-primary/10');
      expect(screen.getByTitle('Unsaved changes').closest('button')).toBe(
        hits[index],
      );
    };
    checkMarker(0);
    fireEvent.click(rows()[1]);
    expect(onFileSelect).toHaveBeenLastCalledWith({
      ...readme,
      source: 'agent',
    });
    rerender(view('agent'));
    await act(() => Promise.resolve());
    checkMarker(1);
    fireEvent.click(rows()[0]);
    expect(onFileSelect).toHaveBeenLastCalledWith({
      ...readme,
      source: 'playground',
    });
  });

  it('searches across playground and agent files and preserves the selected source', async () => {
    const onFileSelect = vi.fn();
    const tree: PlaygroundEntry[] = [
      { name: 'app.ts', path: 'src/app.ts', type: 'file' },
    ];
    const agentTree: PlaygroundEntry[] = [
      { name: 'CLAUDE.md', path: 'CLAUDE.md', type: 'file' },
    ];

    render(
      <FileExplorer
        tree={tree}
        agentTree={agentTree}
        agentWorkspaceAvailable
        onFileSelect={onFileSelect}
      />,
    );

    expect(screen.queryByPlaceholderText('Search all files...')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Search files' }));
    fireEvent.change(screen.getByPlaceholderText('Search all files...'), {
      target: { value: 'claude' },
    });

    await waitFor(() =>
      expect(
        screen.getByText('Searching playground and AI workspace'),
      ).toBeTruthy(),
    );
    fireEvent.click(screen.getByText('CLAUDE.md'));

    expect(onFileSelect).toHaveBeenCalledWith(
      expect.objectContaining({
        path: 'CLAUDE.md',
        source: 'agent',
      }),
    );
  });

  it('keeps the tree list tight under the workspace tabs', () => {
    const tree: PlaygroundEntry[] = [
      { name: 'app.ts', path: 'src/app.ts', type: 'file' },
    ];
    const agentTree: PlaygroundEntry[] = [
      { name: 'CLAUDE.md', path: 'CLAUDE.md', type: 'file' },
    ];

    render(
      <FileExplorer
        tree={tree}
        agentTree={agentTree}
        agentWorkspaceAvailable
        activeTab="playground"
        onTabChange={vi.fn()}
      />,
    );

    const list = screen.getByTestId('file-explorer-tree-list');
    expect(list.className).toContain('pt-0');
    expect(list.className).not.toContain('p-2');
  });

  it('quick-opens files across playground and agent workspaces with Cmd+P', async () => {
    const onFileSelect = vi.fn();
    const tree: PlaygroundEntry[] = [
      { name: 'app.ts', path: 'src/app.ts', type: 'file' },
    ];
    const agentTree: PlaygroundEntry[] = [
      { name: 'CLAUDE.md', path: 'CLAUDE.md', type: 'file' },
    ];

    render(
      <FileExplorer
        tree={tree}
        agentTree={agentTree}
        agentWorkspaceAvailable
        onFileSelect={onFileSelect}
      />,
    );

    fireEvent.keyDown(window, { key: 'p', metaKey: true });
    expect(
      screen.getByRole('dialog', { name: 'Quick open file' }),
    ).toBeTruthy();

    fireEvent.change(
      screen.getByPlaceholderText('Search files by name or path...'),
      {
        target: { value: 'claude' },
      },
    );
    fireEvent.click(screen.getByRole('button', { name: /CLAUDE\.md/i }));

    expect(onFileSelect).toHaveBeenCalledWith(
      expect.objectContaining({
        path: 'CLAUDE.md',
        source: 'agent',
      }),
    );
  });

  it('selects the highlighted quick-open result with Enter', () => {
    const onFileSelect = vi.fn();
    const tree: PlaygroundEntry[] = [
      { name: 'app.ts', path: 'src/app.ts', type: 'file' },
      {
        name: 'settings.ts',
        path: 'src/settings.ts',
        type: 'file',
        gitStatus: 'modified',
      },
    ];

    render(
      <FileExplorer tree={tree} agentTree={[]} onFileSelect={onFileSelect} />,
    );

    fireEvent.click(screen.getByRole('button', { name: 'Quick open file' }));
    const input = screen.getByPlaceholderText(
      'Search files by name or path...',
    );
    fireEvent.change(input, { target: { value: 'settings' } });
    fireEvent.keyDown(input, { key: 'Enter' });

    expect(onFileSelect).toHaveBeenCalledWith(
      expect.objectContaining({
        path: 'src/settings.ts',
        source: 'playground',
      }),
    );
  });

  it('closes quick open from the backdrop without selecting a file underneath', () => {
    const onFileSelect = vi.fn();
    const tree: PlaygroundEntry[] = [
      { name: 'index.html', path: 'index.html', type: 'file' },
    ];

    render(
      <FileExplorer tree={tree} agentTree={[]} onFileSelect={onFileSelect} />,
    );

    fireEvent.click(screen.getByRole('button', { name: 'Quick open file' }));
    const dialog = screen.getByRole('dialog', { name: 'Quick open file' });
    fireEvent.click(dialog);

    expect(
      screen.queryByRole('dialog', { name: 'Quick open file' }),
    ).toBeNull();
    expect(onFileSelect).not.toHaveBeenCalled();
  });

  it('shows the agent workspace empty state when the workspace exists without visible files', () => {
    render(<FileExplorer tree={[]} agentTree={[]} agentWorkspaceAvailable />);

    expect(screen.getByText('AI workspace is empty.')).toBeTruthy();
  });

  it('expands and collapses directory when folder is clicked', async () => {
    const tree: PlaygroundEntry[] = [
      {
        name: 'lib',
        path: 'lib',
        type: 'directory',
        children: [{ name: 'util.ts', path: 'lib/util.ts', type: 'file' }],
      },
    ];
    (fetch as ReturnType<typeof vi.fn>).mockResolvedValueOnce({
      ok: true,
      status: 200,
      json: async () => tree,
    });
    render(<FileExplorer />);
    await waitFor(() => {
      expect(screen.getByText('lib')).toBeTruthy();
    });
    await waitFor(() => {
      expect(screen.getByText('util.ts')).toBeTruthy();
    });
    fireEvent.click(screen.getByText('lib'));
    await waitFor(() => {
      expect(screen.queryByText('util.ts')).toBeNull();
    });
    fireEvent.click(screen.getByText('lib'));
    await waitFor(() => {
      expect(screen.getByText('util.ts')).toBeTruthy();
    });
  });

  it('opens file viewer dialog when file is clicked', async () => {
    const tree: PlaygroundEntry[] = [
      { name: 'readme.md', path: 'readme.md', type: 'file' },
    ];
    (fetch as ReturnType<typeof vi.fn>)
      .mockResolvedValueOnce({
        ok: true,
        status: 200,
        json: async () => tree,
      })
      .mockResolvedValueOnce({
        ok: true,
        status: 200,
        json: async () => ({ content: '# Hello' }),
      });
    render(<FileExplorer />);
    await waitFor(() => {
      expect(screen.getByText('readme.md')).toBeTruthy();
    });
    expect(screen.queryByRole('heading', { name: 'readme.md' })).toBeNull();
    fireEvent.click(screen.getByText('readme.md'));
    await waitFor(() => {
      expect(screen.getByRole('heading', { name: 'readme.md' })).toBeTruthy();
    });
    expect(screen.getAllByText('readme.md').length).toBeGreaterThanOrEqual(1);
  });

  it('calls onSettingsClick when Settings button is clicked', async () => {
    (fetch as ReturnType<typeof vi.fn>).mockResolvedValueOnce({
      ok: true,
      status: 200,
      json: async () => [] as PlaygroundEntry[],
    });
    const onSettingsClick = vi.fn();
    render(<FileExplorer onSettingsClick={onSettingsClick} />);
    await waitFor(() => {
      expect(screen.queryByText('Loading…')).toBeNull();
    });
    fireEvent.click(screen.getByRole('button', { name: 'Settings' }));
    expect(onSettingsClick).toHaveBeenCalledTimes(1);
  });

  it('does not throw when Settings is clicked without onSettingsClick', async () => {
    (fetch as ReturnType<typeof vi.fn>).mockResolvedValueOnce({
      ok: true,
      status: 200,
      json: async () => [] as PlaygroundEntry[],
    });
    render(<FileExplorer />);
    await waitFor(() => {
      expect(screen.queryByText('Loading…')).toBeNull();
    });
    expect(() =>
      fireEvent.click(screen.getByRole('button', { name: 'Settings' })),
    ).not.toThrow();
  });

  it('renders Close button when onClose is provided and calls it when clicked', async () => {
    (fetch as ReturnType<typeof vi.fn>).mockResolvedValueOnce({
      ok: true,
      status: 200,
      json: async () => [] as PlaygroundEntry[],
    });
    const onClose = vi.fn();
    render(<FileExplorer onClose={onClose} />);
    await waitFor(() => {
      expect(screen.queryByText('Loading…')).toBeNull();
    });
    expect(screen.getByRole('button', { name: 'Close' })).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Close' }));
    expect(onClose).toHaveBeenCalledTimes(1);
  });

  it('does not render Close button when onClose is not provided', async () => {
    (fetch as ReturnType<typeof vi.fn>).mockResolvedValueOnce({
      ok: true,
      status: 200,
      json: async () => [] as PlaygroundEntry[],
    });
    render(<FileExplorer />);
    await waitFor(() => {
      expect(screen.queryByText('Loading…')).toBeNull();
    });
    expect(screen.queryByRole('button', { name: 'Close' })).toBeNull();
  });

  it('renders collapsed rail when collapsed is true', () => {
    (fetch as ReturnType<typeof vi.fn>).mockImplementation(
      () => new Promise<Response>(() => undefined),
    );
    render(<FileExplorer collapsed />);
    expect(screen.queryByPlaceholderText('Search all files...')).toBeNull();
    expect(screen.queryByText(/Expand Level/)).toBeNull();
    expect(screen.getByRole('button', { name: 'Settings' })).toBeTruthy();
  });

  it('renders full explorer when collapsed is false with on-demand search', async () => {
    (fetch as ReturnType<typeof vi.fn>).mockResolvedValueOnce({
      ok: true,
      status: 200,
      json: async () => [] as PlaygroundEntry[],
    });
    render(<FileExplorer collapsed={false} />);
    expect(screen.queryByPlaceholderText('Search all files...')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Search files' }));
    expect(screen.getByPlaceholderText('Search all files...')).toBeTruthy();
    await waitFor(() => {
      expect(screen.queryByText('Loading…')).toBeNull();
    });
  });

  it('can defer its right divider to a parent panel', () => {
    const { container } = render(
      <FileExplorer tree={[]} agentTree={[]} showRightBorder={false} />,
    );
    expect(container.firstElementChild?.className).not.toContain('border-r');
  });

  it('shows Settings in collapsed rail and calls onSettingsClick when clicked', async () => {
    (fetch as ReturnType<typeof vi.fn>).mockResolvedValueOnce({
      ok: true,
      status: 200,
      json: async () => [] as PlaygroundEntry[],
    });
    const onSettingsClick = vi.fn();
    render(<FileExplorer collapsed onSettingsClick={onSettingsClick} />);
    await waitFor(() => {
      expect(screen.getByRole('button', { name: 'Settings' })).toBeTruthy();
    });
    fireEvent.click(screen.getByRole('button', { name: 'Settings' }));
    expect(onSettingsClick).toHaveBeenCalledTimes(1);
  });

  it('shows file content in viewer after file is loaded', async () => {
    const tree: PlaygroundEntry[] = [
      { name: 'app.js', path: 'app.js', type: 'file' },
    ];
    (fetch as ReturnType<typeof vi.fn>)
      .mockResolvedValueOnce({
        ok: true,
        status: 200,
        json: async () => tree,
      })
      .mockResolvedValueOnce({
        ok: true,
        status: 200,
        json: async () => ({ content: 'const x = 1;' }),
      });
    render(<FileExplorer />);
    await waitFor(() => {
      expect(screen.getByText('app.js')).toBeTruthy();
    });
    fireEvent.click(screen.getByText('app.js'));
    await waitFor(() => {
      expect(screen.getByRole('heading', { name: 'app.js' })).toBeTruthy();
    });
    await waitFor(() => {
      expect(screen.getByText(/const x = 1;/)).toBeTruthy();
    });
  });

  it('shows language label for known file extension in file viewer', async () => {
    const tree: PlaygroundEntry[] = [
      { name: 'readme.md', path: 'readme.md', type: 'file' },
    ];
    (fetch as ReturnType<typeof vi.fn>)
      .mockResolvedValueOnce({
        ok: true,
        status: 200,
        json: async () => tree,
      })
      .mockResolvedValueOnce({
        ok: true,
        status: 200,
        json: async () => ({ content: '# Hi' }),
      });
    render(<FileExplorer />);
    await waitFor(() => {
      expect(screen.getByText('readme.md')).toBeTruthy();
    });
    fireEvent.click(screen.getByText('readme.md'));
    await waitFor(() => {
      expect(screen.getByText(/Markdown/)).toBeTruthy();
    });
  });

  it('shows zig language label for .zig file in file viewer', async () => {
    const tree: PlaygroundEntry[] = [
      { name: 'build.zig', path: 'build.zig', type: 'file' },
    ];
    (fetch as ReturnType<typeof vi.fn>)
      .mockResolvedValueOnce({
        ok: true,
        status: 200,
        json: async () => tree,
      })
      .mockResolvedValueOnce({
        ok: true,
        status: 200,
        json: async () => ({ content: 'const std = @import("std");' }),
      });
    render(<FileExplorer />);
    await waitFor(() => {
      expect(screen.getByText('build.zig')).toBeTruthy();
    });
    fireEvent.click(screen.getByText('build.zig'));
    await waitFor(() => {
      expect(screen.getByText('ZIG')).toBeTruthy();
    });
    await waitFor(() => {
      expect(screen.getByText(/@import/)).toBeTruthy();
    });
  });

  it('shows Plain text for unknown file extension in file viewer', async () => {
    const tree: PlaygroundEntry[] = [
      { name: 'Makefile', path: 'Makefile', type: 'file' },
    ];
    (fetch as ReturnType<typeof vi.fn>)
      .mockResolvedValueOnce({
        ok: true,
        status: 200,
        json: async () => tree,
      })
      .mockResolvedValueOnce({
        ok: true,
        status: 200,
        json: async () => ({ content: 'unknown format content' }),
      });
    render(<FileExplorer />);
    await waitFor(() => {
      expect(screen.getByText('Makefile')).toBeTruthy();
    });
    fireEvent.click(screen.getByText('Makefile'));
    await waitFor(() => {
      expect(screen.getByText('Plain text')).toBeTruthy();
    });
    await waitFor(() => {
      expect(screen.getByText(/unknown format content/)).toBeTruthy();
    });
  });

  it('shows Empty file when file content is empty', async () => {
    const tree: PlaygroundEntry[] = [
      { name: 'empty.txt', path: 'empty.txt', type: 'file' },
    ];
    (fetch as ReturnType<typeof vi.fn>)
      .mockResolvedValueOnce({
        ok: true,
        status: 200,
        json: async () => tree,
      })
      .mockResolvedValueOnce({
        ok: true,
        status: 200,
        json: async () => ({ content: '' }),
      });
    render(<FileExplorer />);
    await waitFor(() => {
      expect(screen.getByText('empty.txt')).toBeTruthy();
    });
    fireEvent.click(screen.getByText('empty.txt'));
    await waitFor(() => {
      expect(screen.getByText('Empty file')).toBeTruthy();
    });
  });

  it('shows error message in file viewer when file fetch fails', async () => {
    const tree: PlaygroundEntry[] = [
      { name: 'bad.txt', path: 'bad.txt', type: 'file' },
    ];
    (fetch as ReturnType<typeof vi.fn>)
      .mockResolvedValueOnce({
        ok: true,
        status: 200,
        json: async () => tree,
      })
      .mockRejectedValueOnce(new Error('Failed to load file'));
    render(<FileExplorer />);
    await waitFor(() => {
      expect(screen.getByText('bad.txt')).toBeTruthy();
    });
    fireEvent.click(screen.getByText('bad.txt'));
    await waitFor(() => {
      expect(screen.getByText('Failed to load file')).toBeTruthy();
    });
  });

  it('shows File not found when file content returns 404', async () => {
    const tree: PlaygroundEntry[] = [
      { name: 'missing.md', path: 'missing.md', type: 'file' },
    ];
    (fetch as ReturnType<typeof vi.fn>)
      .mockResolvedValueOnce({
        ok: true,
        status: 200,
        json: async () => tree,
      })
      .mockResolvedValueOnce({
        ok: false,
        status: 404,
      });
    render(<FileExplorer />);
    await waitFor(() => {
      expect(screen.getByText('missing.md')).toBeTruthy();
    });
    fireEvent.click(screen.getByText('missing.md'));
    await waitFor(() => {
      expect(screen.getByText('File not found')).toBeTruthy();
    });
  });

  it('closes file viewer when Close button is clicked', async () => {
    const tree: PlaygroundEntry[] = [
      { name: 'f.js', path: 'f.js', type: 'file' },
    ];
    (fetch as ReturnType<typeof vi.fn>)
      .mockResolvedValueOnce({
        ok: true,
        status: 200,
        json: async () => tree,
      })
      .mockResolvedValueOnce({
        ok: true,
        status: 200,
        json: async () => ({ content: 'x' }),
      });
    render(<FileExplorer />);
    await waitFor(() => {
      expect(screen.getByText('f.js')).toBeTruthy();
    });
    fireEvent.click(screen.getByText('f.js'));
    await waitFor(() => {
      expect(screen.getByRole('heading', { name: 'f.js' })).toBeTruthy();
    });
    fireEvent.click(screen.getByRole('button', { name: 'Close' }));
    await waitFor(() => {
      expect(screen.queryByRole('heading', { name: 'f.js' })).toBeNull();
    });
  });

  it('closes file viewer when Escape is pressed', async () => {
    const tree: PlaygroundEntry[] = [
      { name: 'a.js', path: 'a.js', type: 'file' },
    ];
    (fetch as ReturnType<typeof vi.fn>)
      .mockResolvedValueOnce({
        ok: true,
        status: 200,
        json: async () => tree,
      })
      .mockResolvedValueOnce({
        ok: true,
        status: 200,
        json: async () => ({ content: 'x' }),
      });
    render(<FileExplorer />);
    await waitFor(() => {
      expect(screen.getByText('a.js')).toBeTruthy();
    });
    fireEvent.click(screen.getByText('a.js'));
    await waitFor(() => {
      expect(screen.getByRole('heading', { name: 'a.js' })).toBeTruthy();
    });
    fireEvent.keyDown(window, { key: 'Escape' });
    await waitFor(() => {
      expect(screen.queryByRole('heading', { name: 'a.js' })).toBeNull();
    });
  });

  it('disables Copy and Download while file is loading', async () => {
    const tree: PlaygroundEntry[] = [
      { name: 'slow.js', path: 'slow.js', type: 'file' },
    ];
    let resolveFile: (value: {
      ok: boolean;
      status: number;
      json: () => Promise<{ content: string }>;
    }) => void;
    const filePromise = new Promise<{
      ok: boolean;
      status: number;
      json: () => Promise<{ content: string }>;
    }>((resolve) => {
      resolveFile = resolve;
    });
    (fetch as ReturnType<typeof vi.fn>)
      .mockResolvedValueOnce({
        ok: true,
        status: 200,
        json: async () => tree,
      })
      .mockReturnValueOnce(filePromise);
    render(<FileExplorer />);
    await waitFor(() => {
      expect(screen.getByText('slow.js')).toBeTruthy();
    });
    fireEvent.click(screen.getByText('slow.js'));
    await waitFor(() => {
      expect(screen.getByRole('heading', { name: 'slow.js' })).toBeTruthy();
    });
    fireEvent.click(screen.getByRole('button', { name: 'More editor actions' }));
    expect(
      screen.getByRole('menuitem', { name: 'Copy' }).hasAttribute('disabled'),
    ).toBe(true);
    expect(
      screen
        .getByRole('menuitem', { name: 'Download' })
        .hasAttribute('disabled'),
    ).toBe(true);
    await act(async () => {
      const resolve = resolveFile as (v: {
        ok: boolean;
        status: number;
        json: () => Promise<{ content: string }>;
      }) => void;
      resolve({
        ok: true,
        status: 200,
        json: async () => ({ content: 'done' }),
      });
    });
  });
});

describe('FileViewerPanel', () => {
  beforeEach(() => {
    vi.stubGlobal('fetch', vi.fn());
    if (typeof Range !== 'undefined') {
      Range.prototype.getClientRects = () => [] as unknown as DOMRectList;
      Range.prototype.getBoundingClientRect = () =>
        ({
          width: 0,
          height: 0,
          top: 0,
          left: 0,
          right: 0,
          bottom: 0,
          x: 0,
          y: 0,
          toJSON: () => undefined,
        }) as DOMRect;
    }
  });

  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it('renders inline with file content and calls onClose when Close is clicked', async () => {
    (fetch as ReturnType<typeof vi.fn>).mockResolvedValueOnce({
      ok: true,
      status: 200,
      json: async () => ({ content: 'body { color: red; }' }),
    });
    const onClose = vi.fn();
    render(
      <FileViewerPanel
        entry={{ name: 'style.css', path: 'style.css', type: 'file' }}
        onClose={onClose}
        inline
      />,
    );
    await waitFor(() => {
      expect(screen.getByText(/color: red/)).toBeTruthy();
    });
    expect(screen.getByRole('heading', { name: 'style.css' })).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Close' }));
    expect(onClose).toHaveBeenCalledTimes(1);
  });
});
