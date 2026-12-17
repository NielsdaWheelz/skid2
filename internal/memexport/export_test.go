package memexport

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	"github.com/NielsdaWheelz/skid2/internal/server"
	"github.com/NielsdaWheelz/skid2/internal/store"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func ledger(t *testing.T, events ...*pb.SessionEvent) *exporter {
	t.Helper()
	t.Chdir(t.TempDir())
	st, err := store.Open("hub.sqlite")
	check(t, err)
	t.Cleanup(func() { check(t, st.Close()) })
	x := &exporter{st: st, transport: server.UnixTransport("ingest.sock")}
	t.Cleanup(x.transport.CloseIdleConnections)
	db, err := sql.Open("sqlite", "hub.sqlite")
	check(t, err)
	for _, ddl := range []string{`CREATE TABLE memory_export(id INTEGER PRIMARY KEY, through_seq INTEGER NOT NULL) STRICT`, `INSERT INTO memory_export VALUES(1,0)`} {
		if Start(t.Context(), st, x.transport) == nil {
			t.Fatal("accepted uninitialized cursor")
		}
		_, err = db.Exec(ddl)
		check(t, err)
	}
	check(t, db.Close())
	check(t, st.WriteTx(t.Context(), func(tx *store.Tx) (func(), error) {
		for _, id := range []string{"a", "b", "child", "jarvis"} {
			q := &pb.StartSessionRequest{HostId: "h\x00" + strings.Repeat("界", 100), ProfileKey: "p\x00" + strings.Repeat("x", 300), Cwd: "/"}
			switch id {
			case "child":
				q.ParentId = "a"
			case "jarvis":
				q.ClientLaunchKey = "action"
			}
			if err := tx.CreateSession(id, q, pb.Provider_PROVIDER_AGY, ""); err != nil {
				return nil, err
			}
		}
		for _, e := range events {
			if _, err := tx.AppendEvent(e); err != nil {
				return nil, err
			}
		}
		return nil, nil
	}))
	return x
}

func msg(id, text string, role pb.MessageRole, attachments ...*pb.AttachmentMeta) *pb.SessionEvent {
	return &pb.SessionEvent{SessionId: id, TsUnixMs: 1234, Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Role: role, Text: text, Attachments: attachments}}}
}

func attachment(name, mime, data string) *pb.AttachmentMeta {
	return &pb.AttachmentMeta{Filename: name, MimeType: mime, SizeBytes: int64(len(data)), Sha256: fmt.Sprintf("%x", sha256.Sum256([]byte(data)))}
}

const user = pb.MessageRole_MESSAGE_ROLE_USER
const assistant = pb.MessageRole_MESSAGE_ROLE_ASSISTANT

type packet struct {
	Stream       string       `json:"stream"`
	Conversation conversation `json:"conversation"`
	Events       []event      `json:"events"`
}

func listen(t *testing.T, handle func(http.ResponseWriter, packet) bool) func() {
	t.Helper()
	ln, err := net.Listen("unix", "ingest.sock")
	check(t, err)
	var mu sync.Mutex
	srv := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method != "POST" || r.URL.Path != "/v1/ingest" || r.ContentLength > 14<<20 || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("invalid request %s %s %d", r.Method, r.URL.Path, r.ContentLength)
		}
		var p packet
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&p); err != nil || len(p.Events) < 1 || len(p.Events) > 64 {
			t.Errorf("invalid packet: %v (%d events)", err, len(p.Events))
			return
		}
		if !handle(w, p) {
			return
		}
		var receipts []map[string]any
		for _, e := range p.Events {
			receipts = append(receipts, map[string]any{"event_id": e.ID, "parts": 1})
		}
		slices.Reverse(receipts)
		_ = json.NewEncoder(w).Encode(map[string]any{"events": receipts})
	})}
	go func() { _ = srv.Serve(ln) }()
	stop := sync.OnceFunc(func() { check(t, srv.Shutdown(context.Background())); mu.Lock(); mu.Unlock() })
	t.Cleanup(stop)
	return stop
}

func cursor(t *testing.T, x *exporter, want int64) {
	t.Helper()
	got, err := x.st.MemoryThrough(t.Context())
	if err != nil || got != want {
		t.Fatalf("through_seq = %d, want %d, err=%v", got, want, err)
	}
}

