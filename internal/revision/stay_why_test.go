// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"slices"
	"testing"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/resource"
)

// Why a service stays on its server comes in parts too, so the Server loss preview
// says it in the reader's language (#1049's review, M1).
func TestWhyAServiceStaysHasACode(t *testing.T) {
	ref := resource.Ref{Kind: "service", Scope: "env_1", Name: "shop"}
	e := &Engine{}
	for _, c := range []struct {
		app  *resourcev1.Container
		code string
		args []string
	}{
		{&resourcev1.Container{Image: "nginx:1.27", Mounts: []*resourcev1.Mount{{Source: &resourcev1.Mount_Volume{Volume: "data"}, Target: "/data"}}}, StayVolume, []string{"shop", "data"}},
		{&resourcev1.Container{Image: "nginx:1.27", Mounts: []*resourcev1.Mount{{Source: &resourcev1.Mount_HostPath{HostPath: "/srv/shop"}, Target: "/data"}}}, StayHostPath, []string{"shop", "/srv/shop"}},
		{&resourcev1.Container{Image: "postgres:17.11"}, StayDatabase, []string{"shop", "PostgreSQL"}},
	} {
		why, _ := e.statefulCoded(t.Context(), ref, &resourcev1.Service{Runs: &resourcev1.Service_App{App: c.app}}, nil, false)
		if why.Code != c.code || !slices.Equal(why.Args, c.args) || why.Text == "" {
			t.Errorf("%+v: %+v, want %s %v", c.app, why, c.code, c.args)
		}
	}
}
