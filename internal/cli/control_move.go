// SPDX-License-Identifier: AGPL-3.0-only

//go:build !agent

package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/dockwell/dockwell/internal/agent/desired"
	"github.com/dockwell/dockwell/internal/agent/enroll"
	"github.com/dockwell/dockwell/internal/buildinfo"
	"github.com/dockwell/dockwell/internal/control/identity"
	"github.com/dockwell/dockwell/internal/control/settings"
	"github.com/dockwell/dockwell/internal/controlmove"
	"github.com/dockwell/dockwell/internal/datadir"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/seal"
	"github.com/dockwell/dockwell/internal/store"
)

// controlMoveCommands are the control plane's own commands for moving it to
// another machine (ADR 0126), under dockwell control.
func controlMoveCommands(stdio IO, g *globalFlags) []*cobra.Command {
	return []*cobra.Command{newControlMoveCmd(stdio, g), newControlReceiveCmd(stdio, g)}
}

func newControlMoveCmd(stdio IO, g *globalFlags) *cobra.Command {
	var address, panel string
	var yes bool
	cmd := &cobra.Command{
		Use:   "move",
		Short: "Move the control plane to another machine, keeping this server as one of its servers",
		Long: "Shows what moving the control plane to the new machine does, then prints a one-time command to run there. " +
			"The new machine takes the control plane over; this server stops leading and stays as one of its servers, " +
			"with every app, volume, domain and database still placed here.\n\n" +
			"Run it on the control server with sudo. In the panel, it's Move control server under Settings, Control plane.",
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := testMoves(stdio); err != nil {
				return err
			}
			if address == "" {
				return usageError{errors.New("name the new machine with --address, as the servers will reach it, such as --address cp.example.com or --address 203.0.113.9")}
			}
			if panel != "" && panel != controlmove.PanelDNS && panel != controlmove.PanelProxy {
				return usageError{fmt.Errorf("--panel is dns or proxy, not %q", panel)}
			}
			ctx := cmd.Context()
			env, auth, closeDB, err := moveEnv(ctx, stdio, g, "dockwell control move")
			if err != nil {
				return err
			}
			defer closeDB()
			plan, err := controlmove.MakePlan(ctx, env, controlmove.PlanInput{Address: address, Panel: panel})
			if err != nil {
				return usageError{err}
			}
			out := cmd.OutOrStdout()
			printPlan(out, plan)
			if len(plan.Blockers) > 0 {
				return errors.New(plan.Blockers[0])
			}
			if !yes {
				if !stdio.Interactive() {
					return usageError{errors.New("read the plan above, then run this again with --yes to start the move")}
				}
				fmt.Fprint(stdio.Err, "\nStart the move? Type yes: ")
				answer, _ := bufio.NewReader(stdio.In).ReadString('\n')
				if strings.TrimSpace(strings.ToLower(answer)) != "yes" {
					return errors.New("the move didn't start")
				}
			}
			urls, err := auth.JoinURLs(ctx)
			if err != nil {
				return err
			}
			joinURLs := make([]string, 0, len(urls))
			for _, u := range urls {
				joinURLs = append(joinURLs, u.URL)
			}
			started, err := controlmove.Start(ctx, env, controlmove.StartInput{
				PlanInput: controlmove.PlanInput{Address: address, Panel: plan.Panel}, Digest: plan.Digest,
				Actor: actor(), Surface: store.SurfaceCLI, JoinURLs: joinURLs, CAPin: auth.CA().Pin(),
			})
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "\nOn the new machine, as root, install Dockwell and take the control plane over:\n\n  %s\n\n"+
				"Or, where Dockwell is installed already:\n\n  %s\n\n"+
				"Each asks for this ticket, which works once, until %s:\n\n  %s\n\n"+
				"Cancel it with sudo dockwell control move cancel.\n",
				controlmove.InstallCommand(), controlmove.ReceiveCommand(),
				started.Move.ExpiresAt.UTC().Format("15:04 MST on 2 Jan"), started.Ticket)
			return nil
		},
	}
	cmd.Flags().StringVar(&address, "address", "", "the new machine as the servers will reach it: a domain or an IP address, with :port when it isn't 7443")
	cmd.Flags().StringVar(&panel, "panel", "", "how the panel's domain is served on the new machine: dns, by the new machine once the domain points there, or proxy, by a tunnel or proxy you run there")
	cmd.Flags().BoolVar(&yes, "yes", false, "start the move without asking")
	cmd.AddCommand(newControlMoveStatusCmd(stdio, g), newControlMoveCancelCmd(stdio, g), newControlMoveConfirmCmd(stdio, g), newControlMoveUndoCmd(stdio, g))
	return cmd
}

