// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"testing"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/changesummary"
	"github.com/dockwell/dockwell/internal/resource"
)

func TestAClientSummaryMatchesThePlannedEdit(t *testing.T) {
	t.Parallel()
	ref := resource.Ref{Kind: "service", Scope: "env_test", Name: "web"}
	app := &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "nginx:1.27"}}}
	edits := []Edit{{Ref: ref, Spec: app}}
	items := []item{{ref: ref, spec: app}}
	right := changesummary.New(changesummary.RunImage, map[string]string{"image": "nginx:1.27", "name": "web"})
	wrong := changesummary.New(changesummary.RunImage, map[string]string{"image": "nginx:alpine", "name": "web"})
	if checkedSummary(changesummary.English(right), right, edits, items, nil) == nil {
		t.Error("the planned image run lost its message")
	}
	for _, c := range []struct {
		name, summary string
		message       *v1.ChangeSummary
	}{
		{"different edit", changesummary.English(wrong), wrong},
		{"different prose", "Remove the old cache", right},
		{"wrong family", "Install Uptime Kuma 2.5.9 as status", changesummary.New(changesummary.InstallApp, map[string]string{"app": "Uptime Kuma", "version": "2.5.9", "project": "status"})},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := checkedSummary(c.summary, c.message, edits, items, nil); got != nil {
				t.Errorf("accepted client message %v", got)
			}
		})
	}
	items[0].current = app
	if got := checkedSummary(changesummary.English(right), right, edits, items, nil); got != nil {
		t.Errorf("accepted a create message for an existing app: %v", got)
	}
}
