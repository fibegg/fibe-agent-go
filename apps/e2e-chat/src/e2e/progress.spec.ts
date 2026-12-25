/// <reference lib="dom" />
import { expect, test, type WebSocketRoute } from '@playwright/test';

test('shows live progress and adds line comments to one unsent draft', async ({
  page,
}) => {
  await page.setViewportSize({ width: 1200, height: 844 });
  await page.routeWebSocket(/\/ws-terminal(\?|$)/, () => undefined);
  await page.addInitScript(() =>
    localStorage.setItem('agent_password', '__no_password__'),
  );
  let socket: WebSocketRoute;
  const sent: string[] = [];
  const send = (payload: unknown) => socket.send(JSON.stringify(payload));
  await page.routeWebSocket(/\/ws(\?|$)/, (ws) => {
    socket = ws;
    ws.onMessage((data) => {
      if (
        typeof data === 'string' &&
        JSON.parse(data).action === 'send_chat_message'
      )
        sent.push(data);
    });
    send({ type: 'auth_status', status: 'authenticated', isProcessing: true });
    send({
      type: 'activity_snapshot',
      activity: [
        {
          id: 'a',
          created_at: new Date().toISOString(),
          story: [],
          progress: {
            plan: [{ text: 'Check changes', status: 'in_progress' }],
            tools: [],
          },
        },
      ],
    });
  });
  const time = new Date().toISOString();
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
          isProcessing: true,
        },
      ]);
    if (url.endsWith('/live'))
      return respond({ queue: [], pendingPrompts: [] });
    if (url.endsWith('/stats'))
      return respond({ hasGitRepo: true, fileCount: 1, totalLines: 1 });
    if (url.endsWith('/repos'))
      return respond({
        repos: [{ service: 'api', repo_root: '/api', branch: 'main' }],
      });
    if (url.endsWith('/diff'))
      return respond({
        isGitRepo: true,
        hasDiff: true,
        diff: 'diff --git a/file.ts b/file.ts\n--- a/file.ts\n+++ b/file.ts\n@@ -3 +3 @@\n-old\n+new',
        files: [{ path: 'file.ts', index: ' ', worktree: 'M' }],
      });
    return respond([]);
  });
  await page.goto('/');
  const button = (name: string) =>
    page.getByRole('button', { name, exact: true });
  await page.getByText('Plan 0/1').click({ timeout: 5000 });
  send({
    type: 'turn_progress',
    activityId: 'a',
    progress: {
      plan: [{ text: 'Check changes', status: 'completed' }],
      tools: [
        {
          id: 'sub',
          name: 'Agent',
          role: 'Explore',
          model: 'haiku',
          status: 'completed',
        },
        {
          id: 't',
          name: 'Shell',
          command: 'npm test',
          status: 'failed',
          durationMs: 90,
          exitCode: 1,
          output: 'Check failed',
        },
      ],
    },
  });
  await expect(page.getByText('Plan 1/1')).toBeVisible();
  await expect(page.getByText('Sub-agent · Explore · haiku')).toBeVisible();
  await page
    .locator('details li')
    .getByText('npm test', { exact: true })
    .click();
  await expect(page.getByText(/Check failed/)).toBeInViewport();
  send({ type: 'auth_status', status: 'authenticated', isProcessing: false });
  send({
    type: 'provider_usage_updated',
    providerUsage: {
      schema_version: 1,
      provider: 'codex',
      status: 'exhausted',
      observed_at: time,
      windows: [],
    },
  });
  await expect(page.getByText(/Check your provider usage/)).toBeVisible();
  await button('Dismiss').click();
  const input = page.locator('[contenteditable=true]').first();
  await input.fill('My review');
  await button('Git diff').click({ timeout: 5000 });
  const name = 'Comment on api:main · file.ts:3';
  await button(name).click({ timeout: 5000 });
  await page
    .getByRole('textbox', { name, exact: true })
    .fill('Keep the original');
  await button('Add comments to draft (1)').click();
  await expect(input).toContainText('My review');
  await expect(input).toContainText('file.ts:3 — Keep the original');
  expect(sent).toHaveLength(0);
  await input.press('Enter');
  await expect.poll(() => sent.length).toBe(1);
  expect(sent[0]).toContain('file.ts:3 — Keep the original');
  send({ type: 'error', code: 'NEED_AUTH', message: 'Provider unavailable' });
  await expect(button('Sign in')).toBeVisible();
  expect(sent).toHaveLength(1);
});
