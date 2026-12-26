import {
  Brain,
  ChevronDown,
  ChevronRight,
  Copy,
  Highlighter,
  Loader2,
  CirclePlay,
  Terminal,
} from 'lucide-react';
import { createPortal } from 'react-dom';
import { useEffect, useRef, useState } from 'react';
import { CountUpNumber } from './count-up-number';
import {
  commandRunEnd,
  getActivityIcon,
  getBlockVariant,
  type StoryEntry,
} from './agent-thinking-utils';
import {
  highlightText,
  reasoningBodyWithHighlights,
  commandLabel,
  SINGLE_ROW_TYPES,
} from './activity-review-utils';
import { formatRelativeTime } from './format-relative-time';
import {
  ACTIVITY_BLOCK_BASE,
  ACTIVITY_BLOCK_VARIANTS,
  ACTIVITY_BODY,
  ACTIVITY_ICON_COLOR,
  ACTIVITY_LABEL,
  ACTIVITY_MONO,
  ACTIVITY_TIMESTAMP,
  FLEX_ROW_CENTER,
  FLEX_ROW_CENTER_WRAP,
  TREE_NODE_BASE,
  TREE_NODE_SELECTED,
} from './ui-classes';
import { PANEL_HEADER_MIN_HEIGHT_PX } from './layout-constants';
import { useT, type TranslationKey } from './i18n';
import { safeScrollIntoView } from './browser-compat';

function localizedActivityLabel(
  type: string,
  t: (key: TranslationKey, params?: Record<string, string | number>) => string,
): string {
  if (type === 'stream_start') return t('activity.started');
  if (
    type === 'reasoning_start' ||
    type === 'reasoning_end' ||
    type === 'reasoning'
  )
    return t('activity.reasoning');
  if (type === 'step') return t('activity.step');
  if (type === 'file_created') return t('activity.file');
  if (type === 'tool_call') return t('activity.command');
  if (type === 'task_complete') return t('activity.complete');
  if (type === 'info') return t('activity.info');
  return t('activity.activity');
}

export function StoryListRow({
  story,
  isSelected,
  onSelect,
}: {
  story: StoryEntry;
  isSelected: boolean;
  onSelect: () => void;
}) {
  const t = useT();
  const Icon = getActivityIcon(story.type);
  const label = localizedActivityLabel(story.type, t);
  const iconColor =
    ACTIVITY_ICON_COLOR[story.type] ?? ACTIVITY_ICON_COLOR.default;
  const summary =
    story.type === 'file_created'
      ? (story.path ??
        (story.details?.trim() !== '{}' ? story.details : undefined) ??
        story.message ??
        label)
      : story.type === 'tool_call'
        ? commandLabel(story)
        : story.type === 'reasoning_start' || story.type === 'reasoning_end'
          ? (story.details ?? '').trim().slice(0, 60) || t('activity.reasoning')
          : ((story.message?.trim() !== '{}'
              ? story.message?.slice(0, 60)
              : undefined) ?? label);

  return (
    <button
      type="button"
      onClick={onSelect}
      className={`${TREE_NODE_BASE} ${isSelected ? TREE_NODE_SELECTED : ''}`}
    >
      <Icon className={`size-4 shrink-0 ${iconColor}`} />
      <span className="truncate text-left flex-1 min-w-0">{summary}</span>
      <span className={`${ACTIVITY_TIMESTAMP} shrink-0`}>
        {formatRelativeTime(story.timestamp)}
      </span>
    </button>
  );
}

