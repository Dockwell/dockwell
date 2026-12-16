// SPDX-License-Identifier: AGPL-3.0-only

package docker

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
)

// NewestTested tracks the newest Engine exercised in the real Docker job.
const NewestTested = 29

// StorageMoves are unsupported upgrade paths. Engine 29 keeps the classic
// store on an existing overlay2 installation but drops the legacy drivers.
var StorageMoves = []struct {
	Major  int
	Driver string
}{
	{25, "devicemapper"}, {25, "aufs"}, {29, "overlay"},
}

// Major reads the leading component of a Docker release.
func Major(v string) int {
	n, _, _ := strings.Cut(v, ".")
	i, _ := strconv.Atoi(n)
	return i
}

// Snapshotter identifies the image store reported by the daemon.
func (i *Info) Snapshotter() string {
	for _, p := range i.DriverStatus {
		if len(p) == 2 && p[0] == "driver-type" {
			return p[1]
		}
	}
	return ""
}

// CheckStorage refuses known incompatible transitions before installing.
func (i *Info) CheckStorage(from, to string) error {
	for _, m := range StorageMoves {
		if Major(from) < m.Major && Major(to) >= m.Major && m.Driver == i.Driver {
			return errors.New("the Docker engine would change the " + i.Driver + " storage driver. Migrate the data before upgrading")
		}
	}
	if i.Driver == "" {
		return errors.New("the Docker engine did not report its storage driver. Check docker info and plan again")
	}
	return nil
}

// UpgradeInfo renegotiates the API on every read, including after a restart.
func (c *Client) UpgradeInfo(ctx context.Context) (*Info, string, error) {
	if err := c.Ping(ctx); err != nil {
		return nil, "", err
	}
	var v struct {
		Version    string
		Platform   struct{ Name string }
		Components []struct{ Name string }
	}
	if err := c.raw(ctx, http.MethodGet, "/version", nil, nil, &v); err != nil {
		return nil, "", err
	}
	for _, component := range v.Components {
		if strings.Contains(strings.ToLower(component.Name), "podman") {
			return nil, "", errors.New("the engine named Podman answers on Docker's socket. Use Podman's package manager instead")
		}
	}
	i, err := c.Info(ctx)
	if err != nil {
		return nil, "", err
	}
	switch {
	case i.Rootless():
		return nil, "", errors.New("the Docker engine runs rootless. Upgrade it from its own account")
	case strings.Contains(i.OperatingSystem+v.Platform.Name, "Docker Desktop"):
		return nil, "", errors.New("this installation of Docker Desktop manages this engine. Upgrade it in Docker Desktop")
	case i.Swarm.Nodes > 0 || (i.Swarm.LocalNodeState != "" && i.Swarm.LocalNodeState != "inactive"):
		return nil, "", errors.New("the Docker engine is part of a Swarm. Drain the node and upgrade it by hand")
	}
	return i, v.Version, nil
}

// EngineResponds requires the unversioned daemon ping to succeed.
func (c *Client) EngineResponds(ctx context.Context) error {
	return c.raw(ctx, http.MethodGet, "/_ping", nil, nil, nil)
}
