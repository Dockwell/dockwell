// SPDX-License-Identifier: AGPL-3.0-only

package container

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
)

// A service can join a network the server already has (ADR 0021). It holds the
// network's name in Docker in its own spec, with no resource of its own to go
// with it: so Dockwell has nothing it could make, change or delete, and what a
// service reaches is in the spec a person approved, not one another change can
// swap beneath it.

const (
	// maxNames is how many other names, or networks the server has, one container
	// may ask for. Each network costs the agent a look at what is on it each time
	// it plans.
	maxNames = 64
	// maxNameLength is the longest name a DNS lookup can ask for.
	maxNameLength = 253
)

// dockerOwnNetworks are the networks that mean something to Docker by name, so
// joining one is not joining a network the server has.
var dockerOwnNetworks = map[string]string{
	"host":    "It is the server's own network. Use host_network, as network_mode: host does in a Compose file",
	"none":    "It means no network, which Dockwell can't run yet",
	"default": "It means Docker's default network, where a service with no networks goes. Leave it out",
	// A container on it could take the address of a service that is stopped, and
	// get its traffic (ADR 0024).
	docker.IngressNetwork: "It is the ingress's own, which a route puts a service on. Add a route instead",
}

// validateNetworking checks what a container asks of the server's networks, and
// that each name is one a plan can show as it is.
func validateNetworking(c *resourcev1.Container) error {
	if n := len(c.GetExternalNetworks()); n > maxNames {
		return fmt.Errorf("the container joins %d networks the server has, and Dockwell takes up to %d. Join fewer", n, maxNames)
	}
	if n := len(c.GetAliases()); n > maxNames {
		return fmt.Errorf("the container has %d other names, and Dockwell takes up to %d. Give it fewer", n, maxNames)
	}
	seen := map[string]bool{}
	for _, n := range c.GetExternalNetworks() {
		switch why, reserved := dockerOwnNetworks[n]; {
		case !NameRE().MatchString(n) || len(n) > maxNameLength:
			return fmt.Errorf("%q isn't a valid network name: use letters, digits, dots, dashes and underscores, such as backend", n)
		case reserved:
			return fmt.Errorf("a service can't join %s as a network the server has. %s", n, why)
		case strings.HasPrefix(strings.ToLower(n), serviceForm):
			return fmt.Errorf("the network %s has the form of an environment's, %s<ID>_<name>, so a service can't join it as a network the server has. "+
				"Put both services in one environment, or on a network of the server's own", n, serviceForm)
		case seen[n]:
			return fmt.Errorf("the network %s is listed twice; list each network once", n)
		case slices.Contains(c.GetNetworks(), n):
			return fmt.Errorf("the network %s is listed both as one of the environment's and as one the server has, and a Compose file can't hold both. Rename the environment's", n)
		}
		seen[n] = true
	}
	if len(c.GetNetworks()) == 0 && slices.Equal(c.GetExternalNetworks(), []string{bridge}) {
		c.ExternalNetworks = nil
	}
	slices.Sort(c.ExternalNetworks)
	seen = map[string]bool{}
	for _, a := range c.GetAliases() {
		if err := CheckAlias(a); err != nil {
			return fmt.Errorf("%q %w", a, err)
		}
		if seen[strings.ToLower(a)] {
			return fmt.Errorf("the name %s is listed twice; list each name once", a)
		}
		seen[strings.ToLower(a)] = true
	}
	slices.Sort(c.Aliases)
	if err := validateNetworkAliases(c, seen); err != nil {
		return err
	}
	switch {
	case c.GetHostNetwork() && len(c.GetNetworks())+len(c.GetExternalNetworks()) > 0:
		return errors.New("a service on the server's own network joins no others. Leave out host_network, or its networks")
	case c.GetHostNetwork() && AgentCheck(c.GetHealthcheck()) != nil:
		return errors.New("a service on the server's own network has no address of its own, so the agent can't tell it from whatever else listens there. Use a command check, which runs inside the container")
	case c.GetHostNetwork() && len(c.GetPorts()) > 0:
		return errors.New("a service on the server's own network listens on the server's ports itself, and Docker publishes none for it. Leave out its ports")
	case len(c.GetAliases()) > 0 && len(c.GetNetworks())+len(c.GetExternalNetworks()) == 0:
		return errors.New("a service answers to other names on its networks, and this one has none, so nothing could reach it by them. Put it on a network, or leave out its aliases")
	}
	return nil
}

