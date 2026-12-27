import { Command, Search, Settings, X } from 'lucide-react';
import {
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type ReactNode,
} from 'react';
import { API_PATHS } from '@shared/api-paths';
import { apiRequest } from '../api-url';
import {
  PANEL_HEADER_MIN_HEIGHT_PX,
  REFETCH_WHEN_EMPTY_MS,
} from '../layout-constants';
import { SidebarToggle } from '../sidebar-toggle';
import {
  BUTTON_ICON_ACCENT,
  BUTTON_ICON_ACCENT_SM,
  BUTTON_ICON_MUTED,
  CLEAR_BUTTON_POSITION,
  INPUT_SEARCH,
  SEARCH_ICON_POSITION,
  SEARCH_ROW_WRAPPER,
} from '../ui-classes';
import { TreeNode } from './file-explorer-tree-node';
import type { PlaygroundEntry } from './file-explorer-types';
import {
  flattenTree,
  flattenFiles,
  diffTrees,
  filterTreeByQuery,
  findEntryByPath,
  getDirPathsAtDepth,
  mergeAnimatingRemoved,
  withEntrySource,
  withInheritedGitStatus,
  type FileAnimationType,
} from './file-explorer-tree-utils';
import { useVirtualizer } from '@tanstack/react-virtual';
import { FileDetailsDialog } from './file-viewer-panel';
import {
  FileExplorerTabs,
  type FileTab,
  type TabStats,
} from './file-explorer-tabs';
import { useWorkspaceDrop } from './use-workspace-drop';
import { DragDropOverlay } from '../chat/drag-drop-overlay';
import { useT, translate } from '../i18n';
import { FileIcon } from '../file-icon';
import {
  normalizePlaygroundServices,
  type PlaygroundPreviewService,
} from '../playground-preview/playground-services';

export type { PlaygroundEntry } from './file-explorer-types';


const isControlledTree = (
  t: PlaygroundEntry[] | null | undefined,
): t is PlaygroundEntry[] => Array.isArray(t);

