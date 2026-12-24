package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	"github.com/NielsdaWheelz/skid2/internal/hub"
	"github.com/NielsdaWheelz/skid2/internal/server"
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

type submission struct {
	InputID string `json:"input_id"`
	State   string `json:"state"`
}

func decodeReply(t *testing.T, data []byte, out any) {
	t.Helper()
	if msg, ok := out.(proto.Message); ok {
		check(t, protojson.Unmarshal(data, msg))
	} else {
		check(t, json.Unmarshal(data, out))
	}
}

type waitReply struct {
	Done []struct {
		ID string `json:"session_id"`
		OK bool
	}
	NeedsInput []string `json:"needs_input"`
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

	p := profile(t, "claude", "fault_cli", "fault_mcp", "fault_mcp", "fault_idle", "fault_idle", "fault_idle", "fault_idle", "fault_crash")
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
	var list pb.GetSnapshotResponse
	run(&list, "ls")
	worker := daemon("worker")
	online := func() bool {
		run(&list, "ls")
		return len(list.Hosts) == 1 && list.Hosts[0].Online && list.Hosts[0].HostId == "lab" && len(list.Hosts[0].Profiles[0].Models) > 0
	}
	eventually(t, online)
	var quota pb.GetQuotaResponse
	eventually(t, func() bool {
		run(&quota, "quota")
		return len(quota.Accounts) == 1 && quota.Accounts[0].ProfileKey == p.Key && quota.Accounts[0].Label == "claude" && quota.Accounts[0].Reading != nil
	})

	start := []string{"start", "--host", "lab", "--profile", p.Key, "--cwd", "~/repo", "--effort", "low"}
	var root struct {
		submission
		Session json.RawMessage
	}
	birth := uuid.NewString()
	run(&root, append(start, "--input-id", strings.ToUpper(birth), "open")...)
	var session pb.Session
	check(t, protojson.Unmarshal(root.Session, &session))
	id := session.SessionId
	if id == "" || session.Cwd != filepath.Join(dir, "repo") || root.InputID != birth || root.State != "INPUT_STATE_QUEUED" || session.Phase != pb.SessionPhase_SESSION_PHASE_STARTING {
		t.Fatal(&session, root.submission)
	}
	var input pb.GetInputResponse
	eventually(t, func() bool {
		run(&input, "input", "--input-id", birth)
		run(&list, "ls")
		return input.SessionId == id && input.State == pb.InputState_INPUT_STATE_TAKEN && list.Sessions[0].Phase == pb.SessionPhase_SESSION_PHASE_IDLE
	})
	for _, send := range []struct {
		flags []string
		want  string
		phase pb.SessionPhase
	}{
		{nil, "low", pb.SessionPhase_SESSION_PHASE_IDLE},
		{[]string{"--effort="}, "", pb.SessionPhase_SESSION_PHASE_IDLE},
		{[]string{"--effort", "high"}, "high", pb.SessionPhase_SESSION_PHASE_AWAITING_INTERACTION},
	} {
		var sent submission
		run(&sent, append(append([]string{"send", id}, send.flags...), "hello")...)
		if uuid.Validate(sent.InputID) != nil || sent.State == "" {
			t.Fatal(sent)
		}
		eventually(t, func() bool {
			run(&input, "input", "--input-id", sent.InputID, id)
			run(&list, "ls")
			return input.State == pb.InputState_INPUT_STATE_TAKEN && input.TurnId != "" && len(list.Sessions) == 1 && list.Sessions[0].Effort == send.want && list.Sessions[0].Phase == send.phase
		})
	}
	turn := input.TurnId
	var diff pb.GetDiffResponse
	run(&diff, "diff", id)
	if !strings.Contains(diff.Diff.UnifiedDiff, "+changed") {
		t.Fatal(&diff)
	}
	q := list.Sessions[0].PendingInteractions[0].ProviderRequestId
	for want, args := range map[string][]string{
		"--before cannot be used with --follow":        {"events", id, "--follow", "--before", "0"},
		"invalid_argument: provide exactly one answer": {"answer", id, q, "--reject-plan", "--cancel"},
	} {
		if out, err := command(args...).CombinedOutput(); err == nil || strings.TrimSpace(string(out)) != want {
			t.Fatalf("%v: %v %s", args, err, out)
		}
	}
	var page pb.GetEventsResponse
	run(&page, "events", id)
	last := len(page.Events) - 1
	before, prev := page.Events[last].Seq, page.Events[last-1]
	run(&page, "events", id, "--before", strconv.FormatInt(before, 10), "--limit", "1")
	if len(page.Events) != 1 || !proto.Equal(prev, page.Events[0]) || !page.HasMore {
		t.Fatal(&page)
	}
	const handshake = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"pipe","version":"1"}}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}
