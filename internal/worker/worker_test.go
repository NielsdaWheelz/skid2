package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect"
	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	"github.com/NielsdaWheelz/skid2/gen/skid/v1/skidv1connect"
	"github.com/NielsdaWheelz/skid2/internal/driver"
	"github.com/coder/websocket"
	"github.com/creack/pty"
)

type fakeHandle struct {
	id     string
	seq    int64
	events chan *pb.SessionEvent
	done   chan struct{}
}

func (h *fakeHandle) SessionID() string               { return h.id }
func (h *fakeHandle) PID() int                        { return os.Getpid() }
func (h *fakeHandle) Events() <-chan *pb.SessionEvent { return h.events }
func (h *fakeHandle) Done() <-chan struct{}           { return h.done }
func (h *fakeHandle) Stderr() string                  { return "" }
func (h *fakeHandle) emit(e *pb.SessionEvent) {
	h.seq++
	e.WorkerSeq, e.TsUnixMs, e.SessionId = h.seq, time.Now().UnixMilli(), h.id
	h.events <- e
}

type fakeProvider struct {
	sent chan driver.TurnInput
}

func (p fakeProvider) Start(_ context.Context, c driver.StartConfig) (driver.RunHandle, error) {
	return &fakeHandle{id: c.SessionID, events: make(chan *pb.SessionEvent, 16), done: make(chan struct{})}, nil
}
func (p fakeProvider) Resume(ctx context.Context, c driver.ResumeConfig) (driver.RunHandle, error) {
	return p.Start(ctx, driver.StartConfig(c))
}
func (p fakeProvider) Cancel(context.Context, driver.RunHandle, string) error { return nil }
func (p fakeProvider) SendTurn(_ context.Context, handle driver.RunHandle, msg driver.TurnInput) (string, error) {
	if p.sent != nil {
		p.sent <- msg
	}
	h := handle.(*fakeHandle)
	for _, started := range []bool{true, false} {
		h.emit(&pb.SessionEvent{TurnId: "turn", Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{Started: started}}})
	}
	return "turn", nil
}
func (p fakeProvider) ReadQuota(_ context.Context, profile driver.Profile) (*pb.HostQuotaReport, error) {
	return &pb.HostQuotaReport{ProfileKey: profile.Key, Provider: profile.Provider, AccountId: strings.Repeat("a", 64), ObservedAtUnixMs: time.Now().UnixMilli()}, nil
}
func (p fakeProvider) Close(_ context.Context, handle driver.RunHandle) error {
	h := handle.(*fakeHandle)
	h.emit(&pb.SessionEvent{Payload: &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{Exit: &pb.ExitDisposition{Kind: &pb.ExitDisposition_Code{}}}}})
	close(h.events)
	close(h.done)
	return nil
}
func (p fakeProvider) Answer(context.Context, driver.RunHandle, string, *pb.InteractionAnswer) (pb.InteractionDisposition, error) {
	return pb.InteractionDisposition_INTERACTION_DISPOSITION_ANSWERED, nil
}

