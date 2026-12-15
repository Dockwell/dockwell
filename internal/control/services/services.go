// SPDX-License-Identifier: AGPL-3.0-only

// Package services serves dockwell.v1.ServiceService: what each service
// runs, where, and how its latest deploy went, and the plans that act on one
// service as a whole. See docs/adr/0026-the-app-screens.md.
package services

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/timestamppb"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/gen/dockwell/v1/dockwellv1connect"
	"github.com/dockwell/dockwell/internal/auth"
	"github.com/dockwell/dockwell/internal/changesummary"
	"github.com/dockwell/dockwell/internal/control/agentapi"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/changes"
	"github.com/dockwell/dockwell/internal/control/containers"
	"github.com/dockwell/dockwell/internal/control/paging"
	"github.com/dockwell/dockwell/internal/control/serviceupdates"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/human"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/binding"
	"github.com/dockwell/dockwell/internal/resource/container"
	"github.com/dockwell/dockwell/internal/resource/resourcepb"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/secrets"
	"github.com/dockwell/dockwell/internal/store"
)

// Page sizes.
const (
	DefaultPageSize         = 200
	MaxPageSize             = 1000
	DefaultRevisionPageSize = 20
	MaxRevisionPageSize     = 100
)

// Handler implements ServiceService.
type Handler struct {
	changes *changes.Handler
	engine  *revision.Engine
	db      *store.DB
	keeper  *secrets.Keeper
	logger  *slog.Logger
	// Sources reads what a build's branch names, for a deploy of a service that
	// builds from Git (ADR 0046).
	Sources  revision.Sources
	CIImages CIDigestReader
	// Builds says which build made each revision's image. Nil says none did.
	Builds BuildReader
	// Opener issues the addresses OpenService hands out. Nil opens no app.
	Opener Opener
	// Auth confirms an open with a passkey, and follows the session that asked.
	Auth *auth.Service
	// UpdateChecks says what's newer than what each service runs (ADR 0079). Nil
	// says nothing.
	UpdateChecks UpdateReader
	// Installs plans the upgrade of a catalog install, for an update of one of its
	// services. Nil updates every service as an image app.
	Installs Installs
	// Updates says what newer image each service has, for an update that names
	// none. Nil knows of none, so an update needs an image.
	Updates Updates
	// Agents reads a service's ports on its server (#791). Nil reads none.
	Agents *agentapi.Agents
	// GitHubPermissionsURL returns the GitHub permissions link for install admins
	// when a deploy status is blocked on missing Checks write permission.
	GitHubPermissionsURL func(ctx context.Context, serviceID, repoURL string) string

	// MeshName reads the private DNS name of a live service, when available.
	MeshName func(resource.Ref) (string, bool)

	portCallers portCallers
}

// UpdateReader says what's newer than what each service runs.
type UpdateReader interface {
	Describe(ctx context.Context, subjects []serviceupdates.Subject) (map[string]*dockwellv1.ServiceUpdate, error)
}

// BuildReader reads the builds that made a service's revisions' images.
type BuildReader interface {
	// Of are the builds of a service for each of changes, by change.
	Of(ctx context.Context, serviceID string, changes []string) (map[string]*dockwellv1.Build, error)
}

var _ dockwellv1connect.ServiceServiceHandler = (*Handler)(nil)

// New returns a handler that plans through ch and engine, and reads db, opening
// its sealed specs with keeper.
func New(ch *changes.Handler, engine *revision.Engine, db *store.DB, keeper *secrets.Keeper, logger *slog.Logger) *Handler {
	return &Handler{changes: ch, engine: engine, db: db, keeper: keeper, logger: logger}
}

func (h *Handler) internal(ctx context.Context, what string, err error) error {
	if errors.Is(err, context.Canceled) {
		return connect.NewError(connect.CodeCanceled, err)
	}
	h.logger.ErrorContext(ctx, "a service call failed", slog.String("doing", what), slog.String("error", err.Error()))
	return connect.NewError(connect.CodeInternal, errors.New("the control plane couldn't read its services; try again, and check its logs if it keeps failing"))
}

