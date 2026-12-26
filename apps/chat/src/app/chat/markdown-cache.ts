import DOMPurify from 'dompurify';
import { marked } from 'marked';

marked.setOptions({ gfm: true, breaks: true });

const MAX_CACHE_SIZE = 200;

function escapeHtml(str: string): string {
  return str
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;');
}

// Keep the formatting emitted by marked, including GFM tables and fenced
// code. Parse the rendered HTML before caching so raw HTML and generated links
// pass through the same element, attribute and URL checks.
function sanitizeHtml(html: string): string {
  return DOMPurify.sanitize(html, {
    ALLOWED_TAGS: [
      'a', 'b', 'blockquote', 'br', 'code', 'del', 'em', 'h1', 'h2', 'h3',
      'h4', 'h5', 'h6', 'hr', 'i', 'img', 'li', 'ol', 'p', 'pre', 's',
      'strong', 'sub', 'sup', 'table', 'tbody', 'td', 'th', 'thead', 'tr',
      'ul',
    ],
    ALLOWED_ATTR: ['align', 'alt', 'class', 'href', 'src', 'start', 'title'],
    ALLOW_DATA_ATTR: false,
    ALLOW_ARIA_ATTR: false,
  });
}

interface CacheEntry {
  html: string;
  sourceText: string;
}

const cache = new Map<string, CacheEntry>();

function evictOldest(): void {
  const firstKey = cache.keys().next().value;
  if (firstKey !== undefined) cache.delete(firstKey);
}

export function renderMarkdown(text: string, cacheKey?: string): string {
  const key = cacheKey ?? text;
  const existing = cache.get(key);
  
  if (existing && existing.sourceText === text) {
    return existing.html;
  }
  
  try {
    const out = marked.parse(text);
    const html = typeof out === 'string' ? sanitizeHtml(out) || escapeHtml(text) : escapeHtml(text);
    if (!cache.has(key) && cache.size >= MAX_CACHE_SIZE) evictOldest();
    cache.set(key, { html, sourceText: text });
    return html;
  } catch {
    return escapeHtml(text);
  }
}

export function clearMarkdownCache(): void {
  cache.clear();
}

export function getMarkdownCacheSize(): number {
  return cache.size;
}
