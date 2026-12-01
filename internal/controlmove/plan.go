// SPDX-License-Identifier: AGPL-3.0-only

package controlmove

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/store"
)

// Ways the panel's domain is served after a move, as kept in a move's record.
const (
	PanelDNS   = "dns"
	PanelProxy = "proxy"
)

// How a server finds the new control server.
const (
	FollowDNS     = "dns"
	FollowTold    = "told"
	FollowCommand = "command"
	FollowOld     = "old_control_server"
)

// TicketLife is how long a move's ticket works.
const TicketLife = 30 * time.Minute

// defaultAgentPort is the agent listener's port when an address names none.
const defaultAgentPort = 7443

// TestAddresses lets a move name a loopback address, for a test that runs both
// machines on one (DOCKWELL_TEST).
var TestAddresses bool

// PlanEnv is what a plan reads of the control plane that would move.
type PlanEnv struct {
	DB      *store.DB
	Install string
	// ControlServer is this server's ID.
	ControlServer string
	// AgentURL is where the servers reach the control plane now.
	AgentURL string
	// PanelDomain is the panel's domain now, and whether a tunnel or a proxy
	// serves it.
	PanelDomain      string
	PanelBehindProxy bool
	// Follows reports whether a server's agent is connected and follows a move.
	Follows func(server string) bool
	Now     func() time.Time
	// ControlDir is the control plane's folder, which keeps an undo that still
	// asks the new control server of an earlier move to stop leading.
	ControlDir string
}

// PlanInput is where the owner moves the control plane.
type PlanInput struct {
	Address string
	Panel   string
	// NewServerStopped says the new control server of a move undone without
	// it is stopped for good, so this move doesn't wait for it to answer.
	NewServerStopped bool
}

// PlanServer is a server, and how it follows the move.
type PlanServer struct {
	ID, Name, Follow, RepointCommand string
}

// Plan is what a move does.
type Plan struct {
	Address, Digest, PanelDomain, Panel string
	Steps, Blockers, Warnings           []string
	Servers                             []PlanServer
	WayBackDays                         int
	// stopsAsking is the new control server of a move undone without it that
	// this control server stops asking to stop leading, as the person said it's
	// stopped for good.
	stopsAsking string
}

// AgentAddress is the agent endpoint an address the owner gives names: a
// domain or an IP address, with a port when it isn't 7443, or an https URL.
func AgentAddress(given string) (string, error) {
	given = strings.TrimSpace(given)
	if given == "" {
		return "", errors.New("name the new machine as the servers will reach it, such as cp.example.com or 203.0.113.9")
	}
	if !strings.Contains(given, "://") {
		given = "https://" + given
	}
	u, err := url.Parse(given)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.Path != "" && u.Path != "/" || u.RawQuery != "" || u.User != nil {
		return "", fmt.Errorf("%q isn't an address the servers can reach. Give a domain or an IP address, such as cp.example.com or 203.0.113.9, with :port when it isn't 7443", strings.TrimPrefix(given, "https://"))
	}
	host := u.Hostname()
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.IsLoopback() && !TestAddresses || ip.IsUnspecified() || ip.IsMulticast() {
			return "", fmt.Errorf("%s isn't an address the servers can reach. Give the new machine's own address", host)
		}
	} else if !validHostname(host) {
		return "", fmt.Errorf("%q isn't a domain or an IP address", host)
	}
	port := defaultAgentPort
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return "", fmt.Errorf("%q isn't a port", p)
		}
		port = n
	}
	return "https://" + net.JoinHostPort(host, strconv.Itoa(port)), nil
}

func validHostname(host string) bool {
	if len(host) > 253 || !strings.Contains(host, ".") || host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return false
	}
	for label := range strings.SplitSeq(host, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' {
				return false
			}
		}
	}
	return true
}

func hostOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

func isDomain(host string) bool {
	_, err := netip.ParseAddr(host)
	return host != "" && err != nil
}

// RepointCommand is what points a server that can't follow on its own at the
// new control server.
func RepointCommand(address string) string { return "sudo dockwell agent repoint " + address }

