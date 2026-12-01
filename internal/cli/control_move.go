// SPDX-License-Identifier: AGPL-3.0-only

//go:build !agent

package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/dockwell/dockwell/internal/agent/enroll"
	"github.com/dockwell/dockwell/internal/buildinfo"
	"github.com/dockwell/dockwell/internal/control/identity"
	"github.com/dockwell/dockwell/internal/control/settings"
	"github.com/dockwell/dockwell/internal/controlmove"
	"github.com/dockwell/dockwell/internal/datadir"
	"github.com/dockwell/dockwell/internal/id"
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
				"The ticket works once, until %s. Cancel it with sudo dockwell control move cancel.\n",
				controlmove.InstallCommand(started.Ticket), controlmove.ReceiveCommand(started.Ticket),
				started.Move.ExpiresAt.UTC().Format("15:04 MST on 2 Jan"))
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
		PanelDomain: panel.Domain, PanelBehindProxy: panel.BehindProxy, Now: time.Now,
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

func newControlMoveConfirmCmd(stdio IO, g *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "confirm",
		Short: "Confirm the move that brought the control plane here, which ends the way back from the old control server",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			env, _, closeDB, err := moveEnv(ctx, stdio, g, "dockwell control move confirm")
			if err != nil {
				return err
			}
			defer closeDB()
			err = env.DB.Update(ctx, func(tx *store.Tx) error {
				m, err := tx.LatestControlMove(ctx)
				if errors.Is(err, store.ErrNotFound) || err == nil && (!m.Here() || m.State != store.ControlMoveMoved) {
					return errors.New("no move that brought the control plane here waits to be confirmed")
				}
				if err != nil {
					return err
				}
				if _, err := tx.ConfirmControlMove(ctx, m.ID, time.Now()); err != nil {
					return err
				}
				return tx.RecordEvent(ctx, store.Event{
					ID: id.New(id.Event), At: time.Now(), Actor: actor(), Surface: store.SurfaceCLI,
					Action: controlmove.ActionConfirmed, Subject: m.ID, Target: m.FromServer,
					Detail: "Confirmed the move; the old control server can't undo it any more",
				})
			})
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), "Confirmed the move. The old control server drops the key that undoes it within a minute, or as it next connects.")
			return nil
		},
	}
}

func newControlMoveUndoCmd(stdio IO, g *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "undo",
		Short: "On the old control server, take the control plane back from a move that isn't confirmed",
		Long: "Takes the control plane back as it was when it moved, under a newer generation, so every server that reaches " +
			"this one again follows it, and none follows the new machine after. What changed on the new control server since isn't in it.",
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir, err := g.dir(stdio)
			if err != nil {
				return err
			}
			hostname, _ := os.Hostname()
			undone, err := controlmove.Undo(cmd.Context(), controlmove.UndoConfig{Dir: dir, Hostname: hostname})
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "Took the control plane back from %s, as it was on %s. What changed there since isn't here.\n",
				undone.Notice.Address, undone.Notice.MovedAt.UTC().Format("2 Jan 2006 15:04 MST"))
			if restarted := restartService(stdio, dir); restarted != "" {
				fmt.Fprintln(out, restarted)
			} else {
				fmt.Fprintln(out, "Start Dockwell again so it leads: sudo systemctl restart dockwell, or dockwell run.")
			}
			if host := hostOfURL(undone.Notice.Address); host != "" && undone.AgentURL != "" && hostOfURL(undone.AgentURL) != host {
				fmt.Fprintf(out, "Servers that moved come back once each reaches this server again. On each, run:\n\n  %s\n\n", controlmove.RepointCommand(undone.AgentURL))
			} else {
				fmt.Fprintf(out, "Point %s back at this server, and the servers follow it.\n", hostOfURL(undone.Notice.Address))
			}
			fmt.Fprintln(out, "The new machine stops leading once a server that reached this one again reaches it. To stop it at once, run sudo systemctl disable --now dockwell there.")
			return nil
		},
	}
}

