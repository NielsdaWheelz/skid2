package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect"
	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	rpc "github.com/NielsdaWheelz/skid2/gen/skid/v1/skidv1connect"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/encoding/protojson"
)

func TestMain(m *testing.M) {
	if os.Getenv("SKID_TEST_BINARY") == "1" {
		main()
		return
	}
	os.Exit(m.Run())
}

func TestHubURL(t *testing.T) {
	path, err := filepath.Abs("hub.sock")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range [][3]string{
		{"hub.sock", "https://other", "unix://" + path},
		{"", "unix://hub.sock", "unix://" + path},
		{"", "https://remote/", "https://remote"},
	} {
		if got, err := hubURL(tc[0], tc[1]); err != nil || got != tc[2] {
			t.Fatal(tc, got, err)
		}
	}
}

func TestReadRegularRejectsFIFO(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := readRegular(path, 1024); done <- err }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("blocked opening FIFO")
	}
}

func TestStartParent(t *testing.T) {
	t.Setenv("SKID_SESSION_ID", "inherited")
	for _, want := range []string{"inherited", "explicit"} {
		handler := connect.NewUnaryHandler(rpc.SkidServiceStartSessionProcedure,
			func(_ context.Context, req *connect.Request[pb.StartSessionRequest]) (*connect.Response[pb.StartSessionResponse], error) {
				if req.Msg.ParentId != want {
					t.Errorf("parent %q, want %q", req.Msg.ParentId, want)
				}
				return connect.NewResponse(&pb.StartSessionResponse{}), nil
			})
		server := httptest.NewUnstartedServer(handler)
		server.Config.Protocols = new(http.Protocols)
		server.Config.Protocols.SetUnencryptedHTTP2(true)
		server.Start()
		defer server.Close()
		args := []string{"--hub", server.URL, "start"}
		if want == "explicit" {
			args = append(args, "--parent", want)
		}
		if err := run(t.Context(), args); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSendEffortPresence(t *testing.T) {
	seen := make(chan *pb.SendMessageRequest, 1)
	handler := connect.NewUnaryHandler(rpc.SkidServiceSendMessageProcedure,
		func(_ context.Context, req *connect.Request[pb.SendMessageRequest]) (*connect.Response[pb.SendMessageResponse], error) {
			seen <- req.Msg
			return connect.NewResponse(&pb.SendMessageResponse{TurnId: "turn"}), nil
		})
	server := httptest.NewUnstartedServer(handler)
	server.Config.Protocols = new(http.Protocols)
	server.Config.Protocols.SetUnencryptedHTTP2(true)
	server.Start()
	defer server.Close()
	for _, tc := range []struct {
		flags []string
		want  *string
	}{
		{},
		{[]string{"--effort="}, new("")},
		{[]string{"--effort", "high"}, new("high")},
	} {
		args := append([]string{"--hub", server.URL, "send", "session"}, tc.flags...)
		if err := run(t.Context(), append(args, "hello")); err != nil {
			t.Fatal(err)
		}
		q := <-seen
		if q.SessionId != "session" || q.Text != "hello" || (q.Effort == nil) != (tc.want == nil) ||
			tc.want != nil && q.GetEffort() != *tc.want {
			t.Fatal(q, tc.flags)
		}
	}
}

func TestUnixDaemonsAndCLI(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	dir := t.TempDir()
	// macOS sockaddr_un has only 104 bytes, including the terminator.
	sockets, err := os.MkdirTemp("/tmp", "skid-sockets-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockets) })
	socket := filepath.Join(sockets, "hub.sock")
	stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	stale.SetUnlinkOnClose(false)
	if err = stale.Close(); err != nil {
		t.Fatal(err)
	}

	cfg := filepath.Join(dir, "test.json")
	body, err := json.Marshal(map[string]any{"unix": socket, "db": filepath.Join(dir, "fresh", "state.db"), "profiles": false})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(cfg, body, 0600); err != nil {
		t.Fatal(err)
	}
	profile := filepath.Join(dir, "agy")
	if err = os.WriteFile(profile, []byte(`#!/bin/sh
[ "$*" = "usage --json" ] || exit 1
echo '{"command":{"data":{"groups":[{"buckets":[{"id":"gemini-weekly","window":"weekly","remaining_fraction":0.625}]}]}}}'
`), 0700); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := func(args ...string) *exec.Cmd {
		c := exec.CommandContext(ctx, exe, args...)
		c.Env = append(os.Environ(), "SKID_TEST_BINARY=1", "GORACE=atexit_sleep_ms=0", "HOME="+dir, "XDG_CACHE_HOME="+dir, "PATH=", "SKID_SESSION_ID=parent")
		return c
	}
	daemon := func(args ...string) {
		t.Helper()
		c := command(args...)
		if args[0] == "worker" {
			c.Env = append(c.Env, "PATH="+dir)
		}
		var log bytes.Buffer
		c.Stderr = &log
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- c.Wait() }()
		// Stop while the parent test's context is still usable.
		t.Cleanup(func() {
			_ = c.Process.Signal(syscall.SIGTERM)
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("%v exited: %v: %s", args, err, log.String())
				}
			case <-time.After(5 * time.Second):
				_ = c.Process.Kill()
				t.Errorf("%v shutdown timed out: %v", args, <-done)
			}
		})
	}
	daemon("hub", "--config", cfg)

	wait := func(ready func() bool) {
		t.Helper()
		for !ready() {
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
	wait(func() bool {
		conn, err := net.DialTimeout("unix", socket, time.Second)
		if err != nil {
			return false
		}
		_ = conn.Close()
		return true
	})
	if st, err := os.Stat(socket); err != nil || st.Mode().Perm() != 0600 || st.Mode().Type() != os.ModeSocket {
		t.Fatalf("socket %v, err %v", st, err)
	}
	t.Setenv("SKID_HUB_URL", "  unix://"+socket+"  ")
	if out, err := command("ls").CombinedOutput(); err != nil {
		t.Fatalf("SKID_HUB_URL: %v: %s", err, out)
	}
	t.Setenv("SKID_HUB_URL", "unix://"+socket+".missing")
	workerCfg := filepath.Join(dir, "worker.json")
	if err := os.WriteFile(workerCfg, []byte(`{"unix":"`+socket+`"}`), 0600); err != nil {
		t.Fatal(err)
	}
	daemon("worker", "--config", workerCfg, "--host", "lab")
	run := func(args ...string) []byte {
		t.Helper()
		b, err := command(append([]string{"--unix", socket, "--json"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v: %s", args, err, b)
		}
		return b
	}
	snapshot := func() *pb.GetSnapshotResponse {
		t.Helper()
		var snap pb.GetSnapshotResponse
		if err := protojson.Unmarshal(run("ls"), &snap); err != nil {
			t.Fatal(err)
		}
		return &snap
	}
	wait(func() bool { s := snapshot(); return len(s.Hosts) == 1 && s.Hosts[0].Online })
	host := snapshot().Hosts[0]
	if host.HostId != "lab" || len(host.Profiles) != 1 || host.Profiles[0].Key != "agy" {
		t.Fatalf("unexpected worker %v", host)
	}
	// The fake provider exits at startup. Only --all should list the failed session.
	start := command("--unix", socket, "start", "--host", "lab", "--profile", "agy", "--cwd", dir, "--title", "dormant")
	start.Env = append(start.Env, "SKID_SESSION_ID=")
	if err := start.Run(); err == nil || len(snapshot().Sessions) != 0 {
		t.Fatal("failed session still active")
	}
	var all pb.GetSnapshotResponse
	if err := protojson.Unmarshal(run("ls", "--all"), &all); err != nil || len(all.Sessions) != 1 ||
		all.Sessions[0].Title != "dormant" || all.Sessions[0].Phase != pb.SessionPhase_SESSION_PHASE_FAILED {
		t.Fatal(&all, err)
	}
	id := all.Sessions[0].SessionId
	poll := command("wait", id, "-timeout", "0s", "-hub", "unix://"+socket)
	poll.Env = append(poll.Env, "SKID_SESSION_ID=")
	if out, err := poll.CombinedOutput(); err != nil || !bytes.Contains(out, []byte(`"session_id":"`+id+`"`)) || !bytes.Contains(out, []byte(`"ok":false`)) {
		t.Fatalf("wait for ended root: %v %s", err, out)
	}
	var page pb.GetEventsResponse
	if err := protojson.Unmarshal(run("events", id, "--before", "2", "--limit", "1"), &page); err != nil || len(page.Events) != 1 || page.Events[0].Seq != 1 {
		t.Fatal(&page, err)
	}
	if out, err := command("--unix", socket, "events", id, "--follow", "--before", "0").CombinedOutput(); err == nil || !bytes.Contains(out, []byte("--before")) {
		t.Fatalf("reverse follow: %v %s", err, out)
	}
	if out, err := command("--unix", socket, "answer", id, "q", "--reject-plan", "--cancel").CombinedOutput(); err == nil || !bytes.Contains(out, []byte("exactly one answer")) {
		t.Fatalf("lost explicit false plan answer: %v %s", err, out)
	}
	wait(func() bool {
		var result pb.GetQuotaResponse
		if err := protojson.Unmarshal(run("quota"), &result); err != nil {
			t.Fatal(err)
		}
		if len(result.Quotas) == 0 {
			return false
		}
		q := result.Quotas[0]
		if q.ProfileKey != "agy" || q.GetRemainingPercent() != 62.5 {
			t.Fatal(&result)
		}
		return true
	})
	mc := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	session, err := mc.Connect(ctx, &mcp.CommandTransport{Command: command("mcp", "--hub", "unix://"+socket)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "get_quota", Arguments: map[string]any{}})
	if err != nil || result.IsError {
		t.Fatalf("stdio get_quota: %v %v", result, err)
	}
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}
	piped := command("mcp", "--unix", socket)
	piped.Stdin = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"pipe","version":"1"}}}` + "\n" +
		`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}` + "\n" +
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_sessions","arguments":{}}}` + "\n")
	out, err := piped.CombinedOutput()
	if err != nil || !bytes.Contains(out, []byte(`"spawn_session"`)) || !bytes.Contains(out, []byte(`\"lab\"`)) {
		t.Fatalf("piped mcp stdin EOF flush: %v: %s", err, out)
	}
}

