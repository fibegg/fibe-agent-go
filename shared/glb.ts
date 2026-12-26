/** Conservative admission for inline previews, shared by the runtime and offline renderer. */
export function checkGlb(bytes: Uint8Array) {
  function requireValid(condition: unknown): asserts condition {
    if (!condition) throw new Error('Expected a self-contained GLB 2.0 within preview limits');
  }
  requireValid(bytes.length >= 32 && bytes.length <= 20 * 1024 * 1024);
  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
  const u32 = (offset: number) => view.getUint32(offset, true);
  requireValid(u32(0) === 0x46546c67 && u32(4) === 2 && u32(8) === bytes.length && u32(16) === 0x4e4f534a);
  const jsonEnd = 20 + u32(12);
  requireValid(jsonEnd % 4 === 0 && jsonEnd + 8 <= bytes.length && u32(jsonEnd + 4) === 0x004e4942 &&
    jsonEnd + 8 + u32(jsonEnd) === bytes.length);
  const model = JSON.parse(new TextDecoder().decode(bytes.subarray(20, jsonEnd)));
  requireValid(model.asset?.version === '2.0' && model.buffers?.length === 1 &&
    model.buffers[0].uri === undefined && model.buffers[0].byteLength <= u32(jsonEnd));
  requireValid(!model.extensionsRequired?.length && !(model.extensionsUsed ?? []).some((name: string) =>
    /compression|basisu|instancing|webp/i.test(name)));
  const seen = new Set<number>();
  let total = 0;
  for (const accessor of model.accessors ?? []) {
    requireValid(Number.isSafeInteger(accessor.count) && accessor.count > 0 && !accessor.sparse);
    total += accessor.count;
  }
  requireValid(total <= 6000000 && model.nodes?.length <= 4096 && model.meshes?.length > 0);
  let pixels = 0;
  for (const image of model.images ?? []) {
    const block = model.bufferViews?.[image.bufferView];
    requireValid(image.uri === undefined && block && block.buffer === 0);
    const start = jsonEnd + 8 + (block.byteOffset ?? 0);
    const end = start + block.byteLength;
    requireValid(Number.isSafeInteger(start) && Number.isSafeInteger(end) &&
      start >= jsonEnd + 8 && end <= bytes.length && block.byteLength >= 24);
    let width = 0, height = 0;
    if (image.mimeType === 'image/png' && view.getUint32(start) === 0x89504e47) {
      width = view.getUint32(start + 16);
      height = view.getUint32(start + 20);
    } else if (image.mimeType === 'image/jpeg' && view.getUint16(start) === 0xffd8) {
      for (let pos = start + 2; pos < end && bytes[pos] === 255;) {
        while (pos < end && bytes[pos] === 255) pos++;
        requireValid(pos < end);
        const marker = bytes[pos++];
        if (marker === 1 || (marker >= 0xd0 && marker <= 0xd7)) continue;
        requireValid(marker !== 0 && marker !== 0xd8 && marker !== 0xd9 && marker !== 0xda && pos + 2 <= end);
        const length = view.getUint16(pos);
        requireValid(length >= 2 && length <= end - pos);
        if (marker >= 0xc0 && marker <= 0xc3) {
          requireValid(length >= 8);
          height = view.getUint16(pos + 3);
          width = view.getUint16(pos + 5);
          break;
        }
        pos += length;
      }
    }
    pixels += width * height;
    requireValid(width > 0 && height > 0 && width <= 4096 && height <= 4096 && pixels <= 16777216);
  }
  // Reject cyclic or exponentially repeated node hierarchies before loading.
  function visit(index: number, depth: number) {
    requireValid(Number.isInteger(index) && model.nodes[index] && !seen.has(index) && depth < 128);
    seen.add(index);
    for (const child of model.nodes[index].children ?? []) visit(child, depth + 1);
  }
  requireValid(model.scenes?.length > 0 && model.scenes.length <= 16);
  for (const scene of model.scenes) {
    seen.clear();
    for (const root of scene.nodes ?? []) visit(root, 0);
  }
}
