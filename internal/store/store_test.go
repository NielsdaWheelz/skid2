package store

import (
	"context"
	"database/sql"
	"errors"
	"math"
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

type newSession struct {
	*pb.StartSessionRequest
	Provider      pb.Provider
	ID, AutoTitle string
}

func (s newSession) insert(tx *Tx) error {
	return tx.CreateSession(s.ID, s.StartSessionRequest, s.Provider, s.AutoTitle)
}

func spec(id, parent string) newSession {
	return newSession{
		StartSessionRequest: &pb.StartSessionRequest{
			ParentId: parent, HostId: "host", ProfileKey: "profile", Cwd: "/src",
		},
		ID: id, Provider: pb.Provider_PROVIDER_CODEX,
		AutoTitle: id,
	}
}

func create(t *testing.T, tx *Tx, s newSession) *pb.Session {
	t.Helper()
	check(t, s.insert(tx))
	v, err := tx.GetSession(s.ID)
	check(t, err)
	return v
}

func openQuestion(tx *Tx, id, req string, blocking bool) error {
	i := &pb.Interaction{
		SessionId: id, ProviderRequestId: req, IsBlocking: blocking,
		Kind: &pb.Interaction_Question{Question: &pb.QuestionPrompt{Message: "ship?"}},
	}
	_, err := tx.AppendEvent(&pb.SessionEvent{SessionId: id, Payload: &pb.SessionEvent_InteractionOpened{InteractionOpened: i}})
	return err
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
		create(t, tx, spec("a", ""))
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
	s := database(t, ":memory:")
	write(t, s, func(tx *Tx) {
		root := spec("r", "")
		root.AutoTitle = "root title"
		equal(t, create(t, tx, root).Title, "root title")
		err := root.insert(tx)
		wantError(t, err, ErrConflict)
		create(t, tx, spec("child", "r"))
		create(t, tx, spec("leaf", "child"))
		bind := &pb.NativeIdBoundEvent{NativeId: "thread"}
		e := &pb.SessionEvent{SessionId: "r", WorkerSeq: 1, Payload: &pb.SessionEvent_NativeIdBound{NativeIdBound: bind}}
		_, err = tx.AppendEvent(e)
		check(t, err)
		e.SessionId = "leaf"
		_, err = tx.AppendEvent(e)
		wantError(t, err, ErrConflict)
		bind.NativeId = "leaf-thread"
		fresh, err := tx.AppendEvent(e)
		check(t, err)
		equal(t, fresh, true)
		e.WorkerSeq++
		bind.NativeId = "different"
		_, err = tx.AppendEvent(e)
		wantError(t, err, ErrInvalidState)
		e.Payload = &pb.SessionEvent_WorktreeBound{WorktreeBound: &pb.WorktreeBoundEvent{WorktreePath: "/wt"}}
		fresh, err = tx.AppendEvent(e)
		check(t, err)
		equal(t, fresh, true)
		e.WorkerSeq++
		e.TurnId = "turn"
		e.Payload = &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{Started: true}}
		_, err = tx.AppendEvent(e)
		check(t, err)
		starting, err := tx.GetSession("leaf")
		check(t, err)
		equal(t, starting.Phase, pb.SessionPhase_SESSION_PHASE_STARTING)
		_, err = tx.Activate("leaf", false)
		check(t, err)
		e.WorkerSeq++
		e.Payload = &pb.SessionEvent_TitleUpdated{TitleUpdated: &pb.TitleUpdatedEvent{Title: "auto"}}
		_, err = tx.AppendEvent(e)
		check(t, err)
		leaf, err := tx.SetManualTitle("leaf", "manual")
		check(t, err)
		equal(t, leaf.Title, "manual")
		e.WorkerSeq = 0
		e.Payload = &pb.SessionEvent_TitleUpdated{TitleUpdated: &pb.TitleUpdatedEvent{Title: "manual", ManualTitled: true}}
		_, err = tx.AppendEvent(e)
		check(t, err)
		equal(t, leaf.ManualTitled, true)
		equal(t, leaf.WorktreePath, "/wt")
		equal(t, leaf.Phase, pb.SessionPhase_SESSION_PHASE_WORKING)
		leaf, err = tx.SetManualTitle("leaf", "")
		check(t, err)
		equal(t, leaf.Title, "auto")
		equal(t, leaf.ManualTitled, false)
		_, err = tx.SetManualTitle("missing", "")
		wantError(t, err, ErrNotFound)
		check(t, tx.UpdateModelEffort("leaf", "model", "high"))
		check(t, tx.UpdateModelEffort("leaf", "", "low"))
		check(t, tx.UpdateModelEffort("leaf", "model", ""))
		leaf, err = tx.GetSession("leaf")
		check(t, err)
		equal(t, leaf.Model, "model")
		equal(t, leaf.Effort, "low")
		check(t, tx.UpdateModelEffort("leaf", "next", ""))
		leaf, err = tx.GetSession("leaf")
		check(t, err)
		equal(t, leaf.Model, "next")
		equal(t, leaf.Effort, "")
		check(t, tx.checkTree("child", false))
		check(t, tx.checkTree("leaf", false))
		wantError(t, tx.checkTree("missing", false), ErrNotFound)
		// A terminal middle node must not hide a live grandchild.
		check(t, tx.FinishSession("child", pb.SessionPhase_SESSION_PHASE_FAILED, "crash"))
		wantError(t, tx.checkTree("child", false), ErrSessionClosed)
		_, err = tx.FenceSubtreeClosing("r", false)
		wantError(t, err, ErrHasChildren)
		check(t, openQuestion(tx, "leaf", "q", true))
		ids, err := tx.FenceSubtreeClosing("r", true)
		check(t, err)
		slices.Sort(ids)
		equal(t, strings.Join(ids, ","), "leaf,r")
		err = spec("late", "leaf").insert(tx)
		wantError(t, err, ErrSessionClosed)
		wantError(t, openQuestion(tx, "leaf", "late", false), ErrInvalidState)
		_, err = tx.Activate("leaf", false)
		wantError(t, err, ErrSessionClosed)
		_, err = tx.SetManualTitle("leaf", "late")
		wantError(t, err, ErrSessionClosed)
		_, err = tx.AppendEvent(event("leaf", 0))
		wantError(t, err, ErrInvalidState)
		check(t, tx.FinishSession("leaf", pb.SessionPhase_SESSION_PHASE_ENDED, "exit 0"))
		wantError(t, tx.FinishSession("leaf", pb.SessionPhase_SESSION_PHASE_FAILED, ""), ErrInvalidState)
		leaf, err = tx.GetSession("leaf")
		check(t, err)
		equal(t, leaf.EndReason, "exit 0")
		_, err = tx.SetManualTitle("leaf", "late")
		wantError(t, err, ErrSessionEnded)
		equal(t, len(leaf.PendingInteractions), 0)
		child, err := tx.GetSession("child")
		check(t, err)
		equal(t, child.EndReason, "crash")
		create(t, tx, spec("collision", ""))
		e = &pb.SessionEvent{SessionId: "collision", WorkerSeq: 1, Payload: &pb.SessionEvent_NativeIdBound{NativeIdBound: bind}}
		bind.NativeId = "thread"
		_, err = tx.AppendEvent(e)
		wantError(t, err, ErrConflict)
		bind.NativeId = "leaf-thread"
		_, err = tx.AppendEvent(e)
		check(t, err)
		host, err := tx.ListNonTerminalByHost("host")
		check(t, err)
		equal(t, len(host), 2)
		for _, tc := range []struct {
			include      bool
			limit, count int
		}{{false, 8, 2}, {true, 1, 3}, {true, 8, 4}} {
			rows, err := tx.ListSessions(tc.include, tc.limit)
			check(t, err)
			equal(t, len(rows), tc.count)
		}
	})
}