func newControlReceiveCmd(stdio IO, g *globalFlags) *cobra.Command {
	var oldServerMoved bool
	cmd := &cobra.Command{
		Use:   "receive <ticket>",
		Short: "Take the control plane over on this machine, with a ticket from Move control server",
		Long: "Reaches the old control server, which stops taking changes and hands the control plane over, sealed. " +
			"This machine then leads, and the old control server stays as one of its servers. This machine can be behind NAT, " +
			"and Dockwell takes none of its ports 80 and 443 unless the panel's domain is served here and they're free.",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 1 {
				return usageError{fmt.Errorf("%s takes one ticket. Make one with Move control server on the control server", cmd.CommandPath())}
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			dir, err := g.dir(stdio)
			if err != nil {
				return err
			}
			if location, err := g.databaseOf(stdio, dir); err == nil && store.IsPostgres(location) {
				return usageError{errors.New("the control plane is taken over into SQLite, in the data directory; moving it to Postgres isn't supported yet. Unset --database and " + envDatabase)}
			}
			out := cmd.OutOrStdout()
			ctx := cmd.Context()
			stopped, err := setAsideNewInstall(ctx, stdio, dir, out)
			if err != nil {
				return err
			}
			hostname, _ := os.Hostname()
			if err := testMoves(stdio); err != nil {
				return err
			}
			got, err := controlmove.Receive(ctx, controlmove.ReceiveConfig{
				Ticket: args[0], Dir: dir, Hostname: hostname, Build: buildinfo.Read(), OldServerMoved: oldServerMoved,
				StopBeforeFinish: isSet(stdio.Getenv(envTest)) && stdio.Getenv(envTestMoveStop) == "before-finish",
				Say:              func(format string, a ...any) { fmt.Fprintf(out, format+"\n", a...) },
			})
			if err != nil {
				if stopped {
					_ = startService(stdio, dir)
				}
				return err
			}
			fmt.Fprintf(out, "This machine is the control server now, leading under generation %d.\n", got.Generation)
			if started := startService(stdio, dir); started != "" {
				fmt.Fprintln(out, started)
			} else {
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
		"finish a move whose answer was lost, once sudo dockwell role on the old control server prints agent and this machine's address")
	return cmd
}

// setAsideNewInstall moves a control plane this machine made at its install,
// with no owner and no other server, out of the way of the one it takes over,
// stopping the service that runs it first. It reports whether it stopped one.
func setAsideNewInstall(ctx context.Context, stdio IO, dir datadir.Dir, out io.Writer) (bool, error) {
	if !hasControlPlane(dir) {
		return false, nil
	}
	db, err := openLocalState(ctx, dir, dir.StateDB())
	if err != nil {
		return false, err
	}
	fresh := true
	err = db.View(ctx, func(tx *store.Tx) error {
		if _, err := tx.Owner(ctx); !errors.Is(err, store.ErrNotFound) {
			fresh = false
			return nil
		}
		servers, err := tx.ListServers(ctx)
		if err != nil {
			return err
		}
		fresh = len(servers) <= 1
		return nil
	})
	if err := errors.Join(err, db.Close()); err != nil {
		return false, err
	}
	if !fresh {
		return false, fmt.Errorf("this machine already runs a control plane, in %s, with an owner or servers, so it can't take another one over. Use a new machine", dir.Control())
	}
	stopped := stopService(stdio, dir)
	suffix := time.Now().UTC().Format("20060102-150405")
	for _, path := range []string{dir.Control(), dir.Agent()} {
		if _, err := os.Stat(path); err != nil {
			continue
		}
		if err := os.Rename(path, path+".unused-"+suffix); err != nil {
			return stopped, fmt.Errorf("can't set aside the new control plane this machine made at its install, in %s: %w", path, err)
		}
	}
	fmt.Fprintf(out, "Set aside the empty control plane this machine made at its install, in %s.unused-%s.\n", dir.Control(), suffix)
	return stopped, nil
}

func stopService(stdio IO, dir datadir.Dir) bool { return runService(stdio, dir, "stop") }

func startService(stdio IO, dir datadir.Dir) string {
	if runService(stdio, dir, "restart") {
		return "Started Dockwell's service."
	}
	return ""
}

func hostOfURL(raw string) string {
	raw = strings.TrimPrefix(raw, "https://")
	if i := strings.LastIndex(raw, ":"); i > 0 && !strings.HasSuffix(raw, "]") {
		raw = raw[:i]
	}
	return strings.Trim(raw, "[]")
}

// envTestMove sets, in a test, how long a handover waits to finish and how long
// the old control server waits to start again, as "prepare=3s,restart=1s"
// (DOCKWELL_TEST, ADR 0126).
const envTestMove = "DOCKWELL_TEST_MOVE"

// envTestMoveStop stops dockwell control receive before the move finishes, as
// "before-finish", for a test of a handover that doesn't (DOCKWELL_TEST).
const envTestMoveStop = "DOCKWELL_TEST_MOVE_STOP"

// testMoves takes a test's timing and addresses for moves, under DOCKWELL_TEST
// alone.
func testMoves(stdio IO) error {
	if !isSet(stdio.Getenv(envTest)) {
		return nil
	}
	controlmove.TestAddresses = true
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
		default:
			return usageError{fmt.Errorf("%s names %q, which is neither prepare nor restart", envTestMove, name)}
		}
	}
	return nil
}
