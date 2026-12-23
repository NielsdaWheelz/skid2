// Package hub owns the session ledger and the connected worker streams.
package hub

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"connectrpc.com/connect"
	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	"github.com/NielsdaWheelz/skid2/internal/store"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
)

func RefusalError(code pb.RefusalCode, msg string) *connect.Error {
	return refusal(code, errors.New(msg))
}

func refusal(code pb.RefusalCode, cause error) *connect.Error {
	status := map[pb.RefusalCode]connect.Code{
		pb.RefusalCode_REFUSAL_CODE_PERMISSION_DENIED: connect.CodePermissionDenied, pb.RefusalCode_REFUSAL_CODE_HOST_OFFLINE: connect.CodeUnavailable, pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT: connect.CodeInvalidArgument,
		pb.RefusalCode_REFUSAL_CODE_NOT_FOUND: connect.CodeNotFound, pb.RefusalCode_REFUSAL_CODE_LIMIT_EXCEEDED: connect.CodeResourceExhausted,
		pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED: connect.CodeUnauthenticated, pb.RefusalCode_REFUSAL_CODE_INTERNAL: connect.CodeInternal,
	}
	err := connect.NewError(cmp.Or(status[code], connect.CodeFailedPrecondition), cause)
	if d, e := connect.NewErrorDetail(&pb.RefusalDetail{Code: code, Message: cause.Error()}); e == nil {
		err.AddDetail(d)
	}
	return err
}

func mapped(err error) error {
	if err == nil {
		return nil
	}
	for cause, code := range map[error]pb.RefusalCode{
		store.ErrLimitExceeded:    pb.RefusalCode_REFUSAL_CODE_LIMIT_EXCEEDED,
		store.ErrPermissionDenied: pb.RefusalCode_REFUSAL_CODE_PERMISSION_DENIED,
		store.ErrNotFound:         pb.RefusalCode_REFUSAL_CODE_NOT_FOUND, store.ErrConflict: pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT,
		store.ErrSessionClosed: pb.RefusalCode_REFUSAL_CODE_SESSION_CLOSING,
		store.ErrSessionEnded:  pb.RefusalCode_REFUSAL_CODE_SESSION_ENDED,
		store.ErrHasChildren:   pb.RefusalCode_REFUSAL_CODE_HAS_CHILDREN,
		store.ErrInvalidState:  pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT,
	} {
		if errors.Is(err, cause) {
			return refusal(code, err)
		}
	}
	return err
}

func sanitizeTitle(raw string) string {
	rs := []rune(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) || r == '\u2028' || r == '\u2029' {
			return -1
		}
		return r
	}, raw))
	return strings.TrimRight(string(rs[:min(120, len(rs))]), "\u200d")
}

type update = pb.SubscribeEventsResponse
type host struct {
	// Only the catalog changes during a stream. Both fields are guarded by h.mu.
	info              *pb.HostInfo
	catalogRevision   int64
	id, boot, homeDir string
	commands          chan []*pb.WorkerCommand
	ctx               context.Context
	cancel            context.CancelFunc
}
type owner struct {
	host         string
	incarnation  int64
	maxWorkerSeq int64
}
type receipt struct {
	key    string
	node   *host
	result chan *pb.ReportCommandResultRequest
}
type Hub struct {
	st         *store.Store
	mu         sync.Mutex
	hosts      map[string]*host
	waiters    map[string]*receipt
	answers    sync.Map
	owners     map[string]owner
	subs       map[chan *update]*pb.SubscribeEventsRequest
	usage      *pb.GetQuotaResponse
	pollWake   chan struct{}
	dirtyQuota map[accountID]bool
}

func New(st *store.Store) (*Hub, error) {
	h := &Hub{st: st, hosts: map[string]*host{}, waiters: map[string]*receipt{}, owners: map[string]owner{},
		subs: map[chan *update]*pb.SubscribeEventsRequest{}, pollWake: make(chan struct{}, 1),
		dirtyQuota: map[accountID]bool{}, usage: &pb.GetQuotaResponse{}}
	err := h.write(context.Background(), func(c *change) error {
		if err := c.RecoverDispatched(); err != nil {
			return err
		}
		return c.finishUnboundClosing("")
	})
	if err != nil {
		return nil, fmt.Errorf("recover sessions: %w", err)
	}
	return h, nil
}

func (c *change) finishUnboundClosing(hostID string) error {
	sessions, err := c.UnboundClosing(hostID)
	if err != nil {
		return err
	}
	for _, s := range sessions {
		if err := c.finish(s, exitEvent(s.SessionId, true, "stopped")); err != nil {
			return err
		}
	}
	return nil
}

// The store serializes writers. Publish RAM changes only after their transaction commits.
type change struct {
	*store.Tx
	*Hub
	after           []func()
	dirty           map[string]struct{}
	expandAncestors bool
}

func (c *change) onCommit(f func()) { c.after = append(c.after, f) }
func (c *change) emit(u *update)    { c.onCommit(func() { c.broadcast(u) }) }
func (h *Hub) write(ctx context.Context, fn func(*change) error) error {
	return h.st.WriteTx(ctx, func(tx *store.Tx) (func(), error) {
		c := &change{Tx: tx, Hub: h, dirty: map[string]struct{}{}}
		if err := fn(c); err != nil {
			return nil, err
		}
		sessions, err := c.ListDirty(slices.Collect(maps.Keys(c.dirty)), c.expandAncestors)
		if err != nil {
			return nil, err
		}
		for _, s := range sessions {
			c.emit(&update{Update: &pb.SubscribeEventsResponse_SessionUpsert{SessionUpsert: s}})
		}
		return func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			for _, f := range c.after {
				f()
			}
		}, nil
	})
}

func (h *Hub) writeSession(ctx context.Context, id string, fn func(*change, *pb.Session) error) error {
	return h.write(ctx, func(c *change) error {
		s, err := c.GetSession(id)
		if err != nil {
			return err
		}
		return fn(c, s)
	})
}

func checkOwner(s *pb.Session, jarvis bool) error {
	if (s.ClientLaunchKey != "") != jarvis {
		return RefusalError(pb.RefusalCode_REFUSAL_CODE_PERMISSION_DENIED, "session owner mismatch")
	}
	return nil
}

func (h *Hub) writeOwned(ctx context.Context, id string, jarvis bool, fn func(*change, *pb.Session) error) error {
	return h.writeSession(ctx, id, func(c *change, s *pb.Session) error {
		if err := checkOwner(s, jarvis); err != nil {
			return err
		}
		return fn(c, s)
	})
}

func (h *Hub) node(id string) *host {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.hosts[id]
}

func (c *change) appendEvent(s *pb.Session, e *pb.SessionEvent) (bool, error) {
	fresh, err := c.AppendEvent(e)
	if !fresh {
		return false, err
	}
	c.emit(&update{Update: &pb.SubscribeEventsResponse_Event{Event: e}})
	u := e.GetUsageUpdated()
	switch {
	case e.GetMessage() != nil, e.GetToolCall() != nil, e.ScopeId != "" && e.GetError() != nil,
		u != nil && max(0, u.ContextUsed) == s.ContextUsed && max(0, u.ContextSize) == s.ContextSize:
		// History alone changed.
	default:
		c.dirty[e.SessionId] = struct{}{}
	}
	return true, nil
}

// Caller holds h.mu. A reconnect can see fewer durable events than live partials.
func (h *Hub) setOwner(id, host string, inc, minSeq int64) {
	if prev := h.owners[id]; prev.host == host && prev.incarnation == inc {
		minSeq = max(minSeq, prev.maxWorkerSeq)
	}
	h.owners[id] = owner{host, inc, minSeq}
}

func (h *Hub) broadcast(u *update) {
	id := cmp.Or(u.GetEvent().GetSessionId(), u.GetSessionUpsert().GetSessionId())
	seq := u.GetEvent().GetSeq()
	if s := u.GetSessionUpsert(); s != nil {
		if s.Phase < pb.SessionPhase_SESSION_PHASE_CLOSING {
			h.setOwner(id, s.HostId, s.Incarnation, 0)
		} else {
			delete(h.owners, id)
		}
	}
	for updates, q := range h.subs {
		if (q.SessionId != "" && id != "" && id != q.SessionId) || (q.Snapshot == nil && seq > 0 && seq <= q.AfterSeq) {
			continue
		}
		select {
		case updates <- u:
		default:
			delete(h.subs, updates)
			close(updates)
		}
	}
}

func (n *host) online() bool { return n != nil && n.commands != nil }

