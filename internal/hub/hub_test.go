package hub

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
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

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newTestHub(t *testing.T) *Hub {
	t.Helper()
	return testHubAt(t, filepath.Join(t.TempDir(), "hub.sqlite"))
}
func testHubAt(t *testing.T, path string) *Hub {
	t.Helper()
	st, err := store.Open(path)
	check(t, err)
	t.Cleanup(func() { check(t, st.Close()) })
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
	check(t, publish(3, "latest"))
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
	check(t, publish(2, "stale"))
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

type testPeer struct {
	*Hub
	t        *testing.T
	commands <-chan *pb.WorkerCommand
	id, boot string
}

func (p testPeer) result(r *pb.ReportCommandResultRequest) {
	p.t.Helper()
	r.HostId, r.WorkerBootId = p.id, p.boot
	_, err := call(p.ReportCommandResult, p.t.Context(), r)
	check(p.t, err)
}
func (p testPeer) event(e *pb.SessionEvent) {
	p.t.Helper()
	e.TsUnixMs = time.Now().UnixMilli()
	r, err := call(p.ReportEvents, p.t.Context(), &pb.ReportEventsRequest{HostId: p.id, WorkerBootId: p.boot, Events: []*pb.SessionEvent{e}})
	if err != nil || len(r.GetFencedSessionIds()) > 0 {
		p.t.Fatalf("unexpected fence %v, %v", r, err)
	}
}

func (p testPeer) beginStart(ctx context.Context, req *pb.StartSessionRequest) (*pb.WorkerCommand, <-chan error) {
	p.t.Helper()
	req.HostId, req.ProfileKey, req.Cwd = p.id, "test", "/"
	done := make(chan error, 1)
	go func() { _, err := call(p.StartSession, ctx, req); done <- err }()
	return next(p.t, p.commands), done
}

func (p testPeer) start(parent, key string) string {
	p.t.Helper()
	cmd, done := p.beginStart(p.t.Context(), &pb.StartSessionRequest{ParentId: parent, ManualTitle: key})
	id := cmd.GetStartRun().GetSessionId()
	if id == "" {
		p.t.Fatal(cmd)
	}
	p.ack(cmd, done)
	return id
}

func (p testPeer) ack(cmd *pb.WorkerCommand, done <-chan error) {
	p.t.Helper()
	p.result(&pb.ReportCommandResultRequest{CommandId: cmd.CommandId})
	check(p.t, <-done)
}

func TestSubscriberOverflow(t *testing.T) {
	h, ctx := newTestHub(t), t.Context()
	p, _ := registerHost(t, h, "a", "1")
	id := p.start("", "stream")
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var latest int64
	var resync *pb.ResyncRequired
	err := h.Subscribe(ctx, &pb.SubscribeEventsRequest{}, func(u *update) error {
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
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	q := &pb.SubscribeEventsRequest{Snapshot: &pb.GetSnapshotRequest{}, AfterSeq: 99}
	received := errors.New("received expected frames")
	for seq := range int64(2) {
		var id string
		if seq == 1 {
			p, _ := registerHost(t, h, "a", "1")
			id = p.start("", "start")
			p.event(&pb.SessionEvent{SessionId: id, WorkerSeq: 1, Payload: &pb.SessionEvent_ToolCall{ToolCall: &pb.ToolCallEvent{}}})
		}
		unary, err := call(h.GetSnapshot, ctx, q.Snapshot)
		if err != nil || unary.LatestSeq != seq || len(unary.Sessions) != int(seq) {
			t.Fatal(unary, err)
		}
		first := true
		err = h.Subscribe(ctx, q, func(u *update) error {
			if first {
				first = false
				if !proto.Equal(u.GetSnapshot(), unary) {
					t.Fatal(u, unary)
				}
				if id == "" {
					return received
				}
				_, err := call(h.RenameSession, ctx, &pb.RenameSessionRequest{SessionId: id, ManualTitle: "live"})
				return err
			}
			if e := u.GetEvent(); e.GetSeq() != 2 || e.GetTitleUpdated().GetTitle() != "live" {
				t.Fatal(u)
			}
			return received
		})
		if err != received {
			t.Fatal(err)
		}
	}
}

func TestReplayToLiveWatermark(t *testing.T) {
	h, ctx := newTestHub(t), t.Context()
	p, _ := registerHost(t, h, "a", "1")
	id := p.start("", "replay")
	message := func(n int64, partial bool) *pb.SessionEvent {
		return &pb.SessionEvent{SessionId: id, WorkerSeq: n, Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Text: fmt.Sprint(n), Partial: partial, Role: pb.MessageRole_MESSAGE_ROLE_ASSISTANT}}}
	}
	p.event(message(1, false))
	p.event(message(2, false))
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var seqs []int64
	var prefix []*update
	err := h.Subscribe(ctx, &pb.SubscribeEventsRequest{SessionId: id, AfterSeq: 1}, func(u *update) error {
		if len(seqs) == 0 && u.GetEvent() == nil {
			prefix = append(prefix, u)
		}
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
	if len(prefix) != 2 || prefix[0].GetHostUpdated().GetHostId() != "a" || prefix[1].GetUsageReplaced() != h.usage {
		t.Fatalf("expected host then usage before replay, got %v", prefix)
	}
	if !errors.Is(err, context.Canceled) || !slices.Equal(seqs, []int64{2, 0, 3, 4}) {
		t.Fatal("lost or duplicated updates across watermark", seqs, err)
	}
	if s := p.session(id); s.AttentionSeq != 0 || s.AckSeq != 0 {
		t.Fatal(s)
	}
}

type beginContext struct {
	context.Context
	entered func()
}

func (c beginContext) Done() <-chan struct{} { c.entered(); return c.Context.Done() }
func TestPartialWhileWriterBusy(t *testing.T) {
	path, ctx := filepath.Join(t.TempDir(), "hub.sqlite"), t.Context()
	h := testHubAt(t, path)
	p, _ := registerHost(t, h, "a", "1")
	id := p.start("", "run")
	sub := make(chan *update, 2)
	h.mu.Lock()
	h.subs[sub] = &pb.SubscribeEventsRequest{SessionId: id}
	h.mu.Unlock()

	// This separate connection owns SQLite's write lock. The hub writer can
	// acquire the store's Go mutex but cannot finish BEGIN IMMEDIATE.
	db, err := sql.Open("sqlite", path+"?_txlock=immediate")
	check(t, err)
	defer func() { _ = db.Close() }()
	tx, err := db.BeginTx(ctx, nil)
	check(t, err)
	busy, done := make(chan struct{}), make(chan error, 1)
	writer := beginContext{ctx, sync.OnceFunc(func() { close(busy) })}
	go func() {
		_, err := call(h.RenameSession, writer, &pb.RenameSessionRequest{SessionId: id, ManualTitle: "renamed"})
		done <- err
	}()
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
	for _, tc := range []struct {
		name            string
		exitOK, refused bool
	}{
		{"ended", true, false},
		{"failed", false, false},
		{"refused", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, ctx := newTestHub(t), t.Context()
			p, _ := registerHost(t, h, "a", "1")
			done := make(chan error, 1)
			go func() {
				r, err := call(h.StartSession, ctx, &pb.StartSessionRequest{HostId: "a", ProfileKey: "test", Cwd: "/", InitialPrompt: "fast"})
				if !tc.refused && err == nil && (r.Session.EndReason != "early exit" || r.TurnId != "turn") {
					err = fmt.Errorf("unexpected start result: %v", r)
				}
				done <- err
			}()
			cmd := next(t, p.commands)
			id := cmd.GetStartRun().SessionId
			exit := exitEvent(id, tc.exitOK, "early exit")
			exit.WorkerSeq = 2
			msg := message(&pb.Session{SessionId: id}, "turn", &pb.MessageEvent{Text: "done", Role: pb.MessageRole_MESSAGE_ROLE_ASSISTANT})
			msg.WorkerSeq = 1
			r, err := call(h.ReportEvents, ctx, &pb.ReportEventsRequest{HostId: p.id, WorkerBootId: p.boot, Events: []*pb.SessionEvent{msg, exit}})
			if err != nil || len(r.FencedSessionIds) != 0 {
				t.Fatal(r, err)
			}
			receipt := &pb.ReportCommandResultRequest{CommandId: cmd.CommandId, Result: &pb.ReportCommandResultRequest_TurnId{TurnId: "turn"}}
			if tc.refused {
				receipt.ErrorCode = pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR
			}
			p.result(receipt)
			err = <-done
			if tc.refused {
				codeIs(t, err, receipt.ErrorCode)
			} else {
				check(t, err)
			}
			history, err := call(h.GetEvents, ctx, &pb.GetEventsRequest{SessionId: id})
			if err != nil || len(history.Events) < 2 || history.Events[1].GetSessionExited().GetReason() != "early exit" {
				t.Fatal(history, err)
			}
			if tc.refused {
				if len(history.Events) != 2 {
					t.Fatal("refused input recorded", history)
				}
			} else if len(history.Events) != 3 || history.Events[2].Incarnation != 0 || history.Events[2].TurnId != "turn" ||
				history.Events[2].GetMessage().GetRole() != pb.MessageRole_MESSAGE_ROLE_USER || history.Events[2].GetMessage().Text != "fast" {
				t.Fatal("missing accepted input", history)
			}
		})
	}
}

func TestResolveHostCWD(t *testing.T) {
	for _, tc := range []struct{ raw, home, want string }{
		{"~", "/home/me///", "/home/me"}, {"~/link/../sub/", "/home/me/", "/home/me/link/../sub/"},
		{"~/sub", "/", "/sub"}, {"~", "/", "/"}, {"/", "", "/"}, {"/link/../dir", "", "/link/../dir"},
		{"~user/sub", "/home/me", ""}, {"sub", "/home/me", ""}, {"~", "", ""},
	} {
		got, err := resolveHostCWD(tc.raw, tc.home)
		if tc.want == "" {
			codeIs(t, err, pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT)
		} else if err != nil || got != tc.want {
			t.Fatal(tc, got, err)
		}
	}
}

func TestStartFailureAndTimeout(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		h := newTestHub(t)
		p, _ := registerHost(t, h, "a", "1")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		cmd, done := p.beginStart(ctx, &pb.StartSessionRequest{InitialPrompt: "first", Attachments: []*pb.AttachmentUpload{{Filename: "a"}}})
		run := cmd.GetStartRun()
		if run.GetInitialPrompt() != "first" || len(run.Attachments) != 1 {
			t.Fatal(cmd)
		}
		if cancelled {
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
		} else {
			p.result(&pb.ReportCommandResultRequest{CommandId: cmd.CommandId, ErrorMessage: "initial turn failed"})
			codeIs(t, <-done, pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR)
		}
		id := run.SessionId
		if stop := next(t, p.commands); stop.GetStopSession().GetSessionId() != id || stop.CommandId != "stop:"+id+":0" {
			t.Fatal(stop)
		}
		if s := p.session(id); s.Phase != pb.SessionPhase_SESSION_PHASE_FAILED || s.EndReason == "" {
			t.Fatal(s)
		}
		_, err := call(h.SendMessage, t.Context(), &pb.SendMessageRequest{SessionId: id, Text: "retry"})
		codeIs(t, err, pb.RefusalCode_REFUSAL_CODE_SESSION_ENDED)
		if !strings.Contains(err.Error(), "session failed before starting") {
			t.Fatal(err)
		}
		rows, err := call(h.GetEvents, t.Context(), &pb.GetEventsRequest{SessionId: id})
		if err != nil || len(rows.Events) != 1 || rows.Events[0].GetSessionExited() == nil {
			t.Fatal(rows, err)
		}
	}
}

func TestAncestorClosureAndOrderedUpsert(t *testing.T) {
	h, ctx := newTestHub(t), t.Context()
	p, _ := registerHost(t, h, "a", "1")
	// Oldest id wins any tie for the most recently ended row.
	decoy := p.start("", "decoy")
	root := p.start("", "root")
	middle := p.start(root, "middle")
	sub := make(chan *update, 32)
	if _, err := h.snapshot(ctx, &pb.SubscribeEventsRequest{}, sub); err != nil {
		t.Fatal(err)
	}
	upserts := func() []string {
		var ids []string
		for len(sub) > 0 {
			if s := (<-sub).GetSessionUpsert(); s != nil {
				ids = append(ids, s.SessionId)
			}
		}
		return ids
	}
	child := p.start(middle, "child")
	if got := upserts(); !slices.Equal(got, []string{child, child}) {
		t.Fatal("birth upserts", got)
	}
	p.dormant(middle)
	p.dormant(root)
	p.dormant(decoy)
	family := []string{root, middle, child}
	snapshot := func(ended bool, want ...string) {
		t.Helper()
		snap, err := call(h.GetSnapshot, ctx, &pb.GetSnapshotRequest{IncludeEnded: ended, EndedLimit: 1})
		var ids []string
		for _, s := range snap.GetSessions() {
			ids = append(ids, s.SessionId)
		}
		if err != nil || !slices.Equal(ids, want) {
			t.Fatalf("snapshot %v, want %v: %v", ids, want, err)
		}
	}
	snapshot(true, decoy, root, middle, child)
	snapshot(false, family...)
	p.dormant(child)
	snapshot(false)
	_, err := call(h.StartSession, ctx, &pb.StartSessionRequest{ParentId: middle, HostId: "a", ProfileKey: "test", Cwd: "/"})
	codeIs(t, err, pb.RefusalCode_REFUSAL_CODE_SESSION_CLOSING)
	upserts()
	p.ack(p.send(&pb.SendMessageRequest{SessionId: child, Text: "wake"}))
	// The first three frames publish the wake. Activation updates just the child.
	if got := upserts(); !slices.Equal(got, []string{root, middle, child, child}) {
		t.Fatal("wake and activation upserts", got)
	}
	snapshot(true, decoy, root, middle, child)
}

func TestUnlimitedTreeAndClosingAncestor(t *testing.T) {
	h, ctx := newTestHub(t), t.Context()
	p, _ := registerHost(t, h, "a", "1")
	root := p.start("", "root")
	parent := root
	for range 5 {
		parent = p.start(parent, "level")
	}
	leaf := p.start(parent, "leaf")
	p.dormant(leaf)
	p.dormant(parent)
	for range 17 {
		p.start(root, "sibling")
	}
	out, err := call(h.CloseSession, ctx, &pb.CloseSessionRequest{SessionId: root, IncludeChildren: true})
	if err != nil || len(out.ClosingSessionIds) != 22 {
		t.Fatal(out, err)
	}
	_, err = call(h.SendMessage, ctx, &pb.SendMessageRequest{SessionId: leaf, Text: "wake"})
	codeIs(t, err, pb.RefusalCode_REFUSAL_CODE_SESSION_CLOSING)
}

func TestActiveScopesAndChildAttention(t *testing.T) {
	h, ctx := newTestHub(t), t.Context()
	p, _ := registerHost(t, h, "a", "1")
	root := p.start("", "root")
	child := p.start(root, "child")
	sub := make(chan *update, 32)
	if _, err := h.snapshot(ctx, &pb.SubscribeEventsRequest{}, sub); err != nil {
		t.Fatal(err)
	}
	scope := func(seq int64, status pb.ScopeStatus, label string) {
		t.Helper()
		life := &pb.ScopeLifecycleEvent{Label: label, Model: "model", Status: status}
		p.event(&pb.SessionEvent{SessionId: child, WorkerSeq: seq, ScopeId: "s", Payload: &pb.SessionEvent_ScopeLifecycle{ScopeLifecycle: life}})
		if len(sub) != 2 || (<-sub).GetEvent().GetScopeLifecycle() != life {
			t.Fatal("expected lifecycle and upsert")
		}
		s := (<-sub).GetSessionUpsert()
		if !proto.Equal(s, p.session(child)) || s.AttentionSeq > s.AckSeq {
			t.Fatal(s)
		}
		if status == pb.ScopeStatus_SCOPE_STATUS_RUNNING {
			want := &pb.ActiveScope{ScopeId: "s", Label: label, Model: "model"}
			if len(s.ActiveScopes) != 1 || !proto.Equal(s.ActiveScopes[0], want) {
				t.Fatal(s)
			}
		} else if len(s.ActiveScopes) != 0 {
			t.Fatal("terminal scope survived", s)
		}
	}
	scope(1, pb.ScopeStatus_SCOPE_STATUS_RUNNING, "first")
	scope(2, pb.ScopeStatus_SCOPE_STATUS_RUNNING, "renamed")
	reply := &pb.SessionEvent_Message{Message: &pb.MessageEvent{Role: pb.MessageRole_MESSAGE_ROLE_ASSISTANT}}
	p.event(&pb.SessionEvent{SessionId: child, WorkerSeq: 3, ScopeId: "s", Payload: reply})
	p.event(&pb.SessionEvent{SessionId: child, WorkerSeq: 4, ScopeId: "s", Payload: &pb.SessionEvent_ToolCall{ToolCall: &pb.ToolCallEvent{}}})
	p.event(&pb.SessionEvent{SessionId: child, WorkerSeq: 5, Payload: reply})
	if len(sub) != 3 || (<-sub).GetEvent().GetScopeId() != "s" || (<-sub).GetEvent().GetToolCall() == nil || (<-sub).GetEvent().GetMessage() == nil || p.session(child).AttentionSeq > p.session(child).AckSeq {
		t.Fatal("history dirtied child")
	}
	scope(6, pb.ScopeStatus_SCOPE_STATUS_COMPLETED, "")
	scope(7, pb.ScopeStatus_SCOPE_STATUS_RUNNING, "again")
	scope(8, pb.ScopeStatus_SCOPE_STATUS_FAILED, "")
	scope(9, pb.ScopeStatus_SCOPE_STATUS_RUNNING, "again")
	scope(10, pb.ScopeStatus_SCOPE_STATUS_CANCELLED, "")
	scope(11, pb.ScopeStatus_SCOPE_STATUS_RUNNING, "open")
	if _, err := call(h.CloseSession, ctx, &pb.CloseSessionRequest{SessionId: child}); err != nil {
		t.Fatal(err)
	}
	if next(t, p.commands).GetStopSession().GetSessionId() != child {
		t.Fatal("missing child stop")
	}
	exit := exitEvent(child, false, "signal SIGTERM")
	exit.WorkerSeq = 12
	p.event(exit)
	if s := p.session(child); s.AttentionSeq > s.AckSeq || s.Phase != pb.SessionPhase_SESSION_PHASE_ENDED || len(s.ActiveScopes) != 0 {
		t.Fatal(s)
	}
	rows, err := call(h.GetEvents, ctx, &pb.GetEventsRequest{SessionId: child, AfterSeq: exit.Seq - 1})
	if err != nil || len(rows.Events) != 1 || !rows.Events[0].GetSessionExited().GetOk() || rows.Events[0].GetSessionExited().Reason != "signal SIGTERM" {
		t.Fatal(rows, err)
	}
	other := p.start(root, "failed")
	i := &pb.Interaction{SessionId: other, ProviderRequestId: "q", Kind: &pb.Interaction_PlanExit{PlanExit: &pb.PlanExitPrompt{}}}
	failed := exitEvent(other, false, "crash")
	failed.WorkerSeq = 3
	p.event(&pb.SessionEvent{SessionId: other, WorkerSeq: 1, Payload: &pb.SessionEvent_InteractionOpened{InteractionOpened: i}})
	if s := p.session(other); s.AttentionSeq != 0 {
		t.Fatal("interaction advanced attention_seq", s)
	}
	errEv := &pb.SessionEvent{SessionId: other, WorkerSeq: 2, Payload: &pb.SessionEvent_Error{Error: &pb.ErrorEvent{Message: "oops"}}}
	p.event(errEv)
	if s := p.session(other); s.AttentionSeq != errEv.Seq || s.AckSeq != 0 {
		t.Fatal("missing error attention", s)
	}
	p.event(failed)
	if s := p.session(other); s.AttentionSeq != failed.Seq || s.AckSeq != 0 {
		t.Fatal("missing failed exit attention", s)
	}
	if _, err := call(h.CloseSession, ctx, &pb.CloseSessionRequest{SessionId: other, AckThroughSeq: failed.Seq}); err != nil {
		t.Fatal("settle failed", err)
	}
	if s := p.session(other); s.AckSeq != failed.Seq || s.AttentionSeq > s.AckSeq {
		t.Fatal("settle did not ack", s)
	}
	rows, err = call(h.GetEvents, ctx, &pb.GetEventsRequest{SessionId: root})
	if err != nil || len(rows.Events) != 0 || p.session(root).AttentionSeq > p.session(root).AckSeq {
		t.Fatal("child exit changed parent", rows, err)
	}
	for len(sub) > 0 {
		if s := (<-sub).GetSessionUpsert(); s.GetSessionId() == root {
			t.Fatal("child exit dirtied root", s)
		}
	}
	p.event(&pb.SessionEvent{SessionId: root, WorkerSeq: 1, ScopeId: "s", Payload: reply})
	p.event(&pb.SessionEvent{SessionId: root, WorkerSeq: 2, ScopeId: "s", Payload: &pb.SessionEvent_ToolCall{ToolCall: &pb.ToolCallEvent{}}})
	p.event(&pb.SessionEvent{SessionId: root, WorkerSeq: 3, ScopeId: "s", Payload: &pb.SessionEvent_Error{Error: &pb.ErrorEvent{}}})
	if len(sub) != 3 || (<-sub).GetEvent().GetMessage() == nil || (<-sub).GetEvent().GetToolCall() == nil || (<-sub).GetEvent().GetError() == nil || p.session(root).AttentionSeq > p.session(root).AckSeq {
		t.Fatal("scoped history dirtied root")
	}
	blocking := &pb.Interaction{SessionId: root, ProviderRequestId: "q", IsBlocking: true, Kind: i.Kind}
	p.event(&pb.SessionEvent{SessionId: root, WorkerSeq: 4, ScopeId: "s", Payload: &pb.SessionEvent_InteractionOpened{InteractionOpened: blocking}})
	if len(sub) != 2 || (<-sub).GetEvent().GetInteractionOpened() == nil {
		t.Fatal("expected scoped interaction and upsert")
	}
	if s := (<-sub).GetSessionUpsert(); s.GetSessionId() != root || s.Phase != pb.SessionPhase_SESSION_PHASE_AWAITING_INTERACTION || s.AttentionSeq > s.AckSeq || !proto.Equal(pending(s, "q"), blocking) {
		t.Fatal("missing blocking interaction", s)
	}
	resolved := &pb.InteractionResolvedEvent{ProviderRequestId: "q", Disposition: pb.InteractionDisposition_INTERACTION_DISPOSITION_CANCELLED}
	p.event(&pb.SessionEvent{SessionId: root, WorkerSeq: 5, ScopeId: "s", Payload: &pb.SessionEvent_InteractionResolved{InteractionResolved: resolved}})
	if len(sub) != 2 || (<-sub).GetEvent().GetInteractionResolved() == nil {
		t.Fatal("expected scoped resolution and upsert")
	}
	if s := (<-sub).GetSessionUpsert(); s.GetSessionId() != root || s.Phase != pb.SessionPhase_SESSION_PHASE_IDLE || s.AttentionSeq > s.AckSeq || len(s.PendingInteractions) != 0 {
		t.Fatal("scoped interaction survived resolution", s)
	}
}

func TestReconnectStopsOrphan(t *testing.T) {
	h := newTestHub(t)
	a, drop := registerHost(t, h, "a", "1")
	id := a.start("", "parent")
	missing := a.start("", "missing")
	drop()
	a, _ = registerHost(t, h, "a", "2", id, "orphan")
	if cmd := next(t, a.commands); cmd.GetStopSession().GetSessionId() != "orphan" {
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

func (p testPeer) publish(rev int64, profiles []*pb.ProfileInfo) {
	p.t.Helper()
	_, err := call(p.UpdateProfiles, p.t.Context(), &pb.UpdateProfilesRequest{HostId: p.id, WorkerBootId: p.boot, CatalogRevision: rev, Profiles: profiles})
	check(p.t, err)
}

func (p testPeer) quota(cmd *pb.WorkerCommand, r *pb.UsageReading, code pb.RefusalCode) {
	p.t.Helper()
	if cmd.GetReadQuotaProfileKey() == "" {
		p.t.Fatal("expected quota command", cmd)
	}
	res := &pb.ReportCommandResultRequest{CommandId: cmd.CommandId, ErrorCode: code}
	if r != nil {
		res.Result = &pb.ReportCommandResultRequest_Reading{Reading: r}
	}
	p.result(res)
}

func reading(reset int64) *pb.UsageReading {
	return &pb.UsageReading{ReadAtUnixMs: time.Now().UnixMilli(), Week: &pb.QuotaWindow{ResetsAtUnixMs: reset}}
}

func TestRAMQuotaPollAndTurnRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, ctx := newTestHub(t), t.Context()
		sub := make(chan *update, 32)
		_, err := h.snapshot(ctx, &pb.SubscribeEventsRequest{}, sub)
		check(t, err)
		go h.RunQuota(ctx)
		profiles := []*pb.ProfileInfo{{Key: "test", Provider: pb.Provider_PROVIDER_CODEX}, {Key: "other", Provider: pb.Provider_PROVIDER_CODEX},
			{Key: "missing", Provider: pb.Provider_PROVIDER_CODEX, UnavailableReason: "no directory"}}
		commands, drop := registerWorker(t, h, &pb.OpenCommandStreamRequest{HostId: "a", WorkerBootId: "1", Profiles: profiles})
		p := testPeer{h, t, commands, "a", "1"}
		sweep := func() {
			t.Helper()
			a, b := next(t, commands), next(t, commands)
			p.quota(a, reading(0), 0)
			p.quota(b, reading(0), 0)
			synctest.Wait()
		}
		sweep()
		snap, err := call(h.GetSnapshot, ctx, &pb.GetSnapshotRequest{})
		check(t, err)
		q := snap.Usage.Accounts
		if len(q) != 3 || q[0].Label != "missing" || q[0].Reading != nil || q[1].ProfileKey != "other" || q[2].ProfileKey != "test" {
			t.Fatal(snap)
		}
		id := p.start("", "s")
		for seq := range int64(2) {
			p.event(&pb.SessionEvent{SessionId: id, WorkerSeq: seq + 1, TurnId: "turn", Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{}}})
		}
		time.Sleep(9 * time.Second)
		synctest.Wait()
		if len(commands) != 0 {
			t.Fatal("ignored cooldown")
		}
		time.Sleep(time.Second)
		cmd := next(t, commands)
		if cmd.GetReadQuotaProfileKey() != "test" {
			t.Fatal(cmd)
		}
		p.quota(cmd, reading(0), 0)
		synctest.Wait()
		current, err := call(h.GetQuota, ctx, &pb.GetQuotaRequest{})
		if err != nil || len(commands) != 0 || current.Accounts[2].Reading.ReadAtUnixMs-q[2].Reading.ReadAtUnixMs != 10_000 {
			t.Fatal(snap, current, err)
		}
		time.Sleep(5*time.Minute - 10*time.Second)
		sweep()
		var updates []*pb.GetQuotaResponse
		for len(sub) > 0 {
			if u := (<-sub).GetUsageReplaced(); u != nil {
				updates = append(updates, u)
			}
		}
		if len(updates) != 4 || updates[1] != snap.Usage || updates[2] != current || updates[3].Accounts[2].Reading.ReadAtUnixMs != time.Now().UnixMilli() {
			t.Fatal("expected catalog, complete sweep, repeated-value turn and periodic refresh", updates)
		}
		p.publish(1, []*pb.ProfileInfo{{Key: "test", Provider: pb.Provider_PROVIDER_CLAUDE}})
		if len(h.usage.Accounts) != 1 || h.usage.Accounts[0].Reading != nil {
			t.Fatal("retained switched provider", h.usage)
		}
		time.Sleep(10 * time.Second)
		p.quota(next(t, commands), reading(0), 0)
		synctest.Wait()
		drop()
		b, _ := registerHost(t, h, "b", "1")
		time.Sleep(10 * time.Second)
		b.quota(next(t, b.commands), reading(0), 0)
		synctest.Wait()
		after, _ := call(h.GetQuota, ctx, &pb.GetQuotaRequest{})
		if len(after.Accounts) != 2 || after.Accounts[0].Provider != pb.Provider_PROVIDER_CODEX || after.Accounts[1].Provider != pb.Provider_PROVIDER_CLAUDE || after.Accounts[0].Reading == nil || after.Accounts[1].Reading == nil {
			t.Fatal(after)
		}
		fresh, _ := call(New(h.st).GetQuota, ctx, &pb.GetQuotaRequest{})
		if len(fresh.Accounts) != 0 {
			t.Fatal(fresh)
		}
	})
}