// validateNetworkAliases checks the names a container answers to on one network
// alone, which seen, its other names, mustn't have, and folds them into its aliases
// where it has one network, as they mean the same there.
func validateNetworkAliases(c *resourcev1.Container, seen map[string]bool) error {
	all := slices.Concat(c.GetNetworks(), c.GetExternalNetworks())
	once := map[string]bool{}
	for _, na := range c.GetNetworkAliases() {
		n, a, ok := strings.Cut(na, "=")
		switch {
		case !ok || !slices.Contains(all, n):
			return fmt.Errorf("%q isn't a name on one of the container's networks: give it as network=name, such as default=web, with a network it joins", na)
		case n == bridge && slices.Contains(c.GetExternalNetworks(), bridge):
			return errors.New("the default Docker bridge does not provide network aliases. Give the alias on a different network")
		case CheckAlias(a) != nil:
			return fmt.Errorf("%q %w", a, CheckAlias(a))
		case seen[strings.ToLower(a)]:
			return fmt.Errorf("the name %s is one of the container's aliases already, which it answers to on every network. List it once", a)
		case once[strings.ToLower(na)]:
			return fmt.Errorf("%s is listed twice; list each name once", na)
		}
		once[strings.ToLower(na)] = true
	}
	dnsNetworks := len(all)
	if slices.Contains(c.GetExternalNetworks(), bridge) {
		dnsNetworks--
	}
	if dnsNetworks == 1 && len(c.GetNetworkAliases()) > 0 {
		for _, na := range c.GetNetworkAliases() {
			_, a, _ := strings.Cut(na, "=")
			c.Aliases = append(c.Aliases, a)
		}
		c.NetworkAliases = nil
		slices.Sort(c.Aliases)
		return nil
	}
	slices.Sort(c.NetworkAliases)
	return nil
}

// aliasesOn are the names a container at t answers to on the network the spec calls
// network: its endpointAliases, and those it answers to there alone.
func aliasesOn(t Target, spec *resourcev1.Container, network string) []string {
	out := endpointAliases(t, spec)
	for _, na := range spec.GetNetworkAliases() {
		if n, a, _ := strings.Cut(na, "="); n == network && t.Scoped {
			out = append(out, a)
		}
	}
	return out
}

// specNetwork is the name a spec gives the network Docker calls name, for a service
// at t: its environment's without their prefix, and the server's as they are.
func specNetwork(t Target, name string) string {
	if t.Scoped {
		return strings.TrimPrefix(name, t.Project+"_")
	}
	return name
}

// CheckAlias says why name can't be another name for a container, in words that go
// after the name. They don't hold it, as a caller may have it from a variable.
func CheckAlias(name string) error {
	switch {
	case !NameRE().MatchString(name) || len(name) > maxNameLength:
		return errors.New("isn't a name a container can answer to: use letters, digits, dots, dashes and underscores, starting with a letter or digit, such as db")
	case strings.HasPrefix(strings.ToLower(name), serviceForm):
		return fmt.Errorf("has the form of a service's container, %s<ID>-<service>-1, so it can't be another name for one. Choose a name that doesn't start with %q", serviceForm, serviceForm)
	case isReadableForm(strings.ToLower(name)):
		return errors.New("has the form of a service's container, <project>.<environment>.<service>-1, so it can't be another name for one, as Docker's DNS would answer it with both. Choose a name that doesn't end in -<number> after two dots")
	}
	return nil
}

