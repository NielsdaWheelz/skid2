// Package store reduces each report and its evidence in one immediate
// transaction. Publication and all transport state belong to the hub.
package store

import (
	"cmp"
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
	"time"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	"github.com/NielsdaWheelz/skid2/internal/wire"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

//go:embed schema.sql
var schema string

var (
	ErrNotFound = errors.New("not found")
	ErrOwner    = errors.New("session owner mismatch")
	ErrBusy     = errors.New("session busy or not bound")
	ErrClosing  = errors.New("session closing")
	ErrEnded    = errors.New("session ended")
	ErrChildren = errors.New("session has live descendants")
	ErrConflict = errors.New("native_id conflict")
	ErrInvalid  = errors.New("invalid argument")
	ErrPending  = errors.New("interaction not pending")
)

type Store struct{ db *sql.DB }
type Tx struct{ *sql.Tx }

func mandatoryPragmas() url.Values {
	return url.Values{"_pragma": {"foreign_keys(1)", "busy_timeout(5000)"}, "_txlock": {"immediate"}}
}

func openPath(path string, mkdir bool) (*sql.DB, error) {
	abs, err := filepath.Abs(path)
	if err == nil && mkdir {
		err = os.MkdirAll(filepath.Dir(abs), 0700)
	}
	if err != nil {
		return nil, err
	}
	return sql.Open("sqlite", (&url.URL{Scheme: "file", Path: abs, RawQuery: mandatoryPragmas().Encode()}).String())
}

func connectDB(path string) (*sql.DB, error) {
	base, raw, hasQuery := strings.Cut(path, "?")
	if path == "" || base == ":memory:" && hasQuery {
		return nil, ErrInvalid
	}
	if path != ":memory:" && !strings.HasPrefix(path, "file:") {
		return openPath(path, true)
	}
	control := func(r rune) bool { return r < 0x20 || r == 0x7f }
	params, err := url.ParseQuery(raw)
	if err != nil || strings.Contains(path, "#") || strings.ContainsFunc(path, control) {
		return nil, ErrInvalid
	}
	// Only exact decoded keys and values survive. Never pass caller escapes to SQLite.
	clean := mandatoryPragmas()
	allowed := map[string][]string{"mode": {"rw", "rwc", "memory"}, "cache": {"private", "shared"}}
	for k, vals := range params {
		if len(vals) != 1 || !slices.Contains(allowed[k], vals[0]) {
			return nil, ErrInvalid
		}
		clean.Set(k, vals[0])
	}
	dsn := url.URL{Scheme: "file", Opaque: ":memory:", RawQuery: clean.Encode()}
	if base != ":memory:" && base != "file::memory:" {
		u, err := url.Parse(base)
		if err != nil || u.Scheme != "file" || u.Opaque != "" || u.User != nil || u.Fragment != "" ||
			u.Host != "" && u.Host != "localhost" || !strings.HasPrefix(u.Path, "/") || u.Path == "/" || strings.ContainsFunc(u.Path, control) {
			return nil, ErrInvalid
		}
		dsn.Opaque, dsn.Path = "", u.Path
	}
	db, err := sql.Open("sqlite", dsn.String())
	if err == nil && (dsn.Opaque == ":memory:" || clean.Get("mode") == "memory") {
		db.SetMaxOpenConns(1)
	}
	return db, err
}

func Open(path string) (*Store, error) {
	db, err := connectDB(path)
	if err != nil {
		return nil, err
	}
	s := &Store{db}
	err = s.WriteTx(context.Background(), func(t *Tx) error {
		if scalar[int](t, "PRAGMA user_version") == 0 && scalar[int](t, "SELECT count(*) FROM sqlite_schema") == 0 {
			t.exec(schema)
		}
		return t.verify()
	})
	if err == nil {
		_, err = db.Exec("PRAGMA journal_mode=WAL")
	}
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (t *Tx) verify() error {
	if scalar[int](t, "PRAGMA user_version") != 8 {
		return errors.New("expected skid v8 database, run migrate-v8 offline")
	}
	// Compare table and column definitions against the embedded DDL itself.
	n := 0
	t.each("SELECT sql FROM sqlite_schema WHERE name NOT GLOB 'sqlite_*'", nil, func(r *sql.Rows) {
		var ddl string
		check(r.Scan(&ddl))
		if !strings.Contains(schema, ddl+";") {
			check(fmt.Errorf("unexpected v8 definition %s", ddl))
		}
		n++
	})
	if n != 9 || scalar[int](t, "SELECT count(*) FROM memory_export WHERE id=1") != 1 {
		return errors.New("incomplete v8 database")
	}
	return nil
}

func (s *Store) Close() error { return s.db.Close() }

// SQL and codec failures abort the whole callback, including errors mid-scan.
// Only this private exception is converted to an error at the transaction edge.
type abort struct{ err error }

func check(err error) {
	if err != nil {
		panic(abort{err})
	}
}
func must[T any](v T, err error) T { check(err); return v }
func (s *Store) transaction(ctx context.Context, read bool, fn func(*Tx) error) (err error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: read})
	if err != nil {
		return err
	}
	defer func() {
		_ = tx.Rollback()
		if p := recover(); p != nil {
			if a, ok := p.(abort); ok {
				err = a.err
			} else {
				panic(p)
			}
		}
	}()
	if err = fn(&Tx{tx}); err != nil || read {
		return err
	}
	return tx.Commit()
}
func (s *Store) ReadTx(ctx context.Context, fn func(*Tx) error) error {
	return s.transaction(ctx, true, fn)
}
func (s *Store) WriteTx(ctx context.Context, fn func(*Tx) error) error {
	return s.transaction(ctx, false, fn)
}

