import { translate } from '../i18n';
/**
 * Lazy-loaded CodeMirror 6 editor factory.
 * Import this module dynamically to keep the editor out of the initial bundle.
 */

import {
  EditorView,
  keymap,
  lineNumbers,
  highlightActiveLine,
  highlightActiveLineGutter,
  drawSelection,
  dropCursor,
  rectangularSelection,
  crosshairCursor,
  highlightSpecialChars,
} from '@codemirror/view';
import {
  EditorState,
  Compartment,
  Prec,
  type Extension,
} from '@codemirror/state';
import {
  defaultKeymap,
  history,
  historyKeymap,
  indentWithTab,
} from '@codemirror/commands';
import {
  indentOnInput,
  bracketMatching,
  foldGutter,
  foldKeymap,
  syntaxHighlighting,
  defaultHighlightStyle,
} from '@codemirror/language';
import { closeBrackets, closeBracketsKeymap } from '@codemirror/autocomplete';
import { oneDark } from '@codemirror/theme-one-dark';
export const LANG_MAP: Record<string, () => Promise<Extension>> = {
  js: async () => (await import('@codemirror/lang-javascript')).javascript(),
  jsx: async () =>
    (await import('@codemirror/lang-javascript')).javascript({ jsx: true }),
  ts: async () =>
    (await import('@codemirror/lang-javascript')).javascript({
      typescript: true,
    }),
  tsx: async () =>
    (await import('@codemirror/lang-javascript')).javascript({
      jsx: true,
      typescript: true,
    }),
  mjs: async () => (await import('@codemirror/lang-javascript')).javascript(),
  cjs: async () => (await import('@codemirror/lang-javascript')).javascript(),
  mts: async () =>
    (await import('@codemirror/lang-javascript')).javascript({
      typescript: true,
    }),
  cts: async () =>
    (await import('@codemirror/lang-javascript')).javascript({
      typescript: true,
    }),
  md: async () => (await import('@codemirror/lang-markdown')).markdown(),
  mdx: async () => (await import('@codemirror/lang-markdown')).markdown(),
  css: async () => (await import('@codemirror/lang-css')).css(),
  scss: async () =>
    (await import('@codemirror/lang-sass')).sass({ indented: false }),
  sass: async () =>
    (await import('@codemirror/lang-sass')).sass({ indented: true }),
  less: async () => (await import('@codemirror/lang-css')).css(),
  html: async () => (await import('@codemirror/lang-html')).html(),
  htm: async () => (await import('@codemirror/lang-html')).html(),
  vue: async () => (await import('@codemirror/lang-vue')).vue(),
  py: async () => (await import('@codemirror/lang-python')).python(),
  pyw: async () => (await import('@codemirror/lang-python')).python(),
  rs: async () => (await import('@codemirror/lang-rust')).rust(),
  sql: async () => (await import('@codemirror/lang-sql')).sql(),
  json: async () => (await import('@codemirror/lang-json')).json(),
  json5: async () => (await import('@codemirror/lang-json')).json(),
  java: async () => (await import('@codemirror/lang-java')).java(),
  kt: async () => (await import('@codemirror/lang-java')).java(),
  kts: async () => (await import('@codemirror/lang-java')).java(),
  cpp: async () => (await import('@codemirror/lang-cpp')).cpp(),
  cc: async () => (await import('@codemirror/lang-cpp')).cpp(),
  cxx: async () => (await import('@codemirror/lang-cpp')).cpp(),
  c: async () => (await import('@codemirror/lang-cpp')).cpp(),
  h: async () => (await import('@codemirror/lang-cpp')).cpp(),
  hpp: async () => (await import('@codemirror/lang-cpp')).cpp(),
  go: async () => (await import('@codemirror/lang-go')).go(),
  yaml: async () => (await import('@codemirror/lang-yaml')).yaml(),
  yml: async () => (await import('@codemirror/lang-yaml')).yaml(),
  xml: async () => (await import('@codemirror/lang-xml')).xml(),
  svg: async () => (await import('@codemirror/lang-xml')).xml(),
  toml: async () => (await import('@codemirror/lang-xml')).xml(),
  php: async () => (await import('@codemirror/lang-php')).php(),
};

export async function getLanguageExtension(
  filename: string,
): Promise<Extension | null> {
  const base = filename.includes('/')
    ? filename.slice(filename.lastIndexOf('/') + 1)
    : filename;
  if (base === 'Dockerfile' || base.startsWith('Dockerfile.')) return null;
  const ext = base.includes('.')
    ? base.slice(base.lastIndexOf('.') + 1).toLowerCase()
    : '';
  const loader = LANG_MAP[ext];
  if (!loader) return null;
  try {
    return await loader();
  } catch (error) {
    console.error(`Failed to load language extension for .${ext}:`, error);
    return null;
  }
}

