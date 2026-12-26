package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

func ok(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func equal[T comparable](t *testing.T, got, want T) {
	t.Helper()
	if got != want {
		t.Fatalf("got %v, want %v", got, want)
	}
}
func database(t *testing.T, path string) *Store {
	t.Helper()
	db, err := Open(path)
	ok(t, err)
	t.Cleanup(func() { ok(t, db.Close()) })
	return db
}
func write(t *testing.T, s *Store, f func(*Tx)) {
	t.Helper()
	ok(t, s.WriteTx(t.Context(), func(tx *Tx) error { f(tx); return nil }))
}

const seed = `INSERT INTO sessions(id,host_id,provider,profile_key,cwd,lifecycle,created_ms,updated_ms) VALUES('a','h','codex','p','/','active',1,1),('b','h','codex','p','/','active',2,2)`

func TestFileURI(t *testing.T) {
	dir, cwd := t.TempDir(), t.TempDir()
	path := filepath.Join(dir, "hub.sqlite")
	s := database(t, path)
	write(t, s, func(tx *Tx) { tx.exec(seed) })
	ok(t, s.Close())
	ok(t, os.Chmod(cwd, 0500))
	t.Cleanup(func() { ok(t, os.Chmod(cwd, 0700)) })
	t.Chdir(cwd)
	for _, uri := range []string{"file:" + path + "?mode=rw", "file://localhost" + path + "?cache=private&mode=rwc"} {
		write(t, database(t, uri), func(tx *Tx) {
			other, err := sql.Open("sqlite", "file:"+path)
			ok(t, err)
			defer func() { ok(t, other.Close()) }()
			_, err = other.ExecContext(t.Context(), "BEGIN IMMEDIATE")
			if e, ok := errors.AsType[*sqlite.Error](err); !ok || e.Code() != sqlite3.SQLITE_BUSY {
				t.Fatalf("%s: second writer before first SQL: want SQLITE_BUSY, got %v", uri, err)
			}
			equal(t, scalar[int](tx, "PRAGMA foreign_keys"), 1)
			equal(t, scalar[int](tx, "PRAGMA busy_timeout"), 5000)
			equal(t, scalar[string](tx, "PRAGMA journal_mode"), "wal")
			equal(t, scalar[int](tx, "SELECT count(*) FROM sessions"), 2)
		})
	}
	for _, target := range []string{"/missing.sqlite?mode=rw", "/absent/hub.sqlite?mode=rwc"} {
		_, err := Open("file:" + dir + target)
		if e, ok := errors.AsType[*sqlite.Error](err); !ok || e.Code() != sqlite3.SQLITE_CANTOPEN {
			t.Fatalf("%s: want SQLITE_CANTOPEN, got %v", target, err)
		}
	}
	for _, path := range []string{"file:", dir + "/absent", dir + "/missing.sqlite"} {
		_, err := os.Stat(path)
		equal(t, errors.Is(err, os.ErrNotExist), true)
	}
}

func TestMemoryURI(t *testing.T) {
	const sharedURI = "file:/shared?mode=memory&cache=shared"
	a, b := database(t, sharedURI), database(t, sharedURI)
	write(t, a, func(tx *Tx) { tx.exec(seed) })
	write(t, b, func(tx *Tx) { equal(t, scalar[int](tx, "SELECT count(*) FROM sessions"), 2) })
	for _, uri := range []string{":memory:", "file::memory:", "file:/mem?mode=memory"} {
		for range 2 {
			write(t, database(t, uri), func(tx *Tx) {
				equal(t, scalar[int](tx, "PRAGMA user_version"), 8)
				equal(t, scalar[string](tx, "PRAGMA journal_mode"), "memory")
				tx.exec(seed)
			})
		}
	}
}

func TestInvalidURI(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, uri := range []string{
		"", ":memory:?mode=rw", "file:rel.sqlite", "file:rel.sqlite?mode=memory", "file://other/tmp/x.sqlite?mode=memory",
		"file://user@localhost/tmp/x.sqlite?mode=rw", "file:/tmp/x.sqlite#frag", "file:/tmp/x.sqlite?mode=ro",
		"file:/tmp/x.sqlite?mode=rw&_fk=0", "file:/tmp/x.sqlite?_pragma=foreign_keys(0)",
		"file:/tmp/x.sqlite?mode=rw&mode=memory", "file:/tmp/x.sqlite?mode=rw&mode%00=memory",
		"file:/tmp/x.sqlite%00.backup?mode=rw", "file:/tmp/x.sqlite%0a?mode=rw", "file:/tmp/x\x7f",
		"file:/", "file:/tmp/x?cache=shared&cache=private", "file:/tmp/x?mode=rw%00", "file:/tmp/x?cache=bad",
		"file:/tmp/x?mode=rw;cache=shared", "file:/tmp/x?mode=%xx", "file:/tmp/x\x00",
	} {
		if _, err := Open(uri); !errors.Is(err, ErrInvalid) {
			t.Errorf("Open(%q): %v", uri, err)
		}
	}
}

func TestMigrateLiteralFilePath(t *testing.T) {
	t.Chdir(t.TempDir())
	equal(t, errors.Is(MigrateV8("", false), ErrInvalid), true)
	const path = "file:sub/v7.sqlite"
	ok(t, os.Mkdir("file:sub", 0700))
	ok(t, os.Rename(legacy(t, 7, ""), path))
	ok(t, MigrateV8(path, false))
	abs, err := filepath.Abs(path)
	ok(t, err)
	write(t, database(t, abs), func(tx *Tx) { equal(t, tx.Session("root").Cwd, "/work") })
}

func TestSchemaAndIndexes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub")
	s := database(t, path)
	write(t, s, func(tx *Tx) {
		equal(t, scalar[int](tx, "PRAGMA user_version"), 8)
		equal(t, scalar[int](tx, "PRAGMA foreign_keys"), 1)
		equal(t, scalar[string](tx, "PRAGMA journal_mode"), "wal")
		equal(t, scalar[int](tx, "SELECT count(*) FROM sqlite_schema WHERE type IN ('trigger','view')"), 0)
		equal(t, scalar[int](tx, "SELECT count(*) FROM pragma_table_list WHERE schema='main' AND name NOT LIKE 'sqlite_%' AND strict AND wr=(name IN ('sessions','turns','submissions','pending_interactions'))"), 6)
		equal(t, scalar[int](tx, "SELECT count(*) FROM sqlite_schema WHERE type='index' AND sql IS NOT NULL"), 3)
		equal(t, scalar[int](tx, "SELECT count(*) FROM pragma_table_info('turns') WHERE name='answer_after_seq' AND dflt_value IS NULL"), 1)
		tx.exec(seed)
		tx.exec("UPDATE sessions SET native_id='n',lifecycle='closing' WHERE id='a'")
		tx.exec("INSERT INTO turns(session_id,turn_id,answer_after_seq) VALUES('a','t',0)")
		for _, q := range []string{
			"UPDATE sessions SET native_id='n' WHERE id='b'",
			"UPDATE sessions SET ack_seq=2 WHERE id='a'",
			"UPDATE sessions SET lifecycle='starting'",
			"UPDATE sessions SET manual_title=''",
			"UPDATE sessions SET native_id=''",
			"INSERT INTO submissions VALUES('i','b',0,'t',NULL,NULL,'',NULL)",
			"INSERT INTO submissions VALUES('i','a',0,'t','no',NULL,'',NULL)",
			"INSERT INTO submissions VALUES('i','a',0,NULL,NULL,NULL,'',NULL)",
			"INSERT INTO submissions VALUES('i','a',0,'t',NULL,X'','',NULL)",
			"INSERT INTO turns(session_id,turn_id) VALUES('a','x')",
			"INSERT INTO turns(session_id,turn_id,answer_after_seq) VALUES('a','',1)",
			"INSERT INTO events VALUES(1,'a',0,0,'message',X'')",
			"INSERT INTO events VALUES(1,'a',0,1,'usage_updated',X'')",
			"INSERT INTO pending_interactions VALUES('a','q',1,42)",
			"INSERT INTO memory_export VALUES(2,0)",
		} {
			if _, err := tx.Exec(q); err == nil {
				t.Error("accepted", q)
			}
		}
		for q, index := range map[string]string{
			"SELECT max(worker_seq) FROM events WHERE session_id='a' AND run=0":                                                   "COVERING INDEX uq_events_worker_seq",
			"SELECT min(run) FROM events WHERE session_id='a' AND run>0":                                                          "COVERING INDEX uq_events_worker_seq",
			"SELECT seq,kind,body_blob FROM events WHERE session_id='a' AND seq>0 ORDER BY seq":                                   "idx_events_session",
			"SELECT min(opening_seq) FILTER(WHERE is_blocking=1),min(opening_seq) FROM pending_interactions WHERE session_id='a'": "PRIMARY KEY",
		} {
			var plan string
			tx.each("EXPLAIN QUERY PLAN "+q, nil, func(r *sql.Rows) { var a, b, c int; var d string; ok(t, r.Scan(&a, &b, &c, &d)); plan += d })
			if !strings.Contains(plan, index) || strings.Contains(plan, "TEMP") {
				t.Error(q, plan)
			}
		}
	})
	err := s.WriteTx(t.Context(), func(tx *Tx) error {
		_, err := tx.Exec("UPDATE sessions SET launch_submission_id='unknown' WHERE id='a'")
		ok(t, err)
		return nil
	})
	if err == nil {
		t.Fatal("deferred fk not checked at commit")
	}
	ok(t, s.Close())
	s = database(t, path)
	n, err := s.MemoryThrough(t.Context())
	ok(t, err)
	equal(t, n, int64(0))
	_, err = s.db.Exec("ALTER TABLE sessions DROP COLUMN auto_title")
	ok(t, err)
	ok(t, s.Close())
	if MigrateV8(path, false) == nil {
		t.Fatal("accepted incomplete v8 schema")
	}
}

