package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	"google.golang.org/protobuf/proto"
)

func TestToolNormalization(t *testing.T) {
	for input, want := range map[string]string{
		"NotebookEdit": "edit", "delete": "edit", "move": "edit", "write_to_file": "edit", "edit_file": "edit",
		"replace_file_content": "edit", "multi_replace_file_content": "edit", "ToolSearch": "grep", "call_mcp_tool": "mcp",
		" Execute ": "bash", "apply_patch": "edit", "read_file": "read",
		"mcp__server__read": "mcp", "Task": "agent", "Custom action": "custom", "": "tool",
	} {
		if got := normalizeToolName(input); got != want {
			t.Errorf("%q: got %q, want %q", input, got, want)
		}
	}
	for _, tc := range []struct {
		input object
		want  string
	}{
		{object{"input": object{"command": "  ls\n  -la "}, "title": "ignored"}, "ls -la"},
		{object{"changes": []any{object{"path": "z"}, "a"}}, "z, a"},
		{object{"changes": object{"z": nil, "a": nil}}, "a, z"},
		{object{"prompt": strings.Repeat("x", 159) + "é"}, strings.Repeat("x", 159)},
	} {
		if got := new(stdioProc).summarizeInput(tc.input); got != tc.want {
			t.Errorf("%v: got %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestShellSummaries(t *testing.T) {
	for command, want := range map[string]string{
		`/bin/zsh -lc 'echo '\''yes'\'''`:    "echo 'yes'",
		`/usr/bin/bash -cl "echo \"hi\" \\"`: `echo "hi" \`,
		"sh\t-c\tls":                         "ls",
		`bash -c 'a' && 'b'`:                 `'a' && 'b'`,
		`bash -c "a" && "b"`:                 `"a" && "b"`,
		`sh -c "a\"`:                         `"a\"`,
		"bash -c 'ls' \t ":                   "ls",
		"bash -c   ":                         "bash -c   ",
		`bash -c ''`:                         `bash -c ''`,
		`bash -c "   "`:                      `bash -c "   "`,
		"sh -c \"\\\n\"":                     "sh -c \"\\\n\"",
		`sh -c "echo \$x"`:                   `echo $x`,
		`sh -c "echo \\$x"`:                  `echo \$x`,
		"sh -c \"echo \\`x\\`\"":             "echo `x`",
		"sh -c \"echo a\\\nb\"":              "echo ab",
		`sh -c "echo \n"`:                    `echo \n`,
		`sh -c 'sh -c "ls"'`:                 `sh -c "ls"`,
		`'a'`:                                `'a'`,
		`/usr/local/bin/bash -lc 'ls'`:       `/usr/local/bin/bash -lc 'ls'`,
		"bash\n-c ls":                        "bash\n-c ls",
	} {
		if got := unwrapCommand(command); got != want {
			t.Errorf("%q: got %q, want %q", command, got, want)
		}
	}
	r := &claudeRun{stdioProc: &stdioProc{cwd: "/repo"}}
	for _, cmd := range []string{"cd /repo\nls", "cd\n/repo; ls", "cd /repo\n&& ls", "cd /repo &&  ", "cd /other; ls",
		"cd /repo/../repo && ls", `cd "$DIR" && ls`, `cd '/repo' 'oops' && ls`} {
		if got := r.stripCD(cmd); got != cmd {
			t.Errorf("stripped %q to %q", cmd, got)
		}
	}
	for _, tc := range []struct{ cwd, command, want string }{
		{"/", "cd / && ls", "ls"},
		{"/repo", "cd\t--\t/repo/ ;\tls", "ls"},
		{"/repo", "cd /repo&&ls", "ls"},
		{"/a b", `cd "/a b" && ls`, "ls"},
		{"/a'b", `cd '/a'\''b' && ls`, "ls"},
		{"/$DIR", `cd '/$DIR' && ls`, "ls"},
		{"/$DIR", `cd "/$DIR" && ls`, `cd "/$DIR" && ls`},
		{"/`pwd`", "cd \"/`pwd`\"; ls", "cd \"/`pwd`\"; ls"},
		{`/a\b`, `cd "/a\b"; ls`, `cd "/a\b"; ls`},
		{"/a{1..1}", "cd /a{1..1} && ls", "cd /a{1..1} && ls"},
		{"/a*", "cd /a* && ls", "cd /a* && ls"},
		{"/link/..", "cd /; ls", "cd /; ls"},
	} {
		r.cwd = tc.cwd
		if got := r.stripCD(tc.command); got != tc.want {
			t.Errorf("%q: got %q, want %q", tc.command, got, tc.want)
		}
	}
}

func TestToolPaths(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cwd := home + "/repo"
	if err := os.Mkdir(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	link := t.TempDir() + "/alias"
	if err := os.Symlink(home, link); err != nil {
		t.Fatal(err)
	}
	r := new(stdioProc)
	cfg := StartConfig{SessionID: "test", CWD: link + "/repo", HomeDir: link}
	if err := r.spawn(t.Context(), cfg, "/bin/cat", "", nil, nil, nil, nil, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	defer r.stop()
	for path, want := range map[string]string{
		cwd + "/a": "a", link + "/repo/./b": "b", cwd: "~/repo", home: "~", link: "~",
		link + "/other": "~/other", home + "/repo2/x": "~/repo2/x", cwd + "/..a": "..a",
		"/else//a/./b": "/else/a/b", "./x/../y": "./x/../y", "a//b": "a//b",
		cwd + "/link/../c": cwd + "/link/../c", cwd + "/..": cwd + "/..",
	} {
		if got := r.displayPath(path); got != want {
			t.Errorf("%q: got %q, want %q", path, got, want)
		}
	}
	for _, dir := range []string{cwd, link + "/repo"} {
		if got := (&claudeRun{stdioProc: r}).stripCD("cd '" + dir + "' && ls"); got != "ls" {
			t.Fatal(got)
		}
	}
	r.cwd, r.homeDir = "/alias/../unsafe", "/link/../unsafe"
	if got := r.displayPath("/unsafe/x"); got != "/unsafe/x" {
		t.Fatal(got)
	}
	if got := r.displayPath(cwd + "/x"); got != "x" {
		t.Fatal(got)
	}
	r.cwd, r.homeDir = "/"+strings.Repeat("d", 180), "/users/me"
	for _, key := range strings.Fields("path file_path Path TargetFile AbsolutePath SearchPath DirectoryPath") {
		if got := r.summarizeInput(object{"title": "bad", "rawInput": object{key: " " + r.cwd + "/file \t"}}); got != "file" {
			t.Error(key, got)
		}
	}
	for _, tc := range []struct {
		in   object
		want string
	}{
		{object{"changes": []any{object{"path": r.cwd + "/x"}, "/users/me/y"}}, "x, ~/y"},
		{object{"changes": []any{" " + r.cwd + "/a ", "   "}}, "a"},
		{object{"changes": object{r.cwd + "/x": nil, "/users/me/y": nil}}, "x, ~/y"},
		{object{"rawInput": object{"Query": "/users/me/search"}, "title": "bad"}, "/users/me/search"},
		{object{"rawInput": object{"Url": "https://example.test"}, "title": "bad"}, "https://example.test"},
		{object{"rawInput": object{"CommandLine": "cat /users/me/x"}, "title": "bad"}, "cat /users/me/x"},
	} {
		if got := r.summarizeInput(tc.in); got != tc.want {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
}

func TestCodexActions(t *testing.T) {
	r := &codexRun{stdioProc: &stdioProc{cwd: "/repo", events: make(chan []*pb.SessionEvent, 1), pending: map[string]pendingReq{}}}
	read := object{"type": "read", "path": "/repo/a"}
	search, list := object{"type": "search"}, object{"type": "listFiles"}
	for _, tc := range []struct {
		actions       []any
		name, summary string
	}{
		{nil, "bash", "cat a b"},
		{[]any{read, object{"type": "read", "path": " /repo/b\t"}}, "read", "a, b"},
		{[]any{object{"type": "read"}}, "read", "cat a b"},
		{[]any{read, object{"type": "read"}}, "read", "cat a b"},
		{[]any{object{"type": "read", "path": " \t"}, read}, "read", "cat a b"},
		{[]any{read, list, search}, "grep", "cat a b"},
		{[]any{search, object{"type": "unknown"}}, "bash", "cat a b"},
	} {
		item := object{"type": "commandExecution", "command": `/bin/zsh -lc 'cat a b'`, "commandActions": tc.actions}
		r.frame(object{"method": "item/started", "params": object{"item": item}})
		codexApproval(r, 1, "item/commandExecution/requestApproval", item)
		checkPermissionTool(t, r.stdioProc, tc.name, tc.summary, "")
	}
	for _, tc := range []struct{ server, tool, want string }{
		{" files ", " stat ", "files/stat"}, {"", "stat", "file"}, {" \t", "stat", "file"}, {"files", " ", "file"},
	} {
		item := object{"type": "mcpToolCall", "server": tc.server, "tool": tc.tool, "arguments": object{"path": "/repo/file"}}
		if name, summary := r.codexTool("mcpToolCall", item); name != "mcp" || summary != tc.want {
			t.Fatal(name, summary)
		}
	}
}

func checkPermissionTool(t *testing.T, r *stdioProc, name, summary, intent string) {
	t.Helper()
	e := takeEvents(t, r, 2)
	call, p := e[0].GetToolCall(), e[1].GetInteractionOpened().GetPermission()
	if call.GetToolName() != name || call.Summary != summary || call.Intent != intent || p.GetToolName() != name || p.Summary != summary {
		t.Fatal(call, p)
	}
}

func TestResolveModelEffort(t *testing.T) {
	for _, tc := range []struct {
		model                 string
		effort                *string
		wantModel, wantEffort string
	}{
		{"", nil, "a", "high"},
		{"a", new(""), "a", ""},
		{"b", nil, "b", ""},
		{"b", new("low"), "b", "low"},
	} {
		if model, effort := resolveModelEffort("a", "high", tc.model, tc.effort); model != tc.wantModel || effort != tc.wantEffort {
			t.Errorf("%+v: %q %q", tc, model, effort)
		}
	}
}

func TestClaudeContextUsage(t *testing.T) {
	r := &claudeRun{stdioProc: &stdioProc{events: make(chan []*pb.SessionEvent, 1)}, activeModel: "root", contextSize: 200000}
	use := func(model string, tokens int) {
		r.assistantUsage(object{"model": model, "usage": object{"input_tokens": tokens}})
	}
	use("root", 51)
	r.resultUsage(object{"single": object{"contextWindow": 210000}})
	r.resultUsage(object{"single": object{"contextWindow": 220000}}) // no assistant usage
	use("auto", 60)
	r.resultUsage(object{"root": object{"contextWindow": 220000}, "auto": object{"contextWindow": 300000}})
	close(r.events)
	var got [][2]int64
	for _, e := range <-r.events {
		u := e.GetUsageUpdated()
		got = append(got, [2]int64{u.ContextUsed, u.ContextSize})
	}
	if !slices.Equal(got, [][2]int64{{51, 200000}, {51, 210000}, {60, 300000}}) {
		t.Fatal(got)
	}
}

func TestModels(t *testing.T) {
	check := func(got, want []*pb.ModelInfo) {
		t.Helper()
		if !proto.Equal(&pb.ProfileInfo{Models: got}, &pb.ProfileInfo{Models: want}) {
			t.Fatal(got)
		}
	}
	check(parseClaudeModels([]any{
		object{"value": "haiku", "supportsEffort": false, "supportedEffortLevels": []any{"high"}},
		object{"value": "claude-opus-v1"}, object{"value": "claude-legacy", "overflow": true},
		object{"value": "opus", "resolvedModel": "claude-opus-v1", "supportedEffortLevels": []any{"low", "", "max", "low"}},
		object{"value": "default", "resolvedModel": "claude-opus-v1"}, object{"value": "opus"},
	}), []*pb.ModelInfo{{Id: "haiku", Label: "haiku"}, {Id: "opus", Label: "opus", Efforts: []string{"low", "max"}, IsDefault: true}})
	low := object{"reasoningEffort": "low"}
	check(parseCodexModels([]any{
		object{"id": "secret", "hidden": true}, object{},
		object{"id": "preset", "model": "actual", "displayName": "Actual", "isDefault": true, "defaultReasoningEffort": "medium",
			"supportedReasoningEfforts": []any{low, object{}, object{"reasoningEffort": "medium"}, low}},
		object{"id": "fallback"},
	}), []*pb.ModelInfo{{Id: "actual", Label: "Actual", Efforts: []string{"low", "medium"}, DefaultEffort: "medium", IsDefault: true}, {Id: "fallback", Label: "fallback"}})
	check(parseAgyModels([]byte("z-persistent\tZ (Persistent)\tmetadata\r\na-max\tA Max\nplain\t\n\tmissing id\nz-Low\tZ (LOW)\nb-high\tB (Low)\nz-max\tZ (Max)\nz-low\tZ (Low)\n")), []*pb.ModelInfo{
		{Id: "z", Label: "Z", Efforts: []string{"low", "max", "persistent"}},
		{Id: "a-max", Label: "A Max"},
		{Id: "plain", Label: "plain"},
		{Id: "b-high", Label: "B (Low)"},
	})
}

func TestCodexApprovalLabels(t *testing.T) {
	r := &codexRun{stdioProc: &stdioProc{events: make(chan []*pb.SessionEvent, 1), pending: map[string]pendingReq{}}}
	codexApproval(r, 1, "item/commandExecution/requestApproval", object{
		"proposedExecpolicyAmendment": []any{"git", "-C", "a  b", "", "line\nbreak"},
	})
	options := r.NextEvents()[0].GetInteractionOpened().GetPermission().Options
	if len(options) != 3 || options[1].Label != `always allow git -C "a  b" "" "line\nbreak"` {
		t.Fatal(options)
	}
}

func TestFormScalars(t *testing.T) {
	for _, tc := range []struct {
		kind, value string
		valid       bool
	}{
		{"integer", "9007199254740993", true}, {"number", "2.25", true}, {"boolean", "false", true},
		{"integer", "2.5", false}, {"boolean", "null", false}, {"number", "NaN", false},
	} {
		_, respond := form(1, object{"properties": object{"key": object{"type": tc.kind}}}, "", false)
		values := &pb.QuestionAnswerMap{Answers: map[string]*pb.QuestionAnswer{"key": {Values: []string{tc.value}}}}
		reply, err := respond(&pb.InteractionAnswer{Kind: &pb.InteractionAnswer_QuestionAnswers{QuestionAnswers: values}})
		if tc.valid {
			if err != nil || jsonText(obj(reply["result"])["content"]) != `{"key":`+tc.value+`}` {
				t.Fatal(tc, reply, err)
			}
		} else if ErrorCode(err) != pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT {
			t.Fatal(tc, err)
		}
	}
}

// Sanitized provider captures from scratch/probes/{claude,agy,codex}/frames.jsonl.
// Each replay cites the source lines and marks injected interleavings.
func takeEvents(t *testing.T, r *stdioProc, want int) []*pb.SessionEvent {
	t.Helper()
	var events []*pb.SessionEvent
	select {
	case events = <-r.events:
	default:
	}
	if len(events) != want {
		t.Fatalf("got %d events, want %d: %v", len(events), want, events)
	}
	return events
}

func scopedEvents(t *testing.T, r *stdioProc, id string, want int) []*pb.SessionEvent {
	t.Helper()
	events := takeEvents(t, r, want)
	for _, e := range events {
		if e.ScopeId != id || e.TurnId != r.active || e.WorkerSeq == 0 || e.GetMessage().GetPartial() {
			t.Fatal(e)
		}
	}
	return events
}

func testProc(t *testing.T, stdin io.Writer) *stdioProc {
	life, halt := context.WithCancel(t.Context())
	t.Cleanup(halt)
	return &stdioProc{life: life, halt: halt, stdin: json.NewEncoder(stdin), wrapCall: rpcCall,
		writes: make(chan struct{}, 1), read: make(chan struct{}), events: make(chan []*pb.SessionEvent, 1), pending: make(map[string]pendingReq)}
}

func testAgy(p *stdioProc) *agyRun {
	return &agyRun{stdioProc: p, tools: make(map[string]agyToolInfo), options: map[string]*agyOption{
		"model": {configReady: make(chan struct{})}, "thought_level": {configReady: make(chan struct{})},
	}}
}

func claudeLifecycle(id, state string) object {
	return object{"type": "command_lifecycle", "command_uuid": id, "state": state}
}

func TestClaudeBackgroundTask(t *testing.T) {
	// claude/frames.jsonl:376,140,392,414,406. Inject lifecycle takes, then finish the parent mid-tool.
	const turn = "id-1"
	const task = "a2ff657a3a5e1bfaa"
	const tool = "toolu_01XDaiki48WdQ4YqCXKR6sRw"
	r := &claudeRun{stdioProc: &stdioProc{events: make(chan []*pb.SessionEvent, 1)},
		tools: make(map[string][2]string), toolToTask: make(map[string]string)}
	for _, id := range []string{turn, "id-2"} {
		r.buffered = &claudeBuffered{id: id, ack: make(chan error, 1)}
		r.frame(claudeLifecycle(id, "started"))
	}
	r.buffered = &claudeBuffered{id: "pending", ack: make(chan error, 1)}
	r.scan(strings.NewReader(`{"type":"user","message":{"role":"user","content":[{"type":"text","text":"Launch ONE background subagent using the Agent tool (`+"`"+`run_in_background: true`+"`"+`) whose sole job is to run bash `+"`"+`sleep 2 && echo BG_OK`+"`"+` and reply with `+"`"+`BG_OK`+"`"+`. Immediately after launching it, reply `+"`"+`LAUNCHED`+"`"+` and do nothing else."}]},"session_id":"id-3","parent_tool_use_id":null,"uuid":"id-1","timestamp":"2026-12-17T00:07:34.265Z","isReplay":true}
{"type":"user","message":{"role":"user","content":[{"type":"text","text":"Launch ONE background subagent using the Agent tool (`+"`"+`run_in_background: true`+"`"+`) whose sole job is to run bash `+"`"+`sleep 2 && echo BG_OK`+"`"+` and reply with `+"`"+`BG_OK`+"`"+`. Immediately after launching it, reply `+"`"+`LAUNCHED`+"`"+` and do nothing else."}]},"session_id":"id-4","parent_tool_use_id":null,"uuid":"id-2","timestamp":"2026-12-17T00:06:33.653Z","isReplay":true}
{"type":"system","subtype":"task_started","task_id":"a2ff657a3a5e1bfaa","run_id":"0mxqsvooa-2534d6e3","tool_use_id":"toolu_01XDaiki48WdQ4YqCXKR6sRw","description":"Run sleep probe","subagent_type":"general-purpose","is_backgrounded":true,"spawn_depth":1,"task_type":"local_agent","prompt":"Run the bash command `+"`"+`sleep 2 && echo BG_OK`+"`"+` and reply with only `+"`"+`BG_OK`+"`"+`.","accepts_messages":true,"uuid":"id-5","session_id":"id-3","written_at":"2026-12-17T00:07:35.339Z"}
{"type":"assistant","message":{"model":"claude-haiku-5-5","id":"msg_011Ci6KkLdntBUe5termMYRD","type":"message","role":"assistant","content":[{"type":"tool_use","id":"toolu_01K3np1F7NqpVURePYkxqqKY","name":"Bash","input":{"command":"sleep 2 && echo BG_OK","description":"Sleep 2 seconds then echo marker"},"caller":{"type":"direct"}}],"container":null,"stop_reason":null,"stop_sequence":null,"stop_details":null,"usage":{"input_tokens":2,"cache_creation_input_tokens":12904,"cache_read_input_tokens":26405,"cache_creation":{"ephemeral_5m_input_tokens":12904,"ephemeral_1h_input_tokens":0},"output_tokens":16,"service_tier":"standard","inference_geo":"global","speed":"standard"},"input_transformations":[],"diagnostics":null,"context_management":null},"parent_tool_use_id":"toolu_01XDaiki48WdQ4YqCXKR6sRw","agent_id":"a2ff657a3a5e1bfaa","session_id":"id-3","uuid":"id-6","timestamp":"2026-12-17T00:07:38.149Z","request_id":"req_011Ci6KkLa5WHGjDoYEPEmMH","subagent_type":"general-purpose","task_description":"Run sleep probe"}
{"duration_api_ms":1645,"stop_reason":"end_turn","session_id":"id-3","total_cost_usd":0,"usage":{"input_tokens":4,"cache_creation_input_tokens":5311,"cache_read_input_tokens":71584,"output_tokens":144,"output_tokens_details":{"thinking_tokens":0},"server_tool_use":{"web_search_requests":0,"web_fetch_requests":0},"service_tier":"standard","cache_creation":{"ephemeral_1h_input_tokens":5311,"ephemeral_5m_input_tokens":0},"inference_geo":"global","iterations":[{"input_tokens":2,"output_tokens":9,"cache_read_input_tokens":35792,"cache_creation_input_tokens":5311,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":5311},"type":"message"}],"speed":"standard","fallback_credit":null},"modelUsage":{"claude-haiku-5-5":{"inputTokens":4,"outputTokens":144,"cacheReadInputTokens":71584,"cacheCreationInputTokens":5311,"webSearchRequests":0,"costUSD":0,"contextWindow":1000000,"maxOutputTokens":128000,"thinkingTokens":0,"cacheCreationEphemeral5mInputTokens":0,"cacheCreationEphemeral1hInputTokens":5311,"canonicalModel":"claude-haiku-5-5","provider":"firstParty","costBasis":"list"}},"permission_denials":[],"terminal_reason":"completed","fast_mode_state":"off","fast_mode_disabled_reason":"sdk_opt_in_required","subagent_stats":{"spawned":1,"requested":{"background":1,"foreground":0,"unset":0},"started_in_background":1,"max_depth":1,"spawned_by_subagents":0,"completed":0,"failed":0,"killed":{"parent":0,"user":0,"system":0},"refused":{"depth_limit":0,"concurrency_limit":0,"budget":0},"by_type":{"general-purpose":1}},"safety_stops":0,"is_error":false,"num_turns":2,"subtype":"success","api_error_status":null,"result":"LAUNCHED","ttft_ms":1089,"type":"result","duration_ms":1812,"uuid":"id-7","begun_message_ids":["msg_011Ci6Kk93Xvfzau7Kf8mbno","msg_011Ci6KkDb8NQeaPgXWQpvJk"],"ttft_stream_ms":745,"time_to_request_ms":162,"first_content_frame_ms":745,"user_message_uuid":"id-1","user_message_uuids":["id-1"],"request_sent_wall_ms":1797466054409,"first_request_input_tokens":35794,"first_request_cache_read_input_tokens":35792,"queued_turn_count":0,"result_index":0,"model_usage_since_last_result":{"claude-haiku-5-5":{"inputTokens":4,"outputTokens":144,"cacheReadInputTokens":71584,"cacheCreationInputTokens":5311,"webSearchRequests":0,"costUSD":0,"contextWindow":1000000,"maxOutputTokens":128000,"thinkingTokens":0,"cacheCreationEphemeral5mInputTokens":0,"cacheCreationEphemeral1hInputTokens":5311,"canonicalModel":"claude-haiku-5-5","provider":"firstParty","costBasis":"list"}},"credential_expires_at":null,"written_at":"2026-12-17T00:07:36.059Z"}`), r.frame)
	e := takeEvents(t, r.stdioProc, 7)
	use := e[4]
	if !e[0].GetTurnLifecycle().GetStarted() || e[0].TurnId != turn || e[1].GetInputTakenId() != turn ||
		e[2].GetInputTakenId() != "id-2" || e[2].TurnId != turn || e[3].ScopeId != task || e[3].ItemId != tool ||
		e[3].GetScopeLifecycle().GetLabel() != "Run sleep probe" || e[3].GetScopeLifecycle().GetStatus() != pb.ScopeStatus_SCOPE_STATUS_RUNNING ||
		use.ScopeId != task || use.TurnId != turn || use.WorkerSeq == 0 || use.GetToolCall().GetStatus() != pb.ToolCallStatus_TOOL_CALL_STATUS_IN_PROGRESS ||
		use.GetToolCall().GetToolName() != "bash" || use.GetToolCall().GetSummary() != "sleep 2 && echo BG_OK" ||
		e[5].GetMessage().GetText() != "LAUNCHED" || e[6].GetTurnLifecycle() == nil || e[6].TurnId != turn ||
		r.active != "" || r.buffered.id != "pending" || r.toolToTask[tool] != task {
		t.Fatal(e, r.buffered, r.toolToTask)
	}

	// claude/frames.jsonl:416,417,419. The parent has already finished.
	r.scan(strings.NewReader(`{"type":"user","message":{"role":"user","content":[{"tool_use_id":"toolu_01K3np1F7NqpVURePYkxqqKY","type":"tool_result","content":"BG_OK","is_error":false}]},"parent_tool_use_id":"toolu_01XDaiki48WdQ4YqCXKR6sRw","agent_id":"a2ff657a3a5e1bfaa","session_id":"id-3","uuid":"id-8","timestamp":"2026-12-17T00:07:40.628Z","tool_result_meta":[{"id":"toolu_01K3np1F7NqpVURePYkxqqKY","permission_decision":{"decision":"accept","source":"config","reason_type":"mode"}}],"subagent_type":"general-purpose","task_description":"Run sleep probe"}
{"type":"assistant","message":{"model":"claude-haiku-5-5","id":"msg_011Ci6KkbYV9u2bcho2jZcGj","type":"message","role":"assistant","content":[{"type":"text","text":"BG_OK"}],"container":null,"stop_reason":null,"stop_sequence":null,"stop_details":null,"usage":{"input_tokens":2,"cache_creation_input_tokens":129,"cache_read_input_tokens":39309,"cache_creation":{"ephemeral_5m_input_tokens":129,"ephemeral_1h_input_tokens":0},"output_tokens":7,"service_tier":"standard","inference_geo":"global","speed":"standard"},"input_transformations":[],"diagnostics":null,"context_management":null},"parent_tool_use_id":"toolu_01XDaiki48WdQ4YqCXKR6sRw","agent_id":"a2ff657a3a5e1bfaa","session_id":"id-3","uuid":"id-9","timestamp":"2026-12-17T00:07:41.161Z","request_id":"req_011Ci6KkbQ3oCpKzohYApHEB","subagent_type":"general-purpose","task_description":"Run sleep probe"}
{"type":"system","subtype":"task_notification","task_id":"a2ff657a3a5e1bfaa","run_id":"0mxqsvooa-2534d6e3","tool_use_id":"toolu_01XDaiki48WdQ4YqCXKR6sRw","status":"completed","output_file":"/profile/tasks/a2ff657a3a5e1bfaa.output","summary":"BG_OK","summary_is_report":true,"report_message_uuids":["id-9"],"usage":{"total_tokens":39447,"tool_uses":2,"duration_ms":5860},"uuid":"id-11","session_id":"id-3","written_at":"2026-12-17T00:07:41.197Z"}`), r.frame)
	e = scopedEvents(t, r.stdioProc, task, 3)
	if e[0].GetToolCall().GetToolName() != "bash" || e[0].GetToolCall().GetSummary() != "sleep 2 && echo BG_OK" ||
		e[0].ItemId != use.ItemId || e[0].GetToolCall().GetStatus() != pb.ToolCallStatus_TOOL_CALL_STATUS_COMPLETED || len(r.tools) != 0 ||
		e[1].GetMessage().GetText() != "BG_OK" || e[2].GetScopeLifecycle().GetStatus() != pb.ScopeStatus_SCOPE_STATUS_COMPLETED || len(r.toolToTask) != 0 ||
		r.active != "" || r.lastText != "" || r.contextUsed != 0 || r.contextSize != 1000000 {
		t.Fatal(e, r.toolToTask, r.active, r.lastText, r.contextUsed, r.contextSize)
	}

	// claude/frames.jsonl:425,433. The task notification triggers an unsolicited continuation.
	r.scan(strings.NewReader(`{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Background prob"}},"session_id":"id-3","parent_tool_use_id":null,"uuid":"id-12","api_message_id":"msg_011Ci6Kke3o72WABwpKqvf7s"}
{"duration_api_ms":5481,"stop_reason":"end_turn","session_id":"id-3","total_cost_usd":0,"usage":{"input_tokens":2,"cache_creation_input_tokens":10108,"cache_read_input_tokens":41103,"output_tokens":23,"output_tokens_details":{"thinking_tokens":0},"server_tool_use":{"web_search_requests":0,"web_fetch_requests":0},"service_tier":"standard","cache_creation":{"ephemeral_1h_input_tokens":10108,"ephemeral_5m_input_tokens":0},"inference_geo":"global","iterations":[{"input_tokens":2,"output_tokens":23,"cache_read_input_tokens":41103,"cache_creation_input_tokens":10108,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":10108},"type":"message"}],"speed":"standard","fallback_credit":null},"modelUsage":{"claude-haiku-5-5":{"inputTokens":12,"outputTokens":513,"cacheReadInputTokens":185479,"cacheCreationInputTokens":47779,"webSearchRequests":0,"costUSD":0,"contextWindow":1000000,"maxOutputTokens":128000,"thinkingTokens":183,"cacheCreationEphemeral5mInputTokens":32360,"cacheCreationEphemeral1hInputTokens":15419,"canonicalModel":"claude-haiku-5-5","provider":"firstParty","costBasis":"list"}},"permission_denials":[],"terminal_reason":"completed","fast_mode_state":"off","fast_mode_disabled_reason":"sdk_opt_in_required","origin":{"kind":"task-notification","producer":"session-task","runId":"0mxqsvooa-2534d6e3"},"subagent_stats":{"spawned":1,"requested":{"background":1,"foreground":0,"unset":0},"started_in_background":1,"max_depth":1,"spawned_by_subagents":0,"completed":1,"failed":0,"killed":{"parent":0,"user":0,"system":0},"refused":{"depth_limit":0,"concurrency_limit":0,"budget":0},"by_type":{"general-purpose":1}},"safety_stops":0,"is_error":false,"num_turns":1,"subtype":"success","api_error_status":null,"result":"Background probe finished. The subagent returned `+"`"+`BG_OK`+"`"+`.","ttft_ms":679,"type":"result","duration_ms":693,"uuid":"id-13","begun_message_ids":["msg_011Ci6Kke3o72WABwpKqvf7s"],"ttft_stream_ms":590,"time_to_request_ms":18,"first_content_frame_ms":590,"queued_turn_count":0,"result_index":1,"model_usage_since_last_result":{"claude-haiku-5-5":{"inputTokens":8,"outputTokens":369,"cacheReadInputTokens":113895,"cacheCreationInputTokens":42468,"webSearchRequests":0,"costUSD":0,"contextWindow":1000000,"maxOutputTokens":128000,"thinkingTokens":183,"cacheCreationEphemeral5mInputTokens":32360,"cacheCreationEphemeral1hInputTokens":10108,"canonicalModel":"claude-haiku-5-5","provider":"firstParty","costBasis":"list"}},"credential_expires_at":null,"written_at":"2026-12-17T00:07:41.897Z"}`), r.frame)
	e = takeEvents(t, r.stdioProc, 4)
	id := e[0].TurnId
	if !e[0].GetTurnLifecycle().GetStarted() || id == "" || id == turn || id == "pending" ||
		!e[1].GetMessage().GetPartial() || e[1].TurnId != id || e[2].TurnId != id || e[2].GetMessage().GetPartial() ||
		e[3].TurnId != id || e[3].GetTurnLifecycle() == nil || r.active != "" || r.promotableTurnID != id || r.buffered.id != "pending" {
		t.Fatal(e, r.buffered)
	}

	// claude/frames.jsonl:377. An output UUID alone cannot claim a buffered input.
	r.scan(strings.NewReader(`{"type":"stream_event","event":{"type":"message_start","message":{"model":"claude-haiku-5-5","id":"msg_011Ci6Kk93Xvfzau7Kf8mbno","type":"message","role":"assistant","content":[],"container":null,"stop_reason":null,"stop_sequence":null,"stop_details":null,"usage":{"input_tokens":2,"cache_creation_input_tokens":0,"cache_read_input_tokens":35792,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":0},"output_tokens":16,"service_tier":"standard","inference_geo":"global","speed":"standard"},"input_transformations":[],"diagnostics":null,"context_management":null}},"session_id":"id-3","parent_tool_use_id":null,"uuid":"id-14","ttft_ms":583,"thinking_display":"updates","api_message_id":"msg_011Ci6Kk93Xvfzau7Kf8mbno","user_message_uuid":"id-1","user_message_uuids":["id-1"],"owed_rows":[]}`), r.frame)
	if e := takeEvents(t, r.stdioProc, 1)[0]; e.TurnId == turn || e.TurnId == id || !e.GetTurnLifecycle().GetStarted() || r.buffered.id != "pending" {
		t.Fatal(e, r.buffered)
	}
}

func TestClaudeScopeIdentity(t *testing.T) {
	// claude/frames.jsonl:341,347,350. Also exercise a missing and a distinct agent id.
	const task = "a5ad2562a1ee80783"
	const tool = "toolu_01JWiD6ngPV6AJJBj3YW5AxB"
	const user = `{"type":"user","message":{"role":"user","content":[{"type":"text","text":"[Request interrupted by user]"}]},"parent_tool_use_id":"toolu_01JWiD6ngPV6AJJBj3YW5AxB","agent_id":"a5ad2562a1ee80783","session_id":"id-15","uuid":"id-16","timestamp":"2026-12-17T00:07:29.447Z","subagent_type":"general-purpose","task_description":"Run sleep 30"}`
	r := &claudeRun{stdioProc: &stdioProc{events: make(chan []*pb.SessionEvent, 1), active: "root"},
		toolToTask: make(map[string]string), lastText: "parent", contextUsed: 3, contextSize: 100}
	r.scan(strings.NewReader(`{"type":"system","subtype":"task_started","task_id":"a5ad2562a1ee80783","run_id":"0mxqsvk44-6d6be117","tool_use_id":"toolu_01JWiD6ngPV6AJJBj3YW5AxB","description":"Run sleep 30","subagent_type":"general-purpose","is_backgrounded":true,"spawn_depth":1,"task_type":"local_agent","prompt":"Run the bash command `+"`"+`sleep 30`+"`"+` and nothing else. When it finishes, reply with one line: \"done\".","accepts_messages":true,"uuid":"id-17","session_id":"id-15","written_at":"2026-12-17T00:07:29.429Z"}`), r.frame)
	scopedEvents(t, r.stdioProc, task, 1)
	parentOnly := strings.Replace(user, task, "", 1)
	r.scan(strings.NewReader(parentOnly), r.frame)
	if e := scopedEvents(t, r.stdioProc, task, 1)[0]; e.GetMessage().GetRole() != pb.MessageRole_MESSAGE_ROLE_USER {
		t.Fatal(e)
	}
	r.scan(strings.NewReader(strings.Replace(user, task, "other", 1)), r.frame)
	scopedEvents(t, r.stdioProc, "other", 1)
	r.scan(strings.NewReader(`{"type":"system","subtype":"task_notification","task_id":"a5ad2562a1ee80783","run_id":"0mxqsvk44-6d6be117","tool_use_id":"toolu_01JWiD6ngPV6AJJBj3YW5AxB","status":"stopped","output_file":"/profile/tasks/a5ad2562a1ee80783.output","summary":"Run sleep 30","uuid":"id-18","session_id":"id-15","written_at":"2026-12-17T00:07:29.446Z"}
{"type":"user","message":{"role":"user","content":[{"type":"text","text":"[Request interrupted by user]"}]},"parent_tool_use_id":"toolu_01JWiD6ngPV6AJJBj3YW5AxB","agent_id":"a5ad2562a1ee80783","session_id":"id-15","uuid":"id-16","timestamp":"2026-12-17T00:07:29.447Z","subagent_type":"general-purpose","task_description":"Run sleep 30"}`), r.frame)
	if e := scopedEvents(t, r.stdioProc, task, 2); e[0].GetScopeLifecycle().GetStatus() != pb.ScopeStatus_SCOPE_STATUS_CANCELLED {
		t.Fatal(e)
	}
	r.scan(strings.NewReader(parentOnly), r.frame)
	scopedEvents(t, r.stdioProc, tool, 1)
	if r.active != "root" || r.lastText != "parent" || r.contextUsed != 3 || r.contextSize != 100 {
		t.Fatal("child changed parent state")
	}
}

func TestAgySubagents(t *testing.T) {
	if name := normalizeToolName("invoke_subagent"); name != "invoke_subagent" {
		t.Fatal(name)
	}
	// agy/frames.jsonl:53-60. The parent is still waiting after the launch acknowledgement.
	const call = "call_13974668591308113163"
	const launch = `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"id-19","update":{"sessionUpdate":"tool_call","toolCallId":"call_13974668591308113163","name":"invoke_subagent","args":{"Model":"flash_lite","Prompt":"Do not read files or search; immediately reply with the exact string SUBAGENT_42","Role":"Quick Responder","TypeName":"research"},"status":"in_progress","kind":"other","title":"Run invoke_subagent","rawInput":{"Model":"flash_lite","Prompt":"Do not read files or search; immediately reply with the exact string SUBAGENT_42","Role":"Quick Responder","TypeName":"research"}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"id-19","update":{"sessionUpdate":"tool_call_update","toolCallId":"call_13974668591308113163","name":"invoke_subagent","args":{"Model":"flash_lite","Prompt":"Do not read files or search; immediately reply with the exact string SUBAGENT_42","Role":"Quick Responder","TypeName":"research"},"status":"completed","kind":"other","title":"Run invoke_subagent","rawInput":{"Model":"flash_lite","Prompt":"Do not read files or search; immediately reply with the exact string SUBAGENT_42","Role":"Quick Responder","TypeName":"research"}}}}`
	r := testAgy(testProc(t, io.Discard))
	// Substitute the input ID for the capture's decimal prompt ID.
	if err := r.SendTurn(t.Context(), "", "parent", TurnInput{}); err != nil {
		t.Fatal(err)
	}
	// Insert a permission request without a name between the captured call and its acknowledgement.
	start, ack, _ := strings.Cut(launch, "\n")
	r.scan(strings.NewReader(start), r.frame)
	r.scan(strings.NewReader(`{"jsonrpc":"2.0","id":6,"method":"session/request_permission","params":{"toolCall":{"toolCallId":"`+call+`","kind":"other"},"options":[]}}`), r.frame)
	r.scan(strings.NewReader(ack), r.frame)
	e := takeEvents(t, r.stdioProc, 4)
	open := e[2].GetScopeLifecycle()
	if !e[0].GetTurnLifecycle().GetStarted() || e[1].GetInputTakenId() != "parent" || e[2].ScopeId != call || e[2].ItemId != call || e[2].WorkerSeq == 0 ||
		open.GetLabel() != "Quick Responder" || open.GetModel() != "flash_lite" || open.GetStatus() != pb.ScopeStatus_SCOPE_STATUS_RUNNING ||
		e[3].GetInteractionOpened().GetPermission().GetToolName() != "invoke_subagent" || r.tools[call].name != "invoke_subagent" {
		t.Fatal(e, r.tools)
	}
	if err := r.Answer(t.Context(), e[3].GetInteractionOpened().ProviderRequestId, &pb.InteractionAnswer{Kind: &pb.InteractionAnswer_Cancel{Cancel: true}}); err != nil {
		t.Fatal(err)
	}
	r.scan(strings.NewReader(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"id-19","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Waiting"},"messageId":"step-3"}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"id-19","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":" for the `+"`"+`research`+"`"+` subagent to reply..."},"messageId":"step-3"}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"id-19","update":{"sessionUpdate":"usage_update","used":10283,"size":1048576,"_meta":{"antigravity":{"turnUsage":{"inputTokens":12498,"outputTokens":247,"cachedReadTokens":7506,"cachedWriteTokens":0,"thoughtTokens":176,"totalTokens":20251}}}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"id-19","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"\n\nSUBAGENT_42"},"messageId":"step-5"}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"id-19","update":{"sessionUpdate":"usage_update","used":10443,"size":1048576,"_meta":{"antigravity":{"turnUsage":{"inputTokens":14701,"outputTokens":280,"cachedReadTokens":15713,"cachedWriteTokens":0,"thoughtTokens":203,"totalTokens":30694}}}}}}
{"jsonrpc":"2.0","result":{"stopReason":"end_turn","usage":{"inputTokens":14701,"outputTokens":280,"cachedReadTokens":15713,"cachedWriteTokens":0,"thoughtTokens":203,"totalTokens":30694}},"id":"parent"}`), r.frame)
	e = takeEvents(t, r.stdioProc, 8)
	if !strings.HasSuffix(e[5].GetMessage().GetText(), "SUBAGENT_42") || e[5].GetMessage().GetPartial() || e[6].ScopeId != call ||
		e[6].TurnId != "parent" || e[6].GetScopeLifecycle().GetStatus() != pb.ScopeStatus_SCOPE_STATUS_COMPLETED ||
		e[7].GetTurnLifecycle() == nil || e[7].GetTurnLifecycle().Started || len(r.tools) != 0 {
		t.Fatal(e, r.tools)
	}

	// Vary the captured launch outcome and prompt outcome independently.
	r.active = "parent"
	r.scan(strings.NewReader(strings.Replace(launch, "completed", "failed", 1)), r.frame)
	if e := scopedEvents(t, r.stdioProc, call, 2); e[1].GetScopeLifecycle().GetStatus() != pb.ScopeStatus_SCOPE_STATUS_FAILED || len(r.tools) != 0 {
		t.Fatal(e, r.tools)
	}
	r.scan(strings.NewReader(launch), r.frame)
	r.finishPromptLocked("cancelled", nil)
	if e := takeEvents(t, r.stdioProc, 3); e[1].GetScopeLifecycle().GetStatus() != pb.ScopeStatus_SCOPE_STATUS_CANCELLED || !e[2].GetTurnLifecycle().GetStopped() {
		t.Fatal(e)
	}
	r.active = "parent"
	r.scan(strings.NewReader(launch), r.frame)
	r.finishPromptLocked("cancelled", errors.New("prompt failed"))
	if e := takeEvents(t, r.stdioProc, 4); e[1].GetScopeLifecycle().GetStatus() != pb.ScopeStatus_SCOPE_STATUS_FAILED || e[2].GetError() == nil || e[3].GetTurnLifecycle().GetStopped() {
		t.Fatal(e)
	}
}

func TestCodexSubagents(t *testing.T) {
	const parent = "id-20"
	r := &codexRun{stdioProc: &stdioProc{events: make(chan []*pb.SessionEvent, 1), active: parent, promotableTurnID: parent}, scopes: make(map[string]struct{})}

	// codex/frames.jsonl:329,331,340,355,357,365,367,368,370,372. Interrupt has no completed activity.
	const child = "id-21"
	r.nativeID = "id-22"
	r.scan(strings.NewReader(`{"method":"item/started","params":{"item":{"type":"subAgentActivity","model":"gpt-6.2-sol","reasoningEffort":"low","id":"call_e115cd2bba61482f80fdbc3b8af3c0aa","kind":"started","agentThreadId":"id-21","agentPath":"/root/child","startedAtMs":1797466210777,"completedAtMs":null},"threadId":"id-22","turnId":"id-20","startedAtMs":1797466210777},"emittedAtMs":1797466210777}
{"method":"item/completed","params":{"item":{"type":"subAgentActivity","model":"gpt-6.2-sol","reasoningEffort":"low","id":"call_e115cd2bba61482f80fdbc3b8af3c0aa","kind":"started","agentThreadId":"id-21","agentPath":"/root/child","startedAtMs":1797466210777,"completedAtMs":1797466210777},"threadId":"id-22","turnId":"id-20","contentTokenCount":null,"completedAtMs":1797466210777},"emittedAtMs":1797466210778}
{"method":"turn/started","params":{"threadId":"id-21","turn":{"id":"id-23","clientTurnId":null,"rootTurnId":"id-20","items":[],"itemsView":"notLoaded","status":"inProgress","error":null,"startedAt":1797466210,"completedAt":null,"durationMs":null}},"emittedAtMs":1797466210783}
{"method":"turn/completed","params":{"threadId":"id-22","turn":{"id":"id-20","clientTurnId":null,"rootTurnId":"id-20","items":[{"type":"agentMessage","moderation":null,"id":"msg_09f1c3c07d8709e8016b232863bbe887d0aa360dea616abe24","text":"CHILD_LAUNCHED","phase":"final_answer","memoryCitation":null,"delivery":null,"questions":null,"startedAtMs":1797466211761,"completedAtMs":1797466211824}],"itemsView":"summary","status":"completed","error":null,"startedAt":1797466207,"completedAt":1797466211,"durationMs":4657}},"emittedAtMs":1797466211833}`), r.frame)
	e := takeEvents(t, r.stdioProc, 2)
	open := e[0].GetScopeLifecycle()
	if e[0].ScopeId != child || e[0].TurnId != parent || e[0].WorkerSeq == 0 || e[0].ItemId != "call_e115cd2bba61482f80fdbc3b8af3c0aa" ||
		open.GetLabel() != "/root/child" || open.GetModel() != "gpt-6.2-sol low" || open.GetStatus() != pb.ScopeStatus_SCOPE_STATUS_RUNNING ||
		e[1].GetTurnLifecycle() == nil ||
		e[1].GetTurnLifecycle().Started || e[1].TurnId != parent || r.active != "" || r.lastCompleted != parent {
		t.Fatal(e, r.active, r.lastCompleted)
	}
	r.scan(strings.NewReader(`{"method":"item/agentMessage/delta","params":{"threadId":"id-21","turnId":"id-23","itemId":"msg_0ddb3f06d46c1b14016b232864684487d093ba8bf8ef632ee9","delta":"I"},"emittedAtMs":1797466212432}
{"method":"item/completed","params":{"item":{"type":"agentMessage","moderation":null,"id":"msg_0ddb3f06d46c1b14016b232864684487d093ba8bf8ef632ee9","text":"I’ll run `+"`"+`sleep 30`+"`"+`.","phase":"commentary","memoryCitation":null,"delivery":null,"questions":null,"startedAtMs":1797466212432,"completedAtMs":1797466212827},"threadId":"id-21","turnId":"id-23","contentTokenCount":9,"completedAtMs":1797466212827},"emittedAtMs":1797466212828}
{"method":"item/started","params":{"item":{"type":"commandExecution","id":"exec-id-24","pluginId":null,"scriptPath":null,"command":"/bin/zsh -lc 'sleep 30'","cwd":"/work","processId":"75487","source":"unifiedExecStartup","status":"inProgress","commandActions":[{"type":"unknown","command":"sleep 30"}],"aggregatedOutput":null,"exitCode":null,"durationMs":null,"startedAtMs":1797466213402,"completedAtMs":null},"threadId":"id-21","turnId":"id-23","startedAtMs":1797466213402},"emittedAtMs":1797466213403}
{"method":"thread/tokenUsage/updated","params":{"threadId":"id-21","turnId":"id-23","tokenUsage":{"total":{"totalTokens":14934,"inputTokens":14890,"cachedInputTokens":13348,"cacheWriteInputTokens":0,"outputTokens":44,"reasoningOutputTokens":0},"last":{"totalTokens":14934,"inputTokens":14890,"cachedInputTokens":13348,"cacheWriteInputTokens":0,"outputTokens":44,"reasoningOutputTokens":0},"modelContextWindow":475000}},"emittedAtMs":1797466213406}
{"id":"cancel-running-5","result":{}}
{"method":"turn/completed","params":{"threadId":"id-21","turn":{"id":"id-23","clientTurnId":null,"rootTurnId":"id-20","items":[],"itemsView":"notLoaded","status":"interrupted","error":null,"startedAt":1797466210,"completedAt":1797466213,"durationMs":2626}},"emittedAtMs":1797466213408}`), r.frame)
	e = scopedEvents(t, r.stdioProc, child, 3)
	if e[0].GetMessage().GetText() != "I’ll run `sleep 30`." || e[1].GetToolCall().GetToolName() != "bash" ||
		e[1].GetToolCall().GetSummary() != "sleep 30" || e[2].GetScopeLifecycle().GetStatus() != pb.ScopeStatus_SCOPE_STATUS_CANCELLED ||
		len(r.scopes) != 0 || r.active != "" || r.lastCompleted != parent {
		t.Fatal(e, r.scopes)
	}

	// codex/frames.jsonl:179,188,215,217,220,222,223. The activity ends before the child's turn.
	const multiply = "id-25"
	r.active, r.nativeID = "parent", "id-26"
	r.scan(strings.NewReader(`{"method":"item/started","params":{"item":{"type":"subAgentActivity","model":"gpt-6.2-sol","reasoningEffort":"low","id":"call_808562558d114935ba1bf68a70638575","kind":"started","agentThreadId":"id-25","agentPath":"/root/multiply","startedAtMs":1797466109363,"completedAtMs":null},"threadId":"id-26","turnId":"id-27","startedAtMs":1797466109363},"emittedAtMs":1797466109363}
{"method":"turn/started","params":{"threadId":"id-25","turn":{"id":"id-28","clientTurnId":null,"rootTurnId":"id-27","items":[],"itemsView":"notLoaded","status":"inProgress","error":null,"startedAt":1797466109,"completedAt":null,"durationMs":null}},"emittedAtMs":1797466109369}
{"method":"item/agentMessage/delta","params":{"threadId":"id-25","turnId":"id-28","itemId":"msg_078fb8d3935cb892016b2327ff5eec87d0bb385ae00cd5ae9b","delta":"42"},"emittedAtMs":1797466111438}
{"method":"item/completed","params":{"item":{"type":"agentMessage","moderation":null,"id":"msg_078fb8d3935cb892016b2327ff5eec87d0bb385ae00cd5ae9b","text":"42","phase":"final_answer","memoryCitation":null,"delivery":null,"questions":null,"startedAtMs":1797466111438,"completedAtMs":1797466111477},"threadId":"id-25","turnId":"id-28","contentTokenCount":2,"completedAtMs":1797466111477},"emittedAtMs":1797466111478}
{"method":"item/started","params":{"item":{"type":"subAgentActivity","model":null,"reasoningEffort":null,"id":"subagent-completed-id-28","kind":"completed","agentThreadId":"id-25","agentPath":"/root/multiply","startedAtMs":1797466111482,"completedAtMs":null},"threadId":"id-26","turnId":"id-27","startedAtMs":1797466111482},"emittedAtMs":1797466111482}`), r.frame)
	e = scopedEvents(t, r.stdioProc, multiply, 2)
	if e[1].GetMessage().GetText() != "42" {
		t.Fatal(e)
	}
	r.scan(strings.NewReader(`{"method":"turn/completed","params":{"threadId":"id-25","turn":{"id":"id-28","clientTurnId":null,"rootTurnId":"id-27","items":[{"type":"agentMessage","moderation":null,"id":"msg_078fb8d3935cb892016b2327ff5eec87d0bb385ae00cd5ae9b","text":"42","phase":"final_answer","memoryCitation":null,"delivery":null,"questions":null,"startedAtMs":1797466111438,"completedAtMs":1797466111477}],"itemsView":"summary","status":"completed","error":null,"startedAt":1797466109,"completedAt":1797466111,"durationMs":2114}},"emittedAtMs":1797466111482}
{"method":"item/completed","params":{"item":{"type":"subAgentActivity","model":null,"reasoningEffort":null,"id":"subagent-completed-id-28","kind":"completed","agentThreadId":"id-25","agentPath":"/root/multiply","startedAtMs":1797466111482,"completedAtMs":1797466111482},"threadId":"id-26","turnId":"id-27","contentTokenCount":null,"completedAtMs":1797466111482},"emittedAtMs":1797466111482}`), r.frame)
	if e := scopedEvents(t, r.stdioProc, multiply, 1)[0]; e.GetScopeLifecycle().GetStatus() != pb.ScopeStatus_SCOPE_STATUS_COMPLETED {
		t.Fatal(e)
	}

	// Replay codex/frames.jsonl:375,377,389 as a foreign thread. Only the root has a send receipt.
	const foreign = "id-22"
	r.scan(strings.NewReader(`{"method":"turn/started","params":{"threadId":"id-22","turn":{"id":"id-29","clientTurnId":null,"rootTurnId":"id-29","items":[],"itemsView":"notLoaded","status":"inProgress","error":null,"startedAt":1797466215,"completedAt":null,"durationMs":null}},"emittedAtMs":1797466215486}
{"method":"item/completed","params":{"item":{"type":"userMessage","id":"id-30","clientId":null,"content":[{"type":"text","text":"Reply with the exact text PARENT_ALIVE.","text_elements":[]}],"startedAtMs":1797466215493,"completedAtMs":1797466215493},"threadId":"id-22","turnId":"id-29","contentTokenCount":null,"completedAtMs":1797466215493},"emittedAtMs":1797466215494}
{"method":"turn/completed","params":{"threadId":"id-22","turn":{"id":"id-29","clientTurnId":null,"rootTurnId":"id-29","items":[{"type":"agentMessage","moderation":null,"id":"msg_09f1c3c07d8709e8016b2328684cf887d0ba76b3c1e9a6ba53","text":"PARENT_ALIVE","phase":"final_answer","memoryCitation":null,"delivery":null,"questions":null,"startedAtMs":1797466216332,"completedAtMs":1797466216391}],"itemsView":"summary","status":"completed","error":null,"startedAt":1797466215,"completedAt":1797466216,"durationMs":910}},"emittedAtMs":1797466216396}`), r.frame)
	e = scopedEvents(t, r.stdioProc, foreign, 3)
	if e[1].GetMessage().GetRole() != pb.MessageRole_MESSAGE_ROLE_USER || e[1].GetMessage().GetText() != "Reply with the exact text PARENT_ALIVE." {
		t.Fatal(e)
	}

	// codex/frames.jsonl:190,199,202,253,259,263. A follow-up reopens the interrupted thread.
	const runner = "id-31"
	r.nativeID = "id-32"
	r.scan(strings.NewReader(`{"method":"item/started","params":{"item":{"type":"subAgentActivity","model":"gpt-6.2-sol","reasoningEffort":"low","id":"call_b6dfacdc3f9d4bb48fc89f236c6da038","kind":"started","agentThreadId":"id-31","agentPath":"/root/sleep_runner","startedAtMs":1797466109559,"completedAtMs":null},"threadId":"id-32","turnId":"id-33","startedAtMs":1797466109559},"emittedAtMs":1797466109559}
{"method":"turn/started","params":{"threadId":"id-31","turn":{"id":"id-34","clientTurnId":null,"rootTurnId":"id-33","items":[],"itemsView":"notLoaded","status":"inProgress","error":null,"startedAt":1797466109,"completedAt":null,"durationMs":null}},"emittedAtMs":1797466109564}
{"method":"turn/completed","params":{"threadId":"id-31","turn":{"id":"id-34","clientTurnId":null,"rootTurnId":"id-33","items":[],"itemsView":"notLoaded","status":"interrupted","error":null,"startedAt":1797466109,"completedAt":1797466109,"durationMs":3}},"emittedAtMs":1797466109567}
{"method":"item/started","params":{"item":{"type":"subAgentActivity","model":null,"reasoningEffort":null,"id":"call_d55c7981fe4c4e88abd8db9778dccba9","kind":"interacted","agentThreadId":"id-31","agentPath":"/root/sleep_runner","startedAtMs":1797466174604,"completedAtMs":null},"threadId":"id-32","turnId":"id-33","startedAtMs":1797466174604},"emittedAtMs":1797466174604}
{"method":"turn/started","params":{"threadId":"id-31","turn":{"id":"id-35","clientTurnId":null,"rootTurnId":"id-33","items":[],"itemsView":"notLoaded","status":"inProgress","error":null,"startedAt":1797466174,"completedAt":null,"durationMs":null}},"emittedAtMs":1797466174615}
{"method":"item/started","params":{"item":{"type":"commandExecution","id":"exec-id-36","pluginId":null,"scriptPath":null,"command":"/bin/zsh -lc 'sleep 30'","cwd":"/work","processId":"74055","source":"unifiedExecStartup","status":"inProgress","commandActions":[{"type":"unknown","command":"sleep 30"}],"aggregatedOutput":null,"exitCode":null,"durationMs":null,"startedAtMs":1797466176655,"completedAtMs":null},"threadId":"id-31","turnId":"id-35","startedAtMs":1797466176655},"emittedAtMs":1797466176656}`), r.frame)
	e = scopedEvents(t, r.stdioProc, runner, 4)
	if e[1].GetScopeLifecycle().GetStatus() != pb.ScopeStatus_SCOPE_STATUS_CANCELLED ||
		e[2].GetScopeLifecycle().GetLabel() != runner || e[2].GetScopeLifecycle().GetStatus() != pb.ScopeStatus_SCOPE_STATUS_RUNNING ||
		e[3].GetToolCall().GetStatus() != pb.ToolCallStatus_TOOL_CALL_STATUS_IN_PROGRESS ||
		r.active != "parent" || r.lastCompleted != parent || len(r.scopes) != 1 {
		t.Fatal(e, r.active, r.lastCompleted, r.scopes)
	}
}

func TestProviderFaultWireSize(t *testing.T) {
	r := &stdioProc{active: "turn", events: make(chan []*pb.SessionEvent, 1)}
	// The opening quote puts 界 across the cap. Each < expands to six bytes.
	prefix := strings.Repeat("a", (64<<10)-2)
	fault := jsonText(prefix + "界" + strings.Repeat("<", 7<<20))
	r.fail(errors.New(fault))
	q := &pb.ReportEventsRequest{HostId: "host", WorkerBootId: "boot", Events: r.NextEvents()}
	got := q.Events[0].GetError().GetMessage()
	if got != `"`+prefix || proto.Size(q) >= 36<<20 {
		t.Fatalf("fault message %d bytes, report %d bytes", len(got), proto.Size(q))
	}
}

func TestOversizedInteraction(t *testing.T) {
	// Duplicating the option label or question ID leaves 32 KiB of
	// headroom, enough for framing alone but short of the 64 KiB reserve.
	text := strings.Repeat("a", (8<<20)-(16<<10))
	for _, tc := range []struct {
		method string
		params object
		cancel string
	}{
		{"mcpServer/elicitation/request", object{"requestedSchema": object{
			"properties": object{"q": object{"enum": []any{text}}},
		}}, `{"action":"cancel"}`},
		{"item/tool/requestUserInput", object{"questions": []any{object{"question": text}}}, `{"answers":{}}`},
	} {
		var out bytes.Buffer
		r := &codexRun{stdioProc: &stdioProc{
			life: t.Context(), stdin: json.NewEncoder(&out), writes: make(chan struct{}, 1),
			events: make(chan []*pb.SessionEvent, 1), pending: make(map[string]pendingReq),
		}}
		r.frame(object{"id": "q", "method": tc.method, "params": tc.params})
		r.work.Wait()
		events := r.NextEvents()
		if len(r.pending) != 0 || len(events) != 1 || events[0].GetError() == nil || !strings.Contains(out.String(), tc.cancel) {
			t.Fatalf("%s: pending=%d events=%d reply=%s", tc.method, len(r.pending), len(events), out.String())
		}
	}
}

func TestAgyChunkWireSize(t *testing.T) {
	r := &agyRun{stdioProc: &stdioProc{active: "turn", events: make(chan []*pb.SessionEvent, 1)}}
	a, b := strings.Repeat("a", 17<<20), strings.Repeat("b", 15<<20)
	for _, text := range []string{a, b, "界"} {
		r.frame(object{"method": "session/update", "params": object{"update": object{
			"sessionUpdate": "agent_message_chunk", "content": object{"text": text},
		}}})
	}
	r.flush()
	events := r.NextEvents()
	if len(events) != 5 {
		t.Fatalf("got %d partial and durable events", len(events))
	}
	for i, want := range []struct {
		text, item string
		partial    bool
	}{{a, "1", true}, {b, "1", true}, {a + b, "1", false}, {"界", "2", true}, {"界", "2", false}} {
		e := events[i]
		m := e.GetMessage()
		q := &pb.ReportEventsRequest{HostId: "host", WorkerBootId: "boot", Events: []*pb.SessionEvent{e}}
		if e.ItemId != want.item || e.WorkerSeq != int64(i+1) || m.GetPartial() != want.partial ||
			m.GetRole() != pb.MessageRole_MESSAGE_ROLE_ASSISTANT || m.Text != want.text || proto.Size(q) >= 36<<20 {
			t.Fatalf("invalid assistant event %d", i)
		}
	}
}

func requireFundingRefusal(t *testing.T, p Profile) {
	t.Helper()
	ctx := t.Context()
	h, err := Open(ctx, StartConfig{Profile: p, CWD: p.Home})
	if h != nil {
		_ = h.Close(ctx)
	}
	if ErrorCode(err) != pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED {
		t.Fatalf("launch: %v", err)
	}
	if _, err := ListModels(ctx, p); ErrorCode(err) != pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED {
		t.Fatalf("probe: %v", err)
	}
}

func TestAgyFunding(t *testing.T) {
	p := Profile{Provider: pb.Provider_PROVIDER_AGY, Home: t.TempDir(), Binary: "/missing/agy"}
	for _, name := range []string{"antigravity-cli/settings.json", "config/config.json"} {
		path := filepath.Join(p.Home, ".gemini", name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		for _, invalid := range []string{
			`{`, `null`, `{"modelProvider":"external"}`, `{"gcp":{"project":"other"}}`, `{"useG1Credits":true}`,
			`{"userSettings":{"useAiCredits":true}}`, `{"userSettings":{"use_ai_credits":true}}`,
			`{"user_settings":{"useAiCredits":true}}`, `{"user_settings":{"use_ai_credits":true}}`,
			`{"userSettings":{"use_ai_credits":"false"}}`, `{"userSettings":[]}`,
		} {
			t.Log(name, invalid)
			if err := os.WriteFile(path, []byte(invalid), 0600); err != nil {
				t.Fatal(err)
			}
			requireFundingRefusal(t, p)
		}
		if err := os.WriteFile(path, []byte(`{"gcp":{},"modelProvider":"","useG1Credits":false,"userSettings":{"use_ai_credits":false}}`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := agySettings(p); err != nil {
		t.Fatal(err)
	}
}

func TestClaudeSymlinkedProject(t *testing.T) {
	home, project := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(project, ".claude"), 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, "link")
	if err := os.Symlink(filepath.Join(project, ".claude"), link); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(project, ".claude", "settings.local.json")
	if err := os.WriteFile(path, []byte(`{"apiKeyHelper":"helper"}`), 0600); err != nil {
		t.Fatal(err)
	}
	c := StartConfig{Profile: Profile{Provider: pb.Provider_PROVIDER_CLAUDE, Home: home}, CWD: link + "/.."}
	if err := claudeSettings(c); ErrorCode(err) != pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED {
		t.Fatalf("missed effective project settings: %v", err)
	}
}

func TestClaudeManagedPreferences(t *testing.T) {
	for _, scope := range []string{"", "alice"} {
		dir := t.TempDir()
		path := filepath.Join(dir, scope, "com.anthropic.claudecode.plist")
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("bplist00"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := checkClaudePreferences(dir, "alice"); ErrorCode(err) != pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED {
			t.Fatalf("missed %s: %v", path, err)
		}
	}
}

func TestClaudeFunding(t *testing.T) {
	for _, path := range []string{"settings.json", "settings.local.json", ".claude/settings.json", ".claude/settings.local.json", "remote-settings.json"} {
		t.Run(path, func(t *testing.T) {
			p := Profile{Provider: pb.Provider_PROVIDER_CLAUDE, Home: t.TempDir(), Binary: "/missing/claude"}
			t.Setenv("TMPDIR", p.Home) // probes start in os.TempDir()
			file := filepath.Join(p.Home, path)
			if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, []byte(`{"env":{"ANTHROPIC_CUSTOM_HEADERS":"a: b\nX-Api-Key: secret"}}`), 0600); err != nil {
				t.Fatal(err)
			}
			requireFundingRefusal(t, p)
		})
	}
	for _, env := range []object{
		{"ANTHROPIC_API_KEY": "key"}, {"ANTHROPIC_PROFILE": "work"}, {"CLAUDE_CODE_USE_MANTLE": "YeS"},
		{"CLAUDE_CODE_USE_VERTEX": true}, {"ANTHROPIC_BASE_URL": "https://other"},
		{"ANTHROPIC_CUSTOM_HEADERS": "X-Other: ok\r\n Authorization : secret"},
		{"ANTHROPIC_CUSTOM_HEADERS": "host: other"}, {"ANTHROPIC_CUSTOM_HEADERS": "Anthropic-Organization-Id: org"},
	} {
		if claudeSubscriber(object{"env": env}) {
			t.Fatal(env)
		}
	}
	if claudeSubscriber(object{"apiKeyHelper": "helper"}) || !claudeSubscriber(object{"env": object{
		"ANTHROPIC_CUSTOM_HEADERS": "other: host", "ANTHROPIC_BASE_URL": "https://api.anthropic.com/", "CLAUDE_CODE_USE_VERTEX": "false",
	}}) {
		t.Fatal("incorrect claude route")
	}
}

func TestAbortedTurns(t *testing.T) {
	for _, tc := range []struct {
		provider, reason string
		stopped          bool
	}{
		{"codex", "interrupted", true}, {"codex", "failed", false},
		{"agy", "cancelled", true}, {"agy", "max_tokens", false}, {"agy", "max_turn_requests", false}, {"agy", "refusal", false},
		{"claude", "aborted_streaming", true}, {"claude", "aborted_tools", true}, {"claude", "api_error", false}, {"claude", "max_tokens", false}, {"claude", "", false},
	} {
		r := &stdioProc{active: "turn", events: make(chan []*pb.SessionEvent, 1)}
		switch tc.provider {
		case "agy":
			(&agyRun{stdioProc: r}).finishPromptLocked(tc.reason, nil)
		case "codex":
			(&codexRun{stdioProc: r}).frame(object{"method": "turn/completed", "params": object{"turn": object{"id": "turn", "status": tc.reason}}})
		case "claude":
			(&claudeRun{stdioProc: r}).frame(object{"type": "result", "is_error": tc.reason == "", "result": "incomplete", "terminal_reason": tc.reason})
		}
		events := r.NextEvents()
		end := events[len(events)-1].GetTurnLifecycle()
		if r.active != "" || end == nil || end.Started || end.Stopped != tc.stopped || end.Failed == tc.stopped || tc.stopped && len(events) != 1 || !tc.stopped && (len(events) != 2 || events[0].GetError() == nil) {
			t.Fatal(tc, events)
		}
	}
}

func TestClaudeTextRuns(t *testing.T) {
	a, b := object{"type": "text", "text": "A"}, object{"type": "text", "text": "B"}
	tool := object{"type": "tool_use", "id": "c", "name": "Read"}
	for _, tc := range []struct {
		blocks []any
		want   []string
	}{
		{[]any{a, b}, []string{"A\nB"}},
		{[]any{a, tool, b}, []string{"A", "read", "B"}},
		{[]any{a, object{"type": "unknown_block"}, b}, []string{"A", "B"}},
		{[]any{a, object{"type": "text_delta", "text": "ignored"}, b}, []string{"A", "B"}},
	} {
		r := &claudeRun{stdioProc: &stdioProc{active: "turn", events: make(chan []*pb.SessionEvent, 1)}, tools: map[string][2]string{}}
		r.frame(object{"type": "assistant", "message": object{"content": tc.blocks}})
		for i, e := range scopedEvents(t, r.stdioProc, "", len(tc.want)) {
			if tc.want[i] == "read" {
				if e.GetToolCall().GetToolName() != "read" {
					t.Fatal(e)
				}
			} else if m := e.GetMessage(); m.GetRole() != pb.MessageRole_MESSAGE_ROLE_ASSISTANT || m.Text != tc.want[i] {
				t.Fatal(e)
			}
		}
		r.frame(object{"type": "result", "result": "A\nB"})
		if e := takeEvents(t, r.stdioProc, 1)[0]; e.GetTurnLifecycle() == nil {
			t.Fatal(e)
		}
	}
}

func TestClaudeToolIntent(t *testing.T) {
	cwd := "/" + strings.Repeat("a", 170)
	r := &claudeRun{stdioProc: &stdioProc{active: "turn", cwd: cwd, events: make(chan []*pb.SessionEvent, 1), pending: map[string]pendingReq{}}, tools: map[string][2]string{}}
	long := strings.Repeat("x", 159)
	for _, tc := range []struct {
		tool                  string
		input                 object
		name, summary, intent string
	}{
		{"Bash", object{"command": "cd " + cwd + " && git status", "description": " Check\n repository "}, "bash", "git status", "Check repository"},
		{"Bash", object{"command": "cd " + cwd + "\nls", "description": long + "é"}, "bash", "cd " + cwd[:157], long},
		{"Bash", object{"command": " \t", "description": "Check files"}, "bash", "Check files", ""},
		{"Read", object{"file_path": cwd + "/File", "description": "  FILE "}, "read", "File", ""},
		{"mcp__server__tool__name", object{"query": "bad"}, "mcp", "server/tool__name", ""},
		{"  McP__ Repo __ ListFiles  ", object{"query": "bad"}, "mcp", "Repo/ListFiles", ""},
		{"mcp__   __tool", object{"query": "fallback"}, "mcp", "fallback", ""},
		{"mcp__server__  ", object{"query": "fallback"}, "mcp", "fallback", ""},
	} {
		b := object{"type": "tool_use", "name": tc.tool, "id": "id", "input": tc.input}
		r.frame(object{"type": "assistant", "message": object{"content": []any{b}}})
		r.askTool(1, object{"tool_name": tc.tool, "input": tc.input, "tool_use_id": "id"})
		checkPermissionTool(t, r.stdioProc, tc.name, tc.summary, tc.intent)
		r.frame(object{"type": "assistant", "message": object{"content": []any{b}}})
		if c := takeEvents(t, r.stdioProc, 1)[0].GetToolCall(); c.Intent != "" {
			t.Fatal(c)
		}
		r.frame(object{"type": "user", "message": object{"content": []any{object{"type": "tool_result", "tool_use_id": "id", "is_error": true}}},
			"tool_result_meta": []any{object{"id": "other", "call_ended": "stopped_during_run"}}})
		if c := takeEvents(t, r.stdioProc, 1)[0].GetToolCall(); c.Status != pb.ToolCallStatus_TOOL_CALL_STATUS_FAILED || c.Intent != "" || c.Summary != tc.summary {
			t.Fatal(c)
		}
	}
}

func TestAnonymousToolCalls(t *testing.T) {
	c := &claudeRun{stdioProc: &stdioProc{active: "turn", events: make(chan []*pb.SessionEvent, 1)}, tools: map[string][2]string{}}
	use := object{"type": "tool_use", "name": "Bash", "input": object{"command": "ls", "description": "List files"}}
	c.frame(object{"type": "assistant", "message": object{"content": []any{use, use}}})
	if len(c.tools) != 0 {
		t.Fatal(c.tools)
	}
	c.frame(object{"type": "user", "message": object{"content": []any{object{"type": "tool_result"}}}})
	e := takeEvents(t, c.stdioProc, 3)
	if e[0].GetToolCall().Intent != "List files" || e[1].GetToolCall().Intent != "List files" ||
		e[2].GetToolCall().ToolName != "tool" || e[2].GetToolCall().Summary != "" {
		t.Fatal(e)
	}

	a := &agyRun{stdioProc: &stdioProc{active: "turn", events: make(chan []*pb.SessionEvent, 1), pending: map[string]pendingReq{}}, tools: map[string]agyToolInfo{}}
	a.frame(object{"method": "session/update", "params": object{"update": object{"sessionUpdate": "tool_call", "name": "read_file", "rawInput": object{"Path": "file"}}}})
	a.frame(object{"method": "session/request_permission", "id": 1, "params": object{"toolCall": object{}}})
	a.frame(object{"method": "session/update", "params": object{"update": object{"sessionUpdate": "tool_call_update", "rawInput": object{"toolSummary": "Inspect"}}}})
	e = takeEvents(t, a.stdioProc, 3)
	p, update := e[1].GetInteractionOpened().GetPermission(), e[2].GetToolCall()
	if len(a.tools) != 0 || p.ToolName != "tool" || p.Summary != "" || update.ToolName != "tool" || update.Summary != "" || update.Intent != "Inspect" {
		t.Fatal(e, a.tools)
	}
}

func TestAgyToolIntent(t *testing.T) {
	r := &agyRun{stdioProc: &stdioProc{active: "turn", cwd: "/repo", events: make(chan []*pb.SessionEvent, 1), pending: map[string]pendingReq{}}, tools: map[string]agyToolInfo{}}
	word := strings.Repeat("x", 159)
	for _, tc := range []struct {
		tool                  string
		input                 object
		name, summary, intent string
	}{
		{"run_command", object{"CommandLine": "echo hi", "toolSummary": "ECHO   HI"}, "bash", "echo hi", ""},
		{"run_command", object{"CommandLine": word + " y", "toolSummary": word + " y"}, "bash", word, ""},
		{"grep_search", object{"SearchPath": "/repo/src", "Query": "y", "toolSummary": "Find\ny"}, "grep", "src", "Find y"},
		{"call_mcp_tool", object{"ServerName": " files ", "ToolName": " read ", "Query": "bad"}, "mcp", "files/read", ""},
		{"call_mcp_tool", object{"ServerName": "files", "ToolName": " \t", "Query": "fallback"}, "mcp", "fallback", ""},
	} {
		u := object{"sessionUpdate": "tool_call", "toolCallId": tc.summary, "name": tc.tool, "rawInput": tc.input, "title": "bad", "status": "in_progress"}
		r.frame(object{"method": "session/update", "params": object{"update": u}})
		r.frame(object{"method": "session/request_permission", "id": 1, "params": object{"toolCall": u}})
		checkPermissionTool(t, r.stdioProc, tc.name, tc.summary, tc.intent)
		u["sessionUpdate"], u["status"] = "tool_call_update", "Cancelled"
		r.frame(object{"method": "session/update", "params": object{"update": u}})
		if c := takeEvents(t, r.stdioProc, 1)[0].GetToolCall(); c.Status != pb.ToolCallStatus_TOOL_CALL_STATUS_STOPPED || c.Intent != "" || c.Summary != tc.summary {
			t.Fatal(c)
		}
	}
}

func TestAgySparseToolFrames(t *testing.T) {
	r := &agyRun{stdioProc: &stdioProc{active: "turn", cwd: "/repo", events: make(chan []*pb.SessionEvent, 1), pending: map[string]pendingReq{}}, tools: map[string]agyToolInfo{}}
	permission := func(tool object) {
		r.frame(object{"method": "session/request_permission", "id": 1, "params": object{"toolCall": tool}})
	}
	update := func(u object) {
		r.frame(object{"method": "session/update", "params": object{"update": u}})
	}
	permission(object{"toolCallId": "a", "name": "read_file", "rawInput": object{"Path": "/repo/file", "toolSummary": "Inspect file"}})
	update(object{"sessionUpdate": "tool_call", "toolCallId": "a", "name": " ", "title": "Read", "rawInput": object{"toolSummary": " \t"}})
	permission(object{"toolCallId": "a", "title": "Allow", "rawInput": object{"description": "bad", "toolSummary": "Repeat"}})
	update(object{"sessionUpdate": "tool_call", "toolCallId": "a", "rawInput": object{"toolSummary": "Repeat"}})
	update(object{"sessionUpdate": "tool_call_update", "toolCallId": "a", "status": "completed", "title": "Done"})
	e := takeEvents(t, r.stdioProc, 5)
	for _, i := range []int{0, 2} {
		if p := e[i].GetInteractionOpened().GetPermission(); p.GetToolName() != "read" || p.Summary != "file" {
			t.Fatal(e[i])
		}
	}
	for i, intent := range map[int]string{1: "Inspect file", 3: "", 4: ""} {
		if c := e[i].GetToolCall(); c.GetToolName() != "read" || c.Summary != "file" || c.Intent != intent {
			t.Fatal(e[i])
		}
	}
	update(object{"sessionUpdate": "tool_call_update", "toolCallId": "b", "title": "Run",
		"rawInput": object{"toolSummary": "Count lines", "prompt": "ignored"}, "arguments": object{"command": "wc -l"}})
	if c := takeEvents(t, r.stdioProc, 1)[0].GetToolCall(); c.Intent != "Count lines" || c.Summary != "wc -l" {
		t.Fatal(c)
	}
	permission(object{"toolCallId": "c", "name": " ", "kind": "\t"})
	update(object{"sessionUpdate": "tool_call", "toolCallId": "c", "kind": " execute "})
	e = takeEvents(t, r.stdioProc, 2)
	if e[0].GetInteractionOpened().GetPermission().ToolName != "tool" || e[1].GetToolCall().ToolName != "bash" {
		t.Fatal(e)
	}
	permission(object{"toolCallId": "d", "name": " call_mcp_tool ", "rawInput": object{"ServerName": "files", "ToolName": "list"}})
	update(object{"sessionUpdate": "tool_call_update", "toolCallId": "d", "rawInput": object{"Query": "ignored"}})
	if c := takeEvents(t, r.stdioProc, 2)[1].GetToolCall(); c.ToolName != "mcp" || c.Summary != "files/list" {
		t.Fatal(c)
	}
	permission(object{"toolCallId": "e", "name": "call_mcp_tool", "title": "Allow"})
	update(object{"sessionUpdate": "tool_call", "toolCallId": "e", "rawInput": object{"ServerName": "files", "Query": "needle"}})
	e = takeEvents(t, r.stdioProc, 2)
	if e[0].GetInteractionOpened().GetPermission().Summary != "Allow" || e[1].GetToolCall().Summary != "needle" {
		t.Error(e)
	}
	permission(object{"toolCallId": "f", "name": "search docs"})
	update(object{"sessionUpdate": "tool_call", "toolCallId": "f"})
	update(object{"sessionUpdate": "tool_call_update", "toolCallId": "f", "status": "completed"})
	e = takeEvents(t, r.stdioProc, 3)
	if e[0].GetInteractionOpened().GetPermission().ToolName != "search" || e[1].GetToolCall().ToolName != "search" || e[2].GetToolCall().ToolName != "search" {
		t.Error(e)
	}
}

func TestAgyBlockedCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &agyRun{stdioProc: &stdioProc{active: "turn", life: t.Context(), writes: make(chan struct{}, 1)}}
		r.writes <- struct{}{} // Another frame owns stdin.
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var err error
		go func() { err = r.Cancel(ctx, "turn") }()
		synctest.Wait()
		if r.cancelling {
			t.Fatal(r.cancelling)
		}
		cancel()
		synctest.Wait()
		if ErrorCode(err) != pb.RefusalCode_REFUSAL_CODE_SESSION_ENDED || r.cancelling {
			t.Fatal(err, r.cancelling)
		}
	})
}

func TestAgyFailedToolAfterCancel(t *testing.T) {
	r := &agyRun{stdioProc: &stdioProc{active: "turn", life: t.Context(), events: make(chan []*pb.SessionEvent, 1),
		writes: make(chan struct{}, 1), stdin: json.NewEncoder(io.Discard)}, tools: map[string]agyToolInfo{}}
	for id, name := range map[string]string{"a": "run_command", "b": "run_command", "c": "run_command", "d": "read_file"} {
		u := object{"sessionUpdate": "tool_call", "toolCallId": id, "name": name, "status": "in_progress"}
		r.frame(object{"method": "session/update", "params": object{"update": u}})
	}
	takeEvents(t, r.stdioProc, 4)
	failed := func(id string, output any) pb.ToolCallStatus {
		u := object{"sessionUpdate": "tool_call_update", "toolCallId": id, "status": "failed", "rawOutput": output}
		r.frame(object{"method": "session/update", "params": object{"update": u}})
		return takeEvents(t, r.stdioProc, 1)[0].GetToolCall().Status
	}
	if err := r.Cancel(t.Context(), "other"); err == nil || r.cancelling {
		t.Fatal(err, r.cancelling)
	}
	if got := failed("a", nil); got != pb.ToolCallStatus_TOOL_CALL_STATUS_FAILED {
		t.Fatal(got)
	}
	if err := r.Cancel(t.Context(), "turn"); err != nil || !r.cancelling {
		t.Fatal(err, r.cancelling)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := r.Cancel(ctx, "turn"); ErrorCode(err) != pb.RefusalCode_REFUSAL_CODE_SESSION_ENDED || !r.cancelling {
		t.Fatal(err, r.cancelling)
	}
	if got := failed("b", object{"output": ""}); got != pb.ToolCallStatus_TOOL_CALL_STATUS_STOPPED {
		t.Fatal(got)
	}
	if got := failed("c", object{"exit_code": 1}); got != pb.ToolCallStatus_TOOL_CALL_STATUS_FAILED {
		t.Fatal(got)
	}
	if got := failed("d", "permission denied"); got != pb.ToolCallStatus_TOOL_CALL_STATUS_FAILED {
		t.Fatal(got)
	}
	if got := failed("unseen", nil); got != pb.ToolCallStatus_TOOL_CALL_STATUS_FAILED {
		t.Fatal(got)
	}
	r.finishPromptLocked("cancelled", nil)
	if r.cancelling {
		t.Fatal("cancellation carried past the turn end")
	}
}

func TestCodexToolStop(t *testing.T) {
	r := &codexRun{stdioProc: &stdioProc{events: make(chan []*pb.SessionEvent, 1)}}
	for status, want := range map[string]pb.ToolCallStatus{"interrupted": pb.ToolCallStatus_TOOL_CALL_STATUS_STOPPED, "failed": pb.ToolCallStatus_TOOL_CALL_STATUS_FAILED} {
		r.frame(object{"method": "item/completed", "params": object{"item": object{"type": "commandExecution", "status": status, "success": false}}})
		if got := takeEvents(t, r.stdioProc, 1)[0].GetToolCall().GetStatus(); got != want {
			t.Fatal(got)
		}
	}
}

func TestClaudeFoldOrder(t *testing.T) {
	r := &claudeRun{stdioProc: testProc(t, io.Discard)}
	for _, id := range []string{"a", "b", "c", "d"} {
		r.buffered = &claudeBuffered{id: id, ack: make(chan error, 1)}
		r.frame(claudeLifecycle(id, "started"))
	}
	for _, id := range []string{"a", "d", "d", "c", "unknown"} {
		r.frame(object{"type": "user", "isReplay": true, "uuid": id})
	}
	r.frame(object{"type": "result", "user_message_uuids": []any{"a", "c", "b", "b", "unknown"}, "terminal_reason": "aborted_tools", "is_error": true})
	r.buffered = &claudeBuffered{id: "e", ack: make(chan error, 1)}
	r.frame(claudeLifecycle("e", "started"))
	r.frame(object{"type": "result", "user_message_uuid": "e", "user_message_uuids": []any{"e", "b"}})
	e := takeEvents(t, r.stdioProc, 9)
	for i, id := range []string{"a", "b", "c", "d"} {
		if e[i+1].GetInputTakenId() != id || e[i+1].TurnId != "a" {
			t.Fatal(e)
		}
	}
	if !e[0].GetTurnLifecycle().GetStarted() || e[0].TurnId != "a" || e[5].TurnId != "a" ||
		!proto.Equal(e[5].GetTurnLifecycle(), &pb.TurnLifecycleEvent{Stopped: true}) ||
		!e[6].GetTurnLifecycle().GetStarted() || e[6].TurnId != "e" || e[7].GetInputTakenId() != "e" || e[7].TurnId != "e" ||
		!proto.Equal(e[8].GetTurnLifecycle(), &pb.TurnLifecycleEvent{}) || e[8].TurnId != "e" || r.buffered != nil {
		t.Fatal(e, r.buffered)
	}
}

func TestQuotaNumbers(t *testing.T) {
	for input, want := range map[string]int32{"0": 0, "0.5005": 501, "99.9995": 99_999, "100": 100_000, "102": 100_000} {
		if got, err := parseMilliPercent(json.Number(input)); err != nil || got != want {
			t.Fatal(input, got, err)
		}
	}
	for input, want := range map[string]int32{"1": 0, "0.999995": 1, "0.0000001": 99_999, "0": 100_000, "-0.2": 100_000} {
		if got, err := parseRemainingFraction(json.Number(input)); err != nil || got != want {
			t.Fatal(input, got, err)
		}
	}
	for input, want := range map[string]int64{"0.5": 0, "1": 1000, "1.00000000001": 1001, "253402300799": maxResetSec * 1000, "253402300799.00001": 0, "1e40": 0} {
		if got := parseResetUnixSec(json.Number(input)); got != want {
			t.Fatal(input, got)
		}
	}
	for input, want := range map[string]int64{
		"1970-01-01T00:01:00Z": 60000, "1970-01-01T00:01:00.0005Z": 60001,
		"1970-01-01T01:01:00.00000000001+01:00": 60001, "1970-01-01T00:01:00.00100Z": 60001,
		"2026-01-01T00:00:00+00:60": 0, "2026-01-01T00:00:00+24:00": 0, "2026-02-30T00:00:00Z": 0,
		"2026-01-01T0:00:00Z": 0, "1969-01-01T00:00:00Z": 0,
	} {
		if got := parseResetRFC3339(input); got != want {
			t.Fatal(input, got)
		}
	}
}

func TestQuotaFrames(t *testing.T) {
	for _, raw := range []string{"null", "[]", "{}{}", "{} bad", "{}\f", "\f{}", `{"n":NaN}`, `{"n":Infinity}`} {
		if _, err := decodeSingleObject([]byte(raw)); err == nil {
			t.Fatalf("accepted %q", raw)
		}
	}
	for _, raw := range []string{"{}{}", "{}\f"} {
		ctx, halt := context.WithCancel(t.Context())
		r := &stdioProc{halt: halt, events: make(chan []*pb.SessionEvent, 1)}
		r.scan(strings.NewReader(raw), func(object) { t.Fatalf("delivered malformed frame %q", raw) })
		if ctx.Err() == nil {
			t.Fatalf("did not halt on %q", raw)
		}
	}
	decode := func(raw string) object {
		t.Helper()
		m, err := decodeSingleObject([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	claude := func(raw string) (*pb.UsageReading, error) {
		return parseClaudeQuota(decode(`{"rate_limits_available":true,"rate_limits":` + raw + `}`))
	}
	codex := func(raw string) (*pb.UsageReading, error) {
		return parseCodexQuota(obj(decode(`{"result":` + raw + `}`)["result"]))
	}
	agy := func(raw string) (*pb.UsageReading, error) {
		return parseAgyQuota([]byte(`{"command":{"data":{"groups":` + raw + `}}}`))
	}
	for _, tc := range []struct {
		parse            func(string) (*pb.UsageReading, error)
		empty, malformed []string
	}{
		{claude, []string{
			`{"seven_day":null}`,
			`{"model_scoped":[null,{"display_name":"fableX","utilization":100}]}`,
		}, []string{
			`{}`,
			`{"seven_day":"bad"}`,
			`{"five_hour":{"utilization":"0"}}`,
			`{"seven_day":{"utilization":5,"utilization_precise":-5}}`,
			`{"model_scoped":{}}`,
			`{"model_scoped":[1]}`,
			`{"model_scoped":[{"display_name":"Fable","utilization":false}]}`,
		}},
		{codex, []string{
			`{}`,
			`{"rateLimits":null,"rateLimitsByLimitId":{}}`,
			`{"rateLimits":{"primary":{"windowDurationMins":300,"usedPercent":100}}}`,
			`{"rateLimits":{"primary":{"windowDurationMins":10080.000000000001,"usedPercent":100}}}`,
			`{"rateLimitsByLimitId":{"x":null}}`,
		}, []string{
			`[]`,
			`{"rateLimits":false}`,
			`{"rateLimitsByLimitId":[]}`,
			`{"rateLimitsByLimitId":{"x":0}}`,
			`{"rateLimits":{"secondary":1}}`,
			`{"rateLimits":{"primary":{"windowDurationMins":"10080"}}}`,
			`{"rateLimits":{"primary":{"windowDurationMins":10080,"usedPercent":"2"}}}`,
		}},
		{agy, []string{
			`[null,{"buckets":[null,{"id":"3p-5h","remaining_fraction":0}]}]`,
		}, []string{
			`{}`,
			`[1]`,
			`[{"buckets":{}}]`,
			`[{"buckets":[0]}]`,
			`[{"buckets":[{"id":"gemini-5h","remaining_fraction":1.01}]}]`,
			`[{"buckets":[{"id":"gemini-weekly","remaining_fraction":"0"}]}]`,
		}},
	} {
		for _, raw := range tc.empty {
			if q, err := tc.parse(raw); err != nil || q != nil {
				t.Fatal(raw, q, err)
			}
		}
		for _, raw := range tc.malformed {
			if q, err := tc.parse(raw); err == nil || q != nil {
				t.Fatal(raw, q, err)
			}
		}
	}
	if q, err := parseClaudeQuota(object{"rate_limits_available": false}); err != nil || q != nil {
		t.Fatal(q, err)
	}
	q, err := claude(`{"seven_day":{"utilization":71,"utilization_precise":0.5005},"five_hour":{"utilization_precise":null,"utilization":0},
		"model_scoped":[{"display_name":"Fable","utilization":70},{"display_name":"fable-2","utilization":80,"resets_at":"1970-01-01T00:01:00Z"},{"display_name":"FABLE","utilization":80},{"display_name":"not fable","utilization":99}]}`)
	if err != nil || q.ReadAtUnixMs <= 0 || q.Week.UsedMilliPercent != 501 || q.FiveHour.UsedMilliPercent != 0 || q.Fable.UsedMilliPercent != 80_000 || q.Fable.ResetsAtUnixMs != 60000 {
		t.Fatal(q, err)
	}
	q, err = codex(`{"rateLimitsByLimitId":{"z":{"primary":{"windowDurationMins":10080,"usedPercent":20}},
		"a":{"primary":{"windowDurationMins":10080.0,"usedPercent":20,"resetsAt":60.00001},"secondary":{"windowDurationMins":10080,"usedPercent":20}},
		"b":{"primary":{"windowDurationMins":300,"usedPercent":100},"secondary":{"windowDurationMins":10080,"usedPercent":10}}}}`)
	if err != nil || q.Week.UsedMilliPercent != 20_000 || q.Week.ResetsAtUnixMs != 60001 || q.FiveHour != nil {
		t.Fatal(q, err)
	}
	q, err = codex(`{"rateLimits":{"primary":{"windowDurationMins":10080,"usedPercent":15,"resetsAt":20},
		"secondary":{"windowDurationMins":10080,"usedPercent":85,"resetsAt":70}}}`)
	if err != nil || q.GetWeek().GetUsedMilliPercent() != 85_000 || q.Week.ResetsAtUnixMs != 70_000 {
		t.Fatal(q, err)
	}
	q, err = agy(`[{"buckets":[{"id":"gemini-weekly","remaining_fraction":0.4},{"id":"gemini-5h","remaining_fraction":0.1},{"id":"3p-weekly","remaining_fraction":0}]}]`)
	if err != nil || q.Week.UsedMilliPercent != 60_000 || q.FiveHour.UsedMilliPercent != 90_000 {
		t.Fatal(q, err)
	}
}

// Drive the real encoder and scanner. synctest lets us pause a caller at
// stdin or at its reply without depending on scheduler timing.
func asyncErr(f func() error) <-chan error {
	done := make(chan error, 1)
	go func() { done <- f() }()
	synctest.Wait()
	return done
}

func nextWrite(t *testing.T, out *bytes.Buffer) object {
	t.Helper()
	synctest.Wait()
	var m object
	if err := json.Unmarshal(out.Next(bytes.IndexByte(out.Bytes(), '\n')+1), &m); err != nil {
		t.Fatal("expected a complete stdin frame", err)
	}
	return m
}

func checkCode(t *testing.T, err error, code pb.RefusalCode) {
	t.Helper()
	if err == nil || ErrorCode(err) != code {
		t.Fatalf("got %v (%v), want %v", err, ErrorCode(err), code)
	}
}

func TestTurnOutcomeAndPendingOwnership(t *testing.T) {
	r := testProc(t, io.Discard)
	r.startTurn("old")
	r.ask(1, &pb.Interaction{}, nil)
	if r.endTurn("old", false) || r.hasBlockingPending() {
		t.Fatal("nonblocking request prevented completion")
	}
	r.startTurn("new")
	r.ask(2, &pb.Interaction{IsBlocking: true}, nil)
	r.fail(errors.New(""))
	for _, m := range []struct {
		turn, scope string
		role        pb.MessageRole
		partial     bool
	}{
		{"old", "", pb.MessageRole_MESSAGE_ROLE_ASSISTANT, false},
		{"new", "child", pb.MessageRole_MESSAGE_ROLE_ASSISTANT, false},
		{"new", "", pb.MessageRole_MESSAGE_ROLE_ASSISTANT, true},
		{"new", "", pb.MessageRole_MESSAGE_ROLE_THOUGHT, false},
	} {
		r.message(m.turn, m.scope, "", "text", m.role, m.partial)
	}
	if !r.hasBlockingPending() || r.promotableTurnID != "" || !r.endTurn("new", false) {
		t.Fatal("lost active failure")
	}
	e := takeEvents(t, r, 12)
	if e[10].TurnId != "new" || e[10].GetInteractionResolved().GetProviderRequestId() != e[4].GetInteractionOpened().ProviderRequestId ||
		e[10].GetInteractionResolved().GetDisposition() != pb.InteractionDisposition_INTERACTION_DISPOSITION_CANCELLED ||
		!e[11].GetTurnLifecycle().GetFailed() || len(r.pending) != 1 || r.hasBlockingPending() {
		t.Fatal(e, r.pending)
	}
	r.startTurn("next")
	r.resolved(1, pb.InteractionDisposition_INTERACTION_DISPOSITION_EXPIRED)
	r.fail(errors.New("transient"))
	r.message("next", "", "", "answer", pb.MessageRole_MESSAGE_ROLE_ASSISTANT, false)
	if r.endTurn("next", false) || r.promotableTurnID != "next" || !errors.Is(r.prepareSteerLocked("next", true), errPromote) {
		t.Fatal("final answer did not restore promotion")
	}
	e = takeEvents(t, r, 5)
	if e[1].TurnId != "old" || e[1].GetInteractionResolved().GetDisposition() != pb.InteractionDisposition_INTERACTION_DISPOSITION_EXPIRED ||
		len(r.pending) != 0 || e[4].GetTurnLifecycle().GetFailed() {
		t.Fatal(e)
	}
}

func TestAwaitAck(t *testing.T) {
	for _, eof := range []bool{true, false} {
		p := testProc(t, io.Discard)
		ctx, cancel := context.WithCancel(t.Context())
		want := context.Canceled
		if eof {
			close(p.read)
			want = io.EOF
		} else {
			cancel()
		}
		ch := make(chan error, 1)
		if err := p.awaitAck(ctx, ch); err != want {
			t.Fatal(err)
		}
		for _, ack := range []error{nil, errors.New("refused")} {
			ch <- ack
			if err := p.awaitAck(ctx, ch); err != ack {
				t.Fatal(err)
			}
		}
		cancel()
	}
}

func testProvider(name string, p *stdioProc) (RunHandle, func(object)) {
	switch name {
	case "agy":
		r := testAgy(p)
		return r, r.frame
	case "claude":
		p.wrapCall = claudeControl
		r := &claudeRun{stdioProc: p}
		return r, r.frame
	default:
		r := &codexRun{stdioProc: p}
		return r, r.frame
	}
}

func TestSendTurnEligibility(t *testing.T) {
	for _, name := range []string{"agy", "claude", "codex"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var out bytes.Buffer
				p := testProc(t, &out)
				h, frame := testProvider(name, p)
				refuse := func(target string, in TurnInput) {
					t.Helper()
					checkCode(t, h.SendTurn(t.Context(), target, "reject", in), pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT)
					if out.Len() != 0 {
						t.Fatal(out.String())
					}
				}
				p.startTurn("a")
				refuse("", TurnInput{})
				refuse("stale", TurnInput{})
				refuse("a", TurnInput{Model: "different"})
				p.ask(1, &pb.Interaction{IsBlocking: true}, nil)
				refuse("a", TurnInput{})
				p.endTurn("a", false)
				refuse("a", TurnInput{})
				refuse("", TurnInput{})
				p.resolved(1, pb.InteractionDisposition_INTERACTION_DISPOSITION_EXPIRED)
				p.startTurn("b")
				if !p.endTurn("b", true) {
					t.Fatal("stopped turn marked done")
				}
				refuse("b", TurnInput{})
				p.startTurn("c")
				p.fail(errors.New("failed"))
				p.endTurn("c", false)
				refuse("c", TurnInput{})
				p.startTurn("d")
				p.writes <- struct{}{}
				sent := asyncErr(func() error { return h.SendTurn(t.Context(), "d", "next", TurnInput{Text: "go"}) })
				if len(sent) != 0 || out.Len() > 0 {
					t.Fatal("skipped stdin serialization")
				}
				p.endTurn("d", false)
				p.NextEvents()
				<-p.writes
				m := nextWrite(t, &out)
				switch name {
				case "agy":
					if m["method"] != "session/prompt" || m["id"] != "next" {
						t.Fatal(m)
					}
				case "claude":
					if m["type"] != "user" || m["uuid"] != "next" {
						t.Fatal(m)
					}
					frame(claudeLifecycle("next", "started"))
				case "codex":
					if m["method"] != "turn/start" {
						t.Fatal(m)
					}
					frame(rpcResult(m["id"])(object{"turn": object{"id": "turn"}}))
				}
				if err := <-sent; err != nil {
					t.Fatal(err)
				}
				e := takeEvents(t, p, 2)
				if !e[0].GetTurnLifecycle().GetStarted() || e[1].GetInputTakenId() != "next" || e[1].TurnId != p.active || p.active == "d" {
					t.Fatal(e)
				}
				refuse("d", TurnInput{})
				p.endTurn(p.active, false)
				refuse("d", TurnInput{})
			})
		})
	}
}

type writeFunc func([]byte) (int, error)

func (f writeFunc) Write(b []byte) (int, error) { return f(b) }

func TestCancelOwnership(t *testing.T) {
	for _, name := range []string{"agy", "claude", "codex"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var out bytes.Buffer
				p := testProc(t, &out)
				h, frame := testProvider(name, p)
				p.startTurn("a")
				p.promptMu.Lock()
				checkCode(t, h.Cancel(t.Context(), "stale"), pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT)
				first := asyncErr(func() error { return h.Cancel(t.Context(), "a") })
				p.promptMu.Unlock()
				m := nextWrite(t, &out)
				if !p.cancelling {
					t.Fatal("interrupt not armed")
				}
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				checkCode(t, h.Cancel(ctx, "a"), pb.RefusalCode_REFUSAL_CODE_SESSION_ENDED)
				if err := h.Cancel(t.Context(), "a"); err != nil || !p.cancelling || out.Len() != 0 {
					t.Fatal("duplicate interrupt", err, out.String())
				}
				checkCode(t, h.SendTurn(t.Context(), "a", "s", TurnInput{}), pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT)
				switch name {
				case "agy":
					if m["method"] != "session/cancel" || <-first != nil {
						t.Fatal(m)
					}
				case "claude":
					if req := obj(m["request"]); req["cancel_queued"] != true || jsonText(req["for_user_message_uuids"]) != `["a"]` {
						t.Fatal(m)
					}
					frame(object{"type": "control_response", "response": object{"request_id": m["request_id"], "subtype": "error", "error": "failed"}})
				case "codex":
					if m["method"] != "turn/interrupt" || obj(m["params"])["turnId"] != "a" {
						t.Fatal(m)
					}
					frame(object{"id": m["id"], "error": object{"code": -32600, "message": "failed"}})
				}
				if name != "agy" && (<-first == nil || p.cancelling) {
					t.Fatal("failed interrupt kept ownership")
				}
				p.endTurn("a", true)
				p.startTurn("b")
				p.stdin = json.NewEncoder(writeFunc(func([]byte) (int, error) { return 0, io.ErrClosedPipe }))
				if err := h.Cancel(t.Context(), "b"); !errors.Is(err, io.ErrClosedPipe) || p.cancelling {
					t.Fatal("failed write kept ownership", err)
				}
			})
		})
	}
}

// ACP has no start ack. Inject stdout while the first Encode is still running.
func TestAgyOpening(t *testing.T) {
	for _, fail := range []bool{false, true} {
		r := testAgy(testProc(t, io.Discard))
		r.stdin = json.NewEncoder(writeFunc(func(b []byte) (int, error) {
			r.scan(strings.NewReader(`{"method":"session/update","params":{"update":{"sessionUpdate":"config_option_update"}}}
{"method":"session/update","params":{"update":{"sessionUpdate":"session_info_update","title":"ready"}}}`), r.frame)
			if e := takeEvents(t, r.stdioProc, 1); e[0].GetTitleUpdated() == nil || r.active != "" {
				t.Fatal(e)
			}
			if fail {
				return 0, io.ErrClosedPipe
			}
			r.frame(object{"method": "elicitation/create", "id": 1, "params": object{"requestedSchema": object{}}})
			e := takeEvents(t, r.stdioProc, 3)
			if !e[0].GetTurnLifecycle().GetStarted() || e[1].GetInputTakenId() != "first" || e[2].GetInteractionOpened() == nil || e[2].TurnId != "first" {
				t.Fatal(e)
			}
			return len(b), nil
		}))
		err := r.SendTurn(t.Context(), "", "first", TurnInput{})
		if fail {
			if _, ok := r.calls.Load("first"); ok || r.ownerRPC != "" || r.active != "" || !errors.Is(err, io.ErrClosedPipe) {
				t.Fatal(r.ownerRPC, r.active, err)
			}
		} else if err != nil {
			t.Fatal(err)
		}
		takeEvents(t, r.stdioProc, 0)
	}
}

func TestAgyDoubleSteer(t *testing.T) {
	// agy_edge.jsonl:17-22. Inject chunks on both sides of the first
	// reply and deliver it before the overlapping write returns.
	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer
		r := testAgy(testProc(t, &out))
		if err := r.SendTurn(t.Context(), "", "p1", TurnInput{}); err != nil || nextWrite(t, &out)["id"] != "p1" {
			t.Fatal(err)
		}
		takeEvents(t, r.stdioProc, 2)
		r.stdin = json.NewEncoder(writeFunc(func(b []byte) (int, error) {
			r.scan(strings.NewReader(`{"method":"session/update","params":{"update":{"sessionUpdate":"agent_message_chunk","content":{"text":"first"}}}}
{"id":"p1","jsonrpc":"2.0","result":{"stopReason":"end_turn","usage":{"cachedReadTokens":0,"cachedWriteTokens":0,"inputTokens":10927,"outputTokens":46,"thoughtTokens":0,"totalTokens":10973}}}
{"method":"session/update","params":{"update":{"sessionUpdate":"agent_message_chunk","content":{"text":"second"}}}}`), r.frame)
			if r.ownerRPC != "p1" || len(r.pendingSteer.staged) != 2 || !takeEvents(t, r.stdioProc, 1)[0].GetMessage().GetPartial() {
				t.Fatal("lost staging boundary")
			}
			return out.Write(b)
		}))
		if err := r.SendTurn(t.Context(), "p1", "p2", TurnInput{}); err != nil || nextWrite(t, &out)["id"] != "p2" {
			t.Fatal(err)
		}
		r.stdin = json.NewEncoder(&out)
		done := asyncErr(func() error { return r.SendTurn(t.Context(), "p1", "p3", TurnInput{}) })
		if len(done) != 0 || nextWrite(t, &out)["id"] != "p3" {
			t.Fatal("returned before handoff")
		}
		r.scan(strings.NewReader(`{"id":"p2","jsonrpc":"2.0","result":{"stopReason":"end_turn"}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"id-1","update":{"content":{"text":"third","type":"text"},"messageId":"step-5","sessionUpdate":"agent_message_chunk"}}}`), r.frame)
		if err := <-done; err != nil || r.ownerRPC != "p3" {
			t.Fatal(err, r.ownerRPC)
		}
		r.frame(rpcResult("p3")(object{"stopReason": "end_turn"}))
		e := takeEvents(t, r.stdioProc, 8)
		for i, text := range []string{"first", "second", "third"} {
			msg := e[i*3].GetMessage()
			if msg.GetPartial() || msg.GetText() != text {
				t.Fatal(e)
			}
		}
		if e[1].GetInputTakenId() != "p2" || e[4].GetInputTakenId() != "p3" || e[7].GetTurnLifecycle() == nil || r.promotableTurnID != "p1" {
			t.Fatal(e)
		}
		for _, event := range e {
			if event.TurnId != "p1" {
				t.Fatal(event)
			}
		}
	})
}

