import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { act, fireEvent, render, screen } from '@testing-library/react';
import { TerminalPanel, buildTerminalWsUrl } from './terminal-panel';
import * as theme from '../theme';

const mockWrite = vi.fn();
const terminalSizes: Array<{ cols: number; rows: number }> = [];
const mockDispose = vi.fn();
const mockOpen = vi.fn();
const mockLoadAddon = vi.fn();
const terminalOptions: Array<{ theme?: Record<string, string> }> = [];
const mockOnData = vi.fn().mockReturnValue({ dispose: vi.fn() }) as ReturnType<
  typeof vi.fn
> &
  ((cb: (data: string) => void) => { dispose: () => void });

vi.mock('@xterm/xterm', () => ({
  Terminal: class {
    options: { theme?: Record<string, string> };
    constructor(options: { theme?: Record<string, string> }) {
      this.options = options;
      terminalOptions.push(options);
      terminalSizes.push(this);
    }
    cols = 80;
    rows = 24;
    write = mockWrite;
    dispose = mockDispose;
    open = mockOpen;
    loadAddon = mockLoadAddon;
    onData = mockOnData;
  },
}));

vi.mock('@xterm/addon-fit', () => ({
  FitAddon: class {
    fit = vi.fn();
  },
}));
vi.mock('@xterm/addon-web-links', () => ({ WebLinksAddon: class {} }));
vi.mock('@xterm/xterm/css/xterm.css', () => ({}));

vi.mock('../api-url', () => ({
  getWsUrl: vi.fn().mockReturnValue('ws://localhost:3000'),
  getAuthTokenForRequest: vi.fn().mockReturnValue(''),
}));

const wsInstances: FakeWebSocket[] = [];

class FakeWebSocket {
  static OPEN = 1;
  readyState = FakeWebSocket.OPEN;
  binaryType = '';
  url: string;
  onopen: (() => void) | null = null;
  onmessage: ((e: MessageEvent) => void) | null = null;
  onclose: (() => void) | null = null;
  onerror: (() => void) | null = null;
  send = vi.fn();
  close = vi.fn();
  constructor(url: string) {
    this.url = url;
    wsInstances.push(this);
  }
}

class FakeResizeObserver {
  observe = vi.fn();
  disconnect = vi.fn();
  unobserve = vi.fn();
}

const latest = () => wsInstances[wsInstances.length - 1];

beforeEach(async () => {
  vi.clearAllMocks();
  wsInstances.length = 0;
  // Reset token mock to empty string so tests don't bleed into each other
  const { getAuthTokenForRequest } = await import('../api-url');
  (getAuthTokenForRequest as ReturnType<typeof vi.fn>).mockReturnValue('');
  vi.stubGlobal('WebSocket', FakeWebSocket);
  vi.stubGlobal('ResizeObserver', FakeResizeObserver);
  vi.stubGlobal('requestAnimationFrame', (cb: () => void) => {
    cb();
    return 0;
  });
});

afterEach(() => {
  vi.unstubAllGlobals();
});

describe('buildTerminalWsUrl', () => {
  it('returns /ws-terminal URL without token when token is empty', async () => {
    const { getAuthTokenForRequest } = await import('../api-url');
    (getAuthTokenForRequest as ReturnType<typeof vi.fn>).mockReturnValue('');
    expect(buildTerminalWsUrl()).toBe('ws://localhost:3000/ws-terminal');
  });

  it('appends token param when token is present', async () => {
    const { getAuthTokenForRequest } = await import('../api-url');
    (getAuthTokenForRequest as ReturnType<typeof vi.fn>).mockReturnValue(
      'abc123',
    );
    expect(buildTerminalWsUrl()).toContain('token=abc123');
  });
});

