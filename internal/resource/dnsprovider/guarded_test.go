// SPDX-License-Identifier: AGPL-3.0-only

package dnsprovider_test

import (
	"fmt"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/resource/resourcepb"
)

func TestGuardedCredentialFieldsAndRedaction(t *testing.T) {
	const secret = "sentinel-never-on-any-surface"
	p := &resourcev1.DnsProvider{Provider: "rfc2136", Zones: []string{"example.org"}, Rfc2136: &resourcev1.DnsProviderRfc2136{KeyName: "dockwell", Server: "dns.example.org:53", Algorithm: "hmac-sha256"}}
	var seed func(protoreflect.Message)
	seed = func(m protoreflect.Message) {
		fs := m.Descriptor().Fields()
		for i := range fs.Len() {
			f := fs.Get(i)
			if resource.IsSensitive(f) {
				m.Set(f, protoreflect.ValueOfString(secret))
			} else if f.Message() != nil && !f.IsList() && !f.IsMap() {
				seed(m.Mutable(f).Message())
			}
		}
	}
	seed(p.ProtoReflect())
	if p.GetRoute53().GetSecretAccessKey() != secret || p.GetRfc2136().GetSecret() != secret || !resource.Sealed(dnsprovider.Type{}) {
		t.Fatal("a nested secret isn't marked sensitive")
	}
	public := proto.CloneOf(p)
	dnsprovider.ClearCredentials(public)
	for _, view := range []any{public, resource.DiffRotating(nil, p), resourcepb.Changes(resource.DiffRotating(nil, p)), resourcepb.Changes(resource.DiffRotating(p, nil))} {
		if strings.Contains(fmt.Sprint(view), secret) {
			t.Fatalf("credential reached %T", view)
		}
	}
	p.ApiToken, p.TunnelApiToken = "", ""
	fingerprint := dnsprovider.CredentialFingerprint(p)
	assertChanged := func(next *resourcev1.DnsProvider, field string) {
		t.Helper()
		if dnsprovider.CredentialFingerprint(next) == fingerprint {
			t.Errorf("fingerprint missed %s", field)
		}
		if field != "secret" {
			dnsprovider.ClearCredentials(next)
			if _, err := (dnsprovider.Type{}).Keep(p, next); err == nil {
				t.Errorf("reused key after %s changed", field)
			}
		}
	}
	fields := p.Rfc2136.ProtoReflect().Descriptor().Fields()
	for i := range fields.Len() {
		f := fields.Get(i)
		next := proto.CloneOf(p)
		m := next.Rfc2136.ProtoReflect()
		switch f.Kind() {
		case protoreflect.StringKind:
			m.Set(f, protoreflect.ValueOfString("other"))
		case protoreflect.BoolKind:
			m.Set(f, protoreflect.ValueOfBool(true))
		default:
			t.Fatalf("uncovered credential field %s", f.Name())
		}
		assertChanged(next, string(f.Name()))
	}
	next := proto.CloneOf(p)
	next.Zones = []string{"example.com"}
	assertChanged(next, "zones")
	next = proto.CloneOf(p)
	next.EveryProject = true
	dnsprovider.ClearCredentials(next)
	if _, err := (dnsprovider.Type{}).Keep(p, next); err != nil || next.GetRfc2136().GetSecret() != secret {
		t.Fatal("unchanged credential was not kept", err)
	}
}

