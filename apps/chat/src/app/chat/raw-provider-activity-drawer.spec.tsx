import { act, cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { apiRequest } from '../api-url';
import { RawProviderActivityDrawerContent } from './raw-provider-activity-drawer';

vi.mock('../api-url', () => ({ apiRequest: vi.fn() }));

function deferRequest() {
  let reply!: (response: Response) => void;
  vi.mocked(apiRequest).mockReturnValueOnce(new Promise<Response>((resolve) => {
    reply = resolve;
  }));
  return async (label?: string) => {
    await act(async () => {
      reply(label
        ? Response.json([{ id: label, provider: label, timestamp: '2026-01-01T00:00:00Z' }])
        : new Response('', { status: 503, statusText: 'Unavailable' }));
    });
  };
}

function refresh() {
  return screen.getByRole('button', { name: /Refresh raw provider activity/ });
}

describe('raw provider activity requests', () => {
  afterEach(() => {
    cleanup();
    vi.mocked(apiRequest).mockReset();
  });

  it.each(['stale', undefined])('ignores a late older result (%s) and tracks every pending request', async (result) => {
    const earlier = deferRequest();
    const later = deferRequest();
    render(<RawProviderActivityDrawerContent open />);
    fireEvent.click(refresh());
    await later('fresh');
    expect(refresh().querySelector('.animate-spin')).toBeTruthy();
    await earlier(result);
    expect(screen.getByText('fresh')).toBeTruthy();
    expect(screen.queryByText('stale')).toBeNull();
    expect(screen.queryByText(/503/)).toBeNull();
    expect(refresh().querySelector('.animate-spin')).toBeNull();
  });

  it('keeps the most recent success and shows a newer refresh failure until retry', async () => {
    const earlier = deferRequest();
    const later = deferRequest();
    const retry = deferRequest();
    render(<RawProviderActivityDrawerContent open />);
    fireEvent.click(refresh());
    await later();
    await earlier('available');
    expect(screen.getByText('available')).toBeTruthy();
    expect(screen.getByRole('alert').textContent).toContain('503');
    fireEvent.click(refresh());
    await retry('recovered');
    expect(screen.getByText('recovered')).toBeTruthy();
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('discards a late reply from a previous opening even when the new request fails', async () => {
    const beforeClose = deferRequest();
    const afterOpen = deferRequest();
    const view = render(<RawProviderActivityDrawerContent open />);
    const signal = vi.mocked(apiRequest).mock.calls[0][1]?.signal;
    view.rerender(<RawProviderActivityDrawerContent open={false} />);
    view.rerender(<RawProviderActivityDrawerContent open />);
    await afterOpen();
    await beforeClose('previous');
    expect(screen.queryByText('previous')).toBeNull();
    expect(screen.getByText(/503/)).toBeTruthy();
    expect(signal?.aborted).toBe(true);
  });
});