// ListServices returns a page of the services that exist now.
func (h *Handler) ListServices(ctx context.Context, req *connect.Request[dockwellv1.ListServicesRequest]) (*connect.Response[dockwellv1.ListServicesResponse], error) {
	m := req.Msg
	size, err := paging.Size(m.GetPageSize(), DefaultPageSize, MaxPageSize)
	if err != nil {
		return nil, err
	}
	after, _, err := paging.Read(m.GetPageToken(), "ListServices")
	if err != nil {
		return nil, err
	}
	in := ""
	if m.GetProject() != "" || m.GetEnvironment() != "" {
		_, env, err := h.changes.Environment(ctx, m.GetProject(), m.GetEnvironment())
		if err != nil {
			return nil, err
		}
		in = env.ID
	}
	res := &dockwellv1.ListServicesResponse{}
	var subjects []serviceupdates.Subject
	var needPermURL []changes.DeployStatusPermTarget
	err = h.db.View(ctx, func(tx *store.Tx) error {
		// One more than asked for says whether there is a next page.
		list, err := tx.PageResources(ctx, string(service.Kind), in, after.ID, size+1)
		if err != nil {
			return err
		}
		if len(list) > size {
			list = list[:size]
			res.NextPageToken = paging.Token(paging.Cursor{ID: list[size-1].ID})
		}
		ids := make([]string, len(list))
		changeIDs := make([]string, len(list))
		for i := range list {
			ids[i], changeIDs[i] = list[i].ID, list[i].ChangeID
		}
		deployments, err := tx.LatestDeployments(ctx, ids)
		if err != nil {
			return err
		}
		origins, err := tx.ChangeOrigins(ctx, changeIDs)
		if err != nil {
			return err
		}
		ciOrigins, err := tx.CIDeployOrigins(ctx, changeIDs)
		if err != nil {
			return err
		}
		var ciStatuses map[string]store.CIStatusEntry
		if len(ciOrigins) > 0 {
			ciStatuses, err = tx.CIStatusLatest(ctx, changeIDs)
			if err != nil {
				return err
			}
		}
		specs := make([]store.StoredSpec, len(list))
		for i := range list {
			specs[i] = store.StoredSpec{At: store.InRevision(list[i].ID, list[i].Kind, list[i].Revision), Spec: list[i].Spec}
		}
		decoded, unreadable, err := h.keeper.DecodeEach(ctx, tx, specs)
		if err != nil {
			return err
		}
		reaches := h.reaches(ctx, tx, list, decoded, unreadable)
		scopes := make([]string, 0, 1)
		for i := range list {
			if !slices.Contains(scopes, list[i].Scope) {
				scopes = append(scopes, list[i].Scope)
			}
		}
		routed, err := h.routedPorts(ctx, tx, scopes)
		if err != nil {
			return err
		}
		names := serverNames{tx: tx, known: map[string]string{}}
		subjects = make([]serviceupdates.Subject, 0, len(list))
		var toHydrate []changes.DeployStatusHydrateItem
		for i := range list {
			r := &list[i]
			info := &dockwellv1.ServiceInfo{
				Id:         r.ID,
				Resource:   resourcepb.Ref(resource.Ref{Kind: resource.Kind(r.Kind), Scope: r.Scope, Name: r.Name}),
				Revision:   int64(r.Revision),
				UpdateTime: timestamppb.New(r.UpdatedAt),
				ChangeId:   r.ChangeID,
			}
			// One row that can't be read costs that row, which says so, and not the list,
			// as every other app still has to be seen, and to be put right.
			if why := unreadable[i]; why != nil {
				h.logger.ErrorContext(ctx, "a service's spec can't be read", slog.String("service", r.ID), slog.String("error", why.Error()))
				info.SpecUnreadable = why.Error()
			} else {
				spec, err := asService(decoded[i])
				if err != nil {
					return err
				}
				info.Spec = Blanked(spec)
				if spec.GetApp() != nil && h.MeshName != nil {
					info.MeshName, info.MeshDnsNeedsRedeploy = h.MeshName(resource.Ref{Kind: service.Kind, Scope: r.Scope, Name: r.Name})
				}
				info.HostAccess = resourcepb.HostAccess(reaches[i])
				info.WebPort = WebPort(spec.GetApp(), routed[r.Scope][r.Name])
				// Read from the values as they are, so it goes once the password does
				// (ADR 0096). It says no more than that it is.
				info.GuessablePassword = container.GuessablePassword(spec.GetApp())
				info.Guessable = containers.GuessableProto(container.GuessableKind(spec.GetApp()))
				subject := serviceupdates.Subject{ID: r.ID, Environment: r.Scope, Spec: spec, Digests: map[string]string{}}
				for j := range deployments[r.ID] {
					if d := &deployments[r.ID][j]; d.State == store.DeploymentLive {
						subject.Digests[d.Server] = d.Digest
					}
				}
				subjects = append(subjects, subject)
			}
			var err error
			if info.Deployments, err = names.deployments(ctx, deployments[r.ID]); err != nil {
				return err
			}
			if origin := ciOrigins[r.ChangeID]; origin.Service == r.ID {
				var statusProto *dockwellv1.DeployStatus
				if st, ok := ciStatuses[r.ChangeID]; ok {
					entry := st
					statusProto = changes.CIDeployStatusProto(&entry)
					toHydrate = append(toHydrate, changes.DeployStatusHydrateItem{Entry: &entry, Status: statusProto})
				}
				for _, deployment := range info.Deployments {
					deployment.DeployOrigin = changes.CIDeployOriginProto(origin)
					deployment.DeployStatus = statusProto
				}
			}
			c := origins[r.ChangeID]
			info.ChangeState = changes.State(c.State)
			if revision.IsRollback(c) {
				info.RolledBackChangeId = c.Reverts
			}
			res.Services = append(res.Services, info)
		}
		needPermURL = changes.HydrateDeployStatusesInTx(ctx, tx, toHydrate)
		return nil
	})
	if err != nil {
		return nil, h.internal(ctx, "listing services", err)
	}
	if h.GitHubPermissionsURL != nil {
		for _, item := range needPermURL {
			item.Status.ActionUrl = h.GitHubPermissionsURL(ctx, item.ServiceID, item.Repository)
		}
	}
	// What's newer is a nicety of the list: one that can't be read leaves it out,
	// and the list stands.
	if h.UpdateChecks != nil && len(subjects) > 0 {
		updates, err := h.UpdateChecks.Describe(ctx, subjects)
		if err != nil && ctx.Err() == nil {
			h.logger.WarnContext(ctx, "can't say what's newer than what the services run", slog.String("error", err.Error()))
		}
		for _, info := range res.GetServices() {
			info.Update = updates[info.GetId()]
		}
	}
	return connect.NewResponse(res), nil
}

