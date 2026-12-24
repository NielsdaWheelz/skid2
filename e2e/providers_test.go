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
			if err := driver.Probe(t.Context(), probe).ModelsErr; driver.ErrorCode(err) != pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED {
				t.Fatalf("probe: %v", err)
			}
			s := newStack(t, []driver.Profile{profile(t, name, "fault_api_key")}, nil)
			q := birth(name, t.TempDir(), "must not run", "", "")
			id := submit(t, s, q)
			reason := failedStart(t, s, id)
			if !strings.Contains(reason, "requires") || refused(t, s, q) != reason {
				t.Fatal(reason)
			}
			for _, e := range events(t, s, id) {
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
	for i, p := range []driver.Profile{legacy, named} {
		q := driver.Probe(t.Context(), p)
		check(t, q.UsageErr)
		if q.Usage.Week.GetUsedMilliPercent() != []int32{37000, 6000}[i] || q.Usage.Week.GetResetsAtUnixMs() != []int64{15000, 30000}[i] || i == 1 && q.Usage.FiveHour != nil {
			t.Fatal(q.Usage)
		}
	}
}

func refused(t *testing.T, s *stack, q *pb.SubmitRequest) string {
	t.Helper()
	var o *pb.Outcome
	eventually(t, func() bool {
		o = outcome(t, s, q.SubmissionId)
		return o.SubmissionState != pb.SubmissionState_SUBMISSION_STATE_UNCONFIRMED
	})
	if o.SubmissionState != pb.SubmissionState_SUBMISSION_STATE_REFUSED || o.Answer == "" {
		t.Fatal(o)
	}
	return o.Answer
}
func failedStart(t *testing.T, s *stack, id string) string {
	t.Helper()
	eventually(t, func() bool { return session(t, s, id).Lifecycle == pb.Lifecycle_LIFECYCLE_FAILED })
	h := events(t, s, id)
	return h[len(h)-1].GetSessionExited().GetReason()
}
func busy(t *testing.T, s *stack, id, text string) {
	t.Helper()
	q := followup(id, text)
	_, err := s.Submit(t.Context(), connect.NewRequest(q))
	if connect.CodeOf(err) != connect.CodeInvalidArgument || outcome(t, s, q.SubmissionId).SubmissionState != pb.SubmissionState_SUBMISSION_STATE_NOT_FOUND {
		t.Fatal("busy", err)
	}
}
func release(t *testing.T, p driver.Profile, file string) {
	t.Helper()
	check(t, os.WriteFile(filepath.Join(p.Home, file), nil, 0600))
}
func cancelTurn(t *testing.T, s *stack, id, turn string) {
	t.Helper()
	_, err := s.Cancel(t.Context(), connect.NewRequest(&pb.CancelRequest{SessionId: id, TurnId: turn}))
	check(t, err)
}
func idle(t *testing.T, s *stack, p driver.Profile, model, effort string) string {
	t.Helper()
	// Force a real failure staging an attachment after a successful bind.
	file := filepath.Join(s.cache, "skid", "attach")
	release(t, driver.Profile{Home: filepath.Dir(file)}, "attach")
	q := birth(p.Key, t.TempDir(), "unwritten", model, effort)
	q.Attachments = []*pb.AttachmentUpload{{Filename: "a.txt", MimeType: "text/plain", Data: []byte("one")}}
	id := submit(t, s, q)
	if reason := refused(t, s, q); !strings.Contains(reason, "attach") || session(t, s, id).NativeId == "" {
		t.Fatal(reason)
	}
	check(t, os.Remove(file))
	return id
}

