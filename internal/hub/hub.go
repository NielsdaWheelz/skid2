// Package hub owns the session ledger and the connected worker streams.
package hub

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"math"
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
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

type Caller struct{ Actor, SessionID string }
type callerKey struct{}

func WithCaller(ctx context.Context, c Caller) context.Context {
	return context.WithValue(ctx, callerKey{}, c)
}
func caller(ctx context.Context) Caller { c, _ := ctx.Value(callerKey{}).(Caller); return c }
func RefusalError(code pb.RefusalCode, msg string) *connect.Error {
	return refusal(code, errors.New(msg))
}

const (
	denied   = pb.RefusalCode_REFUSAL_CODE_PERMISSION_DENIED
	offline  = pb.RefusalCode_REFUSAL_CODE_HOST_OFFLINE
	invalid  = pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT
	closing  = pb.SessionPhase_SESSION_PHASE_CLOSING
	starting = pb.SessionPhase_SESSION_PHASE_STARTING
	acked    = pb.DispatchState_DISPATCH_STATE_ACKED
)

func refusal(code pb.RefusalCode, cause error) *connect.Error {
	status := map[pb.RefusalCode]connect.Code{
		denied: connect.CodePermissionDenied, offline: connect.CodeUnavailable, invalid: connect.CodeInvalidArgument,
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
	if _, ok := errors.AsType[*connect.Error](err); err == nil || ok {
		return err
	}
	for cause, code := range map[error]pb.RefusalCode{
		store.ErrNotFound: pb.RefusalCode_REFUSAL_CODE_NOT_FOUND, store.ErrWriterInUse: pb.RefusalCode_REFUSAL_CODE_WRITER_IN_USE,
		store.ErrIdempotencyConflict: pb.RefusalCode_REFUSAL_CODE_IDEMPOTENCY_CONFLICT, store.ErrHasChildren: pb.RefusalCode_REFUSAL_CODE_HAS_CHILDREN,
		store.ErrInvalidState: invalid,
	} {
		if errors.Is(err, cause) {
			return refusal(code, err)
		}
	}
	return err
}

func digest(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }

func requestHash(p proto.Message, scope ...string) (string, error) {
	var data []byte
	for _, field := range scope {
		data = protowire.AppendString(data, field)
	}
	b, err := (proto.MarshalOptions{Deterministic: true}).MarshalAppend(data, p)
	return digest(b), err
}

func dispatch(s string) pb.DispatchState {
	return pb.DispatchState(pb.DispatchState_value["DISPATCH_STATE_"+strings.ToUpper(s)])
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

func (h *Hub) ResolveSessionToken(ctx context.Context, rawToken string) (Caller, error) {
	if s, err := h.st.Read(ctx).GetSessionByTokenHash(digest([]byte(rawToken))); errors.Is(err, store.ErrNotFound) || (err == nil && s.Phase >= closing) {
		return Caller{}, RefusalError(pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED, "invalid session token")
	} else if err != nil {
		return Caller{}, mapped(err)
	} else {
		return Caller{Actor: "session", SessionID: s.SessionId}, nil
	}
}

func (h *Hub) guard(ctx context.Context, r store.Reader, target string, descendant bool) error {
	c := caller(ctx)
	switch c.Actor {
	case "human", "jarvis", "nexus":
		return nil
	case "session":
		s, err := r.GetSession(c.SessionID)
		if err != nil {
			return mapped(err)
		}
		if s.Phase < closing {
			if !descendant {
				return nil
			}
			ok, err := r.IsStrictDescendant(c.SessionID, target)
			if err != nil || ok {
				return err
			}
		}
		return RefusalError(denied, "session scope or phase")
	default:
		return RefusalError(pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED, "missing caller identity")
	}
}

type update = pb.SubscribeEventsResponse
type subscriber struct {
	id      string
	updates chan *update
}
type host struct {
	info     *pb.HostInfo
	boot     string
	commands chan []*pb.WorkerCommand
	done     chan struct{}
	cleanup  map[string]*pb.LiveSessionWitness
}
type receipt struct {
	host, sessionID, actor, disp, answerJSON string
	cmd                                      *pb.WorkerCommand
	done                                     chan struct{}
	res                                      *pb.ReportCommandResultRequest
	err                                      error
	timer                                    *time.Timer
	onDone                                   func()
}

type Hub struct {
	st           *store.Store
	mu           sync.Mutex
	hosts        map[string]*host
	waiters      map[string]*receipt
	initialFiles map[string][]*pb.AttachmentUpload
	owners       map[string]string // hosts of open sessions, populated by committed session updates
	subs         map[*subscriber]struct{}
	shells       map[string]*shellEntry
}

func New(st *store.Store) (*Hub, error) {
	boots, err := st.LatestWorkerBoots()
	if err != nil {
		return nil, err
	}
	h := &Hub{st: st, hosts: map[string]*host{}, owners: map[string]string{}, waiters: map[string]*receipt{},
		initialFiles: map[string][]*pb.AttachmentUpload{}, subs: map[*subscriber]struct{}{}, shells: map[string]*shellEntry{}}
	for id, boot := range boots {
		h.hosts[id] = &host{info: &pb.HostInfo{HostId: id}, boot: boot}
	}
	return h, st.WriteTx(context.Background(), func(tx *store.Tx) (func(), error) { return nil, tx.SettleDispatchedAmbiguous("") })
}

type mutation = func(*store.Tx, *[]func()) error

// Take the store's writer lock first. Keep the hub state stable until commit
// publishes the matching stream, receipts and notifications.
func (h *Hub) write(ctx context.Context, fn mutation) error {
	locked := false
	defer func() {
		if locked {
			h.mu.Unlock()
		}
	}()
	return h.st.WriteTx(ctx, func(tx *store.Tx) (func(), error) {
		h.mu.Lock()
		locked = true
		var after []func()
		err := fn(tx, &after)
		return func() {
			for _, f := range after {
				f()
			}
		}, err
	})
}

func (h *Hub) tx(ctx context.Context, target string, desc bool, fn mutation) error {
	return mapped(h.write(ctx, func(tx *store.Tx, after *[]func()) error {
		if err := h.guard(ctx, tx.Reader, target, desc); err != nil {
			return err
		}
		return fn(tx, after)
	}))
}

func (h *Hub) emit(after *[]func(), u *update) { *after = append(*after, func() { h.broadcast(u) }) }

func (h *Hub) appendEvent(tx *store.Tx, after *[]func(), e *pb.SessionEvent, attention bool) (bool, error) {
	seq, fresh, err := tx.AppendEvent(e, attention)
	if fresh {
		e.Seq = seq
		h.emit(after, &update{Update: &pb.SubscribeEventsResponse_Event{Event: e}})
	}
	return fresh, err
}

func (h *Hub) broadcast(u *update) {
	id := cmp.Or(u.GetEvent().GetSessionId(), u.GetSessionUpsert().GetSessionId(), u.GetReadUpdated().GetSessionId())
	if s := u.GetSessionUpsert(); s != nil {
		if s.Phase < closing {
			h.owners[id] = s.HostId
		} else {
			delete(h.owners, id)
		}
	}
	for sub := range h.subs {
		if sub.id != "" && id != "" && id != sub.id {
			continue
		}
		select {
		case sub.updates <- u:
		default:
			delete(h.subs, sub)
			close(sub.updates)
		}
	}
}

func (h *Hub) online(id string) bool { n := h.hosts[id]; return n != nil && n.info.Online }

func (h *Hub) openSession(r store.Reader, id string, needOnline bool) (*pb.Session, error) {
	s, err := r.GetSession(id)
	switch {
	case err != nil:
		return nil, err
	case s.Phase == closing:
		return nil, RefusalError(pb.RefusalCode_REFUSAL_CODE_SESSION_CLOSING, id)
	case s.Phase > closing:
		return nil, RefusalError(pb.RefusalCode_REFUSAL_CODE_SESSION_ENDED, id)
	case needOnline && !h.online(s.HostId):
		return nil, RefusalError(offline, s.HostId)
	}
	return s, nil
}

type workerReport interface {
	GetHostId() string
	GetWorkerBootId() string
}

func (h *Hub) fromWorker(auth string, q workerReport) error {
	n := h.hosts[auth]
	if auth != q.GetHostId() || n == nil || n.boot != q.GetWorkerBootId() {
		return RefusalError(denied, "stale or unregistered worker")
	}
	if !n.info.Online {
		return RefusalError(offline, "worker disconnected")
	}
	return nil
}

func (h *Hub) queue(id string, cmd *pb.WorkerCommand) error {
	n := h.hosts[id]
	if n == nil || !n.info.Online {
		return RefusalError(offline, id)
	}
	// Producers hold mu. The stream consumes whole batches without holding it.
	var batch []*pb.WorkerCommand
	select {
	case batch = <-n.commands:
	default:
	}
	n.commands <- append(batch, cmd)
	return nil
}

func (h *Hub) issue(after *[]func(), host, id string, cmd *pb.WorkerCommand) *receipt {
	r := &receipt{host: host, sessionID: id, cmd: cmd}
	*after = append(*after, func() { h.submit(r) })
	return r
}

func (h *Hub) submit(r *receipt) {
	r.done = make(chan struct{})
	h.waiters[r.cmd.CommandId] = r
	r.timer = time.AfterFunc(12*time.Second, func() { _ = h.abandon(r, context.DeadlineExceeded) })
	if err := h.queue(r.host, r.cmd); err != nil {
		h.completeReceipt(r, nil, err)
	}
}

func (h *Hub) completeReceipt(r *receipt, q *pb.ReportCommandResultRequest, err error) {
	if r == nil || h.waiters[r.cmd.CommandId] != r {
		return
	}
	delete(h.waiters, r.cmd.CommandId)
	r.timer.Stop()
	if q != nil && q.Dispatch != acked {
		err = RefusalError(cmp.Or(q.ErrorCode, pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR), q.ErrorMessage)
	}
	r.res, r.err = q, err
	if r.onDone != nil {
		r.onDone()
	}
	close(r.done)
}

func (h *Hub) abandon(r *receipt, cause error) error {
	var err error
	if r.cmd.GetSendInput() != nil || r.cmd.GetAnswerInteraction() != nil {
		err = h.write(context.Background(), func(tx *store.Tx, after *[]func()) error {
			if h.waiters[r.cmd.CommandId] != r {
				return nil
			}
			q := &pb.ReportCommandResultRequest{CommandId: r.cmd.CommandId, HostId: r.host, Dispatch: pb.DispatchState_DISPATCH_STATE_AMBIGUOUS}
			return h.settle(tx, after, q, r)
		})
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.completeReceipt(r, nil, errors.Join(cause, err))
	return err
}

func (h *Hub) sendAndWait(ctx context.Context, r *receipt) (*pb.ReportCommandResultRequest, error) {
	if r == nil {
		return nil, nil
	}
	select {
	case <-r.done:
		return r.res, r.err
	case <-ctx.Done():
		if r.cmd.GetOpenShell() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.Join(ctx.Err(), h.abandon(r, ctx.Err()))
	}
}

func stopCmd(id string) *pb.WorkerCommand {
	return &pb.WorkerCommand{CommandId: "stop:" + id, Kind: &pb.WorkerCommand_StopSession{StopSession: &pb.StopSessionCommand{SessionId: id}}}
}

// Change stream ownership only after its reconciliation transaction commits.
func (h *Hub) install(n *host, q *pb.OpenCommandStreamRequest, live map[string]*pb.LiveSessionWitness) {
	id := n.info.HostId
	if prev := h.hosts[id]; prev != nil && prev.info.Online {
		close(prev.done)
		for _, w := range h.waiters {
			if w.host == id && live[w.cmd.GetStartRun().GetSessionId()] == nil {
				h.completeReceipt(w, nil, RefusalError(offline, id))
			}
		}
	}
	h.hosts[id] = n
	h.replaceShells(id, q.GetLiveShells())
	h.broadcast(&update{Update: &pb.SubscribeEventsResponse_HostUpdated{HostUpdated: n.info}})
}

func (h *Hub) disconnect(n *host) error {
	id := n.info.HostId
	down := &host{boot: n.boot, info: &pb.HostInfo{HostId: id, Profiles: n.info.Profiles, LastSeenUnixMs: time.Now().UnixMilli()}}
	return h.write(context.Background(), func(tx *store.Tx, after *[]func()) error {
		if h.hosts[id] != n {
			return nil
		}
		*after = append(*after, func() { h.install(down, nil, nil) })
		if err := tx.SettleDispatchedAmbiguous(id); err != nil {
			return err
		}
		return h.publishQuotas(tx.Reader, after)
	})
}

func (h *Hub) OpenCommandStream(ctx context.Context, auth string, q *pb.OpenCommandStreamRequest, send func(*pb.OpenCommandStreamResponse) error) (err error) {
	id := q.HostId
	n := &host{info: &pb.HostInfo{HostId: id, Online: true, Profiles: q.Profiles, LastSeenUnixMs: time.Now().UnixMilli()}, boot: q.WorkerBootId,
		commands: make(chan []*pb.WorkerCommand, 1), done: make(chan struct{})}
	if err = h.write(ctx, func(tx *store.Tx, after *[]func()) error {
		prev := h.hosts[id]
		if auth != id || id == "" || n.boot == "" || (prev != nil && prev.boot > n.boot) {
			return RefusalError(denied, "worker identity or boot mismatch")
		}
		if err := tx.SettleDispatchedAmbiguous(id); err != nil {
			return err
		}
		live := map[string]*pb.LiveSessionWitness{}
		for _, w := range q.LiveSessions {
			if w.GetSessionId() != "" {
				live[w.SessionId] = w
			}
		}
		n.cleanup = maps.Clone(live)
		*after = append(*after, func() { h.install(n, q, live) })
		sessions, err := tx.ListNonTerminalByHost(id)
		if err != nil {
			return err
		}
		for _, s := range sessions {
			if live[s.SessionId] == nil {
				if err := h.finish(tx, after, s, nil, 0, "", id); err != nil {
					return err
				}
			}
		}
		for _, s := range sessions {
			w := live[s.SessionId]
			if w == nil || s.Phase == closing {
				continue
			}
			delete(n.cleanup, s.SessionId)
			if s.Phase == starting && w.GetPid() > 0 {
				s.Phase = pb.SessionPhase_SESSION_PHASE_IDLE
				if err = tx.UpdatePID(s.SessionId, w.Pid); err == nil {
					err = derive(tx, s)
				}
				if err != nil {
					return err
				}
				res := &pb.ReportCommandResultRequest{HostId: id, CommandId: "start:" + s.SessionId, Dispatch: acked, Result: &pb.ReportCommandResultRequest_RunStarted{RunStarted: w}}
				if pending := h.waiters[res.CommandId]; pending != nil && pending.host == id {
					*after = append(*after, func() { h.completeReceipt(pending, res, nil) })
				}
			}
			if s, err = tx.GetSession(s.SessionId); err != nil {
				return err
			}
			h.emit(after, &update{Update: &pb.SubscribeEventsResponse_SessionUpsert{SessionUpsert: s}})
			if err = h.drain(tx, after, s, nil); err != nil {
				return err
			}
		}
		var stops []*pb.WorkerCommand
		for sid := range n.cleanup {
			stops = append(stops, stopCmd(sid))
		}
		if len(stops) > 0 {
			n.commands <- stops
		}
		return h.publishQuotas(tx.Reader, after)
	}); err != nil {
		return mapped(err)
	}
	defer func() { err = errors.Join(err, h.disconnect(n)) }()
	if err = send(&pb.OpenCommandStreamResponse{}); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-n.done:
			return nil
		case batch := <-n.commands:
			for _, cmd := range batch {
				select {
				case <-n.done:
					return nil
				default:
				}
				if start := cmd.GetStartRun(); start != nil {
					if s, err := h.st.Read(ctx).GetSession(start.SessionId); err != nil {
						return err
					} else if s.Phase >= closing {
						continue
					}
				}
				if err := send(&pb.OpenCommandStreamResponse{Command: cmd}); err != nil {
					return err
				}
			}
		}
	}
}

func (h *Hub) ReportCommandResult(ctx context.Context, auth string, q *pb.ReportCommandResultRequest) (*pb.ReportCommandResultResponse, error) {
	return &pb.ReportCommandResultResponse{}, mapped(h.write(ctx, func(tx *store.Tx, after *[]func()) error {
		if err := h.fromWorker(auth, q); err != nil {
			return err
		}
		if q.Dispatch != acked && q.Dispatch != pb.DispatchState_DISPATCH_STATE_FAILED && q.Dispatch != pb.DispatchState_DISPATCH_STATE_REFUSED {
			return RefusalError(invalid, "expected a final receipt")
		}
		w := h.waiters[q.CommandId]
		if w != nil && w.host != q.HostId {
			return RefusalError(denied, "command host mismatch")
		}
		*after = append(*after, func() { h.completeReceipt(w, q, nil) })
		return h.settle(tx, after, q, w)
	}))
}

func (h *Hub) snapshot(ctx context.Context, q *pb.GetSnapshotRequest, sub *subscriber) (*pb.GetSnapshotResponse, error) {
	r := h.st.Read(ctx)
	if err := h.guard(ctx, r, "", false); err != nil {
		return nil, err
	}
	s := new(pb.GetSnapshotResponse)
	h.mu.Lock()
	if sub != nil {
		h.subs[sub] = struct{}{}
	}
	for _, n := range h.hosts {
		s.Hosts = append(s.Hosts, n.info)
	}
	for _, e := range h.shells {
		if e.info.Alive {
			s.Shells = append(s.Shells, e.info)
		}
	}
	h.mu.Unlock()
	var err error
	if s.LatestSeq, err = r.LatestSeq(); err == nil {
		s.Quotas, err = h.quotas(r)
	}
	if err == nil && q != nil {
		s.Sessions, err = r.ListSessions(q.IncludeEnded, int(q.EndedLimit))
	}
	return s, mapped(err)
}

func (h *Hub) GetSnapshot(ctx context.Context, q *pb.GetSnapshotRequest) (*pb.GetSnapshotResponse, error) {
	return h.snapshot(ctx, q, nil)
}

func (h *Hub) SubscribeEvents(ctx context.Context, q *pb.SubscribeEventsRequest, send func(*update) error) error {
	if q.AfterSeq < 0 {
		return RefusalError(invalid, "negative sequence")
	}
	sub := &subscriber{q.SessionId, make(chan *update, 128)}
	s, err := h.snapshot(ctx, nil, sub)
	defer func() {
		h.mu.Lock()
		delete(h.subs, sub)
		h.mu.Unlock()
	}()
	if err != nil {
		return err
	}
	for _, v := range s.Hosts {
		if err := send(&update{Update: &pb.SubscribeEventsResponse_HostUpdated{HostUpdated: v}}); err != nil {
			return err
		}
	}
	for _, v := range s.Shells {
		if err := send(&update{Update: &pb.SubscribeEventsResponse_ShellUpdated{ShellUpdated: v}}); err != nil {
			return err
		}
	}
	for _, v := range s.Quotas {
		if err := send(&update{Update: &pb.SubscribeEventsResponse_QuotaUpdated{QuotaUpdated: v}}); err != nil {
			return err
		}
	}
	r := h.st.Read(ctx)
	for cursor, more := q.AfterSeq, true; more && cursor < s.LatestSeq; {
		var events []*pb.SessionEvent
		if events, more, err = r.ListEvents(q.SessionId, cursor, 0, 128); err != nil {
			return mapped(err)
		}
		for _, e := range events {
			if cursor = e.Seq; cursor > s.LatestSeq {
				break
			}
			if err := send(&update{Update: &pb.SubscribeEventsResponse_Event{Event: e}}); err != nil {
				return err
			}
		}
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case u, ok := <-sub.updates:
			if !ok {
				seq, err := r.LatestSeq()
				if err != nil {
					return mapped(err)
				}
				return send(&update{Update: &pb.SubscribeEventsResponse_ResyncRequired{ResyncRequired: &pb.ResyncRequired{LatestSeq: seq, Reason: "subscriber overflow"}}})
			}
			if seq := u.GetEvent().GetSeq(); seq == 0 || seq > max(q.AfterSeq, s.LatestSeq) {
				if err := send(u); err != nil {
					return err
				}
			}
		}
	}
}

