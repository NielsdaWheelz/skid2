package worker

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	"github.com/NielsdaWheelz/skid2/gen/skid/v1/skidv1connect"
	"github.com/NielsdaWheelz/skid2/internal/driver"
)

type fakeHandle struct {
	fakeProvider
	beforeClose      func()
	id               string
	seq, incarnation int64
	events           chan *pb.SessionEvent
	done             chan struct{}
}

func (h *fakeHandle) PID() int { return os.Getpid() }
func (h *fakeHandle) NextEvents() []*pb.SessionEvent {
	e, ok := <-h.events
	if !ok {
		return nil
	}
	return []*pb.SessionEvent{e}
}
func (h *fakeHandle) Done() <-chan struct{} { return h.done }
func (h *fakeHandle) emit(e *pb.SessionEvent) {
	h.seq++
	e.WorkerSeq, e.TsUnixMs, e.SessionId, e.Incarnation = h.seq, time.Now().UnixMilli(), h.id, h.incarnation
	h.events <- e
}

type fakeProvider struct {
	sent    chan driver.TurnInput
	sendErr error
	bind    bool
}

func (p fakeProvider) Open(_ context.Context, c driver.StartConfig) (driver.RunHandle, error) {
	if c.OnStart != nil {
		if err := c.OnStart(os.Getpid()); err != nil {
			return nil, err
		}
	}
	h := &fakeHandle{fakeProvider: p, id: c.SessionID, seq: c.BaseWorkerSeq, incarnation: c.Incarnation,
		events: make(chan *pb.SessionEvent, 16), done: make(chan struct{})}
	if p.bind {
		id := cmp.Or(c.NativeID, "native-"+c.SessionID)
		h.emit(&pb.SessionEvent{Payload: &pb.SessionEvent_NativeIdBound{NativeIdBound: &pb.NativeIdBoundEvent{NativeId: id}}})
	}
	return h, nil
}

func (h *fakeHandle) Cancel(context.Context, string) error { return nil }
func (h *fakeHandle) SendTurn(_ context.Context, msg driver.TurnInput) (string, error) {
	if h.sent != nil {
		h.sent <- msg
	}
	if h.sendErr != nil {
		return "", h.sendErr
	}
	for _, started := range []bool{true, false} {
		h.emit(&pb.SessionEvent{TurnId: "turn", Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{Started: started}}})
	}
	return "turn", nil
}
func (h *fakeHandle) Close(context.Context) error {
	if h.beforeClose != nil {
		h.beforeClose()
	}
	select {
	case <-h.done:
		return nil
	default:
	}
	h.emit(&pb.SessionEvent{Payload: &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{Ok: true, Reason: "exit 0"}}})
	close(h.events)
	close(h.done)
	return nil
}
func (h *fakeHandle) Answer(context.Context, string, *pb.InteractionAnswer) error {
	return nil
}

type opener interface {
	Open(context.Context, driver.StartConfig) (driver.RunHandle, error)
}

