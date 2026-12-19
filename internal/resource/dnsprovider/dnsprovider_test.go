// SPDX-License-Identifier: AGPL-3.0-only

package dnsprovider

import (
	"slices"
	"strings"
	"testing"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/resource"
)

// A provider's zones are written as DNS names them, and what can't be a zone a
// certificate is had for is refused, saying what to write.
func TestAProvidersZones(t *testing.T) {
	p := &resourcev1.DnsProvider{Provider: Cloudflare, Zones: []string{"Example.ORG.", " example.com"}, ApiToken: "t"}
	if err := (Type{}).Validate(p); err != nil || !slices.Equal(p.GetZones(), []string{"example.com", "example.org"}) {
		t.Errorf("zones = %q, %v", p.GetZones(), err)
	}
	for _, c := range []struct {
		p    *resourcev1.DnsProvider
		says string
	}{
		{&resourcev1.DnsProvider{Zones: []string{"example.com"}}, "cloudflare"},
		{&resourcev1.DnsProvider{Provider: "unknown", Zones: []string{"example.com"}}, "route53 for an AWS key"},
		{&resourcev1.DnsProvider{Provider: Route53, Zones: []string{"example.com"}, ApiToken: "t"}, "takes an IAM user's access key alone"},
		{&resourcev1.DnsProvider{Provider: DeSEC, Zones: []string{"example.com"}, UseCloudProject: true}, "takes an API token alone"},
		{&resourcev1.DnsProvider{Provider: DigitalOcean, Zones: []string{"example.com"}, Rfc2136: &resourcev1.DnsProviderRfc2136{}}, "takes an API token alone"},
		{&resourcev1.DnsProvider{Provider: DeSEC, Zones: []string{"example.com"}, TunnelApiToken: "t"}, "only available on Cloudflare"},
		{&resourcev1.DnsProvider{Provider: Hetzner, Zones: []string{"example.com"}, TunnelApiToken: "t"}, "only available on Cloudflare"},
		{&resourcev1.DnsProvider{Provider: Hetzner, Zones: []string{"example.com"}, StrictZones: []string{"example.com"}}, "only available on Cloudflare"},
		{&resourcev1.DnsProvider{Provider: Cloudflare, Zones: []string{"example.com"}, UseCloudProject: true}, "only Hetzner DNS"},
		{&resourcev1.DnsProvider{Provider: Hetzner, Zones: []string{"example.com"}, UseCloudProject: true, ApiToken: "t"}, "Leave out api_token"},
		{&resourcev1.DnsProvider{Provider: Cloudflare}, "needs the zones"},
		{&resourcev1.DnsProvider{Provider: Cloudflare, Zones: []string{"*.example.com"}}, "wildcard"},
		{&resourcev1.DnsProvider{Provider: Cloudflare, Zones: []string{"com"}}, "isn't a zone"},
		{&resourcev1.DnsProvider{Provider: Cloudflare, Zones: []string{"home.local"}}, "isn't a zone"},
		{&resourcev1.DnsProvider{Provider: Cloudflare, Zones: []string{"192.0.2.1"}}, "isn't a zone"},
		{&resourcev1.DnsProvider{Provider: Cloudflare, Zones: []string{"ex ample.com"}}, "isn't a zone"},
		{&resourcev1.DnsProvider{Provider: Cloudflare, Zones: []string{"example.com", "EXAMPLE.com"}}, "named twice"},
		{&resourcev1.DnsProvider{Provider: Cloudflare, Zones: []string{"example.com"}, ApiToken: "abc\ndef"}, "line break"},
		{&resourcev1.DnsProvider{Provider: Cloudflare, Zones: []string{"example.com"}, ApiToken: "0123456789abcdef0123456789abcdef01234"}, "Global API Key"},
		{&resourcev1.DnsProvider{Provider: Cloudflare, Zones: []string{"example.com"}, Projects: []string{"shop"}}, "project's ID"},
	} {
		if err := (Type{}).Validate(c.p); err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("Validate(%v) = %v, want %q", c.p, err, c.says)
		}
	}
	var many []string
	for i := range 51 {
		many = append(many, "z"+strings.Repeat("a", i+1)+".com")
	}
	if err := (Type{}).Validate(&resourcev1.DnsProvider{Provider: Cloudflare, Zones: many}); err == nil {
		t.Error("a provider with 51 zones was taken")
	}
	// Hetzner accepts both a standalone token and use_cloud_project without a token.
	hzToken := &resourcev1.DnsProvider{Provider: Hetzner, Zones: []string{"example.com"}, ApiToken: "hz-token"}
	if err := (Type{}).Validate(hzToken); err != nil {
		t.Errorf("valid hetzner provider refused: %v", err)
	}
	if err := (Type{}).CheckNew(hzToken); err != nil {
		t.Errorf("valid new hetzner provider refused: %v", err)
	}
	hzCloud := &resourcev1.DnsProvider{Provider: Hetzner, Zones: []string{"example.com"}, UseCloudProject: true}
	if err := (Type{}).Validate(hzCloud); err != nil {
		t.Errorf("hetzner use_cloud_project refused: %v", err)
	}
	if err := (Type{}).CheckNew(hzCloud); err != nil {
		t.Errorf("new hetzner use_cloud_project refused: %v", err)
	}
}

