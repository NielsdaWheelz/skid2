package server

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	rpc "github.com/NielsdaWheelz/skid2/gen/skid/v1/skidv1connect"
	"github.com/NielsdaWheelz/skid2/internal/hub"
	"github.com/NielsdaWheelz/skid2/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/encoding/protojson"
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
	h, err := hub.New(st, nil)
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

func serveUnixAndTCP(t *testing.T, cfg Config) string {
	t.Helper()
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
	h, err := hub.New(st, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, h, cfg, unix, tcp) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	})
	return tcp.Addr().String()
}

func TestServeUnixAndTCP(t *testing.T) {
	t.Chdir(t.TempDir())
	addr := serveUnixAndTCP(t, Config{TailscaleSocket: "absent.sock", TLSDomain: " . "})
	local := &http.Client{Transport: UnixTransport("hub.sock")}
	t.Cleanup(local.CloseIdleConnections)
	req := connect.NewRequest(&pb.GetSnapshotRequest{})
	if _, err := rpc.NewSkidServiceClient(local, "http://unix").GetSnapshot(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if _, err := rpc.NewSkidServiceClient(http.DefaultClient, "http://"+addr).GetSnapshot(t.Context(), req); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("tcp request without tailnet identity: %v", err)
	}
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
	return append(pair, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})...), roots
}