func TestAgySteerSettlement(t *testing.T) {
	for _, scenario := range []string{"write failed", "refusal at EOF", "cancelled", "error then settled", "no handoff"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := testAgy(testProc(t, io.Discard))
				if err := r.SendTurn(t.Context(), "", "p4", TurnInput{}); err != nil {
					t.Fatal(err)
				}
				takeEvents(t, r.stdioProc, 2)
				var out bytes.Buffer
				r.stdin = json.NewEncoder(writeFunc(func(b []byte) (int, error) {
					if bytes.Contains(b, []byte("session/cancel")) {
						return out.Write(b)
					}
					switch scenario {
					case "write failed":
						r.frame(rpcResult("p4")(object{"stopReason": "end_turn"}))
						return 0, io.ErrClosedPipe
					case "refusal at EOF":
						// agy_edge.jsonl:30. Make EOF simultaneous with the rejection.
						r.scan(strings.NewReader(`{"error":{"code":-32603,"message":"Can't add this prompt to session id-1: the running prompt is being cancelled; wait for it to finish, then send this prompt again"},"id":"p5","jsonrpc":"2.0"}`), r.frame)
						close(r.read)
					case "cancelled":
						r.frame(rpcResult("p4")(object{"stopReason": "cancelled"}))
					case "error then settled":
						// Both replies are staged. The abort becomes stale before it owns stdin.
						r.frame(object{"id": "p4", "error": object{"code": -1, "message": "failed"}})
						r.frame(rpcResult("p5")(object{"stopReason": "cancelled"}))
					case "no handoff":
						r.frame(rpcResult("p5")(object{"stopReason": "end_turn"}))
					}
					return len(b), nil
				}))
				done := asyncErr(func() error { return r.SendTurn(t.Context(), "p4", "p5", TurnInput{}) })
				if scenario == "cancelled" {
					if nextWrite(t, &out)["method"] != "session/cancel" || len(done) != 0 {
						t.Fatal("missing abort")
					}
					r.scan(strings.NewReader(`{"id":"p5","result":{"stopReason":"cancelled"}}`), r.frame)
				}
				err := <-done
				r.work.Wait()
				if _, ok := r.calls.Load("p5"); ok || r.pendingSteer != nil || out.Len() != 0 {
					t.Fatal("unsettled steer or late abort", out.String())
				}
				switch scenario {
				case "write failed":
					if !errors.Is(err, io.ErrClosedPipe) || r.promotableTurnID != "p4" || takeEvents(t, r.stdioProc, 1)[0].GetTurnLifecycle() == nil {
						t.Fatal(err)
					}
				case "refusal at EOF":
					checkCode(t, err, pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT)
					if !strings.Contains(err.Error(), "running prompt is being cancelled") || r.ownerRPC != "p4" {
						t.Fatal(err)
					}
				case "cancelled", "error then settled":
					checkCode(t, err, pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR)
					count := 1
					if scenario == "error then settled" {
						count = 2
					}
					e := takeEvents(t, r.stdioProc, count)
					end := e[count-1].GetTurnLifecycle()
					if end == nil || end.Stopped != (scenario == "cancelled") || end.Failed == end.Stopped || r.active != "" {
						t.Fatal(e)
					}
				case "no handoff":
					checkCode(t, err, pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR)
				}
				takeEvents(t, r.stdioProc, 0)
			})
		})
	}
}

