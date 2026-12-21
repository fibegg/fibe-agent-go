import { mkdir, readFile, writeFile } from 'node:fs/promises';
import path from 'node:path';
import { buildContext, releaseSha, resolvedCliBuild, sourceRevision } from './release-context.mjs';
import { smokeReleaseImage } from './release-image-smoke.mjs';
import { stageCandidateCli, cliBuildArgs, cliImageLabels, providerImageTags } from './cli-build.mjs';
import {
  cacheFromArgsForExistingRefs,
  captureText,
  configureBuildResources,
  ghcrLogin,
  logGhcrImageContext,
  providerDisplayName,
  requireGhToken,
  run,
  setupGhcrImageContext,
  tryCaptureText,
} from './lib.mjs';

const directory = await buildContext();
const cliBuild = await resolvedCliBuild();
stageCandidateCli(cliBuild, directory);
const fibeCliVersion = cliBuild.version;
console.log(`--> Resolved Fibe CLI ${cliBuild.candidate ? 'candidate' : 'release'}: ${fibeCliVersion}`);

console.log(`--> Fibe SDK commit: ${cliBuild.sdkSha}; SHA-256: ${JSON.stringify(cliBuild.archiveChecksums || cliBuild.checksum)}`);

console.log('--> Preparing for Docker Build & Push');
const gitSha = await sourceRevision();
const context = setupGhcrImageContext();
logGhcrImageContext(context);
const sourceBranch = process.env.FIBE_BRANCH || 'main';
const tagName = process.env.TAG_NAME;
const provider = process.env.PROVIDER;

if (!tagName || !provider) {
  throw new Error('PROVIDER and TAG_NAME are required for provider image builds');
}

const tags = providerImageTags({ provider, tagName, sourceBranch, gitSha }, cliBuild);
const revisionTag = tags.at(-1);
const channelTag = cliBuild.candidate ? undefined : tags[0];

const providerName = providerDisplayName(provider);
const imageSource = process.env.FIBE_REPOSITORY_URL || 'https://github.com/fibegg/fibe-agent-go';
const imageTitle = `Fibe Agent (${providerName})`;
const imageDescription = `Fibe Agent runtime image with ${providerName} for Fibe playgrounds and CI jobs.`;
const imageVersion = `${tagName}-${gitSha}`;
const imageCreated = process.env.FIBE_RELEASE_CREATED || await tryCaptureText('git', ['show', '-s', '--format=%cI', 'HEAD'], new Date().toISOString());
const sourceDateEpoch = process.env.FIBE_RELEASE_EPOCH || await tryCaptureText('git', ['show', '-s', '--format=%ct', 'HEAD'], `${Math.floor(Date.parse(imageCreated) / 1000)}`);
const resultsDir = process.env.CI_RESULTS_DIR || '/results';
const buildMetadataFile = path.join(resultsDir, `build-${tagName}.json`);
const imageResultFile = path.join(resultsDir, 'images', `${process.env.CI_STEP_NAME || tagName}.txt`);

await mkdir(path.dirname(imageResultFile), { recursive: true });
requireGhToken(`build, push, and verify ${context.image}:${channelTag || revisionTag}`);
await ghcrLogin(context);

const cacheRef = `${context.cacheImage}:${tagName}${cliBuild.cacheSuffix}`;
const runtimeCacheRef = `${context.cacheImage}:runtime-base${cliBuild.cacheSuffix}`;
const builderCacheRef = `${context.cacheImage}:builder${cliBuild.cacheSuffix}`;
const legacyCacheRef = `${context.image}:buildcache-${tagName}`;
const legacyRuntimeCacheRef = `${context.image}:buildcache-runtime-base`;
const legacyBuilderCacheRef = `${context.image}:buildcache-builder`;
const buildConfig = await configureBuildResources();
const cacheFromArgs = await cacheFromArgsForExistingRefs([
  runtimeCacheRef,
  builderCacheRef,
  cacheRef,
  legacyRuntimeCacheRef,
  legacyBuilderCacheRef,
  legacyCacheRef,
  `${context.image}:${channelTag || revisionTag}`,
], { logMissing: false });
const exportProviderCache = process.env.CI_PROVIDER_CACHE_EXPORT === 'true';
const cacheExportArgs = exportProviderCache
  ? ['--cache-to', `type=registry,ref=${cacheRef},mode=max`]
  : [];

