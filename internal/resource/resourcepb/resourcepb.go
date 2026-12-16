// SPDX-License-Identifier: AGPL-3.0-only

// Package resourcepb converts between the resource model and the schema's
// messages, for the API and for the agent stream, so both say a step the
// same way.
package resourcepb

import (
	"fmt"
	"maps"
	"slices"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/resource"
)

// Ref converts a resource's name.
func Ref(r resource.Ref) *dockwellv1.ResourceRef {
	return &dockwellv1.ResourceRef{Kind: string(r.Kind), Scope: r.Scope, Name: r.Name}
}

// FromRef reads a resource's name.
func FromRef(r *dockwellv1.ResourceRef) resource.Ref {
	return resource.Ref{Kind: resource.Kind(r.GetKind()), Scope: r.GetScope(), Name: r.GetName()}
}

var actions = map[resource.Action]dockwellv1.PlanAction{
	resource.ActionNone:    dockwellv1.PlanAction_PLAN_ACTION_NONE,
	resource.ActionCreate:  dockwellv1.PlanAction_PLAN_ACTION_CREATE,
	resource.ActionUpdate:  dockwellv1.PlanAction_PLAN_ACTION_UPDATE,
	resource.ActionReplace: dockwellv1.PlanAction_PLAN_ACTION_REPLACE,
	resource.ActionDelete:  dockwellv1.PlanAction_PLAN_ACTION_DELETE,
}

// Action converts what a step does.
func Action(a resource.Action) dockwellv1.PlanAction { return actions[a] }

// ActionFrom reads an action of the schema as the model's, if this build knows it.
func ActionFrom(p dockwellv1.PlanAction) (resource.Action, bool) { return from(actions, p) }

// Did is what a step did in the end, as the schema has it: unspecified when it
// hasn't said.
func Did(a *resource.Action) dockwellv1.PlanAction {
	if a == nil {
		return dockwellv1.PlanAction_PLAN_ACTION_UNSPECIFIED
	}
	return actions[*a]
}

// DidFrom reads what a step did in the end, as the schema has it.
func DidFrom(p dockwellv1.PlanAction) *resource.Action {
	if a, ok := from(actions, p); ok {
		return &a
	}
	return nil
}

// from reads an enum value of the schema as the model's, and reports
// whether this build knows it.
func from[M comparable, P comparable](m map[M]P, v P) (M, bool) {
	for k, p := range m {
		if p == v {
			return k, true
		}
	}
	var zero M
	return zero, false
}

var effects = map[resource.Effect]dockwellv1.StepEffect{
	resource.EffectNone:     dockwellv1.StepEffect_STEP_EFFECT_NONE,
	resource.EffectRestart:  dockwellv1.StepEffect_STEP_EFFECT_RESTART,
	resource.EffectRecreate: dockwellv1.StepEffect_STEP_EFFECT_RECREATE,
	resource.EffectRoll:     dockwellv1.StepEffect_STEP_EFFECT_ROLL,
}

var warnings = map[resource.Warning]dockwellv1.PlanWarning{
	resource.WarningMayLockOut: dockwellv1.PlanWarning_PLAN_WARNING_MAY_LOCK_OUT,
}

var ops = map[resource.Op]dockwellv1.FieldOp{
	resource.OpAdded:    dockwellv1.FieldOp_FIELD_OP_ADDED,
	resource.OpRemoved:  dockwellv1.FieldOp_FIELD_OP_REMOVED,
	resource.OpModified: dockwellv1.FieldOp_FIELD_OP_MODIFIED,
}

// Changes converts field changes. A sensitive field's values are never
// carried, whatever the change holds.
func Changes(cs []resource.Change) []*dockwellv1.FieldChange {
	out := make([]*dockwellv1.FieldChange, len(cs))
	for i, c := range cs {
		fc := &dockwellv1.FieldChange{Path: c.Path, Op: ops[c.Op], From: c.From, To: c.To, Sensitive: c.Sensitive}
		if c.Sensitive {
			fc.From, fc.To = "", ""
		}
		out[i] = fc
	}
	return out
}

// FromChanges reads field changes.
func FromChanges(fcs []*dockwellv1.FieldChange) []resource.Change {
	out := make([]resource.Change, len(fcs))
	for i, fc := range fcs {
		c := resource.Change{Path: fc.GetPath(), From: fc.GetFrom(), To: fc.GetTo(), Sensitive: fc.GetSensitive()}
		c.Op, _ = from(ops, fc.GetOp())
		if c.Sensitive {
			c.From, c.To = "", ""
		}
		out[i] = c
	}
	return out
}

