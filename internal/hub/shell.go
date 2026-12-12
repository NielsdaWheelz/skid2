package hub

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"time"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	"github.com/coder/websocket"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
)

type shellEntry struct {
	info       *pb.Shell
	cols, rows uint32
	exited     bool
	view       *viewer
}

type viewer struct {
	id, boot string
	expires  time.Time
	cancel   context.CancelFunc
	life     context.Context
	peers    [2]chan *websocket.Conn
}

// Published shell records are immutable, including the snapshots returned to waiters.
func (h *Hub) updateShell(e *shellEntry, alive bool) {
	e.info = proto.CloneOf(e.info)
	e.info.Alive = alive
	if alive {
		h.shells[e.info.ShellId] = e
	} else {
		delete(h.shells, e.info.ShellId)
		if e.view != nil {
			e.view.cancel()
		}
	}
	h.broadcast(&update{Update: &pb.SubscribeEventsResponse_ShellUpdated{ShellUpdated: e.info}})
}

func (h *Hub) exitShell(hostID, id string) {
	if e := h.shells[id]; e != nil && e.info.HostId == hostID {
		e.exited = true
		if e.info.Alive {
			h.updateShell(e, false)
		}
	}
}

func (h *Hub) replaceShells(hostID string, live []*pb.Shell) {
	for id := range h.shells {
		h.exitShell(hostID, id)
	}
	for _, s := range live {
		if s.GetShellId() != "" && h.shells[s.ShellId] == nil {
			h.updateShell(&shellEntry{info: &pb.Shell{ShellId: s.ShellId, HostId: hostID, Cwd: s.Cwd, CreatedAtUnixMs: s.CreatedAtUnixMs}}, true)
		}
	}
}

func (h *Hub) OpenShell(ctx context.Context, q *pb.OpenShellRequest) (*pb.OpenShellResponse, error) {
	if err := h.guard(ctx, h.st.Read(ctx), "", false); err != nil {
		return nil, err
	}
	id, err := uuid.Parse(q.GetShellId())
	if err != nil || id.Version() != 7 || id.String() != q.GetShellId() || q.GetHostId() == "" {
		return nil, RefusalError(invalid, "expected a uuidv7 shell id and host")
	}
	cols, rows := min(cmp.Or(q.Cols, 80), 1000), min(cmp.Or(q.Rows, 24), 500)
	h.mu.Lock()
	defer h.mu.Unlock()
	key := "shell-open:" + q.ShellId
	e, r := h.shells[q.ShellId], h.waiters[key]
	if e == nil {
		count := 0
		for _, other := range h.shells {
			if other.info.HostId == q.HostId {
				count++
			}
		}
		if count >= 16 {
			return nil, RefusalError(pb.RefusalCode_REFUSAL_CODE_LIMIT_EXCEEDED, "host already has 16 shells")
		}
		r = &receipt{host: q.HostId, cmd: &pb.WorkerCommand{CommandId: key, Kind: &pb.WorkerCommand_OpenShell{OpenShell: &pb.OpenShellCommand{ShellId: q.ShellId, Cwd: q.Cwd, Cols: cols, Rows: rows}}}}
		e = &shellEntry{info: &pb.Shell{ShellId: q.ShellId, HostId: q.HostId, Cwd: q.Cwd, CreatedAtUnixMs: time.Now().UnixMilli()}, cols: cols, rows: rows}
		h.submit(r)
		if r.err != nil {
			return nil, r.err
		}
		h.shells[q.ShellId] = e
		r.onDone = func() { h.updateShell(e, !e.exited && r.err == nil) }
	} else if e.info.HostId != q.HostId || e.info.Cwd != q.Cwd || (e.cols != 0 && (e.cols != cols || e.rows != rows)) {
		return nil, RefusalError(pb.RefusalCode_REFUSAL_CODE_IDEMPOTENCY_CONFLICT, "shell id reused")
	}
	if r != nil {
		h.mu.Unlock()
		_, err = h.sendAndWait(ctx, r)
		h.mu.Lock()
		if err != nil {
			return nil, err
		}
	}
	return &pb.OpenShellResponse{Shell: e.info}, nil
}

