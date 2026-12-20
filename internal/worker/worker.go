// Package worker owns the provider processes on one host.
package worker

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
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
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
)

type worker struct {
	host, boot, root string
	homeDir          string
	control          driver.ControlEndpoint
	open             func(context.Context, driver.StartConfig) (driver.RunHandle, error)
	probe            func(context.Context, driver.Profile) ([]*pb.ModelInfo, error)
	quota            func(context.Context, driver.Profile) (*pb.UsageReading, error)
	client           skidv1connect.WorkerServiceClient
	profiles         map[string]profileSlot
	info             []*pb.ProfileInfo // immutable snapshots, replaced under mu
	catalogRevision  int64
	wg               sync.WaitGroup
	mu               sync.Mutex
	runs             map[string]*session
	draining         map[*session]struct{} // all unfinished runs, including superseded ones
}

type profileSlot struct {
	driver.Profile
	wake chan struct{}
}

type session struct {
	sessionID, profileKey  string
	ctx                    context.Context
	cancel                 context.CancelFunc
	jobs                   chan *pb.WorkerCommand
	h                      driver.RunHandle
	incarnation            int64
	dir, journal           string
	loopDone               chan struct{} // non-nil once w.mu publishes the journaled handle
	writerDone, eventsDone chan struct{}
	closeErr               error // read after eventsDone
}

// Run serves the validated, uniquely keyed profiles from the command configuration.
func Run(ctx context.Context, client skidv1connect.WorkerServiceClient, host, cache string, profiles []driver.Profile, control driver.ControlEndpoint) error {
	cache, err := filepath.Abs(cache)
	if err == nil && host == "" {
		host, err = os.Hostname()
	}
	if err != nil {
		return err
	}
	w := &worker{client: client, host: host, control: control, open: driver.Open, probe: driver.ListModels, quota: driver.ReadQuota, root: filepath.Join(cache, "skid"),
		profiles: map[string]profileSlot{}, runs: map[string]*session{}, draining: map[*session]struct{}{}}
	for _, p := range profiles {
		w.profiles[p.Key] = profileSlot{p, make(chan struct{}, 1)}
		w.info = append(w.info, profileInfo(p))
	}
	return w.run(ctx)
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

func (w *worker) registration() *pb.OpenCommandStreamRequest {
	w.mu.Lock()
	defer w.mu.Unlock()
	q := &pb.OpenCommandStreamRequest{HostId: w.host, WorkerBootId: w.boot, Profiles: w.info, CatalogRevision: w.catalogRevision}
	for id, r := range w.runs {
		if r.loopDone != nil {
			q.LiveRuns = append(q.LiveRuns, &pb.LiveRun{SessionId: id, Incarnation: r.incarnation})
			continue
		}
		// The hub can release this omitted writer as soon as it sees the inventory.
		r.cancel()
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
		if err == nil || slices.Contains([]connect.Code{connect.CodePermissionDenied, connect.CodeInvalidArgument, connect.CodeUnauthenticated}, connect.CodeOf(err)) {
			return err
		}
		waitFor(ctx, time.After(delay))
	}
	return ctx.Err()
}

func post(ctx context.Context, durable bool, send func(context.Context) error) {
	_ = retry(ctx, func(_ *time.Duration) error {
		attempt, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if err := send(attempt); durable {
			return err
		}
		return nil
	})
}

func (w *worker) run(ctx context.Context) error {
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
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var pids []int
	for _, entry := range entries {
		data, re := os.ReadFile(filepath.Join(dir, entry.Name()))
		if re != nil {
			return re
		}
		if pid, _ := strconv.Atoi(strings.TrimSpace(string(data))); pid > 1 && pid != syscall.Getpgrp() {
			pids = append(pids, pid)
		}
	}
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		for _, pid := range pids {
			if ke := syscall.Kill(-pid, sig); ke != nil && !errors.Is(ke, syscall.ESRCH) {
				return ke
			}
		}
		if sig == syscall.SIGTERM && len(pids) > 0 {
			time.Sleep(150 * time.Millisecond)
		}
	}
	boot, err := uuid.NewV7()
	w.boot = boot.String()
	err = errors.Join(err, os.RemoveAll(dir), os.RemoveAll(filepath.Join(w.root, "attach")), os.MkdirAll(dir, 0700))
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	machineID := detectMachineID()
	w.homeDir, _ = os.UserHomeDir()
	var changed chan struct{}
	lastErr := ""
	err = retry(ctx, func(delay *time.Duration) (err error) {
		defer func() {
			if ctx.Err() == nil && err.Error() != lastErr {
				lastErr = err.Error()
				log.Printf("command stream host=%s err=%s", w.host, lastErr)
			}
		}()
		reg := w.registration()
		reg.MachineId = machineID
		reg.HomeDir = w.homeDir
		stream, err := w.client.OpenCommandStream(ctx, connect.NewRequest(reg))
		if err != nil {
			return err
		}
		for stream.Receive() {
			*delay = initialDelay
			if cmd := stream.Msg().Command; cmd != nil {
				w.command(ctx, cmd)
				continue
			}
			lastErr = ""
			log.Printf("command stream connected host=%s boot=%s", w.host, w.boot)
			if changed == nil { // first registration acknowledged
				changed = make(chan struct{}, 1)
				w.wg.Go(func() { w.refreshCatalog(ctx, changed) })
			} else {
				// The old hub may have accepted an update after we sampled reg.
				w.mu.Lock()
				if w.catalogRevision > reg.CatalogRevision {
					signalCatalog(changed)
				}
				w.mu.Unlock()
			}
		}
		_ = stream.Close()
		return cmp.Or(stream.Err(), io.EOF)
	})
	cancel()
	w.wg.Wait()
	return err
}

