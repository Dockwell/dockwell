// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"errors"
	"slices"
	"strings"
	"testing"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/drain"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestDrainRoles(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, _, db := setup(t, b, "srv_A")
		e.RequireRoles()
		env := production(t, db)
		project := envProjectOf(t, db, env)
		protected := &r.DrainSpec{Allow: []*r.DrainAllow{{Environment: env}}}
		public := &r.DrainSpec{}
		private := &r.DrainSpec{PrivateDestination: true}
		for _, tc := range []struct {
			name, role     string
			before, after  *r.DrainSpec
			token, exports bool
			action         act
			ok             bool
		}{
			{"developer plans production", store.RoleDeveloper, nil, protected, false, false, planning, true},
			{"developer waits in production", store.RoleDeveloper, nil, protected, false, false, applying, false},
			{"protection before removal", store.RoleDeveloper, protected, public, false, false, applying, false},
			{"viewer cannot export", store.RoleViewer, nil, public, false, false, planning, false},
			{"developer open", store.RoleDeveloper, nil, public, false, false, applying, true},
			{"private needs admin", store.RoleDeveloper, nil, private, false, false, applying, false},
			{"token without logs or write", store.RoleAdmin, nil, public, true, false, planning, false},
			{"write token with logs", store.RoleDeveloper, nil, public, true, true, planning, true},
			{"admin token cannot approve", store.RoleAdmin, nil, protected, true, true, applying, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				caller := place.Caller{UserID: "usr_ada", Grants: []store.Grant{{UserID: "usr_ada", ProjectID: project, Role: tc.role}}}
				if tc.token {
					caller.TokenID = "tok_test"
					caller.TokenExports = tc.exports
				}
				ctx := place.WithCaller(t.Context(), caller)
				it := item{ref: resource.Ref{Kind: "drain", Scope: project, Name: "logs"}, level: resource.LevelProject, spec: tc.after}
				if tc.before != nil {
					it.current = tc.before
				}
				err := db.View(ctx, func(tx *store.Tx) error {
					return e.checkRolesOf(ctx, tx, "user:usr_ada", nil, nil, []item{it}, tc.action)
				})
				if (err == nil) != tc.ok || err != nil && !errors.Is(err, ErrNeedsRole) {
					t.Fatalf("allowed=%t, got %v", tc.ok, err)
				}
			})
		}
	})
}

func TestDrainHistoryBound(t *testing.T) {
	var c drainHistoryCache
	key := drainInterval{"svc_web", 1, ""}
	reads := 0
	read := func(n int) (bool, error) { reads++; return n != 5002, nil }
	for range 100 {
		if !c.permits(key, 5001, read) {
			t.Fatal("valid history refused")
		}
	}
	if reads != 4999 {
		t.Fatal("rescanned history", reads)
	}
	if !c.permits(key, 5002, read) || reads != 5000 {
		t.Fatal("did not read only the new interval", reads)
	}
	for range 10 {
		if c.permits(key, 5004, read) {
			t.Fatal("a move back revived the approval")
		}
	}
	if reads != 5001 || !c.permits(drainInterval{"svc_web", 5003, ""}, 5005, read) {
		t.Fatal("a new approval must have an independent interval", reads)
	}
	retry := drainInterval{"svc_other", 1, ""}
	if c.permits(retry, 3, func(int) (bool, error) { return false, errors.New("temporary read error") }) || !c.permits(retry, 3, read) {
		t.Fatal("a failed read authorized the service or cached a permanent refusal")
	}
}

