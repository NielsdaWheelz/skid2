package hub

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	"github.com/NielsdaWheelz/skid2/internal/store"
	"github.com/NielsdaWheelz/skid2/internal/wire"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
)

type session = pb.Session
type event = pb.SessionEvent
type rig struct {
	Client
	t     *testing.T
	path  string
	n     *host
	queue []*pb.WorkerCommand
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func eq[T comparable](t *testing.T, got, want T) {
	t.Helper()
	if got != want {
		t.Fatalf("got %v want %v", got, want)
	}
}
func code(t *testing.T, err error, want connect.Code) {
	t.Helper()
	if connect.CodeOf(err) != want {
		t.Fatalf("got %v want %v", err, want)
	}
}
func setup(t *testing.T) *rig {
	path := filepath.Join(t.TempDir(), "hub")
	db, err := store.Open(path)
	must(t, err)
	t.Cleanup(func() { must(t, db.Close()) })
	x := &rig{Client: Client{Hub: New(db)}, t: t, path: path}
	x.open(1)
	return x
}
func profile() *pb.ProfileInfo {
	return &pb.ProfileInfo{Key: "p", Label: "P", Provider: pb.Provider_PROVIDER_CODEX}
}
func (x *rig) open(boot int64, runs ...*pb.LiveRun) {
	x.t.Helper()
	n, err := x.register(x.t.Context(), &pb.OpenRequest{HostId: "h", BootGen: boot, Profiles: []*pb.ProfileInfo{profile()}, LiveRuns: runs})
	must(x.t, err)
	x.n = n
	x.queue = nil
}
func (x *rig) command() *pb.WorkerCommand {
	x.t.Helper()
	for {
		if len(x.queue) == 0 {
			select {
			case x.queue = <-x.n.commands:
			case <-time.After(3 * time.Second):
				x.t.Fatal("missing command")
			}
		}
		cmd := x.queue[0]
		x.queue = x.queue[1:]
		if cmd.GetProbeProfile() == "" {
			return cmd
		}
	}
}
func (x *rig) quiet() {
	x.t.Helper()
	select {
	case b := <-x.n.commands:
		x.queue = append(x.queue, b...)
	default:
	}
	for _, cmd := range x.queue {
		if cmd.GetProbeProfile() == "" {
			x.t.Fatal("unexpected command", cmd)
		}
	}
	x.queue = nil
}
func birth(parent string) *pb.SubmitRequest {
	return &pb.SubmitRequest{SubmissionId: uuid.NewString(), Prompt: "prompt", Model: "base", Effort: proto.String("high"),
		Target: &pb.SubmitRequest_New{New: &pb.NewSession{HostId: "h", ProfileKey: "p", Cwd: "/work", ParentId: parent}}}
}
func follow(s *session) *pb.SubmitRequest {
	return &pb.SubmitRequest{SubmissionId: uuid.NewString(), Prompt: "next", Target: &pb.SubmitRequest_Session{Session: s.SessionId}}
}
func (x *rig) submit(q *pb.SubmitRequest) *pb.SubmitResponse {
	x.t.Helper()
	res, err := x.Submit(x.t.Context(), connect.NewRequest(q))
	must(x.t, err)
	return res.Msg
}
func (x *rig) start(parent string) *session {
	x.t.Helper()
	s := x.submit(birth(parent)).Session
	cmd := x.command().GetStartRun()
	eq(x.t, cmd.SessionId, s.SessionId)
	eq(x.t, cmd.Initial.SubmissionId, s.UnconfirmedSubmissionId)
	return s
}
func (x *rig) get(s *session) *session {
	x.t.Helper()
	res, err := x.Lookup(x.t.Context(), connect.NewRequest(&pb.LookupRequest{Key: &pb.LookupRequest_SessionId{SessionId: s.SessionId}}))
	must(x.t, err)
	return res.Msg.Session
}
func (x *rig) wait(id string) *pb.Outcome {
	x.t.Helper()
	res, err := x.Wait(x.t.Context(), connect.NewRequest(&pb.WaitRequest{SubmissionIds: []string{id}}))
	must(x.t, err)
	return res.Msg.Outcomes[0]
}
func (x *rig) history(s *session) []*event {
	x.t.Helper()
	res, err := x.History(x.t.Context(), connect.NewRequest(&pb.HistoryRequest{SessionId: s.SessionId}))
	must(x.t, err)
	return res.Msg.Events
}
func (x *rig) report(s *session, events ...*event) bool {
	x.t.Helper()
	for _, e := range events {
		e.SessionId = s.SessionId
		e.Run = s.Run
	}
	res, err := x.Report(x.t.Context(), connect.NewRequest(&pb.ReportRequest{HostId: "h", BootGen: x.n.boot, Events: events}))
	must(x.t, err)
	return res.Msg.Fenced
}
func (x *rig) reply(cmd *pb.WorkerCommand, failure *pb.RefusalDetail) {
	x.t.Helper()
	_, err := x.Reply(x.t.Context(), connect.NewRequest(&pb.ReplyRequest{HostId: "h", BootGen: x.n.boot, CommandId: cmd.CommandId, Error: failure}))
	must(x.t, err)
}
func (x *rig) close(s *session, tree bool, ack int64) error {
	_, err := x.Close(x.t.Context(), connect.NewRequest(&pb.CloseRequest{SessionId: s.SessionId, IncludeChildren: tree, AckThrough: ack}))
	return err
}
func bind(native string) *event {
	return &event{WorkerSeq: 1, Payload: &pb.SessionEvent_NativeIdBound{NativeIdBound: &pb.NativeIdBoundEvent{NativeId: native}}}
}
func life(n int64, turn string, start bool) *event {
	return &event{WorkerSeq: n, TurnId: turn, Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{Started: start}}}
}
func take(n int64, turn, id string) *event {
	return &event{WorkerSeq: n, TurnId: turn, Payload: &pb.SessionEvent_InputTaken{InputTaken: &pb.InputTakenEvent{SubmissionId: id}}}
}
func refuse(id, reason string) *event {
	return &event{Payload: &pb.SessionEvent_InputRefused{InputRefused: &pb.InputRefusedEvent{SubmissionId: id, Reason: reason}}}
}
func exit(n int64, ok bool, reason string) *event {
	return &event{WorkerSeq: n, Payload: &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{Ok: ok, Reason: reason}}}
}
func text(n int64, turn, body string) *event {
	return &event{WorkerSeq: n, TurnId: turn, Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Role: pb.MessageRole_MESSAGE_ROLE_ASSISTANT, Text: body}}}
}
func failure(n int64, turn string) *event {
	return &event{WorkerSeq: n, TurnId: turn, Payload: &pb.SessionEvent_Error{Error: &pb.ErrorEvent{Message: "broken"}}}
}
func ask(n int64, turn, key string, block bool) *event {
	p := &pb.PermissionPrompt{Options: []*pb.PermissionOption{{OptionId: "p0", OptionKind: pb.PermissionOptionKind_PERMISSION_OPTION_KIND_ALLOW_ALWAYS}}}
	return &event{WorkerSeq: n, TurnId: turn, Payload: &pb.SessionEvent_InteractionOpened{InteractionOpened: &pb.Interaction{ProviderRequestId: key, IsBlocking: block, Kind: &pb.Interaction_Permission{Permission: p}}}}
}

