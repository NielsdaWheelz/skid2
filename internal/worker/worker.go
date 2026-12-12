// Package worker owns the provider and shell processes on one host.
package worker

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"connectrpc.com/connect"
	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	"github.com/NielsdaWheelz/skid2/gen/skid/v1/skidv1connect"
	"github.com/NielsdaWheelz/skid2/internal/driver"
	"github.com/google/uuid"
)

type Config struct {
	HostID, WorkerVersion, HubURL, CacheDir string
	HTTPClient                              *http.Client
	Profiles                                []driver.Profile
	Providers                               map[pb.Provider]driver.Provider
}

type Worker struct {
	Config
	boot, root string
	client     skidv1connect.WorkerServiceClient
	profiles   map[string]driver.Profile
	info       []*pb.ProfileInfo
	refresh    chan time.Duration
	wg         sync.WaitGroup
	mu         sync.Mutex
	runs       map[string]*session // nil is a stop tombstone
	shells     sync.Map
	results    map[string]*pb.ReportCommandResultRequest // nil while executing
	recent     []string
}

type session struct {
	ctx     context.Context
	cancel  context.CancelFunc
	jobs    chan func()
	p       driver.Provider
	h       driver.RunHandle
	ordinal int
}

func New(c Config) (*Worker, error) {
	var err error
	if c.CacheDir == "" {
		c.CacheDir, err = os.UserCacheDir()
	}
	if err == nil {
		c.CacheDir, err = filepath.Abs(c.CacheDir)
	}
	if err != nil {
		return nil, err
	}
	c.HTTPClient = cmp.Or(c.HTTPClient, http.DefaultClient)
	w := &Worker{Config: c, root: filepath.Join(c.CacheDir, "skid"), refresh: make(chan time.Duration, 1),
		profiles: map[string]driver.Profile{}, runs: map[string]*session{}, results: map[string]*pb.ReportCommandResultRequest{},
		client: skidv1connect.NewWorkerServiceClient(c.HTTPClient, c.HubURL, connect.WithReadMaxBytes(16<<20))}
	for _, p := range c.Profiles {
		if _, err := driver.ProviderFor(p.Provider); err != nil || p.Key == "" || w.profiles[p.Key].Key != "" {
			return nil, fmt.Errorf("invalid or duplicate profile %q", p.Key)
		}
		if p.Home = cmp.Or(p.Home, os.Getenv([...]string{"", "CODEX_HOME", "CLAUDE_CONFIG_DIR", "HOME"}[p.Provider])); p.Home == "" {
			base, err := os.UserHomeDir()
			if err != nil {
				return nil, err
			}
			p.Home = filepath.Join(base, [...]string{"", ".codex", ".claude", ""}[p.Provider])
		}
		info := &pb.ProfileInfo{Key: p.Key, Label: p.Label, Provider: p.Provider}
		if p.Home, err = filepath.Abs(p.Home); err == nil {
			p.Home, err = filepath.EvalSymlinks(p.Home)
		}
		if err != nil {
			info.UnavailableReason = err.Error()
		}
		info.CanonicalHome = p.Home
		w.profiles[p.Key], w.info = p, append(w.info, info)
	}
	return w, nil
}

func (w *Worker) provider(p driver.Profile) driver.Provider {
	fallback, _ := driver.ProviderFor(p.Provider)
	return cmp.Or(w.Providers[p.Provider], fallback)
}

func (w *Worker) record(id string, pid int) (func(), error) {
	path := filepath.Join(w.root, "pgids", id)
	return func() { _ = os.Remove(path) }, os.WriteFile(path, []byte(strconv.Itoa(pid)), 0600)
}

func (w *Worker) startup() (_ *os.File, err error) {
	dir := filepath.Join(w.root, "pgids")
	if err = os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(filepath.Join(w.root, "worker.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = lock.Close()
		}
	}()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var pids []int
	for _, entry := range entries {
		data, re := os.ReadFile(filepath.Join(dir, entry.Name()))
		if re != nil {
			return nil, re
		}
		if pid, _ := strconv.Atoi(strings.TrimSpace(string(data))); pid > 1 && pid != syscall.Getpgrp() {
			pids = append(pids, pid)
		}
	}
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		for _, pid := range pids {
			if ke := syscall.Kill(-pid, sig); ke != nil && !errors.Is(ke, syscall.ESRCH) {
				return nil, ke
			}
		}
		if sig == syscall.SIGTERM && len(pids) > 0 {
			time.Sleep(150 * time.Millisecond)
		}
	}
	boot, err := uuid.NewV7()
	w.boot = boot.String()
	err = errors.Join(err, os.RemoveAll(dir), os.RemoveAll(filepath.Join(w.root, "attach")), os.WriteFile(lock.Name(), []byte(w.boot+"\n"), 0600), os.MkdirAll(dir, 0700))
	return lock, err
}

