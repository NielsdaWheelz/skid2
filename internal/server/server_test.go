package server

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	rpc "github.com/NielsdaWheelz/skid2/gen/skid/v1/skidv1connect"
	"github.com/NielsdaWheelz/skid2/internal/hub"
	"github.com/NielsdaWheelz/skid2/internal/store"
	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type testHub struct {
	addr        string
	hub         *hub.Hub
	whoIsCalls  atomic.Int32
	whoIsStatus atomic.Int32
	login       atomic.Value
}

func serveUnixAndTCP(t *testing.T, tlsConfig *tls.Config, cfg Config, db string) *testHub {
	t.Helper()
	s := new(testHub)
	s.whoIsStatus.Store(http.StatusOK)
	s.login.Store("me")
	mux := http.NewServeMux()
	mux.HandleFunc("GET /localapi/v0/whois", func(w http.ResponseWriter, r *http.Request) {
		s.whoIsCalls.Add(1)
		if _, _, err := net.SplitHostPort(r.URL.Query().Get("addr")); err != nil {
			t.Errorf("missing peer address: %v", err)
		}
		if status := int(s.whoIsStatus.Load()); status != http.StatusOK {
			http.Error(w, http.StatusText(status), status)
			return
		}
		// sanitized subset of local tailscaled 1.106.4 GET /localapi/v0/whois (apitype.WhoIsResponse).
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"Node":{"ID":1,"Name":"peer.example.ts.net.","User":2,"Addresses":["100.64.0.1/32"]},
			"UserProfile":{"ID":2,"LoginName":%q,"DisplayName":"Test User","ProfilePicURL":""},"CapMap":{}}`, s.login.Load())
	})
	socket, err := net.Listen("unix", "tailscaled.sock")
	check(t, err)
	daemon := &http.Server{Handler: mux}
	go func() { _ = daemon.Serve(socket) }()
	t.Cleanup(func() { _ = daemon.Close() })
	cfg.TailscaleSocket = "tailscaled.sock"
	jarvis, err := net.Listen("unix", "jarvis.sock")
	check(t, err)
	t.Cleanup(func() { _ = jarvis.Close() })
	unix, err := net.Listen("unix", "hub.sock")
	check(t, err)
	t.Cleanup(func() { _ = unix.Close() })
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	check(t, err)
	t.Cleanup(func() { _ = tcp.Close() })
	st, err := store.Open(db)
	check(t, err)
	t.Cleanup(func() { _ = st.Close() })
	s.addr, s.hub = tcp.Addr().String(), hub.New(st)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	if tlsConfig != nil {
		tcp = tls.NewListener(tcp, tlsConfig)
	}
	go func() { done <- Serve(ctx, s.hub, cfg, jarvis, unix, tcp) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	})
	return s
}

func testCertPair(t *testing.T, names ...string) ([]byte, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	check(t, err)
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: names, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(7 * 24 * time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	check(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	check(t, err)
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
		check(t, os.WriteFile("new.pem", pair, 0600))
		check(t, os.Rename("new.pem", "hub.pem"))
	}
	publish(pair)
	check(t, reload())
	s := serveUnixAndTCP(t, tlsConfig, Config{AllowedLogins: []string{"me"}}, ":memory:")
	addr := s.addr
	snapshot := func(roots *x509.CertPool) {
		t.Helper()
		client := &http.Client{Transport: &http.Transport{
			ForceAttemptHTTP2: true, TLSClientConfig: &tls.Config{ServerName: domain, RootCAs: roots},
		}}
		res, err := client.Post("https://"+addr+rpc.SkidServiceWaitProcedure, "application/json", strings.NewReader("{}"))
		check(t, err)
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
	check(t, reload())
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
	s.whoIsStatus.Store(http.StatusNotFound)
	if login, err := DefaultWhoIs("tailscaled.sock")(t.Context(), addr); err != nil || login != "" {
		t.Fatalf("404 whois: login=%q err=%v", login, err)
	}
}

func TestTailnetAuth(t *testing.T) {
	for _, tc := range []struct {
		name    string
		login   string
		status  int32
		allowed []string
		want    connect.Code
	}{
		{"allowed", "me", 200, []string{"me"}, 0},
		{"other", "stranger", 200, []string{"me"}, connect.CodeUnauthenticated},
		{"unconfigured", "me", 200, nil, connect.CodeUnauthenticated},
		{"missing identity", "", 404, []string{""}, connect.CodeUnauthenticated},
		{"whois failure", "", 500, []string{"me"}, connect.CodeInternal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			s := serveUnixAndTCP(t, nil, Config{AllowedLogins: tc.allowed}, ":memory:")
			s.login.Store(tc.login)
			s.whoIsStatus.Store(tc.status)
			httpClient := &http.Client{}
			t.Cleanup(httpClient.CloseIdleConnections)
			client := rpc.NewSkidServiceClient(httpClient, "http://"+s.addr)
			_, err := client.Wait(t.Context(), connect.NewRequest(&pb.WaitRequest{}))
			if (tc.want == 0 && err != nil) || (tc.want != 0 && connect.CodeOf(err) != tc.want) {
				t.Fatalf("snapshot: %v", err)
			}

			worker := rpc.NewWorkerServiceClient(httpClient, "http://"+s.addr)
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
			if n := s.whoIsCalls.Load(); n != 2 {
				t.Fatalf("want a lookup per rpc, got %d", n)
			}
		})
	}
}

func TestBrowserHeadersRejectedEverywhere(t *testing.T) {
	t.Chdir(t.TempDir())
	s := serveUnixAndTCP(t, nil, Config{AllowedLogins: []string{"me"}}, ":memory:")
	base := "http://" + s.addr
	client := &http.Client{Timeout: 5 * time.Second}
	t.Cleanup(client.CloseIdleConnections)
	s.request(t, client, "GET", base+"/", s.addr, nil, 403)
	for _, tc := range []struct {
		path string
		hdr  http.Header
	}{
		{rpc.WorkerServiceReportProcedure, http.Header{"Origin": {"", base}}},
		{"/unknown", http.Header{"Sec-Fetch-Site": {"none"}}},
		{"/mcp", http.Header{"Origin": {"http://rebind.evil"}}},
		{"/mcp", http.Header{"Sec-Fetch-Site": {"same-origin"}}},
		{rpc.SkidServiceWaitProcedure, http.Header{"Origin": {"http://rebind.evil"}}},
		{rpc.SkidServiceWaitProcedure, http.Header{"Sec-Fetch-Site": {"cross-site"}}},
		{rpc.SkidServiceWaitProcedure, http.Header{"Origin": {base}, "Sec-Fetch-Site": {"same-origin"}, "Content-Type": {"application/json"}, "Connect-Protocol-Version": {"1"}}},
	} {
		s.request(t, client, "POST", base+tc.path, s.addr, tc.hdr, 403)
	}
}

func TestListenerIsolation(t *testing.T) {
	t.Chdir(t.TempDir())
	s := serveUnixAndTCP(t, nil, Config{AllowedLogins: []string{"me"}}, ":memory:")
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	local := &http.Client{Transport: UnixTransport("hub.sock")}
	bot := &http.Client{Transport: UnixTransport("jarvis.sock")}
	defer local.CloseIdleConnections()
	defer bot.CloseIdleConnections()
	human := rpc.NewSkidServiceClient(local, "http://unix")
	jarvis := rpc.NewSkidServiceClient(bot, "http://unix")
	if _, err := jarvis.Submit(ctx, connect.NewRequest(&pb.SubmitRequest{Prompt: strings.Repeat("x", 16<<20)})); connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatal("jarvis read limit", err)
	}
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
		if res.StatusCode != 403 || s.whoIsCalls.Load() != 0 {
			t.Fatal(res.StatusCode, s.whoIsCalls.Load())
		}
	}
}

func sizeMessage(t *testing.T, msg proto.Message, field *string, n int) {
	t.Helper()
	*field = strings.Repeat("x", n)
	overhead := proto.Size(msg) - n
	*field = (*field)[:n-overhead]
	if got := proto.Size(msg); got != n {
		t.Fatalf("%T encoded to %d bytes, want %d", msg, got, n)
	}
}

func TestReadLimits(t *testing.T) {
	t.Chdir(t.TempDir())
	s := serveUnixAndTCP(t, nil, Config{AllowedLogins: []string{"me"}}, ":memory:")
	httpClient := &http.Client{}
	t.Cleanup(httpClient.CloseIdleConnections)
	client := rpc.NewSkidServiceClient(httpClient, "http://"+s.addr)
	worker := rpc.NewWorkerServiceClient(httpClient, "http://"+s.addr)
	bot := &http.Client{Transport: UnixTransport("jarvis.sock")}
	t.Cleanup(bot.CloseIdleConnections)
	jarvis := rpc.NewSkidServiceClient(bot, "http://unix")
	for limit, endpoint := range map[int]rpc.SkidServiceClient{16 << 20: jarvis, 20 << 20: client} {
		for n, want := range map[int]connect.Code{limit: connect.CodeInvalidArgument, limit + 1: connect.CodeResourceExhausted} {
			q := new(pb.SubmitRequest)
			sizeMessage(t, q, &q.Prompt, n)
			if _, err := endpoint.Submit(t.Context(), connect.NewRequest(q)); connect.CodeOf(err) != want {
				t.Fatalf("submit %d bytes: got %v, want %v", n, err, want)
			}
		}
	}
	for n, want := range map[int]connect.Code{36 << 20: connect.CodeUnavailable, (36 << 20) + 1: connect.CodeResourceExhausted} {
		m := new(pb.MessageEvent)
		q := &pb.ReportRequest{Events: []*pb.SessionEvent{{Payload: &pb.SessionEvent_Message{Message: m}}}}
		sizeMessage(t, q, &m.Text, n)
		if _, err := worker.Report(t.Context(), connect.NewRequest(q)); connect.CodeOf(err) != want {
			t.Fatalf("report %d bytes: got %v, want %v", n, err, want)
		}
	}
	for n, want := range map[int]connect.Code{17: connect.CodeInvalidArgument, 20: connect.CodeResourceExhausted} {
		_, err := client.Submit(t.Context(), connect.NewRequest(&pb.SubmitRequest{Prompt: strings.Repeat("x", n<<20)}))
		if connect.CodeOf(err) != want {
			t.Fatalf("%d MiB got %v", n, err)
		}
	}
	for n, want := range map[int]connect.Code{32: connect.CodeUnavailable, 36: connect.CodeResourceExhausted} {
		_, err := worker.Report(t.Context(), connect.NewRequest(&pb.ReportRequest{Events: []*pb.SessionEvent{{Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Text: strings.Repeat("x", n<<20)}}}}}))
		if connect.CodeOf(err) != want {
			t.Fatalf("%d MiB got %v", n, err)
		}
	}
}

func (s *testHub) request(t *testing.T, client *http.Client, method, url, host string, headers http.Header, want int, payload ...[]byte) *http.Response {
	t.Helper()
	var body io.Reader
	if len(payload) > 0 {
		body = bytes.NewReader(payload[0])
	} else if method == "POST" {
		body = strings.NewReader("{}")
		if strings.HasSuffix(url, rpc.SkidServiceWatchProcedure) {
			body = strings.NewReader("\x00\x00\x00\x00\x02{}")
		}
	}
	req, err := http.NewRequestWithContext(t.Context(), method, url, body)
	check(t, err)
	req.Header, req.Host = headers.Clone(), host
	s.whoIsCalls.Store(0)
	res, err := client.Do(req)
	check(t, err)
	t.Cleanup(func() { _ = res.Body.Close() })
	calls := int32(1)
	if want == 403 {
		calls = 0
	}
	if got := s.whoIsCalls.Load(); res.StatusCode != want || got != calls {
		t.Fatalf("%s %s host=%q %v: got %s, %d lookups, want %d, %d lookups", method, url, host, headers, res.Status, got, want, calls)
	}
	return res
}

func readFrame(t *testing.T, body io.Reader, flags byte) []byte {
	t.Helper()
	var prefix [5]byte
	_, err := io.ReadFull(body, prefix[:])
	check(t, err)
	if prefix[0] != flags {
		t.Fatalf("frame flags %#x, want %#x", prefix[0], flags)
	}
	data := make([]byte, binary.BigEndian.Uint32(prefix[1:]))
	_, err = io.ReadFull(body, data)
	check(t, err)
	return data
}

func TestWebBoundary(t *testing.T) {
	const domain = "hub.example.ts.net"
	const wait, watch = rpc.SkidServiceWaitProcedure, rpc.SkidServiceWatchProcedure
	dir := t.TempDir()
	t.Chdir(dir)
	path := filepath.Join(dir, "hub.sqlite")
	st, err := store.Open(path)
	check(t, err)
	var id string
	check(t, st.WriteTx(t.Context(), func(tx *store.Tx) error {
		q := &pb.SubmitRequest{SubmissionId: uuid.NewString(), Target: &pb.SubmitRequest_New{New: &pb.NewSession{HostId: "h", ProfileKey: "p", Cwd: "/"}}}
		id = tx.Admit(tx.Birth(q, pb.Provider_PROVIDER_CODEX), q, &pb.MessageEvent{Text: "hello"}).SessionId
		return nil
	}))
	check(t, st.Close())
	pair, roots := testCertPair(t, domain)
	check(t, os.WriteFile("hub.pem", pair, 0600))
	cfg := Config{AllowedLogins: []string{"me"}, TLSDomain: "HUB.Example.ts.net.", TLSCertPath: "hub.pem"}
	s := serveUnixAndTCP(t, nil, cfg, "file:"+path+"?mode=rw")
	client := &http.Client{
		Transport:     &http.Transport{ForceAttemptHTTP2: true, TLSClientConfig: &tls.Config{ServerName: domain, RootCAs: roots}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       10 * time.Second,
	}
	t.Cleanup(client.CloseIdleConnections)
	_, port, err := net.SplitHostPort(s.addr)
	check(t, err)
	host, base := net.JoinHostPort(domain, port), "https://"+s.addr
	origin := "https://" + host
	post := http.Header{"Origin": {origin}, "Sec-Fetch-Site": {"same-origin"}, "Content-Type": {"application/json"}, "Connect-Protocol-Version": {"1"}}
	stream := post.Clone()
	stream.Set("Content-Type", "application/connect+json")
	const csp = "default-src 'none'; script-src 'self'; style-src 'self'; font-src 'self'; img-src 'self'; connect-src 'self'; worker-src 'self'; manifest-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
	var build string
	admit := func(method, route string, headers http.Header, want int, payload ...[]byte) *http.Response {
		t.Helper()
		res := s.request(t, client, method, base+route, host, headers, want, payload...)
		if build == "" {
			build = res.Header.Get("X-Skid-Build")
			if !regexp.MustCompile("^[0-9a-f]{12}$").MatchString(build) {
				t.Fatal("bad build", build)
			}
		}
		for k, v := range map[string]string{"X-Skid-Build": build, "Cache-Control": "no-store", "Content-Security-Policy": csp, "X-Content-Type-Options": "nosniff"} {
			if len(res.Header.Values(k)) != 1 || res.Header.Get(k) != v {
				t.Fatalf("%s %s: %s = %q", method, route, k, res.Header.Values(k))
			}
		}
		return res
	}
	for route, media := range map[string]string{
		"/": "text/html; charset=utf-8", "/app.css": "text/css; charset=utf-8", "/app.js": "text/javascript; charset=utf-8",
		"/manifest.webmanifest": "application/manifest+json; charset=utf-8", "/icon.svg": "image/svg+xml",
		"/icon.png":    "image/png",
		"/figtree.ttf": "font/ttf", "/figtree-italic.ttf": "font/ttf",
	} {
		for _, method := range []string{"GET", "HEAD"} {
			res := admit(method, route, http.Header{"Sec-Fetch-Site": {"same-origin"}, "Origin": {origin}}, 200)
			body, err := io.ReadAll(res.Body)
			check(t, err)
			if res.Header.Get("Content-Type") != media || (len(body) == 0) != (method == "HEAD") {
				t.Fatal(method, route, res.Header, len(body))
			}
			if method == "GET" && route == "/" && !strings.Contains(string(body), `<html lang="en" data-build="`+build+`">`) {
				t.Fatalf("missing build %s in %s", build, body)
			}
		}
	}
	admit("GET", "/", nil, 200)
	admit("GET", "/", http.Header{"Sec-Fetch-Site": {"none"}}, 200)
	for _, site := range []string{"cross-site", "same-site"} {
		admit("GET", "/", http.Header{"Sec-Fetch-Site": {site}, "Sec-Fetch-Mode": {"navigate"}, "Sec-Fetch-Dest": {"document"}}, 200)
	}
	unary := admit("POST", wait, post, 200)
	body, err := io.ReadAll(unary.Body)
	check(t, err)
	check(t, protojson.Unmarshal(body, new(pb.WaitResponse)))
	binaryPost := post.Clone()
	binaryPost.Set("Content-Type", "application/proto")
	for _, tc := range []struct {
		n, status int
		code      connect.Code
	}{{20 << 20, 400, connect.CodeInvalidArgument}, {(20 << 20) + 1, 429, connect.CodeResourceExhausted}} {
		q := new(pb.SubmitRequest)
		sizeMessage(t, q, &q.Prompt, tc.n)
		data, err := proto.Marshal(q)
		check(t, err)
		res := admit("POST", rpc.SkidServiceSubmitProcedure, binaryPost, tc.status, data)
		var refusal struct{ Code connect.Code }
		check(t, json.NewDecoder(res.Body).Decode(&refusal))
		if refusal.Code != tc.code {
			t.Fatalf("browser submit %d bytes: %s %v", tc.n, res.Status, refusal.Code)
		}
	}
	res := admit("POST", watch, stream, 200)
	var update pb.WatchResponse
	check(t, protojson.Unmarshal(readFrame(t, res.Body, 0), &update))
	if update.GetSessionUpsert().GetSessionId() != id {
		t.Fatal("missing seeded session", &update)
	}
	check(t, protojson.Unmarshal(readFrame(t, res.Body, 0), &update))
	if update.GetSnapshotReady() == nil {
		t.Fatal("missing snapshot boundary", &update)
	}
	check(t, res.Body.Close())
	for _, protocol := range []connect.ClientOption{connect.WithGRPC(), connect.WithGRPCWeb()} {
		_, err := rpc.NewSkidServiceClient(client, base, protocol).Wait(t.Context(), connect.NewRequest(&pb.WaitRequest{}))
		check(t, err)
	}

	s.login.Store("stranger")
	for _, route := range []string{wait, "/"} {
		method, headers := "POST", post
		if route == "/" {
			method, headers = "GET", nil
		}
		res := admit(method, route, headers, 401)
		body, err := io.ReadAll(res.Body)
		check(t, err)
		var refusal struct{ Code string }
		check(t, json.Unmarshal(body, &refusal))
		if refusal.Code != "unauthenticated" || res.Header.Get("Content-Type") != "application/json" || strings.Contains(string(body), "<html") {
			t.Fatal(route, res.Header, string(body))
		}
	}
	res = admit("POST", watch, stream, 200)
	var end struct{ Error struct{ Code string } }
	check(t, json.Unmarshal(readFrame(t, res.Body, 2), &end))
	rest, err := io.ReadAll(res.Body)
	check(t, err)
	if end.Error.Code != "unauthenticated" || len(rest) != 0 {
		t.Fatal(end, string(rest))
	}
	s.login.Store("me")

	deny := func(method, route string, headers http.Header) {
		t.Helper()
		s.request(t, client, method, base+route, host, headers, 403)
	}
	for k, cases := range map[string][][]string{
		"Origin":                        {nil, {""}, {"null"}, {"https://evil.test"}, {origin, origin}},
		"Sec-Fetch-Site":                {nil, {""}, {"same-site"}, {"cross-site"}, {"same-origin", "same-origin"}},
		"Connect-Protocol-Version":      {nil, {"0"}, {"1", "1"}},
		"Content-Type":                  {nil, {"application/json", "application/json"}, {"application/grpc"}, {"text/plain"}, {"application/json; broken"}},
		"Access-Control-Request-Method": {{"POST"}},
		"Sec-Fetch-Mode":                {{"cors", "cors"}},
	} {
		for _, values := range cases {
			h := post.Clone()
			h[k] = values
			deny("POST", wait, h)
		}
	}
	for _, media := range []string{"text/plain", "application/x-www-form-urlencoded", "multipart/form-data; boundary=abc"} {
		deny("POST", wait, http.Header{"Content-Type": {media}})
	}
	for _, site := range []string{"", "cross-site", "same-site"} {
		deny("GET", "/app.js", http.Header{"Sec-Fetch-Site": {site}})
		for _, route := range []string{"/figtree.ttf", "/figtree-italic.ttf"} {
			deny("GET", route, http.Header{"Sec-Fetch-Site": {site}})
			deny("HEAD", route, http.Header{"Sec-Fetch-Site": {site}})
		}
		deny("GET", "/", http.Header{"Sec-Fetch-Site": {site}, "Sec-Fetch-Mode": {"navigate"}, "Sec-Fetch-Dest": {"iframe"}})
	}
	deny("GET", "/", http.Header{"Origin": {"https://evil.test"}})
	deny("GET", "/", http.Header{"Origin": {origin, origin}})
	deny("GET", "/", http.Header{"Sec-Fetch-Site": {"none", "none"}})
	deny("GET", "/index.html", nil)
	deny("GET", "/../app.css", nil)
	deny("OPTIONS", wait, http.Header{"Access-Control-Request-Method": {"POST"}})
	deny("POST", "/skid.v1.SkidService/../skid.v1.WorkerService/Report", post)
	deny("POST", rpc.WorkerServiceReportProcedure, post)
	deny("POST", "/", post)
	deny("POST", "/unknown", http.Header{"Content-Type": {"application/json"}})
	deny("POST", wait, http.Header{"Content-Type": {"application/json"}, "Sec-Fetch-Dest": {"empty"}})
	for _, badHost := range []string{"evil.test:" + port, domain, domain + ":443"} {
		s.request(t, client, "GET", base+"/", badHost, nil, 403)
		s.request(t, client, "POST", base+wait, badHost, post, 403)
	}
	for _, socket := range []string{"hub.sock", "jarvis.sock"} {
		local := &http.Client{Transport: UnixTransport(socket)}
		s.request(t, local, "GET", "http://unix/", host, nil, 403)
		s.request(t, local, "POST", "http://unix"+wait, host, post, 403)
		s.request(t, local, "POST", "http://unix"+wait, host, http.Header{"Sec-Fetch-Mode": {"cors"}}, 403)
		local.CloseIdleConnections()
	}

	handler, err := newHandler(s.hub, []string{"me"}, domain, DefaultWhoIs("tailscaled.sock"))
	check(t, err)
	for _, tc := range []struct {
		url    string
		local  bool
		status int
		calls  int32
	}{
		{"https://" + domain + "/", false, 403, 0}, {"https://" + domain + ":443/", true, 403, 0},
		{"https://" + domain + "/", true, 200, 1}, {"http://" + domain + "/", true, 403, 0},
	} {
		req := httptest.NewRequest("GET", tc.url, nil)
		if tc.local {
			req = req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey, &net.TCPAddr{Port: 443}))
		}
		s.whoIsCalls.Store(0)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != tc.status || s.whoIsCalls.Load() != tc.calls {
			t.Fatal(tc, w.Code, s.whoIsCalls.Load())
		}
		if tc.status == 200 && (w.Header().Get("X-Skid-Build") == build || w.Header().Get("X-Skid-Build") == "") {
			t.Fatal("expected a distinct build token on next boot")
		}
	}
}
