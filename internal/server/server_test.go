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
	h := hub.New(st)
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
	h := hub.New(st)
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
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	tools, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: "http://unix/mcp", HTTPClient: local}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tools.Close() }()
	if result, err := tools.CallTool(t.Context(), &mcp.CallToolParams{Name: "wait"}); err != nil || result.IsError {
		t.Fatalf("unix subscription: %v %v", result, err)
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

func mcpWorker(t *testing.T, ts *httptest.Server) (rpc.WorkerServiceClient, func() *pb.WorkerCommand) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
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

func TestMCPTools(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ts, _ := newHTTPHub(t, []string{"me"}, func(context.Context, string) (string, error) { return "me", nil })
	worker, nextCmd := mcpWorker(t, ts)
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: ts.URL + "/mcp", HTTPClient: ts.Client()}, nil)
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
	if want := []string{"answer_interaction", "cancel_turn", "close", "close_session", "delegate", "get_diff", "get_events", "get_quota", "list_sessions", "send_message", "spawn_session", "wait"}; !slices.Equal(names, want) {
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
	wait, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "wait", Arguments: map[string]any{"wait_s": 0}})
	if err != nil || wait.IsError || !strings.Contains(wait.Content[0].(*mcp.TextContent).Text, sid) {
		t.Fatalf("http wait: %v %v", wait, err)
	}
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
	call("get_diff", map[string]any{"session_id": sid, "files_only": true}, diff)
	if cmd := nextCmd().GetReadDiff(); diff.GetDiff().GetBranch() != "main" || cmd.GetCwd() != "/work" || !cmd.FilesOnly {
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

	child := new(pb.StartSessionResponse)
	call("spawn_session", map[string]any{"host_id": "laptop", "profile_key": "p", "cwd": "/child", "parent_id": sid}, child)
	if child.Session.ParentId != sid || nextCmd().GetStartRun().GetSessionId() != child.Session.SessionId {
		t.Fatalf("explicit parent lost: %v", child)
	}
	id := child.Session.SessionId
	follow, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "delegate", Arguments: map[string]any{"session_id": id, "prompt": "continue", "model": "custom"}})
	if err != nil || follow.IsError || nextCmd().GetSendInput().GetModel() != "custom" {
		t.Fatalf("operator follow-up on an unprobed profile: %v %v", follow, err)
	}
	closed := new(pb.CloseSessionResponse)
	call("close_session", map[string]any{"session_id": child.Session.SessionId}, closed)
	if !slices.Equal(closed.ClosingSessionIds, []string{child.Session.SessionId}) || nextCmd().GetStopSession().GetSessionId() != child.Session.SessionId {
		t.Fatal(closed)
	}
	wait, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "wait", Arguments: map[string]any{"session_ids": []string{id, id}, "wait_s": 2}})
	if err != nil || wait.IsError || strings.Count(wait.Content[0].(*mcp.TextContent).Text, id) != 1 || !strings.Contains(wait.Content[0].(*mcp.TextContent).Text, "stopped") {
		t.Fatalf("operator wait for nested session: %v %v", wait, err)
	}
	call("list_sessions", map[string]any{"include_ended": false}, list)
	if len(list.Sessions) != 1 || list.Sessions[0].SessionId != sid {
		t.Fatal("ended child leaked into live list", list)
	}
	call("list_sessions", map[string]any{"include_ended": true, "ended_limit": 0}, list)
	if len(list.Sessions) != 1 {
		t.Fatal("ignored zero ended limit", list)
	}
	call("list_sessions", map[string]any{"include_ended": true, "ended_limit": 1}, list)
	if len(list.Sessions) != 2 {
		t.Fatal("missing ended child", list)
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
	worker, nextCmd := mcpWorker(t, ts)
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

func TestWaitPinsTurnAcrossResync(t *testing.T) {
	ctx := t.Context()
	ts, _ := newHTTPHub(t, []string{"me"}, func(context.Context, string) (string, error) { return "me", nil })
	worker, next := mcpWorker(t, ts)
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
		if _, err := a.delegate(ctx, delegateInput{SessionID: id, Prompt: "second"}); err != nil || next().GetSendInput().GetText() != "second" {
			t.Fatal("second submit", err)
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