func (n *host) authenticate(boot string) error {
	if n != nil && n.boot != boot {
		return RefusalError(pb.RefusalCode_REFUSAL_CODE_PERMISSION_DENIED, "stale worker boot")
	}
	if !n.online() {
		return RefusalError(pb.RefusalCode_REFUSAL_CODE_HOST_OFFLINE, "worker disconnected")
	}
	return nil
}

func (n *host) push(cmd *pb.WorkerCommand) {
	// Producers hold the hub mutex. One batch can grow while the stream sends another.
	var batch []*pb.WorkerCommand
	select {
	case batch = <-n.commands:
	default:
	}
	n.commands <- append(batch, cmd)
}
func startID(id string, inc int64) string { return fmt.Sprintf("start:%s:%d", id, inc) }
func stopID(id string, inc int64) string  { return fmt.Sprintf("stop:%s:%d", id, inc) }

func (n *host) stop(id string, inc int64) {
	if n.online() {
		n.push(&pb.WorkerCommand{CommandId: stopID(id, inc), Kind: &pb.WorkerCommand_StopSession{StopSession: &pb.StopSessionCommand{SessionId: id, Incarnation: inc}}})
	}
}

// Called under h.mu. Keep the stream identity for outstanding receipts and
// replace only the immutable snapshot seen by subscribers.
func (h *Hub) publishHost(n *host, machineID string, revision int64, profiles []*pb.ProfileInfo) {
	if prev := h.hosts[n.id]; prev != nil && prev != n {
		if prev.online() {
			prev.cancel()
		}
		if prev.boot == n.boot && prev.catalogRevision > revision {
			revision, profiles = prev.catalogRevision, prev.info.Profiles
		}
	}
	n.catalogRevision = revision
	n.info = &pb.HostInfo{HostId: n.id, MachineId: machineID, Online: n.online(), Profiles: profiles}
	h.hosts[n.id] = n
	accounts := h.publishUsage(nil, 0)
	if n.online() {
		now := time.Now().UnixMilli()
		for _, p := range profiles {
			id := accountID{p.Provider, p.Key}
			if r := accounts[id].Reading; p.UnavailableReason == "" && (r == nil || hasExpiredWindow(r, now)) {
				h.wakeQuota(id)
			}
		}
	}
	h.broadcast(&update{Update: &pb.SubscribeEventsResponse_HostUpdated{HostUpdated: n.info}})
}

func (h *Hub) UpdateProfiles(_ context.Context, req *connect.Request[pb.UpdateProfilesRequest]) (*connect.Response[pb.UpdateProfilesResponse], error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	q := req.Msg
	n := h.hosts[q.HostId]
	if err := n.authenticate(q.WorkerBootId); err != nil {
		return nil, err
	}
	if q.CatalogRevision > n.catalogRevision {
		h.publishHost(n, n.info.MachineId, q.CatalogRevision, q.Profiles)
	}
	return connect.NewResponse(&pb.UpdateProfilesResponse{}), nil
}

func (h *Hub) OpenCommandStream(ctx context.Context, q *connect.Request[pb.OpenCommandStreamRequest], stream *connect.ServerStream[pb.OpenCommandStreamResponse]) error {
	return h.openCommandStream(ctx, q.Msg, stream.Send)
}
func (h *Hub) openCommandStream(ctx context.Context, q *pb.OpenCommandStreamRequest, send func(*pb.OpenCommandStreamResponse) error) (err error) {
	id := q.HostId
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	n := &host{id: id, boot: q.WorkerBootId, homeDir: q.HomeDir,
		commands: make(chan []*pb.WorkerCommand, 1), ctx: ctx, cancel: cancel}
	err = h.write(ctx, func(c *change) error {
		if prev := h.node(id); id == "" || n.boot == "" || (prev != nil && prev.boot > n.boot) {
			log.Printf("worker identity or boot rejected host=%s boot=%s", id, n.boot)
			return RefusalError(pb.RefusalCode_REFUSAL_CODE_PERMISSION_DENIED, "worker identity or boot mismatch")
		}
		if err := c.demoteHostDispatched(id); err != nil {
			return err
		}
		sessions, err := c.ListNonTerminalByHost(id)
		if err != nil {
			return err
		}
		live := map[string]int64{}
		for _, run := range q.LiveRuns {
			live[run.SessionId] = max(live[run.SessionId], run.Incarnation)
		}
		c.onCommit(func() {
			h.publishHost(n, q.MachineId, q.CatalogRevision, q.Profiles)
			n.push(nil) // stream acknowledgement precedes inventory commands
			for sid, inc := range live {
				n.stop(sid, inc)
			}
		})
		for _, s := range sessions {
			sid := s.SessionId
			inc, found := live[sid]
			if !found || inc != s.Incarnation {
				if s.Phase == pb.SessionPhase_SESSION_PHASE_CLOSING && s.NativeId == "" {
					err = c.finish(s, exitEvent(sid, true, "stopped"))
				} else {
					err = c.finish(s, exitEvent(sid, false, "worker disconnected"))
				}
			} else if s.Phase < pb.SessionPhase_SESSION_PHASE_CLOSING {
				delete(live, sid)
				maxSeq, err := c.MaxWorkerSeq(sid)
				if err != nil {
					return err
				}
				c.onCommit(func() { h.setOwner(sid, id, inc, maxSeq) })
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return mapped(err)
	}
	log.Printf("worker connected host=%s boot=%s", id, n.boot)
	defer func() {
		log.Printf("worker disconnected host=%s boot=%s err=%v", id, n.boot, err)
		h.mu.Lock()
		if h.hosts[id] != n {
			h.mu.Unlock()
			return
		}
		h.publishHost(&host{id: id, boot: n.boot}, n.info.MachineId, n.catalogRevision, n.info.Profiles)
		h.mu.Unlock()
		if cleanup := h.write(context.Background(), func(c *change) error {
			if c.node(id).online() {
				return nil
			}
			if err := c.demoteHostDispatched(id); err != nil {
				return err
			}
			return c.finishUnboundClosing(id)
		}); cleanup != nil {
			err = errors.Join(err, cleanup)
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case batch := <-n.commands:
			for _, cmd := range batch {
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := send(&pb.OpenCommandStreamResponse{Command: cmd}); err != nil {
					return err
				}
			}
		}
	}
}

func readSnapshot(r store.Reader, q *pb.GetSnapshotRequest, s *pb.GetSnapshotResponse) error {
	var err error
	s.LatestSeq, err = r.LatestSeq()
	if err == nil && q != nil {
		s.Sessions, err = r.ListSessions(q.IncludeEnded, int(q.EndedLimit))
	}
	return err
}

// Called under h.mu.
func (h *Hub) inventory(s *pb.GetSnapshotResponse) {
	s.Usage = h.usage
	s.Hosts = h.hostInfo()
}

// Called under h.mu. Published host records are immutable.
func (h *Hub) hostInfo() []*pb.HostInfo {
	hosts := make([]*pb.HostInfo, 0, len(h.hosts))
	for _, n := range h.hosts {
		hosts = append(hosts, n.info)
	}
	return hosts
}

// Commit order covers both ledger reads and subscription registration.
func (h *Hub) snapshot(ctx context.Context, q *pb.SubscribeEventsRequest, sub chan *update) (*pb.GetSnapshotResponse, error) {
	s := new(pb.GetSnapshotResponse)
	err := h.st.WriteTx(ctx, func(tx *store.Tx) (func(), error) {
		err := readSnapshot(tx.Reader, q.Snapshot, s)
		return func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.subs[sub] = q
			h.inventory(s)
		}, err
	})
	return s, mapped(err)
}

func (h *Hub) GetSnapshot(ctx context.Context, req *connect.Request[pb.GetSnapshotRequest]) (*connect.Response[pb.GetSnapshotResponse], error) {
	s := new(pb.GetSnapshotResponse)
	err := h.st.ReadTx(ctx, func(r store.Reader) error { return readSnapshot(r, req.Msg, s) })
	h.mu.Lock()
	h.inventory(s)
	h.mu.Unlock()
	return connect.NewResponse(s), mapped(err)
}

func (h *Hub) SubscribeEvents(ctx context.Context, q *connect.Request[pb.SubscribeEventsRequest], stream *connect.ServerStream[pb.SubscribeEventsResponse]) error {
	return h.Subscribe(ctx, q.Msg, stream.Send)
}

// Subscribe sends the snapshot or replay and subsequent updates until send returns an error.
func (h *Hub) Subscribe(ctx context.Context, q *pb.SubscribeEventsRequest, send func(*pb.SubscribeEventsResponse) error) error {
	if q.Snapshot == nil && q.AfterSeq < 0 {
		return RefusalError(pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "negative sequence")
	}
	sub := make(chan *update, 128)
	s, err := h.snapshot(ctx, q, sub)
	if err != nil {
		return err
	}
	defer func() {
		h.mu.Lock()
		delete(h.subs, sub)
		h.mu.Unlock()
	}()
	if q.Snapshot != nil {
		if err := send(&update{Update: &pb.SubscribeEventsResponse_Snapshot{Snapshot: s}}); err != nil {
			return err
		}
	} else if err := h.replayEvents(ctx, q, s, send); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case u, ok := <-sub:
			if !ok {
				latest, err := h.st.Read(ctx).LatestSeq()
				if err != nil {
					return mapped(err)
				}
				return send(&update{Update: &pb.SubscribeEventsResponse_ResyncRequired{ResyncRequired: &pb.ResyncRequired{LatestSeq: latest, Reason: "subscriber overflow"}}})
			}
			if err := send(u); err != nil {
				return err
			}
		}
	}
}

