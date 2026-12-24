package e2e

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"
	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	"github.com/NielsdaWheelz/skid2/internal/driver"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/emptypb"
)

func TestProviderSignOut(t *testing.T) {
	replayEnv(t)
	var profiles []driver.Profile
	for name, scenario := range map[string]string{"codex": "fault_signed_out", "claude": "fault_signed_out", "agy": "fault_signed_out_probe"} {
		profiles = append(profiles, configuredProfile(t, name, scenario, scenario, ""))
	}
	s := newStack(t, profiles, nil)
	for _, p := range snapshot(t, s).Hosts[0].Profiles {
		if len(p.Models) != 0 || !strings.Contains(p.UnavailableReason, "requires sign-in") {
			t.Fatal(p)
		}
	}
}

func TestSubscriptionAccounts(t *testing.T) {
	replayEnv(t)
	for _, name := range []string{"codex", "claude"} {
		t.Run(name, func(t *testing.T) {
			// A profile can switch accounts after a successful catalog probe.
			probe := configuredProfile(t, name, "fault_api_key", "fault_api_key", "")
			if _, err := driver.ListModels(t.Context(), probe); driver.ErrorCode(err) != pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED {
				t.Fatalf("probe: %v", err)
			}
			s := newStack(t, []driver.Profile{profile(t, name, "fault_api_key")}, nil)
			launch, err := s.StartSession(t.Context(), connect.NewRequest(&pb.StartSessionRequest{
				HostId: "host", ProfileKey: name, Cwd: t.TempDir(), InitialPrompt: "must not run", InputId: uuid.NewString(),
			}))
			check(t, err)
			id := launch.Msg.Session.SessionId
			reason := failedStart(t, s, id)
			in := getInput(t, s, id, "")
			if !strings.Contains(reason, "requires") || in.State != pb.InputState_INPUT_STATE_REFUSED || in.RefusalReason != reason {
				t.Fatal(reason, in)
			}
			for _, e := range events(t, s, "") {
				if e.GetNativeIdBound() != nil || e.GetMessage() != nil {
					t.Fatal(e)
				}
			}
		})
	}
}

func TestCodexPaginationAndLegacyQuota(t *testing.T) {
	replayEnv(t)
	legacy := configuredProfile(t, "codex", "fault_models_paginated", "fault_quota_legacy", "")
	named := configuredProfile(t, "codex", "fault_models_paginated", "fault_quota_named", "")
	named.Key = "named"
	s := newStack(t, []driver.Profile{legacy, named}, nil)
	for _, p := range snapshot(t, s).Hosts[0].Profiles {
		models := p.Models
		if len(models) != 2 || models[0].Id != "gpt-6.3-astra" || models[1].Id != "gpt-6.2-astra" {
			t.Fatal(models)
		}
	}
	eventually(t, func() bool {
		q := snapshot(t, s).Usage.Accounts
		return len(q) == 2 && q[0].ProfileKey == legacy.Key && q[1].ProfileKey == named.Key &&
			q[0].Reading.GetWeek().GetUsedMilliPercent() == 37_000 && q[0].Reading.Week.ResetsAtUnixMs == 15000 &&
			q[1].Reading.GetWeek().GetUsedMilliPercent() == 6_000 && q[1].Reading.Week.ResetsAtUnixMs == 30000 && q[1].Reading.FiveHour == nil
	})
}

func failedStart(t *testing.T, s *stack, id string) string {
	t.Helper()
	eventually(t, func() bool { return session(t, s, id).Phase == pb.SessionPhase_SESSION_PHASE_FAILED })
	return session(t, s, id).EndReason
}

func startFault(t *testing.T, p driver.Profile, model, effort string) (*stack, string) {
	t.Helper()
	s := newStack(t, []driver.Profile{p}, nil)
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	check(t, err)
	r, err := s.StartSession(t.Context(), connect.NewRequest(&pb.StartSessionRequest{HostId: "host", ProfileKey: p.Key, Cwd: cwd, Model: model, Effort: effort}))
	check(t, err)
	id := r.Msg.Session.SessionId
	eventually(t, func() bool { return session(t, s, id).Phase == pb.SessionPhase_SESSION_PHASE_IDLE })
	if !slices.ContainsFunc(spawns(t, p), func(x spawn) bool {
		return x.CWD == cwd && x.Env["SKID_SESSION_ID"] == id && x.Env["SKID_HUB_URL"] == s.url
	}) {
		t.Fatal("wrong session or working directory", id, cwd)
	}
	return s, id
}

func steer(id, turn, text string) *pb.SendMessageRequest {
	return &pb.SendMessageRequest{SessionId: id, InputId: uuid.NewString(), Text: text, Dispatch: &pb.SendMessageRequest_SteerTurnId{SteerTurnId: turn}}
}

func sendTurn(t *testing.T, s *stack, id, text, model string, effort *string) string {
	t.Helper()
	q := steer(id, "", text)
	q.Model, q.Effort = model, effort
	return submitTurn(t, s, q)
}

func submitTurn(t *testing.T, s *stack, q *pb.SendMessageRequest) string {
	t.Helper()
	_, err := s.SendMessage(t.Context(), connect.NewRequest(q))
	check(t, err)
	return takenTurn(t, s, q.SessionId, q.InputId)
}

func queue(t *testing.T, s *stack, id, text string) string {
	t.Helper()
	q := &pb.SendMessageRequest{SessionId: id, InputId: uuid.NewString(), Text: text, Dispatch: &pb.SendMessageRequest_Queue{Queue: &emptypb.Empty{}}}
	r, err := s.SendMessage(t.Context(), connect.NewRequest(q))
	check(t, err)
	if r.Msg.State != pb.InputState_INPUT_STATE_QUEUED {
		t.Fatal(r.Msg)
	}
	return q.InputId
}

func withdrawParked(t *testing.T, s *stack, id, inputID, text string) {
	t.Helper()
	if in := getInput(t, s, id, inputID); in.State != pb.InputState_INPUT_STATE_QUEUED {
		t.Fatal(in)
	}
	r, err := s.WithdrawInput(t.Context(), connect.NewRequest(&pb.WithdrawInputRequest{InputId: inputID}))
	check(t, err)
	if r.Msg.Payload.Text != text || getInput(t, s, id, inputID).State != pb.InputState_INPUT_STATE_WITHDRAWN {
		t.Fatal(r.Msg)
	}
}