func (w *Worker) snapshot() *pb.OpenCommandStreamRequest {
	w.mu.Lock()
	defer w.mu.Unlock()
	q := &pb.OpenCommandStreamRequest{HostId: w.HostID, WorkerBootId: w.boot, WorkerVersion: w.WorkerVersion, Profiles: w.info, RecentCommandIds: slices.Clone(w.recent)}
	for id, r := range w.runs {
		if r != nil && r.h != nil && r.h.PID() > 0 {
			q.LiveSessions = append(q.LiveSessions, &pb.LiveSessionWitness{SessionId: id, Pid: int64(r.h.PID())})
		}
	}
	w.shells.Range(func(_, v any) bool {
		q.LiveShells = append(q.LiveShells, v.(*shell).info)
		return true
	})
	return q
}

const initialDelay = 500 * time.Millisecond

func retry(ctx context.Context, call func(*time.Duration) error) error {
	for delay := initialDelay; ctx.Err() == nil; delay = min(2*delay, 10*time.Second) {
		err := call(&delay)
		if err == nil || slices.Contains([]connect.Code{connect.CodePermissionDenied, connect.CodeInvalidArgument, connect.CodeUnauthenticated}, connect.CodeOf(err)) {
			return err
		}
		select {
		case <-ctx.Done():
		case <-time.After(delay):
		}
	}
	return ctx.Err()
}

func (w *Worker) Run(ctx context.Context) error {
	lock, err := w.startup()
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	ctx, cancel := context.WithCancel(ctx)
	w.wg.Go(func() { w.quotaLoop(ctx) })
	err = retry(ctx, func(delay *time.Duration) error {
		stream, err := w.client.OpenCommandStream(ctx, connect.NewRequest(w.snapshot()))
		if err != nil {
			return err
		}
		select {
		case w.refresh <- 0:
		default:
		}
		for stream.Receive() {
			*delay = initialDelay
			w.command(ctx, stream.Msg().Command)
		}
		_ = stream.Close()
		if stream.Err() == nil {
			*delay = initialDelay
		}
		return cmp.Or(stream.Err(), io.EOF)
	})
	cancel()
	w.mu.Lock()
	var liveIDs []string
	for id, r := range w.runs {
		if r != nil {
			liveIDs = append(liveIDs, id)
		}
	}
	w.mu.Unlock()
	for _, id := range liveIDs {
		w.command(ctx, &pb.WorkerCommand{Kind: &pb.WorkerCommand_StopSession{StopSession: &pb.StopSessionCommand{SessionId: id}}})
	}
	w.wg.Wait()
	return err
}

func (w *Worker) quotaLoop(ctx context.Context) {
	timer := time.NewTimer(5 * time.Minute)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case delay := <-w.refresh:
			timer.Reset(delay)
			continue
		case <-timer.C:
		}
		qctx, cancel := context.WithTimeout(ctx, time.Minute)
		q := &pb.ReportQuotaRequest{HostId: w.HostID, WorkerBootId: w.boot}
		for _, p := range w.profiles {
			if p.Home != "" {
				if r, err := w.provider(p).ReadQuota(qctx, p); err == nil && r != nil {
					q.Reports = append(q.Reports, r)
				}
			}
		}
		_, _ = w.client.ReportQuota(qctx, connect.NewRequest(q))
		cancel()
		timer.Reset(5 * time.Minute)
	}
}

