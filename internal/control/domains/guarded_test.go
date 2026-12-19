// SPDX-License-Identifier: AGPL-3.0-only

package domains

import (
	"slices"
	"testing"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/rfc2136test"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestResumeDNSReportsOnlyUnreadableZones(t *testing.T) {
	primary, err := rfc2136test.Start("127.0.0.1:0", "example.org")
	if err != nil {
		t.Fatal(err)
	}
	defer primary.Close()
	ctx := t.Context()
	db, _ := storetest.Open(t, store.SQLite)
	h := &Handler{db: db, DNS: dnsproviders.New(db, nil)}
	saved := dnsproviders.Saved{Name: "primary", ID: "dnp_test", Spec: &resourcev1.DnsProvider{
		Provider: "rfc2136", Zones: []string{"offline.example.net", "example.org"},
		Rfc2136: &resourcev1.DnsProviderRfc2136{Server: primary.Addr, KeyName: "dockwell", Secret: rfc2136test.Secret},
	}}
	if err := db.Update(ctx, func(tx *store.Tx) error {
		if err := tx.PutSetting(ctx, "dns_guarded_held", []byte("1")); err != nil {
			return err
		}
		return tx.PutCloudflareRecord(ctx, store.CloudflareRecord{ID: "receipt", Provider: saved.Name, ProviderKind: "rfc2136", Zone: "example.org", ZoneID: "rfc2136:dnp_test:example.org", Name: "app.example.org", Type: "A", Content: "192.0.2.42", CreatedAt: time.Now()})
	}); err != nil {
		t.Fatal(err)
	}
	res, err := h.resumeAfterRestore(ctx, []dnsproviders.Saved{saved}, store.Event{ID: "evt_resume", At: time.Now(), Action: dnsproviders.ActionResume})
	if err != nil {
		t.Fatal(err)
	}
	if held, err := h.DNS.Held(ctx); err != nil || held {
		t.Fatalf("still held: %v %v", held, err)
	}
	got := res.Msg.GetUnreadableZones()
	if !slices.Equal(got, []string{"offline.example.net"}) {
		t.Fatalf("unreadable zones: %v", got)
	}
}
