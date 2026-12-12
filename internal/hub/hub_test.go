package hub

import (
	"bytes"
	"context"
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
	"github.com/coder/websocket"
	"github.com/google/uuid"
)

func newTestHub(t *testing.T) *Hub {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "hub.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	})
	h, err := New(st)
	if err != nil {
		t.Fatal(err)
	}
	return h
}
func human(t *testing.T) context.Context { return WithCaller(t.Context(), Caller{Actor: "human"}) }
func connectHost(t *testing.T, h *Hub, id, boot string, live ...string) <-chan *pb.WorkerCommand {
	t.Helper()
	commands, _ := registerHost(t, h, id, boot, live...)
	return commands
}
func registerHost(t *testing.T, h *Hub, id, boot string, live ...string) (<-chan *pb.WorkerCommand, func()) {
	t.Helper()
	q := &pb.OpenCommandStreamRequest{HostId: id, WorkerBootId: boot, Profiles: []*pb.ProfileInfo{{Key: "test", Provider: pb.Provider_PROVIDER_CODEX, CanonicalHome: "/home"}}}
	for _, sid := range live {
		q.LiveSessions = append(q.LiveSessions, &pb.LiveSessionWitness{SessionId: sid, Pid: 82})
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
		done <- h.OpenCommandStream(ctx, q.HostId, q, func(v *pb.OpenCommandStreamResponse) error {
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

// End the first command stream immediately after delivering the initial prompt.
// Hold reconnect until both independent reporting RPCs have hit the offline hub.
type peerHandler struct {
	h                  *Hub
	offline, reconnect chan struct{}
	events, receipt    chan error
}

func (p peerHandler) OpenCommandStream(ctx context.Context, q *connect.Request[pb.OpenCommandStreamRequest], s *connect.ServerStream[pb.OpenCommandStreamResponse]) error {
	select {
	case <-p.offline:
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-p.reconnect:
			return p.h.OpenCommandStream(ctx, "laptop", q.Msg, s.Send)
		}
	default:
	}
	defer close(p.offline)
	return p.h.OpenCommandStream(ctx, "laptop", q.Msg, func(v *pb.OpenCommandStreamResponse) error {
		if err := s.Send(v); err != nil {
			return err
		}
		if v.GetCommand().GetSendInput() != nil {
			return errors.New("test interrupted command stream")
		}
		return nil
	})
}
func (p peerHandler) awaitDisconnect(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-p.offline:
		return nil
	}
}
func (p peerHandler) ReportEvents(ctx context.Context, q *connect.Request[pb.ReportEventsRequest]) (*connect.Response[pb.ReportEventsResponse], error) {
	if err := p.awaitDisconnect(ctx); err != nil {
		return nil, err
	}
	v, e := p.h.ReportEvents(ctx, "laptop", q.Msg)
	select {
	case p.events <- e:
	default:
	}
	return connect.NewResponse(v), e
}
func (p peerHandler) ReportQuota(ctx context.Context, q *connect.Request[pb.ReportQuotaRequest]) (*connect.Response[pb.ReportQuotaResponse], error) {
	v, e := p.h.ReportQuota(ctx, "laptop", q.Msg)
	return connect.NewResponse(v), e
}
func (p peerHandler) ReportCommandResult(ctx context.Context, q *connect.Request[pb.ReportCommandResultRequest]) (*connect.Response[pb.ReportCommandResultResponse], error) {
	initial := strings.HasPrefix(q.Msg.CommandId, "msg:initial:")
	if initial {
		if err := p.awaitDisconnect(ctx); err != nil {
			return nil, err
		}
	}
	v, e := p.h.ReportCommandResult(ctx, "laptop", q.Msg)
	if initial {
		select {
		case p.receipt <- e:
		default:
		}
	}
	return connect.NewResponse(v), e
}
func TestHubWorkerOverHTTP(t *testing.T) {
	h := newTestHub(t)
	ctx := human(t)
	mux := http.NewServeMux()
	peer := peerHandler{h, make(chan struct{}), make(chan struct{}), make(chan error, 1), make(chan error, 1)}
	mux.Handle(rpc.NewWorkerServiceHandler(peer))
	mux.HandleFunc("/v1/worker/shells/{attach}/ws", func(w http.ResponseWriter, r *http.Request) {
		upgrade := func() (*websocket.Conn, error) { return websocket.Accept(w, r, nil) }
		_ = h.CompleteWorkerShell(r.Context(), r.PathValue("attach"), "laptop", r.Header.Get("Skid-Worker-Boot-Id"), upgrade)
	})
	mux.HandleFunc("/v1/shells/{shell}/ws", func(w http.ResponseWriter, r *http.Request) {
		upgrade := func() (*websocket.Conn, error) { return websocket.Accept(w, r, nil) }
		_ = h.RelayClientShell(WithCaller(r.Context(), Caller{Actor: "human"}), r.PathValue("shell"), upgrade)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	// Separate test executables keep the production import DAG intact.
	bin := filepath.Join(t.TempDir(), "worker.test")
	build := exec.CommandContext(t.Context(), "go", "test", "-race", "-c", "-o", bin, "../worker")
	if b, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build worker: %v: %s", err, b)
	}
	proc := exec.Command(bin, "-test.run=^TestHubWorkerPeer$", "-test.v")
	proc.Env = append(os.Environ(), "SKID_PR4_TEST_HUB="+srv.URL, "SHELL=/bin/sh")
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
		s, e := h.GetSnapshot(ctx, &pb.GetSnapshotRequest{})
		return e == nil && len(s.Hosts) == 1 && s.Hosts[0].Online
	})
	dir := t.TempDir()
	req := &pb.StartSessionRequest{IdempotencyKey: "start-test", HostId: "laptop", ProfileKey: "test", Cwd: dir, InitialPrompt: "first prompt"}
	start, err := h.StartSession(ctx, req)
	if err != nil || start.GetInitialPromptDispatch() != pb.DispatchState_DISPATCH_STATE_AMBIGUOUS {
		t.Fatalf("start after disconnect = %v, %v", start, err)
	}
	for _, attempts := range []chan error{peer.events, peer.receipt} {
		select {
		case err := <-attempts:
			codeIs(t, err, pb.RefusalCode_REFUSAL_CODE_HOST_OFFLINE)
			if connect.CodeOf(err) != connect.CodeUnavailable {
				t.Fatalf("offline report returned %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("missing report during stream interruption")
		}
	}
	close(peer.reconnect)
	eventually(t, func() bool {
		sid := start.Session.SessionId
		m, err := h.st.Read(ctx).GetMessage("initial:" + sid)
		rows, e := h.GetEvents(ctx, &pb.GetEventsRequest{SessionId: sid})
		var lifecycle []bool
		for _, event := range rows.GetEvents() {
			if turn := event.GetTurnLifecycle(); turn != nil {
				lifecycle = append(lifecycle, turn.Started)
			}
		}
		return err == nil && e == nil && m.State == "acked" && slices.Equal(lifecycle, []bool{true, false})
	})
	if _, err := h.CloseSession(ctx, &pb.CloseSessionRequest{SessionId: start.Session.SessionId}); err != nil {
		t.Fatal(err)
	}
	req.IdempotencyKey = "healthy-start"
	start, err = h.StartSession(ctx, req)
	if err != nil || start.GetInitialPromptDispatch() != pb.DispatchState_DISPATCH_STATE_ACKED {
		t.Fatalf("healthy start = %v, %v", start, err)
	}
	msg := &pb.SendMessageRequest{SessionId: start.Session.SessionId, IdempotencyKey: "next", Text: "second prompt"}
	resp, err := h.SendMessage(ctx, msg)
	if err != nil || resp.Dispatch != pb.DispatchState_DISPATCH_STATE_ACKED {
		t.Fatalf("message = %v, %v", resp, err)
	}
	diff, err := h.GetDiff(ctx, &pb.GetDiffRequest{SessionId: msg.SessionId})
	if err != nil || diff.Diff == nil || diff.Diff.IsGitRepo {
		t.Fatalf("diff = %v, %v", diff, err)
	}
	shellID := uuid.Must(uuid.NewV7()).String()
	// A confirmed failed open can be retried on the same boot after repairing its cwd.
	shellDir := filepath.Join(dir, "shell")
	openReq := &pb.OpenShellRequest{ShellId: shellID, HostId: "laptop", Cwd: shellDir}
	_, err = h.OpenShell(ctx, openReq)
	if err == nil {
		t.Fatal("unexpected shell in missing directory")
	}
	if err = os.Mkdir(shellDir, 0700); err != nil {
		t.Fatal(err)
	}
	shell, err := h.OpenShell(ctx, openReq)
	if err != nil || !shell.GetShell().GetAlive() {
		t.Fatalf("open shell = %v, %v", shell, err)
	}
	deadline, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	dial := func() *websocket.Conn {
		ws, _, err := websocket.Dial(deadline, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/shells/"+shellID+"/ws", nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ws.CloseNow() })
		return ws
	}
	readMarker := func(ws *websocket.Conn) {
		var b bytes.Buffer
		for !strings.Contains(b.String(), "ring-ack-42") {
			_, p, err := ws.Read(deadline)
			if err != nil {
				t.Fatalf("pty read %q: %v", b.String(), err)
			}
			b.Write(p)
		}
	}
	first := dial()
	if err := first.Write(deadline, websocket.MessageBinary, []byte("printf 'ring-ack-%d\\n' 42\n")); err != nil {
		t.Fatal(err)
	}
	readMarker(first)
	second := dial()
	readMarker(second)
	kick, stop := context.WithTimeout(deadline, 2*time.Second)
	defer stop()
	for {
		if _, _, err := first.Read(kick); err != nil {
			break
		}
	}
	if kick.Err() != nil {
		t.Fatal("superseded viewer still connected")
	}
	if err = second.Write(deadline, websocket.MessageText, []byte(`{"cols":132,"rows":40}`)); err != nil {
		t.Fatal(err)
	}
	if err = second.Write(deadline, websocket.MessageBinary, []byte("exit\n")); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		s, e := h.GetSnapshot(ctx, &pb.GetSnapshotRequest{})
		return e == nil && len(s.Shells) == 0
	})
	_, err = h.CloseSession(ctx, &pb.CloseSessionRequest{SessionId: msg.SessionId})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		s, e := h.st.Read(ctx).GetSession(msg.SessionId)
		return e == nil && s.Phase == pb.SessionPhase_SESSION_PHASE_ENDED
	})
}
func TestQuotaBindingsAndRawWeeklyCap(t *testing.T) {
	h, ctx := newTestHub(t), human(t)
	connectHost(t, h, "a", "1")
	at := time.Now().UnixMilli()
	reading := func(id string, remaining float64) *pb.QuotaMeter {
		return &pb.QuotaMeter{Id: id, BalanceAtUnixMs: at, Balance: &pb.MeterBalance{Kind: &pb.MeterBalance_SharePercent{SharePercent: remaining}}}
	}
	report := func(host, account string, observed int64, meters ...*pb.QuotaMeter) *pb.HostQuotaReport {
		return &pb.HostQuotaReport{Provider: pb.Provider_PROVIDER_CLAUDE, ProfileKey: "work", Label: host, AccountId: account, ObservedAtUnixMs: observed, Meters: meters}
	}
	initial := report("a", "one", at, reading("fable:7d", 91), reading("7d", 18.3))
	_, err := h.ReportQuota(ctx, "a", &pb.ReportQuotaRequest{HostId: "a", WorkerBootId: "1", Reports: []*pb.HostQuotaReport{initial}})
	if err != nil {
		t.Fatal(err)
	}
	// A transient profile read produces a report batch with that profile omitted.
	if _, err = h.ReportQuota(ctx, "a", &pb.ReportQuotaRequest{HostId: "a", WorkerBootId: "1"}); err != nil {
		t.Fatal(err)
	}
	bindings, err := h.st.Read(ctx).ListQuotaBindings()
	if err != nil || len(bindings) != 1 || bindings[0].AccountId != "one" {
		t.Fatal(bindings, err)
	}
	// The old binding is on disk, while the host has yet to reconnect.
	err = h.st.WriteTx(ctx, func(tx *store.Tx) (func(), error) {
		return nil, tx.UpsertQuotaBinding("b", report("b", "two", at-25*time.Hour.Milliseconds()))
	})
	if err != nil {
		t.Fatal(err)
	}
	get := func() *pb.ProfileQuota {
		t.Helper()
		r, err := h.GetQuota(ctx, &pb.GetQuotaRequest{})
		if err != nil || len(r.GetQuotas()) != 1 {
			t.Fatalf("quota = %v, %v", r, err)
		}
		return r.Quotas[0]
	}
	q := get()
	if q.State != pb.QuotaState_QUOTA_STATE_READY || q.TightestId != "7d" || q.ManageUrl != "https://claude.ai/settings/usage" || len(q.Meters) != 2 || q.Meters[0].Id != "7d" || q.Meters[1].GetUsablePercent() != 37 {
		t.Fatalf("merged meters = %v", q)
	}
	// A later report updates only the primary window. Fable's raw balance stays
	// unchanged, but its cap must follow the newly merged primary balance.
	weekly := reading("7d", 12.6)
	weekly.BalanceAtUnixMs++
	_, err = h.ReportQuota(ctx, "a", &pb.ReportQuotaRequest{HostId: "a", WorkerBootId: "1", Reports: []*pb.HostQuotaReport{report("a", "one", at+1, weekly)}})
	if err != nil {
		t.Fatal(err)
	}
	if got := get().Meters[1].GetUsablePercent(); got != 25 {
		t.Fatalf("stale usable percent %d", got)
	}
	connectHost(t, h, "b", "1")
	q = get()
	if q.State != pb.QuotaState_QUOTA_STATE_ACCOUNT_CONFLICT || len(q.ConflictHosts) != 2 || q.ConflictHosts[0] != "a" || q.ConflictHosts[1] != "b" || len(q.Meters) != 0 {
		t.Fatalf("conflict = %v", q)
	}
	b := report("b", "one", at+2)
	b.Provider = pb.Provider_PROVIDER_CODEX
	if _, err := h.ReportQuota(ctx, "b", &pb.ReportQuotaRequest{HostId: "b", WorkerBootId: "1", Reports: []*pb.HostQuotaReport{b}}); err != nil {
		t.Fatal(err)
	}
	if q := get(); q.State != pb.QuotaState_QUOTA_STATE_ACCOUNT_CONFLICT {
		t.Fatal("same id across different providers", q)
	}
	for input, want := range map[float64]uint32{0: 0, .01: 1, 15.5: 16, 99.99: 99, 100: 100} {
		if got := DisplayPercent(input); got != want {
			t.Fatalf("display(%g) = %d, want %d", input, got, want)
		}
	}
}

