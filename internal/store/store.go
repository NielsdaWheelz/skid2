package store

import (
	"cmp"
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

//go:embed schema.sql
var schema string

var (
	ErrLimitExceeded    = errors.New("input queue full")
	ErrPermissionDenied = errors.New("session owner mismatch")
	ErrConflict         = errors.New("conflict")
	ErrNotFound         = errors.New("not found")
	ErrHasChildren      = errors.New("session has live descendants")
	ErrInvalidState     = errors.New("invalid state")
	ErrSessionClosed    = errors.New("session closed")
	ErrSessionEnded     = errors.New("session ended")
)

func normalize(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	e, ok := errors.AsType[*sqlite.Error](err)
	if !ok {
		return err
	}
	switch e.Code() {
	case sqlite3.SQLITE_CONSTRAINT_UNIQUE, sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY:
		return ErrConflict
	case sqlite3.SQLITE_CONSTRAINT_CHECK, sqlite3.SQLITE_CONSTRAINT_NOTNULL, sqlite3.SQLITE_CONSTRAINT_FOREIGNKEY, sqlite3.SQLITE_CONSTRAINT_TRIGGER:
		return ErrInvalidState
	}
	return err
}

type Store struct {
	db    *sql.DB
	order sync.Mutex
}

func Open(path string) (*Store, error) {
	if path != ":memory:" && !strings.HasPrefix(path, "file:") {
		abs, err := filepath.Abs(path)
		if err != nil {
			return nil, err
		}
		if err = os.MkdirAll(filepath.Dir(abs), 0700); err != nil {
			return nil, err
		}
		path = (&url.URL{Scheme: "file", Path: abs}).String()
	}
	base, raw, _ := strings.Cut(path, "?")
	params, err := url.ParseQuery(raw)
	if err != nil {
		return nil, err
	}
	memory := base == ":memory:" || base == "file::memory:" || params.Get("mode") == "memory"
	params.Del("_journal_mode")
	params.Del("_pragma")
	params.Add("_pragma", "foreign_keys(1)")
	params.Add("_pragma", "busy_timeout(5000)")
	params.Set("_txlock", "immediate")
	db, err := sql.Open("sqlite", base+"?"+params.Encode())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	if memory {
		db.SetMaxOpenConns(1)
	}
	if err = initialize(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

// Identify the database before even changing its journal mode.
func initialize(db *sql.DB) error {
	var version, objects int
	var valid bool
	err := db.QueryRow(`SELECT user_version, count(name),
		count(*) FILTER (WHERE type='table' AND name NOT IN ('memory_export','memory_export_quarantine'))=iif(user_version>=6,5,4) AND
		count(*) FILTER (WHERE strict AND name IN ('sessions','events','pending_interactions',
			iif(user_version>=2,'active_scopes','pending_reports'),iif(user_version>=6,'inputs','')))=iif(user_version>=6,5,4)
		FROM pragma_user_version LEFT JOIN pragma_table_list ON schema='main' AND name NOT GLOB 'sqlite_*'`).Scan(&version, &objects, &valid)
	if err != nil {
		return err
	}
	fresh := version == 0 && objects == 0
	if version < 0 || version > 7 || (!fresh && !valid) {
		return errors.New("incompatible skid database")
	}
	if !fresh {
		ackCol := "s.read_seq"
		if version >= 5 {
			ackCol = "s.ack_seq"
		}
		probe := `SELECT s.id,s.parent_id,s.host_id,s.provider,s.profile_key,s.native_id,s.cwd,s.worktree_path,
			s.lifecycle,s.active_turn,s.auto_title,s.manual_title,s.model,s.effort,` + ackCol + `,s.end_reason,s.created_at_ms,s.updated_at_ms,
			e.seq,e.session_id,e.worker_seq,e.turn_id,e.kind,e.event_json,e.ts_ms,
			i.session_id,i.provider_request_id,i.is_blocking,i.payload_json,i.created_at_ms
			FROM sessions s, events e, pending_interactions i LIMIT 0;`
		if version == 0 {
			probe += "SELECT item_id FROM events LIMIT 0;"
		} else {
			probe += `SELECT active_turn_started_ms,attention_seq,context_used,context_size FROM sessions LIMIT 0;
				SELECT id,host_id,lifecycle,created_at_ms,snapshot FROM session_snapshots LIMIT 0;`
		}
		if version >= 2 {
			probe += "SELECT session_id,scope_id,opening_seq FROM active_scopes LIMIT 0;"
		} else {
			probe += "SELECT id,to_session_id,body_text FROM pending_reports LIMIT 0;"
		}
		if version >= 3 {
			probe += "SELECT parent_id,client_launch_key FROM session_snapshots LIMIT 0;"
		}
		if version >= 6 {
			probe += `SELECT admit_seq,input_id,session_id,text,attachments_json,attachments_blob,model,effort,
				state,incarnation,dispatch_seq FROM inputs LIMIT 0;`
		}
		if version >= 7 {
			probe += "SELECT create_worktree FROM sessions LIMIT 0; SELECT refusal_reason FROM inputs LIMIT 0;"
		}
		if _, err := db.Exec(probe); err != nil {
			return err
		}
	}
	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil || version == 7 {
		return err
	}
	tx, err := db.Begin() // _txlock=immediate
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	ddl := schema
	if !fresh {
		tables, rest, _ := strings.Cut(schema, "-- migrate: restore events")
		eventIndexes, rest, _ := strings.Cut(rest, "-- migrate: inputs")
		inputs, projections, _ := strings.Cut(rest, "-- migrate: triggers")
		ddl = `DROP VIEW IF EXISTS session_snapshots;
			DROP TRIGGER IF EXISTS apply_worker_metadata;
			DROP TRIGGER IF EXISTS apply_session_metrics;`
		if version == 0 {
			ddl += upgradeV0
		}
		if version < 2 {
			ddl += `DROP TRIGGER IF EXISTS clear_finished_requests;
			DROP TABLE pending_reports;
			ALTER TABLE events RENAME TO old_events;` + tables + `
			INSERT INTO events SELECT seq,session_id,worker_seq,turn_id,kind,event_json,ts_ms FROM old_events;
			DROP TABLE old_events;`
		}
		if version < 3 {
			ddl += "ALTER TABLE sessions ADD COLUMN client_launch_key TEXT;"
		}
		if version < 5 {
			ddl += "ALTER TABLE sessions RENAME COLUMN read_seq TO ack_seq;" + eventIndexes + normalizeAttention
		}
		ddl += `ALTER TABLE sessions ADD COLUMN create_worktree INTEGER NOT NULL DEFAULT 0 CHECK(create_worktree IN (0, 1));
			UPDATE sessions SET active_turn='',active_turn_started_ms=0 WHERE lifecycle='starting';
			DELETE FROM pending_interactions WHERE session_id IN (SELECT id FROM sessions WHERE lifecycle='starting');`
		if version == 6 {
			ddl += `DROP INDEX idx_inputs_session;
				DROP INDEX uq_inputs_one_dispatched;
				DROP INDEX uq_inputs_dispatch_seq;
				ALTER TABLE inputs RENAME TO old_inputs;`
		}
		ddl += inputs
		if version == 6 {
			ddl += `WITH prior AS (
				SELECT i.*, s.client_launch_key IS NOT NULL AS jarvis,
					i.state='queued' AND s.native_id='' AND s.lifecycle IN ('ended','failed') AS unbound
				FROM old_inputs i LEFT JOIN sessions s ON s.id=i.session_id)
			INSERT INTO inputs(admit_seq,input_id,session_id,text,attachments_json,attachments_blob,
				model,effort,state,incarnation,dispatch_seq,refusal_reason)
			SELECT admit_seq,input_id,session_id,text,attachments_json,
				CASE WHEN state='queued' AND NOT (unbound AND jarvis) THEN coalesce(attachments_blob,X'') END,
				model,effort,CASE WHEN unbound THEN 'refused' WHEN state='dispatched' THEN 'unknown' ELSE state END,
				incarnation,dispatch_seq,CASE WHEN unbound THEN 'session ended before v7 upgrade'
					WHEN state='dispatched' THEN 'interrupted by v7 upgrade' ELSE '' END
			FROM prior;
			DROP TABLE old_inputs;`
		}
		ddl += projections
	}
	if _, err := tx.Exec(ddl); err != nil {
		return err
	}
	broken, err := value[bool](tx.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_foreign_key_check)"))
	if err != nil {
		return err
	}
	if broken {
		return errors.New("foreign key violation")
	}
	return tx.Commit()
}

// A terminal row's latest exit ends its final incarnation. Only the preceding exit fences its usage.
const usageWindow = ` FROM events WHERE session_id=sessions.id AND kind='usage_updated'
	AND seq > CASE WHEN lifecycle IN ('ended','failed') THEN coalesce((SELECT seq FROM events
		WHERE session_id=sessions.id AND kind='session_exited' ORDER BY seq DESC LIMIT 1 OFFSET 1),0)
		ELSE ` + incarnation + ` END ORDER BY seq DESC LIMIT 1`

const upgradeV0 = `
ALTER TABLE sessions ADD COLUMN active_turn_started_ms INTEGER NOT NULL DEFAULT 0 CHECK(active_turn_started_ms >= 0);
ALTER TABLE sessions ADD COLUMN attention_seq INTEGER NOT NULL DEFAULT 0 CHECK(attention_seq >= 0);
ALTER TABLE sessions ADD COLUMN context_used INTEGER NOT NULL DEFAULT 0 CHECK(context_used >= 0);
ALTER TABLE sessions ADD COLUMN context_size INTEGER NOT NULL DEFAULT 0 CHECK(context_size >= 0);
UPDATE sessions SET
	context_used = max(0,coalesce((SELECT CAST(event_json->>'$.usageUpdated.contextUsed' AS INTEGER)` + usageWindow + `),0)),
	context_size = max(0,coalesce((SELECT CAST(event_json->>'$.usageUpdated.contextSize' AS INTEGER)` + usageWindow + `),0));
UPDATE sessions SET active_turn_started_ms = max(0,coalesce((SELECT ts_ms FROM events
	WHERE session_id=sessions.id AND kind='turn_lifecycle' AND turn_id=sessions.active_turn
	AND seq > ` + incarnation + ` AND event_json->>'$.turnLifecycle.started'
	ORDER BY seq DESC LIMIT 1),0)) WHERE active_turn != '';`

const normalizeAttention = `
UPDATE sessions SET attention_seq = iif(client_launch_key IS NOT NULL, 0, coalesce((
	SELECT max(e.seq) FROM events e WHERE e.session_id = sessions.id
	  AND coalesce(e.event_json->>'$.scopeId','') = ''
	  AND (
	    e.kind = 'error'
	    OR (e.kind = 'session_exited' AND NOT coalesce(e.event_json->>'$.sessionExited.ok', 0))
	    OR (sessions.parent_id IS NULL
	        AND e.worker_seq IS NOT NULL AND e.kind = 'turn_lifecycle'
	        AND NOT coalesce(e.event_json->>'$.turnLifecycle.started', 0)
	        AND (SELECT s.turn_id = e.turn_id AND s.event_json->>'$.turnLifecycle.started'
	             FROM events s WHERE s.session_id = e.session_id AND s.seq < e.seq AND (
	                 s.kind = 'session_exited'
	                 OR (s.worker_seq IS NOT NULL AND s.kind = 'turn_lifecycle' AND s.turn_id != ''
	                     AND coalesce(s.event_json->>'$.scopeId','') = ''
	                     AND (s.event_json->>'$.turnLifecycle.started' OR s.turn_id = e.turn_id)))
	             ORDER BY s.seq DESC LIMIT 1))
	  )
), 0));`

func (s *Store) Close() error { return s.db.Close() }

type Reader struct {
	ctx context.Context
	q   interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
		QueryContext(context.Context, string, ...any) (*sql.Rows, error)
		QueryRowContext(context.Context, string, ...any) *sql.Row
	}
}

type Tx struct{ Reader }

func (s *Store) Read(ctx context.Context) Reader { return Reader{ctx, s.db} }

func (s *Store) ReadTx(ctx context.Context, fn func(Reader) error) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	return fn(Reader{ctx, tx})
}

// WriteTx holds the writer lock through fanout. A callback may read committed data,
// but must not start another write. Return any operation error to roll back the unit.
func (s *Store) WriteTx(ctx context.Context, fn func(*Tx) (func(), error)) error {
	s.order.Lock()
	defer s.order.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	after, err := fn(&Tx{Reader{ctx, tx}})
	if err != nil {
		return err
	}
	if err = tx.Commit(); err == nil && after != nil {
		after()
	}
	return err
}

type scanner interface{ Scan(...any) error }

func value[T any](row scanner) (T, error) {
	var v T
	err := row.Scan(&v)
	return v, normalize(err)
}

func list[T any](r Reader, scan func(scanner) (T, error), query string, args ...any) ([]T, error) {
	rows, err := r.q.QueryContext(r.ctx, query, args...)
	if err != nil {
		return nil, normalize(err)
	}
	defer func() { _ = rows.Close() }()
	var result []T
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, v)
	}
	return result, normalize(rows.Err())
}

