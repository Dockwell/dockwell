// SPDX-License-Identifier: AGPL-3.0-only

package provision

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	api "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/identity"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/cloud"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

// The states of a server receipt beyond Hetzner's (ADR 0146): a create whose
// answer was lost, and one an admin resolved.
const (
	stateUnsure = "unsure"
	stateClosed = "closed"
	// stateDeleting is a resolution whose deletions DigitalOcean hasn't confirmed.
	stateDeleting = "deleting"
)

func (m *Manager) log() *slog.Logger {
	if m.Logger != nil {
		return m.Logger
	}
	return slog.Default()
}

// serversFor is a provider's client for a token.
func (m *Manager) serversFor(provider, token string) Servers {
	if provider == Hetzner {
		return asHetznerServers(m.provider(token))
	}
	if m.Servers != nil {
		return m.Servers(provider, token)
	}
	if provider == Vultr {
		return newVultr(token, m.VultrBase, &m.vultrBudget, m.WaysOut())
	}
	return newDigitalOcean(token, m.DigitalOceanBase, &m.doBudget)
}

// WaysOut are the addresses the control server reaches the internet from, as
// ADR 0034 knows them, which a provider's API access control must allow, as
// Vultr's does (ADR 0146).
func (m *Manager) WaysOut() []string {
	var out []string
	if m.Fleet == nil {
		return out
	}
	for _, s := range m.Fleet() {
		if !s.GetControlServer() {
			continue
		}
		for _, a := range []string{s.GetNetwork().GetIpv4().GetAddress(), s.GetNetwork().GetIpv6().GetAddress(), s.GetInventory().GetOutboundAddress()} {
			if a != "" && !slices.Contains(out, a) {
				out = append(out, a)
			}
		}
	}
	return out
}

// projectAt reads a provider's connection, and its token when withToken.
func (m *Manager) projectAt(ctx context.Context, provider string, withToken bool) (store.Resource, *spec.CloudProject, error) {
	var row store.Resource
	var project *spec.CloudProject
	err := m.DB.View(ctx, func(tx *store.Tx) error {
		org, err := tx.Organization(ctx)
		if err != nil {
			return err
		}
		row, err = tx.GetResource(ctx, string(cloud.ProjectKind), org.ID, provider)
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
		var ok bool
		if project, ok = raw.(*spec.CloudProject); !ok {
			return fmt.Errorf("could not read the %s connection", Title(provider))
		}
		return nil
	})
	return row, project, err
}

// connectedAt is a connected provider's client, or the words to connect it.
func (m *Manager) connectedAt(ctx context.Context, provider string) (store.Resource, Servers, error) {
	row, project, err := m.projectAt(ctx, provider, true)
	if errors.Is(err, store.ErrNotFound) {
		return row, nil, fault.New(revision.ErrInvalid, "connect %s in Integrations first", Title(provider))
	}
	if err != nil {
		return row, nil, err
	}
	return row, m.serversFor(provider, project.GetApiToken()), nil
}

// assetsAt lists a provider's server receipts.
func (m *Manager) assetsAt(ctx context.Context, provider string) ([]store.CloudAsset, error) {
	var all []store.CloudAsset
	if err := m.DB.View(ctx, func(tx *store.Tx) (err error) {
		all, err = tx.CloudAssets(ctx, string(cloud.ServerKind))
		return err
	}); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(a store.CloudAsset) bool { return providerOf(a) != provider }), nil
}

// tokenFingerprint tells tokens apart without showing one.
func tokenFingerprint(token string) string {
	sum := sha256.Sum256([]byte("dockwell cloud token\x00" + token))
	return hex.EncodeToString(sum[:8])
}

