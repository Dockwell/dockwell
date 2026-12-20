// SPDX-License-Identifier: AGPL-3.0-only

package servers

import (
	"context"
	"errors"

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

// ListCloudAccounts says of each provider whether it's connected and how many
// servers Dockwell made there and need review. Below an admin it's trimmed to
// that summary.
func (s *Service) ListCloudAccounts(ctx context.Context, _ *connect.Request[api.ListCloudAccountsRequest]) (*connect.Response[api.ListCloudAccountsResponse], error) {
	if s.provision == nil {
		return connect.NewResponse(&api.ListCloudAccountsResponse{}), nil
	}
	out, err := s.provision.Accounts(ctx)
	if err != nil {
		return nil, authapi.Invalid(err)
	}
	return connect.NewResponse(out), nil
}

// ListCloudCatalog gives an install admin a connected provider's live choices
// and the token's checks.
func (s *Service) ListCloudCatalog(ctx context.Context, req *connect.Request[api.ListCloudCatalogRequest]) (*connect.Response[api.ListCloudCatalogResponse], error) {
	if s.provision == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("this control plane can't create servers at a provider"))
	}
	out, err := s.provision.CatalogAt(ctx, req.Msg.GetProvider())
	if err != nil {
		return nil, authapi.Invalid(err)
	}
	return connect.NewResponse(out), nil
}

// ListCloudReview gives an install admin a provider's account, servers and
// creates whose answer was lost.
func (s *Service) ListCloudReview(ctx context.Context, req *connect.Request[api.ListCloudReviewRequest]) (*connect.Response[api.ListCloudReviewResponse], error) {
	if s.provision == nil {
		return connect.NewResponse(&api.ListCloudReviewResponse{}), nil
	}
	out, err := s.provision.Review(ctx, req.Msg.GetProvider())
	if err != nil {
		return nil, authapi.Invalid(err)
	}
	return connect.NewResponse(out), nil
}
