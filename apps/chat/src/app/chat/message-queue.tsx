import { useState } from 'react';
import {
  ArrowDown,
  ArrowUp,
  Check,
  ChevronDown,
  CornerDownRight,
  ListOrdered,
  Paperclip,
  Pencil,
  Trash2,
  X,
} from 'lucide-react';
import { apiRequest } from '../api-url';
import { useT, type TranslationKey } from '../i18n';
import type { QueuedMessage } from './chat-state';
import type { ChatListItem } from './message-list';

export function reconcileQueue(
  messages: ChatListItem[],
  queue: QueuedMessage[],
  removedMessageId?: string,
): ChatListItem[] {
  const turns = new Map(queue.map((turn) => [turn.messageId, turn]));
  return messages.flatMap<ChatListItem>((message) => {
    if ('kind' in message || message.role !== 'user' || !message.id)
      return [message];
    if (message.id === removedMessageId) return [];
    const turn = turns.get(message.id);
    if (turn)
      return [
        { ...message, body: turn.text, queued: true, queueStatus: 'queued' },
      ];
    if (message.queued)
      return [{ ...message, queued: false, queueStatus: undefined }];
    return [message];
  });
}

type Action = { id: string; type: 'edit' | 'remove'; original: string };

export function MessageQueue({
  conversationId,
  queue,
}: {
  conversationId: string;
  queue: QueuedMessage[];
}) {
  const t = useT();
  const [action, setAction] = useState<Action>();
  const [draft, setDraft] = useState('');
  const [saving, setSaving] = useState(false);
  const [failed, setFailed] = useState(false);
  const base = `/api/conversations/${encodeURIComponent(conversationId)}/queue/`;
  const hasIds = queue.every((turn) => !!turn.id);

  // The socket owns the displayed order. REST acknowledges the mutation only.
  async function change(
    id: string,
    method: 'DELETE' | 'PATCH' | 'POST',
    body?: object,
  ) {
    setSaving(true);
    setFailed(false);
    try {
      const result = await apiRequest(base + encodeURIComponent(id), {
        method,
        ...(body
          ? {
              headers: { 'Content-Type': 'application/json' },
              body: JSON.stringify(body),
            }
          : {}),
      });
      const field =
        method === 'POST'
          ? 'reordered'
          : method === 'DELETE'
            ? 'removed'
            : 'updated';
      if (!result.ok || (await result.json())[field] !== true)
        throw new Error();
      setAction(undefined);
    } catch {
      setFailed(true);
    } finally {
      setSaving(false);
    }
  }

  function move(index: number, offset: number) {
    const turnIds = queue.map((turn) => turn.id);
    const target = index + offset;
    [turnIds[index], turnIds[target]] = [turnIds[target], turnIds[index]];
    void change('reorder', 'POST', { turnIds });
  }

  function button(
    label: TranslationKey,
    Icon: typeof Check,
    click: () => void,
    disabled = false,
  ) {
    return (
      <button
        type="button"
        aria-label={t(label)}
        title={t(label)}
        className="grid size-8 shrink-0 place-items-center rounded-md text-muted-foreground hover:bg-muted hover:text-foreground disabled:opacity-30"
        disabled={saving || disabled}
        onClick={click}
      >
        <Icon className="size-4" aria-hidden />
      </button>
    );
  }

  return (
    <details className="group/queue shrink-0 border-t border-border text-xs">
      <summary className="flex cursor-pointer list-none items-center gap-2 px-3 py-2 text-muted-foreground hover:text-foreground sm:px-4 md:px-6">
        <ListOrdered className="size-4" aria-hidden />
        <span className="font-medium">
          {t('queue.title', { count: queue.length })}
        </span>
        <ChevronDown
          className="size-3.5 group-open/queue:rotate-180"
          aria-hidden
        />
      </summary>
      <ol className="max-h-[25dvh] divide-y divide-border overflow-y-auto px-3 pb-1 sm:px-4 md:px-6">
        {queue.map((turn, index) => {
          const selected =
            action?.id === turn.id && action?.original === turn.text;
          const editing = selected && action.type === 'edit';
          const removing = selected && action.type === 'remove';
          const cancel = () => {
            setAction(undefined);
            setFailed(false);
          };
          const start = (type: Action['type']) => {
            setDraft(turn.text);
            setAction({ id: turn.id, original: turn.text, type });
            setFailed(false);
          };
          return (
            <li key={turn.id ?? index} className="flex items-center gap-1 py-1">
              <span className="w-5 shrink-0 text-muted-foreground tabular-nums">
                {index + 1}
              </span>
              {!!(
                turn.imageUrls?.length || turn.attachmentFilenames?.length
              ) && (
                <Paperclip
                  aria-label={t('queue.attachment')}
                  className="size-3.5 shrink-0"
                />
              )}
              {editing ? (
                <textarea
                  autoFocus
                  aria-label={t('queue.edit')}
                  rows={2}
                  value={draft}
                  disabled={saving}
                  className="min-w-0 flex-1 resize-y rounded-md border border-border bg-background px-2 py-1 text-base sm:text-sm"
                  onKeyDown={(e) => {
                    if (e.key === 'Escape') cancel();
                  }}
                  onChange={(e) => setDraft(e.target.value)}
                />
              ) : (
                <span className="min-w-0 flex-1 truncate" title={turn.text}>
                  {turn.text ||
                    turn.attachmentFilenames?.[0] ||
                    t('queue.attachment')}
                </span>
              )}
              {turn.id &&
                (editing || removing ? (
                  <>
                    {button('common.cancel', X, cancel)}
                    {editing ? (
                      button(
                        'queue.save',
                        Check,
                        () =>
                          void change(turn.id, 'PATCH', { text: draft.trim() }),
                        !draft.trim() || draft.trim() === turn.text,
                      )
                    ) : (
                      <button
                        type="button"
                        className="rounded px-2 py-1.5 font-medium text-destructive hover:bg-muted"
                        disabled={saving}
                        onClick={() => void change(turn.id, 'DELETE')}
                      >
                        {t('queue.remove')}
                      </button>
                    )}
                  </>
                ) : (
                  <>
                    {turn.canSteer &&
                      button(
                        'queue.steer',
                        CornerDownRight,
                        () =>
                          void change(turn.id, 'PATCH', { policy: 'steer' }),
                      )}
                    {hasIds && queue.length > 1 && (
                      <>
                        {button(
                          'queue.up',
                          ArrowUp,
                          () => move(index, -1),
                          index === 0,
                        )}
                        {button(
                          'queue.down',
                          ArrowDown,
                          () => move(index, 1),
                          index === queue.length - 1,
                        )}
                      </>
                    )}
                    {button('queue.edit', Pencil, () => start('edit'))}
                    {button('queue.remove', Trash2, () => start('remove'))}
                  </>
                ))}
            </li>
          );
        })}
      </ol>
      {failed && (
        <p role="alert" className="px-3 pb-2 text-destructive">
          {t('queue.error')}
        </p>
      )}
    </details>
  );
}