func TestQuotaFailover(t *testing.T) {
	h, ctx := newTestHub(t), t.Context()
	a, dropA := registerHost(t, h, "a", "1")
	b, _ := registerHost(t, h, "b", "1")
	primary := []*pb.ProfileInfo{{Key: "test", Provider: pb.Provider_PROVIDER_CODEX, Label: "primary"}}
	a.publish(1, primary)
	b.publish(1, catalogProfiles("available"))
	sub := make(chan *update, 10)
	_, err := h.snapshot(ctx, &pb.SubscribeEventsRequest{}, sub)
	check(t, err)
	const auth, transient = pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED, pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR
	var wg sync.WaitGroup
	for _, tc := range []struct {
		first, second pb.RefusalCode
		fallback      *pb.UsageReading
		want          bool
	}{
		{auth, transient, nil, false},
		{auth, 0, reading(0), true},
		{transient, auth, nil, true},
		{transient, transient, nil, true},
		{auth, 0, nil, false},
		{transient, 0, reading(0), true},
	} {
		before := h.usage
		wg.Go(func() { h.pollQuota(ctx, true, 0, 0) })
		b.quota(next(t, b.commands), nil, tc.first)
		a.quota(next(t, a.commands), tc.fallback, tc.second)
		wg.Wait()
		q := h.usage.Accounts[0]
		if (q.Reading != nil) != tc.want || q.Label != "primary" {
			t.Fatalf("%+v: %v", tc, q)
		}
		if tc.fallback == nil && (tc.first == transient || tc.second == transient) {
			if before != h.usage || len(sub) != 0 {
				t.Fatalf("transient sweep replaced usage or sent %d updates", len(sub))
			}
		} else if before == h.usage || len(sub) != 1 || (<-sub).GetUsageReplaced() != h.usage {
			t.Fatal("missing complete update")
		}
	}
	wg.Go(func() { h.pollQuota(ctx, true, 0, 0) })
	b.quota(next(t, b.commands), reading(123), 0)
	wg.Wait()
	if len(a.commands) != 0 || h.usage.Accounts[0].Reading.Week.ResetsAtUnixMs != 123 {
		t.Fatal("failed to short circuit", h.usage)
	}
	signedOut := []*pb.ProfileInfo{{Key: "test", Provider: pb.Provider_PROVIDER_CODEX, UnavailableReason: "signed out"}}
	b.publish(2, signedOut)
	dropA()
	if h.usage.Accounts[0].Reading == nil || h.usage.Accounts[0].Label != "primary" {
		t.Fatal("lost offline advertisement", h.usage)
	}
	registerWorker(t, h, &pb.OpenCommandStreamRequest{HostId: "a", WorkerBootId: "2", Profiles: signedOut})
	if len(h.usage.Accounts) != 1 || h.usage.Accounts[0].Reading != nil {
		t.Fatal(h.usage)
	}
}

