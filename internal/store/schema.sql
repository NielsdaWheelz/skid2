-- Single authoritative hub database (hub.sqlite, 6 STRICT tables).
-- Every connection in both writer and reader pools MUST enable:
--   PRAGMA foreign_keys = ON;
--   PRAGMA journal_mode = WAL;
--   PRAGMA busy_timeout = 5000;
-- 1 session = 1 immutable run (zero runs table, zero epoch).
-- All timestamps are unix milliseconds (_ms); plain shells are ephemeral in memory.

PRAGMA foreign_keys = ON;
PRAGMA journal_mode = WAL;

CREATE TABLE IF NOT EXISTS sessions (
    id                 TEXT PRIMARY KEY CHECK(id != ''), -- uuidv7; immutable process incarnation
    idempotency_key    TEXT NOT NULL UNIQUE CHECK(idempotency_key != ''),
    request_sha256     TEXT NOT NULL CHECK(length(request_sha256) = 64),
    parent_id          TEXT REFERENCES sessions(id) ON DELETE SET NULL
                       CHECK(parent_id IS NULL OR (parent_id != '' AND parent_id != id)),
    owner_actor        TEXT NOT NULL CHECK(owner_actor IN ('human', 'jarvis', 'nexus', 'session')),
    host_id            TEXT NOT NULL CHECK(host_id != ''),
    worker_boot_id     TEXT NOT NULL CHECK(worker_boot_id != ''),
    pid                INTEGER CHECK(pid IS NULL OR pid >= 0),
    caller_tok_sha     TEXT NOT NULL UNIQUE CHECK(caller_tok_sha != ''),
    provider           TEXT NOT NULL CHECK(provider IN ('codex', 'claude', 'agy')),
    profile_key        TEXT NOT NULL CHECK(profile_key != ''),
    canonical_home     TEXT NOT NULL CHECK(canonical_home != ''),
    native_id          TEXT NOT NULL DEFAULT '',
    cwd                TEXT NOT NULL CHECK(cwd != ''),
    worktree_path      TEXT NOT NULL DEFAULT '',
    phase              TEXT NOT NULL CHECK(phase IN (
                           'starting', 'idle', 'working', 'awaiting_interaction',
                           'closing', 'ended', 'failed'
                       )),
    active_turn_id     TEXT NOT NULL DEFAULT '',
    auto_title         TEXT NOT NULL DEFAULT '',
    manual_title       TEXT NOT NULL DEFAULT '', -- non-empty overrides auto_title
    model              TEXT NOT NULL DEFAULT '',
    effort             TEXT NOT NULL DEFAULT '',
    read_seq           INTEGER NOT NULL DEFAULT 0 CHECK(read_seq >= 0),
    last_attention_seq INTEGER NOT NULL DEFAULT 0 CHECK(last_attention_seq >= 0),
    exit_kind          TEXT CHECK(exit_kind IS NULL OR exit_kind IN ('code', 'signal', 'unknown')),
    exit_code          INTEGER CHECK(exit_code IS NULL OR (exit_code >= 0 AND exit_code <= 255)),
    exit_signal        TEXT,
    failure_code       TEXT NOT NULL DEFAULT '',
    failure_message    TEXT NOT NULL DEFAULT '',
    created_at_ms      INTEGER NOT NULL,
    updated_at_ms      INTEGER NOT NULL,

    -- Null-safe exit-shape invariants (explicit CASE avoids SQLite 3-valued NULL bypass).
    CHECK(CASE
        WHEN phase IN ('ended', 'failed') THEN exit_kind IS NOT NULL OR phase = 'failed'
        ELSE exit_kind IS NULL AND exit_code IS NULL AND exit_signal IS NULL
    END),
    CHECK(CASE
        WHEN exit_kind IS NULL     THEN exit_code IS NULL AND exit_signal IS NULL
        WHEN exit_kind = 'code'    THEN exit_code IS NOT NULL AND exit_signal IS NULL
        WHEN exit_kind = 'signal'  THEN exit_code IS NULL AND exit_signal IS NOT NULL AND exit_signal != ''
        WHEN exit_kind = 'unknown' THEN exit_code IS NULL AND exit_signal IS NULL
        ELSE 0
    END),
    CHECK(CASE
        WHEN phase = 'failed' THEN 1
        ELSE failure_code = '' AND failure_message = ''
    END)
) STRICT;

-- Single-writer exclusion across all callers; stays held through 'closing' until exit confirmed.
CREATE UNIQUE INDEX IF NOT EXISTS uq_sessions_live_writer
    ON sessions(host_id, provider, canonical_home, native_id)
    WHERE native_id != '' AND phase NOT IN ('ended', 'failed');

CREATE INDEX IF NOT EXISTS idx_sessions_parent ON sessions(parent_id) WHERE parent_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_sessions_host_phase ON sessions(host_id, phase);

-- Append-only total-order durable event log (partial=true deltas stay in-memory only).
CREATE TABLE IF NOT EXISTS events (
    seq             INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id      TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    worker_seq      INTEGER CHECK(worker_seq IS NULL OR worker_seq > 0),
    turn_id         TEXT NOT NULL DEFAULT '',
    item_id         TEXT NOT NULL DEFAULT '',
    kind            TEXT NOT NULL CHECK(kind IN (
                        'message', 'tool', 'interaction_open', 'interaction_resolved',
                        'title', 'usage', 'exit', 'error', 'native_bound',
                        'worktree_bound', 'turn'
                    )),
    payload_json    TEXT NOT NULL CHECK(json_valid(payload_json)),
    ts_ms           INTEGER NOT NULL
) STRICT;