// A report keeps its payload and boot across transient disconnects. Partial messages are expendable.
func (w *Worker) deliver(ctx context.Context, msg any) {
	_ = retry(ctx, func(_ *time.Duration) error {
		attempt, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		switch q := msg.(type) {
		case *pb.ReportCommandResultRequest:
			_, err := w.client.ReportCommandResult(attempt, connect.NewRequest(q))
			return err
		case *pb.ReportEventsRequest:
			q.HostId, q.WorkerBootId = w.HostID, w.boot
			reply, err := w.client.ReportEvents(attempt, connect.NewRequest(q))
			if err == nil {
				for _, id := range reply.Msg.FencedSessionIds {
					w.command(ctx, &pb.WorkerCommand{Kind: &pb.WorkerCommand_StopSession{StopSession: &pb.StopSessionCommand{SessionId: id}}})
				}
			}
			if len(q.Events) > 0 && !slices.ContainsFunc(q.Events, func(e *pb.SessionEvent) bool { return !e.GetMessage().GetPartial() }) {
				return nil
			}
			return err
		}
		return nil
	})
}

func refused(code pb.RefusalCode, msg string) error {
	return &driver.RefusalError{Code: code, Message: msg}
}

func (w *Worker) command(ctx context.Context, c *pb.WorkerCommand) {
	start, stop, key := c.GetStartRun(), c.GetStopSession(), c.GetCommandId()
	if key == "" && stop == nil {
		return
	}
	id := cmp.Or(start.GetSessionId(), stop.GetSessionId(), c.GetSendInput().GetSessionId(), c.GetAnswerInteraction().GetSessionId(), c.GetCancelTurn().GetSessionId())
	w.mu.Lock()
	if cached, found := w.results[key]; key != "" && found {
		w.mu.Unlock()
		if cached != nil {
			w.wg.Go(func() { w.deliver(ctx, cached) })
		}
		return
	}
	if key != "" {
		w.results[key] = nil
	}
	r, known := w.runs[id]
	if start != nil && !known && validID(id) {
		r = &session{jobs: make(chan func(), 64)}
		r.ctx, r.cancel = context.WithCancel(ctx)
		w.runs[id] = r
		w.wg.Go(func() {
			for job := range r.jobs {
				job()
			}
		})
	}
	if stop != nil {
		w.runs[id] = r
		if r != nil {
			r.cancel()
		}
	}
	res := &pb.ReportCommandResultRequest{CommandId: key, HostId: w.HostID, WorkerBootId: w.boot, Dispatch: pb.DispatchState_DISPATCH_STATE_ACKED}
	dir := filepath.Join(w.root, "attach", id)
	var dial func() error
	if a := c.GetAttachShell(); a != nil {
		v, _ := w.shells.Load(a.ShellId)
		s, _ := v.(*shell)
		dial = w.attach(s, a.AttachId)
	}
	run := func() {
		var err error
		if id != "" && stop == nil && (start == nil || validID(id)) && (r == nil || r.ctx.Err() != nil) {
			err = refused(pb.RefusalCode_REFUSAL_CODE_SESSION_ENDED, "session ended")
		} else {
			switch v := c.Kind.(type) {
			case *pb.WorkerCommand_StartRun:
				if !validID(id) {
					err = refused(pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "invalid session id")
				} else if !known {
					err = w.start(ctx, r, v.StartRun)
				}
				if err == nil {
					res.Result = &pb.ReportCommandResultRequest_RunStarted{RunStarted: &pb.LiveSessionWitness{SessionId: id, Pid: int64(r.h.PID())}}
				}
			case *pb.WorkerCommand_StopSession:
				if r != nil {
					if r.h != nil {
						select {
						case <-r.h.Done():
						default:
							err = r.p.Close(context.WithoutCancel(ctx), r.h)
						}
					}
					if err == nil {
						err = os.RemoveAll(dir)
					}
				}
			case *pb.WorkerCommand_SendInput:
				r.ordinal++
				files, se := stage(dir, r.ordinal, v.SendInput.Attachments)
				if se != nil {
					err = se
				} else {
					var turn string
					turn, err = r.p.SendTurn(r.ctx, r.h, driver.TurnInput{Text: v.SendInput.Text, Attachments: files})
					res.Result = &pb.ReportCommandResultRequest_TurnAccepted{TurnAccepted: &pb.TurnAccepted{TurnId: turn}}
				}
			case *pb.WorkerCommand_AnswerInteraction:
				_, err = r.p.Answer(r.ctx, r.h, v.AnswerInteraction.ProviderRequestId, v.AnswerInteraction.Answer)
			case *pb.WorkerCommand_CancelTurn:
				err = r.p.Cancel(r.ctx, r.h, v.CancelTurn.TurnId)
			case *pb.WorkerCommand_ReadDiff:
				d, de := readDiff(ctx, v.ReadDiff.Cwd)
				res.Result, err = &pb.ReportCommandResultRequest_Diff{Diff: d}, de
			case *pb.WorkerCommand_OpenShell:
				if _, ok := w.shells.Load(v.OpenShell.ShellId); !ok {
					err = w.openShell(ctx, v.OpenShell)
				}
			case *pb.WorkerCommand_CloseShell:
				if v, ok := w.shells.Load(v.CloseShell.ShellId); ok {
					s := v.(*shell)
					s.cancel()
					<-s.done
				}
			case *pb.WorkerCommand_AttachShell:
				err = dial()
			default:
				err = refused(pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "unknown command")
			}
		}
		w.mu.Lock()
		if r != nil && w.runs[id] == r && ((start != nil && !known && err != nil) || (stop != nil && (err == nil || ctx.Err() != nil))) {
			r.cancel()
			close(r.jobs)
			w.runs[id] = nil
		}
		if key != "" {
			if err != nil {
				res.Dispatch, res.ErrorCode, res.ErrorMessage = pb.DispatchState_DISPATCH_STATE_FAILED, pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR, err.Error()
				if e, ok := errors.AsType[*driver.RefusalError](err); ok {
					res.Dispatch, res.ErrorCode = pb.DispatchState_DISPATCH_STATE_REFUSED, e.Code
				}
			}
			if err != nil && (c.GetOpenShell() != nil || stop != nil) {
				delete(w.results, key)
				w.wg.Go(func() {
					attempt, cancel := context.WithTimeout(ctx, 10*time.Second)
					defer cancel()
					_, _ = w.client.ReportCommandResult(attempt, connect.NewRequest(res))
				})
			} else {
				w.results[key] = res
				w.recent = append(w.recent, key)
				if len(w.recent) > 256 {
					delete(w.results, w.recent[0])
					w.recent = w.recent[1:]
				}
				w.wg.Go(func() { w.deliver(ctx, res) })
			}
		}
		w.mu.Unlock()
	}
	if r != nil {
		r.jobs <- run
	}
	w.mu.Unlock()
	if r == nil {
		if c.GetOpenShell() != nil || c.GetCloseShell() != nil {
			run()
		} else {
			w.wg.Go(run)
		}
	}
}

