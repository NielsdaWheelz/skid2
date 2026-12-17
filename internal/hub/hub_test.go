package hub

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	rpc "github.com/NielsdaWheelz/skid2/gen/skid/v1/skidv1connect"
	"github.com/NielsdaWheelz/skid2/internal/store"
	"google.golang.org/protobuf/proto"
)

func call[I, O any](fn func(context.Context, *connect.Request[I]) (*connect.Response[O], error), ctx context.Context, q *I) (*O, error) {
	r, err := fn(ctx, connect.NewRequest(q))
	if err != nil {
		return nil, err
	}
	return r.Msg, nil
}
func newTestHub(t *testing.T) *Hub {
	t.Helper()
	return testHubAt(t, filepath.Join(t.TempDir(), "hub.sqlite"))
}
func testHubAt(t *testing.T, path string) *Hub {
	t.Helper()
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	})
	return New(st)
}
func registerHost(t *testing.T, h *Hub, id, boot string, live ...string) (testPeer, func()) {
	t.Helper()
	q := &pb.OpenCommandStreamRequest{HostId: id, WorkerBootId: boot, Profiles: []*pb.ProfileInfo{{Key: "test", Provider: pb.Provider_PROVIDER_CODEX}}}
	for _, id := range live {
		q.LiveRuns = append(q.LiveRuns, &pb.LiveRun{SessionId: id})
	}
	commands, drop := registerWorker(t, h, q)
	return testPeer{h, t, commands, id, boot}, drop
}
func registerWorker(t *testing.T, h *Hub, q *pb.OpenCommandStreamRequest) (<-chan *pb.WorkerCommand, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	commands := make(chan *pb.WorkerCommand, 64)
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- h.openCommandStream(ctx, q, func(v *pb.OpenCommandStreamResponse) error {
			if v.Command == nil {
				close(ready)
			} else {
				select {
				case commands <- v.Command:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		})
	}()
	select {
	case <-ready:
	case err := <-done:
		t.Fatal(err)
	case <-time.After(3 * time.Second):
		t.Fatal("registration timed out")
	}
	stop := sync.OnceFunc(func() { cancel(); <-done })
	t.Cleanup(stop)
	return commands, stop
}
func next(t *testing.T, c <-chan *pb.WorkerCommand) *pb.WorkerCommand {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(3 * time.Second):
		t.Fatal("missing command")
		return nil
	}
}
func eventually(t *testing.T, test func() bool) {
	t.Helper()
	deadline := time.Now().Add(6 * time.Second)
	for !test() {
		if time.Now().After(deadline) {
			t.Fatal("condition timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
func codeIs(t *testing.T, err error, want pb.RefusalCode) {
	t.Helper()
	var ce *connect.Error
	if errors.As(err, &ce) && len(ce.Details()) == 1 {
		v, e := ce.Details()[0].Value()
		if e == nil && v.(*pb.RefusalDetail).Code == want {
			return
		}
	}
	t.Fatalf("got %v, want %v", err, want)
}

func catalogProfiles(id string) []*pb.ProfileInfo {
	return []*pb.ProfileInfo{{Key: "test", Provider: pb.Provider_PROVIDER_CODEX, Models: []*pb.ModelInfo{{Id: id}}}}
}

func TestCatalogRevision(t *testing.T) {
	h, ctx := newTestHub(t), t.Context()
	current := func(online bool, model string) *pb.HostInfo {
		t.Helper()
		s, err := call(h.GetSnapshot, ctx, &pb.GetSnapshotRequest{})
		if err != nil || len(s.Hosts) != 1 || s.Hosts[0].Online != online || s.Hosts[0].Profiles[0].Models[0].Id != model {
			t.Fatalf("expected online=%v model=%s, got %v %v", online, model, s, err)
		}
		return s.Hosts[0]
	}
	publish := func(rev int64, model string) error {
		_, err := call(h.UpdateProfiles, ctx, &pb.UpdateProfilesRequest{
			HostId: "a", WorkerBootId: "1", CatalogRevision: rev, Profiles: catalogProfiles(model),
		})
		return err
	}
	_, reportErr := call(h.ReportEvents, ctx, &pb.ReportEventsRequest{HostId: "a", WorkerBootId: "1"})
	for _, err := range []error{publish(1, "early"), reportErr} {
		codeIs(t, err, pb.RefusalCode_REFUSAL_CODE_HOST_OFFLINE)
		if connect.CodeOf(err) != connect.CodeUnavailable {
			t.Fatal("worker would abandon a durable report", err)
		}
	}
	q := &pb.OpenCommandStreamRequest{HostId: "a", WorkerBootId: "1", CatalogRevision: 1, Profiles: catalogProfiles("initial")}
	_, drop := registerWorker(t, h, q)
	original := current(true, "initial")
	if err := publish(3, "latest"); err != nil {
		t.Fatal(err)
	}
	latest := current(true, "latest")
	for _, rev := range []int64{2, 3} {
		if err := publish(rev, "stale"); err != nil || current(true, "latest") != latest {
			t.Fatal("stale catalog republished", err)
		}
	}
	drop()
	current(false, "latest")
	codeIs(t, publish(4, "offline"), pb.RefusalCode_REFUSAL_CODE_HOST_OFFLINE)
	_, _ = registerWorker(t, h, q)
	current(true, "latest")
	if err := publish(2, "stale"); err != nil {
		t.Fatal(err)
	}
	current(true, "latest")
	registerWorker(t, h, &pb.OpenCommandStreamRequest{HostId: "a", WorkerBootId: "2", Profiles: catalogProfiles("fresh")})
	stale := publish(5, "previous boot")
	codeIs(t, stale, pb.RefusalCode_REFUSAL_CODE_PERMISSION_DENIED)
	if connect.CodeOf(stale) != connect.CodePermissionDenied {
		t.Fatal("superseded boot would retry", stale)
	}
	current(true, "fresh")
	if !latest.Online || original.Profiles[0].Models[0].Id != "initial" {
		t.Fatal("mutated published snapshot", original, latest)
	}
}

func TestHubWorkerOverHTTP(t *testing.T) {
	h := newTestHub(t)
	ctx := t.Context()
	mux := http.NewServeMux()
	mux.Handle(rpc.NewWorkerServiceHandler(h))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	// Separate test executables keep the production import DAG intact.
	bin := filepath.Join(t.TempDir(), "worker.test")
	build := exec.CommandContext(t.Context(), "go", "test", "-race", "-c", "-o", bin, "../worker")
	if b, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build worker: %v: %s", err, b)
	}
	proc := exec.Command(bin, "-test.run=^TestHubWorkerPeer$", "-test.v")
	proc.Env = append(os.Environ(), "SKID_PR4_TEST_HUB="+srv.URL)
	var output bytes.Buffer
	proc.Stdout, proc.Stderr = &output, &output
	if err := proc.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var workerErr error
	go func() { workerErr = proc.Wait(); close(done) }()
	t.Cleanup(func() {
		_ = proc.Process.Signal(os.Interrupt)
		select {
		case <-done:
		case <-time.After(4 * time.Second):
			_ = proc.Process.Kill()
			<-done
		}
		if workerErr != nil {
			t.Errorf("worker exit: %v: %s", workerErr, &output)
		}
	})
	eventually(t, func() bool {
		select {
		case <-done:
			t.Fatalf("worker exited: %s", &output)
		default:
		}
		s, e := call(h.GetSnapshot, ctx, &pb.GetSnapshotRequest{})
		return e == nil && len(s.Hosts) == 1 && s.Hosts[0].Online && len(s.Hosts[0].Profiles[0].Models) == 1
	})
	dir := t.TempDir()

	req := &pb.StartSessionRequest{HostId: "laptop", ProfileKey: "test", Cwd: dir, InitialPrompt: "first prompt", Attachments: []*pb.AttachmentUpload{{Filename: "abc.txt", Data: []byte("abc")}}}
	start, err := call(h.StartSession, ctx, req)
	if err != nil || start.GetTurnId() != "turn" {
		t.Fatal(start, err)
	}
	id := start.GetSession().GetSessionId()
	msg, err := call(h.SendMessage, ctx, &pb.SendMessageRequest{SessionId: id, Text: "second prompt", Model: "next", Effort: new("high")})
	if err != nil || msg.GetTurnId() != "turn" {
		t.Fatal(msg, err)
	}
	diff, err := call(h.GetDiff, ctx, &pb.GetDiffRequest{SessionId: id})
	if err != nil || diff.GetDiff() == nil || diff.GetDiff().IsGitRepo {
		t.Fatal(diff, err)
	}
	eventually(t, func() bool {
		rows, err := call(h.GetEvents, ctx, &pb.GetEventsRequest{SessionId: id})
		s, e := h.st.Read(ctx).GetSession(id)
		var users []*pb.MessageEvent
		var turns []bool
		for _, row := range rows.GetEvents() {
			if row.GetMessage().GetRole() == pb.MessageRole_MESSAGE_ROLE_USER && row.TurnId == "turn" {
				users = append(users, row.GetMessage())
			}
			if v := row.GetTurnLifecycle(); v != nil {
				turns = append(turns, v.Started)
			}
		}
		return err == nil && e == nil && s.Model == "next" && s.Effort == "high" && len(users) == 2 && users[0].Text == "first prompt" && len(users[0].Attachments) == 1 && users[0].Attachments[0].Filename == "abc.txt" && users[0].Attachments[0].SizeBytes == 3 && users[1].Text == "second prompt" && slices.Equal(turns, []bool{true, false, true, false})
	})
	for _, text := range []string{"wake one", "wake two"} {
		if _, err := call(h.CloseSession, ctx, &pb.CloseSessionRequest{SessionId: id}); err != nil {
			t.Fatal(err)
		}
		eventually(t, func() bool {
			s, err := h.st.Read(ctx).GetSession(id)
			return err == nil && s.Phase == pb.SessionPhase_SESSION_PHASE_ENDED
		})
		s, err := h.st.Read(ctx).GetSession(id)
		if err != nil || s.Incarnation == 0 {
			t.Fatal(s, err)
		}
		msg, err := call(h.SendMessage, ctx, &pb.SendMessageRequest{SessionId: id, Text: text})
		if err != nil || msg.GetTurnId() != "turn" {
			t.Fatal(msg, err)
		}
		eventually(t, func() bool {
			rows, err := call(h.GetEvents, ctx, &pb.GetEventsRequest{SessionId: id, AfterSeq: s.Incarnation})
			return err == nil && len(rows.Events) == 4 // native binding, turn start/end and user message
		})
	}
	snap, err := call(h.GetSnapshot, ctx, &pb.GetSnapshotRequest{IncludeEnded: true, EndedLimit: 200})
	if err != nil || len(snap.Sessions) != 1 || snap.Sessions[0].SessionId != id || snap.Sessions[0].Phase != pb.SessionPhase_SESSION_PHASE_IDLE {
		t.Fatal(snap, err)
	}
	history, err := call(h.GetEvents, ctx, &pb.GetEventsRequest{SessionId: id})
	if err != nil {
		t.Fatal(err)
	}
	var inc, workerSeq int64
	var users []string
	for _, e := range history.Events {
		if e.Incarnation != inc {
			t.Fatalf("want incarnation %d, got %v", inc, e)
		}
		if e.WorkerSeq != 0 {
			workerSeq++
			if e.WorkerSeq != workerSeq {
				t.Fatalf("want worker seq %d, got %v", workerSeq, e)
			}
		}
		if e.GetSessionExited() != nil {
			inc = e.Seq
		}
		if e.GetMessage().GetRole() == pb.MessageRole_MESSAGE_ROLE_USER {
			users = append(users, e.GetMessage().Text)
		}
	}
	if workerSeq != 13 || !slices.Equal(users, []string{"first prompt", "second prompt", "wake one", "wake two"}) {
		t.Fatal(history)
	}
}

type testPeer struct {
	*Hub
	t        *testing.T
	commands <-chan *pb.WorkerCommand
	id, boot string
}

func (p testPeer) result(r *pb.ReportCommandResultRequest) {
	p.t.Helper()
	r.HostId, r.WorkerBootId = p.id, p.boot
	if _, e := call(p.ReportCommandResult, p.t.Context(), r); e != nil {
		p.t.Fatal(e)
	}
}
func (p testPeer) event(e *pb.SessionEvent) {
	p.t.Helper()
	e.TsUnixMs = time.Now().UnixMilli()
	r, err := call(p.ReportEvents, p.t.Context(), &pb.ReportEventsRequest{HostId: p.id, WorkerBootId: p.boot, Events: []*pb.SessionEvent{e}})
	if err != nil || len(r.GetFencedSessionIds()) > 0 {
		p.t.Fatalf("unexpected fence %v, %v", r, err)
	}
}

func (p testPeer) start(ctx context.Context, key string) (string, context.Context) {
	p.t.Helper()
	done := make(chan error, 1)
	go func() {
		_, e := call(p.StartSession, ctx, &pb.StartSessionRequest{HostId: p.id, ProfileKey: "test", Cwd: "/", ManualTitle: key})
		done <- e
	}()
	cmd := next(p.t, p.commands)
	id := cmd.GetStartRun().GetSessionId()
	if id == "" {
		p.t.Fatal(cmd)
	}
	p.ack(cmd, done)
	return id, WithSessionID(ctx, id)
}

func (p testPeer) ack(cmd *pb.WorkerCommand, done <-chan error) {
	p.t.Helper()
	p.result(&pb.ReportCommandResultRequest{CommandId: cmd.CommandId})
	if err := <-done; err != nil {
		p.t.Fatal(err)
	}
}

func TestSubscriberOverflow(t *testing.T) {
	h, ctx := newTestHub(t), t.Context()
	p, _ := registerHost(t, h, "a", "1")
	id, _ := p.start(ctx, "stream")
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var latest int64
	var resync *pb.ResyncRequired
	err := h.subscribeEvents(ctx, &pb.SubscribeEventsRequest{}, func(u *update) error {
		if u.GetHostUpdated() != nil {
			// Fill the queue before the subscription can consume live events.
			for i := int64(1); i <= 130; i++ {
				p.event(&pb.SessionEvent{SessionId: id, WorkerSeq: i, Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Text: "x"}}})
			}
		}
		if e := u.GetEvent(); e != nil {
			if e.Seq <= latest {
				t.Fatalf("sequence %d after %d", e.Seq, latest)
			}
			latest = e.Seq
		}
		resync = u.GetResyncRequired()
		return nil
	})
	if err != nil || resync.GetLatestSeq() != 130 {
		t.Fatal(resync, err)
	}
}

func TestSnapshotFirstSubscription(t *testing.T) {
	h := newTestHub(t)
	_, handler := rpc.NewSkidServiceHandler(h)
	srv := httptest.NewServer(handler)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client := rpc.NewSkidServiceClient(srv.Client(), srv.URL)
	subscribe := func() *connect.ServerStreamForClient[update] {
		t.Helper()
		q := &pb.SubscribeEventsRequest{Snapshot: &pb.GetSnapshotRequest{}, AfterSeq: 99}
		stream, err := client.SubscribeEvents(ctx, connect.NewRequest(q))
		if err != nil {
			t.Fatal(err)
		}
		return stream
	}
	empty := subscribe()
	if !empty.Receive() || empty.Msg().GetSnapshot() == nil || empty.Msg().GetSnapshot().LatestSeq != 0 {
		t.Fatal("missing empty snapshot", empty.Msg(), empty.Err())
	}
	if err := empty.Close(); err != nil {
		t.Fatal(err)
	}

	peer, _ := registerHost(t, h, "host", "1")
	id, _ := peer.start(ctx, "before")
	rename := func(title string) {
		t.Helper()
		if _, err := call(h.RenameSession, ctx, &pb.RenameSessionRequest{SessionId: id, ManualTitle: title}); err != nil {
			t.Fatal(err)
		}
	}
	rename("first")
	stream := subscribe()
	defer func() { _ = stream.Close() }()
	if !stream.Receive() {
		t.Fatal(stream.Err())
	}
	snap := stream.Msg().GetSnapshot()
	if snap.GetLatestSeq() != 1 || len(snap.Sessions) != 1 || snap.Sessions[0].Title != "first" || len(snap.Hosts) != 1 {
		t.Fatal("incorrect initial snapshot", snap)
	}
	unary, err := call(client.GetSnapshot, ctx, &pb.GetSnapshotRequest{})
	if err != nil || !proto.Equal(snap, unary) {
		t.Fatal("unary and streaming snapshots disagree", unary, err)
	}
	rename("second")
	if !stream.Receive() || stream.Msg().GetEvent().GetSeq() != 2 || stream.Msg().GetEvent().GetTitleUpdated().GetTitle() != "second" {
		t.Fatal("expected live rename immediately after snapshot", stream.Msg(), stream.Err())
	}
}

func TestReplayToLiveWatermark(t *testing.T) {
	h, ctx := newTestHub(t), t.Context()
	p, _ := registerHost(t, h, "a", "1")
	id, _ := p.start(ctx, "replay")
	message := func(n int64, partial bool) *pb.SessionEvent {
		return &pb.SessionEvent{SessionId: id, WorkerSeq: n, Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Text: fmt.Sprint(n), Partial: partial, Role: pb.MessageRole_MESSAGE_ROLE_ASSISTANT}}}
	}
	p.event(message(1, false))
	p.event(message(2, false))
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var seqs []int64
	err := h.subscribeEvents(ctx, &pb.SubscribeEventsRequest{SessionId: id, AfterSeq: 1}, func(u *update) error {
		if u.GetHostUpdated() != nil {
			// The watermark is fixed but replay has not read its first page.
			p.event(message(0, true))
			var writers sync.WaitGroup
			for _, n := range []int64{3, 4} {
				writers.Go(func() { p.event(message(n, false)) })
			}
			writers.Wait()
		}
		if e := u.GetEvent(); e != nil {
			if e.GetMessage().Partial != (e.Seq == 0) {
				t.Fatal(e)
			}
			seqs = append(seqs, e.Seq)
			if len(seqs) == 4 {
				cancel()
			}
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) || !slices.Equal(seqs, []int64{2, 0, 3, 4}) {
		t.Fatal("lost or duplicated updates across watermark", seqs, err)
	}
	last := seqs[len(seqs)-1]
	_, e := call(h.MarkRead, t.Context(), &pb.MarkReadRequest{SessionId: id, ThroughSeq: last + 999})
	if s := p.session(id); e != nil || s.ReadSeq != last || s.Unread {
		t.Fatal(s, e)
	}
}

func TestWriterCollisionRollsBackEvent(t *testing.T) {
	h, ctx := newTestHub(t), t.Context()
	p, _ := registerHost(t, h, "a", "1")
	owner, _ := p.start(ctx, "owner")
	contender, _ := p.start(ctx, "contender")
	bind := func(id string) *pb.SessionEvent {
		return &pb.SessionEvent{SessionId: id, WorkerSeq: 1, Payload: &pb.SessionEvent_NativeIdBound{NativeIdBound: &pb.NativeIdBoundEvent{NativeId: "shared"}}}
	}
	p.event(bind(owner))
	fenced, e := call(h.ReportEvents, ctx, &pb.ReportEventsRequest{HostId: "a", WorkerBootId: "1", Events: []*pb.SessionEvent{bind(contender)}})
	if e != nil || !slices.Equal(fenced.GetFencedSessionIds(), []string{contender}) {
		t.Fatal(fenced, e)
	}
	rows, e := call(h.GetEvents, ctx, &pb.GetEventsRequest{SessionId: contender})
	if e != nil || len(rows.Events) != 0 {
		t.Fatal(rows, e)
	}
}

// BeginTx observes ctx.Done after the store has acquired its writer mutex.
type beginContext struct {
	context.Context
	entered func()
}

func (c beginContext) Done() <-chan struct{} { c.entered(); return c.Context.Done() }
func TestPartialWhileWriterBusy(t *testing.T) {
	path, ctx := filepath.Join(t.TempDir(), "hub.sqlite"), t.Context()
	h := testHubAt(t, path)
	p, _ := registerHost(t, h, "a", "1")
	id, _ := p.start(ctx, "run")
	sub := make(chan *update, 2)
	h.mu.Lock()
	h.subs[sub] = &pb.SubscribeEventsRequest{SessionId: id}
	h.mu.Unlock()

	// This separate connection owns SQLite's write lock. The hub writer can
	// acquire the store's Go mutex but cannot finish BEGIN IMMEDIATE.
	db, err := sql.Open("sqlite", path+"?_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	busy, done := make(chan struct{}), make(chan error, 1)
	writer := beginContext{ctx, sync.OnceFunc(func() { close(busy) })}
	go func() { _, err := call(h.MarkRead, writer, &pb.MarkReadRequest{SessionId: id}); done <- err }()
	defer func() {
		_ = tx.Rollback()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	<-busy
	delta := &pb.SessionEvent{SessionId: id, Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Partial: true, Text: "delta"}}}
	go func() {
		_, _ = call(h.ReportEvents, ctx, &pb.ReportEventsRequest{HostId: "a", WorkerBootId: "1", Events: []*pb.SessionEvent{delta}})
	}()
	select {
	case u := <-sub:
		if u.GetEvent() != delta || delta.Seq != 0 {
			t.Fatal(u)
		}
	case <-time.After(time.Second):
		t.Fatal("partial was not broadcast while SQLite's write lock was held")
	}
	// The snapshot must acquire neither the Go writer mutex nor SQLite's write lock.
	readCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if s, err := call(h.GetSnapshot, readCtx, &pb.GetSnapshotRequest{}); err != nil || len(s.Sessions) != 1 || s.Sessions[0].SessionId != id {
		t.Fatal(s, err)
	}
}

func TestExitBeforeStartReceipt(t *testing.T) {
	for _, fails := range []bool{false, true} {
		t.Run(fmt.Sprint(fails), func(t *testing.T) {
			h, ctx := newTestHub(t), t.Context()
			p, _ := registerHost(t, h, "a", "1")
			done := make(chan error, 1)
			go func() {
				r, err := call(h.StartSession, ctx, &pb.StartSessionRequest{HostId: "a", ProfileKey: "test", Cwd: "/", InitialPrompt: "fast"})
				if !fails && err == nil && (r.Session.EndReason != "exit 0" || r.TurnId != "turn") {
					err = fmt.Errorf("unexpected start result: %v", r)
				}
				done <- err
			}()
			cmd := next(t, p.commands)
			id := cmd.GetStartRun().SessionId
			exit := exitEvent(id, true, "exit 0")
			exit.WorkerSeq = 2
			msg := message(&pb.Session{SessionId: id}, "turn", &pb.MessageEvent{Text: "done", Role: pb.MessageRole_MESSAGE_ROLE_ASSISTANT})
			msg.WorkerSeq = 1
			r, err := call(h.ReportEvents, ctx, &pb.ReportEventsRequest{HostId: p.id, WorkerBootId: p.boot, Events: []*pb.SessionEvent{msg, exit}})
			if err != nil || len(r.FencedSessionIds) != 0 {
				t.Fatal(r, err)
			}
			receipt := &pb.ReportCommandResultRequest{CommandId: cmd.CommandId, Result: &pb.ReportCommandResultRequest_TurnId{TurnId: "turn"}}
			if fails {
				receipt.ErrorCode = pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR
			}
			p.result(receipt)
			err = <-done
			if fails {
				codeIs(t, err, receipt.ErrorCode)
			} else if err != nil {
				t.Fatal(err)
			}
			history, err := call(h.GetEvents, ctx, &pb.GetEventsRequest{SessionId: id})
			if err != nil || len(history.Events) != 2 || history.Events[1].GetSessionExited().GetReason() != "exit 0" {
				t.Fatal(history, err)
			}
		})
	}
}

func TestStartCWD(t *testing.T) {
	h, ctx := newTestHub(t), t.Context()
	commands, _ := registerWorker(t, h, &pb.OpenCommandStreamRequest{HostId: "a", WorkerBootId: "1", HomeDir: "/home/me///", Profiles: catalogProfiles("model")})
	p := testPeer{h, t, commands, "a", "1"}
	for _, tc := range []struct{ raw, cwd, title string }{
		{"~", "/home/me", "me"},
		{"~/sub", "/home/me/sub", "sub"},
		{"~/link/../sub/", "/home/me/link/../sub/", "sub"},
		{"/link/../dir", "/link/../dir", "dir"},
	} {
		q := &pb.StartSessionRequest{HostId: p.id, ProfileKey: "test", Cwd: tc.raw}
		done := make(chan error, 1)
		go func() {
			_, err := call(h.StartSession, ctx, q)
			done <- err
		}()
		cmd := next(t, commands)
		p.ack(cmd, done)
		run := cmd.GetStartRun()
		s := p.session(run.SessionId)
		if q.Cwd != tc.raw || run.Cwd != tc.cwd || s.Cwd != tc.cwd || s.Title != tc.title {
			t.Fatalf("%q: request %v, run %v, stored %v", tc.raw, q, run, s)
		}
	}
	registerHost(t, h, "b", "1")
	if got, err := resolveHostCWD("~/sub", "/"); err != nil || got != "/sub" {
		t.Fatalf("root home: %q, %v", got, err)
	}
	for _, tc := range []struct{ host, cwd, reason string }{
		{"a", "~user/sub", "cwd must be an absolute path or start with ~/"},
		{"a", "sub", "cwd must be an absolute path or start with ~/"},
		{"b", "~", "host home directory unavailable"},
	} {
		_, err := call(h.StartSession, ctx, &pb.StartSessionRequest{HostId: tc.host, ProfileKey: "test", Cwd: tc.cwd})
		codeIs(t, err, pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT)
		if !strings.Contains(err.Error(), tc.reason) {
			t.Fatal(err)
		}
	}
}

func TestStartFailureAndTimeout(t *testing.T) {
	for _, mode := range []string{"failure", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			h := newTestHub(t)
			p, _ := registerHost(t, h, "a", "1")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := call(h.StartSession, ctx, &pb.StartSessionRequest{HostId: "a", ProfileKey: "test", Cwd: "/", InitialPrompt: "first", Attachments: []*pb.AttachmentUpload{{Filename: "x.txt", Data: []byte("x")}}})
				done <- err
			}()
			cmd := next(t, p.commands)
			run := cmd.GetStartRun()
			if run.GetInitialPrompt() != "first" || len(run.GetAttachments()) != 1 {
				t.Fatal(cmd)
			}
			switch mode {
			case "failure":
				p.result(&pb.ReportCommandResultRequest{CommandId: cmd.CommandId, ErrorMessage: "initial turn failed"})
			case "timeout":
				cancel()
			}
			e := <-done
			if e == nil {
				t.Fatal("start succeeded")
			}
			if _, ok := e.(*connect.Error); mode == "failure" && !ok {
				t.Fatalf("wrapped worker refusal: %T", e)
			}
			if stop := next(t, p.commands); stop.GetStopSession().GetSessionId() != run.SessionId {
				t.Fatal(stop)
			}
			s, e := h.st.Read(t.Context()).GetSession(run.SessionId)
			if e != nil || s.Phase != pb.SessionPhase_SESSION_PHASE_FAILED || s.EndReason == "" {
				t.Fatal(s, e)
			}
			_, e = call(h.SendMessage, t.Context(), &pb.SendMessageRequest{SessionId: run.SessionId, Text: "retry"})
			codeIs(t, e, pb.RefusalCode_REFUSAL_CODE_SESSION_ENDED)
			if !strings.Contains(e.Error(), "session failed before starting") {
				t.Fatal(e)
			}
			rows, e := call(h.GetEvents, t.Context(), &pb.GetEventsRequest{SessionId: run.SessionId})
			if e != nil || slices.ContainsFunc(rows.Events, func(e *pb.SessionEvent) bool { return e.GetMessage().GetRole() == pb.MessageRole_MESSAGE_ROLE_USER }) {
				t.Fatal(rows, e)
			}
		})
	}
}

