// SPDX-License-Identifier: AGPL-3.0-only

// Package dnsprovider is the "dns.provider" kind: what writes the records of DNS
// zones through a provider's API, so the control plane can prove a name by DNS-01
// and get its certificate. It lives in the organization, on the control plane
// alone: its token goes to no server. See
// docs/adr/0088-certificates-by-dns-01-and-wildcard-domains.md.
package dnsprovider

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/resource"
)

// Kind is the DNS provider kind.
const Kind resource.Kind = "dns.provider"

// Supported DNS provider APIs.
const (
	// Cloudflare is Cloudflare's DNS API (with optional proxy and tunnel publishing).
	Cloudflare = "cloudflare"
	// Hetzner is Hetzner Cloud's DNS API (zones and RRsets at api.hetzner.cloud/v1).
	Hetzner = "hetzner"
)

// DisplayName is the provider's name as shown to people.
func DisplayName(provider string) string {
	switch provider {
	case "", Cloudflare:
		return "Cloudflare"
	case Hetzner:
		return "Hetzner"
	}
	return provider
}

// maxZones is how many zones one provider writes in.
const maxZones = 50

// Type is the kind.
type Type struct{}

var (
	_ resource.Type       = Type{}
	_ resource.Rotates    = Type{}
	_ resource.Keeper     = Type{}
	_ resource.NewChecker = Type{}
	_ resource.PartUndoer = Type{}
	_ resource.Referrer   = Type{}
)

// Kind returns "dns.provider".
func (Type) Kind() resource.Kind { return Kind }

// Level is the organization: only an admin connects a provider.
func (Type) Level() resource.Level { return resource.LevelOrganization }

// IDPrefix is "dnp".
func (Type) IDPrefix() string { return "dnp" }

// New returns an empty DnsProvider.
func (Type) New() proto.Message { return &resourcev1.DnsProvider{} }

// References names the connected cloud project when the provider reuses its
// token, so the cloud project can't be disconnected while DNS uses it (ADR 0136).
func (Type) References(spec proto.Message) []resource.Reference {
	p := spec.(*resourcev1.DnsProvider)
	if !p.GetUseCloudProject() {
		return nil
	}
	return []resource.Reference{{Kind: "cloud.project", Name: p.GetProvider(), Verb: "reuse the API token from", Apart: true}}
}

// ReferenceKinds is cloud projects.
func (Type) ReferenceKinds() []resource.Kind { return []resource.Kind{"cloud.project"} }

// RotatesSensitive says setting the token always plans as a change, never
// compared with what's there, so a plan can't confirm a guess at it (ADR 0022).
func (Type) RotatesSensitive() {}

// CheckName takes what fits in a URL and on a command line.
func (Type) CheckName(name string) error {
	return resource.CheckLabel("DNS provider", name, "cloudflare")
}

// Zone writes a zone as DNS names it: lowercase, with no trailing dot. It's empty
// for what can't be a zone a certificate is had for: a wildcard, an address, one
// label, or a name under a reserved top-level domain.
func Zone(s string) string {
	z := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(s)), ".")
	labels := strings.Split(z, ".")
	if len(z) > 253 || len(labels) < 2 {
		return ""
	}
	for _, l := range labels {
		if !isLabel(l) {
			return ""
		}
	}
	last := labels[len(labels)-1]
	if strings.Trim(last, "0123456789") == "" || reserved[last] {
		return ""
	}
	return z
}

// reserved are top-level domains no public certificate authority issues for, as
// a route's domain refuses them.
var reserved = map[string]bool{
	"localhost": true, "local": true, "internal": true, "test": true, "example": true,
	"invalid": true, "onion": true, "alt": true, "arpa": true,
}

// isLabel says whether l is a DNS label: up to 63 lowercase letters, digits and
// dashes, not starting or ending with a dash.
func isLabel(l string) bool {
	if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
		return false
	}
	for _, r := range l {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return false
		}
	}
	return true
}

// Covers says whether name is the zone or under it.
func Covers(zone, name string) bool {
	return name == zone || strings.HasSuffix(name, "."+zone)
}

