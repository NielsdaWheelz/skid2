# skid2 master spec

baseline: clean-sheet v2, verified live against `agy 1.5.29`, `codex 0.177.3`, and `claude 2.1.341` on 2026-12-11, hardened by both neon and `gpt-6.2-astra` (`xhigh`) deletion-first reviews. built to shrink into `README.md` + code comments once phase 1 ships.

## 1. core invariants

1. **one-run-per-session (zero `epoch`, zero `runs` table):** every `session_id` (uuidv7) is ONE immutable process incarnation. resuming a past vendor thread spawns a new `session_id` with `resume_native_id`. terminal phases (`ended`, `failed`) are strictly monotonic — once a session enters `closing`, `ended`, or `failed`, no non-terminal event (including late `interaction_opened`) is admitted.
2. **single authority & atomic transaction boundary:** `skid hub` on `dev-server` owns all durable state in `hub.sqlite` (6 `STRICT` tables). close, spawn, send, and interaction claims validate caller + target state and commit inside ONE single-writer SQLite transaction, fencing entire subtrees atomically so no child can spawn under a closing parent.
3. **strict single-writer reservation:** at most one non-ended session per `(host_id, provider, canonical_home, native_id)` enforced by a sqlite partial unique index. known `resume_native_id` is reserved BEFORE launching; sessions stay `closing` until the worker confirms the old process is dead (no `force` release of live locks).
4. **zero friction, zero nanny guards:** bare-host yolo execution (`--dangerously-skip-permissions` / `danger-full-access` / `bypassPermissions`). worker strips ONLY the 7 provider api-key env vars (`OPENAI_API_KEY`, `CODEX_API_KEY`, `ANTHROPIC_API_KEY`, `ANTHROPIC_AUTH_TOKEN`, `ANTHROPIC_FOUNDRY_API_KEY`, `GEMINI_API_KEY`, `GOOGLE_API_KEY`) on child spawn; never wildcard `*_API_KEY`.
5. **at-most-once side effects & fail-fast offline:** `StartSession`, `SendMessage`, `AnswerInteraction`, and `OpenShell` carry client `idempotency_key`s with target + payload SHA-256 verification BEFORE offline checks. fresh calls targeting an offline host fail fast with `HOST_OFFLINE` BEFORE creating rows or claiming interactions. hub commits `dispatched` BEFORE wire send; lost receipts settle `ambiguous` (upgraded to `acked` ONLY on matching keyed `ReportCommandResult` — never uncorrelated turn-start proof or silent replay).
6. **agents are structured; shells are dumb pipes:** `codex`, `claude`, and `agy` NEVER run inside ptys. plain interactive shells (`$SHELL`) for the native swift apps run as ~150-line pure-go byte pipes (`creack/pty` + 64 KiB ring buffer) rendered natively by `SwiftTerm`/`GhosttyKit` — zero `tmux`, zero server-side vt parser, zero screen-scraping.

## 2. acyclic module dag & ownership (~3,800 loc target; 5,000 hard cap)

six deep cohesive packages; dependencies flow strictly downward; zero cycles; fixed deps captured in constructors; zero mutable package globals.

```text
gen/skid/v1        (buf-generated protobuf + connectrpc types & stubs; excluded from loc cap)
  ^
internal/store     (~400 loc)   hub.sqlite WAL, schema.sql (6 tables), single-writer tx + ordered fanout
internal/driver    (~1,250 loc) 7-method Provider interface + codex, claude, agy native go adapters
  ^
internal/hub       (~750 loc)   sessions/interactions/messages reducer, title & quota helpers, worker registry, shell rendezvous
internal/worker    (~600 loc)   host daemon: dials hub, runs drivers, env strip, attachments, worktree/diff, quota ticker, shell pty
  ^
internal/server    (~450 loc)   ConnectRPC handlers, /v1/shells/{id}/ws upgrades, Tailscale WhoIs + token auth, MCP server
  ^
cmd/skid           (~400 loc)   single binary: hub | worker | mcp | cli commands
```

projected total: **~3,850 go loc** (hard ci ceiling: `5,000` loc). ios apns push stays deferred to phase 3; macos phase 2 fires local `UNUserNotificationCenter` alerts straight from `SubscribeEvents`.

