// Package hub serializes commits, worker routing and publication under one
// mutex. Streams send immutable frames outside it. A disconnected command
// stream never causes a prompt to be replayed.
package hub

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	"github.com/NielsdaWheelz/skid2/internal/store"
	"github.com/NielsdaWheelz/skid2/internal/wire"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
)

const (
	invalid  = pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT
	denied   = pb.RefusalCode_REFUSAL_CODE_PERMISSION_DENIED
	offline  = pb.RefusalCode_REFUSAL_CODE_HOST_OFFLINE
	staleAsk = pb.RefusalCode_REFUSAL_CODE_INTERACTION_NOT_PENDING
	unauth   = pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED
)

func RefusalError(code pb.RefusalCode, msg string) *connect.Error {
	status := map[pb.RefusalCode]connect.Code{
		invalid: connect.CodeInvalidArgument, denied: connect.CodePermissionDenied, offline: connect.CodeUnavailable, unauth: connect.CodeUnauthenticated,
		pb.RefusalCode_REFUSAL_CODE_NOT_FOUND: connect.CodeNotFound, pb.RefusalCode_REFUSAL_CODE_INTERNAL: connect.CodeInternal,
		pb.RefusalCode_REFUSAL_CODE_LIMIT_EXCEEDED: connect.CodeResourceExhausted,
	}
	err := connect.NewError(cmp.Or(status[code], connect.CodeFailedPrecondition), errors.New(msg))
	if d, e := connect.NewErrorDetail(&pb.RefusalDetail{Code: code, Message: msg}); e == nil {
		err.AddDetail(d)
	}
	return err
}
func mapped(err error) error {
	if err == nil {
		return nil
	}
	code := map[error]pb.RefusalCode{
		store.ErrNotFound: pb.RefusalCode_REFUSAL_CODE_NOT_FOUND, store.ErrOwner: denied, store.ErrInvalid: invalid,
		store.ErrBusy: invalid, store.ErrConflict: invalid, store.ErrPending: staleAsk,
		store.ErrClosing: pb.RefusalCode_REFUSAL_CODE_SESSION_CLOSING, store.ErrEnded: pb.RefusalCode_REFUSAL_CODE_SESSION_ENDED,
		store.ErrChildren: pb.RefusalCode_REFUSAL_CODE_HAS_CHILDREN,
	}[err]
	if code != 0 {
		return RefusalError(code, err.Error())
	}
	return err
}

type host struct {
	info     *pb.HostInfo
	boot     int64
	commands chan []*pb.WorkerCommand
	done     chan struct{}
}
type owner struct {
	host        string
	run, maxSeq int64
	jarvis      bool
}
type waiter struct {
	node       *host
	openingSeq int64
	result     chan *pb.ReplyRequest
	profile    string // probe only
}
type account struct {
	provider pb.Provider
	key      string
}
type Hub struct {
	mu      sync.Mutex
	st      *store.Store
	hosts   map[string]*host
	owners  map[string]owner
	waiters map[string]*waiter
	subs    map[chan *pb.WatchResponse]bool
	changed chan struct{}
	usage   map[account]*pb.UsageReading
}

// Client binds identity at listener construction, never from request data.
type Client struct {
	*Hub
	Jarvis bool
}

func New(st *store.Store) *Hub {
	return &Hub{st: st, hosts: map[string]*host{}, owners: map[string]owner{}, waiters: map[string]*waiter{},
		subs: map[chan *pb.WatchResponse]bool{}, changed: make(chan struct{}), usage: map[account]*pb.UsageReading{}}
}

func (n *host) online() bool { return n != nil && n.info.Online }
func (n *host) push(cmd *pb.WorkerCommand) {
	var batch []*pb.WorkerCommand
	select {
	case batch = <-n.commands:
	default:
	}
	n.commands <- append(batch, cmd)
}
func (n *host) stop(id string, run int64) {
	if n.online() {
		n.push(&pb.WorkerCommand{Kind: &pb.WorkerCommand_StopSession{StopSession: &pb.StopSessionCommand{SessionId: id, Run: run}}})
	}
}
func (n *host) profile(key string) *pb.ProfileInfo {
	for _, p := range n.info.Profiles {
		if p.Key == key {
			return p
		}
	}
	return nil
}

