package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	"github.com/NielsdaWheelz/skid2/gen/skid/v1/skidv1connect"
	"github.com/NielsdaWheelz/skid2/internal/driver"
	"google.golang.org/protobuf/proto"
)

func TestReadQuotaEmptyKey(t *testing.T) {
	w, results := barrierWorker(t)
	w.command(t.Context(), &pb.WorkerCommand{CommandId: "quota", Kind: &pb.WorkerCommand_ReadQuotaProfileKey{ReadQuotaProfileKey: ""}})
	w.wg.Wait()
	if len(results) != 1 {
		t.Fatalf("expected one receipt, got %d", len(results))
	}
	if r := <-results; r.CommandId != "quota" || r.ErrorCode != pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT || r.ErrorMessage != "unknown profile" || r.Result != nil {
		t.Fatal(r)
	}
}

func TestReadQuotaShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := &worker{profiles: map[string]profileSlot{"test": {Profile: driver.Profile{Home: t.TempDir()}}}}
		ctx, cancel := context.WithCancel(t.Context())
		var probe context.Context
		w.quota = func(ctx context.Context, _ driver.Profile) (*pb.UsageReading, error) {
			probe = ctx
			<-ctx.Done()
			return nil, ctx.Err()
		}
		w.command(ctx, &pb.WorkerCommand{CommandId: "quota", Kind: &pb.WorkerCommand_ReadQuotaProfileKey{ReadQuotaProfileKey: "test"}})
		synctest.Wait()
		cancel()
		w.wg.Wait()
		if deadline, ok := probe.Deadline(); !ok || time.Until(deadline) != 15*time.Second || probe.Err() != context.Canceled {
			t.Fatal(probe)
		}
	})
}

func TestProfileRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := profileSlot{driver.Profile{Key: "test", Home: t.TempDir()}, make(chan struct{}, 1)}
		w := &worker{profiles: map[string]profileSlot{p.Key: p}}
		w.info = []*pb.ProfileInfo{w.checkProfileInfo(t.Context(), p.Profile)}
		signedOut := &driver.RefusalError{Code: pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED}
		calls, last := 0, time.Now()
		intervals := []time.Duration{0, time.Hour + preflightTimeout + 30*time.Second, 30 * time.Second, 0, 5 * time.Minute, 30 * time.Second, time.Hour + 5*time.Minute}
		w.probe = func(ctx context.Context, p driver.Profile) ([]*pb.ModelInfo, error) {
			if d, ok := ctx.Deadline(); !ok || time.Until(d) != 10*time.Second {
				t.Errorf("missing probe timeout: %v", d)
			}
			if elapsed := time.Since(last); calls >= len(intervals) || elapsed != intervals[calls] {
				t.Errorf("probe %d after %v", calls+1, elapsed)
			}
			last, calls = time.Now(), calls+1
			switch calls {
			case 1, 3, 6:
				return []*pb.ModelInfo{{Id: "live"}}, nil
			case 4:
				return nil, signedOut
			default:
				return nil, errors.New("transient")
			}
		}
		go w.refreshProfile(t.Context(), 0, w.info[0], nil)
		advance := func(delay time.Duration, revision int64) *pb.ProfileInfo {
			t.Helper()
			time.Sleep(delay)
			synctest.Wait()
			q := w.registration()
			if q.CatalogRevision != revision {
				t.Fatal(q)
			}
			return q.Profiles[0]
		}
		first := advance(0, 1)
		// The first caller times out, but its probe still blocks the hourly refresh.
		key := fmt.Sprintf("profile-settings:%d:%s", p.Provider, p.Home)
		_, _ = w.runProbe(t.Context(), key, func() (string, error) {
			time.Sleep(time.Hour + preflightTimeout + time.Second)
			return "", nil
		})
		if info := advance(time.Hour, 1); info != first || len(info.Models) != 1 {
			t.Fatal("preflight timeout discarded the catalog", info)
		}
		advance(2*30*time.Second, 1)
		p.wake <- struct{}{}
		if p := advance(0, 2); p.UnavailableReason != "signed out" || len(p.Models) != 0 || first.Models[0].Id != "live" {
			t.Fatal("sign-out should clear only the new snapshot", p)
		}
		if p := advance(5*time.Minute, 2); p.UnavailableReason != "signed out" {
			t.Fatal("transient error cleared sign-out", p)
		}
		if p := advance(30*time.Second, 3); p.UnavailableReason != "" || len(p.Models) != 1 {
			t.Fatal("sign-in did not restore profile", p)
		}
		check(t, os.Remove(p.Home))
		if p := advance(time.Hour, 4); len(p.Models) != 0 || p.UnavailableReason == "" {
			t.Fatal("missing profile still advertised", p)
		}
		check(t, os.Mkdir(p.Home, 0700))
		if p := advance(5*time.Minute, 5); p.UnavailableReason != "" || calls != len(intervals) {
			t.Fatal("profile did not recover", p)
		}
	})
}

func TestProfileRefreshTimeoutKeepsInitialReason(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := workerAt(t, nil)
		p := w.profiles["test"]
		key := fmt.Sprintf("profile-settings:%d:%s", p.Provider, p.Home)
		w.probes[key] = &probe{done: make(chan struct{})}
		w.info[0].UnavailableReason = "signed out"
		go w.refreshProfile(t.Context(), 0, w.info[0], nil)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if q := w.registration(); q.Profiles[0].UnavailableReason != "signed out" || q.CatalogRevision != 0 {
			t.Fatal(q)
		}
	})
}

func TestRetryAndPostBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transient := connect.NewError(connect.CodeUnavailable, errors.New("lost"))
		denied := connect.NewError(connect.CodePermissionDenied, errors.New("fenced"))
		start := time.Now()
		steps := []int64{0, 500, 1000, 2000, 4000, 8000, 10000, 10000}
		err := retry(t.Context(), func(_ *time.Duration) error {
			if elapsed := time.Since(start).Milliseconds(); elapsed != steps[0] {
				t.Fatalf("retry after %d ms, want %d", elapsed, steps[0])
			}
			start, steps = time.Now(), steps[1:]
			if len(steps) == 0 {
				return denied
			}
			return transient
		})
		if err != denied {
			t.Fatal(err)
		}
		for _, durable := range []bool{false, true} {
			calls := 0
			start = time.Now()
			post(t.Context(), durable, func(ctx context.Context) error {
				if d, ok := ctx.Deadline(); !ok || time.Until(d) != 10*time.Second {
					t.Fatal(d)
				}
				calls++
				if calls == 1 {
					return transient
				}
				return nil
			})
			if durable && (calls != 2 || time.Since(start) != 500*time.Millisecond) || !durable && calls != 1 {
				t.Fatal(calls, time.Since(start))
			}
		}
	})
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func testGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %v %s", args, err, out)
	}
	return string(out)
}

func TestDiffAndWorktree(t *testing.T) {
	ctx := t.Context()
	t.Setenv("LC_ALL", "C")
	t.Setenv("GIT_GLOB_PATHSPECS", "1")
	base, err := filepath.EvalSymlinks(t.TempDir())
	check(t, err)
	dir := filepath.Join(base, "repo\nwith space ")
	sub := filepath.Join(dir, "sub")
	check(t, os.MkdirAll(sub, 0700))
	git := func(args ...string) { testGit(t, dir, args...) }
	diff := func(path string) *pb.DiffPayload {
		t.Helper()
		d, err := (&worker{}).readDiff(ctx, sub, path, false)
		check(t, err)
		return d
	}
	if diff("").IsGitRepo {
		t.Fatal("non-git dir")
	}
	if _, err := CreateWorktree(ctx, sub, "session"); err == nil || !strings.Contains(err.Error(), "not a git repository") {
		t.Fatal("missing git stderr", err)
	}
	git("init", "-b", "trunk")
	git("config", "diff.relative", "true")
	git("config", "diff.noprefix", "true")
	git("config", "core.autocrlf", "true")
	write := func(name, s string) {
		t.Helper()
		check(t, os.WriteFile(filepath.Join(dir, name), []byte(s), 0600))
	}
	write("file[1]", "base\n")
	write("file1", "other\n")
	git("add", ".")
	if d := diff(""); !d.IsGitRepo || d.Branch != "trunk" || d.RepoRoot != dir || !strings.Contains(d.UnifiedDiff, "+base") {
		t.Fatal(d)
	}
	git("-c", "user.name=test", "-c", "user.email=test@example.invalid", "commit", "-m", "first")
	write("file[1]", "changed\n")
	git("rm", "file1")
	write("new\nfile", "fresh\n")
	d := diff("file[1]")
	if len(d.Files) != 3 || !proto.Equal(d.Files[0], &pb.DiffFile{Status: "D ", Path: "file1", IsDeleted: true}) ||
		!proto.Equal(d.Files[1], &pb.DiffFile{Status: " M", Path: "file[1]"}) ||
		!proto.Equal(d.Files[2], &pb.DiffFile{Status: "??", Path: "new\nfile"}) ||
		!strings.Contains(d.UnifiedDiff, "diff --git a/file[1] b/file[1]") || strings.Contains(d.UnifiedDiff, "-other") {
		t.Fatal(d)
	}
	if d := diff("new\nfile"); !strings.Contains(d.UnifiedDiff, "diff --git \"a/new\\nfile\" \"b/new\\nfile\"") || !strings.Contains(d.UnifiedDiff, "+fresh") || strings.Contains(d.UnifiedDiff, "+changed") {
		t.Fatal(d)
	}
	write("-", "dash\n")
	if d := diff("-"); !strings.Contains(d.UnifiedDiff, "diff --git a/./- b/./-") || !strings.Contains(d.UnifiedDiff, "+dash") {
		t.Fatal(d)
	}
	write("cached", "keep\n")
	git("add", "cached")
	git("-c", "user.name=test", "-c", "user.email=test@example.invalid", "commit", "-m", "second")
	git("rm", "--cached", "cached")
	if d := diff("cached"); !strings.Contains(d.UnifiedDiff, "-keep") {
		t.Fatal(d)
	}
	for _, path := range []string{"../escape", "/absolute", "a\x00b"} {
		if _, err := (&worker{}).readDiff(ctx, sub, path, false); driver.ErrorCode(err) != pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT {
			t.Fatalf("path %q: %v", path, err)
		}
	}

	worktree, err := CreateWorktree(ctx, sub, "session")
	if err != nil || worktree != filepath.Join(dir, ".skid-worktrees", "session") {
		t.Fatalf("%q %v", worktree, err)
	}
	if _, err = CreateWorktree(ctx, dir, "../escape"); err == nil {
		t.Fatal("invalid worktree id accepted")
	}
	write("file[1]", strings.Repeat("abcdefghijklmnopqrstuvwxyz\n", 30000))
	if d := diff(""); !d.Truncated || len(d.UnifiedDiff) != 512<<10 {
		t.Fatalf("truncation=%v len=%d", d.Truncated, len(d.UnifiedDiff))
	}
	if d, err := (&worker{}).readDiff(ctx, dir, "", true); err != nil || d.Truncated || d.Branch != "trunk" || len(d.Files) == 0 || d.UnifiedDiff != "" {
		t.Fatal(d, err)
	}
	for i := range 2001 {
		write(fmt.Sprintf(".skid-worktrees/session/file-%04d", i), "")
	}
	if d, err := (&worker{}).readDiff(ctx, worktree, "", true); err != nil || !d.Truncated || len(d.Files) != 2000 || d.UnifiedDiff != "" {
		t.Fatalf("files=%d truncated=%v error=%v", len(d.GetFiles()), d.GetTruncated(), err)
	}
	check(t, os.Remove(sub))
	if _, err := (&worker{}).readDiff(ctx, sub, "", false); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("deleted cwd: %v", err)
	}
}

// Only starts and stops run here. Block release of the old writer in Close.
type barrier struct {
	driver.RunHandle
	done        chan struct{}
	beforeClose func() error
}

