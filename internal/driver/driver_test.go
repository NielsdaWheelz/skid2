package driver

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	"google.golang.org/protobuf/proto"
)

func testControl() ControlEndpoint {
	return ControlEndpoint{Binary: "/bin/skid test", HubURL: "https://hub.example"}
}

func fake(t *testing.T, provider pb.Provider, script string) Profile {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "fake-provider")
	prelude := `#!/usr/bin/env python3
import sys, os, json
if "SKID_SESSION_ID" not in os.environ:
    assert "SKID_HUB_URL" not in os.environ and "--mcp-config" not in sys.argv
def skid(parent):
    assert os.environ["SKID_HUB_URL"] == "https://hub.example"
    return {"command":"/bin/skid test","args":["mcp","-hub","https://hub.example","-parent",parent]}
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
func choosePermission(id string) *pb.InteractionAnswer {
	return &pb.InteractionAnswer{Kind: &pb.InteractionAnswer_PermissionOptionId{PermissionOptionId: id}}
}

func TestClaudeStream(t *testing.T) {
	p := fake(t, pb.Provider_PROVIDER_CLAUDE, `
args = sys.argv[1:]
assert json.loads(args[args.index("--mcp-config")+1]) == {"mcpServers":{"skid":skid("s")}}
assert "--strict-mcp-config" not in args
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
def ask(rid,tool,values,**extra):
    send({"type":"control_request","request_id":rid,"request":{"subtype":"can_use_tool","tool_name":tool,"input":values,**extra}})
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
suggestions = [{"type":"addRules","destination":"session"}]
for choice in ["allow_once","allow_always","reject_once"]:
    ask(choice,"Bash",{"command":"λ"*17000},tool_use_id="u",permission_suggestions=suggestions)
    reply = answer(choice)
    assert reply["behavior"] == ("allow" if choice.startswith("allow") else "deny")
    assert reply.get("updatedPermissions") == (suggestions if choice == "allow_always" else None)
ask("no-input","Bash",None)
assert answer("no-input") == {"behavior":"allow","updatedInput":{}}
ask("plan","ExitPlanMode",{"plan":"draft"})
assert answer("plan")["behavior"] == "deny"
ask("withdrawn","Bash",{"command":"true"})
send({"type":"control_cancel_request","request_id":"withdrawn"})
send({"type":"control_request","request":{"subtype":"can_use_tool","tool_name":"Read","input":{"file_path":"/tmp/example"}}})
send({"type":"control_cancel_request"})
send({"type":"system","subtype":"session_title_changed","title":"still pending"})
assert answer(None)["behavior"] == "allow"
interrupt = recv()
assert interrupt["type"] == "control_request" and interrupt["request"]["subtype"] == "interrupt"
send({"type":"result","subtype":"success","result":"hello\nagain","usage":{"input_tokens":3,"output_tokens":4,"cache_read_input_tokens":1,"cache_creation_input_tokens":2}})
sys.stdin.read()
`)
	p.Home = t.TempDir()
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("SKID_HUB_URL", "stale")
	ctx := testCtx(t)
	h, err := Open(ctx, StartConfig{SessionID: "s", Control: testControl(), Profile: p, CWD: p.Home, NativeID: "native",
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
		if call.GetToolName() != "bash" || call.GetSummary() != "echo "+strings.Repeat("λ", 77) || call.GetStatus() != status || e.ItemId != "u" {
			t.Fatal(e)
		}
	}
	opened := func() *pb.Interaction {
		t.Helper()
		e := next()
		i := e.GetInteractionOpened()
		inc, counter, ok := strings.Cut(i.GetProviderRequestId(), ":")
		if _, err := strconv.ParseUint(counter, 10, 64); err != nil || !ok || inc != "0" || !i.GetIsBlocking() {
			t.Fatal(e)
		}
		return i
	}
	answer := func(i *pb.Interaction, a *pb.InteractionAnswer) {
		t.Helper()
		if err := h.Answer(ctx, i.ProviderRequestId, a); err != nil {
			t.Fatal(i, err)
		}
	}
	i := opened()
	q := i.GetQuestion().GetItems()
	if len(q) != 1 || q[0].GetId() != "choose" || !q[0].GetAllowOther() || !q[0].GetMultiSelect() || q[0].GetOptions()[0].Description != "first" {
		t.Fatal(q)
	}
	answer(i, question(map[string][]string{"choose": {"one", "other"}}))
	for _, choice := range []string{"allow_once", "allow_always", "reject_once"} {
		i := opened()
		p := i.GetPermission()
		if p.GetToolName() != "bash" || p.GetToolCallId() != "u" || p.GetSummary() != strings.Repeat("λ", 80) {
			t.Fatal(p)
		}
		if len(p.GetRawInputJson()) > 16<<10 || len(p.GetRawInputJson()) < 16000 || strings.ToValidUTF8(p.GetRawInputJson(), "") != p.GetRawInputJson() {
			t.Fatal("truncation")
		}
		if len(p.Options) != 3 || p.Options[1].OptionKind != pb.PermissionOptionKind_PERMISSION_OPTION_KIND_ALLOW_ALWAYS {
			t.Fatal(p.Options)
		}
		answer(i, choosePermission(choice))
	}
	i = opened()
	if opts := i.GetPermission().GetOptions(); len(opts) != 2 || opts[0].OptionId != "allow_once" || opts[1].OptionId != "reject_once" {
		t.Fatal(opts)
	}
	answer(i, choosePermission("allow_once"))
	i = opened()
	if got := i.GetPlanExit().GetPlanMarkdown(); got != "draft" {
		t.Fatal(got)
	}
	answer(i, &pb.InteractionAnswer{Kind: &pb.InteractionAnswer_ApprovePlan{ApprovePlan: false}})
	withdrawn := opened().ProviderRequestId
	if e := next().GetInteractionResolved(); e.GetDisposition() != pb.InteractionDisposition_INTERACTION_DISPOSITION_CANCELLED || e.GetProviderRequestId() != withdrawn {
		t.Fatal(e)
	}
	if err := h.Answer(ctx, withdrawn, choosePermission("allow_once")); err == nil {
		t.Fatal("answered cancelled request")
	}
	i = opened()
	if e := next(); e.GetTitleUpdated().GetTitle() != "still pending" {
		t.Fatal(e)
	}
	answer(i, choosePermission("allow_once"))
	if err := h.Cancel(ctx, id); err != nil {
		t.Fatal(err)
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
    [],
    [{"subtype":"apply_flag_settings","settings":{"effortLevel":None}}],
    [],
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
	if _, err := h.SendTurn(ctx, TurnInput{Text: "rejected", Model: "sonnet", Effort: new("low")}); err == nil {
		t.Fatal("sent despite rejected model")
	}
	if _, err := h.SendTurn(ctx, TurnInput{Text: "half-rejected", Model: "sonnet", Effort: new("low")}); err == nil {
		t.Fatal("sent despite rejected effort")
	}
	for _, m := range []TurnInput{
		{Text: "resync-omitted"}, {Text: "steady"},
		{Text: "switch", Model: "sonnet", Effort: new("low")}, {Text: "same", Model: "sonnet"},
		{Text: "clear", Model: "haiku"}, {Text: "set", Effort: new("low")}, {Text: "inherit"},
		{Text: "explicit clear", Effort: new("")}, {Text: "stay clear"}, {Text: "keep", Model: "next", Effort: new("low")},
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

func TestClaudeContextUsage(t *testing.T) {
	p := fake(t, pb.Provider_PROVIDER_CLAUDE, `
