import { describe, it, expect, vi, beforeEach } from 'vitest';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import { StarkReasoningPage } from './stark-reasoning-page';

window.HTMLElement.prototype.scrollTo = vi.fn();

vi.mock('../api-url', () => ({
  apiRequest: vi.fn(),
}));

describe('StarkReasoningPage', () => {
  beforeEach(async () => {
    const { apiRequest } = await import('../api-url');
    vi.mocked(apiRequest).mockReset();
  });

  it('uses Exit HUD label, removes language switcher, deduplicates active reasoning, and filters by query', async () => {
    const { apiRequest } = await import('../api-url');
    vi.mocked(apiRequest).mockResolvedValueOnce({
      ok: true,
      status: 200,
      json: async () => [
        {
          id: 'act-1',
          created_at: '2026-01-01T12:00:00Z',
          story: [
            {
              id: 's-older',
              type: 'tool_call',
              message: 'Ran npm test',
              command: 'npm test',
              timestamp: '2026-01-01T12:00:00Z',
            },
            {
              id: 's-latest',
              type: 'reasoning_start',
              message: '',
              details: 'Analyzing unique live reasoning payload.',
              timestamp: '2026-01-01T12:00:05Z',
            },
          ],
        },
      ],
    } as Response);

    render(
      <MemoryRouter initialEntries={['/stark']}>
        <Routes>
          <Route path="/stark" element={<StarkReasoningPage />} />
        </Routes>
      </MemoryRouter>,
    );

    await waitFor(() => {
      expect(screen.getByText('ACTIVE PROCESSING WINDOW')).toBeTruthy();
    });

    // Clear Exit HUD label instead of destructive TERMINATE
    expect(screen.getByRole('link', { name: /exit hud/i })).toBeTruthy();
    expect(screen.queryByText(/terminate/i)).toBeNull();

    // No stray language selector in HUD bar
    expect(screen.queryByRole('button', { name: /select language/i })).toBeNull();

    // Active reasoning block appears exactly once (not duplicated in WIN_001)
    expect(
      screen.getAllByText(/Analyzing unique live reasoning payload\./),
    ).toHaveLength(1);

    // Other events still render in grid and respond to single QUERY input
    expect(screen.getByText(/npm test/i)).toBeTruthy();
    const queryInput = screen.getByLabelText('Query:');
    fireEvent.change(queryInput, { target: { value: 'nonexistent-xyz' } });
    expect(screen.queryByText(/npm test/i)).toBeNull();
  });
});
