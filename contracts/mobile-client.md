# Mobile agent client contract

All REST paths include `/api`. Guarded REST routes accept `Authorization: Bearer <agentPassword>` (or the existing `token` query parameter); `/ws?token=…&conversation_id=…` uses the same password. Without configured `agentPassword`, guards are open. Use an explicit conversation ID. `AgentAuthGuard` applies to `/api/conversations`, including the prompt-answer and request-state routes. Native clients should send the bearer credential on all requests.

## Contract mapping

The scoped send retains its existing 201 status; the unscoped send retains 202. Existing `requestId` (UUID), `storeGeneration`, `executionState`, `resolvedPolicy`, upload `filename`, history `imageUrls` / `attachmentFilenames`, and prompt `questionId` remain supported. Obtain `{ deliveryScope: { accepted: true, conversationId, storeGeneration } }` from `GET /api/agent/status?deliveryScope=true&conversationId=<id>` before an identified send. Persist that scope and the exact payload for retries. `questionId` is the existing prompt identity; `promptId` exposes the same UUID additively.

## Sends and Stop response

`POST /api/agent/send-message` (202) or `POST /api/conversations/:id/agent/send-message` (201, existing Nest default):

```json
{"text":"","conversationId":"…","images":["stored.png"],"attachmentFilenames":["stored.pdf"],"busyPolicy":"steer","requestId":"<UUID>","storeGeneration":"<UUID>"}
```

All body fields are optional; scoped routes use the path ID. `text` may be absent/blank with existing uploaded images/documents in this conversation or image `data:` URLs. Entirely empty requests return 400 with the existing text-required message. For attachment-only sends, missing/unsafe upload identities return 400. Text-bearing requests retain their existing upload validation/acceptance behavior. REST attachment-only sends accept base64 image data URLs in `images`; `attachmentFilenames` must name existing regular upload files. Existing WebSocket image inputs remain supported. Policy is `reject` (default), `queue`, or `steer`.

Success: `{ accepted: true, messageId, conversationId?, resolvedPolicy?, executionState?, resolution: "started" | "steered" | "queued", fallbackReason? }`. Only handled immediate steering reports `steered`. If the provider cannot take a steer in flight, the Agent can queue the complete payload and its attachments for a later turn. An identified steer with an inconclusive provider acknowledgement settles as `outcome_unknown`. The runtime does not queue that payload again. A queued steer fallback reports `queued`, with `steer_unsupported_content` for unsupported attachments, `steer_unsupported` when no steer method exists, `structured_output_requires_new_turn` when either turn uses structured output, or `steer_queued` when steering requires a later turn.

Retry with the saved request UUID, `storeGeneration`, and exact persisted payload. The runtime compares the existing fingerprint of trimmed text, resolved conversation, ordered image and document lists, submitted busy policy, and any `responseFormat` serialized in its original key order. Preserve the payload even if a re-encoded schema would be equivalent. An accepted request normally replays its admission identity and resolution with current `executionState`. A persisted pre-effect `pending` request can still be re-admitted. A settled request is never executed again by a same-ID retry in the retained scope.

For identified sends, after validation and scope resolution, the runtime first checks the supplied generation against the active store (`STORE_GENERATION_CHANGED`). It then checks a matching cached, in-flight, or retained identity for a different fingerprint (`REQUEST_ID_CONFLICT`). With a matching retained fingerprint, a receipt from a different generation than the supplied generation, or one in `outcome_unknown`, uses `REQUEST_OUTCOME_UNKNOWN`. An initial send with an inconclusive steer acknowledgement uses that same conflict response. These three names are internal causes. Each produces the same wire body, `{ "statusCode": 409, "message": "Unknown error", "error": "ConflictException" }`, with no request identity or cause in the response. Treat an undifferentiated 409 as a conflict requiring review. Do not guess its cause or automatically resend the delivery with either the same or a new ID.

Other send errors retain their existing statuses and messages: 400 `text is required and must be non-empty` or `Uploaded file not found`, 403 `NEED_AUTH`, 404 `Conversation not found`, and 409 with the busy reason. A guard rejection is 401 `Unauthorized`. DTO validation is 400. Invalid `responseFormat` or a provider or transport that does not support it also returns 400. The `message` explains the validation or support error, and the internal code is omitted. The global filter uses `{ statusCode, message, error }` with the exception class name in `error` and the first validation message when the exception contains a message array.

