import { readFileSync } from 'node:fs';
import { captureText, cpuCount, run } from './lib.mjs';

const packageManager = JSON.parse(readFileSync(new URL('../../package.json', import.meta.url))).packageManager;
if (!/^bun@\d+\.\d+\.\d+$/.test(packageManager)) throw new Error('Pin the Bun package manager to an exact version');
const bunVersion = packageManager.slice(4);
const goVersion = '1.27.5';

process.env.DEBIAN_FRONTEND = 'noninteractive';
process.env.PATH = `/opt/fibe-ci-tools/go/bin:/opt/fibe-ci-tools/node_modules/.bin:${process.env.PATH}`;
process.env.MAKEFLAGS ||= `-j${process.env.NPM_CONFIG_JOBS || cpuCount()}`;
delete process.env.NPM_CONFIG_JOBS;
delete process.env.npm_config_jobs;

console.log('--> Installing system dependencies');
const hasSystemDeps = await run('sh', [
  '-lc',
  'command -v curl >/dev/null 2>&1 && command -v gcc >/dev/null 2>&1 && command -v jq >/dev/null 2>&1 && command -v sha256sum >/dev/null 2>&1 && test -r /etc/ssl/certs/ca-certificates.crt',
])
  .then(() => true)
  .catch(() => false);

if (hasSystemDeps) {
  console.log('--> System dependencies already present');
} else {
  await run('apt-get', ['update']);
  await run('apt-get', ['install', '-y', '--no-install-recommends', 'curl', 'gcc', 'libc6-dev', 'ca-certificates', 'jq', 'coreutils']);
  await run('sh', ['-lc', 'rm -rf /var/lib/apt/lists/*']);
}

const hasBun = await captureText('bun', ['--version'])
  .then((bun) => bun.trim() === bunVersion)
  .catch(() => false);

if (!hasBun) {
  console.log('--> Installing the pinned Bun toolchain');
  await run('npm', ['install', '--prefix', '/opt/fibe-ci-tools', packageManager]);
} else {
  console.log('--> Pinned Bun toolchain already installed (cached)');
}

const hasGo = await captureText('go', ['version'])
  .then((v) => v.includes(`go${goVersion}`))
  .catch(() => false);

if (!hasGo) {
  console.log(`--> Installing Go ${goVersion} into /opt/fibe-ci-tools/go`);
  const goArch = process.arch === 'arm64' ? 'arm64' : 'amd64';
  await run('sh', [
    '-lc',
    `rm -rf /opt/fibe-ci-tools/go && mkdir -p /opt/fibe-ci-tools && curl -fsSL "https://go.dev/dl/go${goVersion}.linux-${goArch}.tar.gz" | tar -xz -C /opt/fibe-ci-tools`,
  ]);
} else {
  console.log(`--> Go ${goVersion} already installed (cached)`);
}

console.log('--> Downloading Go modules and installing frontend dependencies');
await run('go', ['mod', 'download']);
await run('bun', ['install', '--frozen-lockfile']);
