package e2e

import (
	"encoding/json"
	"io/fs"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestTranscriptSanitization(t *testing.T) {
	versions := map[string][]string{"codex": {"codex-cli 0.177.3"}, "claude": {"2.1.345 (Claude Code)", "2.1.347 (Claude Code)", "2.1.351 (Claude Code)"}, "agy": {"1.5.31"}}
	secret := regexp.MustCompile(`/Users/|/home/|/private/var/|/tmp/skid-record-|(^|[^A-Za-z0-9_])sk-(ant-|proj-)?[A-Za-z0-9_-]{16,}|AIza|ya29\.|ghp_|Bearer |eyJ[A-Za-z0-9_-]{10,}\.|(?i:[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12})`)
	address := regexp.MustCompile(`(?i)[a-z0-9._%+-]+@[a-z0-9.-]+\.[a-z]+|[a-z0-9.-]+\.ts\.net\b`)
	example := regexp.MustCompile(`(?i)@example\.(invalid|test|org)$|^([a-z0-9.-]+\.)?example\.ts\.net$`)
	if secret.MatchString("task-1") {
		t.Fatal("ordinary task id matched key pattern")
	}
	root := "../testdata/transcripts"
	check(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		t.Run(filepath.ToSlash(path[len(root)+1:]), func(t *testing.T) {
			frames := transcript(path)
			if len(frames) < 2 {
				t.Fatal("empty transcript")
			}
			h := frames[0]
			if kill, ok := h["expect_kill"]; ok {
				if kill != true || h["provenance"] != "fault" {
					t.Fatal("unexpected kill exemption")
				}
				delete(h, "expect_kill")
			}
			provider := filepath.Base(filepath.Dir(path))
			scenario := strings.TrimSuffix(d.Name(), ".jsonl")
			_, flag := h["ignore_term"].(bool)
			note, ok := h["note"].(string)
			version, _ := h["cli_version"].(string)
			if filepath.Ext(path) != ".jsonl" || len(h) != 6 || h["scenario"] != scenario || h["provider"] != provider || !slices.Contains(versions[provider], version) || !flag || !ok {
				t.Fatal("invalid transcript header")
			}
			switch h["provenance"] {
			case "recorded":
				if strings.HasPrefix(scenario, "fault_") || h["ignore_term"] == true {
					t.Fatal("fault labeled recorded")
				}
			case "fault":
				if strings.TrimSpace(note) == "" || (scenario != "interactions" && !strings.HasPrefix(scenario, "fault_")) {
					t.Fatal("unexplained fault or replaced baseline")
				}
			default:
				t.Fatal("missing provenance")
			}
			for line, frame := range frames {
				var inspect func(any)
				inspect = func(v any) {
					switch x := v.(type) {
					case object:
						if provider == "claude" {
							if a, ok := x["account"].(object); ok && a["organization"] != "" && a["organization"] != "redacted" {
								t.Fatalf("line %d: private organization", line+1)
							}
							if x["extra_usage"] != nil || x["spend"] != nil || x["credential_expires_at"] != nil || x["subscriptionType"] != nil || x["subscription_type"] != nil {
								t.Fatalf("line %d: private billing or credential metadata", line+1)
							}
						}
						if raw, ok := x["out_raw"].(string); ok && json.Valid([]byte(raw)) {
							var decoded any
							d := json.NewDecoder(strings.NewReader(raw))
							d.UseNumber()
							check(t, d.Decode(&decoded))
							inspect(decoded)
						}
						for k, v := range x {
							inspect(k)
							inspect(v)
						}
					case []any:
						for _, v := range x {
							inspect(v)
						}
					case string:
						if secret.MatchString(x) {
							t.Fatalf("line %d: private path, credential or uuid", line+1)
						}
						for _, id := range address.FindAllString(x, -1) {
							if !example.MatchString(id) {
								t.Fatalf("line %d: private address", line+1)
							}
						}
					}
				}
				inspect(frame)
				if line == 0 {
					continue
				}
				if len(frame) != 1 {
					t.Fatalf("line %d: expected one step", line+1)
				}
				for verb, v := range frame {
					valid := false
					switch verb {
					case "in":
						_, valid = v.(object)
					case "out":
						valid = true
					case "out_raw", "err_raw", "wait":
						_, valid = v.(string)
					case "exit":
						if n, ok := v.(json.Number); ok {
							_, err := n.Int64()
							valid = err == nil && line == len(frames)-1
						}
					}
					if !valid {
						t.Fatalf("line %d: invalid step %q", line+1, verb)
					}
				}
			}
		})
		return nil
	}))
}
