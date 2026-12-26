/** jsdom checks MessageEventInit.source against a real Window, while the
 * parent in component tests is a spy or stand-in cross-origin WindowProxy. */
export function frameMessage(data: unknown, source = window.parent, origin = 'http://rails.test:3000'): MessageEvent {
  const event = new MessageEvent('message', { data, origin });
  Object.defineProperty(event, 'source', { value: source });
  return event;
}