// moveEnv opens the control plane beside this command, for a plan.
func moveEnv(ctx context.Context, stdio IO, g *globalFlags, command string) (controlmove.PlanEnv, *identity.Authority, func(), error) {
	logger, err := g.logger(stdio.Err)
	if err != nil {
		return controlmove.PlanEnv{}, nil, nil, err
	}
	dir, err := g.controlDir(stdio, command)
	if err != nil {
		return controlmove.PlanEnv{}, nil, nil, err
	}
	location, err := g.databaseOf(stdio, dir)
	if err != nil {
		return controlmove.PlanEnv{}, nil, nil, err
	}
	key, db, err := openControl(ctx, dir, location)
	if err != nil {
		return controlmove.PlanEnv{}, nil, nil, err
	}
	closeDB := func() { _ = db.Close() }
	auth, err := identity.Open(ctx, db, key, logger)
	if err != nil {
		closeDB()
		return controlmove.PlanEnv{}, nil, nil, err
	}
	agentURL, err := auth.AgentURL(ctx)
	if err != nil {
		closeDB()
		return controlmove.PlanEnv{}, nil, nil, err
	}
	panel, err := settings.PanelSetting(ctx, db)
	if err != nil {
		closeDB()
		return controlmove.PlanEnv{}, nil, nil, err
	}
	addr, _, _ := loadPanelAddress(ctx, db)
	if panel.Domain == "" && addr.Domain != "" {
		panel = settings.PanelSet{Domain: addr.Domain, BehindProxy: addr.BehindProxy}
	}
	var own string
	if self, err := enroll.Load(dir.Agent()); err == nil {
		own = self.ServerID
	}
	return controlmove.PlanEnv{
		DB: db, Install: auth.InstallID(), ControlServer: own, AgentURL: agentURL,
		PanelDomain: panel.Domain, PanelBehindProxy: panel.BehindProxy, Now: time.Now, ControlDir: dir.Control(),
		// A command beside the control plane can't see which agents are connected:
		// each server that isn't reached by DNS is planned as needing a command,
		// and the move tells those that are connected anyway.
	}, auth, closeDB, nil
}

func printPlan(w io.Writer, p controlmove.Plan) {
	fmt.Fprintf(w, "Moving the control plane to %s\n\n", p.Address)
	for i, s := range p.Steps {
		fmt.Fprintf(w, "  %d. %s.\n", i+1, s)
	}
	if len(p.Servers) > 0 {
		fmt.Fprintln(w, "\nServers:")
		for _, s := range p.Servers {
			how := map[string]string{
				controlmove.FollowDNS: "follows by DNS", controlmove.FollowTold: "is told the new address",
				controlmove.FollowCommand: "is told the new address if it's connected; otherwise run " + s.RepointCommand + " on it",
				controlmove.FollowOld:     "this server, which stays as a server of the new control plane",
			}[s.Follow]
			fmt.Fprintf(w, "  %s: %s\n", s.Name, how)
		}
	}
	for _, warning := range p.Warnings {
		fmt.Fprintf(w, "\nNote: %s.\n", warning)
	}
	for _, blocker := range p.Blockers {
		fmt.Fprintf(w, "\nCan't start: %s.\n", blocker)
	}
}

