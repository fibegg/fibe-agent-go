import { useEffect, useRef, useState } from 'react';
import type { ReactNode } from 'react';
import {
  Activity,
  DatabaseZap,
  Download,
  Key,
  Loader2,
  LogOut,
  MessageSquareText,
  ServerCog,
  ShieldCheck,
  Trash2,
  X,
} from 'lucide-react';
import { apiRequest } from '../api-url';
import { API_PATHS } from '@shared/api-paths';
import { ThemeSelector } from '../theme-selector';
import { CHAT_STATES } from './chat-state';
import type { ChatState } from './chat-state';
import { shouldHideThemeSwitch } from '../embed-config';
import {
  BUTTON_DESTRUCTIVE_GHOST,
  BUTTON_OUTLINE_ACCENT,
  MODAL_CARD,
  MODAL_OVERLAY_DARK,
  SETTINGS_CLOSE_BUTTON,
} from '../ui-classes';
import { RightDrawer } from '../right-drawer';
import { RawProviderActivityDrawerContent } from './raw-provider-activity-drawer';
import { LocaleSelector } from '../locale-selector';
import { useT } from '../i18n';
import { setUiEffectsEnabled } from '../ui-effects';
import { useUiEffectsEnabled } from '../use-ui-effects';

interface InitStatusResponse {
  state: 'pending' | 'running' | 'succeeded' | 'failed';
  runId?: string;
  scriptDigest?: string;
  noSetupRequired?: boolean;
  output?: string;
  error?: string;
  finishedAt?: string;
  systemPrompt?: string;
}

interface FibeSyncSettings {
  messages: boolean;
  activity: boolean;
  rawProviders: boolean;
  rawProviderCapture: boolean;
}

type SettingsTab = 'general' | 'sync' | 'advanced';

export interface ChatSettingsModalProps {
  open: boolean;
  onClose: () => void;
  state: ChatState;
  isStandalone?: boolean;
  onStartAuth: () => void;
  onReauthenticate: () => void;
  onLogout: () => void;
}

function SettingsSwitch({
  checked,
  onChange,
  label,
  disabled = false,
}: {
  checked: boolean;
  onChange: (checked: boolean) => void;
  label: string;
  disabled?: boolean;
}) {
  return (
    <button
      type="button"
      role="switch"
      aria-checked={checked}
      aria-label={label}
      disabled={disabled}
      onClick={() => onChange(!checked)}
      className={`inline-flex h-6 w-11 shrink-0 items-center rounded-full border p-0.5 transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary/40 disabled:cursor-not-allowed disabled:opacity-50 ${
        checked
          ? 'border-primary/60 bg-primary shadow-[inset_0_0_0_1px_rgba(255,255,255,0.08)]'
          : 'border-muted-foreground/50 bg-background/80'
      } ${checked ? 'justify-end' : 'justify-start'}`}
    >
      <span
        className={`pointer-events-none block size-5 rounded-full border shadow-sm transition-colors ${
          checked
            ? 'border-white/70 bg-white'
            : 'border-muted-foreground/50 bg-muted-foreground'
        }`}
      />
    </button>
  );
}

function FibeSyncRow({
  label,
  icon,
  checked,
  disabled,
  onChange,
}: {
  label: string;
  icon: ReactNode;
  checked: boolean;
  disabled: boolean;
  onChange: (checked: boolean) => void;
}) {
  return (
    <div className="flex min-h-10 min-w-0 items-center justify-between gap-3 px-3 py-2.5">
      <div className="flex min-w-0 flex-1 items-center gap-2.5 overflow-hidden">
        <span className="flex size-7 shrink-0 items-center justify-center rounded-md bg-primary/10 text-primary">
          {icon}
        </span>
        <span
          className="settings-inline-scroll min-w-0 flex-1 overflow-x-auto overflow-y-hidden whitespace-nowrap pb-0.5 pr-1 text-sm font-medium leading-5 text-foreground"
          title={label}
        >
          <span className="inline-block min-w-max">{label}</span>
        </span>
      </div>
      <SettingsSwitch
        checked={checked}
        disabled={disabled}
        label={label}
        onChange={onChange}
      />
    </div>
  );
}

