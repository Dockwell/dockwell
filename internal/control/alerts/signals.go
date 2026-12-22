// SPDX-License-Identifier: AGPL-3.0-only

package alerts

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/checks"
	"github.com/dockwell/dockwell/internal/control/health"
	"github.com/dockwell/dockwell/internal/control/publish"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/ingress"
	"github.com/dockwell/dockwell/internal/resource/alert"
	"github.com/dockwell/dockwell/internal/resource/backuppolicy"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
)

// signals reads, once a tick, what the control plane holds of servers, services,
// certificates, backups and changes, for each rule to judge.
type signals struct {
	e   *Evaluator
	now time.Time

	servers      []*dockwellv1.Server
	health       []*dockwellv1.ServiceHealth
	read         bool
	previewEnvs  map[string]bool
	previewsRead bool
	replicas     []ReplicaReading
	replicasRead bool
	replicasErr  error
	// lastChange is the newest failed change read, which the next tick reads after.
	lastChange time.Time
}

// of is what a rule's signal says of each thing it watches.
func (s *signals) of(ctx context.Context, r rule) ([]finding, error) {
	switch r.spec.GetCondition() {
	case resourcev1.AlertRule_CONDITION_SERVICE_DOWN:
		return s.servicesDown(ctx, r)
	case resourcev1.AlertRule_CONDITION_SERVER_UNREACHABLE:
		return s.unreachable(), nil
	case resourcev1.AlertRule_CONDITION_DISK_FULL:
		return s.disks(r), nil
	case resourcev1.AlertRule_CONDITION_MEMORY_HIGH:
		return s.memory(r), nil
	case resourcev1.AlertRule_CONDITION_CERTIFICATE_EXPIRING:
		return s.certificates(ctx, r)
	case resourcev1.AlertRule_CONDITION_CERTIFICATE_FAILED:
		out, err := s.certificates(ctx, r)
		if err != nil {
			return nil, err
		}
		revocations, err := s.revocations(ctx)
		if err != nil {
			return nil, err
		}
		out = append(out, revocations...)
		dropped, err := s.droppedCertificates(ctx)
		return append(out, dropped...), err
	case resourcev1.AlertRule_CONDITION_BACKUP_FAILED:
		return s.backupsFailed(ctx)
	case resourcev1.AlertRule_CONDITION_BACKUP_LATE:
		return s.backupsLate(ctx)
	case resourcev1.AlertRule_CONDITION_CHANGE_FAILED:
		return s.changesFailed(ctx, r)
	case resourcev1.AlertRule_CONDITION_CHECK_DOWN:
		return s.checksDown(), nil
	case resourcev1.AlertRule_CONDITION_RESTORE_DRILL_FAILED:
		return s.drillsFailed(ctx)
	case resourcev1.AlertRule_CONDITION_RESTORE_DRILL_LATE:
		return s.drillsLate(ctx)
	case resourcev1.AlertRule_CONDITION_UPDATE_AVAILABLE:
		return s.updates(ctx, r), nil
	case resourcev1.AlertRule_CONDITION_CATALOG_SOURCE_STUCK:
		return s.catalogsStuck(ctx), nil
	case resourcev1.AlertRule_CONDITION_DATABASE_REPLICA:
		return s.databaseReplicas(ctx, r)
	case resourcev1.AlertRule_CONDITION_DATABASE_UNREACHABLE:
		return s.unreached(), nil
	case resourcev1.AlertRule_CONDITION_DOMAIN_UNPUBLISHED:
		return s.unpublished(ctx, r)
	case resourcev1.AlertRule_CONDITION_DRAIN_FAILING:
		if s.e.DrainFailures == nil {
			return nil, nil
		}
		bad, err := s.e.DrainFailures(ctx)
		if err != nil {
			return nil, err
		}
		var out []finding
		for key, name := range bad {
			subject, server, _ := strings.Cut(strings.TrimPrefix(key, store.AuditDrainPrefix), "/")
			srv, what := "the control server", "events"
			if server != "" {
				what = "logs"
				if err := s.e.DB.View(ctx, func(tx *store.Tx) error { row, err := tx.GetServer(ctx, server); srv = row.Name; return err }); err != nil {
					return nil, err
				}
			}
			out = append(out, finding{thing: "drain:" + key, verdict: holds, title: name + " cannot send " + what + " on " + srv, detail: "Check the connection and backlog in Integrations.", subjectID: subject, serverID: server, subjectName: name, path: "/settings/integrations", facts: Facts{Server: srv}})
		}
		return out, nil
	case resourcev1.AlertRule_CONDITION_CLOUD_NEEDS_REVIEW:
		return s.cloudNeedsReview(ctx)
	case resourcev1.AlertRule_CONDITION_DATABASE_FAILOVER:
		return nil, nil
	case resourcev1.AlertRule_CONDITION_FLEET_UNPROVEN:
		if s.e.FleetRefusals == nil {
			return nil, nil
		}
		refusals, err := s.e.FleetRefusals(ctx)
		var out []finding
		for i := range refusals {
			r := &refusals[i]
			family := revision.FamilyName(r.Family)
			title := r.Summary + " waits for a server that serves " + r.Domain + " over " + family
			if r.Kept {
				title = r.Summary + " kept " + r.Domain + "'s servers, as no other is shown to serve it over " + family
			}
			out = append(out, finding{
				thing: "fleet-unproven:" + r.Summary + "/" + r.Domain + "/" + family, verdict: holds, since: r.Since,
				title:  title,
				detail: strings.TrimSuffix(r.Message, ".") + ". Open Traffic path to see what each server lacks.", subjectID: r.Domain, subjectName: r.Domain, path: trafficPathOf(r.Domain),
			})
		}
		return out, err
	case resourcev1.AlertRule_CONDITION_OWNER_DNS_STALE:
		if s.e.OwnerDNS == nil {
			return nil, nil
		}
		domains, err := s.e.OwnerDNS(ctx)
		var out []finding
		for _, domain := range domains {
			out = append(out, finding{thing: "owner-dns:" + domain, verdict: holds, title: domain + "'s DNS needs attention", detail: "Open Traffic path to check its records.", subjectID: domain, subjectName: domain, path: trafficPathOf(domain)})
		}
		return out, err
	case resourcev1.AlertRule_CONDITION_DNS_MOVE_STALLED:
		return s.movesStalled(ctx)
	case resourcev1.AlertRule_CONDITION_DNS_MOVE_COVERAGE:
		return s.movesUncovered(ctx, true)
	case resourcev1.AlertRule_CONDITION_DNS_MOVE_PARTIAL:
		return s.movesUncovered(ctx, false)
	case resourcev1.AlertRule_CONDITION_UNSPECIFIED:
	}
	return nil, fmt.Errorf("no signal for %v", r.spec.GetCondition())
}

// Following is a catalog source that follows a branch, as the control plane's last
// look at it found it (ADR 0077).
type Following struct {
	// Name is the source's, and Branch the branch it follows.
	Name, Branch string
	// Looked says the control plane has looked at it since it started.
	Looked bool
	// Problem says why it isn't at the branch's commit, since Since. Empty when it is.
	Problem string
	Since   time.Time
}

