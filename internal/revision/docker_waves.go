// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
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

const dockerWaveRules = 2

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
		for _, c := range u.Containers {
			if c.Environment == "" {
				continue
			}
			env, err := tx.GetResourceByID(ctx, c.Environment)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			c.EnvironmentName = env.Name
		}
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
func (e *Engine) dockerTopology(ctx context.Context, p *Plan, project bool) ([]*v1.WaveConstraint, error) {
	var constraints []*v1.WaveConstraint
	err := e.db.View(ctx, func(tx *store.Tx) error {
		var err error
		constraints, err = e.dockerTopologyIn(ctx, tx, p, project)
		return err
	})
	return constraints, err
}

func (e *Engine) dockerTopologyIn(ctx context.Context, tx *store.Tx, p *Plan, project bool) ([]*v1.WaveConstraint, error) {
	var constraints []*v1.WaveConstraint
	servers := p.disruptiveServers()
	if p.WaveRules >= 2 {
		rows, err := tx.ListKind(ctx, string(host.Kind))
		if err != nil {
			return nil, err
		}
		pools := map[string][]string{}
		for _, row := range rows {
			if row.Spec == nil || !slices.Contains(servers, row.Scope) {
				continue
			}
			var h spec.ServerHost
			if err := proto.Unmarshal(row.Spec, &h); err != nil {
				return nil, err
			}
			if pool, ok := h.Labels["pool"]; ok {
				pools[pool] = append(pools[pool], row.Scope)
			}
		}
		for pool, members := range pools {
			slices.Sort(members)
			constraints = append(constraints, &v1.WaveConstraint{Kind: "pool", Name: pool, Servers: members})
		}
	}
	// The revision transaction places the drain's services and routes before
	// admission. Review precisely that topology, then read it back at commit.
	projected := map[string][]string{}
	if project {
		for i := range p.Resources {
			r := &p.Resources[i]
			if r.Ref.Kind == serviceKind || r.Ref.Kind == routeKind {
				projected[r.ID] = r.Servers
			}
		}
	}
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
			if after, ok := projected[row.ID]; ok {
				placed = slices.Clone(after)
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
				way := x.GetPublish().GetWay()
				// A route whose TLS terminates at a tunnel or proxy cannot be
				// checked directly against the server's public HTTPS address.
				rule.Tunnel = way == spec.RouteWay_ROUTE_WAY_SERVER_TUNNEL || way == spec.RouteWay_ROUTE_WAY_OWN_TUNNEL
				rule.HttpOnly = !rule.Tunnel && x.GetTls() == "off"
				if x.GetFleet() != nil {
					rule.Kind = "fleet"
					// Only carry the reviewed choice over to this same sole
					// ingress. All peers and paths remain fingerprinted.
					if len(placed) == 1 {
						rule.AcceptedDowntime = slices.ContainsFunc(p.WaveConstraints, func(w *v1.WaveConstraint) bool {
							return w.AcceptedDowntime && w.Kind == "fleet" && w.Name == rule.Name && w.Path == rule.Path && w.Scope == rule.Scope && slices.Equal(w.Servers, placed)
						})
					}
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

// onlyLeftRestarting says now is reviewed but for copies that came off the
// servers the plan restarts, as the reconciler takes them off a server whose
// restart waits for them (ADR 0147): a service's rule may lose those servers,
// or go where none of its copies is left on one, and nothing else may differ.
func onlyLeftRestarting(now, reviewed []*v1.WaveConstraint, restarts []string) bool {
	key := func(w *v1.WaveConstraint) string {
		return w.GetKind() + "\x00" + w.GetScope() + "\x00" + w.GetName() + "\x00" + w.GetPath() + "\x00" + w.GetDatabaseId()
	}
	left := map[string]*v1.WaveConstraint{}
	for _, w := range now {
		left[key(w)] = w
	}
	for _, r := range reviewed {
		k := key(r)
		n, ok := left[k]
		delete(left, k)
		if ok && proto.Equal(n, r) {
			continue
		}
		if r.GetKind() != string(serviceKind) && r.GetKind() != "primary" {
			return false
		}
		// Gone from the topology: none of its copies is on a server the plan
		// restarts any more.
		if !ok {
			continue
		}
		rest := proto.CloneOf(n)
		rest.Servers = r.GetServers()
		if !proto.Equal(rest, r) {
			return false
		}
		servers := n.GetServers()
		if slices.ContainsFunc(servers, func(s string) bool { return !slices.Contains(r.GetServers(), s) }) ||
			slices.ContainsFunc(r.GetServers(), func(s string) bool { return !slices.Contains(servers, s) && !slices.Contains(restarts, s) }) {
			return false
		}
	}
	return len(left) == 0
}

func sameTopology(a, b []*v1.WaveConstraint) bool {
	return slices.EqualFunc(a, b, func(a, b *v1.WaveConstraint) bool { return proto.Equal(a, b) })
}

func dockerNote(key, format string, names ...string) *v1.PlanNote {
	args := make([]any, len(names))
	for i := range names {
		args[i] = names[i]
	}
	return &v1.PlanNote{Reason: key, Names: names, Named: true, Message: fmt.Sprintf(format, args...)}
}

func dockerPartition(r *Rollout, control string, rules []*v1.WaveConstraint, names map[string]string) *Waves {
	w := &Waves{PerPool: cmp.Or(r.PerPool, 1), Pause: r.Pause, Held: map[string]string{}, HeldNotes: map[string]*v1.PlanNote{}}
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
			var reason *v1.PlanNote
			for _, rule := range rules {
				if !slices.Contains(rule.Servers, id) {
					continue
				}
				if rule.Kind == "pool" {
					var count uint32
					for _, peer := range wave {
						if slices.Contains(rule.Servers, peer) {
							count++
						}
					}
					if count >= w.PerPool {
						reason = dockerNote("docker_pool_wait", "%s waits because pool:%s has reached its limit of %s per wave", names[id], rule.Name, strconv.FormatUint(uint64(w.PerPool), 10))
						break
					}
					continue
				}
				for _, peer := range wave {
					if slices.Contains(rule.Servers, peer) {
						reason = dockerNote("docker_wait", "%s waits for %s because both serve %s", names[id], names[peer], rule.Name)
						break
					}
				}
				if reason != nil {
					break
				}
			}
			if reason == nil {
				break
			}
			w.Held[id] = reason.Message
			w.HeldNotes[id] = reason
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

// Only hosts whose containers stop count against a shared availability
// budget. A mixed update can also have harmless steps in the same rollout.
func (p *Plan) disruptiveServers() []string {
	var ids []string
	for i := range p.Resources {
		r := &p.Resources[i]
		if r.DockerUpgrade != nil || r.Reboot != nil || r.Unit.StopsDocker() || r.Install != nil && r.Install.DockerRestarts && !r.Install.KeepsRunning {
			ids = append(ids, r.Ref.Scope)
		}
	}
	return ids
}

func (e *Engine) freezeDocker(ctx context.Context, p *Plan, with planWith) error {
	servers := p.disruptiveServers()
	p.WaveRules = dockerWaveRules
	if with.reviewed != nil {
		p.WaveConstraints = with.reviewed.WaveConstraints
	}
	rules, err := e.dockerTopology(ctx, p, len(with.drains) > 0)
	if err != nil {
		return err
	}
	for _, rule := range rules {
		if rule.Kind != "fleet" || len(rule.Servers) != 1 {
			continue
		}
		if with.reviewed != nil && !rule.AcceptedDowntime {
			return fault.New(ErrPlanChanged, "Accept downtime for %s or add an ingress, then plan again", rule.Name)
		}
		if with.rollout != nil {
			rule.AcceptedDowntime = slices.Contains(with.rollout.AcceptDowntime, rule.Name)
		}
	}
	p.WaveConstraints = rules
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
	upgrade := p.HasDockerUpgrade()
	if with.reviewed == nil {
		rollout := Rollout{Servers: servers}
		if with.rollout != nil {
			rollout = *with.rollout
			rollout.Servers = nil
			for _, id := range with.rollout.Servers {
				if slices.ContainsFunc(p.Resources, func(r ResourcePlan) bool {
					return r.Ref.Scope == id && (r.DockerUpgrade != nil || r.Reboot != nil || r.Install != nil || r.Unit != nil)
				}) {
					rollout.Servers = append(rollout.Servers, id)
				}
			}
		}
		if upgrade || len(rollout.Servers) > 1 {
			// Keep all healthy peers in the gate, but only separate
			// hosts whose workloads can stop from each other.
			conflicts := rules
			if len(rollout.Servers) != len(servers) {
				conflicts = make([]*v1.WaveConstraint, len(rules))
				for i, rule := range rules {
					conflicts[i] = proto.CloneOf(rule)
					conflicts[i].Servers = slices.DeleteFunc(conflicts[i].Servers, func(id string) bool { return !slices.Contains(servers, id) })
				}
			}
			p.Waves = dockerPartition(&rollout, e.ControlServer(), conflicts, names)
			p.Waves.KeepGoing = !upgrade && rollout.KeepGoing
		}
	}
	var served map[dockerRoute]bool
	if with.reviewed == nil {
		// A peer outside the rollout can be the one keeping a domain up.
		probes := slices.DeleteFunc(slices.Clone(rules), func(r *v1.WaveConstraint) bool {
			return !upgrade && r.Kind != "fleet"
		})
		served = e.dockerRouteChecks(ctx, probes, all)
		if !upgrade {
			for i := range p.Servers {
				sp := &p.Servers[i]
				if slices.Contains(servers, sp.Server) {
					sp.Availability = e.availabilityNotes(rules, sp.Server, names, served, false)
				}
			}
		}
	}
	if !upgrade {
		return nil
	}
	for i := range p.Resources {
		r := &p.Resources[i]
		u := r.DockerUpgrade
		if u == nil && len(with.drains) > 0 && r.Ref.Kind != host.Kind {
			continue
		}
		if u == nil {
			return fault.New(ErrInvalid, "Plan Docker upgrades separately from other changes")
		}
		server := r.Ref.Scope
		if u.Control != (server == e.ControlServer()) || p.Waves.waveOf(server) == 0 {
			return fault.New(ErrPlanChanged, "The control server or rollout changed. Plan again")
		}
		// Observations in the reviewed plan stay frozen when apply checks the
		// fingerprint. Dispatch takes a separate, durable snapshot.
		if with.reviewed != nil {
			continue
		}
		// These exact managed replicas will have gone through the scheduler's
		// delete steps. Every other ID must still match when the agent starts.
		if len(with.drains) > 0 {
			u.Containers = slices.DeleteFunc(u.Containers, func(c *v1.DockerUpgradeContainer) bool {
				return c.Managed && c.Environment != "" && slices.ContainsFunc(p.Resources, func(move ResourcePlan) bool {
					return move.Ref == (resource.Ref{Kind: serviceKind, Scope: c.Environment, Name: c.Service}) && slices.Contains(move.Previous, server) && !slices.Contains(move.Servers, server)
				})
			})
		}
		u.Downtime = nil
		u.DowntimeNotes = nil
		if u.Control {
			u.ControlAccess = "ssh -L 7600:127.0.0.1:7600 you@" + names[server]
		}
		u.DowntimeNotes = e.availabilityNotes(rules, server, names, served, u.Transaction.GetKeepsRunning())
		snapshot := e.dockerSnapshot(ctx, rules, server, u, served)
		u.DowntimeNotes = append(u.DowntimeNotes, snapshot.SkippedChecks...)
		for _, note := range u.DowntimeNotes {
			u.Downtime = append(u.Downtime, note.Message)
		}
		if step := p.step(server, r.Ref); step != nil {
			step.DockerUpgrade = u
		}
	}
	return nil
}

// availabilityNotes describes the same peers the gate will check again at dispatch.
func (e *Engine) availabilityNotes(rules []*v1.WaveConstraint, server string, names map[string]string, served map[dockerRoute]bool, keepsRunning bool) []*v1.PlanNote {
	var notes []*v1.PlanNote
	for _, rule := range rules {
		if !slices.Contains(rule.Servers, server) || keepsRunning && rule.Kind != "fleet" {
			continue
		}
		line := dockerNote("docker_stop", "%s stops during the restart", rule.Name)
		switch rule.Kind {
		case "pool":
			continue
		case "service", "fleet":
			ref := resource.Ref{Kind: serviceKind, Scope: rule.Scope, Name: rule.Name}
			var others []string
			for _, id := range rule.Servers {
				if id == server {
					continue
				}
				if rule.Kind == "fleet" && served[dockerRoute{id, rule}] || rule.Kind == "service" && e.dockerHealthy(ref, id, e.now().Add(-dockerFresh)) {
					others = append(others, names[id])
				}
			}
			switch {
			case len(others) > 0:
				line = dockerNote("docker_serving", "%s keeps serving from %s", rule.Name, strings.Join(others, ", "))
			case rule.Kind == "fleet" && rule.AcceptedDowntime:
				line = dockerNote("docker_ingress_accepted", "%s goes down during the restart. Downtime accepted", rule.Name)
			case rule.Kind == "fleet" && len(rule.Servers) == 1:
				line = dockerNote("docker_ingress_wait", "Accept downtime for %s or add an ingress, then plan again", rule.Name)
			case rule.Kind == "fleet":
				line = dockerNote("docker_ingress_unhealthy", "%s has no other verified ingress. This step will wait", rule.Name)
			case len(rule.Servers) > 1:
				line = dockerNote("docker_replica_wait", "%s has no other healthy replica. This step will wait", rule.Name)
			}
		case "primary":
			line = dockerNote("docker_writes", "%s pauses writes during the restart", rule.Name)
		case "pair":
			if rule.Primary == server {
				continue
			}
			line = dockerNote("docker_standby", "%s waits for its standby before writing", rule.Name)
		case "route":
			line = dockerNote("docker_down", "%s goes down during the restart", rule.Name)
		}
		notes = append(notes, line)
	}
	return notes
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

type dockerGateError struct{ note *v1.PlanNote }

func (g *dockerGateError) Error() string { return g.note.Message }

const dockerFresh = 2 * DefaultGateWait

func (e *Engine) dockerGate(ctx context.Context, p *Plan, server string) error {
	// A copy a fleet route sends to that the plan doesn't keep through the
	// restart is waited for, at every dispatch, until the reconciler has taken it
	// off (ADR 0147).
	if why, err := e.holdsServingCopies(ctx, p, server); err != nil {
		return err
	} else if why != nil {
		return &dockerGateError{why}
	}
	rules := p.WaveConstraints
	checkPlacement := func() error {
		now, err := e.dockerTopology(ctx, p, false)
		if err != nil {
			return err
		}
		if !sameTopology(now, p.WaveConstraints) && !onlyLeftRestarting(now, p.WaveConstraints, p.disruptiveServers()) {
			return &dockerGateError{dockerNote("docker_placement", "Pool membership or service, database or ingress placement changed. Stop and review a new plan")}
		}
		// Availability is checked against placement as it is now: a copy that
		// came off a server isn't waited for there (ADR 0147).
		rules = now
		return nil
	}
	if err := checkPlacement(); err != nil {
		return err
	}
	wait := e.gateWait
	if wait <= 0 {
		wait = 2 * time.Minute
	}
	gate, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	for waited := false; ; waited = true {
		err := e.availableForDocker(gate, rules, server)
		if err == nil {
			// A peer may have moved during the wait. Recheck placement once
			// on success instead of reading every service on every tick.
			if waited {
				return checkPlacement()
			}
			return nil
		}
		select {
		case <-gate.Done():
			return err
		case <-time.After(time.Second):
		}
	}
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
				return peer != server && e.dockerHealthy(ref, peer, e.now().Add(-dockerFresh))
			}) {
				note := dockerNote("docker_replica_gate", "%s has no other healthy replica", rule.Name)
				note.Resource = &v1.ResourceRef{Kind: "service", Scope: rule.Scope, Name: rule.Name}
				return &dockerGateError{note}
			}
		case "fleet":
			if len(rule.Servers) == 1 && rule.AcceptedDowntime {
				continue
			}
			if !slices.ContainsFunc(rule.Servers, func(peer string) bool {
				return peer != server && e.dockerProbe != nil && e.dockerProbe(ctx, peer, rule.Name, []string{rule.Path})
			}) {
				return &dockerGateError{dockerNote("docker_ingress_gate", "%s has no other verified ingress", rule.Name)}
			}
		}
	}
	return nil
}