func completedTurn(t *testing.T, s *stack, id, turn string) []*pb.SessionEvent {
	t.Helper()
	// A wake may reuse a provider turn id.
	incarnation := session(t, s, id).Incarnation
	var history []*pb.SessionEvent
	eventually(t, func() bool {
		history = events(t, s, id)
		return slices.ContainsFunc(history, func(e *pb.SessionEvent) bool {
			return e.Incarnation == incarnation && e.TurnId == turn && e.GetTurnLifecycle() != nil && !e.GetTurnLifecycle().Started
		})
	})
	return history
}

func cancellation(t *testing.T, events []*pb.SessionEvent, turn string) {
	t.Helper()
	for _, e := range events {
		if e.GetError() != nil {
			t.Fatal(e)
		}
		if end := e.GetTurnLifecycle(); e.TurnId == turn && end != nil && !end.Started {
			if !end.Stopped {
				t.Fatal(e)
			}
			return
		}
	}
	t.Fatal("missing turn completion")
}

func TestProviderInteractions(t *testing.T) {
	replayEnv(t)
	for name, mode := range map[string]string{"codex": "", "claude": "pipe_pressure", "agy": ""} {
		t.Run(name, func(t *testing.T) {
			p := configuredProfile(t, name, "", "", mode, "interactions")
			s, id := startFault(t, p, "", "")
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			live, err := s.SubscribeEvents(ctx, connect.NewRequest(&pb.SubscribeEventsRequest{SessionId: id, Snapshot: &pb.GetSnapshotRequest{}}))
			check(t, err)
			if !live.Receive() || live.Msg().GetSnapshot() == nil {
				t.Fatal("missing initial snapshot", live.Err())
			}
			q := steer(id, "", "review")
			q.Attachments = []*pb.AttachmentUpload{
				{Filename: "picture.png", MimeType: "image/png", Data: []byte("image")},
				{Filename: "notes.txt", MimeType: "text/plain", Data: []byte("notes")},
			}
			_, err = s.SendMessage(t.Context(), connect.NewRequest(q))
			check(t, err)
			pending := func(count int) []*pb.Interaction {
				t.Helper()
				var pending []*pb.Interaction
				eventually(t, func() bool {
					pending = session(t, s, id).PendingInteractions
					return len(pending) == count
				})
				for _, i := range pending {
					if !strings.HasPrefix(i.ProviderRequestId, "0:") {
						t.Fatal(i)
					}
				}
				return pending
			}
			next := func() *pb.Interaction { return pending(1)[0] }
			expected := map[string]pb.InteractionDisposition{}
			decision := map[bool]pb.InteractionDisposition{true: pb.InteractionDisposition_INTERACTION_DISPOSITION_ACCEPTED, false: pb.InteractionDisposition_INTERACTION_DISPOSITION_DECLINED}
			answer := func(i *pb.Interaction, a *pb.InteractionAnswer, want pb.InteractionDisposition) {
				t.Helper()
				_, err := s.AnswerInteraction(ctx, connect.NewRequest(&pb.AnswerInteractionRequest{SessionId: id, ProviderRequestId: i.ProviderRequestId, Answer: a}))
				check(t, err)
				expected[i.ProviderRequestId] = want
			}
			const (
				once   = pb.PermissionOptionKind_PERMISSION_OPTION_KIND_ALLOW_ONCE
				always = pb.PermissionOptionKind_PERMISSION_OPTION_KIND_ALLOW_ALWAYS
				deny   = pb.PermissionOptionKind_PERMISSION_OPTION_KIND_REJECT_ONCE
			)
			permit := func(tool, summary, call, choice string, kind pb.PermissionOptionKind, count int) {
				t.Helper()
				i := next()
				p := i.GetPermission()
				if !i.IsBlocking || p.GetToolName() != tool || p.ToolCallId != call || p.Summary != summary || len(p.Options) != count ||
					!slices.ContainsFunc(p.Options, func(o *pb.PermissionOption) bool {
						return o.OptionId == choice && o.OptionKind == kind && o.Label != ""
					}) {
					t.Fatal(i)
				}
				if call == "long" && (len(p.RawInputJson) < (16<<10)-1 || len(p.RawInputJson) > 16<<10 || !utf8.ValidString(p.RawInputJson)) {
					t.Fatal("truncation", len(p.RawInputJson))
				}
				answer(i, &pb.InteractionAnswer{Kind: &pb.InteractionAnswer_PermissionOptionId{PermissionOptionId: choice}}, decision[kind != deny])
			}
			question := func(values map[string]*pb.QuestionAnswer) {
				t.Helper()
				i := next()
				q := i.GetQuestion()
				if len(q.GetItems()) != len(values) {
					t.Fatal(i)
				}
				for _, item := range q.Items {
					if values[item.Id] == nil || item.Id == "q" && (i.IsBlocking || !item.Secret || !item.AllowOther || item.Prompt != "which?" || len(item.Options) != 1 || item.Options[0].Description != "desc") {
						t.Fatal(item)
					}
				}
				answer(i, &pb.InteractionAnswer{Kind: &pb.InteractionAnswer_QuestionAnswers{QuestionAnswers: &pb.QuestionAnswerMap{Answers: values}}}, pb.InteractionDisposition_INTERACTION_DISPOSITION_ANSWERED)
			}
			first := takenTurn(t, s, id, q.InputId)
			turn := first
			switch name {
			case "codex":
				permit("perms", "network", "policy", "decline", deny, 4)
				permit("perms", "network", "grant", "session", always, 4)
				permit("bash", "git status", "exec", "1", always, 3)
				permit("bash", "fetch", "net", "2", always, 4)
				permit("edit", "notes.txt", "edit", "accept", once, 4)
				question(map[string]*pb.QuestionAnswer{"q": {Values: []string{"x"}}})
				question(map[string]*pb.QuestionAnswer{"port": {Values: []string{"7"}}})
				i := next()
				if i.GetQuestion().GetMessage() != "https://example.test" {
					t.Fatal(i)
				}
				answer(i, &pb.InteractionAnswer{Kind: &pb.InteractionAnswer_Cancel{Cancel: true}}, pb.InteractionDisposition_INTERACTION_DISPOSITION_CANCELLED)
				// The two 1s and numeric 95 expire. Only string "95" may be answered.
				before := len(expected)
				for _, i := range pending(4) {
					expected[i.ProviderRequestId] = pb.InteractionDisposition_INTERACTION_DISPOSITION_EXPIRED
					if i.GetPermission().GetToolCallId() == "string" {
						expected[i.ProviderRequestId] = decision[true]
					}
				}
				if len(expected) != before+4 {
					t.Fatal(expected)
				}
				check(t, os.WriteFile(filepath.Join(p.Home, "withdraw"), nil, 0600))
				permit("edit", "", "string", "accept", once, 4)
			case "claude":
				permit("bash", "echo hi", "cmd", "allow_once", once, 3)
				permit("read", "notes.txt", "file", "allow_always", always, 3)
				permit("bash", "pwd", "long", "reject_once", deny, 3)
				question(map[string]*pb.QuestionAnswer{"choose": {Values: []string{"one", "other"}}})
				for _, approve := range []bool{true, false} {
					i := next()
					if i.GetPlanExit().GetPlanMarkdown() != "draft" {
						t.Fatal(i)
					}
					answer(i, &pb.InteractionAnswer{Kind: &pb.InteractionAnswer_ApprovePlan{ApprovePlan: approve}}, decision[approve])
				}
				expected[next().ProviderRequestId] = pb.InteractionDisposition_INTERACTION_DISPOSITION_CANCELLED
				check(t, os.WriteFile(filepath.Join(p.Home, "withdraw"), nil, 0600))
			case "agy":
				permit("bash", "echo hi", "cmd", "yes", once, 3)
				queued := queue(t, s, id, "queued")
				question(map[string]*pb.QuestionAnswer{"color": {Values: []string{"ochre"}}, "sizes": {}, "enabled": {Values: []string{"true"}}, "count": {Values: []string{"7"}}, "scale": {Values: []string{"1.5"}}})
				completedTurn(t, s, id, first)
				turn = takenTurn(t, s, id, queued)
				if turn == first {
					t.Fatal("queued prompt folded into first turn")
				}
			}
			history := completedTurn(t, s, id, turn)
			if row := session(t, s, id); len(row.PendingInteractions) != 0 || row.Title != "reviewed" {
				t.Fatal(row)
			}
			for role, text := range map[pb.MessageRole]string{pb.MessageRole_MESSAGE_ROLE_THOUGHT: "hmm", pb.MessageRole_MESSAGE_ROLE_ASSISTANT: "ok"} {
				if !slices.ContainsFunc(history, func(e *pb.SessionEvent) bool {
					m := e.GetMessage()
					return e.TurnId == first && m.GetRole() == role && !m.Partial && m.Text == text
				}) {
					t.Fatal("missing committed message", role, text)
				}
			}
			var partial []string
			for live.Receive() {
				e := live.Msg().GetEvent()
				if e.GetTurnLifecycle() != nil && !e.GetTurnLifecycle().Started {
					break
				}
				if m := e.GetMessage(); m.GetPartial() {
					if e.Seq != 0 || e.WorkerSeq != 0 || e.ScopeId != "" || e.TurnId != first {
						t.Fatal(e)
					}
					partial = append(partial, m.Text)
				}
			}
			check(t, live.Err())
			if !slices.Equal(partial, []string{"hmm", "ok"}) {
				t.Fatal("partials", partial)
			}
			type tool struct {
				id, name, summary string
				status            pb.ToolCallStatus
			}
			var tools []tool
			for _, e := range history {
				if v := e.GetInteractionResolved(); v != nil {
					if d, ok := expected[v.ProviderRequestId]; !ok || d != v.Disposition {
						t.Fatal("unexpected resolution", v, "want", d)
					}
					delete(expected, v.ProviderRequestId)
				}
				if c := e.GetToolCall(); c != nil {
					tools = append(tools, tool{e.ItemId, c.ToolName, c.Summary, c.Status})
				}
			}
			if len(expected) != 0 {
				t.Fatal("missing resolutions", expected)
			}
			const done, active = pb.ToolCallStatus_TOOL_CALL_STATUS_COMPLETED, pb.ToolCallStatus_TOOL_CALL_STATUS_IN_PROGRESS
			wantTools := map[string][]tool{
				"codex": {{"edit", "edit", "a.go, b.go", active}, {"edit", "edit", "input", done}, {"mcp", "mcp", "q", active}},
				"agy":   {{"cmd", "bash", "echo hi", done}, {"cmd", "tool", "", done}},
			}
			if !slices.Equal(tools, wantTools[name]) {
				t.Fatal(tools)
			}
			if !slices.ContainsFunc(history, func(e *pb.SessionEvent) bool {
				a := e.GetMessage().GetAttachments()
				return len(a) == 2 && a[0].Filename == "picture.png" && a[0].SizeBytes == 5 && a[0].MimeType == "image/png" &&
					a[0].Sha256 == fmt.Sprintf("%x", sha256.Sum256([]byte("image"))) && a[1].Filename == "notes.txt" && a[1].SizeBytes == 5 &&
					a[1].MimeType == "text/plain" && a[1].Sha256 == fmt.Sprintf("%x", sha256.Sum256([]byte("notes")))
			}) {
				t.Fatal("missing attachment metadata")
			}
			dir := filepath.Join(s.cache, "skid", "attach", id+"-0")
			for file, want := range map[string]string{q.InputId + "-0-picture.png": "image", q.InputId + "-1-notes.txt": "notes"} {
				data, err := os.ReadFile(filepath.Join(dir, file))
				check(t, err)
				if string(data) != want {
					t.Fatal(file)
				}
			}
			_, err = s.CloseSession(t.Context(), connect.NewRequest(&pb.CloseSessionRequest{SessionId: id}))
			check(t, err)
			eventually(t, func() bool {
				_, err := os.Stat(dir)
				return errors.Is(err, os.ErrNotExist) && session(t, s, id).Phase == pb.SessionPhase_SESSION_PHASE_ENDED
			})
		})
	}
}

