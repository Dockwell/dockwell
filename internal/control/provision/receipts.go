// SPDX-License-Identifier: AGPL-3.0-only

package provision

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	api "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/cloud"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

// planAge is how old a server's plan may be when it applies, as prices and
// availability move (ADR 0146).
const planAge = time.Hour

// searchFor is how long Dockwell keeps looking for a lost create's servers.
const searchFor = 24 * time.Hour

// errUnsure is a create whose answer was lost.
var errUnsure = errors.New("the create's outcome is unknown")

// dollars says a US dollar price as people read it.
func dollars(p Price) (hourly, monthly string) {
	sign := p.Currency + " "
	if p.Currency == "USD" {
		sign = "$"
	}
	if p.Hourly != "" {
		hourly = sign + p.Hourly
	}
	if p.Monthly != "" {
		monthly = sign + p.Monthly
	}
	return hourly, monthly
}

// costLine is the plan's one line of what a server costs, and from when.
func costLine(provider, name string, p Price) string {
	hourly, monthly := dollars(p)
	at := Title(provider)
	switch {
	case hourly != "" && monthly != "":
		// The catalog doesn't say whether a size's month is a cap, so this promises none.
		return fmt.Sprintf("%s bills %s from when it's created until it's deleted: %s an hour, and it lists %s a month, billed hourly. Stopping it doesn't stop billing.", at, name, hourly, monthly)
	case monthly != "":
		return fmt.Sprintf("%s lists this plan at %s a month. It's billed from when %s is created until it's deleted, stopped or not.", at, monthly, name)
	default:
		return fmt.Sprintf("%s bills %s from when it's created until it's deleted. Stopping it doesn't stop billing.", at, name)
	}
}

// planServerAt plans a server at a provider other than Hetzner (ADR 0146).
func (m *Manager) planServerAt(ctx context.Context, req *api.PlanProvisionServerRequest, by revision.By) (*revision.Plan, error) {
	provider := req.GetProvider()
	if provider != DigitalOcean && provider != Vultr {
		return nil, fault.New(revision.ErrInvalid, "choose Hetzner, DigitalOcean or Vultr")
	}
	title := Title(provider)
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
	project, p, err := m.connectedAt(ctx, provider)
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
		return nil, fault.New(revision.ErrInvalid, "%s already has a server named %s. Choose another name", title, name)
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
	if image == "" && len(c.Images) > 0 {
		image = c.Images[0].Name
	}
	img := choose(c.Images, image)
	if choose(c.Locations, location).Name == "" || !usable(t, location) || img.Name == "" ||
		len(img.Locations) > 0 && !slices.Contains(img.Locations, location) ||
		req.GetSshKey() != "" && choose(c.Keys, req.GetSshKey()).Name == "" {
		return nil, fault.New(revision.ErrInvalid, "choose a region, size, image and optional SSH key that %s offers together", title)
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
	price := at(t.Prices, location)
	sshNote := "No SSH key. Dockwell connects through the agent."
	var publicKey string
	if supplied := strings.TrimSpace(req.GetSshPublicKey()); supplied != "" {
		pub, _, opts, rest, err := ssh.ParseAuthorizedKey([]byte(supplied))
		if err != nil || len(opts) != 0 || len(bytes.TrimSpace(rest)) != 0 || len(supplied) > 16<<10 || req.GetSshKey() != "" {
			return nil, fault.New(revision.ErrInvalid, "choose one account key or paste one SSH public key without options")
		}
		publicKey = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub)))
		sshNote = "Cloud-init installs the public key " + ssh.FingerprintSHA256(pub) + "."
	} else if req.GetSshKey() != "" {
		sshNote = title + " installs the SSH key " + choose(c.Keys, req.GetSshKey()).Label + "."
	}
	return m.propose(ctx, by, createSummary(provider, name),
		revision.Edit{Ref: ref, MustCreate: true, Spec: &spec.CloudServerSpec{
			Provider: provider,
			Location: location, ServerType: t.Name, Image: image, SshKey: req.GetSshKey(), SshPublicKey: publicKey, Labels: assignment,
			ConnectionRevision: int32(project.Revision), Cost: cost(price), //nolint:gosec // the revision number fits the public API
		}},
		revision.Note{Ref: ref, Message: fmt.Sprintf("%s in %s with %s, IPv6 on, and no %s backups or agent.", t.Name, location, image, title)},
		revision.Note{Ref: ref, Message: costLine(provider, name, price)},
		revision.Note{Ref: ref, Message: unprovenDelete(provider)},
		revision.Note{Ref: ref, Message: sshNote})
}

