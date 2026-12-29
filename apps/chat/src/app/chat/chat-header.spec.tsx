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
    variant,
  }: {
    currentModel: string;
    visible: boolean;
    variant?: string;
  }) =>
    visible ? (
      <div data-testid="model-selector" data-variant={variant}>
        {currentModel}
      </div>
    ) : null,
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
};

describe('ChatHeader', () => {
  it.each([
    [15, '15%'],
    [0.06, '0.1%'],
    [0.04, '<0.1%'],
    [0, '0%'],
  ] as const)('shows provider quota and refresh in the unified 1-row header (%s remaining)', (remaining, label) => {
    const providerUsage: ProviderUsageSnapshot = {
      schema_version: 1,
      kind: 'subscription',
      provider: 'claude-code',
      subprovider: null,
      auth_mode: 'oauth',
      plan_label: 'Claude Max',
      status: 'warning',
      primary_window_id: 'seven_day',
      windows: [
        {
          id: 'seven_day',
          label: '7d',
          window_seconds: 604800,
          used_percent: 100 - remaining,
          remaining_percent: remaining,
          resets_at: null,
          status: 'allowed_warning',
        },
      ],
      overage_status: null,
      using_overage: false,
      balance: null,
      session_usage: null,
      quota_error: null,
      source: 'passive_turn',
      observed_at: '2026-12-09T15:10:12.000Z',
      refreshable: true,
    };
    const refresh = vi.fn();
    render(
      <ChatHeader
        {...DEFAULT_PROPS}
        providerUsage={providerUsage}
        onRefreshProviderUsage={refresh}
      />,
    );
    const trigger = screen.getByLabelText(`Provider usage · 7d ${label}`);
    const details = trigger.closest('details');
    expect(details).not.toBeNull();
    if (details) details.open = true;
    expect(screen.getByText('Claude Max')).toBeTruthy();
    expect(screen.getByText(`${label} left`)).toBeTruthy();
    fireEvent.click(
      screen.getByRole('button', { name: 'Refresh provider usage' }),
    );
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
          currency,
          remaining,
          limit: null,
          used: null,
          granted: null,
          topped_up: null,
          unlimited,
          is_free_tier: false,
          resets_at: null,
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

  it('renders a calm 1-row 52px header by default without permanent search bar or idle status noise', () => {
    const { container } = render(
      <ChatHeader
        {...DEFAULT_PROPS}
        agentProviderLabel="Claude"
        currentModel="haiku"
      />,
    );
    const header = container.querySelector('header');
    expect(header?.style.minHeight).toBe('52px');
    expect(screen.getByText('Claude')).toBeTruthy();
    expect(screen.getByText('haiku')).toBeTruthy();
    expect(screen.getByTitle('Model: haiku')).toBeTruthy();
    expect(screen.queryByText('Ready')).toBeNull();
    expect(screen.queryByPlaceholderText(/search in conversation/i)).toBeNull();
    expect(screen.queryByRole('switch', { name: /simplicate/i })).toBeNull();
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

  it('shows Reconnect button when state is AGENT_OFFLINE or ERROR', () => {
    const onReconnect = vi.fn();
    const { rerender } = render(
      <ChatHeader
        {...DEFAULT_PROPS}
        state={CHAT_STATES.AGENT_OFFLINE}
        errorMessage="Agent down"
        onReconnect={onReconnect}
      />,
    );
    expect(screen.getByText(/agent down/i)).toBeTruthy();
    const reconnect = screen.getByRole('button', { name: /reconnect/i });
    fireEvent.click(reconnect);
    expect(onReconnect).toHaveBeenCalledTimes(1);

    rerender(<ChatHeader {...DEFAULT_PROPS} state={CHAT_STATES.ERROR} />);
    expect(screen.getByRole('button', { name: /reconnect/i })).toBeTruthy();
  });

  it('shows Authenticate in header and menu when state is UNAUTHENTICATED', () => {
    const onStartAuth = vi.fn();
    render(
      <ChatHeader
        {...DEFAULT_PROPS}
        state={CHAT_STATES.UNAUTHENTICATED}
        onStartAuth={onStartAuth}
      />,
    );
    fireEvent.click(screen.getByRole('button', { name: /more actions/i }));
    fireEvent.click(screen.getByRole('menuitem', { name: 'Authenticate' }));
    expect(onStartAuth).toHaveBeenCalled();
  });

  it('opens on-demand search bar when Search button is clicked and supports clearing', () => {
    const onSearchChange = vi.fn();
    render(<ChatHeader {...DEFAULT_PROPS} onSearchChange={onSearchChange} />);

    expect(screen.queryByPlaceholderText(/search in conversation/i)).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Search' }));

    const input = screen.getByPlaceholderText(/search in conversation/i);
    expect(input).toBeTruthy();
    fireEvent.change(input, { target: { value: 'hello' } });
    expect(onSearchChange).toHaveBeenCalledWith('hello');
  });

  it('keeps search bar open with result count and clear button when searchQuery is set', () => {
    const onSearchChange = vi.fn();
    const { rerender } = render(
      <ChatHeader
        {...DEFAULT_PROPS}
        searchQuery="hello"
        filteredMessagesCount={3}
        onSearchChange={onSearchChange}
      />,
    );
    expect(screen.getByText(/found 3 messages/i)).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: /clear search/i }));
    expect(onSearchChange).toHaveBeenCalledWith('');

    rerender(
      <ChatHeader
        {...DEFAULT_PROPS}
        searchQuery="test"
        filteredMessagesCount={1}
        onSearchChange={onSearchChange}
      />,
    );
    expect(screen.getByText(/found 1 message/i)).toBeTruthy();
  });

  it('shows mobile menu and activity buttons without raw slash stats in top chrome', () => {
    const onOpenMenu = vi.fn();
    const onOpenActivity = vi.fn();
    const { container } = render(
      <ChatHeader
        {...DEFAULT_PROPS}
        isMobile={true}
        onOpenMenu={onOpenMenu}
        onOpenActivity={onOpenActivity}
        mobileSessionStats={{ totalActions: 9, completed: 9, processing: 0 }}
      />,
    );
    const header = container.querySelector('header');
    expect(header?.className).toContain('bg-[var(--pwa-safe-area-bg)]');
    expect(screen.queryByText('9/9/0')).toBeNull();

    fireEvent.click(screen.getByRole('button', { name: /open menu/i }));
    expect(onOpenMenu).toHaveBeenCalledTimes(1);

    fireEvent.click(screen.getByRole('button', { name: 'Open agent activity' }));
    expect(onOpenActivity).toHaveBeenCalledTimes(1);
  });

  it('renders terminal toggle button when onToggleTerminal is provided', () => {
    const onToggleTerminal = vi.fn();
    const { rerender } = render(
      <ChatHeader
        {...DEFAULT_PROPS}
        onToggleTerminal={onToggleTerminal}
        terminalOpen={false}
      />,
    );
    const btn = screen.getByRole('button', { name: /open terminal/i });
    expect(btn.getAttribute('aria-pressed')).toBe('false');
    fireEvent.click(btn);
    expect(onToggleTerminal).toHaveBeenCalledTimes(1);

    rerender(
      <ChatHeader
        {...DEFAULT_PROPS}
        onToggleTerminal={onToggleTerminal}
        terminalOpen={true}
      />,
    );
    const closeBtn = screen.getByRole('button', { name: /close terminal/i });
    expect(closeBtn.getAttribute('aria-pressed')).toBe('true');
  });

  it('moves Stark HUD, Theme, Language, session actions, and readable stats into MoreActionsMenu', () => {
    const onToggleTerminal = vi.fn();
    const onFork = vi.fn();
    const onCompact = vi.fn();
    const onResetConversation = vi.fn();
    render(
      <MemoryRouter>
        <ChatHeader
          {...DEFAULT_PROPS}
          onToggleTonyStarkMode={vi.fn()}
          onToggleTerminal={onToggleTerminal}
          onToggleCli={vi.fn()}
          sessionActions={{ fork: onFork, compact: onCompact }}
          onResetConversation={onResetConversation}
          mobileSessionStats={{ totalActions: 9, completed: 9, processing: 0 }}
          sessionTokenUsage={{ inputTokens: 3000, outputTokens: 1200 }}
          sessionTimeMs={22000}
        />
      </MemoryRouter>,
    );

    // Not cluttering the top header bar
    expect(screen.queryByTitle('Tony Stark')).toBeNull();

    fireEvent.click(screen.getByRole('button', { name: /more actions/i }));

    expect(screen.getByRole('menu', { name: /chat actions/i })).toBeTruthy();
    const starkLink = screen.getByRole('menuitem', { name: 'Tony Stark' });
    expect(starkLink.getAttribute('href')).toBe('/stark');
    expect(screen.getByRole('menuitem', { name: /terminal/i })).toBeTruthy();
    expect(screen.getByRole('menuitem', { name: /commands/i })).toBeTruthy();
    expect(screen.getByRole('menuitem', { name: /fork conversation/i })).toBeTruthy();
    expect(screen.getByRole('menuitem', { name: /compact context/i })).toBeTruthy();
    expect(screen.getByRole('menuitem', { name: /reset conversation/i })).toBeTruthy();
    expect(screen.getByRole('radiogroup', { name: /theme/i })).toBeTruthy();
    expect(screen.getByText(/9 actions · 3k in \/ 1\.2k out · 22s/i)).toBeTruthy();
    expect(screen.queryByRole('switch', { name: /simplicate/i })).toBeNull();

    fireEvent.click(screen.getByRole('menuitem', { name: /reset conversation/i }));
    expect(onResetConversation).toHaveBeenCalledTimes(1);
    expect(screen.queryByRole('menu', { name: /chat actions/i })).toBeNull();
  });

  it('shows status instead of provider/model when authenticating and keeps browser-tab count first', () => {
    render(
      <ChatHeader
        {...DEFAULT_PROPS}
        agentProviderLabel="Claude"
        currentModel="haiku"
        state={CHAT_STATES.AUTH_PENDING}
        sessionCount={2}
      />,
    );

    const tabBadge = screen.getByTitle('2 browser tabs connected');
    const status = screen.getByText('Authentication in progress...');
    const relation = tabBadge.compareDocumentPosition(status);
    expect(relation & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(screen.queryByText('Claude')).toBeNull();
  });

  it('opens one flat Model + Effort popover with inline ModelSelector and Auto through Max', () => {
    const onEffortSelect = vi.fn();
    render(
      <ChatHeader
        {...DEFAULT_PROPS}
        agentProviderLabel="Claude"
        currentModel="haiku"
        currentEffort="high"
        onEffortSelect={onEffortSelect}
        showModelSelector
        modelOptions={['haiku', 'sonnet']}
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
    const selector = screen.getByTestId('model-selector');
    expect(selector.textContent).toBe('haiku');
    expect(selector.getAttribute('data-variant')).toBe('inline');
    const range = screen.getByRole('slider', {
      name: /effort/i,
    }) as HTMLInputElement;
    expect(range.value).toBe('3');
    expect(range.max).toBe('5');
    expect(range.getAttribute('aria-valuetext')).toBe('High');
    for (const [value, effort] of [
      ['0', 'auto'],
      ['1', 'low'],
      ['2', 'medium'],
      ['4', 'xhigh'],
      ['5', 'max'],
    ]) {
      fireEvent.change(range, { target: { value } });
      expect(onEffortSelect).toHaveBeenLastCalledWith(effort);
    }
  });

  it('switches conversations from the compact header picker when provided', () => {
    const onConversationSelect = vi.fn();
    render(
      <ChatHeader
        {...DEFAULT_PROPS}
        agentProviderLabel="Claude"
        currentModel="haiku"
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

    it('does not translate the mobile header when visualViewport.offsetTop is set', () => {
      setVisualViewport(120);
      const { container } = render(
        <ChatHeader {...DEFAULT_PROPS} isMobile={true} />,
      );
      const header = container.querySelector('header');
      expect(header).toBeTruthy();
      expect(header?.style.transform).toBe('');
    });

    it('does not translate the desktop header when visualViewport.offsetTop is set', () => {
      setVisualViewport(120);
      const { container } = render(
        <ChatHeader {...DEFAULT_PROPS} isMobile={false} />,
      );
      const header = container.querySelector('header');
      expect(header?.style.transform).toBe('');
    });
  });
});
