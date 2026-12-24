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
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	"github.com/NielsdaWheelz/skid2/internal/wire"
	"google.golang.org/protobuf/proto"
)

type Profile struct {
	Key, Label, Home, Binary string
	Provider                 pb.Provider
	Journal                  func(int) (func(), error)
}

type ControlEndpoint struct{ Binary, HubURL string }

type StartConfig struct {
	SessionID, CWD, HomeDir, Model, Effort, ResumeNativeId string
	Run                                                    int64
	Profile                                                Profile
	Control                                                ControlEndpoint
	OnBind                                                 func(string) error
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
	_, err = f.Readdirnames(1)
	_ = f.Close()
	if err != nil && !errors.Is(err, io.EOF) {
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

type Input struct {
	ID, Text, Model string
	Effort          *string
	Attachments     []StagedAttachment
}

type Run interface {
	Events() <-chan []*pb.SessionEvent
	Submit(context.Context, Input) error
	Cancel(context.Context, string) error
	Answer(context.Context, string, *pb.InteractionAnswer) error
	Close()
}

type ProbeResult struct {
	Models              []*pb.ModelInfo
	Usage               *pb.UsageReading
	ModelsErr, UsageErr error
}

// ResolveHome uses the validated provider's environment unless configured explicitly.
func ResolveHome(provider pb.Provider, configured string) (string, error) {
	key := map[pb.Provider]string{pb.Provider_PROVIDER_CODEX: codexHomeEnv, pb.Provider_PROVIDER_CLAUDE: claudeHomeEnv, pb.Provider_PROVIDER_AGY: agyHomeEnv}[provider]
	home := cmp.Or(configured, os.Getenv(key))
	if home == "" {
		base, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		home = filepath.Join(base, map[pb.Provider]string{pb.Provider_PROVIDER_CLAUDE: ".claude", pb.Provider_PROVIDER_CODEX: ".codex"}[provider])
	}
	return filepath.Abs(home)
}

type reported struct{ error }

func (e reported) Unwrap() error { return e.error }
func Proven(err error) bool {
	_, sent := errors.AsType[reported](err)
	return !sent && ErrorCode(err) != pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR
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

func Open(ctx context.Context, c StartConfig) (Run, error) {
	switch c.Profile.Provider {
	case pb.Provider_PROVIDER_CODEX:
		return codexOpen(ctx, c)
	case pb.Provider_PROVIDER_CLAUDE:
		return claudeOpen(ctx, c)
	case pb.Provider_PROVIDER_AGY:
		return agyOpen(ctx, c)
	default:
		return nil, invalid("unknown provider")
	}
}

func (p Profile) probeConfig() StartConfig { return StartConfig{Profile: p, CWD: os.TempDir()} }

func addEffort(m *pb.ModelInfo, effort string) {
	if effort != "" && !slices.Contains(m.Efforts, effort) {
		m.Efforts = append(m.Efforts, effort)
	}
}

func Probe(ctx context.Context, p Profile) (q ProbeResult) {
	switch p.Provider {
	case pb.Provider_PROVIDER_CODEX:
		r, err := codexStart(ctx, p.probeConfig())
		if err != nil {
			return ProbeResult{ModelsErr: err, UsageErr: err}
		}
		defer r.stop()
		q.Models, q.ModelsErr = r.models(ctx)
		q.Usage, q.UsageErr = r.quota(ctx)
	case pb.Provider_PROVIDER_CLAUDE:
		r, init, err := claudeInit(ctx, p.probeConfig(), []string{"--no-session-persistence"}, "")
		if err != nil {
			return ProbeResult{ModelsErr: err, UsageErr: err}
		}
		defer r.stop()
		q.Models = parseClaudeModels(arr(init["models"]))
		q.Usage, q.UsageErr = r.quota(ctx)
	case pb.Provider_PROVIDER_AGY:
		q.Models, q.ModelsErr = agyModels(ctx, p)
		q.Usage, q.UsageErr = agyQuota(ctx, p)
	}
	if q.ModelsErr == nil && len(q.Models) == 0 {
		q.ModelsErr = errors.New("provider returned no models")
	}
	return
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
	unset = append(unset, strings.Fields("SKID_SESSION_ID SKID_HUB_URL SKID_SESSION_TOKEN OPENAI_API_KEY OPENAI_BASE_URL CODEX_API_KEY OPENAI_ORG_ID OPENAI_PROJECT_ID CODEX_ACCESS_TOKEN ANTHROPIC_FOUNDRY_API_KEY "+
		"AGY_ADC_AUTH GEMINI_API_KEY GOOGLE_API_KEY GOOGLE_APPLICATION_CREDENTIALS GOOGLE_GENAI_USE_VERTEXAI GOOGLE_GENAI_USE_ENTERPRISE GOOGLE_GEMINI_BASE_URL "+
		claudeAuth+" "+claudeProviders+" ANTHROPIC_BASE_URL ANTHROPIC_CUSTOM_HEADERS")...)
	cmd.Env = slices.DeleteFunc(cmd.Environ(), func(s string) bool { key, _, _ := strings.Cut(s, "="); return slices.Contains(unset, key) })
	cmd.Env = append(cmd.Env, env...)
	if c.Profile.Home != "" {
		cmd.Env = append(cmd.Env, homeKey+"="+c.Profile.Home)
	}
	if c.Control.Binary != "" {
		cmd.Env = append(cmd.Env, "SKID_SESSION_ID="+c.SessionID, "SKID_HUB_URL="+c.Control.HubURL)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Darwin has no Pdeathsig field.
	if sig := reflect.ValueOf(cmd.SysProcAttr).Elem().FieldByName("Pdeathsig"); sig.IsValid() {
		sig.Set(reflect.ValueOf(syscall.Signal(syscall.SIGKILL)))
	}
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

func invalid(msg string) error {
	return &RefusalError{pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, msg}
}

func inputBlocks(msg Input, imageBlock func(StagedAttachment) object) []object {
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

type agentCall struct{ itemID, turnID string }

func (a *agentCall) origin() string {
	if a == nil {
		return ""
	}
	return a.turnID
}

type block struct {
	item string
	role pb.MessageRole
}

type stdioProc struct {
	sessionID, nativeID, resumeID, cwd, homeDir string
	onBind                                      func(string) error
	run, seq                                    int64
	life                                        context.Context
	halt                                        context.CancelFunc
	done, read                                  chan struct{}
	in                                          io.Writer
	writes                                      chan struct{}
	counter                                     atomic.Uint64
	calls                                       sync.Map
	diag                                        diagBuf
	mu                                          sync.Mutex
	openErr                                     error
	exitReason, active                          string
	cancelling                                  bool
	pending                                     map[string]pendingReq
	agentCalls                                  map[string]*agentCall
	offsets                                     map[block]uint64
	events                                      chan []*pb.SessionEvent
	wrapCall                                    func(string, string, object) object
}

// Register every process immediately after fork, including short-lived probes.
func (p Profile) start(cmd *exec.Cmd) (func(), error) {
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	if p.Journal == nil {
		return func() {}, nil
	}
	remove, err := p.Journal(cmd.Process.Pid)
	if err != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	return remove, err
}

func (r *stdioProc) spawn(ctx context.Context, c StartConfig, binary, homeKey string, argv, env, unset []string,
	onFrame func(object), wrapCall func(string, string, object) object, stdoutTap, stderrTap io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	life, halt := context.WithCancel(context.Background())
	cmd := command(life, c, binary, homeKey, argv, env, unset)
	*r = stdioProc{sessionID: c.SessionID, resumeID: c.ResumeNativeId, run: c.Run, onBind: c.OnBind, cwd: c.CWD, homeDir: c.HomeDir,
		life: life, halt: halt, done: make(chan struct{}), read: make(chan struct{}), writes: make(chan struct{}, 1),
		events: make(chan []*pb.SessionEvent, 1), pending: map[string]pendingReq{}, agentCalls: map[string]*agentCall{}, offsets: map[block]uint64{}, wrapCall: wrapCall}
	out, feed := io.Pipe()
	cmd.Stdout, cmd.Stderr = feed, &r.diag
	if stdoutTap != nil {
		cmd.Stdout = io.MultiWriter(stdoutTap, feed)
	}
	if stderrTap != nil {
		cmd.Stderr = io.MultiWriter(&r.diag, stderrTap)
	}
	in, err := cmd.StdinPipe()
	var remove func()
	if err == nil {
		cmd.Cancel = func() error { _ = in.Close(); return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
		remove, err = c.Profile.start(cmd)
	}
	if err != nil {
		halt()
		_ = out.Close()
		if cmd.Process != nil {
			_ = cmd.Wait()
		}
		return &RefusalError{pb.RefusalCode_REFUSAL_CODE_SPAWN_FAILED, err.Error()}
	}
	pid := cmd.Process.Pid
	r.in = in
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
		r.writes <- struct{}{}
		<-r.writes
		remove()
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
	if r.sessionID == "" || r.nativeID != "" {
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

func (r *stdioProc) stop()                             { r.halt(); <-r.done }
func (r *stdioProc) Close()                            { r.stop() }
func (r *stdioProc) Events() <-chan []*pb.SessionEvent { return r.events }

func (r *stdioProc) emit(e *pb.SessionEvent) {
	if err := wire.NormalizeEvent(e); err != nil {
		r.fail("", err)
		return
	}
	r.enqueue(e)
}

// Only producers hold mu. Taking the slot guarantees room to return it.
func (r *stdioProc) enqueue(e *pb.SessionEvent) {
	r.seq++
	e.WorkerSeq, e.SessionId, e.Run, e.TsUnixMs = r.seq, r.sessionID, r.run, time.Now().UnixMilli()
	var batch []*pb.SessionEvent
	select {
	case batch = <-r.events:
	default:
	}
	if m := e.GetMessage(); m != nil && m.PartialOffset != nil {
		for j := len(batch) - 1; j >= 0; j-- {
			old := batch[j]
			prev := old.GetMessage()
			if old.ItemId == e.ItemId && prev.GetRole() == m.Role && old.TurnId == e.TurnId {
				if prev.PartialOffset != nil {
					if *m.PartialOffset == *prev.PartialOffset+uint64(len(prev.Text)) {
						prev.Text += m.Text
						batch = append(batch[:j], batch[j+1:]...)
						e.Payload = old.Payload
					} else {
						r.events <- batch
						return
					}
				}
				break
			}
		}
	}
	r.events <- append(batch, e)
}
func (r *stdioProc) bind(id string) error {
	if id == "" || r.resumeID == "" && len(id) > wire.Ident || r.resumeID != "" && r.resumeID != id {
		return invalid("invalid native session id " + id)
	}
	if r.onBind != nil {
		if err := r.onBind(id); err != nil {
			return err
		}
	}
	r.nativeID = id
	if r.resumeID != "" {
		id = ""
	}
	r.emit(&pb.SessionEvent{Payload: &pb.SessionEvent_NativeIdBound{NativeIdBound: &pb.NativeIdBoundEvent{NativeId: id}}})
	return nil
}
func (r *stdioProc) startTurn(id string) {
	r.active = id
	r.emit(&pb.SessionEvent{TurnId: id, Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{Started: true}}})
}
func (r *stdioProc) inputTaken(id, turn string) {
	r.emit(&pb.SessionEvent{TurnId: turn, Payload: &pb.SessionEvent_InputTaken{InputTaken: &pb.InputTakenEvent{SubmissionId: id}}})
}
func (r *stdioProc) refuse(id, reason string) {
	r.emit(&pb.SessionEvent{Payload: &pb.SessionEvent_InputRefused{InputRefused: &pb.InputRefusedEvent{SubmissionId: id, Reason: reason}}})
}
func (r *stdioProc) endTurn(id string, stopped bool, err error) {
	if err != nil {
		r.fail(id, err)
	}
	if r.active == id {
		r.active, r.cancelling = "", false
		clear(r.offsets)
	}
	if stopped || err != nil {
		for key, p := range r.pending {
			if p.turnID == id {
				r.resolvePending(key, p, pb.InteractionDisposition_INTERACTION_DISPOSITION_CANCELLED)
			}
		}
	}
	r.emit(&pb.SessionEvent{TurnId: id, Payload: &pb.SessionEvent_TurnLifecycle{TurnLifecycle: &pb.TurnLifecycleEvent{Stopped: stopped, Failed: err != nil}}})
}

func (r *stdioProc) message(turn, item, text string, role pb.MessageRole, partial bool) {
	m := &pb.MessageEvent{Role: role, Text: text}
	k := block{item, role}
	if partial {
		off := r.offsets[k]
		r.offsets[k] = min(wire.Body+1, off+uint64(len(text)))
		if r.offsets[k] > wire.Body {
			return
		}
		m.PartialOffset = &off
	} else {
		delete(r.offsets, k)
	}
	r.emit(&pb.SessionEvent{TurnId: turn, ItemId: item, Payload: &pb.SessionEvent_Message{Message: m}})
}

const (
	progress  = pb.ToolCallStatus_TOOL_CALL_STATUS_IN_PROGRESS
	completed = pb.ToolCallStatus_TOOL_CALL_STATUS_COMPLETED
	failed    = pb.ToolCallStatus_TOOL_CALL_STATUS_FAILED
	stopped   = pb.ToolCallStatus_TOOL_CALL_STATUS_STOPPED
	assistant = pb.MessageRole_MESSAGE_ROLE_ASSISTANT
	thought   = pb.MessageRole_MESSAGE_ROLE_THOUGHT
)

func (r *stdioProc) tool(turn, item, name, summary, intent string, status pb.ToolCallStatus) {
	if strings.EqualFold(wire.Title(intent), wire.Title(summary)) {
		intent = ""
	}
	t := &pb.ToolCallEvent{ToolName: name, Summary: summary, Intent: intent, Status: status}
	r.emit(&pb.SessionEvent{TurnId: turn, ItemId: item, Payload: &pb.SessionEvent_ToolCall{ToolCall: t}})
}
func (r *stdioProc) usage(turn string, used, size int64) {
	if used >= 0 && size >= 0 {
		r.emit(&pb.SessionEvent{TurnId: turn, Payload: &pb.SessionEvent_UsageUpdated{UsageUpdated: &pb.UsageUpdatedEvent{ContextUsed: used, ContextSize: size}}})
	}
}

func (r *stdioProc) agentByID(id string) *agentCall {
	if id == "" {
		return nil
	}
	return r.agentCalls[id]
}

func (r *stdioProc) agent(id, turn, label string) *agentCall {
	if a := r.agentByID(id); a != nil {
		return a
	}
	a := &agentCall{id, turn}
	if id != "" {
		r.agentCalls[id] = a
	}
	r.tool(turn, id, "agent", label, "", progress)
	return a
}
func (r *stdioProc) finishAgent(a *agentCall, status pb.ToolCallStatus) {
	if a != nil && a.itemID != "" {
		r.tool(a.turnID, a.itemID, "agent", "", "", status)
		a.itemID = ""
	}
}
func (r *stdioProc) fail(turn string, err error) {
	r.emit(&pb.SessionEvent{TurnId: turn, Payload: &pb.SessionEvent_Error{Error: &pb.ErrorEvent{Code: ErrorCode(err), Message: err.Error()}}})
}

var errAlreadyCancelling = errors.New("already cancelling")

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
	if err == nil || errors.Is(err, errAlreadyCancelling) {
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
		return invalid(err.Error())
	}
	return err
}

type prepareFrame func() (object, error)

func (r *stdioProc) writePrompt(ctx context.Context, prepare prepareFrame, after func(bool)) error {
	err := r.writeFrame(ctx, prepare, after)
	if err == context.DeadlineExceeded {
		return r.prePromptErr(err)
	}
	return err
}

// A frame owns stdin through publication, but never holds mu across I/O.
func (r *stdioProc) writeFrame(ctx context.Context, prepare prepareFrame, afterWrite func(bool)) error {
	select {
	case <-ctx.Done():
	case <-r.life.Done():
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
		return &RefusalError{pb.RefusalCode_REFUSAL_CODE_SESSION_CLOSING, "session closing"}
	}

	r.mu.Lock()
	frame, err := prepare()
	r.mu.Unlock()
	if err != nil {
		return err
	}
	b, err := json.Marshal(frame)
	n := 0
	if err == nil {
		stop := context.AfterFunc(ctx, r.halt)
		n, err = r.in.Write(append(b, '\n'))
		stop()
	}
	if err != nil {
		r.halt()
	}
	if afterWrite != nil {
		afterWrite(err == nil)
	}
	if err == nil {
		return nil
	}
	if n == 0 {
		return writeRefusal{err, r.prePromptErr(err)}
	}
	return fmt.Errorf("wrote %d bytes: %w", n, err)
}

type writeRefusal struct {
	error
	refusal error
}

func (e writeRefusal) Unwrap() []error { return []error{e.refusal, e.error} }
func fixed(m object) prepareFrame      { return func() (object, error) { return m, nil } }
func (r *stdioProc) reply(m object)    { go func() { _ = r.writeFrame(r.life, fixed(m), nil) }() }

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
	err := r.writeFrame(ctx, func() (object, error) {
		if before != nil {
			if err := before(); err != nil {
				return nil, err
			}
		}
		return r.wrapCall(id, method, params), nil
	}, nil)
	if err == nil {
		err = r.awaitAck(ctx, done)
	}
	if err != nil {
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

const maxFrameBytes = wire.Body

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
		r.fail(r.active, err)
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

func (r *stdioProc) ask(rawID any, turn string, raw *pb.Interaction, respond answerFunc) {
	i := proto.CloneOf(raw)
	key := fmt.Sprintf("%d:%d", r.run, r.counter.Add(1))
	i.ProviderRequestId = key
	permissions := map[string]string{}
	for j, p := range i.GetPermission().GetOptions() {
		id := "p" + strconv.Itoa(j)
		permissions[id], p.OptionId = p.OptionId, id
	}
	questions := map[string]string{}
	options := map[[2]string]string{}
	for j, q := range i.GetQuestion().GetItems() {
		id := "q" + strconv.Itoa(j)
		questions[id], q.Id = q.Id, id
		for k, o := range q.Options {
			local := "o" + strconv.Itoa(k)
			options[[2]string{id, local}], o.Value = o.Value, local
		}
	}
	e := &pb.SessionEvent{TurnId: turn, Payload: &pb.SessionEvent_InteractionOpened{InteractionOpened: i}}
	if err := wire.NormalizeEvent(e); err != nil || proto.Size(i) > wire.Interaction {
		frame, _ := respond(&pb.InteractionAnswer{Kind: &pb.InteractionAnswer_Cancel{Cancel: true}})
		r.reply(frame)
		r.fail(turn, cmp.Or(err, errors.New("provider interaction exceeds 15 MiB")))
		return
	}
	translate := func(a *pb.InteractionAnswer) (object, error) {
		a = proto.CloneOf(a)
		if p, ok := a.GetKind().(*pb.InteractionAnswer_PermissionOptionId); ok {
			v, ok := permissions[p.PermissionOptionId]
			if !ok {
				return nil, invalid("unknown permission option")
			}
			p.PermissionOptionId = v
		}
		if q := a.GetQuestionAnswers(); q != nil {
			answers := map[string]*pb.QuestionAnswer{}
			for id, v := range q.Answers {
				name, ok := questions[id]
				if !ok {
					return nil, invalid("unknown question")
				}
				for j, k := range v.SelectedOptionIds {
					value, ok := options[[2]string{id, k}]
					if !ok {
						return nil, invalid("unknown question option")
					}
					v.SelectedOptionIds[j] = value
				}
				answers[name] = v
			}
			q.Answers = answers
		}
		return respond(a)
	}
	r.pending[key] = pendingReq{jsonText(rawID), translate, i.IsBlocking, turn}
	r.enqueue(e)
}
func values(a *pb.QuestionAnswer) []string {
	v := append([]string{}, a.GetSelectedOptionIds()...)
	if a != nil && a.OtherText != nil {
		return append(v, *a.OtherText)
	}
	return v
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
	return r.writeFrame(ctx, func() (object, error) {
		if p, ok := r.pending[id]; ok {
			frame, err := p.respond(a)
			if err == nil {
				delete(r.pending, id)
			}
			return frame, err
		}
		return nil, &RefusalError{pb.RefusalCode_REFUSAL_CODE_INTERACTION_NOT_PENDING, "interaction is no longer pending"}
	}, nil)
}

type permissionChoice struct {
	id, label, kind string
	reply           object
}

func permission(p *pb.PermissionPrompt, choices []permissionChoice, cancel object, wrap func(object) object) (*pb.Interaction, answerFunc) {
	permissionLabels := map[pb.PermissionOptionKind]string{
		pb.PermissionOptionKind_PERMISSION_OPTION_KIND_ALLOW_ONCE: "allow once", pb.PermissionOptionKind_PERMISSION_OPTION_KIND_ALLOW_ALWAYS: "always allow",
		pb.PermissionOptionKind_PERMISSION_OPTION_KIND_REJECT_ONCE: "deny once", pb.PermissionOptionKind_PERMISSION_OPTION_KIND_REJECT_ALWAYS: "always deny",
	}
	for _, c := range choices {
		raw := pb.PermissionOptionKind(pb.PermissionOptionKind_value["PERMISSION_OPTION_KIND_"+strings.ToUpper(c.kind)])
		label := cmp.Or(wire.Title(c.label), permissionLabels[raw], "choose")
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
	value, ok := o["const"].(string)
	if !ok {
		value = label
	}
	return &pb.QuestionOption{Label: label, Value: value, Description: str(o["description"])}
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
	consumed := map[string]bool{}
	items := map[string]*pb.QuestionItem{}
	for _, key := range slices.Sorted(maps.Keys(props)) {
		if consumed[key] {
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
		other := obj(props[key+"_other"])
		if agyCompanion && len(item.Options) > 0 && other["type"] == "string" && other["enum"] == nil && other["oneOf"] == nil && other["anyOf"] == nil {
			consumed[key+"_other"] = true
		}
		item.AllowOther = len(item.Options) == 0 || consumed[key+"_other"]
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
			item, selected := items[key], answer.GetSelectedOptionIds()
			if item == nil || !item.MultiSelect && len(selected) > 1 || answer.OtherText != nil && !item.AllowOther {
				return nil, fmt.Errorf("invalid form value for %q", key)
			}
			if len(item.Options) == 0 {
				selected = values(answer)
			} else if answer.OtherText != nil {
				content[key+"_other"] = *answer.OtherText
			}
			if !item.MultiSelect && len(selected) == 0 && answer.OtherText == nil {
				return nil, errors.New("empty form answer")
			}
			if item.MultiSelect {
				content[key] = append([]string{}, selected...)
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

func decimal(v any) (float64, bool) {
	n, ok := v.(json.Number)
	f, err := n.Float64()
	return f, ok && err == nil
}
func percent(f float64, exhausted bool) int32 {
	if exhausted {
		return 100000
	}
	return int32(min(99999, math.Round(math.Nextafter(f, math.Inf(1)))))
}
func parseMilliPercent(v any) (int32, error) {
	f, ok := decimal(v)
	if !ok || f < 0 {
		return 0, errors.New("invalid used percentage")
	}
	return percent(f*1000, f >= 100), nil
}
func parseRemainingFraction(v any) (int32, error) {
	f, ok := decimal(v)
	if !ok || f > 1 {
		return 0, errors.New("invalid remaining fraction")
	}
	return percent(100000-f*100000, f <= 0), nil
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
	if !ok || sec < 1 || sec > maxResetSec || sec == maxResetSec && strings.ContainsAny(strings.TrimRight(fmt.Sprint(v), "0"), ".") {
		return 0
	}
	return int64(math.Ceil(sec * 1000))
}

func (r *stdioProc) path(s string) string {
	if p, ok := strings.CutPrefix(s, r.cwd+"/"); ok && r.cwd != "" {
		return p
	}
	if p, ok := strings.CutPrefix(s, r.homeDir+"/"); ok && r.homeDir != "" {
		return "~/" + p
	}
	return s
}
func mcpSummary(server, tool string) string {
	server, tool = strings.TrimSpace(server), strings.TrimSpace(tool)
	if server == "" || tool == "" {
		return ""
	}
	return server + "/" + tool
}
