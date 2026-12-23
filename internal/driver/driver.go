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
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	"google.golang.org/protobuf/proto"
)

type Profile struct {
	Key, Label, Home, Binary string
	Provider                 pb.Provider
}

type ControlEndpoint struct{ Binary, HubURL string }

type StartConfig struct {
	SessionID, CWD, Model, Effort, NativeID string
	HomeDir, ResolvedCWD, ResolvedHomeDir   string
	Incarnation, BaseWorkerSeq              int64
	Profile                                 Profile
	Control                                 ControlEndpoint
	Worktree                                bool
	OnStart                                 func(int) error
}

type settingsCheckedKey struct{}

// WithSettingsChecked marks ctx as having already passed bounded settings preflight.
func WithSettingsChecked(ctx context.Context) context.Context {
	return context.WithValue(ctx, settingsCheckedKey{}, true)
}

func settingsChecked(ctx context.Context) bool {
	ok, _ := ctx.Value(settingsCheckedKey{}).(bool)
	return ok
}

// CheckReadableDir verifies directory listing access and resolves the physical path.
func CheckReadableDir(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	fi, err := f.Stat()
	if err == nil && !fi.IsDir() {
		err = fmt.Errorf("%s: %w", path, syscall.ENOTDIR)
	}
	if err == nil {
		_, err = f.Readdirnames(1)
		if errors.Is(err, io.EOF) {
			err = nil
		}
	}
	_ = f.Close()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(path)
}

// CheckProfileSettings checks profile home readability and provider-level subscription settings.
func CheckProfileSettings(p Profile) error {
	if _, err := CheckReadableDir(p.Home); err != nil {
		return err
	}
	switch p.Provider {
	case pb.Provider_PROVIDER_CLAUDE:
		return claudeProfileSettings(p)
	case pb.Provider_PROVIDER_AGY:
		return agySettings(p)
	}
	return nil
}

func (c StartConfig) mcpArgs() []string {
	return []string{"mcp", "-hub", c.Control.HubURL, "-parent", c.SessionID}
}

type StagedAttachment struct {
	MimeType, HostPath string
	Data               []byte
}

type TurnInput struct {
	Text, Model string
	Effort      *string
	Attachments []StagedAttachment
}

