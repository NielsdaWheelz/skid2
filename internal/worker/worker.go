// Package worker owns the provider processes on one host.
package worker

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"
	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	"github.com/NielsdaWheelz/skid2/gen/skid/v1/skidv1connect"
	"github.com/NielsdaWheelz/skid2/internal/driver"
	"github.com/NielsdaWheelz/skid2/internal/wire"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

type probe struct {
	done     chan struct{}
	resolved string
	err      error
}

type key struct {
	id  string
	run int64
}
type worker struct {
	ctx                         context.Context
	host, root, homeDir, bootID string
	boot                        int64
	control                     driver.ControlEndpoint
	client                      skidv1connect.WorkerServiceClient
	profiles                    map[string]driver.Profile
	wg                          sync.WaitGroup
	mu                          sync.Mutex
	probes                      map[string]*probe
	runs                        map[key]*session
}
type session struct {
	ctx                       context.Context
	cancel                    context.CancelFunc
	profileKey, nativeID, dir string
	writerDone, boundDone     chan struct{}
	h                         driver.Run
}

const (
	preflightTimeout = 2 * time.Second
	openBudget       = 45 * time.Second
)

func (w *worker) runProbe(ctx context.Context, key string, fn func() (string, error)) (string, error) {
	w.mu.Lock()
	if w.probes == nil {
		w.probes = map[string]*probe{}
	}
	p := w.probes[key]
	if p == nil {
		p = &probe{done: make(chan struct{})}
		w.probes[key] = p
		go func() {
			p.resolved, p.err = fn()
			w.mu.Lock()
			delete(w.probes, key)
			w.mu.Unlock()
			close(p.done)
		}()
	}
	w.mu.Unlock()

	select {
	case <-p.done:
		return p.resolved, p.err
	case <-ctx.Done():
		return "", ctx.Err()
	case <-time.After(preflightTimeout):
		return "", &driver.RefusalError{
			Code:    pb.RefusalCode_REFUSAL_CODE_SPAWN_FAILED,
			Message: fmt.Sprintf("preflight timed out after %s (check OS folder permissions / macOS TCC): %s", preflightTimeout, key),
		}
	}
}

func (w *worker) checkDir(ctx context.Context, path string) (string, error) {
	return w.runProbe(ctx, "dir:"+path, func() (string, error) {
		return driver.CheckReadableDir(path)
	})
}

func (w *worker) checkProfileSettings(ctx context.Context, p driver.Profile) error {
	key := fmt.Sprintf("profile-settings:%d:%s", p.Provider, p.Home)
	_, err := w.runProbe(ctx, key, func() (string, error) {
		return "", driver.CheckProfileSettings(p)
	})
	return err
}

func (w *worker) checkProject(ctx context.Context, cwd string) error {
	_, err := w.runProbe(ctx, "project:"+cwd, func() (string, error) { return "", driver.CheckProjectSettings(cwd) })
	return err
}

func (w *worker) checkProfileInfo(ctx context.Context, p driver.Profile) *pb.ProfileInfo {
	info := &pb.ProfileInfo{Key: p.Key, Label: p.Label, Provider: p.Provider}
	if err := w.checkProfileSettings(ctx, p); err != nil {
		info.UnavailableReason = err.Error()
	}
	return info
}

func detectMachineID() string {
	switch runtime.GOOS {
	case "darwin":
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, "/usr/sbin/ioreg", "-rd1", "-c", "IOPlatformExpertDevice").Output()
		if m := regexp.MustCompile(`"IOPlatformUUID"\s*=\s*"([^"]+)"`).FindSubmatch(out); err == nil && m != nil {
			return string(m[1])
		}
	case "linux":
		for _, path := range []string{"/etc/machine-id", "/var/lib/dbus/machine-id"} {
			data, err := os.ReadFile(path)
			if id := strings.TrimSpace(string(data)); err == nil && id != "" {
				return id
			}
		}
	}
	return ""
}

