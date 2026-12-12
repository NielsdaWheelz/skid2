package server

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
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
	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func newHTTPHub(t *testing.T, cfg Config) (*httptest.Server, *store.Store) {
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
	srv := httptest.NewUnstartedServer(NewHandler(h, cfg))
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetHTTP1(true)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	t.Cleanup(srv.Close)
	return srv, st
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
	if err != nil || who != (WhoIsResult{"nABC", "laptop.ts.net", "me"}) {
		t.Fatalf("whois returned %+v, %v", who, err)
	}
	who, err = lookup(t.Context(), "older-node")
	if err != nil || who.NodeID != "9007199254740993" {
		t.Fatalf("numeric id: %+v, %v", who, err)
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
			lookup := func(_ context.Context, remote string) (WhoIsResult, error) {
				if _, _, err := net.SplitHostPort(remote); err != nil {
					t.Errorf("missing peer address: %v", err)
				}
				return WhoIsResult{NodeID: "laptop", Login: tc.login}, nil
			}
			srv, _ := newHTTPHub(t, Config{AllowedLogins: tc.allowed, WhoIs: lookup})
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
				if stream.Receive() {
					t.Fatal("unregistered worker opened a command stream")
				}
				err = stream.Err()
			}
			if connect.CodeOf(err) != connect.CodePermissionDenied {
				t.Fatalf("worker binding: %v", err)
			}
		})
	}
}

func TestLocalSessionScope(t *testing.T) {
	srv, st := newHTTPHub(t, Config{LocalUnix: true})
	ctx := t.Context()
	err := st.WriteTx(ctx, func(tx *store.Tx) (func(), error) {
		for _, id := range []string{"caller", "stranger"} {
			hash := fmt.Sprintf("%x", sha256.Sum256([]byte(id+"-token")))
			_, _, err := tx.CreateSession(store.NewSession{
				StartSessionRequest: &pb.StartSessionRequest{IdempotencyKey: id, HostId: "laptop", ProfileKey: "profile", Cwd: "/tmp"},
				ID:                  id, OwnerActor: "human", TokenHash: hash, RequestSHA256: hash, WorkerBootID: "boot",
				Provider: pb.Provider_PROVIDER_CODEX, CanonicalHome: "/home",
			})
			if err != nil {
				return nil, err
			}
		}
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	client := rpc.NewSkidServiceClient(srv.Client(), srv.URL)
	snapshot := connect.NewRequest(&pb.GetSnapshotRequest{})
	snapshot.Header().Set("Authorization", "Bearer caller-token")
	if _, err := client.GetSnapshot(ctx, snapshot); err != nil {
		t.Fatal(err)
	}
	closeReq := connect.NewRequest(&pb.CloseSessionRequest{SessionId: "stranger"})
	closeReq.Header().Set("X-Skid-Session-Token", "caller-token")
	closeReq.Header().Set("X-Skid-Actor", "human")
	if _, err := client.CloseSession(ctx, closeReq); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("scoped close of unrelated session: %v", err)
	}
	shell := connect.NewRequest(&pb.CloseShellRequest{ShellId: "shell"})
	shell.Header().Set("Authorization", "Bearer caller-token")
	if _, err := client.CloseShell(ctx, shell); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("scoped shell close: %v", err)
	}
	if _, err := client.CloseSession(ctx, connect.NewRequest(&pb.CloseSessionRequest{SessionId: "caller"})); err != nil {
		t.Fatal(err)
	}
	if _, err := client.GetSnapshot(ctx, snapshot); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("closing session authenticated: %v", err)
	}
	for _, value := range []string{"Bogus", "Bearer bad-token", ""} {
		snapshot.Header().Set("Authorization", value)
		if _, err := client.GetSnapshot(ctx, snapshot); connect.CodeOf(err) != connect.CodeUnauthenticated {
			t.Fatalf("invalid local credentials accepted: %q %v", value, err)
		}
	}
}

