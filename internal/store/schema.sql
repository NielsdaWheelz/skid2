PRAGMA foreign_keys = ON;

CREATE TABLE IF NOT EXISTS sessions (
    id                 TEXT PRIMARY KEY CHECK(id != ''), -- uuidv7, stable conversation id
    client_launch_key  TEXT,
    parent_id          TEXT REFERENCES sessions(id) ON DELETE SET NULL
                       CHECK(parent_id IS NULL OR (parent_id != '' AND parent_id != id)),
    host_id            TEXT NOT NULL CHECK(host_id != ''),
    provider           TEXT NOT NULL CHECK(provider IN ('codex', 'claude', 'agy')),
    profile_key        TEXT NOT NULL CHECK(profile_key != ''),
    native_id          TEXT NOT NULL DEFAULT '',
    cwd                TEXT NOT NULL CHECK(cwd != ''),
    create_worktree    INTEGER NOT NULL DEFAULT 0 CHECK(create_worktree IN (0, 1)),
    worktree_path      TEXT NOT NULL DEFAULT '',
    lifecycle          TEXT NOT NULL CHECK(lifecycle IN ('starting','active','closing','ended','failed')),
    active_turn        TEXT NOT NULL DEFAULT '',
    active_turn_started_ms INTEGER NOT NULL DEFAULT 0 CHECK(active_turn_started_ms >= 0),
    attention_seq      INTEGER NOT NULL DEFAULT 0 CHECK(attention_seq >= 0),
    context_used       INTEGER NOT NULL DEFAULT 0 CHECK(context_used >= 0),
    context_size       INTEGER NOT NULL DEFAULT 0 CHECK(context_size >= 0),
    auto_title         TEXT NOT NULL DEFAULT '',
    manual_title       TEXT NOT NULL DEFAULT '', -- non-empty overrides auto_title
    model              TEXT NOT NULL DEFAULT '',
    effort             TEXT NOT NULL DEFAULT '',
    ack_seq            INTEGER NOT NULL DEFAULT 0 CHECK(ack_seq >= 0),
    end_reason         TEXT NOT NULL DEFAULT '',
    created_at_ms      INTEGER NOT NULL,
    updated_at_ms      INTEGER NOT NULL,

    CHECK(CASE WHEN lifecycle IN ('ended','failed') THEN 1 ELSE end_reason = '' END)
) STRICT;

-- Single-writer exclusion across all callers; stays held through 'closing' until exit confirmed.
CREATE UNIQUE INDEX IF NOT EXISTS uq_sessions_live_writer
    ON sessions(host_id, provider, profile_key, native_id)
    WHERE native_id != '' AND lifecycle NOT IN ('ended', 'failed');

CREATE INDEX IF NOT EXISTS idx_sessions_parent ON sessions(parent_id) WHERE parent_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_sessions_host_lifecycle ON sessions(host_id, lifecycle);

-- Append-only total-order durable event log (partial=true deltas stay in-memory only).
CREATE TABLE IF NOT EXISTS events (
    seq             INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id      TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    worker_seq      INTEGER CHECK(worker_seq IS NULL OR worker_seq > 0),
    turn_id         TEXT NOT NULL DEFAULT '',
    kind            TEXT NOT NULL CHECK(kind IN (
                        'message', 'tool_call', 'interaction_opened', 'interaction_resolved',
                        'title_updated', 'usage_updated', 'session_exited', 'error', 'native_id_bound',
                        'worktree_bound', 'turn_lifecycle', 'scope_lifecycle'
                    )),
    event_json      TEXT NOT NULL CHECK(json_valid(event_json)),
    ts_ms           INTEGER NOT NULL
) STRICT;

-- migrate: restore events
CREATE INDEX IF NOT EXISTS idx_events_session_seq ON events(session_id, seq);
CREATE INDEX IF NOT EXISTS idx_events_exit ON events(session_id, seq) WHERE kind = 'session_exited';
CREATE UNIQUE INDEX IF NOT EXISTS uq_events_worker_seq
    ON events(session_id, worker_seq)
    WHERE worker_seq IS NOT NULL;