func (h *Hub) GetEvents(ctx context.Context, q *pb.GetEventsRequest) (*pb.GetEventsResponse, error) {
	r := h.st.Read(ctx)
	if err := h.guard(ctx, r, "", false); err != nil {
		return nil, err
	}
	events, more, err := r.ListEvents(q.SessionId, q.AfterSeq, q.BeforeSeq, cmp.Or(q.Limit, 128))
	return &pb.GetEventsResponse{Events: events, HasMore: more}, mapped(err)
}

func (h *Hub) MarkRead(ctx context.Context, q *pb.MarkReadRequest) (*pb.MarkReadResponse, error) {
	out := new(pb.MarkReadResponse)
	return out, h.tx(ctx, q.SessionId, false, func(tx *store.Tx, after *[]func()) error {
		seq, unread, err := tx.MarkRead(q.SessionId, q.ThroughSeq)
		out.ReadSeq = seq
		h.emit(after, &update{Update: &pb.SubscribeEventsResponse_ReadUpdated{ReadUpdated: &pb.ReadCursorUpdate{SessionId: q.SessionId, ReadSeq: seq, Unread: unread}}})
		return err
	})
}

func (h *Hub) finish(tx *store.Tx, after *[]func(), s *pb.Session, exit *pb.ExitDisposition, code pb.RefusalCode, msg, reconcilingHost string) error {
	exit = cmp.Or(exit, &pb.ExitDisposition{Kind: &pb.ExitDisposition_Unknown{Unknown: true}})
	*after = append(*after, func() {
		if n := h.hosts[s.HostId]; n != nil {
			delete(n.cleanup, s.SessionId)
		}
		delete(h.initialFiles, s.SessionId)
		for _, w := range h.waiters {
			if w.sessionID == s.SessionId {
				h.completeReceipt(w, nil, RefusalError(pb.RefusalCode_REFUSAL_CODE_SESSION_ENDED, s.SessionId))
			}
		}
	})
	phase := pb.SessionPhase_SESSION_PHASE_FAILED
	if _, ok := exit.GetKind().(*pb.ExitDisposition_Code); s.Phase == closing || (ok && exit.GetCode() == 0 && code == 0) {
		phase, code, msg = pb.SessionPhase_SESSION_PHASE_ENDED, 0, ""
	}
	target, err := tx.GetSession(cmp.Or(s.ParentId, s.SessionId))
	if err != nil {
		return err
	}
	body := fmt.Sprintf("session %s (%s) %s", s.SessionId, s.Title, strings.ToLower(strings.TrimPrefix(phase.String(), "SESSION_PHASE_")))
	if _, _, err = tx.EnqueueMessage(store.Message{Key: "child:" + s.SessionId, From: s.SessionId, To: s.ParentId, Kind: "child_report", Text: body, PayloadSHA256: digest([]byte(body))}); err != nil {
		return err
	}
	e := &pb.SessionEvent{SessionId: target.SessionId, TsUnixMs: time.Now().UnixMilli(), Payload: &pb.SessionEvent_Message{Message: &pb.MessageEvent{Role: pb.MessageRole_MESSAGE_ROLE_CHILD_REPORT, Text: body}}}
	if target.Phase >= closing {
		h.emit(after, &update{Update: &pb.SubscribeEventsResponse_Event{Event: e}})
	} else if _, err = h.appendEvent(tx, after, e, true); err != nil {
		return err
	}
	if err = tx.FinishSession(s.SessionId, phase, exit, code, msg); err != nil {
		return err
	}
	if s.ParentId != "" && target.Phase < closing && target.HostId != reconcilingHost {
		if err = h.upsert(tx, after, s.ParentId); err != nil {
			return err
		}
	}
	return h.upsert(tx, after, s.SessionId)
}

