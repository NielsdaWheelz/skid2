package memexport

import (
	"cmp"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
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
	OccurredAt string         `json:"occurred_at,omitempty"`
	TurnID     string         `json:"turn_id,omitempty"`
	Attributes map[string]any `json:"attributes"`
}

// Preserve the SQLite row boundary alongside the exact bytes used for sizing.
type item struct {
	json.RawMessage
	row *pb.SessionEvent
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
	v := event{Role: role, Kind: "text", Attributes: map[string]any{}, OccurredAt: occurredAt(e)}
	if raw := e.TurnId; raw != "" {
		id := bounded(raw)
		if !hasSecret(raw) && (id == raw || !hasSecret(id)) {
			v.TurnID = id
		}
	}
	text, n := redact(m.Text)
	if n > 0 {
		v.Attributes["secret_omissions"] = n
	}
	var out []item
	const limit = 7 << 20
	// Reuse the fitted width so heavily escaped text only pays for oversized
	// marshal attempts once. A later chunk may still need to shrink.
	width := limit
	for rest := strings.ReplaceAll(text, "\x00", "\uFFFD"); rest != ""; {
		v.Text = prefix(rest, min(width, len(rest)))
		v.ID = base + "/text/" + strconv.Itoa(len(out))
		raw, _ := json.Marshal(v)
		if len(raw) > limit {
			width = len(v.Text) / 2
			continue
		}
		out = append(out, item{raw, e, v.ID})
		// Count omissions once per message, on text/0.
		delete(v.Attributes, "secret_omissions")
		rest = rest[len(v.Text):]
	}
	if role == "user" {
		for i, att := range m.Attachments {
			mime := cmp.Or(bounded(att.MimeType), "application/octet-stream")
			v.ID = fmt.Sprintf("%s/att/%d", base, i)
			v.Kind = "attachment"
			size := max(att.SizeBytes, 0)
			v.Text = fmt.Sprintf("%s (%s, %dB)", bounded(att.Filename), mime, size)
			v.Attributes = map[string]any{"reference": "skid:" + e.SessionId + ":" + v.ID, "media_type": mime,
				"text_availability": "none", "byte_size": size}
			if sha := bounded(att.Sha256); sha != "" {
				v.Attributes["sha256"] = sha
			}
			raw, _ := json.Marshal(v)
			out = append(out, item{raw, e, v.ID})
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

const omission = "[secret omitted]"

var (
	pemMarker = regexp.MustCompile(`(?i)-----(BEG[Iıİ]N|END) ([A-Zıİ0-9 ]*PR[Iıİ]VATE KEY(?: BLOCK)?)-----`)
	pemBody   = regexp.MustCompile(`(?m)\A(?:\r?\n(?:Proc-Type|DEK-Info):[^\r\n]*){0,2}(?:\r?\n)?` +
		`(?:\r?\n[ \t]*[A-Za-z0-9+/]{16,}={0,2}[ \t]*\r?$)+` +
		`(?:\r?\n[ \t]*(?:[A-Za-z0-9+/]{4}){0,3}(?:[A-Za-z0-9+/]{4}|[A-Za-z0-9+/]{3}=|[A-Za-z0-9+/]{2}==)[ \t]*\r?$)?`)
	// Consume the leading boundary since Go lacks lookbehind. Only OAuth and JWT
	// use ASCII boundaries. Capture the token itself to preserve the separator.
	token = regexp.MustCompile(`(?:^|[^\pL\pN_])(sk-[\w-]{16,}|(?:sk|rk)_live_[A-Za-z0-9]{16,}|` +
		`gh[pousr]_[A-Za-z0-9]{16,}|github_pat_\w{16,}|glpat-[\w-]{16,}|` +
		`xox[baprs]-[A-Za-z0-9-]{16,}|AIza[\w-]{20,}|ya29\.[\w-]{16,}|` +
		`(?:AKIA|ASIA)[A-Z0-9]{16}\b|jmem_[\w-]{16,})|` +
		`(?:^|[^\w])(1//0[\w-]{16,})|` +
		`(?:^|[^\w-])(eyJ[\w-]{5,}\.[\w-]{8,}\.[\w-]{16,})`)
	quotedString = regexp.MustCompile(`"(?:\\.|[^"\\])*"`)
)

// Pair complete keys across quoted strings before handling incomplete PEMs.
func redactPEMs(text string, completeOnly bool) (string, int) {
	matches := pemMarker.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return text, 0
	}
	// Pair each BEGIN with the next END of its type in one reverse pass.
	ends := map[string]int{}
	for i := len(matches) - 1; i >= 0; i-- {
		m := matches[i]
		key := strings.ToUpper(text[m[4]:m[5]])
		if strings.EqualFold(text[m[2]:m[3]], "END") {
			ends[key] = m[1]
			matches[i] = nil
		} else if end := ends[key]; end != 0 {
			m[1] = end
		} else if completeOnly {
			matches[i] = nil
		} else {
			m[1] += len(strings.TrimSuffix(pemBody.FindString(text[m[1]:]), "\r"))
		}
	}
	var pieces []string
	offset := 0
	for _, m := range matches {
		if m == nil || m[0] < offset {
			continue
		}
		pieces = append(pieces, text[offset:m[0]])
		offset = m[1]
	}
	return strings.Join(append(pieces, text[offset:]), omission), len(pieces)
}

func clean(text string) (string, int) {
	text, n := redactPEMs(text, false)
	var pieces []string
	offset := 0
	for _, m := range token.FindAllStringSubmatchIndex(text, -1) {
		start, end := max(m[2], m[4], m[6]), m[1]
		// Go's trailing word boundary on AWS keys only checks ASCII.
		if strings.HasPrefix(text[start:], "AKIA") || strings.HasPrefix(text[start:], "ASIA") {
			next, _ := utf8.DecodeRuneInString(text[end:])
			if unicode.IsLetter(next) || unicode.IsNumber(next) {
				continue
			}
		}
		pieces = append(pieces, text[offset:start])
		offset = end
	}
	return strings.Join(append(pieces, text[offset:]), omission), n + len(pieces)
}

func hasSecret(text string) bool {
	_, n := redact(text)
	return n > 0
}

func redact(text string) (string, int) {
	if !strings.Contains(text, `"`) || !strings.Contains(text, `\`) {
		return clean(text)
	}
	// Expose escaped PEM markers first. A key can span multiple JSON strings.
	var count int
	quoted := func(markersOnly bool) string {
		return quotedString.ReplaceAllStringFunc(text, func(raw string) string {
			if markersOnly && !strings.Contains(raw, `\u`) {
				return raw
			}
			var decoded string
			if json.Unmarshal([]byte(raw), &decoded) != nil {
				return raw
			}
			if markersOnly {
				if slices.Equal(pemMarker.FindAllString(decoded, -1), pemMarker.FindAllString(raw, -1)) {
					return raw
				}
			} else {
				cleanText, n := clean(decoded)
				if n == 0 {
					return raw
				}
				count += n
				decoded = cleanText
			}
			v, _ := json.Marshal(decoded)
			return string(v)
		})
	}
	if strings.Contains(text, `\u`) {
		text = quoted(true)
	}
	text, count = redactPEMs(text, true)
	text = quoted(false)
	text, n := clean(text)
	return text, count + n
}
