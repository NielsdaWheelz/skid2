package hub

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
)

func (p testPeer) session(id string) *pb.Session {
	p.t.Helper()
	s, err := p.st.Read(p.t.Context()).GetSession(id)
	check(p.t, err)
	return s
}

func (p testPeer) latestSeq() int64 {
	p.t.Helper()
	s, err := call(p.GetSnapshot, p.t.Context(), &pb.GetSnapshotRequest{})
	check(p.t, err)
	return s.LatestSeq
}

func (p testPeer) send(q *pb.SendMessageRequest) *pb.WorkerCommand {
	p.t.Helper()
	req := proto.CloneOf(q)
	if req.InputId == "" {
		req.InputId = uuid.NewString()
	}
	if req.Dispatch == nil {
		req.Dispatch = &pb.SendMessageRequest_SteerTurnId{}
	}
	out, err := call(p.SendMessage, p.t.Context(), req)
	check(p.t, err)
	cmd := next(p.t, p.commands)
	if cmd.GetStartRun() != nil {
		if out.State != pb.InputState_INPUT_STATE_QUEUED || cmd.CommandId != startID(req.SessionId, cmd.GetStartRun().Incarnation) {
			p.t.Fatal(out, cmd)
		}
	} else if out.State != pb.InputState_INPUT_STATE_DISPATCHED || cmd.CommandId != "input:"+strings.ToLower(req.InputId) {
		p.t.Fatal(out, cmd)
	}
	return cmd
}

func (p testPeer) bind(run *pb.StartRunCommand) {
	p.t.Helper()
	native := run.ResumeNativeId
	if native == "" {
		native = "native-" + run.SessionId
	}
	p.event(&pb.SessionEvent{SessionId: run.SessionId, Incarnation: run.Incarnation, WorkerSeq: run.BaseWorkerSeq + 1, Payload: &pb.SessionEvent_NativeIdBound{NativeIdBound: &pb.NativeIdBoundEvent{NativeId: native}}})
}

func (p testPeer) activate(cmd *pb.WorkerCommand) *pb.WorkerCommand {
	p.t.Helper()
	p.bind(cmd.GetStartRun())
	input := next(p.t, p.commands)
	if input.GetSendInput().GetSessionId() != cmd.GetStartRun().SessionId {
		p.t.Fatal(input)
	}
	return input
}

func taken(id string, inc, seq int64, turn string, cmd *pb.WorkerCommand) *pb.SessionEvent {
	return &pb.SessionEvent{SessionId: id, Incarnation: inc, WorkerSeq: seq, TurnId: turn, Payload: &pb.SessionEvent_InputTakenId{InputTakenId: strings.TrimPrefix(cmd.CommandId, "input:")}}
}

func steer(id, text, turn string) *pb.SendMessageRequest {
	return &pb.SendMessageRequest{SessionId: id, Text: text, InputId: uuid.NewString(), Dispatch: &pb.SendMessageRequest_SteerTurnId{SteerTurnId: turn}}
}

func (p testPeer) dormant(id string) int64 {
	p.t.Helper()
	exit := exitEvent(id, true, "done")
	exit.WorkerSeq = 2
	p.event(exit)
	return exit.Seq
}

func TestPromptlessReceiptCannotDemoteWake(t *testing.T) {
	p, _ := registerHost(t, newTestHub(t), "a", "1")
	id := p.start("", "birth")
	p.dormant(id)
	q := steer(id, "wake", "")
	wake := p.send(q)
	p.result(&pb.ReportCommandResultRequest{CommandId: startID(id, 0), ErrorCode: pb.RefusalCode_REFUSAL_CODE_INTERNAL})
	p.assertState(id, q.InputId, pb.InputState_INPUT_STATE_QUEUED)
	p.activate(wake)
	p.assertState(id, q.InputId, pb.InputState_INPUT_STATE_DISPATCHED)
}

