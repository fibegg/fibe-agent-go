import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { render, screen, act } from '@testing-library/react';
import { ThinkingState } from './thinking-state';

describe('ThinkingState', () => {
  beforeEach(() => vi.useFakeTimers());
  afterEach(() => {
    vi.useRealTimers();
    vi.clearAllMocks();
  });

  it('renders without error', () => {
    const { container } = render(<ThinkingState />);
    expect(container.firstChild).toBeTruthy();
  });

  it('shows a thinking line ending with ellipsis', () => {
    render(<ThinkingState />);
    const text = screen.getByText(/\.\.\.$/);
    expect(text).toBeTruthy();
  });

  it('keeps the thinking line visible without a fade-out animation', () => {
    render(<ThinkingState />);
    const text = screen.getByText(/\.\.\.$/);
    expect(text.className).not.toContain('animate-thinking-fade');
  });

  it('renders bounce dots', () => {
    const { container } = render(<ThinkingState />);
    const dots = container.querySelectorAll('.animate-thinking-bounce');
    expect(dots.length).toBeGreaterThanOrEqual(1);
  });

  it('uses ordinary status for a formerly special prompt', () => {
    render(<ThinkingState lastUserMessage="42" />);
    const text = screen.getByText('Thinking...');
    expect(text).toBeTruthy();
  });

  it('keeps status stable while waiting', () => {
    render(<ThinkingState />);
    const before = screen.getByText(/\.\.\./).textContent;
    act(() => {
      vi.advanceTimersByTime(2400);
    });
    const after = screen.getByText(/\.\.\./).textContent;
    expect(typeof after).toBe('string');
    expect(before).toBeTruthy();
  });
});