func TestStartParentAndTreeLimits(t *testing.T) {
	h := newTestHub(t)
	p, _ := registerHost(t, h, "a", "1")
	root, rootCtx := p.start(t.Context(), "root")
	dormant, _ := p.start(rootCtx, "dormant")
	p.dormant(dormant)
	if report := next(t, p.commands).GetSendInput(); report.GetSessionId() != root {
		t.Fatal(report)
	}
	parent := rootCtx
	var last string
	for depth := 1; depth <= 4; depth++ {
		last, parent = p.start(parent, fmt.Sprint(depth))
	}
	if p.session(last).ParentId == "" {
		t.Fatal("missing parent")
	}
	_, err := call(h.StartSession, parent, &pb.StartSessionRequest{HostId: "a", ProfileKey: "test", Cwd: "/"})
	codeIs(t, err, pb.RefusalCode_REFUSAL_CODE_LIMIT_EXCEEDED)
	// Explicit parent wins over the header, and shares the same ancestor-wide limit.
	done := make(chan error, 1)
	go func() {
		s, e := call(h.StartSession, parent, &pb.StartSessionRequest{ParentId: root, HostId: "a", ProfileKey: "test", Cwd: "/"})
		if e == nil && s.GetSession().GetParentId() != root {
			e = errors.New("explicit parent lost")
		}
		done <- e
	}()
	cmd := next(t, p.commands)
	p.ack(cmd, done)
	for i := 5; i < 16; i++ {
		p.start(rootCtx, "sibling")
	}
	_, err = call(h.StartSession, t.Context(), &pb.StartSessionRequest{ParentId: root, HostId: "a", ProfileKey: "test", Cwd: "/"})
	codeIs(t, err, pb.RefusalCode_REFUSAL_CODE_LIMIT_EXCEEDED)
	wake := &pb.SendMessageRequest{SessionId: dormant, Text: "wake"}
	_, err = call(h.SendMessage, t.Context(), wake)
	codeIs(t, err, pb.RefusalCode_REFUSAL_CODE_LIMIT_EXCEEDED)
	if _, err := call(h.CloseSession, t.Context(), &pb.CloseSessionRequest{SessionId: root, IncludeChildren: true}); err != nil {
		t.Fatal(err)
	}
	_, err = call(h.SendMessage, t.Context(), wake)
	codeIs(t, err, pb.RefusalCode_REFUSAL_CODE_SESSION_CLOSING)
	for range 17 {
		p.result(&pb.ReportCommandResultRequest{CommandId: next(t, p.commands).CommandId})
	}
	p.ack(p.send(wake))
	if p.session(dormant).ParentId != root {
		t.Fatal("wake lost dormant parent")
	}
}
func TestAnswerAndDeferredReport(t *testing.T) {
	h := newTestHub(t)
	p, _ := registerHost(t, h, "a", "1")
	root, rootCtx := p.start(t.Context(), "root")
	child, _ := p.start(rootCtx, "child")
	i := &pb.Interaction{SessionId: root, ProviderRequestId: "q", IsBlocking: true, Kind: &pb.Interaction_Permission{Permission: &pb.PermissionPrompt{Options: []*pb.PermissionOption{{OptionId: "remember", OptionKind: pb.PermissionOptionKind_PERMISSION_OPTION_KIND_ALLOW_ALWAYS}}}}}
	p.event(&pb.SessionEvent{SessionId: root, WorkerSeq: 1, Payload: &pb.SessionEvent_InteractionOpened{InteractionOpened: i}})
	e := exitEvent(child, true, "exit 0")
	e.WorkerSeq = 1
	p.event(e)
	done := make(chan error, 2)
	q := &pb.AnswerInteractionRequest{SessionId: root, ProviderRequestId: "q", Answer: &pb.InteractionAnswer{Kind: &pb.InteractionAnswer_PermissionOptionId{PermissionOptionId: "remember"}}}
	for range 2 {
		go func() { _, err := call(h.AnswerInteraction, t.Context(), q); done <- err }()
	}
	cmd := next(t, p.commands)
	if cmd.GetAnswerInteraction() == nil {
		t.Fatal(cmd)
	}
	codeIs(t, <-done, pb.RefusalCode_REFUSAL_CODE_INTERACTION_NOT_PENDING)
	p.ack(cmd, done)
	report := next(t, p.commands).GetSendInput()
	if report.GetSessionId() != root || !strings.Contains(report.Text, child) {
		t.Fatal(report)
	}
	rows, e2 := call(h.GetEvents, t.Context(), &pb.GetEventsRequest{SessionId: root})
	if e2 != nil || !slices.ContainsFunc(rows.Events, func(e *pb.SessionEvent) bool {
		return e.GetInteractionResolved().GetDisposition() == pb.InteractionDisposition_INTERACTION_DISPOSITION_ACCEPTED
	}) {
		t.Fatal(rows, e2)
	}
	_, err := call(h.AnswerInteraction, t.Context(), q)
	codeIs(t, err, pb.RefusalCode_REFUSAL_CODE_INTERACTION_NOT_PENDING)
}
func TestReconnectStopsBeforeDrain(t *testing.T) {
	h := newTestHub(t)
	a, drop := registerHost(t, h, "a", "1")
	id, parentCtx := a.start(t.Context(), "parent")
	missing, _ := a.start(t.Context(), "missing")
	b, _ := registerHost(t, h, "b", "1")
	child, _ := b.start(parentCtx, "child")
	drop()
	e := exitEvent(child, true, "exit 0")
	e.WorkerSeq = 1
	b.event(e)
	a, _ = registerHost(t, h, "a", "2", id, "orphan")
	if cmd := next(t, a.commands); cmd.GetStopSession().GetSessionId() != "orphan" {
		t.Fatal(cmd)
	}
	if cmd := next(t, a.commands); !strings.Contains(cmd.GetSendInput().GetText(), child) {
		t.Fatal(cmd)
	}
	s, err := h.st.Read(t.Context()).GetSession(missing)
	if err != nil || s.Phase != pb.SessionPhase_SESSION_PHASE_FAILED || s.EndReason != "worker disconnected" {
		t.Fatal(s, err)
	}
	_, err = call(h.ReportEvents, t.Context(), &pb.ReportEventsRequest{HostId: "a", WorkerBootId: "1"})
	codeIs(t, err, pb.RefusalCode_REFUSAL_CODE_PERMISSION_DENIED)
	err = h.openCommandStream(t.Context(), &pb.OpenCommandStreamRequest{HostId: "a", WorkerBootId: "1"}, nil)
	codeIs(t, err, pb.RefusalCode_REFUSAL_CODE_PERMISSION_DENIED)
}

