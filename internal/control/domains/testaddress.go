// SPDX-License-Identifier: AGPL-3.0-only

package domains

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"connectrpc.com/connect"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/changes"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/resourcepb"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/store"
)

// testAddress uses the server's preferred public way in, IPv4 first. sslip.io
// recognizes dashes in place of IPv4 dots and IPv6 colons, including a double
// dash when the IPv6 address has compressed zeros.
func testAddress(app string, network *dockwellv1.ServerNetwork) (string, error) {
	for _, candidate := range []*dockwellv1.PublicAddress{network.GetIpv4(), network.GetIpv6()} {
		if candidate.GetUnproven() {
			continue
		}
		ip, err := netip.ParseAddr(candidate.GetAddress())
		if err == nil && resource.IsPublicAddress(ip) {
			label := strings.NewReplacer(".", "-", ":", "-").Replace(ip.Unmap().String())
			// A leading or trailing pair of colons would otherwise give
			// the address label an invalid DNS edge.
			if strings.HasSuffix(label, "--") {
				label += "0"
			}
			return app + "." + label + ".sslip.io", nil
		}
	}
	return "", authapi.ReasonError(connect.CodeFailedPrecondition,
		errors.New("this server's public address is unknown. Set its public address to add a test address"), "public_address_unknown")
}

// PlanTestAddress creates a normal, independent route with automatic HTTPS. The
// server and app come from their records, so the plan uses the current placement
// and public address.
func (h *Handler) PlanTestAddress(ctx context.Context, req *connect.Request[dockwellv1.PlanTestAddressRequest]) (*connect.Response[dockwellv1.PlanTestAddressResponse], error) {
	if h.Changes == nil || h.servers == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("test addresses are unavailable on this control plane"))
	}
	m := req.Msg
	if m.GetId() == "" || m.GetServerId() == "" || m.GetPort() < 1 || m.GetPort() > 65535 {
		return nil, authapi.Invalid(errors.New("choose an app, its server, and a port from 1 to 65535"))
	}
	var app store.Resource
	var hostNetwork bool
	err := h.db.View(ctx, func(tx *store.Tx) error {
		var err error
		app, err = tx.GetResourceByID(ctx, m.GetId())
		if err != nil {
			return err
		}
		if app.Kind != string(service.Kind) || app.Spec == nil {
			return store.ErrNotFound
		}
		placed, err := tx.Placement(ctx, app.ID, app.Revision)
		if err != nil {
			return err
		}
		if !slices.Contains(placed, m.GetServerId()) {
			return authapi.Invalid(errors.New("this app isn't on the chosen server. Choose a server that runs it"))
		}
		plain, err := tx.Open(ctx, store.InRevision(app.ID, app.Kind, app.Revision), app.Spec)
		if err != nil {
			return err
		}
		spec, err := h.kinds.Decode(service.Kind, plain)
		if err != nil {
			return err
		}
		config := spec.(*resourcev1.Service).GetApp()
		if config == nil {
			return authapi.Invalid(errors.New("a test address needs a web app. Choose an app with a web port"))
		}
		hostNetwork = config.GetHostNetwork()
		return nil
	})
	if errors.Is(err, store.ErrNotFound) {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("the app couldn't be found. Choose an app that still exists"))
	}
	if err != nil {
		var refused *connect.Error
		if errors.As(err, &refused) {
			return nil, refused
		}
		h.logger.ErrorContext(ctx, "can't read the app for its test address", "error", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("the control plane couldn't read this app. Try again"))
	}
	server, err := h.servers.Get(m.GetServerId())
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("the server couldn't be found. Choose a server that runs this app"))
	}
	domain, err := testAddress(app.Name, server.GetNetwork())
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256([]byte(domain))
	name := fmt.Sprintf("test-%s-%x", strings.TrimRight(app.Name[:min(44, len(app.Name))], "-"), digest[:6])
	ref := resource.Ref{Kind: route.Kind, Scope: app.Scope, Name: name}
	spec := &resourcev1.Route{Domain: domain, Service: app.Name, Unwatched: m.GetUnwatched()}
	if hostNetwork {
		spec.HostPort = m.GetPort()
	} else {
		spec.Port = m.GetPort()
	}
	edit := &dockwellv1.Edit{
		Resource: resourcepb.Ref(ref), Servers: []string{server.GetId()},
		Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: spec}},
	}
	summary := strings.TrimSpace(m.GetSummary())
	if summary == "" {
		summary = "Add a free test address to " + app.Name
	}
	change, err := h.Changes.Propose(ctx, summary, []*dockwellv1.Edit{edit}, nil, changes.Also{MustCreate: map[resource.Ref]bool{ref: true}})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&dockwellv1.PlanTestAddressResponse{Change: change}), nil
}
