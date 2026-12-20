// SPDX-License-Identifier: AGPL-3.0-only

package apicli

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/durationpb"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/gen/dockwell/v1/dockwellv1connect"
	"github.com/dockwell/dockwell/internal/changesummary"
	"github.com/dockwell/dockwell/internal/resource"
	servicekind "github.com/dockwell/dockwell/internal/resource/service"
)

// GroupID is the help group the API commands are listed under.
const GroupID = "api"

// The environment variables that say which control plane to call, and
// with which API token.
const (
	EnvURL   = "DOCKWELL_URL"
	EnvToken = "DOCKWELL_TOKEN"
)

// Commands returns a command for each noun, with a command under it for
// each of its methods, and a command for each kind of resource with
// create, update and delete under it.
func Commands(env *Env, methods []*Method, nouns []Noun, kinds []*Kind) ([]*cobra.Command, error) {
	env.commands = commandNames(methods)
	var out []*cobra.Command
	parents := map[string]*cobra.Command{}
	opts := map[string]*options{}
	for _, n := range nouns {
		o := &options{}
		cmd := nounCommand(n.Name, n.Short, n.Long, o)
		parents[n.Name], opts[n.Name] = cmd, o
		out = append(out, cmd)
	}
	var replicas *cobra.Command
	if databases := parents["databases"]; databases != nil {
		replicas = &cobra.Command{Use: "replicas", Short: "Plan and inspect database replicas"}
		databases.AddCommand(replicas)
	}
	replicaCommands := 0
	for _, m := range methods {
		parent, ok := parents[m.Noun]
		if !ok {
			return nil, fmt.Errorf("%s has no noun %s; run make generate", m.Name, m.Noun)
		}
		method := m
		if verb, ok := strings.CutPrefix(m.Verb, "replica-"); m.Noun == "databases" && ok {
			parent = replicas
			replicaCommands++
			leaf := *m
			leaf.Verb = verb
			method = &leaf
		}
		cmd, err := methodCommand(env, method, opts[m.Noun])
		if err != nil {
			return nil, err
		}
		parent.AddCommand(cmd)
	}
	for _, k := range kinds {
		// A kind whose noun a service's methods have already, such as
		// secrets, adds its verbs to that noun.
		cmd, err := kindCommand(env, k, parents[k.Noun], opts[k.Noun])
		if err != nil {
			return nil, err
		}
		if _, ok := parents[k.Noun]; !ok {
			out = append(out, cmd)
		}
	}
	if databases := parents["databases"]; replicaCommands > 0 {
		updateNounCount(databases, 1-replicaCommands)
	}
	if dockerCmd, ok := parents["docker"]; ok {
		dockerCmd.AddCommand(dockerCleanupCommand(env, opts["docker"]))
		updateNounCount(dockerCmd, 1)
	}
	return out, nil
}

func updateNounCount(cmd *cobra.Command, delta int) {
	old := cmd.Short
	cmd.Short = nounCount(old, delta)
	cmd.Long = strings.Replace(cmd.Long, old, cmd.Short, 1)
}

func nounCount(short string, delta int) string {
	const prefix = ", and "
	const suffix = " more"
	if i := strings.LastIndex(short, prefix); i >= 0 && strings.HasSuffix(short, suffix) {
		num := short[i+len(prefix) : len(short)-len(suffix)]
		if n, err := strconv.Atoi(num); err == nil {
			return short[:i+len(prefix)] + strconv.Itoa(n+delta) + suffix
		}
	}
	if delta > 0 {
		return short + ", and " + strconv.Itoa(delta) + " more"
	}
	return short
}

// commandNames replaces the name of each method in a message, such as
// "ListServers", with its command, "dockwell servers list".
func commandNames(methods []*Method) *strings.Replacer {
	sorted := slices.Clone(methods)
	// Longer names first, so none is taken for the start of another.
	slices.SortFunc(sorted, func(a, b *Method) int { return len(b.Name) - len(a.Name) })
	var pairs []string
	for _, m := range sorted {
		name := m.Name[strings.LastIndex(m.Name, ".")+1:]
		verb := m.Verb
		if leaf, ok := strings.CutPrefix(verb, "replica-"); m.Noun == "databases" && ok {
			verb = "replicas " + leaf
		}
		pairs = append(pairs, name, "dockwell "+m.Noun+" "+verb)
	}
	return strings.NewReplacer(pairs...)
}

// nounCommand holds a noun's verbs, and the flags they share.
func nounCommand(name, short, long string, o *options) *cobra.Command {
	cmd := &cobra.Command{
		Use:     name,
		Short:   short,
		Long:    strings.TrimSpace(short + ".\n\n" + long),
		GroupID: GroupID,
		Args:    noVerb,
		RunE:    func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
		// A verb two letters off, as "lsit" for list, is named.
		SuggestionsMinimumDistance: 2,
	}
	settingsFlags(cmd, o)
	return cmd
}