func (p testPeer) quota(cmd *pb.WorkerCommand, ready bool, code pb.RefusalCode, label string) {
	p.t.Helper()
	key := cmd.GetReadQuota().GetProfileKey()
	if key == "" {
		p.t.Fatal("expected quota command", cmd)
	}
	q := &pb.ProfileQuota{ProfileKey: key, Provider: pb.Provider_PROVIDER_CODEX, Label: label}
	if ready {
		q.RemainingPercent = new(0.0)
	}
	p.result(&pb.ReportCommandResultRequest{CommandId: cmd.CommandId, ErrorCode: code, Result: &pb.ReportCommandResultRequest_Quota{Quota: q}})
}

func TestRAMQuotaPollAndTurnRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, ctx := newTestHub(t), t.Context()
		sub := make(chan *update, 32)
		if _, err := h.snapshot(ctx, &pb.SubscribeEventsRequest{}, sub); err != nil {
			t.Fatal(err)
		}
		go h.RunQuota(ctx)
		profiles := []*pb.ProfileInfo{{Key: "test", Provider: pb.Provider_PROVIDER_CODEX}, {Key: "other", Provider: pb.Provider_PROVIDER_CODEX},
			{Key: "missing", Provider: pb.Provider_PROVIDER_CODEX, UnavailableReason: "no directory"}}
		commands, drop := registerWorker(t, h, &pb.OpenCommandStreamRequest{HostId: "a", WorkerBootId: "1", Profiles: profiles})
		p := testPeer{h, t, commands, "a", "1"}
		// Both reads must be in flight before either receipt.
		sweep := func() {
			t.Helper()
			a, b := next(t, commands), next(t, commands)
			for _, c := range []*pb.WorkerCommand{a, b} {
				p.quota(c, true, 0, c.GetReadQuota().GetProfileKey())
			}
			synctest.Wait()
		}
		sweep()
		snap, err := call(h.GetSnapshot, ctx, &pb.GetSnapshotRequest{})
		if err != nil || len(snap.Quotas) != 2 || snap.Quotas[0].ProfileKey != "other" || snap.Quotas[1].ProfileKey != "test" {
			t.Fatal(snap, err)
		}
		id, _ := p.start(ctx, "s")
		for seq := range int64(2) {
			p.event(&pb.SessionEvent{SessionId: id, WorkerSeq: seq + 1, TurnId: "turn", Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{}}})
		}
		time.Sleep(9 * time.Second)
		synctest.Wait()
		if len(commands) != 0 {
			t.Fatal("ignored quota cooldown")
		}
		time.Sleep(time.Second)
		cmd := next(t, commands)
		if cmd.GetReadQuota().GetProfileKey() != "test" {
			t.Fatal(cmd)
		}
		p.quota(cmd, true, 0, "refreshed")
		synctest.Wait()
		q, err := call(h.GetQuota, ctx, &pb.GetQuotaRequest{})
		if err != nil || len(commands) != 0 || q.Quotas[1].Label != "refreshed" || snap.Quotas[1].Label != "test" {
			t.Fatal(snap, q, err)
		}
		time.Sleep(5*time.Minute - 10*time.Second)
		sweep()
		var changes int
		for len(sub) > 0 {
			if (<-sub).GetQuotaUpdated() != nil {
				changes++
			}
		}
		if changes != 4 {
			t.Fatal("expected two initial readings and two changes", changes)
		}
		if _, err := call(h.UpdateProfiles, ctx, &pb.UpdateProfilesRequest{HostId: "a", WorkerBootId: "1", CatalogRevision: 1, Profiles: profiles[:1]}); err != nil {
			t.Fatal(err)
		}
		current, _ := call(h.GetQuota, ctx, &pb.GetQuotaRequest{})
		if len(current.Quotas) != 1 || current.Quotas[0].ProfileKey != "test" || q.Quotas[0].ProfileKey != "other" {
			t.Fatal("pruned wrong snapshot", current, q)
		}
		// Replacing a key's provider drops the old provider's reading and wakes a new read.
		switched := []*pb.ProfileInfo{{Key: "test", Provider: pb.Provider_PROVIDER_CLAUDE}}
		if _, err := call(h.UpdateProfiles, ctx, &pb.UpdateProfilesRequest{HostId: "a", WorkerBootId: "1", CatalogRevision: 2, Profiles: switched}); err != nil {
			t.Fatal(err)
		}
		if after, _ := call(h.GetQuota, ctx, &pb.GetQuotaRequest{}); len(after.Quotas) != 0 {
			t.Fatal("retained stale provider quota", after)
		}
		time.Sleep(10 * time.Second)
		cmd = next(t, commands)
		p.result(&pb.ReportCommandResultRequest{CommandId: cmd.CommandId, Result: &pb.ReportCommandResultRequest_Quota{
			Quota: &pb.ProfileQuota{ProfileKey: "test", Provider: pb.Provider_PROVIDER_CLAUDE, RemainingPercent: new(0.0), Label: "claude"},
		}})
		synctest.Wait()
		if after, _ := call(h.GetQuota, ctx, &pb.GetQuotaRequest{}); len(after.Quotas) != 1 || after.Quotas[0].Provider != pb.Provider_PROVIDER_CLAUDE {
			t.Fatal("failed to wake switched provider", after)
		}
		// An offline host keeping CLAUDE ready must not suppress waking an online host with CODEX under the same key.
		drop()
		bCmds, _ := registerWorker(t, h, &pb.OpenCommandStreamRequest{HostId: "b", WorkerBootId: "1", Profiles: profiles[:1]})
		time.Sleep(10 * time.Second)
		bPeer := testPeer{h, t, bCmds, "b", "1"}
		bPeer.quota(next(t, bCmds), true, 0, "b-codex")
		synctest.Wait()
		if after, _ := call(h.GetQuota, ctx, &pb.GetQuotaRequest{}); len(after.Quotas) != 1 || after.Quotas[0].Provider != pb.Provider_PROVIDER_CODEX || after.Quotas[0].Label != "b-codex" {
			t.Fatal("offline provider suppressed replacement wake", after)
		}
		fresh, _ := call(New(h.st).GetQuota, ctx, &pb.GetQuotaRequest{})
		if len(fresh.Quotas) != 0 {
			t.Fatal(fresh)
		}
	})
}

