// SPDX-License-Identifier: AGPL-3.0-only

package connection

import (
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
)

func TestDrainRetarget(t *testing.T) {
	typ := Type{}
	for _, c := range []*r.ConnectionSpec{
		{Kind: r.LinkKind_LINK_KIND_LOKI, Loki: &r.ConnectionLoki{Url: "https://logs.example.com/push", Password: "secret-ingest"}},
		{Kind: r.LinkKind_LINK_KIND_OTLP, Otlp: &r.ConnectionOtlp{Url: "https://logs.example.com/v1/logs", Headers: []*r.DrainHeader{{Name: "Authorization", Value: "Bearer secret-ingest"}}}},
	} {
		if err := typ.Validate(c); err != nil {
			t.Fatal(err)
		}
		if !DrainHeldByApp(c, []string{"secret-ingest"}) {
			t.Fatal("shared secret missed")
		}
		moved := proto.CloneOf(c)
		if moved.Loki != nil {
			moved.Loki.Url += "/other"
			moved.Loki.Password = ""
		} else {
			moved.Otlp.Url += "/other"
			moved.Otlp.Headers[0].Value = ""
		}
		if _, err := typ.Keep(c, moved); err == nil {
			t.Fatal("kept a key on retarget")
		}
		c.Shared = true
		if typ.Validate(c) == nil {
			t.Fatal("shared connection")
		}
	}
}

func TestDrainAnonymousRetarget(t *testing.T) {
	c := &r.ConnectionSpec{Kind: r.LinkKind_LINK_KIND_LOKI, Loki: &r.ConnectionLoki{Url: "https://logs.example.com/first"}}
	moved := proto.CloneOf(c)
	moved.Loki.Url = "https://logs.example.com/second"
	if kept, err := (Type{}).Keep(c, moved); err != nil || kept.Reason != "" {
		t.Fatal(kept, err)
	}
}

func TestDrainGRPCProtocol(t *testing.T) {
	typ := Type{}
	c := &r.ConnectionSpec{Kind: r.LinkKind_LINK_KIND_OTLP, Otlp: &r.ConnectionOtlp{Url: "https://otel.example.com:4317", Protocol: "grpc", Headers: []*r.DrainHeader{{Name: "Authorization", Value: "Bearer secret-ingest"}}}}
	if err := typ.Validate(c); err != nil {
		t.Fatal(err)
	}
	bad := proto.CloneOf(c)
	bad.Otlp.Protocol = "thrift"
	if typ.Validate(bad) == nil {
		t.Fatal("an unknown protocol")
	}
	// The protocol is part of the destination: changing it asks for the key.
	moved := proto.CloneOf(c)
	moved.Otlp.Protocol = ""
	moved.Otlp.Headers[0].Value = ""
	if _, err := typ.Keep(c, moved); err == nil {
		t.Fatal("kept a key across protocols")
	}
	same := proto.CloneOf(c)
	same.Otlp.Headers[0].Value = ""
	if kept, err := typ.Keep(c, same); err != nil || kept.Reason == "" || same.Otlp.Headers[0].Value != "Bearer secret-ingest" {
		t.Fatal(kept, err)
	}
}