## 3. core services & provider contracts

### 3.1 `internal/driver` (one 7-method interface, three thin native adapters)

```go
type Provider interface {
    Start(ctx context.Context, cfg StartConfig) (RunHandle, error)
    Resume(ctx context.Context, cfg ResumeConfig) (RunHandle, error)
    SendTurn(ctx context.Context, h RunHandle, msg TurnInput) (turnID string, err error)
    Cancel(ctx context.Context, h RunHandle, turnID string) error
    Answer(ctx context.Context, h RunHandle, ans InteractionAnswer) error
    ReadQuota(ctx context.Context, profile Profile) (QuotaSnapshot, error)
    Close(ctx context.Context, h RunHandle) error
}
```

worker serializes `SendTurn`, `Cancel`, `Answer`, and `Close` per `RunHandle`. when a session is `working`, `SendTurn` uses the driver's own authoritative active `turn_id` to steer (`codex` `turn/steer` with `expectedTurnId`) or write/queue (`claude` stdin / `agy` queue). each handle runs independent protocol-reader and stderr-drain goroutines (preventing 64 KiB stderr deadlocks and preventing synchronous `session/prompt` calls from blocking incoming questions/cancels), truncates display `detail_json`/`raw_input_json` at 16 KiB while retaining full raw request inputs in memory until answered, and emits causal events with monotonic `worker_seq`.

empirical 2026 adapter rules (verified on live binaries 2026-12-11):
- **codex (`codex 0.177.3`, `codex app-server --listen stdio://`):**
  - enable `capabilities.experimentalApi: true` on `initialize`; pass `optOutNotificationMethods` against 16 MiB patch floods; keep rpc control frames off any lossy delta queue; handle `-32600` pre-first-turn resume cleanly.
  - `turn/steer` passes `expectedTurnId`; `turn/interrupt` passes `turnId`.
  - auto-accept ONLY exact empty `mcpServer/elicitation/request` tagged `_meta.codex_approval_kind == "mcp_tool_call"` (pinned by fixture test); forward `item/tool/requestUserInput` (honoring `isBlocking`) and populated forms/approvals as `Interaction`.
  - adopt `thread/name/updated` if emitted (zero active `thread/sample` LLM calls). quota via `account/rateLimits/read` (expose `manage_url`).
- **claude (`claude 2.1.341`, `claude --print --input-format stream-json --output-format stream-json --verbose --include-partial-messages --replay-user-messages --permission-mode bypassPermissions --allow-dangerously-skip-permissions --permission-prompt-tool stdio`):**
  - direct go ndjson over stdio (zero python sdk). keep stdin open past final `control_response` (eof exits cli early).
  - handle `control_request` (`can_use_tool`) + `control_cancel_request` under writer lock, retaining the full untruncated `can_use_tool` input in memory until answered so `AskUserQuestion` replies with intact `updatedInput: { ...full_input, answers: {...} }` (never rebuilding from 16 KiB display copy!). forward `ExitPlanMode` and stray permission options intact.
  - adopt stream title events if emitted (zero `.jsonl` file tailing). quota from `~/.claude.json` / `<CLAUDE_CONFIG_DIR>/.config.json` (`O_NONBLOCK`, matching `accountUuid`) + optional `get_usage(skip_behaviors: true)`.
- **antigravity (`agy 1.5.29`, `agy acp --stdio --dangerously-skip-permissions --include-default-customizations=false`):**
  - advertise `clientCapabilities.elicitation: {form: {}}` ONLY (no `url` flow) so `agy` emits native `elicitation/create` for `ask_question`. preserve all 4 option kinds (`allow_once`, `allow_always`, `reject_once`, `reject_always`) on stray `session/request_permission` and record `allow_always` as `accepted`.
  - keep protocol reader progressing concurrently while `session/prompt` RPC is outstanding so `elicitation/create` and `session/cancel` never deadlock.
  - stage early `session_info_update.title`, distinguish json `null` clear vs omitted preserve, ignore null/empty title during initial `session/resume` hydration, and scan stderr for sign-in url if unauthenticated.
  - corroborate false `stopReason: "end_turn"` errors via read-only inspection of `~/.gemini/antigravity-cli/conversations/<native_id>.db` (`mode=ro&_busy_timeout=2000`, `step_type == 17` fail; never naive `max(idx)`).
  - quota via `agy usage --json` (zero tokens, exact `gemini`/`3p` `5h`/`weekly` fractions + iso `reset_time`s).