func TestWakeFencesDelayedStartExitAndStop(t *testing.T) {
	for _, failed := range []bool{false, true} {
		t.Run(fmt.Sprintf("failed=%t", failed), func(t *testing.T) {
			h, ctx := newTestHub(t), t.Context()
			p, _ := registerHost(t, h, "a", "1")
			id := p.start("", "same")
			first := p.dormant(id)
			oldQ := steer(id, "late", "")
			oldQ.Model = "obsolete"
			old := p.send(oldQ)
			if old.GetStartRun().GetIncarnation() != first || old.CommandId != startID(id, first) {
				t.Fatal(old)
			}
			h.mu.Lock()
			waiter := h.waiters[old.CommandId]
			h.mu.Unlock()
			if waiter != nil {
				t.Fatal("start registered a waiter")
			}
			q := steer(id, "current", "")
			_, err := call(h.SendMessage, ctx, q)
			codeIs(t, err, pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT)
			closeRun := func(inc int64) string {
				t.Helper()
				if _, err := call(h.CloseSession, ctx, &pb.CloseSessionRequest{SessionId: id}); err != nil {
					t.Fatal(err)
				}
				cmd := next(t, p.commands)
				if cmd.CommandId != fmt.Sprintf("stop:%s:%d", id, inc) || cmd.GetStopSession().GetIncarnation() != inc {
					t.Fatal(cmd)
				}
				return cmd.CommandId
			}
			oldStop := closeRun(first)
			_, err = call(h.SendMessage, ctx, q)
			codeIs(t, err, pb.RefusalCode_REFUSAL_CODE_SESSION_CLOSING)
			exit := exitEvent(id, true, "exited during start")
			exit.WorkerSeq, exit.Incarnation = 3, first
			p.event(exit)
			second := exit.Seq
			p.assertState(id, oldQ.InputId, pb.InputState_INPUT_STATE_QUEUED)
			_, err = call(h.WithdrawInput, ctx, &pb.WithdrawInputRequest{InputId: oldQ.InputId})
			check(t, err)
			cmd := p.send(q)
			if run := cmd.GetStartRun(); run.GetIncarnation() != second || run.BaseWorkerSeq != 3 || old.CommandId == cmd.CommandId {
				t.Fatal(cmd)
			}
			if failed {
				p.result(&pb.ReportCommandResultRequest{CommandId: old.CommandId, ErrorCode: pb.RefusalCode_REFUSAL_CODE_SPAWN_FAILED})
			} else {
				bind := &pb.SessionEvent{SessionId: id, Incarnation: first, WorkerSeq: 4, Payload: &pb.SessionEvent_NativeIdBound{NativeIdBound: &pb.NativeIdBoundEvent{NativeId: "native-" + id}}}
				fenced, err := call(h.ReportEvents, ctx, &pb.ReportEventsRequest{HostId: p.id, WorkerBootId: p.boot, Events: []*pb.SessionEvent{bind}})
				if err != nil || !slices.Equal(fenced.GetFencedSessionIds(), []string{id}) {
					t.Fatal(fenced, err)
				}
			}
			delta := &pb.SessionEvent{SessionId: id, Incarnation: first, Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Text: "stale", Partial: true}}}
			exit.WorkerSeq++ // not a duplicate, the incarnation alone must reject it
			for _, e := range []*pb.SessionEvent{delta, exit} {
				fenced, err := call(h.ReportEvents, ctx, &pb.ReportEventsRequest{HostId: p.id, WorkerBootId: p.boot, Events: []*pb.SessionEvent{e}})
				if err != nil || !slices.Equal(fenced.GetFencedSessionIds(), []string{id}) {
					t.Fatal(fenced, err)
				}
			}
			rows, _, err := h.st.Read(ctx).ListEvents(id, second, 0, 2)
			if err != nil || len(rows) != 0 {
				t.Fatal(rows, err)
			}
			if s := p.session(id); s.Phase != pb.SessionPhase_SESSION_PHASE_STARTING || s.Incarnation != second || s.Model != "" {
				t.Fatal("late start, cleanup or event mutated successor", s)
			}
			p.activate(cmd)
			stop := closeRun(second)
			p.result(&pb.ReportCommandResultRequest{CommandId: oldStop})
			if s := p.session(id); s.Phase != pb.SessionPhase_SESSION_PHASE_CLOSING {
				t.Fatal("late stop killed successor", s)
			}
			p.result(&pb.ReportCommandResultRequest{CommandId: stop})
			if s := p.session(id); s.Phase != pb.SessionPhase_SESSION_PHASE_ENDED || s.Incarnation <= second {
				t.Fatal(s)
			}
		})
	}
}

