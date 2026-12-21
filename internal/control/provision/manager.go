// SPDX-License-Identifier: AGPL-3.0-only

package provision

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	api "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/identity"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/labels"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/cloud"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/secrets"
	"github.com/dockwell/dockwell/internal/store"
)

const (
	stateCreating = "creating"
	stateReady    = "ready"
	stateCleanup  = "cleanup"
)

// Manager plans cloud changes and keeps their provider operation receipts.
type Manager struct {
	DB       *store.DB
	Secrets  *secrets.Keeper
	Engine   *revision.Engine
	Identity *identity.Authority
	Releases string
	Version  string
	Factory  func(string) Provider
	// Servers replaces the clients of providers other than Hetzner, for tests.
	Servers func(provider, token string) Servers
	// DigitalOceanBase and VultrBase replace those providers' API addresses,
	// for stand-ins.
	DigitalOceanBase, VultrBase string
	Fleet                       func() []*api.Server
	Joined                      func(string) bool
	Removed                     func(string)
	UpdateCloud                 func(*api.CloudServer)
	EntryRoutes                 EntryRoutes
	// CheckDNS verifies that a replacement Hetzner Cloud project token can still
	// reach and write the DNS zones of any Hetzner DNS provider reusing it (M3).
	CheckDNS func(ctx context.Context, token string, zones []string) error
	// LookupPublic resolves a released (manual-DNS) domain's public A/AAAA
	// addresses to close manual-DNS compromised-server alerts once DNS moves off
	// the detached/removed entry and removed server (ADR 0138, V3). Nil uses
	// dnsproviders.LookupPublicAddresses (1.1.1.1, 8.8.8.8, 9.9.9.9).
	LookupPublic       func(ctx context.Context, domain string) ([]string, error)
	Logger             *slog.Logger
	entryOperations    sync.Map
	probingAddress     sync.Map
	targetChecks       sync.Map
	budget             requestBudget
	doBudget           doBudget
	vultrBudget        vultrBudget
	entryDrain         time.Duration
	entryProbeInterval time.Duration
}

func (m *Manager) provider(token string) Provider {
	if m.Factory != nil {
		return m.Factory(token)
	}
	return newHetzner(token, &m.budget)
}

func (m *Manager) project(ctx context.Context, withToken bool) (store.Resource, Provider, error) {
	var row store.Resource
	var p Provider
	err := m.DB.View(ctx, func(tx *store.Tx) error {
		org, err := tx.Organization(ctx)
		if err != nil {
			return err
		}
		row, err = tx.GetResource(ctx, string(cloud.ProjectKind), org.ID, Hetzner)
		if err != nil {
			return err
		}
		if len(row.Spec) == 0 {
			return store.ErrNotFound
		}
		if !withToken {
			return nil
		}
		raw, err := m.Secrets.Decode(ctx, tx, store.InRevision(row.ID, row.Kind, row.Revision), row.Spec)
		if err != nil {
			return err
		}
		connected, ok := raw.(*spec.CloudProject)
		if !ok {
			return errors.New("could not read the Hetzner project")
		}
		p = m.provider(connected.GetApiToken())
		return nil
	})
	return row, p, err
}

func (m *Manager) connected(ctx context.Context) (store.Resource, Provider, error) {
	row, p, err := m.project(ctx, true)
	if errors.Is(err, store.ErrNotFound) {
		err = fault.New(revision.ErrInvalid, "connect a Hetzner Cloud project in Integrations first")
	}
	return row, p, err
}

func (m *Manager) ref(ctx context.Context, kind resource.Kind, name string) (resource.Ref, error) {
	var ref resource.Ref
	err := m.DB.View(ctx, func(tx *store.Tx) error {
		org, err := tx.Organization(ctx)
		if err == nil {
			ref = resource.Ref{Kind: kind, Scope: org.ID, Name: name}
		}
		return err
	})
	return ref, err
}

