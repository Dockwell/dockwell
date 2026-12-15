// SPDX-License-Identifier: AGPL-3.0-only

package docker

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"
)

// Network is a network as the engine reports it.
type Network struct {
	ID       string `json:"Id"`
	Name     string `json:"Name"`
	Scope    string
	Created  time.Time
	Driver   string `json:"Driver"`
	Internal bool   `json:"Internal"`
	// EnableIPv6 is true for a network that gives its containers IPv6, so
	// Docker publishes their ports over IPv6 itself, not through its proxy.
	EnableIPv6 bool                       `json:"EnableIPv6"`
	Options    map[string]string          `json:"Options"`
	Labels     map[string]string          `json:"Labels"`
	IPAM       IPAM                       `json:"IPAM"`
	Containers map[string]NetworkEndpoint `json:"Containers"`
}

// NetworkEndpoint is an attachment reported by network inspect.
type NetworkEndpoint struct {
	Name        string
	IPv4Address string
	IPv6Address string
	// EndpointID and MacAddress say which of the container's interfaces it is.
	EndpointID string
	MacAddress string
}

// IPAM is how a network gives out addresses.
type IPAM struct {
	Config []IPAMConfig `json:"Config,omitempty"`
}

// IPAMConfig is a subnet of a network, as the engine takes and reports it.
type IPAMConfig struct {
	Subnet  string `json:"Subnet,omitempty"`
	Gateway string `json:"Gateway,omitempty"`
}

// NetworkCreate is the body of a network create.
type NetworkCreate struct {
	Name       string            `json:"Name"`
	Driver     string            `json:"Driver,omitempty"`
	Internal   bool              `json:"Internal,omitempty"`
	EnableIPv6 *bool             `json:"EnableIPv6,omitempty"`
	Options    map[string]string `json:"Options,omitempty"`
	Labels     map[string]string `json:"Labels,omitempty"`
	// IPAM configures its subnet. Unset, the engine picks one that is free
	// on the server.
	IPAM *IPAM `json:"IPAM,omitempty"`
	// CheckDuplicate refuses a name in use, which engines before API 1.44
	// would otherwise allow.
	CheckDuplicate bool `json:"CheckDuplicate,omitempty"`
}

// InspectNetwork returns a network by its ID; a missing one is an error
// that IsNotFound reports. The engine takes any reference here, so to find
// a network by name, use NetworkNamed.
func (c *Client) InspectNetwork(ctx context.Context, id string) (*Network, error) {
	var out Network
	if err := c.do(ctx, http.MethodGet, "/networks/"+esc(id), nil, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// NetworkNamed returns the network of exactly this name; none is an error
// that IsNotFound reports. Act on its ID from then on. The engine takes a
// reference as a full ID, then an exact name, then a prefix of one ID, so
// a network answering to another name means none has this one.
func (c *Client) NetworkNamed(ctx context.Context, name string) (*Network, error) {
	n, err := c.InspectNetwork(ctx, name)
	if err == nil && n.Name != name {
		return nil, &Error{Status: http.StatusNotFound, Message: "network " + name + " not found"}
	}
	return n, err
}

// ListNetworks lists every network on the engine. A list leaves out the
// containers on each, as the engine has it, so ask InspectNetwork for those.
func (c *Client) ListNetworks(ctx context.Context) ([]Network, error) {
	var out []Network
	if err := c.do(ctx, http.MethodGet, "/networks", nil, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ListCleanupNetworks reads a byte-bounded network inventory for cleanup.
func (c *Client) ListCleanupNetworks(ctx context.Context, maxRows int) ([]Network, error) {
	var out []Network
	if err := c.boundedJSON(ctx, http.MethodGet, "/networks", nil, &out); err != nil {
		return nil, err
	}
	if len(out) > maxRows {
		return nil, errors.New("there are too many Docker networks to review")
	}
	return out, nil
}

// CreateNetwork creates a network, and returns its ID.
func (c *Client) CreateNetwork(ctx context.Context, n *NetworkCreate) (string, error) {
	n.CheckDuplicate = !c.AtLeast("1.44")
	var out struct {
		ID string `json:"Id"`
	}
	if err := c.do(ctx, http.MethodPost, "/networks/create", nil, n, &out); err != nil {
		return "", err
	}
	return out.ID, nil
}

// RemoveNetwork removes a network. One a container is on is refused,
// which IsConflict or a 403 from older engines reports.
func (c *Client) RemoveNetwork(ctx context.Context, name string) error {
	return c.do(ctx, http.MethodDelete, "/networks/"+esc(name), nil, nil, nil)
}

// MatchesReviewedNetwork identifies a possibly ID-keyed endpoint of the reviewed network.
func MatchesReviewedNetwork(key, endpointID, name, id string) bool {
	return key == name || key == id || endpointID == id
}

// NetworkEndpoint finds an endpoint keyed by name or by its reviewed full ID.
func (c *Container) NetworkEndpoint(name, id string) *EndpointSettings {
	if ep := c.NetworkSettings.Networks[name]; ep != nil {
		return ep
	}
	return c.NetworkSettings.Networks[id]
}

// LabelStorageCreation marks a create-only step's object for safe retries.
const LabelStorageCreation = OwnPrefix + "storage-creation"

// LabelPreviewStorageIdentity records a preview volume's generation identity
// ("<environment_id>:<generation>:<volume_id>") on its Docker volume (ADR 0139).
const LabelPreviewStorageIdentity = OwnPrefix + "preview-storage-identity"

// PreviewStorageIdentity formats the engine-written storage identity for a
// preview generation's volume.
func PreviewStorageIdentity(environmentID string, generation uint32, volumeID string) string {
	return environmentID + ":" + strconv.FormatUint(uint64(generation), 10) + ":" + volumeID
}
