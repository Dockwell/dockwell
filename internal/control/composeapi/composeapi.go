// SPDX-License-Identifier: AGPL-3.0-only

// Package composeapi serves dockwell.v1.ComposeService: a Compose file
// planned into a project of its own as a change, and an environment, or one
// service, exported as a Compose file. See
// docs/adr/0021-the-docker-driver.md and docs/adr/0026-the-app-screens.md.
package composeapi

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/gen/dockwell/v1/dockwellv1connect"
	"github.com/dockwell/dockwell/internal/catalog"
	"github.com/dockwell/dockwell/internal/changesummary"
	"github.com/dockwell/dockwell/internal/compose"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/changes"
	"github.com/dockwell/dockwell/internal/control/containers"
	places "github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/control/services"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/human"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/appowner"
	"github.com/dockwell/dockwell/internal/resource/backuppolicy"
	"github.com/dockwell/dockwell/internal/resource/binding"
	"github.com/dockwell/dockwell/internal/resource/connection"
	"github.com/dockwell/dockwell/internal/resource/container"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/resource/link"
	"github.com/dockwell/dockwell/internal/resource/network"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/resource/variable"
	"github.com/dockwell/dockwell/internal/resource/volume"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/secrets"
	"github.com/dockwell/dockwell/internal/store"
)

// Handler implements ComposeService.
type Handler struct {
	changes    *changes.Handler
	containers *containers.Handler
	engine     *revision.Engine
	db         *store.DB
	keeper     *secrets.Keeper
	logger     *slog.Logger
	gitClient  *http.Client
}

var _ dockwellv1connect.ComposeServiceHandler = (*Handler)(nil)

// New returns a handler that plans through ch and engine, and reads specs from
// db, opening the sealed ones with keeper.
func New(ch *changes.Handler, ct *containers.Handler, engine *revision.Engine, db *store.DB, keeper *secrets.Keeper, logger *slog.Logger, gitClient *http.Client) *Handler {
	return &Handler{changes: ch, containers: ct, engine: engine, db: db, keeper: keeper, logger: logger, gitClient: gitClient}
}

func invalid(err error) error {
	return authapi.ReasonError(connect.CodeInvalidArgument, errors.New(compose.Message(err)), "invalid")
}

// ImportCompose plans a Compose file into a project of its own.
func (h *Handler) ImportCompose(ctx context.Context, req *connect.Request[dockwellv1.ImportComposeRequest]) (*connect.Response[dockwellv1.ImportComposeResponse], error) {
	m := req.Msg
	if strings.TrimSpace(m.GetCompose()) == "" {
		return nil, invalid(errors.New("the request has no Compose file. Pass one in compose, such as --compose @compose.yaml"))
	}
	stack, err := h.read(ctx, compose.Input{File: []byte(m.GetCompose()), Variables: m.GetVariables(), Env: m.GetEnv(), Directory: m.GetDirectory()})
	if err != nil {
		return nil, err
	}
	place, err := h.destination(ctx, m.GetProject(), m.GetEnvironment(), stack.Name)
	if err != nil {
		return nil, err
	}
	c, err := h.plan(ctx, m, stack, place, planning{skipBackup: m.GetSkipBackup()})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&dockwellv1.ImportComposeResponse{Change: c, ExposedVariables: exposedProtos(stack.Exposed), MoreExposed: stack.ExposedMore}), nil
}

// read reads a file, with the API's errors for what's wrong with it.
func (h *Handler) read(ctx context.Context, in compose.Input) (*compose.Stack, error) {
	stack, err := compose.Read(ctx, in)
	switch {
	case errors.Is(err, compose.ErrInvalid):
		return nil, invalid(err)
	case errors.Is(err, compose.ErrBusy):
		return nil, connect.NewError(connect.CodeResourceExhausted, err)
	}
	return stack, err
}

// Install is a catalog entry to plan: a Compose file, with what an import has no
// way to say.
type Install struct {
	Project        string
	Summary        string
	SummaryMessage *dockwellv1.ChangeSummary
	Name           string // how the project shows, such as "PostgreSQL"
	File           []byte
	// Variables are values for what the file uses, secrets among them.
	Variables map[string]string
	// Secrets are those to keep as the environment's secrets, by name.
	Secrets map[string]string
	// Stands is what stands for each secret among Variables, by its name, which a
	// service whose environment takes one whole uses by reference in its place.
	Stands  map[string]string
	Pin     *resourcev1.CatalogPin
	Servers []string
	// Placed are services that run on some of Servers alone, by their name in the
	// file, each with its servers: a database an install makes beside an app placed
	// on several (ADR 0134). The volumes only they mount, their backup schedules and
	// their database users go with them.
	Placed map[string][]string
	// FirstSteps is what a person needs to know, which the plan says before they
	// apply it.
	FirstSteps string
	// Limits are what a person set for a service, by its name in the file, in place
	// of what the file gives it.
	Limits map[string]Limits
	// Notes are what else the plan says, such as the digest each image is pinned
	// to. A note's ref names the project when it names nothing.
	Notes []revision.Note
	// Needs are what its needs set, and how each is met.
	Needs Needs
	// Reaches are connections a need is met by that don't reach the project the
	// install makes, by name, as one an admin added from the install sheet: the plan
	// gives each that project in the same change, which it shows (ADR 0099).
	Reaches []string
	// Public are the ports each service makes public on purpose, by its name in the
	// file, as the catalog entry declares them and as a person approves them in the
	// plan: "80", or "443/udp" (ADR 0101).
	Public map[string][]string
	// Architectures are the CPU architectures the entry runs on, which each of its
	// services takes, so a plan places it only on a server of one (ADR 0102). Empty
	// runs anywhere.
	Architectures []string
	// IDs are what services the install makes are called, by name, where the
	// install chose one up front, as for the panel's Open address its address
	// variables name (ADR 0103).
	IDs map[string]string
	// Address is what each variable that follows the app's address takes (ADR 0103).
	Address map[string]map[string]string
	// Env sets values in a service's own environment, by its name in the file, then
	// the variable's: what an install writes beyond the file, such as the value that
	// closes its sign-ups (ADR 0105).
	Env map[string]map[string]string
	// Serves are DNS providers, by name, that publish a route the install makes: the
	// plan has each serve the project the install makes, in the same change, which it
	// shows, as a website's does (ADR 0104, #792).
	Serves []string
	// BackUpDaily gives each database the install runs a daily backup schedule in
	// the same plan, as its own line there, so no database starts with none (#793).
	BackUpDaily bool
	// BackupDestination is the storage those schedules also send each backup to, by
	// name; empty keeps them on the server alone.
	BackupDestination string
	// Restore is a backup of another database to restore into the one the install
	// makes, by its service's name in the file, before that service first starts
	// (ADR 0106).
	Restore *InstallRestore
	// Records go on the activity log with the planned change, in its transaction
	// (changes.Also.Records), as the secrets a restore copies do (ADR 0106).
	Records func(change string) []store.Event
}

// InstallRestore is a backup an install restores into a database it makes.
type InstallRestore struct {
	// Service is the database's service, by its name in the file.
	Service string
	// Source is the backup, the server that holds it, and the volume it was taken of.
	Source resource.RestoreSource
}

// Daily backups of a new database, until a person changes them (#793).
const (
	dailyAt   = "03:00"
	dailyKeep = 7
)

// dailyBackups is a daily backup schedule for each database a stack runs on a volume
// of its own: a dump while it runs, kept 7 deep, a restore tested weekly, sent to
// destination as well where there's one. Its name is the service's, then "daily".
func dailyBackups(stack *compose.Stack, destination string) []*dockwellv1.Edit {
	var out []*dockwellv1.Edit
	for _, svc := range stack.Services {
		found, ok := database.FromSpec(svc.Spec)
		if !ok || found.Volume == "" || found.External || found.Engine.ClickHouse() {
			continue
		}
		out = append(out, &dockwellv1.Edit{
			// No scope: it's in the environment the install makes.
			Resource: &dockwellv1.ResourceRef{Kind: string(backuppolicy.Kind), Name: svc.Name + "-daily"},
			Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_BackupPolicy{BackupPolicy: &resourcev1.BackupPolicy{
				Volume:      found.Volume,
				Every:       resourcev1.BackupPolicy_EVERY_DAY,
				At:          dailyAt,
				Keep:        dailyKeep,
				Drill:       resourcev1.BackupPolicy_DRILL_WEEKLY,
				Destination: destination,
			}}},
		})
	}
	return out
}

// Needs are what an install's needs set in its environment, and how each is met
// (ADR 0084).
type Needs struct {
	// Variables are the values of the names needs set that hold no password, by
	// name, kept as the environment's variables, and Stands what stands for each
	// among the file's variables, which a service uses by reference in its place.
	Variables, Stands map[string]string
	// OldStands stand for them in the old file an upgrade reads.
	OldStands map[string]string
	// Links are each need, met, by its name.
	Links map[string]*resourcev1.Link
	// Extra are what else meeting them makes: a database user and its secret on a
	// server the app shares, in that server's environment, and the link network and
	// the secret whose value comes from the user's, in the app's, which an edit with
	// no scope is in.
	Extra []*dockwellv1.Edit
	// Joins names, for each link network, the names its need sets: each service that
	// uses one of them joins the network.
	Joins map[string][]string
}

// joinLinks has each service that uses a name a link sets join that link's network,
// as Nextcloud's cron does beside its web service (ADR 0084).
func joinLinks(stack *compose.Stack, joins map[string][]string) {
	for _, network := range slices.Sorted(maps.Keys(joins)) {
		for _, s := range stack.Services {
			app := s.Spec.GetApp()
			if app == nil || slices.Contains(app.GetNetworks(), network) {
				continue
			}
			uses := false
			for _, name := range joins[network] {
				for _, used := range s.Spec.GetVariables() {
					uses = uses || used == name
				}
				for _, used := range s.Spec.GetSecrets() {
					uses = uses || used == name
				}
			}
			if uses {
				if len(app.Networks) == 0 {
					app.Networks = []string{"default"}
				}
				app.Networks = append(app.Networks, network)
			}
		}
	}
}