func TestProviderSwitchAndCancel(t *testing.T) {
	replayEnv(t)
	for name, scenario := range map[string]string{"codex": "fault_switch_and_filter", "claude": "fault_rejected_switch", "agy": "fault_deferred_config_and_partial_switch"} {
		t.Run(name, func(t *testing.T) {
			s, id := startFault(t, profile(t, name, scenario), "first", "low")
			refuse := func(turn, model string, effort *string, code connect.Code) {
				t.Helper()
				q := steer(id, turn, "reject")
				q.Model, q.Effort = model, effort
				r, err := s.SendMessage(t.Context(), connect.NewRequest(q))
				if turn != "" {
					if connect.CodeOf(err) != code {
						t.Fatalf("switch %q: %v", model, err)
					}
				} else {
					check(t, err)
					if r.Msg.State != pb.InputState_INPUT_STATE_DISPATCHED {
						t.Fatal(r.Msg)
					}
					want := pb.InputState_INPUT_STATE_REFUSED
					if code == connect.CodeFailedPrecondition {
						want = pb.InputState_INPUT_STATE_UNKNOWN
					}
					eventually(t, func() bool { return getInput(t, s, id, q.InputId).State != pb.InputState_INPUT_STATE_DISPATCHED })
					if in := getInput(t, s, id, q.InputId); in.State != want || in.RefusalReason == "" {
						t.Fatal(in)
					}
				}
				if row := session(t, s, id); row.Model != "first" || row.Effort != "low" {
					t.Fatal(row)
				}
			}
			var first string
			if name == "codex" {
				refuse("", "missing", nil, connect.CodeFailedPrecondition)
				first = sendTurn(t, s, id, "recover", "", nil)
			} else {
				refuse("", "missing", nil, connect.CodeInvalidArgument)
				refuse("", "second", new("high"), connect.CodeInvalidArgument)
				// A rejected config must leave idle queue dispatch eligible.
				q := &pb.SendMessageRequest{SessionId: id, InputId: uuid.NewString(), Text: "recover", Dispatch: &pb.SendMessageRequest_Queue{Queue: &emptypb.Empty{}}}
				first = submitTurn(t, s, q)
			}
			eventually(t, func() bool { return session(t, s, id).ActiveTurnId == first })
			refuse(first, "second", nil, connect.CodeInvalidArgument)
			refuse(first, "", new(""), connect.CodeInvalidArgument)
			var queued string
			switch name {
			case "codex":
				if submitTurn(t, s, steer(id, first, "follow")) != first {
					t.Fatal("steer changed turn")
				}
			case "agy":
				queued = queue(t, s, id, "follow")
			}
			_, err := s.CancelTurn(t.Context(), connect.NewRequest(&pb.CancelTurnRequest{SessionId: id, TurnId: first}))
			check(t, err)
			history := completedTurn(t, s, id, first)
			cancellation(t, history, first)
			if name == "agy" {
				withdrawParked(t, s, id, queued, "follow")
			}
			if name == "codex" {
				var scoped []*pb.SessionEvent
				for _, e := range history {
					if e.ScopeId == "" {
						continue
					}
					if e.ScopeId != "foreign" || e.TurnId != first || e.WorkerSeq == 0 {
						t.Fatal(e)
					}
					scoped = append(scoped, e)
				}
				if len(scoped) != 2 || scoped[0].GetScopeLifecycle().GetStatus() != pb.ScopeStatus_SCOPE_STATUS_RUNNING ||
					scoped[1].GetMessage().GetText() != "foreign" || scoped[1].GetMessage().Partial {
					t.Fatal(scoped)
				}
			}
			for _, step := range []struct{ text, model, effort string }{{"switch", "second", "high"}, {"clear", "", ""}} {
				turn := sendTurn(t, s, id, step.text, step.model, &step.effort)
				if name == "codex" && step.text == "clear" {
					// The stale reply races a natural end. The same input starts a successor.
					next := submitTurn(t, s, steer(id, turn, "stale steer"))
					if next == turn {
						t.Fatal("stale steer folded into completed turn")
					}
					turn = next
				}
				history := completedTurn(t, s, id, turn)
				if row := session(t, s, id); row.Model != "second" || row.Effort != step.effort {
					t.Fatal(row)
				}
				for _, e := range history {
					if (e.ScopeId == "" && e.GetMessage().GetText() == "foreign") || e.GetTitleUpdated().GetTitle() == "foreign" || e.GetError() != nil {
						t.Fatal(e)
					}
				}
			}
		})
	}
}

