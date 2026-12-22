// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"context"
	"crypto/x509"
	"errors"
	"slices"
	"time"

	api "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/agentapi"
	"github.com/dockwell/dockwell/internal/control/fleet"
	"github.com/dockwell/dockwell/internal/control/fleetguard"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
	"github.com/dockwell/dockwell/internal/control/provision"
	"github.com/dockwell/dockwell/internal/control/publish"
	"github.com/dockwell/dockwell/internal/resource/cloud"
	"github.com/dockwell/dockwell/internal/secrets"
	"github.com/dockwell/dockwell/internal/store"
)

type cloudEntryRoutes struct {
	started time.Time
	db      *store.DB
	secrets *secrets.Keeper
	records *fleetingress.Records
	guard   *fleetguard.Guard
	publish *publish.Publisher
	servers func() []*api.Server
	agents  *agentapi.Agents
	roots   *x509.CertPool
}

func (r *cloudEntryRoutes) Targets(ctx context.Context, domain, pool, location string, floating bool) ([]provision.Target, error) {
	return r.targets(ctx, domain, pool, location, floating, "", false)
}

func (r *cloudEntryRoutes) AddressTargets(ctx context.Context, domain, pool, location, account string, proof bool) ([]provision.Target, error) {
	if account == "" {
		return nil, errors.New("the DigitalOcean account is unknown")
	}
	return r.targets(ctx, domain, pool, location, true, account, proof)
}

