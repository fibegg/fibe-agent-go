import { useState, useRef, useCallback, useEffect } from 'react';

export interface UsePanelResizeOptions {
  initialWidth: number;
  minWidth: number;
  maxWidth: number;
  storageKey: string;
  /** 'left' → dragging rightward grows the panel; 'right' → dragging leftward grows. */
  side: 'left' | 'right';
}

export interface UsePanelResizeResult {
  /** React-state width: use for the initial inline style only. */
  width: number;
  isDragging: boolean;
  startResize: (e: PanelResizeStartEvent) => void;
  /**
   * Attach this ref to the panel's root DOM element.
   * During drag the hook mutates `style.width` directly: no React re-renders.
   */
  panelRef: React.RefObject<HTMLDivElement | null>;
}

export type PanelResizeStartEvent =
  | React.PointerEvent
  | React.MouseEvent
  | React.TouchEvent;

function clamp(value: number, min: number, max: number): number {
  return Math.min(Math.max(value, min), max);
}

function readPersistedWidth(storageKey: string, fallback: number): number {
  try {
    const raw = localStorage.getItem(storageKey);
    if (raw === null) return fallback;
    const parsed = Number(raw);
    return Number.isFinite(parsed) ? parsed : fallback;
  } catch {
    return fallback;
  }
}

function persistWidth(storageKey: string, width: number): void {
  try {
    localStorage.setItem(storageKey, String(width));
  } catch {
    /* ignore */
  }
}

function clientXFromEvent(
  event: PanelResizeStartEvent | MouseEvent | PointerEvent | TouchEvent,
): number | null {
  if ('touches' in event && event.touches.length > 0)
    return event.touches[0]?.clientX ?? null;
  if ('changedTouches' in event && event.changedTouches.length > 0)
    return event.changedTouches[0]?.clientX ?? null;
  return 'clientX' in event ? event.clientX : null;
}

function resizeEventType(
  event: PanelResizeStartEvent,
): 'pointer' | 'mouse' | 'touch' {
  if ('touches' in event) return 'touch';
  if (typeof window !== 'undefined' && 'PointerEvent' in window)
    return 'pointer';
  return 'mouse';
}

export function usePanelResize({
  initialWidth,
  minWidth,
  maxWidth,
  storageKey,
  side,
}: UsePanelResizeOptions): UsePanelResizeResult {
  const [width, setWidth] = useState<number>(() =>
    clamp(readPersistedWidth(storageKey, initialWidth), minWidth, maxWidth),
  );
  const [isDragging, setIsDragging] = useState(false);

  // Tracks current width without causing re-renders
  const widthRef = useRef(width);
  const panelRef = useRef<HTMLDivElement | null>(null);
  const cancelDrag = useRef<(() => void) | null>(null);

  useEffect(() => () => cancelDrag.current?.(), []);

  useEffect(() => {
    widthRef.current = width;
  }, [width]);

  const startResize = useCallback(
    (e: PanelResizeStartEvent) => {
      e.preventDefault();
      if (cancelDrag.current) return;

      const startX = clientXFromEvent(e);
      if (startX === null) return;

      const startWidth = widthRef.current;
      const el = panelRef.current;
      const eventType = resizeEventType(e);

      const pointerId = 'pointerId' in e ? e.pointerId : undefined;
      const touchId = 'touches' in e ? e.touches[0]?.identifier : undefined;
      const transition = el?.style.transition ?? '';
      const willChange = el?.style.willChange ?? '';

      if (el) {
        el.style.transition = 'none';
        el.style.willChange = 'width';
      }

      setIsDragging(true);

      const owns = (event: Event) => {
        if (pointerId !== undefined) return (event as PointerEvent).pointerId === pointerId;
        if (touchId !== undefined) {
          return Array.from((event as TouchEvent).changedTouches).some(touch => touch.identifier === touchId);
        }
        return true;
      };
      const updateWidth = (event: Event) => {
        const clientX = touchId === undefined
          ? clientXFromEvent(event as MouseEvent | PointerEvent | TouchEvent)
          : Array.from((event as TouchEvent).changedTouches).find(touch => touch.identifier === touchId)?.clientX;
        if (clientX == null) return;
        const delta = clientX - startX;
        widthRef.current = clamp(
          startWidth + (side === 'left' ? delta : -delta),
          minWidth,
          maxWidth,
        );
        if (el) el.style.width = `${widthRef.current}px`;
      };

      const onMove = (event: Event) => {
        if (!owns(event)) return;
        event.preventDefault();
        updateWidth(event);
      };

      const onUp = (event: Event) => {
        if (!owns(event)) return;
        updateWidth(event);
        removeDocumentListeners();
        setWidth(widthRef.current);
        persistWidth(storageKey, widthRef.current);
        setIsDragging(false);
      };

      const onCancel = (event: Event) => {
        if (!owns(event)) return;
        cancelDrag.current?.();
        setIsDragging(false);
      };

      const removeDocumentListeners = () => {
        document.removeEventListener('pointermove', onMove);
        document.removeEventListener('pointerup', onUp);
        document.removeEventListener('pointercancel', onCancel);
        document.removeEventListener('mousemove', onMove);
        document.removeEventListener('mouseup', onUp);
        document.removeEventListener('touchmove', onMove);
        document.removeEventListener('touchend', onUp);
        document.removeEventListener('touchcancel', onCancel);
        if (el) {
          el.style.transition = transition;
          el.style.willChange = willChange;
        }
        cancelDrag.current = null;
      };

      cancelDrag.current = () => {
        widthRef.current = startWidth;
        if (el) el.style.width = `${startWidth}px`;
        removeDocumentListeners();
      };

      if (eventType === 'pointer') {
        document.addEventListener('pointermove', onMove);
        document.addEventListener('pointerup', onUp);
        document.addEventListener('pointercancel', onCancel);
      } else if (eventType === 'touch') {
        document.addEventListener('touchmove', onMove, { passive: false });
        document.addEventListener('touchend', onUp);
        document.addEventListener('touchcancel', onCancel);
      } else {
        document.addEventListener('mousemove', onMove);
        document.addEventListener('mouseup', onUp);
      }
    },
    [minWidth, maxWidth, storageKey, side],
  );

  return { width, isDragging, startResize, panelRef };
}