func (t *Tx) exec(q string, args ...any) int64 { return must(must(t.Exec(q, args...)).RowsAffected()) }
func scalar[T any](t *Tx, q string, args ...any) T {
	var v T
	check(t.QueryRow(q, args...).Scan(&v))
	return v
}
func (t *Tx) each(q string, args []any, fn func(*sql.Rows)) {
	rows := must(t.Query(q, args...))
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		fn(rows)
	}
	check(rows.Err())
}

func (s *Store) MemoryThrough(ctx context.Context) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, "SELECT through_seq FROM memory_export WHERE id=1").Scan(&n)
	return n, err
}
func (s *Store) AdvanceMemory(ctx context.Context, seq int64) error {
	return s.db.QueryRowContext(ctx, "UPDATE memory_export SET through_seq=? WHERE id=1 RETURNING through_seq", seq).Scan(&seq)
}

const (
	Active  = pb.Lifecycle_LIFECYCLE_ACTIVE
	Closing = pb.Lifecycle_LIFECYCLE_CLOSING
	Ended   = pb.Lifecycle_LIFECYCLE_ENDED
	Failed  = pb.Lifecycle_LIFECYCLE_FAILED
	live    = "lifecycle NOT IN ('ended','failed')"
	tree    = `WITH RECURSIVE tree(id) AS (SELECT ? UNION ALL SELECT s.id FROM sessions s JOIN tree ON s.parent_id=tree.id) `
)

func (t *Tx) CurrentRun(id string) int64 {
	return scalar[int64](t, `SELECT coalesce((SELECT CASE WHEN kind='session_exited' THEN seq ELSE run END
 FROM events WHERE session_id=? ORDER BY seq DESC LIMIT 1),0)`, id)
}
func (t *Tx) MaxWorkerSeq(id string, run int64) int64 {
	return scalar[int64](t, "SELECT coalesce(max(worker_seq),0) FROM events WHERE session_id=? AND run=?", id, run)
}
func (t *Tx) LatestSeq() int64 { return scalar[int64](t, "SELECT coalesce(max(seq),0) FROM events") }

