package hub

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"connectrpc.com/connect"
	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	"github.com/NielsdaWheelz/skid2/internal/store"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
)

func TestWakeFenceAndLateRefusal(t *testing.T) {
	x := setup(t)
	s := x.start("")
	x.report(s, bind("saved"), life(2, "t", true), take(3, "t", s.UnconfirmedSubmissionId), exit(4, false, "lost"))
	wake := follow(s)
	wake.Model = "override"
	wake.Effort = proto.String("")
	active := x.submit(wake).Session
	eq(t, active.Run, int64(3))
	start := x.command().GetStartRun()
	eq(t, start.ResumeNativeId, "saved")
	eq(t, start.Model, "base")
	eq(t, start.Effort, "high")
	eq(t, *start.Initial.Effort, "")
	eq(t, start.Initial.Model, "override")
	eq(t, x.report(s, life(5, "stale", true), exit(6, false, "wrong")), true)
	eq(t, x.get(s).Lifecycle, store.Active)
	x.report(active, bind(""), exit(2, false, "uncertain"))
	later := x.submit(follow(s)).Session
	_ = x.command()
	eq(t, x.wait(wake.SubmissionId).Answer, "uncertain")
	eq(t, x.wait(s.UnconfirmedSubmissionId).Answer, "lost")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ready := make(chan struct{})
	observed := make(chan *session, 1)
	go func() {
		live := false
		_ = x.watch(ctx, 0, func(r *pb.WatchResponse) error {
			if r.GetSnapshotReady() != nil {
				live = true
				close(ready)
			} else if live && r.GetSessionUpsert() != nil {
				observed <- r.GetSessionUpsert()
				cancel()
			}
			return nil
		})
	}()
	<-ready
	eq(t, x.report(active, refuse(wake.SubmissionId, "never wrote"), refuse(later.UnconfirmedSubmissionId, "wrong run")), true)
	eq(t, (<-observed).UnconfirmedSubmissionId, later.UnconfirmedSubmissionId)
	eq(t, x.wait(wake.SubmissionId).SubmissionState, pb.SubmissionState_SUBMISSION_STATE_REFUSED)
	eq(t, x.wait(wake.SubmissionId).Answer, "never wrote")
	eq(t, x.wait(later.UnconfirmedSubmissionId).SubmissionState, pb.SubmissionState_SUBMISSION_STATE_UNCONFIRMED)
}

func TestWriterConflictSurvivesLostResponse(t *testing.T) {
	x := setup(t)
	a := x.start("")
	b := x.start("")
	x.report(a, bind("n"))
	x.report(b, bind("empty"), refuse(b.UnconfirmedSubmissionId, "no"), exit(2, true, "clean"))
	eq(t, x.get(b).Lifecycle, store.Failed)
	eq(t, x.history(b)[0].GetSessionExited().Ok, false)
	waking := x.submit(follow(b)).Session
	eq(t, waking.NativeId, "")
	eq(t, x.command().GetStartRun().ResumeNativeId, "")
	must(t, x.close(a, false, 0))
	eq(t, x.command().GetStopSession().SessionId, a.SessionId)
	eq(t, x.report(waking, bind("n"), life(2, "bad", true)), true)
	eq(t, x.wait(waking.UnconfirmedSubmissionId).Answer, "native_id conflict")
	x.report(a, exit(2, false, "killed"))
	eq(t, x.report(waking, bind("n")), true)
	_, err := x.Submit(t.Context(), connect.NewRequest(follow(waking)))
	code(t, err, connect.CodeInvalidArgument)
	eq(t, x.report(waking, bind("n"), refuse(waking.UnconfirmedSubmissionId, "ignored"), exit(3, true, "eof")), true)
	eq(t, x.wait(waking.UnconfirmedSubmissionId).Answer, "native_id conflict")
	eq(t, len(x.history(b)), 2)
	eq(t, x.get(b).Lifecycle, store.Failed)
	eq(t, x.get(b).AttentionSeq, x.history(b)[1].Seq)
}

func TestOriginalProfileAndSharedWriter(t *testing.T) {
	x := setup(t)
	s := x.start("")
	x.report(s, bind("n"), life(2, "a", true), take(3, "a", s.UnconfirmedSubmissionId), exit(4, true, "end"))
	for _, p := range []*pb.ProfileInfo{{Provider: pb.Provider_PROVIDER_CLAUDE, Key: "p"}, {Provider: pb.Provider_PROVIDER_CODEX, Key: "other"}, {Provider: pb.Provider_PROVIDER_CODEX, Key: "p", UnavailableReason: "auth"}} {
		_, err := x.register(t.Context(), &pb.OpenRequest{HostId: "h", BootGen: 2, Profiles: []*pb.ProfileInfo{p}})
		must(t, err)
		_, err = x.Submit(t.Context(), connect.NewRequest(follow(s)))
		code(t, err, connect.CodeInvalidArgument)
	}
	x.open(3)
	b := x.start("")
	x.report(b, bind("n"))
	_, err := x.Submit(t.Context(), connect.NewRequest(follow(s)))
	code(t, err, connect.CodeInvalidArgument)
	if !strings.Contains(err.Error(), "native_id conflict") {
		t.Fatal(err)
	}
	x.report(b, exit(2, true, "end"))
	x.submit(follow(s))
	eq(t, x.command().GetStartRun().ResumeNativeId, "n")
}