func TestTCPTokenRequiresTailnetPeer(t *testing.T) {
	peer := atomic.Pointer[WhoIsResult]{}
	peer.Store(&WhoIsResult{NodeID: "stranger", Login: "stranger"})
	srv, st := newHTTPHub(t, Config{
		AllowedLogins: []string{"me"},
		WorkerNodes:   map[string]string{"tagged-node.": "worker1"},
		WhoIs:         func(context.Context, string) (WhoIsResult, error) { return *peer.Load(), nil },
	})
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte("sess-tok")))
	if err := st.WriteTx(t.Context(), func(tx *store.Tx) (func(), error) {
		_, _, err := tx.CreateSession(store.NewSession{
			StartSessionRequest: &pb.StartSessionRequest{IdempotencyKey: "s1", HostId: "worker1", ProfileKey: "p", Cwd: "/tmp"},
			ID:                  "s1", OwnerActor: "human", TokenHash: hash, RequestSHA256: hash, WorkerBootID: "boot",
			Provider: pb.Provider_PROVIDER_CODEX, CanonicalHome: "/home",
		})
		return nil, err
	}); err != nil {
		t.Fatal(err)
	}
	client := rpc.NewSkidServiceClient(srv.Client(), srv.URL)
	req := connect.NewRequest(&pb.GetSnapshotRequest{})
	req.Header().Set("X-Skid-Session-Token", "sess-tok")
	if _, err := client.GetSnapshot(t.Context(), req); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("stranger bypassed whois with session token: %v", err)
	}
	peer.Store(&WhoIsResult{NodeName: "tagged-node.", Login: "tagged-devices"})
	if _, err := client.GetSnapshot(t.Context(), connect.NewRequest(&pb.GetSnapshotRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("tagged worker impersonated human without token: %v", err)
	}
	if _, err := client.GetSnapshot(t.Context(), req); err != nil {
		t.Fatalf("tagged worker session token rejected: %v", err)
	}
}

func expectWSStatus(t *testing.T, ctx context.Context, url string, header http.Header, status int) {
	t.Helper()
	conn, resp, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: header})
	if conn != nil {
		_ = conn.CloseNow()
	}
	if err == nil || resp == nil || resp.StatusCode != status {
		t.Fatalf("dial %s: response %v, error %v, want HTTP %d", url, resp, err, status)
	}
}

