package hub

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	"github.com/coder/websocket"
)

// Signal when a duplicate caller has reached the receipt wait.
type waitingContext struct {
	context.Context
	once    sync.Once
	waiting chan struct{}
}

func (ctx *waitingContext) Done() <-chan struct{} {
	ctx.once.Do(func() { close(ctx.waiting) })
	return ctx.Context.Done()
}

func TestShellRelayDropsStalledViewer(t *testing.T) {
	h := newTestHub(t)
	commands := connectHost(t, h, "a", "1")
	h.mu.Lock()
	h.replaceShells("a", []*pb.Shell{{ShellId: "shell"}})
	h.mu.Unlock()
	ended := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrade := func() (*websocket.Conn, error) { return websocket.Accept(w, r, nil) }
		if r.URL.Path == "/viewer" {
			_ = h.RelayClientShell(WithCaller(r.Context(), Caller{Actor: "human"}), "shell", upgrade)
		} else {
			_ = h.CompleteWorkerShell(r.Context(), r.URL.Query().Get("grant"), "a", "1", upgrade)
		}
		ended <- r.URL.Path
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	url := "ws" + strings.TrimPrefix(server.URL, "http")
	dialer := &net.Dialer{}
	transport := &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dialer.DialContext(ctx, network, addr)
		if err == nil {
			err = conn.(*net.TCPConn).SetReadBuffer(4096)
		}
		return conn, err
	}}
	client, _, err := websocket.Dial(ctx, url+"/viewer", &websocket.DialOptions{HTTPClient: &http.Client{Transport: transport}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.CloseNow() }()
	grant := next(t, commands).GetAttachShell().GetAttachId()
	worker, _, err := websocket.Dial(ctx, url+"/worker?grant="+grant, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = worker.CloseNow() }()
	go func() {
		frame := make([]byte, 256<<10)
		for worker.Write(ctx, websocket.MessageBinary, frame) == nil {
		}
	}()
	deadline := time.After(6500 * time.Millisecond)
	for range 2 {
		select {
		case <-ended:
		case <-deadline:
			t.Fatal("stalled viewer kept relay open past the five-second write deadline")
		}
	}
}

func TestShellOpenRetryAfterDisconnectAndFailure(t *testing.T) {
	h, ctx := newTestHub(t), human(t)
	req := &pb.OpenShellRequest{ShellId: "01937a10-a000-7111-8111-123456789abc", HostId: "a"}
	results := make(chan error, 1)
	open := func() { _, err := h.OpenShell(ctx, req); results <- err }
	ch, stop := registerHost(t, h, "a", "1")
	go open()
	_ = next(t, ch)
	stop()
	codeIs(t, <-results, pb.RefusalCode_REFUSAL_CODE_HOST_OFFLINE)
	ch, _ = registerHost(t, h, "a", "2")
	go open()
	cmd := next(t, ch)
	p := testPeer{h, t, ch, "a", "2"}
	p.result(&pb.ReportCommandResultRequest{CommandId: cmd.CommandId, Dispatch: pb.DispatchState_DISPATCH_STATE_FAILED})
	codeIs(t, <-results, pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR)
	go open()
	cmd = next(t, ch)
	p.result(&pb.ReportCommandResultRequest{CommandId: cmd.CommandId, Dispatch: pb.DispatchState_DISPATCH_STATE_ACKED})
	if err := <-results; err != nil {
		t.Fatal(err)
	}
}

func TestShellClientChecksBeforeUpgrade(t *testing.T) {
	h := newTestHub(t)
	upgrade := func() (*websocket.Conn, error) {
		t.Fatal("refused connection attempted upgrade")
		return nil, errors.New("unexpected upgrade")
	}
	err := h.RelayClientShell(WithCaller(t.Context(), Caller{Actor: "session"}), "missing", upgrade)
	codeIs(t, err, pb.RefusalCode_REFUSAL_CODE_PERMISSION_DENIED)
	err = h.RelayClientShell(human(t), "missing", upgrade)
	codeIs(t, err, pb.RefusalCode_REFUSAL_CODE_NOT_FOUND)
	h.mu.Lock()
	h.replaceShells("offline", []*pb.Shell{{ShellId: "s"}})
	h.mu.Unlock()
	err = h.RelayClientShell(human(t), "s", upgrade)
	codeIs(t, err, pb.RefusalCode_REFUSAL_CODE_HOST_OFFLINE)
}
