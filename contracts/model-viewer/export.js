import { GIFEncoder, quantize, applyPalette } from 'gifenc';
import { Muxer as Mp4, ArrayBufferTarget as Mp4Buffer } from 'mp4-muxer';
import { Muxer as WebM, ArrayBufferTarget as WebMBuffer } from 'webm-muxer';

const limit = 24 * 1024 * 1024;
const seconds = 6;
const tick = () => new Promise(resolve => setTimeout(resolve, 0));
const toBlob = (canvas, type, quality) => new Promise((resolve, reject) =>
  canvas.toBlob(blob => blob?.type === type ? resolve(blob) : reject(Error('Unsupported format')), type, quality));

function gifWriter(width, height) {
  const gif = GIFEncoder();
  return {
    fps: 12,
    write(ctx, index) {
      const {data} = ctx.getImageData(0, 0, width, height);
      const palette = quantize(data, 256, {format: 'rgb444'});
      // GIF stores centiseconds. Alternate 80 and 90 ms for exactly six seconds.
      const delay = 10 * (Math.round((index + 1) * 100 / 12) - Math.round(index * 100 / 12));
      gif.writeFrame(applyPalette(data, palette, 'rgb444'), width, height, {palette, delay, repeat: 0});
      if (gif.bytesView().length > limit) throw Error('Too large');
    },
    finish() {
      gif.finish();
      return new Blob([gif.bytesView()], {type: 'image/gif'});
    },
  };
}

async function mp4Writer(width, height) {
  if (!globalThis.VideoEncoder || !globalThis.VideoFrame) return null;
  const fps = 24;
  const config = {
    codec: 'avc1.42001f', width, height, framerate: fps, bitrate: 3000000,
    latencyMode: 'realtime', avc: {format: 'avc'},
  };
  if (!(await VideoEncoder.isConfigSupported(config)).supported) return null;
  const target = new Mp4Buffer();
  const muxer = new Mp4({target, video: {codec: 'avc', width, height, frameRate: fps}, fastStart: 'in-memory'});
  let failure, written = 0, size = 0;
  const encoder = new VideoEncoder({
    output(chunk, meta) {
      if (failure) return;
      try {
        size += chunk.byteLength;
        if (size > limit) throw Error('Too large');
        muxer.addVideoChunk(chunk, meta);
        written++;
      } catch (error) { failure = error; }
    },
    error(error) { failure = error; },
  });
  const time = i => Math.round(i * 1000000 / fps);
  try {
    encoder.configure(config);
  } catch (error) {
    if (encoder.state !== 'closed') encoder.close();
    throw error;
  }
  return {
    fps,
    async write(ctx, i) {
      if (failure) throw failure;
      const frame = new VideoFrame(ctx.canvas, {timestamp: time(i), duration: time(i + 1) - time(i)});
      try { encoder.encode(frame, {keyFrame: i % (2 * fps) === 0}); }
      finally { frame.close(); }
      // Never let a slow phone accumulate an entire turn of raw frames.
      if (encoder.encodeQueueSize >= 4) await encoder.flush();
    },
    async finish() {
      await encoder.flush();
      if (failure || written !== seconds * fps) throw failure ?? Error('Missing frames');
      muxer.finalize();
      return new Blob([target.buffer], {type: 'video/mp4'});
    },
    close() { if (encoder.state !== 'closed') encoder.close(); },
  };
}

// Catalyst may expose neither WebCodecs nor canvas WebP. Stream one lossless
// frame at a time to the app and leave the completed MP4 on the native side.
const nativeMovie = Symbol('native movie');
async function appleMovie(bridge, width, height, encode, signal) {
  const post = async message => {
    if (await bridge.postMessage(message) !== 'ok') throw Error('Export refused');
  };
  try {
    await post(`begin:${width}:${height}`);
    return await encode({
      fps: 24,
      async write(ctx) {
        // Canvas can supply base64 directly. Avoid a JS byte-by-byte copy of
        // every frame and keep the same 48 KiB decoded chunk limit as save().
        const url = ctx.canvas.toDataURL('image/png');
        const prefix = 'data:image/png;base64,';
        if (!url.startsWith(prefix)) throw Error('Missing frame');
        const padding = url.endsWith('==') ? 2 : url.endsWith('=') ? 1 : 0;
        await post('png:' + ((url.length - prefix.length) * 3 / 4 - padding));
        for (let i = prefix.length; i < url.length; i += 65536) {
          signal.throwIfAborted();
          await post(url.slice(i, i + 65536));
        }
      },
      finish() {
        signal.throwIfAborted();
        return nativeMovie;
      },
    });
  } catch (error) {
    await post('cancel');
    throw error;
  }
}

// A browser without an AVC encoder can still supply an intra-coded VP8 frame
// through its WebP encoder. Mux the frames at fixed timestamps, independent of GPU speed.
function webmWriter(width, height) {
  const fps = 24;
  const target = new WebMBuffer();
  const muxer = new WebM({target, video: {codec: 'V_VP8', width, height, frameRate: fps}});
  let size = 0;
  return {
    fps,
    async write(ctx, i) {
      const data = await (await toBlob(ctx.canvas, 'image/webp', .82)).arrayBuffer();
      const view = new DataView(data);
      for (let offset = 12; offset + 8 <= data.byteLength;) {
        const length = view.getUint32(offset + 4, true);
        if (view.getUint32(offset) === 0x56503820) { // VP8 followed by a space
          size += length;
          if (size > limit) throw Error('Too large');
          muxer.addVideoChunkRaw(new Uint8Array(data, offset + 8, length), 'key', Math.round(i*1000000/fps));
          return;
        }
        offset += 8 + length + (length % 2);
      }
      throw Error('Missing VP8 frame');
    },
    finish() {
      muxer.finalize();
      return new Blob([target.buffer], {type: 'video/webm'});
    },
  };
}

