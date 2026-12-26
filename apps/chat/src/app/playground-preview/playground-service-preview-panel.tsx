import {
  AlertTriangle,
  CheckCircle2,
  ExternalLink,
  Info,
  RefreshCcw,
  ShieldAlert,
  X,
} from 'lucide-react';
import { useEffect, useMemo, useState } from 'react';
import { useT } from '../i18n';
import type { PlaygroundPreviewService } from './playground-services';
import {
  fetchPreviewDiagnostics,
  type PreviewDiagnosticsResult,
} from './preview-diagnostics';

function previewSandbox(url: string): string {
  const base = 'allow-forms allow-modals allow-popups allow-popups-to-escape-sandbox allow-scripts allow-downloads';
  try {
    const target = new URL(url, window.location.href);
    if ((target.protocol === 'http:' || target.protocol === 'https:') && target.origin !== window.location.origin) {
      return base + ' allow-same-origin';
    }
  } catch {
    // Invalid or opaque targets get no access to the Agent origin.
  }
  return base;
}

export function PlaygroundServicePreviewPanel({
  services,
  initialServiceId,
  loading = false,
  onClose,
  onRefresh,
}: {
  services: PlaygroundPreviewService[];
  initialServiceId?: string | null;
  loading?: boolean;
  onClose: () => void;
  onRefresh?: () => void;
}) {
  const t = useT();
  const [selectedId, setSelectedId] = useState(initialServiceId ?? '');
  const [frameKey, setFrameKey] = useState(0);
  const [diagnostics, setDiagnostics] =
    useState<PreviewDiagnosticsResult | null>(null);
  const [diagnosticsLoading, setDiagnosticsLoading] = useState(false);
  const [diagnosticsError, setDiagnosticsError] = useState('');
  const [diagnosticsExpanded, setDiagnosticsExpanded] = useState(false);

  const selected = useMemo(() => {
    if (services.length === 0) return null;
    return services.find((service) => service.id === selectedId) ?? services[0];
  }, [selectedId, services]);

  const iframeKey = selected
    ? `${selected.id}:${frameKey}`
    : `empty:${frameKey}`;
  const criticalIssueCount =
    diagnostics?.issues.filter((issue) => issue.severity === 'error').length ??
    0;
  const warningIssueCount =
    diagnostics?.issues.filter((issue) => issue.severity === 'warning')
      .length ?? 0;
  const hasDiagnosticsDetails = Boolean(
    diagnosticsError || (diagnostics?.issues.length ?? 0) > 0,
  );

  useEffect(() => {
    setDiagnosticsExpanded(false);
    if (!selected) {
      setDiagnostics(null);
      setDiagnosticsError('');
      setDiagnosticsLoading(false);
      return;
    }

    const ac = new AbortController();
    setDiagnosticsLoading(true);
    setDiagnosticsError('');
    void fetchPreviewDiagnostics(selected.url, ac.signal)
      .then(setDiagnostics)
      .catch((error: unknown) => {
        if ((error as Error).name === 'AbortError') return;
        setDiagnostics(null);
        setDiagnosticsError(
          error instanceof Error
            ? error.message
            : t('preview.diagnosticsFailed'),
        );
      })
      .finally(() => {
        if (!ac.signal.aborted) setDiagnosticsLoading(false);
      });
    return () => ac.abort();
  }, [selected, frameKey, t]);

  const statusPillLabel = diagnosticsLoading
    ? t('preview.checking')
    : diagnosticsError
      ? t('common.error')
      : criticalIssueCount === 1
        ? t('preview.errorOne')
        : criticalIssueCount > 1
          ? t('preview.errorsCount', { count: criticalIssueCount })
          : warningIssueCount === 1
            ? t('preview.warningOne')
            : warningIssueCount > 1
              ? t('preview.warningsCount', { count: warningIssueCount })
              : t('preview.noIssues');

  return (
    <section
      className="flex h-full min-h-0 flex-col bg-background"
      aria-label={t('preview.title')}
    >
      <div className="flex min-h-[52px] shrink-0 items-center justify-between gap-2 border-b border-border/50 bg-card px-3 py-1.5 sm:px-4">
        <div className="flex min-w-0 flex-1 items-center gap-2">
          <h2 className="truncate text-sm font-semibold text-foreground">
            {t('preview.title')}
          </h2>
          {selected && (
            <button
              type="button"
              onClick={() => {
                if (hasDiagnosticsDetails || diagnosticsLoading) {
                  setDiagnosticsExpanded((v) => !v);
                }
              }}
              aria-expanded={diagnosticsExpanded}
              aria-label={t('preview.toggleDiagnostics')}
              title={t('preview.toggleDiagnostics')}
              className={`inline-flex shrink-0 items-center gap-1 rounded-full px-2 py-0.5 text-[11px] font-medium transition-colors ${
                criticalIssueCount > 0 || diagnosticsError
                  ? 'bg-red-500/15 text-red-300 hover:bg-red-500/25'
                  : warningIssueCount > 0
                    ? 'bg-amber-500/15 text-amber-300 hover:bg-amber-500/25'
                    : 'bg-emerald-500/15 text-emerald-300'
              } ${hasDiagnosticsDetails || diagnosticsLoading ? 'cursor-pointer' : 'cursor-default'}`}
            >
              {criticalIssueCount > 0 || diagnosticsError ? (
                <ShieldAlert className="size-3 shrink-0" aria-hidden />
              ) : warningIssueCount > 0 ? (
                <AlertTriangle className="size-3 shrink-0" aria-hidden />
              ) : (
                <CheckCircle2 className="size-3 shrink-0" aria-hidden />
              )}
              <span>{statusPillLabel}</span>
            </button>
          )}
          {services.length > 1 && (
            <div
              className="flex min-w-0 items-center gap-0.5 rounded-md border border-border/60 bg-background/50 p-0.5 overflow-x-auto"
              aria-label={t('preview.serviceSelector')}
            >
              {services.map((service) => (
                <button
                  key={service.id}
                  type="button"
                  onClick={() => setSelectedId(service.id)}
                  className={`max-w-24 sm:max-w-28 truncate rounded px-2 py-1 text-[11px] font-medium transition-colors ${
                    selected?.id === service.id
                      ? 'bg-primary/20 text-primary'
                      : 'text-muted-foreground hover:bg-primary/10 hover:text-foreground'
                  }`}
                  aria-pressed={selected?.id === service.id}
                  title={service.name}
                >
                  {service.name}
                </button>
              ))}
            </div>
          )}
        </div>
        <div className="flex shrink-0 items-center gap-1">
          <button
            type="button"
            onClick={() => {
              onRefresh?.();
              setDiagnostics(null);
              setDiagnosticsExpanded(false);
              setFrameKey((key) => key + 1);
            }}
            className="grid size-8 place-items-center rounded-md text-muted-foreground transition-colors hover:bg-primary/10 hover:text-primary"
            aria-label={t('preview.reload')}
            title={t('preview.reload')}
          >
            <RefreshCcw className="size-4" />
          </button>
          {selected && (
            <a
              href={selected.url}
              target="_blank"
              rel="noreferrer"
              className="grid size-8 place-items-center rounded-md text-muted-foreground transition-colors hover:bg-primary/10 hover:text-primary"
              aria-label={t('preview.openExternal')}
              title={t('preview.openExternal')}
            >
              <ExternalLink className="size-4" />
            </a>
          )}
          <button
            type="button"
            onClick={onClose}
            className="grid size-8 place-items-center rounded-md text-muted-foreground transition-colors hover:bg-primary/10 hover:text-primary"
            aria-label={t('common.close')}
            title={t('common.close')}
          >
            <X className="size-4" />
          </button>
        </div>
      </div>

      <div className="relative min-h-0 flex-1 bg-white">
        {selected ? (
          <>
            {diagnosticsExpanded && (
              <PreviewDiagnosticsBanner
                diagnostics={diagnostics}
                loading={diagnosticsLoading}
                error={diagnosticsError}
                onClose={() => setDiagnosticsExpanded(false)}
              />
            )}
            <iframe
              key={iframeKey}
              src={selected.url}
              title={t('preview.frameTitle', { service: selected.name })}
              className="h-full w-full border-0 bg-white"
              sandbox={previewSandbox(selected.url)}
            />
          </>
        ) : (
          <div className="grid h-full place-items-center bg-background px-6 text-center">
            <div className="max-w-sm">
              <p className="text-sm font-medium text-foreground">
                {loading ? t('preview.loading') : t('preview.emptyTitle')}
              </p>
              <p className="mt-2 text-xs leading-5 text-muted-foreground">
                {t('preview.emptyBody')}
              </p>
            </div>
          </div>
        )}
      </div>
    </section>
  );
}

