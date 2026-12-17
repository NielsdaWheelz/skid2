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
	"google.golang.org/protobuf/proto"
)

type fakeHandle struct {
	fakeProvider
	beforeClose      func()
	id               string
	seq, incarnation int64
	events           chan *pb.SessionEvent
	done             chan struct{}
}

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
		quota: driver.ReadQuota,
		probe: func(context.Context, driver.Profile) ([]*pb.ModelInfo, error) {
			return []*pb.ModelInfo{{Id: "test-model"}}, nil
		},
		profiles: map[string]profileSlot{profile.Key: {profile, make(chan struct{}, 1)}}, info: []*pb.ProfileInfo{{Key: profile.Key, Provider: profile.Provider}}, runs: map[string]*session{}, draining: map[*session]struct{}{},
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
	skidv1connect.WorkerServiceClient
	streams   chan *pb.OpenCommandStreamRequest
	ackStream <-chan struct{}
	catalogs  chan *pb.UpdateProfilesRequest
	commands  chan *pb.WorkerCommand
	results   chan *pb.ReportCommandResultRequest
	events    chan *pb.ReportEventsRequest
	ackEvents <-chan struct{}
	fences    []string
}

type streamHub struct{ *fakeHub }

func (h streamHub) OpenCommandStream(ctx context.Context, req *connect.Request[pb.OpenCommandStreamRequest], s *connect.ServerStream[pb.OpenCommandStreamResponse]) error {
	h.streams <- req.Msg
	if h.ackStream != nil && !waitFor(ctx, h.ackStream) {
		return ctx.Err()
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
	if h.catalogs != nil {
		select {
		case h.catalogs <- req.Msg:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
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

func TestReadQuotaCommand(t *testing.T) {
	h := &fakeHub{results: make(chan *pb.ReportCommandResultRequest, 1)}
	_, handler := skidv1connect.NewWorkerServiceHandler(streamHub{h})
	server := httptest.NewServer(handler)
	defer server.Close()
	w := newTestWorker(t, fakeProvider{}, server.URL)
	w.boot = "boot"
	read := func(key string) *pb.ReportCommandResultRequest {
		t.Helper()
		w.command(t.Context(), &pb.WorkerCommand{CommandId: "quota", Kind: &pb.WorkerCommand_ReadQuota{ReadQuota: &pb.ReadQuotaCommand{ProfileKey: key}}})
		w.wg.Wait()
		r := next(t, h.results)
		if r.HostId != w.host || r.WorkerBootId != w.boot || r.CommandId != "quota" {
			t.Fatal(r)
		}
		return r
	}
	var probe context.Context
	q := &pb.ProfileQuota{ProfileKey: "test", Provider: pb.Provider_PROVIDER_CODEX, RemainingPercent: new(0.0)}
	var err error
	w.quota = func(ctx context.Context, p driver.Profile) (*pb.ProfileQuota, error) {
		probe = ctx
		if p != w.profiles["test"].Profile || ctx.Err() != nil {
			t.Error(p, ctx.Err())
		}
		return q, err
	}
	if r := read("test"); r.ErrorCode != 0 || !proto.Equal(r.GetQuota(), q) || probe.Err() != context.Canceled {
		t.Fatal(r)
	}
	q.RemainingPercent = nil
	err = &driver.RefusalError{Code: pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED, Message: "signed out"}
	if r := read("test"); r.ErrorCode != pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED || r.ErrorMessage != err.Error() || !proto.Equal(r.GetQuota(), q) {
		t.Fatal(r)
	}
	q, err = nil, errors.New("boom")
	if r := read("test"); r.ErrorCode != pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR || r.Result != nil {
		t.Fatal(r)
	}
	probe = nil
	if r := read("unknown"); r.ErrorCode != pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT || r.ErrorMessage != "unknown profile" || probe != nil {
		t.Fatal(r)
	}
	home := w.profiles["test"].Home
	if err := os.Remove(home); err != nil {
		t.Fatal(err)
	}
	for _, file := range []bool{false, true} {
		if file {
			if err := os.WriteFile(home, nil, 0600); err != nil {
				t.Fatal(err)
			}
		}
		if r := read("test"); r.ErrorCode != pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT || r.ErrorMessage != "profile directory unavailable" || probe != nil {
			t.Fatal(r)
		}
	}
}

func TestReadQuotaShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newTestWorker(t, fakeProvider{}, "")
		ctx, cancel := context.WithCancel(t.Context())
		var probe context.Context
		w.quota = func(ctx context.Context, _ driver.Profile) (*pb.ProfileQuota, error) {
			probe = ctx
			<-ctx.Done()
			return nil, ctx.Err()
		}
		w.command(ctx, &pb.WorkerCommand{CommandId: "quota", Kind: &pb.WorkerCommand_ReadQuota{ReadQuota: &pb.ReadQuotaCommand{ProfileKey: "test"}}})
		synctest.Wait()
		cancel()
		w.wg.Wait()
		if deadline, ok := probe.Deadline(); !ok || time.Until(deadline) != 15*time.Second || probe.Err() != context.Canceled {
			t.Fatal(probe)
		}
	})
}

func TestCatalogPublication(t *testing.T) {
	ack, slow := make(chan struct{}), make(chan struct{})
	probing := make(chan context.Context, 1)
	var calls atomic.Int32
	h := &fakeHub{streams: make(chan *pb.OpenCommandStreamRequest, 2), commands: make(chan *pb.WorkerCommand, 1),
		ackStream: ack, catalogs: make(chan *pb.UpdateProfilesRequest, 2)}
	_, handler := skidv1connect.NewWorkerServiceHandler(streamHub{h})
	server := httptest.NewServer(handler)
	defer server.Close()
	w := newTestWorker(t, fakeProvider{}, server.URL)
	p := driver.Profile{Key: "slow", Home: t.TempDir(), Provider: pb.Provider_PROVIDER_AGY}
	w.profiles[p.Key] = profileSlot{p, make(chan struct{}, 1)}
	w.info = append(w.info, profileInfo(p))
	w.probe = func(ctx context.Context, profile driver.Profile) ([]*pb.ModelInfo, error) {
		calls.Add(1)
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
	if first.CatalogRevision != 0 || len(first.Profiles[0].Models) != 0 || calls.Load() != 0 {
		t.Fatal(first)
	}
	ack <- struct{}{}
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
	// The old hub accepts a change after the worker sampled its registration.
	close(slow)
	full := next(t, h.catalogs)
	if full.CatalogRevision != 2 || full.Profiles[0].Models[0].Id != "test" || full.Profiles[1].Models[0].Id != "slow" {
		t.Fatal(full)
	}
	// A fresh hub only knows the registration. No failed RPC will trigger a retry.
	close(ack)
	if got := next(t, h.catalogs); !proto.Equal(got, full) {
		t.Fatal("stale catalog after restart", got)
	}
	if calls.Load() != 2 {
		t.Fatal("reconnect restarted probes", calls.Load())
	}
}

// The hub tests check that an unregistered host maps HOST_OFFLINE to unavailable.
type restartingHub struct {
	skidv1connect.WorkerServiceClient
	updates []*pb.UpdateProfilesRequest
	reports []*pb.ReportEventsRequest
}

func (h *restartingHub) UpdateProfiles(_ context.Context, req *connect.Request[pb.UpdateProfilesRequest]) (*connect.Response[pb.UpdateProfilesResponse], error) {
	h.updates = append(h.updates, req.Msg)
	if len(h.updates) == 1 {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("host offline"))
	}
	return connect.NewResponse(&pb.UpdateProfilesResponse{}), nil
}

func (h *restartingHub) ReportEvents(_ context.Context, req *connect.Request[pb.ReportEventsRequest]) (*connect.Response[pb.ReportEventsResponse], error) {
	h.reports = append(h.reports, req.Msg)
	if len(h.reports) == 1 {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("host offline"))
	}
	return connect.NewResponse(&pb.ReportEventsResponse{}), nil
}

