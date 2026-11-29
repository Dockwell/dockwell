// SPDX-License-Identifier: AGPL-3.0-only

package agentapi

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/registry"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/resourcepb"
)

// SupportsFleetImages reports whether this agent can build or receive a fleet image.
func (s *Session) SupportsFleetImages() bool { return s.fleetImages }

// BuildImageInputs pins the login revisions needed by a reviewed build.
func (s *Session) BuildImageInputs(ctx context.Context, b *resource.FleetBuild, svc *spec.Service) error {
	if b.Build != nil {
		var err error
		b.BuildLogins, b.BuildLoginVersions, err = s.buildLoginNames(ctx, b.Ref, svc)
		if err != nil {
			return err
		}
	}
	if b.RegistryReference != "" {
		login, err := s.fleetRegistryLogin(ctx, *b)
		if err != nil {
			return err
		}
		b.RegistryVersion = login.Version
	}
	return nil
}

func (s *Session) fleetRegistryLogin(ctx context.Context, b resource.FleetBuild) (registry.Auth, error) {
	if b.RegistryReference == "" {
		return registry.Auth{}, nil
	}
	want := &spec.Service{Runs: &spec.Service_App{App: &spec.Container{Image: b.RegistryReference}}}
	a, ok, err := s.login(ctx, b.Ref, want, b.RegistryLogin)
	if err != nil {
		var refusal *connect.Error
		if errors.Is(err, ErrNoLogins) {
			return registry.Auth{}, resource.ErrBuildRegistryLogin
		}
		if errors.As(err, &refusal) {
			switch refusal.Meta().Get(authapi.ReasonKey) {
			case "registry_login_elsewhere", "registry_login_not_found":
				return registry.Auth{}, resource.ErrBuildRegistryLogin
			}
		}
		return registry.Auth{}, err
	}
	if !ok || b.RegistryVersion != "" && a.Version != b.RegistryVersion {
		return registry.Auth{}, resource.ErrBuildRegistryLogin
	}
	return a, nil
}

