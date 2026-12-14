package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/encoding/protojson"
)

func TestMain(m *testing.M) {
	if os.Getenv("SKID_TEST_BINARY") == "1" {
		main()
		return
	}
	os.Exit(m.Run())
}

func TestUnixDaemonsAndCLI(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	dir := t.TempDir()
	// macOS sockaddr_un has only 104 bytes, including the terminator.
	sockets, err := os.MkdirTemp("/tmp", "skid-sockets-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockets) })
	socket := filepath.Join(sockets, "hub.sock")
	stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	stale.SetUnlinkOnClose(false)
	if err = stale.Close(); err != nil {
		t.Fatal(err)
	}

	cfg := filepath.Join(dir, "test.json")
	body, err := json.Marshal(map[string]any{"cache_dir": dir, "unix": socket, "db": filepath.Join(dir, "fresh", "state.db"), "host_id": "lab"})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(cfg, body, 0600); err != nil {
		t.Fatal(err)
	}
	profile := filepath.Join(dir, "agy")
	if err = os.WriteFile(profile, []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := func(args ...string) *exec.Cmd {
		c := exec.CommandContext(ctx, exe, args...)
		c.Env = append(os.Environ(), "SKID_TEST_BINARY=1", "GORACE=atexit_sleep_ms=0", "HOME="+dir, "PATH="+dir, "SKID_SESSION_ID=parent")
		return c
	}
	daemon := func(args ...string) {
		t.Helper()
		c := command(args...)
		var log bytes.Buffer
		c.Stderr = &log
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- c.Wait() }()
		// Stop while the parent test's context is still usable.
		t.Cleanup(func() {
			_ = c.Process.Signal(syscall.SIGTERM)
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("%v exited: %v: %s", args, err, log.String())
				}
			case <-time.After(5 * time.Second):
				_ = c.Process.Kill()
				t.Errorf("%v shutdown timed out: %v", args, <-done)
			}
		})
	}
	daemon("hub", "--config", cfg)

	wait := func(ready func() bool) {
		t.Helper()
		for !ready() {
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
	wait(func() bool {
		conn, err := net.DialTimeout("unix", socket, time.Second)
		if err != nil {
			return false
		}
		_ = conn.Close()
		return true
	})
	if st, err := os.Stat(socket); err != nil || st.Mode().Perm() != 0600 || st.Mode().Type() != os.ModeSocket {
		t.Fatalf("socket %v, err %v", st, err)
	}
	daemon("worker", "--config", cfg)
	run := func(args ...string) []byte {
		t.Helper()
		b, err := command(append([]string{"--unix", socket, "--json"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v: %s", args, err, b)
		}
		return b
	}
	snapshot := func() *pb.GetSnapshotResponse {
		t.Helper()
		var snap pb.GetSnapshotResponse
		if err := protojson.Unmarshal(run("ls"), &snap); err != nil {
			t.Fatal(err)
		}
		return &snap
	}
	wait(func() bool { s := snapshot(); return len(s.Hosts) == 1 && s.Hosts[0].Online })
	host := snapshot().Hosts[0]
	if host.HostId != "lab" || len(host.Profiles) != 1 || host.Profiles[0].Key != "agy" {
		t.Fatalf("unexpected worker %v", host)
	}
	// The fake provider exits at startup. Only --all should list the failed session.
	start := command("--unix", socket, "start", "--host", "lab", "--profile", "agy", "--cwd", dir, "--title", "dormant")
	start.Env = append(start.Env, "SKID_SESSION_ID=")
	if err := start.Run(); err == nil || len(snapshot().Sessions) != 0 {
		t.Fatal("failed session still active")
	}
	var all pb.GetSnapshotResponse
	if err := protojson.Unmarshal(run("ls", "--all"), &all); err != nil || len(all.Sessions) != 1 ||
		all.Sessions[0].Title != "dormant" || all.Sessions[0].Phase != pb.SessionPhase_SESSION_PHASE_FAILED {
		t.Fatal(&all, err)
	}
	if err := protojson.Unmarshal(run("quota"), new(pb.GetQuotaResponse)); err != nil {
		t.Fatal(err)
	}
	mc := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	session, err := mc.Connect(ctx, &mcp.CommandTransport{Command: command("mcp", "--hub", "unix://"+socket)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "get_quota", Arguments: map[string]any{}})
	if err != nil || result.IsError {
		t.Fatalf("stdio get_quota: %v %v", result, err)
	}
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}
	piped := command("mcp", "--unix", socket)
	piped.Stdin = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"pipe","version":"1"}}}` + "\n" +
		`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}` + "\n")
	out, err := piped.CombinedOutput()
	if err != nil || !strings.Contains(string(out), `"spawn_session"`) {
		t.Fatalf("piped mcp stdin EOF flush: %v: %s", err, out)
	}
}
