#!/usr/bin/env node
// Run inside the built image as node. No provider credentials or external calls.
import assert from 'node:assert/strict';
import { createRequire } from 'node:module';
import { spawn, spawnSync } from 'node:child_process';
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { createServer } from 'node:http';
import { tmpdir } from 'node:os';
import path from 'node:path';

const bundledPlaywrightEnv = { PLAYWRIGHT_BROWSERS_PATH: '/usr/local/share/ms-playwright' };
// Chromium's zygote cannot fork a GPU child under QEMU user-mode emulation.
// Launch child processes directly and keep the sandbox checks unchanged.
const emulated = (process.arch === 'arm64' && process.env.FIBE_SMOKE_EMULATED_ARM64 === '1') ||
  (process.arch === 'x64' && process.env.FIBE_SMOKE_EMULATED_AMD64 === '1');
const browserArgs = emulated ? ['--no-zygote'] : [];
const browserTimeout = emulated ? 180_000 : 60_000;

function command(binary, args = ['--version']) {
  const result = spawnSync(binary, args, { encoding: 'utf8', timeout: 30_000 });
  if (result.error) throw result.error;
  assert.equal(result.status, 0, `${binary}: ${result.stderr}`);
  console.log(`${binary}: ${(result.stdout || result.stderr).split('\n')[0]}`);
}

async function mcp(binary, args = [], env = {}, exercise = async () => {}) {
  const child = spawn(binary, args, { env: { ...process.env, ...env }, stdio: ['pipe', 'pipe', 'pipe'] });
  let buffer = '';
  let stderr = '';
  child.stderr.on('data', chunk => { stderr += chunk; });
  const pending = new Map();
  child.stdout.on('data', chunk => {
    buffer += chunk;
    while (buffer.includes('\n')) {
      const end = buffer.indexOf('\n');
      const line = buffer.slice(0, end);
      buffer = buffer.slice(end + 1);
      try {
        const response = JSON.parse(line);
        pending.get(response.id)?.(response);
      } catch { /* Startup text is checked by the handshake deadline. */ }
    }
  });
  function request(id, method, params) {
    return new Promise((resolve, reject) => {
      // Under QEMU, importing the MCP client and starting its HTTP bridge can exceed 30s.
      const timeout = emulated && method === 'initialize' ? 120_000
        : emulated && method === 'tools/call' ? browserTimeout : 30_000;
      const deadline = setTimeout(() => { pending.delete(id); reject(new Error(`${binary} ${method} timed out: ${stderr}`)); }, timeout);
      pending.set(id, response => { clearTimeout(deadline); pending.delete(id); resolve(response); });
      child.stdin.write(`${JSON.stringify({ jsonrpc: '2.0', id, method, ...(params ? { params } : {}) })}\n`);
    });
  }
  try {
    const initialized = await request(1, 'initialize', { protocolVersion: '2025-03-26', capabilities: {}, clientInfo: { name: 'fibe-runtime-smoke', version: '1' } });
    assert.ok(initialized.result?.serverInfo, `${binary} initialize failed: ${JSON.stringify(initialized)}`);
    child.stdin.write('{"jsonrpc":"2.0","method":"notifications/initialized"}\n');
    const listed = await request(2, 'tools/list');
    assert.ok(listed.result?.tools?.length > 0, `${binary} tools/list failed: ${JSON.stringify(listed)}`);
    console.log(`${binary}: MCP handshake and ${listed.result.tools.length} tools`);
    await exercise(request);
  } finally { child.stdin.end(); child.kill('SIGTERM'); }
}

