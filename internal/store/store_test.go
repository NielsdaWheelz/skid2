package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func wantError(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("error %v, want %v", err, want)
	}
}

func equal[T comparable](t *testing.T, got, want T) {
	t.Helper()
	if got != want {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func database(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(path)
	check(t, err)
	t.Cleanup(func() { check(t, s.Close()) })
	return s
}

func write(t *testing.T, s *Store, fn func(*Tx)) {
	t.Helper()
	check(t, s.WriteTx(t.Context(), func(tx *Tx) (func(), error) {
		fn(tx)
		return nil, nil
	}))
}

func create(t *testing.T, tx *Tx, id, parent string) {
	t.Helper()
	q := &pb.StartSessionRequest{ParentId: parent, HostId: "host", ProfileKey: "profile", Cwd: "/src"}
	check(t, tx.CreateSession(id, q.Cwd, q, pb.Provider_PROVIDER_CODEX, id))
}

// These fixtures count event sequences from one, after setup.
func bound(t *testing.T, tx *Tx, id string) {
	t.Helper()
	check(t, tx.change("UPDATE sessions SET native_id=id,lifecycle='active' WHERE id=?", id))
}

func event(id string, worker int64) *pb.SessionEvent {
	return &pb.SessionEvent{SessionId: id, WorkerSeq: worker, Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Text: "hello", Role: pb.MessageRole_MESSAGE_ROLE_ASSISTANT}}}
}

func TestPoolAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "hub ?#.db")
	s, err := Open(path)
	check(t, err)
	ctx := t.Context()
	// Hold all four readers simultaneously to exercise DSN pragmas on every connection.
	checkPool := func(db *sql.DB, n int) {
		equal(t, db.Stats().MaxOpenConnections, n)
		for range n {
			c, err := db.Conn(ctx)
			check(t, err)
			defer func() { check(t, c.Close()) }()
			for pragma, want := range map[string]string{"journal_mode": "wal", "foreign_keys": "1", "busy_timeout": "5000"} {
				got, err := value[string](c.QueryRowContext(ctx, "PRAGMA "+pragma))
				check(t, err)
				equal(t, got, want)
			}
		}
	}
	checkPool(s.db, 4)
	mode, err := os.Stat(filepath.Dir(path))
	check(t, err)
	equal(t, mode.Mode().Perm(), os.FileMode(0700))
	write(t, s, func(tx *Tx) {
		create(t, tx, "a", "")
		_, e := s.Read(ctx).GetSession("a")
		wantError(t, e, ErrNotFound)
	})
	check(t, s.Close())
	reopened := database(t, path)
	a, err := reopened.Read(ctx).GetSession("a")
	check(t, err)
	equal(t, a.SessionId, "a")
	for _, uri := range []string{":memory:", "file:test?mode=memory", "file::memory:?cache=shared"} {
		db := database(t, uri)
		equal(t, db.db.Stats().MaxOpenConnections, 1)
	}
}

func takeEvent(sessionID, inputID, turnID string, seq int64) *pb.SessionEvent {
	return &pb.SessionEvent{SessionId: sessionID, WorkerSeq: seq, TurnId: turnID,
		Payload: &pb.SessionEvent_InputTakenId{InputTakenId: inputID}}
}

func appendFresh(t *testing.T, tx *Tx, e *pb.SessionEvent) {
	t.Helper()
	fresh, err := tx.AppendEvent(e)
	check(t, err)
	equal(t, fresh, true)
}

func TestTakeModelEffort(t *testing.T) {
	write(t, database(t, ":memory:"), func(tx *Tx) {
		for _, phase := range []string{"active", "closing"} {
			create(t, tx, phase, "")
			bound(t, tx, phase)
			if phase == "closing" {
				_, err := tx.FenceSubtreeClosing(phase, false)
				check(t, err)
			}
			for n, c := range []struct {
				model                 string
				effort                *string
				wantModel, wantEffort string
			}{
				{"root", new("high"), "root", "high"},
				{"", nil, "root", "high"},
				{"root", nil, "root", "high"},
				{"root", new(""), "root", ""},
				{"", new("high"), "root", "high"},
				{"next", nil, "next", ""},
				{"final", new("low"), "final", "low"},
			} {
				id := uuid.NewString()
				check(t, tx.AdmitDispatched(phase, id, "text", nil, nil, c.model, c.effort, 0))
				appendFresh(t, tx, takeEvent(phase, id, "turn", int64(n+1)))
				got, err := tx.GetSession(phase)
				check(t, err)
				equal(t, got.Model, c.wantModel)
				equal(t, got.Effort, c.wantEffort)
				equal(t, got.Phase == pb.SessionPhase_SESSION_PHASE_CLOSING, phase == "closing")
			}
		}
	})
}

func TestSessionTree(t *testing.T) {
	write(t, database(t, ":memory:"), func(tx *Tx) {
		create(t, tx, "root", "")
		create(t, tx, "middle", "root")
		create(t, tx, "leaf", "middle")
		check(t, tx.FinishSession("middle", pb.SessionPhase_SESSION_PHASE_FAILED, "crash"))
		_, err := tx.FenceSubtreeClosing("root", false)
		wantError(t, err, ErrHasChildren)
		ids, err := tx.FenceSubtreeClosing("root", true)
		check(t, err)
		slices.Sort(ids)
		equal(t, strings.Join(ids, ","), "leaf,root")
		check(t, tx.FinishSession("root", pb.SessionPhase_SESSION_PHASE_ENDED, "done"))
		check(t, tx.FinishSession("leaf", pb.SessionPhase_SESSION_PHASE_ENDED, "done"))
		check(t, tx.exec("UPDATE sessions SET updated_at_ms=0 WHERE id!='leaf'"))
		rows, err := tx.ListSessions(true, 1)
		check(t, err)
		equal(t, len(rows), 3)
		equal(t, rows[0].SessionId, "root")
		equal(t, rows[1].SessionId, "middle")
		equal(t, rows[2].SessionId, "leaf")
	})
}

func TestEventsAndReadCursor(t *testing.T) {
	write(t, database(t, ":memory:"), func(tx *Tx) {
		create(t, tx, "a", "")
		bind := &pb.NativeIdBoundEvent{NativeId: "thread"}
		e := &pb.SessionEvent{SessionId: "a", WorkerSeq: 1, Payload: &pb.SessionEvent_NativeIdBound{NativeIdBound: bind}}
		_, err := tx.AppendEvent(e)
		check(t, err)
		e.WorkerSeq++
		bind.NativeId = "other"
		_, err = tx.AppendEvent(e)
		wantError(t, err, ErrInvalidState)

		turn := &pb.SessionEvent{SessionId: "a", WorkerSeq: 2, TurnId: "current", TsUnixMs: 35, Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{Started: true}}}
		_, err = tx.AppendEvent(turn)
		check(t, err)
		turn.WorkerSeq++
		turn.TurnId, turn.GetTurnLifecycle().Started = "older-turn", false
		_, err = tx.AppendEvent(turn)
		check(t, err)
		session, err := tx.GetSession("a")
		check(t, err)
		equal(t, session.Phase, pb.SessionPhase_SESSION_PHASE_WORKING)
		equal(t, session.ActiveTurnId, "current")
		equal(t, session.ActiveTurnStartedAtUnixMs, int64(35))

		msg := event("a", 4)
		fresh, err := tx.AppendEvent(msg)
		check(t, err)
		equal(t, fresh, true)
		seq := msg.Seq
		msg.Seq = 0
		fresh, err = tx.AppendEvent(msg)
		check(t, err)
		equal(t, fresh, false)
		equal(t, msg.Seq, seq)
		acked, err := tx.AckSession("a", false, seq+1)
		check(t, err)
		equal(t, len(acked), 0)
		s, err := tx.GetSession("a")
		check(t, err)
		equal(t, s.AttentionSeq, int64(0))
		equal(t, s.AckSeq, int64(0))
	})
}

func TestTurnAttention(t *testing.T) {
	write(t, database(t, ":memory:"), func(tx *Tx) {
		create(t, tx, "root", "")
		create(t, tx, "child", "root")
		jq := &pb.StartSessionRequest{ClientLaunchKey: "jarvis-1", HostId: "h", ProfileKey: "p", Cwd: "/"}
		check(t, tx.CreateSession("jarvis", jq.Cwd, jq, pb.Provider_PROVIDER_CODEX, ""))
		for _, id := range []string{"root", "child", "jarvis"} {
			bound(t, tx, id)
		}
		turn := func(id, turn, scope string, started bool, worker int64, active string, needsAck bool) {
			t.Helper()
			e := &pb.SessionEvent{SessionId: id, WorkerSeq: worker, TurnId: turn, ScopeId: scope, TsUnixMs: 123,
				Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{Started: started}}}
			_, err := tx.AppendEvent(e)
			check(t, err)
			s, err := tx.GetSession(id)
			check(t, err)
			equal(t, s.AttentionSeq > s.AckSeq, needsAck)
			equal(t, s.ActiveTurnId, active)
			equal(t, s.ActiveTurnStartedAtUnixMs != 0, active != "")
		}
		turn("root", "", "", false, 1, "", false)
		turn("root", "x", "", true, 2, "x", false)
		turn("root", "old", "", false, 3, "x", false)
		turn("root", "x", "scope", false, 4, "x", false)
		turn("root", "", "", true, 5, "x", false)
		turn("root", "x", "", false, 6, "", true)
		s, err := tx.GetSession("root")
		check(t, err)
		equal(t, s.AttentionSeq, int64(6))
		acked, err := tx.AckSession("root", false, 999)
		check(t, err)
		equal(t, len(acked), 1)
		s, err = tx.GetSession("root")
		check(t, err)
		equal(t, s.AckSeq, int64(6))
		// Monotone: smaller through is a no-op.
		acked, err = tx.AckSession("root", false, 3)
		check(t, err)
		equal(t, len(acked), 0)
		turn("root", "x", "", false, 7, "", false)
		turn("child", "x", "", true, 1, "x", false)
		turn("child", "x", "", false, 2, "", false)
		// Jarvis root never advances attention_seq.
		turn("jarvis", "x", "", true, 1, "x", false)
		turn("jarvis", "x", "", false, 2, "", false)
		_, err = tx.AppendEvent(&pb.SessionEvent{SessionId: "jarvis", WorkerSeq: 3, Payload: &pb.SessionEvent_Error{Error: &pb.ErrorEvent{Message: "err"}}})
		check(t, err)
		js, err := tx.GetSession("jarvis")
		check(t, err)
		equal(t, js.AttentionSeq, int64(0))
	})
}

