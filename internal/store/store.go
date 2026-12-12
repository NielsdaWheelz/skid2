package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

//go:embed schema.sql
var schema string

type domainError string

func (e domainError) Error() string { return string(e) }

const (
	ErrConflict            domainError = "conflict"
	ErrWriterInUse         domainError = "native writer in use"
	ErrIdempotencyConflict domainError = "idempotency key reused"
	ErrNotFound            domainError = "not found"
	ErrHasChildren         domainError = "session has live descendants"
	ErrInvalidState        domainError = "invalid state"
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
		if strings.Contains(e.Error(), "sessions.host_id, sessions.provider, sessions.canonical_home, sessions.native_id") {
			return fmt.Errorf("%w: %w", ErrWriterInUse, err)
		}
		return fmt.Errorf("%w: %w", ErrConflict, err)
	case sqlite3.SQLITE_CONSTRAINT_CHECK, sqlite3.SQLITE_CONSTRAINT_NOTNULL, sqlite3.SQLITE_CONSTRAINT_FOREIGNKEY:
		return fmt.Errorf("%w: %w", ErrInvalidState, err)
	}
	return err
}

type Store struct {
	writer *sql.DB
	reader *sql.DB
	order  sync.Mutex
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
	readerDSN := base + "?" + params.Encode()
	params.Add("_pragma", "journal_mode(WAL)")
	params.Set("_txlock", "immediate")
	w, err := sql.Open("sqlite", base+"?"+params.Encode())
	if err != nil {
		return nil, err
	}
	w.SetMaxOpenConns(1)
	s := &Store{writer: w, reader: w}
	_, err = w.Exec(schema)
	if err == nil && !memory {
		s.reader, err = sql.Open("sqlite", readerDSN)
		if err == nil {
			s.reader.SetMaxOpenConns(4)
		}
	}
	if err != nil {
		_ = w.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error {
	if s.reader == s.writer {
		return s.writer.Close()
	}
	return errors.Join(s.reader.Close(), s.writer.Close())
}

type Reader struct {
	ctx context.Context
	q   interface {
		QueryContext(context.Context, string, ...any) (*sql.Rows, error)
		QueryRowContext(context.Context, string, ...any) *sql.Row
	}
}

type Tx struct {
	Reader
	sql *sql.Tx
}

func (s *Store) Read(ctx context.Context) Reader { return Reader{ctx, s.reader} }

func (s *Store) LatestWorkerBoots() (map[string]string, error) {
	var boots map[string]string
	data, err := value[[]byte](s.reader.QueryRow(`SELECT json_group_object(host_id,boot) FROM (
		SELECT host_id, max(worker_boot_id) AS boot FROM sessions WHERE worker_boot_id!='' GROUP BY host_id)`))
	if err == nil {
		err = json.Unmarshal(data, &boots)
	}
	return boots, err
}

// WriteTx holds the writer lock through fanout. A callback may read committed data,
// but must not start another write. Return any operation error to roll back the unit.
func (s *Store) WriteTx(ctx context.Context, fn func(*Tx) (func(), error)) error {
	s.order.Lock()
	defer s.order.Unlock()
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	after, err := fn(&Tx{Reader{ctx, tx}, tx})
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

func (r Reader) row(query string, args ...any) *sql.Row {
	return r.q.QueryRowContext(r.ctx, query, args...)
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
	return result, rows.Err()
}

func (t *Tx) exec(query string, args ...any) error {
	_, err := t.sql.ExecContext(t.ctx, query, args...)
	return normalize(err)
}

// A guarded write returning no row means its state precondition failed.
func changed[T any](row scanner) (T, error) {
	v, err := value[T](row)
	if err == ErrNotFound {
		err = ErrInvalidState
	}
	return v, err
}

func (t *Tx) change(query string, args ...any) error {
	_, err := changed[int](t.row(query+" RETURNING 1", args...))
	return err
}

const live = "phase NOT IN ('ended','failed')"
const openPhase = live + " AND phase!='closing'"
const tree = `WITH RECURSIVE tree(id) AS (
	SELECT id FROM sessions WHERE id=?1 UNION ALL
	SELECT s.id FROM sessions s JOIN tree ON s.parent_id=tree.id) `
const ancestors = `ancestors(id,depth) AS (
	SELECT id,0 FROM sessions WHERE id=?1 UNION ALL
	SELECT parent_id,depth+1 FROM sessions JOIN ancestors USING(id) WHERE parent_id IS NOT NULL) `
const now = "CAST(round(unixepoch('subsec')*1000) AS INTEGER)"

func provider(p pb.Provider) string {
	return strings.ToLower(strings.TrimPrefix(p.String(), "PROVIDER_"))
}

func phase(p pb.SessionPhase) string {
	return strings.ToLower(strings.TrimPrefix(p.String(), "SESSION_PHASE_"))
}

// protoJSON binds a wire message to a SQLite TEXT parameter.
type protoJSON struct{ proto.Message }

func (p protoJSON) Value() (driver.Value, error) {
	b, err := protojson.Marshal(p.Message)
	return string(b), err
}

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

const sessionSelect = `SELECT json_object('sessionId',id,'parentId',parent_id,'hostId',host_id,
 'provider','PROVIDER_'||upper(provider),'profileKey',profile_key,'nativeId',native_id,'cwd',cwd,'worktreePath',worktree_path,
 'phase','SESSION_PHASE_'||upper(phase),'activeTurnId',active_turn_id,'title',coalesce(nullif(manual_title,''),auto_title),
 'manualTitled',json(iif(manual_title!='','true','false')),'model',model,'effort',effort,'readSeq',read_seq,
 'lastAttentionSeq',last_attention_seq,'unread',json(iif(read_seq<last_attention_seq,'true','false')),
 'exit',json(CASE exit_kind
    WHEN 'code' THEN json_object('code',exit_code)
    WHEN 'signal' THEN json_object('signal',exit_signal)
    WHEN 'unknown' THEN '{"unknown":true}' END),
 'failureCode',nullif(failure_code,''),'failureMessage',failure_message,'createdAtUnixMs',created_at_ms,'updatedAtUnixMs',updated_at_ms,
 'pendingInteractions',json((SELECT json_group_array(json(payload_json) ORDER BY created_at_ms,provider_request_id)
    FROM interactions WHERE session_id=sessions.id AND disposition='pending')))
 FROM sessions WHERE `

func (r Reader) GetSession(id string) (*pb.Session, error) {
	return decode[pb.Session](r.row(sessionSelect+"id=?", id))
}

func (r Reader) GetSessionByTokenHash(hash string) (*pb.Session, error) {
	return decode[pb.Session](r.row(sessionSelect+"caller_tok_sha=?", hash))
}

func (r Reader) ListSessions(includeEnded bool, endedLimit int) ([]*pb.Session, error) {
	return list(r, decode[pb.Session], sessionSelect+live+` OR (? AND id IN (
		SELECT id FROM sessions WHERE phase IN ('ended','failed') ORDER BY updated_at_ms DESC,id LIMIT ?))
		ORDER BY created_at_ms,id`, includeEnded, max(0, endedLimit))
}

func (r Reader) ListNonTerminalByHost(host string) ([]*pb.Session, error) {
	return list(r, decode[pb.Session], sessionSelect+"host_id=? AND "+live+" ORDER BY id", host)
}

func (r Reader) IsStrictDescendant(ancestorID, targetID string) (bool, error) {
	return value[bool](r.row("WITH RECURSIVE "+ancestors+
		"SELECT EXISTS(SELECT 1 FROM ancestors WHERE id=?2 AND depth>0)", targetID, ancestorID))
}

// Depth counts edges from the root. Descendants include live grandchildren below a finished child.
func (r Reader) CountActiveTree(id string) (depth, descendants int, err error) {
	err = r.row(tree+", "+ancestors+`SELECT depth,
		(SELECT count(*) FROM sessions WHERE id IN tree AND id!=?1 AND `+live+`)
		FROM ancestors ORDER BY depth DESC LIMIT 1`, id).Scan(&depth, &descendants)
	return depth, descendants, normalize(err)
}

type NewSession struct {
	*pb.StartSessionRequest
	Provider      pb.Provider
	ID            string
	RequestSHA256 string
	TokenHash     string
	OwnerActor    string
	WorkerBootID  string
	CanonicalHome string
}

func (t *Tx) CreateSession(s NewSession) (*pb.Session, bool, error) {
	var id, hash string
	err := t.row("SELECT id,request_sha256 FROM sessions WHERE idempotency_key=?", s.IdempotencyKey).Scan(&id, &hash)
	if err == nil && hash != s.RequestSHA256 {
		return nil, false, ErrIdempotencyConflict
	}
	created := errors.Is(err, sql.ErrNoRows)
	if created {
		id = s.ID
		err = t.change(`INSERT INTO sessions(id,idempotency_key,request_sha256,parent_id,owner_actor,
			host_id,worker_boot_id,caller_tok_sha,provider,profile_key,canonical_home,native_id,cwd,
			phase,manual_title,model,effort,created_at_ms,updated_at_ms)
			SELECT ?1,?2,?3,nullif(?4,''),?5,?6,?7,?8,?9,?10,?11,?12,?13,'starting',?14,?15,?16,?17,?17
			WHERE ?4='' OR EXISTS(SELECT 1 FROM sessions WHERE id=?4 AND `+openPhase+")",
			id, s.IdempotencyKey, s.RequestSHA256, s.ParentId, s.OwnerActor, s.HostId, s.WorkerBootID,
			s.TokenHash, provider(s.Provider), s.ProfileKey, s.CanonicalHome, s.ResumeNativeId, s.Cwd,
			s.ManualTitle, s.Model, s.Effort, time.Now().UnixMilli())
	}
	if err != nil {
		return nil, false, err
	}
	session, err := t.GetSession(id)
	return session, created && err == nil, err
}

func (t *Tx) BindNativeID(id, native string) error {
	return t.change(`UPDATE sessions SET native_id=?2,updated_at_ms=`+now+`
		WHERE id=?1 AND `+openPhase+` AND ?2!='' AND native_id IN ('',?2)`, id, native)
}

func (t *Tx) BindWorktree(id, path string) error {
	return t.change("UPDATE sessions SET worktree_path=?,updated_at_ms="+now+" WHERE id=? AND "+openPhase, path, id)
}

func (t *Tx) UpdatePID(id string, pid int64) error {
	return t.change("UPDATE sessions SET pid=?,updated_at_ms="+now+" WHERE id=? AND "+live, pid, id)
}

func (t *Tx) UpdatePhaseAndTurn(id string, p pb.SessionPhase, turn string) error {
	return t.change(`UPDATE sessions SET phase=?1,active_turn_id=?2,updated_at_ms=`+now+`
		WHERE id=?3 AND `+openPhase+` AND ?1 IN ('starting','idle','working','awaiting_interaction')`, phase(p), turn, id)
}

func (t *Tx) SetAutoTitle(id, title string) error {
	return t.change("UPDATE sessions SET auto_title=?,updated_at_ms="+now+" WHERE id=? AND "+openPhase, title, id)
}

func (t *Tx) SetManualTitle(id, manual string) (title string, manualTitled bool, err error) {
	err = t.row(`UPDATE sessions SET manual_title=?1,updated_at_ms=?2 WHERE id=?3
		RETURNING coalesce(nullif(manual_title,''),auto_title), manual_title!=''`,
		manual, time.Now().UnixMilli(), id).Scan(&title, &manualTitled)
	return title, manualTitled, normalize(err)
}

func (t *Tx) MarkRead(id string, through int64) (readSeq int64, unread bool, err error) {
	err = t.row(`UPDATE sessions SET read_seq=max(read_seq,min(?,(SELECT coalesce(max(seq),0) FROM events)))
		WHERE id=? RETURNING read_seq, read_seq < last_attention_seq`, through, id).Scan(&readSeq, &unread)
	return readSeq, unread, normalize(err)
}

func (t *Tx) FenceSubtreeClosing(id string, includeChildren bool) ([]string, error) {
	_, children, err := t.CountActiveTree(id)
	if err != nil {
		return nil, err
	}
	if !includeChildren && children > 0 {
		return nil, ErrHasChildren
	}
	return list(t.Reader, value[string], tree+`UPDATE sessions SET phase='closing',active_turn_id='',updated_at_ms=`+now+`
		WHERE id IN tree AND `+live+" RETURNING id", id)
}

func (t *Tx) FinishSession(id string, p pb.SessionPhase, exit *pb.ExitDisposition, code pb.RefusalCode, message string) error {
	kind := oneofName(exit.ProtoReflect(), "kind")
	err := t.change(`UPDATE sessions SET phase=?1,active_turn_id='',exit_kind=nullif(?2,''),
		exit_code=iif(?2='code',?3,NULL),exit_signal=iif(?2='signal',?4,NULL),
		failure_code=iif(?5=0,'',?6),failure_message=?7,updated_at_ms=`+now+`
		WHERE id=?8 AND `+live+` AND ?1 IN ('ended','failed')`,
		phase(p), kind, exit.GetCode(), exit.GetSignal(), code, code.String(), message, id)
	if err != nil {
		return err
	}
	return t.exec(`UPDATE interactions SET disposition='cancelled',resolved_at_ms=`+now+`
		WHERE session_id=? AND disposition='pending'`, id)
}
