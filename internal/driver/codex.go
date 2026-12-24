package driver

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
)

const codexHomeEnv = "CODEX_HOME"

type codexRun struct {
	*stdioProc
	lastCompleted, model, effort string
	turnEnded                    chan struct{}
	scopes                       map[string]struct{}
	completed                    map[string]struct{}
}

func codexStart(ctx context.Context, c StartConfig) (*codexRun, error) {
	r := &codexRun{stdioProc: new(stdioProc), model: c.Model, effort: c.Effort, scopes: make(map[string]struct{})}
	if err := r.spawn(ctx, c, "codex", codexHomeEnv, []string{"app-server", "--listen", "stdio://"}, nil, nil, r.frame, rpcCall, nil, nil); err != nil {
		return nil, err
	}
	optOut := []string{"turn/diff/updated", "item/fileChange/outputDelta", "item/fileChange/patchUpdated"}
	init := object{"clientInfo": object{"name": "skid", "version": "1"}, "capabilities": object{"experimentalApi": true, "optOutNotificationMethods": optOut}}
	_, err := r.call(ctx, "initialize", init)
	if err == nil {
		err = wrapStep("initialized", r.writeFrame(ctx, object{"method": "initialized"}))
	}
	if err == nil {
		var login object
		login, err = r.call(ctx, "account/read", object{"refreshToken": false})
		if err == nil && obj(login["account"])["type"] != "chatgpt" {
			err = &RefusalError{pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED, "codex requires sign-in with a ChatGPT account"}
		}
	}
	if err != nil {
		r.stop()
		return nil, r.diagnose(err)
	}
	return r, nil
}

func codexOpen(ctx context.Context, c StartConfig) (RunHandle, error) {
	r, err := codexStart(ctx, c)
	if err != nil {
		return nil, err
	}
	method, params := "thread/start", object{"cwd": c.CWD, "approvalPolicy": "never", "sandbox": "danger-full-access"}
	if c.NativeID != "" {
		method, params["threadId"] = "thread/resume", c.NativeID
	}
	if c.SessionID != "" {
		skid := object{"command": c.Control.Binary, "args": c.mcpArgs(), "tool_timeout_sec": 600}
		params["config"] = object{"mcp_servers": object{"skid": skid}}
	}
	if c.Model != "" {
		params["model"] = c.Model
	}
	_, err = r.call(ctx, method, params, func(result object) error { return r.bind(str(obj(result["thread"])["id"])) })
	if err != nil {
		r.stop()
		return nil, r.diagnose(err)
	}
	return r, nil
}

// Once written, keep the take callback through cancellation. Only the
// scanner knows whether the provider accepted input before EOF.
func (r *codexRun) turnRPC(ctx context.Context, method, inputID string, in TurnInput, prepare func(object) error, taken func(object) error) error {
	rpcCtx, cancel := context.WithTimeout(ctx, promptAckTimeout)
	defer cancel()
	blocks := inputBlocks(in, func(a StagedAttachment) object {
		return object{"type": "localImage", "path": a.HostPath}
	})
	id := strconv.FormatUint(r.counter.Add(1), 10)
	done := make(chan error, 1)
	err := r.writePrompt(rpcCtx, func() (object, error) {
		params := object{"threadId": r.nativeID, "input": blocks}
		if err := prepare(params); err != nil {
			return nil, err
		}
		r.calls.Store(id, func(result object, err error) {
			if err == nil {
				err = taken(result)
			} else if num(result["code"]) == -32600 {
				err = &RefusalError{pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, cmp.Or(str(result["message"]), err.Error())}
			}
			if done != nil {
				done <- err
			} else if ErrorCode(err) == pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT && inputID != "" {
				r.emit(&pb.SessionEvent{Payload: &pb.SessionEvent_InputRefusedId{InputRefusedId: inputID}})
			}
		})
		return rpcCall(id, method, params), nil
	})
	if err != nil {
		r.calls.Delete(id)
		return wrapStep(method, err)
	}
	err = r.awaitAck(rpcCtx, done)
	if errors.Is(err, context.DeadlineExceeded) {
		r.mu.Lock()
		select {
		case err = <-done:
		default:
			done = nil
		}
		r.mu.Unlock()
	}
	return wrapStep(method, err)
}