// Vary the reply and timing at the config boundary in
// fault_deferred_config_and_partial_switch.jsonl and fault_rejected_switch.jsonl.
func TestPrePromptFailures(t *testing.T) {
	for _, name := range []string{"agy", "claude"} {
		for _, fault := range []string{"rejected", "timeout", "cancel", "EOF", "ask"} {
			t.Run(name+"/"+fault, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					var out bytes.Buffer
					p := testProc(t, &out)
					h, frame := testProvider(name, p)
					if a, ok := h.(*agyRun); ok {
						a.config(object{"configOptions": []any{object{"category": "model", "id": "m", "currentValue": "first"}}})
					}
					send := func(ctx context.Context) <-chan error {
						return asyncErr(func() error { return h.SendTurn(ctx, "", "input", TurnInput{Model: "second"}) })
					}
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					done := send(ctx)
					m := nextWrite(t, &out)
					if len(done) != 0 {
						t.Fatal("config ack skipped")
					}
					switch fault {
					case "timeout":
						if name == "agy" {
							p.scan(strings.NewReader(`{"method":"session/update","params":{"update":{"sessionUpdate":"config_option_update","configOptions":[`+
								`{"category":"model","id":"m","currentValue":"second"},{"category":"thought_level","id":"t","currentValue":"high"}]}}}`), frame)
						}
						checkCode(t, <-done, pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT)
						if r, ok := h.(*claudeRun); ok && !r.desync {
							t.Fatal("timed-out model change left settings in sync")
						}
						if r, ok := h.(*agyRun); ok && (r.options["model"].applied != "" || r.options["thought_level"].applied != "") {
							t.Fatal("unsolicited update masked a timed-out model change")
						}
					case "cancel":
						cancel()
						checkCode(t, <-done, pb.RefusalCode_REFUSAL_CODE_SESSION_ENDED)
					case "EOF":
						close(p.read)
						checkCode(t, <-done, pb.RefusalCode_REFUSAL_CODE_SESSION_ENDED)
					case "ask":
						p.ask("q", &pb.Interaction{IsBlocking: true}, nil)
						if name == "agy" {
							frame(rpcResult(m["id"])(object{}))
						} else {
							frame(claudeResponse(m))
						}
						checkCode(t, <-done, pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT)
					case "rejected":
						if name == "agy" {
							frame(object{"id": m["id"], "error": object{"code": -32000, "message": "signed out"}})
							checkCode(t, <-done, pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED)
							done = send(ctx)
							frame(object{"id": nextWrite(t, &out)["id"], "error": object{"code": -32602, "message": "unknown model"}})
						} else {
							frame(object{"type": "control_response", "response": object{"request_id": m["request_id"], "subtype": "error", "error": "unknown model"}})
						}
						checkCode(t, <-done, pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT)
					}
					if _, ok := p.calls.Load("1"); ok || out.Len() != 0 || p.active != "" {
						t.Fatal("config failure leaked callback or wrote input", out.String())
					}
				})
			})
		}
	}
}