// CheckDriver says why name isn't one Docker takes for a driver of a network or a
// volume, such as macvlan or vieux/sshfs:latest. A plan says what a driver reaches by
// its name. It doesn't hold the name, as it may come from a variable.
func CheckDriver(name string) error {
	for i, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case i > 0 && strings.ContainsRune("_.:/-", r):
		default:
			return errors.New("the driver isn't a name Docker takes: use letters, digits, dots, dashes, underscores, colons and slashes, such as macvlan")
		}
	}
	return nil
}

// checkOnItsOwn refuses what only means something for a service. A container on
// its own names Docker's networks, in networks, and is reached by its name.
func checkOnItsOwn(c *resourcev1.Container) error {
	switch {
	case len(c.GetExternalNetworks()) > 0:
		return errors.New("a container on its own names Docker's networks in networks, so it takes no external_networks. List them there")
	case c.GetHostNetwork():
		return errors.New(`a container on its own names the server's own network in networks, so it takes no host_network. Use networks: ["host"]`)
	case len(c.GetAliases()) > 0:
		return errors.New("a container on its own is reached by its name, and takes no aliases. Name it what others reach it by, or run it as a service")
	}
	return nil
}

// networkAccess is what a service reaches through its networks: each network the
// server has, with the other names it takes there, as a person approves it
// answering to those for whatever else is on the network; and the server's own.
func networkAccess(c *resourcev1.Container) []resource.Access {
	var out []resource.Access
	if c.GetHostNetwork() {
		out = append(out, resource.Access{Kind: resource.AccessNetwork})
	}
	names := strings.Join(c.GetAliases(), ",")
	for _, n := range c.GetExternalNetworks() {
		if n != bridge {
			out = append(out, resource.Access{Kind: resource.AccessExternalNetwork, Path: n, Detail: names})
		}
	}
	return out
}

// Answers are the names a service answers to on each of its networks, so that
// nothing else on one can answer to them too. Its Docker network names those the
// server has, and its environment's are given as they are in the spec.
func Answers(name string, c *resourcev1.Container) []resource.Answer {
	if c.GetHostNetwork() {
		return nil
	}
	names := append([]string{name}, c.GetAliases()...)
	out := make([]resource.Answer, 0, len(names)*(len(c.GetNetworks())+len(c.GetExternalNetworks())))
	for _, a := range names {
		for _, n := range c.GetNetworks() {
			out = append(out, resource.Answer{Network: n, Name: a})
		}
		for _, n := range c.GetExternalNetworks() {
			if n != bridge {
				out = append(out, resource.Answer{Network: n, External: true, Name: a})
			}
		}
	}
	for _, na := range c.GetNetworkAliases() {
		n, a, _ := strings.Cut(na, "=")
		out = append(out, resource.Answer{Network: n, External: slices.Contains(c.GetExternalNetworks(), n), Name: a})
	}
	return out
}

// dockerNetworks are the networks a container at t joins, by their names in
// Docker: its environment's first, for a service, or Docker's own for a
// container on its own, then those the server has.
func dockerNetworks(t Target, spec *resourcev1.Container) []string {
	out := make([]string, 0, len(spec.GetNetworks())+len(spec.GetExternalNetworks()))
	if slices.Contains(spec.GetExternalNetworks(), bridge) || !t.Scoped && slices.Contains(spec.GetNetworks(), bridge) {
		out = append(out, bridge)
	}
	for _, n := range spec.GetNetworks() {
		if t.Scoped || n != bridge {
			out = append(out, t.DockerName(n))
		}
	}
	for _, n := range spec.GetExternalNetworks() {
		if n != bridge {
			out = append(out, n)
		}
	}
	return out
}

// endpointAliases are the names a container at t answers to on each network it
// joins: for a service, its service's name and any others. A container on its
// own is reached by its own name.
func endpointAliases(t Target, spec *resourcev1.Container) []string {
	if !t.Scoped {
		return nil
	}
	return append([]string{t.Service}, spec.GetAliases()...)
}