func (w *worker) registration(profiles []*pb.ProfileInfo, machine string) *pb.OpenRequest {
	w.mu.Lock()
	defer w.mu.Unlock()
	q := &pb.OpenRequest{HostId: w.host, BootGen: w.boot, MachineId: machine, Profiles: profiles}
	for k := range w.runs {
		q.LiveRuns = append(q.LiveRuns, &pb.LiveRun{SessionId: k.id, Run: k.run})
	}
	return q
}

const initialDelay = 500 * time.Millisecond

func waitFor[T any](ctx context.Context, ready <-chan T) bool {
	select {
	case <-ctx.Done():
		return false
	case <-ready:
		return true
	}
}

func retry(ctx context.Context, call func(*time.Duration) error) error {
	for delay := initialDelay; ctx.Err() == nil; delay = min(2*delay, 10*time.Second) {
		err := call(&delay)
		if err == nil || slices.Contains([]connect.Code{connect.CodePermissionDenied, connect.CodeInvalidArgument}, connect.CodeOf(err)) {
			return err
		}
		waitFor(ctx, time.After(delay))
	}
	return ctx.Err()
}

func post(ctx context.Context, durable bool, send func(context.Context) error) error {
	return retry(ctx, func(_ *time.Duration) error {
		attempt, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if err := send(attempt); durable {
			return err
		}
		return nil
	})
}

func bootID() (string, error) {
	var b []byte
	var err error
	if runtime.GOOS == "darwin" {
		b, err = exec.Command("/usr/sbin/sysctl", "-n", "kern.bootsessionuuid").Output()
	} else {
		b, err = os.ReadFile("/proc/sys/kernel/random/boot_id")
	}
	return strings.TrimSpace(string(b)), err
}

func (w *worker) journal(pid int) (func(), error) {
	dir, record := filepath.Join(w.root, "pgids"), fmt.Sprintf("%s %d", w.bootID, pid)
	path, tmp := filepath.Join(dir, strconv.Itoa(pid)), filepath.Join(dir, ".new-"+record)
	if err := os.WriteFile(tmp, []byte(record), 0600); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp, path); err != nil {
		return nil, err
	}
	return func() { _ = os.Remove(path) }, nil
}

