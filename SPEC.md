# skid

skid runs one hub and a worker on each provider host. the hub owns sqlite and implements both connectrpc services directly. the mcp tools call those same handlers. the worker owns its provider processes, staged files, git worktrees, and process-group journal. the hub reads quotas through a function supplied by the cli. it has no dependency on provider drivers.

## state and ownership

the database has four strict tables. this revision requires a fresh database or one already using this schema. opening an earlier four-table or six-table schema fails before the hub changes its tables. a session row represents one process incarnation. resuming a native thread creates a new session. the live-writer index reserves the combination of host, provider, profile key, and native id through the closing phase. a subtree enters closing in one transaction. a child can start only under an open parent, to a maximum depth of four edges and sixteen live descendants across the root’s tree.

events have a global sequence for history and a per-session worker sequence for deduplication. assistant messages, child reports, interaction opens, errors, and exits advance attention. a session is unread while its read cursor trails its latest attention event. pending interactions hold the provider’s unanswered requests. sqlite derives an active session’s public phase from its current turn and blocking interactions. pending reports hold child completion messages until the parent is idle or working, online, and free of blocking interactions.

## commands and recovery

a worker opens an outbound command stream with its host id, boot id, profiles, and live session ids. the hub keeps the latest boot id in memory. at reconnect it clears the recorded turns of surviving sessions, fails missing sessions and interrupted starts, sends stops for orphaned or closing processes first, then publishes surviving sessions and drains ready reports. the worker cancels unfinished starts omitted from its reconnect inventory and waits for earlier stops to finish before opening a new run. a host lock excludes a second worker. on startup the worker sweeps journaled process groups before connecting.

start carries the initial prompt and attachment bytes in the same command as provider startup. send accepts optional model and effort changes. each command waits for a worker result. a successful receipt records the user message and attachment metadata while the session is open. a failed start closes the run. a send or answer whose receipt is lost can have taken effect. retrying is a new operation. an answer removes its pending row on success or when the worker confirms on retry that the interaction is already gone. cancellation and expiry also remove it. deferred child reports are taken once in a transaction and sent after commit.

the workers drive codex app-server, claude stream-json, and agy acp. provider-specific controls, question formats, and quota meters are normalized at the driver boundary. private attachment files live for the session. a request accepts up to eight files totaling twelve mib. diff output is capped at 512 kib.

## clients and quota

the local hub socket is mode 0600. remote client and worker requests require a tailscale whois login on the configured allowlist. a browser origin or fetch-site header receives http 403. clients may supply a session id to default the parent of a new session. worker routes reject that header.

subscribers can replay durable history through a watermark or request a snapshot as their first frame. the hub captures the snapshot and registers the subscriber under the same writer lock. subsequent frames carry live updates. the swift store pages selected history separately, so backfill and reconnect catchup never raise notices. partial output travels in memory. a subscriber that falls behind receives a resync request. quotas live in hub memory. the hub reads profiles at startup, every five minutes, and after turn completion. snapshots and subscriptions expose the same readings.

the cli provides hub, worker, mcp, ls, start, send, events, answer, rename, cancel, close, diff, and quota. mcp exposes nine tools through the same hub operations. the protobuf file defines the wire contract. the sqlite schema defines the storage format.

## verification

`scripts/check` builds the binary, runs the race detector, checks formatting and lint, regenerates protobuf bindings, exercises sqlite constraints, and enforces a 3,600-line production go budget. `scripts/check-models` checks dispatch and reconnect invariants and their mutants. both darwin/arm64 and linux/amd64 build with cgo disabled.
