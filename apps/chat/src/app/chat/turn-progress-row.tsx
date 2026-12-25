import {
  Check,
  ChevronDown,
  Circle,
  CircleAlert,
  Loader2,
  Search,
  Terminal,
  FileText,
  Wrench,
} from 'lucide-react';
import type { ToolActivity, TurnProgress } from '@shared/types';
import { formatSessionDurationMs } from '../agent-thinking-utils';
import { useT } from '../i18n';

export function TurnProgressRow({
  progress,
  live,
  elapsedMs = 0,
}: {
  progress: TurnProgress;
  live: boolean;
  elapsedMs?: number;
}) {
  const t = useT();
  const { plan, tools } = progress;
  if (!plan.length && !tools.length) return null;
  const done = plan.filter((s) => s.status === 'completed').length;
  const current = plan.find((s) => s.status === 'in_progress');
  const recent = [...tools].reverse();
  const last =
    (live && recent.find((tool) => tool.status === 'running')) || recent[0];
  const title = plan.length
    ? t('progress.plan', { done, total: plan.length })
    : t('progress.tools');
  const toolLabel = (tool: ToolActivity) => {
    if (tool.command) return tool.command;
    if (tool.query) return t('progress.search', { query: tool.query });
    if (tool.path) return tool.path;
    if (tool.role || tool.name === 'collabAgentToolCall') {
      return [t('progress.subAgent'), tool.role, tool.model]
        .filter(Boolean)
        .join(' · ');
    }
    return tool.name;
  };
  const summary = live ? current?.text || (last && toolLabel(last)) : '';
  const failures = tools.filter((tool) => tool.status === 'failed').length;
  return (
    <details className="group/progress mx-auto w-full max-w-[760px] min-w-0 shrink-0 rounded-xl text-[13px] open:bg-muted/40">
      <summary className="flex cursor-pointer list-none items-center gap-2 rounded-xl px-2 py-2 text-muted-foreground hover:bg-muted/60 sm:px-3">
        <ChevronDown
          className="size-3.5 shrink-0 transition-transform group-open/progress:rotate-180"
          aria-hidden
        />
        {live && (
          <span className="relative flex size-2 shrink-0" aria-hidden>
            <span className="absolute inline-flex size-full rounded-full bg-primary/60 motion-safe:animate-ping" />
            <span className="relative inline-flex size-2 rounded-full bg-primary" />
          </span>
        )}
        <span className="shrink-0 font-medium text-foreground">{title}</span>
        <span className="min-w-0 flex-1 truncate">{summary}</span>
        {live && elapsedMs > 0 && (
          <span
            className="shrink-0 font-mono text-[11px] tabular-nums text-muted-foreground"
            title={t('chat.input.workingTime')}
          >
            {formatSessionDurationMs(elapsedMs)}
          </span>
        )}
        {failures > 0 && (
          <span className="shrink-0 text-destructive">
            {t('progress.failedCount', { count: failures })}
          </span>
        )}
      </summary>
      <div
        data-progress-scroll=""
        className="max-h-[26dvh] sm:max-h-[30dvh] space-y-3 overflow-y-auto px-4 pb-3"
      >
        {plan.length > 0 && (
          <ol className="space-y-1.5">
            {plan.map((step, index) => {
              const active = step.status === 'in_progress' && live;
              const Icon =
                step.status === 'completed' ? Check : active ? Loader2 : Circle;
              return (
                <li
                  key={index}
                  className={`flex items-start gap-2 ${active ? 'font-medium text-foreground' : 'text-muted-foreground'}`}
                >
                  <Icon
                    className={`size-3.5 shrink-0 ${active ? 'motion-safe:animate-spin text-primary' : ''}`}
                    aria-hidden
                  />
                  <span className="sr-only">
                    {t(
                      `progress.${step.status === 'in_progress' && !live ? 'unfinished' : step.status}`,
                    )}{' '}
                  </span>
                  <span
                    className={
                      step.status === 'cancelled'
                        ? 'line-through break-all'
                        : '[overflow-wrap:anywhere]'
                    }
                  >
                    {step.text}
                  </span>
                </li>
              );
            })}
          </ol>
        )}
        {tools.length > 0 && (
          <div>
            {plan.length > 0 && (
              <h4 className="mb-1 font-medium">{t('progress.tools')}</h4>
            )}
            <ul className="divide-y divide-border/50">
              {recent.map((tool) => {
                const Icon =
                  tool.status === 'failed'
                    ? CircleAlert
                    : tool.command
                      ? Terminal
                      : tool.query
                        ? Search
                        : tool.path
                          ? FileText
                          : Wrench;
                const status =
                  tool.status === 'running' && !live
                    ? 'unfinished'
                    : tool.status;
                const label = toolLabel(tool);
                const row = (
                  <>
                    <Icon className="size-3.5 shrink-0" aria-hidden />
                    <span className="min-w-0 flex-1 text-foreground [overflow-wrap:anywhere]">
                      {label}
                    </span>
                    {tool.durationMs != null && (
                      <span className="tabular-nums">
                        {t('progress.duration', {
                          ms: Math.round(tool.durationMs),
                        })}
                      </span>
                    )}
                    <span
                      className={status === 'failed' ? 'text-destructive' : ''}
                    >
                      {t(`progress.${status}`)}
                    </span>
                  </>
                );
                const classes =
                  'flex items-center gap-2 py-2 text-muted-foreground';
                return (
                  <li key={tool.id} className={tool.parentId ? 'pl-4' : ''}>
                    {tool.output ||
                    tool.command ||
                    tool.query ||
                    tool.path ||
                    tool.exitCode != null ? (
                      <details
                        className="group/tool"
                        onToggle={({ currentTarget }) => {
                          if (!currentTarget.open) return;
                          // Reveal expanded output inside the tool panel only. Scrolling the
                          // whole page can hide the composer in an embedded chat.
                          const panel = currentTarget.closest(
                            '[data-progress-scroll]',
                          );
                          if (!panel) return;
                          const row = currentTarget.getBoundingClientRect();
                          const frame = panel.getBoundingClientRect();
                          if (
                            row.bottom > frame.bottom ||
                            row.top < frame.top
                          ) {
                            panel.scrollTop += row.top - frame.top;
                          }
                        }}
                      >
                        <summary
                          className={classes + ' cursor-pointer list-none'}
                        >
                          {row}
                          <ChevronDown
                            className="size-3 shrink-0 group-open/tool:rotate-180"
                            aria-hidden
                          />
                        </summary>
                        <pre className="max-h-44 overflow-auto whitespace-pre-wrap rounded-lg border border-border bg-background p-3 font-mono text-xs leading-relaxed [overflow-wrap:anywhere]">
                          {label}
                          {tool.query && tool.path && '\n' + tool.path}
                          {tool.diff &&
                            tool.diff.split('\n').map((line, i) => (
                              <span
                                key={i}
                                className={
                                  line.startsWith('+')
                                    ? 'text-emerald-600 dark:text-emerald-400'
                                    : line.startsWith('-')
                                      ? 'text-destructive'
                                      : ''
                                }
                              >
                                {'\n' + line}
                              </span>
                            ))}
                          {tool.output && '\n' + tool.output}
                          {tool.exitCode != null &&
                            '\n' + t('progress.exit', { code: tool.exitCode })}
                        </pre>
                      </details>
                    ) : (
                      <div className={classes}>{row}</div>
                    )}
                  </li>
                );
              })}
            </ul>
          </div>
        )}
      </div>
    </details>
  );
}
