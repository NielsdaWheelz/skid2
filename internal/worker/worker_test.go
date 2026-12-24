package worker

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	rpc "github.com/NielsdaWheelz/skid2/gen/skid/v1/skidv1connect"
	"github.com/NielsdaWheelz/skid2/internal/driver"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
)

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
			_ = post(t.Context(), durable, func(ctx context.Context) error {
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

func TestDiff(t *testing.T) {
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
	if len(d.Files) != 3 || !proto.Equal(d.Files[0], &pb.DiffFile{Status: pb.DiffStatus_DIFF_STATUS_DELETED, Path: "file1"}) ||
		!proto.Equal(d.Files[1], &pb.DiffFile{Status: pb.DiffStatus_DIFF_STATUS_MODIFIED, Path: "file[1]"}) ||
		!proto.Equal(d.Files[2], &pb.DiffFile{Status: pb.DiffStatus_DIFF_STATUS_UNTRACKED, Path: "new\nfile"}) ||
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

	write("file[1]", strings.Repeat("abcdefghijklmnopqrstuvwxyz\n", 30000))
	if d := diff(""); !d.Truncated || len(d.UnifiedDiff) != 512<<10 {
		t.Fatalf("truncation=%v len=%d", d.Truncated, len(d.UnifiedDiff))
	}
	if d, err := (&worker{}).readDiff(ctx, dir, "", true); err != nil || d.Truncated || d.Branch != "trunk" || len(d.Files) == 0 || d.UnifiedDiff != "" {
		t.Fatal(d, err)
	}
	for i := range 2001 {
		write(fmt.Sprintf("file-%04d", i), "")
	}
	if d, err := (&worker{}).readDiff(ctx, dir, "", true); err != nil || !d.Truncated || len(d.Files) != 2000 || d.UnifiedDiff != "" {
		t.Fatalf("files=%d truncated=%v error=%v", len(d.GetFiles()), d.GetTruncated(), err)
	}
	check(t, os.Remove(sub))
	if _, err := (&worker{}).readDiff(ctx, sub, "", false); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("deleted cwd: %v", err)
	}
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
	dir := filepath.Join(root, "pgids")
	stamp, err := bootID()
	check(t, err)
	w := worker{root: root, bootID: stamp}
	check(t, os.WriteFile(filepath.Join(dir, "prior"), fmt.Append(nil, "old ", cmd.Process.Pid), 0600))
	check(t, os.WriteFile(filepath.Join(dir, ".new-old 1234"), nil, 0600))
	check(t, w.startup(dir))
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatal(entries, err)
	}
	check(t, syscall.Kill(-cmd.Process.Pid, 0))
	if w.boot != 1 {
		t.Fatal(w.boot)
	}
	_, err = w.journal(cmd.Process.Pid)
	check(t, err)
	next := worker{root: root, bootID: stamp}
	check(t, next.startup(dir))
	if next.boot != 2 {
		t.Fatal(next.boot)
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
	w := &worker{profiles: map[string]driver.Profile{"test": {Home: dir}}}
	file := filepath.Join(dir, "file")
	check(t, os.WriteFile(file, nil, 0600))
	if w.checkProfileInfo(t.Context(), driver.Profile{Home: file}).UnavailableReason == "" {
		t.Fatal("file advertised as profile directory")
	}
	for _, cwd := range []string{filepath.Join(dir, "missing"), file} {
		for _, provider := range []pb.Provider{pb.Provider_PROVIDER_CODEX, pb.Provider_PROVIDER_CLAUDE, pb.Provider_PROVIDER_AGY} {
			w.profiles["test"] = driver.Profile{Provider: provider, Home: dir}
			_, err := w.open(&session{ctx: t.Context()}, &pb.StartRunCommand{ProfileKey: "test", Cwd: cwd}, nil)
			if driver.ErrorCode(err) != pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT || err.Error() != "working directory unavailable: "+cwd {
				t.Fatal(err)
			}
		}
	}
}

func TestUnreadableHome(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read mode 000 directories")
	}
	w := new(worker)
	w.homeDir = t.TempDir()
	check(t, os.Chmod(w.homeDir, 0))
	if err := driver.CheckProfileSettings(driver.Profile{Home: w.homeDir}); !errors.Is(err, os.ErrPermission) {
		t.Fatal(err)
	}
	_, err := w.open(&session{ctx: t.Context()}, &pb.StartRunCommand{Cwd: t.TempDir()}, nil)
	if driver.ErrorCode(err) != pb.RefusalCode_REFUSAL_CODE_PERMISSION_DENIED {
		t.Fatal(err)
	}
}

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
printf '%s\n' "$SKID_SESSION_ID" "$SKID_HUB_URL" "$thread" > "$CODEX_HOME/launch"
# Replay the thread binding with controlled exit or delayed turn completion.
if test -e "$CODEX_HOME/live"; then
     trap 'exit 0' USR1
     echo $$ > pid
     echo '{"id":"3","result":{"thread":{"id":"thread"}}}'
     if read -r prompt; then
         printf '%s\n' "$prompt" > prompt
         echo '{"id":"4","result":{"turn":{"id":"turn"}}}'
         read -r more
     fi
     exit 0
