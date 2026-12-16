// SPDX-License-Identifier: AGPL-3.0-only

// Package service is the "service" kind: anything that runs in an
// environment, placed on servers. Each revision is deployed on the
// servers it is placed on, and the agent on each runs it.
//
// For now a service is an app from an image, which the driver runs as one
// container through the container driver's Runtime, named and labelled as
// Docker Compose names and labels a service's first container. Its
// environment is its Compose project. A Compose file becomes services,
// with volumes and networks of their own kinds.
//
// A service uses its environment's variables and secrets by reference
// (resource.Binder): the revision store pins each to its revision, and the
// driver builds the container's environment from the values the agent
// stream sent for the step, in memory (package binding).
package service

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/backup"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/human"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/binding"
	"github.com/dockwell/dockwell/internal/resource/container"
	"github.com/dockwell/dockwell/internal/resource/network"
	"github.com/dockwell/dockwell/internal/resource/variable"
	"github.com/dockwell/dockwell/internal/resource/volume"
)

// Kind is the service kind.
const Kind resource.Kind = "service"

// Driver manages services. On the control plane, where it only reads and
// checks specs, its Containers needs no Runtime.
type Driver struct {
	Containers container.Driver
	// Builds builds what a service's build names (ADR 0046). Only the agent has
	// one.
	Builds Builder
	// Passwords, where set, keeps a database's first user's password the one its
	// container starts with, as a replace gives it a new one (database.FirstPasswords).
	Passwords Passwords
	// Movers moves a database to a newer release by a dump into a new volume, as the
	// step that replaces its container does (ADR 0080). Only the agent has one.
	Movers Movers
	// Restores restores a website's folder backup into the host folder mounted by
	// this service (backup.Runner). Only the agent has one.
	Restores resource.Restorer
}

// Movers moves the database a service runs to a newer release (backup.Runner).
type Movers interface {
	JudgeMove(ctx context.Context, mv backup.Move) (resource.MovePlan, time.Duration, error)
	MoveDatabase(ctx context.Context, mv backup.Move, replace func(context.Context) error) error
	// MoveFinishes says a move left what it stopped to start, or its dump to
	// report, which FinishMove does.
	MoveFinishes(mv backup.Move) (bool, error)
	FinishMove(ctx context.Context, mv backup.Move) error
	// JudgeSeed and SeedNew restore a backup into a new database's own volume, as the
	// step that makes its service does (ADR 0106).
	JudgeSeed(ctx context.Context, s backup.Seed) (resource.RestorePlan, error)
	SeedNew(ctx context.Context, s backup.Seed) error
	// SeedStage is how far a change's restore into a new database got, which a
	// resume of the change reads once the database is made, and ForgetSeed removes
	// its note once the step that made it is done.
	SeedStage(ctx context.Context, s backup.Seed) (string, error)
	ForgetSeed(s backup.Seed) error
}

// Passwords changes a database's first user's password in what runs of a service, to
// the one app starts with, before app replaces it, and says how to put it back should
// what runs afterwards be the container from before. A nil undo means it changed
// nothing.
type Passwords interface {
	Change(ctx context.Context, project, service string, app *resourcev1.Container) (undo func(context.Context) error, err error)
}

// passwordsBack is how long putting a password back may take, after a rollout failed.
const passwordsBack = 30 * time.Second

var (
	_ resource.Driver   = (*Driver)(nil)
	_ resource.Binder   = (*Driver)(nil)
	_ resource.Rebinder = (*Driver)(nil)
	_ resource.Adopter  = (*Driver)(nil)
	_ resource.Imaged   = (*Driver)(nil)
	_ resource.Reviver  = (*Driver)(nil)
	_ resource.Restorer = (*Driver)(nil)
)

// JudgeRestore plans restoring a website folder backup mounted by this service.
func (d *Driver) JudgeRestore(ctx context.Context, ref resource.Ref, source resource.RestoreSource) (resource.Decision, bool, error) {
	if d.Restores == nil {
		return resource.Decision{}, false, errors.New("this agent can't restore website folders, as it has no backup runner")
	}
	if source.HostPath == "" {
		return resource.Decision{}, false, errors.New("restoring a service requires a website folder path")
	}
	return d.Restores.JudgeRestore(ctx, ref, source)
}

// ApplyRestore restores a website folder backup mounted by this service.
func (d *Driver) ApplyRestore(ctx context.Context, step resource.Step, source resource.RestoreSource) error {
	if d.Restores == nil {
		return errors.New("this agent can't restore website folders, as it has no backup runner")
	}
	if source.HostPath == "" {
		return errors.New("restoring a service requires a website folder path")
	}
	return d.Restores.ApplyRestore(ctx, step, source)
}

// Kind returns "service".
func (*Driver) Kind() resource.Kind { return Kind }

// Level is the environment.
func (*Driver) Level() resource.Level { return resource.LevelEnvironment }

// IDPrefix is "svc".
func (*Driver) IDPrefix() string { return id.Service }

// New returns an empty Service.
func (*Driver) New() proto.Message { return &resourcev1.Service{} }

// CheckName requires a DNS label, such as web or api-v2, since a service's
// name goes in its URL and in the name of its container.
func (*Driver) CheckName(name string) error { return resource.CheckLabel("service", name, "api-v2") }