func (w *worker) startup(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		// A crash before rename can leave even the first write incomplete.
		record, staged := strings.CutPrefix(entry.Name(), ".new-")
		if !staged {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			record = string(data)
		}
		var stamp string
		var pid int
		if _, err := fmt.Sscan(record, &stamp, &pid); err != nil || pid <= 1 {
			return fmt.Errorf("invalid pgid journal %s", path)
		}
		if stamp == w.bootID {
			if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
				return err
			}
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	if err := os.RemoveAll(filepath.Join(w.root, "attach")); err != nil {
		return err
	}
	path := filepath.Join(w.root, "boot.gen")
	data, err := os.ReadFile(path)
	if !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return err
		}
		if w.boot, err = strconv.ParseInt(string(data), 10, 64); err != nil {
			return err
		}
	}
	w.boot++
	f, err := os.OpenFile(path+".new", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = fmt.Fprint(f, w.boot)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err = os.Rename(path+".new", path); err != nil {
		return err
	}
	d, err := os.Open(w.root)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

func Run(ctx context.Context, client skidv1connect.WorkerServiceClient, host, cache string, profiles []driver.Profile, control driver.ControlEndpoint) error {
	cache, err := filepath.Abs(cache)
	if err == nil && host == "" {
		host, err = os.Hostname()
	}
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	w := &worker{ctx: ctx, host: host, root: filepath.Join(cache, "skid"), client: client, control: control, runs: map[key]*session{}, profiles: map[string]driver.Profile{}}
	dir := filepath.Join(w.root, "pgids")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(w.root, "worker.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return err
	}

	w.bootID, err = bootID()
	if err != nil {
		return err
	}
	if err = w.startup(dir); err != nil {
		return err
	}
	w.homeDir, err = os.UserHomeDir()
	if err != nil {
		return err
	}
	machine := detectMachineID()
	if len(profiles) > wire.Profiles || !wire.IDs(host, machine) {
		return errors.New("invalid worker identity or profile count")
	}
	var info []*pb.ProfileInfo
	for _, p := range profiles {
		p.Journal = w.journal
		w.profiles[p.Key] = p
		i := w.checkProfileInfo(ctx, p)
		if err := wire.NormalizeProfile(i); err != nil {
			return err
		}
		info = append(info, i)
	}
	err = retry(ctx, func(delay *time.Duration) error {
		stream, err := client.Open(ctx, connect.NewRequest(w.registration(info, machine)))
		if err != nil {
			return err
		}
		for stream.Receive() {
			*delay = initialDelay
			w.command(stream.Msg().Command)
		}
		_ = stream.Close()
		return cmp.Or(stream.Err(), io.EOF)
	})
	cancel()
	w.wg.Wait()
	return err
}

func detail(err error) *pb.RefusalDetail {
	if err == nil {
		return nil
	}
	return &pb.RefusalDetail{Code: driver.ErrorCode(err), Message: wire.Title(err.Error())}
}
func (w *worker) probe(p driver.Profile) *pb.ProbeResult {
	ctx, cancel := context.WithTimeout(w.ctx, 15*time.Second)
	defer cancel()
	err := w.checkProfileSettings(ctx, p)
	if err == nil && p.Provider == pb.Provider_PROVIDER_CLAUDE {
		var cwd string
		if cwd, err = w.checkDir(ctx, os.TempDir()); err == nil {
			err = w.checkProject(ctx, cwd)
		}
	}
	if err != nil {
		return &pb.ProbeResult{ModelsErr: detail(err), UsageErr: detail(err)}
	}
	result := driver.Probe(driver.WithSettingsChecked(ctx), p)
	info := &pb.ProfileInfo{Provider: p.Provider, Key: p.Key, Label: p.Label, Models: result.Models}
	if err := wire.NormalizeProfile(info); err != nil {
		result.ModelsErr = err
		info.Models = nil
	}
	return &pb.ProbeResult{Models: info.Models, Usage: result.Usage, ModelsErr: detail(result.ModelsErr), UsageErr: detail(result.UsageErr)}
}

func (w *worker) command(cmd *pb.WorkerCommand) {
	if c := cmd.GetStartRun(); c != nil {
		w.start(c)
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if c := cmd.GetStopSession(); c != nil {
		if r := w.runs[key{c.SessionId, c.Run}]; r != nil {
			r.cancel()
		}
		return
	}
	a, c, s := cmd.GetAnswerInteraction(), cmd.GetCancelTurn(), cmd.GetSendInput()
	k := key{cmp.Or(a.GetSessionId(), c.GetSessionId(), s.GetSessionId()), cmp.Or(a.GetRun(), c.GetRun(), s.GetRun())}
	r := w.runs[k]
	if r != nil && (r.ctx.Err() != nil || r.h == nil) {
		r = nil
	}
	w.wg.Go(func() {
		res := &pb.ReplyRequest{HostId: w.host, BootGen: w.boot, CommandId: cmd.CommandId}
		var err error
		switch {
		case s != nil:
			w.submit(k, r, s.Input)
			return
		case cmd.GetReadDiff() != nil:
			d := cmd.GetReadDiff()
			var diff *pb.DiffPayload
			diff, err = w.readDiff(w.ctx, d.Cwd, d.Path, d.FilesOnly)
			res.Result = &pb.ReplyRequest_Diff{Diff: diff}
		case cmd.GetProbeProfile() != "":
			res.Result = &pb.ReplyRequest_Probe{Probe: w.probe(w.profiles[cmd.GetProbeProfile()])}
		case r == nil:
			err = &driver.RefusalError{Code: pb.RefusalCode_REFUSAL_CODE_SESSION_ENDED, Message: "session ended"}
		case a != nil:
			err = r.h.Answer(r.ctx, a.RequestId, a.Answer)
		default:
			err = r.h.Cancel(r.ctx, c.TurnId)
		}
		res.Error = detail(err)
		_ = post(w.ctx, false, func(ctx context.Context) error { _, err := w.client.Reply(ctx, connect.NewRequest(res)); return err })
	})
}

func (w *worker) start(c *pb.StartRunCommand) {
	k := key{c.SessionId, c.Run}
	w.mu.Lock()
	var wait []<-chan struct{}
	for other, r := range w.runs {
		if other.id == k.id && other.run < k.run {
			r.cancel()
		}
		if c.ResumeNativeId != "" && r.profileKey == c.ProfileKey {
			cancelled := r.ctx.Err() != nil
			if cancelled || r.nativeID == c.ResumeNativeId {
				wait = append(wait, r.writerDone)
			}
			if !cancelled && r.boundDone != nil {
				wait = append(wait, r.boundDone)
			}
		}
	}
	if len(w.runs) >= 8192 {
		w.mu.Unlock()
		w.wg.Go(func() { w.failed(k, c.Initial, "worker run limit exceeded") })
		return
	}
	r := &session{profileKey: c.ProfileKey, nativeID: c.ResumeNativeId, writerDone: make(chan struct{}), dir: filepath.Join(w.root, "attach", fmt.Sprintf("%s-%d", k.id, k.run))}
	r.ctx, r.cancel = context.WithCancel(w.ctx)
	if c.ResumeNativeId == "" {
		r.boundDone = make(chan struct{})
	}
	w.runs[k] = r
	w.mu.Unlock()
	w.wg.Go(func() {
		h, err := w.open(r, c, wait)
		w.runSession(k, r, c.Initial, h, err)
	})
}

func (w *worker) bind(r *session, id string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, other := range w.runs {
		if other != r && other.profileKey == r.profileKey && other.nativeID == id {
			select {
			case <-other.writerDone:
			default:
				return &driver.RefusalError{Code: pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, Message: "native_id conflict"}
			}
		}
	}
	r.nativeID = id
	return nil
}

func (w *worker) open(r *session, c *pb.StartRunCommand, wait []<-chan struct{}) (driver.Run, error) {
	for _, ch := range wait {
		if !waitFor(r.ctx, ch) {
			return nil, r.ctx.Err()
		}
	}
	ctx, cancel := context.WithTimeout(r.ctx, openBudget)
	defer cancel()
	p := w.profiles[c.ProfileKey]
	cwd, err := w.checkDir(ctx, c.Cwd)
	if err != nil {
		return nil, mapDirErr(c.Cwd, err)
	}
	if _, err = w.checkDir(ctx, w.homeDir); err != nil {
		return nil, mapDirErr(w.homeDir, err)
	}
	if err = w.checkProfileSettings(ctx, p); err != nil {
		return nil, err
	}
	if p.Provider == pb.Provider_PROVIDER_CLAUDE {
		if err = w.checkProject(ctx, cwd); err != nil {
			return nil, err
		}
	}
	cfg := driver.StartConfig{Profile: p, SessionID: c.SessionId, Run: c.Run, CWD: c.Cwd, HomeDir: w.homeDir, ResumeNativeId: c.ResumeNativeId, Model: c.Model, Effort: c.Effort, OnBind: func(id string) error { return w.bind(r, id) }}
	if !c.DisableControl {
		cfg.Control = w.control
	}
	return driver.Open(driver.WithSettingsChecked(ctx), cfg)
}

func (w *worker) runSession(k key, r *session, initial *pb.SendInput, h driver.Run, err error) {
	writerDone, release := r.writerDone, r.boundDone
	// Physical ownership ends at process death. Inventory lasts through the exit report.
	finishWriter := func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if writerDone != nil {
			close(writerDone)
			writerDone = nil
		}
		if release != nil {
			close(release)
			release = nil
		}
	}
	defer func() {
		r.cancel()
		if h != nil {
			h.Close()
		}
		finishWriter()
		if h == nil {
			w.failed(k, initial, err.Error())
		} else {
			for batch := range h.Events() {
				_, _ = w.deliver(batch)
			}
		}
		_ = os.RemoveAll(r.dir)
		w.mu.Lock()
		delete(w.runs, k)
		w.mu.Unlock()
	}()
	if err != nil {
		return
	}
	stop := context.AfterFunc(r.ctx, h.Close)
	defer stop()
	batch := <-h.Events()
	last := len(batch) - 1
	if batch[last].GetSessionExited() != nil {
		finishWriter()
		_, _ = w.deliver(slices.Insert(batch, last, refusal(k, initial, "session exited before submit")))
		return
	}
	fenced, err := w.deliver(batch)
	if fenced {
		return
	}
	if err != nil {
		h.Close()
		finishWriter()
		_, _ = w.deliver([]*pb.SessionEvent{refusal(k, initial, err.Error())})
		return
	}
	if release != nil {
		close(release)
		release = nil
	}
	if r.ctx.Err() != nil {
		h.Close()
		finishWriter()
		_, _ = w.deliver([]*pb.SessionEvent{refusal(k, initial, "stopped")})
		return
	}
	w.mu.Lock()
	r.h = h
	w.mu.Unlock()
	initialSubmitDone := make(chan struct{})
	go func() { defer close(initialSubmitDone); w.submit(k, r, initial) }()
	for batch := range h.Events() {
		last := len(batch) - 1
		events, exit := batch, batch[last].GetSessionExited()
		if exit != nil {
			finishWriter()
			events = batch[:last]
		}
		if fenced, err := w.deliver(events); fenced || err != nil {
			r.cancel()
		}
		if exit != nil {
			<-initialSubmitDone
			_, _ = w.deliver(batch[last:])
			return
		}
	}
}

func (w *worker) submit(k key, r *session, in *pb.SendInput) {
	err := error(&driver.RefusalError{Code: pb.RefusalCode_REFUSAL_CODE_SESSION_ENDED, Message: "session ended"})
	if r != nil {
		err = r.execute(in)
	}
	if driver.Proven(err) {
		fenced, err := w.deliver([]*pb.SessionEvent{refusal(k, in, err.Error())})
		if r != nil && (fenced || err != nil) {
			r.cancel()
		}
	}
}

func refusal(k key, in *pb.SendInput, why string) *pb.SessionEvent {
	e := &pb.SessionEvent{SessionId: k.id, Run: k.run, TsUnixMs: time.Now().UnixMilli(), Payload: &pb.SessionEvent_InputRefused{InputRefused: &pb.InputRefusedEvent{SubmissionId: in.SubmissionId, Reason: why}}}
	_ = wire.NormalizeEvent(e)
	return e
}
func (w *worker) failed(k key, in *pb.SendInput, reason string) {
	e := &pb.SessionEvent{SessionId: k.id, Run: k.run, WorkerSeq: 1, TsUnixMs: time.Now().UnixMilli(), Payload: &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{Reason: reason}}}
	_ = wire.NormalizeEvent(e)
	_, _ = w.deliver([]*pb.SessionEvent{refusal(k, in, reason), e})
}