func TestShellOpenClaimAndEarlyExit(t *testing.T) {
	h, ctx := newTestHub(t), human(t)
	commands := connectHost(t, h, "a", "1")
	const id = "01937a10-a000-7111-8111-123456789abc"
	req := &pb.OpenShellRequest{ShellId: id, HostId: "a", Cwd: "/", Rows: 9999}
	type result struct {
		s   *pb.Shell
		err error
	}
	done := make(chan result, 2)
	open := func(ctx context.Context) { r, err := h.OpenShell(ctx, req); done <- result{r.GetShell(), err} }
	go open(ctx)
	cmd := next(t, commands)
	if c := cmd.GetOpenShell(); cmd.CommandId != "shell-open:"+id || c.GetShellId() != id || c.Cols != 80 || c.Rows != 500 {
		t.Fatal(cmd)
	}
	duplicate := &waitingContext{Context: ctx, waiting: make(chan struct{})}
	go open(duplicate)
	<-duplicate.waiting
	_, err := h.OpenShell(ctx, &pb.OpenShellRequest{ShellId: id, HostId: "offline", Cwd: "/", Rows: 9999})
	codeIs(t, err, pb.RefusalCode_REFUSAL_CODE_IDEMPOTENCY_CONFLICT)
	if _, err := h.ReportEvents(ctx, "a", &pb.ReportEventsRequest{HostId: "a", WorkerBootId: "1", ExitedShellIds: []string{id}}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.ReportCommandResult(ctx, "a", &pb.ReportCommandResultRequest{HostId: "a", WorkerBootId: "1", CommandId: cmd.CommandId, Dispatch: pb.DispatchState_DISPATCH_STATE_ACKED}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		select {
		case got := <-done:
			if got.err != nil || got.s.GetShellId() != id || got.s.GetAlive() {
				t.Fatalf("open = %v, %v", got.s, got.err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("matching opens did not share the worker receipt")
		}
	}
	select {
	case extra := <-commands:
		t.Fatalf("extra command: %v", extra)
	default:
	}
	ss, err := h.GetSnapshot(ctx, &pb.GetSnapshotRequest{})
	if err != nil || len(ss.GetShells()) != 0 {
		t.Fatalf("snapshot after exit: %v, %v", ss, err)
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
	if _, e := p.ReportCommandResult(p.t.Context(), p.id, r); e != nil {
		p.t.Fatal(e)
	}
}
func (p testPeer) event(e *pb.SessionEvent) {
	p.t.Helper()
	e.TsUnixMs = time.Now().UnixMilli()
	r, err := p.ReportEvents(p.t.Context(), p.id, &pb.ReportEventsRequest{HostId: p.id, WorkerBootId: p.boot, Events: []*pb.SessionEvent{e}})
	if err != nil || len(r.GetFencedSessionIds()) > 0 {
		p.t.Fatalf("unexpected fence %v, %v", r, err)
	}
}
func (p testPeer) start(ctx context.Context, key string) (string, context.Context) {
	p.t.Helper()
	done := make(chan error, 1)
	go func() {
		_, e := p.StartSession(ctx, &pb.StartSessionRequest{HostId: p.id, ProfileKey: "test", IdempotencyKey: key, Cwd: "/"})
		done <- e
	}()
	c := next(p.t, p.commands)
	run := c.GetStartRun()
	if run == nil || len(run.CallerToken) != 64 {
		p.t.Fatal(c)
	}
	token, e := p.ResolveSessionToken(ctx, run.CallerToken)
	if e != nil || token.SessionID != run.SessionId || token.Actor != "session" {
		p.t.Fatal(token, e)
	}
	p.result(&pb.ReportCommandResultRequest{CommandId: c.CommandId, Dispatch: pb.DispatchState_DISPATCH_STATE_ACKED,
		Result: &pb.ReportCommandResultRequest_RunStarted{RunStarted: &pb.LiveSessionWitness{SessionId: run.SessionId, Pid: 72}}})
	if e = <-done; e != nil {
		p.t.Fatal(e)
	}
	return run.SessionId, WithCaller(ctx, Caller{Actor: "session", SessionID: run.SessionId})
}
func TestScopedClaimAndDeferredReport(t *testing.T) {
	h := newTestHub(t)
	ch, drop := registerHost(t, h, "a", "1")
	p := testPeer{h, t, ch, "a", "1"}
	ctx := human(t)
	root, rootCtx := p.start(ctx, "root")
	child, childCtx := p.start(rootCtx, "child")
	if s, e := h.st.Read(ctx).GetSession(child); e != nil || s.ParentId != root {
		t.Fatal(s, e)
	}
	_, e := h.CancelTurn(childCtx, &pb.CancelTurnRequest{SessionId: root})
	codeIs(t, e, pb.RefusalCode_REFUSAL_CODE_PERMISSION_DENIED)
	_, e = h.CloseSession(rootCtx, &pb.CloseSessionRequest{SessionId: root, IncludeChildren: true})
	codeIs(t, e, pb.RefusalCode_REFUSAL_CODE_PERMISSION_DENIED)
	_, e = h.StartSession(rootCtx, &pb.StartSessionRequest{ParentId: child, IdempotencyKey: "bad-parent"})
	codeIs(t, e, pb.RefusalCode_REFUSAL_CODE_PERMISSION_DENIED)
	_, e = h.CloseShell(rootCtx, &pb.CloseShellRequest{})
	codeIs(t, e, pb.RefusalCode_REFUSAL_CODE_PERMISSION_DENIED)
	i := &pb.Interaction{SessionId: root, ProviderRequestId: "q", IsBlocking: true, CreatedAtUnixMs: time.Now().UnixMilli(), Kind: &pb.Interaction_Question{Question: &pb.QuestionPrompt{}}}
	p.event(&pb.SessionEvent{SessionId: root, WorkerSeq: 1, Payload: &pb.SessionEvent_InteractionOpened{InteractionOpened: i}})
	p.event(&pb.SessionEvent{SessionId: child, WorkerSeq: 1, Payload: &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{Exit: &pb.ExitDisposition{Kind: &pb.ExitDisposition_Code{}}}}})
	m, e := h.st.Read(ctx).GetMessage("child:" + child)
	if e != nil || m.State != "queued" || m.To != root {
		t.Fatal(m, e)
	}
	type answerResult struct {
		state pb.DispatchState
		err   error
	}
	done := make(chan answerResult, 2)
	answer := &pb.InteractionAnswer{Kind: &pb.InteractionAnswer_QuestionAnswers{QuestionAnswers: &pb.QuestionAnswerMap{}}}
	for _, key := range []string{"first", "second"} {
		go func() {
			r, e := h.AnswerInteraction(ctx, &pb.AnswerInteractionRequest{SessionId: root, IdempotencyKey: key, ProviderRequestId: "q", Answer: answer})
			done <- answerResult{r.GetDispatch(), e}
		}()
	}
	cmd := next(t, ch)
	if cmd.GetAnswerInteraction() == nil {
		t.Fatal(cmd)
	}
	rejected := <-done
	codeIs(t, rejected.err, pb.RefusalCode_REFUSAL_CODE_INTERACTION_NOT_PENDING)
	key := strings.TrimPrefix(cmd.CommandId, "ans:")
	claim, e := h.st.Read(ctx).GetInteractionByAnswerKey(key)
	if e != nil || claim.Disposition != "pending" || claim.DispatchState != "dispatched" {
		t.Fatal(claim, e)
	}
	p.result(&pb.ReportCommandResultRequest{CommandId: cmd.CommandId, Dispatch: pb.DispatchState_DISPATCH_STATE_ACKED})
	if accepted := <-done; accepted.err != nil || accepted.state != pb.DispatchState_DISPATCH_STATE_ACKED {
		t.Fatal(accepted)
	}
	if c := next(t, ch); c.GetSendInput().GetMessageKey() != m.Key {
		t.Fatal(c)
	}
	drop()
	replayed, e := h.AnswerInteraction(ctx, &pb.AnswerInteractionRequest{SessionId: root, IdempotencyKey: key, ProviderRequestId: "q", Answer: answer})
	if e != nil || replayed.GetDispatch() != pb.DispatchState_DISPATCH_STATE_ACKED {
		t.Fatal(replayed, e)
	}
	_, e = h.GetSnapshot(childCtx, &pb.GetSnapshotRequest{})
	codeIs(t, e, pb.RefusalCode_REFUSAL_CODE_PERMISSION_DENIED)
	events, e := h.GetEvents(ctx, &pb.GetEventsRequest{SessionId: root})
	if e != nil || !slices.ContainsFunc(events.Events, func(v *pb.SessionEvent) bool {
		return v.GetInteractionResolved().GetDisposition() == pb.InteractionDisposition_INTERACTION_DISPOSITION_ANSWERED
	}) {
		t.Fatal(events, e)
	}
}
func TestReconnectFencesAndSettles(t *testing.T) {
	h, ctx := newTestHub(t), human(t)
	ch, drop := registerHost(t, h, "a", "1")
	p := testPeer{h, t, ch, "a", "1"}
	missing, _ := p.start(ctx, "missing")
	cut, _ := p.start(ctx, "cut")
	live, _ := p.start(ctx, "live")
	pending := make(chan pb.DispatchState, 1)
	msg := &pb.SendMessageRequest{SessionId: live, IdempotencyKey: "lost", Text: "sound?"}
	go func() { r, _ := h.SendMessage(ctx, msg); pending <- r.GetDispatch() }()
	if v := next(t, ch); v.CommandId != "msg:lost" {
		t.Fatal(v)
	}
	drop()
	if state := <-pending; state != pb.DispatchState_DISPATCH_STATE_AMBIGUOUS {
		t.Fatal(state)
	}
	for _, id := range []string{cut, live} {
		if _, e := h.CloseSession(ctx, &pb.CloseSessionRequest{SessionId: id}); e != nil {
			t.Fatal(e)
		}
	}
	if r, e := h.SendMessage(ctx, msg); e != nil || r.Dispatch != pb.DispatchState_DISPATCH_STATE_AMBIGUOUS {
		t.Fatal(r, e)
	}
	start, e := h.StartSession(ctx, &pb.StartSessionRequest{HostId: "a", ProfileKey: "test", IdempotencyKey: "missing", Cwd: "/"})
	if e != nil || start.GetSession().GetSessionId() != missing {
		t.Fatal(start, e)
	}
	p.commands, p.boot = connectHost(t, h, "a", "2", live, "unregistered"), "2"
	ids := []string{next(t, p.commands).GetStopSession().GetSessionId(), next(t, p.commands).GetStopSession().GetSessionId()}
	if !slices.Contains(ids, live) || !slices.Contains(ids, "unregistered") {
		t.Fatal(ids)
	}
	for id, want := range map[string]pb.SessionPhase{missing: pb.SessionPhase_SESSION_PHASE_FAILED, cut: pb.SessionPhase_SESSION_PHASE_ENDED, live: pb.SessionPhase_SESSION_PHASE_CLOSING} {
		s, e := h.st.Read(ctx).GetSession(id)
		if e != nil || s.Phase != want {
			t.Fatal(s, e)
		}
	}
	newStart := &pb.StartSessionRequest{HostId: "a", ProfileKey: "test", IdempotencyKey: "blocked", Cwd: "/"}
	for _, id := range ids {
		_, e = h.StartSession(ctx, newStart)
		codeIs(t, e, pb.RefusalCode_REFUSAL_CODE_HOST_OFFLINE)
		p.result(&pb.ReportCommandResultRequest{CommandId: "stop:" + id, Dispatch: pb.DispatchState_DISPATCH_STATE_ACKED})
	}
	p.start(ctx, "blocked")

	_, e = h.ReportEvents(ctx, "a", &pb.ReportEventsRequest{HostId: "a", WorkerBootId: "1"})
	codeIs(t, e, pb.RefusalCode_REFUSAL_CODE_PERMISSION_DENIED)
	_, e = h.ReportQuota(ctx, "b", &pb.ReportQuotaRequest{HostId: "a", WorkerBootId: "2"})
	codeIs(t, e, pb.RefusalCode_REFUSAL_CODE_PERMISSION_DENIED)
	_, e = h.ReportCommandResult(ctx, "a", &pb.ReportCommandResultRequest{HostId: "a", WorkerBootId: "1", CommandId: "msg:lost"})
	codeIs(t, e, pb.RefusalCode_REFUSAL_CODE_PERMISSION_DENIED)
	e = h.OpenCommandStream(ctx, "a", &pb.OpenCommandStreamRequest{HostId: "a", WorkerBootId: "0"}, nil)
	codeIs(t, e, pb.RefusalCode_REFUSAL_CODE_PERMISSION_DENIED)
}
func TestReconnectDuringStartRequiresPositivePID(t *testing.T) {
	h, ctx := newTestHub(t), human(t)
	commands := connectHost(t, h, "a", "1")
	started := make(chan error, 1)
	go func() {
		_, err := h.StartSession(ctx, &pb.StartSessionRequest{IdempotencyKey: "inflight", HostId: "a", ProfileKey: "test", Cwd: "/"})
		started <- err
	}()
	cmd := next(t, commands)
	id := cmd.GetStartRun().GetSessionId()
	witness := &pb.LiveSessionWitness{SessionId: id}
	_, _ = registerWorker(t, h, &pb.OpenCommandStreamRequest{HostId: "a", WorkerBootId: "1", LiveSessions: []*pb.LiveSessionWitness{witness}})
	assertStarting := func() {
		t.Helper()
		h.mu.Lock()
		pending := h.waiters[cmd.CommandId] != nil
		h.mu.Unlock()
		if !pending {
			t.Fatal("start receipt completed before provider had a pid")
		}
		s, err := h.st.Read(ctx).GetSession(id)
		if err != nil || s.GetPhase() != pb.SessionPhase_SESSION_PHASE_STARTING {
			t.Fatalf("unconfirmed start = %v, %v", s, err)
		}
	}
	assertStarting()
	receipt := &pb.ReportCommandResultRequest{HostId: "a", WorkerBootId: "1", CommandId: cmd.CommandId, Dispatch: pb.DispatchState_DISPATCH_STATE_ACKED,
		Result: &pb.ReportCommandResultRequest_RunStarted{RunStarted: &pb.LiveSessionWitness{SessionId: id}}}
	_, err := h.ReportCommandResult(ctx, "a", receipt)
	codeIs(t, err, pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT)
	assertStarting()
	receipt.GetRunStarted().Pid = 72
	if _, err = h.ReportCommandResult(ctx, "a", receipt); err != nil {
		t.Fatal(err)
	}
	select {
	case err = <-started:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("valid start receipt did not release caller")
	}
	s, err := h.st.Read(ctx).GetSession(id)
	if err != nil || s.GetPhase() != pb.SessionPhase_SESSION_PHASE_IDLE {
		t.Fatal(s, err)
	}
}

func TestLateStartAfterMissingWitnessIsStopped(t *testing.T) {
	h, ctx := newTestHub(t), human(t)
	p := testPeer{h, t, connectHost(t, h, "a", "1"), "a", "1"}
	attempt := make(chan error, 1)
	go func() {
		_, err := h.StartSession(ctx, &pb.StartSessionRequest{HostId: p.id, ProfileKey: "test", IdempotencyKey: "late", Cwd: "/"})
		attempt <- err
	}()
	cmd := next(t, p.commands)
	id := cmd.GetStartRun().GetSessionId()
	p.commands = connectHost(t, h, "a", "1") // The worker hasn't acquired a handle yet.
	if err := <-attempt; err == nil {
		t.Fatal("missing run completed start")
	}
	p.result(&pb.ReportCommandResultRequest{CommandId: cmd.CommandId, Dispatch: pb.DispatchState_DISPATCH_STATE_ACKED,
		Result: &pb.ReportCommandResultRequest_RunStarted{RunStarted: &pb.LiveSessionWitness{SessionId: id, Pid: 17}}})
	if stop := next(t, p.commands); stop.GetStopSession().GetSessionId() != id {
		t.Fatal(stop)
	}
	s, err := h.st.Read(ctx).GetSession(id)
	if err != nil || s.Phase != pb.SessionPhase_SESSION_PHASE_FAILED {
		t.Fatal(s, err)
	}
	p.result(&pb.ReportCommandResultRequest{CommandId: "stop:" + id, Dispatch: pb.DispatchState_DISPATCH_STATE_ACKED})
	p.start(ctx, "next")
}
func TestFailedReplacementKeepsOldStream(t *testing.T) {
	h, ctx := newTestHub(t), human(t)
	p := testPeer{h, t, connectHost(t, h, "a", "1"), "a", "1"}
	id, _ := p.start(ctx, "original")
	// Omitting this run makes reconciliation attempt a conflicting child report.
	err := h.st.WriteTx(ctx, func(tx *store.Tx) (func(), error) {
		_, _, err := tx.EnqueueMessage(store.Message{Key: "child:" + id, From: id, Kind: "child_report", Text: "existing report", PayloadSHA256: digest([]byte("existing report"))})
		return nil, err
	})
	if err != nil {
		t.Fatal(err)
	}
	err = h.OpenCommandStream(ctx, "a", &pb.OpenCommandStreamRequest{HostId: "a", WorkerBootId: "2"}, func(*pb.OpenCommandStreamResponse) error {
		t.Fatal("replacement stream opened after failed reconcile")
		return nil
	})
	codeIs(t, err, pb.RefusalCode_REFUSAL_CODE_IDEMPOTENCY_CONFLICT)
	p.start(ctx, "still-on-original")
}

func TestClosingRunExitUnblocksStarts(t *testing.T) {
	h, ctx := newTestHub(t), human(t)
	commands, drop := registerHost(t, h, "a", "1")
	p := testPeer{h, t, commands, "a", "1"}
	id, _ := p.start(ctx, "first")
	drop()
	if _, err := h.CloseSession(ctx, &pb.CloseSessionRequest{SessionId: id}); err != nil {
		t.Fatal(err)
	}
	p.commands = connectHost(t, h, "a", "1", id)
	if cmd := next(t, p.commands); cmd.GetStopSession().GetSessionId() != id {
		t.Fatal(cmd)
	}
	connectHost(t, h, "b", "1")
	_, otherErr := h.ReportCommandResult(ctx, "b", &pb.ReportCommandResultRequest{HostId: "b", WorkerBootId: "1", CommandId: "stop:" + id, Dispatch: pb.DispatchState_DISPATCH_STATE_ACKED})
	codeIs(t, otherErr, pb.RefusalCode_REFUSAL_CODE_PERMISSION_DENIED)
	req := &pb.StartSessionRequest{HostId: "a", ProfileKey: "test", IdempotencyKey: "second", Cwd: "/"}
	_, err := h.StartSession(ctx, req)
	codeIs(t, err, pb.RefusalCode_REFUSAL_CODE_HOST_OFFLINE)
	p.event(&pb.SessionEvent{SessionId: id, WorkerSeq: 1, Payload: &pb.SessionEvent_SessionExited{
		SessionExited: &pb.SessionExitedEvent{Exit: &pb.ExitDisposition{Kind: &pb.ExitDisposition_Code{}}},
	}})
	second, _ := p.start(ctx, "second")

	// A later inventory can still contain the terminal run. Its final stop
	// receipt releases this new cleanup entry even when the worker reports failure.
	p.commands = connectHost(t, h, "a", "1", id, second)
	cmd := next(t, p.commands)
	if cmd.GetStopSession().GetSessionId() != id {
		t.Fatal(cmd)
	}
	p.result(&pb.ReportCommandResultRequest{CommandId: cmd.CommandId, Dispatch: pb.DispatchState_DISPATCH_STATE_FAILED})
	p.start(ctx, "third")
}

func TestSubscriberOverflow(t *testing.T) {
	h, ctx := newTestHub(t), human(t)
	p := testPeer{h, t, connectHost(t, h, "a", "1"), "a", "1"}
	id, _ := p.start(ctx, "stream")
	paused, resume := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		latest := int64(0)
		resync := false
		err := h.SubscribeEvents(ctx, &pb.SubscribeEventsRequest{}, func(u *update) error {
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

func TestWorkerShellGrantIsBoundAndSingleUse(t *testing.T) {
	h := newTestHub(t)
	commands := connectHost(t, h, "a", "1")
	h.mu.Lock()
	h.replaceShells("a", []*pb.Shell{{ShellId: "shell", Alive: true}})
	h.mu.Unlock()
	refused := make(chan error, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrade := func() (*websocket.Conn, error) { return websocket.Accept(w, r, nil) }
		if r.URL.Path == "/viewer" {
			_ = h.RelayClientShell(WithCaller(r.Context(), Caller{Actor: "human"}), "shell", upgrade)
			return
		}
		q := r.URL.Query()
		if e := h.CompleteWorkerShell(r.Context(), q.Get("token"), q.Get("host"), q.Get("boot"), upgrade); e != nil && q.Has("refused") {
			http.Error(w, e.Error(), http.StatusForbidden)
			refused <- e
		}
	}))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	dial := func(path string) *websocket.Conn {
		t.Helper()
		ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ws.CloseNow() })
		return ws
	}
	client := dial("/viewer")
	grant := next(t, commands).GetAttachShell().GetAttachId()
	if len(grant) != 32 {
		t.Fatalf("attach id = %q", grant)
	}
	try := func(params string) {
		t.Helper()
		path := "/worker?token=" + grant + "&refused&" + params
		ws, res, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+path, nil)
		if err == nil {
			_ = ws.CloseNow()
			t.Fatal("invalid grant upgraded")
		}
		if res == nil || res.StatusCode != http.StatusForbidden {
			t.Fatalf("invalid grant returned %v, %v", res, err)
		}
		select {
		case e := <-refused:
			codeIs(t, e, pb.RefusalCode_REFUSAL_CODE_PERMISSION_DENIED)
		case <-ctx.Done():
			t.Fatal("worker attach was not refused")
		}
	}
	try("host=b&boot=1")
	try("host=a&boot=old")
	worker := dial("/worker?token=" + grant + "&host=a&boot=1")
	if err := worker.Write(ctx, websocket.MessageBinary, []byte("live")); err != nil {
		t.Fatal(err)
	}
	if kind, p, err := client.Read(ctx); err != nil || kind != websocket.MessageBinary || string(p) != "live" {
		t.Fatalf("first attach = %v, %q, %v", kind, p, err)
	}
	try("host=a&boot=1")
}

func TestLateStartDispatchesAttachmentOnlyPromptOnce(t *testing.T) {
	h, ctx := newTestHub(t), human(t)
	ch := connectHost(t, h, "a", "1")
	p := testPeer{h, t, ch, "a", "1"}
	startCtx, cancel := context.WithCancel(ctx)
	req := &pb.StartSessionRequest{IdempotencyKey: "slow", HostId: "a", ProfileKey: "test", Cwd: "/", Attachments: []*pb.AttachmentUpload{{Filename: "only.txt", Data: []byte("payload")}}}
	attempt := make(chan error, 1)
	go func() { _, err := h.StartSession(startCtx, req); attempt <- err }()
	run := next(t, ch)
	cancel()
	if err := <-attempt; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	id := run.GetStartRun().GetSessionId()
	result := &pb.ReportCommandResultRequest{CommandId: run.CommandId, Dispatch: pb.DispatchState_DISPATCH_STATE_ACKED,
		Result: &pb.ReportCommandResultRequest_RunStarted{RunStarted: &pb.LiveSessionWitness{SessionId: id, Pid: 9}}}
	p.result(result)
	prompt := next(t, ch)
	if len(prompt.GetSendInput().GetAttachments()) != 1 || string(prompt.GetSendInput().Attachments[0].Data) != "payload" {
		t.Fatal(prompt)
	}
	p.result(&pb.ReportCommandResultRequest{CommandId: prompt.CommandId, Dispatch: pb.DispatchState_DISPATCH_STATE_ACKED})
	p.result(result)
	retry, err := h.StartSession(ctx, req)
	if err != nil || retry.InitialPromptDispatch != pb.DispatchState_DISPATCH_STATE_ACKED || retry.Session.SessionId != id {
		t.Fatal(retry, err)
	}
	for _, prefix := range []string{"initial:", "child:"} {
		_, err := h.SendMessage(ctx, &pb.SendMessageRequest{SessionId: id, IdempotencyKey: prefix + id, Text: "client-selected key"})
		codeIs(t, err, pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT)
	}
	p.event(&pb.SessionEvent{SessionId: id, WorkerSeq: 1, Payload: &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{Exit: &pb.ExitDisposition{Kind: &pb.ExitDisposition_Code{}}}}})

	select {
	case cmd := <-ch:
		t.Fatalf("extra command %v", cmd)
	default:
	}
}