func claudeResponse(m object) object {
	return object{"type": "control_response", "response": object{"request_id": m["request_id"], "subtype": "success"}}
}

func TestClaudeSubmitStartRejectsBufferedBeforeWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &claudeRun{stdioProc: testProc(t, io.Discard), model: "first", desync: true,
			buffered: &claudeBuffered{id: "pending", model: "second", setSettings: true}}
		// The buffered input could commit new settings while another start waits for stdin.
		r.writes <- struct{}{}
		done := asyncErr(func() error { return r.submitStart(t.Context(), "", "next", TurnInput{}) })
		if len(done) == 0 {
			t.Error("buffered start waited for stdin")
		}
		<-r.writes
		checkCode(t, <-done, pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT)
	})
}

func TestClaudeIdleSettings(t *testing.T) {
	for _, step := range []string{"before model", "before effort", "before user", "stale promotion", "ask", "recovery", "cancelled", "started"} {
		t.Run(step, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var out bytes.Buffer
				p := testProc(t, &out)
				p.wrapCall = claudeControl
				r := &claudeRun{stdioProc: p, model: "first", effort: "low"}
				r.promotableTurnID = "old"
				// The scanner may observe a continuation between any two writes.
				if step == "before model" {
					p.writes <- struct{}{}
					done := asyncErr(func() error { return r.SendTurn(t.Context(), "", "input", TurnInput{Model: "second"}) })
					r.frame(object{"type": "assistant"})
					<-p.writes
					checkCode(t, <-done, pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT)
					if out.Len() != 0 || r.desync {
						t.Fatal(out.String())
					}
					return
				}
				done := asyncErr(func() error { return r.SendTurn(t.Context(), "old", "input", TurnInput{Model: "second"}) })
				model := nextWrite(t, &out)
				if obj(model["request"])["subtype"] != "set_model" {
					t.Fatal(model)
				}
				if step == "before effort" {
					r.frame(object{"type": "assistant"})
				}
				r.frame(claudeResponse(model))
				if step != "before effort" {
					effort := nextWrite(t, &out)
					if obj(effort["request"])["subtype"] != "apply_flag_settings" {
						t.Fatal(effort)
					}
					switch step {
					case "before user":
						r.frame(object{"type": "assistant"})
					case "stale promotion":
						r.frame(object{"type": "result"})
					case "ask":
						r.ask("q", &pb.Interaction{IsBlocking: true}, nil)
					case "recovery":
						r.frame(object{"type": "control_response", "response": object{"request_id": effort["request_id"], "subtype": "error", "error": "effort rejected"}})
					}
					if step != "recovery" {
						r.frame(claudeResponse(effort))
					}
				}
				if step == "cancelled" || step == "started" {
					if m := nextWrite(t, &out); m["uuid"] != "input" {
						t.Fatal(m)
					}
					r.frame(claudeLifecycle("input", "queued"))
					if err := <-done; err != nil || r.model != "first" || r.effort != "low" || !r.desync {
						t.Fatal("queued input committed settings", err, r.model, r.effort)
					}
					r.frame(claudeLifecycle("input", step))
					if step == "started" {
						if r.model != "second" || r.effort != "" || r.desync {
							t.Fatal("started input did not commit settings", r.model, r.effort)
						}
						return
					}
				} else {
					checkCode(t, <-done, pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT)
				}
				if !r.desync || r.model != "first" || r.effort != "low" || r.buffered != nil || out.Len() != 0 {
					t.Fatal("lost partial change or wrote a stale prompt", out.String())
				}
				if step != "recovery" && step != "cancelled" {
					return
				}
				done = asyncErr(func() error { return r.SendTurn(t.Context(), "", "recover", TurnInput{}) })
				model = nextWrite(t, &out)
				if obj(model["request"])["model"] != "first" {
					t.Fatal(model)
				}
				r.frame(claudeResponse(model))
				effort := nextWrite(t, &out)
				if obj(obj(effort["request"])["settings"])["effortLevel"] != "low" {
					t.Fatal(effort)
				}
				r.frame(claudeResponse(effort))
				if m := nextWrite(t, &out); m["uuid"] != "recover" {
					t.Fatal(m)
				}
				r.frame(claudeLifecycle("recover", "started"))
				if err := <-done; err != nil || r.desync || r.active != "recover" {
					t.Fatal(err)
				}
			})
		})
	}
}

