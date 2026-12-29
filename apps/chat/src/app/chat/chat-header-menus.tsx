import { useCallback, useEffect, useRef, useState } from 'react';
import { createPortal } from 'react-dom';
import {
  Activity,
  Command,
  Ellipsis,
  GitCompareArrows,
  GitFork,
  Minimize2,
  MonitorUp,
  Moon,
  MessageSquare,
  Plus,
  RefreshCcw,
  CirclePlay,
  Sun,
  TerminalSquare,
} from 'lucide-react';
import { Link } from 'react-router-dom';
import { DEFAULT_EFFORT, EFFORT_OPTIONS, resolveEffort } from '@shared/effort.constants';
import { CHAT_STATES } from './chat-state';
import { ModelSelector } from './model-selector';
import { LocaleSelector } from '../locale-selector';
import { shouldHideThemeSwitch } from '../embed-config';
import {
  getEffectiveTheme,
  onThemeChanged,
  setStoredTheme,
  THEME_OPTIONS,
  type Theme,
} from '../theme';
import { useT, type TranslationKey } from '../i18n';
import {
  computeFloatingPanelRect,
  MORE_MENU_PANEL_ATTR,
  PROVIDER_MODEL_PANEL_ATTR,
  MORE_MENU_ITEM_CLASS,
  MORE_MENU_ITEM_ACTIVE_CLASS,
  type FloatingPanelRect,
} from './chat-header-utils';
import {
  StarkGlassesIcon,
  PlaygroundSelectorSlot,
} from './chat-header-controls';
import type { ChatHeaderProps } from './chat-header';

function MenuThemeSwitcher() {
  const t = useT();
  const [theme, setTheme] = useState<Theme>(() => getEffectiveTheme());

  useEffect(() => onThemeChanged(() => setTheme(getEffectiveTheme())), []);

  if (shouldHideThemeSwitch()) return null;

  return (
    <div className="mt-1 border-t border-border/40 px-2.5 py-2">
      <div className="mb-2 flex items-center gap-2 text-xs font-medium text-muted-foreground">
        {theme === 'light' ? (
          <Sun className="size-3.5" aria-hidden />
        ) : (
          <Moon className="size-3.5" aria-hidden />
        )}
        <span>{t('theme.selector')}</span>
      </div>
      <div
        className="grid grid-cols-2 gap-1"
        role="radiogroup"
        aria-label={t('theme.selector')}
      >
        {THEME_OPTIONS.map((option) => {
          const selected = option.value === theme;
          return (
            <button
              key={option.value}
              type="button"
              role="radio"
              aria-checked={selected}
              onClick={() => {
                setStoredTheme(option.value);
                setTheme(option.value);
              }}
              className={`h-8 rounded-md border px-2 text-xs font-medium transition-colors ${
                selected
                  ? 'border-primary/60 bg-primary/20 text-primary'
                  : 'border-border/50 bg-background text-muted-foreground hover:bg-primary/10 hover:text-foreground'
              }`}
            >
              {t(option.labelKey)}
            </button>
          );
        })}
      </div>
    </div>
  );
}

