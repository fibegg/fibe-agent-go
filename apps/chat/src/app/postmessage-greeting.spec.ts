import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';

function messageFromParent(init: MessageEventInit): MessageEvent {
  const event = new MessageEvent('message', init);
  Object.defineProperty(event, 'source', { value: window.parent });
  return event;
}

describe('postmessage-greeting', () => {
  beforeEach(() => {
    vi.resetModules();
    vi.useFakeTimers();
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
    vi.resetModules();
    vi.unstubAllGlobals();
  });

  it('rejects child and sourceless messages without consuming the parent greeting slot', async () => {
    vi.stubGlobal('parent', {} as Window);
    const { consumeGreeting } = await import('./postmessage-greeting');
    const data = { action: 'initial_greeting', text: 'child' };
    const event = new MessageEvent('message', { data });
    Object.defineProperty(event, 'source', { value: {} });
    window.dispatchEvent(event);
    window.dispatchEvent(new MessageEvent('message', { data }));
    window.dispatchEvent(
      messageFromParent({ data: { ...data, text: 'parent' } }),
    );
    expect(consumeGreeting()).toBe('parent');
  });

  it('does not attach listener when window === window.parent (default jsdom)', async () => {
    const addSpy = vi.spyOn(window, 'addEventListener');
    await import('./postmessage-greeting');
    const messageCalls = addSpy.mock.calls.filter(
      ([type]) => type === 'message',
    );
    expect(messageCalls).toHaveLength(0);
  });

  it('stores greeting text from valid initial_greeting message', async () => {
    const fakeParent = {} as Window;
    vi.stubGlobal('parent', fakeParent);

    const { consumeGreeting } = await import('./postmessage-greeting');

    window.dispatchEvent(
      messageFromParent({
        data: { action: 'initial_greeting', text: '[SYSCHECK]' },
      }),
    );

    expect(consumeGreeting()).toBe('[SYSCHECK]');
  });

  it('consumeGreeting returns text once then returns null', async () => {
    const fakeParent = {} as Window;
    vi.stubGlobal('parent', fakeParent);

    const { consumeGreeting } = await import('./postmessage-greeting');

    window.dispatchEvent(
      messageFromParent({
        data: { action: 'initial_greeting', text: '[SYSCHECK]' },
      }),
    );

    expect(consumeGreeting()).toBe('[SYSCHECK]');
    expect(consumeGreeting()).toBeNull();
  });

  it('only stores the first greeting (ignores retries)', async () => {
    const fakeParent = {} as Window;
    vi.stubGlobal('parent', fakeParent);

    const { consumeGreeting } = await import('./postmessage-greeting');

    window.dispatchEvent(
      messageFromParent({
        data: { action: 'initial_greeting', text: 'first' },
      }),
    );
    window.dispatchEvent(
      messageFromParent({
        data: { action: 'initial_greeting', text: 'second' },
      }),
    );

    expect(consumeGreeting()).toBe('first');
  });

  it('ignores empty greetings and retries after a page consumed the first one', async () => {
    vi.stubGlobal('parent', {} as Window);
    const { consumeGreeting, peekGreeting } = await import('./postmessage-greeting');
    const deliver = (text: string) => window.dispatchEvent(
      messageFromParent({ data: { action: 'initial_greeting', text } }),
    );
    expect(consumeGreeting()).toBeNull();
    deliver('');
    deliver('  first  ');
    expect(consumeGreeting()).toBe('  first  ');
    deliver('  first  ');
    expect(peekGreeting()).toBeNull();
    expect(consumeGreeting()).toBeNull();
  });

  it('ignores messages with wrong action', async () => {
    const fakeParent = {} as Window;
    vi.stubGlobal('parent', fakeParent);

    const { consumeGreeting } = await import('./postmessage-greeting');

    window.dispatchEvent(
      messageFromParent({
        data: { action: 'auto_auth', text: '[SYSCHECK]' },
      }),
    );

    expect(consumeGreeting()).toBeNull();
  });

  it('ignores messages with non-string text', async () => {
    const fakeParent = {} as Window;
    vi.stubGlobal('parent', fakeParent);

    const { consumeGreeting } = await import('./postmessage-greeting');

    window.dispatchEvent(
      messageFromParent({
        data: { action: 'initial_greeting', text: 42 },
      }),
    );

    expect(consumeGreeting()).toBeNull();
  });

  it('ignores messages with null data', async () => {
    const fakeParent = {} as Window;
    vi.stubGlobal('parent', fakeParent);

    const { consumeGreeting } = await import('./postmessage-greeting');

    window.dispatchEvent(messageFromParent({ data: null }));

    expect(consumeGreeting()).toBeNull();
  });

  it('peekGreeting returns text without consuming it', async () => {
    const fakeParent = {} as Window;
    vi.stubGlobal('parent', fakeParent);

    const { peekGreeting, consumeGreeting } = await import(
      './postmessage-greeting'
    );

    window.dispatchEvent(
      messageFromParent({
        data: { action: 'initial_greeting', text: '[SYSCHECK]' },
      }),
    );

    expect(peekGreeting()).toBe('[SYSCHECK]');
    expect(peekGreeting()).toBe('[SYSCHECK]'); // still there
    expect(consumeGreeting()).toBe('[SYSCHECK]'); // consumed
    expect(peekGreeting()).toBeNull(); // now gone
  });
});
