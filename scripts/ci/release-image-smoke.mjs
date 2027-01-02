import { chmod, mkdir, mkdtemp, readFile, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import path from 'node:path';
import { setTimeout as sleep } from 'node:timers/promises';
import { captureText, run } from './lib.mjs';

const dataDir = '/tmp/fibe-image-smoke';
const password = 'local-image-smoke';
const legacyBody = 'history retained from the previous runtime';

export async function smokeReleaseImage(image, platform, cliVersion, provider, commands = { run, captureText }) {
  const { run, captureText } = commands;
  const runtimeSmoke = await readFile(new URL('./runtime-smoke.mjs', import.meta.url));
  const emulation = process.arch === 'x64' && platform === 'linux/arm64'
    ? ['-e', 'FIBE_SMOKE_EMULATED_ARM64=1']
    : process.arch === 'arm64' && platform === 'linux/amd64'
      ? ['-e', 'FIBE_SMOKE_EMULATED_AMD64=1'] : [];
  await run('docker', ['run', '--rm', '--network', 'none', '--platform', platform, ...emulation, '--entrypoint', 'node', '-i', image, '--input-type=module'], { input: runtimeSmoke });

  const fixture = await mkdtemp(path.join(tmpdir(), 'fibe-image-smoke-'));
  let container;
  try {
    await chmod(fixture, 0o777);
    await mkdir(path.join(fixture, 'default'));
    await chmod(path.join(fixture, 'default'), 0o777);
    await writeFile(path.join(fixture, 'fibe.yml'), [
      `agentPassword: ${password}`, `agentProvider: ${JSON.stringify(provider)}`, `dataDir: ${dataDir}`, `cliVersion: '${cliVersion}'`,
      'fibeSyncEnabled: false', '',
    ].join('\n'));
    await writeFile(path.join(fixture, 'default', 'messages.json'), JSON.stringify([
      { id: 'legacy-fixture', role: 'assistant', body: legacyBody, created_at: '2020-01-01T00:00:00.000Z' },
    ]));
    container = await captureText('docker', ['create', '--network', 'none', '--platform', platform,
      '-e', `DATA_DIR=${dataDir}`, '-e', 'PORT=3000', image]);
    await run('docker', ['cp', fixture, `${container}:${dataDir}`]);
    await run('docker', ['cp', path.join(fixture, 'fibe.yml'), `${container}:/app/fibe.yml`]);
    await run('docker', ['start', container]);
    // Concurrent emulated boots spend most of their time compiling Node modules.
    // The provider, access-control and retained-history assertions stay identical.
    const requestTimeout = emulation.length ? 20_000 : 2000;
    const probe = `
      const base = 'http://127.0.0.1:3000/api';
      const config = await fetch(base + '/runtime-config', { signal: AbortSignal.timeout(${requestTimeout}) });
      if (!config.ok) process.exit(1);
      const runtime = await config.json();
      if (runtime.requestReplyLink !== true || runtime.agentProvider !== ${JSON.stringify(provider)}) process.exit(1);
      const unauthenticated = await fetch(base + '/conversations/default/messages', { signal: AbortSignal.timeout(${requestTimeout}) });
      if (unauthenticated.status !== 401) process.exit(1);
      const history = await fetch(base + '/conversations/default/messages', {
        headers: { authorization: 'Bearer ${password}' }, signal: AbortSignal.timeout(${requestTimeout}),
      });
      if (!history.ok || !(await history.json()).some(row => row.body === '${legacyBody}' && !row.requestId)) process.exit(1);
    `;
    const deadline = Date.now() + (emulation.length ? 420_000 : 90_000);
    while (Date.now() < deadline) {
      const ready = await captureText('docker', ['exec', container, 'node', '--input-type=module', '-e', probe])
        .then(() => true, () => false);
      if (ready) {
        console.log(`--> Old-history boot and runtime smoke passed for ${image} on ${platform}`);
        return;
      }
      if (await captureText('docker', ['inspect', '--format', '{{.State.Running}}', container]) !== 'true') break;
      await sleep(emulation.length ? 5000 : 1000);
    }
    throw new Error(`Image boot or retained-history smoke failed for ${image} on ${platform}`);
  } finally {
    try { if (container) await run('docker', ['rm', '-f', container]); }
    finally { await rm(fixture, { recursive: true, force: true }); }
  }
}
