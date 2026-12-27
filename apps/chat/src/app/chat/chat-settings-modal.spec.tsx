import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { act, render, screen, fireEvent, waitFor } from '@testing-library/react';
import { ChatSettingsModal } from './chat-settings-modal';
import { CHAT_STATES } from './chat-state';
import { API_PATHS } from '@shared/api-paths';
import { I18nProvider } from '../i18n';
import { linkedReply, unlinkedReply } from './reply-link.fixtures';

vi.mock('../api-url', () => ({
  apiRequest: vi.fn().mockResolvedValue({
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

function openTab(name: RegExp) {
  fireEvent.click(screen.getByRole('tab', { name }));
}

describe('ChatSettingsModal', () => {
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

  it('renders 3 tabs (General, Sync & Data, Advanced) and omits Activity Filter, Simplicate, and per-chat actions', () => {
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
    expect(screen.getByRole('tab', { name: 'General' }).getAttribute('aria-selected')).toBe('true');
    expect(screen.getByRole('tab', { name: 'Sync & Data' })).toBeTruthy();
    expect(screen.getByRole('tab', { name: 'Advanced' })).toBeTruthy();
    expect(screen.getByText('v1.0.0')).toBeTruthy();
    expect(screen.queryByText(/activity filter/i)).toBeNull();
    expect(screen.queryByRole('switch', { name: /simplicate/i })).toBeNull();
    expect(screen.queryByRole('button', { name: /reset conversation/i })).toBeNull();
    expect(screen.queryByText('Model')).toBeNull();
  });

  it('renders UI effects switch in General tab and persists reduced mode', () => {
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
    expect(toggle.className).toContain('inline-flex');
    expect(toggle.className).toContain('justify-end');
    fireEvent.click(toggle);
    expect(localStorage.getItem('chat-ui-effects-enabled')).toBe('false');
    expect(document.documentElement.dataset.uiEffects).toBe('reduced');
  });

  it('renders long Fibe sync labels in a horizontally scrollable track inside Sync & Data tab', () => {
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

    openTab(/sync & data/i);

    const label = screen.getByText('Send raw provider activity to Fibe');
    const scrollTrack = label.parentElement;

    expect(scrollTrack?.className).toContain('settings-inline-scroll');
    expect(scrollTrack?.className).toContain('overflow-x-auto');
    expect(scrollTrack?.className).toContain('whitespace-nowrap');
    expect(scrollTrack?.className).not.toContain('truncate');
  });

  it('applies rapid sync changes in order and rolls back only failed updates', async () => {
    const { apiRequest } = await import('../api-url');
    const saved = { messages: true, activity: true, rawProviders: true, rawProviderCapture: true };
    const changes: unknown[] = [];
    const finish: Array<(r: Response) => void> = [];
    vi.mocked(apiRequest).mockImplementation(async (url, opts) => {
      if (url !== API_PATHS.FIBE_SYNC_SETTINGS) return Response.json({});
      if (opts?.method !== 'PATCH') return Response.json(saved);
      changes.push(JSON.parse(String(opts.body)));
      return new Promise<Response>((resolve) => finish.push(resolve));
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
    openTab(/sync & data/i);
    const [messages, activity] = screen.getAllByRole('switch');
    await waitFor(() => expect(messages.getAttribute('aria-checked')).toBe('true'));
    fireEvent.click(messages);
    fireEvent.click(activity);
    fireEvent.click(messages);
    expect(changes).toEqual([{ messages: false }]);
    expect(messages.getAttribute('aria-checked')).toBe('true');
    expect(activity.getAttribute('aria-checked')).toBe('false');
    await act(async () => { finish[0](Response.json({ ...saved, messages: false })); });
    expect(changes[1]).toEqual({ activity: false });
    expect(messages.getAttribute('aria-checked')).toBe('true');
    await act(async () => { finish[1](Response.json({ ...saved, messages: false, activity: false })); });
    expect(changes[2]).toEqual({ messages: true });
    await act(async () => { finish[2](new Response(null, { status: 503 })); });
    expect(messages.getAttribute('aria-checked')).toBe('false');
    expect(activity.getAttribute('aria-checked')).toBe('false');
  });

  it('downloads the original export with or without requestId from Sync & Data tab', async () => {
    const { apiRequest } = await import('../api-url');
    const url = 'blob:chat-export';
    const createObjectURL = vi.fn().mockReturnValue(url);
    const revokeObjectURL = vi.fn();
    vi.stubGlobal(
      'URL',
      class extends URL {
        static override createObjectURL = createObjectURL;
        static override revokeObjectURL = revokeObjectURL;
      },
    );
    const click = vi
      .spyOn(HTMLAnchorElement.prototype, 'click')
      .mockImplementation(() => undefined);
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
      openTab(/sync & data/i);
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
        const blob = new Blob([JSON.stringify(exportData)], {
          type: 'application/json',
        });
        const response = { ok: true, blob: async () => blob } as Response;
        vi.mocked(apiRequest).mockClear().mockResolvedValueOnce(response);
        createObjectURL.mockClear();
        revokeObjectURL.mockClear();

        fireEvent.click(
          screen.getByRole('button', {
            name: /export Default conversation data/i,
          }),
        );

        await waitFor(() => expect(revokeObjectURL).toHaveBeenCalledWith(url));
        expect(apiRequest).toHaveBeenCalledWith('/api/data-privacy/export');
        expect(createObjectURL.mock.calls[0]?.[0]).toBe(blob);
        const download = click.mock.contexts.at(-1) as
          | HTMLAnchorElement
          | undefined;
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
  ])(
    'surfaces a non-OK %s from the deployed privacy route',
    async (operation, method, url) => {
      const { apiRequest } = await import('../api-url');
      const actual =
        await vi.importActual<typeof import('../api-url')>('../api-url');
      const blob = vi.fn();
      const fetch = vi.fn(async (path: string) =>
        path === url
          ? ({ ok: false, status: 503, blob } as unknown as Response)
          : Response.json({ state: 'succeeded' }),
      );
      vi.stubGlobal('__API_URL__', '/agents/first');
      vi.stubGlobal('fetch', fetch);
      vi.stubGlobal('confirm', vi.fn().mockReturnValue(true));
      await vi
        .mocked(apiRequest)
        .withImplementation(actual.apiRequest, async () => {
          render(
            <ChatSettingsModal
              open={true}
              isStandalone={true}
              onClose={vi.fn()}
              state={CHAT_STATES.AUTHENTICATED}
              onStartAuth={vi.fn()}
              onReauthenticate={vi.fn()}
              onLogout={vi.fn()}
            />,
          );
          openTab(/sync & data/i);
          fireEvent.click(
            screen.getByRole('button', {
              name:
                operation === 'export'
                  ? /export Default conversation data/i
                  : /delete Default conversation data/i,
            }),
          );
          await waitFor(() =>
            expect(screen.getByRole('alert').textContent).toMatch(/Could not/),
          );
          expect(fetch).toHaveBeenCalledWith(
            url,
            expect.objectContaining({
              headers: expect.any(Headers),
              ...(method === 'DELETE' ? { method } : {}),
            }),
          );
          expect(blob).not.toHaveBeenCalled();
        });
    },
  );

  it('calls onClose when Close button or overlay is clicked', () => {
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
    fireEvent.click(screen.getByRole('button', { name: /close/i }));
    fireEvent.click(container.firstChild as Element);
    expect(onClose).toHaveBeenCalledTimes(2);
  });

  it('hides standalone-only controls across tabs when rendered from Rails', () => {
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

    expect(
      screen.queryByRole('button', { name: /re-authenticate/i }),
    ).toBeNull();
    expect(screen.queryByRole('button', { name: /logout/i })).toBeNull();

    openTab(/sync & data/i);
    expect(screen.queryByText(/data privacy/i)).toBeNull();
  });

  it('handles Authenticate, Re-authenticate, and Logout directly from General tab', () => {
    const onClose = vi.fn();
    const onStartAuth = vi.fn();
    const onReauthenticate = vi.fn();
    const onLogout = vi.fn();
    const { rerender } = render(
      <ChatSettingsModal
        open={true}
        onClose={onClose}
        state={CHAT_STATES.UNAUTHENTICATED}
        onStartAuth={onStartAuth}
        onReauthenticate={onReauthenticate}
        onLogout={onLogout}
      />,
    );

    fireEvent.click(screen.getByRole('button', { name: 'Authenticate' }));
    expect(onStartAuth).toHaveBeenCalledTimes(1);

    rerender(
      <ChatSettingsModal
        open={true}
        onClose={onClose}
        state={CHAT_STATES.AUTHENTICATED}
        onStartAuth={onStartAuth}
        onReauthenticate={onReauthenticate}
        onLogout={onLogout}
      />,
    );
    fireEvent.click(screen.getByRole('button', { name: /re-authenticate/i }));
    expect(onReauthenticate).toHaveBeenCalledTimes(1);
    fireEvent.click(screen.getByRole('button', { name: /logout/i }));
    expect(onLogout).toHaveBeenCalledTimes(1);

    rerender(
      <ChatSettingsModal
        open={true}
        onClose={onClose}
        state={CHAT_STATES.ERROR}
        onStartAuth={onStartAuth}
        onReauthenticate={onReauthenticate}
        onLogout={onLogout}
      />,
    );
    expect(
      screen.queryByRole('button', {
        name: /authenticate|re-authenticate|logout/i,
      }),
    ).toBeNull();

    rerender(
      <ChatSettingsModal
        open={true}
        onClose={onClose}
        state={CHAT_STATES.AWAITING_RESPONSE}
        onStartAuth={onStartAuth}
        onReauthenticate={onReauthenticate}
        onLogout={onLogout}
      />,
    );
    expect(screen.getByRole('button', { name: /logout/i })).toBeTruthy();
  });

  it('shows Post-init script and human-readable System prompt in Advanced tab', async () => {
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

    openTab(/advanced/i);

    await waitFor(() => {
      expect(screen.getByText('Post-init script')).toBeTruthy();
    });
    expect(screen.getByText('System prompt')).toBeTruthy();
    expect(screen.queryByText('SYSTEM_PROMPT')).toBeNull();
    expect(screen.getByText('You are helpful')).toBeTruthy();
  });

  it('shows Running… and Failed setup states in Advanced tab', async () => {
    const { apiRequest } = await import('../api-url');
    vi.mocked(apiRequest).mockResolvedValue({
      ok: true,
      json: async () => ({ state: 'running' }),
    } as Response);

    const { unmount } = render(
      <ChatSettingsModal
        open={true}
        onClose={vi.fn()}
        state={CHAT_STATES.AUTHENTICATED}
        onStartAuth={vi.fn()}
        onReauthenticate={vi.fn()}
        onLogout={vi.fn()}
      />,
    );
    openTab(/advanced/i);
    await waitFor(() => {
      expect(screen.getByText('Running…')).toBeTruthy();
    });
    unmount();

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
    openTab(/advanced/i);
    await waitFor(() => {
      expect(screen.getByText('Failed')).toBeTruthy();
    });
  });

  it.each(['http', 'network'])(
    'reports a %s setup retry failure and preserves the setup output in Advanced tab',
    async (failure) => {
      const { apiRequest } = await import('../api-url');
      const retryPath = `${API_PATHS.INIT_STATUS}/retry`;
      vi.mocked(apiRequest).mockImplementation(async (path) => {
        if (path === retryPath) {
          if (failure === 'network')
            throw new Error('Bearer private-fixture-token');
          return { ok: false, status: 409 } as Response;
        }
        return {
          ok: true,
          json: async () => ({
            state: 'failed',
            output: 'visible setup output',
            error: 'Initial setup failed',
          }),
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
      openTab(/advanced/i);
      fireEvent.click(
        await screen.findByRole('button', { name: 'Retry failed setup' }),
      );

      await waitFor(() => {
        expect(
          screen.getByText(/Failed to retry setup\. Please try again\./),
        ).toBeTruthy();
      });
      expect(screen.getByText(/visible setup output/)).toBeTruthy();
      expect(screen.queryByText(/private-fixture-token/)).toBeNull();
      expect(
        vi.mocked(apiRequest).mock.calls.filter(([path]) => path === retryPath),
      ).toEqual([[retryPath, { method: 'POST' }]]);
    },
  );

  it.each([
    {
      locale: 'en',
      syncTab: 'Sync & Data',
      exportLabel: 'Export Default conversation data',
      deleteLabel: 'Delete Default conversation data',
      confirmation:
        'Permanently delete local data for the Default conversation? This action is irreversible.',
    },
    {
      locale: 'uk',
      syncTab: 'Синхронізація та дані',
      exportLabel: 'Експортувати дані розмови «Основна»',
      deleteLabel: 'Видалити дані розмови «Основна»',
      confirmation:
        'Назавжди видалити локальні дані розмови «Основна»? Ця дія незворотна.',
    },
  ])(
    'states the Default privacy scope and respects cancellation in $locale',
    async ({ locale, syncTab, exportLabel, deleteLabel, confirmation }) => {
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

      fireEvent.click(screen.getByRole('tab', { name: syncTab }));

      expect(screen.getByRole('button', { name: exportLabel })).toBeTruthy();
      fireEvent.click(screen.getByRole('button', { name: deleteLabel }));
      expect(confirm).toHaveBeenCalledWith(confirmation);
      expect(apiRequest).not.toHaveBeenCalledWith('/api/data-privacy', {
        method: 'DELETE',
      });
    },
  );

  it('handleDeleteData calls DELETE when user confirms', async () => {
    const { apiRequest } = await import('../api-url');
    vi.stubGlobal('confirm', vi.fn().mockReturnValue(true));

    let deleteCallMade = false;
    vi.mocked(apiRequest).mockImplementation(
      async (_path: string, opts?: RequestInit) => {
        if ((opts as RequestInit | undefined)?.method === 'DELETE') {
          deleteCallMade = true;
          return { ok: true } as Response;
        }
        return {
          ok: true,
          json: async () => ({ state: 'succeeded' }),
        } as Response;
      },
    );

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

    openTab(/sync & data/i);
    fireEvent.click(
      screen.getByRole('button', { name: /delete Default conversation data/i }),
    );
    await waitFor(() => expect(deleteCallMade).toBe(true));
    expect(reloadSpy).toHaveBeenCalled();

    // eslint-disable-next-line @typescript-eslint/no-explicit-any
    window.location = originalLocation as any;
    vi.unstubAllGlobals();
    vi.stubGlobal('__APP_VERSION__', '1.0.0');
  });
});