// A new provider needs its token, and an update that leaves it out keeps it, unless
// it moves the provider to another provider's API.
func TestAProvidersTokenIsKept(t *testing.T) {
	if err := (Type{}).CheckNew(&resourcev1.DnsProvider{Provider: Cloudflare, Zones: []string{"example.com"}}); err == nil {
		t.Error("a new provider with no token was taken")
	}
	was := &resourcev1.DnsProvider{Provider: Cloudflare, Zones: []string{"example.com"}, ApiToken: "s3cret-dns-token"}
	is := &resourcev1.DnsProvider{Provider: Cloudflare, Zones: []string{"example.com", "example.org"}}
	kept, err := (Type{}).Keep(was, is)
	if err != nil || is.GetApiToken() != "s3cret-dns-token" || kept.Reason == "" || strings.Contains(kept.Words, "s3cret") {
		t.Errorf("Keep = %+v, %v, token %q", kept, err, is.GetApiToken())
	}
	moved := &resourcev1.DnsProvider{Provider: "route53", Zones: []string{"example.com"}}
	if _, err := (Type{}).Keep(was, moved); err == nil || moved.GetApiToken() != "" {
		t.Errorf("a move to another provider's API kept the token: %v", err)
	}
	// E8: Changing provider kind on an existing connection is refused even with a new token or use_cloud_project.
	movedWithToken := &resourcev1.DnsProvider{Provider: Hetzner, Zones: []string{"example.com"}, ApiToken: "fresh-hz-token"}
	if _, err := (Type{}).Keep(was, movedWithToken); err == nil {
		t.Error("changing provider kind with a fresh token was allowed")
	}
	movedWithCloud := &resourcev1.DnsProvider{Provider: Hetzner, Zones: []string{"example.com"}, UseCloudProject: true}
	if _, err := (Type{}).Keep(was, movedWithCloud); err == nil {
		t.Error("changing provider kind with use_cloud_project was allowed")
	}
	given := &resourcev1.DnsProvider{Provider: Cloudflare, Zones: []string{"example.com"}, ApiToken: "new-token"}
	if _, err := (Type{}).Keep(was, given); err != nil || given.GetApiToken() != "new-token" {
		t.Errorf("a new token was replaced: %q, %v", given.GetApiToken(), err)
	}
	// M3: Turning off use_cloud_project with an empty standalone token must be refused.
	cloudWas := &resourcev1.DnsProvider{Provider: Hetzner, Zones: []string{"example.com"}, UseCloudProject: true}
	emptyOff := &resourcev1.DnsProvider{Provider: Hetzner, Zones: []string{"example.com"}, UseCloudProject: false}
	if _, err := (Type{}).Keep(cloudWas, emptyOff); err == nil {
		t.Error("turning off use_cloud_project with no standalone token was allowed")
	}
	// Turning off use_cloud_project WITH a non-empty standalone token succeeds.
	tokenOff := &resourcev1.DnsProvider{Provider: Hetzner, Zones: []string{"example.com"}, UseCloudProject: false, ApiToken: "hz-standalone-tok"}
	if _, err := (Type{}).Keep(cloudWas, tokenOff); err != nil || tokenOff.GetApiToken() != "hz-standalone-tok" {
		t.Errorf("turning off use_cloud_project with standalone token = %v, token %q", err, tokenOff.GetApiToken())
	}
}

