package driver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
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
	codexApproval(r, 1, "item/commandExecution/requestApproval", "", object{
		"proposedExecpolicyAmendment": []any{"git", "-C", "a  b", "", "line\nbreak"},
	})
	options := (<-r.events)[0].GetInteractionOpened().GetPermission().Options
	if len(options) != 3 || options[1].Label != `always allow git -C "a b" "" "line\nbreak"` {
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
		values := &pb.QuestionAnswerMap{Answers: map[string]*pb.QuestionAnswer{"key": {OtherText: new(tc.value)}}}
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
		if e.TurnId != r.active || e.WorkerSeq == 0 || e.GetMessage() != nil && e.GetMessage().PartialOffset != nil {
			t.Fatal(e)
		}
	}
	return events
}

func testProc(t *testing.T, stdin io.Writer) *stdioProc {
	life, halt := context.WithCancel(t.Context())
	t.Cleanup(halt)
	return &stdioProc{life: life, halt: halt, in: stdin, agentCalls: map[string]*agentCall{}, offsets: map[block]uint64{}, wrapCall: rpcCall,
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

func TestProviderFaultWireSize(t *testing.T) {
	r := &stdioProc{active: "turn", events: make(chan []*pb.SessionEvent, 1)}
	// The opening quote puts 界 across the cap. Each < expands to six bytes.
	prefix := strings.Repeat("a", (64<<10)-2)
	fault := jsonText(prefix + "界" + strings.Repeat("<", 7<<20))
	r.fail("turn", errors.New(fault))
	q := &pb.ReportRequest{HostId: "host", BootGen: 1, Events: (<-r.events)}
	got := q.Events[0].GetError().GetMessage()
	if got != `"`+prefix || proto.Size(q) >= 36<<20 {
		t.Fatalf("fault message %d bytes, report %d bytes", len(got), proto.Size(q))
	}
}

func TestOversizedInteraction(t *testing.T) {
	// Translated local IDs no longer duplicate the original strings.
	text := strings.Repeat("a", (8<<20)-(16<<10))
	for _, tc := range []struct {
		method string
		params object
		cancel string
	}{
		{"mcpServer/elicitation/request", object{"requestedSchema": object{
			"properties": object{"q": object{"enum": []any{text, text}, "description": text + text}},
		}}, `{"action":"cancel"}`},
		{"item/tool/requestUserInput", object{"questions": []any{object{"question": text}, object{"question": text}}}, `{"answers":{}}`},
	} {
		synctest.Test(t, func(t *testing.T) {
			var out bytes.Buffer
			r := &codexRun{stdioProc: testProc(t, &out)}
			r.active = "next"
			r.nativeID = "root"
			r.agentCalls["child"] = &agentCall{"item", "old"}
			tc.params["threadId"] = "child"
			r.frame(object{"id": "q", "method": tc.method, "params": tc.params})
			synctest.Wait()
			events := takeEvents(t, r.stdioProc, 1)
			if len(r.pending) != 0 || len(events) != 1 || events[0].GetError() == nil || events[0].TurnId != "old" || !strings.Contains(out.String(), tc.cancel) {
				t.Fatalf("%s: pending=%d events=%d reply=%s", tc.method, len(r.pending), len(events), out.String())
			}
		})
	}
}

func TestAgyChunkWireSize(t *testing.T) {
	r := testAgy(testProc(t, io.Discard))
	r.active = "turn"
	var events []*pb.SessionEvent
	a, b := strings.Repeat("a", 17<<20), strings.Repeat("b", 15<<20)
	for _, text := range []string{a, b, "界"} {
		r.frame(object{"method": "session/update", "params": object{"update": object{
			"sessionUpdate": "agent_message_chunk", "content": object{"text": text},
		}}})
		events = append(events, (<-r.events)...)
	}
	r.flush()
	events = append(events, (<-r.events)...)
	if len(events) != 5 {
		t.Fatalf("got %d partial and durable events", len(events))
	}
	for i, want := range []struct {
		text, item string
		partial    bool
	}{{a, "1", true}, {b, "1", true}, {a + b, "1", false}, {"界", "2", true}, {"界", "2", false}} {
		e := events[i]
		m := e.GetMessage()
		q := &pb.ReportRequest{HostId: "host", BootGen: 1, Events: []*pb.SessionEvent{e}}
		if e.ItemId != want.item || e.WorkerSeq != int64(i+1) || (m.PartialOffset != nil) != want.partial ||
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
		h.Close()
	}
	if ErrorCode(err) != pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED {
		t.Fatalf("launch: %v", err)
	}
	if err := Probe(ctx, p).ModelsErr; ErrorCode(err) != pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED {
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
		{"codex", "interrupted", true}, {"codex", "failed", false}, {"codex", "inProgress", false}, {"codex", "", false}, {"codex", "unknown", false},
		{"agy", "cancelled", true}, {"agy", "max_tokens", false}, {"agy", "max_turn_requests", false}, {"agy", "refusal", false},
		{"claude", "aborted_streaming", true}, {"claude", "aborted_tools", true}, {"claude", "api_error", false}, {"claude", "max_tokens", false}, {"claude", "", false},
	} {
		r := &stdioProc{active: "turn", events: make(chan []*pb.SessionEvent, 1)}
		switch tc.provider {
		case "agy":
			(&agyRun{stdioProc: r}).onPromptReply("turn")(object{"stopReason": tc.reason}, nil)
		case "codex":
			(&codexRun{stdioProc: r, rawTurn: "turn", localTurn: "turn"}).frame(object{"method": "turn/completed", "params": object{"turn": object{"id": "turn", "status": tc.reason}}})
		case "claude":
			(&claudeRun{stdioProc: r}).frame(object{"type": "result", "is_error": tc.reason == "", "result": "incomplete", "terminal_reason": tc.reason})
		}
		events := (<-r.events)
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
		{"Bash", object{"command": "cd " + cwd + " && git status", "description": " Check\n repository "}, "bash", "cd " + cwd[:157], "Check repository"},
		{"Bash", object{"command": "cd " + cwd + "\nls", "description": long + "é"}, "bash", "cd " + cwd[:157], long},
		{"Bash", object{"command": " \t", "description": "Check files"}, "bash", "", "Check files"},
		{"Read", object{"file_path": cwd + "/File", "description": "  FILE "}, "read", "File", ""},
		{"mcp__server__tool__name", object{"query": "bad"}, "mcp", "server/tool__name", ""},
		{"  McP__ Repo __ ListFiles  ", object{"query": "bad"}, "tool", "McP__ Repo __ ListFiles", ""},
		{"mcp__   __tool", object{"query": "fallback"}, "mcp", "/tool", ""},
		{"mcp__server__  ", object{"query": "fallback"}, "mcp", "server/", ""},
	} {
		b := object{"type": "tool_use", "name": tc.tool, "id": "id", "input": tc.input}
		r.frame(object{"type": "assistant", "message": object{"content": []any{b}}})
		r.askTool(1, "turn", object{"tool_name": tc.tool, "input": tc.input, "tool_use_id": "id"})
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
	e = takeEvents(t, a.stdioProc, 2)
	if p := e[1].GetInteractionOpened().GetPermission(); len(a.tools) != 0 || p.ToolName != "tool" || p.Summary != "" {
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
		{"grep_search", object{"SearchPath": "/repo/src", "Query": "y", "toolSummary": "Find\ny"}, "grep", "y", "Find y"},
		{"call_mcp_tool", object{"ServerName": " files ", "ToolName": " read ", "Query": "bad"}, "mcp", "files/read", ""},
		{"call_mcp_tool", object{"ServerName": "files", "ToolName": " \t", "Query": "fallback"}, "mcp", "bad", ""},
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
	takeEvents(t, r.stdioProc, 0)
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
	if e[0].GetInteractionOpened().GetPermission().Summary != "Allow" || e[1].GetToolCall().Summary != "Allow" {
		t.Error(e)
	}
	permission(object{"toolCallId": "f", "name": "search docs"})
	update(object{"sessionUpdate": "tool_call", "toolCallId": "f"})
	update(object{"sessionUpdate": "tool_call_update", "toolCallId": "f", "status": "completed"})
	e = takeEvents(t, r.stdioProc, 3)
	if e[0].GetInteractionOpened().GetPermission().ToolName != "tool" || e[1].GetToolCall().ToolName != "tool" || e[2].GetToolCall().ToolName != "tool" {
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
		writes: make(chan struct{}, 1), in: io.Discard}, tools: map[string]agyToolInfo{}}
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
	r.frame(object{"method": "session/update", "params": object{"update": object{"sessionUpdate": "tool_call_update", "toolCallId": "unseen", "status": "failed"}}})
	takeEvents(t, r.stdioProc, 0)
	r.onPromptReply("turn")(object{"stopReason": "cancelled"}, nil)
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

func testProvider(name string, p *stdioProc) (Run, func(object)) {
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
				if a, ok := h.(*agyRun); ok {
					a.ownerRPC = "a"
				}
				if c, ok := h.(*codexRun); ok {
					c.rawTurn = "a"
				}
				checkCode(t, h.Cancel(t.Context(), "stale"), pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT)
				first := asyncErr(func() error { return h.Cancel(t.Context(), "a") })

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
				checkCode(t, h.Submit(t.Context(), Input{ID: "s"}), pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT)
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
				p.endTurn("a", true, nil)
				if a, ok := h.(*agyRun); ok {
					a.ownerRPC = "b"
				}
				p.startTurn("b")
				p.in = writeFunc(func([]byte) (int, error) { return 0, io.ErrClosedPipe })
				if err := h.Cancel(t.Context(), "b"); !errors.Is(err, io.ErrClosedPipe) || p.cancelling {
					t.Fatal("failed write kept ownership", err)
				}
			})
		})
	}
}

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
						return asyncErr(func() error { return h.Submit(ctx, Input{ID: "input", Model: "second"}) })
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
						p.ask("q", "", &pb.Interaction{IsBlocking: true, Kind: &pb.Interaction_PlanExit{PlanExit: &pb.PlanExitPrompt{PlanMarkdown: "ask"}}}, nil)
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