// EnvironmentID is the ID of the environment a request names, by name or ID,
// in its project.
func (h *Handler) EnvironmentID(ctx context.Context, project, environment string) (string, error) {
	_, env, err := h.changes.Environment(ctx, project, environment)
	return env.ID, err
}

// reaches says what each service of a page reaches, as the plan reads it,
// through the volumes it mounts too, so an editor never promises no passkey for
// a plan that asks for one. What it mounts that can't be read costs what that
// reaches, not the list: each then says what its own spec reaches, and the plan,
// which reads the rest, says it all.
func (h *Handler) reaches(ctx context.Context, tx *store.Tx, list []store.LiveResource, decoded []proto.Message, unreadable []error) [][]resource.Access {
	refs := make([]resource.Ref, 0, len(list))
	specs := make([]proto.Message, 0, len(list))
	at := make([]int, 0, len(list))
	for i := range list {
		if unreadable[i] != nil {
			continue
		}
		refs = append(refs, resource.Ref{Kind: resource.Kind(list[i].Kind), Scope: list[i].Scope, Name: list[i].Name})
		specs = append(specs, decoded[i])
		at = append(at, i)
	}
	out := make([][]resource.Access, len(list))
	got, err := h.engine.Reaches(ctx, tx, refs, specs)
	if err != nil {
		h.logger.ErrorContext(ctx, "can't read what services mount", slog.String("error", err.Error()))
	}
	for k, i := range at {
		if err != nil {
			out[i] = h.engine.Kinds().HostAccess(refs[k].Kind, specs[k])
		} else {
			out[i] = got[k]
		}
	}
	return out
}

// asService is a service's spec, read.
func asService(m proto.Message) (*resourcev1.Service, error) {
	s, ok := m.(*resourcev1.Service)
	if !ok {
		return nil, fmt.Errorf("a service's spec is a %T", m)
	}
	return s, nil
}

// ListServiceRevisions returns a page of a service's revisions, newest
// first.
func (h *Handler) ListServiceRevisions(ctx context.Context, req *connect.Request[dockwellv1.ListServiceRevisionsRequest]) (*connect.Response[dockwellv1.ListServiceRevisionsResponse], error) {
	m := req.Msg
	size, err := paging.Size(m.GetPageSize(), DefaultRevisionPageSize, MaxRevisionPageSize)
	if err != nil {
		return nil, err
	}
	after, _, err := paging.Read(m.GetPageToken(), "ListServiceRevisions")
	if err != nil {
		return nil, err
	}
	before := 0
	if after.ID != "" {
		if before, err = strconv.Atoi(after.ID); err != nil {
			return nil, authapi.Invalid(errors.New("page_token isn't one ListServiceRevisions gave. Pass next_page_token from the page before, or leave it out to start with the latest"))
		}
	}
	target, err := h.find(ctx, m.GetId(), m.GetProject(), m.GetEnvironment())
	if err != nil {
		return nil, err
	}
	records, err := h.engine.History(ctx, target.ID, before, size+1)
	if err != nil {
		return nil, h.changes.Error(ctx, err)
	}
	res := &dockwellv1.ListServiceRevisionsResponse{}
	if len(records) > size {
		records = records[:size]
		res.NextPageToken = paging.Token(paging.Cursor{ID: strconv.Itoa(records[size-1].Revision.Revision)})
	}
	made := make([]*revision.Record, len(records))
	for i := range records {
		made[i] = records[i].Record
	}
	protos, err := h.changes.Protos(ctx, made...)
	if err != nil {
		return nil, h.internal(ctx, "naming the actors of revisions", err)
	}
	var built map[string]*dockwellv1.Build
	if h.Builds != nil {
		ids := make([]string, 0, len(records))
		for i := range records {
			if records[i].Record != nil {
				ids = append(ids, records[i].Record.ID)
			}
		}
		if built, err = h.Builds.Of(ctx, target.ID, ids); err != nil {
			return nil, h.internal(ctx, "reading the builds of revisions", err)
		}
	}
	err = h.db.View(ctx, func(tx *store.Tx) error {
		names := serverNames{tx: tx, known: map[string]string{}}
		for i := range records {
			r := &records[i]
			rev := &dockwellv1.ServiceRevision{
				Number:     int64(r.Revision.Revision),
				CreateTime: timestamppb.New(r.CreatedAt),
				Deleted:    r.Spec == nil,
				Change:     protos[i],
				Changes:    resourcepb.Changes(r.Changes),

				MatchesLatest: r.MatchesLatest,
				RolledBackTo:  int64(r.RolledBackTo),
			}
			if r.Record != nil {
				rev.Build = built[r.Record.ID]
			}
			if r.Decoded != nil {
				spec, err := asService(r.Decoded)
				if err != nil {
					return err
				}
				rev.Image = spec.GetApp().GetImage()
				if git := spec.GetBuild().GetGit(); git != nil {
					rev.GitSource = git
				}
			}
			var err error
			if rev.Deployments, err = names.deployments(ctx, r.Deployments); err != nil {
				return err
			}
			if c := rev.Change; c != nil && r.Record != nil && r.Record.CIOrigin.Service == target.ID {
				for _, deployment := range rev.Deployments {
					deployment.DeployOrigin = c.DeployOrigin
					deployment.DeployStatus = c.DeployStatus
				}
			}
			if rev.ServersAdded, err = names.names(ctx, r.ServersAdded); err != nil {
				return err
			}
			if rev.ServersLeft, err = names.names(ctx, r.ServersLeft); err != nil {
				return err
			}
			res.Revisions = append(res.Revisions, rev)
		}
		return nil
	})
	if err != nil {
		return nil, h.internal(ctx, "reading revisions", err)
	}
	return connect.NewResponse(res), nil
}