func (t *Tx) Session(id string) *pb.Session {
	s := new(pb.Session)
	var provider, life string
	err := t.QueryRow(`SELECT id,ifnull(parent_id,''),ifnull(launch_key,''),host_id,provider,profile_key,
 ifnull(native_id,''),cwd,lifecycle,ifnull(active_turn_id,''),model,effort,coalesce(manual_title,auto_title),
 context_used,context_size,attention_seq,ack_seq,created_ms,updated_ms FROM sessions WHERE id=?`, id).
		Scan(&s.SessionId, &s.ParentId, &s.LaunchKey, &s.HostId, &provider, &s.ProfileKey, &s.NativeId, &s.Cwd, &life,
			&s.ActiveTurnId, &s.Model, &s.Effort, &s.Title, &s.ContextUsed, &s.ContextSize, &s.AttentionSeq, &s.AckSeq, &s.CreatedMs, &s.UpdatedMs)
	if err == sql.ErrNoRows {
		check(ErrNotFound)
	}
	check(err)
	s.Provider = pb.Provider(pb.Provider_value["PROVIDER_"+strings.ToUpper(provider)])
	s.Lifecycle = pb.Lifecycle(pb.Lifecycle_value["LIFECYCLE_"+strings.ToUpper(life)])
	s.Run = t.CurrentRun(id)
	if s.Lifecycle == Active {
		var blocking, first sql.NullInt64
		check(t.QueryRow(`SELECT min(opening_seq) FILTER (WHERE is_blocking=1),min(opening_seq)
    FROM pending_interactions WHERE session_id=?`, id).Scan(&blocking, &first))
		s.Waiting, s.FirstPendingSeq = blocking.Valid, cmp.Or(blocking.Int64, first.Int64)
	}
	if s.Lifecycle == Active || s.Lifecycle == Closing {
		s.UnconfirmedSubmissionId = scalar[string](t, `SELECT coalesce((SELECT id FROM submissions
   WHERE session_id=? AND run=? AND turn_id IS NULL AND refusal IS NULL),'')`, id, s.Run)
	}
	return s
}
func (t *Tx) Owned(id string, jarvis bool) *pb.Session {
	s := t.Session(id)
	if (s.LaunchKey != "") != jarvis {
		check(ErrOwner)
	}
	return s
}
func (t *Tx) ByKey(key string) string {
	return scalar[string](t, "SELECT coalesce((SELECT id FROM sessions WHERE launch_key=?),'')", key)
}
func (t *Tx) Sessions(jarvis bool, limit uint32) []*pb.Session {
	var out []*pb.Session
	t.each(`SELECT id FROM sessions WHERE (launch_key IS NOT NULL)=?1 AND (`+live+` OR ack_seq<attention_seq OR id IN
 (SELECT id FROM sessions WHERE (launch_key IS NOT NULL)=?1 AND lifecycle IN ('ended','failed') ORDER BY updated_ms DESC,id LIMIT ?2))
 ORDER BY created_ms,id`, []any{jarvis, limit}, func(r *sql.Rows) {
		var id string
		check(r.Scan(&id))
		out = append(out, t.Session(id))
	})
	return out
}
func (t *Tx) Live(host string) []string {
	var ids []string
	t.each("SELECT id FROM sessions WHERE host_id=? AND "+live, []any{host}, func(r *sql.Rows) {
		var id string
		check(r.Scan(&id))
		ids = append(ids, id)
	})
	return ids
}

func decode(seq int64, b []byte) *pb.SessionEvent {
	e := new(pb.SessionEvent)
	check(proto.Unmarshal(b, e))
	e.Seq = seq
	return e
}
func (t *Tx) Event(seq int64) *pb.SessionEvent {
	return decode(seq, scalar[[]byte](t, "SELECT body_blob FROM events WHERE seq=?", seq))
}

func (t *Tx) ListEvents(id string, after, before int64, limit uint32) ([]*pb.SessionEvent, bool) {
	q := "SELECT seq,body_blob FROM events WHERE seq>?"
	args := []any{after}
	if id != "" {
		q += " AND session_id=?"
		args = append(args, id)
	}
	if before > 0 {
		q += " AND seq<? ORDER BY seq DESC"
		args = append(args, before)
	} else {
		q += " ORDER BY seq"
	}
	limit = cmp.Or(limit, 128)
	rows := must(t.Query(q+" LIMIT ?", append(args, int64(limit)+1)...))
	defer func() { _ = rows.Close() }()
	var events []*pb.SessionEvent
	more, left := false, 35<<20
	for rows.Next() {
		if len(events) == int(limit) {
			more = true
			break
		}
		var seq int64
		var b []byte
		check(rows.Scan(&seq, &b))
		e := decode(seq, b)
		left -= proto.Size(&pb.HistoryResponse{Events: []*pb.SessionEvent{e}})
		if left < 0 && len(events) > 0 {
			more = true
			break
		}
		events = append(events, e)
	}
	check(rows.Err())
	if before > 0 {
		slices.Reverse(events)
	}
	return events, more
}

