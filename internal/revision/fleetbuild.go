// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/human"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/labels"
	addresses "github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/registry"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/fleetmesh"
	"github.com/dockwell/dockwell/internal/resource/host"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/scheduler"
	"github.com/dockwell/dockwell/internal/store"
)

type fleetImagesAgent interface {
	SupportsFleetImages() bool
	InspectFleetImage(context.Context, resource.Ref, string) (string, error)
	BuildImageInputs(context.Context, *resource.FleetBuild, *spec.Service) error
	PrepareFleetImage(context.Context, resource.FleetBuild, *spec.Service, map[string]string) (resource.FleetImage, error)
	PullFleetImage(context.Context, resource.FleetBuild, resource.FleetImage, string) error
	CloseFleetImage(context.Context, string) error
}

type fleetBuildProject struct {
	id   string
	spec *spec.Project
}

// BuildSettingError identifies the project setting that can unblock a plan.
type BuildSettingError struct {
	Project string
	Setting string
	error
}

func (e *BuildSettingError) Unwrap() error { return e.error }

func (p fleetBuildProject) refusal(setting string, err error) error {
	return &BuildSettingError{Project: p.id, Setting: setting, error: err}
}

func (e *Engine) fleetBuildInputs(ctx context.Context, items []item) ([]scheduler.Server, map[string]fleetBuildProject, *spec.FleetMesh, error) {
	var fleet []scheduler.Server
	projects := map[string]fleetBuildProject{}
	var mesh spec.FleetMesh
	err := e.db.View(ctx, func(tx *store.Tx) error {
		var err error
		if fleet, err = e.fleetOf(ctx, tx); err != nil {
			return err
		}
		org, err := tx.Organization(ctx)
		if err != nil {
			return err
		}
		row, err := tx.GetResource(ctx, string(fleetmesh.Kind), org.ID, fleetmesh.Name)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if len(row.Spec) != 0 {
			if err := proto.Unmarshal(row.Spec, &mesh); err != nil {
				return err
			}
		}
		for i := range items {
			it := &items[i]
			svc, _ := it.spec.(*spec.Service)
			scope := strings.Split(it.ref.Scope, "/")[0]
			if svc.GetBuild() == nil || len(it.servers) == 0 || projects[scope].spec != nil {
				continue
			}
			env, err := tx.GetResourceByID(ctx, scope)
			if errors.Is(err, store.ErrNotFound) {
				for j := range items {
					if items[j].id == scope && items[j].ref.Kind == "environment" {
						env.Scope = items[j].ref.Scope
						break
					}
				}
			} else if err != nil {
				return err
			}
			project := &spec.Project{}
			if env.Scope != "" {
				row, err := tx.GetResourceByID(ctx, env.Scope)
				if err != nil && !errors.Is(err, store.ErrNotFound) {
					return err
				}
				if err := proto.Unmarshal(row.Spec, project); err != nil {
					return err
				}
				for j := range items {
					if items[j].id == env.Scope {
						if p, ok := items[j].spec.(*spec.Project); ok {
							project = p
						}
					}
				}
			}
			projects[scope] = fleetBuildProject{id: env.Scope, spec: project}
		}
		return nil
	})
	return fleet, projects, &mesh, err
}

func wantsFleetBuild(items []item) bool {
	return slices.ContainsFunc(items, func(it item) bool {
		svc, _ := it.spec.(*spec.Service)
		return svc.GetBuild() != nil && len(it.servers) > 0
	})
}

