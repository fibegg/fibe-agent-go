import { act, renderHook } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { useLocalTts } from './use-local-tts';

afterEach(() => vi.unstubAllGlobals());

it('retires old worker replies, pending context resumes and active playback', async () => {
  class FakeWorker extends EventTarget {
    postMessage = vi.fn();
    terminate = vi.fn();
    complete(index: number) {
      this.dispatchEvent(new MessageEvent('message', { data: {
        id: this.postMessage.mock.calls[index][0].id,
        type: 'complete',
        audio: new Float32Array(2),
        sampling_rate: 16000,
      } }));
    }
  }
  const worker = new FakeWorker();
  const source = { start: vi.fn(), stop: vi.fn(), connect: vi.fn(), disconnect: vi.fn() };
  let release!: () => void;
  const gate = new Promise<void>((resolve) => { release = resolve; });
  const close = vi.fn().mockResolvedValue(undefined);
  vi.stubGlobal('Worker', class { constructor() { return worker; } });
  vi.stubGlobal('AudioContext', class {
    state = 'suspended';
    resume = () => gate;
    createBuffer = () => ({ copyToChannel: vi.fn() });
    createBufferSource = () => source;
    close = close;
  });
  const { result, unmount } = renderHook(useLocalTts);
  let first!: Promise<void>;
  let second!: Promise<void>;
  act(() => {
    first = result.current.speak('first');
    second = result.current.speak('second');
    worker.complete(0);
    worker.complete(1);
    result.current.stop();
    release();
  });
  await Promise.all([first, second]);
  expect(source.start).not.toHaveBeenCalled();
  expect(result.current.isSpeaking).toBe(false);
  let last!: Promise<void>;
  await act(async () => {
    last = result.current.speak('last');
    worker.complete(2);
  });
  expect(source.start).toHaveBeenCalledTimes(1);
  unmount();
  await last;
  expect(source.stop).toHaveBeenCalledTimes(1);
  expect(source.disconnect).toHaveBeenCalledTimes(1);
  expect(worker.terminate).toHaveBeenCalledTimes(1);
  expect(close).toHaveBeenCalledTimes(1);
});