// Step converts a step. resourceID names the resource, when known.
func Step(s resource.Step, resourceID string) *dockwellv1.PlanStep {
	p := &dockwellv1.PlanStep{
		UpdateScheduleEvidence: s.UpdateScheduleEvidence, UpdateSchedule: s.UpdateSchedule, PortPaths: s.PortPaths,
		StorageIdentity: s.StorageIdentity,
		Toolbox:         s.Toolbox.Proto(), DockerDaemon: s.DockerDaemon, DockerMaintenance: s.DockerMaintenance, DockerStorageGuard: s.DockerStorageGuard.Proto(), ResourceId: resourceID, Resource: Ref(s.Ref), Action: Action(s.Action), Effect: effects[s.Effect],
		DestroysData: s.Destroys, Changes: Changes(s.Changes),
	}
	if s.Downtime > 0 {
		p.Downtime = durationpb.New(s.Downtime)
	}
	if s.UntilHealthy > 0 {
		p.UntilHealthy = durationpb.New(s.UntilHealthy)
	}
	for _, w := range s.Warnings {
		p.Warnings = append(p.Warnings, warnings[w])
	}
	p.KeptPaths, p.Restores, p.HostAccess, p.HealthUnknown = s.Kept, s.Restores, HostAccess(s.HostAccess), s.HealthUnknown
	for _, at := range slices.Sorted(maps.Keys(s.Leads)) {
		p.HostAccess = append(p.HostAccess, &dockwellv1.HostAccess{Kind: dockwellv1.HostAccessKind_HOST_ACCESS_KIND_SERVER_PATH, Path: at, LeadsTo: s.Leads[at], LeadsMoved: slices.Contains(s.LeadsMoved, at)})
	}
	for _, at := range s.DeviceRoot {
		p.HostAccess = append(p.HostAccess, &dockwellv1.HostAccess{Kind: dockwellv1.HostAccessKind_HOST_ACCESS_KIND_DEVICE, Path: at, SameAsRoot: true})
	}
	p.Pull, p.ImageGone = s.Pull, s.ImageGone
	if i := s.Ingress; i != nil {
		p.Ingress = &dockwellv1.IngressEffect{Change: ingressChanges[i.Change], Proxy: i.Proxy, Ports: i.Ports, PanelDomain: i.PanelDomain}
	}
	p.DomainCheck = DomainCheck(s.Domain)
	p.ReturningContainers = s.Returning
	p.HandEditedBeside = s.HandEditedBeside
	p.Unencrypted = s.Unencrypted
	if a := s.Answers; a != nil {
		p.Answers = &dockwellv1.RouteAnswers{Reach: routeReaches[a.Reach], Proxies: a.Proxies, Plain: a.Plain}
	}
	p.Closes = s.Closes
	p.SshPortMove = s.SSHPortMove
	if j := s.Jail; j != nil {
		p.Jail = &dockwellv1.JailPlan{NeverBans: j.NeverBans, SignedInNotIgnored: j.SignedInNotIgnored, IgnoresEverything: j.IgnoresEverything}
	}
	if a := s.Stays; a != nil {
		p.Stays = &dockwellv1.AccessStays{SshPorts: a.SSHPorts, Pinned: a.Pinned, Allowed: a.Allowed, Tunnels: a.Tunnels, PanelPorts: a.PanelPorts, SshSessionsCovered: a.SSHSessionsCovered, ExceptedProxyPorts: a.ExceptedProxyPorts}
	}
	if c := s.ServerPort; c != nil {
		p.ServerPort = &dockwellv1.ServerPortCheck{Port: c.Port, Listening: c.Listening, NothingListening: c.Nothing}
	}
	p.HidesLogs = s.HidesLogs
	p.Rollout, p.Restart = rollout(s.Rollout), s.Restart
	p.Adopts, p.Releases = s.Adopts, s.Releases
	for _, n := range s.SharedNames {
		p.SharedNames = append(p.SharedNames, &dockwellv1.SharedName{Name: n.Name, Network: n.Network, Others: n.Others})
	}
	if e := s.Elsewhere; e != nil {
		p.ManagedElsewhere = &dockwellv1.ManagedElsewhere{Manager: e.Manager, Container: e.Container, Project: e.Project, Folder: e.Folder}
	}
	if g := s.Goes; g != nil {
		p.Goes = &dockwellv1.RouteGoes{Where: g.Where, Domain: g.Domain, Find: visitorsFind[g.Find]}
	}
	if m := s.Moves; m != nil {
		p.Moves = &dockwellv1.RouteMove{Where: m.Where, From: m.From, To: m.To, ToPort: m.ToPort}
	}
	if d := s.Redirects; d != nil {
		p.Redirects = &dockwellv1.RouteRedirects{
			Where: d.Where, To: d.To, Temporary: d.Temporary, DropPath: d.DropPath, Leaves: d.Leaves,
			KeepPrefix: d.KeepPrefix, Stops: d.Stops, SendsTo: d.SendsTo, SendsToPort: d.SendsToPort,
		}
	}
	if r := s.Restore; r != nil {
		p.Restore = &dockwellv1.RestorePlan{
			BackupId: r.Backup, Undoes: r.Undoes, Method: BackupMethod(r.Method), Database: r.Database,
			TakenAt: timestamppb.New(r.Taken), SizeBytes: r.Size, Stops: r.Stops, WrittenBy: r.WrittenBy, RunsOn: r.RunsOn,
			Reached: r.Reached, DatabaseName: r.OneDatabase, IntoNew: r.IntoNew, PreviewSeedBytes: r.PreviewSeedBytes, PreviewFreeBytes: r.PreviewFreeBytes, PreviewEmptyReason: r.PreviewEmptyReason,
			ImportFile: r.ImportFile, ImportFormat: r.ImportFormat,
		}
	}
	p.Install = Install(s.Install)
	p.Reboot = Reboot(s.Reboot)
	p.Provider = Provider(s.Provider)
	p.Unit = Unit(s.Unit)
	p.Panel = Panel(s.Panel)
	p.SshKeys = s.SSHKeys
	p.DockerUpgrade = s.DockerUpgrade
	p.AgentUpgrade = AgentUpgrade(s.AgentUpgrade)
	p.RegistryLogin = s.RegistryLogin
	p.BuildLogins, p.BuildLoginVersions = s.BuildLogins, s.BuildLoginVersions
	if b := s.BackupFirst; b != nil {
		p.BackupFirst = &dockwellv1.BackupFirst{BackupId: b.ID, Method: BackupMethod(b.Method), Database: b.Database, Stops: b.Stops, EstimateBytes: b.Estimate, Unmeasured: b.Unmeasured, DatabaseName: b.One}
		for _, d := range b.Also {
			p.BackupFirst.Also = append(p.BackupFirst.Also, &dockwellv1.DatabaseDump{BackupId: d.ID, DatabaseName: d.Database})
		}
	}
	p.KeysLeft = s.KeysLeft
	p.LeavesDatabase = s.Leaves
	if m := s.Move; m != nil {
		p.DatabaseMove = &dockwellv1.DatabaseMove{
			BackupId: m.Backup, Database: m.Database, FromSeries: m.FromSeries, ToSeries: m.ToSeries, FromVolume: m.From, ToVolume: m.To,
			Stops: m.Stops, EstimateBytes: m.Estimate, Unmeasured: m.Unmeasured, Finishing: m.Finishing, ChangeId: m.Change, StaysStopped: m.StaysStopped,
		}
	}
	if m := s.VolumeMove; m != nil {
		p.VolumeMove = &dockwellv1.VolumeMove{FromVolume: m.From, Method: VolumeMoveMethod(m.How), CopyBytes: m.Bytes}
	}
	if b := s.Build; b != nil {
		p.Build = &dockwellv1.BuildPlan{
			Url: b.URL, Ref: b.Ref, Commit: b.Commit, Context: b.Context, Dockerfile: b.Dockerfile, Image: b.Image,
			Builder: Builder(b.Builder), Detection: Detection(b.Detection), GitLogin: b.GitLogin,
		}
	}
	return p
}

// Builder is what builds an image, as the API has it.
func Builder(b string) resourcev1.ImageBuild_Builder {
	switch b {
	case resource.BuilderDockerfile:
		return resourcev1.ImageBuild_BUILDER_DOCKERFILE
	case resource.BuilderRailpack:
		return resourcev1.ImageBuild_BUILDER_RAILPACK
	}
	return resourcev1.ImageBuild_BUILDER_UNSPECIFIED
}

// BuilderFrom is what builds an image, from the API's.
func BuilderFrom(b resourcev1.ImageBuild_Builder) string {
	switch b {
	case resourcev1.ImageBuild_BUILDER_DOCKERFILE:
		return resource.BuilderDockerfile
	case resourcev1.ImageBuild_BUILDER_RAILPACK:
		return resource.BuilderRailpack
	case resourcev1.ImageBuild_BUILDER_UNSPECIFIED:
	}
	return resource.BuilderAuto
}