func newTestWorker(t *testing.T, p opener, url string) *worker {
	t.Helper()
	profile := driver.Profile{Key: "test", Home: t.TempDir(), Provider: pb.Provider_PROVIDER_CODEX}
	w := &worker{
		host: "laptop", root: filepath.Join(t.TempDir(), "skid"), open: p.Open, client: skidv1connect.NewWorkerServiceClient(http.DefaultClient, url),
		probe: func(context.Context, driver.Profile) ([]*pb.ModelInfo, error) {
			return []*pb.ModelInfo{{Id: "test-model"}}, nil
		},
		profiles: map[string]driver.Profile{profile.Key: profile}, info: []*pb.ProfileInfo{{Key: profile.Key, Provider: profile.Provider}}, runs: map[string]*session{}, draining: map[*session]struct{}{},
	}
	if err := os.MkdirAll(filepath.Join(w.root, "pgids"), 0700); err != nil {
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
	w := newTestWorker(t, fakeProvider{bind: true}, url)
	if err := w.run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

type fakeHub struct {
	skidv1connect.UnimplementedWorkerServiceHandler
	streams    chan *pb.OpenCommandStreamRequest
	ackStream  func(*pb.OpenCommandStreamRequest) <-chan struct{}
	catalogs   chan *pb.UpdateProfilesRequest
	catalogErr func(*pb.UpdateProfilesRequest) error
	commands   chan *pb.WorkerCommand
	results    chan *pb.ReportCommandResultRequest
	events     chan *pb.ReportEventsRequest
	ackEvents  <-chan struct{}
	fences     []string
}

func (h *fakeHub) OpenCommandStream(ctx context.Context, req *connect.Request[pb.OpenCommandStreamRequest], s *connect.ServerStream[pb.OpenCommandStreamResponse]) error {
	h.streams <- req.Msg
	if h.ackStream != nil {
		if gate := h.ackStream(req.Msg); gate != nil {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-gate:
			}
		}
	}
	if err := s.Send(&pb.OpenCommandStreamResponse{}); err != nil {
		return err
	}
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
func (h *fakeHub) UpdateProfiles(ctx context.Context, req *connect.Request[pb.UpdateProfilesRequest]) (*connect.Response[pb.UpdateProfilesResponse], error) {
	var err error
	if h.catalogErr != nil {
		err = h.catalogErr(req.Msg)
	}
	if h.catalogs != nil {
		select {
		case h.catalogs <- req.Msg:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&pb.UpdateProfilesResponse{}), nil
}
func (h *fakeHub) ReportCommandResult(_ context.Context, r *connect.Request[pb.ReportCommandResultRequest]) (*connect.Response[pb.ReportCommandResultResponse], error) {
	h.results <- r.Msg
	return connect.NewResponse(&pb.ReportCommandResultResponse{}), nil
}
func (h *fakeHub) ReportEvents(_ context.Context, r *connect.Request[pb.ReportEventsRequest]) (*connect.Response[pb.ReportEventsResponse], error) {
	h.events <- r.Msg
	if h.ackEvents != nil {
		<-h.ackEvents
	}
	return connect.NewResponse(&pb.ReportEventsResponse{FencedSessionIds: h.fences}), nil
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

func TestCatalogPublication(t *testing.T) {
	ack, slow := make(chan struct{}), make(chan struct{})
	probing := make(chan context.Context, 1)
	var calls atomic.Int32
	h := &fakeHub{streams: make(chan *pb.OpenCommandStreamRequest, 2), commands: make(chan *pb.WorkerCommand, 1),
		ackStream: func(*pb.OpenCommandStreamRequest) <-chan struct{} { return ack }, catalogs: make(chan *pb.UpdateProfilesRequest, 2)}
	_, handler := skidv1connect.NewWorkerServiceHandler(h)
	server := httptest.NewServer(handler)
	defer server.Close()
	w := newTestWorker(t, fakeProvider{}, server.URL)
	p := driver.Profile{Key: "slow", Home: t.TempDir(), Provider: pb.Provider_PROVIDER_AGY}
	w.profiles[p.Key], w.info = p, append(w.info, profileInfo(p))
	w.probe = func(ctx context.Context, profile driver.Profile) ([]*pb.ModelInfo, error) {
		calls.Add(1)
		select {
		case <-ack:
		default:
			t.Error("probe before registration")
		}
		if profile.Key == "slow" {
			probing <- ctx
			select {
			case <-slow:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return []*pb.ModelInfo{{Id: profile.Key}}, nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- w.run(ctx) }()
	defer func() {
		cancel()
		if err := next(t, done); !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	}()
	first := next(t, h.streams)
	if first.CatalogRevision != 0 || len(first.Profiles[0].Models) != 0 {
		t.Fatal(first)
	}
	close(ack)
	fast := next(t, h.catalogs)
	if fast.CatalogRevision != 1 || fast.WorkerBootId != first.WorkerBootId || fast.HostId != first.HostId ||
		fast.Profiles[0].Models[0].Id != "test" || len(fast.Profiles[1].Models) != 0 {
		t.Fatal(fast)
	}
	probe := next(t, probing)
	h.commands <- nil
	if q := next(t, h.streams); q.CatalogRevision != 1 || q.Profiles[0].Models[0].Id != "test" || probe.Err() != nil {
		t.Fatal("reconnect lost catalog or interrupted probe", q, probe.Err())
	}
	close(slow)
	full := next(t, h.catalogs)
	if full.CatalogRevision != 2 || full.Profiles[0].Models[0].Id != "test" || full.Profiles[1].Models[0].Id != "slow" {
		t.Fatal(full)
	}
	if calls.Load() != 2 {
		t.Fatal("reconnect restarted probes", calls.Load())
	}
}

type catalogClient struct {
	skidv1connect.WorkerServiceClient
	updates     chan *pb.UpdateProfilesRequest
	rejectFirst bool
}

func (c *catalogClient) UpdateProfiles(_ context.Context, req *connect.Request[pb.UpdateProfilesRequest]) (*connect.Response[pb.UpdateProfilesResponse], error) {
	c.updates <- req.Msg
	if c.rejectFirst && req.Msg.CatalogRevision == 1 {
		return nil, errors.New("offline")
	}
	return connect.NewResponse(&pb.UpdateProfilesResponse{}), nil
}

func TestCatalogRepublishedAfterRestartRace(t *testing.T) {
	secondAck, slow := make(chan struct{}), make(chan struct{})
	probing := make(chan struct{}, 1)
	var registered atomic.Bool
	h := &fakeHub{
		streams: make(chan *pb.OpenCommandStreamRequest, 2), commands: make(chan *pb.WorkerCommand, 1),
		catalogs: make(chan *pb.UpdateProfilesRequest, 4),
		ackStream: func(q *pb.OpenCommandStreamRequest) <-chan struct{} {
			if q.CatalogRevision == 0 {
				registered.Store(true)
				return nil
			}
			return secondAck
		},
		catalogErr: func(*pb.UpdateProfilesRequest) error {
			if !registered.Load() {
				return connect.NewError(connect.CodePermissionDenied, errors.New("stale or unregistered worker"))
			}
			return nil
		},
	}
	_, handler := skidv1connect.NewWorkerServiceHandler(h)
	server := httptest.NewServer(handler)
	defer server.Close()
	w := newTestWorker(t, fakeProvider{}, server.URL)
	p := driver.Profile{Key: "slow", Home: t.TempDir(), Provider: pb.Provider_PROVIDER_AGY}
	w.profiles[p.Key], w.info = p, append(w.info, profileInfo(p))
	w.probe = func(ctx context.Context, profile driver.Profile) ([]*pb.ModelInfo, error) {
		if profile.Key == "slow" {
			probing <- struct{}{}
			select {
			case <-slow:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return []*pb.ModelInfo{{Id: profile.Key}}, nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- w.run(ctx) }()
	defer func() {
		cancel()
		if err := next(t, done); !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	}()
	next(t, h.streams)
	if got := next(t, h.catalogs); got.CatalogRevision != 1 {
		t.Fatal(got)
	}
	next(t, probing)
	registered.Store(false)
	h.commands <- nil
	if q := next(t, h.streams); q.CatalogRevision != 1 {
		t.Fatal(q)
	}
	close(slow)
	if rejected := next(t, h.catalogs); rejected.CatalogRevision != 2 {
		t.Fatal(rejected)
	}
	registered.Store(true)
	close(secondAck)
	if republished := next(t, h.catalogs); republished.CatalogRevision != 2 || republished.Profiles[1].Models[0].Id != "slow" {
		t.Fatal("lost catalog revision across reconnect", republished)
	}
}

func TestCatalogRetryPublishesOnlyLatest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newTestWorker(t, fakeProvider{}, "")
		c := &catalogClient{updates: make(chan *pb.UpdateProfilesRequest, 4), rejectFirst: true}
		w.client = c
		p := driver.Profile{Key: "slow", Home: t.TempDir(), Provider: pb.Provider_PROVIDER_AGY}
		w.profiles[p.Key], w.info = p, append(w.info, profileInfo(p))
		w.probe = func(_ context.Context, p driver.Profile) ([]*pb.ModelInfo, error) {
			if p.Key == "slow" {
				time.Sleep(initialDelay / 2)
			}
			return []*pb.ModelInfo{{Id: p.Key}}, nil
		}
		go w.refreshCatalog(t.Context(), make(chan struct{}, 1))
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if len(c.updates) != 2 {
			t.Fatalf("expected one failure and one fresh snapshot, got %d attempts", len(c.updates))
		}
		first, latest := <-c.updates, <-c.updates
		if first.CatalogRevision != 1 || latest.CatalogRevision != 2 || latest.Profiles[1].Models[0].Id != "slow" {
			t.Fatal(first, latest)
		}
	})
}

func TestProfileRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		w := newTestWorker(t, fakeProvider{}, "")
		c := &catalogClient{updates: make(chan *pb.UpdateProfilesRequest, 10)}
		w.client = c
		var calls atomic.Int32
		w.probe = func(ctx context.Context, p driver.Profile) ([]*pb.ModelInfo, error) {
			if d, ok := ctx.Deadline(); !ok || time.Until(d) != 10*time.Second {
				t.Errorf("missing probe timeout: %v", d)
			}
			switch calls.Add(1) {
			case 5, 6, 9:
				return []*pb.ModelInfo{{Id: "live"}}, nil
			case 10:
				return nil, &driver.RefusalError{Code: pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED}
			default:
				return nil, errors.New("transient")
			}
		}
		go w.refreshCatalog(ctx, make(chan struct{}, 1))
		advance := func(delay time.Duration, probes, revisions int) *pb.ProfileInfo {
			t.Helper()
			time.Sleep(delay)
			synctest.Wait()
			q := w.registration()
			if int(calls.Load()) != probes || len(c.updates) != revisions || q.CatalogRevision != int64(revisions) {
				t.Fatalf("got %d probes, %d updates, registration %v", calls.Load(), len(c.updates), q)
			}
			return q.Profiles[0]
		}
		advance(0, 1, 0)
		advance(10*time.Second, 2, 0)
		advance(30*time.Second, 3, 0)
		advance(time.Minute, 4, 0)
		advance(time.Minute, 5, 1)
		advance(5*time.Minute, 6, 1)
		if p := advance(5*time.Minute, 7, 1); p.Models[0].Id != "live" || p.UnavailableReason != "" {
			t.Fatal("transient failure lost models", p)
		}
		home := w.profiles["test"].Home
		if err := os.Remove(home); err != nil {
			t.Fatal(err)
		}
		if p := advance(10*time.Second, 7, 2); p.Models != nil || p.UnavailableReason == "" {
			t.Fatal("missing profile still advertised", p)
		}
		if err := os.Mkdir(home, 0700); err != nil {
			t.Fatal(err)
		}
		if p := advance(5*time.Minute, 8, 3); p.UnavailableReason != "" || len(p.Models) != 0 {
			t.Fatal("profile did not recover", p)
		}
		advance(10*time.Second, 9, 4)
		if p := advance(5*time.Minute, 10, 5); len(p.Models) != 0 {
			t.Fatal("logout should clear only the new snapshot", p)
		}
		advance(5*time.Minute-time.Second, 10, 5)
		advance(time.Second, 11, 5)
		if len((<-c.updates).Profiles[0].Models) == 0 {
			t.Fatal("logout mutated a previous snapshot")
		}
	})
}

func TestWorkerReconnectAndAttachments(t *testing.T) {
	h := &fakeHub{streams: make(chan *pb.OpenCommandStreamRequest, 4), commands: make(chan *pb.WorkerCommand, 16), results: make(chan *pb.ReportCommandResultRequest, 16),
		events: make(chan *pb.ReportEventsRequest, 16)}
	_, handler := skidv1connect.NewWorkerServiceHandler(h)
	server := httptest.NewServer(handler)
	defer server.Close()
	p := fakeProvider{sent: make(chan driver.TurnInput, 4)}
	w := newTestWorker(t, p, server.URL)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- w.run(ctx) }()
	defer func() {
		cancel()
		if err := next(t, done); !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	}()
	first := next(t, h.streams)
	command := func(c *pb.WorkerCommand, want pb.RefusalCode) *pb.ReportCommandResultRequest {
		t.Helper()
		h.commands <- c
		r := next(t, h.results)
		if r.CommandId != c.CommandId || r.ErrorCode != want || r.WorkerBootId != first.WorkerBootId {
			t.Fatalf("report %v", r)
		}
		return r
	}
	start := func(id string) *pb.WorkerCommand {
		return &pb.WorkerCommand{CommandId: "open-" + id, Kind: &pb.WorkerCommand_StartRun{StartRun: &pb.StartRunCommand{SessionId: id, ProfileKey: "test"}}}
	}
	stop := func(id string, inc int64) *pb.WorkerCommand {
		return &pb.WorkerCommand{CommandId: fmt.Sprintf("stop:%s:%d", id, inc), Kind: &pb.WorkerCommand_StopSession{StopSession: &pb.StopSessionCommand{SessionId: id, Incarnation: inc}}}
	}
	initial := start("run")
	initial.GetStartRun().Incarnation = 31
	initial.GetStartRun().InitialPrompt = "first"
	initial.GetStartRun().Attachments = []*pb.AttachmentUpload{{Filename: "../../escape?", Data: []byte("payload")}, {Filename: "..", Data: []byte("fallback")}}
	if res := command(initial, 0); res.GetTurnId() != "turn" {
		t.Fatal(res)
	}
	m := next(t, p.sent)
	if m.Text != "first" || len(m.Attachments) != 2 {
		t.Fatal(m)
	}
	files := m.Attachments
	for i, name := range []string{"1-0-escape", "1-1-file"} {
		if files[i].HostPath != filepath.Join(w.root, "attach", "run-31", name) {
			t.Fatal(files)
		}
		b, err := os.ReadFile(files[i].HostPath)
		if err != nil || !bytes.Equal(b, initial.GetStartRun().Attachments[i].Data) || !bytes.Equal(files[i].Data, b) {
			t.Fatalf("staged %q %v", b, err)
		}
	}
	h.commands <- nil
	rec := next(t, h.streams)
	if len(rec.LiveRuns) != 1 || rec.LiveRuns[0].SessionId != "run" || rec.LiveRuns[0].Incarnation != 31 || rec.WorkerBootId != first.WorkerBootId {
		t.Fatal(rec)
	}
	command(stop("run", 0), 0) // a late birth stop must leave incarnation 31 usable
	command(stop("run", 15), 0)
	send := &pb.WorkerCommand{CommandId: "send", Kind: &pb.WorkerCommand_SendInput{SendInput: &pb.SendInputCommand{SessionId: "run", Text: "next", Model: "other", Effort: "low"}}}
	if res := command(send, 0); res.GetTurnId() != "turn" {
		t.Fatal(res)
	}
	if m := next(t, p.sent); m.Model != "other" || m.Effort != "low" || m.Text != "next" {
		t.Fatal(m)
	}
	command(stop("gone", 0), 0)
	command(start("gone"), 0)
	command(stop("gone", 0), 0)
	command(start("../escape"), pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT)
	command(stop("run", 31), 0)
	if _, err := os.Stat(filepath.Dir(files[0].HostPath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staging cleanup: %v", err)
	}
	if len(p.sent) != 0 {
		t.Fatal("replayed input")
	}
}

type flakyResults struct {
	skidv1connect.WorkerServiceClient
	attempts map[string]int
}

func (c *flakyResults) ReportCommandResult(_ context.Context, req *connect.Request[pb.ReportCommandResultRequest]) (*connect.Response[pb.ReportCommandResultResponse], error) {
	key := req.Msg.CommandId
	c.attempts[key]++
	if c.attempts[key] == 1 {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("lost receipt"))
	}
	return connect.NewResponse(&pb.ReportCommandResultResponse{}), nil
}

func TestLateBirthStopRetriesOnlyItsReceipt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		client := &flakyResults{attempts: map[string]int{}}
		r := &session{ctx: ctx, cancel: cancel, incarnation: 31}
		w := &worker{client: client, runs: map[string]*session{"s": r}}
		w.stop(t.Context(), "s", 0, "stop:s:0")
		w.wg.Wait()
		if ctx.Err() != nil || client.attempts["stop:s:0"] != 2 {
			t.Fatalf("birth stop on incarnation 31: %v, receipts %v", ctx.Err(), client.attempts)
		}
		w.report(t.Context(), "input", "turn", nil, nil)
		w.wg.Wait()
		if client.attempts["input"] != 1 {
			t.Fatal(client.attempts)
		}
	})
}