export function EffortRange({
  currentEffort,
  onEffortSelect,
}: {
  currentEffort: string;
  onEffortSelect: (effort: string) => void;
}) {
  const t = useT();
  const selectedEffort = resolveEffort(currentEffort);
  const selectedIndex = Math.max(0, EFFORT_OPTIONS.indexOf(selectedEffort));
  const selectedLabel = t(`effort.${selectedEffort}` as TranslationKey);

  const handleChange = (value: string) => {
    const index = Math.max(
      0,
      Math.min(EFFORT_OPTIONS.length - 1, Number(value)),
    );
    onEffortSelect(EFFORT_OPTIONS[index]);
  };

  return (
    <div className="space-y-2 rounded-lg border border-border/40 bg-background/35 p-3">
      <div className="flex items-center justify-between gap-3">
        <span className="text-xs font-semibold uppercase tracking-wider text-muted-foreground">
          {t('header.effort')}
        </span>
        <span className="text-xs font-medium text-foreground">
          {selectedEffort === 'auto' ? t('effort.providerDefault') : selectedLabel}
        </span>
      </div>
      <input
        type="range"
        min={0}
        max={EFFORT_OPTIONS.length - 1}
        step={1}
        value={selectedIndex}
        onChange={(e) => handleChange(e.target.value)}
        className="h-2 w-full cursor-pointer accent-primary"
        aria-label={t('header.effort')}
        aria-valuetext={selectedLabel}
      />
      <div className="grid auto-cols-fr grid-flow-col gap-1 text-[10px] text-muted-foreground">
        {EFFORT_OPTIONS.map((effort) => (
          <span
            key={effort}
            className={`truncate text-center ${effort === selectedEffort ? 'font-medium text-primary' : ''}`}
          >
            {t(`effort.${effort}` as TranslationKey)}
          </span>
        ))}
      </div>
    </div>
  );
}

export interface ProviderModelMenuProps {
  children: React.ReactNode;
  triggerClassName: string;
  panelLabel: string;
  placement?: 'above' | 'below';
  showModelSelector?: boolean;
  currentModel?: string;
  modelOptions?: string[];
  onModelSelect?: (model: string) => void;
  onModelInputChange?: (value: string) => void;
  modelLocked?: boolean;
  onRefreshModels?: () => void;
  refreshingModels?: boolean;
  currentEffort?: string;
  onEffortSelect?: (effort: string) => void;
}

export function ProviderModelMenu({
  children,
  triggerClassName,
  panelLabel,
  placement = 'below',
  showModelSelector = false,
  currentModel = '',
  modelOptions = [],
  onModelSelect,
  onModelInputChange,
  modelLocked = false,
  onRefreshModels,
  refreshingModels = false,
  currentEffort = DEFAULT_EFFORT,
  onEffortSelect,
}: ProviderModelMenuProps) {
  const t = useT();
  const [open, setOpen] = useState(false);
  const [panelRect, setPanelRect] = useState<FloatingPanelRect | null>(null);
  const triggerRef = useRef<HTMLButtonElement>(null);
  const hasModelControls =
    showModelSelector && Boolean(onModelSelect && onModelInputChange);
  const hasEffortControls = Boolean(onEffortSelect);
  const hasControls = hasModelControls || hasEffortControls;

  const updateRect = useCallback(() => {
    const trigger = triggerRef.current;
    if (!trigger) return;
    setPanelRect(computeFloatingPanelRect(trigger, 360, placement));
  }, [placement]);

  useEffect(() => {
    if (!open) {
      setPanelRect(null);
      return;
    }
    updateRect();
    window.addEventListener('scroll', updateRect, true);
    window.addEventListener('resize', updateRect);
    window.visualViewport?.addEventListener('resize', updateRect);
    return () => {
      window.removeEventListener('scroll', updateRect, true);
      window.removeEventListener('resize', updateRect);
      window.visualViewport?.removeEventListener('resize', updateRect);
    };
  }, [open, updateRect]);

  useEffect(() => {
    if (!open) return;
    const handlePointerDown = (e: MouseEvent) => {
      const target = e.target as HTMLElement;
      if (triggerRef.current?.contains(target)) return;
      if (target.closest(`[${PROVIDER_MODEL_PANEL_ATTR}]`)) return;
      if (target.closest('[data-model-selector-panel]')) return;
      setOpen(false);
    };
    const handleKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape') {
        setOpen(false);
        triggerRef.current?.focus();
      }
    };
    document.addEventListener('mousedown', handlePointerDown);
    document.addEventListener('keydown', handleKeyDown);
    return () => {
      document.removeEventListener('mousedown', handlePointerDown);
      document.removeEventListener('keydown', handleKeyDown);
    };
  }, [open]);

  if (!hasControls) {
    return <div className={triggerClassName}>{children}</div>;
  }

  return (
    <>
      <button
        ref={triggerRef}
        type="button"
        onClick={() => setOpen((value) => !value)}
        className={`${triggerClassName} rounded-md transition-colors hover:bg-primary/10 focus:outline-none focus:ring-2 focus:ring-primary/30`}
        aria-haspopup="dialog"
        aria-expanded={open}
        aria-label={panelLabel}
        aria-description={[currentModel, t(`effort.${resolveEffort(currentEffort)}`)].filter(Boolean).join(' · ')}
        title={panelLabel}
      >
        {children}
      </button>
      {open &&
        panelRect &&
        createPortal(
          <div
            data-provider-model-menu=""
            role="dialog"
            aria-label={panelLabel}
            className="z-[100] flex flex-col gap-3 overflow-y-auto rounded-lg border border-border bg-card p-3 shadow-xl shadow-black/30 "
            style={{
              position: 'fixed',
              top: panelRect.top,
              transform: placement === 'above' ? 'translateY(-100%)' : undefined,
              left: panelRect.left,
              width: panelRect.width,
              maxHeight: panelRect.maxHeight,
            }}
          >
            {hasModelControls && onModelSelect && onModelInputChange && (
              <div className="space-y-2">
                <span className="text-xs font-semibold uppercase tracking-wider text-muted-foreground">
                  {t('header.model')}
                </span>
                <ModelSelector
                  currentModel={currentModel}
                  options={modelOptions}
                  onSelect={(model) => {
                    onModelSelect(model);
                    setOpen(false);
                  }}
                  onInputChange={onModelInputChange}
                  visible={true}
                  modelLocked={modelLocked}
                  onRefresh={onRefreshModels}
                  refreshing={refreshingModels}
                  variant="inline"
                />
              </div>
            )}
            {onEffortSelect && (
              <EffortRange
                currentEffort={currentEffort}
                onEffortSelect={onEffortSelect}
              />
            )}
          </div>,
          document.body,
        )}
    </>
  );
}

