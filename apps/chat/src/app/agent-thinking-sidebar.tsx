import { useVirtualizer } from '@tanstack/react-virtual';
import {
  Brain,
  CheckCircle2,
  Loader2,
  Search,
  SlidersHorizontal,
  CirclePlay,
  X,
} from 'lucide-react';
import { useRef, useEffect, useState, useCallback } from 'react';
import { SidebarToggle } from './sidebar-toggle';
import {
  PANEL_HEADER_MIN_HEIGHT_PX,
  RIGHT_SIDEBAR_COLLAPSED_WIDTH_PX,
} from './layout-constants';
import type { ThinkingStep } from './chat/thinking-types';
import {
  getBlockVariant,
  type StoryEntry,
} from './agent-thinking-utils';
import {
  ACTIVITY_BLOCK_VARIANTS,
  ACTIVITY_LABEL,
  ACTIVITY_TIMESTAMP,
  CLEAR_BUTTON_POSITION,
  FLEX_ROW_CENTER,
  INPUT_SEARCH,
  SEARCH_ICON_POSITION,
  SEARCH_ROW_WRAPPER,
  SIDEBAR_PANEL,
} from './ui-classes';

import { ActivityBlock, CommandGroupBlock, type DisplayItem, type SessionActivityEntry, activityHoverContent, } from './agent-thinking-blocks';
import { useThinkingSidebarData } from './use-thinking-sidebar-data';
import { SidebarStatsBar } from './sidebar-stats-bar';
import { SidebarReasoningPanel } from './sidebar-reasoning-panel';
import { SidebarActivityTooltip } from './sidebar-activity-tooltip';
import { ActivityTypeFilters } from './activity-type-filters';
import { usePersistedTypeFilter } from './use-persisted-type-filter';
import { PanelResizeHandle } from './panel-resize-handle';
import { useT } from './i18n';
import { copyTextToClipboard, safeScrollIntoView } from './browser-compat';
import type { PanelResizeStartEvent } from './use-panel-resize';
export type { StoryEntry, SessionActivityEntry } from './agent-thinking-blocks';

const ACTIVITY_ESTIMATE_HEIGHT = 32;
const ACTIVITY_GAP = 8;
const ACTIVITY_VIRTUALIZE_THRESHOLD = 15;
const REASONING_MAX_HEIGHT_RATIO = 0.75;

const ACTIVITY_DOT_COLOR: Record<string, string> = {
  stream_start: 'bg-blue-500',
  reasoning: 'bg-primary',
  step: 'bg-zinc-500',
  tool_call: 'bg-amber-500',
  file_created: 'bg-green-500',
  task_complete: 'bg-green-500',
  default: 'bg-primary',
};




const ACTIVITY_CIRCLE_LETTER: Record<string, string> = {
  stream_start: 'S',
  reasoning: 'R',
  step: 'P',
  tool_call: 'C',
  file_created: 'F',
  task_complete: '✓',
  default: 'A',
};

const ACTIVITY_COLOR_HEX: Record<string, string> = {
  stream_start: '#3b82f6',
  reasoning: '#79d44e',
  step: '#71717a',
  tool_call: '#f59e0b',
  file_created: '#22c55e',
  task_complete: '#22c55e',
  default: '#79d44e',
};


interface AgentThinkingSidebarProps {
  isCollapsed: boolean;
  onToggle: () => void;
  isStreaming?: boolean;
  reasoningText?: string;
  streamingResponseText?: string;
  thinkingSteps?: ThinkingStep[];
  storyItems?: StoryEntry[];
  sessionActivity?: SessionActivityEntry[];
  pastActivityFromMessages?: SessionActivityEntry[];
  sessionTokenUsage?: { inputTokens: number; outputTokens: number } | null;
  mobileOverlay?: boolean;
  width?: number;
  isDraggingResize?: boolean;
  hideToggle?: boolean;
  panelRef?: React.RefObject<HTMLDivElement | null>;
  onResizeStart?: (e: PanelResizeStartEvent) => void;
  onActivityClick?: (payload: { activityId: string; storyId?: string }) => void;
}