func TestHostOfflineRetriesCatalogAndEvents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := new(restartingHub)
		w := newTestWorker(t, fakeProvider{}, "")
		w.client, w.boot = h, "survivor"
		go w.refreshCatalog(t.Context(), make(chan struct{}, 1))
		event := &pb.SessionEvent{SessionId: "s", WorkerSeq: 17, Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Text: "durable"}}}
		w.deliver(t.Context(), &session{}, []*pb.SessionEvent{event})
		synctest.Wait()
		if len(h.updates) != 2 || h.updates[1].WorkerBootId != w.boot || h.updates[1].CatalogRevision != 1 || h.updates[1].Profiles[0].Models[0].Id != "test-model" {
			t.Fatal("lost catalog", h.updates)
		}
		if len(h.reports) != 2 || h.reports[1].WorkerBootId != w.boot || !proto.Equal(h.reports[1].Events[0], event) {
			t.Fatal("lost event", h.reports)
		}
	})
}

func TestProfileRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newTestWorker(t, fakeProvider{}, "")
		w.client = &flakyResults{attempts: map[string]int{}}
		signedOut := &driver.RefusalError{Code: pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED}
		w.quota = func(context.Context, driver.Profile) (*pb.ProfileQuota, error) { return nil, signedOut }
		var calls atomic.Int32
		w.probe = func(ctx context.Context, p driver.Profile) ([]*pb.ModelInfo, error) {
			if d, ok := ctx.Deadline(); !ok || time.Until(d) != 10*time.Second {
				t.Errorf("missing probe timeout: %v", d)
			}
			switch calls.Add(1) {
			case 1, 3, 6:
				return []*pb.ModelInfo{{Id: "live"}}, nil
			case 4:
				return nil, signedOut
			default:
				return nil, errors.New("transient")
			}
		}
		go w.refreshProfile(t.Context(), 0, w.info[0], make(chan struct{}, 1))
		advance := func(delay time.Duration, probes int32, revision int64) *pb.ProfileInfo {
			t.Helper()
			time.Sleep(delay)
			synctest.Wait()
			q := w.registration()
			if calls.Load() != probes || q.CatalogRevision != revision {
				t.Fatalf("got %d probes, registration %v", calls.Load(), q)
			}
			return q.Profiles[0]
		}
		first := advance(0, 1, 1)
		advance(time.Hour-time.Second, 1, 1)
		advance(time.Second, 2, 1)
		advance(29*time.Second, 2, 1)
		advance(time.Second, 3, 1)
		w.command(t.Context(), &pb.WorkerCommand{CommandId: "quota", Kind: &pb.WorkerCommand_ReadQuota{ReadQuota: &pb.ReadQuotaCommand{ProfileKey: "test"}}})
		if p := advance(0, 4, 2); p.UnavailableReason != "signed out" || len(p.Models) != 0 || first.Models[0].Id != "live" {
			t.Fatal("sign-out should clear only the new snapshot", p)
		}
		advance(5*time.Minute-time.Second, 4, 2)
		if p := advance(time.Second, 5, 2); p.UnavailableReason != "signed out" {
			t.Fatal("transient error cleared sign-out", p)
		}
		if p := advance(30*time.Second, 6, 3); p.UnavailableReason != "" || len(p.Models) != 1 {
			t.Fatal("sign-in did not restore profile", p)
		}
		home := w.profiles["test"].Home
		if err := os.Remove(home); err != nil {
			t.Fatal(err)
		}
		if p := advance(time.Hour, 6, 4); len(p.Models) != 0 || p.UnavailableReason == "" {
			t.Fatal("missing profile still advertised", p)
		}
		if err := os.Mkdir(home, 0700); err != nil {
			t.Fatal(err)
		}
		if p := advance(5*time.Minute, 7, 5); p.UnavailableReason != "" {
			t.Fatal("profile did not recover", p)
		}
	})
}

