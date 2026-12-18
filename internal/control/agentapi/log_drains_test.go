// SPDX-License-Identifier: AGPL-3.0-only

package agentapi

import (
	"testing"

	a "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/drain"
)

// H2: an agent from before slice 2 is never sent a grant it would send as
// logs, and a grant it can't send as meant has no spec it reads.
func TestDrainGrantsForAnOlderAgent(t *testing.T) {
	slice1 := &Session{drains: &a.DrainCapabilities{Kinds: []string{"loki", "otlp"}, Sources: []string{drain.SourceLogs}, Budget: drain.Budget}}
	now := &Session{drains: &a.DrainCapabilities{Kinds: []string{"loki", "otlp", "otlp-grpc"}, Sources: []string{drain.SourceLogs, drain.SourceContainerMetrics, drain.SourceHostMetrics}, Budget: drain.Budget}}
	http := &r.ConnectionSpec{Otlp: &r.ConnectionOtlp{Url: "https://otel.example.com/v1/logs"}}
	grpc := &r.ConnectionSpec{Otlp: &r.ConnectionOtlp{Url: "https://otel.example.com:4317", Protocol: "grpc"}}
	logs := drain.Grant{ID: "drn_logs", Spec: &r.DrainSpec{Sources: []string{drain.SourceLogs}}, Connection: http}
	metrics := drain.Grant{ID: "drn_metrics", Spec: &r.DrainSpec{Sources: []string{drain.SourceContainerMetrics}}, Connection: http}
	overGRPC := drain.Grant{ID: "drn_grpc", Spec: &r.DrainSpec{Sources: []string{drain.SourceLogs}}, Connection: grpc}
	for _, tc := range []struct {
		s     *Session
		g     drain.Grant
		sends bool
	}{
		{slice1, logs, true},
		{slice1, metrics, false},
		{slice1, overGRPC, false},
		{now, logs, true},
		{now, metrics, true},
		{now, overGRPC, true},
	} {
		if got := tc.s.CanDrain(kindOf(tc.g.Connection), sourcesOf(tc.g.Spec)); got != tc.sends {
			t.Errorf("%s to %v: %v", tc.g.ID, tc.s.drains.GetSources(), got)
		}
	}
	for _, tc := range []struct {
		g    drain.Grant
		spec string
	}{{logs, "spec"}, {metrics, "spec2"}, {overGRPC, "spec2"}} {
		values, err := GrantValues(tc.g)
		if err != nil || values[tc.spec] == "" || len(values) != 3 {
			t.Errorf("%s: %v %v", tc.g.ID, err, values)
		}
		if tc.spec == "spec2" && values["spec"] != "" {
			t.Errorf("%s has a spec an older agent reads", tc.g.ID)
		}
	}
}

// An agent from before slice 3 is never sent a Datadog, syslog or JSON lines
// grant, and such a grant has no spec it reads: under spec3 alone.
func TestDrainGrantsForASliceTwoAgent(t *testing.T) {
	slice2 := &Session{drains: &a.DrainCapabilities{Kinds: []string{"loki", "otlp", "otlp-grpc"}, Sources: []string{drain.SourceLogs, drain.SourceContainerMetrics, drain.SourceHostMetrics}, Budget: drain.Budget}}
	now := &Session{drains: &a.DrainCapabilities{Kinds: []string{"loki", "otlp", "otlp-grpc", "datadog", "syslog", "https_json"}, Sources: []string{drain.SourceLogs, drain.SourceContainerMetrics, drain.SourceHostMetrics}, Budget: drain.Budget}}
	for _, c := range []*r.ConnectionSpec{
		{Datadog: &r.ConnectionDatadog{Site: "datadoghq.com", ApiKey: "k"}},
		{Syslog: &r.ConnectionSyslog{Host: "logs.example.com", Port: 6514}},
		{HttpsJson: &r.ConnectionHttpsJson{Url: "https://sink.example.com"}},
	} {
		g := drain.Grant{ID: "drn_" + kindOf(c), Spec: &r.DrainSpec{Sources: []string{drain.SourceLogs}}, Connection: c}
		if slice2.CanDrain(kindOf(c), sourcesOf(g.Spec)) || !now.CanDrain(kindOf(c), sourcesOf(g.Spec)) {
			t.Errorf("%s: sent to the wrong agents", kindOf(c))
		}
		values, err := GrantValues(g)
		if err != nil || values["spec3"] == "" || values["spec2"] != "" || values["spec"] != "" {
			t.Errorf("%s: %v %v", kindOf(c), err, values)
		}
	}
}
