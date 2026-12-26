import { useState } from 'react';
import type { FormQuestion } from '@shared/types';
import { useT } from '../../i18n';

export function QuestionForm({
  id,
  revision = 0,
  questions,
  onAnswer,
}: {
  id: string;
  revision?: number;
  questions: FormQuestion[];
  onAnswer: (answers: string[][] | null) => void;
}) {
  const t = useT();
  const [picked, setPicked] = useState<string[][]>(() =>
    questions.map(() => []),
  );
  const [custom, setCustom] = useState<string[]>(() => questions.map(() => ''));
  // A fresh pending snapshot or invalid-answer response allows a retry.
  // Keep the choices and block duplicate submissions until then.
  const [sentRevision, setSentRevision] = useState<number | null>(null);
  const sent = sentRevision === revision;
  const answers = picked.map((row, i) => [
    ...new Set([...row, custom[i].trim()].filter(Boolean)),
  ]);
  const send = (values: string[][] | null) => {
    if (sent) return;
    setSentRevision(revision);
    onAnswer(values);
  };
  return (
    <form
      id={'question-card-' + id}
      aria-label={t('localTools.question')}
      className="my-1 space-y-3 rounded-2xl border border-border bg-card p-3 text-sm"
      onSubmit={(event) => {
        event.preventDefault();
        if (answers.every((row) => row.length)) send(answers);
      }}
    >
      {questions.map((q, i) => (
        <fieldset key={q.id} className="min-w-0 space-y-2" disabled={sent}>
          <legend className="w-full font-medium [overflow-wrap:anywhere]">
            {q.header && (
              <span className="block text-xs text-muted-foreground">
                {q.header}
              </span>
            )}
            {q.prompt}
          </legend>
          {q.multiSelect && (
            <p className="text-xs text-muted-foreground">{t('form.many')}</p>
          )}
          <div className="flex flex-wrap gap-1.5">
            {q.options.map((option) => (
              <label
                key={option.label}
                className="flex max-w-full cursor-pointer items-start gap-2 rounded-lg border border-border px-3 py-2 has-[:checked]:border-primary has-[:checked]:bg-primary/10"
              >
                <input
                  type={q.multiSelect ? 'checkbox' : 'radio'}
                  name={id + '-' + i}
                  className="mt-1 shrink-0 accent-primary"
                  checked={picked[i].includes(option.label)}
                  onChange={(event) => {
                    const next = event.target.checked
                      ? [...(q.multiSelect ? picked[i] : []), option.label]
                      : picked[i].filter((value) => value !== option.label);
                    setPicked((rows) =>
                      rows.map((row, j) => (i === j ? next : row)),
                    );
                    if (!q.multiSelect)
                      setCustom((rows) =>
                        rows.map((row, j) => (i === j ? '' : row)),
                      );
                  }}
                />
                <span className="min-w-0 [overflow-wrap:anywhere]">
                  {option.label}
                  {option.description && (
                    <span className="block text-xs text-muted-foreground">
                      {option.description}
                    </span>
                  )}
                </span>
              </label>
            ))}
          </div>
          {q.allowCustomText && (
            <input
              className="w-full rounded-md border border-border bg-background px-3 py-2 text-base sm:text-sm"
              aria-label={q.prompt}
              maxLength={8000}
              value={custom[i]}
              placeholder={t(
                q.options.length
                  ? 'form.other'
                  : 'localTools.answerPlaceholder',
              )}
              onChange={(event) => {
                const value = event.target.value;
                setCustom((rows) =>
                  rows.map((row, j) => (i === j ? value : row)),
                );
                if (!q.multiSelect)
                  setPicked((rows) =>
                    rows.map((row, j) => (i === j ? [] : row)),
                  );
              }}
            />
          )}
        </fieldset>
      ))}
      <div className="flex flex-wrap items-center justify-end gap-3">
        <button
          type="button"
          className="text-muted-foreground"
          disabled={sent}
          onClick={() => send(null)}
        >
          {t('form.skip')}
        </button>
        <button
          className="rounded-full bg-primary px-4 py-2 text-primary-foreground disabled:opacity-50"
          disabled={sent || answers.some((row) => !row.length)}
        >
          {t('localTools.submitAnswer')}
        </button>
      </div>
    </form>
  );
}