fi
case "$SKID_SESSION_ID:$thread" in
  early:*) printf '%s\n' '{"method":"turn/completed","params":{"turn":{"id":"t","status":"completed"}}}' '{"id":"3","result":{"thread":{"id":"thread"}}}' ;;
  *thread/resume*) echo '{"id":"3","error":{"code":-32600,"message":"thread has no turns"}}' ;;
  *) echo '{"id":"3","result":{"thread":{"id":"thread"}}}'
     read -r prompt
     id=$(printf '%s' "$prompt" | sed -n 's/.*"id":"\([0-9]*\)".*/\1/p')
     printf '{"id":"%s","error":{"code":-32600,"message":"rejected initial attachment"}}\n' "$id" ;;
esac
`), 0700))
	return driver.Profile{Key: "test", Provider: pb.Provider_PROVIDER_CODEX, Home: dir, Binary: binary}
}

func TestDisableControl(t *testing.T) {
	t.Setenv("SKID_SESSION_ID", "parent")
	t.Setenv("SKID_HUB_URL", "unix:///parent")
	p := codexProfile(t)
	w := worker{profiles: map[string]driver.Profile{"test": p}, homeDir: t.TempDir(), control: driver.ControlEndpoint{Binary: "skid", HubURL: "unix:///hub"}}
	h, err := w.open(&session{ctx: t.Context()}, &pb.StartRunCommand{ProfileKey: "test", SessionId: "child", Cwd: t.TempDir(), DisableControl: true}, nil)
	check(t, err)
	h.Close()
	got, err := os.ReadFile(filepath.Join(p.Home, "launch"))
	check(t, err)
	if s := string(got); !strings.HasPrefix(s, "\n\n") || !strings.Contains(s, "thread/start") || strings.Contains(s, "mcp_servers") {
		t.Fatalf("unexpected control configuration %q", s)
	}
}

func TestCodexCompletionBeforeBind(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	h, err := driver.Open(ctx, driver.StartConfig{Profile: codexProfile(t), SessionID: "early", Control: driver.ControlEndpoint{Binary: "skid", HubURL: "unix://test"}})
	if h != nil || err == nil || !strings.Contains(err.Error(), "turn/completed before thread binding") {
		t.Fatalf("buffered bind after premature completion: %v, %v", h, err)
	}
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

func TestWorkerLock(t *testing.T) {
	cache := t.TempDir()
	root := filepath.Join(cache, "skid")
	check(t, os.Mkdir(root, 0700))
	f, err := os.Create(filepath.Join(root, "worker.lock"))
	check(t, err)
	defer func() { _ = f.Close() }()
	check(t, syscall.Flock(int(f.Fd()), syscall.LOCK_EX))
	if err := Run(t.Context(), nil, "host", cache, nil, driver.ControlEndpoint{}); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatal(err)
	}
}

func TestCodexOpenRefusal(t *testing.T) {
	p := codexProfile(t)
	w := worker{profiles: map[string]driver.Profile{"test": p}, homeDir: t.TempDir()}
	_, err := w.open(&session{ctx: t.Context()}, &pb.StartRunCommand{ProfileKey: "test", SessionId: "late", ResumeNativeId: "thread", Cwd: t.TempDir()}, nil)
	if err == nil || !strings.Contains(err.Error(), "thread has no turns") {
		t.Fatal(err)
	}
}
func TestNativeWriterExclusion(t *testing.T) {
	old := &session{profileKey: "one", nativeID: "shared", writerDone: make(chan struct{})}
	w := worker{runs: map[key]*session{{"id", 0}: old}}
	birth := &session{profileKey: "one"}
	if driver.ErrorCode(w.bind(birth, "shared")) != pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT || birth.nativeID != "" {
		t.Fatal(birth)
	}
	check(t, w.bind(&session{profileKey: "two"}, "shared"))
	close(old.writerDone)
	check(t, w.bind(birth, "shared"))
	if birth.nativeID != "shared" {
		t.Fatal(birth)
	}
}

func TestExecuteStagedInput(t *testing.T) {
	const id = "019b0066-1122-7000-8abc-123456789abc"
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	dir := t.TempDir()
	h, err := driver.Open(ctx, driver.StartConfig{Profile: codexProfile(t), CWD: dir, SessionID: "s"})
	check(t, err)
	defer h.Close()
	r := &session{ctx: ctx, dir: dir, h: h}
	in := &pb.SendInput{SubmissionId: id, Attachments: []*pb.AttachmentUpload{{Filename: "../upload.txt", Data: []byte("one")}, {Filename: "../", Data: []byte("two")}}}
	r.dir = filepath.Join(dir, "file")
	check(t, os.WriteFile(r.dir, nil, 0600))
	if err := r.execute(in); driver.ErrorCode(err) != pb.RefusalCode_REFUSAL_CODE_LIMIT_EXCEEDED {
		t.Fatal(err)
	}
	r.dir = dir
	stopped, stop := context.WithCancel(ctx)
	stop()
	r.ctx = stopped
	if err := r.execute(in); driver.ErrorCode(err) != pb.RefusalCode_REFUSAL_CODE_SESSION_ENDED {
		t.Fatal(err)
	}
	for suffix, want := range map[string]string{"-0-upload.txt": "one", "-1-file": "two"} {
		got, err := os.ReadFile(filepath.Join(dir, id+suffix))
		check(t, err)
		if string(got) != want {
			t.Fatal(string(got))
		}
	}
	r.ctx = ctx
	if err := r.execute(in); driver.ErrorCode(err) != pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT || !strings.Contains(err.Error(), "rejected initial attachment") || driver.Proven(err) {
		t.Fatalf("expected a single provider-reported refusal, got %v", err)
	}
}

func workerHub(t *testing.T) *http.Client {
	dir, err := os.MkdirTemp("/tmp", "skid-report-")
	check(t, err)
	t.Cleanup(func() { check(t, os.RemoveAll(dir)) })
	bin, socket := filepath.Join(dir, "skid"), filepath.Join(dir, "hub.sock")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-race", "-o", bin, "../../cmd/skid").CombinedOutput(); err != nil {
		t.Fatalf("build: %v: %s", err, out)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, bin, "hub", "--unix", socket, "--db", filepath.Join(dir, "hub.db"))
	cmd.Stderr = os.Stderr
	cmd.Env = append(os.Environ(), "GORACE=atexit_sleep_ms=0")
	check(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		check(t, cmd.Wait())
	})
	for {
		if _, err := os.Stat(socket); err == nil {
			break
		}
		check(t, ctx.Err())
		time.Sleep(5 * time.Millisecond)
	}
	tr := &http.Transport{Protocols: new(http.Protocols), DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "unix", socket)
	}}
	tr.Protocols.SetUnencryptedHTTP2(true)
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr}
}

func TestReportEventsWireSize(t *testing.T) {
	const limit = 36 << 20
	client := workerHub(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var reports []*pb.ReportRequest
	capture := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			q := req.Any().(*pb.ReportRequest)
			reports = append(reports, &pb.ReportRequest{HostId: q.HostId, BootGen: q.BootGen, Events: q.Events})
			return next(ctx, req)
		}
	})
	w := worker{ctx: ctx, host: strings.Repeat("h", 256), boot: 1 << 62, runs: map[key]*session{}, client: rpc.NewWorkerServiceClient(client, "http://unix", connect.WithInterceptors(capture))}
	l := &runLab{w: &w, admin: rpc.NewSkidServiceClient(client, "http://unix")}
	l.connect(t)
	c := l.command(t, "")
	var events []*pb.SessionEvent
	appendText := func(n int) {
		m := &pb.MessageEvent{Role: pb.MessageRole_MESSAGE_ROLE_ASSISTANT, Text: strings.Repeat("a", n)}
		events = append(events, &pb.SessionEvent{SessionId: c.SessionId, WorkerSeq: int64(len(events) + 1), Payload: &pb.SessionEvent_Message{Message: m}})
	}
	for range 65 {
		appendText(1)
	}
	for _, size := range []int{8 << 20, 8 << 20, 17 << 20, 1, 1, 3 << 20} {
		appendText(size)
	}
	q := &pb.ReportRequest{HostId: w.host, BootGen: w.boot, Events: events}
	last := events[len(events)-1].GetMessage()
	last.Text = last.Text[:len(last.Text)-(proto.Size(q)-limit)]
	first := len(events)
	appendText(1)
	appendText(1)
	if fenced, err := w.deliver(events); err != nil || fenced || len(reports) != 2 || proto.Size(reports[0]) != limit || !proto.Equal(reports[0], q) || !proto.Equal(reports[1], &pb.ReportRequest{HostId: w.host, BootGen: w.boot, Events: events[first:]}) {
		t.Fatalf("report sizes %v, fenced %v, error %v", reportSizes(reports), fenced, err)
	}
	// A stale boot must stop at the first fenced chunk.
	stream, err := w.client.Open(ctx, connect.NewRequest(&pb.OpenRequest{HostId: w.host, BootGen: w.boot + 1, LiveRuns: []*pb.LiveRun{{SessionId: "stale"}}}))
	check(t, err)
	defer func() { _ = stream.Close() }()
	if !stream.Receive() || stream.Msg().GetCommand().GetStopSession().GetSessionId() != "stale" {
		t.Fatal(stream.Err())
	}
	reports = nil
	if fenced, err := w.deliver(events); err != nil || !fenced || len(reports) != 1 || !proto.Equal(reports[0], q) {
		t.Fatalf("stale report sizes %v, fenced %v, error %v", reportSizes(reports), fenced, err)
	}

	for i := range 8192 {
		w.runs[key{"existing", int64(i)}] = &session{ctx: ctx}
	}
	reports = nil
	w.homeDir = t.TempDir()
	w.start(&pb.StartRunCommand{SessionId: "excess", Cwd: t.TempDir(), Initial: &pb.SendInput{SubmissionId: "initial"}})
	w.wg.Wait()
	if len(reports) != 1 || len(reports[0].Events) != 2 || reports[0].Events[0].GetInputRefused().GetSubmissionId() != "initial" || reports[0].Events[0].GetInputRefused().GetReason() != "worker run limit exceeded" || reports[0].Events[1].GetSessionExited() == nil {
		t.Fatal(reports)
	}
	live := w.registration(nil, "machine").LiveRuns
	slices.SortFunc(live, func(a, b *pb.LiveRun) int { return int(a.Run - b.Run) })
	if len(live) != 8192 {
		t.Fatal(len(live))
	}
	for i, r := range live {
		if r.SessionId != "existing" || r.Run != int64(i) {
			t.Fatal(i, r)
		}
	}
}

func reportSizes(reports []*pb.ReportRequest) []int {
	var sizes []int
	for _, q := range reports {
		sizes = append(sizes, proto.Size(q))
	}
	return sizes
}

func TestFundingBeforeLaunchAndProbe(t *testing.T) {
	for _, tc := range []struct {
		name           string
		provider       pb.Provider
		path, settings string
	}{
		{"claude profile", pb.Provider_PROVIDER_CLAUDE, "settings.json", `{"apiKeyHelper":"paid"}`},
		{"agy profile", pb.Provider_PROVIDER_AGY, ".gemini/antigravity-cli/settings.json", `{"useG1Credits":true}`},
		{"claude project", pb.Provider_PROVIDER_CLAUDE, ".claude/settings.local.json", `{"env":{"ANTHROPIC_BASE_URL":"https://other.invalid"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cwd := t.TempDir()
			p := driver.Profile{Provider: tc.provider, Home: t.TempDir(), Binary: filepath.Join(t.TempDir(), "provider"), Key: "test"}
			marker := filepath.Join(cwd, "spawned")
			t.Setenv("SPAWNED", marker)
			check(t, os.WriteFile(p.Binary, []byte("#!/bin/sh\ntouch \"$SPAWNED\"\n"), 0700))
			dir := p.Home
			if tc.name == "claude project" {
				dir = cwd
				t.Setenv("TMPDIR", cwd)
			}
			path := filepath.Join(dir, tc.path)
			check(t, os.MkdirAll(filepath.Dir(path), 0700))
			check(t, os.WriteFile(path, []byte(tc.settings), 0600))
			w := worker{ctx: t.Context(), profiles: map[string]driver.Profile{"test": p}, homeDir: t.TempDir()}
			h, err := w.open(&session{ctx: t.Context()}, &pb.StartRunCommand{SessionId: "s", ProfileKey: p.Key, Cwd: cwd}, nil)
			if h != nil || driver.ErrorCode(err) != pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED || !strings.Contains(err.Error(), tc.path) {
				t.Fatal(h, err)
			}
			q := w.probe(p)
			for _, detail := range []*pb.RefusalDetail{q.ModelsErr, q.UsageErr} {
				if detail.GetCode() != pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED || !strings.Contains(detail.Message, tc.path) {
					t.Fatalf("probe bypassed %s: %v", path, q)
				}
			}
			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("provider spawned", err)
			}
		})
	}
}

