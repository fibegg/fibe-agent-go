# fibe-agent-go: rules for contributors and coding agents

Fibe Agent (`fibe-agent-go`) is the pure-Go Agent runtime: a single static Go
binary (`cmd/fibe-agent`) that runs one coding-agent provider (Claude Code,
Codex, Gemini, Antigravity, Cursor, OpenCode, Pi or a mock), acts as the local
stdio MCP server (`FIBE_LOCAL_MCP_SERVER=1`), and serves the React + Vite Chat
client (`apps/chat`). It ships as one container image per provider with a
drop-in 100% wire, filesystem, and runtime contract match to `fibe-agent` at a
fraction of the memory footprint and startup latency.

Reference material lives elsewhere; link to it instead of copying it here:

| Topic | Where |
| --- | --- |
| REST and WebSocket contract, settings promotion, persistence, local MCP tools, logging | [`docs/API.md`](docs/API.md) |
| Every setting with defaults | [`fibe.example.yml`](fibe.example.yml), local variables in [`.env.example`](.env.example) |
| Providers, `Strategy`, auth modes, credential injection, provider runtime contracts | [`docs/providers/runtime-contracts.md`](docs/providers/runtime-contracts.md) |
| Conversations, provider sessions, steering and queueing | [`MULTI.md`](MULTI.md) |
| Pinned tool versions, pin drift report and bump routine, image checks | [`docs/runtime-tools.md`](docs/runtime-tools.md) |
| Prompt library | [`prompts/README.md`](prompts/README.md) |

Keep this file under 16 KB: `scripts/ci/check-agents-md-size.mjs` fails CI
above that.

## Layout

```
cmd/fibe-agent/      Main Go entrypoint (HTTP/WS runtime, --smoke-pty, and stdio MCP server)
cmd/fibe-sync-check/ Go E2E sync verification CLI driver
internal/            Go runtime packages (config, stores, conversation, orchestrator, server,
                     mcp, providers/*, trustedfs, playgrounds, checkpoints, uploads, terminal,
                     fibesync, proxy, usage, github, security, persistence, crypto, logger, types)
apps/chat/           React + Vite Chat SPA; Vitest tests
apps/e2e-api/        API end-to-end tests (Bun, against the compiled Go binary)
apps/e2e-chat/       Chat end-to-end tests (Playwright)
shared/              Types, WebSocket constants and API paths used by Chat and E2E suites
contracts/           Client contracts (generative chat, mobile client) and presets
scripts/             Image install helpers (install-provider, install-fibe, wrappers)
scripts/ci/          CI steps, image build helpers, repository checks and their tests
ci.yml               Managed Fibe Job Compose CI pipeline
Dockerfile           Release image recipe (multi-stage, multi-arch, CGO_ENABLED=0 Go binary)
Dockerfile.dev       Development image for mounted source workflows
docker-entrypoint.sh Container start: settings, credentials, Fibe CLI, /app/fibe-agent launch
```

Tooling: Go 1.27.5+ (`go.mod`) for the backend runtime and Bun (`packageManager`
in `package.json`) + Node 24 for `apps/chat` and E2E tests. The runtime image
contains zero `/app/node_modules`; `/app/fibe-agent` is a single stripped static
Go binary serving `/app/chat`.

## Ground rules

- Start image publication manually with `./release`. Building or pushing images
  is a separately authorized operation.
- Change behaviour together with its tests. Do not weaken assertions.
- Keep memory overhead minimal: stream large payloads with bounded buffers, keep
  scanner initial buffers small (4 KiB growing on demand), bound connection
  pools and caches, and avoid goroutine or descriptor leaks.
- Pin every version exactly: Go modules, npm dependencies, base images,
  downloaded tools (with SHA-256 or SHA-512), provider CLIs.
- User-visible copy names no internal details; put diagnostics in logs.
- Configuration added for the API goes into `fibe.example.yml` or `.env.example`
  and `docs/API.md`.

## Focused tests

```sh
# Go backend: single package or full suite with race detector
go test -race ./internal/orchestrator/...
go test -race ./...
# Chat unit tests (cap workers at 2)
CI=1 NX_DAEMON=false bunx nx run chat:test
# CI scripts and repository checks
node --test scripts/ci/notify.test.mjs scripts/ci/provider-pins-report.test.mjs
node scripts/ci/check-dockerignore.mjs
node scripts/ci/check-agents-md-size.mjs
sh scripts/ci/entrypoint-config.test.sh
# End-to-end suites
node scripts/ci/api-e2e.mjs
CI=1 NX_DAEMON=false bunx nx e2e e2e-chat
```

## The `.dockerignore` allowlist

`.dockerignore` starts with `*` and re-includes required build inputs with `!`.
Run `node scripts/ci/check-dockerignore.mjs` whenever editing `Dockerfile` or
`Dockerfile.dev`.

## Images

- Build one image per provider with `--build-arg AGENT_PROVIDER=<value>`.
  Image tags: `gemini`, `antigravity`, `claude-code`, `openai-codex`, `cursor`,
  `opencode`, `pi`.
- Shared runtime steps exist in both `Dockerfile` and `Dockerfile.dev`; change
  them together. The final stage copies `/app/fibe-agent` and `/app/chat` last
  so code changes do not invalidate tool layers.
- Candidate CLI builds (`FIBE_CANDIDATE_BUILD=1`) verify `.candidate-cli/fibe`
  against `FIBE_CLI_BINARY_SHA256` and label `gg.fibe.cli.binary.sha256`.
