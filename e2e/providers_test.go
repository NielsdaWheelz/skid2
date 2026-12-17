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
			_, err := s.StartSession(t.Context(), connect.NewRequest(&pb.StartSessionRequest{
				HostId: "host", ProfileKey: name, Cwd: t.TempDir(), InitialPrompt: "must not run",
			}))
			if connect.CodeOf(err) != connect.CodeUnauthenticated {
				t.Fatalf("launch: %v", err)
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
		q := snapshot(t, s).Quotas
		return len(q) == 2 && slices.ContainsFunc(q, func(v *pb.ProfileQuota) bool {
			return v.ProfileKey == legacy.Key && v.GetRemainingPercent() == 63 && v.RefillAtUnixMs == 15000
		}) && slices.ContainsFunc(q, func(v *pb.ProfileQuota) bool {
			return v.ProfileKey == named.Key && v.GetRemainingPercent() == 94 && v.RefillAtUnixMs == 30000
		})
	})
}

func startFault(t *testing.T, p driver.Profile, model, effort string) (*stack, string) {
	t.Helper()
	s := newStack(t, []driver.Profile{p}, nil)
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	check(t, err)
	r, err := s.StartSession(t.Context(), connect.NewRequest(&pb.StartSessionRequest{HostId: "host", ProfileKey: p.Key, Cwd: cwd, Model: model, Effort: effort}))
	check(t, err)
	id := r.Msg.Session.SessionId
	if !slices.ContainsFunc(spawns(t, p), func(x spawn) bool {
		return x.CWD == cwd && x.Env["SKID_SESSION_ID"] == id && x.Env["SKID_HUB_URL"] == s.url
	}) {
		t.Fatal("wrong session or working directory", id, cwd)
	}
	return s, id
}

func sendTurn(t *testing.T, s *stack, id, text, model string, effort *string) string {
	t.Helper()
	r, err := s.SendMessage(t.Context(), connect.NewRequest(&pb.SendMessageRequest{SessionId: id, Text: text, Model: model, Effort: effort}))
	check(t, err)
	if r.Msg.TurnId == "" {
		t.Fatal("missing turn", text)
	}
	return r.Msg.TurnId
}

