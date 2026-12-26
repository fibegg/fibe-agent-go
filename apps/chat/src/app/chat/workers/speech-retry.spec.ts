import { afterEach, expect, it, vi } from 'vitest';

const pipeline = vi.hoisted(() => vi.fn());
vi.mock('@huggingface/transformers', () => ({ pipeline, env: {} }));

afterEach(() => {
  vi.restoreAllMocks();
  vi.clearAllMocks();
});

it.each(['transcribe', 'speak'])('retries a rejected %s pipeline on the next request', async (type) => {
  const events = vi.spyOn(globalThis, 'addEventListener').mockImplementation(() => undefined);
  const post = vi.spyOn(globalThis, 'postMessage').mockImplementation(() => undefined);
  pipeline.mockRejectedValueOnce(new Error('offline')).mockResolvedValueOnce(
    async () => ({ audio: new Float32Array(4), sampling_rate: 16000, text: 'sample' }),
  );
  if (type === 'transcribe') await import('./stt.worker');
  else await import('./tts.worker');
  const handler = events.mock.calls.find(([key]) => key === 'message')![1] as EventListener;
  const request = (id: string) => handler(new MessageEvent('message', {
    data: { type, id, audio: new Float32Array(4), text: 'sample' },
  }));
  await request('1');
  expect(post).toHaveBeenCalledWith(expect.objectContaining({ type: 'error', id: '1' }));
  await request('2');
  expect(post).toHaveBeenCalledWith(expect.objectContaining({ type: 'complete', id: '2' }));
  expect(pipeline).toHaveBeenCalledTimes(2);
});
