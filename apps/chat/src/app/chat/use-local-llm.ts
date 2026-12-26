import { useCallback, useEffect, useRef, useState } from 'react';
import {
  CreateWebWorkerMLCEngine,
  InitProgressReport,
  MLCEngineInterface,
  ChatCompletionMessageParam,
} from '@mlc-ai/web-llm';

export interface LocalLlmProgress {
  status: string;
  name: string;
  progress?: number;
  file?: string;
  loaded?: number;
  total?: number;
}

export function useLocalLlm({ enabled = false }: { enabled?: boolean } = {}) {
  const [isReady, setIsReady] = useState(false);
  const [isGenerating, setIsGenerating] = useState(false);
  const [progress, setProgress] = useState<LocalLlmProgress[]>([]);

  const engineRef = useRef<MLCEngineInterface | null>(null);

  useEffect(() => {
    if (!enabled) {
      setIsReady(false);
      setIsGenerating(false);
      setProgress([]);
      return;
    }

    let active = true;

    const worker = new Worker(
      new URL('./workers/llm.worker.ts', import.meta.url),
      { type: 'module' },
    );
    const initializeEngine = async () => {
      const selectedModel = 'Phi-3-mini-4k-instruct-q4f16_1-MLC';

      try {
        const engine = await CreateWebWorkerMLCEngine(worker, selectedModel, {
          initProgressCallback: (info: InitProgressReport) => {
            if (!active) return;
            setProgress((prev) => {
              const updated = [...prev];
              updated[0] = {
                status: 'download',
                name: selectedModel,
                progress: info.progress * 100,
                file: info.text,
              };
              return updated;
            });
          },
        });

        if (active) {
          engineRef.current = engine;
          setIsReady(true);
        } else {
          await engine.unload();
        }
      } catch (err) {
        if (active) {
          worker.terminate();
          console.error('Failed to load WebLLM Engine:', err);
        }
      }
    };

    initializeEngine();

    return () => {
      active = false;
      if (engineRef.current) {
        void engineRef.current.unload().catch(console.error).finally(() => worker.terminate());
        engineRef.current = null;
      } else {
        worker.terminate();
      }
    };
  }, [enabled]);

  const generate = useCallback(
    async (messages: ChatCompletionMessageParam[]): Promise<string> => {
      if (!engineRef.current) {
        throw new Error('LLM Engine not initialized');
      }

      setIsGenerating(true);
      let finalOutput = '';

      try {
        const reply = await engineRef.current.chat.completions.create({
          messages,
          temperature: 0.7,
          max_tokens: 1024,
        });

        finalOutput = reply.choices[0]?.message?.content || '';
      } catch (err) {
        console.error('LLM Generation Error:', err);
        throw err;
      } finally {
        setIsGenerating(false);
      }

      return finalOutput;
    },
    [],
  );

  return {
    isEnabled: enabled,
    isReady,
    isGenerating,
    progress,
    generate,
  };
}