func newControlMoveStatusCmd(stdio IO, g *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show where the newest move of the control plane stands",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			out := cmd.OutOrStdout()
			dir, err := g.dir(stdio)
			if err != nil {
				return err
			}
			if pending := controlmove.PendingUndoStatus(dir.Root); pending != "" {
				fmt.Fprintln(out, pending)
				return nil
			}
			if !hasControlPlane(dir) {
				if n, ok := controlmove.LatestNotice(dir.Agent()); ok {
					way := "The move was confirmed, so it can't be undone from here."
					if controlmove.WayBackOpen(dir.Agent(), n.Move) {
						way = fmt.Sprintf("Until it's confirmed, sudo dockwell control move undo takes it back, until %s.", n.WayBackUntil.UTC().Format("2 Jan 2006"))
					}
					fmt.Fprintf(out, "The control plane moved from here to %s on %s. This server runs as one of its servers.\n%s\n",
						n.Address, n.MovedAt.UTC().Format("2 Jan 2006 15:04 MST"), way)
					return nil
				}
				return fmt.Errorf("there's no control plane in %s, and no move of one. Run this on the control server, or pass its --data-dir", dir.Root)
			}
			location, err := g.databaseOf(stdio, dir)
			if err != nil {
				return err
			}
			db, err := openLocalState(cmd.Context(), dir, location)
			if err != nil {
				return err
			}
			defer db.Close()
			var m store.ControlMove
			err = db.View(cmd.Context(), func(tx *store.Tx) error {
				var err error
				m, err = tx.LatestControlMove(cmd.Context())
				return err
			})
			if errors.Is(err, store.ErrNotFound) {
				fmt.Fprintln(out, "The control plane hasn't moved. Move it with sudo dockwell control move --address <new machine>.")
				return nil
			}
			if err != nil {
				return err
			}
			fmt.Fprintln(out, moveWords(m, time.Now()))
			return nil
		},
	}
}

// moveWords says where a move stands, in a sentence or two.
func moveWords(m store.ControlMove, now time.Time) string {
	switch {
	case m.Here() && m.State == store.ControlMoveMoved:
		return fmt.Sprintf("The control plane moved here on %s. Confirm it once your servers are back, in the panel or with sudo dockwell control move confirm; until then, the old control server can undo it.",
			m.MovedAt.UTC().Format("2 Jan 2006 15:04 MST"))
	case m.Here() && m.State == store.ControlMoveConfirmed:
		return fmt.Sprintf("The control plane moved here on %s, and the move was confirmed on %s.", m.MovedAt.UTC().Format("2 Jan 2006"), m.ConfirmedAt.UTC().Format("2 Jan 2006"))
	case m.Here() && m.State == store.ControlMoveCancelled:
		return "This control server committed the undo. You can finish the undo on the original control server with sudo dockwell control move undo."
	case m.State == store.ControlMoveReady && now.Before(m.ExpiresAt):
		return fmt.Sprintf("A move to %s waits for the new machine until %s. Cancel it with sudo dockwell control move cancel.", m.Address, m.ExpiresAt.UTC().Format("15:04 MST"))
	case m.State == store.ControlMoveReady:
		return fmt.Sprintf("The ticket for a move to %s ran out before the new machine used it. Start a new one with sudo dockwell control move.", m.Address)
	case m.State == store.ControlMoveHandingOver:
		return fmt.Sprintf("The control plane is being handed over to %s; this control server takes no changes until it finishes, or it times out within two minutes.", m.Address)
	case m.State == store.ControlMoveMoved, m.State == store.ControlMoveConfirmed:
		return fmt.Sprintf("The control plane moved to %s on %s.", m.Address, m.MovedAt.UTC().Format("2 Jan 2006 15:04 MST"))
	default:
		return fmt.Sprintf("The last move, to %s, was cancelled: %s.", m.Address, strings.TrimSuffix(m.Problem, "."))
	}
}