def control(expected):
    req = recv()
    assert req["request"] == expected, req
    send({"type":"control_response","response":{"request_id":req["request_id"],"subtype":"success"}})
def use(model, direct, read=0, create=0):
    send({"type":"assistant","message":{"model":model,"content":[],
          "usage":{"input_tokens":direct,"cache_read_input_tokens":read,"cache_creation_input_tokens":create}}})
def finish(**models):
    send({"type":"result","subtype":"success","modelUsage":{m:{"contextWindow":v} for m,v in models.items()},
          "usage":{"input_tokens":99999}})
def user():
    assert recv()["type"] == "user"
control({"subtype":"initialize"})
user()
use("root",2,5,10)
use("root",3,10,11)
finish(helper=100000,root=1000000)
user()
use("root",10,10,10)
use("",15,10,10)
use("<synthetic>",900)
use("zero",0)
use("root",20,10,10)
finish(helper=100000,root=1000000)
control({"subtype":"set_model","model":"new-alias"})
control({"subtype":"apply_flag_settings","settings":{"effortLevel":None}})
user()
use("root",12)
use("new-root",19,11,20)
finish(root=1000000,helper=100000,**{"new-root":200000})
user()
use("new-root",51)
finish(single=210000)
user()
finish(single=220000)
user()
use("auto-routed",60)
finish(**{"new-root":220000,"auto-routed":300000})
sys.stdin.read()
`)
	ctx := testCtx(t)
	h, err := Open(ctx, StartConfig{Profile: p})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = h.Close(ctx) }()
	next := eventReader(t, h)
	next()
	for _, turn := range []struct {
		model string
		usage [][2]int64
	}{
		{usage: [][2]int64{{24, 1000000}}},
		{usage: [][2]int64{{30, 1000000}, {35, 1000000}, {40, 1000000}, {40, 1000000}}},
		{model: "new-alias", usage: [][2]int64{{50, 200000}}},
		{usage: [][2]int64{{51, 200000}, {51, 210000}}},
		{},
		{usage: [][2]int64{{60, 300000}}},
	} {
		id, err := h.SendTurn(ctx, TurnInput{Text: "go", Model: turn.model})
		if err != nil {
			t.Fatal(err)
		}
		if e := next(); !e.GetTurnLifecycle().GetStarted() || e.TurnId != id {
			t.Fatal(e)
		}
		for _, want := range turn.usage {
			e := next()
			u := e.GetUsageUpdated()
			if e.TurnId != id || u.GetContextUsed() != want[0] || u.GetContextSize() != want[1] {
				t.Fatalf("usage = %v, want %v", e, want)
			}
		}
		if e := next(); e.TurnId != id || e.GetTurnLifecycle() == nil || e.GetTurnLifecycle().GetStarted() {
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

func TestClaudeQuota(t *testing.T) {
	const init = `
