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
			if err := tx.CreateSession(id, q.Cwd, q, pb.Provider_PROVIDER_AGY, ""); err != nil {
				return nil, err
			}
		}
		for i, e := range events {
			if m := e.GetMessage(); m.GetRole() == user && e.ScopeId == "" {
				id := uuid.NewString()
				if err := tx.AdmitDispatched(e.SessionId, id, m.Text, m.Attachments, "", nil, e.Incarnation); err != nil {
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

type packet struct {
	Version      int          `json:"projection_version"`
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
		if p.Version != 2 {
			t.Errorf("projection version %d", p.Version)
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
	if c.Provider != "antigravity" || c.NativeID != "" || c.Host != "h�"+strings.Repeat("界", 84) || c.Profile != "p�"+strings.Repeat("x", 252) {
		t.Fatal(c)
	}
	if ev[0].ID != "3/text/0" || ev[0].Kind != "text" || ev[0].Text != "hi�" || ev[0].Role != "user" || ev[0].TurnID != "" || ev[0].OccurredAt != "1970-01-01T00:00:01.234Z" || ev[3].Role != "assistant" || ev[3].TurnID != "t�"+strings.Repeat("界", 84) {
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
		if len(attempts) < 5 || attempts[0][0].ID != attempts[2][0].ID || attempts[len(attempts)-1][0].ID != "2/text/0" {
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
		`{"events":[{"event_id":"2/text/0","parts":0}]}`,
		`{"events":[{"event_id":"wrong","parts":1}]}`,
		`{"events":[]}`,
		`{"events":[{"event_id":"2/text/0","parts":1},{"event_id":"2/text/0","parts":1}]}`,
		`{"EVENTS":[{"event_id":"2/text/0","parts":1}]}`,
		`{"events":[{"event_id":"wrong","EVENT_ID":"2/text/0","parts":1}]}`,
		`{"events":[{"event_id":"2/text/0","parts":0,"PARTS":1}]}`,
		`{"events":[],"events":[{"event_id":"2/text/0","parts":1}]}`,
		`{"events":[{"event_id":"wrong","event_id":"2/text/0","parts":1}]}`,
		`{"events":[{"event_id":"2/text/0","parts":0,"par\u0074s":1}]}`,
		`{"events":[{"event_id":"2/text/0","parts":1}]} {}`,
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

func TestSecretBeforeChunking(t *testing.T) {
	prefix := strings.Repeat("a", (7<<20)-10) + " "
	suffix := " " + strings.Repeat("b", 512)
	for secret, want := range map[string]string{
		"sk-0123456789abcdef":        "[secret omitted]",
		`"sk-ABCDEFGHIJKLMNO\u0050"`: `"[secret omitted]"`,
	} {
		e := msg("a", prefix+secret+suffix, assistant)
		e.Seq = 1
		items := project(e)
		if len(items) < 2 {
			t.Fatal("expected split")
		}
		var got strings.Builder
		var total float64
		for i, it := range items {
			var v event
			check(t, json.Unmarshal(it.RawMessage, &v))
			n, ok := v.Attributes["secret_omissions"].(float64)
			total += n
			if v.ID != fmt.Sprintf("1/text/%d", i) || ok != (i == 0) {
				t.Errorf("chunk %s: %v", v.ID, v.Attributes)
			}
			got.WriteString(v.Text)
		}
		if got.String() != prefix+want+suffix || total != 1 {
			t.Errorf("incorrect redaction for %q, omissions %v", secret, total)
		}
	}
}

func TestEscapedSecrets(t *testing.T) {
	for raw, want := range map[string]string{
		"-----BEGıN PRIVATE KEY-----opaque-----END PRIVATE KEY-----":            "[secret omitted]",
		"-----BEGİN PRİVATE KEY-----opaque-----END PRİVATE KEY-----":            "[secret omitted]",
		`"-----\u0042EGIN PRIVATE KEY-----","body","-----END PRIVATE KEY-----"`: `"[secret omitted]"`,
		`"1\/\/0ABCDEFGHIJKLMNOP" "\u0061"`:                                     `"[secret omitted]" "\u0061"`,
	} {
		if got, n := redact(raw); got != want || n != 1 {
			t.Errorf("%q => %q (%d)", raw, got, n)
		}
	}
}

func TestPEMRequiresMatchingEnd(t *testing.T) {
	const text = "-----BEGIN PRIVATE KEY-----\nfirst\n-----END PRİVATE KEY-----\nstill secret\n-----END PRIVATE KEY-----\npublic"
	if got, n := redact(text); got != "[secret omitted]\npublic" || n != 1 {
		t.Fatalf("premature PEM termination: %q (%d)", got, n)
	}
}

func TestTruncatedTurnSecret(t *testing.T) {
	e := msg("a", "hello", user)
	e.TurnId = strings.Repeat("a", 235) + " AKIA0123456789ABCDEFXYZ"
	var v event
	check(t, json.Unmarshal(project(e)[0].RawMessage, &v))
	if v.TurnID != "" {
		t.Fatal("truncation manufactured an aws key")
	}
}

func TestSecretPolicyAndFields(t *testing.T) {
	const key = "0123456789abcdef"
	secrets := []string{
		"sk-" + key, "sk_live_" + key, "rk_live_" + key,
		"ghp_" + key, "gho_" + key, "ghu_" + key, "ghs_" + key, "ghr_" + key,
		"github_pat_" + key, "glpat-" + key,
		"xoxb-" + key, "xoxa-" + key, "xoxp-" + key, "xoxr-" + key, "xoxs-" + key,
		"AIza____" + key, "ya29." + key, "1//0" + key, "eyJ01234.01234567." + key,
		"AKIA0123456789ABCDEF", "ASIA0123456789ABCDEF", "jmem_" + key,
		"-----BEGIN RSA PRIVATE KEY-----\nopaque\n-----end rsa private key-----",
		"-----BEGIN PRIVATE KEY-----\r\nProc-Type: secret\r\nDEK-Info: secret\r\n\r\n" + key + "\r\nAA==",
	}
	const plain = "sk-short ask-0123456789abcdef -eyJ01234.01234567.0123456789abcdef"
	e := msg("a", strings.Join(secrets, "\n")+"\n"+plain, user,
		&pb.AttachmentMeta{Filename: "f", Sha256: "\t", SizeBytes: -2},
		&pb.AttachmentMeta{Sha256: "a\x00" + strings.Repeat("b", 300)})
	e.TurnId = strings.Repeat("x", 245) + " " + secrets[0]
	items := project(e)
	var ev [3]event
	for i, it := range items {
		check(t, json.Unmarshal(it.RawMessage, &ev[i]))
		if ev[i].TurnID != "" {
			t.Error("secret turn id retained")
		}
	}
	if ev[0].Text != strings.Repeat("[secret omitted]\n", len(secrets))+plain || ev[0].Attributes["secret_omissions"] != float64(len(secrets)) {
		t.Error(ev[0])
	}
	if _, ok := ev[1].Attributes["sha256"]; ok || ev[1].Attributes["byte_size"] != float64(0) || ev[1].Text != "f (application/octet-stream, 0B)" || ev[2].Attributes["sha256"] != "a�"+strings.Repeat("b", 252) {
		t.Fatal(ev[1:])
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

func TestIsolateRejectedRow(t *testing.T) {
	for _, status := range []int{422, 409, 413} {
		x := ledger(t, msg("a", "ok", user), msg("a", "skip", pb.MessageRole_MESSAGE_ROLE_THOUGHT),
			msg("a", "bad", user, attachment("file", "", "")), msg("a", "later", assistant), msg("b", "last", user))
		var calls []string
		stop := listen(t, func(w http.ResponseWriter, p packet) bool {
			v := p.Events[0]
			calls = append(calls, v.ID)
			if v.Kind == "gap" {
				if len(p.Events) != 1 || p.Stream != "session/a" || v.Role != "host" || v.Text != "" || len(v.Attributes) != 1 || v.Attributes["reason"] != "unreadable" {
					t.Error(p)
				}
				if n, err := x.st.MemoryThrough(t.Context()); err != nil || n != 2 {
					t.Error(n, err)
				}
			}
			for _, e := range p.Events {
				if e.ID == "3/att/0" {
					http.Error(w, strings.Repeat("x", 1200), status)
					return false
				}
			}
			return true
		})
		_, err := x.page(t.Context())
		stop()
		check(t, err)
		cursor(t, x, 5)
		if !slices.Equal(calls, []string{"1/text/0", "1/text/0", "3/text/0", "3/gap", "4/text/0", "5/text/0"}) {
			t.Fatal(status, calls)
		}
		db, err := sql.Open("sqlite", "hub.sqlite")
		check(t, err)
		var body string
		var code int
		check(t, db.QueryRow("SELECT status,body FROM memory_export_quarantine WHERE seq=3").Scan(&code, &body))
		check(t, db.Close())
		row, err := x.st.Read(t.Context()).QuarantinedMemory(3)
		check(t, err)
		if row.SessionId != "a" || code != status || body != strings.Repeat("x", 1024) {
			t.Fatal(row.SessionId, code, len(body))
		}
	}
}

func TestSplitRejectionAndGapReceipt(t *testing.T) {
	for _, reject := range []string{"1/att/0", "1/att/64"} {
		x := ledger(t, manyFiles(), msg("b", "later", user))
		var calls []string
		gaps := 0
		stop := listen(t, func(w http.ResponseWriter, p packet) bool {
			id := p.Events[0].ID
			calls = append(calls, id)
			switch id {
			case reject:
				w.WriteHeader(413)
				return false
			case "1/gap":
				gaps++
				if gaps == 1 {
					w.WriteHeader(422)
					return false
				}
				if gaps == 2 {
					_, _ = fmt.Fprint(w, `{"events":[]}`)
					return false
				}
			}
			return true
		})
		for range 2 {
			if _, err := x.page(t.Context()); err == nil {
				t.Fatal("accepted failed gap")
			}
			cursor(t, x, 0)
		}
		_, err := x.page(t.Context())
		stop()
		check(t, err)
		cursor(t, x, 2)
		attempt := []string{"1/att/0", "1/gap"}
		if reject == "1/att/64" {
			attempt = []string{"1/att/0", "1/att/64", "1/gap"}
		}
		if !slices.Equal(calls, append(slices.Repeat(attempt, 3), "2/text/0")) {
			t.Fatal(calls)
		}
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

func TestReplay(t *testing.T) {
	x := ledger(t, manyFiles(), msg("b", "later", user))
	ctx := t.Context()
	check(t, x.st.QuarantineMemory(ctx, 1, 422, "bad"))
	check(t, x.st.AdvanceMemory(ctx, 2))
	var calls []string
	stop := listen(t, func(w http.ResponseWriter, p packet) bool {
		calls = append(calls, p.Events[0].ID)
		if len(calls) == 2 {
			w.WriteHeader(409)
			return false
		}
		return true
	})
	replay := func(seq int64) error { return Replay(ctx, x.st, x.transport, seq) }
	if replay(2) == nil || replay(1) == nil {
		t.Fatal("accepted nonquarantined or rejected replay")
	}
	check(t, replay(1))
	if replay(1) == nil {
		t.Fatal("replayed cleared quarantine")
	}
	stop()
	cursor(t, x, 2)
	if !slices.Equal(calls, []string{"1/att/0", "1/att/64", "1/att/0", "1/att/64"}) {
		t.Fatal(calls)
	}
}

func TestSecretBoundaries(t *testing.T) {
	const key = "0123456789abcdef"
	const jwt = "eyJ01234.sk-" + key + "." + key
	const plain = "界sk-" + key + " AKIA0123456789ABCDEF界 x1//0" + key + " "
	text, n := redact(plain + "-" + jwt + " 界1//0" + key + " 界" + jwt)
	if text != plain+"-eyJ01234.[secret omitted]."+key+" 界[secret omitted] 界[secret omitted]" || n != 3 {
		t.Fatal(text, n)
	}
}

func TestQuarantineGapDropsUnsafeFields(t *testing.T) {
	if got := occurredAt(&pb.SessionEvent{TsUnixMs: 253402300800000}); got != "" {
		t.Fatalf("expected year-10000 timestamp omitted, got %q", got)
	}
	e := msg("a", "conflict", user)
	e.TsUnixMs = 253402300800000
	x := ledger(t, e)
	var gap packet
	stop := listen(t, func(w http.ResponseWriter, p packet) bool {
		if p.Events[0].Kind == "gap" {
			gap = p
			return true
		}
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":{"code":"source_conflict"}}`))
		return false
	})
	defer stop()
	_, err := x.page(t.Context())
	check(t, err)
	cursor(t, x, 1)
	if gap.Conversation.NativeID != "" || gap.Events[0].OccurredAt != "" {
		t.Fatalf("gap leaked rejected fields: %+v", gap)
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
			if err := tx.AdmitDispatched("a", id, text, nil, "", nil, 0); err != nil {
				return nil, err
			}
			var err error
			switch text {
			case "refused":
				_, err = tx.RefuseInputByEvent("a", id, 0)
			case "unknown":
				_, err = tx.DemoteInputDispatched(id)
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