func TestAdmissionAndEvidence(t *testing.T) {
	x := setup(t)
	q := birth("")
	q.Attachments = []*pb.AttachmentUpload{{Filename: "note", Data: []byte("abc")}}
	s := x.submit(q).Session
	eq(t, x.command().GetStartRun().Initial.Attachments[0].Filename, "note")
	eq(t, s.Lifecycle, store.Active)
	eq(t, s.Run, int64(0))
	eq(t, x.submit(q).SubmissionId, q.SubmissionId)
	x.quiet()
	for _, bad := range []*pb.SubmitRequest{follow(s), {SubmissionId: q.SubmissionId, Prompt: "x", Target: follow(s).Target}} {
		_, err := x.Submit(t.Context(), connect.NewRequest(bad))
		code(t, err, connect.CodeInvalidArgument)
	}
	eq(t, len(x.history(s)), 0)
	x.report(s, bind("native"), ask(2, "", "a", false), ask(3, "T", "b", true))
	got := x.get(s)
	eq(t, got.Waiting, true)
	eq(t, got.FirstPendingSeq, int64(2))
	eq(t, got.AttentionSeq, int64(2))
	eq(t, x.wait(q.SubmissionId).TurnOutcome, pb.TurnOutcome_TURN_OUTCOME_NEEDS_INPUT)
	tk := take(5, "T", q.SubmissionId)
	x.report(s, life(4, "T", true), tk)
	x.report(s, tk)
	events := x.history(s)
	eq(t, len(events), 4)
	eq(t, events[3].WorkerSeq, int64(5))
	m := events[3].GetMessage()
	eq(t, m.InputId, q.SubmissionId)
	eq(t, m.Text, "prompt")
	eq(t, m.Attachments[0].Sha256, "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad")
	eq(t, x.wait(q.SubmissionId).TurnOutcome, pb.TurnOutcome_TURN_OUTCOME_NEEDS_INPUT)
	_, err := x.Submit(t.Context(), connect.NewRequest(follow(s)))
	code(t, err, connect.CodeInvalidArgument)
	thought := text(7, "", "thinking")
	thought.GetMessage().Role = pb.MessageRole_MESSAGE_ROLE_THOUGHT
	tool := &event{WorkerSeq: 9, Payload: &pb.SessionEvent_ToolCall{ToolCall: &pb.ToolCallEvent{ToolName: "read"}}}
	bg := &event{WorkerSeq: 12, TurnId: "T", Payload: &pb.SessionEvent_ToolCall{ToolCall: &pb.ToolCallEvent{ToolName: "agent", Status: pb.ToolCallStatus_TOOL_CALL_STATUS_COMPLETED}}}
	x.report(s, text(6, "T", "old"), thought, text(8, "T", "also old"), tool, text(10, "T", "one"), text(11, "T", "two"), bg,
		life(13, "T", false), failure(14, "T"), text(15, "T", "late"), failure(16, ""))
	o := x.wait(q.SubmissionId)
	eq(t, o.Answer, "one\ntwo")
	eq(t, o.TurnOutcome, pb.TurnOutcome_TURN_OUTCOME_DONE)
	eq(t, x.submit(q).SubmissionState, pb.SubmissionState_SUBMISSION_STATE_TAKEN)
	_, err = x.Submit(t.Context(), connect.NewRequest(follow(s)))
	code(t, err, connect.CodeInvalidArgument)
	x.report(s, &event{WorkerSeq: 17, Payload: &pb.SessionEvent_InteractionResolved{InteractionResolved: &pb.InteractionResolvedEvent{ProviderRequestId: "b"}}})
	eq(t, x.get(s).FirstPendingSeq, int64(1))
	eq(t, x.get(s).Waiting, false)
	next := follow(s)
	next.Effort = proto.String("")
	next.Model = "custom"
	a := x.submit(next).Session
	eq(t, a.AckSeq, a.AttentionSeq)
	eq(t, x.command().GetSendInput().Input.SubmissionId, next.SubmissionId)
	x.report(s, text(18, "B", "answer"), life(19, "B", false), take(20, "B", next.SubmissionId))
	eq(t, x.wait(next.SubmissionId).Answer, "answer")
	eq(t, x.get(s).Effort, "")
	eq(t, x.get(s).Model, "custom")
	next.Target = birth("").Target
	_, err = x.Submit(t.Context(), connect.NewRequest(next))
	code(t, err, connect.CodeInvalidArgument)
	x.quiet()
}