func TestClosingExitAndListSessionsUnacked(t *testing.T) {
	st := database(t, ":memory:")
	write(t, st, func(tx *Tx) {
		create(t, tx, "closing-ok", "")
		create(t, tx, "closing-fail", "")
		create(t, tx, "unreq-ok", "")
		create(t, tx, "child-ok", "unreq-ok")
		_, err := tx.FenceSubtreeClosing("closing-ok", false)
		check(t, err)
		_, err = tx.FenceSubtreeClosing("closing-fail", false)
		check(t, err)

		// Intentional ok=1 exit while closing does NOT set attention_seq.
		e1 := &pb.SessionEvent{SessionId: "closing-ok", WorkerSeq: 1, Payload: &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{Ok: true}}}
		_, err = tx.AppendEvent(e1)
		check(t, err)
		check(t, tx.FinishSession("closing-ok", pb.SessionPhase_SESSION_PHASE_ENDED, "closed"))
		s, err := tx.GetSession("closing-ok")
		check(t, err)
		equal(t, s.AttentionSeq, int64(0))

		// Hub-synthesized ok=0 exit while closing DOES set attention_seq.
		e2 := &pb.SessionEvent{SessionId: "closing-fail", Payload: &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{Ok: false, Reason: "host offline"}}}
		_, err = tx.AppendEvent(e2)
		check(t, err)
		check(t, tx.FinishSession("closing-fail", pb.SessionPhase_SESSION_PHASE_FAILED, "host offline"))
		s, err = tx.GetSession("closing-fail")
		check(t, err)
		equal(t, s.AttentionSeq, e2.Seq)

		// Child ok=1 while active does NOT set attention_seq.
		e3 := &pb.SessionEvent{SessionId: "child-ok", WorkerSeq: 1, Payload: &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{Ok: true}}}
		_, err = tx.AppendEvent(e3)
		check(t, err)
		check(t, tx.FinishSession("child-ok", pb.SessionPhase_SESSION_PHASE_ENDED, "done"))
		s, err = tx.GetSession("child-ok")
		check(t, err)
		equal(t, s.AttentionSeq, int64(0))

		// Unrequested root ok=1 while active DOES set attention_seq.
		e4 := &pb.SessionEvent{SessionId: "unreq-ok", WorkerSeq: 1, Payload: &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{Ok: true}}}
		_, err = tx.AppendEvent(e4)
		check(t, err)
		check(t, tx.FinishSession("unreq-ok", pb.SessionPhase_SESSION_PHASE_ENDED, "done"))
		s, err = tx.GetSession("unreq-ok")
		check(t, err)
		equal(t, s.AttentionSeq, e4.Seq)

		// Unacked terminal session older than ended_limit still appears when include_ended=true.
		for i := range 3 {
			id := "newer-" + string(rune('a'+i))
			create(t, tx, id, "")
			check(t, tx.FinishSession(id, pb.SessionPhase_SESSION_PHASE_ENDED, "done"))
		}
		_, err = tx.q.ExecContext(tx.ctx, `UPDATE sessions SET updated_at_ms = 1 WHERE id IN ('closing-fail','unreq-ok')`)
		check(t, err)
		_, err = tx.q.ExecContext(tx.ctx, `UPDATE sessions SET updated_at_ms = 9999999999999 WHERE id LIKE 'newer-%'`)
		check(t, err)
	})
	rows, err := st.Read(t.Context()).ListSessions(true, 1)
	check(t, err)
	seen := map[string]bool{}
	for _, s := range rows {
		seen[s.SessionId] = true
	}
	equal(t, seen["closing-fail"], true)
	equal(t, seen["unreq-ok"], true)
	// include_ended=false returns zero terminal sessions when no live descendants exist.
	liveOnly, err := st.Read(t.Context()).ListSessions(false, 10)
	check(t, err)
	equal(t, len(liveOnly), 0)
}