func profileInfo(p driver.Profile) *pb.ProfileInfo {
	info := &pb.ProfileInfo{Key: p.Key, Label: p.Label, Provider: p.Provider}
	if fi, err := os.Stat(p.Home); err != nil {
		info.UnavailableReason = err.Error()
	} else if !fi.IsDir() {
		info.UnavailableReason = "profile directory unavailable"
	}
	return info
}

func signalCatalog(changed chan<- struct{}) {
	select {
	case changed <- struct{}{}:
	default:
	}
}

// Probes outlive the stream. Only this goroutine publishes, sampling again on every retry.
func (w *worker) refreshCatalog(ctx context.Context, changed chan struct{}) {
	for i, info := range w.info {
		w.wg.Go(func() { w.refreshProfile(ctx, i, info, changed) })
	}
	for waitFor(ctx, changed) {
		post(ctx, true, func(attempt context.Context) error {
			w.mu.Lock()
			q := &pb.UpdateProfilesRequest{HostId: w.host, WorkerBootId: w.boot, CatalogRevision: w.catalogRevision, Profiles: w.info}
			w.mu.Unlock()
			_, err := w.client.UpdateProfiles(attempt, connect.NewRequest(q))
			return err
		})
	}
}

func (w *worker) refreshProfile(ctx context.Context, i int, old *pb.ProfileInfo, changed chan<- struct{}) {
	p := w.profiles[old.Key]
	signedOut := false
	lastErr := ""
	for ctx.Err() == nil {
		delay := 5 * time.Minute
		info := profileInfo(p.Profile)
		reason := info.UnavailableReason
		if reason != "" {
			signedOut = false
		} else {
			attempt, cancel := context.WithTimeout(ctx, 10*time.Second)
			models, err := w.probe(attempt, p.Profile)
			cancel()
			switch {
			case err == nil:
				signedOut = false
				info.Models = models
				delay = time.Hour
			case driver.ErrorCode(err) == pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED:
				signedOut = true
				reason = cmp.Or(err.Error(), "signed out")
				info.UnavailableReason = reason
			default:
				reason = err.Error()
				info.Models = old.Models
				if signedOut {
					info.UnavailableReason = old.UnavailableReason
				}
				delay = 30 * time.Second
			}
		}
		if ctx.Err() == nil && reason != "" && reason != lastErr {
			log.Printf("profile=%s probe err=%s", p.Key, reason)
		}
		lastErr = reason
		if !proto.Equal(old, info) {
			w.mu.Lock()
			w.info = slices.Clone(w.info)
			w.info[i], old = info, info
			w.catalogRevision++
			signalCatalog(changed)
			w.mu.Unlock()
		}
		select {
		case <-ctx.Done():
		case <-time.After(delay):
		case <-p.wake:
		}
	}
}