func (r *codexRun) submitStart(ctx context.Context, inputID string, in TurnInput) error {
	var model, effort string
	return r.turnRPC(ctx, "turn/start", inputID, in, func(params object) error {
		if r.active != "" || r.hasBlockingPending() {
			return &RefusalError{pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "codex session is not idle"}
		}
		model, effort = resolveModelEffort(r.model, r.effort, in.Model, in.Effort)
		params["model"], params["effort"] = model, effort
		maps.DeleteFunc(params, func(_ string, v any) bool { return v == "" })
		return nil
	}, func(result object) error {
		id := str(obj(result["turn"])["id"])
		if id == "" {
			return errors.New("turn/start returned no turn id")
		}
		_, finished := r.completed[id]
		if !finished && r.active != id {
			r.startTurn(id)
		}
		r.inputTaken(inputID, id)
		if !finished || (r.active == "" && id == r.lastCompleted) {
			r.model, r.effort = model, effort
		}
		return nil
	})
}

func (r *codexRun) SendTurn(ctx context.Context, expectedTurnID, inputID string, in TurnInput) error {
	if expectedTurnID == "" {
		return r.submitStart(ctx, inputID, in)
	}
	err := r.turnRPC(ctx, "turn/steer", inputID, in, func(params object) error {
		params["expectedTurnId"] = expectedTurnID
		return r.prepareSteerLocked(expectedTurnID, in.settingsChanged(r.model, r.effort))
	}, func(result object) error {
		r.inputTaken(inputID, cmp.Or(str(result["turnId"]), expectedTurnID))
		return nil
	})
	if errors.Is(err, errPromote) {
		return r.submitStart(ctx, inputID, in)
	}
	if ErrorCode(err) != pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT || !strings.Contains(strings.ToLower(err.Error()), "no active turn") {
		return err
	}

	// A stale-steer reply carries no outcome. Wait only for the missing
	// completion, with a bound below the hub's command deadline.
	r.mu.Lock()
	if r.active == expectedTurnID {
		ch := make(chan struct{})
		r.turnEnded = ch
		r.mu.Unlock()
		t := time.NewTimer(5 * time.Second)
		defer t.Stop()
		select {
		case <-ch:
		case <-t.C:
		case <-r.read:
		case <-ctx.Done():
		}
		r.mu.Lock()
		r.turnEnded = nil
	}
	promote := r.active == "" && r.promotableTurnID == expectedTurnID && !r.hasBlockingPending()
	r.mu.Unlock()
	if promote {
		return r.submitStart(ctx, inputID, in)
	}
	return err
}

func (r *codexRun) Cancel(ctx context.Context, expectedTurnID string) error {
	return r.cancelTurn(expectedTurnID, func(arm func() error) error {
		_, err := r.callPrepared(ctx, arm, "turn/interrupt", object{"threadId": r.nativeID, "turnId": expectedTurnID})
		return err
	})
}

func (r *codexRun) openScope(child, item, label, model string) {
	if _, open := r.scopes[child]; open || child == "" {
		return
	}
	r.scopes[child] = struct{}{}
	r.scope(child, item, &pb.ScopeLifecycleEvent{Label: label, Model: model, Status: pb.ScopeStatus_SCOPE_STATUS_RUNNING})
}