func (b *barrier) Done() <-chan struct{}          { return b.done }
func (b *barrier) NextEvents() []*pb.SessionEvent { return nil }
func (b *barrier) Close(context.Context) error {
	defer close(b.done)
	if b.beforeClose != nil {
		return b.beforeClose()
	}
	return nil
}

type capture func(proto.Message, *http.Response) error

func (record capture) RoundTrip(r *http.Request) (*http.Response, error) {
	defer func() { _ = r.Body.Close() }()
	data, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	var msg proto.Message = new(pb.ReportCommandResultRequest)
	res := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/proto"}}, Body: http.NoBody}
	switch r.URL.Path {
	case skidv1connect.WorkerServiceOpenCommandStreamProcedure:
		msg, data = new(pb.OpenCommandStreamRequest), data[5:]
		res.Header.Set("Content-Type", "application/connect+proto")
	case skidv1connect.WorkerServiceReportEventsProcedure:
		msg = new(pb.ReportEventsRequest)
	case skidv1connect.WorkerServiceUpdateProfilesProcedure:
		msg = new(pb.UpdateProfilesRequest)
	}
	if err := proto.Unmarshal(data, msg); err != nil {
		return nil, err
	}
	if err := record(msg, res); err != nil {
		return nil, err
	}
	return res, nil
}

func workerAt(t *testing.T, record capture) *worker {
	p := driver.Profile{Key: "test", Home: t.TempDir()}
	w := &worker{
		client: skidv1connect.NewWorkerServiceClient(&http.Client{Transport: record}, "http://worker"),
		host:   "host", root: t.TempDir(),
		profiles: map[string]profileSlot{p.Key: {Profile: p}},
		runs:     map[string]*session{},
		draining: map[*session]struct{}{},
	}
	w.info = []*pb.ProfileInfo{w.checkProfileInfo(t.Context(), p)}
	return w
}

type receipts chan *pb.ReportCommandResultRequest

func barrierWorker(t *testing.T) (*worker, receipts) {
	out := make(receipts, 4)
	w := workerAt(t, func(m proto.Message, _ *http.Response) error { out <- m.(*pb.ReportCommandResultRequest); return nil })
	return w, out
}

func (out receipts) expect(t *testing.T, want map[string]bool) {
	t.Helper()
	for len(want) > 0 {
		r := <-out
		if failed, ok := want[r.CommandId]; !ok || failed != (r.ErrorCode != 0) || failed != (r.ErrorMessage != "") {
			t.Fatal(r)
		}
		delete(want, r.CommandId)
	}
}

func TestCatalogPublication(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		requests := make(chan proto.Message, 4)
		first, drop := io.Pipe()
		second, resume := io.Pipe()
		defer func() { _ = drop.Close(); _ = resume.Close() }()
		w := workerAt(t, func(m proto.Message, res *http.Response) error {
			if _, ok := m.(*pb.OpenCommandStreamRequest); ok {
				res.Body, first = first, second
			}
			requests <- m
			return nil
		})
		p := driver.Profile{Key: "slow", Home: t.TempDir()}
		w.profiles[p.Key] = profileSlot{Profile: p}
		w.info = append(w.info, w.checkProfileInfo(ctx, p))
		var slow context.Context
		probing, release := make(chan string, 4), make(chan struct{})
		w.probe = func(ctx context.Context, p driver.Profile) ([]*pb.ModelInfo, error) {
			probing <- p.Key
			if p.Key == "slow" {
				slow = ctx
				waitFor(ctx, release)
			}
			return []*pb.ModelInfo{{Id: p.Key}}, ctx.Err()
		}
		done := make(chan error, 1)
		go func() { done <- w.run(ctx) }()
		initial := (<-requests).(*pb.OpenCommandStreamRequest)
		synctest.Wait()
		if initial.CatalogRevision != 0 || len(probing) != 0 || len(initial.Profiles[0].Models) != 0 {
			t.Fatal(initial)
		}
		ack := func(w *io.PipeWriter) {
			_, err := w.Write(make([]byte, 5)) // empty Connect envelope
			check(t, err)
			synctest.Wait()
		}
		ack(drop)
		fast := (<-requests).(*pb.UpdateProfilesRequest)
		if fast.CatalogRevision != 1 || fast.WorkerBootId != initial.WorkerBootId || fast.HostId != initial.HostId || fast.Profiles[0].Models[0].Id != "test" || len(fast.Profiles[1].Models) != 0 {
			t.Fatal(fast)
		}
		check(t, drop.Close())
		q := (<-requests).(*pb.OpenCommandStreamRequest)
		if q.CatalogRevision != 1 || q.Profiles[0].Models[0].Id != "test" || slow == nil || slow.Err() != nil {
			t.Fatal("reconnect lost catalog or interrupted slow probe", q)
		}
		// The old hub accepts revision 2 after the new registration sampled revision 1.
		close(release)
		full := (<-requests).(*pb.UpdateProfilesRequest)
		if full.CatalogRevision != 2 || full.Profiles[1].Models[0].Id != "slow" || full.Profiles[0].Models[0].Id != "test" {
			t.Fatal(full)
		}
		ack(resume)
		if len(requests) != 1 || !proto.Equal(<-requests, full) || len(probing) != 2 {
			t.Fatal("catalog was not republished or probes restarted")
		}
		cancel()
		_ = resume.Close()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	})
}

func TestLateBirthStopRetriesOnlyItsReceipt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempts := map[string]int{}
		w := workerAt(t, func(m proto.Message, _ *http.Response) error {
			key := m.(*pb.ReportCommandResultRequest).CommandId
			attempts[key]++
			if attempts[key] == 1 {
				return connect.NewError(connect.CodeUnavailable, errors.New("lost"))
			}
			return nil
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		run := &session{sessionID: "s", incarnation: 31, ctx: ctx, cancel: cancel, loopDone: make(chan struct{})}
		w.runs["s"], w.draining[run] = run, struct{}{}
		w.stop(t.Context(), "s", 0, "stop:s:0")
		w.wg.Wait()
		w.report(t.Context(), &pb.ReportCommandResultRequest{CommandId: "input"}, nil)
		w.wg.Wait()
		if ctx.Err() != nil || w.runs["s"] != run || attempts["stop:s:0"] != 2 || attempts["input"] != 1 {
			t.Fatal(ctx.Err(), attempts)
		}
	})
}