// ReportRequest events use a one-byte field tag. Count the full envelope once.
func (w *worker) deliver(batch []*pb.SessionEvent) (fenced bool, err error) {
	q := &pb.ReportRequest{HostId: w.host, BootGen: w.boot}
	budget := (36 << 20) - proto.Size(q)
	// Only a suffix of partials can still be newer than the final commit.
	partial := func(e *pb.SessionEvent) bool { m := e.GetMessage(); return m != nil && m.PartialOffset != nil }
	cut := len(batch)
	for cut > 0 && partial(batch[cut-1]) {
		cut--
	}
	for index, events := range [][]*pb.SessionEvent{slices.DeleteFunc(batch[:cut], partial), batch[cut:]} {
		for len(events) > 0 {
			n, left := 0, budget
			for _, e := range events {
				left -= 1 + protowire.SizeBytes(proto.Size(e))
				if left < 0 {
					break
				}
				n++
			}
			q.Events, events = events[:n], events[n:]
			err = post(w.ctx, index == 0, func(ctx context.Context) error {
				reply, err := w.client.Report(ctx, connect.NewRequest(q))
				fenced = err == nil && reply.Msg.Fenced
				return err
			})
			if fenced || err != nil {
				return fenced, err
			}
		}
	}
	return false, nil
}