// Once stop is acknowledged the hub may finish the session with reason "stopped".
func TestStopReceiptWaitsForExitReport(t *testing.T) {
	ack := make(chan struct{})
	release := sync.OnceFunc(func() { close(ack) })
	h := &fakeHub{results: make(chan *pb.ReportCommandResultRequest, 2), events: make(chan *pb.ReportEventsRequest, 1), ackEvents: ack, fences: []string{"s"}}
	_, handler := skidv1connect.NewWorkerServiceHandler(h)
	server := httptest.NewServer(handler)
	defer server.Close()
	defer release()
	w := newTestWorker(t, fakeProvider{}, server.URL)
	w.command(t.Context(), &pb.WorkerCommand{CommandId: "open", Kind: &pb.WorkerCommand_StartRun{StartRun: &pb.StartRunCommand{SessionId: "s", ProfileKey: "test"}}})
	next(t, h.results)
	w.command(t.Context(), &pb.WorkerCommand{CommandId: "stop:s:0", Kind: &pb.WorkerCommand_StopSession{StopSession: &pb.StopSessionCommand{SessionId: "s"}}})
	if event := next(t, h.events).Events[0]; event.GetSessionExited().GetReason() != "exit 0" {
		t.Fatal(event)
	}
	// The hub has committed the exit and requested a wake, but the response
	// fencing the old run is still in flight.
	w.command(t.Context(), &pb.WorkerCommand{CommandId: "wake", Kind: &pb.WorkerCommand_StartRun{StartRun: &pb.StartRunCommand{SessionId: "s", Incarnation: 4, ProfileKey: "test"}}})
	select {
	case result := <-h.results:
		t.Fatalf("receipt before exit was acknowledged: %v", result)
	case <-time.After(75 * time.Millisecond):
	}
	release()
	want := map[string]bool{"stop:s:0": true, "wake": true}
	for range 2 {
		result := next(t, h.results)
		if !want[result.CommandId] || result.ErrorCode != 0 {
			t.Fatal(result)
		}
		delete(want, result.CommandId)
	}
	if live := w.registration().LiveRuns; len(live) != 1 || live[0].Incarnation != 4 {
		t.Fatal("late fence or cleanup lost successor", live)
	}
	if _, err := os.Stat(filepath.Join(w.root, "pgids", "s-0")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("old journal survived teardown", err)
	}
	if _, err := os.Stat(filepath.Join(w.root, "pgids", "s-4")); err != nil {
		t.Fatal("successor journal missing", err)
	}
	w.stop(t.Context(), "s", 4, "")
	w.wg.Wait()
}