func completedTurn(t *testing.T, s *stack, id, turn string) []*pb.SessionEvent {
	t.Helper()
	// A wake may reuse a provider turn id.
	incarnation := session(t, s, id).Run
	var history []*pb.SessionEvent
	eventually(t, func() bool {
		history = events(t, s, id)
		return slices.ContainsFunc(history, func(e *pb.SessionEvent) bool {
			return e.Run == incarnation && e.TurnId == turn && e.GetTurnLifecycle() != nil && !e.GetTurnLifecycle().Started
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
			s := newStack(t, []driver.Profile{p}, nil)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			live, err := s.Watch(ctx, connect.NewRequest(&pb.WatchRequest{}))
			check(t, err)
			for live.Receive() && live.Msg().GetSnapshotReady() == nil {
			}
			if live.Msg().GetSnapshotReady() == nil {
				t.Fatal("missing snapshot", live.Err())
			}
			q := birth(name, t.TempDir(), "review", "", "")
			q.Attachments = []*pb.AttachmentUpload{
				{Filename: "picture.png", MimeType: "image/png", Data: []byte("image")},
				{Filename: "notes.txt", MimeType: "text/plain", Data: []byte("notes")},
			}
			id := submit(t, s, q)
			pending := func(count int) []*pb.Interaction {
				t.Helper()
				var pending []*pb.Interaction
				eventually(t, func() bool {
					pending = pendingQuestions(t, s, id)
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
				_, err := s.Answer(ctx, connect.NewRequest(&pb.AnswerRequest{SessionId: id, RequestId: i.ProviderRequestId, Answer: a}))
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
					if values[item.Id] == nil || item.Prompt == "which?" && (i.IsBlocking || !item.Secret || !item.AllowOther || item.Prompt != "which?" || len(item.Options) != 1 || item.Options[0].Description != "desc") {
						t.Fatal(item)
					}
				}
				answer(i, &pb.InteractionAnswer{Kind: &pb.InteractionAnswer_QuestionAnswers{QuestionAnswers: &pb.QuestionAnswerMap{Answers: values}}}, pb.InteractionDisposition_INTERACTION_DISPOSITION_ANSWERED)
			}
			first := takenTurn(t, s, id, q.SubmissionId)
			turn := first
			switch name {
			case "codex":
				permit("perms", "network", "policy", "p3", deny, 4)
				permit("perms", "network", "grant", "p2", always, 4)
				permit("bash", "git status", "exec", "p1", always, 3)
				permit("bash", "fetch", "net", "p2", always, 4)
				permit("edit", "notes.txt", "edit", "p0", once, 4)
				question(map[string]*pb.QuestionAnswer{"q0": {SelectedOptionIds: []string{"o0"}}})
				question(map[string]*pb.QuestionAnswer{"q0": {OtherText: new("7")}})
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
				permit("edit", "", "string", "p0", once, 4)
			case "claude":
				permit("bash", "echo hi", "cmd", "p0", once, 3)
				permit("read", "notes.txt", "file", "p1", always, 3)
				permit("bash", "pwd", "long", "p2", deny, 3)
				question(map[string]*pb.QuestionAnswer{"q0": {SelectedOptionIds: []string{"o0"}, OtherText: new("other")}})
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
				permit("bash", "echo hi", "cmd", "p0", once, 3)
				busy(t, s, id, "queued")
				question(map[string]*pb.QuestionAnswer{"q0": {OtherText: new("ochre")}, "q4": {}, "q2": {OtherText: new("true")}, "q1": {OtherText: new("7")}, "q3": {OtherText: new("1.5")}})
			}
			var partial []string
			for live.Receive() {
				e := live.Msg().GetEvent()
				if e.GetTurnLifecycle() != nil && !e.GetTurnLifecycle().Started {
					break
				}
				if m := e.GetMessage(); m != nil && m.PartialOffset != nil {
					if e.Seq != 0 || e.WorkerSeq != 0 || e.ItemId == "" || e.TurnId != first || *m.PartialOffset != 0 {
						t.Fatal(e)
					}
					partial = append(partial, m.Text)
					if m.Text == "hmm" || m.Text == "ok" {
						release(t, p, m.Text)
					}
				}
			}
			check(t, live.Err())
			if !slices.Equal(partial, []string{"hmm", "ok"}) {
				t.Fatal(partial)
			}
			completedTurn(t, s, id, first)
			if name == "agy" {
				turn = sendTurn(t, s, id, "queued", "", nil)
				if turn == first {
					t.Fatal(turn)
				}
			}
			history := completedTurn(t, s, id, turn)
			if row := session(t, s, id); len(pendingQuestions(t, s, id)) != 0 || row.Title != "reviewed" {
				t.Fatal(row)
			}
			for role, text := range map[pb.MessageRole]string{pb.MessageRole_MESSAGE_ROLE_THOUGHT: "hmm", pb.MessageRole_MESSAGE_ROLE_ASSISTANT: "ok"} {
				if !slices.ContainsFunc(history, func(e *pb.SessionEvent) bool {
					m := e.GetMessage()
					return e.TurnId == first && m.GetRole() == role && m.PartialOffset == nil && m.Text == text
				}) {
					t.Fatal("missing committed message", role, text)
				}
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
				"agy":   {{"cmd", "bash", "echo hi", done}},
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
			for file, want := range map[string]string{q.SubmissionId + "-0-picture.png": "image", q.SubmissionId + "-1-notes.txt": "notes"} {
				data, err := os.ReadFile(filepath.Join(dir, file))
				check(t, err)
				if string(data) != want {
					t.Fatal(file)
				}
			}
			closeSession(t, s, id)
			eventually(t, func() bool {
				_, err := os.Stat(dir)
				return errors.Is(err, os.ErrNotExist) && session(t, s, id).Lifecycle == pb.Lifecycle_LIFECYCLE_ENDED
			})
		})
	}
}

func TestProviderSwitchAndCancel(t *testing.T) {
	replayEnv(t)
	for name, scenario := range map[string]string{"codex": "fault_switch_and_filter", "claude": "fault_rejected_switch", "agy": "fault_deferred_config_and_partial_switch"} {
		t.Run(name, func(t *testing.T) {
			p := profile(t, name, scenario)
			stack := newStack(t, []driver.Profile{p}, nil)
			exe, err := os.Executable()
			check(t, err)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			r, err := driver.Open(ctx, driver.StartConfig{Profile: p, CWD: t.TempDir(), SessionID: uuid.Must(uuid.NewV7()).String(), Control: driver.ControlEndpoint{Binary: exe, HubURL: stack.url}, Model: "first", Effort: "low"})
			check(t, err)
			defer r.Close()
			var sent string
			submit := func(text, model string, effort *string) error {
				sent = uuid.NewString()
				return r.Submit(ctx, driver.Input{ID: sent, Text: text, Model: model, Effort: effort})
			}
			wait := func(start, stop, missingStatus bool) string {
				var failedTurn string
				for {
					select {
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					case batch, ok := <-r.Events():
						if !ok {
							t.Fatal("early exit")
						}
						for _, e := range batch {
							if e.GetMessage().GetText() == "foreign" || e.GetTitleUpdated().GetTitle() == "foreign" {
								t.Fatal(e)
							}
							if fault := e.GetError(); fault != nil {
								if !missingStatus || failedTurn != "" || e.TurnId == "" || fault.Code != pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR || fault.Message != "codex turn ended with status unknown" {
									t.Fatal(e)
								}
								failedTurn = e.TurnId
							}
							if x := e.GetTurnLifecycle(); x != nil && x.Started == start {
								if x.Stopped != stop || x.Failed != missingStatus || missingStatus && failedTurn != e.TurnId {
									t.Fatal(e)
								}
								return e.TurnId
							}
						}
					}
				}
			}
			if name == "agy" {
				check(t, submit("recover", "", nil))
				wait(false, false, false)
			}
			if err := submit("reject", "missing", nil); err == nil || driver.Proven(err) != (name != "codex") {
				t.Fatal(err)
			}
			if name != "codex" {
				if err := submit("reject", "second", new("high")); !driver.Proven(err) {
					t.Fatal(err)
				}
			}
			check(t, submit("recover", "", nil))
			if name == "agy" {
				// Only foreign frames precede cancellation, so the prompt stays unopened.
				check(t, r.Cancel(ctx, sent))
				cancelled := false
				for !cancelled {
					select {
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					case batch, ok := <-r.Events():
						if !ok {
							t.Fatal("exit before cancellation")
						}
						for _, e := range batch {
							if e.GetInputTaken() != nil || e.GetTurnLifecycle() != nil || e.GetMessage() != nil || e.GetTitleUpdated().GetTitle() == "foreign" {
								t.Fatal(e)
							}
							if x := e.GetInputRefused(); x != nil && x.SubmissionId == sent && x.Reason == "cancelled" {
								cancelled = true
							}
						}
					}
				}
			} else {
				turn := wait(true, false, false)
				check(t, r.Cancel(ctx, turn))
				if wait(false, true, false) != turn {
					t.Fatal(turn)
				}
			}
			// The captured Codex completions for "two" and "three" omit status.
			check(t, submit("switch", "second", new("high")))
			wait(false, false, name == "codex")
			check(t, submit("clear", "", new("")))
			wait(false, false, name == "codex")
			if name == "codex" {
				check(t, submit("stale steer", "", nil))
				wait(false, false, false)
			}
		})
	}
}

func TestCodexMalformedAndFailedResume(t *testing.T) {
	replayEnv(t)
	p := profile(t, "codex", "fault_malformed", "fault_resume_error")
	s := newStack(t, []driver.Profile{p}, nil)
	q := birth(p.Key, t.TempDir(), "go", "", "")
	id := submit(t, s, q)
	takenTurn(t, s, id, q.SubmissionId)
	check(t, os.WriteFile(filepath.Join(p.Home, "corrupt"), nil, 0600))
	eventually(t, func() bool { return session(t, s, id).Lifecycle == pb.Lifecycle_LIFECYCLE_FAILED })
	if !slices.ContainsFunc(events(t, s, id), func(e *pb.SessionEvent) bool {
		return e.GetError().GetCode() == pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR && strings.Contains(e.GetError().Message, "invalid character")
	}) {
		t.Fatal("no malformed frame error")
	}
	wake := followup(id, "wake")
	submit(t, s, wake)
	if reason := failedStart(t, s, id); !strings.Contains(reason, "-32600") || refused(t, s, wake) != reason {
		t.Fatal(reason)
	}
}

func TestCodexWakeBeforeFirstTurn(t *testing.T) {
	replayEnv(t)
	p := profile(t, "codex", "fault_idle", "session_full")
	s := newStack(t, []driver.Profile{p}, nil)
	id := idle(t, s, p, "gpt-6.2-sol", "low")
	if native := session(t, s, id).NativeId; native != "empty" {
		t.Fatal(native)
	}
	closeSession(t, s, id)
	// session_full requires thread/start and returns a different thread.
	completedTurn(t, s, id, sendTurn(t, s, id, "run echo hello and reply ok", "", nil))
	if row := session(t, s, id); row.NativeId != "id-3" || row.Lifecycle != pb.Lifecycle_LIFECYCLE_ACTIVE || row.ActiveTurnId != "" {
		t.Fatal(row)
	}
}

func TestClaudeWakeBeforeFirstTurn(t *testing.T) {
	replayEnv(t)
	p := profile(t, "claude", "fault_idle", "resume")
	s := newStack(t, []driver.Profile{p}, nil)
	id := idle(t, s, p, "", "")
	native := session(t, s, id).NativeId
	closeSession(t, s, id)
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
	if users != 1 || session(t, s, id).ActiveTurnId != "" {
		t.Fatal(history)
	}
}

func TestClaudeUsageAndResumeIdentity(t *testing.T) {
	replayEnv(t)
	p := profile(t, "claude", "fault_synthetic_and_filter", "fault_resume_mismatch")
	s := newStack(t, []driver.Profile{p}, nil)
	q := birth("claude", t.TempDir(), "go", "", "")
	id := submit(t, s, q)
	for i, turn := range []struct {
		model      string
		used, size int64
	}{{"", 24, 1000000}, {"", 30, 1000000}, {"next", 50, 200000}} {
		if i != 0 {
			q = followup(id, "go")
			q.Model = turn.model
			submit(t, s, q)
		}
		tid := takenTurn(t, s, id, q.SubmissionId)
		for _, e := range completedTurn(t, s, id, tid) {
			if e.GetMessage().GetText() == "foreign" || e.GetToolCall() != nil || e.GetUsageUpdated() != nil {
				t.Fatal(e)
			}
		}
		if row := session(t, s, id); row.ContextUsed != turn.used || row.ContextSize != turn.size {
			t.Fatal(row)
		}
	}
	closeSession(t, s, id)
	sendTurn(t, s, id, "wake", "", nil)
	check(t, os.WriteFile(filepath.Join(p.Home, "mismatch"), nil, 0600))
	eventually(t, func() bool { return session(t, s, id).Lifecycle == pb.Lifecycle_LIFECYCLE_FAILED })
	if !slices.ContainsFunc(events(t, s, id), func(e *pb.SessionEvent) bool {
		return e.Run > 0 && strings.Contains(e.GetError().GetMessage(), "stranger")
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
	for range 3 {
		q := birth(p.Key, cwd, "go", "", "")
		id := submit(t, s, q)
		if reason := failedStart(t, s, id); !strings.Contains(strings.ReplaceAll(reason, "-", " "), "sign in") || refused(t, s, q) != reason {
			t.Fatal(reason)
		}
	}
	q := birth(p.Key, cwd, "go", "", "")
	id := submit(t, s, q)
	busy(t, s, id, "discard")
	release(t, p, "refuse")
	if reason := refused(t, s, q); !strings.Contains(reason, "refusal") || len(events(t, s, id)) != 0 {
		t.Fatal(reason)
	}
	history := completedTurn(t, s, id, sendTurn(t, s, id, "fresh", "", nil))
	var titles []string
	for _, e := range history {
		if v := e.GetTitleUpdated(); v != nil {
			titles = append(titles, v.Title)
		}
	}
	if !slices.Equal(titles, []string{"prior", ""}) || session(t, s, id).Title != "" {
		t.Fatal(titles)
	}
	closeSession(t, s, id)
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
			probe := driver.Probe(t.Context(), p)
			check(t, probe.UsageErr)
			q := probe.Usage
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
			request := birth(p.Key, repo, prompt, tc.model, tc.effort)
			id := submit(t, s, request)
			turn := takenTurn(t, s, id, request.SubmissionId)
			history := completedTurn(t, s, id, turn)
			row := session(t, s, id)
			if row.NativeId == "" || row.Cwd != repo || row.ContextUsed != tc.used || row.ContextSize != tc.size || row.Lifecycle != pb.Lifecycle_LIFECYCLE_ACTIVE || row.ActiveTurnId != "" {
				t.Fatal(row)
			}
			if !slices.ContainsFunc(history, func(e *pb.SessionEvent) bool {
				tool := e.GetToolCall()
				return tool.GetToolName() == "bash" && tool.Status == pb.ToolCallStatus_TOOL_CALL_STATUS_COMPLETED && strings.Contains(tool.Summary, "echo hello")
			}) {
				t.Fatal("missing completed echo", history)
			}
			if tc.name == "claude" {
				next := sendTurn(t, s, id, follow, "haiku", new(""))
				cancelTurn(t, s, id, next)
			} else if tc.name == "agy" {
				cancelPending(t, s, p, id, follow)
			}
			closeSession(t, s, id)
			exit := session(t, s, id).Run
			wake := sendTurn(t, s, id, follow, "", nil)
			history = completedTurn(t, s, id, wake)
			resumed := session(t, s, id)
			if exit == 0 || resumed.Run != exit || resumed.NativeId != row.NativeId || resumed.Cwd != repo || resumed.ActiveTurnId != "" {
				t.Fatal(resumed)
			}
			seq := map[int64]int64{}
			for _, e := range history {
				if e.GetError() != nil || e.GetMessage() != nil && e.GetMessage().PartialOffset != nil || e.GetUsageUpdated() != nil || e.GetNativeIdBound() != nil {
					t.Fatal(e)
				}
				if e.WorkerSeq > 0 {
					if e.WorkerSeq <= seq[e.Run] {
						t.Fatal(e)
					}
					seq[e.Run] = e.WorkerSeq
				}
			}
			if !slices.ContainsFunc(history, func(e *pb.SessionEvent) bool { return e.Seq == exit && e.GetSessionExited() != nil }) {
				t.Fatal("missing exit", exit)
			}
			for inc, tid := range map[int64]string{0: turn, exit: wake} {
				if !slices.ContainsFunc(history, func(e *pb.SessionEvent) bool {
					return e.Run == inc && e.TurnId == tid && e.GetMessage().GetRole() == pb.MessageRole_MESSAGE_ROLE_ASSISTANT && e.GetMessage().Text == "ok"
				}) {
					t.Fatal("missing reply", tid)
				}
			}
			var launches [][]string
			for _, run := range spawns(t, p) {
				if run.Env["SKID_SESSION_ID"] == "" {
					continue
				}
				if run.Env["SKID_SESSION_ID"] != id || run.Env["SKID_HUB_URL"] != s.url || run.CWD != repo {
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
	id := submit(t, s, birth(p.Key, t.TempDir(), "go", "", ""))
	if reason := failedStart(t, s, id); !strings.Contains(reason, journal) {
		t.Fatal(reason)
	}
}
func TestPipePressure(t *testing.T) {
	replayEnv(t)
	p := configuredProfile(t, "agy", "", "", "pipe_pressure", "fault_pipe_pressure")
	s := newStack(t, []driver.Profile{p}, nil)
	q := birth(p.Key, t.TempDir(), "first", "", "")
	id := submit(t, s, q)
	busy(t, s, id, "queued")
	release(t, p, "queued")
	completedTurn(t, s, id, takenTurn(t, s, id, q.SubmissionId))
	q = followup(id, "")
	q.Attachments = []*pb.AttachmentUpload{{Filename: "large.png", MimeType: "image/png", Data: make([]byte, 256<<10)}}
	submit(t, s, q)
	for _, e := range completedTurn(t, s, id, takenTurn(t, s, id, q.SubmissionId)) {
		if e.GetError() != nil {
			t.Fatal(e)
		}
	}
}
func cancelPending(t *testing.T, s *stack, p driver.Profile, id, text string) {
	t.Helper()
	q := followup(id, text)
	q.Effort = new("")
	submit(t, s, q)
	eventually(t, func() bool { _, err := os.Stat(filepath.Join(p.Home, "preopening")); return err == nil })
	cancelTurn(t, s, id, q.SubmissionId)
	if why := refused(t, s, q); why != "cancelled" {
		t.Fatal(why)
	}
}

func TestDescendantLock(t *testing.T) {
	replayEnv(t)
	p := configuredProfile(t, "claude", "", "", "descendant_lock", "fault_descendant_lock")
	s := newStack(t, []driver.Profile{p}, nil)
	id := idle(t, s, p, "", "")
	f, err := os.Open(filepath.Join(p.Home, "descendant.lock"))
	check(t, err)
	defer func() { _ = f.Close() }()
	lock := func() error { return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) }
	if !errors.Is(lock(), syscall.EWOULDBLOCK) {
		t.Fatal("lock not held before close")
	}
	closeSession(t, s, id)
	eventually(t, func() bool { return lock() == nil })
	h := events(t, s, id)
	if h[len(h)-1].GetSessionExited().Reason != "signal "+syscall.SIGKILL.String() {
		t.Fatal(session(t, s, id))
	}
}

func TestAgyPromptHandoff(t *testing.T) {
	replayEnv(t)
	p := profile(t, "agy", "steer")
	s := newStack(t, []driver.Profile{p}, nil)
	var id string
	for i, pair := range [][2]string{
		{"No memory or MCP. Use run_command with WaitMsBeforeAsync 10000 to run `sleep 4 && echo first`, then reply exactly the word first. No other tools.", "Change of plan: reply with ONLY the single word second. No tools."},
		{"No memory or MCP. Use run_command with WaitMsBeforeAsync 30000 to run `sleep 20`. No other tools.", "Instead run `sleep 20 && echo steered` with WaitMsBeforeAsync 30000."},
	} {
		if i == 0 {
			q := birth("agy", t.TempDir(), pair[0], "gemini-4-carbon", "low")
			id = submit(t, s, q)
			completedTurn(t, s, id, takenTurn(t, s, id, q.SubmissionId))
			turn := sendTurn(t, s, id, pair[1], "", nil)
			if !slices.ContainsFunc(completedTurn(t, s, id, turn), func(e *pb.SessionEvent) bool { return e.TurnId == turn && e.GetMessage().GetText() == "second" }) {
				t.Fatal("missing reply")
			}
		} else {
			completedTurn(t, s, id, sendTurn(t, s, id, pair[0], "", nil))
			cancelPending(t, s, p, id, pair[1])
		}
	}
}

func TestClaudeBufferedSteer(t *testing.T) {
	replayEnv(t)
	p := profile(t, "claude", "interrupt")
	s := newStack(t, []driver.Profile{p}, nil)
	q := birth("claude", t.TempDir(), "Use Bash to run exactly `sleep 30` in the foreground. No other tools.", "sonnet", "low")
	id := submit(t, s, q)
	turn := takenTurn(t, s, id, q.SubmissionId)
	busy(t, s, id, "Reply exact word mango. No tools.")
	release(t, p, "busy")
	cancelTurn(t, s, id, turn)
	cancellation(t, completedTurn(t, s, id, turn), turn)
	turn = sendTurn(t, s, id, "Write the numbers 1 through 40 separated by spaces on one line. No tools.", "", nil)
	completedTurn(t, s, id, turn)
	next := sendTurn(t, s, id, "Now reply with ONLY the single word apple. No tools.", "", nil)
	if next == turn || !slices.ContainsFunc(completedTurn(t, s, id, next), func(e *pb.SessionEvent) bool { return e.TurnId == next && e.GetMessage().GetText() == "apple" }) {
		t.Fatal("missing successor")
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
			p := profile(t, name, "turn_events")
			s := newStack(t, []driver.Profile{p}, nil)
			var id string
			send := func(text string) string {
				if id != "" {
					return sendTurn(t, s, id, text, "", nil)
				}
				q := birth(name, t.TempDir(), text, model, "low")
				id = submit(t, s, q)
				return takenTurn(t, s, id, q.SubmissionId)
			}
			interject := func(turn string) {
				if session(t, s, id).ActiveTurnId != turn {
					t.Fatal(turn)
				}
				busy(t, s, id, "Reply second instead.")
				release(t, p, "busy")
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
						if e.ItemId == "" || e.Run != 0 {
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
				_, err := s.Cancel(t.Context(), connect.NewRequest(&pb.CancelRequest{SessionId: id, TurnId: turn}))
				check(t, err)
				return turn
			}
			switch name {
			case "codex":
				first := send("Run exactly these three separate shell commands, one at a time: `cat sample.txt`, `rg needle .`, `ls`. Then reply ok. No other tools.")
				finish(first, false, tool{1, "bash", "/bin/zsh -lc 'cat sample.txt'", "", active}, tool{1, "bash", "/bin/zsh -lc 'cat sample.txt'", "", done},
					tool{2, "bash", "/bin/zsh -lc 'rg needle .'", "", active}, tool{2, "bash", "/bin/zsh -lc 'rg needle .'", "", done},
					tool{3, "bash", "/bin/zsh -lc ls", "", active}, tool{3, "bash", "/bin/zsh -lc ls", "", done})
				turn := running("Run exactly `sleep 2` in the shell and wait, then reply first. No other tools.")
				interject(turn)
				finish(turn, false, tool{1, "bash", "/bin/zsh -lc 'sleep 2'", "", active}, tool{1, "bash", "/bin/zsh -lc 'sleep 2'", "", done})
				// No item/completed for this command on 0.177.3.
				finish(cancel(interrupt), true, tool{1, "bash", "/bin/zsh -lc 'sleep 30'", "", active})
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

func TestRecordedBusyAndLateFrames(t *testing.T) {
	replayEnv(t)
	t.Run("stale_steer", func(t *testing.T) {
		p := profile(t, "codex", "stale_steer")
		s := newStack(t, []driver.Profile{p}, nil)
		q := birth(p.Key, t.TempDir(), "Reply ok. No tools.", "gpt-6.2-sol", "low")
		id := submit(t, s, q)
		completedTurn(t, s, id, takenTurn(t, s, id, q.SubmissionId))
		closeSession(t, s, id)
		if o := outcome(t, s, q.SubmissionId); o.TurnOutcome != pb.TurnOutcome_TURN_OUTCOME_DONE || strings.ToLower(o.Answer) != "ok" {
			t.Fatal(o)
		}
	})
	for _, scenario := range []string{"edge", "permission"} {
		t.Run(scenario, func(t *testing.T) {
			p := profile(t, "agy", scenario)
			s := newStack(t, []driver.Profile{p}, nil)
			text := "No memory or MCP. Use run_command to run `echo hi`."
			if scenario == "edge" {
				text = "No memory or MCP. Use run_command with WaitMsBeforeAsync 10000 to run `sleep 3 && echo first`, then reply exactly the word first. No other tools."
			}
			q := birth("agy", t.TempDir(), text, "gemini-4-carbon", "low")
			id := submit(t, s, q)
			turn := takenTurn(t, s, id, q.SubmissionId)
			if scenario == "permission" {
				eventually(t, func() bool { return session(t, s, id).Waiting })
				if o := outcome(t, s, q.SubmissionId); o.TurnOutcome != pb.TurnOutcome_TURN_OUTCOME_NEEDS_INPUT {
					t.Fatal(o)
				}
				busy(t, s, id, "Actually reply hello instead.")
				release(t, p, "busy")
				cancelTurn(t, s, id, turn)
			} else {
				completedTurn(t, s, id, turn)
				completedTurn(t, s, id, sendTurn(t, s, id, "Actually reply second instead. No tools.", "", nil))
				turn = sendTurn(t, s, id, "Correction: reply ONLY the single word third. No tools.", "", nil)
				history := completedTurn(t, s, id, turn)
				var answer string
				for _, e := range history {
					if e.TurnId == turn {
						if e.GetToolCall() != nil {
							t.Fatal("old tool crossed turn boundary", e)
						}
						if m := e.GetMessage(); m.GetRole() == pb.MessageRole_MESSAGE_ROLE_ASSISTANT {
							answer = m.Text
						}
					}
				}
				if answer != "third" {
					t.Fatal(history)
				}
				turn = sendTurn(t, s, id, "No memory or MCP. Use run_command with WaitMsBeforeAsync 30000 to run `sleep 20`. No other tools.", "", nil)
				cancelTurn(t, s, id, turn)
				busy(t, s, id, "Reply word aftercancel. No tools.")
				release(t, p, "busy")
			}
			cancellation(t, completedTurn(t, s, id, turn), turn)
			if session(t, s, id).Waiting || len(pendingQuestions(t, s, id)) != 0 {
				t.Fatal("aborted prompt left a question")
			}
		})
	}
}

// Exercise the Swift client's recordings against the real wire on Linux too.
func TestSwiftProviderFrames(t *testing.T) {
	replayEnv(t)
	for _, name := range []string{"agy", "claude", "codex"} {
		t.Run(name, func(t *testing.T) {
			p := profile(t, name, "fault_swift")
			s := newStack(t, []driver.Profile{p}, nil)
			text := "run echo hello and reply ok"
			if name == "agy" {
				text = "review"
			}
			q := birth(name, t.TempDir(), text, "", "")
			id := submit(t, s, q)
			turn := takenTurn(t, s, id, q.SubmissionId)
			answer := func(a *pb.InteractionAnswer) {
				t.Helper()
				var i *pb.Interaction
				eventually(t, func() bool {
					if pending := pendingQuestions(t, s, id); len(pending) == 1 {
						i = pending[0]
						return true
					}
					return false
				})
				if !i.IsBlocking || outcome(t, s, q.SubmissionId).TurnOutcome != pb.TurnOutcome_TURN_OUTCOME_NEEDS_INPUT {
					t.Fatal(i)
				}
				_, err := s.Answer(t.Context(), connect.NewRequest(&pb.AnswerRequest{SessionId: id, RequestId: i.ProviderRequestId, Answer: a}))
				check(t, err)
			}
			choice := "p0"
			if name == "codex" {
				choice = "p3"
			}
			answer(&pb.InteractionAnswer{Kind: &pb.InteractionAnswer_PermissionOptionId{PermissionOptionId: choice}})
			if name != "codex" {
				values := map[string]*pb.QuestionAnswer{"q0": {SelectedOptionIds: []string{"o0"}, OtherText: new("other")}}
				if name == "agy" {
					values = map[string]*pb.QuestionAnswer{"q0": {OtherText: new("ochre")}, "q1": {OtherText: new("7")}, "q2": {OtherText: new("true")}, "q3": {OtherText: new("1.5")}}
				}
				answer(&pb.InteractionAnswer{Kind: &pb.InteractionAnswer_QuestionAnswers{QuestionAnswers: &pb.QuestionAnswerMap{Answers: values}}})
				if name == "claude" {
					answer(&pb.InteractionAnswer{Kind: &pb.InteractionAnswer_ApprovePlan{ApprovePlan: true}})
				}
			}
			history := completedTurn(t, s, id, turn)
			if name == "agy" {
				var boundaries []string
				for _, e := range history {
					if m := e.GetMessage(); m != nil && m.InputId == "" {
						boundaries = append(boundaries, m.Text)
					}
					if i := e.GetInteractionOpened(); i != nil {
						boundaries = append(boundaries, "ask")
					}
				}
				if !slices.Equal(boundaries, []string{"hmm", "ask", "ok", "ask"}) {
					t.Fatal(boundaries)
				}
			}
			o := outcome(t, s, q.SubmissionId)
			if name == "codex" {
				if o.TurnOutcome != pb.TurnOutcome_TURN_OUTCOME_FAILED || o.Answer != "permission declined" {
					t.Fatal(o)
				}
			} else if o.TurnOutcome != pb.TurnOutcome_TURN_OUTCOME_DONE {
				t.Fatal(o)
			}
		})
	}
}
