package store

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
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
	ErrTreeLimit     = errors.New("session tree limit reached")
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
		return fmt.Errorf("%w: %w", ErrConflict, err)
	case sqlite3.SQLITE_CONSTRAINT_CHECK, sqlite3.SQLITE_CONSTRAINT_NOTNULL, sqlite3.SQLITE_CONSTRAINT_FOREIGNKEY, sqlite3.SQLITE_CONSTRAINT_TRIGGER:
		return fmt.Errorf("%w: %w", ErrInvalidState, err)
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
	if _, err = db.Exec(schema); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

type reader struct {
	ctx context.Context
	q   interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
		QueryContext(context.Context, string, ...any) (*sql.Rows, error)
		QueryRowContext(context.Context, string, ...any) *sql.Row
	}
}

type Tx struct{ reader }

func (s *Store) Read(ctx context.Context) reader { return reader{ctx, s.db} }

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
	after, err := fn(&Tx{reader{ctx, tx}})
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

func list[T any](r reader, scan func(scanner) (T, error), query string, args ...any) ([]T, error) {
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

// A JSON column containing a protobuf message, including its oneof fields.
func decode[P any, M interface {
	*P
	proto.Message
}](row scanner) (M, error) {
	b, err := value[[]byte](row)
	if err != nil {
		return nil, err
	}
	out := M(new(P))
	return out, protojson.Unmarshal(b, out)
}

// Both sessions and the original snapshot view expose the conversation as id.
const incarnation = `coalesce((SELECT max(seq) FROM events WHERE session_id=id AND kind='session_exited'),0)`
const sessionSelect = "SELECT json_set(snapshot,'$.incarnation'," + incarnation + ") FROM session_snapshots WHERE "

func (r reader) GetSession(id string) (*pb.Session, error) {
	return decode[pb.Session](r.q.QueryRowContext(r.ctx, sessionSelect+"id=?", id))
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

func (r reader) ListSessions(includeEnded bool, endedLimit int) ([]*pb.Session, error) {
	return list(r, decode[pb.Session], sessionSelect+live+` OR (? AND id IN (
		SELECT id FROM sessions WHERE lifecycle IN ('ended','failed') ORDER BY updated_at_ms DESC,id LIMIT ?))
		ORDER BY created_at_ms,id`, includeEnded, max(0, endedLimit))
}

func (r reader) ListNonTerminalByHost(host string) ([]*pb.Session, error) {
	return list(r, decode[pb.Session], sessionSelect+"host_id=? AND "+live+" ORDER BY id", host)
}

// A wake may pass through dormant ancestors, but never a closing subtree.
func (r reader) checkTree(parent string, wake bool) error {
	var open, fits bool
	err := r.q.QueryRowContext(r.ctx, `WITH RECURSIVE ancestors(id,parent_id,depth) AS (
		SELECT id,parent_id,0 FROM sessions WHERE id=?1 UNION ALL
		SELECT s.id,s.parent_id,a.depth+1 FROM sessions s JOIN ancestors a ON s.id=a.parent_id),
	root AS (SELECT id,depth FROM ancestors WHERE parent_id IS NULL),
	tree(id) AS (SELECT id FROM root UNION ALL SELECT s.id FROM sessions s JOIN tree ON s.parent_id=tree.id)
	SELECT NOT EXISTS (SELECT 1 FROM sessions WHERE id IN (SELECT id FROM ancestors) AND lifecycle='closing')
		AND (?2 OR (SELECT `+openPhase+` FROM sessions WHERE id=?1)),
		depth<4 AND (SELECT count(*) FROM sessions WHERE id IN tree AND id!=root.id AND `+live+`)<16 FROM root`, parent, wake).Scan(&open, &fits)
	switch {
	case err != nil:
		return normalize(err)
	case !open:
		return ErrSessionClosed
	case !fits:
		return ErrTreeLimit
	}
	return nil
}

func (t *Tx) CreateSession(id string, q *pb.StartSessionRequest, provider pb.Provider, autoTitle string) error {
	if q.ParentId != "" {
		if err := t.checkTree(q.ParentId, false); err != nil {
			return err
		}
	}
	return t.exec(`INSERT INTO sessions(id,parent_id,host_id,provider,profile_key,cwd,
		lifecycle,auto_title,manual_title,model,effort,created_at_ms,updated_at_ms)
		VALUES (?1,nullif(?2,''),?3,?4,?5,?6,'starting',?7,?8,iif(?9='default','',?9),?10,`+now+","+now+")",
		id, q.ParentId, q.HostId, strings.ToLower(strings.TrimPrefix(provider.String(), "PROVIDER_")), q.ProfileKey, q.Cwd,
		autoTitle, q.ManualTitle, q.Model, q.Effort)
}

// ReopenSession consumes a snapshot from this transaction and returns the worker's sequence base.
func (t *Tx) ReopenSession(s *pb.Session) (int64, error) {
	if s.ParentId != "" {
		if err := t.checkTree(s.ParentId, true); err != nil {
			return 0, err
		}
	}
	base, err := value[int64](t.q.QueryRowContext(t.ctx, `UPDATE sessions SET lifecycle='starting',end_reason='',updated_at_ms=`+now+`
		WHERE id=?1 AND lifecycle IN ('ended','failed') AND native_id!='' AND `+incarnation+`=?2
		RETURNING (SELECT coalesce(max(worker_seq),0) FROM events WHERE session_id=?1)`, s.SessionId, s.Incarnation))
	if err == ErrNotFound {
		return 0, ErrInvalidState
	}
	return base, err
}

// Only open sessions accept these updates. On a failed guard, distinguish a missing row from a closed session.
func (t *Tx) updateSession(id, assignment string, args ...any) (*pb.Session, error) {
	query := "UPDATE sessions SET " + assignment + ",updated_at_ms=" + now + " WHERE id=?1 AND " + openPhase + " RETURNING (" + sessionSelect + "id=?1)"
	s, err := decode[pb.Session](t.q.QueryRowContext(t.ctx, query, append([]any{id}, args...)...))
	if err == ErrNotFound {
		return OpenOnly(t.GetSession(id))
	}
	return s, err
}

func (t *Tx) Activate(id string, reconnect bool) (*pb.Session, error) {
	return t.updateSession(id, "lifecycle='active',active_turn=iif(?2,'',active_turn)", reconnect)
}

func (t *Tx) UpdateModelEffort(id, model, effort string) error {
	return t.change(`UPDATE sessions SET model=iif(?2='default','',coalesce(nullif(?2,''),model)),effort=coalesce(nullif(?3,''),effort),
		updated_at_ms=`+now+" WHERE id=?1 AND "+openPhase, id, model, effort)
}

func (t *Tx) SetManualTitle(id, manual string) (*pb.Session, error) {
	return t.updateSession(id, "manual_title=?2", manual)
}

func (t *Tx) MarkRead(id string, through int64) (readSeq int64, unread bool, err error) {
	err = t.q.QueryRowContext(t.ctx, `UPDATE sessions SET read_seq=max(read_seq,min(?,(SELECT coalesce(max(seq),0) FROM events)))
		WHERE id=?2 RETURNING read_seq,(SELECT unread FROM session_snapshots WHERE id=?2)`, through, id).Scan(&readSeq, &unread)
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
	return list(t.reader, value[string], tree+`UPDATE sessions SET lifecycle='closing',updated_at_ms=`+now+`
		WHERE id IN tree AND `+live+" RETURNING id", id)
}

func (t *Tx) FinishSession(id string, p pb.SessionPhase, reason string) error {
	return t.change(`UPDATE sessions SET lifecycle=?1,active_turn='',end_reason=?2,updated_at_ms=`+now+`
		WHERE id=?3 AND `+live+` AND ?1 IN ('ended','failed')`, strings.ToLower(strings.TrimPrefix(p.String(), "SESSION_PHASE_")), reason, id)
}

func (r reader) LatestSeq() (int64, error) {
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
	err = t.q.QueryRowContext(t.ctx, `INSERT INTO events(session_id,worker_seq,turn_id,item_id,kind,event_json,ts_ms)
		SELECT id,nullif(?2,0),iif(?2=0 AND ?5='interaction_resolved',active_turn,?3),?4,?5,?6,?7 FROM sessions
		WHERE id=?1 AND ((?5 IN ('session_exited','native_id_bound','worktree_bound') AND `+live+`) OR (`+openPhase+`)) RETURNING seq,turn_id`,
		e.SessionId, e.WorkerSeq, e.TurnId, e.ItemId, string(field.Name()), string(data), e.TsUnixMs).Scan(&e.Seq, &e.TurnId)
	if err == sql.ErrNoRows {
		err = ErrInvalidState
	}
	return err == nil, normalize(err)
}

// Both page directions return chronological rows. An empty session filter reads the global log.
func (r reader) ListEvents(sessionID string, afterSeq, beforeSeq int64, limit uint32) ([]*pb.SessionEvent, bool, error) {
	query := `SELECT json_set(event_json,'$.seq',seq,'$.turnId',turn_id) FROM events WHERE seq>?`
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
	events, err := list(r, decode[pb.SessionEvent], query+order+" LIMIT ?", append(args, int64(limit)+1)...)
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

func (t *Tx) EnqueueReport(id, body string) error {
	return t.exec("INSERT INTO pending_reports(to_session_id,body_text) VALUES(?,?)", id, body)
}

func (t *Tx) TakePendingReports(id string) ([]string, error) {
	reports, err := list(t.reader, value[string], "SELECT body_text FROM pending_reports WHERE to_session_id=? ORDER BY id", id)
	if err == nil && len(reports) > 0 {
		err = t.exec("DELETE FROM pending_reports WHERE to_session_id=?", id)
	}
	return reports, err
}
