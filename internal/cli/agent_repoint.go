// SPDX-License-Identifier: AGPL-3.0-only

package cli

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/url"
	"time"

	"github.com/spf13/cobra"

	"github.com/dockwell/dockwell/internal/agent/enroll"
)

func newAgentCmd(stdio IO, g *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "agent",
		Short: "Manage this server's agent",
		Args:  noArgs,
		RunE:  func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	cmd.AddCommand(
		newAgentRepointCmd(stdio, g),
		newAgentDisarmFailoverCmd(stdio, g),
	)
	return cmd
}

// repointProbe bounds reaching the control plane a repoint names.
var repointProbe = 10 * time.Second

func newAgentRepointCmd(stdio IO, g *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "repoint <url>",
		Short: "Point this server's agent at the control plane's new address, after a move or a restore",
		Long: "Takes the address only if what answers there proves it's this install's control plane, with a certificate " +
			"from the CA this server already trusts. The server keeps its identity, and what runs on it.",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 1 {
				return usageError{fmt.Errorf("%s takes the control plane's agent address, such as https://203.0.113.9:7443", cmd.CommandPath())}
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			dir, err := g.dir(stdio)
			if err != nil {
				return err
			}
			id, err := enroll.Load(dir.Agent())
			if errors.Is(err, enroll.ErrNotJoined) {
				return fmt.Errorf("this server hasn't joined a control plane, in %s, so there's nothing to repoint", dir.Agent())
			}
			if err != nil {
				return err
			}
			target, err := url.Parse(args[0])
			if err != nil || target.Scheme != "https" || target.Hostname() == "" {
				return usageError{fmt.Errorf("%q isn't the control plane's agent address. Give it as https://host:7443", args[0])}
			}
			if target.Port() == "" {
				target.Host = net.JoinHostPort(target.Hostname(), "7443")
			}
			if err := proveControlPlane(cmd.Context(), id, target); err != nil {
				return err
			}
			id.SetControlURL(target.String())
			if err := id.Save(dir.Agent()); err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "This server's agent reaches the control plane at %s now.\n", target)
			if restarted := restartService(stdio, dir); restarted != "" {
				fmt.Fprintln(out, restarted)
			} else {
				fmt.Fprintln(out, "Restart Dockwell so the agent connects there: sudo systemctl restart dockwell.")
			}
			return nil
		},
	}
}

// proveControlPlane checks that what answers at target holds a certificate from
// the CA this server trusts, for the host it's reached at.
func proveControlPlane(ctx context.Context, id *enroll.Identity, target *url.URL) error {
	pool := x509.NewCertPool()
	pool.AddCert(id.CA)
	dialer := &tls.Dialer{
		NetDialer: &net.Dialer{Timeout: repointProbe},
		Config:    &tls.Config{MinVersion: tls.VersionTLS13, ServerName: target.Hostname(), RootCAs: pool},
	}
	ctx, cancel := context.WithTimeout(ctx, repointProbe)
	defer cancel()
	conn, err := dialer.DialContext(ctx, "tcp", target.Host)
	if err != nil {
		var unknown x509.UnknownAuthorityError
		var hostname x509.HostnameError
		switch {
		case errors.As(err, &unknown):
			return fmt.Errorf("what answers at %s isn't this install's control plane: its certificate is from another CA. Check the address", target)
		case errors.As(err, &hostname):
			return fmt.Errorf("the control plane at %s doesn't answer for %s. Use the address its servers are given, or start it with --advertise-url naming this one", target, target.Hostname())
		}
		return fmt.Errorf("can't reach the control plane at %s: %w. Check that it runs and that its port is open from this server", target, err)
	}
	return conn.Close()
}
