import { en, type TranslationKey } from '../i18n/locales/en';
import { useState } from 'react';
import { RotateCw } from 'lucide-react';
import type { ProviderUsageSnapshot } from '@shared/types';
import { useI18n } from '../i18n';
import {
  CHAT_STATES,
  isRetryableError,
  providerIssue,
  truncateError,
} from './chat-state';

// Keep the original error in state for retry and provider classification.
const clientErrors = new Map<string, TranslationKey>([
  [en['chat.sessionActive'], 'chat.sessionActive'],
  [en['chat.takenOver'], 'chat.takenOver'],
  [en['chat.timedOut'], 'chat.timedOut'],
  [en['chat.unexpectedError'], 'chat.unexpectedError'],
  [en['chat.controlRejected'], 'chat.controlRejected'],
]);

export interface ChatErrorBannerProps {
  errorMessage: string | null;
  state: string;
  onRetry: () => void;
  onDismiss: () => void;
  usage?: ProviderUsageSnapshot | null;
  onSignIn?: () => void;
  onRefresh?: () => void;
  refreshing?: boolean;
}

function resetTime(
  usage: ProviderUsageSnapshot | null | undefined,
  locale: string,
) {
  const windows =
    usage?.windows.filter(
      (w) => w.status === 'rejected' || w.remaining_percent === 0,
    ) ?? [];
  const dates = windows.length
    ? windows.map((w) => w.resets_at)
    : [usage?.balance?.resets_at];
  const reset = Math.max(
    ...dates
      .map((date) => (date ? Date.parse(date) : 0))
      .filter(Number.isFinite),
  );
  if (reset <= Date.now()) return null;
  return new Date(reset).toLocaleString(locale, {
    dateStyle: 'medium',
    timeStyle: 'short',
  });
}

export function ChatErrorBanner({
  errorMessage,
  state,
  onRetry,
  onDismiss,
  usage,
  onSignIn,
  onRefresh,
  refreshing,
}: ChatErrorBannerProps) {
  const { t, locale } = useI18n();
  const [dismissed, setDismissed] = useState<string>();
  const error = state === CHAT_STATES.ERROR ? errorMessage : null;
  const issue = providerIssue(error);
  const auth = error ? issue === 'auth' : usage?.status === 'auth_required';
  const limited = error
    ? issue === 'limit'
    : usage?.status === 'exhausted' && !usage.using_overage;
  const reset = limited && resetTime(usage, locale);
  const notice = `${usage?.provider}-${usage?.status}-${usage?.observed_at}`;
  if (
    !error &&
    (state !== CHAT_STATES.AUTHENTICATED ||
      (!auth && !limited) ||
      dismissed === notice)
  )
    return null;
  const errorKey = error && clientErrors.get(error);
  const message = auth
    ? t('usage.signInNeeded')
    : limited
      ? [
          t('usage.status.exhausted'),
          reset ? t('usage.resets', { time: reset }) : t('usage.checkLimits'),
        ].join(' · ')
      : errorKey ? t(errorKey) : error;
  if (!message) return null;

  return (
    <div
      role="status"
      className="relative z-[1] flex shrink-0 flex-wrap items-center justify-between gap-2 px-4 py-2 bg-destructive/10 border-b border-border/50"
    >
      <span
        className="text-foreground text-sm flex-1 min-w-40 break-words"
        title={message}
      >
        {truncateError(message)}
      </span>
      <div className="flex items-center gap-2 shrink-0">
        {auth && onSignIn && (
          <button
            type="button"
            className="rounded-md bg-primary px-2.5 py-1.5 text-sm text-primary-foreground"
            onClick={onSignIn}
          >
            {t('usage.signIn')}
          </button>
        )}
        {limited && usage?.refreshable && onRefresh && (
          <button
            type="button"
            className="rounded-md p-1.5 hover:bg-muted"
            aria-label={t('usage.refresh')}
            disabled={refreshing}
            onClick={onRefresh}
          >
            <RotateCw
              className={refreshing ? 'size-4 animate-spin' : 'size-4'}
              aria-hidden
            />
          </button>
        )}
        {error && !auth && !limited && isRetryableError(error) && (
          <button
            type="button"
            onClick={onRetry}
            className="flex items-center gap-1.5 px-2.5 py-1.5 rounded-md text-sm font-medium bg-background/80 hover:bg-background border border-border text-foreground"
          >
            <RotateCw className="size-3.5" aria-hidden />
            {t('common.retry')}
          </button>
        )}
        <button
          type="button"
          onClick={() => {
            setDismissed(notice);
            if (error) onDismiss();
          }}
          className="text-muted-foreground hover:text-foreground text-sm"
        >
          {t('usage.dismiss')}
        </button>
      </div>
    </div>
  );
}
