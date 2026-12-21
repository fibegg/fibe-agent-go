import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import {
  act,
  render,
  screen,
  fireEvent,
  waitFor,
} from '@testing-library/react';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import {
  ActivityReviewPage,
  type ActivityReviewData,
} from './activity-review-page';

window.HTMLElement.prototype.scrollTo = vi.fn();
window.HTMLElement.prototype.scrollIntoView = vi.fn();

const mockActivity: ActivityReviewData = {
  id: 'test-activity-id',
  created_at: '2025-01-15T12:00:00Z',
  story: [
    {
      id: 'e1',
      type: 'reasoning_start',
      message: '',
      timestamp: '2025-01-15T12:00:00Z',
      details: 'Some reasoning',
    },
    {
      id: 'e2',
      type: 'step',
      message: 'Step one',
      timestamp: '2025-01-15T12:00:01Z',
    },
  ],
};

vi.mock('../api-url', () => ({
  apiRequest: vi.fn(),
}));

vi.mock('../embed-config', () => ({
  getLocaleSource: vi.fn().mockReturnValue('localStorage'),
  shouldHideLocaleSelector: vi.fn().mockReturnValue(false),
  shouldHideThemeSwitch: vi.fn(() => false),
}));

vi.mock('../chat/chat-settings-modal', () => ({
  ChatSettingsModal: ({ open, onClose }: any) =>
    open ? (
      <div role="dialog" aria-label="Settings">
        <button type="button" onClick={onClose}>
          Close
        </button>
      </div>
    ) : null,
}));

function renderWithRoute(id: string) {
  return render(
    <MemoryRouter initialEntries={[`/activity/${id}`]}>
      <Routes>
        <Route
          path="/activity/:activityStoryId"
          element={<ActivityReviewPage />}
        />
      </Routes>
    </MemoryRouter>,
  );
}

