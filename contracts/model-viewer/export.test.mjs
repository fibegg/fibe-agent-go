import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { test } from 'node:test';
import { chromium } from 'playwright';

function triangle() {
  const descriptor = JSON.stringify({
    asset: {version:'2.0'}, buffers:[{byteLength:36}],
    bufferViews:[{buffer:0,byteLength:36}],
    accessors:[{bufferView:0,componentType:5126,count:3,type:'VEC3',min:[0,0,0],max:[1,1,0]}],
    meshes:[{primitives:[{attributes:{POSITION:0}}]}], nodes:[{mesh:0}], scenes:[{nodes:[0]}],
  });
  const json = Buffer.from(descriptor.padEnd(Math.ceil(descriptor.length/4)*4, ' '));
  const uints = values => Buffer.from(Uint32Array.from(values).buffer);
  return Buffer.concat([uints([0x46546c67,2,json.length+64,json.length,0x4e4f534a]), json,
    uints([36,0x004e4942]), Buffer.from(new Float32Array([0,0,0,1,0,0,0,1,0]).buffer)]);
}

test('sandbox exports the selected view and two turntables without network access', {timeout: 150000}, async t => {
  const browser = await chromium.launch({channel: process.env.CHROME_CHANNEL, args:['--enable-unsafe-swiftshader']});
  t.after(() => browser.close());
  const page = await browser.newPage();
  const requests = [];
  await page.route('**/*', route => {
    if (route.request().url() !== 'https://viewer.test/') {
      requests.push(route.request().url());
      return route.abort();
    }
    return route.fulfill({contentType:'text/html', body:
      '<iframe name="triangle" width="300" height="300" sandbox="allow-scripts allow-downloads"></iframe>'});
  });
  const template = await readFile(new URL('../../apps/chat/src/app/chat/ModelPreview.html', import.meta.url), 'utf8');
  await page.goto('https://viewer.test/');
  await page.evaluate(({template, bytes}) => {
    const frame = document.querySelector('iframe');
    frame.onload = () => frame.contentWindow.postMessage(bytes.buffer, '*', [bytes.buffer]);
    frame.srcdoc = template.replace('__FIBE_MODEL__', '');
  }, {template, bytes: new Uint8Array(triangle())});
  const viewer = page.frameLocator('iframe');
  const menu = viewer.getByRole('button', {name:'Export'});
  const choose = async kind => {
    await menu.click();
    await viewer.locator('[data-kind="'+kind+'"]').click();
  };
  const save = async kind => {
    const [download] = await Promise.all([page.waitForEvent('download', {timeout:45000}), choose(kind)]);
    const bytes = await readFile(await download.path());
    assert.ok(bytes.length > 128);
    return {name:download.suggestedFilename(),bytes};
  };
  await viewer.locator('#mesh').click();
  await viewer.locator('#light').click();
  const picture = await save('picture');
  assert.equal(picture.name, 'triangle.png');
  assert.equal(picture.bytes.toString('hex', 0, 8), '89504e470d0a1a0a');
  await choose('gif');
  await viewer.getByRole('button', {name:'Cancel'}).click();
  const gif = await save('gif');
  assert.equal(gif.name, 'triangle.gif');
  assert.equal(gif.bytes.toString('ascii', 0, 6), 'GIF89a');
  assert.equal(gif.bytes.at(-1), 0x3b);
  const video = await save('video');
  if (video.name === 'triangle.mp4') assert.equal(video.bytes.toString('ascii',4,8), 'ftyp');
  else {
    assert.equal(video.name, 'triangle.webm');
    assert.equal(video.bytes.toString('hex',0,4), '1a45dfa3');
  }
  assert.deepEqual((await save('picture')).bytes, picture.bytes);
  assert.deepEqual(requests, []);
});

// Exercise the generated Apple page with WebCodecs unavailable and no file download.
test('Apple streams a bounded movie, cancels after a rejected frame and can retry', {timeout: 150000}, async t => {
  const browser = await chromium.launch({channel: process.env.CHROME_CHANNEL, args:['--enable-unsafe-swiftshader']});
  t.after(() => browser.close());
  const page = await browser.newPage({viewport:{width:480,height:240}});
  const template = await readFile(new URL('../../apps/chat/src/app/chat/ModelPreview.html', import.meta.url), 'utf8');
  await page.evaluate(() => {
    Object.defineProperty(window, 'VideoEncoder', {value:undefined});
    let reject = true, remaining = 0;
    window.events = [];
    window.webkit = {messageHandlers:{fibeVideo:{async postMessage(message) {
      if (message.startsWith('begin:') || ['cancel','finish'].includes(message)) {
        events.push(message);
        remaining = 0;
      } else if (message.startsWith('png:')) {
        if (remaining) throw Error('Incomplete frame');
        remaining = Number(message.slice(4));
        if (!(remaining > 0 && remaining <= 4194304)) throw Error('Invalid size');
      } else {
        const chunk = atob(message);
        if (!remaining || chunk.length !== Math.min(49152, remaining)) throw Error('Invalid chunk');
        remaining -= chunk.length;
        if (!remaining) {
          events.push('frame');
          if (reject) {
            reject = false;
            throw Error('Encoder failed');
          }
        }
      }
      return 'ok';
    }}}};
  });
  await page.setContent(template.replace('__FIBE_MODEL__', triangle().toString('base64')));
  const exportVideo = async () => {
    await page.locator('#export').click();
    await page.locator('[data-kind="video"]').click();
    await page.locator('#meter').waitFor({state:'hidden',timeout:60000});
    return page.evaluate(() => events.splice(0));
  };
  const failed = await exportVideo();
  assert.match(failed[0], /^begin:960:\d+$/);
  assert.deepEqual(failed.slice(1), ['frame', 'cancel']);
  assert.deepEqual(await exportVideo(), [failed[0], ...Array(144).fill('frame'), 'finish']);
});