func TestClaudeLifecycleAck(t *testing.T) {
	for _, state := range []string{"queued", "started", "cancelled", "EOF", "write failed"} {
		r := &claudeRun{stdioProc: testProc(t, io.Discard)}
		r.stdin = json.NewEncoder(writeFunc(func(b []byte) (int, error) {
			// claude_interrupt.jsonl:5-6. Deliver both before SendTurn can read,
			// or substitute a fault, then close stdout at the same instant.
			switch state {
			case "queued", "started":
				r.scan(strings.NewReader(`{"command_uuid":"id-1","session_id":"id-2","state":"queued","type":"command_lifecycle","uuid":"id-3","written_at":"2026-12-17T18:58:48.913Z"}`), r.frame)
				if state == "started" {
					r.scan(strings.NewReader(`{"command_uuid":"id-1","session_id":"id-2","state":"started","type":"command_lifecycle","uuid":"id-4","written_at":"2026-12-17T18:58:48.914Z"}`), r.frame)
				}
			case "cancelled":
				r.frame(claudeLifecycle("id-1", "cancelled"))
			case "write failed":
				return 0, io.ErrClosedPipe
			}
			close(r.read)
			return len(b), nil
		}))
		err := r.SendTurn(t.Context(), "", "id-1", TurnInput{})
		switch state {
		case "queued":
			if err != nil || r.active != "" || r.buffered == nil {
				t.Fatal(err)
			}
			takeEvents(t, r.stdioProc, 0)
		case "started":
			if err != nil || r.buffered != nil || takeEvents(t, r.stdioProc, 2)[1].GetInputTakenId() != "id-1" {
				t.Fatal(err)
			}
		case "cancelled":
			checkCode(t, err, pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT)
			if r.buffered != nil || takeEvents(t, r.stdioProc, 1)[0].GetInputRefusedId() != "id-1" {
				t.Fatal(err)
			}
		case "EOF":
			if !errors.Is(err, io.EOF) {
				t.Fatal(err)
			}
		case "write failed":
			if !errors.Is(err, io.ErrClosedPipe) || r.buffered != nil {
				t.Fatal(err)
			}
		}
	}
}