// PlanCloudProject plans connecting, replacing or disconnecting a provider's
// token (ADR 0146). Hetzner's runs as PlanHetznerProject does.
func (m *Manager) PlanCloudProject(ctx context.Context, req *api.PlanCloudProjectRequest, by revision.By) (*revision.Plan, error) {
	switch req.GetProvider() {
	case Hetzner:
		return m.PlanProject(ctx, &api.PlanHetznerProjectRequest{ApiToken: req.GetApiToken(), Disconnect: req.GetDisconnect()}, by)
	case DigitalOcean, Vultr:
	default:
		return nil, fault.New(revision.ErrInvalid, "choose Hetzner, DigitalOcean or Vultr")
	}
	if req.GetRetireOpen() {
		return m.planRetire(ctx, req, by)
	}
	words := connectWords[req.GetProvider()]
	provider, title := req.GetProvider(), Title(req.GetProvider())
	ref, err := m.ref(ctx, cloud.ProjectKind, provider)
	if err != nil {
		return nil, err
	}
	edit := revision.Edit{Ref: ref}
	var notes []revision.Note
	_, _, err = m.projectAt(ctx, provider, false)
	connected := err == nil
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	// Each summary is a literal, so the panel words it in the reader's language.
	summary := words.connect
	if req.GetDisconnect() {
		if req.GetApiToken() != "" {
			return nil, fault.New(revision.ErrInvalid, "leave the token blank when disconnecting %s", title)
		}
		if err := m.refuseWhileOpen(ctx, provider); err != nil {
			return nil, err
		}
		summary = words.disconnect
		notes = append(notes, revision.Note{Ref: ref, Message: "Dockwell stops using the token. Servers it made keep running at " + title + ", and keep billing. Connect the same account again to manage them."})
	} else {
		s := &spec.CloudProject{Provider: provider, ApiToken: strings.TrimSpace(req.GetApiToken())}
		if err := (cloud.Project{}).Validate(s); err != nil {
			return nil, fault.New(revision.ErrInvalid, "%w", err)
		}
		check, err := m.checkAccount(ctx, provider, s.GetApiToken(), nil)
		if err != nil {
			return nil, err
		}
		s.AccountId = check.Account.Binding
		if connected {
			summary = words.replace
		}
		account := cmp.Or(check.Account.Name, check.Account.Binding)
		notes = append(notes,
			revision.Note{Ref: ref, Message: fmt.Sprintf("The token reaches the %s account %s. Dockwell checked it with reads alone and seals it on the control plane.", title, account)})
		if !m.bound(ctx, provider, check) {
			// Nothing ties the account: the admin confirms it's the one meant.
			notes = append(notes, revision.Note{Ref: ref, Message: fmt.Sprintf("%s gives no account ID, so Dockwell can't tell whether this is the account its servers will be in. Check it's %s, %s.",
				title, cmp.Or(check.Account.Name, "the account"), cmp.Or(check.Account.Email, "with no email given"))})
		}
		notes = append(notes, revision.Note{Ref: ref, Message: unprovenDelete(provider)})
		edit.Spec = s
	}
	return m.Engine.Propose(ctx, revision.Proposal{
		Summary: summary, Actor: by.Actor, Via: by.Via, Edits: []revision.Edit{edit}, Notes: notes,
		IfNothing: fault.New(revision.ErrInvalid, "this change would leave the %s connection as it is", title),
	})
}

func unprovenDelete(provider string) string {
	return "Dockwell can't check that this token may delete servers. If it can't, a server left after a failed setup has to be deleted at " +
		Title(provider) + " by hand, and it's billed until then."
}

// checkAccount checks a token with reads: its scopes, that it reaches the
// account every open receipt was made under, and that it still sees every
// server Dockwell recorded there (ADR 0146). The receipts keep the account
// they were made under, so a disconnect and a reconnect can't move them to
// another one.
func (m *Manager) checkAccount(ctx context.Context, provider, token string, retiring []*spec.CloudRetire) (Check, error) {
	p := m.serversFor(provider, token)
	check, err := p.Check(ctx)
	if err != nil {
		return Check{}, fault.New(revision.ErrInvalid, "%w", err)
	}
	if lacking := check.Lacking(); len(lacking) > 0 {
		return Check{}, fault.New(revision.ErrInvalid, "the %s token lacks %s, so Dockwell can't read what it needs. Make a token with the scopes Integrations lists",
			Title(provider), strings.Join(lacking, ", "))
	}
	_, current, err := m.projectAt(ctx, provider, true)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return Check{}, err
	}
	if bound := current.GetAccountId(); bound != "" && bound != check.Account.Binding {
		return Check{}, fault.New(revision.ErrInvalid, "the new token reaches another %s account than the one Dockwell's servers are in. Use a token of that account", Title(provider))
	}
	assets, err := m.assetsAt(ctx, provider)
	if err != nil {
		return Check{}, err
	}
	// What a plan retires binds nothing and needs no reading, while it's still
	// as the plan read it: one that moved since is checked as any other.
	assets = slices.DeleteFunc(assets, func(a store.CloudAsset) bool { return pinned(retiring, a) })
	if provider == DigitalOcean {
		entries, err := m.entries(ctx)
		if err != nil {
			return Check{}, err
		}
		for j := range entries {
			a := entries[j]
			if a.Provider != provider || store.HistoricalEntry(a.State) || pinned(retiring, a) {
				continue
			}
			if a.Account != check.Account.Binding {
				return Check{}, fault.New(revision.ErrInvalid, "the new token cannot reach %s's DigitalOcean account", a.Name)
			}
			if a.ProviderKey == "" {
				continue
			}
			client, ok := p.(Addresses)
			if !ok {
				return Check{}, errAddressRead
			}
			if _, err := client.Address(ctx, a.ProviderKey); err != nil {
				return Check{}, fault.New(revision.ErrInvalid, "the new token can't read %s's reserved IP at DigitalOcean", a.Name)
			}
		}
	}
	if check.Account.Binding == "" {
		if err := unboundAccount(provider, assets); err != nil {
			return Check{}, err
		}
	}
	for i := range assets {
		a := &assets[i]
		if settled(*a) {
			continue
		}
		if a.Account != "" && a.Account != check.Account.Binding {
			return Check{}, fault.New(revision.ErrInvalid, "the new token reaches another %s account than the one %s was made in. Use a token of that account", Title(provider), a.Name)
		}
		// The account it was made in is proof enough: there, a server the new
		// token can't find is one that's gone, which the next delete confirms.
		// Where the provider gives no account ID, as Vultr doesn't, reading each
		// recorded server is the only proof.
		if bound := cmp.Or(a.Account, current.GetAccountId()); a.ProviderKey == "" || bound != "" && bound == check.Account.Binding {
			continue
		}
		if _, err := p.Server(ctx, a.ProviderKey); errors.Is(err, ErrMissing) {
			return Check{}, fault.New(revision.ErrInvalid, "the new token can't see %s at %s. Use a token of the account that made it", a.Name, Title(provider))
		} else if err != nil {
			return Check{}, fault.New(revision.ErrInvalid, "%w", err)
		}
	}
	return check, nil
}

