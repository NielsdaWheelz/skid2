package store

import (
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
	"google.golang.org/protobuf/encoding/protojson"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

//go:embed schema.sql
var schema string

var (
	ErrConflict      = errors.New("conflict")
	ErrNotFound      = errors.New("not found")
	ErrHasChildren   = errors.New("session has live descendants")
	ErrInvalidState  = errors.New("invalid state")
	ErrSessionClosed = errors.New("session closed")
	ErrSessionEnded  = errors.New("session ended")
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
		count(*) FILTER (WHERE type='table' AND name NOT IN ('memory_export','memory_export_quarantine'))=4 AND
		count(*) FILTER (WHERE strict AND name IN ('sessions','events','pending_interactions',
			iif(user_version>=2,'active_scopes','pending_reports')))=4
		FROM pragma_user_version LEFT JOIN pragma_table_list ON schema='main' AND name NOT GLOB 'sqlite_*'`).Scan(&version, &objects, &valid)
	if err != nil {
		return err
	}
	fresh := version == 0 && objects == 0
	if version < 0 || version > 4 || (!fresh && !valid) {
		return errors.New("incompatible skid database")
	}
	if !fresh {
		probe := `SELECT s.id,s.parent_id,s.host_id,s.provider,s.profile_key,s.native_id,s.cwd,s.worktree_path,
			s.lifecycle,s.active_turn,s.auto_title,s.manual_title,s.model,s.effort,s.read_seq,s.end_reason,s.created_at_ms,s.updated_at_ms,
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
		if _, err := db.Exec(probe); err != nil {
			return err
		}
	}
	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil || version == 4 {
		return err
	}
	tx, err := db.Begin() // _txlock=immediate
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	ddl := schema
	if !fresh {
		ddl = ""
		if version == 0 {
			ddl += upgradeV0
		}
		tables, rest, _ := strings.Cut(schema, "-- migrate: restore events")
		projections, snapshots, _ := strings.Cut(rest, "-- migrate: launch keys")
		if version < 2 {
			ddl += `DROP TRIGGER IF EXISTS clear_finished_requests;
			DROP TABLE pending_reports;
			ALTER TABLE events RENAME TO old_events;` + tables + `
			INSERT INTO events SELECT seq,session_id,worker_seq,turn_id,kind,event_json,ts_ms FROM old_events;
			DROP TABLE old_events;` + projections + `
			UPDATE sessions SET attention_seq = coalesce((SELECT max(seq) FROM events WHERE session_id=sessions.id
				AND coalesce(event_json->>'$.scopeId','')='' AND (kind IN ('interaction_opened','error')
				OR (kind='session_exited' AND NOT coalesce(event_json->>'$.sessionExited.ok',0)))),0)
			WHERE parent_id IS NOT NULL;`
		} else {
			ddl += `DROP TRIGGER IF EXISTS apply_worker_metadata;
			DROP TRIGGER IF EXISTS apply_session_metrics;` + projections
		}
		if version < 3 {
			ddl = "DROP VIEW IF EXISTS session_snapshots;" + ddl + "ALTER TABLE sessions ADD COLUMN client_launch_key TEXT;"
		}
		ddl += snapshots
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
	attention_seq = coalesce((SELECT max(e.seq) FROM events e WHERE e.session_id=sessions.id
		AND coalesce(e.event_json->>'$.scopeId','')='' AND (
		e.kind IN ('interaction_opened','error','session_exited') OR
		(e.worker_seq IS NOT NULL AND e.kind='turn_lifecycle' AND e.turn_id!=''
		 AND NOT coalesce(e.event_json->>'$.turnLifecycle.started',0)
		 AND (SELECT s.kind='turn_lifecycle' AND s.turn_id=e.turn_id AND coalesce(s.event_json->>'$.turnLifecycle.started',0)
		      FROM events s WHERE s.session_id=e.session_id AND s.seq<e.seq AND (
		          s.kind='session_exited' OR
		          (s.worker_seq IS NOT NULL AND s.kind='turn_lifecycle' AND s.turn_id!=''
		           AND coalesce(s.event_json->>'$.scopeId','')=''
		           AND (coalesce(s.event_json->>'$.turnLifecycle.started',0) OR s.turn_id=e.turn_id)))
		      ORDER BY s.seq DESC LIMIT 1)))),0),
	context_used = max(0,coalesce((SELECT CAST(event_json->>'$.usageUpdated.contextUsed' AS INTEGER)` + usageWindow + `),0)),
	context_size = max(0,coalesce((SELECT CAST(event_json->>'$.usageUpdated.contextSize' AS INTEGER)` + usageWindow + `),0));
UPDATE sessions SET active_turn_started_ms = max(0,coalesce((SELECT ts_ms FROM events
	WHERE session_id=sessions.id AND kind='turn_lifecycle' AND turn_id=sessions.active_turn
	AND seq > ` + incarnation + ` AND event_json->>'$.turnLifecycle.started'
	ORDER BY seq DESC LIMIT 1),0)) WHERE active_turn != '';`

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
		SELECT id FROM sessions WHERE `+live+` OR (? AND id IN (
			SELECT id FROM sessions WHERE lifecycle IN ('ended','failed') ORDER BY updated_at_ms DESC,id LIMIT ?))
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

func (t *Tx) CreateSession(id string, q *pb.StartSessionRequest, provider pb.Provider, autoTitle string) error {
	if q.ParentId != "" {
		if err := t.checkTree(q.ParentId, false); err != nil {
			return err
		}
	}
	return t.exec(`INSERT INTO sessions(id,parent_id,host_id,provider,profile_key,cwd,
		lifecycle,auto_title,manual_title,model,effort,client_launch_key,created_at_ms,updated_at_ms)
		VALUES (?1,nullif(?2,''),?3,?4,?5,?6,'starting',?7,?8,?9,?10,nullif(?11,''),`+now+","+now+")",
		id, q.ParentId, q.HostId, strings.ToLower(strings.TrimPrefix(provider.String(), "PROVIDER_")), q.ProfileKey, q.Cwd,
		autoTitle, q.ManualTitle, q.Model, q.Effort, q.ClientLaunchKey)
}

const maxWorkerSeq = "SELECT coalesce(max(worker_seq),0) FROM events WHERE session_id=?1"

func (t *Tx) MaxWorkerSeq(id string) (int64, error) {
	return value[int64](t.q.QueryRowContext(t.ctx, maxWorkerSeq, id))
}

// ReopenSession consumes a snapshot from this transaction and returns the worker's sequence base.
func (t *Tx) ReopenSession(s *pb.Session) (int64, error) {
	if s.ParentId != "" {
		if err := t.checkTree(s.ParentId, true); err != nil {
			return 0, err
		}
	}
	base, err := value[int64](t.q.QueryRowContext(t.ctx, `UPDATE sessions SET lifecycle='starting',end_reason='',context_used=0,context_size=0,updated_at_ms=`+now+`
		WHERE id=?1 AND lifecycle IN ('ended','failed') AND native_id!='' AND `+incarnation+`=?2
		RETURNING (`+maxWorkerSeq+`)`, s.SessionId, s.Incarnation))
	if err == ErrNotFound {
		return 0, ErrInvalidState
	}
	return base, err
}

// Only open sessions accept these updates. On a failed guard, distinguish a missing row from a closed session.
func (t *Tx) updateSession(id, assignment string, args ...any) (*pb.Session, error) {
	query := "UPDATE sessions SET " + assignment + ",updated_at_ms=" + now + " WHERE id=?1 AND " + openPhase + " RETURNING (" + sessionSelect + "id=?1)"
	s, err := decodeSession(t.q.QueryRowContext(t.ctx, query, append([]any{id}, args...)...))
	if err == ErrNotFound {
		return OpenOnly(t.GetSession(id))
	}
	return s, err
}

func (t *Tx) Activate(id string) (*pb.Session, error) {
	return t.updateSession(id, "lifecycle='active'")
}

func (t *Tx) UpdateModelEffort(id, model string, effort *string) (bool, error) {
	const query = `UPDATE sessions SET
		model=coalesce(nullif(?2,''),model),
		effort=coalesce(?3,iif(?2 IN ('',model),effort,'')),
		updated_at_ms=` + now + `
	WHERE id=?1 AND ` + openPhase + `
		AND ((?2 != '' AND ?2 != model) OR coalesce(?3,iif(?2 IN ('',model),effort,'')) != effort)
	RETURNING 1`
	_, err := value[int](t.q.QueryRowContext(t.ctx, query, id, model, effort))
	if err == ErrNotFound {
		return false, nil
	}
	return err == nil, err
}

func (t *Tx) SetManualTitle(id, manual string) (*pb.Session, error) {
	return t.updateSession(id, "manual_title=?2", manual)
}

func (t *Tx) MarkRead(id string, through int64) (readSeq int64, unread bool, err error) {
	err = t.q.QueryRowContext(t.ctx, `UPDATE sessions SET read_seq=max(read_seq,min(?,(SELECT coalesce(max(seq),0) FROM events)))
		WHERE id=?2 RETURNING read_seq,read_seq < attention_seq`, through, id).Scan(&readSeq, &unread)
	return readSeq, unread, normalize(err)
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

func (t *Tx) FinishSession(id string, p pb.SessionPhase, reason string) error {
	return t.change(`UPDATE sessions SET lifecycle=?1,active_turn='',active_turn_started_ms=0,end_reason=?2,updated_at_ms=`+now+`
		WHERE id=?3 AND `+live+` AND ?1 IN ('ended','failed')`, strings.ToLower(strings.TrimPrefix(p.String(), "SESSION_PHASE_")), reason, id)
}

func (r Reader) LatestSeq() (int64, error) {
	return value[int64](r.q.QueryRowContext(r.ctx, "SELECT coalesce(max(seq),0) FROM events"))
}

// AppendEvent fills in the ledger sequence. A replay gets the original sequence.
func (t *Tx) AppendEvent(e *pb.SessionEvent) (bool, error) {
	if e.GetPayload() == nil || e.GetMessage().GetPartial() || e.GetWorkerSeq() < 0 {
		return false, ErrInvalidState
	}
	if e.GetWorkerSeq() > 0 {
		err := t.q.QueryRowContext(t.ctx, "SELECT seq FROM events WHERE session_id=? AND worker_seq=?", e.SessionId, e.WorkerSeq).Scan(&e.Seq)
		if err != sql.ErrNoRows {
			return false, normalize(err)
		}
	}
	if i := e.GetInteractionOpened(); i != nil && (i.Kind == nil || i.SessionId != e.SessionId) {
		return false, ErrInvalidState
	}
	data, err := protojson.Marshal(e)
	if err != nil {
		return false, err
	}
	payload := e.ProtoReflect()
	field := payload.WhichOneof(payload.Descriptor().Oneofs().ByName("payload"))
	err = t.q.QueryRowContext(t.ctx, `INSERT INTO events(session_id,worker_seq,turn_id,kind,event_json,ts_ms)
		SELECT id,nullif(?2,0),iif(?2=0 AND ?4='interaction_resolved',active_turn,?3),?4,?5,?6 FROM sessions
		WHERE id=?1 AND (?7 OR (?4 IN ('session_exited','native_id_bound','worktree_bound') AND `+live+`) OR (`+openPhase+`)) RETURNING seq,turn_id`,
		e.SessionId, e.WorkerSeq, e.TurnId, string(field.Name()), string(data), e.TsUnixMs,
		e.GetMessage().GetRole() == pb.MessageRole_MESSAGE_ROLE_USER).Scan(&e.Seq, &e.TurnId)
	if err == sql.ErrNoRows {
		err = ErrInvalidState
	}
	return err == nil, normalize(err)
}

const eventSelect = `SELECT json_set(event_json,'$.seq',seq,'$.sessionId',session_id,'$.turnId',turn_id) FROM events `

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

func (s *Store) QuarantineMemory(ctx context.Context, seq int64, status int, body string) error {
	return s.WriteTx(ctx, func(tx *Tx) (func(), error) {
		if err := tx.exec(`CREATE TABLE IF NOT EXISTS memory_export_quarantine (
			seq INTEGER PRIMARY KEY, status INTEGER NOT NULL, body TEXT NOT NULL
		) STRICT`); err != nil {
			return nil, err
		}
		if err := tx.exec(`INSERT OR REPLACE INTO memory_export_quarantine(seq,status,body)
			VALUES(?,?,?)`, seq, status, body); err != nil {
			return nil, err
		}
		return nil, tx.change("UPDATE memory_export SET through_seq=? WHERE id=1", seq)
	})
}

func (r Reader) QuarantinedMemory(seq int64) (*pb.SessionEvent, error) {
	return decodeEvent(r.q.QueryRowContext(r.ctx, eventSelect+
		`JOIN memory_export_quarantine USING(seq) WHERE seq=?`, seq))
}

func (s *Store) ClearMemoryQuarantine(ctx context.Context, seq int64) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM memory_export_quarantine WHERE seq=?", seq)
	return err
}
