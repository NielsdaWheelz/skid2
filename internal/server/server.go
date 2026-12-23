// Package server binds the hub's operations to their authenticated transports.
package server

import (
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	rpc "github.com/NielsdaWheelz/skid2/gen/skid/v1/skidv1connect"
	"github.com/NielsdaWheelz/skid2/internal/hub"
	"github.com/NielsdaWheelz/skid2/internal/store"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

type Config struct {
	AllowedLogins   []string
	TailscaleSocket string
	TLSDomain       string
}

func UnixTransport(path string) *http.Transport {
	return &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "unix", path)
	}}
}

func DefaultWhoIs(socketPath string) func(context.Context, string) (string, error) {
	socketPath = cmp.Or(socketPath, os.Getenv("TAILSCALE_SOCKET"), "/var/run/tailscale/tailscaled.sock")
	client := &http.Client{Transport: UnixTransport(socketPath), Timeout: 5 * time.Second}
	return func(ctx context.Context, addr string) (string, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://local-tailscaled.sock/localapi/v0/whois?addr="+url.QueryEscape(addr), nil)
		if err != nil {
			return "", err
		}
		res, err := client.Do(req)
		if err != nil {
			return "", err
		}
		defer func() { _ = res.Body.Close() }()
		if res.StatusCode == http.StatusNotFound {
			return "", nil
		}
		if res.StatusCode != http.StatusOK {
			return "", errors.New(res.Status)
		}
		data, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		if err != nil {
			return "", err
		}
		var who struct{ UserProfile struct{ LoginName string } }
		err = json.Unmarshal(data, &who)
		return who.UserProfile.LoginName, err
	}
}

func tailscaleTLS(domain, path string) (*tls.Config, func() error) {
	var cached atomic.Pointer[tls.Certificate]
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"h2", "http/1.1"}}
	cfg.GetCertificate = func(chi *tls.ClientHelloInfo) (*tls.Certificate, error) {
		if chi.ServerName != "" && !strings.EqualFold(strings.TrimSuffix(chi.ServerName, "."), domain) {
			return nil, errors.New("unexpected TLS server name")
		}
		return cached.Load(), nil
	}
	return cfg, func() error {
		// Read key and chain from the same atomic publication.
		pair, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		cert, err := tls.X509KeyPair(pair, pair)
		if err == nil {
			cached.Store(&cert)
		}
		return err
	}
}

// Serve shares a hub across listeners, binding local authorization to Unix sockets.
func Serve(ctx context.Context, h *hub.Hub, cfg Config, jarvis net.Listener, listeners ...net.Listener) error {
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	var tlsConfig *tls.Config
	var reload func() error
	var ticks <-chan time.Time
	if domain := strings.TrimSuffix(strings.TrimSpace(cfg.TLSDomain), "."); domain != "" {
		tlsConfig, reload = tailscaleTLS(domain, filepath.Join("/etc/tailscale-certs", domain+".pem"))
		if err := reload(); err != nil {
			return err
		}
		ticks = time.Tick(time.Minute)
	}
	go h.RunQuota(ctx)
	p := new(http.Protocols)
	p.SetHTTP1(true)
	p.SetHTTP2(true)
	p.SetUnencryptedHTTP2(true)
	newServer := func(handler http.Handler) *http.Server {
		return &http.Server{
			Handler: handler, ReadHeaderTimeout: 10 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }, Protocols: p,
			HTTP2: &http.HTTP2Config{SendPingTimeout: 30 * time.Second, PingTimeout: 10 * time.Second, WriteByteTimeout: 15 * time.Second},
		}
	}
	admin := newServer(newHandler(h, cfg.AllowedLogins, DefaultWhoIs(cfg.TailscaleSocket)))
	servers := []*http.Server{admin}
	for _, ln := range listeners {
		if tlsConfig != nil && ln.Addr().Network() != "unix" {
			ln = tls.NewListener(ln, tlsConfig)
		}
		go func() { stop(admin.Serve(ln)) }()
	}
	if jarvis != nil {
		_, handler := rpc.NewSkidServiceHandler(hub.Jarvis{Hub: h}, connect.WithReadMaxBytes(16<<20))
		restricted := newServer(handler)
		servers = append(servers, restricted)
		go func() { stop(restricted.Serve(jarvis)) }()
	}
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
		case <-ticks:
			if err := reload(); err != nil {
				log.Printf("keeping previous tailscale certificate: %v", err)
			}
		}
	}
	grace, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, s := range servers {
		if s.Shutdown(grace) != nil {
			_ = s.Close()
		}
	}
	return context.Cause(ctx)
}

