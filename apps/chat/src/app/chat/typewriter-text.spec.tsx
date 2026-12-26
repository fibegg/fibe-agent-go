import { beforeEach, describe, expect, it, vi } from 'vitest';
import { act, render, screen } from '@testing-library/react';
import { TypewriterText } from './typewriter-text';

describe('TypewriterText', () => {
  beforeEach(() => {
    localStorage.clear();
    document.documentElement.removeAttribute('data-ui-effects');
  });

  it('displays complete supplementary characters on each tick and settles when disabled', () => {
    vi.useFakeTimers();
    try {
      const { container, unmount } = render(<TypewriterText text="🧭 go" speed={10} />);
      act(() => { vi.advanceTimersByTime(10); });
      expect(container.textContent).toBe('🧭');
      localStorage.setItem('chat-ui-effects-enabled', 'false');
      act(() => { window.dispatchEvent(new StorageEvent('storage', {key: 'chat-ui-effects-enabled'})); });
      act(() => { vi.advanceTimersByTime(5000); });
      expect(container.textContent).toBe('🧭 go');
      unmount();
    } finally {
      vi.useRealTimers();
    }
  });

  it('renders full text immediately when UI effects are disabled', () => {
    localStorage.setItem('chat-ui-effects-enabled', 'false');
    render(<TypewriterText text="hello" />);
    expect(screen.getByText('hello')).toBeTruthy();
  });
});