### 3.2 hub <-> worker transport, command sequencing & dumb shell pty relay

workers dial out to `dev-server` over tailscale (zero inbound ports on laptops):
- **node-bound worker auth & startup reap:** before dialing `OpenCommandStream`, `skid worker` acquires an exclusive per-host lockfile and kills/reaps any stale prior worker process group (`-pgid`) so a fresh `worker_boot_id` begins with zero surviving processes from earlier boots. hub verifies `host_id` against the caller's Tailscale `WhoIs` node identity (not just user login, which is shared across laptops). every unary worker RPC (`ReportEvents`, `ReportQuota`, `ReportCommandResult`) carries `worker_boot_id` (fresh uuidv7 per worker process start); hub rejects `OpenCommandStream` if `incoming.worker_boot_id < current.worker_boot_id` and rejects zombie reports.
- **reconcile before new starts:** on `OpenCommandStream` connect, worker sends `live_sessions`, `live_shells`, and `recent_command_ids`. BEFORE dispatching new starts, hub sends `StopSessionCommand` for EVERY session in `live_sessions` whose hub phase is `closing`, `ended`, `failed`, or unknown, and marks any missing non-terminal session (`starting`/`idle`/`working`/`awaiting_interaction`/`closing`) as `ended` (if `closing`) or `failed` (`exit_kind = 'unknown'`, canceling pending interactions).
- **namespaced deterministic `command_id`s & start/stop ordering:** `start:<sid>`, `stop:<sid>`, `msg:<idem_key>`, `ans:<idem_key>`, `cancel:<sid>:<uuid>`, `diff:<uuid>`, `shell-open:<shid>`, `shell-attach:<aid>`, `shell-close:<shid>`. hub serializes per-host stream enqueue under the stream mutex (re-checking `phase != 'closing'` before sending `StartRunCommand`), AND worker keeps a tombstone set of stopped `session_id`s so a late `StartRunCommand` after `StopSessionCommand` is rejected. `ReadDiffCommand` executes asynchronously off the command-stream loop with a 10 s timeout.
- **one prompt delivery path:** `StartRunCommand` ONLY starts/resumes the process and binds `native_id` (zero bundled prompt/attachments). if `StartSessionRequest` included an `initial_prompt`, hub dispatches it through the exact same keyed `SendInputCommand` path once `StartRunCommand` confirms `run_started`.
- **plain shells (`~150 loc` total, pure-go `creack/pty`):**
  - `OpenShell(shell_id, host_id, cwd, cols, rows)` uses a client-generated uuidv7 `shell_id` (idempotent; max 16 shells/host; clamp `cols` `[1..1000]`, `rows` `[1..500]`, default `80x24`), spawns the user's configured `$SHELL` as a login shell (`-l`, loading native rc/`PATH`/prompt with zero dotfile edits) with `SKID_SESSION_TOKEN` stripped, and keeps a 64 KiB raw byte ring buffer in memory (zero sqlite table). natural shell exit is reported immediately via `ReportEventsRequest.exited_shell_ids`; `CloseShell` signals `-pgid` and reaps `cmd.Wait()`.
  - **single active viewer & CSWSH-safe ws relay:** both `/v1/shells/{shell_id}/ws` and `/v1/worker/shells/{attach_id}/ws` reject any request with a non-empty `Origin` header (`r.Header.Get("Origin") != ""`). `hub` mints a 128-bit CSPRNG, single-use, 10 s-TTL `attach_id` bound to `(shell_id, host_id, worker_boot_id)` and sends `AttachShellCommand(shell_id, attach_id)` to the worker. newest client attach kicks any prior viewer; ONE PTY reader actor per shell snapshots+replays the 64 KiB ring buffer atomically before live bytes and uses a bounded outbound write queue/deadline so a slow mobile client drops its attach rather than deadlocking the kernel PTY buffer.