assert "--no-session-persistence" in sys.argv
def control(request, result):
    send({"type":"control_response","response":{"subtype":"success","request_id":request["request_id"],"response":result}})
req = recv()
assert req["type"] == "control_request" and req["request"] == {"subtype":"initialize"}
`
	signedOut := fake(t, pb.Provider_PROVIDER_CLAUDE, init+`
control(req, {"account":{"tokenSource":"none","email":"stale@example.org"}})
`)
	if q, err := ReadQuota(testCtx(t), signedOut); ErrorCode(err) != pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED || q == nil || q.RemainingPercent != nil {
		t.Fatal(q, err)
	}
	read := func(reply string) (*pb.ProfileQuota, error) {
		t.Helper()
		p := fake(t, pb.Provider_PROVIDER_CLAUDE, init+`
control(req, {"account":{"tokenSource":"oauth"}})
send({"type":"system","subtype":"init","session_id":"unsolicited"})
req = recv()
assert req["type"] == "control_request" and req["request"] == {"subtype":"get_usage","skip_behaviors":True}
control(req, json.loads(`+strconv.Quote(reply)+`))
`)
		return ReadQuota(testCtx(t), p)
	}
	const usage = `{"rate_limits_available":true,"rate_limits":{
		"five_hour":{"resets_at":"2026-01-01T00:00:00Z"},
		"seven_day":{"utilization":%s},
		"model_scoped":[
			{"display_name":"Fable 5","utilization":%s,"resets_at":null},
			{"display_name":"Fablet","utilization":1}
		]
	}}`
	q, err := read(fmt.Sprintf(usage, "81.625", "2.25"))
	if err != nil || q.GetRemainingPercent() != 18.375 || q.RefillAtUnixMs != 0 {
		t.Fatal(q, err)
	}
	q, err = read(fmt.Sprintf(usage, "1", "100"))
	if err != nil || q == nil || q.RemainingPercent == nil || *q.RemainingPercent != 0 {
		t.Fatal(q, err)
	}
	q, err = read(`{"rate_limits_available":true,"rate_limits":{"five_hour":{"utilization":30,"resets_at":"2026-01-01T00:00:00Z"}}}`)
	if err != nil || q.GetRemainingPercent() != 70 || q.RefillAtUnixMs != 1767225600000 {
		t.Fatal(q, err)
	}
	q, err = read(`{"rate_limits_available":true,"rate_limits":{
		"five_hour":null,"seven_day":{"utilization":25},
		"model_scoped":[{"display_name":"Fable 5","resets_at":"2026-01-01T00:00:00Z"},{"display_name":"Fable","utilization":100}]
	}}`)
	if err != nil || q.RemainingPercent == nil || *q.RemainingPercent != 0 {
		t.Fatal(q, err)
	}
	for _, reply := range []string{
		`{"rate_limits_available":false}`,
		`{"rate_limits_available":true,"rate_limits":{"five_hour":{"resets_at":"2026-01-01T00:00:00Z"}}}`,
		`{"rate_limits_available":true,"rate_limits":{"five_hour":null}}`,
		`{"rate_limits_available":true,"rate_limits":{"seven_day":{"utilization":"2","resets_at":"2026-01-01T00:00:00+00:60"}}}`,
		`{"rate_limits_available":true,"rate_limits":{"model_scoped":[{"display_name":"Opus","utilization":1}]}}`,
		`{"rate_limits_available":true,"rate_limits":{
			"five_hour":{"utilization":-1,"resets_at":"2026-02-30T00:00:00Z"},
			"model_scoped":[{"display_name":"Fable 5","utilization":101,"resets_at":"2026-01-01T00:00:00+24:00"}]
		}}`,
	} {
		if q, err := read(reply); err != nil || q == nil || q.RemainingPercent != nil || q.RefillAtUnixMs != 0 {
			t.Fatal(q, err)
		}
	}
	for _, reply := range []string{
		`{"rate_limits":{"five_hour":null}}`,
		`{"rate_limits_available":true}`,
		`{"rate_limits_available":true,"rate_limits":{"limits":[]}}`,
	} {
		if q, err := read(reply); err == nil || err.Error() != "claude rate limits unavailable" {
			t.Fatal(q, err)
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
def update(update_type, **fields):
    send({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"stock","update":{"sessionUpdate":update_type,**fields}}})
`

