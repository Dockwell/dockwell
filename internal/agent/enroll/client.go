// SPDX-License-Identifier: AGPL-3.0-only

package enroll

import (
	"context"
	"net/http"
	"strings"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/reflect/protoreflect"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/gen/dockwell/agent/v1/agentv1connect"
)

// Client dials only the enrolled agent's RPCs. The generated service
// constructor also builds clients for receiving and undoing a control move,
// which the standalone agent never calls.
type Client struct {
	hc  *http.Client
	url string
}

func agentRPC[Req, Res any](hc connect.HTTPClient, url, procedure string, opts ...connect.ClientOption) *connect.Client[Req, Res] {
	name := protoreflect.Name(procedure[strings.LastIndexByte(procedure, '/')+1:])
	method := agentv1.File_dockwell_agent_v1_agent_proto.Services().ByName("AgentService").Methods().ByName(name)
	return connect.NewClient[Req, Res](hc, strings.TrimRight(url, "/")+procedure,
		connect.WithGRPC(), connect.WithSchema(method), connect.WithClientOptions(opts...))
}

// Connect opens the agent's main stream to the control plane.
func (c *Client) Connect(ctx context.Context) *connect.BidiStreamForClient[agentv1.ConnectRequest, agentv1.ConnectResponse] {
	rpc := agentRPC[agentv1.ConnectRequest, agentv1.ConnectResponse](c.hc, c.url, agentv1connect.AgentServiceConnectProcedure)
	return rpc.CallBidiStream(ctx)
}

// Terminal opens a dedicated terminal stream.
func (c *Client) Terminal(ctx context.Context) *connect.BidiStreamForClient[agentv1.TerminalRequest, agentv1.TerminalResponse] {
	rpc := agentRPC[agentv1.TerminalRequest, agentv1.TerminalResponse](c.hc, c.url, agentv1connect.AgentServiceTerminalProcedure)
	return rpc.CallBidiStream(ctx)
}

// RenewCertificate presents the agent's replacement key to the control plane.
func (c *Client) RenewCertificate(ctx context.Context, req *connect.Request[agentv1.RenewCertificateRequest]) (*connect.Response[agentv1.RenewCertificateResponse], error) {
	rpc := agentRPC[agentv1.RenewCertificateRequest, agentv1.RenewCertificateResponse](c.hc, c.url, agentv1connect.AgentServiceRenewCertificateProcedure)
	return rpc.CallUnary(ctx, req)
}

// CheckDockerArtifactPins checks whether plans still hold the given archives.
func (c *Client) CheckDockerArtifactPins(ctx context.Context, req *connect.Request[agentv1.CheckDockerArtifactPinsRequest]) (*connect.Response[agentv1.CheckDockerArtifactPinsResponse], error) {
	rpc := agentRPC[agentv1.CheckDockerArtifactPinsRequest, agentv1.CheckDockerArtifactPinsResponse](c.hc, c.url, agentv1connect.AgentServiceCheckDockerArtifactPinsProcedure)
	return rpc.CallUnary(ctx, req)
}
