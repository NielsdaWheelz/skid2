package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// MigrateV8 converts a stopped hub alongside its cold backup. Keep the
// writable file handle for SQLite WAL recovery, but prohibit SQL writes.
func MigrateV8(path string, discardQueued bool) error {
	if path == "" {
		return ErrInvalid
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	if _, err := os.Stat(path); err != nil {
		return err
	}
	db, err := openPath(path, false)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	if _, err = db.Exec("PRAGMA query_only=ON"); err != nil {
		return err
	}
	dir := filepath.Dir(path)
	var tmp string
	ctx := context.Background()
	err = (&Store{db}).ReadTx(ctx, func(old *Tx) error {
		version := scalar[int](old, "PRAGMA user_version")
		switch version {
		case 8:
			return old.verify()
		case 6, 7:
		default:
			return fmt.Errorf("unsupported source version %d", version)
		}
		if !discardQueued && scalar[bool](old, "SELECT EXISTS(SELECT 1 FROM inputs WHERE state='queued' OR length(attachments_blob)>0)") {
			return errors.New("queued prompts or upload bytes require --discard-queued")
		}
		f := must(os.CreateTemp(dir, ".skid-v8-*"))
		tmp = f.Name()
		check(f.Close())
		dst := must(Open(tmp))
		defer func() { _ = dst.Close() }()
		check(dst.WriteTx(ctx, func(t *Tx) error {
			t.convert(old, version)
			if scalar[bool](t, "SELECT EXISTS(SELECT 1 FROM pragma_foreign_key_check)") {
				return errors.New("foreign key violation")
			}
			return t.verify()
		}))
		_, err := dst.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
		check(err)
		var mode string
		check(dst.db.QueryRow("PRAGMA journal_mode=DELETE").Scan(&mode))
		if mode != "delete" {
			return fmt.Errorf("unexpected target journal mode %s", mode)
		}
		check(dst.Close())
		f = must(os.OpenFile(tmp, os.O_RDWR, 0))
		defer func() { _ = f.Close() }()
		return f.Sync()
	})
	if tmp == "" {
		return err
	}
	defer func() {
		for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
			_ = os.Remove(tmp + suffix)
		}
	}()
	if err != nil {
		return err
	}
	if err = db.Close(); err != nil {
		return err
	}
	if err = os.Rename(tmp, path); err != nil {
		return err
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if err = os.Remove(path + suffix); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	parent, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
	return parent.Sync()
}

func (t *Tx) convert(old *Tx, version int) {
	// Defer parent references while copying children that sort before parents.
	t.exec("PRAGMA defer_foreign_keys=ON")
	old.each(`SELECT id,parent_id,nullif(client_launch_key,''),NULL,host_id,provider,profile_key,
 nullif(native_id,''),coalesce(nullif(worktree_path,''),cwd),iif(lifecycle='starting','active',lifecycle),
 iif(lifecycle IN ('ended','failed'),NULL,nullif(active_turn,'')),model,effort,auto_title,nullif(manual_title,''),
 context_used,context_size,attention_seq,min(ack_seq,attention_seq),created_at_ms,updated_at_ms FROM sessions`, nil, func(r *sql.Rows) {
		var values, ptrs [21]any
		for i := range values {
			ptrs[i] = &values[i]
		}
		check(r.Scan(ptrs[:]...))
		t.exec("INSERT INTO sessions VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)", values[:]...)
	})
	cursor := int64(0)
	if scalar[bool](old, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='memory_export')") {
		cursor = scalar[int64](old, "SELECT coalesce(max(through_seq),0) FROM memory_export WHERE id=1")
		t.exec("UPDATE memory_export SET through_seq=? WHERE id=1", cursor)
	}
	runs := map[string]*legacyRun{}
	old.each(`SELECT seq,session_id,coalesce(worker_seq,0),turn_id,kind,event_json,ts_ms FROM events
 WHERE coalesce(event_json->>'$.scopeId','')='' AND kind NOT IN ('usage_updated','scope_lifecycle','worktree_bound')
 ORDER BY seq`, nil, func(r *sql.Rows) {
		var seq, worker, ms int64
		var id, turn, kind string
		var raw []byte
		check(r.Scan(&seq, &id, &worker, &turn, &kind, &raw, &ms))
		run := runs[id]
		if run == nil {
			run = &legacyRun{turns: map[string]*occurrence{}}
			runs[id] = run
		}
		e := legacyEvent(raw)
		e.Seq, e.SessionId, e.WorkerSeq, e.TurnId, e.TsUnixMs, e.Run = 0, id, worker, turn, ms, run.run
		t.exec("INSERT INTO events VALUES(?,?,?,nullif(?,0),?,?)", seq, id, e.Run, worker, kind, must(proto.Marshal(e)))
		e.Seq = seq
		run.apply(t, old, e)
		if kind == "session_exited" {
			run.run = seq
			clear(run.turns)
		}
	})
	for id, run := range runs {
		raw := scalar[string](t, "SELECT ifnull(active_turn_id,'') FROM sessions WHERE id=?", id)
		if occ := run.turns[raw]; occ != nil && !occ.closed {
			t.exec("UPDATE sessions SET active_turn_id=? WHERE id=?", occ.turn, id)
		}
	}
	high := max(cursor, scalar[int64](old, "SELECT coalesce(max(seq),0) FROM events"),
		scalar[int64](old, "SELECT coalesce(max(seq),0) FROM sqlite_sequence WHERE name='events'"))
	t.exec("DELETE FROM sqlite_sequence WHERE name='events'")
	t.exec("INSERT INTO sqlite_sequence VALUES('events',?)", high)
	old.each(`SELECT id,end_reason FROM sessions WHERE lifecycle IN ('ended','failed') AND end_reason!=''`, nil, func(r *sql.Rows) {
		var id, reason string
		check(r.Scan(&id, &reason))
		var seq int64
		var kind string
		var body []byte
		err := t.QueryRow("SELECT seq,kind,body_blob FROM events WHERE session_id=? ORDER BY seq DESC LIMIT 1", id).Scan(&seq, &kind, &body)
		if err != sql.ErrNoRows {
			check(err)
			// The legacy session summary held only the first 512 UTF-8 bytes.
			if kind == "session_exited" && strings.HasPrefix(decode(seq, body).GetSessionExited().GetReason(), reason) {
				return
			}
		}
		log.Printf("missing matching exit for %q, synthesizing", id)
		s := t.Session(id)
		exit := &pb.SessionExitedEvent{Ok: s.Lifecycle == Ended, Reason: reason}
		e := &pb.SessionEvent{SessionId: id, Run: s.Run, Payload: &pb.SessionEvent_SessionExited{SessionExited: exit}}
		t.exec("INSERT INTO events(session_id,run,kind,body_blob) VALUES(?,?,'session_exited',?)", id, s.Run, must(proto.Marshal(e)))
	})
	old.each(`SELECT p.session_id,p.provider_request_id,p.is_blocking,max(e.seq) FROM pending_interactions p JOIN events e
 ON e.session_id=p.session_id AND e.kind='interaction_opened' AND coalesce(e.event_json->>'$.scopeId','')=''
 AND e.event_json->>'$.interactionOpened.providerRequestId'=p.provider_request_id GROUP BY p.session_id,p.provider_request_id`, nil, func(r *sql.Rows) {
		var id, req string
		var blocking, seq int64
		check(r.Scan(&id, &req, &blocking, &seq))
		t.exec("INSERT INTO pending_interactions VALUES(?,?,?,?)", id, req, blocking, seq)
	})
	reason := "''"
	if version == 7 {
		reason = "refusal_reason"
	}
	old.each(`SELECT input_id,session_id,coalesce(incarnation,0),text,attachments_json,model,effort,
 CASE state WHEN 'queued' THEN 'queued before v8' WHEN 'withdrawn' THEN 'withdrawn before v8' WHEN 'refused' THEN `+reason+`
 END FROM inputs WHERE state!='taken'`, nil, func(r *sql.Rows) {
		var id, sid, text, attachments, model string
		var run int64
		var effort, refusal *string
		check(r.Scan(&id, &sid, &run, &text, &attachments, &model, &effort, &refusal))
		m := new(pb.MessageEvent)
		check(protojson.Unmarshal([]byte(`{"attachments":`+attachments+"}"), m))
		m.Text = text
		t.exec("INSERT INTO submissions VALUES(?,?,?,NULL,?,?,?,?)", id, sid, run, refusal, must(proto.Marshal(m)), model, effort)
	})
}

