// SPDX-License-Identifier: AGPL-3.0-only

package drains

import (
	"context"
	"net"
	"net/netip"
	"net/url"
	"os"

	"google.golang.org/protobuf/proto"

	a "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/drain"
	"github.com/dockwell/dockwell/internal/netguard"
	"github.com/dockwell/dockwell/internal/store"
)

// ControlAddresses supplies the control server's advertised addresses and
// the URLs agents use. Resolve them again on every dial.
func (s *Service) ControlAddresses(addresses func(context.Context) ([]string, error)) {
	s.policy.Control = func(ctx context.Context) ([]netip.Prefix, error) {
		hosts, err := netguard.InterfaceHosts(ctx)
		if err != nil {
			return nil, err
		}
		names, err := addresses(ctx)
		if err != nil {
			return nil, err
		}
		for _, name := range names {
			if u, err := url.Parse(name); err == nil && u.Hostname() != "" {
				name = u.Hostname()
			}
			ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", name)
			if err != nil || len(ips) == 0 {
				return nil, netguard.ErrForbidden
			}
			for _, ip := range ips {
				hosts = append(hosts, netip.PrefixFrom(ip.Unmap(), ip.Unmap().BitLen()))
			}
		}
		return hosts, nil
	}
}

func prefixes(values []string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, v := range values {
		if v == "" {
			continue
		}
		if ip, err := netip.ParseAddr(v); err == nil {
			out = append(out, netip.PrefixFrom(ip.Unmap(), ip.Unmap().BitLen()))
			continue
		}
		p, err := netip.ParsePrefix(v)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

func dockerRanges(ctx context.Context) ([]netip.Prefix, error) {
	socket, err := docker.SocketFrom(os.Getenv)
	if err != nil {
		return nil, err
	}
	client := docker.New(socket)
	defer client.Close()
	networks, err := client.ListCleanupNetworks(ctx, 1024)
	if err != nil {
		return nil, err
	}
	var values []string
	for i := range networks {
		for _, config := range networks[i].IPAM.Config {
			values = append(values, config.Subnet, config.Gateway)
		}
	}
	return prefixes(values)
}

func (s *Service) meshRanges(ctx context.Context) ([]netip.Prefix, error) {
	var values []string
	err := s.db.View(ctx, func(tx *store.Tx) error {
		rows, err := tx.ListKind(ctx, "fleet.mesh")
		if err != nil {
			return err
		}
		for _, row := range rows {
			plain, err := tx.Open(ctx, store.InRevision(row.ID, row.Kind, row.Revision), row.Spec)
			if err != nil {
				return err
			}
			var mesh r.FleetMesh
			if err := proto.Unmarshal(plain, &mesh); err != nil {
				return err
			}
			values = append(values, mesh.GetOverlay(), mesh.GetContainerPool())
			for _, peer := range mesh.GetMembers() {
				values = append(values, peer.GetOuterAddress())
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return prefixes(values)
}

// Probe sends from this process. A saved private approval applies only to
// this exact connection while a control drain still holds it.
func (s *Service) Probe(ctx context.Context, c *r.ConnectionSpec) *a.DrainCheckResult {
	var zip drain.Compressor
	defer zip.Reset()
	res := drain.Probe(ctx, c, false, false, s.policy, &s.memory, &zip, func() context.Context {
		rows, err := s.engine.LogDrains(ctx)
		if err == nil {
			for _, row := range rows {
				if active(row) && row.Spec.GetPrivateDestination() && proto.Equal(row.Connection, c) {
					return ctx
				}
			}
		}
		return nil
	})
	if res.GetPassed() && res.GetCode() != "private" {
		rows, err := s.engine.LogDrains(ctx)
		if err == nil {
			for _, row := range rows {
				if active(row) && proto.Equal(row.Connection, c) {
					_ = s.db.Update(ctx, func(tx *store.Tx) error { return tx.DrainChecked(ctx, row.ID, row.Revision) })
				}
			}
		}
	}
	return res
}