func newControlMoveCancelCmd(stdio IO, g *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "cancel",
		Short: "Void the ticket of a move that waits for the new machine",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			env, _, closeDB, err := moveEnv(ctx, stdio, g, "dockwell control move cancel")
			if err != nil {
				return err
			}
			defer closeDB()
			cancelled := false
			err = env.DB.Update(ctx, func(tx *store.Tx) error {
				m, err := tx.LatestControlMove(ctx)
				if errors.Is(err, store.ErrNotFound) || err == nil && m.State != store.ControlMoveReady {
					return errors.New("no move waits for the new machine, so there's nothing to cancel")
				}
				if err != nil {
					return err
				}
				if cancelled, err = tx.CancelControlMove(ctx, m.ID, "Cancelled before the new machine used the ticket"); err != nil || !cancelled {
					return err
				}
				return tx.RecordEvent(ctx, store.Event{
					ID: id.New(id.Event), At: time.Now(), Actor: actor(), Surface: store.SurfaceCLI,
					Action: controlmove.ActionCancelled, Subject: m.ID, Target: m.FromServer, Detail: "Cancelled before the new machine used the ticket",
				})
			})
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), "Cancelled the move. Its ticket no longer works.")
			return nil
		},
	}
}

// controlLockBarrier is set by the subprocess tests to pause a real command
// immediately after it acquires the lock.
type controlLockBarrier struct{}

func afterControlLock(ctx context.Context) {
	if pause, ok := ctx.Value(controlLockBarrier{}).(func()); ok {
		pause()
	}
}

func newControlMoveConfirmCmd(stdio IO, g *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "confirm",
		Short: "Confirm the move that brought the control plane here, which ends the way back from the old control server",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			dir, err := g.controlDir(stdio, "dockwell control move confirm")
			if err != nil {
				return err
			}
			location, from := g.databaseOverride(stdio)
			var selection string
			if location == "" {
				location = dir.StateDB()
			} else {
				if !store.IsPostgres(location) && strings.Contains(location, "://") {
					return usageError{fmt.Errorf("%s must be a PostgreSQL URL or a SQLite file path. Use the running control plane's database", from)}
				}
				selection, err = controlmove.LocalStoreSelection(location)
				if err != nil {
					return err
				}
			}
			lock, err := controlmove.LockLocal(dir.Root)
			switch {
			case errors.Is(err, os.ErrNotExist):
				return fmt.Errorf("There's no control plane in %s. Run this on the control server, or pass its --data-dir", dir.Root) //nolint:staticcheck // User-facing sentence case.
			case err != nil:
				return fmt.Errorf("Can't lock the control server's data directory (%w), so you can't confirm the move. Check that you can access %s and try again", err, dir.Root) //nolint:staticcheck // User-facing sentence case.
			case lock == nil:
				err = controlmove.ConfirmOverLocal(ctx, dir.Root, actor(), selection)
			default:
				defer lock.Close()
				afterControlLock(ctx)
				if selection != "" && !store.IsPostgres(location) {
					expected, err := controlmove.LocalStoreSelection(dir.StateDB())
					if err != nil {
						return err
					}
					if selection != expected {
						return errors.New("the SQLite database you selected differs from this data directory's store. Select its state.db or omit the override")
					}
				}
				key, db, err := openControl(ctx, dir, location)
				if err != nil {
					return err
				}
				defer db.Close()
				if _, err := identity.OpenFrozen(ctx, db, key, slog.New(slog.DiscardHandler)); err != nil {
					return err
				}
				if err := controlmove.ConfirmLocal(ctx, db, actor()); err != nil {
					return err
				}
			}
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), "Confirmed the move. The old control server drops the key that undoes it within a minute, or as it next connects.")
			return nil
		},
	}
}