// noVerb refuses a command that holds others, run with what isn't one of
// them, as a mistyped verb, as a usage error that points to its help.
func noVerb(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return nil
	}
	msg := fmt.Sprintf("%s has no command %q", cmd.CommandPath(), args[0])
	if near := cmd.SuggestionsFor(args[0]); len(near) > 0 {
		msg += ", though it has " + near[0]
	}
	return usage(fmt.Errorf("%s. Run %q to see its commands", msg, cmd.CommandPath()+" --help"))
}

// settingsFlags are the flags every API command takes.
func settingsFlags(cmd *cobra.Command, o *options) {
	pf := cmd.PersistentFlags()
	pf.StringVar(&o.settings.URL, "url", "",
		"the control plane, such as https://panel.acme.dev; defaults to "+EnvURL+", then the one dockwell login signed in to")
	pf.StringVar(&o.settings.Token, "token", "",
		"the API token; defaults to "+EnvToken+", then the one dockwell login stored. Set it there rather than here, so it stays out of the process list")
	pf.BoolVar(&o.json, "json", false, "print what the API returns as JSON, in the shape REST returns it; one message to a line when there are several")
}

// argument names a command's argument from its field's help: "The
// change's ID." is "the change's ID".
func argument(f Field) string {
	help := strings.TrimSuffix(firstSentence(f.Help), ".")
	if help == "" {
		return "its " + f.Path
	}
	return strings.ToLower(help[:1]) + help[1:]
}

func firstSentence(s string) string {
	if i := strings.Index(s, ". "); i >= 0 {
		return s[:i+1]
	}
	return s
}