// VerifyFinishedAttachment identifies the replacement made by the approved deploy.
func (d *Docker) VerifyFinishedAttachment(ctx context.Context, t Target, guard *v1.DockerNetworkAttachmentGuard) error {
	deploy := resource.DeployOf(ctx)
	held, err := d.current(ctx, t)
	if err != nil || held == nil || deploy.Change == "" || deploy.Revision <= 0 ||
		held.ID == guard.GetContainerId() || held.Config.Labels[LabelChange] != deploy.Change ||
		held.Config.Labels[LabelRevision] != strconv.Itoa(deploy.Revision) {
		return errors.New("could not identify the replacement from the approved network change. Review the workload again")
	}
	name, networkID := guard.GetNetworkName(), guard.GetNetworkId()
	ep := held.NetworkEndpoint(name, networkID)
	switch guard.GetAction() {
	case v1.DockerNetworkAttachmentAction_DOCKER_NETWORK_ATTACHMENT_ACTION_CONNECT:
		if ep != nil && (ep.NetworkID == networkID || ep.NetworkID == "") {
			if live, err := d.Client.InspectNetwork(ctx, networkID); err == nil && live.ID == networkID && live.Name == name {
				return nil
			}
		}
	case v1.DockerNetworkAttachmentAction_DOCKER_NETWORK_ATTACHMENT_ACTION_DISCONNECT:
		if ep == nil {
			return nil
		}
	default:
	}
	return errors.New("the replacement does not have the approved network membership. Review the workload again")
}

// Docker can key a secondary endpoint by ID until the container starts.
func (d *Docker) nameNetworkEndpoints(ctx context.Context, c *docker.Container) error {
	for key, endpoint := range c.NetworkSettings.Networks {
		if !docker.IsFullID(key) || endpoint != nil && endpoint.NetworkID != "" && endpoint.NetworkID != key {
			continue
		}
		n, err := d.Client.InspectNetwork(ctx, key)
		if err != nil {
			return err
		}
		if n.ID == key && n.Name != key {
			delete(c.NetworkSettings.Networks, key)
			c.NetworkSettings.Networks[n.Name] = endpoint
		}
	}
	return nil
}

// projectNetworks reads a container's networks back into out. A service's that
// don't carry its project's prefix are ones the server has, so nothing but the
// name tells them apart; and Docker's reports of who it answers to on them hold
// more than the spec asked for, by version, which it leaves out.
func projectNetworks(c *docker.Container, t Target, out *resourcev1.Container) {
	if t.Scoped && c.HostConfig.NetworkMode == "host" {
		out.HostNetwork = true
		return
	}
	// The ingress network is the ingress's to give and take, and no spec names
	// it, so being on it isn't drift (ADR 0024). Nor is another environment's
	// network: a service is on one only as a link's member, which that network
	// records (ADR 0084). Nor a database copy's, which a server is on while a copy
	// loads into it.
	networks := slices.DeleteFunc(slices.Sorted(maps.Keys(c.NetworkSettings.Networks)), func(n string) bool {
		return n == docker.IngressNetwork || n == c.Config.Labels[docker.LabelMeshDefault] || strings.HasPrefix(n, docker.CopyPrefix) ||
			t.Scoped && strings.HasPrefix(n, serviceForm) && !strings.HasPrefix(n, t.Project+"_")
	})
	if slices.Equal(networks, []string{bridge}) {
		return
	}
	prefix := t.Project + "_"
	names := map[string]bool{}
	// on is each name on each network, by the spec's name of it.
	on := map[string]map[string]bool{}
	for _, n := range networks {
		switch {
		case !t.Scoped:
			out.Networks = append(out.Networks, n)
		case strings.HasPrefix(n, prefix):
			out.Networks = append(out.Networks, strings.TrimPrefix(n, prefix))
		default:
			out.ExternalNetworks = append(out.ExternalNetworks, n)
		}
		if ep := c.NetworkSettings.Networks[n]; t.Scoped && ep != nil && n != bridge {
			for _, a := range ep.Aliases {
				if a != t.Service && a != t.Name && a != strings.TrimPrefix(c.Name, "/") && (len(a) != 12 || !strings.HasPrefix(c.ID, a)) {
					names[a] = true
					if on[a] == nil {
						on[a] = map[string]bool{}
					}
					on[a][specNetwork(t, n)] = true
				}
			}
		}
	}
	taken := c.Config.Labels[docker.LabelAdopted] != ""
	// A name Dockwell gave on some of a service's networks alone is one of its
	// network_aliases. What was taken on reads as it always did, a name on any of its
	// networks as an alias, but what others linked to it by.
	var only []string
	dnsNetworks := len(networks)
	if slices.Contains(out.GetExternalNetworks(), bridge) {
		dnsNetworks--
	}
	if t.Scoped && !taken && dnsNetworks > 1 {
		for a, nets := range on {
			if len(nets) < dnsNetworks {
				delete(names, a)
				for n := range nets {
					only = append(only, n+"="+a)
				}
			}
		}
	}
	// What was taken on goes by the name it came with, on a network where that
	// reaches it, and goes on answering to that once a replace names it otherwise.
	if came := c.Config.Labels[docker.LabelAdopted]; t.Scoped && came != "" && came != t.Service {
		names[came] = true
	}
	// So do the names others linked to it by, on the network they linked on
	// (ADR 0089): on its one network, as an alias.
	if linked := c.Config.Labels[docker.LabelLinkedAs]; t.Scoped && linked != "" {
		for _, na := range strings.Split(linked, ",") {
			n, a, _ := strings.Cut(na, "=")
			if dnsNetworks == 1 {
				names[a] = true
				continue
			}
			delete(names, a)
			only = append(only, specNetwork(t, n)+"="+a)
		}
	}
	out.Aliases = slices.Sorted(maps.Keys(names))
	slices.Sort(only)
	out.NetworkAliases = slices.Compact(only)
}

