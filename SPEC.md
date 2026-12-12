# skid2 master spec

baseline: clean-sheet v2, verified live against `agy 1.5.29`, `codex 0.177.3`, and `claude 2.1.341` on 2026-12-11, tightened after deletion-first reviews and owner simplification cuts. built to shrink into `README.md` + code comments once phase 1 ships.

## 1. core invariants

1. **two lifetimes, never conflated:**
   - `session_id` (uuidv7): durable logical conversation & delegation node.
   - `run_id` (uuidv7): immutable host process incarnation; owns `pid`, `worker_boot_id`, and `exit_*`; expires on every exit, crash, or restart.
   every live-run effect binds to `(session_id, run_id)`. hub accepts worker mutations only for the session's current active `run_id`; once `sessions.phase IN ('closing', 'ended', 'failed')`, no non-terminal worker event can resurrect the session.
2. **single authority:** `skid hub` on `dev-server` owns all durable session, run, event, interaction, message, and quota state in one sqlite wal db (`hub.sqlite`, 7 `STRICT` tables). host workers are stateless executors except for local process/shell supervision and short retry buffering. host presence and plain shells live ephemerally in memory.
3. **single-writer lock:** at most one non-ended session per `(host_id, provider, canonical_home, native_id)` enforced by a sqlite partial unique index.
4. **zero friction, zero nanny guards:** bare-host yolo execution (`--dangerously-skip-permissions` / `danger-full-access` / `bypassPermissions`). worker strips stray `OPENAI_API_KEY`, `CODEX_API_KEY`, `ANTHROPIC_API_KEY`, `ANTHROPIC_AUTH_TOKEN`, `ANTHROPIC_FOUNDRY_API_KEY`, `GEMINI_API_KEY`, and `GOOGLE_API_KEY` from spawned child envs (5 lines); no settings crawlers or refusal ceremonies.
5. **at-most-once side effects & fail-fast offline:** `StartSession`, `SendMessage`, and `AnswerInteraction` carry client `idempotency_key`s persisted in `hub.sqlite`. calls targeting an offline host fail fast with `HOST_OFFLINE` BEFORE creating sessions or claiming interactions. hub commits `messages.state = 'dispatched'` BEFORE sending on the worker stream; lost receipts settle `ambiguous` (upgradable to `acked` only on matching `ReportCommandResult(ACKED)` or turn-start proof — never silent replay).
6. **agents are structured; shells are dumb pipes:** `codex`, `claude`, and `agy` NEVER run inside ptys. plain interactive shells (`$SHELL`) for the native swift apps run as ~150-line pure-go byte pipes (`creack/pty` + 64 KiB ring buffer) rendered natively by `SwiftTerm`/`GhosttyKit` — zero `tmux`, zero server-side vt parser, zero screen-scraping.

## 2. acyclic module dag & ownership (~4,250 loc target; 5,000 hard cap)

six deep cohesive packages; dependencies flow strictly downward; zero cycles; fixed deps captured in constructors; zero mutable package globals.

```text
gen/skid/v1        (buf-generated protobuf + connectrpc types & stubs; excluded from loc cap)
  ^
internal/store     (~450 loc)   hub.sqlite WAL, schema.sql (7 tables), single-writer tx + ordered fanout
internal/driver    (~1,400 loc) 7-method Provider interface + codex, claude, agy native go adapters
  ^
internal/hub       (~800 loc)   sessions/runs/interactions/messages, pure title & quota helpers, worker registry, shell ws relay
internal/worker    (~650 loc)   host daemon: dials hub, runs drivers, env strip, attachments, git worktree/diff, quota loop, shell pty
  ^
internal/server    (~500 loc)   ConnectRPC handlers, /v1/shells/{id}/ws relay, Tailscale WhoIs + session token auth, MCP server
  ^
cmd/skid           (~450 loc)   single binary: hub | worker | mcp | cli commands
```

projected total: **~4,250 go loc** (hard ci ceiling: `5,000` loc). ios apns push stays deferred to phase 3; macos phase 2 fires local `UNUserNotificationCenter` alerts straight from `SubscribeEvents`.

## 3. core services & provider contracts

### 3.1 `internal/driver` (one 7-method interface, three thin native adapters)

