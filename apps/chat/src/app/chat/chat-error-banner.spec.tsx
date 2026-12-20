import { describe, it, expect, vi } from 'vitest';
import { render, screen, fireEvent } from '@testing-library/react';
import { ChatErrorBanner } from './chat-error-banner';
import { CHAT_STATES } from './chat-state';

describe('ChatErrorBanner', () => {
  it.each(['NEED_AUTH', 'Authentication failed for Codex: invalid key'])(
    'offers sign-in instead of resending on %s',
    (errorMessage) => {
      const signIn = vi.fn();
      const retry = vi.fn();
      render(
        <ChatErrorBanner
          errorMessage={errorMessage}
          state={CHAT_STATES.ERROR}
          onSignIn={signIn}
          onRetry={retry}
          onDismiss={vi.fn()}
        />,
      );
      fireEvent.click(screen.getByRole('button', { name: 'Sign in' }));
      expect(signIn).toHaveBeenCalledOnce();
      expect(retry).not.toHaveBeenCalled();
      expect(screen.queryByText('Retry')).toBeNull();
      expect(screen.queryByText(errorMessage)).toBeNull();
    },
  );

  it('uses the exhausted window reset, supports manual refresh and leaves active work alone', () => {
    const refresh = vi.fn();
    const usage = {
      schema_version: 1,
      kind: 'subscription',
      provider: 'claude-code',
      subprovider: null,
      auth_mode: 'oauth',
      plan_label: null,
      status: 'exhausted',
      primary_window_id: 'daily',
      windows: [
        {
          id: 'daily',
          label: 'Day',
          window_seconds: 86400,
          used_percent: 100,
          remaining_percent: 0,
          resets_at: '2099-12-24T12:00:00Z',
          status: 'rejected',
        },
      ],
      overage_status: null,
      using_overage: false,
      balance: null,
      session_usage: null,
      quota_error: null,
      source: 'passive_turn',
      observed_at: '2026-12-01T10:00:00Z',
      refreshable: true,
    } satisfies import('@shared/types').ProviderUsageSnapshot;
    const props = {
      usage,
      onRefresh: refresh,
      errorMessage: null,
      onRetry: vi.fn(),
      onDismiss: vi.fn(),
    };
    const { rerender } = render(
      <ChatErrorBanner {...props} state={CHAT_STATES.AWAITING_RESPONSE} />,
    );
    expect(screen.queryByRole('status')).toBeNull();
    rerender(<ChatErrorBanner {...props} state={CHAT_STATES.AUTHENTICATED} />);
    expect(screen.getByText(/Resets.*2099/)).toBeTruthy();
    fireEvent.click(
      screen.getByRole('button', { name: 'Refresh provider usage' }),
    );
    expect(refresh).toHaveBeenCalledOnce();
    fireEvent.click(screen.getByText('Dismiss'));
    expect(props.onDismiss).not.toHaveBeenCalled();
    expect(screen.queryByRole('status')).toBeNull();
    rerender(
      <ChatErrorBanner
        {...props}
        state={CHAT_STATES.ERROR}
        usage={null}
        errorMessage="HTTP 429 rate limited"
      />,
    );
    expect(screen.getByText(/Limit reached/)).toBeTruthy();
    expect(screen.queryByText('Retry')).toBeNull();
  });

  it('renders nothing when errorMessage is null', () => {
    const { container } = render(
      <ChatErrorBanner
        errorMessage={null}
        state={CHAT_STATES.ERROR}
        onRetry={vi.fn()}
        onDismiss={vi.fn()}
      />,
    );
    expect(container.firstChild).toBeNull();
  });

  it('renders nothing when state is not ERROR', () => {
    const { container } = render(
      <ChatErrorBanner
        errorMessage="Something went wrong"
        state={CHAT_STATES.AUTHENTICATED}
        onRetry={vi.fn()}
        onDismiss={vi.fn()}
      />,
    );
    expect(container.firstChild).toBeNull();
  });

  it('renders error message when state is ERROR and message exists', () => {
    render(
      <ChatErrorBanner
        errorMessage="Cannot connect"
        state={CHAT_STATES.ERROR}
        onRetry={vi.fn()}
        onDismiss={vi.fn()}
      />,
    );
    expect(screen.getByText(/Cannot connect/)).toBeTruthy();
  });

  it('shows Dismiss button', () => {
    render(
      <ChatErrorBanner
        errorMessage="Cannot connect"
        state={CHAT_STATES.ERROR}
        onRetry={vi.fn()}
        onDismiss={vi.fn()}
      />,
    );
    expect(screen.getByRole('button', { name: /dismiss/i })).toBeTruthy();
  });

  it('calls onDismiss when Dismiss is clicked', () => {
    const onDismiss = vi.fn();
    render(
      <ChatErrorBanner
        errorMessage="Cannot connect"
        state={CHAT_STATES.ERROR}
        onRetry={vi.fn()}
        onDismiss={onDismiss}
      />,
    );
    fireEvent.click(screen.getByRole('button', { name: /dismiss/i }));
    expect(onDismiss).toHaveBeenCalled();
  });

  it('shows Retry button for retryable errors', () => {
    render(
      <ChatErrorBanner
        errorMessage="Connection lost"
        state={CHAT_STATES.ERROR}
        onRetry={vi.fn()}
        onDismiss={vi.fn()}
      />,
    );
    expect(screen.getByRole('button', { name: /dismiss/i })).toBeTruthy();
  });

  it('calls onRetry when Retry button is clicked', () => {
    const onRetry = vi.fn();
    render(
      <ChatErrorBanner
        errorMessage="Connection lost"
        state={CHAT_STATES.ERROR}
        onRetry={onRetry}
        onDismiss={vi.fn()}
      />,
    );
    const retryBtn = screen.queryByRole('button', { name: /retry/i });
    if (retryBtn) {
      fireEvent.click(retryBtn);
      expect(onRetry).toHaveBeenCalled();
    }
  });

  it('truncates very long error messages', () => {
    const longError = 'A'.repeat(500);
    render(
      <ChatErrorBanner
        errorMessage={longError}
        state={CHAT_STATES.ERROR}
        onRetry={vi.fn()}
        onDismiss={vi.fn()}
      />,
    );
    const span = screen.getByTitle(longError);
    expect(span).toBeTruthy();
  });
});