func TestExportDialogue(t *testing.T) {
	file := attachment("a\x00"+strings.Repeat("界", 100), " \t\u2003", "123456789")
	m := msg("a", "hi\x00", user, file, &pb.AttachmentMeta{Filename: "b", MimeType: "a\x00b" + strings.Repeat("x", 300)})
	m.TurnId = " \n\t"
	reply := msg("a", "ok", assistant, file)
	reply.TurnId = "t\x00" + strings.Repeat("界", 100)
	scoped := msg("a", "skip", assistant)
	scoped.ScopeId = "subagent"
	x := ledger(t, msg("child", "skip", user), msg("jarvis", "skip", assistant), m, reply,
		scoped,
		&pb.SessionEvent{SessionId: "a", Payload: &pb.SessionEvent_InteractionOpened{InteractionOpened: &pb.Interaction{SessionId: "a", ProviderRequestId: "q", Kind: &pb.Interaction_Question{Question: &pb.QuestionPrompt{Items: []*pb.QuestionItem{{Secret: true}}}}}}},
		&pb.SessionEvent{SessionId: "a", Payload: &pb.SessionEvent_Error{Error: &pb.ErrorEvent{}}},
		&pb.SessionEvent{SessionId: "a", Payload: &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{Reason: "SIGTERM"}}})
	var calls []packet
	stop := listen(t, func(_ http.ResponseWriter, p packet) bool { calls = append(calls, p); return true })
	_, err := x.page(t.Context())
	check(t, err)
	stop()
	cursor(t, x, 8)
	if len(calls) != 1 || calls[0].Stream != "session/a" || len(calls[0].Events) != 4 {
		t.Fatal(calls)
	}
	c, ev := calls[0].Conversation, calls[0].Events
	if c.Provider != "antigravity" || c.NativeID != "" || c.Host != "h�"+strings.Repeat("界", 84) || c.Profile != "p�"+strings.Repeat("x", 252) {
		t.Fatal(c)
	}
	if ev[0].ID != "3/text" || ev[0].Kind != "text" || ev[0].Text != "hi�" || ev[0].Role != "user" || ev[0].TurnID != "" || ev[0].OccurredAt != "1970-01-01T00:00:01.234Z" || ev[3].Role != "assistant" || ev[3].TurnID != "t�"+strings.Repeat("界", 84) {
		t.Fatal(ev)
	}
	a := ev[1]
	if a.ID != "3/att/0" || a.Kind != "attachment" || a.Text != "a�"+strings.Repeat("界", 84)+" (application/octet-stream, 9B)" ||
		a.Attributes["reference"] != "skid:a:3/att/0" || a.Attributes["media_type"] != "application/octet-stream" || a.Attributes["byte_size"] != float64(9) ||
		a.Attributes["text_availability"] != "none" || a.Attributes["sha256"] != file.Sha256 || ev[2].Attributes["media_type"] != "a�b"+strings.Repeat("x", 251) {
		t.Fatal(ev)
	}
	if _, ok := ev[2].Attributes["sha256"]; ok {
		t.Fatal("exported sha256 for an attachment without a digest")
	}
}