func newTestWorker(t *testing.T, p driver.Provider, url string) *Worker {
	t.Helper()
	profile := driver.Profile{Key: "test", Home: t.TempDir(), Provider: pb.Provider_PROVIDER_CODEX}
	w, err := New(Config{HostID: "laptop", HubURL: url, CacheDir: t.TempDir(), WorkerVersion: "test", Profiles: []driver.Profile{profile},
		Providers: map[pb.Provider]driver.Provider{profile.Provider: p}})
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// The hub integration test runs this peer in a separate process, like the daemon.
func TestHubWorkerPeer(t *testing.T) {
	url := os.Getenv("SKID_PR4_TEST_HUB")
	if url == "" {
		t.Skip("started by hub integration test")
	}
	ctx, done := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer done()
	w := newTestWorker(t, fakeProvider{}, url)
	if err := w.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

type fakeHub struct {
	skidv1connect.UnimplementedWorkerServiceHandler
	streams  chan *pb.OpenCommandStreamRequest
	commands chan *pb.WorkerCommand
	results  chan *pb.ReportCommandResultRequest
	events   chan *pb.ReportEventsRequest
	quotas   chan *pb.ReportQuotaRequest
}

func (h *fakeHub) OpenCommandStream(ctx context.Context, req *connect.Request[pb.OpenCommandStreamRequest], s *connect.ServerStream[pb.OpenCommandStreamResponse]) error {
	h.streams <- req.Msg
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case c := <-h.commands:
			if c == nil {
				return nil
			}
			if err := s.Send(&pb.OpenCommandStreamResponse{Command: c}); err != nil {
				return err
			}
		}
	}
}
func (h *fakeHub) ReportCommandResult(_ context.Context, r *connect.Request[pb.ReportCommandResultRequest]) (*connect.Response[pb.ReportCommandResultResponse], error) {
	h.results <- r.Msg
	return connect.NewResponse(&pb.ReportCommandResultResponse{}), nil
}
func (h *fakeHub) ReportEvents(_ context.Context, r *connect.Request[pb.ReportEventsRequest]) (*connect.Response[pb.ReportEventsResponse], error) {
	h.events <- r.Msg
	return connect.NewResponse(&pb.ReportEventsResponse{}), nil
}
func (h *fakeHub) ReportQuota(_ context.Context, r *connect.Request[pb.ReportQuotaRequest]) (*connect.Response[pb.ReportQuotaResponse], error) {
	h.quotas <- r.Msg
	return connect.NewResponse(&pb.ReportQuotaResponse{}), nil
}
func next[T any](t *testing.T, c <-chan T) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(8 * time.Second):
		t.Fatalf("waiting for %T", c)
		return *new(T)
	}
}