// Detection is what reading a commit found, as the API has it.
func Detection(d *resource.BuildDetection) *dockwellv1.BuildDetection {
	if d == nil {
		return nil
	}
	p := &dockwellv1.BuildDetection{
		Builder: Builder(d.Builder), Dockerfile: d.Dockerfile, BaseImage: d.BaseImage, RailpackVersion: d.Railpack,
		Providers: d.Providers, StartCommand: d.Start, Warnings: d.Warnings, Error: d.Error,
		Problem: detectionProblems[d.Problem], ProblemTool: d.ProblemTool, ExposedPorts: d.Ports,
	}
	for _, pkg := range d.Packages {
		p.Packages = append(p.Packages, &dockwellv1.DetectedPackage{Name: pkg.Name, Requested: pkg.Requested, Resolved: pkg.Resolved, Source: pkg.Source})
	}
	for _, st := range d.Steps {
		p.Steps = append(p.Steps, &dockwellv1.DetectedStep{Name: st.Name, Commands: st.Commands})
	}
	return p
}

// DetectionFrom is what reading a commit found, from the API's.
func DetectionFrom(p *dockwellv1.BuildDetection) *resource.BuildDetection {
	if p == nil {
		return nil
	}
	d := &resource.BuildDetection{
		Builder: BuilderFrom(p.GetBuilder()), Dockerfile: p.GetDockerfile(), BaseImage: p.GetBaseImage(), Railpack: p.GetRailpackVersion(),
		Providers: p.GetProviders(), Start: p.GetStartCommand(), Warnings: p.GetWarnings(), Error: p.GetError(),
		ProblemTool: p.GetProblemTool(), Ports: p.GetExposedPorts(),
	}
	d.Problem, _ = from(detectionProblems, p.GetProblem())
	for _, pkg := range p.GetPackages() {
		d.Packages = append(d.Packages, resource.DetectedPackage{Name: pkg.GetName(), Requested: pkg.GetRequested(), Resolved: pkg.GetResolved(), Source: pkg.GetSource()})
	}
	for _, st := range p.GetSteps() {
		d.Steps = append(d.Steps, resource.DetectedStep{Name: st.GetName(), Commands: st.GetCommands()})
	}
	return d
}

// detectionProblems are what stops Railpack building a commit, as the API has them.
var detectionProblems = map[string]dockwellv1.DetectionProblem{
	resource.ProblemNoProvider: dockwellv1.DetectionProblem_DETECTION_PROBLEM_NO_PROVIDER,
	resource.ProblemVersion:    dockwellv1.DetectionProblem_DETECTION_PROBLEM_VERSION,
	resource.ProblemNoStart:    dockwellv1.DetectionProblem_DETECTION_PROBLEM_NO_START,
	resource.ProblemNetwork:    dockwellv1.DetectionProblem_DETECTION_PROBLEM_NETWORK,
	resource.ProblemOther:      dockwellv1.DetectionProblem_DETECTION_PROBLEM_OTHER,
}

// backupMethods are how backups are taken, as the API has them.
var backupMethods = map[string]dockwellv1.BackupMethod{
	resource.BackupDump:        dockwellv1.BackupMethod_BACKUP_METHOD_DUMP,
	resource.BackupCopy:        dockwellv1.BackupMethod_BACKUP_METHOD_COPY,
	resource.BackupCopyRunning: dockwellv1.BackupMethod_BACKUP_METHOD_COPY_RUNNING,
}

// BackupMethod says how a backup was taken, as the API has it.
func BackupMethod(m string) dockwellv1.BackupMethod { return backupMethods[m] }

// BackupMethodFrom reads how a backup was taken from the API's word for it.
func BackupMethodFrom(m dockwellv1.BackupMethod) string {
	method, _ := from(backupMethods, m)
	return method
}

var visitorsFind = map[resource.VisitorsFind]dockwellv1.VisitorsFind{
	resource.VisitorsLoseIt:        dockwellv1.VisitorsFind_VISITORS_FIND_UNSPECIFIED,
	resource.VisitorsRefused:       dockwellv1.VisitorsFind_VISITORS_FIND_REFUSED,
	resource.VisitorsTLSError:      dockwellv1.VisitorsFind_VISITORS_FIND_TLS_ERROR,
	resource.VisitorsNotFound:      dockwellv1.VisitorsFind_VISITORS_FIND_NOT_FOUND,
	resource.VisitorsRest:          dockwellv1.VisitorsFind_VISITORS_FIND_REST,
	resource.VisitorsNothingBehind: dockwellv1.VisitorsFind_VISITORS_FIND_NOTHING_BEHIND,
}

// rollout converts how a step replaces a running service; nil stays nil.
func rollout(r *resource.RolloutPlan) *dockwellv1.RolloutPlan {
	if r == nil {
		return nil
	}
	return &dockwellv1.RolloutPlan{
		Rolling: r.Rolling, Ports: r.Ports, Volumes: r.Volumes, Paths: r.Paths, ImageData: r.ImageData, Chosen: r.Chosen,
		Drain: Duration(r.Drain), HealthyWithin: Duration(r.HealthyWithin), StopGrace: Duration(r.StopGrace), Soak: Duration(r.Soak), NoCheck: r.NoCheck,
		Others: r.Others, CantTell: r.CantTell, EditedRoutes: r.EditedRoutes, EarlyNetworks: r.EarlyNetworks, EarlyNames: r.EarlyNames, HostNetwork: r.HostNetwork,
		Dropped: dropped(r.Dropped), RoutePorts: r.RoutePorts,
	}
}

func dropped(list []resource.DroppedMount) []*dockwellv1.DroppedMount {
	out := make([]*dockwellv1.DroppedMount, 0, len(list))
	for _, m := range list {
		out = append(out, &dockwellv1.DroppedMount{Source: m.Source, Target: m.Target, EmptyVolume: m.EmptyVolume})
	}
	return out
}

func fromDropped(list []*dockwellv1.DroppedMount) []resource.DroppedMount {
	var out []resource.DroppedMount
	for _, m := range list {
		out = append(out, resource.DroppedMount{Source: m.GetSource(), Target: m.GetTarget(), EmptyVolume: m.GetEmptyVolume()})
	}
	return out
}

// fromRollout reads how a step replaces a running service; nil stays nil.
func fromRollout(r *dockwellv1.RolloutPlan) *resource.RolloutPlan {
	if r == nil {
		return nil
	}
	d := func(v *durationpb.Duration) time.Duration {
		if v == nil {
			return 0
		}
		return max(v.AsDuration(), 0)
	}
	return &resource.RolloutPlan{
		Rolling: r.GetRolling(), Ports: r.GetPorts(), Volumes: r.GetVolumes(), Paths: r.GetPaths(), ImageData: r.GetImageData(), Chosen: r.GetChosen(),
		Drain: d(r.GetDrain()), HealthyWithin: d(r.GetHealthyWithin()), StopGrace: d(r.GetStopGrace()), Soak: d(r.GetSoak()), NoCheck: r.GetNoCheck(),
		Others: r.GetOthers(), CantTell: r.GetCantTell(), EditedRoutes: r.GetEditedRoutes(), EarlyNetworks: r.GetEarlyNetworks(), EarlyNames: r.GetEarlyNames(), HostNetwork: r.GetHostNetwork(),
		Dropped: fromDropped(r.GetDropped()), RoutePorts: r.GetRoutePorts(),
	}
}