func TestQuotaReplicaArrival(t *testing.T) {
	for _, code := range []pb.RefusalCode{0, pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED, pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR} {
		h, ctx := newTestHub(t), t.Context()
		a, _ := registerHost(t, h, "a", "1")
		var wg sync.WaitGroup
		wg.Go(func() { h.pollQuota(ctx, true, 0, 0) })
		a.quota(next(t, a.commands), reading(0), 0)
		wg.Wait()
		before := h.usage
		wg.Go(func() { h.pollQuota(ctx, true, 0, 0) })
		cmd := next(t, a.commands)
		registerHost(t, h, "b", "1")
		a.quota(cmd, nil, code)
		wg.Wait()
		if h.usage != before || (len(h.pollWake) > 0) != (code != pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR) {
			t.Fatal(code, h.usage, h.dirtyQuota)
		}
	}
}

func TestQuotaReplicaReconnect(t *testing.T) {
	h := newTestHub(t)
	register := func(id, boot string) testPeer {
		commands, _ := registerWorker(t, h, &pb.OpenCommandStreamRequest{HostId: id, WorkerBootId: boot,
			Profiles: []*pb.ProfileInfo{{Key: "test", Provider: pb.Provider_PROVIDER_CLAUDE}}})
		return testPeer{h, t, commands, id, boot}
	}
	a := register("a", "1")
	register("b", "1")
	var wg sync.WaitGroup
	poll := func() { h.pollQuota(t.Context(), true, 0, 0) }
	wg.Go(poll)
	initial := reading(0)
	initial.FiveHour = &pb.QuotaWindow{UsedMilliPercent: 100_000}
	a.quota(next(t, a.commands), initial, 0)
	wg.Wait()
	if h.usage.Accounts[0].Reading.GetFiveHour() == nil {
		t.Fatal(h.usage)
	}
	// B reconnects while A is still being probed. Its new stream must be tried
	// in this sweep, and the replacement reading must drop the spent five-hour slot.
	wg.Go(poll)
	cmd := next(t, a.commands)
	b := register("b", "2")
	a.quota(cmd, nil, 0)
	fresh := reading(0)
	fresh.Week.UsedMilliPercent = 23_000
	b.quota(next(t, b.commands), fresh, 0)
	wg.Wait()
	if got := h.usage.Accounts[0].Reading; got.GetFiveHour() != nil || got.GetWeek().GetUsedMilliPercent() != 23_000 || initial.FiveHour == nil {
		t.Fatal(h.usage)
	}
	// A definitive empty response from the replacement also counts for unanimity.
	wg.Go(poll)
	cmd = next(t, a.commands)
	b = register("b", "3")
	a.quota(cmd, nil, 0)
	b.quota(next(t, b.commands), nil, 0)
	wg.Wait()
	if h.usage.Accounts[0].Reading != nil || len(h.pollWake) != 0 {
		t.Fatal("probed replica treated as untried", h.usage)
	}
}

