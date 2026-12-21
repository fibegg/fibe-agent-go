import { memo, useRef, useState, useCallback } from 'react';
import { Brain, Loader2, CirclePlay } from 'lucide-react';
import { createPortal } from 'react-dom';
import { CountUpNumber } from './count-up-number';
import type { StoryEntry } from './agent-thinking-utils';
import { useT } from './i18n';

interface SessionStats {
  totalActions: number;
  completed: number;
  processing: number;
  sessionTimeMs: number;
}

interface BrainClasses {
  brain: string;
  accent: string;
}

interface SidebarStatsBarProps {
  sessionStats: SessionStats;
  brainClasses: BrainClasses;
  isStreaming: boolean;
  downloadAnimating: boolean;
  onRunCopy: () => void;
  sessionTokenUsage?: { inputTokens: number; outputTokens: number } | null;
  fullStoryItems: StoryEntry[];
}

export const SidebarStatsBar = memo(function SidebarStatsBar({
  sessionStats,
  brainClasses,
  isStreaming,
  downloadAnimating,
  onRunCopy,
  sessionTokenUsage,
}: SidebarStatsBarProps) {
  const t = useT();
  const statTooltips = {
    total: t('header.totalActions'),
    completed: t('header.completed'),
    processing: t('header.processing'),
  } as const;
  const brainButtonRef = useRef<HTMLDivElement>(null);
  const [copiedToClipboard, setCopiedToClipboard] = useState(false);
  const [copyTooltipAnchor, setCopyTooltipAnchor] = useState<{ centerX: number; bottom: number } | null>(null);

  const handleCopy = useCallback(() => {
    onRunCopy();
    const rect = brainButtonRef.current?.getBoundingClientRect();
    if (rect) {
      setCopyTooltipAnchor({ centerX: rect.left + rect.width / 2, bottom: rect.bottom });
    }
    setCopiedToClipboard(true);
    setTimeout(() => {
      setCopiedToClipboard(false);
      setCopyTooltipAnchor(null);
    }, 2500);
  }, [onRunCopy]);

  const isEmpty =
    sessionStats.totalActions === 0 &&
    sessionStats.completed === 0 &&
    sessionStats.processing === 0;

  return (
    <div className="flex items-center gap-2 overflow-visible">
      <div ref={brainButtonRef} className="relative shrink-0 flex items-center justify-center" style={{ display: 'none' }}>
        <button
          type="button"
          onClick={handleCopy}
          className="relative rounded-md hover:bg-muted/50 transition-colors cursor-pointer border-0 bg-transparent p-0"
          aria-label={t('activity.activity')}
          disabled={downloadAnimating}
        >
          {downloadAnimating ? (
            <span className="inline-flex items-center justify-center text-primary" aria-hidden>
              <Brain className="size-8 brain-download-anim" />
            </span>
          ) : (
            <>
              <Brain className={`size-8 ${brainClasses.brain} transition-colors`} />
              {isStreaming ? (
                <Loader2
                  className={`size-5 ${brainClasses.accent} absolute -top-0.5 -right-0.5 animate-spin transition-colors`}
                  aria-hidden
                />
              ) : (
                <CirclePlay
                  className={`size-5 ${brainClasses.accent} absolute -top-0.5 -right-0.5 animate-pulse transition-colors`}
                  aria-hidden
                />
              )}
            </>
          )}
        </button>
      </div>
      {copiedToClipboard &&
        copyTooltipAnchor &&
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
          document.body
        )}
      {isEmpty ? (
        <div className="flex min-w-0 items-center gap-2">
          <span className="text-xs font-semibold text-foreground truncate">
            {t('activity.activity')}
          </span>
          <span className="text-[11px] text-muted-foreground truncate">
            {t('activity.emptyStats')}
          </span>
        </div>
      ) : (
        <div
          className="flex min-w-0 items-center gap-1.5 text-xs font-medium tabular-nums leading-none"
          title={`${sessionStats.totalActions} ${statTooltips.total} · ${sessionStats.completed} ${statTooltips.completed} · ${sessionStats.processing} ${statTooltips.processing}`}
        >
          <span className="font-semibold text-foreground shrink-0">
            {t('activity.activity')}
          </span>
          <span
            key={`total-${sessionStats.totalActions}`}
            className="rounded-full bg-muted/60 px-1.5 py-0.5 text-[10px] text-foreground stat-tick shrink-0"
            title={statTooltips.total}
          >
            <CountUpNumber value={sessionStats.totalActions} format="raw" />
          </span>
          {sessionTokenUsage && (
            <span
              className="truncate text-[11px] text-muted-foreground"
              title={t('header.tokenUsage')}
            >
              <CountUpNumber
                value={sessionTokenUsage.inputTokens}
                format="compact"
              />{' '}
              {t('header.inputShort')} /{' '}
              <CountUpNumber
                value={sessionTokenUsage.outputTokens}
                format="compact"
              />{' '}
              {t('header.outputShort')}
            </span>
          )}
        </div>
      )}
    </div>
  );
});