func TestPublicationOrderAndRollback(t *testing.T) {
	s := database(t, ":memory:")
	ctx := t.Context()
	write(t, s, func(tx *Tx) { create(t, tx, "a", "") })
	insert := func(tx *Tx) (int64, error) {
		e := event("a", 0)
		_, err := tx.AppendEvent(e)
		return e.Seq, err
	}
	err := s.WriteTx(ctx, func(tx *Tx) (func(), error) {
		_, err := insert(tx)
		check(t, err)
		return func() { t.Error("published rollback") }, ErrConflict
	})
	wantError(t, err, ErrConflict)
	// A context cancelled between the insert and commit also suppresses publication.
	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	err = s.WriteTx(cancelCtx, func(tx *Tx) (func(), error) {
		_, err := insert(tx)
		cancel()
		return func() { t.Error("published failed commit") }, err
	})
	if err == nil {
		t.Fatal("committed cancelled transaction")
	}
	var wg sync.WaitGroup
	var published []int64
	for range 12 {
		wg.Go(func() {
			err := s.WriteTx(ctx, func(tx *Tx) (func(), error) {
				seq, err := insert(tx)
				return func() {
					latest, readErr := s.Read(ctx).LatestSeq()
					if readErr != nil || latest != seq {
						t.Errorf("published %d with committed cursor %d: %v", seq, latest, readErr)
					}
					published = append(published, seq)
				}, err
			})
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	rows, more, err := s.Read(ctx).ListEvents("", 0, 0, 100)
	check(t, err)
	equal(t, more, false)
	equal(t, len(rows), 12)
	equal(t, len(published), len(rows))
	for i, e := range rows {
		equal(t, published[i], e.Seq)
	}
}

func TestUpgradeToV7(t *testing.T) {
	seed := func(t *testing.T, ddl string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "old.db")
		db, err := sql.Open("sqlite", path)
		check(t, err)
		_, err = db.Exec(ddl)
		check(t, err)
		check(t, db.Close())
		return path
	}
	v5 := schema + `
	DROP VIEW session_snapshots;
	DROP TRIGGER enforce_session_i1_ins;
	DROP TRIGGER enforce_session_i1_upd;
	DROP TRIGGER enforce_starting_no_interaction_ins;
	DROP TRIGGER enforce_starting_inputs_ins;
	DROP TRIGGER enforce_starting_inputs_upd;
	ALTER TABLE sessions DROP COLUMN create_worktree;
	DROP TRIGGER apply_worker_metadata;
	CREATE TRIGGER apply_worker_metadata AFTER INSERT ON events BEGIN SELECT 1; END;
	DROP TABLE inputs;
	CREATE VIEW session_snapshots AS SELECT id,parent_id,host_id,client_launch_key,lifecycle,created_at_ms,
		json_object('sessionId',id,'attentionSeq',attention_seq,'ackSeq',ack_seq) AS snapshot FROM sessions;
	PRAGMA user_version=5;`
	_, inputs, _ := strings.Cut(schema, "-- migrate: inputs")
	columns, _, _ := strings.Cut(inputs, "    refusal_reason")
	_, indexes, _ := strings.Cut(inputs, ") STRICT;")
	indexes, _, _ = strings.Cut(indexes, "-- migrate: triggers")
	v6 := v5 + columns + `
	CHECK((state IN ('queued','withdrawn')) = (incarnation IS NULL)),
	CHECK((incarnation IS NULL) = (dispatch_seq IS NULL)),
	CHECK(state='queued' OR attachments_blob IS NULL)
	) STRICT;` + indexes + "PRAGMA user_version=6;"
	v4 := v5 + `
	ALTER TABLE sessions RENAME COLUMN ack_seq TO read_seq;
	PRAGMA user_version=4;`
	v3 := v4 + `PRAGMA user_version=3;`
	v2 := v3 + `
	DROP VIEW session_snapshots;
	DROP TRIGGER apply_session_metrics;
	DROP INDEX uq_sessions_launch_key;
	ALTER TABLE sessions DROP COLUMN client_launch_key;
	CREATE TRIGGER apply_session_metrics AFTER INSERT ON events BEGIN SELECT 1; END;
	CREATE VIEW session_snapshots AS SELECT id,host_id,lifecycle,created_at_ms,'{}' AS snapshot FROM sessions;
	PRAGMA user_version=2;`
	// Restore the old kind constraint, queue, cleanup trigger and snapshot shape.
	v1 := strings.Replace(v2, ", 'scope_lifecycle'", "", 1) + `
	DROP VIEW session_snapshots;
	DROP TRIGGER clear_finished_requests;
	DROP TRIGGER apply_scope;
	DROP TRIGGER apply_session_metrics;
	CREATE TRIGGER IF NOT EXISTS apply_session_metrics AFTER INSERT ON events
	WHEN NEW.kind IN ('interaction_opened','error','session_exited','usage_updated')
	  OR (NEW.kind='message' AND NEW.event_json->>'$.message.role' IN ('MESSAGE_ROLE_ASSISTANT','MESSAGE_ROLE_CHILD_REPORT'))
	BEGIN
	    UPDATE sessions SET
	        attention_seq = iif(NEW.kind != 'usage_updated', NEW.seq, attention_seq),
	        context_used = iif(NEW.kind = 'usage_updated', max(0,coalesce(CAST(NEW.event_json->>'$.usageUpdated.contextUsed' AS INTEGER),0)), context_used),
	        context_size = iif(NEW.kind = 'usage_updated', max(0,coalesce(CAST(NEW.event_json->>'$.usageUpdated.contextSize' AS INTEGER),0)), context_size)
	    WHERE id = NEW.session_id;
	END;
	DROP TABLE active_scopes;
	CREATE TABLE pending_reports(id INTEGER PRIMARY KEY, to_session_id TEXT REFERENCES sessions(id), body_text TEXT) STRICT;
	CREATE INDEX idx_pending_reports_target ON pending_reports(to_session_id,id);
	CREATE TRIGGER clear_finished_requests AFTER UPDATE OF lifecycle ON sessions
	BEGIN DELETE FROM pending_reports WHERE to_session_id=NEW.id; END;
	CREATE VIEW session_snapshots AS SELECT id,host_id,lifecycle,created_at_ms,'{}' AS snapshot FROM sessions;
	PRAGMA user_version=1;`
	for name, ddl := range map[string]string{
		"prototype sessions": "CREATE TABLE sessions(id TEXT PRIMARY KEY, failure_message TEXT); INSERT INTO sessions VALUES ('s','previous failure')",
		"legacy event kinds": `CREATE TABLE events(seq INTEGER PRIMARY KEY, kind TEXT CHECK(kind IN ('interaction_open','exit')), payload_json TEXT);
			INSERT INTO events VALUES(1, 'exit', '{}')`,
		"partial v0": "CREATE TABLE sessions(end_reason,lifecycle,active_turn); CREATE TABLE events(seq,event_json)",
		"missing v0 column": `CREATE TABLE sessions(end_reason,lifecycle,active_turn); CREATE TABLE events(seq,item_id);
			CREATE TABLE pending_interactions(x); CREATE TABLE pending_reports(x)`,
		"foreign v1":          "CREATE TABLE foreign_data(x); PRAGMA user_version=1",
		"missing v1 column":   v1 + "ALTER TABLE pending_reports DROP COLUMN body_text;",
		"foreign v2":          "CREATE TABLE foreign_data(x); PRAGMA user_version=2",
		"v1 as v2":            v1 + "PRAGMA user_version=2;",
		"missing v2 column":   v2 + "ALTER TABLE active_scopes RENAME COLUMN opening_seq TO other;",
		"v2 as v3":            v2 + "PRAGMA user_version=3;",
		"missing view":        schema + "DROP VIEW session_snapshots;",
		"extra table":         schema + "CREATE TABLE foreign_data(x);",
		"v2 as v4":            v2 + "PRAGMA user_version=4;",
		"v4 as v5":            v4 + "PRAGMA user_version=5;",
		"missing v5 column":   v5 + "ALTER TABLE sessions RENAME COLUMN ack_seq TO other;",
		"v5 as v6":            v5 + "PRAGMA user_version=6;",
		"v6 as v5":            v6 + "PRAGMA user_version=5;",
		"missing v6 column":   v6 + "ALTER TABLE inputs RENAME COLUMN attachments_blob TO other;",
		"non-strict inputs":   strings.Replace(schema, ") STRICT;\n\nCREATE INDEX idx_inputs_session", ");\n\nCREATE INDEX idx_inputs_session", 1),
		"missing v7 refusal":  schema + "ALTER TABLE inputs RENAME COLUMN refusal_reason TO other;",
		"missing v7 worktree": strings.Replace(schema, "create_worktree", "other", -1),
		"future":              schema + "PRAGMA user_version=8;",
		"negative":            schema + "PRAGMA user_version=-1;",
	} {
		t.Run(name, func(t *testing.T) {
			path := seed(t, ddl)
			before, err := os.ReadFile(path)
			check(t, err)
			target := path
			if name == "future" {
				target = "file:" + path + "?_journal_mode=WAL"
			}
			if st, err := Open(target); err == nil {
				check(t, st.Close())
				t.Fatal("accepted foreign database")
			}
			after, err := os.ReadFile(path)
			check(t, err)
			equal(t, string(after) == string(before), true)
			_, err = os.Stat(path + "-wal")
			wantError(t, err, os.ErrNotExist)
		})
	}

	t.Run("v6 in-flight custody", func(t *testing.T) {
		const historical = `{ "message" : {"text":"unchanged", "legacy":true} }`
		db := database(t, seed(t, v6+`
		INSERT INTO sessions(id,client_launch_key,host_id,provider,profile_key,cwd,lifecycle,created_at_ms,updated_at_ms)
			VALUES ('h',NULL,'host','codex','p','/','ended',1,1),
			('j','key','host','codex','p','/','failed',1,1),
			('s',NULL,'host','codex','p','/','starting',1,1);
		UPDATE sessions SET active_turn='old',active_turn_started_ms=42 WHERE id='s';
		INSERT INTO events(seq,session_id,worker_seq,kind,event_json,ts_ms) VALUES (42,'s',7,'message','`+historical+`',1);
		INSERT INTO active_scopes VALUES('s','existing',42);
		INSERT INTO pending_interactions VALUES ('s','old',1,'{}',1);
		INSERT INTO inputs(input_id,session_id,text,state,incarnation,dispatch_seq,attachments_blob) VALUES
			('human','h','hello','queued',NULL,NULL,X'12030a0161'),
			('bot','j','hello','queued',NULL,NULL,NULL),
			('sent','s','running','dispatched',0,1,NULL),
			('next','s','queued','queued',NULL,NULL,NULL),
			('old','s','old','withdrawn',NULL,NULL,NULL);`))
		write(t, db, func(tx *Tx) {
			raw, err := value[string](tx.q.QueryRowContext(tx.ctx, "SELECT event_json FROM events WHERE seq=42 AND worker_seq=7"))
			check(t, err)
			equal(t, raw, historical)
			s, err := tx.GetSession("s")
			check(t, err)
			if s.Phase != pb.SessionPhase_SESSION_PHASE_STARTING || s.ActiveTurnId != "" || s.ActiveTurnStartedAtUnixMs != 0 || len(s.PendingInteractions) != 0 || len(s.ActiveScopes) != 1 || len(s.PendingInputs) != 1 || s.PendingInputs[0].InputId != "next" {
				t.Fatal(s)
			}
			in, err := tx.GetInput("", "sent", true, false)
			check(t, err)
			if in.State != pb.InputState_INPUT_STATE_UNKNOWN || in.Payload != nil || in.RefusalReason != "interrupted by v7 upgrade" {
				t.Fatal(in)
			}
			in, err = tx.GetInput("", "next", true, false)
			check(t, err)
			if in.Payload.GetText() != "queued" || in.State != pb.InputState_INPUT_STATE_QUEUED {
				t.Fatal(in)
			}
			in, err = tx.GetInput("", "old", true, false)
			check(t, err)
			if in.Payload != nil || in.State != pb.InputState_INPUT_STATE_WITHDRAWN {
				t.Fatal(in)
			}
			for _, id := range []string{"human", "bot"} {
				in, err = tx.GetInput("", id, true, id == "bot")
				check(t, err)
				if in.State != pb.InputState_INPUT_STATE_REFUSED || in.RefusalReason != "session ended before v7 upgrade" {
					t.Fatal(in)
				}
				if id == "human" {
					equal(t, in.Payload.Attachments[0].Filename, "a")
				} else {
					equal(t, in.Payload, nil)
				}
			}
		})
	})
	t.Run("v5 cursors and history", func(t *testing.T) {
		db := database(t, seed(t, v5+`
			DROP TRIGGER apply_worker_metadata;
			DROP TRIGGER apply_session_metrics;
			CREATE TRIGGER apply_worker_metadata AFTER INSERT ON events WHEN NEW.kind='turn_lifecycle'
			BEGIN UPDATE sessions SET attention_seq=NEW.seq WHERE id=NEW.session_id; END;
			CREATE TRIGGER apply_session_metrics AFTER INSERT ON events WHEN NEW.kind='error'
			BEGIN UPDATE sessions SET attention_seq=NEW.seq WHERE id=NEW.session_id; END;
			INSERT INTO sessions(id,host_id,provider,profile_key,cwd,lifecycle,created_at_ms,updated_at_ms)
			VALUES ('a','h','codex','p','/','active',1,1);
			INSERT INTO events(session_id,worker_seq,turn_id,kind,event_json,ts_ms) VALUES
			('a',NULL,'old','message','{"message":{"role":"MESSAGE_ROLE_USER","text":"old"}}',1),
			('a',1,'old','turn_lifecycle','{"turnLifecycle":{"stopped":true,"took":["legacy"]}}',2),
			('a',2,'','error','{"error":{}}',3);
			UPDATE sessions SET attention_seq=2,ack_seq=1;`))
		version, err := value[int](db.db.QueryRow("PRAGMA user_version"))
		check(t, err)
		equal(t, version, 7)
		write(t, db, func(tx *Tx) {
			acked, err := tx.AckSession("a", false, 0)
			check(t, err)
			equal(t, len(acked), 0)
			events, _, err := tx.ListEvents("a", 0, 0, 10)
			check(t, err)
			equal(t, events[0].GetMessage().Text, "old")
			equal(t, events[0].WorkerSeq, 0)
			equal(t, events[1].WorkerSeq, 1)
			equal(t, *TurnResult(events, 0, "old"), TurnCompletion{Answer: "stopped"})
			check(t, tx.AdmitQueued("a", uuid.NewString(), "new", nil, nil, "", nil))
			_, err = tx.FenceSubtreeClosing("a", false)
			check(t, err)
			appendFresh(t, tx, &pb.SessionEvent{SessionId: "a", WorkerSeq: 3, TurnId: "t",
				Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{Started: true}}})
			appendFresh(t, tx, &pb.SessionEvent{SessionId: "a", WorkerSeq: 4, TurnId: "t",
				Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{Stopped: true}}})
			appendFresh(t, tx, &pb.SessionEvent{SessionId: "a", WorkerSeq: 5, Payload: &pb.SessionEvent_Error{Error: &pb.ErrorEvent{}}})
			s, err := tx.GetSession("a")
			check(t, err)
			equal(t, s.AttentionSeq, int64(2))
			equal(t, s.AckSeq, int64(1))
			equal(t, s.PendingInputs[0].Preview, "new")
			equal(t, s.Phase, pb.SessionPhase_SESSION_PHASE_CLOSING)
		})
	})

	// Exercise trigger replacements and attention normalization across v2, v3, and v4.
	for name, ddl := range map[string]string{"v2": v2, "v3": v3, "v4": v4} {
		t.Run(name, func(t *testing.T) {
			extra := ""
			if name != "v2" {
				extra = `
				INSERT INTO sessions(id,host_id,provider,profile_key,cwd,lifecycle,client_launch_key,attention_seq,created_at_ms,updated_at_ms)
				VALUES ('j','h','codex','p','/','active','launch-1',99,1,1);
				INSERT INTO events(session_id,worker_seq,turn_id,kind,event_json,ts_ms) VALUES
				('j',1,'t','turn_lifecycle','{"turnLifecycle":{"started":true}}',1),
				('j',2,'t','turn_lifecycle','{"turnLifecycle":{}}',2),
				('j',3,'','error','{"error":{"message":"err"}}',3);`
			}
			path := seed(t, ddl+`
			DROP TRIGGER apply_worker_metadata;
			DROP TRIGGER apply_session_metrics;
			CREATE TRIGGER apply_worker_metadata AFTER INSERT ON events BEGIN SELECT 1; END;
			CREATE TRIGGER apply_session_metrics AFTER INSERT ON events WHEN NEW.kind='message'
			BEGIN UPDATE sessions SET attention_seq=NEW.seq WHERE id=NEW.session_id; END;
			INSERT INTO sessions(id,host_id,provider,profile_key,cwd,lifecycle,created_at_ms,updated_at_ms)
			VALUES ('old','h','codex','p','/','active',1,1);
			INSERT INTO events(session_id,kind,event_json,ts_ms) VALUES
			('old','message','{"message":{"role":"MESSAGE_ROLE_ASSISTANT"}}',1),
			('old','interaction_opened','{"interactionOpened":{"sessionId":"old","providerRequestId":"q"}}',2);`+extra)
			db := database(t, path)
			version, err := value[int](db.db.QueryRow("PRAGMA user_version"))
			check(t, err)
			equal(t, version, 7)
			attention := func(id string, want int) {
				t.Helper()
				got, err := value[int](db.db.QueryRow("SELECT attention_seq FROM sessions WHERE id=?", id))
				check(t, err)
				equal(t, got, want)
			}
			// Legacy commentary and interaction_opened normalize to 0 on upgrade.
			attention("old", 0)
			if name != "v2" {
				attention("j", 0)
			}
			_, err = db.db.Exec(`INSERT INTO events(session_id,worker_seq,turn_id,kind,event_json,ts_ms) VALUES
				('old',1,'t','turn_lifecycle','{"turnLifecycle":{"started":true}}',2),
				('old',2,'t','message','{"message":{"role":"MESSAGE_ROLE_ASSISTANT"}}',3);`)
			check(t, err)
			attention("old", 0)
			_, err = db.db.Exec(`INSERT INTO events(session_id,worker_seq,turn_id,kind,event_json,ts_ms)
				VALUES ('old',3,'t','turn_lifecycle','{"turnLifecycle":{}}',4);`)
			check(t, err)
			last, err := db.Read(t.Context()).LatestSeq()
			check(t, err)
			attention("old", int(last))
		})
	}

	ledger := func(db *sql.DB) string {
		t.Helper()
		rows, err := value[string](db.QueryRow("SELECT json_group_array(json_array(seq,hex(event_json)) ORDER BY seq) FROM events"))
		check(t, err)
		return rows
	}
	// Cutover seeds the cursor after migration. The next service start opens
	// the existing database in mode=rw, with an export table and a live ledger.
	restart := func(db *Store, path, id string) *Store {
		t.Helper()
		ctx := t.Context()
		last, err := db.Read(ctx).LatestSeq()
		check(t, err)
		_, err = db.db.Exec(`CREATE TABLE memory_export(id INTEGER PRIMARY KEY, through_seq INTEGER NOT NULL) STRICT;
			INSERT INTO memory_export SELECT 1,coalesce(max(seq),0) FROM events;`)
		check(t, err)
		check(t, db.Close())
		db = database(t, "file:"+path+"?mode=rw")
		through, err := db.MemoryThrough(ctx)
		check(t, err)
		equal(t, through, last)
		write(t, db, func(tx *Tx) {
			_, err := tx.AppendEvent(event(id, 0))
			check(t, err)
		})
		rows, more, err := db.Read(ctx).ListEvents("", through, 0, 1)
		check(t, err)
		equal(t, more, false)
		equal(t, len(rows), 1)
		equal(t, rows[0].Seq, last+1)
		equal(t, rows[0].GetMessage().Text, "hello")
		return db
	}
	path := seed(t, v2+`
	INSERT INTO sessions(id,host_id,provider,profile_key,cwd,lifecycle,created_at_ms,updated_at_ms)
	VALUES ('old','h','codex','p','/','active',1,1);
	INSERT INTO events(session_id,kind,event_json,ts_ms) VALUES
	('old','scope_lifecycle','{"sessionId":"old","scopeId":"running","scopeLifecycle":{"status":"SCOPE_STATUS_RUNNING"}}',1);`)
	db := database(t, path)
	version, err := value[int](db.db.QueryRow("PRAGMA user_version"))
	check(t, err)
	equal(t, version, 7)
	write(t, db, func(tx *Tx) {
		create(t, tx, "human", "")
		q := &pb.StartSessionRequest{ClientLaunchKey: "action", HostId: "h", ProfileKey: "p", Cwd: "/"}
		check(t, tx.CreateSession("j", q.Cwd, q, pb.Provider_PROVIDER_CODEX, ""))
		wantError(t, tx.CreateSession("duplicate", q.Cwd, q, pb.Provider_PROVIDER_CODEX, ""), ErrConflict)
	})
	// A v1 hub may still have the empty legacy table after cutover.
	_, err = db.db.Exec(`CREATE TABLE memory_export_quarantine(seq INTEGER PRIMARY KEY, status INTEGER NOT NULL, body TEXT NOT NULL) STRICT`)
	check(t, err)
	db = restart(db, path, "old")
	j, err := db.Read(t.Context()).SessionByLaunchKey("action")
	check(t, err)
	equal(t, j.SessionId, "j")
	equal(t, j.ClientLaunchKey, "action")
	preserved, err := db.Read(t.Context()).HumanRoot("old")
	check(t, err)
	equal(t, preserved.ActiveScopes[0].ScopeId, "running")
	equal(t, preserved.ClientLaunchKey, "")
	wantError(t, db.Read(t.Context()).RequireJarvis("human"), ErrNotFound)

	path = seed(t, v1+`
	INSERT INTO sessions(id,parent_id,host_id,provider,profile_key,cwd,lifecycle,read_seq,created_at_ms,updated_at_ms)
	VALUES ('root',NULL,'h','codex','p','/','active',0,1,1), ('child','root','h','codex','p','/','ended',7,2,2);
	INSERT INTO pending_reports VALUES(1,'root','obsolete');
	INSERT INTO events(seq,session_id,kind,event_json,ts_ms) VALUES
	(3,'root','message','{ "message": {"role":"MESSAGE_ROLE_CHILD_REPORT"} }',1),
	(7,'child','session_exited','{"sessionExited":{"reason":"signal SIGTERM"}}',2),
	(9,'child','message','{"message":{"role":"MESSAGE_ROLE_ASSISTANT"}}',3),
	(14,'child','session_exited','{"scopeId":"s","sessionExited":{}}',4),
	(15,'child','session_exited','{"sessionExited": {"ok":true}}',4);
	UPDATE sessions SET native_id='thread' WHERE id='child';`)
	old, err := sql.Open("sqlite", path)
	check(t, err)
	before := ledger(old)
	check(t, old.Close())
	db = database(t, path)
	equal(t, ledger(db.db), before)
	var violations, retired, attention int
	check(t, db.db.QueryRow(`SELECT user_version,(SELECT count(*) FROM pragma_foreign_key_check),
		(SELECT count(*) FROM sqlite_schema WHERE name IN ('pending_reports','idx_pending_reports_target')),
		(SELECT attention_seq FROM sessions WHERE id='child') FROM pragma_user_version`).Scan(&version, &violations, &retired, &attention))
	equal(t, version, 7)
	equal(t, violations+retired, 0)
	equal(t, attention, 7)
	r := db.Read(t.Context())
	child, err := r.GetSession("child")
	check(t, err)
	equal(t, child.AttentionSeq, int64(7))
	equal(t, child.AckSeq, int64(7))
	root, err := r.GetSession("root")
	check(t, err)
	equal(t, root.AttentionSeq, int64(0))
	events, _, err := r.ListEvents("root", 0, 0, 1)
	check(t, err)
	equal(t, events[0].GetMessage().Role, pb.MessageRole_MESSAGE_ROLE_UNSPECIFIED)
	write(t, db, func(tx *Tx) {
		e := &pb.SessionEvent{SessionId: "root", ScopeId: "s", Payload: &pb.SessionEvent_ScopeLifecycle{ScopeLifecycle: &pb.ScopeLifecycleEvent{Status: pb.ScopeStatus_SCOPE_STATUS_RUNNING}}}
		_, err := tx.AppendEvent(e)
		check(t, err)
		equal(t, e.Seq, int64(16))

		_, _, err = tx.ReopenSession(child)
		check(t, err)
		msg := event("child", 1)
		msg.Incarnation = child.Incarnation
		_, err = tx.AppendEvent(msg)
		check(t, err)
		child, err := tx.GetSession("child")
		check(t, err)
		equal(t, child.AttentionSeq > child.AckSeq, false)
	})
	s, err := restart(db, path, "root").Read(t.Context()).GetSession("root")
	check(t, err)
	equal(t, s.ActiveScopes[0].ScopeId, "s")

	// Restore the four v0 tables on disk. The old trigger and view must be replaced.
	v0 := v1 + `
	DROP TRIGGER apply_session_metrics;
	DROP TRIGGER apply_worker_metadata;
	DROP VIEW session_snapshots;
	ALTER TABLE sessions DROP COLUMN attention_seq;
	ALTER TABLE sessions DROP COLUMN active_turn_started_ms;
	ALTER TABLE sessions DROP COLUMN context_used;
	ALTER TABLE sessions DROP COLUMN context_size;
	ALTER TABLE events ADD COLUMN item_id TEXT NOT NULL DEFAULT '';
	CREATE VIEW session_snapshots AS SELECT id, '{"manualTitled":false}' AS snapshot FROM sessions;
	CREATE TRIGGER apply_worker_metadata AFTER INSERT ON events WHEN NEW.worker_seq IS NOT NULL
	BEGIN UPDATE sessions SET active_turn=NEW.turn_id WHERE id=NEW.session_id; END;
	PRAGMA user_version=0;`
	t.Run("v0 first matching end", func(t *testing.T) {
		db := database(t, seed(t, v0+`
		INSERT INTO sessions(id,host_id,provider,profile_key,cwd,lifecycle,created_at_ms,updated_at_ms)
		VALUES ('a','h','codex','p','/','active',1,1), ('b','h','codex','p','/','active',1,1);
		INSERT INTO events(session_id,worker_seq,turn_id,kind,event_json,ts_ms) VALUES
		('a',1,'t','turn_lifecycle','{"turnLifecycle":{"started":true}}',1),
		('a',2,'t','turn_lifecycle','{"turnLifecycle":{}}',2),
		('a',3,'t','turn_lifecycle','{"turnLifecycle":{}}',3),
		('a',4,'t','message','{"message":{"role":"MESSAGE_ROLE_ASSISTANT"}}',4),
		('b',1,'t','turn_lifecycle','{"turnLifecycle":{"started":true}}',5),
		('b',2,'','session_exited','{}',6),
		('b',3,'t','turn_lifecycle','{}',7),
		('b',4,'old','turn_lifecycle','{"turnLifecycle":{"started":true}}',8),
		('b',5,'new','turn_lifecycle','{"turnLifecycle":{"started":true}}',9),
		('b',6,'old','turn_lifecycle','{}',10),
		('b',7,'new','turn_lifecycle','{"scopeId":"s"}',11),
		('b',NULL,'new','turn_lifecycle','{}',12),
		('b',NULL,'','message','{"message":{"role":"MESSAGE_ROLE_CHILD_REPORT"}}',13),
		('a',5,'t','turn_lifecycle','{"turnLifecycle":{"started":true}}',14),
		('a',6,'','turn_lifecycle','{"turnLifecycle":{"started":true}}',15),
		('a',7,'other','turn_lifecycle','{}',16),
		('a',8,'t','turn_lifecycle','{}',17),
		('a',9,'t','turn_lifecycle','{}',18);`))
		for id, want := range map[string]int{"a": 17, "b": 6} {
			got, err := value[int](db.db.QueryRow("SELECT attention_seq FROM sessions WHERE id=?", id))
			check(t, err)
			equal(t, got, want)
		}
	})
	const history = `
	INSERT INTO sessions(id,host_id,provider,profile_key,cwd,lifecycle,active_turn,native_id,read_seq,created_at_ms,updated_at_ms)
	VALUES ('live','h','codex','p','/','active','turn','l',3,1,1),
	       ('woken','h','codex','p','/','active','','w',0,1,1),
	       ('failed','h','codex','p','/','failed','','f',0,1,1),
	       ('ended','h','claude','p','/','ended','','e',0,1,1),
	       ('kept','h','codex','p','/','ended','','k',0,1,1);
	INSERT INTO events(session_id,turn_id,kind,event_json,ts_ms) VALUES
	('live','','usage_updated','{"usageUpdated":{"contextUsed":"41","contextSize":"99"}}',1),
	('live','turn','turn_lifecycle','{"turnLifecycle":{"started":true}}',2),
	('live','','session_exited','{"sessionExited":{}}',3),
	('live','turn','turn_lifecycle','{"turnLifecycle":{"started":true}}',44),
	('live','','message','{"message":{"role":"MESSAGE_ROLE_CHILD_REPORT"}}',5),
	('failed','','usage_updated','{"usageUpdated":{"contextUsed":"60","contextSize":"80"}}',6),
	('failed','','session_exited','{"sessionExited":{}}',7),
	('failed','','session_exited','{"sessionExited":{}}',8),
	('ended','','tool_call','{"itemId":"tool","toolCall":{"detailJson":"{}","status":"TOOL_CALL_STATUS_PENDING"}}',9),
	('ended','','usage_updated','{"usageUpdated":{"inputTokens":"12","outputTokens":"1","cachedTokens":"7"}}',10),
	('ended','','message','{"sessionId":"ended","message":{"role":"MESSAGE_ROLE_USER","attachments":[{"filename":"a","mimeType":"text/plain","sha256":"old","sizeBytes":"3"}]}}',11),
	('ended','','session_exited','{"sessionExited":{}}',12),
	('kept','','usage_updated','{"usageUpdated":{"contextUsed":"15","contextSize":"80"}}',13),
	('kept','','session_exited','{"sessionExited":{}}',14),
	('woken','','usage_updated','{"usageUpdated":{"contextUsed":"10","contextSize":"50"}}',15),
	('woken','','session_exited','{"sessionExited":{}}',16),
	('woken','','usage_updated','{"usageUpdated":{"contextUsed":"27","contextSize":"120"}}',17);
	INSERT INTO events(session_id,turn_id,item_id,kind,event_json,ts_ms) VALUES
	('live','turn','call','interaction_opened','{"sessionId":"live","itemId":"call","interactionOpened":{"sessionId":"live","providerRequestId":"q","permission":{"toolCallId":"call"}}}',18);`
	path = seed(t, v0+history)
	old, err = sql.Open("sqlite", path)
	check(t, err)
	before = ledger(old)
	// A dangling parent survives the ledger copy. The final foreign key check
	// must roll back all upgrades, including the v0 column changes.
	_, err = old.Exec("UPDATE sessions SET parent_id='missing' WHERE id='woken'")
	check(t, err)
	if st, err := Open(path); err == nil {
		check(t, st.Close())
		t.Fatal("committed broken foreign key")
	}
	equal(t, ledger(old), before)
	var item, queue int
	check(t, old.QueryRow(`SELECT user_version, (SELECT count(*) FROM pragma_table_info('events') WHERE name='item_id'),
		(SELECT count(*) FROM sqlite_schema WHERE name='pending_reports') FROM pragma_user_version`).Scan(&version, &item, &queue))
	equal(t, version, 0)
	equal(t, item, 1)
	equal(t, queue, 1)
	_, err = old.Exec("UPDATE sessions SET parent_id='live' WHERE id='woken'")
	check(t, err)
	check(t, old.Close())
	db = database(t, path)
	equal(t, ledger(db.db), before)
	version, err = value[int](db.db.QueryRow("PRAGMA user_version"))
	check(t, err)
	equal(t, version, 7)
	r = db.Read(t.Context())
	live, err := r.GetSession("live")
	check(t, err)
	equal(t, live.Incarnation, int64(3))
	equal(t, live.ActiveTurnId, "turn")
	equal(t, live.ActiveTurnStartedAtUnixMs, int64(44))
	equal(t, live.PendingInteractions[0].GetPermission().ToolCallId, "call")
	equal(t, live.AttentionSeq, int64(3))
	equal(t, live.AckSeq, int64(3))
	woken, err := r.GetSession("woken")
	check(t, err)
	equal(t, woken.AttentionSeq, int64(16))
	equal(t, woken.AckSeq, int64(0))
	count, err := value[int](db.db.QueryRow("SELECT count(*) FROM pragma_table_info('events') WHERE name='item_id'"))
	check(t, err)
	equal(t, count, 0)
	for _, id := range []string{"live", "woken", "failed", "ended", "kept"} {
		s, err := r.GetSession(id)
		check(t, err)
		equal(t, s.ContextUsed, map[string]int64{"woken": 27, "kept": 15}[id])
		equal(t, s.ContextSize, map[string]int64{"woken": 120, "kept": 80}[id])
	}
	events, more, err := r.ListEvents("", 0, 0, 20)
	check(t, err)
	equal(t, more, false)
	equal(t, len(events), 18)
	equal(t, events[4].GetMessage().Role, pb.MessageRole_MESSAGE_ROLE_UNSPECIFIED)
	equal(t, events[8].ItemId, "tool")
	equal(t, events[8].GetToolCall().Status, pb.ToolCallStatus_TOOL_CALL_STATUS_UNSPECIFIED)
	equal(t, events[9].GetUsageUpdated().ContextUsed, int64(0))
	att := events[10].GetMessage().Attachments[0]
	equal(t, att.Filename, "a")
	equal(t, att.MimeType, "text/plain")
	equal(t, att.Sha256, "old")
	equal(t, events[17].ItemId, "call")
	equal(t, events[17].GetInteractionOpened().GetPermission().ToolCallId, "call")
	db = restart(db, path, "live")
	r = db.Read(t.Context())
	write(t, db, func(tx *Tx) {
		e := &pb.SessionEvent{SessionId: "live", WorkerSeq: 1, TurnId: "turn", Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{}}}
		_, err := tx.AppendEvent(e)
		check(t, err)
		// Empty turn_id on started=true must not leave nonzero active_turn_started_ms on an idle row.
		blank := &pb.SessionEvent{SessionId: "live", WorkerSeq: 2, TsUnixMs: 99, Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{Started: true}}}
		_, err = tx.AppendEvent(blank)
		check(t, err)
		s, err := tx.GetSession("live")
		check(t, err)
		equal(t, s.ActiveTurnId, "")
		equal(t, s.ActiveTurnStartedAtUnixMs, int64(0))
	})
	_, err = db.db.Exec(`DROP VIEW session_snapshots; CREATE VIEW session_snapshots AS
		SELECT *, '{"unknown":1}' AS snapshot FROM sessions`)
	check(t, err)
	if _, err = r.GetSession("live"); err == nil {
		t.Fatal("accepted unknown snapshot field")
	}
	if _, err = r.ListSessions(false, 0); err == nil {
		t.Fatal("listed unknown snapshot field")
	}
}