-- migrate: inputs
CREATE TABLE inputs (
    admit_seq         INTEGER PRIMARY KEY,
    input_id          TEXT NOT NULL UNIQUE CHECK(input_id != ''),
    session_id        TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    text              TEXT NOT NULL,
    attachments_json  TEXT NOT NULL DEFAULT '[]' CHECK(json_valid(attachments_json)),
    attachments_blob  BLOB,
    model             TEXT NOT NULL DEFAULT '',
    effort            TEXT, -- NULL inherits, '' clears
    state             TEXT NOT NULL CHECK(state IN ('queued','dispatched','taken','withdrawn','refused','unknown')),
    incarnation       INTEGER CHECK(incarnation >= 0),
    dispatch_seq      INTEGER CHECK(dispatch_seq > 0),
    refusal_reason    TEXT NOT NULL DEFAULT '',

    CHECK(CASE
        WHEN state IN ('queued','withdrawn') THEN incarnation IS NULL
        WHEN state IN ('dispatched','taken','unknown') THEN incarnation IS NOT NULL
        ELSE 1 END),
    CHECK((incarnation IS NULL) = (dispatch_seq IS NULL)),
    CHECK(CASE
        WHEN state = 'queued' THEN attachments_blob IS NOT NULL
        WHEN state = 'taken' THEN attachments_blob IS NULL
        ELSE 1 END),
    CHECK(state IN ('refused','unknown') OR refusal_reason = '')
) STRICT;

CREATE INDEX idx_inputs_session ON inputs(session_id);
CREATE UNIQUE INDEX uq_inputs_one_dispatched
    ON inputs(session_id) WHERE state = 'dispatched';
CREATE UNIQUE INDEX uq_inputs_dispatch_seq
    ON inputs(session_id, dispatch_seq);

-- migrate: triggers
-- Worker metadata and its ledger entry commit together. Hub title events describe a manual rename.
CREATE TRIGGER apply_worker_metadata AFTER INSERT ON events
WHEN NEW.worker_seq IS NOT NULL AND (NEW.kind IN ('native_id_bound', 'worktree_bound', 'title_updated')
    OR (NEW.kind = 'turn_lifecycle' AND NEW.turn_id != '' AND (NEW.event_json->>'$.scopeId') IS NULL))
BEGIN
    UPDATE sessions SET
        lifecycle = CASE WHEN NEW.kind = 'native_id_bound' AND lifecycle = 'starting' THEN 'active' ELSE lifecycle END,
        native_id = iif(NEW.kind = 'native_id_bound', nullif(NEW.event_json->>'$.nativeIdBound.nativeId',''), native_id),
        worktree_path = iif(NEW.kind = 'worktree_bound', coalesce(NEW.event_json->>'$.worktreeBound.worktreePath',''), worktree_path),
        auto_title = iif(NEW.kind = 'title_updated', coalesce(NEW.event_json->>'$.titleUpdated.title',''), auto_title),
        attention_seq = iif(NEW.kind = 'turn_lifecycle' AND (NEW.event_json->>'$.turnLifecycle.started') IS NOT TRUE
                            AND active_turn = NEW.turn_id AND parent_id IS NULL AND client_launch_key IS NULL
                            AND lifecycle != 'closing', NEW.seq, attention_seq),
        active_turn = CASE WHEN NEW.kind != 'turn_lifecycle' THEN active_turn
                           WHEN NEW.event_json->>'$.turnLifecycle.started' THEN NEW.turn_id
                           WHEN active_turn = NEW.turn_id THEN '' ELSE active_turn END,
        active_turn_started_ms = CASE WHEN NEW.kind != 'turn_lifecycle' THEN active_turn_started_ms
                           WHEN NEW.event_json->>'$.turnLifecycle.started' THEN max(0, NEW.ts_ms)
                           WHEN active_turn = NEW.turn_id THEN 0 ELSE active_turn_started_ms END,
        updated_at_ms = CAST(round(unixepoch('subsec')*1000) AS INTEGER)
    WHERE id = NEW.session_id AND (NEW.kind != 'native_id_bound'
        OR native_id IN ('', NEW.event_json->>'$.nativeIdBound.nativeId')
        OR (lifecycle = 'starting'
            AND NOT EXISTS(SELECT 1 FROM events WHERE session_id = NEW.session_id AND kind IN ('turn_lifecycle','message'))
            AND NOT EXISTS(SELECT 1 FROM inputs WHERE session_id = NEW.session_id AND state IN ('taken','unknown'))));
    SELECT CASE WHEN changes() = 0 THEN raise(ABORT, 'native id already bound') END;
    DELETE FROM pending_interactions
    WHERE (NEW.event_json->>'$.turnLifecycle.stopped' OR NEW.event_json->>'$.turnLifecycle.failed')
      AND session_id = NEW.session_id
      AND EXISTS(
          SELECT 1 FROM events e
          WHERE e.session_id = NEW.session_id AND e.turn_id = NEW.turn_id
            AND e.event_json->>'$.interactionOpened.providerRequestId' = pending_interactions.provider_request_id
      );
END;

CREATE TRIGGER apply_session_metrics AFTER INSERT ON events
WHEN NEW.kind = 'usage_updated'
  OR (NEW.kind IN ('error','session_exited') AND (NEW.event_json->>'$.scopeId') IS NULL)