func TestClaudeIdleSettings(t *testing.T) {
	for _, step := range []string{"before model", "before effort", "before user", "ask", "recovery", "cancelled", "started"} {
		t.Run(step, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var out bytes.Buffer
				p := testProc(t, &out)
				p.wrapCall = claudeControl
				r := &claudeRun{stdioProc: p, model: "first", effort: "low"}

				// The scanner may observe a continuation between any two writes.
				if step == "before model" {
					p.writes <- struct{}{}
					done := asyncErr(func() error { return r.Submit(t.Context(), Input{ID: "input", Model: "second"}) })
					r.frame(object{"type": "assistant"})
					<-p.writes
					checkCode(t, <-done, pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT)
					if out.Len() != 0 || r.desync {
						t.Fatal(out.String())
					}
					return
				}
				done := asyncErr(func() error { return r.Submit(t.Context(), Input{ID: "input", Model: "second"}) })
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
					case "ask":
						r.ask("q", "", &pb.Interaction{IsBlocking: true, Kind: &pb.Interaction_PlanExit{PlanExit: &pb.PlanExitPrompt{PlanMarkdown: "ask"}}}, nil)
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
					if err := len(done); err != 0 || r.model != "first" || r.effort != "low" || !r.desync {
						t.Fatal("queued input committed settings", err, r.model, r.effort)
					}
					r.frame(claudeLifecycle("input", step))
					if err := <-done; (err == nil) != (step == "started") {
						t.Fatal(err)
					}
					if step == "started" {
						if r.model != "second" || r.effort != "" || r.desync {
							t.Fatal("started input did not commit settings", r.model, r.effort)
						}
						return
					}
				} else {
					checkCode(t, <-done, pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT)
				}
				if !r.desync || r.model != "first" || r.effort != "low" || r.awaiting != "" || out.Len() != 0 {
					t.Fatal("lost partial change or wrote a stale prompt", out.String())
				}
				if step != "recovery" && step != "cancelled" {
					return
				}
				done = asyncErr(func() error { return r.Submit(t.Context(), Input{ID: "recover"}) })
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

func codexTurn(method, id, status string) object {
	return object{"method": method, "params": object{"turn": object{"id": id, "status": status}}}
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
				done := asyncErr(func() error { return r.Submit(ctx, Input{ID: "input-a", Model: "old"}) })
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
					return r.Submit(t.Context(), Input{ID: "input-b", Model: "new", Effort: new("high")})
				})
				r.frame(rpcResult(nextWrite(t, &out)["id"])(object{"turn": object{"id": "b"}}))
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				takeEvents(t, r.stdioProc, 2)
				active := "0:t2"
				if scenario == "refused" {
					active = "0:t1"
				}
				if scenario == "successor completed" {
					r.frame(codexTurn("turn/completed", "b", "completed"))
					takeEvents(t, r.stdioProc, 1)
					active = ""
				}
				if scenario == "refused" {
					r.frame(object{"id": a["id"], "error": object{"code": -32600}})
					if e := takeEvents(t, r.stdioProc, 1)[0]; e.GetInputRefused().GetSubmissionId() != "input-a" {
						t.Fatal(e)
					}
				} else {
					r.frame(rpcResult(a["id"])(object{"turn": object{"id": "a"}}))
					if e := takeEvents(t, r.stdioProc, 1)[0]; e.GetInputTaken().GetSubmissionId() != "input-a" || e.TurnId != "0:t1" {
						t.Fatal(e)
					}
				}
				if r.active != active || r.model != "new" || r.effort != "high" {
					t.Fatal(r.active, r.model, r.effort)
				}
			})
		})
	}
}

func TestClaudeBeforeBind(t *testing.T) {
	for _, scope := range []string{"", "agent"} {
		p := testProc(t, io.Discard)
		p.sessionID = "s"
		r := &claudeRun{stdioProc: p}
		p.calls.Store("init", func(object, error) { t.Fatal("scanner continued after early output") })
		p.scan(strings.NewReader(`{"type":"assistant","agent_id":"`+scope+`","message":{"content":[{"type":"text","text":"early"}]}}
{"type":"control_response","response":{"request_id":"init","subtype":"success"}}`), r.frame)
		if p.openErr == nil || p.life.Err() == nil || p.diagnose(os.ErrClosed) != p.openErr {
			t.Fatal(scope, p.openErr, p.life.Err())
		}
		if p.nativeID != "" {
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
		if m := nextWrite(t, &out); m["method"] != "session/new" {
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
	checkCode(t, p.writeFrame(ctx, fixed(object{}), nil), pb.RefusalCode_REFUSAL_CODE_SESSION_CLOSING)
	checkCode(t, p.writeFrame(t.Context(), fixed(object{}), nil), pb.RefusalCode_REFUSAL_CODE_SESSION_CLOSING)
	if out.Len() != 0 {
		t.Fatal(out.String())
	}
}

func TestDeadlineAfterPartialWrite(t *testing.T) {
	p := testProc(t, writeFunc(func([]byte) (int, error) { return 1, context.DeadlineExceeded }))
	err := p.writePrompt(t.Context(), fixed(object{}), nil)
	if !errors.Is(err, context.DeadlineExceeded) || Proven(err) || p.life.Err() == nil {
		t.Fatalf("partial write must halt with uncertain delivery, got %v", err)
	}
}

func TestDeadlineBeforeWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, name := range []string{"agy", "claude", "codex"} {
			p := testProc(t, io.Discard)
			p.writes <- struct{}{}
			h, _ := testProvider(name, p)
			checkCode(t, h.Submit(t.Context(), Input{ID: "input"}), pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			if err := h.Answer(ctx, "id", nil); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal(name, err)
			}
			cancel()
		}
	})
}