func TestLiveNativeCollision(t *testing.T) {
	p := codexProfile(t)
	check(t, os.WriteFile(filepath.Join(p.Home, "live"), nil, 0600))
	w := worker{homeDir: t.TempDir(), profiles: map[string]driver.Profile{"test": p}, runs: map[key]*session{}}
	open := func(id string) (driver.Run, string, error) {
		r := &session{ctx: t.Context(), profileKey: p.Key, writerDone: make(chan struct{})}
		w.runs[key{id, 0}] = r
		dir := t.TempDir()
		h, err := w.open(r, &pb.StartRunCommand{SessionId: id, ProfileKey: p.Key, Cwd: dir}, nil)
		return h, dir, err
	}
	first, dir, err := open("first")
	check(t, err)
	defer first.Close()
	second, other, err := open("second")
	if second != nil {
		second.Close()
		t.Fatal("second writer opened")
	}
	pid := readPID(t, other)
	if !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		t.Fatal("Open returned before killing rejected writer")
	}
	if driver.ErrorCode(err) != pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT || !strings.Contains(err.Error(), "native_id conflict") {
		t.Fatal(err)
	}
	check(t, syscall.Kill(readPID(t, dir), 0))
}

func readPID(t *testing.T, dir string) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "pid"))
	check(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	check(t, err)
	if pid <= 1 {
		t.Fatal(pid)
	}
	return pid
}

