import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
import {
  CheckSquare,
  FileMinus,
  FilePlus,
  FileQuestion,
  FileText,
  GitCommitHorizontal,
  GitCompareArrows,
  GitPullRequest,
  Loader2 as SpinnerIcon,
  MessageSquarePlus,
  X,
  RefreshCw,
  Square,
  Upload,
} from 'lucide-react';
import { API_PATHS } from '@shared/api-paths';
import { apiRequest } from '../api-url';
import { useT, type TranslationKey } from '../i18n';
import { FileCheckpoints } from './file-checkpoints';
import { diffLines, type DiffComment } from './diff-comments';

interface ChangedFile {
  path: string;
  index: string;
  worktree: string;
}

interface DiffResult {
  fileCheckpoints?: boolean;
  files: ChangedFile[];
  diff: string;
  hasDiff: boolean;
  isGitRepo: boolean;
  branch?: string;
  upstream?: string | null;
  counts?: { staged: number; unstaged: number; untracked: number };
  repo?: LocalRepo;
  repos?: LocalRepo[];
}

interface LocalRepo {
  id?: string;
  service: string;
  repository?: string;
  branch?: string;
  link_path: string;
  target: string;
  repo_root: string;
}

function fileStatusInfo(index: string, worktree: string) {
  const combined = `${index}${worktree}`.replace(/ /g, '');
  if (combined.includes('?'))
    return {
      labelKey: 'diff.status.untracked' as const,
      color: 'text-amber-400',
      Icon: FileQuestion,
    };
  if (combined.includes('A'))
    return {
      labelKey: 'diff.status.added' as const,
      color: 'text-emerald-400',
      Icon: FilePlus,
    };
  if (combined.includes('D'))
    return {
      labelKey: 'diff.status.deleted' as const,
      color: 'text-red-400',
      Icon: FileMinus,
    };
  if (combined.includes('R'))
    return {
      labelKey: 'diff.status.renamed' as const,
      color: 'text-blue-400',
      Icon: FileText,
    };
  return {
    labelKey: 'diff.status.modified' as const,
    color: 'text-primary',
    Icon: FileText,
  };
}

function DiffLine({ line, idx }: { line: string; idx: number }) {
  if (line.startsWith('+++') || line.startsWith('---')) {
    return (
      <div key={idx} className="text-muted-foreground/80 font-medium">
        {line}
      </div>
    );
  }
  if (line.startsWith('@@')) {
    return (
      <div key={idx} className="text-cyan-400/70 mt-2 mb-0.5 text-[10px]">
        {line}
      </div>
    );
  }
  if (line.startsWith('diff ') || line.startsWith('index ')) {
    return (
      <div key={idx} className="text-muted-foreground/50 text-[10px] mt-3">
        {line}
      </div>
    );
  }
  if (line.startsWith('+')) {
    return (
      <div key={idx} className="bg-emerald-500/10 text-emerald-300">
        {line}
      </div>
    );
  }
  if (line.startsWith('-')) {
    return (
      <div key={idx} className="bg-red-500/10 text-red-300">
        {line}
      </div>
    );
  }
  return (
    <div key={idx} className="text-muted-foreground/70">
      {line}
    </div>
  );
}

function repoKey(repo: LocalRepo): string {
  return repo.id || repo.service || repo.repository || repo.repo_root;
}

function repoLabel(repo: LocalRepo): string {
  const base =
    repo.repository ||
    repo.service ||
    repo.id ||
    repo.repo_root.split('/').pop() ||
    repo.repo_root;
  return repo.branch ? `${base}:${repo.branch}` : base;
}

async function responseErrorMessage(res: Response): Promise<string> {
  const text = await res.text().catch(() => '');
  if (!text) return `HTTP ${res.status}`;
  try {
    const payload = JSON.parse(text) as { message?: unknown; error?: unknown };
    if (Array.isArray(payload.message)) return payload.message.join('\n');
    if (typeof payload.message === 'string' && payload.message.trim())
      return payload.message;
    if (typeof payload.error === 'string' && payload.error.trim())
      return payload.error;
  } catch {
    // Non-JSON error bodies are returned as plain text below.
  }
  return text;
}

