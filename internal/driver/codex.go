package driver

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
)

func codexOpen(ctx context.Context, r *run, c StartConfig) error {
	method, params := "thread/start", object{"cwd": c.CWD, "approvalPolicy": "never", "sandbox": "danger-full-access"}
	if c.NativeID != "" {
		method, params["threadId"] = "thread/resume", c.NativeID
	}
	if c.Model != "" {
		params["model"] = c.Model
	}
	_, err := r.call(ctx, method, params, nil, func(result object) error { return r.bind(str(obj(result["thread"])["id"])) })
	return err
}

func codexSend(ctx context.Context, r *run, m TurnInput, blocks []object, active string) (string, error) {
	params := object{"threadId": r.NativeID, "input": blocks}
	if active != "" {
		params["expectedTurnId"] = active
		result, err := r.call(ctx, "turn/steer", params, nil)
		return str(result["turnId"]), err
	}
	model, effort := cmp.Or(m.Model, r.Model), m.Effort
	if model == r.Model {
		effort = cmp.Or(effort, r.Effort)
	}
	params["model"], params["effort"] = model, effort
	maps.DeleteFunc(params, func(_ string, v any) bool { return v == "" })
	// Install the turn ID before the reader observes a subsequent completion.
	result, err := r.call(ctx, "turn/start", params, nil, func(result object) error {
		id := str(obj(result["turn"])["id"])
		if id == "" {
			return errors.New("turn/start returned no turn id")
		}
		if id != r.lastCompleted {
			r.active = id
		}
		r.Model, r.Effort = model, effort
		return nil
	})
	return str(obj(result["turn"])["id"]), err
}

func codexFrame(r *run, m object) {
	method, p, id := str(m["method"]), obj(m["params"]), m["id"]
	// Native subagents have their own threads. Their turn IDs cannot steer this run.
	if thread := str(p["threadId"]); id == nil && r.NativeID != "" && thread != "" && thread != r.NativeID && method != "serverRequest/resolved" {
		return
	}
	turn, item := str(p["turnId"]), str(p["itemId"])
	switch method {
	case "turn/started", "turn/completed":
		t := obj(p["turn"])
		if t["status"] == "failed" {
			r.fail(errors.New(str(obj(t["error"])["message"])))
		}
		r.turn(str(t["id"]), method == "turn/started")
	case "item/agentMessage/delta", "item/plan/delta":
		r.message(turn, item, str(p["delta"]), pb.MessageRole_MESSAGE_ROLE_ASSISTANT, true)
	case "item/reasoning/summaryTextDelta", "item/reasoning/textDelta":
		r.message(turn, item, str(p["delta"]), pb.MessageRole_MESSAGE_ROLE_THOUGHT, true)
	case "item/started", "item/completed":
		it := obj(p["item"])
		id, kind := str(it["id"]), str(it["type"])
		started := method == "item/started"
		switch {
		case !started && (kind == "agentMessage" || kind == "plan"):
			r.message(turn, id, str(it["text"]), pb.MessageRole_MESSAGE_ROLE_ASSISTANT, false)
		case !started && kind == "reasoning":
			var paragraphs []string
			for _, part := range append(arr(it["summary"]), arr(it["content"])...) {
				paragraphs = append(paragraphs, str(part))
			}
			r.message(turn, id, strings.Join(paragraphs, "\n"), pb.MessageRole_MESSAGE_ROLE_THOUGHT, false)
		case slices.Contains([]string{"commandExecution", "fileChange", "mcpToolCall", "dynamicToolCall", "collabAgentToolCall",
			"webSearch", "imageView", "imageGeneration", "functionCallOutput", "sleep"}, kind):
			name := cmp.Or(str(it["tool"]), str(it["name"]), kind)
			status := pb.ToolCallStatus_TOOL_CALL_STATUS_COMPLETED
			if started {
				status = pb.ToolCallStatus_TOOL_CALL_STATUS_IN_PROGRESS
			} else if slices.Contains([]string{"failed", "declined", "interrupted"}, str(it["status"])) || it["success"] == false || it["failure"] != nil {
				status = pb.ToolCallStatus_TOOL_CALL_STATUS_FAILED
			}
			r.tool(turn, id, name, str(it["command"]), it, status)
		}
	case "thread/name/updated":
		r.emit(&pb.SessionEvent{Payload: &pb.SessionEvent_TitleUpdated{TitleUpdated: &pb.TitleUpdatedEvent{Title: str(p["threadName"])}}})
	case "thread/tokenUsage/updated":
		u := obj(p["tokenUsage"])
		total, last := obj(u["total"]), obj(u["last"])
		r.emit(&pb.SessionEvent{TurnId: turn, Payload: &pb.SessionEvent_UsageUpdated{UsageUpdated: &pb.UsageUpdatedEvent{ContextUsed: int64(num(last["totalTokens"])), ContextSize: int64(num(u["modelContextWindow"])),
			InputTokens: int64(num(total["inputTokens"])), OutputTokens: int64(num(total["outputTokens"])), CachedTokens: int64(num(total["cachedInputTokens"]))}}})
	case "serverRequest/resolved":
		r.resolved(p["requestId"], pb.InteractionDisposition_INTERACTION_DISPOSITION_EXPIRED)
	case "mcpServer/elicitation/request":
		schema := obj(p["requestedSchema"])
		props := obj(schema["properties"])
		emptyForm := p["mode"] == "form" && schema["type"] == "object" && props != nil && len(props) == 0 && len(arr(schema["required"])) == 0
		if emptyForm && obj(p["_meta"])["codex_approval_kind"] == "mcp_tool_call" {
			r.reply(object{"id": id, "result": object{"action": "accept", "content": object{}}})
		} else {
			r.form(id, schema, strings.TrimSpace(str(p["message"])+" "+str(p["url"])))
		}
	case "item/tool/requestUserInput":
		interaction := &pb.Interaction{IsBlocking: p["isBlocking"] != false, Kind: &pb.Interaction_Question{Question: questionItems(arr(p["questions"]))}}
		r.ask(id, interaction, object{"answers": object{}}, func(a *pb.InteractionAnswer) (object, error) {
			answers := object{}
			if a.GetQuestionAnswers() == nil {
				return nil, errors.New("expected question answers")
			}
			for key, ans := range a.GetQuestionAnswers().Answers {
				answers[key] = object{"answers": append([]string{}, ans.GetValues()...)}
			}
			return object{"answers": answers}, nil
		})
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval", "item/permissions/requestApproval":
		codexApproval(r, id, method, p)
	default:
		r.unsupported(m)
	}
}

