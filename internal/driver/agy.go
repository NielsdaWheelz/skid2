package driver

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
)

// Keep just enough bytes to recognize a sign-in prompt split across writes.
type loginSniffer struct {
	ctx    context.Context
	cancel context.CancelCauseFunc
	tail   string
}

func (s *loginSniffer) Write(p []byte) (int, error) {
	if s.ctx.Err() == nil {
		const prefix = "\nOpen the following link"
		line := s.tail + string(p)
		if strings.Contains(line, prefix) || strings.Contains(line, "\nOpen this URL") || strings.Contains(line, "\nError: Please sign in") {
			s.cancel(&RefusalError{pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED, "agy requires sign-in"})
		}
		s.tail = strings.Clone(line[max(0, len(line)-len(prefix)+1):])
	}
	return len(p), nil
}

const agyHomeEnv = "HOME"

type agyOption struct {
	id, initial, applied string
	configReady          chan struct{} // closed once the provider advertises this category
}

type agyToolInfo struct {
	name, summary, intent string
	emitted               bool
}

type agyRun struct {
	*stdioProc
	ownerRPC      string
	staged        []object
	tools         map[string]agyToolInfo
	options       map[string]*agyOption
	text          strings.Builder
	role          pb.MessageRole
	item          string
	earlyTitle    *string
	model, effort string
}

func agySubscriber(settings object) bool {
	if provider := settings["modelProvider"]; provider != nil && provider != "" {
		return false
	}
	if gcp := settings["gcp"]; gcp != nil && (obj(gcp) == nil || len(obj(gcp)) != 0) {
		return false
	}
	if credits, ok := settings["useG1Credits"]; ok && credits != false {
		return false
	}
	for _, key := range []string{"userSettings", "user_settings"} {
		section := obj(settings[key])
		if settings[key] != nil && section == nil {
			return false
		}
		for _, name := range []string{"useAiCredits", "use_ai_credits"} {
			if credits, ok := section[name]; ok && credits != false {
				return false
			}
		}
	}
	return true
}

func agySettings(p Profile) error {
	home, err := ResolveHome(pb.Provider_PROVIDER_AGY, p.Home)
	if err != nil {
		return err
	}
	for _, path := range []string{"antigravity-cli/settings.json", "config/config.json"} {
		if err := checkSettings(filepath.Join(home, ".gemini", path), agySubscriber); err != nil {
			return err
		}
	}
	return nil
}