func TestReadTxSnapshot(t *testing.T) {
	s := database(t, filepath.Join(t.TempDir(), "snapshot.db"))
	write(t, s, func(tx *Tx) { create(t, tx, "a", "") })
	check(t, s.ReadTx(t.Context(), func(r Reader) error {
		seq, err := r.LatestSeq()
		check(t, err)
		equal(t, seq, int64(0))
		write(t, s, func(tx *Tx) {
			e := &pb.SessionEvent{SessionId: "a", WorkerSeq: 1, Payload: &pb.SessionEvent_Error{Error: &pb.ErrorEvent{}}}
			_, err := tx.AppendEvent(e)
			check(t, err)
		})
		rows, err := r.ListSessions(false, 0)
		check(t, err)
		equal(t, rows[0].AttentionSeq, int64(0))
		return nil
	}))
	a, err := s.Read(t.Context()).GetSession("a")
	check(t, err)
	equal(t, a.AttentionSeq > a.AckSeq, true)
}

func TestInputConstraints(t *testing.T) {
	write(t, database(t, ":memory:"), func(tx *Tx) {
		create(t, tx, "a", "")
		bound(t, tx, "a")
		create(t, tx, "b", "")
		bound(t, tx, "b")
		check(t, tx.AdmitDispatched("a", "d", "prompt", nil, nil, "", nil, 0))
		wantError(t, tx.AdmitQueued("b", "d", "duplicate", nil, nil, "", nil), ErrConflict)
		wantError(t, tx.AdmitQueued("b", "", "empty", nil, nil, "", nil), ErrInvalidState)
		wantError(t, tx.exec("UPDATE inputs SET attachments_json='[' WHERE input_id='d'"), ErrInvalidState)
		wantError(t, tx.AdmitQueued("missing", "q", "orphan", nil, nil, "", nil), ErrInvalidState)
		wantError(t, tx.AdmitDispatched("a", "overlap", "prompt", nil, nil, "", nil, 0), ErrConflict)
		wantError(t, tx.exec(`INSERT INTO inputs(input_id,session_id,text,state,incarnation,dispatch_seq)
			VALUES ('second','a','text','unknown',1,1)`), ErrConflict)
		for _, state := range []string{"queued", "withdrawn", "dispatched", "unknown", "taken", "refused", "other"} {
			for _, inc := range []any{nil, -1, 0, 1} {
				for _, seq := range []any{nil, -1, 0, 1, 2, 3} {
					for _, blob := range [][]byte{nil, {1}} {
						err := tx.exec(`INSERT INTO inputs(input_id,session_id,text,state,incarnation,dispatch_seq,attachments_blob)
							VALUES ('case','b','text',?,?,?,?)`, state, inc, seq, blob)
						valid := false
						switch state {
						case "queued", "withdrawn":
							valid = inc == nil && seq == nil && (state == "withdrawn" || blob != nil)
						case "dispatched", "unknown", "taken", "refused":
							valid = inc != nil && inc.(int) >= 0 && seq != nil && seq.(int) > 0 && (state != "taken" || blob == nil) || state == "refused" && inc == nil && seq == nil
						}
						if valid {
							check(t, err)
							check(t, tx.exec("DELETE FROM inputs WHERE input_id='case'"))
						} else if err != ErrInvalidState {
							t.Fatalf("%s inc=%v seq=%v blob=%v: got %v", state, inc, seq, blob, err)
						}
					}
				}
			}
		}
	})
}

