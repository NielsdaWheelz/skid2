// Package driver translates stock provider stdio protocols into session events.
package driver

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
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

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
)

type Profile struct {
	Key, Label, Home, Binary string
	Provider                 pb.Provider
}

type StartConfig struct {
	SessionID, CWD, Model, Effort, CallerToken, NativeID string
	Profile                                              Profile
	AddDirs                                              []string
}

// ResumeConfig requires NativeID. Start ignores it.
type ResumeConfig StartConfig

type StagedAttachment struct {
	Filename, MimeType, HostPath, SHA256 string
	SizeBytes                            int64
}

type TurnInput struct {
	Text        string
	Attachments []StagedAttachment
}

// Events is ordered. A consumer that subscribes drains it through closure.
type RunHandle interface {
	SessionID() string
	PID() int
	Events() <-chan *pb.SessionEvent
	Stderr() string
	Done() <-chan struct{}
}

// The worker serializes commands per handle. Each subprocess reads independently.
type Provider interface {
	Start(context.Context, StartConfig) (RunHandle, error)
	Resume(context.Context, ResumeConfig) (RunHandle, error)
	SendTurn(context.Context, RunHandle, TurnInput) (string, error)
	Cancel(context.Context, RunHandle, string) error
	Answer(context.Context, RunHandle, string, *pb.InteractionAnswer) (pb.InteractionDisposition, error)
	ReadQuota(context.Context, Profile) (*pb.HostQuotaReport, error)
	Close(context.Context, RunHandle) error
}

type backend pb.Provider

const (
	Codex     backend = backend(pb.Provider_PROVIDER_CODEX)
	Claude    backend = backend(pb.Provider_PROVIDER_CLAUDE)
	Agy       backend = backend(pb.Provider_PROVIDER_AGY)
	accepted          = pb.InteractionDisposition_INTERACTION_DISPOSITION_ACCEPTED
	declined          = pb.InteractionDisposition_INTERACTION_DISPOSITION_DECLINED
	answered          = pb.InteractionDisposition_INTERACTION_DISPOSITION_ANSWERED
	cancelled         = pb.InteractionDisposition_INTERACTION_DISPOSITION_CANCELLED
)

func ProviderFor(p pb.Provider) (Provider, error) {
	if b := backend(p); b == Codex || b == Claude || b == Agy {
		return b, nil
	}
	return nil, &RefusalError{pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, fmt.Sprintf("unknown provider %d", p)}
}

func implementation[T any](b backend, codex, claude, agy T) T {
	return [...]T{Codex: codex, Claude: claude, Agy: agy}[b]
}

type RefusalError struct {
	Code    pb.RefusalCode
	Message string
}

func (e *RefusalError) Error() string { return e.Message }

// Preserve typed provider refusals and caller cancellation at the public boundary.
func refusal(err error, code pb.RefusalCode) error {
	if _, typed := errors.AsType[*RefusalError](err); err == nil || typed || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return &RefusalError{code, err.Error()}
}

func (b backend) Start(ctx context.Context, c StartConfig) (RunHandle, error) {
	return spawn(ctx, b, c, "", true)
}

func (b backend) Resume(ctx context.Context, c ResumeConfig) (RunHandle, error) {
	if c.NativeID == "" {
		return nil, &RefusalError{pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "resume requires a native id"}
	}
	return spawn(ctx, b, StartConfig(c), c.NativeID, true)
}

func (b backend) SendTurn(ctx context.Context, h RunHandle, m TurnInput) (string, error) {
	blocks, err := inputBlocks(m, b)
	if err != nil {
		return "", refusal(err, pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT)
	}
	id, err := implementation(b, codexSend, claudeSend, agySend)(ctx, h.(*run), blocks)
	return id, refusal(err, pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR)
}

func (b backend) Cancel(ctx context.Context, h RunHandle, id string) error {
	return refusal(implementation(b, codexCancel, claudeCancel, agyCancel)(ctx, h.(*run), id), pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR)
}

func (b backend) ReadQuota(ctx context.Context, p Profile) (*pb.HostQuotaReport, error) {
	q, err := implementation(b, codexQuota, claudeQuota, agyQuota)(ctx, p)
	return q, refusal(err, pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR)
}