// Slice 3's kinds: each is checked for what it holds, asks for its secret
// when new, keeps it only while everything it was saved for stays, and is
// never one an app holds.
func TestDrainSliceThreeKinds(t *testing.T) {
	typ := Type{}
	dd := &r.ConnectionSpec{Kind: r.LinkKind_LINK_KIND_DATADOG, Datadog: &r.ConnectionDatadog{Site: "datadoghq.eu", ApiKey: "secret-ingest"}}
	sys := &r.ConnectionSpec{Kind: r.LinkKind_LINK_KIND_SYSLOG, Syslog: &r.ConnectionSyslog{Host: "in.logs.betterstack.com", Port: 6514, Token: "secret-ingest", TokenElement: "logtail@11993", TokenParam: "source_token"}}
	jl := &r.ConnectionSpec{Kind: r.LinkKind_LINK_KIND_HTTPS_JSON, HttpsJson: &r.ConnectionHttpsJson{Url: "https://sink.example.com/in", Header: "Authorization", Value: "Bearer secret-ingest", Secret: "sign"}}
	for _, c := range []*r.ConnectionSpec{dd, sys, jl} {
		if err := typ.Validate(c); err != nil {
			t.Fatal(c.GetKind(), err)
		}
		if err := typ.CheckNew(c); err != nil {
			t.Fatal(c.GetKind(), err)
		}
		if DrainURL(c) == "" || !IsDrain(c) {
			t.Fatal(c.GetKind(), "not a drain connection")
		}
		if !DrainHeldByApp(c, []string{"secret-ingest"}) {
			t.Fatal(c.GetKind(), "shared secret missed")
		}
		shared := proto.CloneOf(c)
		shared.Shared = true
		if typ.Validate(shared) == nil {
			t.Fatal(c.GetKind(), "shared")
		}
	}
	for name, bad := range map[string]*r.ConnectionSpec{
		"unknown site":    {Kind: r.LinkKind_LINK_KIND_DATADOG, Datadog: &r.ConnectionDatadog{Site: "evil.example.com"}},
		"two kinds":       {Kind: r.LinkKind_LINK_KIND_DATADOG, Datadog: &r.ConnectionDatadog{Site: "datadoghq.com"}, Syslog: &r.ConnectionSyslog{Host: "a", Port: 1}},
		"kind mismatch":   {Kind: r.LinkKind_LINK_KIND_SYSLOG, Datadog: &r.ConnectionDatadog{Site: "datadoghq.com"}},
		"no port":         {Kind: r.LinkKind_LINK_KIND_SYSLOG, Syslog: &r.ConnectionSyslog{Host: "logs.example.com"}},
		"loopback":        {Kind: r.LinkKind_LINK_KIND_SYSLOG, Syslog: &r.ConnectionSyslog{Host: "127.0.0.1", Port: 6514}},
		"host with port":  {Kind: r.LinkKind_LINK_KIND_SYSLOG, Syslog: &r.ConnectionSyslog{Host: "logs.example.com:6514", Port: 6514}},
		"not a CA":        {Kind: r.LinkKind_LINK_KIND_SYSLOG, Syslog: &r.ConnectionSyslog{Host: "logs.example.com", Port: 6514, Ca: "not pem"}},
		"bad element":     {Kind: r.LinkKind_LINK_KIND_SYSLOG, Syslog: &r.ConnectionSyslog{Host: "logs.example.com", Port: 6514, TokenElement: "a b", TokenParam: "t"}},
		"http":            {Kind: r.LinkKind_LINK_KIND_HTTPS_JSON, HttpsJson: &r.ConnectionHttpsJson{Url: "http://sink.example.com"}},
		"reserved header": {Kind: r.LinkKind_LINK_KIND_HTTPS_JSON, HttpsJson: &r.ConnectionHttpsJson{Url: "https://sink.example.com", Header: "Dockwell-Signature"}},
		"two lines":       {Kind: r.LinkKind_LINK_KIND_HTTPS_JSON, HttpsJson: &r.ConnectionHttpsJson{Url: "https://sink.example.com", Secret: "a\nb"}},
	} {
		if typ.Validate(bad) == nil {
			t.Error(name, "passed")
		}
	}
	if typ.CheckNew(&r.ConnectionSpec{Kind: r.LinkKind_LINK_KIND_DATADOG, Datadog: &r.ConnectionDatadog{Site: "datadoghq.com"}}) == nil {
		t.Fatal("a Datadog connection with no key")
	}
	// Kept while the site stays; asked again when it moves.
	edit := &r.ConnectionSpec{Kind: r.LinkKind_LINK_KIND_DATADOG, Datadog: &r.ConnectionDatadog{Site: "datadoghq.eu"}}
	if kept, err := typ.Keep(dd, edit); err != nil || kept.Reason == "" || edit.GetDatadog().GetApiKey() != "secret-ingest" {
		t.Fatal(kept, err)
	}
	if _, err := typ.Keep(dd, &r.ConnectionSpec{Kind: r.LinkKind_LINK_KIND_DATADOG, Datadog: &r.ConnectionDatadog{Site: "datadoghq.com"}}); err == nil {
		t.Fatal("kept a key for another site")
	}
	// A syslog token follows its host, port and CA.
	moved := proto.CloneOf(sys)
	moved.Syslog.Token, moved.Syslog.Port = "", 6515
	if _, err := typ.Keep(sys, moved); err == nil {
		t.Fatal("kept a token for another port")
	}
	// JSON lines keep their header's value and secret while the URL and
	// header stay, and ask again for both when the URL moves.
	same := &r.ConnectionSpec{Kind: r.LinkKind_LINK_KIND_HTTPS_JSON, HttpsJson: &r.ConnectionHttpsJson{Url: "https://sink.example.com/in", Header: "authorization"}}
	if _, err := typ.Keep(jl, same); err != nil || same.GetHttpsJson().GetValue() != "Bearer secret-ingest" || same.GetHttpsJson().GetSecret() != "sign" {
		t.Fatal(err, same)
	}
	elsewhere := &r.ConnectionSpec{Kind: r.LinkKind_LINK_KIND_HTTPS_JSON, HttpsJson: &r.ConnectionHttpsJson{Url: "https://other.example.com/in", Header: "Authorization"}}
	if _, err := typ.Keep(jl, elsewhere); err == nil {
		t.Fatal("kept a signing secret for another URL")
	}
}