func TestDiffCancelsProcessGroup(t *testing.T) {
	dir := t.TempDir()
	testGit(t, dir, "init")
	check(t, os.WriteFile(filepath.Join(dir, "file"), []byte("old"), 0600))
	check(t, os.WriteFile(filepath.Join(dir, ".gitattributes"), []byte("file filter=stuck\n"), 0600))
	testGit(t, dir, "add", ".")
	check(t, os.WriteFile(filepath.Join(dir, "file"), []byte("changed"), 0600))
	testGit(t, dir, "config", "filter.stuck.clean", `sleep 30 & child=$!; echo "$child $(ps -o pgid= -p $$)" > .git/group; wait "$child"`)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := (&worker{}).readDiff(ctx, dir, "", false); done <- err }()
	var child, group int
	for deadline := time.Now().Add(4 * time.Second); ; {
		data, _ := os.ReadFile(filepath.Join(dir, ".git", "group"))
		if n, _ := fmt.Sscan(string(data), &child, &group); n == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("git did not run the filter")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if group <= 1 || child <= 1 || group == syscall.Getpgrp() {
		t.Fatal("git lacks its own process group", child, group)
	}
	defer func() { _ = syscall.Kill(-group, syscall.SIGKILL) }()
	check(t, syscall.Kill(child, 0))
	check(t, syscall.Kill(group, 0))
	start := time.Now()
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("hung diff succeeded")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("git failed to stop")
	}
	for !errors.Is(syscall.Kill(-group, 0), syscall.ESRCH) || !errors.Is(syscall.Kill(child, 0), syscall.ESRCH) {
		if time.Since(start) > 2*time.Second {
			t.Fatal("git process group survived", group, child)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestWakeBarriers(t *testing.T) {
	for _, tc := range []string{"cancelled writer", "unbound birth", "same native", "higher run"} {
		t.Run(tc, func(t *testing.T) {
			p := codexProfile(t)
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				old := &session{profileKey: p.Key, writerDone: make(chan struct{})}
				old.ctx, old.cancel = context.WithCancel(ctx)
				id := "other"
				switch tc {
				case "cancelled writer":
					old.cancel()
				case "unbound birth":
					old.boundDone = make(chan struct{})
				case "same native":
					old.nativeID = "thread"
				case "higher run":
					id = "session"
				}
				w := worker{ctx: ctx, root: dir, homeDir: dir, profiles: map[string]driver.Profile{p.Key: p}, runs: map[key]*session{{id, 1}: old}}
				// A premature open produces a real refusal from the recorded resume handshake.
				w.client = rpc.NewWorkerServiceClient(http.DefaultClient, "http://127.0.0.1:0")
				w.start(&pb.StartRunCommand{SessionId: "session", Run: 2, Cwd: dir, ProfileKey: p.Key, ResumeNativeId: "thread", Initial: &pb.SendInput{SubmissionId: "q"}})
				synctest.Wait()
				if tc == "higher run" && old.ctx.Err() == nil {
					t.Error("prior run not cancelled")
				}
				if _, err := os.Stat(filepath.Join(p.Home, "launch")); !errors.Is(err, os.ErrNotExist) {
					t.Error("launched before barrier", err)
				}
				next := w.runs[key{"session", 2}]
				select {
				case <-next.writerDone:
					t.Error("wake escaped barrier")
				default:
				}
				cancel()
				w.wg.Wait()
			})
		})
	}
}