// Validate requires something to run, and checks it as a container. It
// checks what the service uses, writes an empty name as the name the
// service sees, and drops a revision for a name it doesn't use, so specs
// that mean the same compare equal.
func (d *Driver) Validate(spec proto.Message) error {
	svc := spec.(*resourcev1.Service)
	if err := tidyArchitectures(svc); err != nil {
		return err
	}
	if err := tidyDatabaseFailover(svc); err != nil {
		return err
	}
	if svc.GetBuild() != nil && svc.GetRuntime() != nil {
		return errors.New("an app builds its image from Git or runs from a folder, not both. Remove its build or its runtime")
	}
	if svc.GetApp() == nil && svc.GetBuild() != nil {
		// What it runs is what its build makes, with nothing else said of it.
		svc.Runs = &resourcev1.Service_App{App: &resourcev1.Container{}}
	}
	if rt := svc.GetRuntime(); rt != nil {
		// An app from a folder: what its runtime decides of its container is written
		// from it, whatever an edit sends there (ADR 0058).
		if _, ok := svc.GetVariables()["PORT"]; ok {
			return errors.New("an app from a folder is given PORT by its runtime. Set the runtime's port instead of using a variable as PORT")
		}
		if _, ok := svc.GetSecrets()["PORT"]; ok {
			return errors.New("an app from a folder is given PORT by its runtime. Set the runtime's port instead of using a secret as PORT")
		}
		app, err := WriteRuntime(rt, svc.GetApp(), func(name string) bool {
			_, v := svc.GetVariables()[name]
			_, s := svc.GetSecrets()[name]
			return v || s
		})
		if err != nil {
			return err
		}
		svc.Runs = &resourcev1.Service_App{App: app}
	}
	app := svc.GetApp()
	if app == nil {
		return errors.New("a service needs something to run: an app from an image, such as nginx:1.27, or a build from Git")
	}
	if _, ok := app.GetLabels()[binding.LabelKey]; ok {
		return fmt.Errorf("the label %s is Dockwell's own, which records what a service uses. Use another", binding.LabelKey)
	}
	if _, ok := app.GetLabels()[binding.BuildLabelKey]; ok {
		return fmt.Errorf("the label %s is Dockwell's own, which records how a service's image was built. Use another", binding.BuildLabelKey)
	}
	if _, ok := app.GetLabels()[binding.PreviewLabelKey]; ok {
		return fmt.Errorf("the label %s is Dockwell's own, which marks preview containers. Use another", binding.PreviewLabelKey)
	}
	if _, ok := app.GetLabels()[binding.PreviewImageVolumesLabelKey]; ok {
		return fmt.Errorf("the label %s is Dockwell's own, which records preview image volumes. Use another", binding.PreviewImageVolumesLabelKey)
	}
	if err := checkAutoUpdate(svc); err != nil {
		return err
	}
	if svc.GetBuild() != nil {
		if err := checkBuild(svc); err != nil {
			return err
		}
	} else if docker.IsBuilt(app.GetImage()) {
		return fmt.Errorf("%s is an image Dockwell built for a service, which runs it only from that service's build. Name an image from a registry, or give the service a build", app.GetImage())
	}
	for _, m := range []struct {
		what  string
		names map[string]string
	}{{"variable", svc.GetVariables()}, {"secret", svc.GetSecrets()}} {
		for as, name := range m.names {
			if err := variable.CheckName("environment variable", as); err != nil {
				return err
			}
			if name == "" {
				m.names[as] = as
			} else if err := variable.CheckName(m.what, name); err != nil {
				return err
			}
			if _, ok := app.GetEnv()[as]; ok {
				return fmt.Errorf("%s is set in the app's environment and from a %s too. Keep one", as, m.what)
			}
		}
	}
	for as := range svc.GetSecrets() {
		if _, ok := svc.GetVariables()[as]; ok {
			return fmt.Errorf("%s comes from a variable and a secret. Keep one", as)
		}
	}
	files := map[string]bool{}
	fileRevisions := map[string]bool{}
	for _, mount := range binding.SecretFileMounts(app) {
		fileRevisions[binding.FileUse(path.Clean(mount.GetTarget()))] = true
		if name := mount.GetSecretFile().GetEnvironmentName(); name != "" {
			_, existing := app.GetEnv()[name]
			if existing || files[name] || svc.GetVariables()[name] != "" || svc.GetSecrets()[name] != "" || name == "PORT" && svc.GetRuntime() != nil {
				return fmt.Errorf("%s already has an environment value. Give the file's path another environment name", name)
			}
			files[name] = true
		}
	}
	for id, name := range svc.GetBuild().GetSecrets() {
		if name == "" {
			svc.Build.Secrets[id] = id
		}
	}
	tidyShown(svc)
	maps.DeleteFunc(svc.Revisions, func(as string, rev int64) bool {
		_, v := svc.GetVariables()[as]
		_, s := svc.GetSecrets()[as]
		secret, built := strings.CutPrefix(as, binding.BuildPrefix)
		_, b := svc.GetBuild().GetSecrets()[secret]
		return !v && !s && (!built || !b) && !fileRevisions[as] || rev <= 0
	})
	if len(svc.Revisions) == 0 {
		svc.Revisions = nil
	}
	// A service that builds has no image until a change is planned, which gives it
	// the one its build makes (ADR 0046). The rest of the app is checked as ever.
	pending := svc.GetBuild() != nil && app.GetImage() == ""
	if pending {
		app.Image = docker.BuiltRegistry + "/pending"
	}
	err := container.Validate(app)
	if pending {
		app.Image = ""
	}
	if err != nil {
		return err
	}
	return binding.CheckWords(app, func(name string) bool {
		_, inEnv := app.GetEnv()[name]
		_, v := svc.GetVariables()[name]
		_, s := svc.GetSecrets()[name]
		return inEnv || v || s || files[name]
	})
}

// References are the volumes the service mounts and the networks it
// joins, in its environment.
func (*Driver) References(spec proto.Message) []resource.Reference {
	app := spec.(*resourcev1.Service).GetApp()
	var out []resource.Reference
	for _, m := range app.GetMounts() {
		if v := m.GetVolume(); v != "" && !m.GetExternal() {
			out = append(out, resource.Reference{Kind: volume.Kind, Name: v, Verb: "mount", ReadOnly: m.GetReadOnly()})
		}
	}
	for _, n := range app.GetNetworks() {
		out = append(out, resource.Reference{Kind: network.Kind, Name: n, Verb: "join"})
	}
	return out
}

// ReferenceKinds are volumes and networks.
func (*Driver) ReferenceKinds() []resource.Kind { return []resource.Kind{volume.Kind, network.Kind} }

// Answers are the names the service answers to on each of its networks: its own
// and any others its app takes.
func (*Driver) Answers(ref resource.Ref, spec proto.Message) []resource.Answer {
	return container.Answers(ref.Name, spec.(*resourcev1.Service).GetApp())
}

