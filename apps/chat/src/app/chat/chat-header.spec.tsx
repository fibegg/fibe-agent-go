import type { ProviderUsageSnapshot } from '@shared/types';
import { describe, it, expect, vi, afterEach } from 'vitest';
import { render, screen, fireEvent } from '@testing-library/react';
import { MemoryRouter } from 'react-router-dom';
import { ChatHeader } from './chat-header';
import { CHAT_STATES } from './chat-state';

vi.mock('./model-selector', () => ({
  ModelSelector: ({
    currentModel,
    visible,
  }: {
    currentModel: string;
    visible: boolean;
  }) =>
    visible ? <div data-testid="model-selector">{currentModel}</div> : null,
}));

const DEFAULT_PROPS = {
  isMobile: false,
  state: CHAT_STATES.AUTHENTICATED,
  errorMessage: null,
  sessionTimeMs: 0,
  mobileSessionStats: { totalActions: 0, completed: 0, processing: 0 },
  sessionTokenUsage: null,
  mobileBrainClasses: { brain: 'text-primary', accent: 'text-primary' },
  statusClass: 'text-green-500',
  searchQuery: '',
  filteredMessagesCount: 0,
  onSearchChange: vi.fn(),
  onReconnect: vi.fn(),
  onStartAuth: vi.fn(),
  onOpenMenu: vi.fn(),
  onOpenActivity: vi.fn(),
  simplicateMode: false,
};