// Pause worker RPCs on either side of a real hub commit. For a stale
// generation the hub itself produces the fenced reply.
type reportStep struct {
	q       *pb.ReportRequest
	send    chan string
	result  chan error
	release chan struct{}
}

func (s reportStep) commit(t *testing.T, mode string) {
	t.Helper()
	s.send <- mode
	select {
	case err := <-s.result:
		check(t, err)
	case <-time.After(4 * time.Second):
		t.Fatal("report did not complete")
	}
}

func (s reportStep) finish(t *testing.T, mode string) {
	t.Helper()
	s.commit(t, mode)
	close(s.release)
}

type runLab struct {
	w       *worker
	admin   rpc.SkidServiceClient
	stream  *connect.ServerStreamForClient[pb.OpenResponse]
	reports chan reportStep
}

func startLab(t *testing.T, hc *http.Client) *runLab {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	p := codexProfile(t)
	check(t, os.WriteFile(filepath.Join(p.Home, "live"), nil, 0600))
	w := &worker{ctx: ctx, host: uuid.NewString(), boot: 2, root: t.TempDir(), homeDir: t.TempDir(), runs: map[key]*session{}, profiles: map[string]driver.Profile{p.Key: p}}
	l := &runLab{w: w, admin: rpc.NewSkidServiceClient(hc, "http://unix"), reports: make(chan reportStep, 8)}
	capture := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			q := req.Any().(*pb.ReportRequest)
			s := reportStep{proto.CloneOf(q), make(chan string, 1), make(chan error, 1), make(chan struct{})}
			select {
			case l.reports <- s:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			var mode string
			select {
			case mode = <-s.send:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			if code, ok := map[string]connect.Code{"deny": connect.CodePermissionDenied, "unauth": connect.CodeUnauthenticated, "invalid": connect.CodeInvalidArgument}[mode]; ok {
				s.result <- nil
				return nil, connect.NewError(code, errors.New("injected binding failure"))
			}
			if mode == "stale" {
				q.BootGen--
			}
			resp, err := next(ctx, req)
			if err == nil && resp.Any().(*pb.ReportResponse).Fenced != (mode == "stale") {
				err = fmt.Errorf("unexpected fencing for %s: %v", mode, resp.Any())
			}
			s.result <- err
			select {
			case <-s.release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			if mode == "lost" {
				return nil, connect.NewError(connect.CodeUnavailable, errors.New("lost reply"))
			}
			return resp, err
		}
	})
	w.client = rpc.NewWorkerServiceClient(hc, "http://unix", connect.WithInterceptors(capture))
	t.Cleanup(func() { cancel(); w.wg.Wait() })
	l.connect(t)
	return l
}
func (l *runLab) connect(t *testing.T) {
	t.Helper()
	reg := l.w.registration([]*pb.ProfileInfo{{Key: "test", Provider: pb.Provider_PROVIDER_CODEX}}, "machine")
	stream, err := l.w.client.Open(l.w.ctx, connect.NewRequest(reg))
	check(t, err)
	t.Cleanup(func() { _ = stream.Close() })
	if !stream.Receive() || stream.Msg().Command.GetProbeProfile() != "test" {
		t.Fatal("registration", stream.Err(), reg)
	}
	l.stream = stream
}

