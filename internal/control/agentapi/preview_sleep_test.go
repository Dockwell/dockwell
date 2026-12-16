// SPDX-License-Identifier: AGPL-3.0-only

package agentapi_test

import (
	"context"
	"log/slog"
	"net/http"
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent"
	"github.com/dockwell/dockwell/internal/agent/desired"
	"github.com/dockwell/dockwell/internal/buildinfo"
	"github.com/dockwell/dockwell/internal/control/agentapi"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/ingress"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/container"
	"github.com/dockwell/dockwell/internal/resource/service"
)

type previewDomains struct {
	routes chan string
	dial   string
}

func (*previewDomains) Domains() []*dockwellv1.DomainStatus { return nil }
func (*previewDomains) Ingress() *dockwellv1.IngressStatus  { return nil }
func (*previewDomains) DomainsChanged() <-chan struct{}     { return nil }
func (*previewDomains) PreviewRequests(context.Context) (ingress.PreviewTraffic, error) {
	return ingress.PreviewTraffic{}, nil
}

func (d *previewDomains) SyncPreviewWakers(ctx context.Context, want map[string]string) (map[string]string, error) {
	for env, dial := range want {
		if err := d.PreviewWaker(ctx, env, dial); err != nil {
			return nil, err
		}
	}
	return map[string]string{}, nil
}

func (d *previewDomains) PreviewWaker(_ context.Context, _, dial string) error {
	// Like the real ingress, only publish changes. The agent repairs
	// routes on every sample, including the initial awake sample.
	if d.dial != dial {
		d.dial = dial
		d.routes <- dial
	}
	return nil
}

func TestPreviewSleepReportedOnStreamAndReconnect(t *testing.T) {
	s := startStack(t, 15*time.Second)
	id := s.enrollLocal(t)
	dir := t.TempDir()
	engine := dockertest.New(t)
	engine.Registry["nginx:1.27"] = dockertest.Image{}
	rt := &container.Docker{Client: engine.Client(), Settle: time.Millisecond, Poll: time.Millisecond, Soak: -1}
	drivers := resource.NewRegistry(&service.Driver{Containers: container.Driver{Runtime: rt}})
	local := resource.Local{Drivers: drivers}
	const env = "env_preview"
	ref := resource.Ref{Kind: service.Kind, Scope: env, Name: "web"}
	spec := &resourcev1.Service{Preview: true, SleepAfter: "30m", Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "nginx:1.27"}}}
	steps, err := local.Plan(t.Context(), []resource.Desired{{Ref: ref, Spec: spec}})
	if err != nil {
		t.Fatal(err)
	}
	if err := local.Apply(t.Context(), steps[0], spec); err != nil {
		t.Fatal(err)
	}
	kept, err := desired.Open(dir, id.ServerID, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := resource.Encode(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := kept.Keep(desired.Record{Ref: ref, Revision: 1, Spec: b}); err != nil {
		t.Fatal(err)
	}
	const host = "web.preview.example.com"
	route, err := resource.Encode(&resourcev1.Route{Preview: true, Domain: host, Service: "web", Port: 80})
	if err != nil {
		t.Fatal(err)
	}
	if err := kept.Keep(desired.Record{Ref: resource.Ref{Kind: "route", Scope: env, Name: "web"}, Revision: 1, Spec: route}); err != nil {
		t.Fatal(err)
	}
	routes := make(chan string, 10)
	nextRoute := func() string {
		t.Helper()
		select {
		case dial := <-routes:
			return dial
		case <-time.After(10 * time.Second):
			t.Fatal("route did not change")
			return ""
		}
	}
	type report struct {
		s     *agentapi.Session
		state *agentv1.PreviewSleep
	}
	reports := make(chan report, 20)
	s.agents.OnPreviewSleep(func(session *agentapi.Session, r *agentv1.PreviewSleep) { reports <- report{session, r} })
	run := func() (*agentapi.Session, func()) {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		store, err := desired.Open(dir, id.ServerID, nil)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			defer close(done)
			_ = agent.Run(ctx, agent.Config{Logger: slog.New(slog.DiscardHandler), Dir: dir, Identity: id, Build: buildinfo.Read(), Collector: fakeCollector(), Drivers: drivers, Desired: store, RunControl: rt, Docker: rt.Client, Domains: &previewDomains{routes: routes}})
		}()
		stop := func() { cancel(); <-done }
		t.Cleanup(stop)
		return waitForAgent(t, s.agents, id.ServerID, true).(*agentapi.Session), stop
	}
	await := func(session *agentapi.Session, hello bool) {
		t.Helper()
		timeout := time.After(10 * time.Second)
		for {
			select {
			case r := <-reports:
				if r.s != session {
					continue
				}
				if len(r.state.GetPreviews()) == 1 && r.state.GetPreviews()[0].GetAsleep() {
					return
				}
				if hello {
					t.Fatalf("first report on reconnect = %v", r.state)
				}
			case <-timeout:
				t.Fatal("no sleep report")
			}
		}
	}
	first, stop := run()
	if _, err := first.AllocatePreviews(t.Context(), &agentv1.PreviewAllocations{Projects: []*agentv1.PreviewAllocation{{ProjectId: "project", SleepAfter: map[string]string{env: "30m"}}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := first.PreviewPower(t.Context(), env, true, false); err != nil {
		t.Fatal(err)
	}
	await(first, false)
	firstDial := nextRoute()
	if firstDial == "" {
		t.Fatal("sleep did not install the waker")
	}
	stop()
	waitForAgent(t, s.agents, id.ServerID, false)
	second, _ := run()
	await(second, true)
	dial := nextRoute()
	if dial != firstDial {
		t.Fatalf("restart changed the waker from %s to %s", firstDial, dial)
	}
	// Remove the control listener, including the current mTLS connection.
	// Only the agent and its data directory remain available for the wake.
	s.stopListener()
	waitForAgent(t, s.agents, id.ServerID, false)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+dial+"/wake", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = host
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusServiceUnavailable || res.Header.Get("Retry-After") != "5" {
		t.Fatalf("wake response: %v", res)
	}
	if nextRoute() != "" || !engine.Container(service.ContainerName(ref)).State.Running {
		t.Fatal("could not wake with control stopped")
	}
}
