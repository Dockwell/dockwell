// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/gen/dockwell/v1/dockwellv1connect"
	"github.com/dockwell/dockwell/internal/alertoutcome"
	"github.com/dockwell/dockwell/internal/control/alerts"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
)

// A failed attempt that is still retrying is pending; once the channel takes
// it, the alert reads delivered. Its messages are an
// admin's, as every channel's are, so asking for one alert's widens nothing: a
// developer is refused, as for the whole list (#794).
func TestAnAlertStillRetryingDoesNotReadAsUndelivered(t *testing.T) {
	t.Parallel()
	var refuse atomic.Bool
	refuse.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if refuse.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	f, _, b := evalStand(t, srv.URL+"/hook")
	sites := dockwellv1connect.NewAlertServiceClient(b, b.origin, connect.WithProtoJSON())
	at := &clock{now: time.Now()}
	e := evaluatorOn(f, at)
	e.Fleet = evalFleet{func() []*dockwellv1.Server {
		s := connectedAt(at.Now(), 50)
		s[0].Stats.Disks[0].UsedBytes = 99
		return s
	}}
	firing := func() *dockwellv1.Alert {
		t.Helper()
		res, err := sites.ListAlerts(t.Context(), connect.NewRequest(&dockwellv1.ListAlertsRequest{FiringOnly: true}))
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range res.Msg.GetAlerts() {
			if a.GetSentTime() != nil {
				return a
			}
		}
		return nil
	}
	var a *dockwellv1.Alert
	mine := func() []*dockwellv1.AlertDelivery {
		t.Helper()
		res, err := sites.ListAlertDeliveries(t.Context(), connect.NewRequest(&dockwellv1.ListAlertDeliveriesRequest{AlertId: a.GetId()}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg.GetDeliveries()
	}
	for range 60 {
		tickOn(t, e)
		at.add(alerts.Every)
		if a = firing(); a != nil {
			if got := mine(); len(got) == 1 && got[0].GetOutcome().GetLastAttempt() != nil {
				break
			}
		}
	}
	if a == nil || a.GetUndelivered() {
		t.Fatalf("a retrying alert reads %v", a)
	}
	if got := mine(); len(got) != 1 || got[0].GetOk() || got[0].GetChannel() != "ops" || got[0].GetAlertId() != a.GetId() || got[0].GetSaid() == "" ||
		got[0].GetOutcome().GetCode() != alertoutcome.Pending || got[0].GetOutcome().GetRetryAt() == nil ||
		got[0].GetOutcome().GetAttempts() == 0 || got[0].GetOutcome().GetLastAttempt().GetCode() != alertoutcome.ReceiverRefused ||
		got[0].GetOutcome().GetLastAttempt().GetStatus() != 500 {
		t.Fatalf("the alert's messages: %v", got)
	}

	// The channel takes it on a later try.
	refuse.Store(false)
	for range 60 {
		at.add(alerts.Every)
		tickOn(t, e)
		if got := mine(); len(got) == 1 && got[0].GetOk() {
			break
		}
	}
	if got := firing(); got == nil || got.GetUndelivered() {
		t.Fatalf("once the channel took it, the alert reads %v", got)
	}
	if got := mine(); len(got) != 1 || !got[0].GetOk() || got[0].GetOutcome().GetCode() != alertoutcome.Sent {
		t.Errorf("once taken, the alert's messages: %v", got)
	}
	if _, err := sites.ListAlertDeliveries(t.Context(), connect.NewRequest(&dockwellv1.ListAlertDeliveriesRequest{AlertId: "alt_none"})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("an alert there isn't: %v", err)
	}

	// Below an admin, one alert's messages are refused as the whole list is.
	var project string
	if err := f.store.View(t.Context(), func(tx *store.Tx) error {
		list, err := tx.ListKind(t.Context(), string(scope.ProjectKind))
		if len(list) > 0 {
			project = list[0].ID
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// A token narrowed to a project, an admin's, reaches no install's messages either.
	secret, _ := narrowedToken(t, b, &dockwellv1.CreateTokenRequest{Projects: []string{project}})
	scripted := dockwellv1connect.NewAlertServiceClient(bearer{token: secret, rt: b.client.Transport}, b.origin, connect.WithProtoJSON())
	if _, err := scripted.ListAlertDeliveries(t.Context(), connect.NewRequest(&dockwellv1.ListAlertDeliveriesRequest{AlertId: a.GetId()})); err == nil {
		t.Error("a token narrowed to a project read one alert's messages")
	}
	aMember(t, f)(store.Grant{ProjectID: project, Role: store.RoleDeveloper})
	for name, req := range map[string]*dockwellv1.ListAlertDeliveriesRequest{"every": {}, "one alert's": {AlertId: a.GetId()}} {
		if _, err := sites.ListAlertDeliveries(t.Context(), connect.NewRequest(req)); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("a developer reads %s messages: %v", name, err)
		}
	}
}

func TestAnAlertThatResolvesBeforeItsQueuedMessageGoes(t *testing.T) {
	t.Parallel()
	h := newHook(t)
	f, _, b := evalStand(t, h.srv.URL+"/hook")
	client := dockwellv1connect.NewAlertServiceClient(b, b.origin, connect.WithProtoJSON())
	at := &clock{now: time.Now()}
	e := evaluatorOn(f, at)
	ctx := t.Context()
	const alertID = "alt_soon_resolved"
	now := at.Now()
	if err := f.store.Update(ctx, func(tx *store.Tx) error {
		org, err := tx.Organization(ctx)
		if err != nil {
			return err
		}
		ch, err := tx.GetResource(ctx, "alert.channel", org.ID, "ops")
		if err != nil {
			return err
		}
		rule, err := tx.GetResource(ctx, "alert.rule", org.ID, "disk-full")
		if err != nil {
			return err
		}
		if err := tx.OpenAlert(ctx, store.Alert{
			ID: alertID, RuleID: rule.ID, RuleName: rule.Name, Thing: "disk:hz-1:/",
			Title: "Disk full", OpenedAt: now.Add(-time.Minute), SentAt: &now,
		}); err != nil {
			return err
		}
		return tx.QueueSend(ctx, store.AlertSend{
			ID: "snd_soon_resolved", AlertID: alertID, RuleID: rule.ID, ChannelID: ch.ID,
			Status: "firing", QueuedAt: now, DueAt: now.Add(time.Hour),
		})
	}); err != nil {
		t.Fatal(err)
	}
	read := func() []*dockwellv1.AlertDelivery {
		t.Helper()
		res, err := client.ListAlertDeliveries(ctx, connect.NewRequest(&dockwellv1.ListAlertDeliveriesRequest{AlertId: alertID}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg.GetDeliveries()
	}
	if got := read(); len(got) != 1 || got[0].GetOutcome().GetCode() != alertoutcome.Pending || got[0].GetOutcome().GetLastAttempt() != nil || !got[0].GetOutcome().GetRetryAt().AsTime().Equal(now.Add(time.Hour).Truncate(time.Millisecond)) {
		t.Fatalf("queued deliveries = %v", got)
	}
	at.add(time.Second)
	if err := f.store.Update(ctx, func(tx *store.Tx) error {
		return tx.ResolveAlert(ctx, alertID, at.Now(), "", false)
	}); err != nil {
		t.Fatal(err)
	}
	tickOn(t, e)
	got := read()
	if len(got) != 2 || got[1].GetOutcome().GetCode() != alertoutcome.ResolvedBeforeSend ||
		got[1].GetSaid() != "it resolved before this went" {
		t.Errorf("deliveries after resolution = %v", got)
	}
}