func TestInputTake(t *testing.T) {
	write(t, database(t, ":memory:"), func(tx *Tx) {
		create(t, tx, "a", "")
		bound(t, tx, "a")
		create(t, tx, "b", "")
		id := "abcdefab-cdef-4abc-8def-abcdefabcdef"
		meta := []*pb.AttachmentMeta{{Filename: "file", MimeType: "text/plain", SizeBytes: 3, Sha256: "digest"}}
		check(t, tx.AdmitDispatched("a", id, "hello", meta, nil, "next", new("high"), 0))
		encoded, err := value[bool](tx.q.QueryRowContext(tx.ctx, `SELECT attachments_json->>'$[0].mimeType'='text/plain'
			AND attachments_json->>'$[0].sizeBytes'='3' FROM inputs WHERE input_id=?`, id))
		check(t, err)
		equal(t, encoded, true)
		forged := event("a", 1)
		forged.TurnId = "t"
		forged.GetMessage().Role = pb.MessageRole_MESSAGE_ROLE_USER
		forged.GetMessage().InputId = id
		fresh, err := tx.AppendEvent(forged)
		wantError(t, err, ErrInvalidState)
		equal(t, fresh, false)
		last, err := tx.LatestSeq()
		check(t, err)
		equal(t, last, int64(0))
		state, err := tx.InputState("a", id)
		check(t, err)
		equal(t, state, pb.InputState_INPUT_STATE_DISPATCHED)

		appendFresh(t, tx, event("a", 1))
		for _, e := range []*pb.SessionEvent{
			takeEvent("a", id, "t", 0),
			takeEvent("a", id, "t", -1),
			takeEvent("a", id, "", 1),
			takeEvent("a", "", "t", 1),
			takeEvent("a", "bad", "t", 1),
			takeEvent("a", strings.ToUpper(id), "t", 1),
			takeEvent("b", id, "t", 2),
			takeEvent("a", uuid.NewString(), "t", 2),
		} {
			fresh, err := tx.AppendEvent(e)
			wantError(t, err, ErrInvalidState)
			equal(t, fresh, false)
			equal(t, e.Seq, int64(0))
		}
		e := takeEvent("a", id, "t", 1)
		e.ScopeId = "child"
		_, err = tx.AppendEvent(e)
		wantError(t, err, ErrInvalidState)
		e.ScopeId, e.WorkerSeq, e.Incarnation = "", 2, 1
		_, err = tx.AppendEvent(e)
		wantError(t, err, ErrInvalidState)
		s, err := tx.GetSession("a")
		check(t, err)
		equal(t, s.Model, "")
		equal(t, s.PendingInputs[0].State, pb.InputState_INPUT_STATE_DISPATCHED)
		equal(t, e.GetInputTakenId(), id)
		e.Incarnation = 0
		appendFresh(t, tx, e)
		equal(t, e.Seq, int64(2))
		want := &pb.MessageEvent{Role: pb.MessageRole_MESSAGE_ROLE_USER, Text: "hello", InputId: id, Attachments: meta}
		equal(t, proto.Equal(e.GetMessage(), want), true)
		replay := takeEvent("a", id, "t", 2)
		fresh, err = tx.AppendEvent(replay)
		check(t, err)
		equal(t, fresh, false)
		equal(t, replay.Seq, e.Seq)
		equal(t, replay.GetInputTakenId(), id)
		_, err = tx.AppendEvent(takeEvent("a", id, "t", 3))
		wantError(t, err, ErrInvalidState)
		events, _, err := tx.ListEvents("a", 0, 0, 10)
		check(t, err)
		equal(t, len(events), 2)
		equal(t, proto.Equal(events[1], e), true)
		got, err := tx.GetInput("", id, false, false)
		check(t, err)
		equal(t, got.SessionId, "a")
		equal(t, got.InputId, id)
		equal(t, got.State, pb.InputState_INPUT_STATE_TAKEN)
		equal(t, got.TurnId, "t")
		_, err = tx.GetInput("b", id, false, false)
		wantError(t, err, ErrNotFound)
		state, err = tx.InputState("b", id)
		check(t, err)
		equal(t, state, pb.InputState_INPUT_STATE_UNSPECIFIED)
	})
}

