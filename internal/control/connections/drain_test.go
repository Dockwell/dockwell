// SPDX-License-Identifier: AGPL-3.0-only

package connections

import (
	"context"
	"slices"
	"strings"
	"testing"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v "github.com/dockwell/dockwell/gen/dockwell/v1"
)

func TestDrainSavedKeyTargets(t *testing.T) {
	ctx := t.Context()
	eligible := map[string]bool{"srv_a": true, "srv_b": true, "srv_c": false, "srv_d": true}
	s := Service{DrainKeyServers: func(_ context.Context, name string, rev int) (map[string]bool, error) {
		if name != "logs" || rev != 4 {
			return nil, nil
		}
		return eligible, nil
	}}
	saved := Saved{Name: "logs", Revision: 4, Spec: &r.ConnectionSpec{Loki: &r.ConnectionLoki{Url: "https://example.org", Password: "saved"}}}
	req := &v.CheckConnectionRequest{Name: saved.Name}
	fleet := []*v.Server{{Id: "srv_b"}, {Id: "srv_a"}, {Id: "srv_c"}, {Id: "srv_control", ControlServer: true}, {Id: "srv_d"}}
	for _, srv := range fleet {
		if srv.Id != "srv_d" {
			srv.Connection = v.Connection_CONNECTION_CONNECTED
		}
		if err := s.mayHoldKeys(ctx, req, srv, saved); (err == nil) != (eligible[srv.Id] || srv.ControlServer) {
			t.Fatalf("%s: %v", srv.Id, err)
		}
	}
	saved.Revision++
	if s.mayHoldKeys(ctx, req, fleet[0], saved) == nil {
		t.Fatal("allowed a new key on the old placement")
	}
	if got := drainTargets(fleet, eligible); len(got) != 2 || got[0].Server != "srv_a" || got[1].Server != "srv_b" {
		t.Fatal(got)
	}
	if got := drainTargets(fleet, nil); len(got) != 1 || got[0].Server != "srv_control" {
		t.Fatal(got)
	}
	fleet = slices.Delete(fleet, 3, 4)
	if len(drainTargets(fleet, nil)) != 0 {
		t.Fatal("fallback sent a saved key to an unrelated server")
	}
}

// M3: a drain connection's check sends what its drain sends: as typed with
// the form, or, for a saved one, what the drains on it send.
func TestDrainCheckSources(t *testing.T) {
	s := &Service{DrainSources: func(_ context.Context, name string) []string {
		if name == "dd" {
			return []string{"container-metrics"}
		}
		return nil
	}}
	for _, tc := range []struct {
		msg  *v.CheckConnectionRequest
		want string
	}{
		{&v.CheckConnectionRequest{DrainSources: []string{"host-metrics"}}, "host-metrics"},
		{&v.CheckConnectionRequest{Name: "dd"}, "container-metrics"},
		{&v.CheckConnectionRequest{Name: "dd", DrainSources: []string{"container-logs"}}, "container-logs"},
		{&v.CheckConnectionRequest{Name: "loki"}, ""},
	} {
		if got := strings.Join(s.drainSources(t.Context(), tc.msg), ","); got != tc.want {
			t.Errorf("%v: %q, want %q", tc.msg, got, tc.want)
		}
	}
}

func TestControlDrainProbeKeepsSavedKeyLocal(t *testing.T) {
	s := Service{DrainSources: func(context.Context, string) []string {
		return []string{"activity", "audit-log"}
	}}
	for _, sources := range [][]string{nil, {"activity"}, {"container-logs"}} {
		if !s.fromControl(t.Context(), &v.CheckConnectionRequest{Name: "receiver", Server: "srv_other", DrainSources: sources}) {
			t.Fatalf("sent a control-only key to an agent with override %v", sources)
		}
	}
	if !s.fromControl(t.Context(), &v.CheckConnectionRequest{DrainSources: []string{"audit-log"}}) {
		t.Fatal("typed control source checked on agent")
	}
}
