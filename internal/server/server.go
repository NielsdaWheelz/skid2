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
	"path"
	"reflect"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	rpc "github.com/NielsdaWheelz/skid2/gen/skid/v1/skidv1connect"
	"github.com/NielsdaWheelz/skid2/internal/hub"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

type Config struct {
	AllowedLogins   []string `json:"allowed_logins"`
	TailscaleSocket string   `json:"tailscale_socket"`
}

func UnixTransport(path string) *http.Transport {
	return &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "unix", path)
	}}
}

func DefaultWhoIs(socketPath string) func(context.Context, string) (string, error) {
	client := &http.Client{Timeout: 5 * time.Second, Transport: UnixTransport(cmp.Or(socketPath, os.Getenv("TAILSCALE_SOCKET"), "/var/run/tailscale/tailscaled.sock"))}
	return func(ctx context.Context, addr string) (string, error) {
		location := &url.URL{Scheme: "http", Host: "local-tailscaled.sock", Path: "/localapi/v0/whois", RawQuery: "addr=" + url.QueryEscape(addr)}
		req := &http.Request{Method: http.MethodGet, URL: location}
		res, err := client.Do(req.WithContext(ctx))
		if err != nil {
			return "", err
		}
		defer func() { _ = res.Body.Close() }()
		if res.StatusCode != http.StatusOK {
			return "", errors.New(res.Status)
		}
		var who struct {
			UserProfile struct{ LoginName string }
		}
		err = json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&who)
		return who.UserProfile.LoginName, err
	}
}

// Serve shares a hub across listeners, binding local authorization to Unix sockets.
func Serve(ctx context.Context, h *hub.Hub, cfg Config, listeners ...net.Listener) error {
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	go h.RunQuota(ctx)
	p := new(http.Protocols)
	p.SetHTTP1(true)
	p.SetUnencryptedHTTP2(true)
	handler := newHandler(h, cfg.AllowedLogins, DefaultWhoIs(cfg.TailscaleSocket))
	s := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }, Protocols: p}
	for _, ln := range listeners {
		go func() { stop(s.Serve(ln)) }()
	}
	<-ctx.Done()
	grace, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if s.Shutdown(grace) != nil {
		_ = s.Close()
	}
	return context.Cause(ctx)
}

func newHandler(h *hub.Hub, allowed []string, whoIs func(context.Context, string) (string, error)) http.Handler {
	mux, errs := http.NewServeMux(), connect.NewErrorWriter()
	size := connect.WithReadMaxBytes(16 << 20)
	mux.Handle(rpc.NewSkidServiceHandler(h, size))
	mux.Handle(rpc.NewWorkerServiceHandler(h, size))
	mux.Handle("/mcp", newMCP(h))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.Header.Values("Origin")) != 0 || len(r.Header.Values("Sec-Fetch-Site")) != 0 {
			http.Error(w, "browser origin forbidden", http.StatusForbidden)
			return
		}
		ctx := r.Context()
		if local, _ := ctx.Value(http.LocalAddrContextKey).(net.Addr); local == nil || local.Network() != "unix" {
			login, err := whoIs(ctx, r.RemoteAddr)
			if err != nil || login == "" || !slices.Contains(allowed, login) {
				_ = errs.Write(w, r, hub.RefusalError(pb.RefusalCode_REFUSAL_CODE_UNAUTHENTICATED, "unknown tailnet peer"))
				return
			}
		}
		if sid := r.Header.Get("X-Skid-Session-Id"); sid != "" {
			if strings.HasPrefix(path.Clean(r.URL.Path), "/"+rpc.WorkerServiceName+"/") {
				_ = errs.Write(w, r, hub.RefusalError(pb.RefusalCode_REFUSAL_CODE_PERMISSION_DENIED, "worker request carries a session id"))
				return
			}
			r = r.WithContext(hub.WithSessionID(ctx, sid))
		}
		mux.ServeHTTP(w, r)
	})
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

func addTool[I, O any, P interface {
	*O
	proto.Message
}](s *mcp.Server, name, desc string, call unary[I, O], required ...string) {
	schema, err := jsonschema.For[I](&jsonschema.ForOptions{TypeSchemas: map[reflect.Type]*jsonschema.Schema{reflect.TypeFor[[]byte](): {Type: "string", ContentEncoding: "base64"}}})
	if err != nil {
		panic(err)
	}
	schema.Required = required
	mcp.AddTool(s, &mcp.Tool{Name: name, Description: desc, InputSchema: schema}, func(ctx context.Context, _ *mcp.CallToolRequest, input *I) (*mcp.CallToolResult, any, error) {
		out, err := call(ctx, connect.NewRequest(input))
		if err != nil {
			return nil, nil, err
		}
		data, err := protojson.Marshal(P(out.Msg))
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(data)}}}, nil, err
	})
}

func newMCP(h *hub.Hub) http.Handler {
	s := mcp.NewServer(&mcp.Implementation{Name: "skid", Version: "1"}, nil)
	addTool(s, "spawn_session", "start a session on a host using its profile", h.StartSession, "host_id", "profile_key", "cwd")
	addTool(s, "send_message", "send text or attachments to a session", h.SendMessage, "session_id")
	addTool(s, "list_sessions", "list sessions, hosts and available profiles", h.GetSnapshot)
	addTool(s, "get_events", "read session event history", h.GetEvents, "session_id")
	addTool(s, "answer_interaction", "answer a pending interaction", func(ctx context.Context, a *connect.Request[AnswerInput]) (*connect.Response[pb.AnswerInteractionResponse], error) {
		return a.Msg.Send(ctx, h.AnswerInteraction)
	}, "session_id", "provider_request_id")
	addTool(s, "cancel_turn", "interrupt the current turn", h.CancelTurn, "session_id")
	addTool(s, "close_session", "close a session and optionally its children", h.CloseSession, "session_id")
	addTool(s, "get_quota", "read profile quotas", h.GetQuota)
	addTool(s, "get_diff", "read the diff for a session's working directory", h.GetDiff, "session_id")
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, &mcp.StreamableHTTPOptions{Stateless: true, MaxRequestBodyBytes: 16 << 20})
}