func TestReadTxSnapshot(t *testing.T) {
	s := database(t, filepath.Join(t.TempDir(), "hub"))
	write(t, s, func(tx *Tx) { tx.exec(seed) })
	ok(t, s.ReadTx(t.Context(), func(tx *Tx) error {
		equal(t, tx.Session("a").Title, "")
		write(t, s, func(w *Tx) { w.Rename("a", "first") })
		equal(t, tx.Session("a").Title, "")
		return nil
	}))
	write(t, s, func(tx *Tx) { equal(t, tx.Session("a").Title, "first") })
}

// Real SQLite files with the source columns consumed by the cold converter.
// Deliberately leave committed frames in a WAL by exiting without close.
func TestColdSource(t *testing.T) {
	path := os.Getenv("SKID_TEST_COLD_FILE")
	if path == "" {
		return
	}
	db, err := sql.Open("sqlite", path)
	ok(t, err)
	_, err = db.Exec("PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0; UPDATE sessions SET auto_title='committed in WAL' WHERE id='root'")
	ok(t, err)
	os.Exit(0)
}

func legacy(t *testing.T, v int, extra string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "old #db")
	db, err := sql.Open("sqlite", path)
	ok(t, err)
	refusal := ""
	if v == 7 {
		refusal = ",refusal_reason TEXT NOT NULL DEFAULT ''"
	}
	_, err = db.Exec(`CREATE TABLE sessions(id TEXT PRIMARY KEY,parent_id TEXT,client_launch_key TEXT DEFAULT '',host_id TEXT DEFAULT 'h',
 provider TEXT DEFAULT 'codex',profile_key TEXT DEFAULT 'p',native_id TEXT DEFAULT '',cwd TEXT DEFAULT '/',worktree_path TEXT DEFAULT '',
 lifecycle TEXT DEFAULT 'ended',active_turn TEXT DEFAULT '',model TEXT DEFAULT 'base',effort TEXT DEFAULT '',auto_title TEXT DEFAULT '',
 manual_title TEXT DEFAULT '',context_used INTEGER DEFAULT 0,context_size INTEGER DEFAULT 0,attention_seq INTEGER DEFAULT 7,
 ack_seq INTEGER DEFAULT 8,created_at_ms INTEGER DEFAULT 1,updated_at_ms INTEGER DEFAULT 2,end_reason TEXT DEFAULT '') STRICT;
 CREATE TABLE inputs(input_id TEXT PRIMARY KEY,session_id TEXT DEFAULT 'root',state TEXT,incarnation INTEGER,
 text TEXT DEFAULT 'prompt',attachments_json TEXT DEFAULT '[{"filename":"file","sizeBytes":"3"}]',attachments_blob BLOB,
 model TEXT DEFAULT 'm',effort TEXT` + refusal + `) STRICT;
 CREATE TABLE events(seq INTEGER PRIMARY KEY AUTOINCREMENT,session_id TEXT DEFAULT 'root',worker_seq INTEGER,
 turn_id TEXT DEFAULT '',kind TEXT,event_json TEXT,ts_ms INTEGER DEFAULT 111) STRICT;
 CREATE TABLE pending_interactions(session_id TEXT,provider_request_id TEXT,is_blocking INTEGER) STRICT;
 CREATE TABLE memory_export(id INTEGER PRIMARY KEY,through_seq INTEGER) STRICT;
 INSERT INTO memory_export VALUES(1,52);
 INSERT INTO sessions(id,parent_id,client_launch_key,lifecycle,active_turn) VALUES('child','root',NULL,'starting','');
 INSERT INTO sessions(id,worktree_path,native_id,end_reason,active_turn) VALUES('root','/work','native','exit2','stale');
 INSERT INTO sessions(id,client_launch_key,lifecycle,active_turn) VALUES('bot','key','active','live');
 INSERT INTO inputs(input_id,state,incarnation) VALUES('u','taken',0),('steer','taken',0),('reuse','taken',0),
 ('delay','taken',11),('fail','taken',11),('unfinished','taken',11),('ref','refused',0),('withdraw','withdrawn',NULL),
 ('uncertain','unknown',0),('inflight','dispatched',11);
 INSERT INTO events(seq,worker_seq,turn_id,kind,event_json) VALUES
 (1,1,'same:id','turn_lifecycle','{"turnLifecycle":{"started":true}}'),
 (2,2,'same:id','message','{"message":{"role":"MESSAGE_ROLE_USER","inputId":"u"}}'),
 (3,3,'same:id','message','{"message":{"role":"MESSAGE_ROLE_ASSISTANT","text":"discarded"}}'),
 (4,4,'same:id','message','{"message":{"role":"MESSAGE_ROLE_USER","inputId":"steer"}}'),
 (5,5,'same:id','message','{"seq":"77","workerSeq":"99","turnId":"wrong","sessionId":"wrong","tsUnixMs":"0","message":{"role":"MESSAGE_ROLE_ASSISTANT","text":"steered"}}'),
 (6,6,'same:id','turn_lifecycle','{"turnLifecycle":{"took":["u","steer"]}}'),
 (7,7,'same:id','message','{"message":{"role":"MESSAGE_ROLE_USER","inputId":"reuse"}}'),
 (8,8,'same:id','message','{"message":{"role":"MESSAGE_ROLE_ASSISTANT","text":"new"}}'),
 (9,9,'same:id','turn_lifecycle','{"turnLifecycle":{}}'),
 (10,10,'','native_id_bound','{"nativeIdBound":{"nativeId":"native"}}'),
 (11,11,'','session_exited','{"sessionExited":{"reason":"exit1"}}'),
 (12,12,'same:id','message','{"message":{"role":"MESSAGE_ROLE_ASSISTANT","text":"late"}}'),
 (13,13,'same:id','turn_lifecycle','{"turnLifecycle":{}}'),
 (14,14,'same:id','message','{"message":{"role":"MESSAGE_ROLE_USER","inputId":"delay"}}'),
 (15,15,'fail','error','{"error":{"code":"REFUSAL_CODE_WRITER_IN_USE","message":"failure"}}'),
 (16,16,'fail','message','{"message":{"role":"MESSAGE_ROLE_USER","inputId":"fail"}}'),
 (17,17,'fail','turn_lifecycle','{"turnLifecycle":{}}'),
 (18,18,'same:id','message','{"message":{"role":"MESSAGE_ROLE_USER","inputId":"unfinished"}}'),
 (19,19,'','message','{"message":{"role":"MESSAGE_ROLE_SYSTEM","partial":true}}'),
 (20,20,'','message','{"message":{"role":"MESSAGE_ROLE_CHILD_REPORT"}}'),
 (21,21,'','tool_call','{"toolCall":{"detailJson":"{}","status":"TOOL_CALL_STATUS_PENDING"}}'),
 (22,22,'','interaction_resolved','{"interactionResolved":{"disposition":"INTERACTION_DISPOSITION_PENDING"}}'),
 (23,23,'','title_updated','{"titleUpdated":{"manualTitled":true}}'),
 (24,24,'','session_exited','{"sessionExited":{"reason":"exit2"}}'),
 (25,25,'','message','{"scopeId":"s","message":{"text":"drop"}}'),
 (26,26,'','scope_lifecycle','{}'),(27,27,'','usage_updated','{}'),(28,28,'','worktree_bound','{}');
 INSERT INTO events(seq,session_id,worker_seq,turn_id,kind,event_json) VALUES
 (29,'bot',1,'live','interaction_opened','{"interactionOpened":{"providerRequestId":"q","isBlocking":true,"sessionId":"bot","createdAtUnixMs":"123","question":{}}}');
 INSERT INTO pending_interactions VALUES('bot','q',1);
 PRAGMA user_version=` + fmt.Sprint(v) + ";" + extra)
	ok(t, err)
	if v == 7 {
		_, err = db.Exec(`ALTER TABLE sessions ADD COLUMN create_worktree INTEGER DEFAULT 0;
  UPDATE inputs SET incarnation=NULL,refusal_reason='declined' WHERE state='refused';
  UPDATE inputs SET refusal_reason='uncertain reason' WHERE state='unknown';`)
		ok(t, err)
	}
	_, err = db.Exec("UPDATE sessions SET profile_key=? WHERE id='root'", strings.Repeat("p", 500))
	ok(t, err)
	ok(t, db.Close())
	return path
}

