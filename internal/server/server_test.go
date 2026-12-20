package server

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	rpc "github.com/NielsdaWheelz/skid2/gen/skid/v1/skidv1connect"
	"github.com/NielsdaWheelz/skid2/internal/hub"
	"github.com/NielsdaWheelz/skid2/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/proto"
)

func newHTTPHub(t *testing.T, allowed []string, whoIs func(context.Context, string) (string, error)) (*httptest.Server, *store.Store) {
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
	h := hub.New(st)
	srv := httptest.NewUnstartedServer(newHandler(h, allowed, whoIs))
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetHTTP1(true)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	t.Cleanup(srv.Close)
	return srv, st
}

func serveUnixAndTCP(t *testing.T, tlsConfig *tls.Config) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /localapi/v0/whois", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("addr") == "unknown" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `{"UserProfile":{"LoginName":"me"}}`)
	})
	socket, err := net.Listen("unix", "tailscaled.sock")
	if err != nil {
		t.Fatal(err)
	}
	daemon := &http.Server{Handler: mux}
	go func() { _ = daemon.Serve(socket) }()
	t.Cleanup(func() { _ = daemon.Close() })
	cfg := Config{AllowedLogins: []string{"me"}, TailscaleSocket: "tailscaled.sock"}
	jarvis, err := net.Listen("unix", "jarvis.sock")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = jarvis.Close() })
	unix, err := net.Listen("unix", "hub.sock")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close() })
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tcp.Close() })
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h := hub.New(st)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	if tlsConfig != nil {
		tcp = tls.NewListener(tcp, tlsConfig)
	}
	go func() { done <- Serve(ctx, h, cfg, jarvis, unix, tcp) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	})
	return tcp.Addr().String()
}

func testCertPair(t *testing.T, names ...string) ([]byte, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: names, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(7 * 24 * time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	pair := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pair) {
		t.Fatal("invalid test certificate")
	}
	return append(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), pair...), roots
}