var ingressChanges = map[resource.IngressChange]dockwellv1.IngressChange{
	resource.IngressStarts:         dockwellv1.IngressChange_INGRESS_CHANGE_STARTS,
	resource.IngressStops:          dockwellv1.IngressChange_INGRESS_CHANGE_STOPS,
	resource.IngressRestarts:       dockwellv1.IngressChange_INGRESS_CHANGE_RESTARTS,
	resource.IngressTakesPorts:     dockwellv1.IngressChange_INGRESS_CHANGE_TAKES_PORTS,
	resource.IngressFreesPorts:     dockwellv1.IngressChange_INGRESS_CHANGE_FREES_PORTS,
	resource.IngressRestoresSignIn: dockwellv1.IngressChange_INGRESS_CHANGE_RESTORES_SIGN_IN,
}

var routeReaches = map[resource.RouteReach]dockwellv1.RouteReach{
	resource.ReachThisServer: dockwellv1.RouteReach_ROUTE_REACH_THIS_SERVER,
	resource.ReachProxies:    dockwellv1.RouteReach_ROUTE_REACH_PROXIES,
	resource.ReachAnyone:     dockwellv1.RouteReach_ROUTE_REACH_ANYONE,
}

var domainStates = map[resource.DomainState]dockwellv1.DomainCheckState{
	resource.DomainUnknown:   dockwellv1.DomainCheckState_DOMAIN_CHECK_STATE_UNSPECIFIED,
	resource.DomainHere:      dockwellv1.DomainCheckState_DOMAIN_CHECK_STATE_POINTS_HERE,
	resource.DomainNoRecord:  dockwellv1.DomainCheckState_DOMAIN_CHECK_STATE_NO_RECORD,
	resource.DomainElsewhere: dockwellv1.DomainCheckState_DOMAIN_CHECK_STATE_ELSEWHERE,
	resource.DomainCantTell:  dockwellv1.DomainCheckState_DOMAIN_CHECK_STATE_CANT_TELL,
}

// DomainCheck converts what DNS says of a domain; nil stays nil.
func DomainCheck(d *resource.DomainCheck) *dockwellv1.DomainCheck {
	if d == nil {
		return nil
	}
	out := &dockwellv1.DomainCheck{Domain: d.Domain, State: domainStates[d.State], Found: d.Found, Here: d.Here, PublicAddresses: d.Public, UnprovenAddresses: d.Unproven, CarrierNat: d.Carrier, Proxied: d.Proxied}
	if !d.ReadAt.IsZero() {
		out.ReadTime = timestamppb.New(d.ReadAt)
	}
	return out
}

var accessKinds = map[resource.AccessKind]dockwellv1.HostAccessKind{
	resource.AccessPath:          dockwellv1.HostAccessKind_HOST_ACCESS_KIND_SERVER_PATH,
	resource.AccessDocker:        dockwellv1.HostAccessKind_HOST_ACCESS_KIND_DOCKER_SOCKET,
	resource.AccessNetwork:       dockwellv1.HostAccessKind_HOST_ACCESS_KIND_HOST_NETWORK,
	resource.AccessMount:         dockwellv1.HostAccessKind_HOST_ACCESS_KIND_VOLUME_MOUNT,
	resource.AccessNetworkDriver: dockwellv1.HostAccessKind_HOST_ACCESS_KIND_NETWORK_DRIVER,
	resource.AccessDomain:        dockwellv1.HostAccessKind_HOST_ACCESS_KIND_DOMAIN,
	resource.AccessPanelDomain:   dockwellv1.HostAccessKind_HOST_ACCESS_KIND_PANEL_DOMAIN,

	resource.AccessExternalNetwork: dockwellv1.HostAccessKind_HOST_ACCESS_KIND_EXTERNAL_NETWORK,
	resource.AccessExternalVolume:  dockwellv1.HostAccessKind_HOST_ACCESS_KIND_EXTERNAL_VOLUME,
	resource.AccessTakesOn:         dockwellv1.HostAccessKind_HOST_ACCESS_KIND_TAKES_ON,
	resource.AccessCapability:      dockwellv1.HostAccessKind_HOST_ACCESS_KIND_CAPABILITY,
	resource.AccessGroup:           dockwellv1.HostAccessKind_HOST_ACCESS_KIND_GROUP,
	resource.AccessPrivileged:      dockwellv1.HostAccessKind_HOST_ACCESS_KIND_PRIVILEGED,

	resource.AccessServerPort:      dockwellv1.HostAccessKind_HOST_ACCESS_KIND_SERVER_PORT,
	resource.AccessTrustedProxy:    dockwellv1.HostAccessKind_HOST_ACCESS_KIND_TRUSTED_PROXY,
	resource.AccessPlainForAnyone:  dockwellv1.HostAccessKind_HOST_ACCESS_KIND_PLAIN_FOR_ANYONE,
	resource.AccessOpened:          dockwellv1.HostAccessKind_HOST_ACCESS_KIND_ACCESS_OPENED,
	resource.AccessHTTPSOff:        dockwellv1.HostAccessKind_HOST_ACCESS_KIND_HTTPS_OFF,
	resource.AccessBackupOf:        dockwellv1.HostAccessKind_HOST_ACCESS_KIND_BACKUP_OF,
	resource.AccessDockerDaemon:    dockwellv1.HostAccessKind_HOST_ACCESS_KIND_DOCKER_DAEMON_SETTINGS,
	resource.AccessDockerImagePush: dockwellv1.HostAccessKind_HOST_ACCESS_KIND_DOCKER_IMAGE_PUSH,
	resource.AccessServerShell:     dockwellv1.HostAccessKind_HOST_ACCESS_KIND_SERVER_SHELL,
	resource.AccessCertificateKey:  dockwellv1.HostAccessKind_HOST_ACCESS_KIND_CERTIFICATE_KEY,

	resource.AccessDevice:         dockwellv1.HostAccessKind_HOST_ACCESS_KIND_DEVICE,
	resource.AccessGPUs:           dockwellv1.HostAccessKind_HOST_ACCESS_KIND_GPUS,
	resource.AccessSecurityOption: dockwellv1.HostAccessKind_HOST_ACCESS_KIND_SECURITY_OPTION,
	resource.AccessHostProcesses:  dockwellv1.HostAccessKind_HOST_ACCESS_KIND_HOST_PROCESSES,
	resource.AccessRootTogether:   dockwellv1.HostAccessKind_HOST_ACCESS_KIND_ROOT_TOGETHER,
	resource.AccessPublicPort:     dockwellv1.HostAccessKind_HOST_ACCESS_KIND_PUBLIC_PORT,

	resource.AccessTunnelRule:         dockwellv1.HostAccessKind_HOST_ACCESS_KIND_TUNNEL_RULE,
	resource.AccessCloudflareTakeover: dockwellv1.HostAccessKind_HOST_ACCESS_KIND_CLOUDFLARE_TAKEOVER,
	resource.AccessZoneMode:           dockwellv1.HostAccessKind_HOST_ACCESS_KIND_ZONE_MODE,
	resource.AccessDNSHandOver:        dockwellv1.HostAccessKind_HOST_ACCESS_KIND_DNS_HAND_OVER,
	resource.AccessDNSMoveDelete:      dockwellv1.HostAccessKind_HOST_ACCESS_KIND_DNS_MOVE_DELETE,
	resource.AccessDNSKeptCopy:        dockwellv1.HostAccessKind_HOST_ACCESS_KIND_DNS_KEPT_COPY,
	resource.AccessDNSSECOff:          dockwellv1.HostAccessKind_HOST_ACCESS_KIND_DNSSEC_OFF,
	resource.AccessCertificateProof:   dockwellv1.HostAccessKind_HOST_ACCESS_KIND_CERTIFICATE_PROOF,
	resource.AccessDNSCancelDelete:    dockwellv1.HostAccessKind_HOST_ACCESS_KIND_DNS_CANCEL_DELETE,
	resource.AccessDNSDropDelete:      dockwellv1.HostAccessKind_HOST_ACCESS_KIND_DNS_DROP_DELETE,
	resource.AccessDNSRemovalDelete:   dockwellv1.HostAccessKind_HOST_ACCESS_KIND_DNS_REMOVAL_DELETE,
	resource.AccessDNSTakeBack:        dockwellv1.HostAccessKind_HOST_ACCESS_KIND_DNS_TAKE_BACK,
	resource.AccessDNSUnproxy:         dockwellv1.HostAccessKind_HOST_ACCESS_KIND_DNS_UNPROXY,
}

