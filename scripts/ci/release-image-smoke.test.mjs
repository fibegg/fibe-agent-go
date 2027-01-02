import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import { smokeReleaseImage } from './release-image-smoke.mjs';

const pipeline = await readFile(new URL('../../ci.yml', import.meta.url), 'utf8');

test('provider builds pass TAG_NAME to the release smoke', async () => {
  const source = await readFile(new URL('./build-provider.mjs', import.meta.url), 'utf8');
  assert.match(source, /const tagName = process\.env\.TAG_NAME;/);
  assert.match(source, /await smokeReleaseImage\(image, platform, cliBuild\.version, tagName\);/);
});

for (const [job, provider] of [
  ['ci-build-gemini', 'gemini'],
  ['ci-build-antigravity', 'antigravity'],
  ['ci-build-claude', 'claude-code'],
  ['ci-build-codex', 'openai-codex'],
  ['ci-build-opencode', 'opencode'],
  ['ci-build-pi', 'pi'],
  ['ci-build-cursor', 'cursor'],
]) {
  test(`${job} configures and probes the guarded ${provider} runtime`, async () => {
    const config = pipeline.match(new RegExp(`^  ${job}:\\r?\\n((?: {4}[^\\n]*\\n)+)`, 'm'))?.[1];
    const tagName = config?.match(/^ {6}TAG_NAME: ([\w-]+)\s*$/m)?.[1];
    assert.equal(tagName, provider);

    const calls = [];
    let settings;
    const commands = {
      async run(_command, args) {
        calls.push(args);
        if (args[0] === 'cp' && args[2] === 'container:/app/fibe.yml') settings = await readFile(args[1], 'utf8');
      },
      async captureText(_command, args) {
        calls.push(args);
        return args[0] === 'create' ? 'container' : '';
      },
    };
    await smokeReleaseImage('image@sha256:fixture', 'linux/arm64', '1.2.3', tagName, commands);
    const smoke = calls.find(args => args[0] === 'run');
    assert.equal(smoke.includes('FIBE_SMOKE_EMULATED_ARM64=1'), process.arch === 'x64');
    assert.ok(!calls.find(args => args[0] === 'create').includes('FIBE_SMOKE_EMULATED_ARM64=1'));
    assert.ok(calls.some(args => args[0] === 'cp' && args[2] === 'container:/tmp/fibe-image-smoke'));
    assert.ok(settings?.split('\n').includes(`agentProvider: ${JSON.stringify(provider)}`));
    const probe = calls.find(args => args[0] === 'exec').at(-1);
    assert.ok(probe.includes(`runtime.agentProvider !== ${JSON.stringify(provider)}`));
    const requestTimeout = process.arch === 'x64' ? 20_000 : 2000;
    assert.equal(probe.split(`AbortSignal.timeout(${requestTimeout})`).length - 1, 3);
    assert.match(probe, /unauthenticated\.status !== 401/);
    assert.match(probe, /!history\.ok/);

    calls.length = 0;
    await smokeReleaseImage('image@sha256:fixture', 'linux/amd64', '1.2.3', tagName, commands);
    const x86 = calls.find(args => args[0] === 'run');
    assert.equal(x86.includes('FIBE_SMOKE_EMULATED_AMD64=1'), process.arch === 'arm64');
    assert.ok(!x86.includes('FIBE_SMOKE_EMULATED_ARM64=1'));
    assert.ok(!calls.find(args => args[0] === 'create').includes('FIBE_SMOKE_EMULATED_AMD64=1'));
  });
}
