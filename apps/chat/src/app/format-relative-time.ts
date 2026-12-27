import { getInitialLocale, translate } from './i18n';
const JUST_NOW_THRESHOLD_SEC = 5;

export function formatRelativeTime(timestamp: string | Date, now = Date.now(), locale = getInitialLocale()): string {
  const date = typeof timestamp === 'string' ? new Date(timestamp) : timestamp;
  const sec = Math.floor((now - date.getTime()) / 1000);
  if (sec < JUST_NOW_THRESHOLD_SEC) return translate('activity.justNow', {}, locale);
  if (sec < 60) return translate('activity.secondsAgo', { count: sec }, locale);
  const min = Math.floor(sec / 60);
  if (min < 60) return translate('conversation.minutesAgo', { count: min }, locale);
  const h = Math.floor(min / 60);
  if (h < 24) return translate('conversation.hoursAgo', { count: h }, locale);
  return date.toLocaleDateString(locale, { month: 'short', day: 'numeric' });
}
