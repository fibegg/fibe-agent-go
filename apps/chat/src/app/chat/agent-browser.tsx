import { useCallback, useEffect, useRef, useState } from 'react';
import {
  ExternalLink,
  Globe2,
  Loader2,
  Maximize2,
  Minimize2,
  X,
} from 'lucide-react';
import { apiRequest, buildApiUrl, getAuthTokenForRequest } from '../api-url';
import { makeClientId } from '../browser-compat';
import { useT } from '../i18n';

type Phase =
  | 'off'
  | 'starting'
  | 'agent'
  | 'pausing'
  | 'waiting'
  | 'human'
  | 'ready'
  | 'busy'
  | 'interrupted'
  | 'stopping'
  | 'error';
type BrowserState = {
  phase: Phase;
  revision: string;
  keepOpen: boolean;
  stage?: 'preparing' | 'pulling' | 'launching' | 'connecting';
  resume?: boolean;
  reason?: string;
  error?: string;
  retryStop?: boolean;
};
type Action =
  | 'stop'
  | 'start'
  | 'take'
  | 'return'
  | 'cancel'
  | 'keep'
  | 'resume'
  | 'clear-data';
const busy = new Set<Phase>(['starting', 'stopping', 'pausing']);
const visible = new Set<Phase>(['human', 'agent', 'ready']);

function submitAdmission(ticket: string, target: string, popout: boolean) {
  const form = document.createElement('form');
  form.method = 'POST';
  form.action = buildApiUrl('/browser/admit');
  form.target = target;
  for (const [name, value] of Object.entries({
    ticket,
    window: popout ? '1' : '0',
    embed: popout ? '0' : '1',
  })) {
    const input = document.createElement('input');
    input.type = 'hidden';
    input.name = name;
    input.value = value;
    form.appendChild(input);
  }
  document.body.appendChild(form);
  form.submit();
  form.remove();
}