func (r *cloudEntryRoutes) targets(ctx context.Context, domain, pool, location string, floating bool, account string, proof bool) ([]provision.Target, error) {
	routes, err := fleetingress.ReadRoutes(ctx, r.db, r.secrets)
	if err != nil {
		return nil, err
	}
	var plans []fleetingress.Route
	for i := range routes {
		route := &routes[i]
		if route.Domain == domain {
			plans = append(plans, *route)
		}
	}
	if len(plans) == 0 {
		return nil, errors.New("choose a fleet domain with ingress on several servers")
	}
	var assets []store.CloudAsset
	leaving := map[string]bool{}
	if err := r.db.View(ctx, func(tx *store.Tx) error {
		var err error
		assets, err = tx.CloudAssets(ctx, string(cloud.ServerKind))
		if err != nil {
			return err
		}
		for i := range assets {
			server := assets[i].ServerID
			if server == "" {
				continue
			}
			leaving[server], err = tx.ServerRemovalPending(ctx, server)
			if err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	var out []provision.Target
	servers := r.servers()
	// Loss of every stream at once is no evidence about any one host.
	connected := slices.ContainsFunc(servers, func(s *api.Server) bool { return s.GetConnection() == api.Connection_CONNECTION_CONNECTED })
	for _, server := range servers {
		id := server.GetId()
		if leaving[id] || server.GetLabels()["pool"] != pool || server.GetCordoned() || server.GetDrainChangeId() != "" ||
			slices.ContainsFunc(plans, func(plan fleetingress.Route) bool { return !slices.Contains(plan.Ingress, id) }) {
			continue
		}
		i := slices.IndexFunc(assets, func(a store.CloudAsset) bool {
			if account != "" {
				return a.ServerID == id && a.State == "ready" && a.Provider == cloud.DigitalOcean && a.Account == account && a.ProviderClaim != "" && a.ProviderClaim == a.ProviderKey && a.Location == location
			}
			return a.Provider == cloud.Hetzner && a.ServerID == id && a.State == "ready" && a.ProviderID > 0 && (!floating || a.Location == location)
		})
		if i < 0 {
			continue
		}
		a := assets[i]
		if account != "" {
			unreachable := server.GetConnection() == api.Connection_CONNECTION_UNREACHABLE
			quiet := r.started
			if seen := server.GetLastSeenTime(); seen != nil && seen.AsTime().After(quiet) {
				quiet = seen.AsTime()
			}
			down := unreachable && connected && !quiet.IsZero() && time.Since(quiet) >= fleet.DownAfter
			t := provision.Target{ServerID: id, Droplet: a.ProviderClaim, Failed: down || r.records.IPv4Failed(id, domain)}
			if proof && r.guard != nil && !t.Failed && !unreachable {
				t.ProvenUntil = r.guard.EntryProof(ctx, id, domain, plans)
			}
			out = append(out, t)
			continue
		}
		healthy, known := r.records.IPv4Standing(id, domain)
		out = append(out, provision.Target{ServerID: id, Owner: a.Marker, ProviderID: a.ProviderID, Healthy: healthy, Known: known})
	}
	return out, nil
}

func (r *cloudEntryRoutes) Configure(ctx context.Context, server, marker string, sources []string, ip string) error {
	session, ok := r.agents.Session(server)
	if !ok {
		return errors.New("a Hetzner target's agent is offline. Reconnect it to confirm its ingress configuration")
	}
	return session.ConfigureCloudEntry(ctx, marker, sources, ip)
}

func (r *cloudEntryRoutes) CheckDNS(ctx context.Context, domain string) error {
	return r.publish.EntryDNSCheck(ctx, domain)
}

func (r *cloudEntryRoutes) DNS(ctx context.Context, a store.CloudAsset, enable bool) error {
	return r.records.ChangeDNS(func() error {
		return r.publish.EntryDNS(ctx, a, enable, func(server string) bool {
			healthy, known := r.records.IPv4Standing(server, a.Name)
			return known && healthy
		})
	})
}

func (r *cloudEntryRoutes) Fallback(ctx context.Context, a store.CloudAsset, exclude string, mode provision.FallbackMode) (bool, error) {
	var serving bool
	active := map[string]bool{}
	if err := r.db.View(ctx, func(tx *store.Tx) error {
		for _, server := range r.servers() {
			if server.GetDrainChangeId() != "" || server.GetId() == exclude {
				continue
			}
			pending, err := tx.ServerRemovalPending(ctx, server.GetId())
			if err != nil {
				return err
			}
			active[server.GetId()] = !pending
		}
		return nil
	}); err != nil {
		return false, err
	}
	err := r.records.ChangeDNS(func() (err error) {
		serving, err = r.publish.FallbackEntryDNS(ctx, a, publish.EntryFallback{
			Exclude: exclude, CheckOnly: mode == provision.CheckFallback || mode == provision.CheckDirectDNS,
			Emergency: mode == provision.EmergencyFallback, PublishedOnly: mode == provision.CheckDirectDNS,
		}, func(record store.CloudflareRecord) bool {
			if !active[record.ServerID] {
				return false
			}
			family := fleetingress.IPv4
			if record.Type == "AAAA" && !r.records.IPv6Unchecked() {
				family = fleetingress.IPv6
			}
			healthy, known := r.records.FamilyStanding(record.ServerID, a.Name, family)
			return healthy && known
		})
		return err
	})
	return serving, err
}

func (r *cloudEntryRoutes) Probe(ctx context.Context, a store.CloudAsset) bool {
	routes, err := fleetingress.ReadRoutes(ctx, r.db, r.secrets)
	if err != nil {
		return false
	}
	var paths []string
	for i := range routes {
		route := &routes[i]
		if route.Domain == a.Name {
			paths = append(paths, route.Path)
		}
	}
	if len(paths) == 0 || !fleetingress.ProbeDomain(ctx, a.IPv4, "443", a.Name, paths, r.roots) {
		return false
	}
	// Only publish an address of a family the control plane can verify.
	return a.IPv6 == "" || r.records.IPv6Unchecked() ||
		fleetingress.ProbeDomain(ctx, a.IPv6, "443", a.Name, paths, r.roots)
}

func cloudOwnsDNS(ctx context.Context, db *store.DB, domain string) (ipv4, ipv6 bool, err error) {
	err = db.View(ctx, func(tx *store.Tx) error {
		_, ipv4, ipv6, err = publish.CloudEntryOwnsDNS(ctx, tx, domain)
		return err
	})
	return ipv4, ipv6, err
}
