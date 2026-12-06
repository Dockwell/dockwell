// SPDX-License-Identifier: AGPL-3.0-only

// Package containers serves dockwell.v1.ContainerService: the containers on a
// server that Dockwell didn't make. Each server's agent lists what Docker has as it
// is asked, and only the control plane can tell what of that is its own, as only it
// knows what it runs. See docs/adr/0031-containers-dockwell-didnt-make.md.
package containers

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/gen/dockwell/v1/dockwellv1connect"
	"github.com/dockwell/dockwell/internal/control/agentapi"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/builds"
	"github.com/dockwell/dockwell/internal/control/changes"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/human"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/ingress"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/container"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
)

// callWait bounds a server's answer, as logs does: past it, a person reads why.
const callWait = 15 * time.Second

// Server is a server a request names.
type Server struct {
	ID, Name string
}

// Handler implements ContainerService.
type Handler struct {
	agents  *agentapi.Agents
	changes *changes.Handler
	builds  *builds.Handler
	db      *store.DB
	logger  *slog.Logger
}

var _ dockwellv1connect.ContainerServiceHandler = (*Handler)(nil)

// New returns a handler that lists containers through agents.
func New(agents *agentapi.Agents, ch *changes.Handler, db *store.DB, logger *slog.Logger) *Handler {
	return &Handler{agents: agents, changes: ch, db: db, logger: logger}
}

// AdoptContainer plans taking on a container as a service. It reads what the
// container runs with on its server, and proposes that as the service's spec, which
// keeps the environment in its sensitive field: sealed in the store, and only ever
// said to have changed. The plan goes through the engine like any other, so it is a
// revision, with an undo.
func (h *Handler) AdoptContainer(ctx context.Context, req *connect.Request[dockwellv1.AdoptContainerRequest]) (*connect.Response[dockwellv1.AdoptContainerResponse], error) {
	m := req.Msg
	if m.GetId() == "" {
		return nil, authapi.ReasonError(connect.CodeInvalidArgument, errors.New("name a container, by its name or its full ID"), "invalid")
	}
	expected := m.GetExpectedContainerId()
	if expected != "" && !docker.IsFullID(expected) {
		return nil, authapi.Invalid(errors.New("use the full Engine ID of the reviewed container"))
	}
	s, c, err := h.Find(ctx, m.GetServer(), m.GetId())
	if err != nil {
		return nil, err
	}
	if expected != "" && expected != c.GetId() {
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition, errors.New("this container was replaced. Open the current container and review Take on again"), "container_replaced")
	}
	_, env, err := h.changes.Environment(ctx, m.GetProject(), m.GetEnvironment())
	if err != nil {
		return nil, err
	}
	name := cmp.Or(m.GetService(), ServiceName(c))
	if err := (&service.Driver{}).CheckName(name); err != nil {
		return nil, authapi.Invalid(err)
	}
	// An edit of a service that's there would move it here, so a name is taken while
	// it runs anywhere.
	err = h.db.View(ctx, func(tx *store.Tx) error {
		res, err := tx.GetResource(ctx, string(service.Kind), env.ID, name)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err == nil && res.Spec != nil {
			return authapi.Invalid(fmt.Errorf("there's a service %s in this environment already. Choose another name for this one", name))
		}
		return err
	})
	var refusal *connect.Error
	if errors.As(err, &refusal) {
		return nil, err
	}
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	svc, found, err := h.ReadAs(ctx, s, c, resource.Ref{Kind: service.Kind, Scope: env.ID, Name: name})
	if err != nil {
		return nil, err
	}
	found, guessable := WithoutGuessable(svc.GetApp(), found)
	if why := Refusal(c.GetName(), found); why != "" {
		return nil, authapi.Invalid(fmt.Errorf("%s. It stays as it is, and nothing was taken on. %s", why, Fix(found)))
	}
	if needs := HostAccessNeeded(svc.GetApp()); len(needs) > 0 && !req.Msg.GetHostAccess() {
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition, fmt.Errorf("%s. It stays as it is, and nothing was taken on. Choose host access to take it on with that", HostAccessRefusal(c.GetName(), needs)), "needs_host_access")
	}
	if guessable && !req.Msg.GetGuessablePassword() {
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition, fmt.Errorf("%s. It stays as it is, and nothing was taken on. Choose to take it on as it is, then change it", GuessableRefusal(c.GetName(), container.GuessableKind(svc.GetApp()))), "guessable_password")
	}
	edit := &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: string(service.Kind), Scope: env.ID, Name: name},
		Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Service{Service: svc}},
		Servers:  []string{s.ID},
	}
	notes := []revision.Note{{Reason: "takes_on", Message: fmt.Sprintf(
		"Keeps %s in place with its current state, environment, networks and mounts. A future image change replaces the container and keeps mounted data.", c.GetName())}}
	if p := c.GetComposeProject(); p != "" {
		notes = append(notes, revision.ManagedElsewhere(resource.Elsewhere{Manager: found.Manager, Container: c.GetName(), Project: p, Folder: found.Folder}))
	}
	change, err := h.changes.Propose(ctx, fmt.Sprintf("Take on %s as %s", c.GetName(), name), []*dockwellv1.Edit{edit}, nil, changes.Also{
		Adopts: map[resource.Ref]changes.Adoption{{Kind: service.Kind, Scope: env.ID, Name: name}: {ID: c.GetId(), Name: c.GetName()}},
		Notes:  notes,
	})
	if err != nil {
		return nil, err
	}
	if guessable {
		if err := RecordGuessable(ctx, h.db, change, []resource.Ref{{Kind: service.Kind, Scope: env.ID, Name: name}}); err != nil {
			return nil, h.internal(ctx, err)
		}
	}
	return connect.NewResponse(&dockwellv1.AdoptContainerResponse{Change: change}), nil
}