// NextEvents waits for an ordered batch. A nil batch signals end of stream.
type RunHandle interface {
	NextEvents() []*pb.SessionEvent
	Done() <-chan struct{}
	SendTurn(ctx context.Context, expectedTurnID, inputID string, in TurnInput) error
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

// ResolveHome uses the validated provider's environment unless configured explicitly.
func ResolveHome(provider pb.Provider, configured string) (string, error) {
	var key, dir string
	switch provider {
	case pb.Provider_PROVIDER_CODEX:
		key, dir = codexHomeEnv, ".codex"
	case pb.Provider_PROVIDER_CLAUDE:
		key, dir = claudeHomeEnv, ".claude"
	case pb.Provider_PROVIDER_AGY:
		key = agyHomeEnv
	}
	home := cmp.Or(configured, os.Getenv(key))
	if home == "" {
		base, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		home = filepath.Join(base, dir)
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

func Open(ctx context.Context, c StartConfig) (RunHandle, error) {
	if err := c.Profile.Validate(); err != nil {
		return nil, err
	}
	switch c.Profile.Provider {
	case pb.Provider_PROVIDER_CODEX:
		return codexOpen(ctx, c)
	case pb.Provider_PROVIDER_CLAUDE:
		return claudeOpen(ctx, c)
	default:
		return agyOpen(ctx, c)
	}
}

func (p Profile) probeConfig() StartConfig { return StartConfig{Profile: p, CWD: os.TempDir()} }

func addEffort(m *pb.ModelInfo, effort string) {
	if effort != "" && !slices.Contains(m.Efforts, effort) {
		m.Efforts = append(m.Efforts, effort)
	}
}

// ListModels discovers a profile's advertised choices without opening a conversation.
func ListModels(ctx context.Context, p Profile) (models []*pb.ModelInfo, err error) {
	if err = p.Validate(); err != nil {
		return nil, err
	}
	switch p.Provider {
	case pb.Provider_PROVIDER_CODEX:
		models, err = codexModels(ctx, p)
	case pb.Provider_PROVIDER_CLAUDE:
		models, err = claudeModels(ctx, p)
	default:
		models, err = agyModels(ctx, p)
	}
	if err == nil && len(models) == 0 {
		return nil, errors.New("provider returned no models")
	}
	return models, err
}

func checkSettings(path string, allowed func(object) bool) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var settings object
	if !utf8.Valid(data) || json.Unmarshal(data, &settings) != nil || settings == nil || !allowed(settings) {
		return &RefusalError{pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED, "cannot verify subscription funding in " + path}
	}
	return nil
}

func command(ctx context.Context, c StartConfig, binary, homeKey string, argv, env, unset []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, cmp.Or(c.Profile.Binary, binary), argv...)
	cmd.Dir = c.CWD
	unset = append(unset, strings.Fields("SKID_SESSION_ID SKID_HUB_URL SKID_SESSION_TOKEN OPENAI_API_KEY CODEX_API_KEY ANTHROPIC_FOUNDRY_API_KEY "+
		"AGY_ADC_AUTH GEMINI_API_KEY GOOGLE_API_KEY GOOGLE_APPLICATION_CREDENTIALS GOOGLE_GENAI_USE_VERTEXAI GOOGLE_GENAI_USE_ENTERPRISE GOOGLE_GEMINI_BASE_URL "+
		claudeAuth+" "+claudeProviders+" ANTHROPIC_BASE_URL ANTHROPIC_CUSTOM_HEADERS")...)
	cmd.Env = slices.DeleteFunc(cmd.Environ(), func(s string) bool { key, _, _ := strings.Cut(s, "="); return slices.Contains(unset, key) })
	cmd.Env = append(cmd.Env, env...)
	if c.Profile.Home != "" {
		cmd.Env = append(cmd.Env, homeKey+"="+c.Profile.Home)
	}
	if c.SessionID != "" {
		cmd.Env = append(cmd.Env, "SKID_SESSION_ID="+c.SessionID, "SKID_HUB_URL="+c.Control.HubURL)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 250 * time.Millisecond
	return cmd
}

type object = map[string]any

func obj(v any) object      { m, _ := v.(map[string]any); return m }
func arr(v any) []any       { a, _ := v.([]any); return a }
func str(v any) string      { s, _ := v.(string); return s }
func num(v any) float64     { f, _ := strconv.ParseFloat(fmt.Sprint(v), 64); return f }
func jsonText(v any) string { b, _ := json.Marshal(v); return string(b) }

// TruncateUTF8 bounds a wire string in bytes without splitting a rune.
func TruncateUTF8(s string, limit int) string {
	if len(s) > limit {
		s = strings.Clone(s[:limit]) // Don't retain a large provider frame in the event queue.
	}
	return strings.ToValidUTF8(s, "")
}

func inputBlocks(msg TurnInput, imageBlock func(StagedAttachment) object) []object {
	var blocks []object
	if msg.Text != "" || len(msg.Attachments) == 0 {
		blocks = append(blocks, object{"type": "text", "text": msg.Text})
	}
	for _, a := range msg.Attachments {
		var block object
		if slices.Contains([]string{"image/png", "image/jpeg", "image/gif", "image/webp"}, a.MimeType) {
			block = imageBlock(a)
		}
		if block == nil {
			block = object{"type": "text", "text": "[attached file: " + a.HostPath + "]"}
		}
		blocks = append(blocks, block)
	}
	return blocks
}

func inlineImage(a StagedAttachment, build func(string) object) object {
	if len(a.Data) > 4<<20 {
		return nil
	}
	return build(base64.StdEncoding.EncodeToString(a.Data))
}

func resolveModelEffort(curModel, curEffort, inModel string, inEffort *string) (model, effort string) {
	model = cmp.Or(inModel, curModel)
	if inEffort != nil {
		return model, *inEffort
	}
	if model == curModel {
		effort = curEffort
	}
	return model, effort
}

func (in TurnInput) settingsChanged(model, effort string) bool {
	nextModel, nextEffort := resolveModelEffort(model, effort, in.Model, in.Effort)
	return nextModel != model || nextEffort != effort
}

type answerFunc func(*pb.InteractionAnswer) (object, error)

type pendingReq struct {
	raw      string
	respond  answerFunc
	blocking bool
	turnID   string
}

const (
	promptAckTimeout = 30 * time.Second
	diagHeadBytes    = 2 << 10
	diagTailBytes    = 4 << 10
)

type diagBuf struct {
	mu        sync.Mutex
	head      []byte
	tail      []byte
	truncated bool
}

func (b *diagBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	take := min(len(p), diagHeadBytes-len(b.head))
	b.head = append(b.head, p[:take]...)
	rest := p[take:]
	if len(b.tail)+len(rest) > diagTailBytes {
		b.truncated = true
		keep := max(0, diagTailBytes-len(rest))
		b.tail = append(b.tail[:0], b.tail[len(b.tail)-keep:]...)
		rest = rest[max(0, len(rest)-diagTailBytes):]
	}
	b.tail = append(b.tail, rest...)
	return len(p), nil
}

func (b *diagBuf) WriteLine(line []byte) {
	_, _ = b.Write(append(line, '\n'))
}

func (b *diagBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	// A rune can straddle the buffers until bytes actually fall out.
	gap := ""
	if b.truncated {
		gap = "\n...\n"
	}
	return strings.TrimSpace(strings.ToValidUTF8(string(b.head)+gap+string(b.tail), ""))
}

type stdioProc struct {
	sessionID, nativeID      string
	cwd, resolvedCWD         string
	homeDir, resolvedHomeDir string
	incarnation              int64
	life                     context.Context
	halt                     context.CancelFunc
	done, read               chan struct{}
	stdin                    *json.Encoder
	writes                   chan struct{}
	work                     sync.WaitGroup
	// Join Agy's post-write events before closing the event stream.
	promptMu sync.Mutex
	counter  atomic.Uint64
	calls    sync.Map // request id to reply handler
	diag     diagBuf
	// mu orders notifications, asynchronous replies, answers and their events.
	mu               sync.Mutex
	opening          bool
	openErr          error
	exitReason       string
	active           string
	promotableTurnID string // Active without an outstanding error, then last natural completion.
	cancelling       bool
	pending          map[string]pendingReq
	seq              int64
	events           chan []*pb.SessionEvent
	wrapCall         func(string, string, object) object
}

func (r *stdioProc) spawn(ctx context.Context, c StartConfig, binary, homeKey string, argv, env, unset []string,
	onFrame func(object), wrapCall func(string, string, object) object, stdoutTap, stderrTap io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	life, halt := context.WithCancel(context.Background())
	cmd := command(life, c, binary, homeKey, argv, env, unset)
	*r = stdioProc{sessionID: c.SessionID, nativeID: c.NativeID, incarnation: c.Incarnation, seq: c.BaseWorkerSeq,
		life: life, halt: halt, done: make(chan struct{}), read: make(chan struct{}), writes: make(chan struct{}, 1),
		opening: c.SessionID != "", events: make(chan []*pb.SessionEvent, 1), pending: make(map[string]pendingReq), wrapCall: wrapCall}
	r.cwd, r.homeDir = c.CWD, c.HomeDir
	r.resolvedCWD, r.resolvedHomeDir = c.ResolvedCWD, c.ResolvedHomeDir
	if c.SessionID != "" && !settingsChecked(ctx) {
		if r.resolvedCWD == "" && r.cwd != "" {
			r.resolvedCWD, _ = filepath.EvalSymlinks(r.cwd)
		}
		if r.resolvedHomeDir == "" && r.homeDir != "" {
			r.resolvedHomeDir, _ = filepath.EvalSymlinks(r.homeDir)
		}
	}
	out, feed := io.Pipe()
	cmd.Stdout, cmd.Stderr = feed, &r.diag
	if stdoutTap != nil {
		cmd.Stdout = io.MultiWriter(stdoutTap, feed)
	}
	if stderrTap != nil {
		cmd.Stderr = io.MultiWriter(&r.diag, stderrTap)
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
		return &RefusalError{pb.RefusalCode_REFUSAL_CODE_SPAWN_FAILED, err.Error()}
	}
	pid := cmd.Process.Pid
	r.stdin = json.NewEncoder(in)
	if c.Worktree {
		r.emit(&pb.SessionEvent{Payload: &pb.SessionEvent_WorktreeBound{WorktreeBound: &pb.WorktreeBoundEvent{WorktreePath: c.CWD}}})
	}

	go func() { r.scan(out, onFrame); _ = out.Close(); close(r.read) }()
	go func() {
		_ = cmd.Wait()
		state := cmd.ProcessState
		reason := fmt.Sprintf("exit %d", state.ExitCode())
		if status := state.Sys().(syscall.WaitStatus); status.Signaled() {
			reason = fmt.Sprintf("signal %s", status.Signal())
		}
		if r.life.Err() == nil {
			r.exitReason = reason
		}
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_ = feed.Close()
		halt()
		<-r.read
		// Agy may still be committing an opening or replaying a handoff.
		r.promptMu.Lock()
		r.promptMu.Unlock()
		r.work.Wait()
		r.mu.Lock()
		clear(r.pending)
		r.emit(&pb.SessionEvent{Payload: &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{Ok: state.Success(), Reason: reason}}})
		close(r.events)
		close(r.done)
		r.mu.Unlock()
	}()
	return nil
}

func (r *stdioProc) rejectBeforeBind(detail string) bool {
	if !r.opening {
		return false
	}
	r.openErr = errors.New(detail)
	r.halt()
	return true
}

func transportEnded(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe) ||
		errors.Is(err, os.ErrClosed) || errors.Is(err, syscall.EPIPE)
}

