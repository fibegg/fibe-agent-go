/// <reference lib="dom" />
import { expect, test } from '@playwright/test';

test('file restore requires an explicit selection and keeps later edits blocked', async ({
  page,
}) => {
  await page.setViewportSize({ width: 1200, height: 844 });
  await page.routeWebSocket(/\/ws-terminal(\?|$)/, () => undefined);
  await page.routeWebSocket(/\/ws(\?|$)/, (socket) =>
    socket.send(
      JSON.stringify({
        type: 'auth_status',
        status: 'authenticated',
        isProcessing: false,
      }),
    ),
  );
  await page.addInitScript(() =>
    localStorage.setItem('agent_password', '__no_password__'),
  );
  const time = new Date().toISOString();
  const requests: Record<string, unknown>[] = [];
  const entries = [{ id: 'first', kind: 'turn', createdAt: time }];
  await page.route('**/api/**', (route) => {
    const url = new URL(route.request().url()).pathname;
    const respond = (json: unknown) => route.fulfill({ json });
    if (url === '/api/conversations')
      return respond([
        {
          id: 'default',
          title: 'Example',
          createdAt: time,
          lastMessageAt: time,
        },
      ]);
    if (url.endsWith('/live'))
      return respond({ queue: [], pendingPrompts: [] });
    if (url.endsWith('/stats'))
      return respond({ hasGitRepo: true, fileCount: 1, totalLines: 1 });
    if (url.endsWith('/repos'))
      return respond({
        repos: [{ service: 'app', repo_root: '/app', branch: 'main' }],
      });
    if (url.endsWith('/diff'))
      return respond({
        isGitRepo: true,
        fileCheckpoints: true,
        hasDiff: false,
        files: [],
        diff: '',
      });
    if (url.endsWith('/checkpoints')) {
      const body = route.request().postDataJSON();
      requests.push(body);
      if (body.action === 'preview')
        return respond({
          revision: 'v1',
          files: [
            { path: 'new.ts', action: 'delete' },
            { path: 'edited.ts', action: 'replace' },
            { path: 'keep.ts', action: 'blocked' },
          ],
        });
      if (body.action === 'restore')
        entries.unshift({ id: 'undo', kind: 'restore', createdAt: time });
      if (body.action === 'save')
        entries.unshift({ id: 'saved', kind: 'manual', createdAt: time });
      return respond(entries);
    }
    return respond([]);
  });
  await page.goto('/');
  const button = (name: string) =>
    page.getByRole('button', { name, exact: true });
  await button('Git diff').click({ timeout: 5000 });
  await page.getByRole('tab', { name: 'Checkpoints', exact: true }).click();
  await button('Save checkpoint').click();
  await expect(page.getByText('Checkpoint saved.')).toBeVisible();
  await page.getByText('Before turn').click();
  await expect(button('Restore selected (0)')).toBeDisabled();
  await expect(page.getByRole('checkbox', { name: /keep.ts/ })).toBeDisabled();
  await page.getByRole('checkbox', { name: /new.ts.*Delete/ }).check();
  await button('Cancel').click();
  expect(requests.some((r) => r.action === 'restore')).toBe(false);
  await page.getByText('Before turn').click();
  await page.getByRole('checkbox', { name: /edited.ts/ }).check();
  await button('Restore selected (1)').click();
  await expect(
    page.getByRole('button', { name: /^Before restore / }),
  ).toBeVisible();
  expect(requests.at(-1)).toEqual({
    conversationId: 'default',
    repo: 'app',
    action: 'restore',
    files: ['edited.ts'],
    confirm: true,
    id: 'first',
    revision: 'v1',
  });
});