func (r *session) execute(input *pb.SendInput) error {
	inputID := input.SubmissionId
	msg := driver.Input{ID: inputID, Text: input.Prompt, Model: input.Model, Effort: input.Effort}
	if len(input.Attachments) > 0 {
		if err := os.MkdirAll(r.dir, 0700); err != nil {
			return &driver.RefusalError{Code: pb.RefusalCode_REFUSAL_CODE_LIMIT_EXCEEDED, Message: err.Error()}
		}
	}
	for i, upload := range input.Attachments {
		name := unsafeFilename.ReplaceAllString(filepath.Base(upload.GetFilename()), "")
		if name == "" || name == "." || name == ".." {
			name = "file"
		}
		path := filepath.Join(r.dir, fmt.Sprintf("%s-%d-%.64s", inputID, i, name))
		if err := os.WriteFile(path, upload.GetData(), 0600); err != nil {
			return &driver.RefusalError{Code: pb.RefusalCode_REFUSAL_CODE_LIMIT_EXCEEDED, Message: err.Error()}
		}
		msg.Attachments = append(msg.Attachments, driver.StagedAttachment{MimeType: upload.GetMimeType(), HostPath: path, Data: upload.GetData()})
	}

	return r.h.Submit(r.ctx, msg)
}
func mapDirErr(cwd string, err error) error {
	if errors.Is(err, os.ErrPermission) {
		return &driver.RefusalError{Code: pb.RefusalCode_REFUSAL_CODE_PERMISSION_DENIED, Message: err.Error()}
	}
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return &driver.RefusalError{Code: pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, Message: fmt.Sprintf("working directory unavailable: %s", cwd)}
	}
	return err
}