func codexApproval(r *run, id any, method string, p object) {
	tool := strings.Split(method, "/")[1]
	prompt := &pb.PermissionPrompt{ToolName: tool, Summary: str(p["reason"]), RawInputJson: jsonText(p)}
	if tool == "permissions" {
		deny := object{"permissions": object{}, "scope": "turn"}
		grant := p["permissions"]
		r.permission(id, prompt, []permissionChoice{
			{"turn", "allow this turn", "allow_once", object{"permissions": grant, "scope": "turn"}},
			{"strict", "allow with strict automatic review", "allow_once", object{"permissions": grant, "scope": "turn", "strictAutoReview": true}},
			{"session", "allow this session", "allow_always", object{"permissions": grant, "scope": "session"}},
			{"decline", "deny", "reject_once", deny},
		}, deny)
		return
	}
	offered := arr(p["availableDecisions"])
	if tool == "fileChange" {
		offered = []any{"accept", "acceptForSession", "decline", "cancel"}
	} else if offered == nil {
		// The command's optional decision list defaults to the stock client's choices.
		offered = []any{"accept"}
		if p["networkApprovalContext"] != nil {
			offered = append(offered, "acceptForSession")
			rules := arr(p["proposedNetworkPolicyAmendments"])
			if i := slices.IndexFunc(rules, func(v any) bool { return obj(v)["action"] == "allow" }); i >= 0 {
				offered = append(offered, object{"applyNetworkPolicyAmendment": object{"network_policy_amendment": rules[i]}})
			}
		} else if prefix := arr(p["proposedExecpolicyAmendment"]); len(prefix) > 0 && p["additionalPermissions"] == nil {
			offered = append(offered, object{"acceptWithExecpolicyAmendment": object{"execpolicy_amendment": prefix}})
		}
		offered = append(offered, "cancel")
	}
	known := map[string][2]string{
		"accept": {"allow", "allow_once"}, "acceptForSession": {"allow for session", "allow_always"},
		"decline": {"deny", "reject_once"}, "cancel": {"cancel", "reject_once"},
	}
	var choices []permissionChoice
	for index, decision := range offered {
		key, label, kind := str(decision), "", ""
		if key == "" {
			key = fmt.Sprint(index)
			if amend := obj(obj(decision)["acceptWithExecpolicyAmendment"]); amend != nil {
				kind = "allow_always"
				raw := arr(amend["execpolicy_amendment"])
				parts, nonBlank := make([]string, 0, len(raw)), false
				for _, v := range raw {
					if s, ok := v.(string); ok {
						nonBlank = nonBlank || strings.TrimSpace(s) != ""
						if s == "" || strings.IndexFunc(s, func(r rune) bool { return unicode.IsSpace(r) || !unicode.IsPrint(r) || r == '"' || r == '\\' }) >= 0 {
							s = strconv.Quote(s)
						}
						parts = append(parts, s)
					}
				}
				if len(raw) > 0 && len(parts) == len(raw) && nonBlank {
					label = "always allow " + strings.Join(parts, " ")
				}
			} else if rule := obj(obj(obj(decision)["applyNetworkPolicyAmendment"])["network_policy_amendment"]); rule != nil {
				action, host := str(rule["action"]), strings.TrimSpace(str(rule["host"]))
				kind = map[string]string{"allow": "allow_always", "deny": "reject_always"}[action]
				if kind != "" && host != "" && strings.IndexFunc(host, unicode.IsSpace) < 0 {
					label = "always " + action + " " + host
				}
			}
		} else if entry, ok := known[key]; ok {
			label, kind = entry[0], entry[1]
		} else if trimmed := strings.Join(strings.Fields(key), " "); trimmed != "" && known[trimmed][0] == "" && !((trimmed[0] == '{' || trimmed[0] == '[') && json.Valid([]byte(trimmed))) {
			label = trimmed
		}
		choices = append(choices, permissionChoice{key, label, kind, object{"decision": decision}})
	}
	r.permission(id, prompt, choices, object{"decision": "cancel"})
}