// Durable events keep their sequence numbers across reconnects.
func (w *worker) deliver(ctx context.Context, r *session, events []*pb.SessionEvent) {
	for len(events) > 0 {
		q := &pb.ReportEventsRequest{HostId: w.host, WorkerBootId: w.boot, Events: events[:min(64, len(events))]}
		// A single provider frame can exceed the batch budget. Send it intact.
		for len(q.Events) > 1 && proto.Size(q) > 16<<20 {
			q.Events = q.Events[:len(q.Events)-1]
		}
		durable := slices.ContainsFunc(q.Events, func(e *pb.SessionEvent) bool { return !e.GetMessage().GetPartial() })
		post(ctx, durable, func(attempt context.Context) error {
			reply, err := w.client.ReportEvents(attempt, connect.NewRequest(q))
			if err == nil && slices.Contains(reply.Msg.FencedSessionIds, q.Events[0].SessionId) {
				r.cancel()
			}
			return err
		})
		events = events[len(q.Events):]
	}
}

func (w *worker) report(ctx context.Context, res *pb.ReportCommandResultRequest, err error) {
	w.wg.Go(func() { w.postResult(ctx, res, err) })
}

func isProvenRefusalCode(code pb.RefusalCode) bool {
	switch code {
	case pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, pb.RefusalCode_REFUSAL_CODE_SESSION_CLOSING,
		pb.RefusalCode_REFUSAL_CODE_SESSION_ENDED, pb.RefusalCode_REFUSAL_CODE_NOT_FOUND,
		pb.RefusalCode_REFUSAL_CODE_PERMISSION_DENIED, pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED,
		pb.RefusalCode_REFUSAL_CODE_LIMIT_EXCEEDED, pb.RefusalCode_REFUSAL_CODE_SPAWN_FAILED:
		return true
	}
	return false
}

func (w *worker) postResult(ctx context.Context, res *pb.ReportCommandResultRequest, err error) {
	res.HostId, res.WorkerBootId = w.host, w.boot
	if err != nil {
		res.ErrorCode, res.ErrorMessage = driver.ErrorCode(err), driver.TruncateUTF8(err.Error(), 64<<10)
	}
	durable := strings.HasPrefix(res.CommandId, "stop:") || (strings.HasPrefix(res.CommandId, "input:") && isProvenRefusalCode(res.ErrorCode))
	post(ctx, durable, func(attempt context.Context) error {
		_, err := w.client.ReportCommandResult(attempt, connect.NewRequest(res))
		return err
	})
}

