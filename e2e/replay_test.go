package e2e

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
)

type object = map[string]any

func TestMain(m *testing.M) {
	switch filepath.Base(os.Args[0]) {
	case "skid-replay", "codex", "claude", "agy":
		home := filepath.Dir(os.Args[0])
		defer func() {
			if failure := recover(); failure != nil {
				_ = os.WriteFile(filepath.Join(home, "replay.err"), fmt.Appendln(nil, failure), 0600)
				os.Exit(1)
			}
		}()
		runReplay(home, os.Args[1:])
	default:
		os.Exit(m.Run())
	}
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}

func scanner(r io.Reader) *bufio.Scanner {
	s := bufio.NewScanner(r)
	s.Buffer(nil, 32<<20)
	return s
}

func decode(line []byte) object {
	d := json.NewDecoder(bytes.NewReader(line))
	d.UseNumber()
	var m object
	must(d.Decode(&m))
	if d.Decode(new(any)) != io.EOF {
		panic("trailing JSON")
	}
	return m
}

func transcript(path string) []object {
	data, err := os.ReadFile(path)
	must(err)
	var steps []object
	s := scanner(bytes.NewReader(data))
	for s.Scan() {
		steps = append(steps, decode(s.Bytes()))
	}
	must(s.Err())
	return steps
}

func expand(v, actual any, vars object) any {
	switch x := v.(type) {
	case object:
		// Recorded Claude accounts redact the plan. Restore a public example in memory only.
		if plan, redacted := x["subscriptionType"]; redacted && plan == nil && x["apiProvider"] == "firstParty" {
			x["subscriptionType"] = "Claude Pro"
		}
		m, _ := actual.(object)
		for k, a := range x {
			x[k] = expand(a, m[k], vars)
		}
	case []any:
		a, _ := actual.([]any)
		for i, elem := range x {
			var got any
			if i < len(a) {
				got = a[i]
			}
			x[i] = expand(elem, got, vars)
		}
	case string:
		// Restore absolute paths under the recorder's sanitized working directory.
		if suffix, ok := strings.CutPrefix(x, "/workspace/"); ok {
			return vars["CWD"].(string) + "/" + suffix
		}
		token, key, _ := strings.Cut(x, ":")
		switch token {
		case "$capture":
			vars[key] = actual
			return actual
		case "$var":
			value, ok := vars[key]
			if !ok {
				panic("unbound " + key)
			}
			return value
		case "$suffix":
			if s, ok := actual.(string); ok && strings.HasSuffix(s, key) {
				return s
			}
			panic("expected suffix " + key)
		}
	}
	return v
}