// Old schemas did not distinguish delayed first receipts from reused ids.
// Retain a closed occurrence only until the first user message attaches.
type occurrence struct {
	turn            string
	closed, hasUser bool
}
type legacyRun struct {
	run   int64
	turns map[string]*occurrence
}

func (run *legacyRun) apply(t, old *Tx, e *pb.SessionEvent) {
	raw, id, seq := e.TurnId, e.SessionId, e.Seq
	if raw == "" {
		return
	}
	l, m := e.GetTurnLifecycle(), e.GetMessage()
	user := m.GetRole() == pb.MessageRole_MESSAGE_ROLE_USER
	failure := e.GetError() != nil && e.WorkerSeq > 0
	if !user && !failure && l == nil && !cutoff(e) && m.GetRole() != pb.MessageRole_MESSAGE_ROLE_ASSISTANT {
		return
	}
	o := run.turns[raw]
	if o == nil || o.closed && !user {
		o = &occurrence{turn: fmt.Sprintf("mig:%d:%s", seq, raw)}
		run.turns[raw] = o
		t.exec("INSERT INTO turns(session_id,turn_id,answer_after_seq) VALUES(?,?,?)", id, o.turn, seq-1)
	}
	if cutoff(e) || user && o.hasUser {
		t.exec("UPDATE turns SET answer_after_seq=? WHERE session_id=? AND turn_id=?", seq, id, o.turn)
	}
	switch {
	case user:
		o.hasUser = true
		if m.InputId != "" {
			var model string
			var effort *string
			check(old.QueryRow("SELECT model,effort FROM inputs WHERE input_id=?", m.InputId).Scan(&model, &effort))
			t.exec("INSERT INTO submissions VALUES(?,?,?,?,NULL,NULL,?,?)", m.InputId, id, e.Run, o.turn, model, effort)
		}
	case failure:
		t.exec("UPDATE turns SET error_seq=? WHERE session_id=? AND turn_id=?", seq, id, o.turn)
	case l != nil && !l.Started:
		o.closed = true
		t.exec("UPDATE turns SET outcome=? WHERE session_id=? AND turn_id=?", outcome(l), id, o.turn)
	}
	if o.closed && o.hasUser {
		delete(run.turns, raw)
	}
}