func TestAgyQueueAndNativeErrors(t *testing.T) {
	p := fake(t, pb.Provider_PROVIDER_AGY, agyHandshake+`
import signal
req = expect("session/new")
assert req["params"] == {"cwd":os.getcwd(), "mcpServers":[dict(skid("test"),name="skid",env=[])]}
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
update("tool_call",toolCallId="cmd",kind="execute",rawInput={"input":{"command":"  echo   hi  "}})
kinds = ["allow_once","allow_always","reject_once","reject_always","unknown"]
for i, kind in enumerate(kinds):
    options = [{"kind":k,"optionId":"opt-"+k} for k in kinds]
    options[3]["name"] = " never\n  allow "
    if i % 2:
        options[0]["name"] = options[4]["name"] = " \t\n "
    send({"jsonrpc":"2.0","id":"p"+str(i),"method":"session/request_permission",
          "params":{"sessionId":"stock","toolCall":{"name":"run","toolCallId":"cmd","rawInput":{"input":{"command":"  echo   hi  "}}},"options":options}})
    assert recv()["result"] == {"outcome":{"outcome":"selected","optionId":"opt-"+kind}}
update("tool_call_update",toolCallId="cmd",status="cancelled")
update("agent_message_chunk",content={"type":"text","text":"ok"})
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
send({"jsonrpc":"2.0","id":"barrier","method":"session/request_permission",
      "params":{"sessionId":"stock","toolCall":{"kind":"read","toolCallId":"read","rawInput":{"file_path":"sample"}},
                "options":[{"optionId":"ok","kind":"allow_once"}]}})
assert recv()["id"] == "barrier"
send({"id":prompt["id"],"error":{"message":"native prompt failure"}})
fresh = expect("session/prompt")
assert fresh["params"]["prompt"][0]["text"] == "fresh"
reply(fresh, {"stopReason":"end_turn"})
reply(expect("session/close"),{})
`)
	ctx := testCtx(t)
	h, err := Open(ctx, StartConfig{SessionID: "test", Control: testControl(), Profile: p, CWD: p.Home})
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
	if e := next(); e.ItemId != "cmd" || e.GetToolCall().GetToolName() != "bash" || e.GetToolCall().GetSummary() != "echo hi" {
		t.Fatal(e)
	}
	labels := []string{"allow once", "always allow", "deny once", "never allow", "choose"}
	for i, k := range []string{"allow_once", "allow_always", "reject_once", "reject_always", "unknown"} {
		req = next().GetInteractionOpened()
		p := req.GetPermission()
		if p.GetToolName() != "bash" || p.GetSummary() != "echo hi" || p.GetToolCallId() != "cmd" {
			t.Fatal(p)
		}
		opts := p.Options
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
		if err := h.Answer(ctx, req.ProviderRequestId, choosePermission("opt-"+k)); err != nil {
			t.Fatal(err)
		}
	}
	if e := next(); e.GetToolCall().GetStatus() != pb.ToolCallStatus_TOOL_CALL_STATUS_FAILED || e.ItemId != "cmd" ||
		e.GetToolCall().GetToolName() != "bash" || e.GetToolCall().GetSummary() != "echo hi" {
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
		t.Fatal(end)
	}
	if start := next(); !start.GetTurnLifecycle().GetStarted() || start.TurnId != second {
		t.Fatal(start)
	}
	barrier := next().GetInteractionOpened()
	if _, err := h.SendTurn(ctx, TurnInput{Text: "must drop after RPC error"}); err != nil {
		t.Fatal(err)
	}
	if err := h.Answer(ctx, barrier.GetProviderRequestId(), choosePermission("ok")); err != nil {
		t.Fatal(err)
	}
	if failure := next(); failure.GetError().GetCode() != pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR ||
		!strings.Contains(failure.GetError().GetMessage(), "native prompt failure") || failure.TurnId != second {
		t.Fatal(failure)
	}
	if end := next(); end.GetTurnLifecycle() == nil || end.GetTurnLifecycle().Started || end.TurnId != second {
		t.Fatal(end)
	}
	fresh, err := h.SendTurn(ctx, TurnInput{Text: "fresh"})
	if err != nil {
		t.Fatal(err)
	}
	if e := next(); e.TurnId != fresh || !e.GetTurnLifecycle().GetStarted() {
		t.Fatal(e)
	}
	if e := next(); e.TurnId != fresh || e.GetTurnLifecycle() == nil || e.GetTurnLifecycle().GetStarted() {
		t.Fatal(e)
	}
}

