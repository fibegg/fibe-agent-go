# API

Pure-Go HTTP and WebSocket API (`cmd/fibe-agent`).

**Base URL:** `http://localhost:3000/api` when served with `go run ./cmd/fibe-agent`.

Chat and tests share route constants from `shared/api-paths.ts` (`API_PATHS.*`, `API_PATH_UPLOADS_BY_FILENAME`).

## Configuration and authentication

Canonical FIBE configuration uses `hostRoot` and `hostRootDomain`; child CLI
environment uses `HOST_ROOT` and `HOST_ROOT_DOMAIN`. Removed Marquee keys are
rejected with the replacement name, including settings overridden by another
source. Local Playground browser operations use `/api/playgrounds/` routes;
legacy Playroom routes are absent. Candidate CLI/image preparation is documented
in `AGENTS.md` under Candidate CLI builds.

Set `agentPassword` in `fibe.yml` or `FIBE_SETTINGS_JSON` to protect the API. `AGENT_PASSWORD` alone does not enable HTTP or WebSocket guards; it is an output passed to child processes after settings load.

With `agentPassword` set, `Bearer` routes require `Authorization: Bearer <password>` or `?token=<password>`, and WebSockets use the query token. `No` routes remain public. Without a password, guarded routes are open and login reports `No authentication required`.

`AgentAuthGuard` protects `/api/conversations` routes alongside the other `Bearer` endpoints below whenever `agentPassword` is configured.

Several values that look like env vars are Fibe settings first:

| Fibe setting | Env promotion | Description |
| --- | --- | --- |
| `agentPassword` | `AGENT_PASSWORD` | Enables API and WebSocket bearer-token auth. Configure this in `fibe.yml` or `FIBE_SETTINGS_JSON`. |
| `modelOptions` | `MODEL_OPTIONS` | Comma-separated string or YAML/JSON list returned by `GET /api/model-options`. |
| `subagentModels` | `SUBAGENT_MODELS` | Optional map of native sub-agent role names to model IDs. The environment value is JSON. See [role models](#role-models). |
| `defaultModel` | `DEFAULT_MODEL` | Initial model. Falls back to the first `modelOptions` entry, then to the provider's own selection. |
| `claudeEffort` | `CLAUDE_EFFORT` | Shared default effort across providers. Defaults to `auto`, which leaves reasoning effort to the provider. Saved conversation choices take precedence. |
| `piVersion` | `PI_VERSION` | Exact Pi package version. Unset uses `pi` from PATH. `PI_API_PROVIDER` selects the manual key upstream. `PI_TURN_TIMEOUT_MS` defaults to 1800000. |
| `dataDir` | `DATA_DIR` | Base persistence dir, default `<cwd>/data`. |
| `systemPrompt` | `SYSTEM_PROMPT` | Inline prompt content from `fibe.yml` or `FIBE_SETTINGS_JSON`; settings promotion exposes it to child processes. A bare process env value is not a direct API input. If absent, the API uses the embedded `assets/SYSTEM_PROMPT.md` (`internal/config/system_prompt.go`). |
| `hostRoot` | `HOST_ROOT` | Host root, default `/opt/fibe`; the local playground CLI receives `<hostRoot>/playgrounds` as `HOST_ROOT`. |
| `postInitScript` | `POST_INIT_SCRIPT` | Shell command run once after startup; state is exposed at `GET /api/init-status`. |
| `websocketMaxConnections` | `WEBSOCKET_MAX_CONNECTIONS` | Maximum connected chat WebSockets before oldest-client eviction. Also limits concurrent terminal shells separately. Defaults to `5`. |

Direct process inputs include `PORT`, `PLAYGROUNDS_DIR`, `LOG_LEVEL`, `AGENT_PROVIDER`, `AGENT_AUTH_MODE`, provider keys, `FIBE_API_KEY`, `FIBE_API_URL`, `FIBE_DOMAIN`, `FIBE_AGENT_ID`, `CONVERSATION_ID`, CORS and frame settings, and provider runtime values such as `SESSION_DIR`.

## Role models

Configure `subagentModels` in `fibe.yml` or `FIBE_SETTINGS_JSON` when starting
an Agent. The setting applies to all its conversations. An explicit
`SUBAGENT_MODELS` takes precedence. Unlisted roles keep provider defaults.
The primary model, effort, approval policy and decision to delegate stay
with their existing controls. The Agent does not launch extra workers.

| Provider | Example | Behavior |
| --- | --- | --- |
| Claude Code | `{"Explore":"haiku","Plan":"sonnet"}` | Set the model on matching Agent and Task calls through the Go Claude control bridge (`internal/providers/claude/wire.go`). Existing prompts and tool lists stay in place. |
| Codex | `{"explorer":"gpt-5.4-mini","worker":"gpt-5.4"}` | Pass a private model-only TOML file as each role’s `config_file` to app-server and exec. This replaces any custom config file binding for that role. Use one configuration source per role. |
| OpenCode | `{"explore":"openai/gpt-5.4-mini"}` | Merge sub-agent models into the native agent map. Use provider-qualified IDs. Built-in primary and internal roles are excluded. |

Other providers ignore the setting. Use the role spelling and model IDs
supported by the installed provider and account. Role names are case-sensitive,
start with an ASCII letter and contain up to 64 letters, digits, underscores
or hyphens. Invalid entries are ignored. Up to 32 entries are accepted.
Provider model availability is checked by the provider when it runs a task.
Tool activity may include optional `role` and `model` fields for delegated work.
They identify the requested model when known, including any configured override.

Claude task lists are updated from successful task results. Nested tool
activity stays visible, while child text is kept out of the parent reply.
Claude queries close between turns. Tools requiring a persistent listener
cannot deliver later notifications. To hide them on a specific installation,
set `providerArgs.disallowedTools` to
`"Monitor,CronCreate,ScheduleWakeup,PushNotification,RemoteTrigger"`.
The default tool list is unchanged.

## REST endpoints

All paths below include the `/api` global prefix. Requests are rate limited to 100 per minute per client. The login limiter only trusts forwarded client addresses from proxies explicitly listed in `TRUSTED_PROXY_CIDRS`. Configure each trusted proxy hop to keep separate login budgets for proxied clients.

| Method | Path | Auth | Description |
| --- | --- | --- | --- |
| GET | `/api/health` | No | Health check. Returns `{ status: 'ok' }`. |
| POST | `/api/auth/login` | No | Body `{ password? }`. Returns `{ success, message?, token? }` or `401`. |
| GET | `/api/runtime-config` | No | Runtime chat config: avatar settings, provider label, `agentProvider`, `simplicate` (wire-only; retired from Chat UI), `lockChatModel`, `questionForms`, `fileCheckpoints`, `sessionActions`, `structuredOutput`, and `requestReplyLink`. |
| GET | `/api/messages` | Bearer | Default conversation messages enriched with activity usage. |
| GET | `/api/activities` | Bearer | Default conversation activity timeline. |
| GET | `/api/activities/by-entry/:entryId` | Bearer | Activity containing a story entry id. |
| GET | `/api/activities/:activityId` | Bearer | Single activity. |
| GET | `/api/activities/:activityId/:storyId` | Bearer | Activity containing a specific story entry. |
| GET | `/api/model-options` | Bearer | Configured model names from the `modelOptions` Fibe setting. |
| POST | `/api/model-options/refresh` | Bearer | Returns configured models plus any models listed by the active provider strategy. |
| GET | `/api/playgrounds` | Bearer | File tree rooted at `PLAYGROUNDS_DIR` or `./playground`. |
| GET | `/api/playgrounds/stats` | Bearer | Size/count stats for the active playground directory. |
| GET | `/api/playgrounds/urls` | Bearer | Detected playground service URLs. |
| GET | `/api/playgrounds/repos` | Bearer | Returns `[]` before the first Playground link. Once linked, lists Repositories from `fibe local playgrounds info --view repos`, including `repo_root` for explicit git operations. |
| GET | `/api/playgrounds/preview-diagnostics?url=...` | Bearer | Preview URL diagnostics; `400` for missing/invalid URL. |
| GET | `/api/playgrounds/diff?repo=...&file=...` | Bearer | Git diff for an explicitly selected linked repo. `repo` may be service, repository, id, link path, or repo root; required when multiple repos are linked. |
| GET | `/api/playgrounds/file?path=...` | Bearer | Read a playground file as `{ content, version }`. Empty path returns `{ content: '' }`. |
| GET | `/api/playgrounds/file/raw?path=...` | Bearer | Stream a playground file with inferred content type. |
| PUT | `/api/playgrounds/file` | Bearer | Body `{ path, content, version? }`. Creates or overwrites a file in the playground. With the `version` that was read, a file changed since is refused with 409. |
| POST | `/api/playgrounds/upload?dir=...` | Bearer | Multipart playground upload. Returns `{ ok: true, path }`. |
| POST | `/api/playgrounds/checkpoints` | Bearer | List, save, preview or restore [file checkpoints](#file-checkpoints) for one conversation and linked Repository. |
| POST | `/api/playgrounds/git-stage` | Bearer | Body `{ files, confirm, repo? }`. Stage git files in the selected repo; `repo` is required when multiple repos are linked. |
| POST | `/api/playgrounds/git-unstage` | Bearer | Body `{ files, confirm, repo? }`. Unstage git files in the selected repo; `repo` is required when multiple repos are linked. |
| POST | `/api/playgrounds/git-commit` | Bearer | Body `{ message, confirm, repo?, files? }`. Omit `files` to commit all staged changes. A nonempty selection commits only those staged paths and leaves other staged changes intact. |
| POST | `/api/playgrounds/git-branch` | Bearer | Body `{ create, repo? }`. Create or inspect branch state in the selected repo. |
| POST | `/api/playgrounds/git-push` | Bearer | Body `{ remote?, branch?, confirm, repo? }`. Push playground git changes from the selected repo. |
| POST | `/api/playgrounds/git-pr` | Bearer | Body `{ title?, body?, confirm, repo? }`. Create a draft PR with `gh` from the selected repo. |
| GET | `/api/playgrounds/browse?path=...` | Bearer | Flat Fibe CLI listing from `fibe --output json local playgrounds info --view names`; only selector-visible playgrounds with source mounts are returned. Any non-empty `path` currently returns `[]`; `404` means the CLI/listing is unavailable. |
| POST | `/api/playgrounds/link` | Bearer | Body `{ path }`, where `path` is the Fibe local playground name. Delegates to `fibe local playgrounds link <name> --link-dir <PLAYGROUNDS_DIR>`. Missing/invalid `path` returns `404`; CLI/link failure returns `400`. |
| POST | `/api/playgrounds/unlink` | Bearer | Body `{ confirm: true }`. Removes the links and link state from `PLAYGROUNDS_DIR`. Files and folders stored there stay, and a playground can be linked again from the UI. |
| GET | `/api/playgrounds/current` | Bearer | Returns `{ current }` from `PLAYGROUNDS_DIR/.current_playground.json`, or `null`. |
| GET | `/api/agent-files` | Bearer | Agent-generated file tree, optionally scoped by `?conversationId=`. |
| GET | `/api/agent-files/stats` | Bearer | Agent-generated file stats. |
| GET | `/api/agent-files/file?path=...` | Bearer | Read an agent-generated file. |
| GET | `/api/agent-files/file/raw?path=...` | Bearer | Stream an agent-generated file. |
| PUT | `/api/agent-files/file` | Bearer | Body `{ path, content, version? }`. Save an agent-generated file. A stale `version` is refused with 409. |
| POST | `/api/agent-files/upload?dir=...` | Bearer | Multipart upload into agent-generated files. |
| POST | `/api/uploads?conversationId=...` | Bearer | Multipart attachment upload. Returns `{ filename, storedFilename, originalFilename, mediaType, size, kind }`. Supported images include AVIF, BMP, GIF, HEIC, HEIF, JPEG, PNG, TIFF and WebP. Executables, scripts and active content are blocked. The size limit is 20 MiB. An unknown `conversationId` is refused with 404. |
| GET | `/api/uploads/:filename?conversationId=...` | Bearer | Serve an uploaded attachment. Filename must be a safe basename. |
| GET | `/api/agent/status` | Bearer | Default/session status: auth, processing, queue count, and last error. |
| POST | `/api/agent/send-message` | Bearer | Async integration/webhook send. Body `{ text, images?, attachmentFilenames?, conversationId?, busyPolicy?, requestId?, storeGeneration?, responseFormat? }`. Returns `202 { accepted, messageId, resolvedPolicy?, executionState?, resolution, fallbackReason? }`. |
| POST | `/api/agent/interrupt` | Bearer | Interrupt a running provider turn. Body may include `{ conversationId? }`. |
| DELETE | `/api/agent/queue/:turnId` | Bearer | Remove a queued turn, using body `conversationId` when needed. |
| PATCH | `/api/agent/queue/:turnId` | Bearer | Update queued turn text/policy. |
| POST | `/api/agent/queue/reorder` | Bearer | Reorder queued turns. |
| GET | `/api/conversations` | Bearer | List visible conversations with processing state. |
| POST | `/api/conversations` | Bearer | Create a conversation. Body may include `id`, `conversationId`, `conversation_id`, and `title`. |
| GET | `/api/conversations/:id/session-actions` | Bearer | Current availability as `{ fork: boolean, compact: boolean }`. |
| POST | `/api/conversations/:id/fork` | Bearer | Fork the latest idle session. Returns 201 with the new conversation metadata. |
| POST | `/api/conversations/:id/compact` | Bearer | Summarize the provider context. Returns 200 with `{ ok: true }` after completion. |
| PATCH | `/api/conversations/:id/title` | Bearer | Rename a conversation. |
| PATCH | `/api/conversations/:id` | Bearer | Update conversation metadata, currently title. |
| DELETE | `/api/conversations/:id` | Bearer | Delete a user-created conversation and its state directory. Protected conversations return `{ ok: false }`. |
| GET | `/api/conversations/:id/messages` | Bearer | Messages for one conversation. Optional paging: `?limit=N` (1-500) returns the newest N, `?before=<messageId>&limit=N` the N before that message; both oldest first with `X-Has-More: true\|false`. Unknown `before` is 404, invalid `limit` 400. Without parameters the full history is returned unchanged. |
| GET | `/api/conversations/:id/activities` | Bearer | Activity log for one conversation. |
| GET | `/api/conversations/:id/live` | Bearer | Live stream/queue state, pendingPrompts, streamId and revision for one conversation. |
| GET | `/api/conversations/:id/requests/:requestId?storeGeneration=...` | Bearer | Read committed identified-request execution state and `replyMessageId`. |
| POST | `/api/conversations/:id/prompts/:promptId/answer` | Bearer | Submit a structured or plain answer or confirmation to a pending prompt. |
| GET | `/api/conversations/:id/provider-traffic` | Bearer | Raw provider traffic for one conversation. |
| POST | `/api/conversations/:id/agent/send-message` | Bearer | Send to a specific conversation; retains `201` success (unscoped send uses `202`). Unknown id returns `404`. |
| POST | `/api/conversations/:id/agent/interrupt` | Bearer | Interrupt a specific conversation. |
| DELETE | `/api/conversations/:id/queue/:turnId` | Bearer | Remove a queued turn for one conversation. |
| PATCH | `/api/conversations/:id/queue/:turnId` | Bearer | Update a queued turn for one conversation. |
| POST | `/api/conversations/:id/queue/reorder` | Bearer | Reorder one conversation's queue. |
| GET | `/api/provider-traffic?conversationId=...` | Bearer | Raw provider traffic for the requested or default conversation. |
| GET | `/api/provider-usage` | Bearer | Current provider quota/usage summary for the active provider. |
| POST | `/api/provider-usage/refresh` | Bearer | Force-refresh provider quota/usage readings. |
| GET | `/api/fibe-sync-settings` | Bearer | Current Fibe sync/raw-provider-capture settings. |
| PATCH | `/api/fibe-sync-settings` | Bearer | Update Fibe sync settings. |
| GET | `/api/init-status` | Bearer | Post-init script state. |
| POST | `/api/init-status/retry` | Bearer | Retry a failed post-init script execution. |
| GET | `/api/data-privacy/export` | Bearer | Export default conversation core data. |
| DELETE | `/api/data-privacy` | Bearer | Delete default conversation data and clear in-memory stores. The chosen model and effort return to their defaults. |
| GET | `/api/agent-mode` | Bearer | Current agent mode display string. |
| POST | `/api/agent-mode` | Bearer | Set mode by key or display string. Valid keys: `exploring`, `casting`, `overseeing`, `build`. |
| POST | `/api/local-tool-call` | Bearer | Internal loopback endpoint for the bundled local MCP stdio server. |

Send endpoints return `400` for empty text, `403` when provider authentication is required, `404` for an unknown conversation, and `409` when the busy policy rejects the request. A `202` response includes `{ accepted, messageId }` and may include `conversationId` and `resolvedPolicy`.

New turns require every referenced upload to exist in the conversation, even
when the turn includes text. An unavailable file rejects the entire turn before
it can enter history or the queue. Restoring a file after a permanent rejection
requires a new request ID. Replaying a completed turn still returns its receipt.

Deleting a conversation clears its pending delivery retries. If a connection drops during delivery, check history before starting another turn. A lost acknowledgement alone does not establish that the provider never received the request.

## File checkpoints

Runtime config and Git diff advertise `fileCheckpoints: true` on supporting Agents. In Chat,
open **Git diff → Checkpoints** to save a point or select one, review the
file operations and choose which files to restore. **Before restore** recovers
the previous contents. Chat history, provider sessions, commits, the Git
index and approval defaults stay unchanged.

POST to `/api/playgrounds/checkpoints` with `conversationId`, `repo` and `action`.
Only linked Repositories and writable conversations are eligible.

- `list` returns the newest checkpoints first. `save` creates a manual
  checkpoint and returns the updated list.
- `preview` takes a checkpoint `id` and returns a `revision` and file paths
  marked `replace`, `recreate`, `delete` or `blocked`. Automatic points cover
  changes observed during one turn, including shell and external edits.
  Later edits to those files block restoration. Manual points compare the
  saved worktree against the current files.
- `restore` takes `id`, `revision`, `files` (1–100 distinct paths from that
  preview) and `confirm: true`. It returns the updated list. Save and restore
  require an idle Agent. A stale preview, changed branch, commit or index,
  or unavailable checkpoint returns 409. Refresh before retrying. Writes are
  atomic per file with best-effort rollback across files.

Points live in Agent memory, capped at 20 entries and 32 MiB of serialized
data across conversations. Reset and deletion clear that conversation's
points. Restart clears all points. Capture covers regular UTF-8 files up
to 1 MiB, excluding ignored untracked files, links, binary data and common
credential paths. Scans are bounded to 12,000 entries, 96 MiB of eligible
data and 6 MiB outside existing Git blobs. Automatic capture is best effort
for the first four linked Repositories. Overlapping turns, editor saves,
Git changes, timeouts and oversized scans can skip a checkpoint.

## Structured answers (opt-in)

Both `POST /api/agent/send-message` and
`POST /api/conversations/:id/agent/send-message` accept `responseFormat`.
The WebSocket actions `send_chat_message`, `queue_message`, and `steer_message`
accept the same optional field. Omitting it preserves ordinary text behavior,
existing HTTP statuses, and existing stream events. It applies to one turn only.

```json
{
  "text": "Extract the customer's name and email",
  "responseFormat": {
    "type": "json_schema",
    "schema": {
      "type": "object",
      "properties": {
        "name": { "type": "string" },
        "email": { "type": "string" }
      },
      "required": ["name", "email"],
      "additionalProperties": false
    }
  }
}
```

Supported provider transports:

| Provider | Native option |
| --- | --- |
| `claude-code` (SDK) | `outputFormat: { type: "json_schema", schema }` |
| `openai-codex` / `openai` (app-server) | `turn/start.outputSchema` |
| `opencode` / `opencodex` (server) | Message `format: { type: "json_schema", schema }` |

Codex `exec` and OpenCode `run`/`cli` transports are unsupported, as are Gemini,
Antigravity, Cursor, Pi and mock. Unsupported requests are rejected before saving
or executing a turn; there is no prompt-only fallback.

`GET /api/runtime-config` exposes `structuredOutput: boolean` from the selected
strategy's support predicate, including its current transport. This query does
not execute a model turn. Clients should treat an absent capability on an older
runtime as unadvertised support rather than guessing from the provider label.

Schemas must have an object root (`type: "object"`) and use JSON Schema draft-07
validated strictly by `github.com/santhosh-tekuri/jsonschema/v6` (`internal/types/response_format.go`), including standard formats.
Unknown keywords, malformed schemas, external `$ref` references, schemas larger
than 64 KiB, and nesting beyond 32 levels are rejected. Local references are
allowed. No type coercion, default insertion, or property removal occurs.
Providers/models may impose additional schema restrictions; these surface as
provider failures rather than silently relaxing the schema.

REST sends retain their asynchronous acceptance response. Subscribe to the
conversation's existing `/ws` connection to receive the answer. Tool/reasoning
progress continues to stream. The final answer is buffered and validated before
any answer text is emitted. This version does **not** emit partial JSON deltas.
On success, the stream contains, in order:

```json
{"type":"stream_chunk","text":"{\"name\":\"Ada\",\"email\":\"ada@example.com\"}","conversationId":"default","structuredOutput":true}
{"type":"structured_output","output":{"name":"Ada","email":"ada@example.com"},"conversationId":"default"}
{"type":"stream_end","model":"...","conversationId":"default","structuredOutput":true}
```

`stream_start` and progress precede these events; `stream_end` retains optional
usage metadata. The single final `stream_chunk` supports existing text clients.
The new `structured_output.output` contains the parsed, schema-validated object.
History stores the JSON text in `body` and the parsed object in `structuredOutput`,
also returned by message-history endpoints after reconnection. Failed or
interrupted structured turns emit an `error` and no successful `stream_end`,
`structured_output`, or assistant history record.

The sequenced `stream_start`, `stream_chunk`, and `stream_end` events and
`GET /api/conversations/:id/live` snapshots include `structuredOutput: boolean`.
This flag identifies the current stream's format, independently of runtime
capability, and is `false` for ordinary and direct CLI answers. A completed
stream retains its flag for as long as its text is exposed in the existing
recent-stream snapshot; a later ordinary turn resets it to `false`. Structured
renderers use this metadata to suppress raw JSON during streaming/reconnect,
then reconcile the final object with persisted message history. No partial JSON
or new model call is introduced, and the `structured_output` payload is unchanged.

| Error code | Meaning |
| --- | --- |
| `INVALID_RESPONSE_FORMAT` | Invalid format or schema; HTTP 400 at admission. |
| `STRUCTURED_OUTPUT_UNSUPPORTED` | Provider/transport lacks support; HTTP 400 at admission. |
| `STRUCTURED_OUTPUT_INVALID` | Missing, malformed, or schema-invalid final result. |
| `STRUCTURED_OUTPUT_FAILED` | Provider rejected the schema, refused, exhausted retries, or otherwise failed. |
| `STRUCTURED_OUTPUT_INTERRUPTED` | Turn interrupted before a validated result. |

Admission errors use `{ code, message }` in HTTP error bodies or WebSocket
`error` events. Runtime errors use WebSocket `error` events with the same fields.
Existing authentication and busy errors retain their behavior.

Queued turns preserve their own schema. Requests using `busyPolicy: "steer"`
queue as a new turn when either the incoming or active turn is structured;
REST receipts report `fallbackReason: "structured_output_requires_new_turn"`.
The schema is included in caller `requestId` deduplication and persisted pending
request recovery. Reusing a request ID with a different schema returns the
existing `REQUEST_ID_CONFLICT` error. Structured turns bypass answer-text
mode-trigger processing.

## Persistence

`dataDir` defaults to `<cwd>/data`. The default conversation stores messages, activity, model and effort state, uploads, init status, and provider session markers under `<dataDir>/<FIBE_AGENT_ID or CONVERSATION_ID or default>`.

Named conversations are indexed in `dataDir/conversations/index.json` and stored under `dataDir/conversations/<id>/`. Supported providers share the default workspace but keep session markers per conversation. `encryptionKey` enables AES-256-GCM for persisted JSON stores (`internal/storage`).

Uploads are conversation-scoped. `POST /api/uploads` and `GET /api/uploads/:filename` accept `conversationId`; omitted values target the default conversation.

`PLAYGROUNDS_DIR` is the shared root for the file explorer, shells and CLI/MCP tools. Blank means `<dataDir>/<storage-id>/playground`, using the same sanitized storage id as other data (or `default`); an explicit or linked override wins, and relative values are resolved to an absolute path at startup before it is exported to provider and MCP child processes. The data directory must be writable by the runtime user; linking replaces the directory atomically, so its parent must be writable too. Fibe MCP entries (the Go MCP daemon supervisor in `internal/mcp/daemon.go`, running a persistent loopback Streamable HTTP daemon with stdio fallback) receive the path and Host variables explicitly, because MCP clients may filter inherited environment; other MCP servers are left intact.

## Per-Agent browser

Personal and Team Agents have browser access by default. Everyone with access to an Agent can use the same browser profile and saved website sign-ins, even across conversations. The Agent password does not distinguish individual Team members. Pausing the managed tools does not isolate a user from an Agent with a shell or the Host's Docker socket.

To opt out, set `AGENT_BROWSER_POLICY=disabled` and restart the Agent. An explicit `trusted_single_user` policy still excludes Team Agents. A nonempty deployment setting `FIBE_BROWSER_POLICY` takes precedence. Missing Agent credentials, unknown policies and invalid Host or Agent bindings leave browser tools unavailable.

The runtime uses the existing Agent origin over HTTPS, the Host Docker socket, positive numeric `FIBE_AGENT_ID` and `FIBE_HOST_ID`, and a writable `agent-<id>-data` volume at `/app/data`. Docker must support volume subpaths and the default container hostname. A cold browser pulls the pinned LinuxServer Chromium image on demand. The pin identifies the multi-platform index so Docker can select Linux AMD64 or ARM64 on the Host. If the browser exits during startup, choose **Open browser** to retry with the same profile. Only the profile and a temporary connection directory are mounted in the browser. No Host browser ports are published. Each Agent keeps its profile on its current Host. Moving Hosts does not move sign-ins.

The browser starts off. Opening chat and checking status leave it off. A user can open it manually or ask an Agent with a connected chat to use it. A manual browser stays open until stopped. An Agent task releases the browser at turn end unless the user chooses **Keep open** or a handoff is pending. One conversation can own it at a time. Choose **Watch** for a read-only stream. **Take control** detaches automation before enabling keyboard and pointer input. Hiding or disconnecting leaves the Agent paused. **Return to Agent** closes the input stream before resuming the live tool call. If interrupted, reopen, check the page, return control and choose **Resume task**. A pending handoff stores an opaque request ID and scope to deduplicate the continuation. Stop cancels it. Clearing data while off erases only this Agent's browser profile.

| Route | Request and behavior |
| --- | --- |
| `GET /api/browser?conversationId=…` | Returns availability, phase, revision and Keep open. Another conversation sees only busy. Refresh on `browser_updated`. |
| `POST /api/browser/start` and `/api/browser/stop` | Start or stop asynchronously. Check status for completion. |
| `POST /api/browser/control` | Send `action` equal to `take`, `return`, `keep`, `resume` or `cancel`. |
| `POST /api/browser/clear-data` | Requires `confirm: true` and an inactive profile. |
| `POST /api/browser/admissions` | Returns a short-lived single-use ticket. |
| `POST /browser/admit` | Same-origin form with `ticket` and either `embed=1` or `window=1`. Redirects to the viewer with a Secure HttpOnly host-only cookie scoped to `/browser/`. |
| `GET /browser/` and `WSS /browser/api/websockets` | Gated desktop assets and one active stream. Reopening displaces the prior surface. |

The JSON routes require an explicit Agent Bearer credential. POST bodies must include `conversationId` and the current `revision`. Refresh after a conflict (409). Never put credentials or tickets in URLs. A stale or disconnected viewer can be reopened in chat with a fresh admission. If embedding is blocked, open a separate window. The proxy uses fixed private connections for the desktop and automation. File transfer and automatic clipboard sharing through the desktop are disabled.

The provider receives `browser_status`, `browser_open`, `browser_action`, `browser_request_takeover` and `browser_release` through `fibe-local`. The bundled Playwright server attaches to the managed desktop. Custom servers are preserved. See the [runtime instructions](../internal/browser/SKILL.md) for handoff behavior.

See [environment settings](../.env.example) for Go duration overrides. Startup and automation default to 5 minutes, stop to 15 seconds per stage, handoff to 10 minutes and admissions to 1 minute. A timeout never returns control by itself. Use Retry or Stop after startup failure, or retry Stop if cleanup failed. Reopening reconciles stale owned containers. Lower the 2 CPU and 2048 MiB per-browser ceilings using the Agent environment when the Host has limited capacity.

## Local MCP tools

Every provider that supports MCP receives a built-in stdio server, `fibe-local` (`FIBE_LOCAL_MCP_SERVER=1`, `internal/mcp/stdio_server.go`), next to the servers from `mcpConfig` (`MCP_CONFIG_JSON`). It forwards calls over loopback `POST /api/local-tool-call` to `internal/mcp/local_service.go`, which emits WebSocket events to Chat.

| Tool | Blocks the agent | Purpose |
| --- | --- | --- |
| `ask_user` | yes | Open question; Chat shows a question card; returns `{ answer }` |
| `confirm_action` | yes | Yes/no before a destructive action; returns `{ confirmed }` |
| `attach_file` | no | Snapshot a relative workspace `path` with optional plain-text `caption` into the current reply. |
| `set_mode`, `get_mode` | no | Agent mode (`exploring`, `casting`, `overseeing`, `build`) |
| `notify` | no | Toast (`info`, `success`, `warning`, `error`) |
| `set_title` | no | Activity run title |

Use `attach_file` for deliverables. Chat clients cannot open Agent-local filesystem or loopback links. Use reachable HTTP(S) URLs for web destinations. Save files in the Agent workspace before calling the tool. Each turn accepts up to five files, 20 MiB each. For example, `{"path":"models/horse.glb","caption":"Chestnut horse"}`. The runtime requires an active scoped turn and assigns a new upload name each time. It returns the filename, type and size to the provider. No public links or inline binary data are needed. Images, self-contained uncompressed GLB 2.0 models and ordinary supported documents are accepted. Active HTML is excluded. On replies with files, `stream_end` includes the saved `messageId`, `body` and `attachments`. The same attachments are returned by message history. Clients can download the original even when they cannot preview it.

Blocking calls time out after `ASK_USER_TIMEOUT_MS` (default 300000).

`ask_user` accepts optional `suggestions` (up to six short strings of up
to 80 characters). Selecting a suggestion fills the editable answer.
Submission still returns `{ answer: string }` and accepts free text.

### Question forms

`questionForms: true` in runtime config enables the optional `questions` array
on scoped `ask_user` calls, `ask_user_prompt` events and pending question
snapshots. The event keeps `kind: "question"` and a flattened `question`.
Forms contain 1–8 ordered items, each with `id`, `prompt`, optional `header`,
`multiSelect`, `allowCustomText` and up to 16 options with a `label` and
optional `description`. The MCP call also takes the existing plain question.

Send `{ "answers": [["SQLite"], ["Tests", "Lint"]] }` or `{ "skipped": true }`
to the existing prompt answer endpoint. WebSocket `answer_user_question`
uses the same fields with `promptId`. Each inner list answers one item.
The MCP result includes the ordered answers and a readable `answer`.
Older clients can send one text answer per line or answer follow-up cards
one at a time. Invalid structured REST answers return 400 and leave the
prompt open. The first valid response wins.

Native forms cover Claude AskUserQuestion, Codex request_user_input,
OpenCode question and simple MCP string or enum fields. Unsupported
elicitation schemas and URL flows are cancelled. Forms without an attached
conversation client, expired forms and skipped forms return no user choice.
The mock provider accepts a prompt ending in `[mock:questions]` for testing.

When a prompt is answered or expires, `prompt_closed` carries its `promptId` to
the same subscribers as the original card. Replies stay private. A scoped
prompt adds `waitingForInput: true` to its row in `GET /api/conversations`.
The runtime sends a payload-free `conversations_updated` event to refresh
sidebars when a scoped prompt opens or closes. Processing state is unchanged.

## Container logging

The API writes one JSON object per line to stdout or stderr for filtering by level, context, and request ID.

| Env or setting | Description |
| --- | --- |
| `LOG_LEVEL` | `error`, `warn`, `info` (default), `log`, `debug`, `verbose` (case-insensitive). `info` and `log` are equivalent. |
| `PLAYGROUNDS_DIR` | Active workspace path for file explorer, editor, uploads into playground, and terminal cwd. The Fibe CLI manages local playground linking; fibe-agent does not validate symlink targets itself. |

### Provider and frontend environment

`AGENT_PROVIDER` accepts `mock`, `gemini`, `antigravity`, `claude-code`, `openai`, `openai-codex`, `cursor`, `pi`, `opencode`, and `opencodex` (`opencodex` is an alias of `opencode`). `AGENT_AUTH_MODE` accepts `oauth` or `api-token`.

In `api-token` mode, provider strategies read their provider-specific API key env vars:

| Provider | API-token env vars |
| --- | --- |
| Claude | `ANTHROPIC_API_KEY`, `CLAUDE_API_KEY`, `CLAUDE_CODE_OAUTH_TOKEN` |
| OpenAI / Codex | `OPENAI_API_KEY` |
| Gemini / Antigravity | `GEMINI_API_KEY`, `GOOGLE_GENERATIVE_AI_API_KEY`, `GOOGLE_API_KEY` |
| Cursor | `CURSOR_API_KEY` |
| [Pi](providers/runtime-contracts.md#pi) | `OPENROUTER_API_KEY`, `OPENAI_API_KEY`, `ANTHROPIC_API_KEY`, `GEMINI_API_KEY`, `DEEPSEEK_API_KEY` or scoped native files |
| OpenCode | `ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, `GEMINI_API_KEY`, `GOOGLE_GENERATIVE_AI_API_KEY`, `GOOGLE_API_KEY`, `OPENROUTER_API_KEY`, `DEEPSEEK_API_KEY` |

Chat detects standalone and embedded modes. Unless set, `VITE_THEME_SOURCE` and `VITE_LOCALE_SOURCE` use `localStorage` when standalone and `frame` in an iframe. Embedded mode hides theme and locale controls unless their hide settings (for example `VITE_HIDE_THEME_SWITCH`) are explicitly false.

**Log shape:** `{ "timestamp": "<ISO8601>", "level": "log", "context": "<optional>", "message": "<string>", ... }`

- Application logs use the class or module name as `context`.
- HTTP requests are logged once on response with `context: "http"`, `message: "request"`, plus `requestId`, `method`, `url`, `statusCode`, and `durationMs`.
- WebSocket connects, disconnects, and client actions are logged with `context: "ws"`.

## WebSocket `/ws`

**Path:** `/ws` on the same host/port as the API, with no `/api` prefix.

Both `/ws` and `/ws-terminal` check browser origins at upgrade. A browser on another host must be listed explicitly in `CORS_ORIGINS` using an HTTP or HTTPS origin including any port. A wildcard for the HTTP API does not grant browser WebSocket access. Native clients may omit Origin. The token check applies independently.

**Query params:**

| Param | Description |
| --- | --- |
| `token` | Required only when `agentPassword` is configured. |
| `conversation_id` or `c` | Conversation id to bind the session to. Defaults to `default`; unknown non-default ids close with `4004`. |
| `activity` | `none` skips the connect-time `activity_snapshot`; live activity events are still sent. |

**Behavior:**

- Multiple chat WebSocket sessions may be connected at once. The limit is `websocketMaxConnections` / `WEBSOCKET_MAX_CONNECTIONS`, default `5`.
- When the limit is reached, the oldest connected session is evicted with close code `4002` and reason `Session taken over by another client`.
- Unauthorized connections close with `4001`.
- On connect, the server sends `{ type: "conversation_id", conversationId }`.
- Session count changes are broadcast as `sessions_updated`.

**Close codes:** `4001` = unauthorized; `4002` = oldest session evicted at connection cap; `4004` = unknown conversation id. Shared constants also define `4000` for older single-session takeover semantics, but the current multi-session server does not emit it.

### Client -> Server

| action | payload | Description |
| --- | --- | --- |
| `check_auth_status` | - | Request provider auth status. |
| `initiate_auth` | - | Start provider auth flow. |
| `submit_auth_code` | `{ code }` | Submit OAuth/code. |
| `cancel_auth` | - | Cancel in-progress auth. |
| `reauthenticate` | - | Clear credentials and re-authenticate. |
| `logout` | - | Stop running turns and log out from provider. |
| `send_chat_message` | `{ text, images?, audio?, audioFilename?, attachmentFilenames?, busyPolicy?, responseFormat? }` | Send a user turn. Text may contain `@path` references to playground files; attachment filenames come from `POST /api/uploads`. |
| `queue_message` | `{ text, responseFormat? }` | Explicitly queue a message while busy. |
| `steer_message` | `{ text, responseFormat? }` | Try to steer the active run when the provider supports it. |
| `submit_story` | `{ story, activityId? }` | Submit activity story after stream end. `activityId` is the one `stream_end` named; a story for an earlier turn is ignored once the next turn runs. |
| `get_model` / `set_model` | `{ model }` for set | Read or update current model. |
| `get_effort` / `set_effort` | `{ effort }` for set | Read or update conversation effort (`auto`, `low`, `medium`, `high`, `xhigh`, `max`). |
| `interrupt_agent` | - | Stop the current provider run. |
| `set_agent_mode` | `{ mode }` | Set agent mode. |
| `answer_user_question` | `{ promptId, answer }` (legacy `questionId` alias) | Reply to `ask_user_prompt`. |
| `confirm_action_response` | `{ promptId, confirmed }` (legacy `questionId` alias) | Reply to `confirm_action_prompt`. |
| `reset_conversation` | - | Archive current messages and start fresh. The provider starts a new session. |

### Server -> Client

Each message is JSON with a `type` field.

| type | Description |
| --- | --- |
| `conversation_id` | Session conversation id sent immediately after connect. |
| `sessions_updated` | Current connected chat WebSocket count. |
| `auth_status`, `auth_url_generated`, `auth_device_code`, `auth_manual_token`, `auth_success`, `logout_output`, `logout_success` | Provider auth lifecycle. |
| `error`, `control_result` | Error/control responses. The error that ends a turn reaches every client of its conversation. |
| `message` | Persisted message event. |
| `stream_start`, `stream_chunk`, `stream_end` | Assistant stream lifecycle; `stream_end` may include `usage` and `model`. |
| `reasoning_start`, `reasoning_chunk`, `reasoning_end`, `thinking_step`, `tool_call`, `file_created` | Activity/thinking/story events. |
| `activity_snapshot`, `activity_appended`, `activity_updated` | Activity store synchronization. |
| `turn_progress` | Optional live plan and recent tool activity for one turn, keyed by `activityId`. |
| `playground_changed` | Playground watcher changed. |
| `model_updated`, `effort_updated`, `agent_mode_updated` | Shared runtime state changes. |
| `ask_user_prompt`, `confirm_action_prompt`, `notify`, `set_title` | Local MCP tool events for the chat UI. |
| `conversation_reset`, `conversation_deleted` | Conversation lifecycle broadcasts. |

Provider auth status payloads use `status: "authenticated"` or `status: "unauthenticated"`.
Structured error payloads may include `code: "NEED_AUTH"`, `code: "AGENT_BUSY"`, or `code: "BLOCKED"` so clients can render auth, busy, and blocked states without parsing message text.

### Native session controls

When `GET /api/runtime-config` advertises `sessionActions: true`, check availability
for the current conversation. Claude Code, Codex app-server, Pi RPC and OpenCode serve
support both actions. A saved provider session and Chat history are required.
Empty, read-only, busy and queued conversations and those awaiting input do
not offer actions. The mock provider simulates both operations for tests.

POST with no body. A concurrent operation or unavailable control returns 409.
Provider errors return 502. A fork resumes a separate native session with a
copy of messages, activity and referenced uploads. It inherits no delivery
receipts or pending work. Workspace files stay shared. Compaction changes
provider context in place and preserves the Chat transcript. Both operations
retain the existing provider approval settings.

### Turn progress

`turn_progress` carries a complete replacement for the matching activity entry's
optional `progress` field. Clients can recover it from `activity_snapshot` on
reconnect. The original story and tool events still work independently.

```json
{
  "type": "turn_progress",
  "activityId": "a1",
  "progress": {
    "plan": [{ "text": "Run tests", "status": "in_progress" }],
    "tools": [{ "id": "t1", "name": "Bash", "command": "npm test", "status": "running" }]
  }
}
```

The Agent keeps up to 50 steps and 24 recent tools per turn. A new plan replaces
the previous plan, including when a provider clears it. Tool IDs pair starts
and results within one turn. See `TurnProgress` in `shared/types.ts` for statuses
and optional fields. A tool without a result when the turn ends is unfinished.

Plan sources include Codex plan updates and task lists, Claude TodoWrite,
OpenCode todos and Gemini write_todos. Tool fields depend on the provider.
The activity store retains text previews of up to 500 characters, including
command output and single-file patches when available. Previews strip terminal
escapes and redact common credential patterns. Treat activity as private
workspace data. These events require no client action or approval.

## WebSocket `/ws-terminal`

**Path:** `/ws-terminal` on the same host/port as the API, with no `/api` prefix.

At the terminal limit, a new shell is refused. Existing shells stay connected.

**Auth:** same `?token=<password>` behavior as `/ws`.

Each connection spawns a dedicated native Go PTY (`github.com/creack/pty`) shell session in `PLAYGROUNDS_DIR`. Multiple terminal sessions can run at once. Client messages are raw strings written to PTY stdin, except JSON resize messages:

```json
{ "type": "resize", "cols": 120, "rows": 40 }
```

Server messages are raw terminal output, batched roughly every 16 ms. The PTY is killed when the WebSocket closes or the PTY process exits.

### Scheduled delivery identities

REST send-message endpoints accept an optional caller-generated UUID `requestId`.
Caller-ID requests also require `storeGeneration` from the explicit authenticated
`GET /api/agent/status?deliveryScope=true&conversationId=...` handshake. Its
`deliveryScope` returns `{ accepted: true, conversationId, storeGeneration }`.
Without an explicit target, the handshake selects the only active conversation,
or Inbox when none is active; multiple active conversations are refused. Pin that
resolved conversation and generation before the first POST. Ordinary status
requests retain their previous response and do not initialize delivery metadata.
The existing user-message ID equals that UUID. Identical normalized requests replay
the original admission identity and resolution/fallback, while executionState reports current progress; different text, requested conversation, image inputs,
attachments or busy policy with that UUID return `409 { "error": "REQUEST_ID_CONFLICT" }`. Ordinary
manual messages continue to allocate their own identities.

Acceptance means the user message and pending request are durably stored. It does
not mean the provider finished the turn. `executionState` is pending, running,
completed, failed or outcome_unknown. Pending queued requests are recovered in
message order through existing routing after restart, retaining their saved
conversation and any operator edits. A strict running checkpoint precedes provider
or native steering effects. Running requests found at startup become
outcome_unknown: retry returns `409 REQUEST_OUTCOME_UNKNOWN` with the original
messageId and never repeats that uncertain effect. Terminal receipts retain their
identity. Storage failure before admission prevents provider/queue effects.

These identities are retained with their conversation messages. A fixed-size
`message-store-generation.json` sidecar holds the opaque scope UUID; `messages.json`,
archives, exports and control-plane history retain their message-array format.
History/privacy reset and intentional caller-message deletion invalidate the old
scope. Removing ordinary messages does not rotate it. An old scoped retry returns
`409 STORE_GENERATION_CHANGED` with its original messageId and cannot recreate a
deleted identity. Generation and row presence are checked after asynchronous
preparation and again before provider/steering effects.

Back up history and its sidecar together from a quiesced runtime. Restoring only
history creates a fresh scope and leaves old pending receipts unknown; restoring
only the sidecar with missing history also creates a fresh scope. Corrupt history
or metadata fails closed until explicit repair/reset. A consistent complete
restore retains identity and pending recovery. Rewinding a snapshot taken before
an effect cannot prove what happened afterward: use a fresh generation rather than
reusing such an old scope. There is no independent permanent delivery archive.
Interrupted provider operations remain uncertain and require review.

Scheduled delivery requires an upgraded runtime supporting this handshake. The control plane
defers legacy runtimes with an explicit error instead of sending an unsafe retry.


## Attachment sends, prompts and stream recovery

Chat displays the queue above the composer in writable conversations. It
uses the stable queue entry `id` to edit text (`PATCH` with `{ text }`), remove
an entry (`DELETE`), or reorder entries (`POST` to `queue/reorder` with
`{ turnIds }`). Optional `canSteer: true` on an eligible queued entry enables
an attempt to steer the running turn (`PATCH` with `{ policy: "steer" }`).
If the provider queues the request, it remains visible in the queue.
On explicit removal, `queue_updated.removedMessageId` identifies the deleted
history row. Ordinary drains preserve the history row.

The exact mobile request/response/event contract is [contracts/mobile-client.md](../contracts/mobile-client.md).

REST sends permit omitted/blank `text` when `images` or `attachmentFilenames` name existing uploads in the target conversation, or `images` contains image data URLs. Entirely empty messages remain 400; unknown upload identities on attachment-only sends return 400 `Uploaded file not found`. Existing text-bearing sends keep their upload validation/acceptance behavior. Image-only REST sends also accept image data URLs. Upload success does not imply that the provider can interpret that format. Limits remain 20 MiB per file; web composer limits remain five images plus five documents.

Successful sends include `resolution: "started" | "steered" | "queued"`. A steer fallback includes `fallbackReason`: `steer_unsupported_content` for attachment content unsupported by the strategy, `steer_unsupported` for a strategy without steering, or `steer_queued` for provider queue/restart behavior. Only immediate handled steering reports `steered`. Codex supports full file-path/OCR context in steering; other strategies queue attachment-bearing messages intact. `resolvedPolicy` remains the legacy provider/control policy field. Stop response and queue cancellation endpoints are unchanged.

Successful identified-send admission outcomes persist with the user message. Pending turns still recover through the existing delivery protocol; running turns found after restart still return `REQUEST_OUTCOME_UNKNOWN`. Only permanent validation rejections (invalid body/unknown uploaded file) are retained in process memory for the latest 1000 request IDs. Transient busy/auth/conversation availability rejections are re-evaluated on retry. Reusing a retained ID with a different normalized body returns `409 { "error": "REQUEST_ID_CONFLICT" }`. Reset/deletion invalidates the old store generation. Keep the original request UUID, delivery scope and payload after any uncertain send outcome.

Uploads preserve original filename, media type and byte size in `<storedFilename>.attachment.json` beside the stored file. History and `message` events retain existing filename arrays and include `attachments: [{ storedFilename, originalFilename, mediaType?, size?, kind: "image" | "document" }]`. Old records are returned without synthesized metadata; clients use the stored filename when original-name metadata is absent. Downloads retain their existing opaque URL identity and Content-Disposition header; clients choose display/export names from metadata. Web chat uses original names on document chips/downloads and image labels.

`GET /api/conversations/:id/live` includes `pendingPrompts`, each with a stable `promptId` (equal to legacy `questionId`), `kind: "question" | "confirmation"`, and the existing prompt payload. Prompt events carry both identities. Conversation-less prompts remain visible/answerable in every conversation; scope checks apply only to prompts with an explicit conversationId. Prompts remain available through socket reconnect until answered, timeout or runtime shutdown. They do not survive process restart.

`POST /api/conversations/:id/prompts/:promptId/answer` accepts `{ answer: string }` or `{ confirmed: boolean }`, returning `200 { accepted: true }`. Stale, unknown, wrong-conversation and wrong-kind answers return `409 { "error": "stale_prompt" }`. WebSocket `answer_user_question` and `confirm_action_response` carry `promptId` (legacy `questionId` accepted), and stale replies emit `{ type: "error", error: "stale_prompt", statusCode: 409 }`. Web chat fetches live prompts on reconnect and refreshes them after stale replies.

`stream_start`, `stream_chunk`, `stream_end`, and `queue_updated` carry `streamId` and a monotonically increasing per-conversation `revision`. The live snapshot carries the same epoch identity and latest revision. `queue_updated` contains the full `queue` and `queuedTurns` count after each insertion, removal, edit, reorder or drain. Queue entries include `imageUrls` and `attachmentFilenames` when present. Revisions and stream identity last for the runtime's conversation sequencing epoch and reset with a new identity on runtime restart or conversation deletion/recreation. Subscribe and buffer events before fetching history/live; apply only same-epoch events with revision greater than the snapshot. Refresh on a changed epoch. At stream completion refresh history and deduplicate persisted message IDs. There is no event replay endpoint.


## Native model and effort controls

Public `GET /api/runtime-config` adds `lockChatModel: boolean`, computed with the existing `truthy(process.env.LOCK_CHAT_MODEL)` helper (`1`, `true`, `yes`, ignoring surrounding whitespace/case; absent/other values are false). Native clients disable model selection when true and accept an absent field from older runtimes. Existing response fields remain unchanged.

Model options remain the existing authenticated `GET /api/model-options` string list. Current model and selection use unchanged WebSocket `get_model`, `set_model` `{ model }`, and `model_updated`.

Use the shared `EFFORT_OPTIONS` list (`auto`, `low`, `medium`, `high`, `xhigh`, `max`) and the existing `get_effort`, `set_effort` `{ effort }`, and `effort_updated` messages. Selecting `auto` saves that choice even if the Agent has a fixed default. See [provider behavior](providers/runtime-contracts.md#model-and-effort-defaults).

The existing request-conflict error remains `REQUEST_ID_CONFLICT` (Contract mapping for logical `request_conflict`). Live processing/finalization fields also retain existing semantics. Only sequencing fields are additive.

### Mobile notifications

When connected to a Fibe installation, the Agent sends authenticated
`PUT /api/agents/{id}/mobile-push` callbacks for queued, working, input needed,
approval needed, reply ready, failed, stopped and idle transitions. The callbacks
contain an event ID, event time, conversation ID and optionally a saved message
ID. They carry no prompts, replies, files, tool arguments or credentials from the
conversation. They work with transcript synchronization disabled. If message
sync is enabled and a reply is waiting to upload, the reply-ready callback
first gives that conversation one upload attempt to supply a preview. A failed
upload or a wait reaching the sync request timeout still allows the callback.

The installation checks its notification switch and each user's current access
before it queues delivery to enrolled devices. The app retrieves details from
the installation when opened. Callbacks run asynchronously and retry a transient
failure once. Older installations can ignore them.