func TestTailscaleTLS(t *testing.T) {
	t.Chdir(t.TempDir())
	const domain, wrong = "hub.example.ts.net", "wrong.example.ts.net"
	// Both names verify on the client, so only the server can reject the wrong SNI.
	pair, roots := testCertPair(t, domain, wrong)
	tlsConfig, reload := tailscaleTLS(domain, "hub.pem")
	publish := func(pair []byte) {
		t.Helper()
		if err := os.WriteFile("new.pem", pair, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename("new.pem", "hub.pem"); err != nil {
			t.Fatal(err)
		}
	}
	publish(pair)
	if err := reload(); err != nil {
		t.Fatal(err)
	}
	addr := serveUnixAndTCP(t, tlsConfig)
	snapshot := func(roots *x509.CertPool) {
		t.Helper()
		client := &http.Client{Transport: &http.Transport{
			ForceAttemptHTTP2: true, TLSClientConfig: &tls.Config{ServerName: domain, RootCAs: roots},
		}}
		res, err := client.Post("https://"+addr+rpc.SkidServiceGetSnapshotProcedure, "application/json", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		client.CloseIdleConnections()
		if res.Proto != "HTTP/2.0" || res.StatusCode != http.StatusOK {
			t.Fatalf("snapshot: %s %s", res.Proto, res.Status)
		}
	}
	snapshot(roots)
	publish([]byte("incomplete"))
	if err := reload(); err == nil {
		t.Fatal("invalid certificate accepted")
	}
	snapshot(roots)
	if err := os.Remove("hub.pem"); err != nil || reload() == nil {
		t.Fatal("missing certificate", err)
	}
	snapshot(roots)
	pair, roots = testCertPair(t, domain, wrong)
	publish(pair)
	if err := reload(); err != nil {
		t.Fatal(err)
	}
	snapshot(roots)
	if conn, err := tls.Dial("tcp", addr, &tls.Config{ServerName: wrong, RootCAs: roots}); err == nil {
		_ = conn.Close()
		t.Fatal("TLS handshake accepted the wrong SNI")
	}
	local := &http.Client{Transport: UnixTransport("hub.sock")}
	t.Cleanup(local.CloseIdleConnections)
	if _, err := rpc.NewSkidServiceClient(local, "http://unix").GetSnapshot(t.Context(), connect.NewRequest(&pb.GetSnapshotRequest{})); err != nil {
		t.Fatal(err)
	}
	if login, err := DefaultWhoIs("tailscaled.sock")(t.Context(), "unknown"); err != nil || login != "" {
		t.Fatalf("404 whois: login=%q err=%v", login, err)
	}
}

func TestTailnetAuth(t *testing.T) {
	for _, tc := range []struct {
		name    string
		login   string
		err     error
		allowed []string
		want    connect.Code
	}{
		{"allowed", "me", nil, []string{"me"}, 0},
		{"other", "stranger", nil, []string{"me"}, connect.CodeUnauthenticated},
		{"unconfigured", "me", nil, nil, connect.CodeUnauthenticated},
		{"missing identity", "", nil, []string{""}, connect.CodeUnauthenticated},
		{"whois timeout", "", context.DeadlineExceeded, []string{"me"}, connect.CodeInternal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lookup := func(_ context.Context, remote string) (string, error) {
				if _, _, err := net.SplitHostPort(remote); err != nil {
					t.Errorf("missing peer address: %v", err)
				}
				return tc.login, tc.err
			}
			srv, _ := newHTTPHub(t, tc.allowed, lookup)
			client := rpc.NewSkidServiceClient(srv.Client(), srv.URL)
			_, err := client.GetSnapshot(t.Context(), connect.NewRequest(&pb.GetSnapshotRequest{}))
			if (tc.want == 0 && err != nil) || (tc.want != 0 && connect.CodeOf(err) != tc.want) {
				t.Fatalf("snapshot: %v", err)
			}

			worker := rpc.NewWorkerServiceClient(srv.Client(), srv.URL)
			q := connect.NewRequest(&pb.OpenCommandStreamRequest{HostId: "laptop", WorkerBootId: "boot"})
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			stream, err := worker.OpenCommandStream(ctx, q)
			if err == nil {
				defer func() { _ = stream.Close() }()
				if connected := stream.Receive(); connected != (tc.want == 0) {
					t.Fatalf("worker connected=%v, login=%q, stream error=%v", connected, tc.login, stream.Err())
				}
				err = stream.Err()
			}
			if (tc.want == 0 && err != nil) || (tc.want != 0 && connect.CodeOf(err) != tc.want) {
				t.Fatalf("worker auth: %v", err)
			}
		})
	}
}

func TestBrowserHeadersRejectedEverywhere(t *testing.T) {
	srv, _ := newHTTPHub(t, nil, func(context.Context, string) (string, error) {
		t.Error("browser header must be rejected before whois")
		return "", errors.New("unknown")
	})
	for _, tc := range []struct {
		path string
		hdr  http.Header
	}{
		{rpc.WorkerServiceReportEventsProcedure, http.Header{"Origin": {"", srv.URL}}},
		{"/unknown", http.Header{"Sec-Fetch-Site": {"none"}}},
		{"/mcp", http.Header{"Origin": {"http://rebind.evil"}}},
		{"/mcp", http.Header{"Sec-Fetch-Site": {"same-origin"}}},
		{rpc.SkidServiceGetSnapshotProcedure, http.Header{"Origin": {"http://rebind.evil"}}},
		{rpc.SkidServiceGetSnapshotProcedure, http.Header{"Sec-Fetch-Site": {"cross-site"}}},
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+tc.path, strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		req.Header = tc.hdr
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != http.StatusForbidden {
			t.Fatalf("%s %v: got %d, want 403", tc.path, tc.hdr, res.StatusCode)
		}
	}
}

func mcpWorker(t *testing.T, client *http.Client, base string) (rpc.WorkerServiceClient, func() *pb.WorkerCommand) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	worker := rpc.NewWorkerServiceClient(client, base)
	profile := &pb.ProfileInfo{Key: "p", Provider: pb.Provider_PROVIDER_CODEX}
	stream, err := worker.OpenCommandStream(ctx, connect.NewRequest(&pb.OpenCommandStreamRequest{
		HostId: "laptop", WorkerBootId: "boot", Profiles: []*pb.ProfileInfo{profile},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !stream.Receive() {
		t.Fatal(stream.Err())
	}
	commands := make(chan *pb.WorkerCommand, 10)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for stream.Receive() {
			cmd := stream.Msg().Command
			receipt := &pb.ReportCommandResultRequest{HostId: "laptop", WorkerBootId: "boot", CommandId: cmd.CommandId}
			switch start := cmd.GetStartRun(); {
			case start.GetModel() == "gone" || cmd.GetSendInput().GetModel() == "gone":
				receipt.ErrorCode, receipt.ErrorMessage = pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "model refused"
			case start.GetInitialPrompt() != "":
				receipt.Result = &pb.ReportCommandResultRequest_TurnId{TurnId: "birth"}
				if start.InitialPrompt == "fast" {
					id := start.SessionId
					_, err := worker.ReportEvents(ctx, connect.NewRequest(&pb.ReportEventsRequest{
						HostId: "laptop", WorkerBootId: "boot", Events: []*pb.SessionEvent{
							{SessionId: id, WorkerSeq: 1, Payload: &pb.SessionEvent_NativeIdBound{NativeIdBound: &pb.NativeIdBoundEvent{NativeId: id}}},
							{SessionId: id, WorkerSeq: 2, TurnId: "birth", Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Role: pb.MessageRole_MESSAGE_ROLE_ASSISTANT, Text: "already finished"}}},
							{SessionId: id, WorkerSeq: 3, Payload: &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{Ok: true, Reason: "exit 0"}}},
						},
					}))
					if err != nil {
						t.Error(err)
						return
					}
				}
			case cmd.GetSendInput() != nil:
				receipt.Result = &pb.ReportCommandResultRequest_TurnId{TurnId: "turn"}
			}
			commands <- cmd
			if _, err := worker.ReportCommandResult(ctx, connect.NewRequest(receipt)); err != nil && ctx.Err() == nil {
				t.Error(err)
				return
			}
		}
		if err := stream.Err(); err != nil && ctx.Err() == nil {
			t.Error(err)
		}
	}()
	t.Cleanup(func() {
		cancel()
		<-done
		if err := stream.Close(); err != nil && !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	})
	return worker, func() *pb.WorkerCommand {
		t.Helper()
		select {
		case cmd := <-commands:
			return cmd
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return nil
		}
	}
}