// Interrupt and answer while a steer is waiting for its provider ack.
func TestControlsDuringSteer(t *testing.T) {
	for _, name := range []string{"agy", "claude", "codex"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var out bytes.Buffer
				p := testProc(t, &out)
				h, frame := testProvider(name, p)
				if name == "agy" {
					if err := h.SendTurn(t.Context(), "", "t", TurnInput{}); err != nil {
						t.Fatal(err)
					}
					nextWrite(t, &out)
				} else {
					p.startTurn("t")
					p.promptMu.Lock()
					defer p.promptMu.Unlock()
				}
				p.NextEvents()
				sent := asyncErr(func() error { return h.SendTurn(t.Context(), "t", "s", TurnInput{}) })
				steer := nextWrite(t, &out)
				if len(sent) != 0 {
					t.Fatal("missing ack wait")
				}
				q := &pb.Interaction{IsBlocking: true}
				p.ask(1, q, func(*pb.InteractionAnswer) (object, error) { return rpcResult(1)(object{}), nil })
				cancelled := asyncErr(func() error { return h.Cancel(t.Context(), "t") })
				cancel := nextWrite(t, &out)
				if err := h.Answer(t.Context(), q.ProviderRequestId, &pb.InteractionAnswer{}); err != nil || nextWrite(t, &out)["result"] == nil {
					t.Fatal(err)
				}
				switch name {
				case "agy":
					frame(object{"id": "s", "error": object{"code": -32603, "message": "cancelling"}})
					frame(rpcResult("t")(object{"stopReason": "cancelled"}))
				case "claude":
					// claude_interrupt.jsonl:38-44, with the steer ack delayed.
					frame(claudeLifecycle("s", "cancelled"))
					frame(claudeResponse(cancel))
					frame(object{"type": "result", "terminal_reason": "aborted_tools"})
					frame(claudeLifecycle("t", "cancelled"))
				case "codex":
					frame(rpcResult(cancel["id"])(object{}))
					frame(object{"id": steer["id"], "error": object{"code": -32600, "message": "interrupted"}})
					frame(codexTurn("turn/completed", "t", "interrupted"))
				}
				checkCode(t, <-sent, pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT)
				if err := <-cancelled; err != nil || p.cancelling {
					t.Fatal(err)
				}
				p.work.Wait()
				e := p.NextEvents()
				if name == "claude" {
					if e[1].GetInputRefusedId() != "s" {
						t.Fatal(e)
					}
					e = e[1:]
				}
				if out.Len() != 0 || len(e) != 2 || !e[1].GetTurnLifecycle().GetStopped() {
					t.Fatal(e, out.String())
				}
			})
		})
	}
}