// catalogsStuck says, of each source that follows a branch, whether the last look
// left it short of its branch's commit. One not looked at since the control plane
// started says nothing, so what's open stays open.
func (s *signals) catalogsStuck(ctx context.Context) []finding {
	if s.e.Catalogs == nil {
		return nil
	}
	var out []finding
	for _, c := range s.e.Catalogs(ctx) {
		f := finding{thing: "catalog-source:" + c.Name, subjectID: c.Name, subjectName: c.Name, path: "/catalog/sources", verdict: fine}
		switch {
		case !c.Looked:
			f.verdict = unknown
		case c.Problem != "":
			f.verdict, f.since = holds, c.Since
			f.title = "The catalog " + c.Name + " can't follow " + c.Branch
			f.detail = c.Problem + " What it offers stays as it was, and nothing installed changes. Look at it on Catalog sources, then check now or pin it."
		}
		out = append(out, f)
	}
	return out
}

// unpublished is what Dockwell published at Cloudflare that the drift timer found
// gone or changed: one finding for each tunnel, and each zone's records, not one for
// each domain, as a zone's rule gone takes every domain in it (ADR 0104).
func (s *signals) unpublished(ctx context.Context, r rule) ([]finding, error) {
	if s.e.DB == nil {
		return nil, nil
	}
	var rules []store.CloudflareRule
	var records []store.CloudflareRecord
	var replaced []finding
	if err := s.e.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		if rules, err = tx.CloudflareRulesAll(ctx); err != nil {
			return err
		}
		if records, err = tx.CloudflareRecordsAll(ctx); err != nil {
			return err
		}
		replaced, err = s.editsReplaced(ctx, tx, r)
		return err
	}); err != nil {
		return nil, err
	}
	byThing := map[string]*finding{}
	var order []string
	add := func(thing string, f finding) *finding {
		if got, ok := byThing[thing]; ok {
			return got
		}
		f.thing, f.path, f.verdict = thing, "/domains", fine
		byThing[thing] = &f
		order = append(order, thing)
		return byThing[thing]
	}
	for i := range rules {
		r := &rules[i]
		f := add("cloudflare-tunnel:"+r.TunnelID+":"+r.Zone, finding{subjectID: r.TunnelID, subjectName: r.Zone})
		if r.State == store.CloudflarePublished || f.verdict != fine {
			continue
		}
		f.verdict = holds
		switch r.State {
		case store.CloudflareTunnelDeleted:
			f.title = "The tunnel that served " + r.Zone + " was deleted in Cloudflare"
			f.detail = "Every domain in " + r.Zone + " published through it can't be reached. Publish them another way from Domains."
		case store.CloudflareUnreadable:
			f.title, f.detail = cantRead(r.Zone)
		case store.CloudflareTunnelUnproven:
			f.title = "Dockwell can't prove the tunnel that serves " + r.Zone + " runs on its server alone"
			f.detail = "It runs more than once there in ways that disagree, or isn't connected, so " + r.Zone + "'s names may not reach their apps. Check cloudflared on the server, or publish them another way from Domains."
		case store.CloudflareTunnelShared:
			f.title = "The tunnel that serves " + r.Zone + " runs on another server too"
			f.detail = "Cloudflare sends " + r.Zone + "'s names to whichever server answers, so some reach one with no route for them. Stop the tunnel there, or publish them another way from Domains."
		default:
			f.title = r.Hostname + " is gone from its tunnel"
			f.detail = "Every domain in " + r.Zone + " published through it can't be reached. Put it back from Domains."
		}
	}
	for i := range records {
		r := &records[i]
		if r.Type == "pending" {
			continue
		}
		f := add("cloudflare-dns:"+r.ZoneID, finding{subjectID: r.ZoneID, subjectName: r.Zone})
		// A fleet route's record taken out, withdrawing, or held, is the record keeper's (ADR 0120, E4).
		if r.State == store.CloudflarePublished || r.State == store.CloudflareWithdrawn || r.State == store.CloudflareWithdrawing || f.verdict != fine {
			continue
		}
		f.verdict = holds
		if r.State == store.CloudflareUnreadable {
			f.title, f.detail = cantRead(r.Zone)
			continue
		}
		f.title = "A DNS record Dockwell wrote in " + r.Zone + " is gone"
		f.detail = r.Name + "'s record was removed or changed in Cloudflare, so it may not reach its app. Put it back from Domains."
	}
	out := make([]finding, 0, len(order)+len(replaced))
	for _, thing := range order {
		out = append(out, *byThing[thing])
	}
	return append(append(out, replaced...), s.fleetRecords(ctx)...), nil
}

// fleetRecords are the fleet domains whose records the record keeper couldn't
// change, in the provider's words, each its own, so one doesn't hide another (ADR
// 0120).
func (s *signals) fleetRecords(ctx context.Context) []finding {
	if s.e.FleetRecords == nil {
		return nil
	}
	var out []finding
	for _, t := range s.e.FleetRecords(ctx) {
		f := finding{thing: "fleet-records:" + t.Domain, subjectID: t.Domain, subjectName: t.Domain, path: "/domains", verdict: fine}
		if t.Problem != "" {
			f.verdict, f.since = holds, t.Since
			f.title = "Dockwell can't keep " + t.Domain + "'s DNS records"
			f.detail = sentenceOf(t.Problem) + " Its records stay as they are, so a server that stops serving it stays in them. Check " + cmp.Or(t.Provider, "its DNS provider") + " under Integrations."
		}
		out = append(out, f)
	}
	return out
}

// sentenceOf ends what a provider said with a full stop.
func sentenceOf(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || strings.HasSuffix(s, ".") {
		return s
	}
	return s + "."
}

// didTo is what Dockwell did to a tunnel's rule, in a word.
func didTo(a dockwellv1.ProviderAction) string {
	if a == dockwellv1.ProviderAction_PROVIDER_ACTION_REMOVE_RULE {
		return "removed"
	}
	return "added"
}

// cantRead is the alert's words for a zone Dockwell can't read at Cloudflare.
func cantRead(zone string) (title, detail string) {
	return "Dockwell can't read " + zone + " at Cloudflare",
		"Its DNS provider isn't connected, or Cloudflare refuses its token, so whether its domains reach their apps isn't known. Check the provider under Integrations."
}

// editsReplaced are edits made in Cloudflare that a write of Dockwell's replaced, in
// the last hour, each said once: whoever made one isn't watching the change that
// replaced it (ADR 0104, section 4).
func (s *signals) editsReplaced(ctx context.Context, tx *store.Tx, r rule) ([]finding, error) {
	events, err := tx.EventsSince(ctx, publish.ActionReplaced, s.now.Add(-changesBack), 100)
	if err != nil {
		return nil, err
	}
	var out []finding
	for i := range events {
		ev := &events[i]
		cf, ok := publish.ReadEvent(ev)
		if !ok {
			continue
		}
		thing := "cloudflare-edit:" + ev.ID
		told, err := tx.AlertTold(ctx, r.id, thing)
		if err != nil {
			return nil, err
		}
		if told {
			continue
		}
		out = append(out, finding{
			thing: thing, verdict: holds, since: ev.At, subjectID: ev.Subject, subjectName: cf.GetTarget(), path: "/domains",
			title:  "An edit to the tunnel " + cf.GetTarget() + " in Cloudflare was replaced",
			detail: "It was saved just as Dockwell " + didTo(cf.GetAction()) + " " + cf.GetName() + ", so what it changed is gone. Make the edit again in Cloudflare.",
		})
	}
	return out, nil
}