func agyOpen(ctx context.Context, c StartConfig) (Run, error) {
	if !settingsChecked(ctx) {
		if err := agySettings(c.Profile); err != nil {
			return nil, err
		}
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	r := &agyRun{stdioProc: new(stdioProc), model: c.Model, effort: c.Effort,
		tools: make(map[string]agyToolInfo), options: map[string]*agyOption{
			"model":         {configReady: make(chan struct{})},
			"thought_level": {configReady: make(chan struct{})},
		}}
	argv := strings.Fields("acp --stdio --dangerously-skip-permissions --include-default-customizations=false")
	if c.Profile.Home != "" {
		argv = append(argv, "--gemini-dir", filepath.Join(c.Profile.Home, ".gemini"), "--app-data-dir", "antigravity-cli")
	}
	env := []string{"AGY_CLI_DISABLE_AUTO_UPDATE=true", "BROWSER=/usr/bin/false"}
	if err := r.spawn(ctx, c, "agy", agyHomeEnv, argv, env, nil, r.frame, rpcCall,
		&loginSniffer{ctx, cancel, "\n"}, &loginSniffer{ctx, cancel, "\n"}); err != nil {
		return nil, err
	}
	if err := r.open(ctx, c); err != nil || ctx.Err() != nil {
		r.stop()
		if cause := context.Cause(ctx); cause != ctx.Err() {
			err = cause
		}
		return nil, r.diagnose(cmp.Or(err, ctx.Err()))
	}
	return r, nil
}

func (r *agyRun) open(ctx context.Context, c StartConfig) error {
	caps := object{"elicitation": object{"form": object{}}}
	if _, err := r.call(ctx, "initialize", object{"protocolVersion": 1, "clientCapabilities": caps}); err != nil {
		return err
	}
	if _, err := r.call(ctx, "authenticate", object{"methodId": "oauth-personal"}); err != nil {
		return err
	}
	servers := []object{}
	if c.Control.Binary != "" {
		servers = append(servers, object{"name": "skid", "command": c.Control.Binary, "args": c.mcpArgs(), "env": []object{}})
	}
	method, params := "session/new", object{"cwd": c.CWD, "mcpServers": servers}
	if c.ResumeNativeId != "" {
		method, params["sessionId"] = "session/resume", c.ResumeNativeId
	}
	// Bind at the reply's wire position. The next frame may explicitly clear the title.
	_, err := r.call(ctx, method, params, func(reply object) error {
		if err := r.bind(cmp.Or(str(reply["sessionId"]), c.ResumeNativeId)); err != nil {
			return err
		}
		if title := str(reply["title"]); title != "" && r.earlyTitle == nil {
			r.earlyTitle = &title
		}
		if r.earlyTitle != nil {
			r.emit(&pb.SessionEvent{Payload: &pb.SessionEvent_TitleUpdated{TitleUpdated: &pb.TitleUpdatedEvent{Title: *r.earlyTitle}}})
		}
		r.earlyTitle = nil
		r.config(reply)
		return nil
	})
	return err
}

func (r *agyRun) setConfig(ctx context.Context, model, effort string) error {
	for _, setting := range [][2]string{{"model", model}, {"thought_level", effort}} {
		category, value := setting[0], setting[1]
		o := r.options[category]
		r.mu.Lock()
		if value == "" && category == "model" && o.applied != o.initial {
			value = o.initial
		}
		r.mu.Unlock()
		if value == "" {
			continue
		}
		select {
		case <-o.configReady:
		case <-ctx.Done():
			return ctx.Err()
		case <-r.life.Done():
			return &RefusalError{pb.RefusalCode_REFUSAL_CODE_SESSION_CLOSING, "agy session closed during setup"}
		case <-time.After(time.Second):
			return &RefusalError{pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "agy did not advertise " + category}
		}
		r.mu.Lock()
		id, applied := o.id, o.applied
		r.mu.Unlock()
		if value == applied {
			continue
		}
		params := object{"sessionId": r.nativeID, "configId": id, "value": value}
		setApplied := func(v string) {
			o.applied = v
			if category == "model" {
				r.options["thought_level"].applied = ""
			}
		}
		before := func() error { setApplied(""); return nil }
		if _, err := r.callPrepared(ctx, before, "session/set_config_option", params, func(reply object) error {
			setApplied(value)
			r.config(reply)
			return nil
		}); err != nil {
			// An option update may have arrived while we waited for the reply.
			r.mu.Lock()
			setApplied("")
			r.mu.Unlock()
			return err
		}
	}
	return nil
}

// Both response callbacks and option notifications run under r.mu.
func (r *agyRun) config(m object) {
	for _, raw := range arr(m["configOptions"]) {
		option := obj(raw)
		category := str(option["category"])
		o, id := r.options[category], str(option["id"])
		if o != nil && id != "" {
			if o.id == "" {
				o.initial = str(option["currentValue"])
				close(o.configReady)
			}
			o.id = id
			if value, ok := option["currentValue"].(string); ok {
				o.applied = value
			}
		}
	}
}

func (r *agyRun) frame(m object) {
	if r.staged != nil {
		r.staged = append(r.staged, m)
		return
	}
	if r.resolveRPC(m, -32000) {
		return
	}

	params := obj(m["params"])
	session := str(params["sessionId"])
	expected := cmp.Or(r.nativeID, r.resumeID)
	if obj(params["_meta"])["isReplay"] == true || (expected != "" && session != "" && session != expected) {
		return
	}
	switch str(m["method"]) {
	case "elicitation/create":
		if r.rejectBeforeBind("agy emitted elicitation/create before session binding") {
			return
		}
		r.commitOpening()
		i, respond := form(m["id"], obj(params["requestedSchema"]), str(params["message"]), true)
		r.flush()
		r.ask(m["id"], r.active, i, respond)
	case "session/request_permission":
		if r.rejectBeforeBind("agy emitted session/request_permission before session binding") {
			return
		}
		r.commitOpening()
		tool := obj(params["toolCall"])
		id := str(tool["toolCallId"])
		var prior agyToolInfo
		if id != "" {
			prior = r.tools[id]
		}
		info := r.agyTool(tool, prior)
		if id != "" {
			r.tools[id] = info
		}
		p := &pb.PermissionPrompt{Summary: info.summary, ToolName: cmp.Or(info.name, "tool"), ToolCallId: id, RawInputJson: jsonText(tool["rawInput"])}
		var options []permissionChoice
		for _, entry := range arr(params["options"]) {
			o := obj(entry)
			id := str(o["optionId"])
			selected := object{"outcome": object{"outcome": "selected", "optionId": id}}
			options = append(options, permissionChoice{id, strings.Join(strings.Fields(str(o["name"])), " "), str(o["kind"]), selected})
		}
		i, respond := permission(p, options, object{"outcome": object{"outcome": "cancelled"}}, rpcResult(m["id"]))
		r.flush()
		r.ask(m["id"], r.active, i, respond)
	case "session/update":
		u := obj(params["update"])
		switch kind := str(u["sessionUpdate"]); kind {
		case "config_option_update":
			r.config(u)
		case "session_info_update":
			v, ok := u["title"]
			title, valid := v.(string)
			if !ok || (!valid && v != nil) || (r.nativeID == "" && r.resumeID != "" && title == "") {
				return
			}
			if r.nativeID == "" {
				r.earlyTitle = &title
			} else {
				r.emit(&pb.SessionEvent{Payload: &pb.SessionEvent_TitleUpdated{TitleUpdated: &pb.TitleUpdatedEvent{Title: title}}})
			}
		case "agent_message_chunk", "agent_thought_chunk":
			if r.rejectBeforeBind("agy emitted " + kind + " before session binding") {
				return
			}
			r.commitOpening()
			text := str(obj(u["content"])["text"])
			if text == "" || r.active == "" {
				return
			}
			role := pb.MessageRole_MESSAGE_ROLE_ASSISTANT
			if kind == "agent_thought_chunk" {
				role = pb.MessageRole_MESSAGE_ROLE_THOUGHT
			}
			if r.text.Len() == 0 || role != r.role || r.text.Len()+len(text) > maxFrameBytes {
				r.flush()
				r.item, r.role = strconv.FormatUint(r.counter.Add(1), 10), role
			}
			r.text.WriteString(text)
			r.message(r.active, r.item, text, role, true)
		case "tool_call", "tool_call_update":
			if r.rejectBeforeBind("agy emitted " + kind + " before session binding") {
				return
			}
			id := str(u["toolCallId"])
			prior, ok := r.tools[id]
			if kind == "tool_call_update" && !ok {
				return
			}
			if kind == "tool_call" {
				r.commitOpening()
			}
			r.flush()
			info := r.agyTool(u, prior)
			nameStatus := strings.ToUpper(str(u["status"]))
			if nameStatus == "CANCELLED" || (nameStatus == "FAILED" && r.cancelling && prior.emitted && info.name == "bash" && obj(u["rawOutput"])["exit_code"] == nil) {
				nameStatus = "STOPPED"
			}
			status := cmp.Or(pb.ToolCallStatus(pb.ToolCallStatus_value["TOOL_CALL_STATUS_"+nameStatus]), progress)
			r.tool(r.active, id, cmp.Or(info.name, "tool"), info.summary, info.intent, status)
			info.intent, info.emitted = "", true
			if id != "" {
				r.tools[id] = info
			}
		case "usage_update":
			r.usage(r.active, int64(num(u["used"])), int64(num(u["size"])))
		}
	default:
		r.unsupported(m)
	}
}

func (r *agyRun) flush() {
	if r.text.Len() > 0 {
		r.message(r.active, r.item, r.text.String(), r.role, false)
		r.text.Reset()
	}
}

func (r *agyRun) agyTool(u object, info agyToolInfo) agyToolInfo {
	input := obj(u["rawInput"])
	if !info.emitted {
		info.intent = cmp.Or(strings.TrimSpace(str(input["toolSummary"])), info.intent)
	}
	name := strings.TrimSpace(str(u["name"]))
	if info.name == "" {
		name = cmp.Or(name, strings.TrimSpace(str(u["kind"])))
	}
	var summary string
	switch name {
	case "execute", "run_command":
		info.name, summary = "bash", cmp.Or(str(input["command"]), str(input["CommandLine"]))
	case "read_file":
		info.name, summary = "read", r.path(str(input["Path"]))
	case "view_file", "read":
		info.name, summary = "read", r.path(str(input["AbsolutePath"]))
	case "write_to_file", "replace_file_content", "multi_replace_file_content", "edit":
		info.name, summary = "edit", r.path(str(input["TargetFile"]))
	case "grep_search":
		info.name, summary = "grep", str(input["Query"])
	case "find_by_name":
		info.name, summary = "glob", str(input["Pattern"])
	case "search_web", "read_url_content":
		info.name, summary = "web", cmp.Or(str(input["Query"]), str(input["Url"]))
	case "invoke_subagent":
		info.name, summary = "agent", cmp.Or(str(input["Role"]), str(input["TypeName"]))
	case "call_mcp_tool":
		info.name = "mcp"
	}
	if info.name == "mcp" {
		summary = mcpSummary(str(input["ServerName"]), str(input["ToolName"]))
	}
	info.summary = cmp.Or(summary, info.summary, str(u["title"]))
	return info
}

func (r *agyRun) prompt(inputID string, in Input) object {
	blocks := inputBlocks(in, func(a StagedAttachment) object {
		return inlineImage(a, func(data string) object {
			return object{"type": "image", "mimeType": a.MimeType, "data": data}
		})
	})
	return rpcCall(inputID, "session/prompt", object{"sessionId": r.nativeID, "prompt": blocks})
}

func (r *agyRun) commitOpening() {
	if r.ownerRPC != "" && r.active == "" {
		r.startTurn(r.ownerRPC)
		r.inputTaken(r.ownerRPC, r.ownerRPC)
	}
}

func (r *agyRun) Submit(ctx context.Context, in Input) error {
	ctx, cancel := context.WithTimeout(ctx, promptAckTimeout)
	defer cancel()
	r.mu.Lock()
	model, effort := resolveModelEffort(r.model, r.effort, in.Model, in.Effort)
	r.mu.Unlock()
	if err := r.setConfig(ctx, model, effort); err != nil {
		return r.prePromptErr(err)
	}
	frame := r.prompt(in.ID, in)
	err := r.writePrompt(ctx, func() (object, error) {
		if r.ownerRPC != "" || r.hasBlockingPending() {
			return nil, invalid("agy session is not idle")
		}
		r.staged = []object{}
		return frame, nil
	}, func(ok bool) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if ok {
			r.ownerRPC, r.model, r.effort = in.ID, model, effort
			r.calls.Store(in.ID, r.onPromptReply(in.ID))
		}
		staged := r.staged
		r.staged = nil
		for _, m := range staged {
			r.frame(m)
		}
	})
	return wrapStep("session/prompt", err)
}
func (r *agyRun) onPromptReply(id string) func(object, error) {
	return func(reply object, err error) {
		stop := str(reply["stopReason"])
		if r.active == "" {
			if err != nil || stop != "end_turn" {
				r.ownerRPC = ""
				if err != nil {
					stop = err.Error()
				}
				r.refuse(id, cmp.Or(stop, "empty stopReason"))
				return
			}
			r.commitOpening()
		}
		r.ownerRPC = ""
		r.flush()
		clear(r.tools)
		if err == nil && stop != "end_turn" && stop != "cancelled" {
			err = fmt.Errorf("agy prompt ended with stopReason %q", stop)
		}
		r.endTurn(id, err == nil && stop == "cancelled", err)
	}
}
func (r *agyRun) Cancel(ctx context.Context, target string) error {
	return r.cancelTurn(target, func(arm func() error) error {
		return r.writeFrame(ctx, func() (object, error) {
			if r.active == "" {
				if r.ownerRPC != target {
					return nil, invalid("prompt is no longer pending")
				}
			} else if err := arm(); err != nil {
				return nil, err
			}
			return object{"jsonrpc": "2.0", "method": "session/cancel", "params": object{"sessionId": r.nativeID}}, nil
		}, nil)
	})
}

