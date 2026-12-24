package server

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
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
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	rpc "github.com/NielsdaWheelz/skid2/gen/skid/v1/skidv1connect"
	"github.com/NielsdaWheelz/skid2/internal/hub"
	"github.com/NielsdaWheelz/skid2/internal/store"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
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
	h, err := hub.New(st)
	if err != nil {
		t.Fatal(err)
	}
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
	h, err := hub.New(st)
	if err != nil {
		t.Fatal(err)
	}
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

// The stream and the test both emit frames. Share one sequence per session.
type testWorker struct {
	rpc.WorkerServiceClient
	mu   sync.Mutex
	runs map[string]*pb.StartRunCommand
}

func (w *testWorker) ReportEvents(ctx context.Context, q *connect.Request[pb.ReportEventsRequest]) (*connect.Response[pb.ReportEventsResponse], error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, e := range q.Msg.Events {
		run := w.runs[e.SessionId]
		run.BaseWorkerSeq++
		e.Incarnation, e.WorkerSeq = run.Incarnation, run.BaseWorkerSeq
	}
	return w.WorkerServiceClient.ReportEvents(ctx, q)
}

func (w *testWorker) report(ctx context.Context, id string, events ...*pb.SessionEvent) error {
	for _, e := range events {
		e.SessionId = id
	}
	res, err := w.ReportEvents(ctx, connect.NewRequest(&pb.ReportEventsRequest{HostId: "laptop", WorkerBootId: "boot", Events: events}))
	if err == nil && len(res.Msg.FencedSessionIds) != 0 {
		return errors.New("worker events fenced")
	}
	return err
}

func mcpWorker(t *testing.T, client *http.Client, base string) (*testWorker, func() *pb.WorkerCommand) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	worker := &testWorker{WorkerServiceClient: rpc.NewWorkerServiceClient(client, base), runs: map[string]*pb.StartRunCommand{}}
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
		firstTurn := map[string]bool{}
		for stream.Receive() {
			cmd := stream.Msg().Command
			receipt := &pb.ReportCommandResultRequest{HostId: "laptop", WorkerBootId: "boot", CommandId: cmd.CommandId}
			start, send := cmd.GetStartRun(), cmd.GetSendInput()
			if start != nil {
				worker.mu.Lock()
				worker.runs[start.SessionId] = proto.CloneOf(start)
				firstTurn[start.SessionId] = true
				worker.mu.Unlock()
			}
			if start.GetModel() == "gone" || send.GetModel() == "gone" {
				receipt.ErrorCode, receipt.ErrorMessage = pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "model refused"
			} else if start != nil {
				if err := worker.report(ctx, start.SessionId, &pb.SessionEvent{Payload: &pb.SessionEvent_NativeIdBound{NativeIdBound: &pb.NativeIdBoundEvent{NativeId: start.SessionId}}}); err != nil {
					t.Error(err)
					return
				}
			} else if iid, prompted := strings.CutPrefix(cmd.CommandId, "input:"); prompted {
				id, turn := send.GetSessionId(), "turn"
				if firstTurn[id] {
					turn = "birth"
					delete(firstTurn, id)
				}
				if send.ExpectedTurnId != "" {
					turn = send.ExpectedTurnId
				}
				events := []*pb.SessionEvent{}
				if send.GetExpectedTurnId() == "" {
					events = append(events, &pb.SessionEvent{TurnId: turn, Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{Started: true}}})
				}
				events = append(events, &pb.SessionEvent{TurnId: turn, Payload: &pb.SessionEvent_InputTakenId{InputTakenId: iid}})
				if send.Text == "fast" {
					events = append(events,
						&pb.SessionEvent{TurnId: turn, Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Role: pb.MessageRole_MESSAGE_ROLE_ASSISTANT, Text: "already finished"}}},
						&pb.SessionEvent{TurnId: turn, Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{}}},
						&pb.SessionEvent{Payload: &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{Ok: true, Reason: "exit 0"}}})
				}
				if err := worker.report(ctx, id, events...); err != nil {
					t.Error(err)
					return
				}
			}
			if start == nil && send == nil || receipt.ErrorCode != 0 {
				if _, err := worker.ReportCommandResult(ctx, connect.NewRequest(receipt)); err != nil && ctx.Err() == nil {
					t.Error(err)
					return
				}
			}
			if cmd.GetReadQuotaProfileKey() != "" {
				continue
			}
			select {
			case commands <- cmd:
			case <-ctx.Done():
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
	worker *testWorker
	asked  sync.Map
}

