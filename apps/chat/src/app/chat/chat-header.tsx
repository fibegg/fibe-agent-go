import { AGENT_WORK_MODE_KEYS, agentWorkMode } from './agent-mode-markers';
import type { ProviderUsageSnapshot } from '@shared/types';
import { ProviderUsagePill } from './provider-usage-pill';
import { useEffect, useMemo, useRef, useState } from 'react';
import {
  Activity,
  Menu,
  MessageSquare,
  MonitorUp,
  Search,
  X,
} from 'lucide-react';
import type { BrowseEntry } from './use-playground-selector';
import { CHAT_STATES, truncateError } from './chat-state';
import { getChatStateLabel, type ChatState } from './chat-state';
import { TypewriterText } from './typewriter-text';
import {
  formatCompactInteger,
  formatSessionDurationMs,
} from '../agent-thinking-utils';
import {
  INPUT_SEARCH,
  SEARCH_ICON_POSITION,
  CLEAR_BUTTON_POSITION,
} from '../ui-classes';
import { PANEL_HEADER_MIN_HEIGHT_PX } from '../layout-constants';
import { useT } from '../i18n';
import {
  CliButton,
  DiffButton,
  TerminalButton,
} from './chat-header-controls';
import {
  MoreActionsMenu,
  ProviderModelMenu,
  CompactConversationPicker,
} from './chat-header-menus';

export interface ChatHeaderProps {
  isMobile: boolean;
  agentName?: string;
  agentProvider?: string | null;
  agentProviderLabel?: string | null;
  currentModel?: string;
  state: string;
  agentMode?: string;
  errorMessage: string | null;
  sessionTimeMs: number;
  mobileSessionStats: {
    totalActions: number;
    completed: number;
    processing: number;
  };
  providerUsage?: ProviderUsageSnapshot | null;
  refreshingProviderUsage?: boolean;
  onRefreshProviderUsage?: () => void;
  sessionTokenUsage?: { inputTokens: number; outputTokens: number } | null;
  mobileBrainClasses: { brain: string; accent: string };
  statusClass: string;
  searchQuery: string;
  filteredMessagesCount: number;
  onSearchChange: (value: string) => void;
  onReconnect: () => void;
  onStartAuth: () => void;
  onOpenMenu: () => void;
  onOpenActivity: () => void;
  onToggleTerminal?: () => void;
  terminalOpen?: boolean;
  onToggleDiff?: () => void;
  diffOpen?: boolean;
  onTogglePreview?: () => void;
  previewOpen?: boolean;
  previewAvailable?: boolean;
  onToggleCli?: () => void;
  cliOpen?: boolean;
  tonyStarkMode?: boolean;
  onToggleTonyStarkMode?: () => void;
  onOpenFileBrowser?: () => void;
  currentEffort?: string;
  onEffortSelect?: (effort: string) => void;
  showModelSelector?: boolean;
  modelOptions?: string[];
  onModelSelect?: (model: string) => void;
  onModelInputChange?: (value: string) => void;
  modelLocked?: boolean;
  onRefreshModels?: () => void;
  refreshingModels?: boolean;
  playgroundEntries?: BrowseEntry[];
  playgroundLoading?: boolean;
  playgroundError?: string | null;
  playgroundCurrentLink?: string | null;
  playgroundLinking?: boolean;
  playgroundUnlinking?: boolean;
  playgroundCanGoBack?: boolean;
  playgroundBreadcrumbs?: string[];
  onPlaygroundOpen?: () => void;
  onPlaygroundBrowse?: (path: string) => void;
  onPlaygroundGoBack?: () => void;
  onPlaygroundGoToRoot?: () => void;
  onPlaygroundLink?: (path: string) => Promise<boolean>;
  onPlaygroundUnlink?: () => Promise<boolean>;
  onPlaygroundLinked?: () => void;
  onPlaygroundUnlinked?: () => void;
  onPlaygroundSmartMount?: () => void;
  sessionActions?: { fork?: () => void; compact?: () => void };
  onResetConversation?: () => void;
  sessionCount?: number;
  anyProcessing?: boolean;
  onToggleConversations?: () => void;
  conversationsOpen?: boolean;
  conversations?: import('./use-conversations').ConversationMeta[];
  activeConversationId?: string;
  onConversationSelect?: (id: string) => void;
  onConversationCreate?: () => Promise<void>;
}