func methodCommand(env *Env, m *Method, o *options) (*cobra.Command, error) {
	use := m.Verb
	var arg *Field
	for i := range m.Fields {
		if m.Fields[i].Arg {
			arg = &m.Fields[i]
		}
	}
	if arg != nil {
		name := "<" + FlagName(arg.Path) + ">"
		if arg.OptionalArg {
			name = "[" + name + "]"
		}
		use += " " + name
	}
	long := m.Long
	plans, err := proposes(m)
	if err != nil {
		return nil, err
	}
	rotation := m.Procedure == dockwellv1connect.ChangeServicePlanSshKeyRotationProcedure
	switch {
	case rotation:
		long += "\n\nReview the prefilled plan in the panel with a passkey. Use --change ID to follow its waves with your local SSH client."
	case m.Procedure == dockwellv1connect.ChangeServicePlanDockerUpgradeProcedure:
		long += "\n\nIt prints a link to review these settings in the panel. A signed-in install admin or owner must plan the upgrade and approve it with a passkey."
	case plans:
		long += "\n\nIt shows the plan and asks before applying it. --yes applies it without asking, and --plan-only leaves it planned, to apply later or in the panel."
	case m.Effect == dockwellv1.Effect_EFFECT_APPLY:
		long += "\n\nIt asks first. --yes goes ahead without asking."
	case m.Effect == dockwellv1.Effect_EFFECT_DESTRUCTIVE:
		long += "\n\nIt removes data or cuts off access, which no API token may do, so do it in the panel."
	}
	isDeploy := m.Procedure == dockwellv1connect.ServiceServiceDeployServiceProcedure
	if isDeploy {
		long += "\n\n--wait applies and follows the deploy for up to --timeout (default 30 minutes). " +
			"Exit codes are 0 healthy, 1 failed, 4 waiting for approval at the deadline, 5 timed out, 6 rolled back, and 7 discarded. " +
			"With --deploy-origin, interrupted proposals are retried."
	}
	if m.HTTP != "" {
		long += "\n\nAPI: " + m.HTTP
	} else {
		long += "\n\nAPI: " + strings.TrimPrefix(m.Procedure, "/") + ", a stream"
	}
	cmd := &cobra.Command{
		Use:   use,
		Short: m.Short,
		Long:  strings.TrimSpace(long),
	}
	cmd.Args = func(cmd *cobra.Command, args []string) error {
		switch {
		case arg != nil && arg.OptionalArg && len(args) > 1:
			return usage(fmt.Errorf("%s takes at most one argument, %s. Run %q to see how to use it", cmd.CommandPath(), argument(*arg), cmd.CommandPath()+" --help"))
		case arg != nil && !arg.OptionalArg && len(args) != 1:
			return usage(fmt.Errorf("%s takes one argument, %s. Run %q to see how to use it", cmd.CommandPath(), argument(*arg), cmd.CommandPath()+" --help"))
		case arg == nil && len(args) > 0:
			return usage(fmt.Errorf("%s takes no arguments, but got %q. Run %q to see how to use it", cmd.CommandPath(), args[0], cmd.CommandPath()+" --help"))
		}
		return nil
	}
	if plans && !rotation || m.Effect == dockwellv1.Effect_EFFECT_APPLY {
		cmd.Flags().BoolVarP(&o.yes, "yes", "y", false, "apply without asking")
	}
	if plans && !rotation {
		cmd.Flags().BoolVar(&o.planOnly, "plan-only", false, "show the plan and leave it planned, without applying it")
	}
	if isDeploy {
		cmd.Flags().BoolVar(&o.wait, "wait", false, "apply without asking and wait for the deployment to finish")
		cmd.Flags().DurationVar(&o.deployTimeout, "timeout", defaultDeployTimeout, "time to wait for the deploy, including approval and rollout")
		cmd.MarkFlagsMutuallyExclusive("wait", "plan-only")
	}
	var batch, perPool uint32
	var pause time.Duration
	var noCanary, keepGoing bool
	var sshOpts sshOptions
	if rotation {
		flags := cmd.Flags()
		flags.StringVar(&sshOpts.file, "key", "", "local .pub file for the new or kept key")
		flags.StringVar(&sshOpts.change, "change", "", "follow an approved SSH key change by ID")
		flags.BoolVar(&sshOpts.generate, "new", false, "run your local ssh-keygen for a new Ed25519 key")
		flags.BoolVar(&sshOpts.prove, "prove", true, "sign in locally with the kept identity as each wave starts")
		flags.Uint32Var(&batch, "batch", 0, "servers per wave after the canary")
		flags.DurationVar(&pause, "pause", 0, "time between waves")
		flags.BoolVar(&noCanary, "no-canary", false, "start Add with a full wave")
		flags.BoolVar(&keepGoing, "keep-going", false, "continue after a failed server")
	}
	if m.Procedure == dockwellv1connect.ChangeServicePlanDockerUpgradeProcedure {
		flags := cmd.Flags()
		flags.Uint32Var(&perPool, "per-pool", 1, "maximum servers from each pool per wave")
		flags.Uint32Var(&batch, "batch", 0, "maximum servers per wave after the canary")
		flags.DurationVar(&pause, "pause", 0, "time between waves, such as 30s")
		flags.BoolVar(&noCanary, "no-canary", false, "start with a full wave")
		flags.BoolVar(&keepGoing, "keep-going", false, "accepted for compatibility, Docker upgrades always stop on failure")
	}
	var b *binding
	if m.Call != nil {
		if b, err = bind(cmd.Flags(), env, m.Call.NewRequest().ProtoReflect().Descriptor(), m.Fields); err != nil {
			return nil, fmt.Errorf("%s: %w", m.Name, err)
		}
	}
	if m.Procedure == dockwellv1connect.ChangeServicePlanDockerUpgradeProcedure {
		if err := cmd.Flags().MarkHidden("check-drain"); err != nil {
			return nil, err
		}
	}
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if m.Call == nil {
			return fmt.Errorf("the CLI can't call %s yet, as it streams requests. Use the panel", m.Name)
		}
		if isDeploy && cmd.Flags().Changed("timeout") && (!o.wait || o.deployTimeout <= 0) {
			return usage(errors.New("--timeout applies only to a deploy that waits. Pass --wait and a positive duration, such as 20m"))
		}
		req := m.Call.NewRequest()
		if err := b.apply(req.ProtoReflect(), args); err != nil {
			return err
		}
		if ask, ok := req.(*dockwellv1.PlanDockerUpgradeRequest); ok {
			if ask.Version != "" && ask.Major != 0 {
				return usage(errors.New("--version and --major select different targets. Pass just one"))
			}
			if cmd.Flags().Changed("per-pool") || cmd.Flags().Changed("batch") || cmd.Flags().Changed("pause") || cmd.Flags().Changed("no-canary") || cmd.Flags().Changed("keep-going") {
				if ask.Rollout != nil {
					return usage(errors.New("--rollout already specifies the waves. Pass it alone or use individual wave flags"))
				}
				ask.Rollout = &dockwellv1.FleetRollout{BatchSize: batch, Pause: durationpb.New(pause), NoCanary: noCanary, KeepGoing: keepGoing}
				if cmd.Flags().Changed("per-pool") {
					ask.Rollout.PerPool = &perPool
				}
			}
		}
		r := &runner{env: env, opts: o, command: cmd.CommandPath(), inline: b.inline()}
		if ask, ok := req.(*dockwellv1.PlanSshKeyRotationRequest); ok {
			if batch != 0 || pause != 0 || noCanary || keepGoing {
				if ask.Rollout != nil {
					return usage(errors.New("--rollout already specifies the waves. Pass it alone or use individual wave flags"))
				}
				if pause < 0 {
					return usage(errors.New("the pause between waves is negative. Set --pause to zero or a positive duration"))
				}
				ask.Rollout = &dockwellv1.FleetRollout{BatchSize: batch, Pause: durationpb.New(pause), NoCanary: noCanary, KeepGoing: keepGoing}
			}
			return r.rotateSSH(cmd.Context(), ask, sshOpts)
		}
		return r.method(cmd.Context(), m, req)
	}
	return cmd, nil
}