func (h *Hub) apply(tx *store.Tx, after *[]func(), auth string, e *pb.SessionEvent) error {
	s, err := owned(tx, e.GetSessionId(), auth)
	if err != nil {
		return err
	}
	if e.WorkerSeq <= 0 {
		return RefusalError(invalid, "durable event needs a sequence")
	}
	if r := e.GetInteractionResolved(); r != nil {
		if r.Disposition != pb.InteractionDisposition_INTERACTION_DISPOSITION_EXPIRED && r.Disposition != pb.InteractionDisposition_INTERACTION_DISPOSITION_CANCELLED {
			return nil
		}
		d := strings.ToLower(strings.TrimPrefix(r.Disposition.String(), "INTERACTION_DISPOSITION_"))
		if err := tx.CancelInteraction(s.SessionId, r.ProviderRequestId, d, r.ResolvedBy, e.TsUnixMs); errors.Is(err, store.ErrInvalidState) {
			return nil
		} else if err != nil {
			return err
		}
	}
	if title := e.GetTitleUpdated(); title != nil {
		title.Title = sanitizeTitle(title.Title)
	}
	attention := e.GetInteractionOpened() != nil || e.GetError() != nil || e.GetSessionExited() != nil || e.GetMessage().GetRole() == pb.MessageRole_MESSAGE_ROLE_ASSISTANT
	if fresh, err := h.appendEvent(tx, after, e, attention); !fresh || err != nil {
		if err == nil && e.GetInteractionResolved() != nil {
			return store.ErrInvalidState
		}
		return err
	}
	switch v := e.Payload.(type) {
	case *pb.SessionEvent_NativeIdBound:
		err = tx.BindNativeID(s.SessionId, v.NativeIdBound.NativeId)
	case *pb.SessionEvent_WorktreeBound:
		err = tx.BindWorktree(s.SessionId, v.WorktreeBound.WorktreePath)
	case *pb.SessionEvent_TitleUpdated:
		err = tx.SetAutoTitle(s.SessionId, v.TitleUpdated.Title)
	case *pb.SessionEvent_TurnLifecycle:
		if v.TurnLifecycle.Started {
			s.ActiveTurnId = e.TurnId
		} else if s.ActiveTurnId == e.TurnId {
			s.ActiveTurnId = ""
		}
		err = derive(tx, s)
	case *pb.SessionEvent_InteractionOpened:
		if v.InteractionOpened.GetSessionId() != s.SessionId {
			return RefusalError(invalid, "interaction session mismatch")
		}
		if err = tx.OpenInteraction(v.InteractionOpened); err == nil {
			err = derive(tx, s)
		}
	case *pb.SessionEvent_InteractionResolved:
		err = derive(tx, s)
	case *pb.SessionEvent_SessionExited:
		return h.finish(tx, after, s, v.SessionExited.Exit, 0, "", "")
	}
	if err == nil {
		err = h.upsert(tx, after, s.SessionId)
	}
	return err
}

