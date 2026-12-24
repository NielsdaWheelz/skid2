//go:build darwin

package e2e

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	rpc "github.com/NielsdaWheelz/skid2/gen/skid/v1/skidv1connect"
	"github.com/NielsdaWheelz/skid2/internal/driver"
	"github.com/NielsdaWheelz/skid2/internal/server"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
)

func TestLiveSwiftE2E(t *testing.T) {
	if os.Getenv("SKID_SWIFT_WIRE") != "1" {
		t.Skip("run via scripts/check")
	}

	replayEnv(t)
	// Stack setup may call t.Fatal. Keep it on the test goroutine.
	requests := make(chan func())
	mux := http.NewServeMux()
	dispatch := func(w http.ResponseWriter, fn func() object) {
		reply := make(chan object, 1)
		select {
		case requests <- func() { reply <- fn() }:
		case <-t.Context().Done():
			return
		}
		select {
		case result := <-reply:
			if err := json.NewEncoder(w).Encode(result); err != nil {
				t.Error(err)
			}
		case <-t.Context().Done():
		}
	}
	mux.HandleFunc("POST /raw", func(w http.ResponseWriter, _ *http.Request) {
		dispatch(w, func() object {
			raw := httptest.NewServer(rawFaults(t, t.Context()))
			t.Cleanup(raw.Close)
			return object{"raw_url": raw.URL}
		})
	})
	mux.HandleFunc("POST /stack", func(w http.ResponseWriter, r *http.Request) {
		dispatch(w, func() object { return swiftStack(t, r.URL.Query()) })
	})
	factory := httptest.NewServer(mux)
	t.Cleanup(factory.Close)
	cmd := exec.CommandContext(t.Context(), "swift", "test", "--package-path", "../macos", "--disable-xctest", "--only-use-versions-from-resolved-file")
	cmd.Env = append(os.Environ(), "SKID_TEST_FACTORY_URL="+factory.URL)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	check(t, cmd.Start())
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	for {
		select {
		case setup := <-requests:
			setup()
		case err := <-done:
			log := out.String()
			t.Log(log)
			check(t, err)
			for _, name := range []string{"liveAppKit()", "motionOwnershipZeroCaptureDiscreteWheelAndDisconnect()",
				"fourQuadrantResizeDiffAuxAndJumpToPlan()", "savedPositionsPlacementTiersTailAnchorsAndStaleNearTop()",
				"heavy500EventPathADohertyBudget()", "liveStore()", "swiftWire()", "streamingAndOlderPageRace()",
				"claudePermissionUsageAndWake()", "cancellationSoak(_:) with 2 test cases",
				"openingWatchdog(_:) with 8 test cases", "endStreamReleasesTransport(_:) with 3 test cases"} {
				if !strings.Contains(log, "Test "+name+" passed") {
					t.Errorf("missing successful Swift test: %s", name)
				}
			}
			for line := range strings.Lines(log) {
				if strings.Contains(line, "skipped") || strings.Contains(line, "warning:") && !strings.Contains(line, "ld: warning: search path '/Library/Developer/CommandLineTools/") {
					t.Error(line)
				}
			}
			return
		}
	}
}

func swiftStack(t *testing.T, opts url.Values) object {
	dir := gitRepo(t)
	for name, value := range map[string]string{"file": "modified", "staged": "added", "untracked": "new"} {
		check(t, os.WriteFile(filepath.Join(dir, name), []byte(value+"\n"), 0600))
	}
	git(t, dir, "add", "staged")

	cancelled, observe := context.WithCancel(t.Context())
	t.Cleanup(observe)
	result := object{"repo_dir": dir}
	var cfg server.Config
	var extra []net.Listener
	if opts.Get("unauth") == "1" {
		cfg.TailscaleSocket = filepath.Join(tempDir(t), "tailscaled.sock")
		who, err := net.Listen("unix", cfg.TailscaleSocket)
		check(t, err)
		local := &http.Server{Handler: http.NotFoundHandler()}
		go func() { _ = local.Serve(who) }()
		t.Cleanup(func() { check(t, local.Close()) })
		tcp, err := net.Listen("tcp", "127.0.0.1:0")
		check(t, err)
		extra = append(extra, tcp)
		raw := httptest.NewServer(rawFaults(t, cancelled))
		t.Cleanup(raw.Close)
		result["unauth_url"], result["raw_url"] = "http://"+tcp.Addr().String(), raw.URL
	}
	var models, quota string
	if opts.Get("quota") == "1" {
		models, quota = "fault_delayed_signout", "fault_zero_quota"
	}
	agy := configuredProfile(t, "agy", models, quota, "", "fault_swift")
	s := serveStack(t, []driver.Profile{
		profile(t, "codex", "session_full", "fault_swift"),
		profile(t, "claude", "fault_swift", "resume"), agy,
	}, func(next http.Handler) http.Handler { return swiftProxy(t, next, observe, agy.Home) }, cfg, extra...)
	if models == "" {
		s.waitProfiles(t, "host", 3)
	} else {
		// The Agy sign-out probe is held until Swift observes the zero balance.
		eventually(t, func() bool { return len(snapshot(t, s).Hosts) == 1 })
	}
	inputID := uuid.NewString()
	seed, err := s.StartSession(t.Context(), connect.NewRequest(&pb.StartSessionRequest{
		HostId: "host", ProfileKey: "codex", Cwd: dir, Model: "gpt-6.2-sol", Effort: "low", InitialPrompt: "run echo hello and reply ok", InputId: inputID,
	}))
	check(t, err)
	id := seed.Msg.Session.SessionId
	completedTurn(t, s, id, takenTurn(t, s, id, inputID))
	result["hub_url"], result["session_id"] = s.url, id
	return result
}

