# skid

skid runs one hub and a worker on each provider host. the hub owns sqlite and implements both connectrpc services directly. the mcp tools call those same handlers. only workers parse profiles, run provider clis and use provider credentials. each worker owns its provider processes, staged files, git worktrees, and process-group journal.

## state and ownership

the database has four strict tables. a session row identifies one durable conversation. each process that serves it is an incarnation. every finish, including a failed start or a missing worker run, appends `session_exited` and records `ended` or `failed` in one transaction. the largest exit `seq` for that session identifies its next incarnation, with zero at birth. existing databases using this schema need no new column or table. incompatible prototype schemas still fail on open. the live-writer index reserves the host, provider, profile key and native id through closing, including for older rows that share a native thread.

a subtree enters closing in one transaction. a new child requires an open parent. a dormant child can wake under a dormant parent, but never under a closing ancestor. both operations enforce a maximum depth of four edges and sixteen live descendants across the root’s tree.

events have a global sequence for history and a per-session worker sequence for deduplication. assistant messages, child reports, interaction opens, errors, and exits advance attention. a session is unread while its read cursor trails its latest attention event. pending interactions hold the provider’s unanswered requests. sqlite derives an active session’s public phase from its current turn and blocking interactions. pending reports hold child completion messages until the parent is idle or working, online, and free of blocking interactions.

## commands and recovery

start creates a conversation. the hub accepts an absolute `cwd` or expands `~` and `~/` against the worker’s registered `home_dir`, preserving `..` for storage, dispatch and fallback titles. send delivers input to a live process or wakes a dormant conversation with text or attachments. starting and closing sessions reject sends. wake requires a bound native id and the original online host with an available profile for the same provider. it reuses the worktree or working directory. sends inherit the saved model and effort unless overridden. changing the model clears the previous effort unless the request supplies a new one. a successful receipt commits overrides.

creation and wake enqueue the start command and register its waiter together after commit, before releasing the writer lock. the hub then waits outside the transaction. each start carries the initial input, incarnation and maximum durable worker sequence. numbering continues across wakes. the hub checks the incarnation on durable events, partials, command settlement, failure cleanup and stop acknowledgements. interaction ids are opaque to clients. drivers prefix the json-encoded provider id with the incarnation, including zero, and keep the original id for replies.

a worker advertises its boot id, profiles and live session/incarnation pairs on an outbound command stream. the hub fails missing or mismatched runs and interrupted starts, clears surviving turns, and stops unclaimed runs at their advertised incarnation before draining ready reports. a stop covers its target and older runs. zero covers only the birth run. starts and stops share one ordered stream. the worker retries stop acknowledgements on transient errors. a fence reply cancels only the reporting run.

the worker cancels unpublished starts omitted from inventory. before opening a provider it waits for every earlier cancelled run to finish, even if an intervening start was itself cancelled. attachment directories and process-group journals are per incarnation. teardown removes the journal before signalling completion. a host lock excludes a second worker, and a fresh worker reaps journaled process groups before connecting.

a successful receipt records the user message and attachment metadata while that run is open. a failed start closes the run. a send or answer whose receipt is lost can have taken effect. retrying is a new operation. an answer removes its pending row on success or when the worker confirms on retry that the interaction is already gone. cancellation and expiry also remove it. deferred child reports are taken once in a transaction and sent after commit.

the workers drive codex app-server, claude stream-json, and agy acp. provider-specific controls, question formats, and quota meters are normalized at the driver boundary. private attachment files live for one run. a request accepts up to eight files totaling twelve mib. diff output is capped at 512 kib.

## clients, model discovery and quota

after the first registration acknowledgement, the worker probes each profile independently without sending prompts. each change advances the revision for this worker boot. one publisher sends the latest complete snapshot. reconnects carry the cached snapshot and leave probes running. the hub keeps the latest revision through disconnects. workers probe hourly when healthy, after 5m for a missing directory or `UNAUTHENTICATED` (both set `unavailable_reason` and clear models), after 30s for transient failures (preserving models and sign-out), and immediately on `ReadQuota` sign-out.

the local hub socket is mode 0600. remote client and worker requests require a tailscale whois login on the configured allowlist. a browser origin or fetch-site header receives http 403. clients may supply a session id to default the parent of a new session. worker routes reject that header.

subscribers can replay durable history through a watermark or request a snapshot as their first frame. the hub captures the snapshot and registers the subscriber under the same writer lock. subsequent frames carry live updates. the swift store pages selected history separately, so backfill and reconnect catchup never raise notices. partial output travels in memory. a subscriber that falls behind receives a resync request.

the hub schedules quota reads over the worker command stream. it sweeps eligible online profiles every five minutes. an online catalog wakes profiles without a ready reading. a completed turn wakes only its profile. wakes coalesce during a ten-second cooldown. claude workers call `initialize` and then `get_usage` with `skip_behaviors: true` over stream-json without sending a prompt.

for each key the first eligible host by id determines the provider. the hub tries matching workers with models first, then those without, in host id order. the first ready receipt wins. only unanimous definitive failures (signed out or unavailable) clear a ready reading during polling. snapshots and subscriptions share the hub’s in-memory readings. on catalog changes the swift store and hub retain a reading only while some online or offline host advertises its key and provider with `unavailable_reason == ""`.

the cli provides hub, worker, mcp, ls, start, send, events, answer, rename, cancel, close, diff, and quota. mcp exposes nine tools through the same hub operations. the protobuf file defines the wire contract. the sqlite schema defines the storage format.

## verification

`scripts/check` builds the binary, runs the race detector, checks formatting and lint, regenerates protobuf bindings, exercises sqlite constraints, and reports nonblank go and swift line counts for production and tests. `scripts/check-models` checks dispatch and reconnect invariants and their mutants. both darwin/arm64 and linux/amd64 build with cgo disabled.
