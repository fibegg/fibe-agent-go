import { translate } from '../i18n';
import { useCallback, useEffect, useMemo, useState, useRef } from 'react';
import { apiRequest } from '../api-url';
import { API_PATHS } from '@shared/api-paths';

export interface BrowseEntry {
  name: string;
  path: string;
  type: 'file' | 'directory' | 'symlink';
}

export function usePlaygroundSelector() {
  const [browsePath, setBrowsePath] = useState('');
  const [entries, setEntries] = useState<BrowseEntry[]>([]);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [currentLink, setCurrentLink] = useState<string | null>(null);
  const [linking, setLinking] = useState(false);
  const [unlinking, setUnlinking] = useState(false);
  const [pathHistory, setPathHistory] = useState<string[]>([]);
  const autoMountedRef = useRef(false);
  const manualUnlinkedRef = useRef(false);
  const linkRequest = useRef(0);
  const browseRequest = useRef(0);
  // Both pickers can act before React has rendered their disabled controls.
  const changingLink = useRef(false);

  useEffect(() => () => {
    ++linkRequest.current;
    ++browseRequest.current;
  }, []);

  const fetchEntries = useCallback(async (path: string) => {
    const request = ++browseRequest.current;
    setLoading(true);
    setError(null);
    try {
      const url = path
        ? `${API_PATHS.PLAYGROUNDS_BROWSE}?path=${encodeURIComponent(path)}`
        : API_PATHS.PLAYGROUNDS_BROWSE;
      const res = await apiRequest(url);
      if (!res.ok) throw new Error(res.status === 404 ? translate('playground.pathNotFound') : translate('playground.browseFailed'));
      const data = (await res.json()) as BrowseEntry[];
      if (request !== browseRequest.current) return;
      setEntries(Array.isArray(data) ? data : []);
      setBrowsePath(path);
    } catch (e) {
      if (request !== browseRequest.current) return;
      setEntries([]);
      setError(e instanceof Error ? e.message : translate('fileEditor.failedLoad'));
    } finally {
      if (request === browseRequest.current) setLoading(false);
    }
  }, []);

  const fetchCurrentLink = useCallback(async () => {
    if (changingLink.current) return;
    const request = ++linkRequest.current;
    try {
      const res = await apiRequest(API_PATHS.PLAYGROUNDS_CURRENT);
      if (!res.ok) return;
      const data = (await res.json()) as { current?: unknown };
      if (request !== linkRequest.current) return;
      const link = data?.current;
      // Only a confirmed null permits auto-mounting. Keep the last known
      // selection on failed, malformed, or superseded lookups.
      if (link !== null && (typeof link !== 'string' || !link.trim())) return;
      setCurrentLink(link);
      if (link) manualUnlinkedRef.current = false;
      return link;
    } catch { return; }
  }, []);

  const browseTo = useCallback((path: string) => {
    setPathHistory((prev) => [...prev, browsePath]);
    void fetchEntries(path);
  }, [browsePath, fetchEntries]);

  const goBack = useCallback(() => {
    setPathHistory((prev) => {
      if (prev.length === 0) return prev;
      const next = prev.slice(0, -1);
      void fetchEntries(prev[prev.length - 1]);
      return next;
    });
  }, [fetchEntries]);

  const goToRoot = useCallback(() => {
    setPathHistory([]);
    void fetchEntries('');
  }, [fetchEntries]);

  const linkPlayground = useCallback(async (path: string): Promise<boolean> => {
    if (changingLink.current) return false;
    changingLink.current = true;
    ++linkRequest.current;
    setLinking(true);
    setError(null);
    try {
      const res = await apiRequest(API_PATHS.PLAYGROUNDS_LINK, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ path }),
      });
      if (!res.ok) {
        setError(res.status === 404 ? translate('playground.targetNotFound') : translate('playground.linkError'));
        return false;
      }
      manualUnlinkedRef.current = false;
      setCurrentLink(path);
      return true;
    } catch (e) {
      setError(e instanceof Error ? e.message : translate('playground.linkFailed'));
      return false;
    } finally {
      changingLink.current = false;
      setLinking(false);
    }
  }, []);

  const smartMount = useCallback(async (): Promise<boolean> => {
    if (changingLink.current) return false;
    changingLink.current = true;
    const request = ++linkRequest.current;
    setLinking(true);
    setError(null);
    try {
      let targetPath = browsePath;

      if (!targetPath) {
        const res = await apiRequest(API_PATHS.PLAYGROUNDS_BROWSE);
        if (!res.ok) throw new Error(translate('playground.mountLoadFailed'));
        const rootEntries = (await res.json()) as BrowseEntry[];
        const firstDir = rootEntries.find(e => e.type === 'directory' || e.type === 'symlink');
        if (!firstDir) {
          setError(translate('playground.noneAvailable'));
          return false;
        }
        targetPath = firstDir.path;
      }

      if (request !== linkRequest.current) return false;
      const linkRes = await apiRequest(API_PATHS.PLAYGROUNDS_LINK, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ path: targetPath }),
      });

      if (!linkRes.ok) {
        throw new Error(translate('playground.mountTargetFailed'));
      }

      manualUnlinkedRef.current = false;
      setCurrentLink(targetPath);
      void fetchEntries(browsePath);
      return true;
    } catch (e) {
      setError(e instanceof Error ? e.message : translate('playground.mountFailed'));
      return false;
    } finally {
      changingLink.current = false;
      setLinking(false);
    }
  }, [browsePath, fetchEntries]);

  const unlinkPlayground = useCallback(async (): Promise<boolean> => {
    if (changingLink.current) return false;
    changingLink.current = true;
    ++linkRequest.current;
    setUnlinking(true);
    setError(null);
    try {
      const res = await apiRequest(API_PATHS.PLAYGROUNDS_UNLINK, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ confirm: true }),
      });
      if (!res.ok) {
        setError(translate('playground.unlinkFailed'));
        return false;
      }
      manualUnlinkedRef.current = true;
      setCurrentLink(null);
      void fetchEntries(browsePath);
      return true;
    } catch (e) {
      setError(e instanceof Error ? e.message : translate('playground.unlinkFailed'));
      return false;
    } finally {
      changingLink.current = false;
      setUnlinking(false);
    }
  }, [browsePath, fetchEntries]);

  const open = useCallback(async () => {
    void fetchEntries('');
    const link = await fetchCurrentLink();
    if (link === null && !manualUnlinkedRef.current && !autoMountedRef.current) {
      autoMountedRef.current = true;
      void smartMount();
    }
  }, [fetchEntries, fetchCurrentLink, smartMount]);

  const canGoBack = pathHistory.length > 0;
  const breadcrumbs = useMemo(
    () => (browsePath ? browsePath.split('/').filter(Boolean) : []),
    [browsePath],
  );

  return {
    browsePath,
    entries,
    loading,
    error,
    currentLink,
    linking,
    unlinking,
    canGoBack,
    breadcrumbs,
    browseTo,
    goBack,
    goToRoot,
    linkPlayground,
    unlinkPlayground,
    smartMount,
    refreshCurrentLink: fetchCurrentLink,
    open,
  };
}
