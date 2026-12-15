//go:build darwin

package server

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	rpc "github.com/NielsdaWheelz/skid2/gen/skid/v1/skidv1connect"
	"github.com/NielsdaWheelz/skid2/internal/hub"
	"github.com/NielsdaWheelz/skid2/internal/store"
	"google.golang.org/protobuf/proto"
)

func TestSwiftWire(t *testing.T) {
	if os.Getenv("SKID_SWIFT_WIRE") != "1" {
		t.Skip("set SKID_SWIFT_WIRE=1 to run the Swift package tests")
	}
	const sessionID = "swift-wire"
	seed := &pb.SessionEvent{SessionId: sessionID, Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Text: "seed"}}}
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	})
	err = st.WriteTx(t.Context(), func(tx *store.Tx) (func(), error) {
		req := &pb.StartSessionRequest{HostId: "laptop", ProfileKey: "local", Cwd: "/"}
		if err := tx.CreateSession(sessionID, req, pb.Provider_PROVIDER_CODEX, "original"); err != nil {
			return nil, err
		}
		_, err := tx.AppendEvent(seed)
		return nil, err
	})
	if err != nil {
		t.Fatal(err)
	}
	h := hub.New(st)
	who := func(context.Context, string) (string, error) { return "me", nil }
	unauthed, _ := newHTTPHub(t, nil, who)
	authed := newHandler(h, []string{"me"}, who)
	cancelled := make(chan struct{})
	markCancelled := sync.OnceFunc(func() { close(cancelled) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authed.ServeHTTP(w, r)
		if r.URL.Path == rpc.SkidServiceSubscribeEventsProcedure {
			select {
			case <-r.Context().Done():
				markCancelled()
			default:
			}
		}
	}))
	t.Cleanup(srv.Close)

	msg, err := proto.Marshal(&pb.SubscribeEventsResponse{Update: &pb.SubscribeEventsResponse_Event{Event: seed}})
	if err != nil {
		t.Fatal(err)
	}
	frame := append(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(msg))), msg...)
	raw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/forbidden" + rpc.SkidServiceGetSnapshotProcedure, "/forbidden" + rpc.SkidServiceSubscribeEventsProcedure:
			http.Error(w, "browser origin forbidden", http.StatusForbidden)
		case "/truncated" + rpc.SkidServiceSubscribeEventsProcedure:
			w.Header().Set("Content-Type", "application/connect+proto")
			if _, err := w.Write(frame); err != nil {
				t.Error(err)
				return
			}
			w.(http.Flusher).Flush()
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_ = conn.Close()
		case "/chunked" + rpc.SkidServiceSubscribeEventsProcedure:
			body, err := io.ReadAll(r.Body)
			if err != nil || !bytes.Equal(body, []byte{0, 0, 0, 0, 0}) {
				t.Errorf("default subscription envelope: %x, %v", body, err)
			}
			select {
			case <-cancelled:
			case <-r.Context().Done():
				return
			case <-time.After(5 * time.Second):
				t.Error("Swift kept the live subscription open after consumer cancellation")
				return
			}
			w.Header().Set("Content-Type", "application/connect+proto")
			for _, b := range append(bytes.Clone(frame), 2, 0, 0, 0, 2, '{', '}') {
				if _, err := w.Write([]byte{b}); err != nil {
					t.Error(err)
					return
				}
				w.(http.Flusher).Flush()
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(raw.Close)
	storeURL := newStoreWireServer(t)
	cmd := exec.CommandContext(t.Context(), "swift", "test", "--package-path", "../../macos", "--disable-xctest", "--only-use-versions-from-resolved-file")
	cmd.Env = append(os.Environ(), "SKID_TEST_HUB_URL="+srv.URL, "SKID_TEST_UNAUTH_HUB_URL="+unauthed.URL,
		"SKID_TEST_STORE_HUB_URL="+storeURL, "SKID_TEST_RAW_URL="+raw.URL, "SKID_TEST_SESSION_ID="+sessionID)
	out, err := cmd.CombinedOutput()
	t.Logf("swift test:\n%s", out)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-cancelled:
	default:
		t.Fatal("Go never observed a cancelled SubscribeEvents request")
	}
}

// Gate actual RPCs at their boundaries. Every frame and history page comes from the hub.
type storeWireHub struct {
	*hub.Hub
	t                    *testing.T
	first                atomic.Bool
	drop                 chan context.CancelFunc
	disconnected, resume chan struct{}
	arm, olderA, readB   chan struct{}
	mu                   sync.Mutex
	pages                [][2]int64 // (before, after) for initial backfill and catchup
}

