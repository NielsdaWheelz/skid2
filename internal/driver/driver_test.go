package driver

import (
	"context"
	"crypto/sha256"
	"database/sql"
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
)

func fake(t *testing.T, script string) Profile {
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
	return Profile{Key: "test", Label: "test profile", Binary: path, Home: dir}
}
func testCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}
func next(t *testing.T, h RunHandle) *pb.SessionEvent {
	t.Helper()
	select {
	case e, ok := <-h.Events():
		if !ok {
			t.Fatalf("event stream ended: %s", h.Stderr())
		}
		return e
	case <-time.After(3 * time.Second):
		t.Fatalf("event stream stalled: %s", h.Stderr())
		return nil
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
	p := fake(t, `
args = sys.argv[1:]
for flag, value in [("--input-format","stream-json"), ("--output-format","stream-json"),
                    ("--permission-mode","bypassPermissions"), ("--permission-prompt-tool","stdio"),
                    ("--model","opus"), ("--effort","high")]:
    assert args[args.index(flag)+1] == value, args
for flag in ["--print","--verbose","--include-partial-messages","--replay-user-messages",
             "--allow-dangerously-skip-permissions","--resume=native"]:
    assert flag in args, args
assert [args[i+1] for i, a in enumerate(args) if a == "--add-dir"] == ["/one", "/two"]
assert "CLAUDECODE" not in os.environ and os.environ["SKID_SESSION_TOKEN"] == "token"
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
      {"type":"tool_use","id":"u","name":"Bash","input":{"command":"true"}}]}})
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
	h, err := Claude.Resume(ctx, ResumeConfig{SessionID: "s", Profile: p, CWD: p.Home, NativeID: "native",
		Model: "opus", Effort: "high", AddDirs: []string{"/one", "/two"}, CallerToken: "token"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = Claude.Close(ctx, h) }()
	if got := next(t, h).GetNativeIdBound().GetNativeId(); got != "native" {
		t.Fatal(got)
	}
	path := filepath.Join(p.Home, "sample")
	if err := os.WriteFile(path, []byte("image"), 0600); err != nil {
		t.Fatal(err)
	}
	id, err := Claude.SendTurn(ctx, h, TurnInput{Text: "hi", Attachments: []StagedAttachment{
		{MimeType: "image/png", HostPath: path, SizeBytes: 5}, {HostPath: filepath.Join(p.Home, "notes.txt")},
	}})
	if err != nil || id == "" {
		t.Fatal(id, err)
	}
	e := next(t, h)
	if e.TurnId != id || !e.GetTurnLifecycle().GetStarted() {
		t.Fatal(e)
	}
	e = next(t, h)
	if e.WorkerSeq != 0 || e.Seq != 0 || !e.GetMessage().GetPartial() || e.GetMessage().GetRole() != pb.MessageRole_MESSAGE_ROLE_THOUGHT {
		t.Fatal(e)
	}
	for _, want := range []string{"hello", "again"} {
		if got := next(t, h).GetMessage().GetText(); got != want {
			t.Fatalf("assistant text = %q, want %q", got, want)
		}
	}
	for _, status := range []pb.ToolCallStatus{pb.ToolCallStatus_TOOL_CALL_STATUS_IN_PROGRESS, pb.ToolCallStatus_TOOL_CALL_STATUS_COMPLETED} {
		if e := next(t, h); e.GetToolCall().GetToolName() != "Bash" || e.GetToolCall().GetStatus() != status || e.ItemId != "u" {
			t.Fatal(e)
		}
	}
	opened := func(id string) *pb.Interaction {
		t.Helper()
		e := next(t, h)
		i := e.GetInteractionOpened()
		if i.GetProviderRequestId() != id || !i.GetIsBlocking() {
			t.Fatal(e)
		}
		return i
	}
	answer := func(id string, a *pb.InteractionAnswer, d pb.InteractionDisposition) {
		t.Helper()
		got, err := Claude.Answer(ctx, h, id, a)
		if got != d || err != nil {
			t.Fatal(id, got, err)
		}
		if e := next(t, h); e.GetInteractionResolved().GetDisposition() != d || e.GetInteractionResolved().GetProviderRequestId() != id {
			t.Fatal(e)
		}
	}
	q := opened("q").GetQuestion().GetItems()
	if len(q) != 1 || q[0].GetId() != "choose" || !q[0].GetAllowOther() || !q[0].GetMultiSelect() || q[0].GetOptions()[0].Description != "first" {
		t.Fatal(q)
	}
	answer("q", question(map[string][]string{"choose": {"one", "other"}}), answered)
	for _, choice := range []string{"allow_once", "allow_always", "reject_always"} {
		p := opened(choice).GetPermission()
		if len(p.GetRawInputJson()) > 16<<10 || len(p.GetRawInputJson()) < 16000 || strings.ToValidUTF8(p.GetRawInputJson(), "") != p.GetRawInputJson() {
			t.Fatal("truncation")
		}
		if len(p.Options) != 4 || p.Options[3].OptionKind != pb.PermissionOptionKind_PERMISSION_OPTION_KIND_REJECT_ALWAYS {
			t.Fatal(p.Options)
		}
		d := accepted
		if choice == "reject_always" {
			d = declined
		}
		answer(choice, permission(choice), d)
	}
	opened("no-input")
	answer("no-input", permission("allow_once"), accepted)
	if got := opened("plan").GetPlanExit().GetPlanMarkdown(); got != "draft" {
		t.Fatal(got)
	}
	answer("plan", &pb.InteractionAnswer{Kind: &pb.InteractionAnswer_ApprovePlan{ApprovePlan: false}}, declined)
	opened("withdrawn")
	if d := next(t, h).GetInteractionResolved().GetDisposition(); d != cancelled {
		t.Fatal(d)
	}
	if _, err := Claude.Answer(ctx, h, "withdrawn", permission("allow_once")); err == nil {
		t.Fatal("answered cancelled request")
	}
	if err := Claude.Cancel(ctx, h, id); err != nil {
		t.Fatal(err)
	}
	if u := next(t, h).GetUsageUpdated(); u.GetInputTokens() != 3 || u.GetOutputTokens() != 4 || u.GetCachedTokens() != 1 {
		t.Fatal(u)
	}
	if e := next(t, h); e.GetTurnLifecycle() == nil || e.GetTurnLifecycle().GetStarted() || e.TurnId != id {
		t.Fatal(e)
	}
}

func TestClaudeResumeIdentityMismatch(t *testing.T) {
	p := fake(t, `
assert "--resume=--name" in sys.argv
req = recv()
send({"type":"control_response","response":{"request_id":req["request_id"],"subtype":"success"}})
assert recv()["type"] == "user"
send({"type":"system","subtype":"init","session_id":"stranger"})
sys.stdin.read()
`)
	ctx := testCtx(t)
	h, err := Claude.Resume(ctx, ResumeConfig{Profile: p, NativeID: "--name"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = Claude.Close(ctx, h) })
	if e := next(t, h); e.GetNativeIdBound().GetNativeId() != "--name" {
		t.Fatal(e)
	}
	if _, err := Claude.SendTurn(ctx, h, TurnInput{Text: "go"}); err != nil {
		t.Fatal(err)
	}
	if e := next(t, h); e.GetError().GetCode() != pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR {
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
		p := Profile{Key: "p", Label: "profile", Home: dir}
		path := filepath.Join(home, ".claude.json")
		if dir != "" && dir != filepath.Join(home, ".claude") {
			path = filepath.Join(dir, ".config.json")
		}
		write(path, config)
		out, err := Claude.ReadQuota(ctx, p)
		if err != nil || out.AccountId != fmt.Sprintf("%x", sha256.Sum256([]byte("a"))) || len(out.Meters) != 3 {
			t.Fatal(out, err)
		}
		short, weekly, fable := out.Meters[0], out.Meters[1], out.Meters[2]
		if short.Id != "5h" || short.BalanceAtUnixMs != 0 || short.RefillAtUnixMs != 123 || short.Refill.GetAtUnixMs() != 1767225600000 {
			t.Fatal(short)
		}
		if weekly.Id != "7d" || weekly.RefillAtUnixMs != 0 || weekly.BalanceAtUnixMs != 123 {
			t.Fatal(weekly)
		}
		if fable.Id != "fable:7d" || !fable.Refill.GetNone() || fable.GetUsablePercent() != 37 || fable.RefillAtUnixMs != 123 {
			t.Fatal(fable)
		}
		write(path, strings.Replace(config, `"oauthAccount":{"accountUuid":"a"}`, `"oauthAccount":{"accountUuid":"b"}`, 1))
		if out, err := Claude.ReadQuota(ctx, p); err != nil || len(out.Meters) != 0 {
			t.Fatal(out, err)
		}
	}
	p := Profile{Home: t.TempDir()}
	for _, tc := range []struct {
		weeklyUsed string
		wantCap    int
	}{{"0", -1}, {"99.9", 1}, {"50.1", 99}, {"100", 0}} {
		body := strings.NewReplacer("81.6", tc.weeklyUsed, `"percent":2,`, `"percent":0,`).Replace(config)
		write(filepath.Join(p.Home, ".claude.json"), body)
		out, err := Claude.ReadQuota(ctx, p)
		if err != nil || len(out.GetMeters()) != 3 {
			t.Fatal(out, err)
		}
		cap := out.Meters[2].UsablePercent
		if (tc.wantCap < 0 && cap != nil) || (tc.wantCap >= 0 && (cap == nil || int(*cap) != tc.wantCap)) {
			t.Fatalf("weekly used %s: %v", tc.weeklyUsed, out.Meters[2])
		}
	}
	p = Profile{Home: t.TempDir()}
	if err := syscall.Mkfifo(filepath.Join(p.Home, ".config.json"), 0600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := Claude.ReadQuota(ctx, p); done <- err }()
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
		p := Profile{}
		if custom {
			config = t.TempDir()
			global, p.Home = config, config
		}
		writeAccount := func(path, account string) {
			t.Helper()
			body := ""
			if account != "" {
				body = fmt.Sprintf(`{"oauthAccount":{"accountUuid":%q}}`, account)
			}
			if err := os.WriteFile(path, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
		}
		writeAccount(filepath.Join(global, ".claude.json"), "fallback")
		for _, account := range []string{"", "preferred"} {
			writeAccount(filepath.Join(config, ".config.json"), account)
			want := "fallback"
			if account != "" {
				want = account
			}
			q, err := Claude.ReadQuota(testCtx(t), p)
			if err != nil || q.GetAccountId() != fmt.Sprintf("%x", sha256.Sum256([]byte(want))) {
				t.Fatalf("custom=%v, expected %s: %v, %v", custom, want, q, err)
			}
		}
	}
}

const agyHandshake = `
assert sys.argv[1:7] == ["acp","--stdio","--dangerously-skip-permissions",
                         "--include-default-customizations=false","--gemini-dir",os.path.join(os.environ["HOME"],".gemini")]
assert sys.argv[7:9] == ["--app-data-dir","antigravity-cli"]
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
	p := fake(t, agyHandshake+`
import sqlite3, signal
assert sys.argv[9:] == ["--add-dir","/tmp"]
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
    options = [{"kind":k,"name":k,"optionId":"opt-"+k} for k in kinds]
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
	h, err := Agy.Start(ctx, StartConfig{SessionID: "test", Profile: p, CWD: p.Home, AddDirs: []string{"/tmp"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = Agy.Close(ctx, h) })
	if id := next(t, h).GetNativeIdBound().GetNativeId(); id != "stock" {
		t.Fatalf("native id %q", id)
	}
	if title := next(t, h).GetTitleUpdated().GetTitle(); title != "early" {
		t.Fatalf("early title %q", title)
	}
	first, err := Agy.SendTurn(ctx, h, TurnInput{Text: "first"})
	if err != nil {
		t.Fatal(err)
	}
	if started := next(t, h); started.TurnId != first || !started.GetTurnLifecycle().GetStarted() {
		t.Fatal(started)
	}
	image := filepath.Join(p.Home, "queued.png")
	if err := os.WriteFile(image, make([]byte, 4<<20), 0600); err != nil {
		t.Fatal(err)
	}
	second, err := Agy.SendTurn(ctx, h, TurnInput{Attachments: []StagedAttachment{
		{HostPath: image, MimeType: "image/png", SizeBytes: 4 << 20},
	}})
	if err != nil || second == first {
		t.Fatalf("queued %q: %v", second, err)
	}
	req := next(t, h).GetInteractionOpened()
	items := req.GetQuestion().GetItems()
	if len(items) != 2 || items[0].Id != "q1" || items[0].Options[0].Label != "red" || !items[0].AllowOther || items[1].Id != "sizes" || !items[1].MultiSelect {
		t.Fatal(items)
	}
	d, err := Agy.Answer(ctx, h, req.ProviderRequestId, question(map[string][]string{"q1": {"ochre"}, "sizes": {}}))
	if err != nil || d != answered {
		t.Fatalf("form: %v %v", d, err)
	}
	if next(t, h).GetInteractionResolved().GetDisposition() != answered {
		t.Fatal("form not resolved")
	}
	for i, k := range []string{"allow_once", "allow_always", "reject_once", "reject_always", "unknown"} {
		req = next(t, h).GetInteractionOpened()
		opts := req.GetPermission().GetOptions()
		kind := pb.PermissionOptionKind(i + 1)
		if k == "unknown" {
			kind = pb.PermissionOptionKind_PERMISSION_OPTION_KIND_REJECT_ONCE
		}
		if len(opts) != 5 || opts[i].OptionKind != kind {
			t.Fatal(opts)
		}
		want := accepted
		if i >= 2 {
			want = declined
		}
		d, err = Agy.Answer(ctx, h, req.ProviderRequestId, permission("opt-"+k))
		if err != nil || d != want || next(t, h).GetInteractionResolved().GetDisposition() != want {
			t.Fatalf("answer %s: %v %v", k, d, err)
		}
	}
	if err := Agy.Cancel(ctx, h, first); err != nil {
		t.Fatal(err)
	}
	if e := next(t, h); e.GetToolCall().GetStatus() != pb.ToolCallStatus_TOOL_CALL_STATUS_FAILED || e.ItemId != "cmd" {
		t.Fatal(e)
	}
	partial := next(t, h)
	if !partial.GetMessage().GetPartial() || partial.WorkerSeq != 0 || partial.Seq != 0 {
		t.Fatal(partial)
	}
	if message := next(t, h); message.GetMessage().GetText() != "ok" || message.GetMessage().GetPartial() || message.ItemId != partial.ItemId {
		t.Fatal(message)
	}
	if end := next(t, h); end.GetTurnLifecycle() == nil || end.GetTurnLifecycle().Started || end.TurnId != first {
		t.Fatalf("prior native error misattributed: %v", end)
	}
	if start := next(t, h); !start.GetTurnLifecycle().GetStarted() || start.TurnId != second {
		t.Fatal(start)
	}
	if failure := next(t, h); failure.GetError().GetCode() != pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR || failure.TurnId != second {
		t.Fatal(failure)
	}
	if end := next(t, h); end.GetTurnLifecycle() == nil || end.GetTurnLifecycle().Started || end.TurnId != second {
		t.Fatal(end)
	}
}

func TestAgyFirstTurnNativeError(t *testing.T) {
	for _, initial := range []string{"missing-db", "missing-steps"} {
		t.Run(initial, func(t *testing.T) {
			p := fake(t, agyHandshake+`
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
			h, err := Agy.Start(ctx, StartConfig{Profile: p})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = Agy.Close(ctx, h) })
			if e := next(t, h); e.GetNativeIdBound().GetNativeId() != "stock" {
				t.Fatal(e)
			}
			id, err := Agy.SendTurn(ctx, h, TurnInput{Text: "go"})
			if err != nil {
				t.Fatal(err)
			}
			if e := next(t, h); !e.GetTurnLifecycle().GetStarted() || e.TurnId != id {
				t.Fatal(e)
			}
			if e := next(t, h); e.GetError().GetCode() != pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR || e.TurnId != id {
				t.Fatal(e)
			}
		})
	}
}

