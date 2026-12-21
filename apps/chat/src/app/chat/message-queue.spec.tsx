import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';
import { apiRequest } from '../api-url';
import { MessageQueue, reconcileQueue } from './message-queue';
import type { QueuedMessage } from './chat-state';

vi.mock('../api-url', () => ({ apiRequest: vi.fn() }));

const queue: QueuedMessage[] = [
  { id: 'a', messageId: 'm1', text: 'first', policy: 'queue', canSteer: true },
  { id: 'b', messageId: 'm2', text: 'second', policy: 'queue' },
];

describe('message queue', () => {
  it('updates and removes only matching message IDs, retaining drained messages and attachments', () => {
    const row = {
      role: 'user',
      body: 'same',
      created_at: 'today',
      imageUrls: ['photo'],
    };
    const messages = [
      { ...row, id: 'm1' },
      { ...row, id: 'm2' },
    ];
    const edited = reconcileQueue(messages, queue);
    expect(edited[0]).toMatchObject({
      body: 'first',
      queued: true,
      imageUrls: ['photo'],
    });
    expect(reconcileQueue(edited, [], 'm2')).toEqual([
      {
        ...row,
        id: 'm1',
        body: 'first',
        queued: false,
        queueStatus: undefined,
      },
    ]);
  });

  it('offers steering only for eligible turns and keeps the queue on failure', async () => {
    vi.mocked(apiRequest).mockResolvedValueOnce(
      Response.json({ updated: false }),
    );
    render(<MessageQueue conversationId="chat-a" queue={queue} />);
    fireEvent.click(screen.getByText('Queued (2)'));
    fireEvent.click(screen.getByRole('button', { name: 'Steer current run' }));
    expect(apiRequest).toHaveBeenCalledWith(
      '/api/conversations/chat-a/queue/a',
      expect.objectContaining({
        method: 'PATCH',
        body: JSON.stringify({ policy: 'steer' }),
      }),
    );
    await waitFor(() => expect(screen.getByRole('alert')).toBeTruthy());
    expect(screen.getByText('first')).toBeTruthy();
  });

  it('does not apply an open draft to a replacement or remotely edited row', () => {
    const { rerender } = render(
      <MessageQueue conversationId="default" queue={queue} />,
    );
    fireEvent.click(screen.getByText('Queued (2)'));
    fireEvent.click(screen.getAllByRole('button', { name: 'Edit message' })[0]);
    expect(screen.getByRole('textbox')).toBeTruthy();
    rerender(
      <MessageQueue
        conversationId="default"
        queue={[{ ...queue[0], text: 'edited elsewhere' }]}
      />,
    );
    expect(screen.queryByRole('textbox')).toBeNull();
    expect(screen.getByText('edited elsewhere')).toBeTruthy();
  });

  it('exposes reorder, edit, and remove inside the mobile overflow menu alongside Steer', async () => {
    vi.mocked(apiRequest).mockResolvedValueOnce(
      Response.json({ reordered: true }),
    );
    render(<MessageQueue conversationId="default" queue={queue} />);
    fireEvent.click(screen.getByText('Queued (2)'));

    const moreButtons = screen.getAllByRole('button', {
      name: 'More queue actions',
    });
    expect(moreButtons).toHaveLength(2);
    fireEvent.click(moreButtons[0]);
    expect(screen.getByRole('menu', { name: 'More queue actions' })).toBeTruthy();
    fireEvent.click(screen.getByRole('menuitem', { name: 'Move down' }));
    expect(apiRequest).toHaveBeenCalledWith(
      '/api/conversations/default/queue/reorder',
      expect.objectContaining({
        method: 'POST',
        body: JSON.stringify({ turnIds: ['b', 'a'] }),
      }),
    );
  });
});