// markDistributed records the delivery policy with the revision, so losing a
// local image cannot silently rebuild different bytes under the same tag.
func (e *Engine) markDistributed(ctx context.Context, items []item, change string) error {
	if !wantsFleetBuild(items) {
		return nil
	}
	fleet, projects, _, err := e.fleetBuildInputs(ctx, items)
	if err != nil {
		return err
	}
	for i := range items {
		it := &items[i]
		svc, _ := it.spec.(*spec.Service)
		if svc.GetBuild() == nil || it.reverses || it.observed || len(it.servers) == 0 {
			continue
		}
		was, _ := it.current.(*spec.Service)
		distributed := was.GetBuild().GetDistributed() || len(it.servers) > 1
		if newFleetImage(it, svc, change) {
			pick := svc.GetBuild().GetBuildServer()
			if pick.GetSelection() == nil {
				pick = projects[it.ref.Scope].spec.GetBuildServer()
			}
			distributed = len(it.servers) > 1 || len(fleet) > 1 && pick.GetSelection() != nil
		}
		svc.Build.Distributed = distributed
		it.encoded, err = resource.Encode(svc)
		if err != nil {
			return err
		}
	}
	return nil
}

func hasBuildData(svc *spec.Service) bool {
	return slices.ContainsFunc(svc.GetApp().GetMounts(), func(m *spec.Mount) bool {
		return m.GetVolume() != "" || m.GetHostPath() != ""
	})
}

func newFleetImage(it *item, svc *spec.Service, change string) bool {
	return svc.GetApp().GetImage() == docker.BuiltImage(it.id, svc.GetBuild().GetGit().GetCommit(), change)
}

func chooseBuilder(fleet []scheduler.Server, placement []string, setting *spec.BuildServer, whyUnavailable func(scheduler.Server) string) (scheduler.Server, string, error) {
	var matched []scheduler.Server
	var reason string
	switch {
	case setting.GetServer() != "":
		reason = "selected builder"
		for _, s := range fleet {
			// By its ID alone: a name a setting still holds from before ADR 0128 is no
			// server's, so a server that joins or is renamed with it never takes its builds.
			if s.ID == setting.GetServer() {
				matched = append(matched, s)
			}
		}
	case setting.GetSelector() != "":
		sel, err := labels.ParseSelector(setting.GetSelector())
		if err != nil {
			return scheduler.Server{}, "", fault.New(ErrInvalid, "the build server selector is invalid. Choose fleet labels: %w", err)
		}
		reason = "matches " + setting.GetSelector()
		for _, s := range fleet {
			if sel.Matches(s.Labels) {
				matched = append(matched, s)
			}
		}
	default:
		var skipped []string
		if len(placement) > 1 {
			for _, s := range fleet {
				if s.Labels["role"] != "builder" {
					continue
				}
				if why := whyUnavailable(s); why != "" {
					skipped = append(skipped, s.Name+" "+why)
				} else {
					matched = append(matched, s)
				}
			}
		}
		reason = "labelled role:builder"
		if len(matched) == 0 && len(placement) > 0 {
			reason = "first placed server"
			if len(skipped) > 0 {
				slices.Sort(skipped)
				reason += ". Labelled builders skipped: " + human.List(skipped)
			}
			for _, s := range fleet {
				if s.ID == placement[0] {
					matched = append(matched, s)
				}
			}
		}
	}
	if len(matched) == 0 {
		return scheduler.Server{}, "", fault.New(ErrInvalid, "no server matches the build server setting, so the app cannot build. Choose an enrolled server or a selector with matches")
	}
	slices.SortStableFunc(matched, func(a, b scheduler.Server) int {
		bad := func(s scheduler.Server) int {
			if s.Cordoned || !s.Connected {
				return 1
			}
			return 0
		}
		return cmp.Or(cmp.Compare(bad(a), bad(b)), cmp.Compare(b.FreeBytes, a.FreeBytes), cmp.Compare(a.Name, b.Name))
	})
	s := matched[0]
	switch {
	case s.Cordoned:
		return s, "", fault.New(ErrInvalid, "%s is cordoned, so it cannot build the app. Uncordon it or choose another builder", s.Name)
	case !s.Connected:
		return s, "", fault.New(ErrOffline, "%s is offline, so it cannot build the app. Reconnect it or choose another builder", s.Name)
	}
	if s.Known {
		reason += ", " + human.Size(int64(s.FreeBytes)) + " memory free" //nolint:gosec // host memory fits in int64
	}
	return s, reason, nil
}

