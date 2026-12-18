// SPDX-License-Identifier: AGPL-3.0-only

// Package place says where an object belongs, by its ID: its project, its
// environment, and whether that environment is protected. Roles are checked
// against it, for every call that names an object, however the object is
// reached (docs/adr/0048-members-as-far-as-one-owner-goes.md,
// docs/adr/0049-roles-and-invites-by-project.md).
package place

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/task"
)

// Place is where an object belongs.
type Place struct {
	// Project is the project's ID, or empty for what belongs to no project:
	// the install.
	Project string
	// Environment is the environment's ID, or empty for what belongs to a
	// whole project, or to the install.
	Environment string
	// Protected is true in a protected environment.
	Protected bool
}

// Install is the place of what belongs to no project, such as a server.
var Install = Place{}

// Caller is who makes a call, as the API read them for it: the person, and the
// grants they hold now, an API token's maker's for a token (ADR 0049). The API
// puts it in each call's context, for the checks after its first gate and for
// internal/revision's check of each item of a change.
type Caller struct {
	UserID string
	Grants []store.Grant
	// TokenID is the API token the call is made with, or empty for a session.
	TokenID string
	// TokenRole is the role that token acts as at most, or empty when it isn't
	// capped; TokenInProjects says it acts in the projects it names alone, not in
	// every project its maker holds (ADR 0071). Grants are narrowed by both already:
	// these say why, for a refusal's words.
	TokenRole       string
	TokenInProjects bool
	TokenExports    bool
	// TokenMetrics is a write token with the metrics grant, which exports
	// metrics; TokenExports, with the logs grant, exports logs.
	TokenMetrics bool
}

type callerKey struct{}

// WithCaller returns ctx carrying c.
func WithCaller(ctx context.Context, c Caller) context.Context {
	return context.WithValue(ctx, callerKey{}, c)
}

// CallerFrom is the caller ctx carries, if any.
func CallerFrom(ctx context.Context) (Caller, bool) {
	c, ok := ctx.Value(callerKey{}).(Caller)
	return c, ok
}

// ErrUnknown is an ID of a kind this package can't place. A call naming one is
// refused, so a new kind of object is closed until it's placed.
var ErrUnknown = errors.New("can't say where this belongs")

// Resource kinds whose IDs say what they are, beside internal/id's: each is a
// resource, placed where its scope is. A destination's scope is the
// organization, so it's the install's, as an alert's rule and channel and a
// catalog's source are. A
// database's user is in its database's environment.
const (
	volumePrefix      = "vol"
	networkPrefix     = "net"
	policyPrefix      = "bpl"
	destinationPrefix = "bds"
	databaseUser      = "dbu"
	databaseLogical   = "dbl"
	catalogSource     = "cts"
	registryLogin     = "rgl"
	dnsProvider       = "dnp"
	certificateID     = "crt"
	signinProvider    = "sip"
	connectionPrefix  = "cnx"
	githubApp         = "gha"
	gitlabConnection  = "glc"
	gitDeployKey      = "gdk"
)

// Named reports an object seen by name on the install, as servers, backup
// destinations, registry logins, sign-in providers, connections, GitHub Apps
// and GitLab connections are, whichever projects name it (ADR 0049, ADR 0098,
// ADR 0099, ADR 0111).
func Named(objectID string) bool {
	prefix, _, _ := strings.Cut(objectID, "_")
	return prefix == id.Server || prefix == destinationPrefix || prefix == registryLogin || prefix == dnsProvider || prefix == certificateID || prefix == signinProvider ||
		prefix == connectionPrefix || prefix == githubApp || prefix == gitlabConnection
}

// Of says where the object with objectID belongs. A change is where each of its
// items is, so it can be in several places; anything else is in one. An ID that
// names nothing is store.ErrNotFound.
func Of(ctx context.Context, tx *store.Tx, objectID string) ([]Place, error) {
	return NewPlacer(tx).Of(ctx, objectID)
}

// Placer places objects with one transaction, reading each environment once,
// for a list whose elements share them.
type Placer struct {
	tx     *store.Tx
	scopes map[string]Place
}

// NewPlacer returns a Placer reading with tx.
func NewPlacer(tx *store.Tx) *Placer { return &Placer{tx: tx, scopes: map[string]Place{}} }

