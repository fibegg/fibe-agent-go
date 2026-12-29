/// <reference lib="dom" />
import { expect, test } from '@playwright/test';

test('a failed upload and model menu preserve the draft and other files on a small screen', async ({
  page,
}) => {
  await page.setViewportSize({ width: 320, height: 480 });
  await page.addInitScript(() =>
    localStorage.setItem('agent_password', '__no_password__'),
  );
  const sent: string[] = [];
  await page.routeWebSocket(/\/ws-terminal(\?|$)/, () => undefined);
  await page.routeWebSocket(/\/ws(\?|$)/, (ws) => {
    ws.onMessage((data) => {
      if (
        typeof data === 'string' &&
        JSON.parse(data).action === 'send_chat_message'
      )
        sent.push(data);
    });
    ws.send(JSON.stringify({ type: 'auth_status', status: 'authenticated' }));
  });
  const time = new Date().toISOString();
  let uploads = 0;
  await page.route('**/api/**', async (route) => {
    const request = route.request();
    const url = new URL(request.url()).pathname;
    const respond = (json: unknown) => route.fulfill({ json });
    if (url === '/api/conversations')
      return respond([
        {
          id: 'default',
          title: 'Review',
          createdAt: time,
          lastMessageAt: time,
        },
      ]);
    if (url.endsWith('/live'))
      return respond({ queue: [], pendingPrompts: [] });
    if (url.endsWith('/uploads') && request.method() === 'POST') {
      uploads += 1;
      if (uploads === 1) return respond({ filename: 'upload-1.txt' });
      return route.fulfill({ status: 413, json: { error: 'Too large' } });
    }
    return respond([]);
  });
  await page.goto('/');
  const editor = page.locator('#chat-input');
  await editor.fill('Review these files');
  await editor.press('Shift+Enter');
  await page.keyboard.insertText('Check the API too.');
  const failedName = 'large-' + 'log'.repeat(30) + '.txt';
  await page
    .locator('input[type="file"][accept*="audio"]')
    .first()
    .setInputFiles(
      ['notes.txt', failedName].map((name) => ({
        name,
        mimeType: 'text/plain',
        buffer: Buffer.from('example'),
      })),
    );
  await expect(page.getByRole('alert')).toContainText(failedName);
  const remove = page.getByRole('button', { name: 'Remove attachment' });
  await expect(remove).toBeInViewport();
  await page.getByRole('button', { name: 'Change model and effort' }).click();
  await expect(
    page.getByRole('dialog', { name: 'Change model and effort' }),
  ).toBeInViewport();
  const effort = page.getByRole('slider', { name: 'Effort' });
  await expect(effort).toHaveAttribute('aria-valuetext', 'Auto');
  await expect(page.getByText('Auto (provider default)')).toBeVisible();
  await effort.press('End');
  await expect(effort).toHaveAttribute('aria-valuetext', 'Max');
  await effort.press('Home');
  await expect(effort).toHaveAttribute('aria-valuetext', 'Auto');
  await page.keyboard.press('Escape');
  await expect(page.getByText('notes.txt')).toBeVisible();
  await remove.click();
  await expect(remove).toHaveCount(0);
  await expect(editor).toContainText('Review these files');
  await expect(editor).toContainText('Check the API too.');
  await expect(editor).toBeInViewport();
  expect(
    await page.evaluate(() => document.documentElement.scrollWidth),
  ).toBeLessThanOrEqual(320);
  expect(sent).toHaveLength(0);
});