func TestDrainKeyOnlyEdit(t *testing.T) {
	loki := &r.ConnectionSpec{Loki: &r.ConnectionLoki{Url: "https://logs.example", User: "user", Tenant: "company", Password: "old"}}
	next := withDrainKey(loki, &r.ConnectionSpec{Loki: &r.ConnectionLoki{Password: "new"}})
	if next.Loki.Password != "new" || next.Loki.User != "user" || next.Loki.Tenant != "company" || next.Loki.Url != loki.Loki.Url || loki.Loki.Password != "old" {
		t.Fatal("lost settings")
	}
	full := &r.ConnectionSpec{Loki: &r.ConnectionLoki{Url: "https://other.example", Password: "new"}}
	if withDrainKey(loki, full) != full {
		t.Fatal("retarget inherited credentials")
	}
	otlp := &r.ConnectionSpec{Otlp: &r.ConnectionOtlp{Url: "https://logs.example", Uncompressed: true, Headers: []*r.DrainHeader{{Name: "X-Key", Value: "old"}, {Name: "X-Other", Value: "keep"}}}}
	edit := &r.ConnectionSpec{Otlp: &r.ConnectionOtlp{Headers: []*r.DrainHeader{{Value: "new"}}}}
	if withDrainKey(otlp, edit) != edit {
		t.Fatal("chose an ambiguous header")
	}
	edit.Otlp.Headers[0].Name = "x-key"
	next = withDrainKey(otlp, edit)
	if next.Otlp.Headers[0].Value != "new" || next.Otlp.Headers[1].Value != "keep" || !next.Otlp.Uncompressed || otlp.Otlp.Headers[0].Value != "old" {
		t.Fatal("lost headers")
	}
	dd := &r.ConnectionSpec{Datadog: &r.ConnectionDatadog{Site: "datadoghq.eu", ApiKey: "old"}}
	if next := withDrainKey(dd, &r.ConnectionSpec{Datadog: &r.ConnectionDatadog{ApiKey: "new"}}); next.Datadog.ApiKey != "new" || next.Datadog.Site != "datadoghq.eu" || dd.Datadog.ApiKey != "old" {
		t.Fatal("Datadog key", next)
	}
	if moved := (&r.ConnectionSpec{Datadog: &r.ConnectionDatadog{Site: "datadoghq.com", ApiKey: "new"}}); withDrainKey(dd, moved) != moved {
		t.Fatal("a new site inherited the saved site")
	}
	sys := &r.ConnectionSpec{Syslog: &r.ConnectionSyslog{Host: "in.logs.betterstack.com", Port: 6514, Token: "old", TokenElement: "logtail@11993", TokenParam: "source_token"}}
	if next := withDrainKey(sys, &r.ConnectionSpec{Syslog: &r.ConnectionSyslog{Token: "new"}}); next.Syslog.Token != "new" || next.Syslog.Port != 6514 {
		t.Fatal("syslog token", next)
	}
	jl := &r.ConnectionSpec{HttpsJson: &r.ConnectionHttpsJson{Url: "https://sink.example", Header: "Authorization", Value: "old", Secret: "sign"}}
	if next := withDrainKey(jl, &r.ConnectionSpec{HttpsJson: &r.ConnectionHttpsJson{Value: "new"}}); next.HttpsJson.Value != "new" || next.HttpsJson.Secret != "sign" {
		t.Fatal("JSON lines value", next)
	}
}

func TestDrainApprovalRevision(t *testing.T) {
	propose := func(previous *r.DrainSpec, revision int64, services ...string) *r.DrainSpec {
		d := &r.DrainSpec{}
		for _, service := range services {
			d.Allow = append(d.Allow, &r.DrainAllow{Service: service, Servers: []string{"srv_a"}, ApprovalRevision: 99, ServiceRevision: revision})
		}
		stampDrainApprovals(previous, d, revision)
		return d
	}
	first := propose(nil, 1, "api", "web")
	second := propose(first, 2, "web")
	third := propose(second, 3, "api", "web")
	if first.Allow[0].ApprovalRevision != 1 || third.Allow[0].ApprovalRevision != 3 || third.Allow[1].ApprovalRevision != 1 {
		t.Fatal("accepted an untrusted identity or reset an uninterrupted authorization", first, third)
	}
	third.Paused = true
	fourth := propose(third, 4, "api")
	if fourth.Allow[0].ApprovalRevision != 4 {
		t.Fatal("pause did not break authorization")
	}
	fourth.Allow[0].Servers = []string{"srv_b"}
	if propose(fourth, 5, "api").Allow[0].ApprovalRevision != 5 {
		t.Fatal("move did not break authorization")
	}
}