func TestBadTakeRollsBack(t *testing.T) {
	x := setup(t)
	s := x.start("")
	v := take(3, "no-turn", s.UnconfirmedSubmissionId)
	v.SessionId = s.SessionId
	b := bind("n")
	b.SessionId = s.SessionId
	_, err := x.Report(t.Context(), connect.NewRequest(&pb.ReportRequest{HostId: "h", BootGen: 1, Events: []*event{b, v}}))
	if err == nil {
		t.Fatal("take without turn accepted")
	}
	eq(t, x.get(s).NativeId, "")
	eq(t, len(x.history(s)), 0)
	x.report(s, b, life(2, "no-turn", true), v, failure(4, "no-turn"), life(5, "no-turn", false))
	eq(t, x.wait(s.UnconfirmedSubmissionId).Answer, "broken")
	eq(t, x.wait(s.UnconfirmedSubmissionId).TurnOutcome, pb.TurnOutcome_TURN_OUTCOME_FAILED)
}

func TestConcurrentSubmissionAndWaitSnapshot(t *testing.T) {
	x := setup(t)
	q := birth("")
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			res, err := x.Submit(t.Context(), connect.NewRequest(q))
			if err != nil || res.Msg.SubmissionId != q.SubmissionId {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	s := x.submit(q).Session
	eq(t, x.command().GetStartRun().SessionId, s.SessionId)
	x.quiet()
	for range 10 {
		wg.Go(func() {
			out, err := x.Wait(t.Context(), connect.NewRequest(&pb.WaitRequest{SubmissionIds: []string{q.SubmissionId}, TimeoutMs: 4000}))
			if err != nil || out.Msg.Outcomes[0].Answer != "result" || out.Msg.Outcomes[0].TurnOutcome != pb.TurnOutcome_TURN_OUTCOME_DONE {
				t.Error(out, err)
			}
		})
	}
	x.report(s, bind("n"), life(2, "t", true), take(3, "t", q.SubmissionId), text(4, "t", "result"), life(5, "t", false), exit(6, true, "ok"))
	wg.Wait()
}

func TestTreeAttentionAndWait(t *testing.T) {
	x := setup(t)
	root := x.start("")
	child := x.start(root.SessionId)
	leaf := x.start(child.SessionId)
	x.report(leaf, bind("leaf"), life(2, "L", true), take(3, "L", leaf.UnconfirmedSubmissionId), life(4, "L", false))
	eq(t, x.get(leaf).AttentionSeq, int64(0))
	q := &pb.WaitRequest{SubmissionIds: []string{child.UnconfirmedSubmissionId, leaf.UnconfirmedSubmissionId}, ParentId: root.SessionId, TimeoutMs: 3000}
	res, err := x.Wait(t.Context(), connect.NewRequest(q))
	must(t, err)
	eq(t, res.Msg.Outcomes[0].TurnOutcome, pb.TurnOutcome_TURN_OUTCOME_PENDING)
	q.WaitAll = true
	x.report(child, bind("child"), ask(2, "C", "ask", true))
	res, err = x.Wait(t.Context(), connect.NewRequest(q))
	must(t, err)
	eq(t, res.Msg.Outcomes[0].TurnOutcome, pb.TurnOutcome_TURN_OUTCOME_NEEDS_INPUT)
	q.ParentId = leaf.SessionId
	_, err = x.Wait(t.Context(), connect.NewRequest(q))
	code(t, err, connect.CodePermissionDenied)
	x.report(child, exit(3, false, "broken"))
	eq(t, x.get(root).Lifecycle, store.Active)
	code(t, x.close(root, false, 0), connect.CodeFailedPrecondition)
	must(t, x.close(root, true, 999))
	stops := []string{x.command().GetStopSession().SessionId, x.command().GetStopSession().SessionId}
	if !slices.Contains(stops, root.SessionId) || !slices.Contains(stops, leaf.SessionId) {
		t.Fatal(stops)
	}
	must(t, x.close(root, true, 999))
	x.quiet()
	_, err = x.Submit(t.Context(), connect.NewRequest(follow(child)))
	code(t, err, connect.CodeFailedPrecondition)
	x.report(root, exit(1, false, "killed"))
	eq(t, x.get(root).Lifecycle, store.Ended)
	eq(t, x.get(root).AttentionSeq, int64(0))
	x.report(leaf, exit(6, false, "killed"))
	eq(t, x.get(child).AttentionSeq, x.get(child).AckSeq)
	x.submit(follow(leaf))
	_ = x.command()
	must(t, x.close(root, true, 0))
	eq(t, x.command().GetStopSession().SessionId, leaf.SessionId)
}

func (x *rig) answer(s *session, key string) <-chan error {
	ch := make(chan error, 1)
	go func() {
		_, err := x.Answer(x.t.Context(), connect.NewRequest(&pb.AnswerRequest{SessionId: s.SessionId, RequestId: key, Answer: &pb.InteractionAnswer{Kind: &pb.InteractionAnswer_PermissionOptionId{PermissionOptionId: "p0"}}}))
		ch <- err
	}()
	return ch
}

func TestAnswerAndCancel(t *testing.T) {
	x := setup(t)
	s := x.start("")
	x.report(s, bind("n"), ask(2, "B", "b", true))
	cancelled := make(chan error, 1)
	go func() {
		_, err := x.Cancel(t.Context(), connect.NewRequest(&pb.CancelRequest{SessionId: s.SessionId}))
		cancelled <- err
	}()
	cmd := x.command()
	eq(t, cmd.GetCancelTurn().TurnId, s.UnconfirmedSubmissionId)
	x.reply(cmd, nil)
	must(t, <-cancelled)
	x.report(s, life(3, "B", true), take(4, "B", s.UnconfirmedSubmissionId), ask(5, "", "child", false), ask(6, "A", "old", false))
	done := x.answer(s, "b")
	cmd = x.command()
	code(t, <-x.answer(s, "b"), connect.CodeFailedPrecondition)
	stop := life(7, "B", false)
	stop.GetTurnLifecycle().Stopped = true
	x.report(s, stop)
	eq(t, x.get(s).Waiting, false)
	eq(t, x.get(s).FirstPendingSeq, int64(4))
	x.reply(cmd, nil)
	must(t, <-done)
	events := x.history(s)
	last := events[len(events)-1]
	eq(t, last.TurnId, "B")
	eq(t, last.WorkerSeq, int64(0))
	eq(t, last.GetInteractionResolved().Disposition, pb.InteractionDisposition_INTERACTION_DISPOSITION_ACCEPTED)
	eq(t, x.wait(s.UnconfirmedSubmissionId).TurnOutcome, pb.TurnOutcome_TURN_OUTCOME_STOPPED)
	first := x.answer(s, "child")
	old := x.command()
	x.reply(old, &pb.RefusalDetail{Code: invalid, Message: "retry"})
	code(t, <-first, connect.CodeInvalidArgument)
	retry := x.answer(s, "child")
	fresh := x.command()
	if old.CommandId == fresh.CommandId {
		t.Fatal("reused command id")
	}
	x.reply(old, nil)
	x.reply(fresh, &pb.RefusalDetail{Code: staleAsk, Message: "gone"})
	code(t, <-retry, connect.CodeFailedPrecondition)
	eq(t, x.get(s).FirstPendingSeq, int64(5))
	done = x.answer(s, "old")
	cmd = x.command()
	x.report(s, exit(8, true, "end"))
	x.submit(follow(s))
	_ = x.command()
	x.reply(cmd, nil)
	code(t, <-done, connect.CodeFailedPrecondition)
	eq(t, len(x.history(s)), len(events)+1)
}

func TestWatchOverflowAndPartials(t *testing.T) {
	x := setup(t)
	s := x.start("")
	x.report(s, bind("n"), life(2, "t", true))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ready, release := make(chan struct{}), make(chan struct{})
	finished := make(chan error, 1)
	var frames []*pb.WatchResponse
	go func() {
		finished <- x.watch(ctx, 0, func(u *pb.WatchResponse) error {
			frames = append(frames, u)
			if u.GetSnapshotReady() != nil {
				close(ready)
				<-release
			}
			return nil
		})
	}()
	<-ready
	db, err := sql.Open("sqlite", x.path)
	must(t, err)
	_, err = db.Exec("BEGIN IMMEDIATE")
	must(t, err)
	for i := range 270 {
		e := text(int64(i+2), "t", "a")
		e.ItemId = "block"
		e.GetMessage().PartialOffset = proto.Uint64(uint64(i))
		x.report(s, e)
	}
	_, err = db.Exec("ROLLBACK")
	must(t, err)
	must(t, db.Close())
	close(release)
	must(t, <-finished)
	if frames[0].GetHostUpdated() == nil || frames[1].GetUsageUpdated() == nil || frames[2].GetSessionUpsert() == nil || frames[3].GetSnapshotReady().LatestSeq != 1 || frames[len(frames)-1].GetResyncRequired() == nil {
		t.Fatal("bad sync/overflow")
	}
	for i, f := range frames[4 : len(frames)-1] {
		e := f.GetEvent()
		eq(t, e.Seq, int64(0))
		eq(t, e.WorkerSeq, int64(0))
		eq(t, e.ItemId, "block")
		eq(t, *e.GetMessage().PartialOffset, uint64(i+1))
	}
	eq(t, len(x.history(s)), 1)
}

func TestCatalogAndBoundaries(t *testing.T) {
	x := setup(t)
	reply := func(p *pb.ProbeResult) {
		t.Helper()
		cmd := (<-x.n.commands)[0]
		eq(t, cmd.GetProbeProfile(), "p")
		_, err := x.Reply(t.Context(), connect.NewRequest(&pb.ReplyRequest{HostId: "h", BootGen: 1, CommandId: cmd.CommandId, Result: &pb.ReplyRequest_Probe{Probe: p}}))
		must(t, err)
	}
	probe := func() { x.mu.Lock(); defer x.mu.Unlock(); x.probe(x.n) }
	var models []*pb.ModelInfo
	for i := range 3000 {
		models = append(models, &pb.ModelInfo{Id: fmt.Sprint(i), Label: strings.Repeat("a", 200), Efforts: []string{"high"}})
	}
	models[len(models)-1].IsDefault = true
	a := account{pb.Provider_PROVIDER_CODEX, "p"}
	reply(&pb.ProbeResult{Models: models, Usage: &pb.UsageReading{ReadAtUnixMs: 42, Week: &pb.QuotaWindow{ResetsAtUnixMs: 1}, FiveHour: &pb.QuotaWindow{UsedMilliPercent: 65000}}})
	p := x.n.profile("p")
	if !p.Models[0].IsDefault || len(p.Models) >= len(models) || proto.Size(p) > wire.Profile || proto.Size(p) < wire.Profile-256 {
		t.Fatal("profile budget", proto.Size(p))
	}
	frame := usageFrame(a, x.usage[a]).GetUsageUpdated()
	if frame.Reading.Week != nil || frame.Reading.FiveHour == nil || proto.Size(frame) > 350 {
		t.Fatal(frame)
	}
	probe()
	reply(&pb.ProbeResult{ModelsErr: &pb.RefusalDetail{Code: invalid}, UsageErr: &pb.RefusalDetail{Code: invalid}})
	eq(t, x.usage[a].ReadAtUnixMs, int64(42))
	eq(t, x.n.profile("p").Models[0].Id, "2999")
	probe()
	reply(&pb.ProbeResult{UsageErr: &pb.RefusalDetail{Code: unauth, Message: "sign\n in"}})
	eq(t, x.usage[a], nil)
	eq(t, x.n.profile("p").UnavailableReason, "sign in")
	probe()
	reply(&pb.ProbeResult{Models: []*pb.ModelInfo{{Id: "healthy"}}, Usage: &pb.UsageReading{ReadAtUnixMs: 99}})
	eq(t, x.usage[a].ReadAtUnixMs, int64(99))
	eq(t, x.n.profile("p").UnavailableReason, "")
	x.disconnect(x.n)
	eq(t, x.usage[a], nil)
	for _, q := range []*pb.OpenRequest{{HostId: "h", Profiles: make([]*pb.ProfileInfo, 65)}, {HostId: strings.Repeat("x", 257)}, {HostId: "h", MachineId: strings.Repeat("x", 257)}} {
		_, err := x.register(t.Context(), q)
		code(t, err, connect.CodeInvalidArgument)
	}
}

func TestReportAuthenticationAndScalarProjection(t *testing.T) {
	x := setup(t)
	s := x.start("")
	for _, batch := range [][]*event{nil, {{SessionId: s.SessionId}, {SessionId: "else"}}, {{SessionId: s.SessionId}, {SessionId: s.SessionId, Run: 1}}, {{SessionId: s.SessionId, Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{Started: true}}}}} {
		_, err := x.Report(t.Context(), connect.NewRequest(&pb.ReportRequest{HostId: "h", BootGen: 1, Events: batch}))
		code(t, err, connect.CodeInvalidArgument)
	}
	other, err := x.register(t.Context(), &pb.OpenRequest{HostId: "else", BootGen: 1})
	must(t, err)
	_, err = x.Report(t.Context(), connect.NewRequest(&pb.ReportRequest{HostId: other.info.HostId, BootGen: 1, Events: []*event{{SessionId: s.SessionId, Run: 42}}}))
	code(t, err, connect.CodePermissionDenied)
	usage := &event{WorkerSeq: 2, Payload: &pb.SessionEvent_UsageUpdated{UsageUpdated: &pb.UsageUpdatedEvent{ContextUsed: 123, ContextSize: 1000}}}
	x.report(s, bind("n"), usage)
	eq(t, len(x.history(s)), 0)
	eq(t, x.get(s).ContextUsed, int64(123))
	var batch []*event
	for j := range 120 {
		a := ask(int64(j+3), "t", fmt.Sprint(j), j >= 80)
		a.GetInteractionOpened().GetPermission().RawInputJson = strings.Repeat("x", wire.RawJSON)
		batch = append(batch, a)
	}
	x.report(s, batch...)
	projection := x.get(s)
	eq(t, projection.FirstPendingSeq, int64(81))
	if proto.Size(projection) > 7<<10 {
		t.Fatal("unbounded projection")
	}
	page, err := x.History(t.Context(), connect.NewRequest(&pb.HistoryRequest{SessionId: s.SessionId, AfterSeq: 80, Limit: 1}))
	must(t, err)
	eq(t, page.Msg.HasMore, true)
	eq(t, page.Msg.Events[0].GetInteractionOpened().ProviderRequestId, "80")
	must(t, x.close(s, false, 999))
	eq(t, x.get(s).FirstPendingSeq, int64(0))
	eq(t, x.get(s).Waiting, false)
	x.report(s, life(123, "t", true), take(124, "t", s.UnconfirmedSubmissionId), text(125, "t", "final"), life(126, "t", false), failure(127, "t"), exit(128, false, "killed"))
	eq(t, x.wait(s.UnconfirmedSubmissionId).Answer, "final")
	eq(t, x.get(s).AttentionSeq, projection.AttentionSeq)
	eq(t, x.get(s).Lifecycle, store.Ended)
	eq(t, x.history(s)[125].GetSessionExited().Ok, true)
}