func (h *Hub) ReportEvents(ctx context.Context, auth string, q *pb.ReportEventsRequest) (*pb.ReportEventsResponse, error) {
	out := new(pb.ReportEventsResponse)
	h.mu.Lock()
	err := h.fromWorker(auth, q)
	for _, id := range q.ExitedShellIds {
		if err == nil {
			h.exitShell(auth, id)
		}
	}
	h.mu.Unlock()
	if err != nil {
		return nil, err
	}
	for _, e := range q.Events {
		if e.GetMessage().GetPartial() {
			h.mu.Lock()
			if err = h.fromWorker(auth, q); err == nil {
				if owner := h.owners[e.SessionId]; owner == "" {
					err = store.ErrInvalidState
				} else if owner != auth {
					err = RefusalError(denied, "session host mismatch")
				} else {
					e.Seq = 0
					h.broadcast(&update{Update: &pb.SubscribeEventsResponse_Event{Event: e}})
				}
			}
			h.mu.Unlock()
		} else {
			err = h.write(ctx, func(tx *store.Tx, after *[]func()) error {
				if err := h.fromWorker(auth, q); err != nil {
					return err
				}
				return h.apply(tx, after, auth, e)
			})
		}
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidState) || errors.Is(err, store.ErrWriterInUse) {
			out.FencedSessionIds = append(out.FencedSessionIds, e.GetSessionId())
		} else if err != nil {
			return nil, mapped(err)
		}
	}
	return out, nil
}

