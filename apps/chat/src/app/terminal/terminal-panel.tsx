import { useEffect, useRef, useState } from 'react';
import { Terminal } from '@xterm/xterm';
import { FitAddon } from '@xterm/addon-fit';
import { WebLinksAddon } from '@xterm/addon-web-links';

import { getWsUrl, getAuthTokenForRequest } from '../api-url';
import { useT, translate } from '../i18n';
import { getEffectiveTheme, onThemeChanged } from '../theme';

import '@xterm/xterm/css/xterm.css';

const TERMINAL_OPTIONS = {
  cursorBlink: true,
  fontSize: 13,
  fontFamily:
    '"JetBrains Mono Variable", "JetBrains Mono", "Fira Code", "Cascadia Code", Menlo, monospace',
  allowProposedApi: true,
  scrollback: 5000,
  theme: {
    black: '#1e293b',
    red: '#f87171',
    green: '#4ade80',
    yellow: '#facc15',
    blue: '#818cf8',
    magenta: '#c084fc',
    cyan: '#22d3ee',
    white: '#e2e8f0',
    brightBlack: '#475569',
    brightRed: '#fca5a5',
    brightGreen: '#86efac',
    brightYellow: '#fde047',
    brightBlue: '#a5b4fc',
    brightMagenta: '#d8b4fe',
    brightCyan: '#67e8f9',
    brightWhite: '#f8fafc',
  },
} as const;

export function buildTerminalWsUrl(): string {
  const token = getAuthTokenForRequest();
  const base = getWsUrl();
  return token
    ? `${base}/ws-terminal?token=${encodeURIComponent(token)}`
    : `${base}/ws-terminal`;
}

interface TerminalPanelProps {
  open?: boolean;
  onClose?: () => void;
}

