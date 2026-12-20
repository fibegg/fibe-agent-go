import { describe, test, expect } from 'bun:test';
import { randomUUID } from 'node:crypto';
import { API_BASE_URL } from '../support/test-setup';

const password = 'e2e-agent-pass';
let agentToken: string | undefined;

async function api(path: string, init?: RequestInit): Promise<Response> {
  return fetch(`${API_BASE_URL}${path}`, init);
}

async function login(): Promise<string> {
  if (agentToken !== undefined) return agentToken;
  const res = await api('/api/auth/login', {
    method: 'POST',
    headers: { 'content-type': 'application/json' },
    body: JSON.stringify({ password }),
  });
  expect(res.status).toBe(201);
  const body = await res.json() as { token: string };
  expect(body.token).toBe(password);
  agentToken = body.token;
  return agentToken;
}

async function authedGet(path: string): Promise<Response> {
  const token = await login();
  return api(path, {
    headers: { authorization: `Bearer ${token}` },
  });
}

async function authedJson(path: string, method: string, body: unknown): Promise<Response> {
  const token = await login();
  return api(path, {
    method,
    headers: {
      authorization: `Bearer ${token}`,
      'content-type': 'application/json',
    },
    body: JSON.stringify(body),
  });
}

async function waitForPostInitOutput(): Promise<string> {
  const token = await login();
  for (let attempt = 0; attempt < 20; attempt += 1) {
    const res = await api('/api/init-status', {
      headers: { authorization: `Bearer ${token}` },
    });
    expect(res.status).toBe(200);
    const body = await res.json() as { state: string; output?: string };
    if (body.state === 'succeeded') return body.output ?? '';
    await Bun.sleep(100);
  }
  throw new Error('post-init script did not finish in time');
}

function parseEnvOutput(output: string): Record<string, string> {
  return Object.fromEntries(
    output
      .trim()
      .split('\n')
      .map((line) => {
        const separator = line.indexOf('=');
        return [line.slice(0, separator), line.slice(separator + 1)];
      })
  );
}

function parseJsonEcho<T>(body: string, label: string): T {
  const match = body.match(new RegExp(`${label}:\\n([^\\n]+)`));
  expect(match?.[1]).toBeDefined();
  return JSON.parse(match?.[1] as string) as T;
}

async function waitForAssistantMessage(conversationId: string): Promise<string> {
  const token = await login();
  for (let attempt = 0; attempt < 40; attempt += 1) {
    const res = await api(`/api/conversations/${conversationId}/messages`, {
      headers: { authorization: `Bearer ${token}` },
    });
    expect(res.status).toBe(200);
    const messages = await res.json() as Array<{ role: string; body: string }>;
    const assistant = messages.find((message) => message.role === 'assistant');
    if (assistant?.body) return assistant.body;
    await Bun.sleep(100);
  }
  throw new Error('assistant message did not arrive in time');
}

type RequestState = { requestId: string; executionState: string; replyMessageId: string | null };

async function waitForSettledRequest(path: string, headers: HeadersInit): Promise<RequestState> {
  for (let attempt = 0; attempt < 40; attempt += 1) {
    const read = await api(path, { headers });
    expect(read.status).toBe(200);
    const state = await read.json() as RequestState;
    if (state.executionState !== 'pending' && state.executionState !== 'running') return state;
    expect(state.replyMessageId).toBeNull();
    await Bun.sleep(100);
  }
  throw new Error('request did not settle in time');
}