func (h *Hub) replayEvents(ctx context.Context, q *pb.SubscribeEventsRequest, s *pb.GetSnapshotResponse, send func(*update) error) error {
	for _, v := range s.Hosts {
		if err := send(&update{Update: &pb.SubscribeEventsResponse_HostUpdated{HostUpdated: v}}); err != nil {
			return err
		}
	}
	if err := send(&update{Update: &pb.SubscribeEventsResponse_UsageReplaced{UsageReplaced: s.Usage}}); err != nil {
		return err
	}
	r := h.st.Read(ctx)
	for cursor := q.AfterSeq; cursor < s.LatestSeq; {
		events, more, err := r.ListEvents(q.SessionId, cursor, 0, 128)
		if err != nil {
			return mapped(err)
		}
		for _, e := range events {
			cursor = e.Seq
			if cursor > s.LatestSeq {
				break
			}
			if err := send(&update{Update: &pb.SubscribeEventsResponse_Event{Event: e}}); err != nil {
				return err
			}
		}
		if !more {
			break
		}
	}
	return nil
}

func (h *Hub) GetEvents(ctx context.Context, req *connect.Request[pb.GetEventsRequest]) (*connect.Response[pb.GetEventsResponse], error) {
	q := req.Msg
	events, more, err := h.st.Read(ctx).ListEvents(q.SessionId, q.AfterSeq, q.BeforeSeq, cmp.Or(q.Limit, 128))
	return connect.NewResponse(&pb.GetEventsResponse{Events: events, HasMore: more}), mapped(err)
}

func (c *change) demoteHostDispatched(hostID string) error {
	ids, err := c.DemoteHostDispatched(hostID)
	for _, id := range ids {
		c.dirty[id] = struct{}{}
	}
	return err
}

func exitEvent(id string, ok bool, reason string) *pb.SessionEvent {
	return &pb.SessionEvent{SessionId: id, TsUnixMs: time.Now().UnixMilli(), Payload: &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{Ok: ok, Reason: reason}}}
}
func (c *change) finish(s *pb.Session, e *pb.SessionEvent) error {
	exit := e.GetSessionExited()
	phase := pb.SessionPhase_SESSION_PHASE_FAILED
	if exit.Ok || (s.Phase == pb.SessionPhase_SESSION_PHASE_CLOSING && e.WorkerSeq > 0) {
		phase = pb.SessionPhase_SESSION_PHASE_ENDED
	}
	exit.Ok = phase == pb.SessionPhase_SESSION_PHASE_ENDED
	e.Incarnation = s.Incarnation
	if fresh, err := c.appendEvent(s, e); err != nil || !fresh {
		return err
	}
	if err := c.DemoteSessionDispatched(s.SessionId); err != nil {
		return err
	}
	if s.NativeId == "" {
		if err := c.RefuseUnboundQueued(s.SessionId, exit.Reason); err != nil {
			return err
		}
	}
	return c.FinishSession(s.SessionId, phase, exit.Reason)
}

func (c *change) apply(hostID string, e *pb.SessionEvent, drainCandidates map[string]struct{}) error {
	s, err := c.GetSession(e.GetSessionId())
	if err != nil {
		return err
	}
	if s.HostId != hostID {
		return RefusalError(pb.RefusalCode_REFUSAL_CODE_PERMISSION_DENIED, "session host mismatch")
	}
	if e.Incarnation != s.Incarnation {
		return store.ErrInvalidState
	}
	if e.WorkerSeq <= 0 {
		return RefusalError(pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "durable event needs a sequence")
	}
	if e.GetSessionExited() != nil {
		return c.finish(s, e)
	}
	c.onCommit(func() {
		if o, ok := c.owners[e.SessionId]; ok && o.incarnation == e.Incarnation {
			o.maxWorkerSeq = max(o.maxWorkerSeq, e.WorkerSeq)
			c.owners[e.SessionId] = o
		}
	})
	if refused, ok := e.Payload.(*pb.SessionEvent_InputRefusedId); ok {
		u, err := uuid.Parse(refused.InputRefusedId)
		if err != nil || e.ScopeId != "" {
			return store.ErrInvalidState
		}
		matched, err := c.RefuseInputByEvent(s.SessionId, u.String(), s.Incarnation)
		if matched {
			c.dirty[s.SessionId] = struct{}{}
			drainCandidates[s.SessionId] = struct{}{}
		}
		return err
	}
	if i := e.GetInteractionOpened(); i != nil && i.SessionId != s.SessionId {
		return RefusalError(pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "interaction session mismatch")
	}
	if v := e.GetTitleUpdated(); v != nil {
		v.Title = sanitizeTitle(v.Title)
	}
	fresh, err := c.appendEvent(s, e)
	if !fresh {
		return err
	}
	if turn := e.GetTurnLifecycle(); turn != nil && !turn.Started {
		c.onCommit(func() { c.wakeQuota(accountID{s.Provider, s.ProfileKey}) })
		if e.ScopeId == "" && !turn.Stopped && !turn.Failed {
			drainCandidates[s.SessionId] = struct{}{}
		}
	}
	if e.GetMessage().GetInputId() != "" {
		c.dirty[s.SessionId] = struct{}{}
		drainCandidates[s.SessionId] = struct{}{}
	}
	if e.GetNativeIdBound() != nil && s.Phase == pb.SessionPhase_SESSION_PHASE_STARTING ||
		e.GetInteractionResolved() != nil && s.Phase == pb.SessionPhase_SESSION_PHASE_AWAITING_INTERACTION {
		drainCandidates[s.SessionId] = struct{}{}
	}
	return nil
}

func (h *Hub) ReportEvents(ctx context.Context, req *connect.Request[pb.ReportEventsRequest]) (*connect.Response[pb.ReportEventsResponse], error) {
	q, out := req.Msg, new(pb.ReportEventsResponse)
	if len(q.Events) == 0 {
		return connect.NewResponse(out), h.node(q.HostId).authenticate(q.WorkerBootId)
	}
	for _, e := range q.Events {
		if e.GetScopeId() == "" && e.GetMessage().GetRole() == pb.MessageRole_MESSAGE_ROLE_USER {
			return nil, RefusalError(pb.RefusalCode_REFUSAL_CODE_PERMISSION_DENIED, "only the hub records root user input")
		}
	}
	for events := q.Events; len(events) > 0; {
		partial := events[0].GetMessage().GetPartial()
		i := 1
		for i < len(events) && events[i].GetMessage().GetPartial() == partial {
			i++
		}
		run := events[:i]
		var err error
		if partial {
			err = h.partials(q, run, out)
		} else {
			err = h.write(ctx, func(c *change) error { return c.durable(q, run, out) })
		}
		if err != nil {
			return nil, mapped(err)
		}
		events = events[i:]
	}
	return connect.NewResponse(out), nil
}

func (c *change) durable(q *pb.ReportEventsRequest, events []*pb.SessionEvent, out *pb.ReportEventsResponse) error {
	n := c.node(q.HostId)
	if err := n.authenticate(q.WorkerBootId); err != nil {
		return err
	}
	base := len(out.FencedSessionIds)
	drainCandidates := map[string]struct{}{}
	for _, e := range events {
		id, after := e.GetSessionId(), len(c.after)
		_, hadDirty := c.dirty[id]
		fenced, err := c.Savepoint(func() error { return c.apply(q.HostId, e, drainCandidates) })
		if err != nil {
			return err
		}
		if fenced {
			c.after = c.after[:after]
			if !hadDirty {
				delete(c.dirty, id)
			}
			out.FencedSessionIds = append(out.FencedSessionIds, id)
		}
	}
	for _, id := range out.FencedSessionIds[base:] {
		delete(drainCandidates, id)
	}
	for id := range drainCandidates {
		if err := c.tryDrain(id, n); err != nil {
			return err
		}
	}
	return nil
}