// PlanProject checks a token by reading the project before planning the connection.
func (m *Manager) PlanProject(ctx context.Context, req *api.PlanHetznerProjectRequest, by revision.By) (*revision.Plan, error) {
	ref, err := m.ref(ctx, cloud.ProjectKind, Hetzner)
	if err != nil {
		return nil, err
	}
	edit := revision.Edit{Ref: ref}
	summary := "Connect Hetzner Cloud"
	note := revision.Note{Ref: ref, Message: "Use a Read & Write token scoped to this Hetzner Cloud project. Dockwell checks access with a read and seals the token on the control plane."}
	if req.GetDisconnect() {
		if req.GetApiToken() != "" {
			return nil, fault.New(revision.ErrInvalid, "leave the token blank when disconnecting Hetzner")
		}
		if err := m.checkDNSNotUsingCloudToken(ctx); err != nil {
			return nil, err
		}
		summary = "Disconnect Hetzner Cloud"
		note.Message = "Dockwell stops using the project token. Existing servers and entries keep running. Reconnect the same project to manage them again."
	} else {
		s := &spec.CloudProject{Provider: Hetzner, ApiToken: strings.TrimSpace(req.GetApiToken())}
		if err := (cloud.Project{}).Validate(s); err != nil {
			return nil, fault.New(revision.ErrInvalid, "%w", err)
		}
		if err := m.provider(s.GetApiToken()).Check(ctx); err != nil {
			return nil, fault.New(revision.ErrInvalid, "%w", err)
		}
		if err := m.checkDNSZonesWithCloudToken(ctx, s.GetApiToken()); err != nil {
			return nil, err
		}
		edit.Spec = s
	}
	return m.propose(ctx, by, summary, edit, note)
}

func (m *Manager) propose(ctx context.Context, by revision.By, summary string, edit revision.Edit, notes ...revision.Note) (*revision.Plan, error) {
	return m.Engine.Propose(ctx, revision.Proposal{
		Summary: summary, Actor: by.Actor, Via: by.Via,
		Edits: []revision.Edit{edit}, Notes: notes, IfNothing: fault.New(revision.ErrInvalid, "this change would leave the Hetzner project as it is"),
	})
}

// CheckProjectCommit revalidates linked Hetzner DNS dependencies right before
// committing a reviewed cloud.project rotation or disconnect so a stale plan
// can never commit an inadequate token or strand a linked DNS provider (C11).
// It snapshots all dns.provider IDs and revisions before network I/O and
// returns a verifier that runs inside the revision store write transaction,
// failing with revision.ErrStale if any DNS provider changed concurrently (D7).
func (m *Manager) CheckProjectCommit(ctx context.Context, ref resource.Ref, s *spec.CloudProject) (func(*store.Tx) error, error) {
	if ref.Name != "" && ref.Name != Hetzner {
		return m.checkProjectCommitAt(ctx, ref.Name, s)
	}
	if s == nil {
		snap, err := m.snapshotDNSProviders(ctx)
		if err != nil {
			return nil, err
		}
		if err := m.checkDNSNotUsingCloudToken(ctx); err != nil {
			return nil, err
		}
		return m.verifyDNSSnapshot(ctx, snap), nil
	}
	if s.GetProvider() != Hetzner {
		return nil, nil
	}
	snap, zones, err := m.snapshotLinkedDNSZones(ctx)
	if err != nil {
		return nil, err
	}
	if len(zones) > 0 && m.CheckDNS != nil {
		if err := m.CheckDNS(ctx, s.GetApiToken(), zones); err != nil {
			return nil, fault.New(revision.ErrInvalid, "%w", err)
		}
	}
	return m.verifyDNSSnapshot(ctx, snap), nil
}

type dnsDepSnapshot map[string]int

func (m *Manager) snapshotDNSProviders(ctx context.Context) (dnsDepSnapshot, error) {
	snap := dnsDepSnapshot{}
	err := m.DB.View(ctx, func(tx *store.Tx) error {
		rows, err := tx.ListKind(ctx, string(dnsprovider.Kind))
		if err != nil {
			return err
		}
		for i := range rows {
			snap[rows[i].ID] = rows[i].Revision
		}
		return nil
	})
	return snap, err
}