describe('ChatHeader', () => {
  it.each([false, true])('shows provider quota and refresh in the header with compact mode %s', (simplicateMode) => {
    const providerUsage: ProviderUsageSnapshot = {
      schema_version: 1, kind: 'subscription', provider: 'claude-code', subprovider: null,
      auth_mode: 'oauth', plan_label: 'Claude Max', status: 'warning', primary_window_id: 'seven_day',
      windows: [{ id: 'seven_day', label: '7d', window_seconds: 604800, used_percent: 85,
        remaining_percent: 15, resets_at: null, status: 'allowed_warning' }],
      overage_status: null, using_overage: false, balance: null, session_usage: null,
      quota_error: null, source: 'passive_turn', observed_at: '2026-12-09T15:10:12.000Z', refreshable: true,
    };
    const refresh = vi.fn();
    render(<ChatHeader {...DEFAULT_PROPS} simplicateMode={simplicateMode} providerUsage={providerUsage}
      onRefreshProviderUsage={refresh} />);
    const trigger = screen.getByLabelText('Provider usage · 7d 15%');
    const details = trigger.closest('details');
    expect(details).not.toBeNull();
    if (details) details.open = true;
    expect(screen.getByText('Claude Max')).toBeTruthy();
    expect(screen.getByText('15% left')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Refresh provider usage' }));
    expect(refresh).toHaveBeenCalledOnce();
  });

  it.each([
    ['deepseek', 'CNY', 4.2, false, 'CN¥4.20', 'Limit reached'],
    ['openrouter', 'USD', 0, false, '$0.00', 'Limit reached'],
    ['openrouter', 'USD', null, true, 'Unlimited', 'Available'],
  ] as const)(
    'shows the %s wallet with currency %s and remaining %s',
    (subprovider, currency, remaining, unlimited, label, statusLabel) => {
      const providerUsage: ProviderUsageSnapshot = {
        schema_version: 1,
        kind: 'prepaid_balance',
        provider: 'opencode',
        subprovider,
        auth_mode: 'api_key',
        plan_label: null,
        status: unlimited ? 'healthy' : 'exhausted',
        primary_window_id: null,
        windows: [],
        overage_status: null,
        using_overage: false,
        balance: {
          currency, remaining, limit: null, used: null, granted: null,
          topped_up: null, unlimited, is_free_tier: false, resets_at: null,
        },
        session_usage: null,
        quota_error: null,
        source: 'manual_refresh',
        observed_at: '2026-12-09T15:10:12.000Z',
        refreshable: true,
      };
      render(<ChatHeader {...DEFAULT_PROPS} providerUsage={providerUsage} />);
      const trigger = screen.getByLabelText(`Provider usage · ${label}`);
      const details = trigger.closest('details');
      expect(details).not.toBeNull();
      if (details) details.open = true;
      expect(screen.getByText(`Balance: ${label}`)).toBeTruthy();
      expect(screen.getByText(statusLabel)).toBeTruthy();
    },
  );

  it('shows agent provider label as heading when agentName is not provided', () => {
    render(<ChatHeader {...DEFAULT_PROPS} agentProviderLabel="Claude" />);
    expect(screen.getByText('Claude')).toBeTruthy();
  });

  it('shows current model as muted secondary text beside provider label', () => {
    render(
      <ChatHeader
        {...DEFAULT_PROPS}
        agentProviderLabel="Claude"
        currentModel="haiku"
      />,
    );
    expect(screen.getByText('Claude')).toBeTruthy();
    expect(screen.getByText('haiku')).toBeTruthy();
    expect(screen.getByTitle('Model: haiku')).toBeTruthy();
  });

  it('shows agentName as heading when provided', () => {
    render(
      <ChatHeader
        {...DEFAULT_PROPS}
        agentName="My Agent"
        agentProviderLabel="Claude"
      />,
    );
    expect(screen.getByText('My Agent')).toBeTruthy();
    expect(screen.queryByText('Claude')).toBeNull();
  });

  it('falls back to "Agent" when no provider label is available', () => {
    render(<ChatHeader {...DEFAULT_PROPS} />);
    expect(screen.getByText('Agent')).toBeTruthy();
  });

  it('heading has title attribute for truncation tooltip', () => {
    render(<ChatHeader {...DEFAULT_PROPS} agentProviderLabel="Claude" />);
    expect(screen.getByTitle('Claude')).toBeTruthy();
  });

  it('shows session time when sessionTimeMs > 0', () => {
    render(<ChatHeader {...DEFAULT_PROPS} sessionTimeMs={65000} />);
    const timer = screen.getByTitle('Session time');
    expect(timer).toBeTruthy();
    expect(timer.parentElement?.textContent).toContain('Ready');
  });

  it('shows state label for AUTHENTICATED', () => {
    render(<ChatHeader {...DEFAULT_PROPS} state={CHAT_STATES.AUTHENTICATED} />);
    expect(screen.getByText('Ready')).toBeTruthy();
  });

  it('shows Reconnect button when state is AGENT_OFFLINE', () => {
    render(
      <ChatHeader
        {...DEFAULT_PROPS}
        state={CHAT_STATES.AGENT_OFFLINE}
        simplicateMode
      />,
    );
    const reconnect = screen.getByRole('button', { name: /reconnect/i });
    const moreActions = screen.getByRole('button', { name: /more actions/i });
    expect(reconnect).toBeTruthy();
    expect(reconnect.parentElement?.contains(moreActions)).toBe(true);
  });

  it('calls onReconnect when Reconnect button clicked', () => {
    const onReconnect = vi.fn();
    render(
      <ChatHeader
        {...DEFAULT_PROPS}
        state={CHAT_STATES.AGENT_OFFLINE}
        onReconnect={onReconnect}
      />,
    );
    fireEvent.click(screen.getByRole('button', { name: /reconnect/i }));
    expect(onReconnect).toHaveBeenCalled();
  });

  it('shows Reconnect button when state is ERROR', () => {
    render(<ChatHeader {...DEFAULT_PROPS} state={CHAT_STATES.ERROR} />);
    expect(screen.getByRole('button', { name: /reconnect/i })).toBeTruthy();
  });

  it('shows Authenticate when state is UNAUTHENTICATED', () => {
    render(
      <ChatHeader
        {...DEFAULT_PROPS}
        state={CHAT_STATES.UNAUTHENTICATED}
        simplicateMode
      />,
    );
    fireEvent.click(screen.getByRole('button', { name: /more actions/i }));
    expect(screen.getByRole('menuitem', { name: 'Authenticate' })).toBeTruthy();
  });

  it('calls onStartAuth when Authenticate is clicked', () => {
    const onStartAuth = vi.fn();
    render(
      <ChatHeader
        {...DEFAULT_PROPS}
        state={CHAT_STATES.UNAUTHENTICATED}
        onStartAuth={onStartAuth}
        simplicateMode
      />,
    );
    fireEvent.click(screen.getByRole('button', { name: /more actions/i }));
    fireEvent.click(screen.getByRole('menuitem', { name: 'Authenticate' }));
    expect(onStartAuth).toHaveBeenCalled();
  });

  it('renders search input', () => {
    render(<ChatHeader {...DEFAULT_PROPS} />);
    expect(screen.getByPlaceholderText(/search in conversation/i)).toBeTruthy();
  });

  it('calls onSearchChange when typing in search', () => {
    const onSearchChange = vi.fn();
    render(<ChatHeader {...DEFAULT_PROPS} onSearchChange={onSearchChange} />);
    fireEvent.change(screen.getByPlaceholderText(/search in conversation/i), {
      target: { value: 'hello' },
    });
    expect(onSearchChange).toHaveBeenCalledWith('hello');
  });

  it('shows result count when searchQuery is set', () => {
    render(
      <ChatHeader
        {...DEFAULT_PROPS}
        searchQuery="hello"
        filteredMessagesCount={3}
      />,
    );
    expect(screen.getByText(/found 3 messages/i)).toBeTruthy();
  });

  it('shows singular "message" for 1 result', () => {
    render(
      <ChatHeader
        {...DEFAULT_PROPS}
        searchQuery="test"
        filteredMessagesCount={1}
      />,
    );
    expect(screen.getByText(/found 1 message/i)).toBeTruthy();
  });

  it('shows clear search button when searchQuery is set', () => {
    render(<ChatHeader {...DEFAULT_PROPS} searchQuery="hello" />);
    expect(screen.getByRole('button', { name: /clear search/i })).toBeTruthy();
  });

  it('calls onSearchChange with empty string when clear button clicked', () => {
    const onSearchChange = vi.fn();
    render(
      <ChatHeader
        {...DEFAULT_PROPS}
        searchQuery="hello"
        onSearchChange={onSearchChange}
      />,
    );
    fireEvent.click(screen.getByRole('button', { name: /clear search/i }));
    expect(onSearchChange).toHaveBeenCalledWith('');
  });

  it('shows Mobile menu button when isMobile is true', () => {
    render(<ChatHeader {...DEFAULT_PROPS} isMobile={true} />);
    expect(screen.getByRole('button', { name: /open menu/i })).toBeTruthy();
  });

  it('paints the mobile safe-area header with the PWA theme surface', () => {
    const { container } = render(
      <ChatHeader {...DEFAULT_PROPS} isMobile={true} />,
    );
    const header = container.querySelector('header');
    expect(header?.className).toContain('bg-[var(--pwa-safe-area-bg)]');
    expect(header?.className).not.toContain('bg-card/60');
  });

  it('calls onOpenMenu when menu button clicked', () => {
    const onOpenMenu = vi.fn();
    render(
      <ChatHeader {...DEFAULT_PROPS} isMobile={true} onOpenMenu={onOpenMenu} />,
    );
    fireEvent.click(screen.getByRole('button', { name: /open menu/i }));
    expect(onOpenMenu).toHaveBeenCalled();
  });

  it('shows mobile stats when isMobile is true', () => {
    render(
      <ChatHeader
        {...DEFAULT_PROPS}
        isMobile={true}
        mobileSessionStats={{ totalActions: 5, completed: 3, processing: 2 }}
      />,
    );
    expect(screen.getByTitle('Total actions')).toBeTruthy();
    expect(screen.getByTitle('Completed')).toBeTruthy();
    expect(screen.getByTitle('Processing')).toBeTruthy();
  });

  it('shows mobile activity button when isMobile is true', () => {
    render(<ChatHeader {...DEFAULT_PROPS} isMobile={true} />);
    expect(
      document.querySelector('[aria-label="Open agent activity"]'),
    ).toBeTruthy();
  });

  it('calls onOpenActivity when activity button clicked', () => {
    const onOpenActivity = vi.fn();
    render(
      <ChatHeader
        {...DEFAULT_PROPS}
        isMobile={true}
        onOpenActivity={onOpenActivity}
      />,
    );
    fireEvent.click(screen.getByLabelText('Open agent activity'));
    expect(onOpenActivity).toHaveBeenCalled();
  });

  it('shows token usage when sessionTokenUsage is provided and isMobile', () => {
    render(
      <ChatHeader
        {...DEFAULT_PROPS}
        isMobile={true}
        sessionTokenUsage={{ inputTokens: 100, outputTokens: 50 }}
      />,
    );
    expect(screen.getByTitle(/token usage/i)).toBeTruthy();
  });

  it('shows error message for AGENT_OFFLINE state', () => {
    render(
      <ChatHeader
        {...DEFAULT_PROPS}
        state={CHAT_STATES.AGENT_OFFLINE}
        errorMessage="Agent down"
      />,
    );
    expect(screen.getByText(/agent down/i)).toBeTruthy();
  });

  it('shows Loader2 during AWAITING_RESPONSE on mobile', () => {
    const { container } = render(
      <ChatHeader
        {...DEFAULT_PROPS}
        isMobile={true}
        state={CHAT_STATES.AWAITING_RESPONSE}
      />,
    );
    expect(container.querySelector('.animate-spin')).toBeTruthy();
  });

  it('does not render terminal button when onToggleTerminal is not provided', () => {
    render(<ChatHeader {...DEFAULT_PROPS} />);
    expect(screen.queryByRole('button', { name: /terminal/i })).toBeNull();
  });

  it('renders terminal toggle buttons when onToggleTerminal is provided', () => {
    render(<ChatHeader {...DEFAULT_PROPS} onToggleTerminal={vi.fn()} />);
    const btns = screen.getAllByRole('button', { name: /open terminal/i });
    expect(btns.length).toBeGreaterThanOrEqual(1);
  });

  it('calls onToggleTerminal when terminal button is clicked', () => {
    const onToggleTerminal = vi.fn();
    render(
      <ChatHeader {...DEFAULT_PROPS} onToggleTerminal={onToggleTerminal} />,
    );
    fireEvent.click(
      screen.getAllByRole('button', { name: /open terminal/i })[0],
    );
    expect(onToggleTerminal).toHaveBeenCalledTimes(1);
  });

  it('shows "Close terminal" label on both buttons when terminalOpen is true', () => {
    render(
      <ChatHeader
        {...DEFAULT_PROPS}
        onToggleTerminal={vi.fn()}
        terminalOpen={true}
      />,
    );
    const btns = screen.getAllByRole('button', { name: /close terminal/i });
    expect(btns.length).toBeGreaterThanOrEqual(1);
  });

  it('sets aria-pressed=true on terminal buttons when terminalOpen is true', () => {
    render(
      <ChatHeader
        {...DEFAULT_PROPS}
        onToggleTerminal={vi.fn()}
        terminalOpen={true}
      />,
    );
    const btns = screen.getAllByRole('button', { name: /close terminal/i });
    btns.forEach((btn) =>
      expect(btn.getAttribute('aria-pressed')).toBe('true'),
    );
  });

  it('sets aria-pressed=false on terminal buttons when terminalOpen is false', () => {
    render(
      <ChatHeader
        {...DEFAULT_PROPS}
        onToggleTerminal={vi.fn()}
        terminalOpen={false}
      />,
    );
    const btns = screen.getAllByRole('button', { name: /open terminal/i });
    btns.forEach((btn) =>
      expect(btn.getAttribute('aria-pressed')).toBe('false'),
    );
  });

  it('renders Tony Stark link when onToggleTonyStarkMode is provided', () => {
    render(
      <MemoryRouter>
        <ChatHeader
          {...DEFAULT_PROPS}
          onToggleTonyStarkMode={vi.fn()}
          tonyStarkMode={false}
        />
      </MemoryRouter>,
    );
    const link = screen.getByTitle('Tony Stark');
    expect(link).toBeTruthy();
    expect(link.tagName).toBe('A'); // Because we use react-router-dom Link, in tests it renders as an anchor
    expect(link.getAttribute('href')).toBe('/stark');
  });

  it('does not render Tony Stark link when onToggleTonyStarkMode is not provided', () => {
    render(<ChatHeader {...DEFAULT_PROPS} />);
    expect(screen.queryByTitle('Tony Stark')).toBeNull();
  });

  it('renders compact header when Simplicate is on with sidebar menu and no idle status/search', () => {
    const { container } = render(
      <ChatHeader
        {...DEFAULT_PROPS}
        agentProviderLabel="Claude"
        currentModel="haiku"
        simplicateMode
      />,
    );

    expect(screen.getByRole('button', { name: /open menu/i })).toBeTruthy();
    expect(screen.getByRole('button', { name: /more actions/i })).toBeTruthy();
    expect(container.querySelector('header')?.className).toContain(
      'bg-[var(--pwa-safe-area-bg)]',
    );
    expect(screen.getByText('Claude')).toBeTruthy();
    expect(screen.getByText('haiku')).toBeTruthy();
    expect(screen.queryByText('Ready')).toBeNull();
    expect(screen.queryByPlaceholderText(/search in conversation/i)).toBeNull();
  });

  it('opens compact actions menu with displaced controls', () => {
    render(
      <MemoryRouter>
        <ChatHeader
          {...DEFAULT_PROPS}
          simplicateMode
          onToggleTonyStarkMode={vi.fn()}
          onToggleTerminal={vi.fn()}
          onToggleCli={vi.fn()}
          onSimplicateModeChange={vi.fn()}
          mobileSessionStats={{ totalActions: 9, completed: 9, processing: 0 }}
          sessionTokenUsage={{ inputTokens: 3000, outputTokens: 1200 }}
          sessionTimeMs={22000}
        />
      </MemoryRouter>,
    );

    fireEvent.click(screen.getByRole('button', { name: /more actions/i }));

    expect(screen.getByRole('menu', { name: /chat actions/i })).toBeTruthy();
    expect(screen.getByText('Tony Stark')).toBeTruthy();
    expect(screen.queryByLabelText('Playgrounds')).toBeNull();
    expect(screen.getByRole('menuitem', { name: /terminal/i })).toBeTruthy();
    expect(screen.getByRole('menuitem', { name: /commands/i })).toBeTruthy();
    expect(screen.queryByRole('menuitem', { name: /files/i })).toBeNull();
    const simplicateSwitch = screen.getByRole('switch', {
      name: /simplicate/i,
    });
    expect(simplicateSwitch.getAttribute('aria-checked')).toBe('true');
    expect(simplicateSwitch.className).toContain('inline-flex');
    expect(simplicateSwitch.className).toContain('justify-end');
    expect(simplicateSwitch.firstElementChild?.className).not.toContain(
      'absolute',
    );
    expect(
      screen.getByText(/9\/9\/0 · 3k in \/ 1\.2k out · 22s/i),
    ).toBeTruthy();
    expect(screen.getByPlaceholderText(/search in conversation/i)).toBeTruthy();
  });

  it('runs compact menu actions', () => {
    const onToggleTerminal = vi.fn();
    const onSimplicateModeChange = vi.fn();
    render(
      <ChatHeader
        {...DEFAULT_PROPS}
        simplicateMode
        onToggleTerminal={onToggleTerminal}
        onSimplicateModeChange={onSimplicateModeChange}
      />,
    );

    fireEvent.click(screen.getByRole('button', { name: /more actions/i }));
    fireEvent.click(screen.getByRole('menuitem', { name: /terminal/i }));
    expect(onToggleTerminal).toHaveBeenCalledTimes(1);

    fireEvent.click(screen.getByRole('button', { name: /more actions/i }));
    fireEvent.click(screen.getByRole('switch', { name: /simplicate/i }));
    expect(onSimplicateModeChange).toHaveBeenCalledWith(false);
  });

  it('shows compact status instead of provider/model when not idle', () => {
    render(
      <ChatHeader
        {...DEFAULT_PROPS}
        agentProviderLabel="Claude"
        currentModel="haiku"
        state={CHAT_STATES.AUTH_PENDING}
        simplicateMode
      />,
    );

    expect(screen.getByText('Authentication in progress...')).toBeTruthy();
    expect(screen.queryByText('Claude')).toBeNull();
    expect(screen.queryByText('haiku')).toBeNull();
  });

  it('keeps compact browser-tab count before the changing status text', () => {
    render(
      <ChatHeader
        {...DEFAULT_PROPS}
        state={CHAT_STATES.AUTH_PENDING}
        simplicateMode
        sessionCount={2}
      />,
    );

    const tabBadge = screen.getByTitle('2 browser tabs connected');
    const status = screen.getByText('Authentication in progress...');
    const relation = tabBadge.compareDocumentPosition(status);
    expect(relation & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(tabBadge.textContent).toBe('2 browser tabs');
  });

  it('opens provider/model dropdown from standard header with model and effort controls', () => {
    const onEffortSelect = vi.fn();
    render(
      <ChatHeader
        {...DEFAULT_PROPS}
        agentProviderLabel="Claude"
        currentModel="haiku"
        currentEffort="high"
        onEffortSelect={onEffortSelect}
        showModelSelector
        modelOptions={['haiku']}
        onModelSelect={vi.fn()}
        onModelInputChange={vi.fn()}
      />,
    );

    fireEvent.click(
      screen.getByRole('button', { name: /change model and effort/i }),
    );

    expect(
      screen.getByRole('dialog', { name: /change model and effort/i }),
    ).toBeTruthy();
    expect(screen.getByTestId('model-selector').textContent).toBe('haiku');
    const range = screen.getByRole('slider', {
      name: /effort/i,
    }) as HTMLInputElement;
    expect(range.value).toBe('2');
    expect(range.max).toBe('4');
    for (const [value, effort] of [['0', 'low'], ['1', 'medium'], ['3', 'xhigh'], ['4', 'max']]) {
      fireEvent.change(range, { target: { value } });
      expect(onEffortSelect).toHaveBeenLastCalledWith(effort);
    }
  });

  it('opens provider/model dropdown from Simplicate header', () => {
    render(
      <ChatHeader
        {...DEFAULT_PROPS}
        agentProviderLabel="Claude"
        currentModel="haiku"
        currentEffort="max"
        onEffortSelect={vi.fn()}
        simplicateMode
      />,
    );

    fireEvent.click(
      screen.getByRole('button', { name: /change model and effort/i }),
    );
    expect(
      screen.getByRole('dialog', { name: /change model and effort/i }),
    ).toBeTruthy();
    expect(screen.getByRole('slider', { name: /effort/i })).toBeTruthy();
  });

  it('switches conversations from the Simplicate header picker', () => {
    const onConversationSelect = vi.fn();
    render(
      <ChatHeader
        {...DEFAULT_PROPS}
        agentProviderLabel="Claude"
        currentModel="haiku"
        simplicateMode
        conversations={[
          {
            id: 'default',
            title: 'Default',
            createdAt: '2026-01-01',
            lastMessageAt: '2026-01-01',
          },
          {
            id: 'thread-1',
            title: 'Thread one',
            createdAt: '2026-01-01',
            lastMessageAt: '2026-01-01',
          },
        ]}
        activeConversationId="default"
        onConversationSelect={onConversationSelect}
        onConversationCreate={vi.fn()}
      />,
    );

    expect(screen.queryByText('Default')).toBeNull();
    fireEvent.click(
      screen.getByRole('button', { name: /switch conversation/i }),
    );
    const threadItem = screen.getByRole('menuitem', { name: /thread one/i });
    fireEvent.mouseDown(threadItem);
    expect(screen.getByRole('menu', { name: /conversations/i })).toBeTruthy();
    fireEvent.click(threadItem);

    expect(onConversationSelect).toHaveBeenCalledWith('thread-1');
    expect(screen.queryByRole('menu', { name: /conversations/i })).toBeNull();
  });

  it('shows Reset conversation item in MoreActionsMenu when onResetConversation is provided', () => {
    const onResetConversation = vi.fn();
    render(
      <ChatHeader
        {...DEFAULT_PROPS}
        simplicateMode={true}
        onResetConversation={onResetConversation}
      />,
    );

    fireEvent.click(screen.getByRole('button', { name: /more actions/i }));
    expect(
      screen.getByRole('menuitem', { name: /reset conversation/i }),
    ).toBeTruthy();
  });

  it('calls onResetConversation and closes the menu when Reset is clicked', () => {
    const onResetConversation = vi.fn();
    render(
      <ChatHeader
        {...DEFAULT_PROPS}
        simplicateMode={true}
        onResetConversation={onResetConversation}
      />,
    );

    fireEvent.click(screen.getByRole('button', { name: /more actions/i }));
    fireEvent.click(
      screen.getByRole('menuitem', { name: /reset conversation/i }),
    );
    expect(onResetConversation).toHaveBeenCalledTimes(1);
    // Menu should close after clicking
    expect(screen.queryByRole('menu', { name: /chat actions/i })).toBeNull();
  });

  it('does not show Reset conversation item when onResetConversation is not provided', () => {
    render(<ChatHeader {...DEFAULT_PROPS} simplicateMode={true} />);

    fireEvent.click(screen.getByRole('button', { name: /more actions/i }));
    expect(
      screen.queryByRole('menuitem', { name: /reset conversation/i }),
    ).toBeNull();
  });

  describe('mobile header viewport anchoring', () => {
    function setVisualViewport(offsetTop: number) {
      Object.defineProperty(window, 'visualViewport', {
        configurable: true,
        writable: true,
        value: {
          offsetTop,
          height: 400,
          width: window.innerWidth,
          scale: 1,
          addEventListener: () => undefined,
          removeEventListener: () => undefined,
          dispatchEvent: () => false,
        },
      });
    }

    afterEach(() => {
      Object.defineProperty(window, 'visualViewport', {
        configurable: true,
        writable: true,
        value: undefined,
      });
    });

    it('does not translate the simplicate header because the app root follows the visual viewport', () => {
      setVisualViewport(120);
      const { container } = render(
        <ChatHeader {...DEFAULT_PROPS} isMobile={true} simplicateMode={true} />,
      );
      const header = container.querySelector('header');
      expect(header).toBeTruthy();
      expect(header?.style.transform).toBe('');
    });

    it('does not translate the simplicate header when visualViewport.offsetTop is 0', () => {
      setVisualViewport(0);
      const { container } = render(
        <ChatHeader {...DEFAULT_PROPS} isMobile={true} simplicateMode={true} />,
      );
      const header = container.querySelector('header');
      expect(header?.style.transform).toBe('');
    });

    it('does not translate the regular mobile header because the app root follows the visual viewport', () => {
      setVisualViewport(120);
      const { container } = render(
        <MemoryRouter>
          <ChatHeader
            {...DEFAULT_PROPS}
            isMobile={true}
            simplicateMode={false}
          />
        </MemoryRouter>,
      );
      const header = container.querySelector('header');
      expect(header?.style.transform).toBe('');
    });

    it('does not translate the desktop header even when visualViewport.offsetTop is set', () => {
      setVisualViewport(120);
      const { container } = render(
        <MemoryRouter>
          <ChatHeader
            {...DEFAULT_PROPS}
            isMobile={false}
            simplicateMode={false}
          />
        </MemoryRouter>,
      );
      const header = container.querySelector('header');
      expect(header?.style.transform).toBe('');
    });
  });
});