func TestWorkerReconnectAndAttachments(t *testing.T) {
	h := &fakeHub{streams: make(chan *pb.OpenCommandStreamRequest, 4), commands: make(chan *pb.WorkerCommand, 16), results: make(chan *pb.ReportCommandResultRequest, 16),
		events: make(chan *pb.ReportEventsRequest, 16)}
	_, handler := skidv1connect.NewWorkerServiceHandler(streamHub{h})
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
	if home, _ := os.UserHomeDir(); first.MachineId != detectMachineID() || first.HomeDir != home {
		t.Fatal("wrong machine id or home at registration", first)
	}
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
	if rec.MachineId != first.MachineId || len(rec.LiveRuns) != 1 || rec.LiveRuns[0].SessionId != "run" || rec.LiveRuns[0].Incarnation != 31 || rec.WorkerBootId != first.WorkerBootId {
		t.Fatal(rec)
	}
	command(stop("run", 0), 0) // a late birth stop must leave incarnation 31 usable
	command(stop("run", 15), 0)
	for i, effort := range []*string{nil, new(""), new("low")} {
		send := &pb.WorkerCommand{CommandId: fmt.Sprintf("send-%d", i), Kind: &pb.WorkerCommand_SendInput{SendInput: &pb.SendInputCommand{
			SessionId: "run", Text: "next", Model: "other", Effort: effort,
		}}}
		if res := command(send, 0); res.GetTurnId() != "turn" {
			t.Fatal(res)
		}
		if m := next(t, p.sent); m.Model != "other" || m.Text != "next" ||
			(m.Effort == nil) != (effort == nil) || effort != nil && *m.Effort != *effort {
			t.Fatal(m)
		}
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
		r := &session{sessionID: "s", ctx: ctx, cancel: cancel, incarnation: 31, writerDone: make(chan struct{}), eventsDone: make(chan struct{})}
		w := &worker{client: client, runs: map[string]*session{"s": r}, draining: map[*session]struct{}{r: {}}}
		w.stop(t.Context(), "s", 0, "stop:s:0")
		w.wg.Wait()
		if ctx.Err() != nil || client.attempts["stop:s:0"] != 2 {
			t.Fatalf("birth stop on incarnation 31: %v, receipts %v", ctx.Err(), client.attempts)
		}
		w.report(t.Context(), &pb.ReportCommandResultRequest{CommandId: "input"}, nil)
		w.wg.Wait()
		if client.attempts["input"] != 1 {
			t.Fatal(client.attempts)
		}
	})
}