func TestValidationRenameAndEndedLimit(t *testing.T) {
	x := setup(t)
	for _, change := range []func(*pb.SubmitRequest){
		func(q *pb.SubmitRequest) { q.SubmissionId = "invalid" },
		func(q *pb.SubmitRequest) { q.Target = nil },
		func(q *pb.SubmitRequest) { q.Prompt = " \n" },
		func(q *pb.SubmitRequest) { q.Model = strings.Repeat("x", 257) },
		func(q *pb.SubmitRequest) { q.GetNew().Cwd = "relative" },
		func(q *pb.SubmitRequest) { q.GetNew().Cwd = "/" + strings.Repeat("x", 4096) },
		func(q *pb.SubmitRequest) { q.GetNew().LaunchKey = "bot" },
		func(q *pb.SubmitRequest) { q.GetNew().ManualTitle = "two\nlines" },
		func(q *pb.SubmitRequest) { q.Attachments = make([]*pb.AttachmentUpload, 9) },
		func(q *pb.SubmitRequest) { q.Attachments = []*pb.AttachmentUpload{{Filename: "dir/file"}} },
		func(q *pb.SubmitRequest) {
			q.Attachments = []*pb.AttachmentUpload{{MimeType: strings.Repeat("x", 257)}}
		},
		func(q *pb.SubmitRequest) {
			q.Attachments = []*pb.AttachmentUpload{{Data: make([]byte, 12<<20)}, {Data: []byte{1}}}
		},
	} {
		q := birth("")
		change(q)
		_, err := x.Submit(t.Context(), connect.NewRequest(q))
		code(t, err, connect.CodeInvalidArgument)
	}
	x.quiet()
	s := x.start("")
	x.report(s, &event{WorkerSeq: 1, Payload: &pb.SessionEvent_TitleUpdated{TitleUpdated: &pb.TitleUpdatedEvent{Title: "auto\n  title"}}})
	rename := func(title string) error {
		_, err := x.Rename(t.Context(), connect.NewRequest(&pb.RenameRequest{SessionId: s.SessionId, ManualTitle: title}))
		return err
	}
	code(t, rename(strings.Repeat("界", 54)), connect.CodeInvalidArgument)
	code(t, rename("bad\tname"), connect.CodeInvalidArgument)
	must(t, rename(strings.Repeat("x", 160)))
	eq(t, len(x.get(s).Title), 160)
	must(t, rename(""))
	eq(t, x.get(s).Title, "auto title")
	eq(t, len(x.history(s)), 1)
	x.report(s, refuse(s.UnconfirmedSubmissionId, "refusal"), exit(2, true, "bye"))
	count := func(limit uint32) int {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		n := 0
		_ = x.watch(ctx, limit, func(u *pb.WatchResponse) error {
			if u.GetSessionUpsert() != nil {
				n++
			}
			if u.GetSnapshotReady() != nil {
				cancel()
			}
			return nil
		})
		return n
	}
	eq(t, count(0), 1)
	must(t, x.close(s, false, 9999))
	eq(t, x.get(s).AckSeq, x.get(s).AttentionSeq)
	eq(t, count(0), 0)
	eq(t, count(1), 1)
	x.quiet()
}