func TestCodexMalformedAndFailedResume(t *testing.T) {
	replayEnv(t)
	p := profile(t, "codex", "fault_malformed", "fault_resume_error")
	s, id := startFault(t, p, "", "")
	sendTurn(t, s, id, "go", "", nil)
	check(t, os.WriteFile(filepath.Join(p.Home, "corrupt"), nil, 0600))
	eventually(t, func() bool { return session(t, s, id).Phase == pb.SessionPhase_SESSION_PHASE_FAILED })
	if !slices.ContainsFunc(events(t, s, id), func(e *pb.SessionEvent) bool {
		return e.GetError().GetCode() == pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR && strings.Contains(e.GetError().Message, "invalid character")
	}) {
		t.Fatal("no malformed frame error")
	}
	wake, err := s.SendMessage(t.Context(), connect.NewRequest(steer(id, "", "wake")))
	check(t, err)
	if reason := failedStart(t, s, id); wake.Msg.State != pb.InputState_INPUT_STATE_QUEUED || !strings.Contains(reason, "-32600") {
		t.Fatal(wake, reason)
	}
}

func TestCodexWakeBeforeFirstTurn(t *testing.T) {
	replayEnv(t)
	p := profile(t, "codex", "fault_idle", "session_full")
	s, id := startFault(t, p, "gpt-6.2-sol", "low")
	if native := session(t, s, id).NativeId; native != "empty" {
		t.Fatal(native)
	}
	_, err := s.CloseSession(t.Context(), connect.NewRequest(&pb.CloseSessionRequest{SessionId: id}))
	check(t, err)
	eventually(t, func() bool { return session(t, s, id).Phase == pb.SessionPhase_SESSION_PHASE_ENDED })
	// session_full requires thread/start and returns a different thread.
	completedTurn(t, s, id, sendTurn(t, s, id, "run echo hello and reply ok", "", nil))
	if row := session(t, s, id); row.NativeId != "id-3" || row.Phase != pb.SessionPhase_SESSION_PHASE_IDLE {
		t.Fatal(row)
	}
}