func TestReopenSession(t *testing.T) {
	write(t, database(t, ":memory:"), func(tx *Tx) {
		q := spec("s", "")
		q.Model = "chosen"
		birth := create(t, tx, q)
		equal(t, birth.Model, q.Model)
		_, err := tx.AppendEvent(&pb.SessionEvent{SessionId: "s", WorkerSeq: 17,
			Payload: &pb.SessionEvent_NativeIdBound{NativeIdBound: &pb.NativeIdBoundEvent{NativeId: "thread"}}})
		check(t, err)
		exit := &pb.SessionEvent{SessionId: "s", Payload: &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{Reason: "lost"}}}
		_, err = tx.AppendEvent(exit)
		check(t, err)
		check(t, tx.FinishSession("s", pb.SessionPhase_SESSION_PHASE_FAILED, "lost"))

		_, err = tx.ReopenSession(birth)
		wantError(t, err, ErrInvalidState)
		dormant, err := tx.GetSession("s")
		check(t, err)
		equal(t, dormant.Incarnation, exit.Seq)
		base, err := tx.ReopenSession(dormant)
		check(t, err)
		equal(t, base, int64(17))
		waking, err := tx.GetSession("s")
		check(t, err)
		equal(t, waking.Phase, pb.SessionPhase_SESSION_PHASE_STARTING)
		equal(t, waking.EndReason, "")
		equal(t, waking.Incarnation, exit.Seq)
		_, err = tx.ReopenSession(waking)
		wantError(t, err, ErrInvalidState)
	})
}