// Once stop is acknowledged the hub may finish the session with reason "stopped".
func TestStopReceiptWaitsForExitReport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ack := make(chan struct{})
		release := sync.OnceFunc(func() { close(ack) })
		h := &fakeHub{results: make(chan *pb.ReportCommandResultRequest, 2), events: make(chan *pb.ReportEventsRequest, 1), ackEvents: ack, fences: []string{"s"}}
		defer release()
		w := newTestWorker(t, fakeProvider{}, "")
		w.client = h
		w.command(t.Context(), &pb.WorkerCommand{CommandId: "open", Kind: &pb.WorkerCommand_StartRun{StartRun: &pb.StartRunCommand{SessionId: "s", ProfileKey: "test"}}})
		next(t, h.results)
		w.command(t.Context(), &pb.WorkerCommand{CommandId: "stop:s:0", Kind: &pb.WorkerCommand_StopSession{StopSession: &pb.StopSessionCommand{SessionId: "s"}}})
		if event := next(t, h.events).Events[0]; event.GetSessionExited().GetReason() != "exit 0" {
			t.Fatal(event)
		}
		synctest.Wait()
		if live := w.registration().LiveRuns; len(live) != 1 || live[0].SessionId != "s" || live[0].Incarnation != 0 {
			t.Fatal("draining published run omitted from reconnect inventory", live)
		}
		// The hub has committed the exit and requested a wake, but the response
		// fencing the old run is still in flight.
		w.command(t.Context(), &pb.WorkerCommand{CommandId: "wake", Kind: &pb.WorkerCommand_StartRun{StartRun: &pb.StartRunCommand{SessionId: "s", Incarnation: 4, ProfileKey: "test", ResumeNativeId: "same"}}})
		if r := next(t, h.results); r.CommandId != "wake" || r.ErrorCode != 0 {
			t.Fatal(r)
		}
		synctest.Wait()
		if len(h.results) != 0 {
			t.Fatal("receipt before exit was acknowledged", <-h.results)
		}
		release()
		if r := next(t, h.results); r.CommandId != "stop:s:0" || r.ErrorCode != 0 {
			t.Fatal(r)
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
	})
}