// Limits are what a service may use, and when Docker restarts it. An empty field
// keeps the file's.
type Limits struct {
	Memory, CPUs string
	Restart      resourcev1.RestartPolicy
}

// limit sets what a person gave each service of a stack, and refuses a service the
// file doesn't have.
func limit(stack *compose.Stack, limits map[string]Limits) error {
	for _, name := range slices.Sorted(maps.Keys(limits)) {
		i := slices.IndexFunc(stack.Services, func(s compose.Item[*resourcev1.Service]) bool { return s.Name == name })
		if i < 0 {
			var names []string
			for _, s := range stack.Services {
				names = append(names, s.Name)
			}
			return authapi.ReasonError(connect.CodeInvalidArgument,
				fmt.Errorf("the file has no service called %s, so nothing takes its limits. Name one of %s", name, strings.Join(names, ", ")), "invalid")
		}
		app, l := stack.Services[i].Spec.GetApp(), limits[name]
		if app == nil {
			continue
		}
		if l.Memory != "" || l.CPUs != "" {
			if app.Resources == nil {
				app.Resources = &resourcev1.Resources{}
			}
			app.Resources.Memory = cmp.Or(l.Memory, app.Resources.GetMemory())
			app.Resources.Cpus = cmp.Or(l.CPUs, app.Resources.GetCpus())
		}
		if l.Restart != resourcev1.RestartPolicy_RESTART_POLICY_UNSPECIFIED {
			app.Restart = l.Restart
			// Only on-failure restarts a set number of times, as the entry's may have.
			if l.Restart != resourcev1.RestartPolicy_RESTART_POLICY_ON_FAILURE {
				app.RestartRetries = 0
			}
		}
	}
	return nil
}

// PlanInstall plans an entry into a project of its own, as an import does, with
// its secrets and its pin in the same change. So undoing it takes the whole
// install away, and it refuses a project that exists, as an install never changes
// what's there.
func (h *Handler) PlanInstall(ctx context.Context, in Install) (*dockwellv1.Change, error) {
	stack, err := h.read(ctx, compose.Input{File: in.File, Variables: in.Variables})
	if err != nil {
		return nil, err
	}
	place, err := h.destination(ctx, in.Project, "", "")
	if err != nil {
		return nil, err
	}
	if len(place.made) == 0 {
		return nil, authapi.ReasonError(connect.CodeAlreadyExists,
			fmt.Errorf("a project named %s is here already. Choose another name, so the install doesn't change it", place.project), "project_exists")
	}
	// A project deleted before keeps its IDs, so its volumes would come back, for 7
	// days, with data a password made now can't open.
	var before bool
	err = h.db.View(ctx, func(tx *store.Tx) error {
		_, err := tx.GetResource(ctx, string(scope.ProjectKind), place.organization, place.project)
		before = err == nil
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	})
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	if before {
		return nil, authapi.ReasonError(connect.CodeAlreadyExists,
			fmt.Errorf("a project named %s was here before, and its data may come back, which a new password can't open. Choose another name", place.project), "project_exists")
	}
	if err := limit(stack, in.Limits); err != nil {
		return nil, err
	}
	setEnv(stack, in.Env)
	place.made[0].Spec, place.made[0].Pin = &resourcev1.Project{DisplayName: in.Name, Catalog: in.Pin}, true
	for _, name := range in.Reaches {
		edit, err := h.reachNew(ctx, place.organization, name, place.made[0].ID)
		if err != nil {
			return nil, err
		}
		place.made = append(place.made, edit)
	}
	for _, name := range in.Serves {
		edit, err := h.serveNew(ctx, place.organization, name, place.made[0].ID)
		if err != nil {
			return nil, err
		}
		if edit.Spec != nil {
			place.made = append(place.made, edit)
		}
	}
	useSecrets(stack, in.Stands)
	setAddress(stack, in.Address)
	// What a need sets is the environment's variables, used by reference, before what
	// shows is read, so a need's plain parts show as the variables they are and its
	// password and URL, secrets, never do (ADR 0081, 0084).
	useValues(stack, in.Needs.Stands, variable.VariableKind)
	joinLinks(stack, in.Needs.Joins)
	showPlain(stack)
	runsOn(stack, in.Architectures)
	req := &dockwellv1.ImportComposeRequest{Summary: in.Summary, Servers: in.Servers, Variables: in.Variables}
	if in.BackUpDaily {
		in.Needs.Extra = append(in.Needs.Extra, dailyBackups(stack, in.BackupDestination)...)
	}
	var notes []revision.Note
	if in.FirstSteps != "" {
		notes = []revision.Note{{
			Reason:  "first_steps",
			Message: in.FirstSteps,
			Ref:     resource.Ref{Kind: scope.ProjectKind, Scope: place.organization, Name: place.project},
		}}
	}
	for i := range in.Notes {
		n := in.Notes[i]
		if n.Ref == (resource.Ref{}) {
			n.Ref = resource.Ref{Kind: scope.ProjectKind, Scope: place.organization, Name: place.project}
		}
		notes = append(notes, n)
	}
	var restores map[resource.Ref]resource.RestoreSource
	if r := in.Restore; r != nil {
		if !slices.ContainsFunc(stack.Services, func(s compose.Item[*resourcev1.Service]) bool { return s.Name == r.Service }) {
			return nil, h.internal(ctx, fmt.Errorf("the file makes no service %s to restore a backup into", r.Service))
		}
		restores = map[resource.Ref]resource.RestoreSource{{Kind: service.Kind, Scope: place.environment, Name: r.Service}: r.Source}
	}
	return h.plan(ctx, req, stack, place, planning{secrets: in.Secrets, notes: notes, needs: in.Needs, public: in.Public, setsArchitectures: true, ids: in.IDs, restores: restores, records: in.Records, summaryMessage: in.SummaryMessage, placed: in.Placed})
}

// setEnv sets values in each named service's own environment.
func setEnv(stack *compose.Stack, env map[string]map[string]string) {
	for _, s := range stack.Services {
		values := env[s.Name]
		app := s.Spec.GetApp()
		if len(values) == 0 || app == nil {
			continue
		}
		if app.Env == nil {
			app.Env = map[string]string{}
		}
		maps.Copy(app.Env, values)
	}
}

// planning is what a plan adds to a file read for a place.
type planning struct {
	summaryMessage *dockwellv1.ChangeSummary
	createOnly     bool
	// secrets are new secrets to keep beside what the file makes, by name.
	secrets map[string]string
	// upgrade says a file's project is the file's own to change, so it needs no
	// word that it's already there.
	upgrade bool
	notes   []revision.Note
	// deletes are what goes with this, after everything else, in this order.
	deletes []resource.Ref
	// backUp are the volumes to back up before anything else, and backUpOne the apps'
	// databases to dump alone first, on servers they share (ADR 0084).
	backUp    []resource.Ref
	backUpOne []revision.OneBackup
	// skipBackup leaves out the backup a database's move takes first.
	skipBackup bool
	// intent is what the plan is for, when the method proposing it knows.
	intent *revision.Intent
	// needs are the variables an install's needs set, and its links.
	needs Needs
	// empties is the app the change starts on an empty database of another engine.
	empties string
	// public are the ports each service makes public on purpose, by its name
	// (Install.Public).
	public map[string][]string
	// setsArchitectures says the plan sets where each service runs from its catalog
	// entry or release, so an empty list clears it (ADR 0102).
	setsArchitectures bool
	// ids are what new services are called, by name (Install.IDs).
	ids map[string]string
	// placed are services that run on some of the plan's servers alone, by name
	// (Install.Placed).
	placed map[string][]string
	// restores are backups restored into services the plan makes (Install.Restore).
	restores map[resource.Ref]resource.RestoreSource
	// records go on the activity log with the change (Install.Records).
	records func(change string) []store.Event
}

// useSecrets has each service use by reference what a file's variables gave its
// environment from a secret, rather than hold the value itself.
func useSecrets(stack *compose.Stack, values map[string]string) {
	useValues(stack, values, variable.SecretKind)
}

// useValues has each service use by reference, as the environment's value of kind,
// what a file's variables gave it with a value that stands for one, rather than hold
// the value itself.
func useValues(stack *compose.Stack, stands map[string]string, kind resource.Kind) {
	if len(stands) == 0 {
		return
	}
	for _, s := range stack.Services {
		app := s.Spec.GetApp()
		for as, value := range app.GetEnv() {
			for name, stand := range stands {
				if value == stand {
					delete(app.Env, as)
					binding.Use(s.Spec, resource.Use{As: as, Kind: kind, Name: name})
				}
			}
		}
		if len(app.GetEnv()) == 0 {
			app.Env = nil
		}
	}
}

// showPlain has each service of a catalog entry's file show the values of its own
// environment that can't be a secret. Each secret the entry asks for is used by
// reference already (useSecrets), so what's left came from the entry's own text and
// its inputs that aren't secrets; ShownEnv leaves out what's named or shaped like a
// secret all the same (ADR 0081). A person's own file never comes here: what they
// wrote in it could be anything.
func showPlain(stack *compose.Stack) {
	for _, s := range stack.Services {
		s.Spec.ShownEnv = catalog.ShownEnv(s.Spec.GetApp())
	}
}

// runsOn has each service of a catalog entry's file run on the architectures the
// entry runs on, which a plan places it by (ADR 0102).
func runsOn(stack *compose.Stack, arch []string) {
	for _, s := range stack.Services {
		s.Spec.Architectures = slices.Clone(arch)
	}
}