func (c *askingClient) GetEvents(ctx context.Context, q *connect.Request[pb.GetEventsRequest]) (*connect.Response[pb.GetEventsResponse], error) {
	r, err := c.SkidServiceClient.GetEvents(ctx, q)
	if err == nil && slices.ContainsFunc(r.Msg.Events, func(e *pb.SessionEvent) bool { return e.GetMessage().GetText() == "ask" }) {
		id := q.Msg.SessionId
		if _, asked := c.asked.LoadOrStore(id, struct{}{}); !asked {
			question := &pb.Interaction{SessionId: id, ProviderRequestId: "q", IsBlocking: true, Kind: &pb.Interaction_PlanExit{PlanExit: &pb.PlanExitPrompt{}}}
			err = c.worker.report(ctx, id, &pb.SessionEvent{TurnId: "birth", Payload: &pb.SessionEvent_InteractionOpened{InteractionOpened: question}})
		}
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
		Events: []*pb.SessionEvent{{SessionId: root, Payload: &pb.SessionEvent_WorktreeBound{WorktreeBound: &pb.WorktreeBoundEvent{WorktreePath: "/tree"}}}},
	}))
	if err != nil {
		t.Fatal(err)
	}
	left, right := mcp.NewInMemoryTransports()
	agent := NewAgent(&askingClient{SkidServiceClient: h, worker: worker}, root)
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
		var names []string
		for _, tool := range list.Tools {
			names = append(names, tool.Name)
		}
		if strings.Join(names, " ") != "close delegate drain_queue get_input wait withdraw_input" {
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
	beforeWait := time.Now()
	if got := call("wait", map[string]any{"wait_all": false, "wait_s": 5}, ""); time.Since(beforeWait) >= 2*time.Second || !strings.Contains(got, `"pending":[]`) {
		t.Fatal("wait with no children", got)
	}
	call("delegate", map[string]any{"profile": "unknown", "prompt": "oops"}, "fresh-model")
	call("delegate", map[string]any{"profile": "p", "prompt": "oops", "session_id": root}, "not a child")
	call("wait", map[string]any{"session_ids": []string{root}}, "not a child")
	call("close", map[string]any{"session_id": root}, "not a descendant")
	// Resolve the UUID before checking ancestry. Neither tool may expose or
	// withdraw a parent's input through the child-scoped server.
	parentInput := uuid.NewString()
	if _, err := h.SendMessage(ctx, connect.NewRequest(&pb.SendMessageRequest{SessionId: root, InputId: parentInput, Text: "root", Dispatch: &pb.SendMessageRequest_SteerTurnId{}})); err != nil {
		t.Fatal(err)
	}
	nextCmd()
	parentQueue := uuid.NewString()
	if _, err := h.SendMessage(ctx, connect.NewRequest(&pb.SendMessageRequest{SessionId: root, InputId: parentQueue, Text: "queued root", Dispatch: &pb.SendMessageRequest_Queue{Queue: &emptypb.Empty{}}})); err != nil {
		t.Fatal(err)
	}
	call("get_input", map[string]any{"input_id": parentQueue}, "not a descendant")
	call("withdraw_input", map[string]any{"input_id": parentQueue}, "not a descendant")

	fast := call("delegate", map[string]any{"profile": "p", "model": "fresh-model", "prompt": "fast", "wait_s": 2}, "")
	start := nextCmd().GetStartRun()
	nextCmd()
	id := start.SessionId
	var result waitResult
	if err := json.Unmarshal([]byte(fast), &result); err != nil || start.Cwd != "/tree" || start.Model != "fresh-model" ||
		result.InputIDs[id] == "" || !slices.Equal(result.Done, []completion{{id, "birth", true, "already finished"}}) {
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
	got, err := fresh.WaitChildren(ctx, []string{id}, nil, true, 0)
	if err != nil || !slices.Equal(got.Done, result.Done) {
		t.Fatal("lost child after parent wake", got, err)
	}
	ask := call("delegate", map[string]any{"profile": "p", "prompt": "ask", "wait_s": 5}, "")
	asking := nextCmd().GetStartRun().SessionId
	nextCmd()
	if !strings.Contains(ask, `"needs_input":["`+asking+`"]`) || !strings.Contains(ask, `"input_ids":{"`+asking+`":`) {
		t.Fatal(ask)
	}
	call("close", map[string]any{"session_id": asking}, "")
	nextCmd()

	call("delegate", map[string]any{"session_id": id, "prompt": "again", "mode": "queue"}, "session ended")
	follow := map[string]any{"profile": "p", "prompt": "again", "session_id": id}
	call("delegate", follow, "")
	wake := nextCmd().GetStartRun()
	nextCmd()
	if wake.Incarnation == 0 || wake.ResumeNativeId != id {
		t.Fatal(wake)
	}
	if got := call("wait", map[string]any{"wait_s": 0, "session_ids": []string{id}}, ""); !strings.Contains(got, `"pending":["`+id+`"]`) {
		t.Fatal("idle before lifecycle", got)
	}
	var queued map[string]string
	if err := json.Unmarshal([]byte(call("delegate", follow, "")), &queued); err != nil || queued["state"] != "INPUT_STATE_QUEUED" || queued["input_id"] == "" {
		t.Fatal(queued, err)
	}
	timeout, err := fresh.WaitChildren(ctx, []string{id}, nil, true, 100*time.Millisecond)
	if err != nil || timeout.InputIDs[id] != queued["input_id"] || !slices.Equal(timeout.Pending, []string{id}) {
		t.Fatal("timeout in idle gap", timeout, err)
	}
	if got := call("wait", map[string]any{"wait_all": false}, ""); !strings.Contains(got, asking) || !strings.Contains(got, `"pending":["`+id+`"]`) {
		t.Fatal("wait for first child", got)
	}
	report := func(events ...*pb.SessionEvent) {
		t.Helper()
		if err := worker.report(ctx, id, events...); err != nil {
			t.Fatal(err)
		}
	}
	follow["mode"] = "steer"
	call("delegate", follow, "")
	if cmd := nextCmd(); cmd.GetSendInput().GetExpectedTurnId() != "birth" {
		t.Fatal(cmd)
	}
	report(&pb.SessionEvent{TurnId: "birth", Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{}}})
	if cmd := nextCmd(); cmd.CommandId != "input:"+queued["input_id"] || cmd.GetSendInput().GetText() != "again" || cmd.GetSendInput().ExpectedTurnId != "" {
		t.Fatal(cmd)
	}
	report(&pb.SessionEvent{TurnId: "turn", Payload: &pb.SessionEvent_InteractionOpened{InteractionOpened: &pb.Interaction{
		SessionId: id, ProviderRequestId: "q", IsBlocking: true, Kind: &pb.Interaction_PlanExit{PlanExit: &pb.PlanExitPrompt{}},
	}}})
	// The later-admitted steer already completed. Pin the earlier queue item now running.
	if got := call("wait", map[string]any{"input_ids": map[string]string{id: queued["input_id"]}}, ""); !strings.Contains(got, `"needs_input":["`+id+`"]`) {
		t.Fatal(got)
	}
	call("delegate", follow, "answer pending interaction or queue")
	delete(follow, "mode")
	var blocked map[string]string
	if err := json.Unmarshal([]byte(call("delegate", follow, "")), &blocked); err != nil || blocked["state"] != "INPUT_STATE_QUEUED" {
		t.Fatal(blocked, err)
	}
	input := map[string]any{"input_id": blocked["input_id"]}
	if !strings.Contains(call("get_input", input, ""), "INPUT_STATE_QUEUED") {
		t.Fatal(blocked)
	}
	if !strings.Contains(call("withdraw_input", input, ""), "again") {
		t.Fatal(blocked)
	}
	if got := call("wait", map[string]any{"session_ids": []string{id}, "input_ids": map[string]string{id: blocked["input_id"]}, "wait_s": 0}, ""); !strings.Contains(got, "INPUT_STATE_WITHDRAWN") {
		t.Fatal(got)
	}
	call("drain_queue", map[string]any{"session_id": root}, "not a descendant")
	call("drain_queue", map[string]any{"session_id": id}, "queue is empty")
	grandchild, err := h.StartSession(ctx, connect.NewRequest(&pb.StartSessionRequest{ParentId: id, HostId: "laptop", Cwd: "/work", ProfileKey: "p"}))
	if err != nil {
		t.Fatal(err)
	}
	nextCmd()
	call("close", map[string]any{"session_id": grandchild.Msg.Session.SessionId}, "")
	nextCmd()
	call("close", map[string]any{"session_id": id, "include_children": true}, "")
	nextCmd()
	closed, err := fresh.WaitChildren(ctx, []string{id}, map[string]string{id: queued["input_id"]}, true, 2*time.Second)
	if err != nil || !slices.Equal(closed.Done, []completion{{id, "turn", false, "stopped"}}) {
		t.Fatal(closed, err)
	}
	events, err := h.GetEvents(ctx, connect.NewRequest(&pb.GetEventsRequest{SessionId: root}))
	if err != nil || len(events.Msg.Events) != 4 || events.Msg.Events[0].GetNativeIdBound() == nil || events.Msg.Events[1].GetWorktreeBound() == nil || events.Msg.Events[3].GetMessage().GetInputId() != parentInput {
		t.Fatal("parent received child events", events, err)
	}
	emptyResult := call("delegate", map[string]any{"profile": "p", "prompt": "", "cwd": "/override"}, "")
	if strings.Contains(emptyResult, "input_id") || strings.Contains(emptyResult, "state") {
		t.Fatal(emptyResult)
	}
	empty := nextCmd().GetStartRun()
	if _, tracked := agent.submitted.Load(empty.SessionId); tracked || empty.Cwd != "/override" {
		t.Fatal("empty birth", empty, tracked)
	}
	call("delegate", map[string]any{"session_id": empty.SessionId, "prompt": "hello", "profile": "other"}, "fresh-model")
	if got := call("delegate", map[string]any{"profile": "p", "prompt": "oops", "model": "gone", "wait_s": 2}, ""); !strings.Contains(got, "model refused") || nextCmd().GetStartRun().GetModel() != "gone" {
		t.Fatal(got)
	}
	if got := call("delegate", map[string]any{"session_id": empty.SessionId, "prompt": "hello", "model": "gone", "wait_s": 2}, ""); !strings.Contains(got, "model refused") {
		t.Fatal(got)
	}
	if nextCmd().GetSendInput().GetModel() != "gone" {
		t.Fatal("missing send refusal")
	}
	call("delegate", map[string]any{"session_id": empty.SessionId, "prompt": "hello"}, "")
	if nextCmd().GetSendInput().GetText() != "hello" {
		t.Fatal("empty birth blocked first input")
	}
}

