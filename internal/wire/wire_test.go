package wire

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// Every string in the file, including a new message not yet referenced by
// an RPC, must have an explicit class. Map keys are local question ids.
func TestStringClasses(t *testing.T) {
	classes := map[int]string{
		Line: `AttachmentUpload.filename AttachmentMeta.filename Session.title ProfileInfo.label
 ProfileInfo.unavailable_reason ModelInfo.label PermissionOption.label PermissionPrompt.summary
 QuestionItem.header QuestionOption.label ToolCallEvent.summary ToolCallEvent.intent TitleUpdatedEvent.title
 NewSession.manual_title RenameRequest.manual_title`,
		Name: `ModelInfo.efforts ModelInfo.default_effort PermissionPrompt.tool_name ToolCallEvent.tool_name`,
		Ident: `AttachmentUpload.mime_type AttachmentMeta.mime_type AttachmentMeta.sha256 Session.session_id Session.parent_id
 Session.host_id Session.profile_key Session.native_id Session.model Session.effort Session.active_turn_id Session.launch_key
 Session.unconfirmed_submission_id HostInfo.host_id HostInfo.machine_id ProfileInfo.key ModelInfo.id
 Interaction.provider_request_id PermissionOption.option_id PermissionPrompt.tool_call_id QuestionItem.id
 QuestionOption.value QuestionAnswer.selected_option_ids QuestionAnswerMap.AnswersEntry.key InteractionAnswer.permission_option_id
 SessionEvent.session_id SessionEvent.turn_id SessionEvent.item_id InputTakenEvent.submission_id InputRefusedEvent.submission_id
 MessageEvent.input_id InteractionResolvedEvent.provider_request_id NativeIdBoundEvent.native_id UsageAccount.profile_key
 LookupRequest.session_id LookupRequest.launch_key HistoryRequest.session_id NewSession.host_id NewSession.profile_key
 NewSession.parent_id NewSession.launch_key SubmitRequest.submission_id SubmitRequest.session SubmitRequest.model SubmitRequest.effort
 SubmitResponse.submission_id WaitRequest.submission_ids WaitRequest.parent_id Outcome.submission_id Outcome.session_id
 AnswerRequest.session_id AnswerRequest.request_id CancelRequest.session_id CancelRequest.turn_id CloseRequest.session_id
 RenameRequest.session_id DiffRequest.session_id LiveRun.session_id OpenRequest.host_id OpenRequest.machine_id
 WorkerCommand.command_id WorkerCommand.probe_profile StartRunCommand.session_id StartRunCommand.profile_key
 StartRunCommand.model StartRunCommand.effort StartRunCommand.resume_native_id SendInput.submission_id SendInput.model
 SendInput.effort SendInputCommand.session_id CancelTurnCommand.session_id CancelTurnCommand.turn_id
 AnswerInteractionCommand.session_id AnswerInteractionCommand.request_id StopSessionCommand.session_id
 ReportRequest.host_id ReplyRequest.host_id ReplyRequest.command_id`,
		Path: `Session.cwd NewSession.cwd DiffRequest.path DiffPayload.repo_root DiffFile.path ReadDiffCommand.cwd ReadDiffCommand.path
 StartRunCommand.cwd DiffPayload.branch`,
		RawJSON: "PermissionPrompt.raw_input_json",
		Error:   "RefusalDetail.message SessionExitedEvent.reason ErrorEvent.message InputRefusedEvent.reason",
		Body: `QuestionItem.prompt QuestionOption.description QuestionPrompt.message PlanExitPrompt.plan_markdown
 QuestionAnswer.other_text MessageEvent.text SubmitRequest.prompt Outcome.answer SendInput.prompt DiffPayload.unified_diff`,
	}
	bounds := map[string]int{}
	for n, fields := range classes {
		for _, name := range strings.Fields(fields) {
			if bounds[name] != 0 {
				t.Fatal("duplicate", name)
			}
			bounds[name] = n
		}
	}

	// Set one field per event. That keeps every oneof branch reachable and
	// prevents one rejected identity from concealing another unbounded field.
	var walk func(protoreflect.MessageDescriptor, []protoreflect.FieldDescriptor)
	walk = func(d protoreflect.MessageDescriptor, path []protoreflect.FieldDescriptor) {
		fields := d.Fields()
		for i := 0; i < fields.Len(); i++ {
			f := fields.Get(i)
			if f.Message() != nil {
				walk(f.Message(), append(path, f))
				continue
			}
			if f.Kind() != protoreflect.StringKind {
				continue
			}
			name := strings.TrimPrefix(string(f.FullName()), "skid.v1.")
			t.Run(name, func(t *testing.T) {
				limit := bounds[name]
				if limit == 0 {
					t.Fatal("missing class")
				}
				exercise := func(input, want string, reject bool) {
					t.Helper()
					e := new(pb.SessionEvent)
					m := e.ProtoReflect()
					for _, step := range path {
						if step.IsList() {
							m = m.Mutable(step).List().AppendMutable().Message()
						} else {
							m = m.Mutable(step).Message()
						}
					}
					m.Set(f, protoreflect.ValueOfString(input))
					err := NormalizeEvent(e)
					if (err != nil) != reject {
						t.Fatalf("%d bytes, want rejection %t, got %v", len(input), reject, err)
					}
					if got := m.Get(f).String(); got != want {
						t.Fatalf("incorrect %s normalization, got %d bytes, want %d", name, len(got), len(want))
					}
				}
				exact := strings.Repeat("x", limit)
				exercise(exact, exact, false)
				switch limit {
				case Ident:
					raw := exact + "!"
					if name == "SessionEvent.item_id" || name == "PermissionPrompt.tool_call_id" {
						exercise(raw, fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(raw))), false)
					} else {
						exercise(raw, raw, true)
					}
				case Line:
					exercise("  a\n\t  "+exact, "a "+exact[:limit-2], false)
				default:
					exercise(exact[:limit-1]+"界", exact[:limit-1], false)
				}
			})
		}
	}
	walk(new(pb.SessionEvent).ProtoReflect().Descriptor(), nil)
	sets := []string{}
	messages := pb.File_skid_v1_skid_proto.Messages()
	for i := 0; i < messages.Len(); i++ {
		m := messages.Get(i)
		for j := -1; j < m.Messages().Len(); j++ {
			d := m
			if j >= 0 {
				d = m.Messages().Get(j)
			}
			if d.Messages().Len() > 0 && j >= 0 {
				t.Fatal("classify nested fields", d.FullName())
			}
			for k := 0; k < d.Fields().Len(); k++ {
				f := d.Fields().Get(k)
				if d.Name() == "Session" && f.Cardinality().String() == "repeated" {
					t.Fatal(f.FullName())
				}
				if f.Kind().String() != "string" {
					continue
				}
				name := strings.TrimPrefix(string(f.FullName()), "skid.v1.")
				if bounds[name] == 0 {
					sets = append(sets, name)
				}
				delete(bounds, name)
			}
		}
	}
	if len(sets)+len(bounds) != 0 {
		t.Fatalf("unclassified %v stale %v", sets, bounds)
	}
	services := pb.File_skid_v1_skid_proto.Services()
	if services.Len() != 2 || services.Get(0).Methods().Len() != 10 || services.Get(1).Methods().Len() != 3 {
		t.Fatal("rpc surface changed")
	}
}

