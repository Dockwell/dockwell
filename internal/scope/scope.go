// SPDX-License-Identifier: AGPL-3.0-only

// Package scope is where things live: the organization, its projects, and
// their environments. Projects and environments are kinds in the resource
// model, with specs and revisions, so making or deleting one is a change
// with a plan like any other. They apply on the control plane alone.
//
// It also holds the rule that keeps them out of sight (PRD principle 4):
// an install starts with one organization, a project named "default" and
// its environment "production", and a surface shows a level only once it
// offers a choice. Shown says which levels to show; Resolve says what a
// request that leaves a level out means. See
// docs/adr/0014-object-model-and-store.md.
package scope

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/human"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/labels"
	"github.com/dockwell/dockwell/internal/registry"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/fleetloss"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/website"
)

// Kinds.
const (
	ProjectKind     resource.Kind = "project"
	EnvironmentKind resource.Kind = "environment"
)

// The hidden defaults an install starts with.
const (
	DefaultOrganization = "default"
	DefaultProject      = "default"
	DefaultEnvironment  = "production"
)

// Types returns the types that every control-plane registry needs.
func Types() []resource.Type {
	return []resource.Type{ProjectType{}, EnvironmentType{}, fleetloss.Type{}}
}

// ProjectType is the project kind. Projects live in the organization.
type ProjectType struct{}

// Kind returns "project".
func (ProjectType) Kind() resource.Kind { return ProjectKind }

// Level is the organization.
func (ProjectType) Level() resource.Level { return resource.LevelOrganization }

// IDPrefix is "prj".
func (ProjectType) IDPrefix() string { return id.Project }

// New returns an empty Project.
func (ProjectType) New() proto.Message { return &resourcev1.Project{} }

// Validate trims the display name, and checks what a website serves.
func (ProjectType) Validate(spec proto.Message) error {
	p := spec.(*resourcev1.Project)
	p.DisplayName = strings.TrimSpace(p.GetDisplayName())
	if selector := p.GetBuildServer().GetSelector(); selector != "" {
		if _, err := labels.ParseSelector(selector); err != nil {
			return fmt.Errorf("choose a build server label selector such as role:builder: %w", err)
		}
	}
	if build := p.GetBuildRegistry(); build.GetRepository() != "" || build.GetLogin() != "" {
		r, err := registry.Parse(build.GetRepository())
		if err != nil || r.Name() != build.GetRepository() || build.GetLogin() == "" {
			return errors.New("choose a private build registry repository without a tag, such as registry.example.com/team/images, and a saved login")
		}
	}
	if p.GetWebsite() != nil {
		return website.Check(p.GetWebsite())
	}
	return nil
}

// Keep holds on to what a project is pinned to, and what it serves as a website, as
// an edit replaces a whole spec and no one renaming a project means to forget where
// it came from or what it is.
func (ProjectType) Keep(current, desired proto.Message) (resource.Kept, error) {
	d, c := desired.(*resourcev1.Project), current.(*resourcev1.Project)
	if d.GetCatalog() == nil {
		d.Catalog = c.GetCatalog()
	}
	if d.GetWebsite() == nil {
		d.Website = c.GetWebsite()
	}
	if d.BuildServer == nil {
		d.BuildServer = c.GetBuildServer()
	} else if d.BuildServer.GetServer() == "" && d.BuildServer.GetSelector() == "" {
		d.BuildServer = nil
	}
	if d.BuildRegistry == nil {
		d.BuildRegistry = c.GetBuildRegistry()
	} else if d.BuildRegistry.GetRepository() == "" && d.BuildRegistry.GetLogin() == "" {
		d.BuildRegistry = nil
	}
	return resource.Kept{}, nil
}

// CheckInChange keeps what a website serves in step with what serves it: a change
// to Project.website comes with the route WebsiteService writes for it, so a plain
// edit of the project can't leave it saying one thing while its web server runs
// another.
func (ProjectType) CheckInChange(current, desired proto.Message, others []resource.Ref) error {
	var was *resourcev1.Website
	if c, ok := current.(*resourcev1.Project); ok {
		was = c.GetWebsite()
	}
	d, _ := desired.(*resourcev1.Project)
	if proto.Equal(was, d.GetWebsite()) {
		return nil
	}
	for _, r := range others {
		if r.Kind == routeKind && r.Name == website.RouteName {
			return nil
		}
	}
	return errors.New("what a website serves changes through Websites, or dockwell websites update, which writes its route and web server with it. Leave website out of the project's edit to keep what it serves")
}

