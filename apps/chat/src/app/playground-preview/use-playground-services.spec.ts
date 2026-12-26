import { act, renderHook, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { usePlaygroundServices } from './use-playground-services';

const mockApiRequest = vi.fn();

vi.mock('../api-url', () => ({
  apiRequest: (path: string, options?: RequestInit) => mockApiRequest(path, options),
}));

describe('usePlaygroundServices', () => {
  beforeEach(() => {
    mockApiRequest.mockReset();
    mockApiRequest.mockResolvedValue({
      ok: true,
      json: async () => ({ urls: [] }),
    });
  });

  it('fetches service urls for the selected playground', async () => {
    mockApiRequest.mockResolvedValueOnce({
      ok: true,
      json: async () => ({
        urls: ['api|http://api-alice.phoenix.test', 'frontend|http://alice.phoenix.test'],
      }),
    });

    const { result } = renderHook(() => usePlaygroundServices('alice'));

    await waitFor(() => {
      expect(result.current.services).toHaveLength(2);
    });

    expect(mockApiRequest).toHaveBeenCalledWith(
      '/api/playgrounds/urls?playground=alice',
      expect.objectContaining({ signal: expect.any(AbortSignal) }),
    );
    expect(result.current.services.map((service) => [service.name, service.url])).toEqual([
      ['api', 'http://api-alice.phoenix.test'],
      ['frontend', 'http://alice.phoenix.test'],
    ]);
  });

  it('cannot restore a previous Playground after a late manual refresh', async () => {
    let finish!: () => void;
    const services = (host: string) => Response.json({ urls: ['web|' + host] });
    mockApiRequest.mockResolvedValueOnce(services('first.example.test'))
      .mockImplementationOnce(() => new Promise(resolve => {
        finish = () => resolve(services('first.example.test'));
      }))
      .mockResolvedValueOnce(services('second.example.test'));
    const { result, rerender } = renderHook(usePlaygroundServices, { initialProps: 'first' });
    await waitFor(() => expect(result.current.loading).toBe(false));
    let pending!: Promise<void>;
    act(() => { pending = result.current.refresh(); });
    rerender('second');
    await waitFor(() => expect(result.current.services[0]?.url).toBe('https://second.example.test'));
    await act(async () => { finish(); await pending; });
    expect(result.current.services[0]?.url).toBe('https://second.example.test');
    expect(result.current.loading).toBe(false);
  });

  it('refreshes when the selected playground changes', async () => {
    mockApiRequest
      .mockResolvedValueOnce({
        ok: true,
        json: async () => ({ urls: ['frontend|http://alice.phoenix.test'] }),
      })
      .mockResolvedValueOnce({
        ok: true,
        json: async () => ({ urls: ['frontend|http://bob.phoenix.test'] }),
      });

    const { result, rerender } = renderHook(
      ({ playground }) => usePlaygroundServices(playground),
      { initialProps: { playground: 'alice' } },
    );

    await waitFor(() => {
      expect(result.current.services[0]?.url).toBe('http://alice.phoenix.test');
    });

    rerender({ playground: 'bob' });

    await waitFor(() => {
      expect(result.current.services[0]?.url).toBe('http://bob.phoenix.test');
    });

    expect(mockApiRequest).toHaveBeenNthCalledWith(
      1,
      '/api/playgrounds/urls?playground=alice',
      expect.objectContaining({ signal: expect.any(AbortSignal) }),
    );
    expect(mockApiRequest).toHaveBeenNthCalledWith(
      2,
      '/api/playgrounds/urls?playground=bob',
      expect.objectContaining({ signal: expect.any(AbortSignal) }),
    );
  });
});

function sendServices(source: unknown, host: string) {
  const event = new MessageEvent('message', {
    data: { type: 'fibe_preview_services', services: [host] },
  });
  Object.defineProperty(event, 'source', { value: source });
  act(() => {
    window.dispatchEvent(event);
  });
}

beforeEach(() => {
  mockApiRequest.mockResolvedValue({
    ok: true,
    json: async () => ({ services: ['cli.example.test'] }),
  });
});

afterEach(() => {
  vi.unstubAllGlobals();
});

it('accepts preview services only from the embedding parent', async () => {
  const parent = {};
  vi.stubGlobal('parent', parent);
  const { result, unmount } = renderHook(() => usePlaygroundServices());
  await waitFor(() => expect(result.current.loading).toBe(false));
  sendServices({}, 'child.example.test');
  expect(result.current.services[0].source).toBe('cli');
  sendServices(parent, 'parent.example.test');
  expect(result.current.services[0].source).toBe('parent');
  sendServices(null, 'other.example.test');
  expect(result.current.services[0].url).toBe('https://parent.example.test');
  unmount();
});

it('keeps CLI services when the Agent is a top-level window', async () => {
  const { result, unmount } = renderHook(() => usePlaygroundServices());
  await waitFor(() => expect(result.current.loading).toBe(false));
  sendServices(window, 'other.example.test');
  expect(result.current.services[0].source).toBe('cli');
  unmount();
});