func TestWorkerReconnectAndAttachments(t *testing.T) {
	h := &fakeHub{streams: make(chan *pb.OpenCommandStreamRequest, 4), commands: make(chan *pb.WorkerCommand, 16), results: make(chan *pb.ReportCommandResultRequest, 16),
		events: make(chan *pb.ReportEventsRequest, 16), quotas: make(chan *pb.ReportQuotaRequest, 16)}
	_, handler := skidv1connect.NewWorkerServiceHandler(h)
	server := httptest.NewServer(handler)
	defer server.Close()
	p := fakeProvider{sent: make(chan driver.TurnInput, 4)}
	w := newTestWorker(t, p, server.URL)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	defer func() {
		cancel()
		if err := next(t, done); !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	}()
	first := next(t, h.streams)
	command := func(c *pb.WorkerCommand, want pb.DispatchState) {
		t.Helper()
		h.commands <- c
		r := next(t, h.results)
		if r.CommandId != c.CommandId || r.Dispatch != want || r.WorkerBootId != first.WorkerBootId {
			t.Fatalf("report %v", r)
		}
	}
	start := func(id string) *pb.WorkerCommand {
		return &pb.WorkerCommand{CommandId: "start:" + id, Kind: &pb.WorkerCommand_StartRun{StartRun: &pb.StartRunCommand{SessionId: id, ProfileKey: "test"}}}
	}
	stop := func(id string) *pb.WorkerCommand {
		return &pb.WorkerCommand{CommandId: "stop:" + id, Kind: &pb.WorkerCommand_StopSession{StopSession: &pb.StopSessionCommand{SessionId: id}}}
	}
	acked, refused := pb.DispatchState_DISPATCH_STATE_ACKED, pb.DispatchState_DISPATCH_STATE_REFUSED
	command(start("run"), acked)
	// Reconciliation can request this witness after its original result has aged out.
	w.mu.Lock()
	delete(w.results, "start:run")
	w.recent = slices.DeleteFunc(w.recent, func(id string) bool { return id == "start:run" })
	w.mu.Unlock()
	command(start("run"), acked)
	if q := next(t, h.quotas); q.WorkerBootId != first.WorkerBootId || q.Reports[0].ProfileKey != "test" {
		t.Fatal(q)
	}
	send := &pb.WorkerCommand{CommandId: "msg:m", Kind: &pb.WorkerCommand_SendInput{SendInput: &pb.SendInputCommand{SessionId: "run", Attachments: []*pb.AttachmentUpload{
		{Filename: "../../escape?", Data: []byte("payload")}, {Filename: "..", Data: []byte("fallback")}}}}}
	command(send, acked)
	files := next(t, p.sent).Attachments
	for i, name := range []string{"1-0-escape", "1-1-file"} {
		if files[i].HostPath != filepath.Join(w.root, "attach", "run", name) {
			t.Fatal(files)
		}
		b, err := os.ReadFile(files[i].HostPath)
		if err != nil || !bytes.Equal(b, send.GetSendInput().Attachments[i].Data) {
			t.Fatalf("staged %q %v", b, err)
		}
	}
	h.commands <- nil
	rec := next(t, h.streams)
	if len(rec.LiveSessions) != 1 || rec.LiveSessions[0].SessionId != "run" || rec.WorkerBootId != first.WorkerBootId || !slices.Contains(rec.RecentCommandIds, send.CommandId) {
		t.Fatal(rec)
	}
	command(send, acked) // replay reports the original result without repeating the side effect
	command(stop("gone"), acked)
	command(start("gone"), refused)
	command(start("../escape"), refused)
	command(stop("run"), acked)
	if _, err := os.Stat(filepath.Dir(files[0].HostPath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staging cleanup: %v", err)
	}
	if len(p.sent) != 0 {
		t.Fatal("replayed input")
	}
}

func TestWorkerStartupReapsPriorGroup(t *testing.T) {
	w := newTestWorker(t, fakeProvider{}, "")
	old := filepath.Join(w.root, "attach", "abandoned")
	if err := os.MkdirAll(old, 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill() }()
	wait := make(chan error, 1)
	go func() { wait <- cmd.Wait() }()
	if err := os.MkdirAll(filepath.Join(w.root, "pgids"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(w.root, "worker.lock"), []byte(strings.Repeat("stale-", 20)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(w.root, "pgids", "abandoned"), []byte(strconv.Itoa(cmd.Process.Pid)), 0600); err != nil {
		t.Fatal(err)
	}
	lock, err := w.startup()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	data, err := os.ReadFile(filepath.Join(w.root, "worker.lock"))
	if err != nil || string(data) != w.boot+"\n" {
		t.Fatalf("boot lock %q, %v", data, err)
	}
	if _, err := w.startup(); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("duplicate worker: %v", err)
	}
	if err := next(t, wait); err == nil || !cmd.ProcessState.Sys().(syscall.WaitStatus).Signaled() {
		t.Fatalf("prior group: %v", err)
	}
	if _, err := os.Stat(old); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("abandoned staging: %v", err)
	}
}

func TestDiffAndWorktree(t *testing.T) {
	dir := t.TempDir()
	ctx := t.Context()
	git := func(args ...string) {
		t.Helper()
		c := exec.CommandContext(ctx, "git", args...)
		c.Dir = dir
		if b, err := c.CombinedOutput(); err != nil {
			t.Fatalf("%v: %v %s", args, err, b)
		}
	}
	diff := func() *pb.DiffPayload {
		t.Helper()
		d, err := readDiff(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	if diff().IsGitRepo {
		t.Fatal("non-git dir")
	}
	git("init", "-b", "trunk")
	path := filepath.Join(dir, "file")
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("base\n")
	git("add", "file")
	write("unborn\n")
	if d := diff(); !d.IsGitRepo || d.Branch != "trunk" || !strings.Contains(d.UnifiedDiff, "+unborn") {
		t.Fatal(d)
	}
	git("-c", "user.name=test", "-c", "user.email=test@example.invalid", "commit", "-m", "first")
	worktree, err := CreateWorktree(ctx, dir, "session")
	if err != nil || filepath.Base(worktree) != "session" {
		t.Fatalf("%s %v", worktree, err)
	}
	if _, err = CreateWorktree(ctx, dir, "../escape"); err == nil {
		t.Fatal("invalid worktree id accepted")
	}
	write(strings.Repeat("abcdefghijklmnopqrstuvwxyz\n", 30000))
	if d := diff(); !d.Truncated || len(d.UnifiedDiff) != 512<<10 || !strings.Contains(d.StatusPorcelain, "file") {
		t.Fatal(fmt.Sprintf("truncation=%v len=%d status=%q", d.Truncated, len(d.UnifiedDiff), d.StatusPorcelain))
	}
}

func TestShellRingReplay(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	t.Setenv("SKID_SESSION_TOKEN", "private-token")
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	connections := make(chan *websocket.Conn, 4)
	h := &fakeHub{events: make(chan *pb.ReportEventsRequest, 1)}
	path, service := skidv1connect.NewWorkerServiceHandler(h)
	mux := http.NewServeMux()
	mux.Handle(path, service)
	w := newTestWorker(t, fakeProvider{}, "")
	mux.HandleFunc("/v1/worker/shells/{aid}/ws", func(rw http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Skid-Worker-Boot-Id") != w.boot {
			t.Error("missing worker boot id")
		}
		conn, err := websocket.Accept(rw, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		conn.SetReadLimit(ringSize)
		connections <- conn
		<-ctx.Done()
		_ = conn.CloseNow()
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	defer cancel()
	w.HubURL = server.URL
	w.client = skidv1connect.NewWorkerServiceClient(server.Client(), server.URL)
	lock, err := w.startup()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	if err := w.openShell(ctx, &pb.OpenShellCommand{ShellId: "shell", Cwd: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	value, _ := w.shells.Load("shell")
	s := value.(*shell)
	defer func() {
		s.cancel()
		<-s.done
		cancel()
		w.wg.Wait()
	}()
	attach := func(id string) *websocket.Conn {
		t.Helper()
		if err := w.attach(s, id)(); err != nil {
			t.Fatal(err)
		}
		return next(t, connections)
	}
	send := func(c *websocket.Conn, kind websocket.MessageType, text string) {
		t.Helper()
		if err := c.Write(ctx, kind, []byte(text)); err != nil {
			t.Fatal(err)
		}
	}
	until := func(c *websocket.Conn, marker string) string {
		t.Helper()
		var data strings.Builder
		for !strings.Contains(data.String(), marker) {
			_, b, err := c.Read(ctx)
			if err != nil {
				t.Fatalf("waiting for %q after %d bytes: %v", marker, data.Len(), err)
			}
			data.Write(b)
		}
		return data.String()
	}
	stale := w.attach(s, "stale")
	first := attach("first")
	if err := stale(); err == nil {
		t.Fatal("superseded dial reclaimed the viewer")
	}
	send(first, websocket.MessageText, `{"rows":499,"cols":1200}`)
	send(first, websocket.MessageBinary, "stty size; printf 'token=%s\\n' \"$"+"{SKID_SESSION_TOKEN-unset}\"\n")
	if data := until(first, "token=unset"); !strings.Contains(data, "499 1000") {
		t.Fatalf("resize: %q", data)
	}
	send(first, websocket.MessageBinary, "printf 'old-marker\\n'; head -c 72000 /dev/zero | tr '\\000' x; printf '\\nend%03d\\n' 123\n")
	until(first, "end123")
	second := attach("second")
	data := until(second, "end123")
	if !strings.Contains(data, strings.Repeat("x", 60000)) || strings.Contains(data, "old-marker") {
		t.Fatalf("invalid replay (%d bytes)", len(data))
	}
	for {
		if _, _, err := first.Read(ctx); err != nil {
			break
		}
	}
	send(second, websocket.MessageBinary, "exit\n")
	if report := next(t, h.events); !slices.Equal(report.ExitedShellIds, []string{"shell"}) {
		t.Fatal(report)
	}
}

func TestMasterCloseWithInheritedSlave(t *testing.T) {
	cmd := exec.Command("/bin/sh", "-c", "sleep 10 & wait")
	master, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); _ = cmd.Wait() }()
	master, err = pollable(master)
	if err != nil {
		t.Fatal(err)
	}
	if err := pty.Setsize(master, &pty.Winsize{Cols: 120, Rows: 45}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := master.Read(make([]byte, 1)); done <- err }()
	select {
	case err := <-done:
		t.Fatalf("read returned before close: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	if err := master.Close(); err != nil {
		t.Fatal(err)
	}
	if err := next(t, done); !errors.Is(err, os.ErrClosed) {
		t.Fatal(err)
	}
}

type blockedStart struct {
	fakeProvider
	entered   chan struct{}
	cancelled chan struct{}
	release   chan struct{}
}

func (p blockedStart) Start(ctx context.Context, c driver.StartConfig) (driver.RunHandle, error) {
	close(p.entered)
	<-ctx.Done()
	close(p.cancelled)
	<-p.release
	return p.fakeProvider.Start(ctx, c)
}
func TestStopDuringStart(t *testing.T) {
	p := blockedStart{entered: make(chan struct{}), cancelled: make(chan struct{}), release: make(chan struct{})}
	h := &fakeHub{results: make(chan *pb.ReportCommandResultRequest, 4)}
	_, handler := skidv1connect.NewWorkerServiceHandler(h)
	server := httptest.NewServer(handler)
	defer server.Close()
	w := newTestWorker(t, p, server.URL)
	lock, err := w.startup()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	w.command(t.Context(), &pb.WorkerCommand{CommandId: "start:late", Kind: &pb.WorkerCommand_StartRun{StartRun: &pb.StartRunCommand{SessionId: "late", ProfileKey: "test"}}})
	next(t, p.entered)
	if q := w.snapshot(); len(q.LiveSessions) != 0 {
		t.Fatalf("pending start advertised a live process: %v", q.LiveSessions)
	}
	done := make(chan struct{})
	go func() {
		w.command(t.Context(), &pb.WorkerCommand{CommandId: "stop:late", Kind: &pb.WorkerCommand_StopSession{StopSession: &pb.StopSessionCommand{SessionId: "late"}}})
		close(done)
	}()
	next(t, p.cancelled)
	close(p.release)
	next(t, done)
	for range 2 {
		r := next(t, h.results)
		if r.CommandId == "start:late" && r.ErrorCode != pb.RefusalCode_REFUSAL_CODE_SESSION_ENDED {
			t.Fatal(r)
		}
		if r.CommandId == "stop:late" && r.Dispatch != pb.DispatchState_DISPATCH_STATE_ACKED {
			t.Fatal(r)
		}
	}
	w.wg.Wait()
	if len(w.snapshot().LiveSessions) > 0 {
		t.Fatalf("published a stopped session")
	}
}

func TestShutdownDuringStart(t *testing.T) {
	p := blockedStart{entered: make(chan struct{}), cancelled: make(chan struct{}), release: make(chan struct{})}
	h := &fakeHub{streams: make(chan *pb.OpenCommandStreamRequest, 1), commands: make(chan *pb.WorkerCommand, 1), quotas: make(chan *pb.ReportQuotaRequest, 1)}
	_, handler := skidv1connect.NewWorkerServiceHandler(h)
	server := httptest.NewServer(handler)
	defer server.Close()
	w := newTestWorker(t, p, server.URL)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	next(t, h.streams)
	h.commands <- &pb.WorkerCommand{CommandId: "start:late", Kind: &pb.WorkerCommand_StartRun{StartRun: &pb.StartRunCommand{SessionId: "late", ProfileKey: "test"}}}
	next(t, p.entered)
	cancel()
	next(t, p.cancelled)
	close(p.release)
	if err := next(t, done); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if w.runs["late"] != nil {
		t.Fatal("actor survived shutdown")
	}
	if _, err := os.Stat(filepath.Join(w.root, "pgids", "late")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("late handle was not reaped", err)
	}
}

type quotaFailure struct {
	fakeProvider
	reads chan int
}

func (p quotaFailure) ReadQuota(ctx context.Context, profile driver.Profile) (*pb.HostQuotaReport, error) {
	if <-p.reads == 1 {
		return nil, errors.New("provider temporarily unavailable")
	}
	return p.fakeProvider.ReadQuota(ctx, profile)
}
func TestQuotaFailurePreservesBinding(t *testing.T) {
	p := quotaFailure{reads: make(chan int, 2)}
	p.reads <- 0
	p.reads <- 1
	h := &fakeHub{quotas: make(chan *pb.ReportQuotaRequest, 2)}
	_, handler := skidv1connect.NewWorkerServiceHandler(h)
	server := httptest.NewServer(handler)
	defer server.Close()
	w := newTestWorker(t, p, server.URL)
	ctx, cancel := context.WithCancel(t.Context())
	w.wg.Go(func() { w.quotaLoop(ctx) })
	defer func() { cancel(); w.wg.Wait() }()
	w.refresh <- 0
	first := next(t, h.quotas)
	if len(first.Reports) != 1 || first.Reports[0].AccountId == "" {
		t.Fatal(first)
	}
	w.refresh <- 0
	if second := next(t, h.quotas); len(second.Reports) != 0 {
		t.Fatalf("transient failure overwrote binding: %v", second)
	}
}

func TestOpenShellRetriesSameCommandID(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	h := &fakeHub{results: make(chan *pb.ReportCommandResultRequest, 4), events: make(chan *pb.ReportEventsRequest, 1)}
	_, handler := skidv1connect.NewWorkerServiceHandler(h)
	server := httptest.NewServer(handler)
	defer server.Close()
	w := newTestWorker(t, fakeProvider{}, server.URL)
	lock, err := w.startup()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	dir := filepath.Join(t.TempDir(), "cwd")
	c := &pb.WorkerCommand{CommandId: "shell-open:s", Kind: &pb.WorkerCommand_OpenShell{OpenShell: &pb.OpenShellCommand{ShellId: "s", Cwd: dir}}}
	w.command(t.Context(), c)
	if r := next(t, h.results); r.Dispatch != pb.DispatchState_DISPATCH_STATE_FAILED {
		t.Fatal(r)
	}
	if slices.Contains(w.snapshot().RecentCommandIds, c.CommandId) {
		t.Fatal("cached failed shell open")
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	w.command(t.Context(), c)
	if r := next(t, h.results); r.Dispatch != pb.DispatchState_DISPATCH_STATE_ACKED {
		t.Fatal(r)
	}
	w.command(t.Context(), &pb.WorkerCommand{CommandId: "shell-close:s", Kind: &pb.WorkerCommand_CloseShell{CloseShell: &pb.CloseShellCommand{ShellId: "s"}}})
	w.wg.Wait()
}
func TestAttachEmptyRing(t *testing.T) {
	w := newTestWorker(t, fakeProvider{}, "")
	s := &shell{life: t.Context(), detach: func() {}}
	_ = w.attach(s, "empty")
	defer s.detach()
	_, _ = s.Write([]byte("first"))
	if b := next(t, s.out); string(b) != "first" {
		t.Fatalf("unexpected first frame %q", b)
	}
}

type processHandle struct {
	*fakeHandle
	pid int
}

func (h processHandle) PID() int { return h.pid }

type processProvider struct{ fakeProvider }

func (p processProvider) Start(ctx context.Context, c driver.StartConfig) (driver.RunHandle, error) {
	cmd := exec.Command("sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	h, err := p.fakeProvider.Start(ctx, c)
	return processHandle{h.(*fakeHandle), cmd.Process.Pid}, err
}

func TestReapJournalAfterWorkerCrash(t *testing.T) {
	if cache := os.Getenv("SKID_PR4_CRASH_CACHE"); cache != "" {
		w := newTestWorker(t, processProvider{}, "")
		w.root = filepath.Join(cache, "skid")
		lock, err := w.startup()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = lock.Close() }()
		w.command(t.Context(), &pb.WorkerCommand{CommandId: "start:crash", Kind: &pb.WorkerCommand_StartRun{StartRun: &pb.StartRunCommand{SessionId: "crash", ProfileKey: "test"}}})
		<-t.Context().Done()
		return
	}
	w := newTestWorker(t, fakeProvider{}, "")
	peer := exec.Command(os.Args[0], "-test.run=^TestReapJournalAfterWorkerCrash$")
	peer.Env = append(os.Environ(), "SKID_PR4_CRASH_CACHE="+w.CacheDir)
	if err := peer.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = peer.Process.Kill(); _ = peer.Wait() }()
	var pid int
	for deadline := time.Now().Add(4 * time.Second); pid == 0 && time.Now().Before(deadline); {
		b, _ := os.ReadFile(filepath.Join(w.root, "pgids", "crash"))
		pid, _ = strconv.Atoi(string(b))
		time.Sleep(5 * time.Millisecond)
	}
	if pid < 2 {
		t.Fatal("no post-start process journal")
	}
	defer func() { _ = syscall.Kill(-pid, syscall.SIGKILL) }()
	if err := peer.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = peer.Wait()
	if err := syscall.Kill(-pid, 0); err != nil {
		t.Fatalf("group did not survive worker: %v", err)
	}
	lock, err := w.startup()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return
		}
		stat, _ := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
		if strings.HasPrefix(strings.TrimSpace(string(stat)), "Z") {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("journaled group %d survived new boot", pid)
}