func TestTailscaleTLS(t *testing.T) {
	t.Chdir(t.TempDir())
	const domain, wrong = "hub.example.ts.net", "wrong.example.ts.net"
	// Both names verify on the client, so only the server can reject the wrong SNI.
	pair, roots := testCertPair(t, domain, wrong)
	var fetches atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /localapi/v0/cert/"+domain, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("type") != "pair" {
			t.Errorf("unexpected cert query: %s", r.URL.RawQuery)
		}
		fetches.Add(1)
		_, _ = w.Write(pair)
	})
	mux.HandleFunc("GET /localapi/v0/whois", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"UserProfile":{"LoginName":"me"}}`)
	})
	socket, err := net.Listen("unix", "tailscaled.sock")
	if err != nil {
		t.Fatal(err)
	}
	daemon := &http.Server{Handler: mux}
	go func() { _ = daemon.Serve(socket) }()
	t.Cleanup(func() { _ = daemon.Close() })
	addr := serveUnixAndTCP(t, Config{TLSDomain: " " + domain + ". ", AllowedLogins: []string{"me"}, TailscaleSocket: "tailscaled.sock"})
	for range 2 {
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
	if fetches.Load() != 1 {
		t.Fatalf("certificate fetched %d times", fetches.Load())
	}
	if conn, err := tls.Dial("tcp", addr, &tls.Config{ServerName: wrong, RootCAs: roots}); err == nil {
		_ = conn.Close()
		t.Fatal("TLS handshake accepted the wrong SNI")
	}
	local := &http.Client{Transport: UnixTransport("hub.sock")}
	t.Cleanup(local.CloseIdleConnections)
	if _, err := rpc.NewSkidServiceClient(local, "http://unix").GetSnapshot(t.Context(), connect.NewRequest(&pb.GetSnapshotRequest{})); err != nil {
		t.Fatal(err)
	}
}

func TestDefaultWhoIs(t *testing.T) {
	t.Chdir(t.TempDir())
	socket := "tailscaled.sock"
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	const remote = "[fd7a:115c:a1e0::1]:45678"
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "local-tailscaled.sock" || r.Method != "GET" || r.URL.Path != "/localapi/v0/whois" {
			t.Errorf("unexpected whois request: %s %s %s", r.Method, r.Host, r.URL)
		}
		switch r.URL.Query().Get("addr") {
		case remote:
			_, _ = io.WriteString(w, `{"Node":{"StableID":"nABC","ID":12,"Name":"laptop.ts.net."},"UserProfile":{"LoginName":"me" }}`)
		case "older-node":
			_, _ = io.WriteString(w, `{"Node":{"ID":9007199254740993}}`)
		default:
			http.NotFound(w, r)
		}
	})}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(listener) }()
	t.Cleanup(func() {
		_ = srv.Close()
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			t.Error(err)
		}
	})
	t.Setenv("TAILSCALE_SOCKET", socket)
	lookup := DefaultWhoIs("")
	who, err := lookup(t.Context(), remote)
	if err != nil || who != "me" {
		t.Fatalf("whois returned %+v, %v", who, err)
	}
	who, err = lookup(t.Context(), "older-node")
	if err != nil || who != "" {
		t.Fatalf("empty login: %+v, %v", who, err)
	}
	if _, err := lookup(t.Context(), "unknown"); err == nil {
		t.Fatal("whois accepted a failed lookup")
	}
}

func TestTailnetAuth(t *testing.T) {
	for _, tc := range []struct {
		name    string
		login   string
		allowed []string
		want    connect.Code
	}{
		{"allowed", "me", []string{"me"}, 0},
		{"other", "stranger", []string{"me"}, connect.CodeUnauthenticated},
		{"unconfigured", "me", nil, connect.CodeUnauthenticated},
		{"missing identity", "", []string{""}, connect.CodeUnauthenticated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lookup := func(_ context.Context, remote string) (string, error) {
				if _, _, err := net.SplitHostPort(remote); err != nil {
					t.Errorf("missing peer address: %v", err)
				}
				return tc.login, nil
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
			if tc.want == 0 {
				req := connect.NewRequest(&pb.ReportEventsRequest{HostId: "laptop", WorkerBootId: "boot"})
				req.Header().Set("X-Skid-Session-Id", "caller")
				if _, err := worker.ReportEvents(ctx, req); connect.CodeOf(err) != connect.CodePermissionDenied {
					t.Fatalf("session-attributed worker: %v", err)
				}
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

type mcpTransport struct {
	http.RoundTripper
	sid atomic.Pointer[string]
}

func (tr *mcpTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if sid := tr.sid.Load(); sid != nil {
		req = req.Clone(req.Context())
		req.Header.Set("X-Skid-Session-Id", *sid)
	}
	return tr.RoundTripper.RoundTrip(req)
}

func TestMCPTools(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ts, _ := newHTTPHub(t, []string{"me"}, func(context.Context, string) (string, error) { return "me", nil })
	worker := rpc.NewWorkerServiceClient(ts.Client(), ts.URL)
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
			switch {
			case cmd.GetSendInput() != nil:
				receipt.Result = &pb.ReportCommandResultRequest_TurnId{TurnId: "turn"}
			case cmd.GetReadDiff() != nil:
				receipt.Result = &pb.ReportCommandResultRequest_Diff{Diff: &pb.DiffPayload{Branch: "main"}}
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
	defer func() {
		cancel()
		<-done
		if err := stream.Close(); err != nil && !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	}()
	nextCmd := func() *pb.WorkerCommand {
		t.Helper()
		select {
		case cmd := <-commands:
			return cmd
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return nil
		}
	}

	tr := &mcpTransport{RoundTripper: ts.Client().Transport}
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: ts.URL + "/mcp", HTTPClient: &http.Client{Transport: tr}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := session.Close(); err != nil {
			t.Error(err)
		}
	}()
	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	var spawnReq []string
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
		if tool.Name == "spawn_session" {
			if m, ok := tool.InputSchema.(map[string]any); ok {
				for _, r := range m["required"].([]any) {
					spawnReq = append(spawnReq, r.(string))
				}
			}
		}
	}
	slices.Sort(names)
	if want := []string{"answer_interaction", "cancel_turn", "close_session", "get_diff", "get_events", "get_quota", "list_sessions", "send_message", "spawn_session"}; !slices.Equal(names, want) {
		t.Fatalf("tools: %v", names)
	}
	if want := []string{"host_id", "profile_key", "cwd"}; !slices.Equal(spawnReq, want) {
		t.Fatalf("spawn_session required: %v, want %v", spawnReq, want)
	}

	call := func(name string, args map[string]any, out proto.Message) {
		t.Helper()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Content) != 1 {
			t.Fatalf("%s: unexpected content %v", name, res.Content)
		}
		content, ok := res.Content[0].(*mcp.TextContent)
		if !ok {
			t.Fatalf("%s: content type %T", name, res.Content[0])
		}
		if res.IsError {
			t.Fatalf("%s: %s", name, content.Text)
		}
		if err := protojson.Unmarshal([]byte(content.Text), out); err != nil {
			t.Fatal(err)
		}
	}
	start := new(pb.StartSessionResponse)
	call("spawn_session", map[string]any{"host_id": "laptop", "profile_key": "p", "cwd": "/work"}, start)
	sid := start.GetSession().GetSessionId()
	spawn := nextCmd().GetStartRun()
	if sid == "" || spawn.GetSessionId() != sid {
		t.Fatal("start did not dispatch the new session")
	}
	list := new(pb.GetSnapshotResponse)
	call("list_sessions", map[string]any{"include_ended": true, "ended_limit": 2}, list)
	if len(list.Sessions) != 1 || list.Sessions[0].SessionId != sid {
		t.Fatal(list)
	}
	sent := new(pb.SendMessageResponse)
	call("send_message", map[string]any{
		"session_id": sid, "text": "hello",
		"attachments": []map[string]any{{"filename": "x", "data": "AP8="}},
	}, sent)
	msg := nextCmd().GetSendInput()
	if msg.GetText() != "hello" || sent.TurnId != "turn" || len(msg.Attachments) != 1 || !slices.Equal(msg.Attachments[0].Data, []byte{0, 255}) {
		t.Fatalf("message: %v, %v, %v", msg, sent, err)
	}
	events := new(pb.GetEventsResponse)
	call("get_events", map[string]any{"session_id": sid, "limit": 1}, events)
	if len(events.Events) != 1 || events.Events[0].GetMessage().GetText() != "hello" {
		t.Fatal(events)
	}
	call("get_quota", nil, new(pb.GetQuotaResponse))
	diff := new(pb.GetDiffResponse)
	call("get_diff", map[string]any{"session_id": sid}, diff)
	if diff.GetDiff().GetBranch() != "main" || nextCmd().GetReadDiff().GetCwd() != "/work" {
		t.Fatal(diff)
	}

	interaction := &pb.Interaction{SessionId: sid, ProviderRequestId: "plan", Kind: &pb.Interaction_PlanExit{PlanExit: &pb.PlanExitPrompt{}}}
	_, err = worker.ReportEvents(ctx, connect.NewRequest(&pb.ReportEventsRequest{
		HostId: "laptop", WorkerBootId: "boot",
		Events: []*pb.SessionEvent{{SessionId: sid, WorkerSeq: 1, Payload: &pb.SessionEvent_InteractionOpened{InteractionOpened: interaction}}},
	}))
	if err != nil {
		t.Fatal(err)
	}
	call("answer_interaction", map[string]any{"session_id": sid, "provider_request_id": "plan", "approve_plan": false}, new(pb.AnswerInteractionResponse))
	ans := nextCmd()
	reject, ok := ans.GetAnswerInteraction().GetAnswer().GetKind().(*pb.InteractionAnswer_ApprovePlan)
	if !ok || reject.ApprovePlan || ans.CommandId == "" {
		t.Fatal(ans)
	}
	call("cancel_turn", map[string]any{"session_id": sid, "turn_id": "turn"}, new(pb.CancelTurnResponse))
	if turn := nextCmd().GetCancelTurn().GetTurnId(); turn != "turn" {
		t.Fatal(turn)
	}

	tr.sid.Store(&sid)
	child := new(pb.StartSessionResponse)
	call("spawn_session", map[string]any{"host_id": "laptop", "profile_key": "p", "cwd": "/child"}, child)
	if child.Session.ParentId != sid || nextCmd().GetStartRun().GetSessionId() != child.Session.SessionId {
		t.Fatalf("session header did not supply parent: %v", child)
	}
	closed := new(pb.CloseSessionResponse)
	call("close_session", map[string]any{"session_id": child.Session.SessionId}, closed)
	if !slices.Equal(closed.ClosingSessionIds, []string{child.Session.SessionId}) || nextCmd().GetStopSession().GetSessionId() != child.Session.SessionId {
		t.Fatal(closed)
	}
}