// plan proposes a file read for a place.
func (h *Handler) plan(ctx context.Context, m *dockwellv1.ImportComposeRequest, stack *compose.Stack, place destination, also planning) (*dockwellv1.Change, error) {
	env := place.environment
	if err := h.useVariables(ctx, env, stack); err != nil {
		return nil, h.internal(ctx, err)
	}
	running, err := h.servicesIn(ctx, env)
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	moved, err := h.keepMoved(ctx, env, stack)
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	also.notes = append(also.notes, moved...)
	var deleted []string
	var edits []*dockwellv1.Edit
	keep := map[string]bool{}
	add := func(kind resource.Kind, name string, spec *resourcev1.Spec) {
		keep[string(kind)+"/"+name] = true
		edits = append(edits, &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: string(kind), Scope: env, Name: name},
			Spec:     spec, Servers: m.GetServers(),
		})
	}
	for _, name := range slices.Sorted(maps.Keys(also.secrets)) {
		add(variable.SecretKind, name, &resourcev1.Spec{Kind: &resourcev1.Spec_Secret{Secret: &resourcev1.Secret{Value: also.secrets[name]}}})
	}
	for _, name := range slices.Sorted(maps.Keys(also.needs.Variables)) {
		add(variable.VariableKind, name, &resourcev1.Spec{Kind: &resourcev1.Spec_Variable{Variable: &resourcev1.Variable{Value: also.needs.Variables[name]}}})
	}
	for _, name := range slices.Sorted(maps.Keys(also.needs.Links)) {
		add(link.Kind, name, &resourcev1.Spec{Kind: &resourcev1.Spec_Link{Link: also.needs.Links[name]}})
	}
	// What reaches a service, as its owner and a route made with the install do, goes
	// after every service: a plan puts what an edit reaches before it, so one placed
	// ahead would start its service before what that service depends on, as Umami
	// before its database, which it can't start without.
	var reaching []*dockwellv1.Edit
	for _, e := range also.needs.Extra {
		e = proto.CloneOf(e)
		if e.GetResource().GetScope() == "" {
			e.Resource.Scope = env
			if len(e.GetServers()) == 0 {
				e.Servers = m.GetServers()
			}
		}
		keep[e.GetResource().GetKind()+"/"+e.GetResource().GetName()] = true
		if k := resource.Kind(e.GetResource().GetKind()); k == appowner.Kind || k == route.Kind {
			reaching = append(reaching, e)
			continue
		}
		edits = append(edits, e)
	}
	for _, n := range stack.Networks {
		add(network.Kind, n.Name, &resourcev1.Spec{Kind: &resourcev1.Spec_Network{Network: n.Spec}})
	}
	for _, v := range stack.Volumes {
		add(volume.Kind, v.Name, &resourcev1.Spec{Kind: &resourcev1.Spec_Volume{Volume: v.Spec}})
	}
	for _, s := range stack.Services {
		add(service.Kind, s.Name, &resourcev1.Spec{Kind: &resourcev1.Spec_Service{Service: s.Spec}})
	}
	edits = append(edits, reaching...)
	narrowPlaced(edits, stack, also.placed, env, m.GetServers())
	edits = usersAfterTheirServers(edits, env)
	if m.GetRemoveOrphans() {
		// Deletions run last, in reverse: services go before the networks
		// they were on. Volumes stay, as docker compose keeps them.
		for _, kind := range []resource.Kind{network.Kind, service.Kind} {
			var orphans []string
			err := h.db.View(ctx, func(tx *store.Tx) error {
				list, err := tx.ListResources(ctx, env, string(kind))
				for _, r := range list {
					if !keep[string(kind)+"/"+r.Name] {
						orphans = append(orphans, r.Name)
					}
				}
				return err
			})
			if err != nil {
				return nil, h.internal(ctx, err)
			}
			slices.Sort(orphans)
			if kind == service.Kind {
				deleted = orphans
			}
			for _, name := range orphans {
				edits = append(edits, &dockwellv1.Edit{
					Resource: &dockwellv1.ResourceRef{Kind: string(kind), Scope: env, Name: name}, Delete: true,
				})
			}
		}
	}
	for _, ref := range also.deletes {
		edits = append(edits, &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: string(ref.Kind), Scope: ref.Scope, Name: ref.Name}, Delete: true,
		})
	}
	summary := strings.TrimSpace(m.GetSummary())
	if also.summaryMessage == nil {
		kind := changesummary.RunCompose
		parts := map[string]string{"name": place.project}
		switch {
		case len(running) > 0:
			kind = changesummary.UpdateCompose
		case place.project == scope.DefaultProject:
			if summary != changesummary.English(changesummary.New(kind, parts)) {
				kind, parts = changesummary.RunComposeFile, nil
			}
		}
		message := changesummary.New(kind, parts)
		english := changesummary.English(message)
		if summary == "" || summary == english {
			summary, also.summaryMessage = english, message
		}
	}
	if also.upgrade {
		running, deleted = nil, nil
	}
	updates := place.updates(running, deleted)
	for i := range updates {
		updates[i].Deleted, updates[i].Named = deleted, true // for a surface that says it in its own words
	}
	public := map[resource.Ref][]string{}
	for name, ports := range also.public {
		public[resource.Ref{Kind: service.Kind, Scope: env, Name: name}] = ports
	}
	ids := map[resource.Ref]string{}
	for name, id := range also.ids {
		ids[resource.Ref{Kind: service.Kind, Scope: env, Name: name}] = id
	}
	// An app's owner an install makes is the catalog's own write, which the hold's
	// hook takes from no one else (ADR 0105).
	var owners []resource.Ref
	for _, ed := range edits {
		if ed.GetResource().GetKind() == string(appowner.Kind) && ed.GetSpec() != nil {
			owners = append(owners, resource.Ref{Kind: appowner.Kind, Scope: cmp.Or(ed.GetResource().GetScope(), env), Name: ed.GetResource().GetName()})
		}
	}
	var sets map[resource.Ref]bool
	if also.setsArchitectures {
		sets = map[resource.Ref]bool{}
		for _, s := range stack.Services {
			sets[resource.Ref{Kind: service.Kind, Scope: env, Name: s.Name}] = true
		}
	}
	var mustCreate map[resource.Ref]bool
	if also.createOnly {
		mustCreate = make(map[resource.Ref]bool, len(edits))
		for _, e := range edits {
			r := e.GetResource()
			mustCreate[resource.Ref{Kind: resource.Kind(r.GetKind()), Scope: r.GetScope(), Name: r.GetName()}] = true
		}
	}
	return h.changes.Propose(ctx, summary, edits, func(choice *scope.ChoiceError, _ string) string {
		if choice.Level == scope.ServerLevel {
			return "servers"
		}
		return ""
	}, changes.Also{SummaryMessage: also.summaryMessage, MustCreate: mustCreate, Restores: also.restores, Records: also.records, Edits: place.made, IDs: ids, Public: public, Owners: owners, SetsArchitectures: sets, BackUp: also.backUp, BackUpOne: also.backUpOne, SkipBackup: also.skipBackup, Empties: also.empties, Intent: also.intent, Notes: slices.Concat(also.notes, updates, planNotes(env, stack.Notices), exposedNotes(env, stack.Exposed, stack.ExposedMore, m.GetVariables()), rotationNotes(env, stack.Rotations))})
}

// narrowPlaced puts each service that runs on some of the plan's servers alone on
// those, with what goes with it: the volumes it alone mounts, their backup
// schedules, and its database users, each of them in env and placed on all the
// plan's servers until now (ADR 0134).
func narrowPlaced(edits []*dockwellv1.Edit, stack *compose.Stack, placed map[string][]string, env string, all []string) {
	if len(placed) == 0 {
		return
	}
	volumes := map[string][]string{}
	shared := map[string]bool{}
	for _, s := range stack.Services {
		on, narrowed := placed[s.Name]
		for _, m := range s.Spec.GetApp().GetMounts() {
			v := m.GetVolume()
			if v == "" {
				continue
			}
			if was, seen := volumes[v]; !narrowed || seen && !slices.Equal(was, on) {
				shared[v] = true
			}
			volumes[v] = on
		}
	}
	for v := range shared {
		delete(volumes, v)
	}
	for _, e := range edits {
		ref := e.GetResource()
		if ref.GetScope() != env || !slices.Equal(e.GetServers(), all) {
			continue
		}
		var on []string
		switch resource.Kind(ref.GetKind()) {
		case service.Kind:
			on = placed[ref.GetName()]
		case volume.Kind:
			on = volumes[ref.GetName()]
		case backuppolicy.Kind:
			on = volumes[e.GetSpec().GetBackupPolicy().GetVolume()]
		case database.UserKind:
			on = placed[e.GetSpec().GetDatabaseUser().GetService()]
		}
		if len(on) > 0 {
			e.Servers = slices.Clone(on)
		}
	}
}

// usersAfterTheirServers moves each database user the edits make in env right after
// the edit that makes its server there, where they make it too: a change applies what
// it makes in order, and a user is made in a server that runs, before the services
// that sign in as it start (ADR 0084).
func usersAfterTheirServers(edits []*dockwellv1.Edit, env string) []*dockwellv1.Edit {
	at := func(kind, name string) int {
		return slices.IndexFunc(edits, func(e *dockwellv1.Edit) bool {
			r := e.GetResource()
			return !e.GetDelete() && r.GetKind() == kind && r.GetScope() == env && r.GetName() == name
		})
	}
	for _, u := range slices.Clone(edits) {
		r := u.GetResource()
		if u.GetDelete() || r.GetKind() != string(database.UserKind) || r.GetScope() != env {
			continue
		}
		server := at(string(service.Kind), u.GetSpec().GetDatabaseUser().GetService())
		i := slices.Index(edits, u)
		if server < 0 || server < i {
			continue
		}
		edits = slices.Insert(slices.Delete(edits, i, i+1), server, u)
	}
	return edits
}