func TestWakeWithProviderHistoryFailsClosed(t *testing.T) {
	for _, evidence := range []string{"completed turn", "unknown dispatch"} {
		t.Run(evidence, func(t *testing.T) {
			p, _ := registerHost(t, newTestHub(t), "a", "1")
			id := p.start("", "history")
			exit := exitEvent(id, true, "done")
			if evidence == "completed turn" {
				p.event(lifecycle(id, 2, "t", &pb.TurnLifecycleEvent{Started: true}))
				p.event(lifecycle(id, 3, "t", &pb.TurnLifecycleEvent{}))
				exit.WorkerSeq = 4
			} else {
				first := steer(id, "first", "")
				p.failDrain(id, first.InputId, p.send(first))
				exit.WorkerSeq = 2
			}
			p.event(exit)
			q := steer(id, "wake", "")
			cmd := p.send(q)
			run := cmd.GetStartRun()
			if run.GetResumeNativeId() != "native-"+id {
				t.Fatal(run)
			}
			bind := &pb.SessionEvent{SessionId: id, Incarnation: exit.Seq, WorkerSeq: run.BaseWorkerSeq + 1,
				Payload: &pb.SessionEvent_NativeIdBound{NativeIdBound: &pb.NativeIdBoundEvent{NativeId: "replacement"}}}
			out, err := call(p.ReportEvents, t.Context(), &pb.ReportEventsRequest{HostId: p.id, WorkerBootId: p.boot, Events: []*pb.SessionEvent{bind}})
			if err != nil || !slices.Equal(out.GetFencedSessionIds(), []string{id}) {
				t.Fatal(out, err)
			}
			p.result(&pb.ReportCommandResultRequest{CommandId: cmd.CommandId, ErrorCode: pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR, ErrorMessage: "missing transcript"})
			if s := p.session(id); s.Phase != pb.SessionPhase_SESSION_PHASE_FAILED || s.EndReason != "missing transcript" || s.NativeId != run.ResumeNativeId {
				t.Fatal(s)
			}
			p.assertState(id, q.InputId, pb.InputState_INPUT_STATE_QUEUED)
		})
	}
}

