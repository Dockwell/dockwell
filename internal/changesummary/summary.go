// SPDX-License-Identifier: AGPL-3.0-only

// Package changesummary names the messages Dockwell puts beside change summaries.
package changesummary

import v1 "github.com/dockwell/dockwell/gen/dockwell/v1"

// Summary kinds name the generated operations described by each message.
const (
	Drain                     = v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_DRAIN
	RotateSSHKey              = v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_ROTATE_SSH_KEY
	UpgradeDocker             = v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_UPGRADE_DOCKER
	BuildApp                  = v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_BUILD_APP
	RunImage                  = v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_RUN_IMAGE
	RunFolder                 = v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_RUN_FOLDER
	InstallApp                = v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_INSTALL_APP
	RouteDomain               = v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_ROUTE_DOMAIN
	RouteFollowedDomain       = v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_ROUTE_FOLLOWED_DOMAIN
	RedirectDomain            = v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_REDIRECT_DOMAIN
	AddDNSProvider            = v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_ADD_DNS_PROVIDER
	RunCompose                = v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_RUN_COMPOSE
	RunComposeFile            = v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_RUN_COMPOSE_FILE
	DeployApp                 = v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_DEPLOY_APP
	RunScheduledTask          = v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_RUN_SCHEDULED_TASK
	SetupDefaults             = v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_SETUP_DEFAULTS
	ChangeAutoUpdates         = v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_CHANGE_AUTOMATIC_UPDATES
	RevertToRevision          = v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_REVERT_TO_REVISION
	KeepOutsideChanges        = v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_KEEP_OUTSIDE_CHANGES
	MoveApp                   = v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_MOVE_APP
	AddCatalogCompanion       = v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_ADD_CATALOG_COMPANION
	SetupAlertRules           = v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_SETUP_ALERT_RULES
	ResourceAction            = v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_RESOURCE_ACTION
	UpdateCompose             = v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_UPDATE_COMPOSE
	RemoveCatalogCompanion    = v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_REMOVE_CATALOG_COMPANION
	UpgradeCatalogVersion     = v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_UPGRADE_CATALOG_VERSION
	UpgradeCatalogRelease     = v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_UPGRADE_CATALOG_RELEASE
	Undo                      = v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_UNDO
	RollBack                  = v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_ROLL_BACK
	GitHook                   = v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_GIT_HOOK
	AutomaticFailover         = v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_AUTOMATIC_FAILOVER
	DatabaseFailoverPolicy    = v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_DATABASE_FAILOVER_POLICY
	FinishDatabaseFailover    = v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_FINISH_DATABASE_FAILOVER
	RebuildDatabaseReplica    = v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_REBUILD_DATABASE_REPLICA
	OpenPreview               = v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_OPEN_PREVIEW
	RedeployPreview           = v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_REDEPLOY_PREVIEW
	ClosePreview              = v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_CLOSE_PREVIEW
	RemovePreviewSharedValues = v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_REMOVE_PREVIEW_SHARED_VALUES
	SharePreviewValue         = v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_SHARE_PREVIEW_VALUE
)

// New adds message data beside an existing English summary.
func New(kind v1.ChangeSummaryKind, parts map[string]string) *v1.ChangeSummary {
	return &v1.ChangeSummary{Kind: kind, Parts: parts}
}