// Match v8 traffic against the original recordings. Keep the captured
// output, including late replies to commands no longer sent.
func playback(cfg replayConfig, path string, vars object) []object {
	steps := transcript(path)
	vendor, name := steps[0]["provider"], steps[0]["scenario"]
	if name == "stale_steer" {
		// This probe predates notification filtering. Match the current handshake from models.
		recorded := transcript(cfg.Models)[1]["in"].(object)["params"].(object)["capabilities"]
		steps[1]["in"].(object)["params"].(object)["capabilities"] = recorded
	}
	if path == cfg.Models && vendor == "codex" {
		var count int
		for _, step := range steps {
			if m, _ := step["in"].(object); m["method"] == "model/list" {
				count++
			}
		}
		if count > 0 {
			q := transcript(cfg.Quota)
			pair := q[len(q)-2:]
			if pair[0]["in"].(object)["method"] != "account/rateLimits/read" {
				panic("missing quota request")
			}
			for _, key := range []string{"in", "out"} {
				for _, step := range pair {
					if m, ok := step[key].(object); ok {
						m["id"] = fmt.Sprint(3 + count)
					}
				}
			}
			steps = append(steps, pair...)
		}
	}
	// v8 serializes prompts. Move the successor to just after completion.
	if vendor == "agy" && name == "edge" {
		for _, n := range []int{16, 18} {
			steps[n], steps[n+1] = steps[n+1], steps[n]
		}
	}
	if vendor == "agy" && name == "steer" {
		for _, n := range []int{14, 25} {
			steps[n], steps[n+1] = steps[n+1], steps[n]
		}
	}
	if vendor == "claude" && name == "interrupt" {
		steps[25], steps[26], steps[27], steps[28], steps[29] = steps[26], steps[28], steps[29], steps[25], steps[27]
	}
	if strings.HasSuffix(path, "/fault_deferred_config_and_partial_switch.jsonl") {
		// The initial low setting now requires a first prompt. Reuse the
		// recorded end_turn exchange before exercising the rejected switches.
		steps = append(steps[:10:10], append([]object{decodeJSONCopy(steps[20]), decodeJSONCopy(steps[30])}, steps[10:]...)...)
		steps[11]["out"].(object)["id"] = "$var:prompt1"
	}
	var out []object
	ids := map[any]string{}
	n := 0
	for _, step := range steps {
		in, _ := step["in"].(object)
		reply, _ := step["out"].(object)
		if vendor == "agy" && (name == "permission" && in["id"] == "$capture:p2" || name == "edge" && in["id"] == "$capture:p5") {
			vars[strings.TrimPrefix(in["id"].(string), "$capture:")] = "retired"
			out = append(out, object{"wait": "busy"})
			continue
		}
		if vendor == "codex" && in["id"] != nil && in["method"] != nil {
			if in["method"] == "turn/steer" {
				ids[in["id"]] = "retired-" + fmt.Sprint(in["id"])
				if name == "turn_events" {
					out = append(out, object{"wait": "busy"})
				}
				continue
			}
			n++
			ids[in["id"]] = fmt.Sprint(n)
			in["id"] = fmt.Sprint(n)
		}
		if id, ok := ids[reply["id"]]; ok && reply["method"] == nil {
			reply["id"] = id
		}
		if id, _ := in["uuid"].(string); vendor == "claude" && (id == "$capture:user20" || id == "$capture:id-33" || id == "$capture:steer") {
			vars[strings.TrimPrefix(id, "$capture:")] = "retired"
			out = append(out, object{"wait": "busy"})
			continue
		}
		out = append(out, step)
		if name == "interactions" && reply != nil {
			b, err := json.Marshal(reply)
			must(err)
			for _, word := range []string{"hmm", "ok"} {
				if (bytes.Contains(b, []byte("delta")) || bytes.Contains(b, []byte("Delta")) || bytes.Contains(b, []byte("_chunk"))) && bytes.Contains(b, []byte(fmt.Sprintf("%q", word))) {
					out = append(out, object{"wait": word})
				}
			}
		}
	}
	return out
}
func decodeJSONCopy(v object) object {
	b, err := json.Marshal(v)
	must(err)
	return decode(b)
}