func TestTerminalEvidence(t *testing.T) {

	message := func(text string) *pb.SessionEvent {
		return &pb.SessionEvent{Incarnation: 7, Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Role: pb.MessageRole_MESSAGE_ROLE_ASSISTANT, Text: text}}}
	}
	end := func(id string) *pb.SessionEvent {
		return &pb.SessionEvent{Incarnation: 7, TurnId: id, Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{}}}
	}
	stopped := end("t")
	stopped.GetTurnLifecycle().Stopped = true
	failed := end("t")
	failed.GetTurnLifecycle().Failed = true
	old, scoped, partial := end("t"), message("nested"), message("partial")
	old.Incarnation, scoped.ScopeId, partial.GetMessage().Partial = 0, "scope", true
	base := []*pb.SessionEvent{old, message("stale"), end("previous")}

	if got := store.TurnResult(base, 7, "t"); got != nil {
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
		{[]*pb.SessionEvent{failed}, false, "failed"},
		{[]*pb.SessionEvent{{Incarnation: 7, TurnId: "t", WorkerSeq: 1, Payload: &pb.SessionEvent_Error{Error: &pb.ErrorEvent{}}}, end("t")}, false, "failed"},
		{[]*pb.SessionEvent{{Incarnation: 7, Payload: &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{Ok: true}}}}, false, "closed before turn completed"},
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
		got := store.TurnResult(append(base, tc.events...), 7, "t")
		if got == nil || got.Answer != tc.answer || got.OK != tc.ok {
			t.Fatal(got, tc)
		}
	}
}

