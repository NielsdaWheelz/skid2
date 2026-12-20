package hub

import (
	"context"

	"connectrpc.com/connect"
	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	rpc "github.com/NielsdaWheelz/skid2/gen/skid/v1/skidv1connect"
)

// Admin serves the ordinary hub RPCs. Only the Jarvis socket takes launch keys.
type Admin struct{ *Hub }

func (Admin) GetSession(ctx context.Context, req *connect.Request[pb.GetSessionRequest]) (*connect.Response[pb.GetSessionResponse], error) {
	return rpc.UnimplementedSkidServiceHandler{}.GetSession(ctx, req)
}

// Jarvis exposes only the operations defined here. Never promote Hub's methods.
type Jarvis struct {
	rpc.UnimplementedSkidServiceHandler
	Hub *Hub
}

func (j Jarvis) GetSnapshot(context.Context, *connect.Request[pb.GetSnapshotRequest]) (*connect.Response[pb.GetSnapshotResponse], error) {
	j.Hub.mu.Lock()
	defer j.Hub.mu.Unlock()
	return connect.NewResponse(&pb.GetSnapshotResponse{Hosts: j.Hub.hostInfo()}), nil
}

func (j Jarvis) StartSession(ctx context.Context, req *connect.Request[pb.StartSessionRequest]) (*connect.Response[pb.StartSessionResponse], error) {
	if req.Msg.ClientLaunchKey == "" || req.Msg.ParentId != "" {
		return nil, RefusalError(pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "expected a launch key and no parent")
	}
	return j.Hub.startSession(ctx, req.Msg)
}

func (j Jarvis) GetSession(ctx context.Context, req *connect.Request[pb.GetSessionRequest]) (*connect.Response[pb.GetSessionResponse], error) {
	if req.Msg.ClientLaunchKey == "" {
		return nil, RefusalError(pb.RefusalCode_REFUSAL_CODE_INVALID_ARGUMENT, "missing launch key")
	}
	s, err := j.Hub.st.Read(ctx).SessionByLaunchKey(req.Msg.ClientLaunchKey)
	return connect.NewResponse(&pb.GetSessionResponse{Session: s}), mapped(err)
}

func (j Jarvis) GetEvents(ctx context.Context, req *connect.Request[pb.GetEventsRequest]) (*connect.Response[pb.GetEventsResponse], error) {
	if err := j.Hub.st.Read(ctx).RequireJarvis(req.Msg.SessionId); err != nil {
		return nil, mapped(err)
	}
	return j.Hub.GetEvents(ctx, req)
}

func (j Jarvis) CancelTurn(ctx context.Context, req *connect.Request[pb.CancelTurnRequest]) (*connect.Response[pb.CancelTurnResponse], error) {
	return j.Hub.cancelTurn(ctx, req.Msg, true)
}

func (j Jarvis) CloseSession(ctx context.Context, req *connect.Request[pb.CloseSessionRequest]) (*connect.Response[pb.CloseSessionResponse], error) {
	return j.Hub.closeSession(ctx, req.Msg, true)
}

func (j Jarvis) SendMessage(ctx context.Context, req *connect.Request[pb.SendMessageRequest]) (*connect.Response[pb.SendMessageResponse], error) {
	return j.Hub.sendMessage(ctx, req.Msg, true)
}

func (j Jarvis) WithdrawInput(ctx context.Context, req *connect.Request[pb.WithdrawInputRequest]) (*connect.Response[pb.WithdrawInputResponse], error) {
	return j.Hub.withdrawInput(ctx, req.Msg, true)
}

func (j Jarvis) DrainQueue(ctx context.Context, req *connect.Request[pb.DrainQueueRequest]) (*connect.Response[pb.DrainQueueResponse], error) {
	return j.Hub.drainQueue(ctx, req.Msg, true)
}

func (j Jarvis) GetInput(ctx context.Context, req *connect.Request[pb.GetInputRequest]) (*connect.Response[pb.GetInputResponse], error) {
	return j.Hub.getInput(ctx, req.Msg, true)
}