```go
type Provider interface {
    Start(ctx context.Context, cfg StartConfig) (RunHandle, error)
    Resume(ctx context.Context, cfg ResumeConfig) (RunHandle, error)
    SendTurn(ctx context.Context, h RunHandle, msg TurnInput) (turnID string, err error)
    Cancel(ctx context.Context, h RunHandle) error
    Answer(ctx context.Context, h RunHandle, ans InteractionAnswer) error
    ReadQuota(ctx context.Context, profile Profile) (QuotaSnapshot, error)
    Close(ctx context.Context, h RunHandle) error
}
```

no separate `Steer` method: when a run is `working`, `SendTurn` uses the driver's own active `turn_id` to steer (`codex` `turn/steer`) or write/queue (`claude` stdin / `agy` queue). each handle runs one actor goroutine that drains `stderr` into a bounded ring buffer (preventing 64 KiB pipe deadlocks), caps `detail_json`/`raw_input_json` at 16 KiB, and emits normalized events with monotonic `worker_seq`.

empirical 2026 adapter rules (verified on live binaries 2026-12-11):
- **codex (`codex 0.177.3`, `codex app-server --listen stdio://`):**
  - enable `capabilities.experimentalApi: true` on `initialize`; pass `optOutNotificationMethods` against 16 MiB patch floods; keep rpc control frames off any lossy delta queue; handle `-32600` pre-first-turn resume cleanly.
  - auto-accept ONLY exact empty `mcpServer/elicitation/request` tagged `_meta.codex_approval_kind == "mcp_tool_call"` (prevents `jarvis-memory/memory_view` deadlock); forward `item/tool/requestUserInput` (honoring `isBlocking`) and populated forms/approvals as `Interaction`.
  - auto-title via `thread/sample` while idle (`effort: "low"`, `model: null`, `disableMcp: true`, `"Do not call any tools."`) or adopt `thread/name/updated`. quota via `account/rateLimits/read` (expose `manage_url`).
- **claude (`claude 2.1.341`, `claude --print --input-format stream-json --output-format stream-json --verbose --permission-mode bypassPermissions --allow-dangerously-skip-permissions --permission-prompts host`):**
  - direct go ndjson over stdio (zero python sdk). keep stdin open past final `control_response` (eof exits cli early).
  - handle `control_request` (`can_use_tool`) + `control_cancel_request` under writer lock. for `AskUserQuestion`, reply with `updatedInput: { ...input, answers: {...} }` (plain allow loops claude). forward `ExitPlanMode` and stray permission options intact.
  - auto-title from stream event if emitted else `.jsonl` tail (`(inode, offset)`, resolving realpath `/private/var` on macos). quota from `~/.claude.json` / `<CLAUDE_CONFIG_DIR>/.config.json` (`O_NONBLOCK`, matching `accountUuid`) + optional `get_usage(skip_behaviors: true)`.
- **antigravity (`agy 1.5.29`, `agy acp --stdio --dangerously-skip-permissions --include-default-customizations=false`):**
  - advertise `clientCapabilities.elicitation: {form: {}, url: {}}` on `initialize` so `agy` emits native `elicitation/create` for `ask_question`. preserve all 4 option kinds (`allow_once`, `allow_always`, `reject_once`, `reject_always`) on stray `session/request_permission` and record `allow_always` as `accepted`.
  - stage early `session_info_update.title`, distinguish json `null` clear vs omitted preserve, ignore null/empty title during initial `session/resume` hydration so hub's persisted `auto_title` survives resume, and scan stderr for sign-in url if unauthenticated.
  - corroborate false `stopReason: "end_turn"` errors via read-only inspection of `~/.gemini/antigravity-cli/conversations/<native_id>.db` (`mode=ro&_busy_timeout=2000`, `step_type == 17` fail; never naive `max(idx)`).
  - quota via `agy usage --json` (zero tokens, exact `gemini`/`3p` `5h`/`weekly` fractions + iso `reset_time`s). eliminates `agy-observer`, `agy-research`, and `provider-runtime-agy-assignment`.

### 3.2 hub <-> worker transport & dumb shell pty relay