// KeptData names the volumes and server paths a service writes to.
func (*Driver) KeptData(spec proto.Message) []string {
	var out []string
	for _, m := range spec.(*resourcev1.Service).GetApp().GetMounts() {
		if !m.GetReadOnly() {
			out = append(out, cmp.Or(m.GetVolume(), m.GetHostPath()))
		}
	}
	return out
}

// KeepEnv puts the values of the app's own environment variables named into
// desired, from current, for an edit by a client that can't read them back, as
// no response carries them (resource.EnvKeeper).
func (*Driver) KeepEnv(current, desired proto.Message, names []string) (resource.Kept, error) {
	if len(names) == 0 {
		return resource.Kept{}, nil
	}
	cur, _ := current.(*resourcev1.Service)
	want, _ := desired.(*resourcev1.Service)
	app := want.GetApp()
	if cur == nil || app == nil {
		return resource.Kept{}, errors.New("it keeps environment variables, but runs no image to give them to. Leave keep_env out")
	}
	if err := showsKept(cur, want, names); err != nil {
		return resource.Kept{}, err
	}
	have := cur.GetApp().GetEnv()
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		v, ok := have[name]
		switch {
		case seen[name]:
			return resource.Kept{}, fmt.Errorf("keep_env names %s twice. Name it once", name)
		case !ok:
			return resource.Kept{}, fmt.Errorf("it has no environment variable %s of its own to keep. Read it again, and set %s or leave it out", name, name)
		}
		if _, set := app.GetEnv()[name]; set {
			return resource.Kept{}, fmt.Errorf("the edit both sets and keeps %s. Set it, or keep it", name)
		}
		seen[name] = true
		if app.Env == nil {
			app.Env = make(map[string]string, len(names))
		}
		app.Env[name] = v
	}
	words := "keeps the value of " + names[0] + " as it is, as nobody read it back"
	if len(names) > 1 {
		words = "keeps the values of " + human.List(names) + " as they are, as nobody read them back"
	}
	return resource.Kept{
		Reason: "keeps_env",
		Words:  words,
		Stays:  "the values it keeps go only to the servers that have them. Set them again in the edit to run it there",
	}, nil
}

// Target is where a service runs on a server: in its environment's
// Compose project, as that project's service of the same name, in a
// container named as Compose names a service's first, such as
// env_01kat…-web-1. Containers run by hand can't take names of that form
// (container.Driver.CheckName), so neither manages the other's.
func Target(ref resource.Ref) container.Target {
	p := docker.Project(ref.Scope)
	return container.Target{Name: docker.ContainerName(p, ref.Name), Project: p, Service: ref.Name, Scope: ref.Scope, Scoped: true}
}

// TargetIn is Target for a call that says what people call the service's
// environment (resource.WithScopeNames): its containers are named after that,
// such as default.production.web-1, so docker ps says what each is, though
// its Compose project, and so its volumes and networks, stay the environment's
// ID. Dockwell finds a service's containers by their labels, so one named the
// old way goes on being its own until a deploy replaces it (ADR 0035).
func TargetIn(ctx context.Context, ref resource.Ref) container.Target {
	t := Target(ref)
	if name := resource.ScopeName(ctx, ref.Scope); container.IsScopeName(name) {
		t.Prefix = name
		t.Name = docker.ReadableName(name, ref.Name, 1)
	}
	return t
}

// ContainerName is the name of a service's container on a server.
func ContainerName(ref resource.Ref) string { return Target(ref).Name }

// Uses lists the variables and secrets the service uses.
func (*Driver) Uses(spec proto.Message) []resource.Use {
	return binding.Uses(spec.(*resourcev1.Service))
}

// Pin sets the revision of each variable and secret the service uses.
func (*Driver) Pin(spec proto.Message, revisions map[string]int) {
	svc := spec.(*resourcev1.Service)
	svc.Revisions = nil
	for _, u := range binding.Uses(svc) {
		if rev := revisions[u.As]; rev > 0 {
			if svc.Revisions == nil {
				svc.Revisions = map[string]int64{}
			}
			svc.Revisions[u.As] = int64(rev)
		}
	}
}

// Rebind moves each use of the variable or secret name, of kind from, to
// the one of kind to, under the same name the service sees it as.
func (*Driver) Rebind(spec proto.Message, name string, from, to resource.Kind) {
	svc := spec.(*resourcev1.Service)
	src, dst := usesOfKind(svc, from), usesOfKind(svc, to)
	if from == to || !known(from) || !known(to) {
		return
	}
	for as, n := range src {
		if n == name || n == "" && as == name {
			delete(src, as)
			if dst == nil {
				dst = map[string]string{}
			}
			dst[as] = name
		}
	}
	if len(src) == 0 {
		src = nil
	}
	setUses(svc, from, src)
	setUses(svc, to, dst)
}

func known(kind resource.Kind) bool {
	return kind == variable.VariableKind || kind == variable.SecretKind
}

// usesOfKind is the map of a service's uses of kind.
func usesOfKind(svc *resourcev1.Service, kind resource.Kind) map[string]string {
	if kind == variable.SecretKind {
		return svc.GetSecrets()
	}
	return svc.GetVariables()
}

// setUses sets the map of a service's uses of kind.
func setUses(svc *resourcev1.Service, kind resource.Kind, uses map[string]string) {
	if kind == variable.SecretKind {
		svc.Secrets = uses
	} else {
		svc.Variables = uses
	}
}

// Observe reads the service's container, and what it uses from the
// container's label. The values themselves never leave the driver.
func (d *Driver) Observe(ctx context.Context, ref resource.Ref) (proto.Message, error) {
	c, err := d.Containers.ObserveAt(ctx, TargetIn(ctx, ref))
	if err != nil || c == nil {
		return nil, err
	}
	svc, err := binding.Restore(c.(*resourcev1.Container))
	if err != nil {
		return nil, err
	}
	if svc.Build != nil {
		svc.Build.Distributed = false
	}
	return svc, nil
}

