import { translate } from './i18n';
import {
  Brain,
  FileCode,
  Loader2,
  MessageSquare,
  Sparkles,
  Terminal,
} from 'lucide-react';
import type { LucideIcon } from 'lucide-react';
import { ACTIVITY_BLOCK_VARIANTS } from './ui-classes';

export const HIDDEN_ACTIVITY_TYPES = new Set<string>(['AskUserQuestion']);

export function filterVisibleStoryItems(entries: StoryEntry[]): StoryEntry[] {
  return entries.filter((e) => !HIDDEN_ACTIVITY_TYPES.has(e.type));
}

export type StoryEntry = {
  id: string;
  type: string;
  message: string;
  timestamp: string | Date;
  details?: string;
  command?: string;
  path?: string;
};

export function commandRunEnd(
  entries: Array<StoryEntry & { _activityId?: string; _runId?: string }>,
  start: number,
): number {
  let end = start;
  while (
    end < entries.length &&
    entries[end].type === 'tool_call' &&
    entries[end]._activityId === entries[start]._activityId &&
    entries[end]._runId === entries[start]._runId
  ) end++;
  return end;
}

export function getActivityIcon(type: string): LucideIcon {
  switch (type) {
    case 'stream_start':
      return Sparkles;
    case 'reasoning_start':
    case 'reasoning_end':
      return Brain;
    case 'step':
      return Loader2;
    case 'file_created':
      return FileCode;
    case 'tool_call':
      return Terminal;
    case 'info':
      return MessageSquare;
    default:
      return MessageSquare;
  }
}

export function getActivityLabel(type: string): string {
  switch (type) {
    case 'stream_start':
      return translate('activity.started');
    case 'reasoning_start':
    case 'reasoning_end':
      return '';
    case 'step':
      return translate('activity.step');
    case 'file_created':
      return translate('activity.file');
    case 'tool_call':
      return translate('activity.command');
    case 'info':
      return translate('activity.info');
    default:
      return translate('activity.activity');
  }
}

export function getBlockVariant(entry: StoryEntry): keyof typeof ACTIVITY_BLOCK_VARIANTS {
  if (entry.type === 'stream_start') return 'stream_start';
  if (entry.type === 'reasoning_start' || entry.type === 'reasoning_end') return 'reasoning';
  if (entry.type === 'step') return 'step';
  if (entry.type === 'tool_call') return 'tool_call';
  if (entry.type === 'file_created') return 'file_created';
  if (entry.type === 'task_complete') return 'task_complete';
  return 'default';
}

export function formatSessionDurationMs(ms: number): string {
  if (ms < 1000) return translate('activity.seconds', { count: 0 });
  const sec = Math.floor(ms / 1000) % 60;
  const min = Math.floor(ms / 60_000) % 60;
  const h = Math.floor(ms / 3_600_000);
  const parts: string[] = [];
  if (h > 0) parts.push(translate('activity.hours', { count: h }));
  if (min > 0) parts.push(translate('activity.minutes', { count: min }));
  parts.push(translate('activity.seconds', { count: sec }));
  return parts.join(' ');
}

export function formatCompactInteger(n: number): string {
  if (n >= 1_000_000) {
    const v = n / 1_000_000;
    return v % 1 === 0 ? `${v}M` : `${v.toFixed(1)}M`;
  }
  if (n >= 1_000) {
    const v = n / 1_000;
    return v % 1 === 0 ? `${v}k` : `${v.toFixed(1)}k`;
  }
  return String(n);
}

export function toTimestampMs(ts: string | Date | undefined, fallback: string): number {
  if (!ts) return new Date(fallback).getTime();
  return typeof ts === 'string' ? new Date(ts).getTime() : (ts as Date).getTime();
}

export type SessionActivityEntryLike = { id: string; created_at: string; story?: StoryEntry[] };

const STORY_ID_PREFIX = 'story';

type ContentSignatureFields = {
  type?: string;
  message?: string;
  details?: string;
  command?: string;
  path?: string;
};

function contentSignature(e: ContentSignatureFields): string {
  return `${e.type ?? ''}|${e.message ?? ''}|${e.details ?? ''}|${e.command ?? ''}|${e.path ?? ''}`;
}

export function ensureUniqueStoryIds<T extends { id?: string } & ContentSignatureFields>(entries: T[]): T[] {
  const byId = new Map<string, { signature: string; nextSuffix: number }>();
  const result: T[] = [];
  for (let i = 0; i < entries.length; i++) {
    const e = entries[i]!;
    const id = e.id?.trim() || `${STORY_ID_PREFIX}-${i}`;
    const signature = contentSignature(e);
    const state = byId.get(id);
    if (state) {
      if (state.signature === signature) continue;
      const finalId = `${id}-${state.nextSuffix}`;
      state.nextSuffix += 1;
      result.push({ ...e, id: finalId });
    } else {
      byId.set(id, { signature, nextSuffix: 1 });
      result.push({ ...e, id });
    }
  }
  return result;
}

export function buildFullStoryItems(
  sessionActivity: SessionActivityEntryLike[],
  pastActivityFromMessages: SessionActivityEntryLike[],
  storyItems: StoryEntry[]
): StoryEntry[] {
  const fromSession = sessionActivity.flatMap((a) => (a.story ?? []).map((s) => ({ ...s })));
  const fromPast = pastActivityFromMessages.flatMap((a) => (a.story ?? []).map((s) => ({ ...s })));
  const combined = filterVisibleStoryItems([...fromPast, ...fromSession, ...storyItems]);
  return ensureUniqueStoryIds(combined);
}

export function computeSessionStats(
  sessionActivity: SessionActivityEntryLike[],
  pastActivityFromMessages: SessionActivityEntryLike[],
  storyItems: StoryEntry[],
  isStreaming: boolean
): { totalActions: number; completed: number; processing: number } {
  const fullStoryItems = buildFullStoryItems(sessionActivity, pastActivityFromMessages, storyItems);
  const totalActions = fullStoryItems.length;
  const completed = isStreaming ? Math.max(0, totalActions - 1) : totalActions;
  const processing = isStreaming ? 1 : 0;
  return { totalActions, completed, processing };
}