Successful receipts are persisted on existing user messages for as long as that conversation's current history remains. Reset rotates the store generation. Successful identified queue cancellation removes the receipt and reserves its request UUID against a same-generation retry. Deletion removes the active conversation bundle. In-flight admissions are memory-only and removed on settlement. Only permanent validation rejections (invalid body or unknown uploaded file) are cached in process memory, bounded to the latest 1000 receipts; transient rejections such as busy/auth/conversation availability are re-evaluated on retry; entirely empty HTTP bodies retain their existing immediate 400 validation before admission; eviction or process restart ends their replay retention. Legacy receipts lacking a saved outcome retain existing execution-state recovery behavior.

`POST /api/agent/interrupt` or `/api/conversations/:id/agent/interrupt` interrupts the response only; unchanged response. `DELETE /api/conversations/:id/queue/:turnId` cancels queued work; existing response unchanged. Reorder applies each listed identified entry once. Reset waits for identified work to leave the queue by rejecting the reset while that work is still preparing or waiting.

## Uploads and history

Assistant replies can also carry `attachments`. These use the existing conversation upload endpoint. Render an inline viewer for `mediaType: "model/gltf-binary"`, an image for `kind: "image"`, and a named file otherwise. Optional `caption` is plain text. An attachment-bearing `stream_end` adds `messageId`, `body` and `attachments` to the live event. Reconnecting clients should load the saved row. Preserve each reply independently.

The bundled GLB viewer exports a PNG of the current view or a six-second orbit as GIF or video. It runs locally. Web chat grants the sandbox permission to download. Native hosts register the WebKit reply handler `fibeExport` or transfer a private Android message port tagged `fibe-export`. Only the main bundled document may use it. Each export starts with `<extension>:<byte count>` (png, gif, mp4 or webm, maximum 24 MiB). Base64 chunks of 48 KiB decoded follow, with a shorter final chunk if needed. The host replies `ok` after each message, validates type and length, derives the suggested name from attachment metadata and offers the system save dialog. No destination path or URL comes from the viewer.

`POST /api/uploads?conversationId=<id>` multipart file: existing `{ filename }` plus `{ storedFilename, originalFilename, mediaType, size, kind }`, where `kind` is `image` or `document` and `size` is bytes. Existing type policy and 20 MiB limit remain: blocked types are 400 `Unsupported or blocked file type`; oversized multipart files return 413 `{ "statusCode": 413, "message": "FST_REQ_FILE_TOO_LARGE", "error": "PayloadTooLargeException" }`. Download via authenticated `GET /api/uploads/:filename?conversationId=<id>`.

A request with an invalid schema can return this 400 response.

```json
{"statusCode":400,"message":"schema must be a JSON Schema with type: object","error":"BadRequestException"}
```

An attachment-only send with a document data URL or a missing upload returns 400.

```json
{"statusCode":400,"message":"Uploaded file not found","error":"BadRequestException"}
```

`GET /api/conversations/:id/messages` and `/api/messages` retain array responses and gain per-message `attachments: [{ storedFilename, originalFilename, mediaType?, size?, kind }]`. Metadata is persisted beside uploaded files and in message history. Old records without metadata are returned unchanged: clients use the stored filename from `imageUrls` / `attachmentFilenames` when attachment metadata or originalFilename is absent. No metadata is synthesized into legacy messages. Existing filename arrays remain authoritative upload identities.

`GET /api/conversations/:id/messages` accepts optional paging. `?limit=N` (integer 1-500) returns the newest N messages; `?before=<messageId>&limit=N` returns the N messages immediately before that message; `before` alone returns every earlier message. Pages are oldest first with the same element shape (activity usage enrichment included) and carry `X-Has-More: true|false` (older messages exist before the first returned one). An unknown `before` id is 404 `Message not found`; an invalid `limit` (non-integer, below 1, above 500, repeated) or empty `before` is 400. Without either parameter the full array is returned exactly as before, with no `X-Has-More` header.

`/ws?...&activity=none` skips the connect-time `activity_snapshot` for that connection; live `activity_appended` / `activity_updated` events during a turn are unchanged. Clients that omit the parameter keep receiving the snapshot.