// Publish between reading history and returning it to wait. Only a subscription
// already registered with its snapshot can see the interaction.
type askingClient struct {
	rpc.SkidServiceClient
	worker rpc.WorkerServiceClient
}

func (c askingClient) GetEvents(ctx context.Context, q *connect.Request[pb.GetEventsRequest]) (*connect.Response[pb.GetEventsResponse], error) {
	r, err := c.SkidServiceClient.GetEvents(ctx, q)
	if err == nil && len(r.Msg.Events) == 1 && r.Msg.Events[0].GetMessage().GetText() == "ask" {
		id := q.Msg.SessionId
		question := &pb.Interaction{SessionId: id, ProviderRequestId: "q", IsBlocking: true, Kind: &pb.Interaction_PlanExit{PlanExit: &pb.PlanExitPrompt{}}}
		_, err = c.worker.ReportEvents(ctx, connect.NewRequest(&pb.ReportEventsRequest{HostId: "laptop", WorkerBootId: "boot",
			Events: []*pb.SessionEvent{{SessionId: id, TurnId: "birth", WorkerSeq: 1, Payload: &pb.SessionEvent_InteractionOpened{InteractionOpened: question}}},
		}))
	}
	return r, err
}

func TestAgentTools(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ts, _ := newHTTPHub(t, []string{"me"}, func(context.Context, string) (string, error) { return "me", nil })
	h := rpc.NewSkidServiceClient(ts.Client(), ts.URL)
	worker, nextCmd := mcpWorker(t, ts.Client(), ts.URL)
	parent, err := h.StartSession(ctx, connect.NewRequest(&pb.StartSessionRequest{HostId: "laptop", ProfileKey: "p", Cwd: "/work"}))
	if err != nil {
		t.Fatal(err)
	}
	root := nextCmd().GetStartRun().SessionId
	if parent.Msg.Session.SessionId != root {
		t.Fatal(parent.Msg)
	}
	_, err = worker.ReportEvents(ctx, connect.NewRequest(&pb.ReportEventsRequest{HostId: "laptop", WorkerBootId: "boot",
		Events: []*pb.SessionEvent{{SessionId: root, WorkerSeq: 1, Payload: &pb.SessionEvent_WorktreeBound{WorktreeBound: &pb.WorktreeBoundEvent{WorktreePath: "/tree"}}}},
	}))
	if err != nil {
		t.Fatal(err)
	}
	left, right := mcp.NewInMemoryTransports()
	agent := NewAgent(askingClient{h, worker}, root)
	ss, err := agent.MCPServer().Connect(ctx, left, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ss.Close() }()
	client, err := mcp.NewClient(&mcp.Implementation{Name: "agent", Version: "1"}, nil).Connect(ctx, right, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	description := func() string {
		t.Helper()
		list, err := client.ListTools(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(list.Tools) != 3 || list.Tools[0].Name != "close" || list.Tools[1].Name != "delegate" || list.Tools[2].Name != "wait" {
			t.Fatal(list.Tools)
		}
		raw, err := json.Marshal(list.Tools[0].InputSchema)
		if err != nil || strings.Contains(string(raw), "ack_through_seq") || !strings.Contains(string(raw), "session_id") || !strings.Contains(string(raw), "include_children") {
			t.Fatalf("bad close schema: %s (%v)", raw, err)
		}
		return list.Tools[1].Description
	}
	before := description()
	_, err = worker.UpdateProfiles(ctx, connect.NewRequest(&pb.UpdateProfilesRequest{
		HostId: "laptop", WorkerBootId: "boot", CatalogRevision: 1,
		Profiles: []*pb.ProfileInfo{{Key: "p", Provider: pb.Provider_PROVIDER_CODEX, Models: []*pb.ModelInfo{{Id: "fresh-model"}}}},
	}))
	if err != nil || strings.Contains(before, "fresh-model") || !strings.Contains(description(), "fresh-model") {
		t.Fatal("stale catalog", err)
	}

	call := func(name string, args map[string]any, refusal string) string {
		t.Helper()
		res, err := client.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		text := res.Content[0].(*mcp.TextContent).Text
		if res.IsError != (refusal != "") || !strings.Contains(text, refusal) {
			t.Fatalf("%s(%v): %s", name, args, text)
		}
		return text
	}
	call("delegate", map[string]any{"profile": "unknown", "prompt": "oops"}, "fresh-model")
	call("delegate", map[string]any{"profile": "p", "prompt": "oops", "model": "gone"}, "fresh-model")
	if nextCmd().GetStartRun().GetModel() != "gone" || nextCmd().GetStopSession() == nil {
		t.Fatal("expected provider rejection and cleanup")
	}
	call("delegate", map[string]any{"profile": "p", "prompt": "oops", "session_id": root}, "not a child")
	call("wait", map[string]any{"session_ids": []string{root}}, "not a child")
	call("close", map[string]any{"session_id": root}, "not a descendant")

	fast := call("delegate", map[string]any{"profile": "p", "model": "fresh-model", "prompt": "fast", "wait_s": 2}, "")
	start := nextCmd().GetStartRun()
	id := start.SessionId
	var result waitResult
	if err := json.Unmarshal([]byte(fast), &result); err != nil || start.Cwd != "/tree" || start.Model != "fresh-model" ||
		!slices.Equal(result.Done, []completion{{id, "birth", true, "already finished"}}) {
		t.Fatal(fast, start, err)
	}
	for range 2 {
		var again waitResult
		got := call("wait", map[string]any{"wait_s": 0}, "")
		if err := json.Unmarshal([]byte(got), &again); err != nil || !slices.Equal(again.Done, result.Done) {
			t.Fatal(got, fast, err)
		}
	}
	fresh := NewAgent(h, root)
	got, err := fresh.WaitChildren(ctx, []string{id}, true, 0)
	if err != nil || !slices.Equal(got.Done, result.Done) {
		t.Fatal("lost child after parent wake", got, err)
	}
	ask := call("delegate", map[string]any{"profile": "p", "prompt": "ask", "wait_s": 5}, "")
	asking := nextCmd().GetStartRun().SessionId
	if !strings.Contains(ask, `"needs_input":["`+asking+`"]`) {
		t.Fatal(ask)
	}
	call("close", map[string]any{"session_id": asking}, "")
	nextCmd()

	follow := map[string]any{"profile": "p", "prompt": "again", "session_id": id}
	call("delegate", follow, "")
	wake := nextCmd().GetStartRun()
	if wake.Incarnation == 0 || wake.ResumeNativeId != id {
		t.Fatal(wake)
	}
	if got := call("wait", map[string]any{"wait_s": 0, "session_ids": []string{id}}, ""); !strings.Contains(got, `"pending":["`+id+`"]`) {
		t.Fatal("idle before lifecycle", got)
	}
	call("delegate", follow, "pending turn")
	timeout, err := fresh.WaitChildren(ctx, []string{id}, true, 100*time.Millisecond)
	if err != nil || !slices.Equal(timeout.Pending, []string{id}) {
		t.Fatal("timeout in idle gap", timeout, err)
	}
	if got := call("wait", map[string]any{"wait_all": false}, ""); !strings.Contains(got, asking) || !strings.Contains(got, `"pending":["`+id+`"]`) {
		t.Fatal("wait for first child", got)
	}
	seq := wake.BaseWorkerSeq
	report := func(events ...*pb.SessionEvent) {
		t.Helper()
		for _, e := range events {
			seq++
			e.SessionId, e.Incarnation, e.WorkerSeq = id, wake.Incarnation, seq
		}
		if _, err := worker.ReportEvents(ctx, connect.NewRequest(&pb.ReportEventsRequest{HostId: "laptop", WorkerBootId: "boot", Events: events})); err != nil {
			t.Fatal(err)
		}
	}
	report(&pb.SessionEvent{TurnId: "birth", Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{Started: true}}})
	call("delegate", follow, "WORKING")
	report(&pb.SessionEvent{TurnId: "birth", Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{}}})
	call("delegate", follow, "")
	if nextCmd().GetSendInput().Text != "again" {
		t.Fatal("missing follow-up")
	}
	call("delegate", follow, "pending turn")
	report(&pb.SessionEvent{TurnId: "turn", Payload: &pb.SessionEvent_InteractionOpened{InteractionOpened: &pb.Interaction{
		SessionId: id, ProviderRequestId: "q", IsBlocking: true, Kind: &pb.Interaction_PlanExit{PlanExit: &pb.PlanExitPrompt{}},
	}}})
	if got := call("wait", nil, ""); !strings.Contains(got, `"needs_input":["`+id+`"]`) {
		t.Fatal(got)
	}
	call("delegate", follow, "AWAITING_INTERACTION")
	grandchild, err := h.StartSession(ctx, connect.NewRequest(&pb.StartSessionRequest{ParentId: id, HostId: "laptop", Cwd: "/work", ProfileKey: "p"}))
	if err != nil {
		t.Fatal(err)
	}
	nextCmd()
	call("close", map[string]any{"session_id": grandchild.Msg.Session.SessionId}, "")
	nextCmd()
	call("close", map[string]any{"session_id": id, "include_children": true}, "")
	nextCmd()
	closed, err := fresh.WaitChildren(ctx, []string{id}, true, 2*time.Second)
	if err != nil || !slices.Equal(closed.Done, []completion{{id, "turn", true, "stopped"}}) {
		t.Fatal(closed, err)
	}
	events, err := h.GetEvents(ctx, connect.NewRequest(&pb.GetEventsRequest{SessionId: root}))
	if err != nil || len(events.Msg.Events) != 1 || events.Msg.Events[0].GetWorktreeBound() == nil {
		t.Fatal("parent received child events", events, err)
	}
	call("delegate", map[string]any{"profile": "p", "prompt": "", "cwd": "/override"}, "")
	empty := nextCmd().GetStartRun()
	if _, tracked := agent.submitted.Load(empty.SessionId); tracked || empty.Cwd != "/override" {
		t.Fatal("empty birth", empty, tracked)
	}
	call("delegate", map[string]any{"session_id": empty.SessionId, "prompt": "hello", "profile": "other"}, "fresh-model")
	call("delegate", map[string]any{"session_id": empty.SessionId, "prompt": "hello", "model": "gone"}, "fresh-model")
	if nextCmd().GetSendInput().GetModel() != "gone" {
		t.Fatal("missing send refusal")
	}
	call("delegate", map[string]any{"session_id": empty.SessionId, "prompt": "hello"}, "")
	if nextCmd().GetSendInput().GetText() != "hello" {
		t.Fatal("empty birth blocked first input")
	}
}

