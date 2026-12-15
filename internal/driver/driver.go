// Package driver translates stock provider stdio protocols into session events.
package driver

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"

	"github.com/google/uuid"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
)

type Profile struct {
	Key, Label, Home, Binary string
	Provider                 pb.Provider
}

type StartConfig struct {
	SessionID, CWD, Model, Effort, NativeID string
	Incarnation, BaseWorkerSeq              int64
	Profile                                 Profile
	Worktree                                bool
	OnStart                                 func(int) error
}

type StagedAttachment struct {
	MimeType, HostPath string
	Data               []byte
}

type TurnInput struct {
	Text, Model, Effort string
	Attachments         []StagedAttachment
}

// NextEvents waits for an ordered batch. A nil batch signals end of stream.
type RunHandle interface {
	NextEvents() []*pb.SessionEvent
	Done() <-chan struct{}
	SendTurn(context.Context, TurnInput) (string, error)
	Cancel(context.Context, string) error
	Answer(context.Context, string, *pb.InteractionAnswer) error
	Close(context.Context) error
}

func (p Profile) Validate() error {
	if p.Provider < pb.Provider_PROVIDER_CODEX || p.Provider > pb.Provider_PROVIDER_AGY {
		return &RefusalError{pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, fmt.Sprintf("unknown provider %d", p.Provider)}
	}
	return nil
}

func implementation[T any](b pb.Provider, codex, claude, agy T) T {
	return [...]T{pb.Provider_PROVIDER_CODEX: codex, pb.Provider_PROVIDER_CLAUDE: claude, pb.Provider_PROVIDER_AGY: agy}[b]
}

func homeEnv(provider pb.Provider) string {
	return implementation(provider, "CODEX_HOME", "CLAUDE_CONFIG_DIR", "HOME")
}

// ResolveHome uses the validated provider's environment unless configured explicitly.
func ResolveHome(provider pb.Provider, configured string) (string, error) {
	home := cmp.Or(configured, os.Getenv(homeEnv(provider)))
	if home == "" {
		base, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		home = filepath.Join(base, implementation(provider, ".codex", ".claude", ""))
	}
	return filepath.Abs(home)
}

type RefusalError struct {
	Code    pb.RefusalCode
	Message string
}

func (e *RefusalError) Error() string { return e.Message }

// ErrorCode classifies a driver failure for events and command receipts.
func ErrorCode(err error) pb.RefusalCode {
	if e, ok := errors.AsType[*RefusalError](err); ok {
		return e.Code
	}
	return pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR
}

func Open(ctx context.Context, c StartConfig) (RunHandle, error) { return spawn(ctx, c, true) }

func (p Profile) probeConfig() StartConfig { return StartConfig{Profile: p, CWD: os.TempDir()} }

func withProbe[T any](read func(context.Context, *run) (T, error)) func(context.Context, Profile) (T, error) {
	return func(ctx context.Context, p Profile) (data T, err error) {
		handle, err := spawn(ctx, p.probeConfig(), false)
		if err != nil {
			return data, err
		}
		r := handle.(*run)
		defer r.stop()
		return read(ctx, r)
	}
}

func addEffort(m *pb.ModelInfo, effort string) {
	if effort != "" && !slices.Contains(m.Efforts, effort) {
		m.Efforts = append(m.Efforts, effort)
	}
}

// ListModels discovers a profile's advertised choices without opening a conversation.
func ListModels(ctx context.Context, p Profile) ([]*pb.ModelInfo, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	models, err := implementation(p.Provider, withProbe(codexModels), withProbe(claudeModels), agyModels)(ctx, p)
	if err == nil && len(models) == 0 {
		return nil, errors.New("provider returned no models")
	}
	return models, err
}

