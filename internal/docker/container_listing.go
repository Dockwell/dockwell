// SPDX-License-Identifier: AGPL-3.0-only

package docker

import (
	"context"
	"encoding/json"
)

// ContainerListing holds the fields the server's container list shows.
type ContainerListing struct {
	ID      string            `json:"Id"`
	Names   []string          `json:"Names"`
	Image   string            `json:"Image"`
	Created int64             `json:"Created"`
	State   string            `json:"State"`
	Status  string            `json:"Status"`
	Ports   []SummaryPort     `json:"Ports"`
	Mounts  []MountPoint      `json:"Mounts"`
	Labels  containerListTags `json:"Labels"`
}

type containerListTags struct {
	Project    string      `json:"com.docker.compose.project,case:strict"`
	Service    string      `json:"com.docker.compose.service,case:strict"`
	OneOff     string      `json:"com.docker.compose.oneoff,case:strict"`
	Ingress    listedLabel `json:"dev.dockwell.ingress,case:strict"`
	VolumeTool listedLabel `json:"dev.dockwell.volume-tool,case:strict"`
	Drill      listedLabel `json:"dev.dockwell.drill,case:strict"`
	Copy       listedLabel `json:"dev.dockwell.database-copy,case:strict"`
	Probe      listedLabel `json:"dev.dockwell.probe,case:strict"`
}

// A helper label counts as present even when its value is empty.
type listedLabel struct {
	value   string
	present bool
}

func (l *listedLabel) UnmarshalJSON(raw []byte) error {
	*l = listedLabel{present: true}
	return json.Unmarshal(raw, &l.value)
}

// Ingress reports the kind of Dockwell ingress, if the container runs one.
func (s *ContainerListing) Ingress() (string, bool) {
	return s.Labels.Ingress.value, s.Labels.Ingress.present
}

// IsHelper reports whether the container exists only to run a Dockwell operation.
func (s *ContainerListing) IsHelper() bool {
	l := &s.Labels
	return l.VolumeTool.present || l.Drill.present || l.Copy.present || l.Probe.present
}

// EachContainerListing visits the containers Docker lists, applying any adoption.
// The entry and its slices are scratch space valid only during the callback.
func (c *Client) EachContainerListing(ctx context.Context, filters map[string][]string, each func(*ContainerListing) error) error {
	taken := c.Adopted.snapshot()
	var row ContainerListing
	return readContainerList(ctx, c, filters, false, func() *ContainerListing {
		row = ContainerListing{
			Names: reuseListSlice(row.Names), Ports: reuseListSlice(row.Ports), Mounts: reuseListSlice(row.Mounts),
		}
		return &row
	}, func(s *ContainerListing) error {
		if t, ok := taken[s.ID]; ok {
			s.Labels.Project, s.Labels.Service, s.Labels.OneOff = t.Project, t.Service, "False"
		}
		return each(s)
	})
}

func reuseListSlice[T any](s []T) []T {
	// A large published port range or mount list need not stay in scratch.
	if cap(s) > 64 {
		return nil
	}
	clear(s[:cap(s)])
	return s[:0]
}