// A second token comes off only when an edit says so; with a token beside the
// clear, the edit is refused; and neither the clear nor records to put back are
// ever kept in the provider's revision (ADR 0104).
func TestASecondTokenIsCleared(t *testing.T) {
	was := &resourcev1.DnsProvider{Provider: Cloudflare, Zones: []string{"example.com"}, ApiToken: "dns-token", TunnelApiToken: "tunnel-token"}
	kept := &resourcev1.DnsProvider{Provider: Cloudflare, Zones: []string{"example.com"}}
	if _, err := (Type{}).Keep(was, kept); err != nil || kept.GetTunnelApiToken() != "tunnel-token" {
		t.Fatalf("leaving it out should keep it: %q, %v", kept.GetTunnelApiToken(), err)
	}
	cleared := &resourcev1.DnsProvider{Provider: Cloudflare, Zones: []string{"example.com"}, ClearTunnelApiToken: true}
	if _, err := (Type{}).Keep(was, cleared); err != nil || cleared.GetTunnelApiToken() != "" || cleared.GetApiToken() != "dns-token" || cleared.GetClearTunnelApiToken() {
		t.Fatalf("a clear: %+v, %v", cleared, err)
	}
	both := &resourcev1.DnsProvider{Provider: Cloudflare, Zones: []string{"example.com"}, TunnelApiToken: "another", ClearTunnelApiToken: true}
	if err := (Type{}).Validate(both); err == nil {
		t.Fatal("a token and a clear together were taken")
	}
	fresh := &resourcev1.DnsProvider{Provider: Cloudflare, Zones: []string{"example.com"}, ApiToken: "dns-token", ClearTunnelApiToken: true}
	(Type{}).DefaultNew(resource.Ref{}, fresh)
	if fresh.GetClearTunnelApiToken() {
		t.Fatal("a new provider kept the clear")
	}
	if err := (Type{}).Validate(&resourcev1.DnsProvider{Provider: Cloudflare, Zones: []string{"example.com"}, PutBack: []string{"rec-1"}}); err == nil {
		t.Fatal("a put back that names no kept record was taken")
	}
	if err := (Type{}).CheckNew(&resourcev1.DnsProvider{Provider: Cloudflare, Zones: []string{"example.com"}, ApiToken: "t", PutBack: []string{"pending:rec-1"}}); err == nil {
		t.Fatal("a new provider with records to put back was taken")
	}
	asked := &resourcev1.DnsProvider{Provider: Cloudflare, Zones: []string{"example.com"}, ApiToken: "t", PutBack: []string{"pending:rec-1"}}
	stored, ok := (Type{}).StripTransient(asked).(*resourcev1.DnsProvider)
	if !ok || len(stored.GetPutBack()) != 0 || len(asked.GetPutBack()) != 1 {
		t.Fatalf("the revision should keep no put back, and the change should: %v, %v", stored, asked)
	}
}

func TestCovers(t *testing.T) {
	for name, want := range map[string]bool{"example.com": true, "app.example.com": true, "a.b.example.com": true, "notexample.com": false, "example.org": false} {
		if got := Covers("example.com", name); got != want {
			t.Errorf("Covers(example.com, %s) = %v", name, got)
		}
	}
}

// A provider proves names for the projects it names, and none when it names none.
func TestAProviderServesTheProjectsItNames(t *testing.T) {
	if Serves(&resourcev1.DnsProvider{}, "prj_shop") {
		t.Error("a provider that names no project proves names for one")
	}
	if !Serves(&resourcev1.DnsProvider{Projects: []string{"prj_shop"}}, "prj_shop") || Serves(&resourcev1.DnsProvider{Projects: []string{"prj_shop"}}, "prj_blog") {
		t.Error("a provider proves names for projects it doesn't name, or not for one it does")
	}
}

// Undoing a change that only added projects takes those out of the provider as it is
// now and keeps the rest; one that changed anything else is undone whole, or not
// (#792's review, M2).
func TestUndoPartTakesOutOnlyTheProjectsAdded(t *testing.T) {
	t.Parallel()
	before := &resourcev1.DnsProvider{Provider: Cloudflare, Zones: []string{"example.com"}, ApiToken: "t", Projects: []string{"prj_a"}}
	after := &resourcev1.DnsProvider{Provider: Cloudflare, Zones: []string{"example.com"}, ApiToken: "t", Projects: []string{"prj_a", "prj_b"}}
	latest := &resourcev1.DnsProvider{Provider: Cloudflare, Zones: []string{"example.com"}, ApiToken: "t", Projects: []string{"prj_a", "prj_b", "prj_c"}}
	got, ok := Type{}.UndoPart(before, after, latest)
	if !ok || !slices.Equal(got.(*resourcev1.DnsProvider).GetProjects(), []string{"prj_a", "prj_c"}) || got.(*resourcev1.DnsProvider).GetApiToken() != "t" {
		t.Fatalf("got %v, %t", got, ok)
	}
	if !slices.Equal(latest.GetProjects(), []string{"prj_a", "prj_b", "prj_c"}) {
		t.Errorf("latest changed: %v", latest.GetProjects())
	}
	zones := &resourcev1.DnsProvider{Provider: Cloudflare, Zones: []string{"example.com", "example.org"}, ApiToken: "t", Projects: []string{"prj_a", "prj_b"}}
	if _, ok := (Type{}).UndoPart(before, zones, latest); ok {
		t.Error("a change that also moved the zones was undone in part")
	}
	removed := &resourcev1.DnsProvider{Provider: Cloudflare, Zones: []string{"example.com"}, ApiToken: "t", Projects: []string{"prj_b"}}
	if _, ok := (Type{}).UndoPart(before, removed, latest); ok {
		t.Error("a change that also took a project out was undone in part")
	}
}