function isKnownChatState(state: string): state is ChatState {
  return Object.values(CHAT_STATES).includes(state as ChatState);
}

export function ChatHeader(props: ChatHeaderProps) {
  const {
    isMobile,
    agentName,
    agentProvider,
    agentProviderLabel,
    currentModel,
    state,
    agentMode,
    errorMessage,
    sessionTimeMs,
    mobileSessionStats,
    sessionTokenUsage = null,
    providerUsage,
    refreshingProviderUsage,
    onRefreshProviderUsage,
    statusClass,
    searchQuery,
    filteredMessagesCount,
    onSearchChange,
    onReconnect,
    onStartAuth,
    onOpenMenu,
    onOpenActivity,
    onToggleTerminal,
    terminalOpen = false,
    onToggleDiff,
    diffOpen = false,
    onTogglePreview,
    previewOpen = false,
    previewAvailable = false,
    onToggleCli,
    cliOpen = false,
    onToggleTonyStarkMode,
    currentEffort = 'max',
    onEffortSelect,
    showModelSelector = false,
    modelOptions = [],
    onModelSelect,
    onModelInputChange,
    modelLocked = false,
    onRefreshModels,
    refreshingModels = false,
    sessionActions,
    onResetConversation,
    sessionCount = 1,
    anyProcessing = false,
    onToggleConversations,
    conversationsOpen = false,
    conversations,
    activeConversationId,
    onConversationSelect,
    onConversationCreate,
  } = props;

  const t = useT();
  const [searchOpen, setSearchOpen] = useState(false);
  const searchInputRef = useRef<HTMLInputElement>(null);
  const showSearchBar = searchOpen || searchQuery.length > 0;

  useEffect(() => {
    const handler = (event: KeyboardEvent) => {
      if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === 'f') {
        // Respect open file editor modal/dialog if one is active
        if (document.querySelector('[role="dialog"][aria-label]')) return;
        event.preventDefault();
        setSearchOpen(true);
        window.setTimeout(() => searchInputRef.current?.focus(), 0);
      } else if (event.key === 'Escape' && searchOpen) {
        setSearchOpen(false);
        if (searchQuery) onSearchChange('');
      }
    };
    window.addEventListener('keydown', handler);
    return () => window.removeEventListener('keydown', handler);
  }, [onSearchChange, searchOpen, searchQuery]);

  const toggleSearch = () => {
    if (showSearchBar) {
      setSearchOpen(false);
      if (searchQuery) onSearchChange('');
    } else {
      setSearchOpen(true);
      window.setTimeout(() => searchInputRef.current?.focus(), 0);
    }
  };

  const displayName = agentName || agentProviderLabel?.trim() || t('fileExplorer.title');
  const modelLabel = currentModel?.trim() ?? '';
  const isWorking = state === CHAT_STATES.AWAITING_RESPONSE;
  const isIdleAuthenticated = state === CHAT_STATES.AUTHENTICATED;
  const showProviderModel = isIdleAuthenticated || isWorking;

  const mode = agentMode && agentWorkMode(agentMode);
  const modeLabel = mode
    ? t(AGENT_WORK_MODE_KEYS[mode]) + (agentMode?.match(/(?:\.\.\.|…)$/)?.[0] ?? '')
    : agentMode;
  const statusContent =
    isWorking && modeLabel ? (
      <TypewriterText text={modeLabel} speed={40} />
    ) : state === CHAT_STATES.AGENT_OFFLINE && errorMessage ? (
      truncateError(errorMessage)
    ) : isKnownChatState(state) ? (
      getChatStateLabel(state, t)
    ) : (
      state
    );
  const statusTextClass = isWorking ? 'text-warning' : statusClass;

  const statsLabel = useMemo(() => {
    const parts: string[] = [];
    if (mobileSessionStats.totalActions > 0) {
      parts.push(
        mobileSessionStats.totalActions === 1
          ? t('header.actionOne')
          : t('header.actionsCount', { count: mobileSessionStats.totalActions }),
      );
    }
    if (sessionTokenUsage) {
      parts.push(
        `${formatCompactInteger(sessionTokenUsage.inputTokens)} ${t('header.inputShort')} / ${formatCompactInteger(sessionTokenUsage.outputTokens)} ${t('header.outputShort')}`,
      );
    }
    if (sessionTimeMs > 0) {
      parts.push(formatSessionDurationMs(sessionTimeMs));
    }
    return parts.join(' · ');
  }, [mobileSessionStats.totalActions, sessionTimeMs, sessionTokenUsage, t]);

  const statsAriaLabel = `${mobileSessionStats.totalActions} ${t('header.totalActions')} / ${mobileSessionStats.completed} ${t('header.completed')} / ${mobileSessionStats.processing} ${t('header.processing')}${sessionTokenUsage ? ` / ${sessionTokenUsage.inputTokens} ${t('header.inputShort')} / ${sessionTokenUsage.outputTokens} ${t('header.outputShort')}` : ''}${sessionTimeMs > 0 ? ` / ${formatSessionDurationMs(sessionTimeMs)}` : ''}`;

  const canShowReconnect =
    state === CHAT_STATES.AGENT_OFFLINE || state === CHAT_STATES.ERROR;
  const menuButtonLabel = t('header.openMenu');

  const busyBadge =
    anyProcessing && !isWorking ? (
      <span className="shrink-0 flex items-center gap-1 rounded-full bg-amber-500/15 px-2 py-0.5 text-[10px] font-medium text-amber-400 border border-amber-500/20 animate-pulse">
        <span className="h-1.5 w-1.5 rounded-full bg-amber-400" />
        {t('header.busyInAnotherTab')}
      </span>
    ) : null;

  const sessionBadge =
    sessionCount > 1 ? (
      <span
        className="shrink-0 flex items-center gap-1 rounded-full bg-primary/10 px-2 py-0.5 text-[10px] font-medium text-primary border border-primary/20"
        title={t('header.tabsConnected', { count: sessionCount })}
      >
        {t('header.tabCount', { count: sessionCount })}
      </span>
    ) : null;

  const showUsage =
    providerUsage ||
    (onRefreshProviderUsage &&
      agentProvider &&
      agentProvider !== 'mock' &&
      (isIdleAuthenticated || isWorking));

  const usagePill = showUsage ? (
    <ProviderUsagePill
      snapshot={providerUsage ?? null}
      refreshing={refreshingProviderUsage}
      onRefresh={onRefreshProviderUsage}
    />
  ) : null;

  return (
    <header
      className="relative z-30 shrink-0 border-b border-border bg-[var(--pwa-safe-area-bg)] px-3 pb-1.5 sm:px-4"
      style={{
        minHeight: PANEL_HEADER_MIN_HEIGHT_PX,
        paddingTop: 'max(0.375rem, var(--sat))',
      }}
    >
      <div className="flex h-10 items-center justify-between gap-2">
        {/* Left: mobile menu + provider/model picker or status */}
        <div className="flex min-w-0 flex-1 items-center gap-1.5">
          <button
            type="button"
            onClick={onOpenMenu}
            className="flex size-8 shrink-0 items-center justify-center rounded-lg bg-transparent text-primary transition-colors hover:bg-primary/10 active:scale-[0.98] lg:hidden"
            aria-label={menuButtonLabel}
            title={menuButtonLabel}
          >
            <Menu className="size-4 sm:size-5" />
          </button>

          {conversations &&
            conversations.length > 0 &&
            onConversationSelect && (
              <CompactConversationPicker
                conversations={conversations}
                activeId={activeConversationId ?? ''}
                onSelect={onConversationSelect}
                onCreate={onConversationCreate}
              />
            )}

          {sessionBadge}

          {showProviderModel ? (
            <ProviderModelMenu
              triggerClassName="-ml-1 inline-flex min-w-0 max-w-[60vw] items-center gap-1.5 px-1.5 py-1 text-left sm:max-w-[380px]"
              panelLabel={t('header.changeModelEffort')}
              showModelSelector={showModelSelector}
              currentModel={currentModel}
              modelOptions={modelOptions}
              onModelSelect={onModelSelect}
              onModelInputChange={onModelInputChange}
              modelLocked={modelLocked}
              onRefreshModels={onRefreshModels}
              refreshingModels={refreshingModels}
              currentEffort={currentEffort}
              onEffortSelect={onEffortSelect}
            >
              {isWorking && (
                <span className="relative flex size-2 shrink-0" aria-hidden>
                  <span className="absolute inline-flex size-full rounded-full bg-primary/60 motion-safe:animate-ping" />
                  <span className="relative inline-flex size-2 rounded-full bg-primary" />
                </span>
              )}
              <span
                className="truncate text-sm font-semibold text-foreground"
                title={displayName}
              >
                {displayName}
              </span>
              {modelLabel && (
                <>
                  <span className="shrink-0 text-muted-foreground/60">·</span>
                  <span
                    className="min-w-0 truncate text-xs font-medium text-muted-foreground"
                    title={t('header.modelTitle', { model: modelLabel })}
                  >
                    {modelLabel}
                  </span>
                </>
              )}
            </ProviderModelMenu>
          ) : (
            <span className={`min-w-0 truncate text-xs font-medium ${statusTextClass}`}>
              {statusContent}
            </span>
          )}

          {busyBadge}
        </div>

        {/* Right: compact 1-row action controls */}
        <div className="flex shrink-0 items-center gap-1">
          {usagePill}

          <button
            type="button"
            onClick={toggleSearch}
            className={`flex size-8 items-center justify-center rounded-md transition-colors shrink-0 sm:size-9 ${
              showSearchBar
                ? 'bg-primary/15 text-primary'
                : 'text-muted-foreground hover:bg-primary/10 hover:text-primary'
            }`}
            title={t('header.searchTitle')}
            aria-label={t('header.search')}
            aria-pressed={showSearchBar}
          >
            <Search className="size-4" />
          </button>

          {isMobile && (
            <button
              type="button"
              onClick={onOpenActivity}
              className="flex size-8 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-primary/10 hover:text-primary shrink-0"
              title={t('header.agentActivity')}
              aria-label={t('header.openAgentActivity')}
            >
              <Activity className={`size-4 ${isWorking ? 'text-primary animate-pulse' : ''}`} />
            </button>
          )}

          {onToggleConversations && (
            <button
              type="button"
              onClick={onToggleConversations}
              className={`hidden sm:flex size-9 rounded-md items-center justify-center transition-colors shrink-0 ${
                conversationsOpen
                  ? 'bg-primary/20 text-primary hover:bg-primary/30'
                  : 'text-muted-foreground hover:bg-primary/10 hover:text-primary'
              }`}
              title={t('header.conversations')}
              aria-label={t('header.toggleConversations')}
              aria-pressed={conversationsOpen}
              id="chat-header-conversations-btn"
            >
              <MessageSquare className="size-4" />
            </button>
          )}

          {onToggleDiff && (
            <DiffButton
              open={diffOpen}
              onToggle={onToggleDiff}
              className="hidden sm:flex size-9"
            />
          )}

          {onTogglePreview && previewAvailable && (
            <button
              type="button"
              onClick={onTogglePreview}
              className={`hidden sm:flex size-9 rounded-md items-center justify-center transition-colors shrink-0 ${
                previewOpen
                  ? 'bg-primary/20 text-primary hover:bg-primary/30'
                  : 'text-muted-foreground hover:bg-primary/10 hover:text-primary'
              }`}
              title={t('preview.title')}
              aria-label={t('preview.toggle')}
              aria-pressed={previewOpen}
            >
              <MonitorUp className="size-4" />
            </button>
          )}

          {onToggleCli && (
            <CliButton
              open={cliOpen}
              onToggle={onToggleCli}
              className="hidden sm:flex size-9"
            />
          )}

          {onToggleTerminal && (
            <TerminalButton
              open={terminalOpen}
              onToggle={onToggleTerminal}
              className="hidden sm:flex size-9"
            />
          )}

          {canShowReconnect && (
            <button
              type="button"
              onClick={onReconnect}
              className="h-8 rounded-lg bg-primary px-2.5 text-xs font-medium text-primary-foreground shadow-sm transition-opacity hover:opacity-90 focus:outline-none focus:ring-2 focus:ring-primary/30 sm:h-9 sm:px-3"
            >
              {t('header.reconnect')}
            </button>
          )}

          {state === CHAT_STATES.UNAUTHENTICATED && (
            <button
              type="button"
              onClick={onStartAuth}
              className="h-8 rounded-lg bg-primary px-2.5 text-xs font-medium text-primary-foreground shadow-sm transition-opacity hover:opacity-90 focus:outline-none focus:ring-2 focus:ring-primary/30 sm:h-9 sm:px-3"
            >
              {t('header.startAuth')}
            </button>
          )}

          <MoreActionsMenu
            isMobile={isMobile}
            sessionActions={sessionActions}
            playgroundProps={props}
            statsLabel={statsLabel}
            statsAriaLabel={statsAriaLabel}
            onStartAuth={onStartAuth}
            onOpenActivity={onOpenActivity}
            state={state}
            onToggleTerminal={onToggleTerminal}
            terminalOpen={terminalOpen}
            onToggleDiff={onToggleDiff}
            diffOpen={diffOpen}
            onTogglePreview={onTogglePreview}
            previewOpen={previewOpen}
            previewAvailable={previewAvailable}
            onToggleCli={onToggleCli}
            cliOpen={cliOpen}
            onToggleTonyStarkMode={onToggleTonyStarkMode}
            onResetConversation={onResetConversation}
          />
        </div>
      </div>

      {/* On-demand search bar */}
      {showSearchBar && (
        <div className="mt-1.5 flex items-center gap-2 pb-1">
          <div className="relative h-8 flex-1">
            <Search className={SEARCH_ICON_POSITION} aria-hidden />
            <input
              ref={searchInputRef}
              type="text"
              value={searchQuery}
              onChange={(e) => onSearchChange(e.target.value)}
              placeholder={t('header.searchPlaceholder')}
              className={INPUT_SEARCH}
            />
            {searchQuery && (
              <button
                type="button"
                onClick={() => onSearchChange('')}
                className={CLEAR_BUTTON_POSITION}
                aria-label={t('header.clearSearch')}
              >
                <X className="size-3.5" />
              </button>
            )}
          </div>
          {searchQuery && (
            <span className="shrink-0 text-[11px] text-muted-foreground">
              {filteredMessagesCount === 1
                ? t('header.foundOne')
                : t('header.foundMany', { count: filteredMessagesCount })}
            </span>
          )}
          <button
            type="button"
            onClick={toggleSearch}
            className="flex size-7 shrink-0 items-center justify-center rounded-md text-muted-foreground hover:bg-muted hover:text-foreground"
            aria-label={t('common.close')}
          >
            <X className="size-3.5" />
          </button>
        </div>
      )}
    </header>
  );
}
