import { expect, it } from 'vitest';
import { checkGlb } from '@shared/glb';

function glbWithPaddedJpeg(width: number, count = '1') {
  const json = JSON.stringify({
    asset: { version: '2.0' },
    buffers: [{ byteLength: 32 }],
    bufferViews: [{ buffer: 0, byteLength: 32 }],
    images: [{ bufferView: 0, mimeType: 'image/jpeg' }],
    accessors: [{ count: 'rawCount' }],
    meshes: [{}], nodes: [{}], scenes: [{ nodes: [0] }],
  }).replace('"rawCount"', count);
  const doc = new TextEncoder().encode(json.padEnd(Math.ceil(json.length / 4) * 4));
  const data = new Uint8Array(20 + doc.length + 8 + 32);
  const view = new DataView(data.buffer);
  [0x46546c67, 2, data.length, doc.length, 0x4e4f534a].forEach((word, i) => {
    view.setUint32(i * 4, word, true);
  });
  data.set(doc, 20);
  view.setUint32(20 + doc.length, 32, true);
  view.setUint32(24 + doc.length, 0x004e4942, true);
  data.set([
    0xff, 0xd8, 0xff, 0xff, 0xe0, 0, 4, 0, 0, 0xff, 1, 0xff, 0xd1,
    0xff, 0xff, 0xc0, 0, 11, 8, 0, 24, width >> 8, width & 255, 1, 1, 17, 0, 0xff, 0xd9,
  ], 28 + doc.length);
  return data;
}

it('reads JPEG marker fill and standalone markers within the GLB image bounds', () => {
  checkGlb(glbWithPaddedJpeg(32));
  checkGlb(glbWithPaddedJpeg(4096));
  expect(() => checkGlb(glbWithPaddedJpeg(4097))).toThrow();
  const truncated = glbWithPaddedJpeg(32);
  truncated[truncated.length - 32 + 17] = 30;
  expect(() => checkGlb(truncated)).toThrow();
});

it.each(['3', '3.0', '3e0', '6000000.0'])('accepts integer accessor count %s', value => {
  checkGlb(glbWithPaddedJpeg(32, value));
});

it.each(['3.5', '6000001', '-1', '0', 'null', '"3"'])('rejects invalid accessor count %s', value => {
  expect(() => checkGlb(glbWithPaddedJpeg(32, value))).toThrow();
});