func TestQuotaFailover(t *testing.T) {
	h, ctx := newTestHub(t), t.Context()
	a, dropA := registerHost(t, h, "a", "1")
	b, _ := registerHost(t, h, "b", "1")
	c, _ := registerHost(t, h, "c", "1")
	// Prefer b's models to a's empty catalog. c's conflicting provider is ineligible.
	for id, provider := range map[string]pb.Provider{"b": pb.Provider_PROVIDER_CODEX, "c": pb.Provider_PROVIDER_CLAUDE} {
		profiles := catalogProfiles("available")
		profiles[0].Provider = provider
		if _, err := call(h.UpdateProfiles, ctx, &pb.UpdateProfilesRequest{HostId: id, WorkerBootId: "1", CatalogRevision: 1, Profiles: profiles}); err != nil {
			t.Fatal(err)
		}
	}
	const ready, unavailable = true, false
	const auth, transient = pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED, pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR
	for _, tc := range []struct {
		first, second pb.RefusalCode
		ready, want   bool
		label         string
	}{
		{auth, transient, unavailable, unavailable, "b"},
		{auth, 0, ready, ready, "a"},
		{transient, auth, unavailable, ready, "a"},
		{transient, transient, unavailable, ready, "a"},
		{auth, 0, unavailable, unavailable, "b"},
		{transient, 0, ready, ready, "a"},
	} {
		var wg sync.WaitGroup
		wg.Go(func() { h.pollQuota(ctx, true) })
		b.quota(next(t, b.commands), unavailable, tc.first, "b")
		a.quota(next(t, a.commands), tc.ready, tc.second, "a")
		wg.Wait()
		q, err := call(h.GetQuota, ctx, &pb.GetQuotaRequest{})
		if err != nil || len(q.Quotas) != 1 || (q.Quotas[0].RemainingPercent != nil) != tc.want || q.Quotas[0].Label != tc.label || len(c.commands) != 0 {
			t.Fatalf("%+v: %v %v", tc, q, err)
		}
	}
	// First-candidate READY short-circuits without probing the fallback host.
	var wg sync.WaitGroup
	wg.Go(func() { h.pollQuota(ctx, true) })
	b.quota(next(t, b.commands), ready, 0, "b-fast")
	wg.Wait()
	if q, _ := call(h.GetQuota, ctx, &pb.GetQuotaRequest{}); len(a.commands) != 0 || len(q.Quotas) != 1 || q.Quotas[0].Label != "b-fast" {
		t.Fatal("failed to short-circuit on ready", q, len(a.commands))
	}
	// Mismatched receipt identity and error-bearing READY payloads are rejected.
	wg.Go(func() { h.pollQuota(ctx, true) })
	b.result(&pb.ReportCommandResultRequest{CommandId: next(t, b.commands).CommandId, Result: &pb.ReportCommandResultRequest_Quota{
		Quota: &pb.ProfileQuota{ProfileKey: "other", Provider: pb.Provider_PROVIDER_CODEX, RemainingPercent: new(0.0), Label: "wrong"},
	}})
	a.result(&pb.ReportCommandResultRequest{CommandId: next(t, a.commands).CommandId, ErrorCode: transient, Result: &pb.ReportCommandResultRequest_Quota{
		Quota: &pb.ProfileQuota{ProfileKey: "test", Provider: pb.Provider_PROVIDER_CODEX, RemainingPercent: new(0.0), Label: "bogus"},
	}})
	wg.Wait()
	if q, _ := call(h.GetQuota, ctx, &pb.GetQuotaRequest{}); len(q.Quotas) != 1 || q.Quotas[0].Label != "b-fast" {
		t.Fatal("accepted malformed quota receipt", q)
	}
	signedOut := []*pb.ProfileInfo{{Key: "test", Provider: pb.Provider_PROVIDER_CODEX, UnavailableReason: "signed out"}}
	if _, err := call(h.UpdateProfiles, ctx, &pb.UpdateProfilesRequest{HostId: "b", WorkerBootId: "1", CatalogRevision: 2, Profiles: signedOut}); err != nil {
		t.Fatal(err)
	}
	dropA()
	if q, _ := call(h.GetQuota, ctx, &pb.GetQuotaRequest{}); len(q.Quotas) != 1 || q.Quotas[0].Label != "b-fast" {
		t.Fatal("lost reading advertised by offline host", q)
	}
	registerWorker(t, h, &pb.OpenCommandStreamRequest{HostId: "a", WorkerBootId: "2", Profiles: signedOut})
	if q, _ := call(h.GetQuota, ctx, &pb.GetQuotaRequest{}); len(q.Quotas) != 0 {
		t.Fatal("retained reading after last matching host signed out", q)
	}
}