describe('ActivityReviewPage', () => {
  beforeEach(async () => {
    const { apiRequest } = await import('../api-url');
    (apiRequest as ReturnType<typeof vi.fn>).mockReset();
  });

  afterEach(() => {
    vi.clearAllMocks();
  });

  it('shows loading state when activities are being fetched', async () => {
    const { apiRequest } = await import('../api-url');
    (apiRequest as ReturnType<typeof vi.fn>).mockImplementation(
      () => new Promise<Response>(() => undefined),
    );
    renderWithRoute('some-id');
    expect(screen.getByText('Loading activities…')).toBeTruthy();
  });

  it('shows error and Back to chat link when fetch returns 404', async () => {
    const { apiRequest } = await import('../api-url');
    (apiRequest as ReturnType<typeof vi.fn>).mockResolvedValueOnce(
      new Response(null, { status: 404 }),
    );
    renderWithRoute('missing-id');
    await waitFor(() => {
      expect(screen.getByText('Failed to load activities')).toBeTruthy();
    });
    expect(screen.getByRole('link', { name: /Back to chat/i })).toBeTruthy();
  });

  it('shows activity content when fetch returns 200 with activities array', async () => {
    const { apiRequest } = await import('../api-url');
    (apiRequest as ReturnType<typeof vi.fn>).mockResolvedValueOnce({
      ok: true,
      status: 200,
      json: async () => [mockActivity],
    });
    renderWithRoute('test-activity-id');
    await waitFor(() => {
      expect(screen.queryByText('Loading activities…')).toBeNull();
    });
    expect(screen.getByRole('link', { name: /Back to chat/i })).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Settings' })).toBeTruthy();
    expect(screen.getAllByPlaceholderText('Search activity...')).toHaveLength(1);
    expect(screen.queryByPlaceholderText('Search stories...')).toBeNull();
    expect(screen.queryByPlaceholderText('Search in response...')).toBeNull();
  });

  it('opens settings dialog when Settings is clicked and closes when Close is clicked', async () => {
    const { apiRequest } = await import('../api-url');
    (apiRequest as ReturnType<typeof vi.fn>).mockResolvedValueOnce({
      ok: true,
      status: 200,
      json: async () => [mockActivity],
    });
    renderWithRoute('test-id');
    await waitFor(() => {
      expect(screen.queryByText('Loading activities…')).toBeNull();
    });
    expect(screen.queryByRole('dialog')).toBeNull();
    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: 'Settings' }));
    });
    expect(screen.getByRole('dialog', { name: 'Settings' })).toBeTruthy();
    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: 'Close' }));
    });
    expect(screen.queryByRole('dialog')).toBeNull();
  });

  it('hides theme toggle when shouldHideThemeSwitch is true', async () => {
    const { shouldHideThemeSwitch } = await import('../embed-config');
    (shouldHideThemeSwitch as ReturnType<typeof vi.fn>).mockReturnValue(true);
    const { apiRequest } = await import('../api-url');
    (apiRequest as ReturnType<typeof vi.fn>).mockResolvedValueOnce({
      ok: true,
      status: 200,
      json: async () => [mockActivity],
    });
    renderWithRoute('test-id');
    await waitFor(() => {
      expect(screen.queryByText('Loading activities…')).toBeNull();
    });
    expect(screen.getByRole('button', { name: 'Settings' })).toBeTruthy();
    expect(
      screen.queryByRole('button', { name: /Switch to (dark|light) mode/ }),
    ).toBeNull();
  });

  it('shows No activity yet when activities array is empty', async () => {
    const { apiRequest } = await import('../api-url');
    (apiRequest as ReturnType<typeof vi.fn>).mockResolvedValueOnce({
      ok: true,
      status: 200,
      json: async () => [],
    });
    render(
      <MemoryRouter initialEntries={['/activity']}>
        <Routes>
          <Route path="/activity" element={<ActivityReviewPage />} />
          <Route
            path="/activity/:activityStoryId"
            element={<ActivityReviewPage />}
          />
        </Routes>
      </MemoryRouter>,
    );
    await waitFor(() => {
      expect(screen.queryByText('Loading activities…')).toBeNull();
    });
    expect(screen.getByText('No activity yet.')).toBeTruthy();
  });

  it('toggles phrase highlights and mobile event selector', async () => {
    const { apiRequest } = await import('../api-url');
    (apiRequest as ReturnType<typeof vi.fn>).mockResolvedValueOnce({
      ok: true,
      status: 200,
      json: async () => [mockActivity],
    });
    renderWithRoute('e1');
    await waitFor(() => {
      expect(screen.queryByText('Loading activities…')).toBeNull();
    });
    const highlightBtn = screen.getByRole('button', { name: 'Phrase highlights' });
    expect(highlightBtn.getAttribute('aria-pressed')).toBe('true');
    fireEvent.click(highlightBtn);
    expect(highlightBtn.getAttribute('aria-pressed')).toBe('false');

    const picker = screen.getByRole('button', { name: 'Select event' });
    expect(picker.getAttribute('aria-expanded')).toBe('false');
    fireEvent.click(picker);
    expect(picker.getAttribute('aria-expanded')).toBe('true');
  });

  it('shows story list and selects story by id from URL', async () => {
    const { apiRequest } = await import('../api-url');
    (apiRequest as ReturnType<typeof vi.fn>).mockResolvedValueOnce({
      ok: true,
      status: 200,
      json: async () => [mockActivity],
    });
    renderWithRoute('e1');
    await waitFor(() => {
      expect(screen.queryByText('Loading activities…')).toBeNull();
    });
    expect(screen.getAllByText(/Some reasoning/).length).toBeGreaterThanOrEqual(
      1,
    );
    expect(screen.getAllByText('Step one').length).toBeGreaterThanOrEqual(1);
  });

  it('renders the follow activity toggle button', async () => {
    const { apiRequest } = await import('../api-url');
    (apiRequest as ReturnType<typeof vi.fn>).mockResolvedValueOnce({
      ok: true,
      status: 200,
      json: async () => [mockActivity],
    });
    renderWithRoute('test-activity-id');
    await waitFor(() => {
      expect(screen.queryByText('Loading activities…')).toBeNull();
    });
    const followBtn = screen.getByRole('button', { name: /Follow activity/i });
    expect(followBtn).toBeTruthy();
    expect(followBtn.getAttribute('aria-pressed')).toBe('false');
    await act(async () => {
      fireEvent.click(followBtn);
    });
    expect(followBtn.getAttribute('aria-pressed')).toBe('true');
    expect(screen.getByText('Live')).toBeTruthy();
  });

  it('shows most recent story at the top of the list', async () => {
    const twoActivityData = [
      {
        id: 'older-activity',
        created_at: '2025-01-14T10:00:00Z',
        story: [
          {
            id: 'old-1',
            type: 'step',
            message: 'Older step',
            timestamp: '2025-01-14T10:00:00Z',
          },
        ],
      },
      {
        id: 'newer-activity',
        created_at: '2025-01-15T12:00:00Z',
        story: [
          {
            id: 'new-1',
            type: 'step',
            message: 'Newer step',
            timestamp: '2025-01-15T12:00:00Z',
          },
        ],
      },
    ];
    const { apiRequest } = await import('../api-url');
    (apiRequest as ReturnType<typeof vi.fn>).mockResolvedValueOnce({
      ok: true,
      status: 200,
      json: async () => twoActivityData,
    });
    render(
      <MemoryRouter initialEntries={['/activity']}>
        <Routes>
          <Route path="/activity" element={<ActivityReviewPage />} />
          <Route
            path="/activity/:activityStoryId"
            element={<ActivityReviewPage />}
          />
        </Routes>
      </MemoryRouter>,
    );
    await waitFor(() => {
      expect(screen.queryByText('Loading activities…')).toBeNull();
    });
    const allButtons = screen.getAllByRole('button');
    const newerIdx = allButtons.findIndex((b) =>
      b.textContent?.includes('Newer step'),
    );
    const olderIdx = allButtons.findIndex((b) =>
      b.textContent?.includes('Older step'),
    );
    expect(newerIdx).toBeLessThan(olderIdx);
  });
});
