import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { render, screen, fireEvent, waitFor } from '@testing-library/react';
import { ChatSettingsModal } from './chat-settings-modal';
import { CHAT_STATES } from './chat-state';
import { API_PATHS } from '@shared/api-paths';
import { I18nProvider } from '../i18n';
import { linkedReply, unlinkedReply } from './reply-link.fixtures';

vi.mock('../api-url', () => ({
  apiRequest: vi
    .fn()
    .mockResolvedValue({
      ok: true,
      json: async () => ({ state: 'succeeded', output: 'ok' }),
    }),
  getToken: vi.fn().mockReturnValue('tok'),
  buildApiUrl: vi.fn().mockReturnValue('/api/init-status'),
}));

vi.mock('../embed-config', () => ({
  getLocaleSource: vi.fn().mockReturnValue('localStorage'),
  shouldHideLocaleSelector: vi.fn().mockReturnValue(false),
  shouldHideThemeSwitch: vi.fn().mockReturnValue(false),
}));

vi.mock('../theme-selector', () => ({
  ThemeSelector: () => <div data-testid="theme-selector">Themes</div>,
}));

vi.mock('../activity-type-filters', () => ({
  ActivityTypeFilters: () => <div data-testid="activity-filters" />,
}));

describe('ChatSettingsModal', () => {
  it('downloads the original export with or without requestId', async () => {
    const { apiRequest } = await import('../api-url');
    const url = 'blob:chat-export';
    const createObjectURL = vi.fn().mockReturnValue(url);
    const revokeObjectURL = vi.fn();
    vi.stubGlobal('URL', class extends URL {
      static override createObjectURL = createObjectURL;
      static override revokeObjectURL = revokeObjectURL;
    });
    const click = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => undefined);
    const consoleError = vi.spyOn(console, 'error');

    try {
      const { container } = render(
        <ChatSettingsModal
          open
          isStandalone
          onClose={vi.fn()}
          state={CHAT_STATES.AUTHENTICATED}
          onStartAuth={vi.fn()}
          onReauthenticate={vi.fn()}
          onLogout={vi.fn()}
        />,
      );
      await screen.findByText('Done');
      const visibleText = container.textContent;

      for (const message of [unlinkedReply, linkedReply]) {
        const exportData = {
          messages: [message],
          activities: [],
          model: message.model,
          effort: 'low',
          exported_at: message.created_at,
          agent_id: 'default',
        };
        const blob = new Blob([JSON.stringify(exportData)], { type: 'application/json' });
        const response = { ok: true, blob: async () => blob } as Response;
        vi.mocked(apiRequest).mockClear().mockResolvedValueOnce(response);
        createObjectURL.mockClear();
        revokeObjectURL.mockClear();

        fireEvent.click(screen.getByRole('button', { name: /export Default conversation data/i }));

        await waitFor(() => expect(revokeObjectURL).toHaveBeenCalledWith(url));
        expect(apiRequest).toHaveBeenCalledWith('/api/data-privacy/export');
        expect(createObjectURL.mock.calls[0]?.[0]).toBe(blob);
        const download = click.mock.contexts.at(-1) as HTMLAnchorElement | undefined;
        expect(download?.href).toBe(url);
        expect(download?.download).toBe('fibe_agent_data_export.json');
        expect(container.textContent).toBe(visibleText);
        expect(screen.queryByRole('alert')).toBeNull();
      }
      expect(click).toHaveBeenCalledTimes(2);
      expect(consoleError).not.toHaveBeenCalled();
    } finally {
      click.mockRestore();
      consoleError.mockRestore();
    }
  });

  it.each([
    ['export', 'GET', '/agents/first/api/data-privacy/export'],
    ['delete', 'DELETE', '/agents/first/api/data-privacy'],
  ])('surfaces a non-OK %s from the deployed privacy route', async (operation, method, url) => {
    const { apiRequest } = await import('../api-url');
    const actual = await vi.importActual<typeof import('../api-url')>('../api-url');
    const blob = vi.fn();
    const fetch = vi.fn(async (path: string) => path === url
      ? { ok: false, status: 503, blob } as unknown as Response
      : Response.json({ state: 'succeeded' }));
    vi.stubGlobal('__API_URL__', '/agents/first');
    vi.stubGlobal('fetch', fetch);
    vi.stubGlobal('confirm', vi.fn().mockReturnValue(true));
    await vi.mocked(apiRequest).withImplementation(actual.apiRequest, async () => {
      render(<ChatSettingsModal open={true} isStandalone={true} onClose={vi.fn()} state={CHAT_STATES.AUTHENTICATED} onStartAuth={vi.fn()} onReauthenticate={vi.fn()} onLogout={vi.fn()} />);
      fireEvent.click(screen.getByRole('button', { name: operation === 'export' ? /export Default conversation data/i : /delete Default conversation data/i }));
      await waitFor(() => expect(screen.getByRole('alert').textContent).toMatch(/Could not/));
      expect(fetch).toHaveBeenCalledWith(
        url,
        expect.objectContaining({ headers: expect.any(Headers), ...(method === 'DELETE' ? { method } : {}) }),
      );
      expect(blob).not.toHaveBeenCalled();
    });
  });
  beforeEach(async () => {
    vi.stubGlobal('__APP_VERSION__', '1.0.0');
    const { apiRequest } = await import('../api-url');
    vi.mocked(apiRequest).mockResolvedValue({
      ok: true,
      json: async () => ({ state: 'succeeded', output: 'ok' }),
    } as Response);
    localStorage.clear();
    document.documentElement.removeAttribute('data-ui-effects');
  });

  afterEach(() => {
    vi.clearAllMocks();
    vi.unstubAllGlobals();
    localStorage.clear();
    document.documentElement.removeAttribute('data-ui-effects');
  });

  it('renders nothing when open is false', () => {
    const { container } = render(
      <ChatSettingsModal
        open={false}
        onClose={vi.fn()}
        state={CHAT_STATES.AUTHENTICATED}
        onStartAuth={vi.fn()}
        onReauthenticate={vi.fn()}
        onLogout={vi.fn()}
      />,
    );
    expect(container.firstChild).toBeNull();
  });

  it('renders Settings dialog when open is true', () => {
    render(
      <ChatSettingsModal
        open={true}
        onClose={vi.fn()}
        state={CHAT_STATES.AUTHENTICATED}
        onStartAuth={vi.fn()}
        onReauthenticate={vi.fn()}
        onLogout={vi.fn()}
      />,
    );
    expect(screen.getByText('Settings')).toBeTruthy();
  });

  it('shows version number', () => {
    render(
      <ChatSettingsModal
        open={true}
        onClose={vi.fn()}
        state={CHAT_STATES.AUTHENTICATED}
        onStartAuth={vi.fn()}
        onReauthenticate={vi.fn()}
        onLogout={vi.fn()}
      />,
    );
    expect(screen.getByText('v1.0.0')).toBeTruthy();
  });

  it('renders Simplicate switch and calls onSimplicateModeChange', () => {
    const onSimplicateModeChange = vi.fn();
    render(
      <ChatSettingsModal
        open={true}
        onClose={vi.fn()}
        state={CHAT_STATES.AUTHENTICATED}
        onStartAuth={vi.fn()}
        onReauthenticate={vi.fn()}
        onLogout={vi.fn()}
        simplicateMode={false}
        onSimplicateModeChange={onSimplicateModeChange}
      />,
    );

    const toggle = screen.getByRole('switch', { name: /simplicate/i });
    expect(toggle.getAttribute('aria-checked')).toBe('false');
    fireEvent.click(toggle);
    expect(onSimplicateModeChange).toHaveBeenCalledWith(true);
  });

  it('hides Simplicate switch in settings when compact mode already exposes it in the actions menu', () => {
    render(
      <ChatSettingsModal
        open={true}
        onClose={vi.fn()}
        state={CHAT_STATES.AUTHENTICATED}
        onStartAuth={vi.fn()}
        onReauthenticate={vi.fn()}
        onLogout={vi.fn()}
        simplicateMode
        onSimplicateModeChange={vi.fn()}
      />,
    );

    expect(screen.queryByRole('switch', { name: /simplicate/i })).toBeNull();
  });

  it('renders UI effects switch and persists reduced mode', () => {
    render(
      <ChatSettingsModal
        open={true}
        onClose={vi.fn()}
        state={CHAT_STATES.AUTHENTICATED}
        onStartAuth={vi.fn()}
        onReauthenticate={vi.fn()}
        onLogout={vi.fn()}
      />,
    );

    const toggle = screen.getByRole('switch', {
      name: /animations and visual effects/i,
    });
    expect(toggle.getAttribute('aria-checked')).toBe('true');
    fireEvent.click(toggle);
    expect(localStorage.getItem('chat-ui-effects-enabled')).toBe('false');
    expect(document.documentElement.dataset.uiEffects).toBe('reduced');
  });

  it('positions settings switch knobs through the track layout', () => {
    render(
      <ChatSettingsModal
        open={true}
        onClose={vi.fn()}
        state={CHAT_STATES.AUTHENTICATED}
        onStartAuth={vi.fn()}
        onReauthenticate={vi.fn()}
        onLogout={vi.fn()}
        simplicateMode={false}
        onSimplicateModeChange={vi.fn()}
      />,
    );

    const enabledSwitch = screen.getByRole('switch', {
      name: /animations and visual effects/i,
    }) as HTMLElement;
    const disabledSwitch = screen.getByRole('switch', {
      name: /simplicate/i,
    }) as HTMLElement;
    const enabledSwitchKnob = enabledSwitch.firstElementChild as HTMLElement;
    const disabledSwitchKnob = disabledSwitch.firstElementChild as HTMLElement;

    expect(enabledSwitch.className).toContain('inline-flex');
    expect(enabledSwitch.className).toContain('justify-end');
    expect(disabledSwitch.className).toContain('justify-start');
    expect(enabledSwitchKnob.className).toContain('block');
    expect(enabledSwitchKnob.className).not.toContain('absolute');
    expect(disabledSwitchKnob.className).not.toContain('absolute');
    expect(enabledSwitchKnob.getAttribute('style')).toBeNull();
    expect(disabledSwitchKnob.getAttribute('style')).toBeNull();
  });

  it('does not render model or effort controls in settings', () => {
    render(
      <ChatSettingsModal
        open={true}
        onClose={vi.fn()}
        state={CHAT_STATES.AUTHENTICATED}
        onStartAuth={vi.fn()}
        onReauthenticate={vi.fn()}
        onLogout={vi.fn()}
      />,
    );

    expect(screen.queryByText('Model')).toBeNull();
    expect(screen.queryByText('Claude Effort')).toBeNull();
  });

  it('renders long Fibe sync labels in a horizontally scrollable track', () => {
    render(
      <ChatSettingsModal
        open={true}
        onClose={vi.fn()}
        state={CHAT_STATES.AUTHENTICATED}
        onStartAuth={vi.fn()}
        onReauthenticate={vi.fn()}
        onLogout={vi.fn()}
      />,
    );

    const label = screen.getByText('Send raw provider activity to Fibe');
    const scrollTrack = label.parentElement;

    expect(scrollTrack?.className).toContain('settings-inline-scroll');
    expect(scrollTrack?.className).toContain('overflow-x-auto');
    expect(scrollTrack?.className).toContain('whitespace-nowrap');
    expect(scrollTrack?.className).not.toContain('truncate');
  });

  it('runs reset only after confirmation click', () => {
    const onResetConversation = vi.fn();
    render(
      <ChatSettingsModal
        open={true}
        onClose={vi.fn()}
        state={CHAT_STATES.AUTHENTICATED}
        onStartAuth={vi.fn()}
        onReauthenticate={vi.fn()}
        onLogout={vi.fn()}
        onResetConversation={onResetConversation}
      />,
    );

    fireEvent.click(
      screen.getByRole('button', { name: /reset conversation/i }),
    );
    expect(onResetConversation).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole('button', { name: /confirm reset/i }));
    expect(onResetConversation).toHaveBeenCalledTimes(1);
  });

  it('calls onClose when Close button clicked', () => {
    const onClose = vi.fn();
    render(
      <ChatSettingsModal
        open={true}
        onClose={onClose}
        state={CHAT_STATES.AUTHENTICATED}
        onStartAuth={vi.fn()}
        onReauthenticate={vi.fn()}
        onLogout={vi.fn()}
      />,
    );
    fireEvent.click(screen.getByRole('button', { name: /close/i }));
    expect(onClose).toHaveBeenCalled();
  });

  it('calls onClose when overlay is clicked', () => {
    const onClose = vi.fn();
    const { container } = render(
      <ChatSettingsModal
        open={true}
        onClose={onClose}
        state={CHAT_STATES.AUTHENTICATED}
        onStartAuth={vi.fn()}
        onReauthenticate={vi.fn()}
        onLogout={vi.fn()}
      />,
    );
    fireEvent.click(container.firstChild as Element);
    expect(onClose).toHaveBeenCalled();
  });

  it('shows "Re-authenticate" button when state is AUTHENTICATED', () => {
    render(
      <ChatSettingsModal
        open={true}
        onClose={vi.fn()}
        state={CHAT_STATES.AUTHENTICATED}
        onStartAuth={vi.fn()}
        onReauthenticate={vi.fn()}
        onLogout={vi.fn()}
      />,
    );
    expect(
      screen.getByRole('button', { name: /re-authenticate/i }),
    ).toBeTruthy();
  });

  it('hides standalone-only controls when rendered from Rails', () => {
    render(
      <ChatSettingsModal
        open={true}
        onClose={vi.fn()}
        state={CHAT_STATES.AUTHENTICATED}
        isStandalone={false}
        onStartAuth={vi.fn()}
        onReauthenticate={vi.fn()}
        onLogout={vi.fn()}
      />,
    );

    expect(screen.queryByText(/data privacy/i)).toBeNull();
    expect(
      screen.queryByRole('button', { name: /re-authenticate/i }),
    ).toBeNull();
    expect(screen.queryByRole('button', { name: /logout/i })).toBeNull();
    expect(screen.queryByText(/post-init script/i)).toBeNull();
    expect(screen.queryByText(/system_prompt/i)).toBeNull();
  });

  it('shows Authenticate when state is UNAUTHENTICATED', () => {
    render(
      <ChatSettingsModal
        open={true}
        onClose={vi.fn()}
        state={CHAT_STATES.UNAUTHENTICATED}
        onStartAuth={vi.fn()}
        onReauthenticate={vi.fn()}
        onLogout={vi.fn()}
      />,
    );
    expect(screen.getByRole('button', { name: 'Authenticate' })).toBeTruthy();
  });

  it('calls onStartAuth and onClose when Authenticate is clicked', () => {
    const onClose = vi.fn();
    const onStartAuth = vi.fn();
    render(
      <ChatSettingsModal
        open={true}
        onClose={onClose}
        state={CHAT_STATES.UNAUTHENTICATED}
        onStartAuth={onStartAuth}
        onReauthenticate={vi.fn()}
        onLogout={vi.fn()}
      />,
    );
    fireEvent.click(screen.getByRole('button', { name: 'Authenticate' }));
    expect(onClose).toHaveBeenCalled();
    expect(onStartAuth).toHaveBeenCalled();
  });

  it('calls onReauthenticate and onClose when Re-authenticate clicked', () => {
    const onClose = vi.fn();
    const onReauthenticate = vi.fn();
    render(
      <ChatSettingsModal
        open={true}
        onClose={onClose}
        state={CHAT_STATES.AUTHENTICATED}
        onStartAuth={vi.fn()}
        onReauthenticate={onReauthenticate}
        onLogout={vi.fn()}
      />,
    );
    fireEvent.click(screen.getByRole('button', { name: /re-authenticate/i }));
    expect(onClose).toHaveBeenCalled();
    expect(onReauthenticate).toHaveBeenCalled();
  });

  it('shows Logout button when state is AUTHENTICATED', () => {
    render(
      <ChatSettingsModal
        open={true}
        onClose={vi.fn()}
        state={CHAT_STATES.AUTHENTICATED}
        onStartAuth={vi.fn()}
        onReauthenticate={vi.fn()}
        onLogout={vi.fn()}
      />,
    );
    expect(screen.getByRole('button', { name: /logout/i })).toBeTruthy();
  });

  it('calls onLogout and onClose when Logout clicked', () => {
    const onClose = vi.fn();
    const onLogout = vi.fn();
    render(
      <ChatSettingsModal
        open={true}
        onClose={onClose}
        state={CHAT_STATES.AUTHENTICATED}
        onStartAuth={vi.fn()}
        onReauthenticate={vi.fn()}
        onLogout={onLogout}
      />,
    );
    fireEvent.click(screen.getByRole('button', { name: /logout/i }));
    expect(onClose).toHaveBeenCalled();
    expect(onLogout).toHaveBeenCalled();
  });

  it('shows init status when API returns data', async () => {
    const { apiRequest } = await import('../api-url');
    vi.mocked(apiRequest).mockResolvedValue({
      ok: true,
      json: async () => ({
        state: 'succeeded',
        output: 'Script ran successfully',
        systemPrompt: 'You are helpful',
      }),
    } as Response);

    render(
      <ChatSettingsModal
        open={true}
        onClose={vi.fn()}
        state={CHAT_STATES.AUTHENTICATED}
        onStartAuth={vi.fn()}
        onReauthenticate={vi.fn()}
        onLogout={vi.fn()}
      />,
    );

    await waitFor(() => {
      expect(screen.getByText('Post-init script')).toBeTruthy();
    });
  });

  it('shows "Running…" status when state is running', async () => {
    const { apiRequest } = await import('../api-url');
    vi.mocked(apiRequest).mockResolvedValue({
      ok: true,
      json: async () => ({ state: 'running' }),
    } as Response);

    render(
      <ChatSettingsModal
        open={true}
        onClose={vi.fn()}
        state={CHAT_STATES.AUTHENTICATED}
        onStartAuth={vi.fn()}
        onReauthenticate={vi.fn()}
        onLogout={vi.fn()}
      />,
    );

    await waitFor(() => {
      expect(screen.getByText('Running…')).toBeTruthy();
    });
  });

  it('shows failed status when state is failed', async () => {
    const { apiRequest } = await import('../api-url');
    vi.mocked(apiRequest).mockResolvedValue({
      ok: true,
      json: async () => ({ state: 'failed', error: 'Oops' }),
    } as Response);

    render(
      <ChatSettingsModal
        open={true}
        onClose={vi.fn()}
        state={CHAT_STATES.AUTHENTICATED}
        onStartAuth={vi.fn()}
        onReauthenticate={vi.fn()}
        onLogout={vi.fn()}
      />,
    );

    await waitFor(() => {
      expect(screen.getByText('Failed')).toBeTruthy();
    });
  });

  it.each(['http', 'network'])('reports a %s setup retry failure and preserves the setup output', async (failure) => {
    const { apiRequest } = await import('../api-url');
    const retryPath = `${API_PATHS.INIT_STATUS}/retry`;
    vi.mocked(apiRequest).mockImplementation(async (path) => {
      if (path === retryPath) {
        if (failure === 'network') throw new Error('Bearer private-fixture-token');
        return { ok: false, status: 409 } as Response;
      }
      return {
        ok: true,
        json: async () => ({ state: 'failed', output: 'visible setup output', error: 'Initial setup failed' }),
      } as Response;
    });

    render(
      <ChatSettingsModal
        open={true}
        onClose={vi.fn()}
        state={CHAT_STATES.AUTHENTICATED}
        onStartAuth={vi.fn()}
        onReauthenticate={vi.fn()}
        onLogout={vi.fn()}
      />,
    );
    fireEvent.click(await screen.findByRole('button', { name: 'Retry failed setup' }));

    await waitFor(() => {
      expect(screen.getByText(/Failed to retry setup\. Please try again\./)).toBeTruthy();
    });
    expect(screen.getByText(/visible setup output/)).toBeTruthy();
    expect(screen.queryByText(/private-fixture-token/)).toBeNull();
    expect(vi.mocked(apiRequest).mock.calls.filter(([path]) => path === retryPath)).toEqual([
      [retryPath, { method: 'POST' }],
    ]);
  });

  it('does not render auth buttons when state is ERROR', () => {
    render(
      <ChatSettingsModal
        open={true}
        onClose={vi.fn()}
        state={CHAT_STATES.ERROR}
        onStartAuth={vi.fn()}
        onReauthenticate={vi.fn()}
        onLogout={vi.fn()}
      />,
    );
    expect(
      screen.queryByRole('button', {
        name: /start auth|re-authenticate|logout/i,
      }),
    ).toBeNull();
  });

  it('shows Logout button when state is AWAITING_RESPONSE', () => {
    render(
      <ChatSettingsModal
        open={true}
        onClose={vi.fn()}
        state={CHAT_STATES.AWAITING_RESPONSE}
        onStartAuth={vi.fn()}
        onReauthenticate={vi.fn()}
        onLogout={vi.fn()}
      />,
    );
    expect(screen.getByRole('button', { name: /logout/i })).toBeTruthy();
  });

  it('handleExportData calls apiRequest for export and creates object URL', async () => {
    const { apiRequest } = await import('../api-url');
    const fakeBlob = new Blob(['{}'], { type: 'application/json' });
    vi.mocked(apiRequest).mockResolvedValue({
      ok: true,
      blob: async () => fakeBlob,
      json: async () => ({ state: 'succeeded' }),
    } as unknown as Response);

    const createObjectURL = vi.fn().mockReturnValue('blob:fake');
    const revokeObjectURL = vi.fn();
    Object.defineProperty(globalThis, 'URL', {
      writable: true,
      value: { createObjectURL, revokeObjectURL },
    });

    // Sub document.createElement to avoid real navigation
    const clickSpy = vi.fn();
    const originalCreateElement = document.createElement.bind(document);
    vi.spyOn(document, 'createElement').mockImplementation((tagName) => {
      if (tagName === 'a') {
        const a = originalCreateElement('a');
        a.click = clickSpy;
        return a;
      }
      return originalCreateElement(tagName);
    });

    render(
      <ChatSettingsModal
        open={true}
        onClose={vi.fn()}
        state={CHAT_STATES.AUTHENTICATED}
        onStartAuth={vi.fn()}
        onReauthenticate={vi.fn()}
        onLogout={vi.fn()}
      />,
    );

    fireEvent.click(screen.getByRole('button', { name: /export Default conversation data/i }));
    await waitFor(() => expect(createObjectURL).toHaveBeenCalledWith(fakeBlob));
    expect(clickSpy).toHaveBeenCalled();
    expect(revokeObjectURL).toHaveBeenCalled();

    vi.restoreAllMocks();
    Object.defineProperty(globalThis, 'URL', {
      writable: true,
      value: window.URL ?? URL,
    });
  });

  it.each([
    {
      locale: 'en',
      exportLabel: 'Export Default conversation data',
      deleteLabel: 'Delete Default conversation data',
      confirmation: 'Permanently delete local data for the Default conversation? This action is irreversible.',
    },
    {
      locale: 'uk',
      exportLabel: 'Експортувати дані розмови Default',
      deleteLabel: 'Видалити дані розмови Default',
      confirmation: 'Назавжди видалити локальні дані розмови Default? Ця дія незворотна.',
    },
  ])('states the Default privacy scope and respects cancellation in $locale', async ({ locale, exportLabel, deleteLabel, confirmation }) => {
    const { apiRequest } = await import('../api-url');
    const confirm = vi.fn().mockReturnValue(false);
    vi.stubGlobal('confirm', confirm);
    localStorage.setItem('chat-locale', locale);

    render(
      <I18nProvider>
        <ChatSettingsModal
          open
          isStandalone
          onClose={vi.fn()}
          state={CHAT_STATES.AUTHENTICATED}
          onStartAuth={vi.fn()}
          onReauthenticate={vi.fn()}
          onLogout={vi.fn()}
        />
      </I18nProvider>,
    );

    expect(screen.getByRole('button', { name: exportLabel })).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: deleteLabel }));
    expect(confirm).toHaveBeenCalledWith(confirmation);
    expect(apiRequest).not.toHaveBeenCalledWith('/api/data-privacy', { method: 'DELETE' });
  });

  it('handleDeleteData calls DELETE when user confirms', async () => {
    const { apiRequest } = await import('../api-url');
    vi.stubGlobal('confirm', vi.fn().mockReturnValue(true));

    let deleteCallMade = false;
    vi.mocked(apiRequest).mockImplementation(
      async (path: string, opts?: RequestInit) => {
        if ((opts as RequestInit | undefined)?.method === 'DELETE') {
          deleteCallMade = true;
          return { ok: true } as Response;
        }
        return { ok: true, json: async () => ({ state: 'succeeded' }) } as Response;
      },
    );

    // Suppress jsdom "not implemented navigation" error for location.reload
    const reloadSpy = vi.fn();
    const originalLocation = window.location;
    // @ts-expect-error jsdom bypass
    delete window.location;
    // eslint-disable-next-line @typescript-eslint/no-explicit-any
    window.location = { ...originalLocation, reload: reloadSpy } as any;

    render(
      <ChatSettingsModal
        open={true}
        onClose={vi.fn()}
        state={CHAT_STATES.AUTHENTICATED}
        onStartAuth={vi.fn()}
        onReauthenticate={vi.fn()}
        onLogout={vi.fn()}
      />,
    );

    fireEvent.click(screen.getByRole('button', { name: /delete Default conversation data/i }));
    await waitFor(() => expect(deleteCallMade).toBe(true));
    expect(reloadSpy).toHaveBeenCalled();

    // Restore
    // eslint-disable-next-line @typescript-eslint/no-explicit-any
    window.location = originalLocation as any;
    vi.unstubAllGlobals();
    vi.stubGlobal('__APP_VERSION__', '1.0.0');
  });
});