func (r *run) SendTurn(ctx context.Context, m TurnInput) (string, error) {
	b := r.Profile.Provider
	r.promptMu.Lock()
	defer r.promptMu.Unlock()
	r.mu.Lock()
	active, model, effort := r.active, r.Model, r.Effort
	r.mu.Unlock()
	if b != pb.Provider_PROVIDER_CLAUDE && active != "" && ((m.Model != "" && m.Model != model) || (m.Effort != "" && m.Effort != effort)) {
		name := implementation(b, "codex", "claude", "agy")
		return "", &RefusalError{pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "cannot change model or effort during an active " + name + " turn"}
	}
	return implementation(b, codexSend, claudeSend, agySend)(ctx, r, m, inputBlocks(m, b), active)
}

func (r *run) Cancel(ctx context.Context, id string) error {
	r.promptMu.Lock()
	defer r.promptMu.Unlock()
	r.mu.Lock()
	active := r.active
	r.mu.Unlock()
	switch r.Profile.Provider {
	case pb.Provider_PROVIDER_CODEX:
		if id = cmp.Or(id, active); id == "" {
			return &RefusalError{pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "no turn to interrupt"}
		}
		_, err := r.call(ctx, "turn/interrupt", object{"threadId": r.NativeID, "turnId": id}, nil)
		return err
	case pb.Provider_PROVIDER_CLAUDE:
		return r.writeFrame(ctx, claudeControl(strconv.FormatUint(r.counter.Add(1), 10), "interrupt", object{}))
	default: // agy
		if id != "" && active != id {
			return &RefusalError{pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "agy turn is no longer active"}
		}
		return r.writeFrame(ctx, object{"jsonrpc": "2.0", "method": "session/cancel", "params": object{"sessionId": r.NativeID}})
	}
}

func (r *run) Close(ctx context.Context) error {
	if r.Profile.Provider == pb.Provider_PROVIDER_AGY {
		r.closing.Store(true)
		closeCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
		_, _ = r.call(closeCtx, "session/close", object{"sessionId": r.NativeID}, nil)
		cancel()
	}
	r.stop()
	return nil
}