func TestCatalogSerializedLimits(t *testing.T) {
	key := strings.Repeat("a", 256)
	model := &pb.ModelInfo{Id: key, DefaultEffort: "high", Label: strings.Repeat("b", 160), IsDefault: true, Efforts: slices.Repeat([]string{strings.Repeat("e", 32)}, 6000)}
	p := profile()
	p.Models = []*pb.ModelInfo{model}
	must(t, wire.NormalizeProfile(p))
	if proto.Size(p) > 128<<10 || len(model.Efforts) == 0 || len(model.Efforts) >= 6000 {
		t.Fatal("effort budget", proto.Size(p))
	}
	model.Efforts = append(model.Efforts, strings.Repeat("e", 32))
	if proto.Size(p) <= 128<<10 {
		t.Fatalf("profile cut too soon at %d", proto.Size(p))
	}
	model.Efforts = model.Efforts[:len(model.Efforts)-1]
	q := &pb.OpenRequest{HostId: key, MachineId: key, BootGen: 1}
	for i := range 64 {
		cp := proto.CloneOf(p)
		cp.Key = fmt.Sprint(i)
		must(t, wire.NormalizeProfile(cp))
		q.Profiles = append(q.Profiles, cp)
	}
	for range 8192 {
		q.LiveRuns = append(q.LiveRuns, &pb.LiveRun{SessionId: uuid.NewString(), Run: 1<<63 - 1})
	}
	if proto.Size(q) > 84*(1<<20)/10 {
		t.Fatal(proto.Size(q))
	}
}

