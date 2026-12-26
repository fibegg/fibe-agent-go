import { useId, useRef } from 'react';
import { Gauge, RotateCw } from 'lucide-react';
import type { ProviderUsageSnapshot } from '@shared/types';
import { useI18n } from '../i18n';

interface ProviderUsagePillProps {
  snapshot: ProviderUsageSnapshot | null;
  refreshing?: boolean;
  onRefresh?: () => void;
}

export function ProviderUsagePill({
  snapshot,
  refreshing,
  onRefresh,
}: ProviderUsagePillProps) {
  const { locale, t } = useI18n();
  const details = useRef<HTMLDetailsElement>(null);
  const titleId = useId();
  const percent = new Intl.NumberFormat(locale, {
    style: 'percent',
    maximumFractionDigits: 1,
  });
  const remainingLabel = (value: number) =>
    value > 0 && value < 0.05
      ? `<${percent.format(0.001)}`
      : percent.format(value / 100);
  const integer = new Intl.NumberFormat(locale);
  const compact = new Intl.NumberFormat(locale, { notation: 'compact' });
  const primary = snapshot?.windows.find(
    (window) => window.id === snapshot.primary_window_id,
  );
  const balance = snapshot?.balance;
  const session = snapshot?.session_usage;
  const currency = (value: number, code: 'USD' | 'CNY') =>
    new Intl.NumberFormat(locale, { style: 'currency', currency: code }).format(
      value,
    );
  const balanceLabel = balance?.unlimited
    ? t('usage.unlimited')
    : balance?.remaining != null
      ? currency(balance.remaining, balance.currency)
      : null;
  const status = snapshot?.status ?? 'unknown';
  const shortLabel =
    status === 'auth_required' ||
    (!primary && status === 'exhausted' && !balanceLabel)
      ? t(`usage.status.${status}`)
      : primary
        ? `${primary.label} ${remainingLabel(primary.remaining_percent)}`
        : (balanceLabel ??
          (session
            ? t('usage.tokenCount', {
                count: compact.format(
                  session.input_tokens + session.output_tokens,
                ),
              })
            : t('usage.title')));
  const tone =
    status === 'exhausted' || status === 'auth_required'
      ? 'text-red-500 dark:text-red-400'
      : status === 'warning'
        ? 'text-amber-600 dark:text-amber-400'
        : 'text-muted-foreground';

  return (
    <details
      ref={details}
      className="min-w-0 shrink-0 sm:relative"
      onKeyDown={(event) => {
        if (event.key === 'Escape' && details.current?.open) {
          details.current.open = false;
          details.current.querySelector('summary')?.focus();
          event.stopPropagation();
        }
      }}
    >
      <summary
        className={`flex h-7 max-w-36 cursor-pointer list-none items-center gap-1.5 rounded-full border border-border px-2 text-[11px] font-medium tabular-nums hover:bg-muted focus-visible:outline focus-visible:outline-2 focus-visible:outline-primary [&::-webkit-details-marker]:hidden ${tone}`}
        aria-label={`${t('usage.title')} · ${shortLabel}`}
      >
        <Gauge aria-hidden className="size-3.5 shrink-0" />
        <span className="hidden truncate min-[400px]:inline">{shortLabel}</span>
      </summary>
      <section
        aria-labelledby={titleId}
        className="absolute right-2 top-full z-50 mt-2 sm:right-0 w-60 max-w-[calc(100vw-2rem)] rounded-xl border border-border bg-popover p-3 text-xs text-popover-foreground shadow-lg"
      >
        <div className="flex items-center justify-between gap-2">
          <h2 id={titleId} className="font-semibold">
            {snapshot?.plan_label ?? t('usage.title')}
          </h2>
          {onRefresh && snapshot?.refreshable !== false && (
            <button
              type="button"
              onClick={onRefresh}
              disabled={refreshing}
              title={t('usage.refresh')}
              aria-label={t('usage.refresh')}
              className="rounded-md p-1 text-muted-foreground hover:bg-muted disabled:opacity-60"
            >
              <RotateCw
                aria-hidden
                className={`size-3.5 ${refreshing ? 'animate-spin' : ''}`}
              />
            </button>
          )}
        </div>
        <p className={tone}>{t(`usage.status.${status}`)}</p>
        {!!snapshot?.windows.length && (
          <ul className="mt-2 space-y-2 border-t border-border pt-2">
            {snapshot.windows.map((window) => (
              <li key={window.id}>
                <div className="flex justify-between gap-2 tabular-nums">
                  <span>{window.label}</span>
                  <span>
                    {t('usage.remaining', {
                      value: remainingLabel(window.remaining_percent),
                    })}
                  </span>
                </div>
                {window.resets_at && (
                  <p className="mt-0.5 text-muted-foreground">
                    {t('usage.resets', {
                      time: new Date(window.resets_at).toLocaleString(locale, {
                        dateStyle: 'medium',
                        timeStyle: 'short',
                      }),
                    })}
                  </p>
                )}
              </li>
            ))}
          </ul>
        )}
        {balanceLabel && (
          <div className="mt-2 border-t border-border pt-2">
            <p>{t('usage.balance', { value: balanceLabel })}</p>
            {balance?.is_free_tier && (
              <p className="text-muted-foreground">{t('usage.freeTier')}</p>
            )}
          </div>
        )}
        {session && (
          <dl className="mt-2 grid grid-cols-[1fr_auto] gap-x-2 gap-y-1 border-t border-border pt-2 tabular-nums">
            <dt>{t('usage.input')}</dt>
            <dd>{integer.format(session.input_tokens)}</dd>
            <dt>{t('usage.output')}</dt>
            <dd>{integer.format(session.output_tokens)}</dd>
            <dt>{t('usage.cached')}</dt>
            <dd>{integer.format(session.cached_input_tokens)}</dd>
            {session.total_cost_usd !== null && (
              <>
                <dt>{t('usage.estimatedCost')}</dt>
                <dd>{currency(session.total_cost_usd, 'USD')}</dd>
              </>
            )}
          </dl>
        )}
      </section>
    </details>
  );
}
