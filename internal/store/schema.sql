PRAGMA foreign_keys = ON;

CREATE TABLE sessions (
    id                   TEXT PRIMARY KEY,
    parent_id            TEXT REFERENCES sessions(id),
    launch_key           TEXT UNIQUE CHECK(launch_key != ''),
    launch_submission_id TEXT REFERENCES submissions(id) DEFERRABLE INITIALLY DEFERRED,
    host_id              TEXT NOT NULL CHECK(host_id != ''),
    provider             TEXT NOT NULL CHECK(provider IN ('codex', 'claude', 'agy')),
    profile_key          TEXT NOT NULL CHECK(profile_key != ''),
    native_id            TEXT CHECK(native_id != ''),
    cwd                  TEXT NOT NULL CHECK(cwd != ''),
    lifecycle            TEXT NOT NULL CHECK(lifecycle IN ('active', 'closing', 'ended', 'failed')),
    active_turn_id       TEXT,
    model                TEXT NOT NULL DEFAULT '',
    effort               TEXT NOT NULL DEFAULT '',
    auto_title           TEXT NOT NULL DEFAULT '',
    manual_title         TEXT CHECK(manual_title != ''),
    context_used         INTEGER NOT NULL DEFAULT 0 CHECK(context_used >= 0),
    context_size         INTEGER NOT NULL DEFAULT 0 CHECK(context_size >= 0),
    attention_seq        INTEGER NOT NULL DEFAULT 0,
    ack_seq              INTEGER NOT NULL DEFAULT 0 CHECK(ack_seq >= 0 AND ack_seq <= attention_seq),
    created_ms           INTEGER NOT NULL,
    updated_ms           INTEGER NOT NULL
) STRICT, WITHOUT ROWID;

CREATE UNIQUE INDEX uq_sessions_live_writer
    ON sessions(host_id, provider, profile_key, native_id)
    WHERE lifecycle NOT IN ('ended', 'failed');

CREATE TABLE turns (
    session_id       TEXT REFERENCES sessions(id),
    turn_id          TEXT CHECK(turn_id != ''),
    outcome          TEXT CHECK(outcome IN ('done', 'stopped', 'failed')),
    answer_after_seq INTEGER NOT NULL CHECK(answer_after_seq >= 0),
    error_seq        INTEGER REFERENCES events(seq),
    PRIMARY KEY (session_id, turn_id)
) STRICT, WITHOUT ROWID;

-- Submission state is derived, never stored:
--   turn_id IS NULL AND refusal IS NULL  => unconfirmed
--   turn_id IS NOT NULL                  => taken (composite FK guarantees turns row exists and turn_id != '')
--   refusal IS NOT NULL                  => refused ("" allowed for legacy refusals without text)
CREATE TABLE submissions (
    id              TEXT PRIMARY KEY,
    session_id      TEXT NOT NULL REFERENCES sessions(id),
    run             INTEGER NOT NULL CHECK(run >= 0),
    turn_id         TEXT,
    refusal         TEXT,
    prompt_blob     BLOB, -- binary MessageEvent (text + AttachmentMeta); NULL iff taken
    model           TEXT NOT NULL DEFAULT '',
    effort          TEXT, -- NULL inherits, '' clears

    FOREIGN KEY (session_id, turn_id) REFERENCES turns(session_id, turn_id),
    CHECK(NOT (turn_id IS NOT NULL AND refusal IS NOT NULL)),
    CHECK((turn_id IS NULL) = (prompt_blob IS NOT NULL))
) STRICT, WITHOUT ROWID;

CREATE TABLE events (
    seq             INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id      TEXT NOT NULL REFERENCES sessions(id),
    run             INTEGER NOT NULL CHECK(run >= 0),
    worker_seq      INTEGER CHECK(worker_seq > 0),
    kind            TEXT NOT NULL CHECK(kind IN (
                        'message', 'tool_call', 'interaction_opened', 'interaction_resolved',
                        'title_updated', 'session_exited', 'error', 'native_id_bound', 'turn_lifecycle'
                    )), -- 'native_id_bound' retained strictly for migrated v6/v7 rows; v8 updates sessions.native_id directly
    body_blob       BLOB NOT NULL -- binary protobuf SessionEvent (carries turn_id, ts_unix_ms, payload)
) STRICT;

-- seq aliases rowid, so idx_events_session orders equal session_id rows by seq automatically,
-- and uq_events_worker_seq (without a partial predicate; SQLite UNIQUE treats NULLs as distinct)
-- serves dedup, O(log n) covering max(worker_seq), and O(log n) covering min(run) for exitReason.
CREATE INDEX idx_events_session ON events(session_id);
CREATE UNIQUE INDEX uq_events_worker_seq ON events(session_id, run, worker_seq);

CREATE TABLE pending_interactions (
    session_id      TEXT REFERENCES sessions(id),
    request_id      TEXT CHECK(request_id != ''),
    is_blocking     INTEGER NOT NULL CHECK(is_blocking IN (0, 1)),
    opening_seq     INTEGER NOT NULL REFERENCES events(seq),
    PRIMARY KEY (session_id, request_id)
) STRICT, WITHOUT ROWID;

CREATE TABLE memory_export (
    id              INTEGER PRIMARY KEY CHECK(id = 1),
    through_seq     INTEGER NOT NULL CHECK(through_seq >= 0)
) STRICT;

INSERT INTO memory_export(id, through_seq) VALUES (1, 0);

PRAGMA user_version = 8;