export function StoryDetail({
  story,
  highlightQuery,
  showAutoHighlights = true,
}: {
  story: StoryEntry;
  highlightQuery?: string;
  showAutoHighlights?: boolean;
}) {
  const t = useT();
  const Icon = getActivityIcon(story.type);
  const label = localizedActivityLabel(story.type, t);
  const variant = getBlockVariant(story);
  const iconColor =
    ACTIVITY_ICON_COLOR[story.type] ?? ACTIVITY_ICON_COLOR.default;
  const isSingleRow = SINGLE_ROW_TYPES.has(story.type);
  const isThinkingBlock =
    story.type === 'reasoning_start' && (story.details ?? '').trim().length > 0;
  const q = highlightQuery ?? '';

  if (isSingleRow) {
    const singleRowText =
      story.type === 'file_created'
        ? (story.path ?? story.details ?? story.message)
        : story.type === 'tool_call'
          ? commandLabel(story)
          : story.type === 'step'
            ? story.message
            : label;
    return (
      <div
        className={`${ACTIVITY_BLOCK_VARIANTS[variant]} px-3 py-1.5 flex items-center justify-between gap-2 min-w-0`}
      >
        <div className={`${FLEX_ROW_CENTER} min-w-0 flex-1`}>
          <Icon className={`size-4 shrink-0 ${iconColor}`} />
          <p
            className={`${ACTIVITY_LABEL} truncate`}
            title={String(singleRowText)}
          >
            {highlightText(String(singleRowText), q)}
          </p>
        </div>
        <span className={ACTIVITY_TIMESTAMP}>
          {formatRelativeTime(story.timestamp)}
        </span>
      </div>
    );
  }

  return (
    <div
      className={`${ACTIVITY_BLOCK_VARIANTS[variant]} ${ACTIVITY_BLOCK_BASE}`}
    >
      <div className={FLEX_ROW_CENTER_WRAP}>
        <div className={FLEX_ROW_CENTER}>
          <Icon className={`size-4 shrink-0 ${iconColor}`} />
          <p className={ACTIVITY_LABEL}>{label}</p>
        </div>
        <span className={ACTIVITY_TIMESTAMP}>
          {formatRelativeTime(story.timestamp)}
        </span>
      </div>
      {isThinkingBlock ? (
        <div className="mt-0.5 rounded-md bg-background px-2 py-1.5 max-h-[70vh] overflow-y-auto">
          <p className={`text-[11px] ${ACTIVITY_MONO} whitespace-pre-wrap`}>
            {reasoningBodyWithHighlights(
              story.details as string,
              q,
              showAutoHighlights,
            )}
          </p>
        </div>
      ) : (
        <div className="mt-0.5">
          {story.message && (
            <p className={ACTIVITY_BODY}>{highlightText(story.message, q)}</p>
          )}
          {story.details &&
            story.type !== 'reasoning_start' &&
            String(story.details).trim() !== '{}' && (
              <p
                className="text-[10px] text-muted-foreground mt-0.5 break-words"
                title={story.details}
              >
                {highlightText(story.details, q)}
              </p>
            )}
        </div>
      )}
    </div>
  );
}

const COMMAND_GROUP_MIN = 3;

function storyKey(story: StoryEntry & { _activityId?: string }) {
  return JSON.stringify([story._activityId, story.id]);
}

type ActivityDisplayItem =
  | { kind: 'entry'; story: StoryEntry; originalIndex: number }
  | {
      kind: 'command_group';
      id: string;
      entries: Array<{ story: StoryEntry; originalIndex: number }>;
    };

function buildActivityDisplayList(
  stories: StoryEntry[],
): ActivityDisplayItem[] {
  const result: ActivityDisplayItem[] = [];
  let i = 0;
  while (i < stories.length) {
    if (stories[i].type !== 'tool_call') {
      result.push({ kind: 'entry', story: stories[i], originalIndex: i });
      i++;
      continue;
    }
    const j = commandRunEnd(stories, i);
    const runLength = j - i;
    if (runLength >= COMMAND_GROUP_MIN) {
      const startIndex = i;
      result.push({
        kind: 'command_group',
        id: `cg-${storyKey(stories[i])}`,
        entries: stories
          .slice(i, j)
          .map((s, k) => ({ story: s, originalIndex: startIndex + k })),
      });
    } else {
      for (let k = i; k < j; k++) {
        result.push({ kind: 'entry', story: stories[k], originalIndex: k });
      }
    }
    i = j;
  }
  return result;
}

