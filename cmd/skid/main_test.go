package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	rpc "github.com/NielsdaWheelz/skid2/gen/skid/v1/skidv1connect"
	"github.com/NielsdaWheelz/skid2/internal/hub"
	"github.com/NielsdaWheelz/skid2/internal/store"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestInputCommands(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(filepath.Join(t.TempDir(), "hub.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	id := uuid.NewString()
	if err := db.WriteTx(ctx, func(tx *store.Tx) (func(), error) {
		if err := tx.CreateSession("s", "/", &pb.StartSessionRequest{HostId: "offline", ProfileKey: "p"}, pb.Provider_PROVIDER_CODEX, ""); err != nil {
			return nil, err
		}
		return nil, tx.AdmitQueued("s", id, "draft", nil, nil, "", nil)
	}); err != nil {
		t.Fatal(err)
	}
	h, err := hub.New(db)
	if err != nil {
		t.Fatal(err)
	}
	_, handler := rpc.NewSkidServiceHandler(hub.Admin{Hub: h})
	srv := httptest.NewUnstartedServer(handler)
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	defer srv.Close()
	t.Setenv("SKID_HUB_URL", srv.URL)
	for _, args := range [][]string{
		{"input", "s"}, {"input", "--input-id", id}, {"input", "--input-id", id, "s"}, {"withdraw", id},
	} {
		if err := run(ctx, args); err != nil {
			t.Fatal(args, err)
		}
	}
	if state, err := db.Read(ctx).InputState("s", id); err != nil || state != pb.InputState_INPUT_STATE_WITHDRAWN {
		t.Fatal(state, err)
	}
	if err := run(ctx, []string{"drain", "s"}); err == nil || !strings.Contains(err.Error(), "offline") {
		t.Fatal(err)
	}
	if err := run(ctx, []string{"send", "s", "--queue", "--turn", "t", "hello"}); err == nil || err.Error() != "queue cannot target a turn" {
		t.Fatal(err)
	}
	if err := run(ctx, []string{"send", "absent", "--turn", "t", "hello"}); !hub.IsProvenRefusal(err) {
		t.Fatal(err)
	} else if _, uncertain := errors.AsType[*uncertainInputError](err); uncertain {
		t.Fatal(err)
	}
}

func TestUncertainInput(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	id := uuid.NewString()
	if err := run(ctx, []string{"start", "--input-id", id}); err == nil || !strings.Contains(err.Error(), "requires a prompt") {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"start"}, {"send", "s", "--queue"}} {
		for _, raw := range []string{"", strings.ToUpper(id)} {
			err := run(ctx, append(args, "--input-id", raw, "hello"))
			e, ok := errors.AsType[*uncertainInputError](err)
			if !ok || !errors.Is(e, ctx.Err()) || !strings.HasPrefix(err.Error(), "input_id="+e.id+": ") ||
				uuid.Validate(e.id) != nil || raw != "" && e.id != id {
				t.Fatal(args, raw, err)
			}
		}
	}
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

func TestStdioEOFEdgeCases(t *testing.T) {
	const handshake = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}` + "\n" +
		`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n"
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

func TestHubConfig(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("HOME", "")
	t.Setenv("XDG_CACHE_HOME", "")
	defer syscall.Umask(syscall.Umask(0077))
	for extra, want := range map[string]string{
		`"database":"oops"`:                  `unknown field "database"`,
		`"DB":""`:                            `unknown field "DB"`,
		`"MEMORY_INGEST_SOCKET":""`:          `unknown field "MEMORY_INGEST_SOCKET"`,
		`"memory_ingest_socket":""`:          `duplicate field "memory_ingest_socket"`,
		`"db":"","d\u0062":""`:               `duplicate field "db"`,
		`"tls_domain":""} {`:                 "unexpected trailing",
		`"db":"file:missing.sqlite?mode=rw"`: "unable to open database",
	} {
		config := `{"listen":"127.0.0.1:0","memory_ingest_socket":"ingest.sock",` + extra + `}`
		if err := os.WriteFile("hub.json", []byte(config), 0600); err != nil {
			t.Fatal(err)
		}
		if err := run(t.Context(), []string{"hub", "--config", "hub.json"}); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: got %v, want %s", extra, err, want)
		}
	}
}

func TestSharedSocket(t *testing.T) {
	t.Chdir(t.TempDir())
	const path = "shared/sock"
	if _, err := bindSocket(path, true); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing shared directory: %v", err)
	}
	if err := os.Mkdir("shared", 0750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod("shared", os.ModeSetgid|0750); err != nil {
		t.Fatal(err)
	}
	if _, err := bindSocket(path, true); err == nil {
		t.Fatal("accepted primary group")
	}
	groups, err := os.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	for _, gid := range groups {
		if gid == os.Getegid() {
			continue
		}
		if err := os.Chown("shared", -1, gid); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod("shared", 0750); err != nil {
			t.Fatal(err)
		}
		if _, err := bindSocket(path, true); err == nil {
			t.Fatal("accepted directory without setgid")
		}
		if err := os.Chmod("shared", os.ModeSetgid|0750); err != nil {
			t.Fatal(err)
		}
		ln, err := bindSocket(path, true)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ln.Close() }()
		var st syscall.Stat_t
		if err := syscall.Stat(path, &st); err != nil || st.Gid != uint32(gid) || st.Mode&0777 != 0660 {
			t.Fatalf("socket gid=%d mode=%o err=%v", st.Gid, st.Mode, err)
		}
		break
	}
}