const LABEL_MAP: Record<string, string> = {
  js: 'JavaScript',
  jsx: 'JavaScript (JSX)',
  ts: 'TypeScript',
  tsx: 'TypeScript (TSX)',
  mjs: 'JavaScript',
  cjs: 'JavaScript',
  mts: 'TypeScript',
  cts: 'TypeScript',
  md: 'Markdown',
  mdx: 'MDX',
  css: 'CSS',
  scss: 'SCSS',
  sass: 'Sass',
  less: 'Less',
  html: 'HTML',
  htm: 'HTML',
  vue: 'Vue',
  py: 'Python',
  pyw: 'Python',
  rs: 'Rust',
  go: 'Go',
  sql: 'SQL',
  json: 'JSON',
  json5: 'JSON5',
  java: 'Java',
  kt: 'Kotlin',
  kts: 'Kotlin',
  cpp: 'C++',
  cc: 'C++',
  cxx: 'C++',
  c: 'C',
  h: 'C/C++ Header',
  hpp: 'C++ Header',
  yaml: 'YAML',
  yml: 'YAML',
  xml: 'XML',
  svg: 'SVG',
  toml: 'TOML',
  php: 'PHP',
};

export function getLanguageLabel(filename: string): string {
  const base = filename.includes('/')
    ? filename.slice(filename.lastIndexOf('/') + 1)
    : filename;
  if (base === 'Dockerfile' || base.startsWith('Dockerfile.'))
    return 'Dockerfile';
  const ext = base.includes('.')
    ? base.slice(base.lastIndexOf('.') + 1).toLowerCase()
    : '';
  return LABEL_MAP[ext] ?? (ext ? ext.toUpperCase() : translate('common.plainText'));
}

const FONT_FAMILY =
  "'JetBrains Mono Variable', 'JetBrains Mono', 'Fira Code', 'Cascadia Code', 'SF Mono', Menlo, Monaco, 'Courier New', monospace";

function buildTheme(dark: boolean): Extension {
  return Prec.highest(
    EditorView.theme(
      {
        '&': {
          backgroundColor: 'var(--card)',
          color: 'var(--foreground)',
          height: '100%',
          fontSize: '13px',
          fontFamily: FONT_FAMILY,
        },
        '.cm-content': { padding: '8px 0', caretColor: 'var(--foreground)' },
        '.cm-scroller': {
          backgroundColor: 'var(--card)',
          color: 'var(--foreground)',
        },
        '&.cm-focused': { outline: 'none' },
        '&.cm-focused .cm-cursor': { borderLeftColor: 'var(--foreground)' },
        '&.cm-focused .cm-selectionBackground, .cm-selectionBackground': {
          backgroundColor:
            'color-mix(in srgb, var(--foreground) 18%, transparent)',
        },
        '.cm-gutters': {
          backgroundColor: 'var(--muted)',
          color: 'var(--muted-foreground)',
          border: 'none',
          borderRight: '1px solid var(--border)',
          paddingRight: '8px',
          minWidth: '48px',
        },
        '.cm-lineNumbers': { color: 'var(--muted-foreground)' },
        '.cm-activeLine': { backgroundColor: 'var(--muted)' },
        '.cm-activeLineGutter': {
          backgroundColor: 'var(--muted)',
          color: 'var(--foreground)',
        },
        '.cm-foldGutter span': { color: 'var(--muted-foreground)' },
        '.cm-matchingBracket': {
          backgroundColor: 'var(--muted)',
          outline: '1px solid var(--border)',
        },
      },
      { dark },
    ),
  );
}

export type EditorHandle = {
  view: EditorView;
  setContent: (content: string) => void;
  setReadOnly: (readOnly: boolean) => void;
  setTheme: (dark: boolean) => void;
  getContent: () => string;
  scrollToLine: (lineNumber: number) => void;
  searchInFile: (
    query: string,
    direction: 'next' | 'previous',
  ) => { current: number; total: number };
  focus: () => void;
  destroy: () => void;
};

function getSearchMatches(
  content: string,
  query: string,
): Array<{ from: number; to: number }> {
  const normalizedQuery = query.trim().toLowerCase();
  if (!normalizedQuery) return [];

  const normalizedContent = content.toLowerCase();
  const matches: Array<{ from: number; to: number }> = [];
  let from = 0;
  while (from <= normalizedContent.length) {
    const index = normalizedContent.indexOf(normalizedQuery, from);
    if (index < 0) break;
    matches.push({ from: index, to: index + normalizedQuery.length });
    from = index + Math.max(1, normalizedQuery.length);
  }
  return matches;
}