func TestDrainRemovedServerPlan(t *testing.T) {
	e, _, _ := setup(t, store.SQLite, "srv_A")
	ids := []string{"srv_gone", "srv_also_gone"}
	old := &r.DrainSpec{Allow: []*r.DrainAllow{{Service: "svc_web", ServiceName: "web", ProjectName: "shop", EnvironmentName: "prod", Servers: ids}}}
	notes, err := e.drainNotes(t.Context(), []item{{ref: resource.Ref{Kind: "drain", Name: "logs"}, current: old}})
	if err != nil {
		t.Fatal(err)
	}
	var stops int
	for _, n := range notes {
		if strings.Contains(n.Message, "srv_") {
			t.Fatal("raw ID in plan", n)
		}
		if n.Reason == "drain_stop" {
			stops++
			if !slices.Equal(n.ServerIDs, ids) || !slices.Equal(n.Names, []string{"shop", "prod", "web", "", ""}) || strings.Count(n.Message, "a removed server") != 2 {
				t.Fatal(n)
			}
		}
	}
	if stops != 1 {
		t.Fatal(notes)
	}
}

func TestDrainSends(t *testing.T) {
	loki := &r.ConnectionSpec{Loki: &r.ConnectionLoki{Url: "https://logs.example/loki/api/v1/push"}}
	http := &r.ConnectionSpec{Otlp: &r.ConnectionOtlp{Url: "https://otel.example/v1/logs"}}
	base := &r.ConnectionSpec{Otlp: &r.ConnectionOtlp{Url: "https://otel.example/otlp"}}
	grpc := &r.ConnectionSpec{Otlp: &r.ConnectionOtlp{Url: "https://otel.example:4317", Protocol: "grpc"}}
	dd := &r.ConnectionSpec{Datadog: &r.ConnectionDatadog{Site: "datadoghq.com"}}
	sys := &r.ConnectionSpec{Syslog: &r.ConnectionSyslog{Host: "logs.example", Port: 6514}}
	jl := &r.ConnectionSpec{HttpsJson: &r.ConnectionHttpsJson{Url: "https://sink.example/in"}}
	logs := &r.DrainSpec{Sources: []string{drain.SourceLogs}}
	apps := &r.DrainSpec{Sources: []string{drain.SourceLogs, drain.SourceContainerMetrics}}
	hosts := &r.DrainSpec{Sources: []string{drain.SourceHostMetrics}}
	for _, tc := range []struct {
		name    string
		d       *r.DrainSpec
		c       *r.ConnectionSpec
		install bool
		refused string
	}{
		{"logs to Loki", logs, loki, false, ""},
		{"metrics to Loki", apps, loki, false, "Loki takes logs only"},
		{"metrics over HTTP", apps, http, false, ""},
		{"metrics without a logs URL", apps, base, false, "/v1/logs"},
		{"metrics over gRPC", apps, grpc, false, ""},
		{"server metrics in a project", hosts, grpc, false, "install authority"},
		{"server metrics for every project", hosts, grpc, true, ""},
		{"metrics to Datadog", apps, dd, false, ""},
		{"server metrics to Datadog", hosts, dd, true, ""},
		{"logs to syslog", logs, sys, false, ""},
		{"metrics to syslog", apps, sys, false, "syslog takes logs only"},
		{"metrics as JSON lines", apps, jl, false, ""},
	} {
		err := drainSends(tc.d, tc.c, tc.install)
		if tc.refused == "" && err != nil || tc.refused != "" && (err == nil || !strings.Contains(err.Error(), tc.refused)) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

func TestDrainSeriesFromInventory(t *testing.T) {
	e := &Engine{}
	e.OnDrainInventory(func(server string, services []string) drain.Inventory {
		if server == "srv_a" {
			return drain.Inventory{Filesystems: 2, Disks: 1, Interfaces: 1, Replicas: []int{2}}
		}
		return drain.Inventory{Filesystems: 1, Disks: 1, Interfaces: 2, Replicas: slices.Repeat([]int{1}, len(services))}
	})
	d := &r.DrainSpec{Sources: []string{drain.SourceLogs, drain.SourceContainerMetrics, drain.SourceHostMetrics}, Allow: []*r.DrainAllow{
		{Service: "svc_web", Servers: []string{"srv_a", "srv_b"}},
		{Service: "svc_api", Servers: []string{"srv_b"}},
	}}
	servers, hosts, apps := e.DrainSeries(d)
	// Host: 16 + 6 a filesystem + 4 a disk + 2 an interface, and the drain's
	// own 8 a source; apps: 8 a service and 6 a replica.
	if servers != 2 || hosts != (16+12+4+2+24)+(16+6+4+4+24) || apps != (8+12)+(16+12) {
		t.Fatal(servers, hosts, apps)
	}
	if s, _, _ := e.DrainSeries(&r.DrainSpec{Sources: []string{drain.SourceLogs}, Allow: d.Allow}); s != 0 {
		t.Fatal("a drain of logs alone states no series")
	}
	if about(738) != 740 || about(85) != 85 {
		t.Fatal(about(738))
	}
}

// H1 and M5: logs or metrics newly enabled start afresh, so no server reads
// from before, even one that missed the changes between.
func TestDrainSourcesNewlyEnabledStartAfresh(t *testing.T) {
	plan := func(previous *r.DrainSpec, revision int64, sources ...string) *r.DrainSpec {
		d := &r.DrainSpec{Sources: sources, Allow: []*r.DrainAllow{{Service: "api", Servers: []string{"srv_a"}}}}
		stampDrainApprovals(previous, d, revision)
		return d
	}
	metricsOnly := plan(nil, 1, drain.SourceContainerMetrics)
	both := plan(metricsOnly, 2, drain.SourceLogs, drain.SourceContainerMetrics)
	if both.Allow[0].ApprovalRevision != 2 || both.MetricsRevision != 1 {
		t.Fatal("logs enabled kept the approval metrics had, or metrics restarted", both)
	}
	again := plan(both, 3, drain.SourceLogs, drain.SourceContainerMetrics)
	if again.Allow[0].ApprovalRevision != 2 || again.MetricsRevision != 1 {
		t.Fatal("an unrelated edit restarted an authorization", again)
	}
	logsOnly := plan(again, 4, drain.SourceLogs)
	metricsBack := plan(logsOnly, 5, drain.SourceLogs, drain.SourceContainerMetrics)
	if metricsBack.MetricsRevision != 5 || metricsBack.Allow[0].ApprovalRevision != 2 {
		t.Fatal("metrics back on resumed an old run", metricsBack)
	}
	// A drain from before slice 2 has no sources, which is logs.
	old := &r.DrainSpec{Allow: []*r.DrainAllow{{Service: "api", Servers: []string{"srv_a"}, ApprovalRevision: 7}}}
	if kept := plan(old, 8, drain.SourceLogs); kept.Allow[0].ApprovalRevision != 7 {
		t.Fatal("a slice 1 drain lost its approval", kept)
	}
}

// The capacity guard: a plan that doesn't fit a server is refused naming it,
// the room a drain has and what this one needs, with the narrowing to do.
func TestDrainAdmissionInBytes(t *testing.T) {
	big := drain.Inventory{Filesystems: 16, Disks: 16, Interfaces: 16, Replicas: slices.Repeat([]int{2}, drain.MaxServices)}
	small := drain.Inventory{Filesystems: 1, Disks: 1, Interfaces: 1, Replicas: []int{1, 2}}
	all := []string{drain.SourceLogs, drain.SourceContainerMetrics, drain.SourceHostMetrics}
	logs := placed{name: "app-logs", shape: drain.Shape{Logs: true}}
	fits := placed{name: "fleet", shape: drain.Shape{Logs: true, Metrics: true}, need: drain.NeedOf(small, all), planned: true}
	if msg := admitServer("web-1", []placed{logs, fits}); msg != "" {
		t.Fatal(msg)
	}
	heavy := placed{name: "fleet", shape: drain.Shape{Logs: true, Metrics: true}, need: drain.NeedOf(big, all), planned: true}
	other := placed{name: "other", shape: drain.Shape{Logs: true, Metrics: true}, need: drain.NeedOf(small, all)}
	msg := admitServer("web-1", []placed{other, heavy})
	if !strings.HasPrefix(msg, "web-1 has room for about ") || !strings.Contains(msg, "and fleet needs ") || !strings.HasSuffix(msg, "Turn off container metrics, or choose fewer services") {
		t.Fatal(msg)
	}
	if msg := admitServer("web-1", []placed{logs, fits, other}); !strings.Contains(msg, "room for 2 drains") {
		t.Fatal(msg)
	}
	// Past the services a drain sends on a server, the count refuses it,
	// whatever its share.
	many := placed{name: "fleet", shape: drain.Shape{Metrics: true}, need: drain.NeedOf(drain.Inventory{Replicas: slices.Repeat([]int{1}, drain.MaxServices+1)}, all), planned: true}
	if msg := admitServer("web-1", []placed{many}); msg != "fleet sends metrics for 65 services on web-1, and a drain sends them for at most 64. Choose fewer services, or turn off container metrics" {
		t.Fatal(msg)
	}
	host := placed{name: "host", shape: drain.Shape{Logs: true, Metrics: true, GRPC: true}, need: drain.NeedOf(big, []string{drain.SourceHostMetrics}), planned: true}
	logs.shape.GRPC = true
	if msg := admitServer("web-1", []placed{logs, host}); !strings.HasSuffix(msg, "Turn off server metrics, or narrow this drain's servers") {
		t.Fatal(msg)
	}
}

// M6: an export needs the grant for what it sends: logs the logs grant,
// metrics the metrics grant, both for both.
func TestDrainExportGrantsBySource(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, _, db := setup(t, b, "srv_A")
		e.RequireRoles()
		env := production(t, db)
		project := envProjectOf(t, db, env)
		logs := &r.DrainSpec{Sources: []string{drain.SourceLogs}}
		metrics := &r.DrainSpec{Sources: []string{drain.SourceContainerMetrics}}
		both := &r.DrainSpec{Sources: []string{drain.SourceLogs, drain.SourceContainerMetrics}}
		for _, tc := range []struct {
			name           string
			spec           *r.DrainSpec
			logsG, metrics bool
			ok             bool
		}{
			{"metrics with the logs grant", metrics, true, false, false},
			{"metrics with the metrics grant", metrics, false, true, true},
			{"logs with the metrics grant", logs, false, true, false},
			{"both with one grant", both, false, true, false},
			{"both with both", both, true, true, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				caller := place.Caller{UserID: "usr_ada", TokenID: "tok_test", TokenExports: tc.logsG, TokenMetrics: tc.metrics, Grants: []store.Grant{{UserID: "usr_ada", ProjectID: project, Role: store.RoleDeveloper}}}
				ctx := place.WithCaller(t.Context(), caller)
				it := item{ref: resource.Ref{Kind: "drain", Scope: project, Name: "export"}, level: resource.LevelProject, spec: tc.spec}
				err := db.View(ctx, func(tx *store.Tx) error {
					return e.checkRolesOf(ctx, tx, "user:usr_ada", nil, nil, []item{it}, planning)
				})
				if (err == nil) != tc.ok {
					t.Fatalf("allowed=%t, got %v", tc.ok, err)
				}
			})
		}
	})
}