func TestEventsAndReadCursor(t *testing.T) {
	s := database(t, ":memory:")
	write(t, s, func(tx *Tx) {
		create(t, tx, spec("a", ""))
		create(t, tx, spec("b", ""))
		var seqs []int64
		for _, e := range []*pb.SessionEvent{event("a", 1), event("b", 1), event("a", 0), event("a", 0)} {
			if e.WorkerSeq == 1 {
				e.GetMessage().Role = pb.MessageRole_MESSAGE_ROLE_ASSISTANT
			}
			inserted, err := tx.AppendEvent(e)
			check(t, err)
			equal(t, inserted, true)
			seqs = append(seqs, e.Seq)
		}
		e := event("a", 1)
		newRow, err := tx.AppendEvent(e)
		check(t, err)
		equal(t, newRow, false)
		equal(t, e.Seq, seqs[0])
		e.GetMessage().Partial = true
		_, err = tx.AppendEvent(e)
		wantError(t, err, ErrInvalidState)
		for _, invalid := range []*pb.SessionEvent{{SessionId: "a", WorkerSeq: 1}, event("a", -1)} {
			_, err = tx.AppendEvent(invalid)
			wantError(t, err, ErrInvalidState)
		}
		for _, tc := range []struct {
			id            string
			after, before int64
			limit         uint32
			want          []int64
			more          bool
		}{
			{"", 0, 0, 2, seqs[:2], true},
			{"a", seqs[0], -1, 2, seqs[2:], false},
			{"a", 0, math.MaxInt64, 2, seqs[2:], true},
			{"a", 0, seqs[2], 1, seqs[:1], false},
		} {
			rows, more, err := tx.ListEvents(tc.id, tc.after, tc.before, tc.limit)
			check(t, err)
			equal(t, more, tc.more)
			equal(t, len(rows), len(tc.want))
			for i, row := range rows {
				equal(t, row.Seq, tc.want[i])
				equal(t, row.GetMessage().Text, "hello")
			}
		}
		a, err := tx.GetSession("a")
		check(t, err)
		equal(t, a.Unread, true)
		_, unread, err := tx.MarkRead("a", 0)
		check(t, err)
		equal(t, unread, true)
		for _, through := range []int64{math.MaxInt64, 1, -1} {
			cursor, unread, err := tx.MarkRead("a", through)
			check(t, err)
			equal(t, cursor, seqs[3])
			equal(t, unread, false)
		}
		a, err = tx.GetSession("a")
		check(t, err)
		equal(t, a.Unread, false)
	})
}

