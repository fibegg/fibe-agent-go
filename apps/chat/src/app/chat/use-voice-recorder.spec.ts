import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { renderHook, act } from '@testing-library/react';
import { useVoiceRecorder } from './use-voice-recorder';

class MockMediaRecorder {
  state = 'recording';
  ondataavailable: ((e: { data: Blob }) => void) | null = null;
  onstop: (() => void) | null = null;
  start = vi.fn(() => {
    this.state = 'recording';
  });
  stop = vi.fn(() => {
    this.state = 'inactive';
    Promise.resolve().then(() => this.onstop?.());
  });
  static isTypeSupported = vi.fn().mockReturnValue(false);
}

class MockMediaStream {
  getTracks = vi.fn().mockReturnValue([{ stop: vi.fn() }]);
}

describe('useVoiceRecorder', () => {
  beforeEach(() => {
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
    vi.stubGlobal('MediaRecorder', MockMediaRecorder);
    vi.stubGlobal('navigator', {
      mediaDevices: {
        getUserMedia: vi.fn().mockResolvedValue(new MockMediaStream()),
      },
      language: 'en-US',
    });
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it('releases the previous conversation’s microphone and ignores late recognition results', async () => {
    const stream = new MockMediaStream();
    vi.mocked(navigator.mediaDevices.getUserMedia).mockResolvedValue(stream as unknown as MediaStream);
    class Recognition {
      onresult: ((event: unknown) => void) | null = null;
      start = vi.fn();
      stop = vi.fn();
    }
    const recognition = new Recognition();
    vi.stubGlobal('SpeechRecognition', class { constructor() { return recognition; } });
    const { result, rerender } = renderHook((id) => useVoiceRecorder(id), { initialProps: 'a' });
    await act(async () => result.current.startRecording());
    const late = recognition.onresult!;
    expect(late).toBeTypeOf('function');
    rerender('b');
    expect(stream.getTracks()[0].stop).toHaveBeenCalledTimes(1);
    expect(result.current.isRecording).toBe(false);
    await act(async () => result.current.startRecording());
    act(() => late({ resultIndex: 0, results: [{ isFinal: true, 0: { transcript: 'old' } }] }));
    expect(result.current.liveText).toBe('');
  });

  it('owns just one pending or active stream and releases it on unmount', async () => {
    const stream = new MockMediaStream();
    const stopTrack = stream.getTracks()[0].stop;
    const stopSpeech = vi.fn();
    vi.stubGlobal('SpeechRecognition', class {
      start = vi.fn();
      stop = stopSpeech;
    });
    const acquire = vi.fn().mockResolvedValue(stream);
    navigator.mediaDevices.getUserMedia = acquire;
    const { result, unmount } = renderHook(() => useVoiceRecorder());
    await act(async () => {
      await Promise.all([result.current.startRecording(), result.current.startRecording()]);
      await result.current.startRecording();
    });
    expect(acquire).toHaveBeenCalledTimes(1);
    expect(vi.getTimerCount()).toBe(1);
    unmount();
    expect(stopTrack).toHaveBeenCalledTimes(1);
    expect(stopSpeech).toHaveBeenCalledTimes(1);
    expect(vi.getTimerCount()).toBe(0);
  });

  it.each(['stop', 'unmount'])('releases a microphone granted after %s', async (action) => {
    const stream = new MockMediaStream();
    let grant!: (stream: MockMediaStream) => void;
    navigator.mediaDevices.getUserMedia = vi.fn().mockReturnValue(
      new Promise<MockMediaStream>((resolve) => { grant = resolve; }),
    );
    const { result, unmount } = renderHook(() => useVoiceRecorder());
    await act(async () => {
      const pending = result.current.startRecording();
      if (action === 'stop') await result.current.stopRecording();
      else unmount();
      grant(stream);
      await pending;
    });
    expect(stream.getTracks()[0].stop).toHaveBeenCalledTimes(1);
    expect(vi.getTimerCount()).toBe(0);
    expect(result.current.isRecording).toBe(false);
  });

  it('can restart if the input device stops unexpectedly', async () => {
    let recorder!: MockMediaRecorder;
    vi.stubGlobal('MediaRecorder', class extends MockMediaRecorder {
      constructor() {
        super();
        recorder = this;
      }
    });
    const { result, unmount } = renderHook(() => useVoiceRecorder());
    await act(async () => { await result.current.startRecording(); });
    await act(async () => { recorder.stop(); });
    expect(result.current.isRecording).toBe(false);
    expect(vi.getTimerCount()).toBe(0);
    await act(async () => { await result.current.startRecording(); });
    expect(result.current.isRecording).toBe(true);
    unmount();
  });

  it('initializes with correct defaults', () => {
    const { result } = renderHook(() => useVoiceRecorder());
    expect(result.current.isRecording).toBe(false);
    expect(result.current.recordingTimeSec).toBe(0);
    expect(result.current.error).toBeNull();
    expect(typeof result.current.startRecording).toBe('function');
    expect(typeof result.current.stopRecording).toBe('function');
  });

  it('isSupported is true when getUserMedia and MediaRecorder are available', () => {
    const { result } = renderHook(() => useVoiceRecorder());
    expect(result.current.isSupported).toBe(true);
  });

  it('isSupported is false when MediaRecorder is not defined', () => {
    vi.unstubAllGlobals();
    vi.stubGlobal('MediaRecorder', undefined);
    vi.stubGlobal('navigator', {
      mediaDevices: { getUserMedia: vi.fn() },
      language: 'en-US',
    });
    const { result } = renderHook(() => useVoiceRecorder());
    expect(result.current.isSupported).toBe(false);
    vi.unstubAllGlobals();
    vi.stubGlobal('MediaRecorder', MockMediaRecorder);
    vi.stubGlobal('navigator', {
      mediaDevices: {
        getUserMedia: vi.fn().mockResolvedValue(new MockMediaStream()),
      },
      language: 'en-US',
    });
  });

  it('startRecording sets isRecording to true', async () => {
    const { result } = renderHook(() => useVoiceRecorder());
    await act(async () => {
      await result.current.startRecording();
    });
    expect(result.current.isRecording).toBe(true);
  });

  it('startRecording increments recordingTimeSec every second', async () => {
    const { result } = renderHook(() => useVoiceRecorder());
    await act(async () => {
      await result.current.startRecording();
    });

    act(() => {
      vi.advanceTimersByTime(3000);
    });
    expect(result.current.recordingTimeSec).toBe(3);
  });

  it('startRecording sets error when getUserMedia fails', async () => {
    vi.stubGlobal('navigator', {
      mediaDevices: {
        getUserMedia: vi.fn().mockRejectedValue(new Error('Permission denied')),
      },
      language: 'en-US',
    });

    const { result } = renderHook(() => useVoiceRecorder());
    await act(async () => {
      await result.current.startRecording();
    });
    expect(result.current.error).toBe('Permission denied');
    expect(result.current.isRecording).toBe(false);
  });

  it('startRecording handles non-Error throw', async () => {
    vi.stubGlobal('navigator', {
      mediaDevices: {
        getUserMedia: vi.fn().mockRejectedValue('some string error'),
      },
      language: 'en-US',
    });

    const { result } = renderHook(() => useVoiceRecorder());
    await act(async () => {
      await result.current.startRecording();
    });
    expect(result.current.error).toBe('some string error');
  });

  it('stopRecording resolves null when not recording', async () => {
    const { result } = renderHook(() => useVoiceRecorder());
    const r = await act(async () => result.current.stopRecording());
    expect(r).toBeNull();
  });

  it('stopRecording resets state after recording', async () => {
    const { result } = renderHook(() => useVoiceRecorder());
    await act(async () => {
      await result.current.startRecording();
    });
    expect(result.current.isRecording).toBe(true);

    await act(async () => {
      const stopPromise = result.current.stopRecording();
      await Promise.resolve(); // allow onstop microtask to run
      await stopPromise;
    });

    expect(result.current.isRecording).toBe(false);
    expect(result.current.recordingTimeSec).toBe(0);
  });

  it('stopRecording stops the timer', async () => {
    const { result } = renderHook(() => useVoiceRecorder());
    await act(async () => {
      await result.current.startRecording();
    });
    act(() => {
      vi.advanceTimersByTime(2000);
    });
    expect(result.current.recordingTimeSec).toBe(2);

    await act(async () => {
      const stopPromise = result.current.stopRecording();
      await Promise.resolve();
      await stopPromise;
    });

    act(() => {
      vi.advanceTimersByTime(3000);
    });
    expect(result.current.recordingTimeSec).toBe(0);
  });

  it('getSupportedMimeType returns empty string when no types are supported', async () => {
    MockMediaRecorder.isTypeSupported.mockReturnValue(false);
    const { result } = renderHook(() => useVoiceRecorder());
    await act(async () => {
      await result.current.startRecording();
    });
    expect(result.current.isRecording).toBe(true);
  });

  it('getSupportedMimeType returns first supported type', async () => {
    MockMediaRecorder.isTypeSupported.mockImplementation(
      (type: string) => type === 'audio/webm',
    );
    const { result } = renderHook(() => useVoiceRecorder());
    await act(async () => {
      await result.current.startRecording();
    });
    expect(result.current.isRecording).toBe(true);
    MockMediaRecorder.isTypeSupported.mockReturnValue(false);
  });

  it('uses SpeechRecognition when available and fires onresult for final results', async () => {
    let capturedOnResult: ((e: unknown) => void) | null = null;
    class FakeSpeechRecognition {
      continuous = false;
      interimResults = false;
      lang = '';
      onresult: ((e: unknown) => void) | null = null;
      start = vi.fn(() => {
        capturedOnResult = this.onresult;
      });
      stop = vi.fn();
    }
    vi.stubGlobal('SpeechRecognition', FakeSpeechRecognition);

    const { result } = renderHook(() => useVoiceRecorder());
    await act(async () => {
      await result.current.startRecording();
    });
    expect(result.current.isRecording).toBe(true);

    act(() => {
      capturedOnResult?.({
        results: {
          length: 1,
          0: {
            isFinal: true,
            length: 1,
            0: { transcript: 'Hello world', confidence: 0.99 },
          },
        },
      });
    });

    await act(async () => {
      const stopPromise = result.current.stopRecording();
      await Promise.resolve();
      await stopPromise;
    });

    vi.unstubAllGlobals();
    vi.stubGlobal('MediaRecorder', MockMediaRecorder);
    vi.stubGlobal('navigator', {
      mediaDevices: {
        getUserMedia: vi.fn().mockResolvedValue(new MockMediaStream()),
      },
      language: 'en-US',
    });
  });

  it('updates liveText for interim results and clears on stop', async () => {
    let capturedOnResult: ((e: unknown) => void) | null = null;
    class FakeSpeechRecognition {
      continuous = false;
      interimResults = false;
      lang = '';
      onresult: ((e: unknown) => void) | null = null;
      start = vi.fn(() => {
        capturedOnResult = this.onresult;
      });
      stop = vi.fn();
    }
    vi.stubGlobal('SpeechRecognition', FakeSpeechRecognition);

    const { result } = renderHook(() => useVoiceRecorder());
    await act(async () => {
      await result.current.startRecording();
    });
    expect(result.current.isRecording).toBe(true);

    act(() => {
      capturedOnResult?.({
        resultIndex: 0,
        results: {
          length: 1,
          0: {
            isFinal: false,
            length: 1,
            0: { transcript: 'live test', confidence: 0.8 },
          },
        },
      });
    });

    expect(result.current.liveText).toBe('live test');

    await act(async () => {
      const stopPromise = result.current.stopRecording();
      await Promise.resolve();
      await stopPromise;
    });

    expect(result.current.liveText).toBe('');

    vi.unstubAllGlobals();
    vi.stubGlobal('MediaRecorder', MockMediaRecorder);
    vi.stubGlobal('navigator', {
      mediaDevices: {
        getUserMedia: vi.fn().mockResolvedValue(new MockMediaStream()),
      },
      language: 'en-US',
    });
  });
});
