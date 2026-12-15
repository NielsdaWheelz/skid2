package driver

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	_ "modernc.org/sqlite"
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

type agyPrompt struct {
	id      string
	content []object
}

type agyOption struct {
	id          string
	applied     *string
	configReady chan struct{} // closed once the provider advertises this category
}

func agyOpen(ctx context.Context, r *run, c StartConfig) error {
	if _, err := r.call(ctx, "authenticate", object{"methodId": "oauth-personal"}, nil); err != nil {
		return err
	}
	method, params := "session/new", object{"cwd": r.CWD, "mcpServers": []object{}}
	if c.NativeID != "" {
		method, params["sessionId"] = "session/resume", c.NativeID
	}
	// Bind at the reply's wire position. The next frame may explicitly clear the title.
	_, err := r.call(ctx, method, params, nil, func(reply object) error {
		if err := r.bind(cmp.Or(str(reply["sessionId"]), c.NativeID)); err != nil {
			return err
		}
		if title := str(reply["title"]); title != "" && r.earlyTitle == nil {
			r.earlyTitle = &title
		}
		if r.earlyTitle != nil {
			r.emit(&pb.SessionEvent{Payload: &pb.SessionEvent_TitleUpdated{TitleUpdated: &pb.TitleUpdatedEvent{Title: *r.earlyTitle}}})
		}
		r.opening, r.earlyTitle = false, nil
		return r.config(reply)
	})
	if err != nil {
		return err
	}
	return agySetConfig(ctx, r, c.Model, c.Effort)
}

func agySetConfig(ctx context.Context, r *run, model, effort string) error {
	for _, setting := range [][2]string{{"model", model}, {"thought_level", effort}} {
		category, value := setting[0], setting[1]
		o := r.options[category]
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
		id, applied := o.id, *o.applied
		r.mu.Unlock()
		if value == applied {
			continue
		}
		params := object{"sessionId": r.NativeID, "configId": id, "value": value}
		if _, err := r.call(ctx, "session/set_config_option", params, nil, func(reply object) error {
			*o.applied = value
			if category == "model" {
				*r.options["thought_level"].applied = ""
			}
			return r.config(reply)
		}); err != nil {
			return err
		}
	}
	return nil
}

// Both response callbacks and option notifications run under r.mu.
func (r *run) config(m object) error {
	for _, raw := range arr(m["configOptions"]) {
		option := obj(raw)
		o, id := r.options[str(option["category"])], str(option["id"])
		if o != nil && id != "" {
			if o.id == "" {
				close(o.configReady)
			}
			o.id = id
			if value, ok := option["currentValue"].(string); ok {
				*o.applied = value
			}
		}
	}
	return nil
}

func agyFrame(r *run, m object) {
	params := obj(m["params"])
	session := str(params["sessionId"])
	if obj(params["_meta"])["isReplay"] == true || (r.NativeID != "" && session != "" && session != r.NativeID) {
		return
	}
	switch str(m["method"]) {
	case "elicitation/create":
		r.form(m["id"], obj(params["requestedSchema"]), str(params["message"]))
	case "session/request_permission":
		tool := obj(params["toolCall"])
		p := &pb.PermissionPrompt{Summary: str(tool["title"]), ToolName: cmp.Or(str(tool["name"]), str(tool["kind"])),
			RawInputJson: jsonText(tool["rawInput"])}
		var options []permissionChoice
		for _, entry := range arr(params["options"]) {
			o := obj(entry)
			id := str(o["optionId"])
			selected := object{"outcome": object{"outcome": "selected", "optionId": id}}
			options = append(options, permissionChoice{id, strings.Join(strings.Fields(str(o["name"])), " "), str(o["kind"]), selected})
		}
		r.permission(m["id"], p, options, object{"outcome": object{"outcome": "cancelled"}})
	case "session/update":
		u := obj(params["update"])
		switch kind := str(u["sessionUpdate"]); kind {
		case "config_option_update":
			_ = r.config(u)
		case "session_info_update":
			v, ok := u["title"]
			title, valid := v.(string)
			if !ok || (!valid && v != nil) || (r.opening && r.NativeID != "" && title == "") {
				return
			}
			if r.opening {
				r.earlyTitle = &title
			} else {
				r.emit(&pb.SessionEvent{Payload: &pb.SessionEvent_TitleUpdated{TitleUpdated: &pb.TitleUpdatedEvent{Title: title}}})
			}
		case "agent_message_chunk", "agent_thought_chunk":
			text := str(obj(u["content"])["text"])
			if text == "" || r.active == "" {
				return
			}
			role := pb.MessageRole_MESSAGE_ROLE_ASSISTANT
			if kind == "agent_thought_chunk" {
				role = pb.MessageRole_MESSAGE_ROLE_THOUGHT
			}
			if r.text.Len() == 0 || role != r.role {
				agyFlush(r)
				r.item, r.role = strconv.FormatUint(r.counter.Add(1), 10), role
			}
			r.text.WriteString(text)
			r.message(r.active, r.item, text, role, true)
		case "tool_call", "tool_call_update":
			agyFlush(r)
			nameStatus := strings.ToUpper(str(u["status"]))
			if u["status"] == "cancelled" {
				nameStatus = "FAILED"
			}
			status := cmp.Or(pb.ToolCallStatus(pb.ToolCallStatus_value["TOOL_CALL_STATUS_"+nameStatus]), pb.ToolCallStatus_TOOL_CALL_STATUS_IN_PROGRESS)
			name := cmp.Or(str(u["name"]), str(u["kind"]))
			r.tool(r.active, str(u["toolCallId"]), name, str(u["title"]), u, status)
		case "usage_update":
			r.emit(&pb.SessionEvent{TurnId: r.active, Payload: &pb.SessionEvent_UsageUpdated{UsageUpdated: &pb.UsageUpdatedEvent{ContextUsed: int64(num(u["used"])), ContextSize: int64(num(u["size"]))}}})
		}
	default:
		r.unsupported(m)
	}
}