func TestTerminalEvidence(t *testing.T) {
	child := &pb.Session{SessionId: "child", Incarnation: 7}
	message := func(text string) *pb.SessionEvent {
		return &pb.SessionEvent{Incarnation: 7, Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Role: pb.MessageRole_MESSAGE_ROLE_ASSISTANT, Text: text}}}
	}
	end := func(id string) *pb.SessionEvent {
		return &pb.SessionEvent{Incarnation: 7, TurnId: id, Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{}}}
	}
	stopped := end("t")
	stopped.GetTurnLifecycle().Stopped = true
	old, scoped, partial := end("t"), message("nested"), message("partial")
	old.Incarnation, scoped.ScopeId, partial.GetMessage().Partial = 0, "scope", true
	base := []*pb.SessionEvent{old, message("stale"), end("previous")}
	target := turn{"t", 7}
	if got := terminal(child, target, base); got != nil {
		t.Fatal("wrong incarnation or turn", got)
	}
	fail := &pb.SessionEvent{Incarnation: 7, WorkerSeq: 1, TurnId: "t", Payload: &pb.SessionEvent_Error{Error: &pb.ErrorEvent{Message: "failed"}}}
	local := proto.CloneOf(fail)
	local.WorkerSeq = 0
	exit := &pb.SessionEvent{Incarnation: 7, Payload: &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{Reason: "exit 1"}}}
	for _, tc := range []struct {
		events []*pb.SessionEvent
		ok     bool
		answer string
	}{
		{[]*pb.SessionEvent{end("t")}, true, ""},
		{[]*pb.SessionEvent{message("checking..."), stopped}, false, "stopped"},
		{[]*pb.SessionEvent{fail, stopped}, false, "failed"},
		{[]*pb.SessionEvent{message("draft"), message("final"), scoped, partial, end("t"), message("future")}, true, "final"},
		{[]*pb.SessionEvent{fail, message("final"), end("t")}, true, "final"},
		{[]*pb.SessionEvent{message("checking..."), fail, scoped, partial, end("t")}, false, "failed"},
		{[]*pb.SessionEvent{message("checking..."), fail, exit}, false, "failed"},
		{[]*pb.SessionEvent{message("checking..."), exit}, false, "exit 1"},
		{[]*pb.SessionEvent{fail, exit}, false, "failed"},
		{[]*pb.SessionEvent{local, exit}, false, "exit 1"},
	} {
		got := terminal(child, target, append(base, tc.events...))
		if got == nil || got.Answer != tc.answer || got.OK != tc.ok {
			t.Fatal(got, tc)
		}
	}
}