// checkProjectCommitAt checks a provider's token again as its connection
// commits, so a plan can't commit a token that no longer reaches the account,
// or a disconnect while a receipt is open (ADR 0146).
func (m *Manager) checkProjectCommitAt(ctx context.Context, provider string, s *spec.CloudProject) (func(*store.Tx) error, error) {
	if len(s.GetRetire()) > 0 {
		return m.checkRetireCommit(ctx, provider, s)
	}
	if s == nil {
		if err := m.refuseWhileOpen(ctx, provider); err != nil {
			return nil, fault.New(revision.ErrStale, "%w", err)
		}
		return func(tx *store.Tx) error {
			if err := checkDisconnectEntries(ctx, tx, provider); err != nil {
				return fault.New(revision.ErrStale, "%w", err)
			}
			all, err := tx.CloudAssets(ctx, string(cloud.ServerKind))
			if err != nil {
				return err
			}
			for i := range all {
				if a := &all[i]; providerOf(*a) == provider && open(*a) {
					return fault.New(revision.ErrStale, "%s at %s is still open. Review it on the Servers page, then disconnect", a.Name, Title(provider))
				}
			}
			// A closed create at a provider with no account ID can't prove, after
			// a disconnect, that a later connection is the same account: its
			// search is suspended rather than run under another (ADR 0146).
			for i := range all {
				if a := all[i]; providerOf(a) == provider && settled(a) && a.Account == "" {
					a.Account = suspendedAccount
					if err := tx.PutCloudAsset(ctx, a); err != nil {
						return err
					}
				}
			}
			return nil
		}, nil
	}
	var checkedEntries []store.CloudAsset
	if provider == DigitalOcean {
		var err error
		checkedEntries, err = m.entries(ctx)
		if err != nil {
			return nil, err
		}
	}
	check, err := m.checkAccount(ctx, provider, s.GetApiToken(), nil)
	if err != nil {
		return nil, err
	}
	if s.GetAccountId() != check.Account.Binding {
		return nil, fault.New(revision.ErrStale, "the token reaches another %s account than it did when the plan was made. Review a new plan", Title(provider))
	}
	_, current, err := m.projectAt(ctx, provider, true)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	if provider == DigitalOcean {
		// An address recorded during the token checks wasn't necessarily
		// read with this token. Let the admin review again in that case.
		return func(tx *store.Tx) error {
			entries, err := tx.CloudAssets(ctx, string(cloud.EntryKind))
			if err != nil {
				return err
			}
			for i := range entries {
				a := &entries[i]
				if a.Provider != provider || store.HistoricalEntry(a.State) {
					continue
				}
				if !slices.ContainsFunc(checkedEntries, func(prior store.CloudAsset) bool {
					return prior.ResourceID == a.ResourceID && prior.ChangeID == a.ChangeID && prior.Version == a.Version
				}) {
					return revision.ErrStale
				}
			}
			return nil
		}, nil
	}
	if check.Account.Binding != "" || current.GetApiToken() == s.GetApiToken() {
		return nil, nil
	}
	return func(tx *store.Tx) error { return suspendUnproven(ctx, tx, provider, nil) }, nil
}

// suspendUnproven marks the retired receipts at a provider with no account ID
// as of an unproven account when a new token reaches one nothing Dockwell
// still holds there binds: what that token can't see isn't gone, so it never
// closes them (ADR 0146).
func suspendUnproven(ctx context.Context, tx *store.Tx, provider string, retiring []*spec.CloudRetire) error {
	all, err := tx.CloudAssets(ctx, string(cloud.ServerKind))
	if err != nil {
		return err
	}
	if slices.ContainsFunc(all, func(a store.CloudAsset) bool {
		return providerOf(a) == provider && a.ProviderKey != "" && !settled(a) && !pinned(retiring, a)
	}) {
		return nil
	}
	for i := range all {
		if a := all[i]; providerOf(a) == provider && (a.ServerRetired() || pinned(retiring, a)) && a.Account == "" {
			a.Account = suspendedAccount
			if err := tx.PutCloudAsset(ctx, a); err != nil {
				return err
			}
		}
	}
	return nil
}

// suspendedAccount marks a receipt whose account a disconnect left unproven:
// no account's token searches for it again.
const suspendedAccount = "suspended: disconnected"