export function FileExplorer({
  collapsed,
  onSettingsClick,
  onClose,
  onToggleCollapse,
  onFileSelect,
  selectedPath: selectedPathProp,
  selectedSource: selectedSourceProp,
  refreshTrigger,
  tree: treeProp,
  agentTree: agentTreeProp,
  activeTab,
  onTabChange,
  agentFileApiPath,
  agentFileUploadApiPath,
  agentWorkspaceAvailable,
  playgroundStats,
  agentStats,
  dirtyPaths: dirtyPathsProp,
  onDirtyChange: onDirtyChangeProp,
  onPlaygroundUploaded,
  onAgentUploaded,
  agentProviderLabel,
  currentModel,
  playgroundSelector,
  playgroundServices,
  onServicePreview,
  showRightBorder = true,
}: {
  collapsed?: boolean;
  onSettingsClick?: () => void;
  onClose?: () => void;
  onToggleCollapse?: () => void;
  onFileSelect?: (entry: PlaygroundEntry) => void;
  selectedPath?: string | null;
  selectedSource?: FileTab;
  refreshTrigger?: number;
  tree?: PlaygroundEntry[] | null;
  agentTree?: PlaygroundEntry[] | null;
  activeTab?: FileTab;
  onTabChange?: (tab: FileTab) => void;
  agentFileApiPath?: string;
  agentFileUploadApiPath?: string;
  agentWorkspaceAvailable?: boolean;
  playgroundStats?: TabStats;
  agentStats?: TabStats;
  dirtyPaths?: Set<string>;
  onDirtyChange?: (path: string, isDirty: boolean) => void;
  onPlaygroundUploaded?: () => void;
  onAgentUploaded?: () => void;
  agentProviderLabel?: string;
  currentModel?: string;
  playgroundSelector?: ReactNode;
  playgroundServices?: PlaygroundPreviewService[];
  onServicePreview?: (service: PlaygroundPreviewService) => void;
  showRightBorder?: boolean;
} = {}) {
  const t = useT();
  const [internalTree, setInternalTree] = useState<PlaygroundEntry[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [expanded, setExpanded] = useState<Set<string>>(() => new Set());
  const [searchQuery, setSearchQuery] = useState('');
  const [searchOpen, setSearchOpen] = useState(false);
  const searchInputRef = useRef<HTMLInputElement>(null);
  const [quickOpen, setQuickOpen] = useState(false);
  const [quickQuery, setQuickQuery] = useState('');
  const [quickSelectedIndex, setQuickSelectedIndex] = useState(0);
  const [selectedFileLocal, setSelectedFileLocal] =
    useState<PlaygroundEntry | null>(null);
  const [animation, setAnimation] = useState<{
    tab: FileTab;
    previous: PlaygroundEntry[];
    paths: Map<string, FileAnimationType>;
  } | null>(null);
  const [dirtyPaths, setDirtyPaths] = useState<Set<string>>(new Set());
  const prevTreeRef = useRef<{ tab: FileTab; tree: PlaygroundEntry[] } | null>(
    null,
  );

  const controlled = isControlledTree(treeProp);
  const controlledAgent = isControlledTree(agentTreeProp);
  const titleLabel = agentProviderLabel?.trim() || t('fileExplorer.title');
  const showSearchBar = searchOpen || searchQuery.length > 0;
  const toggleSearch = useCallback(() => {
    if (searchOpen || searchQuery.length > 0) {
      setSearchOpen(false);
      setSearchQuery('');
    } else {
      setSearchOpen(true);
      window.setTimeout(() => searchInputRef.current?.focus(), 0);
    }
  }, [searchOpen, searchQuery.length]);
  const playgroundTree = controlled ? treeProp : internalTree;
  const agentTree = controlledAgent ? agentTreeProp : [];
  const loadingState = controlled ? false : loading;
  const hasAgentWorkspace =
    agentWorkspaceAvailable === true || agentTree.length > 0;
  const playgroundTreeWithMeta = useMemo(
    () => withInheritedGitStatus(withEntrySource(playgroundTree, 'playground')),
    [playgroundTree],
  );
  const agentTreeWithMeta = useMemo(
    () => withInheritedGitStatus(withEntrySource(agentTree, 'agent')),
    [agentTree],
  );

  const showTabs = playgroundTree.length > 0 && hasAgentWorkspace;
  const effectiveTab: FileTab =
    showTabs && activeTab
      ? activeTab
      : hasAgentWorkspace && playgroundTree.length === 0
        ? 'agent'
        : 'playground';
  const activeTree =
    effectiveTab === 'agent' ? agentTreeWithMeta : playgroundTreeWithMeta;
  const globalTree = useMemo(() => {
    const roots: PlaygroundEntry[] = [];
    if (playgroundTreeWithMeta.length > 0) {
      roots.push({
        name: t('fileExplorer.playgroundTab'),
        path: '__global__/playground',
        type: 'directory',
        source: 'playground',
        children: playgroundTreeWithMeta,
      });
    }
    if (agentTreeWithMeta.length > 0) {
      roots.push({
        name: t('fileExplorer.aiTab'),
        path: '__global__/agent',
        type: 'directory',
        source: 'agent',
        children: agentTreeWithMeta,
      });
    }
    return withInheritedGitStatus(roots);
  }, [agentTreeWithMeta, playgroundTreeWithMeta, t]);
  const isGlobalSearch = searchQuery.trim().length > 0 && globalTree.length > 1;
  const tree = isGlobalSearch ? globalTree : activeTree;
  const agentFileContentApiPath = useMemo(() => {
    const raw = agentFileApiPath || API_PATHS.AGENT_FILES_FILE;
    if (raw.startsWith('/api/')) return raw;

    const normalized = raw.replace(/^\/+/, '');
    return normalized.startsWith('api/')
      ? `/${normalized}`
      : `/api/${normalized}`;
  }, [agentFileApiPath]);
  const agentFileRawApiPath = useMemo(() => {
    const raw = agentFileContentApiPath.replace(
      API_PATHS.AGENT_FILES_FILE,
      API_PATHS.AGENT_FILES_FILE_RAW,
    );
    return raw === agentFileContentApiPath
      ? API_PATHS.AGENT_FILES_FILE_RAW
      : raw;
  }, [agentFileContentApiPath]);

  // Global search can open a file from the workspace outside the active tab.
  const selectedSource =
    selectedSourceProp ??
    (selectedPathProp === undefined ? selectedFileLocal?.source : undefined) ??
    effectiveTab;
  const selectedFile =
    selectedPathProp !== undefined
      ? findEntryByPath(
          selectedSource === 'agent'
            ? agentTreeWithMeta
            : playgroundTreeWithMeta,
          selectedPathProp ?? '',
        )
      : selectedFileLocal;

  const [playgroundUrls, setPlaygroundUrls] = useState<string[]>([]);
  const displayServices = useMemo(
    () =>
      playgroundServices ?? normalizePlaygroundServices(playgroundUrls, 'cli'),
    [playgroundServices, playgroundUrls],
  );

  const fetchUrls = useCallback(async (signal?: AbortSignal) => {
    try {
      const urlsRes = await apiRequest('/api/playgrounds/urls', {
        signal,
      }).catch(() => null);
      if (urlsRes?.ok) {
        const urlData = await urlsRes.json();
        setPlaygroundUrls(Array.isArray(urlData.urls) ? urlData.urls : []);
      }
    } catch {
      // Playground URLs are optional; the file tree still works without them.
    }
  }, []);

  const refetch = useCallback(async (signal?: AbortSignal) => {
    setLoading(true);
    try {
      const res = await apiRequest(API_PATHS.PLAYGROUNDS, { signal });

      if (res.status === 401) {
        setInternalTree([]);
        return;
      }
      if (!res.ok) throw new Error(translate('playground.loadFailed'));
      const data = (await res.json()) as PlaygroundEntry[];
      const list = Array.isArray(data) ? data : [];
      setInternalTree(list);
      setError(null);
      if (list.length > 0) {
        setExpanded((prev) => new Set(getDirPathsAtDepth(list, 0)));
      }
    } catch (e) {
      if ((e as Error).name === 'AbortError') return;
      setInternalTree([]);
      setError(e instanceof Error ? e.message : translate('fileEditor.failedLoad'));
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    if (controlled) return;
    const ac = new AbortController();
    void refetch(ac.signal);
    return () => ac.abort();
  }, [controlled, refetch]);

  useEffect(() => {
    void fetchUrls();
  }, [fetchUrls, playgroundTree]);

  useEffect(() => {
    if (controlled || refreshTrigger === undefined) return;
    void refetch();
    void fetchUrls();
  }, [controlled, refreshTrigger, refetch, fetchUrls]);

  useEffect(() => {
    if (controlled || internalTree.length > 0 || loading) return;
    const id = setInterval(() => {
      void refetch();
      void fetchUrls();
    }, REFETCH_WHEN_EMPTY_MS);
    return () => clearInterval(id);
  }, [controlled, internalTree.length, loading, refetch, fetchUrls]);

  const refetchRef = useRef(refetch);
  const fetchUrlsRef = useRef(fetchUrls);
  refetchRef.current = refetch;
  fetchUrlsRef.current = fetchUrls;
  useEffect(() => {
    if (controlled) return;
    const onVisibility = () => {
      if (document.visibilityState === 'visible') {
        refetchRef.current();
        fetchUrlsRef.current();
      }
    };
    document.addEventListener('visibilitychange', onVisibility);
    return () => document.removeEventListener('visibilitychange', onVisibility);
  }, [controlled]);

  const hasSetInitialExpand = useRef(false);
  useEffect(() => {
    if (!controlled || !treeProp?.length || hasSetInitialExpand.current) return;
    hasSetInitialExpand.current = true;
    setExpanded(new Set(getDirPathsAtDepth(treeProp, 0)));
  }, [controlled, treeProp]);

  useEffect(() => {
    const prev = prevTreeRef.current;
    prevTreeRef.current = { tab: effectiveTab, tree: activeTree };
    if (prev?.tab !== effectiveTab || !activeTree.length) {
      setAnimation(null);
      return;
    }
    if (!prev.tree.length) return;
    const diff = diffTrees(prev.tree, activeTree);
    if (diff.size === 0) return;
    setAnimation({ tab: effectiveTab, previous: prev.tree, paths: diff });

    setExpanded((currentExpanded) => {
      let changed = false;
      const nextExpanded = new Set(currentExpanded);
      for (const [p, type] of diff.entries()) {
        if (type === 'added' || type === 'modified') {
          const parts = p.split('/');
          let currentPath = '';
          for (let i = 0; i < parts.length - 1; i++) {
            currentPath = currentPath ? `${currentPath}/${parts[i]}` : parts[i];
            if (!nextExpanded.has(currentPath)) {
              nextExpanded.add(currentPath);
              changed = true;
            }
          }
        }
      }
      return changed ? nextExpanded : currentExpanded;
    });
  }, [activeTree, effectiveTab]);

  // Equal refreshes replace the tree array without changing the animation deadline.
  useEffect(() => {
    if (!animation) return;
    const timer = setTimeout(() => setAnimation(null), 600);
    return () => clearTimeout(timer);
  }, [animation]);

  useEffect(() => {
    if (!isGlobalSearch) return;
    setExpanded((currentExpanded) => {
      let changed = false;
      const nextExpanded = new Set(currentExpanded);
      for (const entry of globalTree) {
        if (!nextExpanded.has(entry.path)) {
          nextExpanded.add(entry.path);
          changed = true;
        }
      }
      return changed ? nextExpanded : currentExpanded;
    });
  }, [globalTree, isGlobalSearch]);

  const handleToggle = useCallback((path: string) => {
    setExpanded((prev) => {
      const next = new Set(prev);
      if (next.has(path)) next.delete(path);
      else next.add(path);
      return next;
    });
  }, []);

  const handleFileClick = useCallback(
    (entry: PlaygroundEntry) => {
      if (entry.type !== 'file') return;
      const source = entry.source ?? effectiveTab;
      if (onFileSelect) {
        onFileSelect({ ...entry, source });
      } else {
        setSelectedFileLocal({ ...entry, source });
      }
    },
    [effectiveTab, onFileSelect],
  );

  const handleDirtyChange = useCallback(
    (path: string, isDirty: boolean) => {
      setDirtyPaths((prev) => {
        const next = new Set(prev);
        if (isDirty) next.add(path);
        else next.delete(path);
        return next;
      });
      onDirtyChangeProp?.(path, isDirty);
    },
    [onDirtyChangeProp],
  );

  const effectiveDirtyPaths =
    dirtyPathsProp && dirtyPathsProp.size > 0
      ? new Set([...dirtyPaths, ...dirtyPathsProp])
      : dirtyPaths;

  const visibleAnimation =
    !isGlobalSearch && animation?.tab === effectiveTab ? animation : null;
  const displayTree = useMemo(() => {
    if (!visibleAnimation) return tree;
    const { previous, paths } = visibleAnimation;
    return mergeAnimatingRemoved(previous, tree, paths);
  }, [tree, visibleAnimation]);

  const filteredTree = useMemo(
    () => filterTreeByQuery(displayTree, searchQuery),
    [displayTree, searchQuery],
  );
  const flatTree = useMemo(
    () => flattenTree(filteredTree, expanded),
    [filteredTree, expanded],
  );
  const quickFiles = useMemo(
    () => flattenFiles([...playgroundTreeWithMeta, ...agentTreeWithMeta]),
    [agentTreeWithMeta, playgroundTreeWithMeta],
  );
  const quickResults = useMemo(() => {
    const query = quickQuery.trim().toLowerCase();
    const scored = quickFiles
      .map((item, index) => {
        const name = item.entry.name.toLowerCase();
        const path = item.entry.path.toLowerCase();
        if (!query) return { item, index, score: 3 };
        if (name === query) return { item, index, score: 0 };
        if (name.startsWith(query)) return { item, index, score: 1 };
        if (path.includes(query) || name.includes(query))
          return { item, index, score: 2 };
        return null;
      })
      .filter(
        (
          item,
        ): item is {
          item: (typeof quickFiles)[number];
          index: number;
          score: number;
        } => item != null,
      );

    return scored
      .sort(
        (a, b) =>
          a.score - b.score ||
          a.item.entry.path.length - b.item.entry.path.length ||
          a.index - b.index,
      )
      .slice(0, 80)
      .map(({ item }) => item);
  }, [quickFiles, quickQuery]);
  const quickInputRef = useRef<HTMLInputElement>(null);

  const playgroundDrop = useWorkspaceDrop({
    uploadUrl: API_PATHS.PLAYGROUNDS_UPLOAD,
    onUploaded: onPlaygroundUploaded,
    disabled: effectiveTab !== 'playground',
  });
  const agentDrop = useWorkspaceDrop({
    uploadUrl: agentFileUploadApiPath ?? API_PATHS.AGENT_FILES_UPLOAD,
    onUploaded: onAgentUploaded,
    disabled: effectiveTab !== 'agent',
  });
  const activeDrop = effectiveTab === 'agent' ? agentDrop : playgroundDrop;
  const dropLabel =
    effectiveTab === 'agent'
      ? t('fileExplorer.dropAgent')
      : t('fileExplorer.dropPlayground');

  const parentRef = useRef<HTMLDivElement>(null);
  const virtualizer = useVirtualizer({
    count: flatTree.length,
    getScrollElement: () => parentRef.current,
    estimateSize: () => 28, // 28px height per TreeNode
    overscan: 10,
  });

  const openFileEntry =
    !onFileSelect && selectedFile !== null && selectedFile.type === 'file'
      ? selectedFile
      : null;

  const openQuickOpen = useCallback(() => {
    if (quickFiles.length === 0) return;
    setQuickOpen(true);
    setQuickQuery('');
    setQuickSelectedIndex(0);
  }, [quickFiles.length]);

  const closeQuickOpen = useCallback(() => {
    setQuickOpen(false);
    setQuickQuery('');
    setQuickSelectedIndex(0);
  }, []);

  const selectQuickFile = useCallback(
    (entry: PlaygroundEntry) => {
      handleFileClick(entry);
      closeQuickOpen();
    },
    [closeQuickOpen, handleFileClick],
  );

  useEffect(() => {
    if (!quickOpen) return;
    const id = window.setTimeout(() => quickInputRef.current?.focus(), 0);
    return () => window.clearTimeout(id);
  }, [quickOpen]);

  useEffect(() => {
    setQuickSelectedIndex(0);
  }, [quickQuery]);

  useEffect(() => {
    const handler = (event: KeyboardEvent) => {
      const key = event.key.toLowerCase();
      if ((event.metaKey || event.ctrlKey) && (key === 'p' || key === 'k')) {
        event.preventDefault();
        openQuickOpen();
      }
    };
    window.addEventListener('keydown', handler);
    return () => window.removeEventListener('keydown', handler);
  }, [openQuickOpen]);

  const rightDividerClass = showRightBorder ? 'border-r border-border/50' : '';

  const collapsedContent = (
    <div
      className={`flex min-h-0 w-full flex-1 flex-col items-center bg-card pt-3 pb-4 ${rightDividerClass}`}
    >
      <div className="flex flex-col items-center gap-3">
        {playgroundSelector}
        <button
          type="button"
          className={`${BUTTON_ICON_ACCENT} size-9`}
          title={t('fileExplorer.settings')}
          aria-label={t('fileExplorer.settings')}
          onClick={onSettingsClick}
        >
          <Settings className="size-4" />
        </button>
      </div>
    </div>
  );

  const expandedContent = (
    <div
      className={`min-h-0 flex w-full flex-1 flex-col bg-card ${rightDividerClass}`}
    >
      <div
        className="border-b border-border/50 bg-card shrink-0 px-3 pb-1.5"
        style={{
          minHeight: PANEL_HEADER_MIN_HEIGHT_PX,
          paddingTop: 'max(0.375rem, var(--sat))',
        }}
      >
        <div className="flex h-10 items-center justify-between gap-2">
          <div className="flex items-center gap-2 min-w-0">
            <h2
              className="font-semibold text-xs sm:text-sm text-foreground truncate"
              title={titleLabel}
            >
              {titleLabel}
            </h2>
          </div>
          <div className="flex items-center gap-0.5 shrink-0">
            {playgroundSelector && (
              <div className="shrink-0">{playgroundSelector}</div>
            )}
            <button
              type="button"
              className={`${BUTTON_ICON_ACCENT_SM} ${showSearchBar ? 'bg-primary/15 text-primary' : ''}`}
              title={t('fileExplorer.searchToggle')}
              aria-label={t('fileExplorer.searchToggle')}
              aria-pressed={showSearchBar}
              onClick={toggleSearch}
            >
              <Search className="size-3.5 sm:size-4" />
            </button>
            <button
              type="button"
              className={BUTTON_ICON_ACCENT_SM}
              title={t('fileExplorer.quickOpenTitle')}
              aria-label={t('fileExplorer.quickOpen')}
              onClick={openQuickOpen}
              disabled={quickFiles.length === 0}
            >
              <Command className="size-3.5 sm:size-4" />
            </button>
            <button
              type="button"
              className={BUTTON_ICON_ACCENT_SM}
              title={t('fileExplorer.settings')}
              aria-label={t('fileExplorer.settings')}
              onClick={onSettingsClick}
            >
              <Settings className="size-3.5 sm:size-4" />
            </button>
            {onClose && (
              <button
                type="button"
                onClick={onClose}
                className={`${BUTTON_ICON_MUTED} size-7 sm:size-8`}
                aria-label={t('common.close')}
              >
                <X className="size-3.5 sm:size-4" />
              </button>
            )}
          </div>
        </div>
        {showSearchBar && (
          <div className={`${SEARCH_ROW_WRAPPER} pb-1`}>
            <Search className={SEARCH_ICON_POSITION} aria-hidden />
            <input
              ref={searchInputRef}
              type="text"
              value={searchQuery}
              onChange={(e) => setSearchQuery(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === 'Escape') {
                  setSearchQuery('');
                  setSearchOpen(false);
                }
              }}
              placeholder={t('fileExplorer.searchPlaceholder')}
              className={INPUT_SEARCH}
            />
            {searchQuery && (
              <button
                type="button"
                onClick={() => setSearchQuery('')}
                className={CLEAR_BUTTON_POSITION}
                aria-label={t('fileExplorer.clearSearch')}
              >
                <X className="size-3.5" />
              </button>
            )}
          </div>
        )}
      </div>
      <div className="flex-1 min-h-0 flex flex-col pt-1">
        {showTabs && onTabChange && (
          <div className="shrink-0">
            <FileExplorerTabs
              activeTab={effectiveTab}
              onTabChange={onTabChange}
              playgroundStats={playgroundStats}
              agentStats={agentStats}
            />
          </div>
        )}
        {effectiveTab === 'playground' && displayServices.length > 0 && (
          <div className="px-3 pb-2 flex flex-wrap gap-1.5 shrink-0">
            {displayServices.map((service) => {
              const pillClasses =
                'inline-flex items-center gap-1.5 px-2 py-0.5 rounded-[4px] text-[10px] font-medium bg-blue-500/10 text-blue-400 hover:bg-blue-500/20 transition-colors border border-blue-500/20 shadow-sm';
              const content = (
                <>
                  <div className="relative flex size-1.5">
                    <span className="absolute inline-flex h-full w-full animate-ping rounded-full bg-blue-400 opacity-75"></span>
                    <span className="relative inline-flex size-1.5 rounded-full bg-blue-500"></span>
                  </div>
                  {service.name}
                </>
              );
              return onServicePreview ? (
                <button
                  key={service.id}
                  type="button"
                  onClick={() => onServicePreview(service)}
                  className={pillClasses}
                  title={service.url}
                >
                  {content}
                </button>
              ) : (
                <a
                  key={service.id}
                  href={service.url}
                  target="_blank"
                  rel="noreferrer"
                  className={pillClasses}
                >
                  {content}
                </a>
              );
            })}
          </div>
        )}
        <div
          className="relative flex-1 overflow-auto pb-2"
          ref={parentRef}
          {...activeDrop.dragHandlers}
        >
          {activeDrop.isDragOver && <DragDropOverlay label={dropLabel} />}
          {loadingState && tree.length === 0 && (
            <div className="px-3 py-2 text-xs text-muted-foreground">
              {t('fileExplorer.loading')}
            </div>
          )}
          {error && (
            <div className="px-3 py-2 text-xs text-destructive">{error}</div>
          )}
          {!loadingState && !error && tree.length === 0 && (
            <div className="px-3 py-4 text-sm text-muted-foreground">
              {effectiveTab === 'agent'
                ? t('fileExplorer.emptyAgent')
                : t('fileExplorer.emptyPlayground')}
            </div>
          )}
          {!error && tree.length > 0 && filteredTree.length === 0 && (
            <div className="px-3 py-2 text-xs text-muted-foreground">
              {t('fileExplorer.noMatches', { query: searchQuery })}
            </div>
          )}
          {!error && filteredTree.length > 0 && (
            <div
              className="px-2 pb-2 pt-0 animate-file-explorer-in"
              data-testid="file-explorer-tree-list"
            >
              {isGlobalSearch && (
                <div className="px-1 pb-1.5 text-[10px] font-medium uppercase tracking-wide text-muted-foreground/70">
                  {t('fileExplorer.globalSearch')}
                </div>
              )}
              <div
                style={{
                  height: `${virtualizer.getTotalSize()}px`,
                  width: '100%',
                  position: 'relative',
                }}
              >
                {virtualizer.getVirtualItems().map((virtualItem) => {
                  const { entry, depth } = flatTree[virtualItem.index];
                  return (
                    <div
                      key={`${entry.source ?? effectiveTab}:${entry.path}`}
                      style={{
                        position: 'absolute',
                        top: 0,
                        left: 0,
                        width: '100%',
                        height: `${virtualItem.size}px`,
                        transform: `translateY(${virtualItem.start}px)`,
                      }}
                    >
                      <TreeNode
                        entry={entry}
                        depth={depth}
                        isExpanded={expanded.has(entry.path)}
                        isSelected={
                          entry.source === selectedSource &&
                          (selectedPathProp !== undefined
                            ? selectedPathProp === entry.path
                            : openFileEntry?.path === entry.path)
                        }
                        isDirty={
                          entry.source === selectedSource &&
                          effectiveDirtyPaths.has(entry.path)
                        }
                        animType={visibleAnimation?.paths.get(entry.path)}
                        onToggle={handleToggle}
                        onFileClick={handleFileClick}
                      />
                    </div>
                  );
                })}
              </div>
            </div>
          )}
        </div>
      </div>
    </div>
  );

  const content = collapsed ? collapsedContent : expandedContent;

  return (
    <>
      {quickOpen && (
        <div
          className="fixed inset-0 z-[90] flex items-start justify-center bg-black/35 px-4 pt-[12vh] "
          role="dialog"
          aria-modal="true"
          aria-label={t('fileExplorer.quickOpen')}
          onClick={(event) => {
            if (event.target === event.currentTarget) closeQuickOpen();
          }}
        >
          <div className="w-full max-w-2xl overflow-hidden rounded-lg border border-border bg-background shadow-2xl">
            <div className="relative border-b border-border/60">
              <Search
                className="absolute left-3 top-1/2 size-4 -translate-y-1/2 text-muted-foreground"
                aria-hidden
              />
              <input
                ref={quickInputRef}
                value={quickQuery}
                onChange={(event) => setQuickQuery(event.target.value)}
                onKeyDown={(event) => {
                  if (event.key === 'Escape') {
                    event.preventDefault();
                    closeQuickOpen();
                    return;
                  }
                  if (event.key === 'ArrowDown') {
                    event.preventDefault();
                    setQuickSelectedIndex((index) =>
                      Math.min(index + 1, quickResults.length - 1),
                    );
                    return;
                  }
                  if (event.key === 'ArrowUp') {
                    event.preventDefault();
                    setQuickSelectedIndex((index) => Math.max(index - 1, 0));
                    return;
                  }
                  if (
                    event.key === 'Enter' &&
                    quickResults[quickSelectedIndex]
                  ) {
                    event.preventDefault();
                    selectQuickFile(quickResults[quickSelectedIndex].entry);
                  }
                }}
                placeholder={t('fileExplorer.quickOpenPlaceholder')}
                className="h-11 w-full bg-transparent pl-10 pr-4 text-sm text-foreground outline-none placeholder:text-muted-foreground"
              />
            </div>
            <div className="max-h-[min(24rem,55vh)] overflow-y-auto p-1.5">
              {quickResults.length === 0 ? (
                <div className="px-3 py-6 text-center text-sm text-muted-foreground">
                  {t('fileExplorer.noMatches', { query: quickQuery })}
                </div>
              ) : (
                quickResults.map(({ entry, source }, index) => {
                  const isActive = index === quickSelectedIndex;
                  const isGitModified = entry.gitStatus === 'modified';
                  const isGitAddedOrUntracked =
                    entry.gitStatus === 'untracked' ||
                    entry.gitStatus === 'added';
                  const isGitDeleted = entry.gitStatus === 'deleted';
                  const statusClass = isGitModified
                    ? 'bg-amber-400'
                    : isGitAddedOrUntracked
                      ? 'bg-green-400'
                      : isGitDeleted
                        ? 'bg-red-400'
                        : entry.gitStatus === 'renamed'
                          ? 'bg-blue-400'
                          : 'bg-muted-foreground';

                  return (
                    <button
                      key={`${source}:${entry.path}`}
                      type="button"
                      onMouseEnter={() => setQuickSelectedIndex(index)}
                      onClick={() => selectQuickFile(entry)}
                      className={`flex h-11 w-full items-center gap-2 rounded-md px-2.5 text-left text-sm transition-colors ${
                        isActive
                          ? 'bg-primary/12 text-foreground'
                          : 'text-foreground hover:bg-muted/60'
                      }`}
                    >
                      <FileIcon pathOrName={entry.name} />
                      <span className="min-w-0 flex-1">
                        <span className="block truncate font-medium">
                          {entry.name}
                        </span>
                        <span className="block truncate text-[11px] text-muted-foreground">
                          {entry.path}
                        </span>
                      </span>
                      {entry.gitStatus && (
                        <span
                          className={`size-1.5 shrink-0 rounded-full ${statusClass}`}
                          title={t('fileEditor.gitStatus', {
                            status: t(`diff.status.${entry.gitStatus}`),
                          })}
                          aria-label={t('fileEditor.gitStatus', {
                            status: t(`diff.status.${entry.gitStatus}`),
                          })}
                        />
                      )}
                      <span className="shrink-0 rounded-[4px] border border-border/70 px-1.5 py-0.5 text-[10px] uppercase text-muted-foreground">
                        {source === 'agent'
                          ? t('fileExplorer.aiTab')
                          : t('fileExplorer.playgroundTab')}
                      </span>
                    </button>
                  );
                })
              )}
            </div>
          </div>
        </div>
      )}
      {onToggleCollapse &&
      collapsed !== undefined &&
      (playgroundTree.length > 0 || hasAgentWorkspace) ? (
        <div className="relative h-full flex flex-col min-h-0 flex-1">
          {content}
          <SidebarToggle
            isCollapsed={collapsed}
            onClick={onToggleCollapse}
            side="left"
            ariaLabel={
              collapsed ? t('fileExplorer.expand') : t('fileExplorer.collapse')
            }
          />
        </div>
      ) : (
        content
      )}
      {openFileEntry && (
        <FileDetailsDialog
          entry={openFileEntry}
          onClose={() => setSelectedFileLocal(null)}
          apiBasePath={
            openFileEntry.source === 'agent'
              ? agentFileContentApiPath
              : undefined
          }
          rawApiBasePath={
            openFileEntry.source === 'agent' ? agentFileRawApiPath : undefined
          }
          onDirtyChange={handleDirtyChange}
        />
      )}
    </>
  );
}