// A turn can arrive while start is in flight. Only a confirmed pid releases starting.
func derive(tx *store.Tx, s *pb.Session) error {
	if s.Phase != starting {
		blocked, err := tx.HasBlockingPending(s.SessionId)
		if err != nil {
			return err
		}
		s.Phase = pb.SessionPhase_SESSION_PHASE_IDLE
		if blocked {
			s.Phase = pb.SessionPhase_SESSION_PHASE_AWAITING_INTERACTION
		} else if s.ActiveTurnId != "" {
			s.Phase = pb.SessionPhase_SESSION_PHASE_WORKING
		}
	}
	return tx.UpdatePhaseAndTurn(s.SessionId, s.Phase, s.ActiveTurnId)
}

func (h *Hub) upsert(tx *store.Tx, after *[]func(), id string) error {
	s, err := tx.GetSession(id)
	if err != nil {
		return err
	}
	h.emit(after, &update{Update: &pb.SubscribeEventsResponse_SessionUpsert{SessionUpsert: s}})
	if h.online(s.HostId) {
		return h.drain(tx, after, s, nil)
	}
	return nil
}

func owned(tx *store.Tx, id, host string) (*pb.Session, error) {
	s, err := tx.GetSession(id)
	if err == nil && s.HostId != host {
		return nil, RefusalError(denied, "session host mismatch")
	}
	return s, err
}

func (h *Hub) record(tx *store.Tx, after *[]func(), e *pb.SessionEvent) error {
	if _, err := h.appendEvent(tx, after, e, false); err != nil {
		return err
	}
	return h.upsert(tx, after, e.SessionId)
}

func (h *Hub) settle(tx *store.Tx, after *[]func(), r *pb.ReportCommandResultRequest, w *receipt) error {
	kind, key, _ := strings.Cut(r.CommandId, ":")
	state := strings.ToLower(strings.TrimPrefix(r.Dispatch.String(), "DISPATCH_STATE_"))
	pending := func(old string) bool { return old == "dispatched" || (old == "ambiguous" && r.Dispatch == acked) }
	switch kind {
	case "stop":
		s, err := owned(tx, key, r.HostId)
		missing := errors.Is(err, store.ErrNotFound)
		if (missing || err == nil) && (r.Dispatch == acked || s.GetPhase() > closing) {
			*after = append(*after, func() {
				if n := h.hosts[r.HostId]; n != nil {
					delete(n.cleanup, key)
				}
			})
		}
		if r.Dispatch == acked && (missing || (err == nil && s.Phase == closing)) {
			if missing {
				return nil
			}
			return h.finish(tx, after, s, nil, 0, "", "")
		}
		return err
	case "start":
		s, err := owned(tx, key, r.HostId)
		live := r.GetRunStarted()
		if err != nil {
			return err
		}
		if r.Dispatch == acked && (live.GetSessionId() != key || live.GetPid() <= 0) {
			return RefusalError(invalid, "invalid start witness")
		}
		if s.Phase >= closing {
			if r.Dispatch == acked {
				*after = append(*after, func() {
					if n := h.hosts[r.HostId]; n != nil && n.info.Online && n.cleanup[key] == nil {
						if n.cleanup == nil {
							n.cleanup = map[string]*pb.LiveSessionWitness{}
						}
						n.cleanup[key] = live
						_ = h.queue(r.HostId, stopCmd(key))
					}
				})
			}
			return nil
		}
		if r.Dispatch != acked {
			return h.finish(tx, after, s, nil, cmp.Or(r.ErrorCode, pb.RefusalCode_REFUSAL_CODE_SPAWN_FAILED), r.ErrorMessage, "")
		}
		if err = tx.UpdatePID(key, live.Pid); err != nil {
			return err
		}
		if s.Phase == starting {
			s.Phase = pb.SessionPhase_SESSION_PHASE_IDLE
			if err = derive(tx, s); err != nil {
				return err
			}
		}
		return h.upsert(tx, after, key)
	case "msg":
		m, err := tx.GetMessage(key)
		if err != nil {
			return err
		}
		s, err := owned(tx, m.To, r.HostId)
		if err != nil || !pending(m.State) {
			return err
		}
		turn := r.GetTurnAccepted().GetTurnId()
		if err = tx.SettleMessage(key, state, turn); err != nil || r.Dispatch != acked || m.Kind != "prompt" || s.Phase >= closing {
			return err
		}
		msg := new(pb.MessageEvent)
		if err = protojson.Unmarshal([]byte(`{"attachments":`+m.AttachmentsJSON+"}"), msg); err != nil {
			return err
		}
		msg.Role, msg.Text = pb.MessageRole_MESSAGE_ROLE_USER, m.Text
		return h.record(tx, after, &pb.SessionEvent{SessionId: m.To, TurnId: turn, TsUnixMs: time.Now().UnixMilli(), Payload: &pb.SessionEvent_Message{Message: msg}})
	case "ans":
		a, err := tx.GetInteractionByAnswerKey(key)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		s, err := owned(tx, a.SessionID, r.HostId)
		if err != nil || !pending(a.DispatchState) || a.Disposition != "pending" {
			return err
		}
		if r.Dispatch != acked {
			if state == "refused" {
				state = "failed"
			}
			return tx.SettleInteraction(key, state, "", "", "", 0)
		}
		disp, body, actor := "accepted", "{}", "recovered"
		if w != nil {
			disp, body, actor = w.disp, w.answerJSON, w.actor
		} else if slices.ContainsFunc(s.PendingInteractions, func(i *pb.Interaction) bool {
			return i.ProviderRequestId == a.ProviderRequestID && i.GetQuestion() != nil
		}) {
			disp = "answered"
		}
		at := time.Now().UnixMilli()
		if err = tx.SettleInteraction(key, state, disp, body, actor, at); err != nil || s.Phase >= closing {
			return err
		}
		u := &pb.InteractionResolvedEvent{ProviderRequestId: a.ProviderRequestID, Disposition: pb.InteractionDisposition(pb.InteractionDisposition_value["INTERACTION_DISPOSITION_"+strings.ToUpper(disp)]), ResolvedBy: actor}
		if err = derive(tx, s); err != nil {
			return err
		}
		return h.record(tx, after, &pb.SessionEvent{SessionId: s.SessionId, TurnId: s.ActiveTurnId, TsUnixMs: at, Payload: &pb.SessionEvent_InteractionResolved{InteractionResolved: u}})
	}
	return nil
}