func TestCodexCancelPermissionAwaitsItsReceipt(t *testing.T) {
	h, ctx := newTestHub(t), human(t)
	p := testPeer{h, t, connectHost(t, h, "a", "1"), "a", "1"}
	id, _ := p.start(ctx, "start")
	permission := &pb.PermissionPrompt{Options: []*pb.PermissionOption{{OptionId: "cancel", OptionKind: pb.PermissionOptionKind_PERMISSION_OPTION_KIND_REJECT_ONCE}}}
	i := &pb.Interaction{SessionId: id, ProviderRequestId: "approval", IsBlocking: true, Kind: &pb.Interaction_Permission{Permission: permission}}
	p.event(&pb.SessionEvent{SessionId: id, WorkerSeq: 1, Payload: &pb.SessionEvent_InteractionOpened{InteractionOpened: i}})
	done := make(chan error, 1)
	go func() {
		answer := &pb.InteractionAnswer{Kind: &pb.InteractionAnswer_PermissionOptionId{PermissionOptionId: "cancel"}}
		_, err := h.AnswerInteraction(ctx, &pb.AnswerInteractionRequest{IdempotencyKey: "cancel-option", SessionId: id, ProviderRequestId: i.ProviderRequestId, Answer: answer})
		done <- err
	}()
	command := next(t, p.commands)
	cancelled := &pb.InteractionResolvedEvent{ProviderRequestId: i.ProviderRequestId, Disposition: pb.InteractionDisposition_INTERACTION_DISPOSITION_CANCELLED}
	p.event(&pb.SessionEvent{SessionId: id, WorkerSeq: 2, Payload: &pb.SessionEvent_InteractionResolved{InteractionResolved: cancelled}})
	state, err := h.st.Read(ctx).GetInteractionByAnswerKey("cancel-option")
	if err != nil || state.Disposition != "pending" {
		t.Fatal(state, err)
	}
	p.result(&pb.ReportCommandResultRequest{CommandId: command.CommandId, Dispatch: pb.DispatchState_DISPATCH_STATE_ACKED})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	state, err = h.st.Read(ctx).GetInteractionByAnswerKey("cancel-option")
	if err != nil || state.Disposition != "cancelled" || state.DispatchState != "acked" {
		t.Fatal(state, err)
	}
}