func TestWaitChildrenMigratedStopBeforeLateReceipt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.sqlite")
	schema, err := os.ReadFile("../store/schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	// v4 kept the worker sequence in the column alone.
	_, err = db.Exec(string(schema) + `
		DROP VIEW session_snapshots;
		DROP TRIGGER enforce_session_i1_ins;
		DROP TRIGGER enforce_session_i1_upd;
		DROP TRIGGER enforce_starting_no_interaction_ins;
		DROP TRIGGER enforce_starting_inputs_ins;
		DROP TRIGGER enforce_starting_inputs_upd;
		ALTER TABLE sessions DROP COLUMN create_worktree;
		DROP TRIGGER apply_worker_metadata;
		DROP TABLE inputs;
		ALTER TABLE sessions RENAME COLUMN ack_seq TO read_seq;
		CREATE VIEW session_snapshots AS SELECT id,parent_id,host_id,client_launch_key,lifecycle,created_at_ms,'{}' AS snapshot FROM sessions;
		PRAGMA user_version=4;
		INSERT INTO sessions(id,host_id,provider,profile_key,cwd,lifecycle,created_at_ms,updated_at_ms)
		VALUES ('s','h','codex','p','/','active',1,1);
		INSERT INTO events(session_id,worker_seq,turn_id,kind,event_json,ts_ms) VALUES
		('s',1,'B','turn_lifecycle','{"turnLifecycle":{"stopped":true}}',1),
		('s',NULL,'A','message','{"message":{"role":"MESSAGE_ROLE_USER","text":"late"}}',2);`)
	if err := errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	h, err := hub.New(st)
	if err != nil {
		t.Fatal(err)
	}
	a := Agent{Client: hub.Admin{Hub: h}, Subscribe: h.Subscribe}
	got, err := a.WaitChildren(t.Context(), []string{"s"}, nil, true, 0)
	if err != nil || !slices.Equal(got.Done, []completion{{"s", "B", false, "stopped"}}) || len(got.Pending) != 0 {
		t.Fatal(got, err)
	}
}

func TestWaitChildrenSkipsLateReceiptAfterWake(t *testing.T) {
	for _, phase := range []pb.SessionPhase{pb.SessionPhase_SESSION_PHASE_IDLE, pb.SessionPhase_SESSION_PHASE_ENDED} {
		t.Run(phase.String(), func(t *testing.T) {
			ctx := t.Context()
			ts, st := newHTTPHub(t, []string{"me"}, func(context.Context, string) (string, error) { return "me", nil })
			h := rpc.NewSkidServiceClient(ts.Client(), ts.URL)
			worker, next := mcpWorker(t, ts.Client(), ts.URL)
			start, err := h.StartSession(ctx, connect.NewRequest(&pb.StartSessionRequest{HostId: "laptop", ProfileKey: "p", Cwd: "/work"}))
			if err != nil {
				t.Fatal(err)
			}
			id := start.Msg.Session.SessionId
			report := func(events ...*pb.SessionEvent) {
				t.Helper()
				if err := worker.report(ctx, id, events...); err != nil {
					t.Fatal(err)
				}
			}
			exit := &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{Ok: true}}
			next()
			report(&pb.SessionEvent{Payload: exit})
			iid := uuid.NewString()
			wake, err := h.SendMessage(ctx, connect.NewRequest(&pb.SendMessageRequest{SessionId: id, InputId: iid, Text: "again", Dispatch: &pb.SendMessageRequest_SteerTurnId{}}))
			if err != nil || wake.Msg.State != pb.InputState_INPUT_STATE_QUEUED {
				t.Fatal(wake, err)
			}
			next()
			next()
			input, err := h.GetInput(ctx, connect.NewRequest(&pb.GetInputRequest{InputId: iid}))
			if err != nil || input.Msg.Incarnation == 0 {
				t.Fatal(input, err)
			}
			turnID := input.Msg.TurnId
			report(&pb.SessionEvent{TurnId: turnID, Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Role: pb.MessageRole_MESSAGE_ROLE_ASSISTANT, Text: "answer B"}}},
				&pb.SessionEvent{TurnId: turnID, Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{}}})
			if phase == pb.SessionPhase_SESSION_PHASE_ENDED {
				report(&pb.SessionEvent{Payload: exit})
			}
			// v6 cannot insert the stale receipt that older ledgers contain.
			if err := st.WriteTx(ctx, func(tx *store.Tx) (func(), error) {
				_, err := tx.AppendEvent(&pb.SessionEvent{SessionId: id, TurnId: "A", Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Role: pb.MessageRole_MESSAGE_ROLE_USER, Text: "late"}}})
				return nil, err
			}); err != store.ErrInvalidState {
				t.Fatal(err)
			}
			got, err := NewAgent(h, "").WaitChildren(ctx, []string{id}, nil, true, 0)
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
	firstCmd := next()
	id := firstCmd.GetStartRun().SessionId
	firstID := strings.TrimPrefix(next().CommandId, "input:")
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
		err = worker.report(ctx, id, &pb.SessionEvent{TurnId: "birth", Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{}}})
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
	result, err := a.WaitChildren(ctx, []string{id, id}, nil, true, time.Second)
	if err != nil || result.InputIDs[id] != firstID || len(result.Pending) != 0 || !slices.Equal(result.Done, []completion{{id, "birth", true, ""}}) {
		t.Fatal(result, err)
	}
	// The second receipt is already stored when the first delegate starts waiting.
	a.Subscribe = subscribe
	pinned, err := a.WaitChildren(ctx, []string{id}, map[string]string{id: firstID}, true, 0)
	if err != nil || !slices.Equal(pinned.Done, result.Done) {
		t.Fatal("delegate lost its own receipt", pinned, err)
	}
}

