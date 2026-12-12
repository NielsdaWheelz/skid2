// Package server binds the hub's operations to their authenticated transports.
package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	rpc "github.com/NielsdaWheelz/skid2/gen/skid/v1/skidv1connect"
	"github.com/NielsdaWheelz/skid2/internal/hub"
	"github.com/coder/websocket"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

type WhoIsResult struct{ NodeID, NodeName, Login string }
type Config struct {
	LocalUnix         bool                                               `json:"-"`
	LocalWorkerHostID string                                             `json:"local_worker_host_id"`
	AllowedLogins     []string                                           `json:"allowed_logins"`
	WorkerNodes       map[string]string                                  `json:"worker_nodes"`
	TailscaleSocket   string                                             `json:"tailscale_socket"`
	WhoIs             func(context.Context, string) (WhoIsResult, error) `json:"-"`
}

func UnixTransport(path string) *http.Transport {
	return &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "unix", path)
	}}
}

func DefaultWhoIs(socketPath string) func(context.Context, string) (WhoIsResult, error) {
	client := &http.Client{Timeout: 5 * time.Second, Transport: UnixTransport(cmp.Or(socketPath, os.Getenv("TAILSCALE_SOCKET"), "/var/run/tailscale/tailscaled.sock"))}
	return func(ctx context.Context, addr string) (WhoIsResult, error) {
		req, err := http.NewRequestWithContext(ctx, "GET", "http://local-tailscaled.sock/localapi/v0/whois?addr="+url.QueryEscape(addr), nil)
		var res *http.Response
		if err == nil {
			res, err = client.Do(req)
		}
		if err != nil {
			return WhoIsResult{}, err
		}
		defer func() { _ = res.Body.Close() }()
		if res.StatusCode != http.StatusOK {
			return WhoIsResult{}, errors.New(res.Status)
		}
		var who struct {
			Node struct {
				StableID, Name string
				ID             json.Number
			}
			UserProfile struct{ LoginName string }
		}
		err = json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&who)
		return WhoIsResult{cmp.Or(who.Node.StableID, who.Node.ID.String()), strings.TrimSuffix(who.Node.Name, "."), who.UserProfile.LoginName}, err
	}
}

type workerKey struct{}

func workerID(ctx context.Context) string { id, _ := ctx.Value(workerKey{}).(string); return id }

func (cfg Config) authenticate(h *hub.Hub, r *http.Request, worker bool) (context.Context, error) {
	ctx, host, allowed := r.Context(), cfg.LocalWorkerHostID, cfg.LocalUnix
	unauth := hub.RefusalError(pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED, "unknown tailnet peer")
	if !cfg.LocalUnix {
		who, err := cfg.WhoIs(ctx, r.RemoteAddr)
		if err != nil {
			return nil, unauth
		}
		host = cmp.Or(cfg.WorkerNodes[who.NodeID], cfg.WorkerNodes[strings.TrimSuffix(who.NodeName, ".")])
		allowed = who.Login != "" && slices.Contains(cfg.AllowedLogins, who.Login)
	}
	xToken, bearer := r.Header.Values("X-Skid-Session-Token"), r.Header.Values("Authorization")
	if worker {
		if host == "" || len(xToken) != 0 || len(bearer) != 0 {
			return nil, hub.RefusalError(pb.RefusalCode_REFUSAL_CODE_PERMISSION_DENIED, "unregistered worker node")
		}
		return context.WithValue(ctx, workerKey{}, host), nil
	}
	if len(xToken) != 0 || len(bearer) != 0 {
		if !allowed && host == "" {
			return nil, unauth
		}
		scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		if len(xToken) != 0 {
			token = xToken[0]
		} else if !strings.EqualFold(scheme, "Bearer") {
			token = ""
		}
		if token == "" {
			return nil, hub.RefusalError(pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED, "invalid credentials")
		}
		c, err := h.ResolveSessionToken(ctx, token)
		return hub.WithCaller(ctx, c), err
	}
	if !allowed {
		return nil, unauth
	}
	actor := r.Header.Get("X-Skid-Actor")
	if actor != "jarvis" && actor != "nexus" {
		actor = "human"
	}
	return hub.WithCaller(ctx, hub.Caller{Actor: actor}), nil
}

// Serve shares a hub across listeners, binding local authorization to Unix sockets.
func Serve(ctx context.Context, h *hub.Hub, cfg Config, listeners ...net.Listener) error {
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	for _, ln := range listeners {
		c := cfg
		c.LocalUnix = ln.Addr().Network() == "unix"
		p := new(http.Protocols)
		p.SetHTTP1(true)
		p.SetUnencryptedHTTP2(true)
		s := &http.Server{Handler: NewHandler(h, c), ReadHeaderTimeout: 10 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }, Protocols: p}
		defer func() {
			sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if s.Shutdown(sctx) != nil {
				_ = s.Close()
			}
		}()
		go func() { stop(s.Serve(ln)) }()
	}
	<-ctx.Done()
	return context.Cause(ctx)
}

