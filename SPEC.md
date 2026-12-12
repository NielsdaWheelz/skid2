# skid2 master spec

baseline: clean-sheet v2, verified live against `agy 1.5.29`, `codex 0.177.3`, and `claude 2.1.341` on 2026-12-11, tightened after two deletion-first adversarial reviews. built to shrink into `README.md` + code comments once phase 1 ships.

## 1. core invariants

1. **three lifetimes, never conflated:**
   - `session_id` (uuidv7): durable logical conversation & delegation node.
   - `run_id` (uuidv7): immutable host process incarnation; owns `pid`, `boot_id`, and `exit_*`; expires on every exit, crash, or restart.
   - `epoch` (uint64): monotonic authority counter on `sessions`, incremented on run swap or close fence.
   every live-run effect binds to `(session_id, run_id, epoch)`. stale-epoch worker events are dropped; once `sessions.phase IN ('closing', 'ended', 'failed')`, no non-terminal worker event can resurrect the session.
2. **single authority:** `skid hub` on `dev-server` owns all mutable session, run, event, interaction, message, and quota state in one sqlite wal db (`hub.sqlite`, 7 `STRICT` tables). host workers are stateless executors except for local process supervision and short retry buffering. host online presence is ephemeral in hub memory.
3. **authority-independent writer lock:** at most one non-ended session per `(host_id, provider, canonical_home, native_id)` enforced by a sqlite partial unique index, independent of caller identity (`human` vs `jarvis` vs `session`).
4. **zero friction, strict billing guard:** bare-host yolo execution (`--dangerously-skip-permissions` / `danger-full-access` / `bypassPermissions`) with zero trust modals or sandboxes, paired with a mandatory pre-launch check refusing accidental api-key or paid-credit billing before the first billed turn.
5. **at-most-once side effects & fail-fast offline:** `StartSession`, `SendMessage`, and `AnswerInteraction` carry client `idempotency_key`s persisted in `hub.sqlite`. calls targeting an offline host fail fast with `HOST_OFFLINE` BEFORE creating sessions or claiming interactions (never queuing blind input across disconnects). hub commits `messages.state = 'dispatched'` BEFORE sending on the worker stream; lost receipts settle `ambiguous` (upgradable to `acked` only on matching `ReportCommandResult(ACKED)` or turn-start proof — never silent replay).
6. **no terminals in skid:** all sessions run via stock structured protocols. `native_id` is exposed verbatim in cli/ui for manual vendor CLI resume if ever desired.

## 2. acyclic module dag & ownership (~7,100 loc projected; 10,000 cap)

dependencies flow strictly downward; zero cycles; fixed deps captured in constructors; per-call choices passed in method args.

```text
gen/skid/v1              (buf-generated protobuf + connectrpc types & stubs; excluded from loc cap)
  ^
internal/funding         (~300 loc)  pure billing/subscriber guard for codex, claude, agy
internal/title           (~150 loc)  pure zwj-safe utf-8 title sanitizer + auto/manual reducer
internal/quota           (~300 loc)  pure meter normalization, monotonic per-meter merge, claude 2*7d cap, DisplayPercent
internal/store           (~800 loc)  hub.sqlite WAL, schema.sql (7 tables), single-writer tx + ordered fanout hook
  ^
internal/driver          (~2,100 loc) 7-method Provider interface + 3 stock-protocol go adapters
internal/gitops          (~250 loc)  isolated git worktree create/clean-remove + bounded read-only status/diff
  ^
internal/hub             (~1,400 loc) session/tree lifecycle, delegation router, worker registry, quota projection
internal/worker          (~800 loc)  host daemon: dials hub, supervises runs, runs billing guard, collectors, gitops
  ^
internal/server          (~700 loc)  ConnectRPC handlers, Tailscale WhoIs + session-token auth, embedded MCP server
  ^
cmd/skid                 (~700 loc)  single binary: hub | worker | mcp | cli commands
```

projected total: **~7,500 go loc** (hard ci ceiling: `10,000` loc). `internal/notify` (ios apns) is deferred cleanly to phase 3; macos phase 2 fires local `UNUserNotificationCenter` alerts straight from `SubscribeEvents`.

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

no separate `Steer` method: when a run is `working`, `SendTurn` uses the driver's own authoritative `active_turn_id` to steer (`codex` `turn/steer`) or write/queue (`claude` stdin / `agy` queue). each handle has one actor goroutine that continuously drains `stderr` into a bounded ring buffer (avoiding 64 KiB pipe deadlocks), truncates `detail_json`/`raw_input_json` to 16 KiB, and emits normalized events with monotonic `worker_seq`.

