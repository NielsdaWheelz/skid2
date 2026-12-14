//go:build darwin

package server

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	rpc "github.com/NielsdaWheelz/skid2/gen/skid/v1/skidv1connect"
	"github.com/NielsdaWheelz/skid2/internal/hub"
	"github.com/NielsdaWheelz/skid2/internal/store"
	"google.golang.org/protobuf/proto"
)

func TestSwiftWire(t *testing.T) {
	if os.Getenv("SKID_SWIFT_WIRE") != "1" {
		t.Skip("set SKID_SWIFT_WIRE=1 to run the Swift package tests")
	}
	const sessionID = "swift-wire"
	seed := &pb.SessionEvent{SessionId: sessionID, Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Text: "seed"}}}
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	})
	err = st.WriteTx(t.Context(), func(tx *store.Tx) (func(), error) {
		req := &pb.StartSessionRequest{HostId: "laptop", ProfileKey: "local", Cwd: "/"}
		if err := tx.CreateSession(sessionID, req, pb.Provider_PROVIDER_CODEX, "original"); err != nil {
			return nil, err
		}
		_, err := tx.AppendEvent(seed)
		return nil, err
	})
	if err != nil {
		t.Fatal(err)
	}
	h, err := hub.New(st, nil)
	if err != nil {
		t.Fatal(err)
	}
	who := func(context.Context, string) (string, error) { return "me", nil }
	unauthed, _ := newHTTPHub(t, nil, who)
	authed := newHandler(h, []string{"me"}, who)
	cancelled := make(chan struct{})
	markCancelled := sync.OnceFunc(func() { close(cancelled) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authed.ServeHTTP(w, r)
		if r.URL.Path == rpc.SkidServiceSubscribeEventsProcedure {
			select {
			case <-r.Context().Done():
				markCancelled()
			default:
			}
		}
	}))
	t.Cleanup(srv.Close)

	msg, err := proto.Marshal(&pb.SubscribeEventsResponse{Update: &pb.SubscribeEventsResponse_Event{Event: seed}})
	if err != nil {
		t.Fatal(err)
	}
	frame := append(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(msg))), msg...)
	raw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/forbidden" + rpc.SkidServiceGetSnapshotProcedure, "/forbidden" + rpc.SkidServiceSubscribeEventsProcedure:
			http.Error(w, "browser origin forbidden", http.StatusForbidden)
		case "/truncated" + rpc.SkidServiceSubscribeEventsProcedure:
			w.Header().Set("Content-Type", "application/connect+proto")
			if _, err := w.Write(frame); err != nil {
				t.Error(err)
				return
			}
			w.(http.Flusher).Flush()
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_ = conn.Close()
		case "/chunked" + rpc.SkidServiceSubscribeEventsProcedure:
			body, err := io.ReadAll(r.Body)
			if err != nil || !bytes.Equal(body, []byte{0, 0, 0, 0, 0}) {
				t.Errorf("default subscription envelope: %x, %v", body, err)
			}
			select {
			case <-cancelled:
			case <-r.Context().Done():
				return
			case <-time.After(5 * time.Second):
				t.Error("Swift kept the live subscription open after consumer cancellation")
				return
			}
			w.Header().Set("Content-Type", "application/connect+proto")
			for _, b := range append(bytes.Clone(frame), 2, 0, 0, 0, 2, '{', '}') {
				if _, err := w.Write([]byte{b}); err != nil {
					t.Error(err)
					return
				}
				w.(http.Flusher).Flush()
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(raw.Close)
	cmd := exec.CommandContext(t.Context(), "swift", "test", "--package-path", "../../macos", "--disable-xctest", "--only-use-versions-from-resolved-file")
	cmd.Env = append(os.Environ(), "SKID_TEST_HUB_URL="+srv.URL, "SKID_TEST_UNAUTH_HUB_URL="+unauthed.URL,
		"SKID_TEST_RAW_URL="+raw.URL, "SKID_TEST_SESSION_ID="+sessionID)
	out, err := cmd.CombinedOutput()
	t.Logf("swift test:\n%s", out)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-cancelled:
	default:
		t.Fatal("Go never observed a cancelled SubscribeEvents request")
	}
}