func (w *worker) command(ctx context.Context, c *pb.WorkerCommand) {
	key := c.GetCommandId()
	if stop := c.GetStopSession(); stop != nil {
		w.stop(ctx, stop.SessionId, stop.Incarnation, key)
		return
	}
	if key == "" {
		return
	}
	res := &pb.ReportCommandResultRequest{CommandId: key}
	if q, ok := c.Kind.(*pb.WorkerCommand_ReadQuotaProfileKey); ok {
		p, ok := w.profiles[q.ReadQuotaProfileKey]
		if !ok {
			w.report(ctx, res, &driver.RefusalError{Code: pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, Message: "unknown profile"})
			return
		}
		w.wg.Go(func() {
			if info, err := os.Stat(p.Home); err != nil || !info.IsDir() {
				w.postResult(ctx, res, &driver.RefusalError{Code: pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, Message: "profile directory unavailable"})
				return
			}
			probeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			reading, err := w.quota(probeCtx, p.Profile)
			cancel()
			if driver.ErrorCode(err) == pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED {
				signalCatalog(p.wake)
			}
			if reading != nil {
				res.Result = &pb.ReportCommandResultRequest_Reading{Reading: reading}
			}
			w.postResult(ctx, res, err)
		})
		return
	}
	if d := c.GetReadDiff(); d != nil {
		w.wg.Go(func() {
			diff, err := readDiff(ctx, d.Cwd, d.Path, d.FilesOnly)
			if diff != nil {
				res.Result = &pb.ReportCommandResultRequest_Diff{Diff: diff}
			}
			w.report(ctx, res, err)
		})
		return
	}
	start := c.GetStartRun()
	id := cmp.Or(start.GetSessionId(), c.GetSendInput().GetSessionId(), c.GetAnswerInteraction().GetSessionId(), c.GetCancelTurn().GetSessionId())
	w.mu.Lock()
	defer w.mu.Unlock()
	r := w.runs[id]
	switch {
	case !validID(id):
		w.report(ctx, res, &driver.RefusalError{Code: pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, Message: "invalid session id"})
	case start != nil && (r == nil || r.incarnation < start.Incarnation):
		w.start(ctx, c)
	case r == nil || r.ctx.Err() != nil || start != nil:
		if r != nil && c.GetSendInput() != nil {
			// A refusal can release the next queued input. Publish exit first.
			w.wg.Go(func() {
				<-r.eventsDone
				w.postResult(ctx, res, sessionEnded())
			})
		} else {
			w.report(ctx, res, sessionEnded())
		}
	case c.GetCancelTurn() != nil || c.GetAnswerInteraction() != nil:
		if r.loopDone == nil {
			w.report(ctx, res, sessionEnded())
			return
		}
		w.wg.Go(func() {
			var err error
			if a := c.GetAnswerInteraction(); a != nil {
				err = r.h.Answer(r.ctx, a.ProviderRequestId, a.Answer)
			} else {
				err = r.h.Cancel(r.ctx, c.GetCancelTurn().TurnId)
			}
			w.postResult(ctx, res, err)
		})
	default:
		select {
		case r.jobs <- c:
		default:
			w.report(ctx, res, &driver.RefusalError{Code: pb.RefusalCode_REFUSAL_CODE_LIMIT_EXCEEDED, Message: "session queue full"})
		}
	}
}

func (w *worker) stop(ctx context.Context, id string, inc int64, key string) {
	var covered []*session
	w.mu.Lock()
	for r := range w.draining {
		if r.sessionID == id && r.incarnation <= inc {
			r.cancel()
			covered = append(covered, r)
		}
	}
	w.mu.Unlock()
	if key == "" {
		return
	}
	w.wg.Go(func() {
		var err error
		for _, r := range covered {
			<-r.eventsDone
			err = errors.Join(err, r.closeErr)
		}
		w.postResult(ctx, &pb.ReportCommandResultRequest{CommandId: key}, err)
	})
}

// Called under w.mu. The run owns all provider operations after registration.
func (w *worker) start(ctx context.Context, cmd *pb.WorkerCommand) {
	c := cmd.GetStartRun()
	id, inc := c.SessionId, c.Incarnation
	prior := w.runs[id]
	if prior != nil {
		prior.cancel()
	}
	var wait []<-chan struct{}
	if c.ResumeNativeId != "" {
		// A cancelled successor can finish before its predecessor.
		for other := range w.draining {
			if other.profileKey == c.ProfileKey && other.ctx.Err() != nil {
				wait = append(wait, other.writerDone)
			}
		}
	} else if prior != nil {
		wait = append(wait, prior.writerDone)
	}
	name := fmt.Sprintf("%s-%d", id, inc)
	r := &session{sessionID: id, profileKey: c.ProfileKey, incarnation: inc,
		dir: filepath.Join(w.root, "attach", name), journal: filepath.Join(w.root, "pgids", name),
		jobs: make(chan *pb.WorkerCommand, 64), writerDone: make(chan struct{}), eventsDone: make(chan struct{})}
	r.ctx, r.cancel = context.WithCancel(ctx)
	w.runs[id] = r
	w.draining[r] = struct{}{}
	w.wg.Go(func() {
		worktreeDir, failCmdID, err := w.runSession(ctx, r, cmd, wait)
		r.cancel()
		cleanup := context.WithoutCancel(ctx)
		var closeErr error
		if r.h != nil {
			closeErr = r.h.Close(cleanup)
		}
		closeErr = errors.Join(closeErr, os.RemoveAll(r.journal), os.RemoveAll(r.dir))
		close(r.writerDone)
		if r.loopDone != nil {
			<-r.loopDone
		} else if worktreeDir != "" {
			closeErr = errors.Join(closeErr, removeWorktree(cleanup, c.Cwd, worktreeDir))
		}
		r.closeErr = closeErr
		w.mu.Lock()
		if w.runs[id] == r {
			delete(w.runs, id)
		}
		delete(w.draining, r)
		close(r.jobs)
		w.mu.Unlock()
		close(r.eventsDone)
		if err != nil {
			w.report(ctx, &pb.ReportCommandResultRequest{CommandId: failCmdID}, errors.Join(err, closeErr))
		}
		for job := range r.jobs {
			w.report(ctx, &pb.ReportCommandResultRequest{CommandId: job.CommandId}, sessionEnded())
		}
	})
}