func (e *Engine) fleetAgent(server, name string) (fleetImagesAgent, error) {
	a, connected := e.agents.Agent(server)
	if !connected || a == nil {
		return nil, fault.New(ErrOffline, "%s is offline, so image delivery cannot proceed. Reconnect it and try again", name)
	}
	f, ok := a.(fleetImagesAgent)
	if !ok || !f.SupportsFleetImages() {
		return nil, fault.New(ErrInvalid, "%s cannot distribute build images with its current agent. Update the agent and review the plan again", name)
	}
	return f, nil
}

func (e *Engine) fleetBuildPlans(ctx context.Context, items []item, change string, reverses bool) ([]resource.FleetBuild, error) {
	if !slices.ContainsFunc(items, func(it item) bool {
		svc, _ := it.spec.(*spec.Service)
		return svc.GetBuild().GetDistributed() && len(it.servers) > 0
	}) {
		return nil, nil
	}
	fleet, projects, mesh, err := e.fleetBuildInputs(ctx, items)
	if err != nil {
		return nil, err
	}
	byID := map[string]scheduler.Server{}
	for _, s := range fleet {
		_, s.Connected = e.agents.Agent(s.ID)
		byID[s.ID] = s
	}
	for i := range fleet {
		fleet[i].Connected = byID[fleet[i].ID].Connected
	}
	members := make(map[string]*spec.FleetMeshMember)
	for _, member := range mesh.GetMembers() {
		members[member.GetServerId()] = member
	}
	canTransfer := func(source, destination string) bool {
		a, b := members[source], members[destination]
		if mesh.GetReviewedPaths() {
			path := addresses.ReviewedPath(mesh, source, destination)
			return path != nil && (path.GetKind() != addresses.PathRelay ||
				e.meshPeerPath != nil && e.meshPeerPath(source, destination))
		}
		return addresses.CanPair(a, b) ||
			a != nil && b != nil && mesh.GetRelayServer() != "" && e.meshPeerPath != nil && e.meshPeerPath(source, destination)
	}
	var plans []resource.FleetBuild
	for i := range items {
		it := &items[i]
		svc, _ := it.spec.(*spec.Service)
		if !svc.GetBuild().GetDistributed() || len(it.servers) == 0 {
			continue
		}
		b := resource.FleetBuild{Ref: it.ref, Image: svc.GetApp().GetImage(), RequireStateless: len(it.servers) > 1}
		if b.RequireStateless && hasBuildData(svc) {
			return nil, fault.New(ErrInvalid, "%s mounts data from its server, so it cannot run several replicas. Keep one replica or remove the mount", it.ref.Name)
		}
		var source scheduler.Server
		project := projects[it.ref.Scope]
		reg := project.spec.GetBuildRegistry()
		repo, parseErr := registry.Parse(reg.GetRepository())
		hasRegistry := parseErr == nil && reg.GetLogin() != "" && repo.Name() == reg.GetRepository()
		if hasRegistry {
			repo.Tag = "dw-" + strings.ToLower(it.id) + "-" + strings.ToLower(strings.TrimPrefix(change, "chg_"))
		}
		matchesArchitecture := func(source, target scheduler.Server) bool {
			return source.Architecture == "" || target.Architecture == "" || source.Architecture == target.Architecture
		}
		var destinations []string
		was, _ := it.current.(*spec.Service)
		switch {
		case newFleetImage(it, svc, change):
			destinations = it.servers
			setting := svc.GetBuild().GetBuildServer()
			if setting.GetSelection() == nil {
				setting = project.spec.GetBuildServer()
			}
			if e.namesAsGiven && setting.GetServer() != "" {
				// As an engine before ADR 0128 matched a name, for tests of what it left.
				for _, s := range fleet {
					if s.Name == setting.GetServer() {
						setting = &spec.BuildServer{Selection: &spec.BuildServer_Server{Server: s.ID}}
					}
				}
			}
			source, b.Reason, err = chooseBuilder(fleet, it.servers, setting, func(s scheduler.Server) string {
				switch {
				case s.Cordoned:
					return "is cordoned"
				case !s.Connected:
					return "is offline"
				}
				agent, err := e.fleetAgent(s.ID, s.Name)
				if err != nil {
					return "cannot serve fleet builds with its current agent"
				}
				var unreachable string
				for _, target := range it.servers {
					if target == s.ID {
						continue
					}
					dest := byID[target]
					if s.Architecture == "" || dest.Architecture == "" {
						return "has no confirmed architecture match with " + dest.Name
					}
					if !matchesArchitecture(s, dest) {
						return "has a different architecture from " + dest.Name
					}
					if !canTransfer(s.ID, target) && unreachable == "" {
						unreachable = dest.Name
					}
				}
				if unreachable != "" {
					if !hasRegistry {
						return "has no image delivery path to " + unreachable
					}
					probe := resource.FleetBuild{Ref: b.Ref, RegistryReference: repo.String(), RegistryLogin: reg.GetLogin()}
					if err := agent.BuildImageInputs(ctx, &probe, nil); err != nil {
						return "cannot use the project's build registry to reach " + unreachable
					}
				}
				return ""
			})
			if err != nil {
				return nil, project.refusal("build_server", err)
			}
			b.Build = service.BuildPlan(svc)
		case reverses || it.rollback || was.GetApp().GetImage() != b.Image:
			source, destinations, err = e.retainedFleetBuild(ctx, it, &b, byID, matchesArchitecture, canTransfer)
			if err != nil {
				return nil, err
			}
			if len(destinations) == 0 {
				plans = append(plans, b)
				continue
			}
			b.Reason = "has the retained build"
		default:
			destinations = notIn(it.servers, it.placed)
			if len(destinations) == 0 {
				continue
			}
			reachesNew := func(source string) bool {
				return !slices.ContainsFunc(destinations, func(target string) bool {
					return !canTransfer(source, target)
				})
			}
			for _, server := range it.placed {
				if s := byID[server]; s.Connected && (source.ID == "" || reachesNew(s.ID) && !reachesNew(source.ID)) {
					source = s
				}
			}
			if source.ID == "" {
				return nil, fault.New(ErrOffline, "no server with %s's built image is connected, so the new replica cannot start. Reconnect a server that runs it", it.ref.Name)
			}
			b.Reason = "has the built image"
		}
		b.Server, b.Name = source.ID, source.Name
		useMesh := true
		for _, target := range destinations {
			if target == source.ID {
				continue
			}
			dest := byID[target]
			if !matchesArchitecture(source, dest) {
				return nil, project.refusal("build_server", fault.New(ErrInvalid, "%s builds for %s, so its image cannot run on %s (%s). Choose servers with the same architecture", source.Name, source.Architecture, dest.Name, dest.Architecture))
			}
			if _, err := e.fleetAgent(target, dest.Name); err != nil {
				return nil, err
			}
			useMesh = useMesh && canTransfer(source.ID, target)
			b.Targets = append(b.Targets, resource.FleetBuildTarget{Server: target, Name: dest.Name})
		}
		if len(b.Targets) > 0 && !useMesh {
			if !hasRegistry {
				return nil, project.refusal("build_registry", fault.New(ErrInvalid, "%s's build has no mesh path to every replica, so its image cannot reach them. Enable the mesh on these servers or configure a private build registry for the project", it.ref.Name))
			}
			b.RegistryReference, b.RegistryLogin = repo.String(), reg.GetLogin()
		}
		a, err := e.fleetAgent(b.Server, b.Name)
		if err != nil {
			return nil, err
		}
		if err := a.BuildImageInputs(ctx, &b, svc); err != nil {
			if b.RegistryReference != "" && errors.Is(err, resource.ErrBuildRegistryLogin) {
				return nil, project.refusal("build_registry", fault.New(ErrInvalid, "%w", err))
			}
			return nil, err
		}
		plans = append(plans, b)
	}
	return plans, nil
}