### 3.3 agent-to-agent & `jarvis`/`nexus` coordination (uniform sessions, mcp + cli)

- **uniform sessions & honest cooperative scope:** every session is uniform (no orchestrator/worker split) and receives a scoped `SKID_SESSION_TOKEN` (`sessions.caller_tok_sha`) for cooperative blast-radius containment and provenance (note: under bare-host same-uid execution this is cooperative containment, not an os sandbox). when a token is present, hub validates `sessions.phase NOT IN ('closing', 'ended', 'failed')`, derives `parent_id = caller_session_id` (refusing mismatched non-empty `parent_id`), restricts `CloseSession`/`CancelTurn`/`AnswerInteraction` to strict descendants only, allows `OpenShell` (opening a shell tab for the human while keeping raw `/v1/shells/{id}/ws` attach human-only), forbids `CloseShell`, caps tree depth (4) and active children (16), and strips the token from `$SHELL`, logs, and persisted commands.
- **mcp server & cli:** hub serves `/mcp` (streamable http via `github.com/modelcontextprotocol/go-sdk`) for `jarvis`, `nexus`, and any session; `skid` cli hits the same ConnectRPC handlers over loopback unix socket or tailscale. tools: `spawn_session`, `send_message`, `list_sessions`, `get_events`, `answer_interaction`, `cancel_turn`, `close_session`, `get_quota`, `get_diff`.
- **reactive child->parent delivery:** hub records authenticated `owner_actor` (`human|jarvis|nexus`) on `sessions` at spawn. when a child finishes or fails, hub persists a keyed `child_report` row in `messages` in the SAME transaction as terminal state:
  - if `parent_id IS NULL`: emitted as `MessageEvent(role=CHILD_REPORT)` on the child's `session_id` over `SubscribeEvents`.
  - if parent is `idle` or `working` on an online host: hub commits `dispatched` and sends `SendInputCommand`.
  - if parent is `starting`, has any **blocking** pending interaction (`is_blocking = 1`), or parent's host is offline: hub leaves `child_report` **`queued`** and drains it as soon as parent becomes ready / host reconnects.
  - if parent is `closing`/`ended`/`failed`: emit over `SubscribeEvents` only (never resurrect).

### 3.4 generic attachments, naming, quota, worktrees, diff, and streaming

- **generic attachments (split upload vs history):** `AttachmentUpload { filename, mime_type, data }` on input RPCs (max 8 files, max 12 MiB total; ConnectRPC/HTTP body limit 16 MiB); `AttachmentMeta { filename, mime_type, size_bytes, sha256 }` persisted in `messages.attachments_json` and history events (zero blobs in `hub.sqlite` WAL, zero `host_path` on wire, zero go image decoders). worker stages uploads into a mode-`0700` dir under `os.UserCacheDir()/skid/attach/<session_id>/` using exclusive worker-assigned names `<msg_ordinal>-<idx>-<safe_name>` (`filepath.Base` + `[A-Za-z0-9._-]` whitelist <= 64 bytes + `filepath.Rel` containment; original filename kept as display metadata), deletes `<attach_root>/<session_id>` on session close, and sweeps abandoned dirs on worker startup. images pass natively when supported by provider; all other files pass by staged path.
- **hub-derived phase & lossless subscribe:** hub derives `sessions.phase` purely from causal events (`TurnLifecycle`, `Interaction`, `InteractionResolved`, `SessionExited` — zero worker-asserted `StateChangedEvent`). register `SubscribeEvents` subscriber BEFORE capturing initial snapshot (and emit initial ephemeral `HostInfo`/`Shell`/`ProfileQuota` on stream open) so zero updates vanish across reconnect; ephemeral `partial = true` message deltas fan out in-memory with `seq = 0`; durable commits fan out in strict writer-lock order. `MarkRead` clamps `through_seq` to max durable seq and stores `MAX(read_seq, through_seq)`; `unread` checks `read_seq < last_attention_seq`.
- **naming (pure helper in `hub`):** `auto_title` (from pushed native title, else first prompt snippet / cwd basename) + `manual_title` (empty = automatic; last manual rename wins; zwj-safe utf-8 <= 120 runes rejecting `Cc`, `Bidi_Control`, `U+2028`/`U+2029`).
- **quota (pure helper in `hub`):** workers push `HostQuotaReport` on connect, periodic ticker, and post-turn (zero `RefreshQuotaCommand` round-trip); hub merges `quota_accounts.meters_json` per-meter by monotonic `balance_at_unix_ms` and `refill_at_unix_ms`, flags conflicts across online / <24h bindings, computes `DisplayPercent` and raw-float claude `2 * primary_7d` cap, and serves `GetQuota` straight from the projection.
- **worktrees & read-only diff (helper in `worker`):** `create_worktree = true` creates `<repo>/.skid-worktrees/<session_id>` (`git worktree list --porcelain` is host ground truth; zero `worktrees` table; manual cleanup outside `CloseSession`). `GetDiff` inspects `worktree_path` (else `cwd`), returns `is_git_repo = false` for non-git dirs, caps unified diff at 512 KiB.

