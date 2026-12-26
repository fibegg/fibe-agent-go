import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { renderHook, act } from '@testing-library/react';
import {
  getClipboardTextForContentEditablePaste,
  hasNonEmptyPlainTextOnClipboard,
  useChatAttachments,
  MAX_PENDING_TOTAL,
} from './use-chat-attachments';

vi.mock('../api-url', () => ({
  apiRequest: vi.fn(),
}));

function mockClipboard(getData: (type: string) => string) {
  return { getData } as unknown as ClipboardEvent['clipboardData'];
}

global.URL.createObjectURL = vi.fn(() => 'blob:mock-url');
global.URL.revokeObjectURL = vi.fn();

describe('getClipboardTextForContentEditablePaste', () => {
  it('returns null when clipboardData is null', () => {
    expect(getClipboardTextForContentEditablePaste(null)).toBe(null);
  });

  it('returns plain text when text/plain is non-empty', () => {
    const body = 'const x = 1\n';
    expect(
      getClipboardTextForContentEditablePaste(
        mockClipboard((t) => (t === 'text/plain' ? body : '')),
      ),
    ).toBe(body);
  });

  it('returns null when text/plain is only whitespace and html is empty', () => {
    expect(
      getClipboardTextForContentEditablePaste(
        mockClipboard((t) =>
          t === 'text/plain' ? '  \n' : t === 'text/html' ? '' : '',
        ),
      ),
    ).toBe(null);
  });

  it('returns innerText when text/plain is empty but html has a pre block', () => {
    const html = '<html><body><pre>line1\nline2</pre></body></html>';
    expect(
      getClipboardTextForContentEditablePaste(
        mockClipboard((t) =>
          t === 'text/plain' ? '' : t === 'text/html' ? html : '',
        ),
      ),
    ).toBe('line1\nline2');
  });

  it('returns null when html is only an image', () => {
    const html =
      '<html><body><img src="data:image/png;base64,xx" /></body></html>';
    expect(
      getClipboardTextForContentEditablePaste(
        mockClipboard((t) =>
          t === 'text/plain' ? '' : t === 'text/html' ? html : '',
        ),
      ),
    ).toBe(null);
  });
});

describe('hasNonEmptyPlainTextOnClipboard', () => {
  it('returns false when clipboardData is null', () => {
    expect(hasNonEmptyPlainTextOnClipboard(null)).toBe(false);
  });

  it('returns true when text/plain has code from an IDE', () => {
    const body = 'function x() {\n  return 1;\n}\n';
    expect(
      hasNonEmptyPlainTextOnClipboard(
        mockClipboard((t) => (t === 'text/plain' ? body : '')),
      ),
    ).toBe(true);
  });

  it('returns true when only html provides text', () => {
    const html = '<pre>abc</pre>';
    expect(
      hasNonEmptyPlainTextOnClipboard(
        mockClipboard((t) =>
          t === 'text/plain' ? '' : t === 'text/html' ? html : '',
        ),
      ),
    ).toBe(true);
  });
});