func TestClaudeWakeBeforeFirstTurn(t *testing.T) {
	replayEnv(t)
	p := profile(t, "claude", "fault_idle", "resume")
	s, id := startFault(t, p, "", "")
	native := session(t, s, id).NativeId
	_, err := s.CloseSession(t.Context(), connect.NewRequest(&pb.CloseSessionRequest{SessionId: id}))
	check(t, err)
	eventually(t, func() bool { return session(t, s, id).Phase == pb.SessionPhase_SESSION_PHASE_ENDED })
	history := completedTurn(t, s, id, sendTurn(t, s, id, "reply with one word ok", "", nil))
	var identities []string
	for _, run := range spawns(t, p) {
		if run.Env["SKID_SESSION_ID"] == id {
			identities = append(identities, run.Argv[slices.Index(run.Argv, "--mcp-config")-1])
		}
	}
	fresh := session(t, s, id).NativeId
	if fresh == "" || fresh == native || !slices.Equal(identities, []string{"--session-id=" + native, "--session-id=" + fresh}) {
		t.Fatal(identities)
	}
	var users int
	for _, e := range history {
		if e.GetMessage().GetRole() == pb.MessageRole_MESSAGE_ROLE_USER {
			users++
		}
	}
	if users != 1 || session(t, s, id).Phase != pb.SessionPhase_SESSION_PHASE_IDLE {
		t.Fatal(history)
	}
}

func TestClaudeUsageAndResumeIdentity(t *testing.T) {
	replayEnv(t)
	p := profile(t, "claude", "fault_synthetic_and_filter", "fault_resume_mismatch")
	s, id := startFault(t, p, "", "")
	for _, turn := range []struct {
		model      string
		used, size int64
	}{{"", 24, 1000000}, {"", 30, 1000000}, {"next", 50, 200000}} {
		tid := sendTurn(t, s, id, "go", turn.model, nil)
		history := completedTurn(t, s, id, tid)
		var readings [][2]int64
		var scoped []string
		for _, e := range history {
			if e.ScopeId != "" {
				if e.WorkerSeq == 0 || e.GetMessage().GetPartial() {
					t.Fatal(e)
				}
				switch {
				case e.GetMessage().GetText() == "foreign":
					scoped = append(scoped, e.ScopeId+":message")
				case e.GetToolCall() != nil && e.ItemId == "foreign":
					scoped = append(scoped, e.ScopeId+":tool")
				default:
					t.Fatal(e)
				}
				continue
			}
			if e.GetMessage().GetText() == "foreign" || e.GetToolCall() != nil {
				t.Fatal(e)
			}
			if u := e.GetUsageUpdated(); u != nil && e.TurnId == tid {
				readings = append(readings, [2]int64{u.ContextUsed, u.ContextSize})
			}
		}
		if !slices.Equal(scoped, []string{"parent:message", "parent:tool", "child:message", "child:tool"}) {
			t.Fatal(scoped)
		}
		want := [][2]int64{{turn.used, turn.size}}
		if turn.used == 30 {
			want = append(want, want[0])
		}
		if !slices.Equal(readings, want) {
			t.Fatalf("usage %v, want %v", readings, want)
		}
	}
	_, err := s.CloseSession(t.Context(), connect.NewRequest(&pb.CloseSessionRequest{SessionId: id}))
	check(t, err)
	eventually(t, func() bool { return session(t, s, id).Phase == pb.SessionPhase_SESSION_PHASE_ENDED })
	sendTurn(t, s, id, "wake", "", nil)
	check(t, os.WriteFile(filepath.Join(p.Home, "mismatch"), nil, 0600))
	eventually(t, func() bool { return session(t, s, id).Phase == pb.SessionPhase_SESSION_PHASE_FAILED })
	if !slices.ContainsFunc(events(t, s, id), func(e *pb.SessionEvent) bool {
		return e.Incarnation > 0 && strings.Contains(e.GetError().GetMessage(), "stranger")
	}) {
		t.Fatal("no resume identity error")
	}
}

func TestAgySignInAndRefusal(t *testing.T) {
	replayEnv(t)
	p := profile(t, "agy", "fault_signin_split_open", "fault_signin_stdout", "fault_signin_rpc", "fault_refusal", "fault_early_title")
	s := newStack(t, []driver.Profile{p}, nil)
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	check(t, err)
	start := connect.NewRequest(&pb.StartSessionRequest{HostId: "host", ProfileKey: p.Key, Cwd: cwd})
	for range 3 {
		launch, err := s.StartSession(t.Context(), start)
		check(t, err)
		if reason := failedStart(t, s, launch.Msg.Session.SessionId); !strings.Contains(strings.ReplaceAll(reason, "-", " "), "sign in") {
			t.Fatal(reason)
		}
	}
	r, err := s.StartSession(t.Context(), start)
	check(t, err)
	id := r.Msg.Session.SessionId
	eventually(t, func() bool { return session(t, s, id).Phase == pb.SessionPhase_SESSION_PHASE_IDLE })
	turn := sendTurn(t, s, id, "go", "", nil)
	discard := queue(t, s, id, "discard")
	check(t, os.WriteFile(filepath.Join(p.Home, "refuse"), nil, 0600))
	history := completedTurn(t, s, id, turn)
	if !slices.ContainsFunc(history, func(e *pb.SessionEvent) bool {
		return e.TurnId == turn && strings.Contains(e.GetError().GetMessage(), "refusal")
	}) {
		t.Fatal(history)
	}
	withdrawParked(t, s, id, discard, "discard")
	history = completedTurn(t, s, id, sendTurn(t, s, id, "fresh", "", nil))
	var titles []string
	for _, e := range history {
		if v := e.GetTitleUpdated(); v != nil {
			titles = append(titles, v.Title)
		}
	}
	if !slices.Equal(titles, []string{"prior", ""}) || session(t, s, id).Title != "" {
		t.Fatal(titles)
	}
	_, err = s.CloseSession(t.Context(), connect.NewRequest(&pb.CloseSessionRequest{SessionId: id}))
	check(t, err)
	eventually(t, func() bool { return session(t, s, id).Phase == pb.SessionPhase_SESSION_PHASE_ENDED })
	completedTurn(t, s, id, sendTurn(t, s, id, "reply with one word ok", "", nil))
	if row := session(t, s, id); row.Title != "Run Echo Hello Command" || row.NativeId != "stock" {
		t.Fatal(row)
	}
}