// HostAccess converts what a resource reaches on its server.
func HostAccess(list []resource.Access) []*dockwellv1.HostAccess {
	var out []*dockwellv1.HostAccess
	for i := range list {
		a := &list[i]
		out = append(out, &dockwellv1.HostAccess{
			Kind: accessKinds[a.Kind], Path: a.Path, ReadOnly: a.ReadOnly, Type: a.Type,
			Address: a.Address, Relabel: a.Relabel, Driver: a.Driver, Detail: a.Detail, WrittenBy: a.Writer, SameAsRoot: a.AsGoodAsRoot(), LeadsTo: a.LeadsTo, Holds: a.Holds,
			HoldsFor: a.HoldsFor, HeldIn: a.HeldIn, HeldBy: a.HeldBy,
		})
	}
	return out
}

// UnknownError is a step that says something this build doesn't know,
// such as an action that a newer build added. Read as anything else, the
// step would be skipped or misstated: an unknown action as none, or a
// warning dropped from a plan that needs one.
type UnknownError struct {
	What  string // "action", "effect" or "warning"
	Value int32  // as the schema numbers it
}

func (e *UnknownError) Error() string {
	return fmt.Sprintf("its %s, number %d, is one this build doesn't know", e.What, e.Value)
}

// FromStep reads a step. A step with an action, effect or warning this
// build doesn't know is an *UnknownError.
func FromStep(p *dockwellv1.PlanStep) (resource.Step, error) {
	s := resource.Step{
		Ref: FromRef(p.GetResource()), Changes: FromChanges(p.GetChanges()),
		DockerStorageGuard: resource.DockerStorageGuardFrom(p.GetDockerStorageGuard()),
		Decision:           resource.Decision{PortPaths: p.GetPortPaths(), StorageIdentity: p.GetStorageIdentity(), UpdateScheduleEvidence: p.GetUpdateScheduleEvidence(), UpdateSchedule: p.GetUpdateSchedule(), Toolbox: (*resource.ToolboxPlan)(p.GetToolbox()), Destroys: p.GetDestroysData(), DockerDaemon: p.GetDockerDaemon(), DockerMaintenance: p.GetDockerMaintenance()},
	}
	var ok bool
	if s.Action, ok = from(actions, p.GetAction()); !ok {
		return resource.Step{}, &UnknownError{What: "action", Value: int32(p.GetAction())}
	}
	if s.Effect, ok = from(effects, p.GetEffect()); !ok {
		return resource.Step{}, &UnknownError{What: "effect", Value: int32(p.GetEffect())}
	}
	if d := p.GetDowntime(); d != nil {
		s.Downtime = max(d.AsDuration(), 0)
	}
	if d := p.GetUntilHealthy(); d != nil {
		s.UntilHealthy = max(d.AsDuration(), 0)
	}
	// An agent's word on host access counts for nothing: the control plane
	// decides it from the specs. All it takes from one is where a path leads, and
	// which devices are the same as root there, which only an agent can read, and
	// which can only make a plan louder.
	for _, a := range p.GetHostAccess() {
		if a.GetKind() == dockwellv1.HostAccessKind_HOST_ACCESS_KIND_DEVICE && a.GetSameAsRoot() {
			s.DeviceRoot = append(s.DeviceRoot, a.GetPath())
		}
		if a.GetLeadsTo() != "" {
			if s.Leads == nil {
				s.Leads = map[string]string{}
			}
			s.Leads[a.GetPath()] = a.GetLeadsTo()
			if a.GetLeadsMoved() {
				s.LeadsMoved = append(s.LeadsMoved, a.GetPath())
			}
		}
	}
	s.Kept, s.Restores, s.HealthUnknown, s.HidesLogs = p.GetKeptPaths(), p.GetRestores(), p.GetHealthUnknown(), p.GetHidesLogs()
	s.Pull, s.ImageGone = p.GetPull(), p.GetImageGone()
	s.Adopts, s.Releases = p.GetAdopts(), p.GetReleases()
	for _, n := range p.GetSharedNames() {
		s.SharedNames = append(s.SharedNames, resource.SharedName{Name: n.GetName(), Network: n.GetNetwork(), Others: n.GetOthers()})
	}
	if e := p.GetManagedElsewhere(); e != nil {
		s.Elsewhere = &resource.Elsewhere{Manager: e.GetManager(), Container: e.GetContainer(), Project: e.GetProject(), Folder: e.GetFolder()}
	}
	for _, w := range p.GetWarnings() {
		k, ok := from(warnings, w)
		if !ok {
			return resource.Step{}, &UnknownError{What: "warning", Value: int32(w)}
		}
		s.Warnings = append(s.Warnings, k)
	}
	if i := p.GetIngress(); i != nil {
		change, ok := from(ingressChanges, i.GetChange())
		if !ok {
			return resource.Step{}, &UnknownError{What: "ingress change", Value: int32(i.GetChange())}
		}
		s.Ingress = &resource.IngressEffect{Change: change, Proxy: i.GetProxy(), Ports: i.GetPorts(), PanelDomain: i.GetPanelDomain()}
	}
	// A check this build doesn't know reads as not known: it never stops a
	// step, so nothing is misstated by it.
	if d := p.GetDomainCheck(); d != nil {
		state, _ := from(domainStates, d.GetState())
		s.Domain = &resource.DomainCheck{Domain: d.GetDomain(), State: state, Found: d.GetFound(), Here: d.GetHere(), Public: d.GetPublicAddresses(), Unproven: d.GetUnprovenAddresses(), Carrier: d.GetCarrierNat(), Proxied: d.GetProxied()}
		if d.GetReadTime() != nil {
			s.Domain.ReadAt = d.GetReadTime().AsTime()
		}
	}
	s.Returning = p.GetReturningContainers()
	s.HandEditedBeside = p.GetHandEditedBeside()
	s.Unencrypted = p.GetUnencrypted()
	// Who it answers only informs: the control plane has the spec. One this build
	// doesn't know reads as not known.
	if a := p.GetAnswers(); a != nil {
		reach, _ := from(routeReaches, a.GetReach())
		s.Answers = &resource.RouteAnswers{Reach: reach, Proxies: a.GetProxies(), Plain: a.GetPlain()}
	}
	s.Closes = p.GetCloses()
	s.SSHPortMove = p.GetSshPortMove()
	if j := p.GetJail(); j != nil {
		s.Jail = &resource.JailPlan{NeverBans: j.GetNeverBans(), SignedInNotIgnored: j.GetSignedInNotIgnored(), IgnoresEverything: j.GetIgnoresEverything()}
	}
	if a := p.GetStays(); a != nil {
		s.Stays = &resource.AccessStays{SSHPorts: a.GetSshPorts(), Pinned: a.GetPinned(), Allowed: a.GetAllowed(), Tunnels: a.GetTunnels(), PanelPorts: a.GetPanelPorts(), SSHSessionsCovered: a.GetSshSessionsCovered(), ExceptedProxyPorts: a.GetExceptedProxyPorts()}
	}
	if c := p.GetServerPort(); c != nil {
		s.ServerPort = &resource.ServerPortCheck{Port: c.GetPort(), Listening: c.GetListening(), Nothing: c.GetNothingListening()}
	}
	// What visitors find only informs: one this build doesn't know reads as not known.
	if g := p.GetGoes(); g != nil {
		find, _ := from(visitorsFind, g.GetFind())
		s.Goes = &resource.RouteGoes{Where: g.GetWhere(), Domain: g.GetDomain(), Find: find}
	}
	s.Rollout, s.Restart = fromRollout(p.GetRollout()), p.GetRestart()
	if m := p.GetMoves(); m != nil {
		s.Moves = &resource.RouteMove{Where: m.GetWhere(), From: m.GetFrom(), To: m.GetTo(), ToPort: m.GetToPort()}
	}
	if d := p.GetRedirects(); d != nil {
		s.Redirects = &resource.RouteRedirects{
			Where: d.GetWhere(), To: d.GetTo(), Temporary: d.GetTemporary(), DropPath: d.GetDropPath(), Leaves: d.GetLeaves(),
			KeepPrefix: d.GetKeepPrefix(), Stops: d.GetStops(), SendsTo: d.GetSendsTo(), SendsToPort: d.GetSendsToPort(),
		}
	}
	if r := p.GetRestore(); r != nil {
		s.Restore = &resource.RestorePlan{
			Backup: r.GetBackupId(), Undoes: r.GetUndoes(), Method: BackupMethodFrom(r.GetMethod()), Database: r.GetDatabase(),
			Taken: r.GetTakenAt().AsTime(), Size: r.GetSizeBytes(), Stops: r.GetStops(), WrittenBy: r.GetWrittenBy(), RunsOn: r.GetRunsOn(),
			Reached: r.GetReached(), OneDatabase: r.GetDatabaseName(), IntoNew: r.GetIntoNew(), PreviewSeedBytes: r.GetPreviewSeedBytes(), PreviewFreeBytes: r.GetPreviewFreeBytes(), PreviewEmptyReason: r.GetPreviewEmptyReason(),
			ImportFile: r.GetImportFile(), ImportFormat: r.GetImportFormat(),
		}
	}
	s.Install = InstallFrom(p.GetInstall())
	s.Reboot = RebootFrom(p.GetReboot())
	s.Provider = ProviderFrom(p.GetProvider())
	s.Unit = UnitFrom(p.GetUnit())
	s.Panel = PanelFrom(p.GetPanel())
	s.SSHKeys = p.GetSshKeys()
	s.DockerUpgrade = p.GetDockerUpgrade()
	s.AgentUpgrade = AgentUpgradeFrom(p.GetAgentUpgrade())
	s.RegistryLogin = p.GetRegistryLogin()
	s.BuildLogins, s.BuildLoginVersions = p.GetBuildLogins(), p.GetBuildLoginVersions()
	if b := p.GetBackupFirst(); b != nil {
		s.BackupFirst = &resource.BackupFirst{ID: b.GetBackupId(), Method: BackupMethodFrom(b.GetMethod()), Database: b.GetDatabase(), Stops: b.GetStops(), Estimate: b.GetEstimateBytes(), Unmeasured: b.GetUnmeasured(), One: b.GetDatabaseName()}
		for _, d := range b.GetAlso() {
			s.BackupFirst.Also = append(s.BackupFirst.Also, resource.DatabaseDump{ID: d.GetBackupId(), Database: d.GetDatabaseName()})
		}
	}
	s.KeysLeft = p.GetKeysLeft()
	s.Leaves = p.GetLeavesDatabase()
	if m := p.GetDatabaseMove(); m != nil {
		s.Move = &resource.MovePlan{
			Backup: m.GetBackupId(), Database: m.GetDatabase(), FromSeries: m.GetFromSeries(), ToSeries: m.GetToSeries(), From: m.GetFromVolume(), To: m.GetToVolume(),
			Stops: m.GetStops(), Estimate: m.GetEstimateBytes(), Unmeasured: m.GetUnmeasured(), Finishing: m.GetFinishing(), Change: m.GetChangeId(), StaysStopped: m.GetStaysStopped(),
		}
	}
	if m := p.GetVolumeMove(); m != nil {
		s.VolumeMove = &resource.VolumeMove{From: m.GetFromVolume(), How: VolumeMoveMethodFrom(m.GetMethod()), Bytes: m.GetCopyBytes()}
	}
	if b := p.GetBuild(); b != nil {
		s.Build = &resource.BuildPlan{
			URL: b.GetUrl(), Ref: b.GetRef(), Commit: b.GetCommit(), Context: b.GetContext(), Dockerfile: b.GetDockerfile(), Image: b.GetImage(),
			Builder: BuilderFrom(b.GetBuilder()), Detection: DetectionFrom(b.GetDetection()), GitLogin: b.GetGitLogin(),
		}
	}
	return s, nil
}