func TestQuotaDisconnectAndRemoval(t *testing.T) {
	h, ctx := newTestHub(t), t.Context()
	profiles := catalogProfiles("available")
	for i := range 16 {
		profiles = append(profiles, &pb.ProfileInfo{Key: fmt.Sprint(i), Provider: pb.Provider_PROVIDER_CODEX})
	}
	commands, drop := registerWorker(t, h, &pb.OpenCommandStreamRequest{HostId: "a", WorkerBootId: "1", Profiles: profiles})
	b, _ := registerHost(t, h, "b", "1")
	var wg sync.WaitGroup
	wg.Go(func() { h.pollQuota(ctx, true) })
	next(t, commands)
	drop() // race the remaining enqueues, and interrupt any outstanding waits
	b.quota(next(t, b.commands), true, 0, "b")
	wg.Wait()
	q, _ := call(h.GetQuota, ctx, &pb.GetQuotaRequest{})
	if len(q.Quotas) != 1 || q.Quotas[0].Label != "b" {
		t.Fatal(q)
	}
	h.waiters.Range(func(key, _ any) bool {
		t.Errorf("leaked receipt %v", key)
		return true
	})
	registerWorker(t, h, &pb.OpenCommandStreamRequest{HostId: "a", WorkerBootId: "2"})
	wg.Go(func() { h.pollQuota(ctx, true) })
	late := next(t, b.commands)
	if _, err := call(h.UpdateProfiles, ctx, &pb.UpdateProfilesRequest{HostId: "b", WorkerBootId: "1", CatalogRevision: 1}); err != nil {
		t.Fatal(err)
	}
	b.quota(late, true, 0, "late")
	wg.Wait()
	if q, _ := call(h.GetQuota, ctx, &pb.GetQuotaRequest{}); len(q.Quotas) != 0 {
		t.Fatal("late quota resurrected removed profile", q)
	}
}

