import { act, renderHook } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { apiRequest } from '../api-url';
import { useWorkspaceDrop } from './use-workspace-drop';

vi.mock('../api-url', () => ({ apiRequest: vi.fn() }));

afterEach(() => {
  vi.restoreAllMocks();
  vi.clearAllMocks();
});

it.each([
  { statuses: [409, 500], completed: 0 },
  { statuses: [409, 201], completed: 1 },
  { statuses: [201, 201], completed: 1 },
])('refreshes only after an accepted workspace upload ($statuses)', async ({ statuses, completed }) => {
  vi.spyOn(console, 'error').mockImplementation(() => undefined);
  const onUploaded = vi.fn();
  const { result } = renderHook(() =>
    useWorkspaceDrop({ uploadUrl: '/upload', targetDir: 'docs', onUploaded }),
  );
  for (const status of statuses) {
    vi.mocked(apiRequest).mockResolvedValueOnce(new Response(null, { status }));
  }
  await act(async () => {
    result.current.dragHandlers.onDrop({
      preventDefault: vi.fn(),
      stopPropagation: vi.fn(),
      dataTransfer: {
        files: [new File(['a'], 'a.txt'), new File(['b'], 'b.txt')],
      },
    } as unknown as React.DragEvent);
  });
  expect(vi.mocked(apiRequest).mock.calls.map(([url]) => url)).toEqual([
    '/upload?dir=docs',
    '/upload?dir=docs',
  ]);
  expect(onUploaded).toHaveBeenCalledTimes(completed);
});