// Called after stop has joined the scanner and process.
func (r *stdioProc) diagnose(err error) error {
	if r.openErr != nil && (transportEnded(err) || ErrorCode(err) == pb.RefusalCode_REFUSAL_CODE_SESSION_CLOSING) {
		err = r.openErr
	}
	return diagAnnotate(err, r.exitReason, r.diag.String())
}

func diagAnnotate(err error, exitReason, diag string) error {
	if err == nil {
		return nil
	}
	if exitReason != "" {
		err = fmt.Errorf("%w (process %s)", err, exitReason)
	}
	if diag != "" {
		err = fmt.Errorf("%w (output: %s)", err, diag)
	}
	return err
}

func (r *stdioProc) stop()                          { r.halt(); <-r.done }
func (r *stdioProc) Close(context.Context) error    { r.stop(); return nil }
func (r *stdioProc) Done() <-chan struct{}          { return r.done }
func (r *stdioProc) NextEvents() []*pb.SessionEvent { return <-r.events }

func (r *stdioProc) emit(e *pb.SessionEvent) {
	r.seq++
	e.WorkerSeq = r.seq
	e.SessionId, e.Incarnation, e.TsUnixMs = r.sessionID, r.incarnation, time.Now().UnixMilli()
	// The slot holds every event since the last read. Producers own mu, so
	// taking its contents guarantees space to put the extended batch back.
	var batch []*pb.SessionEvent
	select {
	case batch = <-r.events:
	default:
	}
	r.events <- append(batch, e)
}

