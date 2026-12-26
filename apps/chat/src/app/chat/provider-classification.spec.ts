import { describe, expect, it } from 'vitest';
import { detectProviderAuthFailure } from '@shared/provider-auth-errors';
import { resolveAgentMode } from '@shared/agent-mode.constants';

describe('provider output classification', () => {
  it.each([
    'SyntaxError: Unexpected token\ninvalid input',
    'key not present\r\nmissing file',
    'read 401 lines and wrote 403',
    'File test.go:401',
  ])('does not infer authentication loss from %s', (output) => {
    expect(detectProviderAuthFailure('Test', output)).toBeNull();
  });

  it.each([
    'HTTP 401', 'status: 403', '{"error":{"statusCode":401}}', 'invalid token',
  ])('recognizes explicit provider errors in %s', (output) => {
    expect(detectProviderAuthFailure('Test', output)).not.toBeNull();
  });

  it('only resolves registered Agent modes', () => {
    expect(resolveAgentMode('constructor')).toBeNull();
    expect(resolveAgentMode('__proto__')).toBeNull();
    expect(resolveAgentMode('build')).toBe('Building...');
  });
});