func TestWakePreflightAndSettings(t *testing.T) {
	h, ctx := newTestHub(t), t.Context()
	p, drop := registerHost(t, h, "a", "1")
	id := p.beginStart(ctx, &pb.StartSessionRequest{}).GetStartRun().SessionId
	p.event(&pb.SessionEvent{SessionId: id, WorkerSeq: 1, Payload: &pb.SessionEvent_WorktreeBound{WorktreeBound: &pb.WorktreeBoundEvent{WorktreePath: "/tree"}}})
	p.event(&pb.SessionEvent{SessionId: id, WorkerSeq: 2, Payload: &pb.SessionEvent_NativeIdBound{NativeIdBound: &pb.NativeIdBoundEvent{NativeId: "thread"}}})
	cmd := p.send(&pb.SendMessageRequest{SessionId: id, Text: "set", Model: "good", Effort: new("high")})
	wseq := int64(2)
	seq := func() int64 { wseq++; return wseq }
	p.event(taken(id, 0, seq(), "t", cmd))

	p.event(&pb.SessionEvent{SessionId: id, WorkerSeq: seq(), TurnId: "t", Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{Started: true}}})
	p.event(&pb.SessionEvent{SessionId: id, WorkerSeq: seq(), Payload: &pb.SessionEvent_UsageUpdated{UsageUpdated: &pb.UsageUpdatedEvent{ContextUsed: 24, ContextSize: 100}}})
	exit := exitEvent(id, false, "crash")
	exit.WorkerSeq = seq()
	p.event(exit)
	before := p.session(id)
	if before.ContextUsed != 24 || before.ContextSize != 100 || before.ActiveTurnId != "" || before.ActiveTurnStartedAtUnixMs != 0 {
		t.Fatal("exit must preserve usage and clear turn", before)
	}
	q := steer(id, "  \n", "")
	reject := func(code pb.RefusalCode) {
		t.Helper()
		_, err := call(h.SendMessage, ctx, q)
		codeIs(t, err, code)
		if !proto.Equal(before, p.session(id)) {
			t.Fatal("rejected wake mutated dormant session")
		}
	}
	reject(pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT)
	q.Text, q.Model, q.Effort = "retry", "bad", new("low")
	drop()
	reject(pb.RefusalCode_REFUSAL_CODE_HOST_OFFLINE)
	for _, profile := range []*pb.ProfileInfo{{Key: "test", Provider: pb.Provider_PROVIDER_CLAUDE}, {Key: "test", Provider: before.Provider, UnavailableReason: "missing"}} {
		_, stop := registerWorker(t, h, &pb.OpenCommandStreamRequest{HostId: "a", WorkerBootId: "2", Profiles: []*pb.ProfileInfo{profile}})
		reject(pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT)
		stop()
	}
	p, _ = registerHost(t, h, "a", "3")
	cmd = p.send(q)
	if s := p.session(id); s.ContextUsed != 0 || s.ContextSize != 0 {
		t.Fatal("wake inherited usage", s)
	}
	if run := cmd.GetStartRun(); run.GetResumeNativeId() != "thread" || run.Incarnation != exit.Seq || run.Cwd != "/tree" || run.CreateWorktree || run.Model != "good" || run.Effort != "high" {
		t.Fatal(cmd)
	}
	p.result(&pb.ReportCommandResultRequest{CommandId: cmd.CommandId, ErrorCode: pb.RefusalCode_REFUSAL_CODE_SPAWN_FAILED, ErrorMessage: "bad model"})
	p.assertState(id, q.InputId, pb.InputState_INPUT_STATE_QUEUED)
	recovered, err := call(h.WithdrawInput, ctx, &pb.WithdrawInputRequest{InputId: q.InputId})
	if err != nil || recovered.Payload.Model != "bad" || recovered.Payload.GetEffort() != "low" {
		t.Fatal(recovered, err)
	}
	s := p.session(id)
	if s.Phase != pb.SessionPhase_SESSION_PHASE_FAILED || s.Model != "good" || s.Effort != "high" || s.Incarnation <= exit.Seq {
		t.Fatal(s)
	}
	file := &pb.AttachmentUpload{Filename: "a", Data: []byte("a")}
	cmd = p.send(&pb.SendMessageRequest{SessionId: id, Attachments: []*pb.AttachmentUpload{file}})
	if run := cmd.GetStartRun(); run.GetModel() != "good" || run.Effort != "high" || run.BaseWorkerSeq != 6 || run.Incarnation != s.Incarnation {
		t.Fatal(cmd)
	}
	cmd = p.activate(cmd)
	wseq++
	if a := cmd.GetSendInput().Attachments; len(a) != 1 || !proto.Equal(a[0], file) {
		t.Fatal(cmd)
	}
	p.event(taken(id, s.Incarnation, seq(), "file", cmd))

	for _, model := range []string{"good", "next"} {
		exit := exitEvent(id, true, "done")
		exit.Incarnation, exit.WorkerSeq = p.session(id).Incarnation, seq()
		p.event(exit)
		q := &pb.SendMessageRequest{SessionId: id, Text: "clear", Model: model}
		if model == "good" {
			q.Effort = new("")
		}
		cmd := p.send(q)
		if run, saved := cmd.GetStartRun(), p.session(id); run.GetModel() != "good" || run.Effort != "high" || saved.Model != "good" || saved.Effort != "high" {
			t.Fatal(cmd, saved)
		}
		cmd = p.activate(cmd)
		wseq++
		if cmd.GetSendInput().Model != model || cmd.GetSendInput().GetEffort() != "" {
			t.Fatal(cmd)
		}
		p.event(taken(id, exit.Seq, seq(), "clear", cmd))

		if saved := p.session(id); saved.Model != model || saved.Effort != "" {
			t.Fatal(saved)
		}
		if model == "good" {
			cmd := p.send(&pb.SendMessageRequest{SessionId: id, Text: "restore", Effort: new("high")})
			p.event(taken(id, exit.Seq, seq(), "restore", cmd))

		}
	}
}