func TestClaudeBackgroundTask(t *testing.T) {
	// claude/frames.jsonl:376,140,392,414,406. Inject lifecycle takes, then finish the parent mid-tool.
	const turn = "id-1"
	const task = "a2ff657a3a5e1bfaa"
	const tool = "toolu_01XDaiki48WdQ4YqCXKR6sRw"

	r := &claudeRun{stdioProc: testProc(t, io.Discard), tools: map[string][2]string{}}
	r.active = turn
	r.run = 4
	r.scan(strings.NewReader(`{"type":"user","message":{"role":"user","content":[{"type":"text","text":"Launch ONE background subagent using the Agent tool (`+"`"+`run_in_background: true`+"`"+`) whose sole job is to run bash `+"`"+`sleep 2 && echo BG_OK`+"`"+` and reply with `+"`"+`BG_OK`+"`"+`. Immediately after launching it, reply `+"`"+`LAUNCHED`+"`"+` and do nothing else."}]},"session_id":"id-3","parent_tool_use_id":null,"uuid":"id-1","timestamp":"2026-12-17T00:07:34.265Z","isReplay":true}
{"type":"user","message":{"role":"user","content":[{"type":"text","text":"Launch ONE background subagent using the Agent tool (`+"`"+`run_in_background: true`+"`"+`) whose sole job is to run bash `+"`"+`sleep 2 && echo BG_OK`+"`"+` and reply with `+"`"+`BG_OK`+"`"+`. Immediately after launching it, reply `+"`"+`LAUNCHED`+"`"+` and do nothing else."}]},"session_id":"id-4","parent_tool_use_id":null,"uuid":"id-2","timestamp":"2026-12-17T00:06:33.653Z","isReplay":true}
{"type":"system","subtype":"task_started","task_id":"a2ff657a3a5e1bfaa","run_id":"0mxqsvooa-2534d6e3","tool_use_id":"toolu_01XDaiki48WdQ4YqCXKR6sRw","description":"Run sleep probe","subagent_type":"general-purpose","is_backgrounded":true,"spawn_depth":1,"task_type":"local_agent","prompt":"Run the bash command `+"`"+`sleep 2 && echo BG_OK`+"`"+` and reply with only `+"`"+`BG_OK`+"`"+`.","accepts_messages":true,"uuid":"id-5","session_id":"id-3","written_at":"2026-12-17T00:07:35.339Z"}
{"type":"assistant","message":{"model":"claude-haiku-5-5","id":"msg_011Ci6KkLdntBUe5termMYRD","type":"message","role":"assistant","content":[{"type":"tool_use","id":"toolu_01K3np1F7NqpVURePYkxqqKY","name":"Bash","input":{"command":"sleep 2 && echo BG_OK","description":"Sleep 2 seconds then echo marker"},"caller":{"type":"direct"}}],"container":null,"stop_reason":null,"stop_sequence":null,"stop_details":null,"usage":{"input_tokens":2,"cache_creation_input_tokens":12904,"cache_read_input_tokens":26405,"cache_creation":{"ephemeral_5m_input_tokens":12904,"ephemeral_1h_input_tokens":0},"output_tokens":16,"service_tier":"standard","inference_geo":"global","speed":"standard"},"input_transformations":[],"diagnostics":null,"context_management":null},"parent_tool_use_id":"toolu_01XDaiki48WdQ4YqCXKR6sRw","agent_id":"a2ff657a3a5e1bfaa","session_id":"id-3","uuid":"id-6","timestamp":"2026-12-17T00:07:38.149Z","request_id":"req_011Ci6KkLa5WHGjDoYEPEmMH","subagent_type":"general-purpose","task_description":"Run sleep probe"}
{"duration_api_ms":1645,"stop_reason":"end_turn","session_id":"id-3","total_cost_usd":0,"usage":{"input_tokens":4,"cache_creation_input_tokens":5311,"cache_read_input_tokens":71584,"output_tokens":144,"output_tokens_details":{"thinking_tokens":0},"server_tool_use":{"web_search_requests":0,"web_fetch_requests":0},"service_tier":"standard","cache_creation":{"ephemeral_1h_input_tokens":5311,"ephemeral_5m_input_tokens":0},"inference_geo":"global","iterations":[{"input_tokens":2,"output_tokens":9,"cache_read_input_tokens":35792,"cache_creation_input_tokens":5311,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":5311},"type":"message"}],"speed":"standard","fallback_credit":null},"modelUsage":{"claude-haiku-5-5":{"inputTokens":4,"outputTokens":144,"cacheReadInputTokens":71584,"cacheCreationInputTokens":5311,"webSearchRequests":0,"costUSD":0,"contextWindow":1000000,"maxOutputTokens":128000,"thinkingTokens":0,"cacheCreationEphemeral5mInputTokens":0,"cacheCreationEphemeral1hInputTokens":5311,"canonicalModel":"claude-haiku-5-5","provider":"firstParty","costBasis":"list"}},"permission_denials":[],"terminal_reason":"completed","fast_mode_state":"off","fast_mode_disabled_reason":"sdk_opt_in_required","subagent_stats":{"spawned":1,"requested":{"background":1,"foreground":0,"unset":0},"started_in_background":1,"max_depth":1,"spawned_by_subagents":0,"completed":0,"failed":0,"killed":{"parent":0,"user":0,"system":0},"refused":{"depth_limit":0,"concurrency_limit":0,"budget":0},"by_type":{"general-purpose":1}},"safety_stops":0,"is_error":false,"num_turns":2,"subtype":"success","api_error_status":null,"result":"LAUNCHED","ttft_ms":1089,"type":"result","duration_ms":1812,"uuid":"id-7","begun_message_ids":["msg_011Ci6Kk93Xvfzau7Kf8mbno","msg_011Ci6KkDb8NQeaPgXWQpvJk"],"ttft_stream_ms":745,"time_to_request_ms":162,"first_content_frame_ms":745,"user_message_uuid":"id-1","user_message_uuids":["id-1"],"request_sent_wall_ms":1797466054409,"first_request_input_tokens":35794,"first_request_cache_read_input_tokens":35792,"queued_turn_count":0,"result_index":0,"model_usage_since_last_result":{"claude-haiku-5-5":{"inputTokens":4,"outputTokens":144,"cacheReadInputTokens":71584,"cacheCreationInputTokens":5311,"webSearchRequests":0,"costUSD":0,"contextWindow":1000000,"maxOutputTokens":128000,"thinkingTokens":0,"cacheCreationEphemeral5mInputTokens":0,"cacheCreationEphemeral1hInputTokens":5311,"canonicalModel":"claude-haiku-5-5","provider":"firstParty","costBasis":"list"}},"credential_expires_at":null,"written_at":"2026-12-17T00:07:36.059Z"}`), r.frame)

	e := takeEvents(t, r.stdioProc, 3)
	if e[0].GetToolCall().GetStatus() != progress || e[0].GetToolCall().GetSummary() != "Run sleep probe" || e[0].ItemId != tool || e[0].TurnId != turn || e[1].GetMessage().GetText() != "LAUNCHED" || e[2].GetTurnLifecycle() == nil || r.active != "" || r.agentCalls[task] != r.agentCalls[tool] {
		t.Fatal(e)
	}
	// claude/frames.jsonl:416,417,419. The parent has already finished.
	r.scan(strings.NewReader(`{"type":"user","message":{"role":"user","content":[{"tool_use_id":"toolu_01K3np1F7NqpVURePYkxqqKY","type":"tool_result","content":"BG_OK","is_error":false}]},"parent_tool_use_id":"toolu_01XDaiki48WdQ4YqCXKR6sRw","agent_id":"a2ff657a3a5e1bfaa","session_id":"id-3","uuid":"id-8","timestamp":"2026-12-17T00:07:40.628Z","tool_result_meta":[{"id":"toolu_01K3np1F7NqpVURePYkxqqKY","permission_decision":{"decision":"accept","source":"config","reason_type":"mode"}}],"subagent_type":"general-purpose","task_description":"Run sleep probe"}
{"type":"assistant","message":{"model":"claude-haiku-5-5","id":"msg_011Ci6KkbYV9u2bcho2jZcGj","type":"message","role":"assistant","content":[{"type":"text","text":"BG_OK"}],"container":null,"stop_reason":null,"stop_sequence":null,"stop_details":null,"usage":{"input_tokens":2,"cache_creation_input_tokens":129,"cache_read_input_tokens":39309,"cache_creation":{"ephemeral_5m_input_tokens":129,"ephemeral_1h_input_tokens":0},"output_tokens":7,"service_tier":"standard","inference_geo":"global","speed":"standard"},"input_transformations":[],"diagnostics":null,"context_management":null},"parent_tool_use_id":"toolu_01XDaiki48WdQ4YqCXKR6sRw","agent_id":"a2ff657a3a5e1bfaa","session_id":"id-3","uuid":"id-9","timestamp":"2026-12-17T00:07:41.161Z","request_id":"req_011Ci6KkbQ3oCpKzohYApHEB","subagent_type":"general-purpose","task_description":"Run sleep probe"}
{"type":"system","subtype":"task_notification","task_id":"a2ff657a3a5e1bfaa","run_id":"0mxqsvooa-2534d6e3","tool_use_id":"toolu_01XDaiki48WdQ4YqCXKR6sRw","status":"completed","output_file":"/profile/tasks/a2ff657a3a5e1bfaa.output","summary":"BG_OK","summary_is_report":true,"report_message_uuids":["id-9"],"usage":{"total_tokens":39447,"tool_uses":2,"duration_ms":5860},"uuid":"id-11","session_id":"id-3","written_at":"2026-12-17T00:07:41.197Z"}`), r.frame)

	e = takeEvents(t, r.stdioProc, 1)
	if e[0].GetToolCall().GetStatus() != completed || e[0].TurnId != turn || e[0].ItemId != tool || r.active != "" || r.contextUsed != 0 || r.contextSize != 1000000 {
		t.Fatal(e)
	}
	// claude/frames.jsonl:425,433. The task notification triggers an unsolicited continuation.
	r.scan(strings.NewReader(`{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Background prob"}},"session_id":"id-3","parent_tool_use_id":null,"uuid":"id-12","api_message_id":"msg_011Ci6Kke3o72WABwpKqvf7s"}
{"duration_api_ms":5481,"stop_reason":"end_turn","session_id":"id-3","total_cost_usd":0,"usage":{"input_tokens":2,"cache_creation_input_tokens":10108,"cache_read_input_tokens":41103,"output_tokens":23,"output_tokens_details":{"thinking_tokens":0},"server_tool_use":{"web_search_requests":0,"web_fetch_requests":0},"service_tier":"standard","cache_creation":{"ephemeral_1h_input_tokens":10108,"ephemeral_5m_input_tokens":0},"inference_geo":"global","iterations":[{"input_tokens":2,"output_tokens":23,"cache_read_input_tokens":41103,"cache_creation_input_tokens":10108,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":10108},"type":"message"}],"speed":"standard","fallback_credit":null},"modelUsage":{"claude-haiku-5-5":{"inputTokens":12,"outputTokens":513,"cacheReadInputTokens":185479,"cacheCreationInputTokens":47779,"webSearchRequests":0,"costUSD":0,"contextWindow":1000000,"maxOutputTokens":128000,"thinkingTokens":183,"cacheCreationEphemeral5mInputTokens":32360,"cacheCreationEphemeral1hInputTokens":15419,"canonicalModel":"claude-haiku-5-5","provider":"firstParty","costBasis":"list"}},"permission_denials":[],"terminal_reason":"completed","fast_mode_state":"off","fast_mode_disabled_reason":"sdk_opt_in_required","origin":{"kind":"task-notification","producer":"session-task","runId":"0mxqsvooa-2534d6e3"},"subagent_stats":{"spawned":1,"requested":{"background":1,"foreground":0,"unset":0},"started_in_background":1,"max_depth":1,"spawned_by_subagents":0,"completed":1,"failed":0,"killed":{"parent":0,"user":0,"system":0},"refused":{"depth_limit":0,"concurrency_limit":0,"budget":0},"by_type":{"general-purpose":1}},"safety_stops":0,"is_error":false,"num_turns":1,"subtype":"success","api_error_status":null,"result":"Background probe finished. The subagent returned `+"`"+`BG_OK`+"`"+`.","ttft_ms":679,"type":"result","duration_ms":693,"uuid":"id-13","begun_message_ids":["msg_011Ci6Kke3o72WABwpKqvf7s"],"ttft_stream_ms":590,"time_to_request_ms":18,"first_content_frame_ms":590,"queued_turn_count":0,"result_index":1,"model_usage_since_last_result":{"claude-haiku-5-5":{"inputTokens":8,"outputTokens":369,"cacheReadInputTokens":113895,"cacheCreationInputTokens":42468,"webSearchRequests":0,"costUSD":0,"contextWindow":1000000,"maxOutputTokens":128000,"thinkingTokens":183,"cacheCreationEphemeral5mInputTokens":32360,"cacheCreationEphemeral1hInputTokens":10108,"canonicalModel":"claude-haiku-5-5","provider":"firstParty","costBasis":"list"}},"credential_expires_at":null,"written_at":"2026-12-17T00:07:41.897Z"}`), r.frame)
	e = takeEvents(t, r.stdioProc, 4)
	id := e[0].TurnId

	if !e[0].GetTurnLifecycle().GetStarted() || id != "4:u1" || e[1].ItemId != "msg_011Ci6Kke3o72WABwpKqvf7s:0" || e[1].GetMessage().PartialOffset == nil || e[2].GetMessage().PartialOffset != nil || e[3].GetTurnLifecycle() == nil || r.active != "" {
		t.Fatal(e)
	}
	// claude/frames.jsonl:377. An output UUID alone cannot claim a buffered input.
	r.scan(strings.NewReader(`{"type":"stream_event","event":{"type":"message_start","message":{"model":"claude-haiku-5-5","id":"msg_011Ci6Kk93Xvfzau7Kf8mbno","type":"message","role":"assistant","content":[],"container":null,"stop_reason":null,"stop_sequence":null,"stop_details":null,"usage":{"input_tokens":2,"cache_creation_input_tokens":0,"cache_read_input_tokens":35792,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":0},"output_tokens":16,"service_tier":"standard","inference_geo":"global","speed":"standard"},"input_transformations":[],"diagnostics":null,"context_management":null}},"session_id":"id-3","parent_tool_use_id":null,"uuid":"id-14","ttft_ms":583,"thinking_display":"updates","api_message_id":"msg_011Ci6Kk93Xvfzau7Kf8mbno","user_message_uuid":"id-1","user_message_uuids":["id-1"],"owed_rows":[]}`), r.frame)

	if v := takeEvents(t, r.stdioProc, 1)[0]; v.TurnId != "4:u2" || !v.GetTurnLifecycle().GetStarted() {
		t.Fatal(v)
	}
}
func TestClaudeScopeIdentity(t *testing.T) {
	// claude/frames.jsonl:341,347,350. Also exercise a missing and a distinct agent id.
	const task = "a5ad2562a1ee80783"
	const tool = "toolu_01JWiD6ngPV6AJJBj3YW5AxB"
	const user = `{"type":"user","message":{"role":"user","content":[{"type":"text","text":"[Request interrupted by user]"}]},"parent_tool_use_id":"toolu_01JWiD6ngPV6AJJBj3YW5AxB","agent_id":"a5ad2562a1ee80783","session_id":"id-15","uuid":"id-16","timestamp":"2026-12-17T00:07:29.447Z","subagent_type":"general-purpose","task_description":"Run sleep 30"}`

	r := &claudeRun{stdioProc: testProc(t, io.Discard)}
	r.active = "root"
	r.scan(strings.NewReader(`{"type":"system","subtype":"task_started","task_id":"a5ad2562a1ee80783","run_id":"0mxqsvk44-6d6be117","tool_use_id":"toolu_01JWiD6ngPV6AJJBj3YW5AxB","description":"Run sleep 30","subagent_type":"general-purpose","is_backgrounded":true,"spawn_depth":1,"task_type":"local_agent","prompt":"Run the bash command `+"`"+`sleep 30`+"`"+` and nothing else. When it finishes, reply with one line: \"done\".","accepts_messages":true,"uuid":"id-17","session_id":"id-15","written_at":"2026-12-17T00:07:29.429Z"}`), r.frame)
	parentOnly := strings.Replace(user, task, "", 1)
	r.scan(strings.NewReader(parentOnly), r.frame)
	r.scan(strings.NewReader(strings.Replace(user, task, "other", 1)), r.frame)

	r.active = "successor"
	r.scan(strings.NewReader(`{"type":"system","subtype":"task_notification","task_id":"a5ad2562a1ee80783","run_id":"0mxqsvk44-6d6be117","tool_use_id":"toolu_01JWiD6ngPV6AJJBj3YW5AxB","status":"stopped","output_file":"/profile/tasks/a5ad2562a1ee80783.output","summary":"Run sleep 30","uuid":"id-18","session_id":"id-15","written_at":"2026-12-17T00:07:29.446Z"}
{"type":"user","message":{"role":"user","content":[{"type":"text","text":"[Request interrupted by user]"}]},"parent_tool_use_id":"toolu_01JWiD6ngPV6AJJBj3YW5AxB","agent_id":"a5ad2562a1ee80783","session_id":"id-15","uuid":"id-16","timestamp":"2026-12-17T00:07:29.447Z","subagent_type":"general-purpose","task_description":"Run sleep 30"}`), r.frame)
	r.scan(strings.NewReader(parentOnly), r.frame)

	r.frame(object{"type": "user", "message": object{"content": []any{object{"type": "tool_result", "tool_use_id": tool}}}})
	for _, parent := range []string{task, tool, "unknown"} {
		r.frame(object{"type": "control_request", "request_id": parent, "agent_id": parent, "request": object{"subtype": "can_use_tool", "tool_name": "Read"}})
		r.frame(object{"type": "control_cancel_request", "request_id": parent, "agent_id": parent})
	}
	e := takeEvents(t, r.stdioProc, 8)
	if e[0].GetToolCall().GetStatus() != progress || e[1].GetToolCall().GetStatus() != stopped || e[1].TurnId != "root" || e[1].ItemId != tool || len(r.pending) != 0 {
		t.Fatal(e)
	}
	for j, want := range []string{"root", "root", ""} {
		if q := e[2+j*2]; q.GetInteractionOpened() == nil || q.TurnId != want || e[3+j*2].GetInteractionResolved() == nil {
			t.Fatal(e)
		}
	}
}
func TestAgySubagents(t *testing.T) {
	// agy/frames.jsonl:53-60. The parent is still waiting after the launch acknowledgement.
	const call = "call_13974668591308113163"
	const launch = `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"id-19","update":{"sessionUpdate":"tool_call","toolCallId":"call_13974668591308113163","name":"invoke_subagent","args":{"Model":"flash_lite","Prompt":"Do not read files or search; immediately reply with the exact string SUBAGENT_42","Role":"Quick Responder","TypeName":"research"},"status":"in_progress","kind":"other","title":"Run invoke_subagent","rawInput":{"Model":"flash_lite","Prompt":"Do not read files or search; immediately reply with the exact string SUBAGENT_42","Role":"Quick Responder","TypeName":"research"}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"id-19","update":{"sessionUpdate":"tool_call_update","toolCallId":"call_13974668591308113163","name":"invoke_subagent","args":{"Model":"flash_lite","Prompt":"Do not read files or search; immediately reply with the exact string SUBAGENT_42","Role":"Quick Responder","TypeName":"research"},"status":"completed","kind":"other","title":"Run invoke_subagent","rawInput":{"Model":"flash_lite","Prompt":"Do not read files or search; immediately reply with the exact string SUBAGENT_42","Role":"Quick Responder","TypeName":"research"}}}}`
	r := testAgy(testProc(t, io.Discard))
	// Substitute the input ID for the capture's decimal prompt ID.
	if err := r.Submit(t.Context(), Input{ID: "parent"}); err != nil {
		t.Fatal(err)
	}
	// Insert a permission request without a name between the captured call and its acknowledgement.
	start, ack, _ := strings.Cut(launch, "\n")
	r.scan(strings.NewReader(start), r.frame)
	r.scan(strings.NewReader(`{"jsonrpc":"2.0","id":6,"method":"session/request_permission","params":{"toolCall":{"toolCallId":"`+call+`","kind":"other"},"options":[]}}`), r.frame)
	r.scan(strings.NewReader(ack), r.frame)

	e := takeEvents(t, r.stdioProc, 5)
	if !e[0].GetTurnLifecycle().GetStarted() || e[1].GetInputTaken().GetSubmissionId() != "parent" || e[2].ItemId != call || e[2].GetToolCall().GetToolName() != "agent" || e[2].GetToolCall().Summary != "Quick Responder" || e[2].GetToolCall().Status != progress || e[3].GetInteractionOpened().GetPermission().GetToolName() != "agent" || e[4].GetToolCall().Status != completed {
		t.Fatal(e)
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

	e = takeEvents(t, r.stdioProc, 5)
	if e[0].GetUsageUpdated().GetContextUsed() != 10283 || e[1].GetMessage().PartialOffset == nil || e[2].GetUsageUpdated().GetContextUsed() != 10443 || !strings.HasSuffix(e[3].GetMessage().GetText(), "SUBAGENT_42") || e[1].GetMessage().Text != e[3].GetMessage().Text || e[3].GetMessage().PartialOffset != nil || e[4].GetTurnLifecycle() == nil || len(r.tools) != 0 {
		t.Fatal(e)
	}
	r.active = "parent"
	r.scan(strings.NewReader(strings.Replace(launch, "completed", "failed", 1)), r.frame)

	if e := takeEvents(t, r.stdioProc, 2); e[1].GetToolCall().GetStatus() != failed {
		t.Fatal(e)
	}
}
func TestCodexSubagents(t *testing.T) {
	const parent = "id-20"

	r := &codexRun{stdioProc: testProc(t, io.Discard), rawTurn: parent, localTurn: "0:t1"}
	r.active = r.localTurn
	// codex/frames.jsonl:329,331,340,355,357,365,367,368,370,372. Interrupt has no completed activity.
	const child = "id-21"
	r.nativeID = "id-22"
	r.scan(strings.NewReader(`{"method":"item/started","params":{"item":{"type":"subAgentActivity","model":"gpt-6.2-sol","reasoningEffort":"low","id":"call_e115cd2bba61482f80fdbc3b8af3c0aa","kind":"started","agentThreadId":"id-21","agentPath":"/root/child","startedAtMs":1797466210777,"completedAtMs":null},"threadId":"id-22","turnId":"id-20","startedAtMs":1797466210777},"emittedAtMs":1797466210777}
{"method":"item/completed","params":{"item":{"type":"subAgentActivity","model":"gpt-6.2-sol","reasoningEffort":"low","id":"call_e115cd2bba61482f80fdbc3b8af3c0aa","kind":"started","agentThreadId":"id-21","agentPath":"/root/child","startedAtMs":1797466210777,"completedAtMs":1797466210777},"threadId":"id-22","turnId":"id-20","contentTokenCount":null,"completedAtMs":1797466210777},"emittedAtMs":1797466210778}
{"method":"turn/started","params":{"threadId":"id-21","turn":{"id":"id-23","clientTurnId":null,"rootTurnId":"id-20","items":[],"itemsView":"notLoaded","status":"inProgress","error":null,"startedAt":1797466210,"completedAt":null,"durationMs":null}},"emittedAtMs":1797466210783}
{"method":"turn/completed","params":{"threadId":"id-22","turn":{"id":"id-20","clientTurnId":null,"rootTurnId":"id-20","items":[{"type":"agentMessage","moderation":null,"id":"msg_09f1c3c07d8709e8016b232863bbe887d0aa360dea616abe24","text":"CHILD_LAUNCHED","phase":"final_answer","memoryCitation":null,"delivery":null,"questions":null,"startedAtMs":1797466211761,"completedAtMs":1797466211824}],"itemsView":"summary","status":"completed","error":null,"startedAt":1797466207,"completedAt":1797466211,"durationMs":4657}},"emittedAtMs":1797466211833}`), r.frame)

	e := takeEvents(t, r.stdioProc, 2)
	open := e[0].GetToolCall()
	if open.GetToolName() != "agent" || open.Summary != "/root/child" || open.Status != progress || e[0].TurnId != "0:t1" || e[0].ItemId != "call_e115cd2bba61482f80fdbc3b8af3c0aa" || e[1].GetTurnLifecycle() == nil || e[1].TurnId != e[0].TurnId || r.active != "" {
		t.Fatal(e)
	}
	r.scan(strings.NewReader(`{"method":"item/agentMessage/delta","params":{"threadId":"id-21","turnId":"id-23","itemId":"msg_0ddb3f06d46c1b14016b232864684487d093ba8bf8ef632ee9","delta":"I"},"emittedAtMs":1797466212432}
{"method":"item/completed","params":{"item":{"type":"agentMessage","moderation":null,"id":"msg_0ddb3f06d46c1b14016b232864684487d093ba8bf8ef632ee9","text":"I’ll run `+"`"+`sleep 30`+"`"+`.","phase":"commentary","memoryCitation":null,"delivery":null,"questions":null,"startedAtMs":1797466212432,"completedAtMs":1797466212827},"threadId":"id-21","turnId":"id-23","contentTokenCount":9,"completedAtMs":1797466212827},"emittedAtMs":1797466212828}
{"method":"item/started","params":{"item":{"type":"commandExecution","id":"exec-id-24","pluginId":null,"scriptPath":null,"command":"/bin/zsh -lc 'sleep 30'","cwd":"/work","processId":"75487","source":"unifiedExecStartup","status":"inProgress","commandActions":[{"type":"unknown","command":"sleep 30"}],"aggregatedOutput":null,"exitCode":null,"durationMs":null,"startedAtMs":1797466213402,"completedAtMs":null},"threadId":"id-21","turnId":"id-23","startedAtMs":1797466213402},"emittedAtMs":1797466213403}
{"method":"thread/tokenUsage/updated","params":{"threadId":"id-21","turnId":"id-23","tokenUsage":{"total":{"totalTokens":14934,"inputTokens":14890,"cachedInputTokens":13348,"cacheWriteInputTokens":0,"outputTokens":44,"reasoningOutputTokens":0},"last":{"totalTokens":14934,"inputTokens":14890,"cachedInputTokens":13348,"cacheWriteInputTokens":0,"outputTokens":44,"reasoningOutputTokens":0},"modelContextWindow":475000}},"emittedAtMs":1797466213406}
{"id":"cancel-running-5","result":{}}
{"method":"turn/completed","params":{"threadId":"id-21","turn":{"id":"id-23","clientTurnId":null,"rootTurnId":"id-20","items":[],"itemsView":"notLoaded","status":"interrupted","error":null,"startedAt":1797466210,"completedAt":1797466213,"durationMs":2626}},"emittedAtMs":1797466213408}`), r.frame)

	if end := takeEvents(t, r.stdioProc, 1)[0]; end.ItemId != e[0].ItemId || end.GetToolCall().GetStatus() != stopped || end.TurnId != e[0].TurnId || r.agentCalls[child].origin() != end.TurnId {
		t.Fatal(end)
	}
	// codex/frames.jsonl:179,188,215,217,220,222,223. The activity ends before the child's turn.
	const multiply = "id-25"
	r.active, r.nativeID = "parent", "id-26"
	r.scan(strings.NewReader(`{"method":"item/started","params":{"item":{"type":"subAgentActivity","model":"gpt-6.2-sol","reasoningEffort":"low","id":"call_808562558d114935ba1bf68a70638575","kind":"started","agentThreadId":"id-25","agentPath":"/root/multiply","startedAtMs":1797466109363,"completedAtMs":null},"threadId":"id-26","turnId":"id-27","startedAtMs":1797466109363},"emittedAtMs":1797466109363}
{"method":"turn/started","params":{"threadId":"id-25","turn":{"id":"id-28","clientTurnId":null,"rootTurnId":"id-27","items":[],"itemsView":"notLoaded","status":"inProgress","error":null,"startedAt":1797466109,"completedAt":null,"durationMs":null}},"emittedAtMs":1797466109369}
{"method":"item/agentMessage/delta","params":{"threadId":"id-25","turnId":"id-28","itemId":"msg_078fb8d3935cb892016b2327ff5eec87d0bb385ae00cd5ae9b","delta":"42"},"emittedAtMs":1797466111438}
{"method":"item/completed","params":{"item":{"type":"agentMessage","moderation":null,"id":"msg_078fb8d3935cb892016b2327ff5eec87d0bb385ae00cd5ae9b","text":"42","phase":"final_answer","memoryCitation":null,"delivery":null,"questions":null,"startedAtMs":1797466111438,"completedAtMs":1797466111477},"threadId":"id-25","turnId":"id-28","contentTokenCount":2,"completedAtMs":1797466111477},"emittedAtMs":1797466111478}
{"method":"item/started","params":{"item":{"type":"subAgentActivity","model":null,"reasoningEffort":null,"id":"subagent-completed-id-28","kind":"completed","agentThreadId":"id-25","agentPath":"/root/multiply","startedAtMs":1797466111482,"completedAtMs":null},"threadId":"id-26","turnId":"id-27","startedAtMs":1797466111482},"emittedAtMs":1797466111482}`), r.frame)
	r.scan(strings.NewReader(`{"method":"turn/completed","params":{"threadId":"id-25","turn":{"id":"id-28","clientTurnId":null,"rootTurnId":"id-27","items":[{"type":"agentMessage","moderation":null,"id":"msg_078fb8d3935cb892016b2327ff5eec87d0bb385ae00cd5ae9b","text":"42","phase":"final_answer","memoryCitation":null,"delivery":null,"questions":null,"startedAtMs":1797466111438,"completedAtMs":1797466111477}],"itemsView":"summary","status":"completed","error":null,"startedAt":1797466109,"completedAt":1797466111,"durationMs":2114}},"emittedAtMs":1797466111482}
{"method":"item/completed","params":{"item":{"type":"subAgentActivity","model":null,"reasoningEffort":null,"id":"subagent-completed-id-28","kind":"completed","agentThreadId":"id-25","agentPath":"/root/multiply","startedAtMs":1797466111482,"completedAtMs":1797466111482},"threadId":"id-26","turnId":"id-27","contentTokenCount":null,"completedAtMs":1797466111482},"emittedAtMs":1797466111482}`), r.frame)

	e = takeEvents(t, r.stdioProc, 2)
	if e[0].GetToolCall().GetStatus() != progress || e[1].GetToolCall().GetStatus() != completed || e[0].ItemId != e[1].ItemId || r.agentCalls[multiply].origin() != "parent" {
		t.Fatal(e)
	}
	// Replay codex/frames.jsonl:375,377,389 as a foreign thread. Only the root has a send receipt.
	r.scan(strings.NewReader(`{"method":"turn/started","params":{"threadId":"id-22","turn":{"id":"id-29","clientTurnId":null,"rootTurnId":"id-29","items":[],"itemsView":"notLoaded","status":"inProgress","error":null,"startedAt":1797466215,"completedAt":null,"durationMs":null}},"emittedAtMs":1797466215486}
{"method":"item/completed","params":{"item":{"type":"userMessage","id":"id-30","clientId":null,"content":[{"type":"text","text":"Reply with the exact text PARENT_ALIVE.","text_elements":[]}],"startedAtMs":1797466215493,"completedAtMs":1797466215493},"threadId":"id-22","turnId":"id-29","contentTokenCount":null,"completedAtMs":1797466215493},"emittedAtMs":1797466215494}
{"method":"turn/completed","params":{"threadId":"id-22","turn":{"id":"id-29","clientTurnId":null,"rootTurnId":"id-29","items":[{"type":"agentMessage","moderation":null,"id":"msg_09f1c3c07d8709e8016b2328684cf887d0ba76b3c1e9a6ba53","text":"PARENT_ALIVE","phase":"final_answer","memoryCitation":null,"delivery":null,"questions":null,"startedAtMs":1797466216332,"completedAtMs":1797466216391}],"itemsView":"summary","status":"completed","error":null,"startedAt":1797466215,"completedAt":1797466216,"durationMs":910}},"emittedAtMs":1797466216396}`), r.frame)

	takeEvents(t, r.stdioProc, 0)
	// codex/frames.jsonl:190,199,202,253,259,263. A follow-up reopens the interrupted thread.
	const runner = "id-31"
	r.nativeID = "id-32"
	r.scan(strings.NewReader(`{"method":"item/started","params":{"item":{"type":"subAgentActivity","model":"gpt-6.2-sol","reasoningEffort":"low","id":"call_b6dfacdc3f9d4bb48fc89f236c6da038","kind":"started","agentThreadId":"id-31","agentPath":"/root/sleep_runner","startedAtMs":1797466109559,"completedAtMs":null},"threadId":"id-32","turnId":"id-33","startedAtMs":1797466109559},"emittedAtMs":1797466109559}
{"method":"turn/started","params":{"threadId":"id-31","turn":{"id":"id-34","clientTurnId":null,"rootTurnId":"id-33","items":[],"itemsView":"notLoaded","status":"inProgress","error":null,"startedAt":1797466109,"completedAt":null,"durationMs":null}},"emittedAtMs":1797466109564}
{"method":"turn/completed","params":{"threadId":"id-31","turn":{"id":"id-34","clientTurnId":null,"rootTurnId":"id-33","items":[],"itemsView":"notLoaded","status":"interrupted","error":null,"startedAt":1797466109,"completedAt":1797466109,"durationMs":3}},"emittedAtMs":1797466109567}
{"method":"item/started","params":{"item":{"type":"subAgentActivity","model":null,"reasoningEffort":null,"id":"call_d55c7981fe4c4e88abd8db9778dccba9","kind":"interacted","agentThreadId":"id-31","agentPath":"/root/sleep_runner","startedAtMs":1797466174604,"completedAtMs":null},"threadId":"id-32","turnId":"id-33","startedAtMs":1797466174604},"emittedAtMs":1797466174604}
{"method":"turn/started","params":{"threadId":"id-31","turn":{"id":"id-35","clientTurnId":null,"rootTurnId":"id-33","items":[],"itemsView":"notLoaded","status":"inProgress","error":null,"startedAt":1797466174,"completedAt":null,"durationMs":null}},"emittedAtMs":1797466174615}
{"method":"item/started","params":{"item":{"type":"commandExecution","id":"exec-id-36","pluginId":null,"scriptPath":null,"command":"/bin/zsh -lc 'sleep 30'","cwd":"/work","processId":"74055","source":"unifiedExecStartup","status":"inProgress","commandActions":[{"type":"unknown","command":"sleep 30"}],"aggregatedOutput":null,"exitCode":null,"durationMs":null,"startedAtMs":1797466176655,"completedAtMs":null},"threadId":"id-31","turnId":"id-35","startedAtMs":1797466176655},"emittedAtMs":1797466176656}`), r.frame)

	e = takeEvents(t, r.stdioProc, 3)
	if e[0].GetToolCall().GetStatus() != progress || e[1].GetToolCall().GetStatus() != stopped || e[2].GetToolCall().GetStatus() != progress || e[2].ItemId == e[0].ItemId || r.agentCalls[runner].itemID != e[2].ItemId {
		t.Fatal(e)
	}
	r.active = "next"
	for j, thread := range []string{child, runner, "unknown"} {
		r.frame(object{"id": j, "method": "item/tool/requestUserInput", "params": object{"threadId": thread}})
	}
	e = takeEvents(t, r.stdioProc, 3)
	if e[0].TurnId != "0:t1" || e[1].TurnId != "parent" || e[2].TurnId != "" {
		t.Fatal(e)
	}
}

func TestPartialUTF8(t *testing.T) {
	p := testProc(t, io.Discard)
	for _, text := range []string{"a", "界", "é"} {
		p.message("turn", "item", text, assistant, true)
	}
	m := takeEvents(t, p, 1)[0].GetMessage()
	if m.Text != "a界é" || m.PartialOffset == nil || *m.PartialOffset != 0 {
		t.Fatal(m)
	}
	p.message("turn", "item", "字", assistant, true)
	k := block{"item", assistant}
	p.offsets[k]++
	p.message("turn", "item", "gap", assistant, true)
	if m := takeEvents(t, p, 1)[0].GetMessage(); m.Text != "字" || *m.PartialOffset != 6 {
		t.Fatal(m)
	}
	p.offsets[k] = 32<<20 - 1
	p.message("turn", "item", "é", assistant, true)
	p.message("turn", "item", "a", assistant, true)
	takeEvents(t, p, 0)
	if p.offsets[k] != (32<<20)+1 {
		t.Fatal(p.offsets)
	}
	p.message("turn", "item", "durable", assistant, false)
	if m := takeEvents(t, p, 1)[0].GetMessage(); m.PartialOffset != nil || m.Text != "durable" {
		t.Fatal(m)
	}
}
func TestAgyOpening(t *testing.T) {
	for _, n := range []int{0, 1, -1} {
		var r *agyRun
		r = testAgy(testProc(t, writeFunc(func(b []byte) (int, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			if _, ok := r.calls.Load("prompt"); ok || r.ownerRPC != "" || r.staged == nil {
				t.Fatal("speculative publication")
			}
			r.frame(object{"method": "session/update", "params": object{"update": object{"sessionUpdate": "agent_message_chunk", "content": object{"text": "one"}}}})
			r.frame(rpcResult("prompt")(object{"stopReason": "end_turn"}))
			takeEvents(t, r.stdioProc, 0)
			if n < 0 {
				return len(b), nil
			}
			return n, io.ErrClosedPipe
		})))
		err := r.Submit(t.Context(), Input{ID: "prompt", Text: "hello"})
		if r.ownerRPC != "" || r.active != "" || r.staged != nil {
			t.Fatal("staged frames left behind")
		}
		if n >= 0 {
			if !errors.Is(err, io.ErrClosedPipe) || Proven(err) != (n == 0) || r.life.Err() == nil {
				t.Fatal(n, err)
			}
			takeEvents(t, r.stdioProc, 0)
		} else {
			e := takeEvents(t, r.stdioProc, 5)
			if err != nil || !e[0].GetTurnLifecycle().GetStarted() || e[1].GetInputTaken().GetSubmissionId() != "prompt" || e[2].GetMessage().PartialOffset == nil || e[3].GetMessage().GetText() != "one" || e[4].GetTurnLifecycle() == nil {
				t.Fatal(err, e)
			}
		}
	}
}
func TestAgyNoOpening(t *testing.T) {
	for _, reason := range []string{"cancelled", "refusal", "max_tokens", "max_turn_requests", "", "unknown", "error"} {
		r := testAgy(testProc(t, io.Discard))
		if err := r.Submit(t.Context(), Input{ID: "p"}); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := r.Cancel(t.Context(), "p"); err != nil || r.cancelling {
				t.Fatal(err)
			}
		}
		r.frame(object{"method": "session/update", "params": object{"update": object{"sessionUpdate": "tool_call_update", "toolCallId": "prior"}}})
		m := rpcResult("p")(object{"stopReason": reason})
		if reason == "error" {
			m = object{"id": "p", "error": object{"code": -1}}
		}
		r.frame(m)
		if e := takeEvents(t, r.stdioProc, 1)[0]; e.GetInputRefused().GetSubmissionId() != "p" || e.GetInputRefused().Reason == "" || r.active != "" || r.ownerRPC != "" {
			t.Fatal(reason, e)
		}
	}
}
func TestCodexTakeAtReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer
		r := &codexRun{stdioProc: testProc(t, &out)}
		r.run = 7
		if r.mapTurn("") != "" {
			t.Fatal("empty turn")
		}
		for _, test := range []struct{ id, turn string }{{"first", "7:t1"}, {"second", "7:t2"}} {
			done := asyncErr(func() error { return r.Submit(t.Context(), Input{ID: test.id, Text: "go"}) })
			m := nextWrite(t, &out)
			r.frame(object{"method": "item/tool/requestUserInput", "id": 1, "params": object{"turnId": "same", "questions": []any{object{"question": "choice"}}}})
			r.frame(codexTurn("turn/started", "same", "inProgress"))
			r.frame(codexTurn("turn/completed", "same", "completed"))
			r.frame(rpcResult(m["id"])(object{"turn": object{"id": "same"}}))
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			e := takeEvents(t, r.stdioProc, 4)
			for _, v := range e {
				if v.TurnId != test.turn {
					t.Fatal(e)
				}
			}
			if e[0].GetInteractionOpened() == nil || !e[1].GetTurnLifecycle().GetStarted() || e[2].GetTurnLifecycle() == nil || e[3].GetInputTaken().GetSubmissionId() != test.id || r.active != "" {
				t.Fatal(e)
			}
			r.frame(object{"method": "serverRequest/resolved", "params": object{"requestId": 1}})
			takeEvents(t, r.stdioProc, 1)
		}
		for _, code := range []int{-32600, -1, 0} {
			done := asyncErr(func() error { return r.Submit(t.Context(), Input{ID: "refuse"}) })
			id := nextWrite(t, &out)["id"]
			if code == 0 {
				r.frame(rpcResult(id)(object{"turn": object{}}))
			} else {
				r.frame(object{"id": id, "error": object{"code": code, "message": "bad"}})
			}
			err := <-done
			if err == nil || Proven(err) {
				t.Fatal(err)
			}
			if code == -32600 {
				checkCode(t, err, pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT)
				if e := takeEvents(t, r.stdioProc, 1)[0]; e.GetInputRefused().GetSubmissionId() != "refuse" || e.GetInputRefused().Reason != "bad" {
					t.Fatal(e)
				}
			} else {
				takeEvents(t, r.stdioProc, 0)
			}
		}
	})
}
func TestNativeIdentity(t *testing.T) {
	large := strings.Repeat("n", 257)
	for _, v := range []struct {
		resume, id string
		valid      bool
	}{{"", "", false}, {"", large, false}, {large, large, true}, {"one", "two", false}, {"", "one", true}} {
		p := testProc(t, io.Discard)
		p.sessionID = "s"
		p.resumeID = v.resume
		called := false
		p.onBind = func(id string) error {
			called = true
			if p.nativeID != "" || id != v.id {
				t.Fatal(id)
			}
			return nil
		}
		if err := p.bind(v.id); (err == nil) != v.valid || called != v.valid {
			t.Fatal(v, err)
		}
		if !v.valid {
			takeEvents(t, p, 0)
			continue
		}
		e := takeEvents(t, p, 1)[0]
		if e.WorkerSeq != 1 || e.GetNativeIdBound() == nil || p.nativeID != v.id || (e.GetNativeIdBound().NativeId == "") != (v.resume != "") {
			t.Fatal(v, e)
		}
	}
}