func (h *Hub) broadcast(u *pb.WatchResponse, jarvis bool) {
	for ch, j := range h.subs {
		if (u.GetSessionUpsert() != nil || u.GetEvent() != nil) && j != jarvis {
			continue
		}
		select {
		case ch <- u:
		default:
			delete(h.subs, ch)
			close(ch)
		}
	}
}
func upsert(s *pb.Session) *pb.WatchResponse {
	return &pb.WatchResponse{Update: &pb.WatchResponse_SessionUpsert{SessionUpsert: s}}
}
func hostFrame(n *host) *pb.WatchResponse {
	return &pb.WatchResponse{Update: &pb.WatchResponse_HostUpdated{HostUpdated: n.info}}
}
func (h *Hub) publish(c store.Change) {
	s := c.Session
	if s == nil {
		return
	}
	for _, e := range c.Events {
		h.broadcast(&pb.WatchResponse{Update: &pb.WatchResponse_Event{Event: e}}, s.LaunchKey != "")
	}
	h.broadcast(upsert(s), s.LaunchKey != "")
	if s.Lifecycle >= store.Ended {
		delete(h.owners, s.SessionId)
	}
	close(h.changed)
	h.changed = make(chan struct{})
}

func (c Client) Watch(ctx context.Context, req *connect.Request[pb.WatchRequest], stream *connect.ServerStream[pb.WatchResponse]) error {
	return c.watch(ctx, req.Msg.EndedLimit, stream.Send)
}
func (c Client) watch(ctx context.Context, limit uint32, send func(*pb.WatchResponse) error) error {
	ch := make(chan *pb.WatchResponse, 256)
	c.mu.Lock()
	var frames []*pb.WatchResponse
	for _, n := range c.hosts {
		frames = append(frames, hostFrame(n))
	}
	for a, r := range c.usage {
		frames = append(frames, usageFrame(a, r))
	}
	err := c.st.ReadTx(ctx, func(t *store.Tx) error {
		for _, s := range t.Sessions(c.Jarvis, limit) {
			frames = append(frames, upsert(s))
		}
		frames = append(frames, &pb.WatchResponse{Update: &pb.WatchResponse_SnapshotReady{SnapshotReady: &pb.SnapshotReady{LatestSeq: t.LatestSeq()}}})
		return nil
	})
	if err == nil {
		c.subs[ch] = c.Jarvis
	}
	c.mu.Unlock()
	if err != nil {
		return err
	}
	defer func() { c.mu.Lock(); delete(c.subs, ch); c.mu.Unlock() }()
	for _, u := range frames {
		if err := send(u); err != nil {
			return err
		}
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case u, ok := <-ch:
			if !ok {
				return send(&pb.WatchResponse{Update: &pb.WatchResponse_ResyncRequired{ResyncRequired: &pb.ResyncRequired{}}})
			}
			if err := send(u); err != nil {
				return err
			}
		}
	}
}

func (c Client) Lookup(ctx context.Context, r *connect.Request[pb.LookupRequest]) (*connect.Response[pb.LookupResponse], error) {
	out := new(pb.LookupResponse)
	err := c.st.ReadTx(ctx, func(t *store.Tx) error {
		id := r.Msg.GetSessionId()
		if key := r.Msg.GetLaunchKey(); key != "" {
			if !c.Jarvis {
				return store.ErrOwner
			}
			id = t.ByKey(key)
		} else if id == "" {
			return store.ErrInvalid
		}
		out.Session = t.Owned(id, c.Jarvis)
		return nil
	})
	return connect.NewResponse(out), mapped(err)
}
func (c Client) History(ctx context.Context, r *connect.Request[pb.HistoryRequest]) (*connect.Response[pb.HistoryResponse], error) {
	q, out := r.Msg, new(pb.HistoryResponse)
	err := c.st.ReadTx(ctx, func(t *store.Tx) error {
		t.Owned(q.SessionId, c.Jarvis)
		out.Events, out.HasMore = t.ListEvents(q.SessionId, q.AfterSeq, q.BeforeSeq, q.Limit)
		return nil
	})
	return connect.NewResponse(out), mapped(err)
}