func NewHandler(h *hub.Hub, cfg Config) http.Handler {
	if cfg.WhoIs == nil {
		cfg.WhoIs = DefaultWhoIs(cfg.TailscaleSocket)
	}
	nodes := make(map[string]string, len(cfg.WorkerNodes))
	for k, v := range cfg.WorkerNodes {
		if k = strings.TrimSuffix(k, "."); k != "" {
			nodes[k] = v
		}
	}
	cfg.WorkerNodes = nodes
	mux, errs := http.NewServeMux(), connect.NewErrorWriter()
	auth := func(worker bool, next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if ctx, err := cfg.authenticate(h, r, worker); err != nil {
				_ = errs.Write(w, r, err)
			} else {
				next.ServeHTTP(w, r.WithContext(ctx))
			}
		})
	}
	size := connect.WithReadMaxBytes(16 << 20)
	path, handler := rpc.NewSkidServiceHandler(service{h}, size)
	mux.Handle(path, auth(false, handler))
	path, handler = rpc.NewWorkerServiceHandler(service{h}, size)
	mux.Handle(path, auth(true, handler))
	mux.Handle("/mcp", auth(false, newMCP(h)))
	for path, worker := range map[string]bool{"GET /v1/shells/{id}/ws": false, "GET /v1/worker/shells/{attach_id}/ws": true} {
		mux.Handle(path, auth(worker, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
				http.Error(w, "websocket upgrade required", http.StatusUpgradeRequired)
				return
			}
			attempted := false
			upgrade := func() (*websocket.Conn, error) { attempted = true; return websocket.Accept(w, r, nil) }
			err := error(nil)
			if worker {
				err = h.CompleteWorkerShell(r.Context(), r.PathValue("attach_id"), workerID(r.Context()), r.Header.Get("Skid-Worker-Boot-Id"), upgrade)
			} else {
				err = h.RelayClientShell(r.Context(), r.PathValue("id"), upgrade)
			}
			if err != nil && !attempted {
				_ = errs.Write(w, r, err)
			}
		})))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.Header.Values("Origin")) != 0 || len(r.Header.Values("Sec-Fetch-Site")) != 0 {
			http.Error(w, "browser origin forbidden", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

type service struct{ h *hub.Hub }

func reply[T any](msg *T, err error) (*connect.Response[T], error) {
	return connect.NewResponse(msg), err
}

func (s service) GetSnapshot(ctx context.Context, q *connect.Request[pb.GetSnapshotRequest]) (*connect.Response[pb.GetSnapshotResponse], error) {
	return reply(s.h.GetSnapshot(ctx, q.Msg))
}
func (s service) StartSession(ctx context.Context, q *connect.Request[pb.StartSessionRequest]) (*connect.Response[pb.StartSessionResponse], error) {
	return reply(s.h.StartSession(ctx, q.Msg))
}
func (s service) SendMessage(ctx context.Context, q *connect.Request[pb.SendMessageRequest]) (*connect.Response[pb.SendMessageResponse], error) {
	return reply(s.h.SendMessage(ctx, q.Msg))
}
func (s service) AnswerInteraction(ctx context.Context, q *connect.Request[pb.AnswerInteractionRequest]) (*connect.Response[pb.AnswerInteractionResponse], error) {
	return reply(s.h.AnswerInteraction(ctx, q.Msg))
}
func (s service) RenameSession(ctx context.Context, q *connect.Request[pb.RenameSessionRequest]) (*connect.Response[pb.RenameSessionResponse], error) {
	return reply(s.h.RenameSession(ctx, q.Msg))
}
func (s service) CancelTurn(ctx context.Context, q *connect.Request[pb.CancelTurnRequest]) (*connect.Response[pb.CancelTurnResponse], error) {
	return reply(s.h.CancelTurn(ctx, q.Msg))
}
func (s service) CloseSession(ctx context.Context, q *connect.Request[pb.CloseSessionRequest]) (*connect.Response[pb.CloseSessionResponse], error) {
	return reply(s.h.CloseSession(ctx, q.Msg))
}
func (s service) OpenShell(ctx context.Context, q *connect.Request[pb.OpenShellRequest]) (*connect.Response[pb.OpenShellResponse], error) {
	return reply(s.h.OpenShell(ctx, q.Msg))
}
func (s service) CloseShell(ctx context.Context, q *connect.Request[pb.CloseShellRequest]) (*connect.Response[pb.CloseShellResponse], error) {
	return reply(s.h.CloseShell(ctx, q.Msg))
}
func (s service) GetEvents(ctx context.Context, q *connect.Request[pb.GetEventsRequest]) (*connect.Response[pb.GetEventsResponse], error) {
	return reply(s.h.GetEvents(ctx, q.Msg))
}
func (s service) GetDiff(ctx context.Context, q *connect.Request[pb.GetDiffRequest]) (*connect.Response[pb.GetDiffResponse], error) {
	return reply(s.h.GetDiff(ctx, q.Msg))
}
func (s service) GetQuota(ctx context.Context, q *connect.Request[pb.GetQuotaRequest]) (*connect.Response[pb.GetQuotaResponse], error) {
	return reply(s.h.GetQuota(ctx, q.Msg))
}
func (s service) MarkRead(ctx context.Context, q *connect.Request[pb.MarkReadRequest]) (*connect.Response[pb.MarkReadResponse], error) {
	return reply(s.h.MarkRead(ctx, q.Msg))
}
func (s service) ReportEvents(ctx context.Context, q *connect.Request[pb.ReportEventsRequest]) (*connect.Response[pb.ReportEventsResponse], error) {
	return reply(s.h.ReportEvents(ctx, workerID(ctx), q.Msg))
}
func (s service) ReportQuota(ctx context.Context, q *connect.Request[pb.ReportQuotaRequest]) (*connect.Response[pb.ReportQuotaResponse], error) {
	return reply(s.h.ReportQuota(ctx, workerID(ctx), q.Msg))
}
func (s service) ReportCommandResult(ctx context.Context, q *connect.Request[pb.ReportCommandResultRequest]) (*connect.Response[pb.ReportCommandResultResponse], error) {
	return reply(s.h.ReportCommandResult(ctx, workerID(ctx), q.Msg))
}
func (s service) SubscribeEvents(ctx context.Context, q *connect.Request[pb.SubscribeEventsRequest], stream *connect.ServerStream[pb.SubscribeEventsResponse]) error {
	return s.h.SubscribeEvents(ctx, q.Msg, stream.Send)
}
func (s service) OpenCommandStream(ctx context.Context, q *connect.Request[pb.OpenCommandStreamRequest], stream *connect.ServerStream[pb.OpenCommandStreamResponse]) error {
	return s.h.OpenCommandStream(ctx, workerID(ctx), q.Msg, stream.Send)
}

type AnswerInput struct {
	SessionID          string              `json:"session_id"`
	ProviderRequestID  string              `json:"provider_request_id"`
	IdempotencyKey     string              `json:"idempotency_key,omitempty"`
	PermissionOptionID string              `json:"permission_option_id,omitempty"`
	QuestionAnswers    map[string][]string `json:"question_answers,omitempty"`
	ApprovePlan        *bool               `json:"approve_plan,omitempty"`
	Cancel             bool                `json:"cancel,omitempty"`
}

func (a *AnswerInput) Request() (*pb.AnswerInteractionRequest, error) {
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
	return &pb.AnswerInteractionRequest{SessionId: a.SessionID, ProviderRequestId: a.ProviderRequestID, IdempotencyKey: a.IdempotencyKey, Answer: choices[0]}, nil
}

func addTool[I any, O proto.Message](s *mcp.Server, name, desc string, req []string, call func(context.Context, *I) (O, error)) {
	schema, _ := jsonschema.For[I](&jsonschema.ForOptions{TypeSchemas: map[reflect.Type]*jsonschema.Schema{reflect.TypeFor[[]byte](): {Type: "string", ContentEncoding: "base64"}}})
	if schema != nil && len(req) > 0 {
		schema.Required = req
	}
	mcp.AddTool(s, &mcp.Tool{Name: name, Description: desc, InputSchema: schema}, func(ctx context.Context, _ *mcp.CallToolRequest, input *I) (*mcp.CallToolResult, any, error) {
		var key *string
		switch q := any(input).(type) {
		case *pb.StartSessionRequest:
			key = &q.IdempotencyKey
		case *pb.SendMessageRequest:
			key = &q.IdempotencyKey
		case *AnswerInput:
			key = &q.IdempotencyKey
		}
		if key != nil && *key == "" {
			id, err := uuid.NewV7()
			if err != nil {
				return nil, nil, err
			}
			*key = id.String()
		}
		out, err := call(ctx, input)
		if err != nil {
			return nil, nil, err
		}
		data, err := protojson.Marshal(out)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(data)}}}, nil, err
	})
}