func TestMigrateV8(t *testing.T) {
	for _, v := range []int{6, 7} {
		t.Run(fmt.Sprint(v), func(t *testing.T) {
			path := legacy(t, v, "")
			if s, err := Open(path); err == nil {
				_ = s.Close()
				t.Fatal("runtime accepted old database")
			}
			cmd := exec.Command(os.Args[0], "-test.run=^TestColdSource$")
			cmd.Env = append(os.Environ(), "SKID_TEST_COLD_FILE="+path)
			if b, err := cmd.CombinedOutput(); err != nil {
				t.Fatal(err, string(b))
			}
			if stat, err := os.Stat(path + "-wal"); err != nil || stat.Size() == 0 {
				t.Fatal("missing WAL", err)
			}
			ok(t, MigrateV8(path, false))
			for _, ext := range []string{"-wal", "-shm"} {
				if _, err := os.Stat(path + ext); !errors.Is(err, os.ErrNotExist) {
					t.Fatal(ext, err)
				}
			}
			before, err := os.Stat(path)
			ok(t, err)
			ok(t, MigrateV8(path, false))
			after, err := os.Stat(path)
			ok(t, err)
			if !os.SameFile(before, after) {
				t.Fatal("rewrote v8")
			}
			s := database(t, path)
			write(t, s, func(tx *Tx) {
				root := tx.Session("root")
				equal(t, root.Cwd, "/work")
				equal(t, root.ProfileKey, strings.Repeat("p", 500))
				equal(t, root.Title, "committed in WAL")
				equal(t, root.NativeId, "native")
				equal(t, root.AckSeq, int64(7))
				equal(t, root.ActiveTurnId, "")
				equal(t, tx.Session("child").Lifecycle, Active)
				equal(t, scalar[int](tx, "SELECT count(launch_submission_id) FROM sessions"), 0)
				equal(t, scalar[int](tx, "SELECT count(launch_key) FROM sessions"), 1)
				equal(t, scalar[int](tx, "SELECT count(*) FROM pragma_foreign_key_check"), 0)
				equal(t, scalar[int](tx, "SELECT count(*) FROM events"), 25)
				equal(t, tx.Session("bot").ActiveTurnId, "mig:29:live")
				equal(t, tx.Session("bot").Waiting, true)
				equal(t, tx.Opening("bot", "q"), int64(29))
				equal(t, tx.submission("u").turn, "mig:1:same:id")
				equal(t, tx.submission("steer").turn, "mig:1:same:id")
				equal(t, tx.submission("reuse").turn, "mig:7:same:id")
				equal(t, tx.submission("delay").turn, "mig:12:same:id")
				equal(t, tx.submission("delay").run, int64(11))
				for id, want := range map[string]string{"u": "steered", "steer": "steered", "delay": "late", "reuse": "new", "fail": "failure", "unfinished": "exit2", "uncertain": "exit1", "inflight": "exit2", "withdraw": "withdrawn before v8"} {
					o := tx.Outcome(id, "", false)
					if o.Answer != want {
						t.Fatalf("%s got %v want %q", id, o, want)
					}
				}
				equal(t, tx.Outcome("fail", "", false).TurnOutcome, pb.TurnOutcome_TURN_OUTCOME_FAILED)
				equal(t, tx.Outcome("uncertain", "", false).SubmissionState, pb.SubmissionState_SUBMISSION_STATE_UNCONFIRMED)
				equal(t, tx.Outcome("ref", "", false).Answer, map[int]string{6: "", 7: "declined"}[v])
				equal(t, tx.Outcome("ref", "", false).SubmissionState, pb.SubmissionState_SUBMISSION_STATE_REFUSED)
				equal(t, tx.submission("ref").run, int64(0))
				for _, id := range []string{"ref", "uncertain", "inflight"} {
					m := new(pb.MessageEvent)
					ok(t, proto.Unmarshal(scalar[[]byte](tx, "SELECT prompt_blob FROM submissions WHERE id=?", id), m))
					equal(t, m.Text, "prompt")
					equal(t, len(m.Attachments), 1)
					equal(t, m.Attachments[0].Filename, "file")
					equal(t, m.Attachments[0].SizeBytes, int64(3))
				}
				raw := new(pb.SessionEvent)
				ok(t, proto.Unmarshal(scalar[[]byte](tx, "SELECT body_blob FROM events WHERE seq=5"), raw))
				equal(t, raw.Seq, int64(0))
				e := tx.Event(5)
				equal(t, e.Seq, int64(5))
				equal(t, e.TurnId, "same:id")
				equal(t, e.WorkerSeq, int64(5))
				equal(t, e.SessionId, "root")
				equal(t, e.TsUnixMs, int64(111))
				equal(t, tx.Event(10).GetNativeIdBound().NativeId, "native")
				equal(t, tx.Event(15).GetError().Code, pb.RefusalCode(2))
				equal(t, tx.Event(19).GetMessage().Role, pb.MessageRole(4))
				equal(t, tx.Event(20).GetMessage().Role, pb.MessageRole(5))
				equal(t, tx.Event(21).GetToolCall().Status, pb.ToolCallStatus(1))
				equal(t, tx.Event(22).GetInteractionResolved().Disposition, pb.InteractionDisposition(1))
				unknown := func(m proto.Message, want []byte) {
					t.Helper()
					if got := m.ProtoReflect().GetUnknown(); !slices.Equal(got, want) {
						t.Fatalf("%T unknown=%x want=%x", m, got, want)
					}
				}
				str := func(n protowire.Number, s string) []byte {
					return protowire.AppendString(protowire.AppendTag(nil, n, 2), s)
				}
				unknown(tx.Event(6).GetTurnLifecycle(), append(str(3, "u"), str(3, "steer")...))
				unknown(tx.Event(19).GetMessage(), []byte{24, 1})
				unknown(tx.Event(21).GetToolCall(), str(4, "{}"))
				unknown(tx.Event(23).GetTitleUpdated(), []byte{16, 1})
				unknown(tx.Event(29).GetInteractionOpened(), append(str(1, "bot"), 32, 123))
				equal(t, scalar[int](tx, "SELECT through_seq FROM memory_export"), 52)
				c := tx.Local(&pb.SessionEvent{SessionId: "bot", Payload: &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{}}})
				equal(t, c.Events[0].Seq, int64(53))
			})
		})
	}
}

