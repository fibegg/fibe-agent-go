import { act, renderHook } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { useLocalStt } from './use-local-stt';

afterEach(() => vi.unstubAllGlobals());

it('correlates simultaneous speech jobs and closes the decoder before playback', async () => {
  vi.spyOn(Date, 'now').mockReturnValue(123);
  const worker = Object.assign(new EventTarget(), {
    postMessage: vi.fn(),
    terminate: vi.fn(),
  });
  const close = vi.fn().mockResolvedValue(undefined);
  vi.stubGlobal('Worker', class { constructor() { return worker; } });
  vi.stubGlobal('AudioContext', class {
    close = close;
    decodeAudioData = vi.fn().mockResolvedValue({ getChannelData: () => new Float32Array(4) });
  });
  const { result, unmount } = renderHook(useLocalStt);
  const audio = { arrayBuffer: async () => new ArrayBuffer(8) } as Blob;
  let a!: Promise<string>;
  let b!: Promise<string>;
  await act(async () => {
    a = result.current.transcribe(audio);
    b = result.current.transcribe(audio);
  });
  const [first, second] = worker.postMessage.mock.calls.map(([job]) => job.id);
  expect(first).not.toBe(second);
  expect(close).toHaveBeenCalledTimes(2);
  const complete = (id: string, text: string) => {
    worker.dispatchEvent(new MessageEvent('message', { data: { id, text, type: 'complete' } }));
  };
  act(() => complete(second, 'second'));
  await expect(b).resolves.toBe('second');
  expect(result.current.isTranscribing).toBe(true);
  act(() => complete(first, 'first'));
  await expect(a).resolves.toBe('first');
  expect(result.current.isTranscribing).toBe(false);
  let outstanding!: Promise<string>;
  act(() => { outstanding = result.current.transcribe(audio); });
  const rejected = expect(outstanding).rejects.toMatchObject({ name: 'AbortError' });
  unmount();
  await rejected;
  expect(worker.terminate).toHaveBeenCalledTimes(1);
  expect(worker.postMessage).toHaveBeenCalledTimes(2);
  vi.restoreAllMocks();
});
