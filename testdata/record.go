//go:build ignore

// Run from the repository root: go run testdata/record.go codex claude agy
// Only this program contacts providers. Never persist unsanitized responses.
package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
)

type obj = map[string]any

func check(err error) {
	if err != nil {
		panic(err)
	}
}

type recording struct {
	dir, provider, version string
	names                  map[string]string
	steps                  []obj
	input                  *json.Encoder
	output                 *bufio.Scanner
}

func (r *recording) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, r.provider, args...)
	cmd.Dir = r.dir
	return cmd
}

func (r *recording) start(args ...string) func() {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	cmd := r.command(ctx, args...)
	in, err := cmd.StdinPipe()
	check(err)
	out, err := cmd.StdoutPipe()
	check(err)
	r.input = json.NewEncoder(in)
	r.output = bufio.NewScanner(out)
	r.output.Buffer(nil, 32<<20)
	check(cmd.Start())
	return func() { in.Close(); cancel(); cmd.Wait() }
}

func decode(line []byte) obj {
	d := json.NewDecoder(bytes.NewReader(line))
	d.UseNumber()
	var m obj
	check(d.Decode(&m))
	return m
}

func (r *recording) send(frame obj) {
	check(r.input.Encode(frame))
	r.steps = append(r.steps, obj{"in": frame})
}

func (r *recording) until(done func(obj) bool) obj {
	for r.output.Scan() {
		m := decode(r.output.Bytes())
		r.steps = append(r.steps, obj{"out": m})

		if done(m) {
			return m
		}
	}
	check(r.output.Err())
	panic("unexpected EOF from " + r.provider)
}

