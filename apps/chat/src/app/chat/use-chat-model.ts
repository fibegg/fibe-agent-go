import { useCallback, useEffect, useRef, useState } from 'react';

const MODEL_DEBOUNCE_MS = 500;

type SendFn = (payload: Record<string, unknown>) => void;

export function useChatModel(sendRef: React.MutableRefObject<SendFn | (() => void)>) {
  const [currentModel, setDisplayedModel] = useState('');
  const modelDebounceRef = useRef<ReturnType<typeof setTimeout> | null>(null);

  const cancelPendingInput = useCallback(() => {
    if (modelDebounceRef.current) clearTimeout(modelDebounceRef.current);
    modelDebounceRef.current = null;
  }, []);

  useEffect(() => cancelPendingInput, [cancelPendingInput]);

  const setCurrentModel = useCallback((model: string) => {
    cancelPendingInput();
    setDisplayedModel(model);
  }, [cancelPendingInput]);

  const handleModelSelect = useCallback((model: string) => {
    setCurrentModel(model);
    sendRef.current({ action: 'set_model', model });
  }, [sendRef, setCurrentModel]);

  const handleModelInputChange = useCallback(
    (value: string) => {
      setCurrentModel(value);
      modelDebounceRef.current = setTimeout(() => {
        modelDebounceRef.current = null;
        sendRef.current({ action: 'set_model', model: value.trim() });
      }, MODEL_DEBOUNCE_MS);
    },
    [sendRef, setCurrentModel]
  );

  return {
    currentModel,
    setCurrentModel,
    handleModelSelect,
    handleModelInputChange,
  };
}
