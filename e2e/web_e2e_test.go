package e2e

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	rpc "github.com/NielsdaWheelz/skid2/gen/skid/v1/skidv1connect"
	"github.com/NielsdaWheelz/skid2/internal/driver"
	"github.com/NielsdaWheelz/skid2/internal/hub"
	"github.com/NielsdaWheelz/skid2/internal/server"
	"github.com/NielsdaWheelz/skid2/internal/store"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

type dropListener struct {
	net.Listener
	mu      sync.Mutex
	paused  bool
	clients []net.Conn
}

func (d *dropListener) Accept() (net.Conn, error) {
	for {
		c, err := d.Listener.Accept()
		if err != nil {
			return nil, err
		}
		d.mu.Lock()
		if !d.paused {
			d.clients = append(d.clients, c)
			d.mu.Unlock()
			return c, nil
		}
		d.mu.Unlock()
		_ = c.Close()
	}
}
func (d *dropListener) pause(paused bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.paused = paused
	for _, c := range d.clients {
		_ = c.Close()
	}
	d.clients = nil
}

func webTLS(t *testing.T, dir string) string {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	check(t, err)
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "skid test root"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), BasicConstraintsValid: true, IsCA: true, KeyUsage: x509.KeyUsageCertSign}
	root, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	check(t, err)
	path := filepath.Join(dir, "root.der")
	check(t, os.WriteFile(path, root, 0600))
	for _, args := range [][]string{{"-N", "--empty-password"}, {"-A", "-n", "skid", "-t", "C,,", "-i", path}} {
		check(t, exec.Command("certutil", append(args, "-d", "sql:"+dir)...).Run())
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	check(t, err)
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), DNSNames: []string{"localhost"}, BasicConstraintsValid: true, NotBefore: ca.NotBefore, NotAfter: ca.NotAfter, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	cert, err := x509.CreateCertificate(rand.Reader, leaf, ca, &key.PublicKey, caKey)
	check(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	check(t, err)
	path = filepath.Join(dir, "web.pem")
	check(t, os.WriteFile(path, append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})...), 0600))
	return path
}