func (r *stdioProc) bind(id string) error {
	if id == "" || (r.nativeID != "" && r.nativeID != id) {
		return fmt.Errorf("invalid native session id %q", id)
	}
	r.nativeID = id
	r.opening = false
	r.emit(&pb.SessionEvent{Payload: &pb.SessionEvent_NativeIdBound{NativeIdBound: &pb.NativeIdBoundEvent{NativeId: id}}})
	return nil
}

func (r *stdioProc) startTurn(id string) {
	r.active, r.promotableTurnID = id, id
	r.emit(&pb.SessionEvent{TurnId: id, Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{Started: true}}})
}

func (r *stdioProc) inputTaken(inputID, turnID string) {
	r.emit(&pb.SessionEvent{TurnId: turnID, Payload: &pb.SessionEvent_InputTakenId{InputTakenId: inputID}})
}

func (r *stdioProc) endTurn(id string, stopped bool) bool {
	failed := false
	if id != "" && r.active == id {
		failed = !stopped && r.promotableTurnID != id
		r.active, r.cancelling = "", false
	}
	bad := stopped || failed
	if bad && r.active == "" {
		r.promotableTurnID = ""
		for key, p := range r.pending {
			if p.turnID == id {
				r.resolvePending(key, p, pb.InteractionDisposition_INTERACTION_DISPOSITION_CANCELLED)
			}
		}
	}
	r.emit(&pb.SessionEvent{TurnId: id, Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{Stopped: stopped, Failed: failed}}})
	return bad
}

func (r *stdioProc) scope(id, item string, event *pb.ScopeLifecycleEvent) {
	if id == "" {
		return
	}
	r.emit(&pb.SessionEvent{TurnId: r.active, ScopeId: id, ItemId: item, Payload: &pb.SessionEvent_ScopeLifecycle{ScopeLifecycle: event}})
}

func (r *stdioProc) message(turn, scope, item, text string, role pb.MessageRole, partial bool) {
	if r.active != "" && turn == r.active && scope == "" && !partial && role == pb.MessageRole_MESSAGE_ROLE_ASSISTANT {
		r.promotableTurnID = r.active
	}
	event := &pb.MessageEvent{Text: text, Role: role, Partial: partial}
	r.emit(&pb.SessionEvent{TurnId: turn, ScopeId: scope, ItemId: item, Payload: &pb.SessionEvent_Message{Message: event}})
}

func (r *stdioProc) tool(turn, scope, item, name, summary, intent string, status pb.ToolCallStatus) {
	intent = toolLine(intent)
	if strings.EqualFold(intent, summary) {
		intent = ""
	}
	event := &pb.ToolCallEvent{ToolName: name, Summary: summary, Intent: intent, Status: status}
	r.emit(&pb.SessionEvent{TurnId: turn, ScopeId: scope, ItemId: item, Payload: &pb.SessionEvent_ToolCall{ToolCall: event}})
}