const POLL_MS = 5000;

export function DiffPanel({
  conversationId,
  comments = [],
  onComments,
  onReview,
}: {
  conversationId?: string;
  comments?: DiffComment[];
  onComments?: (items: DiffComment[]) => void;
  onReview?: (message: string) => void;
}) {
  const t = useT();
  const [result, setResult] = useState<DiffResult | null>(null);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [busyAction, setBusyAction] = useState<'commit' | 'push' | 'pr' | null>(
    null,
  );
  const [operationResult, setOperationResult] = useState<{
    ok: boolean;
    message: string;
  } | null>(null);
  const [activeTab, setActiveTab] = useState<'changes' | 'checkpoints'>(
    'changes',
  );
  const selectionRepo = useRef<string | null>(null);
  const [selectedFiles, setSelectedFiles] = useState<Set<string>>(
    () => new Set(),
  );
  const [commitMessage, setCommitMessage] = useState('');
  const [repos, setRepos] = useState<LocalRepo[]>([]);
  const [reposLoaded, setReposLoaded] = useState(false);
  const [selectedRepo, setSelectedRepo] = useState('');
  const abortRef = useRef<AbortController | null>(null);

  const onlyRepo = repos.length === 1 ? repos[0] : undefined;
  const repoSelector = selectedRepo || (onlyRepo ? repoKey(onlyRepo) : '');

  // An operation may outlive this selection. Its callback must never
  // abort a newer Repository's read or display its result in another view.
  const currentRepo = useRef<string | null>(null);
  useLayoutEffect(() => {
    currentRepo.current = repoSelector;
    return () => {
      currentRepo.current = null;
      abortRef.current?.abort();
    };
  }, [repoSelector]);

  const fetchRepos = useCallback(async () => {
    setReposLoaded(false);
    try {
      const res = await apiRequest(API_PATHS.PLAYGROUNDS_REPOS);
      if (!res.ok) throw new Error(`HTTP ${res.status}`);
      const data = (await res.json()) as { repos?: LocalRepo[] };
      const nextRepos = data.repos ?? [];
      setRepos(nextRepos);
      setSelectedRepo((current) => {
        if (current && nextRepos.some((repo) => repoKey(repo) === current))
          return current;
        const nextOnlyRepo = nextRepos.length === 1 ? nextRepos[0] : undefined;
        return nextOnlyRepo ? repoKey(nextOnlyRepo) : '';
      });
    } catch {
      setRepos([]);
      setSelectedRepo('');
    } finally {
      setReposLoaded(true);
    }
  }, []);

  const fetchDiff = useCallback(async () => {
    if (!reposLoaded || currentRepo.current !== repoSelector) return;
    if (repos.length === 0) {
      setError(null);
      setResult({ files: [], diff: '', hasDiff: false, isGitRepo: false });
      setSelectedFiles(new Set());
      return;
    }
    if (repos.length > 1 && !repoSelector) {
      setError(null);
      setResult(null);
      setSelectedFiles(new Set());
      return;
    }
    abortRef.current?.abort();
    const ac = new AbortController();
    abortRef.current = ac;
    setLoading(true);
    setError(null);
    try {
      const path = repoSelector
        ? `${API_PATHS.PLAYGROUNDS_DIFF}?repo=${encodeURIComponent(repoSelector)}`
        : API_PATHS.PLAYGROUNDS_DIFF;
      const res = await apiRequest(path, { signal: ac.signal });
      if (!res.ok) throw new Error(`HTTP ${res.status}`);
      const data = (await res.json()) as DiffResult;
      if (ac.signal.aborted) return;
      setResult(data);
      const initialSelection = selectionRepo.current !== repoSelector;
      selectionRepo.current = data.files.length ? repoSelector : null;
      setSelectedFiles((current) => {
        const known = new Set(data.files.map((file) => file.path));
        const kept = new Set([...current].filter((file) => known.has(file)));
        return initialSelection ? known : kept;
      });
    } catch (e) {
      if (ac.signal.aborted || (e as Error).name === 'AbortError') return;
      setError(e instanceof Error ? e.message : t('diff.failedLoad'));
    } finally {
      if (!ac.signal.aborted) setLoading(false);
    }
  }, [repoSelector, repos.length, reposLoaded, t]);

  useEffect(() => {
    void fetchRepos();
  }, [fetchRepos]);

  useEffect(() => {
    void fetchDiff();
  }, [fetchDiff]);

  // Auto-refresh every 5 s while mounted (panel is open)
  useEffect(() => {
    const id = setInterval(() => {
      void fetchDiff();
    }, POLL_MS);
    return () => clearInterval(id);
  }, [fetchDiff]);

  // Auto-dismiss operation result after 4 s
  useEffect(() => {
    if (!operationResult) return;
    const id = setTimeout(() => setOperationResult(null), 4000);
    return () => clearTimeout(id);
  }, [operationResult]);

  const selected = useMemo(() => [...selectedFiles], [selectedFiles]);
  const canCommit =
    selected.length > 0 && commitMessage.trim().length > 0 && !busyAction;

  const toggleFile = useCallback((path: string) => {
    setSelectedFiles((current) => {
      const next = new Set(current);
      if (next.has(path)) next.delete(path);
      else next.add(path);
      return next;
    });
  }, []);

  const runGitAction = useCallback(
    async (
      action: 'commit' | 'push' | 'pr',
      request: () => Promise<Response>,
    ) => {
      setBusyAction(action);
      setOperationResult(null);
      try {
        const res = await request();
        if (!res.ok) {
          throw new Error(await responseErrorMessage(res));
        }
        const data = (await res.json()) as { message?: string };
        if (currentRepo.current !== repoSelector) return;
        setOperationResult({
          ok: true,
          message: data.message ?? t('diff.gitOperationSuccess'),
        });
        void fetchDiff();
      } catch (err) {
        if (currentRepo.current !== repoSelector) return;
        setOperationResult({
          ok: false,
          message:
            err instanceof Error ? err.message : t('diff.gitOperationFailed'),
        });
      } finally {
        setBusyAction(null);
      }
    },
    [fetchDiff, repoSelector, t],
  );

  const handleCommit = useCallback(
    () =>
      runGitAction('commit', async () => {
        const stageRes = await apiRequest('/api/playgrounds/git-stage', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            files: selected,
            confirm: true,
            repo: repoSelector,
          }),
        });
        if (!stageRes.ok) return stageRes;
        return apiRequest('/api/playgrounds/git-commit', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            message: commitMessage,
            files: selected,
            confirm: true,
            repo: repoSelector,
          }),
        });
      }),
    [commitMessage, repoSelector, runGitAction, selected],
  );

  const handlePush = useCallback(
    () =>
      runGitAction('push', () =>
        apiRequest('/api/playgrounds/git-push', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            confirm: true,
            branch: result?.branch,
            repo: repoSelector,
          }),
        }),
      ),
    [repoSelector, result?.branch, runGitAction],
  );

  const handleDraftPr = useCallback(
    () =>
      runGitAction('pr', () =>
        apiRequest('/api/playgrounds/git-pr', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ confirm: true, repo: repoSelector }),
        }),
      ),
    [repoSelector, runGitAction],
  );

  const repository = repos.find((repo) => repoKey(repo) === repoSelector);
  const label = repository ? repoLabel(repository) : repoSelector;
  const lines = useMemo(
    () =>
      diffLines(result?.diff ?? '').map(({ line, anchor }) => ({
        line,
        anchor,
        key: anchor
          ? JSON.stringify([repoSelector, result?.branch, anchor, line])
          : '',
      })),
    [result?.diff, result?.branch, repoSelector],
  );
  const byKey = new Map(comments.map((comment) => [comment.key, comment]));
  const visible = new Set(lines.map((row) => row.key));
  const other = comments.filter((c) => !visible.has(c.key));
  const ready = comments.filter((c) => c.text.trim());
  const location = (c: DiffComment) =>
    `${c.repository} · ${c.path}:${c.number}${c.side === 'old' ? ' (' + t('diff.removedLine') + ')' : ''}`;
  const editor = (comment: DiffComment) => (
    <div key={comment.key} className="sticky left-0 flex gap-1 py-1 font-sans">
      <textarea
        autoFocus={!comment.text}
        aria-label={t('diff.commentAt', { location: location(comment) })}
        placeholder={t('diff.writeComment')}
        className="min-w-0 flex-1 rounded-md border border-border bg-background px-2 py-1.5 text-sm text-foreground"
        value={comment.text}
        rows={2}
        onChange={(event) =>
          onComments?.(
            comments.map((c) =>
              c.key === comment.key ? { ...c, text: event.target.value } : c,
            ),
          )
        }
      />
      <button
        type="button"
        className="self-start rounded p-2 hover:bg-muted"
        aria-label={t('diff.removeComment')}
        onClick={() =>
          onComments?.(comments.filter((c) => c.key !== comment.key))
        }
      >
        <X className="size-4" aria-hidden />
      </button>
    </div>
  );

  const hasCheckpoints = Boolean(
    conversationId && repoSelector && result?.fileCheckpoints,
  );
  const effectiveTab = hasCheckpoints ? activeTab : 'changes';

  const countSummaryParts = useMemo(() => {
    if (!result?.counts) return [];
    const parts: string[] = [];
    if (result.counts.staged > 0)
      parts.push(t('diff.counts.staged', { count: result.counts.staged }));
    if (result.counts.unstaged > 0)
      parts.push(t('diff.counts.unstaged', { count: result.counts.unstaged }));
    if (result.counts.untracked > 0)
      parts.push(
        t('diff.counts.untracked', { count: result.counts.untracked }),
      );
    return parts;
  }, [result?.counts, t]);

  return (
    <div className="flex flex-col h-full min-h-0 bg-[#0d0d14] text-[13px] font-mono">
      {/* ── Sub-header ─────────────────────────────────────────────────── */}
      <div className="flex flex-wrap items-center justify-between gap-2 px-3 py-1.5 bg-[#0d0d14]/90 border-b border-primary/10 shrink-0">
        <div className="flex items-center gap-2 min-w-0">
          <GitCompareArrows
            className="size-3.5 text-primary shrink-0"
            aria-hidden
          />
          <span className="text-[10px] font-medium text-primary/70 tracking-wide truncate">
            {result?.branch
              ? `git · ${result.branch}`
              : repos.length > 1 && !repoSelector
                ? t('diff.selectRepo')
                : 'git diff HEAD'}
          </span>
          {result && (
            <span className="text-[10px] text-muted-foreground/60 truncate">
              · {t('diff.filesChanged', { count: result.files.length })}
              {countSummaryParts.length > 0
                ? ` · ${countSummaryParts.join(', ')}`
                : ''}
            </span>
          )}
        </div>
        <div className="flex items-center gap-1.5 sm:gap-2">
          {repos.length > 1 && (
            <select
              value={repoSelector}
              onChange={(event) => {
                abortRef.current?.abort();
                setLoading(false);
                setResult(null);
                setOperationResult(null);
                setSelectedRepo(event.currentTarget.value);
              }}
              className="max-w-40 rounded border border-primary/15 bg-black/20 px-1.5 py-0.5 text-[10px] text-foreground outline-none"
              aria-label={t('diff.repository')}
              title={t('diff.repository')}
            >
              <option value="">{t('diff.selectRepo')}</option>
              {repos.map((repo) => (
                <option key={repoKey(repo)} value={repoKey(repo)}>
                  {repoLabel(repo)}
                </option>
              ))}
            </select>
          )}
          {effectiveTab === 'changes' && result?.hasDiff && (
            <button
              type="button"
              onClick={() => {
                void handleCommit();
              }}
              disabled={!canCommit || loading}
              className="flex items-center gap-1 text-[10px] text-primary/80 hover:text-primary transition-colors disabled:opacity-40 shrink-0 rounded px-1.5 py-0.5 hover:bg-primary/10"
              aria-label={t('diff.commitSelected')}
              title={t('diff.commitSelected')}
            >
              {busyAction === 'commit' ? (
                <SpinnerIcon className="size-3 animate-spin" aria-hidden />
              ) : (
                <GitCommitHorizontal className="size-3" aria-hidden />
              )}
              <span>{t('diff.commit')}</span>
            </button>
          )}
          {effectiveTab === 'changes' && result?.branch && (
            <button
              type="button"
              onClick={() => {
                void handlePush();
              }}
              disabled={Boolean(busyAction) || loading}
              className="flex items-center gap-1 text-[10px] text-emerald-400/80 hover:text-emerald-300 transition-colors disabled:opacity-40 shrink-0 rounded px-1.5 py-0.5 hover:bg-emerald-500/10"
              aria-label={t('drawer.gitPush')}
              title={t('drawer.gitPush')}
            >
              {busyAction === 'push' ? (
                <SpinnerIcon className="size-3 animate-spin" aria-hidden />
              ) : (
                <Upload className="size-3" aria-hidden />
              )}
              <span>{t('diff.push')}</span>
            </button>
          )}
          {effectiveTab === 'changes' && result?.upstream && (
            <button
              type="button"
              onClick={() => {
                void handleDraftPr();
              }}
              disabled={Boolean(busyAction) || loading}
              className="flex items-center gap-1 text-[10px] text-blue-300/80 hover:text-blue-200 transition-colors disabled:opacity-40 shrink-0 rounded px-1.5 py-0.5 hover:bg-blue-500/10"
              aria-label={t('diff.createDraftPr')}
              title={t('diff.createDraftPr')}
            >
              {busyAction === 'pr' ? (
                <SpinnerIcon className="size-3 animate-spin" aria-hidden />
              ) : (
                <GitPullRequest className="size-3" aria-hidden />
              )}
              <span>{t('diff.pr')}</span>
            </button>
          )}
          {effectiveTab === 'changes' && (
            <button
              type="button"
              onClick={() => {
                void fetchDiff();
              }}
              disabled={loading}
              className="flex items-center gap-1 text-[10px] text-muted-foreground/60 hover:text-primary transition-colors disabled:opacity-40 shrink-0"
              aria-label={t('diff.refreshDiff')}
              title={t('diff.refresh')}
            >
              <RefreshCw
                className={`size-3 ${loading ? 'animate-spin' : ''}`}
                aria-hidden
              />
              <span className="hidden sm:inline">{t('diff.refresh')}</span>
            </button>
          )}
        </div>
      </div>

      {/* ── Changes / Checkpoints tabs ──────────────────────────────────── */}
      {hasCheckpoints && (
        <div
          className="flex shrink-0 items-center gap-1 border-b border-primary/10 bg-[#0d0d14] px-3 pt-1 font-sans"
          role="tablist"
          aria-label={t('drawer.playgroundDiff')}
        >
          <button
            type="button"
            role="tab"
            aria-selected={effectiveTab === 'changes'}
            onClick={() => setActiveTab('changes')}
            className={`relative px-2.5 py-1.5 text-xs font-medium transition-colors ${
              effectiveTab === 'changes'
                ? 'text-primary'
                : 'text-muted-foreground hover:text-foreground'
            }`}
          >
            {t('diff.tabChanges')}
            {result?.files.length ? (
              <span className="ml-1.5 rounded-full bg-primary/15 px-1.5 py-0.5 text-[10px] tabular-nums text-primary">
                {result.files.length}
              </span>
            ) : null}
            {effectiveTab === 'changes' && (
              <span className="absolute inset-x-1 bottom-0 h-0.5 rounded-full bg-primary" />
            )}
          </button>
          <button
            type="button"
            role="tab"
            aria-selected={effectiveTab === 'checkpoints'}
            onClick={() => setActiveTab('checkpoints')}
            className={`relative px-2.5 py-1.5 text-xs font-medium transition-colors ${
              effectiveTab === 'checkpoints'
                ? 'text-primary'
                : 'text-muted-foreground hover:text-foreground'
            }`}
          >
            {t('diff.tabCheckpoints')}
            {effectiveTab === 'checkpoints' && (
              <span className="absolute inset-x-1 bottom-0 h-0.5 rounded-full bg-primary" />
            )}
          </button>
        </div>
      )}

      {effectiveTab === 'checkpoints' &&
        conversationId &&
        repoSelector &&
        result?.fileCheckpoints && (
          <FileCheckpoints
            key={JSON.stringify([conversationId, repoSelector])}
            conversationId={conversationId}
            repo={repoSelector}
            mode="tab"
            onRestore={() => {
              void fetchDiff();
            }}
          />
        )}

      {/* ── Operation result toast ─────────────────────────────────────── */}
      {effectiveTab === 'changes' && operationResult && (
        <div
          className={`px-3 py-1.5 text-[11px] font-medium shrink-0 border-b border-primary/10 ${
            operationResult.ok
              ? 'bg-emerald-500/10 text-emerald-400'
              : 'bg-red-500/10 text-red-400'
          }`}
        >
          {operationResult.message}
        </div>
      )}

      {/* ── Not a git repo ──────────────────────────────────────────────── */}
      {effectiveTab === 'changes' && !loading && result && !result.isGitRepo && (
        <div className="flex-1 flex flex-col items-center justify-center gap-2 text-muted-foreground/50 px-6 text-center">
          <GitCompareArrows className="size-8 opacity-30" />
          <p className="text-xs">{t('diff.notGitRepo')}</p>
        </div>
      )}

      {/* ── Error ──────────────────────────────────────────────────────── */}
      {effectiveTab === 'changes' && error && (
        <div className="px-4 py-2 text-xs text-red-400 shrink-0">{error}</div>
      )}

      {effectiveTab === 'changes' && !loading && !error && repos.length > 1 && !repoSelector && (
        <div className="flex-1 flex flex-col items-center justify-center gap-2 text-muted-foreground/50 px-6 text-center">
          <GitCompareArrows className="size-8 opacity-30" />
          <p className="text-xs">{t('diff.selectRepoPrompt')}</p>
        </div>
      )}

      {/* ── No changes ─────────────────────────────────────────────────── */}
      {effectiveTab === 'changes' &&
        !loading &&
        !error &&
        !(repos.length > 1 && !repoSelector) &&
        result?.isGitRepo &&
        !result.hasDiff && (
          <div className="flex-1 flex flex-col items-center justify-center gap-2 text-muted-foreground/40 px-6 text-center">
            <GitCompareArrows className="size-8 opacity-20" />
            <p className="text-xs">{t('diff.noChanges')}</p>
          </div>
        )}

      {/* ── Changed files strip ─────────────────────────────────────────── */}
      {effectiveTab === 'changes' && result?.files && result.files.length > 0 && (
        <div className="shrink-0 border-b border-primary/10 bg-[#0d0d14]/80 px-3 py-1.5 flex flex-col gap-0.5 max-h-36 overflow-y-auto">
          <div className="flex items-center gap-2 pb-1">
            <input
              value={commitMessage}
              onChange={(event) => setCommitMessage(event.currentTarget.value)}
              placeholder={t('drawer.gitPushCommitMessage')}
              className="min-w-0 flex-1 rounded border border-primary/15 bg-black/20 px-2 py-1 text-[11px] text-foreground outline-none focus:border-primary/50"
            />
            <span className="text-[10px] text-muted-foreground/50 shrink-0">
              {t('diff.selectedFiles', { count: selectedFiles.size })}
            </span>
          </div>
          {result.files.map((f) => {
            const { labelKey, color, Icon } = fileStatusInfo(
              f.index,
              f.worktree,
            );
            const label = t(labelKey satisfies TranslationKey);
            const selected = selectedFiles.has(f.path);
            return (
              <button
                key={f.path}
                type="button"
                onClick={() => toggleFile(f.path)}
                className="flex items-center gap-2 min-w-0 rounded px-1 py-0.5 text-left hover:bg-primary/10"
                aria-pressed={selected}
              >
                {selected ? (
                  <CheckSquare
                    className="size-3 shrink-0 text-primary"
                    aria-hidden
                  />
                ) : (
                  <Square
                    className="size-3 shrink-0 text-muted-foreground/50"
                    aria-hidden
                  />
                )}
                <Icon className={`size-3 shrink-0 ${color}`} aria-hidden />
                <span
                  className="text-[11px] text-foreground/80 truncate min-w-0 flex-1"
                  title={f.path}
                >
                  {f.path}
                </span>
                {f.index && f.index !== ' ' && f.index !== '?' && (
                  <span className="text-[9px] font-medium uppercase tracking-wider text-emerald-300/80 shrink-0">
                    {t('diff.staged')}
                  </span>
                )}
                {f.worktree && f.worktree !== ' ' && (
                  <span className="text-[9px] font-medium uppercase tracking-wider text-amber-300/80 shrink-0">
                    {t('diff.unstaged')}
                  </span>
                )}
                <span
                  className={`text-[9px] font-medium uppercase tracking-wider shrink-0 ${color}`}
                >
                  {label}
                </span>
              </button>
            );
          })}
        </div>
      )}

      {/* ── Diff output ─────────────────────────────────────────────────── */}
      {effectiveTab === 'changes' && result?.diff && (
        <div className="flex-1 min-h-0 overflow-y-auto overflow-x-auto px-2 sm:px-3 py-2 leading-5 text-[12px] whitespace-pre">
          {lines.map(({ line, anchor, key }, idx) => {
            if (!anchor || !onComments)
              return <DiffLine key={idx} line={line} idx={idx} />;
            const comment = byKey.get(key);
            return (
              <div key={key} className="group/line">
                <div className="flex items-center">
                  <button
                    type="button"
                    className={`sticky left-0 z-[1] mr-1.5 inline-flex h-5 w-7 sm:w-9 shrink-0 items-center justify-end pr-1.5 tabular-nums bg-[#0d0d14] text-[10px] transition-colors hover:text-primary ${
                      comment
                        ? 'font-semibold text-primary'
                        : 'text-muted-foreground/60'
                    }`}
                    aria-label={t('diff.commentAt', {
                      location: location({
                        ...anchor,
                        repository: label,
                        key,
                        text: '',
                      }),
                    })}
                    title={t('diff.commentAt', {
                      location: location({
                        ...anchor,
                        repository: label,
                        key,
                        text: '',
                      }),
                    })}
                    onClick={(event) => {
                      if (!comment)
                        onComments([
                          ...comments,
                          { ...anchor, key, repository: label, text: '' },
                        ]);
                      else
                        event.currentTarget.parentElement?.nextElementSibling
                          ?.querySelector('textarea')
                          ?.focus();
                    }}
                  >
                    <span className="sm:group-hover/line:hidden">
                      {anchor.number}
                    </span>
                    <MessageSquarePlus
                      aria-hidden
                      className="hidden size-3 sm:group-hover/line:block"
                    />
                  </button>
                  <DiffLine line={line} idx={idx} />
                </div>
                {comment && editor(comment)}
              </div>
            );
          })}
        </div>
      )}
      {effectiveTab === 'changes' && onReview && comments.length > 0 && (
        <div className="max-h-[35%] shrink-0 space-y-1 overflow-y-auto border-t border-border p-2 font-sans text-xs">
          {other.map((c) => (
            <div key={c.key}>
              <p className="break-all">{location(c)}</p>
              {editor(c)}
            </div>
          ))}
          <button
            type="button"
            disabled={!ready.length}
            className="rounded-md bg-primary px-3 py-2 font-medium text-primary-foreground disabled:opacity-50"
            onClick={() =>
              onReview(
                [
                  t('diff.reviewTitle'),
                  ...ready.map((c) => `- ${location(c)} — ${c.text.trim()}`),
                ].join('\n'),
              )
            }
          >
            {t('diff.addToChat', { count: ready.length })}
          </button>
        </div>
      )}
    </div>
  );
}