export function AgentThinkingSidebar({
  isCollapsed,
  onToggle,
  isStreaming = false,
  reasoningText = '',
  streamingResponseText = '',
  thinkingSteps = [],
  storyItems = [],
  sessionActivity = [],
  pastActivityFromMessages = [],
  sessionTokenUsage = null,
  mobileOverlay = false,
  width,
  isDraggingResize = false,
  hideToggle = false,
  panelRef,
  onResizeStart,
  onActivityClick,
}: AgentThinkingSidebarProps) {
  const t = useT();
  const statTooltips = {
    total: t('header.totalActions'),
    completed: t('header.completed'),
    processing: t('header.processing'),
  } as const;
  const latestActivityId =
    sessionActivity.length > 0 ? sessionActivity[sessionActivity.length - 1].id : undefined;
  const thinkingScrollRef = useRef<HTMLDivElement>(null);
  const activityScrollRef = useRef<HTMLDivElement>(null);
  const activityEndRef = useRef<HTMLDivElement>(null);
  const prevActivityDepsRef = useRef({
    storyLength: 0,
    sessionLength: 0,
    hasThinking: false,
    streaming: false,
  });
  const scrolledActivityOnOpenRef = useRef(false);
  const scrolledReasoningOnOpenRef = useRef(false);
  const [scrollContainerReady, setScrollContainerReady] = useState(false);
  const [downloadAnimating, setDownloadAnimating] = useState(false);
  const [searchOpen, setSearchOpen] = useState(false);
  const [filterOpen, setFilterOpen] = useState(false);
  const searchInputRef = useRef<HTMLInputElement>(null);
  const [typeFilter, setTypeFilter] = usePersistedTypeFilter();
  const [reasoningMaxHeightPx, setReasoningMaxHeightPx] = useState<number | null>(null);
  const [activityTooltip, setActivityTooltip] = useState<{
    rect: { left: number; top: number; height: number };
    content: string;
    variant: string;
  } | null>(null);
  const setActivityScrollRef = useCallback((el: HTMLDivElement | null) => {
    (activityScrollRef as React.MutableRefObject<HTMLDivElement | null>).current = el;
    setScrollContainerReady((prev) => (el ? true : prev));
  }, []);
  useEffect(() => {
    if (isCollapsed) {
      setScrollContainerReady(false);
      scrolledActivityOnOpenRef.current = false;
      scrolledReasoningOnOpenRef.current = false;
    }
  }, [isCollapsed]);

  useEffect(() => {
    const el = activityScrollRef.current;
    const hasReasoning = !!(reasoningText || streamingResponseText || isStreaming);
    if (!el || !hasReasoning || typeof ResizeObserver === 'undefined') return;
    const setMax = () => setReasoningMaxHeightPx(Math.floor(el.clientHeight * REASONING_MAX_HEIGHT_RATIO));
    setMax();
    const ro = new ResizeObserver(setMax);
    ro.observe(el);
    return () => ro.disconnect();
  }, [reasoningText, streamingResponseText, isStreaming, scrollContainerReady]);

  const displayThinkingText = reasoningText || streamingResponseText;

  const {
    activitySearchQuery,
    setActivitySearchQuery,
    fullStoryItems,
    filteredStoryItems,
    sessionStats,
    brainClasses,
    lastStreamStartId,
    currentRunIds,
    displayList
  } = useThinkingSidebarData({
    isStreaming,
    storyItems,
    sessionActivity,
    pastActivityFromMessages,
    typeFilter,
  });
  const showSearchBar = searchOpen || activitySearchQuery.length > 0;
  const toggleSearch = useCallback(() => {
    if (searchOpen || activitySearchQuery.length > 0) {
      setSearchOpen(false);
      setActivitySearchQuery('');
    } else {
      setSearchOpen(true);
      window.setTimeout(() => searchInputRef.current?.focus(), 0);
    }
  }, [activitySearchQuery.length, searchOpen, setActivitySearchQuery]);

  const virtualizer = useVirtualizer({
    count: displayList.length,
    getScrollElement: () => activityScrollRef.current,
    estimateSize: () => ACTIVITY_ESTIMATE_HEIGHT,
    gap: ACTIVITY_GAP,
    overscan: 5,
  });
  const useVirtual = displayList.length >= ACTIVITY_VIRTUALIZE_THRESHOLD;
  const virtualItems = useVirtual && (scrollContainerReady || activityScrollRef.current)
    ? virtualizer.getVirtualItems()
    : null;
  const virtualTotalHeight = virtualItems ? virtualizer.getTotalSize() : 0;

  useEffect(() => {
    if (!displayThinkingText) {
      scrolledReasoningOnOpenRef.current = false;
      return;
    }
    if (thinkingScrollRef.current && (isStreaming || !scrolledReasoningOnOpenRef.current)) {
      safeScrollIntoView(thinkingScrollRef.current, { behavior: isStreaming ? 'smooth' : 'auto' });
      scrolledReasoningOnOpenRef.current = true;
    }
  }, [isStreaming, displayThinkingText]);

  useEffect(() => {
    const prev = prevActivityDepsRef.current;
    const fullLength = fullStoryItems.length;
    const hasThinking = !!displayThinkingText;
    const streaming = isStreaming;
    const activityGrew =
      fullLength > prev.storyLength ||
      (hasThinking && !prev.hasThinking) ||
      (streaming && !prev.streaming);
    
    const isInitialLoad = prev.storyLength === 0 && !prev.hasThinking && !prev.streaming;

    prevActivityDepsRef.current = {
      storyLength: fullLength,
      sessionLength: sessionActivity.length,
      hasThinking,
      streaming,
    };
    if (activityGrew) {
      safeScrollIntoView(activityEndRef.current, { behavior: isInitialLoad ? 'auto' : 'smooth' });
    }
  }, [fullStoryItems.length, sessionActivity.length, displayThinkingText, isStreaming]);

  useEffect(() => {
    if (isCollapsed || !scrollContainerReady || (displayList.length === 0 && !displayThinkingText) || scrolledActivityOnOpenRef.current) return;
    scrolledActivityOnOpenRef.current = true;
    let cancelled = false;
    let frames = 0;
    let lastScrollHeight = 0;
    
    const s = activityScrollRef.current;

    const enforceBottomOnMount = () => {
      if (cancelled) return;
      if (s && s.scrollHeight !== lastScrollHeight) {
        lastScrollHeight = s.scrollHeight;
        const endEl = activityEndRef.current;
        safeScrollIntoView(endEl, { behavior: 'auto' });
      }
      frames++;
      if (frames < 30) {
        requestAnimationFrame(enforceBottomOnMount);
      }
    };
    
    requestAnimationFrame(enforceBottomOnMount);
    
    return () => {
      cancelled = true;
    };
  }, [isCollapsed, scrollContainerReady, displayList.length, displayThinkingText]);

  const runCopyWithAnimation = useCallback(async () => {
    if (downloadAnimating) return;
    setDownloadAnimating(true);
    const payload = {
      exportedAt: new Date().toISOString(),
      sessionStats: {
        totalActions: sessionStats.totalActions,
        completed: sessionStats.completed,
        sessionTimeMs: sessionStats.sessionTimeMs,
      },
      activity: fullStoryItems.map((e) => ({
        id: e.id,
        type: e.type,
        message: e.message,
        timestamp: typeof e.timestamp === 'string' ? e.timestamp : (e.timestamp as Date)?.toISOString?.() ?? '',
        ...(e.details !== undefined ? { details: e.details } : {}),
        ...(e.command !== undefined ? { command: e.command } : {}),
        ...(e.path !== undefined ? { path: e.path } : {}),
      })),
    };
    const text = JSON.stringify(payload, null, 2);
    try {
      await copyTextToClipboard(text);
    } finally {
      setTimeout(() => setDownloadAnimating(false), 2200);
    }
  }, [sessionStats.totalActions, sessionStats.completed, sessionStats.sessionTimeMs, fullStoryItems, downloadAnimating]);

  return (
    <div
      ref={!mobileOverlay ? panelRef : undefined}
      className={`relative min-h-0 flex flex-col ${mobileOverlay ? `${SIDEBAR_PANEL} bg-background` : SIDEBAR_PANEL}`}
      style={{
        width: mobileOverlay
          ? '100%'
          : isCollapsed
            ? RIGHT_SIDEBAR_COLLAPSED_WIDTH_PX
            : (width ?? 280),
        ...(isDraggingResize ? { transition: 'none' } : {}),
      }}
    >
      {!hideToggle && (
        <SidebarToggle
          isCollapsed={isCollapsed}
          onClick={onToggle}
          side="right"
          ariaLabel={
            isCollapsed ? t('activity.expandThinking') : t('activity.collapseThinking')
          }
        />
      )}
      {!isCollapsed && !mobileOverlay && onResizeStart && (
        <PanelResizeHandle
          side="right"
          isDragging={isDraggingResize}
          onPointerDown={onResizeStart}
        />
      )}
      <div className="min-h-0 overflow-visible flex-1 flex flex-col min-w-0">
      <style>{`
        @keyframes statTick {
          0% { opacity: 0.5; transform: translateY(4px) scale(1.2); }
          60% { opacity: 1; transform: translateY(-1px) scale(1.04); }
          100% { opacity: 1; transform: translateY(0) scale(1); }
        }
        .stat-tick { animation: statTick 0.32s cubic-bezier(0.34, 1.2, 0.64, 1) 1; }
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
        className="border-b border-border shrink-0 px-3 pb-1.5"
        style={{
          minHeight: PANEL_HEADER_MIN_HEIGHT_PX,
          paddingTop: 'max(0.375rem, var(--sat))',
        }}
      >
        {!isCollapsed ? (
          <>
            <div className="flex h-10 items-center justify-between gap-1.5 min-w-0">
              <div className="min-w-0 flex-1 overflow-hidden">
                <SidebarStatsBar
                  sessionStats={sessionStats}
                  brainClasses={brainClasses}
                  isStreaming={isStreaming}
                  downloadAnimating={downloadAnimating}
                  onRunCopy={() => void runCopyWithAnimation()}
                  sessionTokenUsage={sessionTokenUsage}
                  fullStoryItems={fullStoryItems}
                />
              </div>
              <div className="flex items-center gap-0.5 shrink-0">
                <button
                  type="button"
                  onClick={() => setFilterOpen((v) => !v)}
                  className={`relative flex size-8 items-center justify-center rounded-md transition-colors ${
                    filterOpen || typeFilter.length > 0
                      ? 'bg-primary/15 text-primary'
                      : 'text-muted-foreground hover:bg-primary/10 hover:text-primary'
                  }`}
                  title={t('activity.filterToggle')}
                  aria-label={t('activity.filterToggle')}
                  aria-pressed={filterOpen || typeFilter.length > 0}
                >
                  <SlidersHorizontal className="size-3.5" />
                  {typeFilter.length > 0 && (
                    <span className="absolute -right-0.5 -top-0.5 flex size-3.5 items-center justify-center rounded-full bg-primary text-[9px] font-bold text-primary-foreground">
                      {typeFilter.length}
                    </span>
                  )}
                </button>
                <button
                  type="button"
                  onClick={toggleSearch}
                  className={`flex size-8 items-center justify-center rounded-md transition-colors ${
                    showSearchBar
                      ? 'bg-primary/15 text-primary'
                      : 'text-muted-foreground hover:bg-primary/10 hover:text-primary'
                  }`}
                  title={t('activity.searchActivity')}
                  aria-label={t('activity.searchActivity')}
                  aria-pressed={showSearchBar}
                >
                  <Search className="size-3.5" />
                </button>
              </div>
            </div>
            {filterOpen && (
              <div className="pt-1 pb-1">
                <ActivityTypeFilters
                  typeFilter={typeFilter}
                  onTypeFilterChange={setTypeFilter}
                />
              </div>
            )}
            {showSearchBar && (
              <div className={`${SEARCH_ROW_WRAPPER} pb-1`}>
                <Search className={SEARCH_ICON_POSITION} aria-hidden />
                <input
                  ref={searchInputRef}
                  type="text"
                  value={activitySearchQuery}
                  onChange={(e) => setActivitySearchQuery(e.target.value)}
                  onKeyDown={(e) => {
                    if (e.key === 'Escape') {
                      setActivitySearchQuery('');
                      setSearchOpen(false);
                    }
                  }}
                  placeholder={t('activity.searchActivity')}
                  className={INPUT_SEARCH}
                  aria-label={t('activity.searchActivity')}
                />
                {activitySearchQuery ? (
                  <button
                    type="button"
                    onClick={() => setActivitySearchQuery('')}
                    className={CLEAR_BUTTON_POSITION}
                    aria-label={t('header.clearSearch')}
                  >
                    <X className="size-3.5" />
                  </button>
                ) : null}
              </div>
            )}
          </>
        ) : (
          <button
            type="button"
            onClick={() => void runCopyWithAnimation()}
            disabled={downloadAnimating}
            className="flex flex-col items-center gap-1.5 w-full rounded-md hover:bg-muted/50 transition-colors cursor-pointer border-0 bg-transparent p-0"
            aria-label={t('activity.copyToClipboard')}
          >
            <div className="relative shrink-0" style={{ display: 'none' }}>
              <Brain className={`size-5 ${brainClasses.brain} transition-colors`} />
              {isStreaming ? (
                <Loader2
                  className={`size-3 ${brainClasses.accent} absolute -top-1 -right-1 animate-spin transition-colors`}
                />
              ) : (
                <CirclePlay
                  className={`size-3 ${brainClasses.accent} absolute -top-1 -right-1 animate-pulse transition-colors`}
                />
              )}
            </div>
            <div
              className="grid grid-cols-1 gap-px text-[10px] font-medium tabular-nums text-center text-muted-foreground [&>*]:bg-muted/30 [&>*]:rounded [&>*]:py-0.5 [&>*]:min-w-0"
              aria-label={t('activity.totalCompletedProcessing')}
            >
              <span key={`total-${sessionStats.totalActions}`} className="text-foreground stat-tick" title={statTooltips.total}>
                {sessionStats.totalActions}
              </span>
              <span key={`completed-${sessionStats.completed}`} className="text-emerald-400 stat-tick" title={statTooltips.completed}>
                {sessionStats.completed}
              </span>
              <span key={`processing-${sessionStats.processing}`} className="text-cyan-400 stat-tick" title={statTooltips.processing}>
                {sessionStats.processing}
              </span>
            </div>
          </button>
        )}
      </div>

      {isCollapsed && displayList.length > 0 && (() => {
        const taskCompleteEntry: DisplayItem = {
          kind: 'entry',
          entry: { id: 'task-complete', type: 'task_complete', message: t('activity.taskComplete'), timestamp: '' },
        };
        const collapsedChainList =
          !isStreaming && displayList.length > 0 ? [...displayList, taskCompleteEntry] : displayList;
        return (
        <div className="flex-1 min-h-0 overflow-y-auto min-w-0" aria-label={t('activity.summary')}>
          <div className="p-3 flex flex-col items-center gap-0">
          {collapsedChainList.map((item, i) => {
            const variant = item.kind === 'entry' ? getBlockVariant(item.entry) : 'tool_call';
            const bgColor = ACTIVITY_DOT_COLOR[variant] ?? ACTIVITY_DOT_COLOR.default;
            const hexColor = ACTIVITY_COLOR_HEX[variant] ?? ACTIVITY_COLOR_HEX.default;
            const prevItem = i > 0 ? collapsedChainList[i - 1] : null;
            const prevVariant = prevItem?.kind === 'entry' ? getBlockVariant(prevItem.entry) : prevItem ? 'tool_call' : null;
            const prevHex = prevVariant !== null ? (ACTIVITY_COLOR_HEX[prevVariant] ?? ACTIVITY_COLOR_HEX.default) : null;
            const letter = ACTIVITY_CIRCLE_LETTER[variant] ?? ACTIVITY_CIRCLE_LETTER.default;
            const isLast = i === collapsedChainList.length - 1;
            const hoverText = activityHoverContent(item);
            return (
              <span key={item.kind === 'entry' ? item.entry.id : item.id} className="flex flex-col items-center gap-0">
                {i > 0 && prevHex !== null && (
                  <div
                    className="w-0.5 h-2 shrink-0 rounded-full"
                    style={{ background: `linear-gradient(to bottom, ${prevHex}, ${hexColor})` }}
                    aria-hidden
                  />
                )}
                <span
                  className={`relative inline-flex items-center justify-center size-5 rounded-full shrink-0 text-[10px] font-semibold text-white ${bgColor} ${isLast && isStreaming ? 'animate-pulse' : ''} cursor-default`}
                  title={hoverText}
                  onMouseEnter={(e) =>
                    setActivityTooltip({
                      rect: e.currentTarget.getBoundingClientRect(),
                      content: hoverText,
                      variant,
                    })
                  }
                  onMouseLeave={() => setActivityTooltip(null)}
                >
                  {letter}
                </span>
              </span>
            );
          })}
          </div>
        </div>
        );
      })()}

      {!isCollapsed && (
        <div
          ref={setActivityScrollRef}
          className="flex-1 min-h-0 overflow-y-auto p-3 flex flex-col gap-2"
        >
          <div className="flex flex-col gap-2">
            {filteredStoryItems.length === 0 &&
              fullStoryItems.length === 0 &&
              !displayThinkingText &&
              !isStreaming && (
                <p className="py-2 text-xs text-muted-foreground">
                  {t('activity.empty')}
                </p>
              )}
            {filteredStoryItems.length === 0 &&
              fullStoryItems.length > 0 &&
              activitySearchQuery.trim() && (
                <p className="py-2 text-xs text-muted-foreground">
                  {t('activity.noMatchesQuery', { query: activitySearchQuery.trim() })}
                </p>
              )}
            {displayList.length > 0 && virtualItems ? (
              <div
                className="w-full relative"
                style={
                  {
                    height: virtualTotalHeight,
                    contain: 'layout paint',
                  } as React.CSSProperties
                }
              >
                {virtualItems.map((virtualRow) => {
                  const item = displayList[virtualRow.index];
                  const key =
                    item.kind === 'entry'
                      ? `activity-${virtualRow.index}-${item.entry.id}`
                      : `group-${virtualRow.index}-${item.id}`;
                  return (
                    <div
                      key={key}
                      data-index={virtualRow.index}
                      ref={virtualizer.measureElement}
                      className="absolute left-0 w-full"
                      style={{ top: virtualRow.start }}
                    >
                      {item.kind === 'entry' ? (
                        <ActivityBlock
                          entry={item.entry}
                          isStreaming={isStreaming}
                          activityId={item.activityId}
                          onActivityClick={onActivityClick}
                          lastStreamStartId={lastStreamStartId}
                          isInCurrentRun={currentRunIds.has(item.entry.id)}
                        />
                      ) : (
                        <CommandGroupBlock
                          entries={item.entries}
                          activityId={item.activityId}
                          onActivityClick={onActivityClick}
                        />
                      )}
                    </div>
                  );
                })}
              </div>
            ) : displayList.length > 0 ? (
              displayList.map((item, index) =>
                item.kind === 'entry' ? (
                  <ActivityBlock
                    key={`activity-${index}-${item.entry.id}`}
                    entry={item.entry}
                    isStreaming={isStreaming}
                    activityId={item.activityId}
                    onActivityClick={onActivityClick}
                    lastStreamStartId={lastStreamStartId}
                    isInCurrentRun={currentRunIds.has(item.entry.id)}
                  />
                ) : (
                  <CommandGroupBlock
                    key={`group-${index}-${item.id}`}
                    entries={item.entries}
                    activityId={item.activityId}
                    onActivityClick={onActivityClick}
                  />
                )
              )
            ) : null}
            <SidebarReasoningPanel
              displayThinkingText={displayThinkingText ?? ''}
              isStreaming={isStreaming}
              reasoningMaxHeightPx={reasoningMaxHeightPx}
              thinkingScrollRef={thinkingScrollRef}
              latestActivityId={latestActivityId}
              onActivityClick={onActivityClick}
            />
            {!isStreaming && filteredStoryItems.length > 0 && (
              <div
                className={`${ACTIVITY_BLOCK_VARIANTS.task_complete} px-3 py-1 flex items-center justify-between gap-2 min-w-0`}
              >
                <div className={`${FLEX_ROW_CENTER} min-w-0 flex-1 truncate`}>
                  <CheckCircle2 className="size-4 shrink-0 text-green-500" />
                  <p className={`${ACTIVITY_LABEL} truncate`}>{t('activity.taskComplete')}</p>
                </div>
                <span className={ACTIVITY_TIMESTAMP}>{t('activity.justNow')}</span>
              </div>
            )}
            <div ref={activityEndRef} className="h-0 shrink-0" aria-hidden />
          </div>
        </div>
      )}

      <SidebarActivityTooltip tooltip={activityTooltip} />
      </div>
    </div>
  );
}