func newHandler(h *hub.Hub, allowed []string, whoIs func(context.Context, string) (string, error)) http.Handler {
	mux, errs := http.NewServeMux(), connect.NewErrorWriter()
	admin := hub.Admin{Hub: h}
	mux.Handle(rpc.NewSkidServiceHandler(admin, connect.WithReadMaxBytes(16<<20)))
	mux.Handle(rpc.NewWorkerServiceHandler(h, connect.WithReadMaxBytes(36<<20)))
	operator := Agent{Client: admin, Subscribe: h.Subscribe}
	tools := operator.MCPServer()
	mux.Handle("/mcp", mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return tools }, &mcp.StreamableHTTPOptions{Stateless: true, MaxRequestBodyBytes: 16 << 20}))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.Header.Values("Origin")) != 0 || len(r.Header.Values("Sec-Fetch-Site")) != 0 {
			http.Error(w, "browser origin forbidden", http.StatusForbidden)
			return
		}
		ctx := r.Context()
		if local, _ := ctx.Value(http.LocalAddrContextKey).(net.Addr); local == nil || local.Network() != "unix" {
			login, err := whoIs(ctx, r.RemoteAddr)
			if err != nil {
				_ = errs.Write(w, r, hub.RefusalError(pb.RefusalCode_REFUSAL_CODE_INTERNAL, "tailnet identity unavailable"))
				return
			}
			if login == "" || !slices.Contains(allowed, login) {
				_ = errs.Write(w, r, hub.RefusalError(pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED, "unknown tailnet peer"))
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
}

type CloseInput struct {
	SessionID       string `json:"session_id"`
	IncludeChildren bool   `json:"include_children,omitempty"`
}

type AnswerInput struct {
	SessionID          string              `json:"session_id"`
	ProviderRequestID  string              `json:"provider_request_id"`
	PermissionOptionID string              `json:"permission_option_id,omitempty"`
	QuestionAnswers    map[string][]string `json:"question_answers,omitempty"`
	ApprovePlan        *bool               `json:"approve_plan,omitempty"`
	Cancel             bool                `json:"cancel,omitempty"`
}

type unary[I, O any] = func(context.Context, *connect.Request[I]) (*connect.Response[O], error)

func (a *AnswerInput) Send(ctx context.Context, answer unary[pb.AnswerInteractionRequest, pb.AnswerInteractionResponse]) (*connect.Response[pb.AnswerInteractionResponse], error) {
	var choices []*pb.InteractionAnswer
	if a.PermissionOptionID != "" {
		choices = append(choices, &pb.InteractionAnswer{Kind: &pb.InteractionAnswer_PermissionOptionId{PermissionOptionId: a.PermissionOptionID}})
	}
	if a.QuestionAnswers != nil {
		answers := &pb.QuestionAnswerMap{Answers: map[string]*pb.QuestionAnswer{}}
		for id, values := range a.QuestionAnswers {
			answers.Answers[id] = &pb.QuestionAnswer{Values: values}
		}
		choices = append(choices, &pb.InteractionAnswer{Kind: &pb.InteractionAnswer_QuestionAnswers{QuestionAnswers: answers}})
	}
	if a.ApprovePlan != nil {
		choices = append(choices, &pb.InteractionAnswer{Kind: &pb.InteractionAnswer_ApprovePlan{ApprovePlan: *a.ApprovePlan}})
	}
	if a.Cancel {
		choices = append(choices, &pb.InteractionAnswer{Kind: &pb.InteractionAnswer_Cancel{Cancel: true}})
	}
	if len(choices) != 1 {
		return nil, hub.RefusalError(pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "provide exactly one answer")
	}
	return answer(ctx, connect.NewRequest(&pb.AnswerInteractionRequest{SessionId: a.SessionID, ProviderRequestId: a.ProviderRequestID, Answer: choices[0]}))
}

func toolSchema[I any](required ...string) *jsonschema.Schema {
	schema, err := jsonschema.For[I](&jsonschema.ForOptions{TypeSchemas: map[reflect.Type]*jsonschema.Schema{reflect.TypeFor[[]byte](): {Type: "string", ContentEncoding: "base64"}}})
	if err != nil {
		panic(err)
	}
	schema.Required = required
	return schema
}

func addTool[I, O any, P interface {
	*O
	proto.Message
}](s *mcp.Server, name, desc string, call unary[I, O], required ...string) {
	schema := toolSchema[I](required...)
	mcp.AddTool(s, &mcp.Tool{Name: name, Description: desc, InputSchema: schema}, func(ctx context.Context, _ *mcp.CallToolRequest, input *I) (*mcp.CallToolResult, any, error) {
		out, err := call(ctx, connect.NewRequest(input))
		if err != nil {
			return nil, nil, err
		}
		data, err := protojson.Marshal(P(out.Msg))
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(data)}}}, nil, err
	})
}