`
	piped := command("mcp", "--unix", socket)
	piped.Stdin = strings.NewReader(handshake + `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_sessions","arguments":{}}}
`)
	if out, err := piped.CombinedOutput(); err != nil || !bytes.Contains(out, []byte("spawn_session")) || !bytes.Contains(out, []byte(id)) {
		t.Fatalf("stdio EOF flush: %v %s", err, out)
	}

	// Closing children must leave the blocked parent's history untouched.
	var blocked pb.GetEventsResponse
	run(&blocked, "events", id)
	unix := server.UnixTransport(socket)
	defer unix.CloseIdleConnections()
	attach := filepath.Join(dir, "cache", "skid", "attach")
	exerciseMCP(t, &mcp.CommandTransport{Command: command("mcp", "--unix", socket)}, repo, id, attach, "")
	exerciseMCP(t, &mcp.StreamableClientTransport{Endpoint: "http://localhost/mcp", HTTPClient: &http.Client{Transport: unix}}, repo, id, attach, "")

	// EOF must drain the delegate receipt. A fresh parent connection can close and wait for it.
	eventually(t, func() bool { run(&list, "ls"); return len(list.Sessions) == 1 })
	scoped := []string{"mcp", "--unix", socket, "--parent", id}
	piped = command(scoped...)
	piped.Stdin = strings.NewReader(handshake + `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"delegate","arguments":{"profile":"claude","prompt":""}}}
