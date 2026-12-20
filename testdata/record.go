//go:build ignore

// Run from the repository root: go run testdata/record.go codex claude agy
// Use -scenario turn_events or -scenario input_dispatch for in-turn and dispatch probes.
// Only this program contacts providers. Never persist unsanitized responses.
package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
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
	r.call("2", "account/read", obj{"refreshToken": false})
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

func (r *recording) session(native, scenario string) string {
	events := scenario == "turn_events"
	if events && r.provider != "claude" {
		check(os.WriteFile(filepath.Join(r.dir, "sample.txt"), []byte("needle\n"), 0600))
	}
	const interrupt = "Run exactly `sleep 30` in the foreground using the shell and wait for it to finish. No other tools."

	switch r.provider {
	case "codex":
		defer r.codex()()
		method, params := "thread/start", obj{"cwd": r.dir, "approvalPolicy": "never", "sandbox": "danger-full-access", "model": "gpt-6.2-sol"}
		text := prompt
		if native != "" {
			method, params["threadId"], text = "thread/resume", native, follow
		}
		thread := r.call("3", method, params)["thread"].(obj)
		native = thread["id"].(string)
		input := func(text string) []obj { return []obj{{"type": "text", "text": text}} }
		start := func(id, text string) any {
			return r.call(id, "turn/start", obj{"threadId": native, "model": "gpt-6.2-sol", "effort": "low", "input": input(text)})["turn"].(obj)["id"]
		}
		end := func(m obj) bool { return m["method"] == "turn/completed" }
		if scenario == "stale_steer" {
			turn := start("4", "Reply ok. No tools.")
			r.until(end)
			r.send(obj{"jsonrpc": "2.0", "id": "5", "method": "turn/steer", "params": obj{"threadId": native, "expectedTurnId": turn, "input": input("stale steer")}})
			reply := r.until(func(m obj) bool { return m["id"] == "5" })
			if reply["error"].(obj)["code"] != json.Number("-32600") {
				panic("expected stale steer refusal")
			}
			break
		}
		if events {
			waitCommand := func(command string) {
				r.until(func(m obj) bool {
					if end(m) {
						panic("turn ended before " + command)
					}
					if m["method"] != "item/started" {
						return false
					}
					it := m["params"].(obj)["item"].(obj)
					return it["type"] == "commandExecution" && strings.Contains(it["command"].(string), command)
				})
			}
			start("4", "Run exactly these three separate shell commands, one at a time: `cat sample.txt`, `rg needle .`, `ls`. Then reply ok. No other tools.")
			r.until(end)
			turn := start("5", "Run exactly `sleep 2` in the shell and wait, then reply first. No other tools.")
			waitCommand("sleep 2")
			r.call("6", "turn/steer", obj{"threadId": native, "expectedTurnId": turn, "input": input("Reply second instead.")})
			r.until(end)
			turn = start("7", interrupt)
			waitCommand("sleep 30")
			r.call("8", "turn/interrupt", obj{"threadId": native, "turnId": turn})
		} else {
			start("4", text)
		}
		r.until(end)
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
		user := func(text string) string {
			id := uuid.NewString()
			r.send(obj{"type": "user", "uuid": id, "message": obj{"role": "user", "content": []obj{{"type": "text", "text": text}}}})
			return id
		}
		result := func(m obj) bool { return m["type"] == "result" }
		cancel := func(request, target string) {
			r.call(request, "interrupt", obj{"for_user_message_uuids": []any{target}, "cancel_queued": true})
		}
		if events || scenario == "interrupt" {
			bash := func(m obj) bool {
				if result(m) {
					panic("result before Bash")
				}
				if m["type"] != "assistant" {
					return false
				}
				return slices.ContainsFunc(m["message"].(obj)["content"].([]any), func(v any) bool {
					b := v.(obj)
					return b["type"] == "tool_use" && b["name"] == "Bash"
				})
			}
			if scenario == "interrupt" {
				turn := user("Use Bash to run exactly `sleep 30` in the foreground. No other tools.")
				r.until(bash)
				steer := user("Reply exact word mango. No tools.")
				r.until(func(m obj) bool { return m["command_uuid"] == steer && m["state"] == "queued" })
				cancel("2", turn)
				r.until(result)
				turn = user("Write the numbers 1 through 40 separated by spaces on one line. No tools.")
				r.until(func(m obj) bool { return m["isReplay"] == true && m["uuid"] == turn })
				steer = user("Now reply with ONLY the single word apple. No tools.")
				r.until(result)
				r.until(func(m obj) bool { return m["command_uuid"] == steer && m["state"] == "started" })
				r.until(result)
				break
			}
			user("Use Bash to run exactly `sleep 2 && echo first` in the foreground, then reply first. No other tools.")
			r.until(bash)
			second := user("Reply second instead.")
			ids, _ := r.until(result)["user_message_uuids"].([]any)
			if !slices.Contains(ids, any(second)) {
				r.until(result)
			}
			// Interrupt once at tool_use and once while Bash is executing.
			for i, delay := range []time.Duration{0, 500 * time.Millisecond} {
				turn := user(interrupt)
				r.until(bash)
				time.Sleep(delay)
				cancel(fmt.Sprint(i+2), turn)
				r.until(result)
			}
			break
		}
		if !resume {
			user(prompt)
			r.until(result)
			r.call("2", "set_model", obj{"model": "haiku"})
			r.call("3", "apply_flag_settings", obj{"settings": obj{"effortLevel": nil}})
		}
		turn := user(follow)
		if !resume {
			r.until(func(m obj) bool { return m["command_uuid"] == turn && m["state"] == "started" })
			cancel("4", turn)
		} else {
			r.until(result)
		}
	case "agy":
		args := []string{"acp", "--stdio", "--include-default-customizations=false", "--gemini-dir", os.Getenv("HOME") + "/.gemini", "--app-data-dir", "antigravity-cli"}
		if scenario != "permission" {
			args = append(args, "--dangerously-skip-permissions")
		}
		defer r.start(args...)()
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
		if scenario != "" {
			id++
			r.call(fmt.Sprint(id), "session/set_config_option", obj{"sessionId": native, "configId": "thought_level", "value": "low"})
		}
		input := func(text string) obj {
			return obj{"sessionId": native, "prompt": []obj{{"type": "text", "text": text}}}
		}
		promptRPC := func(text string) string {
			id := uuid.NewString()
			r.send(obj{"jsonrpc": "2.0", "id": id, "method": "session/prompt", "params": input(text)})
			return id
		}
		reply := func(id string) obj { return r.until(func(m obj) bool { return m["id"] == id }) }
		cancel := func() { r.send(obj{"jsonrpc": "2.0", "method": "session/cancel", "params": obj{"sessionId": native}}) }
		waitTool := func(id string) {
			r.until(func(m obj) bool {
				if m["id"] == id {
					panic("prompt ended before run_command")
				}
				params, _ := m["params"].(obj)
				u, _ := params["update"].(obj)
				return u["sessionUpdate"] == "tool_call" && u["name"] == "run_command" && u["status"] == "in_progress"
			})
		}
		const sleep = "No memory or MCP. Use run_command with WaitMsBeforeAsync 30000 to run `sleep 20`. No other tools."
		switch scenario {
		case "steer":
			first := promptRPC("No memory or MCP. Use run_command with WaitMsBeforeAsync 10000 to run `sleep 4 && echo first`, then reply exactly the word first. No other tools.")
			r.until(func(m obj) bool { return m["method"] == "session/update" })
			next := promptRPC("Change of plan: reply with ONLY the single word second. No tools.")
			reply(first)
			reply(next)
			first = promptRPC(sleep)
			waitTool(first)
			next = promptRPC("Instead run `sleep 20 && echo steered` with WaitMsBeforeAsync 30000.")
			reply(first)
			cancel()
			reply(next)
		case "edge":
			first := promptRPC("No memory or MCP. Use run_command with WaitMsBeforeAsync 10000 to run `sleep 3 && echo first`, then reply exactly the word first. No other tools.")
			waitTool(first)
			second := promptRPC("Actually reply second instead. No tools.")
			reply(first)
			third := promptRPC("Correction: reply ONLY the single word third. No tools.")
			reply(second)
			reply(third)
			first = promptRPC(sleep)
			waitTool(first)
			cancel()
			rejected := reply(promptRPC("Reply word aftercancel. No tools."))
			if rejected["error"].(obj)["code"] != json.Number("-32603") {
				panic("expected cancelling refusal")
			}
			reply(first)
		case "permission":
			first := promptRPC("No memory or MCP. Use run_command to run `echo hi`.")
			r.until(func(m obj) bool { return m["method"] == "session/request_permission" })
			rejected := reply(promptRPC("Actually reply hello instead."))
			if rejected["error"].(obj)["code"] != json.Number("-32603") {
				panic("expected permission refusal")
			}
			cancel()
			reply(first)
		default:
			if resume {
				r.call(uuid.NewString(), "session/prompt", input(follow))
				break
			}
			first, next := "only run echo hello in this empty directory and reply ok. no memory, file reads or other tools.", follow
			if events {
				first, next = "No memory or MCP. This is a tool test. First call grep_search to search the current directory for needle, then read_file on sample.txt, then run_command for `wc -l sample.txt`. Make these three distinct tool calls even if redundant. Reply ok.", "No memory or MCP. Use run_command with WaitMsBeforeAsync 30000. "+interrupt
			}
			r.call(uuid.NewString(), "session/prompt", input(first))
			second := promptRPC(next)
			if events {
				waitTool(second)
			}
			cancel()
			reply(second)
		}
		r.call(uuid.NewString(), "session/close", obj{"sessionId": native})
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
			field := "uuid"
			if in["method"] == "session/prompt" || in["method"] == "session/close" {
				field = "id"
			}
			if id, ok := in[field].(string); ok {
				name := fmt.Sprintf("user%d", len(r.names))
				if in["method"] == "session/close" {
					name = "close"
				}
				r.names[id] = "$var:" + name
				in[field] = "$capture:" + name
			}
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
	scenario := flag.String("scenario", "", "turn_events, input_dispatch or empty for the default recordings")
	flag.Parse()
	if *scenario != "" && *scenario != "turn_events" && *scenario != "input_dispatch" {
		panic("unknown scenario")
	}
	providers := flag.Args()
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
		if *scenario != "" {
			cases := []string{*scenario}
			if *scenario == "input_dispatch" {
				cases = map[string][]string{"codex": {"stale_steer"}, "claude": {"interrupt"}, "agy": {"steer", "edge", "permission"}}[provider]
			}
			for _, name := range cases {
				r.session("", name)
				r.save(name)
			}
			continue
		}
		r.probe()
		native := r.session("", "")
		r.save("session_full")
		r.session(native, "")
		r.save("resume")
	}
}