// Of is the package's Of, with what p read before.
func (pl *Placer) Of(ctx context.Context, objectID string) ([]Place, error) {
	tx := pl.tx
	prefix, _, _ := strings.Cut(objectID, "_")
	switch prefix {
	case id.Server, id.Organization:
		return []Place{Install}, nil
	case id.Preview:
		p, err := tx.GetPreview(ctx, objectID)
		if err != nil {
			return nil, err
		}
		if src, serr := pl.scoped(ctx, p.SourceEnvironmentID); serr == nil {
			return []Place{src}, nil
		}
		return []Place{{Project: p.ProjectID, Environment: p.SourceEnvironmentID}}, nil
	case id.Change:
		c, err := tx.GetChange(ctx, objectID)
		if err != nil {
			return nil, err
		}
		// A change can make what its other items live in, such as a new
		// environment, which isn't in the store until it's applied.
		own := make(map[string]*store.ChangeItem, len(c.Items))
		for i := range c.Items {
			own[c.Items[i].ResourceID] = &c.Items[i]
		}
		var out []Place
		for i := range c.Items {
			it := &c.Items[i]
			p, err := pl.itemPlace(ctx, it, own)
			if err != nil {
				return nil, err
			}
			if !slices.Contains(out, p) {
				out = append(out, p)
			}
		}
		return out, nil
	case id.Backup:
		b, err := tx.GetBackup(ctx, objectID)
		if err != nil {
			return nil, err
		}
		p, err := pl.scoped(ctx, b.EnvironmentID)
		return []Place{p}, err
	case id.Build:
		// A build is where its service is, and stays there once the service goes.
		b, err := tx.GetBuild(ctx, objectID)
		if err != nil {
			return nil, err
		}
		p, err := pl.scoped(ctx, b.EnvironmentID)
		return []Place{p}, err
	case id.GitHook:
		registration, err := tx.GitHookRegistration(ctx, objectID)
		if err != nil {
			return nil, err
		}
		app, err := tx.GetResourceByID(ctx, registration.ServiceID)
		if err != nil {
			return nil, err
		}
		if app.Spec == nil {
			// Cleanup once the app is gone belongs to the install.
			return []Place{Install}, nil
		}
		p, err := pl.resourcePlace(ctx, app)
		return []Place{p}, err
	case id.Project, id.Environment, id.Service, id.Variable, id.Secret, id.Route, id.Resource, id.ComposeTemplate,
		volumePrefix, networkPrefix, policyPrefix, destinationPrefix, (task.Type{}).IDPrefix(),
		databaseUser, databaseLogical, catalogSource, registryLogin, dnsProvider, certificateID, signinProvider, connectionPrefix, githubApp, gitlabConnection, gitDeployKey, "drn", id.AlertRule, id.AlertChannel, id.AlertCheck:
		r, err := tx.GetResourceByID(ctx, objectID)
		if err != nil {
			return nil, err
		}
		p, err := pl.resourcePlace(ctx, r)
		return []Place{p}, err
	}
	return nil, fmt.Errorf("%w: %s", ErrUnknown, objectID)
}

// Item is where one of a change's items is, and whether the change took it in
// because it uses a value the change changes, rather than as an edit (ADR 0084).
type Item struct {
	Kind, Scope, Name string
	Follows           bool
	Place             Place
}

// Items are where each of a change's items is.
func (pl *Placer) Items(ctx context.Context, changeID string) ([]Item, error) {
	c, err := pl.tx.GetChange(ctx, changeID)
	if err != nil {
		return nil, err
	}
	own := make(map[string]*store.ChangeItem, len(c.Items))
	for i := range c.Items {
		own[c.Items[i].ResourceID] = &c.Items[i]
	}
	links := forLinks(c.Plan)
	out := make([]Item, 0, len(c.Items))
	for i := range c.Items {
		it := &c.Items[i]
		p, err := pl.itemPlace(ctx, it, own)
		if err != nil {
			return nil, err
		}
		if link, ok := links[[3]string{it.Kind, it.Scope, it.Name}]; ok {
			// Done for an app's link, as a restore of its database alone: it's an edit
			// where the link is, and taken in where the server is (ADR 0084).
			at, err := pl.itemPlace(ctx, &store.ChangeItem{Kind: link[0], Scope: link[1], Name: link[2]}, own)
			if err != nil {
				return nil, err
			}
			out = append(out, Item{Kind: it.Kind, Scope: it.Scope, Name: it.Name, Place: at},
				Item{Kind: it.Kind, Scope: it.Scope, Name: it.Name, Follows: true, Place: p})
			continue
		}
		out = append(out, Item{Kind: it.Kind, Scope: it.Scope, Name: it.Name, Follows: it.Follows, Place: p})
	}
	return out, nil
}