func TestQuotaSkippedReplica(t *testing.T) {
	h, ctx := newTestHub(t), t.Context()
	a, _ := registerHost(t, h, "a", "1")
	_, dropB := registerHost(t, h, "b", "1")
	var wg sync.WaitGroup
	poll := func() { h.pollQuota(ctx, true, 0, 0) }
	wg.Go(poll)
	a.quota(next(t, a.commands), reading(time.Now().Add(time.Hour).UnixMilli()), 0)
	wg.Wait()
	before := h.usage

	wg.Go(poll)
	cmd := next(t, a.commands)
	dropB()
	c, dropC := registerHost(t, h, "c", "1")
	if len(h.pollWake) != 0 {
		t.Fatal("fresh account woke on registration")
	}
	a.quota(cmd, nil, 0)
	wg.Wait()
	if h.usage != before || len(h.pollWake) != 1 {
		t.Fatal("untried replica must retain and wake", h.usage, h.dirtyQuota)
	}
	wg.Go(func() { h.pollQuota(ctx, false, 0, 0) })
	a.quota(next(t, a.commands), nil, 0)
	c.quota(next(t, c.commands), reading(0), 0)
	wg.Wait()
	if h.usage.Accounts[0].Reading.GetWeek() == nil || h.usage == before {
		t.Fatal("missed replacement", h.usage)
	}

	// With no untried replica, A's definitive answer is unanimous.
	wg.Go(poll)
	cmd = next(t, a.commands)
	dropC()
	a.quota(cmd, nil, 0)
	wg.Wait()
	if h.usage.Accounts[0].Reading != nil || len(h.pollWake) != 0 {
		t.Fatal("skipped replica defeated unanimity", h.usage)
	}
}

func TestQuotaOfflineBeforeDispatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, ctx := newTestHub(t), t.Context()
		go h.RunQuota(ctx)
		a, drop := registerHost(t, h, "a", "1")
		a.quota(next(t, a.commands), reading(0), 0)
		synctest.Wait()
		before := h.usage
		time.Sleep(10 * time.Second)

		// Keep the stream selectable but canceled at dispatch, without changing the live stream.
		start := time.Now()
		id := accountID{pb.Provider_PROVIDER_CODEX, "test"}
		h.mu.Lock()
		live := h.hosts["a"]
		canceled := *live
		canceled.ctx, canceled.cancel = context.WithCancel(ctx)
		canceled.cancel()
		h.hosts["a"] = &canceled
		h.wakeQuota(id)
		h.mu.Unlock()
		synctest.Wait()
		h.mu.Lock()
		h.hosts["a"] = live
		h.mu.Unlock()
		if len(a.commands) != 0 || before.Accounts[0].Reading == nil || h.usage != before {
			t.Fatal("canceled stream must preserve usage without dispatch", h.usage)
		}

		poll := &quotaPoll{candidates: []*host{live}}
		drop()
		h.probeQuota(ctx, id, poll)
		h.mu.Lock()
		h.publishUsage(map[accountID]*quotaPoll{id: poll}, 0)
		h.mu.Unlock()
		if h.usage != before || !poll.transient || len(poll.candidates) != 0 {
			t.Fatal("zero probes must preserve offline usage", h.usage, poll)
		}

		commands, _ := registerWorker(t, h, &pb.OpenCommandStreamRequest{HostId: "b", WorkerBootId: "1",
			Profiles: []*pb.ProfileInfo{{Key: "fresh", Provider: pb.Provider_PROVIDER_CODEX}}})
		synctest.Wait()
		if len(commands) != 1 || time.Since(start) != 0 {
			t.Fatal("zero dispatch incurred cooldown", len(commands), time.Since(start))
		}
		b := testPeer{h, t, commands, "b", "1"}
		b.quota(next(t, commands), reading(0), 0)
	})
}

func TestQuotaSweepDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newTestHub(t)
		var slow []testPeer
		for _, name := range []string{"a", "b", "c", "d", "e"} {
			p, _ := registerHost(t, h, name, "1")
			slow = append(slow, p)
		}
		commands, _ := registerWorker(t, h, &pb.OpenCommandStreamRequest{HostId: "fast", WorkerBootId: "1",
			Profiles: []*pb.ProfileInfo{{Key: "fast", Provider: pb.Provider_PROVIDER_CODEX}}})
		fast := testPeer{h, t, commands, "fast", "1"}
		start := time.Now()
		var wg sync.WaitGroup
		wg.Go(func() { h.pollQuota(t.Context(), true, 0, 0) })
		fresh := reading(0)
		fast.quota(next(t, commands), fresh, 0)
		wg.Wait()
		// Four slow receipts start at 0, 18, 36, 54s. The fifth never starts.
		if time.Since(start) != time.Minute || len(slow[3].commands) != 1 || len(slow[4].commands) != 0 {
			t.Fatal("sweep deadline", time.Since(start), len(slow[3].commands), len(slow[4].commands))
		}
		accounts := h.usage.Accounts
		if len(accounts) != 2 || accounts[0].ProfileKey != "fast" || !proto.Equal(accounts[0].Reading, fresh) || accounts[1].Reading != nil {
			t.Fatal(h.usage)
		}
	})
}

func TestQuotaResetFloor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newTestHub(t)
		a, _ := registerHost(t, h, "a", "1")
		bcmd, _ := registerWorker(t, h, &pb.OpenCommandStreamRequest{HostId: "b", WorkerBootId: "1", Profiles: []*pb.ProfileInfo{{Key: "other", Provider: pb.Provider_PROVIDER_CLAUDE}}})
		b := testPeer{h, t, bcmd, "b", "1"}
		go h.RunQuota(t.Context())
		start := time.Now()
		ra, rb := start.UnixMilli()+100000, start.UnixMilli()+101900
		a.quota(next(t, a.commands), reading(ra), 0)
		b.quota(next(t, b.commands), &pb.UsageReading{ReadAtUnixMs: start.UnixMilli(), Fable: &pb.QuotaWindow{ResetsAtUnixMs: rb}}, 0)
		time.Sleep(102 * time.Second)
		synctest.Wait()
		if len(a.commands) != 1 || len(b.commands) != 0 {
			t.Fatal("nearby reset fired early")
		}
		a.quota(next(t, a.commands), reading(ra), 0)
		time.Sleep(10 * time.Second)
		// The drifting reset is above the 110s floor but expired when read at 112s.
		b.quota(next(t, b.commands), &pb.UsageReading{ReadAtUnixMs: time.Now().UnixMilli(), Fable: &pb.QuotaWindow{ResetsAtUnixMs: start.UnixMilli() + 111_900}}, 0)
		time.Sleep(150 * time.Second)
		synctest.Wait()
		if len(a.commands)+len(b.commands) != 0 {
			t.Fatal("lagging or drifting expired reset spun")
		}
	})
}

