function parentOrigin(): string | null {
  const parent = window.location.ancestorOrigins?.[0];
  if (parent) return parent;
  if (!document.referrer) return null;
  try {
    return new URL(document.referrer).origin;
  } catch {
    return '';
  }
}

/** With no-referrer and no ancestorOrigins, the immediate WindowProxy
 * is the only parent identity the browser gives us. */
export function isParentMessage(event: MessageEvent): boolean {
  if (window.parent === window || event.source !== window.parent) return false;
  const origin = parentOrigin();
  return origin === null || (origin !== '' && event.origin === origin);
}

/** Only discovery messages without user data can use the wildcard. */
export function parentMessageTarget(kind: 'data' | 'discovery' = 'data'): string {
  const origin = parentOrigin();
  if (origin && origin !== 'null') return origin;
  return kind === 'discovery' ? '*' : window.location.origin;
}