// Refusal says why a container can't be taken on as it was read, or nothing if it
// can. It names a value of its environment by the variable alone, and starts with a
// word of its own, as a sentence can't capitalise a name.
func Refusal(name string, a resource.Adoption) string {
	var why []string
	if len(a.Refused) > 0 {
		why = append(why, fmt.Sprintf("the container %s runs with %s, which a service can't hold yet, so changing its image would drop %s without a word", name, human.List(a.Refused), itOrThem(len(a.Refused))))
	}
	if a.Invalid != "" {
		why = append(why, fmt.Sprintf("the container %s can't be a service as it runs: %s", name, a.Invalid))
	}
	if len(a.Shows) > 0 {
		why = append(why, fmt.Sprintf("the container %s holds %s, so a plan would show %s to anyone who can read plans", name, human.List(a.Shows), itOrThem(len(a.Shows))))
	}
	if len(a.LeanedOn) > 0 {
		why = append(why, fmt.Sprintf("the container %s can't be replaced while others depend on it: %s, so a new container would cut that off", name, human.List(a.LeanedOn)))
	}
	for _, l := range a.LinkAliases {
		why = append(why, fmt.Sprintf("the container %s reaches %s as %s through a link, which only a Compose project taken on whole, with %s, can keep", name, l.Container, l.Alias, l.Container))
	}
	return strings.Join(why, ". ")
}

func itOrThem(n int) string {
	if n == 1 {
		return "it"
	}
	return "them"
}

// HostAccessNeeded is the host access app needs that a person chooses before it's
// taken on (ADR 0097), each in a few words: a device by its path, the GPUs, a
// security option, the server's processes. Its sysctls are its own namespaces',
// which reach nothing of the server.
func HostAccessNeeded(app *resourcev1.Container) []string {
	var out []string
	access := container.ServiceAccess(app)
	for i := range access {
		a := &access[i]
		switch a.Kind { //nolint:exhaustive // only what a person chooses here, the rest a plan gates as ever
		case resource.AccessDevice, resource.AccessSecurityOption:
			out = append(out, a.Path)
		case resource.AccessGPUs:
			switch {
			case a.Path == "all":
				out = append(out, "all GPUs")
			case strings.Trim(a.Path, "0123456789") == "":
				out = append(out, a.Path+" GPUs")
			default:
				out = append(out, "GPUs "+a.Path)
			}
		case resource.AccessHostProcesses:
			out = append(out, "the server's processes")
		case resource.AccessPath, resource.AccessDocker:
			// A server path a container may mount only where a person chose it,
			// the whole of / among them, which holds Docker's socket (ADR 0097,
			// "Server paths a person chooses").
			if container.ChoiceOnlyPath(a.Path) {
				out = append(out, a.Path)
			}
		}
	}
	return out
}