// checkRouted refuses taking a service with a route onto the server's own network,
// as Docker can't put it on the ingress's as well, so the route would stop reaching
// it. It looks only as a plan is made, as only a plan knows its other steps: one
// that moves the route too, to a port on the server, can go in either order.
func (d *Docker) checkRouted(ctx context.Context, t Target, spec *resourcev1.Container) error {
	desired := resource.DesiredIn(ctx)
	if !spec.GetHostNetwork() || d.Ingress == nil || !t.Scoped || desired == nil {
		return nil
	}
	routed, err := d.Ingress.RoutedAfter(ctx, t.instance(max(t.Number, 1)), desired)
	if err != nil || !routed {
		return err
	}
	return fmt.Errorf("the service %[1]s has a route, and Docker can't put a container on the server's own network on the ingress's as well, so the route would stop reaching it. "+
		"Send the route to the port %[1]s will listen on with host_port in this change too, or leave out host_network", t.Service)
}

// joinedByName are the networks a container at t joins where others reach it by
// name, by their names in Docker, and the names it answers to there: for a
// service, the networks the server has, with its service's name and its other
// names; for a container on its own, its networks, with its own name. On Docker's
// bridge a container is reached by its address alone, and host and none aren't
// networks others join.
func joinedByName(t Target, spec *resourcev1.Container) (networks, names []string) {
	if t.Scoped {
		if !slices.Contains(spec.GetExternalNetworks(), bridge) {
			return spec.GetExternalNetworks(), endpointAliases(t, spec)
		}
		return slices.DeleteFunc(slices.Clone(spec.GetExternalNetworks()), func(n string) bool { return n == bridge }), endpointAliases(t, spec)
	}
	for _, n := range spec.GetNetworks() {
		if n != bridge && n != "host" && n != "none" {
			networks = append(networks, n)
		}
	}
	return networks, []string{t.Name}
}