func TestWorkerStartupReapsPriorGroup(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	root := t.TempDir()
	old := filepath.Join(root, "attach", "abandoned")
	check(t, os.MkdirAll(old, 0700))
	check(t, os.Mkdir(filepath.Join(root, "pgids"), 0700))
	cmd := exec.CommandContext(ctx, "sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	check(t, cmd.Start())
	wait := make(chan error, 1)
	go func() { wait <- cmd.Wait() }()
	check(t, os.WriteFile(filepath.Join(root, "pgids", "abandoned"), fmt.Append(nil, cmd.Process.Pid), 0600))
	denied := connect.NewError(connect.CodePermissionDenied, errors.New("end"))
	w := workerAt(t, func(_ proto.Message, _ *http.Response) error {
		if err := (&worker{root: root}).run(ctx); !errors.Is(err, syscall.EWOULDBLOCK) {
			t.Error("duplicate worker", err)
		}
		return denied
	})
	w.root = root
	if err := w.run(ctx); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatal(err)
	}
	if err := <-wait; err == nil || ctx.Err() != nil || !cmd.ProcessState.Sys().(syscall.WaitStatus).Signaled() {
		t.Fatal("prior group", err)
	}
	if _, err := os.Stat(old); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("abandoned staging", err)
	}
}

func TestWorkerCWD(t *testing.T) {
	dir := t.TempDir()
	w := &worker{profiles: map[string]profileSlot{"test": {Profile: driver.Profile{Home: dir}}}}
	file := filepath.Join(dir, "file")
	check(t, os.WriteFile(file, nil, 0600))
	if w.checkProfileInfo(t.Context(), driver.Profile{Home: file}).UnavailableReason == "" {
		t.Fatal("file advertised as profile directory")
	}
	for _, cwd := range []string{filepath.Join(dir, "missing"), file} {
		for _, tree := range []bool{false, true} {
			start := &pb.StartRunCommand{ProfileKey: "test", Cwd: cwd, CreateWorktree: tree}
			cmd := &pb.WorkerCommand{CommandId: "input:cwd", Kind: &pb.WorkerCommand_StartRun{StartRun: start}}
			_, failed, err := w.runSession(t.Context(), &session{ctx: t.Context()}, cmd, nil)
			if failed != cmd.CommandId || driver.ErrorCode(err) != pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT || err.Error() != "working directory unavailable: "+cwd {
				t.Fatal(err)
			}
		}
	}
}

func TestUnreadableHome(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read mode 000 directories")
	}
	w, _ := barrierWorker(t)
	w.homeDir = t.TempDir()
	check(t, os.Chmod(w.homeDir, 0))
	if err := driver.CheckProfileSettings(driver.Profile{Home: w.homeDir}); !errors.Is(err, os.ErrPermission) {
		t.Fatal(err)
	}
	_, _, err := w.runSession(t.Context(), &session{ctx: t.Context()}, startCommand("plain"), nil)
	if driver.ErrorCode(err) != pb.RefusalCode_REFUSAL_CODE_PERMISSION_DENIED {
		t.Fatal(err)
	}
}

func TestWakeWaitsForAllDrainingIncarnations(t *testing.T) {
	for _, tc := range []struct {
		reverse bool
		native  string
	}{{false, "same"}, {true, "same"}, {false, ""}} {
		t.Run(fmt.Sprintf("reverse=%t/native=%s", tc.reverse, tc.native), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, results := barrierWorker(t)
				release := make(chan struct{})
				opened := make(chan int64, 2)
				w.open = func(_ context.Context, c driver.StartConfig) (driver.RunHandle, error) {
					opened <- c.Incarnation
					if c.Incarnation == 0 || c.Incarnation == 3 && tc.reverse {
						<-release
						return &barrier{done: make(chan struct{}), beforeClose: func() error { <-release; return nil }}, nil
					}
					return nil, errors.New("replacement opened")
				}
				start := func(inc int64) {
					run := &pb.StartRunCommand{SessionId: "s", ProfileKey: "test", Incarnation: inc, ResumeNativeId: tc.native}
					w.command(t.Context(), &pb.WorkerCommand{CommandId: fmt.Sprint(inc), Kind: &pb.WorkerCommand_StartRun{StartRun: run}})
				}
				start(0)
				if <-opened != 0 || len(w.registration().LiveRuns) != 0 || w.runs["s"].ctx.Err() == nil {
					t.Fatal("unpublished run not cancelled at registration")
				}
				start(3)
				first, last := "3", "0"
				if tc.reverse {
					release <- struct{}{}
					release <- struct{}{}
					if inc := <-opened; inc != 3 {
						t.Fatal(inc)
					}
					first, last = last, first
				}
				w.stop(t.Context(), "s", 3, "stop:s:3")
				results.expect(t, map[string]bool{first: true})
				start(5)
				for range 2 {
					synctest.Wait()
					if len(opened) != 0 || len(results) != 0 {
						t.Fatal("s:5 opened or stop:s:3 confirmed before writer closed", last)
					}
					release <- struct{}{}
				}
				w.wg.Wait()
				if inc := <-opened; inc != 5 {
					t.Fatal(inc)
				}
				results.expect(t, map[string]bool{last: true, "5": true, "stop:s:3": false})
			})
		})
	}
}