// H3: a syslog host is a DNS name or an IP address, and nothing else: no
// whitespace, control characters or URL parts.
func TestDrainSyslogHostIsStrict(t *testing.T) {
	typ := Type{}
	for _, host := range []string{"logs.example.com\n", "logs.example.com ", " logs.example.com", "logs\texample.com", "logs.example.com\x00", "-logs.example.com", "logs..example.com", "logs_example.com", "logs.example.com..", ".", "a/b", "logs.example.com#x", "?", "[::1]"} {
		c := &r.ConnectionSpec{Kind: r.LinkKind_LINK_KIND_SYSLOG, Syslog: &r.ConnectionSyslog{Host: host, Port: 6514}}
		if typ.Validate(c) == nil {
			t.Errorf("%q passed", host)
		}
	}
	for _, host := range []string{"logs.example.com", "logs5.papertrailapp.com", "203.0.113.7", "2001:db8::7"} {
		c := &r.ConnectionSpec{Kind: r.LinkKind_LINK_KIND_SYSLOG, Syslog: &r.ConnectionSyslog{Host: host, Port: 6514}}
		if err := typ.Validate(c); err != nil {
			t.Errorf("%q: %v", host, err)
		}
	}
}

// H4: a token goes with both its names, each an RFC 5424 SD-NAME, and the
// element is never Dockwell's own.
func TestDrainSyslogTokenNeedsItsNames(t *testing.T) {
	typ := Type{}
	syslog := func(token, element, param string) *r.ConnectionSpec {
		return &r.ConnectionSpec{Kind: r.LinkKind_LINK_KIND_SYSLOG, Syslog: &r.ConnectionSyslog{Host: "logs.example.com", Port: 6514, Token: token, TokenElement: element, TokenParam: param}}
	}
	for name, c := range map[string]*r.ConnectionSpec{
		"no names":         syslog("fixture", "", ""),
		"no parameter":     syslog("fixture", "logtail@11993", ""),
		"no element":       syslog("fixture", "", "source_token"),
		"a space":          syslog("fixture", "log tail", "source_token"),
		"an equals sign":   syslog("fixture", "logtail@11993", "source=token"),
		"a quote":          syslog("fixture", "logtail\"", "source_token"),
		"a bracket":        syslog("fixture", "logtail]", "source_token"),
		"past 32":          syslog("fixture", strings.Repeat("a", 33), "source_token"),
		"Dockwell's own":   syslog("fixture", "dockwell@32473", "source_token"),
		"names, no token?": syslog("", "logtail@11993", "source_token"),
	} {
		err := typ.Validate(c)
		if name == "names, no token?" {
			// Names alone are a form not yet filled: CheckNew asks for the token.
			if err != nil || typ.CheckNew(c) == nil {
				t.Errorf("%s: %v", name, err)
			}
			continue
		}
		if err == nil {
			t.Errorf("%s passed", name)
		}
	}
	if err := typ.Validate(syslog("fixture", "logtail@11993", "source_token")); err != nil {
		t.Fatal(err)
	}
}

// H5: DD-API-KEY is Datadog's own header for its OTLP intake: an OTLP
// connection that sends it still validates, and its key still rotates.
func TestDrainOTLPToDatadogKeepsItsHeader(t *testing.T) {
	typ := Type{}
	saved := &r.ConnectionSpec{Kind: r.LinkKind_LINK_KIND_OTLP, Otlp: &r.ConnectionOtlp{Url: "https://otlp.datadoghq.com/v1/logs", Headers: []*r.DrainHeader{{Name: "dd-api-key", Value: "old"}}}}
	if err := typ.Validate(saved); err != nil {
		t.Fatal(err)
	}
	edit := &r.ConnectionSpec{Kind: r.LinkKind_LINK_KIND_OTLP, Otlp: &r.ConnectionOtlp{Url: "https://otlp.datadoghq.com/v1/logs", Headers: []*r.DrainHeader{{Name: "dd-api-key"}}}}
	if err := typ.Validate(edit); err != nil {
		t.Fatal(err)
	}
	if _, err := typ.Keep(saved, edit); err != nil || edit.GetOtlp().GetHeaders()[0].GetValue() != "old" {
		t.Fatal(err, edit)
	}
	// A JSON lines connection still can't set the header its signature goes in.
	jl := &r.ConnectionSpec{Kind: r.LinkKind_LINK_KIND_HTTPS_JSON, HttpsJson: &r.ConnectionHttpsJson{Url: "https://sink.example.com", Header: "Dockwell-Signature", Value: "x"}}
	if typ.Validate(jl) == nil {
		t.Fatal("a JSON lines header took the signature's place")
	}
}

// R5: a fully qualified name with its trailing dot is a host, and an
// internationalized name is kept as its Punycode, which TLS and DNS use.
func TestDrainSyslogHostForms(t *testing.T) {
	typ := Type{}
	for host, want := range map[string]string{
		"logs.example.com.":       "logs.example.com.",
		"xn--lgs-gna.example.com": "xn--lgs-gna.example.com",
		"lógs.example.com":        "xn--lgs-gna.example.com",
		"Bücher.example.com":      "xn--bcher-kva.example.com",
	} {
		c := &r.ConnectionSpec{Kind: r.LinkKind_LINK_KIND_SYSLOG, Syslog: &r.ConnectionSyslog{Host: host, Port: 6514}}
		if err := typ.Validate(c); err != nil || c.GetSyslog().GetHost() != want {
			t.Errorf("%q: %q, %v", host, c.GetSyslog().GetHost(), err)
		}
	}
}