func (h *Hub) partials(q *pb.ReportEventsRequest, events []*pb.SessionEvent, out *pb.ReportEventsResponse) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.hosts[q.HostId].authenticate(q.WorkerBootId); err != nil {
		return err
	}
	for _, e := range events {
		switch o, ok := h.owners[e.SessionId]; {
		case ok && o.host != q.HostId:
			return RefusalError(pb.RefusalCode_REFUSAL_CODE_PERMISSION_DENIED, "session host mismatch")
		case !ok || o.incarnation != e.Incarnation:
			out.FencedSessionIds = append(out.FencedSessionIds, e.SessionId)
		default:
			if e.WorkerSeq > 0 {
				if e.WorkerSeq <= o.maxWorkerSeq {
					continue
				}
				o.maxWorkerSeq = e.WorkerSeq
				h.owners[e.SessionId] = o
			}
			e.Seq, e.WorkerSeq = 0, 0
			h.broadcast(&update{Update: &pb.SubscribeEventsResponse_Event{Event: e}})
		}
	}
	return nil
}

func resultError(q *pb.ReportCommandResultRequest) error {
	if q.ErrorCode == 0 && q.ErrorMessage == "" {
		return nil
	}
	return RefusalError(cmp.Or(q.ErrorCode, pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR), cmp.Or(q.ErrorMessage, q.ErrorCode.String()))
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

// IsProvenRefusal distinguishes a pre-consumption refusal from a lost receipt.
func IsProvenRefusal(err error) bool {
	ce, ok := errors.AsType[*connect.Error](err)
	if !ok {
		return false
	}
	for _, d := range ce.Details() {
		v, _ := d.Value()
		if detail, ok := v.(*pb.RefusalDetail); ok {
			return isProvenRefusalCode(detail.Code)
		}
	}
	return false
}

func (h *Hub) ReportCommandResult(ctx context.Context, req *connect.Request[pb.ReportCommandResultRequest]) (*connect.Response[pb.ReportCommandResultResponse], error) {
	q := req.Msg
	kind, key, _ := strings.Cut(q.CommandId, ":")
	msg := cmp.Or(q.ErrorMessage, q.ErrorCode.String())
	var err error
	switch kind {
	case "start", "stop":
		id, _, _ := strings.Cut(key, ":")
		err = h.write(ctx, func(c *change) error {
			if err := c.node(q.HostId).authenticate(q.WorkerBootId); err != nil {
				return err
			}
			s, err := c.GetSession(id)
			if err == store.ErrNotFound {
				return nil
			}
			if err != nil {
				return err
			}
			if s.HostId != q.HostId {
				return RefusalError(pb.RefusalCode_REFUSAL_CODE_PERMISSION_DENIED, "session host mismatch")
			}
			if kind == "start" && q.ErrorCode != 0 && s.Phase == pb.SessionPhase_SESSION_PHASE_STARTING && q.CommandId == startID(id, s.Incarnation) {
				return c.finish(s, exitEvent(id, false, msg))
			}
			if kind == "stop" && s.Phase == pb.SessionPhase_SESSION_PHASE_CLOSING && q.CommandId == stopID(id, s.Incarnation) {
				if q.ErrorCode == 0 {
					msg = "stopped"
				}
				return c.finish(s, exitEvent(id, q.ErrorCode == 0, msg))
			}
			return nil
		})
	case "input":
		err = h.write(ctx, func(c *change) error {
			n := c.node(q.HostId)
			if err := n.authenticate(q.WorkerBootId); err != nil {
				return err
			}
			if q.ErrorCode == 0 {
				return nil
			}
			var id, hostID string
			var sameInc bool
			var err error
			if isProvenRefusalCode(q.ErrorCode) {
				id, hostID, sameInc, err = c.RefuseInputByWorker(key, msg)
			} else {
				id, hostID, err = c.DemoteInputDispatched(key, msg)
			}
			if err != nil || id == "" {
				return err
			}
			if hostID != q.HostId {
				return RefusalError(pb.RefusalCode_REFUSAL_CODE_PERMISSION_DENIED, "session host mismatch")
			}
			c.dirty[id] = struct{}{}
			if sameInc {
				return c.tryDrain(id, n)
			}
			return nil
		})
	default:
		h.mu.Lock()
		defer h.mu.Unlock()
		if err := h.hosts[q.HostId].authenticate(q.WorkerBootId); err != nil {
			return nil, err
		}
		if w := h.waiters[q.CommandId]; w != nil {
			if w.node.id != q.HostId || w.node.boot != q.WorkerBootId {
				return nil, RefusalError(pb.RefusalCode_REFUSAL_CODE_PERMISSION_DENIED, "command host mismatch")
			}
			delete(h.waiters, q.CommandId)
			w.result <- q
		}
	}
	return connect.NewResponse(&pb.ReportCommandResultResponse{}), mapped(err)
}

func (h *Hub) sendAndWait(ctx context.Context, id string, cmd *pb.WorkerCommand, jarvis bool) (*pb.ReportCommandResultRequest, error) {
	s, err := h.st.Read(ctx).GetSession(id)
	if err == nil && cmd.GetReadDiff() == nil {
		if err := checkOwner(s, jarvis); err != nil {
			return nil, err
		}
		s, err = store.OpenOnly(s, nil)
	}
	if err != nil {
		return nil, mapped(err)
	}
	if cancel := cmd.GetCancelTurn(); cancel != nil {
		if s.Phase == pb.SessionPhase_SESSION_PHASE_STARTING {
			return nil, RefusalError(pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "session is starting")
		}
		cancel.TurnId = cmp.Or(cancel.TurnId, s.ActiveTurnId)
		if cancel.TurnId == "" {
			return nil, RefusalError(pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "no active turn")
		}
	}
	answer, diff := cmd.GetAnswerInteraction(), cmd.GetReadDiff()
	var orig *pb.Interaction
	if answer != nil {
		orig = pending(s, answer.ProviderRequestId)
		ctx = context.WithoutCancel(ctx)
	}
	h.mu.Lock()
	n, o := h.hosts[s.HostId], h.owners[id]
	switch {
	case !n.online():
		err = RefusalError(pb.RefusalCode_REFUSAL_CODE_HOST_OFFLINE, s.HostId)
	case diff != nil:
		diff.Cwd = cmp.Or(s.WorktreePath, s.Cwd)
	case o.host != s.HostId || o.incarnation != s.Incarnation:
		err = RefusalError(pb.RefusalCode_REFUSAL_CODE_SESSION_CLOSING, id)
	case answer != nil && orig == nil:
		err = RefusalError(pb.RefusalCode_REFUSAL_CODE_INTERACTION_NOT_PENDING, "interaction resolved")
	}
	if err != nil {
		h.mu.Unlock()
		return nil, err
	}
	w := h.enqueue(n, cmd)
	h.mu.Unlock()
	res, err := h.wait(ctx, w, 12*time.Second)
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		return nil, RefusalError(pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR, "worker command timed out")
	}
	if answer != nil && (err == nil || res.GetErrorCode() == pb.RefusalCode_REFUSAL_CODE_INTERACTION_NOT_PENDING) {
		if cleanup := h.writeSession(ctx, id, func(c *change, current *pb.Session) error {
			if current.Incarnation != s.Incarnation {
				return store.ErrSessionEnded
			}
			return c.settleAnswer(current, answer, orig, res)
		}); cleanup != nil {
			return res, mapped(cleanup)
		}
	}
	return res, err
}

// Register the waiter and enqueue under the same lock, in stream order.
func (h *Hub) enqueue(n *host, cmd *pb.WorkerCommand) *receipt {
	if cmd.CommandId == "" {
		cmd.CommandId = uuid.NewString()
	}
	w := &receipt{key: cmd.CommandId, node: n, result: make(chan *pb.ReportCommandResultRequest, 1)}
	h.waiters[w.key] = w
	n.push(cmd)
	return w
}

