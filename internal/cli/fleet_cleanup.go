// SPDX-License-Identifier: AGPL-3.0-only

package cli

import (
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/dockwell/dockwell/internal/agent/hosttool"
	"github.com/dockwell/dockwell/internal/agent/mesh"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/ingress"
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
			socket, err := docker.SocketFrom(stdio.Getenv)
			if err != nil {
				return err
			}
			d := dir.Ingress()
			client := docker.New(socket)
			m := &ingress.Manager{
				Dir:         d,
				Proxy:       &caddy.Caddy{Dir: d, Runtime: &caddy.Container{Client: client, Dir: d}},
				FleetKernel: &fleetaddr.Kernel{Client: client, Tools: tools, Dir: d},
			}
			private := &mesh.Manager{Dir: filepath.Join(dir.Agent(), "mesh"), Docker: client, Tools: tools}
			if err := private.WithdrawFleetIngress(ctx); err != nil {
				return err
			}
			if err := m.ForgetFleet(ctx); err != nil {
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