func TestWakeFencesOldInputAndInteractions(t *testing.T) {
	h, ctx := newTestHub(t), t.Context()
	p, _ := registerHost(t, h, "a", "1")
	id := p.start("", "same")
	inc := p.dormant(id)
	wseq := int64(2)
	wake := func(inc int64) {
		t.Helper()
		cmd := p.send(&pb.SendMessageRequest{SessionId: id, Text: "wake"})
		cmd = p.activate(cmd)
		wseq += 2
		p.event(taken(id, inc, wseq, "wake", cmd))

	}
	ask := func(inc int64) string {
		t.Helper()
		key := fmt.Sprintf("%d:q", inc)
		i := &pb.Interaction{SessionId: id, ProviderRequestId: key, IsBlocking: true, Kind: &pb.Interaction_PlanExit{PlanExit: &pb.PlanExitPrompt{}}}
		wseq++
		p.event(&pb.SessionEvent{SessionId: id, Incarnation: inc, WorkerSeq: wseq, TurnId: "wake", Payload: &pb.SessionEvent_InteractionOpened{InteractionOpened: i}})
		return key
	}
	wake(inc)
	input := p.send(&pb.SendMessageRequest{SessionId: id, Text: "old input", Model: "old"})
	old := ask(inc)
	if s := p.session(id); s.Phase != pb.SessionPhase_SESSION_PHASE_AWAITING_INTERACTION {
		t.Fatal(s)
	}
	answer := &pb.AnswerInteractionRequest{SessionId: id, ProviderRequestId: old, Answer: &pb.InteractionAnswer{Kind: &pb.InteractionAnswer_ApprovePlan{ApprovePlan: true}}}
	answered := make(chan error, 1)
	go func() { _, err := call(h.AnswerInteraction, ctx, answer); answered <- err }()
	ack := next(t, p.commands)
	exit := exitEvent(id, true, "done")
	wseq++
	exit.Incarnation, exit.WorkerSeq = inc, wseq
	p.event(exit)
	wake(exit.Seq)
	current := ask(exit.Seq)
	stale := taken(id, inc, wseq+1, "old", input)
	fenced, err := call(h.ReportEvents, ctx, &pb.ReportEventsRequest{HostId: p.id, WorkerBootId: p.boot, Events: []*pb.SessionEvent{stale}})
	if err != nil || !slices.Equal(fenced.FencedSessionIds, []string{id}) {
		t.Fatal(fenced, err)
	}
	state, err := h.st.Read(ctx).InputState(id, stale.GetInputTakenId())
	if err != nil || state != pb.InputState_INPUT_STATE_UNKNOWN {
		t.Fatal(state, err)
	}
	seq := p.latestSeq()
	p.result(&pb.ReportCommandResultRequest{CommandId: ack.CommandId})
	codeIs(t, <-answered, pb.RefusalCode_REFUSAL_CODE_SESSION_ENDED)
	_, err = call(h.AnswerInteraction, ctx, answer)
	codeIs(t, err, pb.RefusalCode_REFUSAL_CODE_INTERACTION_NOT_PENDING)
	rows, _, err := h.st.Read(ctx).ListEvents(id, seq, 0, 2)
	if err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
	if s := p.session(id); pending(s, current) == nil || s.Model != "" {
		t.Fatal("stale input or answer changed successor", s)
	}
}

func TestWakeReconnectRequiresExactInventory(t *testing.T) {
	h := newTestHub(t)
	p, _ := registerHost(t, h, "a", "1")
	id := p.start("", "same")
	inc := p.dormant(id)
	p.activate(p.send(&pb.SendMessageRequest{SessionId: id, Text: "wake"}))
	ch, _ := registerWorker(t, h, &pb.OpenCommandStreamRequest{HostId: "a", WorkerBootId: "2", LiveRuns: []*pb.LiveRun{
		{SessionId: id, Incarnation: inc}, {SessionId: "orphan", Incarnation: 31}, {SessionId: "orphan"},
	}})
	if stop := next(t, ch).GetStopSession(); stop.GetSessionId() != "orphan" || stop.Incarnation != 31 {
		t.Fatal(stop)
	}
	if s := p.session(id); s.Incarnation != inc || s.Phase != pb.SessionPhase_SESSION_PHASE_IDLE {
		t.Fatal(s)
	}
	p, _ = registerHost(t, h, "a", "3", id) // stale birth run
	if stop := next(t, p.commands).GetStopSession(); stop.GetSessionId() != id || stop.Incarnation != 0 {
		t.Fatal(stop)
	}
	if s := p.session(id); s.Incarnation <= inc || s.Phase != pb.SessionPhase_SESSION_PHASE_FAILED {
		t.Fatal(s)
	}
}