func TestClosePreservesObservedExit(t *testing.T) {
	h := newTestHub(t)
	p, drop := registerHost(t, h, "a", "1")
	parent, parentCtx := p.start(t.Context(), "parent")
	child, _ := p.start(parentCtx, "child")
	if _, err := call(h.CloseSession, t.Context(), &pb.CloseSessionRequest{SessionId: parent}); err == nil {
		t.Fatal("closed a parent with a live child")
	}
	out, err := call(h.CloseSession, t.Context(), &pb.CloseSessionRequest{SessionId: parent, IncludeChildren: true})
	if err != nil || len(out.ClosingSessionIds) != 2 {
		t.Fatal(out, err)
	}
	for range 2 {
		if !slices.Contains(out.ClosingSessionIds, next(t, p.commands).GetStopSession().GetSessionId()) {
			t.Fatal("missing subtree stop")
		}
	}
	exit := exitEvent(child, false, "signal SIGTERM")
	exit.WorkerSeq = 1
	p.event(exit)
	p.result(&pb.ReportCommandResultRequest{CommandId: "stop:" + child + ":0"})
	drop()
	registerHost(t, h, "a", "2")
	s, err := h.st.Read(t.Context()).GetSession(child)
	if err != nil || s.Phase != pb.SessionPhase_SESSION_PHASE_ENDED || s.EndReason != "signal SIGTERM" {
		t.Fatal(s, err)
	}
	s, err = h.st.Read(t.Context()).GetSession(parent)
	if err != nil || s.Phase != pb.SessionPhase_SESSION_PHASE_FAILED || s.EndReason != "worker disconnected" {
		t.Fatal(s, err)
	}
}