// Revocation is a key a server that's gone had, which the control plane hasn't
// revoked yet (ADR 0090).
type Revocation struct {
	Serial string
	// Names are its certificate's, and Servers the servers gone that had it, by ID.
	Names, Servers []string
	// Message says why revoking it failed, since Since; empty while it hasn't.
	Message string
	Since   time.Time
}

// revocations says, of each key a server that's gone had, whether revoking it fails:
// until it's revoked, a copy of it still works. One revoked is gone from the list,
// and what it had open resolves.
func (s *signals) revocations(ctx context.Context) ([]finding, error) {
	if s.e.Revocations == nil {
		return nil, nil
	}
	list, err := s.e.Revocations(ctx)
	if err != nil {
		return nil, err
	}
	var out []finding
	err = s.e.DB.View(ctx, func(tx *store.Tx) error {
		for _, r := range list {
			names := make([]string, 0, len(r.Servers))
			for _, id := range r.Servers {
				name := id
				if srv, err := tx.GetServer(ctx, id); err == nil {
					name = srv.Name
				}
				names = append(names, name)
			}
			who := strings.Join(names, " and ")
			domains := strings.Join(r.Names, ", ")
			f := finding{thing: "revoke:" + r.Serial, subjectID: r.Serial, subjectName: domains, path: "/domains", verdict: fine, facts: Facts{Server: who}}
			if r.Message != "" {
				f.verdict, f.since = holds, r.Since
				f.title = "The key " + who + " had for " + domains + " isn't revoked"
				// Revoking goes to the CA, signed with the certificate's own key: no DNS provider is in it.
				f.detail = strings.TrimSuffix(r.Message, ".") + ". Until it is, a copy of it still works for " + domains + ". Dockwell asks the CA again on its own; if it keeps failing, check the CA's status."
			}
			out = append(out, f)
		}
		return nil
	})
	return out, err
}

// DroppedCertificate is a certificate by DNS that reissued without one or more
// failing names so the remaining names did not expire (ADR 0138, U2).
type DroppedCertificate struct {
	Holder  string
	Name    string
	Dropped []string
	Message string
}

// droppedCertificates raises CONDITION_CERTIFICATE_FAILED for each name dropped
// from a reissued certificate so failing names on a shared certificate never go
// silent once the other names renew. When the name is issued again, it leaves
// the list and any open alert resolves.
func (s *signals) droppedCertificates(ctx context.Context) ([]finding, error) {
	if s.e.DroppedCertificates == nil {
		return nil, nil
	}
	list, err := s.e.DroppedCertificates(ctx)
	if err != nil {
		return nil, err
	}
	var out []finding
	for _, d := range list {
		why := strings.TrimSuffix(strings.TrimSpace(d.Message), ".")
		if why == "" {
			why = "Its DNS-01 authorization failed"
		}
		for _, name := range d.Dropped {
			title := name + " was dropped from its certificate"
			if d.Name != "" {
				title = name + " was dropped from certificate " + d.Name
			}
			out = append(out, finding{
				thing:       "cert-dropped:" + d.Holder + ":" + name,
				subjectID:   d.Holder,
				subjectName: name,
				path:        "/domains",
				verdict:     holds,
				title:       title,
				detail:      why + ". The remaining names were reissued without " + name + ", so visitors to " + name + " get an HTTPS error until it can be proven again. Domains says what to fix.",
			})
		}
	}
	return out, nil
}

// Checks are how the install's checks of a URL stand.
type Checks interface {
	Statuses() []checks.Status
	// Loaded reports whether the checks have been read yet.
	Loaded() bool
}

// checksDown says, of each check that has run, whether it's down: as many runs in
// a row as it says have failed, and not yet checks.UpAfter in a row passed since.
// A check that's failing fewer isn't down as yet, and one that hasn't run says
// nothing.
func (s *signals) checksDown() []finding {
	if s.e.Checks == nil {
		return nil
	}
	// Until the runner has read the install's checks, it knows nothing of any:
	// every check is in the dark, and what's open stays open.
	if !s.e.Checks.Loaded() {
		return []finding{{thing: checks.AlertThing, prefix: true, verdict: unknown}}
	}
	var out []finding
	for _, c := range s.e.Checks.Statuses() {
		host := c.Spec.GetAddress()
		if u, err := url.Parse(host); err == nil && u.Host != "" {
			host = u.Host
		}
		f := finding{thing: checks.AlertThing + c.ID, subjectID: c.ID, subjectName: c.Name, path: "/alerts/checks", facts: Facts{Where: host}}
		if c.Problem != "" {
			// It can't run: what it had open stays open.
			f.verdict = unknown
			out = append(out, f)
			continue
		}
		switch c.State {
		case dockwellv1.AlertCheckState_ALERT_CHECK_STATE_DOWN:
			f.verdict, f.since = holds, c.Since
			f.title = host + " is down"
			// What the newest failed run said: not a run that couldn't start,
			// and not a pass on the way back up.
			said := "it didn't answer as it should"
			for _, r := range c.Runs {
				if !r.GetSkipped() && !r.GetOk() && r.GetSaid() != "" {
					said = r.GetSaid()
					if timeout := r.GetTimeout(); timeout != nil {
						f.facts.CheckTimeout = timeout.AsDuration()
						f.facts.CheckFailures = max(c.Spec.GetDownAfter(), 1)
					}
					break
				}
			}
			// When it went down is the alert's since, which each reader sees in their own zone.
			f.detail = fmt.Sprintf("Checked from %s: %s, %d runs in a row. People reaching %s may get the same. Check what serves it, then its logs.",
				checks.From, said, max(c.Spec.GetDownAfter(), 1), host)
		case dockwellv1.AlertCheckState_ALERT_CHECK_STATE_UP:
			f.verdict = fine
		case dockwellv1.AlertCheckState_ALERT_CHECK_STATE_FAILING:
			// On its way to down, or not yet back up: an open alert stays open and
			// starts its clear time again, and nothing opens.
			f.verdict = nearly
		default:
			// Waiting for a first run, as after the control plane starts again or
			// the check changed: an open alert stays open.
			f.verdict = unknown
		}
		out = append(out, f)
	}
	return out
}

func (s *signals) fleet() []*dockwellv1.Server {
	if s.servers == nil && s.e.Fleet != nil {
		s.servers = s.e.Fleet.List()
	}
	return s.servers
}