// MakePlan says what moving the control plane to in.Address does.
func MakePlan(ctx context.Context, env PlanEnv, in PlanInput) (Plan, error) {
	address, err := AgentAddress(in.Address)
	if err != nil {
		return Plan{}, err
	}
	p := Plan{Address: address, PanelDomain: env.PanelDomain, WayBackDays: int(WayBack / (24 * time.Hour))}
	if env.PanelDomain != "" {
		switch in.Panel {
		case PanelDNS, PanelProxy:
			p.Panel = in.Panel
		default:
			p.Panel = PanelDNS
			if env.PanelBehindProxy {
				p.Panel = PanelProxy
			}
		}
	}
	newHost, oldHost := hostOf(address), hostOf(env.AgentURL)
	byDNS := isDomain(newHost) && newHost == oldHost
	if !isDomain(newHost) && address == strings.TrimSuffix(env.AgentURL, "/") {
		p.Blockers = append(p.Blockers, newHost+" is this control server's own address. Give the new machine's address")
	}
	var servers []store.Server
	var applying bool
	var move store.ControlMove
	var gen store.ControlBackup
	err = env.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		if servers, err = tx.ListServers(ctx); err != nil {
			return err
		}
		if applying, err = tx.AnyApplying(ctx); err != nil {
			return err
		}
		if gen, err = tx.ControlBackup(ctx); err != nil {
			return err
		}
		move, err = tx.LatestControlMove(ctx)
		if errors.Is(err, store.ErrNotFound) {
			err = nil
		}
		return err
	})
	if err != nil {
		return Plan{}, err
	}
	if env.ControlDir != "" {
		pending, ok, err := readPendingUndo(env.ControlDir)
		if err != nil {
			return Plan{}, err
		}
		if ok && (pending.Until.IsZero() || env.Now().Before(pending.Until)) {
			if in.NewServerStopped {
				p.stopsAsking = pending.Address
				p.Warnings = append(p.Warnings, fmt.Sprintf("This control server stops asking the new control server at %s to stop leading once the move finishes. Keep Dockwell stopped there for good", pending.Address))
			} else {
				p.Blockers = append(p.Blockers, fmt.Sprintf("This control server is still asking the new control server at %s to stop leading, since you took the control plane back. "+
					"Wait until it answers, or once that machine is stopped for good, run sudo dockwell control move --new-server-stopped on this server", pending.Address))
			}
		}
	}
	if move.Here() && move.State == store.ControlMoveMoved {
		p.Blockers = append(p.Blockers, "The last move to this control server isn't confirmed yet. Confirm it first, so its way back ends before another move starts")
	}
	if gen.GenerationID == "" || len(gen.Recovery) == 0 {
		p.Blockers = append(p.Blockers, "The control plane has no recovery passphrase yet, which seals what it hands over. Restart Dockwell on this server, which makes one, then try again")
	}
	if env.DB.Backend() != store.SQLite {
		p.Blockers = append(p.Blockers, "This control plane keeps its state in PostgreSQL, and moving one isn't supported yet. A control plane that keeps its state in SQLite, in its data directory, can move")
	}
	needCommand := 0
	for i := range servers {
		s := &servers[i]
		ps := PlanServer{ID: s.ID, Name: s.Name}
		switch {
		case s.ID == env.ControlServer:
			ps.Follow = FollowOld
		case byDNS:
			ps.Follow = FollowDNS
		case env.Follows != nil && env.Follows(s.ID):
			ps.Follow = FollowTold
		default:
			ps.Follow, ps.RepointCommand = FollowCommand, RepointCommand(address)
			needCommand++
		}
		p.Servers = append(p.Servers, ps)
	}
	p.Steps = append(p.Steps,
		"Run the command it gives on the new machine within 30 minutes. The new machine reaches this server, so it can be behind NAT",
		"This control server stops taking changes while it hands over, about a minute. Apps, websites and databases keep running everywhere",
		"The new machine leads, under a new generation, so this server never leads again. Its own server joins as a new server, with nothing placed on it",
		"This server stays as a server of the new control plane, with every app, volume, domain and database still placed here, and nothing restarted",
	)
	switch {
	case byDNS:
		p.Steps = append(p.Steps, fmt.Sprintf("Point %s at the new machine: every server follows it there", newHost))
	case needCommand == 0:
		p.Steps = append(p.Steps, "Every server is told the new address as the move finishes")
	default:
		p.Steps = append(p.Steps, fmt.Sprintf("Connected servers are told the new address; %d need %s run on them", needCommand, RepointCommand(address)))
	}
	p.Steps = append(p.Steps, fmt.Sprintf("Confirm on the new control server once servers are back. Until then, sudo dockwell control move undo on this server takes it back, for %d days", p.WayBackDays))
	if p.PanelDomain != "" {
		if p.Panel == PanelProxy {
			p.Warnings = append(p.Warnings, fmt.Sprintf("Point the tunnel or proxy that serves %s at the new machine's panel, 127.0.0.1:7600. This server says where the panel went meanwhile", p.PanelDomain))
		} else {
			p.Warnings = append(p.Warnings, fmt.Sprintf("Point %s's DNS at the new machine. It serves the panel on ports 80 and 443 while they're free there, and this server says where the panel went meanwhile", p.PanelDomain))
		}
	} else {
		p.Warnings = append(p.Warnings, "The panel has no domain, so on the new machine it answers through an SSH tunnel to 127.0.0.1:7600, as it does here")
	}
	if !isDomain(newHost) {
		p.Warnings = append(p.Warnings, "Servers reach the new control server by its address. With a domain instead, a later move or restore is a DNS change, with no command on servers that are offline")
	}
	if needCommand > 0 {
		p.Warnings = append(p.Warnings, fmt.Sprintf("%d servers are offline or run an older agent, so they can't be told the new address. Run the command shown beside each once the move is done", needCommand))
	}
	if applying {
		p.Warnings = append(p.Warnings, "A change is applying. The handover waits for it to end")
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{
		"dockwell control move plan v1", env.Install, address, p.Panel, p.PanelDomain,
		strconv.FormatInt(gen.Generation, 10), gen.GenerationID, strconv.Itoa(len(servers)),
	}, "\x00")))
	p.Digest = hex.EncodeToString(sum[:16])
	return p, nil
}