func agyFlush(r *run) {
	if r.text.Len() > 0 {
		r.message(r.active, r.item, r.text.String(), r.role, false)
		r.text.Reset()
	}
}

func agySend(ctx context.Context, r *run, m TurnInput, blocks []object, active string) (string, error) {
	p := agyPrompt{id: strconv.FormatUint(r.counter.Add(1), 10), content: blocks}
	switch {
	case ctx.Err() != nil:
		return "", ctx.Err()
	case r.closing.Load() || r.life.Err() != nil:
		return "", &RefusalError{pb.RefusalCode_REFUSAL_CODE_SESSION_CLOSING, "agy session is closing"}
	case active != "":
		r.queue = append(r.queue, p)
		return p.id, nil
	}
	if err := agySetConfig(ctx, r, m.Model, m.Effort); err != nil {
		return "", err
	}
	if err := agyStartPrompt(ctx, r, p); err != nil {
		return "", err
	}
	return p.id, nil
}

// promptMu is held until the prompt has been written. scan never takes it.
func agyStartPrompt(ctx context.Context, r *run, p agyPrompt) error {
	r.mu.Lock()
	r.turn(p.id, true)
	r.mu.Unlock()
	written := make(chan error, 1)
	r.work.Go(func() {
		path := filepath.Join(cmp.Or(r.Profile.Home, os.Getenv("HOME")), ".gemini", "antigravity-cli", "conversations", r.NativeID+".db")
		prior := agyStep(path, "SELECT coalesce(max(idx), -1) FROM steps")
		reply, err := r.call(ctx, "session/prompt", object{"sessionId": r.NativeID, "prompt": p.content}, written)
		stop := str(reply["stopReason"])
		const terminal = "SELECT step_type FROM steps WHERE idx > ? AND step_type IN (15, 17) ORDER BY idx DESC LIMIT 1"
		if stop == "end_turn" && prior >= -1 && agyStep(path, terminal, prior) == 17 {
			err = errors.New("agy ended the turn with a native error step")
		} else if err == nil && (stop == "" || stop == "refusal") {
			err = fmt.Errorf("agy prompt ended with stopReason %q", stop)
		}
		r.promptMu.Lock()
		defer r.promptMu.Unlock()
		r.mu.Lock()
		agyFlush(r)
		if err != nil {
			r.fail(err)
		}
		r.turn(p.id, false)
		r.mu.Unlock()
		if len(r.queue) > 0 && !r.closing.Load() && r.life.Err() == nil {
			next := r.queue[0]
			r.queue = slices.Delete(r.queue, 0, 1)
			_ = agyStartPrompt(r.life, r, next)
		}
	})
	return <-written
}

// An absent journal starts at -1. An unreadable cursor (-2) cannot delimit this turn.
func agyStep(path, query string, args ...any) int64 {
	uri := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&_pragma=busy_timeout(2000)"}
	db, err := sql.Open("sqlite", uri.String())
	if err == nil {
		defer func() { _ = db.Close() }()
		var idx int64
		if err = db.QueryRow(query, args...).Scan(&idx); err == nil {
			return idx
		}
	}
	if _, statErr := os.Stat(path); errors.Is(statErr, os.ErrNotExist) || strings.Contains(err.Error(), "no such table: steps") {
		return -1
	}
	return -2
}

func agyOutput(ctx context.Context, p Profile, args ...string) ([]byte, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	cmd := command(ctx, p.probeConfig(), args...)
	var out bytes.Buffer
	cmd.Stdout = io.MultiWriter(&loginSniffer{ctx, cancel, "\n"}, &out)
	cmd.Stderr = &loginSniffer{ctx, cancel, "\n"}
	err := cmd.Run()
	if cmd.Process != nil {
		_ = cmd.Cancel()
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	return out.Bytes(), cmp.Or(context.Cause(ctx), err)
}

func agyModels(ctx context.Context, p Profile) ([]*pb.ModelInfo, error) {
	out, err := agyOutput(ctx, p, "models")
	if err != nil {
		return nil, err
	}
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
	return models, nil
}

func agyQuota(ctx context.Context, p Profile) ([]*pb.QuotaMeter, error) {
	out, err := agyOutput(ctx, p, "usage", "--json")
	if err != nil {
		return nil, err
	}
	var frame object
	if err := json.Unmarshal(out, &frame); err != nil {
		return nil, err
	}
	groups := arr(obj(obj(frame["command"])["data"])["groups"])
	if groups == nil {
		return nil, errors.New("agy usage omitted quota groups")
	}
	var meters []*pb.QuotaMeter
	for _, group := range groups {
		for _, entry := range arr(obj(group)["buckets"]) {
			b := obj(entry)
			id, window := str(b["id"]), str(b["window"])
			pool := strings.TrimSuffix(id, "-"+window)
			duration := map[string]uint32{"5h": 300, "weekly": 10080}[window]
			fraction, valid := b["remaining_fraction"].(float64)
			if valid && duration > 0 && id != "" {
				reset, _ := time.Parse(time.RFC3339, str(b["reset_time"]))
				meters = append(meters, meter(id, pool, duration, fraction*100, reset.UnixMilli()))
			}
		}
	}
	return meters, nil
}