func prompt(q *pb.SubmitRequest, jarvis bool) (*pb.MessageEvent, *pb.SendInput, error) {
	id, err := uuid.Parse(q.SubmissionId)
	if err != nil || id.String() != q.SubmissionId || q.GetNew() == nil && q.GetSession() == "" ||
		(q.GetNew().GetLaunchKey() != "") != (jarvis && q.GetNew() != nil) || !wire.IDs(q.Model, q.GetEffort()) ||
		len(q.Prompt) > wire.Body || strings.TrimSpace(q.Prompt) == "" && len(q.Attachments) == 0 || len(q.Attachments) > 8 {
		return nil, nil, RefusalError(invalid, "invalid submission identity, target or prompt")
	}
	m := &pb.MessageEvent{Text: q.Prompt}
	input := &pb.SendInput{SubmissionId: q.SubmissionId, Prompt: q.Prompt, Model: q.Model, Effort: q.Effort}
	left := 12 << 20
	for _, a := range q.Attachments {
		if a == nil || len(a.Data) > left || strings.ContainsAny(a.Filename, "/\\") || !wire.IDs(a.MimeType) {
			return nil, nil, RefusalError(invalid, "invalid attachment")
		}
		left -= len(a.Data)
		upload := proto.CloneOf(a)
		upload.Filename = wire.Title(a.Filename)
		input.Attachments = append(input.Attachments, upload)
		m.Attachments = append(m.Attachments, &pb.AttachmentMeta{Filename: upload.Filename, MimeType: a.MimeType, SizeBytes: int64(len(a.Data)), Sha256: fmt.Sprintf("%x", sha256.Sum256(a.Data))})
	}
	return m, input, nil
}

func (c Client) Submit(ctx context.Context, r *connect.Request[pb.SubmitRequest]) (*connect.Response[pb.SubmitResponse], error) {
	q := r.Msg
	m, input, err := prompt(q, c.Jarvis)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var out *pb.SubmitResponse
	var cmd *pb.WorkerCommand
	err = c.st.WriteTx(ctx, func(t *store.Tx) error {
		if out = t.Recover(q, c.Jarvis); out != nil {
			return nil
		}
		n := q.GetNew()
		var s *pb.Session
		var hostID, key string
		if n != nil {
			if !wire.IDs(n.HostId, n.ProfileKey, n.LaunchKey) || !filepath.IsAbs(n.Cwd) || len(n.Cwd) > wire.Path ||
				n.ManualTitle != wire.Title(n.ManualTitle) || c.Jarvis && n.ParentId != "" {
				return store.ErrInvalid
			}
			hostID, key = n.HostId, n.ProfileKey
		} else {
			s = t.Owned(q.GetSession(), c.Jarvis)
			hostID, key = s.HostId, s.ProfileKey
			if s.Lifecycle == store.Closing {
				return store.ErrClosing
			}
		}
		node := c.hosts[hostID]
		if !node.online() {
			return RefusalError(offline, hostID)
		}
		start := n != nil || s.Lifecycle != store.Active
		if start {
			p := node.profile(key)
			if p == nil || p.UnavailableReason != "" || s != nil && p.Provider != s.Provider {
				return RefusalError(invalid, "original profile unavailable")
			}
			if n != nil {
				s = t.Birth(q, p.Provider)
			} else {
				t.Wake(s)
			}
		} else if s.NativeId == "" || s.ActiveTurnId != "" || s.Waiting || s.UnconfirmedSubmissionId != "" {
			return store.ErrBusy
		}
		cmd = new(pb.WorkerCommand)
		if start {
			cmd.Kind = &pb.WorkerCommand_StartRun{StartRun: &pb.StartRunCommand{SessionId: s.SessionId, Run: s.Run, ProfileKey: key, Cwd: s.Cwd,
				Model: s.Model, Effort: s.Effort, ResumeNativeId: s.NativeId, DisableControl: c.Jarvis, Initial: input}}
		} else {
			cmd.Kind = &pb.WorkerCommand_SendInput{SendInput: &pb.SendInputCommand{SessionId: s.SessionId, Run: s.Run, Input: input}}
		}
		out = &pb.SubmitResponse{Session: t.Admit(s, q, m), SubmissionId: q.SubmissionId, SubmissionState: pb.SubmissionState_SUBMISSION_STATE_UNCONFIRMED}
		return nil
	})
	if err != nil {
		return nil, mapped(err)
	}
	if cmd != nil {
		s := out.Session
		if cmd.GetStartRun() != nil {
			c.owners[s.SessionId] = owner{host: s.HostId, run: s.Run, jarvis: c.Jarvis}
		}
		c.hosts[s.HostId].push(cmd)
		c.publish(store.Change{Session: s})
	}
	return connect.NewResponse(out), nil
}

