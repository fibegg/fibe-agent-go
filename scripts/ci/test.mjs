import { run } from './lib.mjs';

// CI services have separate writable layers: ci-setup's apt packages are not
// available in this container. Keep the real installer parsers/checksum tools.
const hasInstallerTools = await run('sh', ['-lc', 'command -v jq >/dev/null 2>&1 && command -v sha256sum >/dev/null 2>&1'])
  .then(() => true)
  .catch(() => false);
if (!hasInstallerTools) {
  await run('apt-get', ['update']);
  await run('apt-get', ['install', '-y', '--no-install-recommends', 'jq', 'coreutils']);
  await run('sh', ['-lc', 'rm -rf /var/lib/apt/lists/*']);
}

console.log('--> Checking release integrity and retained CI failure diagnostics');
await run('node', ['--test', '--test-concurrency=2', 'scripts/ci/notify.test.mjs', 'scripts/ci/install-provider.test.mjs', 'scripts/ci/install-fibe.test.mjs', 'scripts/ci/cli-build.test.mjs', 'scripts/ci/chrome-sandbox-wrapper.test.mjs', 'scripts/ci/provider-pins-report.test.mjs', 'scripts/ci/check-agents-md-size.test.mjs', 'scripts/ci/check-dockerignore.test.mjs', 'scripts/ci/release-image-smoke.test.mjs']);

console.log('--> Running unit tests');
await run('bun', ['run', 'test']);

console.log('--> Checking the production entrypoint and reply-link API');
await run('sh', ['scripts/ci/entrypoint-config.test.sh']);
await run('node', ['scripts/ci/api-e2e.mjs']);
