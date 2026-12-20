import { readFile } from 'node:fs/promises';
import path from 'node:path';
import { ghcrLogin, run, setupGhcrImageContext } from './lib.mjs';
import { releaseSha, resolvedCliBuild } from './release-context.mjs';
import { providerImageTags } from './cli-build.mjs';

const cliBuild = await resolvedCliBuild();
if (!releaseSha || cliBuild.candidate) {
  console.log('--> Revision images only. Channel promotion requires a fixed-source stable release.');
} else {
  const context = setupGhcrImageContext();
  const { image } = context;
  const sourceBranch = process.env.FIBE_BRANCH || 'main';
  const resultsDir = process.env.CI_RESULTS_DIR || '/results';
  const providers = ['gemini', 'antigravity', 'claude-code', 'openai-codex', 'opencode', 'pi', 'cursor'];
  const images = await Promise.all(providers.map(async provider => {
    const result = JSON.parse(await readFile(path.join(resultsDir, `promotion-${provider}.json`), 'utf8'));
    const [target] = providerImageTags({ provider, tagName: provider, sourceBranch, gitSha: releaseSha }, cliBuild);
    if (result.agentSha !== releaseSha || result.sdkSha !== cliBuild.sdkSha || result.smoked !== true ||
        result.target !== target || !result.image?.startsWith(`${image}@sha256:`) || !/^[0-9a-f]{64}$/.test(result.image.split(':').at(-1))) {
      throw new Error(`Missing verified release image for ${provider}`);
    }
    return { source: result.image, target: `${image}:${target}` };
  }));
  await ghcrLogin(context);
  // Registry writes are per tag. All build, test and smoke checks precede the first write.
  for (const { source, target } of images) {
    await run('docker', ['buildx', 'imagetools', 'create', '--tag', target, source]);
  }
}
