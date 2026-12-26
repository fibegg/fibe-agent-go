import { useCallback, useEffect, useRef, useState } from 'react';

declare global {
  interface Window {
    webkitAudioContext?: typeof AudioContext;
  }
}

export interface LocalTtsProgress {
  status: string;
  name: string;
  progress?: number;
  file?: string;
  loaded?: number;
  total?: number;
}

export function useLocalTts() {
  const [isReady, setIsReady] = useState(false);
  const [isSpeaking, setIsSpeaking] = useState(false);
  const [progress, setProgress] = useState<LocalTtsProgress[]>([]);
  const workerRef = useRef<Worker | null>(null);
  const audioContextRef = useRef<AudioContext | null>(null);
  const cancelRef = useRef<(() => void) | null>(null);
  const nextId = useRef(0);

  useEffect(() => {
    workerRef.current = new Worker(
      new URL('./workers/tts.worker.ts', import.meta.url),
      {
        type: 'module',
      },
    );

    const onMessageReceived = (e: MessageEvent) => {
      switch (e.data.type) {
        case 'progress': {
          const { status, name } = e.data.progress;
          if (status === 'ready') {
            setIsReady(true);
          }
          if (
            status === 'progress' ||
            status === 'init' ||
            status === 'download'
          ) {
            setProgress((prev) => {
              const existingIndex = prev.findIndex(
                (p) => p.file === e.data.progress.file && p.name === name,
              );
              if (existingIndex !== -1) {
                const next = [...prev];
                next[existingIndex] = e.data.progress;
                return next;
              }
              return [...prev, e.data.progress];
            });
          }
          break;
        }
      }
    };

    workerRef.current.addEventListener('message', onMessageReceived);

    return () => {
      cancelRef.current?.();
      if (workerRef.current) {
        workerRef.current.removeEventListener('message', onMessageReceived);
        workerRef.current.terminate();
        workerRef.current = null;
      }
      if (
        audioContextRef.current &&
        audioContextRef.current.state !== 'closed'
      ) {
        audioContextRef.current.close().catch(console.error);
        audioContextRef.current = null;
      }
    };
  }, []);

  const stop = useCallback(() => {
    cancelRef.current?.();
  }, []);

  const speak = useCallback((text: string): Promise<void> => {
    return new Promise((resolve, reject) => {
      if (!text.trim()) return resolve();
      const worker = workerRef.current;
      if (!worker) return reject(new Error('TTS Worker not initialized'));

      cancelRef.current?.();
      const id = String(++nextId.current);
      let source: AudioBufferSourceNode | null = null;
      const finish = (error?: unknown) => {
        if (cancelRef.current !== cancel) return;
        cancelRef.current = null;
        worker.removeEventListener('message', onMessage);
        if (source) {
          source.onended = null;
          source.disconnect();
        }
        setIsSpeaking(false);
        if (error) reject(error);
        else resolve();
      };
      const cancel = () => {
        if (source) {
          source.onended = null;
          source.stop();
        }
        finish();
      };
      const onMessage = async (e: MessageEvent) => {
        if (e.data.id !== id || cancelRef.current !== cancel) return;
        if (e.data.type === 'error') return finish(new Error(e.data.error));
        if (e.data.type !== 'complete') return;
        worker.removeEventListener('message', onMessage);
        try {
          if (!audioContextRef.current || audioContextRef.current.state === 'closed') {
            const AC = window.AudioContext || window.webkitAudioContext;
            audioContextRef.current = new AC({ sampleRate: e.data.sampling_rate });
          }
          const audioContext = audioContextRef.current;
          if (audioContext.state === 'suspended') await audioContext.resume();
          if (cancelRef.current !== cancel) return;
          const buffer = audioContext.createBuffer(
            1, e.data.audio.length, e.data.sampling_rate,
          );
          buffer.copyToChannel(e.data.audio, 0);
          source = audioContext.createBufferSource();
          source.buffer = buffer;
          source.connect(audioContext.destination);
          source.onended = () => finish();
          source.start();
        } catch (error) {
          finish(error);
        }
      };
      setIsSpeaking(true);
      cancelRef.current = cancel;
      worker.addEventListener('message', onMessage);
      try {
        worker.postMessage({ type: 'speak', id, text });
      } catch (error) {
        finish(error);
      }
    });
  }, []);

  return {
    isReady,
    isSpeaking,
    progress,
    speak,
    stop,
  };
}