func TestQuotaCrossedReset(t *testing.T) {
	for _, coincides := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			h := newTestHub(t)
			p, _ := registerHost(t, h, "a", "1")
			go h.RunQuota(t.Context())
			reset := time.Now().Add(5*time.Minute + time.Second)
			if coincides {
				reset = reset.Add(-3 * time.Second)
			}
			p.quota(next(t, p.commands), reading(reset.UnixMilli()), 0)
			time.Sleep(5 * time.Minute)
			cmd := next(t, p.commands)
			time.Sleep(2 * time.Second)
			p.quota(cmd, reading(reset.UnixMilli()), 0)
			time.Sleep(10 * time.Second)
			synctest.Wait()
			if !coincides {
				p.quota(next(t, p.commands), reading(reset.UnixMilli()), 0)
			}
			time.Sleep(time.Minute)
			synctest.Wait()
			if len(p.commands) != 0 {
				t.Fatal("duplicate reset wake", coincides)
			}
		})
	}
}

func TestQuotaOfflineReset(t *testing.T) {
	for _, reconnectBefore := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			h := newTestHub(t)
			p, drop := registerHost(t, h, "a", "1")
			go h.RunQuota(t.Context())
			reset := time.Now().Add(20 * time.Second)
			p.quota(next(t, p.commands), reading(reset.UnixMilli()), 0)
			synctest.Wait()
			drop()
			if reconnectBefore {
				time.Sleep(15 * time.Second)
			} else {
				time.Sleep(23 * time.Second)
			}
			p, _ = registerHost(t, h, "a", "2")
			if reconnectBefore {
				synctest.Wait()
				if len(p.commands) != 0 {
					t.Fatal("premature wake")
				}
				time.Sleep(7 * time.Second)
			}
			synctest.Wait()
			if len(p.commands) != 1 {
				t.Fatal("lost reset or unnecessary offline cooldown", reconnectBefore)
			}
			p.quota(next(t, p.commands), reading(0), 0)
		})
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
	wg.Go(func() { h.pollQuota(ctx, true, 0, 0) })
	next(t, commands)
	drop() // race the remaining enqueues, and interrupt any outstanding waits
	b.quota(next(t, b.commands), reading(0), 0)
	wg.Wait()
	q, _ := call(h.GetQuota, ctx, &pb.GetQuotaRequest{})
	if len(q.Accounts) != 17 || q.Accounts[16].Reading == nil {
		t.Fatal(q)
	}
	h.waiters.Range(func(key, _ any) bool {
		t.Errorf("leaked receipt %v", key)
		return true
	})
	registerWorker(t, h, &pb.OpenCommandStreamRequest{HostId: "a", WorkerBootId: "2"})
	wg.Go(func() { h.pollQuota(ctx, true, 0, 0) })
	late := next(t, b.commands)
	b.publish(1, nil)
	b.quota(late, reading(0), 0)
	wg.Wait()
	if q, _ := call(h.GetQuota, ctx, &pb.GetQuotaRequest{}); len(q.Accounts) != 0 {
		t.Fatal("late quota resurrected removed profile", q)
	}
}

func TestClosePreservesObservedExit(t *testing.T) {
	h := newTestHub(t)
	p, drop := registerHost(t, h, "a", "1")
	parent := p.start("", "parent")
	child := p.start(parent, "child")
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
	if s := p.session(child); s.Phase != pb.SessionPhase_SESSION_PHASE_ENDED || s.EndReason != "signal SIGTERM" || s.AttentionSeq != 0 {
		t.Fatal(s)
	}
	if s := p.session(parent); s.Phase != pb.SessionPhase_SESSION_PHASE_FAILED || s.EndReason != "worker disconnected" || s.AttentionSeq == 0 || s.AckSeq != 0 {
		t.Fatal(s)
	}
}

func TestConcurrentAnswer(t *testing.T) {
	h := newTestHub(t)
	p, _ := registerHost(t, h, "a", "1")
	root := p.start("", "root")
	i := &pb.Interaction{SessionId: root, ProviderRequestId: "q", IsBlocking: true, Kind: &pb.Interaction_Permission{Permission: &pb.PermissionPrompt{Options: []*pb.PermissionOption{{OptionId: "remember", OptionKind: pb.PermissionOptionKind_PERMISSION_OPTION_KIND_ALLOW_ALWAYS}}}}}
	p.event(&pb.SessionEvent{SessionId: root, WorkerSeq: 1, Payload: &pb.SessionEvent_InteractionOpened{InteractionOpened: i}})
	delayed := &pb.SessionEvent{SessionId: root, WorkerSeq: 2, Payload: &pb.SessionEvent_Message{
		Message: &pb.MessageEvent{Role: pb.MessageRole_MESSAGE_ROLE_ASSISTANT, Partial: true, Text: "late"}}}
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
	rows, e2 := call(h.GetEvents, t.Context(), &pb.GetEventsRequest{SessionId: root})
	if e2 != nil || !slices.ContainsFunc(rows.Events, func(e *pb.SessionEvent) bool {
		return e.GetInteractionResolved().GetDisposition() == pb.InteractionDisposition_INTERACTION_DISPOSITION_ACCEPTED
	}) {
		t.Fatal(rows, e2)
	}
	_, err := call(h.AnswerInteraction, t.Context(), q)
	codeIs(t, err, pb.RefusalCode_REFUSAL_CODE_INTERACTION_NOT_PENDING)

	// The answer already removed q. Its late expiry must still fence the older partial.
	sub := make(chan *update, 2)
	_, err = h.snapshot(t.Context(), &pb.SubscribeEventsRequest{SessionId: root}, sub)
	check(t, err)
	p.event(&pb.SessionEvent{SessionId: root, WorkerSeq: 3, Payload: &pb.SessionEvent_InteractionResolved{
		InteractionResolved: &pb.InteractionResolvedEvent{ProviderRequestId: "q", Disposition: pb.InteractionDisposition_INTERACTION_DISPOSITION_EXPIRED}}})
	p.event(delayed)
	if len(sub) != 0 {
		t.Fatal("published redundant expiry or delayed partial")
	}
}

func TestLostAnswerReceiptReconcilesOnRetry(t *testing.T) {
	h, ctx := newTestHub(t), t.Context()
	p, _ := registerHost(t, h, "a", "1")
	id := p.start("", "parent")
	i := &pb.Interaction{SessionId: id, ProviderRequestId: "q", IsBlocking: true, Kind: &pb.Interaction_PlanExit{PlanExit: &pb.PlanExitPrompt{}}}
	p.event(&pb.SessionEvent{SessionId: id, WorkerSeq: 1, Payload: &pb.SessionEvent_InteractionOpened{InteractionOpened: i}})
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
}

