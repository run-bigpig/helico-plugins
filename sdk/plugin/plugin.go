// Package plugin implements the native helico extension protocol on HashiCorp go-plugin gRPC.
package plugin

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/hashicorp/go-hclog"
	hashicorp "github.com/hashicorp/go-plugin"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pluginv1 "github.com/run-bigpig/helico-plugins/sdk/plugin/v1"
)

const (
	Name      = "helico-native"
	Version   = 1
	MaxInput  = 8 * 1024 * 1024
	MaxOutput = 72 * 1024 * 1024
)

var Handshake = hashicorp.HandshakeConfig{
	ProtocolVersion: Version, MagicCookieKey: "HELICO_NATIVE_PLUGIN", MagicCookieValue: "helico-grpc-v1",
}

type Identity struct {
	ID      string
	Version string
	Sources []string
	Pages   []string
	Tools   []string
}

type Problem struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (p *Problem) Error() string { return p.Message }

type Host interface {
	Notify(context.Context, json.RawMessage) error
	Prompt(context.Context, json.RawMessage) (json.RawMessage, error)
	Browser(context.Context, json.RawMessage) (json.RawMessage, error)
}

type Handler interface {
	Invoke(context.Context, pluginv1.Operation, json.RawMessage, Host) (json.RawMessage, error)
}

func Serve(identity Identity, handler Handler) {
	hashicorp.Serve(&hashicorp.ServeConfig{
		HandshakeConfig:  Handshake,
		VersionedPlugins: pluginSet(&transport{identity: identity, handler: handler}),
		Logger:           hclog.NewNullLogger(),
		GRPCServer: func(options []grpc.ServerOption) *grpc.Server {
			options = append(options, grpc.MaxRecvMsgSize(MaxInput), grpc.MaxSendMsgSize(MaxOutput))
			return grpc.NewServer(options...)
		},
	})
}

func ClientPlugins() map[int]hashicorp.PluginSet {
	return pluginSet(&transport{})
}

func pluginSet(wire *transport) map[int]hashicorp.PluginSet {
	return map[int]hashicorp.PluginSet{Version: {Name: wire}}
}

type transport struct {
	hashicorp.NetRPCUnsupportedPlugin
	identity Identity
	handler  Handler
}

func (t *transport) GRPCServer(broker *hashicorp.GRPCBroker, server *grpc.Server) error {
	pluginv1.RegisterNativePluginServer(server, &extensionServer{identity: t.identity, handler: t.handler, broker: broker})
	return nil
}

func (*transport) GRPCClient(_ context.Context, broker *hashicorp.GRPCBroker, connection *grpc.ClientConn) (any, error) {
	return &Client{rpc: pluginv1.NewNativePluginClient(connection), broker: broker}, nil
}

type extensionServer struct {
	pluginv1.UnimplementedNativePluginServer
	identity Identity
	handler  Handler
	broker   *hashicorp.GRPCBroker
}

func (s *extensionServer) Handshake(_ context.Context, request *pluginv1.HandshakeRequest) (*pluginv1.Identity, error) {
	if request.GetProtocolVersion() != Version {
		return nil, status.Error(codes.FailedPrecondition, "unsupported helico native plugin protocol")
	}
	return &pluginv1.Identity{ProtocolVersion: Version, Id: s.identity.ID, Version: s.identity.Version, Sources: s.identity.Sources, Pages: s.identity.Pages, Tools: s.identity.Tools}, nil
}

func (s *extensionServer) Invoke(ctx context.Context, request *pluginv1.Invocation) (*pluginv1.Result, error) {
	op := request.GetOperation()
	if _, found := pluginv1.Operation_name[int32(op)]; !found || op == pluginv1.Operation_OPERATION_UNSPECIFIED || !json.Valid(request.GetParamsJson()) {
		return nil, status.Error(codes.InvalidArgument, "invalid native plugin invocation")
	}
	host := hostClient{}
	if id := request.GetCallbackId(); id != 0 {
		connection, err := s.broker.DialWithOptions(id, grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(MaxInput)))
		if err != nil {
			return nil, err
		}
		defer connection.Close()
		host.rpc = pluginv1.NewHostCallbacksClient(connection)
	}
	data, err := s.handler.Invoke(ctx, op, request.GetParamsJson(), host)
	return result(data, err, maxResult(op))
}

func maxResult(op pluginv1.Operation) int {
	switch op {
	case pluginv1.Operation_OPERATION_FETCH:
		return MaxOutput
	case pluginv1.Operation_OPERATION_IMAGE:
		return 16 * 1024 * 1024
	default:
		return MaxInput
	}
}

func result(data json.RawMessage, err error, limit int) (*pluginv1.Result, error) {
	if err != nil {
		var problem *Problem
		if errors.As(err, &problem) {
			body, _ := json.Marshal(problem)
			if len(body) > limit {
				return nil, status.Error(codes.ResourceExhausted, "plugin problem exceeds its size limit")
			}
			return &pluginv1.Result{Response: &pluginv1.Result_ProblemJson{ProblemJson: body}}, nil
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, status.FromContextError(err).Err()
		}
		return nil, status.Error(codes.Internal, err.Error())
	}
	if len(data) == 0 {
		data = json.RawMessage("null")
	}
	if len(data) > limit {
		return nil, status.Error(codes.ResourceExhausted, "plugin response exceeds its size limit")
	}
	if !json.Valid(data) {
		return nil, status.Error(codes.Internal, "invalid native plugin response")
	}
	return &pluginv1.Result{Response: &pluginv1.Result_ResultJson{ResultJson: data}}, nil
}

func takeResult(reply *pluginv1.Result, err error, limit int) (json.RawMessage, error) {
	if err != nil {
		return nil, err
	}
	if problem := reply.GetProblemJson(); len(problem) != 0 {
		var decoded Problem
		if len(problem) <= limit && json.Unmarshal(problem, &decoded) == nil && decoded.Code != "" {
			return nil, &decoded
		}
		return nil, errors.New("invalid native plugin problem")
	}
	data := reply.GetResultJson()
	if len(data) > limit || !json.Valid(data) {
		return nil, errors.New("invalid native plugin response")
	}
	return data, nil
}