func (r *codexRun) frame(m object) {
	if r.resolveRPC(m, 0) {
		return
	}
	method, p, id := str(m["method"]), obj(m["params"]), m["id"]
	turn, item, scope := str(p["turnId"]), str(p["itemId"]), ""
	if thread := str(p["threadId"]); id == nil && r.nativeID != "" && thread != "" && thread != r.nativeID && method != "serverRequest/resolved" {
		_, open := r.scopes[thread]
		switch method {
		case "turn/started":
			r.openScope(thread, "", thread, "")
			return
		case "turn/completed":
			if open {
				delete(r.scopes, thread)
				status := pb.ScopeStatus_SCOPE_STATUS_COMPLETED
				switch obj(p["turn"])["status"] {
				case "interrupted":
					status = pb.ScopeStatus_SCOPE_STATUS_CANCELLED
				case "failed":
					status = pb.ScopeStatus_SCOPE_STATUS_FAILED
				}
				r.scope(thread, "", &pb.ScopeLifecycleEvent{Status: status})
			}
			return
		case "item/started", "item/completed":
			if !open {
				return
			}
			turn, scope = r.active, thread
		default:
			return
		}
	}
	if r.opening {
		switch method {
		case "turn/started", "turn/completed", "item/started", "item/completed",
			"item/agentMessage/delta", "item/plan/delta", "item/reasoning/summaryTextDelta", "item/reasoning/textDelta",
			"mcpServer/elicitation/request", "item/tool/requestUserInput",
			"item/commandExecution/requestApproval", "item/fileChange/requestApproval", "item/permissions/requestApproval":
			r.rejectBeforeBind("codex emitted " + method + " before thread binding")
			return
		}
	}
	switch method {
	case "turn/started":
		if id := str(obj(p["turn"])["id"]); r.active != id {
			r.startTurn(id)
		}
	case "turn/completed":
		t := obj(p["turn"])
		if t["status"] == "failed" {
			r.fail(errors.New(cmp.Or(str(obj(t["error"])["message"]), "codex turn failed")))
		}
		r.lastCompleted = str(t["id"])
		if r.lastCompleted != "" {
			if r.completed == nil {
				r.completed = make(map[string]struct{})
			}
			r.completed[r.lastCompleted] = struct{}{}
		}
		r.endTurn(r.lastCompleted, t["status"] == "interrupted")
		if r.turnEnded != nil {
			close(r.turnEnded)
			r.turnEnded = nil
		}
	case "item/agentMessage/delta", "item/plan/delta":
		r.message(turn, "", item, str(p["delta"]), pb.MessageRole_MESSAGE_ROLE_ASSISTANT, true)
	case "item/reasoning/summaryTextDelta", "item/reasoning/textDelta":
		r.message(turn, "", item, str(p["delta"]), pb.MessageRole_MESSAGE_ROLE_THOUGHT, true)
	case "item/started", "item/completed":
		it := obj(p["item"])
		id, kind := str(it["id"]), str(it["type"])
		started := method == "item/started"
		switch {
		case started && kind == "subAgentActivity" && it["kind"] == "started":
			model := strings.TrimSpace(str(it["model"]) + " " + str(it["reasoningEffort"]))
			r.openScope(str(it["agentThreadId"]), id, str(it["agentPath"]), model)
		case !started && scope != "" && kind == "userMessage":
			for _, part := range arr(it["content"]) {
				if block := obj(part); block["type"] == "text" {
					r.message(turn, scope, id, str(block["text"]), pb.MessageRole_MESSAGE_ROLE_USER, false)
				}
			}
		case !started && (kind == "agentMessage" || kind == "plan"):
			r.message(turn, scope, id, str(it["text"]), pb.MessageRole_MESSAGE_ROLE_ASSISTANT, false)
		case !started && kind == "reasoning":
			var paragraphs []string
			for _, part := range append(arr(it["summary"]), arr(it["content"])...) {
				paragraphs = append(paragraphs, str(part))
			}
			r.message(turn, scope, id, strings.Join(paragraphs, "\n"), pb.MessageRole_MESSAGE_ROLE_THOUGHT, false)
		case slices.Contains([]string{"commandExecution", "fileChange", "mcpToolCall", "dynamicToolCall", "collabAgentToolCall",
			"webSearch", "imageView", "imageGeneration", "functionCallOutput", "sleep"}, kind):
			name, summary := r.codexTool(kind, it)
			status := pb.ToolCallStatus_TOOL_CALL_STATUS_COMPLETED
			if started {
				status = pb.ToolCallStatus_TOOL_CALL_STATUS_IN_PROGRESS
			} else if it["status"] == "interrupted" {
				status = pb.ToolCallStatus_TOOL_CALL_STATUS_STOPPED
			} else if it["status"] == "failed" || it["status"] == "declined" || it["success"] == false || it["failure"] != nil {
				status = pb.ToolCallStatus_TOOL_CALL_STATUS_FAILED
			}
			r.tool(turn, scope, id, name, summary, "", status)
		}
	case "thread/name/updated":
		r.emit(&pb.SessionEvent{Payload: &pb.SessionEvent_TitleUpdated{TitleUpdated: &pb.TitleUpdatedEvent{Title: str(p["threadName"])}}})
	case "thread/tokenUsage/updated":
		u := obj(p["tokenUsage"])
		last := obj(u["last"])
		r.emit(&pb.SessionEvent{TurnId: turn, Payload: &pb.SessionEvent_UsageUpdated{UsageUpdated: &pb.UsageUpdatedEvent{ContextUsed: int64(num(last["totalTokens"])), ContextSize: int64(num(u["modelContextWindow"]))}}})
	case "serverRequest/resolved":
		r.resolved(p["requestId"], pb.InteractionDisposition_INTERACTION_DISPOSITION_EXPIRED)
	case "mcpServer/elicitation/request":
		schema := obj(p["requestedSchema"])
		props := obj(schema["properties"])
		emptyForm := p["mode"] == "form" && schema["type"] == "object" && props != nil && len(props) == 0 && len(arr(schema["required"])) == 0
		if emptyForm && obj(p["_meta"])["codex_approval_kind"] == "mcp_tool_call" {
			r.reply(object{"id": id, "result": object{"action": "accept", "content": object{}}})
		} else {
			i, respond := form(id, schema, strings.TrimSpace(str(p["message"])+" "+str(p["url"])), false)
			r.ask(id, i, respond)
		}
	case "item/tool/requestUserInput":
		interaction := &pb.Interaction{IsBlocking: p["isBlocking"] != false, Kind: &pb.Interaction_Question{Question: questionItems(arr(p["questions"]))}}
		r.ask(id, interaction, answerFrame(object{"answers": object{}}, func(a *pb.InteractionAnswer) (object, error) {
			answers := object{}
			if a.GetQuestionAnswers() == nil {
				return nil, errors.New("expected question answers")
			}
			for key, ans := range a.GetQuestionAnswers().Answers {
				answers[key] = object{"answers": append([]string{}, ans.GetValues()...)}
			}
			return object{"answers": answers}, nil
		}, rpcResult(id)))
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval", "item/permissions/requestApproval":
		codexApproval(r, id, method, p)
	default:
		r.unsupported(m)
	}
}