func TestReconnectStopsBeforeResume(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, results := barrierWorker(t)
		w.control = driver.ControlEndpoint{Binary: "/bin/skid", HubURL: "unix:///tmp/hub.sock"}
		w.profiles["other"] = profileSlot{Profile: driver.Profile{Key: "other", Home: t.TempDir()}}
		release := make(chan struct{})
		opened := make(chan string, 2)
		w.open = func(_ context.Context, c driver.StartConfig) (driver.RunHandle, error) {
			if c.Control != w.control {
				t.Errorf("lost control endpoint: %v", c.Control)
			}
			opened <- c.SessionID
			b := &barrier{done: make(chan struct{})}
			if c.SessionID == "old" {
				b.beforeClose = func() error { <-release; return nil }
			}
			return b, nil
		}
		start := func(id, key, native string) {
			run := &pb.StartRunCommand{SessionId: id, ProfileKey: key, ResumeNativeId: native}
			w.command(t.Context(), &pb.WorkerCommand{CommandId: id, Kind: &pb.WorkerCommand_StartRun{StartRun: run}})
		}
		expect := func(id string) {
			t.Helper()
			if got := <-opened; got != id {
				t.Fatalf("opened %s before %s", got, id)
			}
			synctest.Wait()
			if len(results) != 0 {
				t.Fatal("unexpected start receipt", <-results)
			}
		}
		start("old", "test", "same")
		expect("old")
		if runs := w.registration().LiveRuns; len(runs) != 1 || runs[0].SessionId != "old" || runs[0].Incarnation != 0 {
			t.Fatal(runs)
		}
		w.stop(t.Context(), "old", 0, "stop:old:0")
		start("new", "test", "same")
		start("birth", "test", "")
		expect("birth")
		start("independent", "other", "different")
		expect("independent")
		synctest.Wait()
		if len(opened) != 0 || len(results) != 0 {
			t.Fatal("resumed while old writer closing")
		}
		close(release)
		synctest.Wait()
		if id := <-opened; id != "new" {
			t.Fatal(id)
		}
		results.expect(t, map[string]bool{"stop:old:0": false})
		for _, id := range []string{"new", "birth", "independent"} {
			w.stop(t.Context(), id, 0, "")
		}
		w.wg.Wait()
	})
}

func TestUnpublishedWorktreeCleanup(t *testing.T) {
	for _, stage := range []string{"before publish", "after checkout"} {
		t.Run(stage, func(t *testing.T) {
			dir, err := filepath.EvalSymlinks(t.TempDir())
			check(t, err)
			testGit(t, dir, "init", "-b", "trunk")
			testGit(t, dir, "-c", "user.name=test", "-c", "user.email=test@example.invalid", "commit", "--allow-empty", "-m", "base")
			tree := filepath.Join(dir, ".skid-worktrees", "s")
			w, results := barrierWorker(t)
			w.open = func(_ context.Context, c driver.StartConfig) (driver.RunHandle, error) {
				if c.CWD != tree || stage != "before publish" {
					t.Error("unexpected open", c.CWD)
				}
				w.stop(t.Context(), "s", 0, "stop:s:0")
				return &barrier{done: make(chan struct{}), beforeClose: func() error {
					if _, err := os.Stat(tree); err != nil {
						t.Error("removed before close", err)
					}
					return errors.New("close failure")
				}}, nil
			}
			if stage == "after checkout" {
				// Git has registered the worktree but worktree add hasn't returned.
				testGit(t, dir, "config", "core.hooksPath", dir)
				check(t, os.WriteFile(filepath.Join(dir, "post-checkout"), []byte("#!/bin/sh\ntouch ready\nexec sleep 30\n"), 0700))
			}
			run := &pb.StartRunCommand{SessionId: "s", ProfileKey: "test", Cwd: dir, CreateWorktree: true}
			w.command(t.Context(), &pb.WorkerCommand{CommandId: "start", Kind: &pb.WorkerCommand_StartRun{StartRun: run}})
			if stage == "after checkout" {
				for deadline := time.Now().Add(5 * time.Second); ; {
					if _, err := os.Stat(filepath.Join(tree, "ready")); err == nil {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("checkout hook did not run")
					}
					time.Sleep(5 * time.Millisecond)
				}
				w.stop(t.Context(), "s", 0, "stop:s:0")
			}
			wantFailure := map[string]bool{"start": true, "stop:s:0": stage == "before publish"}
			for range 2 {
				r := <-results
				if failed, ok := wantFailure[r.CommandId]; !ok || failed != (r.ErrorCode != 0) {
					t.Fatal(r)
				}
				delete(wantFailure, r.CommandId)
				if stage == "before publish" && !strings.Contains(r.ErrorMessage, "close failure") {
					t.Fatal("lost cleanup error", r)
				}
				if r.CommandId == "stop:s:0" {
					if _, err := os.Stat(tree); !errors.Is(err, os.ErrNotExist) || strings.Contains(testGit(t, dir, "worktree", "list", "--porcelain"), tree) {
						t.Fatal("worktree survived stop receipt", r, err)
					}
				}
			}
			w.wg.Wait()
		})
	}
}

func TestReportEventsWireSize(t *testing.T) {
	// Two 8 MiB texts exceed the budget once framed. A larger frame travels alone.
	var events []*pb.SessionEvent
	for i, size := range []int{8 << 20, 8 << 20, 17 << 20, 1, 1} {
		m := &pb.MessageEvent{Role: pb.MessageRole_MESSAGE_ROLE_ASSISTANT, Text: strings.Repeat("a", size)}
		events = append(events, &pb.SessionEvent{SessionId: "s", WorkerSeq: int64(i + 1), Payload: &pb.SessionEvent_Message{Message: m}})
	}
	var batches []int
	w := workerAt(t, func(msg proto.Message, _ *http.Response) error {
		q := msg.(*pb.ReportEventsRequest)
		n := len(q.Events)
		if !proto.Equal(q, &pb.ReportEventsRequest{HostId: "host", Events: events[:n]}) {
			t.Fatalf("report changed event at seq %d", events[0].WorkerSeq)
		}
		batches = append(batches, n)
		events = events[n:]
		return nil
	})
	w.deliver(t.Context(), &session{}, events)
	if !slices.Equal(batches, []int{1, 1, 1, 2}) {
		t.Fatal(batches)
	}
}

func startCommand(id string) *pb.WorkerCommand {
	start := &pb.StartRunCommand{SessionId: "s", ProfileKey: "test"}
	return &pb.WorkerCommand{CommandId: id, Kind: &pb.WorkerCommand_StartRun{StartRun: start}}
}