func (w *Worker) start(ctx context.Context, r *session, c *pb.StartRunCommand) (err error) {
	p := w.profiles[c.ProfileKey]
	if p.Home == "" {
		return refused(pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "profile unavailable")
	}
	cfg := driver.StartConfig{SessionID: c.SessionId, CWD: c.Cwd, Profile: p, AddDirs: c.AddDirs,
		Model: c.Model, Effort: c.Effort, NativeID: c.ResumeNativeId, CallerToken: c.CallerToken}
	if c.CreateWorktree {
		if cfg.CWD, err = CreateWorktree(r.ctx, c.Cwd, c.SessionId); err != nil {
			return err
		}
	}
	r.p = w.provider(p)
	var h driver.RunHandle
	if cfg.NativeID == "" {
		h, err = r.p.Start(r.ctx, cfg)
	} else {
		h, err = r.p.Resume(r.ctx, driver.ResumeConfig(cfg))
	}
	var unrecord func()
	if err == nil && (h == nil || h.PID() <= 0) {
		err = errors.New("provider returned no live process")
	}
	if err == nil {
		unrecord, err = w.record(c.SessionId, h.PID())
	}
	w.mu.Lock()
	if r.ctx.Err() != nil {
		err = refused(pb.RefusalCode_REFUSAL_CODE_SESSION_ENDED, "session ended")
	}
	if err == nil {
		r.h = h
	}
	w.mu.Unlock()
	if err != nil {
		if h != nil && r.p.Close(context.WithoutCancel(ctx), h) == nil && unrecord != nil {
			unrecord()
		}
		return err
	}
	w.wg.Go(func() {
		<-h.Done()
		unrecord()
		w.command(ctx, &pb.WorkerCommand{Kind: &pb.WorkerCommand_StopSession{StopSession: &pb.StopSessionCommand{SessionId: c.SessionId}}})
	})
	w.wg.Go(func() {
		if c.CreateWorktree {
			e := &pb.SessionEvent{SessionId: c.SessionId, WorkerSeq: 1, TsUnixMs: time.Now().UnixMilli(),
				Payload: &pb.SessionEvent_WorktreeBound{WorktreeBound: &pb.WorktreeBoundEvent{WorktreePath: cfg.CWD}}}
			w.deliver(ctx, &pb.ReportEventsRequest{Events: []*pb.SessionEvent{e}})
		}
		events := h.Events()
		for first := range events {
			batch := []*pb.SessionEvent{first}
			for range len(events) {
				batch = append(batch, <-events)
			}
			for _, e := range batch {
				if c.CreateWorktree && e.WorkerSeq > 0 {
					e.WorkerSeq++
				}
				if turn := e.GetTurnLifecycle(); turn != nil && !turn.Started {
					select {
					case w.refresh <- time.Second:
					default:
					}
				}
			}
			w.deliver(ctx, &pb.ReportEventsRequest{Events: batch})
		}
	})
	return nil
}