function CommandGroupListRow({
  entries,
  isAnySelected,
  onSelectStory,
}: {
  entries: Array<{ story: StoryEntry; originalIndex: number }>;
  isAnySelected: boolean;
  onSelectStory: (index: number) => void;
}) {
  const t = useT();
  const [expanded, setExpanded] = useState(false);
  const n = entries.length;
  const first = entries[0];

  return (
    <div>
      <button
        type="button"
        onClick={() => {
          onSelectStory(first.originalIndex);
          setExpanded((v) => !v);
        }}
        className={`${TREE_NODE_BASE} ${
          isAnySelected
            ? 'bg-primary/15 text-primary'
            : 'text-amber-400/80 hover:bg-primary/10 hover:text-primary'
        }`}
        aria-expanded={expanded}
      >
        {expanded ? (
          <ChevronDown className="size-3.5 shrink-0 text-primary" />
        ) : (
          <ChevronRight className="size-3.5 shrink-0 text-primary" />
        )}
        <Terminal className="size-3.5 shrink-0 text-primary" />
        <span className="flex-1 truncate text-left text-xs">
          {t('activity.commandsCount', { count: n })}
        </span>
        <span className={`${ACTIVITY_TIMESTAMP} shrink-0`}>
          {formatRelativeTime(first.story.timestamp)}
        </span>
      </button>
      {expanded && (
        <div className="flex flex-col mt-0.5 mb-0.5 ml-6 gap-px max-h-40 overflow-y-auto">
          {entries.map(({ story, originalIndex }) => (
            <button
              key={story.id}
              type="button"
              onClick={() => onSelectStory(originalIndex)}
              className="flex items-center gap-1.5 rounded px-1.5 py-0.5 text-left min-w-0 hover:bg-primary/10 transition-colors"
            >
              <span className="text-amber-400/60 shrink-0 text-[10px] font-mono select-none">
                $
              </span>
              <span className="text-[11px] font-mono text-green-300/80 truncate">
                {commandLabel(story)}
              </span>
            </button>
          ))}
        </div>
      )}
    </div>
  );
}

export interface ActivityStoryListProps {
  stories: StoryEntry[];
  selectedIndex: number;
  onSelectStory: (index: number) => void;
  emptyMessage: string;
  isFollowing?: boolean;
}

export function ActivityStoryList({
  stories,
  selectedIndex,
  onSelectStory,
  emptyMessage,
  isFollowing = false,
}: ActivityStoryListProps) {
  const safeIndex = Math.min(selectedIndex, Math.max(0, stories.length - 1));
  const scrollRef = useRef<HTMLDivElement>(null);

  // Auto-scroll list to top (newest item) when following and story count changes
  useEffect(() => {
    if (!isFollowing || stories.length === 0) return;
    scrollRef.current?.scrollTo({ top: 0, behavior: 'smooth' });
  }, [isFollowing, stories.length]);

  if (stories.length === 0) {
    return (
      <p className="text-xs text-muted-foreground px-2 py-4">{emptyMessage}</p>
    );
  }
  const displayList = buildActivityDisplayList(stories);
  return (
    <div
      ref={scrollRef}
      className="flex-1 overflow-y-auto p-2 flex flex-col gap-0.5 min-h-0"
    >
      {displayList.map((item) => {
        if (item.kind === 'command_group') {
          const isAnySelected = item.entries.some(
            (e) => e.originalIndex === safeIndex,
          );
          return (
            <CommandGroupListRow
              key={item.id}
              entries={item.entries}
              isAnySelected={isAnySelected}
              onSelectStory={onSelectStory}
            />
          );
        }
        return (
          <StoryListRow
            key={storyKey(item.story)}
            story={item.story}
            isSelected={item.originalIndex === safeIndex}
            onSelect={() => onSelectStory(item.originalIndex)}
          />
        );
      })}
    </div>
  );
}

export interface ActivityStoryDetailPanelProps {
  selectedStory: StoryEntry | null;
  detailSearchQuery: string;
  onDetailSearchChange?: (value: string) => void;
  showAutoHighlights?: boolean;
  onToggleAutoHighlights?: () => void;
  copyAnimating: boolean;
  copyTooltipAnchor: { centerX: number; bottom: number } | null;
  brainButtonRef: React.RefObject<HTMLDivElement | null>;
  onCopyClick: () => void;
  liveResponseText?: string;
  brainState?: 'idle' | 'working' | 'complete';
  totalStories?: number;
  completedStories?: number;
  isFollowing?: boolean;
}

