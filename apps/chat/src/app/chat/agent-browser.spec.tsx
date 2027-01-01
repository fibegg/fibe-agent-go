import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
} from '@testing-library/react';
import { apiRequest } from '../api-url';
import { useAgentBrowser } from './agent-browser';

vi.mock('../api-url', () => ({
  apiRequest: vi.fn(),
  buildApiUrl: (path: string) => path,
  getAuthTokenForRequest: () => 'test',
}));

function Chat({ id = 'default' }: { id?: string }) {
  const { button, panel } = useAgentBrowser(id, true);
  return (
    <>
      {button}
      {panel}
    </>
  );
}
const request = vi.mocked(apiRequest);
const reply = (data: object, status = 200) =>
  new Response(JSON.stringify(data), { status });
const button = (name: string) => screen.findByRole('button', { name });

describe('Agent browser', () => {
  beforeEach(() => {
    request.mockReset();
  });
  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
  });

  it('checks status without starting and requires explicit confirmation to clear', async () => {
    request.mockImplementation(async () =>
      reply({ phase: 'off', revision: 'one' }),
    );
    render(<Chat />);
    fireEvent.click(await button('Agent browser'));
    fireEvent.click(await button('Clear browser data'));
    expect(request).toHaveBeenCalledTimes(1);
    expect(request).toHaveBeenCalledWith('/api/browser?conversationId=default');
    fireEvent.click(await button('Erase data'));
    await waitFor(() =>
      expect(request).toHaveBeenCalledWith(
        '/api/browser/clear-data',
        expect.objectContaining({
          method: 'POST',
          body: JSON.stringify({
            conversationId: 'default',
            revision: 'one',
            confirm: true,
          }),
        }),
      ),
    );
  });

  it('does not open a stream until Take control, and hiding never returns control', async () => {
    let phase = 'waiting';
    request.mockImplementation(async (path, options) => {
      if (path.endsWith('/control')) {
        expect(JSON.parse(String(options?.body)).action).toEqual('take');
        phase = 'human';
      }
      if (path.endsWith('/admissions')) return reply({ ticket: 'once' });
      return reply({
        phase,
        revision: phase,
        reason: 'Enter the confirmation on the site',
      });
    });
    const submit = vi
      .spyOn(HTMLFormElement.prototype, 'submit')
      .mockImplementation(function (this: HTMLFormElement) {
        expect(this.method).toBe('post');
        expect(this.action).toMatch(/\/browser\/admit$/);
        expect(this.target).toBe(
          screen
            .getByTitle('Agent browser', { selector: 'iframe' })
            .getAttribute('name'),
        );
        expect(new FormData(this).get('ticket')).toBe('once');
      });
    render(<Chat />);
    expect(
      await screen.findByText('Enter the confirmation on the site'),
    ).toBeTruthy();
    expect(submit).not.toHaveBeenCalled();
    fireEvent.click(await button('Take control'));
    await waitFor(() => expect(submit).toHaveBeenCalledOnce());
    fireEvent.click(await button('Hide browser'));
    expect(document.querySelector('iframe')).toBeNull();
    expect(await button('Reopen')).toBeTruthy();
    expect(
      request.mock.calls.filter(([p]) => p.endsWith('/control')),
    ).toHaveLength(1);
  });

  it('discards the previous conversation and hides unavailable controls', async () => {
    request.mockImplementation(async (path) =>
      path.endsWith('first')
        ? reply({
            phase: 'waiting',
            revision: 'one',
            reason: 'First conversation only',
          })
        : reply({}, 404),
    );
    const view = render(<Chat id="first" />);
    expect(await screen.findByText('First conversation only')).toBeTruthy();
    view.rerender(<Chat id="second" />);
    expect(screen.queryByText('First conversation only')).toBeNull();
    await waitFor(() =>
      expect(request).toHaveBeenCalledWith(
        '/api/browser?conversationId=second',
      ),
    );
    expect(screen.queryByRole('button', { name: 'Agent browser' })).toBeNull();
  });
});
