// SPDX-License-Identifier: AGPL-3.0-only

// Package provision runs install-wide provider operations on the control plane.
package provision

import (
	"context"
	"errors"
	"net/netip"
)

// Hetzner is the provider name used by Dockwell's API.
const Hetzner = "hetzner"

// ErrMissing is a resource the connected project cannot find.
var ErrMissing = errors.New("the resource is missing at Hetzner")

// Price holds the gross rates Hetzner quotes for one location.
type Price struct {
	Location, Monthly, Hourly, Currency string
}

// Choice is one available item in a provider catalog.
type Choice struct {
	Name, Label, Architecture string
	Prices                    []Price
	Locations                 []string
}

// Catalog is a project's location, capacity and key choices.
type Catalog struct {
	Locations, Types, Images, Keys, Balancers []Choice
	Floating                                  []Price
}

// ServerSpec is the reviewed input for creating a server.
type ServerSpec struct {
	Name, Location, Type, Image, SSHKey, UserData string
	Owner                                         string
	Labels                                        map[string]string
}

// Asset is a provider resource and the marker Dockwell uses to identify it.
type Asset struct {
	ID         int64
	Name       string
	Owner      string
	Address    netip.Addr
	IPv6       netip.Addr
	IPv6Prefix netip.Prefix
	Status     string
	Region     string
}

// EntrySpec describes the entry requested from the provider.
type EntrySpec struct {
	Name, Location, Type, Owner string
	Floating                    bool
}

// Entry is a provider load balancer or floating address with its targets.
type Entry struct {
	Asset
	Targets []int64
}

// Provider performs the cloud operations the control plane needs.
type Provider interface {
	Check(context.Context) error
	Catalog(context.Context) (Catalog, error)
	CreateServer(context.Context, ServerSpec) (Asset, int64, error)
	Server(context.Context, int64) (Asset, error)
	ServerNameTaken(context.Context, string) (bool, error)
	FindServer(context.Context, string) (Asset, error)
	DeleteServer(context.Context, int64) (int64, error)
	Wait(context.Context, int64) error
	CreateEntry(context.Context, EntrySpec) (Entry, int64, error)
	Entry(context.Context, int64, bool) (Entry, error)
	FindEntry(context.Context, string, bool) (Entry, error)
	SetTarget(context.Context, int64, int64, bool, bool) (int64, error)
	DeleteEntry(context.Context, int64, bool) (int64, error)
}