func (b backend) Close(ctx context.Context, h RunHandle) error {
	r := h.(*run)
	if b == Agy {
		r.closing.Store(true)
		closeCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
		_, _ = r.call(closeCtx, "session/close", object{"sessionId": r.native}, nil)
		cancel()
	}
	r.stop()
	return nil
}

func StripProviderAPIKeys(env []string) []string { return stripEnv(env, "") }

func stripEnv(env []string, extra string) []string {
	keys := strings.Fields(extra + " OPENAI_API_KEY CODEX_API_KEY ANTHROPIC_API_KEY ANTHROPIC_AUTH_TOKEN ANTHROPIC_FOUNDRY_API_KEY GEMINI_API_KEY GOOGLE_API_KEY")
	return slices.DeleteFunc(slices.Clone(env), func(s string) bool { key, _, _ := strings.Cut(s, "="); return slices.Contains(keys, key) })
}

func command(ctx context.Context, b backend, c StartConfig, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, cmp.Or(c.Profile.Binary, implementation(b, "codex", "claude", "agy")), args...)
	cmd.Dir = c.CWD
	cmd.Env = stripEnv(cmd.Environ(), "SKID_SESSION_TOKEN "+implementation(b, "", "CLAUDECODE", ""))
	if b == Agy {
		cmd.Env = append(cmd.Env, "AGY_CLI_DISABLE_AUTO_UPDATE=true", "BROWSER=/usr/bin/false")
	}
	homeKey := implementation(b, "CODEX_HOME", "CLAUDE_CONFIG_DIR", "HOME")
	for key, value := range map[string]string{homeKey: c.Profile.Home, "SKID_SESSION_TOKEN": c.CallerToken} {
		if value != "" {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 250 * time.Millisecond
	return cmd
}

func args(b backend, c StartConfig, identityFlag string) []string {
	var a []string
	switch b {
	case Codex:
		return []string{"app-server", "--listen", "stdio://"}
	case Claude:
		a = strings.Fields("--print --input-format stream-json --output-format stream-json --verbose " +
			"--include-partial-messages --replay-user-messages --permission-mode bypassPermissions " +
			"--allow-dangerously-skip-permissions --permission-prompt-tool stdio")
		a = append(a, identityFlag)
		for _, opt := range [][2]string{{"--model", c.Model}, {"--effort", c.Effort}} {
			if opt[1] != "" {
				a = append(a, opt[0], opt[1])
			}
		}
	case Agy:
		a = strings.Fields("acp --stdio --dangerously-skip-permissions --include-default-customizations=false")
		if c.Profile.Home != "" {
			a = append(a, "--gemini-dir", filepath.Join(c.Profile.Home, ".gemini"), "--app-data-dir", "antigravity-cli")
		}
	}
	for _, d := range c.AddDirs {
		a = append(a, "--add-dir", d)
	}
	return a
}

type object = map[string]any

func obj(v any) object            { m, _ := v.(map[string]any); return m }
func arr(v any) []any             { a, _ := v.([]any); return a }
func str(v any) string            { s, _ := v.(string); return s }
func num(v any) float64           { f, _ := strconv.ParseFloat(fmt.Sprint(v), 64); return f }
func jsonText(v any) string       { b, _ := json.Marshal(v); return string(b) }
func truncate16K(s string) string { return strings.ToValidUTF8(s[:min(len(s), 16<<10)], "") }

// readRegular returns at most maxBytes+1, so callers can recognize oversized files.
func readRegular(path string, maxBytes int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	return io.ReadAll(io.LimitReader(f, maxBytes+1))
}

func inputBlocks(msg TurnInput, provider backend) ([]object, error) {
	var blocks []object
	if msg.Text != "" || len(msg.Attachments) == 0 {
		blocks = append(blocks, object{"type": "text", "text": msg.Text})
	}
	for _, a := range msg.Attachments {
		block := object{"type": "text", "text": "[attached file: " + a.HostPath + "]"}
		image := slices.Contains([]string{"image/png", "image/jpeg", "image/gif", "image/webp"}, a.MimeType)
		switch {
		case image && provider == Codex:
			block = object{"type": "localImage", "path": a.HostPath}
		case image && a.SizeBytes <= 4<<20:
			b, err := readRegular(a.HostPath, 4<<20)
			if err != nil {
				return nil, err
			}
			if len(b) <= 4<<20 {
				data := base64.StdEncoding.EncodeToString(b)
				block = object{"type": "image", "mimeType": a.MimeType, "data": data}
				if provider == Claude {
					block = object{"type": "image", "source": object{"type": "base64", "media_type": a.MimeType, "data": data}}
				}
			}
		}
		blocks = append(blocks, block)
	}
	return blocks, nil
}

type stderrLog struct {
	mu      sync.Mutex
	data    []byte
	refusal *RefusalError
	onLogin func()
}

func (s *stderrLog) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.onLogin != nil {
		tail := s.data[max(0, len(s.data)-24):]
		if len(s.data) <= 24 {
			tail = append([]byte{'\n'}, tail...)
		}
		for _, line := range bytes.Split(append(tail, p...), []byte{'\n'})[1:] {
			s.checkLogin(line)
		}
	}
	const limit = 32 << 10
	s.data = append(s.data, p[max(0, len(p)-limit):]...)
	s.data = s.data[max(0, len(s.data)-limit):]
	return len(p), nil
}