// Validate refuses what can't write DNS, in words that hold nothing of the token.
func (Type) Validate(spec proto.Message) error {
	p := spec.(*resourcev1.DnsProvider) //nolint:forcetypeassert // the kind's own message
	switch p.GetProvider() {
	case Cloudflare, Hetzner:
	case "":
		return errors.New("a DNS provider needs its provider's API, cloudflare or hetzner")
	default:
		return fmt.Errorf("a DNS provider writes through Cloudflare or Hetzner's API for now, and %q isn't one of them. Use cloudflare or hetzner", p.GetProvider())
	}
	if len(p.GetZones()) == 0 {
		return errors.New("a DNS provider needs the zones it writes in, such as example.com. Check its token to list the zones it reaches")
	}
	if len(p.GetZones()) > maxZones {
		return fmt.Errorf("a DNS provider writes in up to %d zones, and this names %d. Connect another for the rest", maxZones, len(p.GetZones()))
	}
	zones := make([]string, 0, len(p.GetZones()))
	for _, z := range p.GetZones() {
		zone := Zone(z)
		switch {
		case strings.HasPrefix(strings.TrimSpace(z), "*"):
			return fmt.Errorf("%s is a wildcard, and a zone is the domain itself, such as example.com", z)
		case zone == "":
			return fmt.Errorf("%q isn't a zone a certificate can be had for. Write the domain the provider holds, such as example.com", z)
		case slices.Contains(zones, zone):
			return fmt.Errorf("%s is named twice. Name each zone once", zone)
		}
		zones = append(zones, zone)
	}
	slices.Sort(zones)
	p.Zones = zones
	if strings.ContainsAny(p.GetApiToken(), " \t\r\n") {
		return errors.New("the API token has a space or a line break in it. Paste the token alone")
	}
	if p.GetProvider() == Cloudflare && IsGlobalKey(p.GetApiToken()) {
		return ErrGlobalKey
	}
	if p.GetUseCloudProject() {
		if p.GetProvider() != Hetzner {
			return errors.New("only Hetzner DNS can reuse a connected cloud project's token. Provide an API token directly")
		}
		if p.GetApiToken() != "" {
			return errors.New("this edit gives an API token and also reuses the connected Hetzner Cloud token. Leave out api_token, or turn off use_cloud_project")
		}
	}
	// A second token, for tunnels alone, is held to the same (ADR 0104).
	if p.GetProvider() != Cloudflare {
		if p.GetTunnelApiToken() != "" || p.GetClearTunnelApiToken() {
			return errors.New("tunnels are only available on Cloudflare. Leave out tunnel_api_token")
		}
		if len(p.GetStrictZones()) > 0 {
			return errors.New("zone SSL mode is only available on Cloudflare. Leave out strict_zones")
		}
	}
	if strings.ContainsAny(p.GetTunnelApiToken(), " \t\r\n") {
		return errors.New("the tunnels' API token has a space or a line break in it. Paste the token alone")
	}
	if p.GetProvider() == Cloudflare && IsGlobalKey(p.GetTunnelApiToken()) {
		return ErrGlobalKey
	}
	if p.GetClearTunnelApiToken() && p.GetTunnelApiToken() != "" {
		return errors.New("this edit gives a tunnels token and clears it too. Leave out tunnel_api_token, or clear_tunnel_api_token")
	}
	for _, id := range p.GetPutBack() {
		if !strings.HasPrefix(id, "pending:") {
			return fmt.Errorf("%q isn't a kept record's ID. Name one as the provider's info lists it, such as pending:…", id)
		}
	}
	strict := make([]string, 0, len(p.GetStrictZones()))
	for _, z := range p.GetStrictZones() {
		zone := Zone(z)
		if !slices.Contains(zones, zone) {
			return fmt.Errorf("%s is set to Full (strict), and isn't one of the provider's zones. Name only zones it writes in", z)
		}
		if !slices.Contains(strict, zone) {
			strict = append(strict, zone)
		}
	}
	slices.Sort(strict)
	p.StrictZones = strict
	for _, id := range p.GetProjects() {
		if !strings.HasPrefix(id, "prj_") {
			return fmt.Errorf("%q isn't a project's ID. A DNS provider names the projects it proves names for by ID, such as prj_…", id)
		}
	}
	return nil
}

// Serves says whether a provider publishes names for the project.
func Serves(p *resourcev1.DnsProvider, project string) bool {
	return project != "" && (p.GetEveryProject() || slices.Contains(p.GetProjects(), project))
}

// Serving is p as the edit that has it serve project too, or nil where it serves it
// already. Its tokens are left out, so the provider keeps them, and a plan shows only
// the project it gains (the review's B-M5, and #792's M1).
func Serving(p *resourcev1.DnsProvider, project string) *resourcev1.DnsProvider {
	if Serves(p, project) {
		return nil
	}
	out := proto.CloneOf(p)
	out.ApiToken, out.TunnelApiToken = "", ""
	out.Projects = append(out.Projects, project)
	return out
}

// UndoPart takes out of latest the projects a change added to before, where that's
// all it did, as an install's or a website's change is, and keeps every other
// project, so undoing one of several installs needs no other undone first (#792).
func (Type) UndoPart(before, after, latest proto.Message) (proto.Message, bool) {
	was, ok := before.(*resourcev1.DnsProvider)
	is, same := after.(*resourcev1.DnsProvider)
	now, still := latest.(*resourcev1.DnsProvider)
	if !ok || !same || !still {
		return nil, false
	}
	added := map[string]bool{}
	for _, p := range is.GetProjects() {
		if !slices.Contains(was.GetProjects(), p) {
			added[p] = true
		}
	}
	for _, p := range was.GetProjects() {
		if !slices.Contains(is.GetProjects(), p) {
			return nil, false
		}
	}
	rest, more := proto.CloneOf(was), proto.CloneOf(is)
	rest.Projects, more.Projects = nil, nil
	if len(added) == 0 || !proto.Equal(rest, more) {
		return nil, false
	}
	out := proto.CloneOf(now)
	out.Projects = slices.DeleteFunc(out.Projects, func(p string) bool { return added[p] })
	return out, true
}

