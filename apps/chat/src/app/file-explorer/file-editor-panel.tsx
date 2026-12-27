import {
  Check,
  ChevronDown,
  ChevronUp,
  Code2,
  Columns2,
  Copy,
  Download,
  Edit3,
  Ellipsis,
  ExternalLink,
  FileText,
  Loader2,
  Maximize2,
  PanelRight,
  RotateCcw,
  Save,
  Search,
  X,
  ZoomIn,
  ZoomOut,
} from 'lucide-react';
import {
  useCallback,
  useEffect,
  useRef,
  useState,
  type KeyboardEvent as ReactKeyboardEvent,
  type PointerEvent as ReactPointerEvent,
} from 'react';
import { API_PATHS } from '@shared/api-paths';
import { apiRequest, getAuthTokenForRequest } from '../api-url';
import {
  BUTTON_GHOST_ACCENT,
  BUTTON_ICON_MUTED,
  CARD_HEADER,
  HEADER_FIRST_ROW,
  LOGO_ICON_BOX,
} from '../ui-classes';
import { PANEL_HEADER_MIN_HEIGHT_PX } from '../layout-constants';
import type { PlaygroundEntry } from './file-explorer-types';
import type { EditorHandle } from './file-editor-cm';
import { getLanguageLabel } from './file-editor-cm';
import { useT } from '../i18n';
import { copyTextToClipboard } from '../browser-compat';

const FILE_PREVIEW_STORAGE_KEY = 'fibe.fileEditor.filePreview';

function Toast({
  message,
  type,
}: {
  message: string;
  type: 'success' | 'error';
}) {
  return (
    <div
      className={`fixed bottom-4 right-4 z-[200] flex items-center gap-2 rounded-xl px-4 py-3 text-sm font-medium shadow-lg border animate-modal-enter ${
        type === 'success'
          ? 'bg-green-500/15 border-green-500/30 text-green-400'
          : 'bg-red-500/15 border-red-500/30 text-red-400'
      }`}
    >
      {type === 'success' ? (
        <Check className="size-4 shrink-0" />
      ) : (
        <X className="size-4 shrink-0" />
      )}
      {message}
    </div>
  );
}

function withQueryParams(path: string, params: Record<string, string>): string {
  const url = new URL(path, window.location.origin);
  for (const [key, value] of Object.entries(params)) {
    url.searchParams.set(key, value);
  }
  return `${url.pathname}${url.search}`;
}

function StatusBar({
  language,
  lines,
  isDirty,
  isSaving,
}: {
  language: string;
  lines: number;
  isDirty: boolean;
  isSaving: boolean;
}) {
  const t = useT();
  return (
    <div className="flex items-center justify-between gap-3 border-t border-border/50 bg-card px-4 py-1.5 text-[10px] text-muted-foreground select-none">
      <div className="flex items-center gap-3">
        <span className="font-medium">{language}</span>
        <span>─</span>
        <span>{t('fileEditor.lines', { count: lines })}</span>
      </div>
      <div className="flex items-center gap-2">
        {isSaving && (
          <span className="flex items-center gap-1 text-primary">
            <Loader2 className="size-3 animate-spin" />
            {t('fileEditor.saving')}
          </span>
        )}
        {isDirty && !isSaving && (
          <span className="flex items-center gap-1 text-amber-400">
            <span className="size-1.5 rounded-full bg-amber-400 animate-pulse" />
            {t('fileEditor.unsaved')}
          </span>
        )}
        {!isDirty && !isSaving && (
          <span className="text-green-500/70">{t('fileEditor.saved')}</span>
        )}
      </div>
    </div>
  );
}

function FilePreviewRail({
  content,
  onJumpToLine,
}: {
  content: string;
  onJumpToLine: (lineNumber: number) => void;
}) {
  const t = useT();
  const lines = content.split('\n');
  const preview = lines.join('\n');

  const jumpFromPointer = useCallback(
    (event: ReactPointerEvent<HTMLElement>) => {
      const rect = event.currentTarget.getBoundingClientRect();
      const clientY = Number.isFinite(event.clientY) ? event.clientY : rect.top;
      const visibleOffset = rect.height > 0 ? clientY - rect.top : 0;
      const scrollableHeight = Math.max(
        event.currentTarget.scrollHeight,
        event.currentTarget.clientHeight,
        1,
      );
      const absoluteOffset =
        event.currentTarget.scrollTop + Math.max(0, visibleOffset);
      const ratio = absoluteOffset / scrollableHeight;
      const lineNumber = Math.max(
        1,
        Math.min(lines.length, Math.floor(ratio * lines.length) + 1),
      );
      onJumpToLine(lineNumber);
    },
    [lines.length, onJumpToLine],
  );

  const jumpFromKeyboard = useCallback(
    (event: ReactKeyboardEvent<HTMLElement>) => {
      if (event.key !== 'Enter' && event.key !== ' ') return;
      event.preventDefault();
      onJumpToLine(1);
    },
    [onJumpToLine],
  );

  return (
    <aside
      aria-label={t('fileEditor.filePreview')}
      title={t('fileEditor.filePreviewJump')}
      tabIndex={0}
      onPointerDown={jumpFromPointer}
      onKeyDown={jumpFromKeyboard}
      className="group hidden w-24 shrink-0 cursor-pointer overflow-y-auto overflow-x-hidden border-l border-border/50 bg-background/80 px-1.5 py-2 outline-none transition-colors hover:bg-muted/35 focus-visible:ring-2 focus-visible:ring-primary/60 lg:block"
    >
      <pre className="select-none whitespace-pre text-[3px] leading-[4px] text-muted-foreground/50 transition-colors group-hover:text-muted-foreground/70">
        {preview}
      </pre>
    </aside>
  );
}