func TestMigrationGuards(t *testing.T) {
	for _, version := range []int{6, 7} {
		for _, state := range []string{"queued", "withdrawn", "refused", "dispatched", "unknown"} {
			t.Run(fmt.Sprintf("v%d/%s", version, state), func(t *testing.T) {
				blob := "X'01'"
				if state == "queued" {
					blob = "X''"
				}
				path := legacy(t, version, "INSERT INTO inputs(input_id,state,attachments_blob) VALUES('risk','"+state+"',"+blob+");DROP TABLE memory_export;INSERT INTO events(seq,kind,event_json) VALUES(100,'usage_updated','{}')")
				if err := MigrateV8(path, false); err == nil || !strings.Contains(err.Error(), "--discard-queued") {
					t.Fatal(err)
				}
				ok(t, MigrateV8(path, true))
				s := database(t, path)
				write(t, s, func(tx *Tx) {
					equal(t, scalar[int](tx, "SELECT through_seq FROM memory_export"), 0)
					equal(t, scalar[int](tx, "SELECT seq FROM sqlite_sequence WHERE name='events'"), 100)
					equal(t, tx.submission("risk").run, int64(0))
					if state == "queued" {
						equal(t, *tx.submission("risk").refusal, "queued before v8")
					}
				})
			})
		}
	}
	path := legacy(t, 6, "UPDATE sessions SET parent_id='missing' WHERE id='root'")
	if MigrateV8(path, false) == nil {
		t.Fatal("accepted orphan")
	}
	db, err := sql.Open("sqlite", path)
	ok(t, err)
	defer func() { _ = db.Close() }()
	var version int
	ok(t, db.QueryRow("PRAGMA user_version").Scan(&version))
	equal(t, version, 6)
}

