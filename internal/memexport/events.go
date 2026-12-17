package memexport

import (
	"cmp"
	"encoding/json"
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
	// Memory frames provider + [provider,host,profile] in a 51-byte section.
	// The section body escapes XML text, leaving JSON quotes intact.
	left := 1536 - 51 - len(`["","",""]`) - 2*len(provider)
	label := func(s string) string {
		s = bounded(s)
		for i, r := range s {
			switch r {
			case '&':
				left -= len("&amp;")
			case '<', '>':
				left -= len("&lt;")
			case '\ufffe', '\uffff':
				left -= 6
			case '"', '\\':
				left -= 2
			default:
				left -= utf8.RuneLen(r)
			}
			if left < 0 {
				return strings.TrimSpace(s[:i])
			}
		}
		return s
	}
	return conversation{provider, label(s.HostId), label(s.ProfileKey), bounded(s.NativeId)}
}

func prefix(s string, n int) string {
	for n < len(s) && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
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
	ID         string         `json:"event_id"`
	Role       string         `json:"role"`
	Kind       string         `json:"kind"`
	Text       string         `json:"text"`
	OccurredAt string         `json:"occurred_at"`
	TurnID     string         `json:"turn_id,omitempty"`
	Attributes map[string]any `json:"attributes"`
}

// Preserve the SQLite row boundary alongside the exact bytes used for sizing.
type item struct {
	json.RawMessage
	seq int64
	id  string
}

func project(e *pb.SessionEvent) []item {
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
	v := event{Role: role, Kind: "text", TurnID: bounded(e.TurnId), Attributes: map[string]any{},
		OccurredAt: time.UnixMilli(e.TsUnixMs).UTC().Format(time.RFC3339Nano)}
	var out []item
	const limit = 7 << 20
	// Reuse the fitted width so heavily escaped text only pays for oversized
	// marshal attempts once. A later chunk may still need to shrink.
	width := limit
	for rest := strings.ReplaceAll(m.Text, "\x00", "\uFFFD"); rest != ""; {
		v.Text = prefix(rest, min(width, len(rest)))
		v.ID = base + "/text"
		if len(out) != 0 || len(v.Text) < len(rest) {
			v.ID += "/" + strconv.Itoa(len(out))
		}
		raw, _ := json.Marshal(v)
		if len(raw) > limit {
			width = len(v.Text) / 2
			continue
		}
		out = append(out, item{raw, e.Seq, v.ID})
		rest = rest[len(v.Text):]
	}
	if role == "user" {
		for i, att := range m.Attachments {
			mime := cmp.Or(bounded(att.MimeType), "application/octet-stream")
			v.ID = fmt.Sprintf("%s/att/%d", base, i)
			v.Kind = "attachment"
			v.Text = fmt.Sprintf("%s (%s, %dB)", bounded(att.Filename), mime, att.SizeBytes)
			v.Attributes = map[string]any{"reference": "skid:" + e.SessionId + ":" + v.ID, "media_type": mime,
				"text_availability": "none", "byte_size": att.SizeBytes}
			if att.Sha256 != "" {
				v.Attributes["sha256"] = att.Sha256
			}
			raw, _ := json.Marshal(v)
			out = append(out, item{raw, e.Seq, v.ID})
		}
	}
	return out
}