func codexApproval(r *codexRun, id any, method string, p object) {
	tool := strings.Split(method, "/")[1]
	name, summary := r.codexTool(tool, p)
	prompt := &pb.PermissionPrompt{ToolName: name, Summary: summary, RawInputJson: jsonText(p), ToolCallId: str(p["itemId"])}
	if tool == "permissions" {
		deny := object{"permissions": object{}, "scope": "turn"}
		grant := p["permissions"]
		i, respond := permission(prompt, []permissionChoice{
			{"turn", "allow this turn", "allow_once", object{"permissions": grant, "scope": "turn"}},
			{"strict", "allow with strict automatic review", "allow_once", object{"permissions": grant, "scope": "turn", "strictAutoReview": true}},
			{"session", "allow this session", "allow_always", object{"permissions": grant, "scope": "session"}},
			{"decline", "deny", "reject_once", deny},
		}, deny, rpcResult(id))
		r.ask(id, i, respond)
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
	i, respond := permission(prompt, choices, object{"decision": "cancel"}, rpcResult(id))
	r.ask(id, i, respond)
}

var (
	shellPrefix = regexp.MustCompile(`^(?:/bin/|/usr/bin/)?(?:zsh|bash|sh)[ \t]+-(?:lc|cl|c)[ \t]+`)
	shellQuoted = regexp.MustCompile(`(?s)^(?:` + singleQuoted + `|"(?:[^"\\]|\\.)*")$`)
)

func unwrapCommand(command string) string {
	prefix := shellPrefix.FindString(command)
	if prefix == "" {
		return command
	}
	rest := strings.TrimRight(command[len(prefix):], " \t")
	if strings.TrimSpace(rest) == "" {
		return command
	}
	if !shellQuoted.MatchString(rest) {
		return rest
	}
	body := rest[1 : len(rest)-1]
	if rest[0] == '\'' {
		body = strings.ReplaceAll(body, `'\''`, "'")
	} else {
		body = strings.NewReplacer("\\\"", "\"", "\\\\", "\\", "\\$", "$", "\\`", "`", "\\\n", "").Replace(body)
	}
	if strings.TrimSpace(body) == "" {
		return command
	}
	return body
}

func (r *codexRun) codexTool(kind string, fields object) (string, string) {
	var name string
	switch kind {
	case "commandExecution":
		command := toolLine(unwrapCommand(r.inputSummary(fields, false)))
		actions := arr(fields["commandActions"])
		if len(actions) == 0 {
			return "bash", command
		}
		name = "read"
		var paths []string
		for _, raw := range actions {
			action := obj(raw)
			switch action["type"] {
			case "read":
				if path := r.displayPath(str(action["path"])); path != "" {
					paths = append(paths, path)
				}
			case "search", "listFiles":
				name = "grep"
			default:
				return "bash", command
			}
		}
		if len(paths) == len(actions) {
			return name, toolLine(strings.Join(paths, ", "))
		}
		return name, command
	case "mcpToolCall":
		name = "mcp"
		if summary := mcpSummary(str(fields["server"]), str(fields["tool"])); summary != "" {
			return name, summary
		}
	case "fileChange":
		name = "edit"
	case "collabAgentToolCall":
		name = "agent"
	case "webSearch", "imageView", "permissions":
		name = normalizeToolName(kind)
	default:
		name = normalizeToolName(cmp.Or(str(fields["tool"]), str(fields["name"]), kind))
	}
	return name, r.summarizeInput(fields)
}

func codexModels(ctx context.Context, p Profile) ([]*pb.ModelInfo, error) {
	r, err := codexStart(ctx, p.probeConfig())
	if err != nil {
		return nil, err
	}
	defer r.stop()

	var models []*pb.ModelInfo
	seen := map[string]bool{}
	params := object{"includeHidden": false, "limit": 100}
	for range 10 {
		page, err := r.call(ctx, "model/list", params)
		if err != nil {
			return nil, err
		}
		for _, m := range parseCodexModels(arr(page["data"])) {
			if !seen[m.Id] {
				seen[m.Id] = true
				models = append(models, m)
			}
		}
		if str(page["nextCursor"]) == "" {
			return models, nil
		}
		params["cursor"] = page["nextCursor"]
	}
	return nil, errors.New("codex model list exceeded 10 pages")
}

func parseCodexModels(rows []any) []*pb.ModelInfo {
	var models []*pb.ModelInfo
	for _, raw := range rows {
		row := obj(raw)
		id := cmp.Or(str(row["model"]), str(row["id"]))
		if row["hidden"] == true || id == "" {
			continue
		}
		m := &pb.ModelInfo{Id: id, Label: cmp.Or(str(row["displayName"]), id), IsDefault: row["isDefault"] == true,
			DefaultEffort: str(row["defaultReasoningEffort"])}
		for _, e := range arr(row["supportedReasoningEfforts"]) {
			addEffort(m, str(obj(e)["reasoningEffort"]))
		}
		models = append(models, m)
	}
	return models
}

func codexQuota(ctx context.Context, p Profile) (*pb.UsageReading, error) {
	r, err := codexStart(ctx, p.probeConfig())
	if err != nil {
		return nil, err
	}
	defer r.stop()

	limits, err := r.call(ctx, "account/rateLimits/read", object{})
	if err != nil {
		return nil, err
	}
	return parseCodexQuota(limits)
}

func parseCodexQuota(limits object) (*pb.UsageReading, error) {
	buckets, legacy := obj(limits["rateLimitsByLimitId"]), limits["rateLimits"]
	if limits == nil || (limits["rateLimitsByLimitId"] != nil && buckets == nil) || (legacy != nil && obj(legacy) == nil) {
		return nil, errors.New("invalid codex rate limits")
	}
	if len(buckets) == 0 {
		buckets = object{"": legacy}
	}
	var week *pb.QuotaWindow
	for _, key := range slices.Sorted(maps.Keys(buckets)) {
		pool := obj(buckets[key])
		if buckets[key] != nil && pool == nil {
			return nil, errors.New("invalid codex limit pool")
		}
		for _, slot := range []string{"primary", "secondary"} {
			w := obj(pool[slot])
			if pool[slot] != nil && w == nil {
				return nil, errors.New("invalid codex window")
			}
			if w["windowDurationMins"] == nil {
				continue
			}
			minutes, ok := decimal(w["windowDurationMins"])
			if !ok {
				return nil, errors.New("invalid codex window duration")
			}
			if minutes.Cmp(big.NewRat(10080, 1)) != 0 || w["usedPercent"] == nil {
				continue
			}
			used, err := parseMilliPercent(w["usedPercent"])
			if err != nil {
				return nil, err
			}
			if week == nil || used > week.UsedMilliPercent {
				week = &pb.QuotaWindow{UsedMilliPercent: used, ResetsAtUnixMs: parseResetUnixSec(w["resetsAt"])}
			}
		}
	}
	if week == nil {
		return nil, nil
	}
	return &pb.UsageReading{ReadAtUnixMs: time.Now().UnixMilli(), Week: week}, nil
}