func (h *Hub) wait(ctx context.Context, w *receipt, timeout time.Duration) (*pb.ReportCommandResultRequest, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var err error
	select {
	case res := <-w.result:
		return res, resultError(res)
	case <-w.node.ctx.Done():
		err = RefusalError(pb.RefusalCode_REFUSAL_CODE_HOST_OFFLINE, w.node.id)
	case <-ctx.Done():
		err = ctx.Err()
	}
	// ReportCommandResult removes the waiter and buffers its receipt under this lock.
	h.mu.Lock()
	defer h.mu.Unlock()
	defer delete(h.waiters, w.key)
	select {
	case res := <-w.result:
		return res, resultError(res)
	default:
		return nil, err
	}
}

func canonicalInputID(raw string) (string, error) {
	u, err := uuid.Parse(raw)
	if err != nil {
		return "", RefusalError(pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "expected input UUID")
	}
	return u.String(), nil
}

func prompt(q *pb.SendMessageRequest) (*pb.MessageEvent, error) {
	const invalid = pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT
	id, err := canonicalInputID(q.InputId)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(q.Text) == "" && len(q.Attachments) == 0 {
		return nil, RefusalError(invalid, "empty prompt")
	}
	if len(q.Model) > 256 || len(q.GetEffort()) > 64 {
		return nil, RefusalError(invalid, "model or effort too long")
	}
	m := &pb.MessageEvent{Role: pb.MessageRole_MESSAGE_ROLE_USER, InputId: id, Text: q.Text}
	total := 0
	for _, f := range q.Attachments {
		if f == nil || len(q.Attachments) > 8 || len(f.Data) > 12<<20-total {
			return nil, RefusalError(invalid, "invalid attachments")
		}
		total += len(f.Data)
		m.Attachments = append(m.Attachments, &pb.AttachmentMeta{
			Filename: f.Filename, MimeType: f.MimeType, SizeBytes: int64(len(f.Data)), Sha256: fmt.Sprintf("%x", sha256.Sum256(f.Data)),
		})
	}
	if proto.Size(m)+total+64<<10 > 16<<20 {
		return nil, RefusalError(invalid, "input too large")
	}
	return m, nil
}

func (h *Hub) StartSession(ctx context.Context, req *connect.Request[pb.StartSessionRequest]) (*connect.Response[pb.StartSessionResponse], error) {
	req.Msg.ClientLaunchKey = ""
	return h.startSession(ctx, req.Msg)
}

func (h *Hub) startSession(ctx context.Context, q *pb.StartSessionRequest) (*connect.Response[pb.StartSessionResponse], error) {
	if q.ManualTitle != sanitizeTitle(q.ManualTitle) {
		return nil, RefusalError(pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "invalid title")
	}
	input := &pb.SendMessageRequest{SessionId: uuid.Must(uuid.NewV7()).String(), InputId: q.InputId, Text: q.InitialPrompt, Attachments: q.Attachments, Model: q.Model}
	if q.Effort != "" {
		input.Effort = &q.Effort
	}
	out, err := h.submit(ctx, input, q, q.ClientLaunchKey != "")
	return connect.NewResponse(out), err
}

func (h *Hub) SendMessage(ctx context.Context, req *connect.Request[pb.SendMessageRequest]) (*connect.Response[pb.SendMessageResponse], error) {
	return h.sendMessage(ctx, req.Msg, false)
}

func (h *Hub) sendMessage(ctx context.Context, q *pb.SendMessageRequest, jarvis bool) (*connect.Response[pb.SendMessageResponse], error) {
	if q.Dispatch == nil {
		return nil, RefusalError(pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "select steer or queue")
	}
	out, err := h.submit(ctx, q, nil, jarvis)
	return connect.NewResponse(&pb.SendMessageResponse{State: out.GetInputState()}), err
}

func (c *change) startRun(n *host, s *pb.Session, create *pb.StartSessionRequest) error {
	c.mu.Lock()
	profiles := n.info.Profiles
	c.mu.Unlock()
	var provider pb.Provider
	for _, p := range profiles {
		if p.GetKey() == s.ProfileKey && p.GetUnavailableReason() == "" {
			provider = p.GetProvider()
			break
		}
	}
	if provider == 0 || (create == nil && provider != s.Provider) {
		return RefusalError(pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "profile unavailable")
	}
	run := &pb.StartRunCommand{SessionId: s.SessionId, Incarnation: s.Incarnation, ProfileKey: s.ProfileKey, Cwd: cmp.Or(s.WorktreePath, s.Cwd),
		CreateWorktree: create.GetCreateWorktree(), Model: s.Model, Effort: s.Effort,
	}
	var err error
	if create != nil {
		title := sanitizeTitle(cmp.Or(strings.Join(strings.Fields(create.InitialPrompt), " "), filepath.Base(s.Cwd)))
		err = c.CreateSession(s.SessionId, s.Cwd, create, provider, title)
	} else {
		c.expandAncestors = true
		var hasHistory bool
		run.BaseWorkerSeq, hasHistory, err = c.ReopenSession(s)
		if hasHistory {
			run.ResumeNativeId = s.NativeId
		}
	}
	if err != nil {
		return err
	}
	c.dirty[s.SessionId] = struct{}{}
	c.onCommit(func() {
		n.push(&pb.WorkerCommand{CommandId: startID(s.SessionId, s.Incarnation), Kind: &pb.WorkerCommand_StartRun{StartRun: run}})
	})
	return nil
}

func resolveHostCWD(raw, home string) (string, error) {
	const invalid = pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT
	if raw == "~" || strings.HasPrefix(raw, "~/") {
		if !strings.HasPrefix(home, "/") {
			return "", RefusalError(invalid, "host home directory unavailable")
		}
		base := strings.TrimRight(home, "/")
		rest := strings.TrimPrefix(strings.TrimPrefix(raw, "~"), "/")
		if rest == "" {
			return cmp.Or(base, "/"), nil
		}
		return base + "/" + rest, nil
	}
	if !strings.HasPrefix(raw, "/") {
		return "", RefusalError(invalid, "cwd must be an absolute path or start with ~/")
	}
	return raw, nil
}

func hasInput(s *pb.Session, state pb.InputState) bool {
	return slices.ContainsFunc(s.PendingInputs, func(p *pb.PendingInput) bool { return p.State == state })
}

func (c *change) dispatchNow(s *pb.Session, q *pb.SendMessageRequest) (bool, error) {
	const invalid = pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT
	_, queue := q.Dispatch.(*pb.SendMessageRequest_Queue)
	target := q.GetSteerTurnId()
	switch s.Phase {
	case pb.SessionPhase_SESSION_PHASE_CLOSING:
		return false, store.ErrSessionClosed
	case pb.SessionPhase_SESSION_PHASE_ENDED, pb.SessionPhase_SESSION_PHASE_FAILED:
		if hasInput(s, pb.InputState_INPUT_STATE_QUEUED) {
			return false, RefusalError(invalid, "session has parked queued inputs; drain or withdraw first")
		}
		if s.NativeId == "" {
			return false, RefusalError(pb.RefusalCode_REFUSAL_CODE_SESSION_ENDED, "session failed before starting")
		}
		if queue || target != "" {
			return false, store.ErrSessionEnded
		}
		return false, nil
	}
	if queue {
		return false, nil
	}
	if s.Phase == pb.SessionPhase_SESSION_PHASE_AWAITING_INTERACTION {
		return false, RefusalError(invalid, "answer pending interaction or queue")
	}
	if hasInput(s, pb.InputState_INPUT_STATE_DISPATCHED) {
		return false, RefusalError(invalid, "input already dispatched")
	}
	if s.Phase == pb.SessionPhase_SESSION_PHASE_WORKING {
		if target != s.ActiveTurnId || cmp.Or(q.Model, s.Model) != s.Model || q.Effort != nil && *q.Effort != s.Effort {
			return false, RefusalError(invalid, "steer requires the active turn and unchanged settings")
		}
	} else if target != "" {
		last, err := c.PromotableTurn(s.SessionId, s.Incarnation)
		if err != nil {
			return false, err
		}
		if target != last {
			return false, RefusalError(invalid, "turn is no longer steerable")
		}
	}
	return true, nil
}