// PrepareFleetImage builds and publishes the image without creating a workload.
func (s *Session) PrepareFleetImage(ctx context.Context, b resource.FleetBuild, svc *spec.Service, peers map[string]string) (resource.FleetImage, error) {
	step := resource.Step{Ref: b.Ref, Decision: resource.Decision{Action: resource.ActionCreate, Build: b.Build, BuildLogins: b.BuildLogins, BuildLoginVersions: b.BuildLoginVersions}}
	deploy := resource.DeployOf(ctx)
	login, err := s.fleetRegistryLogin(ctx, b)
	if err != nil {
		return resource.FleetImage{}, err
	}
	var values map[string]string
	if b.Build != nil && len(svc.GetBuild().GetSecrets()) > 0 {
		s.agents.mu.Lock()
		keeper, ok := s.agents.values.(interface {
			FleetBuildValues(context.Context, string, string, resource.Ref, *spec.Service) (map[string]string, error)
		})
		s.agents.mu.Unlock()
		if !ok {
			return resource.FleetImage{}, errors.New("the control plane could not open the build's secrets. Check its secret store and try again")
		}
		values, err = keeper.FleetBuildValues(ctx, deploy.Change, s.server, b.Ref, svc)
		if err != nil {
			return resource.FleetImage{}, err
		}
		defer clear(values)
	}
	// Send only what RunBuild uses. Runtime bindings, mounts and credentials
	// belong to the replica servers.
	minimal := &spec.Service{Runs: &spec.Service_App{App: &spec.Container{Image: b.Image}}}
	if b.Build != nil {
		minimal.Build = svc.GetBuild()
		minimal.GetApp().Command, minimal.GetApp().Entrypoint = svc.GetApp().GetCommand(), svc.GetApp().GetEntrypoint()
	}
	dr, err := desiredProto(b.Ref, s.agents.kinds.OnServer(b.Ref.Kind, minimal))
	if err != nil {
		return resource.FleetImage{}, err
	}
	auths, err := s.buildAuths(ctx, step, svc)
	if err != nil {
		return resource.FleetImage{}, err
	}
	gitAuth, err := s.buildGitAuth(ctx, step, svc)
	if err != nil {
		return resource.FleetImage{}, err
	}
	pack, size, cleanup, err := s.buildGitPack(ctx, step, svc)
	if err != nil {
		return resource.FleetImage{}, err
	}
	if cleanup != nil {
		defer cleanup()
	}
	var transfer *transfer
	defer func() {
		if transfer != nil {
			s.agents.closeTransfer(transfer)
		}
	}()
	call := &agentv1.ApplyCall{
		Step: resourcepb.Step(step, ""), Desired: dr, Deploy: &agentv1.Deploy{ChangeId: deploy.Change, Revision: int64(deploy.Revision)},
		FleetImage: &agentv1.FleetImagePrepare{Build: b.Build != nil, Peers: peers, RegistryReference: b.RegistryReference, RequireStateless: b.RequireStateless, Publication: b.Publication, ExpectedImageId: b.ImageID},
	}
	prepare := func(on *Session) error {
		if !on.fleetImages {
			return ErrOlderAgent
		}
		if len(values) > 0 {
			call.Values, err = on.seal(b.Ref, values)
			if err != nil {
				return err
			}
		}
		if login.Registry != "" {
			call.FleetImage.RegistryAuth, err = on.sealLogin(b.Ref, login)
			if err != nil {
				return err
			}
		}
		if len(auths) > 0 {
			dr.BuildRegistryAuths, err = on.sealBuildLogins(b.Ref, auths)
			if err != nil {
				return err
			}
		}
		if gitAuth != "" {
			dr.BuildGitAuth, err = on.sealGitAuth(b.Ref, gitAuth)
			if err != nil {
				return err
			}
		}
		if pack != nil {
			if !on.handsGitBundle || !on.transfersFiles {
				return ErrOlderAgent
			}
			if transfer != nil {
				s.agents.closeTransfer(transfer)
			}
			transfer = on.openGitPackTransfer(pack, size, cleanup)
			dr.BuildGitBundleStream = transfer.token
		}
		return nil
	}
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_Apply{Apply: call}}, s.agents.applyTimeout+step.Budget()+registry.PushTimeout, prepare)
	if err != nil {
		return resource.FleetImage{}, err
	}
	f := r.GetApply().GetFleetImage()
	if f == nil {
		return resource.FleetImage{}, ErrOlderAgent
	}
	return resource.FleetImage{Digest: f.GetDigest(), Port: f.GetPort(), Publication: f.GetPublication()}, nil
}

// PullFleetImage asks one replica agent to verify and tag the published image.
func (s *Session) PullFleetImage(ctx context.Context, b resource.FleetBuild, image resource.FleetImage, ticket string) error {
	login, err := s.fleetRegistryLogin(ctx, b)
	if err != nil {
		return err
	}
	call := &agentv1.FleetImageCall{
		Resource: resourcepb.Ref(b.Ref), Image: b.Image, SourceServer: b.Server, Port: image.Port,
		Ticket: ticket, Digest: image.Digest, RegistryReference: b.RegistryReference, ExpectedImageId: b.ImageID,
	}
	prepare := func(on *Session) error {
		if !on.fleetImages {
			return ErrOlderAgent
		}
		if login.Registry != "" {
			var err error
			call.RegistryAuth, err = on.sealLogin(b.Ref, login)
			return err
		}
		return nil
	}
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_FleetImage{FleetImage: call}}, registry.PushTimeout, prepare)
	if err == nil && r.GetFleetImage().GetDigest() != image.Digest {
		return errors.New("the destination did not confirm the build digest")
	}
	return err
}

// CloseFleetImage removes the builder’s temporary mesh publication.
func (s *Session) CloseFleetImage(ctx context.Context, publication string) error {
	call := &agentv1.FleetImageCall{Close: publication}
	_, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_FleetImage{FleetImage: call}}, 5*time.Second, nil)
	return err
}

// InspectFleetImage reads the Docker image ID of a retained build tag.
func (s *Session) InspectFleetImage(ctx context.Context, ref resource.Ref, image string) (string, error) {
	call := &agentv1.FleetImageCall{Resource: resourcepb.Ref(ref), Image: image, Inspect: true}
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_FleetImage{FleetImage: call}}, 10*time.Second, nil)
	if err != nil {
		return "", err
	}
	if r.GetFleetImage() == nil {
		return "", ErrOlderAgent
	}
	return r.GetFleetImage().GetDigest(), nil
}