export function ChatSettingsModal({
  open,
  onClose,
  state,
  isStandalone = true,
  onStartAuth,
  onReauthenticate,
  onLogout,
}: ChatSettingsModalProps) {
  const t = useT();
  const [activeTab, setActiveTab] = useState<SettingsTab>('general');
  const [initStatus, setInitStatus] = useState<InitStatusResponse | null>(null);
  const [syncSettings, setSyncSettings] = useState<FibeSyncSettings | null>(
    null,
  );
  const syncQueue = useRef<Partial<FibeSyncSettings>[]>([]);
  const [syncSaving, setSyncSaving] = useState(false);
  const [rawDrawerOpen, setRawDrawerOpen] = useState(false);
  const [privacyError, setPrivacyError] = useState<string | null>(null);
  const uiEffectsEnabled = useUiEffectsEnabled();

  useEffect(() => {
    if (!open) return;
    let cancelled = false;
    apiRequest(API_PATHS.INIT_STATUS)
      .then((r) => (r.ok ? r.json() : null))
      .then((data: InitStatusResponse | null) => {
        if (!cancelled && data) setInitStatus(data);
      })
      .catch(() => {
        if (!cancelled) setInitStatus(null);
      });
    return () => {
      cancelled = true;
    };
  }, [open, isStandalone]);

  useEffect(() => {
    if (!open || syncQueue.current.length) return;
    setSyncSettings(null);
    let cancelled = false;
    apiRequest(API_PATHS.FIBE_SYNC_SETTINGS)
      .then((r) => (r.ok ? r.json() : null))
      .then((data: FibeSyncSettings | null) => {
        if (!cancelled && data) setSyncSettings(data);
      })
      .catch(() => {
        if (!cancelled) setSyncSettings(null);
      });
    return () => {
      cancelled = true;
    };
  }, [open]);

  if (!open) return null;

  const updateSyncSetting = async (key: keyof FibeSyncSettings, value: boolean) => {
    if (!syncSettings) return;
    const queue = syncQueue.current;
    queue.push({ [key]: value });
    setSyncSettings((prev) => prev && { ...prev, [key]: value });
    if (queue.length > 1) return;

    // Each PATCH returns all settings. Apply changes in click order and
    // overlay outstanding clicks on the last confirmed server state.
    setSyncSaving(true);
    let confirmed = syncSettings;
    while (queue.length) {
      try {
        const response = await apiRequest(API_PATHS.FIBE_SYNC_SETTINGS, {
          method: 'PATCH',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify(queue[0]),
        });
        if (response.ok) confirmed = await response.json();
      } catch {
        // Roll back only this change, preserving pending edits.
      }
      queue.shift();
      setSyncSettings(Object.assign({}, confirmed, ...queue));
    }
    setSyncSaving(false);
  };

  const handleAuthClick = () => {
    onClose();
    if (state === CHAT_STATES.UNAUTHENTICATED) {
      onStartAuth();
    } else {
      onReauthenticate();
    }
  };

  const handleLogoutClick = () => {
    onClose();
    onLogout();
  };

  const handleExportData = () => {
    setPrivacyError(null);
    apiRequest(API_PATHS.DATA_PRIVACY_EXPORT)
      .then((r) => {
        if (!r.ok) throw new Error('Export request failed');
        return r.blob();
      })
      .then((blob) => {
        const url = window.URL.createObjectURL(blob);
        const a = document.createElement('a');
        a.href = url;
        a.download = 'fibe_agent_data_export.json';
        document.body.appendChild(a);
        a.click();
        a.remove();
        window.URL.revokeObjectURL(url);
      })
      .catch(() => setPrivacyError(t('settings.exportFailed')));
  };

  const handleDeleteData = () => {
    if (!window.confirm(t('settings.deleteConfirm'))) {
      return;
    }
    setPrivacyError(null);
    apiRequest(API_PATHS.DATA_PRIVACY, { method: 'DELETE' })
      .then((r) => {
        if (!r.ok) throw new Error('Delete request failed');
        window.location.reload();
      })
      .catch(() => setPrivacyError(t('settings.deleteFailed')));
  };

  const tabs: Array<{ id: SettingsTab; label: string }> = [
    { id: 'general', label: t('settings.tabs.general') },
    { id: 'sync', label: t('settings.tabs.syncData') },
    { id: 'advanced', label: t('settings.tabs.advanced') },
  ];

  const showAuthSection =
    isStandalone &&
    (state === CHAT_STATES.UNAUTHENTICATED ||
      state === CHAT_STATES.AUTHENTICATED ||
      state === CHAT_STATES.AWAITING_RESPONSE);

  return (
    <>
      <div className={MODAL_OVERLAY_DARK} aria-hidden onClick={onClose} />
      <div
        className={`fixed top-1/2 left-1/2 z-50 max-h-[85vh] w-[calc(100vw-24px)] max-w-2xl -translate-x-1/2 -translate-y-1/2 ${MODAL_CARD} flex flex-col`}
        onClick={(e) => e.stopPropagation()}
        role="dialog"
        aria-modal="true"
        aria-labelledby="settings-dialog-title"
      >
        <div className="flex items-center justify-between px-5 py-3.5 border-b border-border/40 shrink-0">
          <h2
            id="settings-dialog-title"
            className="text-base font-semibold text-foreground tracking-[-0.01em]"
          >
            {t('settings.title')}
          </h2>
          <button
            type="button"
            onClick={onClose}
            className={SETTINGS_CLOSE_BUTTON}
            aria-label={t('common.close')}
          >
            <X className="size-4" />
          </button>
        </div>

        {/* 3-tab navigation bar */}
        <div
          className="flex shrink-0 items-center gap-1 border-b border-border/40 bg-muted/15 px-4 pt-2"
          role="tablist"
          aria-label={t('settings.title')}
        >
          {tabs.map((tab) => {
            const selected = activeTab === tab.id;
            return (
              <button
                key={tab.id}
                type="button"
                role="tab"
                id={`settings-tab-${tab.id}`}
                aria-selected={selected}
                aria-controls={`settings-panel-${tab.id}`}
                onClick={() => setActiveTab(tab.id)}
                className={`relative px-3 pb-2.5 pt-1.5 text-xs sm:text-sm font-medium transition-colors rounded-t-md ${
                  selected
                    ? 'text-primary'
                    : 'text-muted-foreground hover:text-foreground'
                }`}
              >
                {tab.label}
                {selected && (
                  <span className="absolute inset-x-1 bottom-0 h-0.5 rounded-full bg-primary" />
                )}
              </button>
            );
          })}
        </div>

        {/* Tab content */}
        <div
          id={`settings-panel-${activeTab}`}
          role="tabpanel"
          aria-labelledby={`settings-tab-${activeTab}`}
          className="flex-1 min-h-0 overflow-y-auto px-5 py-4 space-y-5"
        >
          {activeTab === 'general' && (
            <>
              {!shouldHideThemeSwitch() && (
                <div className="space-y-2">
                  <span className="text-xs font-semibold uppercase tracking-wider text-muted-foreground">
                    {t('theme.selector')}
                  </span>
                  <ThemeSelector />
                </div>
              )}

              <LocaleSelector variant="row" />

              <div className="space-y-2 border-t border-border/50 pt-4">
                <span className="text-xs font-semibold uppercase tracking-wider text-muted-foreground">
                  {t('settings.interface')}
                </span>
                <div className="flex min-h-10 items-center justify-between gap-3 rounded-lg border border-border/40 bg-background/35 px-3 py-2.5">
                  <span className="flex min-w-0 flex-col gap-0.5">
                    <span className="truncate text-sm font-medium text-foreground">
                      {t('settings.uiEffects')}
                    </span>
                    <span className="text-xs text-muted-foreground">
                      {t('settings.uiEffectsDescription')}
                    </span>
                  </span>
                  <SettingsSwitch
                    checked={uiEffectsEnabled}
                    label={t('settings.uiEffects')}
                    onChange={setUiEffectsEnabled}
                  />
                </div>
              </div>

              {showAuthSection && (
                <div className="space-y-2.5 border-t border-border/50 pt-4">
                  <span className="text-xs font-semibold uppercase tracking-wider text-muted-foreground">
                    {t('settings.account')}
                  </span>
                  <div className="flex flex-col gap-2">
                    {(state === CHAT_STATES.UNAUTHENTICATED ||
                      state === CHAT_STATES.AUTHENTICATED) && (
                      <button
                        type="button"
                        onClick={handleAuthClick}
                        className={BUTTON_OUTLINE_ACCENT}
                      >
                        <Key className="size-4" />
                        {state === CHAT_STATES.UNAUTHENTICATED
                          ? t('header.startAuth')
                          : t('settings.reauthenticate')}
                      </button>
                    )}
                    {(state === CHAT_STATES.AUTHENTICATED ||
                      state === CHAT_STATES.AWAITING_RESPONSE) && (
                      <button
                        type="button"
                        onClick={handleLogoutClick}
                        className={BUTTON_DESTRUCTIVE_GHOST}
                      >
                        <LogOut className="size-4" />
                        {t('settings.logout')}
                      </button>
                    )}
                  </div>
                </div>
              )}
            </>
          )}

          {activeTab === 'sync' && (
            <>
              <div className="space-y-2.5">
                <div className="flex items-center justify-between gap-3">
                  <span className="text-xs font-semibold uppercase tracking-wider text-muted-foreground">
                    {t('settings.fibeSync')}
                  </span>
                  {syncSaving && (
                    <Loader2
                      className="size-3.5 animate-spin text-muted-foreground"
                      aria-label={t('common.saving')}
                    />
                  )}
                </div>
                <div className="divide-y divide-border/40 rounded-lg border border-border/50 bg-background/35 overflow-hidden">
                  {(
                    [
                      [
                        'messages',
                        t('settings.sync.messages'),
                        <MessageSquareText key="messages" className="size-3.5" />,
                      ],
                      [
                        'activity',
                        t('settings.sync.activity'),
                        <Activity key="activity" className="size-3.5" />,
                      ],
                      [
                        'rawProviders',
                        t('settings.sync.rawProviders'),
                        <DatabaseZap key="rawProviders" className="size-3.5" />,
                      ],
                      [
                        'rawProviderCapture',
                        t('settings.sync.rawProviderCapture'),
                        <ShieldCheck
                          key="rawProviderCapture"
                          className="size-3.5"
                        />,
                      ],
                    ] as const
                  ).map(([key, label, icon]) => (
                    <FibeSyncRow
                      key={key}
                      label={label}
                      icon={icon}
                      checked={syncSettings?.[key] ?? false}
                      disabled={!syncSettings}
                      onChange={(checked) => void updateSyncSetting(key, checked)}
                    />
                  ))}
                </div>
                <button
                  type="button"
                  onClick={() => setRawDrawerOpen(true)}
                  className="flex min-h-10 w-full items-center justify-center gap-2 rounded-lg border border-primary/25 bg-primary/10 px-3 py-2 text-sm font-medium text-primary transition-colors hover:bg-primary/15"
                >
                  <ServerCog className="size-4" />
                  {t('settings.sync.viewRaw')}
                </button>
              </div>

              {isStandalone && (
                <div className="space-y-2.5 border-t border-border/50 pt-4">
                  <span className="text-xs font-semibold uppercase tracking-wider text-muted-foreground">
                    {t('settings.dataPrivacy')}
                  </span>
                  {privacyError && (
                    <p role="alert" className="text-sm text-destructive">
                      {privacyError}
                    </p>
                  )}
                  <div className="flex flex-col gap-2">
                    <button
                      type="button"
                      onClick={handleExportData}
                      className={BUTTON_OUTLINE_ACCENT}
                    >
                      <Download className="size-4" />
                      {t('settings.exportData')}
                    </button>
                    <button
                      type="button"
                      onClick={handleDeleteData}
                      className={BUTTON_DESTRUCTIVE_GHOST}
                    >
                      <Trash2 className="size-4" />
                      {t('settings.deleteData')}
                    </button>
                  </div>
                </div>
              )}
            </>
          )}

          {activeTab === 'advanced' && (
            <div className="space-y-3">
              {initStatus ? (
                <>
                  <div className="rounded-lg border border-border/40 bg-muted/20 px-3.5 py-3">
                    <div className="flex items-center gap-2 text-sm">
                      <span className="font-medium text-foreground">
                        {t('settings.postInit')}
                      </span>
                      {initStatus.state === 'running' && (
                        <Loader2 className="size-3.5 shrink-0 animate-spin text-muted-foreground" />
                      )}
                      <span className="text-muted-foreground">
                        {initStatus.noSetupRequired &&
                          t('settings.notConfigured')}
                        {initStatus.state === 'pending' &&
                          t('settings.pending')}
                        {initStatus.state === 'running' &&
                          t('settings.running')}
                        {initStatus.state === 'succeeded' &&
                          !initStatus.noSetupRequired &&
                          t('settings.done')}
                        {initStatus.state === 'failed' && t('settings.failed')}
                      </span>
                    </div>
                    {initStatus.state === 'failed' && (
                      <button
                        type="button"
                        className="text-sm underline mt-2"
                        onClick={() => {
                          void apiRequest(`${API_PATHS.INIT_STATUS}/retry`, {
                            method: 'POST',
                          })
                            .then((response) => {
                              if (!response.ok)
                                throw new Error('Retry unavailable');
                              return response.json();
                            })
                            .then((data: InitStatusResponse) =>
                              setInitStatus(data),
                            )
                            .catch(() => {
                              setInitStatus((current) =>
                                current
                                  ? {
                                      ...current,
                                      error:
                                        'Failed to retry setup. Please try again.',
                                    }
                                  : current,
                              );
                            });
                        }}
                      >
                        Retry failed setup
                      </button>
                    )}
                    {(initStatus.error ||
                      (initStatus.output && initStatus.output.trim())) && (
                      <pre className="mt-2 max-h-40 overflow-auto break-all rounded-md bg-background p-2.5 text-xs text-muted-foreground">
                        {initStatus.error}
                        {initStatus.error && initStatus.output?.trim()
                          ? '\n\n'
                          : ''}
                        {initStatus.output?.trim()}
                      </pre>
                    )}
                  </div>
                  <div className="rounded-lg border border-border/40 bg-muted/20 px-3.5 py-3">
                    <div className="flex items-center gap-2 text-sm flex-wrap">
                      <span className="font-medium text-foreground">
                        {t('settings.systemPrompt')}
                      </span>
                      {!initStatus.systemPrompt && (
                        <span className="text-muted-foreground">
                          {t('settings.notConfigured')}
                        </span>
                      )}
                    </div>
                    {initStatus.systemPrompt && (
                      <pre className="mt-2 max-h-56 overflow-auto break-words rounded-md bg-background p-2.5 text-xs text-muted-foreground whitespace-pre-wrap">
                        {initStatus.systemPrompt}
                      </pre>
                    )}
                  </div>
                </>
              ) : (
                <p className="text-sm text-muted-foreground">
                  {t('settings.notConfigured')}
                </p>
              )}
            </div>
          )}
        </div>

        <div className="border-t border-border/40 px-5 py-2 text-center shrink-0">
          <p className="text-[11px] text-muted-foreground/70">
            v{__APP_VERSION__}
          </p>
        </div>
      </div>
      <RightDrawer
        open={rawDrawerOpen}
        onClose={() => setRawDrawerOpen(false)}
        title={t('settings.rawProviderActivity')}
        icon={<ServerCog className="size-4" />}
        width="min(92vw, 760px)"
      >
        <RawProviderActivityDrawerContent open={rawDrawerOpen} />
      </RightDrawer>
    </>
  );
}