func promptRow(key, from, to, text string, files []*pb.AttachmentUpload) (store.Message, error) {
	m := store.Message{Key: key, From: from, To: to, Text: text, Kind: "prompt"}
	event := &pb.MessageEvent{Text: text}
	var encoded []string
	total := 0
	for _, f := range files {
		if f == nil || len(files) > 8 || len(f.Data) > 12<<20-total {
			return m, RefusalError(invalid, "invalid attachments")
		}
		total += len(f.Data)
		a := &pb.AttachmentMeta{Filename: f.Filename, MimeType: f.MimeType, SizeBytes: int64(len(f.Data)), Sha256: digest(f.Data)}
		b, err := protojson.Marshal(a)
		if err != nil {
			return m, err
		}
		encoded = append(encoded, string(b))
		event.Attachments = append(event.Attachments, a)
	}
	m.AttachmentsJSON = "[" + strings.Join(encoded, ",") + "]"
	var err error
	m.PayloadSHA256, err = requestHash(event)
	return m, err
}

func (h *Hub) StartSession(ctx context.Context, q *pb.StartSessionRequest) (*pb.StartSessionResponse, error) {
	if q.GetIdempotencyKey() == "" || q.ManualTitle != sanitizeTitle(q.ManualTitle) {
		return nil, RefusalError(invalid, "invalid start key or title")
	}
	a, in := caller(ctx), proto.CloneOf(q)
	if a.Actor == "session" {
		if in.ParentId != "" && in.ParentId != a.SessionID {
			return nil, RefusalError(denied, "parent differs from caller")
		}
		in.ParentId = a.SessionID
	}
	u, err := uuid.NewV7()
	id := u.String()
	var prompt store.Message
	if err == nil {
		prompt, err = promptRow("initial:"+id, a.SessionID, id, q.InitialPrompt, q.Attachments)
	}
	in.InitialPrompt, in.Attachments = "", nil
	var hash string
	if err == nil {
		hash, err = requestHash(in, a.Actor, prompt.PayloadSHA256)
	}
	if err != nil {
		return nil, err
	}
	var token [32]byte
	_, _ = rand.Read(token[:])
	secret := fmt.Sprintf("%x", token)
	hasPrompt := q.InitialPrompt != "" || len(q.Attachments) > 0
	var start *receipt
	err = h.tx(ctx, "", false, func(tx *store.Tx, after *[]func()) error {
		n := cmp.Or(h.hosts[in.HostId], new(host))
		var profile *pb.ProfileInfo
		if idx := slices.IndexFunc(n.info.GetProfiles(), func(p *pb.ProfileInfo) bool { return p.GetKey() == in.ProfileKey }); idx >= 0 {
			profile = n.info.Profiles[idx]
		}
		s, fresh, err := tx.CreateSession(store.NewSession{StartSessionRequest: in, ID: id, TokenHash: digest([]byte(secret)), OwnerActor: a.Actor,
			RequestSHA256: hash, WorkerBootID: n.boot, Provider: profile.GetProvider(), CanonicalHome: profile.GetCanonicalHome()})
		if !fresh && err == nil {
			id = s.SessionId
		} else {
			switch {
			case errors.Is(err, store.ErrIdempotencyConflict):
				return err
			case !n.info.GetOnline() || len(n.cleanup) > 0:
				return RefusalError(offline, in.HostId)
			case profile == nil || profile.UnavailableReason != "":
				return RefusalError(invalid, "profile unavailable")
			case err != nil && in.ParentId != "":
				_, pe := h.openSession(tx.Reader, in.ParentId, false)
				return cmp.Or(pe, err)
			case err != nil:
				return err
			}
			for ancestor := in.ParentId; a.Actor == "session" && ancestor != ""; {
				depth, descendants, err := tx.CountActiveTree(ancestor)
				if err != nil {
					return err
				}
				if depth >= 4 || descendants > 16 {
					return RefusalError(pb.RefusalCode_REFUSAL_CODE_LIMIT_EXCEEDED, "session tree limit reached")
				}
				if p, err := tx.GetSession(ancestor); err != nil {
					return err
				} else {
					ancestor = p.ParentId
				}
			}
			if err = tx.SetAutoTitle(id, sanitizeTitle(cmp.Or(strings.Join(strings.Fields(q.InitialPrompt), " "), filepath.Base(q.Cwd)))); err != nil {
				return err
			}
			run := &pb.StartRunCommand{SessionId: id, ProfileKey: q.ProfileKey, Cwd: q.Cwd, CreateWorktree: q.CreateWorktree, AddDirs: q.AddDirs, Model: q.Model, Effort: q.Effort, ResumeNativeId: q.ResumeNativeId, CallerToken: secret}
			start = h.issue(after, q.HostId, id, &pb.WorkerCommand{CommandId: "start:" + id, Kind: &pb.WorkerCommand_StartRun{StartRun: run}})
		}
		if hasPrompt {
			prompt.Key, prompt.To = "initial:"+id, id
			m, _, err := tx.EnqueueMessage(prompt)
			if err != nil {
				return err
			}
			if m.State == "queued" && s.Phase < closing && len(q.Attachments) > 0 {
				*after = append(*after, func() { h.initialFiles[id] = q.Attachments })
			}
		}
		if fresh {
			return h.upsert(tx, after, id)
		}
		if h.online(s.HostId) {
			return h.drain(tx, after, s, q.Attachments)
		}
		return nil
	})
	if err == nil {
		_, err = h.sendAndWait(ctx, start)
	}
	if err != nil {
		return nil, mapped(err)
	}
	read, out := h.st.Read(context.WithoutCancel(ctx)), new(pb.StartSessionResponse)
	if hasPrompt {
		h.mu.Lock()
		w := h.waiters["msg:initial:"+id]
		h.mu.Unlock()
		_, _ = h.sendAndWait(ctx, w)
		if m, err := read.GetMessage("initial:" + id); err != nil {
			return nil, mapped(err)
		} else {
			out.InitialPromptDispatch = dispatch(m.State)
		}
	}
	out.Session, err = read.GetSession(id)
	return out, mapped(err)
}

func (h *Hub) drain(tx *store.Tx, after *[]func(), s *pb.Session, files []*pb.AttachmentUpload) error {
	id := s.SessionId
	if s.Phase != pb.SessionPhase_SESSION_PHASE_IDLE && s.Phase != pb.SessionPhase_SESSION_PHASE_WORKING {
		return nil
	}
	if files == nil {
		files = h.initialFiles[id]
	}
	queue, err := tx.ListQueuedMessages(id)
	if err != nil {
		return err
	}
	for _, m := range queue {
		var upload []*pb.AttachmentUpload
		if m.AttachmentsJSON != "[]" {
			if len(files) == 0 {
				continue
			}
			upload = files
			*after = append(*after, func() { delete(h.initialFiles, id) })
		} else if m.Kind == "child_report" && slices.ContainsFunc(s.PendingInteractions, (*pb.Interaction).GetIsBlocking) {
			continue
		}
		if err := tx.MarkMessageDispatched(m.Key); err != nil {
			return err
		}
		h.issue(after, s.HostId, id, &pb.WorkerCommand{CommandId: "msg:" + m.Key, Kind: &pb.WorkerCommand_SendInput{SendInput: &pb.SendInputCommand{SessionId: id, MessageKey: m.Key, Text: m.Text, Attachments: upload}}})
	}
	return nil
}