BEGIN
    UPDATE sessions SET
        attention_seq = iif(NEW.kind != 'usage_updated' AND client_launch_key IS NULL
                            AND ((NEW.kind = 'session_exited' AND (NEW.event_json->>'$.sessionExited.ok') IS NOT TRUE)
                                 OR (lifecycle != 'closing' AND (NEW.kind = 'error' OR parent_id IS NULL))),
                            NEW.seq, attention_seq),
        context_used = iif(NEW.kind = 'usage_updated', max(0,coalesce(CAST(NEW.event_json->>'$.usageUpdated.contextUsed' AS INTEGER),0)), context_used),
        context_size = iif(NEW.kind = 'usage_updated', max(0,coalesce(CAST(NEW.event_json->>'$.usageUpdated.contextSize' AS INTEGER),0)), context_size)
    WHERE id = NEW.session_id;
END;

CREATE TABLE IF NOT EXISTS active_scopes (
    session_id  TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    scope_id    TEXT NOT NULL CHECK(scope_id != ''),
    opening_seq INTEGER NOT NULL REFERENCES events(seq) ON DELETE CASCADE,
    PRIMARY KEY (session_id, scope_id)
) STRICT;

CREATE TRIGGER IF NOT EXISTS apply_scope AFTER INSERT ON events
WHEN NEW.kind = 'scope_lifecycle'
BEGIN
    INSERT INTO active_scopes(session_id,scope_id,opening_seq)
    SELECT NEW.session_id, NEW.event_json->>'$.scopeId', NEW.seq
    WHERE NEW.event_json->>'$.scopeLifecycle.status' = 'SCOPE_STATUS_RUNNING'
    ON CONFLICT(session_id,scope_id) DO UPDATE SET opening_seq=excluded.opening_seq;
    DELETE FROM active_scopes WHERE session_id=NEW.session_id AND scope_id=NEW.event_json->>'$.scopeId'
        AND NEW.event_json->>'$.scopeLifecycle.status' IN ('SCOPE_STATUS_COMPLETED','SCOPE_STATUS_FAILED','SCOPE_STATUS_CANCELLED');
END;

CREATE TABLE IF NOT EXISTS pending_interactions (
    session_id          TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    provider_request_id TEXT NOT NULL CHECK(provider_request_id != ''),
    is_blocking         INTEGER NOT NULL DEFAULT 1 CHECK(is_blocking IN (0, 1)),
    payload_json        TEXT NOT NULL CHECK(json_valid(payload_json)),
    created_at_ms       INTEGER NOT NULL,
    PRIMARY KEY (session_id, provider_request_id)
) STRICT;

CREATE TRIGGER IF NOT EXISTS apply_interaction AFTER INSERT ON events
WHEN NEW.kind IN ('interaction_opened', 'interaction_resolved')
BEGIN
    INSERT INTO pending_interactions(session_id,provider_request_id,is_blocking,payload_json,created_at_ms)
    SELECT NEW.session_id, i->>'$.providerRequestId', coalesce(i->>'$.isBlocking',0), i, coalesce(i->>'$.createdAtUnixMs',0)
    FROM (SELECT NEW.event_json->'$.interactionOpened' AS i) WHERE NEW.kind = 'interaction_opened';
    DELETE FROM pending_interactions WHERE NEW.kind = 'interaction_resolved' AND session_id = NEW.session_id
        AND provider_request_id = NEW.event_json->>'$.interactionResolved.providerRequestId';
    UPDATE sessions SET updated_at_ms=CAST(round(unixepoch('subsec')*1000) AS INTEGER) WHERE id=NEW.session_id;
END;

CREATE TRIGGER IF NOT EXISTS clear_finished_requests AFTER UPDATE OF lifecycle ON sessions
WHEN NEW.lifecycle IN ('ended', 'failed')
BEGIN
    DELETE FROM pending_interactions WHERE session_id = NEW.id;
    DELETE FROM active_scopes WHERE session_id = NEW.id;
END;

CREATE UNIQUE INDEX IF NOT EXISTS uq_sessions_launch_key ON sessions(client_launch_key);

CREATE TRIGGER enforce_session_i1_ins BEFORE INSERT ON sessions
WHEN (NEW.lifecycle = 'active' AND NEW.native_id = '')
  OR (NEW.lifecycle = 'starting' AND (NEW.active_turn != '' OR NEW.active_turn_started_ms != 0))
BEGIN SELECT raise(ABORT, 'I1 constraint failed'); END;