// open reports a receipt whose server may exist and be billed with nobody
// else watching it: a create under way or whose answer was lost, a cleanup
// that failed, or deletions DigitalOcean hasn't confirmed. It stays in the
// admin's view, and keeps its provider connected, until it's resolved
// (ADR 0146).
func open(a store.CloudAsset) bool {
	if a.Kind == string(cloud.EntryKind) {
		return !store.HistoricalEntry(a.State)
	}
	switch a.State {
	case stateCreating, stateUnsure, stateCleanup, stateDeleting:
		return true
	}
	return false
}

// settled reports a receipt Dockwell no longer acts on: closed, or retired
// under a revoked key. Neither binds an account nor blocks a key (ADR 0146).
func settled(a store.CloudAsset) bool {
	return a.ServerClosed() || a.ServerRetired()
}

// pinned reports a receipt a retirement names, still at the version its plan
// read.
func pinned(retiring []*spec.CloudRetire, a store.CloudAsset) bool {
	return slices.ContainsFunc(retiring, func(r *spec.CloudRetire) bool {
		return r.GetReceipt() == a.ResourceID && r.GetVersion() == a.Version
	})
}

// refuseWhileOpen refuses disconnecting a provider while a receipt there is
// open: the token is what lets Dockwell find and delete what it may have made.
func checkDisconnectEntries(ctx context.Context, tx *store.Tx, provider string) error {
	if provider != DigitalOcean {
		return nil
	}
	rows, err := tx.CloudAssets(ctx, string(cloud.EntryKind))
	if err != nil {
		return err
	}
	for i := range rows {
		a := rows[i]
		if a.Provider == provider && !store.HistoricalEntry(a.State) {
			return entryDisconnect(a)
		}
	}
	return nil
}

func (m *Manager) refuseWhileOpen(ctx context.Context, provider string) error {
	if err := m.DB.View(ctx, func(tx *store.Tx) error { return checkDisconnectEntries(ctx, tx, provider) }); err != nil {
		return fault.New(revision.ErrInvalid, "%w", err)
	}
	assets, err := m.assetsAt(ctx, provider)
	if err != nil {
		return err
	}
	for i := range assets {
		if a := &assets[i]; open(*a) {
			return fault.New(revision.ErrInvalid, "%s at %s is still open, and may be billed. Review it on the Servers page, then disconnect", a.Name, Title(provider))
		}
	}
	return nil
}