func runReplay(home string, args []string) {
	// Observe a closed stdin even when TERM arrives in the same driver call.
	probe := os.Getenv("SKID_SESSION_ID") == ""
	signal.Ignore(syscall.SIGTERM)
	if args[0] == "descendant_lock" {
		time.Sleep(30 * time.Second)
		return
	}
	data, err := os.ReadFile(filepath.Join(home, "replay.json"))
	must(err)
	var cfg replayConfig
	must(json.Unmarshal(data, &cfg))
	cwd, err := os.Getwd()
	must(err)
	cwd, err = filepath.EvalSymlinks(cwd)
	must(err)
	env := map[string]string{}
	for _, key := range strings.Fields(scrubbed + " CODEX_HOME CLAUDE_CONFIG_DIR HOME CLAUDECODE STRIPE_API_KEY SKID_SESSION_ID SKID_HUB_URL AGY_CLI_DISABLE_AUTO_UPDATE BROWSER") {
		if v, ok := os.LookupEnv(key); ok {
			env[key] = v
		}
	}
	f, err := os.OpenFile(filepath.Join(home, "spawns.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	must(err)
	must(json.NewEncoder(f).Encode(spawn{args, cwd, env}))
	must(f.Close())
	vars := object{"CWD": cwd}
	for _, arg := range args {
		if name, value, _ := strings.Cut(arg, "="); name == "--session-id" || name == "--resume" {
			vars["NATIVE_ID"] = value
		}
	}
	claimSlot := func(prefix string) (string, string, int) {
		for i := 0; ; i++ {
			name := filepath.Join(home, fmt.Sprintf("%sclaim-%d", prefix, i))
			f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if errors.Is(err, os.ErrExist) {
				continue
			}
			must(err)
			must(f.Close())
			return name, fmt.Sprintf("%sdone-%d", prefix, i), i
		}
	}
	var path, claimFile, marker string
	if !probe {
		var i int
		claimFile, marker, i = claimSlot("")
		path = cfg.Sessions[min(i, len(cfg.Sessions)-1)]
		switch cfg.FaultMode {
		case "descendant_lock":
			descendantLock(home)
		case "pipe_pressure":
			vars["image"] = base64.StdEncoding.EncodeToString(make([]byte, 256<<10))
			vars["padding"] = strings.Repeat("x", 256<<10)
		}
	} else {
		claimFile, marker, _ = claimSlot("probe-")
		path = cfg.Models
		if filepath.Base(path) == "fault_delayed_signout.jsonl" {
			if _, err := os.Stat(filepath.Join(home, "signout")); errors.Is(err, os.ErrNotExist) {
				path = filepath.Join(filepath.Dir(path), "models.jsonl")
			}
		}
		if args[0] == "usage" {
			path = cfg.Quota
		}
		must(os.WriteFile(claimFile, []byte(path), 0600))
	}
	done := func() { must(os.WriteFile(filepath.Join(home, marker), nil, 0600)) }
	steps := playback(cfg, path, vars)
	ignore := steps[0]["ignore_term"] == true
	input := scanner(os.Stdin)
	for steps = steps[1:]; len(steps) > 0; steps = steps[1:] {
		step := steps[0]
		switch {
		case step["in"] != nil:
			want := step["in"].(object)
			if !probe && cfg.FaultMode == "pipe_pressure" {
				response, _ := want["response"].(object)
				if want["method"] == "session/prompt" && want["params"].(object)["prompt"].([]any)[0].(object)["type"] == "image" || response["request_id"] == "question" {
					input = pipePressure(args[0] == "acp")
				}
			}
			if want["method"] == "session/cancel" {
				must(os.WriteFile(filepath.Join(home, "preopening"), nil, 0600))
			}
			if !input.Scan() {
				must(input.Err())
				// v8 closes ACP by closing stdin.
				if args[0] == "acp" && want["method"] == "session/close" && len(steps) == 2 && steps[1]["out"] != nil {
					done()
					return
				}
				panic(fmt.Sprintf("%s: unconsumed %v", path, want))
			}
			got := decode(input.Bytes())
			if want["method"] == "session/close" {
				panic("obsolete ACP close RPC")
			}
			// The recordings predate per-run MCP injection. Match the entire
			// launch request, including this worker's executable and parent.
			switch want["method"] {
			case "thread/start", "thread/resume", "session/new", "session/resume":
				binary, err := os.Readlink(os.Args[0])
				must(err)
				skid := object{"command": binary, "args": []any{"mcp", "-hub", env["SKID_HUB_URL"], "-parent", env["SKID_SESSION_ID"]}}
				params := want["params"].(object)
				if args[0] == "app-server" {
					skid["tool_timeout_sec"] = json.Number("600")
					params["config"] = object{"mcp_servers": object{"skid": skid}}
				} else {
					skid["name"], skid["env"] = "skid", []any{}
					params["mcpServers"] = []any{skid}
				}
			}
			if !reflect.DeepEqual(got, expand(want, got, vars)) {
				panic(fmt.Sprintf("%s: got %v want %v", path, got, want))
			}
		case step["out_raw"] != nil:
			_, err = io.WriteString(os.Stdout, step["out_raw"].(string))
		case step["err_raw"] != nil:
			_, err = io.WriteString(os.Stderr, step["err_raw"].(string))
		case step["wait"] != nil:
			file := filepath.Join(home, step["wait"].(string))
			for _, err = os.Stat(file); errors.Is(err, os.ErrNotExist); _, err = os.Stat(file) {
				time.Sleep(5 * time.Millisecond)
			}
		case step["exit"] != nil:
			n, e := step["exit"].(json.Number).Int64()
			must(e)
			done()
			os.Exit(int(n))
		default:
			err = json.NewEncoder(os.Stdout).Encode(expand(step["out"], nil, vars))
		}
		must(err)
	}
	if ignore {
		for {
			time.Sleep(time.Hour)
		}
	}
	if input.Scan() {
		panic("unexpected frame: " + input.Text())
	}
	must(input.Err())
	done()
}

func pipePressure(agy bool) *bufio.Scanner {
	var first [1]byte
	_, err := io.ReadFull(os.Stdin, first[:])
	must(err)
	if agy {
		fmt.Println(`{"jsonrpc":"2.0","id":"extension","method":"future/extension"}`)
	}
	// Dispatch one complete frame while the writer still owns stdin.
	for range 2 {
		must(json.NewEncoder(os.Stdout).Encode(object{"type": "future_extension", "padding": strings.Repeat("x", 256<<10)}))
	}
	return scanner(io.MultiReader(bytes.NewReader(first[:]), os.Stdin))
}

func descendantLock(home string) {
	f, err := os.Create(filepath.Join(home, "descendant.lock"))
	must(err)
	must(syscall.Flock(int(f.Fd()), syscall.LOCK_EX))
	child := exec.Command(os.Args[0], "descendant_lock")
	child.ExtraFiles = []*os.File{f}
	must(child.Start())
	must(f.Close())
}