func (s *signals) servicesDown(ctx context.Context, r rule) ([]finding, error) {
	if !s.read {
		if s.e.Health == nil {
			return nil, errors.New("nothing tells the control plane how services are")
		}
		h, err := s.e.Health.Placed(ctx)
		if err != nil {
			return nil, err
		}
		s.health, s.read = h, true
	}
	skipPreviews := s.isDefaultRule(r.name)
	var previews map[string]bool
	if skipPreviews {
		previews = s.loadPreviewEnvs(ctx)
	}
	var out []finding
	for _, svc := range s.health {
		if skipPreviews && previews[svc.GetResource().GetScope()] {
			continue
		}
		name := svc.GetResource().GetName()
		project := docker.Project(svc.GetResource().GetScope())
		for _, on := range svc.GetServers() {
			f := finding{
				thing: "svc:" + svc.GetId() + "@" + on.GetServerId(), serverID: on.GetServerId(),
				subjectID: svc.GetId(), subjectName: name, path: "/apps/" + svc.GetId(),
				facts: Facts{Server: on.GetServerName()}, verdict: unknown,
			}
			if state := on.GetState(); state == dockwellv1.HealthState_HEALTH_STATE_UNKNOWN || state == dockwellv1.HealthState_HEALTH_STATE_UNSPECIFIED {
				// Its server is away, or hasn't said: server-unreachable says that.
				out = append(out, f)
				continue
			}
			standing := s.standing(on, project, name)
			switch {
			case !standing.Heard:
			case standing.Finished, standing.State == dockwellv1.HealthState_HEALTH_STATE_PAUSED, !standing.Down:
				// A job that did its work, and an app someone paused, aren't down.
				f.verdict = fine
			default:
				f.verdict, f.since = holds, standing.Since
				switch {
				case standing.Flapping:
					f.facts.Variant, f.title = "flapping", fmt.Sprintf("%s keeps going down on %s", name, on.GetServerName())
				case standing.State == dockwellv1.HealthState_HEALTH_STATE_UNHEALTHY:
					f.facts.Variant, f.title = "unhealthy", fmt.Sprintf("%s fails its health check on %s", name, on.GetServerName())
				case standing.State == dockwellv1.HealthState_HEALTH_STATE_NOT_RUNNING:
					f.facts.Variant, f.title = "not_running", fmt.Sprintf("%s isn't running on %s", name, on.GetServerName())
				default:
					f.facts.Variant, f.title = "restarting", fmt.Sprintf("%s keeps restarting on %s", name, on.GetServerName())
				}
				f.detail = "Its visitors get an error there. Its logs say why: fix it, then deploy again, or roll back to what ran before."
			}
			out = append(out, f)
		}
	}
	return out, nil
}

// standing is how a service stands on a server: as the health recorder folds it,
// or, with none, as its state says.
func (s *signals) standing(on *dockwellv1.ServerHealth, project, name string) health.Standing {
	if s.e.Standings != nil {
		return s.e.Standings.Standing(on.GetServerId(), project, name)
	}
	st := health.Standing{Heard: true, State: on.GetState()}
	if state := on.GetState(); state == dockwellv1.HealthState_HEALTH_STATE_UNHEALTHY || state == dockwellv1.HealthState_HEALTH_STATE_NOT_RUNNING {
		st.Down = true
		if on.GetSince() != nil {
			st.Since = on.GetSince().AsTime()
		}
	}
	return st
}

func (s *signals) unreachable() []finding {
	var out []finding
	for _, srv := range s.fleet() {
		f := finding{thing: "srv:" + srv.GetId(), serverID: srv.GetId(), path: "/servers/" + srv.GetId(), facts: Facts{Server: srv.GetName()}}
		switch srv.GetConnection() {
		case dockwellv1.Connection_CONNECTION_CONNECTED:
			f.verdict = fine
		case dockwellv1.Connection_CONNECTION_UNREACHABLE:
			f.verdict, f.title = holds, srv.GetName()+" can't be reached"
			// After a restart every agent has to dial in again, so its clock starts
			// then, not when it was last heard before.
			f.since = s.e.started
			// Since when is the alert's since, said in each reader's zone; only a restart is said here.
			last := " since the control plane started"
			if seen := srv.GetLastSeenTime(); seen != nil {
				if seen.AsTime().After(f.since) {
					f.since = seen.AsTime()
				}
				last = ""
			}
			f.detail = fmt.Sprintf("Dockwell hasn't heard from its agent%s. What runs there may still run, but nothing there can be changed or checked. Check the server is up and reaches the control plane, then run systemctl restart dockwell on it.", last)
		default:
			continue // it hasn't joined yet
		}
		out = append(out, f)
	}
	return out
}

// fresh are a server's stats, while they say how it is now.
func (s *signals) fresh(srv *dockwellv1.Server) *dockwellv1.ServerStats {
	st := srv.GetStats()
	if srv.GetConnection() != dockwellv1.Connection_CONNECTION_CONNECTED || st == nil || st.GetTime() == nil || s.now.Sub(st.GetTime().AsTime()) > statsGoodFor {
		return nil
	}
	return st
}

func percent(used, total uint64) int {
	if total == 0 {
		return 0
	}
	return int(math.Round(float64(used) * 100 / float64(total)))
}

func (s *signals) disks(r rule) []finding {
	var out []finding
	limit := int(r.spec.GetThreshold())
	for _, srv := range s.fleet() {
		prefix := "disk:" + srv.GetId() + ":"
		st := s.fresh(srv)
		if st == nil {
			out = append(out, finding{thing: prefix, prefix: true, verdict: unknown})
			continue
		}
		for _, d := range st.GetDisks() {
			pct := percent(d.GetUsedBytes(), d.GetSizeBytes())
			f := finding{
				thing: prefix + d.GetMountPoint(), serverID: srv.GetId(), path: "/servers/" + srv.GetId(),
				verdict: level(d.GetSizeBytes() > 0, pct, limit), facts: Facts{Server: srv.GetName(), Where: d.GetMountPoint(), Value: int32(pct)}, //nolint:gosec // a percent
			}
			if f.verdict == holds {
				f.title = fmt.Sprintf("%s's disk %s is %d%% full", srv.GetName(), d.GetMountPoint(), pct)
				f.detail = fmt.Sprintf("It's over %d%%. Once it fills, apps there can't write, and Docker can't pull. Free space with docker system prune, or grow the disk.", limit)
			}
			out = append(out, f)
		}
	}
	return out
}

func (s *signals) memory(r rule) []finding {
	var out []finding
	limit := int(r.spec.GetThreshold())
	for _, srv := range s.fleet() {
		f := finding{thing: "mem:" + srv.GetId(), serverID: srv.GetId(), path: "/servers/" + srv.GetId(), verdict: unknown, facts: Facts{Server: srv.GetName()}}
		if st := s.fresh(srv); st != nil {
			pct := percent(st.GetMemoryUsedBytes(), st.GetMemoryTotalBytes())
			f.facts.Value = int32(pct) //nolint:gosec // a percent
			if f.verdict = level(st.GetMemoryTotalBytes() > 0, pct, limit); f.verdict == holds {
				f.title = fmt.Sprintf("%s uses %d%% of its memory", srv.GetName(), pct)
				f.detail = fmt.Sprintf("It's over %d%%. Past what it has, the kernel stops apps to free memory. The server's page says which app takes it: give the server more, or the app a limit.", limit)
			}
		}
		out = append(out, f)
	}
	return out
}

