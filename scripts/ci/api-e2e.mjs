import { spawn, spawnSync } from 'node:child_process';
import { existsSync } from 'node:fs';
import { mkdir, mkdtemp, readFile, rm, writeFile } from 'node:fs/promises';
import { once } from 'node:events';
import { createServer } from 'node:net';
import { tmpdir } from 'node:os';
import path from 'node:path';
import { setTimeout as sleep } from 'node:timers/promises';
import { fileURLToPath } from 'node:url';

const repoRoot = fileURLToPath(new URL('../../', import.meta.url));
const project = fileURLToPath(new URL('../../apps/e2e-api/', import.meta.url));
const prebuiltBin = path.join(repoRoot, 'bin', 'fibe-agent');
const fixture = await mkdtemp(path.join(tmpdir(), 'fibe-api-e2e-'));
const agentBin = existsSync(prebuiltBin) ? prebuiltBin : path.join(fixture, 'fibe-agent');
if (!existsSync(prebuiltBin)) {
  const buildRes = spawnSync('go', ['build', '-trimpath', '-o', agentBin, './cmd/fibe-agent'], {
    cwd: repoRoot,
    stdio: 'inherit',
  });
  if (buildRes.status !== 0) throw new Error('Failed to build Go fibe-agent binary for E2E');
}
let agent;
let test;

function stop(signal) {
  test?.kill(signal);
  agent?.kill(signal);
}
const onTerm = () => stop('SIGTERM');
const onInt = () => stop('SIGINT');
process.on('SIGTERM', onTerm);
process.on('SIGINT', onInt);
try {
  const listener = createServer();
  listener.listen(0, '127.0.0.1');
  await once(listener, 'listening');
  const port = listener.address().port;
  await new Promise((resolve, reject) => listener.close(error => error ? reject(error) : resolve()));
  const original = await readFile(path.join(project, 'fixtures/fibe-settings.e2e.yml'), 'utf8');
  await writeFile(path.join(fixture, 'fibe.yml'), original
    .replace(/^dataDir:.*$/m, `dataDir: ${fixture}/data`));
  const playgrounds = path.join(fixture, 'playgrounds');
  await mkdir(playgrounds);
  const env = { PATH: process.env.PATH, HOME: process.env.HOME, TMPDIR: process.env.TMPDIR,
    PORT: String(port), HOST: '127.0.0.1', PLAYGROUNDS_DIR: playgrounds, MOCK_ECHO_PROMPT: 'true', NODE_ENV: 'production' };
  agent = spawn(agentBin, [], { cwd: fixture, env, stdio: 'inherit' });
  const closed = once(agent, 'close');
  const deadline = Date.now() + 90_000;
  while (true) {
    if (agent.exitCode !== null || agent.signalCode !== null || Date.now() >= deadline) {
      throw new Error('API did not start for E2E');
    }
    const ready = await fetch(`http://127.0.0.1:${port}/api/health`, { signal: AbortSignal.timeout(1000) })
      .then(reply => reply.ok, () => false);
    if (ready) break;
    await sleep(250);
  }
  test = spawn('bun', ['test', '--timeout', '30000', '--preload', './src/support/test-setup.ts', './src/api/api.spec.ts'],
    { cwd: project, env, stdio: 'inherit' });
  const [code] = await once(test, 'close');
  if (code !== 0) throw new Error('API E2E failed');
  agent.kill('SIGTERM');
  const timer = setTimeout(() => agent.kill('SIGKILL'), 10_000);
  try { await closed; } finally { clearTimeout(timer); }
} finally {
  process.off('SIGTERM', onTerm);
  process.off('SIGINT', onInt);
  if (agent && agent.exitCode === null && agent.signalCode === null) {
    const closed = once(agent, 'close');
    agent.kill('SIGTERM');
    const timer = setTimeout(() => agent.kill('SIGKILL'), 10_000);
    try { await closed; } finally { clearTimeout(timer); }
  }
  await rm(fixture, { recursive: true, force: true });
}