func TestMemexportReplay(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("SKID_HUB_URL", "https://ignored")
	cache, err := os.UserCacheDir()
	check(err)
	path := filepath.Join(cache, "skid", "hub.sqlite")
	check(os.WriteFile("hub.json", []byte(`{"unix":"hub.sock","memory_ingest_socket":"ingest.sock"}`), 0600))
	st, err := store.Open(path)
	check(err)
	defer func() { check(st.Close()) }()
	db, err := sql.Open("sqlite", path)
	check(err)
	_, err = db.Exec(`CREATE TABLE memory_export(id INTEGER PRIMARY KEY, through_seq INTEGER NOT NULL) STRICT;
		INSERT INTO memory_export VALUES(1,0);`)
	check(err)
	check(db.Close())
	check(st.WriteTx(ctx, func(tx *store.Tx) (func(), error) {
		if err := tx.CreateSession("a", "/", &pb.StartSessionRequest{HostId: "h", ProfileKey: "p"}, pb.Provider_PROVIDER_CODEX, ""); err != nil {
			return nil, err
		}
		_, err := tx.AppendEvent(&pb.SessionEvent{SessionId: "a", Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Role: pb.MessageRole_MESSAGE_ROLE_ASSISTANT, Text: "hello"}}})
		return nil, err
	}))
	check(st.QuarantineMemory(ctx, 1, 422, "bad"))
	ln, err := net.Listen("unix", "ingest.sock")
	check(err)
	srv := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || !bytes.Contains(body, []byte(`"text":"hello"`)) {
			t.Error(string(body), err)
		}
		_, _ = io.WriteString(w, `{"events":[{"event_id":"1/text/0","parts":1}]}`)
	})}
	go func() { _ = srv.Serve(ln) }()
	defer func() { check(srv.Shutdown(context.Background())) }()
	check(run(ctx, []string{"memexport", "replay", "1", "--config", "hub.json"}))
	if _, err := st.Read(ctx).QuarantinedMemory(1); !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
}

func TestReplayMissingIngestSocket(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile("hub.json", []byte(`{"db":"never-open.sqlite"}`), 0600); err != nil {
		t.Fatal(err)
	}
	err := run(t.Context(), []string{"memexport", "replay", "1", "--config", "hub.json"})
	if err == nil || !strings.Contains(err.Error(), "memory_ingest_socket") {
		t.Errorf("unexpected error %v", err)
	}
	if _, err := os.Stat("never-open.sqlite"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("opened db before validating socket")
	}
}