for (const binary of ['node', 'bun', 'docker', 'gh', 'uv', 'uvx', 'deno', 'node-gyp']) command(binary);
for (const binary of ['gh', 'git', 'docker', 'python3', 'pip3', 'node', 'npm', 'npx', 'bun', 'yarn', 'pnpm', 'corepack', 'make', 'gcc', 'g++', 'pkg-config', 'openssl', 'jq', 'yq', 'rg', 'fd', 'tree', 'less', 'htop', 'curl', 'wget', 'unzip', 'zip', 'xz', 'ssh', 'sqlite3', 'file', 'tar', 'fibe', 'vi', 'vim', 'nano', 'tmux', 'rsync', 'psql', 'redis-cli', 'mysql', 'dig', 'ping', 'nc', 'ps', 'lsof', 'strace', 'ffmpeg']) {
  command('sh', ['-c', 'command -v "$1"', '--', binary]);
}
assert.equal(process.env.EDITOR, 'vim');
command('docker', ['compose', 'version']);
command('docker', ['buildx', 'version']);
command('git', ['lfs', 'version']);
command('pnpm', ['--version']);
command('fibe', ['version']);
command('pdftotext', ['-v']);
command('qpdf', ['--version']);
command('pdfgrep', ['--version']);
command('mutool', ['-v']);
command('github-mcp-server', ['--version']);
command('gitea-mcp', ['--help']);
command('playwright-mcp', ['--version']);
const ptySmoke = spawnSync('/app/fibe-agent', ['--smoke-pty'], { encoding: 'utf8', timeout: 15_000 });
if (ptySmoke.error) throw ptySmoke.error;
assert.equal(ptySmoke.status, 0, `/app/fibe-agent --smoke-pty: ${ptySmoke.stderr}`);
assert.ok((ptySmoke.stdout || '').includes('fibe-pty-ok'), `unexpected PTY smoke output: ${ptySmoke.stdout}`);
console.log('fibe-agent: native Go binary and PTY spawn verified');
assert.equal(process.env.PLAYWRIGHT_BROWSERS_PATH, undefined);
// Playwright resolves the browser registry when the module loads.
process.env.PLAYWRIGHT_BROWSERS_PATH = bundledPlaywrightEnv.PLAYWRIGHT_BROWSERS_PATH;
const { chromium } = createRequire('/usr/local/lib/fibe/default-mcp/package.json')('playwright');
delete process.env.PLAYWRIGHT_BROWSERS_PATH;
for (const options of [{}, { executablePath: process.env.CHROME_BIN }]) {
  const browser = await chromium.launch({ ...options, headless: true, args: ['--no-sandbox', ...browserArgs], timeout: browserTimeout });
  try {
    const page = await browser.newPage();
    await page.setContent('<button onclick="this.textContent=\'clicked\'">Click</button>');
    await page.getByRole('button').click();
    assert.equal(await page.getByRole('button').textContent(), 'clicked');
    console.log(`Playwright: browser click via ${options.executablePath ?? 'bundled Chromium'}`);
  } finally { await browser.close(); }
}
// Agents reach Chrome without --no-sandbox: the Playwright MCP requests the
// sandbox for the Chrome channel, and Agent scripts or the CLI pass no flag.
// The image's launcher must make these work on hosts that deny user namespaces.
const isPng = data => data.subarray(0, 8).equals(Buffer.from([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a]));
const screenshots = mkdtempSync(path.join(tmpdir(), 'fibe-runtime-smoke-'));
try {
  const browser = await chromium.launch({ channel: 'chrome', chromiumSandbox: true, headless: true, args: browserArgs, timeout: browserTimeout });
  try {
    const page = await browser.newPage();
    await page.setContent('<h1>fibe</h1>');
    assert.ok(isPng(await page.screenshot()), 'Chrome channel screenshot is not a PNG');
    console.log('Playwright: Chrome channel screenshot with the sandbox requested');
  } finally { await browser.close(); }
  for (const binary of [process.env.CHROME_BIN, 'google-chrome']) {
    const file = path.join(screenshots, `${path.basename(binary)}.png`);
    const result = spawnSync(binary, ['--headless=new', '--disable-gpu', ...browserArgs, `--screenshot=${file}`, 'about:blank'], { encoding: 'utf8', timeout: browserTimeout });
    assert.equal(result.status, 0, `${binary} screenshot: ${result.error ?? result.stderr}`);
    assert.ok(isPng(readFileSync(file)), `${binary} screenshot is not a PNG`);
    console.log(`${binary}: headless screenshot without sandbox flags`);
  }
  const mcpArgs = ['--headless', '--output-dir', screenshots];
  if (emulated) {
    const config = path.join(screenshots, 'browser.json');
    writeFileSync(config, JSON.stringify({ browser: { launchOptions: { args: browserArgs, timeout: browserTimeout } } }));
    mcpArgs.push('--config', config);
  }
  await mcp('playwright-mcp', mcpArgs, bundledPlaywrightEnv, async request => {
    const shot = await request(3, 'tools/call', { name: 'browser_take_screenshot', arguments: {} });
    assert.ok(shot.result && !shot.result.isError, `playwright-mcp screenshot failed: ${JSON.stringify(shot)}`);
    console.log('playwright-mcp: screenshot with its default Chrome sandbox setting');
  });
} finally { rmSync(screenshots, { recursive: true, force: true }); }
await mcp('mcp-github', [], { GITHUB_PERSONAL_ACCESS_TOKEN: 'audit-placeholder' });
await mcp('gitea-mcp', [], { GITEA_ACCESS_TOKEN: 'audit-placeholder', GITEA_HOST: 'http://127.0.0.1:1' });
await mcp('playwright-mcp', ['--headless', '--no-sandbox'], bundledPlaywrightEnv);
await mcp('context7-mcp');

let authorizationSeen = false;
const remote = createServer(async (req, res) => {
  if (req.method === 'GET') { res.writeHead(405).end(); return; }
  if (req.method === 'DELETE') { res.writeHead(200).end(); return; }
  authorizationSeen ||= req.headers.authorization === 'Bearer audit-placeholder';
  let body = '';
  for await (const chunk of req) body += chunk;
  const request = JSON.parse(body);
  if (request.id === undefined) { res.writeHead(202).end(); return; }
  const result = request.method === 'initialize'
    ? { protocolVersion: '2025-03-26', capabilities: { tools: {} }, serverInfo: { name: 'fibe-audit-local', version: '1' } }
    : { tools: [{ name: 'audit_echo', description: 'Local test tool', inputSchema: { type: 'object', properties: {} } }] };
  res.writeHead(200, { 'Content-Type': 'application/json', 'Mcp-Session-Id': 'fibe-audit' }).end(JSON.stringify({ jsonrpc: '2.0', id: request.id, result }));
});
await new Promise(resolve => remote.listen(0, '127.0.0.1', resolve));
try {
  const port = remote.address().port;
  await mcp('mcp-remote', [`http://127.0.0.1:${port}/mcp`, '--allow-http', '--header', 'Authorization:Bearer audit-placeholder']);
  assert.ok(authorizationSeen, 'mcp-remote dropped Authorization header');
  console.log('mcp-remote: HTTP bridge preserves authentication header');
} finally { remote.closeAllConnections(); await new Promise(resolve => remote.close(resolve)); }
console.log('Runtime tools smoke passed');
