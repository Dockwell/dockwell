// SPDX-License-Identifier: AGPL-3.0-only

// Package access keeps who reaches the server, as ADR 0052 has it: the firewall
// rules and policy confirmed, and the one change to them that waits for its
// confirmation, on disk and in Dockwell's nftables table. A change loads at
// once, under a timer; the person who applied it confirms they can still reach
// the server, and the agent records it as confirmed on disk before it says it
// kept it. If nobody does in time, or the agent stops first, the agent puts
// back the table as it loaded when it was last confirmed, on its own.
package access

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/hosttool"
	"github.com/dockwell/dockwell/internal/agent/nftables"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/firewall"
)

// Timer is how long a change waits for its confirmation before the agent puts
// back what was confirmed.
const Timer = 60 * time.Second

// waitGrace is how much longer than its timer a step waits for its verdict,
// for the verdict to be reached.
const waitGrace = 30 * time.Second

// readWait bounds each read of the server a change makes before it loads: the
// pins, from /proc and systemd, and Docker's networks.
const readWait = 15 * time.Second

// networksEvery is how often the agent checks Docker's networks against those
// the confirmed table leaves to their containers.
const networksEvery = 15 * time.Second

// keptVerdicts is how many changes' verdicts the agent remembers, for a late
// confirmation or a resumed step to hear.
const keptVerdicts = 32

// Table loads and reads Dockwell's nftables table: nftables.Firewall, or a
// stand-in for a test.
type Table interface {
	Load(ctx context.Context, t nftables.Table) (nftables.Loaded, error)
	Delete(ctx context.Context) error
	Probe(ctx context.Context) error
}

// Manager keeps who reaches the server. Its methods are the firewall drivers'
// backend.
type Manager struct {
	// SSHReservation checks durable key receipts while the access mutex is held.
	SSHReservation func() error
	SSH            SSHBackend
	UFW            UFWBackend
	// Dir holds its state: confirmed.json, waiting.json, verdicts.json, and
	// confirmed.nft, the table as last confirmed, for loading at boot.
	Dir   string
	Table Table
	// Pins says what keeps the server reachable beyond the table's own: SSH from
	// where people come in now, and the control plane's ports on its server.
	Pins func(ctx context.Context) (Pins, error)
	// Proxied supplies the configured public TCP ports for the panel's proxy
	// and the advertised agent URL. They are ways in for planning and the
	// Docker guard. Address denies take exceptions from the reviewed rule.
	Proxied func() []uint16
	// Tunnels lists the server's WireGuard tunnels, for a plan that turns deny
	// everything else on to say which the policy would drop, and as ways in over
	// UDP. Nil lists none; an error is tunnels that can't be read.
	Tunnels func(ctx context.Context) ([]Tunnel, error)
	// DeadMan is the revert that fires without the agent, armed before a change's
	// table loads and disarmed once it's kept or put back. Nil arms none.
	DeadMan DeadMan
	// PanelOverSSH is a control server whose panel has no domain, so people
	// reach it through SSH (ssh -L): there, deny everything else is refused
	// unless a rule allows SSH's port.
	PanelOverSSH bool
	// Docker reads Docker's networks. Nil is a server without Docker.
	Docker func(ctx context.Context) (DockerNetworks, error)
	// Exposed lists what listens on the server, and what Docker publishes, for
	// what turning deny everything else on would close. Nil lists nothing.
	Exposed func(ctx context.Context) ([]Exposed, error)
	Logger  *slog.Logger
	// Timer replaces Timer, for a test.
	Timer time.Duration
	now   func() time.Time
	after func(time.Duration, func()) stopper
	// every is how often KeepCurrent checks, for a test; zero is networksEvery.
	every time.Duration
	// deadManGrace is how long after the timer the revert outside the agent
	// fires, for a test; zero is the package's own.
	deadManGrace time.Duration
	// readWait replaces readWait, for a test.
	readWait time.Duration

	mu           sync.Mutex
	ufwPreviewMu sync.Mutex
	ufwPreview   *dockwellv1.UfwTakeover
	ufwPreviewAt time.Time
	confirmed    confirmedState
	waiting      *pending
	verdicts     []verdict
	// docker is Docker's networks as it last listed them, nil until it has.
	docker   *DockerNetworks
	probed   bool
	unusable error
	// unrestored says why the table as confirmed isn't loaded, after a revert
	// or a start that couldn't load it: the agent tries again at each check.
	unrestored error
}

var (
	_ firewall.Backend       = (*Manager)(nil)
	_ firewall.PolicyBackend = (*Manager)(nil)
	_ firewall.Checker       = (*Manager)(nil)
	_ firewall.Waiter        = (*Manager)(nil)
	_ resource.SharedReadier = (*Manager)(nil)
)

// state is the rules and policy, by name, and the SSH pins they keep.
type state struct {
	UFW     *nftables.UFW
	SSH     *resourcev1.SshConfig
	SSHOpen []netip.Prefix
	Rules   map[string]*resourcev1.FirewallRule
	Policy  *resourcev1.FirewallPolicy
	Pinned  Pinned
}

// Pinned are the SSH ports and addresses a state keeps reaching SSH: those of
// every session open as a change to it loaded, kept from one confirmed change
// to the next, so a person who logged out since isn't locked out at the next
// load, a restart or a revert. Only a change could drop one, and no kind of
// change does yet.
type Pinned struct {
	SSHPorts []uint16       `json:"ssh_ports,omitempty"`
	SSHFrom  []netip.Prefix `json:"ssh_from,omitempty"`
}

func (s state) clone() state {
	out := state{UFW: s.UFW, SSH: proto.CloneOf(s.SSH), SSHOpen: slices.Clone(s.SSHOpen), Rules: make(map[string]*resourcev1.FirewallRule, len(s.Rules))}
	for name, r := range s.Rules {
		out.Rules[name] = proto.CloneOf(r)
	}
	if s.Policy != nil {
		out.Policy = proto.CloneOf(s.Policy)
	}
	out.Pinned = Pinned{SSHPorts: slices.Clone(s.Pinned.SSHPorts), SSHFrom: slices.Clone(s.Pinned.SSHFrom)}
	return out
}

func (s state) empty() bool {
	return len(s.Rules) == 0 && !s.Policy.GetDenyEverythingElse() && !s.Policy.GetGuardDockerPorts() && len(s.SSHOpen) == 0
}

// confirmedState is what was last confirmed, and the table it loaded as, which
// a revert or a start loads again as it is, needing neither Docker nor the
// pins read again.
type confirmedState struct {
	state
	table nftables.Table
	// wait is the wait that was confirmed, so a start can tell a confirmed
	// change from one that waited.
	wait                 string
	rewriteTable         bool
	unreviewedExceptions map[string][]uint16
}

// pending is the change that waits for its confirmation.
type pending struct {
	ufwFinal      *nftables.Table
	ssh           *SSHChange
	sshProof      *SSHProof
	sshUnexpected netip.Addr
	sshFinal      nftables.Table
	change        string
	// wait names this wait, on disk too.
	wait     string
	state    state
	table    nftables.Table
	sshPorts []uint16
	deadline time.Time
	timer    stopper
	// announced is the change's last step here having said it waits: before
	// that, part of the change hasn't loaded, and there's nothing whole to keep.
	announced bool
	// done closes once the change has its verdict.
	done chan struct{}
}

type stopper interface{ Stop() bool }

type verdict struct {
	Change     string                 `json:"change"`
	Verdict    resource.AccessVerdict `json:"verdict"`
	SSHFailure string                 `json:"ssh_failure,omitempty"`
}

func (m *Manager) clock() time.Time {
	if m.now != nil {
		return m.now()
	}
	return time.Now()
}

func (m *Manager) afterFunc(d time.Duration, f func()) stopper {
	if m.after != nil {
		return m.after(d, f)
	}
	return time.AfterFunc(d, f)
}

func (m *Manager) timer() time.Duration {
	if m.Timer > 0 {
		return m.Timer
	}
	return Timer
}

func (m *Manager) logger() *slog.Logger {
	if m.Logger != nil {
		return m.Logger
	}
	return slog.Default()
}

// ReadyKey shares one probe between the rule's and the policy's drivers.
func (m *Manager) ReadyKey() any { return m }

// errStarting is the table as confirmed not loaded yet, as the agent starts.
var errStarting = errors.New("the agent hasn't loaded the firewall as confirmed yet")

// Ready says whether the server can hold Dockwell's table: it has nft, and its
// kernel takes a table. The first time it can, the agent reads what was
// confirmed, puts back a change that waited when it stopped, and loads the
// table as it was confirmed, or removes Dockwell's table with nothing
// confirmed, before it offers the firewall's kinds. If that table won't load,
// it tries again at each check, while it offers none.
func (m *Manager) Ready(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.probed {
		if err := m.recoverSSHBeforeProbe(ctx); err != nil {
			m.unusable = err
			return err
		}
		if m.unusable = m.Table.Probe(ctx); m.unusable != nil {
			// No nft, a kernel that takes no table, or a test that runs no tools:
			// the server as it is, not something gone wrong.
			if errors.Is(m.unusable, nftables.ErrNoNft) || errors.Is(m.unusable, nftables.ErrRefused) || errors.Is(m.unusable, hosttool.ErrOff) {
				m.unusable = resource.NotHere(m.unusable)
			}
			return m.unusable
		}
		if err := m.startLocked(ctx); err != nil {
			m.unusable = fmt.Errorf("can't put the firewall back as it was confirmed: %w", err)
			return m.unusable
		}
		m.probed = true
	}
	if m.unrestored == nil || m.waiting != nil {
		return nil
	}
	if err := m.restoreLocked(ctx); err != nil {
		return fmt.Errorf("can't put the firewall back as it was confirmed: %w", err)
	}
	if m.unrestored != nil {
		return m.unrestored
	}
	// Loaded as confirmed: a change that waited is over, on disk too, and
	// nothing is left for the revert outside the agent.
	m.disarmDeadManLocked(ctx)
	return m.removeWaiting()
}

// startLocked reads what was confirmed, and the change that waited when the
// agent stopped, if one did: its verdict is rolled back, unless it was
// confirmed on disk and the agent stopped before it said so. Ready then loads
// the table as confirmed, so a restart or a reboot inside a change's timer
// keeps only what was confirmed.
func (m *Manager) startLocked(ctx context.Context) error {
	if err := os.MkdirAll(m.Dir, 0o700); err != nil {
		return fmt.Errorf("can't make the folder for the firewall's state: %w", err)
	}
	var c confirmedState
	if err := readJSON(filepath.Join(m.Dir, "confirmed.json"), &c, decodeConfirmed); err != nil {
		return err
	}
	if err := readJSON(filepath.Join(m.Dir, "verdicts.json"), &m.verdicts, json.Unmarshal); err != nil {
		return err
	}
	var w waitingFile
	if err := readJSON(filepath.Join(m.Dir, "waiting.json"), &w, json.Unmarshal); err != nil {
		return err
	}
	if c.rewriteTable {
		if err := m.saveConfirmed(c); err != nil {
			return err
		}
		c.rewriteTable = false
		if len(c.unreviewedExceptions) > 0 {
			m.logger().InfoContext(ctx, "The firewall removed unreviewed TCP port exceptions. The affected rules now deny those ports.",
				slog.Any("removed_exceptions_by_rule", c.unreviewedExceptions))
			c.unreviewedExceptions = nil
		}
	}
	m.confirmed = c
	switch {
	case w.Change == "":
	case w.Wait != "" && w.Wait == c.wait:
		m.record(w.Change, resource.AccessKept)
	default:
		m.logger().WarnContext(ctx, "a change to the firewall waited for its confirmation when the agent stopped, so it puts back what was confirmed",
			slog.String("change", w.Change))
		m.record(w.Change, resource.AccessRolledBack)
	}
	m.unrestored = errStarting
	return nil
}