func TestAgyResumeHydration(t *testing.T) {
	p := fake(t, pb.Provider_PROVIDER_AGY, agyHandshake+`
req = expect("session/resume")
assert req["params"] == {"cwd":os.getcwd(),"mcpServers":[dict(skid("new"),name="skid",env=[])],"sessionId":"stock"}
update("session_info_update",title="")
update("session_info_update",title=None)
reply(req,{})
update("session_info_update")
update("session_info_update",title="live")
update("session_info_update",title=None)
reply(expect("session/close"),{})
`)
	ctx := testCtx(t)
	h, err := Open(ctx, StartConfig{SessionID: "new", Control: testControl(), Profile: p, CWD: p.Home, NativeID: "stock"})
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
assert req["params"]["mcpServers"] == []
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
				{Text: "first", Model: "new", Effort: new("low")}, {Text: "second", Model: "newer", Effort: new("high")},
				{Text: "unchanged", Model: "newer", Effort: new("high")}, {Text: "clear", Model: "simple"}, {Text: "restore", Effort: new("high")},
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
	for _, stop := range []string{"end_turn", "cancelled"} {
		t.Run(stop, func(t *testing.T) {
			p := fake(t, pb.Provider_PROVIDER_AGY, agyHandshake+`
reply(expect("session/new"),{"sessionId":"stock","configOptions":[{"id":"m","category":"model","currentValue":"first"},{"id":"e","category":"thought_level","currentValue":"low"}]})
def config(key, value, fail=False):
    req = expect("session/set_config_option")
    assert req["params"] == {"sessionId":"stock","configId":key,"value":value}, req
    if fail:
        send({"id":req["id"],"error":{"message":"rejected config"}})
    else:
        reply(req,{})
config("m","missing",True)
config("m","partial")
config("e","high",True)
config("m","first")
config("e","low")
first = expect("session/prompt")
assert first["params"]["prompt"][0]["text"] == "first"
stop = "`+stop+`"
if stop == "end_turn":
    cancel = expect("session/cancel")
    assert "id" not in cancel and cancel["params"] == {"sessionId":"stock"}
else:
    send({"id":"cancelled","method":"session/request_permission","params":{"toolCall":{"kind":"read"},"options":[{"optionId":"ok"}]}})
    assert recv()["id"] == "cancelled"
reply(first,{"stopReason":stop})
second = expect("session/prompt")
assert second["params"]["prompt"][0]["text"] == "fresh"
send({"id":"done","method":"session/request_permission","params":{"toolCall":{"kind":"read"},"options":[{"optionId":"ok"}]}})
assert recv()["id"] == "done"
reply(second,{"stopReason":"end_turn"})
third = expect("session/prompt")
assert third["params"]["prompt"][0]["text"] == "inherit empty"
reply(third,{"stopReason":"end_turn"})
reply(expect("session/close"),{})
`)
			ctx := testCtx(t)
			h, err := Open(ctx, StartConfig{Profile: p, Effort: "low"})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = h.Close(ctx) }()
			next := eventReader(t, h)
			next()
			for _, m := range []TurnInput{{Model: "missing"}, {Model: "partial", Effort: new("high")}} {
				if _, err := h.SendTurn(ctx, m); err == nil {
					t.Fatal("accepted failed switch", m)
				}
			}
			send := func(m TurnInput) string {
				t.Helper()
				id, err := h.SendTurn(ctx, m)
				if err != nil {
					t.Fatal(err)
				}
				return id
			}
			turn := func(id string, started bool) {
				t.Helper()
				if e := next(); e.TurnId != id || e.GetTurnLifecycle() == nil || e.GetTurnLifecycle().Started != started {
					t.Fatal(e)
				}
			}
			refuse := func(m TurnInput) {
				t.Helper()
				if _, err := h.SendTurn(ctx, m); ErrorCode(err) != pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT {
					t.Fatalf("active switch = %v", err)
				}
			}
			first := send(TurnInput{Text: "first"})
			turn(first, true)
			refuse(TurnInput{Model: "first"})
			refuse(TurnInput{Model: "changed"})
			refuse(TurnInput{Effort: new("")})
			send(TurnInput{Text: "must drop on cancel", Effort: new("low")})
			if stop == "end_turn" {
				if err := h.Cancel(ctx, first); err != nil {
					t.Fatal(err)
				}
			} else if err := h.Answer(ctx, next().GetInteractionOpened().GetProviderRequestId(), choosePermission("ok")); err != nil {
				t.Fatal(err)
			}
			turn(first, false)
			second := send(TurnInput{Text: "fresh", Effort: new("")})
			turn(second, true)
			barrier := next().GetInteractionOpened()
			refuse(TurnInput{Effort: new("low")})
			third := send(TurnInput{Text: "inherit empty"})
			if err := h.Answer(ctx, barrier.GetProviderRequestId(), choosePermission("ok")); err != nil {
				t.Fatal(err)
			}
			turn(second, false)
			turn(third, true)
			turn(third, false)
		})
	}
}

