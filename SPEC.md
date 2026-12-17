# skid

skid runs one hub and a worker on each provider host. the hub owns sqlite and implements both connectrpc services directly. the mcp tools call those same handlers. only workers parse profiles, run provider clis and use provider credentials. each worker owns its provider processes, staged files, git worktrees, and process-group journal.

## state and ownership

the hub checks the schema and `user_version` before enabling wal. it rejects incompatible databases and versions above 2 without writing. fresh databases start at v2. one immediate transaction upgrades v0 or v1. v0 first backfills session metrics. v2 drops queued reports, rebuilds the event log with its original sequences, creates the active scope index, recomputes child attention and checks foreign keys before commit. stored event json stays byte-for-byte intact. history ignores retired fields and enum names. snapshot decoding stays strict.

a session row identifies one durable conversation. each process that serves it is an incarnation. every finish, including a failed start or a missing worker run, appends `session_exited` and records `ended` or `failed` in one transaction. the largest exit `seq` for that session identifies its next incarnation, with zero at birth. the live-writer index reserves the host, provider, profile key and native id through closing, including for older rows that share a native thread.

only `StartSessionRequest.parent_id` establishes lineage. `skid start` uses `--parent` or defaults to `SKID_SESSION_ID`. tree depth and width are unlimited. a subtree enters closing in one transaction. births and wakes reject any closing ancestor. only births require an open immediate parent. a child exit leaves its parent untouched.

events have a global sequence for history and a per-session worker sequence for deduplication. unscoped interaction opens and errors advance attention in every session. unscoped assistant messages advance it only in roots. every root exit and only failed child exits advance it. new exits record `ok` exactly when the session ends successfully, including intentional stops. the reason is preserved. a session is unread while its read cursor trails that sequence.

the snapshot view supplies unread, incarnation, the active turn id and start time, and the latest context usage and capacity. a matching turn completion or session exit clears the turn. exit preserves context until wake resets it. migration takes the last usage reading after the latest exit for live rows and after the penultimate exit for terminal rows. manual renames leave the worker’s automatic title intact.

a running scope points to its latest opening event by session and scope id. snapshots read the label and model through that pointer. terminal scope events remove it. session exit clears all remaining scopes. scope lifecycle changes publish a session upsert. scoped messages and tool calls only enter history.

pending interactions hold the provider’s unanswered requests. sqlite derives an active session’s public phase from its current turn and blocking interactions.

## commands and recovery

start creates a conversation. the hub accepts an absolute `cwd` or expands `~` and `~/` against the worker’s registered `home_dir`, preserving `..` for storage, dispatch and fallback titles. send delivers input to a live process or wakes a dormant conversation with text or attachments. starting and closing sessions reject sends. wake requires a bound native id and the original online host with an available profile for the same provider. it reuses the worktree or working directory. an empty model inherits the saved model. absent effort inherits on the same model, while present empty effort clears it. changing models clears effort unless the request supplies a new one. a successful receipt stores overrides only when the resolved model or effort changes.

creation and wake enqueue the start command and register its waiter together after commit, before releasing the writer lock. the hub then waits outside the transaction. each start carries the initial input, incarnation and maximum durable worker sequence. numbering continues across wakes. the hub checks the incarnation on durable events, partials, command settlement, failure cleanup and stop acknowledgements. interaction ids pair the incarnation with an increasing counter. clients key them by session and interaction id. drivers retain the original typed provider id for replies and withdrawals.

a worker advertises its boot id, profiles and live session/incarnation pairs on an outbound command stream. the hub fails missing or mismatched runs and interrupted starts. it stops unclaimed runs at their advertised incarnation. a matching active run regains ownership with its turn and start time intact. reconnect alone emits no session upsert. a stop covers its target and older runs. zero covers only the birth run. starts and stops share one ordered stream. the worker retries stop acknowledgements on transient errors. a fence reply cancels only the reporting run.

the worker cancels unpublished starts omitted from inventory. a birth waits only for a prior writer of the same session. a wake waits for every cancelled writer on its profile, including superseded incarnations. the writer is done when the provider closes and the worker removes its per-incarnation journal and attachments. a host lock excludes a second worker, and a fresh worker reaps journaled process groups before connecting.

after releasing the writer, the worker removes any worktree attempted by an unpublished start. published worktrees survive exit for reuse. a published run stays in reconnect inventory through delivery of its final events unless a newer incarnation replaces it. a stop cancels all covered runs and reports their combined cleanup errors only after all have finished cleanup and event delivery. neither git cleanup nor event retries delay the next writer.

send returns the incarnation chosen before dispatch, even if another run starts before the receipt arrives. a successful receipt records the user message and attachment filenames and sizes while that run is open. a failed start closes the run. a send or answer whose receipt is lost can have taken effect. retrying is a new operation. an answer removes its pending row on success or when the worker confirms on retry that the interaction is already gone. cancellation and expiry also remove it.