// Applied is Dockwell's firewall as the server holds it now (ADR 0052).
type Applied struct {
	// Unusable says why the server can't hold Dockwell's table, when it can't.
	Unusable string
	// Live is the table loaded now: the waiting change's, or the one last
	// confirmed. Nil when none is.
	Live *nftables.Table
	// Rules and Policy are as last confirmed.
	Rules            map[string]*resourcev1.FirewallRule
	Policy           *resourcev1.FirewallPolicy
	ExceptedTCPPorts map[string][]uint16
	// Waiting is the change that waits for its confirmation, with the rules and
	// policy it leaves, which are loaded now.
	Waiting                 string
	WaitingRules            map[string]*resourcev1.FirewallRule
	WaitingExceptedTCPPorts map[string][]uint16
	WaitingPolicy           *resourcev1.FirewallPolicy
}

// Applied says what the server holds of Dockwell's firewall now.
func (m *Manager) Applied() Applied {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.appliedLocked()
}

func (m *Manager) appliedLocked() Applied {
	var out Applied
	if m.unusable != nil {
		out.Unusable = m.unusable.Error()
	}
	if !m.probed {
		return out
	}
	c := m.confirmed.clone()
	out.Rules, out.Policy = c.Rules, c.Policy
	out.ExceptedTCPPorts = exceptedTCPPorts(m.confirmed.table)
	switch {
	case m.waiting != nil:
		t := m.waiting.table
		w := m.waiting.state.clone()
		out.Live, out.Waiting, out.WaitingRules, out.WaitingPolicy = &t, m.waiting.change, w.Rules, w.Policy
		out.WaitingExceptedTCPPorts = exceptedTCPPorts(t)
	case m.unrestored == nil && !m.confirmed.empty():
		t := m.confirmed.table
		out.Live = &t
	}
	return out
}

func exceptedTCPPorts(table nftables.Table) map[string][]uint16 {
	var out map[string][]uint16
	for i := range table.Denies {
		rule := &table.Denies[i]
		if len(rule.ExceptTCPPorts) > 0 {
			if out == nil {
				out = make(map[string][]uint16)
			}
			out[strings.TrimPrefix(rule.Name, "rule ")] = slices.Clone(rule.ExceptTCPPorts)
		}
	}
	return out
}

// Exposed is a port that something on the server listens on, or that Docker
// publishes, beyond loopback.
type Exposed struct {
	Port     uint16
	Protocol string
	// Proxied is whether Docker takes this traffic through the input chain.
	Proxied bool
	// What is the container a port Docker publishes goes to. Empty for what
	// listens on the server itself.
	What string
}

// Closes names listening and published ports the proposed policy may close.
func (m *Manager) Closes(ctx context.Context, desired *resourcev1.FirewallPolicy) []string {
	if (!desired.GetDenyEverythingElse() && !desired.GetGuardDockerPorts()) || m.Exposed == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*readWait)
	defer cancel()
	exposed, err := m.Exposed(ctx)
	if err != nil {
		return nil
	}
	h := m.plannedHost(ctx).host
	m.mu.Lock()
	before := m.confirmed.clone()
	m.mu.Unlock()
	next := before.clone()
	editFirewall(ctx, &next, resource.Ref{Kind: firewall.PolicyKind}, nil, desired)
	pins := withPinned(h.pins, next.Pinned, nil)
	var proxied []uint16
	if m.Proxied != nil {
		proxied = m.Proxied()
	}
	slices.SortFunc(exposed, func(a, b Exposed) int {
		return cmp.Or(cmp.Compare(a.Port, b.Port), cmp.Compare(a.Protocol, b.Protocol), cmp.Compare(a.What, b.What))
	})
	var out []string
	for _, e := range exposed {
		if e.Protocol == "tcp" && (slices.Contains(pins.Own, e.Port) || slices.Contains(pins.SSHPorts, e.Port)) {
			continue
		}
		if !policyCloses(next, e, proxied) || policyCloses(before, e, proxied) {
			continue
		}
		label := fmt.Sprintf("%d/%s", e.Port, e.Protocol)
		if e.What != "" {
			label += " (" + e.What + ")"
		}
		out = appendNew(out, label)
	}
	return out
}

func policyCloses(s state, e Exposed, proxied []uint16) bool {
	published := e.What != "" && !e.Proxied
	guard := published && s.Policy.GetGuardDockerPorts()
	if guard && e.Protocol == "tcp" && slices.Contains(proxied, e.Port) {
		return false
	}
	if !s.Policy.GetDenyEverythingElse() && (!guard || e.Protocol == "udp" && !s.Policy.GetGuardDockerUdp()) {
		return false
	}
	for _, r := range s.Rules {
		if !isDeny(r) && matchesPort(r, e.Protocol, e.Port) && len(r.GetSources()) == 0 {
			return false
		}
	}
	return true
}