func (h *Hub) submit(ctx context.Context, q *pb.SendMessageRequest, create *pb.StartSessionRequest, jarvis bool) (*pb.StartSessionResponse, error) {
	var m *pb.MessageEvent
	if create != nil && q.Text == "" && len(q.Attachments) == 0 {
		if q.InputId != "" {
			return nil, RefusalError(pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "promptless start cannot have an input id")
		}
	} else {
		var err error
		m, err = prompt(q)
		if err != nil {
			return nil, err
		}
	}
	id := q.SessionId
	out := new(pb.StartSessionResponse)
	err := h.write(ctx, func(c *change) error {
		if key := create.GetClientLaunchKey(); key != "" {
			existing, err := c.SessionByLaunchKey(key)
			if err != store.ErrNotFound {
				out.Session = existing
				if err == nil && m != nil {
					out.InputState, err = c.InputState(existing.SessionId, m.InputId)
				}
				return err
			}
		}
		s := &pb.Session{SessionId: id, HostId: create.GetHostId(), ProfileKey: create.GetProfileKey(), Model: create.GetModel(), Effort: create.GetEffort()}
		if create == nil {
			var err error
			s, err = c.GetSession(id)
			if err != nil {
				return err
			}
			if err := checkOwner(s, jarvis); err != nil {
				return err
			}
			if s.Phase == pb.SessionPhase_SESSION_PHASE_STARTING {
				return RefusalError(pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "session is starting")
			}
		}
		n := h.node(s.HostId)
		if !n.online() {
			return RefusalError(pb.RefusalCode_REFUSAL_CODE_HOST_OFFLINE, s.HostId)
		}
		now := false
		var err error
		if create != nil {
			s.Cwd, err = resolveHostCWD(create.Cwd, n.homeDir)
		} else {
			now, err = c.dispatchNow(s, q)
		}
		if err != nil {
			return err
		}
		if create != nil || s.Phase >= pb.SessionPhase_SESSION_PHASE_ENDED {
			if err := c.startRun(n, s, create); err != nil {
				return err
			}
		}
		if m != nil {
			c.dirty[id] = struct{}{}
			if now {
				if err := c.AdmitDispatched(id, m.InputId, m.Text, m.Attachments, q.Attachments, q.Model, q.Effort, s.Incarnation); err != nil {
					return err
				}
				c.sendInput(n, m.InputId, &pb.SendInputCommand{SessionId: id, Text: q.Text, Attachments: q.Attachments, Model: q.Model, Effort: q.Effort, ExpectedTurnId: q.GetSteerTurnId()})
				out.InputState = pb.InputState_INPUT_STATE_DISPATCHED
			} else {
				if err := c.AdmitQueued(id, m.InputId, m.Text, m.Attachments, q.Attachments, q.Model, q.Effort); err != nil {
					return err
				}
				out.InputState = pb.InputState_INPUT_STATE_QUEUED
				if _, queue := q.Dispatch.(*pb.SendMessageRequest_Queue); queue {
					if err := c.tryDrain(id, n); err != nil {
						return err
					}
					out.InputState, err = c.InputState(id, m.InputId)
					if err != nil {
						return err
					}
				}
			}
		}
		if create != nil {
			out.Session, err = c.GetSession(id)
		} else {
			_, err = c.AckSession(id, false, s.AttentionSeq)
		}
		return err
	})
	return out, mapped(err)
}

func (c *change) sendInput(n *host, inputID string, input *pb.SendInputCommand) {
	c.onCommit(func() {
		n.push(&pb.WorkerCommand{CommandId: "input:" + inputID, Kind: &pb.WorkerCommand_SendInput{SendInput: input}})
	})
}

func (c *change) claim(n *host, s *pb.Session) error {
	id, p, err := c.ClaimNextQueued(s.SessionId, s.Incarnation)
	if err != nil || p == nil {
		return err
	}
	c.dirty[s.SessionId] = struct{}{}
	c.sendInput(n, id, &pb.SendInputCommand{SessionId: s.SessionId, Text: p.Text, Attachments: p.Attachments, Model: p.Model, Effort: p.Effort})
	return nil
}

func (c *change) tryDrain(id string, n *host) error {
	s, err := c.GetSession(id)
	if err != nil || !n.online() || s.Phase != pb.SessionPhase_SESSION_PHASE_IDLE ||
		!hasInput(s, pb.InputState_INPUT_STATE_QUEUED) || hasInput(s, pb.InputState_INPUT_STATE_DISPATCHED) {
		return err
	}
	if unknown, err := c.HasUnresolvedUnknown(id, s.Incarnation); err != nil || unknown {
		return err
	}
	if parked, err := c.QueueParked(id, s.Incarnation); err != nil || parked {
		return err
	}
	return c.claim(n, s)
}

func (h *Hub) WithdrawInput(ctx context.Context, req *connect.Request[pb.WithdrawInputRequest]) (*connect.Response[pb.WithdrawInputResponse], error) {
	return h.withdrawInput(ctx, req.Msg, false)
}

func (h *Hub) withdrawInput(ctx context.Context, q *pb.WithdrawInputRequest, jarvis bool) (*connect.Response[pb.WithdrawInputResponse], error) {
	inputID, err := canonicalInputID(q.InputId)
	if err != nil {
		return nil, err
	}
	out := new(pb.WithdrawInputResponse)
	err = h.write(ctx, func(c *change) error {
		sid, p, err := c.Tx.WithdrawInput(inputID, jarvis)
		if err != nil {
			return err
		}
		c.dirty[sid] = struct{}{}
		out.Payload = p
		return nil
	})
	return connect.NewResponse(out), mapped(err)
}

func (h *Hub) DismissInput(ctx context.Context, req *connect.Request[pb.DismissInputRequest]) (*connect.Response[pb.DismissInputResponse], error) {
	id, err := canonicalInputID(req.Msg.InputId)
	if err != nil {
		return nil, err
	}
	err = h.write(ctx, func(c *change) error {
		sid, err := c.Tx.DismissInput(id)
		if err == nil {
			c.dirty[sid] = struct{}{}
		}
		return err
	})
	return connect.NewResponse(&pb.DismissInputResponse{}), mapped(err)
}

func (h *Hub) DrainQueue(ctx context.Context, req *connect.Request[pb.DrainQueueRequest]) (*connect.Response[pb.DrainQueueResponse], error) {
	return h.drainQueue(ctx, req.Msg, false)
}

func (h *Hub) drainQueue(ctx context.Context, q *pb.DrainQueueRequest, jarvis bool) (*connect.Response[pb.DrainQueueResponse], error) {
	out := new(pb.DrainQueueResponse)
	err := h.writeOwned(ctx, q.SessionId, jarvis, func(c *change, s *pb.Session) error {
		n := c.node(s.HostId)
		if !n.online() {
			return RefusalError(pb.RefusalCode_REFUSAL_CODE_HOST_OFFLINE, s.HostId)
		}
		if s.Phase == pb.SessionPhase_SESSION_PHASE_CLOSING {
			return store.ErrSessionClosed
		}
		for _, p := range s.PendingInputs {
			if p.State == pb.InputState_INPUT_STATE_QUEUED {
				out.InputId = p.InputId
				break
			}
		}
		if out.InputId == "" {
			return RefusalError(pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "queue is empty")
		}
		switch s.Phase {
		case pb.SessionPhase_SESSION_PHASE_ENDED, pb.SessionPhase_SESSION_PHASE_FAILED:
			if s.NativeId == "" {
				return store.ErrSessionEnded
			}
			if err := c.startRun(n, s, nil); err != nil {
				return err
			}
			out.State = pb.InputState_INPUT_STATE_QUEUED
		case pb.SessionPhase_SESSION_PHASE_IDLE:
			if hasInput(s, pb.InputState_INPUT_STATE_DISPATCHED) {
				return store.ErrInvalidState
			}
			if err := c.claim(n, s); err != nil {
				return err
			}
			out.State = pb.InputState_INPUT_STATE_DISPATCHED
		default:
			return store.ErrInvalidState
		}
		_, err := c.AckSession(s.SessionId, false, s.AttentionSeq)
		return err
	})
	return connect.NewResponse(out), mapped(err)
}

func (h *Hub) GetInput(ctx context.Context, req *connect.Request[pb.GetInputRequest]) (*connect.Response[pb.GetInputResponse], error) {
	return h.getInput(ctx, req.Msg, false)
}

func (h *Hub) getInput(ctx context.Context, q *pb.GetInputRequest, jarvis bool) (*connect.Response[pb.GetInputResponse], error) {
	inputID := q.InputId
	if inputID != "" {
		var err error
		inputID, err = canonicalInputID(inputID)
		if err != nil {
			return nil, err
		}
	}
	out, err := h.st.Read(ctx).GetInput(q.SessionId, inputID, q.IncludePayload, jarvis)
	return connect.NewResponse(out), mapped(err)
}