func (t *Tx) exec(query string, args ...any) error {
	_, err := t.q.ExecContext(t.ctx, query, args...)
	return normalize(err)
}

// Savepoint isolates a fenced event. Every other error aborts the enclosing write.
func (t *Tx) Savepoint(fn func() error) (fenced bool, err error) {
	if err := t.exec("SAVEPOINT sp"); err != nil {
		return false, err
	}
	switch err := fn(); err {
	case nil:
		return false, t.exec("RELEASE SAVEPOINT sp")
	case ErrNotFound, ErrInvalidState, ErrConflict:
		return true, t.exec("ROLLBACK TO SAVEPOINT sp; RELEASE SAVEPOINT sp")
	default:
		return false, err
	}
}

func (t *Tx) change(query string, args ...any) error {
	_, err := value[int](t.q.QueryRowContext(t.ctx, query+" RETURNING 1", args...))
	if err == ErrNotFound {
		return ErrInvalidState
	}
	return err
}

const live = "lifecycle NOT IN ('ended','failed')"
const openPhase = live + " AND lifecycle!='closing'"
const tree = `WITH RECURSIVE tree(id) AS (
	SELECT id FROM sessions WHERE id=?1 UNION ALL
	SELECT s.id FROM sessions s JOIN tree ON s.parent_id=tree.id) `