func validID(s string) bool {
	return filepath.IsLocal(s) && s != "." && !strings.Contains(s, ":") && s == filepath.Base(s)
}

func git(ctx context.Context, cwd string, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "git", append([]string{"--no-optional-locks", "-C", cwd}, args...)...)
}

func CreateWorktree(ctx context.Context, cwd, id string) (string, error) {
	if !validID(id) {
		return "", errors.New("invalid worktree id")
	}
	root, err := git(ctx, cwd, "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(strings.TrimSpace(string(root)), ".skid-worktrees", id)
	if b, err := git(ctx, cwd, "worktree", "add", "--detach", dir, "HEAD").CombinedOutput(); err != nil {
		return "", fmt.Errorf("git worktree: %w: %s", err, b)
	}
	return dir, nil
}

const diffLimit = 512 << 10

type diffPrefix []byte

func (b *diffPrefix) Write(data []byte) (int, error) {
	*b = append(*b, data[:min(len(data), diffLimit+1-len(*b))]...)
	return len(data), nil
}

func readDiff(ctx context.Context, cwd string) (*pb.DiffPayload, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	info, err := git(ctx, cwd, "rev-parse", "--is-inside-work-tree", "--revs-only", "HEAD").Output()
	inside, revision, _ := strings.Cut(string(info), "\n")
	if err != nil || inside != "true" {
		if _, ok := errors.AsType[*exec.ExitError](err); ok {
			err = ctx.Err()
		}
		return &pb.DiffPayload{}, err
	}
	branch, be := git(ctx, cwd, "branch", "--show-current").Output()
	status, se := git(ctx, cwd, "status", "--porcelain").Output()
	cmd := git(ctx, cwd, append([]string{"diff", "--no-ext-diff", "--no-textconv", "--no-color"}, strings.Fields(revision)...)...)
	var out diffPrefix
	cmd.Stdout = &out
	err = cmd.Run()
	return &pb.DiffPayload{IsGitRepo: true, Branch: strings.TrimSpace(string(branch)), StatusPorcelain: string(status),
		Truncated: len(out) > diffLimit, UnifiedDiff: strings.ToValidUTF8(string(out[:min(len(out), diffLimit)]), "")}, errors.Join(be, se, err)
}

var unsafeFilename = regexp.MustCompile("[^A-Za-z0-9._-]")

func stage(dir string, ord int, uploads []*pb.AttachmentUpload) ([]driver.StagedAttachment, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	var files []driver.StagedAttachment
	for i, u := range uploads {
		name, data := unsafeFilename.ReplaceAllString(filepath.Base(u.GetFilename()), ""), u.GetData()
		if !validID(name) {
			name = "file"
		}
		path := filepath.Join(dir, fmt.Sprintf("%d-%d-%.64s", ord, i, name))
		if rel, err := filepath.Rel(dir, path); err != nil || !validID(rel) {
			return nil, errors.New("attachment escapes session directory")
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return nil, err
		}
		_, err = f.Write(data)
		if err = errors.Join(err, f.Close()); err != nil {
			return nil, err
		}
		files = append(files, driver.StagedAttachment{Filename: u.GetFilename(), MimeType: u.GetMimeType(), HostPath: path,
			SizeBytes: int64(len(data)), SHA256: fmt.Sprintf("%x", sha256.Sum256(data))})
	}
	return files, nil
}