func TestWaitInitialSnapshotDeadline(t *testing.T) {
	a := Agent{Subscribe: func(ctx context.Context, _ *pb.SubscribeEventsRequest, _ func(*pb.SubscribeEventsResponse) error) error {
		<-ctx.Done()
		return ctx.Err()
	}}
	got, err := a.WaitChildren(t.Context(), []string{"b", "a", "a"}, nil, true, time.Millisecond)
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
		got, err := a.WaitChildren(t.Context(), []string{"a"}, nil, true, 2*time.Millisecond)
		if err != nil || !slices.Equal(got.Pending, []string{"a"}) {
			t.Fatal(got, err)
		}
		for _, timeout := range []time.Duration{0, time.Second} {
			if _, err := a.WaitChildren(t.Context(), []string{"a"}, nil, true, timeout); err != wire {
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
	worker, next := mcpWorker(t, http.DefaultClient, base)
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
	start := connect.NewRequest(&pb.StartSessionRequest{HostId: "laptop", ProfileKey: "p", Cwd: "/", InitialPrompt: "go", InputId: uuid.NewString(), ClientLaunchKey: "key"})
	human, err := admin.StartSession(ctx, start)
	if err != nil || human.Msg.Session.ClientLaunchKey != "" {
		t.Fatal(human, err)
	}
	hid := human.Msg.Session.SessionId
	next()
	next()
	_, err = j.StartSession(ctx, connect.NewRequest(&pb.StartSessionRequest{ParentId: hid, ClientLaunchKey: "key"}))
	want(err, connect.CodeInvalidArgument)
	start.Msg.InputId = uuid.NewString()
	launch, err := j.StartSession(ctx, start)
	if err != nil || launch.Msg.Session.ParentId != "" || launch.Msg.Session.ClientLaunchKey != "key" {
		t.Fatal(launch, err)
	}
	id := launch.Msg.Session.SessionId
	next()
	next()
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
	send := &pb.SendMessageRequest{SessionId: hid, Text: "deny", InputId: uuid.NewString(), Dispatch: &pb.SendMessageRequest_Queue{Queue: &emptypb.Empty{}}}
	_, err = j.SendMessage(ctx, connect.NewRequest(send))
	want(err, connect.CodePermissionDenied)
	_, err = j.CancelTurn(ctx, connect.NewRequest(&pb.CancelTurnRequest{SessionId: hid}))
	want(err, connect.CodePermissionDenied)
	_, err = j.CloseSession(ctx, connect.NewRequest(&pb.CloseSessionRequest{SessionId: hid}))
	want(err, connect.CodePermissionDenied)
	_, err = admin.StartSession(ctx, connect.NewRequest(&pb.StartSessionRequest{HostId: "laptop", ProfileKey: "p", Cwd: "/", ParentId: id}))
	want(err, connect.CodeNotFound)
	_, err = NewAgent(admin, id).delegate(ctx, delegateInput{Profile: "p", Prompt: "child"})
	want(err, connect.CodeNotFound)
	send.SessionId = id
	_, err = admin.SendMessage(ctx, connect.NewRequest(send))
	want(err, connect.CodePermissionDenied)
	_, err = admin.AnswerInteraction(ctx, connect.NewRequest(&pb.AnswerInteractionRequest{SessionId: id, Answer: &pb.InteractionAnswer{Kind: &pb.InteractionAnswer_Cancel{Cancel: true}}}))
	want(err, connect.CodePermissionDenied)
	_, err = admin.RenameSession(ctx, connect.NewRequest(&pb.RenameSessionRequest{SessionId: id, ManualTitle: "deny"}))
	want(err, connect.CodePermissionDenied)
	_, err = admin.CancelTurn(ctx, connect.NewRequest(&pb.CancelTurnRequest{SessionId: id}))
	want(err, connect.CodePermissionDenied)
	_, err = admin.CloseSession(ctx, connect.NewRequest(&pb.CloseSessionRequest{SessionId: id}))
	want(err, connect.CodePermissionDenied)
	// Operator discovery skips Jarvis roots, but explicit requests fail.
	operator := NewAgent(admin, "")
	discovered, err := operator.WaitChildren(ctx, nil, nil, true, 0)
	if err != nil || !slices.Equal(discovered.Pending, []string{hid}) {
		t.Fatal(discovered, err)
	}
	_, err = operator.WaitChildren(ctx, []string{id}, nil, true, 0)
	want(err, connect.CodePermissionDenied)
	queued, err := j.SendMessage(ctx, connect.NewRequest(send))
	if err != nil || queued.Msg.State != pb.InputState_INPUT_STATE_QUEUED {
		t.Fatal(queued, err)
	}
	get := connect.NewRequest(&pb.GetInputRequest{InputId: send.InputId})
	_, err = admin.GetInput(ctx, get)
	want(err, connect.CodePermissionDenied)
	_, err = j.GetInput(ctx, connect.NewRequest(&pb.GetInputRequest{SessionId: hid}))
	want(err, connect.CodePermissionDenied)
	row, err := j.GetInput(ctx, get)
	if err != nil || row.Msg.SessionId != id || row.Msg.State != queued.Msg.State {
		t.Fatal(row, err)
	}
	withdraw := connect.NewRequest(&pb.WithdrawInputRequest{InputId: send.InputId})
	_, err = admin.WithdrawInput(ctx, withdraw)
	want(err, connect.CodePermissionDenied)
	payload, err := j.WithdrawInput(ctx, withdraw)
	if err != nil || payload.Msg.Payload.Text != send.Text {
		t.Fatal(payload, err)
	}
	_, err = admin.DrainQueue(ctx, connect.NewRequest(&pb.DrainQueueRequest{SessionId: id}))
	want(err, connect.CodePermissionDenied)
	_, err = j.DrainQueue(ctx, connect.NewRequest(&pb.DrainQueueRequest{SessionId: hid}))
	want(err, connect.CodePermissionDenied)
	m := &pb.MessageEvent{Role: pb.MessageRole_MESSAGE_ROLE_USER, Text: "spoof"}
	ev := &pb.SessionEvent{SessionId: id, Payload: &pb.SessionEvent_Message{Message: m}}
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
	if err != nil || len(rows.Msg.Events) != 4 || rows.Msg.Events[0].GetNativeIdBound() == nil || !rows.Msg.Events[1].GetTurnLifecycle().GetStarted() || rows.Msg.Events[2].GetMessage().GetInputId() != start.Msg.InputId || rows.Msg.Events[3].ScopeId != "native" || rows.Msg.Events[3].GetMessage().Role != pb.MessageRole_MESSAGE_ROLE_USER {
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
	send.InputId = uuid.NewString()
	if _, err = j.SendMessage(ctx, connect.NewRequest(send)); err != nil {
		t.Fatal(err)
	}
	if err = worker.report(ctx, id, &pb.SessionEvent{TurnId: "birth", Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{Stopped: true}}}); err != nil {
		t.Fatal(err)
	}
	drained, err := j.DrainQueue(ctx, connect.NewRequest(&pb.DrainQueueRequest{SessionId: id}))
	if err != nil || drained.Msg.InputId != send.InputId || drained.Msg.State != pb.InputState_INPUT_STATE_DISPATCHED {
		t.Fatal(drained, err)
	}
	if next().GetCancelTurn() == nil || next().CommandId != "input:"+send.InputId {
		t.Fatal("missing cancel or drain")
	}
	if _, err = j.CloseSession(ctx, connect.NewRequest(&pb.CloseSessionRequest{SessionId: id})); err != nil {
		t.Fatal(err)
	}
	if next().GetStopSession() == nil {
		t.Fatal("missing stop")
	}
}

func TestWaitRevalidatesSameTurnSteer(t *testing.T) {
	ctx := t.Context()
	ts, st := newHTTPHub(t, []string{"me"}, func(context.Context, string) (string, error) { return "me", nil })
	w, next := mcpWorker(t, ts.Client(), ts.URL)
	h := rpc.NewSkidServiceClient(ts.Client(), ts.URL)
	a := NewAgent(h, "")
	if _, err := a.delegate(ctx, delegateInput{Host: "laptop", Cwd: "/", Profile: "p", Prompt: "first"}); err != nil {
		t.Fatal(err)
	}
	id := next().GetStartRun().SessionId
	next()
	ask := &pb.Interaction{SessionId: id, ProviderRequestId: "q", IsBlocking: true, Kind: &pb.Interaction_PlanExit{PlanExit: &pb.PlanExitPrompt{}}}
	if err := w.report(ctx, id, &pb.SessionEvent{TurnId: "birth", Payload: &pb.SessionEvent_InteractionOpened{InteractionOpened: ask}}); err != nil {
		t.Fatal(err)
	}
	stale, err := h.GetSnapshot(ctx, connect.NewRequest(fullSnapshot()))
	if err != nil || session(stale.Msg, id).Phase != pb.SessionPhase_SESSION_PHASE_AWAITING_INTERACTION {
		t.Fatal(stale, err)
	}
	if _, err := h.AnswerInteraction(ctx, connect.NewRequest(&pb.AnswerInteractionRequest{SessionId: id, ProviderRequestId: "q", Answer: &pb.InteractionAnswer{Kind: &pb.InteractionAnswer_ApprovePlan{ApprovePlan: true}}})); err != nil {
		t.Fatal(err)
	}
	next()
	// Delay delivery of the old snapshot across the answer and a new steer.
	a.Subscribe = func(_ context.Context, _ *pb.SubscribeEventsRequest, send func(*pb.SubscribeEventsResponse) error) error {
		return send(&pb.SubscribeEventsResponse{Update: &pb.SubscribeEventsResponse_Snapshot{Snapshot: stale.Msg}})
	}
	assertPending := func(iid string) {
		t.Helper()
		got, err := a.WaitChildren(ctx, nil, map[string]string{id: iid}, true, 0)
		if err != nil || got.InputIDs[id] != iid || !slices.Equal(got.Pending, []string{id}) || len(got.NeedsInput)+len(got.Done) != 0 {
			t.Fatal(got, err)
		}
	}
	if _, err := a.delegate(ctx, delegateInput{SessionID: id, Prompt: "steer", Mode: "steer"}); err != nil {
		t.Fatal(err)
	}
	cmd := next()
	if cmd.GetSendInput().GetExpectedTurnId() != "birth" {
		t.Fatal(cmd)
	}
	assertPending(strings.TrimPrefix(cmd.CommandId, "input:"))
	// The same stale snapshot predates both queued and dispatched UUIDs.
	if _, err := a.delegate(ctx, delegateInput{SessionID: id, Prompt: "queue"}); err != nil {
		t.Fatal(err)
	}
	queued, err := h.GetInput(ctx, connect.NewRequest(&pb.GetInputRequest{SessionId: id}))
	if err != nil || queued.Msg.State != pb.InputState_INPUT_STATE_QUEUED {
		t.Fatal(queued, err)
	}
	assertPending(queued.Msg.InputId)
	iid := uuid.NewString()
	if err := st.WriteTx(ctx, func(tx *store.Tx) (func(), error) {
		return nil, tx.AdmitDispatched(id, iid, "buffered", nil, nil, "", nil, 0)
	}); err != nil {
		t.Fatal(err)
	}
	assertPending(iid)
	// The old ask also predates dispatch of an input it still lists as queued.
	session(stale.Msg, id).PendingInputs = []*pb.PendingInput{{InputId: iid, State: pb.InputState_INPUT_STATE_QUEUED}}
	assertPending(iid)
	session(stale.Msg, id).Phase = pb.SessionPhase_SESSION_PHASE_IDLE
	assertPending(queued.Msg.InputId)
}

func TestWaitLegacyAndFirstRefusal(t *testing.T) {
	ctx := t.Context()
	ts, _ := newHTTPHub(t, []string{"me"}, func(context.Context, string) (string, error) { return "me", nil })
	w, next := mcpWorker(t, ts.Client(), ts.URL)
	h := rpc.NewSkidServiceClient(ts.Client(), ts.URL)
	a := NewAgent(h, "")
	empty := func() string {
		t.Helper()
		if _, err := a.delegate(ctx, delegateInput{Host: "laptop", Profile: "p", Cwd: "/"}); err != nil {
			t.Fatal(err)
		}
		return next().GetStartRun().SessionId
	}
	id := empty()
	if err := w.report(ctx, id,
		&pb.SessionEvent{TurnId: "old", Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Role: pb.MessageRole_MESSAGE_ROLE_ASSISTANT, Text: "legacy"}}},
		&pb.SessionEvent{TurnId: "old", Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{}}},
		&pb.SessionEvent{Payload: &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{Ok: true}}}); err != nil {
		t.Fatal(err)
	}
	got, err := a.WaitChildren(ctx, []string{id}, nil, true, 0)
	if err != nil || len(got.InputIDs) != 0 || !slices.Equal(got.Done, []completion{{id, "old", true, "legacy"}}) {
		t.Fatal(got, err)
	}
	id = empty()
	iid := uuid.NewString()
	a.Subscribe = func(ctx context.Context, q *pb.SubscribeEventsRequest, send func(*pb.SubscribeEventsResponse) error) error {
		snap, err := h.GetSnapshot(ctx, connect.NewRequest(q.Snapshot))
		if err != nil {
			return err
		}
		if err := send(&pb.SubscribeEventsResponse{Update: &pb.SubscribeEventsResponse_Snapshot{Snapshot: snap.Msg}}); err != nil {
			return err
		}
		_, err = h.SendMessage(ctx, connect.NewRequest(&pb.SendMessageRequest{SessionId: id, InputId: iid, Text: "first", Model: "gone", Dispatch: &pb.SendMessageRequest_SteerTurnId{}}))
		if err != nil {
			t.Fatal(err)
		}
		next()
		snap, err = h.GetSnapshot(ctx, connect.NewRequest(q.Snapshot))
		if err != nil {
			return err
		}
		return send(&pb.SubscribeEventsResponse{Update: &pb.SubscribeEventsResponse_SessionUpsert{SessionUpsert: session(snap.Msg, id)}})
	}
	got, err = a.WaitChildren(ctx, []string{id}, nil, true, 2*time.Second)
	if err != nil || got.InputIDs[id] != iid || !slices.Equal(got.Done, []completion{{id, "", false, "INPUT_STATE_REFUSED model refused"}}) {
		t.Fatal(got, err)
	}
}