func TestForeignHostCannotProbeIncarnation(t *testing.T) {
	h, ctx := newTestHub(t), t.Context()
	p, _ := registerHost(t, h, "a", "1")
	id := p.start("", "owned")
	registerHost(t, h, "b", "1")
	for _, partial := range []bool{false, true} {
		e := &pb.SessionEvent{SessionId: id, Incarnation: 31, WorkerSeq: 1, Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Partial: partial}}}
		_, err := call(h.ReportEvents, ctx, &pb.ReportEventsRequest{HostId: "b", WorkerBootId: "1", Events: []*pb.SessionEvent{e}})
		codeIs(t, err, pb.RefusalCode_REFUSAL_CODE_PERMISSION_DENIED)
	}
}

func TestWakeHistoricalWriterConflict(t *testing.T) {
	h, ctx := newTestHub(t), t.Context()
	p, _ := registerHost(t, h, "a", "1")
	id := p.start("", "old")
	inc := p.dormant(id)
	other := p.beginStart(ctx, &pb.StartSessionRequest{}).GetStartRun().SessionId
	p.event(&pb.SessionEvent{SessionId: other, WorkerSeq: 1, Payload: &pb.SessionEvent_NativeIdBound{NativeIdBound: &pb.NativeIdBoundEvent{NativeId: "native-" + id}}})
	_, err := call(h.SendMessage, ctx, steer(id, "wake", ""))
	codeIs(t, err, pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT)
	if s := p.session(id); s.Phase != pb.SessionPhase_SESSION_PHASE_ENDED || s.Incarnation != inc {
		t.Fatal(s)
	}
}

func TestClosingAcceptsDelayedMetadataBindings(t *testing.T) {
	h, ctx := newTestHub(t), t.Context()
	p, _ := registerHost(t, h, "a", "1")
	id := p.beginStart(ctx, &pb.StartSessionRequest{}).GetStartRun().SessionId
	if _, err := call(h.CloseSession, ctx, &pb.CloseSessionRequest{SessionId: id}); err != nil {
		t.Fatal(err)
	}
	if stop := next(t, p.commands).GetStopSession(); stop.GetSessionId() != id || stop.Incarnation != 0 {
		t.Fatal(stop)
	}
	p.event(&pb.SessionEvent{SessionId: id, WorkerSeq: 1, Payload: &pb.SessionEvent_WorktreeBound{WorktreeBound: &pb.WorktreeBoundEvent{WorktreePath: "/wt"}}})
	fenced, err := call(h.ReportEvents, ctx, &pb.ReportEventsRequest{HostId: p.id, WorkerBootId: p.boot, Events: []*pb.SessionEvent{{SessionId: id, WorkerSeq: 2, Payload: &pb.SessionEvent_NativeIdBound{NativeIdBound: &pb.NativeIdBoundEvent{NativeId: "native-fast"}}}}})
	if err != nil || !slices.Equal(fenced.FencedSessionIds, []string{id}) {
		t.Fatal(fenced, err)
	}
	p.event(&pb.SessionEvent{SessionId: id, WorkerSeq: 3, Payload: &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{Ok: true, Reason: "exit 0"}}})
	if s := p.session(id); s.Phase != pb.SessionPhase_SESSION_PHASE_ENDED || s.NativeId != "" || s.WorktreePath != "/wt" {
		t.Fatal(s)
	}
	_, err = call(h.SendMessage, ctx, steer(id, "wake", ""))
	codeIs(t, err, pb.RefusalCode_REFUSAL_CODE_SESSION_ENDED)
}