workers dial out to `dev-server` over tailscale (zero inbound ports on laptops):
- `OpenCommandStream(host_id, worker_boot_id, worker_version, profiles, live_runs, live_shells, recent_command_ids)` — server-streaming rpc (`OpenCommandStreamResponse{WorkerCommand}`). `worker_boot_id` is a fresh uuidv7 per worker process start; every unary worker report carries `worker_boot_id` so zombie workers after sleep are rejected.
- deterministic `command_id`s (`idempotency_key`, `"start:" + run_id`, `"stop:" + run_id`) survive hub restarts without a separate `commands` table; worker deduplicates by `command_id` and echoes `recent_command_ids` on reconnect.
- on reconnect, hub reconciles `live_runs` level-triggered: any live run whose `runs.phase == 'closing'` receives `StopRunCommand`; any active run missing from `live_runs` transitions to `runs.phase = 'exited', exit_kind = 'unknown'` (canceling pending interactions) and `sessions.phase = 'ended'` (or `'failed'` mid-turn).
- **plain shells (`~150 loc` total, pure-go `creack/pty`):** `OpenShell(host_id, cwd, cols, rows)` spawns `$SHELL` on the target worker with a 64 KiB raw byte ring buffer (ephemeral in memory; no sqlite table). when a swift client connects `GET /v1/shells/{shell_id}/ws` to hub, hub sends `AttachShellCommand(shell_id, attach_id)` to the worker; worker dials outbound `GET /v1/worker/shells/{attach_id}/ws` to hub, replays its 64 KiB ring buffer, and pipes raw pty bytes (binary ws frames) + resize `{"cols":c,"rows":r}` (text ws frames) directly. trade-off (explicit): reopening a shell restores the 64 KiB scrollback buffer, not fullscreen `vim` state.

### 3.3 agent-to-agent & `jarvis`/`nexus` coordination (uniform sessions, mcp + cli)

- **every session is just a session (zero orchestrator/worker class split):** every live run receives a scoped `SKID_SESSION_TOKEN` (`runs.caller_tok_sha`) so any session can spawn children or message peers via `skid` cli (zero prompt tokens) or `/mcp`. `jarvis` and `nexus` connect directly to `/mcp` on hub (streamable http via `github.com/modelcontextprotocol/go-sdk`) and can spawn/message any session.
- **mcp tools:** `spawn_session`, `send_message`, `list_sessions`, `get_events`, `answer_interaction`, `cancel_turn`, `close_session`, `get_quota`, `get_diff`. when a request carries a `SKID_SESSION_TOKEN`, hub validates `runs.phase IN ('starting', 'active')` and `sessions.phase NOT IN ('closing', 'ended', 'failed')` and derives `parent_id` from the token.
- **reactive child->parent delivery:** `spawn_session` returns `session_id` immediately. when a child finishes or fails, hub writes a `child_report` row in `messages`:
  - if target is `jarvis`/`nexus`/`human` (`to_actor != 'session'`): emitted over `SubscribeEvents`.
  - if target session is `idle` or `working`: hub commits `dispatched` and sends `SendInputCommand`.
  - if target session is `awaiting_interaction`: hub leaves `child_report` **`queued`** until pending interactions hit 0 (never writing to a driver blocked on a prompt).
  - if target session is `closing`/`ended`/`failed`: emit over `SubscribeEvents` only.

### 3.4 generic attachments, naming, quota, worktrees, diff, and streaming

