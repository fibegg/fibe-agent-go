import { describe, it, expect, beforeEach } from 'vitest';
import {
  renderMarkdown,
  clearMarkdownCache,
  getMarkdownCacheSize,
} from './markdown-cache';

describe('markdown-cache', () => {
  beforeEach(() => clearMarkdownCache());

  it('returns same result for same input', () => {
    const text = '**hello**';
    expect(renderMarkdown(text)).toBe(renderMarkdown(text));
  });

  it('returns different result for different input', () => {
    const a = renderMarkdown('**a**');
    const b = renderMarkdown('**b**');
    expect(a).not.toBe(b);
  });

  it('renders markdown to html', () => {
    const html = renderMarkdown('**bold**');
    expect(html).toContain('<strong>');
    expect(html).toContain('bold');
  });

  it('renders single newlines as line breaks', () => {
    const html = renderMarkdown('line1\nline2');
    expect(html).toContain('<br>');
    expect(html).toContain('line1');
    expect(html).toContain('line2');
  });

  it('renders fenced code block with language as pre and code with language class', () => {
    const html = renderMarkdown('```ts\nfunction test() {}\n```');
    expect(html).toContain('<pre>');
    expect(html).toMatch(/language-(ts|typescript)\b/);
    expect(html).toContain('function test() {}');
  });

  it('returns the same cached string reference on repeat renderMarkdown calls', () => {
    const text = '**cached**';
    const first = renderMarkdown(text);
    const second = renderMarkdown(text);
    expect(second).toBe(first);
  });

  it('passes block-level HTML pre through marked unchanged', () => {
    const raw = '<pre>function test() { return 1; }</pre>';
    expect(renderMarkdown(raw)).toBe(raw);
  });

  it('increments cache size after renderMarkdown', () => {
    renderMarkdown('unique-cache-key-1');
    expect(getMarkdownCacheSize()).toBeGreaterThan(0);
  });

  it('reports zero cache size after clearMarkdownCache', () => {
    renderMarkdown('unique-cache-key-2');
    clearMarkdownCache();
    expect(getMarkdownCacheSize()).toBe(0);
  });

  it('evicts oldest entries when over max size', () => {
    for (let i = 0; i < 250; i++) renderMarkdown(`text-${i}`);
    expect(getMarkdownCacheSize()).toBeLessThanOrEqual(200);
  });

  it('handles raw HTML tags in markdown input', () => {
    const input = '<script>alert("xss")</script>';
    const result = renderMarkdown(input);
    expect(typeof result).toBe('string');
    expect(result.length).toBeGreaterThan(0);
  });

  it('applies the same rendering policy to raw elements, Markdown URLs and cached output', () => {
    const source = [
      '<p style="color: red" onclick=ignored>visible</p>',
      '<svg><title>vector</title></svg>',
      '<form><button>action</button></form>',
      '',
      '[safe](https://example.com/guide) and [unsupported](custom:action)',
    ].join('\n');
    const template = document.createElement('template');
    for (let pass = 0; pass < 2; pass++) {
      template.innerHTML = renderMarkdown(source, 'same');
      const nodes = template.content;
      expect(nodes.querySelector('svg, form, button, [style], [onclick]')).toBeNull();
      expect(nodes.textContent).toContain('visible');
      expect(nodes.textContent).toContain('unsupported');
      expect([...nodes.querySelectorAll('a[href]')].map((a) => a.getAttribute('href')))
        .toEqual(['https://example.com/guide']);
    }
  });

  it('handles ampersands and quotes in markdown text', () => {
    const result = renderMarkdown('Tom & Jerry said "hello"');
    expect(result).toContain('Tom');
    expect(result).toContain('Jerry');
  });
});