// proposers says, of each plan method that returns a change, whether it
// proposes a new one, with a plan to show and apply, as ProposeChange,
// UndoChange, RestartService, PlanInstallUpdates, PlanReboot, PlanAgentUpgrade, PlanRemoveServer, PlanSystemServiceAction, PlanServerLabels, PlanCordonServer, PlanUncordonServer, PlanDrainServer, ScaleService, PlanStopPanel, PlanStartPanel, PlanPanelDomains, RevertDrift, AdoptDrift, RestoreBackup and ImportCompose do. DiscardChange returns the
// change it ended, which is only printed. A plan method that returns a
// change and isn't here fails the commands' building, and so their tests.
var proposers = map[string]bool{
	"dockwell.v1.ChangeService.ProposeChange":                true,
	"dockwell.v1.ChangeService.UndoChange":                   true,
	"dockwell.v1.ChangeService.RevertDrift":                  true,
	"dockwell.v1.ChangeService.AdoptDrift":                   true,
	"dockwell.v1.ChangeService.RestartService":               true,
	"dockwell.v1.ChangeService.PlanInstallUpdates":           true,
	"dockwell.v1.ChangeService.PlanReboot":                   true,
	"dockwell.v1.ChangeService.PlanSshKeyRotation":           true,
	"dockwell.v1.ChangeService.PlanDockerUpgrade":            true,
	"dockwell.v1.ChangeService.PlanAgentUpgrade":             true,
	"dockwell.v1.ChangeService.PlanServerMesh":               true,
	"dockwell.v1.ChangeService.PlanHetznerProject":           true,
	"dockwell.v1.ChangeService.PlanCloudProject":             true,
	"dockwell.v1.ChangeService.PlanResolveCloudCreate":       true,
	"dockwell.v1.ChangeService.PlanProvisionServer":          true,
	"dockwell.v1.ChangeService.PlanDeleteCloudServer":        true,
	"dockwell.v1.ChangeService.PlanFleetEntry":               true,
	"dockwell.v1.ChangeService.PlanRemoveServer":             true,
	"dockwell.v1.ChangeService.PlanHostToolbox":              true,
	"dockwell.v1.ChangeService.PlanSystemServiceAction":      true,
	"dockwell.v1.ChangeService.PlanServerLabels":             true,
	"dockwell.v1.ChangeService.PlanCordonServer":             true,
	"dockwell.v1.ChangeService.PlanUncordonServer":           true,
	"dockwell.v1.ChangeService.PlanFleetPlacement":           true,
	"dockwell.v1.ChangeService.PlanDrainServer":              true,
	"dockwell.v1.ChangeService.DiscardChange":                false,
	"dockwell.v1.ComposeService.ImportCompose":               true,
	"dockwell.v1.ComposeService.AdoptCompose":                true,
	"dockwell.v1.ComposeService.PlanComposeWorkspace":        true,
	"dockwell.v1.ComposeService.PlanFromComposeTemplate":     true,
	"dockwell.v1.CatalogService.InstallCatalogEntry":         true,
	"dockwell.v1.CatalogService.UpgradeCatalogInstall":       true,
	"dockwell.v1.CatalogService.SetCatalogCompanion":         true,
	"dockwell.v1.CatalogService.SetCatalogNeed":              true,
	"dockwell.v1.CatalogService.OpenCatalogInstall":          true,
	"dockwell.v1.CatalogService.SettleCatalogOwner":          true,
	"dockwell.v1.CatalogService.SetCatalogOwnerEmail":        true,
	"dockwell.v1.CatalogService.RestoreCatalogNeed":          true,
	"dockwell.v1.CatalogService.SetCatalogSource":            true,
	"dockwell.v1.CatalogService.RemoveCatalogSource":         true,
	"dockwell.v1.ContainerService.AdoptContainer":            true,
	"dockwell.v1.DockerService.PlanDockerContainerLogging":   true,
	"dockwell.v1.DockerService.PlanDockerMaintenance":        true,
	"dockwell.v1.DockerService.PlanDockerNetworkAttachment":  true,
	"dockwell.v1.ServiceService.DeployService":               true,
	"dockwell.v1.ServiceService.RelocateService":             true,
	"dockwell.v1.ServiceService.ScaleService":                true,
	"dockwell.v1.ServiceService.RollBackService":             true,
	"dockwell.v1.ServiceService.AddServicePort":              true,
	"dockwell.v1.ServiceService.ChangeServiceRuntime":        true,
	"dockwell.v1.ServiceService.UpgradeService":              true,
	"dockwell.v1.ServiceService.MoveService":                 true,
	"dockwell.v1.BackupService.RestoreBackup":                true,
	"dockwell.v1.BackupService.UseDestinationAsConnection":   true,
	"dockwell.v1.DomainService.SetCustomCertificate":         true,
	"dockwell.v1.DomainService.PlanDnsProviderMove":          true,
	"dockwell.v1.DomainService.PlanFleetDomain":              true,
	"dockwell.v1.DomainService.PlanIngressJoin":              true,
	"dockwell.v1.DomainService.PlanTestAddress":              true,
	"dockwell.v1.WebsiteService.CreateWebsite":               true,
	"dockwell.v1.WebsiteService.UpdateWebsite":               true,
	"dockwell.v1.WebsiteService.DeleteWebsite":               true,
	"dockwell.v1.WebsiteService.BatchUpdateWebsites":         true,
	"dockwell.v1.ImportService.ImportOnePanel":               true,
	"dockwell.v1.ImportService.ImportCoolify":                true,
	"dockwell.v1.ImportService.ImportDokploy":                true,
	"dockwell.v1.ImportService.PlanStopPanel":                true,
	"dockwell.v1.ImportService.PlanPanelDomains":             true,
	"dockwell.v1.ImportService.PlanStartPanel":               true,
	"dockwell.v1.DatabaseService.AddDatabaseReplica":         true,
	"dockwell.v1.DatabaseService.PlanRemainingFailoverSteps": true,
	"dockwell.v1.DatabaseService.ConfigureDatabaseFailover":  true,
	"dockwell.v1.DatabaseService.PromoteDatabaseReplica":     true,
	"dockwell.v1.DatabaseService.RebuildDatabaseReplica":     true,
	"dockwell.v1.DatabaseService.RemoveDatabaseReplica":      true,
	"dockwell.v1.DatabaseService.CreateDatabaseUser":         true,
	"dockwell.v1.DatabaseService.CreateLogicalDatabase":      true,
	"dockwell.v1.DatabaseService.DeleteLogicalDatabase":      true,
	"dockwell.v1.DatabaseService.PlanDatabaseImport":         true,
	"dockwell.v1.DatabaseService.ChangeDatabasePassword":     true,
	"dockwell.v1.DatabaseService.BoundClickHouseLogs":        true,
	"dockwell.v1.DatabaseService.ConnectDatabase":            true,
	"dockwell.v1.DatabaseService.SetDatabaseExternalAccess":  true,
	"dockwell.v1.ConnectionService.ConnectCustom":            true,
	"dockwell.v1.ConnectionService.ConnectStorage":           true,
	"dockwell.v1.ConnectionService.CreateCustomConnection":   true,
	"dockwell.v1.ConnectionService.DisconnectCustom":         true,
	"dockwell.v1.ConnectionService.DisconnectStorage":        true,
	"dockwell.v1.PreviewService.OpenPreview":                 true,
	"dockwell.v1.PreviewService.RedeployPreview":             true,
	"dockwell.v1.PreviewService.ClosePreview":                true,
	"dockwell.v1.PreviewService.PlanPreviewPolicy":           true,
	"dockwell.v1.PreviewService.SharePreviewValue":           true,
}

