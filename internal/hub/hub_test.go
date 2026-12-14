package hub

import (
	"bytes"
	"context"
	"database/sql"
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
	"time"

	"connectrpc.com/connect"
	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	rpc "github.com/NielsdaWheelz/skid2/gen/skid/v1/skidv1connect"
	"github.com/NielsdaWheelz/skid2/internal/store"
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
	h, err := New(st, nil)
	if err != nil {
		t.Fatal(err)
	}
	return h
}
func connectHost(t *testing.T, h *Hub, id, boot string, live ...string) <-chan *pb.WorkerCommand {
	t.Helper()
	commands, _ := registerHost(t, h, id, boot, live...)
	return commands
}
func registerHost(t *testing.T, h *Hub, id, boot string, live ...string) (<-chan *pb.WorkerCommand, func()) {
	t.Helper()
	q := &pb.OpenCommandStreamRequest{HostId: id, WorkerBootId: boot, Profiles: []*pb.ProfileInfo{{Key: "test", Provider: pb.Provider_PROVIDER_CODEX}}}
	for _, id := range live {
		q.LiveRuns = append(q.LiveRuns, &pb.LiveRun{SessionId: id})
	}
	return registerWorker(t, h, q)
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
	codeIs(t, publish(5, "previous boot"), pb.RefusalCode_REFUSAL_CODE_PERMISSION_DENIED)
	current(true, "fresh")
	if !latest.Online || original.Profiles[0].Models[0].Id != "initial" {
		t.Fatal("mutated published snapshot", original, latest)
	}
}

func TestCatalogDuringStartAndSnapshot(t *testing.T) {
	h, ctx := newTestHub(t), t.Context()
	commands, _ := registerWorker(t, h, &pb.OpenCommandStreamRequest{HostId: "a", WorkerBootId: "1", Profiles: catalogProfiles("0")})
	p := testPeer{h, t, commands, "a", "1"}
	var wg sync.WaitGroup
	wg.Go(func() {
		for rev := int64(1); rev <= 200; rev++ {
			_, err := call(h.UpdateProfiles, ctx, &pb.UpdateProfilesRequest{
				HostId: "a", WorkerBootId: "1", CatalogRevision: rev, Profiles: catalogProfiles(fmt.Sprint(rev)),
			})
			if err != nil {
				t.Error(err)
				return
			}
		}
	})
	wg.Go(func() {
		for range 10 {
			s, err := call(h.GetSnapshot, ctx, &pb.GetSnapshotRequest{})
			if err != nil || s.Hosts[0].Profiles[0].Models[0].Id == "" {
				t.Error(s, err)
				return
			}
		}
	})
	p.start(ctx, "during refresh")
	wg.Wait()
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
	msg, err := call(h.SendMessage, ctx, &pb.SendMessageRequest{SessionId: id, Text: "second prompt", Model: "next", Effort: "high"})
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
		return err == nil && e == nil && s.Model == "next" && s.Effort == "high" && len(users) == 2 && users[0].Text == "first prompt" && len(users[0].Attachments) == 1 && users[0].Attachments[0].Sha256 == "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" && users[1].Text == "second prompt" && slices.Equal(turns, []bool{true, false, true, false})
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
	p.result(&pb.ReportCommandResultRequest{CommandId: cmd.CommandId})
	if e := <-done; e != nil {
		p.t.Fatal(e)
	}
	return id, WithSessionID(ctx, id)
}
func TestSubscriberOverflow(t *testing.T) {
	h, ctx := newTestHub(t), t.Context()
	p := testPeer{h, t, connectHost(t, h, "a", "1"), "a", "1"}
	id, _ := p.start(ctx, "stream")
	paused, resume := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		latest := int64(0)
		resync := false
		err := h.subscribeEvents(ctx, &pb.SubscribeEventsRequest{}, func(u *update) error {
			if u.GetHostUpdated() != nil {
				close(paused)
				<-resume
			}
			if e := u.GetEvent(); e != nil {
				if e.Seq <= latest {
					return fmt.Errorf("sequence %d after %d", e.Seq, latest)
				}
				latest = e.Seq
			}
			if v := u.GetResyncRequired(); v != nil {
				resync = true
			}
			return nil
		})
		if err == nil && !resync {
			err = errors.New("missing overflow marker")
		}
		done <- err
	}()
	<-paused
	for i := range 80 {
		p.event(&pb.SessionEvent{SessionId: id, WorkerSeq: int64(i + 1), Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Text: "x"}}})
	}
	close(resume)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("subscriber never resynced")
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
		q := &pb.SubscribeEventsRequest{Snapshot: &pb.GetSnapshotRequest{}}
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

	peer := testPeer{h, t, connectHost(t, h, "host", "1"), "host", "1"}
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
	rename("second")
	if !stream.Receive() || stream.Msg().GetEvent().GetSeq() != 2 || stream.Msg().GetEvent().GetTitleUpdated().GetTitle() != "second" {
		t.Fatal("expected live rename immediately after snapshot", stream.Msg(), stream.Err())
	}
}