const now = "CAST(round(unixepoch('subsec')*1000) AS INTEGER)"

func decodeSession(row scanner) (*pb.Session, error) {
	b, err := value[[]byte](row)
	if err != nil {
		return nil, err
	}
	out := new(pb.Session)
	return out, protojson.Unmarshal(b, out)
}

const incarnation = `coalesce((SELECT max(seq) FROM events WHERE session_id=id AND kind='session_exited'),0)`
const sessionSelect = "SELECT snapshot FROM session_snapshots WHERE "

func (r Reader) GetSession(id string) (*pb.Session, error) {
	return decodeSession(r.q.QueryRowContext(r.ctx, sessionSelect+"id=?", id))
}

func (r Reader) SessionByLaunchKey(key string) (*pb.Session, error) {
	return decodeSession(r.q.QueryRowContext(r.ctx, sessionSelect+"client_launch_key=?", key))
}

func (r Reader) HumanRoot(id string) (*pb.Session, error) {
	return decodeSession(r.q.QueryRowContext(r.ctx, sessionSelect+"id=? AND client_launch_key IS NULL AND parent_id IS NULL", id))
}

func (r Reader) RequireJarvis(id string) error {
	_, err := value[int](r.q.QueryRowContext(r.ctx, "SELECT 1 FROM sessions WHERE id=? AND client_launch_key IS NOT NULL", id))
	return err
}

func OpenOnly(s *pb.Session, err error) (*pb.Session, error) {
	switch s.GetPhase() {
	case pb.SessionPhase_SESSION_PHASE_CLOSING:
		return nil, ErrSessionClosed
	case pb.SessionPhase_SESSION_PHASE_ENDED, pb.SessionPhase_SESSION_PHASE_FAILED:
		return nil, ErrSessionEnded
	}
	return s, err
}

// Each walk starts at a selected session. Its distance to the root minus
// the hops already taken gives the current row's depth in the whole tree.
const orderedSessions = `), lineage(origin,id,hops) AS (
	SELECT id,id,0 FROM selected
	UNION ALL
	SELECT l.origin,s.parent_id,l.hops+1
	FROM lineage l JOIN sessions s ON s.id=l.id WHERE s.parent_id IS NOT NULL
), ranked AS (
	SELECT id,hops,max(hops) OVER (PARTITION BY origin)-hops AS depth FROM lineage
)
SELECT snapshot FROM (SELECT DISTINCT id,depth FROM ranked WHERE hops=0 OR ?)
JOIN session_snapshots USING(id) ORDER BY depth,id`

func (r Reader) ListSessions(includeEnded bool, endedLimit int) ([]*pb.Session, error) {
	return list(r, decodeSession, `WITH RECURSIVE selected(id) AS (
		SELECT id FROM sessions WHERE `+live+` OR (? AND (ack_seq < attention_seq
			OR (client_launch_key IS NULL AND EXISTS(SELECT 1 FROM inputs i WHERE i.session_id=sessions.id AND i.attachments_blob IS NOT NULL))
			OR id IN (
			SELECT id FROM sessions WHERE lifecycle IN ('ended','failed') ORDER BY updated_at_ms DESC,id LIMIT ?)))
		`+orderedSessions, includeEnded, max(0, endedLimit), true)
}