func connectWorker(t *testing.T, w *worker) {
	t.Helper()
	h := &fakeHub{streams: make(chan *pb.OpenCommandStreamRequest, 1)}
	_, handler := skidv1connect.NewWorkerServiceHandler(h)
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	w.client = skidv1connect.NewWorkerServiceClient(srv.Client(), srv.URL)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- w.run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := next(t, done); !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	})
	next(t, h.streams)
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
	connectWorker(t, w)
	data, err := os.ReadFile(filepath.Join(w.root, "worker.lock"))
	if err != nil || string(data) != w.boot+"\n" {
		t.Fatalf("boot lock %q, %v", data, err)
	}
	if err := w.run(t.Context()); !errors.Is(err, syscall.EWOULDBLOCK) {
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

type blockedStart struct {
	fakeProvider
	entered   chan struct{}
	cancelled chan struct{}
	release   chan struct{}
}

func (p blockedStart) Open(ctx context.Context, c driver.StartConfig) (driver.RunHandle, error) {
	close(p.entered)
	<-ctx.Done()
	close(p.cancelled)
	<-p.release
	return p.fakeProvider.Open(ctx, c)
}
func TestStopDuringStart(t *testing.T) {
	p := blockedStart{entered: make(chan struct{}), cancelled: make(chan struct{}), release: make(chan struct{})}
	h := &fakeHub{results: make(chan *pb.ReportCommandResultRequest, 4)}
	_, handler := skidv1connect.NewWorkerServiceHandler(h)
	server := httptest.NewServer(handler)
	defer server.Close()
	w := newTestWorker(t, p, server.URL)
	w.command(t.Context(), &pb.WorkerCommand{CommandId: "open", Kind: &pb.WorkerCommand_StartRun{StartRun: &pb.StartRunCommand{SessionId: "late", ProfileKey: "test"}}})
	next(t, p.entered)
	done := make(chan struct{})
	go func() {
		w.command(t.Context(), &pb.WorkerCommand{CommandId: "stop:late:0", Kind: &pb.WorkerCommand_StopSession{StopSession: &pb.StopSessionCommand{SessionId: "late"}}})
		close(done)
	}()
	next(t, p.cancelled)
	close(p.release)
	next(t, done)
	for range 2 {
		r := next(t, h.results)
		if r.CommandId == "open" && r.ErrorCode != pb.RefusalCode_REFUSAL_CODE_SESSION_ENDED {
			t.Fatal(r)
		}
		if r.CommandId == "stop:late:0" && (r.ErrorCode != 0 || r.ErrorMessage != "") {
			t.Fatal(r)
		}
	}
	w.wg.Wait()
	if len(w.registration().LiveRuns) > 0 {
		t.Fatalf("published a stopped session")
	}
}

func TestShutdownDuringStart(t *testing.T) {
	p := blockedStart{entered: make(chan struct{}), cancelled: make(chan struct{}), release: make(chan struct{})}
	h := &fakeHub{streams: make(chan *pb.OpenCommandStreamRequest, 1), commands: make(chan *pb.WorkerCommand, 1)}
	_, handler := skidv1connect.NewWorkerServiceHandler(h)
	server := httptest.NewServer(handler)
	defer server.Close()
	w := newTestWorker(t, p, server.URL)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- w.run(ctx) }()
	next(t, h.streams)
	h.commands <- &pb.WorkerCommand{CommandId: "open", Kind: &pb.WorkerCommand_StartRun{StartRun: &pb.StartRunCommand{SessionId: "late", ProfileKey: "test"}}}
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
	if _, err := os.Stat(filepath.Join(w.root, "pgids", "late-0")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("late handle was not reaped", err)
	}
}