func TestBrowserHeadersRejectedEverywhere(t *testing.T) {
	srv, _ := newHTTPHub(t, Config{WhoIs: func(context.Context, string) (WhoIsResult, error) {
		t.Error("browser header must be rejected before whois")
		return WhoIsResult{}, errors.New("unknown")
	}})
	for _, path := range []string{"/v1/shells/missing/ws", "/v1/worker/shells/missing/ws"} {
		expectWSStatus(t, t.Context(), srv.URL+path, http.Header{"Origin": {"", srv.URL}}, http.StatusForbidden)
	}
	for _, tc := range []struct {
		path string
		hdr  http.Header
	}{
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

func TestShellRelay(t *testing.T) {
	const host, boot = "laptop", "boot"
	srv, _ := newHTTPHub(t, Config{
		WhoIs: func(context.Context, string) (WhoIsResult, error) {
			return WhoIsResult{NodeName: "laptop.ts.net.", Login: "me"}, nil
		},
		AllowedLogins: []string{"me"}, WorkerNodes: map[string]string{"laptop.ts.net.": host},
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	tr := &http.Transport{Protocols: new(http.Protocols)}
	tr.Protocols.SetUnencryptedHTTP2(true)
	defer tr.CloseIdleConnections()
	worker := rpc.NewWorkerServiceClient(&http.Client{Transport: tr}, srv.URL)
	stream, err := worker.OpenCommandStream(ctx, connect.NewRequest(&pb.OpenCommandStreamRequest{
		HostId: host, WorkerBootId: boot, LiveShells: []*pb.Shell{{ShellId: "shell", HostId: host}},
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	if !stream.Receive() {
		t.Fatal(stream.Err())
	}
	for _, claim := range []struct{ host, boot string }{{"wrong", boot}, {host, "wrong"}} {
		q := &pb.ReportQuotaRequest{HostId: claim.host, WorkerBootId: claim.boot}
		if _, err := worker.ReportQuota(ctx, connect.NewRequest(q)); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("forged report accepted: %v", err)
		}
	}
	clientURL := srv.URL + "/v1/shells/shell/ws"
	expectWSStatus(t, ctx, srv.URL+"/v1/shells/missing/ws", nil, http.StatusNotFound)
	expectWSStatus(t, ctx, clientURL, http.Header{"X-Skid-Actor": {"jarvis"}}, http.StatusForbidden)
	expectWSStatus(t, ctx, clientURL, http.Header{"X-Skid-Actor": {"nexus"}}, http.StatusForbidden)
	expectWSStatus(t, ctx, srv.URL+"/v1/worker/shells/invalid/ws", http.Header{"Skid-Worker-Boot-Id": {boot}}, http.StatusForbidden)
	plainRes, err := srv.Client().Get(clientURL)
	if err != nil {
		t.Fatal(err)
	}
	_ = plainRes.Body.Close()
	if plainRes.StatusCode != http.StatusUpgradeRequired {
		t.Fatalf("plain GET to ws returned %d, want 426", plainRes.StatusCode)
	}
	viewer, _, err := websocket.Dial(ctx, clientURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = viewer.CloseNow() }()
	if !stream.Receive() {
		t.Fatal(stream.Err())
	}
	attach := stream.Msg().GetCommand().GetAttachShell()
	if attach.GetShellId() != "shell" || attach.GetAttachId() == "" {
		t.Fatalf("missing shell attachment: %v", attach)
	}
	workerURL := srv.URL + "/v1/worker/shells/" + attach.AttachId + "/ws"
	expectWSStatus(t, ctx, workerURL, http.Header{"Skid-Worker-Boot-Id": {"wrong"}}, http.StatusForbidden)
	header := http.Header{"Skid-Worker-Boot-Id": {boot}}
	peer, _, err := websocket.Dial(ctx, workerURL, &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = peer.CloseNow() }()
	expectWSStatus(t, ctx, workerURL, header, http.StatusForbidden)
	for _, direction := range []struct {
		from, to *websocket.Conn
		kind     websocket.MessageType
		data     string
	}{{viewer, peer, websocket.MessageText, "resize 80 24"}, {peer, viewer, websocket.MessageBinary, "\x00output\r\n"}} {
		if err := direction.from.Write(ctx, direction.kind, []byte(direction.data)); err != nil {
			t.Fatal(err)
		}
		kind, data, err := direction.to.Read(ctx)
		if err != nil || kind != direction.kind || string(data) != direction.data {
			t.Fatalf("relay: %v %q %v", kind, data, err)
		}
	}
}

type mcpTransport struct {
	http.RoundTripper
	token atomic.Pointer[string]
}

func (tr *mcpTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if token := tr.token.Load(); token != nil {
		req = req.Clone(req.Context())
		req.Header.Set("X-Skid-Session-Token", *token)
	}
	return tr.RoundTripper.RoundTrip(req)
}

func TestMCPTools(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ts, _ := newHTTPHub(t, Config{LocalUnix: true, LocalWorkerHostID: "laptop"})
	worker := rpc.NewWorkerServiceClient(ts.Client(), ts.URL)
	profile := &pb.ProfileInfo{Key: "p", Provider: pb.Provider_PROVIDER_CODEX, CanonicalHome: "/home"}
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
			receipt := &pb.ReportCommandResultRequest{HostId: "laptop", WorkerBootId: "boot", CommandId: cmd.CommandId, Dispatch: pb.DispatchState_DISPATCH_STATE_ACKED}
			switch {
			case cmd.GetStartRun() != nil:
				receipt.Result = &pb.ReportCommandResultRequest_RunStarted{RunStarted: &pb.LiveSessionWitness{SessionId: cmd.GetStartRun().SessionId, Pid: 10}}
			case cmd.GetSendInput() != nil:
				receipt.Result = &pb.ReportCommandResultRequest_TurnAccepted{TurnAccepted: &pb.TurnAccepted{TurnId: "turn"}}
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
	if sid == "" || spawn.GetSessionId() != sid || spawn.GetCallerToken() == "" {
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
	key, err := uuid.Parse(msg.GetMessageKey())
	if err != nil || key.Version() != 7 || msg.GetText() != "hello" || sent.TurnId != "turn" || len(msg.Attachments) != 1 || !slices.Equal(msg.Attachments[0].Data, []byte{0, 255}) {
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
	key, err = uuid.Parse(strings.TrimPrefix(ans.CommandId, "ans:"))
	if !ok || reject.ApprovePlan || err != nil || key.Version() != 7 {
		t.Fatal(ans)
	}
	call("cancel_turn", map[string]any{"session_id": sid, "turn_id": "turn"}, new(pb.CancelTurnResponse))
	if turn := nextCmd().GetCancelTurn().GetTurnId(); turn != "turn" {
		t.Fatal(turn)
	}

	// The same MCP client now acts as the session. It cannot close itself.
	tr.token.Store(&spawn.CallerToken)
	args := map[string]any{"session_id": sid}
	denied, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "close_session", Arguments: args})
	if err != nil || !denied.IsError || !strings.Contains(denied.Content[0].(*mcp.TextContent).Text, "permission_denied") {
		t.Fatalf("scoped close: %v, %v", denied, err)
	}
	tr.token.Store(nil)
	closed := new(pb.CloseSessionResponse)
	call("close_session", args, closed)
	if !slices.Equal(closed.ClosingSessionIds, []string{sid}) || nextCmd().GetStopSession().GetSessionId() != sid {
		t.Fatal(closed)
	}
}
