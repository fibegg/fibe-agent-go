import { useState } from 'react';
import {
  ArrowLeft,
  ChevronDown,
  Loader2,
  Search,
  Settings,
  SlidersHorizontal,
  X,
} from 'lucide-react';
import { Link, useParams } from 'react-router-dom';
import {
  ActivityStoryList,
  ActivityStoryDetailPanel,
} from '../activity-review-panel';
import { ActivityTypeFilters } from '../activity-type-filters';
import { ChatSettingsModal } from '../chat/chat-settings-modal';
import {
  useActivityReviewData,
  type ActivityReviewData,
} from '../use-activity-review-data';
import {
  RIGHT_SIDEBAR_WIDTH_PX,
  PANEL_HEADER_MIN_HEIGHT_PX,
} from '../layout-constants';
import {
  BUTTON_ICON_ACCENT_SM,
  INPUT_SEARCH,
  SEARCH_ICON_POSITION,
  CLEAR_BUTTON_POSITION,
} from '../ui-classes';
import { CHAT_STATES } from '../chat/chat-state';
import { useT } from '../i18n';

export type { ActivityReviewData };

export function ActivityReviewPage() {
  const t = useT();
  const {
    activityId: routeActivityId,
    storyId: routeStoryId,
    activityStoryId,
  } = useParams<{
    activityId?: string;
    storyId?: string;
    activityStoryId?: string;
  }>();

  const [filterOpen, setFilterOpen] = useState(false);
  const [mobileListOpen, setMobileListOpen] = useState(false);
  const [showAutoHighlights, setShowAutoHighlights] = useState(true);

  const {
    loading,
    error,
    activityStories,
    filteredStories,
    selectedStory,
    selectedIndexSafe,
    typeFilter,
    setTypeFilter,
    activitySearchQuery,
    setActivitySearchQuery,
    settingsOpen,
    setSettingsOpen,
    brainButtonRef,
    copyAnimating,
    copyTooltipAnchor,
    handleSelectStory,
    runCopyActivityWithAnimation,
    closeSettings,
    isFollowing,
    setIsFollowing,
    liveResponseText,
    brainState,
  } = useActivityReviewData({
    activityId: routeActivityId,
    storyId: routeStoryId,
    activityStoryId,
  });

  if (loading) {
    return (
      <div className="min-h-screen flex items-center justify-center bg-background">
        <div className="flex flex-col items-center gap-3">
          <Loader2 className="size-8 animate-spin text-primary" />
          <span className="text-sm text-muted-foreground">
            {t('activity.loadingActivities')}
          </span>
        </div>
      </div>
    );
  }

  if (error) {
    return (
      <div className="min-h-screen flex items-center justify-center bg-background">
        <div className="flex flex-col items-center gap-4 text-center px-4">
          <p className="text-sm text-destructive">{error}</p>
          <Link
            to="/"
            className="text-sm text-primary hover:text-primary flex items-center gap-2"
          >
            <ArrowLeft className="size-4" />
            {t('activity.backToChat')}
          </Link>
        </div>
      </div>
    );
  }

  const emptyMessage =
    activityStories.length === 0
      ? t('activity.noStoriesYet')
      : activitySearchQuery.trim()
        ? t('activity.noStoriesSearch')
        : typeFilter.length > 0
          ? t('activity.noStoriesFilters')
          : t('activity.noStories');

  return (
    <div className="flex h-screen w-full min-h-0 flex-col overflow-hidden bg-background">
      {/* Unified single top bar for both desktop and mobile */}
      <header
        className="flex flex-wrap items-center gap-2 border-b border-border bg-card px-3 py-2 shrink-0 sm:px-4"
        style={{ minHeight: PANEL_HEADER_MIN_HEIGHT_PX }}
      >
        <Link
          to="/"
          className="flex items-center gap-1.5 text-sm text-muted-foreground hover:text-foreground shrink-0 rounded-md p-1 -m-1 hover:bg-primary/10 transition-colors"
          aria-label={t('activity.backToChat')}
        >
          <ArrowLeft className="size-4 shrink-0" />
          <span className="hidden sm:inline">{t('activity.back')}</span>
        </Link>

        {/* Mobile-only collapsible event selector */}
        <button
          type="button"
          onClick={() => setMobileListOpen((v) => !v)}
          aria-expanded={mobileListOpen}
          aria-label={t('activity.selectEvent')}
          className="flex md:hidden min-w-0 flex-1 items-center justify-between gap-2 rounded-md border border-border/60 bg-background px-2.5 py-1.5 text-left text-xs font-medium text-foreground"
        >
          <span className="truncate">
            {filteredStories.length > 0
              ? `${selectedIndexSafe + 1}/${filteredStories.length} · ${t('activity.eventsCount', { count: filteredStories.length })}`
              : t('activity.activity')}
          </span>
          <ChevronDown
            className={`size-3.5 shrink-0 text-muted-foreground transition-transform ${mobileListOpen ? 'rotate-180' : ''}`}
            aria-hidden
          />
        </button>

        {/* Single unified search bar */}
        <div className="relative order-3 h-8 w-full min-w-0 md:order-none md:max-w-sm md:flex-1">
          <Search className={SEARCH_ICON_POSITION} aria-hidden />
          <input
            type="text"
            value={activitySearchQuery}
            onChange={(e) => setActivitySearchQuery(e.target.value)}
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

        <div className="flex items-center gap-1.5 ml-auto shrink-0">
          <button
            id="follow-activity-toggle"
            type="button"
            aria-pressed={isFollowing}
            onClick={() => setIsFollowing((v) => !v)}
            className={`
              flex items-center gap-1.5 px-2.5 py-1 rounded-full border text-[11px] font-medium shrink-0
              transition-all duration-200 focus:outline-none focus:ring-2
              ${
                isFollowing
                  ? 'bg-emerald-500/15 border-emerald-500/40 text-emerald-300 shadow-sm shadow-emerald-500/20 focus:ring-emerald-500/40'
                  : 'bg-muted/30 border-border text-muted-foreground hover:bg-muted/60 hover:text-foreground focus:ring-primary/30'
              }
            `}
          >
            <span className="relative flex size-2 shrink-0" aria-hidden>
              {isFollowing ? (
                <>
                  <span className="animate-ping absolute inline-flex h-full w-full rounded-full bg-emerald-400 opacity-75" />
                  <span className="relative inline-flex rounded-full size-2 bg-emerald-500" />
                </>
              ) : (
                <span className="relative inline-flex rounded-full size-2 bg-muted-foreground/50" />
              )}
            </span>
            <span>{t('activity.follow')}</span>
            {isFollowing && (
              <span className="text-[10px] text-emerald-400/80 italic">
                {t('activity.live')}
              </span>
            )}
          </button>

          <button
            type="button"
            onClick={() => setFilterOpen((v) => !v)}
            className={`relative flex size-8 items-center justify-center rounded-md transition-colors shrink-0 ${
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
            className={BUTTON_ICON_ACCENT_SM}
            title={t('settings.title')}
            aria-label={t('settings.title')}
            onClick={() => setSettingsOpen(true)}
          >
            <Settings className="size-3.5 sm:size-4" />
          </button>
        </div>
      </header>

      {/* Expandable activity type filters */}
      {filterOpen && (
        <div className="border-b border-border/50 bg-card/50 px-3 py-2 shrink-0 sm:px-4">
          <ActivityTypeFilters
            typeFilter={typeFilter}
            onTypeFilterChange={setTypeFilter}
          />
        </div>
      )}

      {/* Mobile collapsible event picker drawer */}
      {mobileListOpen && (
        <div className="md:hidden max-h-[45dvh] overflow-y-auto border-b border-border bg-background shrink-0">
          <ActivityStoryList
            stories={filteredStories}
            selectedIndex={selectedIndexSafe}
            onSelectStory={(index) => {
              handleSelectStory(index);
              setMobileListOpen(false);
            }}
            isFollowing={isFollowing}
            emptyMessage={emptyMessage}
          />
        </div>
      )}

      {/* Main split: Desktop sidebar + Detail reader */}
      <div className="flex-1 flex min-h-0 min-w-0 overflow-hidden">
        <aside
          className="hidden md:flex flex-col flex-shrink-0 bg-background border-r border-border transition-all duration-300 overflow-hidden"
          style={{ width: RIGHT_SIDEBAR_WIDTH_PX, minWidth: 0 }}
        >
          <ActivityStoryList
            stories={filteredStories}
            selectedIndex={selectedIndexSafe}
            onSelectStory={handleSelectStory}
            isFollowing={isFollowing}
            emptyMessage={emptyMessage}
          />
        </aside>

        <ActivityStoryDetailPanel
          selectedStory={selectedStory}
          detailSearchQuery={activitySearchQuery}
          showAutoHighlights={showAutoHighlights}
          onToggleAutoHighlights={() => setShowAutoHighlights((v) => !v)}
          copyAnimating={copyAnimating}
          copyTooltipAnchor={copyTooltipAnchor}
          brainButtonRef={brainButtonRef}
          onCopyClick={() => void runCopyActivityWithAnimation()}
          liveResponseText={liveResponseText}
          brainState={brainState}
          totalStories={activityStories.length}
          completedStories={
            brainState === 'working'
              ? Math.max(0, activityStories.length - 1)
              : activityStories.length
          }
          isFollowing={isFollowing}
        />
      </div>

      <ChatSettingsModal
        open={settingsOpen}
        onClose={closeSettings}
        state={CHAT_STATES.AUTHENTICATED}
        onStartAuth={() => undefined}
        onReauthenticate={() => undefined}
        onLogout={() => undefined}
      />
    </div>
  );
}