func TestWaitChildrenSkipsLateReceiptAfterWake(t *testing.T) {
	for _, phase := range []pb.SessionPhase{pb.SessionPhase_SESSION_PHASE_IDLE, pb.SessionPhase_SESSION_PHASE_ENDED} {
		t.Run(phase.String(), func(t *testing.T) {
			ctx := t.Context()
			ts, st := newHTTPHub(t, []string{"me"}, func(context.Context, string) (string, error) { return "me", nil })
			h := rpc.NewSkidServiceClient(ts.Client(), ts.URL)
			worker, _ := mcpWorker(t, ts.Client(), ts.URL)
			start, err := h.StartSession(ctx, connect.NewRequest(&pb.StartSessionRequest{HostId: "laptop", ProfileKey: "p", Cwd: "/work"}))
			if err != nil {
				t.Fatal(err)
			}
			id := start.Msg.Session.SessionId
			report := func(events ...*pb.SessionEvent) {
				t.Helper()
				res, err := worker.ReportEvents(ctx, connect.NewRequest(&pb.ReportEventsRequest{HostId: "laptop", WorkerBootId: "boot", Events: events}))
				if err != nil || len(res.Msg.FencedSessionIds) != 0 {
					t.Fatal(res, err)
				}
			}
			exit := &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{Ok: true}}
			report(
				&pb.SessionEvent{SessionId: id, WorkerSeq: 1, Payload: &pb.SessionEvent_NativeIdBound{NativeIdBound: &pb.NativeIdBoundEvent{NativeId: id}}},
				&pb.SessionEvent{SessionId: id, WorkerSeq: 2, Payload: exit},
			)
			wake, err := h.SendMessage(ctx, connect.NewRequest(&pb.SendMessageRequest{SessionId: id, Text: "again"}))
			if err != nil {
				t.Fatal(err)
			}
			inc, turnID := wake.Msg.Incarnation, wake.Msg.TurnId
			report(
				&pb.SessionEvent{SessionId: id, Incarnation: inc, WorkerSeq: 3, TurnId: turnID, Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Role: pb.MessageRole_MESSAGE_ROLE_ASSISTANT, Text: "answer B"}}},
				&pb.SessionEvent{SessionId: id, Incarnation: inc, WorkerSeq: 4, TurnId: turnID, Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{}}},
			)
			if phase == pb.SessionPhase_SESSION_PHASE_ENDED {
				report(&pb.SessionEvent{SessionId: id, Incarnation: inc, WorkerSeq: 5, Payload: exit})
			}
			// Run A's receipt lands after B's last event, even after B's exit.
			if err := st.WriteTx(ctx, func(tx *store.Tx) (func(), error) {
				_, err := tx.AppendEvent(&pb.SessionEvent{SessionId: id, TurnId: "A", Payload: &pb.SessionEvent_Message{
					Message: &pb.MessageEvent{Role: pb.MessageRole_MESSAGE_ROLE_USER, Text: "late"},
				}})
				return nil, err
			}); err != nil {
				t.Fatal(err)
			}
			got, err := NewAgent(h, "").WaitChildren(ctx, []string{id}, true, 0)
			if err != nil || !slices.Equal(got.Done, []completion{{id, turnID, true, "answer B"}}) || len(got.Pending) != 0 {
				t.Fatal(got, err)
			}
		})
	}
}