func newMCP(h *hub.Hub) http.Handler {
	s := mcp.NewServer(&mcp.Implementation{Name: "skid", Version: "1"}, nil)
	addTool(s, "spawn_session", "start a session on a host using its profile", []string{"host_id", "profile_key", "cwd"}, h.StartSession)
	addTool(s, "send_message", "send text or attachments to a session", []string{"session_id"}, h.SendMessage)
	addTool(s, "list_sessions", "list sessions, hosts and available profiles", nil, h.GetSnapshot)
	addTool(s, "get_events", "read session event history", []string{"session_id"}, h.GetEvents)
	addTool(s, "answer_interaction", "answer a pending interaction", []string{"session_id", "provider_request_id"}, func(ctx context.Context, a *AnswerInput) (*pb.AnswerInteractionResponse, error) {
		if q, err := a.Request(); err != nil {
			return nil, err
		} else {
			return h.AnswerInteraction(ctx, q)
		}
	})
	addTool(s, "cancel_turn", "interrupt the current turn", []string{"session_id"}, h.CancelTurn)
	addTool(s, "close_session", "close a session and optionally its children", []string{"session_id"}, h.CloseSession)
	addTool(s, "get_quota", "read profile quotas", nil, h.GetQuota)
	addTool(s, "get_diff", "read the diff for a session's working directory", []string{"session_id"}, h.GetDiff)
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, &mcp.StreamableHTTPOptions{Stateless: true, MaxRequestBodyBytes: 16 << 20})
}