func connectWorker(t *testing.T, w *worker) {
	t.Helper()
	h := &fakeHub{streams: make(chan *pb.OpenCommandStreamRequest, 1)}
	_, handler := skidv1connect.NewWorkerServiceHandler(streamHub{h})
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
	if err := os.WriteFile(filepath.Join(w.root, "pgids", "abandoned"), []byte(strconv.Itoa(cmd.Process.Pid)), 0600); err != nil {
		t.Fatal(err)
	}
	connectWorker(t, w)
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

func TestWorkerCWD(t *testing.T) {
	dir := t.TempDir()
	w := newTestWorker(t, fakeProvider{}, "")
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if profileInfo(driver.Profile{Home: file}).UnavailableReason == "" {
		t.Fatal("regular file advertised as a profile directory")
	}
	for _, tc := range []struct {
		cwd      string
		worktree bool
	}{
		{filepath.Join(dir, "missing"), true},
		{filepath.Join(dir, "missing"), false},
		{file, false},
	} {
		start := &pb.StartRunCommand{SessionId: "test", ProfileKey: "test", Cwd: tc.cwd, CreateWorktree: tc.worktree}
		cmd := &pb.WorkerCommand{Kind: &pb.WorkerCommand_StartRun{StartRun: start}}
		_, _, err := w.runSession(t.Context(), &session{ctx: t.Context(), dir: t.TempDir()}, cmd, nil)
		if driver.ErrorCode(err) != pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT || err.Error() != "working directory unavailable: "+tc.cwd {
			t.Fatal(err)
		}
	}
}

func TestReadDiffFilesOnly(t *testing.T) {
	dir := t.TempDir()
	// Only the repository metadata and porcelain commands are allowed.
	const git = `#!/bin/sh
cd "$3" || exit 1
shift 3
case "$*" in
  "rev-parse --is-inside-work-tree") echo true ;;
  "rev-parse --show-toplevel") pwd ;;
  "branch --show-current") echo main ;;
  "status --porcelain=v1 -z") cat status ;;
  *) exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(git), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	for _, n := range []int{1, 2001} {
		if err := os.WriteFile(filepath.Join(dir, "status"), []byte(strings.Repeat(" M file\x00", n)), 0600); err != nil {
			t.Fatal(err)
		}
		d, err := readDiff(t.Context(), dir, "", true)
		if err != nil || d.Branch != "main" || len(d.Files) != min(n, 2000) || d.Files[0].Path != "file" ||
			d.Truncated != (n > 2000) || d.UnifiedDiff != "" {
			t.Fatalf("files=%d, truncated=%v, error=%v", len(d.GetFiles()), d.GetTruncated(), err)
		}
	}
}

func testGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %v %s", args, err, out)
	}
	return string(out)
}

func TestDiffAndWorktree(t *testing.T) {
	ctx := t.Context()
	t.Setenv("LC_ALL", "C")
	t.Setenv("GIT_GLOB_PATHSPECS", "1")
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(base, "repo\nwith space ")
	sub := filepath.Join(dir, "sub")
	if err := os.MkdirAll(sub, 0700); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) { testGit(t, dir, args...) }
	diff := func(path string) *pb.DiffPayload {
		t.Helper()
		d, err := readDiff(ctx, sub, path, false)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	if diff("").IsGitRepo {
		t.Fatal("non-git dir")
	}
	if _, err := CreateWorktree(ctx, sub, "session"); err == nil || !strings.Contains(err.Error(), "not a git repository") {
		t.Fatal("missing git stderr", err)
	}
	git("init", "-b", "trunk")
	git("config", "diff.relative", "true")
	git("config", "diff.noprefix", "true")
	git("config", "core.autocrlf", "true")
	write := func(name, s string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("file[1]", "base\n")
	write("file1", "other\n")
	git("add", ".")
	if d := diff(""); !d.IsGitRepo || d.Branch != "trunk" || d.RepoRoot != dir || !strings.Contains(d.UnifiedDiff, "+base") {
		t.Fatal(d)
	}
	git("-c", "user.name=test", "-c", "user.email=test@example.invalid", "commit", "-m", "first")
	write("file[1]", "changed\n")
	git("rm", "file1")
	write("new\nfile", "fresh\n")
	d := diff("file[1]")
	if len(d.Files) != 3 || !proto.Equal(d.Files[0], &pb.DiffFile{Status: "D ", Path: "file1", IsDeleted: true}) ||
		!proto.Equal(d.Files[1], &pb.DiffFile{Status: " M", Path: "file[1]"}) ||
		!proto.Equal(d.Files[2], &pb.DiffFile{Status: "??", Path: "new\nfile"}) ||
		!strings.Contains(d.UnifiedDiff, "diff --git a/file[1] b/file[1]") || strings.Contains(d.UnifiedDiff, "-other") {
		t.Fatal(d)
	}
	if d := diff("new\nfile"); !strings.Contains(d.UnifiedDiff, "diff --git \"a/new\\nfile\" \"b/new\\nfile\"") || !strings.Contains(d.UnifiedDiff, "+fresh") || strings.Contains(d.UnifiedDiff, "+changed") {
		t.Fatal(d)
	}
	write("-", "dash\n")
	if d := diff("-"); !strings.Contains(d.UnifiedDiff, "diff --git a/./- b/./-") || !strings.Contains(d.UnifiedDiff, "+dash") {
		t.Fatal(d)
	}
	write("cached", "keep\n")
	git("add", "cached")
	git("-c", "user.name=test", "-c", "user.email=test@example.invalid", "commit", "-m", "second")
	git("rm", "--cached", "cached")
	if d := diff("cached"); !strings.Contains(d.UnifiedDiff, "-keep") {
		t.Fatal(d)
	}
	for _, path := range []string{"../escape", "/absolute", "a\x00b"} {
		if _, err := readDiff(ctx, sub, path, false); driver.ErrorCode(err) != pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT {
			t.Fatalf("path %q: %v", path, err)
		}
	}

	worktree, err := CreateWorktree(ctx, sub, "session")
	if err != nil || worktree != filepath.Join(dir, ".skid-worktrees", "session") {
		t.Fatalf("%q %v", worktree, err)
	}
	if _, err = CreateWorktree(ctx, dir, "../escape"); err == nil {
		t.Fatal("invalid worktree id accepted")
	}
	write("file[1]", strings.Repeat("abcdefghijklmnopqrstuvwxyz\n", 30000))
	if d := diff(""); !d.Truncated || len(d.UnifiedDiff) != 512<<10 {
		t.Fatalf("truncation=%v len=%d", d.Truncated, len(d.UnifiedDiff))
	}
	if err := os.Remove(sub); err != nil {
		t.Fatal(err)
	}
	if _, err := readDiff(ctx, sub, "", false); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("deleted cwd: %v", err)
	}
}

func TestUnpublishedWorktreeCleanup(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0700); err != nil {
			t.Fatal(err)
		}
	}
	testGit(t, dir, "init", "-b", "trunk")
	write(".gitattributes", "file filter=hold\n")
	write("file", "checkout\n")
	testGit(t, dir, "add", ".")
	testGit(t, dir, "-c", "user.name=test", "-c", "user.email=test@example.invalid", "commit", "-m", "base")
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("REAL_GIT", realGit)
	t.Setenv("REPO", dir)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	write("git", `#!/bin/sh
case "$4" in
  add)
    export ADD_PID=$$
    if [ "$STAGE" = "after checkout" ]; then
      "$REAL_GIT" "$@" || exit 1
      touch "$REPO/$STAGE"
      exec sleep 30
    fi ;;
  remove)
    if [ "$STAGE" = "before publish" ]; then
      touch "$REPO/$STAGE"
      while [ -f "$REPO/$STAGE" ]; do sleep 0.01; done
      "$REAL_GIT" "$@" || exit 1
      echo "cleanup error" >&2
      exit 1
    fi ;;