func pending(s *pb.Session, id string) *pb.Interaction {
	for _, i := range s.PendingInteractions {
		if i.ProviderRequestId == id {
			return i
		}
	}
	return nil
}
func disposition(provider pb.Provider, i *pb.Interaction, a *pb.InteractionAnswer) pb.InteractionDisposition {
	switch {
	case a.GetCancel() || (provider == pb.Provider_PROVIDER_CODEX && a.GetPermissionOptionId() == "cancel"):
		return pb.InteractionDisposition_INTERACTION_DISPOSITION_CANCELLED
	case a.GetQuestionAnswers() != nil:
		return pb.InteractionDisposition_INTERACTION_DISPOSITION_ANSWERED
	case a.GetApprovePlan():
		return pb.InteractionDisposition_INTERACTION_DISPOSITION_ACCEPTED
	}
	for _, o := range i.GetPermission().GetOptions() {
		if o.OptionId == a.GetPermissionOptionId() && (o.OptionKind == pb.PermissionOptionKind_PERMISSION_OPTION_KIND_ALLOW_ONCE || o.OptionKind == pb.PermissionOptionKind_PERMISSION_OPTION_KIND_ALLOW_ALWAYS) {
			return pb.InteractionDisposition_INTERACTION_DISPOSITION_ACCEPTED
		}
	}
	return pb.InteractionDisposition_INTERACTION_DISPOSITION_DECLINED
}
func (h *Hub) AnswerInteraction(ctx context.Context, req *connect.Request[pb.AnswerInteractionRequest]) (*connect.Response[pb.AnswerInteractionResponse], error) {
	q := req.Msg
	if q.Answer.GetKind() == nil {
		return nil, RefusalError(pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "missing answer")
	}
	key := [2]string{q.SessionId, q.ProviderRequestId}
	if _, busy := h.answers.LoadOrStore(key, struct{}{}); busy {
		return nil, RefusalError(pb.RefusalCode_REFUSAL_CODE_INTERACTION_NOT_PENDING, "answer in progress")
	}
	defer h.answers.Delete(key)
	cmd := &pb.WorkerCommand{Kind: &pb.WorkerCommand_AnswerInteraction{AnswerInteraction: &pb.AnswerInteractionCommand{SessionId: q.SessionId, ProviderRequestId: q.ProviderRequestId, Answer: q.Answer}}}
	_, err := h.sendAndWait(ctx, q.SessionId, cmd, false)
	return connect.NewResponse(&pb.AnswerInteractionResponse{}), err
}

func (c *change) settleAnswer(s *pb.Session, q *pb.AnswerInteractionCommand, orig *pb.Interaction, res *pb.ReportCommandResultRequest) error {
	if s.Phase >= pb.SessionPhase_SESSION_PHASE_CLOSING {
		return cmp.Or[error](resultError(res), RefusalError(pb.RefusalCode_REFUSAL_CODE_INTERACTION_NOT_PENDING, "interaction resolved"))
	}
	if res.ErrorCode != 0 {
		// Commit stale cleanup. sendAndWait returns the worker's refusal.
		if pending(s, q.ProviderRequestId) == nil {
			return nil
		}
		c.dirty[q.SessionId] = struct{}{}
		if err := c.DeleteInteraction(q.SessionId, q.ProviderRequestId); err != nil {
			return err
		}
	} else {
		turnID, err := c.OpeningTurn(s.SessionId, s.Incarnation, q.ProviderRequestId)
		if err != nil {
			return err
		}
		v := &pb.InteractionResolvedEvent{ProviderRequestId: q.ProviderRequestId, Disposition: disposition(s.Provider, orig, q.Answer)}
		if _, err := c.appendEvent(s, &pb.SessionEvent{SessionId: q.SessionId, Incarnation: s.Incarnation, TurnId: turnID, TsUnixMs: time.Now().UnixMilli(), Payload: &pb.SessionEvent_InteractionResolved{InteractionResolved: v}}); err != nil {
			return err
		}
	}
	return c.tryDrain(s.SessionId, c.node(s.HostId))
}

func (h *Hub) RenameSession(ctx context.Context, req *connect.Request[pb.RenameSessionRequest]) (*connect.Response[pb.RenameSessionResponse], error) {
	q := req.Msg
	if q.ManualTitle != sanitizeTitle(q.ManualTitle) {
		return nil, RefusalError(pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "invalid title")
	}
	out := new(pb.RenameSessionResponse)
	err := h.writeOwned(ctx, q.SessionId, false, func(c *change, _ *pb.Session) error {
		s, err := c.SetManualTitle(q.SessionId, q.ManualTitle)
		if err != nil {
			return err
		}
		out.Title = s.Title
		_, err = c.appendEvent(s, &pb.SessionEvent{SessionId: q.SessionId, Incarnation: s.Incarnation, TsUnixMs: time.Now().UnixMilli(), Payload: &pb.SessionEvent_TitleUpdated{TitleUpdated: &pb.TitleUpdatedEvent{Title: s.Title}}})
		return err
	})
	return connect.NewResponse(out), mapped(err)
}

func (h *Hub) CancelTurn(ctx context.Context, req *connect.Request[pb.CancelTurnRequest]) (*connect.Response[pb.CancelTurnResponse], error) {
	return h.cancelTurn(ctx, req.Msg, false)
}

func (h *Hub) cancelTurn(ctx context.Context, q *pb.CancelTurnRequest, jarvis bool) (*connect.Response[pb.CancelTurnResponse], error) {
	if q.StartingIncarnation != nil {
		err := h.writeOwned(ctx, q.SessionId, jarvis, func(c *change, s *pb.Session) error {
			if q.TurnId != "" || s.Phase != pb.SessionPhase_SESSION_PHASE_STARTING || s.Incarnation != *q.StartingIncarnation {
				return store.ErrInvalidState
			}
			n := c.node(s.HostId)
			if !n.online() && s.NativeId != "" {
				return RefusalError(pb.RefusalCode_REFUSAL_CODE_HOST_OFFLINE, s.HostId)
			}
			if err := c.CloseStarting(s.SessionId); err != nil {
				return err
			}
			return c.stop(s, n)
		})
		return connect.NewResponse(&pb.CancelTurnResponse{}), mapped(err)
	}
	cmd := &pb.WorkerCommand{Kind: &pb.WorkerCommand_CancelTurn{CancelTurn: &pb.CancelTurnCommand{SessionId: q.SessionId, TurnId: q.TurnId}}}
	_, err := h.sendAndWait(ctx, q.SessionId, cmd, jarvis)
	return connect.NewResponse(&pb.CancelTurnResponse{}), err
}

func (c *change) stop(s *pb.Session, n *host) error {
	if !n.online() && s.NativeId == "" {
		return c.finish(s, exitEvent(s.SessionId, true, "stopped"))
	}
	c.dirty[s.SessionId] = struct{}{}
	c.onCommit(func() { n.stop(s.SessionId, s.Incarnation) })
	return nil
}

func (h *Hub) CloseSession(ctx context.Context, req *connect.Request[pb.CloseSessionRequest]) (*connect.Response[pb.CloseSessionResponse], error) {
	return h.closeSession(ctx, req.Msg, false)
}

func (h *Hub) closeSession(ctx context.Context, q *pb.CloseSessionRequest, jarvis bool) (*connect.Response[pb.CloseSessionResponse], error) {
	if q.ClearDescendantInputs && !q.IncludeChildren {
		return nil, RefusalError(pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "clearing inputs requires children")
	}
	out := new(pb.CloseSessionResponse)
	err := h.writeOwned(ctx, q.SessionId, jarvis, func(c *change, s *pb.Session) error {
		var err error
		if q.IncludeChildren || s.Phase < pb.SessionPhase_SESSION_PHASE_ENDED {
			out.ClosingSessionIds, err = c.FenceSubtreeClosing(q.SessionId, q.IncludeChildren)
			if err != nil {
				return err
			}
		}
		acked, err := c.AckSession(q.SessionId, q.IncludeChildren, q.AckThroughSeq)
		if err != nil {
			return err
		}
		for _, aid := range acked {
			c.dirty[aid] = struct{}{}
		}
		if q.ClearDescendantInputs {
			ids, err := c.ClearDescendantInputs(q.SessionId)
			if err != nil {
				return err
			}
			for _, id := range ids {
				c.dirty[id] = struct{}{}
			}
		}
		for _, id := range out.ClosingSessionIds {
			s, err := c.GetSession(id)
			if err != nil {
				return err
			}
			if err := c.stop(s, c.node(s.HostId)); err != nil {
				return err
			}
		}
		slices.Sort(out.ClosingSessionIds)
		return nil
	})
	return connect.NewResponse(out), mapped(err)
}