// KeepCurrent refreshes the confirmed table for current Docker networks.
// It keeps the rules, policy and SSH pins as confirmed. Nothing changes while a change waits for confirmation.
func (m *Manager) KeepCurrent(ctx context.Context) {
	every := networksEvery
	if m.every > 0 {
		every = m.every
	}
	for {
		// A revert that failed, or a start that couldn't load what was confirmed,
		// is tried again here, on the agent's own clock: the stream to the
		// control plane may be the very thing the table cut.
		if err := m.Ready(ctx); err != nil && ctx.Err() == nil && !resource.IsNotHere(err) {
			m.logger().WarnContext(ctx, "the firewall isn't as it was confirmed yet; the agent tries again", slog.String("error", err.Error()))
		}
		if err := m.refresh(ctx); err != nil && ctx.Err() == nil {
			m.logger().WarnContext(ctx, "can't refresh the firewall for Docker's networks. The agent will try again", slog.String("error", err.Error()))
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}

// Reload loads the confirmed table again, as after the server's own firewall
// loaded its rules (ADR 0082): Debian's nftables.conf starts with flush ruleset,
// which takes Dockwell's table with it. Nothing loads while a change waits for its
// confirmation, as its confirmation or revert renders the table.
func (m *Manager) Reload(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.probed || m.waiting != nil || m.unrestored != nil || m.confirmed.empty() {
		return nil
	}
	loaded, err := m.Table.Load(ctx, m.confirmed.table)
	m.skipped(ctx, loaded)
	return err
}

// refresh renders the confirmed table again if Docker's networks have changed.
func (m *Manager) refresh(ctx context.Context) error {
	if m.Docker == nil {
		return nil
	}
	// Docker alone: the pins don't change here, so /proc isn't read.
	bound := readWait
	if m.readWait > 0 {
		bound = m.readWait
	}
	dctx, cancel := context.WithTimeout(ctx, bound)
	nets, err := m.Docker(dctx)
	cancel()
	if errors.Is(err, ErrNoDocker) {
		nets, err = DockerNetworks{None: true}, nil
	}
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.docker = &nets
	if !m.probed || m.waiting != nil || m.unrestored != nil || m.confirmed.empty() {
		return nil
	}
	was := m.confirmed.table
	interfaces := slices.Sorted(slices.Values(nets.Interfaces))
	if nets.None {
		interfaces = nil
	}
	if was.NoDocker == nets.None && slices.Equal(was.DockerInterfaces, interfaces) {
		return nil
	}
	next := was
	next.DockerInterfaces, next.NoDocker = interfaces, nets.None
	loaded, err := m.Table.Load(ctx, next)
	m.skipped(ctx, loaded)
	if err != nil {
		if errors.Is(err, nftables.ErrUnknown) {
			_ = m.restoreLocked(ctx)
		}
		return err
	}
	c := confirmedState{state: m.confirmed.state, table: next, wait: m.confirmed.wait}
	if err := m.saveConfirmed(c); err != nil {
		// What loaded isn't on record, so what is goes back.
		_ = m.restoreLocked(ctx)
		return err
	}
	m.confirmed = c
	m.logger().InfoContext(ctx, "Docker's networks changed, so the firewall leaves them to their containers as they are now",
		slog.Any("interfaces", interfaces))
	return nil
}

// view is the state a call sees: the waiting change's, for a step of that
// change, and what was confirmed otherwise, as for planning, so that whether
// a step changes anything is judged against what was confirmed.
func (m *Manager) view(ctx context.Context) state {
	if d := resource.DeployOf(ctx); m.waiting != nil && d.Change == m.waiting.change {
		return m.waiting.state
	}
	return m.confirmed.state
}

// Rule returns the named rule, or nil.
func (m *Manager) Rule(ctx context.Context, name string) (*resourcev1.FirewallRule, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r := m.view(ctx).Rules[name]; r != nil {
		return proto.CloneOf(r), nil
	}
	return nil, nil
}

// Put adds or replaces the named rule.
func (m *Manager) Put(ctx context.Context, name string, rule *resourcev1.FirewallRule) error {
	rule = proto.CloneOf(rule)
	return m.edit(ctx, func(s *state) {
		s.Rules[name] = rule
	})
}

// Delete removes the named rule.
func (m *Manager) Delete(ctx context.Context, name string) error {
	return m.edit(ctx, func(s *state) {
		delete(s.Rules, name)
	})
}

// Policy returns the server's policy, or nil.
func (m *Manager) Policy(ctx context.Context) (*resourcev1.FirewallPolicy, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p := m.view(ctx).Policy; p != nil {
		return proto.CloneOf(p), nil
	}
	return nil, nil
}

// PutPolicy sets the policy.
func (m *Manager) PutPolicy(ctx context.Context, policy *resourcev1.FirewallPolicy) error {
	policy = proto.CloneOf(policy)
	return m.edit(ctx, func(s *state) { s.Policy = policy })
}

// DeletePolicy removes the policy.
func (m *Manager) DeletePolicy(ctx context.Context) error {
	return m.edit(ctx, func(s *state) { s.Policy = nil })
}

// ErrBusy is another change to the firewall that waits for its confirmation.
var ErrBusy = errors.New("another change to this server's firewall waits for its confirmation")

// edit carries out one step. A rollback restores what was confirmed with no
// timer, as it needs no confirmation of its own. Any other step is checked
// again, as the server is now, and loads under the change's timer, which
// starts with its first step; its last step on the server starts the timer
// again and waits for the verdict. A step of a change the server already put
// back fails, so the change rolls back rather than end with part of it here.
func (m *Manager) edit(ctx context.Context, fn func(*state)) error {
	return m.editAccess(ctx, fn, false, nil)
}

func (m *Manager) editAccess(ctx context.Context, fn func(*state), ssh bool, move *dockwellv1.SshPortMove) error {
	d := resource.DeployOf(ctx)
	if d.Change == "" {
		return errors.New("a change to the firewall comes through a change, which names it")
	}
	// Read before the lock, so neither a slow Docker nor a slow /proc holds up
	// a confirmation or the timer.
	host := m.readHost(ctx)
	m.mu.Lock()
	if ssh && m.SSHReservation != nil {
		if err := m.SSHReservation(); err != nil {
			m.mu.Unlock()
			return err
		}
	}
	if d.Rollback && ssh {
		defer m.mu.Unlock()
		if m.waiting != nil && m.waiting.change == d.Change {
			m.rollBackLocked(ctx, d.Change)
		}
		return m.undoSSHLocked(fn)
	}
	if d.Rollback {
		defer m.mu.Unlock()
		return m.rollBackStepLocked(ctx, d.Change, fn, host)
	}
	if m.waiting != nil && m.waiting.change != d.Change {
		other := m.waiting.change
		m.mu.Unlock()
		return fmt.Errorf("%w (%s). Wait for it to be confirmed or rolled back, then try again", ErrBusy, other)
	}
	if m.unrestored != nil {
		m.mu.Unlock()
		return errors.New("the previous access settings are still being restored. Wait for the agent's rollback to finish")
	}
	if ssh && m.confirmed.UFW != nil {
		m.mu.Unlock()
		return errors.New("SSH settings cannot be changed while Dockwell holds the imported ufw policy")
	}
	first := m.waiting == nil
	if first && m.verdictOf(d.Change) == resource.AccessRolledBack {
		m.mu.Unlock()
		return resource.Plainly(
			"This server put back its firewall as it was before this step, as nobody confirmed the change in time, so the change rolls back.",
			fmt.Errorf("%s was rolled back on this server before this step, so the step doesn't run", d.Change))
	}
	base := m.confirmed.state
	if !first {
		base = m.waiting.state
	}
	next := base.clone()
	fn(&next)
	if err := m.checkUFW(ctx, base, &next, d); err != nil {
		if !first {
			m.rollBackLocked(ctx, d.Change)
		}
		m.mu.Unlock()
		return err
	}
	var trial *SSHChange
	if ssh {
		if !first || !d.LastAccess || m.SSH == nil {
			m.mu.Unlock()
			return errors.New("plan SSH settings on their own so they can be tested and kept together")
		}
		var err error
		trial, err = m.SSH.Plan(ctx, base.SSH, next.SSH)
		if err == nil {
			err = m.checkPanelSSH(trial)
		}
		if err == nil {
			var now *dockwellv1.SshPortMove
			now, err = next.planSSHMove(trial)
			if err == nil && !proto.Equal(now, move) {
				err = errors.New("the SSH port move differs from the plan. Review the updated plan")
			}
		}
		if err != nil {
			m.mu.Unlock()
			return err
		}
		if trial.Port != trial.OldPort {
			for _, from := range next.SSHOpen {
				next.Pinned.SSHFrom = appendNew(next.Pinned.SSHFrom, from)
			}
			next.SSHOpen = nil
			next.Pinned.SSHPorts = slices.DeleteFunc(next.Pinned.SSHPorts, func(p uint16) bool { return p == trial.OldPort })
			host.pins.SSHPorts = slices.DeleteFunc(slices.Clone(host.pins.SSHPorts), func(p uint16) bool { return p == trial.OldPort })
			host.pins.SSHPorts = append(host.pins.SSHPorts, trial.Port)
		}
	}
	next, tbl, pins, err := m.prepareLocked(ctx, next, host, false)
	if err == nil && (base.UFW != nil || next.UFW == nil) {
		err = m.check(next, pins)
	}
	if err == nil {
		err = m.checkChangedProxyExceptions(base, next)
	}
	if err == nil && trial != nil && trial.ProofPeer.IsValid() && !sshPeerReachable(tbl, trial) {
		err = fmt.Errorf("the kept firewall would block SSH from %s on port %d. Choose a client address that will stay allowed", trial.ProofPeer, trial.Port)
	}
	if err != nil {
		// Nothing loaded, but a change whose earlier steps did has them live.
		if !first {
			m.rollBackLocked(ctx, d.Change)
		}
		m.mu.Unlock()
		return err
	}
	var unlockSSH func()
	if trial != nil {
		unlock, err := m.lockSSH()
		if err != nil {
			m.mu.Unlock()
			return fmt.Errorf("can't secure the SSH rollback file: %w", err)
		}
		unlockSSH = unlock
		defer unlockSSH()
	}
	wait := ""
	if first {
		// On disk before the table loads, so an agent that stops from here on
		// puts back what was confirmed as it starts again.
		wait = d.Change + "@" + strconv.FormatInt(m.clock().UnixNano(), 10)
		if err := m.saveWaiting(d.Change, wait, trial); err != nil {
			m.mu.Unlock()
			return err
		}
		// And armed outside the agent before it loads, so an agent that stops
		// and can't start again doesn't leave the change's table for good. With
		// no net, nothing loads.
		if err := m.armAccessLocked(ctx, d.Change, wait, trial); err != nil {
			if trial != nil {
				m.disarmSSH(ctx)
				m.disarmDeadManLocked(ctx)
			}
			if rerr := m.removeWaiting(); rerr != nil {
				m.logger().WarnContext(ctx, "can't remove the record of a change to the firewall that didn't load", slog.String("error", rerr.Error()))
			}
			m.mu.Unlock()
			return err
		}
	}
	final := tbl
	if trial != nil && trial.Port != trial.OldPort {
		tbl.Pins = slices.Clone(tbl.Pins)
		if len(pins.SSHFrom) > 0 {
			tbl.Pins = append(tbl.Pins, sshPortPin("ssh old listener", trial.OldPort, pins.SSHFrom))
		}
		if trial.ProofPeer.IsValid() {
			tbl.Pins = append(tbl.Pins, sshPortPin("ssh trial listener", trial.Port, []netip.Prefix{netip.PrefixFrom(trial.ProofPeer, trial.ProofPeer.BitLen())}))
		}
		tbl.Allows = slices.Clone(tbl.Allows)
		for _, name := range slices.Sorted(maps.Keys(base.Rules)) {
			rule := base.Rules[name]
			if protocolOf(rule) == "tcp" && portOf(rule) == trial.OldPort {
				old := nftablesRule(name, rule)
				old.Name = "ssh trial old " + name
				tbl.Allows = append(tbl.Allows, old)
			}
		}
	}
	var ufwFinal *nftables.Table
	if m.confirmed.UFW != nil && next.UFW == nil {
		ufwFinal = &final
		tbl = m.confirmed.table
	}
	loaded, err := m.Table.Load(ctx, tbl)
	m.skipped(ctx, loaded)
	if err != nil {
		// A load nft refused changed nothing, but one that can't be seen through
		// may be live, and a change that had loaded steps before has them live:
		// either way, what was confirmed goes back.
		if trial != nil || !first || errors.Is(err, nftables.ErrUnknown) {
			if unlockSSH != nil {
				unlockSSH()
			}
			m.rollBackLocked(ctx, d.Change)
		} else {
			// Nothing loaded, so there's nothing for the revert outside the agent either.
			m.disarmDeadManLocked(ctx)
			if rerr := m.removeWaiting(); rerr != nil {
				m.logger().WarnContext(ctx, "can't remove the record of a change to the firewall that didn't load; the agent puts back what was confirmed when it starts again",
					slog.String("change", d.Change), slog.String("error", rerr.Error()))
			}
		}
		m.mu.Unlock()
		return err
	}
	if trial != nil {
		if err := m.SSH.Install(context.WithoutCancel(ctx), trial, trial.Candidate); err != nil {
			unlockSSH()
			m.rollBackLocked(ctx, d.Change)
			m.mu.Unlock()
			return err
		}
		if err := m.SSH.Rearm(context.WithoutCancel(ctx), m.Dir, wait, m.timer()+30*time.Second, trial); err != nil {
			unlockSSH()
			m.rollBackLocked(ctx, d.Change)
			m.mu.Unlock()
			return err
		}
		trial.Started, err = m.SSH.Started()
		trial.StartedAt = m.clock()
		if err != nil {
			unlockSSH()
			m.rollBackLocked(ctx, d.Change)
			m.mu.Unlock()
			return err
		}
		pins.SSHPorts = []uint16{trial.Port}
	}
	if first {
		m.waiting = &pending{change: d.Change, wait: wait, done: make(chan struct{}), ssh: trial, sshFinal: final}
		m.armLocked(d.Change)
	}
	m.waiting.state, m.waiting.table, m.waiting.sshPorts = next, tbl, pins.SSHPorts
	m.waiting.ufwFinal = ufwFinal
	if !d.LastAccess {
		m.mu.Unlock()
		return nil
	}
	// The change's last step here: the person who applied it has the timer's
	// whole length from now to check and confirm.
	m.armLocked(d.Change)
	if err := m.armDeadManLocked(ctx, d.Change); err != nil {
		if unlockSSH != nil {
			unlockSSH()
		}
		// Its earlier steps are loaded, and the net for the wait can't be set:
		// what was confirmed goes back now.
		m.rollBackLocked(ctx, d.Change)
		m.mu.Unlock()
		return err
	}
	done, limit := m.waiting.done, m.announceLocked(ctx)
	if unlockSSH != nil {
		unlockSSH()
	}
	m.mu.Unlock()
	return m.await(ctx, d.Change, done, limit)
}

// rollBackStepLocked carries out a step of a rollback: on what was confirmed,
// with no timer, ending first any change that waits, which a rollback
// overrides. What it loads is confirmed only once it's loaded and on disk.
func (m *Manager) rollBackStepLocked(ctx context.Context, change string, fn func(*state), host hostNow) error {
	if w := m.waiting; w != nil {
		m.rollBackLocked(ctx, w.change)
	}
	if m.unrestored != nil {
		if err := m.restoreLocked(ctx); err != nil {
			return err
		}
	}
	next := m.confirmed.clone()
	fn(&next)
	deploy := resource.DeployOf(ctx)
	if err := m.checkUFW(ctx, m.confirmed.state, &next, deploy); err != nil {
		return err
	}
	if m.confirmed.UFW != nil && next.UFW == nil {
		// The compensating switch can come before the rule deletions.
		for _, name := range m.confirmed.UFW.Imported {
			delete(next.Rules, name)
		}
	}
	if err := m.checkChangedProxyExceptions(m.confirmed.state, next); err != nil {
		return err
	}
	next, tbl, _, err := m.prepareLocked(ctx, next, host, true)
	if err != nil {
		return err
	}
	c := confirmedState{state: next, table: tbl, wait: change + "@rollback"}
	if m.confirmed.UFW == nil && next.UFW != nil {
		// Install the verified replacement before changing the active tool.
		if _, err := m.Table.Load(ctx, tbl); err != nil {
			return err
		}
	}
	if err := m.switchUFWLocked(ctx, c); err != nil {
		return errors.Join(err, m.restoreLocked(ctx))
	}
	if (m.confirmed.UFW == nil) == (next.UFW == nil) {
		loaded, err := m.Table.Load(ctx, tbl)
		m.skipped(ctx, loaded)
		if err != nil {
			if errors.Is(err, nftables.ErrUnknown) {
				_ = m.restoreLocked(ctx)
			}
			return err
		}
	}
	if err := m.saveConfirmed(c); err != nil {
		// What loaded isn't on record, so what is goes back.
		_ = m.restoreLocked(ctx)
		return err
	}
	wasUFW := m.confirmed.UFW != nil
	m.confirmed, m.unrestored = c, nil
	if wasUFW && c.UFW == nil {
		if err := m.clearUFWBoot(ctx); err != nil {
			m.logger().WarnContext(ctx, "could not remove the ufw boot unit", slog.Any("error", err))
		}
	}
	if err := m.removeUFWSwitch(); err != nil {
		return err
	}
	m.settleDeadManLocked(ctx, "")
	return m.removeWaiting()
}

// deadManFile is what the revert outside the agent loads: the table as last
// confirmed, or the script that removes Dockwell's table with nothing
// confirmed. It's written before the revert is armed, and again as a change is
// kept, so whenever it fires it loads what was confirmed, and nothing else.
func (m *Manager) deadManFile() string { return filepath.Join(m.Dir, "deadman.nft") }

// writeDeadManLocked writes what the revert outside the agent would load.
func (m *Manager) writeDeadManLocked() error {
	script := nftables.DeleteScript()
	if !m.confirmed.empty() {
		var err error
		if script, err = m.confirmed.table.Script(); err != nil {
			return err
		}
	}
	return writeFile(m.deadManFile(), []byte(script))
}

// armDeadManLocked arms the revert outside the agent for a little after the
// agent's own timer. A change whose revert can't be armed doesn't load: its
// safety net couldn't be set, and the caller refuses it, saying why. A server
// with no revert to arm, as where the tools are off in a test, has none.
func (m *Manager) armDeadManLocked(ctx context.Context, change string) error {
	if m.DeadMan == nil {
		return nil
	}
	err := m.writeDeadManLocked()
	if err == nil {
		grace := deadManGrace
		if m.deadManGrace > 0 {
			grace = m.deadManGrace
		}
		err = m.DeadMan.Arm(context.WithoutCancel(ctx), m.deadManFile(), m.timer()+grace)
	}
	if err != nil {
		m.logger().WarnContext(ctx, "can't arm the firewall's revert outside the agent, so the change doesn't load",
			slog.String("change", change), slog.String("error", err.Error()))
		return resource.Plainly(
			"This server couldn't set the revert that puts its firewall back if the agent stops, so the change didn't load.",
			fmt.Errorf("can't arm the revert that puts the firewall back without the agent, so %s doesn't load: %w. Then try again", change, err))
	}
	return nil
}

// stageDeadMan writes what the revert outside the agent would load once c is
// confirmed, beside the file it loads now, and returns where. "" with no
// revert to arm.
func (m *Manager) stageDeadMan(c confirmedState) (string, error) {
	if m.DeadMan == nil {
		return "", nil
	}
	script := nftables.DeleteScript()
	if !c.empty() {
		var err error
		if script, err = c.table.Script(); err != nil {
			return "", err
		}
	}
	staged := m.deadManFile() + ".kept"
	if err := writeFile(staged, []byte(script)); err != nil {
		return "", err
	}
	return staged, nil
}

// settleDeadManLocked is a change kept: what the revert outside the agent would
// load becomes the table just confirmed, first, and then it's disarmed, so one
// that fires all the same loads what was kept. staged is that table as a
// confirmation wrote it beforehand, which only has to take the file's name;
// with none, as after a rollback's step, it's written now.
func (m *Manager) settleDeadManLocked(ctx context.Context, staged string) {
	if m.DeadMan == nil {
		return
	}
	var err error
	if staged != "" {
		err = os.Rename(staged, m.deadManFile())
	} else {
		err = m.writeDeadManLocked()
	}
	if err != nil {
		m.logger().ErrorContext(ctx, "can't put in place what the firewall's revert outside the agent would load; if it can't be disarmed either, it loads the firewall as confirmed before this change", slog.String("error", err.Error()))
	}
	m.disarmDeadManLocked(ctx)
}

// disarmDeadManLocked stops the revert outside the agent.
func (m *Manager) disarmDeadManLocked(ctx context.Context) {
	if m.DeadMan == nil {
		return
	}
	if err := m.DeadMan.Disarm(context.WithoutCancel(ctx)); err != nil {
		m.logger().WarnContext(ctx, "can't disarm the firewall's revert outside the agent; when it fires it loads the firewall as last confirmed", slog.String("error", err.Error()))
	}
}

// armLocked starts, or starts again, the waiting change's timer.
func (m *Manager) armLocked(change string) {
	m.waiting.deadline = m.clock().Add(m.timer())
	if m.waiting.timer != nil {
		m.waiting.timer.Stop()
	}
	m.waiting.timer = m.afterFunc(m.timer(), func() { m.expire(change) })
}

// announceLocked tells whoever applies the step what it waits for, and returns
// how long to wait. The time left goes too, so a control plane whose clock
// isn't the agent's counts down the same.
func (m *Manager) announceLocked(ctx context.Context) time.Duration {
	m.waiting.announced = true
	left := m.waiting.deadline.Sub(m.clock())
	w := resource.AccessWait{Deadline: m.waiting.deadline, Left: left}
	if m.waiting.ssh != nil {
		w.SSHAccount = m.waiting.ssh.Account
	}
	for _, p := range m.waiting.sshPorts {
		w.SSHPorts = append(w.SSHPorts, uint32(p))
	}
	resource.Report(ctx, resource.Outcome{Waits: &w})
	return left + waitGrace
}

// await waits for a change's verdict.
func (m *Manager) await(ctx context.Context, change string, done <-chan struct{}, wait time.Duration) error {
	select {
	case <-done:
	case <-time.After(wait):
		return fmt.Errorf("no verdict on %s came within %s", change, wording(wait))
	case <-ctx.Done():
		return context.Cause(ctx)
	}
	m.mu.Lock()
	v := m.verdictOf(change)
	failure := m.sshFailure(change)
	m.mu.Unlock()
	if v == resource.AccessKept {
		return nil
	}
	if failure != "" {
		return resource.Plainly(failure, errors.New(failure))
	}
	return resource.Plainly(
		fmt.Sprintf("Nobody confirmed the change within %s, so the server put back its firewall as it was.", wording(m.timer())),
		fmt.Errorf("%s wasn't confirmed in time, so the server put back its firewall as it was", change))
}

// wording says a duration as the panel does: "60 s", or "500 ms" under a second.
func wording(d time.Duration) string {
	if d < time.Second {
		return fmt.Sprintf("%d ms", d.Milliseconds())
	}
	return fmt.Sprintf("%d s", int64(d.Round(time.Second)/time.Second))
}

// Wait is a step's check: a resumed step of a change that still waits, waits
// for its verdict; one whose change was rolled back fails.
func (m *Manager) Wait(ctx context.Context) error {
	d := resource.DeployOf(ctx)
	if !d.LastAccess || d.Rollback {
		return nil
	}
	m.mu.Lock()
	if m.waiting != nil && m.waiting.change == d.Change {
		done, wait := m.waiting.done, m.announceLocked(ctx)
		m.mu.Unlock()
		return m.await(ctx, d.Change, done, wait)
	}
	v := m.verdictOf(d.Change)
	m.mu.Unlock()
	if v == resource.AccessRolledBack {
		return m.await(ctx, d.Change, closed, 0)
	}
	return nil
}

var closed = func() chan struct{} { c := make(chan struct{}); close(c); return c }()

// Confirm keeps a change that waits for its confirmation, if its time hasn't
// run out: it records the change as confirmed on disk, and only then says it
// kept it. What it records is the table as it loaded, so a confirmation reads
// nothing of the server and can't fail on it.
func (m *Manager) Confirm(ctx context.Context, change string) resource.AccessVerdict {
	verdict, _ := m.ConfirmDetails(ctx, change)
	return verdict
}

// ConfirmDetails returns any SSH-specific failure alongside the verdict.
func (m *Manager) ConfirmDetails(ctx context.Context, change string) (resource.AccessVerdict, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w := m.waiting
	if w == nil || w.change != change {
		if v := m.verdictOf(change); v != 0 {
			return v, m.sshFailure(change)
		}
		return resource.AccessNotWaiting, ""
	}
	if !m.clock().Before(w.deadline) {
		// The timer is about to put it back, if it hasn't yet: running out wins.
		if w.ssh != nil {
			return m.sshKeepFailed(ctx, change, "The Keep window ended. Check that SSH is back on its previous settings, then review and apply a new plan.", nil)
		}
		m.rollBackLocked(ctx, change)
		return resource.AccessRolledBack, ""
	}
	if !w.announced {
		// Its last step here hasn't loaded yet: keeping it now would keep part of it.
		return resource.AccessNotWaiting, ""
	}
	c := confirmedState{state: w.state, table: w.table, wait: w.wait}
	if w.ufwFinal != nil {
		c.table = *w.ufwFinal
	}
	var unlockSSH func()
	if w.ssh != nil {
		unlock, err := m.lockSSH()
		if err != nil {
			return resource.AccessNotKept, "The agent couldn't lock the SSH rollback files. Try Keep again while time remains."
		}
		unlockSSH = unlock
		defer unlockSSH()
		if !m.SSH.CandidateLive(w.ssh) {
			unlockSSH()
			return m.sshKeepFailed(ctx, change, "The SSH trial settings are no longer on disk. Check the SSH settings on the server, then review a new plan.", nil)
		}
		if w.sshProof == nil {
			w.sshProof, _ = m.SSH.Proved(ctx, w.ssh)
		}
		if !m.clock().Before(w.deadline) {
			unlockSSH()
			return m.sshKeepFailed(ctx, change, "The Keep window ended. Check that SSH is back on its previous settings, then review and apply a new plan.", nil)
		}
		if w.sshProof == nil {
			return resource.AccessNotProved, ""
		}
		c.table = w.sshFinal
		if w.ssh.Final != w.ssh.Candidate {
			if err := m.SSH.Install(context.WithoutCancel(ctx), w.ssh, w.ssh.Final); err != nil {
				unlockSSH()
				return m.sshKeepFailed(ctx, change, "OpenSSH or fail2ban couldn't load the final settings. Check their service logs on the server before trying again.", err)
			}
			loaded, err := m.Table.Load(context.WithoutCancel(ctx), c.table)
			m.skipped(ctx, loaded)
			if err != nil {
				unlockSSH()
				return m.sshKeepFailed(ctx, change, "The server couldn't load the final firewall rules. Check the agent's firewall logs before trying again.", err)
			}
		}
	}
	// What the revert outside the agent would load once this is kept is written
	// first, beside the file it loads now: a kept change must never have a stale
	// revert behind it, so one that can't be written keeps nothing, and the
	// change goes on waiting.
	staged, err := m.stageDeadMan(c)
	if err != nil {
		m.logger().ErrorContext(ctx, "can't write what the firewall's revert outside the agent would load once this change is kept, so it isn't kept, and still waits",
			slog.String("change", change), slog.String("error", err.Error()))
		if unlockSSH != nil {
			unlockSSH()
			return m.sshKeepFailed(ctx, change, "The server couldn't save the SSH rollback files. Check disk space and the agent's data directory before trying again.", err)
		}
		return resource.AccessNotKept, ""
	}
	if err := m.switchUFWLocked(ctx, c); err != nil {
		if staged != "" {
			_ = os.Remove(staged)
		}
		m.logger().ErrorContext(ctx, "could not switch ufw ownership", slog.Any("error", err))
		m.rollBackLocked(ctx, change)
		return resource.AccessRolledBack, err.Error()
	}
	if err := m.saveConfirmed(c); err != nil {
		m.logger().ErrorContext(ctx, "can't record a confirmed change to the firewall, so the agent puts back what was confirmed before",
			slog.String("change", change), slog.String("error", err.Error()))
		if staged != "" {
			_ = os.Remove(staged)
		}
		if unlockSSH != nil {
			unlockSSH()
			return m.sshKeepFailed(ctx, change, "The server couldn't save the kept SSH settings. Check disk space and the agent's data directory before trying again.", err)
		}
		m.rollBackLocked(ctx, change)
		return resource.AccessRolledBack, ""
	}
	wasUFW := m.confirmed.UFW != nil
	m.confirmed = c
	if wasUFW && c.UFW == nil {
		if err := m.clearUFWBoot(ctx); err != nil {
			m.logger().WarnContext(ctx, "could not remove the ufw boot unit", slog.Any("error", err))
		}
	}
	if err := m.removeUFWSwitch(); err != nil {
		m.logger().WarnContext(ctx, "could not remove the ufw switch record", slog.Any("error", err))
	}
	w.timer.Stop()
	m.waiting = nil
	m.settleDeadManLocked(ctx, staged)
	m.record(change, resource.AccessKept)
	if w.ssh != nil {
		m.disarmSSH(ctx)
	}
	if err := m.removeWaiting(); err != nil {
		// confirmed.json names this wait, so a start reads it as kept.
		m.logger().WarnContext(ctx, "can't remove the record of a change to the firewall that waited", slog.String("error", err.Error()))
	}
	close(w.done)
	return resource.AccessKept, ""
}

func (m *Manager) sshKeepFailed(ctx context.Context, change, message string, err error) (resource.AccessVerdict, string) {
	if err != nil {
		m.logger().WarnContext(ctx, "couldn't keep the SSH trial", slog.String("change", change), slog.String("error", err.Error()))
	}
	m.recordVerdict(verdict{Change: change, Verdict: resource.AccessRolledBack, SSHFailure: message})
	m.rollBackLocked(ctx, change)
	return resource.AccessRolledBack, message
}

// expire is a change's timer running out.
func (m *Manager) expire(change string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.waiting == nil || m.waiting.change != change {
		return
	}
	m.logger().Warn("nobody confirmed a change to the firewall in time, so the agent puts back what was confirmed", slog.String("change", change))
	if m.waiting.ssh != nil {
		m.sshKeepFailed(context.Background(), change, "The Keep window ended. Check that SSH is back on its previous settings, then review and apply a new plan.", nil)
		return
	}
	m.rollBackLocked(context.Background(), change)
}

// rollBackLocked puts back the table as last confirmed, and ends the waiting
// change with its verdict. Its record on disk goes only once that's done: if
// neither the confirmed table nor no table at all would load, the change's own
// may still be live, and the agent puts back what was confirmed at its next
// check, and as it starts again.
func (m *Manager) rollBackLocked(ctx context.Context, change string) {
	err := m.restoreLocked(ctx)
	m.record(change, resource.AccessRolledBack)
	if w := m.waiting; w != nil && w.change == change {
		if w.timer != nil {
			w.timer.Stop()
		}
		close(w.done)
		m.waiting = nil
	}
	if err != nil {
		m.logger().ErrorContext(ctx, "can't put back the firewall as it was confirmed, or remove its table, so the change's table may still be live. The agent tries again at its next check; check nft list ruleset",
			slog.String("change", change), slog.String("error", err.Error()))
		return
	}
	m.disarmDeadManLocked(ctx)
	if err := m.removeWaiting(); err != nil {
		m.logger().WarnContext(ctx, "can't remove the record of a change to the firewall that waited", slog.String("error", err.Error()))
	}
}

// restoreLocked loads the table as it was confirmed, as it loaded then, which
// needs neither Docker nor the pins read again; with nothing confirmed, it
// removes Dockwell's table. A confirmed table that won't load goes too, which
// leaves what the server's own firewall does, and the agent tries again to
// load it at its next check. It fails only when neither works.
func (m *Manager) restoreLocked(ctx context.Context) error {
	ctx = context.WithoutCancel(ctx)
	if err := m.recoverUFWLocked(ctx); err != nil {
		m.unrestored = err
		return err
	}
	sshErr := m.restoreSSHLocked(ctx)
	err := m.restoreTableLocked(ctx)
	if sshErr != nil {
		m.unrestored = sshErr
	}
	return errors.Join(sshErr, err)
}

func (m *Manager) restoreTableLocked(ctx context.Context) error {
	if m.confirmed.empty() {
		if err := m.Table.Delete(ctx); err != nil {
			m.unrestored = err
			return err
		}
		m.unrestored = nil
		return nil
	}
	loaded, err := m.Table.Load(ctx, m.confirmed.table)
	m.skipped(ctx, loaded)
	if err == nil {
		m.unrestored = nil
		return nil
	}
	if m.confirmed.UFW != nil {
		m.unrestored = err
		return err
	}
	m.logger().ErrorContext(ctx, "can't load the firewall as it was confirmed, so the agent removes its table, which leaves what the server's own firewall does, and tries again at its next check",
		slog.String("error", err.Error()))
	m.unrestored = fmt.Errorf("can't load the firewall as it was confirmed: %w", err)
	if derr := m.Table.Delete(ctx); derr != nil {
		return fmt.Errorf("%w, and can't remove its table either: %w", m.unrestored, derr)
	}
	return nil
}

func (m *Manager) skipped(ctx context.Context, loaded nftables.Loaded) {
	for _, name := range loaded.Skipped {
		m.logger().WarnContext(ctx, "the firewall leaves out one of Docker's interfaces", slog.String("interface", name), slog.String("why", nftables.SkippedWords(name)))
	}
}

// record keeps a change's verdict, once.
func (m *Manager) record(change string, v resource.AccessVerdict) {
	m.recordVerdict(verdict{Change: change, Verdict: v})
}

func (m *Manager) recordVerdict(v verdict) {
	if m.verdictOf(v.Change) == v.Verdict {
		return
	}
	m.verdicts = append(m.verdicts, v)
	if len(m.verdicts) > keptVerdicts {
		m.verdicts = m.verdicts[len(m.verdicts)-keptVerdicts:]
	}
	if err := writeJSON(filepath.Join(m.Dir, "verdicts.json"), m.verdicts); err != nil {
		m.logger().Error("can't record what came of a change to the firewall", slog.String("change", v.Change), slog.String("error", err.Error()))
	}
}

func (m *Manager) sshFailure(change string) string {
	for i := len(m.verdicts) - 1; i >= 0; i-- {
		if m.verdicts[i].Change == change {
			return m.verdicts[i].SSHFailure
		}
	}
	return ""
}

func (m *Manager) verdictOf(change string) resource.AccessVerdict {
	for i := len(m.verdicts) - 1; i >= 0; i-- {
		if m.verdicts[i].Change == change {
			return m.verdicts[i].Verdict
		}
	}
	return 0
}

// hostNow is what the server has now, as a change reads it before it loads.
type hostNow struct {
	pins      Pins
	pinsErr   error
	docker    DockerNetworks
	dockerErr error
}

// readHost reads the pins and Docker's networks, each within readWait.
func (m *Manager) readHost(ctx context.Context) hostNow {
	var h hostNow
	bound := readWait
	if m.readWait > 0 {
		bound = m.readWait
	}
	if m.Pins != nil {
		pctx, cancel := context.WithTimeout(ctx, bound)
		h.pins, h.pinsErr = m.Pins(pctx)
		cancel()
	}
	if m.Docker != nil {
		dctx, cancel := context.WithTimeout(ctx, bound)
		h.docker, h.dockerErr = m.Docker(dctx)
		cancel()
	}
	return h
}

// networksLocked are Docker's networks for the next table: as Docker lists them
// now, or, when it doesn't answer, as it last did, or as the confirmed table
// has them; a server without Docker has none.
func (m *Manager) networksLocked(ctx context.Context, h hostNow) (DockerNetworks, error) {
	switch {
	case m.Docker == nil:
		return DockerNetworks{None: true}, nil
	case h.dockerErr == nil:
		nets := h.docker
		m.docker = &nets
		return nets, nil
	case m.docker != nil:
		m.logger().WarnContext(ctx, "Docker didn't answer, so the firewall takes its networks as Docker last listed them", slog.String("error", h.dockerErr.Error()))
		return *m.docker, nil
	case !m.confirmed.empty():
		m.logger().WarnContext(ctx, "Docker didn't answer, so the firewall takes its networks as they were last confirmed", slog.String("error", h.dockerErr.Error()))
		return DockerNetworks{None: m.confirmed.table.NoDocker, Interfaces: slices.Clone(m.confirmed.table.DockerInterfaces)}, nil
	case errors.Is(h.dockerErr, ErrNoDocker):
		return DockerNetworks{None: true}, nil
	}
	return DockerNetworks{}, fmt.Errorf("can't read Docker's networks, which the firewall leaves to their containers, so it stays as it is: %w. Check Docker answers, with docker network ls, then try again", h.dockerErr)
}

// prepareLocked works out the table a state loads as: its rules, the pins, as
// the sessions open now add to those it keeps, less sessions from Docker's
// networks, and Docker's interfaces. It returns the state with what it now
// keeps pinned. A rollback that can't read the pins keeps those it has.
func (m *Manager) prepareLocked(ctx context.Context, s state, h hostNow, rollback bool) (state, nftables.Table, Pins, error) {
	nets, err := m.networksLocked(ctx, h)
	if err != nil {
		return s, nftables.Table{}, Pins{}, err
	}
	found := h.pins
	if h.pinsErr != nil {
		if !rollback {
			return s, nftables.Table{}, Pins{}, fmt.Errorf("can't tell what keeps the server reachable, so the firewall stays as it is: %w", h.pinsErr)
		}
		// The sessions open now are unknown; the control plane's own ports never
		// needed /proc, so their pin stays.
		found = Pins{Own: h.pins.Own}
	}
	pins := nextPins(&s, found, nets.Subnets)
	proxied := m.proxiedPorts()
	tbl := render(s, pins, nets)
	if tbl.GuardDockerPorts && len(proxied) > 0 {
		tbl.DockerPins = []nftables.Rule{{Name: "pin control plane through proxy", Protocol: "tcp", Ports: proxied}}
	}
	return s, tbl, pins, nil
}

// nextPins carries the SSH pins a step keeps into the following step.
func nextPins(s *state, found Pins, docker []netip.Prefix) Pins {
	pins := withPinned(found, s.Pinned, docker)
	s.Pinned = Pinned{SSHPorts: slices.Clone(pins.SSHPorts), SSHFrom: slices.Clone(pins.SSHFrom)}
	if s.UFW != nil {
		s.Pinned.SSHFrom = nil
	} else if !narrowsSSH(*s, pins.SSHPorts) {
		// Nothing here closes SSH to anyone, so no address needs keeping: the
		// sessions open now are pinned in this table, and none is kept for the
		// next. That's how a pinned address leaves: allow SSH's port, or turn
		// deny everything else off, and keep that change.
		s.Pinned = Pinned{}
	}
	return pins
}

// withPinned is the pins found now, less sessions from Docker's networks, with
// what a state keeps pinned.
func withPinned(found Pins, kept Pinned, docker []netip.Prefix) Pins {
	out := Pins{Own: slices.Clone(found.Own)}
	for _, p := range found.SSHPorts {
		out.SSHPorts = appendNew(out.SSHPorts, p)
	}
	for _, p := range kept.SSHPorts {
		out.SSHPorts = appendNew(out.SSHPorts, p)
	}
	for _, from := range found.SSHFrom {
		if !slices.ContainsFunc(docker, func(n netip.Prefix) bool { return n.Contains(from.Addr()) }) {
			out.SSHFrom = appendNew(out.SSHFrom, from)
		}
	}
	for _, from := range kept.SSHFrom {
		out.SSHFrom = appendNew(out.SSHFrom, from)
	}
	slices.Sort(out.SSHPorts)
	slices.SortFunc(out.SSHFrom, func(a, b netip.Prefix) int { return a.Addr().Compare(b.Addr()) })
	return out
}

// render is the table a state loads as.
func render(s state, pins Pins, nets DockerNetworks) nftables.Table {
	t := nftables.Table{UFW: s.UFW, Pins: pins.Rules(), DenyRest: s.Policy.GetDenyEverythingElse(), GuardDockerPorts: s.Policy.GetGuardDockerPorts(), GuardDockerUDP: s.Policy.GetGuardDockerUdp(), NoDocker: nets.None}
	if port := s.SSH.GetPort(); len(s.SSHOpen) > 0 && port > 0 && port <= 65535 {
		t.Pins = append(t.Pins, nftables.Rule{Name: "ssh managed listener", Protocol: "tcp", Ports: []uint16{uint16(port)}, Sources: slices.Clone(s.SSHOpen)})
	}
	if !nets.None {
		t.DockerInterfaces = slices.Clone(nets.Interfaces)
	}
	for _, name := range slices.Sorted(maps.Keys(s.Rules)) {
		r := s.Rules[name]
		rule := nftablesRule(name, r)
		if isDeny(r) {
			t.Denies = append(t.Denies, rule)
		} else {
			t.Allows = append(t.Allows, rule)
		}
	}
	return t
}

// nftablesRule is a rule as the table writes it.
func nftablesRule(name string, r *resourcev1.FirewallRule) nftables.Rule {
	out := nftables.Rule{Name: "rule " + name, Protocol: protocolOf(r), ExceptTCPPorts: reviewedProxyPorts(r)}
	out.Destination, _ = netip.ParsePrefix(r.GetDestination())
	if port := portOf(r); port != 0 {
		out.Ports = []uint16{port}
	}
	for _, s := range r.GetSources() {
		if p, err := netip.ParsePrefix(s); err == nil {
			out.Sources = append(out.Sources, p)
		}
	}
	return out
}

func matchesPort(r *resourcev1.FirewallRule, protocol string, port uint16) bool {
	return (portOf(r) == 0 || portOf(r) == port) && (protocolOf(r) == "" || protocolOf(r) == protocol)
}

func protocolOf(r *resourcev1.FirewallRule) string {
	if r.GetPort() == 0 && r.GetProtocol() == resourcev1.Protocol_PROTOCOL_UNSPECIFIED {
		return ""
	}
	if r.GetProtocol() == resourcev1.Protocol_PROTOCOL_UDP {
		return "udp"
	}
	return "tcp"
}

func portOf(r *resourcev1.FirewallRule) uint16 {
	return uint16(r.GetPort()) //nolint:gosec // Validate keeps it within 1 to 65535
}

func isDeny(r *resourcev1.FirewallRule) bool {
	return r.GetAction() == resourcev1.FirewallAction_FIREWALL_ACTION_DENY
}

func reviewedProxyPorts(r *resourcev1.FirewallRule) []uint16 {
	var ports []uint16
	for _, port := range r.GetExceptedProxyPorts() {
		ports = append(ports, uint16(port)) //nolint:gosec // firewall validation bounds it
	}
	return ports
}

func (m *Manager) proxiedPorts() []uint16 {
	if m.Proxied == nil {
		return nil
	}
	ports := slices.Clone(m.Proxied())
	slices.Sort(ports)
	return slices.Compact(ports)
}

// checkProxyExceptions refuses a new or edited address deny that lacks an
// exception for a current proxy port. Kept rules can still be updated one at
// a time after the configuration changes.
func (m *Manager) checkProxyExceptions(before, next *resourcev1.FirewallRule) error {
	if !firewall.CanExceptProxy(next) || proto.Equal(before, next) {
		return nil
	}
	for _, port := range m.proxiedPorts() {
		if !slices.Contains(next.GetExceptedProxyPorts(), uint32(port)) {
			return fmt.Errorf("the rule would block TCP port %d, which the panel or agents may use. Make a new plan to keep that port open", port)
		}
	}
	return nil
}

func (m *Manager) checkChangedProxyExceptions(before, next state) error {
	if m.Proxied == nil {
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(next.Rules)) {
		if err := m.checkProxyExceptions(before.Rules[name], next.Rules[name]); err != nil {
			return fmt.Errorf("rule %s: %w", name, err)
		}
	}
	return nil
}

// CheckRule checks access as each firewall step would leave it.
func (m *Manager) CheckRule(ctx context.Context, ref resource.Ref, actual, desired *resourcev1.FirewallRule) error {
	if err := m.checkProxyExceptions(actual, desired); err != nil {
		return err
	}
	return m.checkPlan(ctx, ref, actual, desired)
}

// editFirewall applies the firewall portion of the plan to the confirmed state.
func editFirewall(ctx context.Context, s *state, ref resource.Ref, actual, desired proto.Message) {
	edits := resource.DesiredIn(ctx)
	for i := range edits {
		edit := &edits[i]
		setFirewall(s, edit.Ref, edit.Spec)
	}
	// A standalone Driver.Plan has no resource reference. Match its old
	// spec, if it has one, as opposed to guessing which named rule it edits.
	if ref.Kind == firewall.Kind && ref.Name == "" {
		ref.Name = "\x00planned"
		if actual, _ := actual.(*resourcev1.FirewallRule); actual != nil {
			for _, name := range slices.Sorted(maps.Keys(s.Rules)) {
				if proto.Equal(s.Rules[name], actual) {
					ref.Name = name
					break
				}
			}
		}
	}
	setFirewall(s, ref, desired)
}

func setFirewall(s *state, ref resource.Ref, spec proto.Message) {
	switch ref.Kind {
	case firewall.Kind:
		if r, _ := spec.(*resourcev1.FirewallRule); r != nil {
			s.Rules[ref.Name] = r
		} else {
			delete(s.Rules, ref.Name)
		}
	case firewall.PolicyKind:
		s.Policy, _ = spec.(*resourcev1.FirewallPolicy)
	}
}

// WaysIn are the ways into the server, for the firewall's plan to warn only of
// a rule that may close one (#850):
//   - over TCP, every port sshd itself listens on now, or systemd holds for it,
//     or Dockwell keeps pinned for it, and on the control server the control
//     plane's own and what Proxied says. Unknown where SSH's ports can't be read,
//     or are only what sshd -T names, as something other than sshd holds them;
//   - over UDP, every port bound beyond loopback, as an OpenVPN's or a userspace
//     WireGuard's is, and kernel WireGuard's tunnels'. Unknown where those can't
//     be read, or a tunnel's port can't.
func (m *Manager) WaysIn(ctx context.Context) firewall.Ways {
	ctx, cancel := context.WithTimeout(ctx, 2*readWait)
	defer cancel()
	read := m.plannedHost(ctx)
	pins := read.host.pins
	var ways firewall.Ways
	if m.Pins != nil && read.host.pinsErr == nil && len(pins.SSHPorts) > 0 && !pins.SSHByConfig {
		m.mu.Lock()
		kept := slices.Clone(m.confirmed.Pinned.SSHPorts)
		m.mu.Unlock()
		var proxied []uint16
		if m.Proxied != nil {
			proxied = m.Proxied()
		}
		for _, p := range slices.Concat(pins.SSHPorts, kept, pins.Own, proxied) {
			ways.TCP = appendNew(ways.TCP, p)
		}
		ways.TCPKnown = true
	}
	if m.Pins != nil && read.host.pinsErr == nil && pins.UDPRead && read.tunnelsRead {
		ways.UDPKnown = true
		for _, p := range pins.UDPPorts {
			ways.UDP = appendNew(ways.UDP, p)
		}
		for _, t := range read.tunnels {
			if t.Port == 0 {
				ways.UDP, ways.UDPKnown = nil, false
				break
			}
			ways.UDP = appendNew(ways.UDP, t.Port)
		}
	}
	return ways
}

// planKey is the context key of a plan's shared read.
type planKey struct{}

// planShare is one plan's read of the server, made by the first check that
// needs it.
type planShare struct {
	mu       sync.Mutex
	read     *plannedRead
	check    sync.Once
	checkErr error
}

// Planning gives a plan's context one read of the server, which every check
// of it shares: a change's rules are planned one after another, each checked
// three ways, and each read scans every process's sockets (#850's review,
// L3). Each plan call has its own, so none outlives it or is shared with
// another (#850's re-check, N4); a check with no plan's context reads anew.
func (m *Manager) Planning(ctx context.Context) context.Context {
	return context.WithValue(ctx, planKey{}, &planShare{})
}

// plannedRead is a read of the server for plans: the pins, Docker's networks,
// and the tunnels.
type plannedRead struct {
	host        hostNow
	tunnels     []Tunnel
	tunnelsRead bool
}

// plannedHost reads the server for a plan, or gives the read its plan's
// context already holds. A change applied is judged on a read of its own.
func (m *Manager) plannedHost(ctx context.Context) plannedRead {
	share, _ := ctx.Value(planKey{}).(*planShare)
	if share == nil {
		return m.readPlanned(ctx)
	}
	share.mu.Lock()
	defer share.mu.Unlock()
	if share.read == nil {
		read := m.readPlanned(ctx)
		share.read = &read
	}
	return *share.read
}

// readPlanned reads what a plan's checks need.
func (m *Manager) readPlanned(ctx context.Context) plannedRead {
	read := plannedRead{host: m.readHost(ctx)}
	if m.Tunnels != nil {
		tunnels, err := m.Tunnels(ctx)
		read.tunnels, read.tunnelsRead = tunnels, err == nil
	}
	return read
}

// Tunnel is a WireGuard tunnel on the server.
type Tunnel struct {
	Name string
	// Port is the UDP port it listens on, 0 when Dockwell couldn't read it.
	Port uint16
}

// StaysAfterRule names live sessions covered by the rule and who still
// reaches SSH after the planned change.
func (m *Manager) StaysAfterRule(ctx context.Context, ref resource.Ref, actual, desired *resourcev1.FirewallRule) *resource.AccessStays {
	return m.stays(ctx, ref, actual, desired, false)
}

// StaysAfterPolicy says who still reaches SSH once a planned policy is kept.
func (m *Manager) StaysAfterPolicy(ctx context.Context, desired *resourcev1.FirewallPolicy) *resource.AccessStays {
	return m.stays(ctx, resource.Ref{Kind: firewall.PolicyKind}, nil, desired, desired.GetDenyEverythingElse())
}

// stays judges what was confirmed, as one planned edit leaves it, as the
// server is now: where that narrows SSH, the addresses pinned to it and what
// rules allow its ports from; and, where the edit turns deny everything else
// on, the WireGuard tunnels whose port no rule allows, and the panel's own
// ports on the control server. Nil when there's nothing of it to say. What it
// can't read, it leaves out: the plan-time check has refused by then what
// can't be judged.
func (m *Manager) stays(ctx context.Context, ref resource.Ref, actual, desired proto.Message, turnsOn bool) *resource.AccessStays {
	ctx, cancel := context.WithTimeout(ctx, 2*readWait)
	defer cancel()
	read := m.plannedHost(ctx)
	h := read.host
	if h.pinsErr != nil {
		return nil
	}
	m.mu.Lock()
	before := m.confirmed.clone()
	next := m.confirmed.clone()
	editFirewall(ctx, &next, ref, actual, desired)
	nets, _ := m.networksLocked(ctx, h)
	m.mu.Unlock()
	if before.UFW == nil && next.Policy.GetUfwEvidence() != "" {
		// The policy step checks the complete import against the live ufw
		// filter, including whether its actual SSH listeners are covered.
		return nil
	}
	pins := withPinned(h.pins, next.Pinned, nets.Subnets)
	if next.UFW != nil {
		pins.SSHFrom, pins.Own = nil, nil
	}
	out := &resource.AccessStays{}
	if rule, ok := desired.(*resourcev1.FirewallRule); ok {
		out.ExceptedProxyPorts = slices.Clone(rule.GetExceptedProxyPorts())
	}
	if r, _ := desired.(*resourcev1.FirewallRule); isDeny(r) &&
		slices.ContainsFunc(sshPortsOr22(pins.SSHPorts), func(port uint16) bool { return matchesPort(r, "tcp", port) }) {
		for _, from := range h.pins.SSHFrom {
			if ruleCovers(r, from.Addr()) {
				out.SSHSessionsCovered = appendNew(out.SSHSessionsCovered, from.Addr().String())
			}
		}
		slices.Sort(out.SSHSessionsCovered)
	}
	if broadlyNarrowsSSH(next, pins.SSHPorts) {
		for _, p := range sshPortsOr22(pins.SSHPorts) {
			out.SSHPorts = append(out.SSHPorts, uint32(p))
		}
		for _, from := range pins.SSHFrom {
			out.Pinned = append(out.Pinned, from.String())
		}
		for _, name := range slices.Sorted(maps.Keys(next.Rules)) {
			r := next.Rules[name]
			if isDeny(r) || !slices.ContainsFunc(sshPortsOr22(pins.SSHPorts), func(port uint16) bool { return matchesPort(r, "tcp", port) }) {
				continue
			}
			for _, src := range r.GetSources() {
				out.Allowed = appendNew(out.Allowed, src)
			}
		}
	}
	if turnsOn {
		for _, p := range pins.Own {
			out.PanelPorts = append(out.PanelPorts, uint32(p))
		}
	}
	// A tunnel the policy drops: as it's turned on, each whose port no rule
	// allows; under it already, one whose allow this edit takes away.
	if read.tunnelsRead && next.Policy.GetDenyEverythingElse() {
		allowedIn := func(s state, port uint16) bool {
			return port != 0 && slices.ContainsFunc(slices.Collect(maps.Values(s.Rules)), func(r *resourcev1.FirewallRule) bool {
				return !isDeny(r) && matchesPort(r, "udp", port)
			})
		}
		for _, t := range read.tunnels {
			switch {
			case allowedIn(next, t.Port) || (!turnsOn && !allowedIn(before, t.Port)):
			case t.Port == 0:
				out.Tunnels = append(out.Tunnels, t.Name)
			default:
				out.Tunnels = append(out.Tunnels, fmt.Sprintf("%s (%d/udp)", t.Name, t.Port))
			}
		}
	}
	if len(out.SSHPorts)+len(out.PanelPorts)+len(out.Tunnels)+len(out.SSHSessionsCovered)+len(out.ExceptedProxyPorts) == 0 {
		return nil
	}
	return out
}

// CheckPolicy refuses, when it's planned, a policy that leaves the server
// unsafe to reach, as check judges the state it leaves; nil removes it.
func (m *Manager) CheckPolicy(ctx context.Context, desired *resourcev1.FirewallPolicy) error {
	if desired.GetUfwEvidence() != "" {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.confirmed.Policy.GetUfwEvidence() == desired.GetUfwEvidence() {
			return nil
		}
		// Local.Apply also judges the policy on its own before it applies.
		// The switch checks the full staged rule set again under this lock.
		_, rules, err := m.readUFW(ctx, m.confirmed.state, desired.GetUfwEvidence())
		if err != nil {
			return err
		}
		next := m.view(ctx).clone()
		editFirewall(ctx, &next, resource.Ref{Kind: firewall.PolicyKind}, nil, desired)
		if len(resource.DesiredIn(ctx)) > 0 {
			return checkUFWRules(next, rules)
		}
		return nil
	}
	m.mu.Lock()
	prior := m.confirmed.state
	m.mu.Unlock()
	if prior.UFW != nil {
		if m.UFW == nil {
			return errors.New("this agent cannot switch ufw")
		}
		return m.UFW.CheckUFWRestore(ctx, prior.UFW, prior.Rules)
	}
	if desired.GetGuardDockerPorts() {
		h := m.plannedHost(ctx).host
		if m.Docker == nil || h.dockerErr != nil || h.docker.None || len(h.docker.Interfaces) == 0 {
			return errors.New("the server's Docker bridge interfaces couldn't be identified. Check Docker and plan again")
		}
	}
	return m.checkPlan(ctx, resource.Ref{Kind: firewall.PolicyKind}, nil, desired)
}

// checkPlan simulates the firewall steps in the order the control plane sent
// them. Standalone checks still judge one edit.
func (m *Manager) checkPlan(ctx context.Context, ref resource.Ref, actual, desired proto.Message) error {
	if edits := resource.DesiredIn(ctx); len(edits) > 0 {
		if share, _ := ctx.Value(planKey{}).(*planShare); share != nil {
			share.check.Do(func() { share.checkErr = m.checkFirewallSteps(ctx, edits) })
			return share.checkErr
		}
		return m.checkFirewallSteps(ctx, edits)
	}
	ctx, cancel := context.WithTimeout(ctx, 2*readWait)
	defer cancel()
	h := m.plannedHost(ctx).host
	if h.pinsErr != nil {
		return fmt.Errorf("can't tell what keeps the server reachable, so Dockwell won't narrow it: %w", h.pinsErr)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	next := m.view(ctx).clone()
	editFirewall(ctx, &next, ref, actual, desired)
	nets, _ := m.networksLocked(ctx, h)
	pins := nextPins(&next, h.pins, nets.Subnets)
	return m.check(next, pins)
}

func (m *Manager) checkFirewallSteps(ctx context.Context, edits []resource.Desired) error {
	ctx, cancel := context.WithTimeout(ctx, 2*readWait)
	defer cancel()
	h := m.plannedHost(ctx).host
	if h.pinsErr != nil {
		return fmt.Errorf("can't tell what keeps the server reachable, so Dockwell won't narrow it: %w", h.pinsErr)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	next := m.confirmed.clone()
	for i := range edits {
		edit := &edits[i]
		if edit.Ref.Kind == firewall.PolicyKind {
			policy, _ := edit.Spec.(*resourcev1.FirewallPolicy)
			if policy.GetUfwEvidence() != next.Policy.GetUfwEvidence() {
				// The ownership switch has its own checks against the complete
				// imported or restored policy in CheckPolicy.
				return nil
			}
		}
	}
	nets, err := m.networksLocked(ctx, h)
	if err != nil {
		return err
	}
	for i := range edits {
		edit := &edits[i]
		var before proto.Message
		switch edit.Ref.Kind {
		case firewall.Kind:
			if rule := next.Rules[edit.Ref.Name]; rule != nil {
				before = rule
			}
		case firewall.PolicyKind:
			if next.Policy != nil {
				before = next.Policy
			}
		default:
			continue
		}
		if resource.Equal(before, edit.Spec) {
			continue
		}
		setFirewall(&next, edit.Ref, edit.Spec)
		pins := nextPins(&next, h.pins, nets.Subnets)
		if err := m.check(next, pins); err != nil {
			step := "the firewall step for " + edit.Ref.Name
			if edit.Ref.Kind == firewall.PolicyKind {
				step = "the firewall policy change"
				old, _ := before.(*resourcev1.FirewallPolicy)
				if !old.GetDenyEverythingElse() && next.Policy.GetDenyEverythingElse() {
					step = "turning on deny everything else"
				}
			}
			plain := strings.ToUpper(step[:1]) + step[1:] + " could cut off access because " + strings.TrimSuffix(err.Error(), ".") + "."
			return resource.PlainlyBecause(firewall.ReasonStepWouldCutAccess, plain, fmt.Errorf("%s could cut off access because %w", step, err))
		}
	}
	return nil
}

// sshPortsOr22 are SSH's ports, or 22 where Dockwell found none.
func sshPortsOr22(ports []uint16) []uint16 {
	if len(ports) == 0 {
		return []uint16{22}
	}
	return ports
}

// allowsFromAnywhere reports a rule that lets a TCP port in from anywhere.
func allowsFromAnywhere(s state, port uint16) bool {
	for _, r := range s.Rules {
		if !isDeny(r) && matchesPort(r, "tcp", port) && len(r.GetSources()) == 0 {
			return true
		}
	}
	return false
}

// allows reports a rule that lets a TCP port in, from anywhere or from some.
func allows(s state, port uint16) bool {
	for _, r := range s.Rules {
		if !isDeny(r) && matchesPort(r, "tcp", port) {
			return true
		}
	}
	return false
}

// narrowsSSH reports if an SSH port would be closed to any source.
func narrowsSSH(s state, ports []uint16) bool {
	for _, port := range sshPortsOr22(ports) {
		if allowsFromAnywhere(s, port) {
			continue
		}
		if s.Policy.GetDenyEverythingElse() {
			return true
		}
		for _, r := range s.Rules {
			if isDeny(r) && matchesPort(r, "tcp", port) {
				return true
			}
		}
	}
	return false
}

// broadlyNarrowsSSH is a narrowed default for SSH, as opposed to a deny of
// named addresses. Only a narrowed default can make SSH open only from pins
// and allows.
func broadlyNarrowsSSH(s state, ports []uint16) bool {
	for _, port := range sshPortsOr22(ports) {
		if allowsFromAnywhere(s, port) {
			continue
		}
		if s.Policy.GetDenyEverythingElse() {
			return true
		}
		for _, r := range s.Rules {
			if isDeny(r) && matchesPort(r, "tcp", port) && (len(r.GetSources()) == 0 ||
				slices.Contains(r.GetSources(), "0.0.0.0/0") || slices.Contains(r.GetSources(), "::/0")) {
				return true
			}
		}
	}
	return false
}

func ruleCovers(r *resourcev1.FirewallRule, address netip.Addr) bool {
	return len(r.GetSources()) == 0 ||
		slices.ContainsFunc(r.GetSources(), func(source string) bool { return firewall.SourceContains(source, address) })
}

func (m *Manager) check(s state, pins Pins) error {
	if s.UFW != nil {
		return m.checkUFWAccess(s, pins)
	}
	return check(s, pins, m.PanelOverSSH)
}

// check refuses a rule that would deny a control plane listener or narrow
// SSH without a way in. On an SSH-only panel, a deny of named addresses must
// also leave the SSH peers the agent knows able to reconnect.
func check(s state, p Pins, panelOverSSH bool) error {
	names := slices.Sorted(maps.Keys(s.Rules))
	ports := sshPortsOr22(p.SSHPorts)
	if panelOverSSH {
		for _, port := range ports {
			if broadlyNarrowsSSH(s, []uint16{port}) && !allows(s, port) {
				return fmt.Errorf("the panel on this server has no domain and this would restrict new SSH connections. Add a rule that allows port %d from where you connect, then plan again", port)
			}
			for _, name := range names {
				r := s.Rules[name]
				if !isDeny(r) || !matchesPort(r, "tcp", port) || len(r.GetSources()) == 0 {
					continue
				}
				for _, peer := range p.SSHFrom {
					if ruleCovers(r, peer.Addr()) && !slices.ContainsFunc(names, func(name string) bool {
						allow := s.Rules[name]
						return !isDeny(allow) && matchesPort(allow, "tcp", port) && ruleCovers(allow, peer.Addr())
					}) {
						return fmt.Errorf("%s includes SSH address %s, which may be in use for the panel. Leave that address out or allow it on TCP port %d", name, peer.Addr(), port)
					}
				}
			}
		}
	}
	for _, name := range names {
		r := s.Rules[name]
		if isDeny(r) && protocolOf(r) == "tcp" && slices.Contains(p.Own, portOf(r)) {
			return fmt.Errorf("this would deny port %d, which the control plane on this server listens on, for the panel or its agents. Leave that port out", portOf(r))
		}
	}
	if len(p.SSHFrom) > 0 || !narrowsSSH(s, p.SSHPorts) {
		return nil
	}
	if len(p.SSHPorts) == 0 {
		return errNoSSH
	}
	return errNoSession
}

var (
	errNoSession = errors.New("nobody is signed in to this server over SSH from outside it now, and nobody was when its firewall last changed, so Dockwell can't tell whose address to keep reaching SSH. Sign in over SSH from where you'll come in, or add a rule that allows SSH's port, then plan this again")
	errNoSSH     = errors.New("this server has no SSH server listening that Dockwell knows of, so Dockwell can't tell which port to keep reachable. If SSH runs here under another name, add a rule that allows its port first, then plan this again")
)

// saveConfirmed records a state as confirmed, and the table it loaded as, for
// the unit that loads it at boot. Both are written in full first, and
// confirmed.json is renamed into place last but one: if confirmed.nft won't
// follow, the old record goes back, so the two never disagree.
func (m *Manager) saveConfirmed(c confirmedState) error {
	script, err := c.table.Script()
	if err != nil {
		return fmt.Errorf("can't write the confirmed table for the server's start: %w", err)
	}
	data, err := json.MarshalIndent(encodeConfirmed(c), "", "  ")
	if err != nil {
		return err
	}
	jsonPath, nftPath := filepath.Join(m.Dir, "confirmed.json"), filepath.Join(m.Dir, "confirmed.nft")
	old, err := os.ReadFile(jsonPath) //nolint:gosec // the agent's own folder
	had := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("can't read what was confirmed before: %w", err)
	}
	if err := stage(nftPath+".new", []byte(script)); err != nil {
		return fmt.Errorf("can't record the firewall as confirmed: %w", err)
	}
	if err := stage(jsonPath+".new", data); err != nil {
		_ = os.Remove(nftPath + ".new")
		return fmt.Errorf("can't record the firewall as confirmed: %w", err)
	}
	if err := os.Rename(jsonPath+".new", jsonPath); err != nil {
		_ = os.Remove(jsonPath + ".new")
		_ = os.Remove(nftPath + ".new")
		return fmt.Errorf("can't record the firewall as confirmed: %w", err)
	}
	if err := os.Rename(nftPath+".new", nftPath); err != nil {
		_ = os.Remove(nftPath + ".new")
		var back error
		if had {
			back = writeFile(jsonPath, old)
		} else {
			back = os.Remove(jsonPath)
		}
		if back != nil {
			m.logger().Error("can't put back what was confirmed before on disk, so the agent loads the change at its next start", slog.String("error", back.Error()))
		}
		return fmt.Errorf("can't record the firewall's table as confirmed: %w", err)
	}
	return nil
}

// waitingFile is waiting.json: the change that waits, and which wait of it.
type waitingFile struct {
	SSH    *SSHChange `json:"ssh,omitempty"`
	Change string     `json:"change"`
	Wait   string     `json:"wait,omitempty"`
}

func (m *Manager) saveWaiting(change, wait string, ssh *SSHChange) error {
	if err := writeJSON(filepath.Join(m.Dir, "waiting.json"), waitingFile{Change: change, Wait: wait, SSH: ssh}); err != nil {
		return fmt.Errorf("can't record the change to the firewall before it loads, so it doesn't load: %w", err)
	}
	return nil
}

func (m *Manager) removeWaiting() error {
	if err := os.Remove(filepath.Join(m.Dir, "waiting.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// stored is what was confirmed as it's kept on disk: each spec as protojson,
// the pins it keeps, and the table it loaded as.
type stored struct {
	SSH          json.RawMessage            `json:"ssh,omitempty"`
	SSHOpen      []netip.Prefix             `json:"ssh_open,omitempty"`
	SSHRulePorts map[string]uint16          `json:"ssh_rule_ports,omitempty"`
	Wait         string                     `json:"wait,omitempty"`
	Rules        map[string]json.RawMessage `json:"rules,omitempty"`
	Policy       json.RawMessage            `json:"policy,omitempty"`
	Pinned       Pinned                     `json:"pinned,omitzero"`
	Table        *nftables.Table            `json:"table,omitempty"`
}

func encodeConfirmed(c confirmedState) stored {
	out := stored{Wait: c.wait, SSHOpen: c.SSHOpen, Rules: map[string]json.RawMessage{}, Pinned: c.Pinned, Table: &c.table}
	for name, r := range c.Rules {
		b, _ := protojson.Marshal(r)
		out.Rules[name] = b
	}
	if c.Policy != nil {
		out.Policy, _ = protojson.Marshal(c.Policy)
	}
	if c.SSH != nil {
		out.SSH, _ = protojson.Marshal(c.SSH)
	}
	return out
}

func decodeConfirmed(b []byte, v any) error {
	var in stored
	if err := json.Unmarshal(b, &in); err != nil {
		return err
	}
	c := v.(*confirmedState)
	c.wait, c.Pinned, c.SSHOpen = in.Wait, in.Pinned, in.SSHOpen
	if len(in.SSH) != 0 {
		c.SSH = &resourcev1.SshConfig{}
		if err := protojson.Unmarshal(in.SSH, c.SSH); err != nil {
			return fmt.Errorf("SSH settings: %w", err)
		}
	}
	c.Rules = map[string]*resourcev1.FirewallRule{}
	for name, raw := range in.Rules {
		r := &resourcev1.FirewallRule{}
		if err := protojson.Unmarshal(raw, r); err != nil {
			return fmt.Errorf("rule %s: %w", name, err)
		}
		// Older agents stored a kept SSH port separately from the rule.
		if port := in.SSHRulePorts[name]; port != 0 {
			r.Port = uint32(port)
		}
		c.Rules[name] = r
	}
	if len(in.Policy) > 0 {
		c.Policy = &resourcev1.FirewallPolicy{}
		if err := protojson.Unmarshal(in.Policy, c.Policy); err != nil {
			return fmt.Errorf("the policy: %w", err)
		}
	}
	if in.Table != nil {
		c.table = *in.Table
		c.UFW = c.table.UFW
		for i := range c.table.Denies {
			deny := &c.table.Denies[i]
			name := strings.TrimPrefix(deny.Name, "rule ")
			reviewed := reviewedProxyPorts(c.Rules[name])
			if !slices.Equal(deny.ExceptTCPPorts, reviewed) {
				for _, port := range deny.ExceptTCPPorts {
					if !slices.Contains(reviewed, port) {
						if c.unreviewedExceptions == nil {
							c.unreviewedExceptions = make(map[string][]uint16)
						}
						c.unreviewedExceptions[name] = append(c.unreviewedExceptions[name], port)
					}
				}
				deny.ExceptTCPPorts = reviewed
				c.rewriteTable = true
			}
		}
	} else if !c.empty() {
		return errors.New("it has rules, and not the table they loaded as")
	}
	return nil
}

func readJSON(path string, v any, decode func([]byte, any) error) error {
	b, err := os.ReadFile(path) //nolint:gosec // the agent's own folder
	if errors.Is(err, os.ErrNotExist) {
		if c, ok := v.(*confirmedState); ok {
			*c = confirmedState{state: state{Rules: map[string]*resourcev1.FirewallRule{}}}
		}
		return nil
	}
	if err != nil {
		return err
	}
	if err := decode(b, v); err != nil {
		return fmt.Errorf("can't read %s: %w. Move it aside, and the agent starts from nothing confirmed", path, err)
	}
	return nil
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(path, b)
}

// writeFile replaces a file whole, so a crash leaves the old one or the new.
func writeFile(path string, b []byte) error {
	if err := stage(path+".new", b); err != nil {
		return err
	}
	return os.Rename(path+".new", path)
}

// stage writes a file in full, to disk.
func stage(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec // the agent's own folder
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
