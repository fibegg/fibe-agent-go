import { translate } from '../i18n';
import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { apiRequest } from '../api-url';
import { API_PATHS } from '@shared/api-paths';
import { REFETCH_WHEN_EMPTY_MS } from '../layout-constants';

const POLL_INTERVAL_MS = 5000;

export interface PlaygroundEntryItem {
  path: string;
  name: string;
  type: 'file' | 'directory';
}

export interface PlaygroundTreeEntry {
  name: string;
  path: string;
  type: 'file' | 'directory';
  children?: PlaygroundTreeEntry[];
}

export interface PlaygroundStats {
  fileCount: number;
  totalLines: number;
  hasGitRepo: boolean;
}

const EMPTY_STATS: PlaygroundStats = {
  fileCount: 0,
  totalLines: 0,
  hasGitRepo: false,
};

async function loadStats(signal: AbortSignal): Promise<PlaygroundStats | null> {
  try {
    const res = await apiRequest(API_PATHS.PLAYGROUNDS_STATS, { signal });
    if (!res.ok) return null;
    const data = (await res.json()) as Partial<PlaygroundStats>;
    return {
      fileCount: data.fileCount ?? 0,
      totalLines: data.totalLines ?? 0,
      hasGitRepo: data.hasGitRepo === true,
    };
  } catch {
    return null;
  }
}

function flattenEntries(entries: PlaygroundTreeEntry[]): PlaygroundEntryItem[] {
  const out: PlaygroundEntryItem[] = [];
  for (const e of entries) {
    out.push({ path: e.path, name: e.name, type: e.type });
    if (e.type === 'directory' && e.children?.length) {
      out.push(...flattenEntries(e.children));
    }
  }
  return out;
}

function sortEntries(items: PlaygroundEntryItem[]): PlaygroundEntryItem[] {
  return [...items].sort((a, b) => {
    if (a.type !== b.type) return a.type === 'directory' ? -1 : 1;
    return a.path.localeCompare(b.path);
  });
}

export function usePlaygroundFiles(): {
  entries: PlaygroundEntryItem[];
  tree: PlaygroundTreeEntry[];
  loading: boolean;
  error: string | null;
  stats: PlaygroundStats;
  refetch: () => Promise<void>;
} {
  const [tree, setTree] = useState<PlaygroundTreeEntry[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [stats, setStats] = useState<PlaygroundStats>(EMPTY_STATS);
  const requestRef = useRef<AbortController | null>(null);

  const entries = useMemo(() => sortEntries(flattenEntries(tree)), [tree]);

  const refetch = useCallback(async () => {
    requestRef.current?.abort();
    const request = new AbortController();
    requestRef.current = request;
    const { signal } = request;
    setLoading(true);
    setError(null);
    try {
      const res = await apiRequest(API_PATHS.PLAYGROUNDS, { signal });
      if (signal.aborted) return;
      if (!res.ok && res.status !== 401) throw new Error(translate('playground.loadFailed'));
      const data = res.status === 401 ? [] : await res.json();
      if (signal.aborted) return;
      const next = Array.isArray(data) ? data : [];
      setTree(next);
      if (next.length === 0) {
        setStats(EMPTY_STATS);
      } else {
        // Keep statistics tied to this tree, without blocking the sidebar.
        void loadStats(signal).then((value) => {
          if (value && !signal.aborted) setStats(value);
        });
      }
    } catch (e) {
      // Keep the last tree on transient network failures.
      if (!signal.aborted) setError(e instanceof Error ? e.message : translate('fileEditor.failedLoad'));
    } finally {
      if (!signal.aborted) setLoading(false);
    }
  }, []);

  useEffect(() => {
    void refetch();
    return () => requestRef.current?.abort();
  }, [refetch]);

  useEffect(() => {
    if (loading) return;
    const delay = tree.length === 0 ? REFETCH_WHEN_EMPTY_MS : POLL_INTERVAL_MS;
    const id = setInterval(() => void refetch(), delay);
    return () => clearInterval(id);
  }, [tree.length, loading, refetch]);

  const refetchRef = useRef(refetch);
  refetchRef.current = refetch;
  useEffect(() => {
    const onVisibility = () => {
      if (document.visibilityState === 'visible') refetchRef.current();
    };
    document.addEventListener('visibilitychange', onVisibility);
    return () => document.removeEventListener('visibilitychange', onVisibility);
  }, []);

  return { entries, tree, loading, error, stats, refetch };
}