func TestFailedInitialTurnCleansUp(t *testing.T) {
	p := fakeProvider{sendErr: errors.New("prompt refused"), sent: make(chan driver.TurnInput, 1)}
	h := &fakeHub{results: make(chan *pb.ReportCommandResultRequest, 2), events: make(chan *pb.ReportEventsRequest, 2)}
	_, handler := skidv1connect.NewWorkerServiceHandler(h)
	srv := httptest.NewServer(handler)
	defer srv.Close()
	w := newTestWorker(t, p, srv.URL)
	w.command(t.Context(), &pb.WorkerCommand{CommandId: "start", Kind: &pb.WorkerCommand_StartRun{StartRun: &pb.StartRunCommand{SessionId: "failed", ProfileKey: "test", Attachments: []*pb.AttachmentUpload{{Filename: "file", Data: []byte("attachment")}}}}})
	result := next(t, h.results)
	if result.ErrorCode != pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR || result.GetTurnId() != "" || !strings.Contains(result.ErrorMessage, "prompt refused") {
		t.Fatal(result)
	}
	if _, err := os.Stat(filepath.Dir(next(t, p.sent).Attachments[0].HostPath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	w.wg.Wait()
	if len(w.registration().LiveRuns) > 0 {
		t.Fatal("failed start still live")
	}
}

type lateResume struct {
	blockedStart
	closing, releaseClose, replacement chan struct{}
}

func (p lateResume) Open(ctx context.Context, c driver.StartConfig) (driver.RunHandle, error) {
	if c.Incarnation == 0 {
		h, err := p.blockedStart.Open(ctx, c)
		h.(*fakeHandle).beforeClose = func() { close(p.closing); <-p.releaseClose }
		return h, err
	}
	close(p.replacement)
	return nil, errors.New("replacement observed")
}

func TestWakeWaitsForAllDrainingIncarnations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := lateResume{
			blockedStart: blockedStart{entered: make(chan struct{}), cancelled: make(chan struct{}), release: make(chan struct{})},
			closing:      make(chan struct{}), releaseClose: make(chan struct{}), replacement: make(chan struct{}),
		}
		w := newTestWorker(t, p, "")
		releaseOpen := sync.OnceFunc(func() { close(p.release) })
		releaseClose := sync.OnceFunc(func() { close(p.releaseClose) })
		defer releaseOpen()
		defer releaseClose()
		start := func(inc int64) {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.start(t.Context(), &pb.WorkerCommand{Kind: &pb.WorkerCommand_StartRun{StartRun: &pb.StartRunCommand{SessionId: "s", Incarnation: inc, ProfileKey: "test", ResumeNativeId: "same"}}})
		}
		start(0)
		next(t, p.entered)
		if ids := w.registration().LiveRuns; len(ids) != 0 {
			t.Fatalf("unpublished resume advertised as live: %v", ids)
		}
		next(t, p.cancelled)
		start(3)
		w.mu.Lock()
		waiting := w.runs["s"]
		w.mu.Unlock()
		w.stop(t.Context(), "s", 3, "")
		next(t, waiting.done)
		start(5)
		checkBlocked := func() {
			t.Helper()
			synctest.Wait()
			select {
			case <-p.replacement:
				t.Fatal("replacement entered provider before the omitted writer closed")
			default:
			}
		}
		checkBlocked()
		releaseOpen()
		next(t, p.closing)
		checkBlocked()
		releaseClose()
		next(t, p.replacement)
		w.wg.Wait()
	})
}