// AdoptCompose plans taking on a Compose project made elsewhere: each container as a
// service of a project of its own, in one change. What stops one stops them all, and
// a refusal says everything at once, as a project is taken on whole or not at all.
func (h *Handler) AdoptCompose(ctx context.Context, req *connect.Request[dockwellv1.AdoptComposeRequest]) (*connect.Response[dockwellv1.AdoptComposeResponse], error) {
	m := req.Msg
	if m.GetName() == "" {
		return nil, invalid(errors.New("the request names no Compose project. Pass one in name, such as shop"))
	}
	t, err := h.ReadTaking(ctx, m.GetServer(), m.GetName(), m.GetProject(), m.GetEnvironment(), Choices{HostAccess: m.GetHostAccess(), GuessablePassword: m.GetGuessablePassword()})
	if err != nil {
		return nil, err
	}
	if len(t.Refusals) > 0 {
		return nil, invalid(fmt.Errorf("%s. It all stays as it is, and nothing was taken on. Deal with those, then take the project on, or leave it outside Dockwell", strings.Join(t.Refusals, ". ")))
	}
	c, err := h.changes.Propose(ctx, "Take on "+m.GetName(), t.Edits, nil, changes.Also{Edits: t.Made, Adopts: t.Adopts, Notes: t.Notes})
	if err != nil {
		return nil, err
	}
	if err := containers.RecordGuessable(ctx, h.db, c, t.Guessable); err != nil {
		return nil, h.internal(ctx, err)
	}
	return connect.NewResponse(&dockwellv1.AdoptComposeResponse{Change: c}), nil
}

// Taking is what taking on a Compose project would plan, and what's in the way of
// it, as AdoptCompose reads it.
type Taking struct {
	// Project is the project it goes into.
	Project string
	// Edits make a service of each of its containers.
	Edits []*dockwellv1.Edit
	// Made makes the project and its environment, where they're new.
	Made []revision.Edit
	// Adopts says which container each edit takes on.
	Adopts map[resource.Ref]changes.Adoption
	// Notes are what its plan says of taking it on.
	Notes []revision.Note
	// Refusals are what's in the way of taking it on, each in words a person can act on.
	Refusals []string
	// NeedsHostAccess is the host access its containers need, in a few words each,
	// which a person chooses before it's taken on (ADR 0097).
	NeedsHostAccess []string
	// GuessablePassword says a container's database password is one of its own
	// names, which a person chooses to take on as it is (ADR 0096), and Guessable
	// are the services it takes on so, for Activity.
	GuessablePassword bool
	Guessable         []resource.Ref
	// GuessableKind is what the most telling of those secrets is, for the words a
	// person reads.
	GuessableKind dockwellv1.GuessableSecret
	// ChoicesOnly says what a person chooses is all of what's in the way.
	ChoicesOnly bool
	// NeedsByService is the host access each service made again needs, by the
	// service, and HostAccessLeft those left behind for that; GuessableByService and
	// GuessableLeft are the same of a guessable database password (ADR 0096, 0097).
	NeedsByService     map[string][]string
	HostAccessLeft     map[string]bool
	GuessableByService map[string]dockwellv1.GuessableSecret
	GuessableLeft      map[string]bool
}

// RecordGuessable puts on Activity that the caller chose to take on these services
// of change as they are, their database password guessable (ADR 0096).
func (h *Handler) RecordGuessable(ctx context.Context, change *dockwellv1.Change, chosen []resource.Ref) error {
	if err := containers.RecordGuessable(ctx, h.db, change, chosen); err != nil {
		return h.internal(ctx, err)
	}
	return nil
}

// Choices are what a person chose of what's taken on only where they choose it.
type Choices struct {
	// HostAccess takes on what reaches the server past what Docker gives a
	// container (ADR 0097).
	HostAccess bool
	// GuessablePassword takes on, as it is, what has a database password that's one
	// of its own names, which anyone can guess (ADR 0096).
	GuessablePassword bool
}

// ReadTaking reads what taking on the Compose project name on server would plan,
// into project and environment, as AdoptCompose takes them. What's in the way is
// collected, whatever kind it is, so a person fixes it once rather than meeting it
// one thing at a time.
func (h *Handler) ReadTaking(ctx context.Context, server, name, project, environment string, chose Choices) (*Taking, error) {
	r, err := h.containers.ReadRunning(ctx, server)
	if err != nil {
		return nil, err
	}
	return h.ReadTakingIn(ctx, r, name, project, environment, chose)
}

// ReadRunning reads what a server runs, once, for ReadTakingIn and TakenOn.
func (h *Handler) ReadRunning(ctx context.Context, server string) (*containers.Running, error) {
	return h.containers.ReadRunning(ctx, server)
}

// ReadTakingIn is ReadTaking, of what r read the server running.
func (h *Handler) ReadTakingIn(ctx context.Context, r *containers.Running, name, project, environment string, chose Choices) (*Taking, error) {
	s := r.Server
	list, err := r.InProject(name)
	if err != nil {
		return nil, err
	}
	byName := make(map[string][]*dockwellv1.ServerContainer, len(list))
	for _, c := range list {
		byName[containers.ServiceName(c)] = append(byName[containers.ServiceName(c)], c)
	}
	place, err := h.destination(ctx, project, environment, containers.Label(name))
	if err != nil {
		return nil, err
	}
	running, err := h.servicesIn(ctx, place.environment)
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	t := &Taking{Project: place.project, Made: place.made, Adopts: make(map[resource.Ref]changes.Adoption, len(byName))}
	var manager, folder string
	svcs := make(map[string]*resourcev1.Service, len(byName))
	founds := make(map[string]*resource.Adoption, len(byName))
	for _, svcName := range slices.Sorted(maps.Keys(byName)) {
		ref := resource.Ref{Kind: service.Kind, Scope: place.environment, Name: svcName}
		svc, found, err := h.containers.ReadAs(ctx, s, byName[svcName][0], ref)
		if err != nil {
			return nil, err
		}
		svcs[svcName], founds[svcName] = svc, &found
	}
	carryLinks(byName, svcs, founds)
	choiceRefusals := 0
	for _, svcName := range slices.Sorted(maps.Keys(byName)) {
		c := byName[svcName][0]
		if len(byName[svcName]) > 1 {
			t.Refusals = append(t.Refusals, oneService(svcName, byName[svcName]))
		}
		if slices.Contains(running, svcName) {
			t.Refusals = append(t.Refusals, fmt.Sprintf("the project %s runs a service %s already, so it can't take on %s as well. Pass another project", place.project, svcName, c.GetName()))
		}
		ref := resource.Ref{Kind: service.Kind, Scope: place.environment, Name: svcName}
		svc := svcs[svcName]
		found, guessable := containers.WithoutGuessable(svc.GetApp(), *founds[svcName])
		if why := containers.Refusal(c.GetName(), found); why != "" {
			t.Refusals = append(t.Refusals, why)
		}
		if needs := containers.HostAccessNeeded(svc.GetApp()); len(needs) > 0 {
			t.NeedsHostAccess = append(t.NeedsHostAccess, needs...)
			if !chose.HostAccess {
				t.Refusals = append(t.Refusals, containers.HostAccessRefusal(c.GetName(), needs))
				choiceRefusals++
			}
		}
		if guessable {
			t.GuessablePassword = true
			t.GuessableKind = max(t.GuessableKind, containers.GuessableProto(container.GuessableKind(svc.GetApp())))
			if !chose.GuessablePassword {
				t.Refusals = append(t.Refusals, containers.GuessableRefusal(c.GetName(), container.GuessableKind(svc.GetApp())))
				choiceRefusals++
			} else {
				t.Guessable = append(t.Guessable, ref)
			}
		}
		manager, folder = cmp.Or(manager, found.Manager), cmp.Or(folder, found.Folder)
		t.Adopts[ref] = changes.Adoption{ID: c.GetId(), Name: c.GetName()}
		t.Edits = append(t.Edits, &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: string(service.Kind), Scope: place.environment, Name: svcName},
			Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Service{Service: svc}},
			Servers:  []string{s.ID},
		})
	}
	t.ChoicesOnly = choiceRefusals > 0 && choiceRefusals == len(t.Refusals)
	names := make([]string, 0, len(list))
	for _, c := range list {
		names = append(names, c.GetName())
	}
	t.Notes = []revision.Note{
		{Reason: "takes_on", Message: fmt.Sprintf(
			"Takes on %s as it is: its containers keep running, with no restart, on the networks and volumes they have. Changing an image later replaces that container, under a name of Dockwell's, and it keeps its volumes. What it wrote anywhere else goes with the old container.", name)},
		revision.ManagedElsewhere(resource.Elsewhere{Manager: manager, Container: human.List(names), Project: name, Folder: folder}),
	}
	return t, nil
}

// carryLinks lets a container keep a name it reaches another of the project by,
// through a link, where that one takes the name on as an alias of its own, as a
// container taken on does for what links to it (ADR 0089). A link to a container
// of no service here stays, and refuses.
func carryLinks(byName map[string][]*dockwellv1.ServerContainer, svcs map[string]*resourcev1.Service, founds map[string]*resource.Adoption) {
	for _, found := range founds {
		found.LinkAliases = slices.DeleteFunc(found.LinkAliases, func(l resource.LinkAlias) bool {
			to, ok := byName[l.Service]
			app := svcs[l.Service].GetApp()
			return ok && to[0].GetName() == l.Container && (slices.Contains(app.GetAliases(), l.Alias) ||
				slices.ContainsFunc(app.GetNetworkAliases(), func(na string) bool {
					// An agent before the review of ADR 0097 says no network.
					return na == l.Network+"="+l.Alias || l.Network == "" && strings.HasSuffix(na, "="+l.Alias)
				}))
		})
	}
}