func (h *Hub) GetDiff(ctx context.Context, req *connect.Request[pb.GetDiffRequest]) (*connect.Response[pb.GetDiffResponse], error) {
	cmd := &pb.WorkerCommand{Kind: &pb.WorkerCommand_ReadDiff{ReadDiff: &pb.ReadDiffCommand{Path: req.Msg.Path, FilesOnly: req.Msg.FilesOnly}}}
	res, err := h.sendAndWait(ctx, req.Msg.SessionId, cmd, false)
	return connect.NewResponse(&pb.GetDiffResponse{Diff: res.GetDiff()}), err
}

type accountID struct {
	Provider pb.Provider
	Key      string
}

func resets(r *pb.UsageReading) [3]int64 {
	return [3]int64{r.GetWeek().GetResetsAtUnixMs(), r.GetFiveHour().GetResetsAtUnixMs(), r.GetFable().GetResetsAtUnixMs()}
}

func hasExpiredWindow(r *pb.UsageReading, nowMs int64) bool {
	for _, at := range resets(r) {
		if at > 0 && at <= nowMs {
			return true
		}
	}
	return false
}

// A poll already in flight can cross an upcoming reset and return the old
// deadline. Preserve its one earned wake before replacing the observation.
func crossedUnservicedReset(prev, next *pb.UsageReading, resetFloor int64) bool {
	after := resets(next)
	for i, at := range resets(prev) {
		if at > max(prev.GetReadAtUnixMs(), resetFloor) && after[i] == at && at <= next.ReadAtUnixMs {
			return true
		}
	}
	return false
}

// Only deadlines in the future when observed earn a wake.
func nextReset(r *pb.UsageReading, floor int64) int64 {
	var first int64
	for _, at := range resets(r) {
		if at > max(floor, r.GetReadAtUnixMs()) && (first == 0 || at < first) {
			first = at
		}
	}
	return first
}

// Called under h.mu. The channel only wakes the scheduler. The map holds the work.
func (h *Hub) wakeQuota(id accountID) {
	h.dirtyQuota[id] = true
	select {
	case h.pollWake <- struct{}{}:
	default:
	}
}

func (h *Hub) RunQuota(ctx context.Context) {
	const interval, cooldown, resetSlack = 5 * time.Minute, 10 * time.Second, 2 * time.Second
	now := time.Now()
	sweep, lastResetFloor := now.Add(interval), now.UnixMilli()
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		nextAt := sweep
		h.mu.Lock()
		for _, a := range h.usage.Accounts {
			if at := nextReset(a.Reading, lastResetFloor); at != 0 {
				wakeAt := time.UnixMilli(at).Add(resetSlack)
				if wakeAt.Before(nextAt) {
					nextAt = wakeAt
				}
			}
		}
		h.mu.Unlock()
		timer.Reset(time.Until(nextAt))
		select {
		case <-ctx.Done():
			return
		case <-h.pollWake:
		case <-timer.C:
		}
		now := time.Now()
		all := !now.Before(sweep)
		if all {
			sweep = now.Add(interval)
		}
		through := max(lastResetFloor, now.UnixMilli()-resetSlack.Milliseconds())
		polled := h.pollQuota(ctx, all, lastResetFloor, through)
		lastResetFloor = through
		if !polled {
			continue
		}
		// Leave wakes buffered while the provider cools down.
		timer.Reset(cooldown)
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
	}
}

type quotaPoll struct {
	candidates []*host
	reading    *pb.UsageReading
	transient  bool
}

func (h *Hub) pollQuota(ctx context.Context, all bool, resetAfter, resetThrough int64) bool {
	pollCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	h.mu.Lock()
	select {
	case <-h.pollWake:
	default:
	}
	if !all {
		for _, a := range h.usage.Accounts {
			if at := nextReset(a.Reading, resetAfter); at != 0 && at <= resetThrough {
				h.dirtyQuota[accountID{a.Provider, a.ProfileKey}] = true
			}
		}
	}
	polls := map[accountID]*quotaPoll{}
	hosts := slices.Sorted(maps.Keys(h.hosts))
	for _, withModels := range []bool{true, false} {
		for _, name := range hosts {
			n := h.hosts[name]
			if !n.online() {
				continue
			}
			for _, p := range n.info.Profiles {
				id := accountID{p.Provider, p.Key}
				if (len(p.Models) > 0) != withModels || p.UnavailableReason != "" || (!all && !h.dirtyQuota[id]) {
					continue
				}
				if polls[id] == nil {
					polls[id] = new(quotaPoll)
				}
				polls[id].candidates = append(polls[id].candidates, n)
			}
		}
	}
	clear(h.dirtyQuota)
	h.mu.Unlock()
	if len(polls) == 0 {
		return false
	}

	var wg sync.WaitGroup
	for id, poll := range polls {
		wg.Go(func() { h.probeQuota(pollCtx, id, poll) })
	}
	wg.Wait()
	polled := false
	for _, poll := range polls {
		if len(poll.candidates) > 0 {
			polled = true
			break
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if ctx.Err() == nil {
		h.publishUsage(polls, resetThrough)
	}
	return polled
}

func (h *Hub) probeQuota(ctx context.Context, id accountID, poll *quotaPoll) {
	// Only dispatched streams count toward unanimity and cooldown.
	candidates := poll.candidates
	poll.candidates = candidates[:0]
	for _, candidate := range candidates {
		h.mu.Lock()
		if ctx.Err() != nil {
			h.mu.Unlock()
			poll.transient = true
			return
		}
		n := h.hosts[candidate.id]
		if !n.online() || n.ctx.Err() != nil || !slices.ContainsFunc(n.info.Profiles, func(p *pb.ProfileInfo) bool {
			return p.Key == id.Key && p.Provider == id.Provider && p.UnavailableReason == ""
		}) {
			h.mu.Unlock()
			continue
		}
		w := h.enqueue(n, &pb.WorkerCommand{Kind: &pb.WorkerCommand_ReadQuotaProfileKey{ReadQuotaProfileKey: id.Key}})
		poll.candidates = append(poll.candidates, n)
		h.mu.Unlock()

		res, err := h.wait(ctx, w, 18*time.Second)
		if reading := res.GetReading(); reading != nil {
			poll.reading = reading
			poll.transient = false
			return
		}
		if err != nil && res.GetErrorCode() != pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED {
			poll.transient = true
		}
	}
	if len(poll.candidates) == 0 {
		poll.transient = true
	}
}

// Called under h.mu. Build fresh account records so old snapshots stay immutable.
// The first catalog owns the label. Only available advertisements retain readings.
func (h *Hub) publishUsage(polls map[accountID]*quotaPoll, resetFloor int64) map[accountID]*pb.UsageAccount {
	prev := map[accountID]*pb.UsageReading{}
	for _, a := range h.usage.Accounts {
		prev[accountID{a.Provider, a.ProfileKey}] = a.Reading
	}
	byID := map[accountID]*pb.UsageAccount{}
	for _, name := range slices.Sorted(maps.Keys(h.hosts)) {
		n := h.hosts[name]
		for _, p := range n.info.Profiles {
			id := accountID{p.Provider, p.Key}
			a := byID[id]
			if a == nil {
				a = &pb.UsageAccount{Provider: p.Provider, ProfileKey: p.Key, Label: cmp.Or(p.Label, p.Key)}
				byID[id] = a
			}
			if p.UnavailableReason != "" {
				continue
			}
			poll := polls[id]
			switch {
			case poll == nil || poll.transient:
				a.Reading = prev[id]
			case poll.reading != nil:
				if crossedUnservicedReset(prev[id], poll.reading, resetFloor) {
					h.wakeQuota(id)
				}
				a.Reading = poll.reading
			case n.online() && !slices.Contains(poll.candidates, n):
				a.Reading = prev[id]
				h.wakeQuota(id)
			}
		}
	}
	next := &pb.GetQuotaResponse{Accounts: slices.SortedFunc(maps.Values(byID), func(a, b *pb.UsageAccount) int {
		return cmp.Or(cmp.Compare(a.Provider, b.Provider), cmp.Compare(a.ProfileKey, b.ProfileKey))
	})}
	if !proto.Equal(h.usage, next) {
		h.usage = next
		h.broadcast(&update{Update: &pb.SubscribeEventsResponse_UsageReplaced{UsageReplaced: next}})
	}
	return byID
}

func (h *Hub) GetQuota(context.Context, *connect.Request[pb.GetQuotaRequest]) (*connect.Response[pb.GetQuotaResponse], error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return connect.NewResponse(h.usage), nil
}