func TestClaudeBufferedContinuation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer
		r := &claudeRun{stdioProc: testProc(t, &out)}
		r.wrapCall = claudeControl
		sent := asyncErr(func() error { return r.SendTurn(t.Context(), "", "q", TurnInput{}) })
		nextWrite(t, &out)
		r.frame(claudeLifecycle("q", "queued"))
		if err := <-sent; err != nil {
			t.Fatal(err)
		}
		r.frame(claudeLifecycle("other", "started"))
		r.frame(object{"type": "assistant"})
		u := r.active
		if u == "" || u == "q" || r.promotableTurnID != u {
			t.Fatal(u)
		}
		checkCode(t, r.SendTurn(t.Context(), u, "second", TurnInput{}), pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT)
		r.frame(claudeLifecycle("q", "started"))
		if e := takeEvents(t, r.stdioProc, 2); e[1].GetInputTakenId() != "q" || e[1].TurnId != u {
			t.Fatal(e)
		}

		// Hold stdin inside the targeted interrupt. A steer arriving now must
		// recheck cancelling when the interrupt releases stdin.
		reader, writer := io.Pipe()
		r.stdin = json.NewEncoder(writer)
		cancelled := asyncErr(func() error { return r.Cancel(t.Context(), u) })
		sent = asyncErr(func() error { return r.SendTurn(t.Context(), u, "s", TurnInput{}) })
		if len(sent) != 0 || !r.cancelling {
			t.Fatal("steer bypassed stdin")
		}
		var interrupt object
		if err := json.NewDecoder(reader).Decode(&interrupt); err != nil {
			t.Fatal(err)
		}
		checkCode(t, <-sent, pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT)
		res := claudeResponse(interrupt)
		obj(res["response"])["response"] = object{"turn": "spared"}
		r.frame(res)
		checkCode(t, <-cancelled, pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT)
		if r.cancelling || r.active != u {
			t.Fatal("spared continuation must remain active")
		}
	})
}