// checkNetworks refuses a container whose networks the server hasn't got, by name,
// as it plans and again as it applies. Docker would take a missing network's name as
// the start of another's ID. It looks at what is on each too: two containers
// answering to one name on a network take each other's traffic, and only the server
// sees what other projects run there, or what is on it from outside Dockwell. A
// name is looked up without regard to case, as DNS names are. A service's own
// environment's networks are the control plane's to check (revision.checkAnswers).
func (d *Docker) checkNetworks(ctx context.Context, t Target, spec *resourcev1.Container) error {
	found, err := d.nameClashes(ctx, t, spec)
	if err != nil {
		return err
	}
	for i := range found {
		if !found[i].held {
			return takenName(t, found[i].network, found[i].name, found[i].other)
		}
	}
	return nil
}

// nameClash is a name a container of t would answer to on a network it shares, and
// another there answers to as well.
type nameClash struct {
	network, name string
	other         *docker.Container
	// held says what's being taken on or replaced answers to it there already. Compose
	// gives a service its name on every network it joins, so two installs of one app
	// answer to one name on a network they share, and that's how they run today. Dockwell
	// keeping that changes nothing, where taking the name for a new one would.
	held bool
}

// nameClashes finds every such name, on the networks spec joins. also are containers
// the plan is about that it doesn't say yet.
func (d *Docker) nameClashes(ctx context.Context, t Target, spec *resourcev1.Container, also ...string) ([]nameClash, error) {
	networks, names := joinedByName(t, spec)
	ours := map[string]bool{}
	for _, a := range names {
		ours[strings.ToLower(a)] = true
	}
	// What a plan takes on answers to what it answers to already, and goes on doing so.
	takingOn := map[string]bool{}
	for _, id := range also {
		takingOn[id] = true
	}
	asked := resource.DesiredIn(ctx)
	for di := range asked {
		want := &asked[di]
		if want.Adopt != "" {
			takingOn[want.Adopt] = true
		}
	}
	var out []nameClash
	for _, name := range networks {
		here := maps.Clone(ours)
		if t.Scoped {
			for _, a := range aliasesOn(t, spec, specNetwork(t, name)) {
				here[strings.ToLower(a)] = true
			}
		}
		n, err := d.Client.NetworkNamed(ctx, name)
		switch {
		case docker.IsNotFound(err):
			return nil, d.noSuchNetwork(ctx, t, name)
		case err != nil:
			return nil, err
		}
		// By its name: Docker has a container's ID for a network only once it first
		// starts, so asking by ID wouldn't list one another change has made and not
		// started yet.
		list, err := d.Client.ListContainers(ctx, map[string][]string{"network": {n.Name}})
		if err != nil {
			return nil, err
		}
		held := map[string]bool{}
		var others []*docker.Container
		for i := range list {
			other := &list[i]
			c, err := d.Client.InspectContainer(ctx, other.ID)
			switch {
			case docker.IsNotFound(err):
				continue
			case err != nil:
				return nil, err
			}
			if takingOn[other.ID] || other.Labels[docker.LabelProject] == t.Project && other.Labels[docker.LabelService] == t.Service {
				// Itself, or what a replace left of it.
				for _, a := range answersTo(c, name) {
					held[strings.ToLower(a)] = true
				}
				continue
			}
			others = append(others, c)
		}
		for _, c := range others {
			for _, a := range answersTo(c, name) {
				if here[strings.ToLower(a)] {
					out = append(out, nameClash{network: name, name: a, other: c, held: held[strings.ToLower(a)]})
				}
			}
		}
	}
	return out, nil
}

// answersTo is what c answers to on a network.
func answersTo(c *docker.Container, network string) []string {
	out := []string{strings.TrimPrefix(c.Name, "/")}
	if ep := c.NetworkSettings.Networks[network]; ep != nil {
		out = append(out, ep.Aliases...)
	}
	return out
}