// checkLogin receives bytes starting at a line boundary, including partial lines.
func (s *stderrLog) checkLogin(line []byte) {
	if s.onLogin != nil && (bytes.HasPrefix(line, []byte("Open the following link")) || bytes.HasPrefix(line, []byte("Open this URL"))) {
		s.refusal = &RefusalError{pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED, "agy requires sign-in"}
		s.onLogin()
		s.onLogin = nil
	}
}

func (s *stderrLog) refusalErr() *RefusalError {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refusal
}

type pendingRequest struct {
	id     any
	cancel object
	encode func(*pb.InteractionAnswer) (object, pb.InteractionDisposition, error)
}

type run struct {
	backend
	agyState
	toolNames  map[string]string
	queued     []string // Claude user UUIDs awaiting a model turn.
	lastText   string
	cfg        StartConfig
	cmd        *exec.Cmd
	log        stderrLog
	done, read chan struct{}
	life       context.Context
	halt       context.CancelFunc

	stdin   *json.Encoder
	writes  chan struct{}
	counter atomic.Uint64
	calls   sync.Map // request id to reply handler
	// mu orders notifications, asynchronous replies, answers and their events.
	mu                            sync.Mutex
	native, active, lastCompleted string
	opening                       bool
	earlyTitle                    *string
	pending                       map[string]*pendingRequest
	seq                           int64
	queueEvents                   []*pb.SessionEvent
	events                        chan *pb.SessionEvent
	wake                          chan struct{}
}