type mcpService interface {
	WithdrawInput(context.Context, *connect.Request[pb.WithdrawInputRequest]) (*connect.Response[pb.WithdrawInputResponse], error)
	DrainQueue(context.Context, *connect.Request[pb.DrainQueueRequest]) (*connect.Response[pb.DrainQueueResponse], error)
	GetInput(context.Context, *connect.Request[pb.GetInputRequest]) (*connect.Response[pb.GetInputResponse], error)
	StartSession(context.Context, *connect.Request[pb.StartSessionRequest]) (*connect.Response[pb.StartSessionResponse], error)
	SendMessage(context.Context, *connect.Request[pb.SendMessageRequest]) (*connect.Response[pb.SendMessageResponse], error)
	GetSnapshot(context.Context, *connect.Request[pb.GetSnapshotRequest]) (*connect.Response[pb.GetSnapshotResponse], error)
	GetEvents(context.Context, *connect.Request[pb.GetEventsRequest]) (*connect.Response[pb.GetEventsResponse], error)
	AnswerInteraction(context.Context, *connect.Request[pb.AnswerInteractionRequest]) (*connect.Response[pb.AnswerInteractionResponse], error)
	CancelTurn(context.Context, *connect.Request[pb.CancelTurnRequest]) (*connect.Response[pb.CancelTurnResponse], error)
	CloseSession(context.Context, *connect.Request[pb.CloseSessionRequest]) (*connect.Response[pb.CloseSessionResponse], error)
	GetQuota(context.Context, *connect.Request[pb.GetQuotaRequest]) (*connect.Response[pb.GetQuotaResponse], error)
	GetDiff(context.Context, *connect.Request[pb.GetDiffRequest]) (*connect.Response[pb.GetDiffResponse], error)
}

type Agent struct {
	Client    mcpService
	ParentID  string
	Subscribe func(context.Context, *pb.SubscribeEventsRequest, func(*pb.SubscribeEventsResponse) error) error
	submitted sync.Map // prompted children for discovery only
}

func NewAgent(client rpc.SkidServiceClient, parentID string) *Agent {
	subscribe := func(ctx context.Context, q *pb.SubscribeEventsRequest, send func(*pb.SubscribeEventsResponse) error) error {
		stream, err := client.SubscribeEvents(ctx, connect.NewRequest(q))
		if err != nil {
			return err
		}
		defer func() { _ = stream.Close() }()
		for err == nil && stream.Receive() {
			err = send(stream.Msg())
		}
		return cmp.Or(err, stream.Err())
	}
	return &Agent{Client: client, ParentID: parentID, Subscribe: subscribe}
}