func TestPartialSequenceFence(t *testing.T) {
	h, ctx := newTestHub(t), t.Context()
	p, _ := registerHost(t, h, "a", "1")
	id := p.start("", "run")
	sub := make(chan *update, 16)
	_, err := h.snapshot(ctx, &pb.SubscribeEventsRequest{SessionId: id}, sub)
	check(t, err)
	delta := func(seq int64) *pb.SessionEvent {
		return &pb.SessionEvent{SessionId: id, Seq: 99, WorkerSeq: seq, Payload: &pb.SessionEvent_Message{
			Message: &pb.MessageEvent{Role: pb.MessageRole_MESSAGE_ROLE_ASSISTANT, Partial: true, Text: fmt.Sprint(seq)}}}
	}
	p.event(delta(3))
	p.event(delta(2))
	p.event(delta(3))
	if len(sub) != 1 {
		t.Fatal("out-of-order or duplicate partial published")
	}
	if e := (<-sub).GetEvent(); e.Seq != 0 || e.WorkerSeq != 0 || e.GetMessage().Text != "3" {
		t.Fatal(e)
	}
	p.event(&pb.SessionEvent{SessionId: id, WorkerSeq: 5, Payload: &pb.SessionEvent_Message{
		Message: &pb.MessageEvent{Role: pb.MessageRole_MESSAGE_ROLE_ASSISTANT, Text: "working"}}})
	p.event(delta(4))
	if len(sub) != 1 || (<-sub).GetEvent().GetWorkerSeq() != 5 || p.session(id).AttentionSeq > p.session(id).AckSeq {
		t.Fatal("commentary dirtied the root or a delayed partial survived")
	}

	p.event(delta(8))
	p.event(&pb.SessionEvent{SessionId: id, WorkerSeq: 6, TurnId: "t", Payload: &pb.SessionEvent_TurnLifecycle{
		TurnLifecycle: &pb.TurnLifecycleEvent{Started: true}}})
	p.event(delta(7))
	if len(sub) != 3 || (<-sub).GetEvent().GetMessage().GetText() != "8" || (<-sub).GetEvent().GetWorkerSeq() != 6 || (<-sub).GetSessionUpsert() == nil {
		t.Fatal("earlier durable event or upsert reset the partial fence")
	}
	p, _ = registerHost(t, h, "a", "1", id)
	p.event(delta(8))
	p.event(delta(9))
	if len(sub) != 2 || (<-sub).GetHostUpdated() == nil || (<-sub).GetEvent().GetMessage().GetText() != "9" {
		t.Fatal("reconnect lost the live partial fence")
	}
	_, err = call(h.CloseSession, ctx, &pb.CloseSessionRequest{SessionId: id})
	check(t, err)
	// Inspect the event publication before the closing upsert deletes the owner again.
	check(t, h.write(ctx, func(c *change) error {
		err := c.apply(p.id, &pb.SessionEvent{SessionId: id, WorkerSeq: 10,
			Payload: &pb.SessionEvent_WorktreeBound{WorktreeBound: &pb.WorktreeBoundEvent{WorktreePath: "/work"}}})
		c.onCommit(func() {
			if _, owns := h.owners[id]; owns {
				t.Error("closing session regained ownership")
			}
		})
		return err
	}))
}

func TestReconnectPreservesActiveTurnWithoutUpsert(t *testing.T) {
	h, ctx := newTestHub(t), t.Context()
	p, _ := registerHost(t, h, "a", "1")
	active := p.start("", "active")
	turn := &pb.SessionEvent{SessionId: active, WorkerSeq: 1, TurnId: "live", Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{Started: true}}}
	p.event(turn)
	cmd, done := p.beginStart(ctx, &pb.StartSessionRequest{})
	id := cmd.GetStartRun().GetSessionId()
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
	if s := p.session(id); s.Phase != pb.SessionPhase_SESSION_PHASE_FAILED || s.EndReason != "worker disconnected" {
		t.Fatal(s)
	}
	if s := p.session(active); s.Phase != pb.SessionPhase_SESSION_PHASE_WORKING || s.ActiveTurnId != turn.TurnId || s.ActiveTurnStartedAtUnixMs != turn.TsUnixMs {
		t.Fatal(s)
	}
	delta := &pb.SessionEvent{SessionId: active, Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Partial: true}}}
	p.event(&pb.SessionEvent{SessionId: active, WorkerSeq: 1, Payload: delta.Payload}) // already durable before reconnect
	p.event(delta)                                                                     // unnumbered partial still passes
	if len(sub) != 2 || (<-sub).GetHostUpdated() == nil || (<-sub).GetEvent() != delta {
		t.Fatal("expected only host update and partial for the surviving session")
	}
}

func TestReconnectRollbackKeepsPreviousStream(t *testing.T) {
	path, ctx := filepath.Join(t.TempDir(), "hub.sqlite"), t.Context()
	h := testHubAt(t, path)
	p, _ := registerHost(t, h, "a", "1")
	id := p.start("", "parent")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err = db.Exec("CREATE TRIGGER block_exit BEFORE INSERT ON events BEGIN SELECT raise(ABORT,'rollback'); END"); err != nil {
		t.Fatal(err)
	}
	err = h.openCommandStream(ctx, &pb.OpenCommandStreamRequest{HostId: "a", WorkerBootId: "2", LiveRuns: []*pb.LiveRun{{SessionId: "orphan"}}}, func(*pb.OpenCommandStreamResponse) error { t.Fatal("rolled-back stream opened"); return nil })
	if err == nil {
		t.Fatal("registration committed")
	}
	if s := p.session(id); s.Phase != pb.SessionPhase_SESSION_PHASE_IDLE {
		t.Fatal(s)
	}
	p.start("", "same stream")
}