// routeKind is the route kind, which this package can't import.
const routeKind resource.Kind = "route"

// CheckName requires a DNS label, fit for URLs and the CLI.
func (ProjectType) CheckName(name string) error { return resource.CheckLabel("project", name, "shop") }

// EnvironmentType is the environment kind. Environments live in a project.
type EnvironmentType struct{}

// Kind returns "environment".
func (EnvironmentType) Kind() resource.Kind { return EnvironmentKind }

// Level is the project.
func (EnvironmentType) Level() resource.Level { return resource.LevelProject }

// IDPrefix is "env".
func (EnvironmentType) IDPrefix() string { return id.Environment }

// New returns an empty Environment.
func (EnvironmentType) New() proto.Message { return &resourcev1.Environment{} }

// Validate trims the display name and checks preview rules and protection.
func (EnvironmentType) Validate(spec proto.Message) error {
	e := spec.(*resourcev1.Environment)
	e.DisplayName = strings.TrimSpace(e.GetDisplayName())
	if e.GetPreview() != nil && e.GetProtection() == resourcev1.Protection_PROTECTION_PROTECTED {
		return errors.New("a preview environment is always open and cannot be protected")
	}
	if p := e.GetPreviews(); p != nil {
		p.Zone = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(p.GetZone())), ".")
		p.Server = strings.TrimSpace(p.GetServer())
		p.DnsProvider = strings.TrimSpace(p.GetDnsProvider())
		if p.GetEnabled() {
			if p.GetServer() == "" {
				return errors.New("preview rules need a preview server. Choose a server for previews")
			}
			if p.GetZone() == "" {
				return errors.New("preview rules need a dedicated preview zone, such as preview.example.com")
			}
			if p.GetZone() == "sslip.io" || strings.HasSuffix(p.GetZone(), ".sslip.io") {
				return errors.New("previews cannot use free test addresses under sslip.io because other apps share that domain. Connect a DNS provider and choose a dedicated preview zone")
			}
			if strings.Contains(p.GetZone(), "*") || !strings.Contains(p.GetZone(), ".") || len(p.GetZone()) > 200 {
				return fmt.Errorf("%q is not a valid preview zone. Use a domain such as preview.example.com", p.GetZone())
			}
		}
		if p.GetTtlDays() > 30 {
			return fmt.Errorf("preview time to live must be between 1 and 30 days, not %d", p.GetTtlDays())
		}
		if idle := p.GetSleepAfter(); idle != "" && idle != "off" {
			d, err := time.ParseDuration(idle)
			if err != nil || d < 10*time.Minute || d > 24*time.Hour {
				return errors.New("choose an idle time between 10 minutes and 24 hours, or off")
			}
		}
		if p.GetMemoryGib() > 32 {
			return errors.New("choose a preview memory allocation between 1 and 32 GiB")
		}
		if p.GetMaxPreviews() > 20 {
			return fmt.Errorf("preview limit must be between 1 and 20 per project, not %d", p.GetMaxPreviews())
		}
	}
	return nil
}

// DefaultNew writes a new environment's protection when its edit leaves it
// out: protected for production, open for any other (ADR 0049).
func (EnvironmentType) DefaultNew(ref resource.Ref, spec proto.Message) {
	e := spec.(*resourcev1.Environment)
	if e.GetPreview() != nil {
		e.Protection = resourcev1.Protection_PROTECTION_OPEN
		return
	}
	if e.GetProtection() == resourcev1.Protection_PROTECTION_UNSPECIFIED {
		e.Protection = DefaultProtection(ref.Name)
	}
}

// Keep keeps an environment's protection, engine-written preview provenance, and
// preview rules when an edit leaves them out, so an edit of its display name
// alone doesn't clear them.
func (EnvironmentType) Keep(current, desired proto.Message) (resource.Kept, error) {
	c, d := current.(*resourcev1.Environment), desired.(*resourcev1.Environment)
	if d.GetProtection() == resourcev1.Protection_PROTECTION_UNSPECIFIED {
		d.Protection = c.GetProtection()
	}
	if d.Preview == nil && c.GetPreview() != nil {
		d.Preview = proto.CloneOf(c.GetPreview())
	}
	if d.Previews == nil && c.GetPreviews() != nil {
		d.Previews = proto.CloneOf(c.GetPreviews())
	}
	return resource.Kept{}, nil
}