func TestLostAnswerReceiptReconcilesOnRetry(t *testing.T) {
	h, ctx := newTestHub(t), t.Context()
	p, _ := registerHost(t, h, "a", "1")
	id, parent := p.start(ctx, "parent")
	child, _ := p.start(parent, "child")
	i := &pb.Interaction{SessionId: id, ProviderRequestId: "q", IsBlocking: true, Kind: &pb.Interaction_PlanExit{PlanExit: &pb.PlanExitPrompt{}}}
	p.event(&pb.SessionEvent{SessionId: id, WorkerSeq: 1, Payload: &pb.SessionEvent_InteractionOpened{InteractionOpened: i}})
	e := exitEvent(child, true, "exit 0")
	e.WorkerSeq = 1
	p.event(e)
	q := &pb.AnswerInteractionRequest{SessionId: id, ProviderRequestId: "q", Answer: &pb.InteractionAnswer{Kind: &pb.InteractionAnswer_ApprovePlan{ApprovePlan: true}}}
	lost, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := call(h.AnswerInteraction, lost, q); done <- err }()
	first := next(t, p.commands)
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	go func() { _, err := call(h.AnswerInteraction, ctx, q); done <- err }()
	retry := next(t, p.commands)
	if retry.CommandId == first.CommandId || retry.GetAnswerInteraction() == nil {
		t.Fatal(retry)
	}
	p.result(&pb.ReportCommandResultRequest{CommandId: retry.CommandId, ErrorCode: pb.RefusalCode_REFUSAL_CODE_INTERACTION_NOT_PENDING})
	codeIs(t, <-done, pb.RefusalCode_REFUSAL_CODE_INTERACTION_NOT_PENDING)
	s, err := h.st.Read(ctx).GetSession(id)
	if err != nil || len(s.PendingInteractions) != 0 || s.Phase != pb.SessionPhase_SESSION_PHASE_IDLE {
		t.Fatal(s, err)
	}
	if report := next(t, p.commands).GetSendInput(); report.GetSessionId() != id || !strings.Contains(report.Text, child) {
		t.Fatal(report)
	}
}

func TestReconnectPreservesActiveTurnWithoutUpsert(t *testing.T) {
	h, ctx := newTestHub(t), t.Context()
	p, _ := registerHost(t, h, "a", "1")
	active, _ := p.start(ctx, "active")
	turn := &pb.SessionEvent{SessionId: active, WorkerSeq: 1, TurnId: "live", Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{Started: true}}}
	p.event(turn)
	done := make(chan error, 1)
	go func() {
		_, err := call(h.StartSession, ctx, &pb.StartSessionRequest{HostId: "a", ProfileKey: "test", Cwd: "/"})
		done <- err
	}()
	id := next(t, p.commands).GetStartRun().GetSessionId()
	err := h.write(ctx, func(c *change) error {
		if err := c.EnqueueReport(id, "interrupted"); err != nil {
			return err
		}
		return c.EnqueueReport(active, "child finished")
	})
	if err != nil {
		t.Fatal(err)
	}
	sub := make(chan *update, 8)
	h.mu.Lock()
	delete(h.owners, active)
	h.subs[sub] = &pb.SubscribeEventsRequest{SessionId: active}
	h.mu.Unlock()
	p, _ = registerHost(t, h, "a", "1", active, id)
	if stop := next(t, p.commands); stop.GetStopSession().GetSessionId() != id {
		t.Fatal(stop)
	}
	codeIs(t, <-done, pb.RefusalCode_REFUSAL_CODE_HOST_OFFLINE)
	s, err := h.st.Read(ctx).GetSession(id)
	if err != nil || s.Phase != pb.SessionPhase_SESSION_PHASE_FAILED || s.EndReason != "worker disconnected" {
		t.Fatal(s, err)
	}
	if cmd := next(t, p.commands).GetSendInput(); cmd.GetSessionId() != active || cmd.Text != "child finished" {
		t.Fatal(cmd)
	}
	if s := p.session(active); s.Phase != pb.SessionPhase_SESSION_PHASE_WORKING || s.ActiveTurnId != turn.TurnId || s.ActiveTurnStartedAtUnixMs != turn.TsUnixMs {
		t.Fatal(s)
	}
	delta := &pb.SessionEvent{SessionId: active, Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Partial: true}}}
	p.event(delta) // acceptance proves ownership was restored
	if len(sub) != 2 || (<-sub).GetHostUpdated() == nil || (<-sub).GetEvent() != delta {
		t.Fatal("expected only host update and partial for the surviving session")
	}
	// The interrupted start must not have drained its report.
	p.start(ctx, "next")
}

