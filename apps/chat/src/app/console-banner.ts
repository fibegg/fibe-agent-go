const REPO_URL = 'https://github.com/fibegg/fibe-agent-go';
const FIBE_INDIGO = '#4F46E5';
const DIM = '#8892a0';

export function logConsoleBanner(): void {
  const version = `v${__APP_VERSION__}`;
  const banner = `\n%cfibe.\n%cFibe Agent  ${version}\n%c${REPO_URL}\n`;

  console.log(
    banner,
    `color: ${FIBE_INDIGO}; font-family: "Bricolage Grotesque Variable", system-ui, sans-serif; font-size: 20px; font-weight: 700; letter-spacing: -0.03em;`,
    `color: ${DIM}; font-family: "JetBrains Mono Variable", monospace; font-size: 11px;`,
    `color: ${FIBE_INDIGO}; font-family: "JetBrains Mono Variable", monospace; font-size: 11px; text-decoration: underline;`,
  );
}