type failAfterWriter struct {
	allow int32
	n     atomic.Int32
	buf   bytes.Buffer
}

func (w *failAfterWriter) Write(p []byte) (int, error) {
	if w.n.Add(1) > w.allow {
		return 0, io.ErrClosedPipe
	}
	return w.buf.Write(p)
}
func (w *failAfterWriter) Close() error { return nil }

const handshake = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}` + "\n" +
	`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n"

func TestStdioEOFEdgeCases(t *testing.T) {
	runWith := func(ctx context.Context, s *mcp.Server, input string, w io.WriteCloser) error {
		done := make(chan error, 1)
		go func() {
			done <- s.Run(ctx, &stdioTransport{&mcp.IOTransport{Reader: io.NopCloser(strings.NewReader(input)), Writer: w}})
		}()
		select {
		case err := <-done:
			return err
		case <-time.After(3 * time.Second):
			t.Fatal("stdio transport deadlocked after EOF")
			return nil
		}
	}

	t.Run("cancel_during_drain", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		entered, release := make(chan struct{}), make(chan struct{})
		s := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
		mcp.AddTool(s, &mcp.Tool{Name: "hold"}, func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			close(entered)
			<-release
			return &mcp.CallToolResult{}, nil, nil
		})
		done := make(chan error, 1)
		go func() {
			done <- s.Run(ctx, &stdioTransport{&mcp.IOTransport{
				Reader: io.NopCloser(strings.NewReader(handshake + `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"hold","arguments":{}}}` + "\n")),
				Writer: &failAfterWriter{allow: 10},
			}})
		}()
		<-entered
		cancel()
		close(release)
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected canceled, got %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("stdio transport ignored cancel during EOF drain")
		}
	})

	t.Run("write_error_multiple_calls", func(t *testing.T) {
		s := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
		var pings strings.Builder
		pings.WriteString(handshake)
		for i := 2; i <= 5; i++ {
			pings.WriteString(`{"jsonrpc":"2.0","id":` + string(rune('0'+i)) + `,"method":"ping","params":{}}` + "\n")
		}
		if err := runWith(t.Context(), s, pings.String(), &failAfterWriter{allow: 1}); err == nil {
			t.Fatal("expected write error")
		}
	})

	t.Run("duplicate_in_flight_id", func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		s := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
		mcp.AddTool(s, &mcp.Tool{Name: "hold"}, func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			close(entered)
			<-release
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil, nil
		})
		w := &failAfterWriter{allow: 10}
		call := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"hold","arguments":{}}}` + "\n"
		go func() {
			<-entered
			time.Sleep(25 * time.Millisecond)
			close(release)
		}()
		if err := runWith(t.Context(), s, handshake+call+call, w); err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(w.buf.Bytes(), []byte(`"ok"`)) {
			t.Fatalf("missing response: %s", w.buf.String())
		}
	})
}

func TestMCPShutdown(t *testing.T) {
	mux := http.NewServeMux()
	mux.Handle(rpc.SkidServiceGetSnapshotProcedure, connect.NewUnaryHandler(rpc.SkidServiceGetSnapshotProcedure,
		func(context.Context, *connect.Request[pb.GetSnapshotRequest]) (*connect.Response[pb.GetSnapshotResponse], error) {
			return connect.NewResponse(&pb.GetSnapshotResponse{}), nil
		}))
	mux.Handle(rpc.SkidServiceStartSessionProcedure, connect.NewUnaryHandler(rpc.SkidServiceStartSessionProcedure,
		func(context.Context, *connect.Request[pb.StartSessionRequest]) (*connect.Response[pb.StartSessionResponse], error) {
			return connect.NewResponse(&pb.StartSessionResponse{Session: &pb.Session{SessionId: "child"}, TurnId: "first"}), nil
		}))
	for _, tc := range []struct{ request, block string }{
		{`"method":"tools/call","params":{"name":"wait","arguments":{}}`, rpc.SkidServiceSubscribeEventsProcedure},
		{`"method":"tools/call","params":{"name":"wait","arguments":{"wait_s":0}}`, rpc.SkidServiceSubscribeEventsProcedure},
		{`"method":"tools/call","params":{"name":"delegate","arguments":{"profile":"p","prompt":"go"}}`, rpc.SkidServiceStartSessionProcedure},
		{`"method":"tools/call","params":{"name":"delegate","arguments":{"profile":"p","prompt":"go","wait_s":30}}`, rpc.SkidServiceSubscribeEventsProcedure},
		{`"method":"tools/list","params":{}`, rpc.SkidServiceGetSnapshotProcedure},
	} {
		for _, sig := range []os.Signal{nil, syscall.SIGTERM} {
			t.Run(tc.request, func(t *testing.T) {
				entered := make(chan struct{})
				handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != tc.block {
						mux.ServeHTTP(w, r)
						return
					}
					close(entered)
					_, _ = io.Copy(io.Discard, r.Body)
					<-r.Context().Done()
				})
				ts := httptest.NewUnstartedServer(handler)
				ts.Config.Protocols = new(http.Protocols)
				ts.Config.Protocols.SetUnencryptedHTTP2(true)
				ts.Start()
				defer ts.Close()
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, os.Args[0], "mcp", "-hub", ts.URL, "-parent", "p")
				cmd.Env = append(os.Environ(), "SKID_TEST_BINARY=1", "GORACE=atexit_sleep_ms=0")
				in, err := cmd.StdinPipe()
				if err != nil {
					t.Fatal(err)
				}
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				if _, err = io.WriteString(in, handshake+`{"jsonrpc":"2.0","id":2,`+tc.request+"}\n"); err != nil {
					t.Fatal(err)
				}
				select {
				case <-entered:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				if sig == nil {
					err = in.Close()
				} else {
					err = cmd.Process.Signal(sig)
				}
				if wait := cmd.Wait(); err != nil || wait != nil {
					t.Errorf("shutdown %v: %v %v", sig, err, wait)
				}
			})
		}
	}
}

func TestPipedDelegate(t *testing.T) {
	mux := http.NewServeMux()
	mux.Handle(rpc.SkidServiceGetSnapshotProcedure, connect.NewUnaryHandler(rpc.SkidServiceGetSnapshotProcedure,
		func(_ context.Context, q *connect.Request[pb.GetSnapshotRequest]) (*connect.Response[pb.GetSnapshotResponse], error) {
			if !q.Msg.IncludeEnded && q.Msg.EndedLimit == 0 {
				return connect.NewResponse(&pb.GetSnapshotResponse{Hosts: []*pb.HostInfo{{HostId: "catalog-only", Online: true, Profiles: []*pb.ProfileInfo{{Key: "p"}}}}}), nil
			}
			if !q.Msg.IncludeEnded || q.Msg.EndedLimit != math.MaxInt32 {
				t.Error(q.Msg)
			}
			return connect.NewResponse(&pb.GetSnapshotResponse{Sessions: []*pb.Session{{SessionId: "p", Cwd: "/work"}}}), nil
		}))
	mux.Handle(rpc.SkidServiceStartSessionProcedure, connect.NewUnaryHandler(rpc.SkidServiceStartSessionProcedure,
		func(_ context.Context, q *connect.Request[pb.StartSessionRequest]) (*connect.Response[pb.StartSessionResponse], error) {
			if q.Msg.ParentId != "p" || q.Msg.Cwd != "/work" {
				t.Error(q.Msg)
			}
			time.Sleep(600 * time.Millisecond)
			return connect.NewResponse(&pb.StartSessionResponse{Session: &pb.Session{SessionId: "piped-child"}, TurnId: "first"}), nil
		}))
	ts := httptest.NewUnstartedServer(mux)
	ts.Config.Protocols = new(http.Protocols)
	ts.Config.Protocols.SetUnencryptedHTTP2(true)
	ts.Start()
	defer ts.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "mcp", "-hub", ts.URL, "-parent", "p")
	cmd.Env = append(os.Environ(), "SKID_TEST_BINARY=1", "GORACE=atexit_sleep_ms=0")
	cmd.Stdin = strings.NewReader(handshake + `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}
{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"delegate","arguments":{"profile":"p","prompt":"hello"}}}
`)
	out, err := cmd.CombinedOutput()
	if err != nil || !bytes.Contains(out, []byte("piped-child")) || !bytes.Contains(out, []byte("catalog-only")) {
		t.Fatalf("lost piped receipt: %v %s", err, out)
	}
}