func TestRecordedProviders(t *testing.T) {
	replayEnv(t)
	const follow = "reply with one word ok"
	for _, tc := range []struct {
		name, model, effort string
		used, size          int64
		week, five, fable   int32
	}{
		{"codex", "gpt-6.2-sol", "low", 18682, 475000, 6_000, 0, 0},
		{"claude", "sonnet", "low", 19956, 1000000, 14_100, 0, 26_600},
		{"agy", "gemini-4-carbon", "", 12171, 1048576, 39_416, 10_959, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := profile(t, tc.name, "session_full", "resume")
			s := newStack(t, []driver.Profile{p}, nil)
			models := snapshot(t, s).Hosts[0].Profiles[0].Models
			if !slices.ContainsFunc(models, func(m *pb.ModelInfo) bool { return m.Id == tc.model && slices.Contains(m.Efforts, "low") }) {
				t.Fatal(models)
			}
			eventually(t, func() bool {
				q := snapshot(t, s).Usage.Accounts
				return len(q) == 1 && q[0].Reading != nil
			})
			q := snapshot(t, s).Usage.Accounts[0].Reading
			if q.ReadAtUnixMs <= 0 || q.Week.GetUsedMilliPercent() != tc.week || q.Week.ResetsAtUnixMs <= 0 ||
				q.FiveHour.GetUsedMilliPercent() != tc.five || (q.FiveHour == nil) != (tc.five == 0) ||
				q.Fable.GetUsedMilliPercent() != tc.fable || (q.Fable == nil) != (tc.fable == 0) {
				t.Fatalf("quota %v, want week %d five-hour %d fable %d", q, tc.week, tc.five, tc.fable)
			}
			repo := gitRepo(t)
			prompt := "run echo hello and reply ok"
			if tc.name == "agy" {
				prompt = "only run echo hello in this empty directory and reply ok. no memory, file reads or other tools."
			}
			inputID := uuid.NewString()
			start, err := s.StartSession(t.Context(), connect.NewRequest(&pb.StartSessionRequest{InputId: inputID, HostId: "host", ProfileKey: p.Key, Cwd: repo, CreateWorktree: true, Model: tc.model, Effort: tc.effort, InitialPrompt: prompt}))
			check(t, err)
			if start.Msg.InputState != pb.InputState_INPUT_STATE_QUEUED || start.Msg.Session.Phase != pb.SessionPhase_SESSION_PHASE_STARTING || !start.Msg.Session.CreateWorktree {
				t.Fatal(start.Msg)
			}
			id := start.Msg.Session.SessionId
			turn := takenTurn(t, s, id, inputID)
			history := completedTurn(t, s, id, turn)
			row := session(t, s, id)
			worktree := filepath.Join(repo, ".skid-worktrees", id)
			if row.NativeId == "" || row.WorktreePath != worktree || row.ContextUsed != tc.used || row.ContextSize != tc.size || row.Phase != pb.SessionPhase_SESSION_PHASE_IDLE {
				t.Fatal(row)
			}
			if !slices.ContainsFunc(history, func(e *pb.SessionEvent) bool {
				return e.WorkerSeq == 1 && e.GetWorktreeBound().GetWorktreePath() == worktree
			}) || !slices.ContainsFunc(history, func(e *pb.SessionEvent) bool {
				return e.WorkerSeq == 2 && e.GetNativeIdBound().GetNativeId() == row.NativeId
			}) {
				t.Fatal(history)
			}
			if !slices.ContainsFunc(history, func(e *pb.SessionEvent) bool {
				tool := e.GetToolCall()
				return tool.GetToolName() == "bash" && tool.Status == pb.ToolCallStatus_TOOL_CALL_STATUS_COMPLETED && strings.Contains(tool.Summary, "echo hello")
			}) {
				t.Fatal("missing completed echo", history)
			}
			if tc.name != "codex" {
				model := ""
				if tc.name == "claude" {
					model = "haiku"
				}
				next := sendTurn(t, s, id, follow, model, new(""))
				_, err = s.CancelTurn(t.Context(), connect.NewRequest(&pb.CancelTurnRequest{SessionId: id, TurnId: next}))
				check(t, err)
				if tc.name == "agy" {
					cancellation(t, completedTurn(t, s, id, next), next)
				}
			}
			_, err = s.CloseSession(t.Context(), connect.NewRequest(&pb.CloseSessionRequest{SessionId: id}))
			check(t, err)
			eventually(t, func() bool { return session(t, s, id).Phase == pb.SessionPhase_SESSION_PHASE_ENDED })
			exit := session(t, s, id).Incarnation
			wake := sendTurn(t, s, id, follow, "", nil)
			history = completedTurn(t, s, id, wake)
			resumed := session(t, s, id)
			if exit == 0 || resumed.Incarnation != exit || resumed.NativeId != row.NativeId || resumed.WorktreePath != worktree || resumed.ActiveTurnId != "" {
				t.Fatal(resumed)
			}
			var seq int64
			for _, e := range history {
				if e.GetError() != nil || e.GetMessage().GetPartial() {
					t.Fatal(e)
				}
				if e.WorkerSeq > 0 {
					if e.WorkerSeq <= seq {
						t.Fatal(e)
					}
					seq = e.WorkerSeq
				}
			}
			if !slices.ContainsFunc(history, func(e *pb.SessionEvent) bool { return e.Seq == exit && e.GetSessionExited() != nil }) {
				t.Fatal("missing exit", exit)
			}
			for inc, tid := range map[int64]string{0: turn, exit: wake} {
				if !slices.ContainsFunc(history, func(e *pb.SessionEvent) bool {
					return e.Incarnation == inc && e.TurnId == tid && e.GetMessage().GetRole() == pb.MessageRole_MESSAGE_ROLE_ASSISTANT && e.GetMessage().Text == "ok"
				}) {
					t.Fatal("missing reply", tid)
				}
			}
			var launches [][]string
			for _, run := range spawns(t, p) {
				if run.Env["SKID_SESSION_ID"] == "" {
					continue
				}
				if run.Env["SKID_SESSION_ID"] != id || run.Env["SKID_HUB_URL"] != s.url || run.CWD != worktree {
					t.Fatal(run)
				}
				launches = append(launches, run.Argv)
			}
			if len(launches) != 2 {
				t.Fatal(launches)
			}
			if tc.name == "claude" {
				want := [][]string{{"--model", "sonnet", "--effort", "low"}, {"--model", "haiku"}}
				for i, identity := range []string{"--session-id=", "--resume="} {
					args := launches[i]
					mcp := slices.Index(args, "--mcp-config")
					if mcp < 1 || mcp+2 > len(args) || args[mcp-1] != identity+row.NativeId || !slices.Equal(args[mcp+2:], want[i]) {
						t.Fatal(args)
					}
				}
			}
		})
	}
}