func TestNormalizeEvent(t *testing.T) {
	long := strings.Repeat("界", 100)
	for _, raw := range []string{"short", strings.Repeat("x", 256), long, "sha256:", "sha256:" + strings.Repeat("0", 64)} {
		p := &pb.PermissionPrompt{ToolCallId: raw, Summary: " \nb\t  a\u202e", ToolName: long, RawInputJson: strings.Repeat("a", RawJSON-1) + "界", Options: []*pb.PermissionOption{{OptionId: "p0", Label: long}}}
		e := &pb.SessionEvent{ItemId: raw, Payload: &pb.SessionEvent_InteractionOpened{InteractionOpened: &pb.Interaction{Kind: &pb.Interaction_Permission{Permission: p}}}}
		if err := NormalizeEvent(e); err != nil {
			t.Fatal(err)
		}
		want := raw
		if len(raw) > 256 || strings.HasPrefix(raw, "sha256:") {
			want = fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(raw)))
		}
		if e.ItemId != want || p.ToolCallId != want || p.Summary != "b a" || len(p.ToolName) != 30 || len(p.RawInputJson) != RawJSON-1 || !utf8.ValidString(p.Options[0].Label) || len(p.Options[0].Label) != 159 {
			t.Fatal(e.ItemId, p.Summary)
		}
		p.Options[0].OptionId = long
		if NormalizeEvent(e) == nil {
			t.Fatal("silently accepted nonlocal id")
		}
	}
	b := strings.Repeat("z", Body+1)
	for _, e := range []*pb.SessionEvent{
		{Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Text: b}}},
		{Payload: &pb.SessionEvent_InputRefused{InputRefused: &pb.InputRefusedEvent{Reason: b}}},
		{Payload: &pb.SessionEvent_Error{Error: &pb.ErrorEvent{Message: b}}},
		{Payload: &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{Reason: b}}},
	} {
		if err := NormalizeEvent(e); err != nil {
			t.Fatal(err)
		}
		if len(e.GetMessage().GetText()) != Body && len(e.GetInputRefused().GetReason()+e.GetError().GetMessage()+e.GetSessionExited().GetReason()) != Error {
			t.Fatal("incorrect clipping")
		}
	}
	for _, e := range []*pb.SessionEvent{{SessionId: long}, {TurnId: long}, {Payload: &pb.SessionEvent_NativeIdBound{NativeIdBound: &pb.NativeIdBoundEvent{NativeId: long}}}} {
		if NormalizeEvent(e) == nil {
			t.Fatal("identity silently truncated")
		}
	}
}

func TestClipContinuationBytes(t *testing.T) {
	if got := clip(strings.Repeat("\x80", Name+1), Name); got != "" {
		t.Fatalf("invalid prefix %q", got)
	}
}