func (h *Hub) CloseShell(ctx context.Context, q *pb.CloseShellRequest) (*pb.CloseShellResponse, error) {
	if caller(ctx).Actor == "session" {
		return nil, RefusalError(denied, "sessions cannot close shells")
	}
	if err := h.guard(ctx, h.st.Read(ctx), "", false); err != nil {
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	id := q.GetShellId()
	e := h.shells[id]
	if e == nil || !e.info.Alive {
		return &pb.CloseShellResponse{}, RefusalError(pb.RefusalCode_REFUSAL_CODE_NOT_FOUND, id)
	}
	return &pb.CloseShellResponse{}, h.queue(e.info.HostId, &pb.WorkerCommand{CommandId: "shell-close:" + id, Kind: &pb.WorkerCommand_CloseShell{CloseShell: &pb.CloseShellCommand{ShellId: id}}})
}

func (h *Hub) RelayClientShell(ctx context.Context, id string, upgrade func() (*websocket.Conn, error)) error {
	if caller(ctx).Actor != "human" {
		return RefusalError(denied, "shell viewing requires a human caller")
	}
	h.mu.Lock()
	e := h.shells[id]
	if e == nil || !e.info.Alive {
		h.mu.Unlock()
		return RefusalError(pb.RefusalCode_REFUSAL_CODE_NOT_FOUND, id)
	}
	var token [16]byte
	_, _ = rand.Read(token[:])
	v := &viewer{id: hex.EncodeToString(token[:]), expires: time.Now().Add(10 * time.Second), peers: [2]chan *websocket.Conn{make(chan *websocket.Conn, 1), make(chan *websocket.Conn, 1)}}
	if err := h.queue(e.info.HostId, &pb.WorkerCommand{CommandId: "shell-attach:" + v.id, Kind: &pb.WorkerCommand_AttachShell{AttachShell: &pb.AttachShellCommand{ShellId: id, AttachId: v.id}}}); err != nil {
		h.mu.Unlock()
		return err
	}
	v.boot = h.hosts[e.info.HostId].boot
	if e.view != nil {
		e.view.cancel()
	}
	v.life, v.cancel = context.WithCancel(ctx)
	e.view = v
	h.mu.Unlock()
	err := v.relay(ctx, upgrade, 0)
	h.mu.Lock()
	if e.view == v {
		e.view = nil
	}
	h.mu.Unlock()
	return err
}

func (h *Hub) CompleteWorkerShell(ctx context.Context, attachID, hostID, bootID string, upgrade func() (*websocket.Conn, error)) error {
	h.mu.Lock()
	n := h.hosts[hostID]
	if attachID != "" && n != nil && n.info.Online && n.boot == bootID {
		for _, e := range h.shells {
			if v := e.view; v != nil && v.id == attachID && e.info.HostId == hostID && v.boot == bootID && v.life.Err() == nil && time.Now().Before(v.expires) {
				v.id = ""
				h.mu.Unlock()
				return v.relay(ctx, upgrade, 1)
			}
		}
	}
	h.mu.Unlock()
	return RefusalError(denied, "invalid or expired shell attachment")
}

// Each handler owns one socket and forwards its frames to the other.
func (v *viewer) relay(ctx context.Context, upgrade func() (*websocket.Conn, error), side int) error {
	stop := context.AfterFunc(ctx, v.cancel)
	defer stop()
	defer v.cancel()
	conn, err := upgrade()
	if err != nil {
		return err
	}
	defer func() { _ = conn.CloseNow() }()
	conn.SetReadLimit(1 << 20)
	v.peers[side] <- conn
	var peer *websocket.Conn
	select {
	case peer = <-v.peers[1-side]:
	case <-v.life.Done():
		return v.life.Err()
	case <-time.After(time.Until(v.expires)):
		return context.DeadlineExceeded
	}
	for {
		kind, data, err := conn.Read(v.life)
		if err != nil {
			return err
		}
		deadline, cancel := context.WithTimeout(v.life, 5*time.Second)
		err = peer.Write(deadline, kind, data)
		cancel()
		if err != nil {
			return err
		}
	}
}
