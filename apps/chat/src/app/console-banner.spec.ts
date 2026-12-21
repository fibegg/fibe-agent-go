import { describe, it, expect, vi, afterEach } from 'vitest';
import { logConsoleBanner } from './console-banner';

describe('logConsoleBanner', () => {
  afterEach(() => {
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it('calls console.log once', () => {
    vi.stubGlobal('__APP_VERSION__', '1.0.0');
    const logSpy = vi.spyOn(console, 'log').mockImplementation(() => undefined);
    logConsoleBanner();
    expect(logSpy).toHaveBeenCalledTimes(1);
  });

  it('passes the lowercase fibe. wordmark, Fibe Agent, version, and repo URL', () => {
    const logSpy = vi.spyOn(console, 'log').mockImplementation(() => undefined);
    logConsoleBanner();
    const firstArg = logSpy.mock.calls[0][0];
    expect(typeof firstArg).toBe('string');
    expect(firstArg).toContain('fibe.');
    expect(firstArg).toContain('Fibe Agent');
    expect(firstArg).toMatch(/v\d+\.\d+\.\d+/);
    expect(firstArg).toContain('https://github.com/fibegg/fibe-agent-go');
    expect(firstArg).not.toContain('██');
    expect(firstArg).not.toContain('FIBE');
  });

  it('styles the wordmark in Fibe Indigo (#4F46E5) without legacy green or cyan', () => {
    const logSpy = vi.spyOn(console, 'log').mockImplementation(() => undefined);
    logConsoleBanner();
    const [, wordmarkStyle, ...restStyles] = logSpy.mock.calls[0];
    expect(logSpy.mock.calls[0].length).toBe(4);
    expect(wordmarkStyle).toContain('#4F46E5');
    const allStyles = [wordmarkStyle, ...restStyles].join(' ');
    expect(allStyles).not.toContain('#79d44e');
    expect(allStyles).not.toContain('#0ea5e9');
  });
});
