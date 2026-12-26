import assert from 'node:assert/strict';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';
import { build } from 'esbuild';

// Bundle exactly as the viewer does, without creating a renderer or a WebView.
const bundle = await build({
  entryPoints: [fileURLToPath(new URL('./export.js', import.meta.url))],
  bundle: true, write: false, format: 'esm', target: 'es2022',
});
const moduleURL = 'data:text/javascript;base64,' + Buffer.from(bundle.outputFiles[0].contents).toString('base64');
const png = new Blob([new Uint8Array(12)], { type: 'image/png' });

test('an Android timeout cannot give its reply to a retry', async t => {
  const { connectAndroid, save } = await import(moduleURL + '#android');
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const messages = [];
  const port = { postMessage: value => messages.push(value) };
  connectAndroid({data: 'fibe-export', ports: [port]});
  const signal = new AbortController().signal;
  const first = save(png, true, signal);
  t.mock.timers.tick(15000);
  await assert.rejects(first, /timed out/);
  const retry = save(png, true, signal);
  assert.deepEqual(messages, ['png:12']);
  await assert.rejects(retry, /pending/);
  port.onmessage({data: 'ok'});
  await new Promise(resolve => setImmediate(resolve));
  assert.deepEqual(messages, ['png:12']);

  // Once the prior reply has drained, both new messages need their own replies.
  const next = save(png, true, signal);
  assert.deepEqual(messages, ['png:12', 'png:12']);
  port.onmessage({data: 'ok'});
  await new Promise(resolve => setImmediate(resolve));
  assert.deepEqual(messages, ['png:12', 'png:12', 'AAAAAAAAAAAAAAAA']);
  port.onmessage({data: 'ok'});
  await next;
});

test('abort during the last native blob read never submits the last chunk', async t => {
  const { save } = await import(moduleURL + '#apple');
  const messages = [];
  const bridge = { postMessage: async value => { messages.push(value); return 'ok'; } };
  globalThis.webkit = { messageHandlers: { fibeExport: bridge } };
  t.after(() => { delete globalThis.webkit; });
  const controller = new AbortController();
  const stopped = {
    type: 'image/png', size: 49153,
    slice(start, end) {
      return { async arrayBuffer() {
        if (start === 49152) controller.abort();
        return new ArrayBuffer(Math.min(49153, end) - start);
      }};
    },
  };
  await assert.rejects(save(stopped, true, controller.signal), { name: 'AbortError' });
  assert.equal(messages.length, 2);
  assert.equal(messages[0], 'png:49153');
  assert.equal(atob(messages[1]).length, 49152);
  await save(png, true, new AbortController().signal);
  assert.deepEqual(messages.slice(2), ['png:12', 'AAAAAAAAAAAAAAAA']);
});