type blockingClose struct {
	fakeProvider
	entered, release chan struct{}
	starts           chan string
}

func (p blockingClose) Open(ctx context.Context, c driver.StartConfig) (driver.RunHandle, error) {
	p.starts <- c.NativeID
	h, err := p.fakeProvider.Open(ctx, c)
	if c.SessionID == "old" {
		h.(*fakeHandle).beforeClose = func() { close(p.entered); <-p.release }
	}
	return h, err
}

func TestReconnectStopsBeforeResume(t *testing.T) {
	p := blockingClose{entered: make(chan struct{}), release: make(chan struct{}), starts: make(chan string, 2)}
	h := &fakeHub{streams: make(chan *pb.OpenCommandStreamRequest, 2), commands: make(chan *pb.WorkerCommand, 5), results: make(chan *pb.ReportCommandResultRequest, 5), events: make(chan *pb.ReportEventsRequest, 5)}
	_, handler := skidv1connect.NewWorkerServiceHandler(h)
	srv := httptest.NewServer(handler)
	defer srv.Close()
	w := newTestWorker(t, p, srv.URL)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- w.run(ctx) }()
	defer func() {
		cancel()
		if err := next(t, done); !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	}()
	next(t, h.streams)
	start := func(id string) {
		h.commands <- &pb.WorkerCommand{CommandId: "open-" + id, Kind: &pb.WorkerCommand_StartRun{StartRun: &pb.StartRunCommand{SessionId: id, ProfileKey: "test", ResumeNativeId: "same"}}}
	}
	start("old")
	next(t, p.starts)
	next(t, h.results)
	h.commands <- nil
	if s := next(t, h.streams); len(s.LiveRuns) != 1 || s.LiveRuns[0].SessionId != "old" || s.LiveRuns[0].Incarnation != 0 {
		t.Fatal(s)
	}
	h.commands <- &pb.WorkerCommand{CommandId: "stop:old:0", Kind: &pb.WorkerCommand_StopSession{StopSession: &pb.StopSessionCommand{SessionId: "old"}}}
	start("new")
	next(t, p.entered)
	select {
	case <-p.starts:
		close(p.release)
		t.Fatal("resumed while old writer was closing")
	case <-time.After(75 * time.Millisecond):
	}
	close(p.release)
	if native := next(t, p.starts); native != "same" {
		t.Fatal(native)
	}
	for range 2 {
		if r := next(t, h.results); r.ErrorMessage != "" || r.ErrorCode != 0 {
			t.Fatal(r)
		}
	}
}