func (h *storeWireHub) SubscribeEvents(ctx context.Context, req *connect.Request[pb.SubscribeEventsRequest], stream *connect.ServerStream[pb.SubscribeEventsResponse]) error {
	if h.first.CompareAndSwap(false, true) {
		ctx, cancel := context.WithCancel(ctx)
		defer close(h.disconnected)
		defer cancel()
		h.drop <- cancel
		return h.Hub.SubscribeEvents(ctx, req, stream)
	}
	select {
	case <-h.resume:
		return h.Hub.SubscribeEvents(ctx, req, stream)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (h *storeWireHub) GetEvents(ctx context.Context, req *connect.Request[pb.GetEventsRequest]) (*connect.Response[pb.GetEventsResponse], error) {
	res, err := h.Hub.GetEvents(ctx, req)
	if err != nil {
		return nil, err
	}
	q := req.Msg
	select {
	case <-h.arm:
		switch {
		case q.SessionId == "a" && q.BeforeSeq > 0 && q.BeforeSeq < math.MaxInt64:
			close(h.olderA)
			// Keep the completed page until B reads, even if Swift cancels A.
			select {
			case <-h.readB:
			case <-h.t.Context().Done():
			}
		case q.SessionId == "b":
			// B may return only once the held A page has received its release.
			select {
			case h.readB <- struct{}{}:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	default:
		h.mu.Lock()
		if q.SessionId != "a" || q.Limit != 4 {
			h.t.Errorf("unexpected history request: %v", q)
		}
		h.pages = append(h.pages, [2]int64{q.BeforeSeq, q.AfterSeq})
		h.mu.Unlock()
	}
	return res, nil
}

func newStoreWireServer(t *testing.T) string {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	})
	err = st.WriteTx(t.Context(), func(tx *store.Tx) (func(), error) {
		req := &pb.StartSessionRequest{HostId: "laptop", ProfileKey: "local", Cwd: "/"}
		for _, id := range []string{"a", "b"} {
			if err := tx.CreateSession(id, req, pb.Provider_PROVIDER_CODEX, "session "+id); err != nil {
				return nil, err
			}
			if _, err := tx.Activate(id, false); err != nil {
				return nil, err
			}
			count := 15
			if id == "b" {
				count = 2
			}
			for i := range count {
				msg := &pb.MessageEvent{Role: pb.MessageRole_MESSAGE_ROLE_ASSISTANT, Text: fmt.Sprint(i + 1)}
				e := &pb.SessionEvent{SessionId: id, WorkerSeq: int64(i + 1), Payload: &pb.SessionEvent_Message{Message: msg}}
				if id == "a" && i == 0 {
					e.Payload = &pb.SessionEvent_Error{Error: &pb.ErrorEvent{Message: "historical error"}}
				}
				if id == "b" && i == 0 {
					e.Payload = &pb.SessionEvent_NativeIdBound{NativeIdBound: &pb.NativeIdBoundEvent{NativeId: "thread-b"}}
				}
				if _, err := tx.AppendEvent(e); err != nil {
					return nil, err
				}
			}
		}
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	realHub := hub.New(st)
	h := &storeWireHub{Hub: realHub, t: t, drop: make(chan context.CancelFunc, 1), disconnected: make(chan struct{}), resume: make(chan struct{}),
		arm: make(chan struct{}), olderA: make(chan struct{}), readB: make(chan struct{})}
	mux := http.NewServeMux()
	mux.Handle(rpc.NewSkidServiceHandler(h))
	mux.Handle(rpc.NewWorkerServiceHandler(realHub))
	mux.HandleFunc("POST /drop", func(w http.ResponseWriter, r *http.Request) {
		select {
		case cancel := <-h.drop:
			cancel()
		case <-r.Context().Done():
			return
		}
		select {
		case <-h.disconnected:
		case <-r.Context().Done():
		}
	})
	mux.HandleFunc("POST /resume", func(http.ResponseWriter, *http.Request) { close(h.resume) })
	mux.HandleFunc("POST /arm", func(w http.ResponseWriter, _ *http.Request) {
		h.mu.Lock()
		defer h.mu.Unlock()
		want := [][2]int64{{math.MaxInt64, 0}, {12, 0}, {8, 0}, {4, 0}, {0, 19}}
		if !slices.Equal(h.pages, want) {
			t.Errorf("history cursors (before, after): got %v, want %v", h.pages, want)
		}
		close(h.arm)
	})
	mux.HandleFunc("POST /older-a", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-h.olderA:
		case <-r.Context().Done():
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	ctx := t.Context()
	worker := rpc.NewWorkerServiceClient(srv.Client(), srv.URL)
	stream, err := worker.OpenCommandStream(ctx, connect.NewRequest(&pb.OpenCommandStreamRequest{
		HostId: "laptop", WorkerBootId: "boot", LiveRuns: []*pb.LiveRun{{SessionId: "a"}, {SessionId: "b"}},
		Profiles: []*pb.ProfileInfo{{Key: "local", Provider: pb.Provider_PROVIDER_CODEX}, {Key: "retired", Provider: pb.Provider_PROVIDER_CODEX}},
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stream.Close() })
	if !stream.Receive() || stream.Msg().Command != nil {
		t.Fatal("worker registration", stream.Msg(), stream.Err())
	}
	var wg sync.WaitGroup
	t.Cleanup(wg.Wait)
	wg.Go(func() { realHub.RunQuota(ctx) })
	wg.Go(func() {
		for stream.Receive() {
			cmd := stream.Msg().Command
			if cmd.GetStopSession() != nil {
				continue // Swift reports the exit itself.
			}
			res := &pb.ReportCommandResultRequest{HostId: "laptop", WorkerBootId: "boot", CommandId: cmd.CommandId}
			run := cmd.GetStartRun()
			switch {
			case cmd.GetReadQuota() != nil:
				res.Result = &pb.ReportCommandResultRequest_Quota{Quota: &pb.ProfileQuota{ProfileKey: cmd.GetReadQuota().ProfileKey, Provider: pb.Provider_PROVIDER_CODEX, State: pb.QuotaState_QUOTA_STATE_READY}}
			case run != nil && run.SessionId == "b" && run.ResumeNativeId == "thread-b" && run.InitialPrompt == "continue" && run.Incarnation == 26 && run.BaseWorkerSeq == 3:
				res.Result = &pb.ReportCommandResultRequest_TurnId{TurnId: "wake"}
			default:
				t.Errorf("unexpected wake command: %v", cmd)
			}
			_, err := worker.ReportCommandResult(ctx, connect.NewRequest(res))
			if err != nil {
				t.Error(err)
			}
			if run != nil {
				return
			}
		}
		t.Error("worker did not receive wake", stream.Err())
	})
	return srv.URL
}
