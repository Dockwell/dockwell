// SPDX-License-Identifier: AGPL-3.0-only

package publish

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/route53test"
	"github.com/dockwell/dockwell/internal/control/dnswork"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestRoute53PublishOneOfTenZones(t *testing.T) {
	ctx := t.Context()
	db, _ := storetest.Open(t, store.SQLite)
	p := &Publisher{DB: db, Providers: dnsproviders.New(db, nil)}
	a := route53test.New("shop.example.org")
	key := &resourcev1.DnsProviderRoute53{AccessKeyId: "KEY", SecretAccessKey: "fake", HostedZoneIds: []string{route53test.ZoneID}}
	spec := &resourcev1.DnsProvider{Provider: dnsprovider.Route53, Zones: []string{"shop.example.org"}, Route53: key}
	for i := range 9 {
		name, id := fmt.Sprintf("z%d.example.org", i), fmt.Sprintf("Z%d", i)
		if i == 0 {
			name = "example.org"
		}
		a.AddZone(id, name, false)
		key.HostedZoneIds = append(key.HostedZoneIds, id)
		spec.Zones = append(spec.Zones, name)
	}
	if err := (dnsprovider.Type{}).Validate(spec); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(a)
	defer server.Close()
	p.Providers.Endpoints = map[string]dnsproviders.Endpoint{dnsprovider.Route53: {Base: server.URL, Client: server.Client()}}
	saved := dnsproviders.Saved{Name: "aws", ID: "dnp_test", Spec: spec}
	row := store.CloudflareRecord{Provider: saved.Name, ProviderKind: spec.Provider, ZoneID: route53test.ZoneID, Zone: "shop.example.org", Name: "www.shop.example.org", Type: "A", Content: "192.0.2.1", TTL: 60, Fleet: true, RouteID: "rte_test", ServerID: "srv_test", CreatedAt: time.Now()}
	row.ID = dnsproviders.Receipt(row).Key()
	target, err := p.guardedTarget(ctx, saved, row.Name)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.journal(target).Run(ctx, []dnswork.Intent{{Row: row, Goal: dnswork.Publish}}); err != nil {
		t.Fatal(err)
	}
	a.Mu.Lock()
	before := len(a.Requests)
	a.Mu.Unlock()
	if _, err := p.guardedTarget(ctx, saved, row.Name); err != nil {
		t.Fatal(err)
	}
	a.Mu.Lock()
	defer a.Mu.Unlock()
	if before != len(a.Requests) || before != 6 {
		t.Errorf("publish took %d, second open took %d: %v", before, len(a.Requests)-before, a.Requests)
	}
	var sts, zones int
	for _, req := range a.Requests {
		if req == "POST /" {
			sts++
		}
		if strings.HasPrefix(req, "GET /2013-04-01/hostedzone/") && !strings.Contains(req, "/rrset") {
			zones++
		}
	}
	if sts != 1 || zones != 1 {
		t.Errorf("got %d STS calls and %d GetHostedZone calls", sts, zones)
	}
	// The six gated requests include reading and cleaning the journal marker.
	if a.Batches != 2 {
		t.Fatal("publish or marker cleanup missing", a.Requests)
	}
}
