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
	if p.GetRfc2136().GetSecret() != secret || !resource.Sealed(dnsprovider.Type{}) {
		t.Fatal("TSIG secret isn't marked sensitive")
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
