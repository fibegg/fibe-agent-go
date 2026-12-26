import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { apiRequest } from '../api-url';
import { ModelPreview } from './model-preview';

vi.mock('../api-url', () => ({ apiRequest: vi.fn() }));
vi.mock('./ModelPreview.html?raw', () => ({ default: '<html>__FIBE_MODEL__</html>' }));

const file = { kind: 'document' as const, originalFilename: 'test.glb', storedFilename: 'test.glb' };

describe('ModelPreview', () => {
  const post = vi.fn();
  beforeEach(() => {
    post.mockClear();
    vi.spyOn(HTMLIFrameElement.prototype, 'contentWindow', 'get')
      .mockReturnValue({ postMessage: post } as unknown as Window);
  });
  afterEach(() => { vi.restoreAllMocks(); });

  it.each([undefined, '1'])('cancels a stream that exceeds the limit with a %s length header', async (length) => {
    const cancel = vi.fn();
    const chunk = new Uint8Array(1024 * 1024);
    let remaining = 20;
    const stream = new ReadableStream({
      pull(controller) {
        if (remaining > 0) controller.enqueue(chunk);
        else if (remaining === 0) controller.enqueue(new Uint8Array([1]));
        else if (remaining < -1) controller.close();
        else controller.enqueue(new Uint8Array([2]));
        remaining--;
      },
      cancel,
    });
    const headers = length ? { 'Content-Length': length } : undefined;
    vi.mocked(apiRequest)
      .mockResolvedValueOnce(new Response(stream, { headers }))
      .mockResolvedValueOnce(new Response(new Uint8Array([1, 2, 3])));
    render(<ModelPreview file={file} />);
    const retry = await screen.findByRole('button', { name: 'Retry preview' });
    expect(screen.queryByTitle(file.originalFilename)).toBeNull();
    expect(cancel).toHaveBeenCalledOnce();
    fireEvent.click(retry);
    const frame = await screen.findByTitle(file.originalFilename) as HTMLIFrameElement;
    fireEvent.load(frame);
    fireEvent.load(frame);
    expect(post).toHaveBeenCalledOnce();
    expect(Array.from(new Uint8Array(post.mock.calls[0][0]))).toEqual([1, 2, 3]);
  });

  it('checks declared lengths before reading and accepts the exact streamed limit', async () => {
    const cancel = vi.fn();
    const limit = 20 * 1024 * 1024;
    const excessive = new Response(new ReadableStream({ cancel }), { headers: { 'Content-Length': String(limit + 1) } });
    vi.mocked(apiRequest).mockResolvedValueOnce(excessive)
      .mockResolvedValueOnce(new Response(new Uint8Array(limit)));
    const originalFilename = 'x'.repeat(99) + '𐐀.glb';
    render(<ModelPreview file={{ ...file, originalFilename }} />);
    fireEvent.click(await screen.findByRole('button', { name: 'Retry preview' }));
    expect(cancel).toHaveBeenCalledOnce();
    const frame = await screen.findByTitle(originalFilename);
    expect(frame.getAttribute('name')).toBe('x'.repeat(99) + '𐐀');
    fireEvent.load(frame);
    expect(post).toHaveBeenCalledOnce();
    expect(post.mock.calls[0][0].byteLength).toBe(limit);
  });

  it('never sends bytes from a superseded request into a replacement conversation', async () => {
    let finish!: (response: Response) => void;
    vi.mocked(apiRequest).mockReturnValueOnce(new Promise((resolve) => { finish = resolve; }))
      .mockResolvedValueOnce(new Response(new Uint8Array([2])));
    const view = render(<ModelPreview file={file} conversationId="first" />);
    const signal = vi.mocked(apiRequest).mock.calls.at(-1)?.[1]?.signal;
    view.rerender(<ModelPreview file={file} conversationId="second" />);
    expect(signal?.aborted).toBe(true);
    const frame = await screen.findByTitle(file.originalFilename) as HTMLIFrameElement;
    finish(new Response(new Uint8Array([1])));
    await waitFor(() => expect(frame.isConnected).toBe(true));
    fireEvent.load(frame);
    expect(post).toHaveBeenCalledOnce();
    expect(Array.from(new Uint8Array(post.mock.calls[0][0]))).toEqual([2]);
  });
});