// proposes reports a method that proposes a new change, by what it does,
// as proposers says: its command shows the plan and asks before applying
// it, and takes --plan-only.
func proposes(m *Method) (bool, error) {
	if m.Call == nil || m.Effect != dockwellv1.Effect_EFFECT_PLAN || !carriesChange(m.Call.Response()) {
		return false, nil
	}
	p, ok := proposers[m.Name]
	if !ok {
		return false, fmt.Errorf("%s plans and returns a change, but the CLI doesn't know whether it proposes one to apply. "+
			"Say so in proposers, in internal/cli/apicli/commands.go", m.Name)
	}
	return p, nil
}

// carriesChange reports a response with a change in it, as each method
// that proposes one returns.
func carriesChange(md protoreflect.MessageDescriptor) bool {
	fields := md.Fields()
	for i := range fields.Len() {
		if m := fields.Get(i).Message(); m != nil && m.FullName() == "dockwell.v1.Change" {
			return true
		}
	}
	return false
}

// holdsOthers says whether a kind is a scope that other resources live in, which
// can be deleted with them (Edit.with_contents): a project or an environment.
func holdsOthers(kind resource.Kind) bool {
	return kind == "project" || kind == "environment"
}

// changeSummary is what a change the CLI proposes is titled, unless --summary says
// otherwise, in the words the panel titles the same change, so Activity reads one
// way whichever made it (#796): "Run nginx:1.27 as web", "Send git.example.com to
// gitea", "Run backup on a schedule", "Change the app web", "Delete the task backup",
// "Remove the variable LOG_LEVEL".
func changeSummary(verb string, kind resource.Kind, name string, spec *resourcev1.Spec) (string, *dockwellv1.ChangeSummary) {
	if kind == "drain" {
		switch verb {
		case "pause":
			return "Pause log drain " + name, nil
		case "resume":
			return "Resume log drain " + name, nil
		}
	}
	message := resourceSummary(verb, kind, name, spec)
	return changesummary.English(message), message
}

func resourceSummary(verb string, kind resource.Kind, name string, spec *resourcev1.Spec) *dockwellv1.ChangeSummary {
	if verb == "create" {
		switch {
		case spec.GetService().GetApp().GetImage() != "":
			return changesummary.New(changesummary.RunImage, map[string]string{"image": spec.GetService().GetApp().GetImage(), "name": name})
		case spec.GetRoute().GetDomain() != "" && spec.GetRoute().GetService() != "":
			return changesummary.New(changesummary.RouteDomain, map[string]string{"domain": spec.GetRoute().GetDomain(), "service": spec.GetRoute().GetService()})
		case kind == "task":
			return changesummary.New(changesummary.RunScheduledTask, map[string]string{"name": name})
		case kind == "dns.provider":
			return changesummary.New(changesummary.AddDNSProvider, map[string]string{"name": name})
		}
	}
	return changesummary.New(changesummary.ResourceAction, map[string]string{"verb": verb, "kind": string(kind), "name": cmp.Or(spec.GetRoute().GetDomain(), name)})
}

