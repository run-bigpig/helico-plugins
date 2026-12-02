package plugin

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/hashicorp/go-plugin"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pluginv1 "github.com/run-bigpig/helico-plugins/sdk/plugin/v1"
)

type Client struct {
	rpc    pluginv1.NativePluginClient
	broker *plugin.GRPCBroker
}

func (c *Client) Handshake(ctx context.Context, features []string) (Identity, error) {
	response, err := c.rpc.Handshake(ctx, &pluginv1.HandshakeRequest{ProtocolVersion: Version, Features: features})
	if err != nil {
		return Identity{}, err
	}
	if response.GetProtocolVersion() != Version {
		return Identity{}, errors.New("native plugin reported an incompatible protocol")
	}
	return Identity{ID: response.GetId(), Version: response.GetVersion(), Sources: response.GetSources(), Pages: response.GetPages(), Tools: response.GetTools()}, nil
}

func (c *Client) Invoke(ctx context.Context, op pluginv1.Operation, params json.RawMessage, host Host) (json.RawMessage, error) {
	if len(params) > MaxInput || !json.Valid(params) {
		return nil, errors.New("invalid native plugin parameters")
	}
	request := &pluginv1.Invocation{Operation: op, ParamsJson: params}
	if host != nil {
		request.CallbackId = c.broker.NextId()
		go c.broker.AcceptAndServe(request.CallbackId, func(options []grpc.ServerOption) *grpc.Server {
			options = append(options, grpc.MaxRecvMsgSize(MaxInput), grpc.MaxSendMsgSize(MaxInput))
			server := grpc.NewServer(options...)
			pluginv1.RegisterHostCallbacksServer(server, &hostServer{handler: host})
			return server
		})
	}
	limit := maxResult(op)
	reply, err := c.rpc.Invoke(ctx, request, grpc.MaxCallRecvMsgSize(limit+1024))
	return takeResult(reply, err, limit)
}

type hostServer struct {
	pluginv1.UnimplementedHostCallbacksServer
	handler Host
}

func (h *hostServer) Notify(ctx context.Context, req *pluginv1.CallbackRequest) (*pluginv1.Result, error) {
	if !json.Valid(req.GetParamsJson()) {
		return nil, status.Error(codes.InvalidArgument, "invalid notification")
	}
	return result(nil, h.handler.Notify(ctx, req.GetParamsJson()), MaxInput)
}

func (h *hostServer) Prompt(ctx context.Context, req *pluginv1.CallbackRequest) (*pluginv1.Result, error) {
	if !json.Valid(req.GetParamsJson()) {
		return nil, status.Error(codes.InvalidArgument, "invalid login prompt")
	}
	data, err := h.handler.Prompt(ctx, req.GetParamsJson())
	return result(data, err, MaxInput)
}

func (h *hostServer) Browser(ctx context.Context, req *pluginv1.CallbackRequest) (*pluginv1.Result, error) {
	if !json.Valid(req.GetParamsJson()) {
		return nil, status.Error(codes.InvalidArgument, "invalid browser request")
	}
	data, err := h.handler.Browser(ctx, req.GetParamsJson())
	return result(data, err, MaxInput)
}

type hostClient struct{ rpc pluginv1.HostCallbacksClient }

func (h hostClient) Notify(ctx context.Context, params json.RawMessage) error {
	if h.rpc == nil {
		return errors.New("notification callback is unavailable")
	}
	reply, err := h.rpc.Notify(ctx, &pluginv1.CallbackRequest{ParamsJson: params})
	_, err = takeResult(reply, err, MaxInput)
	return err
}

func (h hostClient) Prompt(ctx context.Context, params json.RawMessage) (json.RawMessage, error) {
	if h.rpc == nil {
		return nil, errors.New("login callback is unavailable")
	}
	reply, err := h.rpc.Prompt(ctx, &pluginv1.CallbackRequest{ParamsJson: params})
	return takeResult(reply, err, MaxInput)
}

func (h hostClient) Browser(ctx context.Context, params json.RawMessage) (json.RawMessage, error) {
	if h.rpc == nil {
		return nil, errors.New("browser callback is unavailable")
	}
	reply, err := h.rpc.Browser(ctx, &pluginv1.CallbackRequest{ParamsJson: params})
	return takeResult(reply, err, MaxInput)
}