func TestWaitPinsTurnAcrossResync(t *testing.T) {
	ctx := t.Context()
	ts, _ := newHTTPHub(t, []string{"me"}, func(context.Context, string) (string, error) { return "me", nil })
	worker, next := mcpWorker(t, ts.Client(), ts.URL)
	a := NewAgent(rpc.NewSkidServiceClient(ts.Client(), ts.URL), "")
	if _, err := a.delegate(ctx, delegateInput{Host: "laptop", Cwd: "/work", Profile: "p", Prompt: "first"}); err != nil {
		t.Fatal(err)
	}
	id := next().GetStartRun().SessionId
	subscribe := a.Subscribe
	var first context.Context
	a.Subscribe = func(stream context.Context, req *pb.SubscribeEventsRequest, send func(*pb.SubscribeEventsResponse) error) error {
		if req.SessionId != id || !req.Snapshot.IncludeEnded || req.Snapshot.EndedLimit != math.MaxInt32 {
			t.Fatal("expected a single filtered subscription with full history", req)
		}
		snap, err := a.Client.GetSnapshot(stream, connect.NewRequest(req.Snapshot))
		if err != nil {
			return err
		}
		err = send(&pb.SubscribeEventsResponse{Update: &pb.SubscribeEventsResponse_Snapshot{Snapshot: snap.Msg}})
		if first != nil {
			if first != stream || err == nil {
				t.Fatal("resync reset deadline or failed to settle first turn")
			}
			return err
		}
		if err != nil {
			t.Fatal("first turn should be pending", err)
		}
		first = stream
		_, err = worker.ReportEvents(ctx, connect.NewRequest(&pb.ReportEventsRequest{HostId: "laptop", WorkerBootId: "boot",
			Events: []*pb.SessionEvent{{SessionId: id, WorkerSeq: 1, TurnId: "birth", Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{}}}},
		}))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.delegate(ctx, delegateInput{SessionID: id, Prompt: "second", Model: "custom"}); err != nil {
			t.Fatal(err)
		}
		if send := next().GetSendInput(); send.GetText() != "second" || send.Model != "custom" {
			t.Fatal("operator follow-up on unprobed profile", send)
		}
		return send(&pb.SubscribeEventsResponse{Update: &pb.SubscribeEventsResponse_ResyncRequired{ResyncRequired: &pb.ResyncRequired{}}})
	}
	result, err := a.WaitChildren(ctx, []string{id, id}, true, time.Second)
	if err != nil || len(result.Pending) != 0 || !slices.Equal(result.Done, []completion{{id, "birth", true, ""}}) {
		t.Fatal(result, err)
	}
	// The second receipt is already stored when the first delegate starts waiting.
	a.Subscribe = subscribe
	pinned, err := a.waitChildren(ctx, map[string]turn{id: {"birth", 0}}, false, true, 0)
	if err != nil || !slices.Equal(pinned.Done, result.Done) {
		t.Fatal("delegate lost its own receipt", pinned, err)
	}
}