func command(ctx context.Context, c StartConfig, args ...string) *exec.Cmd {
	b := c.Profile.Provider
	cmd := exec.CommandContext(ctx, cmp.Or(c.Profile.Binary, implementation(b, "codex", "claude", "agy")), args...)
	cmd.Dir = c.CWD
	unset := strings.Fields("SKID_SESSION_ID SKID_SESSION_TOKEN OPENAI_API_KEY CODEX_API_KEY ANTHROPIC_API_KEY " +
		"ANTHROPIC_AUTH_TOKEN ANTHROPIC_FOUNDRY_API_KEY GEMINI_API_KEY GOOGLE_API_KEY " + implementation(b, "", "CLAUDECODE", ""))
	cmd.Env = slices.DeleteFunc(cmd.Environ(), func(s string) bool { key, _, _ := strings.Cut(s, "="); return slices.Contains(unset, key) })
	if b == pb.Provider_PROVIDER_AGY {
		cmd.Env = append(cmd.Env, "AGY_CLI_DISABLE_AUTO_UPDATE=true", "BROWSER=/usr/bin/false")
	}
	for key, value := range map[string]string{homeEnv(b): c.Profile.Home, "SKID_SESSION_ID": c.SessionID} {
		if value != "" {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 250 * time.Millisecond
	return cmd
}

type object = map[string]any

func obj(v any) object            { m, _ := v.(map[string]any); return m }
func arr(v any) []any             { a, _ := v.([]any); return a }
func str(v any) string            { s, _ := v.(string); return s }
func num(v any) float64           { f, _ := strconv.ParseFloat(fmt.Sprint(v), 64); return f }
func jsonText(v any) string       { b, _ := json.Marshal(v); return string(b) }
func truncate16K(s string) string { return strings.ToValidUTF8(s[:min(len(s), 16<<10)], "") }

// ReadRegular rejects non-regular files and files larger than maxBytes.
func ReadRegular(path string, maxBytes int64, tooLarge string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if int64(len(data)) > maxBytes {
		return nil, errors.New(tooLarge)
	}
	return data, err
}

func inputBlocks(msg TurnInput, provider pb.Provider) []object {
	var blocks []object
	if msg.Text != "" || len(msg.Attachments) == 0 {
		blocks = append(blocks, object{"type": "text", "text": msg.Text})
	}
	for _, a := range msg.Attachments {
		block := object{"type": "text", "text": "[attached file: " + a.HostPath + "]"}
		image := slices.Contains([]string{"image/png", "image/jpeg", "image/gif", "image/webp"}, a.MimeType)
		switch {
		case image && provider == pb.Provider_PROVIDER_CODEX:
			block = object{"type": "localImage", "path": a.HostPath}
		case image && len(a.Data) <= 4<<20:
			data := base64.StdEncoding.EncodeToString(a.Data)
			block = object{"type": "image", "mimeType": a.MimeType, "data": data}
			if provider == pb.Provider_PROVIDER_CLAUDE {
				block = object{"type": "image", "source": object{"type": "base64", "media_type": a.MimeType, "data": data}}
			}
		}
		blocks = append(blocks, block)
	}
	return blocks
}

type answerFunc func(*pb.InteractionAnswer) (object, error)

type run struct {
	StartConfig
	// promptMu orders prompt writes, cancellation and advancement independently of scan.
	promptMu sync.Mutex
	work     sync.WaitGroup
	queue    []agyPrompt
	options  map[string]*agyOption
	closing  atomic.Bool
	text     strings.Builder
	role     pb.MessageRole
	item     string

	tools      map[string][2]string
	queued     []string // pb.Provider_PROVIDER_CLAUDE user UUIDs awaiting a model turn.
	lastText   string
	desync     bool
	done, read chan struct{}
	life       context.Context
	halt       context.CancelFunc

	counter atomic.Uint64
	stdin   *json.Encoder
	writes  chan struct{}
	calls   sync.Map // request id to reply handler
	// mu orders notifications, asynchronous replies, answers and their events.
	mu                    sync.Mutex
	active, lastCompleted string
	opening               bool
	earlyTitle            *string
	pending               map[string]answerFunc
	seq                   int64
	events                chan []*pb.SessionEvent
}

func spawn(ctx context.Context, c StartConfig, session bool) (RunHandle, error) {
	b := c.Profile.Provider
	if err := cmp.Or(ctx.Err(), c.Profile.Validate()); err != nil {
		return nil, err
	}
	var argv []string
	switch b {
	case pb.Provider_PROVIDER_CODEX:
		argv = []string{"app-server", "--listen", "stdio://"}
	case pb.Provider_PROVIDER_CLAUDE:
		argv = strings.Fields("--print --input-format stream-json --output-format stream-json --verbose")
		if !session {
			argv = append(argv, "--no-session-persistence")
			break
		}
		identityFlag := "--resume=" + c.NativeID
		if c.NativeID == "" {
			c.NativeID = uuid.NewString()
			identityFlag = "--session-id=" + c.NativeID
		}
		argv = append(argv, "--include-partial-messages", "--replay-user-messages", "--permission-mode", "bypassPermissions",
			"--allow-dangerously-skip-permissions", "--permission-prompt-tool", "stdio", identityFlag)
		for _, opt := range [][2]string{{"--model", c.Model}, {"--effort", c.Effort}} {
			if opt[1] != "" {
				argv = append(argv, opt[0], opt[1])
			}
		}
	default: // agy
		argv = strings.Fields("acp --stdio --dangerously-skip-permissions --include-default-customizations=false")
		if c.Profile.Home != "" {
			argv = append(argv, "--gemini-dir", filepath.Join(c.Profile.Home, ".gemini"), "--app-data-dir", "antigravity-cli")
		}
	}
	life, halt := context.WithCancel(context.Background())
	cmd := command(life, c, argv...)
	r := &run{StartConfig: c, seq: c.BaseWorkerSeq, opening: true, life: life, halt: halt, done: make(chan struct{}), read: make(chan struct{}),
		events: make(chan []*pb.SessionEvent, 1), writes: make(chan struct{}, 1), pending: make(map[string]answerFunc), tools: make(map[string][2]string)}
	out, feed := io.Pipe()
	cmd.Stdout = feed
	if b == pb.Provider_PROVIDER_AGY {
		var cancel context.CancelCauseFunc
		ctx, cancel = context.WithCancelCause(ctx)
		defer cancel(nil)
		cmd.Stdout = io.MultiWriter(&loginSniffer{ctx, cancel, "\n"}, feed)
		cmd.Stderr = &loginSniffer{ctx, cancel, "\n"}
		r.Model, r.Effort = "", "" // ACP advertises which settings are already in effect.
		r.options = map[string]*agyOption{
			"model":         {applied: &r.Model, configReady: make(chan struct{})},
			"thought_level": {applied: &r.Effort, configReady: make(chan struct{})},
		}
	}
	in, err := cmd.StdinPipe()
	if err == nil {
		cmd.Cancel = func() error { _ = in.Close(); return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
		err = cmd.Start()
	}
	if err == nil && c.OnStart != nil {
		if err = c.OnStart(cmd.Process.Pid); err != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = out.Close()
			_ = feed.Close()
			_ = cmd.Wait()
		}
	}
	if err != nil {
		halt()
		return nil, &RefusalError{pb.RefusalCode_REFUSAL_CODE_SPAWN_FAILED, err.Error()}
	}
	pid := cmd.Process.Pid
	r.stdin = json.NewEncoder(in)
	if c.Worktree {
		r.emit(&pb.SessionEvent{Payload: &pb.SessionEvent_WorktreeBound{WorktreeBound: &pb.WorktreeBoundEvent{WorktreePath: c.CWD}}})
	}

	go func() { r.scan(out); _ = out.Close(); close(r.read) }()
	go func() {
		_ = cmd.Wait()
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_ = feed.Close()
		halt()
		<-r.read
		// Join any prompt being submitted before waiting on its reply worker.
		r.promptMu.Lock()
		r.promptMu.Unlock()
		r.work.Wait()
		r.mu.Lock()
		clear(r.pending)
		state := cmd.ProcessState
		reason := fmt.Sprintf("exit %d", state.ExitCode())
		if status := state.Sys().(syscall.WaitStatus); status.Signaled() {
			reason = fmt.Sprintf("signal %s", status.Signal())
		}
		r.emit(&pb.SessionEvent{Payload: &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{Ok: state.Success(), Reason: reason}}})
		close(r.events)
		close(r.done)
		r.mu.Unlock()
	}()
	switch b {
	case pb.Provider_PROVIDER_AGY:
		caps := object{"elicitation": object{"form": object{}}}
		_, err = r.call(ctx, "initialize", object{"protocolVersion": 1, "clientCapabilities": caps}, nil)
	case pb.Provider_PROVIDER_CODEX:
		optOut := []string{"turn/diff/updated", "item/fileChange/outputDelta", "item/fileChange/patchUpdated"}
		init := object{"clientInfo": object{"name": "skid", "version": "1"}, "capabilities": object{"experimentalApi": true, "optOutNotificationMethods": optOut}}
		if _, err = r.call(ctx, "initialize", init, nil); err == nil {
			err = r.writeFrame(ctx, object{"method": "initialized"})
		}
		if err == nil && !session {
			var login object
			if login, err = r.call(ctx, "account/read", object{"refreshToken": false}, nil); err == nil && login["account"] == nil {
				err = &RefusalError{pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED, "codex requires sign-in"}
			}
		}
	}
	if err == nil && session {
		err = implementation(b, codexOpen, claudeOpen, agyOpen)(ctx, r, c)
	}
	if err = cmp.Or(context.Cause(ctx), err); err != nil {
		r.stop()
		return nil, err
	}
	return r, nil
}

func (r *run) stop()                          { r.halt(); <-r.done }
func (r *run) Done() <-chan struct{}          { return r.done }
func (r *run) NextEvents() []*pb.SessionEvent { return <-r.events }

func (r *run) emit(e *pb.SessionEvent) {
	if !e.GetMessage().GetPartial() {
		r.seq++
		e.WorkerSeq = r.seq
	}
	e.SessionId, e.Incarnation, e.TsUnixMs = r.SessionID, r.Incarnation, time.Now().UnixMilli()
	// The slot holds every event since the last read. Producers own mu, so
	// taking its contents guarantees space to put the extended batch back.
	var batch []*pb.SessionEvent
	select {
	case batch = <-r.events:
	default:
	}
	r.events <- append(batch, e)
}

func (r *run) bind(id string) error {
	if id == "" || (r.NativeID != "" && r.NativeID != id) || (r.Profile.Provider == pb.Provider_PROVIDER_AGY && filepath.Base(id) != id) {
		return fmt.Errorf("invalid native session id %q", id)
	}
	r.NativeID = id
	r.emit(&pb.SessionEvent{Payload: &pb.SessionEvent_NativeIdBound{NativeIdBound: &pb.NativeIdBoundEvent{NativeId: id}}})
	return nil
}

func (r *run) turn(id string, started bool) {
	if started {
		r.active = id
	} else {
		r.lastCompleted = id
		if r.active == id {
			r.active = ""
		}
	}
	r.emit(&pb.SessionEvent{TurnId: id, Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{Started: started}}})
}