func TestAdminMCPInputs(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ts, _ := newHTTPHub(t, []string{"me"}, func(context.Context, string) (string, error) { return "me", nil })
	w, next := mcpWorker(t, ts.Client(), ts.URL)
	client, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, &mcp.StreamableClientTransport{Endpoint: ts.URL + "/mcp", HTTPClient: ts.Client()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	tools, err := client.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
	}
	if strings.Join(names, " ") != "answer_interaction cancel_turn close close_session delegate drain_queue get_diff get_events get_input get_quota list_sessions send_message spawn_session wait withdraw_input" {
		t.Fatal(names)
	}
	call := func(name string, args map[string]any) map[string]any {
		t.Helper()
		r, err := client.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		text := r.Content[0].(*mcp.TextContent).Text
		var out map[string]any
		if err := json.Unmarshal([]byte(text), &out); err != nil || r.IsError {
			t.Fatal(name, text, err)
		}
		return out
	}
	spawn := map[string]any{"host_id": "laptop", "profile_key": "p", "cwd": "/"}
	empty := call("spawn_session", spawn)
	if len(empty) != 1 || empty["session"] == nil {
		t.Fatal(empty)
	}
	id := next().GetStartRun().SessionId
	result := call("send_message", map[string]any{"session_id": id, "attachments": []map[string]any{{"filename": "x", "data": "AQI="}}})
	cmd := next()
	if result["state"] != "INPUT_STATE_DISPATCHED" || result["input_id"] != strings.TrimPrefix(cmd.CommandId, "input:") || !slices.Equal(cmd.GetSendInput().Attachments[0].Data, []byte{1, 2}) {
		t.Fatal(result, cmd)
	}
	iid := uuid.NewString()
	result = call("send_message", map[string]any{"session_id": id, "input_id": strings.ToUpper(iid), "text": "steer", "mode": "steer", "expected_turn_id": "birth"})
	if result["input_id"] != iid || next().GetSendInput().GetExpectedTurnId() != "birth" {
		t.Fatal(result)
	}
	queued := call("send_message", map[string]any{"session_id": id, "text": "queued", "mode": "queue"})
	if queued["state"] != "INPUT_STATE_QUEUED" {
		t.Fatal(queued)
	}
	if err := w.report(ctx, id, &pb.SessionEvent{TurnId: "birth", Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{Failed: true}}}); err != nil {
		t.Fatal(err)
	}
	sessionArgs := map[string]any{"session_id": id}
	if got := call("wait", map[string]any{"session_ids": []string{id}, "wait_s": 0}); got["done"].([]any)[0].(map[string]any)["answer"] != "queued input parked" {
		t.Fatal(got)
	}
	if got := call("drain_queue", sessionArgs); got["inputId"] != queued["input_id"] || got["state"] != "INPUT_STATE_DISPATCHED" {
		t.Fatal(got)
	}
	next()
	spawn["initial_prompt"] = "first"
	result = call("spawn_session", spawn)
	next()
	if cmd := next(); result["state"] != "INPUT_STATE_QUEUED" || result["input_id"] != strings.TrimPrefix(cmd.CommandId, "input:") {
		t.Fatal(result, cmd)
	}
}