CREATE TRIGGER enforce_session_i1_upd
BEFORE UPDATE OF lifecycle, active_turn, active_turn_started_ms, native_id ON sessions
WHEN (NEW.lifecycle = 'active' AND NEW.native_id = '' AND (OLD.lifecycle != 'active' OR OLD.native_id != ''))
  OR (NEW.lifecycle = 'starting' AND (
        NEW.active_turn != '' OR NEW.active_turn_started_ms != 0
        OR EXISTS(SELECT 1 FROM pending_interactions WHERE session_id = NEW.id)
        OR EXISTS(SELECT 1 FROM inputs WHERE session_id = NEW.id AND state = 'dispatched')
        OR (NEW.native_id = '' AND (SELECT count(*) FROM inputs WHERE session_id = NEW.id AND state = 'queued') > 1)))
BEGIN SELECT raise(ABORT, 'I1 constraint failed'); END;

CREATE TRIGGER enforce_starting_no_interaction_ins BEFORE INSERT ON pending_interactions
WHEN EXISTS(SELECT 1 FROM sessions WHERE id = NEW.session_id AND lifecycle = 'starting')
BEGIN SELECT raise(ABORT, 'I1 constraint failed'); END;

CREATE TRIGGER enforce_starting_inputs_ins BEFORE INSERT ON inputs
WHEN EXISTS(SELECT 1 FROM sessions WHERE id = NEW.session_id AND lifecycle = 'starting'
    AND (NEW.state = 'dispatched' OR (NEW.state = 'queued' AND native_id = ''
        AND EXISTS(SELECT 1 FROM inputs WHERE session_id = NEW.session_id AND state = 'queued'))))
BEGIN SELECT raise(ABORT, 'I1 constraint failed'); END;

CREATE TRIGGER enforce_starting_inputs_upd BEFORE UPDATE OF state ON inputs
WHEN NEW.state = 'dispatched' AND EXISTS(SELECT 1 FROM sessions WHERE id = NEW.session_id AND lifecycle = 'starting')
BEGIN SELECT raise(ABORT, 'I1 constraint failed'); END;

-- The lifecycle fence, current turn and blocking requests determine the public phase.
CREATE VIEW session_snapshots AS
SELECT id, parent_id, host_id, client_launch_key, lifecycle, created_at_ms, json_object(
    'sessionId',id,'parentId',parent_id,'hostId',host_id,'provider','PROVIDER_'||upper(provider),
    'clientLaunchKey',coalesce(client_launch_key, ''),
    'profileKey',profile_key,'nativeId',native_id,'cwd',cwd,'worktreePath',worktree_path,
    'phase','SESSION_PHASE_'||upper(phase),'title',coalesce(nullif(manual_title,''),auto_title),
    'model',model,'effort',effort,'createWorktree',json(iif(create_worktree, 'true', 'false')),
    'activeTurnId',active_turn,'activeTurnStartedAtUnixMs',active_turn_started_ms,
    'contextUsed',context_used,'contextSize',context_size,
    'incarnation',coalesce((SELECT max(seq) FROM events WHERE session_id=state.id AND kind='session_exited'),0),
    'attentionSeq',attention_seq,'ackSeq',ack_seq,'endReason',end_reason,
    'createdAtUnixMs',created_at_ms,'updatedAtUnixMs',updated_at_ms,
    'activeScopes',json((SELECT json_group_array(json_object('scopeId',a.scope_id,
                                'label',coalesce(e.event_json->>'$.scopeLifecycle.label',''),
                                'model',coalesce(e.event_json->>'$.scopeLifecycle.model',''))
                                ORDER BY a.opening_seq, a.scope_id)
                        FROM active_scopes a JOIN events e ON e.seq=a.opening_seq WHERE a.session_id=state.id)),
    'pendingInputs',json((SELECT json_group_array(json_object(
                            'inputId',i.input_id,'state','INPUT_STATE_'||upper(i.state),
                            'preview',coalesce(nullif(trim(replace(replace(substr(i.text,1,80),char(10),' '),char(13),' ')),''),'[attachment]'))
                            ORDER BY i.admit_seq)
                        FROM inputs i WHERE i.session_id=state.id AND (i.state = 'dispatched' OR i.attachments_blob IS NOT NULL))),
    'pendingInteractions',json((SELECT json_group_array(json(payload_json) ORDER BY created_at_ms,provider_request_id)
                               FROM pending_interactions WHERE session_id=state.id))
) AS snapshot
FROM (
    SELECT sessions.*,
        CASE WHEN lifecycle!='active' THEN lifecycle
             WHEN EXISTS(SELECT 1 FROM pending_interactions WHERE session_id=sessions.id AND is_blocking) THEN 'awaiting_interaction'
             WHEN active_turn!='' THEN 'working' ELSE 'idle' END AS phase
    FROM sessions
) AS state;

PRAGMA user_version = 7;