func TestDiffAndConcurrentRestart(t *testing.T) {
	x := setup(t)
	s := x.start("")
	x.report(s, bind("n"), life(2, "A", true), take(3, "A", s.UnconfirmedSubmissionId))
	done := make(chan error, 1)
	go func() {
		resp, err := x.Diff(t.Context(), connect.NewRequest(&pb.DiffRequest{SessionId: s.SessionId, Path: "file"}))
		if err == nil && resp.Msg.Diff.UnifiedDiff != "patch" {
			err = fmt.Errorf("missing patch")
		}
		done <- err
	}()
	cmd := x.command()
	eq(t, cmd.GetReadDiff().Cwd, "/work")
	_, err := x.Reply(t.Context(), connect.NewRequest(&pb.ReplyRequest{HostId: "h", BootGen: 1, CommandId: cmd.CommandId, Result: &pb.ReplyRequest_Diff{Diff: &pb.DiffPayload{UnifiedDiff: "patch"}}}))
	must(t, err)
	must(t, <-done)
	x.disconnect(x.n)
	restarted := New(x.st)
	x.Hub = restarted
	x.open(1, &pb.LiveRun{SessionId: s.SessionId})
	x.quiet()
	x.report(s, take(3, "A", s.UnconfirmedSubmissionId), text(4, "A", "survived"), life(5, "A", false))
	eq(t, x.wait(s.UnconfirmedSubmissionId).Answer, "survived")
	eq(t, len(x.history(s)), 4)
}