func TestFailedOnStart(t *testing.T) {
	replayEnv(t)
	p := profile(t, "claude", "fault_crash")
	s := newStack(t, []driver.Profile{p}, nil)
	journal := filepath.Join(s.cache, "skid", "pgids")
	check(t, os.Remove(journal))
	launch, err := s.StartSession(t.Context(), connect.NewRequest(&pb.StartSessionRequest{HostId: "host", ProfileKey: p.Key, Cwd: t.TempDir()}))
	check(t, err)
	if reason := failedStart(t, s, launch.Msg.Session.SessionId); !strings.Contains(reason, journal) {
		t.Fatal(reason)
	}
}

func TestPipePressure(t *testing.T) {
	replayEnv(t)
	p := configuredProfile(t, "agy", "", "", "pipe_pressure", "fault_pipe_pressure")
	s, id := startFault(t, p, "", "")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	first := sendTurn(t, s, id, "first", "", nil)
	eventually(t, func() bool { return session(t, s, id).ActiveTurnId == first })
	inputID := uuid.NewString()
	r, err := s.SendMessage(ctx, connect.NewRequest(&pb.SendMessageRequest{SessionId: id, InputId: inputID, Dispatch: &pb.SendMessageRequest_Queue{Queue: &emptypb.Empty{}}, Attachments: []*pb.AttachmentUpload{{Filename: "large.png", MimeType: "image/png", Data: make([]byte, 256<<10)}}}))
	check(t, err)
	if r.Msg.State != pb.InputState_INPUT_STATE_QUEUED || session(t, s, id).ActiveTurnId != first {
		t.Fatal("follow-up was not queued")
	}
	check(t, os.WriteFile(filepath.Join(p.Home, "queued"), nil, 0600))
	for _, e := range completedTurn(t, s, id, takenTurn(t, s, id, inputID)) {
		if e.GetError() != nil {
			t.Fatal(e)
		}
	}
}

func TestDescendantLock(t *testing.T) {
	replayEnv(t)
	p := configuredProfile(t, "claude", "", "", "descendant_lock", "fault_descendant_lock")
	s, id := startFault(t, p, "", "")
	f, err := os.Open(filepath.Join(p.Home, "descendant.lock"))
	check(t, err)
	defer func() { _ = f.Close() }()
	lock := func() error { return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) }
	if !errors.Is(lock(), syscall.EWOULDBLOCK) {
		t.Fatal("lock not held before close")
	}
	_, err = s.CloseSession(t.Context(), connect.NewRequest(&pb.CloseSessionRequest{SessionId: id}))
	check(t, err)
	eventually(t, func() bool { return session(t, s, id).Phase == pb.SessionPhase_SESSION_PHASE_ENDED })
	eventually(t, func() bool { return lock() == nil })
	if session(t, s, id).EndReason != "signal "+syscall.SIGKILL.String() {
		t.Fatal(session(t, s, id))
	}
}

func TestAgyPromptHandoff(t *testing.T) {
	replayEnv(t)
	s, id := startFault(t, profile(t, "agy", "steer"), "gemini-4-carbon", "low")
	for i, pair := range [][2]string{
		{"No memory or MCP. Use run_command with WaitMsBeforeAsync 10000 to run `sleep 4 && echo first`, then reply exactly the word first. No other tools.", "Change of plan: reply with ONLY the single word second. No tools."},
		{"No memory or MCP. Use run_command with WaitMsBeforeAsync 30000 to run `sleep 20`. No other tools.", "Instead run `sleep 20 && echo steered` with WaitMsBeforeAsync 30000."},
	} {
		turn := sendTurn(t, s, id, pair[0], "", nil)
		if submitTurn(t, s, steer(id, turn, pair[1])) != turn {
			t.Fatal("handoff changed turn")
		}
		if i == 1 {
			_, err := s.CancelTurn(t.Context(), connect.NewRequest(&pb.CancelTurnRequest{SessionId: id, TurnId: turn}))
			check(t, err)
			cancellation(t, completedTurn(t, s, id, turn), turn)
		} else if !slices.ContainsFunc(completedTurn(t, s, id, turn), func(e *pb.SessionEvent) bool {
			return e.TurnId == turn && e.GetMessage().GetText() == "second"
		}) {
			t.Fatal("missing steered reply")
		}
	}
}