type submission struct {
	id, session, turn string
	run               int64
	refusal           *string
}

func (t *Tx) submission(id string) submission {
	var s submission
	err := t.QueryRow("SELECT id,session_id,run,ifnull(turn_id,''),refusal FROM submissions WHERE id=?", id).
		Scan(&s.id, &s.session, &s.run, &s.turn, &s.refusal)
	if err != sql.ErrNoRows {
		check(err)
	}
	return s
}
func (s submission) state() pb.SubmissionState {
	switch {
	case s.id == "":
		return pb.SubmissionState_SUBMISSION_STATE_UNSPECIFIED
	case s.refusal != nil:
		return pb.SubmissionState_SUBMISSION_STATE_REFUSED
	case s.turn != "":
		return pb.SubmissionState_SUBMISSION_STATE_TAKEN
	default:
		return pb.SubmissionState_SUBMISSION_STATE_UNCONFIRMED
	}
}

func (t *Tx) Recover(q *pb.SubmitRequest, jarvis bool) *pb.SubmitResponse {
	sub := t.submission(q.SubmissionId)
	birth := func(id string) string {
		return scalar[string](t, "SELECT ifnull(launch_submission_id,'') FROM sessions WHERE id=?", id)
	}
	var s *pb.Session
	if jarvis && q.GetNew() != nil {
		if id := t.ByKey(q.GetNew().LaunchKey); id != "" {
			s = t.Session(id)
		}
	}
	if s != nil {
		if launch := birth(s.SessionId); launch != "" {
			if sub.id != "" && sub.id != launch {
				check(ErrInvalid)
			}
			sub = t.submission(launch)
		} else if sub.session != s.SessionId {
			sub = submission{}
		}
	} else if sub.id != "" {
		s = t.Owned(sub.session, jarvis)
		if q.GetNew() != nil {
			if jarvis || birth(sub.session) != sub.id {
				check(ErrInvalid)
			}
		} else if q.GetSession() != sub.session || birth(sub.session) == sub.id {
			check(ErrInvalid)
		}
	} else {
		return nil
	}
	return &pb.SubmitResponse{Session: s, SubmissionId: sub.id, SubmissionState: sub.state()}
}

func (t *Tx) Birth(q *pb.SubmitRequest, provider pb.Provider) *pb.Session {
	n := q.GetNew()
	if n.ParentId != "" && t.Owned(n.ParentId, false).Lifecycle != Active {
		check(ErrEnded)
	}
	id := must(uuid.NewV7()).String()
	now := time.Now().UnixMilli()
	t.exec(`INSERT INTO sessions(id,parent_id,launch_key,launch_submission_id,host_id,provider,profile_key,cwd,
 lifecycle,model,effort,manual_title,created_ms,updated_ms)
 VALUES(?,nullif(?,''),nullif(?,''),?,?,?,?,?,'active',?,?,nullif(?,''),?,?)`, id, n.ParentId, n.LaunchKey, q.SubmissionId,
		n.HostId, strings.ToLower(strings.TrimPrefix(provider.String(), "PROVIDER_")), n.ProfileKey, n.Cwd, q.Model, q.GetEffort(), n.ManualTitle, now, now)
	return t.Session(id)
}

func unique(err error) bool {
	e, ok := errors.AsType[*sqlite.Error](err)
	return ok && e.Code() == sqlite3.SQLITE_CONSTRAINT_UNIQUE
}