func TestReconnectAndBoot(t *testing.T) {
	x := setup(t)
	s := x.start("")
	x.report(s, bind("n"), life(100, "t", true), exit(101, false, "died"))
	wake := x.submit(follow(s)).Session
	_ = x.command()
	x.report(wake, bind(""))
	x.disconnect(x.n)
	_, err := x.Report(t.Context(), connect.NewRequest(&pb.ReportRequest{HostId: "h", BootGen: 1, Events: []*event{{SessionId: s.SessionId, Run: wake.Run}}}))
	code(t, err, connect.CodeUnavailable)
	exact := &pb.LiveRun{SessionId: s.SessionId, Run: wake.Run}
	x.open(2, exact, &pb.LiveRun{SessionId: "orphan", Run: 25}, &pb.LiveRun{SessionId: s.SessionId})
	eq(t, x.command().GetStopSession().SessionId, "orphan")
	eq(t, x.command().GetStopSession().Run, int64(0))
	x.quiet()
	_, err = x.register(t.Context(), &pb.OpenRequest{HostId: "h", BootGen: 1})
	code(t, err, connect.CodePermissionDenied)
	res, err := x.Report(t.Context(), connect.NewRequest(&pb.ReportRequest{HostId: "h", BootGen: 1, Events: []*event{{SessionId: s.SessionId, Run: wake.Run}}}))
	must(t, err)
	eq(t, res.Msg.Fenced, true)
	e := text(2, "t", "delta")
	e.GetMessage().PartialOffset = proto.Uint64(0)
	x.report(wake, e)
	eq(t, x.owners[s.SessionId].maxSeq, int64(2))
	x.open(2, exact)
	eq(t, x.owners[s.SessionId].maxSeq, int64(2))
	x.report(wake, ask(3, "t", "q", true))
	must(t, x.close(wake, false, 0))
	_ = x.command()
	got := x.get(wake)
	eq(t, got.Waiting, false)
	eq(t, got.FirstPendingSeq, int64(0))
	x.open(2, exact)
	eq(t, x.command().GetStopSession().Run, wake.Run)
	x.open(3)
	got = x.get(s)
	eq(t, got.Lifecycle, store.Failed)
	ev := x.history(s)
	last := ev[len(ev)-1]
	eq(t, last.WorkerSeq, int64(0))
	eq(t, last.GetSessionExited().Reason, "worker disconnected")
	eq(t, got.AttentionSeq, last.Seq)
	eq(t, x.wait(wake.UnconfirmedSubmissionId).Answer, "worker disconnected")
}

func TestJarvisLaunchRecovery(t *testing.T) {
	x := setup(t)
	human := x.start("")
	x.Jarvis = true
	q := birth("")
	q.GetNew().LaunchKey = "key"
	bot := x.submit(q).Session
	eq(t, x.command().GetStartRun().DisableControl, true)
	x.report(bot, bind("bot"), refuse(q.SubmissionId, "rejected"))
	followup := follow(bot)
	x.submit(followup)
	_ = x.command()
	retry := birth("bad")
	retry.Target = &pb.SubmitRequest_New{New: &pb.NewSession{LaunchKey: "key"}}
	x.disconnect(x.n)
	eq(t, x.submit(retry).SubmissionId, q.SubmissionId)
	retry.SubmissionId = followup.SubmissionId
	_, err := x.Submit(t.Context(), connect.NewRequest(retry))
	code(t, err, connect.CodeInvalidArgument)
	db, err := sql.Open("sqlite", x.path)
	must(t, err)
	_, err = db.Exec("UPDATE sessions SET launch_submission_id=NULL WHERE id=?", bot.SessionId)
	must(t, err)
	must(t, db.Close())
	eq(t, x.submit(retry).SubmissionId, followup.SubmissionId)
	retry.SubmissionId = human.UnconfirmedSubmissionId
	eq(t, x.submit(retry).SubmissionId, "")
	retry.SubmissionId = uuid.NewString()
	eq(t, x.submit(retry).SubmissionState, pb.SubmissionState_SUBMISSION_STATE_UNSPECIFIED)
	x.quiet()
}
