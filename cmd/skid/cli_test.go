package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"connectrpc.com/connect"
	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	rpc "github.com/NielsdaWheelz/skid2/gen/skid/v1/skidv1connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
)

func TestCLIRequestConstruction(t *testing.T) {
	file := filepath.Join(t.TempDir(), "message.txt")
	if err := os.WriteFile(file, []byte("attached"), 0600); err != nil {
		t.Fatal(err)
	}
	upload := &pb.AttachmentUpload{Filename: "message.txt", MimeType: "text/plain; charset=utf-8", Data: []byte("attached")}
	t.Setenv("SKID_SESSION_TOKEN", "inherited-token")
	received := make(chan connect.AnyRequest, 1)
	capture := connect.UnaryInterceptorFunc(func(connect.UnaryFunc) connect.UnaryFunc {
		return func(_ context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			received <- req
			return nil, connect.NewError(connect.CodeAborted, errors.New("captured request"))
		}
	})
	mux := http.NewServeMux()
	mux.Handle(rpc.NewSkidServiceHandler(rpc.UnimplementedSkidServiceHandler{}, connect.WithInterceptors(capture)))
	srv := httptest.NewUnstartedServer(mux)
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	t.Cleanup(srv.Close)
	for _, tc := range []struct {
		command string
		args    []string
		want    proto.Message
	}{
		{"start", []string{"--host", "mac", "--profile", "p", "--worktree", "--cwd", "/remote", "--title", "named", "--model", "m", "--effort", "high", "--resume", "native", "--parent", "parent", "--key", "retry", "--attach", file, "test", "--json"},
			&pb.StartSessionRequest{IdempotencyKey: "retry", HostId: "mac", ProfileKey: "p", Cwd: "/remote", CreateWorktree: true, ManualTitle: "named", Model: "m", Effort: "high", ResumeNativeId: "native", ParentId: "parent", Attachments: []*pb.AttachmentUpload{upload}, InitialPrompt: "test --json"}},
		{"send", []string{"s", "--key", "k", "--attach", file, "--attach", file, "--", "--json"}, &pb.SendMessageRequest{SessionId: "s", IdempotencyKey: "k", Text: "--json", Attachments: []*pb.AttachmentUpload{upload, upload}}},
		{"answer", []string{"s", "q", "--reject-plan", "--key", "k"}, &pb.AnswerInteractionRequest{SessionId: "s", ProviderRequestId: "q", IdempotencyKey: "k", Answer: &pb.InteractionAnswer{Kind: &pb.InteractionAnswer_ApprovePlan{ApprovePlan: false}}}},
		{"answer", []string{"s", "q", "--answers", `{"weather":["rain","snow"]}`, "--key", "k"}, &pb.AnswerInteractionRequest{SessionId: "s", ProviderRequestId: "q", IdempotencyKey: "k", Answer: &pb.InteractionAnswer{Kind: &pb.InteractionAnswer_QuestionAnswers{QuestionAnswers: &pb.QuestionAnswerMap{Answers: map[string]*pb.QuestionAnswer{"weather": {Values: []string{"rain", "snow"}}}}}}}},
		{"events", []string{"s", "--after", "4", "--before", "12", "--limit", "8"}, &pb.GetEventsRequest{SessionId: "s", AfterSeq: 4, BeforeSeq: 12, Limit: 8}},
		{"cancel", []string{"s", "t"}, &pb.CancelTurnRequest{SessionId: "s", TurnId: "t"}},
		{"close", []string{"s", "--children"}, &pb.CloseSessionRequest{SessionId: "s", IncludeChildren: true}},
		{"rename", []string{"s"}, &pb.RenameSessionRequest{SessionId: "s"}},
		{"send", []string{"s", "hello"}, &pb.SendMessageRequest{SessionId: "s", Text: "hello"}},
	} {
		t.Run(tc.command, func(t *testing.T) {
			args := append([]string{"--hub", srv.URL, tc.command}, tc.args...)
			if err := run(t.Context(), args); connect.CodeOf(err) != connect.CodeAborted {
				t.Fatalf("%v: %v", args, err)
			}
			request := <-received
			if got := request.Header().Get("Authorization"); got != "Bearer inherited-token" {
				t.Errorf("authorization = %q", got)
			}
			got := request.Any().(proto.Message)
			if want, ok := tc.want.(*pb.SendMessageRequest); ok && want.IdempotencyKey == "" {
				send, ok := got.(*pb.SendMessageRequest)
				if !ok {
					t.Fatalf("got %T, expected SendMessage", got)
				}
				id, err := uuid.Parse(send.IdempotencyKey)
				if err != nil || id.Version() != 7 {
					t.Fatalf("invalid generated key %q", send.IdempotencyKey)
				}
				send.IdempotencyKey = ""
			}
			if !proto.Equal(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

type historyService struct {
	rpc.UnimplementedSkidServiceHandler
	t *testing.T
}

func (s historyService) GetEvents(_ context.Context, q *connect.Request[pb.GetEventsRequest]) (*connect.Response[pb.GetEventsResponse], error) {
	if q.Msg.BeforeSeq != 20 || q.Msg.Limit != 1 || q.Msg.SessionId != "s" {
		s.t.Errorf("wrong history page: %v", q.Msg)
	}
	return connect.NewResponse(&pb.GetEventsResponse{Events: []*pb.SessionEvent{{SessionId: "s", Seq: 17}}}), nil
}

func (s historyService) SubscribeEvents(_ context.Context, q *connect.Request[pb.SubscribeEventsRequest], _ *connect.ServerStream[pb.SubscribeEventsResponse]) error {
	if q.Msg.AfterSeq != 17 || q.Msg.SessionId != "s" {
		s.t.Errorf("wrong follow cursor: %v", q.Msg)
	}
	return connect.NewError(connect.CodeAborted, errors.New("subscription observed"))
}

func TestFollowFromHistoryPage(t *testing.T) {
	_, handler := rpc.NewSkidServiceHandler(historyService{t: t})
	srv := httptest.NewUnstartedServer(handler)
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	defer srv.Close()
	err := run(t.Context(), []string{"events", "s", "--hub", srv.URL, "--limit", "1", "--before", "20", "--follow", "--json"})
	if connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("follow: %v", err)
	}
}

func TestCLIHardening(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("XDG_CACHE_HOME", "")
	if err := run(t.Context(), []string{"--hub", "http://127.0.0.1:1", "ls"}); err == nil {
		t.Fatal("expected dial error, got nil")
	}
	dir := t.TempDir()
	small := filepath.Join(dir, "small.txt")
	if err := os.WriteFile(small, []byte("ok"), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"--hub", "http://127.0.0.1:1", "send", "s"}
	for range 9 {
		args = append(args, "--attach", small)
	}
	if err := run(t.Context(), append(args, "hi")); err == nil || err.Error() != "invalid value \""+small+"\" for flag -attach: at most 8 attachments allowed" {
		t.Fatalf("9 attachments: %v", err)
	}
	big := filepath.Join(dir, "big.bin")
	if err := os.WriteFile(big, make([]byte, (12<<20)+1), 0600); err != nil {
		t.Fatal(err)
	}
	if err := run(t.Context(), []string{"--hub", "http://127.0.0.1:1", "send", "s", "--attach", big, "hi"}); err == nil || err.Error() != "invalid value \""+big+"\" for flag -attach: attachments exceed 12 MiB" {
		t.Fatalf("oversized attachment: %v", err)
	}
	profiles, err := parseProfiles([]profileConfig{{Key: "c", Label: "Codex", Provider: "codex"}})
	if err != nil || len(profiles) != 1 || profiles[0].Provider != pb.Provider_PROVIDER_CODEX {
		t.Fatalf("parseProfiles: %+v, %v", profiles, err)
	}
	if _, err := parseProfiles([]profileConfig{{Key: "bad", Provider: "unknown"}}); err == nil {
		t.Fatal("accepted unknown provider")
	}
}
