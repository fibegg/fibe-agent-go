/// <reference lib="dom" />
import { expect, test, type WebSocketRoute } from '@playwright/test';

test('recovers a form, submits custom and multiple choices, compacts and opens a fork', async ({
  page,
}) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await page.addInitScript(() =>
    localStorage.setItem('agent_password', '__no_password__'),
  );
  await page.routeWebSocket(/\/ws-terminal(\?|$)/, () => undefined);
  const time = new Date().toISOString();
  const conversations = [
    { id: 'default', title: 'Work', createdAt: time, lastMessageAt: time },
  ];
  const questions = [
    {
      id: 'db',
      prompt: 'Database?',
      options: [{ label: 'SQLite', description: 'Embedded' }],
      multiSelect: false,
      allowCustomText: true,
    },
    {
      id: 'checks',
      prompt: 'Checks?',
      options: [{ label: 'Tests' }, { label: 'Lint' }],
      multiSelect: true,
      allowCustomText: false,
    },
  ];
  const prompt = {
    kind: 'question',
    promptId: 'q',
    questionId: 'q',
    question: 'Database? Checks?',
    questions,
  };
  let pending = true;
  let released = false;
  let availabilityChecked = false;
  const replies: unknown[] = [];
  const controls: string[] = [];
  let socket: WebSocketRoute;
  const send = (data: unknown) => socket.send(JSON.stringify(data));
  await page.routeWebSocket(/\/ws(\?|$)/, (ws) => {
    socket = ws;
    ws.onMessage((raw) => {
      const data = JSON.parse(String(raw));
      if (data.action !== 'answer_user_question') return;
      replies.push(data);
      pending = false;
      send({ type: 'prompt_closed', promptId: data.promptId });
      send({
        type: 'auth_status',
        status: 'authenticated',
        isProcessing: false,
      });
    });
    send({
      type: 'auth_status',
      status: 'authenticated',
      isProcessing: pending,
    });
  });
  await page.route('**/api/**', (route) => {
    const url = new URL(route.request().url()).pathname;
    const respond = (json: unknown) => route.fulfill({ json });
    if (url.endsWith('/runtime-config'))
      return respond({
        agentProvider: 'mock',
        questionForms: true,
        sessionActions: true,
        simplicate: true,
      });
    if (url.endsWith('/conversations')) return respond(conversations);
    if (url.endsWith('/messages'))
      return respond([
        {
          id: 'msg',
          role: 'assistant',
          body: 'Original history',
          created_at: time,
        },
      ]);
    if (url.endsWith('/live'))
      return respond({ queue: [], pendingPrompts: pending ? [prompt] : [] });
    if (url.endsWith('/session-actions')) {
      availabilityChecked = true;
      return respond({ fork: released, compact: released });
    }
    if (route.request().method() === 'POST' && /\/(fork|compact)$/.test(url)) {
      controls.push(url);
      if (url.endsWith('/fork')) {
        conversations.push({
          ...conversations[0],
          id: 'copy',
          title: 'Work (fork)',
        });
        return respond(conversations[1]);
      }
      return respond({ ok: true });
    }
    return respond([]);
  });
  await page.goto('/');
  const button = (name: string) =>
    page.getByRole('button', { name, exact: true });
  await expect(button('Submit answer')).toBeDisabled();
  await page.getByText('Embedded').click();
  await page.getByPlaceholder('Other').fill('PostgreSQL');
  await page.getByText('Tests', { exact: true }).click();
  await page.getByText('Lint', { exact: true }).click();
  expect(
    await page.evaluate(() => document.documentElement.scrollWidth),
  ).toBeLessThanOrEqual(390);
  await button('Submit answer').click();
  await expect(button('Submit answer')).toHaveCount(0);
  expect(replies).toEqual([
    expect.objectContaining({
      promptId: 'q',
      answers: [['PostgreSQL'], ['Tests', 'Lint']],
    }),
  ]);
  send({
    ...prompt,
    promptId: 'q2',
    questionId: 'q2',
    type: 'ask_user_prompt',
  });
  await button('Skip').click();
  await expect(button('Skip')).toHaveCount(0);
  expect(replies[1]).toMatchObject({ promptId: 'q2', skipped: true });
  await expect.poll(() => availabilityChecked).toBe(true);
  released = true;
  send({ type: 'sessions_updated', anyProcessing: false });
  page.on('dialog', (dialog) => dialog.accept());
  await button('More actions').click();
  await page.getByText('Compact context', { exact: true }).click();
  await expect(page.getByText('Context compacted')).toBeVisible();
  await expect(page.getByText('Original history')).toBeVisible();
  await button('More actions').click();
  await page.getByText('Fork conversation', { exact: true }).click();
  await expect(page).toHaveURL(/[?&]c=copy/);
  expect(controls).toEqual([
    '/api/conversations/default/compact',
    '/api/conversations/default/fork',
  ]);
});