## 4. the two formal state machines (tla+)

ONLY two small tlc models (<150 lines each) live under `models/`:
1. **`models/SessionDispatch.tla`:** write-ahead `queued -> dispatched -> acked | ambiguous` (keyed result upgrade only, never uncorrelated turn-start or silent replay); `interactions` separate `disposition` + `dispatch_state` claim & idempotent retry (`AtMostOnceAnswer`, `NoStrandedProviderOnCrash`, `AllowAlwaysRecordedAccepted`); `child_report` deferred while parent is `starting`, offline, or has a blocking interaction.
2. **`models/WorkerReconnect.tla`:** hub-worker stream drop/reconnect with `worker_boot_id` zombie fencing; reconcile-before-start + stopped-session tombstone preventing start/stop reorder zombies (`NoDualNativeWriter`, `NoZombieAfterStop`, `MonotonicTerminalPhase`); atomic hub subtree `closing` fence (`NoChildSpawnUnderClosingParent`, `SubtreeEventuallyStopped`).

## 5. lint, type gates & build roadmap

**ci gates (`scripts/check`):**
1. `buf lint` (using `buf.yaml` module root `proto`, `STANDARD`) + clean `git diff` on `gen/`.
2. `sqlite3 :memory: < internal/store/schema.sql` + automated negative-constraint tests proving illegal rows fail.
3. `golangci-lint run` (strict `errcheck`, `unused`, `gochecknoglobals`, `depguard` enforcing section 2 acyclic 6-package dag).
4. `go test -race ./...` (pure core unit tests + fake-provider hub/worker integration tests + codex empty-elicitation fixture).
5. `scripts/check-loc` failing if nonblank noncomment prod go loc in `cmd/` + `internal/` exceeds `5,000`.
6. opt-in `scripts/check-provider-drift` running `codex app-server generate-json-schema --experimental --out <dir>`, `claude --version`, `agy usage --json`.

**roadmap (strict sequential order; no next phase until current phase runs daily):**
- **phase 1 — go core (`skid` binary, <= 5,000 loc):** `buf` codegen -> `internal/store` -> `internal/driver/{codex,claude,agy}` -> `internal/hub` + `internal/worker` (incl. ~150L shell pty + worktree/diff) -> `internal/server` (connectrpc + `/v1/shells/{id}/ws` + `/mcp`) -> `cmd/skid` cli -> wire `jarvis` to `/mcp` -> deploy on `dev-server` + `macbook` alongside old skidbladnir until daily-proven.
- **phase 2 — native swift macos app (~3,500 loc):** `connect-swift` stubs + `SwiftTerm`/`GhosttyKit` for shell tabs; niðavellir gold-on-stone cockpit (`needs input` queue, nested session tree, structured event feed, generic file drag/drop attachments, inline question/approval cards, read-only diff tab, `tightest` quota strip + `u` band, unified 3-row command bar, local `UNUserNotificationCenter` alerts, real `NSEvent.isARepeat`).
- **phase 3 — iphone app (~1,000 incremental loc in the same swift project + hub apns):** pocket triage + shell tab over the exact same `SubscribeEvents` stream and `/v1/shells/{id}/ws`.