describe('TerminalPanel', () => {
  it('opens lazily, retains a hidden shell, and reconnects only on demand', () => {
    const { rerender } = render(<TerminalPanel open={false} />);
    expect(wsInstances).toHaveLength(0);
    rerender(<TerminalPanel open />);
    expect(wsInstances).toHaveLength(1);
    const first = latest();
    rerender(<TerminalPanel open={false} />);
    rerender(<TerminalPanel open />);
    expect(first.close).not.toHaveBeenCalled();
    act(() => first.onclose?.());
    expect(wsInstances).toHaveLength(1);
    fireEvent.click(screen.getByRole('button', { name: /reconnect/i }));
    expect(wsInstances).toHaveLength(2);
    expect(first.onmessage).toBeNull();
    expect(screen.queryByRole('button', { name: /reconnect/i })).toBeNull();
  });

  it('changes terminal chrome without restarting the terminal session', () => {
    const effectiveTheme = vi
      .spyOn(theme, 'getEffectiveTheme')
      .mockReturnValue('light');
    const { unmount } = render(<TerminalPanel />);
    const options = terminalOptions[terminalOptions.length - 1];
    expect(options.theme?.background).toBe('#fafafa');
    expect(options.theme?.green).toBe('#15803d');
    const count = wsInstances.length;
    effectiveTheme.mockReturnValue('dark');
    window.dispatchEvent(new CustomEvent('fibe_theme_changed'));
    expect(options.theme?.background).toBe('#09090b');
    expect(options.theme?.green).toBe('#4ade80');
    expect(wsInstances).toHaveLength(count);
    unmount();
    effectiveTheme.mockRestore();
  });

  it('renders the bash shell sub-header', () => {
    render(<TerminalPanel />);
    expect(screen.getByText('bash')).toBeTruthy();
    expect(screen.getByText(/fibe-agent/i)).toBeTruthy();
  });

  it('renders the fibe-agent subtitle', () => {
    render(<TerminalPanel />);
    expect(screen.getByText(/fibe-agent/i)).toBeTruthy();
  });

  // Note: close button is now handled by the parent RightDrawer component

  it('opens a WebSocket to /ws-terminal on mount', () => {
    render(<TerminalPanel onClose={vi.fn()} />);
    expect(latest().url).toContain('/ws-terminal');
  });

  it('URL does NOT include token= when token is empty', () => {
    render(<TerminalPanel onClose={vi.fn()} />);
    expect(latest().url).not.toContain('token=');
  });

  it('includes token in WebSocket URL when a token is present', async () => {
    const { getAuthTokenForRequest } = await import('../api-url');
    (getAuthTokenForRequest as ReturnType<typeof vi.fn>).mockReturnValue(
      'secret',
    );
    render(<TerminalPanel onClose={vi.fn()} />);
    expect(latest().url).toContain('token=secret');
  });

  it('sends initial resize message on WS open', () => {
    render(<TerminalPanel onClose={vi.fn()} />);
    latest().onopen?.();
    expect(latest().send).toHaveBeenCalledWith(
      JSON.stringify({ type: 'resize', cols: 80, rows: 24 }),
    );
  });

  it('resends a changed size when the first fit follows socket open', () => {
    let fit!: () => void;
    vi.stubGlobal('requestAnimationFrame', (cb: () => void) => { fit = cb; return 123; });
    render(<TerminalPanel onClose={vi.fn()} />);
    latest().onopen?.();
    const terminalSize = terminalSizes.at(-1)!;
    terminalSize.cols = 119;
    terminalSize.rows = 31;
    act(() => fit());
    expect(latest().send).toHaveBeenCalledTimes(2);
    expect(latest().send).toHaveBeenLastCalledWith(JSON.stringify({ type: 'resize', cols: 119, rows: 31 }));
  });

  it('never sends a pasted literal as a resize control frame', () => {
    render(<TerminalPanel onClose={vi.fn()} />);
    const data = JSON.stringify({ type: 'resize', cols: 1, rows: 501 });
    mockOnData.mock.calls[0][0](data);
    expect(latest().send).toHaveBeenCalledWith(new TextEncoder().encode(data));
  });

  it('ignores callbacks already queued when the terminal is disposed', () => {
    const { unmount } = render(<TerminalPanel onClose={vi.fn()} />);
    const { onopen, onmessage, onerror, onclose, send } = latest();
    const onData = mockOnData.mock.calls[0][0];
    unmount();
    onopen?.();
    onmessage?.(new MessageEvent('message', { data: 'late' }));
    onerror?.();
    onclose?.();
    onData('late');
    expect(mockWrite).not.toHaveBeenCalled();
    expect(send).not.toHaveBeenCalled();
  });

  it('disposes the terminal on unmount', () => {
    const { unmount } = render(<TerminalPanel onClose={vi.fn()} />);
    unmount();
    expect(mockDispose).toHaveBeenCalled();
  });

  it('closes the WebSocket on unmount', () => {
    const { unmount } = render(<TerminalPanel onClose={vi.fn()} />);
    unmount();
    expect(latest().close).toHaveBeenCalled();
  });

  it('writes incoming text messages to the terminal', () => {
    render(<TerminalPanel onClose={vi.fn()} />);
    latest().onmessage?.({ data: 'hello world' } as MessageEvent);
    expect(mockWrite).toHaveBeenCalledWith('hello world');
  });

  it('writes incoming ArrayBuffer messages as Uint8Array', () => {
    render(<TerminalPanel onClose={vi.fn()} />);
    latest().onmessage?.({ data: new ArrayBuffer(4) } as MessageEvent);
    expect(mockWrite).toHaveBeenCalledWith(expect.any(Uint8Array));
  });

  it('writes session-closed message when WebSocket closes', () => {
    render(<TerminalPanel onClose={vi.fn()} />);
    act(() => latest().onclose?.());
    expect(mockWrite).toHaveBeenCalledWith(
      expect.stringContaining('Terminal session closed'),
    );
  });

  it('writes connection-error message when WebSocket errors', () => {
    render(<TerminalPanel onClose={vi.fn()} />);
    latest().onerror?.();
    expect(mockWrite).toHaveBeenCalledWith(
      expect.stringContaining('could not connect'),
    );
  });

  it('sends keyboard input to WebSocket when connection is OPEN', () => {
    render(<TerminalPanel onClose={vi.fn()} />);
    const onDataCb = mockOnData.mock.calls[0]?.[0] as
      | ((d: string) => void)
      | undefined;
    expect(onDataCb).toBeDefined();
    latest().readyState = FakeWebSocket.OPEN;
    onDataCb?.('ls\r');
    expect(latest().send).toHaveBeenCalledWith('ls\r');
  });

  it('does NOT send keyboard input when WebSocket is not OPEN', () => {
    render(<TerminalPanel onClose={vi.fn()} />);
    const onDataCb = mockOnData.mock.calls[0]?.[0] as
      | ((d: string) => void)
      | undefined;
    latest().readyState = 3; // CLOSED
    onDataCb?.('ls\r');
    expect(latest().send).not.toHaveBeenCalled();
  });

  it('uses window resize events when ResizeObserver is unavailable', () => {
    vi.stubGlobal('ResizeObserver', undefined);
    const addEventListener = vi.spyOn(window, 'addEventListener');
    const removeEventListener = vi.spyOn(window, 'removeEventListener');

    const { unmount } = render(<TerminalPanel onClose={vi.fn()} />);

    expect(addEventListener).toHaveBeenCalledWith(
      'resize',
      expect.any(Function),
    );
    unmount();
    expect(removeEventListener).toHaveBeenCalledWith(
      'resize',
      expect.any(Function),
    );
  });
});