- **generic attachments (`Attachment { filename, mime_type, data }`):** works for images, pdfs, csvs, code, audio, or any file (<= 4 MiB per file on rpc; zero go image decoders; swift converts heic -> jpeg if needed). worker writes files to `/tmp/skid-attach/<session_id>/<id>-<sanitized_filename>` (zero blobs in `hub.sqlite` WAL!). for image mime types on providers supporting native image blocks, pass natively; for all other files, pass the saved host path straight to the agent so it reads it with its own tools.
- **streaming & pubsub (`SubscribeEvents`):** ephemeral `partial = true` message deltas fan out in-memory with `seq = 0`. durable events commit inside the single-writer lock and fan out in strict commit order wrapped in `SubscribeEventsResponse` (`SessionEvent`, `Session` upsert, `HostInfo`, `ProfileQuota`, `Shell`, `ReadCursorUpdate`, `ResyncRequired`). `MarkRead` advances `MAX(read_seq, through_seq)`; `unread` checks `read_seq < last_attention_seq` (bumped only on assistant message, `interaction_opened`, `child_report`, `failed`).
- **naming (pure helper in `hub`):** one record on `sessions` (`title_mode`, `auto_title`, `manual_title`, `auto_source`). manual rename preserves cached `auto_title` (empty reverts instantly); last manual rename wins; zwj-safe utf-8 <= 120 runes (rejecting `Cc`, `Bidi_Control`, `U+2028`/`U+2029`).
- **quota (pure helper in `hub`):** workers push `HostQuotaReport`s; hub merges `quota_accounts.meters_json` per-meter by monotonic `balance_at_unix_ms` and `refill_at_unix_ms`, detects conflicts across online / <24h bindings, computes `DisplayPercent` (`0->0`, `100->100`, else `clamp(round(v),1,99)`) and raw-float claude `2 * primary_7d` cap, and projects `tightest`/`5h`/`7d` summary.
- **worktrees & read-only diff (helper in `worker`):** `create_worktree = true` creates `<repo>/.skid-worktrees/<session_id>` (`git worktree list --porcelain` is host ground truth; zero `worktrees` table); removal requires clean `git status --porcelain` and no unpushed commits. `GetDiff` inspects `worktree_path` (else `cwd`), returns `is_git_repo = false` for non-git dirs, caps unified diff at 512 KiB.

## 4. the two formal state machines (tla+)

ONLY two small tlc models (<150 lines each) live under `models/`:
1. **`models/SessionDispatch.tla`:** write-ahead `queued -> dispatched -> acked | ambiguous` (late valid ack reconciliation, never silent replay); `interactions` single-winner `disposition` claim + idempotent retry (`AtMostOnceAnswer`, `NoAnswerAfterCancelOrRunSwap`, `AllowAlwaysRecordedAccepted`); `child_report` deferred while parent is `awaiting_interaction`.
2. **`models/WorkerReconnect.tla`:** hub-worker stream drop/reconnect with `worker_boot_id` zombie fencing; deterministic `command_id` dedup; `live_runs` level-triggered reconciliation (`AtMostOnceLiveRun`, `NoInputReplayOnReconnect`, `SingleWriterPerNativeThread`); atomic hub subtree `closing` fence (`NoChildSpawnUnderClosingParent`, `MonotonicTerminalPhase`, `SubtreeEventuallyStopped`).

## 5. lint, type gates & build roadmap

**ci gates (`scripts/check`):**
1. `buf lint` (STANDARD) + clean `git diff` on `gen/`.
2. `sqlite3 :memory: < internal/store/schema.sql`.
3. `golangci-lint run` (strict `errcheck`, `unused`, `gochecknoglobals`, `depguard` enforcing section 2 acyclic 6-package dag).
4. `go test -race ./...` (pure core unit tests + fake-provider hub/worker integration tests + codex empty-elicitation fixture).
5. `scripts/check-loc` failing if nonblank noncomment prod go loc in `cmd/` + `internal/` exceeds `5,000`.
6. opt-in `scripts/check-provider-drift` running `codex app-server generate-json-schema`, `claude --version`, `agy usage --json`.

**roadmap (strict sequential order; no next phase until current phase runs daily):**
- **phase 1 — go core (`skid` binary, <= 5,000 loc):** `buf` codegen -> `internal/store` -> `internal/driver/{codex,claude,agy}` -> `internal/hub` + `internal/worker` (incl. ~150L shell pty + worktree/diff) -> `internal/server` (connectrpc + `/v1/shells/{id}/ws` + `/mcp`) -> `cmd/skid` cli -> wire `jarvis` to `/mcp` -> deploy on `dev-server` + `macbook` alongside old skidbladnir until daily-proven.
- **phase 2 — native swift macos app (~3,500 loc):** `connect-swift` stubs + `SwiftTerm`/`GhosttyKit` for shell tabs; niðavellir gold-on-stone cockpit (`needs input` queue, nested session tree, structured event feed, generic file drag/drop attachments, inline question/approval cards, read-only diff tab, `tightest` quota strip + `u` band, unified 3-row command bar, local `UNUserNotificationCenter` alerts, real `NSEvent.isARepeat`).
- **phase 3 — iphone app (~1,000 incremental loc in the same swift project + hub apns):** pocket triage + shell tab over the exact same `SubscribeEvents` stream and `/v1/shells/{id}/ws`.