// AsObserved omits the delivery policy, which the agent keeps in desired state
// and doesn't need to write into a running container.
func (*Driver) AsObserved(spec proto.Message) proto.Message {
	svc := spec.(*resourcev1.Service)
	if !svc.GetBuild().GetDistributed() && svc.GetSleepAfter() == "" {
		return spec
	}
	out := proto.CloneOf(svc)
	out.SleepAfter = ""
	if out.Build != nil {
		out.Build.Distributed = false
	}
	return out
}

// RunsImage is the image the service's container runs.
func (d *Driver) RunsImage(ctx context.Context, ref resource.Ref) (resource.Image, error) {
	return d.Containers.ImageAt(ctx, TargetIn(ctx, ref))
}

// RunState is how the service's container stands.
func (d *Driver) RunState(ctx context.Context, ref resource.Ref) (resource.RunState, error) {
	return d.Containers.RunStateAt(ctx, TargetIn(ctx, ref))
}

// Start starts the service's container, as it is.
func (d *Driver) Start(ctx context.Context, ref resource.Ref) error {
	return d.Containers.StartAt(ctx, TargetIn(ctx, ref))
}

// Hold says why the service's container can't be made again now, if it can't.
func (d *Driver) Hold(ctx context.Context, ref resource.Ref, spec proto.Message, volumes map[string]string) (string, error) {
	return d.Containers.HoldAt(ctx, TargetIn(ctx, ref), spec.(*resourcev1.Service).GetApp(), volumes)
}

// NotRunning says how the service's container isn't running, in a word.
func (d *Driver) NotRunning(ctx context.Context, ref resource.Ref) (string, error) {
	return d.Containers.NotRunningAt(ctx, TargetIn(ctx, ref))
}

// Plan judges the step as the container driver does for the app. A service that
// builds its image builds it first where the step runs an image it hasn't before.
func (d *Driver) Plan(actual, desired proto.Message, changes []resource.Change) (resource.Decision, error) {
	dec, err := d.Containers.Plan(app(actual), app(desired), inner(changes))
	if err == nil && desired != nil {
		svc := desired.(*resourcev1.Service)
		var was *resourcev1.Service
		if actual != nil {
			was = actual.(*resourcev1.Service)
		}
		if builds(was, svc, dec) {
			dec.Build, dec.HealthUnknown = BuildPlan(svc), true
		}
	}
	return dec, err
}

// Judge judges the step as the container driver does for the app, with
// what its server has. A service that builds its image builds it first where its
// server hasn't it, as a rollback to an image the server no longer keeps does.
func (d *Driver) Judge(ctx context.Context, ref resource.Ref, actual, desired proto.Message, changes []resource.Change) (resource.Decision, error) {
	dec, err := d.Containers.JudgeAt(ctx, TargetIn(ctx, ref), app(actual), planned(desired), inner(changes))
	if err != nil || desired == nil {
		return dec, err
	}
	svc := desired.(*resourcev1.Service)
	dec.Build = nil
	if svc.GetBuild() == nil || svc.GetBuild().GetDistributed() || dec.Action != resource.ActionCreate && dec.Action != resource.ActionReplace {
		return dec, nil
	}
	has := false
	if d.Builds != nil {
		if has, err = d.Builds.Has(ctx, svc.GetApp().GetImage()); err != nil {
			return dec, err
		}
	}
	if !has {
		dec.Build, dec.HealthUnknown = BuildPlan(svc), true
	}
	return dec, nil
}

// CheckPlan refuses a port something else on the server holds, or another service
// in the plan wants, for a service about to start.
func (d *Driver) CheckPlan(ctx context.Context, want resource.Desired, all []resource.Desired) error {
	var planned []container.Planned
	for i := range all {
		o := &all[i]
		switch o.Ref.Kind {
		case Kind:
			var c *resourcev1.Container
			if s, ok := o.Spec.(*resourcev1.Service); ok {
				c = s.GetApp()
			}
			t := TargetIn(ctx, o.Ref)
			planned = append(planned, container.Planned{Name: t.Name, Project: t.Project, Service: t.Service, Words: o.Ref.Name, Spec: c})
		case container.Kind:
			c, _ := o.Spec.(*resourcev1.Container)
			h := container.HostTarget(o.Ref)
			planned = append(planned, container.Planned{Name: h.Name, Project: h.Project, Service: h.Service, Words: o.Ref.Name, Spec: c})
		}
	}
	return d.Containers.CheckPortsAt(ctx, TargetIn(ctx, want.Ref), want.Spec.(*resourcev1.Service).GetApp(), planned)
}

// ImageOf is the image a service's app runs, as it is written.
func (*Driver) ImageOf(spec proto.Message) string {
	return spec.(*resourcev1.Service).GetApp().GetImage()
}

// UserOf is the user a service's app runs as, as it is written.
func (*Driver) UserOf(spec proto.Message) string {
	return spec.(*resourcev1.Service).GetApp().GetUser()
}

// WhatRuns is a copy of a service's spec without its app's limits.
func (*Driver) WhatRuns(spec proto.Message) proto.Message {
	s := proto.Clone(spec).(*resourcev1.Service)
	if app := s.GetApp(); app != nil {
		app.Resources = nil
		app.DesiredRunState = 0
	}
	return s
}

// SetImage changes the image a service's app runs.
func (*Driver) SetImage(spec proto.Message, image string) {
	if app := spec.(*resourcev1.Service).GetApp(); app != nil {
		app.Image = image
	}
}

// Leads says where the server paths the app mounts lead on its server.
func (d *Driver) Leads(ctx context.Context, ref resource.Ref, desired proto.Message) (map[string]string, error) {
	return d.Containers.LeadsAt(ctx, TargetIn(ctx, ref), desired.(*resourcev1.Service).GetApp())
}

// Survey says where every server path on the server leads (container.Docker.Survey).
func (d *Driver) Survey(ctx context.Context, paths []string) (resource.Surveyed, error) {
	return d.Containers.Survey(ctx, paths)
}

