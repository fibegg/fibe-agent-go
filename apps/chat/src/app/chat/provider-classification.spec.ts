import { isRetryableError } from './chat-state';
import { describe, expect, it } from 'vitest';
import { detectProviderAuthFailure, detectProviderFailure } from '@shared/provider-auth-errors';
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

it.each(['HTTP 429.5', '{"status":429.5}', '{"statusCode":"403.3"}', 'status: 401.1'])(
  'does not block retry for a fractional diagnostic %s', (raw) => {
    expect(detectProviderFailure(raw)).toBeNull();
    expect(isRetryableError(raw)).toBe(true);
  },
);

it.each([
  ['HTTP 429. Try later', 'rate_limit'],
  ['HTTP 429.5 then status: 401', 'auth'],
  ['{"status":429.0}', 'rate_limit'],
  ['quota exhausted', 'quota'],
  ['rate limit reached', 'rate_limit'],
])('classifies a provider status or summary before retrying %s', (raw, kind) => {
  expect(detectProviderFailure(raw)?.kind).toBe(kind);
  expect(isRetryableError(raw)).toBe(false);
});
