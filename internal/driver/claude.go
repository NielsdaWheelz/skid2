package driver

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
)

const claudeHomeEnv = "CLAUDE_CONFIG_DIR"

const (
	claudeAuth      = "ANTHROPIC_API_KEY ANTHROPIC_AUTH_TOKEN ANTHROPIC_PROFILE ANTHROPIC_FEDERATION_RULE_ID CLAUDE_CODE_OAUTH_TOKEN"
	claudeProviders = "CLAUDE_CODE_USE_BEDROCK CLAUDE_CODE_USE_VERTEX CLAUDE_CODE_USE_FOUNDRY CLAUDE_CODE_USE_MANTLE CLAUDE_CODE_USE_GOOGLE_CLOUD"
)

func claudeSubscriber(settings object) bool {
	if helper := settings["apiKeyHelper"]; helper != nil && helper != "" {
		return false
	}
	env := obj(settings["env"])
	if _, ok := settings["env"]; ok && env == nil {
		return false
	}
	switch env["ANTHROPIC_BASE_URL"] {
	case nil, "", "https://api.anthropic.com", "https://api.anthropic.com/":
	default:
		return false
	}
	for _, key := range strings.Fields(claudeAuth) {
		if value := env[key]; value != nil && value != "" {
			return false
		}
	}
	for _, key := range strings.Fields(claudeProviders) {
		switch strings.ToLower(fmt.Sprint(env[key])) {
		case "1", "true", "yes", "on":
			return false
		}
	}
	if raw, ok := env["ANTHROPIC_CUSTOM_HEADERS"]; ok {
		headers, ok := raw.(string)
		if !ok {
			return false
		}
		for _, line := range strings.FieldsFunc(headers, func(r rune) bool { return strings.ContainsRune("\n\r\v\f\x1c\x1d\x1e\u0085\u2028\u2029", r) }) {
			name, _, _ := strings.Cut(line, ":")
			switch strings.ToLower(strings.TrimSpace(name)) {
			case "authorization", "x-api-key", "host", "anthropic-organization-id":
				return false
			}
		}
	}
	return true
}

// Managed preferences can be binary plists. We cannot verify their route as JSON.
func checkClaudePreferences(dir, username string) error {
	const domain = "com.anthropic.claudecode.plist"
	for _, path := range []string{filepath.Join(dir, domain), filepath.Join(dir, username, domain)} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			return &RefusalError{pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED, "cannot verify subscription funding in " + path}
		}
	}
	return nil
}

func claudeProfileSettings(p Profile) error {
	home, err := ResolveHome(pb.Provider_PROVIDER_CLAUDE, p.Home)
	if err != nil {
		return err
	}
	admin := "/etc/claude-code"
	if runtime.GOOS == "darwin" {
		admin = "/Library/Application Support/ClaudeCode"
		owner, err := user.Current()
		if err != nil {
			return err
		}
		if err := checkClaudePreferences("/Library/Managed Preferences", owner.Username); err != nil {
			return err
		}
	}
	paths := []string{
		filepath.Join(home, "settings.json"), filepath.Join(home, "settings.local.json"),
		filepath.Join(home, "remote-settings.json"), filepath.Join(home, "state/hybrid-settings.json"),
		filepath.Join(admin, "managed-settings.json"), filepath.Join(admin, "managed-mcp.json"),
	}
	dir := filepath.Join(admin, "managed-settings.d")
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, entry := range entries {
		if name := entry.Name(); strings.HasSuffix(name, ".json") && !strings.HasPrefix(name, ".") {
			paths = append(paths, filepath.Join(dir, name))
		}
	}
	for _, path := range paths {
		if err := checkSettings(path, claudeSubscriber); err != nil {
			return err
		}
	}
	return nil
}

// CheckProjectSettings checks Claude settings in the effective working directory.
func CheckProjectSettings(resolvedCWD string) error {
	project := filepath.Join(resolvedCWD, ".claude")
	for _, name := range []string{"settings.json", "settings.local.json"} {
		if err := checkSettings(filepath.Join(project, name), claudeSubscriber); err != nil {
			return err
		}
	}
	return nil
}

func claudeSettings(c StartConfig) error {
	if err := claudeProfileSettings(c.Profile); err != nil {
		return err
	}
	cwd := c.ResolvedCWD
	if cwd == "" {
		var err error
		cwd, err = filepath.EvalSymlinks(c.CWD)
		if err != nil {
			return err
		}
	}
	return CheckProjectSettings(cwd)
}

func claudeControl(id, subtype string, body object) object {
	body["subtype"] = subtype
	return object{"type": "control_request", "request_id": id, "request": body}
}

type claudeBuffered struct {
	id, model, effort string
	setSettings       bool
	ack               chan error
}

