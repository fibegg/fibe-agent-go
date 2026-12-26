import { act, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { useState } from 'react';
import { diffLines, type DiffComment } from './diff-comments';
import { describe, expect, it, vi, beforeEach } from 'vitest';
import { DiffPanel } from './diff-panel';
import { API_PATHS } from '@shared/api-paths';

const mockApiRequest = vi.fn();

vi.mock('../api-url', () => ({
  apiRequest: (...args: unknown[]) => mockApiRequest(...args),
}));

describe('DiffPanel', () => {
  beforeEach(() => {
    mockApiRequest.mockReset();
  });

  it('counts old and new sides separately across hunks, including header-like code', () => {
    const lines = diffLines(
      [
        '--- a/old file',
        '+++ b/new file',
        '@@ -4,3 +6,2 @@',
        ' context',
        '---gone',
        '-removed',
        '+++added',
        '\\ No newline at end of file',
        '@@ -22,0 +24 @@',
        '+added',
      ].join('\n'),
    );
    expect(lines.flatMap((row) => (row.anchor ? [row.anchor] : []))).toEqual([
      { path: 'new file', number: 6, side: 'new' },
      { path: 'old file', number: 5, side: 'old' },
      { path: 'old file', number: 6, side: 'old' },
      { path: 'new file', number: 7, side: 'new' },
      { path: 'new file', number: 24, side: 'new' },
    ]);
  });

  it('uses the original filenames in comments on quoted Git paths', () => {
    const lines = diffLines(
      [
        String.raw`--- "a/\321\202\320\265\321\201\321\202.txt"`,
        String.raw`+++ "b/a \"quoted\" file\t\303\251.txt"`,
        '@@ -1 +1,2 @@',
        '--- old',
        '+++ b/other.txt',
        '+end',
      ].join('\n'),
    );
    expect(lines.flatMap((row) => (row.anchor ? [row.anchor] : []))).toEqual([
      { path: 'тест.txt', number: 1, side: 'old' },
      { path: 'a "quoted" file\té.txt', number: 1, side: 'new' },
      { path: 'a "quoted" file\té.txt', number: 2, side: 'new' },
    ]);
  });

  it('collects comments by line, keeping their original references after a refresh', async () => {
    const onReview = vi.fn();
    function Panel() {
      const [comments, setComments] = useState<DiffComment[]>([]);
      return (
        <DiffPanel
          comments={comments}
          onComments={setComments}
          onReview={onReview}
        />
      );
    }
    const diff = '--- a/file.ts\n+++ b/file.ts\n@@ -3 +3 @@\n-old\n+new';
    const snapshot = { files: [], isGitRepo: true, hasDiff: true, diff };
    mockApiRequest
      .mockResolvedValueOnce(Response.json({ repos: [{ service: 'api' }] }))
      .mockResolvedValueOnce(Response.json(snapshot))
      .mockResolvedValueOnce(
        Response.json({
          ...snapshot,
          diff: diff.replace('+new', '+different'),
        }),
      );
    render(<Panel />);
    for (const [suffix, text] of [
      [' (removed)', 'Keep this'],
      ['', 'Rename it'],
    ]) {
      const name = 'Comment on api · file.ts:3' + suffix;
      fireEvent.click(await screen.findByRole('button', { name }));
      fireEvent.change(screen.getByRole('textbox', { name }), {
        target: { value: text },
      });
    }
    fireEvent.click(screen.getByRole('button', { name: 'Refresh diff' }));
    await screen.findByText('+different');
    expect(screen.getByDisplayValue('Rename it')).toBeTruthy();
    fireEvent.click(screen.getByText('Add comments to draft (2)'));
    expect(onReview).toHaveBeenCalledWith(
      'Diff review\n- api · file.ts:3 (removed) — Keep this\n- api · file.ts:3 — Rename it',
    );
    expect(mockApiRequest).toHaveBeenCalledTimes(3);
  });

  it('does not request a repo-less diff before a multi-repo selection', async () => {
    mockApiRequest.mockResolvedValueOnce({
      ok: true,
      json: async () => ({
        repos: [
          {
            id: 'backend',
            service: 'api',
            repository: 'backend',
            link_path: '/app/playground/backend',
            target: '/opt/fibe/playgrounds/alice/backend',
            repo_root: '/opt/fibe/playgrounds/alice/backend',
          },
          {
            id: 'frontend',
            service: 'frontend',
            repository: 'frontend',
            link_path: '/app/playground/frontend',
            target: '/opt/fibe/playgrounds/alice/frontend',
            repo_root: '/opt/fibe/playgrounds/alice/frontend',
          },
        ],
      }),
    });

    render(<DiffPanel />);

    await waitFor(() => {
      expect(
        screen.getByText('Select a repository to view changes.'),
      ).toBeTruthy();
    });

    expect(mockApiRequest).toHaveBeenCalledWith(API_PATHS.PLAYGROUNDS_REPOS);
    expect(
      mockApiRequest.mock.calls.some(
        ([path]) => path === API_PATHS.PLAYGROUNDS_DIFF,
      ),
    ).toBe(false);
  });

  it('splits Changes and Checkpoints into dedicated tabs and shows readable git counts', async () => {
    const diff = '--- a/app.ts\n+++ b/app.ts\n@@ -1 +1 @@\n-a\n+b';
    mockApiRequest
      .mockResolvedValueOnce(Response.json({ repos: [{ service: 'api' }] }))
      .mockResolvedValueOnce(
        Response.json({
          fileCheckpoints: true,
          files: [{ path: 'app.ts', index: ' ', worktree: 'M' }],
          counts: { staged: 0, unstaged: 2, untracked: 1 },
          isGitRepo: true,
          hasDiff: true,
          branch: 'main',
          diff,
        }),
      )
      .mockResolvedValueOnce(Response.json([]));

    render(<DiffPanel conversationId="conv-1" onComments={vi.fn()} />);

    await screen.findByText('+b');
    // Readable counts instead of cryptic "0/2/1"
    expect(screen.getByText(/2 unstaged, 1 untracked/)).toBeTruthy();
    expect(screen.queryByText(/0\/2\/1/)).toBeNull();

    // Tap-to-comment gutter shows line number without a boxed mobile card background
    const gutterBtn = screen.getByRole('button', {
      name: 'Comment on api · app.ts:1',
    });
    expect(gutterBtn.className).not.toContain('bg-card');
    expect(gutterBtn.textContent).toContain('1');

    // Switch to Checkpoints tab for full-height checkpoint list
    const checkpointsTab = screen.getByRole('tab', { name: 'Checkpoints' });
    fireEvent.click(checkpointsTab);
    expect(checkpointsTab.getAttribute('aria-selected')).toBe('true');
    expect(await screen.findByRole('button', { name: 'Save checkpoint' })).toBeTruthy();
    expect(screen.queryByText('+b')).toBeNull();
  });
});

it('keeps an empty selection on refresh and commits only explicitly checked files', async () => {
  mockApiRequest.mockReset();
  const snapshot = {
    files: ['one.txt', 'two.txt'].map((path) => ({ path, index: 'M', worktree: ' ' })),
    isGitRepo: true,
    hasDiff: true,
    diff: '',
  };
  mockApiRequest
    .mockResolvedValueOnce(Response.json({ repos: [{ service: 'api' }] }))
    .mockResolvedValueOnce(Response.json(snapshot))
    .mockResolvedValueOnce(Response.json(snapshot))
    .mockResolvedValueOnce(Response.json({ ok: true }))
    .mockResolvedValueOnce(Response.json({ ok: true }))
    .mockResolvedValueOnce(Response.json(snapshot));
  render(<DiffPanel />);
  fireEvent.click(await screen.findByText('one.txt'));
  fireEvent.click(screen.getByText('two.txt'));
  fireEvent.click(screen.getByRole('button', { name: 'Refresh diff' }));
  await waitFor(() => expect(mockApiRequest).toHaveBeenCalledTimes(3));
  fireEvent.change(screen.getByPlaceholderText('Commit message'), { target: { value: 'Select one' } });
  const button = screen.getByRole('button', { name: 'Commit selected files' }) as HTMLButtonElement;
  expect(button.disabled).toBe(true);
  fireEvent.click(screen.getByText('one.txt'));
  fireEvent.click(button);
  await waitFor(() => expect(mockApiRequest).toHaveBeenCalledTimes(6));
  for (const [url, options] of mockApiRequest.mock.calls.slice(3, 5)) {
    expect(url).toMatch(/git-(stage|commit)$/);
    expect(JSON.parse(options.body).files).toEqual(['one.txt']);
  }
});

it.each([200, 409])('keeps a late operation (%i) from replacing another Repository', async (status) => {
  mockApiRequest.mockReset();
  let finish!: () => void;
  const refreshes: string[] = [];
  mockApiRequest.mockImplementation(async (url: string) => {
    if (url === API_PATHS.PLAYGROUNDS_REPOS) {
      return Response.json({ repos: [{ service: 'a' }, { service: 'b' }] });
    }
    if (url.endsWith('git-stage')) return Response.json({ ok: true });
    if (url.endsWith('git-commit')) return new Promise((resolve) => {
      finish = () => resolve(Response.json({ message: 'A finished' }, { status }));
    });
    const repo = new URL(url, 'http://localhost').searchParams.get('repo') ?? '';
    refreshes.push(repo);
    return Response.json({
      isGitRepo: true, hasDiff: true, diff: '',
      files: [{ path: repo + '.txt', index: 'M', worktree: ' ' }],
    });
  });
  render(<DiffPanel />);
  const selector = await screen.findByRole('combobox');
  fireEvent.change(selector, { target: { value: 'a' } });
  await screen.findByText('a.txt');
  fireEvent.change(screen.getByPlaceholderText('Commit message'), { target: { value: 'on A' } });
  fireEvent.click(screen.getByRole('button', { name: 'Commit selected files' }));
  await waitFor(() => expect(finish).toBeDefined());
  fireEvent.change(selector, { target: { value: 'b' } });
  await screen.findByText('b.txt');
  await act(async () => { finish(); });
  expect(refreshes).toEqual(['a', 'b']);
  expect(screen.queryByText('A finished')).toBeNull();
  expect(screen.queryByText('a.txt')).toBeNull();
  expect(screen.getByText('b.txt')).toBeTruthy();
});