export function ActivityStoryDetailPanel({
  selectedStory,
  detailSearchQuery,
  showAutoHighlights = true,
  onToggleAutoHighlights,
  copyAnimating,
  copyTooltipAnchor,
  brainButtonRef,
  onCopyClick,
  liveResponseText = '',
  brainState = 'idle',
  totalStories = 0,
  completedStories = 0,
  isFollowing = false,
}: ActivityStoryDetailPanelProps) {
  const t = useT();
  const isWorking = brainState === 'working';
  const isComplete = brainState === 'complete';
  const brainColor = isWorking
    ? 'text-cyan-400'
    : isComplete
      ? 'text-emerald-400'
      : 'text-primary';
  const accentColor = isWorking
    ? 'text-cyan-300'
    : isComplete
      ? 'text-emerald-300'
      : 'text-primary';
  const statColor = isWorking
    ? 'text-cyan-300'
    : isComplete
      ? 'text-emerald-400'
      : 'text-foreground';
  const liveResponseRef = useRef<HTMLDivElement>(null);

  // When following, scroll latest-response block into view whenever the text updates
  useEffect(() => {
    if (!isFollowing || !liveResponseText) return;
    safeScrollIntoView(liveResponseRef.current, {
      behavior: 'smooth',
      block: 'nearest',
    });
  }, [isFollowing, liveResponseText]);
  return (
    <main className="flex-1 min-w-0 overflow-y-auto flex flex-col bg-transparent">
      <div
        className="flex items-center justify-between gap-2 border-b border-border/50 shrink-0 min-w-0 px-3 sm:px-4 py-2"
        style={{ minHeight: PANEL_HEADER_MIN_HEIGHT_PX }}
      >
        <style>{`
          @keyframes brainDownloadPulse {
            0% { transform: scale(1); opacity: 1; color: inherit; }
            12% { transform: scale(1.25); opacity: 1; color: inherit; }
            25% { transform: scale(1); opacity: 1; color: inherit; }
            37% { transform: scale(1.2); opacity: 1; color: inherit; }
            50% { transform: scale(1); opacity: 1; color: inherit; }
            62% { transform: scale(1); opacity: 1; color: rgb(239 68 68); }
            75% { transform: scale(1); opacity: 1; color: rgb(239 68 68); }
            100% { transform: scale(6); opacity: 0; color: rgb(239 68 68); }
          }
          .brain-download-anim { animation: brainDownloadPulse 2.2s ease-in-out forwards; }
        `}</style>
        <div
          ref={brainButtonRef}
          className="relative shrink-0 flex items-center justify-center"
          style={{ display: 'none' }}
        >
          <button
            type="button"
            onClick={onCopyClick}
            disabled={copyAnimating}
            className="relative rounded-md hover:bg-muted/50 transition-colors cursor-pointer border-0 bg-transparent p-0"
            title={t('activity.copyToClipboard')}
            aria-label={t('activity.copyToClipboard')}
          >
            {copyAnimating ? (
              <span
                className="inline-flex items-center justify-center text-primary"
                aria-hidden
              >
                <Brain className="size-8 brain-download-anim" />
              </span>
            ) : (
              <>
                <Brain className={`size-8 transition-colors ${brainColor}`} />
                {isWorking ? (
                  <Loader2
                    className={`size-5 ${accentColor} absolute -top-0.5 -right-0.5 animate-spin transition-colors`}
                    aria-hidden
                  />
                ) : (
                  <CirclePlay
                    className={`size-5 ${accentColor} absolute -top-0.5 -right-0.5 ${
                      isComplete ? '' : 'animate-pulse'
                    } transition-colors`}
                    aria-hidden
                  />
                )}
              </>
            )}
          </button>
        </div>
        {copyTooltipAnchor &&
          typeof document !== 'undefined' &&
          createPortal(
            <span
              className="pointer-events-none fixed z-[9999] rounded px-2 py-1 text-[10px] font-medium bg-popover text-popover-foreground border border-border shadow-lg whitespace-nowrap"
              role="status"
              style={{
                left: copyTooltipAnchor.centerX,
                top: copyTooltipAnchor.bottom + 8,
                transform: 'translate(-50%, 0)',
              }}
            >
              {t('activity.copiedToClipboard')}
            </span>,
            document.body,
          )}
        <div className="flex flex-col min-w-0 flex-1 gap-0.5">
          <h1 className="font-semibold text-sm text-foreground truncate min-w-0">
            {selectedStory
              ? `${localizedActivityLabel(selectedStory.type, t)} · ${formatRelativeTime(selectedStory.timestamp)}`
              : t('activity.allActivities')}
          </h1>
          {totalStories > 0 && (
            <p className="text-xs font-medium tabular-nums leading-none flex items-center gap-0.5 flex-wrap">
              <span className={`${statColor} transition-colors`}>
                <CountUpNumber value={totalStories} format="raw" />
              </span>
              <span className="text-muted-foreground/60 text-[10px]">
                {' '}
                {t('activity.total')}
              </span>
              <span className="text-muted-foreground/40 mx-0.5">·</span>
              <span className="text-emerald-400 transition-colors">
                <CountUpNumber value={completedStories} format="raw" />
              </span>
              <span className="text-muted-foreground/60 text-[10px]">
                {' '}
                {t('activity.done')}
              </span>
              {isWorking && (
                <>
                  <span className="text-muted-foreground/40 mx-0.5">·</span>
                  <span className="text-cyan-400 text-[10px] animate-pulse">
                    {t('header.processing').toLowerCase()}
                  </span>
                </>
              )}
            </p>
          )}
        </div>
        <div className="flex shrink-0 items-center gap-1">
          {onToggleAutoHighlights && (
            <button
              type="button"
              onClick={onToggleAutoHighlights}
              aria-pressed={showAutoHighlights}
              title={t('activity.highlights')}
              aria-label={t('activity.highlights')}
              className={`inline-flex h-8 items-center gap-1.5 rounded-md border px-2 text-xs font-medium transition-colors ${
                showAutoHighlights
                  ? 'border-primary/40 bg-primary/15 text-primary'
                  : 'border-border/60 text-muted-foreground hover:bg-muted hover:text-foreground'
              }`}
            >
              <Highlighter className="size-3.5 shrink-0" aria-hidden />
              <span className="hidden sm:inline">{t('activity.highlights')}</span>
            </button>
          )}
          <button
            type="button"
            onClick={onCopyClick}
            disabled={copyAnimating || !selectedStory}
            title={t('activity.copyToClipboard')}
            aria-label={t('common.copy')}
            className="grid size-8 place-items-center rounded-md text-muted-foreground transition-colors hover:bg-muted hover:text-foreground disabled:opacity-40"
          >
            <Copy className="size-3.5" aria-hidden />
          </button>
        </div>
      </div>
      <div className="flex-1 min-h-0 overflow-y-auto px-3 sm:px-4 py-3 sm:py-4">
        {liveResponseText && (
          <div
            ref={liveResponseRef}
            className="mb-4 rounded-lg border border-primary/40 bg-primary/10 px-3 py-2.5 flex flex-col gap-1.5 shadow-sm "
          >
            <div className="flex items-center gap-2 shrink-0">
              <span className="relative flex size-2 shrink-0">
                <span className="animate-ping absolute inline-flex h-full w-full rounded-full bg-primary opacity-75" />
                <span className="relative inline-flex rounded-full size-2 bg-primary" />
              </span>
              <p className="text-[10px] font-semibold text-primary uppercase tracking-wide">
                {t('activity.latestResponse')}
              </p>
            </div>
            <div className="max-h-[40vh] overflow-y-auto">
              <p className={`text-[11px] ${ACTIVITY_MONO} whitespace-pre-wrap`}>
                {reasoningBodyWithHighlights(
                  liveResponseText,
                  detailSearchQuery,
                  showAutoHighlights,
                )}
              </p>
            </div>
          </div>
        )}
        {selectedStory ? (
          <div className="w-full min-w-0">
            <StoryDetail
              story={selectedStory}
              highlightQuery={detailSearchQuery}
              showAutoHighlights={showAutoHighlights}
            />
          </div>
        ) : (
          !liveResponseText && (
            <p className="text-sm text-muted-foreground">
              {t('activity.selectStory')}
            </p>
          )
        )}
      </div>
    </main>
  );
}
