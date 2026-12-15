package driver

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
)

func claudeControl(id, subtype string, body object) object {
	body["subtype"] = subtype
	return object{"type": "control_request", "request_id": id, "request": body}
}

func claudeOpen(ctx context.Context, r *run, c StartConfig) error {
	_, err := r.call(ctx, "initialize", object{}, nil, func(object) error { return r.bind(c.NativeID) })
	return err
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func claudeSend(ctx context.Context, r *run, m TurnInput, blocks []object, _ string) (string, error) {
	model, effort := cmp.Or(m.Model, r.Model), m.Effort
	if model == r.Model {
		effort = cmp.Or(effort, r.Effort)
	}
	if model != r.Model || r.desync {
		if _, err := r.call(ctx, "set_model", object{"model": nullable(model)}, nil); err != nil {
			return "", err
		}
		r.desync = true
	}
	if r.desync || effort != r.Effort {
		if _, err := r.call(ctx, "apply_flag_settings", object{"settings": object{"effortLevel": nullable(effort)}}, nil); err != nil {
			return "", err
		}
		r.desync = true
	}
	id := uuid.NewString()
	r.mu.Lock()
	r.queued = append(r.queued, id)
	r.mu.Unlock()
	err := r.writeFrame(ctx, object{"type": "user", "uuid": id, "message": object{"role": "user", "content": blocks}})
	if err != nil {
		r.mu.Lock()
		r.queued = slices.DeleteFunc(r.queued, func(s string) bool { return s == id })
		r.mu.Unlock()
		return "", err
	}
	r.Model, r.Effort, r.desync = model, effort, false
	return id, nil
}

func claudeToolSummary(input object) string {
	for _, key := range []string{"command", "file_path", "path", "pattern", "query", "url", "description", "prompt"} {
		if s := strings.Join(strings.Fields(str(input[key])), " "); s != "" {
			return strings.ToValidUTF8(s[:min(len(s), 160)], "")
		}
	}
	return ""
}

func claudeFrame(r *run, m object) {
	kind, item, reqID := str(m["type"]), str(m["uuid"]), str(m["request_id"])
	req := obj(m["request"])
	output := slices.Contains([]string{"assistant", "user", "stream_event", "result"}, kind)
	if output && (m["isReplay"] == true || str(m["parent_tool_use_id"]) != "" || str(m["agent_id"]) != "") {
		return
	}
	permission := kind == "control_request" && req["subtype"] == "can_use_tool"
	if r.active == "" && len(r.queued) > 0 && (output || permission) {
		r.turn(r.queued[0], true)
		r.queued = r.queued[1:]
	}
	switch kind {
	case "control_cancel_request":
		r.resolved(reqID, pb.InteractionDisposition_INTERACTION_DISPOSITION_CANCELLED)
	case "system":
		if id := str(m["session_id"]); m["subtype"] == "init" && id != "" && id != r.NativeID {
			r.fail(fmt.Errorf("claude reported session %q, expected %q", id, r.NativeID))
			r.halt()
		}
		if title, ok := m["title"].(string); ok && m["subtype"] == "session_title_changed" {
			r.emit(&pb.SessionEvent{Payload: &pb.SessionEvent_TitleUpdated{TitleUpdated: &pb.TitleUpdatedEvent{Title: title}}})
		}
	case "control_request":
		if permission {
			claudeAsk(r, reqID, req)
		} else {
			msg := fmt.Sprintf("unsupported control request %q", str(req["subtype"]))
			r.reply(object{"type": "control_response", "response": object{"subtype": "error", "request_id": reqID, "error": msg}})
		}
	case "assistant", "user", "stream_event":
		blocks := arr(obj(m["message"])["content"])
		partial := kind == "stream_event"
		if partial {
			blocks = []any{obj(m["event"])["delta"]}
		}
		var texts []string
		for _, v := range blocks {
			b := obj(v)
			switch strings.TrimSuffix(str(b["type"]), "_delta") {
			case "text":
				if kind != "user" {
					text := str(b["text"])
					texts = append(texts, text)
					r.message(r.active, item, text, pb.MessageRole_MESSAGE_ROLE_ASSISTANT, partial)
				}
			case "thinking":
				r.message(r.active, item, str(b["thinking"]), pb.MessageRole_MESSAGE_ROLE_THOUGHT, partial)
			case "tool_use":
				id, name := str(b["id"]), str(b["name"])
				summary := claudeToolSummary(obj(b["input"]))
				r.tools[id] = [2]string{name, summary}
				r.tool(r.active, id, name, summary, b["input"], pb.ToolCallStatus_TOOL_CALL_STATUS_IN_PROGRESS)
			case "tool_result":
				id := str(b["tool_use_id"])
				status := pb.ToolCallStatus_TOOL_CALL_STATUS_COMPLETED
				if b["is_error"] == true {
					status = pb.ToolCallStatus_TOOL_CALL_STATUS_FAILED
				}
				t := r.tools[id]
				r.tool(r.active, id, t[0], t[1], b["content"], status)
			}
		}
		if !partial && len(texts) > 0 {
			r.lastText = strings.Join(texts, "\n")
		}
	case "result":
		result, subtype, problems := str(m["result"]), str(m["subtype"]), arr(m["errors"])
		if m["is_error"] == true || (subtype != "" && subtype != "success") || len(problems) > 0 {
			r.fail(errors.New(strings.TrimSpace(subtype + " " + result + " " + fmt.Sprintln(problems...))))
		} else if result != "" && result != r.lastText {
			r.message(r.active, item, result, pb.MessageRole_MESSAGE_ROLE_ASSISTANT, false)
		}
		if u := obj(m["usage"]); u != nil {
			r.emit(&pb.SessionEvent{TurnId: r.active, Payload: &pb.SessionEvent_UsageUpdated{UsageUpdated: &pb.UsageUpdatedEvent{
				InputTokens: int64(num(u["input_tokens"])), OutputTokens: int64(num(u["output_tokens"])),
				CachedTokens: int64(num(u["cache_read_input_tokens"]) + num(u["cache_creation_input_tokens"])),
			}}})
		}
		r.lastText = ""
		clear(r.tools)
		if r.active != "" {
			r.turn(r.active, false)
		}
		// Claude can fold multiple user messages into the same model turn.
		consumed := arr(m["user_message_uuids"])
		r.queued = slices.DeleteFunc(r.queued, func(id string) bool { return slices.Contains(consumed, any(id)) })
	}
}

func claudeAsk(r *run, id string, req object) {
	input, tool := object{}, str(req["tool_name"])
	maps.Copy(input, obj(req["input"]))
	i := &pb.Interaction{IsBlocking: true}
	deny := object{"behavior": "deny", "message": "user declined"}
	allow := object{"behavior": "allow", "updatedInput": input}
	switch tool {
	case "AskUserQuestion":
		i.Kind = &pb.Interaction_Question{Question: questionItems(arr(input["questions"]))}
	case "ExitPlanMode":
		i.Kind = &pb.Interaction_PlanExit{PlanExit: &pb.PlanExitPrompt{PlanMarkdown: str(input["plan"])}}
	default:
		p := &pb.PermissionPrompt{ToolName: tool, Summary: str(req["description"]), RawInputJson: jsonText(input)}
		choices := []permissionChoice{{"allow_once", "allow once", "allow_once", allow}}
		if suggestions := arr(req["permission_suggestions"]); len(suggestions) > 0 {
			always := maps.Clone(allow)
			always["updatedPermissions"] = suggestions
			choices = append(choices, permissionChoice{"allow_always", "allow always", "allow_always", always})
		}
		choices = append(choices, permissionChoice{"reject_once", "reject once", "reject_once", deny})
		r.permission(id, p, choices, deny)
		return
	}
	r.ask(id, i, deny, func(a *pb.InteractionAnswer) (object, error) {
		plan, hasPlan := a.GetKind().(*pb.InteractionAnswer_ApprovePlan)
		switch {
		case i.GetQuestion() != nil && a.GetQuestionAnswers() != nil:
			answers := map[string]string{}
			for _, q := range i.GetQuestion().Items {
				values := a.GetQuestionAnswers().Answers[q.Id].GetValues()
				if len(values) == 0 {
					return nil, fmt.Errorf("missing answer for %q", q.Id)
				}
				answers[q.Prompt] = strings.Join(values, ", ")
			}
			input["answers"] = answers
			return allow, nil
		case i.GetPlanExit() != nil && hasPlan:
			if !plan.ApprovePlan {
				return deny, nil
			}
			return allow, nil
		}
		return nil, errors.New("invalid claude interaction answer")
	})
}

func claudeModels(ctx context.Context, r *run) ([]*pb.ModelInfo, error) {
	init, err := r.call(ctx, "initialize", object{}, nil)
	if err != nil {
		return nil, err
	}
	acct := obj(init["account"])
	if acct["tokenSource"] == "none" || (str(acct["tokenSource"]) == "" && str(acct["email"]) == "") {
		return nil, &RefusalError{pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED, "claude requires sign-in"}
	}
	rows := arr(init["models"])
	recommended, aliases := "", false
	for _, raw := range rows {
		row := obj(raw)
		if id := str(row["value"]); id == "default" {
			recommended = str(row["resolvedModel"])
		} else if id != "" && !strings.HasPrefix(id, "claude-") {
			aliases = true
		}
	}
	var models []*pb.ModelInfo
	seen := map[string]bool{"": true, "default": true}
	for _, raw := range rows {
		row := obj(raw)
		id := str(row["value"])
		if seen[id] || (aliases && strings.HasPrefix(id, "claude-")) {
			continue
		}
		seen[id] = true
		m := &pb.ModelInfo{Id: id, Label: cmp.Or(str(row["displayName"]), id), IsDefault: cmp.Or(str(row["resolvedModel"]), id) == recommended}
		if row["supportsEffort"] != false {
			for _, e := range arr(row["supportedEffortLevels"]) {
				addEffort(m, str(e))
			}
		}
		models = append(models, m)
	}
	return models, nil
}

func claudeQuota(ctx context.Context, p Profile) ([]*pb.QuotaMeter, error) {
	home, homeErr := os.UserHomeDir()
	if err := ctx.Err(); err != nil || (p.Home == "" && homeErr != nil) {
		return nil, cmp.Or(err, homeErr)
	}
	globalDir, configDir := p.Home, p.Home
	if p.Home == "" || filepath.Clean(p.Home) == filepath.Join(home, ".claude") {
		globalDir, configDir = home, filepath.Join(home, ".claude")
	}
	path, local := filepath.Join(globalDir, ".claude.json"), filepath.Join(configDir, ".config.json")
	if info, err := os.Stat(local); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
		path = local
	}
	data, err := ReadRegular(path, 8<<20, "claude config exceeds 8 MiB")
	if err != nil {
		return nil, err
	}
	var config object
	if err := json.Unmarshal(data, &config); err != nil {
		return nil, err
	}
	account := str(obj(config["oauthAccount"])["accountUuid"])
	cache := obj(config["cachedUsageUtilization"])
	at := int64(num(cache["fetchedAtMs"]))
	if account == "" || account != str(cache["accountUuid"]) || at <= 0 || at > time.Now().UnixMilli() {
		return nil, nil
	}
	meters := map[string]*pb.QuotaMeter{
		"session": {Id: "5h", DurationMinutes: 300}, "weekly_all": {Id: "7d", DurationMinutes: 10080},
		"weekly_scoped": {Id: "fable:7d", Pool: "fable", PoolTag: "fable", DurationMinutes: 10080},
	}
	counts := map[*pb.QuotaMeter]int{}
	fableFamily := regexp.MustCompile(`(?i)^fable\b`)
	for _, v := range arr(obj(cache["utilization"])["limits"]) {
		row := obj(v)
		scope := obj(row["scope"])
		maps.DeleteFunc(scope, func(_ string, v any) bool { return v == nil })
		m := meters[str(row["kind"])]
		fable := len(scope) == 1 && fableFamily.MatchString(str(obj(scope["model"])["display_name"]))
		if m == nil || (m.Pool == "fable" && !fable) || (m.Pool == "" && len(scope) > 0) {
			continue
		}
		counts[m]++
		if used, ok := row["percent"].(float64); ok && used >= 0 && used <= 100 {
			m.Balance = &pb.MeterBalance{Kind: &pb.MeterBalance_SharePercent{SharePercent: 100 - used}}
		}
		if reset, exists := row["resets_at"]; exists && reset == nil {
			m.Refill = &pb.MeterRefill{Kind: &pb.MeterRefill_None{None: true}}
		} else if t, err := time.Parse(time.RFC3339, str(reset)); err == nil {
			m.Refill = &pb.MeterRefill{Kind: &pb.MeterRefill_AtUnixMs{AtUnixMs: t.UnixMilli()}}
		}
	}
	maps.DeleteFunc(meters, func(_ string, m *pb.QuotaMeter) bool { return counts[m] != 1 || (m.Refill == nil && m.Balance == nil) })
	return slices.Collect(maps.Values(meters)), nil
}
