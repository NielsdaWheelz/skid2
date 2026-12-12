-- Single authoritative hub database (hub.sqlite).
-- Every connection in both writer and reader pools MUST enable:
--   PRAGMA foreign_keys = ON;
--   PRAGMA journal_mode = WAL;
--   PRAGMA busy_timeout = 5000;
-- Every table is STRICT; all timestamps are unix milliseconds (_ms).

PRAGMA foreign_keys = ON;
PRAGMA journal_mode = WAL;

CREATE TABLE sessions (
    id                 TEXT PRIMARY KEY CHECK(id != ''), -- uuidv7
    idempotency_key    TEXT NOT NULL UNIQUE CHECK(idempotency_key != ''),
    request_sha256     TEXT NOT NULL CHECK(length(request_sha256) = 64),
    parent_id          TEXT REFERENCES sessions(id) ON DELETE SET NULL
                       CHECK(parent_id IS NULL OR (parent_id != '' AND parent_id != id)),
    host_id            TEXT NOT NULL CHECK(host_id != ''),
    provider           TEXT NOT NULL CHECK(provider IN ('codex', 'claude', 'agy')),
    profile_key        TEXT NOT NULL CHECK(profile_key != ''),
    canonical_home     TEXT NOT NULL CHECK(canonical_home != ''),
    native_id          TEXT NOT NULL DEFAULT '',
    cwd                TEXT NOT NULL CHECK(cwd != ''),
    worktree_path      TEXT NOT NULL DEFAULT '',
    add_dirs_json      TEXT NOT NULL DEFAULT '[]' CHECK(json_valid(add_dirs_json)),
    is_orchestrator    INTEGER NOT NULL DEFAULT 0 CHECK(is_orchestrator IN (0, 1)),
    phase              TEXT NOT NULL CHECK(phase IN (
                           'starting', 'idle', 'working', 'awaiting_interaction',
                           'closing', 'ended', 'failed'
                       )),
    epoch              INTEGER NOT NULL DEFAULT 1 CHECK(epoch >= 1),
    title_mode         TEXT NOT NULL DEFAULT 'auto' CHECK(title_mode IN ('auto', 'manual')),
    auto_title         TEXT NOT NULL DEFAULT '',
    manual_title       TEXT NOT NULL DEFAULT '',
    auto_source        TEXT NOT NULL DEFAULT 'none' CHECK(auto_source IN ('none', 'native', 'sample')),
    model              TEXT NOT NULL DEFAULT '',
    effort             TEXT NOT NULL DEFAULT '',
    read_seq           INTEGER NOT NULL DEFAULT 0 CHECK(read_seq >= 0),
    last_attention_seq INTEGER NOT NULL DEFAULT 0 CHECK(last_attention_seq >= 0),
    failure_code       TEXT NOT NULL DEFAULT '',
    failure_message    TEXT NOT NULL DEFAULT '',
    created_at_ms      INTEGER NOT NULL,
    updated_at_ms      INTEGER NOT NULL,

    CHECK(title_mode != 'manual' OR manual_title != ''),
    CHECK(title_mode != 'auto' OR manual_title = ''),
    CHECK((auto_source = 'none') = (auto_title = '')),
    CHECK((phase = 'failed') OR (failure_code = '' AND failure_message = ''))
) STRICT;

-- Authority-independent single-writer exclusion across all callers (human + jarvis + session).
CREATE UNIQUE INDEX uq_sessions_live_writer
    ON sessions(host_id, provider, canonical_home, native_id)
    WHERE native_id != '' AND phase NOT IN ('ended', 'failed');

CREATE INDEX idx_sessions_parent ON sessions(parent_id) WHERE parent_id IS NOT NULL;
CREATE INDEX idx_sessions_host_phase ON sessions(host_id, phase);

-- Immutable process incarnations; cleanly separates run lifetime and exit status from session slot.
CREATE TABLE runs (
    run_id          TEXT PRIMARY KEY CHECK(run_id != ''), -- uuidv7, never reused
    session_id      TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    host_id         TEXT NOT NULL CHECK(host_id != ''),
    worker_boot_id  TEXT NOT NULL CHECK(worker_boot_id != ''),
    epoch           INTEGER NOT NULL CHECK(epoch >= 1),
    pid             INTEGER CHECK(pid IS NULL OR pid >= 0),
    start_identity  TEXT NOT NULL DEFAULT '',
    active_turn_id  TEXT NOT NULL DEFAULT '',
    caller_tok_sha  TEXT UNIQUE CHECK(caller_tok_sha IS NULL OR caller_tok_sha != ''),
    phase           TEXT NOT NULL CHECK(phase IN ('starting', 'active', 'closing', 'exited')),
    exit_kind       TEXT CHECK(exit_kind IS NULL OR exit_kind IN ('code', 'signal', 'unknown')),
    exit_code       INTEGER CHECK(exit_code IS NULL OR (exit_code >= 0 AND exit_code <= 255)),
    exit_signal     TEXT,
    created_at_ms   INTEGER NOT NULL,
    updated_at_ms   INTEGER NOT NULL,

    UNIQUE(run_id, session_id),
    CHECK((phase = 'exited') = (exit_kind IS NOT NULL)),
    CHECK(
        (exit_kind = 'code'    AND exit_code IS NOT NULL AND exit_signal IS NULL) OR
        (exit_kind = 'signal'  AND exit_signal IS NOT NULL AND exit_signal != '' AND exit_code IS NULL) OR
        (exit_kind = 'unknown' AND exit_code IS NULL AND exit_signal IS NULL) OR
        (exit_kind IS NULL     AND exit_code IS NULL AND exit_signal IS NULL)
    )
) STRICT;