func TestWaitInitialSnapshotDeadline(t *testing.T) {
	a := Agent{Subscribe: func(ctx context.Context, _ *pb.SubscribeEventsRequest, _ func(*pb.SubscribeEventsResponse) error) error {
		<-ctx.Done()
		return ctx.Err()
	}}
	got, err := a.WaitChildren(t.Context(), []string{"b", "a", "a"}, true, time.Millisecond)
	if err != nil || !slices.Equal(got.Pending, []string{"a", "b"}) || got.Done == nil || got.NeedsInput == nil {
		t.Fatal(got, err)
	}
}

func TestWaitWireDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		wire := connect.NewWireError(connect.CodeDeadlineExceeded, context.DeadlineExceeded)
		a := Agent{Subscribe: func(context.Context, *pb.SubscribeEventsRequest, func(*pb.SubscribeEventsResponse) error) error {
			time.Sleep(1500 * time.Microsecond)
			return wire
		}}
		got, err := a.WaitChildren(t.Context(), []string{"a"}, true, 2*time.Millisecond)
		if err != nil || !slices.Equal(got.Pending, []string{"a"}) {
			t.Fatal(got, err)
		}
		for _, timeout := range []time.Duration{0, time.Second} {
			if _, err := a.WaitChildren(t.Context(), []string{"a"}, true, timeout); err != wire {
				t.Fatal("swallowed unrelated deadline", timeout, err)
			}
		}
	})
}

