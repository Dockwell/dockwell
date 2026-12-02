// SPDX-License-Identifier: AGPL-3.0-only

package cli

import (
	"errors"
	"io/fs"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/dockwell/dockwell/internal/agent/hosttool"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/ingress/caddy"
	"github.com/dockwell/dockwell/internal/ingress/fleetaddr"
)

func newFleetCleanupCmd(stdio IO, g *globalFlags) *cobra.Command {
	var parent bool
	cmd := &cobra.Command{
		Use: "cleanup-fleet-ingress", Hidden: true, Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir, err := g.dir(stdio)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			tools := &hosttool.Runner{}
			if err := removeFleetIngress(cmd, stdio, dir.Ingress(), tools); err != nil {
				return err
			}
			if parent {
				return caddy.RemoveEmptyParent(ctx, tools)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&parent, "remove-parent", false, "remove the empty proxy cgroup")
	return cmd
}

func removeFleetIngress(cmd *cobra.Command, stdio IO, dir string, tools *hosttool.Runner) error {
	root, err := os.OpenRoot(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return err
	}
	hasState := false
	for _, entry := range entries {
		hasState = hasState || strings.HasPrefix(entry.Name(), "fleet-retired-")
	}
	for _, path := range []string{"fleet.json", "fleet-stamps.json", "fleet-fence.json", "fleet-cutover-pending", "boot/serving"} {
		_, err := root.Stat(path)
		if err == nil {
			hasState = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if !hasState {
		return nil
	}
	socket, err := docker.SocketFrom(stdio.Getenv)
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	client := docker.New(socket)
	proxy := &caddy.Caddy{Dir: dir, Runtime: &caddy.Container{Client: client, Dir: dir}}
	routes, err := proxy.Routes(ctx)
	if err != nil {
		return err
	}
	for i := range routes {
		if routes[i].Balance != nil {
			if err := proxy.DeleteRoute(ctx, routes[i].ID); err != nil {
				return err
			}
		}
	}
	st, err := proxy.Status(ctx)
	if err != nil {
		return err
	}
	if st.Running {
		if err := proxy.CheckpointFleetConfig(ctx); err != nil {
			return err
		}
	}
	k := &fleetaddr.Kernel{Client: client, Tools: tools, Dir: dir}
	if err := k.Uninstall(ctx); err != nil {
		return err
	}
	if err := root.RemoveAll("boot/serving"); err != nil {
		return err
	}
	for _, path := range []string{"fleet.json", "fleet-cutover-pending"} {
		if err := root.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "fleet-retired-") {
			if err := root.Remove(entry.Name()); err != nil {
				return err
			}
		}
	}
	return nil
}