// LeadsMoved says which of the server paths a service's app mounts don't lead where
// they did when what runs now was made.
func (d *Driver) LeadsMoved(ctx context.Context, ref resource.Ref, desired proto.Message) ([]string, error) {
	return d.Containers.LeadsMovedAt(ctx, TargetIn(ctx, ref), desired.(*resourcev1.Service).GetApp())
}

// Check checks the app on its server, as the container driver does.
func (d *Driver) Check(ctx context.Context, ref resource.Ref, desired proto.Message) error {
	return d.Containers.CheckAt(ctx, TargetIn(ctx, ref), desired.(*resourcev1.Service).GetApp())
}

// HostAccess is what the app itself reaches on its server: the server paths it
// mounts, the networks it joins that aren't its environment's, the server's own
// network, and what it runs with beyond what Docker gives a container. The
// engine adds what its volumes and networks reach (References).
func (*Driver) HostAccess(spec proto.Message) []resource.Access {
	return container.ServiceAccess(spec.(*resourcev1.Service).GetApp())
}

// ConfinedAgain says SELinux confines the app again, as container.ConfinedAgain
// does.
func (*Driver) ConfinedAgain(current, desired proto.Message) string {
	return container.ConfinedAgain(current.(*resourcev1.Service).GetApp(), desired.(*resourcev1.Service).GetApp())
}

// NamedAsText says what the app writes as ${NAME} as text, for what its environment
// or the service's uses has.
func (*Driver) NamedAsText(spec proto.Message) map[string][]string {
	svc := spec.(*resourcev1.Service)
	files := binding.SecretFileMounts(svc.GetApp())
	return binding.NamedAsText(svc.GetApp(), func(name string) bool {
		_, inEnv := svc.GetApp().GetEnv()[name]
		_, v := svc.GetVariables()[name]
		_, s := svc.GetSecrets()[name]
		return inEnv || v || s || slices.ContainsFunc(files, func(m *resourcev1.Mount) bool {
			return m.GetSecretFile().GetEnvironmentName() == name
		})
	})
}

// Normalize orders the app, as Validate would.
func (*Driver) Normalize(spec proto.Message) {
	container.Normalize(spec.(*resourcev1.Service).GetApp())
}

// CheckNew refuses a new app on a version Dockwell no longer offers (ADR 0058).
func (*Driver) CheckNew(spec proto.Message) error {
	return checkOffered(spec.(*resourcev1.Service).GetRuntime(), nil)
}

// CheckInChange refuses moving an app to a version Dockwell no longer offers; an
// app already on one keeps changing.
func (*Driver) CheckInChange(current, desired proto.Message, _ []resource.Ref) error {
	var was *resourcev1.Runtime
	if c, ok := current.(*resourcev1.Service); ok {
		was = c.GetRuntime()
	}
	return checkOffered(desired.(*resourcev1.Service).GetRuntime(), was)
}

// checkOffered refuses a runtime on a retired version, unless it was already on it.
func checkOffered(rt, was *resourcev1.Runtime) error {
	if rt == nil || !Retired(rt.GetLanguage(), rt.GetVersion()) {
		return nil
	}
	if was != nil && was.GetLanguage() == rt.GetLanguage() && was.GetVersion() == rt.GetVersion() {
		return nil
	}
	lang, _ := LanguageOf(rt.GetLanguage())
	return fmt.Errorf("%s %s is no longer offered for an app, so nothing new runs on it. Choose %s", lang.Name, rt.GetVersion(), Offered(rt.GetLanguage()))
}

// WriterOf names the code that writes an app from a folder's folder: its
// language's image, running its install and start commands as its user. For a
// runtime the image is stock and the commands are the code, as the image is for
// an image app, so a change to any of them is new reach a person approves, as a
// new image repository is (ADR 0032, ADR 0058). Empty for an image app.
func (*Driver) WriterOf(spec proto.Message) string {
	svc := spec.(*resourcev1.Service)
	if svc.GetBuild() != nil {
		return buildWriter(svc)
	}
	rt := svc.GetRuntime()
	if rt == nil {
		return ""
	}
	sum := sha256.Sum256([]byte(rt.GetInstall() + "\x00" + rt.GetStart() + "\x00" + rt.GetUser()))
	return fmt.Sprintf("%s, running its commands (%x) as %s", docker.Repository(svc.GetApp().GetImage()), sum[:4], rt.GetUser())
}

// OnServer is a service as its server has it: without its runtime, which only
// the control plane keeps, as the container it decides is written already (ADR
// 0058), its automatic updates, which the control plane applies (ADR 0080), which
// of its values reads show, which only the control plane serves (ADR 0081), or the
// architectures it runs on, which only the control plane's plans read (ADR 0102),
// or its placement, which only the control plane's scheduler reads (ADR 0118).
func (*Driver) OnServer(spec proto.Message) proto.Message {
	svc := spec.(*resourcev1.Service)
	if svc.GetRuntime() == nil && svc.GetAutoUpdate() == nil && len(svc.GetShownEnv()) == 0 && len(svc.GetArchitectures()) == 0 && svc.GetPlacement() == nil && svc.GetBuild().GetBuildServer() == nil && svc.GetDatabaseFailover() == nil {
		return spec
	}
	out := proto.CloneOf(svc)
	out.Runtime, out.AutoUpdate, out.ShownEnv, out.Architectures, out.Placement, out.DatabaseFailover = nil, nil, nil, nil, nil, nil
	if out.Build != nil {
		out.Build.BuildServer = nil
	}
	return out
}

func tidyDatabaseFailover(svc *resourcev1.Service) error {
	f := svc.GetDatabaseFailover()
	if f == nil {
		return nil
	}
	if !f.GetEnabled() && f.GetMode() == resourcev1.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_UNSPECIFIED && f.GetWaitSeconds() == 0 && f.GetMaxLagSeconds() == 0 {
		svc.DatabaseFailover = nil
		return nil
	}
	if f.GetWaitSeconds() == 0 {
		f.WaitSeconds = 45
	}
	if f.GetWaitSeconds() < 45 || f.GetWaitSeconds() > 600 {
		return errors.New("automatic database failover wait time must be between 45 and 600 seconds")
	}
	if f.GetMaxLagSeconds() == 0 {
		f.MaxLagSeconds = 30
	}
	if f.GetMaxLagSeconds() < 5 || f.GetMaxLagSeconds() > 900 {
		return errors.New("automatic database failover max replication lag must be between 5 and 900 seconds")
	}
	switch f.GetMode() {
	case resourcev1.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_UNSPECIFIED:
		f.Mode = resourcev1.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_ASYNC
	case resourcev1.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_ASYNC,
		resourcev1.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC:
	default:
		return errors.New("automatic database failover mode must be asynchronous or synchronous")
	}
	return nil
}

