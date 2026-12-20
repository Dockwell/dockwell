// SPDX-License-Identifier: AGPL-3.0-only

package provision

import (
	"context"
	"errors"
	"strconv"
)

// hetznerServers is Hetzner's Provider seen through Servers, with its IDs as
// decimal text. It sends exactly the requests Provider does (ADR 0146): Hetzner's
// own flow keeps using Provider.
type hetznerServers struct{ p Provider }

func asHetznerServers(p Provider) Servers { return hetznerServers{p} }

func (h hetznerServers) Check(ctx context.Context) (Check, error) {
	return Check{Account: Account{Name: "Hetzner Cloud project"}}, h.p.Check(ctx)
}

func (h hetznerServers) Catalog(ctx context.Context) (Catalog, error) { return h.p.Catalog(ctx) }

func hetznerServer(a Asset) Server {
	return Server{
		ID: providerID(a.ID), Name: a.Name, Status: a.Status, Region: a.Region,
		Address: a.Address, IPv6: a.IPv6, IPv6Prefix: a.IPv6Prefix, Tags: ownerTags(a.Owner),
	}
}

func ownerTags(owner string) []string {
	if owner == "" {
		return nil
	}
	return []string{ownerTag(owner)}
}

func hetznerID(id string) (int64, error) {
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil || n <= 0 {
		return 0, missing{Hetzner}
	}
	return n, nil
}

func (h hetznerServers) CreateServer(ctx context.Context, spec ServerSpec) (Server, string, error) {
	a, action, err := h.p.CreateServer(ctx, spec)
	return hetznerServer(a), providerID(action), err
}

func (h hetznerServers) Server(ctx context.Context, id string) (Server, error) {
	n, err := hetznerID(id)
	if err != nil {
		return Server{}, err
	}
	a, err := h.p.Server(ctx, n)
	return hetznerServer(a), err
}

func (h hetznerServers) ServerNameTaken(ctx context.Context, name string) (bool, error) {
	return h.p.ServerNameTaken(ctx, name)
}

func (h hetznerServers) FindServers(ctx context.Context, owner string) ([]Server, error) {
	a, err := h.p.FindServer(ctx, owner)
	if errors.Is(err, ErrMissing) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return []Server{hetznerServer(a)}, nil
}

func (h hetznerServers) DeleteServer(ctx context.Context, id string) (string, error) {
	n, err := hetznerID(id)
	if err != nil {
		return "", err
	}
	action, err := h.p.DeleteServer(ctx, n)
	return providerID(action), err
}

func (h hetznerServers) Wait(ctx context.Context, action string) error {
	if action == "" {
		return nil
	}
	n, err := strconv.ParseInt(action, 10, 64)
	if err != nil {
		return errors.New("the Hetzner action is unreadable")
	}
	return h.p.Wait(ctx, n)
}

func (hetznerServers) Snapshots(context.Context, string) (int, error) { return -1, nil }