func swiftProxy(t *testing.T, next http.Handler, observe context.CancelFunc, home string) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/", next)
	mux.HandleFunc("POST /sign-out", func(http.ResponseWriter, *http.Request) {
		if err := os.WriteFile(filepath.Join(home, "signout"), nil, 0600); err != nil {
			t.Error(err)
		}
	})
	dropped, drop := context.WithCancel(t.Context())
	t.Cleanup(drop)
	resume := make(chan struct{})
	mux.HandleFunc("POST /drop", func(http.ResponseWriter, *http.Request) { drop() })
	mux.HandleFunc("POST /resume", func(http.ResponseWriter, *http.Request) { close(resume) })
	mux.HandleFunc(rpc.SkidServiceSubscribeEventsProcedure, func(w http.ResponseWriter, r *http.Request) {
		if dropped.Err() != nil {
			select {
			case <-resume:
				next.ServeHTTP(w, r)
			case <-r.Context().Done():
			case <-t.Context().Done():
			}
			return
		}
		defer func() {
			if r.Context().Err() != nil {
				observe()
			}
		}()
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		defer context.AfterFunc(dropped, cancel)()
		next.ServeHTTP(w, r.WithContext(ctx))
	})

	// Park one completed page. Swift inspects its actual wire cursors before
	// releasing it, possibly after selecting another conversation.
	var hold atomic.Bool
	held, release := make(chan []byte), make(chan struct{})
	mux.HandleFunc("POST /hold-get-events", func(http.ResponseWriter, *http.Request) { hold.Store(true) })
	mux.HandleFunc("POST /held", func(w http.ResponseWriter, r *http.Request) {
		select {
		case body := <-held:
			_, _ = w.Write(body)
		case <-r.Context().Done():
		case <-t.Context().Done():
		}
	})
	mux.HandleFunc("POST /release-get-events", func(w http.ResponseWriter, r *http.Request) {
		select {
		case release <- struct{}{}:
		case <-r.Context().Done():
		case <-t.Context().Done():
		}
	})
	mux.HandleFunc(rpc.SkidServiceGetEventsProcedure, func(w http.ResponseWriter, r *http.Request) {
		if !hold.Swap(false) {
			next.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		page := httptest.NewRecorder()
		next.ServeHTTP(page, r)
		select {
		case held <- body:
		case <-t.Context().Done():
			return
		}
		select {
		case <-release:
		case <-t.Context().Done():
			return
		}
		w.Header().Set("Content-Type", page.Header().Get("Content-Type"))
		w.WriteHeader(page.Code)
		_, _ = w.Write(page.Body.Bytes())
	})
	return mux
}

func rawFaults(t *testing.T, cancelled context.Context) http.Handler {
	msg, err := proto.Marshal(&pb.SubscribeEventsResponse{Update: &pb.SubscribeEventsResponse_Event{Event: &pb.SessionEvent{
		Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Text: "seed"}},
	}}})
	check(t, err)
	frame := append(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(msg))), msg...)
	end := []byte{2, 0, 0, 0, 2, '{', '}'}
	sent, stopped := make(chan struct{}), make(chan struct{})
	markSent := sync.OnceFunc(func() { close(sent) })
	markStopped := sync.OnceFunc(func() { close(stopped) })
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mode, _, _ := strings.Cut(r.URL.Path[1:], "/")
		flush := w.(http.Flusher).Flush
		w.Header().Set("Content-Type", "application/connect+proto")
		switch mode {
		case "sent", "stopped":
			select {
			case <-map[string]chan struct{}{"sent": sent, "stopped": stopped}[mode]:
			case <-r.Context().Done():
			case <-t.Context().Done():
			}
			return
		case "forbidden":
			http.Error(w, "browser origin forbidden", http.StatusForbidden)
			return
		case "truncated":
			_, _ = w.Write(frame)
			flush()
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_ = conn.Close()
			return
		case "chunked":
			if body, err := io.ReadAll(r.Body); err != nil || !bytes.Equal(body, make([]byte, 5)) {
				t.Errorf("subscription envelope: %x, %v", body, err)
			}
			select {
			case <-cancelled.Done():
			case <-r.Context().Done():
				return
			case <-t.Context().Done():
				return
			}
			for _, b := range append(frame, end...) {
				_, _ = w.Write([]byte{b})
				flush()
			}
			return
		case "opened":
			_, _ = w.Write(make([]byte, 5))
			flush()
			time.Sleep(time.Second)
			_, _ = w.Write(end)
			return
		case "headers":
		case "partial":
			_, _ = w.Write([]byte{0, 0, 0, 0, 2, 1})
		case "error", "live-error":
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("{"))
		case "end-stall", "live-end-stall", "snapshot-end-stall", "trailing":
			if mode == "snapshot-end-stall" {
				_, _ = w.Write([]byte{0, 0, 0, 0, 2, 66, 0})
			}
			_, _ = w.Write(end)
			if mode == "trailing" {
				_, _ = w.Write([]byte{0})
			}
		default:
			http.NotFound(w, r)
			return
		}
		flush()
		markSent()
		select {
		case <-r.Context().Done():
			markStopped()
		case <-t.Context().Done():
		}
	})
}
