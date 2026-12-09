// SPDX-License-Identifier: AGPL-3.0-only

package control

// What #304's first review found, as tests: an evaluator on a control plane with
// its default rules and one webhook, run by the test's clock against fakes of
// the fleet and of how apps are.

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/gen/dockwell/v1/dockwellv1connect"
	"github.com/dockwell/dockwell/internal/alertoutcome"
	"github.com/dockwell/dockwell/internal/control/alerts"
	controlhealth "github.com/dockwell/dockwell/internal/control/health"
	logapi "github.com/dockwell/dockwell/internal/control/logs"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/alert"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/secrets/secretstest"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

type evalFleet struct{ list func() []*dockwellv1.Server }

func (z evalFleet) List() []*dockwellv1.Server { return z.list() }

type noDomains struct{}

func (noDomains) Domain(string, string) (*dockwellv1.DomainStatus, bool) { return nil, false }

// placedApps says each app is placed on srv_zz, web-1, which is connected: how
// each stands is what Standings say.
type placedApps []string

func (p placedApps) Placed(context.Context) ([]*dockwellv1.ServiceHealth, error) {
	out := make([]*dockwellv1.ServiceHealth, len(p))
	for i, name := range p {
		out[i] = &dockwellv1.ServiceHealth{
			Id:       fmt.Sprintf("svc_01kat4zr6e3v0y5xbkzb5d%04d", i),
			Resource: &dockwellv1.ResourceRef{Kind: "service", Scope: "env_zz", Name: name},
			Servers:  []*dockwellv1.ServerHealth{{ServerId: "srv_zz", ServerName: "web-1", State: dockwellv1.HealthState_HEALTH_STATE_NO_CHECK}},
		}
	}
	return out, nil
}

func connectedAt(now time.Time, memPct uint64) []*dockwellv1.Server {
	return []*dockwellv1.Server{{
		Id: "srv_zz", Name: "web-1", Connection: dockwellv1.Connection_CONNECTION_CONNECTED,
		Stats: &dockwellv1.ServerStats{
			Time: timestamppb.New(now), MemoryUsedBytes: memPct, MemoryTotalBytes: 100,
			Disks: []*dockwellv1.DiskUsage{{MountPoint: "/", UsedBytes: 40, SizeBytes: 100}},
		},
	}}
}

// evalStand is a control plane with its default rules and one webhook at url,
// whose own evaluator stays still, so the test's runs by the test's clock alone.
func evalStand(t *testing.T, url string) (*fullServer, dockwellv1connect.ChangeServiceClient, *browser) {
	t.Helper()
	f := startFullConfig(t, store.SQLite, nil, slog.New(slog.DiscardHandler), nil, logapi.Options{}, func(c *Config) { c.ManualAlerts = true })
	b := signedIn(t, f)
	c := changeClient(b, b.origin)
	sites := dockwellv1connect.NewAlertServiceClient(b, b.origin, connect.WithProtoJSON())
	for deadline := time.Now().Add(10 * time.Second); ; {
		res, err := sites.ListAlertRules(t.Context(), connect.NewRequest(&dockwellv1.ListAlertRulesRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Msg.GetRules()) == len(alert.Defaults()) || time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	made, err := c.ProposeChange(t.Context(), connect.NewRequest(&dockwellv1.ProposeChangeRequest{Summary: "Add the ops webhook", Edits: []*dockwellv1.Edit{{
		Resource: &dockwellv1.ResourceRef{Kind: string(alert.ChannelKind), Name: "ops"},
		Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_AlertChannel{AlertChannel: &resourcev1.AlertChannel{
			To: &resourcev1.AlertChannel_Webhook{Webhook: &resourcev1.AlertWebhook{Url: url}},
		}}},
	}}}))
	if err != nil {
		t.Fatal(err)
	}
	apply(t, c, made.Msg.GetChange())
	return f, c, b
}

// clock is the test's time, which every part of an evaluator reads.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func evaluatorOn(f *fullServer, at *clock) *alerts.Evaluator {
	return &alerts.Evaluator{
		DB: f.store, Keeper: f.keeper, Engine: f.engine, Domains: noDomains{}, Logger: slog.New(slog.DiscardHandler),
		Health: placedApps{}, Fleet: evalFleet{func() []*dockwellv1.Server { return connectedAt(at.Now(), 50) }},
		Now: at.Now, Sender: &alerts.Sender{},
	}
}