func spawn(ctx context.Context, b backend, c StartConfig, native string, session bool) (RunHandle, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	identityFlag := "--resume=" + native
	if b == Claude && native == "" {
		native = claudeUUID()
		identityFlag = "--session-id=" + native
	}
	life, halt := context.WithCancel(context.Background())
	cmd := command(life, b, c, args(b, c, identityFlag)...)
	r := &run{backend: b, cfg: c, cmd: cmd, native: native, opening: true, life: life, halt: halt, done: make(chan struct{}), read: make(chan struct{}),
		writes: make(chan struct{}, 1), wake: make(chan struct{}, 1), pending: make(map[string]*pendingRequest), toolNames: make(map[string]string)}
	if b == Agy {
		r.log.onLogin = halt
		r.configIDs = map[string]chan string{"model": make(chan string, 1), "thought_level": make(chan string, 1)}
	}
	out, feed := io.Pipe()
	cmd.Stdout, cmd.Stderr = feed, &r.log
	in, err := cmd.StdinPipe()
	if err == nil {
		cmd.Cancel = func() error { _ = in.Close(); return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
		err = cmd.Start()
	}
	if err != nil {
		halt()
		return nil, &RefusalError{pb.RefusalCode_REFUSAL_CODE_SPAWN_FAILED, err.Error()}
	}
	r.stdin = json.NewEncoder(in)

	go func() { r.scan(out); _ = out.Close(); close(r.read) }()
	go func() {
		_ = cmd.Wait()
		_ = syscall.Kill(-r.PID(), syscall.SIGKILL)
		_ = feed.Close()
		halt()
		<-r.read
		// Join any prompt being submitted before waiting on its reply worker.
		r.promptMu.Lock()
		r.promptMu.Unlock()
		r.work.Wait()
		r.mu.Lock()
		clear(r.pending)
		r.emit(&pb.SessionEvent{Payload: &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{Exit: ExitDisposition(cmd.ProcessState)}}})
		close(r.wake)
		close(r.done)
		r.mu.Unlock()
	}()
	switch b {
	case Agy:
		caps := object{"elicitation": object{"form": object{}}}
		_, err = r.call(ctx, "initialize", object{"protocolVersion": 1, "clientCapabilities": caps}, nil)
	case Claude:
		_, err = r.call(ctx, "initialize", nil, nil, func(object) error { return r.bind(r.native) })
	case Codex:
		optOut := []string{"turn/diff/updated", "item/fileChange/outputDelta", "item/fileChange/patchUpdated"}
		init := object{"clientInfo": object{"name": "skid", "version": "1"}, "capabilities": object{"experimentalApi": true, "optOutNotificationMethods": optOut}}
		if _, err = r.call(ctx, "initialize", init, nil); err == nil {
			err = r.write(ctx, object{"method": "initialized"})
		}
	}
	if open := implementation(b, codexOpen, nil, agyOpen); err == nil && session && open != nil {
		err = open(ctx, r, native)
	}
	r.log.mu.Lock()
	r.log.onLogin = nil
	r.log.mu.Unlock()
	if e := r.log.refusalErr(); e != nil {
		err = e
	}
	if err != nil {
		r.stop()
		return nil, refusal(err, pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR)
	}
	return r, nil
}

func ExitDisposition(s *os.ProcessState) *pb.ExitDisposition {
	if s != nil {
		status := s.Sys().(syscall.WaitStatus)
		switch code := s.ExitCode(); {
		case status.Signaled():
			return &pb.ExitDisposition{Kind: &pb.ExitDisposition_Signal{Signal: status.Signal().String()}}
		case status.Exited() && code >= 0 && code <= 255:
			return &pb.ExitDisposition{Kind: &pb.ExitDisposition_Code{Code: uint32(code)}}
		}
	}
	return &pb.ExitDisposition{Kind: &pb.ExitDisposition_Unknown{Unknown: true}}
}

// update orders state changes with inbound frames. Its callback must not block on I/O.
func (r *run) update(f func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f()
}

func (r *run) stop()             { r.halt(); <-r.done }
func (r *run) SessionID() string { return r.cfg.SessionID }
func (r *run) PID() int          { return r.cmd.Process.Pid }
func (r *run) Stderr() string {
	r.log.mu.Lock()
	defer r.log.mu.Unlock()
	return string(r.log.data)
}

func (r *run) Done() <-chan struct{} { return r.done }
func (r *run) activeID() string      { r.mu.Lock(); defer r.mu.Unlock(); return r.active }
func (r *run) nextID() string        { return strconv.FormatUint(r.counter.Add(1), 10) }
func (r *run) Events() <-chan *pb.SessionEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.events == nil {
		r.events = make(chan *pb.SessionEvent, 64)
		go r.deliver()
	}
	return r.events
}

func (r *run) deliver() {
	defer close(r.events)
	for range r.wake {
		var batch []*pb.SessionEvent
		r.update(func() { batch, r.queueEvents = r.queueEvents, nil })
		for _, e := range batch {
			r.events <- e
		}
	}
}

func (r *run) emit(e *pb.SessionEvent) {
	if !e.GetMessage().GetPartial() {
		r.seq++
		e.WorkerSeq = r.seq
	}
	e.SessionId, e.TsUnixMs = r.SessionID(), time.Now().UnixMilli()
	r.queueEvents = append(r.queueEvents, e)
	if len(r.queueEvents) == 1 {
		r.wake <- struct{}{}
	}
}