describe('API e2e', () => {
  test('serves health with frame and CORS settings from fibe.yml', async () => {
    const res = await api('/api/health', {
      headers: { origin: 'http://example.test' },
    });
    expect(res.status).toBe(200);
    expect(await res.json()).toEqual({ status: 'ok' });
    expect(res.headers.get('access-control-allow-origin')).toBe('http://example.test');
    expect(res.headers.get('content-security-policy')).toContain(
      "frame-ancestors 'self' http://localhost:3100"
    );
  });

  test('exposes runtime UI settings from fibe.yml without auth', async () => {
    const res = await api('/api/runtime-config');
    expect(res.status).toBe(200);
    expect(await res.json()).toMatchObject({
      requestReplyLink: true,
      userAvatarUrl: 'https://example.test/user.png',
      assistantAvatarBase64: 'data:image/png;base64,ZmliZQ==',
      agentProvider: 'mock',
      agentProviderLabel: 'Mock',
      simplicate: true,
      lockChatModel: true,
      structuredOutput: false,
    });
  });

  test('requires the fibe.yml password and serves guarded defaults after login', async () => {
    expect((await api('/api/model-options')).status).toBe(401);

    const badLogin = await api('/api/auth/login', {
      method: 'POST',
      headers: { 'content-type': 'application/json' },
      body: JSON.stringify({ password: 'wrong' }),
    });
    expect(badLogin.status).toBe(401);

    const models = await authedGet('/api/model-options');
    expect(models.status).toBe(200);
    expect(await models.json()).toEqual(['e2e-small', 'e2e-large']);

    const initStatus = await authedGet('/api/init-status');
    expect(initStatus.status).toBe(200);
    expect(await initStatus.json()).toMatchObject({
      systemPrompt: 'E2E system prompt from fibe.yml',
    });
  });

  test('applies sync defaults and command settings from fibe.yml at runtime', async () => {
    const syncSettings = await authedGet('/api/fibe-sync-settings');
    expect(syncSettings.status).toBe(200);
    expect(await syncSettings.json()).toMatchObject({
      messages: true,
      activity: true,
      rawProviders: true,
    });

    const promoted = parseEnvOutput(await waitForPostInitOutput());
    expect(JSON.parse(promoted.PROVIDER_ARGS)).toEqual({
      sandbox: 'workspace-write',
      'approval-mode': 'never',
      'max-turns': 7,
      'max-tokens': 4096,
      temperature: 0.2,
      'dry-run': false,
      config: 'value with spaces',
      c: 'never',
      verbose: true,
      bare: true,
      label: 'value with spaces',
      retries: -3,
      p: 'blocked-prompt-value',
      'dangerously-skip-permissions': true,
      yolo: true,
      prompt: 'blocked-long-prompt-value',
      json: true,
      'output-format': 'stream-json',
    });
    expect(promoted.FIBE_CLI_VERSION).toBe('0.78.0-e2e');
    expect(JSON.parse(promoted.SKILL_TOGGLES)).toEqual({
      'example-skill.md': false,
      'fibe-planning.md': true,
    });
    expect(promoted.SYSCHECK_ENABLED).toBe('false');
    expect(JSON.parse(promoted.MCP_CONFIG_JSON)).toEqual({
      mcpServers: {
        'local-fixture': {
          command: 'node',
          args: ['fixture-server.js'],
        },
      },
    });
    expect(promoted.ASK_USER_TIMEOUT_MS).toBe('3456');
    expect(promoted.LOCK_CHAT_MODEL).toBe('true');
    expect(promoted.CORS_ORIGINS).toBe('http://localhost:3100,http://example.test');
  });

  test('passes the fibe.yml system prompt to the provider prompt boundary', async () => {
    const conversationId = `prompt-e2e-${Date.now()}`;
    const create = await authedJson('/api/conversations', 'POST', {
      id: conversationId,
      title: 'Prompt E2E',
    });
    expect([200, 201]).toContain(create.status);

    const send = await authedJson(`/api/conversations/${conversationId}/agent/send-message`, 'POST', {
      text: 'Verify prompt boundary from e2e',
    });
    expect([201, 202]).toContain(send.status);

    const assistantBody = await waitForAssistantMessage(conversationId);
    expect(assistantBody).toContain('SYSTEM_PROMPT:\nE2E system prompt from fibe.yml');
    expect(parseJsonEcho<Record<string, unknown>>(assistantBody, 'PROVIDER_ARGS_JSON')).toEqual({
      sandbox: 'workspace-write',
      'approval-mode': 'never',
      'max-turns': 7,
      'max-tokens': 4096,
      temperature: 0.2,
      'dry-run': false,
      config: 'value with spaces',
      c: 'never',
      verbose: true,
      bare: true,
      label: 'value with spaces',
      retries: -3,
      p: 'blocked-prompt-value',
      'dangerously-skip-permissions': true,
      yolo: true,
      prompt: 'blocked-long-prompt-value',
      json: true,
      'output-format': 'stream-json',
    });
    expect(parseJsonEcho<string[]>(assistantBody, 'PROVIDER_CLI_TOKENS_JSON')).toEqual([
      '--sandbox',
      'workspace-write',
      '--approval-mode',
      'never',
      '--max-turns',
      '7',
      '--max-tokens',
      '4096',
      '--temperature',
      '0.2',
      '--dry-run',
      'false',
      '--config',
      'value with spaces',
      '-c',
      'never',
      '--verbose',
      '--bare',
      '--label',
      'value with spaces',
      '--retries',
      '-3',
    ]);
    expect(assistantBody).toContain('PROMPT:');
    expect(assistantBody).toContain('Verify prompt boundary from e2e');
  });

  test('reads the exact saved reply and preserves the filtered send conflict', async () => {
    const conversationId = `reply-e2e-${randomUUID()}`;
    const requestId = randomUUID();
    const token = await login();
    const headers = { authorization: `Bearer ${token}` };
    const post = (path: string, body: unknown) =>
      api(path, {
        method: 'POST',
        headers: { ...headers, 'content-type': 'application/json' },
        body: JSON.stringify(body),
      });
    const create = await post('/api/conversations', { id: conversationId, title: 'Linked reply E2E' });
    expect(create.status).toBe(201);
    const scope = await api(`/api/agent/status?deliveryScope=true&conversationId=${conversationId}`, { headers });
    expect(scope.status).toBe(200);
    const { deliveryScope } = await scope.json() as { deliveryScope: { storeGeneration: string } };
    expect(deliveryScope).toEqual({ accepted: true, conversationId, storeGeneration: expect.any(String) });

    const { storeGeneration } = deliveryScope;
    const conversationPath = `/api/conversations/${conversationId}`;
    const sendPath = `${conversationPath}/agent/send-message`;
    const payload = { text: 'Verify the saved reply link', requestId, storeGeneration };
    const send = await post(sendPath, payload);
    expect(send.status).toBe(201);
    expect(await send.json()).toMatchObject({ accepted: true, messageId: requestId, resolution: 'started' });

    const statePath = `${conversationPath}/requests/${requestId}?storeGeneration=${storeGeneration}`;
    const state = await waitForSettledRequest(statePath, headers);
    expect(state).toEqual({ requestId, executionState: 'completed', replyMessageId: expect.any(String) });

    const history = await api(`${conversationPath}/messages`, { headers });
    expect(history.status).toBe(200);
    const messages = await history.json() as Array<{ id: string; role: string; body: string; requestId?: string }>;
    const reply = messages.find((message) => message.id === state.replyMessageId);
    expect(reply).toMatchObject({ role: 'assistant', requestId, body: expect.stringContaining(payload.text) });
    expect(reply).not.toHaveProperty('replyRequestId');

    const conflict = await post(sendPath, { ...payload, text: 'Attempt to reuse the request ID' });
    expect(conflict.status).toBe(409);
    expect(await conflict.json()).toEqual({
      statusCode: 409, message: 'Unknown error', error: 'ConflictException',
    });
  });

  test('uploads and downloads a scoped attachment and preserves its history metadata', async () => {
    const conversationId = `upload-e2e-${randomUUID()}`;
    const token = await login();
    const headers = { authorization: `Bearer ${token}` };
    const conversationPath = `/api/conversations/${conversationId}`;
    const sendPath = `${conversationPath}/agent/send-message`;
    const query = `?conversationId=${conversationId}`;
    const content = 'Attachment-only test input';
    const form = new FormData();
    form.set('file', new Blob([content], { type: 'text/plain' }), 'My notes.txt');
    const create = await authedJson('/api/conversations', 'POST', { id: conversationId, title: 'Uploads E2E' });
    expect(create.status).toBe(201);

    const upload = await api(`/api/uploads${query}`, { method: 'POST', headers, body: form });
    expect(upload.status).toBe(201);
    const { filename, ...metadata } = await upload.json() as { filename: string };
    expect(filename).toEqual(expect.any(String));
    expect(metadata).toEqual({
      storedFilename: filename, originalFilename: 'My notes.txt',
      mediaType: 'text/plain', size: content.length, kind: 'document',
    });

    const downloadPath = `/api/uploads/${encodeURIComponent(filename)}${query}`;
    expect((await api(downloadPath)).status).toBe(401);
    const download = await api(downloadPath, { headers });
    expect(download.status).toBe(200);
    expect(download.headers.get('content-disposition')).toBe(`inline; filename="${filename}"`);
    expect(await download.text()).toBe(content);

    for (const [body, message] of [
      [{}, 'text is required and must be non-empty'],
      [{ attachmentFilenames: ['missing.txt'] }, 'Uploaded file not found'],
      [{ images: ['data:application/pdf;base64,ZmliZQ=='] }, 'Uploaded file not found'],
      [{ text: 'Extract', responseFormat: { type: 'json_schema', schema: { type: 'string' } } },
        'schema must be a JSON Schema with type: object'],
    ] as const) {
      const rejected = await authedJson(sendPath, 'POST', body);
      expect(rejected.status).toBe(400);
      expect(await rejected.json()).toEqual({ statusCode: 400, message, error: 'BadRequestException' });
    }

    const sent = await authedJson(sendPath, 'POST', { attachmentFilenames: [filename] });
    expect(sent.status).toBe(201);
    const { messageId } = await sent.json() as { messageId: string };
    for (const path of [`${conversationPath}/messages`, `/api/messages${query}`]) {
      const history = await api(path, { headers });
      expect(history.status).toBe(200);
      expect(await history.json()).toContainEqual(expect.objectContaining({
        id: messageId, role: 'user', body: '', attachmentFilenames: [filename], attachments: [metadata],
      }));
    }
  });

  test('exports the default linked reply and retires its delivery scope on privacy deletion', async () => {
    const token = await login();
    const headers = { authorization: `Bearer ${token}` };
    const conversationId = 'default';
    const statusPath = `/api/agent/status?deliveryScope=true&conversationId=${conversationId}`;
    const status = await api(statusPath, { headers });
    expect(status.status).toBe(200);
    const { deliveryScope } = await status.json() as { deliveryScope: { storeGeneration: string } };
    const { storeGeneration } = deliveryScope;
    expect(deliveryScope).toEqual({ accepted: true, conversationId, storeGeneration: expect.any(String) });

    const requestId = randomUUID();
    const text = 'Reply for privacy export';
    const payload = { conversationId, requestId, storeGeneration, text };
    const sendPath = '/api/agent/send-message';
    const send = await authedJson(sendPath, 'POST', payload);
    expect(send.status).toBe(202);
    expect(await send.json()).toMatchObject({ accepted: true, messageId: requestId, conversationId, resolution: 'started' });

    const statePath = `/api/conversations/default/requests/${requestId}?storeGeneration=${storeGeneration}`;
    const state = await waitForSettledRequest(statePath, headers);
    expect(state).toEqual({ requestId, executionState: 'completed', replyMessageId: expect.any(String) });
    const replay = await authedJson(sendPath, 'POST', payload);
    expect(replay.status).toBe(202);
    expect(await replay.json()).toMatchObject({
      accepted: true, messageId: requestId, conversationId, resolution: 'started', executionState: 'completed',
    });

    const history = await api('/api/messages', { headers });
    expect(history.status).toBe(200);
    const rows = await history.json() as Array<{ id: string; role: string }>;
    expect(rows.filter(row => row.role === 'user')).toHaveLength(1);
    const reply = rows.find(row => row.id === state.replyMessageId);
    expect(reply).toMatchObject({ role: 'assistant', requestId, body: expect.stringContaining(text) });
    const exported = await api('/api/data-privacy/export', { headers });
    expect(exported.status).toBe(200);
    expect(exported.headers.get('content-disposition')).toBe('attachment; filename="fibe_agent_data_export.json"');
    expect(await exported.json()).toMatchObject({
      messages: expect.arrayContaining([expect.objectContaining({ id: state.replyMessageId, requestId, role: 'assistant' })]),
      activities: expect.any(Array), model: expect.any(String), effort: expect.any(String),
      exported_at: expect.any(String), agent_id: 'e2e-defaults',
    });

    const erased = await api('/api/data-privacy', { method: 'DELETE', headers });
    expect(erased.status).toBe(200);
    expect(await erased.json()).toEqual({ success: true, message: 'Data deleted successfully' });
    const stale = await api(statePath, { headers });
    expect(stale.status).toBe(404);
    expect(await stale.json()).toEqual({ statusCode: 404, message: 'Request not found', error: 'NotFoundException' });
    const current = await api(statusPath, { headers });
    expect(current.status).toBe(200);
    const next = await current.json() as { deliveryScope: { storeGeneration: string } };
    expect(next.deliveryScope).toEqual({ accepted: true, conversationId, storeGeneration: expect.any(String) });
    expect(next.deliveryScope.storeGeneration).not.toBe(storeGeneration);
  });

  test('returns the existing Stop and queue receipts and distinguishes missing from stale prompts', async () => {
    const conversationId = `controls-e2e-${randomUUID()}`;
    const conversationPath = `/api/conversations/${conversationId}`;
    const token = await login();
    const headers = { authorization: `Bearer ${token}` };
    const post = (path: string, body: unknown) => api(path, {
      method: 'POST', headers: { ...headers, 'content-type': 'application/json' }, body: JSON.stringify(body),
    });
    const promptPath = `${conversationPath}/prompts/${randomUUID()}/answer`;
    const missing = await post(promptPath, { confirmed: true });
    expect(missing.status).toBe(404);
    expect(await missing.json()).toEqual({ statusCode: 404, message: 'Conversation not found', error: 'NotFoundException' });
    const create = await post('/api/conversations', { id: conversationId, title: 'Controls E2E' });
    expect(create.status).toBe(201);
    const stale = await post(promptPath, { confirmed: true });
    expect(stale.status).toBe(409);
    expect(await stale.json()).toEqual({ error: 'stale_prompt' });

    for (const [path, body] of [
      [`${conversationPath}/agent/interrupt`, {}], ['/api/agent/interrupt', { conversationId }],
    ] as const) {
      const response = await post(path, body);
      expect(response.status).toBe(202);
      expect(await response.json()).toMatchObject({ accepted: false, action: 'interrupt', conversationId, interrupted: false });
    }
    const removed = await api(`${conversationPath}/queue/${randomUUID()}`, { method: 'DELETE', headers });
    expect(removed.status).toBe(200);
    expect(await removed.json()).toEqual({ accepted: true, removed: false });
  });

  test('keeps live stream and activity events on a socket that skips the activity snapshot', async () => {
    const conversationId = `stream-e2e-${randomUUID()}`;
    const conversationPath = `/api/conversations/${conversationId}`;
    const token = await login();
    const headers = { authorization: `Bearer ${token}` };
    const create = await authedJson('/api/conversations', 'POST', { id: conversationId, title: 'Stream E2E' });
    expect(create.status).toBe(201);
    const url = new URL('/ws', API_BASE_URL);
    url.protocol = 'ws:';
    url.search = new URLSearchParams({ token, conversation_id: conversationId, activity: 'none' }).toString();
    const socket = new WebSocket(url);
    const events: Array<{ type: string; revision?: number; streamId?: string }> = [];
    socket.addEventListener('message', ({ data }) => events.push(JSON.parse(String(data))));
    const waitForEvent = async (type: string) => {
      for (let attempt = 0; attempt < 100; attempt += 1) {
        const event = events.find(candidate => candidate.type === type);
        if (event) return event;
        await Bun.sleep(50);
      }
      throw new Error(`WebSocket did not send ${type}`);
    };

    try {
      expect(await waitForEvent('conversation_id')).toMatchObject({ conversationId });
      const live = await api(`${conversationPath}/live`, { headers });
      expect(live.status).toBe(200);
      const initial = await live.json() as { streamId: string; revision: number };
      expect(initial).toEqual({
        conversationId, streamId: expect.any(String), revision: 0, isProcessing: false,
        streamText: '', structuredOutput: false, currentActivityId: null, queuedTurns: 0,
        queue: [], startedAt: null, finishedAt: null, pendingPrompts: [],
      });
      const sent = await authedJson(`${conversationPath}/agent/send-message`, 'POST', { text: 'Stream over a socket' });
      expect(sent.status).toBe(201);
      const { messageId } = await sent.json() as { messageId: string };
      const end = await waitForEvent('stream_end');
      expect(await waitForEvent('message')).toMatchObject({ id: messageId, role: 'user' });
      const appended = await waitForEvent('activity_appended') as { entry?: { id: string } };
      expect(appended.entry?.id).toEqual(expect.any(String));
      socket.send(JSON.stringify({ action: 'submit_story', story: [{
        id: randomUUID(), type: 'step', message: 'Client activity story', timestamp: new Date().toISOString(),
      }] }));
      expect(await waitForEvent('activity_updated')).toMatchObject({ entry: { id: appended.entry?.id } });
      expect(events.some(event => event.type === 'activity_snapshot')).toBe(false);

      const stream = events.filter(event => ['stream_start', 'stream_chunk', 'stream_end'].includes(event.type));
      expect(stream.length).toBeGreaterThan(2);
      expect(stream[0].type).toBe('stream_start');
      expect(stream.slice(1, -1).every(event => event.type === 'stream_chunk')).toBe(true);
      expect(stream.at(-1)?.type).toBe('stream_end');
      let revision = initial.revision;
      for (const event of stream) {
        expect(event).toMatchObject({ streamId: initial.streamId, structuredOutput: false });
        expect(event.revision).toBeGreaterThan(revision);
        expect(event).not.toHaveProperty('requestId');
        expect(event).not.toHaveProperty('replyMessageId');
        revision = event.revision ?? revision;
      }
      const updated = await api(`${conversationPath}/live`, { headers });
      expect(updated.status).toBe(200);
      expect(await updated.json()).toMatchObject({ streamId: initial.streamId, revision: end.revision, pendingPrompts: [] });
    } finally {
      socket.close();
    }
  });
});