Clients may ignore [turn progress](../docs/API.md#turn-progress). When supported,
replace the matching activity's optional `progress` field on each `turn_progress`
event. Delegated tool entries can carry optional `role` and `model` labels.
These are display values. They do not change the conversation model.
A missing field means no progress is available. The Agent expects no
acknowledgment. Diff review comments are composed locally and sent as ordinary
Chat text only when the user sends the draft.

## Request replies

Web Settings labels `GET /api/data-privacy/export` and `DELETE /api/data-privacy` as Default conversation actions. The delete confirmation specifies local data for Default, and Settings reloads the chat after a successful response. The export downloads the Default bundle's response as supplied by the runtime. An export containing an attributed assistant row can look like this.

```json
{"messages":[{"id":"a1111111-1111-4111-8111-111111111111","role":"assistant","body":"Here is the result.","created_at":"2026-12-11T12:00:00.000Z","model":"openai-codex","requestId":"11111111-1111-4111-8111-111111111111"}],"activities":[],"model":"openai-codex","effort":"low","exported_at":"2026-12-11T12:01:00.000Z","agent_id":"default"}
```

Saved assistant messages add optional `requestId: string`, the canonical lowercase UUID of the identified send that owns the turn when ownership can be established. The runtime omits the field for turns without an identified owner, uncertain attribution, synthetic notices such as restart recovery, and unlinked legacy messages. A present field is never `null`. User rows are unchanged. All representations of the saved assistant row use this field, including `/api/conversations/:id/messages` with or without paging, `/api/messages` with or without `conversationId`, and saved messages in `/api/data-privacy/export`. The current `message` WebSocket event carries a user row. `stream_start`, `stream_chunk`, `stream_end`, `structured_output`, `/api/conversations/:id/live`, and `activity_snapshot` carry transient data or activity entries and gain no reply fields. There is no new event or snapshot.

`DELETE /api/data-privacy` erases the live default bundle's local data. It returns 200 `{ "success": true, "message": "Data deleted successfully" }` after removal. Requests for the default conversation that arrive during the removal wait for it and then use the empty conversation. A cleanup failure returns 500 `{ "statusCode": 500, "message": "Failed to delete conversation data", "error": "InternalServerErrorException" }`.

A turn's reply is its saved final user-visible assistant message, including a structured answer, the existing no-visible-output response, or a partial response saved when Stop interrupts a turn. The runtime uses the exact assistant row saved by that turn's finalizer, excluding tool and activity records and recovery notices. Callers use the `replyMessageId` from the state read to select the reply by exact message `id`.

Only the turn's primary request can resolve to its reply. Handled steers and other requests merged into the turn get no reply link of their own. The assistant row's `requestId` remains the turn owner's ID and can be absent when that turn began without an identified send. Late acknowledgements and fallbacks after an attempted provider steer also leave the steered request without a reply link.

### Read request state

`GET /api/conversations/:id/requests/:requestId?storeGeneration=<UUID>` uses `AgentAuthGuard`. Pass the explicit conversation ID, the original request UUID (versions 1–8, case-insensitive, normalized to lowercase), and exactly one `storeGeneration` query value, the lowercase v4 UUID from the saved delivery scope. There is no request body. Conversation IDs can be up to 128 URL-safe characters. Distinct IDs can coexist when they resolve to distinct directories. Creation rejects aliases of a directory already owned by another conversation. The read uses the active conversation store and does not create a conversation, a generation, or an admission.

200 returns `{ requestId: string, executionState: "pending" | "running" | "completed" | "failed" | "outcome_unknown", replyMessageId: string | null }`. All three keys are required. A non-null `replyMessageId` is the exact ID of a durably saved assistant reply whose `requestId` matches this request, and is returned only while the proof for the active history and delivery scope holds. `pending`, `running`, and `outcome_unknown` return `null`. `completed` can return `null` for legacy receipts or when attribution, the reply in active history, or its proof is missing or uncertain. `failed` can include the ID of an attributed partial reply saved while settling an interrupted turn, subject to the same proof requirement. Fetch or page history and match the exact ID when the caller needs the message body.

400 uses the runtime error envelope with `message: "Invalid requestId"` for a malformed request UUID, or `message: "storeGeneration must be a UUID"` for a missing, repeated, or invalid generation. The guard returns the existing 401 Unauthorized response for requests that reach the route. The Go HTTP server rejects invalid percent encoding before routing with 400 `{ "statusCode": 400, "message": "Invalid URL", "error": "BadRequestException" }`. An overlength request ID returns the same 400 envelope as other invalid IDs. These responses omit the request target. 404 `{ "statusCode": 404, "message": "Request not found", "error": "NotFoundException" }` covers a missing conversation, unknown or expired request, a different conversation or generation, and a receipt whose committed admission or execution state cannot be confirmed. Both the active store and the receipt must match the supplied generation. 429 and server errors use the existing runtime error handling and carry no request state. Interpret 404 according to whether the send was acknowledged, as described in [Client observation](#client-observation).

Request state and reply associations live in the current conversation history and have no time-based expiry. The read is scoped to the current bundle and generation. After deletion or reset, the old request-state scope returns 404. Do not follow the old delivery into a replacement conversation or generation. Successful deletion durably isolates the old history directory and stops the session without waiting for provider completion. When the directory move fails and the original bundle is retained, the generation stays valid and any waiting completion resumes. Delayed callbacks do not publish history or settle receipts in a replacement bundle. Cancelling an identified queued turn removes only its receipt and leaves sibling requests in the same generation. Validation rejections and admissions that exist only in memory are outside this read.

On restart, the read can use retained receipts when matching durable evidence confirms them. A reply link also requires durable publication evidence that matches the active history file and conversation directory. Default-store hydration preserves local rows, including settled replies and delivery receipts, while adding missing ordinary remote rows. An admission that is still `running` at recovery becomes `outcome_unknown` when its generation remains valid. After an interrupted history publication, a surviving guard can recover pending receipts already proved by the previous checkpoint and suppresses earlier reply links. An older guard without prior receipt evidence invalidates its generation before new admissions. Eligible pending work resumes from the saved queue position and effective payload, including acknowledged edits. A fallback queued after a definitive steer rejection resumes as a separate turn. Editing an identified turn to steer keeps it queued if either the turn or the active run uses structured output. A receipt from before a generation change remains unavailable to the read. A restart notice cannot satisfy a reply lookup.

### State transitions

| Case | Request state and reply |
| --- | --- |
| Starts at once | Admission persists `pending`, then checkpoints `running` before the provider call. After durable settlement of a successful turn with an attributable saved answer, `completed` carries its reply ID only while the proof for the active history and delivery scope holds. The first read may already see `running` or a terminal state. |
| Queued | Normally `pending` while waiting, then `running` when execution begins. A separately executed queued request is eligible for its own reply link on success under the same proof requirement. This includes a steer redirected to a normal queue before a provider steer call, when it later runs as its own request. A steer fallback after an attempted provider steer is persisted as pending with its full payload and runs separately with a null reply link. |
| Steered | `running` before the provider is asked to steer. A handled steer can settle with the absorbing execution and returns a null reply ID when readable. The same rule applies to queue-to-steer promotion. If the result arrives too late or promotion races with drain or removal, the request can remain unresolved or settle with a null reply ID. |
| Queued request cancelled | A successful queue removal deletes the receipt. The read returns 404. There is no `cancelled` state. If execution or steering won the race and removal reports `removed: false`, read the request normally. |
| Stop during a run | The interrupt receipt acknowledges the attempt. While the receipt remains readable, the request keeps its current state until the turn settles. A readable interrupted settlement is `failed`, with a reply ID only if an attributed partial was durably saved and its reply proof still holds. If the run finishes normally before Stop takes effect, normal completion applies. Stop does not remove other queued requests. |
| Run fails | A committed failure reads as `failed` while the receipt is available. A run that saves no assistant reply has a null reply ID. Execution state describes runtime settlement. For example, a direct CLI turn can complete with command error text as its saved answer. |
| Runtime restarts during a run | A still-`running` receipt becomes `outcome_unknown` with a null reply ID. A committed settlement can still link when the receipt and reply are retained and durable publication evidence matches the active history and scope. A pre-effect queued admission that is still `pending` in the current generation may be re-admitted. |
| Retry with the same request ID | Retry the exact saved payload and generation under [Sends and Stop response](#sends-and-stop-response). The existing send response can replay admission and current `executionState`. The state read can return a retained reply ID while the proof for the active history and scope holds. A supplied generation mismatch, a fingerprint conflict, or a matching retained receipt with an obsolete generation or an unknown outcome all produce the same 409 wire body above. End observation of that delivery on a conflict and leave resending to explicit user review. |

### Runtime requirements

- The request-state read only exposes committed admissions and execution state. An initial receipt that has not committed returns 404. While a state write is pending, the read can return the previous committed state if the receipt and scope can still be confirmed. A failed write never makes its proposed state or reply ID visible through this read.
- For an attributable settlement, expose a reply ID only after the terminal state and association have committed, while the active history still contains the exact assistant row and matches the reply's publication evidence. Use the ID captured by that execution's finalizer. A successful strict flush of unrelated data does not prove that these values committed. After a successful ordinary history write, a retained receipt in the same scope remains readable if its admission and state still match the committed evidence. A superseded reply proof yields a null reply ID for a readable receipt. The guarantee is per request. A crash can leave requests on the same turn with different states, and a readable receipt whose target is now missing returns a null reply ID.
- Only the primary request is eligible to link to the finalizer's saved assistant row. Withhold links from handled steers, including queue-to-steer promotion, and other requests merged into the turn. Leave late acknowledgements and fallbacks after an attempted provider steer unlinked. An ordinary queued request that runs separately remains eligible.
- Before adding any link data, verify that the originating conversation bundle, delivery generation, and admission still match. If a conversation was deleted or reset, that work cannot attribute a reply to a replacement bundle, generation, or reused request UUID. The same bundle and admission checks fence terminal execution writes.

### Client observation

Only a current state read for the saved delivery that returns `completed` and a non-null `replyMessageId` allows “Reply ready.” Stop expecting a link as soon as the client knows the execution cannot publish one, including for a handled steer or a fallback queued after a provider steer attempt. Use “Conversation updated” for an observed update without a qualifying link, even while execution-state observation continues. Send receipts, history rows, and stream or live data alone never trigger “Reply ready.” The runtime sends no direct device push notification or client request-settlement event (when connected to a Fibe installation, the runtime reports private metadata-only turn transitions to the installation's `PUT /api/agents/{id}/mobile-push` endpoint, and the installation signs and dispatches opt-in mobile push alerts separately). Use the saved conversation, request ID, and generation on each read and bypass cached responses.

Re-read an unresolved delivery after `stream_end`, on reconnect, on relaunch when a persisted delivery may have been submitted, and when a widget or intent refreshes it. Coalesce overlapping triggers for the same delivery. Allow one read in flight per delivery, with at most three reads per refresh. For `pending`, `running`, or a transient network, 429, or 5xx result, retry after at least one second and then at least three seconds. Honor a longer `Retry-After` when present. Stop when the refresh budget or execution window ends. A later trigger can recheck an otherwise unresolved delivery.

End observation on `completed`, `failed`, or `outcome_unknown`, including a terminal result with a null reply ID. Also end it on a known conversation deletion or generation change, or a send conflict. A 404 ends observation if the client has a successful send acknowledgement for that delivery. The runtime acknowledges an identified send only after the admission flush. For a persisted delivery whose send outcome is unknown, 404 leaves admission unconfirmed. Resolve it with the existing send retry using the same request ID, exact saved payload, and original generation. Make at most one such send retry per refresh. Save a successful acknowledgement and resume observation from that receipt with the remaining read budget. If the retry outcome remains unknown, leave the delivery unresolved for a later trigger. Never rebind to a different generation or send a replacement request based on observation. An auth or input error ends the current refresh. An early `pending` or `running` read can need a bounded retry. `stream_end` for a saved reply follows history persistence and receipt settlement.

### Compatibility and examples

Check `GET /api/runtime-config` first. Only `requestReplyLink: true` advertises this contract. A missing field or `false` means there is no advertised link. For those runtimes, the reply observation surfaces show only “Conversation updated” when they observe a conversation update. Never infer a reply from ordering, timestamps, queue position, stream completion, or the absence of a link on another message. On a supporting runtime, a missing message `requestId` means that row has no primary attribution. A null state-read `replyMessageId` or 404 supplies no reply for that delivery.

Only the two history routes (including scoped pages) and the message array in the data export gain optional `requestId` on attributed assistant rows. `/api/runtime-config` gains `requestReplyLink`. Existing fields and responses, including send and retry receipts, Stop and queue responses, history status codes, order and headers, stream events, and snapshots, otherwise remain unchanged. The request-state read is a new response.

Examples use conversation `inbox` and store generation `aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa`. For example, read `GET https://fibe.example.com/api/conversations/inbox/requests/11111111-1111-4111-8111-111111111111?storeGeneration=aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa` for the first request.

Started request, state read while running and after completion with matching reply proof, followed by the newest history page (`?limit=1`, `X-Has-More: true`).

```json
{"requestId":"11111111-1111-4111-8111-111111111111","executionState":"running","replyMessageId":null}
```

```json
{"requestId":"11111111-1111-4111-8111-111111111111","executionState":"completed","replyMessageId":"a1111111-1111-4111-8111-111111111111"}
```

```json
[{"id":"a1111111-1111-4111-8111-111111111111","role":"assistant","body":"Here is the result.","created_at":"2026-12-11T12:00:00.000Z","model":"openai-codex","requestId":"11111111-1111-4111-8111-111111111111"}]
```

Queued request before it starts and after its own turn completes with matching reply proof. A steer fallback awaiting its own execution is pending with a null reply ID.

```json
{"requestId":"22222222-2222-4222-8222-222222222222","executionState":"pending","replyMessageId":null}
```

```json
{"requestId":"22222222-2222-4222-8222-222222222222","executionState":"completed","replyMessageId":"a2222222-2222-4222-8222-222222222222"}
```

Example scoped send receipt for a durably queued steer fallback (201), followed by a state read after the queue entry finishes. The runtime cannot attribute a reply to this request.

```json
{"accepted":true,"resolution":"queued","fallbackReason":"steer_queued","messageId":"99999999-9999-4999-8999-999999999999","conversationId":"inbox","resolvedPolicy":"steer","executionState":"pending"}
```

```json
{"requestId":"99999999-9999-4999-8999-999999999999","executionState":"completed","replyMessageId":null}
```

When an identified steer has an inconclusive provider acknowledgement, its send returns the existing filtered 409. A request-state read for the same delivery can report the saved outcome without a link.

```json
{"statusCode":409,"message":"Unknown error","error":"ConflictException"}
```

```json
{"requestId":"dddddddd-dddd-4ddd-8ddd-dddddddddddd","executionState":"outcome_unknown","replyMessageId":null}
```

Handled steer after the absorbing turn completes. The saved assistant reply belongs to the first request above.

```json
{"requestId":"33333333-3333-4333-8333-333333333333","executionState":"completed","replyMessageId":null}
```

Successful queue removal (200), followed by the request-state read (404). An observer that has the send acknowledgement stops. An observer with an unknown send outcome can receive the same 404 during admission. For a known cancellation, end observation. A same-ID retry in that generation returns the existing filtered conflict. Sibling requests keep their existing generation and continue to execute.

```json
{"accepted":true,"removed":true,"conversationId":"inbox","queueCount":0,"messageId":"44444444-4444-4444-8444-444444444444"}
```

```json
{"statusCode":404,"message":"Request not found","error":"NotFoundException"}
```

```json
{"statusCode":409,"message":"Unknown error","error":"ConflictException"}
```

Stop acknowledgement (202), followed by the state read (200) after interruption saved a partial message whose reply proof still holds. A readable failed settlement has `replyMessageId: null` if the partial or its proof is missing.

```json
{"accepted":true,"action":"interrupt","interrupted":true,"conversationId":"inbox"}
```

```json
{"requestId":"55555555-5555-4555-8555-555555555555","executionState":"failed","replyMessageId":"a5555555-5555-4555-8555-555555555555"}
```

Failed run without a saved reply (200).

```json
{"requestId":"66666666-6666-4666-8666-666666666666","executionState":"failed","replyMessageId":null}
```

State of a confirmed receipt after restart interrupted a run (200), followed by the existing same-ID send retry error (409). A supplied generation mismatch and a retained fingerprint conflict return the same 409 body.

```json
{"requestId":"77777777-7777-4777-8777-777777777777","executionState":"outcome_unknown","replyMessageId":null}
```

```json
{"statusCode":409,"message":"Unknown error","error":"ConflictException"}
```

Identical retry after completion returns the original scoped send resolution (201) with the current state. While the active reply proof holds, the state read can still return the first request's completed result above.

```json
{"accepted":true,"resolution":"started","messageId":"11111111-1111-4111-8111-111111111111","conversationId":"inbox","executionState":"completed"}
```

Example input and auth errors from the request-state read.

```json
{"statusCode":400,"message":"storeGeneration must be a UUID","error":"BadRequestException"}
```

```json
{"statusCode":401,"message":"Unauthorized","error":"UnauthorizedException"}
```

An unchanged `stream_end` event followed by an unchanged live snapshot of retained stream text. Neither response supplies the persisted reply identity.

```json
{"type":"stream_end","conversationId":"inbox","model":"openai-codex","streamId":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","revision":4,"structuredOutput":false}
```

```json
{"conversationId":"inbox","streamId":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","revision":4,"isProcessing":false,"streamText":"Here is the result.","structuredOutput":false,"currentActivityId":null,"queuedTurns":0,"queue":[],"startedAt":"2026-12-11T11:59:58.000Z","finishedAt":"2026-12-11T12:00:00.000Z","pendingPrompts":[]}
```

`runtime-config` from a supporting runtime and from an older runtime, both with Codex in exec transport. The older runtime's newest history page is also shown.

```json
{"userAvatarUrl":null,"userAvatarBase64":null,"assistantAvatarUrl":null,"assistantAvatarBase64":null,"agentProvider":"openai-codex","agentProviderLabel":"Codex","simplicate":false,"lockChatModel":false,"structuredOutput":false,"requestReplyLink":true}
```

```json
{"userAvatarUrl":null,"userAvatarBase64":null,"assistantAvatarUrl":null,"assistantAvatarBase64":null,"agentProvider":"openai-codex","agentProviderLabel":"Codex","simplicate":false,"lockChatModel":false,"structuredOutput":false}
```

```json
[{"id":"a8888888-8888-4888-8888-888888888888","role":"assistant","body":"Here is the result.","created_at":"2026-12-11T12:00:00.000Z","model":"openai-codex"}]
```

## Queue controls

Live and streamed queue entries can include `canSteer: true` for eligible
immediate steering attempts. A successful explicit removal can include
`removedMessageId` on `queue_updated`. Both fields are optional. Clients
should keep history rows when a queued entry simply begins execution.

## File checkpoints

An Agent advertising `fileCheckpoints: true` in runtime config accepts
[checkpoint operations](../docs/API.md#file-checkpoints) on linked
Repositories. Hide this control when the flag is missing. Bind the preview
to the conversation and Repository that opened it. Restore only explicitly
selected eligible paths, with the reviewed revision and confirmation.
A conflict invalidates the preview. Never retry a restore automatically.

## Recoverable prompts

The optional runtime flags `questionForms` and `sessionActions` default to
false when absent. Existing clients can keep answering `kind: "question"`
using its plain `question` text. A multi-question prompt also accepts single
text answers in sequence. Clients rendering the optional `questions` array
can send `answers: string[][]` in display order or `skipped: true` through the
same REST or WebSocket action. See [question forms](../docs/API.md#question-forms).

For [session controls](../docs/API.md#native-session-controls), read
`GET /api/conversations/:id/session-actions` before offering fork or compact.
Only the requesting client should switch to the new conversation after a
successful fork. Compaction leaves message history intact.

Question cards can include an optional `suggestions` array of strings on
both the socket and the live snapshot. These are editable reply suggestions.
Free text is always valid, so clients can ignore this field.

Clients may remove a card on `prompt_closed` by `promptId` after an answer on
any client or expiry. It uses the original scope. The optional
`conversations_updated` event invalidates the conversation list, which can
include `waitingForInput: true` on rows with scoped prompts. Older clients
can keep reading the existing live snapshot and handling stale replies.

`GET /api/conversations/:id/live` retains all existing live fields and adds `pendingPrompts: [{ promptId, questionId, kind: "question", question, placeholder } | { promptId, questionId, kind: "confirmation", message, confirmLabel, cancelLabel }]` (conversationId may also be included). Prompts with no conversationId are included in every conversation snapshot and can be answered from any conversation; only prompts with an explicit conversationId enforce that scope. Prompts survive socket reconnect, until answered, timeout, or runtime shutdown; they are not durable across runtime restart.

Prompt events `ask_user_prompt` / `confirm_action_prompt` include identical `promptId` and legacy `questionId`. Answer with WebSocket `answer_user_question` `{ promptId, answer }` or `confirm_action_response` `{ promptId, confirmed }`; legacy `questionId` is accepted as the same identity. REST: `POST /api/conversations/:id/prompts/:promptId/answer` with `{ answer: string }` or `{ confirmed: boolean }` returns 200 `{ accepted: true }`. For an existing conversation, unknown, expired, wrong-conversation, wrong-kind, or already answered prompt IDs return 409 `{ "error": "stale_prompt" }`. A missing conversation returns 404 `{ "statusCode": 404, "message": "Conversation not found", "error": "NotFoundException" }`. WebSocket replies use `error` events with `error: "stale_prompt", statusCode: 409`. Web refreshes live state on stale errors.

## Sequencing and reconnect

On WebSocket open and after a stale prompt response, web chat requests the live prompt snapshot. A snapshot from the current socket replaces the pending prompt cards. Subsequent prompt events update those cards by prompt identity. For example, this excerpt from a snapshot clears the pending prompt cards.

```json
{"pendingPrompts":[]}
```

Live snapshots include `streamId: string` and `revision: number`. `stream_start`, `stream_chunk`, `stream_end`, and `queue_updated` events carry the same fields. Revisions increase per conversation per emitted event; snapshots read the last emitted revision. The stream identity is stable for a runtime's conversation sequencing epoch, changing after runtime restart or conversation deletion/recreation (revisions restart at zero). Subscribe and buffer, fetch history/live, then apply only events in that epoch newer than the snapshot. A changed stream identity requires a fresh snapshot. There is no replay cursor. At stream end, refresh history and deduplicate by persisted message ID.

Live snapshots and `stream_start`, `stream_chunk`, and `stream_end` events also include `structuredOutput: boolean`. It describes that stream, not the provider's capability: `true` for a turn requested with `responseFormat`, `false` for ordinary text turns. While a completed stream's text remains in the existing short-lived live snapshot, its flag is retained even after the active request settles. With no active or retained stream, the flag is `false`. Each following turn supplies its own value, so a conversation can mix structured and ordinary answers.

A client rendering structured responses should not display `streamText` or `stream_chunk.text` as prose when this flag is `true`; those strings contain the serialized final JSON. Use the existing `structured_output.output` event or fetch the persisted message's `structuredOutput` after `stream_end` and on reconnect. The event payload, JSON text, and message-history representation are unchanged. The `structured_output` event itself has no replay cursor or message identity; reconcile rendered messages using persisted history IDs. Older runtimes may omit the flag.

Live web chat consumes marked chunks through its existing text stream and appends the completed reply to the current message list. When loading saved history, it renders a display answer's Markdown `text` or shows another saved structured value as JSON code. For example, this history row is rendered from `structuredOutput` using its saved message ID.

```json
[{"id":"a9999999-9999-4999-8999-999999999999","role":"assistant","body":"{\"count\":3}","created_at":"2026-12-11T12:05:00.000Z","model":"openai-codex","structuredOutput":{"count":3}}]
```

## Models, effort and model lock

`GET /api/runtime-config` is public and preserves its existing response fields, adding `lockChatModel: boolean`. It is `truthy(process.env.LOCK_CHAT_MODEL)`: trimmed, case-insensitive `1`, `true` or `yes` is true; absent/other values are false. A locked client disables model selection. Existing clients may ignore the field; clients talking to older runtimes decode it as optional.

Web chat uses the advertised Boolean when available and falls back to its build-time setting when the field is absent. This runtime-config excerpt locks the web picker even in a build whose default leaves it unlocked.

```json
{"lockChatModel":true}
```

The same response exposes `structuredOutput: boolean`, derived from the selected strategy's actual `supportsStructuredOutput()` predicate, including its configured transport. Reading this capability does not invoke a model. Clients should request structured responses only when it is `true`; a missing field from an older runtime does not advertise support. This capability does not guarantee that every model accepts every schema. A structured request failure does not automatically start an ordinary replacement turn.

`requestReplyLink: boolean` is a top-level sibling of `structuredOutput` and `lockChatModel`. It is `true` when the runtime implements the saved-message field and the request-state read defined above. The capability is independent of provider, model, and steer support. Supporting runtimes always emit a Boolean. Older runtimes can omit it.

Model choices remain the existing string array from authenticated `GET /api/model-options`. Existing WebSocket `get_model` / `set_model` `{ model: string }` and `model_updated` are unchanged.

Effort uses the same `EFFORT_OPTIONS` list as web chat (`auto`, `low`, `medium`, `high`, `xhigh`, `max`). The default `auto` leaves effort to the provider. Use the existing WebSocket `get_effort` / `set_effort` `{ effort: string }` and `effort_updated` messages. There is no separate effort-capability endpoint.

Sequencing fields are additive. Existing live fields (`isProcessing`, `currentActivityId`, `finishedAt`) retain their existing meaning and finalization timing, including the short persistence-settlement interval after stream_end. Existing download URLs and Content-Disposition headers are unchanged; clients select display/export names from attachment metadata.