export interface MoreActionsMenuProps {
  playgroundProps: ChatHeaderProps;
  isMobile?: boolean;
  statsLabel: string;
  statsAriaLabel: string;
  onStartAuth: () => void;
  onOpenActivity?: () => void;
  state: string;
  onOpenFileBrowser?: () => void;
  onToggleTerminal?: () => void;
  terminalOpen: boolean;
  onToggleDiff?: () => void;
  diffOpen: boolean;
  onTogglePreview?: () => void;
  previewOpen?: boolean;
  previewAvailable?: boolean;
  onToggleCli?: () => void;
  cliOpen: boolean;
  onToggleTonyStarkMode?: () => void;
  sessionActions?: { fork?: () => void; compact?: () => void };
  onResetConversation?: () => void;
}

export function MoreActionsMenu({
  playgroundProps,
  isMobile = false,
  statsLabel,
  statsAriaLabel,
  onStartAuth,
  onOpenActivity,
  state,
  onToggleTerminal,
  terminalOpen,
  onToggleDiff,
  diffOpen,
  onTogglePreview,
  previewOpen = false,
  previewAvailable = false,
  onToggleCli,
  cliOpen,
  onToggleTonyStarkMode,
  sessionActions,
  onResetConversation,
}: MoreActionsMenuProps) {
  const t = useT();
  const [open, setOpen] = useState(false);
  const [panelRect, setPanelRect] = useState<FloatingPanelRect | null>(null);
  const triggerRef = useRef<HTMLButtonElement>(null);

  const updateRect = useCallback(() => {
    const trigger = triggerRef.current;
    if (!trigger) return;
    const rect = computeFloatingPanelRect(trigger, 360);
    const triggerRect = trigger.getBoundingClientRect();
    setPanelRect({
      ...rect,
      left: Math.max(8, triggerRect.right - rect.width),
    });
  }, []);

  useEffect(() => {
    if (!open) {
      setPanelRect(null);
      return;
    }
    updateRect();
    window.addEventListener('scroll', updateRect, true);
    window.addEventListener('resize', updateRect);
    window.visualViewport?.addEventListener('resize', updateRect);
    return () => {
      window.removeEventListener('scroll', updateRect, true);
      window.removeEventListener('resize', updateRect);
      window.visualViewport?.removeEventListener('resize', updateRect);
    };
  }, [open, updateRect]);

  useEffect(() => {
    if (!open) return;
    const handlePointerDown = (e: MouseEvent) => {
      const target = e.target as HTMLElement;
      if (triggerRef.current?.contains(target)) return;
      if (target.closest(`[${MORE_MENU_PANEL_ATTR}]`)) return;
      if (target.closest('[data-playground-selector-panel]')) return;
      setOpen(false);
    };
    const handleKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape') setOpen(false);
    };
    document.addEventListener('mousedown', handlePointerDown);
    document.addEventListener('keydown', handleKeyDown);
    return () => {
      document.removeEventListener('mousedown', handlePointerDown);
      document.removeEventListener('keydown', handleKeyDown);
    };
  }, [open]);

  const runAndClose = useCallback((fn: () => void) => {
    fn();
    setOpen(false);
  }, []);

  const canShowStartAuth = state === CHAT_STATES.UNAUTHENTICATED;

  return (
    <div className="shrink-0">
      <button
        ref={triggerRef}
        type="button"
        onClick={() => setOpen((value) => !value)}
        className="flex size-8 items-center justify-center rounded-lg text-muted-foreground transition-colors hover:bg-primary/10 hover:text-primary focus:outline-none focus:ring-2 focus:ring-primary/30 sm:size-9"
        title={t('header.moreActions')}
        aria-label={t('header.moreActions')}
        aria-haspopup="menu"
        aria-expanded={open}
      >
        <Ellipsis className="size-5" aria-hidden />
      </button>
      {open &&
        panelRect &&
        createPortal(
          <div
            data-chat-header-more-menu=""
            role="menu"
            aria-label={t('header.chatActions')}
            className="z-[100] flex flex-col overflow-hidden rounded-lg border border-border bg-card p-1.5 shadow-xl shadow-black/30 "
            style={{
              position: 'fixed',
              top: panelRect.top,
              left: panelRect.left,
              width: panelRect.width,
              maxHeight: panelRect.maxHeight,
            }}
          >
            <div className="min-h-0 overflow-y-auto">
              {isMobile && onOpenActivity && (
                <button
                  type="button"
                  role="menuitem"
                  onClick={() => runAndClose(onOpenActivity)}
                  className={MORE_MENU_ITEM_CLASS}
                >
                  <Activity className="size-4 shrink-0 text-primary" />
                  <span className="min-w-0 flex-1 truncate">
                    {t('header.agentActivity')}
                  </span>
                </button>
              )}

              {onToggleDiff && (
                <button
                  type="button"
                  role="menuitem"
                  onClick={() => runAndClose(onToggleDiff)}
                  className={`${MORE_MENU_ITEM_CLASS} ${diffOpen ? MORE_MENU_ITEM_ACTIVE_CLASS : ''}`}
                >
                  <GitCompareArrows className="size-4 shrink-0 text-emerald-300" />
                  <span className="min-w-0 flex-1 truncate">
                    {t('header.gitDiff')}
                  </span>
                </button>
              )}

              {onTogglePreview && previewAvailable && (
                <button
                  type="button"
                  role="menuitem"
                  onClick={() => runAndClose(onTogglePreview)}
                  className={`${MORE_MENU_ITEM_CLASS} ${previewOpen ? MORE_MENU_ITEM_ACTIVE_CLASS : ''}`}
                >
                  <MonitorUp className="size-4 shrink-0 text-primary" />
                  <span className="min-w-0 flex-1 truncate">
                    {t('preview.title')}
                  </span>
                </button>
              )}

              {onToggleTerminal && (
                <button
                  type="button"
                  role="menuitem"
                  onClick={() => runAndClose(onToggleTerminal)}
                  className={`${MORE_MENU_ITEM_CLASS} ${terminalOpen ? MORE_MENU_ITEM_ACTIVE_CLASS : ''}`}
                >
                  <TerminalSquare className="size-4 shrink-0 text-primary" />
                  <span className="min-w-0 flex-1 truncate">
                    {t('header.terminal')}
                  </span>
                </button>
              )}

              {onToggleCli && (
                <button
                  type="button"
                  role="menuitem"
                  onClick={() => runAndClose(onToggleCli)}
                  className={`${MORE_MENU_ITEM_CLASS} ${cliOpen ? MORE_MENU_ITEM_ACTIVE_CLASS : ''}`}
                >
                  <Command className="size-4 shrink-0 text-blue-300" />
                  <span className="min-w-0 flex-1 truncate">
                    {t('header.commands')}
                  </span>
                </button>
              )}

              <PlaygroundSelectorSlot props={playgroundProps} variant="menu" />

              {onToggleTonyStarkMode && (
                <Link
                  to="/stark"
                  role="menuitem"
                  onClick={() => setOpen(false)}
                  className={MORE_MENU_ITEM_CLASS}
                  title={t('header.tonyStark')}
                >
                  <StarkGlassesIcon className="size-4 shrink-0 text-cyan-400" />
                  <span className="min-w-0 flex-1 truncate">
                    {t('header.tonyStark')}
                  </span>
                </Link>
              )}

              {canShowStartAuth && (
                <button
                  type="button"
                  role="menuitem"
                  onClick={() => runAndClose(onStartAuth)}
                  className={MORE_MENU_ITEM_CLASS}
                >
                  <CirclePlay className="size-4 shrink-0 text-primary" />
                  <span className="min-w-0 flex-1 truncate">
                    {t('header.startAuth')}
                  </span>
                </button>
              )}

              {(sessionActions?.fork ||
                sessionActions?.compact ||
                onResetConversation) && (
                <div className="mt-1 border-t border-border/40 pt-1">
                  {sessionActions?.fork && (
                    <button
                      type="button"
                      role="menuitem"
                      className={MORE_MENU_ITEM_CLASS}
                      onClick={() => runAndClose(sessionActions.fork!)}
                      title={t('session.forkHint')}
                    >
                      <GitFork className="size-4 shrink-0 text-muted-foreground" />
                      <span className="min-w-0 flex-1 truncate">
                        {t('session.fork')}
                      </span>
                    </button>
                  )}
                  {sessionActions?.compact && (
                    <button
                      type="button"
                      role="menuitem"
                      className={MORE_MENU_ITEM_CLASS}
                      onClick={() => runAndClose(sessionActions.compact!)}
                      title={t('session.compactHint')}
                    >
                      <Minimize2 className="size-4 shrink-0 text-muted-foreground" />
                      <span className="min-w-0 flex-1 truncate">
                        {t('session.compact')}
                      </span>
                    </button>
                  )}
                  {onResetConversation && (
                    <button
                      type="button"
                      id="chat-header-reset-conversation-btn"
                      role="menuitem"
                      onClick={() => runAndClose(onResetConversation)}
                      className={`${MORE_MENU_ITEM_CLASS} text-rose-400/80 hover:bg-rose-500/10 hover:text-rose-300`}
                    >
                      <RefreshCcw className="size-4 shrink-0" />
                      <span className="min-w-0 flex-1 truncate">
                        {t('settings.resetTitle')}
                      </span>
                    </button>
                  )}
                </div>
              )}

              <MenuThemeSwitcher />
              <LocaleSelector variant="menu" />

              {statsLabel && (
                <div className="mt-1 border-t border-border/40 px-2.5 py-2">
                  <div
                    className="text-xs font-medium tabular-nums text-muted-foreground"
                    aria-label={statsAriaLabel}
                    title={statsAriaLabel}
                  >
                    {statsLabel}
                  </div>
                </div>
              )}
            </div>
          </div>,
          document.body,
        )}
    </div>
  );
}