// sharedNames are the names t keeps that others on its networks hold too, for a plan
// to say.
func (d *Docker) sharedNames(ctx context.Context, t Target, spec *resourcev1.Container, container string) ([]resource.SharedName, error) {
	found, err := d.nameClashes(ctx, t, spec, container)
	if err != nil {
		return nil, err
	}
	var out []resource.SharedName
	for i := range found {
		c := &found[i]
		if !c.held {
			continue
		}
		other := strings.TrimPrefix(c.other.Name, "/")
		at := slices.IndexFunc(out, func(s resource.SharedName) bool { return s.Name == c.name && s.Network == c.network })
		if at < 0 {
			out = append(out, resource.SharedName{Name: c.name, Network: c.network, Others: []string{other}})
		} else if !slices.Contains(out[at].Others, other) {
			out[at].Others = append(out[at].Others, other)
		}
	}
	return out, nil
}

// noSuchNetwork says that the network a container at t names isn't on the server,
// and what to do. A name Docker would take as the start of another network's ID is
// said to be that, without naming the network, which may be another environment's.
func (d *Docker) noSuchNetwork(ctx context.Context, t Target, name string) error {
	what, fix := t.Name, "Make it with docker network create "+name+", or leave it out"
	if t.Scoped {
		what, fix = t.Service, "Dockwell never makes a network it doesn't own. Make it with docker network create "+name+", or take it out of the service"
	}
	if _, err := d.Client.InspectNetwork(ctx, name); err == nil {
		return fmt.Errorf("the network %s isn't on this server, so %s can't join it. Docker takes %s for the start of another network's ID, and Dockwell joins a network by its name alone: give the network's name", name, what, name)
	}
	return fmt.Errorf("the network %s isn't on this server, so %s can't join it. %s", name, what, fix)
}

// takenName says that the container c on the network already answers to a name the
// container at t would, and what to do: which depends on what c is, and which name.
// Docker keeps a stopped container on its networks, to answer there again once it
// starts, so stopping it isn't enough.
func takenName(t Target, network, name string, c *docker.Container) error {
	other := strings.TrimPrefix(c.Name, "/")
	what := t.Name
	if t.Scoped {
		what = t.Service
	}
	project, service := c.Config.Labels[docker.LabelProject], c.Config.Labels[docker.LabelService]
	said := fmt.Sprintf("%s would answer to %s on the network %s, and the container %s there already does, so each could get the other's traffic", what, name, network, other)
	switch {
	case t.Scoped && service != "" && project == t.Project:
		// The server runs the old container until the change that takes the name from
		// it applies, so a move between two services, or to a service that renames one,
		// is two changes.
		return fmt.Errorf("%s. It is %s, of this environment, which keeps the name on the server until a change takes it away and applies, so a name can't move to %s in the same change. "+
			"Take the name from %s, or delete it, in a change of its own, apply that, then plan this again", said, service, what, service)
	case service != "" && (strings.HasPrefix(project, id.Environment+"_") || strings.HasPrefix(project, id.Server+"_")):
		return fmt.Errorf("%s. It is %s, which Dockwell runs elsewhere on this server. Rename one of the two, or take one of them off the network %s, then plan again", said, service, network)
	case strings.EqualFold(name, what):
		return fmt.Errorf("%s. Rename %s, or remove that container with docker rm %s if nothing needs it, then plan again. "+
			"Stopping it isn't enough: Docker keeps a stopped container on its networks, and it answers there again when it starts", said, what, other)
	}
	return fmt.Errorf("%s. Give %s another name in place of %s, in its aliases or its Compose file's container_name, or remove that container with docker rm %s if nothing needs it, then plan again. "+
		"Stopping it isn't enough: Docker keeps a stopped container on its networks, and it answers there again when it starts", said, what, name, other)
}

type dockerAttachmentKey struct{}

// WithDockerAttachment carries the re-inspected attachment to the rollout's Engine request.
func WithDockerAttachment(ctx context.Context, guard *v1.DockerNetworkAttachmentGuard) context.Context {
	return context.WithValue(ctx, dockerAttachmentKey{}, guard)
}

func dockerAttachment(ctx context.Context) *v1.DockerNetworkAttachmentGuard {
	guard, _ := ctx.Value(dockerAttachmentKey{}).(*v1.DockerNetworkAttachmentGuard)
	return guard
}