func TestDelegateKeepsInputIdentityOnError(t *testing.T) {
	ctx := t.Context()
	ts, _ := newHTTPHub(t, []string{"me"}, func(context.Context, string) (string, error) { return "me", nil })
	a := NewAgent(rpc.NewSkidServiceClient(ts.Client(), ts.URL), "")
	_, err := a.delegate(ctx, delegateInput{Host: "offline", Profile: "p", Cwd: "/", Prompt: "unknown"})
	if connect.CodeOf(err) != connect.CodeUnavailable || !strings.HasPrefix(err.Error(), "input_id=") {
		t.Fatal(err)
	}
	_, next := mcpWorker(t, ts.Client(), ts.URL)
	a.Subscribe = func(context.Context, *pb.SubscribeEventsRequest, func(*pb.SubscribeEventsResponse) error) error {
		return io.ErrUnexpectedEOF
	}
	_, err = a.delegate(ctx, delegateInput{Host: "laptop", Profile: "p", Cwd: "/", Prompt: "wait", WaitS: 1})
	cmd := next()
	if !errors.Is(err, io.ErrUnexpectedEOF) || !strings.Contains(err.Error(), "session_id="+cmd.GetStartRun().SessionId+" input_id="+strings.TrimPrefix(next().CommandId, "input:")) {
		t.Fatal(err, cmd)
	}
}