// DeployService plans running another image.
func (h *Handler) DeployService(ctx context.Context, req *connect.Request[dockwellv1.DeployServiceRequest]) (*connect.Response[dockwellv1.DeployServiceResponse], error) {
	m := req.Msg
	origin, err := checkedDeployOrigin(m.GetDeployOrigin(), m.GetImage())
	if err != nil {
		return nil, authapi.Invalid(err)
	}
	var tokenID, allowedRepo string
	if p, ok := authapi.PrincipalFrom(ctx); ok && p.Token != nil && p.Token.DeployService != "" {
		if origin == nil {
			return nil, authapi.Invalid(errors.New("a deploy token requires the CI run's source"))
		}
		tokenID, allowedRepo = p.Token.ID, p.Token.DeployRepository
	}
	intent := &revision.Intent{
		Kind: revision.IntentDeploy, Image: m.GetImage(), DeployOrigin: origin,
		TokenID: tokenID, AllowedRepository: allowedRepo,
	}
	c, err := h.editService(ctx, m.GetId(), m.GetProject(), m.GetEnvironment(), intent, func(ctx context.Context, name string, svc *resourcev1.Service) (editing, error) {
		if svc.GetPreview() {
			return editing{}, authapi.ReasonError(connect.CodeFailedPrecondition, fmt.Errorf("%s runs in a preview environment, so direct deploys are refused. Redeploy or Close the preview instead", name), "preview_managed")
		}
		if b := svc.GetBuild(); b != nil {
			if origin != nil {
				return editing{}, authapi.Invalid(errors.New("this app builds from Git. Use an app that runs a prebuilt image for CI deploys"))
			}
			return h.deployBuild(ctx, name, svc, m, intent)
		}
		app := svc.GetApp()
		if app == nil {
			return editing{}, authapi.Invalid(fmt.Errorf("%s doesn't run an image, so it has nothing to change here", name))
		}
		if rt := svc.GetRuntime(); rt != nil {
			lang, _ := service.LanguageOf(rt.GetLanguage())
			return editing{}, authapi.Invalid(fmt.Errorf("%s runs from %s on %s %s, so it has no image of its own to deploy. Restart it to run what's in its folder now, or change its version with ChangeServiceRuntime", name, rt.GetFolder(), lang.Name, rt.GetVersion()))
		}
		if m.GetImage() == "" {
			return editing{}, authapi.Invalid(errors.New("the deploy names no image. Pass one in image, such as ghcr.io/acme/web:1.4.2"))
		}
		// A tag can move, so naming the one it has means "whatever that is now". Only
		// a digest can't, and the record can name one no server runs, which deploying
		// again puts right, so only what the servers say refuses it.
		running := app.GetImage()
		again := resource.BareImage(running) == m.GetImage() && resource.BareImage(m.GetImage()) == m.GetImage()
		// Off a pinned digest this replaces it whatever the pull finds, so it's a
		// deploy, not the pull that may find nothing.
		if again && running == m.GetImage() {
			intent.Kind = revision.IntentRepull
		}
		app.Image = m.GetImage()
		did := editing{
			summary:   m.GetSummary(),
			ifNothing: fault.New(revision.ErrInvalid, "%s already runs %s, which can't change, as a digest names one image. Name another image, such as a new tag", name, m.GetImage()),
			pull:      again,
			run:       true,
		}
		if did.summary == "" {
			did.summaryMessage = changesummary.New(changesummary.DeployApp, map[string]string{"artifact": m.GetImage(), "name": name})
			did.summary = changesummary.English(did.summaryMessage)
		}
		switch {
		case again && running == m.GetImage():
			did.note = revision.Note{Reason: "pulls_again", Message: fmt.Sprintf("Pulls %s again, and replaces %s only if that's a newer image", m.GetImage(), name)}
		case again:
			// The container names the digest, and Docker can't change that in place,
			// so this replaces it whatever the pull finds.
			did.note = revision.Note{Reason: "leaves_pin", Message: fmt.Sprintf("Pulls %s again, and replaces %s with what that names now, in place of the digest it's pinned to", m.GetImage(), name)}
		}
		return did, nil
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&dockwellv1.DeployServiceResponse{Change: c}), nil
}

// deployBuild is a deploy of a service that builds from Git: it builds the newest
// commit of its branch, with nothing else changed, whether or not that commit is
// new, as a build can come out differently (ADR 0046).
func (h *Handler) deployBuild(ctx context.Context, name string, svc *resourcev1.Service, m *dockwellv1.DeployServiceRequest, intent *revision.Intent) (editing, error) {
	g := svc.GetBuild().GetGit()
	if m.GetImage() != "" {
		return editing{}, authapi.Invalid(fmt.Errorf("%s builds its image from %s, so a deploy builds the newest commit of %s rather than run an image. Leave out the image, or remove its build to run %s instead",
			name, shownRepo(g.GetUrl()), cmp.Or(g.GetRef(), "its default branch"), m.GetImage()))
	}
	if h.Sources == nil {
		return editing{}, h.internal(ctx, "deploying a build", errors.New("this control plane can't read what a branch names"))
	}
	commit, branch, err := h.Sources.Resolve(revision.WithGitLogin(ctx, svc.GetBuild().GetGitLogin()), g.GetUrl(), g.GetRef())
	if err != nil {
		return editing{}, authapi.Invalid(err)
	}
	g.Commit = commit
	if branch != "" {
		// The branch or tag by its full name, which the build fetches as it is.
		g.Ref = branch
	}
	svc.GetApp().Image = ""
	intent.Image, intent.Commit, intent.Ref = "", commit, branch
	did := editing{summary: m.GetSummary(), run: true}
	if did.summary == "" {
		did.summaryMessage = changesummary.New(changesummary.DeployApp, map[string]string{"artifact": shortCommit(commit), "name": name})
		did.summary = changesummary.English(did.summaryMessage)
	}
	return did, nil
}

// shownRepo is a repository's URL as a person reads it.
func shownRepo(url string) string {
	s := strings.TrimPrefix(strings.TrimPrefix(url, "https://"), "http://")
	if rest, ok := strings.CutPrefix(s, "ssh://"); ok {
		if _, after, hasUser := strings.Cut(rest, "@"); hasUser {
			s = after
		} else {
			s = rest
		}
	}
	return strings.TrimSuffix(s, ".git")
}

// shortCommit is a commit's first 7 digits, as people read one.
func shortCommit(c string) string {
	if len(c) > 7 {
		return c[:7]
	}
	return c
}

// ChangeServiceRuntime plans running an app from a folder on another version of
// its language, or on the newest build of its own (ADR 0058).
func (h *Handler) ChangeServiceRuntime(ctx context.Context, req *connect.Request[dockwellv1.ChangeServiceRuntimeRequest]) (*connect.Response[dockwellv1.ChangeServiceRuntimeResponse], error) {
	m := req.Msg
	intent := &revision.Intent{Kind: revision.IntentDeploy}
	c, err := h.editService(ctx, m.GetId(), m.GetProject(), m.GetEnvironment(), intent, func(_ context.Context, name string, svc *resourcev1.Service) (editing, error) {
		rt := svc.GetRuntime()
		if rt == nil {
			return editing{}, authapi.Invalid(fmt.Errorf("%s runs an image, not an app from a folder, so it has no runtime to change. Deploy another image instead", name))
		}
		lang, _ := service.LanguageOf(rt.GetLanguage())
		from := rt.GetVersion()
		version := cmp.Or(m.GetVersion(), from)
		r, ok := service.RuntimeOf(rt.GetLanguage(), version)
		if !ok {
			return editing{}, authapi.Invalid(fmt.Errorf("an app from a folder runs %s %s, not %s. Choose one of those", lang.Name, service.Offered(rt.GetLanguage()), version))
		}
		rt.Version = r.Version
		intent.Image = r.Image
		// The newest build of the version: an app keeps the one it has otherwise.
		if app := svc.GetApp(); app != nil {
			app.Image = ""
		}
		did := editing{run: true}
		if r.Version == from {
			did.summary = cmp.Or(m.GetSummary(), fmt.Sprintf("Update %s to %s %s", name, lang.Name, r.Release))
			did.ifNothing = fault.New(revision.ErrInvalid, "%s already runs %s %s, the newest build of %s that Dockwell offers. Choose another version to change it", name, lang.Name, r.Release, r.Version)
		} else {
			did.summary = cmp.Or(m.GetSummary(), fmt.Sprintf("Run %s on %s %s, from %s", name, lang.Name, r.Version, from))
		}
		return did, nil
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&dockwellv1.ChangeServiceRuntimeResponse{Change: c}), nil
}

// AddServicePort plans publishing one more port.
func (h *Handler) AddServicePort(ctx context.Context, req *connect.Request[dockwellv1.AddServicePortRequest]) (*connect.Response[dockwellv1.AddServicePortResponse], error) {
	m := req.Msg
	if m.GetHostPort() == 0 || m.GetContainerPort() == 0 {
		return nil, authapi.Invalid(errors.New("the port needs a number on the server and one in the app. Pass host_port and container_port, such as 8080 and 80"))
	}
	protocol := m.GetProtocol()
	if protocol == resourcev1.Protocol_PROTOCOL_UNSPECIFIED {
		protocol = resourcev1.Protocol_PROTOCOL_TCP
	}
	intent := &revision.Intent{Kind: revision.IntentPublishPort, Port: int(m.GetHostPort())}
	c, err := h.edit(ctx, m.GetId(), m.GetProject(), m.GetEnvironment(), intent, func(name string, app *resourcev1.Container) (editing, error) {
		for _, p := range app.GetPorts() {
			if p.GetHostPort() == m.GetHostPort() && p.GetProtocol() == protocol && p.GetHostIp() == m.GetHostIp() {
				return editing{}, authapi.Invalid(fmt.Errorf("%s already publishes port %d. Choose another port on the server", name, m.GetHostPort()))
			}
		}
		app.Ports = append(app.Ports, &resourcev1.PortMapping{
			HostPort: m.GetHostPort(), ContainerPort: m.GetContainerPort(), Protocol: protocol, HostIp: m.GetHostIp(),
		})
		return editing{summary: cmp.Or(m.GetSummary(), fmt.Sprintf("Publish port %d on %s", m.GetHostPort(), name))}, nil
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&dockwellv1.AddServicePortResponse{Change: c}), nil
}

// editing says what an edit of a service is for, and what to say if its plan
// would do nothing.
type editing struct {
	summary        string
	summaryMessage *dockwellv1.ChangeSummary
	ifNothing      error
	pull           bool
	run            bool
	note           revision.Note
}

// edit plans a change to one service's container, read as it stands on the
// control plane and proposed as any edit, with the rest of its spec as it is.
// So anyone may make it without being able to read a secret back, and what
// the spec holds that no response carries survives. It says what the change is
// for, and refuses what it can't do. A change that lands after the read makes
// it stale, as proposing what was read would quietly undo that change. intent is
// what the plan says it comes to.
func (h *Handler) edit(ctx context.Context, named, project, environment string, intent *revision.Intent, change func(name string, app *resourcev1.Container) (editing, error)) (*dockwellv1.Change, error) {
	return h.editService(ctx, named, project, environment, intent, func(_ context.Context, name string, svc *resourcev1.Service) (editing, error) {
		app := svc.GetApp()
		if app == nil {
			return editing{}, authapi.Invalid(fmt.Errorf("%s doesn't run an image, so it has nothing to change here", name))
		}
		return change(name, app)
	})
}

// editService is edit with the whole service to change, as it is on the record.
func (h *Handler) editService(ctx context.Context, named, project, environment string, intent *revision.Intent, change func(ctx context.Context, name string, svc *resourcev1.Service) (editing, error)) (*dockwellv1.Change, error) {
	r, err := h.find(ctx, named, project, environment)
	if err != nil {
		return nil, err
	}
	if p, ok := authapi.PrincipalFrom(ctx); ok && p.Token != nil && p.Token.DeployService != "" &&
		(r.ID != p.Token.DeployService || r.Scope != p.Token.DeployEnvironment) {
		return nil, authapi.ReasonError(connect.CodeNotFound, errors.New("this app isn't available to this deploy token"), "not_found")
	}

	var spec *resourcev1.Service
	err = h.db.View(ctx, func(tx *store.Tx) error {
		m, err := h.keeper.Decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
		if err != nil {
			return err
		}
		spec, err = asService(m)
		return err
	})
	if err != nil {
		return nil, h.internal(ctx, "reading a service", err)
	}
	was := spec.GetApp().GetImage()
	did, err := change(revision.WithGitScope(ctx, r.Scope), r.Name, spec)
	if err != nil {
		return nil, err
	}
	ref := resource.Ref{Kind: resource.Kind(r.Kind), Scope: r.Scope, Name: r.Name}
	if origin := intent.DeployOrigin; origin != nil {
		change, err := h.pinCIDeploy(ctx, r, ref, spec, origin)
		if err != nil || change != nil {
			return change, err
		}
		// Even when this digest is already in the spec, ask the server to
		// check it and start the container if needed.
		did.pull = was == spec.GetApp().GetImage()
		did.ifNothing = nil
		did.note = revision.Note{}
		intent.Kind = revision.IntentDeploy
	}

	var notes []revision.Note
	if did.note.Reason != "" {
		did.note.Ref = ref
		notes = []revision.Note{did.note}
	}
	intent.Resource = r.ID
	c, err := h.changes.Propose(ctx, did.summary, []*dockwellv1.Edit{{
		Resource: resourcepb.Ref(ref),
		Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Service{Service: spec}},
	}}, nil, changes.Also{SummaryMessage: did.summaryMessage, Base: r.Revision, IfNothing: did.ifNothing, Pull: did.pull, Run: did.run, Notes: notes, Intent: intent})
	if err != nil && intent.DeployOrigin != nil {
		// A concurrent caller can finish applying before this caller plans.
		if existing, readErr := h.existingCIDeploy(ctx, r.ID, intent.DeployOrigin); readErr == nil && existing != nil {
			return existing, nil
		}
	}
	return c, err
}

// RollBackService plans going back to an earlier revision.
func (h *Handler) RollBackService(ctx context.Context, req *connect.Request[dockwellv1.RollBackServiceRequest]) (*connect.Response[dockwellv1.RollBackServiceResponse], error) {
	m := req.Msg
	if m.GetRevision() <= 0 {
		return nil, authapi.Invalid(errors.New("the rollback names no revision. Pass the number of the revision to go back to, which ListServiceRevisions lists"))
	}
	target, err := h.find(ctx, m.GetId(), m.GetProject(), m.GetEnvironment())
	if err != nil {
		return nil, err
	}
	c, err := h.changes.Planned(ctx, func(who revision.By) (*revision.Plan, error) {
		return h.engine.RollBackTo(ctx, target.ID, int(m.GetRevision()), func(latest store.Resource, spec proto.Message) (string, []revision.Note) {
			summary := cmp.Or(m.GetSummary(), fmt.Sprintf("Roll back %s to r%d", latest.Name, m.GetRevision()))
			return summary, latestValues(latest, spec)
		}, who)
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&dockwellv1.RollBackServiceResponse{Change: c}), nil
}

// latestValues is what a plan says of a rollback of a service that uses variables
// or secrets: it puts back which ones it uses, and each is at its latest value, as
// every change pins them (ADR 0026).
func latestValues(latest store.Resource, spec proto.Message) []revision.Note {
	s, ok := spec.(*resourcev1.Service)
	if !ok {
		return nil
	}
	var names []string
	for _, u := range binding.Uses(s) {
		names = append(names, u.As)
	}
	if len(names) == 0 {
		return nil
	}
	return []revision.Note{{
		Reason: "values_latest",
		Message: fmt.Sprintf("%s runs with the latest value of %s. A rollback puts back which variables and secrets it uses, not what they held then. To go back on a value, change it in Variables and secrets",
			latest.Name, human.List(names)),
		Ref:   resource.Ref{Kind: service.Kind, Scope: latest.Scope, Name: latest.Name},
		Names: names,
	}}
}

// Find finds a service by its ID, or by its name, with its project and environment
// where those are needed to say which, as each of this handler's methods does.
func (h *Handler) Find(ctx context.Context, named, project, environment string) (store.Resource, error) {
	return h.find(ctx, named, project, environment)
}

// BuildOf finds a service by ID or by name, as Find does, and gives its build
// settings as it is set, its name, and the servers it runs on, by ID. A service
// that runs an image has no build.
func (h *Handler) BuildOf(ctx context.Context, named, project, environment string) (*resourcev1.ImageBuild, string, []string, error) {
	svc, name, servers, err := h.ServiceOf(ctx, named, project, environment)
	return svc.GetBuild(), name, servers, err
}

// ServiceOf finds a service by ID or by name, as Find does, and gives its spec as
// it is set, its name, and the servers it runs on, by ID.
func (h *Handler) ServiceOf(ctx context.Context, named, project, environment string) (*resourcev1.Service, string, []string, error) {
	r, err := h.find(ctx, named, project, environment)
	if err != nil {
		return nil, "", nil, err
	}
	var svc *resourcev1.Service
	var servers []string
	err = h.db.View(ctx, func(tx *store.Tx) error {
		decoded, unreadable, err := h.keeper.DecodeEach(ctx, tx, []store.StoredSpec{{At: store.InRevision(r.ID, r.Kind, r.Revision), Spec: r.Spec}})
		if err != nil {
			return err
		}
		if len(unreadable) > 0 && unreadable[0] != nil {
			return unreadable[0]
		}
		if svc, err = asService(decoded[0]); err != nil {
			return err
		}
		servers, err = tx.Placement(ctx, r.ID, r.Revision)
		return err
	})
	if err != nil {
		return nil, "", nil, err
	}
	return svc, r.Name, servers, nil
}

// find reads the service a request names, by ID or by name. A name may need
// its project or environment to say which, as two Compose files can each have
// a service called db.
func (h *Handler) find(ctx context.Context, named, project, environment string) (store.Resource, error) {
	var out store.Resource
	err := h.db.View(ctx, func(tx *store.Tx) error {
		if named == "" {
			return authapi.Invalid(errors.New("the request names no service. Pass its ID, or its name"))
		}
		if strings.HasPrefix(named, id.Service+"_") {
			r, err := tx.GetResourceByID(ctx, named)
			if err != nil {
				return err
			}
			if r.Kind != string(service.Kind) || r.Spec == nil {
				return store.ErrNotFound
			}
			out = r
			return nil
		}
		tree, err := scope.Load(ctx, tx)
		if err != nil {
			return err
		}
		var found []store.Resource
		var where []string
		for _, p := range tree.Projects {
			if project != "" && project != p.ID && project != p.Name {
				continue
			}
			for _, e := range p.Environments {
				if environment != "" && environment != e.ID && environment != e.Name {
					continue
				}
				r, err := tx.GetResource(ctx, string(service.Kind), e.ID, named)
				if errors.Is(err, store.ErrNotFound) || err == nil && r.Spec == nil {
					continue
				}
				if err != nil {
					return err
				}
				found = append(found, r)
				where = append(where, placeName(tree, p, e))
			}
		}
		switch len(found) {
		case 0:
			return store.ErrNotFound
		case 1:
			out = found[0]
			return nil
		}
		return authapi.ReasonError(connect.CodeInvalidArgument,
			fmt.Errorf("more than one service is named %s: in %s. Pass project or environment to say which, or use its ID", named, human.List(where)), "invalid")
	})
	if err != nil {
		return store.Resource{}, h.readError(ctx, named, err)
	}
	return out, nil
}

// placeName says where a service lives: its project, and its environment once
// its project has more than one to choose from.
func placeName(tree scope.Tree, p scope.Project, e scope.Environment) string {
	if tree.Shown(p.ID).Environment {
		return p.Name + "/" + e.Name
	}
	return p.Name
}

// readError says a service wasn't found, or passes on what the caller is
// told already.
func (h *Handler) readError(ctx context.Context, named string, err error) error {
	var said *connect.Error
	switch {
	case errors.As(err, &said):
		return said
	case errors.Is(err, store.ErrNotFound):
		return authapi.ReasonError(connect.CodeNotFound, fmt.Errorf("there's no service %s. It may have been removed, or go by another name; check the list of services", named), "not_found")
	}
	return h.internal(ctx, "reading a service", err)
}

// serverNames names servers, removed ones included, reading each once.
type serverNames struct {
	tx    *store.Tx
	known map[string]string
}

func (n *serverNames) name(ctx context.Context, server string) (string, error) {
	if name, ok := n.known[server]; ok {
		return name, nil
	}
	s, err := n.tx.GetServer(ctx, server)
	switch {
	case errors.Is(err, store.ErrNotFound):
		n.known[server] = server
		return server, nil
	case err != nil:
		return "", err
	}
	n.known[server] = s.Name
	return s.Name, nil
}

func (n *serverNames) names(ctx context.Context, servers []string) ([]string, error) {
	out := make([]string, len(servers))
	for i, s := range servers {
		name, err := n.name(ctx, s)
		if err != nil {
			return nil, err
		}
		out[i] = name
	}
	return out, nil
}

var deploymentStates = map[string]dockwellv1.DeploymentState{
	store.DeploymentPending:    dockwellv1.DeploymentState_DEPLOYMENT_STATE_PENDING,
	store.DeploymentLive:       dockwellv1.DeploymentState_DEPLOYMENT_STATE_LIVE,
	store.DeploymentFailed:     dockwellv1.DeploymentState_DEPLOYMENT_STATE_FAILED,
	store.DeploymentSuperseded: dockwellv1.DeploymentState_DEPLOYMENT_STATE_SUPERSEDED,
}

func (n *serverNames) deployments(ctx context.Context, list []store.Deployment) ([]*dockwellv1.ServiceDeployment, error) {
	out := make([]*dockwellv1.ServiceDeployment, len(list))
	for i := range list {
		d := &list[i]
		name, err := n.name(ctx, d.Server)
		if err != nil {
			return nil, err
		}
		out[i] = &dockwellv1.ServiceDeployment{
			ServerId: d.Server, ServerName: name, State: deploymentStates[d.State], Error: d.Error,
			UpdateTime: timestamppb.New(d.UpdatedAt), Digest: d.Digest,
		}
	}
	return out, nil
}

// Blanked is a copy of a service's spec with each sensitive value blanked. A
// sensitive map keeps its keys, so an environment variable shows by name. The
// app's own values its shown_env names hold no secret, so they show as they are
// (ADR 0081).
func Blanked(spec *resourcev1.Service) *resourcev1.Service {
	out := proto.CloneOf(spec)
	blank(out.ProtoReflect())
	if app := out.GetApp(); app != nil {
		for _, name := range spec.GetShownEnv() {
			if v, ok := spec.GetApp().GetEnv()[name]; ok {
				app.Env[name] = v
			}
		}
	}
	return out
}

func blank(m protoreflect.Message) {
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case resource.IsSensitive(fd) && fd.IsMap():
			blankValues(fd, v.Map())
		case resource.IsSensitive(fd):
			m.Clear(fd)
		case fd.IsMap():
			if fd.MapValue().Message() != nil {
				v.Map().Range(func(_ protoreflect.MapKey, e protoreflect.Value) bool {
					blank(e.Message())
					return true
				})
			}
		case fd.IsList():
			if fd.Message() != nil {
				for i := range v.List().Len() {
					blank(v.List().Get(i).Message())
				}
			}
		case fd.Message() != nil:
			blank(v.Message())
		}
		return true
	})
}

// blankValues keeps a map's keys and blanks its values.
func blankValues(fd protoreflect.FieldDescriptor, values protoreflect.Map) {
	var keys []protoreflect.MapKey
	values.Range(func(k protoreflect.MapKey, _ protoreflect.Value) bool {
		keys = append(keys, k)
		return true
	})
	for _, k := range keys {
		if fd.MapValue().Message() != nil {
			values.Set(k, values.NewValue())
			continue
		}
		values.Set(k, fd.MapValue().Default())
	}
}