const diffLimit = 512 << 10

// Drain stdout even after the prefix fills so git can finish and report errors.
type diffPrefix struct {
	limit int
	data  []byte
}

func (b *diffPrefix) Write(data []byte) (int, error) {
	b.data = append(b.data, data[:min(len(data), b.limit+1-len(b.data))]...)
	return len(data), nil
}

func (w *worker) readDiff(ctx context.Context, cwd, filterPath string, filesOnly bool) (*pb.DiffPayload, error) {
	if _, err := w.checkDir(ctx, cwd); err != nil {
		return nil, err
	}
	if filterPath != "" && (strings.ContainsRune(filterPath, 0) || !filepath.IsLocal(filterPath)) {
		return nil, &driver.RefusalError{Code: pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, Message: "invalid diff path"}
	}

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	git := func(dir string, args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, "git", append([]string{"--no-optional-locks", "-C", dir}, args...)...)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
		cmd.WaitDelay = 250 * time.Millisecond
		// Stable diagnostics and literal filenames, even for names like "[1]" or ":(exclude)x".
		cmd.Env = append(os.Environ(), "LC_ALL=C", "GIT_GLOB_PATHSPECS=0", "GIT_ICASE_PATHSPECS=0", "GIT_NOGLOB_PATHSPECS=0", "GIT_LITERAL_PATHSPECS=1")
		return cmd
	}
	inside, err := git(cwd, "rev-parse", "--is-inside-work-tree").Output()
	if err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			if strings.HasPrefix(string(exit.Stderr), "fatal: not a git repository (") {
				return &pb.DiffPayload{}, nil
			}
			return nil, fmt.Errorf("git rev-parse: %w: %s", err, exit.Stderr)
		}
		return nil, err
	}
	if string(inside) == "false\n" {
		return &pb.DiffPayload{}, nil
	}
	top, err := git(cwd, "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return nil, err
	}
	root := strings.TrimSuffix(string(top), "\n")
	if len(root) > wire.Path || !utf8.ValidString(root) {
		return nil, errors.New("repository root is not valid UTF-8")
	}
	branch, err := git(root, "branch", "--show-current").Output()
	if err != nil {
		return nil, err
	}
	status := diffPrefix{limit: 4 << 20}
	cmd := git(root, "status", "--porcelain=v1", "-z")
	cmd.Stdout = &status
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	diff := &pb.DiffPayload{IsGitRepo: true, RepoRoot: root, Branch: strings.ToValidUTF8(strings.TrimSuffix(string(branch), "\n"), "\uFFFD")}
	noIndex, tracked := false, false
	rest := string(status.data)
	for rest != "" && len(diff.Files) < 2000 {
		record, tail, complete := strings.Cut(rest, "\x00")
		if complete && len(record) >= 4 && strings.ContainsAny(record[:2], "RC") {
			_, tail, complete = strings.Cut(tail, "\x00") // -z gives the destination first
		}
		if !complete || len(record) < 4 {
			break
		}
		rest = tail

		xy, path := record[:2], record[3:]
		fi, err := os.Lstat(filepath.Join(root, path))
		if len(path) > wire.Path || !utf8.ValidString(path) {
			return nil, errors.New("invalid diff filename")
		}
		status := map[byte]pb.DiffStatus{'?': pb.DiffStatus_DIFF_STATUS_UNTRACKED, 'A': pb.DiffStatus_DIFF_STATUS_ADDED, 'R': pb.DiffStatus_DIFF_STATUS_RENAMED, 'C': pb.DiffStatus_DIFF_STATUS_COPIED}[xy[0]]
		if strings.Contains(xy, "U") || xy == "AA" || xy == "DD" {
			status = pb.DiffStatus_DIFF_STATUS_CONFLICT
		} else if strings.Contains(xy, "D") {
			status = pb.DiffStatus_DIFF_STATUS_DELETED
		}
		status = cmp.Or(status, pb.DiffStatus_DIFF_STATUS_MODIFIED)
		file := &pb.DiffFile{Status: status, Path: path, IsDir: (err == nil && fi.IsDir()) || strings.HasSuffix(path, "/")}
		diff.Files = append(diff.Files, file)
		if path == filterPath {
			if xy != "??" {
				tracked = true
			} else if !file.IsDir && err == nil && fi.Mode().IsRegular() {
				noIndex = true
			}
		}
	}

	diff.Truncated = rest != "" || len(status.data) > status.limit
	if filesOnly {
		return diff, nil
	}
	untrackedOnly := noIndex && !tracked
	args := []string{"diff", "--no-ext-diff", "--no-textconv", "--no-color", "--no-relative", "--src-prefix=a/", "--dst-prefix=b/"}
	if untrackedOnly {
		target := filterPath
		if target == "-" {
			target = "./-" // --no-index reads "-" from stdin even after --
		}
		args = append(args, "--no-index", "--", "/dev/null", target)
	} else {
		base, err := git(root, "rev-parse", "--verify", "-q", "HEAD").Output()
		if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 1 {
			base, err = git(root, "hash-object", "-t", "tree", "/dev/null").Output()
		}
		if err != nil {
			return nil, err
		}
		args = append(args, strings.TrimSuffix(string(base), "\n"))
		if filterPath != "" {
			args = append(args, "--", filterPath)
		}
	}
	var stderr bytes.Buffer
	out := diffPrefix{limit: diffLimit}
	cmd = git(root, args...)
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil && !(untrackedOnly && cmd.ProcessState.ExitCode() == 1 && len(out.data) > 0) {
		return nil, fmt.Errorf("git diff: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	diff.Truncated = diff.Truncated || len(out.data) > diffLimit
	diff.UnifiedDiff = strings.ToValidUTF8(string(out.data[:min(len(out.data), diffLimit)]), "")
	return diff, nil
}

var unsafeFilename = regexp.MustCompile("[^A-Za-z0-9._-]")