func TestAgyDeferredConfigAndPermissionToolCache(t *testing.T) {
	p := fake(t, pb.Provider_PROVIDER_AGY, agyHandshake+`
reply(expect("session/new"),{"sessionId":"stock"})
update("config_option_update",configOptions=[{"id":"m","category":"model","currentValue":"first"},{"id":"e","category":"thought_level","currentValue":"medium"}])
req = expect("session/set_config_option")
assert req["params"] == {"sessionId":"stock","configId":"e","value":"low"}, req
reply(req,{})
t1 = expect("session/prompt")
send({"id":"p1","method":"session/request_permission","params":{"sessionId":"stock",
      "toolCall":{"toolCallId":"call1","kind":"execute","rawInput":{"command":"ls -la"}},
      "options":[{"optionId":"ok","kind":"allow_once"}]}})
assert recv()["id"] == "p1"
update("tool_call_update",toolCallId="call1",status="completed")
reply(t1,{"stopReason":"end_turn"})
req = expect("session/set_config_option")
assert req["params"] == {"sessionId":"stock","configId":"m","value":"partial"}, req
reply(req,{})
req = expect("session/set_config_option")
assert req["params"] == {"sessionId":"stock","configId":"e","value":"bad"}, req
send({"id":req["id"],"error":{"message":"bad effort"}})
req = expect("session/set_config_option")
assert req["params"] == {"sessionId":"stock","configId":"m","value":"first"}, req
reply(req,{})
req = expect("session/set_config_option")
assert req["params"] == {"sessionId":"stock","configId":"e","value":"low"}, req
reply(req,{})
t2 = expect("session/prompt")
update("tool_call_update",toolCallId="call1",status="completed")
reply(t2,{"stopReason":"end_turn"})
reply(expect("session/close"),{})
`)
	ctx := testCtx(t)
	h, err := Open(ctx, StartConfig{Profile: p})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = h.Close(ctx) }()
	next := eventReader(t, h)
	next() // native_id_bound
	if _, err := h.SendTurn(ctx, TurnInput{Text: "t1", Effort: new("low")}); err != nil {
		t.Fatal(err)
	}
	next() // turn start
	perm := next().GetInteractionOpened()
	if perm.GetPermission().GetToolName() != "bash" || perm.GetPermission().GetSummary() != "ls -la" || perm.GetPermission().GetToolCallId() != "call1" {
		t.Fatal(perm)
	}
	if err := h.Answer(ctx, perm.ProviderRequestId, choosePermission("ok")); err != nil {
		t.Fatal(err)
	}
	if e := next(); e.GetToolCall().GetToolName() != "bash" || e.GetToolCall().GetSummary() != "ls -la" {
		t.Fatal("permission metadata lost on status-only update", e)
	}
	next() // turn end
	if _, err := h.SendTurn(ctx, TurnInput{Text: "bad", Model: "partial", Effort: new("bad")}); err == nil {
		t.Fatal("accepted partial switch")
	}
	if _, err := h.SendTurn(ctx, TurnInput{Text: "t2"}); err != nil {
		t.Fatal(err)
	}
	next() // turn start
	if e := next(); e.GetToolCall().GetToolName() != "tool" || e.GetToolCall().GetSummary() != "" {
		t.Fatal("stale tool metadata survived turn boundary", e)
	}
	next() // turn end
}

