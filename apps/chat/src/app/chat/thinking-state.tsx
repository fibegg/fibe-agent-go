import { getThinkingLineKeys } from './thinking-copy';
import { useT } from '../i18n';

export function ThinkingState({
  lastUserMessage,
}: {
  lastUserMessage?: string | null;
}) {
  const t = useT();
  const lines = getThinkingLineKeys(lastUserMessage).map((key) => t(key));
  const line = lines[0] ?? t('chat.state.working');

  return (
    <div className="flex items-center gap-3 py-0.5">
      <div className="flex gap-1.5 shrink-0">
        <span
          className="size-2 rounded-full bg-primary animate-thinking-bounce"
          style={{ animationDelay: '0ms' }}
        />
        <span
          className="size-2 rounded-full bg-primary animate-thinking-bounce"
          style={{ animationDelay: '150ms' }}
        />
        <span
          className="size-2 rounded-full bg-primary animate-thinking-bounce"
          style={{ animationDelay: '300ms' }}
        />
      </div>
      <span className="text-sm text-muted-foreground">{line}</span>
    </div>
  );
}