esac
exec "$REAL_GIT" "$@"
`)
	for _, stage := range []string{"failed open", "before publish", "after checkout", "mid checkout"} {
		t.Run(stage, func(t *testing.T) {
			t.Setenv("STAGE", stage)
			marker := filepath.Join(dir, stage)
			wait := func() {
				t.Helper()
				for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
					if _, err := os.Stat(marker); err == nil {
						return
					}
					time.Sleep(5 * time.Millisecond)
				}
				t.Fatal("waiting for", stage)
			}
			h := &fakeHub{results: make(chan *pb.ReportCommandResultRequest, 3), events: make(chan *pb.ReportEventsRequest, 1)}
			w := newTestWorker(t, fakeProvider{}, "")
			w.client = h
			tree := filepath.Join(dir, ".skid-worktrees", "s")
			w.open = func(ctx context.Context, c driver.StartConfig) (driver.RunHandle, error) {
				if c.SessionID != "s" {
					return fakeProvider{}.Open(ctx, c)
				}
				if c.CWD != tree || strings.HasSuffix(stage, "checkout") {
					t.Error("unexpected open", c.CWD)
				}
				if stage == "failed open" {
					return nil, errors.New("open failed")
				}
				handle, err := fakeProvider{}.Open(ctx, c)
				handle.(*fakeHandle).beforeClose = func() {
					if _, err := os.Stat(tree); err != nil {
						t.Error("worktree removed before close", err)
					}
				}
				w.stop(t.Context(), "s", 0, "stop:s:0")
				return handle, err
			}
			if stage == "mid checkout" {
				// An uncooperative child holds stdout/stderr and leaves git's initializing lock on SIGKILL.
				testGit(t, dir, "config", "filter.hold.smudge", `touch "$REPO/$STAGE"; sleep 30; cat`)
			}
			start := &pb.StartRunCommand{SessionId: "s", ProfileKey: "test", Cwd: dir, CreateWorktree: true}
			w.command(t.Context(), &pb.WorkerCommand{CommandId: "start", Kind: &pb.WorkerCommand_StartRun{StartRun: start}})
			switch stage {
			case "after checkout", "mid checkout":
				wait()
				if _, err := os.Stat(tree); err != nil {
					t.Fatal(err)
				}
				w.stop(t.Context(), "s", 0, "")
			case "before publish":
				wait()
				w.command(t.Context(), &pb.WorkerCommand{CommandId: "wake", Kind: &pb.WorkerCommand_StartRun{StartRun: &pb.StartRunCommand{SessionId: "other", ProfileKey: "test", ResumeNativeId: "same", Incarnation: 1}}})
				if r := next(t, h.results); r.CommandId != "wake" || r.ErrorCode != 0 {
					t.Fatal("only the wake may finish during cleanup", r)
				}
				w.stop(t.Context(), "other", 1, "")
				if err := os.Remove(marker); err != nil {
					t.Fatal(err)
				}
			}
			r := next(t, h.results)
			if _, err := os.Stat(tree); !errors.Is(err, os.ErrNotExist) || strings.Contains(testGit(t, dir, "worktree", "list", "--porcelain"), tree) {
				t.Fatal("worktree survived failure report", err, r)
			}
			if stage == "before publish" {
				other := next(t, h.results)
				if r.CommandId == "stop:s:0" {
					r, other = other, r
				}
				if other.CommandId != "stop:s:0" || other.ErrorCode == 0 || !strings.Contains(other.ErrorMessage, "cleanup error") || !strings.Contains(r.ErrorMessage, "cleanup error") {
					t.Fatal("lost cleanup error", r, other)
				}
			}
			if r.CommandId != "start" || r.ErrorCode == 0 || (stage == "failed open" && r.ErrorMessage != "open failed") {
				t.Fatal(r)
			}
			w.wg.Wait()
		})
	}
}

func TestFailedInitialTurnCleansUp(t *testing.T) {
	p := fakeProvider{sendErr: errors.New("prompt refused"), sent: make(chan driver.TurnInput, 1)}
	h := &fakeHub{results: make(chan *pb.ReportCommandResultRequest, 2), events: make(chan *pb.ReportEventsRequest, 2)}
	_, handler := skidv1connect.NewWorkerServiceHandler(streamHub{h})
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

func TestWakeWaitsForAllDrainingIncarnations(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		t.Run(fmt.Sprintf("reverse=%v", reverse), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := &fakeHub{results: make(chan *pb.ReportCommandResultRequest, 4)}
				w := newTestWorker(t, fakeProvider{}, "")
				w.client = h
				opened := make(chan int64, 2)
				releaseOpen0, releaseClose0 := make(chan struct{}), make(chan struct{})
				releaseOpen3 := make(chan struct{})
				w.open = func(ctx context.Context, c driver.StartConfig) (driver.RunHandle, error) {
					opened <- c.Incarnation
					switch c.Incarnation {
					case 0:
						<-releaseOpen0
						handle, err := fakeProvider{}.Open(ctx, c)
						handle.(*fakeHandle).beforeClose = func() { <-releaseClose0 }
						return handle, err
					case 3:
						if reverse {
							<-releaseOpen3
						}
						return nil, errors.New("replacement observed")
					default:
						return nil, errors.New("replacement observed")
					}
				}
				start := func(inc int64) {
					cmd := &pb.StartRunCommand{SessionId: "s", Incarnation: inc, ProfileKey: "test", ResumeNativeId: "same"}
					w.command(t.Context(), &pb.WorkerCommand{CommandId: fmt.Sprint(inc), Kind: &pb.WorkerCommand_StartRun{StartRun: cmd}})
				}
				start(0)
				next(t, opened)
				first := w.runs["s"]
				if ids := w.registration().LiveRuns; len(ids) != 0 {
					t.Fatal("unpublished resume advertised as live", ids)
				}
				next(t, first.ctx.Done())
				start(3)
				if reverse {
					close(releaseOpen0)
					close(releaseClose0)
					if inc := next(t, opened); inc != 3 {
						t.Fatal(inc)
					}
					w.stop(t.Context(), "s", 3, "stop:s:3")
					if r := next(t, h.results); r.CommandId != "0" || r.ErrorCode == 0 {
						t.Fatal("expected cancelled s:0", r)
					}
					synctest.Wait()
					if len(h.results) != 0 {
						t.Fatal("stop:s:3 confirmed before s:3 finished")
					}
					close(releaseOpen3)
					w.wg.Wait()
					want := map[string]bool{"3": true, "stop:s:3": false}
					for range 2 {
						r := next(t, h.results)
						if failed, ok := want[r.CommandId]; !ok || failed != (r.ErrorCode != 0) {
							t.Fatal(r)
						}
						delete(want, r.CommandId)
					}
					return
				}
				w.stop(t.Context(), "s", 3, "stop:s:3")
				if r := next(t, h.results); r.CommandId != "3" || r.ErrorCode == 0 {
					t.Fatal("expected cancelled s:3", r)
				}
				start(5)
				for _, release := range []chan struct{}{releaseOpen0, releaseClose0} {
					synctest.Wait()
					if len(h.results) != 0 || len(opened) != 0 {
						t.Fatal("stop:s:3 confirmed or s:5 opened before s:0 closed")
					}
					close(release)
				}
				w.wg.Wait()
				if inc := next(t, opened); inc != 5 {
					t.Fatal(inc)
				}
				want := map[string]bool{"0": true, "5": true, "stop:s:3": false}
				for range 3 {
					r := next(t, h.results)
					if failed, ok := want[r.CommandId]; !ok || failed != (r.ErrorCode != 0) {
						t.Fatal(r)
					}
					delete(want, r.CommandId)
				}
			})
		})
	}
}

func TestReconnectStopsBeforeResume(t *testing.T) {
	entered, unblock := make(chan struct{}), make(chan struct{})
	starts := make(chan string, 2)
	h := &fakeHub{streams: make(chan *pb.OpenCommandStreamRequest, 2), commands: make(chan *pb.WorkerCommand, 5), results: make(chan *pb.ReportCommandResultRequest, 5), events: make(chan *pb.ReportEventsRequest, 5)}
	_, handler := skidv1connect.NewWorkerServiceHandler(streamHub{h})
	srv := httptest.NewServer(handler)
	defer srv.Close()
	w := newTestWorker(t, fakeProvider{}, srv.URL)
	w.control = driver.ControlEndpoint{Binary: "/bin/skid", HubURL: "unix:///tmp/hub.sock"}
	w.open = func(ctx context.Context, c driver.StartConfig) (driver.RunHandle, error) {
		if c.Control != w.control {
			t.Errorf("lost control endpoint: %v", c.Control)
		}
		starts <- c.NativeID
		handle, err := fakeProvider{}.Open(ctx, c)
		if c.SessionID == "old" {
			handle.(*fakeHandle).beforeClose = func() { close(entered); <-unblock }
		}
		return handle, err
	}
	w.profiles["other"] = profileSlot{Profile: driver.Profile{Key: "other", Home: t.TempDir()}}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- w.run(ctx) }()
	release := sync.OnceFunc(func() { close(unblock) })
	defer func() {
		release()
		cancel()
		if err := next(t, done); !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	}()
	next(t, h.streams)
	start := func(id, profile, native string) {
		h.commands <- &pb.WorkerCommand{CommandId: "open-" + id, Kind: &pb.WorkerCommand_StartRun{StartRun: &pb.StartRunCommand{SessionId: id, ProfileKey: profile, ResumeNativeId: native}}}
	}
	start("old", "test", "same")
	next(t, starts)
	next(t, h.results)
	h.commands <- nil
	if s := next(t, h.streams); len(s.LiveRuns) != 1 || s.LiveRuns[0].SessionId != "old" || s.LiveRuns[0].Incarnation != 0 {
		t.Fatal(s)
	}
	h.commands <- &pb.WorkerCommand{CommandId: "stop:old:0", Kind: &pb.WorkerCommand_StopSession{StopSession: &pb.StopSessionCommand{SessionId: "old"}}}
	next(t, entered)
	start("new", "test", "same")
	start("birth", "test", "")
	if native := next(t, starts); native != "" {
		t.Fatal("expected independent birth", native)
	}
	start("independent", "other", "different")
	if native := next(t, starts); native != "different" {
		t.Fatal("expected independent wake", native)
	}
	select {
	case <-starts:
		t.Fatal("resumed while old writer was closing")
	case <-time.After(75 * time.Millisecond):
	}
	release()
	if native := next(t, starts); native != "same" {
		t.Fatal(native)
	}
	for range 4 {
		if r := next(t, h.results); r.ErrorMessage != "" || r.ErrorCode != 0 {
			t.Fatal(r)
		}
	}
}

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
	return p.fakeProvider.Open(ctx, c)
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
