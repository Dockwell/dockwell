// SPDX-License-Identifier: AGPL-3.0-only

package resource

import "testing"

// Access kinds are persisted as integers in stored plans.
func TestStoredAccessKindValues(t *testing.T) {
	for kind, want := range map[AccessKind]int{
		AccessPath:               1,
		AccessDocker:             2,
		AccessNetwork:            3,
		AccessMount:              4,
		AccessNetworkDriver:      5,
		AccessDomain:             6,
		AccessPanelDomain:        7,
		AccessExternalNetwork:    8,
		AccessCapability:         9,
		AccessGroup:              10,
		AccessPrivileged:         11,
		AccessServerPort:         12,
		AccessTrustedProxy:       13,
		AccessPlainForAnyone:     14,
		AccessHTTPSOff:           15,
		AccessExternalVolume:     16,
		AccessTakesOn:            17,
		AccessBackupOf:           18,
		AccessServerShell:        19,
		AccessCertificateKey:     20,
		AccessOpened:             21,
		AccessDevice:             22,
		AccessGPUs:               23,
		AccessSecurityOption:     24,
		AccessHostProcesses:      25,
		AccessRootTogether:       26,
		AccessPublicPort:         27,
		AccessTunnelRule:         28,
		AccessCloudflareTakeover: 29,
		AccessZoneMode:           30,
		AccessDockerDaemon:       31,
		AccessDockerImagePush:    32,
		AccessDNSHandOver:        33,
		AccessDNSMoveDelete:      34,
		AccessDNSKeptCopy:        35,
		AccessDNSSECOff:          36,
		AccessCertificateProof:   37,
		AccessDNSCancelDelete:    38,
		AccessDNSDropDelete:      39,
		AccessDNSRemovalDelete:   40,
		AccessDNSTakeBack:        41,
		AccessDNSUnproxy:         42,
	} {
		if int(kind) != want {
			t.Errorf("stored access kind %d was renumbered to %d", want, kind)
		}
	}
}

// ADR 0138: what a DNS provider move gives up takes a passkey, and its words say
// what it does, never that a record is taken on. What a record holds is quoted.
func TestDNSMoveAccessWords(t *testing.T) {
	for _, tc := range []struct {
		access Access
		want   string
	}{
		{Access{Kind: AccessDNSHandOver, Path: "app.example.com"}, "the DNS records of app.example.com, which Dockwell stops managing and leaves at the providers for you. Publishing the domain again takes them back after a review"},
		{Access{Kind: AccessDNSHandOver, Path: "app.example.com", Detail: "A 203.0.113.10", Type: "hetzner"}, `"A 203.0.113.10" for app.example.com at Hetzner, which Dockwell stops managing and leaves there for you. Undo doesn't take it back`},
		{Access{Kind: AccessDNSMoveDelete, Path: "app.example.com", Detail: "A 203.0.113.10", Type: "cloudflare"}, `Dockwell's "A 203.0.113.10" for app.example.com at Cloudflare, which Finish deletes as the move ends there. Undo can't put it back, but another move can`},
		{Access{Kind: AccessDNSCancelDelete, Path: "app.example.com", Detail: "A 203.0.113.10", Type: "hetzner"}, `Dockwell's "A 203.0.113.10" for app.example.com at Hetzner, which Cancel deletes. Undo starts the move again and writes it back`},
		{Access{Kind: AccessDNSDropDelete, Path: "app.example.com", Detail: "A 203.0.113.10", Type: "hetzner"}, `Dockwell's "A 203.0.113.10" for app.example.com at Hetzner, which comes off as its server leaves. Adding the server back, or undo, writes it again`},
		{Access{Kind: AccessDNSRemovalDelete, Path: "app.example.com", Detail: "A 203.0.113.10", Type: "cloudflare"}, `Dockwell's "A 203.0.113.10" for app.example.com at Cloudflare, which comes off as the domain goes. Undo publishes the domain again`},
		{Access{Kind: AccessDNSTakeBack, Path: "app.example.com", Detail: "A 203.0.113.10", Type: "hetzner"}, `"A 203.0.113.10" for app.example.com at Hetzner, which Dockwell handed to you when DNS management was released and takes back now, so it may delete it later`},
		{Access{Kind: AccessDNSUnproxy, Path: "app.example.com", Detail: "A 203.0.113.10", Type: "hetzner"}, `"A 203.0.113.10" for app.example.com at Hetzner, a DNS-only record. Anyone can look up the server's address at Hetzner from now on, and the proxy no longer protects it. Undo cancels the move while public DNS still points at Cloudflare, but the address stays known`},
		{Access{Kind: AccessDNSKeptCopy, Path: "app.example.com", Detail: "A 192.0.2.9", Type: "hetzner"}, `"A 192.0.2.9" for app.example.com, which Dockwell replaced at Hetzner and keeps under Integrations instead of putting it back. Put it back there writes it again`},
		{Access{Kind: AccessDNSSECOff, Path: "example.com", Type: "cloudflare"}, "DNSSEC for all of example.com at Cloudflare, which turns off, and undo doesn't turn it back on"},
		{Access{Kind: AccessCertificateProof, Path: "app.example.com", Address: "hetzner", Detail: "cloudflare"}, "app.example.com's HTTPS certificate, which hetzner renews from now on instead of cloudflare. Undo goes back to cloudflare only while public DNS points there"},
		{Access{Kind: AccessCloudflareTakeover, Path: "app.example.com", Detail: "A 192.0.2.9", Type: "hetzner"}, `"A 192.0.2.9" at app.example.com, made in Hetzner by someone else, which Dockwell replaces or takes on, and may delete later`},
	} {
		if got := AccessWords(tc.access); got != tc.want {
			t.Errorf("AccessWords(%+v) = %q, want %q", tc.access, got, tc.want)
		}
		if !tc.access.AsGoodAsRoot() || !tc.access.DNSConsent() {
			t.Errorf("%d must take an admin's passkey", tc.access.Kind)
		}
	}
}