func TestAttachmentNames(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"Screenshot 2026-12-23 at 10.00.00\u202fAM.png", "Screenshot 2026-12-23 at 10.00.00 AM.png"},
		{"  with   two   spaces.png ", "with two spaces.png"},
		{strings.Repeat("界", 60) + ".png", strings.Repeat("界", 53)},
	} {
		t.Run(tc.want, func(t *testing.T) {
			x := setup(t)
			q := birth("")
			for i := range 2 {
				q.Attachments = []*pb.AttachmentUpload{{Filename: tc.name, Data: []byte("abc"), MimeType: "image/png"}}
				original := proto.CloneOf(q)
				s := x.submit(q).Session
				cmd := x.command()
				input := cmd.GetSendInput().GetInput()
				if i == 0 {
					input = cmd.GetStartRun().Initial
					x.report(s, bind("thread"))
				}
				eq(t, len(input.Attachments), 1)
				upload := input.Attachments[0]
				if upload == q.Attachments[0] || !proto.Equal(q, original) {
					t.Fatal("worker attachment aliases request or request mutated")
				}
				eq(t, upload.Filename, tc.want)
				eq(t, upload.MimeType, "image/png")
				eq(t, string(upload.Data), "abc")
				base := int64(i*3 + 2)
				turn := fmt.Sprint(i)
				x.report(s, life(base, turn, true), take(base+1, turn, q.SubmissionId), life(base+2, turn, false))
				events := x.history(s)
				msg := events[len(events)-2].GetMessage()
				eq(t, msg.InputId, q.SubmissionId)
				eq(t, len(msg.Attachments), 1)
				eq(t, msg.Attachments[0].Filename, tc.want)
				eq(t, msg.Attachments[0].SizeBytes, int64(3))
				q = follow(s)
			}
		})
	}
	for _, name := range []string{"dir/file.png", "dir\\file.png"} {
		x := setup(t)
		q := birth("")
		q.Attachments = []*pb.AttachmentUpload{{Filename: name}}
		_, err := x.Submit(t.Context(), connect.NewRequest(q))
		code(t, err, connect.CodeInvalidArgument)
		x.quiet()
	}
}

func TestTerminalPartialAuthenticatesHost(t *testing.T) {
	x := setup(t)
	s := x.start("")
	x.report(s, exit(1, false, "gone"))
	_, err := x.register(t.Context(), &pb.OpenRequest{HostId: "other", BootGen: 1})
	must(t, err)
	delta := text(2, "t", "delta")
	delta.GetMessage().PartialOffset = proto.Uint64(0)
	delta.SessionId = s.SessionId
	q := &pb.ReportRequest{HostId: "other", BootGen: 1, Events: []*event{delta}}
	_, err = x.Report(t.Context(), connect.NewRequest(q))
	code(t, err, connect.CodePermissionDenied)
	q.HostId = "h"
	res, err := x.Report(t.Context(), connect.NewRequest(q))
	must(t, err)
	eq(t, res.Msg.Fenced, true)
	eq(t, len(x.history(s)), 1)
}

func TestIndependentSubmissionGates(t *testing.T) {
	x := setup(t)
	s := x.start("")
	x.report(s, bind("bound"))
	busy := func(turn, unconfirmed string) {
		t.Helper()
		got := x.get(s)
		eq(t, got.NativeId, "bound")
		eq(t, got.ActiveTurnId, turn)
		eq(t, got.UnconfirmedSubmissionId, unconfirmed)
		eq(t, got.FirstPendingSeq, int64(0))
		_, err := x.Submit(t.Context(), connect.NewRequest(follow(s)))
		code(t, err, connect.CodeInvalidArgument)
		x.quiet()
	}
	busy("", s.UnconfirmedSubmissionId)
	x.report(s, life(2, "t", true), take(3, "t", s.UnconfirmedSubmissionId))
	busy("t", "")
	x.report(s, life(4, "t", false), exit(5, true, "done"))
	eq(t, x.get(s).Lifecycle, store.Ended)
	_, err := x.Submit(t.Context(), connect.NewRequest(birth(s.SessionId)))
	code(t, err, connect.CodeFailedPrecondition)
	x.quiet()
}

func TestFollowUpRecoveryOnRestart(t *testing.T) {
	x := setup(t)
	s := x.start("")
	x.report(s, bind("native"), life(2, "first", true), take(3, "first", s.UnconfirmedSubmissionId), life(4, "first", false))
	q := follow(s)
	x.submit(q)
	eq(t, x.command().GetSendInput().Input.SubmissionId, q.SubmissionId)
	restartAndRecover := func(want pb.SubmissionState) {
		t.Helper()
		x.quiet()
		x.disconnect(x.n)
		must(t, x.st.Close())
		db, err := store.Open(x.path)
		must(t, err)
		t.Cleanup(func() { must(t, db.Close()) })
		x.Hub = New(db)
		x.open(1, &pb.LiveRun{SessionId: s.SessionId, Run: s.Run})
		res := x.submit(q)
		eq(t, res.SubmissionId, q.SubmissionId)
		eq(t, res.Session.SessionId, s.SessionId)
		eq(t, res.SubmissionState, want)
		x.quiet()
	}
	restartAndRecover(pb.SubmissionState_SUBMISSION_STATE_UNCONFIRMED)
	x.report(s, life(5, "second", true), take(6, "second", q.SubmissionId))
	restartAndRecover(pb.SubmissionState_SUBMISSION_STATE_TAKEN)
	eq(t, len(x.history(s)), 5)
}

