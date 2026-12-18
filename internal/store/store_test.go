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
	check(t, tx.CreateSession(id, q, pb.Provider_PROVIDER_CODEX, id))
}

func event(id string, worker int64) *pb.SessionEvent {
	return &pb.SessionEvent{SessionId: id, WorkerSeq: worker, Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Text: "hello", Role: pb.MessageRole_MESSAGE_ROLE_USER}}}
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

func TestUpdateModelEffort(t *testing.T) {
	write(t, database(t, ":memory:"), func(tx *Tx) {
		create(t, tx, "a", "")
		for _, c := range []struct {
			model                 string
			effort                *string
			wantModel, wantEffort string
			changed               bool
		}{
			{"root", new("high"), "root", "high", true},
			{"", nil, "root", "high", false},
			{"root", new(""), "root", "", true},
			{"root", new(""), "root", "", false},
			{"", new("high"), "root", "high", true},
			{"next", nil, "next", "", true},
			{"final", new("low"), "final", "low", true},
		} {
			changed, err := tx.UpdateModelEffort("a", c.model, c.effort)
			check(t, err)
			equal(t, changed, c.changed)
			got, err := tx.GetSession("a")
			check(t, err)
			equal(t, got.Model, c.wantModel)
			equal(t, got.Effort, c.wantEffort)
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
		_, err := tx.Activate("a")
		check(t, err)
		bind := &pb.NativeIdBoundEvent{NativeId: "thread"}
		e := &pb.SessionEvent{SessionId: "a", WorkerSeq: 1, Payload: &pb.SessionEvent_NativeIdBound{NativeIdBound: bind}}
		_, err = tx.AppendEvent(e)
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
		msg.GetMessage().Role = pb.MessageRole_MESSAGE_ROLE_ASSISTANT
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
		check(t, tx.CreateSession("jarvis", jq, pb.Provider_PROVIDER_CODEX, ""))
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

func TestUpgradeToV5(t *testing.T) {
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
	v4 := schema + `
	DROP VIEW session_snapshots;
	ALTER TABLE sessions RENAME COLUMN ack_seq TO read_seq;
	CREATE VIEW session_snapshots AS SELECT id,parent_id,host_id,client_launch_key,lifecycle,created_at_ms,'{}' AS snapshot FROM sessions;
	PRAGMA user_version=4;`
	v3 := v4 + `PRAGMA user_version=3;`
	v2 := v4 + `
	DROP VIEW session_snapshots;
	DROP TRIGGER apply_worker_metadata;
	DROP TRIGGER apply_session_metrics;
	DROP INDEX uq_sessions_launch_key;
	ALTER TABLE sessions DROP COLUMN client_launch_key;
	CREATE TRIGGER apply_worker_metadata AFTER INSERT ON events BEGIN SELECT 1; END;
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
		"foreign v1":        "CREATE TABLE foreign_data(x); PRAGMA user_version=1",
		"missing v1 column": v1 + "ALTER TABLE pending_reports DROP COLUMN body_text;",
		"foreign v2":        "CREATE TABLE foreign_data(x); PRAGMA user_version=2",
		"v1 as v2":          v1 + "PRAGMA user_version=2;",
		"missing v2 column": v2 + "ALTER TABLE active_scopes RENAME COLUMN opening_seq TO other;",
		"v2 as v3":          v2 + "PRAGMA user_version=3;",
		"missing view":      schema + "DROP VIEW session_snapshots;",
		"extra table":       schema + "CREATE TABLE foreign_data(x);",
		"v2 as v4":          v2 + "PRAGMA user_version=4;",
		"v4 as v5":          v4 + "PRAGMA user_version=5;",
		"future":            schema + "PRAGMA user_version=6;",
		"negative":          schema + "PRAGMA user_version=-1;",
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
			equal(t, version, 5)
			attention := func(id string, want int) {
				t.Helper()
				got, err := value[int](db.db.QueryRow("SELECT attention_seq FROM sessions WHERE id=?", id))
				check(t, err)
				equal(t, got, want)
			}
			// Legacy commentary and interaction_opened normalize to 0 on v5 upgrade.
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
	// the existing database in mode=rw, with a fifth table and a live ledger.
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
	equal(t, version, 5)
	write(t, db, func(tx *Tx) {
		create(t, tx, "human", "")
		q := &pb.StartSessionRequest{ClientLaunchKey: "action", HostId: "h", ProfileKey: "p", Cwd: "/"}
		check(t, tx.CreateSession("j", q, pb.Provider_PROVIDER_CODEX, ""))
		wantError(t, tx.CreateSession("duplicate", q, pb.Provider_PROVIDER_CODEX, ""), ErrConflict)
	})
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
	equal(t, version, 5)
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

		_, err = tx.ReopenSession(child)
		check(t, err)
		msg := event("child", 1)
		msg.Incarnation = child.Incarnation
		msg.GetMessage().Role = pb.MessageRole_MESSAGE_ROLE_ASSISTANT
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
	equal(t, version, 5)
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

func TestQuarantineMemory(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "hub.sqlite")
	s := database(t, path)
	_, err := s.db.Exec(`CREATE TABLE memory_export(id INTEGER PRIMARY KEY, through_seq INTEGER NOT NULL) STRICT;
		INSERT INTO memory_export VALUES(1,0);`)
	check(t, err)
	check(t, s.Close())
	s = database(t, path)
	write(t, s, func(tx *Tx) {
		create(t, tx, "a", "")
		check(t, tx.exec(`INSERT INTO events(session_id,kind,event_json,ts_ms) VALUES ('a','message','{}',1)`))
	})
	check(t, s.QuarantineMemory(ctx, 1, 413, "large"))
	var columns string
	check(t, s.db.QueryRow("SELECT group_concat(name ORDER BY name) FROM pragma_table_info('memory_export_quarantine')").Scan(&columns))
	equal(t, columns, "body,seq,status")
	check(t, s.Close())
	s = database(t, path)
	n, err := s.MemoryThrough(ctx)
	check(t, err)
	equal(t, n, int64(1))
	row, err := s.Read(ctx).QuarantinedMemory(1)
	check(t, err)
	equal(t, row.SessionId, "a")
	check(t, s.QuarantineMemory(ctx, 1, 422, "bad"))
	_, err = s.db.Exec(`CREATE TRIGGER fail_advance BEFORE UPDATE ON memory_export BEGIN SELECT RAISE(ABORT,'fail'); END`)
	check(t, err)
	if s.QuarantineMemory(ctx, 2, 409, "conflict") == nil {
		t.Fatal("advanced despite trigger")
	}
	n, err = s.MemoryThrough(ctx)
	check(t, err)
	equal(t, n, int64(1))
	var count, status int
	var body string
	check(t, s.db.QueryRow("SELECT count(*),status,body FROM memory_export_quarantine").Scan(&count, &status, &body))
	equal(t, count, 1)
	equal(t, status, 422)
	equal(t, body, "bad")
}
