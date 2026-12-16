// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/host"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
	"github.com/dockwell/dockwell/internal/store"
)

const dockerWaveRules = 1

type dockerAgent interface {
	DockerUpgrade(context.Context, resource.Ref, *agentv1.UpgradeDocker) (*v1.HostDockerUpgrade, error)
}

func (e *Engine) dockerCall(ctx context.Context, server string, ask *agentv1.UpgradeDocker) (*v1.HostDockerUpgrade, error) {
	a, online := e.agents.Agent(server)
	if !online {
		return nil, resource.ErrNotConnected
	}
	d, ok := a.(dockerAgent)
	if !ok {
		return nil, errors.New("this agent cannot upgrade Docker. Upgrade the agent first")
	}
	ask.Control = server == e.ControlServer()
	return d.DockerUpgrade(ctx, resource.Ref{Kind: host.Kind, Scope: server, Name: host.Name}, ask)
}

// PreviewDockerUpgrade reads the exact packages and inventory for one server.
func (e *Engine) PreviewDockerUpgrade(ctx context.Context, server, version string, major uint32) (*v1.HostDockerUpgrade, error) {
	u, err := e.dockerCall(ctx, server, &agentv1.UpgradeDocker{Operation: "plan", Version: version, Major: major})
	if err != nil {
		return nil, err
	}
	if u.GetTo() == "" || len(u.GetTransaction().GetPackages()) == 0 || u.Control != (server == e.ControlServer()) {
		return nil, errors.New("the agent could not verify the Docker upgrade. Check the agent and plan again")
	}
	// Restart estimates are historical facts, frozen with this review.
	err = e.db.View(ctx, func(tx *store.Tx) error {
		changes, err := tx.ListApplyingAndRecentFleetChanges(ctx, []string{server}, []string{store.FleetDockerUpgrade}, time.Time{})
		if err != nil {
			return err
		}
		for i := range changes {
			if changes[i].Fleet != store.FleetDockerUpgrade {
				continue
			}
			progress, err := decodeProgress(changes[i].Progress)
			if err != nil {
				return err
			}
			for j := range progress.Steps {
				st := &progress.Steps[j]
				if st.Server == server && st.DockerUpgrade.GetRestartSeconds() > 0 {
					u.RestartSeconds = st.DockerUpgrade.RestartSeconds
					return nil
				}
			}
		}
		return nil
	})
	return u, err
}

// HasDockerUpgrade identifies a reviewed Docker Engine rollout.
func (p *Plan) HasDockerUpgrade() bool {
	return p != nil && slices.ContainsFunc(p.Resources, func(r ResourcePlan) bool { return r.DockerUpgrade != nil })
}

func dockerUpgradeIn(p *planRead, ref resource.Ref) *v1.HostDockerUpgrade {
	if r := p.first(ref, func(r *ResourcePlan) bool { return r.DockerUpgrade != nil }); r != nil {
		return proto.CloneOf(r.DockerUpgrade)
	}
	return nil
}

// Freeze every peer, even a server left out of this change. Health and
// reachability are observations, so they are deliberately not fingerprinted.
func (e *Engine) dockerTopology(ctx context.Context, servers []string) ([]*v1.WaveConstraint, error) {
	var constraints []*v1.WaveConstraint
	err := e.db.View(ctx, func(tx *store.Tx) error {
		var err error
		constraints, err = e.dockerTopologyIn(ctx, tx, servers)
		return err
	})
	return constraints, err
}