func TestRenderedLabelBudget(t *testing.T) {
	// The renderer leaves 173 bytes after the section, provider, JSON framing and host.
	host := strings.Repeat("&", 256)
	for char, count := range map[string]int{
		"&": 34, "<": 43, ">": 43, `"`: 86, `\`: 86, "'": 173, "\ufffe": 28, "\uffff": 28, "界": 57,
	} {
		c := source(&pb.Session{Provider: pb.Provider_PROVIDER_AGY, HostId: host, ProfileKey: strings.Repeat(char, 256)})
		if c.Provider != "antigravity" || c.Host != host || c.Profile != strings.Repeat(char, count) {
			t.Fatalf("unexpected labels for %q: %+v", char, c)
		}
	}
}

func TestExportMetadata(t *testing.T) {
	s := &pb.Session{SessionId: "a", Provider: pb.Provider_PROVIDER_CODEX, HostId: "h\n\x7f\u009f", ProfileKey: " \t", NativeId: "\t\u2003 "}
	if got := source(s); got.Host != "h���" || got.Profile != "" || got.NativeID != "" {
		t.Fatal(got)
	}
	s.NativeId = strings.Repeat("x", 254) + "界"
	if got := source(s).NativeID; got != strings.Repeat("x", 254) {
		t.Fatal(len(got))
	}
	// Unbounded, the escaped id alone would exceed the entire batch budget.
	s.NativeId = "\x00" + strings.Repeat("<", 2_500_000)
	x := ledger(t)
	stop := listen(t, func(_ http.ResponseWriter, p packet) bool {
		if got := p.Conversation.NativeID; got != "�"+strings.Repeat("<", 253) {
			t.Errorf("native_id length %d", len(got))
		}
		return true
	})
	e := msg("a", "ok", assistant)
	e.Seq = 1
	check(t, x.sendRun(t.Context(), s, []*pb.SessionEvent{e}))
	stop()
	cursor(t, x, 1)
}

func TestLargeRowReplay(t *testing.T) {
	for _, text := range []string{strings.Repeat("\"\n", (7<<18)/2-1) + "界" + strings.Repeat("\"\n", (21<<18)/2), strings.Repeat("\x01", 3<<20)} {
		x := ledger(t, msg("a", text, assistant), msg("a", "next", user))
		var attempts [][]event
		stop := listen(t, func(w http.ResponseWriter, p packet) bool {
			attempts = append(attempts, p.Events)
			if len(attempts) == 2 {
				w.WriteHeader(503)
				return false
			}
			return true
		})
		if _, err := x.page(t.Context()); err == nil {
			t.Fatal("accepted incomplete row")
		}
		cursor(t, x, 0)
		_, err := x.page(t.Context())
		check(t, err)
		stop()
		cursor(t, x, 2)
		if len(attempts) < 5 || attempts[0][0].ID != attempts[2][0].ID || attempts[len(attempts)-1][0].ID != "2/text" {
			t.Fatal("invalid replay", len(attempts))
		}
		var got strings.Builder
		i := 0
		for _, batch := range attempts[2 : len(attempts)-1] {
			for _, v := range batch {
				raw, err := json.Marshal(v)
				if err != nil || len(raw) > 7<<20 || v.ID != fmt.Sprintf("1/text/%d", i) {
					t.Fatal(v.ID, len(raw), err)
				}
				got.WriteString(v.Text)
				i++
			}
		}
		if got.String() != text {
			t.Fatal("split changed text")
		}
	}
}

func TestWholeRowBatchLimit(t *testing.T) {
	var events []*pb.SessionEvent
	for range 63 {
		events = append(events, msg("a", "x", user))
	}
	events = append(events, msg("a", "", user, attachment("1", "", ""), attachment("2", "", "")), msg("a", "end", assistant))
	x := ledger(t, events...)
	var sizes []int
	stop := listen(t, func(_ http.ResponseWriter, p packet) bool {
		sizes = append(sizes, len(p.Events))
		if len(sizes) == 2 && (p.Events[0].ID != "64/att/0" || p.Events[1].ID != "64/att/1") {
			t.Error(p.Events)
		}
		return true
	})
	check(t, Start(t.Context(), x.st, x.transport))
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		n, err := x.st.MemoryThrough(t.Context())
		check(t, err)
		if n == 65 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	stop()
	cursor(t, x, 65)
	if !slices.Equal(sizes, []int{63, 2, 1}) {
		t.Fatal(sizes)
	}
}

func TestOutageAndLostReceipt(t *testing.T) {
	x := ledger(t, msg("a", "skip", pb.MessageRole_MESSAGE_ROLE_THOUGHT), msg("a", "first", user), msg("b", "second", assistant), msg("a", "last", assistant))
	retry := func(want error) {
		t.Helper()
		_, err := x.page(t.Context())
		if err == nil || want != nil && !errors.Is(err, want) {
			t.Fatal(err)
		}
		cursor(t, x, 1)
	}
	retry(syscall.ENOENT)
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: "ingest.sock", Net: "unix"})
	check(t, err)
	ln.SetUnlinkOnClose(false)
	check(t, ln.Close())
	retry(syscall.ECONNREFUSED)
	check(t, os.Remove("ingest.sock"))
	invalid := []string{
		`{"events":[{"event_id":"2/text","parts":0}]}`,
		`{"events":[{"event_id":"wrong","parts":1}]}`,
		`{"events":[]}`,
		`{"events":[{"event_id":"2/text","parts":1},{"event_id":"2/text","parts":1}]}`,
		`{"EVENTS":[{"event_id":"2/text","parts":1}]}`,
		`{"events":[{"event_id":"wrong","EVENT_ID":"2/text","parts":1}]}`,
		`{"events":[{"event_id":"2/text","parts":0,"PARTS":1}]}`,
		`{"events":[],"events":[{"event_id":"2/text","parts":1}]}`,
		`{"events":[{"event_id":"wrong","event_id":"2/text","parts":1}]}`,
		`{"events":[{"event_id":"2/text","parts":0,"par\u0074s":1}]}`,
		`{"events":[{"event_id":"2/text","parts":1}]} {}`,
	}
	var calls []string
	stop := listen(t, func(w http.ResponseWriter, p packet) bool {
		calls = append(calls, p.Stream+"/"+p.Events[0].ID)
		if len(calls) == 1 {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
			} else {
				_ = conn.Close()
			}
			return false
		}
		if i := len(calls) - 2; i < len(invalid) {
			_, _ = fmt.Fprint(w, invalid[i])
			return false
		}
		return true
	})
	failures := 1 + len(invalid)
	for range failures {
		retry(nil)
	}
	_, err = x.page(t.Context())
	check(t, err)
	stop()
	cursor(t, x, 4)
	if len(calls) != failures+3 || !slices.Equal(calls[failures:], []string{"session/a/2/text", "session/b/3/text", "session/a/4/text"}) {
		t.Fatal(calls)
	}
	for _, call := range calls[:failures] {
		if call != calls[failures] {
			t.Fatal(calls)
		}
	}
}

func TestIsolateRejectedRow(t *testing.T) {
	for _, status := range []int{400, 403, 409, 413, 422} {
		x := ledger(t, msg("a", "ok", user), msg("a", "skip", pb.MessageRole_MESSAGE_ROLE_THOUGHT), msg("a", "bad", user, attachment("file", "", "")), msg("a", "later", assistant))
		var calls []int
		stop := listen(t, func(w http.ResponseWriter, p packet) bool {
			calls = append(calls, len(p.Events))
			for _, v := range p.Events {
				if v.ID == "3/att/0" {
					http.Error(w, "private rejection", status)
					return false
				}
			}
			return true
		})
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		x.run(ctx)
		cancel()
		stop()
		cursor(t, x, 2)
		if !slices.Equal(calls, []int{4, 1, 2}) {
			t.Fatal(status, calls)
		}
	}
}