func (r *recording) call(id, method string, params obj) obj {
	if r.provider == "claude" {
		params["subtype"] = method
		r.send(obj{"type": "control_request", "request_id": id, "request": params})
		m := r.until(func(m obj) bool { res, _ := m["response"].(obj); return res["request_id"] == id })
		res := m["response"].(obj)
		if res["subtype"] != "success" {
			panic(method + " rejected")
		}
		result, _ := res["response"].(obj)
		return result
	}
	r.send(obj{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	m := r.until(func(m obj) bool { return m["id"] == id })
	if m["error"] != nil {
		panic(method + " rejected")
	}
	result, _ := m["result"].(obj)
	return result
}

func (r *recording) codex() func() {
	stop := r.start("app-server", "--listen", "stdio://", "-c", "mcp_servers.jarvis-memory.enabled=false")
	r.call("1", "initialize", obj{"clientInfo": obj{"name": "skid", "version": "1"}, "capabilities": obj{"experimentalApi": true, "optOutNotificationMethods": []string{"turn/diff/updated", "item/fileChange/outputDelta", "item/fileChange/patchUpdated"}}})
	r.send(obj{"method": "initialized"})
	return stop
}

func (r *recording) claude(args ...string) func() {
	stop := r.start(append(strings.Fields("--print --input-format stream-json --output-format stream-json --verbose"), args...)...)
	r.call("1", "initialize", obj{})
	return stop
}

func (r *recording) probe() {
	switch r.provider {
	case "claude":
		defer r.claude("--no-session-persistence")()
		r.call("2", "get_usage", obj{"skip_behaviors": true})
		r.save("probe")
	case "codex":
		for _, scenario := range []string{"models", "quota"} {
			stop := r.codex()
			r.call("2", "account/read", obj{"refreshToken": false})
			if scenario == "models" {
				r.call("3", "model/list", obj{"includeHidden": false, "limit": 100})
			} else {
				r.call("3", "account/rateLimits/read", obj{})
			}
			stop()
			r.save(scenario)
		}
	case "agy":
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		data, err := r.command(ctx, "models").Output()
		check(err)
		r.steps = []obj{{"out_raw": string(data)}}
		r.save("models")
		data, err = r.command(ctx, "usage", "--json").Output()
		check(err)
		r.steps = []obj{{"out": decode(data)}}
		r.save("quota")
	}
}

const prompt = "run echo hello and reply ok"
const follow = "reply with one word ok"

func (r *recording) session(native string) string {
	switch r.provider {
	case "codex":
		defer r.codex()()
		method, params := "thread/start", obj{"cwd": r.dir, "approvalPolicy": "never", "sandbox": "danger-full-access", "model": "gpt-6.2-sol"}
		text := prompt
		if native != "" {
			method, params["threadId"], text = "thread/resume", native, follow
		}
		thread := r.call("2", method, params)["thread"].(obj)
		native = thread["id"].(string)
		r.call("3", "turn/start", obj{"threadId": native, "model": "gpt-6.2-sol", "effort": "low", "input": []obj{{"type": "text", "text": text}}})
		r.until(func(m obj) bool { return m["method"] == "turn/completed" })
	case "claude":
		args := strings.Fields("--include-partial-messages --replay-user-messages --permission-mode bypassPermissions --allow-dangerously-skip-permissions --permission-prompt-tool stdio")
		resume := native != ""
		if resume {
			args = append(args, "--resume="+native, "--model", "haiku")
		} else {
			native = uuid.NewString()
			args = append(args, "--session-id="+native, "--model", "sonnet", "--effort", "low")
		}
		r.names[native] = "$var:NATIVE_ID"
		defer r.claude(args...)()
		user := func(text string) {
			r.send(obj{"type": "user", "uuid": uuid.NewString(), "message": obj{"role": "user", "content": []obj{{"type": "text", "text": text}}}})
		}
		if !resume {
			user(prompt)
			r.until(func(m obj) bool { return m["type"] == "result" })
			r.call("2", "set_model", obj{"model": "haiku"})
			r.call("3", "apply_flag_settings", obj{"settings": obj{"effortLevel": nil}})
		}
		user(follow)
		if !resume {
			r.call("4", "interrupt", obj{})
		} else {
			r.until(func(m obj) bool { return m["type"] == "result" })
		}
	case "agy":
		defer r.start("acp", "--stdio", "--dangerously-skip-permissions", "--include-default-customizations=false", "--gemini-dir", os.Getenv("HOME")+"/.gemini", "--app-data-dir", "antigravity-cli")()
		r.call("1", "initialize", obj{"protocolVersion": 1, "clientCapabilities": obj{"elicitation": obj{"form": obj{}}}})
		r.call("2", "authenticate", obj{"methodId": "oauth-personal"})
		method, params := "session/new", obj{"cwd": r.dir, "mcpServers": []string{}}
		resume := native != ""
		if resume {
			method, params["sessionId"] = "session/resume", native
		}
		result := r.call("3", method, params)
		if !resume {
			native = result["sessionId"].(string)
		}
		id := 3
		for _, option := range result["configOptions"].([]any) {
			o := option.(obj)
			if o["category"] == "model" && o["currentValue"] != "gemini-4-carbon" {
				id++
				r.call(fmt.Sprint(id), "session/set_config_option", obj{"sessionId": native, "configId": o["id"], "value": "gemini-4-carbon"})
			}
		}
		input := func(text string) obj {
			return obj{"sessionId": native, "prompt": []obj{{"type": "text", "text": text}}}
		}
		if !resume {
			r.call(fmt.Sprint(id+2), "session/prompt", input("only run echo hello in this empty directory and reply ok. no memory, file reads or other tools."))
			r.send(obj{"jsonrpc": "2.0", "id": "next", "method": "session/prompt", "params": input(follow)})
			r.send(obj{"jsonrpc": "2.0", "method": "session/cancel", "params": obj{"sessionId": native}})
			r.until(func(m obj) bool { return m["id"] == "next" })
		} else {
			r.call(fmt.Sprint(id+2), "session/prompt", input(follow))
		}
		r.call("close", "session/close", obj{"sessionId": native})
	}
	return native
}

func (r *recording) save(scenario string) {
	// Replace equal identifiers consistently, including across a resume.
	private := regexp.MustCompile(`(?i)[a-z0-9._%+-]+@[a-z0-9.-]+\.[a-z]+|[a-z0-9.-]+\.ts\.net|[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}|^(rs_|msg_|toolu_|call_|req_|acct_|org-|user-)[a-z0-9_-]{16,}$|[a-z0-9+/=]{64,}|\b(sk-|AIza|ya29\.|ghp_|eyJ)[a-z0-9_.-]{16,}|Bearer [^\s]+`)
	paths := strings.NewReplacer("/private"+r.dir, "/workspace", r.dir, "/workspace", os.Getenv("HOME"), "/profile", "/private/var/", "/tmp/")
	var clean func(any) any
	clean = func(v any) any {
		switch x := v.(type) {
		case obj:
			out := obj{}
			for k, v := range x {
				switch strings.ToLower(k) {
				case "extra_usage", "spend", "credential_expires_at", "subscription_type", "subscriptiontype":
					v = nil
				case "messaging_socket_path", "organization", "organizationname", "orgname", "servername", "accountid", "account_id", "organization_id", "org_id", "userid", "user_id", "signature", "access_token", "refreshtoken", "token":
					if text, ok := v.(string); ok && text != "" {
						v = "redacted"
					}
				}
				out[clean(k).(string)] = clean(v)
			}
			return out
		case []any:
			for i, v := range x {
				x[i] = clean(v)
			}
		case string:
			if x == r.dir {
				return "$var:CWD"
			}
			if n, ok := r.names[x]; ok {
				return n
			}
			x = paths.Replace(x)
			return private.ReplaceAllStringFunc(x, func(id string) string {
				if strings.Contains(id, "@") {
					return "user@example.invalid"
				}
				if r.names[id] == "" {
					r.names[id] = fmt.Sprintf("id-%d", len(r.names)+1)
				}
				return r.names[id]
			})
		}
		return v
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	check(enc.Encode(obj{"provider": r.provider, "provenance": "recorded", "scenario": scenario, "cli_version": r.version, "note": "live stdio, sanitized identifiers and paths", "ignore_term": false}))
	for _, step := range r.steps {
		if in, ok := step["in"].(obj); ok {
			if id, ok := in["uuid"].(string); ok {
				name := fmt.Sprintf("user%d", len(r.names))
				r.names[id] = "$var:" + name
				in["uuid"] = "$capture:" + name
			}
			if r.provider == "agy" && (in["id"] == "next" || in["id"] == "close") {
				in["id"] = "$capture:" + in["id"].(string)
			}
		} else if out, ok := step["out"].(obj); ok && r.provider == "agy" && (out["id"] == "next" || out["id"] == "close") {
			out["id"] = "$var:" + out["id"].(string)
		}
		check(enc.Encode(clean(step)))
	}
	if bytes.Contains(bytes.ToLower(b.Bytes()), []byte("jarvis")) {
		panic("private tool output in transcript")
	}
	path := filepath.Join("testdata", "transcripts", r.provider, scenario+".jsonl")
	check(os.WriteFile(path, b.Bytes(), 0644))
	fmt.Println(path, len(r.steps), "steps", b.Len(), "bytes")
	r.steps = nil
}

func main() {
	for _, key := range strings.Fields("OPENAI_API_KEY CODEX_API_KEY ANTHROPIC_API_KEY ANTHROPIC_AUTH_TOKEN ANTHROPIC_FOUNDRY_API_KEY GEMINI_API_KEY GOOGLE_API_KEY CLAUDECODE SKID_SESSION_ID SKID_SESSION_TOKEN") {
		check(os.Unsetenv(key))
	}
	home := os.Getenv("HOME")
	check(os.Setenv("CODEX_HOME", cmp.Or(os.Getenv("CODEX_HOME"), home+"/.codex-work")))
	check(os.Setenv("CLAUDE_CONFIG_DIR", cmp.Or(os.Getenv("CLAUDE_CONFIG_DIR"), home+"/.claude-work")))
	check(os.Setenv("AGY_CLI_DISABLE_AUTO_UPDATE", "true"))
	// Keep account access, but exclude private hooks and custom instructions.
	check(os.Setenv("CLAUDE_CODE_SAFE_MODE", "1"))
	providers := os.Args[1:]
	if len(providers) == 0 {
		providers = []string{"codex", "claude", "agy"}
	}
	for _, provider := range providers {
		dir, err := os.MkdirTemp("/tmp", "skid-record-")
		check(err)
		defer os.RemoveAll(dir)
		r := recording{provider: provider, dir: dir, names: map[string]string{}}
		version, err := r.command(context.Background(), "--version").Output()
		check(err)
		r.version = strings.TrimSpace(string(version))
		fmt.Println(provider, r.version, dir)
		r.probe()
		native := r.session("")
		r.save("session_full")
		r.session(native)
		r.save("resume")
	}
}