func TestAnswerSettlement(t *testing.T) {
	for _, cancelCaller := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel=%t", cancelCaller), func(t *testing.T) {
			x := setup(t)
			s := x.start("")
			x.report(s, bind("native"), life(2, "T", true), take(3, "T", s.UnconfirmedSubmissionId), ask(4, "T", "question", true))
			eq(t, x.get(s).Waiting, true)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			q := &pb.AnswerRequest{SessionId: s.SessionId, RequestId: "question", Answer: &pb.InteractionAnswer{Kind: &pb.InteractionAnswer_PermissionOptionId{PermissionOptionId: "p0"}}}
			result := make(chan error, 1)
			go func() { _, err := x.Answer(ctx, connect.NewRequest(q)); result <- err }()
			cmd := x.command()
			eq(t, cmd.GetAnswerInteraction().RequestId, q.RequestId)
			if cancelCaller {
				cancel()
			}
			x.reply(cmd, nil)
			must(t, <-result)
			active := x.get(s)
			eq(t, active.ActiveTurnId, "T")
			eq(t, active.Waiting, false)
			eq(t, active.FirstPendingSeq, int64(0))
			events := x.history(s)
			eq(t, len(events), 4)
			eq(t, events[3].TurnId, "T")
			eq(t, events[3].GetInteractionResolved().ProviderRequestId, "question")
			code(t, <-x.answer(s, "question"), connect.CodeFailedPrecondition)
			x.quiet()
		})
	}
}

func TestWaitAllAndSiblingIsolation(t *testing.T) {
	x := setup(t)
	parent := x.start("")
	first, second := x.start(parent.SessionId), x.start(parent.SessionId)
	x.report(first, bind("first"), life(2, "A", true), take(3, "A", first.UnconfirmedSubmissionId), life(4, "A", false))
	_, err := x.Wait(t.Context(), connect.NewRequest(&pb.WaitRequest{SubmissionIds: []string{second.UnconfirmedSubmissionId}, ParentId: first.SessionId}))
	code(t, err, connect.CodePermissionDenied)
	q := &pb.WaitRequest{SubmissionIds: []string{first.UnconfirmedSubmissionId, second.UnconfirmedSubmissionId}, ParentId: parent.SessionId, WaitAll: true}
	snapshot, err := x.Wait(t.Context(), connect.NewRequest(q))
	must(t, err)
	eq(t, snapshot.Msg.Outcomes[0].TurnOutcome, pb.TurnOutcome_TURN_OUTCOME_DONE)
	eq(t, snapshot.Msg.Outcomes[1].TurnOutcome, pb.TurnOutcome_TURN_OUTCOME_PENDING)
	q.TimeoutMs = 5000
	type result struct {
		out *connect.Response[pb.WaitResponse]
		err error
	}
	finished := make(chan result, 1)
	go func() {
		res, err := x.Wait(t.Context(), connect.NewRequest(q))
		finished <- result{res, err}
	}()
	select {
	case early := <-finished:
		t.Fatal("wait_all returned with a pending child", early)
	case <-time.After(75 * time.Millisecond):
	}
	x.report(second, bind("second"), life(2, "B", true), take(3, "B", second.UnconfirmedSubmissionId), text(4, "B", "complete"), life(5, "B", false))
	select {
	case final := <-finished:
		must(t, final.err)
		eq(t, len(final.out.Msg.Outcomes), 2)
		for _, o := range final.out.Msg.Outcomes {
			eq(t, o.TurnOutcome, pb.TurnOutcome_TURN_OUTCOME_DONE)
		}
		eq(t, final.out.Msg.Outcomes[1].Answer, "complete")
	case <-time.After(2 * time.Second):
		t.Fatal("wait_all missed completion")
	}
}

func TestRunQuotaRecurringProbes(t *testing.T) {
	x := setup(t)
	p := profile()
	p.UnavailableReason = "sign in required"
	other, err := x.register(t.Context(), &pb.OpenRequest{HostId: "other", BootGen: 1, Profiles: []*pb.ProfileInfo{p}})
	must(t, err)
	nodes := []*host{x.n, other}
	ids := map[string]bool{}
	receive := func(n *host) {
		t.Helper()
		select {
		case batch := <-n.commands:
			cmd := batch[0]
			eq(t, cmd.GetProbeProfile(), "p")
			if cmd.CommandId == "" || ids[cmd.CommandId] {
				t.Fatalf("duplicate or empty probe id %q", cmd.CommandId)
			}
			ids[cmd.CommandId] = true
		case <-time.After(2 * time.Second):
			t.Fatal("missed scheduled probe")
		}
	}
	for _, n := range nodes {
		receive(n)
	} // consume registration probes first
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); x.runQuota(ctx, 20*time.Millisecond) }()
	defer func() { cancel(); <-done }()
	for range 2 {
		for _, n := range nodes {
			receive(n)
		}
	}
}