// retainedFleetBuild checks every destination before any rollback step can run.
func (e *Engine) retainedFleetBuild(ctx context.Context, it *item, b *resource.FleetBuild, byID map[string]scheduler.Server,
	matchesArchitecture func(scheduler.Server, scheduler.Server) bool, canTransfer func(string, string) bool,
) (scheduler.Server, []string, error) {
	history, deployed, err := e.retainedBuildHistory(ctx, it, b.Image)
	if err != nil {
		return scheduler.Server{}, nil, err
	}
	b.ImageID = deployed
	inspect := func(s scheduler.Server) (string, error) {
		a, err := e.fleetAgent(s.ID, s.Name)
		if err != nil {
			return "", err
		}
		return a.InspectFleetImage(ctx, b.Ref, b.Image)
	}
	var missing []string
	for _, target := range it.servers {
		dest := byID[target]
		got, err := inspect(dest)
		switch {
		case err != nil:
			return scheduler.Server{}, nil, fault.New(ErrCantUndo, "%s's retained image could not be checked on %s, so no replica can roll back yet. Reconnect %s and check Docker, then review the rollback again: %w",
				b.Ref.Name, dest.Name, dest.Name, err)
		case got == "":
			missing = append(missing, target)
		case b.ImageID != "" && b.ImageID != got:
			return scheduler.Server{}, nil, fault.New(ErrCantUndo, "%s has a different image under %s's saved build tag, so the replicas cannot roll back to one image. Choose another revision or deploy the app again",
				dest.Name, b.Ref.Name)
		default:
			b.ImageID = got
			b.Holders = append(b.Holders, resource.FleetBuildTarget{Server: target, Name: dest.Name})
		}
	}
	if len(missing) == 0 {
		return scheduler.Server{}, nil, nil
	}
	candidates := history
	for _, holder := range b.Holders {
		candidates = append(candidates, holder.Server)
	}
	candidates = append(candidates, it.placed...)
	seen := make(map[string]bool, len(candidates))
	var registrySource scheduler.Server
	for _, server := range candidates {
		s := byID[server]
		if seen[server] || !s.Connected || slices.Contains(missing, server) {
			continue
		}
		seen[server] = true
		if slices.ContainsFunc(missing, func(target string) bool { return !matchesArchitecture(s, byID[target]) }) {
			continue
		}
		if !slices.ContainsFunc(b.Holders, func(h resource.FleetBuildTarget) bool { return h.Server == server }) {
			got, err := inspect(s)
			if err != nil || got == "" || b.ImageID != "" && b.ImageID != got {
				continue
			}
			b.ImageID = got
		}
		if !slices.ContainsFunc(missing, func(target string) bool { return !canTransfer(server, target) }) {
			return s, missing, nil
		}
		if registrySource.ID == "" {
			registrySource = s
		}
	}
	if registrySource.ID != "" {
		return registrySource, missing, nil
	}
	return scheduler.Server{}, nil, fault.New(ErrCantUndo, "no reachable, compatible server has %s's retained build, so no replica can roll back to it. Reconnect a server that holds it, choose another revision or deploy the app again", b.Ref.Name)
}