the workers drive codex app-server, claude stream-json, and agy acp. each driver owns its vendor protocol over shared process and stdio plumbing. tool calls and permissions carry compact normalized names and summaries. permissions carry the tool call id when supplied. claude tracks the latest root model call’s input and cache tokens and learns its context window from the result. agy discards queued prompts on cancellation or prompt failure. private attachment files live for one run. a request accepts up to eight files totaling twelve mib. patch output is capped at 512 kib. the macos manifest requests `files_only` until a file is selected. this returns porcelain status and its truncation flag without resolving a base tree or generating a patch.

## clients, model discovery and quota

after the first registration acknowledgement, the worker probes each profile independently without sending prompts. each change advances the revision for this worker boot. one publisher sends the latest complete snapshot. reconnects carry the cached snapshot and leave probes running. the hub keeps the latest revision through disconnects. workers probe hourly when healthy, after 5m for a missing directory or `UNAUTHENTICATED` (both set `unavailable_reason` and clear models), after 30s for transient failures (preserving models and sign-out), and immediately on `ReadQuota` sign-out.

the local hub socket is mode 0600. remote client and worker requests require a tailscale whois login on the configured allowlist. a browser origin or fetch-site header receives http 403.

the hub processes consecutive partial and durable runs in input order. partials bypass sqlite. each durable run commits once. each event reads current state within its own savepoint. a fenced event rolls back its writes, queued publications and dirty marks. only changed sessions or pending interactions require an upsert. tool calls, user messages and thoughts appear in history without an upsert.

`GetSnapshot` reads the watermark and sessions in one read-only transaction. subscribers can replay durable history through a watermark or request a snapshot as their first frame. the ended limit applies before adding all ancestors. snapshots and upserts order sessions by depth, then id. a wake republishes its ancestry once. births publish only the new session. the hub captures the snapshot and registers the subscriber under the same writer lock. subsequent frames carry live updates. the swift store pages selected history separately, so backfill and reconnect catchup never raise notices. a subscriber that falls behind receives a resync request.

a profile reports the lowest available remaining percentage and its refill time. an absent percentage means unavailable, zero means exhausted, and a zero timestamp means no known refill. windows without balances are ignored.

the hub schedules quota reads over the worker command stream. it sweeps eligible online profiles every five minutes. an online catalog wakes profiles without a ready reading. a completed turn wakes only its profile. wakes coalesce during a ten-second cooldown. claude workers call `initialize` and then `get_usage` with `skip_behaviors: true` over stream-json without sending a prompt.

for each key the first eligible host by id determines the provider. the hub tries matching workers with models first, then those without, in host id order. the first ready receipt wins. only unanimous definitive failures (signed out or unavailable) clear a ready reading during polling. snapshots and subscriptions share the hub’s in-memory readings. on catalog changes the swift store and hub retain a reading only while some online or offline host advertises its key and provider with `unavailable_reason == ""`.

the cli provides hub, worker, mcp, ls, start, send, events, answer, rename, cancel, close, diff, and quota. mcp exposes nine tools through the same hub operations. the protobuf file defines the wire contract. restart the hub, workers and clients together. the wire omits last-seen times, title provenance flags, tool detail json and token totals. `MarkRead` returns an empty acknowledgement. cursor updates and snapshots carry the read position. the sqlite schema defines the storage format.

## macos

the macos executable uses appkit throughout. one application controller retains one reopenable window and owns selection commands, drafts, navigation, menus, notifications and in-flight requests. the store owns the wire mirror, selected history, incremental feed and visit unread anchor. after each mutation it synchronously updates the controller. only live partials wait for a 30 hz paint. the transcript caches styled blocks and table cells for the visit, appearance and session links. the session list projects changes to its inputs, retaining a selected live row for that visit.

option b makes reaching the bottom the read gesture. a visit with a prior unread boundary waits for complete, visible history before placing the divider. if only a dock request was unread, the store clears the anchor and placement goes to the tail. returning to a hidden transcript can establish a new boundary. reading leaves the divider in place for that visit.

the flipped document is at the bottom within 24 points of the tail. only a visible transcript already there follows growth, and find suspends following. layout and scrolling remeasure the distance even while following is suspended. one mark-read task is keyed by visit, server read cursor and eligibility. it samples the latest sequence at dispatch, retries transient failures only while eligible and re-evaluates on cursor updates. eligibility requires a connected, complete, visible, unread visit at the bottom with placement finished and events past the cursor.

one cancellable diff request follows the selection and working directory. refreshes during a file load request that patch again. a displayed patch stays fixed until explicit refresh or exit. attachment reads complete in enqueue order off the main thread. a refused send can be retried unchanged. an unknown outcome requires editing the message or its attachments before resending.

## verification

`scripts/check` builds the binary, runs the race detector, checks formatting and lint, regenerates protobuf bindings, exercises sqlite constraints, and reports nonblank go and swift line counts for production and tests. `scripts/check-models` checks dispatch and reconnect invariants and their mutants. both darwin/arm64 and linux/amd64 build with cgo disabled.
