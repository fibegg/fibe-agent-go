import { mkdtempSync, rmSync } from 'node:fs';
import { readFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import path from 'node:path';
import { captureText, run } from './lib.mjs';

export const releaseSha = process.env.FIBE_RELEASE_SHA;
export const cliBuildPath = path.join(process.env.CI_RESULTS_DIR || '/results', 'cli-build.json');

export async function sourceRevision() {
  const sha = releaseSha || await captureText('git', ['-c', `safe.directory=${process.cwd()}`, 'rev-parse', 'HEAD']);
  if (!/^[0-9a-f]{40}$/.test(sha)) throw new Error('An exact Agent source SHA is required');
  return sha;
}

export async function buildContext() {
  if (!releaseSha) return process.cwd();
  const directory = mkdtempSync(path.join(tmpdir(), 'fibe-release-context-'));
  process.once('exit', () => rmSync(directory, { recursive: true, force: true }));
  await run('tar', ['-xf', '/release/source.tar', '-C', directory]);
  return directory;
}

export async function resolvedCliBuild() {
  const result = JSON.parse(await readFile(cliBuildPath, 'utf8'));
  if (result.agentSha !== await sourceRevision()) throw new Error('SDK resolution belongs to another Agent revision');
  return result.cliBuild;
}