// retainedBuildHistory finds the original builder and replicas from the tag
// and uses the recorded Docker image ID if that build ran a replica.
func (e *Engine) retainedBuildHistory(ctx context.Context, it *item, image string) (servers []string, imageID string, err error) {
	i := strings.LastIndexByte(image, '-')
	if i < 0 {
		return nil, "", nil
	}
	changeID := "chg_" + strings.ToUpper(image[i+1:])
	if _, err := id.Parse(id.Change, changeID); err != nil {
		return nil, "", nil //nolint:nilerr // Older tags can still be found by inspecting the replicas.
	}
	err = e.db.View(ctx, func(tx *store.Tx) error {
		builds, err := tx.ListBuilds(ctx, store.BuildFilter{ResourceID: it.id, ChangeIDs: []string{changeID}})
		if err != nil {
			return err
		}
		for i := range builds {
			build := &builds[i]
			if build.Image != image {
				continue
			}
			servers = append(servers, build.ServerID)
			deployments, err := tx.Deployments(ctx, it.id, int(build.Revision))
			if err != nil {
				return err
			}
			for j := range deployments {
				deployed := &deployments[j]
				servers = append(servers, deployed.Server)
				if imageID == "" && docker.IsImageID(deployed.LocalImageID) {
					imageID = deployed.LocalImageID
				}
			}
			break
		}
		return nil
	})
	return servers, imageID, err
}