empirical 2026 adapter rules (verified on live binaries 2026-12-11):
- **codex (`codex 0.177.3`, `codex app-server --listen stdio://`):**
  - `stdio://` eliminates macos 104-byte unix socket caps. enable `capabilities.experimentalApi: true` on `initialize`.
  - billing guard: scrub `OPENAI_API_KEY`/`CODEX_API_KEY`, call `account/read`, require `account.type == "chatgpt"` and `requiresOpenaiAuth == true` before first turn.
  - pass `optOutNotificationMethods` to suppress 16 MiB patch floods; keep rpc control frames off any lossy delta queue; handle `-32600` pre-first-turn resume cleanly; auto-accept ONLY exact empty `mcpServer/elicitation/request` tagged `_meta.codex_approval_kind == "mcp_tool_call"` (pinned by fixture test); forward `item/tool/requestUserInput` (honoring `isBlocking`) and all populated forms/approvals as `Interaction`.
  - auto-title: run `thread/sample` (only while idle, post-billing guard) with `effort: "low"`, `model: null` (kv-cache preserving), `disableMcp: true`, `"Do not call any tools."`, or adopt `thread/name/updated`.
  - quota: `account/rateLimits/read` (expose `manage_url` for any manual credit redemption — zero reset-credit rpc machinery in core).
- **claude (`claude 2.1.341`, `claude --print --input-format stream-json --output-format stream-json --verbose --permission-mode bypassPermissions --allow-dangerously-skip-permissions --permission-prompts host`):**
  - direct go ndjson over stdio (zero python sdk). keep stdin open past final `control_response` (eof exits cli early).
  - billing guard: refuse `ANTHROPIC_API_KEY`/`ANTHROPIC_AUTH_TOKEN`/`ANTHROPIC_FOUNDRY_API_KEY`, `CLAUDE_CODE_USE_BEDROCK`/`VERTEX`/`FOUNDRY`, non-first-party `ANTHROPIC_BASE_URL`, `apiKeyHelper`, and billing/env overrides across `~/.claude/settings*.json` AND target + ancestor repo `.claude/settings*.json`; verify `claude auth status` (`apiProvider == "firstParty"`).
  - handle `control_request` (`can_use_tool`) + `control_cancel_request` under writer lock. for `AskUserQuestion`, reply with `updatedInput: { ...input, answers: {...} }` (plain allow loops claude). forward `ExitPlanMode` and all stray permission options intact.
  - auto-title: adopt stream title events if emitted; fall back to `.jsonl` tail (`(inode, offset)`, resolving realpath `/private/var` on macos).
  - quota: read `~/.claude.json` or `<CLAUDE_CONFIG_DIR>/.config.json` (`O_NONBLOCK` fifo-safe, verifying `accountUuid` match); optional zero-token refresh via `get_usage(skip_behaviors: true)`.
- **antigravity (`agy 1.5.29`, `agy acp --stdio --dangerously-skip-permissions --include-default-customizations=false`):**
  - advertise `clientCapabilities.elicitation: {form: {}, url: {}}` on `initialize` so `agy` sends native `elicitation/create` for `ask_question`. preserve all 4 option kinds (`allow_once`, `allow_always`, `reject_once`, `reject_always`) on stray `session/request_permission` and record `allow_always` as `accepted`.
  - billing guard: scrub `GEMINI_API_KEY`/`GOOGLE_API_KEY`/`GOOGLE_APPLICATION_CREDENTIALS`/`GOOGLE_CLOUD_PROJECT`; verify `~/.gemini/antigravity-cli/settings.json` (`auth.type == "oauth-personal"`, `useG1Credits == false`, no paid `modelProvider`/`gcp`/`customModelsConfig`/`sandboxProxy`) BEFORE spawn AND verify `authenticate` result `_meta.antigravity.tier` (explicit boundary: `agy acp` has no `--settings` flag).
  - stage early `session_info_update.title`, distinguish explicit json `null` clear vs omitted preserve, ignore null/empty title during initial `session/resume` hydration so hub's persisted `auto_title` survives resume, and scan stderr for sign-in url if unauthenticated.
  - turn corroboration: guard against false `stopReason: "end_turn"` errors via turn-correlated read-only inspection of `~/.gemini/antigravity-cli/conversations/<native_id>.db` (`mode=ro&_busy_timeout=2000`, never `immutable=1`; `step_type == 17` fail; never naive `max(idx)`).
  - quota: run `agy usage --json` (zero tokens, exact `gemini`/`3p` `5h`/`weekly` fractions + iso `reset_time`s). eliminates `agy-observer`, `agy-research`, and `provider-runtime-agy-assignment`.