func (r *stdioProc) fail(err error) {
	if r.active != "" {
		r.promotableTurnID = ""
	}
	event := &pb.ErrorEvent{Code: ErrorCode(err), Message: TruncateUTF8(err.Error(), 64<<10)}
	r.emit(&pb.SessionEvent{TurnId: r.active, Payload: &pb.SessionEvent_Error{Error: event}})
}

var (
	errAlreadyCancelling = errors.New("already cancelling")
	errPromote           = errors.New("start after natural completion")
)

func (r *stdioProc) prepareSteerLocked(expectedTurnID string, settingsChanged bool) error {
	if r.hasBlockingPending() {
		return &RefusalError{pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "pending blocking interaction"}
	}
	if r.active == "" && r.promotableTurnID == expectedTurnID {
		return errPromote
	}
	if r.active != expectedTurnID || r.cancelling || settingsChanged {
		return &RefusalError{pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "steer requires the active, uncancelled turn and unchanged settings"}
	}
	return nil
}

// Only the interrupt that acquired the turn under the stdin lock can disarm it.
func (r *stdioProc) cancelTurn(expectedTurnID string, send func(arm func() error) error) error {
	armed := false
	err := send(func() error {
		if r.active != expectedTurnID {
			return &RefusalError{pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "turn is no longer active"}
		}
		if r.cancelling {
			return errAlreadyCancelling
		}
		r.cancelling, armed = true, true
		return nil
	})
	if errors.Is(err, errAlreadyCancelling) {
		return nil
	}
	if err != nil && armed {
		r.mu.Lock()
		if r.active == expectedTurnID {
			r.cancelling = false
		}
		r.mu.Unlock()
	}
	return err
}

func wrapStep(method string, err error) error {
	if err == nil || errors.Is(err, errPromote) || errors.Is(err, errAlreadyCancelling) {
		return err
	}
	return fmt.Errorf("%s: %w", method, err)
}

func (r *stdioProc) prePromptErr(err error) error {
	code := ErrorCode(err)
	if code == pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED || code == pb.RefusalCode_REFUSAL_CODE_SESSION_CLOSING {
		return err
	}
	if transportEnded(err) || r.life.Err() != nil {
		return &RefusalError{pb.RefusalCode_REFUSAL_CODE_SESSION_ENDED, err.Error()}
	}
	if code == pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR {
		return &RefusalError{pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, err.Error()}
	}
	return err
}

// Only the deadline while waiting for stdin proves no prompt bytes were sent.
func (r *stdioProc) writePrompt(ctx context.Context, prepare func() (object, error)) error {
	err := r.writeFrame(ctx, nil, prepare)
	if err == context.DeadlineExceeded {
		return r.prePromptErr(err)
	}
	return err
}

