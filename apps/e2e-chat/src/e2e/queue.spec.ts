/// <reference lib="dom" />
import { expect, test, type WebSocketRoute } from '@playwright/test';

test('manages the live queue and retires a prompt answered elsewhere', async ({
  page,
}) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await page.routeWebSocket(/\/ws-terminal(\?|$)/, () => undefined);
  await page.addInitScript(() =>
    localStorage.setItem('agent_password', '__no_password__'),
  );
  const time = new Date().toISOString();
  let queue = ['One', 'Two'].map((text, i) => ({
    id: 'turn-' + i,
    messageId: 'msg-' + i,
    text,
    policy: 'queue',
  }));
  const rows = queue.map((turn) => ({
    id: turn.messageId,
    role: 'user',
    body: turn.text,
    created_at: time,
  }));
  let revision = 1;
  let socket: WebSocketRoute;
  const send = (payload: string) => socket.send(payload);
  const prompt = {
    promptId: 'p',
    questionId: 'p',
    kind: 'confirmation',
    message: 'Continue?',
    confirmLabel: 'Proceed',
    cancelLabel: 'Stop here',
  };
  await page.routeWebSocket(/\/ws(\?|$)/, (ws) => {
    socket = ws;
    ws.onMessage(() => undefined);
    ws.send(
      JSON.stringify({
        type: 'auth_status',
        status: 'authenticated',
        isProcessing: true,
      }),
    );
  });
  await page.route('**/api/**', async (route) => {
    const request = route.request();
    const url = new URL(request.url()).pathname;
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
      return respond({
        streamId: 's',
        revision,
        queue,
        pendingPrompts: [prompt],
      });
    if (url.endsWith('/messages')) return respond(rows);
    if (url.includes('/queue/')) {
      const id = url.split('/').pop();
      const entry = queue.find((turn) => turn.id === id);
      let removedMessageId: string | undefined;
      if (request.method() === 'POST' && id === 'reorder') {
        const ids = request.postDataJSON().turnIds as string[];
        expect(ids).toEqual(['turn-1', 'turn-0']);
        queue = ids.flatMap((key) => queue.filter((turn) => turn.id === key));
      } else if (request.method() === 'PATCH' && entry) {
        entry.text = request.postDataJSON().text;
      } else if (request.method() === 'DELETE' && entry) {
        removedMessageId = entry.messageId;
        queue = queue.filter((turn) => turn !== entry);
      } else return route.fulfill({ status: 400 });
      socket.send(
        JSON.stringify({
          type: 'queue_updated',
          streamId: 's',
          revision: ++revision,
          queue,
          removedMessageId,
        }),
      );
      return respond({
        accepted: true,
        updated: true,
        reordered: true,
        removed: true,
      });
    }
    return respond([]);
  });
  await page.goto('/');
  const button = (name: string) =>
    page.getByRole('button', { name, exact: true });
  await expect(button('Proceed')).toBeVisible();
  send(JSON.stringify({ type: 'prompt_closed', promptId: 'p' }));
  await expect(button('Proceed')).toHaveCount(0);
  await expect(button('Edit message').first()).toBeHidden();
  await page.getByText('Queued (2)').click();
  const firstTurnAction = async (name: string) => {
    await button('More queue actions').first().click();
    await page.getByRole('menuitem', { name, exact: true }).click();
  };
  await firstTurnAction('Move down');
  await expect(page.locator('details li').first()).toContainText('Two');
  await firstTurnAction('Edit message');
  await page.getByRole('textbox', { name: 'Edit message' }).fill('Edited');
  await button('Save changes').click();
  await expect(page.locator('[data-message-id="msg-1"]')).toContainText(
    'Edited',
  );
  await firstTurnAction('Remove from queue');
  await page.getByText('Remove from queue', { exact: true }).click();
  await expect(page.getByText('Queued (1)')).toBeVisible();
  await expect(page.locator('[data-message-id="msg-1"]')).toHaveCount(0);
  await expect(page.locator('[data-message-id="msg-0"]')).toContainText('One');
  expect(
    await page.evaluate(() => document.documentElement.scrollWidth),
  ).toBeLessThanOrEqual(390);
  send(
    JSON.stringify({
      type: 'queue_updated',
      streamId: 's',
      revision: ++revision,
      queue: [],
    }),
  );
  await expect(page.getByText('Queued (1)')).toHaveCount(0);
});
