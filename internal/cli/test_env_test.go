// SPDX-License-Identifier: AGPL-3.0-only

package cli

import (
	"net/netip"
	"slices"
	"testing"

	"github.com/dockwell/dockwell/internal/ingress"
)

// A test's builds keep their secrets and registry logins on disk only where both
// DOCKWELL_TEST and a folder of their own say so: DOCKWELL_TEST alone, which a
// service could carry by mistake, keeps a server's builds in memory. (Security
// review of #591, L1.)
func TestBuildSecretsGoOnDiskOnlyWhereATestSaysSo(t *testing.T) {
	for what, c := range map[string]struct {
		env  map[string]string
		want string
	}{
		"a server":                    {env: map[string]string{}, want: ""},
		"DOCKWELL_TEST alone":         {env: map[string]string{envTest: "1"}, want: ""},
		"the folder alone":            {env: map[string]string{envTestBuildSecrets: "/tmp/b"}, want: ""},
		"the folder, DOCKWELL_TEST=0": {env: map[string]string{envTest: "0", envTestBuildSecrets: "/tmp/b"}, want: ""},
		"a test":                      {env: map[string]string{envTest: "1", envTestBuildSecrets: "/tmp/b"}, want: "/tmp/b"},
	} {
		if got := testBuildSecrets(func(k string) string { return c.env[k] }); got != c.want {
			t.Errorf("%s: %q", what, got)
		}
	}
}

// DOCKWELL_TEST under systemd or OpenRC is a mistake, and the log says so as the
// server starts.
func TestDockwellTestUnderAServiceManager(t *testing.T) {
	for what, c := range map[string]struct {
		env  map[string]string
		want bool
	}{
		"a test":                        {env: map[string]string{envTest: "1"}, want: false},
		"systemd with DOCKWELL_TEST":    {env: map[string]string{envTest: "1", "INVOCATION_ID": "0123abcd"}, want: true},
		"OpenRC with DOCKWELL_TEST":     {env: map[string]string{envTest: "1", "RC_SVCNAME": "dockwell"}, want: true},
		"systemd without DOCKWELL_TEST": {env: map[string]string{"INVOCATION_ID": "0123abcd"}, want: false},
	} {
		if got := testUnderService(func(k string) string { return c.env[k] }); got != c.want {
			t.Errorf("%s: %v", what, got)
		}
	}
}

// A test's builds reach its registry of stand-ins over plain HTTP, where the test
// names one so, and only under DOCKWELL_TEST.
func TestATestsBuildsReachItsOwnRegistry(t *testing.T) {
	for what, c := range map[string]struct {
		env  map[string]string
		want string
	}{
		"a server":                        {env: map[string]string{envTestRegistry: "http://192.0.2.10:5000"}, want: ""},
		"a test with no registry":         {env: map[string]string{envTest: "1"}, want: ""},
		"a test's registry":               {env: map[string]string{envTest: "1", envTestRegistry: "http://192.0.2.10:5000"}, want: "192.0.2.10:5000"},
		"a test's registry, with a slash": {env: map[string]string{envTest: "1", envTestRegistry: "http://192.0.2.10:5000/"}, want: "192.0.2.10:5000"},
		"one over HTTPS":                  {env: map[string]string{envTest: "1", envTestRegistry: "https://registry.example.com"}, want: ""},
		"one with a path":                 {env: map[string]string{envTest: "1", envTestRegistry: "http://192.0.2.10:5000/v2"}, want: ""},
	} {
		if got := testPlainRegistry(func(k string) string { return c.env[k] }); got != c.want {
			t.Errorf("%s: %q", what, got)
		}
	}
}

// DOCKWELL_TEST_HTTP_LISTEN and DOCKWELL_TEST_HTTPS_LISTEN are honored only
// under DOCKWELL_TEST=1; outside a test the ingress keeps its wildcard binds.
func TestIngressListenOverrideOnlyUnderDockwellTest(t *testing.T) {
	ioFor := func(env map[string]string) IO {
		return IO{Getenv: func(k string) string { return env[k] }}
	}
	for name, env := range map[string]map[string]string{
		"unset":           {envTestHTTPSListen: "127.0.0.1,::"},
		"DOCKWELL_TEST=0": {envTest: "0", envTestHTTPSListen: "127.0.0.1,::"},
		"empty override":  {envTest: "1"},
	} {
		httpL, httpsL, filter := testListenOverride(ioFor(env), nil)
		if len(httpL) != 0 || len(httpsL) != 0 || filter != nil {
			t.Errorf("%s: got (%v, %v, %v), want all nil", name, httpL, httpsL, filter != nil)
		}
	}

	httpL, httpsL, filter := testListenOverride(ioFor(map[string]string{
		envTest:            "1",
		envTestHTTPSListen: "127.0.0.1, ::, 192.0.2.10",
	}), nil)
	if len(httpL) != 0 {
		t.Errorf("httpListen = %v, want empty", httpL)
	}
	wantHTTPS := []string{"127.0.0.1:443", "tcp6/[::]:443", "192.0.2.10:443"}
	if !slices.Equal(httpsL, wantHTTPS) {
		t.Errorf("httpsListen = %v, want %v", httpsL, wantHTTPS)
	}
	if filter == nil {
		t.Fatal("filter = nil, want non-nil")
	}
	// Port 80 has no override -> every address conflicts.
	if !filter(ingress.Port{Number: 80}, netip.MustParseAddr("127.0.0.2")) {
		t.Error("port 80 without override should conflict with 127.0.0.2")
	}
	// Port 443 override ignores 127.0.0.2 (native and IPv4-mapped) while blocking targets & wildcards.
	for addr, wantConflict := range map[string]bool{
		"127.0.0.2":        false,
		"::ffff:127.0.0.2": false,
		"127.0.0.1":        true,
		"192.0.2.10":       true,
		"0.0.0.0":          true,
		"::":               true,
		"::1":              true,
	} {
		for _, udp := range []bool{false, true} {
			got := filter(ingress.Port{Number: 443, UDP: udp}, netip.MustParseAddr(addr))
			if got != wantConflict {
				t.Errorf("filter(443/udp=%v, %s) = %v, want %v", udp, addr, got, wantConflict)
			}
		}
	}
}