// ChangeNoun is what a change's title calls a kind, as changeSummary words it: the
// panel's name for it where it has one, else its own in words. The panel words each
// in the reader's language, and a test holds it to every kind there is (#1049).
func ChangeNoun(kind resource.Kind) string {
	return changesummary.ProductNoun(kind)
}

// kindVerbs are the commands for a kind of resource.
var kindVerbs = []struct{ verb, short, long string }{
	{"create", "Create %s", "Proposes a change that creates %s %s, shows its plan and asks before applying it."},
	{"update", "Change %s's spec", "Proposes a change that sets the whole spec of %s %s: a field you leave out is cleared. It shows the plan, which says what changes, and asks before applying it."},
	{"delete", "Delete %s", "Proposes a change that deletes %s %s, shows its plan and asks before applying it."},
}

// kindCommand makes a kind's verbs, under parent with its options, or
// under a noun of its own when parent is nil.
func kindCommand(env *Env, k *Kind, parent *cobra.Command, o *options) (*cobra.Command, error) {
	specField := (&resourcev1.Spec{}).ProtoReflect().Descriptor().Fields().ByName(protoreflect.Name(k.Field))
	if specField == nil || specField.Message() == nil {
		return nil, fmt.Errorf("the spec has no kind %s; run make generate", k.Field)
	}
	blank := (&resourcev1.Spec{}).ProtoReflect().NewField(specField).Message().Interface()
	kind, ok := env.Kinds.KindOf(blank)
	if !ok {
		return nil, fmt.Errorf("dockwell doesn't know the kind whose spec is %s, so it can't make its commands. Run make generate", specField.Message().FullName())
	}
	t, err := env.Kinds.Type(kind)
	if err != nil {
		return nil, err
	}
	what := kindWords(kind)
	if parent == nil {
		o = &options{}
		parent = &cobra.Command{
			Use:     k.Noun,
			Short:   "Create, update or delete " + what + "s",
			Long:    strings.TrimSpace(k.Short + ".\n\n" + k.Long + "\n\nEach command proposes a change, shows its plan, and asks before applying it."),
			GroupID: GroupID,
			Args:    noVerb,
			RunE:    func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
			// A verb two letters off, as "lsit" for list, is named.
			SuggestionsMinimumDistance: 2,
		}
		settingsFlags(parent, o)
	}
	unplaced := resource.RunsOnNoServer(t)
	verbs := kindVerbs
	if kind == "drain" {
		verbs = slices.Clone(verbs)
		for _, op := range []string{"pause", "resume"} {
			verbs = append(verbs, struct{ verb, short, long string }{op, op + " %s", "Plan a change to " + op + " %s %s."})
		}
	}
	for _, v := range verbs {
		cmd := &cobra.Command{
			Use:   v.verb + " <name>",
			Short: fmt.Sprintf(v.short, withArticle(what)),
			Long:  fmt.Sprintf(v.long, what, "<name>"),
		}
		cmd.Args = func(cmd *cobra.Command, args []string) error {
			if len(args) != 1 {
				return usage(fmt.Errorf("%s takes one argument, the %s's name. Run %q to see how to use it", cmd.CommandPath(), what, cmd.CommandPath()+" --help"))
			}
			return nil
		}
		where := scopeFlags(cmd, t.Level(), what, unplaced)
		var summary string
		example, _ := changeSummary(v.verb, kind, "web", nil)
		cmd.Flags().StringVar(&summary, "summary", "", "what the change is for, in your words, for the timeline; defaults to what the command does, such as \""+example+"\"")
		cmd.Flags().BoolVarP(&o.yes, "yes", "y", false, "apply without asking")
		cmd.Flags().BoolVar(&o.planOnly, "plan-only", false, "show the plan and leave it planned, without applying it")
		var b *binding
		var environment string
		toggle := v.verb == "pause" || v.verb == "resume"
		if v.verb != "delete" && !toggle {
			fields := slices.Clone(k.Fields)
			if kind == "drain" {
				cmd.Flags().StringVar(&environment, "environment", "", "include the services now in this environment, by name or ID")
				fields = slices.DeleteFunc(fields, func(f Field) bool { return f.Path == "replica_key" || f.Path == "connection_revision" })
				for i := range fields {
					if fields[i].Path == "sources" {
						fields[i].Flag = "send"
					}
				}
			}
			if kind == "connection" {
				for i := range fields {
					if fields[i].Path == "loki.password" {
						fields[i].Flag = "password"
					}
				}
			}
			if b, err = bind(cmd.Flags(), env, specField.Message(), fields); err != nil {
				return nil, fmt.Errorf("%s: %w", k.Noun, err)
			}
		}
		// A project or an environment can go with what lives in it, in one change (ADR 0074).
		var contents bool
		if v.verb == "delete" && holdsOthers(kind) {
			cmd.Flags().BoolVar(&contents, "with-contents", false,
				"delete what lives in it too, in the same change: its apps, routes, volumes, variables and secrets. The plan lists each")
		}
		// An update of a service keeps the values of its own it doesn't set, as some read
		// back hidden and would otherwise be emptied (ADR 0081).
		var removeEnv []string
		keepsEnv := v.verb == "update" && kind == servicekind.Kind
		if keepsEnv {
			cmd.Flags().StringArrayVar(&removeEnv, "remove-env", nil,
				"one of its own environment variables to take out; repeat it for each. Every other one it has and this doesn't set stays as it is")
		}
		keepsReach := v.verb == "update" && kind == "dns.provider"
		if keepsReach {
			cmd.Long += " It keeps every-project reach unless you pass --every-project=false."
		}
		verb := v.verb
		cmd.RunE = func(cmd *cobra.Command, args []string) error {
			name := args[0]
			edit := &dockwellv1.Edit{Resource: &dockwellv1.ResourceRef{Name: name}}
			if verb == "delete" {
				edit.Resource.Kind, edit.Delete, edit.WithContents = string(kind), true, contents
			} else if !toggle {
				spec := &resourcev1.Spec{}
				m := spec.ProtoReflect().Mutable(specField).Message()
				if err := b.apply(m, nil); err != nil {
					return err
				}
				edit.Spec = spec
			}
			where.apply(edit)
			text := summary
			var message *dockwellv1.ChangeSummary
			if text == "" && kind != "updates.schedule" {
				text, message = changeSummary(verb, kind, name, edit.GetSpec())
			}
			req := &dockwellv1.ProposeChangeRequest{Summary: text, SummaryMessage: message, Edits: []*dockwellv1.Edit{edit}}
			r := &runner{env: env, opts: o, command: cmd.CommandPath(), choiceFlag: where.flagFor}
			if kind == "drain" && verb != "delete" {
				if err := r.prepareLogDrain(cmd, edit, verb, environment); err != nil {
					return err
				}
			}
			if c := edit.GetSpec().GetConnection(); slices.Contains(drainKinds, c.GetKind()) {
				// With an explicit ingest kind and no endpoint flag, --url names
				// the ingest endpoint. Never use that value for control-plane RPCs.
				urlKind := c.GetKind() == resourcev1.LinkKind_LINK_KIND_LOKI || c.GetKind() == resourcev1.LinkKind_LINK_KIND_OTLP || c.GetKind() == resourcev1.LinkKind_LINK_KIND_HTTPS_JSON
				if urlKind && c.GetLoki().GetUrl() == "" && c.GetOtlp().GetUrl() == "" && c.GetHttpsJson().GetUrl() == "" && cmd.Flags().Changed("url") {
					endpoint := o.settings.URL
					o.settings.URL = ""
					switch c.GetKind() {
					case resourcev1.LinkKind_LINK_KIND_LOKI:
						if c.Loki == nil {
							c.Loki = &resourcev1.ConnectionLoki{}
						}
						c.Loki.Url = endpoint
					case resourcev1.LinkKind_LINK_KIND_HTTPS_JSON:
						if c.HttpsJson == nil {
							c.HttpsJson = &resourcev1.ConnectionHttpsJson{}
						}
						c.HttpsJson.Url = endpoint
					default:
						if c.Otlp == nil {
							c.Otlp = &resourcev1.ConnectionOtlp{}
						}
						c.Otlp.Url = endpoint
					}
				}
				if verb == "create" && !cmd.Flags().Changed("reach") && len(c.GetProjects()) == 0 {
					c.Reach = resourcev1.ConnectionReach_CONNECTION_REACH_EVERY
				}
			}
			if keepsEnv {
				if err := r.keepOwnEnv(cmd.Context(), edit, removeEnv); err != nil {
					return err
				}
			}
			if keepsReach && !cmd.Flags().Changed("every-project") {
				if err := r.keepEveryProject(cmd.Context(), edit); err != nil {
					return err
				}
			}
			return r.kind(cmd, req, verb, kind, name, k.Noun)
		}
		parent.AddCommand(cmd)
	}
	return parent, nil
}