// forLinks are the items of a change's plan done for an app's link, each with that
// link, by kind, scope and name (revision's ResourcePlan.For).
func forLinks(plan []byte) map[[3]string][3]string {
	if !bytes.Contains(plan, []byte(`"For"`)) {
		return nil
	}
	var p struct {
		Resources []struct {
			Ref struct{ Kind, Scope, Name string }
			For *struct{ Kind, Scope, Name string }
		}
	}
	if json.Unmarshal(plan, &p) != nil {
		return nil
	}
	out := map[[3]string][3]string{}
	for _, r := range p.Resources {
		if r.For != nil {
			out[[3]string{r.Ref.Kind, r.Ref.Scope, r.Ref.Name}] = [3]string{r.For.Kind, r.For.Scope, r.For.Name}
		}
	}
	return out
}

// Sides are the places of a change's edits, and of what it took in through a value it
// changes, each once: who may act on it holds the first, and who may read it holds
// one of either (ADR 0084, amending ADR 0049).
func (pl *Placer) Sides(ctx context.Context, changeID string) (edits, takenIn []Place, err error) {
	items, err := pl.Items(ctx, changeID)
	if err != nil {
		return nil, nil, err
	}
	for i := range items {
		side := &edits
		if items[i].Follows {
			side = &takenIn
		}
		if !slices.Contains(*side, items[i].Place) {
			*side = append(*side, items[i].Place)
		}
	}
	return edits, takenIn, nil
}

// itemPlace is where a change's item is: an environment's item is in that
// environment, and anything else is where its scope is, among the change's own
// items first, then in the store.
func (pl *Placer) itemPlace(ctx context.Context, it *store.ChangeItem, own map[string]*store.ChangeItem) (Place, error) {
	switch it.Kind {
	case string(scope.EnvironmentKind):
		return Place{Project: it.Scope, Environment: it.ResourceID, Protected: scope.ProtectedSpec(it.Name, it.Spec)}, nil
	case string(scope.ProjectKind):
		return Place{Project: it.ResourceID}, nil
	}
	if parent, ok := own[it.Scope]; ok && parent != it {
		return pl.itemPlace(ctx, parent, own)
	}
	return pl.scoped(ctx, it.Scope)
}

// resourcePlace is where a resource is: a project or an environment is its
// own place, and anything else is where its scope is.
func (pl *Placer) resourcePlace(ctx context.Context, r store.Resource) (Place, error) {
	switch r.Kind {
	case string(scope.ProjectKind):
		return Place{Project: r.ID}, nil
	case string(scope.EnvironmentKind):
		return Place{Project: r.Scope, Environment: r.ID, Protected: scope.ProtectedSpec(r.Name, r.Spec)}, nil
	}
	return pl.scoped(ctx, r.Scope)
}

// Scope is the place a scope ID makes: an environment's, a project's, or the
// install's for a server or the organization.
func (pl *Placer) Scope(ctx context.Context, scopeID string) (Place, error) {
	return pl.scoped(ctx, scopeID)
}

// scoped is the place a scope ID makes: an environment's, a project's, or the
// install's for a server or the organization.
func (pl *Placer) scoped(ctx context.Context, scopeID string) (Place, error) {
	prefix, _, _ := strings.Cut(scopeID, "_")
	switch prefix {
	case id.Environment:
		if p, ok := pl.scopes[scopeID]; ok {
			return p, nil
		}
		env, err := pl.tx.GetResourceByID(ctx, scopeID)
		if err != nil {
			return Place{}, err
		}
		p := Place{Project: env.Scope, Environment: env.ID, Protected: scope.ProtectedSpec(env.Name, env.Spec)}
		pl.scopes[scopeID] = p
		return p, nil
	case id.Project:
		return Place{Project: scopeID}, nil
	case id.Server, id.Organization, "":
		return Install, nil
	}
	return Place{}, fmt.Errorf("%w: a scope %s", ErrUnknown, scopeID)
}

// Reachable is tree with only the projects the caller ctx carries holds a role in,
// so what resolves a name in it never names another's: the whole tree for an
// admin of the install, and for a call no person makes.
func Reachable(ctx context.Context, tree scope.Tree) scope.Tree {
	caller, ok := CallerFrom(ctx)
	if !ok || store.RoleRank(Holds(caller.Grants, Install)) >= store.RoleRank(store.RoleAdmin) {
		return tree
	}
	out := tree
	out.Projects = nil
	for _, p := range tree.Projects {
		if Holds(caller.Grants, Place{Project: p.ID}) != "" {
			out.Projects = append(out.Projects, p)
		}
	}
	return out
}

// Holds is the role grants give at a place: the highest of a grant on the
// install and one on the place's project. The install's own place counts only
// grants on the install. Empty is none: the place is out of reach.
func Holds(grants []store.Grant, p Place) string {
	best := ""
	for _, g := range grants {
		if g.ProjectID != store.Install && (p.Project == "" || g.ProjectID != p.Project) {
			continue
		}
		if store.RoleRank(g.Role) > store.RoleRank(best) {
			best = g.Role
		}
	}
	return best
}

