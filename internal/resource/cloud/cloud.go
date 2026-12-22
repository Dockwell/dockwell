// SPDX-License-Identifier: AGPL-3.0-only

// Package cloud defines the revisioned cloud project, servers and fleet entries.
package cloud

import (
	"errors"
	"strings"

	"google.golang.org/protobuf/proto"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
)

// ProjectKind, ServerKind and EntryKind name install-wide cloud resources.
const (
	ProjectKind resource.Kind = "cloud.project"
	ServerKind  resource.Kind = "cloud.server"
	EntryKind   resource.Kind = "fleet.entry"
	Hetzner                   = "hetzner"
	// DigitalOcean also supports reserved IPv4 entries (ADR 0148).
	DigitalOcean = "digitalocean"
	Vultr        = "vultr"
)

func serverProvider(p string) bool { return p == Hetzner || p == DigitalOcean || p == Vultr }

// Project defines the credential for one provider project.
type Project struct{}

// Kind identifies the managed resource.
func (Project) Kind() resource.Kind { return ProjectKind }

// Level places this resource at install scope.
func (Project) Level() resource.Level { return resource.LevelOrganization }

// IDPrefix identifies this resource in the store.
func (Project) IDPrefix() string { return "cpr" }

// New returns an empty spec.
func (Project) New() proto.Message { return &spec.CloudProject{} }

// RotatesSensitive keeps plans from comparing supplied credentials.
func (Project) RotatesSensitive() {}

// CheckName validates the resource name.
func (Project) CheckName(name string) error {
	if !serverProvider(name) {
		return errors.New("choose Hetzner, DigitalOcean or Vultr")
	}
	return nil
}

// Validate checks the shape of the desired spec.
func (Project) Validate(m proto.Message) error {
	p, ok := m.(*spec.CloudProject)
	if ok && (p.GetProvider() == DigitalOcean || p.GetProvider() == Vultr) {
		if p.GetApiToken() == "" || len(p.GetApiToken()) > 256 || strings.ContainsAny(p.GetApiToken(), " \t\r\n") {
			if p.GetProvider() == Vultr {
				return errors.New("enter a Vultr API key")
			}
			return errors.New("enter a DigitalOcean API token")
		}
		return nil
	}
	if !ok || p.GetProvider() != Hetzner || p.GetApiToken() == "" || len(p.GetApiToken()) > 256 ||
		strings.ContainsAny(p.GetApiToken(), " \t\r\n") {
		return errors.New("enter a Hetzner Cloud project token")
	}
	return nil
}

// ActsElsewhere gives the supported way to change this resource again.
func (Project) ActsElsewhere(_, _ proto.Message) string {
	return "Connect the project again with a fresh token to restore access."
}

// Server defines the settings reviewed before provisioning.
type Server struct{}

// Kind identifies the managed resource.
func (Server) Kind() resource.Kind { return ServerKind }

// Level places this resource at install scope.
func (Server) Level() resource.Level { return resource.LevelOrganization }

// IDPrefix identifies this resource in the store.
func (Server) IDPrefix() string { return "csv" }

// New returns an empty spec.
func (Server) New() proto.Message { return &spec.CloudServerSpec{} }

// CheckName validates the resource name.
func (Server) CheckName(name string) error {
	return resource.CheckLabel("cloud server", name, "web-1")
}

// Validate checks the shape of the desired spec.
func (Server) Validate(m proto.Message) error {
	s, ok := m.(*spec.CloudServerSpec)
	if ok && (s.GetProvider() == DigitalOcean || s.GetProvider() == Vultr) {
		if s.GetLocation() == "" || s.GetServerType() == "" || s.GetImage() == "" || s.GetConnectionRevision() <= 0 {
			return errors.New("choose a region, size and image from the connected account")
		}
		return resource.CheckLabels(s.GetLabels())
	}
	if !ok || s.GetProvider() != Hetzner || s.GetLocation() == "" || s.GetServerType() == "" ||
		s.GetImage() == "" || s.GetConnectionRevision() <= 0 {
		return errors.New("choose a location, type and image from the connected Hetzner project")
	}
	return resource.CheckLabels(s.GetLabels())
}

// ActsElsewhere gives the supported way to change this resource again.
func (Server) ActsElsewhere(_, _ proto.Message) string {
	return "To remove a provisioned server, review a server removal plan. Deleted disks cannot be recovered."
}

// Entry defines the provider entry for a fleet domain.
type Entry struct{}

// Kind identifies the managed resource.
func (Entry) Kind() resource.Kind { return EntryKind }

// Level places this resource at install scope.
func (Entry) Level() resource.Level { return resource.LevelOrganization }

// IDPrefix identifies this resource in the store.
func (Entry) IDPrefix() string { return "fen" }

// New returns an empty spec.
func (Entry) New() proto.Message { return &spec.FleetEntry{} }

// CheckName validates the resource name.
func (Entry) CheckName(name string) error {
	if dnsprovider.Zone(name) != name || name == "" {
		return errors.New("choose an existing fleet domain by its full name")
	}
	return nil
}

// Validate checks the shape of the desired spec.
func (Entry) Validate(m proto.Message) error {
	e, ok := m.(*spec.FleetEntry)
	if ok && e.GetProvider() == DigitalOcean && e.GetFloatingIp() && e.GetLoadBalancerType() == "" && e.GetLocation() != "" && e.GetPool() != "" && e.GetConnectionRevision() > 0 {
		return resource.CheckLabels(map[string]string{"pool": e.GetPool()})
	}
	if !ok || e.GetProvider() != Hetzner || e.GetLocation() == "" || e.GetPool() == "" ||
		e.GetConnectionRevision() <= 0 || !e.GetFloatingIp() && e.GetLoadBalancerType() == "" {
		return errors.New("choose a location, pool and entry type from the connected Hetzner project")
	}
	return resource.CheckLabels(map[string]string{"pool": e.GetPool()})
}

// ActsElsewhere gives the supported way to change this resource again.
func (Entry) ActsElsewhere(_, _ proto.Message) string {
	return "Review a new entry plan to change where the domain points."
}
