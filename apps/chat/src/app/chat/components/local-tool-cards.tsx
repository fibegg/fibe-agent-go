import { useCallback, useEffect, useRef, useState } from 'react';
import { Check, MessageSquare, AlertTriangle, X } from 'lucide-react';
import { useT } from '../../i18n';

export interface QuestionCardProps {
  questionId: string;
  question: string;
  placeholder?: string;
  suggestions?: string[];
  onAnswer: (questionId: string, answer: string) => void;
}

export function QuestionCard({
  questionId,
  question,
  placeholder,
  suggestions,
  onAnswer,
}: QuestionCardProps) {
  const t = useT();
  const [answer, setAnswer] = useState('');
  const [submitted, setSubmitted] = useState(false);
  const inputRef = useRef<HTMLTextAreaElement>(null);

  useEffect(() => {
    inputRef.current?.focus();
  }, []);

  const handleSubmit = useCallback(() => {
    if (!answer.trim() || submitted) return;
    setSubmitted(true);
    onAnswer(questionId, answer.trim());
  }, [answer, questionId, onAnswer, submitted]);

  const handleKeyDown = useCallback(
    (e: React.KeyboardEvent) => {
      if (e.key === 'Enter' && !e.shiftKey) {
        e.preventDefault();
        handleSubmit();
      }
    },
    [handleSubmit],
  );

  return (
    <div
      className="my-1 flex min-w-0"
      role="region"
      aria-label={t('localTools.question')}
      id={`question-card-${questionId}`}
    >
      <div className="min-w-0 flex-1 rounded-2xl border border-border bg-card px-4 py-3">
        <div className="mb-1.5 flex items-center gap-1.5 text-xs font-medium text-muted-foreground">
          <MessageSquare className="size-4 shrink-0" aria-hidden />
          {t('localTools.question')}
        </div>
        <div>
          <p className="text-sm font-medium text-foreground [overflow-wrap:anywhere] mb-2 leading-snug whitespace-pre-wrap">
            {question}
          </p>
          {submitted ? (
            <p className="text-xs text-muted-foreground italic flex items-center gap-1">
              <Check className="size-3" aria-hidden />
              {t('localTools.submitted')}
            </p>
          ) : (
            <div className="flex flex-col gap-2">
              {!!suggestions?.length && (
                <div className="flex flex-wrap gap-1.5">
                  {suggestions.map((reply) => (
                    <button
                      type="button"
                      key={reply}
                      aria-pressed={answer === reply}
                      className="max-w-full rounded-lg border border-border bg-background px-3 py-1.5 text-left text-sm text-foreground [overflow-wrap:anywhere] hover:bg-muted aria-pressed:border-primary aria-pressed:text-primary"
                      onClick={() => {
                        setAnswer(reply);
                        inputRef.current?.focus();
                      }}
                    >
                      {reply}
                    </button>
                  ))}
                </div>
              )}
              <textarea
                ref={inputRef}
                id={`question-input-${questionId}`}
                className="w-full rounded-lg border border-border bg-background px-3 py-2 text-base sm:text-sm text-foreground placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring resize-none"
                placeholder={placeholder ?? t('localTools.answerPlaceholder')}
                rows={2}
                value={answer}
                onChange={(e) => setAnswer(e.target.value)}
                onKeyDown={handleKeyDown}
                aria-label={t('localTools.yourAnswer')}
              />
              <button
                type="button"
                onClick={handleSubmit}
                disabled={!answer.trim()}
                className="self-end rounded-full px-4 py-2 text-sm font-medium bg-primary text-primary-foreground hover:opacity-90 disabled:opacity-40 disabled:cursor-not-allowed transition-colors focus-visible:outline focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-ring"
                aria-label={t('localTools.submitAnswer')}
              >
                {t('common.submit')}
              </button>
            </div>
          )}
        </div>
      </div>
    </div>
  );
}

export interface ConfirmCardProps {
  questionId: string;
  message: string;
  confirmLabel?: string;
  cancelLabel?: string;
  onConfirm: (questionId: string, confirmed: boolean) => void;
}

