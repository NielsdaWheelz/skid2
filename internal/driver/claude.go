package driver

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
)

const claudeHomeEnv = "CLAUDE_CONFIG_DIR"

func claudeControl(id, subtype string, body object) object {
	body["subtype"] = subtype
	return object{"type": "control_request", "request_id": id, "request": body}
}

type claudeRun struct {
	*stdioProc
	tools                                map[string][2]string
	toolToTask                           map[string]string
	queued                               []string
	lastText, model, effort, activeModel string
	desync                               bool
	contextUsed, contextSize             int64
}

func claudeStart(ctx context.Context, c StartConfig, argv []string) (*claudeRun, error) {
	r := &claudeRun{stdioProc: new(stdioProc), model: c.Model, effort: c.Effort,
		tools: make(map[string][2]string), toolToTask: make(map[string]string)}
	base := strings.Fields("--print --input-format stream-json --output-format stream-json --verbose")
	err := r.spawn(ctx, c, "claude", claudeHomeEnv, append(base, argv...), nil, []string{"CLAUDECODE"}, r.frame, claudeControl, nil, nil)
	if err != nil {
		return nil, err
	}
	return r, nil
}

func claudeOpen(ctx context.Context, c StartConfig) (RunHandle, error) {
	identity := "--resume=" + c.NativeID
	if c.NativeID == "" {
		c.NativeID = uuid.NewString()
		identity = "--session-id=" + c.NativeID
	}
	argv := []string{"--include-partial-messages", "--replay-user-messages", "--permission-mode", "bypassPermissions",
		"--allow-dangerously-skip-permissions", "--permission-prompt-tool", "stdio", identity}
	if c.SessionID != "" {
		skid := object{"command": c.Control.Binary, "args": c.mcpArgs()}
		argv = append(argv, "--mcp-config", jsonText(object{"mcpServers": object{"skid": skid}}))
	}
	for _, opt := range [][2]string{{"--model", c.Model}, {"--effort", c.Effort}} {
		if opt[1] != "" {
			argv = append(argv, opt[0], opt[1])
		}
	}
	r, err := claudeStart(ctx, c, argv)
	if err != nil {
		return nil, err
	}
	if _, err := r.call(ctx, "initialize", object{}, func(object) error { return r.bind(c.NativeID) }); err != nil {
		r.stop()
		return nil, err
	}
	return r, nil
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (r *claudeRun) SendTurn(ctx context.Context, m TurnInput) (string, error) {
	r.promptMu.Lock()
	defer r.promptMu.Unlock()
	model, effort := resolveModelEffort(r.model, r.effort, m.Model, m.Effort)
	if model != r.model || r.desync {
		if _, err := r.call(ctx, "set_model", object{"model": nullable(model)}, func(object) error {
			r.contextSize = 0
			return nil
		}); err != nil {
			return "", err
		}
		r.desync = true
	}
	if r.desync || effort != r.effort {
		if _, err := r.call(ctx, "apply_flag_settings", object{"settings": object{"effortLevel": nullable(effort)}}); err != nil {
			return "", err
		}
		r.desync = true
	}
	blocks := inputBlocks(m, func(a StagedAttachment) object {
		return inlineImage(a, func(data string) object {
			return object{"type": "image", "source": object{"type": "base64", "media_type": a.MimeType, "data": data}}
		})
	})
	id := uuid.NewString()
	r.mu.Lock()
	r.queued = append(r.queued, id)
	r.mu.Unlock()
	err := r.writeFrame(ctx, object{"type": "user", "uuid": id, "message": object{"role": "user", "content": blocks}})
	if err != nil {
		r.mu.Lock()
		r.popQueued(id)
		r.mu.Unlock()
		return "", err
	}
	r.model, r.effort, r.desync = model, effort, false
	return id, nil
}

func (r *claudeRun) Cancel(ctx context.Context, _ string) error {
	r.promptMu.Lock()
	defer r.promptMu.Unlock()
	return r.writeFrame(ctx, claudeControl(strconv.FormatUint(r.counter.Add(1), 10), "interrupt", object{}))
}

func (r *claudeRun) popQueued(id string) bool {
	i := slices.Index(r.queued, id)
	if i < 0 {
		return false
	}
	r.queued = slices.Delete(r.queued, i, i+1)
	return true
}

func (r *claudeRun) frame(m object) {
	kind, item, reqID := str(m["type"]), str(m["uuid"]), m["request_id"]
	if kind == "control_response" {
		res := obj(m["response"])
		var err error
		if res["subtype"] == "error" {
			err = &RefusalError{pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR, jsonText(res["error"])}
		}
		r.resolveCall(res["request_id"], obj(res["response"]), err)
		return
	}
	req := obj(m["request"])
	parent := str(m["parent_tool_use_id"])
	scope := cmp.Or(str(m["agent_id"]), r.toolToTask[parent], parent)
	output := slices.Contains([]string{"assistant", "user", "stream_event", "result"}, kind)
	if output && m["isReplay"] == true {
		// Replays acknowledge even the inputs folded into an active turn.
		if kind == "user" && scope == "" && r.popQueued(item) && r.active == "" {
			r.turn(item, true)
		}
		return
	}
	if scope != "" && (kind == "stream_event" || kind == "result") {
		return
	}
	permission := kind == "control_request" && req["subtype"] == "can_use_tool"
	if scope == "" && r.active == "" && (output || permission) {
		id := str(m["user_message_uuid"])
		if !r.popQueued(id) {
			id = uuid.NewString()
		}
		r.turn(id, true)
	}
	switch kind {
	case "control_cancel_request":
		r.resolved(reqID, pb.InteractionDisposition_INTERACTION_DISPOSITION_CANCELLED)
	case "system":
		task, tool := str(m["task_id"]), str(m["tool_use_id"])
		switch m["subtype"] {
		case "init":
			if id := str(m["session_id"]); r.nativeID != "" && id != "" && id != r.nativeID {
				r.fail(fmt.Errorf("claude reported session %q, expected %q", id, r.nativeID))
				r.halt()
			}
		case "session_title_changed":
			if title, ok := m["title"].(string); ok {
				r.emit(&pb.SessionEvent{Payload: &pb.SessionEvent_TitleUpdated{TitleUpdated: &pb.TitleUpdatedEvent{Title: title}}})
			}
		case "task_started":
			if tool != "" && task != "" {
				r.toolToTask[tool] = task
			}
			r.scope(task, tool, &pb.ScopeLifecycleEvent{Label: cmp.Or(str(m["description"]), str(m["subagent_type"])), Status: pb.ScopeStatus_SCOPE_STATUS_RUNNING})
		case "task_notification":
			status := pb.ScopeStatus_SCOPE_STATUS_FAILED
			switch m["status"] {
			case "stopped":
				status = pb.ScopeStatus_SCOPE_STATUS_CANCELLED
			case "completed":
				status = pb.ScopeStatus_SCOPE_STATUS_COMPLETED
			}
			delete(r.toolToTask, tool)
			r.scope(task, "", &pb.ScopeLifecycleEvent{Status: status})
		}
	case "control_request":
		if permission {
			r.askTool(reqID, req)
		} else {
			msg := fmt.Sprintf("unsupported control request %q", str(req["subtype"]))
			r.reply(object{"type": "control_response", "response": object{"subtype": "error", "request_id": reqID, "error": msg}})
		}
	case "assistant", "user", "stream_event":
		msg := obj(m["message"])
		if kind == "assistant" && scope == "" {
			r.assistantUsage(msg)
		}
		blocks := arr(msg["content"])
		partial := kind == "stream_event"
		if partial {
			blocks = []any{obj(m["event"])["delta"]}
		}
		var texts []string
		for _, v := range blocks {
			b := obj(v)
			switch strings.TrimSuffix(str(b["type"]), "_delta") {
			case "text":
				text := str(b["text"])
				if kind != "user" {
					texts = append(texts, text)
					r.message(r.active, scope, item, text, pb.MessageRole_MESSAGE_ROLE_ASSISTANT, partial)
				} else if scope != "" {
					r.message(r.active, scope, item, text, pb.MessageRole_MESSAGE_ROLE_USER, false)
				}
			case "thinking":
				r.message(r.active, scope, item, str(b["thinking"]), pb.MessageRole_MESSAGE_ROLE_THOUGHT, partial)
			case "tool_use":
				id, name := str(b["id"]), normalizeToolName(str(b["name"]))
				summary := summarizeInput(b)
				r.tools[id] = [2]string{name, summary}
				r.tool(r.active, scope, id, name, summary, pb.ToolCallStatus_TOOL_CALL_STATUS_IN_PROGRESS)
			case "tool_result":
				id := str(b["tool_use_id"])
				status := pb.ToolCallStatus_TOOL_CALL_STATUS_COMPLETED
				if b["is_error"] == true {
					status = pb.ToolCallStatus_TOOL_CALL_STATUS_FAILED
				}
				t := r.tools[id]
				delete(r.tools, id)
				r.tool(r.active, scope, id, cmp.Or(t[0], "tool"), t[1], status)
			}
		}
		if scope == "" && !partial && len(texts) > 0 {
			r.lastText = strings.Join(texts, "\n")
		}
	case "result":
		r.resultUsage(obj(m["modelUsage"]))
		result, subtype, problems := str(m["result"]), str(m["subtype"]), arr(m["errors"])
		if m["is_error"] == true || (subtype != "" && subtype != "success") || len(problems) > 0 {
			r.fail(errors.New(strings.TrimSpace(subtype + " " + result + " " + fmt.Sprintln(problems...))))
		} else if result != "" && result != r.lastText {
			r.message(r.active, "", item, result, pb.MessageRole_MESSAGE_ROLE_ASSISTANT, false)
		}
		r.lastText = ""
		r.turn(r.active, false)
	}
}

func (r *claudeRun) assistantUsage(msg object) {
	model, usage := str(msg["model"]), obj(msg["usage"])
	used := int64(num(usage["input_tokens"]) + num(usage["cache_read_input_tokens"]) + num(usage["cache_creation_input_tokens"]))
	if model == "<synthetic>" || used <= 0 {
		return
	}
	if model != "" && model != r.activeModel {
		r.activeModel, r.contextSize = model, 0
	}
	r.contextUsed = used
	if r.contextSize > 0 {
		r.emitUsage()
	}
}

func (r *claudeRun) resultUsage(models object) {
	window, ok := models[r.activeModel]
	if !ok && len(models) == 1 {
		for _, value := range models {
			window = value
		}
	}
	if size := int64(num(obj(window)["contextWindow"])); size > 0 {
		r.contextSize = size
	}
	if r.contextUsed > 0 && r.contextSize > 0 {
		r.emitUsage()
	}
	r.contextUsed = 0
}

func (r *claudeRun) emitUsage() {
	r.emit(&pb.SessionEvent{TurnId: r.active, Payload: &pb.SessionEvent_UsageUpdated{
		UsageUpdated: &pb.UsageUpdatedEvent{ContextUsed: r.contextUsed, ContextSize: r.contextSize},
	}})
}

func (r *claudeRun) askTool(id any, req object) {
	input, tool := object{}, str(req["tool_name"])
	maps.Copy(input, obj(req["input"]))
	wrap := func(body object) object {
		return object{"type": "control_response", "response": object{"subtype": "success", "request_id": id, "response": body}}
	}
	i := &pb.Interaction{IsBlocking: true}
	deny := object{"behavior": "deny", "message": "user declined"}
	allow := object{"behavior": "allow", "updatedInput": input}
	switch tool {
	case "AskUserQuestion":
		i.Kind = &pb.Interaction_Question{Question: questionItems(arr(input["questions"]))}
	case "ExitPlanMode":
		i.Kind = &pb.Interaction_PlanExit{PlanExit: &pb.PlanExitPrompt{PlanMarkdown: str(input["plan"])}}
	default:
		p := &pb.PermissionPrompt{ToolName: normalizeToolName(tool), Summary: summarizeInput(req),
			RawInputJson: jsonText(input), ToolCallId: str(req["tool_use_id"])}
		choices := []permissionChoice{{"allow_once", "allow once", "allow_once", allow}}
		if suggestions := arr(req["permission_suggestions"]); len(suggestions) > 0 {
			always := maps.Clone(allow)
			always["updatedPermissions"] = suggestions
			choices = append(choices, permissionChoice{"allow_always", "allow always", "allow_always", always})
		}
		choices = append(choices, permissionChoice{"reject_once", "reject once", "reject_once", deny})
		i, respond := permission(p, choices, deny, wrap)
		r.ask(id, i, respond)
		return
	}
	r.ask(id, i, answerFrame(deny, func(a *pb.InteractionAnswer) (object, error) {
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
	}, wrap))
}

func claudeProbe(ctx context.Context, p Profile) (*claudeRun, object, error) {
	r, err := claudeStart(ctx, p.probeConfig(), []string{"--no-session-persistence"})
	if err != nil {
		return nil, nil, err
	}
	init, err := r.call(ctx, "initialize", object{})
	if err == nil {
		acct := obj(init["account"])
		if acct["tokenSource"] == "none" || (str(acct["tokenSource"]) == "" && str(acct["email"]) == "") {
			err = &RefusalError{pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED, "claude requires sign-in"}
		}
	}
	if err != nil {
		r.stop()
		return nil, nil, err
	}
	return r, init, nil
}

func claudeModels(ctx context.Context, p Profile) ([]*pb.ModelInfo, error) {
	r, init, err := claudeProbe(ctx, p)
	if err != nil {
		return nil, err
	}
	defer r.stop()
	return parseClaudeModels(arr(init["models"])), nil
}

func parseClaudeModels(rows []any) []*pb.ModelInfo {
	recommended := ""
	seen := map[string]bool{"": true, "default": true}
	for _, raw := range rows {
		row := obj(raw)
		id, resolved := str(row["value"]), str(row["resolvedModel"])
		if id == "default" {
			recommended = resolved
		} else if id != "" && row["overflow"] != true && !strings.HasPrefix(id, "claude-") && strings.HasPrefix(resolved, "claude-") {
			seen[resolved] = true
		}
	}
	var models []*pb.ModelInfo
	for _, raw := range rows {
		row := obj(raw)
		id := str(row["value"])
		if row["overflow"] == true || seen[id] {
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
	return models
}

var (
	fableFamily   = regexp.MustCompile(`(?i)^fable\b`)
	strictRFC3339 = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}[Tt]\d{2}:\d{2}:\d{2}(\.\d+)?([Zz]|[+-]([01]\d|2[0-3]):[0-5]\d)$`)
)

func claudeQuota(ctx context.Context, p Profile) (*pb.ProfileQuota, error) {
	r, _, err := claudeProbe(ctx, p)
	if err != nil {
		return nil, err
	}
	defer r.stop()
	reply, err := r.call(ctx, "get_usage", object{"skip_behaviors": true})
	if err != nil {
		return nil, err
	}
	return parseClaudeQuota(reply)
}

func parseClaudeQuota(reply object) (*pb.ProfileQuota, error) {
	if reply["rate_limits_available"] == false {
		return nil, nil
	}
	rl := obj(reply["rate_limits"])
	five, hasFive := rl["five_hour"]
	seven, hasSeven := rl["seven_day"]
	scoped, hasScoped := rl["model_scoped"]
	if reply["rate_limits_available"] != true || (!hasFive && !hasSeven && !hasScoped) {
		return nil, errors.New("claude rate limits unavailable")
	}
	q := new(pb.ProfileQuota)
	add := func(row object) {
		n, _ := row["utilization"].(json.Number)
		used, err := n.Float64()
		if err != nil || used < 0 || used > 100 {
			return
		}
		var reset time.Time
		if s := str(row["resets_at"]); strictRFC3339.MatchString(s) {
			reset, _ = time.Parse(time.RFC3339, s)
		}
		limitQuota(q, 100-used, reset.UnixMilli())
	}
	add(obj(five))
	add(obj(seven))
	for _, v := range arr(scoped) {
		if row := obj(v); fableFamily.MatchString(str(row["display_name"])) {
			add(row)
		}
	}
	return q, nil
}