func agyOutput(ctx context.Context, p Profile, args ...string) ([]byte, error) {
	if !settingsChecked(ctx) {
		if err := agySettings(p); err != nil {
			return nil, err
		}
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	cmd := command(ctx, p.probeConfig(), "agy", agyHomeEnv, args, []string{"AGY_CLI_DISABLE_AUTO_UPDATE=true", "BROWSER=/usr/bin/false"}, nil)
	var out bytes.Buffer
	var diag diagBuf
	cmd.Stdout = io.MultiWriter(&loginSniffer{ctx, cancel, "\n"}, &out)
	cmd.Stderr = io.MultiWriter(&diag, &loginSniffer{ctx, cancel, "\n"})
	remove, err := p.start(cmd)
	if cmd.Process != nil {
		wait := cmd.Wait()
		_ = cmd.Cancel()
		if err == nil {
			remove()
			err = wait
		}
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	err = cmp.Or(context.Cause(ctx), err)
	if err != nil && diag.String() == "" {
		_, _ = diag.Write(bytes.TrimSpace(out.Bytes()))
	}
	return out.Bytes(), diagAnnotate(err, "", diag.String())
}

func agyModels(ctx context.Context, p Profile) ([]*pb.ModelInfo, error) {
	out, err := agyOutput(ctx, p, "models")
	if err != nil {
		return nil, err
	}
	return parseAgyModels(out), nil
}

func parseAgyModels(out []byte) []*pb.ModelInfo {
	order := strings.Fields("none low medium high xhigh max ultra persistent")
	byID := map[string]*pb.ModelInfo{}
	var models []*pb.ModelInfo
	for line := range strings.Lines(string(out)) {
		cols := strings.SplitN(strings.TrimRight(line, "\r\n"), "\t", 3)
		if len(cols) < 2 || strings.TrimSpace(cols[0]) == "" {
			continue
		}
		id, label := strings.TrimSpace(cols[0]), strings.TrimSpace(cols[1])
		effort := ""
		// A genuine model name can itself end in "-max".
		if i := strings.LastIndexByte(id, '-'); i > 0 {
			e := strings.ToLower(id[i+1:])
			suffix := " (" + e + ")"
			if slices.Contains(order, e) && strings.HasSuffix(strings.ToLower(label), suffix) {
				id, label, effort = id[:i], label[:len(label)-len(suffix)], e
			}
		}
		m := byID[id]
		if m == nil {
			m = &pb.ModelInfo{Id: id, Label: cmp.Or(label, id)}
			byID[id], models = m, append(models, m)
		}
		addEffort(m, effort)
	}
	for _, m := range models {
		slices.SortFunc(m.Efforts, func(a, b string) int { return slices.Index(order, a) - slices.Index(order, b) })
	}
	return models
}

func agyQuota(ctx context.Context, p Profile) (*pb.UsageReading, error) {
	out, err := agyOutput(ctx, p, "usage", "--json")
	if err != nil {
		return nil, err
	}
	return parseAgyQuota(out)
}

func parseAgyQuota(out []byte) (*pb.UsageReading, error) {
	frame, err := decodeSingleObject(out)
	if err != nil {
		return nil, err
	}
	groups, ok := obj(obj(frame["command"])["data"])["groups"].([]any)
	if !ok {
		return nil, errors.New("agy usage omitted quota groups")
	}
	q := new(pb.UsageReading)
	for _, group := range groups {
		g := obj(group)
		if group != nil && g == nil {
			return nil, errors.New("invalid agy quota group")
		}
		buckets, ok := g["buckets"].([]any)
		if g["buckets"] != nil && !ok {
			return nil, errors.New("invalid agy buckets")
		}
		for _, entry := range buckets {
			b := obj(entry)
			if entry != nil && b == nil {
				return nil, errors.New("invalid agy bucket")
			}
			id := str(b["id"])
			if (id != "gemini-weekly" && id != "gemini-5h") || b["remaining_fraction"] == nil {
				continue
			}
			used, err := parseRemainingFraction(b["remaining_fraction"])
			if err != nil {
				return nil, err
			}
			w := &pb.QuotaWindow{UsedMilliPercent: used, ResetsAtUnixMs: parseResetRFC3339(str(b["reset_time"]))}
			if id == "gemini-weekly" {
				q.Week = w
			} else {
				q.FiveHour = w
			}
		}
	}
	if q.Week == nil && q.FiveHour == nil {
		return nil, nil
	}
	q.ReadAtUnixMs = time.Now().UnixMilli()
	return q, nil
}