func (r Reader) ListDirty(ids []string, expand bool) ([]*pb.Session, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	data, _ := json.Marshal(ids)
	return list(r, decodeSession, `WITH RECURSIVE selected(id) AS (
		SELECT value FROM json_each(?)
		`+orderedSessions, string(data), expand)
}

func (r Reader) ListNonTerminalByHost(host string) ([]*pb.Session, error) {
	return list(r, decodeSession, sessionSelect+"host_id=? AND "+live+" ORDER BY id", host)
}

// A wake may pass through dormant ancestors, but never a closing subtree.
func (r Reader) checkTree(parent string, wake bool) error {
	open, err := value[bool](r.q.QueryRowContext(r.ctx, `WITH RECURSIVE ancestors(id,parent_id,lifecycle) AS (
		SELECT id,parent_id,lifecycle FROM sessions WHERE id=?1 AND client_launch_key IS NULL UNION ALL
		SELECT s.id,s.parent_id,s.lifecycle FROM sessions s JOIN ancestors a ON s.id=a.parent_id)
	SELECT (?2 OR `+live+`) AND NOT EXISTS (SELECT 1 FROM ancestors WHERE lifecycle='closing')
	FROM ancestors WHERE id=?1`, parent, wake))
	if err == nil && !open {
		return ErrSessionClosed
	}
	return err
}

func (t *Tx) CreateSession(id, cwd string, q *pb.StartSessionRequest, provider pb.Provider, autoTitle string) error {
	if q.ParentId != "" {
		if err := t.checkTree(q.ParentId, false); err != nil {
			return err
		}
	}
	return t.exec(`INSERT INTO sessions(id,parent_id,host_id,provider,profile_key,cwd,
		lifecycle,auto_title,manual_title,model,effort,client_launch_key,create_worktree,created_at_ms,updated_at_ms)
		VALUES (?1,nullif(?2,''),?3,?4,?5,?6,'starting',?7,?8,?9,?10,nullif(?11,''),?12,`+now+","+now+")",
		id, q.ParentId, q.HostId, strings.ToLower(strings.TrimPrefix(provider.String(), "PROVIDER_")), q.ProfileKey, cwd,
		autoTitle, q.ManualTitle, q.Model, q.Effort, q.ClientLaunchKey, q.CreateWorktree)
}

const maxWorkerSeq = "SELECT coalesce(max(worker_seq),0) FROM events WHERE session_id=?1"

func (t *Tx) MaxWorkerSeq(id string) (int64, error) {
	return value[int64](t.q.QueryRowContext(t.ctx, maxWorkerSeq, id))
}

// Even an unknown first dispatch may have created a transcript that must be resumed.
func (t *Tx) ReopenSession(s *pb.Session) (baseWorkerSeq int64, hasHistory bool, err error) {
	if s.ParentId != "" {
		if err := t.checkTree(s.ParentId, true); err != nil {
			return 0, false, err
		}
	}
	err = t.q.QueryRowContext(t.ctx, `UPDATE sessions SET lifecycle='starting',end_reason='',context_used=0,context_size=0,updated_at_ms=`+now+`
		WHERE id=?1 AND lifecycle IN ('ended','failed') AND native_id!='' AND `+incarnation+`=?2
		RETURNING (`+maxWorkerSeq+`),
			EXISTS(SELECT 1 FROM events WHERE session_id=?1 AND kind IN ('turn_lifecycle','message'))
			OR EXISTS(SELECT 1 FROM inputs WHERE session_id=?1 AND state IN ('taken','unknown'))`, s.SessionId, s.Incarnation).
		Scan(&baseWorkerSeq, &hasHistory)
	if err == sql.ErrNoRows {
		return 0, false, ErrInvalidState
	}
	return baseWorkerSeq, hasHistory, normalize(err)
}

func (t *Tx) SetManualTitle(id, manual string) (*pb.Session, error) {
	s, err := decodeSession(t.q.QueryRowContext(t.ctx, `UPDATE sessions SET manual_title=?2,updated_at_ms=`+now+`
		WHERE id=?1 AND `+openPhase+` RETURNING (`+sessionSelect+`id=?1)`, id, manual))
	if err == ErrNotFound {
		return OpenOnly(t.GetSession(id))
	}
	return s, err
}

func (t *Tx) AckSession(id string, includeChildren bool, through int64) ([]string, error) {
	return list(t.Reader, value[string], tree+`UPDATE sessions
		SET ack_seq = min(attention_seq, ?2)
		WHERE ack_seq < min(attention_seq, ?2)
		  AND (id = ?1 OR (?3 AND id IN tree))
		RETURNING id`, id, through, includeChildren)
}

func (t *Tx) FenceSubtreeClosing(id string, includeChildren bool) ([]string, error) {
	children, err := value[bool](t.q.QueryRowContext(t.ctx, tree+`SELECT EXISTS(
		SELECT 1 FROM sessions WHERE id IN tree AND id!=?1 AND `+live+`) FROM sessions WHERE id=?1`, id))
	if err != nil {
		return nil, err
	}
	if !includeChildren && children {
		return nil, ErrHasChildren
	}
	return list(t.Reader, value[string], tree+`UPDATE sessions SET lifecycle='closing',updated_at_ms=`+now+`
		WHERE id IN tree AND `+live+" RETURNING id", id)
}

func (t *Tx) CloseStarting(id string) error {
	return t.change(`UPDATE sessions SET lifecycle='closing',updated_at_ms=`+now+` WHERE id=? AND lifecycle='starting'`, id)
}

func (r Reader) UnboundClosing(host string) ([]*pb.Session, error) {
	return list(r, decodeSession, sessionSelect+`id IN (SELECT id FROM sessions WHERE lifecycle='closing' AND native_id='' AND (?1='' OR host_id=?1))`, host)
}

func truncateUTF8(s string, limit int) string {
	return strings.ToValidUTF8(s[:min(len(s), limit)], "")
}