func (r *run) bind(id string) error {
	if id == "" || (r.native != "" && r.native != id) || (r.backend == Agy && filepath.Base(id) != id) {
		return fmt.Errorf("invalid native session id %q", id)
	}
	r.native = id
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

func toolStatus(started, failed bool) pb.ToolCallStatus {
	switch {
	case started:
		return pb.ToolCallStatus_TOOL_CALL_STATUS_IN_PROGRESS
	case failed:
		return pb.ToolCallStatus_TOOL_CALL_STATUS_FAILED
	}
	return pb.ToolCallStatus_TOOL_CALL_STATUS_COMPLETED
}

func (r *run) tool(turn, item, name, summary string, detail any, status pb.ToolCallStatus) {
	event := &pb.ToolCallEvent{ToolName: name, Summary: summary, DetailJson: truncate16K(jsonText(detail)), Status: status}
	r.emit(&pb.SessionEvent{TurnId: turn, ItemId: item, Payload: &pb.SessionEvent_ToolCall{ToolCall: event}})
}

func (r *run) title(s string) {
	r.emit(&pb.SessionEvent{Payload: &pb.SessionEvent_TitleUpdated{TitleUpdated: &pb.TitleUpdatedEvent{Title: s}}})
}

func (r *run) usage(turn string, u *pb.UsageUpdatedEvent) {
	r.emit(&pb.SessionEvent{TurnId: turn, Payload: &pb.SessionEvent_UsageUpdated{UsageUpdated: u}})
}

func (r *run) fail(err error) {
	code := pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR
	if e, ok := errors.AsType[*RefusalError](err); ok {
		code = e.Code
	}
	r.emit(&pb.SessionEvent{TurnId: r.active, Payload: &pb.SessionEvent_Error{Error: &pb.ErrorEvent{Code: code, Message: err.Error()}}})
}

func (r *run) write(ctx context.Context, m object) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-r.life.Done():
		return &RefusalError{pb.RefusalCode_REFUSAL_CODE_SESSION_CLOSING, "session is closing"}
	case r.writes <- struct{}{}:
	}
	defer func() { <-r.writes }()
	if err := ctx.Err(); err != nil {
		return err
	}
	// Cancellation can truncate a frame. Stop the process before reusing its stdin.
	stop := context.AfterFunc(ctx, r.halt)
	err := r.stdin.Encode(m)
	stop()
	if err != nil {
		r.halt()
	}
	return err
}

func (r *run) reply(frame object) { go func() { _ = r.write(r.life, frame) }() }