func sendCommand(id string) *pb.WorkerCommand {
	return &pb.WorkerCommand{CommandId: "input:" + id, Kind: &pb.WorkerCommand_SendInput{SendInput: &pb.SendInputCommand{SessionId: "s", Text: id}}}
}

type slowRun struct {
	barrier
	entered, releaseTurn, releaseControls chan struct{}
}

func (r *slowRun) SendTurn(context.Context, string, string, driver.TurnInput) error {
	close(r.entered)
	<-r.releaseTurn
	return nil
}

func (r *slowRun) Cancel(_ context.Context, turn string) error {
	if turn == "hold" {
		<-r.releaseControls
	}
	return nil
}

func (r *slowRun) Answer(_ context.Context, req string, _ *pb.InteractionAnswer) error {
	if req == "hold" {
		<-r.releaseControls
	}
	return nil
}

func TestControlsBypassSubmissionAndEachOther(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, results := barrierWorker(t)
		open := make(chan struct{})
		run := &slowRun{
			barrier: barrier{done: make(chan struct{})},
			entered: make(chan struct{}), releaseTurn: make(chan struct{}), releaseControls: make(chan struct{}),
		}
		w.open = func(context.Context, driver.StartConfig) (driver.RunHandle, error) {
			<-open
			return run, nil
		}
		ctx := t.Context()
		controls := func(id string) {
			w.command(ctx, &pb.WorkerCommand{CommandId: "cancel-" + id, Kind: &pb.WorkerCommand_CancelTurn{CancelTurn: &pb.CancelTurnCommand{SessionId: "s", TurnId: id}}})
			w.command(ctx, &pb.WorkerCommand{CommandId: "answer-" + id, Kind: &pb.WorkerCommand_AnswerInteraction{AnswerInteraction: &pb.AnswerInteractionCommand{SessionId: "s", ProviderRequestId: id}}})
		}
		w.command(ctx, startCommand("start:s:0"))
		controls("before")
		for range 2 {
			if res := <-results; res.ErrorCode != pb.RefusalCode_REFUSAL_CODE_SESSION_ENDED {
				t.Fatal(res)
			}
		}
		close(open)
		synctest.Wait()
		w.command(ctx, sendCommand("first"))
		<-run.entered
		now := time.Now()
		controls("hold")
		synctest.Wait()
		controls("free")
		results.expect(t, map[string]bool{"cancel-free": false, "answer-free": false})
		close(run.releaseControls)
		results.expect(t, map[string]bool{"cancel-hold": false, "answer-hold": false})
		if time.Since(now) != 0 || len(results) != 0 {
			t.Fatal("control blocked on prompt")
		}
		close(run.releaseTurn)
		synctest.Wait()
		if len(results) != 0 {
			t.Fatal("unexpected input receipt", <-results)
		}
		w.stop(ctx, "s", 0, "")
		w.wg.Wait()
	})
}

// Hold the second dispatch and exit delivery independently.
type terminalRun struct {
	barrier
	events  chan []*pb.SessionEvent
	failure chan error
}

func (r *terminalRun) NextEvents() []*pb.SessionEvent { return <-r.events }
func (r *terminalRun) SendTurn(context.Context, string, string, driver.TurnInput) error {
	return <-r.failure
}

func TestTerminalRefusalAfterExit(t *testing.T) {
	for _, code := range []pb.RefusalCode{pb.RefusalCode_REFUSAL_CODE_SESSION_CLOSING, pb.RefusalCode_REFUSAL_CODE_SESSION_ENDED, pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED} {
		t.Run(code.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				results := make(receipts, 4)
				deliver := make(chan struct{})
				attempts := 0
				w := workerAt(t, func(m proto.Message, _ *http.Response) error {
					if batch, ok := m.(*pb.ReportEventsRequest); ok {
						if batch.Events[0].GetSessionExited() == nil {
							t.Error(batch)
						}
						<-deliver
						return nil
					}
					res := m.(*pb.ReportCommandResultRequest)
					if res.CommandId == "input:failed" {
						select {
						case <-deliver:
						default:
							t.Error("refusal before exit delivery")
						}
						attempts++
						if attempts == 1 {
							return connect.NewError(connect.CodeUnavailable, io.EOF)
						}
					}
					results <- res
					return nil
				})
				h := &terminalRun{events: make(chan []*pb.SessionEvent, 1), failure: make(chan error)}
				h.done = make(chan struct{})
				h.beforeClose = func() error {
					h.events <- []*pb.SessionEvent{{SessionId: "s", Payload: &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{}}}}
					close(h.events)
					return errors.New("cleanup")
				}
				w.open = func(context.Context, driver.StartConfig) (driver.RunHandle, error) { return h, nil }
				ctx := t.Context()
				w.command(ctx, startCommand("plain"))
				synctest.Wait()
				if len(w.registration().LiveRuns) != 1 || len(results) != 0 {
					t.Fatal("missing publication or unexpected receipt")
				}
				w.command(ctx, sendCommand("failed"))
				w.command(ctx, sendCommand("leftover"))
				h.failure <- &driver.RefusalError{Code: code, Message: "terminal"}
				synctest.Wait()
				w.command(ctx, sendCommand("late"))
				synctest.Wait()
				if len(results) != 0 || len(w.registration().LiveRuns) != 1 {
					t.Fatal("terminal refusal overtook exit")
				}
				close(deliver)
				synctest.Wait()
				if len(w.registration().LiveRuns) != 0 {
					t.Fatal("exit left a stale registration")
				}
				w.wg.Wait()
				want := map[string]pb.RefusalCode{"input:failed": code, "input:leftover": pb.RefusalCode_REFUSAL_CODE_SESSION_ENDED, "input:late": pb.RefusalCode_REFUSAL_CODE_SESSION_ENDED}
				for range 3 {
					res := <-results
					if res.ErrorCode != want[res.CommandId] || res.CommandId == "input:failed" && res.ErrorMessage != "terminal\ncleanup" {
						t.Fatal(res)
					}
					delete(want, res.CommandId)
				}
				if len(want) != 0 || attempts != 2 {
					t.Fatal(want, attempts)
				}
				w.command(ctx, sendCommand("gone"))
				if res := <-results; res.ErrorCode != pb.RefusalCode_REFUSAL_CODE_SESSION_ENDED {
					t.Fatal(res)
				}
				w.wg.Wait()
			})
		})
	}
}

func TestStartRefusalRetryAndWireBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		prefix := strings.Repeat("a", (64<<10)-1)
		message := prefix + "界" + strings.Repeat("b", 17<<20)
		attempts := map[string]int{}
		w := workerAt(t, func(m proto.Message, _ *http.Response) error {
			res := m.(*pb.ReportCommandResultRequest)
			if res.ErrorMessage != prefix || res.HostId != "host" || res.WorkerBootId != "boot" {
				t.Errorf("bad refusal envelope, %d bytes", len(res.ErrorMessage))
			}
			attempts[res.CommandId]++
			if attempts[res.CommandId] == 1 {
				return connect.NewError(connect.CodeUnavailable, io.EOF)
			}
			return nil
		})
		w.boot = "boot"
		w.open = func(context.Context, driver.StartConfig) (driver.RunHandle, error) {
			return nil, &driver.RefusalError{Code: pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR, Message: message}
		}
		w.command(t.Context(), startCommand("start:s:0"))
		synctest.Wait()
		if len(w.registration().LiveRuns) != 0 {
			t.Fatal("failed start still registered")
		}
		w.wg.Wait()
		w.postResult(t.Context(), &pb.ReportCommandResultRequest{CommandId: "input:unknown"}, errors.New(message))
		w.postResult(t.Context(), &pb.ReportCommandResultRequest{CommandId: "cancel"}, &driver.RefusalError{Code: pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, Message: message})
		if attempts["start:s:0"] != 2 || attempts["input:unknown"] != 2 || attempts["cancel"] != 1 {
			t.Fatal(attempts)
		}
	})
}

func TestBeforeOpen(t *testing.T) {
	for _, stage := range []string{"waiting", "cancelled", "profile", "mkdir", "worktree", "signed out", "cancel during open", "cancel with stderr", "EOF"} {
		t.Run(stage, func(t *testing.T) {
			w, _ := barrierWorker(t)
			cmd := startCommand("start:s:0")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			r := &session{ctx: ctx, dir: t.TempDir()}
			var wait []<-chan struct{}
			want := pb.RefusalCode_REFUSAL_CODE_SPAWN_FAILED
			switch stage {
			case "waiting", "cancelled":
				if stage == "waiting" {
					wait = append(wait, make(chan struct{}))
				}
				cancel()
				want = pb.RefusalCode_REFUSAL_CODE_SESSION_ENDED
				if err := r.execute(cmd); driver.ErrorCode(err) != want {
					t.Fatal(err)
				}
			case "profile":
				cmd.GetStartRun().ProfileKey = "missing"
				want = pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT
			case "mkdir":
				r.dir = filepath.Join(r.dir, "file")
				check(t, os.WriteFile(r.dir, nil, 0600))
			case "worktree":
				cmd.GetStartRun().Cwd, cmd.GetStartRun().CreateWorktree = t.TempDir(), true
			case "signed out":
				want = pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED
				w.open = func(context.Context, driver.StartConfig) (driver.RunHandle, error) {
					cancel()
					return nil, &driver.RefusalError{Code: want, Message: "signed out"}
				}
			case "cancel during open":
				want = pb.RefusalCode_REFUSAL_CODE_SESSION_ENDED
				w.open = func(ctx context.Context, _ driver.StartConfig) (driver.RunHandle, error) {
					cancel()
					return nil, ctx.Err()
				}
			case "cancel with stderr":
				want = pb.RefusalCode_REFUSAL_CODE_SESSION_ENDED
				w.open = func(ctx context.Context, _ driver.StartConfig) (driver.RunHandle, error) {
					cancel()
					return nil, fmt.Errorf("initialize: %w (output: provider stderr)", ctx.Err())
				}
			case "EOF":
				want = pb.RefusalCode_REFUSAL_CODE_SPAWN_FAILED
				w.open = func(context.Context, driver.StartConfig) (driver.RunHandle, error) { return nil, io.EOF }
			}
			_, id, err := w.runSession(t.Context(), r, cmd, wait)
			if id != cmd.CommandId || err == nil || driver.ErrorCode(err) != want || r.loopDone != nil {
				t.Fatal(id, err)
			}
			if stage == "cancel with stderr" && !strings.Contains(err.Error(), "provider stderr") {
				t.Fatal(err)
			}
		})
	}
}

// Only the provider is external. Replay the handshake and resume fault from
// codex/fault_resume_error.jsonl:2-8, or let a fresh thread wait for input.
func codexProfile(t *testing.T) driver.Profile {
	dir := t.TempDir()
	binary := filepath.Join(dir, "codex")
	check(t, os.WriteFile(binary, []byte(`#!/bin/sh
read -r init
echo '{"id":"1","result":{"codexHome":"/profile/.codex-work","platformFamily":"unix","platformOs":"macos","userAgent":"skid/0.177.3 (Mac OS 27.0.1; arm64) dumb (skid; 1)"}}'
read -r initialized
read -r account
echo '{"id":"2","result":{"account":{"email":"user@example.invalid","planType":"promax","type":"chatgpt","workspaceName":null},"requiresOpenaiAuth":true,"userId":"redacted","workspaceRouting":{"accountRoutingOverride":"NO_CONSTRAINT","backendOrigin":"https://chatgpt.com","chatgptAccountId":"id-2"}}}'
read -r thread
case "$SKID_SESSION_ID:$thread" in
  early:*) printf '%s\n' '{"method":"turn/completed","params":{"turn":{"id":"t","status":"completed"}}}' '{"id":"3","result":{"thread":{"id":"thread"}}}' ;;
  *thread/resume*) echo '{"id":"3","error":{"code":-32600,"message":"thread has no turns"}}' ;;
  *) echo '{"id":"3","result":{"thread":{"id":"thread"}}}'
     read -r prompt
     echo '{"id":"4","error":{"code":-32600,"message":"rejected initial attachment"}}' ;;
esac
`), 0700))
	return driver.Profile{Key: "test", Provider: pb.Provider_PROVIDER_CODEX, Home: dir, Binary: binary}
}