func (r *run) message(turn, item, text string, role pb.MessageRole, partial bool) {
	r.emit(&pb.SessionEvent{TurnId: turn, ItemId: item, Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Text: text, Role: role, Partial: partial}}})
}

func (r *run) tool(turn, item, name, summary string, detail any, status pb.ToolCallStatus) {
	event := &pb.ToolCallEvent{ToolName: name, Summary: summary, DetailJson: truncate16K(jsonText(detail)), Status: status}
	r.emit(&pb.SessionEvent{TurnId: turn, ItemId: item, Payload: &pb.SessionEvent_ToolCall{ToolCall: event}})
}

func (r *run) fail(err error) {
	r.emit(&pb.SessionEvent{TurnId: r.active, Payload: &pb.SessionEvent_Error{Error: &pb.ErrorEvent{Code: ErrorCode(err), Message: err.Error()}}})
}

func (r *run) writeFrame(ctx context.Context, frame object, prepare ...func() (object, error)) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-r.life.Done():
		return &RefusalError{pb.RefusalCode_REFUSAL_CODE_SESSION_CLOSING, "session is closing"}
	case r.writes <- struct{}{}:
	}
	defer func() { <-r.writes }()
	err := ctx.Err()
	if err == nil && len(prepare) > 0 {
		frame, err = prepare[0]()
	}
	if err != nil {
		return err
	}
	// Cancellation can truncate a frame. Stop the process before reusing its stdin.
	stop := context.AfterFunc(ctx, r.halt)
	err = r.stdin.Encode(frame)
	stop()
	if err != nil {
		r.halt()
	}
	return err
}

