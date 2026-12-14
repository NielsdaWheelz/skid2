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
	"google.golang.org/protobuf/proto"
)

func TestCLIRequestConstruction(t *testing.T) {
	file := filepath.Join(t.TempDir(), "message.txt")
	if err := os.WriteFile(file, []byte("attached"), 0600); err != nil {
		t.Fatal(err)
	}
	upload := &pb.AttachmentUpload{Filename: "message.txt", MimeType: "text/plain; charset=utf-8", Data: []byte("attached")}
	t.Setenv("SKID_SESSION_ID", "inherited-id")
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
		{"ls", []string{"--all"}, &pb.GetSnapshotRequest{IncludeEnded: true, EndedLimit: 200}},
		{"start", []string{"--host", "mac", "--profile", "p", "--worktree", "--cwd", "/remote", "--title", "named", "--model", "m", "--effort", "high", "--parent", "parent", "--attach", file, "test", "--json"},
			&pb.StartSessionRequest{HostId: "mac", ProfileKey: "p", Cwd: "/remote", CreateWorktree: true, ManualTitle: "named", Model: "m", Effort: "high", ParentId: "parent", Attachments: []*pb.AttachmentUpload{upload}, InitialPrompt: "test --json"}},
		{"send", []string{"s", "--model", "next", "--effort", "low", "--attach", file, "--attach", file, "--", "--json"}, &pb.SendMessageRequest{SessionId: "s", Model: "next", Effort: "low", Text: "--json", Attachments: []*pb.AttachmentUpload{upload, upload}}},
		{"answer", []string{"s", "q", "--reject-plan"}, &pb.AnswerInteractionRequest{SessionId: "s", ProviderRequestId: "q", Answer: &pb.InteractionAnswer{Kind: &pb.InteractionAnswer_ApprovePlan{ApprovePlan: false}}}},
		{"answer", []string{"s", "q", "--answers", `{"weather":["rain","snow"]}`}, &pb.AnswerInteractionRequest{SessionId: "s", ProviderRequestId: "q", Answer: &pb.InteractionAnswer{Kind: &pb.InteractionAnswer_QuestionAnswers{QuestionAnswers: &pb.QuestionAnswerMap{Answers: map[string]*pb.QuestionAnswer{"weather": {Values: []string{"rain", "snow"}}}}}}}},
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
			if got := request.Header().Get("X-Skid-Session-Id"); got != "inherited-id" {
				t.Errorf("session id = %q", got)
			}
			got := request.Any().(proto.Message)
			if !proto.Equal(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

type historyService struct {
	rpc.UnimplementedSkidServiceHandler
	t      *testing.T
	before bool
}

func (s historyService) SubscribeEvents(_ context.Context, q *connect.Request[pb.SubscribeEventsRequest], _ *connect.ServerStream[pb.SubscribeEventsResponse]) error {
	want := &pb.SubscribeEventsRequest{SessionId: "s", AfterSeq: 17}
	if s.before {
		want = &pb.SubscribeEventsRequest{SessionId: "s", BeforeSeq: 20, Limit: 1}
	}
	if !proto.Equal(q.Msg, want) {
		s.t.Errorf("got %v, want %v", q.Msg, want)
	}
	return connect.NewError(connect.CodeAborted, errors.New("subscription observed"))
}

func TestFollowFromHistoryPage(t *testing.T) {
	for _, before := range []bool{false, true} {
		_, handler := rpc.NewSkidServiceHandler(historyService{t: t, before: before})
		srv := httptest.NewUnstartedServer(handler)
		srv.Config.Protocols = new(http.Protocols)
		srv.Config.Protocols.SetUnencryptedHTTP2(true)
		srv.Start()
		args := []string{"events", "s", "--hub", srv.URL, "--follow", "--json"}
		if before {
			args = append(args, "--limit", "1", "--before", "20")
		} else {
			args = append(args, "--after", "17")
		}
		err := run(t.Context(), args)
		srv.Close()
		if connect.CodeOf(err) != connect.CodeAborted {
			t.Fatalf("follow: %v", err)
		}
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
	t.Setenv("CODEX_HOME", dir)
	profiles, err := parseProfiles([]profileConfig{
		{Key: "c", Label: "Codex", Provider: "codex", Binary: "./bin/codex"},
		{Key: "a", Provider: "agy", Home: dir, Binary: "agy"},
	})
	if err != nil || len(profiles) != 2 || profiles[0].Provider != pb.Provider_PROVIDER_CODEX ||
		!filepath.IsAbs(profiles[0].Binary) || profiles[1].Binary != "agy" {
		t.Fatalf("parseProfiles: %+v, %v", profiles, err)
	}
	if _, err := parseProfiles([]profileConfig{{Key: "bad", Provider: "unknown"}}); err == nil {
		t.Fatal("accepted unknown provider")
	}
	duplicate := profileConfig{Key: "alias", Provider: "codex"}
	if _, err := parseProfiles([]profileConfig{duplicate, duplicate}); err == nil {
		t.Fatal("accepted duplicate profile key")
	}
}

func TestMCPHTTP1Peer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 1 || r.URL.Path != "/mcp" {
			t.Errorf("unexpected request %s %s", r.Proto, r.URL.Path)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	client, base := endpoint("", srv.URL, "mcp")
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/mcp", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatal(resp.Status)
	}
}