`)
	receipt, err := piped.CombinedOutput()
	check(t, err)
	run(&list, "ls")
	child := slices.IndexFunc(list.Sessions, func(s *pb.Session) bool { return s.ParentId == id })
	if child < 0 || !bytes.Contains(receipt, []byte(list.Sessions[child].SessionId)) || !bytes.Contains(receipt, []byte("claude")) {
		t.Fatalf("lost piped delegate: %s", receipt)
	}
	waitIdle := func(childID string) {
		t.Helper()
		eventually(t, func() bool {
			run(&list, "ls")
			return slices.ContainsFunc(list.Sessions, func(row *pb.Session) bool {
				return row.SessionId == childID && row.Phase == pb.SessionPhase_SESSION_PHASE_IDLE
			})
		})
	}
	delegated := list.Sessions[child].SessionId
	waitIdle(delegated)
	exerciseMCP(t, &mcp.CommandTransport{Command: command(scoped...)}, repo, id, attach, delegated)

	var children []string
	for _, inherited := range []string{id, "overridden"} {
		args := append([]string{"--json"}, start...)
		if inherited != id {
			args = append(args, "--parent", id)
		}
		cmd := command(args...)
		cmd.Env = append(cmd.Env, "SKID_SESSION_ID="+inherited)
		out, err := cmd.Output()
		check(t, err)
		var child struct{ Session json.RawMessage }
		check(t, json.Unmarshal(out, &child))
		var row pb.Session
		check(t, protojson.Unmarshal(child.Session, &row))
		waitIdle(row.SessionId)
		if row.ParentId != id {
			t.Fatal(&child)
		}
		children = append(children, row.SessionId)
		run(new(pb.CloseSessionResponse), "close", row.SessionId)
	}
	wait := command("wait", children[0], "--timeout", "5s", children[1])
	wait.Env = append(wait.Env, "SKID_SESSION_ID="+id)
	out, err := wait.Output()
	check(t, err)
	var result waitReply
	check(t, json.Unmarshal(out, &result))
	var done []string
	for _, d := range result.Done {
		done = append(done, d.ID)
	}
	slices.Sort(done)
	slices.Sort(children)
	if !slices.Equal(done, children) {
		t.Fatal(string(out))
	}
	eventually(t, func() bool { run(&list, "ls"); return len(list.Sessions) == 1 && list.Sessions[0].SessionId == id })
	run(&page, "events", id)
	if !proto.Equal(&blocked, &page) {
		t.Fatal("child close changed parent history", &page)
	}
	var queued submission
	next := uuid.NewString()
	run(&queued, "send", id, "--queue", "--input-id", next, "next")
	if queued.InputID != next || queued.State != "INPUT_STATE_QUEUED" {
		t.Fatal(queued)
	}
	run(&queued, "send", id, "--queue", "discard")
	var draft pb.WithdrawInputResponse
	run(&draft, "withdraw", queued.InputID)
	run(&input, "input", id)
	if draft.Payload.Text != "discard" || input.InputId != queued.InputID || input.State != pb.InputState_INPUT_STATE_WITHDRAWN {
		t.Fatal(&draft, &input)
	}
	run(new(pb.AnswerInteractionResponse), "answer", id, q, "--reject-plan")
	var interjection submission
	run(&interjection, "send", id, "--turn", turn, "interject")
	eventually(t, func() bool {
		run(&input, "input", "--input-id", interjection.InputID)
		return input.State == pb.InputState_INPUT_STATE_TAKEN && input.TurnId == turn
	})
	run(new(pb.CancelTurnResponse), "cancel", id, turn)
	eventually(t, func() bool { run(&list, "ls"); return list.Sessions[0].Phase == pb.SessionPhase_SESSION_PHASE_IDLE })
	var drained pb.DrainQueueResponse
	run(&drained, "drain", id)
	if drained.InputId != next {
		t.Fatal(&drained)
	}
	eventually(t, func() bool {
		run(&input, "input", "--input-id", next)
		return input.State == pb.InputState_INPUT_STATE_TAKEN && input.TurnId != turn
	})
	run(new(pb.CloseSessionResponse), "close", id)
	eventually(t, func() bool { run(&list, "ls"); return len(list.Sessions) == 0 })
	run(&list, "ls", "--all")
	if len(list.Sessions) != 7 {
		t.Fatal(&list)
	}

	// Kill the real worker while initialize is still unanswered. A live group
	// in the journal proves OnStart ran before the handshake completed.
	var interrupted submission
	run(&interrupted, append(start, "--title", "dormant", "pending")...)
	if interrupted.State != "INPUT_STATE_QUEUED" {
		t.Fatal(interrupted)
	}
	journals := filepath.Join(dir, "cache", "skid", "pgids")
	var pid int
	defer func() {
		if pid > 1 {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
	}()
	eventually(t, func() bool {
		run(&list, "ls")
		if len(list.Sessions) != 1 || list.Sessions[0].Phase != pb.SessionPhase_SESSION_PHASE_STARTING {
			return false
		}
		data, _ := os.ReadFile(filepath.Join(journals, list.Sessions[0].SessionId+"-0"))
		pid, _ = strconv.Atoi(string(data))
		_, err := os.Stat(filepath.Join(p.Home, "claim-7"))
		return pid > 1 && err == nil
	})
	failedID := list.Sessions[0].SessionId
	lost := interrupted.InputID
	check(t, uuid.Validate(lost))
	run(&input, "input", "--input-id", lost)
	if input.SessionId != failedID || input.State != pb.InputState_INPUT_STATE_QUEUED {
		t.Fatal(&input)
	}
	check(t, worker.Process.Kill())
	if worker.Wait() == nil {
		t.Fatal("worker survived kill")
	}
	check(t, syscall.Kill(-pid, 0))
	daemon("worker")
	eventually(t, online)
	eventually(t, func() bool {
		if errors.Is(syscall.Kill(-pid, 0), syscall.ESRCH) {
			return true
		}
		stat, _ := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
		return strings.HasPrefix(strings.TrimSpace(string(stat)), "Z")
	})
	pid = 0
	files, err := os.ReadDir(journals)
	check(t, err)
	if len(files) != 0 || len(list.Sessions) != 0 {
		t.Fatal("restart left stale runs", files, &list)
	}
	run(&list, "ls", "--all")
	if !slices.ContainsFunc(list.Sessions, func(row *pb.Session) bool {
		return row.SessionId == failedID && row.Title == "dormant" && row.Phase == pb.SessionPhase_SESSION_PHASE_FAILED
	}) {
		t.Fatal("lost failed start", &list)
	}
	run(&input, "input", "--input-id", lost)
	if input.SessionId != failedID || input.State != pb.InputState_INPUT_STATE_REFUSED || input.RefusalReason != "worker disconnected" {
		t.Fatal(&input)
	}
	out, err = command("wait", failedID, "--timeout", "0s", "--hub", "unix://"+socket).Output()
	check(t, err)
	check(t, json.Unmarshal(out, &result))
	if len(result.Done) != 1 || result.Done[0].ID != failedID || result.Done[0].OK {
		t.Fatal("wait for failed root", string(out))
	}
	for _, spawn := range spawns(t, p) {
		if spawn.Env["SKID_SESSION_ID"] != "" && (spawn.CWD != repo || spawn.Env["SKID_HUB_URL"] != "unix://"+socket) {
			t.Fatal(spawn)
		}
	}
}

func exerciseMCP(t *testing.T, transport mcp.Transport, dir, parent, attach, delegated string) {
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
		if tool.Name == "spawn_session" && fmt.Sprint(tool.InputSchema.(map[string]any)["required"]) != "[host_id profile_key cwd]" {
			t.Fatal(tool)
		}
		if tool.Name == "close" || tool.Name == "close_session" {
			props := tool.InputSchema.(map[string]any)["properties"].(map[string]any)
			if _, ok := props["ack_through_seq"]; ok {
				t.Fatalf("%s unexpectedly exposed ack_through_seq: %v", tool.Name, props)
			}
		}
	}
	slices.Sort(names)
	want := "answer_interaction cancel_turn close close_session delegate drain_queue get_diff get_events get_input get_quota list_sessions send_message spawn_session wait withdraw_input"
	if delegated != "" {
		want = "close delegate drain_queue get_input wait withdraw_input"
	}
	if strings.Join(names, " ") != want {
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
	waitClosed := func(id string) {
		t.Helper()
		var result waitReply
		call("wait", map[string]any{"session_ids": []string{id, id}, "wait_s": 5}, &result)
		if len(result.Done) != 1 || result.Done[0].ID != id {
			t.Fatal(result)
		}
	}
	if delegated != "" {
		var closed pb.CloseSessionResponse
		call("close", map[string]any{"session_id": delegated}, &closed)
		if !slices.Equal(closed.ClosingSessionIds, []string{delegated}) {
			t.Fatal(&closed)
		}
		waitClosed(delegated)
		return
	}
	var start pb.StartSessionResponse
	spawn := map[string]any{"host_id": "lab", "profile_key": "claude", "cwd": dir, "parent_id": parent}
	call("spawn_session", spawn, &start)
	id := start.Session.SessionId
	if id == "" || start.Session.ParentId != parent {
		t.Fatal(&start)
	}
	waitIdle := func(id string) {
		t.Helper()
		eventually(t, func() bool {
			var list pb.GetSnapshotResponse
			call("list_sessions", nil, &list)
			return slices.ContainsFunc(list.Sessions, func(row *pb.Session) bool {
				return row.SessionId == id && row.Phase == pb.SessionPhase_SESSION_PHASE_IDLE
			})
		})
	}
	waitIdle(id)
	var sent submission
	call("send_message", map[string]any{"session_id": id, "text": "hello", "attachments": []map[string]any{
		{"filename": "../../escape?", "data": "AP8="}, {"filename": "..", "data": "YWJj"},
	}}, &sent)
	if uuid.Validate(sent.InputID) != nil || sent.State == "" {
		t.Fatal(sent)
	}
	var pending *pb.Interaction
	var input pb.GetInputResponse
	eventually(t, func() bool {
		call("get_input", map[string]any{"session_id": id, "input_id": sent.InputID}, &input)
		if input.State != pb.InputState_INPUT_STATE_TAKEN || input.TurnId == "" {
			return false
		}
		var list pb.GetSnapshotResponse
		call("list_sessions", nil, &list)
		for _, s := range list.Sessions {
			if s.SessionId == id && len(s.PendingInteractions) == 1 && s.ActiveTurnId == input.TurnId {
				pending = s.PendingInteractions[0]
				return true
			}
		}
		return false
	})
	for name, want := range map[string][]byte{sent.InputID + "-0-escape": {0, 255}, sent.InputID + "-1-file": []byte("abc")} {
		got, err := os.ReadFile(filepath.Join(attach, id+"-0", name))
		if err != nil || !bytes.Equal(got, want) {
			t.Fatal(name, got, err)
		}
	}
	var quota pb.GetQuotaResponse
	call("get_quota", nil, &quota)
	if len(quota.Accounts) != 1 || quota.Accounts[0].Label != "claude" {
		t.Fatal(&quota)
	}
	var diff pb.GetDiffResponse
	call("get_diff", map[string]any{"session_id": id, "files_only": true}, &diff)
	if diff.Diff.Branch != "trunk" || len(diff.Diff.Files) != 1 || diff.Diff.Files[0].Path != "file" || diff.Diff.UnifiedDiff != "" {
		t.Fatal(&diff)
	}
	call("answer_interaction", map[string]any{"session_id": id, "provider_request_id": pending.ProviderRequestId, "approve_plan": false}, new(pb.AnswerInteractionResponse))
	call("cancel_turn", map[string]any{"session_id": id, "turn_id": input.TurnId}, new(pb.CancelTurnResponse))
	var page pb.GetEventsResponse
	eventually(t, func() bool {
		call("get_events", map[string]any{"session_id": id}, &page)
		return slices.ContainsFunc(page.Events, func(e *pb.SessionEvent) bool {
			return e.TurnId == input.TurnId && e.GetTurnLifecycle() != nil && !e.GetTurnLifecycle().Started
		})
	})
	if !slices.ContainsFunc(page.Events, func(e *pb.SessionEvent) bool {
		m := e.GetMessage()
		return m.GetText() == "hello" && len(m.Attachments) == 2 && m.Attachments[0].Filename == "../../escape?" && m.Attachments[0].SizeBytes == 2
	}) {
		t.Fatal(&page)
	}
	first := page.Events[0]
	call("get_events", map[string]any{"session_id": id, "limit": 1}, &page)
	if len(page.Events) != 1 || !proto.Equal(page.Events[0], first) || !page.HasMore {
		t.Fatal(&page)
	}
	closing := []string{id}
	if _, ok := transport.(*mcp.StreamableClientTransport); ok {
		var poll waitReply
		call("wait", map[string]any{"wait_s": 0}, &poll)
		if !slices.Equal(poll.NeedsInput, []string{parent}) {
			t.Fatal(poll)
		}
		spawn["parent_id"] = id
		call("spawn_session", spawn, &start)
		if start.Session.ParentId != id {
			t.Fatal("stale MCP parent", &start)
		}
		waitIdle(start.Session.SessionId)
		closing = append(closing, start.Session.SessionId)
	}
	var closed pb.CloseSessionResponse
	call("close_session", map[string]any{"session_id": id, "include_children": true}, &closed)
	slices.Sort(closing)
	slices.Sort(closed.ClosingSessionIds)
	if !slices.Equal(closed.ClosingSessionIds, closing) {
		t.Fatal(&closed)
	}
	if start.Session.SessionId != id {
		waitClosed(start.Session.SessionId)
		return
	}
	var list pb.GetSnapshotResponse
	eventually(t, func() bool {
		call("list_sessions", map[string]any{"include_ended": false}, &list)
		return len(list.Sessions) == 1 && list.Sessions[0].SessionId == parent
	})
	for _, limit := range []int{0, 1} {
		call("list_sessions", map[string]any{"include_ended": true, "ended_limit": limit}, &list)
		if len(list.Sessions) != 1+limit {
			t.Fatal("ended limit", limit, &list)
		}
	}
}

func TestUnpublishedWorktreeCleanup(t *testing.T) {
	replayEnv(t)
	for _, stage := range []string{"failed open", "mid checkout"} {
		t.Run(stage, func(t *testing.T) {
			dir := gitRepo(t)
			p := profile(t, "agy", "fault_signin_split_open")
			s := newStack(t, []driver.Profile{p}, nil)
			marker := filepath.Join(dir, "held")
			if stage == "mid checkout" {
				git(t, dir, "config", "filter.hold.smudge", "touch '"+marker+"'; sleep 30; cat")
			}
			launch, err := s.StartSession(t.Context(), connect.NewRequest(&pb.StartSessionRequest{HostId: "host", ProfileKey: p.Key, Cwd: dir, CreateWorktree: true}))
			check(t, err)
			id := launch.Msg.Session.SessionId
			if stage == "mid checkout" {
				eventually(t, func() bool { _, err := os.Stat(marker); return err == nil })
				run := snapshot(t, s).Sessions[0]
				if run.Phase != pb.SessionPhase_SESSION_PHASE_STARTING {
					t.Fatal(run)
				}
				_, err := os.Stat(filepath.Join(dir, ".skid-worktrees", run.SessionId))
				check(t, err)
				_, err = s.CloseSession(t.Context(), connect.NewRequest(&pb.CloseSessionRequest{SessionId: run.SessionId}))
				check(t, err)
			}
			if stage == "failed open" {
				if reason := failedStart(t, s, id); !strings.Contains(reason, "sign-in") {
					t.Fatal(reason)
				}
			} else {
				eventually(t, func() bool { return session(t, s, id).Phase == pb.SessionPhase_SESSION_PHASE_ENDED })
			}
			eventually(t, func() bool {
				trees, err := os.ReadDir(filepath.Join(dir, ".skid-worktrees"))
				return err == nil && len(trees) == 0 && !strings.Contains(git(t, dir, "worktree", "list", "--porcelain"), ".skid-worktrees")
			})
		})
	}
}

func TestStopReceiptWaitsForExitReport(t *testing.T) {
	replayEnv(t)
	// Delay just the reply. The hub has committed the exit and can already wake.
	release := make(chan struct{}, 1)
	defer close(release)
	stopped := make(chan string, 1)
	hook := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case rpc.WorkerServiceReportCommandResultProcedure, rpc.WorkerServiceReportEventsProcedure:
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				r.Body = io.NopCloser(bytes.NewReader(body))
				if r.URL.Path == rpc.WorkerServiceReportCommandResultProcedure {
					var q pb.ReportCommandResultRequest
					if err := proto.Unmarshal(body, &q); err != nil {
						t.Error(err)
					}
					if strings.HasPrefix(q.CommandId, "stop:") {
						stopped <- q.CommandId
					}
					break
				}
				var q pb.ReportEventsRequest
				if err := proto.Unmarshal(body, &q); err != nil {
					t.Error(err)
				}
				for _, e := range q.Events {
					if e.GetSessionExited() == nil || e.Incarnation != 0 {
						continue
					}
					r.Header.Set("Accept-Encoding", "identity")
					rec := httptest.NewRecorder()
					next.ServeHTTP(rec, r)
					<-release
					var response pb.ReportEventsResponse
					if err := proto.Unmarshal(rec.Body.Bytes(), &response); err != nil || rec.Code != 200 {
						t.Error(err, rec.Code)
					}
					response.FencedSessionIds = append(response.FencedSessionIds, e.SessionId)
					data, err := proto.Marshal(&response)
					if err != nil {
						t.Error(err)
					}
					w.Header().Set("Content-Type", rec.Header().Get("Content-Type"))
					_, _ = w.Write(data)
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	}
	p := profile(t, "claude", "fault_idle", "fault_wake")
	s := newStack(t, []driver.Profile{p}, hook)
	r, err := s.StartSession(t.Context(), connect.NewRequest(&pb.StartSessionRequest{HostId: "host", ProfileKey: p.Key, Cwd: t.TempDir()}))
	check(t, err)
	id := r.Msg.Session.SessionId
	eventually(t, func() bool { return session(t, s, id).NativeId != "" })
	_, err = s.CloseSession(t.Context(), connect.NewRequest(&pb.CloseSessionRequest{SessionId: id}))
	check(t, err)
	eventually(t, func() bool { return session(t, s, id).Phase == pb.SessionPhase_SESSION_PHASE_ENDED })
	inc := session(t, s, id).Incarnation
	completedTurn(t, s, id, sendTurn(t, s, id, "wake", "", nil))
	if len(stopped) != 0 {
		t.Fatal("stop receipt before exit acknowledgement")
	}
	release <- struct{}{}
	eventually(t, func() bool { return len(stopped) > 0 })
	if cmd := <-stopped; cmd != "stop:"+id+":0" {
		t.Fatal(cmd)
	}
	turn := sendTurn(t, s, id, "still here", "", nil)
	eventually(t, func() bool { return session(t, s, id).ActiveTurnId == turn })
	journal := filepath.Join(s.cache, "skid", "pgids", id+"-")
	if _, err := os.Stat(journal + "0"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("old journal retained", err)
	}
	_, err = os.Stat(journal + strconv.FormatInt(inc, 10))
	check(t, err)
}

func TestUnlimitedTreeAndClosingAncestor(t *testing.T) {
	replayEnv(t)
	p := profile(t, "claude", "fault_idle", "fault_idle", "fault_wake_high", "fault_wake_clear", "fault_idle")
	initial, drop := context.WithCancel(t.Context())
	defer drop()
	resume := make(chan struct{})
	var closing atomic.Bool
	hold, release := context.WithCancel(t.Context())
	defer release()
	s := newStack(t, []driver.Profile{p}, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if closing.Load() && r.URL.Path == rpc.WorkerServiceReportEventsProcedure {
				<-hold.Done()
			}
			if r.URL.Path == rpc.WorkerServiceOpenCommandStreamProcedure {
				if initial.Err() == nil {
					r = r.WithContext(initial)
				} else {
					select {
					case <-resume:
					case <-t.Context().Done():
						return
					case <-time.After(15 * time.Second):
						t.Error("reconnect not released")
						return
					}
				}
			}
			next.ServeHTTP(w, r)
		})
	})
	dir := t.TempDir()
	start := func(parent string) (string, error) {
		q := connect.NewRequest(&pb.StartSessionRequest{HostId: "host", ProfileKey: p.Key, Cwd: dir, ParentId: parent})
		r, err := s.StartSession(t.Context(), q)
		if err != nil {
			return "", err
		}
		if r.Msg.Session.ParentId != parent {
			t.Fatal("wrong parent", r.Msg)
		}
		return r.Msg.Session.SessionId, nil
	}
	closeTree := func(root string, count int) {
		r, err := s.CloseSession(t.Context(), connect.NewRequest(&pb.CloseSessionRequest{SessionId: root, IncludeChildren: true}))
		check(t, err)
		if len(r.Msg.ClosingSessionIds) != count {
			t.Fatal(r.Msg)
		}
	}
	root, err := start("")
	check(t, err)
	dormant, err := start(root)
	check(t, err)
	eventually(t, func() bool { return session(t, s, root).NativeId != "" && session(t, s, dormant).NativeId != "" })
	closeTree(root, 2)
	eventually(t, func() bool {
		return session(t, s, root).Phase == pb.SessionPhase_SESSION_PHASE_ENDED && session(t, s, dormant).Phase == pb.SessionPhase_SESSION_PHASE_ENDED
	})
	var turn string
	for _, effort := range []string{"high", ""} {
		completedTurn(t, s, root, sendTurn(t, s, root, "wake", "", &effort))
		if row := session(t, s, root); row.Effort != effort {
			t.Fatal(row)
		}
		turn = sendTurn(t, s, root, "still here", "", nil)
		eventually(t, func() bool { return session(t, s, root).ActiveTurnId == turn })
		if effort != "" {
			closeTree(root, 1)
			eventually(t, func() bool { return session(t, s, root).Phase == pb.SessionPhase_SESSION_PHASE_ENDED })
		}
	}
	started := session(t, s, root).ActiveTurnStartedAtUnixMs
	drop()
	eventually(t, func() bool { return !snapshot(t, s).Hosts[0].Online })
	close(resume)
	eventually(t, func() bool { return snapshot(t, s).Hosts[0].Online })
	if restored := session(t, s, root); restored.ActiveTurnId != turn || restored.ActiveTurnStartedAtUnixMs != started {
		t.Fatal("reconnect lost active turn", restored)
	}
	parent := root
	for range 5 {
		parent, err = start(parent)
		check(t, err)
	}
	for range 13 {
		_, err = start(root)
		check(t, err)
	}
	// Hold exits so the root is still closing when the dormant child tries to wake.
	closing.Store(true)
	closeTree(root, 19)
	if _, err = start(parent); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatal("start under closing ancestor", err)
	}
	if _, err = s.SendMessage(t.Context(), connect.NewRequest(steer(dormant, "", "wake"))); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatal("wake under closing ancestor", err)
	}
	release()
	eventually(t, func() bool {
		for _, sess := range snapshot(t, s).Sessions {
			if sess.Phase != pb.SessionPhase_SESSION_PHASE_ENDED {
				return false
			}
		}
		return true
	})
}

func TestQuotaFailover(t *testing.T) {
	replayEnv(t)
	first, second := configuredProfile(t, "agy", "", "fault_signed_out_probe", ""), profile(t, "agy")
	first.Label, second.Label = "primary", "secondary"
	// Serve starts polling on first registration. Start that same poller only
	// once both real workers are in the candidate set for its first sweep.
	h := openHub(t)
	mux := http.NewServeMux()
	mux.Handle(rpc.NewWorkerServiceHandler(h))
	mux.Handle(rpc.NewSkidServiceHandler(hub.Admin{Hub: h}))
	s := frontStack(t, mux)
	s.addWorker(t, "host", []driver.Profile{first})
	s.addWorker(t, "secondary", []driver.Profile{second})
	s.waitProfiles(t, "host", 1)
	s.waitProfiles(t, "secondary", 1)
	go h.RunQuota(t.Context())
	eventually(t, func() bool {
		q := snapshot(t, s).Usage.Accounts
		return len(q) == 1 && q[0].ProfileKey == first.Key && q[0].Label == "primary" && q[0].Reading != nil && len(spawns(t, first)) >= 3
	})
	runs := spawns(t, first)
	if runs[0].Argv[0] != "models" || runs[1].Argv[0] != "usage" || runs[2].Argv[0] != "models" {
		t.Fatal("missing quota sign-out re-probe", runs)
	}
}

func TestFailedInitialTurnCleanup(t *testing.T) {
	replayEnv(t)
	p := profile(t, "codex", "fault_initial_turn")
	s := newStack(t, []driver.Profile{p}, nil)
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	check(t, err)
	inputID := uuid.NewString()
	_, err = s.StartSession(t.Context(), connect.NewRequest(&pb.StartSessionRequest{
		InputId: inputID, HostId: "host", ProfileKey: p.Key, Cwd: cwd, Attachments: []*pb.AttachmentUpload{{Filename: "file", Data: []byte("attachment")}},
	}))
	check(t, err)
	id := snapshot(t, s).Sessions[0].SessionId
	eventually(t, func() bool { return getInput(t, s, "", inputID).State == pb.InputState_INPUT_STATE_REFUSED })
	if in := getInput(t, s, "", inputID); in.State != pb.InputState_INPUT_STATE_REFUSED || in.SessionId != id || in.TurnId != "" || !strings.Contains(in.RefusalReason, "rejected initial attachment") {
		t.Fatal(in)
	}
	if row := session(t, s, id); row.Phase != pb.SessionPhase_SESSION_PHASE_IDLE || row.NativeId == "" {
		t.Fatal(row)
	}
	r, err := s.GetInput(t.Context(), connect.NewRequest(&pb.GetInputRequest{InputId: inputID, IncludePayload: true}))
	check(t, err)
	if string(r.Msg.Payload.Attachments[0].Data) != "attachment" {
		t.Fatal(r.Msg)
	}
	_, err = s.CloseSession(t.Context(), connect.NewRequest(&pb.CloseSessionRequest{SessionId: id}))
	check(t, err)
	eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(s.cache, "skid", "attach", id+"-0"))
		return errors.Is(err, os.ErrNotExist)
	})
}