// Datadog's plan says it bills the series as custom metrics, counted as the
// estimate counts them; syslog's says it has no receipt; others say neither.
func TestDrainKindNotes(t *testing.T) {
	ref := resource.Ref{Kind: "drain", Name: "fleet"}
	if n := kindNotes(&r.ConnectionSpec{Datadog: &r.ConnectionDatadog{}}, ref, 738); len(n) != 1 || n[0].Reason != "drain_custom_metrics" || n[0].Names[0] != "738" || n[0].Message != "Datadog bills these as about 740 custom metrics." {
		t.Fatal(n)
	}
	if n := kindNotes(&r.ConnectionSpec{Datadog: &r.ConnectionDatadog{}}, ref, 0); len(n) != 0 {
		t.Fatal("a Datadog drain of logs alone billed metrics", n)
	}
	if n := kindNotes(&r.ConnectionSpec{Syslog: &r.ConnectionSyslog{}}, ref, 0); len(n) != 1 || n[0].Reason != "drain_best_effort" {
		t.Fatal(n)
	}
	for _, c := range []*r.ConnectionSpec{{Otlp: &r.ConnectionOtlp{}}, {HttpsJson: &r.ConnectionHttpsJson{}}} {
		if n := kindNotes(c, ref, 100); len(n) != 0 {
			t.Fatal(n)
		}
	}
}