func TestClaudeInterruptSurvivingSteer(t *testing.T) {
	for _, reason := range []string{"aborted_tools", "aborted_streaming", "failure", "midturn error"} {
		synctest.Test(t, func(t *testing.T) {
			var out bytes.Buffer
			r := &claudeRun{stdioProc: testProc(t, &out)}
			r.startTurn("t")
			done := asyncErr(func() error { return r.SendTurn(t.Context(), "t", "s", TurnInput{}) })
			if m := nextWrite(t, &out); m["uuid"] != "s" {
				t.Fatal(m)
			}
			r.frame(claudeLifecycle("s", "queued"))
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			switch reason {
			case "midturn error":
				r.fail(errors.New(""))
				r.frame(object{"type": "result"})
			case "failure":
				r.frame(object{"type": "result", "is_error": true})
			default:
				r.frame(object{"type": "result", "terminal_reason": reason})
			}
			r.work.Wait()
			req := obj(nextWrite(t, &out)["request"])
			if req["subtype"] != "interrupt" || req["cancel_queued"] != nil || jsonText(req["for_user_message_uuids"]) != `["s"]` || r.buffered == nil {
				t.Fatal(reason, req)
			}
			r.frame(claudeLifecycle("s", "started"))
			e := r.NextEvents()
			if e[len(e)-1].GetInputTakenId() != "s" || r.active != "s" {
				t.Fatal(e)
			}
		})
	}
}

func codexTurn(method, id, status string) object {
	return object{"method": method, "params": object{"turn": object{"id": id, "status": status}}}
}

func TestCodexTakeAtReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer
		r := &codexRun{stdioProc: testProc(t, &out)}
		r.promptMu.Lock()
		defer r.promptMu.Unlock()
		send := func(ctx context.Context, target, id string, in TurnInput) <-chan error {
			return asyncErr(func() error { return r.SendTurn(ctx, target, id, in) })
		}
		for _, scenario := range []string{"reject", "missing id", "cancelled caller"} {
			ctx, cancel := context.WithCancel(t.Context())
			done := send(ctx, "", "input", TurnInput{Model: "new"})
			m := nextWrite(t, &out)
			if m["method"] != "turn/start" || len(done) != 0 {
				t.Fatal(m)
			}
			switch scenario {
			case "reject":
				// fault_initial_turn.jsonl:10, with this request's ID.
				r.frame(object{"id": m["id"], "error": object{"code": -32600, "message": "rejected initial attachment"}})
				checkCode(t, <-done, pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT)
			case "missing id":
				r.frame(rpcResult(m["id"])(object{"turn": object{}}))
				checkCode(t, <-done, pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR)
			case "cancelled caller":
				cancel()
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
				r.frame(codexTurn("turn/started", "early", "inProgress"))
				r.frame(codexTurn("turn/completed", "early", "completed"))
				r.frame(rpcResult(m["id"])(object{"turn": object{"id": "early"}}))
				e := takeEvents(t, r.stdioProc, 3)
				if e[2].GetInputTakenId() != "input" || e[2].TurnId != "early" || r.model != "new" || r.active != "" {
					t.Fatal(e)
				}
			}
			cancel()
			if _, ok := r.calls.Load(m["id"]); ok || r.active != "" || scenario != "cancelled caller" && r.model != "" {
				t.Fatal("invalid reply committed state or leaked registration")
			}
			takeEvents(t, r.stdioProc, 0)
		}
		done := send(t.Context(), "", "next", TurnInput{})
		m := nextWrite(t, &out)
		r.frame(rpcResult(m["id"])(object{"turn": object{"id": "turn"}}))
		r.frame(codexTurn("turn/started", "turn", "inProgress"))
		if err := <-done; err != nil || takeEvents(t, r.stdioProc, 2)[1].GetInputTakenId() != "next" {
			t.Fatal(err)
		}
		r.frame(object{"method": "item/tool/requestUserInput", "id": 41, "params": object{"isBlocking": false}})
		// codex/turn_events.jsonl:76-77. A nonblocking ask permits steering.
		done = send(t.Context(), "turn", "accepted", TurnInput{})
		m = nextWrite(t, &out)
		r.frame(rpcResult(m["id"])(object{"turnId": "turn"}))
		if err := <-done; err != nil || takeEvents(t, r.stdioProc, 2)[1].GetInputTakenId() != "accepted" {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		done = send(ctx, "turn", "steer", TurnInput{})
		m = nextWrite(t, &out)
		if m["method"] != "turn/steer" || obj(m["params"])["expectedTurnId"] != "turn" {
			t.Fatal(m)
		}
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		r.frame(rpcResult(m["id"])(object{}))
		e := takeEvents(t, r.stdioProc, 1)[0]
		if e.GetInputTakenId() != "steer" || e.TurnId != "turn" {
			t.Fatal(e)
		}
	})
}

func TestCodexSteerVsEnd(t *testing.T) {
	// codex_race.jsonl:30-32, also reversing the two outputs or omitting completion.
	for _, scenario := range []string{"completed first", "completed", "failed", "interrupted", "timeout", "other rejection", "other code", "exit"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var out bytes.Buffer
				r := &codexRun{stdioProc: testProc(t, &out)}
				r.startTurn("t")
				takeEvents(t, r.stdioProc, 1)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := asyncErr(func() error { return r.SendTurn(ctx, "t", "steer", TurnInput{}) })
				m := nextWrite(t, &out)
				if r.turnEnded != nil || len(done) != 0 {
					t.Fatal("premature completion wait")
				}
				fault := object{"code": -32600, "message": "NO ACTIVE TURN to steer"}
				switch scenario {
				case "completed first", "exit":
					r.frame(codexTurn("turn/completed", "t", "completed"))
				case "other rejection":
					fault["message"] = "invalid input"
					fault["data"] = "no active turn"
				case "other code":
					fault["code"] = -32603
				}
				if scenario == "exit" {
					// Exit cancels the run before the scanner drains the last reply.
					r.halt()
					cancel()
					if !errors.Is(<-done, context.Canceled) {
						t.Fatal("exit fabricated refusal")
					}
					r.frame(object{"id": m["id"], "error": fault})
					close(r.read)
					if e := takeEvents(t, r.stdioProc, 1); e[0].GetTurnLifecycle() == nil {
						t.Fatal(e)
					}
					return
				}
				r.frame(object{"id": m["id"], "error": fault})
				synctest.Wait()
				switch scenario {
				case "other rejection", "other code":
					if len(done) != 1 || r.turnEnded != nil {
						t.Fatal("unrelated error delayed")
					}
				case "completed first":
				default:
					r.mu.Lock()
					waiting := r.turnEnded != nil
					r.mu.Unlock()
					if !waiting || len(done) != 0 {
						t.Fatal("missing bounded completion wait")
					}
					if scenario == "timeout" {
						time.Sleep(5*time.Second - time.Millisecond)
						if len(done) != 0 {
							t.Fatal("short wait")
						}
						time.Sleep(time.Millisecond)
					} else {
						r.scan(strings.NewReader(jsonText(codexTurn("turn/completed", "t", scenario))), r.frame)
					}
				}
				synctest.Wait()
				if r.turnEnded != nil {
					t.Fatal("waiter survived settlement")
				}
				switch scenario {
				case "completed", "completed first":
					start := nextWrite(t, &out)
					if start["method"] != "turn/start" {
						t.Fatal(start)
					}
					r.frame(rpcResult(start["id"])(object{"turn": object{"id": "next"}}))
					if err := <-done; err != nil || r.active != "next" || takeEvents(t, r.stdioProc, 3)[2].GetInputTakenId() != "steer" {
						t.Fatal(err)
					}
				case "other code":
					checkCode(t, <-done, pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR)
				default:
					checkCode(t, <-done, pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT)
				}
				if out.Len() != 0 {
					t.Fatal("unexpected promotion", out.String())
				}
			})
		})
	}
}

func TestLateCancelFailureSparesSuccessor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer
		r := &codexRun{stdioProc: testProc(t, &out)}
		r.startTurn("a")
		old := asyncErr(func() error { return r.Cancel(t.Context(), "a") })
		a := nextWrite(t, &out)
		r.frame(codexTurn("turn/completed", "a", "completed"))
		r.frame(codexTurn("turn/started", "b", "inProgress"))
		current := asyncErr(func() error { return r.Cancel(t.Context(), "b") })
		b := nextWrite(t, &out)
		r.frame(object{"id": a["id"], "error": object{"code": -32600, "message": "turn already ended"}})
		if <-old == nil || !r.cancelling {
			t.Fatal("old interrupt disarmed the new turn")
		}
		r.frame(rpcResult(b["id"])(object{}))
		if err := <-current; err != nil {
			t.Fatal(err)
		}
	})
}

func TestDiagBuf(t *testing.T) {
	var b diagBuf
	head := strings.Repeat("H", diagHeadBytes-1)
	tail := strings.Repeat("T", diagTailBytes-2)
	full := head + "界" + tail
	_, _ = b.Write([]byte(full[:diagHeadBytes]))
	_, _ = b.Write([]byte(full[diagHeadBytes:]))
	if got := b.String(); got != full {
		t.Fatalf("split rune or false truncation at capacity: %q", got)
	}
	_, _ = b.Write([]byte("!"))
	if got := b.String(); got != head+"\n...\n"+tail+"!" {
		t.Fatalf("bad truncation across rune: %q", got)
	}
}

func TestScanMalformedFrame(t *testing.T) {
	p := testProc(t, io.Discard)
	p.scan(strings.NewReader("startup\n{bad\n{}\n"), func(object) { t.Fatal("scanned past malformed frame") })
	if p.life.Err() == nil || p.diag.String() != "startup\n{bad" {
		t.Fatal(p.life.Err(), p.diag.String())
	}
}

func TestLateCodexReplies(t *testing.T) {
	for _, scenario := range []string{"refused", "successor active", "successor completed"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var out bytes.Buffer
				r := &codexRun{stdioProc: testProc(t, &out)}
				ctx := t.Context()
				if scenario == "refused" {
					// A simultaneous parent deadline must still abandon the waiter.
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, promptAckTimeout)
					defer cancel()
				}
				start := time.Now()
				done := asyncErr(func() error { return r.SendTurn(ctx, "", "input-a", TurnInput{Model: "old"}) })
				a := nextWrite(t, &out)
				if err := <-done; !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 30*time.Second {
					t.Fatal(err)
				}
				if scenario != "refused" {
					r.frame(codexTurn("turn/started", "a", "inProgress"))
					r.frame(codexTurn("turn/completed", "a", "completed"))
					takeEvents(t, r.stdioProc, 2)
				}
				done = asyncErr(func() error {
					return r.SendTurn(t.Context(), "", "input-b", TurnInput{Model: "new", Effort: new("high")})
				})
				r.frame(rpcResult(nextWrite(t, &out)["id"])(object{"turn": object{"id": "b"}}))
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				takeEvents(t, r.stdioProc, 2)
				active := "b"
				if scenario == "successor completed" {
					r.frame(codexTurn("turn/completed", "b", "completed"))
					takeEvents(t, r.stdioProc, 1)
					active = ""
				}
				if scenario == "refused" {
					r.frame(object{"id": a["id"], "error": object{"code": -32600}})
					if e := takeEvents(t, r.stdioProc, 1)[0]; e.GetInputRefusedId() != "input-a" {
						t.Fatal(e)
					}
				} else {
					r.frame(rpcResult(a["id"])(object{"turn": object{"id": "a"}}))
					if e := takeEvents(t, r.stdioProc, 1)[0]; e.GetInputTakenId() != "input-a" || e.TurnId != "a" {
						t.Fatal(e)
					}
				}
				if r.active != active || r.promotableTurnID != "b" || r.model != "new" || r.effort != "high" {
					t.Fatal(r.active, r.promotableTurnID, r.model, r.effort)
				}
			})
		})
	}
}

func TestClaudeBeforeBind(t *testing.T) {
	for _, scope := range []string{"", "agent"} {
		p := testProc(t, io.Discard)
		p.opening = true
		r := &claudeRun{stdioProc: p}
		p.calls.Store("init", func(object, error) { t.Fatal("scanner continued after early output") })
		p.scan(strings.NewReader(`{"type":"assistant","agent_id":"`+scope+`","message":{"content":[{"type":"text","text":"early"}]}}
{"type":"control_response","response":{"request_id":"init","subtype":"success"}}`), r.frame)
		if p.openErr == nil || p.life.Err() == nil || p.diagnose(os.ErrClosed) != p.openErr {
			t.Fatal(scope, p.openErr, p.life.Err())
		}
		if !p.opening || p.nativeID != "" {
			t.Fatal("bound after rejection", scope, p.nativeID)
		}
		takeEvents(t, p, 0)
	}
}

func TestAgyOpenDrainsLoginPrompt(t *testing.T) {
	home := t.TempDir()
	p := Profile{Home: home, Binary: filepath.Join(home, "agy")}
	// Only stop closes stdin. Emit the sign-in prompt after the failed RPC.
	if err := os.WriteFile(p.Binary, []byte(`#!/bin/sh
trap '' TERM
read -r init
echo '{"id":"1","error":{"code":-32603}}'
read -r end
echo 'Error: Please sign in' >&2
`), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := agyOpen(ctx, StartConfig{Profile: p, CWD: home})
	checkCode(t, err, pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED)
	if !strings.Contains(err.Error(), "Error: Please sign in") {
		t.Fatal(err)
	}
}

func TestAgyOutputLoginPrompt(t *testing.T) {
	const prompt = "Error: Please sign in"
	_, err := agyOutput(t.Context(), Profile{Home: t.TempDir(), Binary: "/bin/echo"}, prompt)
	checkCode(t, err, pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED)
	if !strings.Contains(err.Error(), prompt) {
		t.Fatal(err)
	}
}

func TestAgyOpenDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer
		r := testAgy(testProc(t, &out))
		ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
		defer cancel()
		done := asyncErr(func() error { return r.open(ctx, StartConfig{Model: "next"}) })
		for range 2 { // initialize, authenticate
			r.frame(rpcResult(nextWrite(t, &out)["id"])(object{}))
		}
		r.frame(rpcResult(nextWrite(t, &out)["id"])(object{
			"sessionId": "s", "configOptions": []any{object{"category": "model", "id": "m"}},
		}))
		if m := nextWrite(t, &out); m["method"] != "session/set_config_option" {
			t.Fatal(m)
		}
		if err := <-done; !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("open deadline became a prompt refusal: %v", err)
		}
	})
}

type haltOnErrCheck struct {
	context.Context
	halt context.CancelFunc
}

func (c haltOnErrCheck) Err() error {
	c.halt()
	return c.Context.Err()
}

func TestWriteFrameAfterHalt(t *testing.T) {
	var out bytes.Buffer
	p := testProc(t, &out)
	// Force the write slot to win, then halt when writeFrame checks the caller.
	ctx := haltOnErrCheck{t.Context(), p.halt}
	checkCode(t, p.writeFrame(ctx, object{}), pb.RefusalCode_REFUSAL_CODE_SESSION_CLOSING)
	checkCode(t, p.writeFrame(t.Context(), object{}), pb.RefusalCode_REFUSAL_CODE_SESSION_CLOSING)
	if out.Len() != 0 {
		t.Fatal(out.String())
	}
}

func TestDeadlineBeforeWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, name := range []string{"agy", "claude", "codex"} {
			p := testProc(t, io.Discard)
			p.writes <- struct{}{}
			h, _ := testProvider(name, p)
			checkCode(t, h.SendTurn(t.Context(), "", "input", TurnInput{}), pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			if err := h.Answer(ctx, "id", nil); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal(name, err)
			}
			cancel()
		}
	})
}
