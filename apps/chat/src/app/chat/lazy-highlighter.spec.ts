import { expect, it, vi } from 'vitest';
import { createLazyHighlighter } from './lazy-highlighter';

it('shares an unsuccessful import, retries once, and ignores stale work and individual block failures', async () => {
  const root = document.createElement('div');
  root.innerHTML = '<pre><code>first</code><code>second</code></pre>';
  const detached = root.cloneNode(true) as HTMLElement;
  document.body.append(root, detached);
  const highlightCodeElement = vi.fn().mockImplementationOnce(() => { throw new Error('unknown language'); });
  const load = vi.fn().mockRejectedValueOnce(new Error('offline')).mockResolvedValue({highlightCodeElement});
  const highlight = createLazyHighlighter(load);
  try {
    await Promise.all([highlight(root, () => false), highlight(root, () => false)]);
    expect(load).toHaveBeenCalledTimes(1);
    expect(highlightCodeElement).not.toHaveBeenCalled();
    let cancelled = false;
    const work = [
      highlight(root, () => cancelled),
      highlight(detached, () => false),
      highlight(root, () => false),
    ];
    cancelled = true;
    detached.remove();
    await Promise.all(work);
    expect(load).toHaveBeenCalledTimes(2);
    expect(highlightCodeElement.mock.calls.map(([el]) => el.textContent)).toEqual(['first', 'second']);
    await highlight(root, () => false);
    expect(load).toHaveBeenCalledTimes(2);
    expect(highlightCodeElement).toHaveBeenCalledTimes(4);
  } finally {
    root.remove();
    detached.remove();
  }
});