func (c Client) Wait(ctx context.Context, r *connect.Request[pb.WaitRequest]) (*connect.Response[pb.WaitResponse], error) {
	q := r.Msg
	if c.Jarvis && q.ParentId != "" {
		return nil, mapped(store.ErrOwner)
	}
	timeout := time.NewTimer(time.Duration(q.TimeoutMs) * time.Millisecond)
	defer timeout.Stop()
	for {
		c.mu.Lock()
		changed := c.changed
		c.mu.Unlock()
		out := new(pb.WaitResponse)
		pending, ask := 0, false
		err := c.st.ReadTx(ctx, func(t *store.Tx) error {
			for _, id := range q.SubmissionIds {
				o := t.Outcome(id, q.ParentId, c.Jarvis)
				out.Outcomes = append(out.Outcomes, o)
				if o.TurnOutcome == pb.TurnOutcome_TURN_OUTCOME_PENDING {
					pending++
				}
				ask = ask || o.TurnOutcome == pb.TurnOutcome_TURN_OUTCOME_NEEDS_INPUT
			}
			return nil
		})
		if err != nil {
			return nil, mapped(err)
		}
		if ask || pending == 0 || !q.WaitAll && pending < len(out.Outcomes) || q.TimeoutMs <= 0 {
			return connect.NewResponse(out), nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timeout.C:
			return connect.NewResponse(out), nil
		case <-changed:
		}
	}
}