func newControlMoveUndoCmd(stdio IO, g *globalFlags) *cobra.Command {
	var newServerStopped, abandonNewServer bool
	cmd := &cobra.Command{
		Use:   "undo",
		Short: "On the old control server, take the control plane back from a move that isn't confirmed",
		Long: "Takes the control plane back as it was when it moved, under a newer generation. First the new control server is told, " +
			"so it stops leading for good and sends its servers back here; then this server leads again. " +
			"What changed on the new control server since isn't in it.",
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir, err := g.dir(stdio)
			if err != nil {
				return err
			}
			hostname, _ := os.Hostname()
			out := cmd.OutOrStdout()
			cfg := controlmove.UndoConfig{
				Dir: dir, Hostname: hostname, NewServerStopped: newServerStopped,
				Say: func(format string, a ...any) { fmt.Fprintf(out, format+"\n", a...) },
			}
			if abandonNewServer {
				cfg.ReviewAbandonment = func(ctx context.Context, db *store.DB, key *seal.Key, notice controlmove.Notice) (string, error) {
					return reviewUndoRecovery(ctx, dir, db, key, notice, out)
				}
			}
			undone, err := controlmove.Undo(cmd.Context(), cfg)
			if err != nil {
				return err
			}
			if undone.Told < 0 {
				return nil
			}
			fmt.Fprintf(out, "Took the control plane back from %s, as it was on %s. What changed there since isn't here.\n",
				undone.Notice.Address, undone.Notice.MovedAt.UTC().Format("2 Jan 2006 15:04 MST"))
			if restarted := restartService(stdio, dir); restarted != "" {
				fmt.Fprintln(out, restarted)
			} else {
				fmt.Fprintln(out, "Start Dockwell again so it leads: sudo systemctl restart dockwell, or dockwell run.")
			}
			if undone.Abandoned {
				fmt.Fprintln(out, "Run sudo dockwell agent repoint "+undone.AgentURL+" on each surviving server. Give servers whose certificates changed or that joined later a new join ticket.")
			} else {
				fmt.Fprintln(out, "Servers that were offline, or that joined the new control server, need sudo dockwell agent repoint "+undone.AgentURL+" on each.")
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&newServerStopped, "new-server-stopped", false,
		"stage the undo while the new control server is unreachable and retry until it confirms it stopped leading")
	cmd.Flags().BoolVar(&abandonNewServer, "abandon-new-server", false,
		"recover after you permanently destroyed the receiving server's control data and confirmed it with a passkey")
	cmd.MarkFlagsMutuallyExclusive("new-server-stopped", "abandon-new-server")
	return cmd
}

// envReceive holds a move's ticket for dockwell control receive, as the install
// script passes it, off the command line.
const envReceive = "DOCKWELL_RECEIVE"

// envInstalling says the install script runs a command, and starts the service
// itself after.
const envInstalling = "DOCKWELL_INSTALLING"

// receiveTicket reads a move's ticket: from DOCKWELL_RECEIVE, or standard
// input, asking for it at a terminal. It's never on the command line, where
// every user of the machine can read it (ADR 0126).
func receiveTicket(stdio IO) (string, error) {
	if t := strings.TrimSpace(stdio.Getenv(envReceive)); t != "" {
		return t, nil
	}
	in := stdio.In
	if in == nil {
		in = os.Stdin
	}
	if stdio.Interactive() {
		fmt.Fprint(stdio.Err, "Paste the ticket from Move control server: ")
	}
	line, err := bufio.NewReader(io.LimitReader(in, 64<<10)).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	if t := strings.TrimSpace(line); t != "" {
		return t, nil
	}
	return "", usageError{errors.New("no ticket arrived. Paste the ticket from Move control server when asked, or pipe it in")}
}

func newControlReceiveCmd(stdio IO, g *globalFlags) *cobra.Command {
	var oldServerMoved bool
	cmd := &cobra.Command{
		Use:   "receive",
		Short: "Take the control plane over on this machine, with a ticket from Move control server",
		Long: "Asks for the ticket from Move control server, or reads it from standard input, then reaches the old control server, " +
			"which stops taking changes and hands the control plane over, sealed. " +
			"This machine then leads, and the old control server stays as one of its servers. This machine can be behind NAT, " +
			"and Dockwell takes none of its ports 80 and 443 unless the panel's domain is served here and they're free.",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 0 {
				return usageError{fmt.Errorf("%s doesn't take the ticket on the command line, where other users of this machine could read it. Run it alone and paste the ticket when it asks, or pipe it in", cmd.CommandPath())}
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir, err := g.dir(stdio)
			if err != nil {
				return err
			}
			if location, err := g.databaseOf(stdio, dir); err == nil && store.IsPostgres(location) {
				return usageError{errors.New("the control plane is taken over into SQLite, in the data directory; moving it to Postgres isn't supported yet. Unset --database and " + envDatabase)}
			}
			ticket, err := receiveTicket(stdio)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			ctx := cmd.Context()
			if err := testMoves(stdio); err != nil {
				return err
			}
			aside, err := setAsideNewInstall(ctx, stdio, dir, out)
			if err != nil {
				return err
			}
			hostname, _ := os.Hostname()
			got, err := controlmove.Receive(ctx, controlmove.ReceiveConfig{
				Ticket: ticket, Dir: dir, Hostname: hostname, Build: buildinfo.Read(), OldServerMoved: oldServerMoved,
				StopBeforeFinish: isSet(stdio.Getenv(envTest)) && stdio.Getenv(envTestMoveStop) == "before-finish",
				Say:              func(format string, a ...any) { fmt.Fprintf(out, format+"\n", a...) },
			})
			if err != nil {
				// Nothing was taken over, so what was set aside goes back, and the
				// service that ran it starts again.
				aside.putBack(stdio, dir, out, cmd.ErrOrStderr())
				return err
			}
			fmt.Fprintf(out, "This machine is the control server now, leading under generation %d.\n", got.Generation)
			if got.Unproven {
				fmt.Fprintln(out, "It takes no changes until the old control server's own agent reaches it, which shows the move finished there. "+
					"If sudo dockwell role on the old control server prints control instead, it leads again: make a new ticket there, and run this again here, which sets this one aside.")
			}
			switch started := startService(stdio, dir); {
			case started != "":
				fmt.Fprintln(out, started)
			case isSet(stdio.Getenv(envInstalling)):
				// The install script starts the service next.
			default:
				fmt.Fprintln(out, "Start Dockwell so it leads: sudo systemctl enable --now dockwell, or dockwell run.")
			}
			switch {
			case got.Move.PanelDomain != "" && got.Move.Panel == controlmove.PanelProxy:
				fmt.Fprintf(out, "Point the tunnel or proxy for %s at this machine's 127.0.0.1:7600.\n", got.Move.PanelDomain)
			case got.Move.PanelDomain != "":
				fmt.Fprintf(out, "Point %s's DNS at this machine. Until then, the old control server says where the panel went.\n", got.Move.PanelDomain)
			default:
				fmt.Fprintln(out, "The panel answers on this machine's 127.0.0.1:7600, through an SSH tunnel.")
			}
			fmt.Fprintln(out, "Once your servers are back, confirm the move in the panel, under Settings, Control plane.")
			return nil
		},
	}
	cmd.Flags().BoolVar(&oldServerMoved, "old-server-moved", false,
		"finish a move whose answer was lost; this machine then leads once the old control server's own agent reaches it, which shows the move finished")
	return cmd
}

// setAside is what dockwell control receive moved out of the way of the
// control plane it takes over: which control plane, the folders and where they
// went, and whether it stopped the service that ran them.
type setAside struct {
	what    string
	stopped bool
	folders [][2]string
}

// putBack puts what a receive set aside back in place, as nothing was taken
// over, then starts the service it stopped again, and says so. When something
// took the place of a folder meanwhile, all of them stay where they went, and
// the message says where.
func (s *setAside) putBack(stdio IO, dir datadir.Dir, out, errOut io.Writer) {
	if s == nil {
		return
	}
	defer func() {
		if s.stopped {
			if started := startService(stdio, dir); started != "" {
				fmt.Fprintln(out, started)
			}
		}
	}()
	if len(s.folders) == 0 {
		return
	}
	for _, f := range s.folders {
		if _, err := os.Lstat(f[0]); err == nil {
			fmt.Fprintf(errOut, "Left %s set aside, in %s.unused-*, as %s is in its place now.\n", s.what, dir.Control(), f[0])
			return
		}
	}
	for i := len(s.folders) - 1; i >= 0; i-- {
		from, to := s.folders[i][0], s.folders[i][1]
		if err := os.Rename(to, from); err != nil {
			fmt.Fprintf(errOut, "Can't put back %s: %v. Rename %s back to %s, and any other folder beside it, before you start Dockwell.\n", s.what, err, to, from)
			return
		}
	}
	fmt.Fprintf(out, "Put back %s, in %s, as nothing was taken over.\n", s.what, dir.Control())
}

// setAsideNewInstall moves a control plane this machine made at its install,
// with no owner and no other server, out of the way of the one it takes over,
// stopping the service that runs it first. It returns what it set aside, nil
// when there was nothing to.
func setAsideNewInstall(ctx context.Context, stdio IO, dir datadir.Dir, out io.Writer) (*setAside, error) {
	if !hasControlPlane(dir) {
		return nil, nil
	}
	if why := controlmove.StoppedLeading(dir.Control()); why != "" {
		return setAsideStopped(stdio, dir, out, why)
	}
	if !exists(dir.StateDB()) {
		return nil, fmt.Errorf("this machine runs a control plane whose state is kept elsewhere, as in PostgreSQL, with its key in %s. "+
			"A move takes the control plane over into SQLite, in the data directory, on a machine that runs none. Use a new machine", dir.Control())
	}
	db, err := openLocalState(ctx, dir, dir.StateDB())
	if err != nil {
		return nil, err
	}
	var why string
	err = db.View(ctx, func(tx *store.Tx) error {
		if _, err := tx.Owner(ctx); !errors.Is(err, store.ErrNotFound) {
			why = "an owner"
			return err
		}
		servers, err := tx.ListServers(ctx)
		if err != nil {
			return err
		}
		if len(servers) > 1 {
			why = "servers"
			return nil
		}
		held, err := tx.HoldsManagedState(ctx)
		if held {
			why = "services or changes"
		}
		return err
	})
	if err := errors.Join(err, db.Close()); err != nil {
		return nil, err
	}
	if why != "" {
		return nil, fmt.Errorf("this machine already runs a control plane, in %s, with %s, so it can't take another one over. Use a new machine", dir.Control(), why)
	}
	return moveAside(stdio, dir, out, "the empty control plane this machine made at its install")
}

// setAsideStopped sets aside a control plane that doesn't lead here, as one an
// undo took back or one that waits for a proof the old control server never
// gave, with its own server's identity, when nothing was placed on that
// server, so the machine can take a control plane over again (ADR 0126).
func setAsideStopped(stdio IO, dir datadir.Dir, out io.Writer, why string) (*setAside, error) {
	self, err := enroll.Load(dir.Agent())
	switch {
	case errors.Is(err, enroll.ErrNotJoined):
	case err != nil:
		return nil, err
	case !loopbackAddress(self.URL()):
		return nil, fmt.Errorf("this machine's control plane %s, and this machine is a server of the control plane at %s. Take the control plane over on a new machine", why, self.URL())
	default:
		placed, err := desired.Any(dir.Agent())
		if err != nil {
			return nil, err
		}
		if placed {
			return nil, fmt.Errorf("this machine's control plane %s, and its own server holds what was placed on it, so neither is set aside. Use a new machine, or remove %s and %s once nothing in them is needed",
				why, dir.Control(), dir.Agent())
		}
	}
	return moveAside(stdio, dir, out, "the control plane that "+why+", with its own server's identity")
}

// moveAside stops the service, then renames the control plane's folder and
// its agent's beside them, and returns what it set aside. When a rename
// fails, what it renamed goes back.
func moveAside(stdio IO, dir datadir.Dir, out io.Writer, what string) (*setAside, error) {
	aside := &setAside{what: what, stopped: stopService(stdio, dir)}
	suffix := time.Now().UTC().Format("20060102-150405")
	for _, path := range []string{dir.Control(), dir.Agent()} {
		if _, err := os.Stat(path); err != nil {
			continue
		}
		if err := os.Rename(path, path+".unused-"+suffix); err != nil {
			aside.putBack(stdio, dir, out, out)
			return nil, fmt.Errorf("can't set aside %s, in %s: %w", what, path, err)
		}
		aside.folders = append(aside.folders, [2]string{path, path + ".unused-" + suffix})
	}
	fmt.Fprintf(out, "Set aside %s, in %s.unused-%s.\n", what, dir.Control(), suffix)
	return aside, nil
}

// loopbackAddress reports a control plane address on this machine's loopback, as
// the control server's own agent reaches it.
func loopbackAddress(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	if u.Hostname() == "localhost" {
		return true
	}
	ip := net.ParseIP(u.Hostname())
	return ip != nil && ip.IsLoopback()
}

// checkMovedAway refuses to lead a store whose control plane moved to another
// machine, as one restored from a file backup or a snapshot of the machine is,
// and gives back a handover a stop left behind without its folder (ADR 0126).
func checkMovedAway(ctx context.Context, logger *slog.Logger, db *store.DB) error {
	var m store.ControlMove
	err := db.View(ctx, func(tx *store.Tx) (err error) { m, err = tx.FencingControlMove(ctx); return err })
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil
	case err != nil:
		return err
	case m.State == store.ControlMoveHandingOver:
		now := time.Now()
		if err := db.Update(store.ThroughFence(ctx), func(tx *store.Tx) error {
			if _, err := tx.ResetControlMove(ctx, m.ID, now); err != nil {
				return err
			}
			return tx.RecordEvent(ctx, store.Event{
				ID: id.New(id.Event), At: now, Actor: "system", Surface: store.SurfaceAutomatic,
				Action: controlmove.ActionCancelled, Subject: m.ID, Target: m.FromServer,
				Detail: "The control server started again while it handed the control plane over, so it leads again",
			})
		}); err != nil {
			return err
		}
		logger.Warn("this control server stopped while it handed the control plane over, so the move was given back and it leads again", slog.String("move", m.ID))
		return nil
	default:
		return fmt.Errorf("this control plane moved to %s on %s, so it doesn't lead here again: its store came back from before the move, as from a backup of its files or a snapshot of the machine. "+
			"Run this server as a server of the new control plane with sudo dockwell agent repoint %s, or undo the move from the server it moved from",
			m.Address, m.MovedAt.UTC().Format("2 Jan 2006"), m.Address)
	}
}