func TestCodexCompletionBeforeBind(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	h, err := driver.Open(ctx, driver.StartConfig{Profile: codexProfile(t), SessionID: "early"})
	if h != nil || err == nil || !strings.Contains(err.Error(), "turn/completed before thread binding") {
		t.Fatalf("buffered bind after premature completion: %v, %v", h, err)
	}
}

func TestCodexOpenRefusal(t *testing.T) {
	w, out := barrierWorker(t)
	w.open = driver.Open
	w.profiles["test"] = profileSlot{Profile: codexProfile(t)}
	check(t, os.Mkdir(filepath.Join(w.root, "pgids"), 0700))
	cmd := startCommand("start:s:0")
	cmd.GetStartRun().ResumeNativeId = "thread"
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	w.command(ctx, cmd)
	w.wg.Wait()
	if len(out) != 1 {
		t.Fatal("missing refusal")
	}
	if res := <-out; res.CommandId != cmd.CommandId || res.ErrorCode != pb.RefusalCode_REFUSAL_CODE_SPAWN_FAILED || !strings.Contains(res.ErrorMessage, "thread has no turns") {
		t.Fatal(res)
	}
}

type cancelBeforeWrite struct {
	driver.RunHandle
	cancel context.CancelFunc
}

func (h cancelBeforeWrite) SendTurn(ctx context.Context, target, id string, in driver.TurnInput) error {
	h.cancel()
	return h.RunHandle.SendTurn(ctx, target, id, in)
}

func TestExecuteStagedInput(t *testing.T) {
	const id = "019b0066-1122-7000-8abc-123456789abc"
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	dir := t.TempDir()
	h, err := driver.Open(ctx, driver.StartConfig{Profile: codexProfile(t), CWD: dir, SessionID: "s"})
	check(t, err)
	defer func() { check(t, h.Close(ctx)) }()
	r := &session{ctx: ctx, dir: dir, h: h}
	// A steer on an idle fresh thread proves the worker forwarded the target.
	cmd := sendCommand(id)
	cmd.GetSendInput().ExpectedTurnId = "stale"
	cmd.GetSendInput().Attachments = []*pb.AttachmentUpload{{Filename: "../upload.txt", Data: []byte("one")}, {Filename: "../", Data: []byte("two")}}
	if err := r.execute(cmd); driver.ErrorCode(err) != pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT || !strings.Contains(err.Error(), "active") {
		t.Fatal(err)
	}
	for suffix, want := range map[string]string{"-0-upload.txt": "one", "-1-file": "two"} {
		got, err := os.ReadFile(filepath.Join(dir, id+suffix))
		check(t, err)
		if string(got) != want {
			t.Fatal(string(got))
		}
	}
	start := sendCommand("attachment")
	start.GetSendInput().Attachments = cmd.GetSendInput().Attachments
	r.dir = filepath.Join(dir, "missing")
	if err := r.execute(start); driver.ErrorCode(err) != pb.RefusalCode_REFUSAL_CODE_LIMIT_EXCEEDED {
		t.Fatal(err)
	}
	r.dir = dir
	r.h = cancelBeforeWrite{h, cancel}
	if err := r.execute(start); driver.ErrorCode(err) != pb.RefusalCode_REFUSAL_CODE_SESSION_ENDED {
		t.Fatal(err)
	}
	_, err = os.Stat(filepath.Join(dir, "attachment-0-upload.txt"))
	check(t, err)
}

func TestProbePreflightSingleFlightAndShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := &worker{}
		release := make(chan struct{})
		calls := 0
		run := func() <-chan error {
			ch := make(chan error, 1)
			go func() {
				_, err := w.runProbe(t.Context(), "dir:/wedged", func() (string, error) {
					calls++
					<-release
					return "/wedged", nil
				})
				ch <- err
			}()
			return ch
		}
		a, b := run(), run()
		time.Sleep(preflightTimeout)
		synctest.Wait()
		for _, ch := range []<-chan error{a, b} {
			if err := <-ch; driver.ErrorCode(err) != pb.RefusalCode_REFUSAL_CODE_SPAWN_FAILED || !strings.Contains(err.Error(), "timed out after 2s") {
				t.Fatalf("unexpected preflight error: %v", err)
			}
		}
		if calls != 1 {
			t.Fatalf("expected single-flight deduplication (1 call), got %d", calls)
		}
		// Worker shutdown (w.wg.Wait) must not block on the wedged plain probe goroutine.
		w.wg.Wait()
		close(release)
		synctest.Wait()
	})
}

func TestReadQuotaSettingsUnauthenticatedWakesCatalog(t *testing.T) {
	home := t.TempDir()
	check(t, os.MkdirAll(filepath.Join(home, ".gemini", "antigravity-cli"), 0700))
	check(t, os.WriteFile(filepath.Join(home, ".gemini", "antigravity-cli", "settings.json"), []byte(`{"useG1Credits":true}`), 0600))
	w, results := barrierWorker(t)
	wake := make(chan struct{}, 1)
	w.profiles["agy"] = profileSlot{
		Profile: driver.Profile{Key: "agy", Provider: pb.Provider_PROVIDER_AGY, Home: home},
		wake:    wake,
	}
	w.command(t.Context(), &pb.WorkerCommand{CommandId: "quota", Kind: &pb.WorkerCommand_ReadQuotaProfileKey{ReadQuotaProfileKey: "agy"}})
	w.wg.Wait()
	r := <-results
	if r.ErrorCode != pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED {
		t.Fatalf("expected UNAUTHENTICATED, got %v", r)
	}
	select {
	case <-wake:
	default:
		t.Fatal("expected catalog wake signal on UNAUTHENTICATED settings preflight")
	}
}
