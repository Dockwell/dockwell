// SPDX-License-Identifier: AGPL-3.0-only

package provision

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/cloud"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

const joinTTL = 12 * time.Minute

var releaseVersion = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(?:-[a-zA-Z0-9]+(?:[.-][a-zA-Z0-9]+)*)?$`)

func (m *Manager) installURL() (string, error) {
	releases, err := url.Parse(m.Releases)
	if err != nil || releases.Scheme != "https" || releases.Host == "" || releases.User != nil ||
		releases.RawQuery != "" || releases.Fragment != "" || !releaseVersion.MatchString(m.Version) {
		return "", fault.New(revision.ErrInvalid, "provisioning needs an HTTPS release source and a released control-plane build. Install a Dockwell release first")
	}
	return releases.JoinPath("download", m.Version, "install.sh").String(), nil
}

func (m *Manager) joinURLs(ctx context.Context) ([]string, error) {
	if m.Identity == nil {
		return nil, fault.New(revision.ErrInvalid, "this control plane cannot enroll a cloud server")
	}
	urls, err := m.Identity.JoinURLs(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, u := range urls {
		if u.WayIn {
			out = append(out, u.URL)
		}
	}
	if len(out) == 0 {
		return nil, fault.New(revision.ErrInvalid, "Hetzner needs a public agent listener to join. Set the control server's public address or advertise URL")
	}
	return out, nil
}

func shellWord(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }

func cloudInit(name, installURL, releases, version, ticket, publicKey string, projectKey bool) string {
	keys := ""
	if publicKey != "" {
		keys = "ssh_authorized_keys:\n  - " + strconv.Quote(publicKey) + "\n"
	}
	return "#cloud-config\n" +
		"hostname: " + name + "\n" +
		"manage_etc_hosts: true\n" +
		"ssh_pwauth: false\n" +
		fmt.Sprintf("disable_root: %t\n", !projectKey && publicKey == "") +
		keys +
		"runcmd:\n  - |\n" +
		"    set -eu\n" +
		"    umask 077\n" +
		"    installer=$(mktemp)\n" +
		"    trap 'rm -f \"$installer\"' EXIT\n" +
		"    curl --fail --silent --show-error --location --retry 3 --proto '=https' --proto-redir '=https' " + shellWord(installURL) + " --output \"$installer\"\n" +
		"    DOCKWELL_JOIN=" + shellWord(ticket) + " sh \"$installer\" --version " + shellWord(strings.TrimPrefix(version, "v")) +
		" --mirror " + shellWord(releases) + "\n"
}

// PlanCloud returns the reviewed provider steps for one cloud edit.
func (m *Manager) PlanCloud(ctx context.Context, change string, edit revision.CloudEdit) ([]resource.Step, error) {
	if provider, err := m.editProvider(ctx, edit); err != nil {
		return nil, err
	} else if provider != Hetzner {
		return m.planCloudAt(ctx, provider, change, edit)
	}
	if edit.Before == nil && edit.After == nil {
		a, err := m.asset(ctx, edit.ID)
		if errors.Is(err, store.ErrNotFound) || err == nil && (a.State != stateCleanup && a.State != stateDraining) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
	}
	makeStep := func(action resource.Action, providerAction resource.ProviderAction, to string) resource.Step {
		return resource.Step{Ref: edit.Ref, Decision: resource.Decision{
			Action: action, Destroys: providerAction == resource.ProviderDeleteServer,
			Provider: &resource.ProviderStep{Provider: Hetzner, ProviderKind: Hetzner, Action: providerAction, Name: edit.Ref.Name, To: to},
		}}
	}
	if edit.Before != nil && edit.After != nil {
		if edit.RemovedServer != "" && edit.Ref.Kind == cloud.EntryKind {
			return []resource.Step{makeStep(resource.ActionUpdate, resource.ProviderDetachEntryTarget, "Take the server out of the entry before evacuation")}, nil
		}
		return nil, fault.New(revision.ErrInvalid, "remove the existing Hetzner resource before replacing it")
	}
	if edit.After == nil {
		if _, _, err := m.connected(ctx); err != nil {
			return nil, err
		}
		if edit.Ref.Kind == cloud.ServerKind {
			return []resource.Step{makeStep(resource.ActionDelete, resource.ProviderDeleteServer, "Delete the server and its local disks after evacuation")}, nil
		}
		// Refuse a planned manual entry removal if a DNS provider move started
		// before apply, while still allowing server-removal evacuation and
		// cleanup retries (where edit.Before == nil or edit.RemovedServer != "").
		stepTo := "Restore direct DNS and delete the entry at Hetzner"
		if edit.Before != nil && edit.RemovedServer == "" {
			moving, manualDNS, err := m.entryMoveAndManualState(ctx, edit.Ref.Name)
			if err != nil {
				return nil, err
			}
			if moving {
				return nil, fault.New(revision.ErrInvalid, "%s has a DNS provider move in progress, so its Hetzner Cloud entry cannot be removed yet. Finish or cancel the DNS provider move first", edit.Ref.Name)
			}
			if manualDNS {
				stepTo = "Delete the entry at Hetzner"
			}
		}
		return []resource.Step{makeStep(resource.ActionDelete, resource.ProviderDeleteEntry, stepTo)}, nil
	}
	if existing, err := m.asset(ctx, edit.ID); err == nil && existing.ChangeID != change {
		return nil, fault.New(revision.ErrInvalid, "the earlier Hetzner resource still needs removal. Review its cleanup first")
	} else if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	row, _, err := m.connected(ctx)
	if err != nil {
		return nil, err
	}
	var connection int32
	var steps []resource.Step
	switch s := edit.After.(type) {
	case *spec.CloudServerSpec:
		connection = s.GetConnectionRevision()
		steps = []resource.Step{
			makeStep(resource.ActionCreate, resource.ProviderCreateServer, s.GetServerType()+" in "+s.GetLocation()+" · "+s.GetCost()),
			makeStep(resource.ActionCreate, resource.ProviderWaitForServer, "Install and enroll the agent"),
		}
	case *spec.FleetEntry:
		moving, _, err := m.entryMoveAndManualState(ctx, edit.Ref.Name)
		if err != nil {
			return nil, err
		}
		if moving {
			return nil, fault.New(revision.ErrInvalid, "%s has a DNS provider move in progress, so a Hetzner Cloud entry cannot be added yet. Finish or cancel the DNS provider move first", edit.Ref.Name)
		}
		connection = s.GetConnectionRevision()
		steps = []resource.Step{makeStep(resource.ActionCreate, resource.ProviderCreateEntry, s.GetLocation()+" · "+s.GetCost())}
	default:
		return nil, fault.New(revision.ErrInvalid, "choose a supported Hetzner resource")
	}
	if int(connection) != row.Revision {
		a, err := m.asset(ctx, edit.ID)
		if err != nil || a.ChangeID != change {
			return nil, fault.New(revision.ErrInvalid, "the Hetzner token changed. Review a new plan")
		}
	}
	return steps, nil
}

// ApplyCloud runs a reviewed provider step against its durable receipt.
func (m *Manager) ApplyCloud(ctx context.Context, change store.Change, edit revision.CloudEdit, step resource.ProviderStep) error {
	if provider, err := m.editProvider(ctx, edit); err != nil {
		return err
	} else if provider != Hetzner {
		return m.applyCloudAt(ctx, provider, change, edit, step)
	}
	project, p, err := m.connected(ctx)
	if err != nil {
		return err
	}
	switch step.Action {
	case resource.ProviderCreateServer, resource.ProviderWaitForServer:
		s, ok := edit.After.(*spec.CloudServerSpec)
		if !ok {
			return errors.New("the reviewed server settings are missing")
		}
		return m.runServer(ctx, p, project.Revision, change, edit, step.Action, s)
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
		// Only a failed enrollment needs its ticket and any issued identity revoked.
		// A server already evacuated by a prior change needs just provider deletion.
		var deletion error
		if a.State == stateCleanup && a.TokenID != "" && a.ServerID == "" {
			deletion = m.cleanupServer(ctx, p, change, &a, false)
		} else {
			deletion = removeServer(ctx, p, &a)
		}
		if deletion != nil {
			if errors.Is(deletion, context.Canceled) {
				return deletion
			}
			a.State = stateCleanup
			keep, done := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer done()
			return errors.Join(fmt.Errorf("%s is still at Hetzner and may still incur charges. Review its deletion on the Servers page: %w", a.Name, revision.ErrCloudCleanup), deletion, m.record(keep, a))
		}
		return m.complete(ctx, a, change, "cloud_server.delete", true)
	case resource.ProviderCreateEntry, resource.ProviderDeleteEntry, resource.ProviderDetachEntryTarget:
		return m.runEntry(ctx, p, project.Revision, change, edit, step.Action)
	default:
		return errors.New("the plan has an unknown Hetzner operation")
	}
}

func marker(install, change, resourceID string) string {
	sum := sha256.Sum256([]byte(install + "/" + change + "/" + resourceID))
	return fmt.Sprintf("dw-%x", sum[:16])
}

func (m *Manager) newAsset(change store.Change, edit revision.CloudEdit, location string) store.CloudAsset {
	return store.CloudAsset{
		ResourceID: edit.ID, ChangeID: change.ID, Name: edit.Ref.Name, Location: location, Kind: string(edit.Ref.Kind),
		Marker: marker(m.Identity.InstallID(), change.ID, edit.ID), State: stateCreating,
	}
}

func (m *Manager) runServer(ctx context.Context, p Provider, connection int, change store.Change, edit revision.CloudEdit, step resource.ProviderAction, s *spec.CloudServerSpec) error {
	a, err := m.asset(ctx, edit.ID)
	if errors.Is(err, store.ErrNotFound) && step == resource.ProviderCreateServer {
		if connection != int(s.GetConnectionRevision()) {
			return errors.New("the Hetzner token changed. Review a new plan")
		}
		a = m.newAsset(change, edit, s.GetLocation())
		if err := m.record(ctx, a); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if a.ChangeID != change.ID {
		return errors.New("another change owns this Hetzner server. Review its activity")
	}
	if a.State == stateReady {
		return nil
	}
	if a.State == stateCleanup {
		return cleanupError(a)
	}
	if step == resource.ProviderCreateServer {
		err = m.startServer(ctx, p, change, &a, s)
	} else {
		err = m.waitServer(ctx, change, &a)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err == nil {
		return nil
	}
	// Cleanup gets its own bounded context, including when a step timed out.
	clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), operationTimeout)
	defer cancel()
	if cleanup := m.cleanupServer(clean, p, change, &a, true); cleanup != nil {
		return errors.Join(err, cleanupError(a), cleanup)
	}
	return fmt.Errorf("%w. Dockwell cleaned up the Hetzner server and its join ticket", err)
}

func (m *Manager) startServer(ctx context.Context, p Provider, change store.Change, a *store.CloudAsset, s *spec.CloudServerSpec) error {
	ctx, cancel := context.WithTimeout(ctx, operationTimeout)
	defer cancel()
	if a.ProviderID == 0 {
		if a.TokenID == "" {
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
			a.TokenID, a.ExpiresAt = ticket.TokenID, ticket.ExpiresAt
			if err := m.record(ctx, *a); err != nil {
				return err
			}
			data := cloudInit(a.Name, install, m.Releases, m.Version, ticket.Value, s.GetSshPublicKey(), s.GetSshKey() != "")
			node, action, err := p.CreateServer(ctx, ServerSpec{
				Name: a.Name, Location: s.GetLocation(),
				Type: s.GetServerType(), Image: s.GetImage(), SSHKey: s.GetSshKey(), UserData: data, Owner: a.Marker, Labels: s.GetLabels(),
			})
			if node.ID > 0 {
				a.ProviderID, a.ActionID = node.ID, action
				setServerAddresses(a, node)
			}
			if err != nil {
				return err
			}
			if node.ID == 0 {
				return errors.New("the Hetzner API did not identify the new server")
			}
		} else {
			// The ticket's secret is never persisted. If the create did reach the
			// provider, its ownership label identifies exactly what to resume.
			node, err := p.FindServer(ctx, a.Marker)
			if err != nil {
				return fmt.Errorf("could not resume the original Hetzner request: %w", err)
			}
			a.ProviderID = node.ID
			setServerAddresses(a, node)
		}
		if err := m.record(ctx, *a); err != nil {
			return err
		}
	}
	if err := p.Wait(ctx, a.ActionID); err != nil {
		return err
	}
	for interval := time.Second; ; interval = min(2*interval, 10*time.Second) {
		node, err := p.Server(ctx, a.ProviderID)
		if err != nil {
			return err
		}
		if node.Owner != a.Marker {
			return errors.New("the Hetzner server no longer has the ownership marker for this change")
		}
		if node.Status == "running" {
			a.ActionID = 0
			setServerAddresses(a, node)
			if a.IPv4 == "" && a.IPv6 == "" {
				return errors.New("the Hetzner server has no public address for enrollment")
			}
			return m.record(ctx, *a)
		}
		if node.Status != "initializing" && node.Status != "starting" {
			return errors.New("the new Hetzner server did not start")
		}
		if err := pause(ctx, interval); err != nil {
			return err
		}
	}
}

func setServerAddresses(a *store.CloudAsset, node Asset) {
	a.IPv4 = address(node.Address)
	a.IPv6 = ""
	if node.IPv6Prefix.IsValid() {
		a.IPv6 = node.IPv6Prefix.String()
	}
}

func address(a netip.Addr) string {
	if a.IsValid() {
		return a.String()
	}
	return ""
}

func (m *Manager) waitServer(ctx context.Context, change store.Change, a *store.CloudAsset) error {
	if a.TokenID == "" || a.ExpiresAt.IsZero() {
		return errors.New("the server's join ticket is missing")
	}
	ctx, cancel := context.WithDeadline(ctx, a.ExpiresAt)
	defer cancel()
	for {
		if err := m.DB.View(ctx, func(tx *store.Tx) error {
			ticket, err := tx.GetJoinToken(ctx, a.TokenID)
			if err == nil {
				a.ServerID = ticket.UsedBy
			}
			return err
		}); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return errors.New("the server did not join Dockwell before its ticket expired")
			}
			return err
		}
		if a.ServerID != "" && (m.Joined == nil || m.Joined(a.ServerID)) {
			a.State = stateReady
			return m.complete(ctx, *a, change, "cloud_server.create", false)
		}
		select {
		case <-ctx.Done():
			return errors.New("the server did not join Dockwell before its ticket expired")
		case <-time.After(time.Second):
		}
	}
}

func actor(c store.Change) string { return cmp.Or(c.AppliedBy, c.Actor) }

func (m *Manager) complete(ctx context.Context, a store.CloudAsset, c store.Change, action string, remove bool) error {
	record := func(tx *store.Tx) error {
		if remove {
			if _, err := tx.CloudAsset(ctx, a.ResourceID); errors.Is(err, store.ErrNotFound) {
				return nil
			} else if err != nil {
				return err
			}
			if a.Kind == string(cloud.EntryKind) {
				if err := retireEntry(ctx, tx, a); err != nil {
					return err
				}
			} else if err := tx.DeleteCloudAsset(ctx, a.ResourceID); err != nil {
				return err
			}
		} else if err := tx.PutCloudAsset(ctx, a); err != nil {
			return err
		}
		return tx.RecordEvent(ctx, store.Event{
			ID: id.New(id.Event), At: time.Now(), Actor: actor(c), Surface: cmp.Or(c.AppliedVia, c.ProposedVia),
			Action: action, Subject: a.Name, Target: a.ServerID, Detail: providerID(a.ProviderID),
		})
	}
	if remove && a.Kind == string(cloud.ServerKind) && a.ServerID != "" {
		return m.Engine.RecordCloudServerDeletion(ctx, c.ID, a.ServerID, record)
	}
	err := m.DB.Update(ctx, record)
	if err == nil && !remove && a.ServerID != "" && m.UpdateCloud != nil {
		m.UpdateCloud(cloudServer(a))
	}
	return err
}

func cleanupError(a store.CloudAsset) error {
	asset, at := a.Name, Title(providerOf(a))
	if key := keyOf(a); key != "" {
		asset += " (" + at + " ID " + key + ")"
	}
	return fmt.Errorf("cleanup at %s needs attention for %s. Review its delete plan in Dockwell: %w", at, asset, revision.ErrCloudCleanup)
}

func (m *Manager) cleanupServer(ctx context.Context, p Provider, change store.Change, a *store.CloudAsset, forget bool) error {
	return m.cleanupWith(ctx, change, a, forget, func() error { return removeServer(ctx, p, a) })
}

// cleanupWith revokes a failed server's ticket, or the server that used it, and
// then deletes it at the provider with remove.
func (m *Manager) cleanupWith(ctx context.Context, change store.Change, a *store.CloudAsset, forget bool, remove func() error) error {
	var revoke error
	if a.TokenID != "" {
		_, err := m.Identity.RevokeTicket(ctx, actor(change), a.TokenID)
		if errors.Is(err, store.ErrConflict) {
			err = m.DB.View(ctx, func(tx *store.Tx) error {
				t, err := tx.GetJoinToken(ctx, a.TokenID)
				a.ServerID = t.UsedBy
				return err
			})
			if a.ServerID != "" {
				revoke = m.Identity.Revoke(ctx, a.ServerID, actor(change))
				if errors.Is(revoke, store.ErrNotFound) {
					revoke = nil
				}
				if revoke == nil && m.Removed != nil {
					m.Removed(a.ServerID)
				}
			} else {
				revoke = cmp.Or(err, errors.New("could not identify the server that used the ticket"))
			}
		} else if err != nil {
			revoke = err
		}
	}
	deletion := remove()
	// What's recorded of a cleanup is written whatever the cleanup's own
	// deadline left: a receipt must never stay silent (ADR 0146).
	keep, done := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer done()
	if revoke != nil || deletion != nil {
		a.State = stateCleanup
		if deletion != nil && a.FailedAt.IsZero() {
			a.FailedAt = time.Now().UTC().Truncate(time.Millisecond)
		}
		return errors.Join(revoke, deletion, m.recordRun(keep, *a))
	}
	if !forget {
		return nil
	}
	// A cleanup that landed on a receipt retired meanwhile is recorded on it.
	if done, err := m.closeIfRetired(keep, a.ResourceID, []string{a.ProviderKey}); err != nil || done {
		return err
	}
	if err := m.forget(keep, a.ResourceID); err != nil {
		a.State = stateCleanup
		return errors.Join(err, m.recordRun(keep, *a))
	}
	return nil
}

func removeServer(ctx context.Context, p Provider, a *store.CloudAsset) error {
	var found Asset
	var err error
	if a.ProviderID == 0 {
		found, err = p.FindServer(ctx, a.Marker)
	} else {
		found, err = p.Server(ctx, a.ProviderID)
	}
	if a.ProviderID > 0 && errors.Is(err, ErrMissing) {
		found, err = p.FindServer(ctx, a.Marker)
	}
	if errors.Is(err, ErrMissing) {
		return nil
	}
	if err != nil {
		return err
	}
	if found.ID <= 0 || found.Owner != a.Marker {
		return errors.New("the Hetzner server's ownership marker changed. Check it in the connected project")
	}
	a.ProviderID = found.ID
	action, err := p.DeleteServer(ctx, found.ID)
	if errors.Is(err, ErrMissing) {
		return nil
	}
	if err != nil {
		return err
	}
	return p.Wait(ctx, action)
}

func cloneTargets(in []int64) []int64 {
	out := slices.Clone(in)
	slices.Sort(out)
	return slices.Compact(out)
}
