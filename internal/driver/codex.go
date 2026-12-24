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
	"time"
	"unicode"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
)

const codexHomeEnv = "CODEX_HOME"

type codexCompleted struct{ raw, local string }
type codexRun struct {
	*stdioProc
	rawTurn, localTurn, model, effort string
	turnNumber                        int
	completed                         []codexCompleted
}

func (r *codexRun) mapTurn(raw string) string {
	if raw == "" {
		return ""
	}
	if r.rawTurn != raw {
		r.turnNumber++
		r.rawTurn, r.localTurn = raw, fmt.Sprintf("%d:t%d", r.run, r.turnNumber)
	}
	return r.localTurn
}

func codexStart(ctx context.Context, c StartConfig) (*codexRun, error) {
	r := &codexRun{stdioProc: new(stdioProc), model: c.Model, effort: c.Effort}
	if err := r.spawn(ctx, c, "codex", codexHomeEnv, []string{"app-server", "--listen", "stdio://"}, nil, nil, r.frame, rpcCall, nil, nil); err != nil {
		return nil, err
	}
	optOut := []string{"turn/diff/updated", "item/fileChange/outputDelta", "item/fileChange/patchUpdated"}
	init := object{"clientInfo": object{"name": "skid", "version": "1"}, "capabilities": object{"experimentalApi": true, "optOutNotificationMethods": optOut}}
	_, err := r.call(ctx, "initialize", init)
	if err == nil {
		err = wrapStep("initialized", r.writeFrame(ctx, fixed(object{"method": "initialized"}), nil))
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

func codexOpen(ctx context.Context, c StartConfig) (Run, error) {
	r, err := codexStart(ctx, c)
	if err != nil {
		return nil, err
	}
	method, params := "thread/start", object{"cwd": c.CWD, "approvalPolicy": "never", "sandbox": "danger-full-access"}
	if c.ResumeNativeId != "" {
		method, params["threadId"] = "thread/resume", c.ResumeNativeId
	}
	if c.Control.Binary != "" {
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

// Keep the callback after timeout. Only the decoder can settle a written prompt.
func (r *codexRun) Submit(ctx context.Context, in Input) error {
	ctx, cancel := context.WithTimeout(ctx, promptAckTimeout)
	defer cancel()
	id := strconv.FormatUint(r.counter.Add(1), 10)
	done := make(chan error, 1)
	blocks := inputBlocks(in, func(a StagedAttachment) object { return object{"type": "localImage", "path": a.HostPath} })
	err := r.writePrompt(ctx, func() (object, error) {
		if r.active != "" || r.hasBlockingPending() {
			return nil, invalid("codex session is not idle")
		}
		model, effort := resolveModelEffort(r.model, r.effort, in.Model, in.Effort)
		params := object{"threadId": r.nativeID, "input": blocks, "model": model, "effort": effort}
		maps.DeleteFunc(params, func(_ string, v any) bool { return v == "" })
		startIdx := len(r.completed)
		r.rawTurn, r.localTurn = "", ""
		r.calls.Store(id, func(result object, err error) {
			raw := str(obj(result["turn"])["id"])
			switch {
			case err != nil && num(result["code"]) == -32600:
				reason := cmp.Or(str(result["message"]), err.Error())
				r.refuse(in.ID, reason)
				err = reported{invalid(reason)}
			case err != nil:
			case raw == "":
				err = errors.New("turn/start returned no turn id")
			default:
				for i, c := range r.completed[startIdx:] {
					if c.raw == raw {
						r.inputTaken(in.ID, c.local)
						if r.active == "" && startIdx+i+1 == len(r.completed) {
							r.model, r.effort = model, effort
						}
						done <- nil
						return
					}
				}
				loc := r.mapTurn(raw)
				if r.active != loc {
					r.startTurn(loc)
				}
				r.inputTaken(in.ID, loc)
				r.model, r.effort = model, effort
			}
			done <- err
		})
		return rpcCall(id, "turn/start", params), nil
	}, nil)
	if err != nil {
		r.calls.Delete(id)
	} else {
		err = r.awaitAck(ctx, done)
	}
	return wrapStep("turn/start", err)
}

func (r *codexRun) Cancel(ctx context.Context, target string) error {
	return r.cancelTurn(target, func(arm func() error) error {
		params := object{"threadId": r.nativeID}
		_, err := r.callPrepared(ctx, func() error { params["turnId"] = r.rawTurn; return arm() }, "turn/interrupt", params)
		return err
	})
}
func codexStatus(it object) pb.ToolCallStatus {
	switch it["status"] {
	case "interrupted":
		return stopped
	case "failed", "declined":
		return failed
	}
	if it["success"] == false || it["failure"] != nil {
		return failed
	}
	return completed
}
func (r *codexRun) frame(m object) {
	if r.resolveRPC(m, 0) {
		return
	}
	method, p, id := str(m["method"]), obj(m["params"]), m["id"]
	expected, thread := cmp.Or(r.nativeID, r.resumeID), str(p["threadId"])
	child := expected != "" && thread != "" && thread != expected
	t := obj(p["turn"])
	if child && id == nil && method != "serverRequest/resolved" {
		if method == "turn/completed" {
			r.finishAgent(r.agentCalls[thread], codexStatus(t))
		}
		return
	}
	if (strings.HasPrefix(method, "turn/") || strings.HasPrefix(method, "item/") || id != nil) && r.rejectBeforeBind("codex emitted "+method+" before thread binding") {
		return
	}
	turn, item := r.active, str(p["itemId"])
	if child {
		turn = r.agentCalls[thread].origin()
	} else if turn == "" {
		turn = r.mapTurn(str(p["turnId"]))
	}
	switch method {
	case "turn/started":
		if loc := r.mapTurn(str(t["id"])); loc != "" && r.active != loc {
			r.startTurn(loc)
		}
	case "turn/completed":
		raw := str(t["id"])
		loc := r.mapTurn(raw)
		if loc == "" {
			return
		}
		r.completed = append(r.completed, codexCompleted{raw, loc})
		r.rawTurn, r.localTurn = "", ""
		var err error
		status := str(t["status"])
		if status != "completed" && status != "interrupted" {
			err = errors.New(cmp.Or(str(obj(t["error"])["message"]), "codex turn ended with status "+cmp.Or(status, "unknown")))
		}
		r.endTurn(loc, status == "interrupted", err)
	case "item/agentMessage/delta", "item/plan/delta":
		r.message(turn, item, str(p["delta"]), assistant, true)
	case "item/reasoning/summaryTextDelta", "item/reasoning/textDelta":
		r.message(turn, item, str(p["delta"]), thought, true)
	case "item/started", "item/completed":
		it := obj(p["item"])
		key, kind, start := str(it["id"]), str(it["type"]), method == "item/started"
		switch kind {
		case "collabAgentToolCall":
			if start {
				r.agent(key, turn, str(it["tool"]))
			} else {
				r.finishAgent(r.agentByID(key), codexStatus(it))
			}
		case "subAgentActivity":
			if start && (it["kind"] == "started" || it["kind"] == "interacted") {
				call := r.agent(key, turn, str(it["agentPath"]))
				if thread := str(it["agentThreadId"]); thread != "" {
					r.agentCalls[thread] = call
				}
			}
		case "agentMessage", "plan":
			if !start {
				r.message(turn, key, str(it["text"]), assistant, false)
			}
		case "reasoning":
			if !start {
				var lines []string
				for _, v := range append(arr(it["summary"]), arr(it["content"])...) {
					lines = append(lines, str(v))
				}
				r.message(turn, key, strings.Join(lines, "\n"), thought, false)
			}
		case "commandExecution", "fileChange", "mcpToolCall", "dynamicToolCall", "webSearch", "imageView", "imageGeneration", "functionCallOutput", "sleep":
			name, summary := r.codexTool(kind, it)
			status := codexStatus(it)
			if start {
				status = progress
			}
			r.tool(turn, key, name, summary, "", status)
		}
	case "thread/name/updated":
		r.emit(&pb.SessionEvent{Payload: &pb.SessionEvent_TitleUpdated{TitleUpdated: &pb.TitleUpdatedEvent{Title: str(p["threadName"])}}})
	case "thread/tokenUsage/updated":
		u := obj(p["tokenUsage"])
		last := obj(u["last"])
		r.usage(turn, int64(num(last["totalTokens"])), int64(num(u["modelContextWindow"])))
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
			r.ask(id, turn, i, respond)
		}
	case "item/tool/requestUserInput":
		interaction := &pb.Interaction{IsBlocking: p["isBlocking"] != false, Kind: &pb.Interaction_Question{Question: questionItems(arr(p["questions"]))}}
		r.ask(id, turn, interaction, answerFrame(object{"answers": object{}}, func(a *pb.InteractionAnswer) (object, error) {
			answers := object{}
			if a.GetQuestionAnswers() == nil {
				return nil, errors.New("expected question answers")
			}
			for key, ans := range a.GetQuestionAnswers().Answers {
				answers[key] = object{"answers": values(ans)}
			}
			return object{"answers": answers}, nil
		}, rpcResult(id)))
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval", "item/permissions/requestApproval":
		codexApproval(r, id, method, turn, p)
	default:
		r.unsupported(m)
	}
}

func codexApproval(r *codexRun, id any, method, turn string, p object) {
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
		r.ask(id, turn, i, respond)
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
	r.ask(id, turn, i, respond)
}

func (r *codexRun) codexTool(kind string, it object) (string, string) {
	switch kind {
	case "commandExecution":
		return "bash", str(it["command"])
	case "fileChange":
		var paths []string
		for _, v := range arr(it["changes"]) {
			paths = append(paths, r.path(str(obj(v)["path"])))
		}
		if len(paths) == 0 {
			paths = slices.Sorted(maps.Keys(obj(it["changes"])))
		}
		return "edit", strings.Join(paths, ", ")
	case "mcpToolCall":
		return "mcp", cmp.Or(mcpSummary(str(it["server"]), str(it["tool"])), str(obj(it["arguments"])["query"]))
	case "webSearch":
		return "web", str(it["query"])
	case "imageView":
		return "read", r.path(str(it["path"]))
	case "permissions":
		return "perms", str(it["reason"])
	}
	return "tool", str(it["tool"])
}
func (r *codexRun) models(ctx context.Context) ([]*pb.ModelInfo, error) {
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

func (r *codexRun) quota(ctx context.Context) (*pb.UsageReading, error) {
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
			if minutes != 10080 || w["usedPercent"] == nil {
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
