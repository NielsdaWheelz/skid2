package e2e

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect"
	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	rpc "github.com/NielsdaWheelz/skid2/gen/skid/v1/skidv1connect"
	"github.com/NielsdaWheelz/skid2/internal/driver"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return string(out)
}

func gitRepo(t *testing.T) string {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	check(t, err)
	git(t, dir, "init", "-b", "trunk")
	check(t, os.WriteFile(filepath.Join(dir, ".gitattributes"), []byte("file filter=hold\n"), 0600))
	check(t, os.WriteFile(filepath.Join(dir, "file"), []byte("base\n"), 0600))
	git(t, dir, "add", ".")
	git(t, dir, "-c", "user.name=test", "-c", "user.email=test@example.invalid", "commit", "-m", "base")
	return dir
}

func decodeReply(t *testing.T, data []byte, out any) {
	t.Helper()
	if msg, ok := out.(proto.Message); ok {
		check(t, protojson.Unmarshal(data, msg))
	} else {
		check(t, json.Unmarshal(data, out))
	}
}

func TestUnixDaemonsAndCLI(t *testing.T) {
	replayEnv(t)
	dir, repo := tempDir(t), gitRepo(t)
	check(t, os.WriteFile(filepath.Join(repo, "file"), []byte("changed\n"), 0600))
	check(t, os.Symlink(repo, filepath.Join(dir, "repo")))
	bin, socket := filepath.Join(dir, "skid"), filepath.Join(dir, "hub.sock")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-race", "-o", bin, "../cmd/skid").CombinedOutput(); err != nil {
		t.Fatalf("build: %v: %s", err, out)
	}
	stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	check(t, err)
	stale.SetUnlinkOnClose(false)
	check(t, stale.Close())

	p := profile(t, "claude", "fault_cli", "fault_mcp", "resume", "resume", "fault_crash")
	cfg := filepath.Join(dir, "config.json")
	data, err := json.Marshal(map[string]any{
		"unix": socket, "db": filepath.Join(dir, "db", "hub.sqlite"), "cache_dir": filepath.Join(dir, "cache"), "host_id": "lab",
		"profiles": []map[string]string{{"provider": "claude", "key": p.Key, "home": p.Home, "binary": p.Binary}},
	})
	check(t, err)
	check(t, os.WriteFile(cfg, data, 0600))
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	t.Cleanup(cancel)
	command := func(args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.Env = append(os.Environ(), "HOME="+dir, "GORACE=atexit_sleep_ms=0", "SKID_SESSION_ID=", "SKID_HUB_URL=  unix://"+socket+"  ")
		return cmd
	}
	daemon := func(name string) *exec.Cmd {
		cmd := command(name, "--config", cfg)
		cmd.Env = append(cmd.Env, "SKID_SESSION_ID=inherited", "SKID_HUB_URL=unix://"+socket+".missing")
		cmd.Stderr = os.Stderr
		check(t, cmd.Start())
		t.Cleanup(func() {
			if cmd.ProcessState == nil {
				_ = cmd.Process.Signal(syscall.SIGTERM)
				if err := cmd.Wait(); err != nil {
					t.Errorf("%s: %v", name, err)
				}
			}
		})
		return cmd
	}
	daemon("hub")
	eventually(t, func() bool {
		conn, err := net.DialTimeout("unix", socket, time.Second)
		if err != nil {
			return false
		}
		return conn.Close() == nil
	})
	st, err := os.Stat(socket)
	check(t, err)
	if st.Mode().Perm() != 0600 || st.Mode().Type() != os.ModeSocket {
		t.Fatal(st.Mode())
	}
	run := func(msg any, args ...string) {
		t.Helper()
		out, err := command(append([]string{"--json"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v: %s", args, err, out)
		}
		decodeReply(t, out, msg)
	}

	var list struct{ Hosts, Sessions []json.RawMessage }
	run(&list, "ls")
	worker := daemon("worker")
	online := func() bool {
		run(&list, "ls", "--json")
		if len(list.Hosts) != 1 {
			return false
		}
		h := new(pb.HostInfo)
		decodeReply(t, list.Hosts[0], h)
		return h.Online && h.HostId == "lab" && len(h.Profiles) == 1 && len(h.Profiles[0].Models) > 0
	}
	eventually(t, online)
	var usage struct{ Accounts []json.RawMessage }
	run(&usage, "quota")
	if len(usage.Accounts) != 1 {
		t.Fatal(usage)
	}
	account := new(pb.UsageAccount)
	decodeReply(t, usage.Accounts[0], account)
	if account.ProfileKey != p.Key || account.Reading == nil {
		t.Fatal(account)
	}
	start := []string{"start", "--host", "lab", "--profile", p.Key, "--cwd", filepath.Join(dir, "repo"), "--effort", "low"}
	var root pb.SubmitResponse
	initial := uuid.NewString()
	run(&root, append(start, "--submission-id", strings.ToUpper(initial), "open")...)
	id := root.Session.SessionId
	if id == "" || root.Session.Cwd != filepath.Join(dir, "repo") || root.SubmissionId != initial || root.Session.UnconfirmedSubmissionId != initial {
		t.Fatal(&root)
	}
	wait := func(sub string, want pb.TurnOutcome) {
		t.Helper()
		var result pb.WaitResponse
		run(&result, "wait", "--all", sub, "--timeout", "5s")
		if len(result.Outcomes) != 1 || result.Outcomes[0].TurnOutcome != want || result.Outcomes[0].SubmissionId != sub || result.Outcomes[0].SubmissionState != pb.SubmissionState_SUBMISSION_STATE_TAKEN {
			t.Fatal(&result)
		}
	}
	wait(initial, pb.TurnOutcome_TURN_OUTCOME_DONE)
	read := func(id string) *pb.Session {
		run(&list, "ls", "--all")
		for _, b := range list.Sessions {
			v := new(pb.Session)
			decodeReply(t, b, v)
			if v.SessionId == id {
				return v
			}
		}
		t.Fatal("missing session", id)
		return nil
	}
	run(new(pb.RenameResponse), "rename", id, "cli test")
	if read(id).Title != "cli test" {
		t.Fatal(read(id))
	}
	for _, filesOnly := range []bool{false, true} {
		args := []string{"diff", id}
		if filesOnly {
			args = append(args, "--files-only")
		} else {
			args = append(args, "--path", "file")
		}
		var d pb.DiffResponse
		run(&d, args...)
		if d.Diff.RepoRoot != repo || len(d.Diff.Files) != 1 || d.Diff.Files[0].Path != "file" || strings.Contains(d.Diff.UnifiedDiff, "+changed") == filesOnly {
			t.Fatal(&d)
		}
	}
	interrupt := func(session, sub string) {
		wait(sub, pb.TurnOutcome_TURN_OUTCOME_NEEDS_INPUT)
		var history pb.HistoryResponse
		run(&history, "events", session, "--limit", "100")
		req := history.Events[len(history.Events)-1].GetInteractionOpened()
		if !read(session).Waiting || req.GetPlanExit().GetPlanMarkdown() != "go" {
			t.Fatal(&history)
		}
		if out, err := command("answer", session, req.ProviderRequestId, "--reject-plan", "--cancel").CombinedOutput(); err == nil || !bytes.Contains(out, []byte("exactly one")) || !read(session).Waiting {
			t.Fatalf("conflicting modes changed the pending interaction: %v %s", err, out)
		}
		run(new(pb.AnswerResponse), "answer", session, req.ProviderRequestId, "--reject-plan")
		if session == id {
			if out, err := command("send", id, "interject").CombinedOutput(); err == nil || !bytes.Contains(out, []byte("busy")) {
				t.Fatal(err, string(out))
			}
			release(t, p, "busy")
		}
		run(new(pb.CancelResponse), "cancel", session)
		wait(sub, pb.TurnOutcome_TURN_OUTCOME_STOPPED)
	}
	for i, effort := range []string{"low", "", "high"} {
		args := []string{"send", id}
		if i != 0 {
			args = append(args, "--effort="+effort)
		}
		var reply pb.SubmitResponse
		run(&reply, append(args, "hello")...)
		if i == 2 {
			interrupt(id, reply.SubmissionId)
		} else {
			wait(reply.SubmissionId, pb.TurnOutcome_TURN_OUTCOME_DONE)
		}
		if read(id).Effort != effort {
			t.Fatal(read(id))
		}
	}
	var next pb.SubmitResponse
	run(&next, "send", id, "next")
	wait(next.SubmissionId, pb.TurnOutcome_TURN_OUTCOME_DONE)
	escape := filepath.Join(dir, "escape")
	check(t, os.WriteFile(escape, []byte("attachment"), 0600))
	var child pb.SubmitResponse
	run(&child, append(start, "--parent", id, "--attach", escape, "--attach", filepath.Join(repo, "file"), "hello")...)
	interrupt(child.Session.SessionId, child.SubmissionId)
	if read(child.Session.SessionId).ParentId != id {
		t.Fatal(&child)
	}
	const handshake = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"pipe","version":"1"}}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}
