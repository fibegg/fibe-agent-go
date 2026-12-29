import { describe, expect, it, vi } from 'vitest';
import { act, renderHook } from '@testing-library/react';
import { WS_ACTION } from '@shared/ws-constants';
import { useChatEffort } from './use-chat-effort';

describe('useChatEffort', () => {
  it('starts on Auto without sending a preference', () => {
    const sendRef = { current: vi.fn() };
    const { result } = renderHook(() => useChatEffort(sendRef));
    expect(result.current.currentEffort).toBe('auto');
    expect(sendRef.current).not.toHaveBeenCalled();
  });

  it('handleEffortSelect updates currentEffort and calls send with set_effort', () => {
    const sendRef = { current: vi.fn() };
    const { result } = renderHook(() => useChatEffort(sendRef));

    act(() => {
      result.current.handleEffortSelect('high');
    });

    expect(result.current.currentEffort).toBe('high');
    expect(sendRef.current).toHaveBeenCalledWith({ action: WS_ACTION.SET_EFFORT, effort: 'high' });
  });

  it('can return to Auto after receiving an explicit Max from the server', () => {
    const sendRef = { current: vi.fn() };
    const { result } = renderHook(() => useChatEffort(sendRef));

    act(() => result.current.setCurrentEffort('max'));
    expect(result.current.currentEffort).toBe('max');
    expect(sendRef.current).not.toHaveBeenCalled();

    act(() => result.current.handleEffortSelect(' AUTO '));
    expect(result.current.currentEffort).toBe('auto');
    expect(sendRef.current).toHaveBeenCalledWith({ action: WS_ACTION.SET_EFFORT, effort: 'auto' });
  });

  it('normalizes invalid values to auto', () => {
    const sendRef = { current: vi.fn() };
    const { result } = renderHook(() => useChatEffort(sendRef));

    act(() => {
      result.current.handleEffortSelect('invalid');
    });

    expect(result.current.currentEffort).toBe('auto');
    expect(sendRef.current).toHaveBeenCalledWith({ action: WS_ACTION.SET_EFFORT, effort: 'auto' });
  });
});