func completedTurn(t *testing.T, s *stack, id, turn string) []*pb.SessionEvent {
	t.Helper()
	// ACP numbers turns per process. A wake may reuse the birth turn id.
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

// Pin the single expected error by sequence so later history checks still
// reject failures on other turns, including turns whose id is reused on wake.
func cancellation(t *testing.T, events []*pb.SessionEvent, turn, reason string) int64 {
	t.Helper()
	var seq int64
	for _, e := range events {
		if e.TurnId != turn {
			continue
		}
		if strings.Contains(e.GetError().GetMessage(), reason) {
			seq = e.Seq
		}
		if e.GetTurnLifecycle() != nil && !e.GetTurnLifecycle().Started {
			if seq == 0 {
				t.Fatalf("turn %s completed without %q", turn, reason)
			}
			return seq
		}
	}
	t.Fatal("missing turn completion")
	return 0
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
			r, err := s.SendMessage(t.Context(), connect.NewRequest(&pb.SendMessageRequest{SessionId: id, Text: "review", Attachments: []*pb.AttachmentUpload{
				{Filename: "picture.png", MimeType: "image/png", Data: []byte("image")},
				{Filename: "notes.txt", MimeType: "text/plain", Data: []byte("notes")},
			}}))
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
			turn := r.Msg.TurnId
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
				turn = sendTurn(t, s, id, "queued", "", nil)
				question(map[string]*pb.QuestionAnswer{"color": {Values: []string{"ochre"}}, "sizes": {}, "enabled": {Values: []string{"true"}}, "count": {Values: []string{"7"}}, "scale": {Values: []string{"1.5"}}})
			}
			history := completedTurn(t, s, id, turn)
			if row := session(t, s, id); len(row.PendingInteractions) != 0 || row.Title != "reviewed" {
				t.Fatal(row)
			}
			for role, text := range map[pb.MessageRole]string{pb.MessageRole_MESSAGE_ROLE_THOUGHT: "hmm", pb.MessageRole_MESSAGE_ROLE_ASSISTANT: "ok"} {
				if !slices.ContainsFunc(history, func(e *pb.SessionEvent) bool {
					m := e.GetMessage()
					return e.TurnId == r.Msg.TurnId && m.GetRole() == role && !m.Partial && m.Text == text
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
					if e.Seq != 0 || e.WorkerSeq != 0 || e.ScopeId != "" || e.TurnId != r.Msg.TurnId {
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
			for file, want := range map[string]string{"1-0-picture.png": "image", "1-1-notes.txt": "notes"} {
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
			refuse := func(model string, effort *string, code connect.Code) {
				t.Helper()
				_, err := s.SendMessage(t.Context(), connect.NewRequest(&pb.SendMessageRequest{SessionId: id, Text: "reject", Model: model, Effort: effort}))
				if connect.CodeOf(err) != code {
					t.Fatalf("switch %q: %v", model, err)
				}
				if row := session(t, s, id); row.Model != "first" || row.Effort != "low" {
					t.Fatal(row)
				}
			}
			refuse("missing", nil, connect.CodeFailedPrecondition)
			if name != "codex" {
				refuse("second", new("high"), connect.CodeFailedPrecondition)
			}
			first := sendTurn(t, s, id, "recover", "", nil)
			eventually(t, func() bool { return session(t, s, id).ActiveTurnId == first })
			if name != "claude" {
				refuse("second", nil, connect.CodeInvalidArgument)
				refuse("", new(""), connect.CodeInvalidArgument)
				follow := sendTurn(t, s, id, "follow", "", nil)
				if (first == follow) != (name == "codex") {
					t.Fatal(first, follow)
				}
			}
			_, err := s.CancelTurn(t.Context(), connect.NewRequest(&pb.CancelTurnRequest{SessionId: id, TurnId: first}))
			check(t, err)
			history := completedTurn(t, s, id, first)
			var cancelled int64
			if name == "codex" {
				cancelled = cancellation(t, history, first, "interrupted")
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
				history := completedTurn(t, s, id, turn)
				if row := session(t, s, id); row.Model != "second" || row.Effort != step.effort {
					t.Fatal(row)
				}
				for _, e := range history {
					if (e.ScopeId == "" && e.GetMessage().GetText() == "foreign") || e.GetTitleUpdated().GetTitle() == "foreign" || (e.GetError() != nil && e.Seq != cancelled) {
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
	_, err := s.SendMessage(t.Context(), connect.NewRequest(&pb.SendMessageRequest{SessionId: id, Text: "wake"}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "-32600") {
		t.Fatal(err)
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
		if _, err := s.StartSession(t.Context(), start); connect.CodeOf(err) != connect.CodeUnauthenticated {
			t.Fatal(err)
		}
	}
	r, err := s.StartSession(t.Context(), start)
	check(t, err)
	id := r.Msg.Session.SessionId
	turn := sendTurn(t, s, id, "go", "", nil)
	sendTurn(t, s, id, "discard", "", nil)
	check(t, os.WriteFile(filepath.Join(p.Home, "refuse"), nil, 0600))
	history := completedTurn(t, s, id, turn)
	if !slices.ContainsFunc(history, func(e *pb.SessionEvent) bool {
		return e.TurnId == turn && strings.Contains(e.GetError().GetMessage(), "refusal")
	}) {
		t.Fatal(history)
	}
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
		remaining           float64
	}{
		{"codex", "gpt-6.2-sol", "low", 18682, 475000, 94},
		{"claude", "sonnet", "low", 19956, 1000000, 73},
		{"agy", "gemini-4-carbon", "", 12171, 1048576, 60.583651065826416},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := profile(t, tc.name, "session_full", "resume")
			s := newStack(t, []driver.Profile{p}, nil)
			models := snapshot(t, s).Hosts[0].Profiles[0].Models
			if !slices.ContainsFunc(models, func(m *pb.ModelInfo) bool { return m.Id == tc.model && slices.Contains(m.Efforts, "low") }) {
				t.Fatal(models)
			}
			eventually(t, func() bool {
				quotas := snapshot(t, s).Quotas
				return len(quotas) == 1 && quotas[0].RemainingPercent != nil
			})
			if q := snapshot(t, s).Quotas[0]; q.GetRemainingPercent() != tc.remaining || q.RefillAtUnixMs <= 0 {
				t.Fatalf("quota %v, want %.16g", q, tc.remaining)
			}
			repo := gitRepo(t)
			prompt := "run echo hello and reply ok"
			if tc.name == "agy" {
				prompt = "only run echo hello in this empty directory and reply ok. no memory, file reads or other tools."
			}
			start, err := s.StartSession(t.Context(), connect.NewRequest(&pb.StartSessionRequest{HostId: "host", ProfileKey: p.Key, Cwd: repo, CreateWorktree: true, Model: tc.model, Effort: tc.effort, InitialPrompt: prompt}))
			check(t, err)
			id, turn := start.Msg.Session.SessionId, start.Msg.TurnId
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
			var cancelled int64
			if tc.name != "codex" {
				model := ""
				if tc.name == "claude" {
					model = "haiku"
				}
				next := sendTurn(t, s, id, follow, model, new(""))
				_, err = s.CancelTurn(t.Context(), connect.NewRequest(&pb.CancelTurnRequest{SessionId: id, TurnId: next}))
				check(t, err)
				if tc.name == "agy" {
					cancelled = cancellation(t, completedTurn(t, s, id, next), next, "cancelled")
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
				if (e.GetError() != nil && e.Seq != cancelled) || e.GetMessage().GetPartial() {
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
	_, err := s.StartSession(t.Context(), connect.NewRequest(&pb.StartSessionRequest{HostId: "host", ProfileKey: p.Key, Cwd: t.TempDir()}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), journal) {
		t.Fatal(err)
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
	r, err := s.SendMessage(ctx, connect.NewRequest(&pb.SendMessageRequest{SessionId: id, Attachments: []*pb.AttachmentUpload{{Filename: "large.png", MimeType: "image/png", Data: make([]byte, 256<<10)}}}))
	check(t, err)
	if first == r.Msg.TurnId || session(t, s, id).ActiveTurnId != first {
		t.Fatal("follow-up was not queued")
	}
	check(t, os.WriteFile(filepath.Join(p.Home, "queued"), nil, 0600))
	for _, e := range completedTurn(t, s, id, r.Msg.TurnId) {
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
