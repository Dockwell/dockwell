// SPDX-License-Identifier: AGPL-3.0-only

package provision

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"time"
)

// DigitalOcean and Vultr are their provider names in Dockwell's API (ADR 0146).
const (
	DigitalOcean = "digitalocean"
	Vultr        = "vultr"
)

// Providers are the providers Dockwell creates servers at, in the order the
// panel lists them.
var Providers = []string{Hetzner, DigitalOcean, Vultr}

// Title is how the product names a provider.
func Title(provider string) string {
	switch provider {
	case DigitalOcean:
		return "DigitalOcean"
	case Vultr:
		return "Vultr"
	default:
		return "Hetzner"
	}
}

// known reports a provider Dockwell creates servers at.
func known(provider string) bool { return slices.Contains(Providers, provider) }

// ErrRefused is a create the provider answered with a refusal, so it made
// nothing. Any other failure of a create leaves it unknown whether it did.
var ErrRefused = errors.New("the provider refused the request")

// missing is ErrMissing in a provider's own words.
type missing struct{ provider string }

func (e missing) Error() string   { return "the resource is missing at " + Title(e.provider) }
func (missing) Is(err error) bool { return err == ErrMissing }

// refused is ErrRefused, with what the provider said in words a person can act
// on.
type refused struct{ words string }

func (e refused) Error() string   { return e.words }
func (refused) Is(err error) bool { return err == ErrRefused }

// Server is a server at a provider, by the provider's own ID as text
// (ADR 0146).
type Server struct {
	ID, Name, Status, Region string
	Address, IPv6            netip.Addr
	// IPv6Prefix is the network the provider gives the server alone, where it
	// documents one; zero where it doesn't.
	IPv6Prefix netip.Prefix
	Tags       []string
	Created    time.Time
	// Backups are the provider's own backups of it, by ID, where it lists them.
	Backups []string
}

// Marked reports the server carries a create's ownership marker as a tag.
func (s Server) Marked(owner string) bool { return slices.Contains(s.Tags, ownerTag(owner)) }

// ownerTag is the tag that carries a create's marker.
func ownerTag(owner string) string { return ownerLabel + ":" + owner }

// Account is the account a token reaches.
type Account struct {
	// Name is the account's name as the provider gives it; Binding what a new
	// token must reach too, empty where the provider gives no account ID, as
	// Vultr doesn't; Email the account's, for an admin to confirm by.
	Name, Binding, Email string
}

// ScopeState is how one scope the token needs stands.
type ScopeState int

// A scope is proven by a read, refused by one, or can't be read without a write.
const (
	ScopeUnknown ScopeState = iota
	ScopeHas
	ScopeLacks
)

// Scope is one scope Dockwell asks for and how the check found it.
type Scope struct {
	Name  string
	State ScopeState
}

// Check is what a token reaches and which of its scopes reads proved.
type Check struct {
	Account Account
	Scopes  []Scope
}

// Lacking names the scopes a read refused.
func (c Check) Lacking() []string {
	var out []string
	for _, s := range c.Scopes {
		if s.State == ScopeLacks && s.Name != "reserved_ip:read" && s.Name != "byoip_prefix:read" {
			out = append(out, s.Name)
		}
	}
	return out
}

// Servers is what Dockwell needs of a provider to create, find and delete
// servers there, by string IDs (ADR 0146). Reserved IPv4 entries use Addresses.
type Servers interface {
	// Check reads what the token reaches and which scopes reads prove,
	// creating nothing.
	Check(context.Context) (Check, error)
	Catalog(context.Context) (Catalog, error)
	// CreateServer sends one create. An error that is ErrRefused made nothing;
	// any other may have, and a returned ID is the server it made.
	CreateServer(context.Context, ServerSpec) (Server, string, error)
	Server(context.Context, string) (Server, error)
	ServerNameTaken(context.Context, string) (bool, error)
	// FindServers lists every server that carries the marker, none of which is
	// Dockwell's by that alone.
	FindServers(context.Context, string) ([]Server, error)
	DeleteServer(context.Context, string) (string, error)
	Wait(context.Context, string) error
	// Snapshots counts the provider's snapshots made from a server, or -1 where
	// the provider can't say.
	Snapshots(context.Context, string) (int, error)
}