func TestReplayToLiveWatermark(t *testing.T) {
	h, ctx := newTestHub(t), human(t)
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
		done <- h.SubscribeEvents(ctx, &pb.SubscribeEventsRequest{SessionId: id}, func(v *update) error {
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
	rows, e := h.GetEvents(human(t), &pb.GetEventsRequest{SessionId: id})
	if e != nil || len(rows.Events) != len(seqs) {
		t.Fatal(rows, e)
	}
	for i, row := range rows.Events {
		if row.Seq != seqs[i] {
			t.Fatal("out-of-order or duplicate update", seqs, rows)
		}
	}
	last := seqs[len(seqs)-1]
	read, e := h.MarkRead(human(t), &pb.MarkReadRequest{SessionId: id, ThroughSeq: last + 999})
	if e != nil || read.ReadSeq != last {
		t.Fatal(read, e)
	}
}

func TestWriterCollisionRollsBackEvent(t *testing.T) {
	h, ctx := newTestHub(t), human(t)
	p := testPeer{h, t, connectHost(t, h, "a", "1"), "a", "1"}
	owner, _ := p.start(ctx, "owner")
	contender, _ := p.start(ctx, "contender")
	bind := func(id string) *pb.SessionEvent {
		return &pb.SessionEvent{SessionId: id, WorkerSeq: 1, Payload: &pb.SessionEvent_NativeIdBound{NativeIdBound: &pb.NativeIdBoundEvent{NativeId: "shared"}}}
	}
	p.event(bind(owner))
	fenced, e := h.ReportEvents(ctx, "a", &pb.ReportEventsRequest{HostId: "a", WorkerBootId: "1", Events: []*pb.SessionEvent{bind(contender)}})
	if e != nil || !slices.Equal(fenced.GetFencedSessionIds(), []string{contender}) {
		t.Fatal(fenced, e)
	}
	rows, e := h.GetEvents(ctx, &pb.GetEventsRequest{SessionId: contender})
	if e != nil || len(rows.Events) != 0 {
		t.Fatal(rows, e)
	}
	_, e = h.StartSession(ctx, &pb.StartSessionRequest{HostId: "a", ProfileKey: "test", IdempotencyKey: "resume", ResumeNativeId: "shared", Cwd: "/"})
	codeIs(t, e, pb.RefusalCode_REFUSAL_CODE_WRITER_IN_USE)
}

func TestAnswerReceiptAfterHubRestart(t *testing.T) {
	h, ctx := newTestHub(t), human(t)
	commands, drop := registerHost(t, h, "a", "1")
	p := testPeer{h, t, commands, "a", "1"}
	id, parent := p.start(ctx, "start")
	child, _ := p.start(parent, "child")
	i := &pb.Interaction{SessionId: id, ProviderRequestId: "q", IsBlocking: true, Kind: &pb.Interaction_Question{Question: &pb.QuestionPrompt{}}}
	p.event(&pb.SessionEvent{SessionId: id, WorkerSeq: 1, Payload: &pb.SessionEvent_InteractionOpened{InteractionOpened: i}})
	p.event(&pb.SessionEvent{SessionId: child, WorkerSeq: 1, Payload: &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{Exit: &pb.ExitDisposition{Kind: &pb.ExitDisposition_Unknown{Unknown: true}}}}})
	req := &pb.AnswerInteractionRequest{SessionId: id, ProviderRequestId: "q", IdempotencyKey: "answer", Answer: &pb.InteractionAnswer{Kind: &pb.InteractionAnswer_QuestionAnswers{QuestionAnswers: &pb.QuestionAnswerMap{}}}}
	done := make(chan error, 1)
	go func() { _, err := h.AnswerInteraction(ctx, req); done <- err }()
	cmd := next(t, commands)
	drop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	restarted, err := New(h.st)
	if err != nil {
		t.Fatal(err)
	}
	err = restarted.OpenCommandStream(ctx, "a", &pb.OpenCommandStreamRequest{HostId: "a", WorkerBootId: "0"}, nil)
	codeIs(t, err, pb.RefusalCode_REFUSAL_CODE_PERMISSION_DENIED)
	p.Hub = restarted
	p.commands = connectHost(t, restarted, "a", "1", id)
	p.result(&pb.ReportCommandResultRequest{CommandId: cmd.CommandId, Dispatch: pb.DispatchState_DISPATCH_STATE_ACKED})
	state, err := restarted.st.Read(ctx).GetInteractionByAnswerKey("answer")
	if err != nil || state.Disposition != "answered" || state.DispatchState != "acked" {
		t.Fatal(state, err)
	}
	report := next(t, p.commands).GetSendInput()
	if report.GetMessageKey() != "child:"+child {
		t.Fatal(report)
	}
	r, err := restarted.AnswerInteraction(ctx, req)
	if err != nil || r.Dispatch != pb.DispatchState_DISPATCH_STATE_ACKED {
		t.Fatal(r, err)
	}
	select {
	case cmd := <-p.commands:
		t.Fatal("resent acknowledged answer", cmd)
	default:
	}
}

func TestStopReceiptAfterWorkerSeqOne(t *testing.T) {
	h, ctx := newTestHub(t), human(t)
	p := testPeer{h, t, connectHost(t, h, "a", "1"), "a", "1"}
	id, _ := p.start(ctx, "first")
	p.event(&pb.SessionEvent{SessionId: id, WorkerSeq: 1, Payload: &pb.SessionEvent_NativeIdBound{NativeIdBound: &pb.NativeIdBoundEvent{NativeId: "thread"}}})
	if _, err := h.CloseSession(ctx, &pb.CloseSessionRequest{SessionId: id}); err != nil {
		t.Fatal(err)
	}
	cmd := next(t, p.commands)
	if cmd.GetStopSession().GetSessionId() != id {
		t.Fatal(cmd)
	}
	// The run is already gone. The worker has no further sequenced exit to send.
	p.result(&pb.ReportCommandResultRequest{CommandId: cmd.CommandId, Dispatch: pb.DispatchState_DISPATCH_STATE_ACKED})
	s, err := h.st.Read(ctx).GetSession(id)
	if err != nil || s.GetPhase() != pb.SessionPhase_SESSION_PHASE_ENDED || !s.GetExit().GetUnknown() {
		t.Fatal(s, err)
	}
}

func TestPartialWhileWriterBusy(t *testing.T) {
	h, ctx := newTestHub(t), human(t)
	p := testPeer{h, t, connectHost(t, h, "a", "1"), "a", "1"}
	id, _ := p.start(ctx, "run")
	busy, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- h.st.WriteTx(ctx, func(*store.Tx) (func(), error) { close(busy); <-release; return nil, nil })
	}()
	<-busy
	defer func() {
		close(release)
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	bounded, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		e := &pb.SessionEvent{SessionId: id, Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Partial: true, Text: "delta"}}}
		r, err := h.ReportEvents(bounded, "a", &pb.ReportEventsRequest{HostId: "a", WorkerBootId: "1", Events: []*pb.SessionEvent{e}})
		if err == nil && len(r.FencedSessionIds) > 0 {
			err = errors.New("live run fenced")
		}
		result <- err
	}()
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-bounded.Done():
		t.Fatal("partial blocked on writer")
	}
}
