package worker

import (
	"cmp"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	"github.com/coder/websocket"
	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

const ringSize = 64 << 10

type shell struct {
	info           *pb.Shell
	life           context.Context
	cancel, detach context.CancelFunc
	tty            *os.File
	done           chan struct{}
	mu             sync.Mutex
	ring           []byte
	out            chan []byte
}

// Reopen the master through os.NewFile so Go registers it with the poller.
func pollable(tty *os.File) (*os.File, error) {
	defer func() { _ = tty.Close() }()
	raw := tty.Fd()
	if err := unix.SetNonblock(int(raw), true); err != nil {
		return nil, err
	}
	fd, err := unix.FcntlInt(raw, unix.F_DUPFD_CLOEXEC, 0)
	return os.NewFile(uintptr(fd), "shell-pty"), err
}
func (w *Worker) openShell(ctx context.Context, c *pb.OpenShellCommand) error {
	if !validID(c.ShellId) {
		return refused(pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "invalid shell id")
	}

	life, end := context.WithCancel(ctx)
	cmd := exec.CommandContext(life, cmp.Or(os.Getenv("SHELL"), "/bin/sh"), "-l")
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGHUP) }
	cmd.Dir, cmd.WaitDelay = c.Cwd, 250*time.Millisecond
	cmd.Env = slices.DeleteFunc(cmd.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "SKID_SESSION_TOKEN=") })
	tty, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: uint16(min(cmp.Or(c.Cols, 80), 1000)), Rows: uint16(min(cmp.Or(c.Rows, 24), 500))})
	var unrecord func()
	if err == nil {
		tty, err = pollable(tty)
	}
	if err == nil {
		unrecord, err = w.record("shell:"+c.ShellId, cmd.Process.Pid)
	}
	if err != nil {
		end()
		_ = tty.Close()
		_ = cmd.Wait()
		return err
	}
	s := &shell{life: life, cancel: end, done: make(chan struct{}), detach: func() {}, tty: tty,
		info: &pb.Shell{ShellId: c.ShellId, HostId: w.HostID, Cwd: c.Cwd, Alive: true, CreatedAtUnixMs: time.Now().UnixMilli()}}
	w.shells.Store(c.ShellId, s)
	w.wg.Go(func() { _, _ = io.Copy(s, tty) })
	w.wg.Go(func() {
		_ = cmd.Wait()
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		s.mu.Lock()
		_ = tty.Close()
		s.mu.Unlock()
		unrecord()
		w.shells.Delete(c.ShellId)
		end()
		close(s.done)
		w.deliver(ctx, &pb.ReportEventsRequest{ExitedShellIds: []string{c.ShellId}})
	})
	return nil
}
func (s *shell) Write(b []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ring = append(s.ring, b...)
	s.ring = s.ring[max(0, len(s.ring)-ringSize):]
	if s.out != nil {
		select {
		case s.out <- slices.Clone(b):
		default:
			s.detach()
			s.out = nil
		}
	}
	return len(b), nil
}

// Claim the viewer in stream order, before its asynchronous dial.
func (w *Worker) attach(s *shell, id string) func() error {
	if s == nil {
		return func() error { return refused(pb.RefusalCode_REFUSAL_CODE_NOT_FOUND, "shell exited") }
	}
	life, end := context.WithCancel(s.life)
	out := make(chan []byte, 64)
	s.mu.Lock()
	s.detach()
	s.detach, s.out = end, out
	if len(s.ring) > 0 {
		out <- slices.Clone(s.ring)
	}
	s.mu.Unlock()
	return func() error {
		u := strings.TrimRight(w.HubURL, "/") + "/v1/worker/shells/" + url.PathEscape(id) + "/ws"
		dial, cancel := context.WithTimeout(life, 10*time.Second)
		conn, _, err := websocket.Dial(dial, u, &websocket.DialOptions{HTTPClient: w.HTTPClient, HTTPHeader: http.Header{"Skid-Worker-Boot-Id": {w.boot}}})
		cancel()
		if err != nil {
			end()
			return err
		}
		w.wg.Go(func() {
			defer func() { _ = conn.CloseNow() }()
			for {
				select {
				case <-life.Done():
					return
				case b := <-out:
					timeout, cancel := context.WithTimeout(life, 5*time.Second)
					err := conn.Write(timeout, websocket.MessageBinary, b)
					cancel()
					if err != nil {
						return
					}
				}
			}
		})
		w.wg.Go(func() {
			defer end()
			conn.SetReadLimit(ringSize)
			for typ, b, err := conn.Read(life); err == nil; typ, b, err = conn.Read(life) {
				var size struct{ Cols, Rows uint32 }
				if typ == websocket.MessageBinary {
					_, err = s.tty.Write(b)
				} else if err = json.Unmarshal(b, &size); err == nil {
					s.mu.Lock()
					err = pty.Setsize(s.tty, &pty.Winsize{Cols: uint16(min(cmp.Or(size.Cols, 80), 1000)), Rows: uint16(min(cmp.Or(size.Rows, 24), 500))})
					s.mu.Unlock()
				}
				if err != nil {
					return
				}
			}
		})
		return nil
	}
}