func (c Client) Rename(ctx context.Context, r *connect.Request[pb.RenameRequest]) (*connect.Response[pb.RenameResponse], error) {
	if c.Jarvis {
		return nil, mapped(store.ErrOwner)
	}
	if wire.Title(r.Msg.ManualTitle) != r.Msg.ManualTitle {
		return nil, mapped(store.ErrInvalid)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var s *pb.Session
	err := c.st.WriteTx(ctx, func(t *store.Tx) error { s = t.Rename(r.Msg.SessionId, r.Msg.ManualTitle); return nil })
	if err == nil {
		c.publish(store.Change{Session: s})
	}
	return connect.NewResponse(&pb.RenameResponse{}), mapped(err)
}

func (c Client) Close(ctx context.Context, r *connect.Request[pb.CloseRequest]) (*connect.Response[pb.CloseResponse], error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var changed, stops []*pb.Session
	err := c.st.WriteTx(ctx, func(t *store.Tx) error { changed, stops = t.CloseTree(r.Msg, c.Jarvis); return nil })
	if err != nil {
		return nil, mapped(err)
	}
	for _, s := range stops {
		c.hosts[s.HostId].stop(s.SessionId, s.Run)
	}
	for _, s := range changed {
		c.publish(store.Change{Session: s})
	}
	return connect.NewResponse(&pb.CloseResponse{}), nil
}

func (h *Hub) register(ctx context.Context, q *pb.OpenRequest) (*host, error) {
	if q.HostId == "" || !wire.IDs(q.HostId, q.MachineId) || len(q.Profiles) > wire.Profiles {
		return nil, mapped(store.ErrInvalid)
	}
	n := &host{boot: q.BootGen, commands: make(chan []*pb.WorkerCommand, 1), done: make(chan struct{}),
		info: &pb.HostInfo{HostId: q.HostId, Online: true, MachineId: q.MachineId}}
	for _, p := range q.Profiles {
		if n.profile(p.GetKey()) != nil || wire.NormalizeProfile(p) != nil {
			return nil, mapped(store.ErrInvalid)
		}
		n.info.Profiles = append(n.info.Profiles, p)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	prev := h.hosts[q.HostId]
	if prev != nil && q.BootGen < prev.boot {
		return nil, RefusalError(denied, "stale worker boot")
	}
	live := map[string]int64{}
	for _, r := range q.LiveRuns {
		live[r.SessionId] = max(live[r.SessionId], r.Run)
	}
	retained := map[string]owner{}
	var exits []store.Change
	err := h.st.WriteTx(ctx, func(t *store.Tx) error {
		for _, id := range t.Live(q.HostId) {
			s := t.Session(id)
			if run, ok := live[id]; !ok || run != s.Run {
				e := &pb.SessionEvent{SessionId: id, Run: s.Run, TsUnixMs: time.Now().UnixMilli(),
					Payload: &pb.SessionEvent_SessionExited{SessionExited: &pb.SessionExitedEvent{Reason: "worker disconnected"}}}
				exits = append(exits, t.Local(e))
				continue
			}
			seq := t.MaxWorkerSeq(id, s.Run)
			if o := h.owners[id]; o.run == s.Run {
				seq = max(seq, o.maxSeq)
			}
			retained[id] = owner{q.HostId, s.Run, seq, s.LaunchKey != ""}
			if s.Lifecycle == store.Active {
				delete(live, id)
			}
		}
		return nil
	})
	if err != nil {
		return nil, mapped(err)
	}
	if prev.online() {
		close(prev.done)
	}
	h.hosts[q.HostId] = n
	for _, c := range exits {
		h.publish(c)
	}
	for id, o := range retained {
		h.owners[id] = o
	}
	for _, r := range q.LiveRuns {
		if run, ok := live[r.SessionId]; ok && run == r.Run {
			n.stop(r.SessionId, r.Run)
			delete(live, r.SessionId)
		} else if o, ok := retained[r.SessionId]; !ok || o.run != r.Run {
			n.stop(r.SessionId, r.Run)
		}
	}
	h.catalog(n)
	h.probe(n)
	return n, nil
}

func (h *Hub) disconnect(n *host) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.hosts[n.info.HostId] != n {
		return
	}
	close(n.done)
	n.info = proto.CloneOf(n.info)
	n.info.Online = false
	h.catalog(n)
}
func (h *Hub) Open(ctx context.Context, r *connect.Request[pb.OpenRequest], stream *connect.ServerStream[pb.OpenResponse]) error {
	n, err := h.register(ctx, r.Msg)
	if err != nil {
		return err
	}
	defer h.disconnect(n)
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
				if err := stream.Send(&pb.OpenResponse{Command: cmd}); err != nil {
					return err
				}
			}
		}
	}
}