// evaluatorFor runs the real evaluator and webhook outbox with the default
// rules under test. The full server fixture covers installing the complete set
// and editing it through the API.
func evaluatorFor(t *testing.T, at *clock, url, name string) *alerts.Evaluator {
	t.Helper()
	db, _ := storetest.Open(t, store.SQLite)
	logger := slog.New(slog.DiscardHandler)
	if _, err := revision.Setup(t.Context(), db, logger); err != nil {
		t.Fatal(err)
	}
	var org store.Organization
	if err := db.View(t.Context(), func(tx *store.Tx) error {
		var err error
		org, err = tx.Organization(t.Context())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	kinds := resource.NewRegistry(alert.Rule{}, alert.Channel{})
	keeper := secretstest.Keeper(db, kinds)
	engine := revision.New(db, kinds, nil, keeper, logger)
	var rule *resourcev1.AlertRule
	for _, d := range alert.Defaults() {
		if d.Name == name {
			rule = d.Rule
			break
		}
	}
	if rule == nil {
		t.Fatalf("there is no default rule %q", name)
	}
	plan, err := engine.Propose(t.Context(), revision.Proposal{
		Summary: "Set up alert evaluation",
		Actor:   revision.SystemActor,
		Via:     revision.ViaAutomatic,
		Edits: []revision.Edit{
			{Ref: resource.Ref{Kind: alert.RuleKind, Scope: org.ID, Name: name}, Spec: rule},
			{Ref: resource.Ref{Kind: alert.ChannelKind, Scope: org.ID, Name: "ops"}, Spec: &resourcev1.AlertChannel{
				To: &resourcev1.AlertChannel_Webhook{Webhook: &resourcev1.AlertWebhook{Url: url}},
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Apply(t.Context(), plan.Change); err != nil {
		t.Fatal(err)
	}
	return &alerts.Evaluator{
		DB: db, Keeper: keeper, Engine: engine, Domains: noDomains{}, Logger: logger,
		Health: placedApps{}, Fleet: evalFleet{func() []*dockwellv1.Server { return connectedAt(at.Now(), 50) }},
		Now: at.Now, Sender: &alerts.Sender{},
	}
}

func tickOn(t *testing.T, e *alerts.Evaluator) {
	t.Helper()
	if err := e.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	e.Wait()
}

// An app in Docker's crash loop goes between restarting and up for a moment,
// again and again: app-down fires once, as the health recorder folds it, however
// it reads while up. One that starts slowly once never does.
func TestACrashLoopFiresAppDown(t *testing.T) {
	t.Parallel()
	project := docker.Project("env_zz")
	for _, tc := range []struct {
		name     string
		up, down dockwellv1.HealthState
		want     int
	}{
		{"its check says starting while it's up", dockwellv1.HealthState_HEALTH_STATE_STARTING, dockwellv1.HealthState_HEALTH_STATE_UNHEALTHY, 1},
		{"it has no check, so it reads running while it's up", dockwellv1.HealthState_HEALTH_STATE_NO_CHECK, dockwellv1.HealthState_HEALTH_STATE_NOT_RUNNING, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHook(t)
			at := &clock{now: time.Now()}
			e := evaluatorFor(t, at, h.srv.URL+"/hook", "app-down")
			rec := &controlhealth.Recorder{DB: e.DB, Logger: e.Logger, Now: at.Now}
			e.Health, e.Standings = placedApps{"api"}, rec
			// Sample both states in each cycle for 30 minutes. Look while up
			// too, so a brief restart can't resolve the alert.
			for elapsed := time.Duration(0); elapsed < 30*time.Minute; elapsed += 62 * time.Second {
				rec.Heard("srv_zz", []*dockwellv1.InstanceHealth{{Project: project, Service: "api", State: tc.up}})
				tickOn(t, e)
				at.add(2 * time.Second)
				rec.Heard("srv_zz", []*dockwellv1.InstanceHealth{{Project: project, Service: "api", State: tc.down}})
				tickOn(t, e)
				at.add(time.Minute)
			}
			got := h.of("app-down")
			if len(got) != tc.want || (len(got) > 0 && !strings.HasPrefix(got[0], "firing: api ")) {
				t.Errorf("30 minutes of a crash loop sent %q, want one firing message", got)
			}
		})
	}

	t.Run("an app that starts slowly once isn't down", func(t *testing.T) {
		t.Parallel()
		h := newHook(t)
		at := &clock{now: time.Now()}
		e := evaluatorFor(t, at, h.srv.URL+"/hook", "app-down")
		rec := &controlhealth.Recorder{DB: e.DB, Logger: e.Logger, Now: at.Now}
		e.Health, e.Standings = placedApps{"api"}, rec
		report := func(state dockwellv1.HealthState) {
			rec.Heard("srv_zz", []*dockwellv1.InstanceHealth{{Project: project, Service: "api", State: state}})
			tickOn(t, e)
		}
		report(dockwellv1.HealthState_HEALTH_STATE_STARTING)
		at.add(2 * time.Minute) // the app-down duration
		tickOn(t, e)
		at.add(alerts.GroupWait) // a due alert would now be sent
		tickOn(t, e)
		at.add(30 * time.Second)
		report(dockwellv1.HealthState_HEALTH_STATE_HEALTHY)
		at.add(7 * time.Minute)
		tickOn(t, e)
		if got := h.of("app-down"); len(got) != 0 {
			t.Errorf("an app that took 3 minutes to start sent %q", got)
		}
	})

	t.Run("an app that starts slowly after a stop-first deploy isn't down", func(t *testing.T) {
		t.Parallel()
		h := newHook(t)
		at := &clock{now: time.Now()}
		e := evaluatorFor(t, at, h.srv.URL+"/hook", "app-down")
		rec := &controlhealth.Recorder{DB: e.DB, Logger: e.Logger, Now: at.Now}
		e.Health, e.Standings = placedApps{"api"}, rec
		report := func(id string, state dockwellv1.HealthState) {
			rec.Heard("srv_zz", []*dockwellv1.InstanceHealth{{Project: project, Service: "api", ContainerId: id, State: state}})
			tickOn(t, e)
		}
		// Up for 5 minutes, stopped for 5 seconds, then 3 minutes starting in a new container.
		report("old", dockwellv1.HealthState_HEALTH_STATE_HEALTHY)
		at.add(5 * time.Minute)
		report("old", dockwellv1.HealthState_HEALTH_STATE_NOT_RUNNING)
		at.add(5 * time.Second)
		report("new", dockwellv1.HealthState_HEALTH_STATE_STARTING)
		at.add(2 * time.Minute)
		tickOn(t, e)
		at.add(alerts.GroupWait)
		tickOn(t, e)
		at.add(30 * time.Second)
		report("new", dockwellv1.HealthState_HEALTH_STATE_HEALTHY)
		at.add(12*time.Minute - 5*time.Second)
		tickOn(t, e)
		if got := h.of("app-down"); len(got) != 0 {
			t.Errorf("a deploy whose new container took 3 minutes to start sent %q", got)
		}
	})
}

// A one-shot job that exited 0, with a restart policy of no or on-failure, did its
// work: it isn't down. One that exited otherwise is.
func TestAOneShotJobThatFinishedIsntDown(t *testing.T) {
	t.Parallel()
	h := newHook(t)
	at := &clock{now: time.Now()}
	e := evaluatorFor(t, at, h.srv.URL+"/hook", "app-down")
	rec := &controlhealth.Recorder{DB: e.DB, Logger: e.Logger, Now: at.Now}
	e.Health, e.Standings = placedApps{"migrate", "worker"}, rec
	project := docker.Project("env_zz")
	for range 60 { // 15 minutes
		rec.Heard("srv_zz", []*dockwellv1.InstanceHealth{
			{Project: project, Service: "migrate", State: dockwellv1.HealthState_HEALTH_STATE_NOT_RUNNING, Finished: true},
			{Project: project, Service: "worker", State: dockwellv1.HealthState_HEALTH_STATE_NOT_RUNNING},
		})
		tickOn(t, e)
		at.add(alerts.Every)
	}
	got := h.of("app-down")
	if len(got) != 1 || !strings.Contains(got[0], "worker isn't running on web-1") || strings.Contains(strings.Join(got, " "), "migrate") {
		t.Errorf("a finished job and a stopped worker sent %q, want the worker alone", got)
	}
}

// A job that finished stays quiet once docker system prune removes its container.
// Run again, a job that fails before the agent sees it running fires.
func TestAFinishedJobThatsRunAgain(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		again []*dockwellv1.InstanceHealth
		want  string
	}{
		{"pruned", nil, ""},
		{"run again, failing at once", []*dockwellv1.InstanceHealth{{ContainerId: "c2", State: dockwellv1.HealthState_HEALTH_STATE_NOT_RUNNING}}, "firing: migrate isn't running on web-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHook(t)
			f, _, _ := evalStand(t, h.srv.URL+"/hook")
			at := &clock{now: time.Now()}
			rec := &controlhealth.Recorder{DB: f.store, Logger: slog.New(slog.DiscardHandler), Now: at.Now}
			e := evaluatorOn(f, at)
			e.Health, e.Standings = placedApps{"migrate"}, rec
			project := docker.Project("env_zz")
			rec.Heard("srv_zz", []*dockwellv1.InstanceHealth{{
				Project: project, Service: "migrate", ContainerId: "c1", State: dockwellv1.HealthState_HEALTH_STATE_NOT_RUNNING, Finished: true,
			}})
			tickOn(t, e)
			at.add(2 * time.Minute)
			tickOn(t, e)
			at.add(alerts.GroupWait)
			tickOn(t, e)
			at.add(2*time.Minute + 30*time.Second)
			for _, in := range tc.again {
				in.Project, in.Service = project, "migrate"
			}
			rec.Heard("srv_zz", tc.again)
			tickOn(t, e)
			at.add(2 * time.Minute)
			tickOn(t, e)
			at.add(alerts.GroupWait)
			tickOn(t, e)
			at.add(12*time.Minute + 30*time.Second)
			tickOn(t, e)
			got := h.of("app-down")
			if tc.want == "" && len(got) != 0 || tc.want != "" && (len(got) != 1 || !strings.HasPrefix(got[0], tc.want)) {
				t.Errorf("a finished job %s sent %q, want %q", tc.name, got, tc.want)
			}
		})
	}
}

// Memory that stands over its rule's 90% and dips under it now and then is one
// alert: once it's open, a dip into the band under the line keeps it open, and one
// further under has to last the rule's 10 minutes to resolve it.
func TestMemoryThatDipsStaysOneAlert(t *testing.T) {
	t.Parallel()
	h := newHook(t)
	at := &clock{now: time.Now()}
	tick := 0
	e := evaluatorFor(t, at, h.srv.URL+"/hook", "memory-high")
	e.Fleet = evalFleet{func() []*dockwellv1.Server {
		pct := uint64(92)
		switch {
		case tick < 60: // over for 15 minutes, so it opens
		case tick%44 == 21:
			pct = 89 // in the band
		case tick%44 == 43:
			pct = 70 // under it, for one sample
		}
		return connectedAt(at.Now(), pct)
	}}
	for tick = range 480 { // 2 hours
		switch {
		case tick == 0, tick == 40, tick == 42, tick == 479:
			// Start the high reading, cross its duration and group wait,
			// and check again at the end of the two hours.
			tickOn(t, e)
		case tick >= 60 && (tick%44 == 21 || tick%44 == 22 || tick%44 == 43 || tick%44 == 0):
			// Evaluate both the dip and the return to high.
			tickOn(t, e)
		}
		at.add(alerts.Every)
	}
	if got := h.of("memory-high"); len(got) != 1 || !strings.HasPrefix(got[0], "firing:") {
		t.Errorf("2 hours of memory over 90%% with dips sent %q, want one firing message", got)
	}
}

// The band under the line is for resolving alone: memory that's over its rule's
// 90% for a moment, then under it in the band, isn't over for the rule's 10
// minutes when it goes over again an hour later.
func TestMemoryInTheBandIsntOver(t *testing.T) {
	t.Parallel()
	h := newHook(t)
	at := &clock{now: time.Now()}
	tick := 0
	e := evaluatorFor(t, at, h.srv.URL+"/hook", "memory-high")
	e.Fleet = evalFleet{func() []*dockwellv1.Server {
		pct := uint64(88)
		if tick == 0 || tick == 240 {
			pct = 91
		}
		return connectedAt(at.Now(), pct)
	}}
	for sample := range 300 { // 75 minutes
		tick = sample
		switch tick {
		case 0, 1, 40, 42, 240, 241, 280, 282, 299:
			// Look at each spike and return to the band, then after
			// enough time for a wrongly pending alert to be sent.
			tickOn(t, e)
		}
		at.add(alerts.Every)
	}
	if got := h.of("memory-high"); len(got) != 0 {
		t.Errorf("memory over 90%% for a moment twice, an hour apart, sent %q", got)
	}
}

// hold holds each request until its context ends, as a far end that never
// answers, and counts them.
type hold struct{ calls atomic.Int32 }

func (b *hold) RoundTrip(r *http.Request) (*http.Response, error) {
	b.calls.Add(1)
	<-r.Context().Done()
	return nil, r.Context().Err()
}

// A message stays in the outbox until the far end takes it: a stop cuts a send
// short within StopGrace, and the next start sends it again. A far end that
// failed is tried again, past a minute, and gets it once it answers.
func TestTheOutboxDeliversWhatAStopCutShort(t *testing.T) {
	t.Parallel()
	h := newHook(t)
	f, _, _ := evalStand(t, h.srv.URL+"/hook")
	at := &clock{now: time.Now()}
	away := func() []*dockwellv1.Server {
		return []*dockwellv1.Server{{Id: "srv_zz", Name: "web-1", Connection: dockwellv1.Connection_CONNECTION_UNREACHABLE, LastSeenTime: timestamppb.New(at.Now().Add(-time.Hour))}}
	}
	// The far end refuses the first try.
	h.mu.Lock()
	h.code = http.StatusServiceUnavailable
	h.mu.Unlock()
	first := evaluatorOn(f, at)
	first.Fleet = evalFleet{away}
	for range 11 { // fires at 2 minutes, queued and tried at 2.5
		tickOn(t, first)
		at.add(alerts.Every)
	}
	if got := h.of("server-unreachable"); len(got) != 1 {
		t.Fatalf("the first try reached the far end %d times", len(got))
	}

	// The control plane restarts and tries again, but stops while the far end
	// holds the request.
	at.add(time.Minute)
	held := &hold{}
	second := evaluatorOn(f, at)
	second.Fleet, second.Sender = evalFleet{away}, &alerts.Sender{Client: &http.Client{Transport: held}}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { second.Run(ctx); close(done) }()
	for deadline := time.Now().Add(10 * time.Second); held.calls.Load() == 0 && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if held.calls.Load() == 0 {
		t.Fatal("the restarted control plane didn't try again what was in its outbox")
	}
	stopped := time.Now()
	cancel()
	select {
	case <-done:
	case <-time.After(alerts.StopGrace + 5*time.Second):
		t.Fatalf("a far end that never answers held the stop past %v", alerts.StopGrace+5*time.Second)
	}
	if took := time.Since(stopped); took > alerts.StopGrace+2*time.Second {
		t.Errorf("the stop took %v, want about %v at most", took, alerts.StopGrace)
	}

	// It starts again, and the far end answers now.
	h.mu.Lock()
	h.code = http.StatusOK
	h.mu.Unlock()
	at.add(time.Minute)
	third := evaluatorOn(f, at)
	third.Fleet = evalFleet{away}
	tickOn(t, third)
	if got := h.of("server-unreachable"); len(got) != 2 || got[1] != "firing: web-1 can't be reached" {
		t.Errorf("after the restarts, the far end got %q, want the firing message again", got)
	}
	// And only once: what it took is done.
	at.add(time.Minute)
	tickOn(t, third)
	if got := h.of("server-unreachable"); len(got) != 2 {
		t.Errorf("a message the far end took went again: %q", got)
	}
}

// A far end that's down is tried for a day, and given up then, with the channel's
// deliveries saying so; one that comes back within it gets what it missed.
func TestAChannelThatStaysDownIsTriedForADay(t *testing.T) {
	t.Parallel()
	h := newHook(t)
	h.mu.Lock()
	h.code = http.StatusBadGateway
	h.mu.Unlock()
	at := &clock{now: time.Now()}
	e := evaluatorFor(t, at, h.srv.URL+"/hook", "server-unreachable")
	e.Fleet = evalFleet{func() []*dockwellv1.Server {
		return []*dockwellv1.Server{{Id: "srv_zz", Name: "web-1", Connection: dockwellv1.Connection_CONNECTION_UNREACHABLE, LastSeenTime: timestamppb.New(at.Now().Add(-time.Hour))}}
	}}
	tickOn(t, e)
	at.add(2 * time.Minute)
	tickOn(t, e)
	at.add(alerts.GroupWait)
	tickOn(t, e)
	if got := len(h.of("server-unreachable")); got != 1 {
		t.Fatalf("the first delivery made %d attempts", got)
	}
	began := at.Now()
	waits := []time.Duration{10 * time.Second, 30 * time.Second, time.Minute, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute, 15 * time.Minute}
	for i, wait := range waits {
		at.add(wait - time.Second)
		tickOn(t, e)
		if got := len(h.of("server-unreachable")); got != i+1 {
			t.Fatalf("before retry %d was due, the channel had %d attempts, want %d", i+1, got, i+1)
		}
		at.add(time.Second)
		tickOn(t, e)
		if got := len(h.of("server-unreachable")); got != i+2 {
			t.Fatalf("at retry %d, the channel had %d attempts, want %d", i+1, got, i+2)
		}
	}
	// Once the backoff reaches its cap, keep exercising the actual sends
	// across the day without evaluating the unchanged signal between them.
	for at.Now().Sub(began) < 25*time.Hour {
		at.add(15 * time.Minute)
		tickOn(t, e)
	}
	tries := len(h.of("server-unreachable"))
	if tries < 90 || tries > 120 {
		t.Errorf("a far end down for a day was tried %d times, want about every 15 minutes", tries)
	}
	var deliveries []store.AlertDelivery
	if err := e.DB.View(t.Context(), func(tx *store.Tx) error {
		var err error
		deliveries, err = tx.RecentDeliveries(t.Context(), 50)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(deliveries) != 2 || !strings.HasPrefix(deliveries[0].Said, "Dockwell gave up after") || deliveries[1].Said != "502 Bad Gateway" {
		t.Fatalf("the channel's deliveries are %+v, want its first failure and when Dockwell gave up", deliveries)
	}
	if o := deliveries[0].Outcome; o.GetCode() != alertoutcome.GaveUp || int(o.GetAttempts()) != tries ||
		o.GetLastAttempt().GetCode() != alertoutcome.ReceiverRefused || o.GetLastAttempt().GetStatus() != 502 {
		t.Errorf("gave-up outcome = %v, want %d attempts and last refusal 502", o, tries)
	}
	at.add(time.Hour)
	tickOn(t, e)
	if got := len(h.of("server-unreachable")); got != tries {
		t.Errorf("a message given up went again: %d tries, then %d", tries, got)
	}
}

// A message that went gets its resolved one, however the alert ends: under a mute,
// and when its rule is removed, which the message says.
func TestAResolvedMessageFollowsWhatWentOut(t *testing.T) {
	t.Parallel()
	h := newHook(t)
	f, c, b := evalStand(t, h.srv.URL+"/hook")
	sites := dockwellv1connect.NewAlertServiceClient(b, b.origin, connect.WithProtoJSON())
	at := &clock{now: time.Now()}
	reachable := false
	e := evaluatorOn(f, at)
	e.Fleet = evalFleet{func() []*dockwellv1.Server {
		if reachable {
			return connectedAt(at.Now(), 50)
		}
		return []*dockwellv1.Server{{Id: "srv_zz", Name: "web-1", Connection: dockwellv1.Connection_CONNECTION_UNREACHABLE, LastSeenTime: timestamppb.New(at.Now().Add(-time.Hour))}}
	}}
	for range 11 {
		tickOn(t, e)
		at.add(alerts.Every)
	}
	if _, err := sites.MuteAlerts(t.Context(), connect.NewRequest(&dockwellv1.MuteAlertsRequest{Rule: "server-unreachable", Duration: "1h", Reason: "moving it"})); err != nil {
		t.Fatal(err)
	}
	reachable = true
	for range 12 { // 3 minutes, under the mute
		tickOn(t, e)
		at.add(alerts.Every)
	}
	if got := h.of("server-unreachable"); len(got) != 2 || got[1] != "resolved: Resolved: web-1 can't be reached" {
		t.Errorf("under a mute, the far end got %q, want the resolved message as well", got)
	}

	// Its rule removed, an alert that went out is closed, and the far end told why.
	reachable = false
	if _, err := sites.UnmuteAlerts(t.Context(), connect.NewRequest(&dockwellv1.UnmuteAlertsRequest{Rule: "server-unreachable"})); err != nil {
		t.Fatal(err)
	}
	for range 11 {
		tickOn(t, e)
		at.add(alerts.Every)
	}
	gone, err := c.ProposeChange(t.Context(), connect.NewRequest(&dockwellv1.ProposeChangeRequest{Summary: "Stop watching servers", Edits: []*dockwellv1.Edit{{
		Resource: &dockwellv1.ResourceRef{Kind: string(alert.RuleKind), Name: "server-unreachable"}, Delete: true,
	}}}))
	if err != nil {
		t.Fatal(err)
	}
	apply(t, c, gone.Msg.GetChange())
	tickOn(t, e)
	h.mu.Lock()
	last := h.got[len(h.got)-1]
	h.mu.Unlock()
	if text, _ := last["text"].(string); last["status"] != "resolved" || !strings.Contains(text, "Its rule was removed") {
		t.Errorf("when its rule was removed, the far end last got %v", last)
	}
}

// The first of a rule's alerts waits 30 seconds for others to join it, counted
// from the oldest that hasn't gone: apps that go down 20 seconds apart don't hold
// it back.
func TestTheFirstOfManyIsntHeldBack(t *testing.T) {
	t.Parallel()
	h := newHook(t)
	at := &clock{now: time.Now()}
	start := at.Now()
	names := make([]string, 30)
	for i := range names {
		names[i] = fmt.Sprintf("app-%02d", i)
	}
	e := evaluatorFor(t, at, h.srv.URL+"/hook", "app-down")
	e.Health = placedApps(names)
	e.Standings = staggered{start: start, every: 20 * time.Second, now: at.Now}
	var firstSent time.Duration
	for range 80 { // 20 minutes
		tickOn(t, e)
		if firstSent == 0 && len(h.of("app-down")) > 0 {
			firstSent = at.Now().Sub(start)
		}
		at.add(alerts.Every)
	}
	// The first app goes down at once and fires 2 minutes later.
	if firstSent == 0 || firstSent > 2*time.Minute+alerts.GroupWait+alerts.Every {
		t.Errorf("the first of 30 apps going down 20 seconds apart was sent %v in, want within %v", firstSent, 2*time.Minute+alerts.GroupWait+alerts.Every)
	}
}

// staggered says app-NN went down NN times every after start.
type staggered struct {
	start time.Time
	every time.Duration
	now   func() time.Time
}

func (s staggered) Standing(_, _, service string) controlhealth.Standing {
	var n int
	_, _ = fmt.Sscanf(service, "app-%d", &n)
	since := s.start.Add(time.Duration(n) * s.every)
	if s.now().Before(since) {
		return controlhealth.Standing{Heard: true, State: dockwellv1.HealthState_HEALTH_STATE_NO_CHECK}
	}
	return controlhealth.Standing{Heard: true, Down: true, Since: since, State: dockwellv1.HealthState_HEALTH_STATE_NOT_RUNNING}
}

// One rule's alerts that can't be written wait for the next look, and the rest go
// on: the rules after it, and the outbox, so one bad write never silences every
// alert. Once the write can land, the alert opens at once, not after the rule's
// duration again.
func TestARuleThatCantBeWrittenStopsNoOtherAlert(t *testing.T) {
	t.Parallel()
	h := newHook(t)
	f, _, _ := evalStand(t, h.srv.URL+"/hook")
	at := &clock{now: time.Now()}
	e := evaluatorOn(f, at)
	e.Fleet = evalFleet{func() []*dockwellv1.Server {
		s := connectedAt(at.Now(), 95)
		s[0].Stats.Disks[0].UsedBytes = 95
		return s
	}}
	f.execSQL(t, `CREATE TRIGGER keep_out BEFORE INSERT ON alerts WHEN NEW.rule_name = 'disk-full' BEGIN SELECT RAISE(ABORT, 'no room'); END`)
	var said error
	for range 44 { // 11 minutes: past both rules' durations
		if err := e.Tick(t.Context()); err != nil {
			said = err
		}
		e.Wait()
		at.add(alerts.Every)
	}
	if said == nil || !strings.Contains(said.Error(), "rule disk-full") {
		t.Errorf("Tick said %v, want the rule whose write failed", said)
	}
	if got := h.of("memory-high"); len(got) != 1 || !strings.HasPrefix(got[0], "firing:") {
		t.Errorf("with disk-full's write failing, the hook heard %q of memory-high, want it firing", got)
	}
	if got := h.of("disk-full"); len(got) != 0 {
		t.Errorf("the hook heard %q of disk-full, whose write failed", got)
	}

	// It opens at the first look that can write it, and goes out once the outbox's
	// wait for others is over: well inside the rule's 5 minutes.
	f.execSQL(t, `DROP TRIGGER keep_out`)
	for end := at.Now().Add(alerts.GroupWait); !at.Now().After(end); at.add(alerts.Every) {
		tickOn(t, e)
	}
	if got := h.of("disk-full"); len(got) != 1 || !strings.HasPrefix(got[0], "firing:") {
		t.Errorf("%v after its write could land, the hook heard %q of disk-full, want it firing", alerts.GroupWait, got)
	}
}