func (l *runLab) command(t *testing.T, id string) *pb.StartRunCommand {
	t.Helper()
	q := &pb.SubmitRequest{SubmissionId: uuid.NewString(), Prompt: "hi", Target: &pb.SubmitRequest_Session{Session: id}}
	if id == "" {
		q.Target = &pb.SubmitRequest_New{New: &pb.NewSession{HostId: l.w.host, ProfileKey: "test", Cwd: t.TempDir()}}
	}
	_, err := l.admin.Submit(l.w.ctx, connect.NewRequest(q))
	check(t, err)
	if !l.stream.Receive() {
		t.Fatal(l.stream.Err())
	}
	c := l.stream.Msg().Command.GetStartRun()
	if c == nil || c.Initial.SubmissionId != q.SubmissionId {
		t.Fatal(l.stream.Msg())
	}
	return c
}

func (l *runLab) next(t *testing.T) reportStep {
	t.Helper()
	select {
	case s := <-l.reports:
		return s
	case <-time.After(4 * time.Second):
		t.Fatal("missing report")
	}
	return reportStep{}
}

func (l *runLab) run(c *pb.StartRunCommand) *session {
	l.w.mu.Lock()
	defer l.w.mu.Unlock()
	return l.w.runs[key{c.SessionId, c.Run}]
}

func (l *runLab) start(t *testing.T, c *pb.StartRunCommand) (*session, reportStep) {
	t.Helper()
	l.w.start(c)
	s := l.next(t)
	if s.q.Events[0].GetNativeIdBound() == nil {
		t.Fatal("expected binding", s.q)
	}
	return l.run(c), s
}

func noPrompt(t *testing.T, c *pb.StartRunCommand) {
	t.Helper()
	if b, err := os.ReadFile(filepath.Join(c.Cwd, "prompt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected provider write %s, %v", b, err)
	}
}

func assertHeld(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
		t.Fatal("barrier released early")
	default:
	}
}

func awaitRelease(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatal("barrier not released")
	}
}

func (l *runLab) exit(t *testing.T, c *pb.StartRunCommand) {
	t.Helper()
	x := l.next(t)
	if len(x.q.Events) != 1 || x.q.Events[0].SessionId != c.SessionId || x.q.Events[0].GetSessionExited() == nil {
		t.Fatal(x.q)
	}
	x.finish(t, "ok")
}

func (l *runLab) taken(t *testing.T, c *pb.StartRunCommand) {
	t.Helper()
	var events []*pb.SessionEvent
	for len(events) < 2 {
		step := l.next(t)
		events = append(events, step.q.Events...)
		step.finish(t, "ok")
	}
	if len(events) != 2 || !events[0].GetTurnLifecycle().GetStarted() || events[1].GetInputTaken().GetSubmissionId() != c.Initial.SubmissionId {
		t.Fatal(events)
	}
}