func stopService(stdio IO, dir datadir.Dir) bool { return runService(stdio, dir, "stop") }

func startService(stdio IO, dir datadir.Dir) string {
	if runService(stdio, dir, "restart") {
		return "Started Dockwell's service."
	}
	return ""
}

// envTestMove sets, in a test, how long a handover waits to finish and how long
// the old control server waits to start again, as "prepare=3s,restart=1s"
// (DOCKWELL_TEST, ADR 0126).
const envTestMove = "DOCKWELL_TEST_MOVE"

// envTestMoveStop stops dockwell control receive before the move finishes, as
// "before-finish", for a test of a handover that doesn't (DOCKWELL_TEST).
const envTestMoveStop = "DOCKWELL_TEST_MOVE_STOP"

// envTestMoveCrash stops the old control server at once after a move's commit is
// durable, as "after-commit", for a test of a crash there (DOCKWELL_TEST).
const envTestMoveCrash = "DOCKWELL_TEST_MOVE_CRASH"

// testMoves takes a test's timing and addresses for moves, under DOCKWELL_TEST
// alone.
func testMoves(stdio IO) error {
	if !isSet(stdio.Getenv(envTest)) {
		return nil
	}
	controlmove.TestAddresses = true
	if stdio.Getenv(envTestMoveCrash) == "after-commit" {
		controlmove.TestCrashAfterCommit = func() {
			fmt.Fprintln(stdio.Err, "stopping at once after the move's commit, as "+envTestMoveCrash+" says")
			os.Exit(3)
		}
	}
	for part := range strings.SplitSeq(stdio.Getenv(envTestMove), ",") {
		if part == "" {
			continue
		}
		name, value, _ := strings.Cut(part, "=")
		d, err := time.ParseDuration(value)
		if err != nil || d <= 0 {
			return usageError{fmt.Errorf("%s=%q has %q, which isn't a duration. Give it as prepare=3s,restart=1s", envTestMove, stdio.Getenv(envTestMove), part)}
		}
		switch name {
		case "prepare":
			controlmove.PrepareTimeout = d
		case "restart":
			controlmove.RestartAfter = d
		case "finish":
			controlmove.FinishTries = d
		case "undo":
			controlmove.UndoRetry = d
		default:
			return usageError{fmt.Errorf("%s names %q, which is none of prepare, restart, finish and undo", envTestMove, name)}
		}
	}
	return nil
}
