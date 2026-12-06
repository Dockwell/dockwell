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
	"github.com/dockwell/dockwell/internal/scope"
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
	target, err := h.testAddressTarget(ctx, m.GetId(), m.GetServerId())
	if err != nil {
		return nil, err
	}
	app, server, domain := target.app, target.server, target.address
	if want := m.GetExpectedAddress(); want != "" && want != domain {
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition, errors.New("the test address changed. Review the new address before you continue"), "test_address_changed")
	}
	digest := sha256.Sum256([]byte(domain))
	name := fmt.Sprintf("test-%s-%x", strings.TrimRight(app.Name[:min(44, len(app.Name))], "-"), digest[:6])
	ref := resource.Ref{Kind: route.Kind, Scope: app.Scope, Name: name}
	spec := &resourcev1.Route{Domain: domain, Service: app.Name, Unwatched: m.GetUnwatched()}
	if target.hostNetwork {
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

// PreviewTestAddress computes the hostname without reserving it or looking up DNS.
func (h *Handler) PreviewTestAddress(ctx context.Context, req *connect.Request[dockwellv1.PreviewTestAddressRequest]) (*connect.Response[dockwellv1.PreviewTestAddressResponse], error) {
	target, err := h.testAddressTarget(ctx, req.Msg.GetId(), req.Msg.GetServerId())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&dockwellv1.PreviewTestAddressResponse{Address: target.address}), nil
}

type testAddressTarget struct {
	app         store.Resource
	server      *dockwellv1.Server
	address     string
	hostNetwork bool
}

func (h *Handler) testAddressTarget(ctx context.Context, appID, serverID string) (testAddressTarget, error) {
	if h.servers == nil {
		return testAddressTarget{}, connect.NewError(connect.CodeUnavailable, errors.New("test addresses are unavailable on this control plane"))
	}
	if appID == "" || serverID == "" {
		return testAddressTarget{}, authapi.Invalid(errors.New("choose an app and its server"))
	}
	var app store.Resource
	var hostNetwork bool
	var label string
	err := h.db.View(ctx, func(tx *store.Tx) error {
		var err error
		app, err = tx.GetResourceByID(ctx, appID)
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
		if !slices.Contains(placed, serverID) {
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
		tree, err := scope.Load(ctx, tx)
		if err != nil {
			return err
		}
		label = testAddressAppLabel(app, tree)
		return nil
	})
	if errors.Is(err, store.ErrNotFound) {
		return testAddressTarget{}, connect.NewError(connect.CodeNotFound, errors.New("the app couldn't be found. Choose an app that still exists"))
	}
	if err != nil {
		var refused *connect.Error
		if errors.As(err, &refused) {
			return testAddressTarget{}, refused
		}
		h.logger.ErrorContext(ctx, "can't read the app for its test address", "error", err)
		return testAddressTarget{}, connect.NewError(connect.CodeInternal, errors.New("the control plane couldn't read this app. Try again"))
	}
	server, err := h.servers.Get(serverID)
	if err != nil {
		return testAddressTarget{}, connect.NewError(connect.CodeNotFound, errors.New("the server couldn't be found. Choose a server that runs this app"))
	}
	domain, err := testAddress(label, server.GetNetwork())
	if err != nil {
		return testAddressTarget{}, err
	}
	return testAddressTarget{app: app, server: server, address: domain, hostNetwork: hostNetwork}, nil
}

func testAddressAppLabel(app store.Resource, tree scope.Tree) string {
	for _, project := range tree.Projects {
		if project.Name != scope.DefaultProject {
			continue
		}
		for _, env := range project.Environments {
			if env.ID == app.Scope && env.Name == scope.DefaultEnvironment {
				return app.Name
			}
		}
	}
	digest := sha256.Sum256([]byte(app.ID))
	return fmt.Sprintf("%s-%x", strings.TrimRight(app.Name[:min(50, len(app.Name))], "-"), digest[:6])
}