// volumeMoveMethods are how a volume's data moves, as the API numbers them.
var volumeMoveMethods = map[string]dockwellv1.VolumeMoveMethod{
	resource.MoveInPlace:     dockwellv1.VolumeMoveMethod_VOLUME_MOVE_METHOD_IN_PLACE,
	resource.MoveSameOptions: dockwellv1.VolumeMoveMethod_VOLUME_MOVE_METHOD_SAME_OPTIONS,
	resource.MoveCopy:        dockwellv1.VolumeMoveMethod_VOLUME_MOVE_METHOD_COPY,
}

// VolumeMoveMethod converts how a volume's data moves (resource.MoveInPlace and so on).
func VolumeMoveMethod(how string) dockwellv1.VolumeMoveMethod { return volumeMoveMethods[how] }

// VolumeMoveMethodFrom converts it back; one this build doesn't know reads as
// empty, which an agent refuses to apply.
func VolumeMoveMethodFrom(m dockwellv1.VolumeMoveMethod) string {
	for how, v := range volumeMoveMethods {
		if v == m {
			return how
		}
	}
	return ""
}

// Duration converts a duration, unset when zero.
func Duration(d time.Duration) *durationpb.Duration {
	if d <= 0 {
		return nil
	}
	return durationpb.New(d)
}