func TestFormIdentifiersAndOtherText(t *testing.T) {
	for _, free := range []string{"", "o0", "arbitrary"} {
		var out bytes.Buffer
		p := testProc(t, &out)
		long := strings.Repeat("user", 500)
		value := strings.Repeat("choice", 200)
		plain := object{"type": "string"}
		option := object{"type": "string", "enum": []any{value}}
		schema := object{"properties": object{long: option, long + "_other": plain, long + "_other_other": plain, "a": plain, "a_other": option, "a_other_other": plain}}
		i, respond := form(1, schema, "choose", true)
		p.ask(1, "old", i, respond)
		q := takeEvents(t, p, 1)[0].GetInteractionOpened()
		if len(q.GetQuestion().GetItems()) != 4 {
			t.Fatal(q)
		}
		for n, item := range q.GetQuestion().Items {
			if item.Id != []string{"q0", "q1", "q2", "q3"}[n] || !item.AllowOther {
				t.Fatal(item)
			}
			if n == 1 || n == 2 {
				if len(item.Options) != 1 || item.Options[0].Value != "o0" {
					t.Fatal(item)
				}
			}
		}
		a := &pb.InteractionAnswer{Kind: &pb.InteractionAnswer_QuestionAnswers{QuestionAnswers: &pb.QuestionAnswerMap{Answers: map[string]*pb.QuestionAnswer{
			"q0": {OtherText: new("")}, "q1": {SelectedOptionIds: []string{"o0"}}, "q2": {OtherText: &free}, "q3": {OtherText: new("independent")},
		}}}}
		if err := p.Answer(t.Context(), q.ProviderRequestId, a); err != nil {
			t.Fatal(err)
		}
		reply, err := decodeSingleObject(out.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		want := object{"a": "", "a_other": value, long + "_other": free, long + "_other_other": "independent"}
		if got := obj(reply["result"])["content"]; jsonText(got) != jsonText(want) {
			t.Fatal(got)
		}
	}
}

func TestBeforeBindOnWake(t *testing.T) {
	for _, name := range []string{"codex", "agy", "claude"} {
		p := testProc(t, io.Discard)
		p.sessionID, p.resumeID = "s", "native"
		_, frame := testProvider(name, p)
		switch name {
		case "codex":
			frame(object{"method": "turn/completed", "params": object{"threadId": "foreign", "turn": object{"id": "old"}}})
			if p.life.Err() != nil {
				t.Fatal("foreign turn closed wake")
			}
			frame(codexTurn("turn/completed", "early", "completed"))
		case "claude":
			frame(object{"type": "control_request", "agent_id": "child", "request_id": "q", "request": object{"subtype": "can_use_tool"}})
		case "agy":
			frame(object{"method": "session/update", "params": object{"sessionId": "foreign", "update": object{"sessionUpdate": "tool_call"}}})
			if p.life.Err() != nil {
				t.Fatal("foreign session closed wake")
			}
			frame(object{"method": "session/request_permission", "id": 1, "params": object{"sessionId": "native"}})
		}
		if p.life.Err() == nil || p.openErr == nil || p.nativeID != "" {
			t.Fatal(name, "accepted before binding")
		}
		takeEvents(t, p, 0)
	}
}
func TestAgyOpenBeforeConfiguration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer
		r := testAgy(testProc(t, &out))
		r.sessionID, r.resumeID = "session", "native"
		done := asyncErr(func() error {
			return r.open(t.Context(), StartConfig{SessionID: r.sessionID, ResumeNativeId: r.resumeID, Model: "second", Effort: "high"})
		})
		for _, method := range []string{"initialize", "authenticate", "session/resume"} {
			m := nextWrite(t, &out)
			if m["method"] != method {
				t.Fatal(m)
			}
			if method == "session/resume" {
				for _, title := range []string{"keep", ""} {
					r.frame(object{"method": "session/update", "params": object{"sessionId": "native", "update": object{"sessionUpdate": "session_info_update", "title": title}}})
				}
			}
			r.frame(rpcResult(m["id"])(object{"sessionId": "native", "configOptions": []any{object{"id": "model", "category": "model", "currentValue": "first"}}}))
		}
		if err := <-done; err != nil || out.Len() != 0 {
			t.Fatal(err, out.String())
		}
		e := takeEvents(t, r.stdioProc, 2)
		if e[0].GetNativeIdBound() == nil || e[0].GetNativeIdBound().NativeId != "" || e[1].GetTitleUpdated().GetTitle() != "keep" {
			t.Fatal(e)
		}
	})
}