func (t *Tx) Wake(s *pb.Session) {
	id := s.SessionId
	if scalar[bool](t, `WITH RECURSIVE ancestors(id) AS (SELECT parent_id FROM sessions WHERE id=? UNION ALL
 SELECT parent_id FROM sessions JOIN ancestors USING(id)) SELECT EXISTS(
 SELECT 1 FROM sessions JOIN ancestors USING(id) WHERE lifecycle='closing')`, id) {
		check(ErrClosing)
	}
	history := scalar[bool](t, `SELECT EXISTS(SELECT 1 FROM events WHERE session_id=?1 AND kind IN ('turn_lifecycle','message'))
 OR EXISTS(SELECT 1 FROM submissions WHERE session_id=?1 AND refusal IS NULL)`, id)
	if history && s.NativeId == "" {
		check(ErrEnded)
	}
	if !history {
		s.NativeId = ""
	}
	_, err := t.Exec("UPDATE sessions SET lifecycle='active',native_id=nullif(?,''),context_used=0,context_size=0 WHERE id=?", s.NativeId, id)
	if unique(err) {
		check(ErrConflict)
	}
	check(err)
}

func (t *Tx) Admit(s *pb.Session, q *pb.SubmitRequest, m *pb.MessageEvent) *pb.Session {
	t.exec("UPDATE sessions SET ack_seq=attention_seq,updated_ms=? WHERE id=?", time.Now().UnixMilli(), s.SessionId)
	t.exec("INSERT INTO submissions(id,session_id,run,prompt_blob,model,effort) VALUES(?,?,?,?,?,?)",
		q.SubmissionId, s.SessionId, s.Run, must(proto.Marshal(m)), q.Model, q.Effort)
	return t.Session(s.SessionId)
}

func (t *Tx) CloseTree(q *pb.CloseRequest, jarvis bool) (changed, stops []*pb.Session) {
	root := t.Owned(q.SessionId, jarvis)
	var ids []string
	t.each(tree+"SELECT id FROM tree", []any{root.SessionId}, func(r *sql.Rows) {
		var id string
		check(r.Scan(&id))
		ids = append(ids, id)
	})
	for _, id := range ids {
		s := t.Session(id)
		if !q.IncludeChildren && id != root.SessionId {
			if root.Lifecycle <= Closing && s.Lifecycle <= Closing {
				check(ErrChildren)
			}
			continue
		}
		ack := t.exec("UPDATE sessions SET ack_seq=min(attention_seq,?1) WHERE id=?2 AND ack_seq<min(attention_seq,?1)", q.AckThrough, id)
		if s.Lifecycle == Active {
			t.exec("UPDATE sessions SET lifecycle='closing' WHERE id=?", id)
			stops = append(stops, s)
		} else if ack == 0 {
			continue
		}
		changed = append(changed, t.Session(id))
	}
	return
}
func (t *Tx) Rename(id, title string) *pb.Session {
	t.Owned(id, false)
	t.exec("UPDATE sessions SET manual_title=nullif(?,''),updated_ms=? WHERE id=?", title, time.Now().UnixMilli(), id)
	return t.Session(id)
}

func (t *Tx) Opening(id, req string) int64 {
	return scalar[int64](t, "SELECT coalesce((SELECT opening_seq FROM pending_interactions WHERE session_id=? AND request_id=?),0)", id, req)
}
func (t *Tx) Clear(id, req string) bool {
	return t.exec("DELETE FROM pending_interactions WHERE session_id=? AND request_id=?", id, req) > 0
}
func (t *Tx) clearAborted(id, turn string) {
	var requests []string
	t.each("SELECT request_id,opening_seq FROM pending_interactions WHERE session_id=?", []any{id}, func(r *sql.Rows) {
		var req string
		var seq int64
		check(r.Scan(&req, &seq))
		if t.Event(seq).TurnId == turn {
			requests = append(requests, req)
		}
	})
	for _, req := range requests {
		t.Clear(id, req)
	}
}

func outcome(l *pb.TurnLifecycleEvent) string {
	if l.Stopped {
		return "stopped"
	}
	if l.Failed {
		return "failed"
	}
	return "done"
}
func cutoff(e *pb.SessionEvent) bool {
	tool := e.GetToolCall()
	return e.GetInteractionOpened() != nil || e.GetMessage().GetRole() == pb.MessageRole_MESSAGE_ROLE_THOUGHT ||
		tool != nil && (tool.ToolName != "agent" || tool.Status == pb.ToolCallStatus_TOOL_CALL_STATUS_IN_PROGRESS)
}