// Install is an install's plan as the API says it; nil for none.
func Install(in *resource.Install) *dockwellv1.PackageInstall {
	if in == nil {
		return nil
	}
	return &dockwellv1.PackageInstall{Packages: Packages(in.Packages), Reboot: in.Reboot, DockerRestarts: in.DockerRestarts, KeepsRunning: in.KeepsRunning, Asked: in.Asked}
}

// InstallFrom reads an install's plan as the API says it; nil for none.
func InstallFrom(p *dockwellv1.PackageInstall) *resource.Install {
	if p == nil {
		return nil
	}
	return &resource.Install{Packages: PackagesFrom(p.GetPackages()), Reboot: p.GetReboot(), DockerRestarts: p.GetDockerRestarts(), KeepsRunning: p.GetKeepsRunning(), Asked: p.GetAsked()}
}

// Reboot is a reboot's plan as the API says it; nil for none.
func Reboot(r *resource.Reboot) *dockwellv1.HostReboot {
	if r == nil {
		return nil
	}
	return &dockwellv1.HostReboot{ControlServer: r.ControlServer, LastTook: Duration(r.LastTook)}
}

// AgentUpgrade is an agent upgrade's plan as the API says it; nil for none.
func AgentUpgrade(u *resource.AgentUpgrade) *dockwellv1.HostAgentUpgrade {
	if u == nil {
		return nil
	}
	return &dockwellv1.HostAgentUpgrade{From: u.From, To: u.To, ScriptSha256: u.ScriptSHA256}
}

// AgentUpgradeFrom reads an agent upgrade's plan as the API says it; nil for none.
func AgentUpgradeFrom(p *dockwellv1.HostAgentUpgrade) *resource.AgentUpgrade {
	if p == nil {
		return nil
	}
	return &resource.AgentUpgrade{From: p.GetFrom(), To: p.GetTo(), ScriptSHA256: p.GetScriptSha256()}
}

// RebootFrom reads a reboot's plan as the API says it; nil for none.
func RebootFrom(p *dockwellv1.HostReboot) *resource.Reboot {
	if p == nil {
		return nil
	}
	return &resource.Reboot{ControlServer: p.GetControlServer(), LastTook: p.GetLastTook().AsDuration()}
}

// unitActions are the API's names for an action on a system service.
var unitActions = map[resource.UnitAction]dockwellv1.SystemServiceAction{
	resource.UnitStart:   dockwellv1.SystemServiceAction_SYSTEM_SERVICE_ACTION_START,
	resource.UnitStop:    dockwellv1.SystemServiceAction_SYSTEM_SERVICE_ACTION_STOP,
	resource.UnitRestart: dockwellv1.SystemServiceAction_SYSTEM_SERVICE_ACTION_RESTART,
	resource.UnitReload:  dockwellv1.SystemServiceAction_SYSTEM_SERVICE_ACTION_RELOAD,
	resource.UnitEnable:  dockwellv1.SystemServiceAction_SYSTEM_SERVICE_ACTION_ENABLE,
	resource.UnitDisable: dockwellv1.SystemServiceAction_SYSTEM_SERVICE_ACTION_DISABLE,
	resource.UnitMask:    dockwellv1.SystemServiceAction_SYSTEM_SERVICE_ACTION_MASK,
	resource.UnitUnmask:  dockwellv1.SystemServiceAction_SYSTEM_SERVICE_ACTION_UNMASK,
}

// UnitAction is an action on a system service as the API says it.
func UnitAction(a resource.UnitAction) dockwellv1.SystemServiceAction { return unitActions[a] }

// UnitActionFrom reads an action on a system service as the API says it; "" for
// none Dockwell knows.
func UnitActionFrom(a dockwellv1.SystemServiceAction) resource.UnitAction {
	for k, v := range unitActions {
		if v == a {
			return k
		}
	}
	return ""
}

// Unit is what an action on a system service does, as the API says it; nil for
// none (ADR 0082).
func Unit(u *resource.Unit) *dockwellv1.HostUnit {
	if u == nil {
		return nil
	}
	return &dockwellv1.HostUnit{
		Name: u.Name, Action: UnitAction(u.Action), WasRunning: u.WasRunning, WasState: u.WasState, WasAtBoot: u.WasAtBoot,
		With: u.With, Triggers: u.Triggers, Guard: dockwellv1.SystemServiceGuard(u.Guard), Confirm: u.Confirm(), DockerRestarts: u.DockerRestarts, Openrc: u.OpenRC, Passkey: u.Passkey(), ReplacesRules: u.ReplacesRules(),
	}
}

// UnitFrom reads what an action on a system service does, as the API says it; nil
// for none.
func UnitFrom(p *dockwellv1.HostUnit) *resource.Unit {
	if p == nil {
		return nil
	}
	return &resource.Unit{
		Name: p.GetName(), Action: UnitActionFrom(p.GetAction()), WasRunning: p.GetWasRunning(), WasState: p.GetWasState(), WasAtBoot: p.GetWasAtBoot(),
		With: p.GetWith(), Triggers: p.GetTriggers(), Guard: resource.UnitGuard(p.GetGuard()), DockerRestarts: p.GetDockerRestarts(), OpenRC: p.GetOpenrc(),
	}
}

// Panel is what stopping or starting a panel does, as the API says it; nil for
// none (ADR 0089).
func Panel(p *resource.Panel) *dockwellv1.HostPanel {
	if p == nil {
		return nil
	}
	return &dockwellv1.HostPanel{Kind: p.Kind, Start: p.Start, Proxy: p.Proxy, Apps: p.Apps, Parts: PanelParts(p.Parts), Stays: p.Stays, Domains: p.Domains, Evidence: p.Evidence}
}

// PanelFrom reads what stopping or starting a panel does, as the API says it; nil
// for none.
func PanelFrom(p *dockwellv1.HostPanel) *resource.Panel {
	if p == nil {
		return nil
	}
	return &resource.Panel{Kind: p.GetKind(), Start: p.GetStart(), Proxy: p.GetProxy(), Apps: p.GetApps(), Parts: PanelPartsFrom(p.GetParts()), Stays: p.GetStays(), Domains: p.GetDomains(), Evidence: p.GetEvidence()}
}