func TestJarvisSocket(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	base := "http://" + serveUnixAndTCP(t, nil)
	admin := rpc.NewSkidServiceClient(http.DefaultClient, base)
	worker, _ := mcpWorker(t, http.DefaultClient, base)
	local := &http.Client{Transport: UnixTransport("jarvis.sock")}
	defer local.CloseIdleConnections()
	j := rpc.NewSkidServiceClient(local, "http://unix")
	want := func(err error, code connect.Code) {
		t.Helper()
		if connect.CodeOf(err) != code {
			t.Fatalf("want %s, got %v", code, err)
		}
	}
	res, err := local.Post("http://unix/mcp", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("jarvis /mcp: %s", res.Status)
	}
	_, err = rpc.NewWorkerServiceClient(local, "http://unix").ReportEvents(ctx, connect.NewRequest(&pb.ReportEventsRequest{}))
	want(err, connect.CodeUnimplemented)
	usage, err := admin.GetQuota(ctx, connect.NewRequest(&pb.GetQuotaRequest{}))
	if err != nil || len(usage.Msg.Accounts) != 1 || usage.Msg.Accounts[0].ProfileKey != "p" {
		t.Fatal(usage, err)
	}
	inventory, err := admin.GetSnapshot(ctx, connect.NewRequest(&pb.GetSnapshotRequest{}))
	if err != nil || !proto.Equal(inventory.Msg.Usage, usage.Msg) {
		t.Fatal(inventory, err)
	}
	_, err = j.GetQuota(ctx, connect.NewRequest(&pb.GetQuotaRequest{}))
	want(err, connect.CodeUnimplemented)
	_, err = j.GetSession(ctx, connect.NewRequest(&pb.GetSessionRequest{}))
	want(err, connect.CodeInvalidArgument)
	lookup := connect.NewRequest(&pb.GetSessionRequest{ClientLaunchKey: "key"})
	_, err = j.GetSession(ctx, lookup)
	want(err, connect.CodeNotFound)
	_, err = j.StartSession(ctx, connect.NewRequest(&pb.StartSessionRequest{}))
	want(err, connect.CodeInvalidArgument)
	start := connect.NewRequest(&pb.StartSessionRequest{HostId: "laptop", ProfileKey: "p", Cwd: "/", InitialPrompt: "go", ClientLaunchKey: "key"})
	human, err := admin.StartSession(ctx, start)
	if err != nil || human.Msg.Session.ClientLaunchKey != "" {
		t.Fatal(human, err)
	}
	hid := human.Msg.Session.SessionId
	_, err = j.StartSession(ctx, connect.NewRequest(&pb.StartSessionRequest{ParentId: hid, ClientLaunchKey: "key"}))
	want(err, connect.CodeInvalidArgument)
	launch, err := j.StartSession(ctx, start)
	if err != nil || launch.Msg.Session.ParentId != "" || launch.Msg.Session.ClientLaunchKey != "key" {
		t.Fatal(launch, err)
	}
	id := launch.Msg.Session.SessionId
	_, err = admin.GetSession(ctx, lookup)
	want(err, connect.CodeUnimplemented)
	found, err := j.GetSession(ctx, lookup)
	if err != nil || found.Msg.Session.SessionId != id {
		t.Fatal(found, err)
	}
	snap, err := j.GetSnapshot(ctx, connect.NewRequest(&pb.GetSnapshotRequest{IncludeEnded: true}))
	if err != nil || len(snap.Msg.Hosts) != 1 || snap.Msg.Hosts[0].Profiles[0].Key != "p" || snap.Msg.Usage != nil || len(snap.Msg.Sessions) != 0 || snap.Msg.LatestSeq != 0 {
		t.Fatal(snap, err)
	}
	for _, sid := range []string{"", "missing", hid} {
		_, err = j.GetEvents(ctx, connect.NewRequest(&pb.GetEventsRequest{SessionId: sid}))
		want(err, connect.CodeNotFound)
	}
	_, err = j.SendMessage(ctx, connect.NewRequest(&pb.SendMessageRequest{SessionId: hid}))
	want(err, connect.CodeUnimplemented)
	_, err = j.CancelTurn(ctx, connect.NewRequest(&pb.CancelTurnRequest{SessionId: hid}))
	want(err, connect.CodePermissionDenied)
	_, err = j.CloseSession(ctx, connect.NewRequest(&pb.CloseSessionRequest{SessionId: hid}))
	want(err, connect.CodePermissionDenied)
	_, err = admin.StartSession(ctx, connect.NewRequest(&pb.StartSessionRequest{HostId: "laptop", ProfileKey: "p", Cwd: "/", ParentId: id}))
	want(err, connect.CodeNotFound)
	_, err = NewAgent(admin, id).delegate(ctx, delegateInput{Profile: "p", Prompt: "child"})
	want(err, connect.CodeNotFound)
	_, err = admin.SendMessage(ctx, connect.NewRequest(&pb.SendMessageRequest{SessionId: id, Text: "deny"}))
	want(err, connect.CodePermissionDenied)
	_, err = admin.AnswerInteraction(ctx, connect.NewRequest(&pb.AnswerInteractionRequest{SessionId: id, Answer: &pb.InteractionAnswer{Kind: &pb.InteractionAnswer_Cancel{Cancel: true}}}))
	want(err, connect.CodePermissionDenied)
	_, err = admin.RenameSession(ctx, connect.NewRequest(&pb.RenameSessionRequest{SessionId: id, ManualTitle: "deny"}))
	want(err, connect.CodePermissionDenied)
	_, err = admin.CancelTurn(ctx, connect.NewRequest(&pb.CancelTurnRequest{SessionId: id}))
	want(err, connect.CodePermissionDenied)
	_, err = admin.CloseSession(ctx, connect.NewRequest(&pb.CloseSessionRequest{SessionId: id}))
	want(err, connect.CodePermissionDenied)
	m := &pb.MessageEvent{Role: pb.MessageRole_MESSAGE_ROLE_USER, Text: "spoof"}
	ev := &pb.SessionEvent{SessionId: id, WorkerSeq: 1, Payload: &pb.SessionEvent_Message{Message: m}}
	report := connect.NewRequest(&pb.ReportEventsRequest{HostId: "laptop", WorkerBootId: "boot", Events: []*pb.SessionEvent{ev}})
	for _, partial := range []bool{true, false} {
		m.Partial = partial
		_, err = worker.ReportEvents(ctx, report)
		want(err, connect.CodePermissionDenied)
	}
	// Native subagent user messages remain visible in scoped history.
	ev.ScopeId = "native"
	if _, err = worker.ReportEvents(ctx, report); err != nil {
		t.Fatal(err)
	}
	rows, err := j.GetEvents(ctx, connect.NewRequest(&pb.GetEventsRequest{SessionId: id}))
	if err != nil || len(rows.Msg.Events) != 2 || rows.Msg.Events[1].ScopeId != "native" || rows.Msg.Events[1].GetMessage().Role != pb.MessageRole_MESSAGE_ROLE_USER {
		t.Fatal(rows, err)
	}
	// Exercise the real worker handler's read ceiling without writing a giant ledger row.
	ev.ScopeId = ""
	m.Partial, m.Role, m.Text = true, pb.MessageRole_MESSAGE_ROLE_ASSISTANT, strings.Repeat("a", 17<<20)
	if _, err = worker.ReportEvents(ctx, report); err != nil {
		t.Fatal(err)
	}
	if _, err = j.CancelTurn(ctx, connect.NewRequest(&pb.CancelTurnRequest{SessionId: id})); err != nil {
		t.Fatal(err)
	}
	if _, err = j.CloseSession(ctx, connect.NewRequest(&pb.CloseSessionRequest{SessionId: id})); err != nil {
		t.Fatal(err)
	}
}