func (t *Tx) FinishSession(id string, p pb.SessionPhase, reason string) error {
	return t.change(`UPDATE sessions SET lifecycle=?1,active_turn='',active_turn_started_ms=0,end_reason=?2,updated_at_ms=`+now+`
		WHERE id=?3 AND `+live+` AND ?1 IN ('ended','failed')`, strings.ToLower(strings.TrimPrefix(p.String(), "SESSION_PHASE_")), truncateUTF8(reason, 512), id)
}

func (r Reader) LatestSeq() (int64, error) {
	return value[int64](r.q.QueryRowContext(r.ctx, "SELECT coalesce(max(seq),0) FROM events"))
}

// AppendEvent fills in the ledger sequence. A replay gets the original sequence.
func (t *Tx) AppendEvent(e *pb.SessionEvent) (bool, error) {
	if e.GetPayload() == nil || e.GetMessage().GetPartial() || e.GetMessage().GetInputId() != "" || e.GetWorkerSeq() < 0 {
		return false, ErrInvalidState
	}
	if tl := e.GetTurnLifecycle(); tl != nil && (tl.Started && (tl.Stopped || tl.Failed) || tl.Stopped && tl.Failed) {
		return false, ErrInvalidState
	}
	take, isTake := e.Payload.(*pb.SessionEvent_InputTakenId)
	if isTake {
		id, err := uuid.Parse(take.InputTakenId)
		if e.WorkerSeq == 0 || e.TurnId == "" || e.ScopeId != "" || err != nil || id.String() != take.InputTakenId {
			return false, ErrInvalidState
		}
	}
	if e.GetWorkerSeq() > 0 {
		err := t.q.QueryRowContext(t.ctx, "SELECT seq FROM events WHERE session_id=? AND worker_seq=?", e.SessionId, e.WorkerSeq).Scan(&e.Seq)
		if err != sql.ErrNoRows {
			return false, normalize(err)
		}
	}
	orig := e.Payload
	if isTake {
		var text, attachments, model string
		var effort *string
		var dispatchSeq int64
		err := t.q.QueryRowContext(t.ctx, `UPDATE inputs SET state='taken',attachments_blob=NULL,refusal_reason=''
			WHERE input_id=?1 AND session_id=?2 AND incarnation=?3 AND state IN ('dispatched','unknown')
			  AND EXISTS(SELECT 1 FROM sessions WHERE id=?2 AND `+live+`)
			  AND NOT EXISTS(SELECT 1 FROM events WHERE session_id=?2 AND kind='session_exited' AND seq>?3)
			RETURNING text,attachments_json,model,effort,dispatch_seq`, take.InputTakenId, e.SessionId, e.Incarnation).
			Scan(&text, &attachments, &model, &effort, &dispatchSeq)
		if err == sql.ErrNoRows {
			return false, ErrInvalidState
		}
		if err != nil {
			return false, normalize(err)
		}
		msg := new(pb.MessageEvent)
		if err := protojson.Unmarshal([]byte(`{"attachments":`+attachments+`}`), msg); err != nil {
			return false, err
		}
		msg.Role, msg.InputId, msg.Text = pb.MessageRole_MESSAGE_ROLE_USER, take.InputTakenId, text
		if err := t.exec(`UPDATE sessions SET model=coalesce(nullif(?2,''),model),effort=coalesce(?3,''),updated_at_ms=`+now+`
			WHERE id=?1 AND (?2 NOT IN ('',model) OR ?3 != effort)
			  AND NOT EXISTS(SELECT 1 FROM inputs i JOIN events ev ON ev.session_id=i.session_id AND ev.event_json->>'$.message.inputId'=i.input_id
			                 WHERE i.session_id=?1 AND i.state='taken' AND i.dispatch_seq>?4 AND ev.turn_id!=?5)`, e.SessionId, model, effort, dispatchSeq, e.TurnId); err != nil {
			return false, err
		}
		e.Payload = &pb.SessionEvent_Message{Message: msg}
	}
	if i := e.GetInteractionOpened(); i != nil && (i.Kind == nil || i.SessionId != e.SessionId) {
		return false, ErrInvalidState
	}
	data, err := protojson.Marshal(e)
	if err != nil {
		e.Payload = orig
		return false, err
	}
	payload := e.ProtoReflect()
	field := payload.WhichOneof(payload.Descriptor().Oneofs().ByName("payload"))
	err = t.q.QueryRowContext(t.ctx, `INSERT INTO events(session_id,worker_seq,turn_id,kind,event_json,ts_ms)
		SELECT id,nullif(?2,0),?3,?4,?5,?6 FROM sessions
		WHERE id=?1
		  AND ((?5->>'$.scopeId') != ''
		       OR (?5->>'$.message.role') IS NOT 'MESSAGE_ROLE_USER'
		       OR (?2 > 0 AND (?5->>'$.message.inputId') != ''))
		  AND `+live+`
		  AND (lifecycle != 'closing'
		       OR ?4 IN ('session_exited','worktree_bound','error','turn_lifecycle')
		       OR ((?5->>'$.scopeId') IS NULL
		           AND ?5->>'$.message.role' IN ('MESSAGE_ROLE_USER','MESSAGE_ROLE_ASSISTANT')))
		RETURNING seq`, e.SessionId, e.WorkerSeq, e.TurnId, string(field.Name()), string(data), e.TsUnixMs).Scan(&e.Seq)
	if err == sql.ErrNoRows {
		err = ErrInvalidState
	}
	if err != nil {
		e.Payload = orig
	}
	return err == nil, normalize(err)
}

const eventSelect = `SELECT json_set(event_json,'$.seq',seq,'$.sessionId',session_id,'$.turnId',turn_id,'$.workerSeq',coalesce(worker_seq,0)) FROM events `