// Readopted puts an app's runtime back on what its server has, when its runtime
// still writes that, so drift kept in the rest of its container leaves it an app
// from a folder. Drift in what the runtime decides, such as its image, leaves it
// an app that runs an image, as what the server has is no longer what the
// runtime writes.
//
// Its automatic updates are the control plane's alone, so they stay whatever the
// server has. A value it showed stays shown while the server has that value, and
// one someone changed there by hand is hidden, as it could be anything.
func (d *Driver) Readopted(current, observed proto.Message) proto.Message {
	out := d.readoptedRuntime(current, observed)
	cur := current.(*resourcev1.Service)
	a := cur.GetAutoUpdate()
	if a == nil && len(cur.GetShownEnv()) == 0 && len(cur.GetArchitectures()) == 0 && cur.GetPlacement() == nil && cur.GetDatabaseFailover() == nil && cur.GetBuild().GetBuildServer() == nil && !cur.GetBuild().GetDistributed() || out == nil {
		return out
	}
	kept := proto.CloneOf(out.(*resourcev1.Service))
	if a != nil {
		kept.AutoUpdate = proto.CloneOf(a)
	}
	// Where it runs is the control plane's alone, as its server never has it.
	kept.Architectures = slices.Clone(cur.GetArchitectures())
	if p := cur.GetPlacement(); p != nil {
		kept.Placement = proto.CloneOf(p)
	}
	if f := cur.GetDatabaseFailover(); f != nil {
		kept.DatabaseFailover = proto.CloneOf(f)
	}
	if kept.Build != nil {
		kept.Build.BuildServer = proto.CloneOf(cur.GetBuild().GetBuildServer())
		kept.Build.Distributed = cur.GetBuild().GetDistributed()
	}
	kept.ShownEnv = keptShown(cur, kept)
	return kept
}

func (d *Driver) readoptedRuntime(current, observed proto.Message) proto.Message {
	rt := current.(*resourcev1.Service).GetRuntime()
	if rt == nil {
		return observed
	}
	out := proto.CloneOf(observed.(*resourcev1.Service))
	out.Runtime = proto.CloneOf(rt)
	written := proto.CloneOf(out)
	if err := d.Validate(written); err != nil || !resource.Equal(d.OnServer(written), observed) {
		return observed
	}
	return out
}

// app is a service's app, or nil.
func app(m proto.Message) proto.Message {
	if m == nil {
		return nil
	}
	return m.(*resourcev1.Service).GetApp()
}

// planned is the container a service runs as, as a plan knows it: with the label
// that says what it uses, and none of their values, as only a step's call brings
// them.
func planned(m proto.Message) proto.Message {
	if m == nil {
		return nil
	}
	svc := m.(*resourcev1.Service)
	if svc.GetApp() == nil {
		return svc.GetApp()
	}
	return binding.App(svc, svc.GetApp().GetEnv())
}

// inner are changes to a service as changes to its app.
func inner(changes []resource.Change) []resource.Change {
	out := make([]resource.Change, len(changes))
	for i, c := range changes {
		c.Path = strings.TrimPrefix(c.Path, "app.")
		out[i] = c
	}
	return out
}

// Apply runs, updates or removes the service's container. Its
// environment holds the values of what the service uses, which the call
// brought (resource.WithValues), and a label records what they came from.
func (d *Driver) Apply(ctx context.Context, step resource.Step, desired proto.Message) error {
	step.Changes = inner(step.Changes)
	if desired == nil {
		if err := d.Containers.ApplyAt(ctx, TargetIn(ctx, step.Ref), step, nil); err != nil {
			return err
		}
		if step.StorageIdentity != "" {
			if rt, ok := d.Containers.Runtime.(*container.Docker); ok {
				if err := rt.RemovePreviewImageVolumes(ctx, step.StorageIdentity); err != nil {
					return err
				}
			}
		}
		return nil
	}
	svc := desired.(*resourcev1.Service)
	env, err := binding.Environment(ctx, svc)
	if err != nil {
		return err
	}
	if err := d.build(ctx, step, svc); err != nil {
		return err
	}
	app := binding.App(svc, env)
	t := TargetIn(ctx, step.Ref)
	if svc.GetPreview() && svc.GetBuild() != nil && step.StorageIdentity != "" {
		if rt, ok := d.Containers.Runtime.(*container.Docker); ok {
			if err := rt.EnsurePreviewImageVolumes(ctx, t, app, step.StorageIdentity); err != nil {
				return err
			}
		}
	}
	var undo func(context.Context) error
	if d.Passwords != nil && step.Action == resource.ActionReplace {
		if undo, err = d.Passwords.Change(ctx, t.Project, t.Service, app); err != nil {
			return err
		}
	}
	switch {
	case step.Move != nil && step.Move.Finishing:
		err = d.finishMove(ctx, step, app, t)
	case step.Move != nil:
		err = d.move(ctx, step, app, t)
	case step.Restore != nil && step.Restore.IntoNew:
		source, _ := resource.RestoreOf(ctx)
		if svc.GetPreview() != (source.PreviewSeed != nil) {
			return errors.New("a preview restore requires isolated login verification")
		}
		err = d.seed(ctx, step, app, t)
	default:
		err = d.Containers.ApplyAt(ctx, t, step, app)
	}
	if err != nil && undo != nil {
		// What failed may have put the old container back, which starts with the old one.
		back, cancel := resource.Finishing(ctx, passwordsBack)
		defer cancel()
		if undoErr := undo(back); undoErr != nil {
			return fmt.Errorf("%w. %w", err, undoErr)
		}
	}
	return err
}

