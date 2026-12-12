package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	"google.golang.org/protobuf/proto"
	"modernc.org/sqlite"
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

func spec(id, parent string) NewSession {
	return NewSession{
		StartSessionRequest: &pb.StartSessionRequest{
			IdempotencyKey: id, ParentId: parent, HostId: "host", ProfileKey: "profile", Cwd: "/src",
		},
		ID: id, Provider: pb.Provider_PROVIDER_CODEX, RequestSHA256: strings.Repeat("a", 64),
		TokenHash: "tok-" + id, OwnerActor: "human", WorkerBootID: "boot", CanonicalHome: "/home",
	}
}

func create(t *testing.T, tx *Tx, s NewSession) *pb.Session {
	t.Helper()
	v, created, err := tx.CreateSession(s)
	check(t, err)
	equal(t, created, true)
	return v
}

func question(id, req string, blocking bool) *pb.Interaction {
	return &pb.Interaction{
		SessionId: id, ProviderRequestId: req, IsBlocking: blocking,
		Kind: &pb.Interaction_Question{Question: &pb.QuestionPrompt{Message: "ship?"}},
	}
}

func event(id string, worker int64) *pb.SessionEvent {
	return &pb.SessionEvent{SessionId: id, WorkerSeq: worker, Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Text: "hello"}}}
}

func TestPoolsAndRestart(t *testing.T) {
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
	checkPool(s.reader, 4)
	checkPool(s.writer, 1)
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
	a, err := reopened.Read(ctx).GetSessionByTokenHash("tok-a")
	check(t, err)
	equal(t, a.SessionId, "a")
	for _, uri := range []string{":memory:", "file:test?mode=memory", "file::memory:?cache=shared"} {
		db := database(t, uri)
		equal(t, db.reader, db.writer)
		equal(t, db.reader.Stats().MaxOpenConnections, 1)
	}
}

