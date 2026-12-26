import { afterEach, describe, expect, it, vi } from 'vitest';
import { frameMessage } from './frame-message-fixture';
import { isParentMessage } from './parent-message';

describe('parent frame identity', () => {
  afterEach(() => {
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it('does not trust standalone or sourceless messages', () => {
    expect(isParentMessage(frameMessage({}))).toBe(false);
    vi.stubGlobal('parent', {});
    expect(isParentMessage(new MessageEvent('message'))).toBe(false);
  });

  it('compares the full origin, ignores referrer paths and rejects malformed referrers', () => {
    vi.stubGlobal('parent', {});
    const referrer = vi.spyOn(document, 'referrer', 'get').mockReturnValue('http://rails.test:3000/path');
    expect(isParentMessage(frameMessage({}))).toBe(true);
    for (const other of ['https://rails.test:3000', 'http://rails.test', 'null', '']) {
      expect(isParentMessage(frameMessage({}, window.parent, other))).toBe(false);
    }
    referrer.mockReturnValue('invalid');
    expect(isParentMessage(frameMessage({}))).toBe(false);
    referrer.mockReturnValue('');
    expect(isParentMessage(frameMessage({}))).toBe(true);
    expect(isParentMessage(frameMessage({}, window))).toBe(false);
  });

  it('uses the immediate ancestor origin after in-frame navigation', () => {
    vi.stubGlobal('parent', {});
    vi.spyOn(document, 'referrer', 'get').mockReturnValue('https://chat.test/previous');
    const location = window.location;
    Object.defineProperty(location, 'ancestorOrigins', {
      value: ['http://rails.test:3000', 'https://other.test'],
      configurable: true,
    });
    try {
      expect(isParentMessage(frameMessage({}))).toBe(true);
      expect(isParentMessage(frameMessage({}, window.parent, 'https://other.test'))).toBe(false);
    } finally {
      Reflect.deleteProperty(location, 'ancestorOrigins');
    }
  });
});