func (e *Engine) dockerTopologyIn(ctx context.Context, tx *store.Tx, servers []string) ([]*v1.WaveConstraint, error) {
	var constraints []*v1.WaveConstraint
	for _, kind := range []resource.Kind{serviceKind, pgreplica.Kind, "route"} {
		rows, err := tx.ListKind(ctx, string(kind))
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if row.Spec == nil {
				continue
			}
			placed, err := tx.Placement(ctx, row.ID, row.Revision)
			if err != nil {
				return nil, err
			}
			plain, err := e.open(ctx, tx, store.InRevision(row.ID, row.Kind, row.Revision), row.Spec)
			if err != nil {
				return nil, err
			}
			m, err := e.kinds.Decode(kind, plain)
			if err != nil {
				return nil, err
			}
			rule := &v1.WaveConstraint{Kind: string(kind), Scope: row.Scope, Name: row.Name, Servers: placed}
			switch x := m.(type) {
			case *spec.Service:
				if _, ok := database.FromSpec(x); ok {
					rule.Kind = "primary"
				}
			case *spec.PostgresReplica:
				if x.GetPromoted() {
					continue
				}
				rule.Kind = "pair"
				rule.Name = x.GetService()
				rule.Primary = x.GetPrimaryServer()
				rule.DatabaseId = x.GetDatabaseId()
				rule.Servers = []string{x.GetPrimaryServer(), x.GetServer()}
			case *spec.Route:
				rule.Name = x.GetDomain()
				rule.Path = cmp.Or(x.GetPath(), "/")
				if x.GetFleet() != nil {
					rule.Kind = "fleet"
				}
			default:
				return nil, fmt.Errorf("cannot identify %s. Check its placement and plan again", row.Name)
			}
			if !slices.ContainsFunc(rule.Servers, func(s string) bool { return slices.Contains(servers, s) }) {
				continue
			}
			slices.Sort(rule.Servers)
			constraints = append(constraints, rule)
		}
	}
	slices.SortFunc(constraints, func(a, b *v1.WaveConstraint) int { return strings.Compare(a.String(), b.String()) })
	return constraints, nil
}

func sameTopology(a, b []*v1.WaveConstraint) bool {
	return slices.EqualFunc(a, b, func(a, b *v1.WaveConstraint) bool { return proto.Equal(a, b) })
}

func dockerPartition(r *Rollout, control string, rules []*v1.WaveConstraint, names map[string]string) *Waves {
	w := &Waves{Pause: r.Pause, KeepGoing: r.KeepGoing, Held: map[string]string{}}
	batch := cmp.Or(r.Batch, (len(r.Servers)+3)/4)
	first := 0
	for _, id := range r.Servers {
		if id == control {
			continue
		}
		if r.Canary && len(w.Order) == 0 {
			w.Order = append(w.Order, []string{id})
			first = 1
			continue
		}
		i := first
		for ; i < len(w.Order); i++ {
			wave := w.Order[i]
			if len(wave) >= batch {
				continue
			}
			reason := ""
			for _, rule := range rules {
				if !slices.Contains(rule.Servers, id) {
					continue
				}
				for _, peer := range wave {
					if slices.Contains(rule.Servers, peer) {
						reason = fmt.Sprintf("%s waits for %s because both serve %s", names[id], names[peer], rule.Name)
						break
					}
				}
				if reason != "" {
					break
				}
			}
			if reason == "" {
				break
			}
			w.Held[id] = reason
		}
		if i == len(w.Order) {
			w.Order = append(w.Order, nil)
		}
		w.Order[i] = append(w.Order[i], id)
	}
	if control != "" && slices.Contains(r.Servers, control) {
		w.Order = append(w.Order, []string{control})
	}
	return w
}