### 3.2 hub <-> worker transport (zero bidi streaming, deterministic command ids)

workers dial out to `dev-server` over tailscale (no inbound ports on laptops):
- `OpenCommandStream(host_id, worker_boot_id, worker_version, profiles, live_runs, recent_command_ids)` — server-streaming rpc from hub (`OpenCommandStreamResponse{WorkerCommand}`). `worker_boot_id` is a fresh uuidv7 per worker process start (since stdio children die whenever the worker process dies); every unary worker report (`ReportEvents`, `ReportQuota`, `ReportCommandResult`) carries `worker_boot_id` so zombie workers after laptop sleep are rejected.
- deterministic `command_id`s derived from durable keys (`idempotency_key` for messages/answers, `"start:" + run_id`, `"stop:" + run_id`) survive hub restarts and stream drops without a separate `commands` table; worker deduplicates by `command_id` and echoes `recent_command_ids` on reconnect.
- on reconnect, hub reconciles `live_runs` level-triggered: any live run whose `runs.phase == 'closing'` or `runs.epoch < sessions.epoch` receives `StopRunCommand`; any previously active run missing from `live_runs` transitions to `runs.phase = 'exited', exit_kind = 'unknown'` (canceling its pending interactions) and `sessions.phase = 'ended'` (or `'failed'` if mid-turn), freeing the session for explicit resume.
- `ReportEvents` carries per-event `worker_seq` for retry idempotency and returns `fenced_runs` so a single stale/colliding run is stopped without dropping sibling session events.

### 3.3 agent-to-agent & `jarvis`/`nexus` coordination (mcp + cli)

- **embedded mcp server (`github.com/modelcontextprotocol/go-sdk`):** served at `/mcp` on hub (streamable http, directly usable by `agy` via `mcpCapabilities.http`, `claude`, `codex`, and `jarvis`/`nexus`) plus `skid mcp` stdio shim. tools: `spawn_session`, `send_message`, `list_sessions`, `get_events`, `answer_interaction`, `cancel_turn`, `close_session`, `get_quota`, `get_diff`. attached ONLY to orchestrator sessions (`is_orchestrator = 1`) and `jarvis`/`nexus` — never leaf workers.
- **scoped attribution:** for orchestrator runs (`is_orchestrator = 1`), hub mints a per-run `SKID_SESSION_TOKEN` (`runs.caller_tok_sha` nullable for leaf runs) passed via MCP HTTP `Authorization` header (never exported into leaf envs). hub derives `parent_id` from the token, requires `runs.phase IN ('starting', 'active')` and `sessions.phase NOT IN ('closing', 'ended', 'failed')`, and rejects mutations outside the caller's own subtree.
- **reactive child->parent delivery:** `spawn_session` returns `session_id` immediately. when a child finishes or fails, hub writes a `child_report` row in `messages`:
  - if parent is `jarvis`/`nexus`/`human` (`to_actor != 'session'`): emitted over `SubscribeEvents` (`SessionEvent`).
  - if parent is a session in `idle` or `working`: hub commits `dispatched` and pushes `SendInputCommand` (driver sends or steers).
  - if parent is `awaiting_interaction`: hub leaves `child_report` **`queued`** until pending interactions reach 0 and parent leaves `awaiting_interaction` (never writing to a driver blocked on a prompt!).
  - if parent is `closing`/`ended`/`failed`: do NOT resurrect; emit over `SubscribeEvents` only.

### 3.4 unified naming, quota, worktrees, diff, and streaming