func TestHistoryByteBudget(t *testing.T) {
	s := database(t, filepath.Join(t.TempDir(), "history"))
	write(t, s, func(tx *Tx) {
		tx.exec(seed)
		for j, size := range []int{18, 18, 36} {
			e := &pb.SessionEvent{SessionId: "a", Seq: 999, Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Text: strings.Repeat("x", size<<20)}}}
			tx.exec("INSERT INTO events VALUES(?, 'a',0,NULL,'message',?)", j+1, must(proto.Marshal(e)))
		}
	})
	ok(t, s.ReadTx(context.Background(), func(tx *Tx) error {
		for _, tc := range []struct {
			after, before, want int64
			more                bool
		}{{0, 0, 1, true}, {1, 0, 2, true}, {2, 0, 3, false}, {0, 4, 3, true}, {0, 3, 2, true}, {0, 2, 1, false}} {
			events, more := tx.ListEvents("a", tc.after, tc.before, 128)
			equal(t, len(events), 1)
			equal(t, events[0].Seq, tc.want)
			equal(t, more, tc.more)
		}
		return nil
	}))
}

func TestMigrationExitEvidence(t *testing.T) {
	for _, v := range []int{6, 7} {
		t.Run(fmt.Sprintf("v%d", v), func(t *testing.T) {
			path := legacy(t, v, `INSERT INTO sessions(id,client_launch_key,lifecycle,end_reason) VALUES
   ('long',NULL,'failed','placeholder'),('missing',NULL,'failed','absent'),
   ('woken',NULL,'failed','repeated'),('wrong',NULL,'failed','expected');
   INSERT INTO events(seq,session_id,worker_seq,kind,event_json) VALUES
   (30,'woken',1,'session_exited','{"sessionExited":{"reason":"repeated"}}'),
   (31,'woken',2,'message','{"message":{"role":"MESSAGE_ROLE_ASSISTANT","text":"new run"}}'),
   (32,'wrong',1,'session_exited','{"sessionExited":{"reason":"different"}}');`)
			db, err := sql.Open("sqlite", path)
			ok(t, err)
			prefix := strings.Repeat("é", 256)
			full := prefix + " and the rest of the diagnostic"
			_, err = db.Exec("UPDATE sessions SET end_reason=? WHERE id='long'", prefix)
			ok(t, err)
			_, err = db.Exec(`INSERT INTO events(seq,session_id,worker_seq,kind,event_json)
    VALUES(33,'long',1,'session_exited',json_object('sessionExited',json_object('reason',?)))`, full)
			ok(t, err)
			ok(t, db.Close())
			ok(t, MigrateV8(path, false))
			s := database(t, path)
			ok(t, s.ReadTx(t.Context(), func(tx *Tx) error {
				for _, tc := range []struct {
					id, reason string
					count      int
					run        int64
				}{
					{"long", full, 1, 0}, {"missing", "absent", 1, 0}, {"woken", "repeated", 3, 30}, {"wrong", "expected", 2, 32},
				} {
					events, _ := tx.ListEvents(tc.id, 0, 0, 10)
					if len(events) != tc.count {
						t.Errorf("%s: %d rows, want %d", tc.id, len(events), tc.count)
						continue
					}
					last := events[len(events)-1]
					equal(t, last.Run, tc.run)
					equal(t, last.GetSessionExited().GetReason(), tc.reason)
					equal(t, last.GetSessionExited().Ok, false)
					equal(t, tx.CurrentRun(tc.id), last.Seq)
					if tc.id == "long" {
						equal(t, last.Seq, int64(33))
						equal(t, last.WorkerSeq, int64(1))
					} else {
						equal(t, last.WorkerSeq, int64(0))
						if last.Seq <= 52 {
							t.Errorf("%s: synthetic exit reused old sequence", tc.id)
						}
					}
				}
				return nil
			}))
		})
	}
}