// placement holds the flags that say where a resource lives, and where it
// runs, by its kind's level. Each is left out while there is one to
// choose from (PRD principle 4): the API says when there is a choice.
type placement struct {
	level                resource.Level
	project, environment string
	// on are the servers a service runs on, and server the one a
	// container or firewall rule is on.
	on                   []string
	server               oneServer
	flagProject, flagEnv bool
	flagOn               bool
}

// oneServer is --on for a kind that lives on one server: given twice, it
// says so, rather than keeping the last.
type oneServer struct{ name, kind string }

func (o *oneServer) String() string { return o.name }

func (o *oneServer) Type() string { return "string" }

func (o *oneServer) Set(s string) error {
	if o.name != "" && o.name != s {
		return fmt.Errorf("a %s is on one server, so --on takes one, but got %s and %s. Make one on each server, with a command for each", o.kind, o.name, s)
	}
	o.name = s
	return nil
}

// scopeFlags adds the flags that say where a resource lives, and where it
// runs. A kind that runs on no server itself, such as a secret, has no
// --on.
func scopeFlags(cmd *cobra.Command, level resource.Level, what string, unplaced bool) *placement {
	p := &placement{level: level, server: oneServer{kind: what}}
	f := cmd.Flags()
	switch level {
	case resource.LevelProject:
		f.StringVar(&p.project, "project", "", "the project it's in, by name or ID; leave it out while there's only one")
		p.flagProject = true
	case resource.LevelEnvironment:
		f.StringVar(&p.project, "project", "", "the project of its environment, by name or ID; leave it out while there's only one")
		f.StringVar(&p.environment, "environment", "", "the environment it's in, by name or ID; leave it out while its project has only one")
		p.flagProject, p.flagEnv = true, true
		if !unplaced {
			f.StringArrayVar(&p.on, "on", nil, "a server it runs on, by name or ID; repeat it for each. Leave it out to keep it where it runs, or while there's only one server")
			p.flagOn = true
		}
	case resource.LevelServer:
		f.Var(&p.server, "on", "the server it's on, by name or ID; leave it out while there's only one")
		p.flagOn = true
	case resource.LevelOrganization:
	}
	return p
}