func TestClaudeBufferedSteer(t *testing.T) {
	replayEnv(t)
	s, id := startFault(t, profile(t, "claude", "interrupt"), "sonnet", "low")
	turn := sendTurn(t, s, id, "Use Bash to run exactly `sleep 30` in the foreground. No other tools.", "", nil)
	q := steer(id, turn, "Reply exact word mango. No tools.")
	r, err := s.SendMessage(t.Context(), connect.NewRequest(q))
	check(t, err)
	if r.Msg.State != pb.InputState_INPUT_STATE_DISPATCHED {
		t.Fatal(r.Msg)
	}
	_, err = s.CancelTurn(t.Context(), connect.NewRequest(&pb.CancelTurnRequest{SessionId: id, TurnId: turn}))
	check(t, err)
	history := completedTurn(t, s, id, turn)
	cancellation(t, history, turn)
	if in := getInput(t, s, id, q.InputId); in.State != pb.InputState_INPUT_STATE_REFUSED || slices.ContainsFunc(history, func(e *pb.SessionEvent) bool { return e.GetMessage().GetInputId() == q.InputId }) {
		t.Fatal("cancelled steer", in)
	}
	turn = sendTurn(t, s, id, "Write the numbers 1 through 40 separated by spaces on one line. No tools.", "", nil)
	next := submitTurn(t, s, steer(id, turn, "Now reply with ONLY the single word apple. No tools."))
	if next == turn || !slices.ContainsFunc(completedTurn(t, s, id, next), func(e *pb.SessionEvent) bool {
		return e.TurnId == next && e.GetMessage().GetText() == "apple"
	}) {
		t.Fatal("finishing steer did not start a new turn")
	}
}

func TestRecordedTurnEvents(t *testing.T) {
	replayEnv(t)
	const (
		active    = pb.ToolCallStatus_TOOL_CALL_STATUS_IN_PROGRESS
		done      = pb.ToolCallStatus_TOOL_CALL_STATUS_COMPLETED
		stopped   = pb.ToolCallStatus_TOOL_CALL_STATUS_STOPPED
		interrupt = "Run exactly `sleep 30` in the foreground using the shell and wait for it to finish. No other tools."
	)
	type tool struct {
		call                  int
		name, summary, intent string
		status                pb.ToolCallStatus
	}
	for name, model := range map[string]string{"codex": "gpt-6.2-sol", "claude": "sonnet", "agy": "gemini-4-carbon"} {
		t.Run(name, func(t *testing.T) {
			s, id := startFault(t, profile(t, name, "turn_events"), model, "low")
			send := func(text string) string { return sendTurn(t, s, id, text, "", nil) }
			interject := func(turn string) {
				t.Helper()
				if submitTurn(t, s, steer(id, turn, "Reply second instead.")) != turn {
					t.Fatal("steer changed turn")
				}
			}
			running := func(text string) string {
				t.Helper()
				turn := send(text)
				eventually(t, func() bool {
					return slices.ContainsFunc(events(t, s, id), func(e *pb.SessionEvent) bool {
						return e.TurnId == turn && e.GetToolCall().GetStatus() == active
					})
				})
				return turn
			}
			finish := func(turn string, stop bool, want ...tool) {
				t.Helper()
				var calls []tool
				slots := map[string]int{}
				for _, e := range completedTurn(t, s, id, turn) {
					if e.GetError() != nil {
						t.Fatal(e)
					}
					if e.TurnId != turn {
						continue
					}
					if c := e.GetToolCall(); c != nil {
						if e.ItemId == "" || e.ScopeId != "" {
							t.Fatal(e)
						}
						if slots[e.ItemId] == 0 {
							slots[e.ItemId] = len(slots) + 1
						}
						calls = append(calls, tool{slots[e.ItemId], c.ToolName, c.Summary, c.Intent, c.Status})
					}
					if end := e.GetTurnLifecycle(); end != nil && (end.Failed || end.Stopped != (!end.Started && stop)) {
						t.Fatal(e)
					}
				}
				if !slices.Equal(calls, want) {
					t.Fatalf("got %v, want %v", calls, want)
				}
			}
			cancel := func(text string) string {
				t.Helper()
				turn := running(text)
				_, err := s.CancelTurn(t.Context(), connect.NewRequest(&pb.CancelTurnRequest{SessionId: id, TurnId: turn}))
				check(t, err)
				return turn
			}
			switch name {
			case "codex":
				first := send("Run exactly these three separate shell commands, one at a time: `cat sample.txt`, `rg needle .`, `ls`. Then reply ok. No other tools.")
				finish(first, false, tool{1, "read", "sample.txt", "", active}, tool{1, "read", "sample.txt", "", done},
					tool{2, "grep", "rg needle .", "", active}, tool{2, "grep", "rg needle .", "", done},
					tool{3, "grep", "ls", "", active}, tool{3, "grep", "ls", "", done})
				turn := running("Run exactly `sleep 2` in the shell and wait, then reply first. No other tools.")
				interject(turn)
				finish(turn, false, tool{1, "bash", "sleep 2", "", active}, tool{1, "bash", "sleep 2", "", done})
				// No item/completed for this command on 0.177.3.
				finish(cancel(interrupt), true, tool{1, "bash", "sleep 30", "", active})
			case "claude":
				turn := running("Use Bash to run exactly `sleep 2 && echo first` in the foreground, then reply first. No other tools.")
				interject(turn)
				finish(turn, false, tool{1, "bash", "sleep 2 && echo first", "Sleep then echo first", active}, tool{1, "bash", "sleep 2 && echo first", "", done})
				for range 2 {
					finish(cancel(interrupt), true, tool{1, "bash", "sleep 30", "Sleep for 30 seconds", active}, tool{1, "bash", "sleep 30", "", stopped})
				}
			case "agy":
				first := send("No memory or MCP. This is a tool test. First call grep_search to search the current directory for needle, then read_file on sample.txt, then run_command for `wc -l sample.txt`. Make these three distinct tool calls even if redundant. Reply ok.")
				finish(first, false, tool{1, "read", "sample.txt", "", active}, tool{1, "read", "sample.txt", "", done},
					tool{2, "bash", `grep -rn "needle" .`, "Search for needle", active}, tool{2, "bash", `grep -rn "needle" .`, "", done},
					tool{3, "bash", "wc -l sample.txt", "Count lines in sample.txt", active}, tool{3, "bash", "wc -l sample.txt", "", done})
				// 1.5.31 reported a failed tool but a cancelled prompt.
				turn := cancel("No memory or MCP. Use run_command with WaitMsBeforeAsync 30000. " + interrupt)
				finish(turn, true, tool{1, "bash", "sleep 30", "Sleep for 30 seconds", active}, tool{1, "bash", "sleep 30", "", stopped})
			}
		})
	}
}