func TestUnscopedEventsLeaveActiveAnswerIntact(t *testing.T) {
	s := database(t, ":memory:")
	write(t, s, func(tx *Tx) {
		tx.exec(seed)
		tx.Admit(tx.Session("a"), &pb.SubmitRequest{SubmissionId: "input"}, &pb.MessageEvent{Text: "question"})
		tx.Report("h", []*pb.SessionEvent{
			{SessionId: "a", WorkerSeq: 1, TurnId: "t", Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{Started: true}}},
			{SessionId: "a", WorkerSeq: 2, TurnId: "t", Payload: &pb.SessionEvent_InputTaken{InputTaken: &pb.InputTakenEvent{SubmissionId: "input"}}},
			{SessionId: "a", WorkerSeq: 3, TurnId: "t", Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Role: pb.MessageRole_MESSAGE_ROLE_ASSISTANT, Text: "answer"}}},
		})
		cutoff := func() int64 {
			return scalar[int64](tx, "SELECT answer_after_seq FROM turns WHERE session_id='a' AND turn_id='t'")
		}
		before := cutoff()
		equal(t, tx.Session("a").ActiveTurnId, "t")
		tx.Report("h", []*pb.SessionEvent{
			{SessionId: "a", WorkerSeq: 4, Payload: &pb.SessionEvent_InteractionOpened{InteractionOpened: &pb.Interaction{ProviderRequestId: "background", IsBlocking: true, Kind: &pb.Interaction_Permission{Permission: &pb.PermissionPrompt{}}}}},
		})
		equal(t, cutoff(), before)
		equal(t, tx.Session("a").Waiting, true)
		tx.Report("h", []*pb.SessionEvent{
			{SessionId: "a", WorkerSeq: 5, Payload: &pb.SessionEvent_Error{Error: &pb.ErrorEvent{Message: "unscoped"}}},
			{SessionId: "a", WorkerSeq: 6, TurnId: "t", Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{}}},
		})
		equal(t, scalar[bool](tx, "SELECT error_seq IS NULL FROM turns WHERE session_id='a' AND turn_id='t'"), true)
		o := tx.Outcome("input", "", false)
		equal(t, o.TurnOutcome, pb.TurnOutcome_TURN_OUTCOME_DONE)
		equal(t, o.Answer, "answer")
	})
}