// planCloudAt gives the steps of a server edit at a provider other than
// Hetzner. They carry the provider's name, so the plan says where it runs.
func (m *Manager) planCloudAt(ctx context.Context, provider, change string, edit revision.CloudEdit) ([]resource.Step, error) {
	if edit.Ref.Kind == cloud.EntryKind {
		return m.addressSteps(ctx, change, edit)
	}
	makeStep := providerSteps(provider, edit)
	at := Title(provider)
	if edit.Resolve != nil {
		return m.planResolveSteps(ctx, provider, edit)
	}
	if edit.Before == nil && edit.After == nil {
		a, err := m.asset(ctx, edit.ID)
		if errors.Is(err, store.ErrNotFound) || err == nil && a.State != stateCleanup {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
	}
	if edit.Before != nil && edit.After != nil {
		return nil, fault.New(revision.ErrInvalid, "remove the existing %s server before replacing it", at)
	}
	if edit.After == nil {
		if _, _, err := m.connectedAt(ctx, provider); err != nil {
			return nil, err
		}
		a, err := m.asset(ctx, edit.ID)
		if err == nil && a.State == stateUnsure {
			return nil, fault.New(revision.ErrInvalid, "%s's create at %s is unresolved. Review it on the Servers page", edit.Ref.Name, at)
		}
		return []resource.Step{makeStep(resource.ActionDelete, resource.ProviderDeleteServer, "Delete the server and its local disks after evacuation")}, nil
	}
	if existing, err := m.asset(ctx, edit.ID); err == nil && existing.ChangeID != change {
		return nil, fault.New(revision.ErrInvalid, "the earlier %s server still needs removal. Review its cleanup first", at)
	} else if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	row, _, err := m.connectedAt(ctx, provider)
	if err != nil {
		return nil, err
	}
	s, ok := edit.After.(*spec.CloudServerSpec)
	if !ok {
		return nil, fault.New(revision.ErrInvalid, "choose a supported %s resource", at)
	}
	if int(s.GetConnectionRevision()) != row.Revision {
		a, err := m.asset(ctx, edit.ID)
		if err != nil || a.ChangeID != change {
			return nil, fault.New(revision.ErrInvalid, "the %s token changed. Review a new plan", at)
		}
	}
	return []resource.Step{
		makeStep(resource.ActionCreate, resource.ProviderCreateServer, s.GetServerType()+" in "+s.GetLocation()+" · "+s.GetCost()),
		makeStep(resource.ActionCreate, resource.ProviderWaitForServer, "Install and enroll the agent"),
	}, nil
}

// applyCloudAt runs a reviewed step at a provider other than Hetzner.
func (m *Manager) applyCloudAt(ctx context.Context, provider string, change store.Change, edit revision.CloudEdit, step resource.ProviderStep) error {
	if edit.Ref.Kind == cloud.EntryKind {
		return m.runAddress(ctx, change, edit, step)
	}
	project, p, err := m.connectedAt(ctx, provider)
	if err != nil {
		// A create already sent keeps its receipt open for review, whatever
		// stops the run (ADR 0146).
		if a, aerr := m.asset(ctx, edit.ID); aerr == nil && a.State == stateCreating && a.ProviderKey == "" && !a.AttemptedAt.IsZero() {
			return errors.Join(err, m.unsure(ctx, &a))
		}
		return err
	}
	switch step.Action {
	case resource.ProviderResolveCreate:
		a, err := m.asset(ctx, edit.ID)
		if err != nil {
			return err
		}
		if edit.Resolve == nil {
			return errors.New("the reviewed resolution is missing")
		}
		return m.applyResolve(ctx, p, change, a)
	case resource.ProviderCreateServer, resource.ProviderWaitForServer:
		s, ok := edit.After.(*spec.CloudServerSpec)
		if !ok {
			return errors.New("the reviewed server settings are missing")
		}
		return m.runAt(ctx, p, provider, project.Revision, change, edit, step.Action, s)
	case resource.ProviderDeleteServer:
		a, err := m.asset(ctx, edit.ID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if a.ServerID != "" && a.ServerID != edit.RemovedServer {
			if err := m.checkOutsideFleet(ctx, a.ServerID); err != nil {
				return err
			}
		}
		ctx, cancel := context.WithTimeout(ctx, operationTimeout)
		defer cancel()
		var deletion error
		if a.State == stateCleanup && a.TokenID != "" && a.ServerID == "" {
			deletion = m.cleanupAt(ctx, p, change, &a, false, true)
		} else if deletion = m.heldAfterRestore(ctx, a); deletion == nil {
			deletion = m.deleteRecorded(ctx, p, &a, true)
		}
		if deletion != nil {
			if errors.Is(deletion, context.Canceled) {
				return deletion
			}
			a.State = stateCleanup
			if a.FailedAt.IsZero() {
				a.FailedAt = time.Now().UTC().Truncate(time.Millisecond)
			}
			keep, done := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer done()
			// Only over the receipt as it was read: a retirement since stands.
			record := m.DB.Update(keep, func(tx *store.Tx) error {
				_, err := tx.PutCloudAssetIf(keep, a)
				return err
			})
			return errors.Join(fmt.Errorf("%s is still at %s and may still be billed. Review its deletion on the Servers page: %w", a.Name, Title(provider), revision.ErrCloudCleanup), deletion, record)
		}
		// A delete that landed on a receipt retired meanwhile is recorded on it.
		if done, err := m.closeIfRetired(ctx, a.ResourceID, []string{a.ProviderKey}); err != nil || done {
			return err
		}
		return m.complete(ctx, a, change, "cloud_server.delete", true)
	default:
		return fmt.Errorf("the plan has an operation %s doesn't run", Title(provider))
	}
}

func (m *Manager) runAt(ctx context.Context, p Servers, provider string, connection int, change store.Change, edit revision.CloudEdit, step resource.ProviderAction, s *spec.CloudServerSpec) error {
	at := Title(provider)
	a, err := m.asset(ctx, edit.ID)
	if errors.Is(err, store.ErrNotFound) && step == resource.ProviderCreateServer {
		if connection != int(s.GetConnectionRevision()) {
			return fmt.Errorf("the %s token changed. Review a new plan", at)
		}
		if age := time.Since(change.CreatedAt); !change.CreatedAt.IsZero() && age > planAge {
			return fmt.Errorf("the prices %s gave for this plan are over an hour old. Review a new plan", at)
		}
		a = m.newAsset(change, edit, s.GetLocation())
		a.Provider = provider
		// The receipt keeps the account it's made in, which a new token must reach
		// while the receipt is open.
		if _, project, err := m.projectAt(ctx, provider, true); err == nil {
			a.Account = project.GetAccountId()
		}
		if err := m.record(ctx, a); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if a.ChangeID != change.ID {
		return fmt.Errorf("another change owns this %s server. Review its activity", at)
	}
	switch {
	case a.State == stateReady:
		return nil
	case a.State == stateCleanup:
		return cleanupError(a)
	case a.State == stateUnsure, a.ServerClosed(), a.State == stateDeleting:
		return unsureError(a)
	}
	if step == resource.ProviderCreateServer {
		err = m.startAt(ctx, p, change, &a, s)
	} else {
		err = m.waitServer(ctx, change, &a)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err == nil {
		return nil
	}
	if errors.Is(err, errUnsure) {
		return err
	}
	clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), operationTimeout)
	defer cancel()
	if a.ProviderKey == "" && errors.Is(err, ErrRefused) {
		// A refused create made nothing: the ticket goes, and so does the receipt.
		return errors.Join(fmt.Errorf("%w. %s made nothing, and Dockwell revoked the join ticket", err, at),
			m.cleanupWith(clean, change, &a, true, func() error { return nil }))
	}
	if cleanup := m.cleanupAt(clean, p, change, &a, true, false); cleanup != nil {
		return errors.Join(err, cleanupError(a), cleanup)
	}
	return fmt.Errorf("%w. Dockwell cleaned up the %s server and its join ticket", err, at)
}

func unsureError(a store.CloudAsset) error {
	return fmt.Errorf("%s didn't answer whether it created %s, so Dockwell won't send the create again. Review it on the Servers page: %w",
		Title(providerOf(a)), a.Name, errors.Join(revision.ErrCloudCleanup, errUnsure))
}

// unsure records a create whose answer was lost.
func (m *Manager) unsure(ctx context.Context, a *store.CloudAsset) error {
	a.State = stateUnsure
	keep, done := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer done()
	if err := m.recordRun(keep, *a); err != nil {
		return errors.Join(unsureError(*a), err)
	}
	return unsureError(*a)
}

// startAt sends the create once and waits for the server to run. Only the
// create's own answer names Dockwell's server: a create whose answer is lost is
// never sent again (ADR 0146).
func (m *Manager) startAt(ctx context.Context, p Servers, change store.Change, a *store.CloudAsset, s *spec.CloudServerSpec) error {
	ctx, cancel := context.WithTimeout(ctx, operationTimeout)
	defer cancel()
	at := Title(providerOf(*a))
	if a.ProviderKey == "" {
		if !a.AttemptedAt.IsZero() {
			return m.unsure(ctx, a)
		}
		if a.TokenID != "" {
			// The create was never sent, and the ticket's secret was never kept.
			if _, err := m.Identity.RevokeTicket(ctx, actor(change), a.TokenID); err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			a.TokenID = ""
		}
		install, err := m.installURL()
		if err != nil {
			return err
		}
		urls, err := m.joinURLs(ctx)
		if err != nil {
			return err
		}
		ticket, err := m.Identity.CreateLabeledTicket(ctx, urls[0], actor(change), joinTTL, s.GetLabels(), urls[1:]...)
		if err != nil {
			return err
		}
		a.TokenID, a.ExpiresAt, a.AttemptedAt = ticket.TokenID, ticket.ExpiresAt, time.Now().UTC().Truncate(time.Millisecond)
		if err := m.recordRun(ctx, *a); err != nil {
			return err
		}
		data := cloudInit(a.Name, install, m.Releases, m.Version, ticket.Value, s.GetSshPublicKey(), s.GetSshKey() != "")
		// The create waits out DigitalOcean's limit only as long as the plan is
		// good for.
		createCtx := ctx
		if !change.CreatedAt.IsZero() {
			var cancel context.CancelFunc
			createCtx, cancel = context.WithDeadline(ctx, change.CreatedAt.Add(planAge))
			defer cancel()
		}
		node, action, err := p.CreateServer(createCtx, ServerSpec{
			Name: a.Name, Location: s.GetLocation(), Type: s.GetServerType(), Image: s.GetImage(), SSHKey: s.GetSshKey(),
			UserData: data, Owner: a.Marker, Labels: s.GetLabels(),
		})
		if node.ID != "" {
			a.ProviderKey, a.ProviderClaim = node.ID, node.ID
			a.ActionID, _ = strconv.ParseInt(action, 10, 64)
			if rerr := m.recordRun(context.WithoutCancel(ctx), *a); rerr != nil {
				return errors.Join(err, rerr)
			}
		}
		switch {
		case err != nil && node.ID == "" && errors.Is(err, ErrRefused):
			return err
		case err != nil && node.ID == "":
			m.log().WarnContext(ctx, "a cloud create's answer was lost", slog.String("server", a.Name), slog.Any("error", err))
			return m.unsure(ctx, a)
		case err != nil:
			return err
		case node.ID == "":
			return m.unsure(ctx, a)
		}
	}
	if err := p.Wait(ctx, providerID(a.ActionID)); err != nil {
		return err
	}
	for interval := time.Second; ; interval = min(2*interval, 10*time.Second) {
		node, err := p.Server(ctx, a.ProviderKey)
		if err != nil {
			return err
		}
		if node.Status == "active" {
			a.ActionID = 0
			a.IPv4, a.IPv6 = address(node.Address), ""
			if node.IPv6.IsValid() {
				a.IPv6 = netip.PrefixFrom(node.IPv6, 128).String()
			}
			if a.IPv4 == "" && a.IPv6 == "" {
				return fmt.Errorf("the %s server has no public address to join from", at)
			}
			return m.recordRun(ctx, *a)
		}
		if node.Status != "new" && node.Status != "" {
			return fmt.Errorf("the new %s server didn't start", at)
		}
		if err := pause(ctx, interval); err != nil {
			return err
		}
	}
}

// cleanupAt revokes a failed server's ticket, or the server that used it, and
// deletes it by its recorded ID alone.
// Pinned, its delete is sent only while the receipt is at the version a was
// read at; a run's own cleanup, which wrote it since, isn't.
func (m *Manager) cleanupAt(ctx context.Context, p Servers, change store.Change, a *store.CloudAsset, forget, pinned bool) error {
	return m.cleanupWith(ctx, change, a, forget, func() error {
		if err := m.heldAfterRestore(ctx, *a); err != nil {
			return err
		}
		return m.deleteRecorded(ctx, p, a, pinned)
	})
}

// heldAfterRestore refuses a delete at a provider while a restored control
// plane is held: the plane it was restored from may still be making it. Every
// delete at DigitalOcean or Vultr passes here, a resumed change's too
// (ADR 0146).
func (m *Manager) heldAfterRestore(ctx context.Context, a store.CloudAsset) error {
	var held bool
	if err := m.DB.View(ctx, func(tx *store.Tx) (err error) {
		held, err = tx.DNSWorkHeld(ctx)
		return err
	}); err != nil {
		return err
	}
	if !held {
		return nil
	}
	return fmt.Errorf("deleting %s at %s is paused after the restore, so it may still be billed. Stop the previous control plane, then resume provider work in Integrations: %w",
		a.Name, Title(providerOf(a)), revision.ErrCloudCleanup)
}

// deleteRecorded deletes the server whose ID the create's answer gave, after
// reading it again and finding the marker still on it. It never searches the
// marker for another server, and never deletes by tag (ADR 0146).
func (m *Manager) deleteRecorded(ctx context.Context, p Servers, a *store.CloudAsset, pinned bool) error {
	at := Title(providerOf(*a))
	if a.ProviderKey == "" {
		if a.State == stateUnsure || !a.AttemptedAt.IsZero() {
			return fmt.Errorf("%s's create at %s is unresolved, so Dockwell can't tell which server to delete. Review it on the Servers page", a.Name, at)
		}
		return nil
	}
	found, err := p.Server(ctx, a.ProviderKey)
	if errors.Is(err, ErrMissing) {
		return nil
	}
	if err != nil {
		return err
	}
	if !found.Marked(a.Marker) {
		return fmt.Errorf("%s at %s no longer has Dockwell's tag, so Dockwell won't delete it. Delete it at %s if it's yours to remove", a.Name, at, at)
	}
	if err := m.stillAt(ctx, *a, pinned); err != nil {
		return err
	}
	if err := m.offDroplet(ctx, p, *a, a.ProviderKey); err != nil {
		return err
	}
	if a.Provider == DigitalOcean {
		if err := m.heldAfterRestore(ctx, *a); err != nil {
			return err
		}
		if err := m.stillAt(ctx, *a, pinned); err != nil {
			return err
		}
	}
	action, err := p.DeleteServer(ctx, a.ProviderKey)
	if errors.Is(err, ErrMissing) {
		return nil
	}
	if err != nil {
		return err
	}
	return p.Wait(ctx, action)
}

// planDeleteAt reviews deleting what's left of a server at a provider other
// than Hetzner.
func (m *Manager) planDeleteAt(ctx context.Context, row store.Resource, a store.CloudAsset, by revision.By) (*revision.Plan, error) {
	at := Title(providerOf(a))
	if a.State == stateUnsure {
		return nil, fault.New(revision.ErrInvalid, "%s's create at %s is unresolved. Review it on the Servers page", a.Name, at)
	}
	if err := m.checkOutsideFleet(ctx, a.ServerID); err != nil {
		return nil, fault.New(revision.ErrInvalid, "remove the server from the fleet and choose to delete it at %s in the same plan", at)
	}
	edit, note := cloudDelete(row, a)
	notes, err := m.removalNotes(ctx, a, note)
	if err != nil {
		return nil, err
	}
	return m.Engine.Propose(ctx, revision.Proposal{
		Summary: deleteSummary(providerOf(a), a.Name), Actor: by.Actor, Via: by.Via, Edits: []revision.Edit{edit}, Notes: notes,
		IfNothing: fault.New(revision.ErrInvalid, "this change would leave %s as it is", a.Name),
	})
}

// removalNotes say what deleting a server at its provider loses beyond its
// disks: the provider's own backups, which Dockwell turns off, and the
// snapshots made from it, which stay and are billed (ADR 0146).
func (m *Manager) removalNotes(ctx context.Context, a store.CloudAsset, disk revision.Note) ([]revision.Note, error) {
	notes := []revision.Note{disk}
	at := Title(providerOf(a))
	_, p, err := m.connectedAt(ctx, providerOf(a))
	if err != nil {
		return nil, err
	}
	if a.ProviderKey == "" {
		return notes, nil
	}
	server, err := p.Server(ctx, a.ProviderKey)
	if err != nil && !errors.Is(err, ErrMissing) {
		return nil, fault.New(revision.ErrInvalid, "%w", err)
	}
	if n := len(server.Backups); n > 0 {
		notes = append(notes, revision.Note{Ref: disk.Ref, Message: fmt.Sprintf(
			"%s lists %d backups of its own for %s, which someone turned on there. Dockwell doesn't decide what %s keeps of them.", at, n, a.Name, at)})
	}
	snapshots, err := p.Snapshots(ctx, a.ProviderKey)
	switch {
	case err != nil && !errors.Is(err, ErrMissing):
		return nil, fault.New(revision.ErrInvalid, "%w", err)
	case snapshots > 0:
		notes = append(notes, revision.Note{Ref: disk.Ref, Message: fmt.Sprintf("%d snapshots made from %s stay at %s, and are still billed.", snapshots, a.Name, at)})
	case snapshots < 0:
		notes = append(notes, revision.Note{Ref: disk.Ref, Message: "Snapshots made at " + at + " stay, and are still billed."})
	}
	return notes, nil
}

// PlanResolve plans resolving a create whose answer was lost: deleting the
// candidates an admin names, by their IDs, or none, and closing the create
// with its ticket as the plan commits (ADR 0146). Each server it deletes stays
// in review until DigitalOcean confirms it gone; one it leaves is kept with its
// billing said; and one that turns up later, within a day of the create,
// reopens the review.
func (m *Manager) PlanResolve(ctx context.Context, req *api.PlanResolveCloudCreateRequest, by revision.By) (*revision.Plan, error) {
	provider := req.GetProvider()
	if provider != DigitalOcean && provider != Vultr {
		return nil, fault.New(revision.ErrInvalid, "only a create at DigitalOcean or Vultr can be unresolved")
	}
	at := Title(provider)
	var row store.Resource
	var a store.CloudAsset
	err := m.DB.View(ctx, func(tx *store.Tx) (err error) {
		if row, err = tx.GetResourceByID(ctx, req.GetReceipt()); err != nil {
			return err
		}
		a, err = tx.CloudAsset(ctx, req.GetReceipt())
		return err
	})
	if err == nil && a.Kind == string(cloud.EntryKind) && provider == DigitalOcean && a.Provider == provider {
		return m.planLostAddress(ctx, row, a, req.GetDeleteIds(), by)
	}
	if errors.Is(err, store.ErrNotFound) || err == nil && (providerOf(a) != provider || a.Kind != string(cloud.ServerKind)) {
		return nil, fault.New(revision.ErrInvalid, "there's no such create at %s. Reload the Servers page", at)
	}
	if err != nil {
		return nil, err
	}
	if a.State != stateUnsure || a.ProviderKey != "" {
		return nil, fault.New(revision.ErrInvalid, "%s's create isn't waiting for review any more. Reload the Servers page", a.Name)
	}
	_, p, err := m.connectedAt(ctx, provider)
	if err != nil {
		return nil, err
	}
	found, err := p.FindServers(ctx, a.Marker)
	if err != nil {
		return nil, fault.New(revision.ErrInvalid, "%w", err)
	}
	deletes := slices.Clone(req.GetDeleteIds())
	slices.Sort(deletes)
	deletes = slices.Compact(deletes)
	ref := resource.Ref{Kind: cloud.ServerKind, Scope: row.Scope, Name: row.Name}
	var notes []revision.Note
	for _, deleteID := range deletes {
		i := slices.IndexFunc(found, func(s Server) bool { return s.ID == deleteID })
		if i < 0 {
			return nil, fault.New(revision.ErrInvalid, "%s server %s doesn't carry %s's tag. Choose from the servers the review lists", at, deleteID, a.Name)
		}
		if err := m.unclaimed(ctx, provider, deleteID, a.ResourceID); err != nil {
			return nil, err
		}
		notes = append(notes, revision.Note{Ref: ref, Message: fmt.Sprintf("Delete %s server %s%s. A tag can be copied, so check it's the server you mean. It stays on the Servers page until %s confirms it's gone.", at, deleteID, where(found[i]), at)})
	}
	seen := make([]string, 0, len(found))
	for i := range found {
		seen = append(seen, found[i].ID)
	}
	until := a.AttemptedAt.Add(searchFor).UTC().Format("2006-01-02 15:04 MST")
	switch left := len(found) - len(deletes); {
	case left > 0:
		notes = append(notes, revision.Note{Ref: ref, Message: fmt.Sprintf("%d servers with %s's tag stay at %s, kept as you leave them, and are still billed until you delete them there.", left, a.Name, at)})
	case len(found) == 0:
		notes = append(notes, revision.Note{Ref: ref, Message: fmt.Sprintf("No server with %s's tag has turned up, but one may still appear at %s and be billed. Dockwell keeps looking until %s and reopens this if one does.", a.Name, at, until)})
	}
	notes = append(notes, revision.Note{Ref: ref, Message: fmt.Sprintf("Close %s's create and revoke its join ticket as the plan applies.", a.Name)})
	return m.Engine.Propose(ctx, revision.Proposal{
		Summary: resolveSummary(provider, a.Name), Actor: by.Actor, Via: by.Via,
		Edits: []revision.Edit{{Ref: ref, Base: row.Revision}}, Notes: notes,
		CloudResolve: &revision.CloudResolve{Receipt: a.ResourceID, Version: a.Version, Delete: deletes, Shown: seen},
		IfNothing:    fault.New(revision.ErrInvalid, "this change would leave %s's create as it is", a.Name),
	})
}

func where(s Server) string {
	var parts []string
	if !s.Created.IsZero() {
		parts = append(parts, "made "+s.Created.UTC().Format("2006-01-02 15:04 MST"))
	}
	if addr := address(s.Address); addr != "" {
		parts = append(parts, "at "+addr)
	}
	if len(parts) == 0 {
		return ""
	}
	return ", " + strings.Join(parts, ", ")
}

// unclaimed refuses a server another receipt holds the claim to.
func (m *Manager) unclaimed(ctx context.Context, provider, serverID, receipt string) error {
	return m.DB.View(ctx, func(tx *store.Tx) error { return unclaimedIn(ctx, tx, provider, serverID, receipt) })
}

func unclaimedIn(ctx context.Context, tx *store.Tx, provider, serverID, receipt string) error {
	all, err := tx.CloudAssets(ctx, string(cloud.ServerKind))
	if err != nil {
		return err
	}
	for i := range all {
		a := &all[i]
		if providerOf(*a) == provider && a.ProviderClaim == serverID && a.ResourceID != receipt {
			return fault.New(revision.ErrStale, "%s server %s is %s, which Dockwell made, so a resolution can't delete it. Review a new plan", Title(provider), serverID, a.Name)
		}
	}
	return nil
}

// planResolveSteps checks again, live, that a lost create is as it was
// reviewed, and gives the one step that resolves it: it destroys only when it
// deletes a server.
func (m *Manager) planResolveSteps(ctx context.Context, provider string, edit revision.CloudEdit) ([]resource.Step, error) {
	at := Title(provider)
	a, err := m.asset(ctx, edit.ID)
	if err != nil {
		return nil, err
	}
	switch {
	case a.ServerClosed() || a.State == stateDeleting:
		// Resolved as it committed; the step deletes what it named.
	case a.State != stateUnsure || a.ProviderKey != "":
		return nil, fault.New(revision.ErrStale, "%s's create changed since review. Review a new plan", a.Name)
	default:
		_, p, err := m.connectedAt(ctx, provider)
		if err != nil {
			return nil, err
		}
		found, err := p.FindServers(ctx, a.Marker)
		if err != nil {
			return nil, err
		}
		for _, deleteID := range edit.Resolve.Delete {
			if !slices.ContainsFunc(found, func(s Server) bool { return s.ID == deleteID }) {
				return nil, fault.New(revision.ErrStale, "%s server %s no longer carries %s's tag. Review a new plan", at, deleteID, a.Name)
			}
		}
		// Every server that carries the marker now must be one the plan showed,
		// however old the create: one more is one nobody reviewed.
		for i := range found {
			if !slices.Contains(edit.Resolve.Shown, found[i].ID) {
				return nil, fault.New(revision.ErrStale, "%s server %s turned up with %s's tag since review. Review a new plan", at, found[i].ID, a.Name)
			}
		}
	}
	to := "Close the create and keep the servers with its tag at " + at
	if len(edit.Resolve.Delete) > 0 {
		to = "Delete " + at + " servers " + strings.Join(edit.Resolve.Delete, ", ") + ", then close the create"
	}
	return []resource.Step{{Ref: edit.Ref, Decision: resource.Decision{
		Action: resource.ActionDelete, Destroys: len(edit.Resolve.Delete) > 0,
		Provider: &resource.ProviderStep{Provider: provider, ProviderKind: provider, Action: resource.ProviderResolveCreate, Name: edit.Ref.Name, To: to},
	}}}, nil
}

// CheckResolve gives what runs inside a resolution's commit: it refuses a
// receipt that changed since review, revokes its ticket, and records the
// servers it deletes, all in that one transaction (ADR 0146). The receipt
// stays open, in review, until DigitalOcean confirms each of them gone.
func (m *Manager) CheckResolve(ctx context.Context, r revision.CloudResolve) (func(*store.Tx) error, error) {
	if r.Entry {
		return m.checkAddressReview(ctx, r)
	}
	return func(tx *store.Tx) error {
		a, err := tx.CloudAsset(ctx, r.Receipt)
		if errors.Is(err, store.ErrNotFound) {
			return fault.New(revision.ErrStale, "the create this plan resolves is gone. Review a new plan")
		}
		if err != nil {
			return err
		}
		// Any write since the plan, a search that found a server among them,
		// moves the version: what the plan listed is no longer all there is.
		if a.State != stateUnsure || a.ProviderKey != "" || a.Version != r.Version {
			return fault.New(revision.ErrStale, "%s's create changed since review, as a search may have found another server. Review a new plan", a.Name)
		}
		if a.TokenID != "" {
			tok, err := tx.GetJoinToken(ctx, a.TokenID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			if err == nil && tok.UsedAt != nil {
				return fault.New(revision.ErrStale, "a server joined with %s's ticket since review. Review a new plan", a.Name)
			}
			if err == nil {
				if err := tx.ExpireJoinToken(ctx, a.TokenID, time.Now()); err != nil {
					if errors.Is(err, store.ErrConflict) {
						return fault.New(revision.ErrStale, "a server joined with %s's ticket since review. Review a new plan", a.Name)
					}
					return err
				}
			}
		}
		for _, deleteID := range r.Delete {
			if err := unclaimedIn(ctx, tx, providerOf(a), deleteID, a.ResourceID); err != nil {
				return err
			}
		}
		// Exactly what the plan listed, so any other server that turns up reopens it.
		a.Configured = strings.Join(union(r.Shown, r.Delete), ",")
		a.PendingDelete, a.FailedAt = strings.Join(r.Delete, ","), time.Time{}
		a.State = stateClosed
		if len(r.Delete) > 0 {
			a.State = stateDeleting
		}
		return tx.PutCloudAsset(ctx, a)
	}, nil
}

func union(lists ...[]string) []string {
	var out []string
	for _, list := range lists {
		for _, id := range list {
			if id != "" && !slices.Contains(out, id) {
				out = append(out, id)
			}
		}
	}
	slices.Sort(out)
	return out
}

// applyResolve deletes the servers a resolution named, as deletePending does,
// and says what's left when DigitalOcean doesn't confirm one gone.
func (m *Manager) applyResolve(ctx context.Context, p Servers, change store.Change, a store.CloudAsset) error {
	ctx, cancel := context.WithTimeout(ctx, operationTimeout)
	defer cancel()
	deleted := a.PendingDelete
	if err := m.deletePending(ctx, p, a); err != nil {
		return err
	}
	return m.DB.Update(ctx, func(tx *store.Tx) error {
		return tx.RecordEvent(ctx, store.Event{
			ID: id.New(id.Event), At: time.Now(), Actor: actor(change), Surface: change.AppliedVia,
			Action: "cloud_server.resolve", Subject: a.Name, Detail: deleted,
		})
	})
}

// deletePending deletes each server a resolution named, each read again and
// still carrying the marker, and claimed by no other receipt. One DigitalOcean
// says is gone, by a 204 or a 404, leaves the list; the receipt closes once
// none is left. One that isn't keeps the receipt in review, with the time it
// failed, and the error says the fact, what it costs and what to do.
func (m *Manager) deletePending(ctx context.Context, p Servers, a store.CloudAsset) error {
	at := Title(providerOf(a))
	// A resolution that deletes nothing closes whatever the hold.
	if a.PendingDelete != "" {
		if err := m.heldAfterRestore(ctx, a); err != nil {
			return err
		}
	}
	left := ids(a.PendingDelete)
	var failure error
	for _, deleteID := range ids(a.PendingDelete) {
		err := m.unclaimed(ctx, providerOf(a), deleteID, a.ResourceID)
		if err == nil {
			err = m.deleteMarked(ctx, p, a, deleteID)
		}
		if err == nil {
			left = slices.DeleteFunc(left, func(id string) bool { return id == deleteID })
			continue
		}
		failure = errors.Join(failure, err)
	}
	next := a
	next.PendingDelete = strings.Join(left, ",")
	if len(left) == 0 {
		next.State, next.FailedAt = stateClosed, time.Time{}
	} else if failure != nil && next.FailedAt.IsZero() {
		// The first failure stands until DigitalOcean confirms the server gone.
		next.FailedAt = time.Now().UTC().Truncate(time.Millisecond)
	}
	var written bool
	if err := m.DB.Update(context.WithoutCancel(ctx), func(tx *store.Tx) (err error) {
		written, err = tx.PutCloudAssetIf(ctx, next)
		return err
	}); err != nil {
		return errors.Join(failure, err)
	}
	if !written {
		// Retired since it was read: what was deleted is recorded on it.
		gone := slices.DeleteFunc(ids(a.PendingDelete), func(id string) bool { return slices.Contains(left, id) })
		if _, err := m.closeIfRetired(context.WithoutCancel(ctx), a.ResourceID, gone); err != nil {
			return errors.Join(failure, err)
		}
	}
	if failure != nil {
		return fmt.Errorf("%s didn't confirm deleting %s server %s, so it may still be billed. Let the token delete servers, or delete it at %s; Dockwell tries again every hour and keeps it on the Servers page until it's gone: %w",
			at, at, strings.Join(left, ", "), at, errors.Join(revision.ErrCloudCleanup, failure))
	}
	return nil
}

// deleteMarked deletes one server by its ID once it's read again and still
// carries the receipt's marker; gone already counts as deleted.
func (m *Manager) deleteMarked(ctx context.Context, p Servers, a store.CloudAsset, serverID string) error {
	at := Title(providerOf(a))
	found, err := p.Server(ctx, serverID)
	if errors.Is(err, ErrMissing) {
		return nil
	}
	if err != nil {
		return err
	}
	if !found.Marked(a.Marker) {
		return fmt.Errorf("%s server %s no longer has %s's tag, so Dockwell won't delete it. Delete it at %s if it's yours to remove", at, serverID, a.Name, at)
	}
	if err := m.stillAt(ctx, a, true); err != nil {
		return err
	}
	if err := m.offDroplet(ctx, p, a, serverID); err != nil {
		return err
	}
	action, err := p.DeleteServer(ctx, serverID)
	if errors.Is(err, ErrMissing) {
		return nil
	}
	if err != nil {
		return err
	}
	return p.Wait(ctx, action)
}

// Watch reconciles lost creates as the control plane starts, then looks for
// their servers every hour for a day after each was sent (ADR 0146). It
// returns when ctx ends.
func (m *Manager) Watch(ctx context.Context) {
	for {
		m.reconcile(ctx, time.Now())
		if pause(ctx, time.Hour) != nil {
			return
		}
	}
}

// reconcile keeps each open receipt honest (ADR 0146). A create sent but never
// answered, which no run is waiting on, goes unsure; an unsure create's
// servers are recorded as the search finds them; a closed one that a new
// tagged server turns up for, within a day of the create, reopens; and the
// deletions a resolution named are tried again until DigitalOcean confirms
// them. Each write is made only while the receipt is still as it was read, so
// a search that ran across a resolution can't put back an older state.
func (m *Manager) reconcile(ctx context.Context, now time.Time) {
	m.searchAddresses(ctx, now)
	for _, provider := range Providers {
		if provider == Hetzner {
			continue
		}
		assets, err := m.assetsAt(ctx, provider)
		if err != nil {
			m.log().WarnContext(ctx, "couldn't read cloud receipts", slog.Any("error", err))
			return
		}
		var p Servers
		var account string
		connect := func() bool {
			if p == nil {
				_, p, err = m.connectedAt(ctx, provider)
				if _, project, perr := m.projectAt(ctx, provider, true); perr == nil {
					account = project.GetAccountId()
				}
			}
			return p != nil
		}
		// After a control-plane restore, deletions a resolution recorded wait
		// until an install admin resumes provider work, as DNS writes do
		// (ADR 0143, #1296): the old plane may still be making them.
		var held bool
		if err := m.DB.View(ctx, func(tx *store.Tx) (err error) {
			held, err = tx.DNSWorkHeld(ctx)
			return err
		}); err != nil {
			m.log().WarnContext(ctx, "couldn't read whether provider work is held after a restore", slog.Any("error", err))
			held = true
		}
		for i := range assets {
			a := assets[i]
			if a.State == stateCreating && a.ProviderKey == "" && !a.AttemptedAt.IsZero() && now.Sub(a.AttemptedAt) > operationTimeout {
				next := a
				next.State = stateUnsure
				if m.putIf(ctx, next) {
					next.Version++
					a = next
				}
			}
			// A server the create's own answer named, whose run ended without
			// joining or cleaning up, past its ticket and cleanup's time: left
			// behind, for review, never silent (ADR 0146).
			if a.State == stateCreating && a.ProviderKey != "" && !a.ExpiresAt.IsZero() && now.Sub(a.ExpiresAt) > operationTimeout {
				next := a
				next.State = stateCleanup
				if next.FailedAt.IsZero() {
					next.FailedAt = now.UTC().Truncate(time.Millisecond)
				}
				if m.putIf(ctx, next) {
					m.log().WarnContext(ctx, "a cloud server's run ended without joining or cleanup; it's left for review", slog.String("server", a.Name))
				}
				continue
			}
			switch {
			case a.ServerRetired():
				// Only a token of the account it was made in can say it's gone.
				if connect() && a.Account == account {
					m.confirmGone(ctx, p, a)
				}
				continue
			case a.State == stateDeleting:
				if !held && connect() {
					if err := m.deletePending(ctx, p, a); err != nil {
						m.log().WarnContext(ctx, "couldn't delete a lost create's server", slog.String("server", a.Name), slog.Any("error", err))
					}
				}
				continue
			case a.State != stateUnsure && !a.ServerClosed(), now.Sub(a.AttemptedAt) > searchFor, !connect():
				continue
			case a.Account != "" && a.Account != account:
				// A receipt keeps the account it was made under for the whole
				// search: what another account's token sees isn't its.
				continue
			}
			found, err := p.FindServers(ctx, a.Marker)
			if err != nil {
				m.log().WarnContext(ctx, "couldn't look for a lost create's servers", slog.String("server", a.Name), slog.Any("error", err))
				continue
			}
			seen := make([]string, 0, len(found))
			for j := range found {
				seen = append(seen, found[j].ID)
			}
			slices.Sort(seen)
			next := a
			switch {
			case a.State == stateUnsure:
				next.Configured = strings.Join(seen, ",")
			case a.ServerClosed():
				known := ids(a.Configured)
				if !slices.ContainsFunc(seen, func(id string) bool { return !slices.Contains(known, id) }) {
					continue
				}
				// A server tagged after the create was closed may be billed: back to review.
				next.State, next.Configured = stateUnsure, strings.Join(union(known, seen), ",")
				m.log().WarnContext(ctx, "a server turned up for a closed create; it's back in review", slog.String("server", a.Name))
			}
			if next != a {
				m.putIf(ctx, next)
			}
		}
	}
}

// retiredError says a receipt was retired while Dockwell held it, so nothing
// more is sent for it.
func retiredError(a store.CloudAsset) error {
	at := Title(providerOf(a))
	return fmt.Errorf("%s was retired at %s, so Dockwell won't delete it or record more of it, and it may still be billed. Check it at %s: %w",
		a.Name, at, at, revision.ErrCloudCleanup)
}

// stillAt reads a receipt again just before a delete is sent at its provider:
// none goes to one retired since, and, pinned, none to one written since it
// was read, as a retirement may have (ADR 0146).
func (m *Manager) stillAt(ctx context.Context, a store.CloudAsset, pinned bool) error {
	at := Title(providerOf(a))
	current, err := m.asset(ctx, a.ResourceID)
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("%s's record is gone, so Dockwell won't delete it at %s", a.Name, at)
	}
	if err != nil {
		return err
	}
	if current.Kind == string(cloud.EntryKind) {
		if store.HistoricalEntry(current.State) || current.ChangeID != a.ChangeID {
			return retiredError(current)
		}
	} else if current.ServerRetired() {
		return retiredError(current)
	}
	if pinned && current.Version != a.Version {
		return fmt.Errorf("%s changed since Dockwell read it, so its delete at %s waits for the next try: %w", a.Name, at, revision.ErrCloudCleanup)
	}
	return nil
}

// recordRun records what a create's run learned, unless its receipt was
// retired meanwhile: that stands, with a server ID the run learned, and the
// run stops (ADR 0146).
func (m *Manager) recordRun(ctx context.Context, a store.CloudAsset) error {
	var retired *store.CloudAsset
	err := m.DB.Update(ctx, func(tx *store.Tx) error {
		current, err := tx.CloudAsset(ctx, a.ResourceID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if err == nil && current.Kind == string(cloud.ServerKind) && current.ServerRetired() {
			retired = &current
			if a.ProviderKey == "" || current.ProviderKey != "" {
				return nil
			}
			current.ProviderKey, current.ProviderClaim = a.ProviderKey, a.ProviderClaim
			return tx.PutCloudAsset(ctx, current)
		}
		return tx.PutCloudAsset(ctx, a)
	})
	if err == nil && retired != nil {
		return retiredError(*retired)
	}
	return err
}

// closeIfRetired records servers a delete confirmed gone on a receipt retired
// since the delete was sent, and reports whether it was retired. Once none it
// knew of is left, it closes: it no longer reads as maybe billed.
func (m *Manager) closeIfRetired(ctx context.Context, receipt string, gone []string) (bool, error) {
	var retired bool
	err := m.DB.Update(ctx, func(tx *store.Tx) error {
		a, err := tx.CloudAsset(ctx, receipt)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil || a.Kind != string(cloud.ServerKind) || !a.ServerRetired() {
			return err
		}
		retired = true
		left := slices.DeleteFunc(ids(a.PendingDelete), func(id string) bool { return slices.Contains(gone, id) })
		a.PendingDelete = strings.Join(left, ",")
		if len(left) == 0 && (a.ProviderKey == "" || slices.Contains(gone, a.ProviderKey)) {
			a.State = stateClosed
		}
		return tx.PutCloudAsset(ctx, a)
	})
	return retired, err
}

// confirmGone closes a retired receipt once a token of its own account answers
// that every server it knew of is gone, by its ID, and finds none with its
// tag. One with no ID to read stays in view (ADR 0146).
func (m *Manager) confirmGone(ctx context.Context, p Servers, a store.CloudAsset) {
	known := union([]string{a.ProviderKey}, ids(a.PendingDelete), ids(a.Configured))
	if len(known) == 0 {
		return
	}
	for _, serverID := range known {
		if _, err := p.Server(ctx, serverID); !errors.Is(err, ErrMissing) {
			return
		}
	}
	if found, err := p.FindServers(ctx, a.Marker); err != nil || len(found) > 0 {
		return
	}
	next := a
	next.State = stateClosed
	if m.putIf(ctx, next) {
		m.log().InfoContext(ctx, "a retired cloud server is gone at its provider", slog.String("server", a.Name))
	}
}

// putIf records a receipt only while it's still at the version it was read at.
func (m *Manager) putIf(ctx context.Context, a store.CloudAsset) bool {
	var done bool
	err := m.DB.Update(ctx, func(tx *store.Tx) (err error) {
		done, err = tx.PutCloudAssetIf(ctx, a)
		return err
	})
	if err != nil {
		m.log().WarnContext(ctx, "couldn't record a cloud receipt", slog.String("server", a.Name), slog.Any("error", err))
	}
	return done && err == nil
}

// The change summaries of servers at a provider, each a literal the panel
// words in the reader's language.
func createSummary(provider, name string) string {
	if provider == Vultr {
		return "Create " + name + " on Vultr"
	}
	return "Create " + name + " on DigitalOcean"
}

func deleteSummary(provider, name string) string {
	if provider == Vultr {
		return "Delete " + name + " at Vultr"
	}
	return "Delete " + name + " at DigitalOcean"
}

func resolveSummary(provider, name string) string {
	if provider == Vultr {
		return "Resolve " + name + "'s create at Vultr"
	}
	return "Resolve " + name + "'s create at DigitalOcean"
}