func (a *Agent) MCPServer() *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "skid", Version: "1"}, &mcp.ServerOptions{
		Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}},
	})
	a.addTools(s)
	if a.ParentID != "" {
		return s
	}
	h := a.Client
	mcp.AddTool(s, &mcp.Tool{Name: "spawn_session", Description: "start a session on a host using its profile", InputSchema: toolSchema[pb.StartSessionRequest]("host_id", "profile_key", "cwd")},
		func(ctx context.Context, _ *mcp.CallToolRequest, q *pb.StartSessionRequest) (*mcp.CallToolResult, any, error) {
			if q.InitialPrompt != "" || len(q.Attachments) > 0 {
				q.InputId = submissionID(q.InputId)
			}
			res, err := h.StartSession(ctx, connect.NewRequest(q))
			if err != nil {
				return nil, nil, submissionError(q.InputId, err)
			}
			data, err := protojson.Marshal(res.Msg.Session)
			out := map[string]any{"session": json.RawMessage(data)}
			if q.InputId != "" {
				out["input_id"], out["state"] = q.InputId, res.Msg.InputState.String()
			}
			return nil, out, err
		})
	mcp.AddTool(s, &mcp.Tool{Name: "send_message", Description: "send text or attachments. mode defaults to steer (expected_turn_id targets an active turn, empty starts or wakes). queue waits for idle.", InputSchema: toolSchema[sendInput]("session_id")},
		func(ctx context.Context, _ *mcp.CallToolRequest, in sendInput) (*mcp.CallToolResult, any, error) {
			q := &pb.SendMessageRequest{SessionId: in.SessionID, InputId: submissionID(in.InputID), Text: in.Text, Attachments: in.Attachments, Model: in.Model, Effort: in.Effort}
			switch in.Mode {
			case "", "steer":
				q.Dispatch = &pb.SendMessageRequest_SteerTurnId{SteerTurnId: in.ExpectedTurnID}
			case "queue":
				if in.ExpectedTurnID != "" {
					return nil, nil, errors.New("queue cannot target a turn")
				}
				q.Dispatch = &pb.SendMessageRequest_Queue{Queue: &emptypb.Empty{}}
			default:
				return nil, nil, errors.New("mode must be steer or queue")
			}
			res, err := h.SendMessage(ctx, connect.NewRequest(q))
			if err != nil {
				return nil, nil, submissionError(q.InputId, err)
			}
			return nil, map[string]string{"input_id": q.InputId, "state": res.Msg.State.String()}, nil
		})
	addTool(s, "list_sessions", "list sessions, hosts and available profiles", h.GetSnapshot)
	addTool(s, "get_events", "read session event history", h.GetEvents, "session_id")
	addTool(s, "answer_interaction", "answer a pending interaction", func(ctx context.Context, a *connect.Request[AnswerInput]) (*connect.Response[pb.AnswerInteractionResponse], error) {
		return a.Msg.Send(ctx, h.AnswerInteraction)
	}, "session_id", "provider_request_id")
	addTool(s, "cancel_turn", "interrupt the current turn", h.CancelTurn, "session_id")
	addTool(s, "close_session", "close a session and optionally its children", func(ctx context.Context, q *connect.Request[CloseInput]) (*connect.Response[pb.CloseSessionResponse], error) {
		return h.CloseSession(ctx, connect.NewRequest(&pb.CloseSessionRequest{SessionId: q.Msg.SessionID, IncludeChildren: q.Msg.IncludeChildren}))
	}, "session_id")
	addTool(s, "get_quota", "read profile quotas", h.GetQuota)
	addTool(s, "get_diff", "read the diff for a session's working directory", h.GetDiff, "session_id")
	return s
}

const DefaultWait = 55 * time.Second

type sendInput struct {
	SessionID      string                 `json:"session_id"`
	InputID        string                 `json:"input_id,omitempty"`
	Text           string                 `json:"text,omitempty"`
	Attachments    []*pb.AttachmentUpload `json:"attachments,omitempty"`
	Model          string                 `json:"model,omitempty"`
	Effort         *string                `json:"effort,omitempty"`
	Mode           string                 `json:"mode,omitempty"`
	ExpectedTurnID string                 `json:"expected_turn_id,omitempty"`
}

func submissionID(raw string) string {
	if raw == "" {
		return uuid.NewString()
	}
	if u, err := uuid.Parse(raw); err == nil {
		return u.String()
	}
	return raw // leave validation to the hub
}

func submissionError(id string, err error) error {
	if id != "" && !hub.IsProvenRefusal(err) {
		return fmt.Errorf("input_id=%s: %w", id, err)
	}
	return err
}