describe('useChatAttachments', () => {
  beforeEach(() => vi.clearAllMocks());

  it.each([
    { documents: 5, files: ['a.txt', 'b.txt', 'one.png', 'two.png'], sent: ['one.png', 'two.png'] },
    { documents: 5, files: ['one.png', 'a.txt', 'two.png'], sent: ['one.png', 'two.png'] },
    { documents: 4, files: ['a.txt', 'b.txt', 'one.png', 'two.png'], sent: ['a.txt', 'one.png', 'two.png'] },
  ])('keeps eligible images in order with $documents prior documents and $files', async ({ documents, files, sent }) => {
    const { apiRequest } = await import('../api-url');
    const requests: string[] = [];
    vi.mocked(apiRequest).mockImplementation(async (_, options) => {
      const file = (options?.body as FormData).get('file') as File;
      requests.push(file.name);
      return { ok: true, json: async () => ({ filename: file.name }) } as Response;
    });
    const { result } = renderHook(() => useChatAttachments({ isAuthenticated: true }));
    await act(async () => {
      for (let i = 0; i < documents; i++) result.current.addAttachment(String(i), 'prior');
      await result.current.addFiles(files.map(name => new File(['x'], name, {
        type: name.endsWith('.png') ? 'image/png' : 'text/plain',
      })));
    });
    expect(requests).toEqual(sent);
    expect(result.current.pendingAttachments).toHaveLength(5);
    expect(result.current.pendingImages.map(image => image.filename)).toEqual(['one.png', 'two.png']);
    expect(result.current.attachmentUploadError).toBeNull();
  });

  it('only offers the last slot while it is available during a drag', async () => {
    const { apiRequest } = await import('../api-url');
    let finish!: (response: Response) => void;
    vi.mocked(apiRequest).mockImplementationOnce(() => new Promise(resolve => { finish = resolve; }));
    const { result } = renderHook(() => useChatAttachments({ isAuthenticated: true }));
    const drag = {
      preventDefault: vi.fn(),
      stopPropagation: vi.fn(),
      dataTransfer: { types: ['Files'] },
    } as unknown as React.DragEvent;
    act(() => {
      for (let i = 0; i < 5; i++) result.current.addAttachment(String(i), 'prior');
      for (let i = 0; i < 4; i++) result.current.addImage(String(i), 'prior');
      result.current.handleDragEnter(drag);
    });
    expect(result.current.isDragOver).toBe(true);
    const last = new File(['pixel'], 'last.png', { type: 'image/png' });
    let pending!: Promise<void>;
    act(() => { pending = result.current.addFiles([last]); });
    expect(result.current.isDragOver).toBe(false);
    act(() => result.current.handleDragEnter(drag));
    expect(result.current.isDragOver).toBe(false);
    await act(async () => {
      finish({ ok: false } as Response);
      await pending;
    });
    expect(result.current.isDragOver).toBe(true);
    vi.mocked(apiRequest).mockResolvedValueOnce({ ok: true, json: async () => ({ filename: 'last.png' }) } as Response);
    await act(async () => { await result.current.addFiles([last]); });
    expect(result.current.isDragOver).toBe(false);
    expect(result.current.pendingImages).toHaveLength(5);
    expect(result.current.pendingAttachments).toHaveLength(5);
    expect(apiRequest).toHaveBeenCalledTimes(2);
  });

  it.each(['return', 'unmount'])('retires old upload batches on %s before further requests or previews', async (action) => {
    const { apiRequest } = await import('../api-url');
    const { result, rerender, unmount } = renderHook(
      (id: string) => useChatAttachments({ isAuthenticated: true, conversationId: id }),
      { initialProps: 'first' },
    );
    const old = new File(['pixel'], 'old.png', { type: 'image/png' });
    let succeed!: (response: Response) => void;
    let fail!: (reason: Error) => void;
    vi.mocked(apiRequest)
      .mockImplementationOnce(() => new Promise(resolve => { succeed = resolve; }))
      .mockImplementationOnce(() => new Promise((_, reject) => { fail = reject; }));
    let pending!: Promise<void[]>;
    act(() => {
      pending = Promise.all([result.current.addFiles([old, old]), result.current.addFiles([old])]);
    });
    if (action === 'return') {
      rerender('second');
      rerender('first');
    } else {
      unmount();
    }
    await act(async () => {
      succeed({ ok: true, json: async () => ({ filename: 'obsolete' }) } as Response);
      fail(new Error('offline'));
      await pending;
    });
    expect(apiRequest).toHaveBeenCalledTimes(2);
    expect(URL.createObjectURL).not.toHaveBeenCalled();
    expect(result.current.pendingImages).toEqual([]);
    expect(result.current.attachmentUploadError).toBeNull();
  });

  it('releases previews on clear and conversation change without revoking external URLs', async () => {
    const { apiRequest } = await import('../api-url');
    vi.mocked(apiRequest).mockResolvedValue({ ok: true, json: async () => ({ filename: 'owned' }) } as Response);
    const revoke = vi.spyOn(URL, 'revokeObjectURL');
    const { result, rerender } = renderHook(({ id }) => useChatAttachments({ isAuthenticated: true, conversationId: id }), { initialProps: { id: 'first' } });
    const file = new File(['x'], 'image.png', { type: 'image/png' });
    await act(async () => { await result.current.addFiles([file]); });
    act(() => { result.current.addImage('https://external.test/preview', 'external'); result.current.clearPending(); });
    expect(revoke).toHaveBeenCalledWith('blob:mock-url');
    expect(revoke).not.toHaveBeenCalledWith('https://external.test/preview');
    await act(async () => { await result.current.addFiles([file]); });
    rerender({ id: 'second' });
    expect(result.current.pendingImages).toEqual([]);
    expect(revoke).toHaveBeenCalledTimes(2);
  });
  it('limits overlapping upload batches before network work and releases owned previews', async () => {
    const { apiRequest } = await import('../api-url');
    const completions: (() => void)[] = [];
    vi.mocked(apiRequest).mockImplementation(() => new Promise<Response>((resolve) => {
      completions.push(() => resolve({ ok: true, json: async () => ({ filename: `image-${completions.length}` }) } as Response));
    }));
    const create = vi.spyOn(URL, 'createObjectURL').mockImplementation(() => `blob:owned-${Math.random()}`);
    const revoke = vi.spyOn(URL, 'revokeObjectURL');
    const { result, unmount } = renderHook(() => useChatAttachments({ isAuthenticated: true }));
    const image = new File(['pixel'], 'test.png', { type: 'image/png' });
    let first!: Promise<void>, second!: Promise<void>;
    act(() => {
      first = result.current.addFiles(Array(8).fill(image));
      second = result.current.addFiles(Array(8).fill(image));
    });
    await act(async () => {
      for (let i = 0; i < 12; i++) {
        for (const complete of completions.splice(0)) complete();
        await new Promise<void>((resolve) => queueMicrotask(resolve));
      }
      await Promise.all([first, second]);
    });
    expect(vi.mocked(apiRequest).mock.calls).toHaveLength(10);
    expect(result.current.pendingImages).toHaveLength(5);
    expect(result.current.pendingAttachments).toHaveLength(5);
    const removed = result.current.pendingImages[0].url;
    act(() => result.current.removePendingImage(0));
    expect(revoke).toHaveBeenCalledWith(removed);
    unmount();
    expect(revoke.mock.calls.map(([url]) => url).sort()).toEqual(create.mock.results.map((r) => r.value).sort());
  });

  it('ignores uploads completed after clear and permits another upload after a rejection', async () => {
    const { apiRequest } = await import('../api-url');
    let complete!: (response: Response) => void;
    vi.mocked(apiRequest).mockImplementationOnce(() => new Promise((resolve) => { complete = resolve; }));
    const { result } = renderHook(() => useChatAttachments({ isAuthenticated: true }));
    const file = new File(['x'], 'file.txt', { type: 'text/plain' });
    let pending!: Promise<void>;
    act(() => { pending = result.current.addFiles([file]); result.current.clearPending(); });
    await act(async () => { complete({ ok: true, json: async () => ({ filename: 'stale' }) } as Response); await pending; });
    expect(result.current.pendingAttachments).toEqual([]);
    vi.mocked(apiRequest).mockRejectedValueOnce(new Error('offline'));
    await act(async () => { await result.current.addFiles([file]); });
    expect(result.current.attachmentUploadError).toBe('Could not upload file.txt');
    vi.mocked(apiRequest).mockResolvedValueOnce({ ok: true, json: async () => ({ filename: 'fresh' }) } as Response);
    await act(async () => { await result.current.addFiles([file]); });
    expect(result.current.pendingAttachments).toEqual([{ filename: 'fresh', name: 'file.txt' }]);
  });
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('starts with empty state', () => {
    const { result } = renderHook(() =>
      useChatAttachments({ isAuthenticated: true }),
    );
    expect(result.current.pendingImages).toEqual([]);
    expect(result.current.pendingAttachments).toEqual([]);
    expect(result.current.pendingVoice).toBeNull();
    expect(result.current.isDragOver).toBe(false);
  });

  it('addImage adds a data URL to pendingImages', () => {
    const { result } = renderHook(() =>
      useChatAttachments({ isAuthenticated: true }),
    );
    act(() => {
      result.current.addImage('data:image/png;base64,abc', 'test.png');
    });
    expect(result.current.pendingImages).toEqual([
      { url: 'data:image/png;base64,abc', filename: 'test.png' },
    ]);
  });

  it('removePendingImage removes by index', () => {
    const { result } = renderHook(() =>
      useChatAttachments({ isAuthenticated: true }),
    );
    act(() => {
      result.current.addImage('img1', 'f1.png');
      result.current.addImage('img2', 'f2.png');
    });
    act(() => {
      result.current.removePendingImage(0);
    });
    expect(result.current.pendingImages).toEqual([
      { url: 'img2', filename: 'f2.png' },
    ]);
  });

  it('addAttachment adds an attachment entry', () => {
    const { result } = renderHook(() =>
      useChatAttachments({ isAuthenticated: true }),
    );
    act(() => {
      result.current.addAttachment('file.txt', 'My File');
    });
    expect(result.current.pendingAttachments).toEqual([
      { filename: 'file.txt', name: 'My File' },
    ]);
  });

  it('removePendingAttachment removes by index', () => {
    const { result } = renderHook(() =>
      useChatAttachments({ isAuthenticated: true }),
    );
    act(() => {
      result.current.addAttachment('a.txt', 'A');
      result.current.addAttachment('b.txt', 'B');
    });
    act(() => {
      result.current.removePendingAttachment(1);
    });
    expect(result.current.pendingAttachments).toEqual([
      { filename: 'a.txt', name: 'A' },
    ]);
  });

  it('clearPending resets all state', () => {
    const { result } = renderHook(() =>
      useChatAttachments({ isAuthenticated: true }),
    );
    act(() => {
      result.current.addImage('img1', 'f1.png');
      result.current.addAttachment('a.txt', 'A');
      result.current.setVoiceUploadError('Previous voice upload failed');
    });
    expect(result.current.voiceUploadError).toBe('Previous voice upload failed');
    act(() => {
      result.current.clearPending();
    });
    expect(result.current.pendingImages).toEqual([]);
    expect(result.current.pendingAttachments).toEqual([]);
    expect(result.current.voiceUploadError).toBeNull();
  });

  it('removePendingVoice clears voice state', () => {
    const { result } = renderHook(() =>
      useChatAttachments({ isAuthenticated: true }),
    );
    act(() => {
      result.current.setPendingVoice('voice_data');
      result.current.setPendingVoiceFilename('voice.wav');
    });
    act(() => {
      result.current.removePendingVoice();
    });
    expect(result.current.pendingVoice).toBeNull();
    expect(result.current.pendingVoiceFilename).toBeNull();
  });

  it('MAX_PENDING_TOTAL is exported correctly', () => {
    expect(MAX_PENDING_TOTAL).toBe(10);
  });

  it('handleDragOver sets dropEffect to copy', () => {
    const { result } = renderHook(() =>
      useChatAttachments({ isAuthenticated: true }),
    );
    const event = {
      preventDefault: vi.fn(),
      stopPropagation: vi.fn(),
      dataTransfer: { dropEffect: '' },
    } as unknown as React.DragEvent;
    act(() => {
      result.current.handleDragOver(event);
    });
    expect(event.dataTransfer.dropEffect).toBe('copy');
  });

  it('handleDragEnter sets isDragOver when authenticated and has room', () => {
    const { result } = renderHook(() =>
      useChatAttachments({ isAuthenticated: true }),
    );
    const event = {
      preventDefault: vi.fn(),
      stopPropagation: vi.fn(),
      dataTransfer: { types: ['Files'] },
    } as unknown as React.DragEvent;
    act(() => {
      result.current.handleDragEnter(event);
    });
    expect(result.current.isDragOver).toBe(true);
  });

  it('handleDragEnter does not set isDragOver when not authenticated', () => {
    const { result } = renderHook(() =>
      useChatAttachments({ isAuthenticated: false }),
    );
    const event = {
      preventDefault: vi.fn(),
      stopPropagation: vi.fn(),
      dataTransfer: { types: ['Files'] },
    } as unknown as React.DragEvent;
    act(() => {
      result.current.handleDragEnter(event);
    });
    expect(result.current.isDragOver).toBe(false);
  });

  it('handleDragLeave hides overlay when counter hits 0', () => {
    const { result } = renderHook(() =>
      useChatAttachments({ isAuthenticated: true }),
    );
    const enterEvent = {
      preventDefault: vi.fn(),
      stopPropagation: vi.fn(),
      dataTransfer: { types: ['Files'] },
    } as unknown as React.DragEvent;
    const leaveEvent = {
      preventDefault: vi.fn(),
      stopPropagation: vi.fn(),
    } as unknown as React.DragEvent;
    act(() => {
      result.current.handleDragEnter(enterEvent);
    });
    expect(result.current.isDragOver).toBe(true);
    act(() => {
      result.current.handleDragLeave(leaveEvent);
    });
    expect(result.current.isDragOver).toBe(false);
  });

  it('handleDrop resets isDragOver', () => {
    const { result } = renderHook(() =>
      useChatAttachments({ isAuthenticated: true }),
    );
    const dropEvent = {
      preventDefault: vi.fn(),
      stopPropagation: vi.fn(),
      dataTransfer: { files: [] as unknown as FileList },
    } as unknown as React.DragEvent;
    act(() => {
      result.current.handleDrop(dropEvent);
    });
    expect(result.current.isDragOver).toBe(false);
  });

  it('handlePaste ignores event when clipboard has text', () => {
    const { result } = renderHook(() =>
      useChatAttachments({ isAuthenticated: true }),
    );
    const event = {
      clipboardData: {
        getData: (t: string) => (t === 'text/plain' ? 'some text' : ''),
        items: [],
      },
    } as unknown as React.ClipboardEvent;
    act(() => {
      result.current.handlePaste(event);
    });
    expect(result.current.pendingImages).toEqual([]);
  });

  it('handleDrop calls addFiles with dropped files', async () => {
    const { apiRequest } = await import('../api-url');
    vi.mocked(apiRequest).mockResolvedValue({
      ok: true,
      json: async () => ({ filename: 'uploaded.png' }),
    } as Response);

    const { result } = renderHook(() =>
      useChatAttachments({ isAuthenticated: true }),
    );

    const file = new File(['pixel'], 'photo.png', { type: 'image/png' });
    const mockFileList = {
      0: file,
      length: 1,
      item: (i: number) => (i === 0 ? file : null),
    } as unknown as FileList;

    const dropEvent = {
      preventDefault: vi.fn(),
      stopPropagation: vi.fn(),
      dataTransfer: { files: mockFileList },
    } as unknown as React.DragEvent;

    await act(async () => {
      result.current.handleDrop(dropEvent);
      await new Promise((resolve) => queueMicrotask(resolve as () => void));
    });

    expect(result.current.pendingImages.length).toBeGreaterThan(0);
    vi.unstubAllGlobals();
  });

  it('handlePaste reads image from clipboard items', async () => {
    const { apiRequest } = await import('../api-url');
    vi.mocked(apiRequest).mockResolvedValue({
      ok: true,
      json: async () => ({ filename: 'uploaded.png' }),
    } as Response);

    const { result } = renderHook(() =>
      useChatAttachments({ isAuthenticated: true }),
    );

    const fakeFile = new File(['pixel'], 'image.png', { type: 'image/png' });
    const pasteEvent = {
      clipboardData: {
        getData: () => '',
        items: [{ type: 'image/png', getAsFile: () => fakeFile }],
      },
    } as unknown as React.ClipboardEvent;

    await act(async () => {
      result.current.handlePaste(pasteEvent);
      await new Promise((resolve) => queueMicrotask(resolve as () => void));
    });

    expect(result.current.pendingImages.length).toBeGreaterThan(0);
    vi.unstubAllGlobals();
  });

  it('handlePaste skips when item.getAsFile() returns null', () => {
    const { result } = renderHook(() =>
      useChatAttachments({ isAuthenticated: true }),
    );
    const pasteEvent = {
      clipboardData: {
        getData: () => '',
        items: [{ type: 'image/jpeg', getAsFile: () => null }],
      },
    } as unknown as React.ClipboardEvent;
    act(() => {
      result.current.handlePaste(pasteEvent);
    });
    expect(result.current.pendingImages).toEqual([]);
  });

  describe('file uploads (addFiles / uploadAttachment)', () => {
    it('handleFileChange early returns if no files', () => {
      const { result } = renderHook(() =>
        useChatAttachments({ isAuthenticated: true }),
      );
      const event = {
        target: { files: null, value: 'test' },
      } as unknown as React.ChangeEvent<HTMLInputElement>;
      act(() => {
        result.current.handleFileChange(event);
      });
      expect(result.current.pendingAttachments).toEqual([]);
    });

    it('handleFileChange triggers addFiles and resets input value', async () => {
      const { apiRequest } = await import('../api-url');
      vi.mocked(apiRequest).mockResolvedValue({
        ok: true,
        json: async () => ({ filename: 'uploaded.txt' }),
      } as Response);

      const { result } = renderHook(() =>
        useChatAttachments({ isAuthenticated: true }),
      );
      const file = new File(['text'], 'test.txt', { type: 'text/plain' });
      const mockFileList = {
        0: file,
        length: 1,
        item: () => file,
      } as unknown as FileList;
      const event = {
        target: { files: mockFileList, value: 'C:\\fakepath\\test.txt' },
      } as unknown as React.ChangeEvent<HTMLInputElement>;

      await act(async () => {
        result.current.handleFileChange(event);
        await new Promise((resolve) => queueMicrotask(resolve as () => void));
      });

      expect(event.target.value).toBe('');
      expect(result.current.pendingAttachments.length).toBe(1);
      expect(result.current.pendingAttachments[0].filename).toBe(
        'uploaded.txt',
      );
    });

    it('uploadAttachment sets error if apiRequest fails', async () => {
      const { apiRequest } = await import('../api-url');
      vi.mocked(apiRequest).mockResolvedValue({ ok: false } as Response);

      const { result } = renderHook(() =>
        useChatAttachments({ isAuthenticated: true }),
      );
      const file = new File(['text'], 'fail.txt', { type: 'text/plain' });

      await act(async () => {
        await result.current.addFiles([file]);
      });

      expect(result.current.attachmentUploadError).toBe(
        'Could not upload fail.txt',
      );
      expect(result.current.pendingAttachments.length).toBe(0);
    });

    it('uploadAttachment handles capacity limits (MAX_PENDING_TOTAL)', async () => {
      const { result } = renderHook(() =>
        useChatAttachments({ isAuthenticated: true }),
      );

      act(() => {
        for (let i = 0; i < 5; i++)
          result.current.addImage(`img${i}`, `f${i}.png`);
        for (let i = 0; i < 5; i++)
          result.current.addAttachment(`att${i}`, 'test');
      });

      const file = new File(['text'], 'extra.txt', { type: 'text/plain' });
      await act(async () => {
        await result.current.addFiles([file]);
      });

      expect(result.current.pendingAttachments.length).toBe(5);
    });

    it('handleDrop respects capacity limits', () => {
      const { result } = renderHook(() =>
        useChatAttachments({ isAuthenticated: true }),
      );
      act(() => {
        for (let i = 0; i < 10; i++)
          result.current.addImage(`img${i}`, `f${i}.png`); // Overload images array directly (ignoring max 5 images logic for capacity test)
      });

      const file = new File(['text'], 'test.txt', { type: 'text/plain' });
      const mockFileList = {
        0: file,
        length: 1,
        item: () => file,
      } as unknown as FileList;
      const dropEvent = {
        preventDefault: vi.fn(),
        stopPropagation: vi.fn(),
        dataTransfer: { files: mockFileList },
      } as unknown as React.DragEvent;

      act(() => {
        result.current.handleDrop(dropEvent);
      });
      expect(result.current.pendingAttachments.length).toBe(0); // Add file skipped
    });

    it('setVoiceUploadError updates state', () => {
      const { result } = renderHook(() =>
        useChatAttachments({ isAuthenticated: true }),
      );
      act(() => {
        result.current.setVoiceUploadError('failed voice');
      });
      expect(result.current.voiceUploadError).toBe('failed voice');
    });
  });
});
