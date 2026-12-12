package driver

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
)

func claudeUUID() string { return uuid.Must(uuid.NewRandomFromReader(rand.Reader)).String() }

func claudeControl(id, subtype string, body object) object {
	req := object{}
	maps.Copy(req, body)
	req["subtype"] = subtype
	return object{"type": "control_request", "request_id": id, "request": req}
}

func claudeCancel(ctx context.Context, r *run, _ string) error {
	return r.write(ctx, claudeControl(r.nextID(), "interrupt", nil))
}

func claudeSend(ctx context.Context, r *run, blocks []object) (string, error) {
	id := claudeUUID()
	r.update(func() { r.queued = append(r.queued, id) })
	err := r.write(ctx, object{"type": "user", "uuid": id, "message": object{"role": "user", "content": blocks}})
	if err != nil {
		r.update(func() { r.queued = slices.DeleteFunc(r.queued, func(s string) bool { return s == id }) })
		id = ""
	}
	return id, err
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
		r.resolved(requestKey(reqID), cancelled)
	case "system":
		if id := str(m["session_id"]); m["subtype"] == "init" && id != "" && id != r.native {
			r.fail(fmt.Errorf("claude reported session %q, expected %q", id, r.native))
			r.halt()
		}
		if title, ok := m["title"].(string); ok && m["subtype"] == "session_title_changed" {
			r.title(title)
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
		texts := make([]string, 0, 1)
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
				r.toolNames[id] = name
				r.tool(r.active, id, name, "", b["input"], pb.ToolCallStatus_TOOL_CALL_STATUS_IN_PROGRESS)
			case "tool_result":
				id := str(b["tool_use_id"])
				r.tool(r.active, id, r.toolNames[id], "", b["content"], toolStatus(false, b["is_error"] == true))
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
			r.usage(r.active, &pb.UsageUpdatedEvent{
				InputTokens: int64(num(u["input_tokens"])), OutputTokens: int64(num(u["output_tokens"])),
				CachedTokens: int64(num(u["cache_read_input_tokens"])),
			})
		}
		r.lastText = ""
		clear(r.toolNames)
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
		always := maps.Clone(allow)
		if suggestions := arr(req["permission_suggestions"]); len(suggestions) > 0 {
			always["updatedPermissions"] = suggestions
		}
		r.permission(id, p, []permissionChoice{
			choice("allow_once", "allow once", "allow_once", allow), choice("allow_always", "allow always", "allow_always", always),
			choice("reject_once", "reject once", "reject_once", deny), choice("reject_always", "reject always", "reject_always", deny),
		}, deny)
		return
	}
	r.ask(id, i, deny, func(a *pb.InteractionAnswer) (object, pb.InteractionDisposition, error) {
		plan, hasPlan := a.GetKind().(*pb.InteractionAnswer_ApprovePlan)
		switch {
		case i.GetQuestion() != nil && a.GetQuestionAnswers() != nil:
			answers := map[string]string{}
			for _, q := range i.GetQuestion().Items {
				values := a.GetQuestionAnswers().Answers[q.Id].GetValues()
				if len(values) == 0 {
					return nil, 0, fmt.Errorf("missing answer for %q", q.Id)
				}
				answers[q.Prompt] = strings.Join(values, ", ")
			}
			input["answers"] = answers
			return allow, answered, nil
		case i.GetPlanExit() != nil && hasPlan:
			if plan.ApprovePlan {
				return allow, accepted, nil
			}
			return deny, declined, nil
		}
		return nil, 0, errors.New("invalid claude interaction answer")
	})
}

func claudeQuota(ctx context.Context, p Profile) (*pb.HostQuotaReport, error) {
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
	data, err := readRegular(path, 8<<20)
	var config object
	switch {
	case err != nil:
		return nil, err
	case len(data) > 8<<20:
		return nil, errors.New("claude config exceeds 8 MiB")
	}
	if err := json.Unmarshal(data, &config); err != nil {
		return nil, err
	}
	account := str(obj(config["oauthAccount"])["accountUuid"])
	out := report(p, pb.Provider_PROVIDER_CLAUDE, account)
	cache := obj(config["cachedUsageUtilization"])
	at := int64(num(cache["fetchedAtMs"]))
	if account == "" || account != str(cache["accountUuid"]) || at <= 0 || at > out.ObservedAtUnixMs {
		return out, nil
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
			m.Balance, m.BalanceAtUnixMs = &pb.MeterBalance{Kind: &pb.MeterBalance_SharePercent{SharePercent: 100 - used}}, at
		}
		if reset, exists := row["resets_at"]; exists && reset == nil {
			m.Refill, m.RefillAtUnixMs = &pb.MeterRefill{Kind: &pb.MeterRefill_None{None: true}}, at
		} else if t, err := time.Parse(time.RFC3339, str(reset)); err == nil {
			m.Refill, m.RefillAtUnixMs = &pb.MeterRefill{Kind: &pb.MeterRefill_AtUnixMs{AtUnixMs: t.UnixMilli()}}, at
		}
	}
	weekly, fable := meters["weekly_all"], meters["weekly_scoped"]
	out.Meters = slices.DeleteFunc([]*pb.QuotaMeter{meters["session"], weekly, fable}, func(m *pb.QuotaMeter) bool {
		return counts[m] != 1 || (m.Refill == nil && m.Balance == nil)
	})
	capPercent := 2 * weekly.GetBalance().GetSharePercent()
	if counts[weekly] == 1 && weekly.Balance != nil && fable.GetBalance().GetSharePercent() > capPercent {
		fable.UsablePercent = new(uint32)
		if capPercent > 0 {
			*fable.UsablePercent = max(1, min(99, uint32(math.Round(capPercent))))
		}
	}
	return out, nil
}
