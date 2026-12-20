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
		store.ErrNotFound: pb.RefusalCode_REFUSAL_CODE_NOT_FOUND, store.ErrConflict: pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT,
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
	waiters    sync.Map // command ID to *receipt
	answers    sync.Map
	owners     map[string]owner
	subs       map[chan *update]*pb.SubscribeEventsRequest
	usage      *pb.GetQuotaResponse
	pollWake   chan struct{}
	dirtyQuota map[accountID]bool
}

func New(st *store.Store) *Hub {
	return &Hub{st: st, hosts: map[string]*host{}, owners: map[string]owner{}, subs: map[chan *update]*pb.SubscribeEventsRequest{},
		pollWake: make(chan struct{}, 1), dirtyQuota: map[accountID]bool{}, usage: &pb.GetQuotaResponse{}}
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

func (h *Hub) writeOwned(ctx context.Context, id string, jarvis bool, fn func(*change) error) error {
	return h.writeSession(ctx, id, func(c *change, s *pb.Session) error {
		if err := checkOwner(s, jarvis); err != nil {
			return err
		}
		return fn(c)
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
func stopID(id string, inc int64) string { return fmt.Sprintf("stop:%s:%d", id, inc) }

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
			if !found || inc != s.Incarnation || s.Phase == pb.SessionPhase_SESSION_PHASE_STARTING {
				err = c.finish(s, exitEvent(sid, false, "worker disconnected"))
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
		defer h.mu.Unlock()
		if h.hosts[id] == n {
			h.publishHost(&host{id: id, boot: n.boot}, n.info.MachineId, n.catalogRevision, n.info.Profiles)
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

func message(s *pb.Session, turn string, m *pb.MessageEvent) *pb.SessionEvent {
	return &pb.SessionEvent{SessionId: s.SessionId, Incarnation: s.Incarnation, TurnId: turn, TsUnixMs: time.Now().UnixMilli(), Payload: &pb.SessionEvent_Message{Message: m}}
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
	return c.FinishSession(s.SessionId, phase, exit.Reason)
}

func (c *change) apply(hostID string, e *pb.SessionEvent) error {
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
	if s.Phase >= pb.SessionPhase_SESSION_PHASE_CLOSING && (s.Phase != pb.SessionPhase_SESSION_PHASE_CLOSING || (e.GetNativeIdBound() == nil && e.GetWorktreeBound() == nil)) {
		return store.ErrInvalidState
	}
	// An accepted resolution can already have been recorded by the answer receipt.
	c.onCommit(func() {
		if o, ok := c.owners[e.SessionId]; ok && o.incarnation == e.Incarnation {
			o.maxWorkerSeq = max(o.maxWorkerSeq, e.WorkerSeq)
			c.owners[e.SessionId] = o
		}
	})
	if v := e.GetInteractionResolved(); v != nil && (pending(s, v.ProviderRequestId) == nil ||
		(v.Disposition != pb.InteractionDisposition_INTERACTION_DISPOSITION_CANCELLED && v.Disposition != pb.InteractionDisposition_INTERACTION_DISPOSITION_EXPIRED)) {
		return nil
	}
	if i := e.GetInteractionOpened(); i != nil && i.SessionId != s.SessionId {
		return RefusalError(pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "interaction session mismatch")
	}
	if v := e.GetTitleUpdated(); v != nil {
		v.Title = sanitizeTitle(v.Title)
	}
	fresh, err := c.appendEvent(s, e)
	if turn := e.GetTurnLifecycle(); fresh && turn != nil && !turn.Started {
		c.onCommit(func() { c.wakeQuota(accountID{s.Provider, s.ProfileKey}) })
	}
	return err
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
	if err := c.node(q.HostId).authenticate(q.WorkerBootId); err != nil {
		return err
	}
	for _, e := range events {
		id, after := e.GetSessionId(), len(c.after)
		_, hadDirty := c.dirty[id]
		fenced, err := c.Savepoint(func() error { return c.apply(q.HostId, e) })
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
func (h *Hub) ReportCommandResult(ctx context.Context, req *connect.Request[pb.ReportCommandResultRequest]) (*connect.Response[pb.ReportCommandResultResponse], error) {
	q := req.Msg
	h.mu.Lock()
	err := h.hosts[q.HostId].authenticate(q.WorkerBootId)
	if v, ok := h.waiters.Load(q.CommandId); err == nil && ok {
		w := v.(*receipt)
		if w.node != h.hosts[q.HostId] {
			err = RefusalError(pb.RefusalCode_REFUSAL_CODE_PERMISSION_DENIED, "command host mismatch")
		} else {
			h.waiters.Delete(q.CommandId)
			w.result <- q
		}
	}
	h.mu.Unlock()
	if key, stop := strings.CutPrefix(q.CommandId, "stop:"); err == nil && stop && resultError(q) == nil {
		id, _, _ := strings.Cut(key, ":")
		err = h.writeSession(ctx, id, func(c *change, s *pb.Session) error {
			if s.HostId == q.HostId && s.Phase == pb.SessionPhase_SESSION_PHASE_CLOSING &&
				q.CommandId == stopID(id, s.Incarnation) && h.node(q.HostId).boot == q.WorkerBootId {
				return c.finish(s, exitEvent(id, true, "stopped"))
			}
			return nil
		})
		if errors.Is(err, store.ErrNotFound) {
			err = nil
		}
	}
	return connect.NewResponse(&pb.ReportCommandResultResponse{}), mapped(err)
}

// Only a receipt from the stream that received the command may settle it.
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
	answer, diff := cmd.GetAnswerInteraction(), cmd.GetReadDiff()
	h.mu.Lock()
	n, o := h.hosts[s.HostId], h.owners[id]
	switch {
	case !n.online():
		err = RefusalError(pb.RefusalCode_REFUSAL_CODE_HOST_OFFLINE, s.HostId)
	case diff != nil:
		diff.Cwd = cmp.Or(s.WorktreePath, s.Cwd)
	case o.host != s.HostId || o.incarnation != s.Incarnation:
		err = RefusalError(pb.RefusalCode_REFUSAL_CODE_SESSION_CLOSING, id)
	case answer != nil && pending(s, answer.ProviderRequestId) == nil:
		err = RefusalError(pb.RefusalCode_REFUSAL_CODE_INTERACTION_NOT_PENDING, "interaction resolved")
	}
	if err != nil {
		h.mu.Unlock()
		return nil, err
	}
	w := h.enqueue(n, cmd)
	h.mu.Unlock()
	res, err := h.wait(ctx, w, 12*time.Second)
	if answer != nil && (err == nil || res.GetErrorCode() == pb.RefusalCode_REFUSAL_CODE_INTERACTION_NOT_PENDING) {
		if cleanup := h.writeSession(context.WithoutCancel(ctx), id, func(c *change, current *pb.Session) error {
			if current.Incarnation != s.Incarnation {
				return store.ErrSessionEnded
			}
			return c.settleAnswer(current, answer, res)
		}); cleanup != nil {
			return res, mapped(cleanup)
		}
	}
	return res, err
}

// Register the waiter and enqueue under the same lock, in stream order.
func (h *Hub) enqueue(n *host, cmd *pb.WorkerCommand) *receipt {
	cmd.CommandId = uuid.NewString()
	w := &receipt{key: cmd.CommandId, node: n, result: make(chan *pb.ReportCommandResultRequest, 1)}
	h.waiters.Store(w.key, w)
	n.push(cmd)
	return w
}

func (h *Hub) wait(ctx context.Context, w *receipt, timeout time.Duration) (*pb.ReportCommandResultRequest, error) {
	defer h.waiters.Delete(w.key)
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
	// A receipt may already be buffered when both cases become ready.
	select {
	case res := <-w.result:
		return res, resultError(res)
	default:
		return nil, err
	}
}

func prompt(text string, files []*pb.AttachmentUpload) (*pb.MessageEvent, error) {
	m := &pb.MessageEvent{Role: pb.MessageRole_MESSAGE_ROLE_USER, Text: text}
	total := 0
	for _, f := range files {
		if f == nil || len(files) > 8 || len(f.Data) > 12<<20-total {
			return nil, RefusalError(pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "invalid attachments")
		}
		total += len(f.Data)
		m.Attachments = append(m.Attachments, &pb.AttachmentMeta{
			Filename: f.Filename, MimeType: f.MimeType, SizeBytes: int64(len(f.Data)), Sha256: fmt.Sprintf("%x", sha256.Sum256(f.Data)),
		})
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
	input := &pb.SendInputCommand{SessionId: uuid.Must(uuid.NewV7()).String(), Text: q.InitialPrompt, Attachments: q.Attachments, Model: q.Model, Effort: &q.Effort}
	out, _, err := h.submit(ctx, input, q)
	return connect.NewResponse(out), err
}

func (h *Hub) SendMessage(ctx context.Context, req *connect.Request[pb.SendMessageRequest]) (*connect.Response[pb.SendMessageResponse], error) {
	q := req.Msg
	input := &pb.SendInputCommand{SessionId: q.SessionId, Text: q.Text, Attachments: q.Attachments, Model: q.Model, Effort: q.Effort}
	out, inc, err := h.submit(ctx, input, nil)
	return connect.NewResponse(&pb.SendMessageResponse{TurnId: out.GetTurnId(), Incarnation: inc}), err
}

func (c *change) startRun(n *host, s *pb.Session, input *pb.SendInputCommand, create *pb.StartSessionRequest) (*pb.StartRunCommand, error) {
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
		return nil, RefusalError(pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "profile unavailable")
	}
	run := &pb.StartRunCommand{SessionId: s.SessionId, Incarnation: s.Incarnation, ProfileKey: s.ProfileKey, Cwd: cmp.Or(s.WorktreePath, s.Cwd),
		CreateWorktree: create.GetCreateWorktree(), ResumeNativeId: s.NativeId, InitialPrompt: input.Text, Attachments: input.Attachments,
	}
	run.Model, run.Effort = cmp.Or(input.Model, s.Model), input.GetEffort()
	if input.Effort == nil && run.Model == s.Model {
		run.Effort = s.Effort
	}
	c.dirty[s.SessionId] = struct{}{}
	if create != nil {
		title := sanitizeTitle(cmp.Or(strings.Join(strings.Fields(input.Text), " "), filepath.Base(s.Cwd)))
		return run, c.CreateSession(s.SessionId, create, provider, title)
	}
	c.expandAncestors = true
	var err error
	run.BaseWorkerSeq, err = c.ReopenSession(s)
	return run, err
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

// Decide between input and startup under the writer lock. A close or reconnect
// can only observe a starting row after its command has a waiter and a stream slot.
func (h *Hub) submit(ctx context.Context, input *pb.SendInputCommand, create *pb.StartSessionRequest) (*pb.StartSessionResponse, int64, error) {
	m, err := prompt(input.Text, input.Attachments)
	if err != nil {
		return nil, 0, err
	}
	id := input.SessionId
	var w *receipt
	var inc, preSendAttention int64
	var existing *pb.Session
	starting := create != nil
	timeout := 12 * time.Second
	err = h.write(ctx, func(c *change) error {
		var s *pb.Session
		if create != nil {
			if create.ClientLaunchKey != "" {
				var err error
				existing, err = c.SessionByLaunchKey(create.ClientLaunchKey)
				if err != store.ErrNotFound {
					return err
				}
			}
			s = &pb.Session{SessionId: id, HostId: create.HostId, ProfileKey: create.ProfileKey}
		} else {
			var err error
			s, err = c.GetSession(id)
			if err != nil {
				return err
			}
			if err := checkOwner(s, false); err != nil {
				return err
			}
			inc = s.Incarnation
			preSendAttention = s.AttentionSeq
			switch s.Phase {
			case pb.SessionPhase_SESSION_PHASE_STARTING:
				return RefusalError(pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "session is starting")
			case pb.SessionPhase_SESSION_PHASE_CLOSING:
				return store.ErrSessionClosed
			case pb.SessionPhase_SESSION_PHASE_ENDED, pb.SessionPhase_SESSION_PHASE_FAILED:
				if strings.TrimSpace(input.Text) == "" && len(input.Attachments) == 0 {
					return RefusalError(pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "empty wake prompt")
				}
				if s.NativeId == "" {
					return RefusalError(pb.RefusalCode_REFUSAL_CODE_SESSION_ENDED, "session failed before starting")
				}
				starting = true
			}
		}
		n := h.node(s.HostId)
		if !n.online() {
			return RefusalError(pb.RefusalCode_REFUSAL_CODE_HOST_OFFLINE, s.HostId)
		}
		if create != nil {
			cwd, err := resolveHostCWD(create.Cwd, n.homeDir)
			if err != nil {
				return err
			}
			create = &pb.StartSessionRequest{
				HostId: create.HostId, ProfileKey: create.ProfileKey, Cwd: cwd, CreateWorktree: create.CreateWorktree,
				Model: create.Model, Effort: create.Effort, ParentId: create.ParentId, ManualTitle: create.ManualTitle, ClientLaunchKey: create.ClientLaunchKey,
			}
			s.Cwd = cwd
		}
		cmd := &pb.WorkerCommand{Kind: &pb.WorkerCommand_SendInput{SendInput: input}}
		if starting {
			run, err := c.startRun(n, s, input, create)
			if err != nil {
				return err
			}
			cmd.Kind = &pb.WorkerCommand_StartRun{StartRun: run}
			timeout = 30 * time.Second
		}
		c.onCommit(func() { w = h.enqueue(n, cmd) })
		return nil
	})
	if err != nil {
		return nil, 0, mapped(err)
	}
	if existing != nil {
		return &pb.StartSessionResponse{Session: existing}, existing.Incarnation, nil
	}
	// The durable launch key lets Jarvis recover even if its HTTP request dies.
	if create.GetClientLaunchKey() != "" {
		ctx = context.WithoutCancel(ctx)
	}
	res, err := h.wait(ctx, w, timeout)
	out := &pb.StartSessionResponse{TurnId: res.GetTurnId()}
	if err == nil {
		err = mapped(h.writeSession(context.WithoutCancel(ctx), id, func(c *change, s *pb.Session) error {
			out.Session = s
			if !starting || m.Text != "" || len(m.Attachments) != 0 {
				ev := message(s, out.TurnId, m)
				ev.Incarnation = inc
				if _, err := c.appendEvent(s, ev); err != nil {
					return err
				}
			}
			if s.Incarnation != inc || s.Phase >= pb.SessionPhase_SESSION_PHASE_CLOSING {
				return nil
			}
			acked, err := c.AckSession(id, false, preSendAttention)
			if err != nil {
				return err
			}
			changed, err := c.UpdateModelEffort(id, input.Model, input.Effort)
			if err != nil {
				return err
			}
			if changed || starting || len(acked) != 0 {
				c.dirty[id] = struct{}{}
			}
			if starting {
				out.Session, err = c.Activate(id)
			}
			return err
		}))
	}
	if err != nil && starting {
		if cleanup := h.writeSession(context.WithoutCancel(ctx), id, func(c *change, s *pb.Session) error {
			if s.Incarnation != inc || s.Phase != pb.SessionPhase_SESSION_PHASE_STARTING {
				return nil
			}
			c.onCommit(func() { c.hosts[s.HostId].stop(id, inc) })
			return c.finish(s, exitEvent(id, false, cmp.Or(res.GetErrorMessage(), err.Error())))
		}); cleanup != nil {
			err = errors.Join(err, cleanup)
		}
	}
	return out, inc, err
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

func (c *change) settleAnswer(s *pb.Session, q *pb.AnswerInteractionCommand, res *pb.ReportCommandResultRequest) error {
	i := pending(s, q.ProviderRequestId)
	if s.Phase >= pb.SessionPhase_SESSION_PHASE_CLOSING || i == nil {
		return cmp.Or[error](resultError(res), RefusalError(pb.RefusalCode_REFUSAL_CODE_INTERACTION_NOT_PENDING, "interaction resolved"))
	}
	if res.ErrorCode != 0 {
		c.dirty[q.SessionId] = struct{}{}
		return c.DeleteInteraction(q.SessionId, q.ProviderRequestId)
	}
	v := &pb.InteractionResolvedEvent{ProviderRequestId: q.ProviderRequestId, Disposition: disposition(s.Provider, i, q.Answer)}
	_, err := c.appendEvent(s, &pb.SessionEvent{SessionId: q.SessionId, Incarnation: s.Incarnation, TsUnixMs: time.Now().UnixMilli(), Payload: &pb.SessionEvent_InteractionResolved{InteractionResolved: v}})
	return err
}
func (h *Hub) RenameSession(ctx context.Context, req *connect.Request[pb.RenameSessionRequest]) (*connect.Response[pb.RenameSessionResponse], error) {
	q := req.Msg
	if q.ManualTitle != sanitizeTitle(q.ManualTitle) {
		return nil, RefusalError(pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "invalid title")
	}
	out := new(pb.RenameSessionResponse)
	err := h.writeOwned(ctx, q.SessionId, false, func(c *change) error {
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
	cmd := &pb.WorkerCommand{Kind: &pb.WorkerCommand_CancelTurn{CancelTurn: &pb.CancelTurnCommand{SessionId: q.SessionId, TurnId: q.TurnId}}}
	_, err := h.sendAndWait(ctx, q.SessionId, cmd, jarvis)
	return connect.NewResponse(&pb.CancelTurnResponse{}), err
}
func (h *Hub) CloseSession(ctx context.Context, req *connect.Request[pb.CloseSessionRequest]) (*connect.Response[pb.CloseSessionResponse], error) {
	return h.closeSession(ctx, req.Msg, false)
}

func (h *Hub) closeSession(ctx context.Context, q *pb.CloseSessionRequest, jarvis bool) (*connect.Response[pb.CloseSessionResponse], error) {
	out := new(pb.CloseSessionResponse)
	err := h.writeOwned(ctx, q.SessionId, jarvis, func(c *change) error {
		ids, err := c.FenceSubtreeClosing(q.SessionId, q.IncludeChildren)
		if err != nil {
			return err
		}
		acked, err := c.AckSession(q.SessionId, q.IncludeChildren, q.AckThroughSeq)
		if err != nil {
			return err
		}
		for _, aid := range acked {
			c.dirty[aid] = struct{}{}
		}
		out.ClosingSessionIds = ids
		for _, id := range ids {
			s, err := c.GetSession(id)
			if err != nil {
				return err
			}
			c.dirty[id] = struct{}{}
			c.onCommit(func() { c.hosts[s.HostId].stop(id, s.Incarnation) })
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