export function TerminalPanel({
  open = true,
}: TerminalPanelProps) {
  const t = useT();
  // RightDrawer stays mounted while hidden. Keep a running shell between
  // visits, but never allocate one until this drawer is first opened.
  const [started, setStarted] = useState(open);
  const [closed, setClosed] = useState(false);
  const [attempt, setAttempt] = useState(0);
  useEffect(() => {
    if (open) setStarted(true);
  }, [open]);
  const containerRef = useRef<HTMLDivElement | null>(null);
  const termRef = useRef<Terminal | null>(null);
  const fitAddonRef = useRef<FitAddon | null>(null);
  const wsRef = useRef<WebSocket | null>(null);

  useEffect(() => {
    const container = containerRef.current;
    if (!container || !started) return;

    const browserTheme = () => {
      const dark = getEffectiveTheme() === 'dark';
      return {
        ...TERMINAL_OPTIONS.theme,
        background: dark ? '#09090b' : '#fafafa',
        foreground: dark ? '#fafafa' : '#18181b',
        cursor: dark ? '#fafafa' : '#18181b',
        cursorAccent: dark ? '#09090b' : '#fafafa',
        selectionBackground: dark ? '#3f3f46' : '#e4e4e7',
        ...(dark
          ? {}
          : {
              red: '#b91c1c',
              green: '#15803d',
              yellow: '#a16207',
              blue: '#4338ca',
              magenta: '#7e22ce',
              cyan: '#0e7490',
              white: '#71717a',
              brightBlack: '#71717a',
              brightRed: '#dc2626',
              brightGreen: '#16a34a',
              brightYellow: '#b45309',
              brightBlue: '#4f46e5',
              brightMagenta: '#9333ea',
              brightCyan: '#0891b2',
              brightWhite: '#18181b',
            }),
      };
    };
    const term = new Terminal({ ...TERMINAL_OPTIONS, theme: browserTheme() });
    const unsubscribeTheme = onThemeChanged(() => {
      term.options.theme = browserTheme();
    });
    const fitAddon = new FitAddon();
    term.loadAddon(fitAddon);
    term.loadAddon(new WebLinksAddon());
    term.open(container);

    termRef.current = term;
    fitAddonRef.current = fitAddon;

    const ws = new WebSocket(buildTerminalWsUrl());
    wsRef.current = ws;
    ws.binaryType = 'arraybuffer';

    let disposed = false;
    let lastSize = '';
    const sendSize = () => {
      if (disposed || ws.readyState !== WebSocket.OPEN) return;
      const frame = JSON.stringify({ type: 'resize', cols: term.cols, rows: term.rows });
      if (frame !== lastSize) {
        ws.send(frame);
        lastSize = frame;
      }
    };
    const fit = () => {
      if (disposed) return;
      try {
        fitAddon.fit();
        if (lastSize) sendSize();
      } catch {
        // The container may still be hidden or detached.
      }
    };
    const fitFrame = requestAnimationFrame(fit);
    ws.onopen = sendSize;

    ws.onmessage = ({ data }) => {
      if (disposed) return;
      term.write(
        typeof data === 'string' ? data : new Uint8Array(data as ArrayBuffer),
      );
    };

    ws.onclose = () => {
      if (disposed) return;
      setClosed(true);
      term.write(`\r\n\x1b[90m[${translate('terminal.closed')}]\x1b[0m\r\n`);
    };

    ws.onerror = () => {
      if (disposed) return;
      term.write(
        `\r\n\x1b[31m[${translate('terminal.wsError')}]\x1b[0m\r\n`,
      );
    };

    const onDataDisposable = term.onData((data) => {
      if (disposed || ws.readyState !== WebSocket.OPEN) return;
      // Preserve text input for ordinary keystrokes. A literal JSON paste
      // must stay stdin even if its bytes match a resize control message.
      ws.send(data.startsWith('{') ? new TextEncoder().encode(data) : data);
    });

    let resizeTimeout: ReturnType<typeof setTimeout> | null = null;
    const doResize = () => {
      if (disposed) return;
      if (resizeTimeout) clearTimeout(resizeTimeout);
      resizeTimeout = setTimeout(fit, 50);
    };
    const ro =
      typeof ResizeObserver === 'undefined'
        ? null
        : new ResizeObserver(doResize);
    if (ro) {
      ro.observe(container);
    } else {
      window.addEventListener('resize', doResize);
    }

    // On mobile: refit when virtual keyboard appears/disappears
    const vv = window.visualViewport;
    if (vv) vv.addEventListener('resize', doResize);

    return () => {
      disposed = true;
      unsubscribeTheme();
      if (resizeTimeout) clearTimeout(resizeTimeout);
      ro?.disconnect();
      if (!ro) window.removeEventListener('resize', doResize);
      if (vv) vv.removeEventListener('resize', doResize);
      onDataDisposable.dispose();
      cancelAnimationFrame(fitFrame);
      ws.onclose = ws.onmessage = ws.onerror = ws.onopen = null;
      ws.close();
      term.dispose();
      wsRef.current = null;
      termRef.current = null;
      fitAddonRef.current = null;
    };
  }, [attempt, started]);

  return (
    <div className="flex flex-col h-full min-h-0 bg-background">
      {/* ── Sub-header: shell info bar ────────────────────────── */}
      <div className="flex items-center gap-2 px-3 py-1 bg-background border-b border-border shrink-0">
        <span className="text-[10px] font-medium text-primary/70 tracking-wide">
          bash
        </span>
        <span className="text-[10px] text-muted-foreground/40">·</span>
        <span className="text-[10px] text-muted-foreground/50">fibe-agent</span>
        {closed && (
          <button
            type="button"
            className="ml-auto text-xs text-primary hover:underline"
            onClick={() => {
              setClosed(false);
              setAttempt((value) => value + 1);
            }}
          >
            {t('header.reconnect')}
          </button>
        )}
      </div>

      {/* ── xterm.js mount point ──────────────────────────────── */}
      <div
        ref={containerRef}
        className="flex-1 min-h-0 overflow-hidden px-2 py-1"
        style={{ background: 'var(--background)' }}
        aria-label={t('header.terminal')}
      />
    </div>
  );
}