type completion struct {
	SessionID string `json:"session_id"`
	TurnID    string `json:"turn_id"`
	OK        bool   `json:"ok"`
	Answer    string `json:"answer"`
}

type waitResult struct {
	InputIDs   map[string]string `json:"input_ids,omitempty"`
	Done       []completion      `json:"done"`
	NeedsInput []string          `json:"needs_input"`
	Pending    []string          `json:"pending"`
}

func fullSnapshot() *pb.GetSnapshotRequest {
	return &pb.GetSnapshotRequest{IncludeEnded: true, EndedLimit: math.MaxInt32}
}

func session(snap *pb.GetSnapshotResponse, id string) *pb.Session {
	for _, s := range snap.Sessions {
		if s.SessionId == id {
			return s
		}
	}
	return nil
}

// A pre-v6 session has no input rows. Its last exit identifies the run
// to search even if an older run's receipt arrived later.
func legacyTurn(child *pb.Session, events []*pb.SessionEvent) (int64, string) {
	inc := child.Incarnation
	if child.Phase >= pb.SessionPhase_SESSION_PHASE_ENDED {
		for _, e := range slices.Backward(events) {
			if e.Seq == inc {
				inc = e.Incarnation
				break
			}
		}
	}
	for _, e := range slices.Backward(events) {
		if e.Incarnation == inc && e.ScopeId == "" && e.WorkerSeq > 0 && e.TurnId != "" {
			return inc, e.TurnId
		}
	}
	return inc, ""
}

