// SPDX-License-Identifier: AGPL-3.0-only

package provision

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

// Addresses is the provider side of a reserved IPv4 entry (ADR 0148).
// Actions are followed separately so that the create's IP is durable first.
type Addresses interface {
	CreateAddress(context.Context, string) (ip, action string, err error)
	Address(context.Context, string) (Address, error)
	Addresses(context.Context) ([]Address, error)
	Room(context.Context, string) (AddressRoom, error)
	Assign(context.Context, string, string) (string, error)
	Unassign(context.Context, string) (string, error)
	DeleteAddress(context.Context, string) error
	Wait(context.Context, string) error
}

// Address identifies the provider server by ID, empty only for an explicit null.
type Address struct {
	IP, Region, Droplet string
	Locked              bool
}

// AddressRoom is a single observation of all three sources of occupancy.
type AddressRoom struct {
	Busy  map[string]bool
	BYOIP bool
}

func (r AddressRoom) free(id string) bool {
	return id != "" && r.Busy != nil && !r.BYOIP && !r.Busy[id]
}

var errAddressRead = errors.New("DigitalOcean didn't return a complete reserved IP record")

type doAddress struct {
	IP      string
	Region  struct{ Slug string }
	Locked  *bool
	Droplet json.RawMessage
}

func dropletID(raw json.RawMessage) (string, error) {
	if string(raw) == "null" {
		return "", nil
	}
	var d struct{ ID int64 }
	if json.Unmarshal(raw, &d) != nil || d.ID <= 0 {
		return "", errAddressRead
	}
	return providerID(d.ID), nil
}

func validIPv4(ip string) bool {
	a, err := netip.ParseAddr(ip)
	return err == nil && a.Is4()
}

func (a doAddress) read() (Address, error) {
	if !validIPv4(a.IP) || a.Region.Slug == "" || a.Locked == nil {
		return Address{}, errAddressRead
	}
	id, err := dropletID(a.Droplet)
	return Address{IP: a.IP, Region: a.Region.Slug, Droplet: id, Locked: *a.Locked}, err
}

func (d *digitalOcean) CreateAddress(ctx context.Context, holder string) (string, string, error) {
	id, err := strconv.ParseInt(holder, 10, 64)
	if err != nil || id <= 0 {
		return "", "", errAddressRead
	}
	var out struct {
		Reserved doAddress `json:"reserved_ip"`
		Links    struct{ Actions []struct{ ID int64 } }
	}
	// Droplet-create refusals do not apply here. Any answer other than a
	// documented create with an IP leaves the receipt open for review.
	if err := d.call(ctx, doCall{method: http.MethodPost, path: "/reserved_ips", input: map[string]int64{"droplet_id": id}, want: http.StatusAccepted}, &out); err != nil {
		return "", "", err
	}
	if !validIPv4(out.Reserved.IP) {
		return "", "", errAddressRead
	}
	if len(out.Links.Actions) != 1 || out.Links.Actions[0].ID <= 0 {
		return out.Reserved.IP, "", errAddressRead
	}
	return out.Reserved.IP, providerID(out.Links.Actions[0].ID), nil
}

func (d *digitalOcean) Address(ctx context.Context, ip string) (Address, error) {
	if !validIPv4(ip) {
		return Address{}, errAddressRead
	}
	var out struct {
		Reserved doAddress `json:"reserved_ip"`
	}
	if err := d.call(ctx, doCall{method: http.MethodGet, path: "/reserved_ips/" + ip, want: http.StatusOK}, &out); err != nil {
		return Address{}, err
	}
	if out.Reserved.IP != ip {
		return Address{}, errAddressRead
	}
	return out.Reserved.read()
}

func (d *digitalOcean) Addresses(ctx context.Context) ([]Address, error) {
	rows, err := doList[doAddress](ctx, d, "/reserved_ips", "reserved_ips", nil, false)
	if err != nil {
		return nil, err
	}
	var out []Address
	for _, row := range rows {
		a, err := row.read()
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

func (d *digitalOcean) Room(ctx context.Context, region string) (AddressRoom, error) {
	v4, err := d.Addresses(ctx)
	if err != nil {
		return AddressRoom{}, err
	}
	room := AddressRoom{Busy: map[string]bool{}}
	for _, a := range v4 {
		if a.Droplet != "" {
			room.Busy[a.Droplet] = true
		}
	}
	v6, err := doList[struct{ Droplet json.RawMessage }](ctx, d, "/reserved_ipv6", "reserved_ipv6s", nil, false)
	if err != nil {
		return AddressRoom{}, err
	}
	for _, a := range v6 {
		id, err := dropletID(a.Droplet)
		if err != nil {
			return AddressRoom{}, err
		}
		if id != "" {
			room.Busy[id] = true
		}
	}
	prefixes, err := doList[struct{ UUID string }](ctx, d, "/byoip_prefixes", "byoip_prefixes", nil, false)
	if err != nil {
		return AddressRoom{}, err
	}
	for _, prefix := range prefixes {
		if prefix.UUID == "" || strings.ContainsAny(prefix.UUID, "./") {
			return AddressRoom{}, errAddressRead
		}
		allocations, err := doList[struct{ Region string }](ctx, d, "/byoip_prefixes/"+url.PathEscape(prefix.UUID)+"/ips", "ips", nil, false)
		if err != nil {
			return AddressRoom{}, err
		}
		for _, a := range allocations {
			if a.Region == "" {
				return AddressRoom{}, errAddressRead
			}
			if a.Region == region {
				room.BYOIP = true
			}
		}
	}
	return room, nil
}

func (d *digitalOcean) addressAction(ctx context.Context, ip string, input map[string]any) (string, error) {
	if !validIPv4(ip) {
		return "", errAddressRead
	}
	var out struct{ Action struct{ ID int64 } }
	if err := d.call(ctx, doCall{method: http.MethodPost, path: "/reserved_ips/" + ip + "/actions", input: input, want: http.StatusCreated}, &out); err != nil {
		return "", err
	}
	if out.Action.ID <= 0 {
		return "", errAddressRead
	}
	return providerID(out.Action.ID), nil
}

func (d *digitalOcean) Assign(ctx context.Context, ip, holder string) (string, error) {
	id, err := strconv.ParseInt(holder, 10, 64)
	if err != nil || id <= 0 {
		return "", errAddressRead
	}
	return d.addressAction(ctx, ip, map[string]any{"type": "assign", "droplet_id": id})
}

func (d *digitalOcean) Unassign(ctx context.Context, ip string) (string, error) {
	return d.addressAction(ctx, ip, map[string]any{"type": "unassign"})
}

func (d *digitalOcean) DeleteAddress(ctx context.Context, ip string) error {
	if !validIPv4(ip) {
		return errAddressRead
	}
	return d.call(ctx, doCall{method: http.MethodDelete, path: "/reserved_ips/" + ip, want: http.StatusNoContent}, nil)
}