`
	scoped := []string{"mcp", "--unix", socket, "--parent", id}
	piped := command(scoped...)
	piped.Stdin = strings.NewReader(handshake + `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"delegate","arguments":{"profile":"claude","prompt":"reply with one word ok"}}}
`)
	receipt, err := piped.CombinedOutput()
	check(t, err)
	var recovered object
	for _, line := range bytes.Split(bytes.TrimSpace(receipt), []byte("\n")) {
		var msg struct {
			ID     int
			Result struct{ Content []struct{ Text string } }
		}
		check(t, json.Unmarshal(line, &msg))
		if msg.ID == 3 && len(msg.Result.Content) == 1 {
			decodeReply(t, []byte(msg.Result.Content[0].Text), &recovered)
		}
	}
	delegated, _ := recovered["session_id"].(string)
	sub, _ := recovered["submission_id"].(string)
	if uuid.Validate(delegated) != nil || uuid.Validate(sub) != nil || read(delegated).ParentId != id {
		t.Fatalf("lost piped delegate: %s", receipt)
	}
	exerciseMCP(t, &mcp.CommandTransport{Command: command(scoped...)}, id, delegated, sub)
	eventually(t, func() bool { return read(delegated).Lifecycle == pb.Lifecycle_LIFECYCLE_ENDED })
	run(new(pb.CloseResponse), "close", id, "--children", "--ack")
	eventually(t, func() bool {
		return read(id).Lifecycle == pb.Lifecycle_LIFECYCLE_ENDED && read(child.Session.SessionId).Lifecycle == pb.Lifecycle_LIFECYCLE_ENDED
	})
	var crash pb.SubmitResponse
	run(&crash, append(start, "lost")...)
	journal := filepath.Join(dir, "cache", "skid", "pgids")
	var pid int
	defer func() {
		if pid > 1 {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
	}()
	eventually(t, func() bool {
		f, err := os.ReadDir(journal)
		if err != nil || len(f) != 1 {
			return false
		}
		if _, err := os.Stat(filepath.Join(p.Home, "claim-4")); err != nil {
			return false
		}
		data, err := os.ReadFile(filepath.Join(journal, f[0].Name()))
		fields := strings.Fields(string(data))
		if err != nil || len(fields) != 2 {
			return false
		}
		pid, err = strconv.Atoi(fields[1])
		return err == nil && pid > 1 && fields[1] == f[0].Name() && syscall.Kill(pid, 0) == nil
	})
	check(t, worker.Process.Kill())
	if err := worker.Wait(); err == nil {
		t.Fatal("worker survived kill")
	}
	daemon("worker")
	eventually(t, online)
	eventually(t, func() bool { return read(crash.Session.SessionId).Lifecycle == pb.Lifecycle_LIFECYCLE_FAILED })
	eventually(t, func() bool { return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) })
	pid = 0
	eventually(t, func() bool { files, err := os.ReadDir(journal); return err == nil && len(files) == 0 })
	gen, err := os.ReadFile(filepath.Join(dir, "cache", "skid", "boot.gen"))
	check(t, err)
	if string(gen) != "2" {
		t.Fatal(string(gen))
	}
}

func exerciseMCP(t *testing.T, transport mcp.Transport, parent, recovered, receipt string) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	c, err := client.Connect(ctx, transport, nil)
	check(t, err)
	defer func() { check(t, c.Close()) }()
	tools, err := c.ListTools(ctx, nil)
	check(t, err)
	var names []string
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)

	}
	slices.Sort(names)
	if strings.Join(names, " ") != "close delegate wait" {
		t.Fatal(names)
	}
	call := func(name string, args map[string]any, out any) {
		t.Helper()
		result, err := c.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		check(t, err)
		if len(result.Content) != 1 {
			t.Fatalf("%s: %v", name, result.Content)
		}
		data := []byte(result.Content[0].(*mcp.TextContent).Text)
		if result.IsError {
			t.Fatalf("%s: %s", name, data)
		}
		decodeReply(t, data, out)
	}

	refused, err := c.CallTool(ctx, &mcp.CallToolParams{Name: "delegate", Arguments: object{"prompt": "hello", "profile": "missing"}})
	check(t, err)
	if !refused.IsError || len(refused.Content) != 1 || strings.Contains(refused.Content[0].(*mcp.TextContent).Text, "submission_id=") {
		t.Fatalf("proven refusal reported as uncertain: %v", refused.Content)
	}
	finish := func(id, sub string) {
		t.Helper()
		var reply pb.WaitResponse
		call("wait", object{"submission_ids": []string{sub}, "wait_all": true, "wait_s": 5}, &reply)
		if len(reply.Outcomes) != 1 || reply.Outcomes[0].SessionId != id || reply.Outcomes[0].SubmissionId != sub || reply.Outcomes[0].TurnOutcome != pb.TurnOutcome_TURN_OUTCOME_DONE || reply.Outcomes[0].Answer != "ok" {
			t.Fatal(&reply)
		}
		call("close", object{"session_id": id}, new(object))
	}
	finish(recovered, receipt)
	var child object
	call("delegate", object{"profile": "claude", "prompt": "reply with one word ok"}, &child)
	id, sub := child["session_id"].(string), child["submission_id"].(string)
	if uuid.Validate(id) != nil || uuid.Validate(sub) != nil {
		t.Fatal(child)
	}
	bad, err := c.CallTool(ctx, &mcp.CallToolParams{Name: "close", Arguments: object{"session_id": parent}})
	check(t, err)
	if !bad.IsError {
		t.Fatal("closed own parent")
	}
	finish(id, sub)
}

func TestFailedInitialTurnCleanup(t *testing.T) {
	replayEnv(t)
	p := profile(t, "codex", "fault_initial_turn")
	s := newStack(t, []driver.Profile{p}, nil)
	q := birth("codex", t.TempDir(), "", "", "")
	q.Attachments = []*pb.AttachmentUpload{{Filename: "file", Data: []byte("attachment")}}
	id := submit(t, s, q)
	if reason := refused(t, s, q); !strings.Contains(reason, "rejected initial attachment") {
		t.Fatal(reason)
	}
	if row := session(t, s, id); row.NativeId == "" || row.ActiveTurnId != "" || row.UnconfirmedSubmissionId != "" || len(events(t, s, id)) != 0 {
		t.Fatal(row)
	}
	dir := filepath.Join(s.cache, "skid", "attach", id+"-0")
	b, err := os.ReadFile(filepath.Join(dir, q.SubmissionId+"-0-file"))
	check(t, err)
	if string(b) != "attachment" {
		t.Fatal(string(b))
	}
	closeSession(t, s, id)
	eventually(t, func() bool { _, err := os.Stat(dir); return errors.Is(err, os.ErrNotExist) })
}

func TestQuotaFailover(t *testing.T) {
	replayEnv(t)
	first, second := configuredProfile(t, "agy", "", "fault_signed_out_probe", ""), configuredProfile(t, "agy", "", "fault_zero_quota", "")
	s := newStack(t, []driver.Profile{first}, nil)
	s.addWorker(t, "secondary", []driver.Profile{second})
	s.waitProfiles(t, "secondary", 1)
	snap := snapshot(t, s)
	if len(snap.Accounts) != 1 || snap.Accounts[0].ProfileKey != first.Key || snap.Accounts[0].Reading.GetWeek().GetUsedMilliPercent() != 100000 {
		t.Fatal(snap)
	}
	for _, h := range snap.Hosts {
		if (h.HostId == "host") != (h.Profiles[0].UnavailableReason != "") {
			t.Fatal(h)
		}
	}
}

func TestStopReceiptWaitsForExitReport(t *testing.T) {
	replayEnv(t)
	p := profile(t, "claude", "resume", "fault_wake")
	hold, release := context.WithCancel(t.Context())
	defer release()
	var blocked atomic.Bool
	s := newStack(t, []driver.Profile{p}, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == rpc.WorkerServiceReportProcedure {
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				r.Body = io.NopCloser(bytes.NewReader(data))
				var q pb.ReportRequest
				if err := proto.Unmarshal(data, &q); err != nil {
					t.Error(err)
					return
				}
				if slices.ContainsFunc(q.Events, func(e *pb.SessionEvent) bool { return e.GetSessionExited() != nil && e.Run == 0 }) {
					rec := httptest.NewRecorder()
					next.ServeHTTP(rec, r)
					blocked.Store(true)
					<-hold.Done()
					for k, v := range rec.Header() {
						w.Header()[k] = v
					}
					w.WriteHeader(rec.Code)
					_, _ = w.Write(rec.Body.Bytes())
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	})
	q := birth("claude", t.TempDir(), "reply with one word ok", "", "")
	id := submit(t, s, q)
	completedTurn(t, s, id, takenTurn(t, s, id, q.SubmissionId))
	closeSession(t, s, id)
	eventually(t, blocked.Load)
	// Process death frees the writer while the old exit reply is still in flight.
	q = followup(id, "wake")
	submit(t, s, q)
	completedTurn(t, s, id, takenTurn(t, s, id, q.SubmissionId))
	release()
	sendTurn(t, s, id, "still here", "", nil)
	closeSession(t, s, id)
}

func TestUnlimitedTreeAndClosingAncestor(t *testing.T) {
	replayEnv(t)
	p := profile(t, "claude", "resume", "resume", "resume", "fault_wake_high", "fault_wake_clear")
	var closing atomic.Bool
	hold, release := context.WithCancel(t.Context())
	defer release()
	s := newStack(t, []driver.Profile{p}, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if closing.Load() && r.URL.Path == rpc.WorkerServiceReportProcedure {
				<-hold.Done()
			}
			next.ServeHTTP(w, r)
		})
	})
	var ids []string
	var parent string
	for range 3 {
		q := birth("claude", t.TempDir(), "reply with one word ok", "", "low")
		q.GetNew().ParentId = parent
		id := submit(t, s, q)
		ids = append(ids, id)
		completedTurn(t, s, id, takenTurn(t, s, id, q.SubmissionId))
		parent = id
	}
	for _, effort := range []string{"high", ""} {
		closeSession(t, s, parent)
		turn := sendTurn(t, s, parent, "wake", "", &effort)
		completedTurn(t, s, parent, turn)
		if row := session(t, s, parent); row.Effort != effort {
			t.Fatal(row)
		}
		sendTurn(t, s, parent, "still here", "", nil)
	}
	closing.Store(true)
	_, err := s.Close(t.Context(), connect.NewRequest(&pb.CloseRequest{SessionId: ids[0], IncludeChildren: true}))
	check(t, err)
	for _, id := range ids {
		if row := session(t, s, id); row.Lifecycle != pb.Lifecycle_LIFECYCLE_CLOSING {
			t.Fatal(row)
		}
		q := birth("claude", t.TempDir(), "blocked", "", "")
		q.GetNew().ParentId = id
		if _, err := s.Submit(t.Context(), connect.NewRequest(q)); err == nil {
			t.Fatal("child admitted while closing")
		}
	}
	release()
	for _, id := range ids {
		eventually(t, func() bool { return session(t, s, id).Lifecycle == pb.Lifecycle_LIFECYCLE_ENDED })
	}
}

// A stalled hub must prevent the prompt, but must never delay shutdown.
func TestCloseDuringBind(t *testing.T) {
	replayEnv(t)
	p := profile(t, "claude", "fault_idle")
	hold, unblock := context.WithCancel(t.Context())
	defer unblock()
	var reports atomic.Int32
	s := newStack(t, []driver.Profile{p}, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == rpc.WorkerServiceReportProcedure && reports.Add(1) == 1 {
				<-hold.Done()
			}
			next.ServeHTTP(w, r)
		})
	})
	q := birth(p.Key, t.TempDir(), "must not enter stdin", "", "")
	id := submit(t, s, q)
	eventually(t, func() bool { return reports.Load() == 1 })
	if row := session(t, s, id); row.NativeId != "" || row.UnconfirmedSubmissionId != q.SubmissionId {
		t.Fatal(row)
	}
	_, err := s.Close(t.Context(), connect.NewRequest(&pb.CloseRequest{SessionId: id}))
	check(t, err)
	eventually(t, func() bool { _, err := os.Stat(filepath.Join(p.Home, "done-0")); return err == nil })
	if row := session(t, s, id); row.Lifecycle != pb.Lifecycle_LIFECYCLE_CLOSING || reports.Load() != 1 {
		t.Fatal(row)
	}
	unblock()
	eventually(t, func() bool { return session(t, s, id).Lifecycle == pb.Lifecycle_LIFECYCLE_ENDED })
	if h := events(t, s, id); len(h) != 1 || h[0].GetSessionExited() == nil || !h[0].GetSessionExited().Ok {
		t.Fatal(h)
	}
	if got := refused(t, s, q); got != "stopped" {
		t.Fatal(got)
	}
}

func TestReconnectKeepsLiveRun(t *testing.T) {
	replayEnv(t)
	p := profile(t, "claude", "fault_wake")
	first, drop := context.WithCancel(t.Context())
	defer drop()
	inventory := make(chan *pb.OpenRequest, 2)
	s := newStack(t, []driver.Profile{p}, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == rpc.WorkerServiceOpenProcedure {
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				q := new(pb.OpenRequest)
				if len(data) < 5 || data[0] != 0 || int(binary.BigEndian.Uint32(data[1:])) != len(data)-5 {
					t.Errorf("bad Open envelope: %x", data[:min(len(data), 5)])
					return
				}
				if err := proto.Unmarshal(data[5:], q); err != nil {
					t.Error(err)
					return
				}
				r.Body = io.NopCloser(bytes.NewReader(data))
				if first.Err() == nil {
					ctx, cancel := context.WithCancel(r.Context())
					defer cancel()
					defer context.AfterFunc(first, cancel)()
					r = r.WithContext(ctx)
				}
				select {
				case inventory <- q:
				case <-t.Context().Done():
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	})
	initial := <-inventory
	q := birth(p.Key, t.TempDir(), "wake", "", "")
	id := submit(t, s, q)
	completedTurn(t, s, id, takenTurn(t, s, id, q.SubmissionId))
	drop()
	select {
	case next := <-inventory:
		if next.BootGen != initial.BootGen || len(next.LiveRuns) != 1 || next.LiveRuns[0].SessionId != id || next.LiveRuns[0].Run != 0 {
			t.Fatal(next)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("worker never reconnected")
	}
	s.waitProfiles(t, "host", 1)
	turn := sendTurn(t, s, id, "still here", "", nil)
	eventually(t, func() bool {
		return slices.ContainsFunc(events(t, s, id), func(e *pb.SessionEvent) bool {
			return e.TurnId == turn && e.GetMessage().GetRole() == pb.MessageRole_MESSAGE_ROLE_ASSISTANT && e.GetMessage().Text == "still here"
		})
	})
	closeSession(t, s, id)
}

func TestQuotaSignOutOnReprobe(t *testing.T) {
	replayEnv(t)
	p := configuredProfile(t, "agy", "fault_delayed_signout", "fault_zero_quota", "")
	s := newStack(t, []driver.Profile{p}, func(next http.Handler) http.Handler { return signoutProxy(t, next, p.Home) })
	if snap := snapshot(t, s); len(snap.Accounts) != 1 || snap.Accounts[0].Reading.GetWeek().GetUsedMilliPercent() != 100000 {
		t.Fatal(snap)
	}
	req, err := http.NewRequestWithContext(t.Context(), "POST", s.url+"/sign-out", nil)
	check(t, err)
	res, err := http.DefaultClient.Do(req)
	check(t, err)
	check(t, res.Body.Close())
	eventually(t, func() bool {
		snap := snapshot(t, s)
		return len(snap.Hosts) == 1 && snap.Hosts[0].Online && strings.Contains(snap.Hosts[0].Profiles[0].UnavailableReason, "sign-in") && len(snap.Accounts) == 1 && snap.Accounts[0].Reading == nil
	})
}