// level judges a percent against a rule's threshold: over it holds, and an open
// alert is clear of it only once it's band points under, so a level that hovers
// about the line doesn't open and resolve over and over. Under the line, within
// the band, it's nearly: a pending alert starts again there, as it isn't over.
func level(known bool, pct, limit int) verdict {
	switch {
	case !known:
		return fine
	case pct > limit:
		return holds
	case pct > limit-band:
		return nearly
	}
	return fine
}

func (s *signals) certificates(ctx context.Context, r rule) ([]finding, error) {
	expiring := r.spec.GetCondition() == resourcev1.AlertRule_CONDITION_CERTIFICATE_EXPIRING
	days := int(r.spec.GetThreshold())
	names := map[string]string{}
	for _, srv := range s.fleet() {
		names[srv.GetId()] = srv.GetName()
	}
	var out []finding
	err := s.e.DB.View(ctx, func(tx *store.Tx) error {
		routes, err := tx.ListKind(ctx, string(route.Kind))
		if err != nil {
			return err
		}
		ids := make([]string, len(routes))
		for i := range routes {
			ids[i] = routes[i].ID
		}
		placed, err := tx.LatestDeployments(ctx, ids)
		if err != nil {
			return err
		}
		seen := map[string]bool{}
		for i := range routes {
			rt := &routes[i]
			spec, err := s.e.Keeper.Decode(ctx, tx, store.InRevision(rt.ID, rt.Kind, rt.Revision), rt.Spec)
			if err != nil {
				return err
			}
			r := spec.(*resourcev1.Route)
			if r.GetDomain() == "" || r.GetTls() == ingress.TLSOff {
				continue
			}
			for j := range placed[rt.ID] {
				d := &placed[rt.ID][j]
				thing := "cert:" + r.GetDomain() + "@" + d.Server
				if seen[thing] || names[d.Server] == "" {
					continue
				}
				seen[thing] = true
				out = append(out, s.certificate(thing, r.GetDomain(), d.Server, names[d.Server], rt.ID, expiring, days))
			}
		}
		return nil
	})
	return out, err
}

func (s *signals) certificate(thing, domain, server, serverName, routeID string, expiring bool, days int) finding {
	f := finding{thing: thing, serverID: server, subjectID: routeID, subjectName: domain, path: "/domains", verdict: unknown, facts: Facts{Server: serverName}}
	status, connected := s.e.Domains.Domain(server, domain)
	if !connected || status == nil {
		return f
	}
	c := status.GetCertificate()
	f.verdict = fine
	switch {
	case expiring && c.GetState() == dockwellv1.CertificateState_CERTIFICATE_STATE_ISSUED && c.GetExpireTime() != nil:
		remaining := c.GetExpireTime().AsTime().Sub(s.now)
		if remaining < time.Duration(days)*24*time.Hour {
			left := max(int(math.Ceil(remaining.Hours()/24)), 0)
			f.verdict, f.facts.Value = holds, int32(left) //nolint:gosec // days, under 90
			switch left {
			case 0:
				f.title = domain + "'s certificate has ended"
			case 1:
				f.title = domain + "'s certificate ends within a day"
			default:
				f.title = fmt.Sprintf("%s's certificate ends in %d days", domain, left)
			}
			why := "Its renewal hasn't worked yet."
			if c.GetMessage() != "" {
				why = c.GetMessage()
			}
			f.detail = fmt.Sprintf("Dockwell renews a certificate 30 days before it ends, and this one hasn't been: %s Once it ends, visitors get an error over HTTPS. Check %s still points at %s, then see Domains.", why, domain, serverName)
		}
	case !expiring && c.GetState() == dockwellv1.CertificateState_CERTIFICATE_STATE_FAILED:
		f.verdict = holds
		f.title = domain + " has no certificate"
		why := "Its certificate couldn't be issued."
		if c.GetMessage() != "" {
			why = c.GetMessage()
		}
		f.detail = why + " Visitors get an error over HTTPS until it has one. Domains says what to fix."
	case !expiring && c.GetState() == dockwellv1.CertificateState_CERTIFICATE_STATE_PENDING:
		f.verdict = unknown // it's being issued: whether it will be is yet to say
	}
	return f
}

func (s *signals) backupsFailed(ctx context.Context) ([]finding, error) {
	var out []finding
	err := s.e.DB.View(ctx, func(tx *store.Tx) error {
		// However long ago a volume's newest backup was, it says how its backups
		// stand: a failure stays one until a backup works, or the volume goes.
		latest, err := tx.LatestBackups(ctx, time.Time{})
		if err != nil {
			return err
		}
		// Each is named by what it's of, as the Backups page names it, so two
		// databases' volumes, each called data, are told apart (#1206 audit's review, M2).
		tree, err := scope.Load(ctx, tx)
		if err != nil {
			return err
		}
		volumes, err := tx.ListKind(ctx, "volume")
		if err != nil {
			return err
		}
		there := make(map[string]bool, len(volumes))
		for i := range volumes {
			there[volumes[i].ID] = true
		}
		for k := range latest {
			b := latest[k]
			if !there[b.VolumeID] {
				continue
			}
			// Its subject is what the backup is of, as the panel's titles and the mail both say it
			// (#1206 audit's re-check, N1).
			name := scope.Owned(tree.Owner(b.EnvironmentID), b.Volume)
			f := finding{thing: "vol:" + b.VolumeID, serverID: b.ServerID, subjectID: b.VolumeID, subjectName: name, path: "/backups", verdict: fine}
			at := b.StartedAt
			if b.FinishedAt != nil {
				at = *b.FinishedAt
			}
			switch {
			case b.State == store.BackupRunning:
				f.verdict = unknown
			case b.State == store.BackupFailed:
				f.verdict, f.since, f.facts.Variant = holds, at, "failed"
				f.title = "The backup of " + name + " failed"
				f.detail = sentence(b.Error) + ". Until one works, there's no newer copy to restore. Backups says more: fix it, then back it up again."
			case b.CopyError != "":
				f.verdict, f.since, f.facts.Variant, f.facts.Where = holds, at, "copy", b.Destination
				f.title = fmt.Sprintf("The backup of %s didn't reach %s", name, b.Destination)
				f.detail = sentence(b.CopyError) + ". It's on its server alone, so it goes if the server does. Backups says more."
			}
			out = append(out, f)
		}
		return nil
	})
	return out, err
}

