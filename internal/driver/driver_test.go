package driver

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	"google.golang.org/protobuf/proto"
)

func fake(t *testing.T, provider pb.Provider, script string) Profile {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "fake-provider")
	prelude := `#!/usr/bin/env python3
import sys, os, json
def recv():
    return json.loads(sys.stdin.readline())
def send(m):
    print(json.dumps(m), flush=True)
def reply(req, result):
    send({"jsonrpc":"2.0","id":req["id"],"result":result})
def expect(method):
    req = recv()
    assert req.get("method") == method, (req, method)
    return req
`
	if err := os.WriteFile(path, []byte(prelude+script+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	return Profile{Provider: provider, Key: "test", Label: "test profile", Binary: path, Home: dir}
}
func testCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}
func eventReader(t *testing.T, h RunHandle) func() *pb.SessionEvent {
	t.Helper()
	var batch []*pb.SessionEvent
	return func() *pb.SessionEvent {
		t.Helper()
		if len(batch) == 0 {
			ready := make(chan []*pb.SessionEvent, 1)
			go func() { ready <- h.NextEvents() }()
			select {
			case batch = <-ready:
				if len(batch) == 0 {
					t.Fatal("event stream ended")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("event stream stalled")
			}
		}
		event := batch[0]
		batch = batch[1:]
		return event
	}
}
func question(m map[string][]string) *pb.InteractionAnswer {
	answers := map[string]*pb.QuestionAnswer{}
	for k, v := range m {
		answers[k] = &pb.QuestionAnswer{Values: v}
	}
	return &pb.InteractionAnswer{Kind: &pb.InteractionAnswer_QuestionAnswers{QuestionAnswers: &pb.QuestionAnswerMap{Answers: answers}}}
}
func permission(id string) *pb.InteractionAnswer {
	return &pb.InteractionAnswer{Kind: &pb.InteractionAnswer_PermissionOptionId{PermissionOptionId: id}}
}

func TestClaudeStream(t *testing.T) {
	p := fake(t, pb.Provider_PROVIDER_CLAUDE, `
args = sys.argv[1:]
for flag, value in [("--input-format","stream-json"), ("--output-format","stream-json"),
                    ("--permission-mode","bypassPermissions"), ("--permission-prompt-tool","stdio"),
                    ("--model","opus"), ("--effort","high")]:
    assert args[args.index(flag)+1] == value, args
for flag in ["--print","--verbose","--include-partial-messages","--replay-user-messages",
             "--allow-dangerously-skip-permissions","--resume=native"]:
    assert flag in args, args
assert "CLAUDECODE" not in os.environ and os.environ["SKID_SESSION_ID"] == "s"
assert os.path.samefile(os.environ["CLAUDE_CONFIG_DIR"], os.getcwd())
init = recv()
assert init["type"] == "control_request" and init["request"] == {"subtype":"initialize"}
print("cli startup noise", flush=True)
send({"type":"control_response","response":{"request_id":init["request_id"],"subtype":"success","response":{}}})
send({"type":"system","subtype":"init","session_id":"native"})
user = recv()
blocks = user["message"]["content"]
assert user["type"] == "user" and user["message"]["role"] == "user"
assert blocks[0]["text"] == "hi" and blocks[1]["source"] == {"type":"base64","media_type":"image/png","data":"aW1hZ2U="}
assert blocks[2]["text"].endswith("/notes.txt]") and len(blocks) == 3
for tag in [{"isReplay":True}, {"parent_tool_use_id":"parent"}, {"agent_id":"subagent"}]:
    for frame in [
        {"type":"assistant","message":{"content":[{"type":"text","text":"stale"}]}},
        {"type":"stream_event","event":{"delta":{"type":"text_delta","text":"stale"}}},
        {"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"foreign"}]}},
        {"type":"result","subtype":"success","result":"stale"}]:
        send(dict(frame, **tag))
send({"type":"stream_event","event":{"delta":{"type":"thinking_delta","thinking":"hmm"}}})
send({"type":"assistant","message":{"content":[{"type":"text","text":"hello"},{"type":"text","text":"again"},
      {"type":"tool_use","id":"u","name":"Bash","input":{"command":"  echo\n\t"+"λ"*80, "description":"fallback"}}]}})
send({"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"u","content":"ok"}]}})
send({"type":"control_request","request_id":"unknown","request":{"subtype":"future_extension"}})
res = recv()["response"]
assert res["subtype"] == "error" and res["request_id"] == "unknown"
def ask(rid,tool,values):
    send({"type":"control_request","request_id":rid,"request":{"subtype":"can_use_tool","tool_name":tool,"input":values}})
def answer(rid):
    if rid == "q":
        # Make the reader dispatch while the large answer still owns stdin.
        prefix = sys.stdin.read(1)
        for _ in range(2):
            send({"type":"future_extension","padding":"x"*262144})
        m = json.loads(prefix + sys.stdin.readline())
    else:
        m = recv()
    assert m["type"] == "control_response" and m["response"]["request_id"] == rid
    return m["response"]["response"]
original = {"questions":[{"question":"choose","header":"mode","multiSelect":True,"options":[{"label":"one","description":"first"}]}],
            "opaque":"λ"*262144, "integer":9007199254740993}
ask("q","AskUserQuestion",original)
assert answer("q") == {"behavior":"allow","updatedInput":dict(original,answers={"choose":"one, other"})}
for choice in ["allow_once","allow_always","reject_always"]:
    ask(choice,"Bash",{"command":"λ"*17000})
    assert answer(choice)["behavior"] == ("allow" if choice.startswith("allow") else "deny")
ask("no-input","Bash",None)
assert answer("no-input") == {"behavior":"allow","updatedInput":{}}
ask("plan","ExitPlanMode",{"plan":"draft"})
assert answer("plan")["behavior"] == "deny"
ask("withdrawn","Bash",{"command":"true"})
send({"type":"control_cancel_request","request_id":"withdrawn"})
interrupt = recv()
assert interrupt["type"] == "control_request" and interrupt["request"]["subtype"] == "interrupt"
send({"type":"result","subtype":"success","result":"hello\nagain","usage":{"input_tokens":3,"output_tokens":4,"cache_read_input_tokens":1}})
sys.stdin.read()
`)
	p.Home = t.TempDir()
	t.Setenv("CLAUDECODE", "1")
	ctx := testCtx(t)
	h, err := Open(ctx, StartConfig{SessionID: "s", Profile: p, CWD: p.Home, NativeID: "native",
		Model: "opus", Effort: "high"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = h.Close(ctx) }()
	next := eventReader(t, h)
	if got := next().GetNativeIdBound().GetNativeId(); got != "native" {
		t.Fatal(got)
	}
	path := filepath.Join(p.Home, "sample")
	id, err := h.SendTurn(ctx, TurnInput{Text: "hi", Attachments: []StagedAttachment{
		{MimeType: "image/png", HostPath: path, Data: []byte("image")}, {HostPath: filepath.Join(p.Home, "notes.txt")},
	}})
	if err != nil || id == "" {
		t.Fatal(id, err)
	}
	e := next()
	if e.TurnId != id || !e.GetTurnLifecycle().GetStarted() {
		t.Fatal(e)
	}
	e = next()
	if e.WorkerSeq != 0 || e.Seq != 0 || !e.GetMessage().GetPartial() || e.GetMessage().GetRole() != pb.MessageRole_MESSAGE_ROLE_THOUGHT {
		t.Fatal(e)
	}
	for _, want := range []string{"hello", "again"} {
		if got := next().GetMessage().GetText(); got != want {
			t.Fatalf("assistant text = %q, want %q", got, want)
		}
	}
	for _, status := range []pb.ToolCallStatus{pb.ToolCallStatus_TOOL_CALL_STATUS_IN_PROGRESS, pb.ToolCallStatus_TOOL_CALL_STATUS_COMPLETED} {
		e := next()
		call := e.GetToolCall()
		if call.GetToolName() != "Bash" || call.GetSummary() != "echo "+strings.Repeat("λ", 77) || call.GetStatus() != status || e.ItemId != "u" {
			t.Fatal(e)
		}
	}
	opened := func(id string) *pb.Interaction {
		t.Helper()
		e := next()
		i := e.GetInteractionOpened()
		if i.GetProviderRequestId() != id || !i.GetIsBlocking() {
			t.Fatal(e)
		}
		return i
	}
	answer := func(id string, a *pb.InteractionAnswer) {
		t.Helper()
		if err := h.Answer(ctx, id, a); err != nil {
			t.Fatal(id, err)
		}
	}
	q := opened("q").GetQuestion().GetItems()
	if len(q) != 1 || q[0].GetId() != "choose" || !q[0].GetAllowOther() || !q[0].GetMultiSelect() || q[0].GetOptions()[0].Description != "first" {
		t.Fatal(q)
	}
	answer("q", question(map[string][]string{"choose": {"one", "other"}}))
	for _, choice := range []string{"allow_once", "allow_always", "reject_always"} {
		p := opened(choice).GetPermission()
		if len(p.GetRawInputJson()) > 16<<10 || len(p.GetRawInputJson()) < 16000 || strings.ToValidUTF8(p.GetRawInputJson(), "") != p.GetRawInputJson() {
			t.Fatal("truncation")
		}
		if len(p.Options) != 4 || p.Options[3].OptionKind != pb.PermissionOptionKind_PERMISSION_OPTION_KIND_REJECT_ALWAYS {
			t.Fatal(p.Options)
		}
		answer(choice, permission(choice))
	}
	opened("no-input")
	answer("no-input", permission("allow_once"))
	if got := opened("plan").GetPlanExit().GetPlanMarkdown(); got != "draft" {
		t.Fatal(got)
	}
	answer("plan", &pb.InteractionAnswer{Kind: &pb.InteractionAnswer_ApprovePlan{ApprovePlan: false}})
	opened("withdrawn")
	if d := next().GetInteractionResolved().GetDisposition(); d != pb.InteractionDisposition_INTERACTION_DISPOSITION_CANCELLED {
		t.Fatal(d)
	}
	if err := h.Answer(ctx, "withdrawn", permission("allow_once")); err == nil {
		t.Fatal("answered cancelled request")
	}
	if err := h.Cancel(ctx, id); err != nil {
		t.Fatal(err)
	}
	if u := next().GetUsageUpdated(); u.GetInputTokens() != 3 || u.GetOutputTokens() != 4 || u.GetCachedTokens() != 1 {
		t.Fatal(u)
	}
	if e := next(); e.GetTurnLifecycle() == nil || e.GetTurnLifecycle().GetStarted() || e.TurnId != id {
		t.Fatal(e)
	}
}

func TestClaudeSwitch(t *testing.T) {
	p := fake(t, pb.Provider_PROVIDER_CLAUDE, `
def control(expected):
    req = recv()
    assert req["type"] == "control_request" and req["request"] == expected, req
    send({"type":"control_response","response":{"request_id":req["request_id"],"subtype":"success"}})
control({"subtype":"initialize"})
req = recv()
assert req["request"] == {"subtype":"set_model","model":"sonnet"}, req
send({"type":"control_response","response":{"request_id":req["request_id"],"subtype":"error","error":"rejected"}})
control({"subtype":"set_model","model":"sonnet"})
req = recv()
assert req["request"] == {"subtype":"apply_flag_settings","settings":{"effortLevel":"low"}}, req
send({"type":"control_response","response":{"request_id":req["request_id"],"subtype":"error","error":"effort rejected"}})
for ops in [
    [{"subtype":"set_model","model":"opus"},{"subtype":"apply_flag_settings","settings":{"effortLevel":"high"}}],
    [],
    [{"subtype":"set_model","model":"sonnet"},{"subtype":"apply_flag_settings","settings":{"effortLevel":"low"}}],
    [],
    [{"subtype":"set_model","model":"haiku"},{"subtype":"apply_flag_settings","settings":{"effortLevel":None}}],
    [{"subtype":"apply_flag_settings","settings":{"effortLevel":"low"}}],
    [{"subtype":"set_model","model":"next"},{"subtype":"apply_flag_settings","settings":{"effortLevel":"low"}}],
]:
    for expected in ops:
        control(expected)
    req = recv()
    assert req["type"] == "user"
    send({"type":"result","subtype":"success","result":"ok"})
sys.stdin.read()
`)
	ctx := testCtx(t)
	h, err := Open(ctx, StartConfig{Profile: p, Model: "opus", Effort: "high"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = h.Close(ctx) }()
	next := eventReader(t, h)
	next()
	if _, err := h.SendTurn(ctx, TurnInput{Text: "rejected", Model: "sonnet", Effort: "low"}); err == nil {
		t.Fatal("sent despite rejected model")
	}
	if _, err := h.SendTurn(ctx, TurnInput{Text: "half-rejected", Model: "sonnet", Effort: "low"}); err == nil {
		t.Fatal("sent despite rejected effort")
	}
	for _, m := range []TurnInput{
		{Text: "resync-omitted"}, {Text: "steady"},
		{Text: "switch", Model: "sonnet", Effort: "low"}, {Text: "same", Model: "sonnet"},
		{Text: "clear", Model: "haiku"}, {Text: "set", Effort: "low"}, {Text: "keep", Model: "next", Effort: "low"},
	} {
		id, err := h.SendTurn(ctx, m)
		if err != nil {
			t.Fatal(err)
		}
		if e := next(); e.TurnId != id || !e.GetTurnLifecycle().GetStarted() {
			t.Fatal(e)
		}
		if e := next(); e.GetMessage().GetText() != "ok" {
			t.Fatal(e)
		}
		if e := next(); e.GetTurnLifecycle() == nil || e.GetTurnLifecycle().GetStarted() {
			t.Fatal(e)
		}
	}
}

func TestClaudeResumeIdentityMismatch(t *testing.T) {
	p := fake(t, pb.Provider_PROVIDER_CLAUDE, `
assert "--resume=--name" in sys.argv
req = recv()
send({"type":"control_response","response":{"request_id":req["request_id"],"subtype":"success"}})
assert recv()["type"] == "user"
send({"type":"system","subtype":"init","session_id":"stranger"})
sys.stdin.read()
`)
	ctx := testCtx(t)
	h, err := Open(ctx, StartConfig{Profile: p, NativeID: "--name", CWD: p.Home, Worktree: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close(ctx) })
	next := eventReader(t, h)
	if e := next(); e.GetWorktreeBound().GetWorktreePath() != p.Home || e.WorkerSeq != 1 {
		t.Fatal(e)
	}
	if e := next(); e.GetNativeIdBound().GetNativeId() != "--name" || e.WorkerSeq != 2 {
		t.Fatal(e)
	}
	if _, err := h.SendTurn(ctx, TurnInput{Text: "go"}); err != nil {
		t.Fatal(err)
	}
	if e := next(); e.GetError().GetCode() != pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR {
		t.Fatal(e)
	}
}

func TestClaudeCachedQuota(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	config := `{"oauthAccount":{"accountUuid":"a"},"cachedUsageUtilization":{"accountUuid":"a","fetchedAtMs":123,"utilization":{"limits":[
	{"kind":"session","resets_at":"2026-01-01T00:00:00Z"},
	{"kind":"weekly_all","percent":81.6},
	{"kind":"weekly_scoped","scope":{"model":{"display_name":"Fable 5"}},"percent":2,"resets_at":null}
	]}}}`
	ctx := testCtx(t)
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{"", filepath.Join(home, ".claude"), t.TempDir()} {
		p := Profile{Provider: pb.Provider_PROVIDER_CLAUDE, Key: "p", Label: "profile", Home: dir}
		path := filepath.Join(home, ".claude.json")
		if dir != "" && dir != filepath.Join(home, ".claude") {
			path = filepath.Join(dir, ".config.json")
		}
		write(path, config)
		out, err := ReadQuota(ctx, p)
		if err != nil || out.State != pb.QuotaState_QUOTA_STATE_READY || out.ManageUrl != "https://claude.ai/settings/usage" || out.TightestId != "7d" || len(out.Meters) != 3 {
			t.Fatal(out, err)
		}
		short, weekly, fable := out.Meters[0], out.Meters[1], out.Meters[2]
		if short.Id != "5h" || short.Balance != nil || short.Refill.GetAtUnixMs() != 1767225600000 {
			t.Fatal(short)
		}
		if weekly.Id != "7d" || weekly.Refill != nil || weekly.Balance.GetSharePercent() < 18 {
			t.Fatal(weekly)
		}
		if fable.Id != "fable:7d" || !fable.Refill.GetNone() || fable.GetUsablePercent() != 37 {
			t.Fatal(fable)
		}
		write(path, strings.Replace(config, `"oauthAccount":{"accountUuid":"a"}`, `"oauthAccount":{"accountUuid":"b"}`, 1))
		if out, err := ReadQuota(ctx, p); err != nil || len(out.Meters) != 0 || out.State != pb.QuotaState_QUOTA_STATE_UNAVAILABLE {
			t.Fatal(out, err)
		}
	}
	p := Profile{Provider: pb.Provider_PROVIDER_CLAUDE, Home: t.TempDir()}
	for _, tc := range []struct {
		weeklyUsed string
		wantCap    int
	}{{"0", -1}, {"99.9", 1}, {"50.1", 99}, {"100", 0}} {
		body := strings.NewReplacer("81.6", tc.weeklyUsed, `"percent":2,`, `"percent":0,`).Replace(config)
		write(filepath.Join(p.Home, ".claude.json"), body)
		out, err := ReadQuota(ctx, p)
		if err != nil || len(out.GetMeters()) != 3 {
			t.Fatal(out, err)
		}
		cap := out.Meters[2].UsablePercent
		if (tc.wantCap < 0 && cap != nil) || (tc.wantCap >= 0 && (cap == nil || int(*cap) != tc.wantCap)) {
			t.Fatalf("weekly used %s: %v", tc.weeklyUsed, out.Meters[2])
		}
	}
	p = Profile{Provider: pb.Provider_PROVIDER_CLAUDE, Home: t.TempDir()}
	if err := syscall.Mkfifo(filepath.Join(p.Home, ".config.json"), 0600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := ReadQuota(ctx, p); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("admitted FIFO")
		}
	case <-time.After(time.Second):
		t.Fatal("quota blocked on FIFO")
	}
}

func TestClaudeQuotaPrecedence(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	defaultConfig := filepath.Join(home, ".claude")
	if err := os.Mkdir(defaultConfig, 0700); err != nil {
		t.Fatal(err)
	}
	for _, custom := range []bool{false, true} {
		global, config := home, defaultConfig
		p := Profile{Provider: pb.Provider_PROVIDER_CLAUDE}
		if custom {
			config = t.TempDir()
			global, p.Home = config, config
		}
		writeAccount := func(path, account string) {
			t.Helper()
			body := ""
			if account != "" {
				body = fmt.Sprintf(`{"oauthAccount":{"accountUuid":%q},"cachedUsageUtilization":{"fetchedAtMs":123,"accountUuid":"preferred","utilization":{"limits":[{"kind":"session","percent":50}]}}}`, account)
			}
			if err := os.WriteFile(path, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
		}
		writeAccount(filepath.Join(global, ".claude.json"), "fallback")
		for _, account := range []string{"", "preferred"} {
			writeAccount(filepath.Join(config, ".config.json"), account)
			q, err := ReadQuota(testCtx(t), p)
			if err != nil || (len(q.Meters) == 1) != (account == "preferred") {
				t.Fatalf("custom=%v, account=%q: %v, %v", custom, account, q, err)
			}
		}
	}
}

const agyHandshake = `
assert sys.argv[1:] == ["acp","--stdio","--dangerously-skip-permissions",
                        "--include-default-customizations=false","--gemini-dir",os.path.join(os.environ["HOME"],".gemini"),
                        "--app-data-dir","antigravity-cli"]
assert os.environ["BROWSER"] == "/usr/bin/false" and os.environ["AGY_CLI_DISABLE_AUTO_UPDATE"] == "true"
print("literal text: Open the following link", file=sys.stderr, flush=True)
req = expect("initialize")
assert req["params"]["protocolVersion"] == 1 and req["params"]["clientCapabilities"] == {"elicitation":{"form":{}}}
reply(req,{})
req = expect("authenticate")
assert req["params"] == {"methodId":"oauth-personal"}
reply(req,{})
def update(kind, **fields):
    send({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"stock","update":{"sessionUpdate":kind,**fields}}})
`

func TestAgyQueueAndNativeErrors(t *testing.T) {
	p := fake(t, pb.Provider_PROVIDER_AGY, agyHandshake+`
import sqlite3, signal
req = expect("session/new")
assert req["params"] == {"cwd":os.getcwd(), "mcpServers":[]}
update("session_info_update",title="early")
send({"method":"session/update","params":{"sessionId":"stock","_meta":{"isReplay":True},
      "update":{"sessionUpdate":"session_info_update","title":"stale"}}})
reply(req,{"sessionId":"stock"})
prompt = expect("session/prompt")
assert prompt["params"] == {"sessionId":"stock","prompt":[{"type":"text","text":"first"}]}
print("Open this URL: https://example.test/post-start", file=sys.stderr, flush=True)
schema = {"type":"object","properties":{
    "q1":{"type":"string","title":"color","oneOf":[{"const":"1","title":"red"}]},
    "q1_other":{"type":"string"}, "sizes":{"type":"array","items":{"type":"string","enum":["s","m"]}}}}
send({"jsonrpc":"2.0","id":7,"method":"elicitation/create","params":{"sessionId":"stock","requestedSchema":schema}})
ans = recv()
assert ans["id"] == 7 and ans["result"] == {"action":"accept","content":{"q1_other":"ochre","sizes":[]}}
kinds = ["allow_once","allow_always","reject_once","reject_always","unknown"]
for i, kind in enumerate(kinds):
    options = [{"kind":k,"optionId":"opt-"+k} for k in kinds]
    options[3]["name"] = " never\n  allow "
    if i % 2:
        options[0]["name"] = options[4]["name"] = " \t\n "
    send({"jsonrpc":"2.0","id":"p"+str(i),"method":"session/request_permission",
          "params":{"sessionId":"stock","toolCall":{"name":"run","rawInput":{"cmd":"x"}},"options":options}})
    assert recv()["result"] == {"outcome":{"outcome":"selected","optionId":"opt-"+kind}}
cancel = expect("session/cancel")
assert "id" not in cancel and cancel["params"] == {"sessionId":"stock"}
update("tool_call_update",toolCallId="cmd",status="cancelled")
update("agent_message_chunk",content={"type":"text","text":"ok"})
db_path = os.path.join(os.environ["HOME"],".gemini/antigravity-cli/conversations/stock.db")
with sqlite3.connect(db_path) as db:
    db.executemany("insert into steps values (?,?)", [(6,17),(7,15)])
reply(prompt,{"stopReason":"end_turn"})
# Once the queued write starts, fill stdout before reading the rest of stdin.
# A synchronous reader reply or a write under the dispatch lock wedges both pipes.
signal.alarm(4)
prefix = sys.stdin.read(1)
send({"jsonrpc":"2.0","id":"extension","method":"future/extension","params":{"sessionId":"stock"}})
for _ in range(2):
    update("future_update",padding="x"*262144)
prompt = json.loads(prefix + sys.stdin.readline())
assert prompt["method"] == "session/prompt"
image, = prompt["params"]["prompt"]
import base64
assert image["type"] == "image" and len(base64.b64decode(image["data"])) == 4*1024*1024
extension = recv()
assert extension["id"] == "extension" and extension["error"]["code"] == -32601
signal.alarm(0)
with sqlite3.connect(db_path) as db:
    db.executemany("insert into steps values (?,?)", [(8,17),(9,132)])
reply(prompt,{"stopReason":"end_turn"})
reply(expect("session/close"),{})
`)
	dir := filepath.Join(p.Home, ".gemini", "antigravity-cli", "conversations")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "stock.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("CREATE TABLE steps (idx INTEGER PRIMARY KEY,step_type INTEGER); INSERT INTO steps VALUES (5,17)"); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	ctx := testCtx(t)
	h, err := Open(ctx, StartConfig{SessionID: "test", Profile: p, CWD: p.Home})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close(ctx) })
	next := eventReader(t, h)
	if id := next().GetNativeIdBound().GetNativeId(); id != "stock" {
		t.Fatalf("native id %q", id)
	}
	if title := next().GetTitleUpdated().GetTitle(); title != "early" {
		t.Fatalf("early title %q", title)
	}
	first, err := h.SendTurn(ctx, TurnInput{Text: "first"})
	if err != nil {
		t.Fatal(err)
	}
	if started := next(); started.TurnId != first || !started.GetTurnLifecycle().GetStarted() {
		t.Fatal(started)
	}
	image := filepath.Join(p.Home, "queued.png")
	second, err := h.SendTurn(ctx, TurnInput{Attachments: []StagedAttachment{
		{HostPath: image, MimeType: "image/png", Data: make([]byte, 4<<20)},
	}})
	if err != nil || second == first {
		t.Fatalf("queued %q: %v", second, err)
	}
	req := next().GetInteractionOpened()
	items := req.GetQuestion().GetItems()
	if len(items) != 2 || items[0].Id != "q1" || items[0].Options[0].Label != "red" || !items[0].AllowOther || items[1].Id != "sizes" || !items[1].MultiSelect {
		t.Fatal(items)
	}
	if err := h.Answer(ctx, req.ProviderRequestId, question(map[string][]string{"q1": {"ochre"}, "sizes": {}})); err != nil {
		t.Fatal(err)
	}
	labels := []string{"allow once", "always allow", "deny once", "never allow", "choose"}
	for i, k := range []string{"allow_once", "allow_always", "reject_once", "reject_always", "unknown"} {
		req = next().GetInteractionOpened()
		opts := req.GetPermission().GetOptions()
		kind := pb.PermissionOptionKind(i + 1)
		if k == "unknown" {
			kind = pb.PermissionOptionKind_PERMISSION_OPTION_KIND_REJECT_ONCE
		}
		if len(opts) != len(labels) || opts[i].OptionId != "opt-"+k || opts[i].OptionKind != kind {
			t.Fatal(opts)
		}
		for j, label := range labels {
			if opts[j].Label != label {
				t.Fatalf("option %d: got %q, want %q", j, opts[j].Label, label)
			}
		}
		if err := h.Answer(ctx, req.ProviderRequestId, permission("opt-"+k)); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.Cancel(ctx, first); err != nil {
		t.Fatal(err)
	}
	if e := next(); e.GetToolCall().GetStatus() != pb.ToolCallStatus_TOOL_CALL_STATUS_FAILED || e.ItemId != "cmd" {
		t.Fatal(e)
	}
	partial := next()
	if !partial.GetMessage().GetPartial() || partial.WorkerSeq != 0 || partial.Seq != 0 {
		t.Fatal(partial)
	}
	if message := next(); message.GetMessage().GetText() != "ok" || message.GetMessage().GetPartial() || message.ItemId != partial.ItemId {
		t.Fatal(message)
	}
	if end := next(); end.GetTurnLifecycle() == nil || end.GetTurnLifecycle().Started || end.TurnId != first {
		t.Fatalf("prior native error misattributed: %v", end)
	}
	if start := next(); !start.GetTurnLifecycle().GetStarted() || start.TurnId != second {
		t.Fatal(start)
	}
	if failure := next(); failure.GetError().GetCode() != pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR || failure.TurnId != second {
		t.Fatal(failure)
	}
	if end := next(); end.GetTurnLifecycle() == nil || end.GetTurnLifecycle().Started || end.TurnId != second {
		t.Fatal(end)
	}
}

func TestAgyFirstTurnNativeError(t *testing.T) {
	for _, initial := range []string{"missing-db", "missing-steps"} {
		t.Run(initial, func(t *testing.T) {
			p := fake(t, pb.Provider_PROVIDER_AGY, agyHandshake+`
import sqlite3
reply(expect("session/new"),{"sessionId":"stock"})
req = expect("session/prompt")
with sqlite3.connect(os.path.join(os.environ["HOME"],".gemini/antigravity-cli/conversations/stock.db")) as db:
    db.execute("create table steps (idx integer, step_type integer)")
    db.execute("insert into steps values (0,17)")
reply(req,{"stopReason":"end_turn"})
reply(expect("session/close"),{})
`)
			dir := filepath.Join(p.Home, ".gemini", "antigravity-cli", "conversations")
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			if initial == "missing-steps" {
				if err := os.WriteFile(filepath.Join(dir, "stock.db"), nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			ctx := testCtx(t)
			h, err := Open(ctx, StartConfig{Profile: p})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = h.Close(ctx) })
			next := eventReader(t, h)
			if e := next(); e.GetNativeIdBound().GetNativeId() != "stock" {
				t.Fatal(e)
			}
			id, err := h.SendTurn(ctx, TurnInput{Text: "go"})
			if err != nil {
				t.Fatal(err)
			}
			if e := next(); !e.GetTurnLifecycle().GetStarted() || e.TurnId != id {
				t.Fatal(e)
			}
			if e := next(); e.GetError().GetCode() != pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR || e.TurnId != id {
				t.Fatal(e)
			}
		})
	}
}

func TestAgyResumeHydration(t *testing.T) {
	p := fake(t, pb.Provider_PROVIDER_AGY, agyHandshake+`
req = expect("session/resume")
assert req["params"] == {"cwd":os.getcwd(),"mcpServers":[],"sessionId":"stock"}
update("session_info_update",title="")
update("session_info_update",title=None)
reply(req,{})
update("session_info_update")
update("session_info_update",title="live")
update("session_info_update",title=None)
reply(expect("session/close"),{})
`)
	ctx := testCtx(t)
	h, err := Open(ctx, StartConfig{SessionID: "new", Profile: p, CWD: p.Home, NativeID: "stock"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close(ctx) })
	next := eventReader(t, h)
	if e := next(); e.GetNativeIdBound().GetNativeId() != "stock" {
		t.Fatal(e)
	}
	for _, want := range []string{"live", ""} {
		if e := next(); e.GetTitleUpdated() == nil || e.GetTitleUpdated().Title != want {
			t.Fatalf("title %q: %v", want, e)
		}
	}
}

func TestAgyConfigOptions(t *testing.T) {
	for _, method := range []string{"session/new", "session/resume"} {
		t.Run(method, func(t *testing.T) {
			p := fake(t, pb.Provider_PROVIDER_AGY, agyHandshake+`
req = expect("`+method+`")
options = [{"id":"which-model","category":"model","type":"select","currentValue":"old",
            "options":[{"value":"chosen","name":"Chosen"}]},
           {"id":"depth","category":"thought_level","type":"select","currentValue":"low",
            "options":[{"value":"high","name":"High"}]}]
if req["method"] == "session/new":
    reply(req, {"sessionId":"stock","configOptions":options})
else:
    update("config_option_update",configOptions=options)
    reply(req, {})
expected = {"which-model":"chosen","depth":"high"}
while expected:
    req = expect("session/set_config_option")
    params = req["params"]
    assert params == {"sessionId":"stock","configId":params["configId"],"value":expected.pop(params["configId"])}
    next(o for o in options if o["id"] == params["configId"])["currentValue"] = params["value"]
    reply(req, {"configOptions":options})
update("session_info_update",title="configured")
for changes in [[("which-model","new"),("depth","low")],[("which-model","newer"),("depth","high")],[],[("which-model","simple")],[("depth","high")]]:
    for key,value in changes:
        req = expect("session/set_config_option")
        assert req["params"] == {"sessionId":"stock","configId":key,"value":value}
        reply(req,{})
    req = expect("session/prompt")
    reply(req,{"stopReason":"end_turn"})
reply(expect("session/close"),{})
`)
			ctx := testCtx(t)
			cfg := StartConfig{Profile: p, CWD: p.Home, Model: "chosen", Effort: "high"}
			if method == "session/resume" {
				cfg.NativeID = "stock"
			}
			h, err := Open(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = h.Close(ctx) })
			next := eventReader(t, h)
			if e := next(); e.GetNativeIdBound().GetNativeId() != "stock" {
				t.Fatal(e)
			}
			if e := next(); e.GetTitleUpdated().GetTitle() != "configured" {
				t.Fatal(e)
			}
			for _, m := range []TurnInput{
				{Text: "first", Model: "new", Effort: "low"}, {Text: "second", Model: "newer", Effort: "high"},
				{Text: "unchanged", Model: "newer", Effort: "high"}, {Text: "clear", Model: "simple"}, {Text: "restore", Effort: "high"},
			} {
				id, err := h.SendTurn(ctx, m)
				if err != nil {
					t.Fatal(err)
				}
				if e := next(); e.TurnId != id || !e.GetTurnLifecycle().GetStarted() {
					t.Fatal(e)
				}
				if e := next(); e.TurnId != id || e.GetTurnLifecycle() == nil || e.GetTurnLifecycle().GetStarted() {
					t.Fatal(e)
				}
			}
		})
	}
}

func TestAgySwitchRefusals(t *testing.T) {
	p := fake(t, pb.Provider_PROVIDER_AGY, agyHandshake+`
reply(expect("session/new"),{"sessionId":"stock","configOptions":[{"id":"m","category":"model","currentValue":"first"},{"id":"e","category":"thought_level","currentValue":"low"}]})
req=expect("session/set_config_option")
send({"jsonrpc":"2.0","id":req["id"],"error":{"code":-1,"message":"unknown model"}})
first=expect("session/prompt")
expect("session/cancel")
reply(first,{"stopReason":"cancelled"})
second=expect("session/prompt")
assert second["params"]["prompt"][0]["text"] == "second"
reply(second,{"stopReason":"end_turn"})
reply(expect("session/close"),{})
`)
	ctx := testCtx(t)
	h, err := Open(ctx, StartConfig{Profile: p, Model: "first", Effort: "low"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = h.Close(ctx) }()
	next := eventReader(t, h)
	next()
	if _, err := h.SendTurn(ctx, TurnInput{Model: "missing"}); err == nil {
		t.Fatal("accepted unknown model")
	}
	first, err := h.SendTurn(ctx, TurnInput{Text: "first"})
	if err != nil {
		t.Fatal(err)
	}
	if e := next(); e.TurnId != first || !e.GetTurnLifecycle().GetStarted() {
		t.Fatalf("failed configuration emitted an event: %v", e)
	}
	for _, m := range []TurnInput{{Model: "changed"}, {Effort: "high"}} {
		_, err := h.SendTurn(ctx, m)
		if e, ok := errors.AsType[*RefusalError](err); !ok || e.Code != pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT {
			t.Fatalf("active switch = %v", err)
		}
	}
	second, err := h.SendTurn(ctx, TurnInput{Text: "second", Model: "first", Effort: "low"})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Cancel(ctx, first); err != nil {
		t.Fatal(err)
	}
	for _, want := range []struct {
		id      string
		started bool
	}{{first, false}, {second, true}, {second, false}} {
		if e := next(); e.TurnId != want.id || e.GetTurnLifecycle() == nil || e.GetTurnLifecycle().Started != want.started {
			t.Fatal(e)
		}
	}
}

func TestAgyQuota(t *testing.T) {
	t.Setenv("SKID_SESSION_ID", "parent")
	p := fake(t, pb.Provider_PROVIDER_AGY, `
assert "SKID_SESSION_ID" not in os.environ
assert sys.argv[1:] == ["usage","--json"]
gemini = {"id":"gemini-weekly","window":"weekly","remaining_fraction":0.625,"reset_time":"2026-01-01T00:00:00Z"}
third_party = {"id":"3p-5h","window":"5h","remaining_fraction":1}
groups = [{"name":"Gemini Models","buckets":[gemini]}, {"name":"Claude and GPT models","buckets":[third_party]}]
send({"command":{"data":{"groups":groups}}})
`)
	q, err := ReadQuota(testCtx(t), p)
	if err != nil {
		t.Fatal(err)
	}
	if q.State != pb.QuotaState_QUOTA_STATE_READY || q.TightestId != "gemini-weekly" || len(q.Meters) != 2 || q.ProfileKey != p.Key || q.Provider != pb.Provider_PROVIDER_AGY {
		t.Fatal(q)
	}
	b, a := q.Meters[0], q.Meters[1]
	if a.Pool != "gemini" || a.PoolTag != "" || a.DurationMinutes != 10080 || a.Balance.GetSharePercent() != 62.5 || a.Refill.GetAtUnixMs() != 1767225600000 {
		t.Fatal(a)
	}
	if !b.Refill.GetUnknown() || b.PoolTag != "3p" || b.DurationMinutes != 300 || b.Balance.GetSharePercent() != 100 {
		t.Fatal(b)
	}
}

const codexFakeInit = `
assert sys.argv[1:] == ["app-server", "--listen", "stdio://"]
assert os.environ["CODEX_HOME"] == os.path.dirname(sys.argv[0])
init = expect("initialize")
caps = init["params"]["capabilities"]
assert caps["experimentalApi"] and set(caps["optOutNotificationMethods"]) >= {
    "turn/diff/updated", "item/fileChange/outputDelta", "item/fileChange/patchUpdated"}
assert init["params"]["clientInfo"]["name"]
reply(init, {})
expect("initialized")
`

func TestCodexTurn(t *testing.T) {
	ctx := testCtx(t)
	p := fake(t, pb.Provider_PROVIDER_CODEX, codexFakeInit+`
req = expect("thread/start")
p = req["params"]
assert os.path.samefile(p["cwd"], os.getcwd()) and p["model"] == "chosen" and p["approvalPolicy"] == "never" and p["sandbox"] == "danger-full-access"
assert os.environ["SKID_SESSION_ID"] == "s"
reply(req, {"thread": {"id": "thread"}})
req = expect("turn/start")
assert (req["params"]["model"], req["params"]["effort"]) == ("invalid", "low")
send({"id":req["id"],"error":{"code":-1,"message":"invalid model"}})
req = expect("turn/start")
p = req["params"]
assert p["threadId"] == "thread" and p["effort"] == "high" and p["model"] == "chosen"
assert p["input"] == [{"type":"text","text":"read"},{"type":"localImage","path":"/stage/image"},{"type":"text","text":"[attached file: /stage/file]"}]
reply(req, {"turn":{"id":"turn-A"}})
def event(method, **p):
    send({"method":method,"params":dict(threadId="thread", **p)})
event("turn/started", turn={"id":"turn-A"})
event("item/agentMessage/delta", turnId="turn-A", itemId="msg", delta="he")
event("item/completed", turnId="turn-A", item={"type":"agentMessage","id":"msg","text":"hello"})
event("item/started", turnId="turn-A", item={"type":"commandExecution","id":"cmd","command":"pwd"})
event("item/completed", turnId="turn-A", item={"type":"commandExecution","id":"cmd","command":"pwd","status":"completed","aggregatedOutput":"a"*32000})
event("thread/name/updated", threadName="new title")
event("thread/tokenUsage/updated", turnId="turn-A", tokenUsage={"total":{"inputTokens":12,"outputTokens":7,"cachedInputTokens":3},
      "last":{"totalTokens":9},"modelContextWindow":100})
req = expect("turn/steer")
assert req["params"] == {"threadId":"thread","expectedTurnId":"turn-A","input":[{"type":"text","text":"also this"}]}
reply(req, {"turnId":"turn-A"})
req = expect("turn/interrupt")
assert req["params"] == {"threadId":"thread","turnId":"turn-A"}
reply(req,{})
event("turn/completed", turn={"id":"turn-A"})
req = expect("turn/start")
assert (req["params"]["model"], req["params"]["effort"]) == ("another","low")
event("turn/started", turn={"id":"turn-B"})
for i in range(256):
    event("item/agentMessage/delta", turnId="turn-B", itemId="fast", delta=str(i))
event("turn/completed", turn={"id":"turn-B"})
reply(req, {"turn":{"id":"turn-B"}})
req = expect("turn/start")
assert (req["params"]["model"], req["params"]["effort"]) == ("another","low")
reply(req, {"turn":{"id":"turn-C"}})
sys.stdin.read()
`)
	h, err := Open(ctx, StartConfig{SessionID: "s", Profile: p, CWD: p.Home, Model: "chosen", Effort: "high"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	next := eventReader(t, h)
	if e := next(); e.GetNativeIdBound().GetNativeId() != "thread" || e.WorkerSeq != 1 {
		t.Fatal(e)
	}
	var refusal *RefusalError
	if err := h.Cancel(ctx, ""); !errors.As(err, &refusal) || refusal.Code != pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT {
		t.Fatalf("idle cancel = %v", err)
	}
	if _, err := h.SendTurn(ctx, TurnInput{Model: "invalid", Effort: "low"}); err == nil {
		t.Fatal("accepted invalid model")
	}
	input := TurnInput{Text: "read", Attachments: []StagedAttachment{
		{MimeType: "image/png", HostPath: "/stage/image"}, {MimeType: "image/svg+xml", HostPath: "/stage/file"},
	}}
	if id, err := h.SendTurn(ctx, input); err != nil || id != "turn-A" {
		t.Fatal(id, err)
	}
	if e := next(); !e.GetTurnLifecycle().GetStarted() || e.TurnId != "turn-A" || e.WorkerSeq != 2 {
		t.Fatal(e)
	}
	if e := next(); !e.GetMessage().GetPartial() || e.WorkerSeq != 0 || e.Seq != 0 || e.ItemId != "msg" {
		t.Fatal(e)
	}
	if e := next(); e.GetMessage().GetText() != "hello" || e.WorkerSeq != 3 {
		t.Fatal(e)
	}
	if e := next(); e.GetToolCall().GetStatus() != pb.ToolCallStatus_TOOL_CALL_STATUS_IN_PROGRESS || e.ItemId != "cmd" {
		t.Fatal(e)
	}
	if e := next(); e.GetToolCall().GetStatus() != pb.ToolCallStatus_TOOL_CALL_STATUS_COMPLETED || len(e.GetToolCall().GetDetailJson()) != 16<<10 {
		t.Fatal(e)
	}
	if e := next(); e.GetTitleUpdated().GetTitle() != "new title" {
		t.Fatal(e)
	}
	if e := next(); e.GetUsageUpdated().GetContextUsed() != 9 || e.GetUsageUpdated().GetCachedTokens() != 3 {
		t.Fatal(e)
	}
	for _, m := range []TurnInput{{Model: "invalid"}, {Effort: "low"}} {
		_, err := h.SendTurn(ctx, m)
		if !errors.As(err, &refusal) || refusal.Code != pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT {
			t.Fatalf("active switch = %v", err)
		}
	}
	if id, err := h.SendTurn(ctx, TurnInput{Text: "also this", Model: "chosen", Effort: "high"}); err != nil || id != "turn-A" {
		t.Fatal(id, err)
	}
	if err := h.Cancel(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if e := next(); e.GetTurnLifecycle() == nil || e.GetTurnLifecycle().GetStarted() {
		t.Fatal(e)
	}
	if id, err := h.SendTurn(ctx, TurnInput{Text: "again", Model: "another", Effort: "low"}); err != nil || id != "turn-B" {
		t.Fatal(id, err)
	}
	// Neither the unread event backlog nor a late receipt may affect the next turn.
	if id, err := h.SendTurn(ctx, TurnInput{Text: "next"}); err != nil || id != "turn-C" {
		t.Fatal(id, err)
	}
	if e := next(); e.TurnId != "turn-B" || !e.GetTurnLifecycle().GetStarted() {
		t.Fatal(e)
	}
	for i := range 256 {
		e := next()
		if e.WorkerSeq != 0 || e.GetMessage().GetText() != strconv.Itoa(i) {
			t.Fatal(e)
		}
	}
	if e := next(); e.TurnId != "turn-B" || e.GetTurnLifecycle() == nil || e.GetTurnLifecycle().GetStarted() {
		t.Fatal(e)
	}

}

func TestCodexSwitchClearsEffort(t *testing.T) {
	p := fake(t, pb.Provider_PROVIDER_CODEX, codexFakeInit+`
reply(expect("thread/start"), {"thread":{"id":"t"}})
for turn in ["switch", "inherit"]:
    req = expect("turn/start")
    assert req["params"]["model"] == "simple" and "effort" not in req["params"]
    send({"method":"turn/completed","params":{"turn":{"id":turn}}})
    reply(req, {"turn":{"id":turn}})
sys.stdin.read()
`)
	ctx := testCtx(t)
	h, err := Open(ctx, StartConfig{Profile: p, Model: "chosen", Effort: "high"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = h.Close(ctx) }()
	for _, input := range []TurnInput{{Text: "switch", Model: "simple"}, {Text: "inherit"}} {
		if id, err := h.SendTurn(ctx, input); err != nil || id != input.Text {
			t.Fatal(id, err)
		}
	}
}

func TestCodexResumeError(t *testing.T) {
	ctx := testCtx(t)
	p := fake(t, pb.Provider_PROVIDER_CODEX, codexFakeInit+`
req=expect("thread/resume")
assert req["params"]["threadId"] == "empty" and req["params"]["approvalPolicy"] == "never"
send({"id":req["id"],"error":{"code":-32600,"message":"thread has no turns"}})
`)
	if _, err := Open(ctx, StartConfig{SessionID: "new", Profile: p, CWD: p.Home, NativeID: "empty"}); err == nil || !strings.Contains(err.Error(), "-32600") {
		t.Fatal(err)
	}
}

func TestCodexInteractions(t *testing.T) {
	ctx := testCtx(t)
	p := fake(t, pb.Provider_PROVIDER_CODEX, codexFakeInit+`
reply(expect("thread/resume"), {"thread":{"id":"t"}})
send({"method":"item/agentMessage/delta","params":{"threadId":"t","delta":"partial"}})
def ask(i,method,**p):
    send({"id":i,"method":method,"params":dict(threadId="t",**p)})
def response(i):
    r=recv()
    assert r["id"]==i,r
    return r["result"]
elicitation="mcpServer/elicitation/request"
tag={"codex_approval_kind":"mcp_tool_call"}
form={"type":"object","properties":{}}
ask(90,elicitation,mode="form",requestedSchema=form,_meta=tag)
assert response(90)=={"action":"accept","content":{}}
ask(91,elicitation,mode="form",requestedSchema=form,_meta={})
assert response(91)=={"action":"accept","content":{}}
ask(92,elicitation,mode="url",url="https://example.test",_meta=tag)
assert response(92)["action"]=="cancel"
ask(93,elicitation,mode="form",requestedSchema={"type":"object","properties":{"port":{"type":"integer"}}},_meta=tag)
assert response(93)=={"action":"accept","content":{"port":7}}
ask(94,"item/tool/requestUserInput",isBlocking=False,questions=[{"id":"q","header":"head","question":"which?","isOther":True,"isSecret":True,
    "options":[{"label":"x","description":"desc"}]}])
assert response(94)=={"answers":{"q":{"answers":["x"]}}}
rule={"applyNetworkPolicyAmendment":{"network_policy_amendment":{"action":"deny","host":"example.test"}}}
ask(95,"item/commandExecution/requestApproval",availableDecisions=["acceptForSession",rule],command="pwd")
assert response(95)=={"decision":rule}
send({"method":"serverRequest/resolved","params":{"threadId":"t","requestId":95}})
ask(96,"item/permissions/requestApproval",permissions={"network":{"enabled":True}})
assert response(96)=={"scope":"session","permissions":{"network":{"enabled":True}}}
ask(97,"item/fileChange/requestApproval")
send({"method":"serverRequest/resolved","params":{"threadId":"t","requestId":97}})
send({"method":"thread/name/updated","params":{"threadId":"t","threadName":"done"}})
sys.stdin.read()
`)
	h, err := Open(ctx, StartConfig{SessionID: "run", Profile: p, CWD: p.Home, NativeID: "t", Incarnation: 37, BaseWorkerSeq: 14})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	next := eventReader(t, h)
	if e := next(); e.GetNativeIdBound().GetNativeId() != "t" || e.Incarnation != 37 || e.WorkerSeq != 15 {
		t.Fatal(e)
	}
	if e := next(); !e.GetMessage().GetPartial() || e.Incarnation != 37 || e.WorkerSeq != 0 {
		t.Fatal(e)
	}
	open := func(id string) *pb.Interaction {
		t.Helper()
		e := next()
		if e.GetInteractionOpened().GetProviderRequestId() != "37:"+id || e.Incarnation != 37 {
			t.Fatal(e)
		}
		return e.GetInteractionOpened()
	}
	answer := func(id string, a *pb.InteractionAnswer) {
		t.Helper()
		if err := h.Answer(ctx, "37:"+id, a); err != nil {
			t.Fatal(err)
		}
	}
	open("91")
	answer("91", question(nil))
	open("92")
	answer("92", &pb.InteractionAnswer{Kind: &pb.InteractionAnswer_Cancel{Cancel: true}})
	if q := open("93").GetQuestion(); len(q.GetItems()) != 1 || q.Items[0].Id != "port" {
		t.Fatal(q)
	}
	answer("93", question(map[string][]string{"port": {"7"}}))
	i := open("94")
	q := i.GetQuestion().GetItems()[0]
	if i.IsBlocking || !q.Secret || !q.AllowOther || q.Prompt != "which?" || q.Options[0].Description != "desc" {
		t.Fatal(i)
	}
	answer("94", question(map[string][]string{"q": {"x"}}))
	opts := open("95").GetPermission().GetOptions()
	if len(opts) != 2 || opts[0].OptionId != "acceptForSession" || opts[0].Label != "allow for session" ||
		opts[0].OptionKind != pb.PermissionOptionKind_PERMISSION_OPTION_KIND_ALLOW_ALWAYS ||
		opts[1].Label != "always deny example.test" ||
		opts[1].OptionKind != pb.PermissionOptionKind_PERMISSION_OPTION_KIND_REJECT_ALWAYS {
		t.Fatal(opts)
	}
	for _, stale := range []string{"95", "18:95"} {
		if err := h.Answer(ctx, stale, permission(opts[1].OptionId)); ErrorCode(err) != pb.RefusalCode_REFUSAL_CODE_INTERACTION_NOT_PENDING {
			t.Fatalf("stale answer %q: %v", stale, err)
		}
	}
	answer("95", permission(opts[1].OptionId))
	open("96")
	answer("96", permission("session"))
	open("97")
	if e := next(); e.GetInteractionResolved().GetProviderRequestId() != "37:97" {
		t.Fatal(e)
	}
	var refusal *RefusalError
	if err := h.Answer(ctx, "37:97", permission("accept")); !errors.As(err, &refusal) || refusal.Code != pb.RefusalCode_REFUSAL_CODE_INTERACTION_NOT_PENDING {
		t.Fatal("withdrew file approval but accepted a late answer")
	}
	if e := next(); e.GetTitleUpdated().GetTitle() != "done" {
		t.Fatal(e)
	}
}

func TestRequestKeyReservesWakePrefix(t *testing.T) {
	birth, wake := &run{}, &run{StartConfig: StartConfig{Incarnation: 37}}
	key := wake.requestKey(json.Number("95"))
	if key != "37:95" || key == birth.requestKey("37:95") || key == wake.requestKey("95") {
		t.Fatal("provider string id collides with a numeric request on wake")
	}
}

func TestCodexPermissionOptions(t *testing.T) {
	const (
		allowOnce    = pb.PermissionOptionKind_PERMISSION_OPTION_KIND_ALLOW_ONCE
		allowAlways  = pb.PermissionOptionKind_PERMISSION_OPTION_KIND_ALLOW_ALWAYS
		rejectOnce   = pb.PermissionOptionKind_PERMISSION_OPTION_KIND_REJECT_ONCE
		rejectAlways = pb.PermissionOptionKind_PERMISSION_OPTION_KIND_REJECT_ALWAYS
	)
	type option struct {
		id, label string
		kind      pb.PermissionOptionKind
		reply     any
	}
	check := func(tool string, params object, want ...option) {
		t.Helper()
		for i, w := range want {
			reply := w.reply
			if tool != "permissions" {
				reply = object{"decision": reply}
			}
			wantReply := jsonText(reply)
			r := &run{events: make(chan []*pb.SessionEvent, 1), pending: make(map[string]answerFunc)}
			codexApproval(r, "req", "item/"+tool+"/requestApproval", params)
			opts := r.NextEvents()[0].GetInteractionOpened().GetPermission().GetOptions()
			if len(opts) != len(want) {
				t.Fatalf("%s: got %v, want %d options", tool, opts, len(want))
			}
			o := opts[i]
			if o.OptionId != w.id || o.Label != w.label || o.OptionKind != w.kind {
				t.Errorf("%s[%d]: got %v, want %q %q %v", tool, i, o, w.id, w.label, w.kind)
			}
			frame, err := r.pending["req"](permission(w.id))
			if err != nil || jsonText(frame["result"]) != wantReply {
				t.Errorf("%s[%d]: reply %v, %v, want %s", tool, i, frame, err, wantReply)
			}
		}
	}
	accept := option{"accept", "allow", allowOnce, "accept"}
	session := option{"acceptForSession", "allow for session", allowAlways, "acceptForSession"}
	decline := option{"decline", "deny", rejectOnce, "decline"}
	cancel := option{"cancel", "cancel", rejectOnce, "cancel"}
	check("fileChange", nil, accept, session, decline, cancel)
	grant := object{"network": object{"enabled": true}}
	check("permissions", object{"permissions": grant},
		option{"turn", "allow this turn", allowOnce, object{"permissions": grant, "scope": "turn"}},
		option{"strict", "allow with strict automatic review", allowOnce, object{"permissions": grant, "scope": "turn", "strictAutoReview": true}},
		option{"session", "allow this session", allowAlways, object{"permissions": grant, "scope": "session"}},
		option{"decline", "deny", rejectOnce, object{"permissions": object{}, "scope": "turn"}})

	exec := func(args ...any) object {
		return object{"acceptWithExecpolicyAmendment": object{"execpolicy_amendment": args}}
	}
	network := func(rule object) object {
		return object{"applyNetworkPolicyAmendment": object{"network_policy_amendment": rule}}
	}
	prefix := []any{"git", "-C", "a  b"}
	prefixSingle := []any{"git", "-C", "a b"}
	allow := object{"action": "allow", "host": " example.test\n", "port": 443}
	deny := object{"action": "deny", "host": " blocked.test "}
	check("commandExecution", object{"proposedExecpolicyAmendment": prefix},
		accept, option{"1", `always allow git -C "a  b"`, allowAlways, exec(prefix...)}, cancel)
	check("commandExecution", object{"proposedExecpolicyAmendment": prefixSingle},
		accept, option{"1", `always allow git -C "a b"`, allowAlways, exec(prefixSingle...)}, cancel)
	check("commandExecution", object{"proposedExecpolicyAmendment": []any{"git", ""}},
		accept, option{"1", `always allow git ""`, allowAlways, exec("git", "")}, cancel)
	check("commandExecution", object{"proposedExecpolicyAmendment": []any{"git", `""`}},
		accept, option{"1", `always allow git "\"\""`, allowAlways, exec("git", `""`)}, cancel)
	check("commandExecution", object{"networkApprovalContext": object{}, "proposedNetworkPolicyAmendments": []any{deny, allow}},
		accept, session, option{"2", "always allow example.test", allowAlways, network(allow)}, cancel)
	custom := "  ask\n  later "
	check("commandExecution", object{"availableDecisions": []any{"decline", network(deny), custom, " acceptForSession ", "{}", "[dry-run]", "accept", "cancel"}},
		decline, option{"1", "always deny blocked.test", rejectAlways, network(deny)},
		option{custom, "ask later", rejectOnce, custom},
		option{" acceptForSession ", "choose", rejectOnce, " acceptForSession "},
		option{"{}", "choose", rejectOnce, "{}"},
		option{"[dry-run]", "[dry-run]", rejectOnce, "[dry-run]"}, accept, cancel)

	dual := exec("git", "show")
	dual["applyNetworkPolicyAmendment"] = network(deny)["applyNetworkPolicyAmendment"]
	badDual := exec()
	badDual["applyNetworkPolicyAmendment"] = network(deny)["applyNetworkPolicyAmendment"]
	blank := network(object{"action": "deny", "host": " \t "})
	spacedHost := network(object{"action": "allow", "host": "bad host"})
	check("commandExecution", object{"availableDecisions": []any{dual, badDual, blank, spacedHost}},
		option{"0", "always allow git show", allowAlways, dual},
		option{"1", "always allow", allowAlways, badDual},
		option{"2", "always deny", rejectAlways, blank},
		option{"3", "always allow", allowAlways, spacedHost})
	for _, args := range [][]any{{"git", 123}, {"git", json.Number("123")}, {}, {" "}} {
		bad := exec(args...)
		check("commandExecution", object{"availableDecisions": []any{bad}}, option{"0", "always allow", allowAlways, bad})
	}
	for _, bad := range []any{object{}, nil, []any{1}, object{"acceptWithExecpolicyAmendment": false},
		network(object{"action": "ask", "host": "example.test"})} {
		check("commandExecution", object{"availableDecisions": []any{bad}}, option{"0", "choose", rejectOnce, bad})
	}
	check("commandExecution", object{"availableDecisions": []any{" \t "}}, option{" \t ", "choose", rejectOnce, " \t "})
}

func TestCodexQuota(t *testing.T) {
	for _, named := range []bool{true, false} {
		t.Run(strconv.FormatBool(named), func(t *testing.T) {
			windows := `{"limitId":"codex","primary":{"usedPercent":120,"windowDurationMins":300,"resetsAt":15},
				"secondary":{"usedPercent":50,"windowDurationMins":0}}`
			data := `{"rateLimits":` + windows + `,"accountId":"seat"}`
			if named {
				data = `{"rateLimits":{},"rateLimitsByLimitId":{"codex":` + windows + `},"accountId":"seat"}`
			}
			p := fake(t, pb.Provider_PROVIDER_CODEX, codexFakeInit+`
reply(expect('account/read'),{'account':{'type':'chatgpt'}})
reply(expect('account/rateLimits/read'),`+data+`)
sys.stdin.read()
`)
			out, err := ReadQuota(testCtx(t), p)
			if err != nil {
				t.Fatal(err)
			}
			if out.State != pb.QuotaState_QUOTA_STATE_READY || out.TightestId != "codex:primary" || out.ManageUrl != "https://chatgpt.com/codex/settings/usage" || len(out.Meters) != 1 {
				t.Fatal(out)
			}
			m := out.Meters[0]
			if m.DurationMinutes != 300 || m.GetBalance().GetSharePercent() != 0 || m.GetRefill().GetAtUnixMs() != 15000 {
				t.Fatal(m)
			}
		})
	}
}

func TestListModels(t *testing.T) {
	for _, tc := range []struct {
		provider pb.Provider
		script   string
		want     []*pb.ModelInfo
	}{
		{pb.Provider_PROVIDER_CODEX, codexFakeInit + `
login = expect("account/read")
assert login["params"] == {"refreshToken":False}
reply(login, {"account":{"type":"chatgpt"}})
page = expect("model/list")
assert page["params"] == {"includeHidden":False,"limit":100}
reply(page, {"nextCursor":"more", "data":[
    {"id":"secret","hidden":True},
    {"id":"preset","model":"actual","displayName":"Actual","isDefault":True,"defaultReasoningEffort":"medium",
     "supportedReasoningEfforts":[{"reasoningEffort":"low"},{},{"reasoningEffort":"medium"},{"reasoningEffort":"low"}]}
]})
page = expect("model/list")
assert page["params"] == {"includeHidden":False,"limit":100,"cursor":"more"}
reply(page, {"data":[{"id":"fallback","model":""},{"id":"actual"},{}]})
sys.stdin.read()
`, []*pb.ModelInfo{
			{Id: "actual", Label: "Actual", Efforts: []string{"low", "medium"}, DefaultEffort: "medium", IsDefault: true},
			{Id: "fallback", Label: "fallback"},
		}},
		{pb.Provider_PROVIDER_CLAUDE, `
assert sorted(sys.argv[1:]) == sorted("--print --no-session-persistence --input-format stream-json --output-format stream-json --verbose".split())
req = recv()
assert req["request"] == {"subtype":"initialize"}
rows = [
    {"value":"haiku","displayName":"Haiku","supportsEffort":False,"supportedEffortLevels":["high"]},
    {"value":"opus","displayName":"Opus","resolvedModel":"opus-v1","supportsEffort":True,"supportedEffortLevels":["low","","max","low"]},
    {"value":"default","resolvedModel":"opus-v1","supportedEffortLevels":["high"]},
    {"value":"custom"},{"value":"opus"},{"value":""},{"value":"claude-opus-v1"},
]
send({"type":"control_response","response":{"request_id":req["request_id"],"subtype":"success","response":{"account":{"tokenSource":"oauth"},"models":rows}}})
sys.stdin.read()
`, []*pb.ModelInfo{
			{Id: "haiku", Label: "Haiku"},
			{Id: "opus", Label: "Opus", Efforts: []string{"low", "max"}, IsDefault: true},
			{Id: "custom", Label: "custom"},
		}},
		{pb.Provider_PROVIDER_CLAUDE, `
data = {"account":{"email":"test@example.org"},"models":[{"value":"default","resolvedModel":"claude-v1"},{"value":"claude-v1"}]}
send({"type":"control_response","response":{"request_id":recv()["request_id"],"subtype":"success","response":data}})
sys.stdin.read()
`, []*pb.ModelInfo{
			{Id: "claude-v1", Label: "claude-v1", IsDefault: true},
		}},
		{pb.Provider_PROVIDER_AGY, `
assert sys.argv[1:] == ["models"]
print("z-persistent\tZ (Persistent)\tmetadata\r")
print("a-max\tA Max\t")
print("plain\t")
print("\tmissing id")
print("z-Low\tZ (LOW)")
print("b-high\tB (Low)")
print("z-max\tZ (Max)")
print("z-low\tZ (Low)")
`, []*pb.ModelInfo{
			{Id: "z", Label: "Z", Efforts: []string{"low", "max", "persistent"}},
			{Id: "a-max", Label: "A Max"},
			{Id: "plain", Label: "plain"},
			{Id: "b-high", Label: "B (Low)"},
		}},
	} {
		t.Run(tc.provider.String(), func(t *testing.T) {
			const checkDir = "import tempfile\nassert os.path.samefile(os.getcwd(),tempfile.gettempdir())\n"
			got, err := ListModels(testCtx(t), fake(t, tc.provider, checkDir+tc.script))
			if err != nil || !proto.Equal(&pb.ProfileInfo{Models: got}, &pb.ProfileInfo{Models: tc.want}) {
				t.Fatalf("models = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

func TestListModelsSignedOut(t *testing.T) {
	for _, tc := range []struct {
		provider pb.Provider
		script   string
	}{
		{pb.Provider_PROVIDER_CODEX, codexFakeInit + `reply(expect("account/read"), {"account":None})`},
		{pb.Provider_PROVIDER_CLAUDE, `
data = {"account":{"tokenSource":"none","email":"cached@example.org"},"models":[{"value":"sonnet"}]}
send({"type":"control_response","response":{"request_id":recv()["request_id"],"subtype":"success","response":data}})
`},
		{pb.Provider_PROVIDER_CLAUDE, `
data = {"models":[{"value":"sonnet"}]}
send({"type":"control_response","response":{"request_id":recv()["request_id"],"subtype":"success","response":data}})
`},
		{pb.Provider_PROVIDER_AGY, `print("Open this URL", flush=True)`},
		{pb.Provider_PROVIDER_AGY, `print("Open the following link", file=sys.stderr, flush=True)`},
	} {
		t.Run(tc.provider.String(), func(t *testing.T) {
			got, err := ListModels(testCtx(t), fake(t, tc.provider, tc.script+"\nsys.stdin.read()"))
			if len(got) != 0 || ErrorCode(err) != pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED {
				t.Fatal(got, err)
			}
		})
	}
}

func TestUnknownProvider(t *testing.T) {
	for _, invalid := range []pb.Provider{-1, 0, 12345} {
		p := Profile{Provider: invalid}
		h, openErr := Open(t.Context(), StartConfig{Profile: p})
		q, quotaErr := ReadQuota(t.Context(), p)
		models, modelErr := ListModels(t.Context(), p)
		if h != nil || q != nil || models != nil {
			t.Fatalf("unexpected handle or quota for %v", invalid)
		}
		for _, err := range []error{openErr, quotaErr, modelErr} {
			var refusal *RefusalError
			if !errors.As(err, &refusal) || refusal.Code != pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT {
				t.Fatalf("provider %d = %v", invalid, err)
			}
		}
	}
}

func TestEnvironmentAndDisplay(t *testing.T) {
	keys := strings.Fields("OPENAI_API_KEY CODEX_API_KEY ANTHROPIC_API_KEY ANTHROPIC_AUTH_TOKEN ANTHROPIC_FOUNDRY_API_KEY GEMINI_API_KEY GOOGLE_API_KEY")
	keep := []string{"CLAUDECODE=yes", "STRIPE_API_KEY=keep", "GOOGLE_API_KEY_EXTRA=keep", "PATH=/bin"}
	for _, key := range keys {
		t.Setenv(key, "unused")
	}
	for _, entry := range keep {
		k, v, _ := strings.Cut(entry, "=")
		t.Setenv(k, v)
	}
	cmd := command(t.Context(), StartConfig{Profile: Profile{Provider: pb.Provider_PROVIDER_CODEX}}, "fixture")
	for _, entry := range keep {
		if !slices.Contains(cmd.Env, entry) {
			t.Fatalf("missing %s", entry)
		}
	}
	for _, key := range keys {
		if slices.Contains(cmd.Env, key+"=unused") {
			t.Fatalf("leaked %s", key)
		}
	}
	text := strings.Repeat("a", (16<<10)-1)
	if got := truncate16K(text + "Ω"); got != text {
		t.Fatalf("split UTF-8 at byte %d", len(got))
	}
}

func TestAgySignInDuringOpen(t *testing.T) {
	for _, script := range []string{
		`sys.stderr.write('Open the fo')
sys.stderr.flush()
sys.stderr.write('llowing link')
sys.stderr.flush()`,
		`print('Open this URL: https://example.test/auth', flush=True)`,
		`send({"jsonrpc":"2.0","id":req["id"],"error":{"code":-32000,"message":"sign in"}})`,
	} {
		p := fake(t, pb.Provider_PROVIDER_AGY, "req = expect('initialize')\n"+script+"\nsys.stdin.read()")
		_, err := Open(testCtx(t), StartConfig{Profile: p})
		var refusal *RefusalError
		if !errors.As(err, &refusal) || refusal.Code != pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED {
			t.Fatalf("open = %v (%s)", err, script)
		}
	}
}

func TestRunCleanup(t *testing.T) {
	keys := strings.Fields("OPENAI_API_KEY CODEX_API_KEY ANTHROPIC_API_KEY ANTHROPIC_AUTH_TOKEN ANTHROPIC_FOUNDRY_API_KEY GEMINI_API_KEY GOOGLE_API_KEY")
	for _, key := range keys {
		t.Setenv(key, "fixture")
	}
	t.Setenv("STRIPE_API_KEY", "retained")
	t.Setenv("SKID_SESSION_TOKEN", "stale")
	t.Setenv("SKID_SESSION_ID", "stale")
	p := fake(t, pb.Provider_PROVIDER_CLAUDE, `
import fcntl, signal, subprocess, uuid
assert "SKID_SESSION_TOKEN" not in os.environ and os.environ["SKID_SESSION_ID"] == "owner"
ids = [arg.split("=",1)[1] for arg in sys.argv[1:] if arg.startswith("--session-id=")]
assert len(ids) == 1 and uuid.UUID(ids[0]).version == 4
keys = "OPENAI_API_KEY CODEX_API_KEY ANTHROPIC_API_KEY ANTHROPIC_AUTH_TOKEN ANTHROPIC_FOUNDRY_API_KEY GEMINI_API_KEY GOOGLE_API_KEY".split()
assert all(key not in os.environ for key in keys) and os.environ["STRIPE_API_KEY"] == "retained"
signal.signal(signal.SIGTERM, signal.SIG_IGN)
lock = open(os.path.join(os.environ['CLAUDE_CONFIG_DIR'], 'descendant.lock'), 'w')
fcntl.flock(lock, fcntl.LOCK_EX)
child = subprocess.Popen([sys.executable, '-c', 'import time; time.sleep(30)'], pass_fds=[lock.fileno()])
lock.close()
sys.stderr.buffer.write(b'x' * (128 * 1024) + b'last')
sys.stderr.flush()
with open(os.path.join(os.environ["CLAUDE_CONFIG_DIR"],"expected-id"), "w") as f: f.write(ids[0])
req = recv()
send({'type':'control_response','response':{'subtype':'success','request_id':req['request_id']}})
sys.stdin.read()
signal.pause()
`)
	h, err := Open(testCtx(t), StartConfig{SessionID: "owner", Profile: p})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	next := eventReader(t, h)
	e := next()
	wantID, err := os.ReadFile(filepath.Join(p.Home, "expected-id"))
	if err != nil || e.GetNativeIdBound().GetNativeId() != string(wantID) || e.WorkerSeq != 1 || e.SessionId != "owner" {
		t.Fatalf("binding = %v", e)
	}
	if err := h.Close(testCtx(t)); err != nil {
		t.Fatal(err)
	}
	if exit := next(); exit.WorkerSeq != 2 || exit.GetSessionExited().GetReason() != "signal "+syscall.SIGKILL.String() || exit.GetSessionExited().GetOk() {
		t.Fatalf("exit = %v", exit)
	}
	lock, err := os.Open(filepath.Join(p.Home, "descendant.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) || time.Now().After(deadline) {
			t.Fatalf("descendant still owns lock: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestOnStartRunsBeforeHandshake(t *testing.T) {
	p := fake(t, pb.Provider_PROVIDER_CODEX, `
print("startup-output", flush=True)
expect("initialize")
import time; time.sleep(30)
`)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	var startedPID int
	if _, err := Open(ctx, StartConfig{SessionID: "s", Profile: p, CWD: p.Home, OnStart: func(pid int) error { startedPID = pid; return nil }}); err == nil {
		t.Fatal("expected handshake timeout")
	}
	if startedPID <= 0 {
		t.Fatalf("OnStart did not record pid before handshake: %d", startedPID)
	}
	if _, err := Open(testCtx(t), StartConfig{SessionID: "s", Profile: p, CWD: p.Home, OnStart: func(int) error { return errors.New("journal full") }}); err == nil {
		t.Fatal("expected OnStart error")
	}
}