interface FileEditorPanelProps {
  entry: PlaygroundEntry;
  onClose: () => void;
  inline?: boolean;
  apiBasePath?: string;
  rawApiBasePath?: string;
  onDirtyChange?: (path: string, isDirty: boolean) => void;
}

const PREVIEW_SANDBOX = 'allow-scripts allow-forms allow-modals allow-popups';

export function FileEditorPanel(props: FileEditorPanelProps) {
  // Scope pending reads, saves and editor callbacks to the opened file,
  // even when the next file has the same name or its own in-flight save.
  const key = JSON.stringify([props.apiBasePath, props.rawApiBasePath, props.entry.path]);
  return <OpenedFile key={key} {...props} />;
}

function OpenedFile({
  entry,
  onClose,
  inline = false,
  apiBasePath,
  rawApiBasePath,
  onDirtyChange,
}: FileEditorPanelProps) {
  const t = useT();
  const [originalContent, setOriginalContent] = useState<string | null>(null);
  const [liveContent, setLiveContent] = useState<string | null>(null);
  const [loading, setLoading] = useState(true);
  const [fetchError, setFetchError] = useState<string | null>(null);
  const [isSaving, setIsSaving] = useState(false);
  const [toast, setToast] = useState<{
    message: string;
    type: 'success' | 'error';
  } | null>(null);
  const [editorReady, setEditorReady] = useState(false);
  const [previewMode, setPreviewMode] = useState<'code' | 'preview' | 'split'>(
    'code',
  );
  const [rawFileRevision, setRawFileRevision] = useState(0);
  const [imageFit, setImageFit] = useState<'fit' | 'actual'>('fit');
  const [imageZoom, setImageZoom] = useState(1);
  const [showFilePreview, setShowFilePreview] = useState(() => {
    if (typeof window === 'undefined') return false;
    return window.localStorage.getItem(FILE_PREVIEW_STORAGE_KEY) === '1';
  });
  const [fileSearchOpen, setFileSearchOpen] = useState(false);
  const [fileSearchQuery, setFileSearchQuery] = useState('');
  const [fileSearchResult, setFileSearchResult] = useState<{
    current: number;
    total: number;
  } | null>(null);
  const [overflowMenuOpen, setOverflowMenuOpen] = useState(false);

  // Version of the file text the edits are based on, and the editor's latest text.
  // An unversioned endpoint starts with undefined. A lost acknowledgement
  // from a versioned endpoint requires a fresh read before another write.
  const versionRef = useRef<string | undefined | null>(undefined);
  const liveContentRef = useRef<string | null>(null);
  liveContentRef.current = liveContent;
  const savingRef = useRef(false);
  const editorContainerRef = useRef<HTMLDivElement>(null);
  const editorHandleRef = useRef<EditorHandle | null>(null);
  const fileSearchInputRef = useRef<HTMLInputElement>(null);
  const overflowMenuRef = useRef<HTMLDivElement>(null);
  const fileSearchQueryRef = useRef(fileSearchQuery);
  const isDark = useCallback(
    () => document.documentElement.classList.contains('dark'),
    [],
  );

  const isDirty =
    liveContent !== null &&
    originalContent !== null &&
    liveContent !== originalContent;
  const lineCount =
    liveContent !== null ? liveContent.split('\n').length : null;
  const language = getLanguageLabel(entry.name);

  const IMAGE_FILE_EXTS = new Set([
    '.png',
    '.jpg',
    '.jpeg',
    '.gif',
    '.webp',
    '.svg',
    '.avif',
    '.bmp',
    '.ico',
    '.tiff',
    '.tif',
  ]);
  function getFileExt(name: string): string {
    const i = name.lastIndexOf('.');
    return i >= 0 ? name.slice(i).toLowerCase() : '';
  }
  const ext = getFileExt(entry.name);
  const isImageFile = IMAGE_FILE_EXTS.has(ext);
  const isHtmlFile = ext === '.html' || ext === '.htm';
  const authToken = getAuthTokenForRequest();
  const rawFileUrl = withQueryParams(
    rawApiBasePath ?? API_PATHS.PLAYGROUNDS_FILE_RAW,
    {
      path: entry.path,
      ...(authToken && !isHtmlFile ? { token: authToken } : {}),
      ...(rawFileRevision > 0 ? { v: String(rawFileRevision) } : {}),
    },
  );

  const isGitModified = entry.gitStatus === 'modified';
  const isGitAddedOrUntracked =
    entry.gitStatus === 'untracked' || entry.gitStatus === 'added';
  const isGitDeleted = entry.gitStatus === 'deleted';
  const isGitRenamed = entry.gitStatus === 'renamed';

  fileSearchQueryRef.current = fileSearchQuery;

  const onDirtyChangeRef = useRef(onDirtyChange);
  onDirtyChangeRef.current = onDirtyChange;
  useEffect(() => {
    onDirtyChangeRef.current?.(entry.path, isDirty);
  }, [entry.path, isDirty]);
  useEffect(() => () => {
    onDirtyChangeRef.current?.(entry.path, false);
  }, [entry.path]);

  useEffect(() => {
    setPreviewMode(isHtmlFile ? 'preview' : 'code');
    setRawFileRevision(0);
    setImageFit('fit');
    setImageZoom(1);
    setFileSearchOpen(false);
    setFileSearchQuery('');
    setFileSearchResult(null);
    setOverflowMenuOpen(false);
  }, [entry.path, isHtmlFile]);

  useEffect(() => {
    if (!overflowMenuOpen) return;
    const handlePointerDown = (event: MouseEvent) => {
      if (overflowMenuRef.current?.contains(event.target as Node)) return;
      setOverflowMenuOpen(false);
    };
    const handleKey = (event: KeyboardEvent) => {
      if (event.key === 'Escape') {
        event.stopPropagation();
        setOverflowMenuOpen(false);
      }
    };
    document.addEventListener('mousedown', handlePointerDown);
    document.addEventListener('keydown', handleKey);
    return () => {
      document.removeEventListener('mousedown', handlePointerDown);
      document.removeEventListener('keydown', handleKey);
    };
  }, [overflowMenuOpen]);

  useEffect(() => {
    window.localStorage.setItem(
      FILE_PREVIEW_STORAGE_KEY,
      showFilePreview ? '1' : '0',
    );
  }, [showFilePreview]);

  useEffect(() => {
    if (isImageFile) {
      setLoading(false);
      return;
    } // Skip text fetch for images
    const ac = new AbortController();
    setLoading(true);
    setFetchError(null);
    setOriginalContent(null);
    setLiveContent(null);
    setEditorReady(false);

    const path = withQueryParams(apiBasePath ?? API_PATHS.PLAYGROUNDS_FILE, {
      path: entry.path,
    });

    apiRequest(path, { signal: ac.signal })
      .then(async (res) => {
        if (!res.ok) {
          if (res.status === 404) throw new Error(t('fileEditor.fileNotFound'));
          throw new Error(
            res.status === 401
              ? t('fileEditor.unauthorized')
              : t('fileEditor.failedLoadFile'),
          );
        }
        const data = (await res.json()) as { content?: string; version?: string };
        if (ac.signal.aborted) return;
        const text = typeof data.content === 'string' ? data.content : '';
        if (data.version !== undefined && (typeof data.version !== 'string' || !data.version.trim())) {
          throw new Error(t('fileEditor.failedLoadFile'));
        }
        versionRef.current = data.version;
        setOriginalContent(text);
        setLiveContent(text);
      })
      .catch((e) => {
        if ((e as Error).name !== 'AbortError') {
          setFetchError(
            e instanceof Error ? e.message : t('fileEditor.failedLoadFile'),
          );
        }
      })
      .finally(() => {
        if (!ac.signal.aborted) setLoading(false);
      });

    return () => ac.abort();
  }, [entry.path, apiBasePath, isImageFile, t]);

  useEffect(() => {
    const handler = (e: KeyboardEvent) => {
      if (
        (e.metaKey || e.ctrlKey) &&
        e.key.toLowerCase() === 'f' &&
        !isImageFile
      ) {
        e.preventDefault();
        if (isHtmlFile && previewMode === 'preview') setPreviewMode('code');
        setFileSearchOpen(true);
        setTimeout(() => fileSearchInputRef.current?.focus(), 0);
        return;
      }
      if (e.key === 'Escape' && fileSearchOpen) {
        setFileSearchOpen(false);
        setFileSearchQuery('');
        setFileSearchResult(null);
        editorHandleRef.current?.focus();
        return;
      }
      if (e.key === 'Escape') onClose();
    };
    window.addEventListener('keydown', handler);
    return () => window.removeEventListener('keydown', handler);
  }, [fileSearchOpen, isHtmlFile, isImageFile, onClose, previewMode]);

  useEffect(() => {
    if (!editorReady || !fileSearchOpen) return;
    const trimmed = fileSearchQueryRef.current.trim();
    if (!trimmed) return;
    setFileSearchResult(
      editorHandleRef.current?.searchInFile(trimmed, 'next') ?? {
        current: 0,
        total: 0,
      },
    );
  }, [editorReady, fileSearchOpen]);

  useEffect(() => {
    if (!toast) return;
    const t = setTimeout(() => setToast(null), 3000);
    return () => clearTimeout(t);
  }, [toast]);

  // A save moves originalContent; only loading it (re)builds the editor.
  const hasContent = originalContent !== null;

  useEffect(() => {
    if (isImageFile) return; // Images don't use the text editor
    if (isHtmlFile && previewMode === 'preview') return;
    if (
      loading ||
      fetchError ||
      originalContent === null ||
      !editorContainerRef.current
    )
      return;

    let destroyed = false;
    let handle: EditorHandle | null = null;
    let observer: MutationObserver | undefined;
    let focusTimer: ReturnType<typeof setTimeout> | undefined;

    import('./file-editor-cm')
      .then(({ createEditor }) => {
        if (destroyed || !editorContainerRef.current) return;

        handle = createEditor({
          parent: editorContainerRef.current,
          content: liveContentRef.current ?? originalContent,
          filename: entry.name,
          isDark: isDark(),
          readOnly: false,
          onChange(content) {
            setLiveContent(content);
          },
          onSave(content) {
            void handleSave(content);
          },
        });

        editorHandleRef.current = handle;
        setEditorReady(true);

        observer = new MutationObserver(() => {
          handle?.setTheme(document.documentElement.classList.contains('dark'));
        });
        observer.observe(document.documentElement, {
          attributes: true,
          attributeFilter: ['class'],
        });

        focusTimer = setTimeout(() => handle?.focus(), 50);
      })
      .catch(() => undefined);

    return () => {
      destroyed = true;
      observer?.disconnect();
      clearTimeout(focusTimer);
      handle?.destroy();
      editorHandleRef.current = null;
      setEditorReady(false);
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [loading, fetchError, hasContent, entry.name, previewMode]);

  const handleSave = useCallback(
    async (contentToSave?: string) => {
      const content =
        contentToSave ?? editorHandleRef.current?.getContent() ?? liveContent;
      // A second save would carry the version the first one is replacing.
      if (content === null || savingRef.current) return;
      const openedVersion = versionRef.current;
      if (openedVersion === null) {
        setToast({ message: t('fileEditor.changedSinceOpened'), type: 'error' });
        return;
      }

      savingRef.current = true;
      setIsSaving(true);
      try {
        const savePath = apiBasePath ?? API_PATHS.PLAYGROUNDS_FILE;

        const res = await apiRequest(savePath, {
          method: 'PUT',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ path: entry.path, content, version: openedVersion }),
        });

        if (res.status === 409) throw new Error(t('fileEditor.changedSinceOpened'));
        if (!res.ok) {
          const detail = await res.json().catch(() => null);
          throw new Error(
            typeof detail?.message === 'string'
              ? detail.message
              : t('fileEditor.saveFailed'),
          );
        }

        const result = await res.json().catch(() => null);
        const nextVersion = result?.version;
        if (typeof nextVersion === 'string' && nextVersion.trim()) {
          versionRef.current = nextVersion;
        } else if (openedVersion !== undefined) {
          versionRef.current = null;
          throw new Error(t('fileEditor.changedSinceOpened'));
        }
        // Text typed while saving stays in the editor, as an unsaved change.
        setOriginalContent(content);
        if (isHtmlFile || isImageFile) setRawFileRevision((value) => value + 1);
        setToast({ message: t('fileEditor.fileSaved'), type: 'success' });
      } catch (error) {
        setToast({
          message:
            error instanceof Error ? error.message : t('fileEditor.saveFailed'),
          type: 'error',
        });
      } finally {
        savingRef.current = false;
        setIsSaving(false);
      }
    },
    [entry.path, liveContent, apiBasePath, t, isHtmlFile, isImageFile],
  );

  const handleCopy = useCallback(() => {
    const content = editorHandleRef.current?.getContent() ?? liveContent;
    if (content !== null) void copyTextToClipboard(content);
  }, [liveContent]);

  const handleDownload = useCallback(() => {
    if (isImageFile) {
      const a = document.createElement('a');
      a.href = rawFileUrl;
      a.download = entry.name;
      a.click();
      return;
    }
    const content = editorHandleRef.current?.getContent() ?? liveContent;
    if (content === null) return;
    const blob = new Blob([content], { type: 'text/plain;charset=utf-8' });
    const a = document.createElement('a');
    a.href = URL.createObjectURL(blob);
    a.download = entry.name;
    a.click();
    URL.revokeObjectURL(a.href);
  }, [entry.name, isImageFile, liveContent, rawFileUrl]);

  const handleOpenRaw = useCallback(() => {
    if (!isHtmlFile) {
      window.open(rawFileUrl, '_blank', 'noopener,noreferrer');
      return;
    }
    if (originalContent === null) return;
    // Keep an external preview in the same isolated frame as the inline
    // preview. Never navigate the new tab directly to an HTML file.
    const frame = document.createElement('iframe');
    frame.setAttribute('sandbox', PREVIEW_SANDBOX);
    frame.setAttribute('referrerpolicy', 'no-referrer');
    frame.style.cssText = 'position:fixed;inset:0;width:100%;height:100%;border:0';
    frame.srcdoc = originalContent;
    const url = URL.createObjectURL(new Blob([frame.outerHTML], { type: 'text/html' }));
    window.open(url, '_blank', 'noopener,noreferrer');
    window.setTimeout(() => URL.revokeObjectURL(url), 60_000);
  }, [isHtmlFile, originalContent, rawFileUrl]);

  const handleJumpToPreviewLine = useCallback((lineNumber: number) => {
    editorHandleRef.current?.scrollToLine(lineNumber);
  }, []);

  const handleFileSearch = useCallback(
    (query: string, direction: 'next' | 'previous') => {
      const trimmed = query.trim();
      if (!trimmed) {
        setFileSearchResult(null);
        return;
      }
      setFileSearchResult(
        editorHandleRef.current?.searchInFile(trimmed, direction) ?? {
          current: 0,
          total: 0,
        },
      );
    },
    [],
  );

  const handleFileSearchChange = useCallback(
    (query: string) => {
      setFileSearchQuery(query);
      handleFileSearch(query, 'next');
    },
    [handleFileSearch],
  );

  const closeFileSearch = useCallback(() => {
    setFileSearchOpen(false);
    setFileSearchQuery('');
    setFileSearchResult(null);
    editorHandleRef.current?.focus();
  }, []);

  const handleDiscard = useCallback(() => {
    if (originalContent === null) return;
    editorHandleRef.current?.setContent(originalContent);
    setLiveContent(originalContent);
  }, [originalContent]);

  const panelClasses = inline
    ? 'flex flex-col overflow-hidden bg-card flex-1 min-h-0 rounded-none border-0'
    : 'flex flex-col overflow-hidden bg-card w-full max-w-[95vw] sm:max-w-[92vw] sm:w-[92vw] h-[90vh] max-h-[calc(100vh-2rem)] border border-border rounded-xl shadow-card';
  const headerClasses = inline
    ? 'border-b border-border/50 bg-card px-2 py-2 sm:px-4 shrink-0'
    : CARD_HEADER;
  const headerStyle = inline
    ? undefined
    : { minHeight: PANEL_HEADER_MIN_HEIGHT_PX };
  const headerRowClasses = inline
    ? 'min-h-10 flex-shrink-0 flex-wrap sm:flex-nowrap'
    : HEADER_FIRST_ROW;
  const logoClasses = inline
    ? 'size-8 rounded-lg bg-primary flex items-center justify-center shadow-lg shrink-0'
    : LOGO_ICON_BOX;

  return (
    <>
      <div
        className={panelClasses}
        style={inline ? undefined : { backgroundColor: 'var(--card)' }}
        onClick={inline ? undefined : (e) => e.stopPropagation()}
      >
        {/* ── Header ─────────────────────────────────────────────────────── */}
        <div className={headerClasses} style={headerStyle}>
          <div
            className={`flex items-center justify-between gap-2 min-w-0 ${headerRowClasses}`}
          >
            {/* Title: always visible on mobile and desktop */}
            <div className="flex items-center gap-2 sm:gap-3 min-w-0 flex-1">
              <div className={`hidden sm:flex ${logoClasses}`}>
                <Edit3
                  className={
                    inline
                      ? 'size-4 text-primary-foreground'
                      : 'size-5 text-primary-foreground'
                  }
                />
              </div>
              <div className="min-w-0 flex-1">
                <div className="flex items-center gap-2 min-w-0">
                  <h2
                    className="font-semibold text-sm text-foreground truncate"
                    title={entry.path}
                  >
                    {entry.name}
                  </h2>
                  <div className="flex items-center gap-1.5 shrink-0">
                    {isDirty ? (
                      <span
                        className="inline-flex items-center gap-1 rounded-full border border-amber-500/30 bg-amber-500/15 px-1.5 py-0.5 text-[10px] font-medium text-amber-400 shrink-0"
                        title={t('fileEditor.unsaved')}
                      >
                        {t('fileEditor.unsavedBadge')}
                      </span>
                    ) : entry.gitStatus ? (
                      <span
                        className={`size-2 rounded-full shrink-0 ${
                          isGitModified
                            ? 'bg-amber-400'
                            : isGitAddedOrUntracked
                              ? 'bg-green-400'
                              : isGitDeleted
                                ? 'bg-red-400'
                                : isGitRenamed
                                  ? 'bg-blue-400'
                                  : 'bg-muted-foreground'
                        }`}
                        title={t('fileEditor.gitStatus', {
                          status: t(`diff.status.${entry.gitStatus}`),
                        })}
                        aria-label={t('fileEditor.gitStatus', {
                          status: t(`diff.status.${entry.gitStatus}`),
                        })}
                      />
                    ) : null}
                  </div>
                </div>
                <p
                  className="hidden sm:block text-[10px] text-muted-foreground mt-0.5 truncate"
                  title={entry.path}
                >
                  {entry.path}
                </p>
              </div>
            </div>

            {/* Toolbar Buttons */}
            <div className="flex shrink-0 items-center gap-1 sm:gap-1.5">
              {isHtmlFile && (
                <div className="flex h-8 shrink-0 items-center overflow-hidden rounded-lg border border-border/60 bg-background">
                  <button
                    type="button"
                    onClick={() => setPreviewMode('preview')}
                    className={`grid size-8 place-items-center ${previewMode === 'preview' ? 'bg-primary/20 text-primary' : 'text-muted-foreground hover:text-foreground'}`}
                    title={t('fileEditor.preview')}
                    aria-label={t('fileEditor.preview')}
                  >
                    <PanelRight className="size-3.5" />
                  </button>
                  <button
                    type="button"
                    onClick={() => setPreviewMode('split')}
                    className={`grid size-8 place-items-center ${previewMode === 'split' ? 'bg-primary/20 text-primary' : 'text-muted-foreground hover:text-foreground'}`}
                    title={t('fileEditor.split')}
                    aria-label={t('fileEditor.split')}
                  >
                    <Columns2 className="size-3.5" />
                  </button>
                  <button
                    type="button"
                    onClick={() => setPreviewMode('code')}
                    className={`grid size-8 place-items-center ${previewMode === 'code' ? 'bg-primary/20 text-primary' : 'text-muted-foreground hover:text-foreground'}`}
                    title={t('fileEditor.code')}
                    aria-label={t('fileEditor.code')}
                  >
                    <Code2 className="size-3.5" />
                  </button>
                </div>
              )}

              {isImageFile && (
                <div className="flex items-center gap-0.5">
                  <button
                    type="button"
                    onClick={() => setImageFit('fit')}
                    className={`${BUTTON_ICON_MUTED} size-8 ${imageFit === 'fit' ? 'text-primary bg-primary/15' : ''}`}
                    title={t('fileEditor.fit')}
                    aria-label={t('fileEditor.fit')}
                  >
                    <Maximize2 className="size-3.5" />
                  </button>
                  <button
                    type="button"
                    onClick={() => setImageFit('actual')}
                    className={`${BUTTON_ICON_MUTED} size-8 ${imageFit === 'actual' ? 'text-primary bg-primary/15' : ''}`}
                    title={t('fileEditor.actualSize')}
                    aria-label={t('fileEditor.actualSize')}
                  >
                    <span className="text-[10px] font-semibold">1:1</span>
                  </button>
                  <button
                    type="button"
                    onClick={() =>
                      setImageZoom((value) => Math.max(0.25, value - 0.25))
                    }
                    className={`${BUTTON_ICON_MUTED} size-8`}
                    title={t('fileEditor.zoomOut')}
                    aria-label={t('fileEditor.zoomOut')}
                  >
                    <ZoomOut className="size-3.5" />
                  </button>
                  <button
                    type="button"
                    onClick={() => {
                      setImageFit('actual');
                      setImageZoom((value) => Math.min(4, value + 0.25));
                    }}
                    className={`${BUTTON_ICON_MUTED} size-8`}
                    title={t('fileEditor.zoomIn')}
                    aria-label={t('fileEditor.zoomIn')}
                  >
                    <ZoomIn className="size-3.5" />
                  </button>
                </div>
              )}

              {!isImageFile && (isDirty || isSaving) && (
                <>
                  <button
                    type="button"
                    onClick={() => void handleSave()}
                    disabled={!isDirty || isSaving}
                    className="inline-flex h-8 shrink-0 items-center gap-1.5 rounded-md bg-primary px-2.5 text-xs font-medium text-primary-foreground transition-opacity hover:opacity-90 disabled:opacity-50"
                    title={t('fileEditor.saveTitle')}
                    aria-label={t('fileEditor.save')}
                  >
                    {isSaving ? (
                      <Loader2 className="size-3.5 animate-spin" />
                    ) : (
                      <Save className="size-3.5" />
                    )}
                    <span className="hidden sm:inline">
                      {t('fileEditor.save')}
                    </span>
                  </button>
                  <button
                    type="button"
                    onClick={handleDiscard}
                    disabled={isSaving}
                    className={`${BUTTON_GHOST_ACCENT} shrink-0`}
                    title={t('fileEditor.discardTitle')}
                    aria-label={t('fileEditor.discard')}
                  >
                    <RotateCcw className="size-3.5" />
                    <span className="hidden sm:inline">
                      {t('fileEditor.discard')}
                    </span>
                  </button>
                </>
              )}

              {!isImageFile && (
                <button
                  type="button"
                  onClick={() => {
                    const nextSearchOpen = !fileSearchOpen;
                    if (
                      nextSearchOpen &&
                      isHtmlFile &&
                      previewMode === 'preview'
                    )
                      setPreviewMode('code');
                    setFileSearchOpen(nextSearchOpen);
                    setTimeout(() => fileSearchInputRef.current?.focus(), 0);
                  }}
                  className={`${BUTTON_ICON_MUTED} size-8 shrink-0 ${fileSearchOpen ? 'bg-primary/15 text-primary hover:text-primary' : ''}`}
                  title={t('fileEditor.searchTitle')}
                  aria-label={t('fileEditor.search')}
                  aria-pressed={fileSearchOpen}
                >
                  <Search className="size-4" />
                </button>
              )}

              {/* Overflow menu for secondary actions (Copy, Download, Open, Minimap) */}
              <div className="relative shrink-0" ref={overflowMenuRef}>
                <button
                  type="button"
                  onClick={() => setOverflowMenuOpen((v) => !v)}
                  className={`${BUTTON_ICON_MUTED} size-8 shrink-0 ${overflowMenuOpen ? 'bg-primary/15 text-primary' : ''}`}
                  title={t('fileEditor.moreActions')}
                  aria-label={t('fileEditor.moreActions')}
                  aria-haspopup="menu"
                  aria-expanded={overflowMenuOpen}
                >
                  <Ellipsis className="size-4" />
                </button>
                {overflowMenuOpen && (
                  <div
                    role="menu"
                    aria-label={t('fileEditor.moreActions')}
                    className="absolute right-0 top-full z-40 mt-1 w-48 rounded-lg border border-border bg-card p-1 shadow-xl shadow-black/30"
                  >
                    {!isImageFile && (
                      <button
                        type="button"
                        role="menuitem"
                        onClick={() => {
                          handleCopy();
                          setOverflowMenuOpen(false);
                        }}
                        disabled={liveContent === null || loading}
                        className="flex h-8 w-full items-center gap-2 rounded-md px-2.5 text-left text-xs text-foreground transition-colors hover:bg-primary/10 hover:text-primary disabled:opacity-40"
                        title={t('fileEditor.copyTitle')}
                      >
                        <Copy className="size-3.5 shrink-0" />
                        <span className="truncate">{t('common.copy')}</span>
                      </button>
                    )}
                    <button
                      type="button"
                      role="menuitem"
                      onClick={() => {
                        handleDownload();
                        setOverflowMenuOpen(false);
                      }}
                      disabled={!isImageFile && (liveContent === null || loading)}
                      className="flex h-8 w-full items-center gap-2 rounded-md px-2.5 text-left text-xs text-foreground transition-colors hover:bg-primary/10 hover:text-primary disabled:opacity-40"
                      title={t('fileEditor.downloadTitle')}
                    >
                      <Download className="size-3.5 shrink-0" />
                      <span className="truncate">{t('fileEditor.download')}</span>
                    </button>
                    {(isImageFile || isHtmlFile) && (
                      <button
                        type="button"
                        role="menuitem"
                        disabled={isHtmlFile && originalContent === null}
                        onClick={() => {
                          handleOpenRaw();
                          setOverflowMenuOpen(false);
                        }}
                        className="flex h-8 w-full items-center gap-2 rounded-md px-2.5 text-left text-xs text-foreground transition-colors hover:bg-primary/10 hover:text-primary"
                        title={t('fileEditor.openRaw')}
                      >
                        <ExternalLink className="size-3.5 shrink-0" />
                        <span className="truncate">{t('fileEditor.open')}</span>
                      </button>
                    )}
                    {!isImageFile && (
                      <button
                        type="button"
                        role="menuitemcheckbox"
                        aria-checked={showFilePreview}
                        onClick={() => {
                          setShowFilePreview((value) => !value);
                          setOverflowMenuOpen(false);
                        }}
                        className="flex h-8 w-full items-center gap-2 rounded-md px-2.5 text-left text-xs text-foreground transition-colors hover:bg-primary/10 hover:text-primary"
                        title={t('fileEditor.filePreview')}
                      >
                        <PanelRight className="size-3.5 shrink-0" />
                        <span className="flex-1 truncate">
                          {t('fileEditor.filePreview')}
                        </span>
                        {showFilePreview && (
                          <Check className="size-3.5 shrink-0 text-primary" />
                        )}
                      </button>
                    )}
                  </div>
                )}
              </div>

              <button
                type="button"
                onClick={onClose}
                className={`${BUTTON_ICON_MUTED} size-8 shrink-0`}
                aria-label={t('common.close')}
              >
                <X className="size-4" />
              </button>
            </div>
          </div>
        </div>

        {/* ── Image Preview (single header bar above) ───────────────────────── */}
        {isImageFile && (
          <div className="flex-1 flex flex-col min-h-0 overflow-hidden bg-background dark:bg-[#1a1a2e]">
            <div className="flex-1 min-h-0 overflow-auto p-4 sm:p-6 flex items-center justify-center">
              <div className="rounded-xl border border-border/50 shadow-xl overflow-hidden bg-[repeating-conic-gradient(#80808020_0%_25%,transparent_0%_50%)] bg-[length:16px_16px]">
                <img
                  src={rawFileUrl}
                  alt={entry.name}
                  className="object-contain block"
                  style={
                    imageFit === 'fit'
                      ? {
                          maxWidth: 'min(100%, 1200px)',
                          maxHeight: 'calc(100vh - 10rem)',
                        }
                      : { width: `${imageZoom * 100}%`, maxWidth: 'none' }
                  }
                />
              </div>
            </div>
          </div>
        )}

        {!isImageFile && fileSearchOpen && (
          <div className="flex shrink-0 items-center gap-1.5 border-b border-border/50 bg-card px-3 py-2">
            <Search className="size-3.5 shrink-0 text-muted-foreground" />
            <input
              ref={fileSearchInputRef}
              type="text"
              value={fileSearchQuery}
              onChange={(event) => handleFileSearchChange(event.target.value)}
              onKeyDown={(event) => {
                if (event.key === 'Enter')
                  handleFileSearch(
                    fileSearchQuery,
                    event.shiftKey ? 'previous' : 'next',
                  );
                if (event.key === 'Escape') {
                  event.stopPropagation();
                  closeFileSearch();
                }
              }}
              placeholder={t('fileEditor.searchPlaceholder')}
              className="h-7 min-w-0 flex-1 rounded-md border border-border bg-background px-2 text-xs text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none focus:ring-2 focus:ring-primary/20"
            />
            <span className="w-14 shrink-0 text-right text-[10px] text-muted-foreground">
              {fileSearchResult
                ? `${fileSearchResult.current}/${fileSearchResult.total}`
                : ''}
            </span>
            <button
              type="button"
              onClick={() => handleFileSearch(fileSearchQuery, 'previous')}
              className={`${BUTTON_ICON_MUTED} size-7`}
              title={t('fileEditor.previousMatch')}
              aria-label={t('fileEditor.previousMatch')}
            >
              <ChevronUp className="size-3.5" />
            </button>
            <button
              type="button"
              onClick={() => handleFileSearch(fileSearchQuery, 'next')}
              className={`${BUTTON_ICON_MUTED} size-7`}
              title={t('fileEditor.nextMatch')}
              aria-label={t('fileEditor.nextMatch')}
            >
              <ChevronDown className="size-3.5" />
            </button>
            <button
              type="button"
              onClick={closeFileSearch}
              className={`${BUTTON_ICON_MUTED} size-7`}
              title={t('common.close')}
              aria-label={t('common.close')}
            >
              <X className="size-3.5" />
            </button>
          </div>
        )}

        {/* ── Editor Area ─────────────────────────────────────────────────── */}
        {!isImageFile && (
          <div
            className={`flex-1 overflow-hidden min-h-0 relative ${isHtmlFile && previewMode === 'split' ? 'grid grid-rows-2 md:grid-cols-2 md:grid-rows-none' : 'flex flex-col'}`}
          >
            {isHtmlFile && previewMode !== 'code' && (
              <div
                className={`${previewMode === 'split' ? 'order-2 border-t border-border/50 md:border-l md:border-t-0' : ''} min-h-0 flex-1 overflow-hidden bg-white`}
              >
                <iframe
                  key={rawFileUrl}
                  src={authToken ? undefined : rawFileUrl}
                  srcDoc={authToken ? originalContent ?? '' : undefined}
                  referrerPolicy="no-referrer"
                  title={t('fileEditor.preview')}
                  className="h-full w-full border-0 bg-white"
                  sandbox={PREVIEW_SANDBOX}
                />
              </div>
            )}
            {previewMode !== 'preview' && (
              <div
                className={`${isHtmlFile && previewMode === 'split' ? 'order-1' : ''} relative flex min-h-0 flex-1 overflow-hidden`}
              >
                <div className="relative flex min-h-0 flex-1 flex-col overflow-hidden">
                  {loading && (
                    <div className="absolute inset-0 flex items-center justify-center text-sm text-muted-foreground bg-card z-10">
                      <Loader2 className="size-4 animate-spin mr-2" />
                      {t('common.loading')}
                    </div>
                  )}
                  {fetchError && (
                    <div className="absolute inset-0 flex items-center justify-center z-10">
                      <div className="p-4 rounded-xl border border-border-subtle bg-muted/20 text-center max-w-sm">
                        <FileText className="size-8 text-muted-foreground mx-auto mb-2" />
                        <p className="text-sm text-muted-foreground">
                          {fetchError}
                        </p>
                      </div>
                    </div>
                  )}

                  {/* CodeMirror mount point */}
                  {!fetchError && (
                    <div
                      ref={editorContainerRef}
                      className="flex-1 overflow-hidden min-h-0 bg-background dark:bg-[#1a1a2e] relative"
                      style={{
                        display: loading ? 'none' : 'flex',
                        flexDirection: 'column',
                      }}
                    >
                      {/* Empty file placeholder shown inside editor if content is empty */}
                      {!loading && liveContent === '' && (
                        <div className="absolute inset-0 flex items-center justify-center pointer-events-none z-[1]">
                          <p className="text-sm text-muted-foreground">
                            {t('fileEditor.empty')}
                          </p>
                        </div>
                      )}
                    </div>
                  )}

                  {/* Fallback plain text if CM didn't mount */}
                  {!loading &&
                    !fetchError &&
                    !editorReady &&
                    liveContent !== null &&
                    liveContent.length > 0 && (
                      <div className="absolute inset-0 overflow-auto bg-background dark:bg-[#1e1e1e]">
                        <pre className="p-4 text-sm font-mono text-foreground whitespace-pre-wrap">
                          {liveContent}
                        </pre>
                      </div>
                    )}
                  {!loading &&
                    !fetchError &&
                    !editorReady &&
                    liveContent === '' && (
                      <div className="flex items-center justify-center p-4 text-sm text-muted-foreground">
                        {t('fileEditor.empty')}
                      </div>
                    )}
                </div>
                {showFilePreview &&
                  liveContent !== null &&
                  !loading &&
                  !fetchError && (
                    <FilePreviewRail
                      content={liveContent}
                      onJumpToLine={handleJumpToPreviewLine}
                    />
                  )}
              </div>
            )}
          </div>
        )}

        {/* ── Status Bar (text files only) ─────────────────────────────────── */}
        {!isImageFile && !loading && !fetchError && (
          <StatusBar
            language={language}
            lines={lineCount ?? 0}
            isDirty={isDirty}
            isSaving={isSaving}
          />
        )}
      </div>

      {/* ── Toast Notification ──────────────────────────────────────────── */}
      {toast && <Toast message={toast.message} type={toast.type} />}
    </>
  );
}

export function FileEditorDialog({
  entry,
  onClose,
  apiBasePath,
  rawApiBasePath,
  onDirtyChange,
}: {
  entry: PlaygroundEntry;
  onClose: () => void;
  apiBasePath?: string;
  rawApiBasePath?: string;
  onDirtyChange?: (path: string, isDirty: boolean) => void;
}) {
  return (
    <div
      className="fixed inset-0 z-50 flex items-center justify-center p-4 bg-black/40 dark:bg-black/60 "
      onClick={onClose}
    >
      <div
        onClick={(e) => e.stopPropagation()}
        className="w-full max-w-[92vw] h-[90vh] max-h-[calc(100vh-2rem)]"
      >
        <FileEditorPanel
          entry={entry}
          onClose={onClose}
          apiBasePath={apiBasePath}
          rawApiBasePath={rawApiBasePath}
          onDirtyChange={onDirtyChange}
        />
      </div>
    </div>
  );
}