// drillsFailed follows each volume's newest backup that a restore drill checked, on
// each server (ADR 0068): it holds while that backup's drill failed, and resolves once
// a backup at least as new passes. Deleting the failed backup alone doesn't resolve
// it, and a drill of an older backup, or one that wasn't checked, says nothing here.
func (s *signals) drillsFailed(ctx context.Context) ([]finding, error) {
	var out []finding
	err := s.e.DB.View(ctx, func(tx *store.Tx) error {
		volumes, err := tx.ListKind(ctx, "volume")
		if err != nil {
			return err
		}
		for i := range volumes {
			drills, err := tx.ListDrills(ctx, store.DrillFilter{VolumeID: volumes[i].ID})
			if err != nil {
				return err
			}
			if len(drills) == 0 {
				continue
			}
			type judged struct {
				drill  store.Drill
				backup time.Time // when what it checked was taken
				volume string
			}
			newest := map[string]judged{} // by server
			for k := range drills {
				d := &drills[k]
				if d.Result != store.DrillPassed && d.Result != store.DrillFailed {
					continue
				}
				b, err := tx.GetBackup(ctx, d.BackupID)
				switch {
				case errors.Is(err, store.ErrNotFound):
					// A failed backup that's gone still counts, until a newer one passes.
					if d.Result != store.DrillFailed {
						continue
					}
					b = store.Backup{StartedAt: cmp.Or(d.BackupAt, d.StartedAt), Volume: volumes[i].Name}
				case err != nil:
					return err
				}
				had, ok := newest[d.ServerID]
				// Drills come newest first: of two of one backup, the newest stands.
				if !ok || b.StartedAt.After(had.backup) {
					newest[d.ServerID] = judged{drill: *d, backup: b.StartedAt, volume: cmp.Or(b.Volume, volumes[i].Name)}
				}
			}
			for server := range newest {
				j := newest[server]
				f := finding{thing: "drill:" + volumes[i].ID + ":" + server, serverID: server, subjectID: volumes[i].ID, subjectName: j.volume, path: "/backups", verdict: fine}
				if j.drill.Result == store.DrillFailed {
					at := j.drill.StartedAt
					if j.drill.FinishedAt != nil {
						at = *j.drill.FinishedAt
					}
					f.verdict, f.since = holds, at
					f.title = "The newest checked backup of " + j.volume + " doesn't restore"
					f.detail = sentence(j.drill.Why) + ". A restore of it would come back the same. Back it up again, and check the new one."
				}
				out = append(out, f)
			}
		}
		return nil
	})
	return out, err
}

// drillsLate holds for a policy that drills and has gone two of its periods, on a
// server it runs on, without a drill that passed: its drills weren't checked, or
// never ran. backup-late reads backups' runs alone, so this says it (ADR 0068).
func (s *signals) drillsLate(ctx context.Context) ([]finding, error) {
	var out []finding
	now := s.e.now()
	err := s.e.DB.View(ctx, func(tx *store.Tx) error {
		stored, err := tx.ListKind(ctx, string(backuppolicy.Kind))
		if err != nil {
			return err
		}
		for i := range stored {
			r := &stored[i]
			decoded, err := s.e.Engine.Kinds().Decode(backuppolicy.Kind, r.Spec)
			if err != nil {
				return err
			}
			p := decoded.(*resourcev1.BackupPolicy)
			if !backuppolicy.Drills(p) {
				continue
			}
			rev, err := tx.GetRevision(ctx, r.ID, r.Revision)
			if err != nil {
				return err
			}
			v, err := tx.GetResource(ctx, "volume", r.Scope, p.GetVolume())
			if err != nil || v.Spec == nil {
				continue
			}
			placed, err := tx.Placement(ctx, v.ID, v.Revision)
			if err != nil {
				return err
			}
			for _, server := range placed {
				// A database restore checks don't cover yet, such as MongoDB, can't pass one,
				// so it's never late.
				newest, err := tx.ListBackups(ctx, store.BackupFilter{PolicyID: r.ID, ServerID: server, Limit: 1})
				if err != nil {
					return err
				}
				if len(newest) > 0 && newest[0].Database != "" && newest[0].Database != "PostgreSQL" && newest[0].Database != "MySQL" {
					continue
				}
				drills, err := tx.ListDrills(ctx, store.DrillFilter{PolicyID: r.ID, ServerID: server})
				if err != nil {
					return err
				}
				since := rev.CreatedAt
				for k := range drills {
					if drills[k].Result == store.DrillPassed {
						since = max2(since, drills[k].StartedAt)
						break
					}
				}
				f := finding{thing: "drill-late:" + r.ID + ":" + server, serverID: server, subjectID: v.ID, subjectName: v.Name, path: "/backups", verdict: fine}
				if late := since.Add(2 * backuppolicy.DrillPeriod(p)); now.After(late) {
					f.verdict, f.since = holds, late
					f.title = "No restore check of " + v.Name + " has passed lately"
					f.detail = r.Name + " checks a restore, and none of its checks has passed in two of its periods, so nothing shows its backups restore. Backups says why each wasn't checked."
				}
				out = append(out, f)
			}
		}
		return nil
	})
	return out, err
}

// lateName is what a late schedule's backups are of, as the panel and the mail name
// them: its volume, by what that belongs to (#1206 audit's re-check, N1). A schedule
// of an app's database alone, or of a website's folder, goes by its own name.
func lateName(tree scope.Tree, environment, policy string, spec *resourcev1.BackupPolicy) string {
	if spec.GetVolume() == "" {
		return policy
	}
	return scope.Owned(tree.Owner(environment), spec.GetVolume())
}

