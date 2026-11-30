// SPDX-License-Identifier: AGPL-3.0-only

package backup

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/resource/volume"
)

// FleetVolume identifies a managed volume in the environment. Both agents
// check the Docker labels and require a plain local volume.
func (r *Runner) FleetVolume(ctx context.Context, environment, key string) (*docker.Volume, error) {
	name := docker.ScopedName(docker.Project(environment), key)
	v, err := r.source4Move(ctx, name)
	if err != nil {
		return nil, err
	}
	if v == nil {
		return nil, fmt.Errorf("the managed volume %s is missing. Check its deployment", key)
	}
	if v.Driver != "local" || len(v.Options) != 0 {
		return nil, fmt.Errorf("the volume %s uses separate storage. Move it with its storage provider", key)
	}
	return v, nil
}

// MeasureFleetVolume measures the unpacked data using the isolated volume helper.
func (r *Runner) MeasureFleetVolume(ctx context.Context, name string) (int64, error) {
	stats, err := r.tool(ctx, volume.Target{Name: name, Key: name}, "measure", docker.Streams{})
	return stats.Bytes, err
}

// ExportFleetVolume reads the volume without granting the helper network access.
func (r *Runner) ExportFleetVolume(ctx context.Context, name string, w io.Writer, final bool) (int64, error) {
	if final {
		if err := r.fleetVolumeIdle(ctx, name); err != nil {
			return 0, err
		}
	}
	stats, err := r.tool(ctx, volume.Target{Name: name, Key: name}, "pack", docker.Streams{Stdout: w})
	if err == nil && final && stats.Changed > 0 {
		err = errors.New("the source volume changed after stopping the service. Check what else writes to it")
	}
	return stats.Bytes, err
}

// ImportFleetVolume unpacks a verified archive in an unused managed volume.
func (r *Runner) ImportFleetVolume(ctx context.Context, name string, src io.Reader) error {
	if err := r.fleetVolumeIdle(ctx, name); err != nil {
		return err
	}
	_, err := r.tool(ctx, volume.Target{Name: name, Key: name}, "unpack", docker.Streams{Stdin: src})
	return err
}

func (r *Runner) fleetVolumeIdle(ctx context.Context, name string) error {
	users, err := r.Client.ListContainers(ctx, map[string][]string{"volume": {name}})
	if err == nil && len(users) != 0 {
		return fmt.Errorf("a container still mounts %s. Remove the attachment before copying", name)
	}
	return err
}