// TestRESTCredentialsServedWithoutSecrets walks deSEC's and DigitalOcean's
// specs as RFC 2136's: the token is sealed, reaches no surface a reader sees,
// and is kept on an edit only for the same zones.
func TestRESTCredentialsServedWithoutSecrets(t *testing.T) {
	const secret = "sentinel-rest-token-never-served"
	for _, kind := range []string{dnsprovider.DeSEC, dnsprovider.DigitalOcean} {
		p := &resourcev1.DnsProvider{Provider: kind, Zones: []string{"example.org"}, ApiToken: secret}
		if err := (dnsprovider.Type{}).Validate(p); err != nil {
			t.Fatal(kind, err)
		}
		if err := (dnsprovider.Type{}).CheckNew(p); err != nil {
			t.Fatal(kind, err)
		}
		public := proto.CloneOf(p)
		dnsprovider.ClearCredentials(public)
		for _, view := range []any{public, resource.DiffRotating(nil, p), resourcepb.Changes(resource.DiffRotating(nil, p)), resourcepb.Changes(resource.DiffRotating(p, nil))} {
			if strings.Contains(fmt.Sprint(view), secret) {
				t.Fatalf("%s: token reached %T", kind, view)
			}
		}
		same := proto.CloneOf(public)
		same.EveryProject = true
		if _, err := (dnsprovider.Type{}).Keep(p, same); err != nil || same.GetApiToken() != secret {
			t.Fatalf("%s: unchanged credential not kept: %v", kind, err)
		}
		wider := proto.CloneOf(public)
		wider.Zones = []string{"example.com", "example.org"}
		if _, err := (dnsprovider.Type{}).Keep(p, wider); err == nil {
			t.Fatalf("%s: a token stayed behind for other zones", kind)
		}
		rotated := proto.CloneOf(p)
		rotated.ApiToken = "other"
		if dnsprovider.CredentialFingerprint(rotated) == dnsprovider.CredentialFingerprint(p) {
			t.Fatalf("%s: the fingerprint missed the token", kind)
		}
		if !dnsprovider.IsGuarded(kind) {
			t.Fatalf("%s isn't guarded", kind)
		}
	}
}

func TestRoute53CredentialBinding(t *testing.T) {
	typ := dnsprovider.Type{}
	p := &resourcev1.DnsProvider{Provider: dnsprovider.Route53, Zones: []string{"example.org"}, Route53: &resourcev1.DnsProviderRoute53{AccessKeyId: "KEY", SecretAccessKey: "sentinel", HostedZoneIds: []string{"ZABC"}}}
	if err := typ.Validate(p); err != nil {
		t.Fatal(err)
	}
	if err := typ.CheckNew(p); err != nil {
		t.Fatal(err)
	}
	public := proto.CloneOf(p)
	dnsprovider.ClearCredentials(public)
	if public.Route53.SecretAccessKey != "" || typ.CheckNew(public) == nil {
		t.Fatal("secret exposed or optional on creation")
	}
	fp := dnsprovider.CredentialFingerprint(p)
	for field, mutate := range map[string]func(*resourcev1.DnsProvider){
		"access_key_id":     func(s *resourcev1.DnsProvider) { s.Route53.AccessKeyId = "OTHER" },
		"secret_access_key": func(s *resourcev1.DnsProvider) { s.Route53.SecretAccessKey = "rotated" },
		"hosted_zone_ids":   func(s *resourcev1.DnsProvider) { s.Route53.HostedZoneIds = []string{"ZOTHER"} },
		"zones":             func(s *resourcev1.DnsProvider) { s.Zones = []string{"example.com"} },
	} {
		next := proto.CloneOf(p)
		mutate(next)
		if dnsprovider.CredentialFingerprint(next) == fp {
			t.Fatal("fingerprint missed", field)
		}
		if field != "secret_access_key" {
			dnsprovider.ClearCredentials(next)
			if _, err := typ.Keep(p, next); err == nil {
				t.Fatal("secret reused after changing", field)
			}
		}
	}
	for _, omit := range []bool{false, true} {
		next := proto.CloneOf(public)
		next.EveryProject = true
		if omit {
			next.Route53 = nil
		}
		if _, err := typ.Keep(p, next); err != nil || !proto.Equal(p.Route53, next.Route53) {
			t.Fatal("unchanged key not kept", err)
		}
	}
	for _, id := range []string{"*", "Z*", "Z/other", "ZABC\n"} {
		next := proto.CloneOf(p)
		next.Route53.HostedZoneIds = []string{id}
		if typ.Validate(next) == nil {
			t.Fatal("invalid hosted zone ID accepted", id)
		}
	}
}

func TestRoute53SortsZonesWithTheirIDs(t *testing.T) {
	p := &resourcev1.DnsProvider{Provider: dnsprovider.Route53, Zones: []string{"b.example.org", "a.example.org"}, Route53: &resourcev1.DnsProviderRoute53{AccessKeyId: "KEY", HostedZoneIds: []string{"Z1", "Z2"}}}
	if err := (dnsprovider.Type{}).Validate(p); err != nil || p.Zones[0] != "a.example.org" || p.Route53.HostedZoneIds[0] != "Z2" {
		t.Fatal(p, err)
	}
}