func sessionEnded() error {
	return &driver.RefusalError{Code: pb.RefusalCode_REFUSAL_CODE_SESSION_ENDED, Message: "session ended"}
}

func isTerminalSessionRefusal(err error) bool {
	switch driver.ErrorCode(err) {
	case pb.RefusalCode_REFUSAL_CODE_SESSION_CLOSING, pb.RefusalCode_REFUSAL_CODE_SESSION_ENDED, pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED:
		return true
	}
	return false
}

func (r *session) execute(c *pb.WorkerCommand) error {
	if r.ctx.Err() != nil {
		return sessionEnded()
	}
	inputID, ok := strings.CutPrefix(c.CommandId, "input:")
	if !ok {
		return nil // promptless start
	}
	input := c.GetSendInput()
	if start := c.GetStartRun(); start != nil {
		input = &pb.SendInputCommand{Text: start.InitialPrompt, Attachments: start.Attachments}
	}
	msg := driver.TurnInput{Text: input.Text, Model: input.Model, Effort: input.Effort}
	for i, upload := range input.Attachments {
		name := unsafeFilename.ReplaceAllString(filepath.Base(upload.GetFilename()), "")
		if !validID(name) {
			name = "file"
		}
		path := filepath.Join(r.dir, fmt.Sprintf("%s-%d-%.64s", inputID, i, name))
		if err := os.WriteFile(path, upload.GetData(), 0600); err != nil {
			return &driver.RefusalError{Code: pb.RefusalCode_REFUSAL_CODE_LIMIT_EXCEEDED, Message: err.Error()}
		}
		msg.Attachments = append(msg.Attachments, driver.StagedAttachment{MimeType: upload.GetMimeType(), HostPath: path, Data: upload.GetData()})
	}
	return r.h.SendTurn(r.ctx, input.ExpectedTurnId, inputID, msg)
}

func (w *worker) runSession(ctx context.Context, r *session, cmd *pb.WorkerCommand, wait []<-chan struct{}) (string, string, error) {
	for _, ch := range wait {
		if !waitFor(r.ctx, ch) {
			break
		}
	}
	if r.ctx.Err() != nil {
		return "", cmd.CommandId, sessionEnded()
	}
	c := cmd.GetStartRun()
	p := w.profiles[c.ProfileKey].Profile
	if p.Home == "" {
		return "", cmd.CommandId, &driver.RefusalError{Code: pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, Message: "profile unavailable"}
	}
	cfg := driver.StartConfig{SessionID: c.SessionId, Control: w.control, CWD: c.Cwd, HomeDir: w.homeDir, Profile: p, Worktree: c.CreateWorktree, Model: c.Model, Effort: c.Effort,
		NativeID: c.ResumeNativeId, Incarnation: c.Incarnation, BaseWorkerSeq: c.BaseWorkerSeq,
		OnStart: func(pid int) error { return os.WriteFile(r.journal, []byte(strconv.Itoa(pid)), 0600) }}
	if c.Cwd != "" {
		if fi, err := os.Stat(c.Cwd); err != nil || !fi.IsDir() {
			return "", cmd.CommandId, &driver.RefusalError{Code: pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, Message: fmt.Sprintf("working directory unavailable: %s", c.Cwd)}
		}
	}
	var worktreeDir string
	err := os.MkdirAll(r.dir, 0700)
	if err == nil && c.CreateWorktree {
		worktreeDir, err = CreateWorktree(r.ctx, c.Cwd, c.SessionId)
		cfg.CWD = worktreeDir
	}
	if err != nil {
		err = &driver.RefusalError{Code: pb.RefusalCode_REFUSAL_CODE_SPAWN_FAILED, Message: err.Error()}
	} else {
		r.h, err = w.open(r.ctx, cfg)
		if e, ok := errors.AsType[*driver.RefusalError](err); ok && e.Code == pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR {
			err = &driver.RefusalError{Code: pb.RefusalCode_REFUSAL_CODE_SPAWN_FAILED, Message: e.Message}
		}
	}
	w.mu.Lock()
	if r.ctx.Err() != nil {
		err = sessionEnded()
	} else if err == nil {
		r.loopDone = make(chan struct{})
	}
	w.mu.Unlock()
	if err != nil {
		return worktreeDir, cmd.CommandId, err
	}
	w.wg.Go(func() { <-r.h.Done(); r.cancel() })
	w.wg.Go(func() {
		defer close(r.loopDone)
		for batch := r.h.NextEvents(); batch != nil; batch = r.h.NextEvents() {
			w.deliver(ctx, r, batch)
		}
	})
	for job := cmd; ; {
		err := r.execute(job)
		if err != nil && (job == cmd || isTerminalSessionRefusal(err)) {
			return worktreeDir, job.CommandId, err
		}
		w.report(ctx, &pb.ReportCommandResultRequest{CommandId: job.CommandId}, err)
		select {
		case job = <-r.jobs:
		case <-r.ctx.Done():
			return worktreeDir, "", nil
		}
	}
}

