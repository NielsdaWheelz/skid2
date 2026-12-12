package driver

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	_ "modernc.org/sqlite"
)

type agyPrompt struct {
	id      string
	content []object
}

type agyState struct {
	// promptMu orders prompt writes, cancellation and advancement independently of scan.
	promptMu  sync.Mutex
	work      sync.WaitGroup
	queue     []agyPrompt
	configIDs map[string]chan string
	closing   atomic.Bool
	text      strings.Builder
	role      pb.MessageRole
	item      string
}

func agyOpen(ctx context.Context, r *run, resume string) error {
	if _, err := r.call(ctx, "authenticate", object{"methodId": "oauth-personal"}, nil); err != nil {
		return err
	}
	method, params := "session/new", object{"cwd": r.cfg.CWD, "mcpServers": []object{}}
	if resume != "" {
		method, params["sessionId"] = "session/resume", resume
	}
	// Bind at the reply's wire position. The next frame may explicitly clear the title.
	_, err := r.call(ctx, method, params, nil, func(reply object) error {
		if err := r.bind(cmp.Or(str(reply["sessionId"]), resume)); err != nil {
			return err
		}
		if r.earlyTitle != nil {
			r.title(*r.earlyTitle)
		} else if title := str(reply["title"]); title != "" {
			r.title(title)
		}
		r.opening, r.earlyTitle = false, nil
		return r.config(reply)
	})
	if err != nil {
		return err
	}
	for _, setting := range [][2]string{{"model", r.cfg.Model}, {"thought_level", r.cfg.Effort}} {
		if setting[1] == "" {
			continue
		}
		select {
		case id := <-r.configIDs[setting[0]]:
			params := object{"sessionId": r.native, "configId": id, "value": setting[1]}
			if _, err := r.call(ctx, "session/set_config_option", params, nil, r.config); err != nil {
				return err
			}
		case <-ctx.Done():
			return ctx.Err()
		case <-r.life.Done():
			return &RefusalError{pb.RefusalCode_REFUSAL_CODE_SESSION_CLOSING, "agy session closed during setup"}
		case <-time.After(time.Second):
			return &RefusalError{pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "agy did not advertise " + setting[0]}
		}
	}
	return nil
}

func (s *agyState) config(m object) error {
	for _, raw := range arr(m["configOptions"]) {
		o := obj(raw)
		if slot, id := s.configIDs[str(o["category"])], str(o["id"]); slot != nil && id != "" {
			// Replace a buffered id without racing the startup reader.
			select {
			case <-slot:
			default:
			}
			slot <- id
		}
	}
	return nil
}

func agyFrame(r *run, m object) {
	params := obj(m["params"])
	session := str(params["sessionId"])
	if obj(params["_meta"])["isReplay"] == true || (r.native != "" && session != "" && session != r.native) {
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
			options = append(options, choice(id, str(o["name"]), str(o["kind"]), selected))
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
			if !ok || (!valid && v != nil) || (r.opening && r.native != "" && title == "") {
				return
			}
			if r.opening {
				r.earlyTitle = &title
			} else {
				r.title(title)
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
			if r.agyState.text.Len() == 0 || role != r.agyState.role {
				agyFlush(r)
				r.agyState.item, r.agyState.role = r.nextID(), role
			}
			r.agyState.text.WriteString(text)
			r.message(r.active, r.agyState.item, text, role, true)
		case "tool_call", "tool_call_update":
			agyFlush(r)
			status := pb.ToolCallStatus_value["TOOL_CALL_STATUS_"+strings.ToUpper(str(u["status"]))]
			if u["status"] == "cancelled" {
				status = int32(pb.ToolCallStatus_TOOL_CALL_STATUS_FAILED)
			}
			status = cmp.Or(status, int32(pb.ToolCallStatus_TOOL_CALL_STATUS_IN_PROGRESS))
			name := cmp.Or(str(u["name"]), str(u["kind"]))
			r.tool(r.active, str(u["toolCallId"]), name, str(u["title"]), u, pb.ToolCallStatus(status))
		case "usage_update":
			r.usage(r.active, &pb.UsageUpdatedEvent{ContextUsed: int64(num(u["used"])), ContextSize: int64(num(u["size"]))})
		}
	default:
		r.unsupported(m)
	}
}