// JudgeMove adds to a step that replaces a service's container what moving its
// database to a newer release does: what else stops, and for how long its app is
// down (ADR 0080).
func (d *Driver) JudgeMove(ctx context.Context, ref resource.Ref, step resource.Step, desired proto.Message, move resource.MoveAsked) (resource.Decision, error) {
	if d.Movers == nil {
		return step.Decision, errors.New("this agent can't move a database to a new release")
	}
	mv := backup.Move{Service: ref, Asked: move, App: planned(desired).(*resourcev1.Container)}
	// A move that's done, as a resume finds one whose replace was made, or a
	// rollback of its change, may have left what it stopped, and its dump to report,
	// which a step finishes, after what else the step does: what a replace cut short
	// left, as Settle found it, or the rollback's own replace.
	if move.Finish {
		left, err := d.Movers.MoveFinishes(mv)
		if err != nil || !left {
			return step.Decision, err
		}
		dec := step.Decision
		if dec.Action == resource.ActionNone {
			dec.Action = resource.ActionUpdate
		}
		dec.Move = &resource.MovePlan{Backup: move.Backup, From: move.From, To: move.To, Change: move.Change, Finishing: true}
		return dec, nil
	}
	if step.Action != resource.ActionReplace {
		return step.Decision, nil
	}
	plan, downtime, err := d.Movers.JudgeMove(ctx, mv)
	if err != nil {
		return step.Decision, err
	}
	plan.Change = move.Change
	dec := step.Decision
	dec.Move, dec.Effect = &plan, resource.EffectRestart
	dec.Downtime += downtime
	return dec, nil
}

// JudgeSeed adds to the step that makes a new database's service what restoring a
// backup into its own volume does, before its container first starts, or says why
// it can't: only a step that makes the service restores into it (ADR 0106).
func (d *Driver) JudgeSeed(ctx context.Context, ref resource.Ref, step resource.Step, desired proto.Message, source resource.RestoreSource) (resource.Decision, error) {
	if d.Movers == nil {
		return step.Decision, errors.New("this agent can't restore a backup into a new database")
	}
	app, _ := planned(desired).(*resourcev1.Container)
	seed := backup.Seed{Preview: source.PreviewSeed, Service: ref, Backup: source.Backup, From: source.From, Change: source.Change, App: app}
	if step.Action != resource.ActionCreate {
		// The service is here: only this change's own resume finds it so, once its
		// step made the new database. Where its restore finished, the step goes on;
		// where it didn't, the step is applied to fail, so the change rolls back.
		stage, err := d.Movers.SeedStage(ctx, seed)
		if err != nil {
			return step.Decision, err
		}
		if source.PreviewSeed != nil && (stage == backup.SeedDone || strings.HasPrefix(stage, backup.SeedEmpty)) {
			if step.Action == resource.ActionNone {
				step.Action = resource.ActionUpdate
			}
		} else if stage != backup.SeedDone && stage != backup.SeedFilling {
			return step.Decision, fmt.Errorf("%s is here already, so a backup isn't restored into it as a new database. Restore it into the database it was taken of instead", ref.Name)
		}
		dec := step.Decision
		dec.Restore = &resource.RestorePlan{Backup: source.Backup, IntoNew: true, From: source.From}
		if stage == backup.SeedFilling && dec.Action == resource.ActionNone {
			dec.Action = resource.ActionUpdate
		}
		return dec, nil
	}
	plan, err := d.Movers.JudgeSeed(ctx, seed)
	if err != nil {
		return step.Decision, err
	}
	dec := step.Decision
	dec.Restore = &plan
	return dec, nil
}

// seed restores the backup into the new database's volume, then makes its
// container, which starts on what the backup holds.
func (d *Driver) seed(ctx context.Context, step resource.Step, app *resourcev1.Container, t container.Target) error {
	if d.Movers == nil {
		return errors.New("this agent can't restore a backup into a new database")
	}
	if step.Restore.From == (resource.Ref{}) {
		return errors.New("the step doesn't say which volume's backup to restore. Plan the restore again")
	}
	source, _ := resource.RestoreOf(ctx)
	s := backup.Seed{Preview: source.PreviewSeed, Service: step.Ref, Backup: step.Restore.Backup, From: step.Restore.From, Change: resource.DeployOf(ctx).Change, App: app}
	if step.Action != resource.ActionCreate {
		// A resume: the database is made, on what this change's restore loaded, or
		// on part of it, which the rollback takes away.
		stage, err := d.Movers.SeedStage(ctx, s)
		if err != nil {
			return err
		}
		switch {
		case s.Preview != nil && strings.HasPrefix(stage, backup.SeedEmpty):
			resource.Report(ctx, resource.Outcome{PreviewSeedResult: strings.TrimPrefix(stage, backup.SeedEmpty)})
		case s.Preview != nil && stage == backup.SeedDone:
			resource.Report(ctx, resource.Outcome{PreviewSeedResult: "verified"})
		case stage != backup.SeedDone:
			return resource.Plainly(fmt.Sprintf("The backup didn't finish loading into %s before Dockwell stopped, so this change rolls back. Restore it again", step.Ref.Name),
				fmt.Errorf("the restore into %s is at %q", step.Ref, stage))
		}
	} else if err := d.Movers.SeedNew(ctx, s); err != nil {
		return err
	}
	if err := d.Containers.ApplyAt(ctx, t, step, app); err != nil {
		return err
	}
	// The control plane may lose the reply after container creation. Retain
	// the preview's actual result for resume instead of inferring success
	// from a container that could equally have started empty.
	if s.Preview != nil {
		return nil
	}
	// Made on what the backup holds: its note has done its work, and goes.
	if err := d.Movers.ForgetSeed(s); err != nil {
		return fmt.Errorf("can't remove the note of the restore into %s: %w", step.Ref, err)
	}
	return nil
}