func TestWakeRequiresHistoryIdentityAndResetsContext(t *testing.T) {
	s := database(t, ":memory:")
	write(t, s, func(tx *Tx) {
		tx.exec(seed)
		tx.Report("h", []*pb.SessionEvent{
			{SessionId: "a", WorkerSeq: 1, Payload: &pb.SessionEvent_UsageUpdated{UsageUpdated: &pb.UsageUpdatedEvent{ContextUsed: 90, ContextSize: 100}}},
			{SessionId: "a", WorkerSeq: 2, TurnId: "t", Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Role: pb.MessageRole_MESSAGE_ROLE_ASSISTANT, Text: "history"}}},
			{SessionId: "a", WorkerSeq: 3, Payload: &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{}}},
		})
		tx.Admit(tx.Session("b"), &pb.SubmitRequest{SubmissionId: "unconfirmed"}, &pb.MessageEvent{Text: "uncertain"})
		tx.Report("h", []*pb.SessionEvent{{SessionId: "b", WorkerSeq: 1, Payload: &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{}}}})
	})
	for _, id := range []string{"a", "b"} {
		err := s.WriteTx(t.Context(), func(tx *Tx) error { tx.Wake(tx.Session(id)); return nil })
		if !errors.Is(err, ErrEnded) {
			t.Fatalf("%s: wake without native identity returned %v", id, err)
		}
	}
	write(t, s, func(tx *Tx) {
		tx.exec("UPDATE sessions SET native_id='thread' WHERE id='a'")
		before := tx.Session("a")
		equal(t, before.ContextUsed, int64(90))
		equal(t, before.ContextSize, int64(100))
		tx.Wake(before)
		after := tx.Session("a")
		equal(t, after.NativeId, "thread")
		equal(t, after.ContextUsed, int64(0))
		equal(t, after.ContextSize, int64(0))
	})
}

func TestJarvisAttention(t *testing.T) {
	s := database(t, ":memory:")
	write(t, s, func(tx *Tx) {
		tx.exec(seed)
		tx.exec("UPDATE sessions SET launch_key=id")
		for _, e := range []*pb.SessionEvent{
			{SessionId: "a", WorkerSeq: 1, Payload: &pb.SessionEvent_InteractionOpened{InteractionOpened: &pb.Interaction{ProviderRequestId: "q", IsBlocking: true, Kind: &pb.Interaction_Question{Question: &pb.QuestionPrompt{}}}}},
			{SessionId: "a", WorkerSeq: 2, Payload: &pb.SessionEvent_Error{Error: &pb.ErrorEvent{Message: "failure"}}},
			{SessionId: "a", WorkerSeq: 3, TurnId: "T", Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{}}},
			{SessionId: "a", WorkerSeq: 4, Payload: &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{Ok: true}}},
			{SessionId: "b", WorkerSeq: 1, Payload: &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{Ok: false}}},
		} {
			c := tx.Report("h", []*pb.SessionEvent{e})
			equal(t, c.Session.AttentionSeq, int64(0))
		}
	})
}