CREATE UNIQUE INDEX uq_runs_one_live_per_session
    ON runs(session_id)
    WHERE phase IN ('starting', 'active', 'closing');

-- Append-only total-order durable event log (partial=true deltas stay in-memory only).
CREATE TABLE events (
    seq             INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id      TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    run_id          TEXT REFERENCES runs(run_id) ON DELETE SET NULL
                    CHECK(run_id IS NULL OR run_id != ''),
    turn_id         TEXT NOT NULL DEFAULT '',
    item_id         TEXT NOT NULL DEFAULT '',
    dedupe_key      TEXT UNIQUE CHECK(dedupe_key IS NULL OR dedupe_key != ''),
    kind            TEXT NOT NULL CHECK(kind IN (
                        'state', 'message', 'tool', 'interaction_open',
                        'interaction_resolved', 'title', 'usage', 'exit',
                        'error', 'native_bound', 'worktree_bound', 'turn'
                    )),
    payload_json    TEXT NOT NULL CHECK(json_valid(payload_json)),
    ts_ms           INTEGER NOT NULL
) STRICT;

CREATE INDEX idx_events_session_seq ON events(session_id, seq);

-- Pending permissions, structured questions, and plan exits.
-- Composite PK prevents JSON-RPC numeric ID ("1", "2") collisions across runs;
-- composite FK guarantees interaction belongs to the run's exact session.
CREATE TABLE interactions (
    run_id              TEXT NOT NULL,
    session_id          TEXT NOT NULL,
    provider_request_id TEXT NOT NULL CHECK(provider_request_id != ''),
    kind                TEXT NOT NULL CHECK(kind IN ('permission', 'question', 'plan_exit')),
    disposition         TEXT NOT NULL DEFAULT 'pending' CHECK(disposition IN (
                            'pending', 'accepted', 'declined', 'answered', 'cancelled', 'expired'
                        )),
    answer_idem_key     TEXT UNIQUE CHECK(answer_idem_key IS NULL OR answer_idem_key != ''),
    payload_json        TEXT NOT NULL CHECK(json_valid(payload_json)),
    answer_json         TEXT CHECK(answer_json IS NULL OR json_valid(answer_json)),
    resolved_by         TEXT NOT NULL DEFAULT '',
    created_at_ms       INTEGER NOT NULL,
    resolved_at_ms      INTEGER,
    PRIMARY KEY (run_id, provider_request_id),
    FOREIGN KEY (run_id, session_id) REFERENCES runs(run_id, session_id) ON DELETE CASCADE,
    CHECK((disposition = 'pending') = (resolved_at_ms IS NULL)),
    CHECK((disposition IN ('accepted', 'declined', 'answered')) = (answer_json IS NOT NULL))
) STRICT;

CREATE INDEX idx_interactions_pending
    ON interactions(session_id)
    WHERE disposition = 'pending';

-- Durable idempotent inbox/outbox for prompts and child_report deliveries.
CREATE TABLE messages (
    idempotency_key TEXT PRIMARY KEY CHECK(idempotency_key != ''),
    from_actor      TEXT NOT NULL CHECK(from_actor IN ('human', 'jarvis', 'nexus', 'session')),
    from_session_id TEXT REFERENCES sessions(id) ON DELETE SET NULL
                    CHECK(from_session_id IS NULL OR from_session_id != ''),
    to_actor        TEXT NOT NULL CHECK(to_actor IN ('session', 'jarvis', 'nexus', 'human')),
    to_session_id   TEXT REFERENCES sessions(id) ON DELETE CASCADE
                    CHECK((to_actor = 'session') = (to_session_id IS NOT NULL)),
    run_id          TEXT REFERENCES runs(run_id) ON DELETE SET NULL
                    CHECK(run_id IS NULL OR run_id != ''),
    kind            TEXT NOT NULL CHECK(kind IN ('prompt', 'child_report')),
    state           TEXT NOT NULL CHECK(state IN ('queued', 'dispatched', 'acked', 'ambiguous', 'refused', 'failed')),
    body_blob       BLOB NOT NULL,
    body_sha256     TEXT NOT NULL CHECK(length(body_sha256) = 64),
    provider_turn   TEXT NOT NULL DEFAULT '',
    created_at_ms   INTEGER NOT NULL,
    updated_at_ms   INTEGER NOT NULL
) STRICT;

CREATE INDEX idx_messages_target_state ON messages(to_session_id, state) WHERE to_session_id IS NOT NULL;

-- Hub-owned quota ledger (zero peer CRDTs, zero file locks; per-meter timestamp merge in Go).
CREATE TABLE quota_bindings (
    host_id         TEXT NOT NULL CHECK(host_id != ''),
    profile_key     TEXT NOT NULL CHECK(profile_key != ''),
    label           TEXT NOT NULL DEFAULT '',
    provider        TEXT NOT NULL CHECK(provider IN ('codex', 'claude', 'agy')),
    account_id      TEXT NOT NULL DEFAULT '', -- empty = explicitly signed out / unread
    observed_at_ms  INTEGER NOT NULL CHECK(observed_at_ms >= 0),
    PRIMARY KEY (host_id, profile_key)
) STRICT;

CREATE TABLE quota_accounts (
    provider        TEXT NOT NULL CHECK(provider IN ('codex', 'claude', 'agy')),
    account_id      TEXT NOT NULL CHECK(account_id != ''),
    meters_json     TEXT NOT NULL CHECK(json_valid(meters_json)),
    updated_at_ms   INTEGER NOT NULL CHECK(updated_at_ms >= 0),
    PRIMARY KEY (provider, account_id)
) STRICT;