export function CompactConversationPicker({
  conversations,
  activeId,
  onSelect,
  onCreate,
}: {
  conversations: import('./use-conversations').ConversationMeta[];
  activeId: string;
  onSelect: (id: string) => void;
  onCreate?: () => Promise<void>;
}) {
  const t = useT();
  const [open, setOpen] = useState(false);
  const triggerRef = useRef<HTMLButtonElement>(null);
  const menuRef = useRef<HTMLDivElement>(null);
  const [rect, setRect] = useState<{
    top: number;
    left: number;
    width: number;
  } | null>(null);

  const activeConv = conversations.find((c) => c.id === activeId);
  const label = activeConv?.title ?? t('header.conversations');

  const openPicker = useCallback(() => {
    const el = triggerRef.current;
    if (!el) return;
    const r = el.getBoundingClientRect();
    setRect({ top: r.bottom + 4, left: r.left, width: Math.max(200, r.width) });
    setOpen(true);
  }, []);

  useEffect(() => {
    if (!open) return;
    const close = (e: MouseEvent) => {
      const target = e.target as Node;
      if (triggerRef.current?.contains(target)) return;
      if (menuRef.current?.contains(target)) return;
      setOpen(false);
    };
    const esc = (e: KeyboardEvent) => {
      if (e.key === 'Escape') setOpen(false);
    };
    document.addEventListener('mousedown', close);
    document.addEventListener('keydown', esc);
    return () => {
      document.removeEventListener('mousedown', close);
      document.removeEventListener('keydown', esc);
    };
  }, [open]);

  const handleSelect = useCallback(
    (id: string) => {
      onSelect(id);
      setOpen(false);
    },
    [onSelect],
  );

  const handleCreate = useCallback(async () => {
    setOpen(false);
    await onCreate?.();
  }, [onCreate]);

  return (
    <>
      <button
        ref={triggerRef}
        type="button"
        onClick={open ? () => setOpen(false) : openPicker}
        aria-label={t('header.switchConversation')}
        className={`inline-flex size-7 shrink-0 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-primary/10 hover:text-primary focus:outline-none focus:ring-2 focus:ring-primary/30 ${open ? 'bg-primary/15 text-primary' : ''}`}
        title={label}
      >
        <MessageSquare className="size-4 shrink-0 text-primary" aria-hidden />
      </button>
      {open &&
        rect &&
        createPortal(
          <div
            ref={menuRef}
            role="menu"
            aria-label={t('header.conversations')}
            className="fixed z-[200] min-w-[180px] overflow-hidden rounded-lg border border-border bg-card shadow-xl shadow-black/30 py-1"
            style={{ top: rect.top, left: rect.left, width: rect.width }}
          >
            <div className="max-h-60 overflow-y-auto">
              {conversations.map((c) => (
                <button
                  key={c.id}
                  type="button"
                  role="menuitem"
                  onClick={() => handleSelect(c.id)}
                  className={`flex w-full items-center gap-2 px-3 py-2 text-left text-xs transition-colors ${
                    c.id === activeId
                      ? 'bg-primary/15 text-primary'
                      : 'text-foreground hover:bg-muted/50'
                  }`}
                >
                  <MessageSquare className="size-3 shrink-0 text-muted-foreground/60" />
                  <span className="min-w-0 flex-1 truncate font-medium">
                    {c.title}
                  </span>
                </button>
              ))}
            </div>
            {onCreate && (
              <div className="border-t border-border/40 px-1 pt-1">
                <button
                  type="button"
                  role="menuitem"
                  onClick={handleCreate}
                  className="flex w-full items-center gap-2 rounded-md px-2 py-1.5 text-xs text-primary hover:bg-primary/10 transition-colors"
                >
                  <Plus className="size-3.5 shrink-0" />
                  <span>{t('conversation.newChat')}</span>
                </button>
              </div>
            )}
          </div>,
          document.body,
        )}
    </>
  );
}