func agyFlush(r *run) {
	s := &r.agyState
	if s.text.Len() > 0 {
		r.message(r.active, s.item, s.text.String(), s.role, false)
		s.text.Reset()
	}
}

func agySend(ctx context.Context, r *run, blocks []object) (string, error) {
	p := agyPrompt{id: r.nextID(), content: blocks}
	r.promptMu.Lock()
	defer r.promptMu.Unlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if r.closing.Load() || r.life.Err() != nil {
		return "", &RefusalError{pb.RefusalCode_REFUSAL_CODE_SESSION_CLOSING, "agy session is closing"}
	}
	if r.activeID() != "" {
		r.agyState.queue = append(r.agyState.queue, p)
	} else if err := agyStartPrompt(ctx, r, p); err != nil {
		return "", err
	}
	return p.id, nil
}

// promptMu is held until the prompt has been written. scan never takes it.
func agyStartPrompt(ctx context.Context, r *run, p agyPrompt) error {
	r.update(func() { r.turn(p.id, true) })
	path := filepath.Join(cmp.Or(r.cfg.Profile.Home, os.Getenv("HOME")), ".gemini", "antigravity-cli", "conversations", r.native+".db")
	prior := agyStep(path, "SELECT coalesce(max(idx), -1) FROM steps")
	written := make(chan error, 1)
	r.work.Go(func() {
		params := object{"sessionId": r.native, "prompt": p.content}
		reply, err := r.call(ctx, "session/prompt", params, written)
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

func agyCancel(ctx context.Context, r *run, turn string) error {
	r.promptMu.Lock()
	defer r.promptMu.Unlock()
	if turn != "" && r.activeID() != turn {
		return &RefusalError{pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "agy turn is no longer active"}
	}
	return r.write(ctx, object{"jsonrpc": "2.0", "method": "session/cancel", "params": object{"sessionId": r.native}})
}

func agyQuota(ctx context.Context, p Profile) (*pb.HostQuotaReport, error) {
	cmd := command(ctx, Agy, StartConfig{Profile: p}, "usage", "--json")
	out, err := cmd.Output()
	if cmd.Process != nil {
		_ = cmd.Cancel()
	}
	if err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		return nil, err
	}
	var frame object
	if err := json.Unmarshal(out, &frame); err != nil {
		return nil, err
	}
	data := obj(obj(frame["command"])["data"])
	groups := arr(data["groups"])
	if groups == nil {
		return nil, errors.New("agy usage omitted quota groups")
	}
	account := str(data["email"])
	if account == "" {
		home, err := filepath.Abs(cmp.Or(p.Home, os.Getenv("HOME")))
		if err != nil {
			return nil, err
		}
		canonical, _ := filepath.EvalSymlinks(home)
		account = "agy:" + cmp.Or(canonical, home)
	}
	q := report(p, pb.Provider_PROVIDER_AGY, account)
	for _, group := range groups {
		for _, entry := range arr(obj(group)["buckets"]) {
			b := obj(entry)
			id, window := str(b["id"]), str(b["window"])
			pool := strings.TrimSuffix(id, "-"+window)
			duration := map[string]uint32{"5h": 300, "weekly": 10080}[window]
			fraction, valid := b["remaining_fraction"].(float64)
			if !valid || duration == 0 || id == "" {
				continue
			}
			reset, _ := time.Parse(time.RFC3339, str(b["reset_time"]))
			q.Meters = append(q.Meters, meter(id, pool, duration, fraction*100, q.ObservedAtUnixMs, reset.UnixMilli()))
		}
	}
	return q, nil
}
