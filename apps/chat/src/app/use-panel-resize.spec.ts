import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { renderHook, act } from '@testing-library/react';
import { usePanelResize } from './use-panel-resize';

const OPTIONS = {
  initialWidth: 280,
  minWidth: 100,
  maxWidth: 500,
  storageKey: 'test-width',
  side: 'left' as const,
};

class PointerEventStub extends MouseEvent {
  constructor(type: string, init?: PointerEventInit) {
    super(type, { bubbles: true, ...init });
  }
}

function makePointerEvent(type: string, clientX: number): Event {
  return new PointerEventStub(type, { clientX });
}

function makeTouchEvent(type: string, clientX: number): Event {
  const event = new Event(type, { bubbles: true, cancelable: true });
  Object.defineProperty(event, 'touches', {
    value: type === 'touchend' || type === 'touchcancel' ? [] : [{ clientX }],
  });
  Object.defineProperty(event, 'changedTouches', { value: [{ clientX }] });
  return event;
}

describe('usePanelResize', () => {
  beforeEach(() => {
    vi.stubGlobal('PointerEvent', PointerEventStub);
    vi.stubGlobal('localStorage', {
      getItem: vi.fn().mockReturnValue(null),
      setItem: vi.fn(),
    });
  });

  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it.each(['cancel', 'unmount', 'release'])('owns one pointer and cleans up on %s', outcome => {
    const { result, unmount } = renderHook(() => usePanelResize({ ...OPTIONS, side: 'right' }));
    const el = document.createElement('div');
    result.current.panelRef.current = el;
    const dispatch = (name: string, id: number, x: number) => {
      const event = makePointerEvent(name, x);
      Object.defineProperty(event, 'pointerId', { value: id });
      act(() => { document.dispatchEvent(event); });
    };
    act(() => {
      result.current.startResize({ preventDefault: vi.fn(), clientX: 30, pointerId: 7 } as unknown as React.PointerEvent);
    });
    dispatch('pointermove', 7, 80);
    expect(el.style.width).toBe('230px');
    dispatch('pointermove', 11, 150);
    dispatch('pointerup', 11, 150);
    dispatch('pointercancel', 11, 150);
    expect(result.current.isDragging).toBe(true);
    expect(el.style.width).toBe('230px');
    expect(localStorage.setItem).not.toHaveBeenCalled();
    if (outcome === 'unmount') unmount();
    else {
      dispatch(outcome === 'cancel' ? 'pointercancel' : 'pointerup', 7, 100);
      expect(result.current.isDragging).toBe(false);
    }
    dispatch('pointerup', 7, 240);
    if (outcome === 'release') {
      expect(result.current.width).toBe(210);
      expect(localStorage.setItem).toHaveBeenCalledExactlyOnceWith(OPTIONS.storageKey, '210');
    } else {
      expect(el.style.width).toBe('280px');
      expect(localStorage.setItem).not.toHaveBeenCalled();
    }
  });

  it('initialises with initialWidth when nothing is stored', () => {
    const { result } = renderHook(() => usePanelResize(OPTIONS));
    expect(result.current.width).toBe(280);
    expect(result.current.isDragging).toBe(false);
  });

  it('reads persisted width from localStorage on mount', () => {
    (localStorage.getItem as ReturnType<typeof vi.fn>).mockReturnValue('360');
    const { result } = renderHook(() => usePanelResize(OPTIONS));
    expect(result.current.width).toBe(360);
  });

  it('clamps persisted width to [minWidth, maxWidth]', () => {
    (localStorage.getItem as ReturnType<typeof vi.fn>).mockReturnValue('9999');
    const { result } = renderHook(() => usePanelResize(OPTIONS));
    expect(result.current.width).toBe(500);
  });

  it('falls back to initialWidth when stored value is non-numeric', () => {
    (localStorage.getItem as ReturnType<typeof vi.fn>).mockReturnValue('bad');
    const { result } = renderHook(() => usePanelResize(OPTIONS));
    expect(result.current.width).toBe(280);
  });

  it('falls back to initialWidth when localStorage throws', () => {
    (localStorage.getItem as ReturnType<typeof vi.fn>).mockImplementation(
      () => {
        throw new Error('unavailable');
      },
    );
    const { result } = renderHook(() => usePanelResize(OPTIONS));
    expect(result.current.width).toBe(280);
  });

  it('exposes a panelRef for DOM attachment', () => {
    const { result } = renderHook(() => usePanelResize(OPTIONS));
    expect(result.current.panelRef).toBeDefined();
    expect(typeof result.current.panelRef).toBe('object');
  });

  it('sets isDragging true on startResize and false after pointerup', () => {
    const { result } = renderHook(() => usePanelResize(OPTIONS));

    const fakeEvent = {
      preventDefault: vi.fn(),
      clientX: 100,
    } as unknown as React.PointerEvent;

    act(() => {
      result.current.startResize(fakeEvent);
    });

    expect(result.current.isDragging).toBe(true);

    act(() => {
      document.dispatchEvent(makePointerEvent('pointerup', 100));
    });

    expect(result.current.isDragging).toBe(false);
  });

  it('directly mutates panelRef.current.style.width on pointermove (side=left)', () => {
    const { result } = renderHook(() => usePanelResize(OPTIONS));

    const el = document.createElement('div');
    (
      result.current.panelRef as React.MutableRefObject<HTMLDivElement>
    ).current = el;

    const fakeEvent = {
      preventDefault: vi.fn(),
      clientX: 200,
    } as unknown as React.PointerEvent;

    act(() => {
      result.current.startResize(fakeEvent);
    });

    act(() => {
      document.dispatchEvent(makePointerEvent('pointermove', 250));
    });

    expect(el.style.width).toBe('330px');
    expect(result.current.width).toBe(280);
  });

  it('directly mutates panelRef.current.style.width on pointermove (side=right)', () => {
    const { result } = renderHook(() =>
      usePanelResize({ ...OPTIONS, side: 'right' }),
    );

    const el = document.createElement('div');
    (
      result.current.panelRef as React.MutableRefObject<HTMLDivElement>
    ).current = el;

    const fakeEvent = {
      preventDefault: vi.fn(),
      clientX: 200,
    } as unknown as React.PointerEvent;

    act(() => {
      result.current.startResize(fakeEvent);
    });

    act(() => {
      document.dispatchEvent(makePointerEvent('pointermove', 150));
    });

    expect(el.style.width).toBe('330px');
  });

  it('clamps DOM width to minWidth on drag', () => {
    const { result } = renderHook(() => usePanelResize(OPTIONS));

    const el = document.createElement('div');
    (
      result.current.panelRef as React.MutableRefObject<HTMLDivElement>
    ).current = el;

    const fakeEvent = {
      preventDefault: vi.fn(),
      clientX: 200,
    } as unknown as React.PointerEvent;

    act(() => {
      result.current.startResize(fakeEvent);
    });

    act(() => {
      document.dispatchEvent(makePointerEvent('pointermove', 0));
    });

    expect(el.style.width).toBe('100px');
  });

  it('clamps DOM width to maxWidth on drag', () => {
    const { result } = renderHook(() => usePanelResize(OPTIONS));

    const el = document.createElement('div');
    (
      result.current.panelRef as React.MutableRefObject<HTMLDivElement>
    ).current = el;

    const fakeEvent = {
      preventDefault: vi.fn(),
      clientX: 200,
    } as unknown as React.PointerEvent;

    act(() => {
      result.current.startResize(fakeEvent);
    });

    act(() => {
      document.dispatchEvent(makePointerEvent('pointermove', 9999));
    });

    expect(el.style.width).toBe('500px');
  });

  it('updates React state width only on pointerup', () => {
    const { result } = renderHook(() => usePanelResize(OPTIONS));

    const el = document.createElement('div');
    (
      result.current.panelRef as React.MutableRefObject<HTMLDivElement>
    ).current = el;

    const fakeEvent = {
      preventDefault: vi.fn(),
      clientX: 200,
    } as unknown as React.PointerEvent;

    act(() => {
      result.current.startResize(fakeEvent);
    });

    act(() => {
      document.dispatchEvent(makePointerEvent('pointermove', 250));
    });
    expect(result.current.width).toBe(280);

    act(() => {
      document.dispatchEvent(makePointerEvent('pointerup', 300));
    });
    expect(result.current.width).toBe(380);
  });

  it('persists width to localStorage on pointerup', () => {
    const { result } = renderHook(() => usePanelResize(OPTIONS));

    const fakeEvent = {
      preventDefault: vi.fn(),
      clientX: 200,
    } as unknown as React.PointerEvent;

    act(() => {
      result.current.startResize(fakeEvent);
    });

    act(() => {
      document.dispatchEvent(makePointerEvent('pointerup', 300));
    });

    expect(localStorage.setItem).toHaveBeenCalledWith('test-width', '380');
  });

  it('does not throw when localStorage.setItem throws on persist', () => {
    (localStorage.setItem as ReturnType<typeof vi.fn>).mockImplementation(
      () => {
        throw new Error('quota');
      },
    );
    const { result } = renderHook(() => usePanelResize(OPTIONS));

    const fakeEvent = {
      preventDefault: vi.fn(),
      clientX: 200,
    } as unknown as React.PointerEvent;

    act(() => {
      result.current.startResize(fakeEvent);
    });

    expect(() => {
      act(() => {
        document.dispatchEvent(makePointerEvent('pointerup', 300));
      });
    }).not.toThrow();
  });

  it('does not throw when panelRef is not attached', () => {
    const { result } = renderHook(() => usePanelResize(OPTIONS));

    const fakeEvent = {
      preventDefault: vi.fn(),
      clientX: 200,
    } as unknown as React.PointerEvent;

    act(() => {
      result.current.startResize(fakeEvent);
    });

    expect(() => {
      act(() => {
        document.dispatchEvent(makePointerEvent('pointermove', 250));
      });
    }).not.toThrow();
  });

  it('resizes with mouse events when PointerEvent is unavailable', () => {
    vi.unstubAllGlobals();
    vi.stubGlobal('localStorage', {
      getItem: vi.fn().mockReturnValue(null),
      setItem: vi.fn(),
    });
    const { result } = renderHook(() => usePanelResize(OPTIONS));
    const el = document.createElement('div');
    (
      result.current.panelRef as React.MutableRefObject<HTMLDivElement>
    ).current = el;

    act(() => {
      result.current.startResize({
        preventDefault: vi.fn(),
        clientX: 200,
      } as unknown as React.MouseEvent);
    });

    act(() => {
      document.dispatchEvent(new MouseEvent('mousemove', { clientX: 250 }));
    });
    expect(el.style.width).toBe('330px');

    act(() => {
      document.dispatchEvent(new MouseEvent('mouseup', { clientX: 300 }));
    });
    expect(result.current.width).toBe(380);
  });

  it('resizes with touch events when PointerEvent is unavailable', () => {
    vi.unstubAllGlobals();
    vi.stubGlobal('localStorage', {
      getItem: vi.fn().mockReturnValue(null),
      setItem: vi.fn(),
    });
    const { result } = renderHook(() => usePanelResize(OPTIONS));
    const el = document.createElement('div');
    (
      result.current.panelRef as React.MutableRefObject<HTMLDivElement>
    ).current = el;

    act(() => {
      result.current.startResize({
        preventDefault: vi.fn(),
        touches: [{ clientX: 200 }],
        changedTouches: [],
      } as unknown as React.TouchEvent);
    });

    act(() => {
      document.dispatchEvent(makeTouchEvent('touchmove', 250));
    });
    expect(el.style.width).toBe('330px');

    act(() => {
      document.dispatchEvent(makeTouchEvent('touchend', 300));
    });
    expect(result.current.width).toBe(380);
  });
});