func (h *Hub) Report(ctx context.Context, r *connect.Request[pb.ReportRequest]) (*connect.Response[pb.ReportResponse], error) {
	q := r.Msg
	if len(q.Events) == 0 {
		return nil, mapped(store.ErrInvalid)
	}
	id, run := q.Events[0].GetSessionId(), q.Events[0].GetRun()
	var durable, partials []*pb.SessionEvent
	for _, e := range q.Events {
		if e == nil || e.SessionId != id || e.Run != run {
			return nil, mapped(store.ErrInvalid)
		}
		if m := e.GetMessage(); m != nil && m.PartialOffset != nil {
			partials = append(partials, e)
		} else {
			durable = append(durable, e)
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	n := h.hosts[q.HostId]
	if n != nil && n.boot != q.BootGen {
		return connect.NewResponse(&pb.ReportResponse{Fenced: true}), nil
	}
	if !n.online() {
		return nil, RefusalError(offline, q.HostId)
	}
	o, owned := h.owners[id]
	if owned && o.host != q.HostId {
		return nil, mapped(store.ErrOwner)
	}
	var change store.Change
	if len(durable) > 0 {
		err := h.st.WriteTx(ctx, func(t *store.Tx) error { change = t.Report(q.HostId, durable); return nil })
		if err != nil {
			return nil, mapped(err)
		}
		h.publish(change)
		for _, e := range durable {
			o.maxSeq = max(o.maxSeq, e.WorkerSeq)
		}
	}
	if owned && o.run == run && change.Session.GetLifecycle() < store.Ended {
		for _, e := range partials {
			if change.Fenced || e.WorkerSeq <= o.maxSeq {
				continue
			}
			o.maxSeq = e.WorkerSeq
			v := proto.CloneOf(e)
			v.Seq, v.WorkerSeq = 0, 0
			h.broadcast(&pb.WatchResponse{Update: &pb.WatchResponse_Event{Event: v}}, o.jarvis)
		}
		h.owners[id] = o
	} else if len(durable) == 0 {
		if !owned {
			err := h.st.ReadTx(ctx, func(t *store.Tx) error {
				if t.Session(id).HostId != q.HostId {
					return store.ErrOwner
				}
				return nil
			})
			if err != nil {
				return nil, mapped(err)
			}
		}
		change.Fenced = true
	}
	return connect.NewResponse(&pb.ReportResponse{Fenced: change.Fenced}), nil
}

func (h *Hub) Reply(_ context.Context, r *connect.Request[pb.ReplyRequest]) (*connect.Response[pb.ReplyResponse], error) {
	q := r.Msg
	h.mu.Lock()
	defer h.mu.Unlock()
	n := h.hosts[q.HostId]
	if n != nil && n.boot != q.BootGen {
		return nil, RefusalError(denied, "stale worker boot")
	}
	if !n.online() {
		return nil, RefusalError(offline, q.HostId)
	}
	if w := h.waiters[q.CommandId]; w != nil {
		if w.node != n {
			return nil, mapped(store.ErrOwner)
		}
		if w.profile != "" {
			delete(h.waiters, q.CommandId)
			if p := q.GetProbe(); p != nil {
				return connect.NewResponse(&pb.ReplyResponse{}), h.reading(n, w.profile, p)
			}
		} else {
			select {
			case w.result <- q:
			default:
			}
		}
	}
	return connect.NewResponse(&pb.ReplyResponse{}), nil
}

func (c Client) Cancel(ctx context.Context, r *connect.Request[pb.CancelRequest]) (*connect.Response[pb.CancelResponse], error) {
	_, err := c.control(ctx, r.Msg.SessionId, &pb.WorkerCommand{Kind: &pb.WorkerCommand_CancelTurn{
		CancelTurn: &pb.CancelTurnCommand{SessionId: r.Msg.SessionId, TurnId: r.Msg.TurnId}}})
	return connect.NewResponse(&pb.CancelResponse{}), err
}
func (c Client) Answer(ctx context.Context, r *connect.Request[pb.AnswerRequest]) (*connect.Response[pb.AnswerResponse], error) {
	if c.Jarvis {
		return nil, mapped(store.ErrOwner)
	}
	q := r.Msg
	if q.Answer.GetKind() == nil {
		return nil, mapped(store.ErrInvalid)
	}
	_, err := c.control(context.WithoutCancel(ctx), q.SessionId, &pb.WorkerCommand{Kind: &pb.WorkerCommand_AnswerInteraction{
		AnswerInteraction: &pb.AnswerInteractionCommand{SessionId: q.SessionId, RequestId: q.RequestId, Answer: q.Answer}}})
	return connect.NewResponse(&pb.AnswerResponse{}), err
}
func (c Client) Diff(ctx context.Context, r *connect.Request[pb.DiffRequest]) (*connect.Response[pb.DiffResponse], error) {
	if c.Jarvis {
		return nil, mapped(store.ErrOwner)
	}
	if len(r.Msg.Path) > wire.Path {
		return nil, mapped(store.ErrInvalid)
	}
	res, err := c.control(ctx, r.Msg.SessionId, &pb.WorkerCommand{Kind: &pb.WorkerCommand_ReadDiff{
		ReadDiff: &pb.ReadDiffCommand{Path: r.Msg.Path, FilesOnly: r.Msg.FilesOnly}}})
	return connect.NewResponse(&pb.DiffResponse{Diff: res.GetDiff()}), err
}

func (c Client) control(ctx context.Context, id string, cmd *pb.WorkerCommand) (*pb.ReplyRequest, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	w := &waiter{result: make(chan *pb.ReplyRequest, 1)}
	answer := cmd.GetAnswerInteraction()
	err := c.st.ReadTx(ctx, func(t *store.Tx) error {
		s := t.Owned(id, c.Jarvis)
		w.node = c.hosts[s.HostId]
		if !w.node.online() {
			return RefusalError(offline, s.HostId)
		}
		if diff := cmd.GetReadDiff(); diff != nil {
			diff.Cwd = s.Cwd
			return nil
		}
		if s.Lifecycle == store.Closing {
			return store.ErrClosing
		}
		if s.Lifecycle != store.Active {
			return store.ErrEnded
		}
		if answer != nil {
			answer.Run = s.Run
			w.openingSeq = t.Opening(id, answer.RequestId)
			if w.openingSeq == 0 {
				return store.ErrPending
			}
			for _, other := range c.waiters {
				if other.openingSeq == w.openingSeq {
					return store.ErrPending
				}
			}
		} else {
			cancel := cmd.GetCancelTurn()
			cancel.Run = s.Run
			cancel.TurnId = cmp.Or(cancel.TurnId, s.ActiveTurnId, s.UnconfirmedSubmissionId)
			if cancel.TurnId == "" {
				return store.ErrInvalid
			}
		}
		return nil
	})
	if err != nil {
		return nil, mapped(err)
	}
	cmd.CommandId = uuid.NewString()
	c.waiters[cmd.CommandId] = w
	defer delete(c.waiters, cmd.CommandId)
	w.node.push(cmd)
	c.mu.Unlock()
	var result *pb.ReplyRequest
	select {
	case result = <-w.result:
	case <-ctx.Done():
		err = ctx.Err()
	case <-w.node.done:
		err = RefusalError(offline, id)
	case <-time.After(12 * time.Second):
		err = RefusalError(pb.RefusalCode_REFUSAL_CODE_PROVIDER_ERROR, "worker command timed out")
	}
	c.mu.Lock()
	if result == nil {
		select {
		case result = <-w.result:
		default:
			return nil, err
		}
	}
	failure := result.Error
	if answer != nil && (failure == nil || failure.Code == staleAsk) {
		var change store.Change
		err = c.st.WriteTx(ctx, func(t *store.Tx) error {
			if failure != nil {
				if t.Clear(id, answer.RequestId) {
					change.Session = t.Session(id)
				}
				return nil
			}
			opening := t.Event(w.openingSeq)
			if opening.Run != t.CurrentRun(id) {
				return store.ErrEnded
			}
			event := &pb.InteractionResolvedEvent{ProviderRequestId: answer.RequestId, Disposition: disposition(opening.GetInteractionOpened(), answer.Answer)}
			change = t.Local(&pb.SessionEvent{SessionId: id, Run: opening.Run, TurnId: opening.TurnId, TsUnixMs: time.Now().UnixMilli(),
				Payload: &pb.SessionEvent_InteractionResolved{InteractionResolved: event}})
			return nil
		})
		if err != nil {
			return nil, mapped(err)
		}
		c.publish(change)
	}
	if failure != nil {
		return nil, RefusalError(failure.Code, failure.Message)
	}
	return result, nil
}

func disposition(i *pb.Interaction, a *pb.InteractionAnswer) pb.InteractionDisposition {
	switch {
	case a.GetCancel():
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

func usageFrame(a account, r *pb.UsageReading) *pb.WatchResponse {
	if r != nil {
		r = proto.CloneOf(r)
		now := time.Now().UnixMilli()
		for _, w := range []**pb.QuotaWindow{&r.Week, &r.FiveHour, &r.Fable} {
			if at := (*w).GetResetsAtUnixMs(); at > 0 && at <= now {
				*w = nil
			}
		}
	}
	u := &pb.UsageAccount{Provider: a.provider, ProfileKey: a.key, Reading: r}
	return &pb.WatchResponse{Update: &pb.WatchResponse_UsageUpdated{UsageUpdated: u}}
}
func (h *Hub) catalog(n *host) {
	h.broadcast(hostFrame(n), false)
	available := map[account]bool{}
	for _, node := range h.hosts {
		for _, p := range node.info.Profiles {
			a := account{p.Provider, p.Key}
			available[a] = available[a] || node.online() && p.UnavailableReason == ""
		}
	}
	for a, r := range h.usage {
		if ok, exists := available[a]; !exists {
			delete(h.usage, a)
		} else if !ok && r != nil {
			h.usage[a] = nil
			h.broadcast(usageFrame(a, nil), false)
		}
	}
	for a := range available {
		if _, ok := h.usage[a]; !ok {
			h.usage[a] = nil
			h.broadcast(usageFrame(a, nil), false)
		}
	}
}
func (h *Hub) reading(n *host, key string, q *pb.ProbeResult) error {
	info := proto.CloneOf(n.info)
	for _, p := range info.Profiles {
		if p.Key != key {
			continue
		}
		if q.ModelsErr == nil {
			p.Models = q.Models
		}
		switch {
		case q.ModelsErr.GetCode() == unauth:
			p.UnavailableReason = cmp.Or(q.ModelsErr.Message, "sign in required")
		case q.UsageErr.GetCode() == unauth:
			p.UnavailableReason = cmp.Or(q.UsageErr.Message, "sign in required")
		case q.ModelsErr == nil && q.UsageErr == nil:
			p.UnavailableReason = ""
		}
		if err := wire.NormalizeProfile(p); err != nil {
			return RefusalError(invalid, err.Error())
		}
		n.info = info
		h.catalog(n)
		if q.UsageErr == nil && p.UnavailableReason == "" {
			a := account{p.Provider, key}
			h.usage[a] = q.Usage
			h.broadcast(usageFrame(a, q.Usage), false)
		}
	}
	return nil
}
func (h *Hub) probe(n *host) {
	for id, w := range h.waiters {
		if w.profile != "" && w.node.info.HostId == n.info.HostId {
			delete(h.waiters, id)
		}
	}
	for _, p := range n.info.Profiles {
		id := uuid.NewString()
		h.waiters[id] = &waiter{node: n, profile: p.Key}
		n.push(&pb.WorkerCommand{CommandId: id, Kind: &pb.WorkerCommand_ProbeProfile{ProbeProfile: p.Key}})
	}
}
func (h *Hub) RunQuota(ctx context.Context) {
	h.runQuota(ctx, 5*time.Minute)
}

func (h *Hub) runQuota(ctx context.Context, interval time.Duration) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			h.mu.Lock()
			for _, n := range h.hosts {
				if n.online() {
					h.probe(n)
				}
			}
			h.mu.Unlock()
		}
	}
}