func TestNormalizedLargeInteraction(t *testing.T) {
	text := strings.Repeat("a", (8<<20)-(16<<10))
	for method, params := range map[string]object{
		"mcpServer/elicitation/request": {"requestedSchema": object{"properties": object{"q": object{"enum": []any{text}}}}},
		"item/tool/requestUserInput":    {"questions": []any{object{"question": text}}},
	} {
		synctest.Test(t, func(t *testing.T) {
			var out bytes.Buffer
			r := &codexRun{stdioProc: testProc(t, &out)}
			r.frame(object{"id": "q", "method": method, "params": params})
			synctest.Wait()
			q := takeEvents(t, r.stdioProc, 1)[0].GetInteractionOpened()
			items := q.GetQuestion().GetItems()
			if len(items) != 1 || items[0].Id != "q0" || proto.Size(q) > 15<<20 || len(r.pending) != 1 || out.Len() != 0 {
				t.Fatalf("%s: pending=%d bytes=%d reply=%q", method, len(r.pending), proto.Size(q), out.String())
			}
			if method == "item/tool/requestUserInput" {
				if items[0].Prompt != text {
					t.Fatal("truncated question")
				}
			} else if opts := items[0].Options; len(opts) != 1 || opts[0].Value != "o0" || opts[0].Label != text[:160] {
				t.Fatal("incorrect normalized option")
			}
		})
	}
}