func (t *Tx) turn(s *pb.Session, e *pb.SessionEvent) bool {
	id, turn, l := s.SessionId, e.TurnId, e.GetTurnLifecycle()
	switch {
	case cutoff(e):
		if e.GetInteractionOpened() == nil {
			turn = cmp.Or(turn, s.ActiveTurnId)
		}
		if turn != "" {
			t.exec(`INSERT INTO turns(session_id,turn_id,answer_after_seq) VALUES(?,?,?)
   ON CONFLICT(session_id,turn_id) DO UPDATE SET answer_after_seq=excluded.answer_after_seq WHERE turns.outcome IS NULL`, id, turn, e.Seq)
		}
	case turn == "":
		return false
	case e.GetError() != nil && e.WorkerSeq > 0:
		t.exec(`INSERT INTO turns(session_id,turn_id,answer_after_seq,error_seq) VALUES(?,?,?,?)
  ON CONFLICT(session_id,turn_id) DO UPDATE SET error_seq=excluded.error_seq WHERE turns.outcome IS NULL`, id, turn, e.Seq-1, e.Seq)
	case l != nil && !l.Started:
		end := outcome(l)
		t.exec(`INSERT INTO turns(session_id,turn_id,outcome,answer_after_seq) VALUES(?,?,?,?)
  ON CONFLICT(session_id,turn_id) DO UPDATE SET outcome=excluded.outcome`, id, turn, end, e.Seq-1)
		if s.ActiveTurnId == turn {
			s.ActiveTurnId = ""
		}
		if end != "done" {
			t.clearAborted(id, turn)
		}
		return end == "done" && s.ParentId == ""
	case l != nil || e.GetMessage().GetRole() == pb.MessageRole_MESSAGE_ROLE_ASSISTANT:
		if l != nil {
			s.ActiveTurnId = turn
		}
		t.exec("INSERT OR IGNORE INTO turns(session_id,turn_id,answer_after_seq) VALUES(?,?,?)", id, turn, e.Seq-1)
	}
	return false
}

func (t *Tx) take(e *pb.SessionEvent) {
	id := e.GetInputTaken().SubmissionId
	var b []byte
	var model string
	var effort *string
	err := t.QueryRow(`SELECT prompt_blob,model,effort FROM submissions WHERE id=? AND session_id=? AND run=?
 AND turn_id IS NULL AND refusal IS NULL`, id, e.SessionId, e.Run).Scan(&b, &model, &effort)
	if err == sql.ErrNoRows {
		check(ErrInvalid)
	}
	check(err)
	m := new(pb.MessageEvent)
	check(proto.Unmarshal(b, m))
	m.Role, m.InputId = pb.MessageRole_MESSAGE_ROLE_USER, id
	t.exec("UPDATE submissions SET turn_id=?,prompt_blob=NULL WHERE id=?", e.TurnId, id)
	t.exec("UPDATE sessions SET model=coalesce(nullif(?,''),model),effort=coalesce(?,effort) WHERE id=?", model, effort, e.SessionId)
	e.Payload = &pb.SessionEvent_Message{Message: m}
}

func (t *Tx) bind(s *pb.Session, native string) bool {
	var id string
	var refused bool
	check(t.QueryRow("SELECT id,refusal IS NOT NULL FROM submissions WHERE session_id=? AND run=?", s.SessionId, s.Run).Scan(&id, &refused))
	if refused {
		return false
	}
	if native == "" || !wire.IDs(native) {
		check(ErrInvalid)
	}
	_, err := t.Exec("UPDATE sessions SET native_id=? WHERE id=?", native, s.SessionId)
	if unique(err) {
		t.exec("UPDATE submissions SET refusal=? WHERE id=?", ErrConflict.Error(), id)
		return false
	}
	check(err)
	s.NativeId = native
	return true
}

