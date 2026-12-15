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
	})
}

func TestEventsAndReadCursor(t *testing.T) {
	write(t, database(t, ":memory:"), func(tx *Tx) {
		create(t, tx, "a", "")
		_, err := tx.Activate("a", false)
		check(t, err)
		bind := &pb.NativeIdBoundEvent{NativeId: "thread"}
		e := &pb.SessionEvent{SessionId: "a", WorkerSeq: 1, Payload: &pb.SessionEvent_NativeIdBound{NativeIdBound: bind}}
		_, err = tx.AppendEvent(e)
		check(t, err)
		e.WorkerSeq++
		bind.NativeId = "other"
		_, err = tx.AppendEvent(e)
		wantError(t, err, ErrInvalidState)

		turn := &pb.SessionEvent{SessionId: "a", WorkerSeq: 2, TurnId: "current", Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{Started: true}}}
		_, err = tx.AppendEvent(turn)
		check(t, err)
		turn.WorkerSeq++
		turn.TurnId, turn.GetTurnLifecycle().Started = "older-turn", false
		_, err = tx.AppendEvent(turn)
		check(t, err)
		session, err := tx.GetSession("a")
		check(t, err)
		equal(t, session.Phase, pb.SessionPhase_SESSION_PHASE_WORKING)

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
		for _, through := range []int64{seq + 1, seq - 1} {
			read, unread, err := tx.MarkRead("a", through)
			check(t, err)
			equal(t, read, seq)
			equal(t, unread, false)
		}
	})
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

func TestIncompatibleStoreIsLeftIntact(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.sqlite")
	db, err := sql.Open("sqlite", path)
	check(t, err)
	defer func() { check(t, db.Close()) }()
	_, err = db.Exec("CREATE TABLE sessions(id TEXT PRIMARY KEY, failure_message TEXT); INSERT INTO sessions VALUES ('s','previous failure')")
	check(t, err)
	if st, err := Open(path); err == nil {
		check(t, st.Close())
		t.Fatal("accepted incompatible sessions table")
	}
	var reason string
	check(t, db.QueryRow("SELECT failure_message FROM sessions WHERE id='s'").Scan(&reason))
	equal(t, reason, "previous failure")
	var tables int
	check(t, db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE type='table'").Scan(&tables))
	equal(t, tables, 1)
}

func TestLegacyEventKindsAreLeftIntact(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.sqlite")
	db, err := sql.Open("sqlite", path)
	check(t, err)
	defer func() { check(t, db.Close()) }()
	_, err = db.Exec(`CREATE TABLE events(seq INTEGER PRIMARY KEY, kind TEXT CHECK(kind IN ('interaction_open','exit')), payload_json TEXT);
		INSERT INTO events VALUES(1, 'exit', '{}')`)
	check(t, err)
	if st, err := Open(path); err == nil {
		check(t, st.Close())
		t.Fatal("accepted incompatible event kinds")
	}
	var kind string
	check(t, db.QueryRow("SELECT kind FROM events WHERE seq=1").Scan(&kind))
	equal(t, kind, "exit")
	var tables int
	check(t, db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE type='table'").Scan(&tables))
	equal(t, tables, 1)
}
