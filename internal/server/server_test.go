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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	rpc "github.com/NielsdaWheelz/skid2/gen/skid/v1/skidv1connect"
	"github.com/NielsdaWheelz/skid2/internal/hub"
	"github.com/NielsdaWheelz/skid2/internal/store"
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
			if tc.want == 0 {
				for _, values := range [][]string{{"caller"}, {"", "caller"}} {
					req := connect.NewRequest(&pb.ReportEventsRequest{HostId: "laptop", WorkerBootId: "boot"})
					req.Header()["X-Skid-Session-Id"] = values
					if _, err := worker.ReportEvents(ctx, req); connect.CodeOf(err) != connect.CodePermissionDenied {
						t.Fatalf("worker with session headers %q: %v", values, err)
					}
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