func legacyEvent(raw []byte) *pb.SessionEvent {
	e := new(pb.SessionEvent)
	check((protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(raw, e))
	var old struct {
		Message struct {
			Role    json.RawMessage
			Partial *bool
		}
		ToolCall struct {
			Status     json.RawMessage
			DetailJSON *string
		}
		TitleUpdated      struct{ ManualTitled *bool }
		TurnLifecycle     struct{ Took []string }
		InteractionOpened struct {
			SessionID       *string
			CreatedAtUnixMS json.Number
		}
		InteractionResolved struct{ Disposition json.RawMessage }
		Error               struct{ Code json.RawMessage }
	}
	check(json.Unmarshal(raw, &old))
	str := func(m proto.Message, n protowire.Number, v *string) {
		if v != nil {
			r := m.ProtoReflect()
			r.SetUnknown(protowire.AppendString(protowire.AppendTag(r.GetUnknown(), n, protowire.BytesType), *v))
		}
	}
	number := func(m proto.Message, n protowire.Number, v uint64) {
		r := m.ProtoReflect()
		r.SetUnknown(protowire.AppendVarint(protowire.AppendTag(r.GetUnknown(), n, protowire.VarintType), v))
	}
	flag := func(m proto.Message, n protowire.Number, b *bool) {
		if b != nil {
			number(m, n, protowire.EncodeBool(*b))
		}
	}
	switch p := e.Payload.(type) {
	case *pb.SessionEvent_Message:
		switch string(old.Message.Role) {
		case `"MESSAGE_ROLE_SYSTEM"`:
			p.Message.Role = 4
		case `"MESSAGE_ROLE_CHILD_REPORT"`:
			p.Message.Role = 5
		}
		flag(p.Message, 3, old.Message.Partial)
	case *pb.SessionEvent_ToolCall:
		if string(old.ToolCall.Status) == `"TOOL_CALL_STATUS_PENDING"` {
			p.ToolCall.Status = 1
		}
		str(p.ToolCall, 4, old.ToolCall.DetailJSON)
	case *pb.SessionEvent_InteractionResolved:
		if string(old.InteractionResolved.Disposition) == `"INTERACTION_DISPOSITION_PENDING"` {
			p.InteractionResolved.Disposition = 1
		}
	case *pb.SessionEvent_Error:
		if string(old.Error.Code) == `"REFUSAL_CODE_WRITER_IN_USE"` {
			p.Error.Code = 2
		}
	case *pb.SessionEvent_TitleUpdated:
		flag(p.TitleUpdated, 2, old.TitleUpdated.ManualTitled)
	case *pb.SessionEvent_TurnLifecycle:
		for _, v := range old.TurnLifecycle.Took {
			str(p.TurnLifecycle, 3, &v)
		}
	case *pb.SessionEvent_InteractionOpened:
		str(p.InteractionOpened, 1, old.InteractionOpened.SessionID)
		if ms := old.InteractionOpened.CreatedAtUnixMS; ms != "" {
			number(p.InteractionOpened, 4, uint64(must(ms.Int64())))
		}
	}
	return e
}