export function useAgentBrowser(conversationId: string, enabled: boolean) {
  const t = useT();
  const [snapshot, setSnapshot] = useState<{
    id: string;
    state: BrowserState;
  }>();
  const [open, setOpen] = useState(false);
  const [full, setFull] = useState(false);
  const [confirm, setConfirm] = useState(false);
  const [failed, setFailed] = useState(false);
  const [sending, setSending] = useState(false);
  const [reload, setReload] = useState(0);
  const seq = useRef(0);
  const scope = useRef(conversationId);
  scope.current = conversationId;
  const frame = useRef<HTMLIFrameElement>(null);
  const [frameName] = useState(() => 'fibe-browser-' + makeClientId());
  const state =
    enabled && snapshot?.id === conversationId ? snapshot.state : undefined;
  const phase = state?.phase;
  const refresh = useCallback(async () => {
    if (!enabled || !conversationId || !getAuthTokenForRequest()) return;
    const turn = ++seq.current;
    try {
      const response = await apiRequest(
        '/api/browser?conversationId=' + encodeURIComponent(conversationId),
      );
      const data = response.ok
        ? ((await response.json()) as BrowserState)
        : undefined;
      if (turn === seq.current && data?.phase)
        setSnapshot({ id: conversationId, state: data });
      if (turn === seq.current && [403, 404].includes(response.status))
        setSnapshot(undefined);
    } catch {
      if (turn === seq.current) setFailed(true);
    }
  }, [conversationId, enabled]);
  useEffect(() => {
    setOpen(false);
    setFull(false);
    setConfirm(false);
    setFailed(false);
    void refresh();
    window.addEventListener('fibe:browser', refresh);
    window.addEventListener('focus', refresh);
    return () => {
      seq.current++;
      window.removeEventListener('fibe:browser', refresh);
      window.removeEventListener('focus', refresh);
    };
  }, [refresh]);
  useEffect(() => {
    if (!phase || phase === 'off') return;
    const timer = window.setInterval(refresh, busy.has(phase) ? 1000 : 5000);
    return () => window.clearInterval(timer);
  }, [phase, refresh]);

  const post = useCallback(
    async (endpoint: string, fields: Record<string, unknown> = {}) => {
      const response = await apiRequest('/api/browser/' + endpoint, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          conversationId,
          revision: state?.revision,
          ...fields,
        }),
      });
      if (!response.ok) throw new Error('browser request failed');
      return response.json();
    },
    [conversationId, state?.revision],
  );

  const act = async (action: Action) => {
    setFailed(false);
    setSending(true);
    setConfirm(false);
    try {
      const data: BrowserState =
        action === 'clear-data'
          ? await post(action, { confirm: true })
          : action === 'start' || action === 'stop'
            ? await post(action)
            : await post('control', { action });
      if (scope.current !== conversationId) return;
      seq.current++;
      setSnapshot({ id: conversationId, state: data });
      if (action === 'start' || action === 'take') setOpen(true);
      if (action === 'return' || action === 'stop' || action === 'cancel') {
        setOpen(false);
        setFull(false);
      }
    } catch {
      if (scope.current === conversationId) setFailed(true);
    } finally {
      setSending(false);
      if (scope.current === conversationId) void refresh();
    }
  };
  useEffect(() => {
    if (!open || !phase || !visible.has(phase) || !frame.current) return;
    let active = true;
    const target = frameName;
    void post('admissions')
      .then(({ ticket }) => {
        if (active && frame.current?.name === target)
          submitAdmission(ticket, target, false);
      })
      .catch(() => {
        if (active) setFailed(true);
      });
    return () => {
      active = false;
    };
  }, [open, phase, post, reload, frameName]);

  if (!state || !phase) return { button: null, panel: null };
  const hide = () => {
    setOpen(false);
    setFull(false);
    setConfirm(false);
  };
  const pop = async () => {
    const target = 'fibe-browser-' + makeClientId();
    const popup = window.open('about:blank', target);
    if (!popup) {
      setFailed(true);
      return;
    }
    hide();
    try {
      const { ticket } = await post('admissions');
      submitAdmission(ticket, target, true);
    } catch {
      popup.close();
      setFailed(true);
      setOpen(true);
    }
  };
  const button = (
    <button
      type="button"
      aria-expanded={open}
      aria-label={t('browser.title')}
      title={t('browser.title')}
      className="relative flex size-9 shrink-0 items-center justify-center rounded-md text-muted-foreground hover:bg-primary/10 hover:text-primary"
      onClick={() => (open ? hide() : setOpen(true))}
    >
      <Globe2 className="size-4" />
      {phase !== 'off' && (
        <span className="absolute right-1.5 top-1.5 size-1.5 rounded-full bg-primary" />
      )}
    </button>
  );
  if (!open && (phase === 'off' || phase === 'busy'))
    return { button, panel: null };
  const primary =
    'rounded-md bg-primary px-3 py-1.5 text-xs font-medium text-primary-foreground disabled:opacity-50';
  const secondary =
    'rounded-md px-2 py-1.5 text-xs hover:bg-muted disabled:opacity-50';
  const showFrame = open && visible.has(phase);
  const panel = (
    <section
      aria-label={t('browser.title')}
      className={
        full && open
          ? 'fixed inset-0 z-50 flex flex-col bg-background'
          : 'flex shrink-0 flex-col border-b border-border bg-background'
      }
    >
      <div className="flex flex-wrap items-center gap-1 px-3 py-2">
        {busy.has(phase) ? (
          <Loader2 className="size-4 animate-spin" />
        ) : (
          <Globe2 className="size-4 text-primary" />
        )}
        <div className="mr-auto min-w-0 px-1 text-sm font-medium" role="status">
          {state.stage
            ? t(`browser.stage.${state.stage}`)
            : t(`browser.phase.${phase}`)}
          {state.reason && (
            <div className="max-w-prose break-words text-xs font-normal text-muted-foreground">
              {state.reason}
            </div>
          )}
        </div>
        {phase === 'off' && (
          <button
            type="button"
            className={secondary}
            onClick={() => setConfirm(true)}
          >
            {t('browser.clear')}
          </button>
        )}
        {(phase === 'off' || phase === 'interrupted') && !confirm && (
          <button
            type="button"
            className={primary}
            disabled={sending}
            onClick={() => act('start')}
          >
            {t('browser.open')}
          </button>
        )}
        {phase === 'ready' && state.resume && (
          <button
            type="button"
            className={primary}
            disabled={sending}
            onClick={() => act('resume')}
          >
            {t('browser.resume')}
          </button>
        )}
        {phase === 'agent' && !open && (
          <button
            type="button"
            className={secondary}
            onClick={() => setOpen(true)}
          >
            {t('browser.watch')}
          </button>
        )}
        {phase === 'human' && !open && (
          <button
            type="button"
            className={primary}
            onClick={() => setOpen(true)}
          >
            {t('browser.reopen')}
          </button>
        )}
        {['agent', 'ready', 'waiting'].includes(phase) && (
          <button
            type="button"
            disabled={sending}
            className={primary}
            onClick={() => act('take')}
          >
            {t('browser.take')}
          </button>
        )}
        {phase === 'human' && (
          <button
            type="button"
            disabled={sending}
            className={primary}
            onClick={() => act('return')}
          >
            {t('browser.return')}
          </button>
        )}
        {showFrame && (
          <>
            {phase === 'agent' && (
              <button
                type="button"
                className={secondary}
                disabled={sending}
                aria-pressed={state.keepOpen}
                onClick={() => act('keep')}
              >
                {state.keepOpen ? '✓ ' : ''}
                {t('browser.keep')}
              </button>
            )}
            <button
              type="button"
              className={secondary}
              aria-label={t('browser.pop')}
              title={t('browser.pop')}
              onClick={pop}
            >
              <ExternalLink className="size-4" />
            </button>
            <button
              type="button"
              className={secondary}
              aria-label={t('browser.resize')}
              title={t('browser.resize')}
              onClick={() => setFull(!full)}
            >
              {full ? (
                <Minimize2 className="size-4" />
              ) : (
                <Maximize2 className="size-4" />
              )}
            </button>
          </>
        )}
        {!['busy', 'off', 'stopping'].includes(phase) && (
          <button
            type="button"
            className={secondary}
            disabled={sending}
            onClick={() => act('stop')}
          >
            {t(
              phase === 'waiting' || phase === 'interrupted'
                ? 'browser.cancel'
                : 'browser.stop',
            )}
          </button>
        )}
        {open && (
          <button
            type="button"
            aria-label={t('browser.hide')}
            title={t('browser.hide')}
            className={secondary}
            onClick={hide}
          >
            <X className="size-4" />
          </button>
        )}
      </div>
      {(phase === 'off' ||
        phase === 'starting' ||
        (phase === 'agent' && !open)) && (
        <div className="px-4 pb-3 text-xs text-muted-foreground">
          {confirm ? (
            <>
              {t('browser.eraseWarning')}{' '}
              <button
                type="button"
                className={secondary}
                onClick={() => setConfirm(false)}
              >
                {t('browser.cancel')}
              </button>{' '}
              <button
                type="button"
                className={primary}
                disabled={sending}
                onClick={() => act('clear-data')}
              >
                {t('browser.erase')}
              </button>
            </>
          ) : (
            t('browser.privacy')
          )}
        </div>
      )}
      {(failed || state.error) && (
        <div className="px-4 pb-2 text-sm" role="alert">
          {state.error || t('browser.failed')}{' '}
          <button
            type="button"
            className={secondary}
            onClick={() => {
              setFailed(false);
              if (phase === 'error') {
                void act(state.retryStop ? 'stop' : 'start');
                return;
              }
              setReload((n) => n + 1);
              void refresh();
            }}
          >
            {t('browser.retry')}
          </button>
        </div>
      )}
      {showFrame && (
        <iframe
          name={frameName}
          ref={frame}
          title={t('browser.title')}
          className={
            full ? 'w-full flex-1 border-0' : 'h-[44dvh] w-full border-0'
          }
        />
      )}
    </section>
  );
  return { button, panel };
}