// H3: the plan says where a drain sends from an address it can read, and
// refuses one it can't rather than reading a nil URL.
func TestDrainPlanRefusesAnUnreadableEndpoint(t *testing.T) {
	if _, err := drainHost(&r.ConnectionSpec{Syslog: &r.ConnectionSyslog{Host: "logs.example.com\n", Port: 6514}}); err == nil {
		t.Fatal("read a host with a newline")
	}
	if host, err := drainHost(&r.ConnectionSpec{Syslog: &r.ConnectionSyslog{Host: "logs.example.com", Port: 6514}}); err != nil || host != "logs.example.com:6514" {
		t.Fatal(host, err)
	}
}

// M4: Change key rotates whichever secret a JSON lines connection has: the
// header's value, the signing secret, or both.
func TestDrainKeyOnlyEditForJSONLines(t *testing.T) {
	signed := &r.ConnectionSpec{HttpsJson: &r.ConnectionHttpsJson{Url: "https://sink.example", Secret: "old"}}
	next := withDrainKey(signed, &r.ConnectionSpec{HttpsJson: &r.ConnectionHttpsJson{Secret: "new"}})
	if next.GetHttpsJson().GetSecret() != "new" || next.GetHttpsJson().GetUrl() != "https://sink.example" || signed.HttpsJson.Secret != "old" {
		t.Fatal("signing secret", next)
	}
	both := &r.ConnectionSpec{HttpsJson: &r.ConnectionHttpsJson{Url: "https://sink.example", Header: "Authorization", Value: "old", Secret: "old"}}
	next = withDrainKey(both, &r.ConnectionSpec{HttpsJson: &r.ConnectionHttpsJson{Value: "v2", Secret: "s2"}})
	if next.GetHttpsJson().GetValue() != "v2" || next.GetHttpsJson().GetSecret() != "s2" || next.GetHttpsJson().GetHeader() != "Authorization" {
		t.Fatal("both", next)
	}
	// A header's value for a connection with no header isn't a key edit.
	edit := &r.ConnectionSpec{HttpsJson: &r.ConnectionHttpsJson{Value: "v2"}}
	if withDrainKey(signed, edit) != edit {
		t.Fatal("gave a headerless connection a header's value")
	}
}