func fleetBuildNotes(b resource.FleetBuild) []Note {
	if b.ImageID != "" && len(b.Targets) == 0 {
		return []Note{{Reason: "build_transfer", Ref: b.Ref, Message: "Verifies the retained build on every replica before rollback"}}
	}
	message := fmt.Sprintf("Copies the built image from %s (%s)", b.Name, b.Reason)
	if b.Build != nil {
		message = fmt.Sprintf("Builds %s at %s on %s (%s)", shownRepository(b.Build.URL), shortCommit(b.Build.Commit), b.Name, b.Reason)
	}
	notes := []Note{{Reason: "build_server", Ref: b.Ref, Message: message}}
	if len(b.Targets) > 0 {
		names := make([]string, 0, len(b.Targets))
		for _, target := range b.Targets {
			names = append(names, target.Name)
		}
		via := cmp.Or(b.RegistryReference, "the mesh")
		if b.RegistryReference != "" {
			via = docker.Repository(b.RegistryReference)
		}
		notes = append(notes, Note{Reason: "build_transfer", Ref: b.Ref, Message: fmt.Sprintf("Transfers the verified image to %s through %s before rollout", human.List(names), via)})
	}
	return notes
}

func buildFingerprint(b resource.FleetBuild) string {
	b.Name, b.Reason = "", ""
	b.Build = nil // immutable image and spec already identify the build
	b.Targets = slices.Clone(b.Targets)
	for i := range b.Targets {
		b.Targets[i].Name = ""
	}
	b.Holders = slices.Clone(b.Holders)
	for i := range b.Holders {
		b.Holders[i].Name = ""
	}
	out, _ := json.Marshal(b)
	return string(out)
}

