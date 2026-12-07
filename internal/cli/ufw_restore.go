// SPDX-License-Identifier: AGPL-3.0-only

package cli

import (
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/dockwell/dockwell/internal/agent"
)

func newUFWRollbackCmd(stdio IO, g *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use: "restore-ufw", Hidden: true, Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir, err := g.dir(stdio)
			if err != nil {
				return err
			}
			return agent.RestoreUFWForUninstall(cmd.Context(), filepath.Join(dir.Agent(), "access"))
		},
	}
}