export function createEditor({
  parent,
  content,
  filename,
  isDark,
  readOnly,
  onChange,
  onSave,
}: {
  parent: HTMLElement;
  content: string;
  filename: string;
  isDark: boolean;
  readOnly: boolean;
  onChange?: (content: string) => void;
  onSave?: (content: string) => void;
}): EditorHandle {
  const themeCompartment = new Compartment();
  const readOnlyCompartment = new Compartment();
  const langCompartment = new Compartment();

  const extensions: Extension[] = [
    highlightSpecialChars(),
    history(),
    drawSelection(),
    dropCursor(),
    EditorState.allowMultipleSelections.of(true),
    indentOnInput(),
    syntaxHighlighting(defaultHighlightStyle, { fallback: true }),
    bracketMatching(),
    closeBrackets(),
    rectangularSelection(),
    crosshairCursor(),
    highlightActiveLine(),
    highlightActiveLineGutter(),
    lineNumbers(),
    foldGutter(),
    // NOTE: cast required to resolve @codemirror/view dual-version type conflict caused by
    // bun's .bun/ nested package isolation (@codemirror/autocomplete pulls view@6.40.0 while
    // the hoisted top-level is view@6.41.1). The types are structurally identical.
    keymap.of([
      ...closeBracketsKeymap,
      ...defaultKeymap,
      ...historyKeymap,
      ...foldKeymap,
      indentWithTab,
    ] as Parameters<typeof keymap.of>[0]),
    keymap.of([
      {
        key: 'Mod-s',
        run(view) {
          onSave?.(view.state.doc.toString());
          return true;
        },
      },
    ]),
    EditorView.updateListener.of((u) => {
      if (u.docChanged) onChange?.(u.state.doc.toString());
    }),
    EditorView.lineWrapping,
    themeCompartment.of(
      isDark ? [oneDark, buildTheme(true)] : [buildTheme(false)],
    ),
    readOnlyCompartment.of(EditorState.readOnly.of(readOnly)),
    langCompartment.of([]),
  ];

  const view = new EditorView({
    state: EditorState.create({ doc: content, extensions }),
    parent,
  });

  let isDestroyed = false;

  getLanguageExtension(filename)
    .then((ext) => {
      if (ext && !isDestroyed) {
        view.dispatch({ effects: langCompartment.reconfigure(ext) });
      }
    })
    .catch((err) => {
      console.error('Failed to load language extension:', err);
    });

  return {
    view,
    setContent: (c: string) =>
      view.dispatch({
        changes: { from: 0, to: view.state.doc.length, insert: c },
      }),
    setReadOnly: (ro: boolean) =>
      view.dispatch({
        effects: readOnlyCompartment.reconfigure(EditorState.readOnly.of(ro)),
      }),
    setTheme: (dark: boolean) =>
      view.dispatch({
        effects: themeCompartment.reconfigure(
          dark ? [oneDark, buildTheme(true)] : [buildTheme(false)],
        ),
      }),
    getContent: () => view.state.doc.toString(),
    scrollToLine: (lineNumber: number) => {
      const line = view.state.doc.line(
        Math.max(1, Math.min(lineNumber, view.state.doc.lines)),
      );
      view.dispatch({
        selection: { anchor: line.from },
        effects: EditorView.scrollIntoView(line.from, { y: 'center' }),
      });
      view.focus();
    },
    searchInFile: (query: string, direction: 'next' | 'previous') => {
      const matches = getSearchMatches(view.state.doc.toString(), query);
      if (matches.length === 0) return { current: 0, total: 0 };

      const selection = view.state.selection.main;
      const cursor = direction === 'next' ? selection.to : selection.from;
      let matchIndex = matches.findIndex((match) => match.from >= cursor);
      if (direction === 'next') {
        if (!selection.empty) {
          matchIndex = matches.findIndex((match) => match.from > cursor);
        }
        if (matchIndex < 0) matchIndex = 0;
      } else {
        const previousIndex =
          matches.findIndex((match) => match.from >= cursor) - 1;
        matchIndex = previousIndex >= 0 ? previousIndex : matches.length - 1;
      }

      const match = matches[matchIndex];
      view.dispatch({
        selection: { anchor: match.from, head: match.to },
        effects: EditorView.scrollIntoView(match.from, { y: 'center' }),
      });
      return { current: matchIndex + 1, total: matches.length };
    },
    focus: () => view.focus(),
    destroy: () => {
      isDestroyed = true;
      view.destroy();
    },
  };
}