func TestLegacyTurnIgnoresLateReceipt(t *testing.T) {
	// A migrated receipt is an unsequenced user message from a previous run.
	events := []*pb.SessionEvent{
		{Seq: 1, Payload: &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{Ok: true}}},
		{Seq: 2, WorkerSeq: 2, Incarnation: 1, TurnId: "B", Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Role: pb.MessageRole_MESSAGE_ROLE_ASSISTANT, Text: "answer B"}}},
		{Seq: 3, WorkerSeq: 3, Incarnation: 1, TurnId: "B", Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{}}},
		{Seq: 4, Incarnation: 1, Payload: &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{Ok: true}}},
		{Seq: 5, TurnId: "A", Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Role: pb.MessageRole_MESSAGE_ROLE_USER, Text: "late"}}},
	}
	inc, turn := legacyTurn(&pb.Session{Incarnation: 4, Phase: pb.SessionPhase_SESSION_PHASE_ENDED}, events)
	if got := store.TurnResult(events, inc, turn); inc != 1 || turn != "B" || got == nil || !got.OK || got.Answer != "answer B" {
		t.Fatal(inc, turn, got)
	}
	// A late receipt from the same run cannot mask the latest stop either.
	events[2].GetTurnLifecycle().Stopped = true
	events[4].Incarnation = 1
	inc, turn = legacyTurn(&pb.Session{Incarnation: 4, Phase: pb.SessionPhase_SESSION_PHASE_ENDED}, events)
	if got := store.TurnResult(events, inc, turn); turn != "B" || got == nil || got.OK || got.Answer != "stopped" {
		t.Fatal(inc, turn, got)
	}
}