func decodeEvent(row scanner) (*pb.SessionEvent, error) {
	b, err := value[[]byte](row)
	if err != nil {
		return nil, err
	}
	e := new(pb.SessionEvent)
	return e, (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(b, e)
}

// Both page directions return chronological rows. An empty session filter reads the global log.
func (r Reader) ListEvents(sessionID string, afterSeq, beforeSeq int64, limit uint32) ([]*pb.SessionEvent, bool, error) {
	query := eventSelect + "WHERE seq>?"
	args := []any{afterSeq}
	if sessionID != "" {
		query += " AND session_id=?"
		args = append(args, sessionID)
	}
	order := " ORDER BY seq"
	if beforeSeq > 0 {
		query += " AND seq<?"
		order += " DESC"
		args = append(args, beforeSeq)
	}
	events, err := list(r, decodeEvent, query+order+" LIMIT ?", append(args, int64(limit)+1)...)
	more := int64(len(events)) > int64(limit)
	events = events[:min(int64(len(events)), int64(limit))]
	if beforeSeq > 0 {
		slices.Reverse(events)
	}
	return events, more, err
}

func (t *Tx) DeleteInteraction(id, request string) error {
	if err := t.change("DELETE FROM pending_interactions WHERE session_id=? AND provider_request_id=?", id, request); err != nil {
		return err
	}
	return t.exec("UPDATE sessions SET updated_at_ms="+now+" WHERE id=?", id)
}

// The cutover creates and seeds memory_export. Opening a hub must never reset it.
func (s *Store) MemoryThrough(ctx context.Context) (int64, error) {
	return value[int64](s.db.QueryRowContext(ctx, "SELECT through_seq FROM memory_export WHERE id=1"))
}

func (s *Store) AdvanceMemory(ctx context.Context, seq int64) error {
	_, err := value[int](s.db.QueryRowContext(ctx, "UPDATE memory_export SET through_seq=? WHERE id=1 RETURNING 1", seq))
	return err
}

func (t *Tx) RecoverDispatched() error {
	return t.exec("UPDATE inputs SET state='unknown',refusal_reason='hub restarted' WHERE state='dispatched'")
}

// A missing row returns the zero value.
func optional[T any](row scanner) (T, error) {
	v, err := value[T](row)
	if err == ErrNotFound {
		err = nil
	}
	return v, err
}

func (t *Tx) DemoteSessionDispatched(sessionID string) error {
	return t.exec(`UPDATE inputs SET state='unknown',refusal_reason='session exited'
		WHERE session_id=?1 AND state='dispatched'`, sessionID)
}

func (t *Tx) DemoteHostDispatched(hostID string) ([]string, error) {
	return list(t.Reader, value[string], `UPDATE inputs SET state='unknown',refusal_reason='worker disconnected'
		WHERE state='dispatched' AND session_id IN (SELECT id FROM sessions WHERE host_id=?1)
		RETURNING session_id`, hostID)
}

func (t *Tx) DemoteInputDispatched(inputID, reason string) (sessionID, hostID string, err error) {
	err = t.q.QueryRowContext(t.ctx, `UPDATE inputs SET state='unknown',
		refusal_reason=CASE WHEN ?2!='' THEN ?2 ELSE refusal_reason END
		WHERE input_id=?1 AND state IN ('dispatched','unknown')
		RETURNING session_id,(SELECT host_id FROM sessions WHERE id=inputs.session_id)`, inputID, truncateUTF8(reason, 64<<10)).
		Scan(&sessionID, &hostID)
	if err == sql.ErrNoRows {
		return "", "", nil
	}
	return sessionID, hostID, normalize(err)
}

func encodeAttachments(attachments []*pb.AttachmentMeta, uploads []*pb.AttachmentUpload) (string, []byte, error) {
	items := make([]string, len(attachments))
	for i, attachment := range attachments {
		data, err := protojson.Marshal(attachment)
		if err != nil {
			return "", nil, err
		}
		items[i] = string(data)
	}
	blob, err := proto.Marshal(&pb.InputPayload{Attachments: uploads})
	return "[" + strings.Join(items, ",") + "]", blob, err
}

func (t *Tx) AdmitQueued(sessionID, inputID, text string, attachments []*pb.AttachmentMeta, uploads []*pb.AttachmentUpload, model string, effort *string) error {
	meta, blob, err := encodeAttachments(attachments, uploads)
	if err != nil {
		return err
	}
	_, err = value[int](t.q.QueryRowContext(t.ctx, `INSERT INTO inputs(session_id,input_id,text,attachments_json,attachments_blob,model,effort,state)
		SELECT ?1,?2,?3,?4,coalesce(?5,X''),?6,?7,'queued'
		WHERE (SELECT count(*) FROM inputs WHERE session_id=?1 AND attachments_blob IS NOT NULL AND state!='dispatched') < 32 RETURNING 1`,
		sessionID, inputID, text, meta, blob, model, effort))
	if err == ErrNotFound {
		return ErrLimitExceeded
	}
	return err
}

// A steer can overtake an older queued input. Only dispatch order reflects worker order.
const nextDispatchSeq = "1+coalesce((SELECT max(dispatch_seq) FROM inputs WHERE session_id=?1),0)"

func (t *Tx) AdmitDispatched(sessionID, inputID, text string, attachments []*pb.AttachmentMeta, uploads []*pb.AttachmentUpload, model string, effort *string, incarnation int64) error {
	meta, blob, err := encodeAttachments(attachments, uploads)
	if err != nil {
		return err
	}
	_, err = value[int](t.q.QueryRowContext(t.ctx, `INSERT INTO inputs(session_id,input_id,text,attachments_json,attachments_blob,model,effort,state,incarnation,dispatch_seq)
		SELECT ?1,?2,?3,?4,iif(client_launch_key IS NULL,coalesce(?5,X''),NULL),?6,?7,'dispatched',?8,`+nextDispatchSeq+`
		FROM sessions WHERE id=?1 AND (client_launch_key IS NOT NULL OR
			(SELECT count(*) FROM inputs WHERE session_id=?1 AND attachments_blob IS NOT NULL) < 33) RETURNING 1`,
		sessionID, inputID, text, meta, blob, model, effort, incarnation))
	if err == ErrNotFound {
		return ErrLimitExceeded
	}
	return err
}

const humanBlob = `CASE WHEN (SELECT client_launch_key FROM sessions WHERE id=inputs.session_id) IS NULL THEN attachments_blob END`

// ClaimNextQueued returns an empty id and nil payload when the queue is empty.
func (t *Tx) ClaimNextQueued(sessionID string, incarnation int64) (inputID string, p *pb.InputPayload, err error) {
	p = new(pb.InputPayload)
	var blob []byte
	err = t.q.QueryRowContext(t.ctx, `SELECT input_id,text,attachments_blob,model,effort FROM inputs
		WHERE session_id=?1 AND state='queued' ORDER BY admit_seq`, sessionID).
		Scan(&inputID, &p.Text, &blob, &p.Model, &p.Effort)
	if err == sql.ErrNoRows {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	if err := (proto.UnmarshalOptions{Merge: true}).Unmarshal(blob, p); err != nil {
		return "", nil, err
	}
	if err := t.exec(`UPDATE inputs SET state='dispatched',incarnation=?2,dispatch_seq=`+nextDispatchSeq+`,
		attachments_blob=`+humanBlob+` WHERE input_id=?3`, sessionID, incarnation, inputID); err != nil {
		return "", nil, err
	}
	return inputID, p, nil
}

func (t *Tx) WithdrawInput(inputID string, jarvis bool) (sessionID string, p *pb.InputPayload, err error) {
	p = new(pb.InputPayload)
	var blob []byte
	var isJarvis bool
	err = t.q.QueryRowContext(t.ctx, `SELECT i.session_id,s.client_launch_key IS NOT NULL,i.text,i.attachments_blob,i.model,i.effort
		FROM inputs i JOIN sessions s ON s.id=i.session_id WHERE i.input_id=?1 AND i.state='queued'`, inputID).
		Scan(&sessionID, &isJarvis, &p.Text, &blob, &p.Model, &p.Effort)
	if err == sql.ErrNoRows {
		return "", nil, ErrInvalidState
	}
	if err != nil {
		return "", nil, err
	}
	if isJarvis != jarvis {
		return "", nil, ErrPermissionDenied
	}
	if err := (proto.UnmarshalOptions{Merge: true}).Unmarshal(blob, p); err != nil {
		return "", nil, err
	}
	if err := t.exec(`UPDATE inputs SET state='withdrawn',attachments_blob=`+humanBlob+` WHERE input_id=?`, inputID); err != nil {
		return "", nil, err
	}
	return sessionID, p, nil
}

const clearPayload = `state=CASE WHEN state='queued' THEN 'withdrawn' ELSE state END,attachments_blob=NULL`

func (t *Tx) DismissInput(inputID string) (string, error) {
	var sid string
	var jarvis bool
	err := t.q.QueryRowContext(t.ctx, `SELECT session_id,client_launch_key IS NOT NULL
		FROM inputs JOIN sessions ON id=session_id WHERE input_id=?`, inputID).Scan(&sid, &jarvis)
	if err != nil {
		return "", normalize(err)
	}
	if jarvis {
		return "", ErrPermissionDenied
	}
	err = t.change(`UPDATE inputs SET `+clearPayload+` WHERE input_id=? AND state IN ('queued','withdrawn','refused','unknown')`, inputID)
	return sid, err
}

func (t *Tx) ClearDescendantInputs(rootID string) ([]string, error) {
	return list(t.Reader, value[string], tree+`UPDATE inputs SET `+clearPayload+`
		WHERE session_id IN tree AND session_id!=?1 AND attachments_blob IS NOT NULL RETURNING session_id`, rootID)
}

func (t *Tx) RefuseUnboundQueued(sessionID, reason string) error {
	return t.exec(`UPDATE inputs SET state='refused',refusal_reason=?2,attachments_blob=`+humanBlob+`
		WHERE session_id=?1 AND state='queued'`, sessionID, truncateUTF8(reason, 64<<10))
}

func (t *Tx) RefuseInputByEvent(sessionID, inputID string, incarnation int64) (bool, error) {
	return optional[bool](t.q.QueryRowContext(t.ctx, `UPDATE inputs SET state='refused',
		refusal_reason=coalesce(nullif(refusal_reason,''),'refused before taken')
		WHERE input_id=?1 AND session_id=?2 AND incarnation=?3 AND state IN ('dispatched','unknown')
		RETURNING 1`, inputID, sessionID, incarnation))
}

// The caller verifies host and boot before commit. A late refusal survives exit,
// but only the current incarnation can trigger a drain.
func (t *Tx) RefuseInputByWorker(inputID, reason string) (sessionID, hostID string, sameInc bool, err error) {
	err = t.q.QueryRowContext(t.ctx, `UPDATE inputs SET state='refused',refusal_reason=?2
		WHERE input_id=?1 AND state IN ('dispatched','unknown')
		RETURNING session_id,(SELECT host_id FROM sessions WHERE id=inputs.session_id),
			NOT EXISTS(SELECT 1 FROM events e WHERE e.session_id=inputs.session_id
				AND e.kind='session_exited' AND e.seq>inputs.incarnation)`, inputID, truncateUTF8(reason, 64<<10)).
		Scan(&sessionID, &hostID, &sameInc)
	if err == sql.ErrNoRows {
		return "", "", false, nil
	}
	return sessionID, hostID, sameInc, normalize(err)
}

func inputState(state string) pb.InputState {
	return pb.InputState(pb.InputState_value["INPUT_STATE_"+strings.ToUpper(state)])
}

func (r Reader) InputState(sessionID, inputID string) (pb.InputState, error) {
	state, err := optional[string](r.q.QueryRowContext(r.ctx,
		"SELECT state FROM inputs WHERE session_id=? AND input_id=?", sessionID, inputID))
	return inputState(state), err
}

func (r Reader) GetInput(sessionID, inputID string, includePayload, jarvis bool) (*pb.GetInputResponse, error) {
	if sessionID == "" && inputID == "" {
		return nil, ErrInvalidState
	}
	res := new(pb.GetInputResponse)
	var isJarvis, hasPayload bool
	var state string
	var blob []byte
	p := new(pb.InputPayload)
	err := r.q.QueryRowContext(r.ctx, `SELECT s.id,s.client_launch_key IS NOT NULL,
		coalesce(i.input_id,''),coalesce(i.state,''),coalesce(i.incarnation,0),coalesce(i.refusal_reason,''),
		?3 AND i.attachments_blob IS NOT NULL,iif(?3,coalesce(i.text,''),''),iif(?3,i.attachments_blob,NULL),
		coalesce(i.model,''),i.effort
		FROM sessions s LEFT JOIN inputs i ON i.session_id=s.id
		WHERE s.id=coalesce(nullif(?1,''),(SELECT session_id FROM inputs WHERE input_id=?2))
			AND (?2='' OR i.input_id=?2)
		ORDER BY i.admit_seq DESC LIMIT 1`, sessionID, inputID, includePayload).
		Scan(&res.SessionId, &isJarvis, &res.InputId, &state, &res.Incarnation, &res.RefusalReason,
			&hasPayload, &p.Text, &blob, &p.Model, &p.Effort)
	if err != nil {
		return nil, normalize(err)
	}
	if isJarvis != jarvis {
		return nil, ErrPermissionDenied
	}
	if res.InputId == "" {
		return nil, ErrNotFound
	}
	res.State = inputState(state)
	if hasPayload {
		if err := (proto.UnmarshalOptions{Merge: true}).Unmarshal(blob, p); err != nil {
			return nil, err
		}
		res.Payload = p
	}
	if res.State == pb.InputState_INPUT_STATE_TAKEN {
		res.TurnId, err = value[string](r.q.QueryRowContext(r.ctx,
			"SELECT turn_id FROM events WHERE session_id=?1 AND event_json->>'$.message.inputId'=?2", res.SessionId, res.InputId))
		if err != nil {
			return nil, err
		}
	}
	return res, nil
}

func (r Reader) PromotableTurn(sessionID string, incarnation int64) (string, error) {
	return value[string](r.q.QueryRowContext(r.ctx, `SELECT coalesce((
		SELECT iif((event_json->>'$.turnLifecycle.stopped') OR (event_json->>'$.turnLifecycle.failed'),'',turn_id)
		FROM events WHERE session_id=?1 AND seq>?2 AND kind='turn_lifecycle'
		ORDER BY seq DESC
	),'')`, sessionID, incarnation))
}

// At idle a successful unsolicited turn cannot unpark an earlier bad end.
// Only a turn with a materialized take can do that.
func (r Reader) QueueParked(sessionID string, incarnation int64) (bool, error) {
	return value[bool](r.q.QueryRowContext(r.ctx, `SELECT (
		SELECT (e.event_json->>'$.turnLifecycle.stopped') OR (e.event_json->>'$.turnLifecycle.failed') AS bad
		FROM events e WHERE e.session_id=?1 AND e.seq>?2 AND e.kind='turn_lifecycle'
		  AND (bad OR EXISTS (
			SELECT 1 FROM events u WHERE u.session_id=e.session_id AND u.seq>?2
			  AND u.turn_id=e.turn_id AND u.event_json->>'$.message.inputId' != ''
		  ))
		ORDER BY e.seq DESC
	) IS TRUE`, sessionID, incarnation))
}

func (r Reader) HasUnresolvedUnknown(sessionID string, incarnation int64) (bool, error) {
	return value[bool](r.q.QueryRowContext(r.ctx, `SELECT (
		SELECT state FROM inputs WHERE session_id=?1 AND incarnation=?2 AND state IN ('taken','unknown')
		ORDER BY dispatch_seq DESC
	) IS 'unknown'`, sessionID, incarnation))
}

func (r Reader) OpeningTurn(sessionID string, incarnation int64, providerRequestID string) (string, error) {
	return value[string](r.q.QueryRowContext(r.ctx, `SELECT turn_id FROM events
		WHERE session_id=?1 AND seq>?2 AND event_json->>'$.interactionOpened.providerRequestId'=?3`,
		sessionID, incarnation, providerRequestID))
}

type TurnCompletion struct {
	OK     bool
	Answer string
}

// TurnResult folds one session's chronological history. Only a matching end
// can establish success, even when the process exited cleanly.
func TurnResult(events []*pb.SessionEvent, incarnation int64, turnID string) *TurnCompletion {
	var lastAnswer string
	var lastErr *pb.ErrorEvent
	var seenUser bool
	finish := func(ok bool, reason string) *TurnCompletion {
		if !ok || lastErr != nil {
			return &TurnCompletion{Answer: cmp.Or(lastErr.GetMessage(), reason, "failed")}
		}
		return &TurnCompletion{OK: true, Answer: lastAnswer}
	}
	for _, e := range events {
		if e.Incarnation != incarnation || e.ScopeId != "" {
			continue
		}
		switch {
		case e.GetSessionExited() != nil:
			return finish(false, cmp.Or(e.GetSessionExited().Reason, "closed before turn completed"))
		case e.GetTurnLifecycle() != nil && !e.GetTurnLifecycle().Started:
			if e.TurnId == turnID {
				tl := e.GetTurnLifecycle()
				if tl.Stopped {
					return finish(false, "stopped")
				}
				if tl.Failed {
					return finish(false, "failed")
				}
				return finish(true, "")
			}
			lastAnswer, lastErr, seenUser = "", nil, false
		case e.WorkerSeq > 0 && e.TurnId == turnID && e.GetError() != nil:
			lastErr = e.GetError()
		case e.WorkerSeq > 0 && e.TurnId == turnID && e.GetMessage().GetRole() == pb.MessageRole_MESSAGE_ROLE_USER:
			if seenUser {
				lastAnswer = ""
			}
			seenUser = true
		case e.GetMessage().GetRole() == pb.MessageRole_MESSAGE_ROLE_ASSISTANT && !e.GetMessage().Partial:
			lastAnswer, lastErr = e.GetMessage().Text, nil
		}
	}
	return nil
}