// TakenOn is the project of Dockwell's that runs the container called name, as r
// read the server, or "" where none does: one taken on keeps its name, and runs in
// its environment's Compose project.
func (h *Handler) TakenOn(ctx context.Context, r *containers.Running, name string) (string, error) {
	env := r.RunsAs(name)
	if env == "" {
		return "", nil
	}
	project := ""
	err := h.db.View(ctx, func(tx *store.Tx) error {
		tree, err := scope.Load(ctx, tx)
		if err != nil {
			return err
		}
		for _, p := range tree.Projects {
			for _, e := range p.Environments {
				if docker.Project(e.ID) == env {
					project = p.Name
				}
			}
		}
		return nil
	})
	if err != nil {
		return "", h.internal(ctx, err)
	}
	return project, nil
}

// TakenOnAs is where Dockwell runs the container called name, as r read the
// server: its project's name, its environment's ID and its service's name, each ""
// where Dockwell doesn't run it. A container taken on keeps its name, and runs as
// its service in its environment's Compose project.
func (h *Handler) TakenOnAs(ctx context.Context, r *containers.Running, name string) (project, environment, svc string, err error) {
	env := r.RunsAs(name)
	if env == "" {
		return "", "", "", nil
	}
	for _, c := range r.All {
		if c.GetName() == name {
			svc = c.GetComposeService()
		}
	}
	err = h.db.View(ctx, func(tx *store.Tx) error {
		tree, err := scope.Load(ctx, tx)
		if err != nil {
			return err
		}
		for _, p := range tree.Projects {
			for _, e := range p.Environments {
				if docker.Project(e.ID) == env {
					project, environment = p.Name, e.ID
				}
			}
		}
		return nil
	})
	if err != nil {
		return "", "", "", h.internal(ctx, err)
	}
	return project, environment, svc, nil
}

// RoutesIn are the routes an environment has, by name.
func (h *Handler) RoutesIn(ctx context.Context, environment string) (map[string]*resourcev1.Route, error) {
	out := map[string]*resourcev1.Route{}
	err := h.db.View(ctx, func(tx *store.Tx) error {
		list, err := tx.ListResources(ctx, environment, "route")
		if err != nil {
			return err
		}
		for _, r := range list {
			if r.Spec == nil {
				continue
			}
			// A route is sealed since it could hold users' password hashes (ADR 0087).
			plain, err := tx.Open(ctx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
			if err != nil {
				return err
			}
			spec := &resourcev1.Route{}
			if proto.Unmarshal(plain, spec) == nil {
				out[r.Name] = spec
			}
		}
		return nil
	})
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	return out, nil
}

// Remake is a container Dockwell makes again as a service of its own, by its
// name and the service's: a Swarm task, whose service Swarm keeps running
// whatever happens to the container, so it can't be taken on in place (ADR 0089).
type Remake struct {
	Container, Service string
	// Stack is the Swarm stack it ran in, where it did: its copy answers to the
	// name the stack gave it, <stack>_<service>, and leaves the stack's own
	// networks behind, as its project has its own.
	Stack string
	// Restart is when its old manager started it again: Swarm's "any",
	// "on-failure" or "none". A Swarm task's container has no restart policy of
	// its own, as Swarm restarts it, so its copy takes this one.
	Restart string
	// Ports are what its old manager published for it, such as through Swarm's
	// routing mesh, which the copy publishes on the server.
	Ports []*resourcev1.PortMapping
}

// ReadMakingAgain reads what making each container again as a service of its own
// would plan, into project's default environment, made where it's new: as it runs,
// on the same volumes and server paths, with what only its old manager reads of it
// left behind, Swarm's, Traefik's and Dokploy's labels and its networks. Nothing is
// taken on: the plan makes a new container, and its manager's copy stops as a step
// of its own. What's in the way is said for each, by its service.
func (h *Handler) ReadMakingAgain(ctx context.Context, r *containers.Running, list []Remake, project string, chosen map[string]Choices) (*Taking, map[string][]string, error) {
	place, err := h.destination(ctx, project, "", "")
	if err != nil {
		return nil, nil, err
	}
	running, err := h.servicesIn(ctx, place.environment)
	if err != nil {
		return nil, nil, h.internal(ctx, err)
	}
	t := &Taking{Project: place.project, Made: place.made}
	refused := map[string][]string{}
	for _, m := range list {
		i := slices.IndexFunc(r.Others, func(c *dockwellv1.ServerContainer) bool { return c.GetName() == m.Container })
		switch {
		case i < 0:
			refused[m.Service] = append(refused[m.Service], fmt.Sprintf("no container of it runs on %s now, so there's nothing to read it from", r.Server.Name))
			continue
		case slices.Contains(running, m.Service):
			refused[m.Service] = append(refused[m.Service], fmt.Sprintf("the project %s runs a service %s already", place.project, m.Service))
			continue
		}
		c := r.Others[i]
		ref := resource.Ref{Kind: service.Kind, Scope: place.environment, Name: m.Service}
		svc, found, err := h.containers.ReadAs(ctx, r.Server, c, ref)
		if err != nil {
			return nil, nil, err
		}
		// What leans on it, such as a container sharing its network, would be cut
		// off as its copy takes its place, so that's refused as for a take-on.
		// What Swarm gives a task's container that its copy doesn't carry isn't
		// dropped without a word: it's Swarm's, not the app's.
		found.Refused = slices.DeleteFunc(found.Refused, swarmOnly)
		found, guessable := containers.WithoutGuessable(svc.GetApp(), found)
		if why := containers.Refusal(c.GetName(), found); why != "" {
			refused[m.Service] = append(refused[m.Service], why)
			continue
		}
		// What Swarm gives a task's container of the server is no less a choice
		// for its copy (ADR 0097), and so is a guessable password (ADR 0096).
		if t.NeedsByService == nil {
			t.NeedsByService, t.HostAccessLeft = map[string][]string{}, map[string]bool{}
			t.GuessableByService, t.GuessableLeft = map[string]dockwellv1.GuessableSecret{}, map[string]bool{}
		}
		left := false
		if needs := containers.HostAccessNeeded(svc.GetApp()); len(needs) > 0 {
			t.NeedsByService[m.Service] = needs
			if !chosen[m.Service].HostAccess {
				refused[m.Service] = append(refused[m.Service], containers.HostAccessRefusal(c.GetName(), needs))
				t.HostAccessLeft[m.Service], left = true, true
			}
		}
		if guessable {
			t.GuessableByService[m.Service] = containers.GuessableProto(container.GuessableKind(svc.GetApp()))
			if !chosen[m.Service].GuessablePassword {
				refused[m.Service] = append(refused[m.Service], containers.GuessableRefusal(c.GetName(), container.GuessableKind(svc.GetApp())))
				t.GuessableLeft[m.Service], left = true, true
			}
		}
		if left {
			continue
		}
		if guessable {
			t.Guessable = append(t.Guessable, ref)
		}
		app := svc.GetApp()
		remade(app, m)
		app.Restart = restartFor(m.Restart)
		for _, p := range m.Ports {
			if !slices.ContainsFunc(app.GetPorts(), func(have *resourcev1.PortMapping) bool { return have.GetHostPort() == p.GetHostPort() }) {
				app.Ports = append(app.Ports, p)
			}
		}
		t.Edits = append(t.Edits, &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: string(service.Kind), Scope: place.environment, Name: m.Service},
			Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Service{Service: svc}},
			Servers:  []string{r.Server.ID},
		})
	}
	return t, refused, nil
}

// swarmOnly says a take-on's refusal names what Swarm gives a task's container,
// which its copy doesn't carry as it isn't the app's: an address Swarm pinned on
// each network the task joined, as the copy joins anew, and the labels and the
// driver a stack's volume was made with, as the volume is there already and the
// copy mounts it by its name. A subpath, or anything else, still keeps it back,
// as that changes what's mounted.
func swarmOnly(refusal string) bool {
	for _, prefix := range []string{"ipv4_address on ", "VolumeOptions.Labels on ", "VolumeOptions.DriverConfig on "} {
		if strings.HasPrefix(refusal, prefix) {
			return true
		}
	}
	return false
}

// restartFor is the restart policy a copy takes for its Swarm task's restart
// condition: any restarts it whatever its exit, as unless-stopped does but where
// a person stopped it; on-failure as it says; none never.
func restartFor(condition string) resourcev1.RestartPolicy {
	switch condition {
	case "none":
		return resourcev1.RestartPolicy_RESTART_POLICY_NO
	case "on-failure":
		return resourcev1.RestartPolicy_RESTART_POLICY_ON_FAILURE
	}
	return resourcev1.RestartPolicy_RESTART_POLICY_UNLESS_STOPPED
}

// remade leaves out of a container's spec what only its old manager reads: Swarm's
// and Traefik's labels, Dokploy's, which would name it Dokploy's, Swarm's routing
// mesh, a stack's own networks, and the names Swarm gave its task. It keeps the
// networks it shares with others, such as Dokploy's, where its proxy and other
// apps reach it by its name, and a stack's service answers there to the name the
// stack gave it too.
func remade(app *resourcev1.Container, m Remake) {
	for k := range app.GetLabels() {
		for _, prefix := range []string{"com.docker.swarm.", "com.docker.stack.", "traefik.", "dokploy."} {
			if strings.HasPrefix(k, prefix) {
				delete(app.Labels, k)
			}
		}
	}
	app.Networks = nil
	app.ExternalNetworks = slices.DeleteFunc(app.ExternalNetworks, func(n string) bool {
		return n == swarmIngress || m.Stack != "" && strings.HasPrefix(n, m.Stack+"_")
	})
	// Names on one network alone go as its aliases do, so none is left on a
	// network of the stack's the copy doesn't join (the narrow check of ADR 0097).
	app.Aliases, app.NetworkAliases = nil, nil
	if m.Stack != "" && len(app.ExternalNetworks) > 0 {
		app.Aliases = []string{m.Stack + "_" + m.Service}
	}
}