func validID(s string) bool {
	return filepath.IsLocal(s) && s != "." && !strings.Contains(s, ":") && s == filepath.Base(s)
}

func CreateWorktree(ctx context.Context, cwd, id string) (string, error) {
	if !validID(id) {
		return "", errors.New("invalid worktree id")
	}
	root, err := exec.CommandContext(ctx, "git", "-C", cwd, "rev-parse", "--show-toplevel").Output()
	if err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			return "", fmt.Errorf("git rev-parse: %w: %s", err, bytes.TrimSpace(exit.Stderr))
		}
		return "", err
	}
	dir := filepath.Join(strings.TrimSuffix(string(root), "\n"), ".skid-worktrees", id)
	add := exec.CommandContext(ctx, "git", "-C", cwd, "worktree", "add", "--detach", dir, "HEAD")
	add.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	add.Cancel = func() error { return syscall.Kill(-add.Process.Pid, syscall.SIGKILL) }
	add.WaitDelay = 250 * time.Millisecond
	if b, err := add.CombinedOutput(); err != nil {
		return dir, fmt.Errorf("git worktree: %w: %s", err, b)
	}
	return dir, nil
}

func removeWorktree(ctx context.Context, cwd, dir string) error {
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if _, err := os.Stat(filepath.Join(dir, ".git")); errors.Is(err, os.ErrNotExist) {
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
		_, err = exec.CommandContext(ctx, "git", "-C", cwd, "worktree", "prune").CombinedOutput()
		return err
	}
	if b, err := exec.CommandContext(ctx, "git", "-C", cwd, "worktree", "remove", "--force", "--force", dir).CombinedOutput(); err != nil {
		return fmt.Errorf("git worktree remove: %w: %s", err, b)
	}
	return nil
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

func readDiff(ctx context.Context, cwd, filterPath string, filesOnly bool) (*pb.DiffPayload, error) {
	if fi, err := os.Stat(cwd); err != nil {
		return nil, err
	} else if !fi.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", cwd)
	}
	if filterPath != "" && (strings.ContainsRune(filterPath, 0) || !filepath.IsLocal(filterPath)) {
		return nil, &driver.RefusalError{Code: pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, Message: "invalid diff path"}
	}

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	git := func(dir string, args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, "git", append([]string{"--no-optional-locks", "-C", dir}, args...)...)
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
	if !utf8.ValidString(root) {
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
		if !complete {
			break
		}
		rest = tail
		if len(record) < 4 {
			continue
		}
		xy, path := record[:2], record[3:]
		fi, err := os.Lstat(filepath.Join(root, path))
		file := &pb.DiffFile{Status: xy, Path: strings.ToValidUTF8(path, "\uFFFD"),
			IsDeleted: errors.Is(err, os.ErrNotExist), IsDir: (err == nil && fi.IsDir()) || strings.HasSuffix(path, "/")}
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
