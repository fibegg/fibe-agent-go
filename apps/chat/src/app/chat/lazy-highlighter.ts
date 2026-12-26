interface Highlighter {
  highlightCodeElement: (element: HTMLElement) => void;
}

/** Share one import, but allow a later render to retry a missing chunk. */
export function createLazyHighlighter(load: () => Promise<Highlighter>) {
  let loading: Promise<Highlighter> | undefined;
  return async (root: HTMLElement, shouldAbort: () => boolean): Promise<void> => {
    if (shouldAbort() || !root.isConnected || !root.querySelector('pre code')) return;
    const pending = loading ??= load();
    let module: Highlighter;
    try {
      module = await pending;
    } catch {
      if (loading === pending) loading = undefined;
      return;
    }
    for (const el of root.querySelectorAll<HTMLElement>('pre code')) {
      if (shouldAbort() || !root.isConnected) return;
      try {
        module.highlightCodeElement(el);
      } catch {
        // Keep plain text for this block and continue with the rest.
      }
    }
  };
}
