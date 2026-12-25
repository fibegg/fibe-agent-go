import { act, cleanup, render } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { useScrollToBottom } from './use-scroll-to-bottom';

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

it.each([true, false])(
  'preserves bottom pin=%s as content grows and the keyboard opens',
  (pinned) => {
    let resize: () => void = vi.fn();
    vi.stubGlobal(
      'ResizeObserver',
      class {
        constructor(callback: () => void) {
          resize = callback;
        }
        observe = vi.fn();
        disconnect = vi.fn();
      },
    );
    let height = 600;
    let contentHeight = 1200;
    const scrollTo = vi.fn();
    function Chat() {
      const chat = useScrollToBottom('stable', 1);
      return (
        <div
          ref={(element) => {
            chat.scrollRef.current = element;
            if (element)
              Object.defineProperties(element, {
                clientHeight: { configurable: true, get: () => height },
                clientWidth: { configurable: true, value: 390 },
                scrollHeight: { configurable: true, get: () => contentHeight },
                scrollTop: {
                  configurable: true,
                  writable: true,
                  value: pinned ? 600 : 100,
                },
                scrollTo: { configurable: true, value: scrollTo },
              });
          }}
          onScroll={chat.onScroll}
          data-testid="messages"
        >
          <div>
            <div ref={chat.endRef} />
          </div>
        </div>
      );
    }
    const view = render(<Chat />);
    act(() => view.getByTestId('messages').dispatchEvent(new Event('scroll')));
    // A previous reply's image finishes loading without a new message.
    contentHeight = 1560;
    view.rerender(<Chat />);
    act(() => resize());
    if (pinned)
      expect(scrollTo).toHaveBeenCalledWith({ top: 1560, behavior: 'instant' });
    else expect(scrollTo).not.toHaveBeenCalled();
    scrollTo.mockClear();
    height = 300;
    act(() => {
      view.getByTestId('messages').dispatchEvent(new Event('scroll'));
      resize();
    });
    if (pinned)
      expect(scrollTo).toHaveBeenCalledWith({ top: 1560, behavior: 'instant' });
    else expect(scrollTo).not.toHaveBeenCalled();
  },
);