func TestPermissionCorrelation(t *testing.T) {
	for _, id := range []string{"sha256:literal", strings.Repeat("x", 257)} {
		r := testAgy(testProc(t, io.Discard))
		r.active = "turn"
		tool := object{"toolCallId": id, "sessionUpdate": "tool_call", "name": "read_file"}
		r.frame(object{"method": "session/update", "params": object{"update": tool}})
		r.frame(object{"method": "session/request_permission", "id": 1, "params": object{"toolCall": tool}})
		batch := takeEvents(t, r.stdioProc, 2)
		want := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(id)))
		if batch[0].GetToolCall() == nil || batch[0].ItemId != want || batch[1].GetInteractionOpened().GetPermission().GetToolCallId() != want {
			t.Fatal(batch)
		}
	}
}

func TestAgyEndTurnWithoutChunks(t *testing.T) {
	r := testAgy(testProc(t, io.Discard))
	if err := r.Submit(t.Context(), Input{ID: "q", Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	r.frame(rpcResult("q")(object{"stopReason": "end_turn"}))
	e := takeEvents(t, r.stdioProc, 3)
	end := e[2].GetTurnLifecycle()
	if !e[0].GetTurnLifecycle().GetStarted() || e[1].GetInputTaken().GetSubmissionId() != "q" || end == nil || end.Started || end.Failed || end.Stopped || r.active != "" || r.ownerRPC != "" {
		t.Fatal(e)
	}
	for _, v := range e {
		if v.TurnId != "q" {
			t.Fatal(v)
		}
	}
}

func TestAgyEmptyConst(t *testing.T) {
	for n, want := range []string{"", "Blue", "absent"} {
		var out bytes.Buffer
		r := testAgy(testProc(t, &out))
		choices := []any{object{"const": "", "title": "Blue"}, object{"const": "Blue", "title": "Label"}, object{"title": "absent"}}
		r.frame(object{"method": "elicitation/create", "id": 1, "params": object{"requestedSchema": object{"properties": object{"color": object{"oneOf": choices}}}}})
		q := takeEvents(t, r.stdioProc, 1)[0].GetInteractionOpened()
		answer := &pb.InteractionAnswer{Kind: &pb.InteractionAnswer_QuestionAnswers{QuestionAnswers: &pb.QuestionAnswerMap{Answers: map[string]*pb.QuestionAnswer{"q0": {SelectedOptionIds: []string{fmt.Sprintf("o%d", n)}}}}}}
		if err := r.Answer(t.Context(), q.ProviderRequestId, answer); err != nil {
			t.Fatal(err)
		}
		reply, err := decodeSingleObject(out.Bytes())
		if err != nil || obj(obj(reply["result"])["content"])["color"] != want {
			t.Fatalf("want %q, got %s (%v)", want, out.String(), err)
		}
	}
}

func TestNegativeUsage(t *testing.T) {
	for _, provider := range []string{"agy", "codex"} {
		t.Run(provider, func(t *testing.T) {
			p := testProc(t, io.Discard)
			_, frame := testProvider(provider, p)
			for _, pair := range [][2]int{{-1, 10}, {5, -1}, {0, 0}, {5, 10}} {
				used, size := pair[0], pair[1]
				if provider == "agy" {
					frame(object{"method": "session/update", "params": object{"update": object{"sessionUpdate": "usage_update", "used": used, "size": size}}})
				} else {
					frame(object{"method": "thread/tokenUsage/updated", "params": object{"tokenUsage": object{"last": object{"totalTokens": used}, "modelContextWindow": size}}})
				}
				if used < 0 || size < 0 {
					takeEvents(t, p, 0)
					continue
				}
				u := takeEvents(t, p, 1)[0].GetUsageUpdated()
				if u == nil || u.ContextUsed != int64(used) || u.ContextSize != int64(size) {
					t.Fatal(u)
				}
			}
		})
	}
}

func TestAnonymousAgentCorrelation(t *testing.T) {
	p := testProc(t, io.Discard)
	r := &codexRun{stdioProc: p}
	for _, id := range []string{"", "call"} {
		r.frame(object{"method": "item/started", "params": object{"item": object{"type": "subAgentActivity", "id": id, "kind": "started"}}})
	}
	c := &claudeRun{stdioProc: p}
	c.frame(object{"type": "assistant", "message": object{"content": []any{object{"type": "tool_use", "name": "Agent"}}}})
	if _, ok := p.agentCalls[""]; ok {
		t.Fatal("anonymous agents share an index")
	}
}

func TestExitDrainsScannerAndWriter(t *testing.T) {
	for _, hold := range []string{"scanner", "writer"} {
		t.Run(hold, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var r stdioProc
			scanned, written, removed := make(chan struct{}), make(chan struct{}), make(chan struct{})
			release, unblock := context.WithCancel(ctx)
			defer unblock()
			c := StartConfig{Profile: Profile{Binary: "/bin/sh", Journal: func(int) (func(), error) { return func() { close(removed) }, nil }}}
			if err := r.spawn(ctx, c, "", "", []string{"-c", `read -r line; echo '{}'`}, nil, nil, func(object) {
				close(scanned)
				if hold == "scanner" {
					<-release.Done()
				}
				r.message("turn", "i", "last", assistant, false)
			}, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(r.Close)
			result := make(chan error, 1)
			go func() {
				result <- r.writeFrame(ctx, fixed(object{}), func(ok bool) {
					close(written)
					if hold == "writer" {
						<-release.Done()
					}
				})
			}()
			for _, ch := range []<-chan struct{}{written, scanned, r.life.Done()} {
				select {
				case <-ch:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			select {
			case <-removed:
				t.Fatalf("journal released before %s drained", hold)
			case <-time.After(100 * time.Millisecond):
			}
			unblock()
			if err := <-result; err != nil {
				t.Fatal(err)
			}
			var events []*pb.SessionEvent
			for batch := range r.Events() {
				events = append(events, batch...)
			}
			if len(events) != 2 || events[0].GetMessage().GetText() != "last" || !events[1].GetSessionExited().GetOk() {
				t.Fatal(events)
			}
		})
	}
}
