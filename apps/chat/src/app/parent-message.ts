/** Only the immediate embedding window can drive Chat. A frame can be
 * cross-origin. Use the browser's parent origin where available and the
 * embedding URL as a fallback. With no-referrer and no ancestorOrigins,
 * the WindowProxy is the only parent identity the browser gives us. */
export function isParentMessage(event: MessageEvent): boolean {
  if (window.parent === window || event.source !== window.parent) return false;
  const parentOrigin = window.location.ancestorOrigins?.[0];
  if (parentOrigin) return event.origin === parentOrigin;
  if (!document.referrer) return true;
  try {
    return event.origin === new URL(document.referrer).origin;
  } catch {
    return false;
  }
}
