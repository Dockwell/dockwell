// SPDX-License-Identifier: AGPL-3.0-only

package changesummary

import (
	"regexp"
	"strings"

	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/resource"
)

var templates = map[v1.ChangeSummaryKind]string{
	Drain:                     "Send {project} logs to {name}",
	RotateSSHKey:              "{operation} a key for {account} on {servers}",
	UpgradeDocker:             "Upgrade Docker on {servers} to {version}",
	BuildApp:                  "Build {repository} as {name}",
	RunImage:                  "Run {image} as {name}",
	RunFolder:                 "Run {name} from {path}",
	InstallApp:                "Install {app} {version} as {project}",
	RouteDomain:               "Send {domain} to {service}",
	RouteFollowedDomain:       "Send {domain} to {service}, and point {app} at it",
	RedirectDomain:            "Redirect {domain} to {target}",
	AddDNSProvider:            "Add the DNS provider {name}",
	RunCompose:                "Run {name} from a Compose file",
	RunComposeFile:            "Run a Compose file",
	DeployApp:                 "Deploy {artifact} to {name}",
	RunScheduledTask:          "Run {name} on a schedule",
	SetupDefaults:             "Set up the default project and environment",
	ChangeAutoUpdates:         "Change automatic updates on {name}",
	RevertToRevision:          "Revert {name} to revision {revision}",
	KeepOutsideChanges:        "Keep the changes made to {name} outside Dockwell",
	MoveApp:                   "Move {name} to {destination}",
	AddCatalogCompanion:       "Add {app} to {project}",
	SetupAlertRules:           "Set up the default alert rules",
	UpdateCompose:             "Update {name} from a Compose file",
	RemoveCatalogCompanion:    "Remove {app} from {project}",
	UpgradeCatalogVersion:     "Upgrade {project} from {from} to {version}",
	UpgradeCatalogRelease:     "Upgrade {project} to release {release} of {app}, the same {version}",
	AutomaticFailover:         "Fail over {database} from {from} to {to}",
	FinishDatabaseFailover:    "Finish failover for {database}",
	RebuildDatabaseReplica:    "Rebuild {database} replica on {server}",
	OpenPreview:               "Open preview {preview} for {branch} at {commit}",
	RedeployPreview:           "Redeploy preview {preview} for {branch} at {commit}",
	RemovePreviewSharedValues: "Remove shared values from preview {preview} after {source} became protected",
}

var placeholder = regexp.MustCompile(`\{[a-z]+\}`)

// English is what Dockwell writes in the stored summary for a known message.
// An unknown kind or an incomplete message has no canonical wording.
func English(message *v1.ChangeSummary) string {
	parts := message.GetParts()
	kind := message.GetKind()
	if kind == ResourceAction {
		return resourceAction(parts["verb"], resource.Kind(parts["kind"]), parts["name"])
	}
	if kind == GitHook {
		return gitHookAction(parts["verb"], parts["name"])
	}
	if kind == DatabaseFailoverPolicy {
		return databaseFailoverPolicyAction(parts["action"], parts["database"])
	}
	if kind == ClosePreview {
		return closePreviewAction(parts["reason"], parts["preview"])
	}
	if kind == SharePreviewValue {
		return sharePreviewValueAction(parts["action"], parts["kind"], parts["name"], parts["environment"])
	}
	if kind == Undo || kind == RollBack {
		if inner := English(message.GetInner()); inner != "" {
			if kind == Undo {
				return "Undo: " + inner
			}
			return "Roll back " + inner
		}
		return ""
	}
	valid := true
	worded := placeholder.ReplaceAllStringFunc(templates[kind], func(slot string) string {
		part := parts[slot[1:len(slot)-1]]
		valid = valid && part != ""
		return part
	})
	if !valid {
		return ""
	}
	return worded
}

// Wrap carries the stored message through an undo or a rollback.
func Wrap(kind v1.ChangeSummaryKind, inner *v1.ChangeSummary) *v1.ChangeSummary {
	if inner == nil {
		return nil
	}
	return &v1.ChangeSummary{Kind: kind, Inner: inner}
}

// ProductNoun names a resource in the words the panel uses.
func ProductNoun(kind resource.Kind) string {
	if noun := productNouns[kind]; noun != "" {
		return noun
	}
	words := strings.Split(string(kind), ".")
	for i, word := range words {
		switch word {
		case "id", "rp", "os", "cpu", "ip", "url", "uri", "json", "ttl", "api", "dns":
			words[i] = strings.ToUpper(word)
		}
	}
	return strings.Join(words, " ")
}

var productNouns = map[resource.Kind]string{
	"updates.schedule":  "automatic update schedule",
	"service":           "app",
	"route":             "domain",
	"alert.check":       "uptime check",
	"alert.rule":        "alert rule",
	"alert.channel":     "alert channel",
	"dns.provider":      "DNS provider",
	"signin.provider":   "sign-in provider",
	"gitlab.connection": "GitLab connection",
	"github.app":        "GitHub App",
	"ssh.config":        "SSH settings",
	"docker.daemon":     "Docker daemon settings",
	"git.deploy_key":    "deploy key",
	"database.logical":  "database",
	"fleet.mesh":        "private network",
	"compose.template":  "Compose template",
}

func resourceAction(verb string, kind resource.Kind, name string) string {
	if kind == "" || name == "" {
		return ""
	}
	noun := ProductNoun(kind)
	switch verb {
	case "create":
		return "Add the " + noun + " " + name
	case "update":
		return "Change the " + noun + " " + name
	case "delete":
		switch kind {
		case "service":
			return "Delete " + name
		case "task", "volume", "project", "environment":
			return "Delete the " + noun + " " + name
		default:
			return "Remove the " + noun + " " + name
		}
	}
	return ""
}

func gitHookAction(verb, name string) string {
	if verb == "resume_all" {
		return "Resume GitLab webhooks"
	}
	if name == "" {
		return ""
	}
	switch verb {
	case "create":
		return "Turn on deploy on push for " + name
	case "rotate":
		return "Rotate the push secret for " + name
	case "delete":
		return "Turn off deploy on push for " + name
	case "manual":
		return "Set up the push webhook for " + name + " by hand"
	case "resume":
		return "Resume the GitLab webhook for " + name
	case "retry":
		return "Retry the GitLab webhook for " + name
	case "forget":
		return "Forget the GitLab webhook for " + name
	case "role":
		return "Change deploy approval for " + name
	default:
		return ""
	}
}

func databaseFailoverPolicyAction(action, database string) string {
	if database == "" {
		return ""
	}
	switch action {
	case "enable":
		return "Turn on automatic failover for " + database
	case "disable":
		return "Turn off automatic failover for " + database
	case "update":
		return "Update automatic failover for " + database
	default:
		return ""
	}
}

func closePreviewAction(reason, preview string) string {
	if preview == "" {
		return ""
	}
	if reason == "expired" {
		return "Expire preview " + preview
	}
	return "Close preview " + preview
}

func sharePreviewValueAction(action, kind, name, env string) string {
	if kind == "" || name == "" || env == "" {
		return ""
	}
	if action == "unshare" {
		return "Stop sharing " + kind + " " + name + " with previews on " + env
	}
	return "Share " + kind + " " + name + " with previews on " + env
}
