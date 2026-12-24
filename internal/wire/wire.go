// Package wire bounds new traffic. Historical records bypass normalization.
package wire

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

const (
	Line        = 160
	Name        = 32
	Ident       = 256
	Path        = 4 << 10
	RawJSON     = 16 << 10
	Error       = 64 << 10
	Body        = 32 << 20
	Interaction = 15 << 20
	Profile     = 128 << 10
	Profiles    = 64
)

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func Title(s string) string {
	var b strings.Builder
	space := false
	for _, r := range s {
		if unicode.IsSpace(r) {
			space = b.Len() > 0
			continue
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
			continue
		}
		if space {
			b.WriteByte(' ')
			space = false
		}
		b.WriteRune(r)
		if b.Len() >= Line {
			break
		}
	}
	return strings.TrimRight(clip(b.String(), Line), " \u200d")
}

func correlation(s string) string {
	if len(s) > Ident || strings.HasPrefix(s, "sha256:") {
		return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(s)))
	}
	return s
}

func IDs(values ...string) bool {
	for _, v := range values {
		if len(v) > Ident {
			return false
		}
	}
	return true
}

// NormalizeEvent runs exactly once, after local ids have been assigned.
// Opaque identities must never be silently shortened. The caller measures
// the complete normalized interaction before installing its reply callback.
func NormalizeEvent(e *pb.SessionEvent) error {
	e.ItemId = correlation(e.ItemId)
	ids := []string{e.SessionId, e.TurnId}
	switch p := e.Payload.(type) {
	case *pb.SessionEvent_Message:
		m := p.Message
		m.Text = clip(m.Text, Body)
		ids = append(ids, m.InputId)
		for _, a := range m.Attachments {
			a.Filename = Title(a.Filename)
			ids = append(ids, a.MimeType, a.Sha256)
		}
	case *pb.SessionEvent_ToolCall:
		t := p.ToolCall
		t.ToolName, t.Summary, t.Intent = clip(t.ToolName, Name), Title(t.Summary), Title(t.Intent)
	case *pb.SessionEvent_InteractionOpened:
		i := p.InteractionOpened
		ids = append(ids, i.ProviderRequestId)
		if a := i.GetPermission(); a != nil {
			a.ToolCallId = correlation(a.ToolCallId)
			a.ToolName, a.Summary, a.RawInputJson = clip(a.ToolName, Name), Title(a.Summary), clip(a.RawInputJson, RawJSON)
			for _, o := range a.Options {
				o.Label = Title(o.Label)
				ids = append(ids, o.OptionId)
			}
		}
		if q := i.GetQuestion(); q != nil {
			q.Message = clip(q.Message, Body)
			for _, item := range q.Items {
				ids = append(ids, item.Id)
				item.Header, item.Prompt = Title(item.Header), clip(item.Prompt, Body)
				for _, o := range item.Options {
					o.Label, o.Description = Title(o.Label), clip(o.Description, Body)
					ids = append(ids, o.Value)
				}
			}
		}
		if a := i.GetPlanExit(); a != nil {
			a.PlanMarkdown = clip(a.PlanMarkdown, Body)
		}
	case *pb.SessionEvent_InteractionResolved:
		ids = append(ids, p.InteractionResolved.ProviderRequestId)
	case *pb.SessionEvent_TitleUpdated:
		p.TitleUpdated.Title = Title(p.TitleUpdated.Title)
	case *pb.SessionEvent_NativeIdBound:
		ids = append(ids, p.NativeIdBound.NativeId)
	case *pb.SessionEvent_Error:
		p.Error.Message = clip(p.Error.Message, Error)
	case *pb.SessionEvent_SessionExited:
		p.SessionExited.Reason = clip(p.SessionExited.Reason, Error)
	case *pb.SessionEvent_InputTaken:
		ids = append(ids, p.InputTaken.SubmissionId)
	case *pb.SessionEvent_InputRefused:
		ids = append(ids, p.InputRefused.SubmissionId)
		p.InputRefused.Reason = clip(p.InputRefused.Reason, Error)
	}
	if !IDs(ids...) {
		return fmt.Errorf("event identity exceeds %d bytes", Ident)
	}
	return nil
}

// ProfileInfo.models and ModelInfo.efforts both use a one-byte tag.
func field(n int) int { return 1 + protowire.SizeBytes(n) }

func NormalizeProfile(p *pb.ProfileInfo) error {
	if p.GetKey() == "" || !IDs(p.Key) || p.Provider < pb.Provider_PROVIDER_CODEX || p.Provider > pb.Provider_PROVIDER_AGY {
		return fmt.Errorf("invalid profile identity")
	}
	p.Label, p.UnavailableReason = Title(p.Label), Title(p.UnavailableReason)
	models := p.Models
	p.Models = nil
	left := Profile - proto.Size(p)
	if left < 0 {
		return fmt.Errorf("profile exceeds %d bytes", Profile)
	}
	for j, m := range models {
		if m.GetIsDefault() {
			copy(models[1:j+1], models[:j])
			models[0] = m
			break
		}
	}
	for _, m := range models {
		if m.GetId() == "" || !IDs(m.Id) || len(m.DefaultEffort) > Name {
			return fmt.Errorf("invalid model identity or effort")
		}
		m.Label = Title(m.Label)
		efforts := m.Efforts
		m.Efforts = nil
		size := proto.Size(m)
		m.Efforts = efforts
		if field(size) > left {
			break
		}
		for j, v := range m.Efforts {
			if len(v) > Name {
				return fmt.Errorf("effort exceeds %d bytes", Name)
			}
			size += field(len(v))
			if field(size) > left {
				m.Efforts = m.Efforts[:j]
				p.Models = append(p.Models, m)
				return nil
			}
		}
		left -= field(size)
		p.Models = append(p.Models, m)
	}
	return nil
}