func TestAgyQuota(t *testing.T) {
	t.Setenv("SKID_HUB_URL", "stale")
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
	if q.GetRemainingPercent() != 62.5 || q.RefillAtUnixMs != 1767225600000 || q.ProfileKey != p.Key || q.Provider != pb.Provider_PROVIDER_AGY {
		t.Fatal(q)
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
assert p["config"] == {"mcp_servers":{"skid":dict(skid("s"),tool_timeout_sec=600)}}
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
event("item/started", turnId="turn-A", item={"type":"fileChange","id":"edit","name":"vendor","changes":[{"path":"a.go"},{"path":"b.go"}]})
event("item/completed", turnId="turn-A", item={"type":"fileChange","id":"edit","changes":{"input":{"description":"modified"}}})
event("item/started", turnId="turn-A", item={"type":"mcpToolCall","id":"mcp","tool":"Bash","arguments":{"query":"q"}})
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
	h, err := Open(ctx, StartConfig{SessionID: "s", Control: testControl(), Profile: p, CWD: p.Home, Model: "chosen", Effort: "high"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	next := eventReader(t, h)
	if e := next(); e.GetNativeIdBound().GetNativeId() != "thread" || e.WorkerSeq != 1 {
		t.Fatal(e)
	}
	if err := h.Cancel(ctx, ""); err != nil {
		t.Fatalf("idle cancel = %v", err)
	}
	if _, err := h.SendTurn(ctx, TurnInput{Model: "invalid", Effort: new("low")}); err == nil {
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
	if e := next(); e.GetToolCall().GetStatus() != pb.ToolCallStatus_TOOL_CALL_STATUS_IN_PROGRESS || e.GetToolCall().GetToolName() != "bash" || e.ItemId != "cmd" {
		t.Fatal(e)
	}
	if e := next(); e.GetToolCall().GetStatus() != pb.ToolCallStatus_TOOL_CALL_STATUS_COMPLETED || e.GetToolCall().GetToolName() != "bash" || e.GetToolCall().GetSummary() != "pwd" {
		t.Fatal(e)
	}
	for _, want := range [][3]string{{"edit", "edit", "a.go, b.go"}, {"edit", "edit", "input"}, {"mcp", "mcp", "q"}} {
		e := next()
		if e.ItemId != want[0] || e.GetToolCall().GetToolName() != want[1] || e.GetToolCall().GetSummary() != want[2] {
			t.Fatal(e)
		}
	}
	if e := next(); e.GetTitleUpdated().GetTitle() != "new title" {
		t.Fatal(e)
	}
	if e := next(); e.GetUsageUpdated().GetContextUsed() != 9 || e.GetUsageUpdated().GetContextSize() != 100 {
		t.Fatal(e)
	}
	for _, m := range []TurnInput{{Model: "invalid"}, {Effort: new("low")}, {Effort: new("")}} {
		_, err := h.SendTurn(ctx, m)
		if refusal, ok := errors.AsType[*RefusalError](err); !ok || refusal.Code != pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT {
			t.Fatalf("active switch = %v", err)
		}
	}
	if id, err := h.SendTurn(ctx, TurnInput{Text: "also this", Model: "chosen", Effort: new("high")}); err != nil || id != "turn-A" {
		t.Fatal(id, err)
	}
	if err := h.Cancel(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if e := next(); e.GetTurnLifecycle() == nil || e.GetTurnLifecycle().GetStarted() {
		t.Fatal(e)
	}
	if id, err := h.SendTurn(ctx, TurnInput{Text: "again", Model: "another", Effort: new("low")}); err != nil || id != "turn-B" {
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
req = expect("thread/start")
assert "config" not in req["params"]
reply(req, {"thread":{"id":"t"}})
for turn, model, effort in [("inherit","chosen","high"), ("explicit clear","chosen",None),
                            ("stay clear","chosen",None), ("set","chosen","high"), ("switch","simple",None)]:
    req = expect("turn/start")
    assert req["params"]["model"] == model, req
    assert ("effort" not in req["params"]) if effort is None else (req["params"]["effort"] == effort), req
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
	for _, input := range []TurnInput{
		{Text: "inherit"}, {Text: "explicit clear", Effort: new("")}, {Text: "stay clear"},
		{Text: "set", Effort: new("high")}, {Text: "switch", Model: "simple"},
	} {
		if id, err := h.SendTurn(ctx, input); err != nil || id != input.Text {
			t.Fatal(id, err)
		}
	}
}

func TestCodexResumeError(t *testing.T) {
	ctx := testCtx(t)
	p := fake(t, pb.Provider_PROVIDER_CODEX, codexFakeInit+`
req=expect("thread/resume")
assert req["params"]["config"] == {"mcp_servers":{"skid":dict(skid("new"),tool_timeout_sec=600)}}
assert req["params"]["threadId"] == "empty" and req["params"]["approvalPolicy"] == "never"
send({"id":req["id"],"error":{"code":-32600,"message":"thread has no turns"}})
`)
	if _, err := Open(ctx, StartConfig{SessionID: "new", Control: testControl(), Profile: p, CWD: p.Home, NativeID: "empty"}); err == nil || !strings.Contains(err.Error(), "-32600") {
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
prefix={"acceptWithExecpolicyAmendment":{"execpolicy_amendment":["git","-C","a  b",""]}}
ask(95,"item/commandExecution/requestApproval",availableDecisions=["acceptForSession",rule,prefix],command="pwd",itemId="cmd")
assert response(95)=={"decision":rule}
send({"method":"serverRequest/resolved","params":{"threadId":"t","requestId":95}})
ask(96,"item/permissions/requestApproval",permissions={"network":{"enabled":True}},reason="  Need network\n access  ",itemId="policy")
assert response(96)=={"scope":"session","permissions":{"network":{"enabled":True}}}
ask(97,"item/fileChange/requestApproval")
send({"method":"serverRequest/resolved","params":{"threadId":"t","requestId":97}})
send({"method":"thread/name/updated","params":{"threadId":"t","threadName":"done"}})
for rid in [1,1,95,"95"]:
    ask(rid,"item/fileChange/requestApproval")
for params in [{}, {"requestId":1}, {"requestId":95}]:
    send({"method":"serverRequest/resolved","params":params})
assert response("95") == {"decision":"accept"}
send({"method":"thread/name/updated","params":{"threadId":"t","threadName":"typed reply"}})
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
	open := func() *pb.Interaction {
		t.Helper()
		e := next()
		i := e.GetInteractionOpened()
		if i == nil || e.Incarnation != 37 || !strings.HasPrefix(i.ProviderRequestId, "37:") {
			t.Fatal(e)
		}
		return i
	}
	answer := func(i *pb.Interaction, a *pb.InteractionAnswer) {
		t.Helper()
		if err := h.Answer(ctx, i.ProviderRequestId, a); err != nil {
			t.Fatal(err)
		}
	}
	answer(open(), question(nil))
	answer(open(), &pb.InteractionAnswer{Kind: &pb.InteractionAnswer_Cancel{Cancel: true}})
	i := open()
	if q := i.GetQuestion(); len(q.GetItems()) != 1 || q.Items[0].Id != "port" {
		t.Fatal(q)
	}
	answer(i, question(map[string][]string{"port": {"7"}}))
	i = open()
	q := i.GetQuestion().GetItems()[0]
	if i.IsBlocking || !q.Secret || !q.AllowOther || q.Prompt != "which?" || q.Options[0].Description != "desc" {
		t.Fatal(i)
	}
	answer(i, question(map[string][]string{"q": {"x"}}))
	i = open()
	prompt := i.GetPermission()
	if prompt.GetToolName() != "bash" || prompt.GetSummary() != "pwd" || prompt.GetToolCallId() != "cmd" {
		t.Fatal(prompt)
	}
	opts := prompt.Options
	if len(opts) != 3 || opts[0].OptionId != "acceptForSession" || opts[0].Label != "allow for session" ||
		opts[0].OptionKind != pb.PermissionOptionKind_PERMISSION_OPTION_KIND_ALLOW_ALWAYS ||
		opts[2].Label != `always allow git -C "a  b" ""` || opts[1].Label != "always deny example.test" ||
		opts[1].OptionKind != pb.PermissionOptionKind_PERMISSION_OPTION_KIND_REJECT_ALWAYS {
		t.Fatal(opts)
	}
	stale := strings.Replace(i.ProviderRequestId, "37:", "0:", 1)
	if err := h.Answer(ctx, stale, choosePermission(opts[1].OptionId)); ErrorCode(err) != pb.RefusalCode_REFUSAL_CODE_INTERACTION_NOT_PENDING {
		t.Fatalf("stale answer %q: %v", stale, err)
	}
	answer(i, choosePermission(opts[1].OptionId))
	i = open()
	if p := i.GetPermission(); p.GetToolName() != "perms" || p.GetSummary() != "Need network access" || p.GetToolCallId() != "policy" {
		t.Fatal(p)
	}
	answer(i, choosePermission("session"))
	i = open()
	if e := next(); e.GetInteractionResolved().GetProviderRequestId() != i.ProviderRequestId {
		t.Fatal(e)
	}
	if err := h.Answer(ctx, i.ProviderRequestId, choosePermission("accept")); ErrorCode(err) != pb.RefusalCode_REFUSAL_CODE_INTERACTION_NOT_PENDING {
		t.Fatal("withdrew file approval but accepted a late answer")
	}
	if e := next(); e.GetTitleUpdated().GetTitle() != "done" {
		t.Fatal(e)
	}
	var ids []string
	var last uint64
	for range 4 {
		id := open().ProviderRequestId
		_, counter, _ := strings.Cut(id, ":")
		n, err := strconv.ParseUint(counter, 10, 64)
		if err != nil || n <= last {
			t.Fatal(ids, id)
		}
		last = n
		ids = append(ids, id)
	}
	repeated := map[string]bool{ids[0]: true, ids[1]: true}
	for range 2 {
		id := next().GetInteractionResolved().GetProviderRequestId()
		if !repeated[id] {
			t.Fatal(ids, id)
		}
		delete(repeated, id)
	}
	if id := next().GetInteractionResolved().GetProviderRequestId(); id != ids[2] {
		t.Fatal(ids, id)
	}
	if err := h.Answer(ctx, ids[3], choosePermission("accept")); err != nil {
		t.Fatal(err)
	}
	if e := next(); e.GetTitleUpdated().GetTitle() != "typed reply" {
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
			p := fake(t, pb.Provider_PROVIDER_CODEX, codexFakeInit+`
reply(expect('account/read'),{'account':{'type':'chatgpt'}})
reply(expect('account/rateLimits/read'),`+data+`)
sys.stdin.read()
`)
			out, err := ReadQuota(testCtx(t), p)
			if err != nil {
				t.Fatal(err)
			}
			if out == nil || out.RemainingPercent == nil || *out.RemainingPercent != 0 || out.RefillAtUnixMs != 15000 {
				t.Fatal(out)
			}
		})
	}
}

func TestListModels(t *testing.T) {
	t.Setenv("SKID_HUB_URL", "stale")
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
    {"value":"claude-opus-v1"},
    {"value":"opus","displayName":"Opus","resolvedModel":"claude-opus-v1","supportsEffort":True,"supportedEffortLevels":["low","","max","low"]},
    {"value":"default","resolvedModel":"claude-opus-v1","supportedEffortLevels":["high"]},
    {"value":"custom"},{"value":"opus"},{"value":""},
    {"value":"claude-legacy","overflow":True},
    {"value":"claude-fable-5-2","overflow":False},
]
send({"type":"control_response","response":{"request_id":req["request_id"],"subtype":"success","response":{"account":{"tokenSource":"oauth"},"models":rows}}})
sys.stdin.read()
`, []*pb.ModelInfo{
			{Id: "haiku", Label: "Haiku"},
			{Id: "opus", Label: "Opus", Efforts: []string{"low", "max"}, IsDefault: true},
			{Id: "custom", Label: "custom"},
			{Id: "claude-fable-5-2", Label: "claude-fable-5-2"},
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

func TestAgySignedOutProbes(t *testing.T) {
	p := fake(t, pb.Provider_PROVIDER_AGY, `
os.write(2, b"Error: Please sign i")
os.write(2, b"n\n")
sys.exit(1)
`)
	if models, err := ListModels(testCtx(t), p); len(models) != 0 || ErrorCode(err) != pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED {
		t.Fatal(models, err)
	}
	if q, err := ReadQuota(testCtx(t), p); q == nil || q.RemainingPercent != nil || ErrorCode(err) != pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED {
		t.Fatal(q, err)
	}
	if h, err := Open(testCtx(t), StartConfig{Profile: p}); h != nil || ErrorCode(err) != pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED {
		t.Fatal(h, err)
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