if (exportProviderCache) {
  console.log(`--> Exporting provider cache to ${cacheRef}`);
} else {
  console.log('--> Skipping provider cache export (set CI_PROVIDER_CACHE_EXPORT=true to enable)');
}

console.log('=========================================');
console.log(`--> Building ${provider} (${cliBuild.platforms.join(' + ')})`);
console.log('=========================================');

await run('docker', [
  'buildx',
  'build',
  directory,
  '--builder',
  context.builderName,
  '--progress',
  buildConfig.progress,
  '--platform',
  cliBuild.platforms.join(','),
  '-t', `${context.image}:${revisionTag}`,
  '--metadata-file', buildMetadataFile,
  '--build-arg',
  `AGENT_PROVIDER=${provider}`,
  '--build-arg',
  `GIT_SHA=${gitSha}`,
  '--build-arg',
  `FIBE_CLI_VERSION=${fibeCliVersion}`,
  ...cliBuildArgs(cliBuild),
  ...cliImageLabels(cliBuild),
  '--build-arg',
  `SOURCE_DATE_EPOCH=${sourceDateEpoch}`,
  '--build-arg',
  `NPM_CONFIG_JOBS=${buildConfig.npmJobs}`,
  '--build-arg',
  `NX_PARALLEL=${buildConfig.nxParallel}`,
  `--provenance=${buildConfig.provenance}`,
  `--sbom=${buildConfig.sbom}`,
  '--label',
  `gg.fibe.cli.version=${fibeCliVersion}`,
  '--label',
  `org.opencontainers.image.title=${imageTitle}`,
  '--label',
  `org.opencontainers.image.description=${imageDescription}`,
  '--label',
  `org.opencontainers.image.source=${imageSource}`,
  '--label',
  `org.opencontainers.image.url=${imageSource}`,
  '--label',
  `org.opencontainers.image.documentation=${imageSource}`,
  '--label',
  `org.opencontainers.image.revision=${gitSha}`,
  '--label',
  `org.opencontainers.image.version=${imageVersion}`,
  '--label',
  `org.opencontainers.image.created=${imageCreated}`,
  '--label',
  'org.opencontainers.image.licenses=MIT',
  '--label',
  'org.opencontainers.image.vendor=fibegg',
  '--annotation',
  `index:org.opencontainers.image.title=${imageTitle}`,
  '--annotation',
  `index:org.opencontainers.image.description=${imageDescription}`,
  '--annotation',
  `index:org.opencontainers.image.source=${imageSource}`,
  '--annotation',
  `index:org.opencontainers.image.revision=${gitSha}`,
  '--annotation',
  `index:org.opencontainers.image.version=${imageVersion}`,
  '--annotation',
  `index:org.opencontainers.image.created=${imageCreated}`,
  '--annotation',
  'index:org.opencontainers.image.licenses=MIT',
  ...cacheFromArgs,
  ...cacheExportArgs,
  '--push',
]);

const digest = JSON.parse(await readFile(buildMetadataFile, 'utf8'))['containerimage.digest'];
if (!/^sha256:[0-9a-f]{64}$/.test(digest || '')) throw new Error('Buildx did not return an image digest');
const image = `${context.image}@${digest}`;
const manifestInfo = await captureText('docker', ['buildx', 'imagetools', 'inspect', image]);
const platforms = [...manifestInfo.matchAll(/Platform:\s+([^\n]+)/g)].map(match => match[1].trim());
if (!platforms.length && cliBuild.platforms.length === 1) {
  const config = JSON.parse(await captureText('docker', ['buildx', 'imagetools', 'inspect', '--format', '{{json .Image}}', image]));
  if (config?.os && config?.architecture) platforms.push(`${config.os}/${config.architecture}`);
}
for (const platform of cliBuild.platforms) {
  if (!platforms.includes(platform)) throw new Error(`${image} is missing ${platform}`);
}
if (releaseSha) {
  for (const platform of cliBuild.platforms) await smokeReleaseImage(image, platform, cliBuild.version, tagName);
}
await writeFile(imageResultFile, `${context.image}:${revisionTag}\n`);
await writeFile(path.join(resultsDir, `promotion-${tagName}.json`), JSON.stringify({
  agentSha: gitSha, sdkSha: cliBuild.sdkSha, image, target: channelTag, smoked: !!releaseSha,
}));