// swarmIngress is the network of Swarm's routing mesh, which publishes a service's
// ports: Swarm's alone to join.
const swarmIngress = "ingress"

// FreeProject is want, or, where a project has that name or claimed has it, the
// first of want-<from>, want-<from>-2 and on that none has, such as blog-1panel: a
// project to take something on into that's no one else's, nor another's of the
// same import.
func (h *Handler) FreeProject(ctx context.Context, want, from string, claimed map[string]bool) (string, error) {
	var names []string
	err := h.db.View(ctx, func(tx *store.Tx) error {
		tree, err := scope.Load(ctx, tx)
		for _, p := range tree.Projects {
			names = append(names, p.Name)
		}
		return err
	})
	if err != nil {
		return "", h.internal(ctx, err)
	}
	for i := 0; ; i++ {
		name := want
		switch {
		case i == 1:
			name = want + "-" + from
		case i > 1:
			name = fmt.Sprintf("%s-%s-%d", want, from, i)
		}
		if !slices.Contains(names, name) && !claimed[name] {
			return name, nil
		}
	}
}

// oneService says why containers that come to one service's name can't be taken on:
// a service runs one container, and a name can't tell two services apart that differ
// in what it can't hold.
func oneService(name string, list []*dockwellv1.ServerContainer) string {
	names := make([]string, 0, len(list))
	scaled := true
	for _, c := range list {
		names = append(names, c.GetName())
		scaled = scaled && c.GetComposeService() == list[0].GetComposeService()
	}
	if scaled {
		return fmt.Sprintf("%s are the service %s, and a service runs one container. Scale it to one with docker compose up --scale %s=1",
			human.List(names), name, list[0].GetComposeService())
	}
	both := "all"
	if len(list) == 2 {
		both = "both"
	}
	return fmt.Sprintf("%s would %s be the service %s, as a service's name can't tell them apart. Rename one in the project's file", human.List(names), both, name)
}

// servicesIn names what an environment runs now.
func (h *Handler) servicesIn(ctx context.Context, env string) ([]string, error) {
	var out []string
	err := h.db.View(ctx, func(tx *store.Tx) error {
		list, err := tx.ListResources(ctx, env, string(service.Kind))
		for i := range list {
			out = append(out, list[i].Name)
		}
		return err
	})
	slices.Sort(out)
	return out, err
}

// keepMoved keeps on its new volume a database whose data a move took there, where
// the file mounts the volume the move left, which holds what was there before
// (ADR 0080), and says so.
func (h *Handler) keepMoved(ctx context.Context, env string, stack *compose.Stack) ([]revision.Note, error) {
	var notes []revision.Note
	err := h.db.View(ctx, func(tx *store.Tx) error {
		for i := range stack.Services {
			s := &stack.Services[i]
			r, err := tx.GetResource(ctx, string(service.Kind), env, s.Name)
			if errors.Is(err, store.ErrNotFound) || r.Spec == nil {
				continue
			}
			if err != nil {
				return err
			}
			spec, err := h.keeper.Decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
			if err != nil {
				return err
			}
			current, _ := spec.(*resourcev1.Service)
			now, ok := database.FromSpec(current)
			if !ok || now.Volume == "" || now.External {
				continue
			}
			moves, err := revision.MovesOf(ctx, tx, r.ID)
			if err != nil {
				return err
			}
			for _, m := range s.Spec.GetApp().GetMounts() {
				if m.GetExternal() || m.GetVolume() == "" || m.GetVolume() == now.Volume {
					continue
				}
				k := slices.IndexFunc(moves, func(mv revision.MoveRecord) bool { return mv.From == m.GetVolume() })
				if k < 0 {
					continue
				}
				left := m.GetVolume()
				m.Source, m.Target = &resourcev1.Mount_Volume{Volume: now.Volume}, now.Target
				notes = append(notes, revision.Note{
					Reason: "compose_kept_move", Ref: resource.Ref{Kind: service.Kind, Scope: env, Name: s.Name}, Names: []string{now.Volume, left}, Named: true,
					Message: fmt.Sprintf("%s stays on %s, where its data moved when it moved to %s %s: the file's %s holds what was there before then",
						s.Name, now.Volume, moves[k].Database, moves[k].ToSeries, left),
				})
			}
		}
		return nil
	})
	return notes, err
}

// destination is where a Compose file goes.
type destination struct {
	organization string
	project      string // its project's name
	environment  string // its environment's ID, which may not exist yet
	made         []revision.Edit
}

// updates is what a plan says of a file going where services run already: to
// the API and the CLI an update otherwise reads as a new app, and a file's name:
// can match a project by chance.
func (d destination) updates(running, deleted []string) []revision.Note {
	if len(running) == 0 {
		return nil
	}
	message := fmt.Sprintf("%s already runs %s, so this changes what runs: a service of the same name in the file replaces it", d.project, human.List(running))
	if len(deleted) > 0 {
		message += fmt.Sprintf(", and %s, which the file doesn't name, would be deleted", human.List(deleted))
	}
	message += ". If that isn't what you meant, give the file a project of its own: pass project, or change name: in the file"
	return []revision.Note{{
		Reason:      "updates_project",
		Message:     message,
		Ref:         resource.Ref{Kind: scope.ProjectKind, Scope: d.organization, Name: d.project},
		Names:       append([]string{d.project}, running...),
		IfItChanges: true,
	}}
}

// destination says where a file goes (ADR 0026): an environment named by ID;
// else the project a request or the file names, brought to life if it isn't
// there; else the default project, while that has no apps, as a file with
// nothing to say otherwise could change what is there.
func (h *Handler) destination(ctx context.Context, project, environment, fileName string) (destination, error) {
	var out destination
	err := h.db.View(ctx, func(tx *store.Tx) error {
		tree, err := scope.Load(ctx, tx)
		if err != nil {
			return err
		}
		out.organization = tree.Organization.ID
		place := func(p scope.Project, e scope.Environment) {
			out.project, out.environment = p.Name, e.ID
		}
		named := project
		switch {
		case strings.HasPrefix(environment, id.Environment+"_"):
			p, e, err := tree.Resolve(project, environment)
			if err != nil {
				return err
			}
			place(p, e)
			return nil
		case named == "" && isExported(fileName):
			// The name an export gives a file is its environment's Compose
			// project, so docker compose finds what Dockwell runs.
			p, e, ok := exportedFrom(ctx, tree, fileName)
			if !ok {
				return invalid(fmt.Errorf("the Compose file's name, %s, is an environment's Compose project, and no environment here has it, so it was exported from elsewhere. Change name: in the file, or pass project, to say where it goes", fileName))
			}
			if environment != "" {
				// Asked for another environment of the project it came from.
				project = p.ID
				var err error
				if p, e, err = tree.Resolve(p.ID, environment); err != nil {
					return err
				}
			}
			place(p, e)
			return nil
		case named == "" && fileName != "":
			if err := (scope.ProjectType{}).CheckName(fileName); err != nil {
				return invalid(fmt.Errorf("the Compose file names itself %s, which can't name a project: %w. Change name: in the file, or pass project", fileName, err))
			}
			named = fileName
		}
		if named == "" {
			return h.intoDefault(ctx, tx, tree, environment, &out)
		}
		known := slices.ContainsFunc(tree.Projects, func(p scope.Project) bool { return p.ID == named || p.Name == named })
		if known || strings.HasPrefix(named, id.Project+"_") {
			p, e, err := tree.Resolve(named, environment)
			if err != nil {
				return err
			}
			place(p, e)
			return nil
		}
		// The change makes the project, and what lives in it, in one go.
		made, env, err := h.engine.NewProject(ctx, tx, tree.Organization.ID, named, environment)
		if err != nil {
			return err
		}
		out = destination{organization: tree.Organization.ID, project: named, environment: env, made: made}
		return nil
	})
	var said *connect.Error
	if errors.As(err, &said) {
		return out, said
	}
	if err != nil {
		var choice *scope.ChoiceError
		if errors.As(err, &choice) || errors.Is(err, scope.ErrNotFound) {
			// Environment says these with the request's field names.
			_, _, err = h.changes.Environment(ctx, project, environment)
			return out, err
		}
		return out, h.changes.Error(ctx, err)
	}
	return out, nil
}

// intoDefault puts a file that names no project in the default one, or refuses
// it once that holds apps a service of the same name would change.
func (h *Handler) intoDefault(ctx context.Context, tx *store.Tx, tree scope.Tree, environment string, out *destination) error {
	p, e, err := tree.Resolve(scope.DefaultProject, environment)
	if errors.Is(err, scope.ErrNotFound) && len(tree.Projects) == 1 {
		// The default was renamed: it is still the only one.
		p, e, err = tree.Resolve("", environment)
	}
	if errors.Is(err, scope.ErrNotFound) {
		return needsProject("the Compose file names no project, and there's no default project for it")
	}
	if err != nil {
		return err
	}
	var apps []string
	for _, env := range p.Environments {
		list, err := tx.ListResources(ctx, env.ID, string(service.Kind))
		if err != nil {
			return err
		}
		for i := range list {
			apps = append(apps, list[i].Name)
		}
	}
	if len(apps) > 0 {
		slices.Sort(apps)
		return needsProject(fmt.Sprintf("the Compose file names no project, and %s already holds %s, which a service of the same name would change", p.Name, human.List(apps)))
	}
	out.project, out.environment = p.Name, e.ID
	return nil
}

// needsProject refuses a file with nowhere of its own to go.
func needsProject(why string) error {
	return authapi.ReasonError(connect.CodeInvalidArgument,
		fmt.Errorf("%s. Give it a project of its own: pass project, or add name: to the file, such as name: shop. To change what is there on purpose, pass project %s", why, scope.DefaultProject),
		"needs_project")
}