func (h *Hub) SendMessage(ctx context.Context, q *pb.SendMessageRequest) (*pb.SendMessageResponse, error) {
	key := q.GetIdempotencyKey()
	if key == "" || strings.HasPrefix(key, "child:") || strings.HasPrefix(key, "initial:") {
		return nil, RefusalError(invalid, "invalid message key")
	}
	m, err := promptRow(key, caller(ctx).SessionID, q.SessionId, q.Text, q.Attachments)
	if err != nil {
		return nil, err
	}
	var w *receipt
	err = h.tx(ctx, q.SessionId, false, func(tx *store.Tx, after *[]func()) error {
		var fresh bool
		if m, fresh, err = tx.EnqueueMessage(m); !fresh && !errors.Is(err, store.ErrInvalidState) {
			return err
		}
		s, e := h.openSession(tx.Reader, q.SessionId, true)
		if e != nil || err != nil {
			return cmp.Or(e, err)
		}
		if err = tx.MarkMessageDispatched(m.Key); err != nil {
			return err
		}
		w = h.issue(after, s.HostId, s.SessionId, &pb.WorkerCommand{CommandId: "msg:" + m.Key, Kind: &pb.WorkerCommand_SendInput{SendInput: &pb.SendInputCommand{SessionId: s.SessionId, MessageKey: m.Key, Text: m.Text, Attachments: q.Attachments}}})
		return nil
	})
	if err == nil && w != nil {
		_, _ = h.sendAndWait(ctx, w)
		m, err = h.st.Read(context.WithoutCancel(ctx)).GetMessage(key)
	}
	return &pb.SendMessageResponse{Dispatch: dispatch(m.State), TurnId: m.ProviderTurn}, mapped(err)
}

func disposition(s *pb.Session, a *pb.InteractionAnswer, id string) string {
	switch {
	case a.GetCancel() || (s.Provider == pb.Provider_PROVIDER_CODEX && a.GetPermissionOptionId() == "cancel"):
		return "cancelled"
	case a.GetQuestionAnswers() != nil:
		return "answered"
	case a.GetApprovePlan():
		return "accepted"
	}
	for _, i := range s.PendingInteractions {
		if i.ProviderRequestId != id {
			continue
		}
		for _, o := range i.GetPermission().GetOptions() {
			if o.OptionId == a.GetPermissionOptionId() && (o.OptionKind == pb.PermissionOptionKind_PERMISSION_OPTION_KIND_ALLOW_ONCE || o.OptionKind == pb.PermissionOptionKind_PERMISSION_OPTION_KIND_ALLOW_ALWAYS) {
				return "accepted"
			}
		}
	}
	return "declined"
}

func (h *Hub) AnswerInteraction(ctx context.Context, q *pb.AnswerInteractionRequest) (*pb.AnswerInteractionResponse, error) {
	if q.GetIdempotencyKey() == "" || q.Answer.GetKind() == nil {
		return nil, RefusalError(invalid, "missing answer or key")
	}
	key, a := q.IdempotencyKey, caller(ctx)
	hash, err := requestHash(q.Answer, a.Actor, a.SessionID)
	var body []byte
	if err == nil {
		body, err = protojson.Marshal(q.Answer)
	}
	if err != nil {
		return nil, err
	}
	var state string
	var w *receipt
	err = h.tx(ctx, q.SessionId, true, func(tx *store.Tx, after *[]func()) error {
		var fresh bool
		if state, fresh, err = tx.ClaimInteractionAnswer(q.SessionId, q.ProviderRequestId, key, hash); !fresh && !errors.Is(err, store.ErrInvalidState) {
			return err
		}
		s, e := h.openSession(tx.Reader, q.SessionId, true)
		if e != nil {
			return e
		}
		if err != nil {
			return RefusalError(pb.RefusalCode_REFUSAL_CODE_INTERACTION_NOT_PENDING, "interaction is resolved or claimed")
		}
		w = h.issue(after, s.HostId, s.SessionId, &pb.WorkerCommand{CommandId: "ans:" + key, Kind: &pb.WorkerCommand_AnswerInteraction{AnswerInteraction: &pb.AnswerInteractionCommand{SessionId: q.SessionId, ProviderRequestId: q.ProviderRequestId, Answer: q.Answer}}})
		w.actor, w.disp, w.answerJSON = a.Actor, disposition(s, q.Answer, q.ProviderRequestId), string(body)
		return nil
	})
	if err == nil && w != nil {
		_, waitErr := h.sendAndWait(ctx, w)
		row, e := h.st.Read(context.WithoutCancel(ctx)).GetInteractionByAnswerKey(key)
		state, err = row.DispatchState, e
		if waitErr != nil && errors.Is(err, store.ErrNotFound) {
			state, err = "failed", nil
		}
	}
	return &pb.AnswerInteractionResponse{Dispatch: dispatch(state)}, mapped(err)
}

func (h *Hub) RenameSession(ctx context.Context, q *pb.RenameSessionRequest) (*pb.RenameSessionResponse, error) {
	if q == nil || sanitizeTitle(q.ManualTitle) != q.ManualTitle {
		return nil, RefusalError(invalid, "invalid title")
	}
	out := new(pb.RenameSessionResponse)
	return out, h.tx(ctx, q.SessionId, false, func(tx *store.Tx, after *[]func()) error {
		if _, err := h.openSession(tx.Reader, q.SessionId, false); err != nil {
			return err
		}
		var err error
		if out.Title, out.ManualTitled, err = tx.SetManualTitle(q.SessionId, q.ManualTitle); err != nil {
			return err
		}
		u := &pb.TitleUpdatedEvent{Title: out.Title, ManualTitled: out.ManualTitled}
		return h.record(tx, after, &pb.SessionEvent{SessionId: q.SessionId, TsUnixMs: time.Now().UnixMilli(), Payload: &pb.SessionEvent_TitleUpdated{TitleUpdated: u}})
	})
}

func (h *Hub) CancelTurn(ctx context.Context, q *pb.CancelTurnRequest) (*pb.CancelTurnResponse, error) {
	id, err := q.GetSessionId(), error(nil)
	var w *receipt
	if err = h.tx(ctx, id, true, func(tx *store.Tx, after *[]func()) error {
		s, err := h.openSession(tx.Reader, id, true)
		if err != nil {
			return err
		}
		if s.Provider == pb.Provider_PROVIDER_CODEX && s.ActiveTurnId != "" && s.ActiveTurnId != q.TurnId {
			return RefusalError(invalid, "active turn id required")
		}
		w = h.issue(after, s.HostId, id, &pb.WorkerCommand{CommandId: "cancel:" + id + ":" + uuid.NewString(), Kind: &pb.WorkerCommand_CancelTurn{CancelTurn: &pb.CancelTurnCommand{SessionId: id, TurnId: q.GetTurnId()}}})
		return nil
	}); err == nil {
		_, err = h.sendAndWait(ctx, w)
	}
	return &pb.CancelTurnResponse{}, err
}

