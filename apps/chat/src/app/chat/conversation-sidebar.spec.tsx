import { describe, it, expect, vi, afterEach } from 'vitest';
import { render, screen, fireEvent, waitFor } from '@testing-library/react';
import { apiRequest } from '../api-url';
import { I18nProvider } from '../i18n';
import { ConversationSidebar } from './conversation-sidebar';
import { useConversations } from './use-conversations';

vi.mock('../api-url', () => ({ apiRequest: vi.fn() }));

const conversations = [
  {
    id: 'default',
    title: 'Default',
    createdAt: new Date().toISOString(),
    lastMessageAt: new Date().toISOString(),
  },
];

const props = {
  conversations,
  activeId: 'default',
  loading: false,
  onSelect: vi.fn(),
  onCreate: vi.fn(),
  onRename: vi.fn(),
  onDelete: vi.fn(),
};

it('marks a conversation waiting for an answer without changing its title', () => {
  render(<I18nProvider><ConversationSidebar {...props} conversations={[{ ...conversations[0], waitingForInput: true }]} /></I18nProvider>);
  expect(screen.getByText('Waiting for you')).toBeTruthy();
  expect(screen.getByText('Default')).toBeTruthy();
});

function ConnectedSidebar() {
  const chat = useConversations();
  return (
    <ConversationSidebar
      {...props}
      conversations={chat.conversations}
      activeId={chat.activeId}
      loading={chat.loading}
      onDelete={chat.remove}
    />
  );
}

describe('ConversationSidebar', () => {
  afterEach(() => {
    vi.clearAllMocks();
    localStorage.clear();
    window.history.replaceState(null, '', '/');
  });

  it.each([
    ['Original', 'Enter', null],
    ['  Original  ', 'Enter', null],
    ['Remote', 'Enter', null],
    ['  ', 'Enter', null],
    ['Edited', 'Escape', null],
    ['  Edited  ', 'Enter', 'Edited'],
  ])('keeps a refreshed title unless the draft really changed (%s, %s)', (draft, key, expected) => {
    const row = { ...conversations[0], id: 'thread', title: 'Original' };
    const { rerender } = render(<ConversationSidebar {...props} conversations={[row]} />);
    fireEvent.click(screen.getByRole('button', { name: 'Rename' }));
    const input = screen.getByRole('textbox');
    if (draft !== row.title) fireEvent.change(input, { target: { value: draft } });
    const refreshed = { ...row, title: 'Remote', lastMessageAt: new Date().toISOString() };
    rerender(<ConversationSidebar {...props} conversations={[refreshed]} />);
    expect(screen.getByRole('textbox')).toBe(input);
    expect((input as HTMLInputElement).value).toBe(draft);
    fireEvent.keyDown(input, { key });
    expect(props.onRename.mock.calls).toEqual(expected ? [['thread', expected]] : []);
    expect(screen.queryByRole('textbox')).toBeNull();
    expect(screen.getByText('Remote')).toBeTruthy();

    // A deliberate later edit can restore the old name.
    props.onRename.mockClear();
    fireEvent.click(screen.getByRole('button', { name: 'Rename' }));
    const next = screen.getByDisplayValue('Remote');
    fireEvent.change(next, { target: { value: 'Original' } });
    fireEvent.keyDown(next, { key: 'Enter' });
    expect(props.onRename.mock.calls).toEqual([['thread', 'Original']]);
  });

  it('trims title search padding without changing the query or matching unrelated conversations', () => {
    const rows = [...conversations, { ...conversations[0], id: 'thread', title: 'Remote notes' }];
    render(<ConversationSidebar {...props} conversations={rows} />);
    fireEvent.click(screen.getByRole('button', { name: 'Search conversations' }));
    const search = screen.getByPlaceholderText('Search...');
    fireEvent.change(search, { target: { value: '  rEMote  ' } });
    expect((search as HTMLInputElement).value).toBe('  rEMote  ');
    expect(screen.getByText('Remote notes')).toBeTruthy();
    expect(screen.queryByText('Default')).toBeNull();
    fireEvent.change(search, { target: { value: '   ' } });
    expect(screen.getByText('Default')).toBeTruthy();
    expect(screen.getAllByRole('button', { name: 'Rename' })).toHaveLength(1);
  });

  it('renders collapsed header without the conversation list', () => {
    const onCollapsedChange = vi.fn();
    render(
      <ConversationSidebar
        {...props}
        collapsed
        onCollapsedChange={onCollapsedChange}
      />
    );

    expect(screen.getByText('Conversations')).toBeTruthy();
    expect(screen.queryByText('Default')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: /expand conversations/i }));
    expect(onCollapsedChange).toHaveBeenCalledWith(false);
  });

  it('uses i18n labels in the expanded sidebar', () => {
    localStorage.setItem('chat-locale', 'uk');
    render(
      <I18nProvider>
        <ConversationSidebar {...props} collapsed={false} />
      </I18nProvider>
    );

    expect(screen.getByText('Розмови')).toBeTruthy();
    expect(screen.queryByPlaceholderText('Пошук...')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Пошук розмов' }));
    expect(screen.getByPlaceholderText('Пошук...')).toBeTruthy();
    expect(screen.getByRole('button', { name: /нова розмова/i })).toBeTruthy();
  });

  it.each([
    { ok: false, outcome: 'keeps the active conversation and shows a localized alert' },
    { ok: true, outcome: 'returns to default and refreshes the list' },
  ])('$outcome when DELETE responds 200 with ok: $ok', async ({ ok }) => {
    const thread = { ...conversations[0], id: 'thread-1', title: 'Thread one' };
    localStorage.setItem('chat-locale', 'uk');
    window.history.replaceState(null, '', '/?c=thread-1');
    vi.mocked(apiRequest)
      .mockResolvedValueOnce(Response.json([...conversations, thread]))
      .mockResolvedValueOnce(Response.json({ ok }))
      .mockResolvedValue(Response.json(conversations));

    render(
      <I18nProvider>
        <ConnectedSidebar />
      </I18nProvider>,
    );
    await screen.findByText(thread.title);
    fireEvent.click(screen.getByRole('button', { name: 'Видалити' }));

    if (ok) {
      await waitFor(() => expect(screen.queryByText(thread.title)).toBeNull());
      expect(screen.queryByRole('alert')).toBeNull();
      expect(window.location.search).toBe('');
      expect(localStorage.getItem('fibe:activeConversationId')).toBe('default');
      expect(apiRequest).toHaveBeenLastCalledWith('/api/conversations');
      expect(apiRequest).toHaveBeenCalledTimes(3);
    } else {
      expect((await screen.findByRole('alert')).textContent).toBe(
        'Не вдалося видалити розмову. Спробуйте ще раз.',
      );
      expect(screen.getByText(thread.title)).toBeTruthy();
      expect(window.location.search).toBe('?c=thread-1');
      expect(localStorage.getItem('fibe:activeConversationId')).toBe(thread.id);
      expect(apiRequest).toHaveBeenCalledTimes(2);
    }
    expect(apiRequest).toHaveBeenNthCalledWith(2, '/api/conversations/thread-1', { method: 'DELETE' });
  });
});