// DefaultProtection is the protection an environment named name is made with:
// protected for production, open for any other (ADR 0049).
func DefaultProtection(name string) resourcev1.Protection {
	if name == DefaultEnvironment {
		return resourcev1.Protection_PROTECTION_PROTECTED
	}
	return resourcev1.Protection_PROTECTION_OPEN
}

// Protected says whether an environment named name, with spec, is protected:
// as its spec says, or, for one from before protection was written, by its
// name. A spec that can't be read counts as protected.
func Protected(name string, spec *resourcev1.Environment) bool {
	switch spec.GetProtection() {
	case resourcev1.Protection_PROTECTION_PROTECTED:
		return true
	case resourcev1.Protection_PROTECTION_OPEN:
		return false
	case resourcev1.Protection_PROTECTION_UNSPECIFIED:
	}
	return DefaultProtection(name) == resourcev1.Protection_PROTECTION_PROTECTED
}

// ProtectedSpec is Protected for an environment's spec as the store keeps it.
func ProtectedSpec(name string, spec []byte) bool {
	e := &resourcev1.Environment{}
	if err := proto.Unmarshal(spec, e); err != nil {
		return true
	}
	return Protected(name, e)
}

// CheckName requires a DNS label, fit for URLs and the CLI.
func (EnvironmentType) CheckName(name string) error {
	return resource.CheckLabel("environment", name, "staging")
}

// Tree is the organization with its live projects and their environments.
type Tree struct {
	Organization store.Organization
	Projects     []Project // by name
}

// Project is a live project.
type Project struct {
	ID          string
	Name        string
	DisplayName string
	// Environments are its live environments, by name. A project always
	// has at least one.
	Environments []Environment
}

// Environment is a live environment.
type Environment struct {
	ID          string
	Name        string
	DisplayName string
	Project     string // the project's ID
	// Protected says a developer's change here waits for an admin (ADR 0049).
	Protected bool
}

// Load reads the organization's projects and environments.
func Load(ctx context.Context, tx *store.Tx) (Tree, error) {
	org, err := tx.Organization(ctx)
	if err != nil {
		return Tree{}, err
	}
	t := Tree{Organization: org}
	projects, err := tx.ListResources(ctx, org.ID, string(ProjectKind))
	if err != nil {
		return Tree{}, err
	}
	for _, r := range projects {
		var spec resourcev1.Project
		if err := proto.Unmarshal(r.Spec, &spec); err != nil {
			return Tree{}, fmt.Errorf("can't read project %s: %w", r.Name, err)
		}
		p := Project{ID: r.ID, Name: r.Name, DisplayName: spec.GetDisplayName()}
		envs, err := tx.ListResources(ctx, r.ID, string(EnvironmentKind))
		if err != nil {
			return Tree{}, err
		}
		for _, e := range envs {
			var spec resourcev1.Environment
			if err := proto.Unmarshal(e.Spec, &spec); err != nil {
				return Tree{}, fmt.Errorf("can't read environment %s: %w", e.Name, err)
			}
			p.Environments = append(p.Environments, Environment{ID: e.ID, Name: e.Name, DisplayName: spec.GetDisplayName(), Project: r.ID, Protected: Protected(e.Name, &spec)})
		}
		t.Projects = append(t.Projects, p)
	}
	return t, nil
}

// Shown says which levels of the scope a surface shows: the scope bar in
// the panel, columns and filters in lists, and flags and output in the
// CLI. A level shows once it offers a choice, and hides again when it
// stops offering one:
//   - the organization, once a person can reach two (not before
//     federation, so never yet);
//   - the project, once the organization has two live projects;
//   - the environment, once the project in view has two live
//     environments, or, in a view across projects, once any project has.
//
// Deleted projects and environments don't count, and nor do names: a
// renamed default is still the only one. Requests follow the same rule
// (see Resolve), so a level that isn't shown is never asked for.
type Shown struct {
	Organization bool
	Project      bool
	Environment  bool
}

// Shown returns which levels to show for the project named by ID or name,
// or across all projects when project is empty.
func (t Tree) Shown(project string) Shown {
	s := Shown{Project: len(t.Projects) > 1}
	for _, p := range t.Projects {
		if project == "" || p.ID == project || p.Name == project {
			s.Environment = s.Environment || len(p.Environments) > 1
		}
	}
	return s
}

// ErrNotFound means a request named a project, environment or server that
// doesn't exist.
var ErrNotFound = errors.New("no such scope")

// ServerLevel is the level a ChoiceError names when a request leaves out
// which server a host-level resource, such as a firewall rule, lives on,
// and there are several.
const ServerLevel resource.Kind = "server"