func TestSessionTree(t *testing.T) {
	s := database(t, ":memory:")
	write(t, s, func(tx *Tx) {
		root := spec("r", "")
		root.ResumeNativeId = "thread"
		a := create(t, tx, root)
		retry := root
		retry.ID = "other"
		replayed, created, err := tx.CreateSession(retry)
		check(t, err)
		equal(t, created, false)
		equal(t, replayed.SessionId, a.SessionId)
		retry.RequestSHA256 = strings.Repeat("b", 64)
		_, _, err = tx.CreateSession(retry)
		wantError(t, err, ErrIdempotencyConflict)
		collision := spec("collision", "")
		collision.ResumeNativeId = "thread"
		_, _, err = tx.CreateSession(collision)
		wantError(t, err, ErrWriterInUse)
		collision.ResumeNativeId = ""
		collision.TokenHash = root.TokenHash
		_, _, err = tx.CreateSession(collision)
		wantError(t, err, ErrConflict)
		create(t, tx, spec("child", "r"))
		create(t, tx, spec("leaf", "child"))
		wantError(t, tx.BindNativeID("leaf", "thread"), ErrWriterInUse)
		check(t, tx.BindNativeID("leaf", "leaf-thread"))
		check(t, tx.BindWorktree("leaf", "/wt"))
		check(t, tx.UpdatePhaseAndTurn("leaf", pb.SessionPhase_SESSION_PHASE_WORKING, "turn"))
		check(t, tx.SetAutoTitle("leaf", "auto"))
		title, manual, err := tx.SetManualTitle("leaf", "manual")
		check(t, err)
		equal(t, title, "manual")
		equal(t, manual, true)
		leaf, err := tx.GetSession("leaf")
		check(t, err)
		equal(t, leaf.Title, "manual")
		equal(t, leaf.ManualTitled, true)
		equal(t, leaf.WorktreePath, "/wt")
		equal(t, leaf.ActiveTurnId, "turn")
		title, manual, err = tx.SetManualTitle("leaf", "")
		check(t, err)
		equal(t, title, "auto")
		equal(t, manual, false)
		_, _, err = tx.SetManualTitle("missing", "")
		wantError(t, err, ErrNotFound)
		check(t, tx.UpdatePID("leaf", 1234))
		pid, err := value[int64](tx.row("SELECT pid FROM sessions WHERE id='leaf'"))
		check(t, err)
		equal(t, pid, 1234)
		depth, n, err := tx.CountActiveTree("child")
		check(t, err)
		equal(t, depth, 1)
		equal(t, n, 1)
		// A terminal middle node must not hide a live grandchild.
		check(t, tx.FinishSession("child", pb.SessionPhase_SESSION_PHASE_FAILED, nil, pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR, "crash"))
		for _, tc := range []struct {
			ancestor, target string
			want             bool
		}{
			{"r", "leaf", true}, {"child", "leaf", true}, {"leaf", "r", false},
			{"r", "r", false}, {"r", "missing", false}, {"missing", "leaf", false},
		} {
			got, err := tx.IsStrictDescendant(tc.ancestor, tc.target)
			check(t, err)
			equal(t, got, tc.want)
		}
		_, err = tx.FenceSubtreeClosing("r", false)
		wantError(t, err, ErrHasChildren)
		check(t, tx.OpenInteraction(question("leaf", "q", true)))
		ids, err := tx.FenceSubtreeClosing("r", true)
		check(t, err)
		slices.Sort(ids)
		equal(t, strings.Join(ids, ","), "leaf,r")
		_, _, err = tx.CreateSession(spec("late", "leaf"))
		wantError(t, err, ErrInvalidState)
		wantError(t, tx.OpenInteraction(question("leaf", "late", false)), ErrInvalidState)
		wantError(t, tx.UpdatePhaseAndTurn("leaf", pb.SessionPhase_SESSION_PHASE_IDLE, ""), ErrInvalidState)
		_, _, err = tx.AppendEvent(event("leaf", 0), false)
		wantError(t, err, ErrInvalidState)
		exit := &pb.ExitDisposition{Kind: &pb.ExitDisposition_Code{Code: 0}}
		check(t, tx.FinishSession("leaf", pb.SessionPhase_SESSION_PHASE_ENDED, exit, 0, ""))
		wantError(t, tx.FinishSession("leaf", pb.SessionPhase_SESSION_PHASE_FAILED, nil, 0, ""), ErrInvalidState)
		leaf, err = tx.GetSession("leaf")
		check(t, err)
		equal(t, proto.Equal(leaf.Exit, exit), true)
		equal(t, len(leaf.PendingInteractions), 0)
		cancelled, err := value[bool](tx.row("SELECT disposition='cancelled' AND resolved_at_ms IS NOT NULL AND answer_json IS NULL FROM interactions"))
		check(t, err)
		equal(t, cancelled, true)
		child, err := tx.GetSession("child")
		check(t, err)
		equal(t, child.FailureMessage, "crash")
		equal(t, child.FailureCode, pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR)
		collision.TokenHash = "fresh"
		collision.ResumeNativeId = "thread"
		_, _, err = tx.CreateSession(collision)
		wantError(t, err, ErrWriterInUse)
		collision.ResumeNativeId = "leaf-thread"
		create(t, tx, collision)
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

func TestEventsAndReadCursor(t *testing.T) {
	s := database(t, ":memory:")
	write(t, s, func(tx *Tx) {
		create(t, tx, spec("a", ""))
		create(t, tx, spec("b", ""))
		var seqs []int64
		for _, e := range []*pb.SessionEvent{event("a", 1), event("b", 1), event("a", 0), event("a", 0)} {
			seq, inserted, err := tx.AppendEvent(e, e.WorkerSeq == 1)
			check(t, err)
			equal(t, inserted, true)
			seqs = append(seqs, seq)
		}
		seq, newRow, err := tx.AppendEvent(event("a", 1), true)
		check(t, err)
		equal(t, newRow, false)
		equal(t, seq, seqs[0])
		e := event("a", 1)
		e.GetMessage().Partial = true
		_, _, err = tx.AppendEvent(e, false)
		wantError(t, err, ErrInvalidState)
		for _, invalid := range []*pb.SessionEvent{{SessionId: "a", WorkerSeq: 1}, event("a", -1)} {
			_, _, err = tx.AppendEvent(invalid, false)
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
		equal(t, a.LastAttentionSeq, seqs[0])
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

func TestClaimRaceAndSettlement(t *testing.T) {
	s := database(t, ":memory:")
	ctx := t.Context()
	hash := spec("", "").RequestSHA256
	write(t, s, func(tx *Tx) {
		create(t, tx, spec("a", ""))
		create(t, tx, spec("b", ""))
		check(t, tx.OpenInteraction(question("a", "q", true)))
		check(t, tx.OpenInteraction(question("b", "q", false)))
	})
	var wg sync.WaitGroup
	winners := make(chan string, 12)
	for i := range 12 {
		wg.Go(func() {
			key := fmt.Sprint("k", i/2)
			err := s.WriteTx(ctx, func(tx *Tx) (func(), error) {
				_, fresh, err := tx.ClaimInteractionAnswer("a", "q", key, hash)
				if fresh {
					return func() { winners <- key }, err
				}
				return nil, err
			})
			if err != nil && err != ErrInvalidState {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	close(winners)
	equal(t, len(winners), 1)
	key := <-winners
	write(t, s, func(tx *Tx) {
		pending, err := tx.ListPendingInteractions("")
		check(t, err)
		equal(t, len(pending), 2)
		a, err := tx.GetSession("a")
		check(t, err)
		equal(t, len(a.PendingInteractions), 1)
		for _, id := range []string{"a", "b"} {
			blocks, err := tx.HasBlockingPending(id)
			check(t, err)
			equal(t, blocks, id == "a")
		}
		_, _, err = tx.ClaimInteractionAnswer("b", "q", key, hash)
		wantError(t, err, ErrIdempotencyConflict)
		_, _, err = tx.ClaimInteractionAnswer("a", "q", key, strings.Repeat("b", 64))
		wantError(t, err, ErrIdempotencyConflict)
		for _, state := range []string{"dispatched", "ambiguous", "acked"} {
			if state != "dispatched" {
				check(t, tx.SettleInteraction(key, state, "answered", `{"value":"yes"}`, "human", 42))
			}
			got, fresh, err := tx.ClaimInteractionAnswer("a", "q", key, hash)
			check(t, err)
			equal(t, got, state)
			equal(t, fresh, false)
			rows, err := tx.ListPendingInteractions("a")
			check(t, err)
			equal(t, len(rows) == 1, state != "acked")
		}
		ok, err := value[bool](tx.row(`SELECT disposition='answered' AND json_extract(answer_json,'$.value')='yes'
			AND resolved_by='human' AND resolved_at_ms=42 FROM interactions WHERE session_id='a'`))
		check(t, err)
		equal(t, ok, true)
		_, _, err = tx.ClaimInteractionAnswer("b", "q", "cancel", hash)
		check(t, err)
		check(t, tx.SettleInteraction("cancel", "acked", "cancelled", "garbage", "human", 43))
		ok, err = value[bool](tx.row("SELECT disposition='cancelled' AND answer_json IS NULL FROM interactions WHERE session_id='b'"))
		check(t, err)
		equal(t, ok, true)
	})
}

func TestPublicationOrderAndRollback(t *testing.T) {
	s := database(t, ":memory:")
	ctx := t.Context()
	write(t, s, func(tx *Tx) { create(t, tx, spec("a", "")) })
	insert := func(tx *Tx) (int64, error) {
		seq, _, err := tx.AppendEvent(event("a", 0), false)
		return seq, err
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

func TestMessageDelivery(t *testing.T) {
	s := database(t, ":memory:")
	write(t, s, func(tx *Tx) {
		create(t, tx, spec("a", ""))
		m := Message{
			Key: "m", To: "a", Kind: "prompt", PayloadSHA256: strings.Repeat("a", 64),
			AttachmentsJSON: `[{"filename":"a"}]`, Text: "hello", CreatedAt: -1,
		}
		bad := m
		bad.AttachmentsJSON = "{}"
		_, _, err := tx.EnqueueMessage(bad)
		wantError(t, err, ErrInvalidState)
		_, wrapped := errors.AsType[*sqlite.Error](err)
		equal(t, wrapped, true)
		start := time.Now().UnixMilli()
		row, created, err := tx.EnqueueMessage(m)
		check(t, err)
		equal(t, created, true)
		equal(t, row.CreatedAt >= start && row.CreatedAt <= time.Now().UnixMilli(), true)
		equal(t, row.UpdatedAt, row.CreatedAt)
		equal(t, row.State, "queued")
		got, err := tx.GetMessage("m")
		check(t, err)
		equal(t, got, row)
		queue, err := tx.ListQueuedMessages("a")
		check(t, err)
		equal(t, len(queue), 1)
		equal(t, queue[0], row)
		check(t, tx.MarkMessageDispatched("m"))
		wantError(t, tx.MarkMessageDispatched("m"), ErrInvalidState)
		check(t, tx.SettleMessage("m", "ambiguous", ""))
		wantError(t, tx.MarkMessageDispatched("m"), ErrInvalidState)
		check(t, tx.SettleMessage("m", "acked", "turn"))
		got, created, err = tx.EnqueueMessage(m)
		check(t, err)
		equal(t, created, false)
		equal(t, got.State, "acked")
		equal(t, got.ProviderTurn, "turn")
		bad = m
		bad.PayloadSHA256 = strings.Repeat("b", 64)
		_, _, err = tx.EnqueueMessage(bad)
		wantError(t, err, ErrIdempotencyConflict)
		bad = m
		bad.To = "b"
		_, _, err = tx.EnqueueMessage(bad)
		wantError(t, err, ErrIdempotencyConflict)
		bad = m
		bad.Kind = "child_report"
		_, _, err = tx.EnqueueMessage(bad)
		wantError(t, err, ErrIdempotencyConflict)
		queue, err = tx.ListQueuedMessages("a")
		check(t, err)
		equal(t, len(queue), 0)
	})
}

func TestQuotaMerge(t *testing.T) {
	s := database(t, ":memory:")
	meter := func(id string, b, r int64) *pb.QuotaMeter {
		return &pb.QuotaMeter{
			Id: id, BalanceAtUnixMs: b, RefillAtUnixMs: r, UsablePercent: proto.Uint32(uint32(b)),
			Balance: &pb.MeterBalance{Kind: &pb.MeterBalance_SharePercent{SharePercent: float64(b)}},
			Refill:  &pb.MeterRefill{Kind: &pb.MeterRefill_AtUnixMs{AtUnixMs: 100 + r}},
		}
	}
	write(t, s, func(tx *Tx) {
		report := &pb.HostQuotaReport{
			Provider: pb.Provider_PROVIDER_CLAUDE, ProfileKey: "p", AccountId: "acct",
			ObservedAtUnixMs: 60, Meters: []*pb.QuotaMeter{meter("weekly", 30, 20), meter("5h", 20, 20)},
		}
		wantError(t, tx.UpsertQuotaBinding("", report), ErrInvalidState)
		check(t, tx.UpsertQuotaBinding("h", report))
		check(t, tx.MergeQuotaAccount(report))
		report.ObservedAtUnixMs = 50
		report.Meters = []*pb.QuotaMeter{meter("weekly", 25, 40)}
		check(t, tx.MergeQuotaAccount(report))
		report.AccountId = "old"
		check(t, tx.UpsertQuotaBinding("h", report))
		bind, err := tx.ListQuotaBindings()
		check(t, err)
		equal(t, len(bind), 1)
		equal(t, bind[0].HostID, "h")
		equal(t, bind[0].AccountId, "acct")
		report.AccountId = "acct"
		report.Meters = []*pb.QuotaMeter{meter("weekly", 35, 30)}
		check(t, tx.MergeQuotaAccount(report))
		report.AccountId = ""
		report.ObservedAtUnixMs = 70
		check(t, tx.UpsertQuotaBinding("h", report))
		bind, err = tx.ListQuotaBindings()
		check(t, err)
		equal(t, bind[0].AccountId, "")
		accounts, err := tx.ListQuotaAccounts()
		check(t, err)
		equal(t, len(accounts), 1)
		a := accounts[0]
		equal(t, a.Provider, pb.Provider_PROVIDER_CLAUDE)
		equal(t, a.ObservedAtUnixMs, int64(60))
		equal(t, len(a.Meters), 2)
		equal(t, proto.Equal(a.Meters[0], meter("weekly", 35, 40)), true)
		equal(t, proto.Equal(a.Meters[1], meter("5h", 20, 20)), true)
	})
}

func TestExitEventsAtTerminalBoundary(t *testing.T) {
	s := database(t, ":memory:")
	write(t, s, func(tx *Tx) {
		for _, phase := range []pb.SessionPhase{pb.SessionPhase_SESSION_PHASE_ENDED, pb.SessionPhase_SESSION_PHASE_FAILED} {
			id := phase.String()
			create(t, tx, spec(id, ""))
			_, err := tx.FenceSubtreeClosing(id, false)
			check(t, err)
			exit := &pb.ExitDisposition{Kind: &pb.ExitDisposition_Unknown{Unknown: true}}
			e := &pb.SessionEvent{
				SessionId: id, WorkerSeq: 1,
				Payload: &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{Exit: exit}},
			}
			seq, fresh, err := tx.AppendEvent(e, false)
			check(t, err)
			equal(t, fresh, true)
			check(t, tx.FinishSession(id, phase, exit, 0, ""))
			replayed, fresh, err := tx.AppendEvent(e, false)
			check(t, err)
			equal(t, fresh, false)
			equal(t, replayed, seq)
			e.WorkerSeq++
			_, _, err = tx.AppendEvent(e, false)
			wantError(t, err, ErrInvalidState)
		}
	})
}

func TestFailedAnswerCanBeClaimedAgain(t *testing.T) {
	s := database(t, ":memory:")
	write(t, s, func(tx *Tx) {
		create(t, tx, spec("a", ""))
		check(t, tx.OpenInteraction(question("a", "q", true)))
		hash := strings.Repeat("a", 64)
		_, fresh, err := tx.ClaimInteractionAnswer("a", "q", "first", hash)
		check(t, err)
		equal(t, fresh, true)
		check(t, tx.SettleInteraction("first", "failed", "", "", "", 0))
		state, fresh, err := tx.ClaimInteractionAnswer("a", "q", "first", hash)
		check(t, err)
		equal(t, state, "failed")
		equal(t, fresh, false)

		state, fresh, err = tx.ClaimInteractionAnswer("a", "q", "second", hash)
		check(t, err)
		equal(t, state, "dispatched")
		equal(t, fresh, true)
		wantError(t, tx.SettleInteraction("first", "acked", "answered", "{}", "human", 42), ErrInvalidState)
		check(t, tx.SettleInteraction("second", "acked", "answered", "{}", "human", 42))
		answer, err := tx.GetInteractionByAnswerKey("second")
		check(t, err)
		equal(t, answer, InteractionState{
			SessionID: "a", ProviderRequestID: "q", AnswerSHA256: hash, DispatchState: "acked", Disposition: "answered",
		})
	})
}

func TestCancelInteraction(t *testing.T) {
	s := database(t, ":memory:")
	write(t, s, func(tx *Tx) {
		create(t, tx, spec("a", ""))
		for _, disposition := range []string{"cancelled", "expired"} {
			check(t, tx.OpenInteraction(question("a", disposition, true)))
			wantError(t, tx.CancelInteraction("a", disposition, "answered", "worker", 99), ErrInvalidState)
			check(t, tx.CancelInteraction("a", disposition, disposition, "worker", 99))
			ok, err := value[bool](tx.row(`SELECT disposition=?1 AND resolved_by='worker' AND resolved_at_ms=99
				AND answer_json IS NULL FROM interactions WHERE session_id='a' AND provider_request_id=?1`, disposition))
			check(t, err)
			equal(t, ok, true)
			wantError(t, tx.CancelInteraction("a", disposition, disposition, "worker", 100), ErrInvalidState)
		}
	})
}

func TestSettleDispatchedAmbiguous(t *testing.T) {
	s := database(t, ":memory:")
	write(t, s, func(tx *Tx) {
		hash := strings.Repeat("a", 64)
		for _, id := range []string{"a", "b"} {
			session := spec(id, "")
			session.HostId = id
			create(t, tx, session)
			_, _, err := tx.EnqueueMessage(Message{To: id, Key: id, Kind: "prompt", PayloadSHA256: hash})
			check(t, err)
			check(t, tx.MarkMessageDispatched(id))
			check(t, tx.OpenInteraction(question(id, "q", true)))
			_, _, err = tx.ClaimInteractionAnswer(id, "q", id, hash)
			check(t, err)
		}
		for _, host := range []string{"a", ""} {
			check(t, tx.SettleDispatchedAmbiguous(host))
			for _, id := range []string{"a", "b"} {
				want := "ambiguous"
				if host != "" && host != id {
					want = "dispatched"
				}
				m, err := tx.GetMessage(id)
				check(t, err)
				equal(t, m.State, want)
				i, err := tx.GetInteractionByAnswerKey(id)
				check(t, err)
				equal(t, i.DispatchState, want)
				equal(t, i.Disposition, "pending")
				_, _, err = tx.ClaimInteractionAnswer(id, "q", "new", hash)
				wantError(t, err, ErrInvalidState)
			}
		}
	})
}

func TestBootHighWaterAndClaimedCancellation(t *testing.T) {
	s := database(t, ":memory:")
	write(t, s, func(tx *Tx) {
		for _, boot := range []string{"new", "ancient", "middle"} {
			row := spec(boot, "")
			row.WorkerBootID = boot
			create(t, tx, row)
		}
		check(t, tx.OpenInteraction(question("new", "q", true)))
		_, _, err := tx.ClaimInteractionAnswer("new", "q", "key", strings.Repeat("a", 64))
		check(t, err)
		wantError(t, tx.CancelInteraction("new", "q", "cancelled", "worker", 10), ErrInvalidState)
		check(t, tx.SettleDispatchedAmbiguous(""))
		wantError(t, tx.CancelInteraction("new", "q", "cancelled", "worker", 11), ErrInvalidState)
		check(t, tx.CancelInteraction("new", "q", "expired", "worker", 12))
	})
	boots, err := s.LatestWorkerBoots()
	check(t, err)
	equal(t, len(boots), 1)
	equal(t, boots["host"], "new")
}
