<p align="center">
  <img src="apps/chat/public/icon.svg" alt="Fibe" width="180" />
</p>

<h1 align="center">Fibe Agent</h1>

<p align="center">
  <strong>Open-source runtime for 24/7 Fibe Cloud Agents — streaming chat, inline editor, terminal, and multiple AI providers.</strong>
</p>

<p align="center">
  <img src="https://img.shields.io/github/package-json/v/fibegg/fibe-agent-go" alt="Version" />
  <a href="https://bun.sh"><img src="https://img.shields.io/badge/bun-1.5.0-000?logo=bun&logoColor=white" alt="Bun" /></a>
  <a href="https://nx.dev"><img src="https://img.shields.io/badge/Nx-23-143055?logo=nx&logoColor=white" alt="Nx" /></a>
  <img src="https://img.shields.io/badge/license-MIT-blue.svg" alt="MIT" />
</p>

<p align="center">
  <a href="https://fibe.gg">What's Fibe</a> ·
  <a href="https://fibe.gg/cloud-agents/">24/7 Cloud Agents</a> ·
  <a href="https://fibe.gg/security/">Security &amp; Isolation</a> ·
  <a href="https://fibe.gg/early-access/">Early Access</a>
</p>

---

**Fibe Agent** is the open-source container runtime behind every Agent in [Fibe](https://fibe.gg) — a strictly self-hosted platform where Docker Compose Playgrounds and always-on 24/7 Cloud Agents run on your own Linux hardware and your own AI subscriptions or local models.

It combines a **pure-Go single-binary runtime** (`cmd/fibe-agent`) with a **React + Vite** client (`apps/chat`), preserving 100% REST, WebSocket, MCP, filesystem, and provider contract compatibility with `fibe-agent` while dramatically reducing idle/active memory footprint, cold-start and request latency, and distribution complexity (zero `/app/node_modules`). It runs Gemini, Antigravity, Claude Code, OpenAI Codex, Cursor, Pi, OpenCode (including local Ollama/vLLM models), or a mock provider over a streaming WebSocket. The client includes chat, a **CodeMirror 6 editor**, an **xterm.js terminal**, activity history, file editing, voice input, attachments, `@` file references, OAuth, Light/Dark themes, and iframe support.

## Features at a glance

| Area | Details |
| --- | --- |
| **Agent providers** | `gemini`, `antigravity`, `claude-code`, `openai-codex`, `cursor`, `opencode`, `pi`, or `mock`, selected with `AGENT_PROVIDER`. Supports OAuth and API tokens. |
| **Streaming chat** | WebSocket at `/ws` with per-chunk streaming, reasoning/thinking steps, tool-call and file-created events, token usage, and agent interrupt. |
| **Code editor** | CodeMirror 6 with highlighting for 15+ languages, unsaved-change indicators, shortcuts, and REST-backed saves. |
| **Interactive terminal** | xterm.js terminal backed by native Go PTY (`creack/pty`) over `/ws-terminal`, spawning shells in the playground directory. |
| **[File checkpoints](docs/API.md#file-checkpoints)** | Preview and restore selected files from recent turns or manual checkpoints in Git diff. Undo a restore without changing the conversation. |
| **Activity sidebar** | Agent reasoning, tool calls, file operations, and status in chronological order. |
| **File explorer** | Real-time playground file tree; open, edit, view, and save files without leaving the chat. |
| **Voice input** | Records with `MediaRecorder` and sends the audio as an attachment. |
| **File attachments** | Images, audio, PDF, Office, CSV, JSON, or text files up to 20 MB each. |
| **`@`-mention files** | Type `@` to reference playground files; the API injects their contents into the prompt. |
| **Conversation persistence** | Messages, activity, model and effort choices, uploads, and provider sessions by conversation id. |
| **Fibe integration** | `FibeSyncService`, `postMessage` auto-auth, and iframe embedding with parent-controlled theming. |
| **Security** | Custom security headers (`internal/security/headers.go`, CSP/frame-ancestors), route-tiered rate limiting (`100 req/min` default, `600 req/min` polling on `/api/health` and `/api/agent/status`, `10 req/min` on `/api/auth/login`), shared-password bearer auth, multipart validation. |
| **Structured logging** | One JSON object per line with request IDs and HTTP/WebSocket context; `LOG_LEVEL`. |
| **Testing** | Co-located unit tests (Go `go test -race ./...` for the runtime, Vitest for Chat), plus end-to-end suites for the API and Chat. |
| **Docker** | Multi-arch (`linux/amd64`, `linux/arm64`) GHCR images per provider, published by the Compose CI in [`ci.yml`](ci.yml). |

## Pi

Set `AGENT_PROVIDER=pi` and supply an API key such as `OPENROUTER_API_KEY`.
Use a fully qualified model from the model picker. Supply an exact
`PI_VERSION` at runtime or provide a compatible `pi` executable on `PATH`.
See [Pi setup and local models](docs/providers/runtime-contracts.md#pi).

## Architecture

```mermaid
flowchart LR
  subgraph UI ["Chat UI — React + Vite :3100"]
    Chat["Streaming Chat"]
    Editor["CodeMirror 6\nEditor"]
    Terminal["xterm.js\nTerminal"]
    Sidebar["Activity\nSidebar"]
    Explorer["File\nExplorer"]
  end

  subgraph API ["Go Runtime Binary :3000"]
    WS["/ws\n(chat)"]
    WSTerm["/ws-terminal\n(shell)"]
    REST["/api/*"]
    Orch["Orchestrator"]
    Strategies["Strategy\nRegistry"]
  end

  subgraph Providers ["Agent Providers"]
    Gemini["Gemini CLI"]
    Antigravity["Antigravity"]
    Claude["Claude Code"]
    Codex["OpenAI Codex"]
    Cursor["Cursor"]
    Pi["Pi RPC"]
    OpenCode["OpenCode"]
  end

  Chat --> WS
  Terminal --> WSTerm
  Editor --> REST
  Explorer --> REST
  Sidebar --> REST
  WS --> Orch
  WSTerm --> Orch
  REST --> Orch
  Orch --> Strategies
  Strategies --> Gemini
  Strategies --> Antigravity
  Strategies --> Claude
  Strategies --> Codex
  Strategies --> Cursor
  Strategies --> Pi
  Strategies --> OpenCode
```

## Quick start

Use **Go 1.27.5 or later** as specified in [go.mod](go.mod) and [Bun](https://bun.sh) 1.5.0 as pinned in [package.json](package.json).

```sh
bun install
AGENT_PROVIDER=mock go run ./cmd/fibe-agent      # API http://localhost:3000 (/api/health)
API_URL=http://localhost:3000 bunx nx serve chat # Chat UI http://localhost:3100
```

Chat's Vite server proxies `/api` and `/ws` to the API. For password protection set `agentPassword` in `fibe.yml` or `FIBE_SETTINGS_JSON`; `AGENT_PASSWORD` alone does not enable authentication.

Fibe containers receive one built-in `fibe` MCP entry through `MCP_CONFIG_JSON` (`--tools agent` / `FIBE_MCP_TOOL_PROFILE=agent` with `FIBE_API_KEY` and `FIBE_DOMAIN`). The Go MCP daemon supervisor (`internal/mcp/daemon.go`) keeps one persistent loopback Streamable HTTP `fibe mcp serve` daemon per container and rewrites supported provider configs to Streamable HTTP, falling back cleanly to stdio if the daemon cannot start. Expose Fibe only once per environment to avoid duplicate tools.

## Documentation

| Document | Contents |
| --- | --- |
| [AGENTS.md](AGENTS.md) | Rules for contributors and coding agents: layout, lockfiles, CI, focused tests, images, adding a provider |
| [fibe.example.yml](fibe.example.yml), [.env.example](.env.example) | Every setting with its default; local process variables |
| [docs/API.md](docs/API.md) | REST, WebSocket, structured output, delivery identities, persistence, local MCP tools and logging contract |
| [MULTI.md](MULTI.md) | Multi-conversation runtime and per-provider session behaviour |
| [contracts/mobile-client.md](contracts/mobile-client.md) | Mobile client request, response and event contract |
| [docs/providers/runtime-contracts.md](docs/providers/runtime-contracts.md) | Providers, `AgentStrategy`, authentication modes, credential injection, provider CLI/SDK runtime contracts |
| [docs/runtime-tools.md](docs/runtime-tools.md) | Tool and provider CLI pins, pin drift report and bump routine, image smoke checks |
| [prompts/README.md](prompts/README.md) | System prompt reference library |

## Embedding (iframe)

- **Auto-auth:** the parent posts `{ action: 'auto_auth', password: '…' }`; Chat signs in.
- **Theme control:** the parent posts `{ action: 'set_theme', theme: 'light'|'dark' }` (requires `VITE_THEME_SOURCE=frame`); `winter` and `halloween` are normalized to `light` and `dark`.

## Light and Dark appearance

The interface uses neutral zinc surfaces with Fibe Indigo (`#4F46E5`) primary actions, solid cards, standard controls, and bundled Fibe fonts (Instrument Sans, Bricolage Grotesque, JetBrains Mono, and Inter as Cyrillic fallback) with no third-party font requests. The workspace uses a unified 52 px header with HUD, language, and theme controls in the overflow menu, a 3-tab Settings modal (General, Sync & Data, Advanced), split Changes/Checkpoints diff tabs, a flat inline Model + Effort popover, and a collapsible Plan pill. Editor and terminal chrome follow the theme; syntax, ANSI and status colors keep their meaning. Tony Stark HUD keeps its separate fullscreen interface with an **Exit HUD** control. Waiting messages use ordinary status text regardless of prompt keywords.

The `chat-theme` storage key and `fibe_theme_changed` event are unchanged. Canonical themes are `light` and `dark`; `winter` migrates to `light`, and `halloween`, `dracula`, `midnight` and `contrast` migrate to `dark`. Startup follows the system preference without saving an inferred choice.

## License

MIT. See `package.json`.