- **streaming & pubsub (`SubscribeEvents`):** ephemeral `partial = true` message deltas fan out in-memory with `seq = 0` (never written to sqlite WAL). durable events commit inside the single-writer lock and fan out in strict commit order wrapped in `SubscribeEventsResponse` (`SessionEvent`, `Session` upsert, `HostInfo`, `ProfileQuota`, `ReadCursorUpdate`, `ResyncRequired`). `MarkRead` advances `MAX(read_seq, through_seq)`; `unread` compares `read_seq < last_attention_seq` (bumped only on assistant message, `interaction_opened`, `child_report`, `failed`, never user prompts or usage ticks).
- **naming (`internal/title`):** one record on `sessions` (`title_mode`, `auto_title`, `manual_title`, `auto_source`). manual rename preserves cached `auto_title` (empty manual title reverts instantly); last manual rename wins (no CAS ceremony); zwj-safe utf-8 <= 120 runes (rejecting `Cc`, `Bidi_Control`, `U+2028`/`U+2029`; sentinel check after punctuation strip).
- **quota (`internal/quota`):** workers push normalized `HostQuotaReport`s; hub merges `quota_accounts.meters_json` **per-meter** by monotonic `balance_at_unix_ms` and `refill_at_unix_ms` (preventing idle hosts from overwriting fresh readings or clobbering claude split timestamps), checks conflicts across online or recently-seen (<24h) bindings, applies `DisplayPercent` (`0->0`, `100->100`, else `clamp(round(v),1,99)`) and raw-float claude `2 * primary_7d` cap, and projects `tightest`/`5h`/`7d` summary.
- **worktrees & read-only diff (`internal/gitops`):** `create_worktree = true` creates an isolated worktree under `<repo>/.skid-worktrees/<session_id>` (`git worktree list --porcelain` is host ground truth; zero `worktrees` table in sqlite); removal runs only if `git status --porcelain` is clean and branch has no unpushed commits. `GetDiff` inspects `worktree_path` (else `cwd`), returns `is_git_repo = false` cleanly for non-git dirs, and caps unified diff at 512 KiB.
- **image attachments:** pure-go `png`/`jpeg`/`gif`/`webp` validation (`4 MiB` max encoded payload per image to fit default ConnectRPC frames cleanly and keep `hub.sqlite` WAL small; exif orient); swift client converts heic -> jpeg before upload.

## 4. the two formal state machines (tla+)

ONLY two small tlc models (<150 lines each) live under `models/`:
1. **`models/SessionDispatch.tla`:** billing fence before billed turn; write-ahead `queued -> dispatched -> acked | ambiguous` (with late valid ack reconciliation, never silent replay); `interactions` single-winner `disposition` claim + idempotent retry (`AtMostOnceAnswer`, `NoAnswerAfterCancelOrRunSwap`, `AllowAlwaysRecordedAccepted`); `child_report` deferred while parent is `awaiting_interaction`.
2. **`models/WorkerReconnect.tla`:** hub-worker stream drop/reconnect with `worker_boot_id` zombie fencing; deterministic `command_id` dedup; `live_runs` level-triggered reconciliation (`AtMostOnceLiveRun`, `NoInputReplayOnReconnect`, `SingleWriterPerNativeThread`); atomic hub subtree `closing` fence (`NoChildSpawnUnderClosingParent`, `MonotonicTerminalPhase`, `SubtreeEventuallyStopped`).

## 5. lint, type gates & build roadmap

**ci gates (`scripts/check`):**
1. `buf lint` (STANDARD) + clean `git diff` on `gen/`.
2. `sqlite3 :memory: < internal/store/schema.sql`.
3. `golangci-lint run` (strict `errcheck`, `unused`, `gochecknoglobals`, `depguard` enforcing section 2 acyclic dag).
4. `go test -race ./...` (unit tests for `funding`/`title`/`quota` + fake-provider hub/worker integration tests + codex empty-elicitation fixture).
5. `scripts/check-loc` failing if nonblank noncomment prod go loc in `cmd/` + `internal/` exceeds `10,000`.
6. opt-in `scripts/check-provider-drift` running `codex app-server generate-json-schema`, `claude --version`, `agy usage --json`.

**roadmap (strict sequential order; no next phase until current phase runs daily):**
- **phase 1 — go core (`skid` binary):** `buf` codegen -> `internal/{store,funding,title,quota}` -> `internal/driver/{codex,claude,agy}` -> `internal/gitops` -> `internal/{hub,worker,server}` -> `cmd/skid` cli -> wire `jarvis` to `/mcp` (~150 loc replacing ~2,500 loc) -> deploy on `dev-server` + `macbook` alongside old skidbladnir until daily-proven.
- **phase 2 — native swift macos app (~3,500 loc):** `connect-swift` generated stubs; niðavellir gold-on-stone cockpit (`needs input` queue, nested session tree, structured event feed, inline question/approval cards, read-only diff tab, `tightest` quota strip + `u` band, unified 3-row command bar, local `UNUserNotificationCenter` alerts, real `NSEvent.isARepeat`).
- **phase 3 — iphone app (~1,000 incremental loc in the same swift project + hub apns):** pocket triage over the exact same `SubscribeEvents` stream.
