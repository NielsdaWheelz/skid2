package driver

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	"google.golang.org/protobuf/proto"
)

func TestToolNormalization(t *testing.T) {
	for input, want := range map[string]string{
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
		if got := summarizeInput(tc.input); got != tc.want {
			t.Errorf("%v: got %q, want %q", tc.input, got, tc.want)
		}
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

func TestLimitQuota(t *testing.T) {
	q := new(pb.ProfileQuota)
	limitQuota(q, 101, -1)
	if q.GetRemainingPercent() != 100 || q.RefillAtUnixMs != 0 {
		t.Fatal(q)
	}
	limitQuota(q, -1, 15)
	limitQuota(q, 40, 20)
	if q.RemainingPercent == nil || *q.RemainingPercent != 0 || q.RefillAtUnixMs != 15 {
		t.Fatal(q)
	}
}

func TestClaudeQuota(t *testing.T) {
	for _, tc := range []struct {
		limits    string
		remaining float64
		reset     int64
	}{
		{`"five_hour":{"utilization":30,"resets_at":"2026-01-01T00:00:00Z"}`, 70, 1767225600000},
		{`"seven_day":{"utilization":81.625,"resets_at":"2026-01-01T00:00:00+00:60"}`, 18.375, 0},
		{`"model_scoped":[{"display_name":"Fable 5","utilization":30},{"display_name":"Fablet","utilization":100}]`, 70, 0},
		{`"five_hour":null,"seven_day":{"utilization":25},"model_scoped":[{"display_name":"Fable","utilization":100}]`, 0, 0},
	} {
		var limits object
		dec := json.NewDecoder(strings.NewReader("{" + tc.limits + "}"))
		dec.UseNumber()
		if err := dec.Decode(&limits); err != nil {
			t.Fatal(err)
		}
		q, err := parseClaudeQuota(object{"rate_limits_available": true, "rate_limits": limits})
		if err != nil || q.RemainingPercent == nil || *q.RemainingPercent != tc.remaining || q.RefillAtUnixMs != tc.reset {
			t.Fatal(tc, q, err)
		}
	}
	for _, value := range []any{nil, "2", json.Number("-1"), json.Number("101")} {
		q, err := parseClaudeQuota(object{"rate_limits_available": true, "rate_limits": object{"five_hour": object{"utilization": value}}})
		if err != nil || q.RemainingPercent != nil {
			t.Fatal(value, q, err)
		}
	}
	if _, err := parseClaudeQuota(object{"rate_limits_available": true}); err == nil {
		t.Fatal("accepted missing rate limits")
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