// StartInput is a move to start: the plan the owner read, and who starts it.
type StartInput struct {
	PlanInput
	// Digest is the plan's, which must still match; empty for a person at the
	// control server's command line, who sees the plan as it starts.
	Digest  string
	Actor   string
	Surface string
	// JoinURLs are where the new machine reaches this control server, in order.
	JoinURLs []string
	CAPin    string
	// Within runs in the transaction that records the move, as the owner's
	// passkey is spent there.
	Within func(ctx context.Context, tx *store.Tx) error
}

// invalidPlan is a plan that can't start as it is, with why.
type invalidPlan struct{ error }

func (e invalidPlan) Unwrap() error { return e.error }

// Started is a move whose ticket waits for the new machine.
type Started struct {
	Move   store.ControlMove
	Plan   Plan
	Ticket string
}

// ErrPlanChanged is a plan that changed since the owner read it.
var ErrPlanChanged = errors.New("what the move would do changed since you read it. Read the plan again, then start it")

// Start records a move and makes its ticket.
func Start(ctx context.Context, env PlanEnv, in StartInput) (Started, error) {
	p, err := MakePlan(ctx, env, in.PlanInput)
	if err != nil {
		return Started{}, invalidPlan{err}
	}
	if in.Digest != "" && in.Digest != p.Digest {
		return Started{}, ErrPlanChanged
	}
	if len(p.Blockers) > 0 {
		return Started{}, invalidPlan{errors.New(p.Blockers[0])}
	}
	if len(in.JoinURLs) == 0 {
		return Started{}, errors.New("the control plane hasn't recorded where its servers reach it yet. Start it with dockwell run, then try again")
	}
	secret := make([]byte, SecretSize)
	_, _ = rand.Read(secret)
	hash := sha256.Sum256(secret)
	now := env.Now()
	m := store.ControlMove{
		ID: id.New("mov"), Address: p.Address, Panel: p.Panel, PanelDomain: p.PanelDomain, PlanDigest: p.Digest,
		SecretHash: hash[:], ExpiresAt: now.Add(TicketLife), Actor: in.Actor, CreatedAt: now, FromServer: env.ControlServer,
	}
	detail := "Moving the control plane to " + p.Address
	if p.stopsAsking != "" {
		detail += fmt.Sprintf(", though the new control server at %s of the move undone before hasn't answered: you said it's stopped for good", p.stopsAsking)
	}
	err = env.DB.Update(ctx, func(tx *store.Tx) error {
		if in.Within != nil {
			if err := in.Within(ctx, tx); err != nil {
				return err
			}
		}
		if err := tx.CreateControlMove(ctx, m); err != nil {
			return err
		}
		return tx.RecordEvent(ctx, store.Event{
			ID: id.New(id.Event), At: now, Actor: in.Actor, Surface: in.Surface,
			Action: ActionStarted, Subject: m.ID, Target: env.ControlServer,
			Detail: detail,
		})
	})
	if err != nil {
		return Started{}, err
	}
	m.State = store.ControlMoveReady
	ticket := EncodeTicket(&agentv1.ControlMoveTicket{
		ControlUrls: in.JoinURLs, CaPin: in.CAPin, MoveId: m.ID, Secret: secret,
		Expires: m.ExpiresAt.Unix(), Address: p.Address, InstallId: env.Install,
	})
	clear(secret)
	return Started{Move: m, Plan: p, Ticket: ticket}, nil
}

// installScript is the install script's address, as the panel gives it until
// get.dockwell.dev answers (docs/install.md).
const installScript = "https://raw.githubusercontent.com/Dockwell/dockwell/main/scripts/install.sh"

// InstallCommand installs Dockwell on the new machine and takes the control
// plane over there. It asks for the ticket, which isn't on its command line,
// where other users of the machine could read it.
func InstallCommand() string {
	return "curl -fsSL " + installScript + " | sudo sh -s -- --receive"
}

// ReceiveCommand takes the control plane over where Dockwell is installed. It
// asks for the ticket, or reads it from standard input.
func ReceiveCommand() string { return "sudo dockwell control receive" }