// isExported reports the name an export gives a file: its environment's
// Compose project, which isn't a name a project can have.
func isExported(name string) bool {
	return strings.HasPrefix(strings.ToLower(name), id.Environment+"_")
}

// exportedFrom finds the environment whose Compose project a name is.
func exportedFrom(ctx context.Context, tree scope.Tree, name string) (scope.Project, scope.Environment, bool) {
	// Below an admin, only an environment in the caller's places is found, so a
	// file names no project out of their reach (ADR 0049).
	caller, checked := places.CallerFrom(ctx)
	for _, p := range tree.Projects {
		for _, e := range p.Environments {
			if checked && places.Holds(caller.Grants, places.Place{Project: p.ID, Environment: e.ID}) == "" {
				continue
			}
			if docker.Project(e.ID) == strings.ToLower(name) {
				return p, e, true
			}
		}
	}
	return scope.Project{}, scope.Environment{}, false
}

// exposedProtos are where a file writes a value in plain sight, for the schema.
func exposedProtos(exposed []compose.Exposed) []*dockwellv1.ExposedVariable {
	out := make([]*dockwellv1.ExposedVariable, len(exposed))
	for i, e := range exposed {
		out[i] = &dockwellv1.ExposedVariable{Name: e.Variable, Resource: &dockwellv1.ResourceRef{Kind: e.Kind, Name: e.Owner}, Field: e.Field}
	}
	return out
}

// rotationNotes are what a plan says of a log rotation a file asked for: what it
// asked, what Dockwell does instead, and what that means for reading its logs.
func rotationNotes(env string, rotations []compose.Rotation) []revision.Note {
	out := make([]revision.Note, len(rotations))
	for i, r := range rotations {
		out[i] = revision.Note{
			Reason:  "log_rotation",
			Message: rotationWords(r),
			Ref:     resource.Ref{Kind: service.Kind, Scope: env, Name: r.Service},
			Names:   []string{r.Asked},
		}
	}
	return out
}

func rotationWords(r compose.Rotation) string {
	return fmt.Sprintf("%s sets %s for new containers. Dockwell fills any omitted limits from its defaults", r.Service, r.Asked)
}

// CheckCompose reads a Compose file as ImportCompose would, and says what
// it would make or why it can't, with nothing planned or recorded.
func (h *Handler) CheckCompose(ctx context.Context, req *connect.Request[dockwellv1.CheckComposeRequest]) (*connect.Response[dockwellv1.CheckComposeResponse], error) {
	m := req.Msg
	res := &dockwellv1.CheckComposeResponse{}
	file := []byte(m.GetCompose())
	if strings.TrimSpace(m.GetCompose()) == "" {
		return connect.NewResponse(res), nil
	}
	// The guard reads a file first, so nothing here reads one made to cost too
	// much: it says nothing of itself, and only why it was stopped.
	seen, stack, err := compose.Check(ctx, compose.Input{File: file, Variables: m.GetVariables(), Env: m.GetEnv(), Directory: m.GetDirectory()})
	if err != nil && !errors.Is(err, compose.ErrInvalid) {
		if errors.Is(err, compose.ErrBusy) {
			return nil, connect.NewError(connect.CodeResourceExhausted, err)
		}
		return nil, h.internal(ctx, err)
	}
	for _, v := range seen.Variables {
		res.Variables = append(res.Variables, &dockwellv1.ComposeVariable{Name: v.Name, Required: v.Required})
	}
	// What a form warns of before anyone types a value, and what a value typed so far
	// makes of it, as a command written as one string can't keep one of several words
	// by name, and only the value says that.
	exposed, more := seen.Exposed, seen.ExposedMore
	if stack != nil {
		for _, e := range stack.Exposed {
			if !slices.Contains(exposed, e) {
				exposed = append(exposed, e)
			}
		}
		more = more || stack.ExposedMore
	}
	res.ExposedVariables, res.MoreExposed = exposedProtos(exposed), more
	name, nameErr := h.fileName(ctx, seen.Name)
	if nameErr != nil {
		return nil, h.internal(ctx, nameErr)
	}
	res.Name = name
	refuse := func(err error) (*connect.Response[dockwellv1.CheckComposeResponse], error) {
		from, to := compose.Lines(ctx, file, err)
		res.Refusal = &dockwellv1.ComposeRefusal{Message: compose.Message(err), Line: int32(from), EndLine: int32(to)} //nolint:gosec // lines of a file under compose.MaxFile
		return connect.NewResponse(res), nil
	}
	if r := seen.Refused; r != nil {
		// What it would refuse whatever its variables hold comes before asking
		// for them, as one may be a secret.
		res.Refusal = &dockwellv1.ComposeRefusal{Message: r.Message, Line: int32(r.From), EndLine: int32(r.To)} //nolint:gosec // lines of a file under compose.MaxFile
		return connect.NewResponse(res), nil
	}
	if err != nil {
		return refuse(err)
	}
	for _, r := range stack.Rotations {
		res.Notes = append(res.Notes, rotationWords(r))
	}
	// What a change's edits go through when they are proposed: the rules on
	// images, ports and server paths are the drivers', not the file's.
	for _, s := range stack.Services {
		if err := h.engine.Kinds().Validate(service.Kind, s.Spec); err != nil {
			return refuse(fmt.Errorf("%w: the service %s isn't valid: %w", compose.ErrInvalid, s.Name, err))
		}
	}
	for _, v := range stack.Volumes {
		if err := h.engine.Kinds().Validate(volume.Kind, v.Spec); err != nil {
			return refuse(fmt.Errorf("%w: the volume %s isn't valid: %w", compose.ErrInvalid, v.Name, err))
		}
		res.Volumes = append(res.Volumes, v.Name)
	}
	for _, n := range stack.Networks {
		if err := h.engine.Kinds().Validate(network.Kind, n.Spec); err != nil {
			return refuse(fmt.Errorf("%w: the network %s isn't valid: %w", compose.ErrInvalid, n.Name, err))
		}
		res.Networks = append(res.Networks, n.Name)
	}
	for _, s := range stack.Services {
		res.Services = append(res.Services, &dockwellv1.ServiceInfo{
			Resource: &dockwellv1.ResourceRef{Kind: string(service.Kind), Name: s.Name},
			Spec:     services.Blanked(s.Spec),
			WebPort:  services.WebPort(s.Spec.GetApp(), 0),
		})
	}
	return connect.NewResponse(res), nil
}

// fileName is the project a file's name: says it belongs to, for a form: an
// export's name is its environment's project, and one from elsewhere says
// nothing.
func (h *Handler) fileName(ctx context.Context, name string) (string, error) {
	if !isExported(name) {
		return name, nil
	}
	out := ""
	err := h.db.View(ctx, func(tx *store.Tx) error {
		tree, err := scope.Load(ctx, tx)
		if err != nil {
			return err
		}
		if p, _, ok := exportedFrom(ctx, tree, name); ok {
			out = p.Name
		}
		return nil
	})
	return out, err
}

// planNotes are what a plan says of a file beside its steps.
func planNotes(env string, notices []compose.Notice) []revision.Note {
	out := make([]revision.Note, len(notices))
	for i, n := range notices {
		out[i] = revision.Note{
			Reason: n.Reason, Message: n.Message, Names: n.Names,
			Ref: resource.Ref{Kind: service.Kind, Scope: env, Name: n.Service},
		}
	}
	return out
}

// exposedNotes are what a plan says of where a file writes a value in free text, by
// the variable and the field and never the value: the fact, what it means, and what
// to do. more says the file writes more than these. A variable in given came from the
// request, and any other from the .env beside the file.
func exposedNotes(env string, exposed []compose.Exposed, more bool, given map[string]string) []revision.Note {
	out := make([]revision.Note, 0, len(exposed)+1)
	for _, e := range exposed {
		from := "env_file"
		if _, ok := given[e.Variable]; ok {
			from = "variables"
		}
		out = append(out, revision.Note{
			Reason:  "exposed_variable",
			Message: exposedMessage(e, given),
			Ref:     resource.Ref{Kind: resource.Kind(e.Kind), Scope: env, Name: e.Owner},
			Names:   []string{e.Variable, e.Field},
			From:    from,
		})
	}
	if more {
		out = append(out, revision.Note{
			Reason:  "exposed_more",
			Message: fmt.Sprintf("The file writes more variables in plain sight than the %d listed here. Read it for the rest before you apply this", len(exposed)),
		})
	}
	return out
}

// exposedMessage says where a value lands. How to hide one depends on the field: what
// runs keeps a value by name, as long as it is one word.
func exposedMessage(e compose.Exposed, given map[string]string) string {
	from := "your .env"
	if _, ok := given[e.Variable]; ok {
		from = "the request's variables"
	}
	owner := e.Owner + "'s"
	if e.Kind != string(service.Kind) {
		owner = "the " + e.Kind + " " + e.Owner + "'s"
	}
	field := e.Field
	switch e.Field {
	case "driver_opts":
		field = "driver options"
	case "environment":
		field = "environment variable names"
	case "configs":
		field = "config files"
	}
	fact := fmt.Sprintf("%s from %s is in %s %s, so anyone who can read this change or export this environment can read it", e.Variable, from, owner, field)
	switch e.Field {
	case "command", "entrypoint":
		if e.Whole {
			return fmt.Sprintf("%s. Another value on that line is what one name can't stand for, and Dockwell couldn't keep the rest of the line apart from it, so the whole line is text. To keep it hidden, write the %s as a list, with each word its own variable", fact, e.Field)
		}
		return fmt.Sprintf("%s. Its value has a space, a quote or another character Compose reads as part of the line, so one name can't stand for it. To keep it hidden, write the %s as a list, with each word its own variable", fact, e.Field)
	case "environment":
		return fact + ", as only a variable's value is hidden. Don't write a secret in a variable's name"
	}
	return fact + ". It can't be hidden there, so if it is a secret, set it in environment for the app to read instead"
}