func TestPendingRows(t *testing.T) {
	s := database(t, ":memory:")
	write(t, s, func(tx *Tx) {
		create(t, tx, spec("a", ""))
		create(t, tx, spec("b", ""))
		for _, id := range []string{"a", "b"} {
			check(t, openQuestion(tx, id, "q", id == "a"))
			session, err := tx.GetSession(id)
			check(t, err)
			equal(t, len(session.PendingInteractions), 1)
			equal(t, session.PendingInteractions[0].IsBlocking, id == "a")
			check(t, tx.EnqueueReport(id, "first"))
			check(t, tx.EnqueueReport(id, "second"))
		}
		_, err := tx.Activate("a", false)
		check(t, err)
		turn := &pb.SessionEvent{SessionId: "a", WorkerSeq: 1, TurnId: "turn", Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{Started: true}}}
		_, err = tx.AppendEvent(turn)
		check(t, err)
		turn.WorkerSeq++
		turn.TurnId = "older-turn"
		turn.Payload = &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{}}
		_, err = tx.AppendEvent(turn)
		check(t, err)
		got, err := tx.GetSession("a")
		check(t, err)
		equal(t, len(got.PendingInteractions), 1)
		resolved := &pb.InteractionResolvedEvent{ProviderRequestId: "q", Disposition: pb.InteractionDisposition_INTERACTION_DISPOSITION_ACCEPTED}
		equal(t, got.Phase, pb.SessionPhase_SESSION_PHASE_AWAITING_INTERACTION)
		e := &pb.SessionEvent{SessionId: "a", Payload: &pb.SessionEvent_InteractionResolved{InteractionResolved: resolved}}
		_, err = tx.AppendEvent(e)
		check(t, err)
		equal(t, e.TurnId, "turn")
		events, _, err := tx.ListEvents("a", e.Seq-1, 0, 1)
		check(t, err)
		equal(t, events[0].TurnId, "turn")
		wantError(t, tx.DeleteInteraction("a", "q"), ErrInvalidState)
		got, err = tx.GetSession("a")
		check(t, err)
		equal(t, got.Phase, pb.SessionPhase_SESSION_PHASE_WORKING)
		got, err = tx.Activate("a", true)
		check(t, err)
		equal(t, got.Phase, pb.SessionPhase_SESSION_PHASE_IDLE)
		equal(t, len(got.PendingInteractions), 0)
		messages, err := tx.TakePendingReports("a")
		check(t, err)
		equal(t, strings.Join(messages, ","), "first,second")
		messages, err = tx.TakePendingReports("a")
		check(t, err)
		equal(t, len(messages), 0)
		check(t, tx.FinishSession("b", pb.SessionPhase_SESSION_PHASE_ENDED, "closed"))
		got, err = tx.GetSession("b")
		check(t, err)
		equal(t, len(got.PendingInteractions), 0)
		messages, err = tx.TakePendingReports("b")
		check(t, err)
		equal(t, len(messages), 0)
	})
}

func TestPublicationOrderAndRollback(t *testing.T) {
	s := database(t, ":memory:")
	ctx := t.Context()
	write(t, s, func(tx *Tx) { create(t, tx, spec("a", "")) })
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

func TestExitEventsAtTerminalBoundary(t *testing.T) {
	s := database(t, ":memory:")
	write(t, s, func(tx *Tx) {
		for _, phase := range []pb.SessionPhase{pb.SessionPhase_SESSION_PHASE_ENDED, pb.SessionPhase_SESSION_PHASE_FAILED} {
			id := phase.String()
			create(t, tx, spec(id, ""))
			_, err := tx.FenceSubtreeClosing(id, false)
			check(t, err)
			e := &pb.SessionEvent{
				SessionId: id, WorkerSeq: 1,
				Payload: &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{Ok: phase == pb.SessionPhase_SESSION_PHASE_ENDED, Reason: "exited"}},
			}
			fresh, err := tx.AppendEvent(e)
			check(t, err)
			equal(t, fresh, true)
			check(t, tx.FinishSession(id, phase, "exited"))
			seq := e.Seq
			e.Seq = 0
			fresh, err = tx.AppendEvent(e)
			check(t, err)
			equal(t, fresh, false)
			equal(t, e.Seq, seq)
			e.WorkerSeq++
			_, err = tx.AppendEvent(e)
			wantError(t, err, ErrInvalidState)
		}
	})
}
func TestSchema(t *testing.T) {
	s := database(t, ":memory:")
	rows, err := list(s.Read(t.Context()), value[string], `SELECT name || ':' || ncol || ':' || strict FROM pragma_table_list
    WHERE schema='main' AND type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	check(t, err)
	equal(t, strings.Join(rows, ","), "events:8:1,pending_interactions:5:1,pending_reports:3:1,sessions:18:1")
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