// Project finds a project by its ID or its name, or ErrNotFound.
func Project(ctx context.Context, tx *store.Tx, ref string) (string, error) {
	if strings.HasPrefix(ref, id.Project+"_") {
		return ref, nil
	}
	all, err := tx.ListKind(ctx, string(scope.ProjectKind))
	if err != nil {
		return "", err
	}
	for i := range all {
		if all[i].Name == ref {
			return all[i].ID, nil
		}
	}
	return "", store.ErrNotFound
}

// Environment finds an environment of a project by its ID or its name, or, with
// none named, the project's only one. It's ErrNotFound for none, and ok false
// when the project has several and none is named.
func Environment(ctx context.Context, tx *store.Tx, projectID, ref string) (Place, bool, error) {
	if strings.HasPrefix(ref, id.Environment+"_") {
		got, err := Of(ctx, tx, ref)
		if err != nil || len(got) != 1 {
			return Place{}, false, err
		}
		return got[0], true, nil
	}
	envs, err := tx.ListResources(ctx, projectID, string(scope.EnvironmentKind))
	if err != nil {
		return Place{}, false, err
	}
	var found []store.Resource
	for i := range envs {
		if ref == "" || envs[i].Name == ref {
			found = append(found, envs[i])
		}
	}
	switch {
	case len(found) == 1:
		p, err := NewPlacer(tx).resourcePlace(ctx, found[0])
		return p, err == nil, err
	case len(found) == 0:
		return Place{}, false, store.ErrNotFound
	}
	return Place{}, false, nil
}

// Found is a place a name was found in, with its project's and environment's
// names, for saying which, and the resource's ID when one was named.
type Found struct {
	Place
	ResourceID                   string
	ProjectName, EnvironmentName string
}

// Find finds what a request names by name without its project, among the
// places reaches lets in, as the API finds it: a service by its name, in an
// environment of that name when env is given, or an environment by its name.
// Places out of reach are passed over, so what it finds says nothing of them.
func Find(ctx context.Context, tx *store.Tx, reaches func(Place) bool, service, env string) ([]Found, error) {
	return findResource(ctx, tx, reaches, serviceKind, service, "", env)
}

// FindTask finds a live task by ID, or by name within the projects reaches
// allows. Project and environment narrow a name, as TaskService does; an ID
// already names one task. Missing and unreachable tasks both find nothing.
func FindTask(ctx context.Context, tx *store.Tx, reaches func(Place) bool, named, project, env string) ([]Found, error) {
	if strings.HasPrefix(named, (task.Type{}).IDPrefix()+"_") {
		r, err := tx.GetResourceByID(ctx, named)
		if err != nil {
			return nil, err
		}
		if r.Kind != string(task.Kind) || r.Spec == nil {
			return nil, store.ErrNotFound
		}
		p, err := NewPlacer(tx).resourcePlace(ctx, r)
		if err != nil {
			return nil, err
		}
		if !reaches(p) {
			return nil, nil
		}
		return []Found{{Place: p, ResourceID: r.ID}}, nil
	}
	return findResource(ctx, tx, reaches, string(task.Kind), named, project, env)
}

// findResource finds an environment, or a live resource of kind in it, within
// reachable projects. It reads no resource specs beyond checking they're live.
func findResource(ctx context.Context, tx *store.Tx, reaches func(Place) bool, kind, named, project, env string) ([]Found, error) {
	tree, err := scope.Load(ctx, tx)
	if err != nil {
		return nil, err
	}
	var out []Found
	for _, p := range tree.Projects {
		if !reaches(Place{Project: p.ID}) || project != "" && project != p.ID && project != p.Name {
			continue
		}
		for _, e := range p.Environments {
			if env != "" && env != e.Name && env != e.ID {
				continue
			}
			var resourceID string
			if named != "" {
				r, err := tx.GetResource(ctx, kind, e.ID, named)
				if errors.Is(err, store.ErrNotFound) || err == nil && r.Spec == nil {
					continue
				}
				if err != nil {
					return nil, err
				}
				resourceID = r.ID
			}
			out = append(out, Found{
				Place:       Place{Project: p.ID, Environment: e.ID, Protected: e.Protected},
				ResourceID:  resourceID,
				ProjectName: p.Name, EnvironmentName: e.Name,
			})
		}
	}
	return out, nil
}

// serviceKind is a service's kind, as internal/resource/service names it.
const serviceKind = "service"