func (r *run) reply(frame object) { go func() { _ = r.writeFrame(r.life, frame) }() }

// written is used by session/prompt, whose write and reply have different lifetimes.
func (r *run) call(ctx context.Context, method string, params object, written chan<- error, after ...func(object) error) (object, error) {
	id := strconv.FormatUint(r.counter.Add(1), 10)
	frame := object{"jsonrpc": "2.0", "id": id, "method": method, "params": params}
	if r.Profile.Provider == pb.Provider_PROVIDER_CLAUDE {
		frame = claudeControl(id, method, params)
	}
	ready, fault := make(chan struct{}), error(io.EOF)
	var result object
	r.calls.Store(id, func(m object, err error) {
		result, fault = m, err
		if err == nil && len(after) > 0 {
			fault = after[0](m)
		}
		close(ready)
	})
	defer r.calls.Delete(id)
	err := r.writeFrame(ctx, frame)
	if written != nil {
		written <- err
		ctx = context.WithoutCancel(ctx)
	}
	if err != nil {
		return nil, err
	}
	select {
	case <-ready:
	case <-r.read:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return result, fault
}

func (r *run) scan(out io.Reader) {
	s := bufio.NewScanner(out)
	s.Buffer(make([]byte, 64<<10), 32<<20) // replayed image inputs can exceed the initial buffer
	var err error
	for s.Scan() {
		line := bytes.TrimSpace(s.Bytes())
		if !bytes.HasPrefix(line, []byte("{")) {
			continue
		}
		var m object
		d := json.NewDecoder(bytes.NewReader(line))
		d.UseNumber()
		if err = d.Decode(&m); err != nil {
			break
		}
		r.dispatch(m)
	}
	if err := errors.Join(err, s.Err()); err != nil {
		r.mu.Lock()
		r.fail(err)
		r.mu.Unlock()
		r.halt()
	}
}

func (r *run) dispatch(m object) {
	r.mu.Lock()
	defer r.mu.Unlock()
	id, body, fault := m["id"], obj(m["result"]), m["error"]
	if m["type"] == "control_response" {
		res := obj(m["response"])
		id, body = res["request_id"], obj(res["response"])
		if res["subtype"] == "error" {
			fault = res["error"]
		}
	} else if id == nil || m["method"] != nil {
		implementation(r.Profile.Provider, codexFrame, claudeFrame, agyFrame)(r, m)
		return
	}
	if cb, ok := r.calls.LoadAndDelete(fmt.Sprint(id)); ok {
		var err error
		if fault != nil {
			code := pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR
			if r.Profile.Provider == pb.Provider_PROVIDER_AGY && num(obj(fault)["code"]) == -32000 {
				code = pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED
			}
			err = &RefusalError{code, jsonText(fault)}
		}
		cb.(func(object, error))(body, err)
	}
}

func (r *run) unsupported(m object) {
	if m["id"] != nil {
		r.reply(object{"jsonrpc": "2.0", "id": m["id"], "error": object{"code": -32601, "message": "unsupported method: " + str(m["method"])}})
	}
}

func (r *run) requestKey(id any) string {
	return fmt.Sprintf("%d:%s", r.Incarnation, jsonText(id))
}

func (r *run) ask(id any, i *pb.Interaction, cancel object, encode answerFunc) {
	key := r.requestKey(id)
	i.ProviderRequestId, i.SessionId, i.CreatedAtUnixMs = key, r.SessionID, time.Now().UnixMilli()
	r.pending[key] = func(a *pb.InteractionAnswer) (object, error) {
		response := cancel
		if !a.GetCancel() {
			var err error
			if response, err = encode(a); err != nil {
				return nil, &RefusalError{pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, err.Error()}
			}
		}
		delete(r.pending, key)
		if r.Profile.Provider == pb.Provider_PROVIDER_CLAUDE {
			return object{"type": "control_response", "response": object{"subtype": "success", "request_id": id, "response": response}}, nil
		}
		return object{"jsonrpc": "2.0", "id": id, "result": response}, nil
	}
	r.emit(&pb.SessionEvent{TurnId: r.active, Payload: &pb.SessionEvent_InteractionOpened{InteractionOpened: i}})
}

func (r *run) resolved(raw any, d pb.InteractionDisposition) {
	id := r.requestKey(raw)
	if r.pending[id] == nil {
		return
	}
	delete(r.pending, id)
	e := &pb.InteractionResolvedEvent{ProviderRequestId: id, Disposition: d}
	r.emit(&pb.SessionEvent{TurnId: r.active, Payload: &pb.SessionEvent_InteractionResolved{InteractionResolved: e}})
}

func (r *run) Answer(ctx context.Context, id string, a *pb.InteractionAnswer) error {
	// Claim the request only when its reply owns stdin. A provider may announce
	// resolution as soon as it reads the reply, before the write itself returns.
	return r.writeFrame(ctx, nil, func() (object, error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if respond := r.pending[id]; respond != nil {
			return respond(a)
		}
		return nil, &RefusalError{pb.RefusalCode_REFUSAL_CODE_INTERACTION_NOT_PENDING, "interaction is no longer pending"}
	})
}

type permissionChoice struct {
	id, label, kind string
	reply           object
}

func (r *run) permission(id any, p *pb.PermissionPrompt, choices []permissionChoice, cancel object) {
	p.RawInputJson = truncate16K(p.RawInputJson)
	permissionLabels := map[pb.PermissionOptionKind]string{
		pb.PermissionOptionKind_PERMISSION_OPTION_KIND_ALLOW_ONCE: "allow once", pb.PermissionOptionKind_PERMISSION_OPTION_KIND_ALLOW_ALWAYS: "always allow",
		pb.PermissionOptionKind_PERMISSION_OPTION_KIND_REJECT_ONCE: "deny once", pb.PermissionOptionKind_PERMISSION_OPTION_KIND_REJECT_ALWAYS: "always deny",
	}
	for _, c := range choices {
		raw := pb.PermissionOptionKind(pb.PermissionOptionKind_value["PERMISSION_OPTION_KIND_"+strings.ToUpper(c.kind)])
		clean := strings.TrimSpace(strings.Map(func(r rune) rune {
			if r != ' ' && unicode.IsSpace(r) {
				return ' '
			}
			return r
		}, c.label))
		label := cmp.Or(clean, permissionLabels[raw], "choose")
		p.Options = append(p.Options, &pb.PermissionOption{OptionId: c.id, Label: label, OptionKind: cmp.Or(raw, pb.PermissionOptionKind_PERMISSION_OPTION_KIND_REJECT_ONCE)})
	}
	i := &pb.Interaction{IsBlocking: true, Kind: &pb.Interaction_Permission{Permission: p}}
	r.ask(id, i, cancel, func(a *pb.InteractionAnswer) (object, error) {
		for _, c := range choices {
			if c.id == a.GetPermissionOptionId() {
				return c.reply, nil
			}
		}
		return nil, fmt.Errorf("unknown permission option %q", a.GetPermissionOptionId())
	})
}

func questionOption(o object) *pb.QuestionOption {
	label := cmp.Or(str(o["label"]), str(o["title"]))
	return &pb.QuestionOption{Label: label, Value: cmp.Or(str(o["const"]), label), Description: str(o["description"])}
}

func questionItems(questions []any) *pb.QuestionPrompt {
	p := &pb.QuestionPrompt{}
	for _, raw := range questions {
		q := obj(raw)
		id, text := str(q["id"]), str(q["question"])
		item := &pb.QuestionItem{Id: cmp.Or(id, text), Prompt: text, Header: str(q["header"]), Secret: q["isSecret"] == true,
			MultiSelect: q["multiSelect"] == true, AllowOther: id == "" || q["isOther"] == true}
		for _, rawOption := range arr(q["options"]) {
			item.Options = append(item.Options, questionOption(obj(rawOption)))
		}
		p.Items = append(p.Items, item)
	}
	return p
}

func (r *run) form(id any, schema object, message string) {
	prompt := &pb.QuestionPrompt{Message: message}
	props := obj(schema["properties"])
	agy := r.Profile.Provider == pb.Provider_PROVIDER_AGY
	companion := func(key string) bool { return agy && obj(props[key+"_other"])["type"] == "string" }
	items := map[string]*pb.QuestionItem{}
	for _, key := range slices.Sorted(maps.Keys(props)) {
		if base, ok := strings.CutSuffix(key, "_other"); ok && props[base] != nil && companion(base) {
			continue
		}
		p := obj(props[key])
		item := &pb.QuestionItem{Id: key, Header: str(p["title"]), Prompt: cmp.Or(str(p["description"]), str(p["title"])), MultiSelect: p["type"] == "array"}
		if item.MultiSelect {
			p = obj(p["items"])
		}
		values := arr(p["enum"])
		labels := slices.Clone(values)
		copy(labels, arr(p["enumNames"]))
		for i, v := range values {
			item.Options = append(item.Options, &pb.QuestionOption{Value: str(v), Label: str(labels[i])})
		}
		for _, v := range append(arr(p["oneOf"]), arr(p["anyOf"])...) {
			item.Options = append(item.Options, questionOption(obj(v)))
		}
		item.AllowOther = companion(key) || len(item.Options) == 0
		items[key] = item
		prompt.Items = append(prompt.Items, item)
	}
	i := &pb.Interaction{IsBlocking: true, Kind: &pb.Interaction_Question{Question: prompt}}
	r.ask(id, i, object{"action": "cancel"}, func(a *pb.InteractionAnswer) (object, error) {
		if schema == nil || a.GetQuestionAnswers() == nil {
			return nil, errors.New("expected a form and its answers")
		}
		content := object{}
		for key, answer := range a.GetQuestionAnswers().Answers {
			item, values := items[key], answer.GetValues()
			if item == nil || (!item.MultiSelect && len(values) != 1) {
				return nil, fmt.Errorf("invalid form value for %q", key)
			}
			// ACP models free text with a second "_other" property.
			selected, other := []string{}, []string{}
			for _, v := range values {
				if item.AllowOther && len(item.Options) > 0 && !slices.ContainsFunc(item.Options, func(o *pb.QuestionOption) bool { return o.Value == v }) {
					other = append(other, v)
				} else {
					selected = append(selected, v)
				}
			}
			if len(other) > 0 {
				content[key+"_other"] = strings.Join(other, ", ")
			}
			if item.MultiSelect {
				content[key] = selected
			} else if len(selected) > 0 {
				kind := str(obj(props[key])["type"])
				scalar := map[string]any{"boolean": new(bool), "integer": new(int64), "number": new(float64)}[kind]
				content[key] = selected[0]
				if scalar != nil {
					if strings.TrimSpace(selected[0]) == "null" || json.Unmarshal([]byte(selected[0]), scalar) != nil {
						return nil, fmt.Errorf("invalid %s for %s", kind, key)
					}
					content[key] = scalar
				}
			}
		}
		return object{"action": "accept", "content": content}, nil
	})
}

func ReadQuota(ctx context.Context, p Profile) (*pb.ProfileQuota, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	b := p.Provider
	meters, err := implementation(b, withProbe(codexQuota), claudeQuota, agyQuota)(ctx, p)
	q := &pb.ProfileQuota{ProfileKey: p.Key, Label: p.Label, Provider: b, Meters: meters,
		ManageUrl: implementation(b, "https://chatgpt.com/codex/settings/usage", "https://claude.ai/settings/usage", ""),
		State:     pb.QuotaState_QUOTA_STATE_UNAVAILABLE}
	slices.SortFunc(meters, func(x, y *pb.QuotaMeter) int { return cmp.Compare(x.Id, y.Id) })
	tightest, capPercent := math.Inf(1), 100.0
	for _, m := range meters {
		q.State = pb.QuotaState_QUOTA_STATE_READY
		if m.Balance == nil {
			continue
		}
		v := m.Balance.GetSharePercent()
		if b == pb.Provider_PROVIDER_CLAUDE && m.Id == "7d" {
			capPercent = 2 * v
		}
		if b == pb.Provider_PROVIDER_CLAUDE && m.Id == "fable:7d" && capPercent < v {
			v = capPercent
			m.UsablePercent = new(uint32)
			if v > 0 {
				*m.UsablePercent = uint32(max(1, min(99, math.Round(v))))
			}
		}
		if v < tightest {
			q.TightestId, tightest = m.Id, v
		}
	}
	return q, err
}

func meter(id, pool string, minutes uint32, remaining float64, reset int64) *pb.QuotaMeter {
	m := &pb.QuotaMeter{Id: id, Pool: pool, DurationMinutes: minutes,
		Balance: &pb.MeterBalance{Kind: &pb.MeterBalance_SharePercent{SharePercent: max(0, min(100, remaining))}},
		Refill:  &pb.MeterRefill{Kind: &pb.MeterRefill_Unknown{Unknown: true}}}
	if pool != "gemini" && pool != "codex" {
		m.PoolTag = pool
	}
	if reset > 0 {
		m.Refill.Kind = &pb.MeterRefill_AtUnixMs{AtUnixMs: reset}
	}
	return m
}