// PanelParts are a panel's own containers and services as the API says them.
func PanelParts(parts []resource.PanelPart) []*dockwellv1.HostPanelPart {
	out := make([]*dockwellv1.HostPanelPart, 0, len(parts))
	for _, p := range parts {
		part := &dockwellv1.HostPanelPart{Name: p.Name, Swarm: p.Swarm, WasRunning: p.WasRunning, WasRestart: p.WasRestart, WasReplicas: p.WasReplicas, WasNetworks: p.WasNetworks}
		for _, port := range p.WasPorts {
			part.WasPorts = append(part.WasPorts, &dockwellv1.HostPanelPort{Protocol: port.Protocol, Target: port.Target, Published: port.Published, Mode: port.Mode})
		}
		out = append(out, part)
	}
	return out
}

// PanelPartsFrom reads a panel's own containers and services as the API says them.
func PanelPartsFrom(parts []*dockwellv1.HostPanelPart) []resource.PanelPart {
	out := make([]resource.PanelPart, 0, len(parts))
	for _, p := range parts {
		part := resource.PanelPart{Name: p.GetName(), Swarm: p.GetSwarm(), WasRunning: p.GetWasRunning(), WasRestart: p.GetWasRestart(), WasReplicas: p.GetWasReplicas(), WasNetworks: p.GetWasNetworks()}
		for _, port := range p.GetWasPorts() {
			part.WasPorts = append(part.WasPorts, resource.PanelPort{Protocol: port.GetProtocol(), Target: port.GetTarget(), Published: port.GetPublished(), Mode: port.GetMode()})
		}
		out = append(out, part)
	}
	return out
}

// PanelKind is a panel's word in the API: PanelKind's value for "coolify" or
// "dokploy", and unspecified for any other.
func PanelKind(kind string) dockwellv1.PanelKind {
	switch kind {
	case resource.PanelCoolify:
		return dockwellv1.PanelKind_PANEL_KIND_COOLIFY
	case resource.PanelDokploy:
		return dockwellv1.PanelKind_PANEL_KIND_DOKPLOY
	}
	return dockwellv1.PanelKind_PANEL_KIND_UNSPECIFIED
}

// PanelKindFrom is a panel's word, "coolify" or "dokploy", from the API's, or ""
// for none.
func PanelKindFrom(k dockwellv1.PanelKind) string {
	switch k {
	case dockwellv1.PanelKind_PANEL_KIND_COOLIFY:
		return resource.PanelCoolify
	case dockwellv1.PanelKind_PANEL_KIND_DOKPLOY:
		return resource.PanelDokploy
	case dockwellv1.PanelKind_PANEL_KIND_UNSPECIFIED:
	}
	return ""
}

// Packages are an install's packages as the API says them.
func Packages(ps []resource.InstallPackage) []*dockwellv1.PackageUpdate {
	out := make([]*dockwellv1.PackageUpdate, 0, len(ps))
	for _, p := range ps {
		u := &dockwellv1.PackageUpdate{Name: p.Name, Architecture: p.Architecture, Installed: p.From, Available: p.To, Origin: p.Origin, Security: p.Security}
		switch {
		case p.Reboot:
			u.Effect = dockwellv1.PackageEffect_PACKAGE_EFFECT_REBOOT
		case p.Docker:
			u.Effect = dockwellv1.PackageEffect_PACKAGE_EFFECT_DOCKER_RESTART
		}
		out = append(out, u)
	}
	return out
}

// PackagesFrom reads an install's packages as the API says them.
func PackagesFrom(ps []*dockwellv1.PackageUpdate) []resource.InstallPackage {
	out := make([]resource.InstallPackage, 0, len(ps))
	for _, u := range ps {
		out = append(out, resource.InstallPackage{
			Name: u.GetName(), Architecture: u.GetArchitecture(), From: u.GetInstalled(), To: u.GetAvailable(), Origin: u.GetOrigin(), Security: u.GetSecurity(),
			Reboot: u.GetEffect() == dockwellv1.PackageEffect_PACKAGE_EFFECT_REBOOT, Docker: u.GetEffect() == dockwellv1.PackageEffect_PACKAGE_EFFECT_DOCKER_RESTART,
		})
	}
	return out
}

// PanelChecks are what was checked of a panel's domains, as the API says them.
func PanelChecks(checks []resource.PanelCheck) []*dockwellv1.PanelDomainCheck {
	out := make([]*dockwellv1.PanelDomainCheck, 0, len(checks))
	for i := range checks {
		c := &checks[i]
		pc := &dockwellv1.PanelDomainCheck{Domain: c.Domain, Mentions: c.Mentions, Held: c.Held, Scanned: c.Scanned, Unsure: c.Unsure, AskedFrom: c.AskedFrom, RedirectsTo: c.RedirectsTo, RedirectTemporary: c.RedirectTemporary}
		for _, p := range c.Probes {
			pc.Probes = append(pc.Probes, &dockwellv1.PanelProbe{Path: p.Path, Answer: p.Answer, Open: p.Open})
		}
		out = append(out, pc)
	}
	return out
}

// PanelChecksFrom reads what was checked of a panel's domains, as the API says them.
func PanelChecksFrom(checks []*dockwellv1.PanelDomainCheck) []resource.PanelCheck {
	out := make([]resource.PanelCheck, 0, len(checks))
	for _, c := range checks {
		rc := resource.PanelCheck{Domain: c.GetDomain(), Mentions: c.GetMentions(), Held: c.GetHeld(), Scanned: c.GetScanned(), Unsure: c.GetUnsure(), AskedFrom: c.GetAskedFrom(), RedirectsTo: c.GetRedirectsTo(), RedirectTemporary: c.GetRedirectTemporary()}
		for _, p := range c.GetProbes() {
			rc.Probes = append(rc.Probes, resource.PanelProbe{Path: p.GetPath(), Answer: p.GetAnswer(), Open: p.GetOpen()})
		}
		out = append(out, rc)
	}
	return out
}

// Provider is a step at Cloudflare as the API says it: what it does, where and to
// what, never what applying it needs beyond (ADR 0104); nil for none.
func Provider(p *resource.ProviderStep) *dockwellv1.ProviderStep {
	if p == nil {
		return nil
	}
	return &dockwellv1.ProviderStep{Provider: p.Provider, ProviderKind: p.ProviderKind, Action: dockwellv1.ProviderAction(p.Action), Target: p.Target, CertificateUnverified: p.CertificateUnverified, //nolint:gosec // a small enum
		Name: p.Name, Was: p.Was, To: p.To, Routing: p.Routing, DelegationConfirmedAt: p.DelegationConfirmedAt}
}

// ProviderFrom reads a step at Cloudflare as the API says it; nil for none. What
// applying it needs is found again by planning it.
func ProviderFrom(p *dockwellv1.ProviderStep) *resource.ProviderStep {
	if p == nil {
		return nil
	}
	return &resource.ProviderStep{Provider: p.GetProvider(), ProviderKind: p.GetProviderKind(), Action: resource.ProviderAction(p.GetAction()), Target: p.GetTarget(), Name: p.GetName(), Was: p.GetWas(), To: p.GetTo(), Routing: p.GetRouting()}
}