func TestWorkerLifecycle(t *testing.T) {
	hc := workerHub(t)
	for _, mode := range []string{"unauth", "deny", "invalid", "stale"} {
		t.Run("binding-"+mode, func(t *testing.T) {
			l := startLab(t, hc)
			c := l.command(t, "")
			r, b := l.start(t, c)
			assertHeld(t, r.boundDone)
			b.finish(t, mode)
			if mode == "unauth" {
				retry := l.next(t)
				if !proto.Equal(retry.q, b.q) {
					t.Fatalf("binding was not retried: %v", retry.q)
				}
				assertHeld(t, r.boundDone)
				noPrompt(t, c)
				retry.finish(t, "deny")
			}
			if mode != "stale" {
				step := l.next(t)
				events := step.q.Events
				if len(events) != 1 || events[0].WorkerSeq != 0 || events[0].GetInputRefused().GetSubmissionId() != c.Initial.SubmissionId || !strings.Contains(events[0].GetInputRefused().Reason, "injected binding failure") {
					t.Fatalf("expected a proven refusal before exit, got %v", events)
				}
				awaitRelease(t, r.writerDone)
				step.finish(t, "ok")
			}
			l.exit(t, c)
			l.w.wg.Wait()
			awaitRelease(t, r.writerDone)
			awaitRelease(t, r.boundDone)
			noPrompt(t, c)
			if r.h != nil || l.run(c) != nil || len(l.reports) != 0 {
				t.Fatal("run published or extra refusal reported")
			}
			if mode != "stale" {
				reply, err := l.admin.Wait(l.w.ctx, connect.NewRequest(&pb.WaitRequest{SubmissionIds: []string{c.Initial.SubmissionId}}))
				check(t, err)
				if len(reply.Msg.Outcomes) != 1 || reply.Msg.Outcomes[0].SubmissionState != pb.SubmissionState_SUBMISSION_STATE_REFUSED {
					t.Fatal(reply.Msg)
				}
			}
		})
	}
	t.Run("lost-bind-and-later-fence", func(t *testing.T) {
		l := startLab(t, hc)
		c := l.command(t, "")
		r, b := l.start(t, c)
		b.finish(t, "lost")
		retry := l.next(t)
		if !proto.Equal(b.q, retry.q) {
			t.Fatal(retry.q)
		}
		retry.commit(t, "ok")
		assertHeld(t, r.boundDone)
		noPrompt(t, c)
		close(retry.release)
		awaitRelease(t, r.boundDone)
		s := l.next(t)
		if s.q.Events[0].GetTurnLifecycle() == nil {
			t.Fatal(s.q)
		}
		s.finish(t, "stale")
		awaitRelease(t, r.ctx.Done())
		if len(s.q.Events) == 1 {
			next := l.next(t)
			if next.q.Events[0].GetInputTaken().GetSubmissionId() != c.Initial.SubmissionId {
				t.Fatal(next.q)
			}
			next.finish(t, "stale")
		}
		l.exit(t, c)
		l.w.wg.Wait()
	})
	t.Run("exited-at-open", func(t *testing.T) {
		l := startLab(t, hc)
		c := l.command(t, "")
		k := key{c.SessionId, c.Run}
		r := &session{profileKey: c.ProfileKey, dir: t.TempDir(), writerDone: make(chan struct{}), boundDone: make(chan struct{})}
		r.ctx, r.cancel = context.WithCancel(l.w.ctx)
		l.w.runs[k] = r
		h, err := l.w.open(r, c, nil)
		check(t, err)
		defer h.Close()
		// Let the process exit before the worker consumes the first driver batch.
		pid := readPID(t, c.Cwd)
		check(t, syscall.Kill(pid, syscall.SIGUSR1))
		for deadline := time.Now().Add(2 * time.Second); !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH); {
			if time.Now().After(deadline) {
				t.Fatal("provider did not exit")
			}
			time.Sleep(time.Millisecond)
		}
		h.Close()
		l.w.wg.Go(func() { l.w.runSession(k, r, c.Initial, h, nil) })
		step := l.next(t)
		events := step.q.Events
		if len(events) != 3 || events[0].GetNativeIdBound() == nil || events[1].WorkerSeq != 0 || events[1].GetInputRefused().GetSubmissionId() != c.Initial.SubmissionId || events[1].GetInputRefused().GetReason() != "session exited before submit" || !events[2].GetSessionExited().GetOk() {
			t.Fatal(events)
		}
		awaitRelease(t, r.writerDone)
		awaitRelease(t, r.boundDone)
		step.finish(t, "ok")
		l.w.wg.Wait()
		noPrompt(t, c)
		if len(l.reports) != 0 || r.h != nil {
			t.Fatal("published a dead provider")
		}
	})
	t.Run("fenced-refusal", func(t *testing.T) {
		l := startLab(t, hc)
		c := l.command(t, "")
		c.Initial.Attachments = []*pb.AttachmentUpload{{Filename: "file", Data: []byte("one")}}
		check(t, os.WriteFile(filepath.Join(l.w.root, "attach"), nil, 0600))
		r, b := l.start(t, c)
		b.finish(t, "ok")
		step := l.next(t)
		if len(step.q.Events) != 1 || step.q.Events[0].GetInputRefused().GetSubmissionId() != c.Initial.SubmissionId {
			t.Fatal(step.q)
		}
		step.finish(t, "stale")
		awaitRelease(t, r.ctx.Done())
		l.exit(t, c)
		noPrompt(t, c)
	})
	t.Run("refusal-before-exit", func(t *testing.T) {
		l := startLab(t, hc)
		c := l.command(t, "")
		c.Initial.Attachments = []*pb.AttachmentUpload{{Filename: "file", Data: []byte("one")}}
		check(t, os.WriteFile(filepath.Join(l.w.root, "attach"), nil, 0600))
		r, b := l.start(t, c)
		b.finish(t, "ok")
		first := l.next(t)
		if len(first.q.Events) != 1 || first.q.Events[0].GetInputRefused().GetSubmissionId() != c.Initial.SubmissionId {
			t.Fatal(first.q)
		}
		check(t, syscall.Kill(readPID(t, c.Cwd), syscall.SIGUSR1))
		awaitRelease(t, r.writerDone)
		select {
		case s := <-l.reports:
			t.Fatal("exit overtook refusal", s.q)
		case <-time.After(100 * time.Millisecond):
		}
		first.finish(t, "ok")
		x := l.next(t)
		if !x.q.Events[0].GetSessionExited().GetOk() {
			t.Fatal(x.q)
		}
		x.finish(t, "ok")
	})
	t.Run("reuse-native-after-exit", func(t *testing.T) {
		l := startLab(t, hc)
		// Two historical sessions can legitimately share the same native thread.
		previous := l.command(t, "")
		r, b := l.start(t, previous)
		b.finish(t, "ok")
		l.taken(t, previous)
		r.cancel()
		l.exit(t, previous)
		l.w.wg.Wait()
		peer := l.command(t, "")
		old, bind := l.start(t, peer)
		bind.finish(t, "ok")
		l.taken(t, peer)
		check(t, syscall.Kill(readPID(t, peer.Cwd), syscall.SIGUSR1))
		exit := l.next(t)
		if !exit.q.Events[0].GetSessionExited().GetOk() {
			t.Fatal(exit.q)
		}
		exit.commit(t, "ok")
		// The hub committed the exit but its response is still in flight.
		wake := l.command(t, previous.SessionId)
		if wake.ResumeNativeId != "thread" {
			t.Fatal(wake)
		}
		replacement, binding := l.start(t, wake)
		awaitRelease(t, old.writerDone)
		if l.run(peer) != old {
			t.Fatal("peer disappeared before exit ack")
		}
		binding.finish(t, "ok")
		l.taken(t, wake)
		close(exit.release)
		replacement.cancel()
		l.exit(t, wake)
		l.w.wg.Wait()
	})
	t.Run("draining-reconnect", func(t *testing.T) {
		l := startLab(t, hc)
		c := l.command(t, "")
		r, b := l.start(t, c)
		b.finish(t, "ok")
		l.taken(t, c)
		r.cancel()
		x := l.next(t)
		if x.q.Events[0].GetSessionExited() == nil {
			t.Fatal(x.q)
		}
		live := l.w.registration(nil, "machine").LiveRuns
		if len(live) != 1 || live[0].SessionId != c.SessionId || live[0].Run != c.Run {
			t.Fatal(live)
		}
		l.connect(t)
		row, err := l.admin.Lookup(l.w.ctx, connect.NewRequest(&pb.LookupRequest{Key: &pb.LookupRequest_SessionId{SessionId: c.SessionId}}))
		check(t, err)
		if row.Msg.Session.Lifecycle != pb.Lifecycle_LIFECYCLE_ACTIVE {
			t.Fatal(row.Msg)
		}
		x.finish(t, "unauth")
		retry := l.next(t)
		if !proto.Equal(x.q, retry.q) || l.run(c) != r {
			t.Fatal("exit lost during retry")
		}
		retry.finish(t, "ok")
		l.w.wg.Wait()
		if len(l.w.registration(nil, "machine").LiveRuns) != 0 {
			t.Fatal("drained run retained")
		}
	})
	t.Run("oversized-startup-refusal", func(t *testing.T) {
		l := startLab(t, hc)
		c := l.command(t, "")
		prefix := strings.Repeat("a", (64<<10)-1)
		message := prefix + "界" + strings.Repeat("b", 17<<20)
		l.w.wg.Go(func() { l.w.failed(key{c.SessionId, c.Run}, c.Initial, message) })
		step := l.next(t)
		q := step.q
		if q.HostId != l.w.host || q.BootGen != l.w.boot || len(q.Events) != 2 || q.Events[0].GetInputRefused().GetReason() != prefix || q.Events[0].WorkerSeq != 0 || q.Events[1].GetSessionExited().GetReason() != prefix || q.Events[1].WorkerSeq != 1 {
			t.Fatal("invalid refusal envelope")
		}
		step.finish(t, "unauth")
		retry := l.next(t)
		if !proto.Equal(retry.q, q) {
			t.Fatal("retry changed refusal")
		}
		retry.finish(t, "ok")
	})
}