func (t *Tx) append(s *pb.Session, e *pb.SessionEvent) {
	id := s.SessionId
	closing := s.Lifecycle == Closing
	exit := e.GetSessionExited()
	if exit != nil {
		if closing && e.WorkerSeq > 0 {
			exit.Ok = true
		} else if exit.Ok {
			exit.Ok = !scalar[bool](t, "SELECT count(refusal)>0 AND count(turn_id)=0 FROM submissions WHERE session_id=? AND run=?", id, s.Run)
		}
	}
	ref := e.ProtoReflect()
	kind := ref.WhichOneof(ref.Descriptor().Oneofs().ByName("payload"))
	if kind == nil {
		check(ErrInvalid)
	}
	e.Seq = 0
	e.Seq = scalar[int64](t, `INSERT INTO events(session_id,run,worker_seq,kind,body_blob)
 VALUES(?,?,nullif(?,0),?,?) RETURNING seq`, id, s.Run, e.WorkerSeq, string(kind.Name()), must(proto.Marshal(e)))
	attend := t.turn(s, e)
	switch p := e.Payload.(type) {
	case *pb.SessionEvent_TitleUpdated:
		t.exec("UPDATE sessions SET auto_title=? WHERE id=?", wire.Title(p.TitleUpdated.Title), id)
	case *pb.SessionEvent_InteractionOpened:
		i := p.InteractionOpened
		t.exec("INSERT INTO pending_interactions VALUES(?,?,?,?)", id, i.ProviderRequestId, i.IsBlocking, e.Seq)
		attend = i.IsBlocking
	case *pb.SessionEvent_InteractionResolved:
		t.Clear(id, p.InteractionResolved.ProviderRequestId)
	case *pb.SessionEvent_Error:
		attend = true
	case *pb.SessionEvent_SessionExited:
		t.exec("DELETE FROM pending_interactions WHERE session_id=?", id)
		t.exec("UPDATE sessions SET lifecycle=iif(?,'ended','failed') WHERE id=?", exit.Ok, id)
		s.ActiveTurnId = ""
		attend = s.ParentId == ""
	}
	if s.LaunchKey == "" && (attend && !closing || exit != nil && !exit.Ok) {
		s.AttentionSeq = e.Seq
	}
	t.exec("UPDATE sessions SET active_turn_id=nullif(?,''),attention_seq=?,updated_ms=? WHERE id=?", s.ActiveTurnId, s.AttentionSeq, time.Now().UnixMilli(), id)
}

// A change is published only after the enclosing transaction commits.
type Change struct {
	Session *pb.Session
	Events  []*pb.SessionEvent
	Fenced  bool
}

func (t *Tx) Local(e *pb.SessionEvent) Change {
	s := t.Session(e.SessionId)
	t.append(s, e)
	return Change{Session: t.Session(s.SessionId), Events: []*pb.SessionEvent{e}}
}
func (t *Tx) Report(host string, batch []*pb.SessionEvent) Change {
	id, run := batch[0].SessionId, batch[0].Run
	s := t.Session(id)
	if s.HostId != host {
		check(ErrOwner)
	}
	stale := s.Run != run
	c := Change{Fenced: stale}
	dirty := false
	for _, raw := range batch {
		if !stale && raw.WorkerSeq > 0 && scalar[bool](t, "SELECT EXISTS(SELECT 1 FROM events WHERE session_id=? AND run=? AND worker_seq=?)", id, run, raw.WorkerSeq) {
			continue
		}
		if r := raw.GetInputRefused(); r != nil {
			if t.exec(`UPDATE submissions SET refusal=? WHERE id=? AND session_id=? AND run=? AND turn_id IS NULL AND refusal IS NULL`, r.Reason, r.SubmissionId, id, run) > 0 {
				dirty = true
			}
			continue
		}
		if stale || c.Fenced && raw.GetSessionExited() == nil {
			continue
		}
		e := proto.CloneOf(raw)
		switch {
		case e.GetNativeIdBound() != nil:
			if s.NativeId == "" {
				c.Fenced = !t.bind(s, e.GetNativeIdBound().NativeId)
				dirty = true
			}
		case e.GetUsageUpdated() != nil:
			u := e.GetUsageUpdated()
			if t.exec(`UPDATE sessions SET context_used=?1,context_size=?2 WHERE id=?3 AND (context_used!=?1 OR context_size!=?2)`, u.ContextUsed, u.ContextSize, id) > 0 {
				dirty = true
			}
		default:
			if e.WorkerSeq <= 0 || e.GetMessage().GetRole() == pb.MessageRole_MESSAGE_ROLE_USER {
				check(ErrInvalid)
			}
			if e.GetInputTaken() != nil {
				t.take(e)
			}
			t.append(s, e)
			c.Events = append(c.Events, e)
			dirty = true
			stale = e.GetSessionExited() != nil
		}
	}
	if dirty {
		c.Session = t.Session(id)
	}
	return c
}

