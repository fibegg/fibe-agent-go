import { getInitialLocale, translate } from './i18n';
import type React from 'react';
import {
  parseThinkingSegmentsWithAgreement,
} from './thinking-failure-patterns';
import { getActivityLabel } from './agent-thinking-utils';
import type { StoryEntry } from './agent-thinking-utils';

export const SINGLE_ROW_TYPES = new Set<string>(['stream_start', 'step', 'tool_call', 'file_created']);

export const ACTIVITY_TYPE_FILTERS = [
  'reasoning',
  'stream_start',
  'step',
  'tool_call',
  'file_created',
  'task_complete',
] as const;

export function getTypeFilterLabel(key: string | null): string {
  if (key === 'reasoning') return translate('activity.reasoning');
  if (key === 'task_complete') return translate('activity.complete');
  return (getActivityLabel(key ?? '') || key) ?? '';
}

export const BADGE_ACTIVE_STYLES: Record<string, string> = {
  reasoning: 'bg-primary/20 text-primary border-primary/40',
  stream_start: 'bg-blue-500/20 text-blue-300 border-blue-500/40',
  step: 'bg-zinc-500/20 text-zinc-300 border-zinc-500/40',
  tool_call: 'bg-primary/20 text-primary border-amber-500/40',
  file_created: 'bg-green-500/20 text-green-300 border-green-500/40',
  task_complete: 'bg-green-500/20 text-green-300 border-green-500/40',
};

export const BADGE_INACTIVE_STYLES: Record<string, string> = {
  reasoning: 'hover:bg-primary/10 hover:text-primary hover:border-primary/30',
  stream_start: 'hover:bg-blue-500/10 hover:text-blue-400 hover:border-blue-500/30',
  step: 'hover:bg-zinc-500/10 hover:text-zinc-400 hover:border-zinc-500/30',
  tool_call: 'hover:bg-primary/10 hover:text-amber-400 hover:border-amber-500/30',
  file_created: 'hover:bg-green-500/10 hover:text-green-400 hover:border-green-500/30',
  task_complete: 'hover:bg-green-500/10 hover:text-green-400 hover:border-green-500/30',
};

export function commandLabel(entry: StoryEntry): string {
  if (entry.command) return entry.command;
  const msg = entry.message?.trim();
  if (msg && msg !== '{}') return msg.replace(/^Ran\s+/i, '');
  return getActivityLabel(entry.type) || entry.type;
}

export function getCopyableStoryText(story: StoryEntry): string {
  const label = getActivityLabel(story.type) ?? story.type;
  const time = story.timestamp ? new Date(story.timestamp).toLocaleString(getInitialLocale()) : '';
  const parts = [`${label}${time ? ` · ${time}` : ''}`];
  if (story.message?.trim()) parts.push(story.message.trim());
  if (story.details?.trim() && String(story.details).trim() !== '{}') parts.push(story.details.trim());
  if (story.type === 'tool_call' && story.command) parts.push(`$ ${story.command}`);
  if (story.type === 'file_created' && story.path) parts.push(story.path);
  return parts.join('\n\n');
}

export function getCopyableActivityText(stories: StoryEntry[]): string {
  return stories.map(getCopyableStoryText).join('\n\n---\n\n');
}

export function escapeRegex(s: string): string {
  return s.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
}

const HIGHLIGHT_MARK_CLASS =
  'bg-yellow-300 text-slate-950 dark:bg-yellow-300 dark:text-slate-950 font-semibold rounded-sm px-0.5 ring-1 ring-yellow-500/60';
const SUSPICIOUS_SEGMENT_CLASS =
  'underline decoration-rose-400/80 decoration-dotted underline-offset-2 bg-rose-500/10 text-rose-700 dark:text-rose-200 rounded-sm px-0.5';
const AGREEMENT_SEGMENT_CLASS =
  'underline decoration-emerald-400/70 underline-offset-2 bg-emerald-500/10 text-emerald-700 dark:text-emerald-200 rounded-sm px-0.5';
const UNCERTAINTY_SEGMENT_CLASS =
  'underline decoration-violet-400/70 decoration-dashed underline-offset-2 bg-violet-500/10 text-violet-700 dark:text-violet-200 rounded-sm px-0.5';
const QUESTION_SEGMENT_CLASS =
  'underline decoration-sky-400/70 underline-offset-2 bg-sky-500/10 text-sky-700 dark:text-sky-200 rounded-sm px-0.5';

export function highlightText(text: string, query: string): React.ReactNode {
  if (!query.trim()) return text;
  const escaped = escapeRegex(query.trim());
  const re = new RegExp(`(${escaped})`, 'gi');
  const parts = text.split(re);
  return parts.map((part, i) =>
    i % 2 === 1 ? (
      <mark key={i} className={HIGHLIGHT_MARK_CLASS}>
        {part}
      </mark>
    ) : (
      part
    )
  );
}

export function reasoningBodyWithHighlights(
  details: string,
  query: string,
  showAutoHighlights = true,
): React.ReactNode {
  if (!showAutoHighlights) {
    return highlightText(details, query);
  }
  const segments = parseThinkingSegmentsWithAgreement(details);
  if (segments.length === 0) return details;
  return (
    <>
      {segments.map((seg, i) => {
        const inner = highlightText(seg.text, query);
        if (seg.kind === 'suspicious')
          return (
            <mark key={i} className={SUSPICIOUS_SEGMENT_CLASS} title={translate('activity.suspicious')}>
              {inner}
            </mark>
          );
        if (seg.kind === 'agreement')
          return (
            <mark key={i} className={AGREEMENT_SEGMENT_CLASS} title={translate('activity.agreement')}>
              {inner}
            </mark>
          );
        if (seg.kind === 'uncertainty')
          return (
            <mark key={i} className={UNCERTAINTY_SEGMENT_CLASS} title={translate('activity.uncertainty')}>
              {inner}
            </mark>
          );
        if (seg.kind === 'question')
          return (
            <mark key={i} className={QUESTION_SEGMENT_CLASS} title={translate('activity.question')}>
              {inner}
            </mark>
          );
        return <span key={i}>{inner}</span>;
      })}
    </>
  );
}