type processHandle struct {
	*fakeHandle
	pid int
}

func (h processHandle) PID() int { return h.pid }

type processProvider struct{ fakeProvider }

func (p processProvider) Open(ctx context.Context, c driver.StartConfig) (driver.RunHandle, error) {
	cmd := exec.Command("sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	if c.OnStart != nil {
		if err := c.OnStart(cmd.Process.Pid); err != nil {
			return nil, err
		}
		c.OnStart = nil
	}
	h, err := p.fakeProvider.Open(ctx, c)
	return processHandle{h.(*fakeHandle), cmd.Process.Pid}, err
}

func TestReapJournalAfterWorkerCrash(t *testing.T) {
	if cache := os.Getenv("SKID_PR4_CRASH_CACHE"); cache != "" {
		w := newTestWorker(t, processProvider{}, "")
		w.root = filepath.Join(cache, "skid")
		connectWorker(t, w)
		w.command(t.Context(), &pb.WorkerCommand{CommandId: "open", Kind: &pb.WorkerCommand_StartRun{StartRun: &pb.StartRunCommand{SessionId: "crash", ProfileKey: "test"}}})
		<-t.Context().Done()
		return
	}
	w := newTestWorker(t, fakeProvider{}, "")
	peer := exec.Command(os.Args[0], "-test.run=^TestReapJournalAfterWorkerCrash$")
	peer.Env = append(os.Environ(), "SKID_PR4_CRASH_CACHE="+filepath.Dir(w.root))
	if err := peer.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = peer.Process.Kill(); _ = peer.Wait() }()
	var pid int
	for deadline := time.Now().Add(4 * time.Second); pid == 0 && time.Now().Before(deadline); {
		b, _ := os.ReadFile(filepath.Join(w.root, "pgids", "crash-0"))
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
	connectWorker(t, w)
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