function PreviewDiagnosticsBanner({
  diagnostics,
  loading,
  error,
  onClose,
}: {
  diagnostics: PreviewDiagnosticsResult | null;
  loading: boolean;
  error: string;
  onClose: () => void;
}) {
  const t = useT();
  const importantIssues =
    diagnostics?.issues.filter((issue) => issue.severity !== 'info').slice(0, 4) ??
    [];
  const infoIssues =
    diagnostics?.issues.filter((issue) => issue.severity === 'info').slice(0, 2) ??
    [];
  const visibleIssues =
    importantIssues.length > 0 ? importantIssues : infoIssues;

  if (loading && !diagnostics) {
    return (
      <div className="absolute left-3 right-3 top-3 z-10 flex items-center justify-between gap-2 rounded-lg border border-border bg-card px-3 py-2 text-xs text-muted-foreground shadow-lg shadow-black/20">
        <span>{t('preview.checkingDiagnostics')}</span>
        <button
          type="button"
          onClick={onClose}
          className="rounded p-0.5 text-muted-foreground hover:text-foreground"
          aria-label={t('common.close')}
        >
          <X className="size-3.5" />
        </button>
      </div>
    );
  }

  if (error) {
    return (
      <div className="absolute left-3 right-3 top-3 z-10 flex items-start justify-between gap-2 rounded-lg border border-amber-500/30 bg-card px-3 py-2 text-xs text-amber-200 shadow-lg shadow-black/20">
        <div className="flex items-start gap-2 min-w-0">
          <AlertTriangle className="mt-0.5 size-3.5 shrink-0 text-amber-300" />
          <span className="break-words">{error}</span>
        </div>
        <button
          type="button"
          onClick={onClose}
          className="rounded p-0.5 text-muted-foreground hover:text-foreground shrink-0"
          aria-label={t('common.close')}
        >
          <X className="size-3.5" />
        </button>
      </div>
    );
  }

  if (visibleIssues.length === 0) return null;

  return (
    <div
      role="region"
      aria-label={t('preview.diagnostics')}
      className="absolute left-3 right-3 top-3 z-10 max-h-48 overflow-auto rounded-lg border border-border bg-card p-3 text-xs shadow-xl shadow-black/30"
    >
      <div className="mb-2 flex items-center justify-between gap-2">
        <div className="flex items-center gap-1.5 font-medium text-foreground">
          <AlertTriangle className="size-3.5 text-amber-300" />
          <span>{t('preview.diagnostics')}</span>
        </div>
        <button
          type="button"
          onClick={onClose}
          className="rounded p-0.5 text-muted-foreground hover:text-foreground"
          aria-label={t('common.close')}
        >
          <X className="size-3.5" />
        </button>
      </div>
      <div className="divide-y divide-border/40">
        {visibleIssues.map((issue) => (
          <div
            key={`${issue.code}:${issue.detail}`}
            className="flex gap-2 py-1.5 first:pt-0 last:pb-0"
          >
            {issue.severity === 'error' ? (
              <ShieldAlert className="mt-0.5 size-3.5 shrink-0 text-red-300" />
            ) : issue.severity === 'warning' ? (
              <AlertTriangle className="mt-0.5 size-3.5 shrink-0 text-amber-300" />
            ) : (
              <Info className="mt-0.5 size-3.5 shrink-0 text-blue-300" />
            )}
            <div className="min-w-0">
              <div className="font-medium text-foreground">{issue.title}</div>
              <div className="mt-0.5 break-words text-muted-foreground">
                {issue.detail}
              </div>
            </div>
          </div>
        ))}
      </div>
    </div>
  );
}
