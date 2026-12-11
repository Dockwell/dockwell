// SPDX-License-Identifier: AGPL-3.0-only

package cli

import (
	"fmt"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/dockwell/dockwell/internal/agent/mesh"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/docker"
)

func newAgentDisarmFailoverCmd(stdio IO, g *globalFlags) *cobra.Command {
	var databaseID string
	var stopPrimary bool
	cmd := &cobra.Command{
		Use:   "disarm-failover",
		Short: "Release local automatic-failover write leases when the control plane cannot be reached",
		Long: "Releases local automatic database failover leases stored on this server without contacting the control plane (ADR 0137).\n\n" +
			"Standbys and already-fenced or stopped primaries release safely at once while keeping generation and fence records intact. " +
			"Live running primaries are refused unless --stop-primary is passed, which stops the primary container first (keeping its data volume and restart=no) so two writable primaries can never occur.",
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir, err := g.dir(stdio)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			var client *docker.Client
			if socket, serr := docker.SocketFrom(stdio.Getenv); serr == nil {
				client = docker.New(socket)
			}
			replicas := &database.ReplicaRuntime{
				Client:   client,
				FenceDir: filepath.Join(dir.Agent(), "postgres-fences"),
			}
			leases, err := database.NewFailoverLeaseManager(filepath.Join(dir.Agent(), "db-leases"), replicas)
			if err != nil {
				return err
			}
			leases.Kernel = &mesh.KernelLeaseGuard{
				Tools: hostTools(stdio),
				Fake:  isSet(stdio.Getenv(envTest)),
			}
			results, err := leases.DisarmLocal(ctx, databaseID, stopPrimary)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if len(results) == 0 {
				fmt.Fprintln(out, "No armed automatic database failover leases were found on this server.")
				return nil
			}
			for _, res := range results {
				switch res.Action {
				case "disarmed_standby":
					fmt.Fprintf(out, "Released standby automatic-failover lease for %s (generation and veto records kept).\n", res.Service)
				case "released_fenced_primary":
					fmt.Fprintf(out, "Released local failover lease guard for already-stopped primary %s (kept stopped with its data volume intact; if the control server can reach its replica, automatic failover promotes the replica within a minute or two, otherwise promote the replica or turn failover off when the control server is back).\n", res.Service)
				case "stopped_and_released_primary":
					fmt.Fprintf(out, "Stopped primary %s and released its local failover lease guard (data volume kept, restart policy set to no; if the control server can reach its replica, automatic failover promotes the replica within a minute or two, otherwise promote the replica or turn failover off when the control server is back).\n", res.Service)
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&databaseID, "database", "", "release only one database by service name or ID (default: all on this server)")
	cmd.Flags().BoolVar(&stopPrimary, "stop-primary", false, "stop a live primary container first (keeping its data volume) so its lease can be released safely without the control server")
	return cmd
}