func (h *Hub) CloseSession(ctx context.Context, q *pb.CloseSessionRequest) (*pb.CloseSessionResponse, error) {
	out := new(pb.CloseSessionResponse)
	return out, h.tx(ctx, q.GetSessionId(), true, func(tx *store.Tx, after *[]func()) error {
		ids, err := tx.FenceSubtreeClosing(q.GetSessionId(), q.GetIncludeChildren())
		slices.Sort(ids)
		out.ClosingSessionIds = ids
		for _, id := range ids {
			if err != nil {
				break
			}
			var s *pb.Session
			if s, err = tx.GetSession(id); err == nil {
				h.emit(after, &update{Update: &pb.SubscribeEventsResponse_SessionUpsert{SessionUpsert: s}})
				*after = append(*after, func() { _ = h.queue(s.HostId, stopCmd(id)) })
			}
		}
		return err
	})
}

func (h *Hub) GetDiff(ctx context.Context, q *pb.GetDiffRequest) (*pb.GetDiffResponse, error) {
	r := h.st.Read(ctx)
	if err := h.guard(ctx, r, "", false); err != nil {
		return nil, err
	}
	s, err := r.GetSession(q.GetSessionId())
	if err != nil {
		return nil, mapped(err)
	}
	w := &receipt{host: s.HostId, sessionID: s.SessionId, cmd: &pb.WorkerCommand{CommandId: "diff:" + uuid.NewString(), Kind: &pb.WorkerCommand_ReadDiff{ReadDiff: &pb.ReadDiffCommand{Cwd: cmp.Or(s.WorktreePath, s.Cwd)}}}}
	h.mu.Lock()
	h.submit(w)
	h.mu.Unlock()
	res, err := h.sendAndWait(ctx, w)
	return &pb.GetDiffResponse{Diff: res.GetDiff()}, err
}

// DisplayPercent reserves the endpoints for empty and full balances.
func DisplayPercent(v float64) uint32 {
	if v <= 0 {
		return 0
	}
	if v >= 100 {
		return 100
	}
	return uint32(max(1, min(99, math.Round(v))))
}

// Each account is freshly decoded. All profiles bound to it share this immutable projection.
func projectMeters(a *pb.HostQuotaReport) string {
	slices.SortFunc(a.Meters, func(x, y *pb.QuotaMeter) int { return cmp.Compare(x.Id, y.Id) })
	id, capPercent, tightest := "", 100.0, math.Inf(1)
	for _, m := range a.Meters {
		b, ok := m.GetBalance().GetKind().(*pb.MeterBalance_SharePercent)
		if !ok {
			continue
		}
		v := b.SharePercent
		if a.Provider == pb.Provider_PROVIDER_CLAUDE {
			if m.Id == "7d" {
				capPercent = 2 * v
			} else if m.Id == "fable:7d" {
				m.UsablePercent = nil
				if capPercent < v {
					v, m.UsablePercent = capPercent, new(DisplayPercent(capPercent))
				}
			}
		}
		if v < tightest {
			id, tightest = m.Id, v
		}
	}
	return id
}

// Read durable claims in the transaction. Project them against host liveness under mu.
func (h *Hub) quotaView(r store.Reader, yield func(*pb.ProfileQuota)) (func(), error) {
	bindings, err := r.ListQuotaBindings()
	var accounts []*pb.HostQuotaReport
	if err == nil {
		accounts, err = r.ListQuotaAccounts()
	}
	if err != nil {
		return nil, err
	}
	tightest := make([]string, len(accounts))
	for i, a := range accounts {
		tightest[i] = projectMeters(a)
	}
	slices.SortStableFunc(bindings, func(a, b store.QuotaBinding) int { return cmp.Compare(a.ProfileKey, b.ProfileKey) })
	urls := map[pb.Provider]string{pb.Provider_PROVIDER_CLAUDE: "https://claude.ai/settings/usage", pb.Provider_PROVIDER_CODEX: "https://chatgpt.com/codex/settings/usage"}
	return func() {
		cutoff := time.Now().Add(-24 * time.Hour).UnixMilli()
		for i := 0; i < len(bindings); {
			q := &pb.ProfileQuota{ProfileKey: bindings[i].ProfileKey, Provider: bindings[i].Provider, Label: bindings[i].Label, State: pb.QuotaState_QUOTA_STATE_UNAVAILABLE}
			var account string
			for ; i < len(bindings) && bindings[i].ProfileKey == q.ProfileKey; i++ {
				b := bindings[i]
				if b.AccountId == "" || (b.ObservedAtUnixMs <= cutoff && !h.online(b.HostID)) {
					continue
				}
				if account != "" && (account != b.AccountId || q.Provider != b.Provider) {
					q.State = pb.QuotaState_QUOTA_STATE_ACCOUNT_CONFLICT
				}
				account, q.Provider, q.Label = b.AccountId, b.Provider, b.Label
				q.ConflictHosts = append(q.ConflictHosts, b.HostID)
			}
			q.ManageUrl = urls[q.Provider]
			if q.State != pb.QuotaState_QUOTA_STATE_ACCOUNT_CONFLICT {
				q.ConflictHosts = nil
				if idx := slices.IndexFunc(accounts, func(a *pb.HostQuotaReport) bool {
					return a.Provider == q.Provider && a.AccountId == account && len(a.Meters) > 0
				}); idx >= 0 {
					q.State, q.TightestId, q.Meters = pb.QuotaState_QUOTA_STATE_READY, tightest[idx], accounts[idx].Meters
				}
			}
			yield(q)
		}
	}, nil
}

func (h *Hub) quotas(r store.Reader) (out []*pb.ProfileQuota, err error) {
	view, err := h.quotaView(r, func(q *pb.ProfileQuota) { out = append(out, q) })
	if err == nil {
		h.mu.Lock()
		view()
		h.mu.Unlock()
	}
	return out, err
}

func (h *Hub) publishQuotas(r store.Reader, after *[]func()) error {
	view, err := h.quotaView(r, func(q *pb.ProfileQuota) {
		h.broadcast(&update{Update: &pb.SubscribeEventsResponse_QuotaUpdated{QuotaUpdated: q}})
	})
	if err == nil {
		*after = append(*after, view)
	}
	return err
}

func (h *Hub) GetQuota(ctx context.Context, _ *pb.GetQuotaRequest) (*pb.GetQuotaResponse, error) {
	r := h.st.Read(ctx)
	if err := h.guard(ctx, r, "", false); err != nil {
		return nil, err
	}
	q, err := h.quotas(r)
	return &pb.GetQuotaResponse{Quotas: q}, mapped(err)
}

func (h *Hub) ReportQuota(ctx context.Context, auth string, q *pb.ReportQuotaRequest) (*pb.ReportQuotaResponse, error) {
	return &pb.ReportQuotaResponse{}, mapped(h.write(ctx, func(tx *store.Tx, after *[]func()) error {
		if err := h.fromWorker(auth, q); err != nil {
			return err
		}
		for _, r := range q.Reports {
			if r == nil {
				return store.ErrInvalidState
			}
			err := tx.UpsertQuotaBinding(auth, r)
			if err == nil && r.AccountId != "" {
				err = tx.MergeQuotaAccount(r)
			}
			if err != nil {
				return err
			}
		}
		return h.publishQuotas(tx.Reader, after)
	}))
}