func TestFailedTakeRetainsPayload(t *testing.T) {
	write(t, database(t, ":memory:"), func(tx *Tx) {
		create(t, tx, "a", "")
		bound(t, tx, "a")
		id := uuid.NewString()
		check(t, tx.AdmitDispatched("a", id, "prompt", nil, nil, "new", nil, 0))
		check(t, tx.exec(`CREATE TRIGGER reject_insert BEFORE INSERT ON events
			BEGIN SELECT raise(ABORT, 'failed insert'); END`))
		e := takeEvent("a", id, "turn", 1)
		original := e.Payload
		fenced, err := tx.Savepoint(func() error {
			fresh, err := tx.AppendEvent(e)
			equal(t, fresh, false)
			wantError(t, err, ErrInvalidState)
			return err
		})
		check(t, err)
		equal(t, fenced, true)
		equal(t, e.Payload, original)
		equal(t, e.GetInputTakenId(), id)
		s, err := tx.GetSession("a")
		check(t, err)
		equal(t, s.Model, "")
		equal(t, s.PendingInputs[0].State, pb.InputState_INPUT_STATE_DISPATCHED)
		check(t, tx.exec("DROP TRIGGER reject_insert"))
		appendFresh(t, tx, e)
		equal(t, e.GetMessage().InputId, id)
	})
}

func TestInputTakeFences(t *testing.T) {
	write(t, database(t, ":memory:"), func(tx *Tx) {
		for _, phase := range []pb.SessionPhase{pb.SessionPhase_SESSION_PHASE_ENDED, pb.SessionPhase_SESSION_PHASE_FAILED} {
			sid, id := phase.String(), uuid.NewString()
			create(t, tx, sid, "")
			appendFresh(t, tx, &pb.SessionEvent{SessionId: sid, WorkerSeq: 1, Payload: &pb.SessionEvent_NativeIdBound{NativeIdBound: &pb.NativeIdBoundEvent{NativeId: sid}}})
			check(t, tx.AdmitDispatched(sid, id, "stale", nil, nil, "wrong", new("high"), 0))
			reject := func(state pb.InputState) *pb.Session {
				t.Helper()
				before, err := tx.LatestSeq()
				check(t, err)
				fresh, err := tx.AppendEvent(takeEvent(sid, id, "t", 2))
				wantError(t, err, ErrInvalidState)
				equal(t, fresh, false)
				after, err := tx.LatestSeq()
				check(t, err)
				equal(t, after, before)
				got, err := tx.InputState(sid, id)
				check(t, err)
				equal(t, got, state)
				s, err := tx.GetSession(sid)
				check(t, err)
				equal(t, s.Model, "")
				equal(t, s.Effort, "")
				return s
			}
			// Exercise the lifecycle and exit fences independently, without a savepoint.
			check(t, tx.FinishSession(sid, phase, "closed"))
			_, _, err := tx.ReopenSession(reject(pb.InputState_INPUT_STATE_DISPATCHED))
			wantError(t, err, ErrInvalidState)
			check(t, tx.DemoteSessionDispatched(sid))
			_, _, err = tx.ReopenSession(reject(pb.InputState_INPUT_STATE_UNKNOWN))
			check(t, err)
			appendFresh(t, tx, &pb.SessionEvent{SessionId: sid, Payload: &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{}}})
			check(t, tx.FinishSession(sid, phase, "closed"))
			s := reject(pb.InputState_INPUT_STATE_UNKNOWN)
			_, _, err = tx.ReopenSession(s)
			check(t, err)
			reject(pb.InputState_INPUT_STATE_UNKNOWN)
			appendFresh(t, tx, &pb.SessionEvent{SessionId: sid, WorkerSeq: 2, Incarnation: s.Incarnation, Payload: &pb.SessionEvent_NativeIdBound{NativeIdBound: &pb.NativeIdBoundEvent{NativeId: sid}}})
			other := uuid.NewString()
			check(t, tx.AdmitDispatched(sid, other, "fresh", nil, nil, "new", nil, s.Incarnation))
			e := takeEvent(sid, other, "next", 3)
			e.Incarnation = s.Incarnation
			appendFresh(t, tx, e)
			got, err := tx.GetInput(sid, other, false, false)
			check(t, err)
			equal(t, got.Incarnation, s.Incarnation)
			equal(t, got.TurnId, "next")
			owner, host, same, err := tx.RefuseInputByWorker(id, "invalid")
			check(t, err)
			equal(t, owner, sid)
			equal(t, host, "host")
			equal(t, same, false)
		}
	})
}

func TestAppendProvenanceAndClosing(t *testing.T) {
	write(t, database(t, ":memory:"), func(tx *Tx) {
		create(t, tx, "a", "")
		bound(t, tx, "a")
		reject := func(e *pb.SessionEvent) {
			t.Helper()
			fresh, err := tx.AppendEvent(e)
			wantError(t, err, ErrInvalidState)
			equal(t, fresh, false)
		}
		for _, tl := range []*pb.TurnLifecycleEvent{
			{Started: true, Stopped: true}, {Started: true, Failed: true}, {Stopped: true, Failed: true},
		} {
			reject(&pb.SessionEvent{SessionId: "a", WorkerSeq: 1, TurnId: "t", Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: tl}})
		}
		id := uuid.NewString()
		check(t, tx.AdmitDispatched("a", id, "prompt", nil, nil, "", nil, 0))
		seq := int64(0)
		for _, closing := range []bool{false, true} {
			if closing {
				_, err := tx.FenceSubtreeClosing("a", false)
				check(t, err)
			}
			for _, scope := range []string{"", "child"} {
				for _, role := range []pb.MessageRole{pb.MessageRole_MESSAGE_ROLE_USER, pb.MessageRole_MESSAGE_ROLE_ASSISTANT, pb.MessageRole_MESSAGE_ROLE_THOUGHT} {
					seq++
					e := event("a", seq)
					e.ScopeId = scope
					e.GetMessage().Role = role
					if scope == "" && role == pb.MessageRole_MESSAGE_ROLE_USER {
						reject(e)
						e.WorkerSeq = 0
						e.GetMessage().InputId = id
						reject(e)
					} else if closing && (scope != "" || role != pb.MessageRole_MESSAGE_ROLE_ASSISTANT) {
						reject(e)
					} else {
						appendFresh(t, tx, e)
					}
				}
			}
			seq++
			e := &pb.SessionEvent{SessionId: "a", WorkerSeq: seq, ScopeId: "sub", Payload: &pb.SessionEvent_InputRefusedId{InputRefusedId: id}}
			reject(e)
			e.Payload = &pb.SessionEvent_ToolCall{ToolCall: &pb.ToolCallEvent{}}
			e.ScopeId = ""
			if closing {
				reject(e)
			} else {
				appendFresh(t, tx, e)
			}
		}
		for _, started := range []bool{true, false} {
			seq++
			appendFresh(t, tx, &pb.SessionEvent{SessionId: "a", WorkerSeq: seq, TurnId: "t",
				Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{Started: started, Stopped: !started}}})
			s, err := tx.GetSession("a")
			check(t, err)
			equal(t, s.Phase, pb.SessionPhase_SESSION_PHASE_CLOSING)
			equal(t, s.ActiveTurnId == "t", started)
			if started {
				seq++
				appendFresh(t, tx, takeEvent("a", id, "t", seq))
			}
		}
		appendFresh(t, tx, &pb.SessionEvent{SessionId: "a", WorkerSeq: seq + 1, Payload: &pb.SessionEvent_Error{Error: &pb.ErrorEvent{}}})
		s, err := tx.GetSession("a")
		check(t, err)
		equal(t, s.AttentionSeq, s.AckSeq)
		check(t, tx.FinishSession("a", pb.SessionPhase_SESSION_PHASE_ENDED, "closed"))
		reject(event("a", seq+2))
	})
}

func TestBadEndClearsOnlyOwnedRequests(t *testing.T) {
	write(t, database(t, ":memory:"), func(tx *Tx) {
		for _, failed := range []bool{false, true} {
			id := uuid.NewString()
			create(t, tx, id, "")
			bound(t, tx, id)
			open := func(turn, request string, blocking bool, seq int64) {
				t.Helper()
				appendFresh(t, tx, &pb.SessionEvent{SessionId: id, WorkerSeq: seq, TurnId: turn,
					Payload: &pb.SessionEvent_InteractionOpened{InteractionOpened: &pb.Interaction{
						SessionId: id, ProviderRequestId: request, IsBlocking: blocking, Kind: &pb.Interaction_Permission{Permission: &pb.PermissionPrompt{}},
					}}})
			}
			open("prior", "keep", false, 1)
			appendFresh(t, tx, &pb.SessionEvent{SessionId: id, WorkerSeq: 2, TurnId: "prior", Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{}}})
			appendFresh(t, tx, &pb.SessionEvent{SessionId: id, WorkerSeq: 3, TurnId: "bad", Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{Started: true}}})
			open("bad", "q", true, 4)
			appendFresh(t, tx, &pb.SessionEvent{SessionId: id, WorkerSeq: 5, Payload: &pb.SessionEvent_TitleUpdated{TitleUpdated: &pb.TitleUpdatedEvent{Title: "changed"}}})
			s, err := tx.GetSession(id)
			check(t, err)
			equal(t, s.Phase, pb.SessionPhase_SESSION_PHASE_AWAITING_INTERACTION)
			equal(t, len(s.PendingInteractions), 2)
			appendFresh(t, tx, &pb.SessionEvent{SessionId: id, WorkerSeq: 6, TurnId: "bad",
				Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{Failed: failed, Stopped: !failed}}})
			s, err = tx.GetSession(id)
			check(t, err)
			equal(t, s.Phase, pb.SessionPhase_SESSION_PHASE_IDLE)
			equal(t, len(s.PendingInteractions), 1)
			equal(t, s.PendingInteractions[0].ProviderRequestId, "keep")
			turn, err := tx.OpeningTurn(id, 0, "q")
			check(t, err)
			equal(t, turn, "bad")
			_, err = tx.OpeningTurn(id, s.AttentionSeq, "q")
			wantError(t, err, ErrNotFound)
			// The worker claimed q before cancellation. Record the delayed acceptance on its opening turn.
			appendFresh(t, tx, &pb.SessionEvent{SessionId: id, TurnId: turn, Payload: &pb.SessionEvent_InteractionResolved{
				InteractionResolved: &pb.InteractionResolvedEvent{ProviderRequestId: "q", Disposition: pb.InteractionDisposition_INTERACTION_DISPOSITION_ACCEPTED}}})
			events, _, err := tx.ListEvents(id, 0, 0, 10)
			check(t, err)
			equal(t, len(events), 7)
			equal(t, events[6].TurnId, "bad")
			equal(t, events[6].GetInteractionResolved().Disposition, pb.InteractionDisposition_INTERACTION_DISPOSITION_ACCEPTED)
		}
	})
}

