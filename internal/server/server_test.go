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
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	rpc "github.com/NielsdaWheelz/skid2/gen/skid/v1/skidv1connect"
	"github.com/NielsdaWheelz/skid2/internal/hub"
	"github.com/NielsdaWheelz/skid2/internal/store"
	"github.com/google/uuid"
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
		res, err := client.Post("https://"+addr+rpc.SkidServiceWaitProcedure, "application/json", strings.NewReader("{}"))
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
	if _, err := rpc.NewSkidServiceClient(local, "http://unix").Wait(t.Context(), connect.NewRequest(&pb.WaitRequest{})); err != nil {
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
			_, err := client.Wait(t.Context(), connect.NewRequest(&pb.WaitRequest{}))
			if (tc.want == 0 && err != nil) || (tc.want != 0 && connect.CodeOf(err) != tc.want) {
				t.Fatalf("snapshot: %v", err)
			}

			worker := rpc.NewWorkerServiceClient(srv.Client(), srv.URL)
			q := connect.NewRequest(&pb.OpenRequest{HostId: "laptop", BootGen: 1, Profiles: []*pb.ProfileInfo{{Key: "p", Provider: pb.Provider_PROVIDER_CODEX}}})
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			stream, err := worker.Open(ctx, q)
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
		{rpc.WorkerServiceReportProcedure, http.Header{"Origin": {"", srv.URL}}},
		{"/unknown", http.Header{"Sec-Fetch-Site": {"none"}}},
		{"/mcp", http.Header{"Origin": {"http://rebind.evil"}}},
		{"/mcp", http.Header{"Sec-Fetch-Site": {"same-origin"}}},
		{rpc.SkidServiceWaitProcedure, http.Header{"Origin": {"http://rebind.evil"}}},
		{rpc.SkidServiceWaitProcedure, http.Header{"Sec-Fetch-Site": {"cross-site"}}},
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

func TestListenerIsolation(t *testing.T) {
	t.Chdir(t.TempDir())
	serveUnixAndTCP(t, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	local := &http.Client{Transport: UnixTransport("hub.sock")}
	bot := &http.Client{Transport: UnixTransport("jarvis.sock")}
	defer local.CloseIdleConnections()
	defer bot.CloseIdleConnections()
	human := rpc.NewSkidServiceClient(local, "http://unix")
	jarvis := rpc.NewSkidServiceClient(bot, "http://unix")
	worker := rpc.NewWorkerServiceClient(local, "http://unix")
	stream, err := worker.Open(ctx, connect.NewRequest(&pb.OpenRequest{HostId: "h", BootGen: 1, Profiles: []*pb.ProfileInfo{{Key: "p", Provider: pb.Provider_PROVIDER_CODEX}}}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	command := func() *pb.WorkerCommand {
		t.Helper()
		if !stream.Receive() {
			t.Fatal("no command", stream.Err())
		}
		return stream.Msg().Command
	}
	probe := command()
	if probe.GetProbeProfile() != "p" {
		t.Fatal(probe)
	}
	_, err = worker.Reply(ctx, connect.NewRequest(&pb.ReplyRequest{HostId: "h", BootGen: 1, CommandId: probe.CommandId, Result: &pb.ReplyRequest_Probe{Probe: &pb.ProbeResult{Models: []*pb.ModelInfo{{Id: "model"}}}}}))
	if err != nil {
		t.Fatal(err)
	}
	launch := func(client rpc.SkidServiceClient, key string) *pb.Session {
		t.Helper()
		q := &pb.SubmitRequest{SubmissionId: uuid.NewString(), Prompt: "hello", Target: &pb.SubmitRequest_New{New: &pb.NewSession{LaunchKey: key, Cwd: "/tmp", ProfileKey: "p", HostId: "h"}}}
		res, err := client.Submit(ctx, connect.NewRequest(q))
		if err != nil {
			t.Fatal(err)
		}
		c := command().GetStartRun()
		if c.DisableControl != (key != "") || c.SessionId != res.Msg.Session.SessionId || c.Initial.SubmissionId != q.SubmissionId {
			t.Fatal(c)
		}
		return res.Msg.Session
	}
	a, b := launch(human, ""), launch(jarvis, "jarvis:1")
	denied := func(err error) {
		t.Helper()
		ce, ok := errors.AsType[*connect.Error](err)
		if !ok || ce.Code() != connect.CodePermissionDenied || len(ce.Details()) != 1 {
			t.Fatalf("expected typed denial, got %v", err)
		}
		v, err := ce.Details()[0].Value()
		if err != nil || v.(*pb.RefusalDetail).Code != pb.RefusalCode_REFUSAL_CODE_PERMISSION_DENIED {
			t.Fatal(v, err)
		}
	}
	for client, other := range map[rpc.SkidServiceClient]*pb.Session{human: b, jarvis: a} {
		id := other.SessionId
		_, err := client.Lookup(ctx, connect.NewRequest(&pb.LookupRequest{Key: &pb.LookupRequest_SessionId{SessionId: id}}))
		denied(err)
		_, err = client.History(ctx, connect.NewRequest(&pb.HistoryRequest{SessionId: id}))
		denied(err)
		_, err = client.Wait(ctx, connect.NewRequest(&pb.WaitRequest{SubmissionIds: []string{other.UnconfirmedSubmissionId}}))
		denied(err)
		_, err = client.Submit(ctx, connect.NewRequest(&pb.SubmitRequest{SubmissionId: uuid.NewString(), Prompt: "next", Target: &pb.SubmitRequest_Session{Session: id}}))
		denied(err)
		_, err = client.Close(ctx, connect.NewRequest(&pb.CloseRequest{SessionId: id}))
		denied(err)
		_, err = client.Cancel(ctx, connect.NewRequest(&pb.CancelRequest{SessionId: id}))
		denied(err)
		_, err = client.Answer(ctx, connect.NewRequest(&pb.AnswerRequest{SessionId: id, Answer: &pb.InteractionAnswer{Kind: &pb.InteractionAnswer_Cancel{Cancel: true}}}))
		denied(err)
		_, err = client.Rename(ctx, connect.NewRequest(&pb.RenameRequest{SessionId: id}))
		denied(err)
		_, err = client.Diff(ctx, connect.NewRequest(&pb.DiffRequest{SessionId: id}))
		denied(err)
	}
	_, err = jarvis.Answer(ctx, connect.NewRequest(&pb.AnswerRequest{SessionId: b.SessionId}))
	denied(err)
	_, err = jarvis.Diff(ctx, connect.NewRequest(&pb.DiffRequest{SessionId: b.SessionId}))
	denied(err)
	_, err = jarvis.Rename(ctx, connect.NewRequest(&pb.RenameRequest{SessionId: b.SessionId}))
	denied(err)
	_, err = human.Lookup(ctx, connect.NewRequest(&pb.LookupRequest{Key: &pb.LookupRequest_LaunchKey{LaunchKey: b.LaunchKey}}))
	denied(err)
	lookup, err := jarvis.Lookup(ctx, connect.NewRequest(&pb.LookupRequest{Key: &pb.LookupRequest_LaunchKey{LaunchKey: b.LaunchKey}}))
	if err != nil || lookup.Msg.Session.SessionId != b.SessionId {
		t.Fatal(lookup, err)
	}
	for i, listener := range []struct {
		client       rpc.SkidServiceClient
		own, foreign *pb.Session
	}{{human, a, b}, {jarvis, b, a}} {
		client, own := listener.client, listener.own
		w, err := client.Watch(ctx, connect.NewRequest(&pb.WatchRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for w.Receive() {
			u := w.Msg()
			if u.GetSnapshotReady() != nil {
				break
			}
			if s := u.GetSessionUpsert(); s != nil {
				ids = append(ids, s.SessionId)
			}
		}
		if len(ids) != 1 || ids[0] != own.SessionId {
			t.Fatal(ids, w.Err())
		}
		for _, s := range []*pb.Session{listener.foreign, own} {
			_, err = worker.Report(ctx, connect.NewRequest(&pb.ReportRequest{HostId: "h", BootGen: 1, Events: []*pb.SessionEvent{{SessionId: s.SessionId, WorkerSeq: int64(i + 1), Payload: &pb.SessionEvent_TitleUpdated{TitleUpdated: &pb.TitleUpdatedEvent{Title: "updated"}}}}}))
			if err != nil {
				t.Fatal(err)
			}
		}
		if !w.Receive() {
			t.Fatal(w.Err())
		}
		if e := w.Msg().GetEvent(); e.GetSessionId() != own.SessionId || e.WorkerSeq != int64(i+1) {
			t.Fatal("unexpected event", w.Msg())
		}
		if !w.Receive() {
			t.Fatal(w.Err())
		}
		if w.Msg().GetSessionUpsert().GetSessionId() != own.SessionId {
			t.Fatal("unexpected session update", w.Msg())
		}
		_ = w.Close()
	}
	_, err = rpc.NewWorkerServiceClient(bot, "http://unix").Report(ctx, connect.NewRequest(&pb.ReportRequest{}))
	if connect.CodeOf(err) != connect.CodeUnimplemented {
		t.Fatal("jarvis worker endpoint", err)
	}
	for _, h := range []string{"Origin", "Sec-Fetch-Site"} {
		req, err := http.NewRequestWithContext(ctx, "POST", "http://unix"+rpc.SkidServiceWaitProcedure, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(h, "")
		res, err := bot.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != 403 {
			t.Fatal(res.StatusCode)
		}
	}
}

func TestReadLimits(t *testing.T) {
	srv, _ := newHTTPHub(t, []string{"me"}, func(context.Context, string) (string, error) { return "me", nil })
	client := rpc.NewSkidServiceClient(srv.Client(), srv.URL)
	worker := rpc.NewWorkerServiceClient(srv.Client(), srv.URL)
	_, err := client.Submit(t.Context(), connect.NewRequest(&pb.SubmitRequest{Prompt: strings.Repeat("x", 16<<20)}))
	if connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatal(err)
	}
	for n, want := range map[int]connect.Code{32: connect.CodeUnavailable, 36: connect.CodeResourceExhausted} {
		_, err = worker.Report(t.Context(), connect.NewRequest(&pb.ReportRequest{Events: []*pb.SessionEvent{{Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Text: strings.Repeat("x", n<<20)}}}}}))
		if connect.CodeOf(err) != want {
			t.Fatalf("%d MiB got %v", n, err)
		}
	}
}