// Accounts is what anyone who sees the fleet may know of each provider
// (ADR 0146): connected or not, and counts.
func (m *Manager) Accounts(ctx context.Context) (*api.ListCloudAccountsResponse, error) {
	out := &api.ListCloudAccountsResponse{}
	var all []store.CloudAsset
	kept := map[string]bool{}
	if err := m.DB.View(ctx, func(tx *store.Tx) (err error) {
		if all, err = tx.CloudAssets(ctx, string(cloud.ServerKind)); err != nil {
			return err
		}
		for i := range all {
			if ok, err := keptAt(ctx, tx, all[i]); err != nil {
				return err
			} else if ok {
				kept[all[i].ResourceID] = true
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	for _, provider := range Providers {
		_, _, err := m.projectAt(ctx, provider, false)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		summary := &api.CloudProviderSummary{Provider: provider, Connected: err == nil}
		if provider == Vultr {
			summary.AllowFrom = m.WaysOut()
		}
		for i := range all {
			a := &all[i]
			if providerOf(*a) != provider {
				continue
			}
			switch {
			case kept[a.ResourceID]:
				summary.Servers++
				summary.Kept++
			case a.State == stateReady:
				summary.Servers++
			case a.State == stateCleanup:
				summary.Servers++
				summary.NeedsReview++
			case a.State == stateUnsure || a.State == stateDeleting:
				summary.NeedsReview++
			case a.ServerRetired():
				summary.Retired++
			}
		}
		if provider == DigitalOcean {
			entries, err := m.entries(ctx)
			if err != nil {
				return nil, err
			}
			for j := range entries {
				a := entries[j]
				if a.Provider != provider {
					continue
				}
				if a.EntryRetired() {
					summary.Retired++
				} else if a.State == stateUnsure || a.State == stateReview || a.State == stateDeleting || a.State == stateConfirming || a.State == stateCleanup {
					summary.NeedsReview++
				}
			}
		}
		out.Providers = append(out.Providers, summary)
	}
	return out, nil
}

// keptAt reports a server removed from the fleet but kept at its provider,
// which bills it until someone deletes it there.
func keptAt(ctx context.Context, tx *store.Tx, a store.CloudAsset) (bool, error) {
	if a.State != stateReady || a.ServerID == "" {
		return false, nil
	}
	server, err := tx.GetServer(ctx, a.ServerID)
	if errors.Is(err, store.ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return server.RevokedAt != nil, nil
}

// CatalogAt reads a connected provider's live catalog and its token's checks.
func (m *Manager) CatalogAt(ctx context.Context, provider string) (*api.ListCloudCatalogResponse, error) {
	if !known(provider) {
		return nil, fault.New(revision.ErrInvalid, "choose Hetzner, DigitalOcean or Vultr")
	}
	_, p, err := m.connectedAt(ctx, provider)
	if err != nil {
		return nil, err
	}
	out := &api.ListCloudCatalogResponse{Provider: provider}
	check, err := p.Check(ctx)
	if err != nil {
		return nil, fault.New(revision.ErrInvalid, "%w", err)
	}
	list, err := p.Catalog(ctx)
	if err != nil {
		return nil, fault.New(revision.ErrInvalid, "%w", err)
	}
	m.order(&list)
	for _, s := range check.Scopes {
		state := api.CloudCheck_STATE_UNKNOWN
		switch {
		case s.Name == "ssh_key:read" || s.State == ScopeHas:
			// The catalog just read the keys, which proves it.
			state = api.CloudCheck_STATE_HAS
		case s.State == ScopeLacks:
			state = api.CloudCheck_STATE_LACKS
		}
		out.Checks = append(out.Checks, &api.CloudCheck{Scope: s.Name, State: state})
	}
	out.Locations, out.Sizes, out.Images, out.SshKeys = choices(list.Locations), choices(list.Types), choices(list.Images), choices(list.Keys)
	out.Pools = m.pools()
	return out, nil
}

func (m *Manager) pools() []string {
	var out []string
	if m.Fleet != nil {
		for _, s := range m.Fleet() {
			if pool := s.GetLabels()["pool"]; pool != "" && !slices.Contains(out, pool) {
				out = append(out, pool)
			}
		}
		slices.Sort(out)
	}
	return out
}

var costWords = regexp.MustCompile(`^(\S+) (\S+)/month(?: \((\S+) (\S+)/hour\))?$`)

// costOf splits a plan's recorded cost into its monthly and hourly prices.
func costOf(cost string) (monthly, hourly string) {
	m := costWords.FindStringSubmatch(cost)
	if m == nil {
		return "", ""
	}
	monthly = m[1] + " " + m[2]
	if m[4] != "" {
		hourly = m[3] + " " + m[4]
	}
	return monthly, hourly
}

// Review is what an admin reviews at one provider (ADR 0146): the account, the
// servers Dockwell made there with their recorded cost, those kept outside the
// fleet, and each create whose answer was lost, with the servers that carry
// its marker and those a resolution still deletes.
func (m *Manager) Review(ctx context.Context, provider string) (*api.ListCloudReviewResponse, error) {
	if !known(provider) {
		return nil, fault.New(revision.ErrInvalid, "choose Hetzner, DigitalOcean or Vultr")
	}
	out := &api.ListCloudReviewResponse{}
	row, project, err := m.projectAt(ctx, provider, true)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	var p Servers
	if err == nil {
		out.Account = &api.CloudAccount{
			Provider: provider, Binding: project.GetAccountId(), Fingerprint: tokenFingerprint(project.GetApiToken()),
		}
		_ = m.DB.View(ctx, func(tx *store.Tx) error {
			c, err := tx.GetChange(ctx, row.ChangeID)
			if err == nil && !c.AppliedAt.IsZero() {
				out.Account.CheckedAt = timestamppb.New(c.AppliedAt)
			}
			return err
		})
		p = m.serversFor(provider, project.GetApiToken())
	}
	assets, err := m.assetsAt(ctx, provider)
	if err != nil {
		return nil, err
	}
	for i := range assets {
		a := &assets[i]
		switch {
		case a.State == stateReady, a.State == stateCleanup, a.ServerRetired():
			server := cloudServer(*a)
			server.Retired = a.ServerRetired()
			server.Monthly, server.Hourly = costOf(m.recordedCost(ctx, *a))
			if err := m.DB.View(ctx, func(tx *store.Tx) (err error) {
				server.Kept, err = keptAt(ctx, tx, *a)
				return err
			}); err != nil {
				return nil, err
			}
			out.Servers = append(out.Servers, server)
		case a.State == stateUnsure, a.State == stateDeleting:
			out.Unresolved = append(out.Unresolved, m.unresolved(ctx, p, *a))
		}
	}
	if provider == DigitalOcean {
		return out, m.reviewAddresses(ctx, out)
	}
	return out, nil
}

// recordedCost is the cost a receipt's own plan recorded, read from the
// revision its creating change made, so it outlives the server's removal and
// isn't another server's of the same name.
func (m *Manager) recordedCost(ctx context.Context, a store.CloudAsset) string {
	var cost string
	_ = m.DB.View(ctx, func(tx *store.Tx) error {
		row, err := tx.GetResourceByID(ctx, a.ResourceID)
		if err != nil {
			return err
		}
		for n := row.Revision; n >= 1; n-- {
			rev, err := tx.GetRevision(ctx, a.ResourceID, n)
			if err != nil {
				return err
			}
			if rev.ChangeID != a.ChangeID || len(rev.Spec) == 0 {
				continue
			}
			raw, err := m.Secrets.Decode(ctx, tx, store.InRevision(rev.ID, rev.Kind, rev.Revision), rev.Spec)
			if s, ok := raw.(*spec.CloudServerSpec); ok && err == nil {
				cost = s.GetCost()
			}
			return err
		}
		return nil
	})
	return cost
}

// unresolved describes a lost create, with the servers that carry its marker
// now, or as the last search found them when the provider can't be read.
func (m *Manager) unresolved(ctx context.Context, p Servers, a store.CloudAsset) *api.UnresolvedCloudCreate {
	out := &api.UnresolvedCloudCreate{Provider: providerOf(a), Receipt: a.ResourceID, Name: a.Name, Deleting: ids(a.PendingDelete)}
	if !a.AttemptedAt.IsZero() {
		out.AttemptedAt = timestamppb.New(a.AttemptedAt)
	}
	var held bool
	_ = m.DB.View(ctx, func(tx *store.Tx) (err error) {
		held, err = tx.DNSWorkHeld(ctx)
		return err
	})
	if len(out.Deleting) > 0 && held {
		at := Title(providerOf(a))
		out.Failure = fmt.Sprintf("Deleting %s at %s is paused after the restore, so it may still be billed. Stop the previous control plane, then resume provider work in Integrations.",
			strings.Join(out.Deleting, ", "), at)
	} else if len(out.Deleting) > 0 && !a.FailedAt.IsZero() {
		at := Title(providerOf(a))
		out.Failure = fmt.Sprintf("%s didn't confirm deleting %s, so it may still be billed. Let the token delete servers, or delete it at %s; Dockwell tries again every hour and closes this once %s says it's gone.",
			at, strings.Join(out.Deleting, ", "), at, at)
	}
	var found []Server
	var err error
	if p != nil {
		found, err = p.FindServers(ctx, a.Marker)
	}
	if p == nil || err != nil {
		for _, id := range strings.Split(a.Configured, ",") {
			if id != "" {
				found = append(found, Server{ID: id})
			}
		}
	}
	for i := range found {
		s := &found[i]
		c := &api.CloudCandidate{Id: s.ID, Ipv4: address(s.Address), Ipv6: address(s.IPv6), Tags: s.Tags}
		if !s.Created.IsZero() {
			c.CreatedAt = timestamppb.New(s.Created)
		}
		out.Candidates = append(out.Candidates, c)
	}
	_ = m.DB.View(ctx, func(tx *store.Tx) error {
		events, err := tx.EventsSince(ctx, identity.CloudJoinAttempt, a.AttemptedAt.Add(-time.Minute), 500)
		for i := range events {
			e := &events[i]
			if e.Subject == a.TokenID && a.TokenID != "" && !slices.Contains(out.JoinAttempts, e.Detail) {
				out.JoinAttempts = append(out.JoinAttempts, e.Detail)
			}
		}
		return err
	})
	return out
}

// editProvider is where an edit's server is: its spec's provider, or its
// receipt's when it has no spec.
func (m *Manager) editProvider(ctx context.Context, edit revision.CloudEdit) (string, error) {
	for _, s := range []any{edit.After, edit.Before} {
		if entry, ok := s.(*spec.FleetEntry); ok && entry.GetProvider() != "" {
			return entry.GetProvider(), nil
		}
		if server, ok := s.(*spec.CloudServerSpec); ok && server != nil && server.GetProvider() != "" {
			return server.GetProvider(), nil
		}
	}
	a, err := m.asset(ctx, edit.ID)
	if errors.Is(err, store.ErrNotFound) {
		return Hetzner, nil
	}
	if err != nil {
		return "", err
	}
	return providerOf(a), nil
}

func providerSteps(provider string, edit revision.CloudEdit) func(resource.Action, resource.ProviderAction, string) resource.Step {
	return func(action resource.Action, providerAction resource.ProviderAction, to string) resource.Step {
		return resource.Step{Ref: edit.Ref, Decision: resource.Decision{
			Action: action, Destroys: providerAction == resource.ProviderDeleteServer,
			Provider: &resource.ProviderStep{Provider: provider, ProviderKind: provider, Action: providerAction, Name: edit.Ref.Name, To: to},
		}}
	}
}

// ids splits a receipt's comma-separated server IDs.
func ids(list string) []string {
	var out []string
	for _, id := range strings.Split(list, ",") {
		if id != "" && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}

// ProviderAt is the provider a fleet server was created at, as the product
// names it, or empty for one that joined by ticket.
func (m *Manager) ProviderAt(ctx context.Context, serverID string) string {
	a, ok := m.receiptOf(ctx, serverID)
	if !ok {
		return ""
	}
	return Title(providerOf(a))
}

// KeptNotes say, for a server removed from the fleet but kept at a provider
// other than Hetzner, that the provider bills it until someone deletes it
// there, and where to do that (ADR 0146).
func (m *Manager) KeptNotes(ctx context.Context, serverID string) []revision.Note {
	a, ok := m.receiptOf(ctx, serverID)
	if !ok || providerOf(a) == Hetzner {
		return nil
	}
	at := Title(providerOf(a))
	line := fmt.Sprintf("%s stays at %s and is billed there until you delete it. It stays on the Servers page, with Delete at %s.", a.Name, at, at)
	if monthly, hourly := costOf(m.recordedCost(ctx, a)); hourly != "" {
		line = fmt.Sprintf("%s stays at %s and is billed there, %s an hour, until you delete it. It stays on the Servers page, with Delete at %s.", a.Name, at, hourly, at)
	} else if monthly != "" {
		line = fmt.Sprintf("%s stays at %s and is billed there, %s a month, until you delete it. It stays on the Servers page, with Delete at %s.", a.Name, at, monthly, at)
	}
	return []revision.Note{{Reason: "cloud_server_kept", Names: []string{a.Name}, Message: line}}
}

func (m *Manager) receiptOf(ctx context.Context, serverID string) (store.CloudAsset, bool) {
	var found store.CloudAsset
	ok := false
	_ = m.DB.View(ctx, func(tx *store.Tx) error {
		all, err := tx.CloudAssets(ctx, string(cloud.ServerKind))
		for i := range all {
			if all[i].ServerID == serverID && serverID != "" && all[i].State == stateReady {
				found, ok = all[i], true
			}
		}
		return err
	})
	return found, ok
}

// unboundAccount refuses a key while a create at a provider that gives no
// account ID is unresolved and no server Dockwell recorded there binds the
// account: nothing would tell which account the key reaches (ADR 0146).
func unboundAccount(provider string, assets []store.CloudAsset) error {
	if slices.ContainsFunc(assets, func(a store.CloudAsset) bool { return a.ProviderKey != "" && !settled(a) }) {
		return nil
	}
	if i := slices.IndexFunc(assets, open); i >= 0 {
		return fault.New(revision.ErrInvalid, "%s's create at %s is unresolved, so Dockwell can't tell which account the new key reaches. Resolve it on the Servers page first",
			assets[i].Name, Title(provider))
	}
	return nil
}

// bound reports whether a provider's account is bound, by an account ID or by
// a server Dockwell recorded there.
func (m *Manager) bound(ctx context.Context, provider string, check Check) bool {
	if check.Account.Binding != "" {
		return true
	}
	assets, err := m.assetsAt(ctx, provider)
	return err == nil && slices.ContainsFunc(assets, func(a store.CloudAsset) bool { return a.ProviderKey != "" && !settled(a) })
}

// connectWords are each provider's change summaries, as literals the panel
// words in the reader's language.
var connectWords = map[string]struct{ connect, disconnect, replace, retire string }{
	DigitalOcean: {"Connect DigitalOcean", "Disconnect DigitalOcean", "Replace the DigitalOcean token", "Retire what Dockwell can't check at DigitalOcean"},
	Vultr:        {"Connect Vultr", "Disconnect Vultr", "Replace the Vultr API key", "Retire what Dockwell can't check at Vultr"},
}

// planRetire plans retiring every open receipt at a provider whose token can
// no longer check them, with the connected token kept or a new one: the way
// back when the old token is revoked (ADR 0146). It adopts nothing under the
// new token's account; the plan says, for each, what may still be billed and
// what to do, and its commit closes them as retired, which keeps their alert
// for a week.
func (m *Manager) planRetire(ctx context.Context, req *api.PlanCloudProjectRequest, by revision.By) (*revision.Plan, error) {
	provider, title := req.GetProvider(), Title(req.GetProvider())
	if req.GetDisconnect() {
		return nil, fault.New(revision.ErrInvalid, "retire what's open at %s first, then disconnect it", title)
	}
	assets, err := m.assetsAt(ctx, provider)
	if err != nil {
		return nil, err
	}
	if provider == DigitalOcean {
		entries, err := m.entries(ctx)
		if err != nil {
			return nil, err
		}
		for j := range entries {
			a := entries[j]
			if a.Provider == provider && open(a) {
				assets = append(assets, a)
			}
		}
	}
	var retire []*spec.CloudRetire
	var clearEntries []revision.Edit
	var notes []revision.Note
	ref, err := m.ref(ctx, cloud.ProjectKind, provider)
	if err != nil {
		return nil, err
	}
	for i := range assets {
		a := &assets[i]
		if !open(*a) {
			continue
		}
		// Each at the version read here, which the plan's fingerprint covers.
		retire = append(retire, &spec.CloudRetire{Receipt: a.ResourceID, Version: a.Version})
		if a.Kind == string(cloud.EntryKind) {
			if a.EntryPublishes() {
				return nil, fault.New(revision.ErrInvalid, "%w", publishedEntry(*a))
			}
			// The project commit archives the receipt. Clear any remaining
			// resource spec in that revision so the domain can be used again.
			if err := m.DB.View(ctx, func(tx *store.Tx) error {
				row, err := tx.GetResourceByID(ctx, a.ResourceID)
				if errors.Is(err, store.ErrNotFound) {
					return nil
				}
				if err != nil {
					return err
				}
				if row.Spec != nil {
					clearEntries = append(clearEntries, revision.Edit{Ref: resource.Ref{Kind: cloud.EntryKind, Scope: row.Scope, Name: row.Name}, Base: row.Revision})
				}
				return nil
			}); err != nil {
				return nil, err
			}
			notes = append(notes, revision.Note{Ref: ref, Names: []string{a.Name}, Message: fmt.Sprintf("Dockwell stops managing %s's reserved IP %s. It may still exist at DigitalOcean and cost $5.00 a month while unassigned.", a.Name, a.ProviderKey)})
			continue
		}
		what := "its create's outcome is unknown"
		if known := union(ids(a.PendingDelete), []string{a.ProviderKey}); len(known) > 0 {
			what = title + " server " + strings.Join(known, ", ")
		}
		notes = append(notes, revision.Note{Ref: ref, Names: []string{a.Name}, Message: fmt.Sprintf(
			"Dockwell can't check %s at %s (%s). If it exists, %s keeps billing it, and Dockwell stops looking for it and won't delete it. Look for servers tagged %s at %s, and delete any you don't want.",
			a.Name, title, what, title, ownerTag(a.Marker), title)})
	}
	if len(retire) == 0 {
		return nil, fault.New(revision.ErrInvalid, "nothing at %s is open, so there's nothing to retire", title)
	}
	_, current, err := m.projectAt(ctx, provider, true)
	if errors.Is(err, store.ErrNotFound) {
		return nil, fault.New(revision.ErrInvalid, "connect %s with a new token to retire what's open there", title)
	}
	if err != nil {
		return nil, err
	}
	s := &spec.CloudProject{Provider: provider, ApiToken: current.GetApiToken(), AccountId: current.GetAccountId(), Retire: retire}
	if token := strings.TrimSpace(req.GetApiToken()); token != "" {
		s.ApiToken = token
		if err := (cloud.Project{}).Validate(s); err != nil {
			return nil, fault.New(revision.ErrInvalid, "%w", err)
		}
		check, err := m.checkAccount(ctx, provider, token, retire)
		if err != nil {
			return nil, err
		}
		s.AccountId = check.Account.Binding
	}
	return m.Engine.Propose(ctx, revision.Proposal{
		Summary: connectWords[provider].retire, Actor: by.Actor, Via: by.Via,
		Edits: append([]revision.Edit{{Ref: ref, Spec: s}}, clearEntries...), Notes: notes,
		IfNothing: fault.New(revision.ErrInvalid, "this change would leave the %s connection as it is", title),
	})
}

func publishedEntry(a store.CloudAsset) error {
	return fmt.Errorf("%s is served through a DigitalOcean reserved IP. Use servers' own records for it first, then retire", a.Name)
}

// checkRetireCommit checks a retiring plan as it commits: a new token again,
// unless the plan keeps the connected one, which may be the revoked one. Its
// closure retires each receipt still open, and revokes its ticket, in the
// commit itself.
func (m *Manager) checkRetireCommit(ctx context.Context, provider string, s *spec.CloudProject) (func(*store.Tx) error, error) {
	_, current, err := m.projectAt(ctx, provider, true)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	stale := func(a store.CloudAsset, err error, r *spec.CloudRetire) error {
		if errors.Is(err, store.ErrNotFound) {
			return fault.New(revision.ErrStale, "a receipt this retirement names is gone. Review a new plan")
		}
		if err != nil {
			return err
		}
		if a.Version != r.GetVersion() || !open(a) {
			return fault.New(revision.ErrStale, "%s at %s changed since review. Review a new plan", a.Name, Title(provider))
		}
		return nil
	}
	for _, r := range s.GetRetire() {
		a, err := m.asset(ctx, r.GetReceipt())
		if err := stale(a, err, r); err != nil {
			return nil, err
		}
	}
	// A new token proves the account only by an account ID, or by reading a
	// server Dockwell recorded there that stays in its hands.
	unproven := false
	if current.GetApiToken() != s.GetApiToken() {
		check, err := m.checkAccount(ctx, provider, s.GetApiToken(), s.GetRetire())
		if err != nil {
			return nil, err
		}
		unproven = check.Account.Binding == ""
	}
	return func(tx *store.Tx) error {
		now := time.Now().UTC().Truncate(time.Millisecond)
		if provider == DigitalOcean {
			entries, err := tx.CloudAssets(ctx, string(cloud.EntryKind))
			if err != nil {
				return err
			}
			for i := range entries {
				a := &entries[i]
				if a.Provider != provider || store.HistoricalEntry(a.State) {
					continue
				}
				if a.EntryPublishes() {
					return fault.New(revision.ErrStale, "%w", publishedEntry(*a))
				}
				if !pinned(s.GetRetire(), *a) {
					return revision.ErrStale
				}
			}
		}
		for _, r := range s.GetRetire() {
			// Each exactly as the plan read it, or the plan is stale: what moved
			// since may be a server that became ready, which no retirement hides.
			a, err := tx.CloudAsset(ctx, r.GetReceipt())
			if err := stale(a, err, r); err != nil {
				return err
			}
			if a.TokenID != "" {
				if err := tx.ExpireJoinToken(ctx, a.TokenID, now); err != nil && !errors.Is(err, store.ErrConflict) && !errors.Is(err, store.ErrNotFound) {
					return err
				}
			}
			// A retired receipt keeps when it was retired here, for its alert.
			a.State, a.ExpiresAt = stateRetired, now
			if a.Kind == string(cloud.EntryKind) {
				if err := tx.ArchiveEntry(ctx, a); err != nil {
					return err
				}
				continue
			}
			if err := tx.PutCloudAsset(ctx, a); err != nil {
				return err
			}
		}
		if unproven {
			return suspendUnproven(ctx, tx, provider, nil)
		}
		return nil
	}, nil
}