// GuessableRefusal says a container's secret is one of its own names, which a
// person hasn't chosen to take on as it is (ADR 0096). It says what kind of secret
// and no more: not which, nor which name.
func GuessableRefusal(name string, kind container.Guessable) string {
	return fmt.Sprintf("the container %s's %s is one of its own names, which anyone can guess, so it's taken on as it is only where you choose it", name, guessableWords[kind])
}

// guessableWords say what a guessable secret is.
var guessableWords = map[container.Guessable]string{
	container.GuessableDatabasePassword: "database password",
	container.GuessablePasswordKind:     "password",
	container.GuessableKey:              "key",
}

// GuessableProto is the API's word for what a guessable secret is.
func GuessableProto(kind container.Guessable) dockwellv1.GuessableSecret {
	switch kind {
	case container.GuessableDatabasePassword:
		return dockwellv1.GuessableSecret_GUESSABLE_SECRET_DATABASE_PASSWORD
	case container.GuessablePasswordKind:
		return dockwellv1.GuessableSecret_GUESSABLE_SECRET_PASSWORD
	case container.GuessableKey:
		return dockwellv1.GuessableSecret_GUESSABLE_SECRET_KEY
	case container.GuessableNone:
	}
	return dockwellv1.GuessableSecret_GUESSABLE_SECRET_UNSPECIFIED
}

// WithoutGuessable is found without what it shows of app's database password where
// that's one of its own names (container.GuessableShows), which is a person's choice
// rather than a refusal, and whether there was any.
func WithoutGuessable(app *resourcev1.Container, found resource.Adoption) (resource.Adoption, bool) {
	guess := container.GuessableShows(app)
	if len(guess) == 0 {
		return found, false
	}
	found.Shows = slices.DeleteFunc(slices.Clone(found.Shows), func(s string) bool { return slices.Contains(guess, s) })
	return found, true
}

// ActionGuessablePassword is Activity's word for a person's choice to take on an
// app whose database password is one of its own names, as it is (ADR 0096). Its
// target is the service the plan takes on, and its detail the change.
const ActionGuessablePassword = "service.take_on_guessable_password"

