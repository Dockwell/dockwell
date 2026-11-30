// SPDX-License-Identifier: AGPL-3.0-only

package servers

import (
	"context"

	"connectrpc.com/connect"

	api "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/provision"
)

// SetProvision wires the options read to the control plane's cloud manager.
func (s *Service) SetProvision(p *provision.Manager) { s.provision = p }

// ListHetznerOptions gives an install administrator the status and live choices.
func (s *Service) ListHetznerOptions(ctx context.Context, req *connect.Request[api.ListHetznerOptionsRequest]) (*connect.Response[api.ListHetznerOptionsResponse], error) {
	if s.provision == nil {
		return connect.NewResponse(&api.ListHetznerOptionsResponse{}), nil
	}
	options, err := s.provision.Options(ctx, req.Msg.GetCatalog())
	if err != nil {
		return nil, authapi.Invalid(err)
	}
	return connect.NewResponse(options), nil
}