// ErrGlobalKey is a Cloudflare Global API Key, which can do anything the account can,
// offered where an API token goes.
var ErrGlobalKey = errors.New("that's Cloudflare's Global API Key, which can do anything the account can. Make an API token with Zone:Read and DNS:Edit for your zones, and use that")

// IsGlobalKey says whether s looks like a Cloudflare Global API Key: 37 lowercase hex
// digits, where an API token is 40 characters of base64url, or cfat_ and more for one
// an account owns.
func IsGlobalKey(s string) bool {
	if len(s) != 37 {
		return false
	}
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// ChangesWhatsRead says an edit reaches what a provider's token writes for: its API,
// its zones or a token. Which projects it serves, the zones it set to Full (strict)
// and the records it puts back don't, so an edit of those alone rotates nothing,
// and its plan shows no token as changed (ADR 0104, the review's B-M5).
func (Type) ChangesWhatsRead(current, spec proto.Message) bool {
	was, ok := current.(*resourcev1.DnsProvider)
	is, same := spec.(*resourcev1.DnsProvider)
	if !ok || !same {
		return true
	}
	return was.GetProvider() != is.GetProvider() || !slices.Equal(was.GetZones(), is.GetZones()) ||
		was.GetApiToken() != is.GetApiToken() || was.GetTunnelApiToken() != is.GetTunnelApiToken() ||
		was.GetUseCloudProject() != is.GetUseCloudProject()
}

// DefaultNew spends a clear on a new provider, which has no second token to take
// off.
func (Type) DefaultNew(_ resource.Ref, spec proto.Message) {
	spec.(*resourcev1.DnsProvider).ClearTunnelApiToken = false //nolint:forcetypeassert // Validate saw it
}

// StripTransient is the spec as its revision keeps it: without the records to put
// back, which the change keeps, so a plan made again finds them, and no later edit
// asks for them again.
func (Type) StripTransient(spec proto.Message) proto.Message {
	p, ok := spec.(*resourcev1.DnsProvider)
	if !ok || len(p.GetPutBack()) == 0 && !p.GetClearTunnelApiToken() {
		return spec
	}
	out := proto.CloneOf(p)
	out.PutBack, out.ClearTunnelApiToken = nil, false
	return out
}

// CheckNew asks a new provider for its token. An update can leave it out, which
// Keep fills in, so Validate can't.
func (Type) CheckNew(spec proto.Message) error {
	p := spec.(*resourcev1.DnsProvider) //nolint:forcetypeassert // Validate saw it
	if p.GetApiToken() == "" && !p.GetUseCloudProject() {
		if p.GetProvider() == Hetzner {
			return errors.New("a Hetzner DNS provider needs a Hetzner Cloud project API token with Read & Write access, or use_cloud_project to reuse the connected Hetzner Cloud token")
		}
		return errors.New("a DNS provider needs its API token: for Cloudflare, an API token with Zone:Read and DNS:Edit, scoped to its zones")
	}
	if len(p.GetPutBack()) > 0 {
		return errors.New("a new DNS provider keeps no records to put back")
	}
	return nil
}

// Keep holds on to the token when an update leaves it out, so a form can change
// a provider's zones without asking for it again. A connection's provider kind
// cannot change once it exists; changing kinds requires a new connection (E8).
func (Type) Keep(current, desired proto.Message) (resource.Kept, error) {
	was, ok := current.(*resourcev1.DnsProvider)
	is, same := desired.(*resourcev1.DnsProvider)
	if !ok || !same {
		return resource.Kept{}, nil
	}
	// Clearing the second token is said, as leaving it out keeps it, and the flag
	// is spent here: it's never stored.
	clearing := is.GetClearTunnelApiToken()
	is.ClearTunnelApiToken = false
	if is.GetProvider() != was.GetProvider() {
		return resource.Kept{}, fmt.Errorf("a DNS provider's kind can't change from %s to %s once it exists. Connect a new DNS provider instead", DisplayName(was.GetProvider()), DisplayName(is.GetProvider()))
	}
	if !is.GetUseCloudProject() && is.GetApiToken() == "" && was.GetApiToken() == "" {
		return resource.Kept{}, errors.New("switching off cloud project token reuse requires a standalone API token")
	}
	keepMain := is.GetApiToken() == "" && !is.GetUseCloudProject() && was.GetApiToken() != ""
	keepTunnel := is.GetTunnelApiToken() == "" && was.GetTunnelApiToken() != "" && !clearing
	if !keepMain && !keepTunnel {
		return resource.Kept{}, nil
	}
	if keepTunnel {
		// The second token, for tunnels, is kept the same way (ADR 0104).
		is.TunnelApiToken = was.GetTunnelApiToken()
	}
	if !keepMain {
		return resource.Kept{Reason: "kept_token", Words: "keeps the tunnels' token it was saved with, as the update left that out"}, nil
	}
	is.ApiToken = was.GetApiToken()
	return resource.Kept{Reason: "kept_token", Words: "keeps the token it was saved with, as the update left that out"}, nil
}
