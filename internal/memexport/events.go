package memexport

import (
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
)

type conversation struct {
	Provider string `json:"provider"`
	Host     string `json:"host,omitempty"`
	Profile  string `json:"profile,omitempty"`
	NativeID string `json:"native_id,omitempty"`
}

func source(s *pb.Session) conversation {
	provider := strings.ToLower(strings.TrimPrefix(s.Provider.String(), "PROVIDER_"))
	if provider == "agy" {
		provider = "antigravity"
	}
	return conversation{provider, bounded(s.HostId), bounded(s.ProfileKey), bounded(s.NativeId)}
}

func bounded(s string) string {
	var out strings.Builder
	for i, r := range s {
		if unicode.IsControl(r) {
			r = utf8.RuneError
		}
		if out.Len()+utf8.RuneLen(r) > 256 {
			s = s[:i]
			break
		}
		out.WriteRune(r)
	}
	// Test the retained input before replacing whitespace controls like tabs.
	if strings.TrimSpace(s) == "" {
		return ""
	}
	return out.String()
}

type event struct {
	seq        int64          // ledger row shared by the message and its attachments
	ID         string         `json:"event_id"`
	Role       string         `json:"role"`
	Kind       string         `json:"kind"`
	Text       string         `json:"text"`
	OccurredAt string         `json:"occurred_at,omitempty"`
	TurnID     string         `json:"turn_id,omitempty"`
	Attributes map[string]any `json:"attributes"`
}

func project(e *pb.SessionEvent) []event {
	if e.ScopeId != "" {
		return nil
	}
	m := e.GetMessage()
	var role string
	switch m.GetRole() {
	case pb.MessageRole_MESSAGE_ROLE_USER:
		role = "user"
	case pb.MessageRole_MESSAGE_ROLE_ASSISTANT:
		role = "assistant"
	default:
		return nil
	}
	base := strconv.FormatInt(e.Seq, 10)
	v := event{seq: e.Seq, Role: role, OccurredAt: occurredAt(e), TurnID: bounded(e.TurnId)}
	var out []event
	if m.Text != "" {
		v.ID = base + "/text/0"
		v.Kind, v.Text, v.Attributes = "text", m.Text, map[string]any{}
		out = append(out, v)
	}
	if role == "user" {
		for i, att := range m.Attachments {
			mime := att.MimeType
			if strings.TrimSpace(mime) == "" {
				mime = "application/octet-stream"
			}
			v.ID = fmt.Sprintf("%s/att/%d", base, i)
			v.Kind = "attachment"
			size := max(att.SizeBytes, 0)
			v.Text = fmt.Sprintf("%s (%s, %dB)", att.Filename, mime, size)
			v.Attributes = map[string]any{"reference": "skid:" + e.SessionId + ":" + v.ID, "media_type": mime,
				"text_availability": "none", "byte_size": size}
			if att.Sha256 != "" {
				v.Attributes["sha256"] = att.Sha256
			}
			out = append(out, v)
		}
	}
	return out
}

func occurredAt(e *pb.SessionEvent) string {
	t := time.UnixMilli(e.TsUnixMs).UTC()
	if y := t.Year(); y < 1 || y > 9999 {
		return ""
	}
	return t.Format(time.RFC3339Nano)
}