func TestLiveWebE2E(t *testing.T) {
	replayEnv(t)
	dir := tempDir(t)
	cert := webTLS(t, dir)
	cfg := server.Config{TLSDomain: "localhost", TLSCertPath: cert, AllowedLogins: []string{"me"}, TailscaleSocket: filepath.Join(dir, "tailscaled.sock")}
	who, err := net.Listen("unix", cfg.TailscaleSocket)
	check(t, err)
	var deny atomic.Bool
	local := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if deny.Load() || r.URL.Path != "/localapi/v0/whois" {
			http.NotFound(w, r)
			return
		}
		// Sanitized local tailscaled 1.106.4 WhoIsResponse, as in TestWebBoundary.
		_, _ = io.WriteString(w, `{"Node":{"ID":1,"Name":"peer.example.ts.net.","User":2,"Addresses":["100.64.0.1/32"]},"UserProfile":{"ID":2,"LoginName":"me","DisplayName":"Test User","ProfilePicURL":""},"CapMap":{}}`)
	})}
	go func() { _ = local.Serve(who) }()
	t.Cleanup(func() { check(t, local.Close()) })
	db, err := store.Open(filepath.Join(dir, "hub.sqlite"))
	check(t, err)
	t.Cleanup(func() { check(t, db.Close()) })
	h := hub.New(db)
	sock := filepath.Join(dir, "hub.sock")
	addr := "127.0.0.1:0"
	var listener *dropListener
	var shutdown func()
	start := func() {
		if shutdown != nil {
			shutdown()
		}
		tcp, err := net.Listen("tcp", addr)
		check(t, err)
		addr = tcp.Addr().String()
		unix, err := net.Listen("unix", sock)
		check(t, err)
		listener = &dropListener{Listener: tcp}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func(d *dropListener) { done <- server.Serve(ctx, h, cfg, nil, d, unix) }(listener)
		shutdown = func() {
			listener.pause(true)
			cancel()
			if err := <-done; err != context.Canceled {
				t.Error(err)
			}
		}
	}
	start()
	t.Cleanup(func() { shutdown() })
	var stopped atomic.Int32
	raw := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			_, _ = io.WriteString(w, "<!doctype html><title>stream faults</title>")
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/connect+json")
		if !strings.HasPrefix(r.URL.Path, "/stall/") {
			end := []byte{2, 0, 0, 0, 2, '{', '}'}
			if strings.HasPrefix(r.URL.Path, "/trailing/") {
				end = append(end, 0)
			}
			_, _ = w.Write(end)
		}
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		stopped.Add(1)
	}))
	pair, err := tls.LoadX509KeyPair(cert, cert)
	check(t, err)
	raw.TLS = &tls.Config{Certificates: []tls.Certificate{pair}}
	raw.StartTLS()
	t.Cleanup(raw.Close)
	repo := gitRepo(t)
	git(t, repo, "branch", "-m", "topic-<script>")
	check(t, os.WriteFile(filepath.Join(repo, "file"), []byte("modified\n<img src=x onerror=window.pwn=3>\n"), 0600))
	check(t, os.WriteFile(filepath.Join(repo, "path-<img onerror=window.pwn=4>"), nil, 0600))
	claude := profile(t, "claude", "fault_swift", "resume", "fault_wake", "fault_idle")
	codex := profile(t, "codex", "fault_swift", "fault_initial_turn")
	var hold, held atomic.Bool
	upstream := server.UnixTransport(sock)
	t.Cleanup(upstream.CloseIdleConnections)
	proxy := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: "unix"})
	proxy.Transport = upstream
	s := frontStack(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hold.Load() && r.URL.Path == rpc.WorkerServiceReportProcedure {
			b, err := io.ReadAll(r.Body)
			q := new(pb.ReportRequest)
			if err != nil || proto.Unmarshal(b, q) != nil {
				t.Error("bad report")
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(b))
			if q.Events[0].GetInputRefused() != nil || q.Events[0].GetNativeIdBound() != nil {
				held.Store(true)
				for hold.Load() && t.Context().Err() == nil {
					time.Sleep(time.Millisecond)
				}
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	// Commands run on the test goroutine so setup failures retain their original diagnostics.
	type command struct {
		op     string
		data   []byte
		result chan any
	}
	commands := make(chan command)
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		c := command{r.URL.Path, data, make(chan any, 1)}
		select {
		case commands <- c:
		case <-t.Context().Done():
			return
		}
		select {
		case x := <-c.result:
			_ = json.NewEncoder(w).Encode(x)
		case <-t.Context().Done():
		}
	}))
	t.Cleanup(control.Close)
	args, err := json.Marshal(object{"hub": "https://" + strings.Replace(addr, "127.0.0.1", "localhost", 1), "raw": strings.Replace(raw.URL, "127.0.0.1", "localhost", 1), "control": control.URL, "repo": repo, "claude": claude.Home, "codex": codex.Home})
	check(t, err)
	prefs := `user_pref("network.dns.disableIPv6", true);
user_pref("network.proxy.type", 1);
user_pref("network.proxy.http", "127.0.0.1");
user_pref("network.proxy.http_port", 1);
user_pref("network.proxy.ssl", "127.0.0.1");
user_pref("network.proxy.ssl_port", 1);
user_pref("network.proxy.no_proxies_on", "localhost, 127.0.0.1");
user_pref("dom.events.testing.asyncClipboard", true);
user_pref("dom.w3c_touch_events.enabled", 1);
user_pref("ui.primaryPointerCapabilities", 1);`
	check(t, os.WriteFile(filepath.Join(dir, "user.js"), []byte(prefs), 0600))
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Second)
	defer cancel()
	ff := exec.CommandContext(ctx, "firefox", "--headless", "--no-remote", "--profile", dir, "--remote-debugging-port", "0")
	stderr, err := ff.StderrPipe()
	check(t, err)
	check(t, ff.Start())
	t.Cleanup(func() { _ = ff.Process.Kill(); _ = ff.Wait() })
	lines := scanner(stderr)
	var ws string
	for lines.Scan() {
		if _, x, ok := strings.Cut(lines.Text(), "WebDriver BiDi listening on "); ok {
			ws = x + "/session"
			break
		}
	}
	if ws == "" {
		t.Fatal("Firefox BiDi did not start")
	}
	go func() { _, _ = io.Copy(io.Discard, stderr) }()
	cmd := exec.CommandContext(ctx, "bun", "../web/test/bidi_e2e.ts", string(args), ws)
	var log bytes.Buffer
	cmd.Stdout, cmd.Stderr = &log, &log
	check(t, cmd.Start())
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	for {
		select {
		case err := <-done:
			text := log.String()
			t.Log(text)
			check(t, err)
			for _, name := range strings.Fields("buildReloadHaltAndVolatileGuard transcriptPagingReconnectAndWireSoak interactionDepthMountGuardAndFocus draftCustodySessionStorageCrashAndWake xssInertnessRaggedTableBudgetAndCopy scrollTouchFreezeJumpPillAndLayouts themeWorkAndMarkdown filePasteAndDrop renameBreadcrumbsAndArmedClose") {
				if !strings.Contains(text, "PASS "+name+"\n") {
					t.Error("missing pass", name)
				}
			}
			if strings.Contains(text, "skipped") || strings.Contains(text, "console.error") || strings.Contains(text, "pageerror") {
				t.Error("unclean browser run")
			}
			return
		case c := <-commands:
			var result any
			switch c.op {
			case "/restart":
				start()
			case "/drop", "/resume":
				listener.pause(c.op == "/drop")
			case "/deny", "/allow":
				deny.Store(c.op == "/deny")
			case "/stopped":
				result = stopped.Load()
			case "/hold", "/release":
				held.Store(false)
				hold.Store(c.op == "/hold")
			case "/held":
				result = held.Load()
			case "/start":
				s.addWorker(t, "host", []driver.Profile{claude, codex})
				s.waitProfiles(t, "host", 2)
			case "/claude", "/codex":
				id := submit(t, s, birth(c.op[1:], repo, "run echo hello and reply ok", "", ""))
				eventually(t, func() bool { return session(t, s, id).FirstPendingSeq > 0 })
				check(t, db.WriteTx(ctx, func(tx *store.Tx) error {
					limit := tx.LatestSeq() + 510
					if c.op == "/claude" {
						limit = 550
					}
					for n := tx.LatestSeq() + 1; n <= limit; n++ {
						m := &pb.MessageEvent{Role: pb.MessageRole_MESSAGE_ROLE_ASSISTANT, Text: fmt.Sprintf("event-%d", n)}
						e := &pb.SessionEvent{SessionId: id, TurnId: fmt.Sprint(n), Payload: &pb.SessionEvent_Message{Message: m}}
						switch {
						case n == 9 || n == 10:
							m.Role = pb.MessageRole(n - 5)
						case n == 11:
							e.Payload = &pb.SessionEvent_ToolCall{ToolCall: &pb.ToolCallEvent{ToolName: "legacy", Status: 1}}
						case n >= 12 && n <= 14:
							e.TurnId = "same:id"
							if n == 13 {
								e.Payload = &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{}}
							}
							if n == 14 {
								m.Role = pb.MessageRole_MESSAGE_ROLE_USER
							}
						case n%10 == 1:
							m.Role = pb.MessageRole_MESSAGE_ROLE_USER
						case n%10 == 2:
							m.Role = pb.MessageRole_MESSAGE_ROLE_THOUGHT
						case n%10 == 3:
							m.Text = "```go\nprintln(\"" + m.Text + "\")\n```"
						case n%10 == 4:
							m.Text = "name|value\n---|---\nrow|" + m.Text
						case n > 14 && (n%10 == 6 || n%10 == 7):
							e.TurnId = fmt.Sprintf("read-%d", n/10)
							e.ItemId = e.TurnId
							status := pb.ToolCallStatus_TOOL_CALL_STATUS_IN_PROGRESS
							if n%10 == 7 {
								status = pb.ToolCallStatus_TOOL_CALL_STATUS_COMPLETED
							}
							e.Payload = &pb.SessionEvent_ToolCall{ToolCall: &pb.ToolCallEvent{ToolName: "read", Summary: m.Text, Status: status}}
						}
						tx.Local(e)
					}
					return nil
				}))
				result = id
			case "/emit":
				q := new(pb.ReportRequest)
				check(t, protojson.Unmarshal(c.data, q))
				q.HostId, q.BootGen = "host", 1
				res, err := h.Report(ctx, connect.NewRequest(q))
				check(t, err)
				if res.Msg.Fenced {
					t.Fatal("seed fenced")
				}
			default:
				t.Fatal(c.op)
			}
			c.result <- result
		}
	}
}
