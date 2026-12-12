package driver

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
)

func codexOpen(ctx context.Context, r *run, resume string) error {
	method, params := "thread/start", object{"cwd": r.cfg.CWD, "approvalPolicy": "never", "sandbox": "danger-full-access"}
	if resume != "" {
		method, params["threadId"] = "thread/resume", resume
	}
	if r.cfg.Model != "" {
		params["model"] = r.cfg.Model
	}
	if len(r.cfg.AddDirs) > 0 {
		params["runtimeWorkspaceRoots"] = append([]string{r.cfg.CWD}, r.cfg.AddDirs...)
	}
	_, err := r.call(ctx, method, params, nil, func(result object) error { return r.bind(str(obj(result["thread"])["id"])) })
	return err
}

func codexSend(ctx context.Context, r *run, blocks []object) (string, error) {
	params := object{"threadId": r.native, "input": blocks}
	if active := r.activeID(); active != "" {
		params["expectedTurnId"] = active
		result, err := r.call(ctx, "turn/steer", params, nil)
		return str(result["turnId"]), err
	}
	if r.cfg.Effort != "" {
		params["effort"] = r.cfg.Effort
	}
	// Install the turn ID before the reader observes a subsequent completion.
	result, err := r.call(ctx, "turn/start", params, nil, func(result object) error {
		id := str(obj(result["turn"])["id"])
		if id == "" {
			return errors.New("turn/start returned no turn id")
		}
		if id != r.lastCompleted {
			r.active = id
		}
		return nil
	})
	return str(obj(result["turn"])["id"]), err
}

func codexCancel(ctx context.Context, r *run, turn string) error {
	turn = cmp.Or(turn, r.activeID())
	if turn == "" {
		return &RefusalError{pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "no turn to interrupt"}
	}
	_, err := r.call(ctx, "turn/interrupt", object{"threadId": r.native, "turnId": turn}, nil)
	return err
}

func codexFrame(r *run, m object) {
	method, p, id := str(m["method"]), obj(m["params"]), m["id"]
	// Native subagents have their own threads. Their turn IDs cannot steer this run.
	if thread := str(p["threadId"]); id == nil && r.native != "" && thread != "" && thread != r.native && method != "serverRequest/resolved" {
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
			failed := slices.Contains([]string{"failed", "declined", "interrupted"}, str(it["status"])) || it["success"] == false || it["failure"] != nil
			r.tool(turn, id, name, str(it["command"]), it, toolStatus(started, failed))
		}
	case "thread/name/updated":
		r.title(str(p["threadName"]))
	case "thread/tokenUsage/updated":
		u := obj(p["tokenUsage"])
		total, last := obj(u["total"]), obj(u["last"])
		r.usage(turn, &pb.UsageUpdatedEvent{ContextUsed: int64(num(last["totalTokens"])), ContextSize: int64(num(u["modelContextWindow"])),
			InputTokens: int64(num(total["inputTokens"])), OutputTokens: int64(num(total["outputTokens"])), CachedTokens: int64(num(total["cachedInputTokens"]))})
	case "serverRequest/resolved":
		r.resolved(requestKey(p["requestId"]), pb.InteractionDisposition_INTERACTION_DISPOSITION_EXPIRED)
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
		r.ask(id, interaction, object{"answers": object{}}, func(a *pb.InteractionAnswer) (object, pb.InteractionDisposition, error) {
			answers := object{}
			if a.GetQuestionAnswers() == nil {
				return nil, 0, errors.New("expected question answers")
			}
			for key, ans := range a.GetQuestionAnswers().Answers {
				answers[key] = object{"answers": append([]string{}, ans.GetValues()...)}
			}
			return object{"answers": answers}, answered, nil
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
			choice("turn", "allow this turn", "allow_once", object{"permissions": grant, "scope": "turn"}),
			choice("strict", "allow with strict automatic review", "allow_once", object{"permissions": grant, "scope": "turn", "strictAutoReview": true}),
			choice("session", "allow this session", "allow_always", object{"permissions": grant, "scope": "session"}),
			choice("decline", "decline", "reject_once", deny),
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
	var choices []permissionChoice
	kinds := map[string]string{"accept": "allow_once", "acceptForSession": "allow_always", "decline": "reject_once", "cancel": "reject_once"}
	for index, decision := range offered {
		key := str(decision)
		label, kind := key, kinds[key]
		if key == "" {
			key, label = fmt.Sprint(index), jsonText(decision)
			rule := obj(obj(obj(decision)["applyNetworkPolicyAmendment"])["network_policy_amendment"])
			if rule["action"] == "allow" || obj(decision)["acceptWithExecpolicyAmendment"] != nil {
				kind = "allow_always"
			} else if rule["action"] == "deny" {
				kind = "reject_always"
			}
		}
		choices = append(choices, choice(key, label, kind, object{"decision": decision}))
	}
	r.permission(id, prompt, choices, object{"decision": "cancel"})
}

func codexQuota(ctx context.Context, p Profile) (*pb.HostQuotaReport, error) {
	handle, err := spawn(ctx, Codex, StartConfig{Profile: p}, "", false)
	if err != nil {
		return nil, err
	}
	r := handle.(*run)
	defer r.stop()
	login, err := r.call(ctx, "account/read", object{"refreshToken": false}, nil)
	if err != nil {
		return nil, err
	}
	if account, ok := login["account"]; ok && account == nil {
		return report(p, pb.Provider_PROVIDER_CODEX, ""), nil
	}
	limits, err := r.call(ctx, "account/rateLimits/read", object{}, nil)
	if err != nil {
		return nil, err
	}
	account := cmp.Or(str(limits["accountId"]), str(obj(login["workspaceRouting"])["chatgptAccountId"]),
		str(login["userId"]), str(obj(login["account"])["id"]))
	out := report(p, pb.Provider_PROVIDER_CODEX, account)
	buckets := obj(limits["rateLimitsByLimitId"])
	if len(buckets) == 0 {
		b := obj(limits["rateLimits"])
		buckets = object{cmp.Or(str(b["limitId"]), "codex"): b}
	}
	for _, pool := range slices.Sorted(maps.Keys(buckets)) {
		for _, slot := range []string{"primary", "secondary"} {
			w := obj(obj(buckets[pool])[slot])
			if minutes := num(w["windowDurationMins"]); minutes > 0 && w["usedPercent"] != nil {
				out.Meters = append(out.Meters, meter(pool+":"+slot, pool, uint32(minutes),
					100-num(w["usedPercent"]), out.ObservedAtUnixMs, int64(num(w["resetsAt"]))*1000))
			}
		}
	}
	return out, nil
}