export function ConfirmCard({
  questionId,
  message,
  confirmLabel,
  cancelLabel,
  onConfirm,
}: ConfirmCardProps) {
  const t = useT();
  const yesLabel = confirmLabel ?? t('localTools.yes');
  const noLabel = cancelLabel ?? t('localTools.no');
  const [decided, setDecided] = useState<boolean | null>(null);

  const decide = useCallback(
    (confirmed: boolean) => {
      if (decided !== null) return;
      setDecided(confirmed);
      onConfirm(questionId, confirmed);
    },
    [decided, questionId, onConfirm],
  );

  return (
    <div
      className="my-1 flex min-w-0"
      role="region"
      aria-label={t('localTools.confirmation')}
      id={`confirm-card-${questionId}`}
    >
      <div className="min-w-0 flex-1 rounded-2xl border border-border bg-card px-4 py-3">
        <div className="mb-1.5 flex items-center gap-1.5 text-xs font-medium text-muted-foreground">
          <AlertTriangle className="size-4 shrink-0 text-warning" aria-hidden />
          {t('localTools.confirmation')}
        </div>
        <div>
          <p className="text-sm font-medium text-foreground [overflow-wrap:anywhere] mb-3 leading-snug whitespace-pre-wrap">
            {message}
          </p>
          {decided !== null ? (
            <p className="text-xs text-muted-foreground italic flex items-center gap-1">
              <Check className="size-3" aria-hidden />
              {decided ? yesLabel : noLabel}
            </p>
          ) : (
            <div className="flex flex-wrap gap-2">
              <button
                type="button"
                onClick={() => decide(true)}
                className="max-w-full rounded-full px-4 py-2 text-sm font-medium [overflow-wrap:anywhere] bg-destructive text-white hover:opacity-90 transition-colors focus-visible:outline focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-rose-400"
                aria-label={yesLabel}
              >
                {yesLabel}
              </button>
              <button
                type="button"
                onClick={() => decide(false)}
                className="max-w-full rounded-full px-4 py-2 text-sm font-medium [overflow-wrap:anywhere] border border-border bg-background text-foreground hover:bg-muted/60 transition-colors focus-visible:outline focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-ring"
                aria-label={noLabel}
              >
                {noLabel}
              </button>
            </div>
          )}
        </div>
      </div>
    </div>
  );
}

const LEVEL_STYLES: Record<string, string> = {
  info: 'bg-sky-500/15 border-sky-500/40 text-sky-300',
  success: 'bg-emerald-500/15 border-emerald-500/40 text-emerald-300',
  warning: 'bg-amber-500/15 border-amber-500/40 text-amber-300',
  error: 'bg-rose-500/15 border-rose-500/40 text-rose-300',
};

export interface NotifyToastProps {
  id: string;
  message: string;
  level?: string;
  onDismiss: (id: string) => void;
}

export function NotifyToast({
  id,
  message,
  level = 'info',
  onDismiss,
}: NotifyToastProps) {
  const t = useT();
  const style = LEVEL_STYLES[level] ?? LEVEL_STYLES['info'];

  useEffect(() => {
    const timer = setTimeout(() => onDismiss(id), 6000);
    return () => clearTimeout(timer);
  }, [id, onDismiss]);

  return (
    <div
      role="status"
      aria-live="polite"
      className={`flex items-start gap-2 rounded-xl border px-4 py-2.5 text-sm shadow-lg animate-in slide-in-from-bottom-2 fade-in duration-200 ${style}`}
      id={`notify-toast-${id}`}
    >
      <span className="flex-1 min-w-0 leading-snug">{message}</span>
      <button
        type="button"
        onClick={() => onDismiss(id)}
        className="flex-shrink-0 opacity-70 hover:opacity-100 transition-opacity"
        aria-label={t('localTools.dismissNotification')}
      >
        <X className="size-3.5" aria-hidden />
      </button>
    </div>
  );
}

export interface ToastItem {
  id: string;
  message: string;
  level: string;
}

export interface NotifyToastContainerProps {
  toasts: ToastItem[];
  onDismiss: (id: string) => void;
}

export function NotifyToastContainer({
  toasts,
  onDismiss,
}: NotifyToastContainerProps) {
  const t = useT();
  if (!toasts.length) return null;

  return (
    <div
      className="fixed bottom-[calc(8rem_+_var(--sab))] right-4 z-50 flex flex-col gap-2 w-80 max-w-[calc(100vw-2rem)]"
      aria-label={t('common.notifications')}
    >
      {toasts.map((t) => (
        <NotifyToast
          key={t.id}
          id={t.id}
          message={t.message}
          level={t.level}
          onDismiss={onDismiss}
        />
      ))}
    </div>
  );
}