func (m *Manager) snapshotLinkedDNSZones(ctx context.Context) (dnsDepSnapshot, []string, error) {
	snap := dnsDepSnapshot{}
	var zones []string
	err := m.DB.View(ctx, func(tx *store.Tx) error {
		rows, err := tx.ListKind(ctx, string(dnsprovider.Kind))
		if err != nil {
			return err
		}
		for i := range rows {
			r := &rows[i]
			snap[r.ID] = r.Revision
			if len(r.Spec) == 0 {
				continue
			}
			raw, err := m.Secrets.Decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
			if err != nil {
				return err
			}
			p, ok := raw.(*spec.DnsProvider)
			if ok && p.GetProvider() == Hetzner && p.GetUseCloudProject() {
				for _, z := range p.GetZones() {
					if !slices.Contains(zones, z) {
						zones = append(zones, z)
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	slices.Sort(zones)
	return snap, zones, nil
}

func (m *Manager) verifyDNSSnapshot(ctx context.Context, snap dnsDepSnapshot) func(*store.Tx) error {
	return func(tx *store.Tx) error {
		rows, err := tx.ListKind(ctx, string(dnsprovider.Kind))
		if err != nil {
			return err
		}
		if len(rows) != len(snap) {
			return fault.New(revision.ErrStale, "DNS providers changed while checking this Hetzner Cloud change. Plan it again")
		}
		for i := range rows {
			rev, ok := snap[rows[i].ID]
			if !ok || rev != rows[i].Revision {
				return fault.New(revision.ErrStale, "DNS providers changed while checking this Hetzner Cloud change. Plan it again")
			}
		}
		return nil
	}
}

func (m *Manager) checkDNSNotUsingCloudToken(ctx context.Context) error {
	var usedBy string
	err := m.DB.View(ctx, func(tx *store.Tx) error {
		rows, err := tx.ListKind(ctx, string(dnsprovider.Kind))
		if err != nil {
			return err
		}
		for i := range rows {
			r := &rows[i]
			if len(r.Spec) == 0 {
				continue
			}
			raw, err := m.Secrets.Decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
			if err != nil {
				return err
			}
			p, ok := raw.(*spec.DnsProvider)
			if ok && p.GetProvider() == Hetzner && p.GetUseCloudProject() {
				usedBy = r.Name
				return nil
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if usedBy != "" {
		return fault.New(revision.ErrInvalid, "Hetzner DNS (%s) uses this connection's token. Switch it to its own API token or remove it under Integrations first, then disconnect Hetzner Cloud", usedBy)
	}
	return nil
}

// checkDNSZonesWithCloudToken verifies that a replacement Hetzner Cloud token
// can still reach and write every DNS zone managed by Hetzner DNS providers
// that reuse the Cloud project token (M3).
func (m *Manager) checkDNSZonesWithCloudToken(ctx context.Context, token string) error {
	if m.CheckDNS == nil {
		return nil
	}
	var zones []string
	err := m.DB.View(ctx, func(tx *store.Tx) error {
		rows, err := tx.ListKind(ctx, string(dnsprovider.Kind))
		if err != nil {
			return err
		}
		for i := range rows {
			r := &rows[i]
			if len(r.Spec) == 0 {
				continue
			}
			raw, err := m.Secrets.Decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
			if err != nil {
				return err
			}
			p, ok := raw.(*spec.DnsProvider)
			if ok && p.GetProvider() == Hetzner && p.GetUseCloudProject() {
				for _, z := range p.GetZones() {
					if !slices.Contains(zones, z) {
						zones = append(zones, z)
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(zones) == 0 {
		return nil
	}
	slices.Sort(zones)
	if err := m.CheckDNS(ctx, token, zones); err != nil {
		return fault.New(revision.ErrInvalid, "%w", err)
	}
	return nil
}

// Options gives the current status and optionally reads the provider's catalog.
func (m *Manager) Options(ctx context.Context, catalog bool) (*api.ListHetznerOptionsResponse, error) {
	out := &api.ListHetznerOptionsResponse{}
	row, p, err := m.project(ctx, catalog)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	out.Connected = len(row.Spec) > 0
	var assets []store.CloudAsset
	if err := m.DB.View(ctx, func(tx *store.Tx) (err error) {
		assets, err = tx.CloudAssets(ctx, string(cloud.ServerKind))
		return err
	}); err != nil {
		return nil, err
	}
	for i := range assets {
		a := &assets[i]
		if a.State != stateCreating && providerOf(*a) == Hetzner {
			out.Servers = append(out.Servers, cloudServer(*a))
		}
	}
	if !out.Connected || !catalog {
		return out, nil
	}
	list, err := p.Catalog(ctx)
	if err != nil {
		return nil, fault.New(revision.ErrInvalid, "%w", err)
	}
	m.order(&list)
	out.Locations, out.ServerTypes, out.Images, out.SshKeys = choices(list.Locations), choices(list.Types), choices(list.Images), choices(list.Keys)
	out.LoadBalancerTypes, out.FloatingIpPrices = choices(list.Balancers), priceViews(list.Floating)
	if m.Fleet != nil {
		for _, s := range m.Fleet() {
			if pool := s.GetLabels()["pool"]; pool != "" && !slices.Contains(out.Pools, pool) {
				out.Pools = append(out.Pools, pool)
			}
		}
		slices.Sort(out.Pools)
	}
	return out, nil
}

func cloudServer(a store.CloudAsset) *api.CloudServer {
	return &api.CloudServer{
		Provider: providerOf(a), Name: a.Name, Location: a.Location, ServerId: a.ServerID,
		ProviderId: keyOf(a), CleanupNeeded: a.State == stateCleanup,
	}
}

// providerOf is where a receipt's server is: Hetzner unless it says otherwise.
func providerOf(a store.CloudAsset) string { return cmp.Or(a.Provider, Hetzner) }

// keyOf is a receipt's provider ID as text: its key, or Hetzner's number.
func keyOf(a store.CloudAsset) string { return cmp.Or(a.ProviderKey, providerID(a.ProviderID)) }

func providerID(id int64) string {
	if id <= 0 {
		return ""
	}
	return strconv.FormatInt(id, 10)
}

func choices(list []Choice) []*api.CloudChoice {
	out := make([]*api.CloudChoice, 0, len(list))
	for _, c := range list {
		out = append(out, &api.CloudChoice{Name: c.Name, Label: c.Label, Architecture: c.Architecture, Prices: priceViews(c.Prices), Locations: c.Locations})
	}
	return out
}

func priceViews(list []Price) []*api.CloudPrice {
	out := make([]*api.CloudPrice, 0, len(list))
	for _, p := range list {
		out = append(out, &api.CloudPrice{Location: p.Location, Monthly: p.Monthly, Hourly: p.Hourly, Currency: p.Currency})
	}
	return out
}

func at(prices []Price, location string) Price {
	for _, p := range prices {
		if p.Location == location {
			return p
		}
	}
	return Price{}
}

func decimalSum(amount, extra string) string {
	a, amountOK := new(big.Rat).SetString(amount)
	b, extraOK := new(big.Rat).SetString(extra)
	if !amountOK || !extraOK {
		return amount
	}
	places := func(s string) int {
		_, fractional, _ := strings.Cut(s, ".")
		return len(fractional)
	}
	return a.Add(a, b).FloatString(max(places(amount), places(extra)))
}

func cost(p Price) string {
	monthly, ok := new(big.Rat).SetString(p.Monthly)
	if !ok || monthly.Sign() <= 0 || p.Currency == "" {
		return ""
	}
	base := fmt.Sprintf("%s %s/month", p.Currency, p.Monthly)
	if p.Hourly != "" {
		base += fmt.Sprintf(" (%s %s/hour)", p.Currency, p.Hourly)
	}
	return base
}

func choose(rows []Choice, name string) Choice {
	for _, c := range rows {
		if c.Name == name {
			return c
		}
	}
	return Choice{}
}

func byCost(rows []Choice, location string) {
	slices.SortStableFunc(rows, func(a, b Choice) int {
		x, xok := new(big.Rat).SetString(at(a.Prices, location).Monthly)
		y, yok := new(big.Rat).SetString(at(b.Prices, location).Monthly)
		if xok && yok {
			return cmp.Or(x.Cmp(y), strings.Compare(a.Name, b.Name))
		}
		if xok {
			return -1
		}
		if yok {
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
}

func (m *Manager) order(c *Catalog) {
	region := ""
	seen := map[string]int{}
	if m.Fleet != nil {
		for _, s := range m.Fleet() {
			seen[cmp.Or(s.GetCloud().GetLocation(), s.GetLabels()["region"])]++
		}
	}
	slices.SortStableFunc(c.Locations, func(a, b Choice) int {
		return cmp.Or(cmp.Compare(seen[b.Name], seen[a.Name]), strings.Compare(a.Name, b.Name))
	})
	if len(c.Locations) > 0 {
		region = c.Locations[0].Name
	}
	byCost(c.Types, region)
	byCost(c.Balancers, region)
	slices.SortStableFunc(c.Images, func(a, b Choice) int {
		// By name where it's the image's ID, as at Hetzner and DigitalOcean, and by
		// its label where the ID is a number, as Vultr's OS IDs are.
		first := func(c Choice) bool {
			return c.Name == "ubuntu-24.04" || c.Name == "ubuntu-24-04-x64" || strings.HasPrefix(c.Label, "Ubuntu 24.04")
		}
		switch {
		case first(a) && !first(b):
			return -1
		case !first(a) && first(b):
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
}

func usable(t Choice, location string) bool {
	return t.Name != "" && cost(at(t.Prices, location)) != "" &&
		(len(t.Locations) == 0 || slices.Contains(t.Locations, location))
}

// PlanServer validates a server's catalog choices and gives an administrator a plan.
func (m *Manager) PlanServer(ctx context.Context, req *api.PlanProvisionServerRequest, by revision.By) (*revision.Plan, error) {
	if provider := req.GetProvider(); provider != "" && provider != Hetzner {
		return m.planServerAt(ctx, req, by)
	}
	name := strings.TrimSpace(req.GetName())
	assignment, err := planLabels(name, req)
	if err != nil {
		return nil, err
	}
	if _, err := m.installURL(); err != nil {
		return nil, err
	}
	if _, err := m.joinURLs(ctx); err != nil {
		return nil, err
	}
	project, p, err := m.connected(ctx)
	if err != nil {
		return nil, err
	}
	if m.Fleet != nil && slices.ContainsFunc(m.Fleet(), func(server *api.Server) bool { return strings.EqualFold(server.GetName(), name) }) {
		return nil, fault.New(revision.ErrInvalid, "a server in this fleet is already named %s. Choose another name", name)
	}
	taken, err := p.ServerNameTaken(ctx, name)
	if err != nil {
		return nil, fault.New(revision.ErrInvalid, "%w", err)
	}
	if taken {
		return nil, fault.New(revision.ErrInvalid, "Hetzner already has a server named %s. Choose another name", name)
	}
	c, err := p.Catalog(ctx)
	if err != nil {
		return nil, fault.New(revision.ErrInvalid, "%w", err)
	}
	m.order(&c)
	location := req.GetLocation()
	if location == "" && len(c.Locations) > 0 {
		location = c.Locations[0].Name
	}
	byCost(c.Types, location)
	t := choose(c.Types, req.GetServerType())
	if req.GetServerType() == "" {
		for _, candidate := range c.Types {
			if usable(candidate, location) {
				t = candidate
				break
			}
		}
	}
	image := req.GetImage()
	if image == "" {
		for _, i := range c.Images {
			if i.Architecture == t.Architecture {
				image = i.Name
				break
			}
		}
	}
	if choose(c.Locations, location).Name == "" || !usable(t, location) || image == "" ||
		choose(c.Images, image).Architecture != t.Architecture ||
		req.GetSshKey() != "" && choose(c.Keys, req.GetSshKey()).Name == "" {
		return nil, fault.New(revision.ErrInvalid, "choose a compatible location, server type, image and optional SSH key from Hetzner")
	}
	ref, err := m.ref(ctx, cloud.ServerKind, name)
	if err != nil {
		return nil, err
	}
	if assignment == nil {
		assignment = map[string]string{}
	}
	if assignment["region"] == "" {
		assignment["region"] = location
	}
	price := cost(at(t.Prices, location))
	sshNote := "No SSH key. Dockwell connects through the agent."
	var publicKey string
	if supplied := strings.TrimSpace(req.GetSshPublicKey()); supplied != "" {
		pub, _, opts, rest, err := ssh.ParseAuthorizedKey([]byte(supplied))
		if err != nil || len(opts) != 0 || len(bytes.TrimSpace(rest)) != 0 || len(supplied) > 16<<10 || req.GetSshKey() != "" {
			return nil, fault.New(revision.ErrInvalid, "choose one project key or paste one SSH public key without options")
		}
		publicKey = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub)))
		sshNote = "Cloud-init installs the public key " + ssh.FingerprintSHA256(pub) + "."
	} else if req.GetSshKey() != "" {
		sshNote = "Hetzner installs the SSH key " + req.GetSshKey() + "."
	}
	return m.propose(ctx, by, "Create "+name+" on Hetzner",
		revision.Edit{Ref: ref, MustCreate: true, Spec: &spec.CloudServerSpec{
			Provider: Hetzner,
			Location: location, ServerType: t.Name, Image: image, SshKey: req.GetSshKey(), SshPublicKey: publicKey, Labels: assignment,
			ConnectionRevision: int32(project.Revision), Cost: price, //nolint:gosec // the revision number fits the public API
		}},
		revision.Note{Ref: ref, Message: fmt.Sprintf("%s in %s with %s. Hetzner lists %s before usage charges.", t.Name, location, image, price)},
		revision.Note{Ref: ref, Message: sshNote})
}

// planLabels checks a new server's name and gives the labels it joins with.
func planLabels(name string, req *api.PlanProvisionServerRequest) (map[string]string, error) {
	if err := (cloud.Server{}).CheckName(name); err != nil {
		return nil, fault.New(revision.ErrInvalid, "%w", err)
	}
	assignment, err := labels.Apply(nil, req.GetLabels(), nil)
	if err != nil {
		return nil, fault.New(revision.ErrInvalid, "%w", err)
	}
	if req.GetPool() != "" {
		if assignment == nil {
			assignment = map[string]string{}
		}
		if v := assignment["pool"]; v != "" && v != req.GetPool() {
			return nil, fault.New(revision.ErrInvalid, "choose one pool for this server")
		}
		assignment["pool"] = req.GetPool()
	}
	if err := resource.CheckLabels(assignment); err != nil {
		return nil, fault.New(revision.ErrInvalid, "%w", err)
	}
	return assignment, nil
}

func (m *Manager) asset(ctx context.Context, id string) (store.CloudAsset, error) {
	var a store.CloudAsset
	err := m.DB.View(ctx, func(tx *store.Tx) (err error) {
		a, err = tx.CloudAsset(ctx, id)
		return err
	})
	return a, err
}

func (m *Manager) namedAsset(ctx context.Context, kind resource.Kind, name string) (store.Resource, store.CloudAsset, error) {
	ref, err := m.ref(ctx, kind, name)
	if err != nil {
		return store.Resource{}, store.CloudAsset{}, err
	}
	var row store.Resource
	var a store.CloudAsset
	err = m.DB.View(ctx, func(tx *store.Tx) error {
		row, err = tx.GetResource(ctx, string(kind), ref.Scope, name)
		if err != nil {
			return err
		}
		a, err = tx.CloudAsset(ctx, row.ID)
		if err == nil && kind == cloud.EntryKind && store.HistoricalEntry(a.State) {
			return store.ErrNotFound
		}
		return err
	})
	return row, a, err
}

// PlanDeleteServer reviews deleting an asset with no active server in the fleet.
func (m *Manager) PlanDeleteServer(ctx context.Context, name string, by revision.By) (*revision.Plan, error) {
	row, a, err := m.namedAsset(ctx, cloud.ServerKind, name)
	if errors.Is(err, store.ErrNotFound) {
		return nil, fault.New(revision.ErrInvalid, "there is no Hetzner server by that name to delete")
	}
	if err != nil {
		return nil, err
	}
	if a.State == stateCreating {
		return nil, fault.New(revision.ErrInvalid, "this server's provisioning is still running. Open its change to follow it")
	}
	if providerOf(a) != Hetzner {
		return m.planDeleteAt(ctx, row, a, by)
	}
	if err := m.checkOutsideFleet(ctx, a.ServerID); err != nil {
		return nil, err
	}
	edit, note := cloudDelete(row, a)
	return m.propose(ctx, by, "Delete "+name+" at Hetzner", edit, note)
}

func (m *Manager) checkOutsideFleet(ctx context.Context, serverID string) error {
	if serverID == "" {
		return nil
	}
	return m.DB.View(ctx, func(tx *store.Tx) error {
		server, err := tx.GetServer(ctx, serverID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if server.RevokedAt == nil {
			return fault.New(revision.ErrInvalid, "remove the server from the fleet and choose to delete it at Hetzner in the same plan")
		}
		return nil
	})
}

func cloudDelete(row store.Resource, a store.CloudAsset) (revision.Edit, revision.Note) {
	ref := resource.Ref{Kind: cloud.ServerKind, Scope: row.Scope, Name: row.Name}
	return revision.Edit{Ref: ref, Base: row.Revision},
		revision.Note{Ref: ref, Message: fmt.Sprintf("Permanently delete %s at %s and lose its local disks and backups stored only on them.", a.Name, Title(providerOf(a)))}
}

// Removal returns the provider deletion edit to run after server evacuation,
// with what the plan says is lost.
func (m *Manager) Removal(ctx context.Context, serverID string) (revision.Edit, []revision.Note, error) {
	var assets []store.CloudAsset
	err := m.DB.View(ctx, func(tx *store.Tx) (err error) {
		assets, err = tx.CloudAssets(ctx, string(cloud.ServerKind))
		return err
	})
	if err != nil {
		return revision.Edit{}, nil, err
	}
	for i := range assets {
		a := &assets[i]
		if a.ServerID != serverID || a.State != stateReady {
			continue
		}
		var row store.Resource
		err := m.DB.View(ctx, func(tx *store.Tx) (err error) {
			row, err = tx.GetResourceByID(ctx, a.ResourceID)
			return err
		})
		if err != nil {
			return revision.Edit{}, nil, err
		}
		edit, note := cloudDelete(row, *a)
		if providerOf(*a) != Hetzner {
			notes, err := m.removalNotes(ctx, *a, note)
			return edit, notes, err
		}
		return edit, []revision.Note{note}, nil
	}
	return revision.Edit{}, nil, fault.New(revision.ErrInvalid, "this server has no Hetzner resource managed by Dockwell")
}

func (m *Manager) record(ctx context.Context, a store.CloudAsset) error {
	return m.DB.Update(ctx, func(tx *store.Tx) error { return tx.PutCloudAsset(ctx, a) })
}

func (m *Manager) forget(ctx context.Context, id string) error {
	return m.DB.Update(ctx, func(tx *store.Tx) error { return tx.DeleteCloudAsset(ctx, id) })
}

const operationTimeout = 2 * time.Minute