func (p *placement) apply(e *dockwellv1.Edit) {
	switch p.level {
	case resource.LevelProject:
		e.Resource.Scope = p.project
	case resource.LevelEnvironment:
		e.Project, e.Resource.Scope, e.Servers = p.project, p.environment, p.on
	case resource.LevelServer:
		e.Resource.Scope = p.server.name
	case resource.LevelOrganization:
	}
}

// flagFor names the flag that takes a choice.
func (p *placement) flagFor(c *dockwellv1.Choice) string {
	switch {
	case c.GetLevel() == "project" && p.flagProject:
		return "--project"
	case c.GetLevel() == "environment" && p.flagEnv:
		return "--environment"
	case c.GetLevel() == "server" && p.flagOn:
		return "--on"
	}
	return ""
}

// kind proposes a change to one resource, checks that its plan does what
// the verb says, and goes on as for any plan.
func (r *runner) kind(cmd *cobra.Command, req *dockwellv1.ProposeChangeRequest, verb string, kind resource.Kind, name, noun string) error {
	ctx := cmd.Context()
	if err := r.connect(ctx); err != nil {
		return err
	}
	var res *dockwellv1.ProposeChangeResponse
	err := r.withChoices(ctx, req, func() error {
		out, err := r.client.Changes().ProposeChange(ctx, connect.NewRequest(proto.Clone(req).(*dockwellv1.ProposeChangeRequest)))
		if err == nil {
			res = out.Msg
		}
		return err
	})
	if err != nil {
		return r.explain(err)
	}
	c := res.GetChange()
	what := kindWords(kind)
	for _, pr := range c.GetPlan().GetResources() {
		if pr.GetResource().GetName() != name || pr.GetResource().GetKind() != string(kind) {
			continue
		}
		action := pr.GetAction()
		switch {
		case verb == "create" && action != dockwellv1.PlanAction_PLAN_ACTION_CREATE:
			r.discard(ctx, c.GetId())
			return usage(fmt.Errorf("%s %s already exists. Change it with dockwell %s update %s", what, name, noun, name))
		case verb == "update" && action == dockwellv1.PlanAction_PLAN_ACTION_CREATE:
			r.discard(ctx, c.GetId())
			return usage(fmt.Errorf("there's no %s %s to update. Create it with dockwell %s create %s", what, name, noun, name))
		}
	}
	if c.GetState() != dockwellv1.ChangeState_CHANGE_STATE_PLANNED {
		return fmt.Errorf("the control plane answered with %s %s, not planned, so there's no plan to show or apply. See it with dockwell changes get %s",
			c.GetId(), strings.ToLower(word(c.GetState())), c.GetId())
	}
	return r.planned(ctx, res, c)
}

// withArticle puts a or an before a kind's name, as English says it: "an alert
// rule", "a service".
func withArticle(what string) string {
	if what != "" && strings.ContainsRune("aeiou", rune(what[0])) {
		return "an " + what
	}
	return "a " + what
}

// drainKinds are the connection kinds a drain sends to (ADR 0141).
var drainKinds = []resourcev1.LinkKind{resourcev1.LinkKind_LINK_KIND_LOKI, resourcev1.LinkKind_LINK_KIND_OTLP, resourcev1.LinkKind_LINK_KIND_DATADOG, resourcev1.LinkKind_LINK_KIND_SYSLOG, resourcev1.LinkKind_LINK_KIND_HTTPS_JSON}