// max2 is the later of two times.
func max2(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

func (s *signals) backupsLate(ctx context.Context) ([]finding, error) {
	var out []finding
	err := s.e.DB.View(ctx, func(tx *store.Tx) error {
		policies, err := tx.ListKind(ctx, string(backuppolicy.Kind))
		if err != nil {
			return err
		}
		tree, err := scope.Load(ctx, tx)
		if err != nil {
			return err
		}
		for i := range policies {
			p := &policies[i]
			decoded, err := s.e.Keeper.Decode(ctx, tx, store.InRevision(p.ID, p.Kind, p.Revision), p.Spec)
			if err != nil {
				return err
			}
			spec := decoded.(*resourcev1.BackupPolicy)
			rev, err := tx.GetRevision(ctx, p.ID, p.Revision)
			if err != nil {
				return err
			}
			since := rev.CreatedAt
			list, err := tx.ListBackups(ctx, store.BackupFilter{PolicyID: p.ID, Limit: 1})
			if err != nil {
				return err
			}
			name := lateName(tree, p.Scope, p.Name, spec)
			f := finding{thing: "bpl:" + p.ID, subjectID: p.ID, subjectName: name, path: "/backups", verdict: fine}
			if len(list) > 0 {
				f.serverID = list[0].ServerID
				if list[0].State == store.BackupRunning {
					out = append(out, f) // it started
					continue
				}
				if list[0].StartedAt.After(since) {
					since = list[0].StartedAt
				}
			}
			due := backuppolicy.Next(spec, since)
			if s.now.After(due) {
				f.verdict, f.since = holds, due
				f.title = fmt.Sprintf("The backup of %s is late", name)
				// When it was due is the alert's since, which each reader sees in their own zone.
				f.detail = "It hasn't started since it was due. Its server may be away, or a run stuck. Backups says more."
			}
			out = append(out, f)
		}
		return nil
	})
	return out, err
}

func (s *signals) changesFailed(ctx context.Context, r rule) ([]finding, error) {
	var out []finding
	err := s.e.DB.View(ctx, func(tx *store.Tx) error {
		after := s.e.started
		if b, err := tx.GetSetting(ctx, settingChangesTold); err == nil {
			if ms, err := strconv.ParseInt(string(b), 10, 64); err == nil {
				after = time.UnixMilli(ms)
			}
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if floor := s.now.Add(-changesBack); after.Before(floor) {
			after = floor
		}
		events, err := tx.EventsSince(ctx, "change.failed", after, 100)
		if err != nil {
			return err
		}
		for i := range events {
			ev := &events[i]
			s.lastChange = ev.At
			thing := "chg:" + ev.Subject
			told, err := tx.AlertTold(ctx, r.id, thing)
			if err != nil {
				return err
			}
			if told {
				continue
			}
			out = append(out, finding{
				thing: thing, verdict: holds, since: ev.At, subjectID: ev.Subject, subjectName: ev.Detail, path: "/changes/" + ev.Subject,
				facts:  Facts{SubjectSummary: FailureSummary(ctx, tx, ev.Subject, ev.Detail)},
				title:  "A change failed: " + ev.Detail,
				detail: "What ran before goes on running, as Dockwell rolls a failed change back. Activity says what failed: fix it, and plan it again.",
			})
		}
		return nil
	})
	return out, err
}

// sentence ends a message without its own full stop, so another can follow.
func sentence(s string) string {
	if s == "" {
		return "It didn't say why"
	}
	for s != "" && (s[len(s)-1] == '.' || s[len(s)-1] == ' ') {
		s = s[:len(s)-1]
	}
	return s
}

// AppUpdate is an app with an update that counts: newer than what it runs, not
// skipped and not snoozed (ADR 0079).
type AppUpdate struct {
	ServiceID, Name, ServerID string
	// From and To are the versions it runs and would run, such as 16.3 and 16.4.
	From, To string
	// Major says the step moves the version's first number.
	Major bool
	// Build says the same tag points at a newer image.
	Build bool
	// Kind is the step as a message says it, such as "a patch" or "a major
	// update".
	Kind string
}

// UpdatesThing starts the thing of every alert of an app's update.
const UpdatesThing = "update:"

// updates says of each app with an update that counts that its rule holds, for
// a major alone where the rule says so. An app that has none, or no longer
// does, as one updated, skipped or snoozed, isn't there, so its alert resolves.
// While they can't be read, what's open stays open.
func (s *signals) updates(ctx context.Context, r rule) []finding {
	if s.e.Updates == nil {
		return nil
	}
	found, err := s.e.Updates(ctx)
	if err != nil {
		return []finding{{thing: UpdatesThing, prefix: true, verdict: unknown}}
	}
	var out []finding
	for _, u := range found {
		if r.spec.GetThreshold() == alert.MajorsOnly && !u.Major {
			continue
		}
		variant := "update"
		if u.Major {
			variant = "major"
		}
		f := finding{
			thing: UpdatesThing + u.ServiceID, verdict: holds, serverID: u.ServerID, subjectID: u.ServiceID, subjectName: u.Name,
			path: "/apps/" + u.ServiceID, facts: Facts{Variant: variant, Where: u.To},
			title:  fmt.Sprintf("%s can move to %s", u.Name, u.To),
			detail: fmt.Sprintf("%s runs %s, and %s is out, %s. Review it on the app's page, then update it, or skip that version.", u.Name, u.From, u.To, u.Kind),
		}
		if u.Build {
			f.title = fmt.Sprintf("%s has a newer build of %s", u.Name, u.To)
			f.detail = "Review this build on the app's page, where you can update or skip it."
		}
		out = append(out, f)
	}
	return out
}

// ReplicaReading is the condition of a standby for one alert evaluation.
type ReplicaReading struct {
	DatabaseID   string
	ServerID     string
	ReplicaID    string
	Database     string
	State        string
	LagSeconds   *int64
	LagBytes     *int64
	BacklogBytes int64
	RetainedWAL  *int64
	SafeWAL      *int64
	WalStatus    string
	Primary      string
	Replica      string
	WalLimitMiB  *uint32
}

func (s *signals) databaseReplicas(ctx context.Context, r rule) ([]finding, error) {
	if s.e.Replicas == nil {
		return nil, nil
	}
	if !s.replicasRead {
		s.replicasRead = true
		s.replicas, s.replicasErr = s.e.Replicas(ctx)
	}
	var out []finding
	for i := range s.replicas {
		row := &s.replicas[i]
		f := finding{
			thing: "database-replica:" + row.ReplicaID, serverID: row.ServerID, subjectID: row.DatabaseID,
			subjectName: row.Database, path: "/databases/" + row.DatabaseID, verdict: fine,
		}
		switch {
		case row.State == "retired":
			// A completed fence resolves the alert.
		case row.State == "fence_revoked" || row.State == "fence_removed":
			f.ended = replicaFenceRetired
			f.facts.Server = row.Replica
		case row.State == "fence_pending":
			f.verdict = holds
			f.facts.Server = row.Replica
			f.title = "Old primary on " + row.Replica + " not fenced yet"
			f.detail = "The old primary may still accept writes. Reconnect its agent and check that Docker can stop the old database."
		case row.WalStatus == "lost" || slotWALHigh(row):
			f.verdict = holds
			f.facts.Variant = "slot_wal"
			if row.WalStatus == "lost" {
				f.title = row.Replica + "'s PostgreSQL slot lost required WAL"
				f.detail = fmt.Sprintf("The standby needs a new base backup after exceeding the retention limit on %s's WAL disk. Remove the replica and seed it again.", row.Primary)
			} else {
				f.title = fmt.Sprintf("%s's WAL disk is holding %d MiB for the replica on %s", row.Primary, *row.RetainedWAL/(1<<20), row.Replica)
				f.detail = "The slot can lose required WAL at a checkpoint. Remove the replica to release the retained WAL."
			}
		case row.LagBytes != nil && row.BacklogBytes > 0 && *row.LagBytes >= row.BacklogBytes*3/4:
			f.verdict = holds
			f.title = row.Database + "'s replica is nearing its backlog limit"
			f.detail = "If the replica disconnects, it may need a full sync. Check the replica's load and private network."
		case row.State == "stopped" || row.State == "broken" || row.State == "target_fenced":
			f.verdict = holds
			f.title = row.Database + "'s standby stopped streaming"
			f.detail = "Reads can fail or return old data. Open the database to check its replica and private network."
		case row.State == "unknown" || row.State == "catching_up" || row.LagSeconds == nil:
			f.verdict = unknown
		case *row.LagSeconds > int64(r.spec.GetThreshold()):
			f.verdict = holds
			f.title = row.Database + "'s standby is behind"
			f.detail = fmt.Sprintf("Replay lags by %d s. Check the replica's disk, load and private network.", *row.LagSeconds)
		}
		out = append(out, f)
	}
	return out, s.replicasErr
}

func slotWALHigh(row *ReplicaReading) bool {
	if row.RetainedWAL == nil || row.WalLimitMiB == nil {
		return false
	}
	limit := int64(*row.WalLimitMiB) << 20
	if limit == 0 {
		return *row.RetainedWAL > 0
	}
	return *row.RetainedWAL >= limit*3/4 || row.SafeWAL != nil && *row.SafeWAL <= limit/4
}

// Unreached is an app on one server whose link to a database on another fails its
// check, as the app's server's agent last said, with why, since when (ADR 0134).
type Unreached struct {
	// Link is the link's key, and App its app, by name and service ID.
	Link, App, AppID string
	// Server is the app's server, by ID and name, and Database the database, with
	// its server's name.
	Server, ServerName       string
	Database, DatabaseServer string
	// Problem says why, in words that follow the database's name, and Since when.
	Problem string
	Since   time.Time
	// OK says the check passed, which resolves the alert.
	OK bool
	// Fleet says the app is on a fleet route, whose ingress passes over a
	// replica that can't reach its database (ADR 0134).
	Fleet bool
}

func (s *signals) unreached() []finding {
	if s.e.Unreached == nil {
		return nil
	}
	var out []finding
	rows := s.e.Unreached()
	for i := range rows {
		u := &rows[i]
		f := finding{
			thing: "link:" + u.Link + ":" + u.Server, serverID: u.Server, subjectID: u.AppID, subjectName: u.App, verdict: fine,
			path:  "/apps/" + u.AppID,
			since: u.Since,
		}
		if !u.OK {
			f.verdict = holds
			f.title = fmt.Sprintf("%s on %s can't reach its database", u.App, u.ServerName)
			f.detail = fmt.Sprintf("%s on %s: %s.", u.Database, u.DatabaseServer, u.Problem)
			if u.Fleet {
				f.detail += fmt.Sprintf(" Fleet ingress sends %s's requests to its replicas that reach %s where an ingress can reach one of them, and still sends them here where it can't.", u.App, u.Database)
			}
			f.facts.Server = u.ServerName
			f.facts.Where = u.Database
			if u.DatabaseServer != "" {
				f.facts.Where += " · " + u.DatabaseServer
			}
		}
		out = append(out, f)
	}
	return out
}

func (s *signals) isDefaultRule(name string) bool {
	for _, d := range alert.Defaults() {
		if d.Name == name {
			return true
		}
	}
	return false
}

// loadPreviewEnvs returns the IDs of all live preview environments so default
// alert rules skip them (ADR 0139, section 2).
func (s *signals) loadPreviewEnvs(ctx context.Context) map[string]bool {
	if s.previewsRead {
		return s.previewEnvs
	}
	s.previewsRead = true
	s.previewEnvs = map[string]bool{}
	if s.e.DB == nil {
		return s.previewEnvs
	}
	_ = s.e.DB.View(ctx, func(tx *store.Tx) error {
		envs, err := tx.ListKind(ctx, string(scope.EnvironmentKind))
		if err != nil {
			return err
		}
		for i := range envs {
			if envs[i].Spec == nil {
				continue
			}
			var env resourcev1.Environment
			if proto.Unmarshal(envs[i].Spec, &env) == nil && env.GetPreview() != nil {
				s.previewEnvs[envs[i].ID] = true
			}
		}
		return nil
	})
	return s.previewEnvs
}

// cloudNeedsReview finds each server create whose answer was lost and each
// server left behind by a cleanup that couldn't finish, and each deletion a
// resolution named that DigitalOcean hasn't confirmed (ADR 0146). Each holds
// since a time the store keeps, the create's attempt or when the delete
// failed, so a restart neither resets nor skips the rule's hour.
func (s *signals) cloudNeedsReview(ctx context.Context) ([]finding, error) {
	var assets []store.CloudAsset
	if err := s.e.DB.View(ctx, func(tx *store.Tx) (err error) {
		assets, err = tx.CloudAssets(ctx, "cloud.server")
		if err != nil {
			return err
		}
		entries, err := tx.CloudAssets(ctx, "fleet.entry")
		for i := range entries {
			a := entries[i]
			if a.Provider == "digitalocean" {
				assets = append(assets, a)
			}
		}
		return err
	}); err != nil {
		return nil, err
	}
	var out []finding
	for i := range assets {
		a := &assets[i]
		at := "Hetzner"
		switch a.Provider {
		case "digitalocean":
			at = "DigitalOcean"
		case "vultr":
			at = "Vultr"
		}
		if a.Kind == "fleet.entry" && !store.HistoricalEntry(a.State) {
			if a.InterruptedCutover() {
				out = append(out, finding{
					thing: "cloud:" + a.ResourceID, verdict: holds, since: a.FailedAt, immediate: true,
					title: a.Name + "'s reserved IP cutover needs review", detail: "Dockwell stopped while switching DNS. Check the reserved IP in Traffic path.",
					subjectID: a.ResourceID, subjectName: a.Name, path: "/domains",
				})
				continue
			}
			since := a.FailedAt
			if a.State == "unsure" {
				since = a.AttemptedAt
			} else if a.State != "cleanup" && a.State != "deleting" && a.State != "confirming" {
				continue
			}
			if since.IsZero() {
				continue
			}
			out = append(out, finding{thing: "cloud:" + a.ResourceID, verdict: holds, since: since, title: a.Name + "'s reserved IP needs review at DigitalOcean", detail: "Review it on the Servers page. An unassigned reserved IP can still be billed.", subjectID: a.ResourceID, subjectName: a.Name, path: "/servers"})
			continue
		}
		switch a.State {
		case "unsure":
			out = append(out, finding{
				thing: "cloud:" + a.ResourceID, verdict: holds, since: a.AttemptedAt,
				title:     at + " didn't say whether it created " + a.Name,
				detail:    "Review it on the Servers page. A server it made is billed until it's deleted.",
				subjectID: a.ResourceID, subjectName: a.Name, path: "/servers",
			})
		case "cleanup":
			out = append(out, finding{
				thing: "cloud:" + a.ResourceID, verdict: holds, since: a.FailedAt,
				title:     a.Name + " is still at " + at,
				detail:    "Review its deletion on the Servers page. It's billed until it's deleted.",
				subjectID: a.ResourceID, subjectName: a.Name, path: "/servers",
			})
		case "retired":
			// Retired by an admin's plan, which said what may still be billed:
			// a week's word of it, from when it was retired (ADR 0146).
			if a.ExpiresAt.IsZero() || time.Since(a.ExpiresAt) > 7*24*time.Hour {
				continue
			}
			out = append(out, finding{
				thing: "cloud:" + a.ResourceID, verdict: holds, since: a.ExpiresAt,
				title:     a.Name + " was retired at " + at,
				detail:    "It may still exist there and be billed. Delete it at " + at + " if you don't want it.",
				subjectID: a.ResourceID, subjectName: a.Name, path: "/servers",
			})
		case "deleting":
			// Held from when a delete failed; until one does, the resolution is
			// still running.
			if a.FailedAt.IsZero() {
				continue
			}
			out = append(out, finding{
				thing: "cloud:" + a.ResourceID, verdict: holds, since: a.FailedAt,
				title:     at + " didn't confirm deleting " + a.Name + "'s servers",
				detail:    "They may still be billed. Let the token delete servers, or delete them at " + at + ".",
				subjectID: a.ResourceID, subjectName: a.Name, path: "/servers",
			})
		}
	}
	return out, nil
}