// A resync replaces the snapshot, never a resolved input pin or the deadline.
func (a *Agent) WaitChildren(ctx context.Context, ids []string, inputIDs map[string]string, all bool, timeout time.Duration) (waitResult, error) {
	out := waitResult{Done: []completion{}, NeedsInput: []string{}, Pending: []string{}, InputIDs: map[string]string{}}
	pending := make(map[string]struct{}, len(ids))
	add := func(id string) {
		pending[id] = struct{}{}
		if pin := inputIDs[id]; pin != "" {
			out.InputIDs[id] = pin
		}
	}
	discover := len(ids) == 0
	for _, id := range ids {
		add(id)
	}
	if discover {
		a.submitted.Range(func(key, _ any) bool { add(key.(string)); return true })
	}
	q := &pb.SubscribeEventsRequest{Snapshot: fullSnapshot()}
	if !discover && len(pending) == 1 {
		for id := range pending {
			q.SessionId = id
		}
	}

	streamCtx := ctx
	var deadline time.Time
	if timeout > 0 {
		var cancel context.CancelFunc
		deadline = time.Now().Add(min(timeout, 300*time.Second))
		streamCtx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	resync := errors.New("resync")
	receive := func(frame *pb.SubscribeEventsResponse) error {
		if frame.GetResyncRequired() != nil {
			return resync
		}
		snap := frame.GetSnapshot()
		changed := snap.GetSessions()
		if discover && snap != nil {
			for _, child := range changed {
				if child.ParentId == a.ParentID && child.ClientLaunchKey == "" && child.Phase < pb.SessionPhase_SESSION_PHASE_ENDED {
					add(child.SessionId)
				}
			}
			discover = false
		}
		if child := frame.GetSessionUpsert(); child != nil {
			changed = []*pb.Session{child}
		}
		missing := len(pending)
		for _, child := range changed {
			id := child.SessionId
			if _, wanted := pending[id]; !wanted {
				continue
			}
			missing--
			if a.ParentID != "" && child.ParentId != a.ParentID {
				return fmt.Errorf("%q is not a child", id)
			}
			pin := out.InputIDs[id]
			res, err := a.Client.GetInput(streamCtx, connect.NewRequest(&pb.GetInputRequest{SessionId: id, InputId: pin}))
			var input *pb.GetInputResponse
			if err == nil {
				input = res.Msg
				out.InputIDs[id] = input.InputId
			} else if pin != "" || connect.CodeOf(err) != connect.CodeNotFound {
				return err
			}
			switch state := input.GetState(); state {
			case pb.InputState_INPUT_STATE_WITHDRAWN, pb.InputState_INPUT_STATE_REFUSED, pb.InputState_INPUT_STATE_UNKNOWN:
				out.Done = append(out.Done, completion{SessionID: id, Answer: strings.TrimSpace(state.String() + " " + input.RefusalReason)})
			case pb.InputState_INPUT_STATE_QUEUED, pb.InputState_INPUT_STATE_DISPATCHED:
				inSnap := slices.ContainsFunc(child.PendingInputs, func(p *pb.PendingInput) bool { return p.InputId == input.InputId && p.State == state })
				if !inSnap {
					continue
				}
				if state == pb.InputState_INPUT_STATE_QUEUED && (child.Phase >= pb.SessionPhase_SESSION_PHASE_ENDED ||
					child.Phase == pb.SessionPhase_SESSION_PHASE_IDLE && !slices.ContainsFunc(child.PendingInputs, func(p *pb.PendingInput) bool { return p.State == pb.InputState_INPUT_STATE_DISPATCHED })) {
					out.Done = append(out.Done, completion{SessionID: id, Answer: strings.TrimSpace("queued input parked " + child.EndReason)})
				} else if child.Phase == pb.SessionPhase_SESSION_PHASE_AWAITING_INTERACTION {
					out.NeedsInput = append(out.NeedsInput, id)
				} else {
					continue
				}
			default: // taken or no input rows yet
				inc, turnID := input.GetIncarnation(), input.GetTurnId()
				history, err := a.Client.GetEvents(streamCtx, connect.NewRequest(&pb.GetEventsRequest{SessionId: id, AfterSeq: inc, Limit: math.MaxInt32}))
				if err != nil {
					return err
				}
				events := history.Msg.Events
				if input == nil {
					inc, turnID = legacyTurn(child, events)
				}
				if done := store.TurnResult(events, inc, turnID); done != nil {
					out.Done = append(out.Done, completion{id, turnID, done.OK, done.Answer})
				} else {
					if child.Phase != pb.SessionPhase_SESSION_PHASE_AWAITING_INTERACTION {
						continue
					}
					if input != nil {
						// The old ask may already have been answered before a
						// newer steer was taken on this very same turn.
						if child.Incarnation != inc || child.ActiveTurnId != turnID {
							continue
						}
						fresh, err := a.Client.GetSnapshot(streamCtx, connect.NewRequest(&pb.GetSnapshotRequest{}))
						if err != nil {
							return err
						}
						if cur := session(fresh.Msg, id); cur.GetPhase() != pb.SessionPhase_SESSION_PHASE_AWAITING_INTERACTION || cur.Incarnation != inc || cur.ActiveTurnId != turnID {
							continue
						}
					}
					out.NeedsInput = append(out.NeedsInput, id)
				}
			}
			delete(pending, id)
		}
		if snap != nil && missing > 0 {
			return errors.New("session not found")
		}
		if timeout <= 0 || len(out.NeedsInput) > 0 || len(pending) == 0 || !all && len(out.Done) > 0 {
			return io.EOF
		}
		return nil
	}
	for {
		err := a.Subscribe(streamCtx, q, receive)
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		// Connect truncates the wire timeout to milliseconds, so the hub can expire first.
		if err == io.EOF || streamCtx.Err() == context.DeadlineExceeded ||
			timeout > 0 && connect.CodeOf(err) == connect.CodeDeadlineExceeded && time.Until(deadline) < time.Millisecond {
			break
		}
		if err != resync {
			return out, cmp.Or(err, io.ErrUnexpectedEOF)
		}
	}
	for id := range pending {
		out.Pending = append(out.Pending, id)
	}
	slices.Sort(out.Pending)
	return out, nil
}

type delegateInput struct {
	Mode      string  `json:"mode,omitempty"`
	Profile   string  `json:"profile,omitempty"`
	Prompt    string  `json:"prompt"`
	SessionID string  `json:"session_id,omitempty"`
	Host      string  `json:"host,omitempty"`
	Cwd       string  `json:"cwd,omitempty"`
	Model     string  `json:"model,omitempty"`
	Effort    *string `json:"effort,omitempty"`
	Title     string  `json:"title,omitempty"`
	Worktree  bool    `json:"worktree,omitempty"`
	WaitS     int     `json:"wait_s,omitempty"`
}

func catalog(snap *pb.GetSnapshotResponse) string {
	var choices []string
	for _, host := range snap.Hosts {
		if !host.Online {
			continue
		}
		for _, p := range host.Profiles {
			if p.UnavailableReason != "" {
				continue
			}
			var models []string
			for _, m := range p.Models {
				models = append(models, m.Id)
			}
			choices = append(choices, fmt.Sprintf("host=%s profile=%s models=%v", host.HostId, p.Key, models))
		}
	}
	slices.Sort(choices)
	return strings.Join(choices, "\n")
}

func (a *Agent) delegate(ctx context.Context, in delegateInput) (any, error) {
	res, err := a.Client.GetSnapshot(ctx, connect.NewRequest(fullSnapshot()))
	if err != nil {
		return nil, err
	}
	snap, id := res.Msg, in.SessionID
	if in.Mode != "" && in.Mode != "steer" && in.Mode != "queue" {
		return nil, errors.New("mode must be steer or queue")
	}
	var inputID string
	var state pb.InputState
	if id != "" || in.Prompt != "" {
		inputID = uuid.NewString()
	}
	if id == "" {
		parent := session(snap, a.ParentID)
		q := &pb.StartSessionRequest{ParentId: a.ParentID, HostId: cmp.Or(in.Host, parent.GetHostId()),
			Cwd: cmp.Or(in.Cwd, parent.GetWorktreePath(), parent.GetCwd()), ProfileKey: in.Profile,
			InputId: inputID, InitialPrompt: in.Prompt, Model: in.Model, ManualTitle: in.Title, CreateWorktree: in.Worktree}
		if in.Effort != nil {
			q.Effort = *in.Effort
		}
		var start *connect.Response[pb.StartSessionResponse]
		start, err = a.Client.StartSession(ctx, connect.NewRequest(q))
		if err == nil {
			id, state = start.Msg.Session.SessionId, start.Msg.InputState
		}
	} else {
		child := session(snap, id)
		if child == nil || a.ParentID != "" && child.ParentId != a.ParentID {
			return nil, fmt.Errorf("%q is not a child", id)
		}
		in.Profile = cmp.Or(in.Profile, child.ProfileKey)
		if in.Profile != child.ProfileKey {
			return nil, fmt.Errorf("child uses profile %q\n%s", child.ProfileKey, catalog(snap))
		}
		q := &pb.SendMessageRequest{SessionId: id, InputId: inputID, Text: in.Prompt, Model: in.Model, Effort: in.Effort}
		if in.Mode == "steer" || (in.Mode == "" && child.Phase >= pb.SessionPhase_SESSION_PHASE_ENDED) {
			q.Dispatch = &pb.SendMessageRequest_SteerTurnId{SteerTurnId: child.ActiveTurnId}
		} else {
			q.Dispatch = &pb.SendMessageRequest_Queue{Queue: &emptypb.Empty{}}
		}
		var send *connect.Response[pb.SendMessageResponse]
		send, err = a.Client.SendMessage(ctx, connect.NewRequest(q))
		if err == nil {
			state = send.Msg.State
		}
	}
	if id != "" && inputID != "" && (err == nil || !hub.IsProvenRefusal(err)) {
		a.submitted.Store(id, struct{}{})
	}
	if err != nil {
		if connect.CodeOf(err) == connect.CodeInvalidArgument {
			err = fmt.Errorf("%w\n%s", err, catalog(snap))
		}
		return nil, submissionError(inputID, err)
	}
	if inputID == "" {
		return map[string]string{"session_id": id}, nil
	}
	if in.WaitS > 0 {
		out, err := a.WaitChildren(ctx, []string{id}, map[string]string{id: inputID}, true, time.Duration(min(in.WaitS, 300))*time.Second)
		if err != nil {
			return nil, fmt.Errorf("session_id=%s input_id=%s: %w", id, inputID, err)
		}
		return out, nil
	}
	return map[string]string{"session_id": id, "input_id": inputID, "state": state.String()}, nil
}

type waitInput struct {
	InputIDs   map[string]string `json:"input_ids,omitempty"`
	SessionIDs []string          `json:"session_ids,omitempty"`
	WaitAll    *bool             `json:"wait_all,omitempty"`
	WaitS      *int              `json:"wait_s,omitempty"`
}

func (a *Agent) addTools(s *mcp.Server) {
	mcp.AddTool(s, &mcp.Tool{Name: "delegate", Description: "start a child or send a follow-up by session_id. follow-ups queue by default. use mode steer to interject. set wait_s to wait for this input."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in delegateInput) (*mcp.CallToolResult, any, error) {
			out, err := a.delegate(ctx, in)
			return nil, out, err
		})
	mcp.AddTool(s, &mcp.Tool{Name: "wait", Description: "wait for all children or the first completion. returns early on input requests. wait_s defaults to 55 (0–300)."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in waitInput) (*mcp.CallToolResult, waitResult, error) {
			timeout := DefaultWait
			if in.WaitS != nil {
				timeout = time.Duration(max(0, min(*in.WaitS, 300))) * time.Second
			}
			out, err := a.WaitChildren(ctx, in.SessionIDs, in.InputIDs, in.WaitAll == nil || *in.WaitAll, timeout)
			return nil, out, err
		})
	descendant := func(ctx context.Context, id string) error {
		if a.ParentID == "" {
			return nil
		}
		res, err := a.Client.GetSnapshot(ctx, connect.NewRequest(fullSnapshot()))
		if err != nil {
			return err
		}
		for child := session(res.Msg, id); child != nil; child = session(res.Msg, child.ParentId) {
			if child.ParentId == a.ParentID {
				return nil
			}
		}
		return fmt.Errorf("%q is not a descendant", id)
	}
	addTool(s, "close", "close a descendant and optionally its subtree", func(ctx context.Context, q *connect.Request[CloseInput]) (*connect.Response[pb.CloseSessionResponse], error) {
		if err := descendant(ctx, q.Msg.SessionID); err != nil {
			return nil, err
		}
		return a.Client.CloseSession(ctx, connect.NewRequest(&pb.CloseSessionRequest{SessionId: q.Msg.SessionID, IncludeChildren: q.Msg.IncludeChildren}))
	}, "session_id")
	getInput := func(ctx context.Context, q *connect.Request[pb.GetInputRequest]) (*connect.Response[pb.GetInputResponse], error) {
		r, err := a.Client.GetInput(ctx, q)
		if err != nil {
			return nil, err
		}
		if err := descendant(ctx, r.Msg.SessionId); err != nil {
			return nil, err
		}
		return r, nil
	}
	addTool(s, "get_input", "look up an input by input_id, or the latest input by session_id", getInput)
	addTool(s, "withdraw_input", "withdraw a queued input and return its payload", func(ctx context.Context, q *connect.Request[pb.WithdrawInputRequest]) (*connect.Response[pb.WithdrawInputResponse], error) {
		if a.ParentID != "" {
			if _, err := getInput(ctx, connect.NewRequest(&pb.GetInputRequest{InputId: q.Msg.InputId})); err != nil {
				return nil, err
			}
		}
		return a.Client.WithdrawInput(ctx, q)
	}, "input_id")
	addTool(s, "drain_queue", "dispatch the oldest queued input, waking a dormant session if needed", func(ctx context.Context, q *connect.Request[pb.DrainQueueRequest]) (*connect.Response[pb.DrainQueueResponse], error) {
		if err := descendant(ctx, q.Msg.SessionId); err != nil {
			return nil, err
		}
		return a.Client.DrainQueue(ctx, q)
	}, "session_id")

	// The SDK returns a fresh list of shared tool pointers. Only edit a copy.
	s.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			result, err := next(ctx, method, req)
			list, ok := result.(*mcp.ListToolsResult)
			if !ok || err != nil {
				return result, err
			}
			res, err := a.Client.GetSnapshot(ctx, connect.NewRequest(&pb.GetSnapshotRequest{}))
			if err != nil {
				return nil, err
			}
			choices := catalog(res.Msg)
			for i, tool := range list.Tools {
				if tool.Name == "delegate" {
					updated := *tool
					updated.Description += "\n" + choices
					list.Tools[i] = &updated
				}
			}
			return result, nil
		}
	})
}