func TestQueueCustody(t *testing.T) {
	write(t, database(t, ":memory:"), func(tx *Tx) {
		create(t, tx, "a", "")
		bound(t, tx, "a")
		j := &pb.StartSessionRequest{HostId: "jarvis", ProfileKey: "p", Cwd: "/", ClientLaunchKey: "key"}
		check(t, tx.CreateSession("j", j.Cwd, j, pb.Provider_PROVIDER_CODEX, ""))
		_, err := tx.GetInput("", "", false, false)
		wantError(t, err, ErrInvalidState)
		_, err = tx.GetInput("j", "", false, false)
		wantError(t, err, ErrPermissionDenied)
		_, err = tx.GetInput("j", "", false, true)
		wantError(t, err, ErrNotFound)
		_, err = tx.GetInput("missing", "", false, false)
		wantError(t, err, ErrNotFound)
		inputID, q, err := tx.ClaimNextQueued("a", 0)
		check(t, err)
		equal(t, inputID, "")
		equal(t, q, nil)
		file, first, second := uuid.NewString(), uuid.NewString(), uuid.NewString()
		meta := []*pb.AttachmentMeta{
			{Filename: "a.bin", MimeType: "application/octet-stream", SizeBytes: 4, Sha256: "digest-a"},
			{Filename: "b.txt", MimeType: "text/plain", SizeBytes: 2, Sha256: "digest-b"},
		}
		uploads := []*pb.AttachmentUpload{
			{Filename: "a.bin", MimeType: "application/octet-stream", Data: []byte{0, 255, 127, 0}},
			{Filename: "b.txt", MimeType: "text/plain", Data: []byte("hi")},
		}
		check(t, tx.AdmitQueued("j", file, "", meta, uploads, "model", new("")))
		check(t, tx.AdmitQueued("a", first, "  first\r\nline  ", meta, uploads, "base", nil))
		check(t, tx.AdmitQueued("a", second, strings.Repeat("𐀀", 81), nil, []*pb.AttachmentUpload{}, "", nil))
		empty, err := value[bool](tx.q.QueryRowContext(tx.ctx,
			"SELECT attachments_blob=X'' AND attachments_json='[]' FROM inputs WHERE input_id=?", second))
		check(t, err)
		equal(t, empty, true)
		s, err := tx.GetSession("j")
		check(t, err)
		equal(t, s.PendingInputs[0].Preview, "[attachment]")
		_, err = tx.GetInput("", file, false, false)
		wantError(t, err, ErrPermissionDenied)
		sid, w, err := tx.WithdrawInput(file, false)
		wantError(t, err, ErrPermissionDenied)
		equal(t, sid, "")
		equal(t, w, nil)
		_, _, err = tx.WithdrawInput(first, true)
		wantError(t, err, ErrPermissionDenied)
		sid, w, err = tx.WithdrawInput(file, true)
		check(t, err)
		equal(t, sid, "j")
		equal(t, proto.Equal(w, &pb.InputPayload{Attachments: uploads, Model: "model", Effort: new("")}), true)
		sid, w, err = tx.WithdrawInput(file, true)
		wantError(t, err, ErrInvalidState)
		equal(t, sid, "")
		equal(t, w, nil)
		res, err := tx.GetInput("j", "", false, true)
		check(t, err)
		equal(t, res.InputId, file)
		equal(t, res.State, pb.InputState_INPUT_STATE_WITHDRAWN)
		equal(t, res.TurnId, "")
		inputID, q, err = tx.ClaimNextQueued("j", 0)
		check(t, err)
		equal(t, inputID, "")
		equal(t, q, nil)
		for range 30 {
			check(t, tx.AdmitQueued("a", uuid.NewString(), "text", nil, nil, "", nil))
		}
		wantError(t, tx.AdmitQueued("a", uuid.NewString(), "overflow", nil, nil, "", nil), ErrLimitExceeded)
		last := uuid.NewString()
		check(t, tx.AdmitDispatched("a", last, "steer", nil, nil, "", nil, 0))
		s, err = tx.GetSession("a")
		check(t, err)
		equal(t, len(s.PendingInputs), 33)
		equal(t, s.PendingInputs[0].InputId, first)
		equal(t, s.PendingInputs[0].State, pb.InputState_INPUT_STATE_QUEUED)
		equal(t, s.PendingInputs[0].Preview, "first  line")
		equal(t, len(s.PendingInputs[1].Preview), 320)
		equal(t, s.PendingInputs[32].State, pb.InputState_INPUT_STATE_DISPATCHED)
		res, err = tx.GetInput("a", "", false, false)
		check(t, err)
		equal(t, res.InputId, last)
		inputID, q, err = tx.ClaimNextQueued("a", 0)
		wantError(t, err, ErrConflict)
		equal(t, inputID, "")
		equal(t, q, nil)
		changed, err := tx.RefuseInputByEvent("a", last, 0)
		check(t, err)
		equal(t, changed, true)
		wantError(t, tx.AdmitDispatched("a", uuid.NewString(), "over cap", nil, nil, "", nil, 0), ErrLimitExceeded)
		inputID, q, err = tx.ClaimNextQueued("a", 0)
		check(t, err)
		equal(t, inputID, first)
		equal(t, proto.Equal(q, &pb.InputPayload{Text: "  first\r\nline  ", Attachments: uploads, Model: "base"}), true)
		_, _, err = tx.WithdrawInput(first, false)
		wantError(t, err, ErrInvalidState)
		blobs, err := value[int](tx.q.QueryRowContext(tx.ctx, "SELECT count(attachments_blob) FROM inputs"))
		check(t, err)
		equal(t, blobs, 33)
		appendFresh(t, tx, takeEvent("a", first, "turn", 1))
		events, _, err := tx.ListEvents("a", 0, 0, 10)
		check(t, err)
		equal(t, len(events), 1)
		equal(t, proto.Equal(events[0].GetMessage(), &pb.MessageEvent{
			Role: pb.MessageRole_MESSAGE_ROLE_USER, InputId: first, Text: q.Text, Attachments: meta,
		}), true)
		inputID, q, err = tx.ClaimNextQueued("a", 0)
		check(t, err)
		equal(t, inputID, second)
		equal(t, len(q.Attachments), 0)
		s, err = tx.GetSession("a")
		check(t, err)
		equal(t, len(s.PendingInputs), 32)
	})
}

func TestLateTakePreservesNewerSettings(t *testing.T) {
	write(t, database(t, ":memory:"), func(tx *Tx) {
		create(t, tx, "s", "")
		bound(t, tx, "s")
		a, b := uuid.NewString(), uuid.NewString()
		check(t, tx.AdmitDispatched("s", a, "first", nil, nil, "old", new("low"), 0))
		_, _, err := tx.DemoteInputDispatched(a, "timeout")
		check(t, err)
		state, err := tx.InputState("s", a)
		check(t, err)
		equal(t, state, pb.InputState_INPUT_STATE_UNKNOWN)
		check(t, tx.AdmitDispatched("s", b, "second", nil, nil, "new", new("high"), 0))
		appendFresh(t, tx, takeEvent("s", b, "b", 1))
		appendFresh(t, tx, takeEvent("s", a, "a", 2))
		s, err := tx.GetSession("s")
		check(t, err)
		equal(t, s.Model, "new")
		equal(t, s.Effort, "high")
		state, err = tx.InputState("s", a)
		check(t, err)
		equal(t, state, pb.InputState_INPUT_STATE_TAKEN)
		events, _, err := tx.ListEvents("s", 0, 0, 10)
		check(t, err)
		equal(t, len(events), 2)
		equal(t, events[0].GetMessage().GetInputId(), b)
		equal(t, events[1].GetMessage().GetInputId(), a)
		equal(t, events[1].GetMessage().GetText(), "first")
	})
	t.Run("same-turn steer", func(t *testing.T) {
		write(t, database(t, ":memory:"), func(tx *Tx) {
			q := &pb.StartSessionRequest{HostId: "host", ProfileKey: "profile", Model: "m0", Effort: "high"}
			check(t, tx.CreateSession("s", "/src", q, pb.Provider_PROVIDER_CODEX, "s"))
			bound(t, tx, "s")
			a, b := uuid.NewString(), uuid.NewString()
			check(t, tx.AdmitDispatched("s", a, "first", nil, nil, "m1", nil, 0))
			_, _, err := tx.DemoteInputDispatched(a, "timeout")
			check(t, err)
			check(t, tx.AdmitDispatched("s", b, "steer", nil, nil, "", nil, 0))
			appendFresh(t, tx, takeEvent("s", b, "turn", 1))
			appendFresh(t, tx, takeEvent("s", a, "turn", 2))
			s, err := tx.GetSession("s")
			check(t, err)
			equal(t, s.Model, "m1")
			equal(t, s.Effort, "")
		})
	})
}

func TestUnsettledPayload(t *testing.T) {
	write(t, database(t, ":memory:"), func(tx *Tx) {
		id := uuid.NewString()
		create(t, tx, "a", "")
		bound(t, tx, "a")
		check(t, tx.AdmitDispatched("a", id, "text", nil, nil, "", nil, 0))
		_, err := tx.DismissInput(id)
		wantError(t, err, ErrInvalidState)
		_, _, err = tx.DemoteInputDispatched(id, "timed out")
		check(t, err)
		for range 2 {
			_, err = tx.DismissInput(id)
			check(t, err)
		}
		appendFresh(t, tx, takeEvent("a", id, "turn", 1))
		in, err := tx.GetInput("a", id, true, false)
		check(t, err)
		if in.State != pb.InputState_INPUT_STATE_TAKEN || in.Payload != nil || in.RefusalReason != "" || in.TurnId != "turn" {
			t.Fatal(in)
		}
		_, err = tx.DismissInput(id)
		wantError(t, err, ErrInvalidState)
		check(t, tx.AdmitQueued("a", "save", "draft", nil, nil, "m", new("")))
		_, _, err = tx.WithdrawInput("save", false)
		check(t, err)
		in, err = tx.GetInput("a", "save", false, false)
		check(t, err)
		equal(t, in.Payload, nil)
		in, err = tx.GetInput("a", "save", true, false)
		check(t, err)
		equal(t, proto.Equal(in.Payload, &pb.InputPayload{Text: "draft", Model: "m", Effort: new("")}), true)
		reason := strings.Repeat("a", 511)
		check(t, tx.FinishSession("a", pb.SessionPhase_SESSION_PHASE_FAILED, reason+"é"))
		list, err := tx.ListSessions(false, 0)
		check(t, err)
		equal(t, len(list), 0)
		list, err = tx.ListSessions(true, 0)
		check(t, err)
		equal(t, len(list), 1)
		equal(t, list[0].EndReason, reason)
		_, err = tx.DismissInput("save")
		check(t, err)
		list, err = tx.ListSessions(true, 0)
		check(t, err)
		equal(t, len(list), 0)
	})
}

func TestJarvisDispatchDropsPayload(t *testing.T) {
	write(t, database(t, ":memory:"), func(tx *Tx) {
		q := &pb.StartSessionRequest{HostId: "host", ProfileKey: "p", ClientLaunchKey: "key"}
		check(t, tx.CreateSession("j", "/", q, pb.Provider_PROVIDER_CODEX, ""))
		check(t, tx.AdmitQueued("j", "first", "initial", nil, nil, "", nil))
		_, err := tx.DismissInput("first")
		wantError(t, err, ErrPermissionDenied)
		bound(t, tx, "j")
		_, payload, err := tx.ClaimNextQueued("j", 0)
		check(t, err)
		equal(t, payload.Text, "initial")
		_, _, _, err = tx.RefuseInputByWorker("first", "gone")
		check(t, err)
		check(t, tx.AdmitDispatched("j", "direct", "text", nil, nil, "", nil, 0))
		for _, id := range []string{"first", "direct"} {
			in, err := tx.GetInput("j", id, true, true)
			check(t, err)
			equal(t, in.Payload, nil)
		}
	})
}

func TestInputErrorsReturnNoPayload(t *testing.T) {
	write(t, database(t, ":memory:"), func(tx *Tx) {
		create(t, tx, "a", "")
		bound(t, tx, "a")
		id := uuid.NewString()
		check(t, tx.AdmitQueued("a", id, "prompt", nil, nil, "", nil))
		check(t, tx.exec(`CREATE TRIGGER reject_withdrawal BEFORE UPDATE ON inputs WHEN NEW.state='withdrawn'
			BEGIN SELECT raise(ABORT, 'failed withdrawal'); END`))
		sid, p, err := tx.WithdrawInput(id, false)
		wantError(t, err, ErrInvalidState)
		equal(t, sid, "")
		equal(t, p, nil)

		// Force the turn lookup to miss after the input lookup succeeds.
		_, _, err = tx.ClaimNextQueued("a", 0)
		check(t, err)
		check(t, tx.exec("UPDATE inputs SET state='taken',attachments_blob=NULL WHERE input_id=?", id))
		got, err := tx.GetInput("a", id, false, false)
		wantError(t, err, ErrNotFound)
		equal(t, got, nil)
	})
}

func TestDispatchOrderAndRecovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.sqlite")
	db := database(t, path)
	a, b, d := uuid.NewString(), uuid.NewString(), uuid.NewString()
	other := uuid.NewString()
	write(t, db, func(tx *Tx) {
		create(t, tx, "s", "")
		bound(t, tx, "s")
		create(t, tx, "other", "")
		bound(t, tx, "other")
		check(t, tx.exec("UPDATE sessions SET host_id='elsewhere' WHERE id='other'"))
		check(t, tx.AdmitDispatched("s", a, "a", nil, nil, "", nil, 0))
		check(t, tx.AdmitQueued("s", b, "b", nil, []*pb.AttachmentUpload{{Data: []byte("file")}}, "", nil))
		check(t, tx.AdmitDispatched("other", other, "other", nil, nil, "", nil, 0))
		refs, err := tx.DemoteHostDispatched("host")
		check(t, err)
		equal(t, len(refs), 1)
		equal(t, refs[0], "s")
		state, err := tx.InputState("other", other)
		check(t, err)
		equal(t, state, pb.InputState_INPUT_STATE_DISPATCHED)
		// d overtakes queued b. After restart, b will dispatch last.
		check(t, tx.AdmitDispatched("s", d, "d", nil, nil, "", nil, 0))
	})
	check(t, db.Close())
	write(t, database(t, path), func(tx *Tx) {
		check(t, tx.RecoverDispatched())
		state, err := tx.InputState("other", other)
		check(t, err)
		equal(t, state, pb.InputState_INPUT_STATE_UNKNOWN)
		unresolved := func(inc int64, want bool) {
			t.Helper()
			got, err := tx.HasUnresolvedUnknown("s", inc)
			check(t, err)
			equal(t, got, want)
		}
		unresolved(0, true)
		unresolved(1, false)
		appendFresh(t, tx, takeEvent("s", a, "first", 1))
		unresolved(0, true)
		inputID, q, err := tx.ClaimNextQueued("s", 0)
		check(t, err)
		equal(t, inputID, b)
		equal(t, string(q.Attachments[0].Data), "file")
		unresolved(0, true)
		appendFresh(t, tx, takeEvent("s", b, "later", 2))
		unresolved(0, false)
		state, err = tx.InputState("s", d)
		check(t, err)
		equal(t, state, pb.InputState_INPUT_STATE_UNKNOWN)
		for _, c := range []struct {
			sid, id string
			inc     int64
			want    bool
		}{
			{"other", d, 0, false}, {"s", d, 1, false}, {"s", a, 0, false}, {"s", d, 0, true}, {"s", d, 0, false},
		} {
			got, err := tx.RefuseInputByEvent(c.sid, c.id, c.inc)
			check(t, err)
			equal(t, got, c.want)
		}
		check(t, tx.DemoteSessionDispatched("s"))
	})
}

func TestWorkerRefusal(t *testing.T) {
	db := database(t, ":memory:")
	id := uuid.NewString()
	write(t, db, func(tx *Tx) {
		create(t, tx, "a", "")
		bound(t, tx, "a")
		check(t, tx.AdmitDispatched("a", id, "prompt", nil, nil, "", nil, 0))
	})
	err := db.WriteTx(t.Context(), func(tx *Tx) (func(), error) {
		sid, host, same, err := tx.RefuseInputByWorker(id, "invalid")
		check(t, err)
		equal(t, sid, "a")
		equal(t, host, "host")
		equal(t, same, true)
		return nil, ErrPermissionDenied
	})
	wantError(t, err, ErrPermissionDenied)
	write(t, db, func(tx *Tx) {
		for range 2 {
			sid, host, err := tx.DemoteInputDispatched(id, "timeout")
			check(t, err)
			equal(t, sid, "a")
			equal(t, host, "host")
		}
		for _, want := range []string{"a", ""} {
			sid, _, _, err := tx.RefuseInputByWorker(id, "invalid")
			check(t, err)
			equal(t, sid, want)
		}
		sid, host, err := tx.DemoteInputDispatched(id, "timeout")
		check(t, err)
		equal(t, sid, "")
		equal(t, host, "")
		res, err := tx.GetInput("a", id, false, false)
		check(t, err)
		equal(t, res.State, pb.InputState_INPUT_STATE_REFUSED)
		_, err = tx.AppendEvent(takeEvent("a", id, "t", 1))
		wantError(t, err, ErrInvalidState)
		last, err := tx.LatestSeq()
		check(t, err)
		equal(t, last, int64(0))
	})
}

func TestIdleTurnQueries(t *testing.T) {
	write(t, database(t, ":memory:"), func(tx *Tx) {
		create(t, tx, "s", "")
		bound(t, tx, "s")
		idle := func(inc int64, promotable string, parked bool) {
			t.Helper()
			got, err := tx.PromotableTurn("s", inc)
			check(t, err)
			equal(t, got, promotable)
			blocked, err := tx.QueueParked("s", inc)
			check(t, err)
			equal(t, blocked, parked)
		}
		var seq, inc int64
		boundary := func(turn string, tl *pb.TurnLifecycleEvent) {
			t.Helper()
			seq++
			appendFresh(t, tx, &pb.SessionEvent{SessionId: "s", WorkerSeq: seq, Incarnation: inc, TurnId: turn, Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: tl}})
		}
		take := func(turn string) {
			t.Helper()
			seq++
			id := uuid.NewString()
			check(t, tx.AdmitDispatched("s", id, "input", nil, nil, "", nil, 0))
			appendFresh(t, tx, takeEvent("s", id, turn, seq))
		}
		idle(0, "", false)
		boundary("t", &pb.TurnLifecycleEvent{Started: true})
		take("t")
		boundary("t", &pb.TurnLifecycleEvent{})
		idle(0, "t", false)
		boundary("stop", &pb.TurnLifecycleEvent{Started: true})
		boundary("stop", &pb.TurnLifecycleEvent{Stopped: true})
		idle(0, "", true)
		boundary("unsolicited", &pb.TurnLifecycleEvent{Started: true})
		seq++
		scoped := event("s", seq)
		scoped.ScopeId, scoped.TurnId, scoped.GetMessage().Role = "sub", "unsolicited", pb.MessageRole_MESSAGE_ROLE_USER
		appendFresh(t, tx, scoped)
		boundary("unsolicited", &pb.TurnLifecycleEvent{})
		idle(0, "unsolicited", true)
		boundary("steered", &pb.TurnLifecycleEvent{Started: true})
		take("steered")
		boundary("steered", &pb.TurnLifecycleEvent{})
		idle(0, "steered", false)
		boundary("failed", &pb.TurnLifecycleEvent{Started: true})
		boundary("failed", &pb.TurnLifecycleEvent{Failed: true})
		idle(0, "", true)
		boundary("delayed", &pb.TurnLifecycleEvent{Started: true})
		boundary("delayed", &pb.TurnLifecycleEvent{})
		idle(0, "delayed", true)
		take("delayed")
		idle(0, "delayed", false)
		exit := &pb.SessionEvent{SessionId: "s", Payload: &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{}}}
		appendFresh(t, tx, exit)
		inc = exit.Seq
		idle(inc, "", false)
		// A reused turn id cannot borrow a take from the prior incarnation.
		boundary("bad", &pb.TurnLifecycleEvent{Started: true})
		boundary("bad", &pb.TurnLifecycleEvent{Failed: true})
		boundary("t", &pb.TurnLifecycleEvent{Started: true})
		boundary("t", &pb.TurnLifecycleEvent{})
		idle(inc, "t", true)
	})
}

func TestTurnResult(t *testing.T) {
	answer := event("s", 1)
	promptedAnswer := event("s", 2)
	answer.TurnId, promptedAnswer.TurnId = "t", "t"
	user := func(seq int64) *pb.SessionEvent {
		return &pb.SessionEvent{WorkerSeq: seq, TurnId: "t", Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Role: pb.MessageRole_MESSAGE_ROLE_USER, InputId: uuid.NewString()}}}
	}
	prompt, delayedPrompt, steer := user(1), user(2), user(3)
	legacy := &pb.SessionEvent{TurnId: "t", Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Role: pb.MessageRole_MESSAGE_ROLE_USER}}}
	partial := event("s", 2)
	partial.GetMessage().Partial = true
	scoped := event("s", 3)
	scoped.ScopeId = "child"
	workerErr := &pb.SessionEvent{WorkerSeq: 4, TurnId: "t", Payload: &pb.SessionEvent_Error{Error: &pb.ErrorEvent{Message: "broken"}}}
	emptyErr := &pb.SessionEvent{WorkerSeq: 5, TurnId: "t", Payload: &pb.SessionEvent_Error{Error: &pb.ErrorEvent{}}}
	hubErr := &pb.SessionEvent{TurnId: "t", Payload: workerErr.Payload}
	otherErr := &pb.SessionEvent{WorkerSeq: 6, TurnId: "other", Payload: workerErr.Payload}
	end := func(turn string, tl *pb.TurnLifecycleEvent) *pb.SessionEvent {
		return &pb.SessionEvent{TurnId: turn, Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: tl}}
	}
	done := end("t", &pb.TurnLifecycleEvent{})
	failed := end("t", &pb.TurnLifecycleEvent{Failed: true})
	stopped := end("t", &pb.TurnLifecycleEvent{Stopped: true})
	exit := &pb.SessionEvent{Payload: &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{Ok: true}}}
	crash := &pb.SessionEvent{Payload: &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{Reason: "exit 1"}}}
	equal(t, TurnResult([]*pb.SessionEvent{end("t", &pb.TurnLifecycleEvent{Started: true}), answer}, 0, "t"), nil)
	equal(t, TurnResult([]*pb.SessionEvent{answer, done, exit}, 1, "t"), nil)
	for _, c := range []struct {
		events []*pb.SessionEvent
		want   TurnCompletion
	}{
		{[]*pb.SessionEvent{answer, done, crash}, TurnCompletion{true, "hello"}},
		{[]*pb.SessionEvent{prompt, promptedAnswer, steer, done}, TurnCompletion{true, ""}},
		{[]*pb.SessionEvent{answer, delayedPrompt, done}, TurnCompletion{true, "hello"}},
		{[]*pb.SessionEvent{prompt, workerErr, user(7), done}, TurnCompletion{false, "broken"}},
		{[]*pb.SessionEvent{answer, legacy, done}, TurnCompletion{true, "hello"}},
		{[]*pb.SessionEvent{answer, failed}, TurnCompletion{false, "failed"}},
		{[]*pb.SessionEvent{answer, stopped}, TurnCompletion{false, "stopped"}},
		{[]*pb.SessionEvent{answer, emptyErr, done}, TurnCompletion{false, "failed"}},
		{[]*pb.SessionEvent{workerErr, partial, scoped, stopped}, TurnCompletion{false, "broken"}},
		{[]*pb.SessionEvent{workerErr, answer, hubErr, otherErr, done}, TurnCompletion{true, "hello"}},
		{[]*pb.SessionEvent{answer, end("old", &pb.TurnLifecycleEvent{}), done}, TurnCompletion{true, ""}},
		{[]*pb.SessionEvent{answer, exit}, TurnCompletion{false, "closed before turn completed"}},
		{[]*pb.SessionEvent{answer, crash}, TurnCompletion{false, "exit 1"}},
		{[]*pb.SessionEvent{workerErr, crash}, TurnCompletion{false, "broken"}},
	} {
		equal(t, *TurnResult(c.events, 0, "t"), c.want)
	}
}