func (t *Tx) trailingAnswerText(id, turn string, after int64) string {
	if rest, ok := strings.CutPrefix(turn, "mig:"); ok {
		_, turn, _ = strings.Cut(rest, ":")
	}
	rows := must(t.Query("SELECT seq,kind,body_blob FROM events WHERE session_id=? AND seq>? ORDER BY seq", id, after))
	defer func() { _ = rows.Close() }()
	var blocks []string
	for rows.Next() {
		var seq int64
		var kind string
		var b []byte
		check(rows.Scan(&seq, &kind, &b))
		if kind != "turn_lifecycle" && kind != "message" {
			continue
		}
		e := decode(seq, b)
		if e.TurnId != turn {
			continue
		}
		if l := e.GetTurnLifecycle(); l != nil && !l.Started {
			break
		}
		if m := e.GetMessage(); m.GetRole() == pb.MessageRole_MESSAGE_ROLE_ASSISTANT {
			blocks = append(blocks, m.Text)
		}
	}
	check(rows.Err())
	return strings.Join(blocks, "\n")
}

func (t *Tx) exitReason(id string, run, current int64) string {
	var seq int64
	var b []byte
	check(t.QueryRow(`SELECT seq,body_blob FROM events WHERE seq=coalesce(
 (SELECT min(run) FROM events WHERE session_id=?1 AND run>?2),?3)`, id, run, current).Scan(&seq, &b))
	return decode(seq, b).GetSessionExited().GetReason()
}

func (t *Tx) Outcome(id, parent string, jarvis bool) *pb.Outcome {
	sub := t.submission(id)
	o := &pb.Outcome{SubmissionId: id, SessionId: sub.session, SubmissionState: sub.state(), TurnOutcome: pb.TurnOutcome_TURN_OUTCOME_FAILED}
	if sub.id == "" {
		o.SubmissionState = pb.SubmissionState_SUBMISSION_STATE_NOT_FOUND
		o.Answer = "submission not found"
		return o
	}
	s := t.Owned(sub.session, jarvis)
	if parent != "" && (parent == sub.session || !scalar[bool](t, tree+"SELECT EXISTS(SELECT 1 FROM tree WHERE id=?)", parent, sub.session)) {
		check(ErrOwner)
	}
	if sub.refusal != nil {
		o.Answer = *sub.refusal
		return o
	}
	if sub.turn != "" {
		var end string
		var after, errSeq int64
		check(t.QueryRow("SELECT ifnull(outcome,''),answer_after_seq,ifnull(error_seq,0) FROM turns WHERE session_id=? AND turn_id=?", sub.session, sub.turn).Scan(&end, &after, &errSeq))
		if end != "" {
			if errSeq != 0 {
				o.Answer = t.Event(errSeq).GetError().GetMessage()
			}
			if end == "done" {
				if errSeq == 0 {
					o.TurnOutcome = pb.TurnOutcome_TURN_OUTCOME_DONE
					o.Answer = t.trailingAnswerText(sub.session, sub.turn, after)
				}
			} else {
				if end == "stopped" {
					o.TurnOutcome = pb.TurnOutcome_TURN_OUTCOME_STOPPED
				}
				o.Answer = cmp.Or(o.Answer, end)
			}
			return o
		}
	}
	switch {
	case s.Run != sub.run:
		o.Answer = t.exitReason(sub.session, sub.run, s.Run)
	case s.Waiting && (sub.turn == "" || s.ActiveTurnId == sub.turn):
		o.TurnOutcome = pb.TurnOutcome_TURN_OUTCOME_NEEDS_INPUT
	default:
		o.TurnOutcome = pb.TurnOutcome_TURN_OUTCOME_PENDING
	}
	return o
}