func (e *Engine) prepareFleetBuild(ctx context.Context, b resource.FleetBuild, svc *spec.Service, expected string, say func(string, string, string)) error {
	for _, h := range b.Holders {
		a, err := e.fleetAgent(h.Server, h.Name)
		if err == nil {
			var got string
			got, err = a.InspectFleetImage(ctx, b.Ref, b.Image)
			if err == nil && got != b.ImageID {
				err = errors.New("the reviewed build is missing or changed")
			}
		}
		if err != nil {
			return fmt.Errorf("%s could not verify the retained build on %s, so the replicas cannot roll back. Review the rollback again: %w", b.Ref.Name, h.Name, err)
		}
	}
	if b.ImageID != "" && len(b.Targets) == 0 {
		return nil
	}
	builder, err := e.fleetAgent(b.Server, b.Name)
	if err != nil {
		return err
	}
	tickets := make(map[string]string)
	if b.RegistryReference == "" {
		for _, d := range b.Targets {
			var raw [32]byte
			if _, err := rand.Read(raw[:]); err != nil {
				return err
			}
			tickets[d.Server] = hex.EncodeToString(raw[:])
		}
	}
	if expected != "" {
		// A previous run recorded the artifact before sending it. Reopen the
		// same local tag and refuse missing or different bytes.
		b.Build = nil
	} else if b.Build != nil {
		if err := e.checkBuildCordon(ctx, b.Server, b.Name); err != nil {
			return err
		}
		resource.Progress(ctx, "Building on "+b.Name)
	}
	closePublication := func(publication string) {
		finish, done := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer done()
		if err := builder.CloseFleetImage(finish, publication); err != nil {
			e.logger.WarnContext(finish, "could not close the build image publication", "server", b.Name, "error", err)
		}
	}
	// Know the publication ID before calling the agent, so even a lost reply
	// after it started listening can be cleaned up.
	if len(tickets) > 0 {
		b.Publication = id.New(id.BuildPublication)
		defer closePublication(b.Publication)
	}
	image, err := builder.PrepareFleetImage(ctx, b, svc, tickets)
	if err != nil {
		return fmt.Errorf("%s could not prepare the build on %s: %w", b.Ref.Name, b.Name, err)
	}
	if image.Publication != "" && image.Publication != b.Publication {
		defer closePublication(image.Publication)
	}
	if !docker.IsImageID(image.Digest) {
		return errors.New("the builder did not report a verified image digest")
	}
	if expected != "" && expected != image.Digest {
		return errors.New("the builder's image digest changed, so the rollout cannot resume. Deploy the app again")
	}
	for _, d := range b.Targets {
		say(d.Server, "transferring", image.Digest)
		a, err := e.fleetAgent(d.Server, d.Name)
		if err == nil {
			pullCtx := resource.WithActivities(ctx, func(activity resource.Activity) {
				activity.Message = d.Name + ": " + activity.Message
				resource.Tell(ctx, activity)
			})
			err = a.PullFleetImage(pullCtx, b, image, tickets[d.Server])
		}
		if err != nil {
			say(d.Server, "failed", image.Digest)
			return fmt.Errorf("%s could not receive the build on %s: %w", b.Ref.Name, d.Name, err)
		}
		say(d.Server, "ready", image.Digest)
	}
	return nil
}

func (e *Engine) startFleetBuild(ctx context.Context, change string, it *item, plan resource.FleetBuild) error {
	if plan.Build == nil {
		return nil
	}
	return e.db.Update(ctx, func(tx *store.Tx) error {
		_, err := tx.BuildOf(ctx, change, it.id, plan.Server)
		if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		b := store.Build{
			ID: id.New(id.Build), ChangeID: change, ResourceID: it.id, EnvironmentID: it.ref.Scope, Service: it.ref.Name,
			ServerID: plan.Server, State: store.BuildQueued, URL: plan.Build.URL, Ref: plan.Build.Ref,
			Commit: plan.Build.Commit, Image: plan.Image, CreatedAt: e.now(), Revision: int64(it.rev),
		}
		return tx.CreateBuild(ctx, b)
	})
}

func (e *Engine) recordFleetTransfer(ctx context.Context, change, serviceID, server, state, digest string) {
	e.pmu.Lock()
	p := e.live[change]
	if p != nil {
		rows := p.FleetTransfers[serviceID]
		for i := range rows {
			if rows[i].Server == server {
				rows[i].State, rows[i].Digest = state, digest
			}
		}
	}
	e.pmu.Unlock()
	e.recordProgress(ctx, change)
}

func (e *Engine) checkBuildCordon(ctx context.Context, server, name string) error {
	return e.db.View(ctx, func(tx *store.Tx) error {
		row, err := tx.GetResource(ctx, string(host.Kind), server, host.Name)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		var state spec.ServerHost
		if err := proto.Unmarshal(row.Spec, &state); err != nil {
			return err
		}
		if state.GetCordoned() {
			return fault.New(ErrInvalid, "%s is cordoned, so it cannot build the app. Uncordon it or choose another builder", name)
		}
		return nil
	})
}