// written is used by session/prompt, whose write and reply have different lifetimes.
func (r *run) call(ctx context.Context, method string, params object, written chan<- error, after ...func(object) error) (object, error) {
	id := r.nextID()
	frame := object{"jsonrpc": "2.0", "id": id, "method": method, "params": params}
	if r.backend == Claude {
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
	err := r.write(ctx, frame)
	cancelled := ctx.Done()
	if written != nil {
		written <- err
		cancelled = nil
	}
	if err != nil {
		return nil, err
	}
	select {
	case <-ready:
	case <-r.read:
	case <-cancelled:
		return nil, ctx.Err()
	}
	return result, fault
}

func (r *run) scan(out io.Reader) {
	s := bufio.NewScanner(out)
	s.Buffer(make([]byte, 64<<10), 32<<20) // replayed image inputs can exceed the initial buffer
	if r.backend == Agy {
		s.Split(func(data []byte, eof bool) (int, []byte, error) {
			r.log.mu.Lock()
			r.log.checkLogin(data)
			r.log.mu.Unlock()
			return bufio.ScanLines(data, eof)
		})
	}
	var err error
	for s.Scan() {
		line := bytes.TrimSpace(s.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var m object
		d := json.NewDecoder(bytes.NewReader(line))
		d.UseNumber()
		if err = d.Decode(&m); err != nil {
			break
		}
		r.update(func() { r.dispatch(m) })
	}
	if err := errors.Join(err, s.Err()); err != nil {
		r.update(func() { r.fail(err) })
		r.halt()
	}
}

func (r *run) dispatch(m object) {
	id, body, fault := m["id"], obj(m["result"]), m["error"]
	if m["type"] == "control_response" {
		res := obj(m["response"])
		id, body = res["request_id"], obj(res["response"])
		if res["subtype"] == "error" {
			fault = res["error"]
		}
	} else if id == nil || m["method"] != nil {
		implementation(r.backend, codexFrame, claudeFrame, agyFrame)(r, m)
		return
	}
	if cb, ok := r.calls.LoadAndDelete(fmt.Sprint(id)); ok {
		var err error
		if fault != nil {
			code := pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR
			if r.backend == Agy && num(obj(fault)["code"]) == -32000 {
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

func requestKey(id any) string {
	if s, ok := id.(string); ok && (json.Valid([]byte(s)) || strings.HasPrefix(s, "~")) {
		return "~" + s
	}
	return fmt.Sprint(id)
}

func (r *run) ask(id any, i *pb.Interaction, cancel object, encode func(*pb.InteractionAnswer) (object, pb.InteractionDisposition, error)) {
	i.ProviderRequestId, i.SessionId, i.CreatedAtUnixMs = requestKey(id), r.SessionID(), time.Now().UnixMilli()
	r.pending[i.ProviderRequestId] = &pendingRequest{id, cancel, encode}
	r.emit(&pb.SessionEvent{TurnId: r.active, Payload: &pb.SessionEvent_InteractionOpened{InteractionOpened: i}})
}

func (r *run) resolved(id string, d pb.InteractionDisposition) {
	if _, ok := r.pending[id]; !ok {
		return
	}
	delete(r.pending, id)
	e := &pb.InteractionResolvedEvent{ProviderRequestId: id, Disposition: d}
	r.emit(&pb.SessionEvent{TurnId: r.active, Payload: &pb.SessionEvent_InteractionResolved{InteractionResolved: e}})
}

func (b backend) Answer(ctx context.Context, h RunHandle, id string, a *pb.InteractionAnswer) (pb.InteractionDisposition, error) {
	r := h.(*run)
	r.mu.Lock()
	p := r.pending[id]
	expired := &RefusalError{pb.RefusalCode_REFUSAL_CODE_INTERACTION_NOT_PENDING, "interaction is no longer pending"}
	if p == nil {
		r.mu.Unlock()
		return 0, expired
	}
	res, d, err := p.cancel, cancelled, error(nil)
	if !a.GetCancel() {
		res, d, err = p.encode(a)
	}
	r.mu.Unlock()
	if err != nil {
		return 0, refusal(err, pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT)
	}
	frame := object{"jsonrpc": "2.0", "id": p.id, "result": res}
	if b == Claude {
		frame = object{"type": "control_response", "response": object{"subtype": "success", "request_id": p.id, "response": res}}
	}
	if err = r.write(ctx, frame); err != nil {
		return 0, refusal(err, pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pending[id] != p {
		return 0, expired
	}
	r.resolved(id, d)
	return d, nil
}

type permissionChoice struct {
	option      *pb.PermissionOption
	reply       object
	disposition pb.InteractionDisposition
}

func choice(id, label, kind string, reply object) permissionChoice {
	raw := pb.PermissionOptionKind_value["PERMISSION_OPTION_KIND_"+strings.ToUpper(kind)]
	k := cmp.Or(pb.PermissionOptionKind(raw), pb.PermissionOptionKind_PERMISSION_OPTION_KIND_REJECT_ONCE)
	d := cmp.Or(map[string]pb.InteractionDisposition{"allow_once": accepted, "allow_always": accepted}[kind], declined)
	if reply["decision"] == "cancel" {
		d = cancelled
	}
	return permissionChoice{&pb.PermissionOption{OptionId: id, Label: label, OptionKind: k}, reply, d}
}

func (r *run) permission(id any, p *pb.PermissionPrompt, choices []permissionChoice, cancel object) {
	p.RawInputJson = truncate16K(p.RawInputJson)
	for _, c := range choices {
		p.Options = append(p.Options, c.option)
	}
	i := &pb.Interaction{IsBlocking: true, Kind: &pb.Interaction_Permission{Permission: p}}
	r.ask(id, i, cancel, func(a *pb.InteractionAnswer) (object, pb.InteractionDisposition, error) {
		for _, c := range choices {
			if c.option.OptionId == a.GetPermissionOptionId() {
				return c.reply, c.disposition, nil
			}
		}
		return nil, 0, fmt.Errorf("unknown permission option %q", a.GetPermissionOptionId())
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
	q := &pb.QuestionPrompt{Message: message}
	props := obj(schema["properties"])
	companion := func(key string) bool { return r.backend == Agy && obj(props[key+"_other"])["type"] == "string" }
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
		for i, v := range arr(p["enum"]) {
			label := str(v)
			if names := arr(p["enumNames"]); i < len(names) {
				label = str(names[i])
			}
			item.Options = append(item.Options, &pb.QuestionOption{Value: str(v), Label: label})
		}
		for _, v := range append(arr(p["oneOf"]), arr(p["anyOf"])...) {
			item.Options = append(item.Options, questionOption(obj(v)))
		}
		items[key] = item
		item.AllowOther = companion(key) || len(item.Options) == 0
		q.Items = append(q.Items, item)
	}
	i := &pb.Interaction{IsBlocking: true, Kind: &pb.Interaction_Question{Question: q}}
	r.ask(id, i, object{"action": "cancel"}, func(a *pb.InteractionAnswer) (object, pb.InteractionDisposition, error) {
		if schema == nil || a.GetQuestionAnswers() == nil {
			return nil, 0, errors.New("expected a form and its answers")
		}
		content := object{}
		for key, answer := range a.GetQuestionAnswers().Answers {
			item, values := items[key], answer.GetValues()
			if item == nil || (!item.MultiSelect && len(values) != 1) {
				return nil, 0, fmt.Errorf("invalid form value for %q", key)
			}
			kind := str(obj(props[key])["type"])
			custom, selected := []string{}, []string{}
			for _, v := range values {
				known := slices.ContainsFunc(item.Options, func(o *pb.QuestionOption) bool { return o.Value == v })
				switch {
				case companion(key) && len(item.Options) > 0 && !known:
					custom = append(custom, v)
				case item.MultiSelect:
					selected = append(selected, v)
				case kind == "boolean" || kind == "integer" || kind == "number":
					scalar := map[string]any{"boolean": new(bool), "integer": new(int64), "number": new(float64)}[kind]
					if json.Unmarshal([]byte(v), scalar) != nil || strings.TrimSpace(v) == "null" {
						return nil, 0, fmt.Errorf("invalid %s for %s", kind, key)
					}
					content[key] = scalar
				default:
					content[key] = v
				}
			}
			if item.MultiSelect {
				content[key] = selected
			}
			if len(custom) > 0 {
				content[key+"_other"] = strings.Join(custom, ", ")
			}
		}
		return object{"action": "accept", "content": content}, answered, nil
	})
}

func report(p Profile, provider pb.Provider, account string) *pb.HostQuotaReport {
	r := &pb.HostQuotaReport{ProfileKey: p.Key, Label: p.Label, Provider: provider, ObservedAtUnixMs: time.Now().UnixMilli()}
	if account != "" {
		r.AccountId = fmt.Sprintf("%x", sha256.Sum256([]byte(account)))
	}
	return r
}

func meter(id, pool string, minutes uint32, remaining float64, observed, reset int64) *pb.QuotaMeter {
	tag := pool
	if pool == "gemini" || pool == "codex" {
		tag = ""
	}
	m := &pb.QuotaMeter{Id: id, Pool: pool, PoolTag: tag, DurationMinutes: minutes, BalanceAtUnixMs: observed,
		Balance: &pb.MeterBalance{Kind: &pb.MeterBalance_SharePercent{SharePercent: max(0, min(100, remaining))}},
		Refill:  &pb.MeterRefill{Kind: &pb.MeterRefill_Unknown{Unknown: true}}}
	if reset > 0 {
		m.RefillAtUnixMs, m.Refill.Kind = observed, &pb.MeterRefill_AtUnixMs{AtUnixMs: reset}
	}
	return m
}
