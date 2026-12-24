package memexport

import (
	"cmp"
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
	"unicode/utf8"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	"github.com/NielsdaWheelz/skid2/internal/server"
	"github.com/NielsdaWheelz/skid2/internal/store"
	"github.com/google/uuid"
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
	check(t, st.WriteTx(t.Context(), func(tx *store.Tx) (func(), error) {
		for _, id := range []string{"a", "b", "child", "jarvis"} {
			q := &pb.StartSessionRequest{HostId: "h\x00" + strings.Repeat("界", 100), ProfileKey: "p\x00" + strings.Repeat("x", 300), Cwd: "/"}
			switch id {
			case "child":
				q.ParentId = "a"
			case "jarvis":
				q.ClientLaunchKey = "action"
			}
			if err := tx.CreateSession(id, q.Cwd, q, pb.Provider_PROVIDER_AGY, ""); err != nil {
				return nil, err
			}
		}
		return nil, nil
	}))
	// Seed bound conversations without shifting the export cursor fixtures.
	_, err = db.Exec("UPDATE sessions SET native_id=id,lifecycle='active'")
	check(t, err)
	check(t, db.Close())
	check(t, st.WriteTx(t.Context(), func(tx *store.Tx) (func(), error) {
		for i, e := range events {
			if m := e.GetMessage(); m.GetRole() == user && e.ScopeId == "" {
				id := uuid.NewString()
				if err := tx.AdmitDispatched(e.SessionId, id, m.Text, m.Attachments, nil, "", nil, e.Incarnation); err != nil {
					return nil, err
				}
				e.WorkerSeq = int64(i + 1)
				e.TurnId = cmp.Or(e.TurnId, "turn")
				e.Payload = &pb.SessionEvent_InputTakenId{InputTakenId: id}
			}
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

// Keep the wire allowlist independent of batch so projection_version fails decoding.
type packet struct {
	size         int64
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
		if r.Method != "POST" || r.URL.Path != "/v1/ingest" || r.ContentLength > 16<<20 || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("invalid request %s %s %d", r.Method, r.URL.Path, r.ContentLength)
		}
		var p packet
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&p); err != nil || len(p.Events) < 1 || len(p.Events) > 64 {
			t.Errorf("invalid packet: %v (%d events)", err, len(p.Events))
			return
		}
		p.size = r.ContentLength
		if !handle(w, p) {
			return
		}
		var receipts []map[string]any
		for _, e := range p.Events {
			receipts = append(receipts, map[string]any{"event_id": e.ID, "id": "stored-" + e.ID})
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
	const text = "hi\x00 sk-0123456789abcdef"
	mime := "a\x00b" + strings.Repeat("x", 300)
	m := msg("a", text, user, file, &pb.AttachmentMeta{Filename: "b", MimeType: mime})
	m.TurnId = " \n\t"
	reply := msg("a", "ok", assistant, file)
	reply.TurnId = "t\x00" + strings.Repeat("界", 100)
	scoped := msg("a", "skip", assistant)
	scoped.ScopeId = "subagent"
	x := ledger(t, msg("child", "skip", assistant), msg("jarvis", "skip", assistant), m, reply,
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
	if c.Provider != "antigravity" || c.NativeID != "a" || c.Host != "h�"+strings.Repeat("界", 84) || c.Profile != "p�"+strings.Repeat("x", 252) {
		t.Fatal(c)
	}
	if ev[0].ID != "3/text/0" || ev[0].Kind != "text" || ev[0].Text != text || len(ev[0].Attributes) != 0 || ev[0].Role != "user" || ev[0].TurnID != "" || ev[0].OccurredAt != "1970-01-01T00:00:01.234Z" || ev[3].Role != "assistant" || ev[3].TurnID != "t�"+strings.Repeat("界", 84) {
		t.Fatal(ev)
	}
	a := ev[1]
	if a.ID != "3/att/0" || a.Kind != "attachment" || a.Text != file.Filename+" (application/octet-stream, 9B)" ||
		a.Attributes["reference"] != "skid:a:3/att/0" || a.Attributes["media_type"] != "application/octet-stream" || a.Attributes["byte_size"] != float64(9) ||
		a.Attributes["text_availability"] != "none" || a.Attributes["sha256"] != file.Sha256 || ev[2].Attributes["media_type"] != mime || ev[2].Text != "b ("+mime+", 0B)" {
		t.Fatal(ev)
	}
	if _, ok := ev[2].Attributes["sha256"]; ok {
		t.Fatal("exported sha256 for an attachment without a digest")
	}
}

func TestIndependentLabelBounds(t *testing.T) {
	host, profile := strings.Repeat("&", 256), strings.Repeat("<", 256)
	c := source(&pb.Session{HostId: host, ProfileKey: profile})
	if c.Host != host || c.Profile != profile {
		t.Fatal(c)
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
	sha := "a\x00" + strings.Repeat("b", 300)
	e := msg("a", "", user, &pb.AttachmentMeta{Filename: "f", MimeType: " text/plain ", SizeBytes: -2, Sha256: sha})
	e.TsUnixMs = 253402300800000
	ev := project(e)
	if len(ev) != 1 || ev[0].OccurredAt != "" || ev[0].Text != "f ( text/plain , 0B)" || ev[0].Attributes["media_type"] != " text/plain " || ev[0].Attributes["sha256"] != sha {
		t.Fatal(ev)
	}
}

func TestRequestEnvelope(t *testing.T) {
	x := ledger(t)
	s := &pb.Session{SessionId: "a", HostId: strings.Repeat("<", 256), Provider: pb.Provider_PROVIDER_CODEX}
	const limit = 16 << 20
	const begin, end = "-----BEGIN PRIVATE KEY-----\n", "\n-----END PRIVATE KEY-----"
	// Include JSON expansion in both the envelope and the text.
	head := begin + strings.Repeat("\x01", 1<<20)
	tail := strings.Repeat("&", 1<<20) + end
	full := msg("a", head+tail, assistant)
	full.Seq, full.TurnId = 3, strings.Repeat("\\", 256)
	raw, err := json.Marshal(packet{Stream: "session/a", Conversation: source(s), Events: project(full)})
	check(t, err)
	room := limit - len(raw)
	head += strings.Repeat("x", room%3)
	middle := strings.Repeat("界", room/3)
	full.GetMessage().Text = head + middle + tail
	over := msg("a", head+middle+"界"+tail, assistant)
	over.Seq, over.TurnId = 4, full.TurnId
	large := msg("a", strings.Repeat("x", 15<<20), assistant)
	small := msg("a", "next", assistant)
	large.Seq, small.Seq = 1, 2
	var calls int
	stop := listen(t, func(w http.ResponseWriter, p packet) bool {
		calls++
		e := p.Events[0]
		switch calls {
		case 1:
			if len(p.Events) != 2 || e.ID != "1/text/0" || e.Text != large.GetMessage().Text || p.Events[1].ID != "2/text/0" {
				t.Errorf("15 MiB batch: %d events, first %s (%d bytes)", len(p.Events), e.ID, len(e.Text))
			}
		case 2:
			if len(p.Events) != 1 || e.ID != "3/text/0" || e.Text != full.GetMessage().Text || p.size != limit {
				t.Errorf("changed exact-fit request: %s, %d bytes", e.ID, p.size)
			}
		case 3:
			if len(p.Events) != 1 || e.ID != "4/text/0" || p.size > limit || !strings.HasPrefix(e.Text, head) || !strings.HasSuffix(e.Text, tail) || strings.ContainsRune(e.Text, utf8.RuneError) {
				t.Errorf("invalid middle clip: %s, %d bytes", e.ID, p.size)
			}
		}
		w.WriteHeader(http.StatusCreated)
		return true
	})
	check(t, x.sendRun(t.Context(), s, []*pb.SessionEvent{large, small, full, over}))
	stop()
	if calls != 3 {
		t.Fatal(calls)
	}
}

func TestClipMiddleEscapes(t *testing.T) {
	att := &pb.AttachmentMeta{Filename: "file", MimeType: "startend"}
	e := msg("a", "", user, att)
	b := batch{Stream: "session/a", Events: project(e)}
	b.Events[0].Text = ""
	fixed, err := json.Marshal(b)
	check(t, err)
	// Leave just 11 bytes for text. Each NUL and 界 pair costs nine JSON bytes.
	n := (16 << 20) - len(fixed) - 11
	att.MimeType = "start" + strings.Repeat("\x00界", n/9) + strings.Repeat("x", n%9) + "end"
	b.Events = project(e)
	b.fit()
	raw, err := json.Marshal(b)
	check(t, err)
	got := b.Events[0].Attributes["media_type"].(string)
	if len(raw) > 16<<20 || b.Events[0].Text == "" || !utf8.ValidString(got) || !strings.HasPrefix(got, "start") || !strings.HasSuffix(got, "end") {
		t.Fatalf("invalid clipped attachment: %d bytes", len(raw))
	}
}

func TestBatchEventLimit(t *testing.T) {
	var events []*pb.SessionEvent
	for range 63 {
		events = append(events, msg("a", "x", user))
	}
	events = append(events, msg("a", "", user, attachment("1", "", ""), attachment("2", "", "")), msg("a", "end", assistant))
	x := ledger(t, events...)
	var sizes []int
	stop := listen(t, func(_ http.ResponseWriter, p packet) bool {
		sizes = append(sizes, len(p.Events))
		if len(sizes) == 2 {
			if n, err := x.st.MemoryThrough(t.Context()); err != nil || n != 63 || p.Events[0].ID != "64/att/1" {
				t.Error(n, err, p.Events)
			}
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
	if !slices.Equal(sizes, []int{64, 1, 1}) {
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
		`{"events":[]}`,
		`{"events":[{"event_id":"2/text/0","parts":1}]}`,
		`{"events":[{"event_id":"2/text/0","id":"ok","parts":1}]}`,
		`{"events":[{"event_id":"2/text/0"}]}`,
		`{"events":[{"event_id":"2/text/0","id":""}]}`,
		`{"events":[{"event_id":"2/text/0","id":null}]}`,
		`{"events":[{"event_id":"2/text/0","id":1}]}`,
		`{"events":[{"event_id":"wrong","id":"ok"}]}`,
		`{"events":[{"event_id":"2/text/0","id":"ok"},{"event_id":"2/text/0","id":"ok"}]}`,
		`{"EVENTS":[{"event_id":"2/text/0","id":"ok"}]}`,
		`{"events":[{"EVENT_ID":"2/text/0","id":"ok"}]}`,
		`{"events":[{"event_id":"2/text/0","ID":"ok"}]}`,
		`{"events":[],"events":[{"event_id":"2/text/0","id":"ok"}]}`,
		`{"events":[{"event_id":"wrong","event_id":"2/text/0","id":"ok"}]}`,
		`{"events":[{"event_id":"2/text/0","id":"","i\u0064":"ok"}]}`,
		`{"events":[{"event_id":"2/text/0","id":"ok"}]} {}`,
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
	if len(calls) != failures+3 || !slices.Equal(calls[failures:], []string{"session/a/2/text/0", "session/b/3/text/0", "session/a/4/text/0"}) {
		t.Fatal(calls)
	}
	for _, call := range calls[:failures] {
		if call != calls[failures] {
			t.Fatal(calls)
		}
	}
}

func manyFiles() *pb.SessionEvent {
	files := make([]*pb.AttachmentMeta, 70)
	for i := range files {
		files[i] = attachment("f", "", "data")
	}
	return msg("a", "", user, files...)
}

func TestManyAttachments(t *testing.T) {
	x := ledger(t, manyFiles())
	var sizes []int
	i := 0
	stop := listen(t, func(_ http.ResponseWriter, p packet) bool {
		sizes = append(sizes, len(p.Events))
		for _, v := range p.Events {
			if v.ID != fmt.Sprintf("1/att/%d", i) {
				t.Error(v.ID)
			}
			i++
		}
		if n, err := x.st.MemoryThrough(t.Context()); err != nil || n != 0 {
			t.Error(n, err)
		}
		return true
	})
	_, err := x.page(t.Context())
	stop()
	check(t, err)
	cursor(t, x, 1)
	if !slices.Equal(sizes, []int{64, 6}) {
		t.Fatal(sizes)
	}
}

func TestRejectedRowRetriesWithoutGap(t *testing.T) {
	x := ledger(t, msg("a", "ok", assistant), manyFiles(), msg("b", "later", user))
	statuses := []int{413, 409, 422}
	var calls []string
	stop := listen(t, func(w http.ResponseWriter, p packet) bool {
		id := p.Events[0].ID
		calls = append(calls, id)
		if p.Events[len(p.Events)-1].ID == "2/att/69" && len(statuses) > 0 {
			w.WriteHeader(statuses[0])
			statuses = statuses[1:]
			return false
		}
		return true
	})
	for range 3 {
		if _, err := x.page(t.Context()); err == nil {
			t.Fatal("accepted rejected row")
		}
		cursor(t, x, 1)
	}
	_, err := x.page(t.Context())
	check(t, err)
	stop()
	cursor(t, x, 3)
	want := append([]string{"1/text/0", "2/att/63"}, slices.Repeat([]string{"2/att/0", "2/att/64"}, 3)...)
	if !slices.Equal(calls, append(want, "3/text/0")) {
		t.Fatal(calls)
	}
}

func TestRunBackoff(t *testing.T) {
	x := ledger(t, msg("a", "one", assistant), msg("a", "two", assistant))
	var times []time.Time
	stop := listen(t, func(w http.ResponseWriter, p packet) bool {
		if len(p.Events) != 2 || p.Events[0].ID != "1/text/0" {
			t.Error(p)
		}
		times = append(times, time.Now())
		if len(times) <= 3 {
			w.WriteHeader([]int{403, 429, 500}[len(times)-1])
			return false
		}
		return true
	})
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	wg.Go(func() { x.run(ctx) })
	for ctx.Err() == nil {
		n, err := x.st.MemoryThrough(t.Context())
		check(t, err)
		if n == 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	wg.Wait()
	stop()
	cursor(t, x, 2)
	if len(times) != 4 {
		t.Fatal(times)
	}
	for i, d := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second} {
		if times[i+1].Sub(times[i]) < d {
			t.Fatal(times)
		}
	}
}

func TestOnlyTakenInputsExport(t *testing.T) {
	x := ledger(t)
	check(t, x.st.WriteTx(t.Context(), func(tx *store.Tx) (func(), error) {
		for _, text := range []string{"withdrawn", "queued"} {
			id := uuid.NewString()
			if err := tx.AdmitQueued("a", id, text, nil, nil, "", nil); err != nil {
				return nil, err
			}
			if text == "withdrawn" {
				if _, _, err := tx.WithdrawInput(id, false); err != nil {
					return nil, err
				}
			}
		}
		for _, text := range []string{"refused", "unknown", "taken", "dispatched"} {
			id := uuid.NewString()
			if err := tx.AdmitDispatched("a", id, text, nil, nil, "", nil, 0); err != nil {
				return nil, err
			}
			var err error
			switch text {
			case "refused":
				_, err = tx.RefuseInputByEvent("a", id, 0)
			case "unknown":
				_, _, err = tx.DemoteInputDispatched(id, "timeout")
			case "taken":
				_, err = tx.AppendEvent(&pb.SessionEvent{SessionId: "a", WorkerSeq: 1, TurnId: "t", Payload: &pb.SessionEvent_InputTakenId{InputTakenId: id}})
			}
			if err != nil {
				return nil, err
			}
		}
		return nil, nil
	}))
	var got []event
	stop := listen(t, func(_ http.ResponseWriter, p packet) bool { got = append(got, p.Events...); return true })
	_, err := x.page(t.Context())
	stop()
	check(t, err)
	cursor(t, x, 1)
	if len(got) != 1 || got[0].Text != "taken" || got[0].Role != "user" || got[0].TurnID != "t" {
		t.Fatal(got)
	}
}