// finishMove finishes what a move left: what the step replaces first, as a
// rollback's does, healthy before what the move stopped starts again.
func (d *Driver) finishMove(ctx context.Context, step resource.Step, app *resourcev1.Container, t container.Target) error {
	if d.Movers == nil {
		return errors.New("this agent can't finish moving a database")
	}
	// What the step does beside finishing, such as a replace a crash cut short, or a
	// rollback's, comes first. Only a step that does nothing else does nothing.
	if step.Action != resource.ActionUpdate || len(step.Changes) > 0 || step.Rollout != nil {
		if err := d.Containers.ApplyAt(ctx, t, step, app); err != nil {
			return err
		}
	}
	// What stopped starts again only on a database that's up and healthy.
	if err := d.Containers.VerifyAt(ctx, t, app); err != nil {
		return err
	}
	return d.Movers.FinishMove(ctx, moveOf(ctx, step, app))
}

// moveOf is the move a step carries.
func moveOf(ctx context.Context, step resource.Step, app *resourcev1.Container) backup.Move {
	return backup.Move{
		Service: step.Ref, Change: resource.DeployOf(ctx).Change, App: app,
		Asked: resource.MoveAsked{Backup: step.Move.Backup, From: step.Move.From, To: step.Move.To, Change: step.Move.Change},
	}
}

// move replaces a service's container as its step's move says: the database moves
// to the new release on the new volume first, and the replace's health check
// passes before what stopped for it starts again.
func (d *Driver) move(ctx context.Context, step resource.Step, app *resourcev1.Container, t container.Target) error {
	if d.Movers == nil {
		return errors.New("this agent can't move a database to a new release")
	}
	// The new release's image is here before anything stops, so a pull costs no
	// downtime.
	if err := d.Containers.PrepareAt(ctx, t, app); err != nil {
		return err
	}
	err := d.Movers.MoveDatabase(ctx, moveOf(ctx, step, app), func(ctx context.Context) error {
		if err := d.Containers.ApplyAt(ctx, t, step, app); err != nil {
			return err
		}
		return d.Containers.VerifyAt(ctx, t, app)
	})
	if err != nil {
		return resource.Plainly(fmt.Sprintf("Dockwell can't move %s to its new release: %s.", step.Ref.Name, strings.TrimRight(strings.TrimSpace(err.Error()), ".")), err)
	}
	return nil
}

// Verify checks the service's container is healthy.
func (d *Driver) Verify(ctx context.Context, ref resource.Ref, desired proto.Message) error {
	return d.Containers.VerifyAt(ctx, TargetIn(ctx, ref), desired)
}

// Settle says what is left of a service that reads back as its spec: what a
// rollout that stopped partway left, or a restart it hasn't had.
func (d *Driver) Settle(ctx context.Context, ref resource.Ref, desired proto.Message, restart string) (resource.Decision, bool, error) {
	return d.Containers.SettleAt(ctx, TargetIn(ctx, ref), planned(desired).(*resourcev1.Container), restart)
}

// ReadAdoption reads a container as the app of the service ref would be.
func (d *Driver) ReadAdoption(ctx context.Context, ref resource.Ref, containerID string) (resource.Adoption, error) {
	read, err := d.Containers.ReadAdoptionAt(ctx, TargetIn(ctx, ref), containerID)
	if err != nil {
		return resource.Adoption{}, err
	}
	read.Spec = &resourcev1.Service{Runs: &resourcev1.Service_App{App: read.Spec.(*resourcev1.Container)}}
	return read, nil
}

// Adopts says what taking the container on as the service takes.
func (d *Driver) Adopts(ctx context.Context, ref resource.Ref, containerID string, desired proto.Message) (resource.Decision, error) {
	return d.Containers.AdoptsAt(ctx, TargetIn(ctx, ref), containerID, desired.(*resourcev1.Service).GetApp())
}

// Ready says why services can't run now, as their containers can't.
func (d *Driver) Ready(ctx context.Context) error { return d.Containers.Ready(ctx) }

// ReadyKey is the containers' runtime's.
func (d *Driver) ReadyKey() any { return d.Containers.ReadyKey() }

// HoldUnset keeps the architectures a service runs on where an edit leaves them out:
// they're a fact about its images, not a choice an edit makes by omission (ADR
// 0102; #570's arm64 review, M2).
func (*Driver) HoldUnset(current, desired proto.Message) {
	c, d := current.(*resourcev1.Service), desired.(*resourcev1.Service)
	if len(d.GetArchitectures()) == 0 && len(c.GetArchitectures()) > 0 {
		d.Architectures = slices.Clone(c.GetArchitectures())
	}
}

// tidyArchitectures keeps a service's architectures to those Dockwell's agent runs
// on, each once and sorted, and refuses any other (ADR 0102).
func tidyArchitectures(svc *resourcev1.Service) error {
	if len(svc.GetArchitectures()) == 0 {
		svc.Architectures = nil
		return nil
	}
	for _, a := range svc.GetArchitectures() {
		if a != "amd64" && a != "arm64" {
			return fmt.Errorf("a service runs on amd64 or arm64, not %q. Name one of them in architectures, or leave it empty to run anywhere", a)
		}
	}
	out := slices.Clone(svc.GetArchitectures())
	slices.Sort(out)
	svc.Architectures = slices.Compact(out)
	// Both is anywhere, as an entry has it, so it's held to nothing a server lacks
	// (#570's arm64 review, L1).
	if slices.Equal(svc.Architectures, []string{"amd64", "arm64"}) {
		svc.Architectures = nil
	}
	return nil
}

// PlanRestart plans an in-place restart of a single Engine instance.
func (d *Driver) PlanRestart(ctx context.Context, ref resource.Ref, spec proto.Message, change, engineID string) (resource.Decision, error) {
	return d.Containers.PlanRestartAt(ctx, TargetIn(ctx, ref), spec, change, engineID)
}

// ApplyRestart restarts and checks the single instance in the reviewed plan.
func (d *Driver) ApplyRestart(ctx context.Context, ref resource.Ref, spec proto.Message, change, engineID string) error {
	return d.Containers.ApplyRestartAt(ctx, TargetIn(ctx, ref), spec, change, engineID)
}
