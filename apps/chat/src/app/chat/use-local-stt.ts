import { useCallback, useEffect, useRef, useState } from 'react';

declare global {
  interface Window {
    webkitAudioContext?: typeof AudioContext;
  }
}

export interface LocalSttProgress {
  status: string;
  name: string;
  progress?: number;
  file?: string;
  loaded?: number;
  total?: number;
}

export function useLocalStt() {
  const [isReady, setIsReady] = useState(false);
  const [isTranscribing, setIsTranscribing] = useState(false);
  const [progress, setProgress] = useState<LocalSttProgress[]>([]);
  const workerRef = useRef<Worker | null>(null);
  const nextId = useRef(0);
  const pendingRef = useRef(new Map<string, () => void>());

  useEffect(() => {
    workerRef.current = new Worker(
      new URL('./workers/stt.worker.ts', import.meta.url),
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

    const worker = workerRef.current;
    const pending = pendingRef.current;
    worker.addEventListener('message', onMessageReceived);
    return () => {
      workerRef.current = null;
      worker.removeEventListener('message', onMessageReceived);
      for (const cancel of pending.values()) cancel();
      worker.terminate();
    };
  }, []);

  const transcribe = useCallback(
    (audioUrlOrBlob: string | Blob): Promise<string> => {
      return new Promise((resolve, reject) => {
        const worker = workerRef.current;
        if (!worker) return reject(new Error('Worker not initialized'));
        const pending = pendingRef.current;
        const id = String(++nextId.current);
        const request = new AbortController();
        let context: AudioContext | undefined;
        const closeAudio = () => {
          if (!context) return;
          void context.close().catch(console.error);
          context = undefined;
        };
        const finish = (text: string, error?: unknown) => {
          if (!pending.delete(id)) return;
          worker.removeEventListener('message', onMessage);
          if (workerRef.current === worker) setIsTranscribing(pending.size > 0);
          if (error) reject(error);
          else resolve(text);
        };
        const onMessage = (e: MessageEvent) => {
          if (e.data.id !== id) return;
          if (e.data.type === 'complete') finish(e.data.text);
          if (e.data.type === 'error') finish('', new Error(e.data.error));
        };
        pending.set(id, () => {
          request.abort();
          closeAudio();
          finish('', new DOMException('Transcription canceled', 'AbortError'));
        });
        setIsTranscribing(true);
        worker.addEventListener('message', onMessage);

        const processAudio = async () => {
          try {
            const audio = typeof audioUrlOrBlob === 'string'
              ? await fetch(audioUrlOrBlob, { signal: request.signal })
              : audioUrlOrBlob;
            const data = await audio.arrayBuffer();
            if (request.signal.aborted) return;
            context = new (window.AudioContext || window.webkitAudioContext)({
              sampleRate: 16000,
            });
            const buffer = await context.decodeAudioData(data);
            if (request.signal.aborted) return;
            worker.postMessage({ type: 'transcribe', id, audio: buffer.getChannelData(0) });
          } catch (error) {
            finish('', error);
          } finally {
            closeAudio();
          }
        };
        void processAudio();
      });
    },
    [],
  );

  return {
    isReady,
    isTranscribing,
    progress,
    transcribe,
  };
}