func codexModels(ctx context.Context, r *run) ([]*pb.ModelInfo, error) {
	var models []*pb.ModelInfo
	seen := map[string]bool{"": true}
	params := object{"includeHidden": false, "limit": 100}
	for range 10 {
		page, err := r.call(ctx, "model/list", params, nil)
		if err != nil {
			return nil, err
		}
		for _, raw := range arr(page["data"]) {
			row := obj(raw)
			id := cmp.Or(str(row["model"]), str(row["id"]))
			if row["hidden"] == true || seen[id] {
				continue
			}
			seen[id] = true
			m := &pb.ModelInfo{Id: id, Label: cmp.Or(str(row["displayName"]), id), IsDefault: row["isDefault"] == true,
				DefaultEffort: str(row["defaultReasoningEffort"])}
			for _, e := range arr(row["supportedReasoningEfforts"]) {
				addEffort(m, str(obj(e)["reasoningEffort"]))
			}
			models = append(models, m)
		}
		if str(page["nextCursor"]) == "" {
			return models, nil
		}
		params["cursor"] = page["nextCursor"]
	}
	return nil, errors.New("codex model list exceeded 10 pages")
}

func codexQuota(ctx context.Context, r *run) ([]*pb.QuotaMeter, error) {
	limits, err := r.call(ctx, "account/rateLimits/read", object{}, nil)
	if err != nil {
		return nil, err
	}
	var meters []*pb.QuotaMeter
	buckets := obj(limits["rateLimitsByLimitId"])
	if len(buckets) == 0 {
		b := obj(limits["rateLimits"])
		buckets = object{cmp.Or(str(b["limitId"]), "codex"): b}
	}
	for pool, bucket := range buckets {
		for _, slot := range []string{"primary", "secondary"} {
			w := obj(obj(bucket)[slot])
			if minutes := num(w["windowDurationMins"]); minutes > 0 && w["usedPercent"] != nil {
				meters = append(meters, meter(pool+":"+slot, pool, uint32(minutes),
					100-num(w["usedPercent"]), int64(num(w["resetsAt"]))*1000))
			}
		}
	}
	return meters, nil
}
