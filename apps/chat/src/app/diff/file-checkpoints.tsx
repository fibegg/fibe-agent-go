import { useCallback, useEffect, useRef, useState } from 'react';
import { ChevronRight, History, RefreshCw } from 'lucide-react';
import { API_PATHS } from '@shared/api-paths';
import type {
  CheckpointPreview,
  CheckpointRequest,
  FileCheckpoint,
} from '@shared/file-checkpoints';
import { apiRequest } from '../api-url';
import { useI18n } from '../i18n';

interface Props {
  conversationId: string;
  repo: string;
  onRestore: () => void;
  mode?: 'inline' | 'tab';
}

export function FileCheckpoints({
  conversationId,
  repo,
  onRestore,
  mode = 'inline',
}: Props) {
  const { t, locale } = useI18n();
  const isTab = mode === 'tab';
  const [open, setOpen] = useState(isTab);
  const [entries, setEntries] = useState<FileCheckpoint[]>([]);
  const [preview, setPreview] = useState<
    (CheckpointPreview & { id: string }) | null
  >(null);
  const [selected, setSelected] = useState<string[]>([]);
  const [busy, setBusy] = useState(false);
  const [message, setMessage] = useState('');
  const reviewing = entries.find((entry) => entry.id === preview?.id);
  const onRestoreRef = useRef(onRestore);
  onRestoreRef.current = onRestore;

  const run = useCallback(
    async (request: CheckpointRequest) => {
      setBusy(true);
      setMessage('');
      setSelected([]);
      setPreview(null);
      try {
        const response = await apiRequest(API_PATHS.PLAYGROUNDS_CHECKPOINTS, {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify(request),
        });
        if (!response.ok) {
          const error = await response.json().catch(() => null);
          setMessage(
            error?.message === 'AGENT_BUSY'
              ? t('session.busy')
              : response.status === 409
                ? t('checkpoint.changed')
                : t('checkpoint.failed'),
          );
          return;
        }
        const result = await response.json();
        if (request.action === 'preview') {
          setPreview({ id: request.id, ...result });
        } else {
          setEntries(result);
          if (request.action === 'restore')
            setMessage(t('checkpoint.restored'));
          if (request.action === 'save') setMessage(t('checkpoint.saved'));
        }
      } catch {
        setMessage(t('checkpoint.failed'));
      } finally {
        if (request.action === 'restore') onRestoreRef.current();
        setBusy(false);
      }
    },
    [t],
  );

  const refresh = useCallback(() => {
    void run({ conversationId, repo, action: 'list' });
  }, [conversationId, repo, run]);

  useEffect(() => {
    if (isTab) {
      refresh();
    }
  }, [isTab, refresh]);

  const scope = { conversationId, repo };
  const button = 'text-primary disabled:opacity-40 hover:underline';

  const body = (
    <div className={isTab ? 'flex-1 min-h-0 overflow-y-auto px-3 py-2.5 space-y-2' : 'mt-2 space-y-2'}>
      {message && <p role="status">{message}</p>}
      {!preview ? (
        <>
          <p className="text-muted-foreground">{t('checkpoint.hint')}</p>
          {entries.map((entry) => (
            <button
              type="button"
              key={entry.id}
              disabled={busy}
              className="flex w-full items-center gap-2 rounded-md px-2 py-1.5 text-left hover:bg-primary/10 hover:text-primary transition-colors"
              onClick={() =>
                void run({ ...scope, action: 'preview', id: entry.id })
              }
            >
              <span>{t(`checkpoint.${entry.kind}`)}</span>
              <time
                className="ml-auto text-muted-foreground"
                dateTime={entry.createdAt}
              >
                {new Date(entry.createdAt).toLocaleString(locale)}
              </time>
              <ChevronRight className="size-3 shrink-0" aria-hidden />
            </button>
          ))}
        </>
      ) : (
        <>
          {reviewing && (
            <p className="font-medium">
              {t(`checkpoint.${reviewing.kind}`)} ·{' '}
              <time dateTime={reviewing.createdAt}>
                {new Date(reviewing.createdAt).toLocaleString(locale)}
              </time>
            </p>
          )}
          <p>
            {preview.files.length
              ? t('checkpoint.choose')
              : t('checkpoint.empty')}
          </p>
          {preview.files.map(({ path, action }) => (
            <label key={path} className="flex items-start gap-2 py-0.5">
              <input
                type="checkbox"
                className="accent-primary mt-0.5"
                checked={selected.includes(path)}
                disabled={
                  action === 'blocked' ||
                  (selected.length >= 100 && !selected.includes(path))
                }
                onChange={(event) =>
                  setSelected(
                    event.target.checked
                      ? [...selected, path]
                      : selected.filter((p) => p !== path),
                  )
                }
              />
              <span className="break-all whitespace-pre-wrap" dir="auto">
                {path}
              </span>
              <span
                className={`ml-auto shrink-0 ${action === 'delete' ? 'text-red-400' : 'text-muted-foreground'}`}
              >
                {t(`checkpoint.${action}`)}
              </span>
            </label>
          ))}
          <div className="sticky bottom-0 flex justify-end gap-4 py-2 bg-[#0d0d14] border-t border-primary/10 mt-2">
            <button
              type="button"
              className="text-muted-foreground hover:text-foreground"
              onClick={() => setPreview(null)}
            >
              {t('common.cancel')}
            </button>
            {preview.files.length > 0 && (
              <button
                type="button"
                disabled={!selected.length || busy}
                className="rounded bg-primary/15 text-primary px-2.5 py-1 font-medium disabled:opacity-40 hover:bg-primary/25"
                onClick={() =>
                  void run({
                    ...scope,
                    action: 'restore',
                    confirm: true,
                    id: preview.id,
                    revision: preview.revision,
                    files: selected,
                  })
                }
              >
                {t('checkpoint.apply', { count: selected.length })}
              </button>
            )}
          </div>
        </>
      )}
    </div>
  );

  if (isTab) {
    return (
      <section
        className="flex flex-1 min-h-0 flex-col overflow-hidden text-[11px]"
        aria-label={t('checkpoint.title')}
      >
        <div className="flex shrink-0 items-center justify-between gap-3 border-b border-primary/10 px-3 py-2">
          <div className="flex items-center gap-1.5 text-muted-foreground">
            <History className="size-3.5 text-primary" aria-hidden />
            <span className="font-medium text-foreground">
              {t('checkpoint.title')}
            </span>
          </div>
          <div className="flex items-center gap-3">
            <button
              type="button"
              className={button}
              disabled={busy}
              onClick={() => void run({ ...scope, action: 'save' })}
            >
              {t('checkpoint.save')}
            </button>
            <button
              type="button"
              className={button}
              disabled={busy}
              aria-label={t('diff.refresh')}
              onClick={refresh}
            >
              <RefreshCw
                className={busy ? 'size-3 animate-spin' : 'size-3'}
                aria-hidden
              />
            </button>
          </div>
        </div>
        {body}
      </section>
    );
  }

  return (
    <section className="shrink-0 max-h-[40dvh] overflow-y-auto border-b border-primary/10 px-3 py-1.5 text-[11px]">
      <div className="flex items-center gap-3">
        <button
          type="button"
          className="flex items-center gap-1.5 text-muted-foreground hover:text-primary mr-auto"
          aria-expanded={open}
          onClick={() => {
            if (!open) refresh();
            setOpen(!open);
          }}
        >
          <ChevronRight
            className={open ? 'size-3 rotate-90' : 'size-3'}
            aria-hidden
          />
          <History className="size-3" aria-hidden />
          {t('checkpoint.title')}
        </button>
        {open && (
          <>
            <button
              type="button"
              className={button}
              disabled={busy}
              onClick={() => void run({ ...scope, action: 'save' })}
            >
              {t('checkpoint.save')}
            </button>
            <button
              type="button"
              className={button}
              disabled={busy}
              aria-label={t('diff.refresh')}
              onClick={refresh}
            >
              <RefreshCw
                className={busy ? 'size-3 animate-spin' : 'size-3'}
                aria-hidden
              />
            </button>
          </>
        )}
      </div>
      {open && body}
    </section>
  );
}