// ChoiceError means a request left out a level that offers a choice. It
// names the level and the options, so a surface can ask which.
type ChoiceError struct {
	Level   resource.Kind // ProjectKind, EnvironmentKind or ServerLevel
	Project string        // the project's name, for an environment
	Options []string      // names
}

func (e *ChoiceError) Error() string {
	switch e.Level {
	case EnvironmentKind:
		return fmt.Sprintf("project %s has %d environments, %s, so say which one you mean", e.Project, len(e.Options), human.List(e.Options))
	case ServerLevel:
		return fmt.Sprintf("there are %d servers, %s, so say which one you mean", len(e.Options), human.List(e.Options))
	}
	return fmt.Sprintf("this organization has %d projects, %s, so say which one you mean", len(e.Options), human.List(e.Options))
}

// Resolve finds the environment a request means, from a project and an
// environment, each given by name or ID. A level left empty means the only
// one there is; once there are several, leaving it out is a *ChoiceError.
// An environment given by ID needs no project.
func (t Tree) Resolve(project, environment string) (Project, Environment, error) {
	if strings.HasPrefix(environment, id.Environment+"_") {
		for _, p := range t.Projects {
			for _, e := range p.Environments {
				if e.ID == environment && (project == "" || project == p.ID || project == p.Name) {
					return p, e, nil
				}
			}
		}
		return Project{}, Environment{}, fault.New(ErrNotFound, "there's no environment %s%s", environment, inProject(project))
	}
	p, err := t.Project(project)
	if err != nil {
		return Project{}, Environment{}, err
	}
	if environment == "" {
		if len(p.Environments) == 1 {
			return p, p.Environments[0], nil
		}
		return Project{}, Environment{}, &ChoiceError{Level: EnvironmentKind, Project: p.Name, Options: names(p.Environments)}
	}
	for _, e := range p.Environments {
		if e.ID == environment || e.Name == environment {
			return p, e, nil
		}
	}
	return Project{}, Environment{}, fault.New(ErrNotFound, "project %s has no environment %s. Its environments are %s",
		p.Name, environment, human.List(names(p.Environments)))
}

// Project finds a live project by name or ID. Empty means the only one
// there is; once there are several, leaving it out is a *ChoiceError.
func (t Tree) Project(project string) (Project, error) {
	if project == "" {
		switch len(t.Projects) {
		case 1:
			return t.Projects[0], nil
		case 0:
			return Project{}, fault.New(ErrNotFound, "the organization has no projects yet. Make one first")
		}
		return Project{}, &ChoiceError{Level: ProjectKind, Options: projectNames(t.Projects)}
	}
	for _, p := range t.Projects {
		if p.ID == project || p.Name == project {
			return p, nil
		}
	}
	return Project{}, fault.New(ErrNotFound, "there's no project %s. The projects are %s", project, human.List(projectNames(t.Projects)))
}

func inProject(project string) string {
	if project == "" {
		return ""
	}
	return " in project " + project
}

func names(envs []Environment) []string {
	out := make([]string, len(envs))
	for i, e := range envs {
		out[i] = e.Name
	}
	return out
}

func projectNames(projects []Project) []string {
	out := make([]string, len(projects))
	for i, p := range projects {
		out[i] = p.Name
	}
	return out
}

// Owner is what an environment's things, such as its volumes' backups, belong to,
// in a person's words: its project's name, and the environment's too where the
// project has more than one. For the default project, whose apps name their volumes
// themselves, it's the environment's name where there are several, so production's
// and staging's web-data still read apart, and empty where there's one. It's empty
// for an environment the tree doesn't have. The panel's useBackupName says the same
// (#1206 audit, C1, its review's M2 and its re-check's N2).
func (t Tree) Owner(environment string) string {
	for _, p := range t.Projects {
		for _, e := range p.Environments {
			if e.ID != environment {
				continue
			}
			if p.Name == DefaultProject {
				if len(p.Environments) > 1 {
					return e.Name
				}
				return ""
			}
			if len(p.Environments) > 1 {
				return p.Name + " / " + e.Name
			}
			return p.Name
		}
	}
	return ""
}

// Owned names a thing by what it belongs to first, then by its own name, as
// "shop-data · data": every catalog app keeps its files in a volume called data,
// so the volume's name alone tells nothing apart.
func Owned(owner, name string) string {
	if owner == "" || owner == name {
		return name
	}
	return owner + " · " + name
}