func TestReplayToLiveWatermark(t *testing.T) {
	h, ctx := newTestHub(t), t.Context()
	p := testPeer{h, t, connectHost(t, h, "a", "1"), "a", "1"}
	id, _ := p.start(ctx, "replay")
	message := func(n int64, partial bool) *pb.SessionEvent {
		return &pb.SessionEvent{SessionId: id, WorkerSeq: n, Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Text: fmt.Sprint(n), Partial: partial, Role: pb.MessageRole_MESSAGE_ROLE_ASSISTANT}}}
	}
	p.event(message(1, false))
	ready, resume := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	delivered := make(chan *pb.SessionEvent, 8)
	done := make(chan error, 1)
	go func() {
		done <- h.subscribeEvents(ctx, &pb.SubscribeEventsRequest{SessionId: id}, func(v *update) error {
			if v.GetHostUpdated() != nil {
				close(ready)
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-resume:
				}
			}
			if e := v.GetEvent(); e != nil {
				delivered <- e
			}
			return nil
		})
	}()
	<-ready // Snapshot captured, but the subscriber has yet to read its history.
	p.event(message(0, true))
	var writers sync.WaitGroup
	for _, n := range []int64{2, 3} {
		writers.Go(func() { p.event(message(n, false)) })
	}
	writers.Wait()
	close(resume)
	var seqs []int64
	for range 4 {
		select {
		case e := <-delivered:
			if e.GetMessage().Partial != (e.Seq == 0) {
				t.Fatal(e)
			}
			if e.Seq > 0 {
				seqs = append(seqs, e.Seq)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("lost event across watermark")
		}
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	rows, e := call(h.GetEvents, t.Context(), &pb.GetEventsRequest{SessionId: id})
	if e != nil || len(rows.Events) != len(seqs) {
		t.Fatal(rows, e)
	}
	for i, row := range rows.Events {
		if row.Seq != seqs[i] {
			t.Fatal("out-of-order or duplicate update", seqs, rows)
		}
	}
	last := seqs[len(seqs)-1]
	read, e := call(h.MarkRead, t.Context(), &pb.MarkReadRequest{SessionId: id, ThroughSeq: last + 999})
	if e != nil || read.ReadSeq != last {
		t.Fatal(read, e)
	}
}

func TestWriterCollisionRollsBackEvent(t *testing.T) {
	h, ctx := newTestHub(t), t.Context()
	p := testPeer{h, t, connectHost(t, h, "a", "1"), "a", "1"}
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
	p := testPeer{h, t, connectHost(t, h, "a", "1"), "a", "1"}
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
}

func TestExitBeforeStartReceipt(t *testing.T) {
	for _, fails := range []bool{false, true} {
		t.Run(fmt.Sprint(fails), func(t *testing.T) {
			h, ctx := newTestHub(t), t.Context()
			p := testPeer{h, t, connectHost(t, h, "a", "1"), "a", "1"}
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

func TestStartFailureAndTimeout(t *testing.T) {
	for _, mode := range []string{"failure", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			h := newTestHub(t)
			ch := connectHost(t, h, "a", "1")
			p := testPeer{h, t, ch, "a", "1"}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := call(h.StartSession, ctx, &pb.StartSessionRequest{HostId: "a", ProfileKey: "test", Cwd: "/", InitialPrompt: "first", Attachments: []*pb.AttachmentUpload{{Filename: "x.txt", Data: []byte("x")}}})
				done <- err
			}()
			cmd := next(t, ch)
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
			if stop := next(t, ch); stop.GetStopSession().GetSessionId() != run.SessionId {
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
	p := testPeer{h, t, connectHost(t, h, "a", "1"), "a", "1"}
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
	s, err := h.st.Read(t.Context()).GetSession(last)
	if err != nil || s.ParentId == "" {
		t.Fatal(s, err)
	}
	_, err = call(h.StartSession, parent, &pb.StartSessionRequest{HostId: "a", ProfileKey: "test", Cwd: "/"})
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
	p.result(&pb.ReportCommandResultRequest{CommandId: cmd.CommandId})
	if e := <-done; e != nil {
		t.Fatal(e)
	}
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
	cmd, result := p.send(wake)
	p.result(&pb.ReportCommandResultRequest{CommandId: cmd.CommandId})
	if err := <-result; err != nil || p.session(dormant).ParentId != root {
		t.Fatal("wake under dormant parent", err)
	}
}
func TestAnswerAndDeferredReport(t *testing.T) {
	h := newTestHub(t)
	p := testPeer{h, t, connectHost(t, h, "a", "1"), "a", "1"}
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
	p.result(&pb.ReportCommandResultRequest{CommandId: cmd.CommandId})
	if e := <-done; e != nil {
		t.Fatal(e)
	}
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
	ch, drop := registerHost(t, h, "a", "1")
	a := testPeer{h, t, ch, "a", "1"}
	id, parentCtx := a.start(t.Context(), "parent")
	missing, _ := a.start(t.Context(), "missing")
	b := testPeer{h, t, connectHost(t, h, "b", "1"), "b", "1"}
	child, _ := b.start(parentCtx, "child")
	drop()
	e := exitEvent(child, true, "exit 0")
	e.WorkerSeq = 1
	b.event(e)
	ch, _ = registerHost(t, h, "a", "2", id, "orphan")
	if cmd := next(t, ch); cmd.GetStopSession().GetSessionId() != "orphan" {
		t.Fatal(cmd)
	}
	if cmd := next(t, ch); !strings.Contains(cmd.GetSendInput().GetText(), child) {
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
func TestRAMQuotaPollAndTurnRefresh(t *testing.T) {
	h := newTestHub(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p := testPeer{h, t, connectHost(t, h, "a", "1"), "a", "1"}
	id, _ := p.start(ctx, "s")
	calls := 0
	h.readQuota = func(context.Context) []*pb.ProfileQuota {
		calls++
		return []*pb.ProfileQuota{{ProfileKey: "test", Label: fmt.Sprint(calls), State: pb.QuotaState_QUOTA_STATE_READY}}
	}
	sub := make(chan *pb.ProfileQuota, 8)
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- h.subscribeEvents(ctx, &pb.SubscribeEventsRequest{}, func(u *update) error {
			if u.GetHostUpdated() != nil {
				close(ready)
			}
			if q := u.GetQuotaUpdated(); q != nil {
				sub <- q
			}
			return nil
		})
	}()
	<-ready
	polled := make(chan struct{})
	go func() { defer close(polled); h.RunQuota(ctx) }()
	for i := 1; i <= 2; i++ {
		select {
		case q := <-sub:
			if q.Label != fmt.Sprint(i) {
				t.Fatal(q)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("missing quota update")
		}
		snap, err := call(h.GetSnapshot, ctx, &pb.GetSnapshotRequest{})
		q, e := call(h.GetQuota, ctx, &pb.GetQuotaRequest{})
		if err != nil || e != nil || snap.Quotas[0].Label != fmt.Sprint(i) || q.Quotas[0].Label != fmt.Sprint(i) {
			t.Fatal(snap, q, err, e)
		}
		if i == 1 {
			p.event(&pb.SessionEvent{SessionId: id, WorkerSeq: 1, TurnId: "turn", Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{}}})
		}
	}
	cancel()
	<-polled
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	fresh, err := New(h.st, nil)
	if err != nil {
		t.Fatal(err)
	}
	q, _ := call(fresh.GetQuota, t.Context(), &pb.GetQuotaRequest{})
	if len(q.Quotas) != 0 {
		t.Fatal(q)
	}
}

func TestClosePreservesObservedExit(t *testing.T) {
	h := newTestHub(t)
	ch, drop := registerHost(t, h, "a", "1")
	p := testPeer{h, t, ch, "a", "1"}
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
		if !slices.Contains(out.ClosingSessionIds, next(t, ch).GetStopSession().GetSessionId()) {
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
	p := testPeer{h, t, connectHost(t, h, "a", "1"), "a", "1"}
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

func TestReconnectFailsAdvertisedStart(t *testing.T) {
	h, ctx := newTestHub(t), t.Context()
	p := testPeer{h, t, connectHost(t, h, "a", "1"), "a", "1"}
	done := make(chan error, 1)
	go func() {
		_, err := call(h.StartSession, ctx, &pb.StartSessionRequest{HostId: "a", ProfileKey: "test", Cwd: "/"})
		done <- err
	}()
	id := next(t, p.commands).GetStartRun().GetSessionId()
	err := h.write(ctx, func(c *change) error { return c.EnqueueReport(id, "child finished") })
	if err != nil {
		t.Fatal(err)
	}
	ch := connectHost(t, h, "a", "2", id)
	if stop := next(t, ch); stop.GetStopSession().GetSessionId() != id {
		t.Fatal(stop)
	}
	codeIs(t, <-done, pb.RefusalCode_REFUSAL_CODE_HOST_OFFLINE)
	s, err := h.st.Read(ctx).GetSession(id)
	if err != nil || s.Phase != pb.SessionPhase_SESSION_PHASE_FAILED || s.EndReason != "worker disconnected" {
		t.Fatal(s, err)
	}
	// A subsequent receipt proves all commands from the reconnect were delivered first.
	p = testPeer{h, t, ch, "a", "2"}
	p.start(ctx, "next")
}

func TestSubscribeFromReversePage(t *testing.T) {
	h, ctx := newTestHub(t), t.Context()
	p := testPeer{h, t, connectHost(t, h, "a", "1"), "a", "1"}
	id, _ := p.start(ctx, "history")
	for i := int64(1); i <= 5; i++ {
		e := message(&pb.Session{SessionId: id}, "turn", &pb.MessageEvent{Text: fmt.Sprint(i)})
		e.WorkerSeq = i
		p.event(e)
	}
	history, err := call(h.GetEvents, ctx, &pb.GetEventsRequest{SessionId: id})
	if err != nil {
		t.Fatal(err)
	}
	var seen []int64
	stop := errors.New("replay complete")
	err = h.subscribeEvents(ctx, &pb.SubscribeEventsRequest{SessionId: id, BeforeSeq: history.Events[3].Seq, Limit: 2}, func(u *update) error {
		if e := u.GetEvent(); e != nil {
			seen = append(seen, e.WorkerSeq)
			if e.WorkerSeq == 5 {
				return stop
			}
		}
		return nil
	})
	if !errors.Is(err, stop) || !slices.Equal(seen, []int64{2, 3, 4, 5}) {
		t.Fatal(seen, err)
	}
}

func TestReconnectRollbackKeepsPreviousStream(t *testing.T) {
	path, ctx := filepath.Join(t.TempDir(), "hub.sqlite"), t.Context()
	h := testHubAt(t, path)
	p := testPeer{h, t, connectHost(t, h, "a", "1"), "a", "1"}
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
