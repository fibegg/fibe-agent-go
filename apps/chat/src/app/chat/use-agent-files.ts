import { translate } from '../i18n';
import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { apiRequest } from '../api-url';
import { API_PATHS } from '@shared/api-paths';
import { REFETCH_WHEN_EMPTY_MS } from '../layout-constants';

const POLL_INTERVAL_MS = 5000;

export interface AgentFileEntry {
  name: string;
  path: string;
  type: 'file' | 'directory';
  children?: AgentFileEntry[];
}

function flattenEntries(entries: AgentFileEntry[]): AgentFileEntry[] {
  const out: AgentFileEntry[] = [];
  for (const e of entries) {
    out.push(e);
    if (e.type === 'directory' && e.children?.length) {
      out.push(...flattenEntries(e.children));
    }
  }
  return out;
}

export function useAgentFiles(conversationId = 'default'): {
  tree: AgentFileEntry[];
  loading: boolean;
  hasFiles: boolean;
  workspaceAvailable: boolean;
  stats: { fileCount: number; totalLines: number };
  error: string | null;
  refetch: () => Promise<void>;
} {
  const [tree, setTree] = useState<AgentFileEntry[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [stats, setStats] = useState<{ fileCount: number; totalLines: number }>(
    { fileCount: 0, totalLines: 0 },
  );
  const [workspaceAvailable, setWorkspaceAvailable] = useState(false);

  const treeRequest = useRef<AbortController | null>(null);
  const statsRequest = useRef<AbortController | null>(null);
  const hasFiles = useMemo(() => flattenEntries(tree).length > 0, [tree]);

  useEffect(() => {
    setTree([]);
    setStats({ fileCount: 0, totalLines: 0 });
    setWorkspaceAvailable(false);
    setError(null);
    return () => {
      treeRequest.current?.abort();
      statsRequest.current?.abort();
    };
  }, [conversationId]);

  const refetch = useCallback(async () => {
    treeRequest.current?.abort();
    const request = new AbortController();
    treeRequest.current = request;
    setLoading(true);
    setError(null);
    try {
      const res = await apiRequest(
        `${API_PATHS.AGENT_FILES}?conversationId=${encodeURIComponent(conversationId)}`,
        { signal: request.signal },
      );
      if (request.signal.aborted) return;
      if (res.status === 401) {
        setTree([]);
        return;
      }
      if (!res.ok) throw new Error(translate('fileEditor.agentFilesFailed'));
      const data = (await res.json()) as AgentFileEntry[];
      if (request.signal.aborted) return;
      setTree(Array.isArray(data) ? data : []);
    } catch (e) {
      if (request.signal.aborted) return;
      // Don't clear tree on random network errors so the sidebar doesn't collapse
      setError(e instanceof Error ? e.message : translate('fileEditor.failedLoad'));
    } finally {
      if (!request.signal.aborted) setLoading(false);
    }
  }, [conversationId]);

  useEffect(() => {
    void refetch();
  }, [refetch]);

  useEffect(() => {
    if (tree.length > 0 || loading) return;
    const id = setInterval(() => void refetch(), REFETCH_WHEN_EMPTY_MS);
    return () => clearInterval(id);
  }, [tree.length, loading, refetch]);

  useEffect(() => {
    if (tree.length === 0) return;
    const id = setInterval(() => void refetch(), POLL_INTERVAL_MS);
    return () => clearInterval(id);
  }, [tree.length, refetch]);

  const fetchStats = useCallback(async () => {
    statsRequest.current?.abort();
    const request = new AbortController();
    statsRequest.current = request;
    try {
      const res = await apiRequest(
        `${API_PATHS.AGENT_FILES_STATS}?conversationId=${encodeURIComponent(conversationId)}`,
        { signal: request.signal },
      );
      if (res.ok) {
        const data = (await res.json()) as {
          fileCount: number;
          totalLines: number;
          workspaceAvailable?: boolean;
        };
        if (request.signal.aborted) return;
        setStats({ fileCount: data.fileCount, totalLines: data.totalLines });
        setWorkspaceAvailable(data.workspaceAvailable === true);
      }
    } catch {
      /* ignore */
    }
  }, [conversationId]);

  useEffect(() => {
    void fetchStats();
  }, [fetchStats]);

  useEffect(() => {
    if (tree.length === 0) return;
    void fetchStats();
  }, [tree, fetchStats]);

  const refetchRef = useRef(refetch);
  refetchRef.current = refetch;
  useEffect(() => {
    const onVisibility = () => {
      if (document.visibilityState === 'visible') refetchRef.current();
    };
    document.addEventListener('visibilitychange', onVisibility);
    return () => document.removeEventListener('visibilitychange', onVisibility);
  }, []);

  return { tree, loading, hasFiles, workspaceAvailable, stats, error, refetch };
}