func (e *Engine) freezeDocker(ctx context.Context, p *Plan, with planWith) error {
	servers := serversOf(p)
	rules, err := e.dockerTopology(ctx, servers)
	if err != nil {
		return err
	}
	p.WaveRules, p.WaveConstraints = dockerWaveRules, rules
	all := slices.Clone(servers)
	for _, rule := range rules {
		for _, s := range rule.Servers {
			if !slices.Contains(all, s) {
				all = append(all, s)
			}
		}
	}
	names, err := e.serverNames(ctx, all)
	if err != nil {
		return err
	}
	if with.rollout != nil {
		p.Waves = dockerPartition(with.rollout, e.ControlServer(), rules, names)
	}
	if p.Waves == nil {
		p.Waves = dockerPartition(&Rollout{Servers: servers}, e.ControlServer(), rules, names)
	}
	for i := range p.Resources {
		r := &p.Resources[i]
		u := r.DockerUpgrade
		if u == nil {
			return fault.New(ErrInvalid, "Plan Docker upgrades separately from other changes")
		}
		server := r.Ref.Scope
		if u.Control != (server == e.ControlServer()) || p.Waves.waveOf(server) == 0 {
			return fault.New(ErrPlanChanged, "The control server or rollout changed. Plan again")
		}
		u.Downtime = nil
		if u.Control {
			u.ControlAccess = "ssh -L 7600:127.0.0.1:7600 you@" + names[server]
		}
		if !u.Transaction.GetKeepsRunning() {
			for _, rule := range rules {
				if !slices.Contains(rule.Servers, server) {
					continue
				}
				others := []string{}
				for _, id := range rule.Servers {
					if id != server {
						others = append(others, names[id])
					}
				}
				line := rule.Name + " stops during the restart"
				switch rule.Kind {
				case "service":
					if len(others) > 0 {
						line = rule.Name + " keeps serving from " + strings.Join(others, ", ")
					}
				case "primary":
					line = rule.Name + " pauses writes during the restart"
				case "pair":
					if rule.Primary == server {
						continue
					}
					line = rule.Name + " waits for its standby before writing"
				case "fleet":
					if len(others) == 0 {
						line = rule.Name + " has no other ingress. This step will wait"
					} else {
						line = rule.Name + " keeps serving from " + strings.Join(others, ", ")
					}
				case "route":
					line = rule.Name + " goes down during the restart"
				}
				u.Downtime = append(u.Downtime, line)
			}
		}
		if step := p.step(server, r.Ref); step != nil {
			step.DockerUpgrade = u
		}
	}
	return nil
}

// SetDockerChecks connects route probes and post-drain upstream checks.
func (e *Engine) SetDockerChecks(probe func(context.Context, string, string, []string) bool, restored func(context.Context, resource.Ref, string) bool) {
	e.dockerProbe, e.dockerRestored = probe, restored
}

func (e *Engine) dockerHealthy(ref resource.Ref, server string, since time.Time) bool {
	if e.replicaHealth == nil {
		return false
	}
	state, heard := e.replicaHealth(ref, server)
	return state == ReplicaHealthy && !heard.Before(since)
}

func (e *Engine) dockerGate(ctx context.Context, p *Plan, server string) error {
	now, err := e.dockerTopology(ctx, serversOf(p))
	if err != nil {
		return err
	}
	if !sameTopology(now, p.WaveConstraints) {
		return errors.New("service, database or ingress placement changed. Restore the reviewed placement or stop and plan again")
	}
	return e.availableForDocker(ctx, p.WaveConstraints, server)
}

func (e *Engine) availableForDocker(ctx context.Context, rules []*v1.WaveConstraint, server string) error {
	for _, rule := range rules {
		if !slices.Contains(rule.Servers, server) {
			continue
		}
		ref := resource.Ref{Kind: serviceKind, Scope: rule.Scope, Name: rule.Name}
		switch rule.Kind {
		case "service":
			if len(rule.Servers) > 1 && !slices.ContainsFunc(rule.Servers, func(peer string) bool {
				return peer != server && e.dockerHealthy(ref, peer, e.now().Add(-30*time.Second))
			}) {
				return fmt.Errorf("%s has no other healthy replica. Restore another replica and check again", rule.Name)
			}
		case "fleet":
			if !slices.ContainsFunc(rule.Servers, func(peer string) bool {
				return peer != server && e.dockerProbe != nil && e.dockerProbe(ctx, peer, rule.Name, []string{rule.Path})
			}) {
				return fmt.Errorf("%s has no other verified ingress. Restore another ingress and check again", rule.Name)
			}
		}
	}
	return nil
}