type claudeRun struct {
	*stdioProc
	tools                                map[string][2]string
	toolToTask                           map[string]string
	buffered                             *claudeBuffered
	lastText, model, effort, activeModel string
	desync                               bool
	contextUsed, contextSize             int64
}

func claudeInit(ctx context.Context, c StartConfig, argv []string) (*claudeRun, object, error) {
	if !settingsChecked(ctx) {
		if err := claudeSettings(c); err != nil {
			return nil, nil, err
		}
	}
	r := &claudeRun{stdioProc: new(stdioProc), model: c.Model, effort: c.Effort,
		tools: make(map[string][2]string), toolToTask: make(map[string]string)}
	base := strings.Fields("--print --input-format stream-json --output-format stream-json --verbose")
	err := r.spawn(ctx, c, "claude", claudeHomeEnv, append(base, argv...), nil, []string{"CLAUDECODE"}, r.frame, claudeControl, nil, nil)
	if err != nil {
		return nil, nil, err
	}
	init, err := r.call(ctx, "initialize", object{}, func(init object) error {
		acct := obj(init["account"])
		// Stock subscription logins report the plan's display name and omit both sources.
		plan := strings.TrimPrefix(strings.ToLower(str(acct["subscriptionType"])), "claude ")
		key, hasKey := acct["apiKeySource"]
		raw, hasToken := acct["tokenSource"]
		token, isString := raw.(string)
		token = strings.TrimSpace(token)
		if (hasToken && !isString) || token == "none" || (token == "" && strings.TrimSpace(str(acct["email"])) == "") {
			return &RefusalError{pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED, "claude requires sign-in"}
		}
		if acct["apiProvider"] != "firstParty" || (hasKey && key != "none") ||
			!slices.Contains([]string{"pro", "max", "team", "ultra"}, plan) {
			return &RefusalError{pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED, "claude requires a subscription"}
		}
		if c.NativeID != "" { // probes have no session
			return r.bind(c.NativeID)
		}
		return nil
	})
	if err != nil {
		r.stop()
		return nil, nil, r.diagnose(err)
	}
	return r, init, nil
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
	r, _, err := claudeInit(ctx, c, argv)
	if err != nil {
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

func (r *claudeRun) writeUser(ctx context.Context, b *claudeBuffered, in TurnInput, eligible func() error) error {
	blocks := inputBlocks(in, func(a StagedAttachment) object {
		return inlineImage(a, func(data string) object {
			return object{"type": "image", "source": object{"type": "base64", "media_type": a.MimeType, "data": data}}
		})
	})
	err := r.writePrompt(ctx, func() (object, error) {
		if err := eligible(); err != nil {
			return nil, err
		}
		b.ack = make(chan error, 1)
		r.buffered = b
		return object{"type": "user", "uuid": b.id, "message": object{"role": "user", "content": blocks}}, nil
	})
	if err != nil {
		r.mu.Lock()
		if r.buffered == b {
			r.buffered = nil
		}
		r.mu.Unlock()
		return wrapStep("user", err)
	}
	return wrapStep("user", r.awaitAck(ctx, b.ack))
}

func (r *claudeRun) submitStart(ctx context.Context, expectedTurnID, inputID string, in TurnInput) error {
	// A background task can start (and finish) a continuation between writes.
	idleEligible := func() error {
		if r.active != "" || r.buffered != nil || r.hasBlockingPending() || (expectedTurnID != "" && r.promotableTurnID != expectedTurnID) {
			return &RefusalError{pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "claude session no longer eligible for this start"}
		}
		return nil
	}
	markDesync := func() error {
		if err := idleEligible(); err != nil {
			return err
		}
		r.desync = true
		return nil
	}
	r.mu.Lock()
	if err := idleEligible(); err != nil {
		r.mu.Unlock()
		return err
	}
	currentModel, currentEffort, desync := r.model, r.effort, r.desync
	r.mu.Unlock()
	model, effort := resolveModelEffort(currentModel, currentEffort, in.Model, in.Effort)
	if model != currentModel || desync {
		if _, err := r.callPrepared(ctx, markDesync, "set_model", object{"model": nullable(model)}, func(object) error {
			r.contextSize = 0
			return nil
		}); err != nil {
			return r.prePromptErr(err)
		}
		desync = true
	}
	if desync || effort != currentEffort {
		if _, err := r.callPrepared(ctx, markDesync, "apply_flag_settings", object{"settings": object{"effortLevel": nullable(effort)}}); err != nil {
			return r.prePromptErr(err)
		}
	}
	return r.writeUser(ctx, &claudeBuffered{id: inputID, model: model, effort: effort, setSettings: true}, in, idleEligible)
}

func (r *claudeRun) SendTurn(ctx context.Context, expectedTurnID, inputID string, in TurnInput) error {
	turnCtx, cancel := context.WithTimeout(ctx, promptAckTimeout)
	defer cancel()
	if expectedTurnID == "" {
		return r.submitStart(turnCtx, "", inputID, in)
	}
	err := r.writeUser(turnCtx, &claudeBuffered{id: inputID}, in, func() error {
		if r.buffered != nil {
			return &RefusalError{pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "claude input pending"}
		}
		return r.prepareSteerLocked(expectedTurnID, in.settingsChanged(r.model, r.effort))
	})
	if errors.Is(err, errPromote) {
		return r.submitStart(turnCtx, expectedTurnID, inputID, in)
	}
	return err
}

func (r *claudeRun) Cancel(ctx context.Context, expectedTurnID string) error {
	return r.cancelTurn(expectedTurnID, func(arm func() error) error {
		res, err := r.callPrepared(ctx, arm, "interrupt", object{"for_user_message_uuids": []string{expectedTurnID}, "cancel_queued": true})
		if str(res["turn"]) == "spared" {
			return &RefusalError{pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "turn spared"}
		}
		return err
	})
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
		return
	}
	permission := kind == "control_request" && req["subtype"] == "can_use_tool"
	if (output || permission) && r.rejectBeforeBind("claude emitted "+kind+" before session binding") {
		return
	}
	if scope != "" && (kind == "stream_event" || kind == "result") {
		return
	}
	if scope == "" && r.active == "" && (output || permission) {
		r.startTurn(uuid.NewString())
	}
	switch kind {
	case "command_lifecycle":
		cmdUUID := str(m["command_uuid"])
		if r.buffered == nil || r.buffered.id != cmdUUID {
			return
		}
		b := r.buffered
		var err error
		switch m["state"] {
		case "queued":
		case "started":
			r.buffered = nil
			if b.setSettings {
				r.model, r.effort, r.desync = b.model, b.effort, false
			}
			if r.active == "" {
				r.startTurn(cmdUUID)
			}
			r.inputTaken(cmdUUID, r.active)
		case "cancelled":
			err = &RefusalError{pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "steer cancelled before taken"}
			r.buffered = nil
			r.emit(&pb.SessionEvent{Payload: &pb.SessionEvent_InputRefusedId{InputRefusedId: cmdUUID}})
		default:
			return
		}
		// queued and started can arrive together before the writer wakes.
		select {
		case b.ack <- err:
		default:
		}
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
		runStart := 0
		flushText := func() {
			if runStart < len(texts) {
				r.message(r.active, scope, item, strings.Join(texts[runStart:], "\n"), pb.MessageRole_MESSAGE_ROLE_ASSISTANT, false)
				runStart = len(texts)
			}
		}
		for _, v := range blocks {
			b := obj(v)
			blockType := str(b["type"])
			if partial {
				blockType = strings.TrimSuffix(blockType, "_delta")
			}
			if blockType != "text" {
				flushText()
			}
			switch blockType {
			case "text":
				text := str(b["text"])
				if partial {
					r.message(r.active, scope, item, text, pb.MessageRole_MESSAGE_ROLE_ASSISTANT, true)
				} else if kind == "assistant" {
					texts = append(texts, text)
				} else if scope != "" {
					r.message(r.active, scope, item, text, pb.MessageRole_MESSAGE_ROLE_USER, false)
				}
			case "thinking":
				r.message(r.active, scope, item, str(b["thinking"]), pb.MessageRole_MESSAGE_ROLE_THOUGHT, partial)
			case "tool_use":
				id := str(b["id"])
				name, summary := r.claudeTool(str(b["name"]), b)
				intent := str(obj(b["input"])["description"])
				if id != "" {
					if _, seen := r.tools[id]; seen {
						intent = ""
					}
					r.tools[id] = [2]string{name, summary}
				}
				r.tool(r.active, scope, id, name, summary, intent, pb.ToolCallStatus_TOOL_CALL_STATUS_IN_PROGRESS)
			case "tool_result":
				id := str(b["tool_use_id"])
				status := pb.ToolCallStatus_TOOL_CALL_STATUS_COMPLETED
				if slices.ContainsFunc(arr(m["tool_result_meta"]), func(v any) bool {
					meta := obj(v)
					return meta["id"] == id && meta["call_ended"] == "stopped_during_run"
				}) {
					status = pb.ToolCallStatus_TOOL_CALL_STATUS_STOPPED
				} else if b["is_error"] == true {
					status = pb.ToolCallStatus_TOOL_CALL_STATUS_FAILED
				}
				var t [2]string
				if id != "" {
					t = r.tools[id]
					delete(r.tools, id)
				}
				r.tool(r.active, scope, id, cmp.Or(t[0], "tool"), t[1], "", status)
			}
		}
		flushText()
		if scope == "" && len(texts) > 0 {
			r.lastText = strings.Join(texts, "\n")
		}
	case "result":
		r.resultUsage(obj(m["modelUsage"]))
		reason := str(m["terminal_reason"])
		stopped := reason == "aborted_streaming" || reason == "aborted_tools"
		if !stopped {
			result, subtype, problems := str(m["result"]), str(m["subtype"]), arr(m["errors"])
			if m["is_error"] == true || (subtype != "" && subtype != "success") || len(problems) > 0 {
				r.fail(errors.New(strings.TrimSpace(subtype + " " + result + " " + fmt.Sprintln(problems...))))
			} else if reason != "" && reason != "completed" {
				r.fail(errors.New("claude turn ended with " + reason))
			} else if result != "" && result != r.lastText {
				r.message(r.active, "", item, result, pb.MessageRole_MESSAGE_ROLE_ASSISTANT, false)
			}
		}
		r.lastText = ""
		if r.endTurn(r.active, stopped) && r.buffered != nil {
			// A delayed interrupt must spare unrelated buffered input.
			r.reply(claudeControl(strconv.FormatUint(r.counter.Add(1), 10), "interrupt", object{"for_user_message_uuids": []string{r.buffered.id}}))
		}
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

var leadingCD = regexp.MustCompile(`^cd[ \t]+(?:--[ \t]+)?(` + singleQuoted + `|"[^$\x60\\"]*"|[A-Za-z0-9._/@:+-]+)[ \t]*(?:&&|;)[ \t]*`)

func (r *claudeRun) stripCD(command string) string {
	match := leadingCD.FindStringSubmatch(command)
	if match == nil || strings.TrimSpace(command[len(match[0]):]) == "" {
		return command
	}
	path := match[1]
	switch path[0] {
	case '\'':
		path = strings.ReplaceAll(path[1:len(path)-1], `'\''`, "'")
	case '"':
		path = path[1 : len(path)-1]
	}
	if !filepath.IsAbs(path) || hasParent(path) {
		return command
	}
	path = filepath.Clean(path)
	if path == r.resolvedCWD || !hasParent(r.cwd) && path == filepath.Clean(r.cwd) {
		return command[len(match[0]):]
	}
	return command
}

func (r *claudeRun) claudeTool(tool string, fields object) (string, string) {
	tool = strings.TrimSpace(tool)
	if strings.HasPrefix(strings.ToLower(tool), "mcp__") {
		server, name, _ := strings.Cut(tool[len("mcp__"):], "__")
		if summary := mcpSummary(server, name); summary != "" {
			return "mcp", summary
		}
	}
	name := normalizeToolName(tool)
	if command := str(obj(fields["input"])["command"]); name == "bash" && strings.TrimSpace(command) != "" {
		return name, toolLine(r.stripCD(command))
	}
	return name, r.summarizeInput(fields)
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
		name, summary := r.claudeTool(tool, req)
		p := &pb.PermissionPrompt{ToolName: name, Summary: summary,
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
	return claudeInit(ctx, p.probeConfig(), []string{"--no-session-persistence"})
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

var fableFamily = regexp.MustCompile(`(?i)^fable\b`)

func claudeQuota(ctx context.Context, p Profile) (*pb.UsageReading, error) {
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

func parseClaudeQuota(reply object) (*pb.UsageReading, error) {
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
	week, err := claudeWindow(seven)
	if err != nil {
		return nil, err
	}
	fiveHour, err := claudeWindow(five)
	if err != nil {
		return nil, err
	}
	rows, ok := scoped.([]any)
	if scoped != nil && !ok {
		return nil, errors.New("invalid claude model_scoped")
	}
	var fable *pb.QuotaWindow
	for _, v := range rows {
		row := obj(v)
		if v != nil && row == nil {
			return nil, errors.New("invalid claude model limit")
		}
		if !fableFamily.MatchString(str(row["display_name"])) {
			continue
		}
		w, err := claudeWindow(row)
		if err != nil {
			return nil, err
		}
		if fable == nil || w.GetUsedMilliPercent() > fable.UsedMilliPercent {
			fable = w
		}
	}
	if week == nil && fiveHour == nil && fable == nil {
		return nil, nil
	}
	return &pb.UsageReading{ReadAtUnixMs: time.Now().UnixMilli(), Week: week, FiveHour: fiveHour, Fable: fable}, nil
}

func claudeWindow(v any) (*pb.QuotaWindow, error) {
	row := obj(v)
	if v != nil && row == nil {
		return nil, errors.New("invalid claude quota window")
	}
	value := cmp.Or(row["utilization_precise"], row["utilization"])
	if value == nil {
		return nil, nil
	}
	used, err := parseMilliPercent(value)
	if err != nil {
		return nil, err
	}
	return &pb.QuotaWindow{UsedMilliPercent: used, ResetsAtUnixMs: parseResetRFC3339(str(row["resets_at"]))}, nil
}