func TestReportEventsBatchingSavepointAndDirty(t *testing.T) {
	path, ctx := filepath.Join(t.TempDir(), "batch.db"), t.Context()
	h := testHubAt(t, path)
	p, _ := registerHost(t, h, "a", "1")
	id := p.start("", "run")
	other := p.start(id, "owner")
	bind := &pb.SessionEvent_NativeIdBound{NativeIdBound: &pb.NativeIdBoundEvent{NativeId: "taken"}}
	p.event(&pb.SessionEvent{SessionId: other, WorkerSeq: 1, Payload: bind})
	sub := make(chan *update, 32)
	if _, err := h.snapshot(ctx, &pb.SubscribeEventsRequest{SessionId: id}, sub); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	check(t, err)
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
		check(t, err)
		return res.FencedSessionIds
	}
	if got := report(events...); !slices.Equal(got, []string{id}) {
		t.Fatal(got)
	}
	// SQLite marks the last frame of each committed transaction with a nonzero database size.
	wal, err := os.ReadFile(path + "-wal")
	check(t, err)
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
	if p.session(id).AttentionSeq != 0 || p.latestSeq() != 5 {
		t.Fatal("unexpected attention or committed rejected event")
	}
	// The exit is already queued when the last write fails.
	if _, err := db.Exec(`CREATE TRIGGER reject_exit BEFORE UPDATE OF lifecycle ON sessions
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

func TestRecoverLaunchAfterCancellation(t *testing.T) {
	h, ctx := newTestHub(t), t.Context()
	p, drop := registerHost(t, h, "a", "1")
	j := Jarvis{Hub: h}
	request, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := call(j.StartSession, request, &pb.StartSessionRequest{
			HostId: "a", ProfileKey: "test", Cwd: "/", InitialPrompt: "run", ClientLaunchKey: "key",
		})
		done <- err
	}()
	cmd := next(t, p.commands)
	id := cmd.GetStartRun().SessionId
	cancel()
	replay := func(phase pb.SessionPhase) {
		t.Helper()
		// The key alone must win over a missing host and an invalid cwd.
		r, err := call(j.StartSession, ctx, &pb.StartSessionRequest{ClientLaunchKey: "key"})
		if err != nil || r.Session.SessionId != id || r.Session.ClientLaunchKey != "key" || r.Session.ParentId != "" || r.Session.Phase != phase {
			t.Fatal(r, err)
		}
	}
	replay(pb.SessionPhase_SESSION_PHASE_STARTING)
	p.ack(cmd, done)
	replay(pb.SessionPhase_SESSION_PHASE_IDLE)
	rows, err := call(j.GetEvents, ctx, &pb.GetEventsRequest{SessionId: id})
	if err != nil || len(rows.Events) != 1 || rows.Events[0].GetMessage().GetText() != "run" {
		t.Fatal(rows, err)
	}
	exit := exitEvent(id, false, "failed")
	exit.WorkerSeq = 1
	p.event(exit)
	drop()
	replay(pb.SessionPhase_SESSION_PHASE_FAILED)
}

func TestSettledReceiptWins(t *testing.T) {
	h := new(Hub)
	done, cancel := context.WithCancel(t.Context())
	cancel()
	for _, test := range []struct{ worker, caller context.Context }{{done, t.Context()}, {t.Context(), done}} {
		w := &receipt{node: &host{ctx: test.worker}, result: make(chan *pb.ReportCommandResultRequest, 1)}
		want := &pb.ReportCommandResultRequest{Result: &pb.ReportCommandResultRequest_TurnId{TurnId: "accepted"}}
		for range 32 { // select can choose either ready channel
			w.result <- want
			if got, err := h.wait(test.caller, w, time.Second); err != nil || got != want {
				t.Fatalf("lost settled receipt: %v, %v", got, err)
			}
		}
	}
}

func TestClosingBeforeReceipt(t *testing.T) {
	h, ctx := newTestHub(t), t.Context()
	p, _ := registerHost(t, h, "a", "1")
	id := p.start("", "empty")
	cmd, done := p.send(&pb.SendMessageRequest{SessionId: id, Text: "accepted", Model: "late"})
	if _, err := call(h.CloseSession, ctx, &pb.CloseSessionRequest{SessionId: id}); err != nil {
		t.Fatal(err)
	}
	p.ack(cmd, done)
	s := p.session(id)
	rows, _, err := h.st.Read(ctx).ListEvents(id, 0, 0, 2)
	if err != nil || s.Phase != pb.SessionPhase_SESSION_PHASE_CLOSING || s.Model != "" || len(rows) != 1 || rows[0].GetMessage().GetText() != "accepted" {
		t.Fatal(s, rows, err)
	}
}

func TestAttentionAndSettlement(t *testing.T) {
	h, ctx := newTestHub(t), t.Context()
	p, _ := registerHost(t, h, "a", "1")
	root := p.start("", "root")

	// Turn completion sets attention_seq on human root.
	p.event(&pb.SessionEvent{SessionId: root, WorkerSeq: 1, TurnId: "t1", Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{Started: true}}})
	end1 := &pb.SessionEvent{SessionId: root, WorkerSeq: 2, TurnId: "t1", Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{Started: false}}}
	p.event(end1)
	if s := p.session(root); s.AttentionSeq != end1.Seq || s.AckSeq != 0 {
		t.Fatal("missing turn attention", s)
	}

	// Fast error racing SendMessage receipt is NOT swallowed by preSendAttention ack.
	cmd, done := p.send(&pb.SendMessageRequest{SessionId: root, Text: "next"})
	errEv := &pb.SessionEvent{SessionId: root, WorkerSeq: 3, Payload: &pb.SessionEvent_Error{Error: &pb.ErrorEvent{Message: "fast fail"}}}
	p.event(errEv)
	p.ack(cmd, done)
	if s := p.session(root); s.AckSeq != end1.Seq || s.AttentionSeq != errEv.Seq {
		t.Fatal("send receipt swallowed post-dispatch error", s)
	}

	// Late send receipt after close must NOT advance ack_seq.
	cmd2, done2 := p.send(&pb.SendMessageRequest{SessionId: root, Text: "late"})
	if _, err := call(h.CloseSession, ctx, &pb.CloseSessionRequest{SessionId: root}); err != nil {
		t.Fatal(err)
	}
	next(t, p.commands) // drain stop_session for root
	p.ack(cmd2, done2)
	if s := p.session(root); s.AckSeq != end1.Seq {
		t.Fatal("receipt after close advanced ack_seq", s)
	}

	// Subtree settle: HAS_CHILDREN rollback preserves ack_seq; include_children dirties unacked failed child
	// while leaving already-settled (attention_seq == 0) child untouched.
	parent := p.start("", "parent")
	liveChild := p.start(parent, "live-child")
	failedChild := p.start(parent, "failed-child")
	cleanChild := p.start(parent, "clean-child")
	p.event(&pb.SessionEvent{SessionId: parent, WorkerSeq: 1, TurnId: "p1", Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{Started: true}}})
	pEnd := &pb.SessionEvent{SessionId: parent, WorkerSeq: 2, TurnId: "p1", Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{Started: false}}}
	p.event(pEnd)
	fExit := exitEvent(failedChild, false, "boom")
	fExit.WorkerSeq = 1
	p.event(fExit)
	cExit := exitEvent(cleanChild, true, "done")
	cExit.WorkerSeq = 1
	p.event(cExit)

	if _, err := call(h.CloseSession, ctx, &pb.CloseSessionRequest{SessionId: parent, IncludeChildren: false, AckThroughSeq: fExit.Seq}); err == nil {
		t.Fatal("expected HAS_CHILDREN refusal")
	}
	if s := p.session(parent); s.AckSeq != 0 {
		t.Fatal("HAS_CHILDREN refusal mutated ack_seq", s)
	}

	sub := make(chan *update, 16)
	h.mu.Lock()
	h.subs[sub] = &pb.SubscribeEventsRequest{}
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.subs, sub)
		h.mu.Unlock()
	}()
	out, err := call(h.CloseSession, ctx, &pb.CloseSessionRequest{SessionId: parent, IncludeChildren: true, AckThroughSeq: fExit.Seq})
	check(t, err)
	if len(out.ClosingSessionIds) != 2 {
		t.Fatalf("expected only live parent + live child in ClosingSessionIds, got %v", out.ClosingSessionIds)
	}
	next(t, p.commands)
	next(t, p.commands)
	dirtied := map[string]bool{}
	for len(sub) > 0 {
		if s := (<-sub).GetSessionUpsert(); s != nil {
			dirtied[s.SessionId] = true
		}
	}
	if !dirtied[parent] || !dirtied[liveChild] || !dirtied[failedChild] || dirtied[cleanChild] {
		t.Fatalf("unexpected dirty set on subtree settle: %v", dirtied)
	}
	if s := p.session(parent); s.AckSeq != pEnd.Seq {
		t.Fatal("parent ack mismatch", s)
	}
	if s := p.session(failedChild); s.AckSeq != fExit.Seq {
		t.Fatal("failed child ack mismatch", s)
	}
	if s := p.session(cleanChild); s.AckSeq != 0 || s.AttentionSeq != 0 {
		t.Fatal("clean child mutated", s)
	}

	// Wake-path receipt ack: failed wake leaves ack_seq untouched; succeeded wake advances ack_seq to preSendAttention.
	wake := p.start("", "wake")
	p.event(&pb.SessionEvent{SessionId: wake, WorkerSeq: 1, Payload: &pb.SessionEvent_NativeIdBound{NativeIdBound: &pb.NativeIdBoundEvent{NativeId: "n-wake"}}})
	wExit := exitEvent(wake, false, "crash")
	wExit.WorkerSeq = 2
	p.event(wExit)
	if s := p.session(wake); s.AttentionSeq != wExit.Seq || s.AckSeq != 0 {
		t.Fatal("failed wake seed mismatch", s)
	}
	wCmd, wDone := p.send(&pb.SendMessageRequest{SessionId: wake, Text: "retry 1"})
	p.result(&pb.ReportCommandResultRequest{CommandId: wCmd.CommandId, ErrorCode: pb.RefusalCode_REFUSAL_CODE_INTERNAL, ErrorMessage: "spawn failed"})
	if err := <-wDone; err == nil {
		t.Fatal("expected failed wake")
	}
	next(t, p.commands) // drain stop_session enqueued by failed wake cleanup
	failedWakeSeq := p.session(wake).AttentionSeq
	if s := p.session(wake); s.Phase != pb.SessionPhase_SESSION_PHASE_FAILED || s.AckSeq != 0 || failedWakeSeq <= wExit.Seq {
		t.Fatal("failed wake mutated ack_seq or missed exit attention", s)
	}
	wCmd2, wDone2 := p.send(&pb.SendMessageRequest{SessionId: wake, Text: "retry 2"})
	p.ack(wCmd2, wDone2)
	if s := p.session(wake); s.Phase != pb.SessionPhase_SESSION_PHASE_IDLE || s.AckSeq != failedWakeSeq {
		t.Fatal("succeeded wake did not ack preSendAttention", s)
	}

	// Jarvis CloseSession cannot advance acks (attention_seq is always 0).
	j := Jarvis{Hub: h}
	go func() {
		cmd := next(t, p.commands)
		_, _ = call(h.ReportCommandResult, ctx, &pb.ReportCommandResultRequest{HostId: "a", WorkerBootId: "1", CommandId: cmd.CommandId})
	}()
	started, err := j.StartSession(ctx, connect.NewRequest(&pb.StartSessionRequest{HostId: "a", ProfileKey: "test", Cwd: "/", ClientLaunchKey: "k1"}))
	check(t, err)
	jid := started.Msg.Session.SessionId
	p.event(&pb.SessionEvent{SessionId: jid, WorkerSeq: 1, Payload: &pb.SessionEvent_Error{Error: &pb.ErrorEvent{Message: "err"}}})
	_, err = j.CloseSession(ctx, connect.NewRequest(&pb.CloseSessionRequest{SessionId: jid, AckThroughSeq: 999}))
	check(t, err)
	if s := p.session(jid); s.AttentionSeq != 0 || s.AckSeq != 0 {
		t.Fatal("jarvis attention/ack non-zero", s)
	}
}