// Prepare under mu only after acquiring stdin. Never hold mu across I/O.
func (r *stdioProc) writeFrame(ctx context.Context, frame object, prepare ...func() (object, error)) error {
	select {
	case <-ctx.Done():
	case <-r.life.Done():
		return &RefusalError{pb.RefusalCode_REFUSAL_CODE_SESSION_CLOSING, "session is closing"}
	case r.writes <- struct{}{}:
		defer func() { <-r.writes }()
	}
	if err := ctx.Err(); err != nil {
		if err == context.Canceled {
			return &RefusalError{pb.RefusalCode_REFUSAL_CODE_SESSION_ENDED, err.Error()}
		}
		return err
	}
	if r.life.Err() != nil {
		return &RefusalError{pb.RefusalCode_REFUSAL_CODE_SESSION_CLOSING, "session is closing"}
	}
	var err error
	if len(prepare) > 0 {
		r.mu.Lock()
		frame, err = prepare[0]()
		r.mu.Unlock()
		if err != nil {
			return err
		}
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

func (r *stdioProc) reply(frame object) { r.work.Go(func() { _ = r.writeFrame(r.life, frame) }) }

func (r *stdioProc) call(ctx context.Context, method string, params object, after ...func(object) error) (object, error) {
	return r.callPrepared(ctx, nil, method, params, after...)
}

func (r *stdioProc) callPrepared(ctx context.Context, before func() error, method string, params object, after ...func(object) error) (object, error) {
	id := strconv.FormatUint(r.counter.Add(1), 10)
	done := make(chan error, 1)
	var result object
	r.calls.Store(id, func(m object, err error) {
		result = m
		if err == nil && len(after) > 0 {
			err = after[0](m)
		}
		done <- err
	})
	defer r.calls.Delete(id)
	if err := r.writeFrame(ctx, nil, func() (object, error) {
		if before != nil {
			if err := before(); err != nil {
				return nil, err
			}
		}
		return r.wrapCall(id, method, params), nil
	}); err != nil {
		return nil, wrapStep(method, err)
	}
	if err := r.awaitAck(ctx, done); err != nil {
		return nil, wrapStep(method, err)
	}
	return result, nil
}

func (r *stdioProc) awaitAck(ctx context.Context, ch <-chan error) error {
	var err error
	select {
	case err = <-ch:
		return err
	case <-r.read:
		err = io.EOF
	case <-ctx.Done():
		err = ctx.Err()
	}
	// The scanner may have delivered a definitive reply just before EOF.
	select {
	case err = <-ch:
		return err
	default:
		return err
	}
}

func (r *stdioProc) resolveCall(id any, body object, err error) {
	if cb, ok := r.calls.LoadAndDelete(fmt.Sprint(id)); ok {
		cb.(func(object, error))(body, err)
	}
}

func (r *stdioProc) resolveRPC(m object, unauthCode float64) bool {
	if m["id"] == nil || m["method"] != nil {
		return false
	}
	body := obj(m["result"])
	var err error
	if fault := m["error"]; fault != nil {
		body = obj(fault) // Keep the structured RPC code for prompt callbacks.
		code := pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR
		if unauthCode != 0 && num(body["code"]) == unauthCode {
			code = pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED
		}
		err = &RefusalError{code, jsonText(fault)}
	}
	r.resolveCall(m["id"], body, err)
	return true
}

func rpcCall(id, method string, params object) object {
	return object{"jsonrpc": "2.0", "id": id, "method": method, "params": params}
}

const maxFrameBytes = 32 << 20

func (r *stdioProc) scan(out io.Reader, onFrame func(object)) {
	s := bufio.NewScanner(out)
	s.Buffer(make([]byte, 64<<10), maxFrameBytes) // replayed image inputs can exceed the initial buffer
	var err error
	for s.Scan() {
		line := bytes.TrimSpace(s.Bytes())
		if len(line) == 0 {
			continue
		}
		if line[0] != '{' {
			r.diag.WriteLine(line)
			continue
		}
		var m object
		if m, err = decodeSingleObject(s.Bytes()); err != nil {
			r.diag.WriteLine(line)
			break
		}
		r.mu.Lock()
		onFrame(m)
		rejected := r.openErr != nil
		r.mu.Unlock()
		if rejected {
			break
		}
	}
	if err := errors.Join(err, s.Err()); err != nil {
		r.mu.Lock()
		r.fail(err)
		r.mu.Unlock()
		r.halt()
	}
}

func (r *stdioProc) unsupported(m object) {
	if m["id"] != nil {
		r.reply(object{"jsonrpc": "2.0", "id": m["id"], "error": object{"code": -32601, "message": "unsupported method: " + str(m["method"])}})
	}
}

func rpcResult(id any) func(object) object {
	return func(body object) object { return object{"jsonrpc": "2.0", "id": id, "result": body} }
}

func answerFrame(cancel object, encode answerFunc, wrap func(object) object) answerFunc {
	return func(a *pb.InteractionAnswer) (object, error) {
		if a.GetCancel() {
			return wrap(cancel), nil
		}
		body, err := encode(a)
		if err != nil {
			return nil, &RefusalError{pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, err.Error()}
		}
		return wrap(body), nil
	}
}

func (r *stdioProc) ask(id any, i *pb.Interaction, respond answerFunc) {
	key := fmt.Sprintf("%d:%d", r.incarnation, r.counter.Add(1))
	i.ProviderRequestId, i.SessionId, i.CreatedAtUnixMs = key, r.sessionID, time.Now().UnixMilli()
	// Reserve room for framing and the session's pending inputs.
	if proto.Size(i)+len(r.sessionID)+len(r.active)+(64<<10) > 16<<20 {
		frame, _ := respond(&pb.InteractionAnswer{Kind: &pb.InteractionAnswer_Cancel{Cancel: true}})
		r.reply(frame)
		r.fail(errors.New("provider interaction exceeds 16 MiB"))
		return
	}
	r.pending[key] = pendingReq{raw: jsonText(id), respond: respond, blocking: i.IsBlocking, turnID: r.active}
	r.emit(&pb.SessionEvent{TurnId: r.active, Payload: &pb.SessionEvent_InteractionOpened{InteractionOpened: i}})
}

func (r *stdioProc) hasBlockingPending() bool {
	for _, p := range r.pending {
		if p.blocking {
			return true
		}
	}
	return false
}

func (r *stdioProc) resolvePending(id string, p pendingReq, d pb.InteractionDisposition) {
	delete(r.pending, id)
	e := &pb.InteractionResolvedEvent{ProviderRequestId: id, Disposition: d}
	r.emit(&pb.SessionEvent{TurnId: p.turnID, Payload: &pb.SessionEvent_InteractionResolved{InteractionResolved: e}})
}

func (r *stdioProc) resolved(raw any, d pb.InteractionDisposition) {
	if raw == nil {
		return
	}
	encoded := jsonText(raw)
	for id, p := range r.pending {
		if p.raw == encoded {
			r.resolvePending(id, p, d)
		}
	}
}

func (r *stdioProc) Answer(ctx context.Context, id string, a *pb.InteractionAnswer) error {
	// Claim the request only when its reply owns stdin. A provider may announce
	// resolution as soon as it reads the reply, before the write itself returns.
	return r.writeFrame(ctx, nil, func() (object, error) {
		if p, ok := r.pending[id]; ok {
			frame, err := p.respond(a)
			if err == nil {
				delete(r.pending, id)
			}
			return frame, err
		}
		return nil, &RefusalError{pb.RefusalCode_REFUSAL_CODE_INTERACTION_NOT_PENDING, "interaction is no longer pending"}
	})
}

type permissionChoice struct {
	id, label, kind string
	reply           object
}

func permission(p *pb.PermissionPrompt, choices []permissionChoice, cancel object, wrap func(object) object) (*pb.Interaction, answerFunc) {
	p.RawInputJson = TruncateUTF8(p.RawInputJson, 16<<10)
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
	return i, answerFrame(cancel, func(a *pb.InteractionAnswer) (object, error) {
		for _, c := range choices {
			if c.id == a.GetPermissionOptionId() {
				return c.reply, nil
			}
		}
		return nil, fmt.Errorf("unknown permission option %q", a.GetPermissionOptionId())
	}, wrap)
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

func form(id any, schema object, message string, agyCompanion bool) (*pb.Interaction, answerFunc) {
	prompt := &pb.QuestionPrompt{Message: message}
	props := obj(schema["properties"])
	companion := func(key string) bool { return agyCompanion && obj(props[key+"_other"])["type"] == "string" }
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
	return i, answerFrame(object{"action": "cancel"}, func(a *pb.InteractionAnswer) (object, error) {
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
	}, rpcResult(id))
}

func ReadQuota(ctx context.Context, p Profile) (*pb.UsageReading, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	switch p.Provider {
	case pb.Provider_PROVIDER_CODEX:
		return codexQuota(ctx, p)
	case pb.Provider_PROVIDER_CLAUDE:
		return claudeQuota(ctx, p)
	default:
		return agyQuota(ctx, p)
	}
}

func decodeSingleObject(raw []byte) (object, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m object
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	if m == nil || dec.Decode(&struct{}{}) != io.EOF {
		return nil, errors.New("expected a single JSON object")
	}
	return m, nil
}

func decimal(v any) (*big.Rat, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return nil, false
	}
	return new(big.Rat).SetString(string(n))
}

func ratToMilliPercent(used *big.Rat) int32 {
	if used.Cmp(big.NewRat(100, 1)) >= 0 {
		return 100_000
	}
	scaled := new(big.Rat).Mul(used, big.NewRat(1000, 1))
	scaled.Add(scaled, big.NewRat(1, 2))
	// Rounding alone must never mark an account exhausted.
	return int32(min(99_999, new(big.Int).Quo(scaled.Num(), scaled.Denom()).Int64()))
}

func parseMilliPercent(v any) (int32, error) {
	r, ok := decimal(v)
	if !ok || r.Sign() < 0 {
		return 0, errors.New("invalid used percentage")
	}
	return ratToMilliPercent(r), nil
}

func parseRemainingFraction(v any) (int32, error) {
	f, ok := decimal(v)
	if !ok || f.Cmp(big.NewRat(1, 1)) > 0 {
		return 0, errors.New("invalid remaining fraction")
	}
	used := new(big.Rat).Sub(big.NewRat(1, 1), f)
	return ratToMilliPercent(used.Mul(used, big.NewRat(100, 1))), nil
}

const maxResetSec = 253_402_300_799

var strictRFC3339 = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}[Tt]\d{2}:\d{2}:\d{2}(\.\d+)?([Zz]|[+-]([01]\d|2[0-3]):[0-5]\d)$`)

func parseResetRFC3339(s string) int64 {
	parts := strictRFC3339.FindStringSubmatch(s)
	if parts == nil {
		return 0
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return 0
	}
	ms := t.UnixMilli()
	// Inspect even the digits beyond time.Parse's nanosecond precision.
	if fraction := parts[1]; len(fraction) > 4 && strings.ContainsAny(fraction[4:], "123456789") {
		ms++
	}
	return max(0, ms)
}

func parseResetUnixSec(v any) int64 {
	sec, ok := decimal(v)
	if !ok || sec.Cmp(big.NewRat(1, 1)) < 0 || sec.Cmp(big.NewRat(maxResetSec, 1)) > 0 {
		return 0
	}
	ms := sec.Mul(sec, big.NewRat(1000, 1))
	one := big.NewInt(1)
	n := new(big.Int).Sub(ms.Num(), one)
	return 1 + n.Quo(n, ms.Denom()).Int64()
}

func normalizeToolName(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	if strings.HasPrefix(name, "mcp__") {
		return "mcp"
	}
	switch name {
	case "shell", "run", "execute", "terminal", "run_command", "exec_command":
		return "bash"
	case "read_file", "view_file", "imageview":
		return "read"
	case "write", "write_file", "apply_patch", "replace", "multiedit", "notebookedit", "delete", "move",
		"write_to_file", "edit_file", "replace_file_content", "multi_replace_file_content":
		return "edit"
	case "call_mcp_tool":
		return "mcp"
	case "grep_search", "search", "toolsearch":
		return "grep"
	case "find", "find_by_name":
		return "glob"
	case "fetch", "webfetch", "websearch", "search_web", "read_url_content":
		return "web"
	case "task", "spawn_agent":
		return "agent"
	case "permissions":
		return "perms"
	}
	fields := strings.Fields(name)
	if len(fields) == 0 {
		return "tool"
	}
	return strings.ToValidUTF8(fields[0][:min(len(fields[0]), 32)], "")
}

const singleQuoted = `'(?:[^']|'\\'')*'`

func toolLine(s string) string {
	return strings.TrimRight(TruncateUTF8(strings.Join(strings.Fields(s), " "), 160), " ")
}

func mcpSummary(server, tool string) string {
	server, tool = strings.TrimSpace(server), strings.TrimSpace(tool)
	if server == "" || tool == "" {
		return ""
	}
	return toolLine(server + "/" + tool)
}

func hasParent(path string) bool {
	return slices.Contains(strings.Split(path, "/"), "..")
}

func (r *stdioProc) displayPath(path string) string {
	path = strings.TrimSpace(path)
	if !filepath.IsAbs(path) || hasParent(path) {
		return path
	}
	path = filepath.Clean(path)
	// Cleaning a raw base containing .. can cross a symlink into a different tree.
	for _, base := range []struct{ dir, prefix string }{
		{r.resolvedCWD, ""}, {r.cwd, ""}, {r.resolvedHomeDir, "~"}, {r.homeDir, "~"},
	} {
		if hasParent(base.dir) {
			continue
		}
		rel, err := filepath.Rel(base.dir, path)
		if err == nil && filepath.IsLocal(rel) && (rel != "." || base.prefix == "~") {
			return filepath.Join(base.prefix, rel)
		}
	}
	return path
}

func (r *stdioProc) summarizeInput(input object) string {
	return toolLine(r.inputSummary(input, false))
}

func (r *stdioProc) inputSummary(input object, structuredOnly bool) string {
	if len(input) == 0 {
		return ""
	}
	for _, key := range []string{"command", "cmd", "CommandLine"} {
		if s := str(input[key]); strings.TrimSpace(s) != "" {
			return s
		}
	}
	for _, key := range []string{"file_path", "path", "Path", "TargetFile", "AbsolutePath", "SearchPath", "DirectoryPath"} {
		if path := r.displayPath(str(input[key])); path != "" {
			return path
		}
	}
	for _, key := range []string{"pattern", "query", "url", "Query", "Url"} {
		if s := str(input[key]); strings.TrimSpace(s) != "" {
			return s
		}
	}
	switch changes := input["changes"].(type) {
	case []any:
		var paths []string
		for _, change := range changes {
			if path := cmp.Or(r.displayPath(str(change)), r.inputSummary(obj(change), structuredOnly)); path != "" {
				paths = append(paths, path)
			}
		}
		if len(paths) > 0 {
			return strings.Join(paths, ", ")
		}
	case map[string]any:
		if len(changes) > 0 {
			paths := slices.Sorted(maps.Keys(changes))
			for i, path := range paths {
				paths[i] = r.displayPath(path)
			}
			return strings.Join(paths, ", ")
		}
	}
	for _, key := range []string{"rawInput", "input", "arguments"} {
		if s := r.inputSummary(obj(input[key]), structuredOnly); s != "" {
			return s
		}
	}
	if structuredOnly {
		return ""
	}
	for _, key := range []string{"title", "description", "reason", "prompt"} {
		if s := str(input[key]); strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}