// ExportCompose writes an environment, or one service, as a Compose file.
func (h *Handler) ExportCompose(ctx context.Context, req *connect.Request[dockwellv1.ExportComposeRequest]) (*connect.Response[dockwellv1.ExportComposeResponse], error) {
	m := req.Msg
	_, env, err := h.changes.Environment(ctx, m.GetProject(), m.GetEnvironment())
	if err != nil {
		return nil, err
	}
	stack := &compose.Stack{}
	err = h.db.View(ctx, func(tx *store.Tx) error {
		var err error
		if stack.Variables, err = h.variables(ctx, tx, env.ID); err != nil {
			return err
		}
		for _, kind := range []resource.Kind{service.Kind, volume.Kind, network.Kind} {
			list, err := tx.ListResources(ctx, env.ID, string(kind))
			if err != nil {
				return err
			}
			for _, r := range list {
				spec, err := h.keeper.Decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
				if err != nil {
					return err
				}
				switch s := spec.(type) {
				case *resourcev1.Service:
					stack.Services = append(stack.Services, compose.Item[*resourcev1.Service]{Name: r.Name, Spec: s})
					if err := logDriverOf(ctx, tx, r, stack); err != nil {
						return err
					}
				case *resourcev1.Volume:
					stack.Volumes = append(stack.Volumes, compose.Item[*resourcev1.Volume]{Name: r.Name, Spec: s})
				case *resourcev1.Network:
					stack.Networks = append(stack.Networks, compose.Item[*resourcev1.Network]{Name: r.Name, Spec: s})
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	if name := m.GetService(); name != "" {
		if stack, err = only(stack, name, env.Name); err != nil {
			return nil, authapi.ReasonError(connect.CodeNotFound, err, "not_found")
		}
	}
	out, err := compose.Export(docker.Project(env.ID), stack)
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	return connect.NewResponse(&dockwellv1.ExportComposeResponse{Compose: string(out.File), Omitted: out.Omitted}), nil
}

// variables are the values of an environment's variables, by name. A
// variable's spec is never sealed, and nothing here reads a secret's.
func (h *Handler) variables(ctx context.Context, tx *store.Tx, envID string) (map[string]string, error) {
	list, err := tx.ListResources(ctx, envID, string(variable.VariableKind))
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(list))
	for _, r := range list {
		spec, err := h.keeper.Decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
		if err != nil {
			return nil, err
		}
		if v, ok := spec.(*resourcev1.Variable); ok {
			out[r.Name] = v.GetValue()
		}
	}
	return out, nil
}

// useVariables takes out of a file's environment the values an export
// wrote for the variables a service uses, which are the environment's to
// hold, as the service uses them by reference. A value that differs stays,
// so the driver refuses it as set twice rather than drop what the file
// says. A secret's is never compared: a file that gives one a value is
// refused the same way, whatever it is.
func (h *Handler) useVariables(ctx context.Context, envID string, stack *compose.Stack) error {
	if !slices.ContainsFunc(stack.Services, func(s compose.Item[*resourcev1.Service]) bool { return len(s.Spec.GetVariables()) > 0 }) {
		return nil
	}
	var values map[string]string
	err := h.db.View(ctx, func(tx *store.Tx) (err error) {
		values, err = h.variables(ctx, tx, envID)
		return err
	})
	if err != nil {
		return err
	}
	for _, s := range stack.Services {
		app := s.Spec.GetApp()
		for as, name := range s.Spec.GetVariables() {
			if v, ok := app.GetEnv()[as]; ok && values[name] == v {
				delete(app.Env, as)
			}
		}
		if len(app.GetEnv()) == 0 {
			app.Env = nil
		}
	}
	return nil
}

// logDriverOf notes a service on a server whose Docker logs elsewhere than
// json-file by default, which stays that server's operator's choice.
func logDriverOf(ctx context.Context, tx *store.Tx, r store.Resource, stack *compose.Stack) error {
	on, err := tx.Placement(ctx, r.ID, r.Revision)
	if err != nil {
		return err
	}
	reports, err := tx.ServerReports(ctx)
	if err != nil {
		return err
	}
	for _, server := range on {
		var inv dockwellv1.ServerInventory
		if proto.Unmarshal(reports[server].Inventory, &inv) != nil {
			continue
		}
		if d := inv.GetDockerLogDriver(); d != "" && d != docker.LogDriverJSONFile {
			if stack.LogDrivers == nil {
				stack.LogDrivers = map[string]string{}
			}
			stack.LogDrivers[r.Name] = d
		}
	}
	return nil
}

// only narrows a stack to one service, with the volumes and networks it
// uses.
func only(stack *compose.Stack, name, env string) (*compose.Stack, error) {
	i := slices.IndexFunc(stack.Services, func(s compose.Item[*resourcev1.Service]) bool { return s.Name == name })
	if i < 0 {
		names := make([]string, len(stack.Services))
		for j, s := range stack.Services {
			names[j] = s.Name
		}
		if len(names) == 0 {
			return nil, fmt.Errorf("the environment %s has no services yet, so it has no service %s", env, name)
		}
		return nil, fmt.Errorf("the environment %s has no service %s. Its services are %s", env, name, strings.Join(names, ", "))
	}
	svc := stack.Services[i]
	app := svc.Spec.GetApp()
	out := &compose.Stack{Services: []compose.Item[*resourcev1.Service]{{Name: svc.Name, Spec: proto.CloneOf(svc.Spec)}}, Variables: stack.Variables}
	for _, v := range stack.Volumes {
		if slices.ContainsFunc(app.GetMounts(), func(m *resourcev1.Mount) bool { return m.GetVolume() == v.Name }) {
			out.Volumes = append(out.Volumes, v)
		}
	}
	for _, n := range stack.Networks {
		if slices.Contains(app.GetNetworks(), n.Name) {
			out.Networks = append(out.Networks, n)
		}
	}
	return out, nil
}

func (h *Handler) internal(ctx context.Context, err error) error {
	if errors.Is(err, context.Canceled) {
		return connect.NewError(connect.CodeCanceled, err)
	}
	h.logger.ErrorContext(ctx, "compose call failed", slog.String("error", err.Error()))
	return connect.NewError(connect.CodeInternal, errors.New("the control plane couldn't complete the request; try again, and check its logs if it keeps failing"))
}

// serveNew is the edit that has a DNS provider serve the project an install makes, so
// the route the install makes may publish through it: an admin's, as a provider is
// (#792). Its tokens are left out, so the provider keeps them (dnsprovider.Serving).
func (h *Handler) serveNew(ctx context.Context, org, name, project string) (revision.Edit, error) {
	ref := resource.Ref{Kind: dnsprovider.Kind, Scope: org, Name: name}
	var out revision.Edit
	err := h.db.View(ctx, func(tx *store.Tx) error {
		r, err := tx.GetResource(ctx, string(ref.Kind), org, name)
		if errors.Is(err, store.ErrNotFound) || err == nil && r.Spec == nil {
			return authapi.Invalid(fmt.Errorf("%s isn't a connected DNS provider. Connect it under Integrations, or pick another", name))
		}
		if err != nil {
			return err
		}
		spec, err := h.keeper.Decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
		if err != nil {
			return fmt.Errorf("can't read the DNS provider %s: %w", name, err)
		}
		p, ok := spec.(*resourcev1.DnsProvider)
		if !ok {
			return fmt.Errorf("%s isn't a DNS provider", name)
		}
		if serving := dnsprovider.Serving(p, project); serving != nil {
			out = revision.Edit{Ref: ref, Spec: serving, Base: r.Revision}
		}
		return nil
	})
	var cerr *connect.Error
	if err != nil && !errors.As(err, &cerr) {
		return out, h.internal(ctx, err)
	}
	return out, err
}

// reachNew is the edit that has the connection name reach the project an install
// makes, by the ID the change gives it, beside the projects it reaches already, from
// the revision it reads (ADR 0099).
func (h *Handler) reachNew(ctx context.Context, org, name, project string) (revision.Edit, error) {
	ref := resource.Ref{Kind: connection.Kind, Scope: org, Name: name}
	var out revision.Edit
	err := h.db.View(ctx, func(tx *store.Tx) error {
		r, err := tx.GetResource(ctx, string(ref.Kind), org, name)
		if err != nil {
			return err
		}
		spec, err := h.keeper.Decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
		if err != nil {
			return fmt.Errorf("can't read the connection %s: %w", name, err)
		}
		c, ok := spec.(*resourcev1.ConnectionSpec)
		if !ok {
			return fmt.Errorf("%s isn't a connection", name)
		}
		// The install was offered it as one that reaches no project: if it reaches one
		// now, an admin gave it one since, and widening it would change their choice
		// (slice 2 review, M5).
		if c.GetReach() == resourcev1.ConnectionReach_CONNECTION_REACH_EVERY ||
			c.GetReach() == resourcev1.ConnectionReach_CONNECTION_REACH_PROJECTS && len(c.GetProjects()) > 0 {
			return authapi.ReasonError(connect.CodeFailedPrecondition, fmt.Errorf("the connection %s was given a reach while this install was planned, so nothing was planned. Plan the install again, to take it as it is now", name), "stale")
		}
		c = proto.CloneOf(c)
		c.Reach = resourcev1.ConnectionReach_CONNECTION_REACH_PROJECTS
		if !slices.Contains(c.GetProjects(), project) {
			c.Projects = append(c.Projects, project)
		}
		out = revision.Edit{Ref: ref, Spec: c, Base: r.Revision}
		return nil
	})
	var refused *connect.Error
	if errors.As(err, &refused) {
		return revision.Edit{}, err
	}
	if err != nil {
		return revision.Edit{}, h.internal(ctx, err)
	}
	return out, nil
}
