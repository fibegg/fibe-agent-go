import { useState, useEffect, useMemo } from 'react';
import { useUiEffectsEnabled } from '../use-ui-effects';

export function TypewriterText({ text, speed = 40, pulseDelay = 3000 }: { text: string; speed?: number; pulseDelay?: number }) {
  const uiEffectsEnabled = useUiEffectsEnabled();
  const characters = useMemo(() => Array.from(text), [text]);
  const [index, setIndex] = useState(0);

  useEffect(() => {
    setIndex(uiEffectsEnabled ? 0 : characters.length);
  }, [text, characters.length, uiEffectsEnabled]);

  useEffect(() => {
    if (!uiEffectsEnabled) return;

    if (index < characters.length) {
      const timeoutId = setTimeout(() => {
        setIndex((prev) => prev + 1);
      }, speed);
      return () => clearTimeout(timeoutId);
    } else {
      const pulseTimeoutId = setTimeout(() => {
        setIndex(0);
      }, pulseDelay);
      return () => clearTimeout(pulseTimeoutId);
    }
  }, [index, characters.length, speed, pulseDelay, uiEffectsEnabled]);

  return uiEffectsEnabled ? characters.slice(0, index).join('') : text;
}