CREATE INDEX IF NOT EXISTS idx_events_session_seq ON events(session_id, seq);
CREATE UNIQUE INDEX IF NOT EXISTS uq_events_worker_seq
    ON events(session_id, worker_seq)
    WHERE worker_seq IS NOT NULL;

-- Pending permissions, structured questions, and plan exits.
-- dispatch_state is tracked separately from disposition so a hub crash before wire send never strands a provider.
CREATE TABLE IF NOT EXISTS interactions (
    session_id          TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    provider_request_id TEXT NOT NULL CHECK(provider_request_id != ''),
    kind                TEXT NOT NULL CHECK(kind IN ('permission', 'question', 'plan_exit')),
    is_blocking         INTEGER NOT NULL DEFAULT 1 CHECK(is_blocking IN (0, 1)),
    disposition         TEXT NOT NULL DEFAULT 'pending' CHECK(disposition IN (
                            'pending', 'accepted', 'declined', 'answered', 'cancelled', 'expired'
                        )),
    dispatch_state      TEXT NOT NULL DEFAULT 'none' CHECK(dispatch_state IN (
                            'none', 'dispatched', 'acked', 'ambiguous', 'failed'
                        )),
    answer_idem_key     TEXT UNIQUE CHECK(answer_idem_key IS NULL OR answer_idem_key != ''),
    answer_sha256       TEXT CHECK(answer_sha256 IS NULL OR length(answer_sha256) = 64),
    payload_json        TEXT NOT NULL CHECK(json_valid(payload_json)),
    answer_json         TEXT CHECK(answer_json IS NULL OR json_valid(answer_json)),
    resolved_by         TEXT NOT NULL DEFAULT '',
    created_at_ms       INTEGER NOT NULL,
    resolved_at_ms      INTEGER,
    PRIMARY KEY (session_id, provider_request_id),

    CHECK(CASE
        WHEN disposition = 'pending' THEN resolved_at_ms IS NULL AND answer_json IS NULL
        ELSE resolved_at_ms IS NOT NULL
    END),
    CHECK(CASE
        WHEN disposition IN ('accepted', 'declined', 'answered') THEN answer_json IS NOT NULL
        ELSE answer_json IS NULL
    END),
    CHECK((answer_idem_key IS NULL) = (answer_sha256 IS NULL))
) STRICT;

CREATE INDEX IF NOT EXISTS idx_interactions_pending
    ON interactions(session_id)
    WHERE disposition = 'pending';

-- Durable idempotent inbox/outbox for prompts and child_report deliveries.
-- Uploaded attachments live in worker cache dir (metadata array here, zero blobs in WAL).
CREATE TABLE IF NOT EXISTS messages (
    idempotency_key  TEXT PRIMARY KEY CHECK(idempotency_key != ''),
    payload_sha256   TEXT NOT NULL CHECK(length(payload_sha256) = 64),
    from_session_id  TEXT REFERENCES sessions(id) ON DELETE SET NULL
                     CHECK(from_session_id IS NULL OR from_session_id != ''),
    to_session_id    TEXT REFERENCES sessions(id) ON DELETE CASCADE
                     CHECK(to_session_id IS NULL OR to_session_id != ''),
    kind             TEXT NOT NULL CHECK(kind IN ('prompt', 'child_report')),
    state            TEXT NOT NULL CHECK(state IN ('queued', 'dispatched', 'acked', 'ambiguous', 'refused', 'failed')),
    body_text        TEXT NOT NULL DEFAULT '',
    attachments_json TEXT NOT NULL DEFAULT '[]'
                     CHECK(json_valid(attachments_json) AND json_type(attachments_json) = 'array'),
    provider_turn    TEXT NOT NULL DEFAULT '',
    created_at_ms    INTEGER NOT NULL,
    updated_at_ms    INTEGER NOT NULL,

    CHECK(CASE
        WHEN kind = 'prompt' THEN to_session_id IS NOT NULL
        ELSE 1
    END)
) STRICT;

CREATE INDEX IF NOT EXISTS idx_messages_target_state ON messages(to_session_id, state) WHERE to_session_id IS NOT NULL;

-- Hub-owned quota ledger (zero peer CRDTs, zero file locks; per-meter timestamp merge in Go).
CREATE TABLE IF NOT EXISTS quota_bindings (
    host_id         TEXT NOT NULL CHECK(host_id != ''),
    profile_key     TEXT NOT NULL CHECK(profile_key != ''),
    label           TEXT NOT NULL DEFAULT '',
    provider        TEXT NOT NULL CHECK(provider IN ('codex', 'claude', 'agy')),
    account_id      TEXT NOT NULL DEFAULT '', -- empty = explicitly signed out / unread
    observed_at_ms  INTEGER NOT NULL CHECK(observed_at_ms >= 0),
    PRIMARY KEY (host_id, profile_key)
) STRICT;

CREATE TABLE IF NOT EXISTS quota_accounts (
    provider        TEXT NOT NULL CHECK(provider IN ('codex', 'claude', 'agy')),
    account_id      TEXT NOT NULL CHECK(account_id != ''),
    meters_json     TEXT NOT NULL CHECK(json_valid(meters_json) AND json_type(meters_json) = 'array'),
    updated_at_ms   INTEGER NOT NULL CHECK(updated_at_ms >= 0),
    PRIMARY KEY (provider, account_id)
) STRICT;