export async function capture(kind, {renderer, camera, scene, controls, stage, progress, signal, native}) {
  const picture = kind === 'picture';
  const animation = kind === 'gif';
  const {clientWidth: w, clientHeight: h} = stage;
  if (!w || !h) throw Error('Hidden');
  const scale = (picture ? 1600 : animation ? 480 : 960) / Math.max(w, h);
  const surface = document.createElement('canvas');
  const width = surface.width = Math.max(2, 2 * Math.round(w * scale / 2));
  const height = surface.height = Math.max(2, 2 * Math.round(h * scale / 2));
  const ctx = surface.getContext('2d', {alpha: false, willReadFrequently: animation});
  const dark = matchMedia('(prefers-color-scheme: dark)').matches;
  const bg = ctx.createRadialGradient(width*.48, height*.38, 0, width*.48, height*.38, Math.max(width,height)*.81);
  bg.addColorStop(0, dark ? '#505964' : '#fbfcfd');
  bg.addColorStop(1, dark ? '#292e35' : '#e5e9ec');
  const orbit = camera.clone();
  const start = camera.position.clone().sub(controls.target);
  const axis = camera.up.clone().normalize();
  const ratio = renderer.getPixelRatio();
  const canvas = renderer.domElement;
  const draw = fraction => {
    signal.throwIfAborted();
    if (renderer.getContext().isContextLost()) throw Error('Lost graphics context');
    orbit.position.copy(start).applyAxisAngle(axis, fraction * 2 * Math.PI).add(controls.target);
    orbit.lookAt(controls.target);
    renderer.render(scene, orbit);
    ctx.fillStyle = bg;
    ctx.fillRect(0, 0, width, height);
    ctx.drawImage(canvas, 0, 0);
  };
  const encode = async writer => {
    try {
      const count = seconds * writer.fps;
      for (let i = 0; i < count; i++) {
        draw(i/count);
        await writer.write(ctx, i);
        progress((i+1)/count);
        await tick();
      }
      return await writer.finish();
    } finally { writer.close?.(); }
  };
  try {
    renderer.setDrawingBufferSize(width, height, 1);
    if (picture) {
      draw(0);
      return await toBlob(surface, 'image/png');
    }
    if (animation) return await encode(gifWriter(width, height));
    try {
      const mp4 = await mp4Writer(width, height);
      if (mp4) return await encode(mp4);
    } catch (error) {
      signal.throwIfAborted();
      console.warn('MP4 encoding unavailable', error);
    }
    const bridge = native && globalThis.webkit?.messageHandlers?.fibeVideo;
    if (bridge) return await appleMovie(bridge, width, height, encode, signal);
    return await encode(webmWriter(width, height));
  } finally {
    renderer.setDrawingBufferSize(w, h, ratio);
    renderer.render(scene, camera);
    surface.width = surface.height = 0;
  }
}

// Only a port transferred by the Android host is accepted. A web iframe
// always uses a browser download, never a native message.
let port;
export function connectAndroid(event) {
  if (event.data !== 'fibe-export' || !event.ports[0] || port) return;
  port = event.ports[0];
}

function send(message) {
  const apple = globalThis.webkit?.messageHandlers?.fibeExport;
  if (apple) return apple.postMessage(message);
  return new Promise((resolve, reject) => {
    if (!port) { reject(Error('No export destination')); return; }
    // Android replies carry no id. Leave a timed-out listener in place
    // until its reply drains, so a retry cannot consume that acknowledgement.
    if (port.onmessage) { reject(Error('Export reply pending')); return; }
    const timer = setTimeout(() => reject(Error('Export timed out')), 15000);
    port.onmessage = event => {
      clearTimeout(timer);
      port.onmessage = null;
      resolve(event.data);
    };
    try {
      port.postMessage(message);
    } catch (error) {
      clearTimeout(timer);
      port.onmessage = null;
      reject(error);
    }
  });
}

export async function save(blob, native, signal) {
  if (native && blob === nativeMovie) {
    const bridge = globalThis.webkit.messageHandlers.fibeVideo;
    await bridge.postMessage(signal.aborted ? 'cancel' : 'finish');
    return;
  }
  const ext = {'image/png':'png', 'image/gif':'gif', 'video/mp4':'mp4', 'video/webm':'webm'}[blob.type];
  if (!ext || !blob.size || blob.size > limit) throw Error('Invalid export');
  signal.throwIfAborted();
  if (!native) {
    const link = document.createElement('a');
    link.download = (window.name || 'model') + '.' + ext;
    link.href = URL.createObjectURL(blob);
    document.body.append(link);
    link.click();
    link.remove();
    setTimeout(() => URL.revokeObjectURL(link.href), 30000);
    return;
  }
  // 48 KiB per chunk keeps WebView IPC bounded, including base64 overhead.
  const step = 49152;
  if (await send(ext + ':' + blob.size) !== 'ok') throw Error('Export refused');
  for (let start = 0; start < blob.size; start += step) {
    signal.throwIfAborted();
    const chunk = new Uint8Array(await blob.slice(start, start + step).arrayBuffer());
    signal.throwIfAborted();
    let binary = '';
    for (let i = 0; i < chunk.length; i += 8192) binary += String.fromCharCode(...chunk.subarray(i, i + 8192));
    if (await send(btoa(binary)) !== 'ok') throw Error('Export refused');
  }
}