func TestReconnectRollbackKeepsPreviousStream(t *testing.T) {
	path, ctx := filepath.Join(t.TempDir(), "hub.sqlite"), t.Context()
	h := testHubAt(t, path)
	p, _ := registerHost(t, h, "a", "1")
	id, _ := p.start(ctx, "parent")
	if err := h.write(ctx, func(c *change) error { return c.EnqueueReport(id, "pending") }); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err = db.Exec("CREATE TRIGGER block_drain BEFORE DELETE ON pending_reports BEGIN SELECT raise(ABORT,'rollback'); END"); err != nil {
		t.Fatal(err)
	}
	err = h.openCommandStream(ctx, &pb.OpenCommandStreamRequest{HostId: "a", WorkerBootId: "2", LiveRuns: []*pb.LiveRun{{SessionId: id}, {SessionId: "orphan"}}}, func(*pb.OpenCommandStreamResponse) error { t.Fatal("rolled-back stream opened"); return nil })
	if err == nil {
		t.Fatal("registration committed")
	}
	var count int
	if err := db.QueryRow("SELECT count(*) FROM pending_reports WHERE to_session_id=?", id).Scan(&count); err != nil || count != 1 {
		t.Fatal(count, err)
	}
	p.start(ctx, "same stream")
}

func TestReportEventsBatchingSavepointAndDirty(t *testing.T) {
	path, ctx := filepath.Join(t.TempDir(), "batch.db"), t.Context()
	h := testHubAt(t, path)
	p, _ := registerHost(t, h, "a", "1")
	id, parent := p.start(ctx, "run")
	other, _ := p.start(parent, "owner")
	bind := &pb.SessionEvent_NativeIdBound{NativeIdBound: &pb.NativeIdBoundEvent{NativeId: "taken"}}
	p.event(&pb.SessionEvent{SessionId: other, WorkerSeq: 1, Payload: bind})
	sub := make(chan *update, 32)
	if _, err := h.snapshot(ctx, &pb.SubscribeEventsRequest{SessionId: id}, sub); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err = db.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatal(err)
	}

	partial := func() *pb.SessionEvent {
		return &pb.SessionEvent{SessionId: id, Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Partial: true}}}
	}
	i := &pb.Interaction{SessionId: id, ProviderRequestId: "q", IsBlocking: true, Kind: &pb.Interaction_PlanExit{PlanExit: &pb.PlanExitPrompt{}}}
	events := []*pb.SessionEvent{
		partial(),
		{SessionId: id, WorkerSeq: 1, TurnId: "t", TsUnixMs: 42, Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{Started: true}}},
		{SessionId: id, WorkerSeq: 2, Payload: bind},
		{SessionId: id, WorkerSeq: 3, Payload: &pb.SessionEvent_ToolCall{ToolCall: &pb.ToolCallEvent{}}},
		partial(), partial(),
		{SessionId: id, WorkerSeq: 4, Payload: &pb.SessionEvent_InteractionOpened{InteractionOpened: i}},
		{SessionId: id, WorkerSeq: 5, Payload: &pb.SessionEvent_InteractionResolved{InteractionResolved: &pb.InteractionResolvedEvent{ProviderRequestId: "q", Disposition: pb.InteractionDisposition_INTERACTION_DISPOSITION_EXPIRED}}},
	}
	report := func(events ...*pb.SessionEvent) []string {
		t.Helper()
		res, err := call(h.ReportEvents, ctx, &pb.ReportEventsRequest{HostId: "a", WorkerBootId: "1", Events: events})
		if err != nil {
			t.Fatal(err)
		}
		return res.FencedSessionIds
	}
	if got := report(events...); !slices.Equal(got, []string{id}) {
		t.Fatal(got)
	}
	// SQLite marks the last frame of each committed transaction with a nonzero database size.
	wal, err := os.ReadFile(path + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	commits := 0
	for offset := 32; offset < len(wal); offset += 24 + int(binary.BigEndian.Uint32(wal[8:])) {
		if binary.BigEndian.Uint32(wal[offset+4:]) != 0 {
			commits++
		}
	}
	if commits != 2 {
		t.Fatalf("got %d commits for two durable runs", commits)
	}
	if len(sub) != 9 {
		t.Fatalf("got %d frames", len(sub))
	}
	for _, index := range []int{0, 1, 3, -1, 4, 5, 6, 7, -1} {
		u := <-sub
		if index >= 0 {
			if u.GetEvent() != events[index] {
				t.Fatalf("event %d: %v", index, u)
			}
		} else if s := u.GetSessionUpsert(); s.GetActiveTurnId() != "t" || s.ActiveTurnStartedAtUnixMs != 42 || s.NativeId != "" || len(s.PendingInteractions) != 0 {
			t.Fatal("bad snapshot after run", u)
		}
	}
	if !p.session(id).Unread || p.latestSeq() != 5 {
		t.Fatal("lost attention or committed rejected event")
	}
	// The exit and parent report are already queued when the last write fails.
	if _, err := db.Exec(`CREATE TRIGGER reject_report BEFORE INSERT ON pending_reports
		BEGIN SELECT raise(ABORT,'rejected'); END`); err != nil {
		t.Fatal(err)
	}
	exit := exitEvent(other, true, "done")
	exit.WorkerSeq = 2
	if got := report(exit); !slices.Equal(got, []string{other}) || len(sub) != 0 || p.latestSeq() != 5 || p.session(other).Phase != pb.SessionPhase_SESSION_PHASE_IDLE {
		t.Fatal("failed exit leaked state or frames", got)
	}
	p.event(&pb.SessionEvent{SessionId: id, WorkerSeq: 6, Payload: &pb.SessionEvent_ToolCall{ToolCall: &pb.ToolCallEvent{}}})
	p.event(&pb.SessionEvent{SessionId: id, WorkerSeq: 7, Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Role: pb.MessageRole_MESSAGE_ROLE_THOUGHT}}})
	p.event(&pb.SessionEvent{SessionId: id, WorkerSeq: 8, Payload: &pb.SessionEvent_UsageUpdated{UsageUpdated: &pb.UsageUpdatedEvent{}}})
	if len(sub) != 3 || (<-sub).GetEvent() == nil || (<-sub).GetEvent() == nil || (<-sub).GetEvent() == nil {
		t.Fatal("tool, thought, or unchanged usage dirtied session")
	}
	if _, err := db.Exec(`CREATE TRIGGER unchanged BEFORE UPDATE OF model,effort ON sessions
		WHEN NEW.model=OLD.model AND NEW.effort=OLD.effort BEGIN SELECT raise(ABORT,'redundant update'); END`); err != nil {
		t.Fatal(err)
	}
	p.ack(p.send(&pb.SendMessageRequest{SessionId: id, Text: "change", Model: "m", Effort: new("high")}))
	if len(sub) != 2 || (<-sub).GetEvent() == nil || (<-sub).GetSessionUpsert().GetEffort() != "high" {
		t.Fatal("missing override upsert")
	}
	p.ack(p.send(&pb.SendMessageRequest{SessionId: id, Text: "same", Model: "m"}))
	if len(sub) != 1 || (<-sub).GetEvent() == nil {
		t.Fatal("unchanged override dirtied session")
	}
	cmd, done := p.send(&pb.SendMessageRequest{SessionId: id, Text: "clear", Effort: new("")})
	if input := cmd.GetSendInput(); input == nil || input.Effort == nil || *input.Effort != "" {
		t.Fatal(cmd)
	}
	p.ack(cmd, done)
	if len(sub) != 2 || (<-sub).GetEvent() == nil {
		t.Fatal("explicit clear did not dirty session")
	}
	if s := (<-sub).GetSessionUpsert(); s == nil || s.Model != "m" || s.Effort != "" {
		t.Fatal(s)
	}
}