// RecordGuessable puts on Activity that the caller chose to take on the services of
// change named in chosen as they are, their database password one of their own
// names: one event each, by the service's ID in the plan.
func RecordGuessable(ctx context.Context, db *store.DB, change *dockwellv1.Change, chosen []resource.Ref) error {
	if len(chosen) == 0 || change == nil {
		return nil
	}
	p, _ := authapi.PrincipalFrom(ctx)
	client, _ := authapi.ClientFrom(ctx)
	detail, err := json.Marshal(map[string]string{"change": change.GetId()})
	if err != nil {
		return err
	}
	now := time.Now()
	return db.Update(ctx, func(tx *store.Tx) error {
		for _, r := range change.GetPlan().GetResources() {
			ref := r.GetResource()
			if !slices.Contains(chosen, resource.Ref{Kind: resource.Kind(ref.GetKind()), Scope: ref.GetScope(), Name: ref.GetName()}) {
				continue
			}
			if err := tx.RecordEvent(ctx, store.Event{
				ID: id.New(id.Event), At: now, Actor: p.Actor(), Action: ActionGuessablePassword,
				Target: r.GetId(), Detail: string(detail), Surface: client.Surface(p),
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

// HostAccessRefusal says a container needs host access a person hasn't chosen.
func HostAccessRefusal(name string, needs []string) string {
	return fmt.Sprintf("the container %s needs host access, %s, which is taken on only where you choose it", name, human.List(needs))
}

// Fix says what to do about what Refusal said of a.
func Fix(a resource.Adoption) string {
	n := len(a.Refused) + len(a.Shows) + len(a.LeanedOn) + len(a.LinkAliases)
	if a.Invalid != "" {
		n++
	}
	if n == 1 {
		return "Make it again without that, then take it on, or leave it outside Dockwell"
	}
	return "Make it again without those, then take it on, or leave it outside Dockwell"
}

// ReadAs asks a server what a container would be as the service ref, and what would
// stop it being taken on, which Refusal says.
func (h *Handler) ReadAs(ctx context.Context, s Server, c *dockwellv1.ServerContainer, ref resource.Ref) (*resourcev1.Service, resource.Adoption, error) {
	session, ok := h.agents.SessionPastMove(ctx, s.ID, agentapi.MoveGrace)
	if !ok {
		return nil, resource.Adoption{}, notConnected(s)
	}
	ctx, cancel := context.WithTimeout(ctx, callWait)
	defer cancel()
	found, err := session.Adoption(ctx, c.GetId(), ref)
	if err != nil {
		var se *resource.ServerError
		if errors.As(err, &se) {
			err = se.Err
		}
		return nil, resource.Adoption{}, authapi.ReasonError(connect.CodeUnavailable, fmt.Errorf("%s can't read %s now: %w", s.Name, c.GetName(), err), authapi.ReasonUnavailable)
	}
	svc, ok := found.Spec.(*resourcev1.Service)
	if !ok {
		return nil, resource.Adoption{}, h.internal(ctx, fmt.Errorf("an agent read %s as %T", c.GetName(), found.Spec))
	}
	// An agent from before labels were looked through says nothing of one that holds
	// a credential, so the control plane looks too: a plan never shows a password hash.
	found.Shows = append(found.Shows, container.CredentialLabels(svc.GetApp())...)
	slices.Sort(found.Shows)
	found.Shows = slices.Compact(found.Shows)
	return svc, found, nil
}

// Running is what a server runs, read once: every container, and of those the ones
// Dockwell didn't make. A caller that reads several projects reads the server once.
type Running struct {
	Server Server
	All    []*dockwellv1.ServerContainer
	Others []*dockwellv1.ServerContainer
}

// ReadRunning reads what serverName runs.
func (h *Handler) ReadRunning(ctx context.Context, serverName string) (*Running, error) {
	s, err := h.server(ctx, serverName)
	if err != nil {
		return nil, err
	}
	found, err := h.read(ctx, s, "")
	if err != nil {
		return nil, err
	}
	others, _, err := h.others(ctx, found.GetContainers())
	if err != nil {
		return nil, err
	}
	return &Running{Server: s, All: found.GetContainers(), Others: others}, nil
}

// InProject is the containers of the Compose project, of those Dockwell didn't make.
func (r *Running) InProject(project string) ([]*dockwellv1.ServerContainer, error) {
	in := slices.DeleteFunc(slices.Clone(r.Others), func(c *dockwellv1.ServerContainer) bool { return c.GetComposeProject() != project || c.GetOneOff() })
	if len(in) == 0 {
		return nil, authapi.ReasonError(connect.CodeNotFound, fmt.Errorf("%s has no Compose project %s among the containers Dockwell didn't make. See what's there with dockwell containers list --server %s", r.Server.Name, project, r.Server.Name), "not_found")
	}
	slices.SortFunc(in, func(a, b *dockwellv1.ServerContainer) int { return cmp.Compare(a.GetName(), b.GetName()) })
	return in, nil
}

// RunsAs is the Compose project Dockwell runs the container called name in, which
// is its environment's: a container taken on keeps its name. It's "" for one
// Dockwell doesn't run, or that isn't there.
func (r *Running) RunsAs(name string) string {
	for _, c := range r.All {
		if c.GetName() == name && !slices.Contains(r.Others, c) {
			return c.GetComposeProject()
		}
	}
	return ""
}

// InProject lists what a Compose project has on a server that Dockwell didn't make,
// by name. A one-off is no service of it, so it isn't there.
func (h *Handler) InProject(ctx context.Context, serverName, project string) (Server, []*dockwellv1.ServerContainer, error) {
	r, err := h.ReadRunning(ctx, serverName)
	if err != nil {
		return Server{}, nil, err
	}
	in, err := r.InProject(project)
	return r.Server, in, err
}

// ServiceName is what a service that takes a container on is called unless someone
// says: its Compose service, or its own name, written as a service's name is.
func ServiceName(c *dockwellv1.ServerContainer) string {
	return Label(cmp.Or(c.GetComposeService(), c.GetName()))
}

// Label writes a name Docker takes as one a service or a project takes, which
// goes in a URL.
func Label(name string) string {
	out := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
			return r
		case r == '_', r == '.':
			return '-'
		}
		return -1
	}, strings.ToLower(name))
	out = strings.Trim(out, "-")
	if out == "" || out[0] < 'a' {
		out = "app-" + out
	}
	return strings.TrimRight(out[:min(len(out), 63)], "-")
}

func notConnected(s Server) error {
	return authapi.ReasonError(connect.CodeUnavailable, fmt.Errorf("the agent on %s isn't connected, so what Docker runs there can't be read now. Its containers keep running. Check the server; this works again when its agent reconnects", s.Name), authapi.ReasonUnavailable)
}

// ListContainers returns the containers on a server that Dockwell didn't make.
func (h *Handler) ListContainers(ctx context.Context, req *connect.Request[dockwellv1.ListContainersRequest]) (*connect.Response[dockwellv1.ListContainersResponse], error) {
	s, err := h.server(ctx, req.Msg.GetServer())
	if err != nil {
		return nil, err
	}
	found, err := h.read(ctx, s, "")
	if err != nil {
		return nil, err
	}
	others, own, err := h.others(ctx, found.GetContainers())
	if err != nil {
		return nil, err
	}
	slices.SortFunc(others, func(a, b *dockwellv1.ServerContainer) int { return cmp.Compare(a.GetName(), b.GetName()) })
	return connect.NewResponse(&dockwellv1.ListContainersResponse{
		Containers: others, OwnContainers: own + found.GetIngress(), Unlisted: found.GetUnlisted(),
	}), nil
}

// Find returns a container Dockwell didn't make, by its server and its name or full
// ID. What Dockwell runs is read through its service, so a container of one is
// refused, saying so: this is the one way to a container that goes by no service.
func (h *Handler) Find(ctx context.Context, serverName, name string) (Server, *dockwellv1.ServerContainer, error) {
	s, err := h.server(ctx, serverName)
	if err != nil {
		return Server{}, nil, err
	}
	found, err := h.read(ctx, s, name)
	if err != nil {
		return Server{}, nil, err
	}
	if found.GetIngress() > 0 {
		return Server{}, nil, authapi.ReasonError(connect.CodeNotFound, fmt.Errorf("%s belongs to Dockwell's ingress on %s, so it can't be managed as an external container. Read the ingress log with dockwell logs read %s --server %s", name, s.Name, ingress.ContainerName, s.Name), "not_found")
	}
	if len(found.GetContainers()) == 0 {
		return Server{}, nil, authapi.ReasonError(connect.CodeNotFound, fmt.Errorf("there's no container %s on %s. See what's there with dockwell containers list --server %s", name, s.Name, s.Name), "not_found")
	}
	others, _, err := h.others(ctx, found.GetContainers())
	if err != nil {
		return Server{}, nil, err
	}
	if len(others) == 0 {
		c := found.GetContainers()[0]
		return Server{}, nil, authapi.ReasonError(connect.CodeNotFound, fmt.Errorf("%s is the container of %s, which Dockwell runs. Read its logs with dockwell logs read %s", c.GetName(), c.GetComposeService(), c.GetComposeService()), "not_found")
	}
	return s, others[0], nil
}

// FindIngressLog resolves only Dockwell's own ingress container, for LogService.
func (h *Handler) FindIngressLog(ctx context.Context, serverName string) (Server, string, error) {
	s, err := h.server(ctx, serverName)
	if err != nil {
		return Server{}, "", err
	}
	found, err := h.read(ctx, s, ingress.ContainerName)
	if err != nil {
		return Server{}, "", err
	}
	if found.GetIngressId() == "" {
		if len(found.GetContainers()) != 0 {
			return s, "", nil // an ordinary container happens to have the ingress name
		}
		if found.GetIngress() > 0 {
			return Server{}, "", authapi.ReasonError(connect.CodeFailedPrecondition,
				fmt.Errorf("%s's agent needs an update before it can show the ingress log", s.Name), "agent_outdated")
		}
		return Server{}, "", authapi.ReasonError(connect.CodeNotFound,
			fmt.Errorf("there's no ingress container on %s yet", s.Name), "not_found")
	}
	return s, found.GetIngressId(), nil
}

// server finds the server a request names, or the only one there is.
func (h *Handler) server(ctx context.Context, name string) (Server, error) {
	var servers []store.Server
	err := h.db.View(ctx, func(tx *store.Tx) error {
		var err error
		servers, err = tx.ListServers(ctx)
		return err
	})
	if err != nil {
		return Server{}, h.internal(ctx, err)
	}
	if name == "" {
		switch len(servers) {
		case 0:
			return Server{}, authapi.ReasonError(connect.CodeNotFound, errors.New("there's no server yet. Add one first"), "not_found")
		case 1:
			return Server{ID: servers[0].ID, Name: servers[0].Name}, nil
		}
		options := make([]string, len(servers))
		for i := range servers {
			options[i] = servers[i].Name
		}
		choice := &scope.ChoiceError{Level: scope.ServerLevel, Options: options}
		cerr := authapi.ReasonError(connect.CodeInvalidArgument, choice, "choice")
		if d, err := connect.NewErrorDetail(&dockwellv1.Choice{Level: string(choice.Level), Options: options, Field: "server"}); err == nil {
			cerr.AddDetail(d)
		}
		return Server{}, cerr
	}
	for i := range servers {
		if servers[i].ID == name || servers[i].Name == name {
			return Server{ID: servers[i].ID, Name: servers[i].Name}, nil
		}
	}
	return Server{}, authapi.ReasonError(connect.CodeNotFound, fmt.Errorf("there's no server %s in the fleet. Check its name with dockwell servers list", name), "not_found")
}

// read asks a server what Docker lists: every container, or the one named.
func (h *Handler) read(ctx context.Context, s Server, name string) (*agentv1.ContainersResult, error) {
	session, ok := h.agents.SessionPastMove(ctx, s.ID, agentapi.MoveGrace)
	if !ok {
		return nil, notConnected(s)
	}
	ctx, cancel := context.WithTimeout(ctx, callWait)
	defer cancel()
	found, err := session.Containers(ctx, name)
	if err != nil {
		var se *resource.ServerError
		if errors.As(err, &se) {
			err = se.Err
		}
		return nil, authapi.ReasonError(connect.CodeUnavailable, fmt.Errorf("%s can't list its containers now: %w", s.Name, err), authapi.ReasonUnavailable)
	}
	return found, nil
}

// others takes Dockwell's own out of a list, and says how many that was. A container
// is its own when a service or a container of that name was ever managed in the
// container's Compose project: then its service's page shows it, under the labels
// that make it that service's everywhere else in Dockwell. Going by the labels
// alone would hide what another Dockwell left behind, or what someone runs under a
// project of Dockwell's with a service it has never heard of. A one-off from docker
// compose run is no service's, whatever its project.
func (h *Handler) others(ctx context.Context, list []*dockwellv1.ServerContainer) ([]*dockwellv1.ServerContainer, int32, error) {
	known, err := h.managedContainers(ctx, list)
	if err != nil || len(known) == 0 {
		return list, 0, err
	}
	var own int32
	others := make([]*dockwellv1.ServerContainer, 0, len(list))
	for _, c := range list {
		if mayBeOwn(c) && known[c.GetComposeProject()+"/"+c.GetComposeService()] != nil {
			own++
			continue
		}
		others = append(others, c)
	}
	return others, own, nil
}

func (h *Handler) managedContainers(ctx context.Context, list []*dockwellv1.ServerContainer) (map[string]*dockwellv1.ResourceRef, error) {
	if !slices.ContainsFunc(list, mayBeOwn) {
		return nil, nil
	}
	known := map[string]*dockwellv1.ResourceRef{}
	err := h.db.View(ctx, func(tx *store.Tx) error {
		for _, kind := range []resource.Kind{container.Kind, service.Kind} {
			names, err := tx.EverManaged(ctx, string(kind))
			if err != nil {
				return err
			}
			for _, n := range names {
				known[docker.Project(n.Scope)+"/"+n.Name] = &dockwellv1.ResourceRef{Kind: string(kind), Name: n.Name, Scope: n.Scope}
			}
		}
		return nil
	})
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	return known, nil
}

// mayBeOwn says a container is a service of a Compose project, which is what
// Dockwell runs everything as.
func mayBeOwn(c *dockwellv1.ServerContainer) bool {
	return !c.GetOneOff() && c.GetComposeProject() != "" && c.GetComposeService() != ""
}

func (h *Handler) internal(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return connect.NewError(connect.CodeCanceled, ctx.Err())
	}
	h.logger.ErrorContext(ctx, "can't read which containers are Dockwell's own", slog.String("error", err.Error()))
	return connect.NewError(connect.CodeInternal, errors.New("the control plane couldn't read its state; try again, and check its logs if it keeps failing"))
}
