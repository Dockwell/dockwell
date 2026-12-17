// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"fmt"
	"testing"

	"google.golang.org/protobuf/proto"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/changesummary"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestSummaryDataSurvivesAStoredPlan(t *testing.T) {
	storetest.Each(t, testSummaryDataSurvivesAStoredPlan)
}

func testSummaryDataSurvivesAStoredPlan(t *testing.T, backend store.Backend) {
	e, _, db := setup(t, backend, "srv_A")
	env := production(t, db)
	cases := map[dockwellv1.ChangeSummaryKind]map[string]string{
		changesummary.Drain:                     {"project": "shop", "name": "Loki"},
		changesummary.UpgradeDocker:             {"servers": "pool:web", "version": "27.5.1"},
		changesummary.RotateSSHKey:              {"operation": "Replace", "account": "deploy", "servers": "pool:web"},
		changesummary.GitHook:                   {"verb": "create", "name": "web"},
		changesummary.BuildApp:                  {"repository": "git.example.com/web", "name": "order-api"},
		changesummary.RunImage:                  {"image": "nginx:1.27", "name": "web"},
		changesummary.RunFolder:                 {"name": "web", "path": "/srv/web"},
		changesummary.InstallApp:                {"app": "Uptime Kuma", "version": "2.5.9", "project": "status"},
		changesummary.RouteDomain:               {"domain": "shop.example.com", "service": "web"},
		changesummary.RouteFollowedDomain:       {"domain": "shop.example.com", "service": "web", "app": "storefront"},
		changesummary.RedirectDomain:            {"domain": "shop.example.com", "target": "https://new.example.com"},
		changesummary.AddDNSProvider:            {"name": "cloudflare"},
		changesummary.RunCompose:                {"name": "shop"},
		changesummary.RunComposeFile:            nil,
		changesummary.DeployApp:                 {"artifact": "24ddc3", "name": "web"},
		changesummary.RunScheduledTask:          {"name": "backup"},
		changesummary.SetupDefaults:             nil,
		changesummary.ChangeAutoUpdates:         {"name": "web-1"},
		changesummary.RevertToRevision:          {"name": "web", "revision": "17"},
		changesummary.KeepOutsideChanges:        {"name": "web"},
		changesummary.MoveApp:                   {"name": "web", "destination": "web-2"},
		changesummary.AddCatalogCompanion:       {"app": "Adminer", "project": "shop"},
		changesummary.SetupAlertRules:           nil,
		changesummary.ResourceAction:            {"verb": "create", "kind": "project", "name": "shop"},
		changesummary.UpdateCompose:             {"name": "shop"},
		changesummary.RemoveCatalogCompanion:    {"app": "Adminer", "project": "shop"},
		changesummary.UpgradeCatalogVersion:     {"project": "shop", "from": "1.0", "version": "2.0"},
		changesummary.UpgradeCatalogRelease:     {"project": "shop", "release": "3", "app": "Memos", "version": "0.31"},
		changesummary.Undo:                      nil,
		changesummary.RollBack:                  nil,
		changesummary.AutomaticFailover:         {"database": "orders-db", "from": "db-1", "to": "db-2"},
		changesummary.DatabaseFailoverPolicy:    {"action": "enable", "database": "orders-db"},
		changesummary.RebuildDatabaseReplica:    {"database": "orders-db", "server": "db-1"},
		changesummary.FinishDatabaseFailover:    {"database": "orders-db"},
		changesummary.OpenPreview:               {"preview": "br-feature-login", "branch": "feature/login", "commit": "1111111"},
		changesummary.RedeployPreview:           {"preview": "br-feature-login", "branch": "feature/login", "commit": "2222222"},
		changesummary.ClosePreview:              {"preview": "br-feature-login", "reason": "closed"},
		changesummary.RemovePreviewSharedValues: {"preview": "pr-42", "source": "staging"},
		changesummary.SharePreviewValue:         {"action": "share", "kind": "secret", "name": "STRIPE_TEST_KEY", "environment": "staging"},
	}
	if len(cases)+1 != len(dockwellv1.ChangeSummaryKind_name) {
		t.Fatal("add a case for each summary kind")
	}
	ids := make(map[string]*dockwellv1.ChangeSummary, len(cases))
	const fallback = "The producer's original words"
	for kind, parts := range cases {
		t.Run(kind.String(), func(t *testing.T) {
			edit := app(env, "nginx:1.27")
			edit.Ref.Name = fmt.Sprintf("app-%d", kind)
			words := changesummary.New(kind, parts)
			if kind == changesummary.Undo || kind == changesummary.RollBack {
				words.Inner = changesummary.New(changesummary.InstallApp, cases[changesummary.InstallApp])
			}
			plan, err := e.Propose(t.Context(), Proposal{
				Summary: fallback, SummaryMessage: words, Actor: "usr_test", Edits: []Edit{edit},
			})
			if err != nil {
				t.Fatal(err)
			}
			full, err := e.Change(t.Context(), plan.Change)
			if err != nil {
				t.Fatal(err)
			}
			if full.Summary != fallback || !proto.Equal(full.Plan.SummaryMessage, words) {
				t.Fatalf("stored change %q: %v, want %q and %v", full.Summary, full.Plan.SummaryMessage, fallback, words)
			}
			ids[plan.Change] = words
		})
	}
	list, err := e.Changes(t.Context(), store.ChangePage{}, len(cases)+1)
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range list {
		if want := ids[change.ID]; want != nil {
			if !proto.Equal(change.Brief.SummaryMessage, want) {
				t.Errorf("listed %s: %v, want %v", change.ID, change.Brief.SummaryMessage, want)
			}
			delete(ids, change.ID)
		}
	}
	if len(ids) != 0 {
		t.Errorf("missing listed proposals: %v", ids)
	}
}