func TestAgyResumeHydration(t *testing.T) {
	p := fake(t, agyHandshake+`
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
	h, err := Agy.Resume(ctx, ResumeConfig{SessionID: "new", Profile: p, CWD: p.Home, NativeID: "stock"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = Agy.Close(ctx, h) })
	if e := next(t, h); e.GetNativeIdBound().GetNativeId() != "stock" {
		t.Fatal(e)
	}
	for _, want := range []string{"live", ""} {
		if e := next(t, h); e.GetTitleUpdated() == nil || e.GetTitleUpdated().Title != want {
			t.Fatalf("title %q: %v", want, e)
		}
	}
}

func TestAgyConfigOptions(t *testing.T) {
	for _, method := range []string{"session/new", "session/resume"} {
		t.Run(method, func(t *testing.T) {
			p := fake(t, agyHandshake+`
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
    reply(req, {"configOptions":options})
update("session_info_update",title="configured")
reply(expect("session/close"),{})
`)
			ctx := testCtx(t)
			cfg := StartConfig{Profile: p, CWD: p.Home, Model: "chosen", Effort: "high", NativeID: "stock"}
			var h RunHandle
			var err error
			if method == "session/new" {
				h, err = Agy.Start(ctx, cfg)
			} else {
				h, err = Agy.Resume(ctx, ResumeConfig(cfg))
			}
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = Agy.Close(ctx, h) })
			if e := next(t, h); e.GetNativeIdBound().GetNativeId() != "stock" {
				t.Fatal(e)
			}
			if e := next(t, h); e.GetTitleUpdated().GetTitle() != "configured" {
				t.Fatal(e)
			}
		})
	}
}

func TestAgyQuota(t *testing.T) {
	p := fake(t, `
assert sys.argv[1:] == ["usage","--json"]
gemini = {"id":"gemini-weekly","window":"weekly","remaining_fraction":0.625,"reset_time":"2026-01-01T00:00:00Z"}
third_party = {"id":"3p-5h","window":"5h","remaining_fraction":1}
groups = [{"name":"Gemini Models","buckets":[gemini]}, {"name":"Claude and GPT models","buckets":[third_party]}]
send({"command":{"data":{"groups":groups}}})
`)
	q, err := Agy.ReadQuota(testCtx(t), p)
	if err != nil {
		t.Fatal(err)
	}
	expectedID := fmt.Sprintf("%x", sha256.Sum256([]byte("agy:"+p.Home)))
	if q.AccountId != expectedID || len(q.Meters) != 2 || q.ProfileKey != p.Key || q.Provider != pb.Provider_PROVIDER_AGY {
		t.Fatal(q)
	}
	a, b := q.Meters[0], q.Meters[1]
	if a.Pool != "gemini" || a.PoolTag != "" || a.DurationMinutes != 10080 || a.Balance.GetSharePercent() != 62.5 || a.Refill.GetAtUnixMs() != 1767225600000 {
		t.Fatal(a)
	}
	if !b.Refill.GetUnknown() || b.RefillAtUnixMs != 0 || b.PoolTag != "3p" || b.DurationMinutes != 300 || b.Balance.GetSharePercent() != 100 {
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
	p := fake(t, codexFakeInit+`
req = expect("thread/start")
p = req["params"]
assert os.path.samefile(p["cwd"], os.getcwd()) and p["model"] == "chosen" and p["approvalPolicy"] == "never" and p["sandbox"] == "danger-full-access"
assert os.environ["SKID_SESSION_TOKEN"] == "caller"
reply(req, {"thread": {"id": "thread"}})
req = expect("turn/start")
p = req["params"]
assert p["threadId"] == "thread" and p["effort"] == "high"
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
event("turn/started", turn={"id":"turn-B"})
for i in range(256):
    event("item/agentMessage/delta", turnId="turn-B", itemId="fast", delta=str(i))
event("turn/completed", turn={"id":"turn-B"})
reply(req, {"turn":{"id":"turn-B"}})
reply(expect("turn/start"), {"turn":{"id":"turn-C"}})
sys.stdin.read()
`)
	h, err := Codex.Start(ctx, StartConfig{SessionID: "s", Profile: p, CWD: p.Home, Model: "chosen", Effort: "high", CallerToken: "caller"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = Codex.Close(context.Background(), h) })
	if e := next(t, h); e.GetNativeIdBound().GetNativeId() != "thread" || e.WorkerSeq != 1 {
		t.Fatal(e)
	}
	var refusal *RefusalError
	if err := Codex.Cancel(ctx, h, ""); !errors.As(err, &refusal) || refusal.Code != pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT {
		t.Fatalf("idle cancel = %v", err)
	}
	input := TurnInput{Text: "read", Attachments: []StagedAttachment{
		{MimeType: "image/png", HostPath: "/stage/image"}, {MimeType: "image/svg+xml", HostPath: "/stage/file"},
	}}
	if id, err := Codex.SendTurn(ctx, h, input); err != nil || id != "turn-A" {
		t.Fatalf("%s %v %s", id, err, h.Stderr())
	}
	if e := next(t, h); !e.GetTurnLifecycle().GetStarted() || e.TurnId != "turn-A" || e.WorkerSeq != 2 {
		t.Fatal(e)
	}
	if e := next(t, h); !e.GetMessage().GetPartial() || e.WorkerSeq != 0 || e.Seq != 0 || e.ItemId != "msg" {
		t.Fatal(e)
	}
	if e := next(t, h); e.GetMessage().GetText() != "hello" || e.WorkerSeq != 3 {
		t.Fatal(e)
	}
	if e := next(t, h); e.GetToolCall().GetStatus() != pb.ToolCallStatus_TOOL_CALL_STATUS_IN_PROGRESS || e.ItemId != "cmd" {
		t.Fatal(e)
	}
	if e := next(t, h); e.GetToolCall().GetStatus() != pb.ToolCallStatus_TOOL_CALL_STATUS_COMPLETED || len(e.GetToolCall().GetDetailJson()) != 16<<10 {
		t.Fatal(e)
	}
	if e := next(t, h); e.GetTitleUpdated().GetTitle() != "new title" {
		t.Fatal(e)
	}
	if e := next(t, h); e.GetUsageUpdated().GetContextUsed() != 9 || e.GetUsageUpdated().GetCachedTokens() != 3 {
		t.Fatal(e)
	}
	if id, err := Codex.SendTurn(ctx, h, TurnInput{Text: "also this"}); err != nil || id != "turn-A" {
		t.Fatal(id, err, h.Stderr())
	}
	if err := Codex.Cancel(ctx, h, ""); err != nil {
		t.Fatal(err, h.Stderr())
	}
	if e := next(t, h); e.GetTurnLifecycle() == nil || e.GetTurnLifecycle().GetStarted() {
		t.Fatal(e)
	}
	if id, err := Codex.SendTurn(ctx, h, TurnInput{Text: "again"}); err != nil || id != "turn-B" {
		t.Fatal(id, err, h.Stderr())
	}
	// Neither the unread event backlog nor a late receipt may affect the next turn.
	if id, err := Codex.SendTurn(ctx, h, TurnInput{Text: "next"}); err != nil || id != "turn-C" {
		t.Fatal(id, err, h.Stderr())
	}
	if e := next(t, h); e.TurnId != "turn-B" || !e.GetTurnLifecycle().GetStarted() {
		t.Fatal(e)
	}
	for i := range 256 {
		e := next(t, h)
		if e.WorkerSeq != 0 || e.GetMessage().GetText() != strconv.Itoa(i) {
			t.Fatal(e)
		}
	}
	if e := next(t, h); e.TurnId != "turn-B" || e.GetTurnLifecycle() == nil || e.GetTurnLifecycle().GetStarted() {
		t.Fatal(e)
	}

}

func TestCodexResumeError(t *testing.T) {
	ctx := testCtx(t)
	p := fake(t, codexFakeInit+`
req=expect("thread/resume")
assert req["params"]["threadId"] == "empty" and req["params"]["approvalPolicy"] == "never"
send({"id":req["id"],"error":{"code":-32600,"message":"thread has no turns"}})
`)
	if _, err := Codex.Resume(ctx, ResumeConfig{SessionID: "new", Profile: p, CWD: p.Home, NativeID: "empty"}); err == nil || !strings.Contains(err.Error(), "-32600") {
		t.Fatal(err)
	}
}

func TestCodexInteractions(t *testing.T) {
	ctx := testCtx(t)
	p := fake(t, codexFakeInit+`
reply(expect("thread/resume"), {"thread":{"id":"t"}})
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
ask(96,"item/permissions/requestApproval",permissions={"network":{"enabled":True}})
assert response(96)=={"scope":"session","permissions":{"network":{"enabled":True}}}
ask(97,"item/fileChange/requestApproval")
send({"method":"serverRequest/resolved","params":{"threadId":"t","requestId":97}})
send({"method":"thread/name/updated","params":{"threadId":"t","threadName":"done"}})
sys.stdin.read()
`)
	h, err := Codex.Resume(ctx, ResumeConfig{SessionID: "run", Profile: p, CWD: p.Home, NativeID: "t"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = Codex.Close(context.Background(), h) })
	if e := next(t, h); e.GetNativeIdBound().GetNativeId() != "t" {
		t.Fatal(e)
	}
	open := func(id string) *pb.Interaction {
		t.Helper()
		e := next(t, h)
		if e.GetInteractionOpened().GetProviderRequestId() != id {
			t.Fatal(e)
		}
		return e.GetInteractionOpened()
	}
	answer := func(id string, a *pb.InteractionAnswer, want pb.InteractionDisposition) {
		t.Helper()
		if d, err := Codex.Answer(ctx, h, id, a); err != nil || d != want {
			t.Fatal(id, d, err, h.Stderr())
		}
		if e := next(t, h); e.GetInteractionResolved().GetDisposition() != want {
			t.Fatal(e)
		}
	}
	open("91")
	answer("91", question(nil), answered)
	open("92")
	answer("92", &pb.InteractionAnswer{Kind: &pb.InteractionAnswer_Cancel{Cancel: true}}, cancelled)
	if q := open("93").GetQuestion(); len(q.GetItems()) != 1 || q.Items[0].Id != "port" {
		t.Fatal(q)
	}
	answer("93", question(map[string][]string{"port": {"7"}}), answered)
	i := open("94")
	q := i.GetQuestion().GetItems()[0]
	if i.IsBlocking || !q.Secret || !q.AllowOther || q.Prompt != "which?" || q.Options[0].Description != "desc" {
		t.Fatal(i)
	}
	answer("94", question(map[string][]string{"q": {"x"}}), answered)
	opts := open("95").GetPermission().GetOptions()
	if len(opts) != 2 || opts[0].OptionId != "acceptForSession" ||
		opts[0].OptionKind != pb.PermissionOptionKind_PERMISSION_OPTION_KIND_ALLOW_ALWAYS ||
		opts[1].OptionKind != pb.PermissionOptionKind_PERMISSION_OPTION_KIND_REJECT_ALWAYS {
		t.Fatal(opts)
	}
	answer("95", permission(opts[1].OptionId), declined)
	open("96")
	answer("96", permission("session"), accepted)
	open("97")
	if e := next(t, h); e.GetInteractionResolved().GetProviderRequestId() != "97" {
		t.Fatal(e)
	}
	var refusal *RefusalError
	if _, err := Codex.Answer(ctx, h, "97", permission("accept")); !errors.As(err, &refusal) || refusal.Code != pb.RefusalCode_REFUSAL_CODE_INTERACTION_NOT_PENDING {
		t.Fatal("withdrew file approval but accepted a late answer")
	}
	if e := next(t, h); e.GetTitleUpdated().GetTitle() != "done" {
		t.Fatal(e)
	}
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
			p := fake(t, codexFakeInit+`
reply(expect('account/read'),{'account':{'type':'chatgpt'}})
reply(expect('account/rateLimits/read'),`+data+`)
sys.stdin.read()
`)
			out, err := Codex.ReadQuota(testCtx(t), p)
			if err != nil {
				t.Fatal(err)
			}
			if out.AccountId != fmt.Sprintf("%x", sha256.Sum256([]byte("seat"))) || len(out.Meters) != 1 {
				t.Fatal(out)
			}
			m := out.Meters[0]
			if m.DurationMinutes != 300 || m.GetBalance().GetSharePercent() != 0 || m.GetRefill().GetAtUnixMs() != 15000 {
				t.Fatal(m)
			}
		})
	}
}

func TestProviderFor(t *testing.T) {
	for _, want := range []backend{Codex, Claude, Agy} {
		if p, err := ProviderFor(pb.Provider(want)); err != nil || p != want {
			t.Fatalf("provider %d = %v, %v", want, p, err)
		}
	}
	for _, invalid := range []pb.Provider{-1, 0, 12345} {
		p, err := ProviderFor(invalid)
		var refusal *RefusalError
		if p != nil || !errors.As(err, &refusal) || refusal.Code != pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT {
			t.Fatalf("provider %d = %v, %v", invalid, p, err)
		}
	}
}

func TestEnvironmentAndDisplay(t *testing.T) {
	keys := strings.Fields("OPENAI_API_KEY CODEX_API_KEY ANTHROPIC_API_KEY ANTHROPIC_AUTH_TOKEN ANTHROPIC_FOUNDRY_API_KEY GEMINI_API_KEY GOOGLE_API_KEY")
	keep := []string{"CLAUDECODE=yes", "STRIPE_API_KEY=keep", "GOOGLE_API_KEY_EXTRA=keep", "PATH=/bin"}
	env := slices.Clone(keep)
	for _, key := range keys {
		env = append(env, key+"=unused")
	}
	if got := StripProviderAPIKeys(env); !slices.Equal(got, keep) {
		t.Fatalf("env = %q", got)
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
		p := fake(t, "req = expect('initialize')\n"+script+"\nsys.stdin.read()")
		_, err := Agy.Start(testCtx(t), StartConfig{Profile: p})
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
	p := fake(t, `
import fcntl, signal, subprocess, uuid
assert "SKID_SESSION_TOKEN" not in os.environ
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
	h, err := Claude.Start(testCtx(t), StartConfig{SessionID: "owner", Profile: p})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = Claude.Close(context.Background(), h) })
	e := next(t, h)
	wantID, err := os.ReadFile(filepath.Join(p.Home, "expected-id"))
	if err != nil || e.GetNativeIdBound().GetNativeId() != string(wantID) || e.WorkerSeq != 1 || e.SessionId != "owner" {
		t.Fatalf("binding = %v", e)
	}
	if err := Claude.Close(testCtx(t), h); err != nil {
		t.Fatal(err)
	}
	if exit := next(t, h); exit.WorkerSeq != 2 || exit.GetSessionExited().GetExit().GetSignal() == "" {
		t.Fatalf("exit = %v", exit)
	}
	if s := h.Stderr(); len(s) != 32<<10 || !strings.HasSuffix(s, "last") {
		t.Fatalf("stderr tail = %d bytes", len(s))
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
