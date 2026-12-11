// SPDX-License-Identifier: AGPL-3.0-only

//go:build linux

package mesh

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/dockwell/dockwell/internal/agent/hosttool"
	"github.com/dockwell/dockwell/internal/agent/nftables"
)

const (
	dbLeaseInetTable   = "inet dockwell_db_lease"
	dbLeaseBridgeTable = "bridge dockwell_db_lease"
)

type leaseTuple struct {
	addr netip.Addr
	port uint16
}

func parseLeaseTuple(addr string, port uint32) (leaseTuple, error) {
	ip, err := netip.ParseAddr(strings.TrimSpace(addr))
	if err != nil || !ip.Is4() {
		return leaseTuple{}, fmt.Errorf("invalid IPv4 address %q for database failover lease guard", addr)
	}
	if port == 0 || port > 65535 {
		return leaseTuple{}, fmt.Errorf("invalid TCP port %d for database failover lease guard", port)
	}
	return leaseTuple{addr: ip, port: uint16(port)}, nil
}

func (t leaseTuple) nftElem() string {
	return fmt.Sprintf("%s . %d", t.addr, t.port)
}

func leaseTimeoutArg(ttl time.Duration) string {
	ms := ttl.Milliseconds()
	if ms < 100 {
		ms = 100
	}
	if ms%1000 == 0 {
		return fmt.Sprintf("%ds", ms/1000)
	}
	return fmt.Sprintf("%dms", ms)
}

// KernelLeaseGuard enforces the Layer 2 Linux kernel nftables expiring-set
// backstop for armed primary databases (ADR 0137). Even if the Dockwell agent
// process is SIGKILLed or paused, the kernel timer expires after 30 s and
// drops all TCP traffic to and from the guarded primary IP:port across both
// same-bridge (bridge hook) and routed/mesh/host (inet hook) paths.
type KernelLeaseGuard struct {
	Tools *hosttool.Runner
	Fake  bool

	mu        sync.Mutex
	installed bool
	guarded   map[leaseTuple]struct{}
}

// Probe checks that this Linux host's nftables and kernel support inet and
// bridge tables with ipv4_addr . inet_service timeout sets.
func (g *KernelLeaseGuard) Probe(ctx context.Context) error {
	if g.Fake {
		return nil
	}
	return g.runNft(ctx, databaseLeaseProbeScript(), true)
}

// Guard ensures the Layer 2 tables exist, adds addr:port to @guarded, and
// activates @active for ttl (or leaves @active absent when ttl <= 0 so traffic
// is dropped immediately until a valid lease is renewed).
func (g *KernelLeaseGuard) Guard(ctx context.Context, addr string, port uint32, ttl time.Duration) error {
	tuple, err := parseLeaseTuple(addr, port)
	if err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.guarded == nil {
		g.guarded = make(map[leaseTuple]struct{})
	}
	g.guarded[tuple] = struct{}{}
	if g.Fake {
		g.installed = true
		return nil
	}
	script := databaseLeaseGuardScript(tuple, ttl)
	if err := g.runNft(ctx, script, false); err != nil {
		return err
	}
	g.installed = true
	return nil
}

// Refresh resets the kernel timeout on addr:port in @active atomically.
func (g *KernelLeaseGuard) Refresh(ctx context.Context, addr string, port uint32, ttl time.Duration) error {
	tuple, err := parseLeaseTuple(addr, port)
	if err != nil {
		return err
	}
	if ttl <= 0 {
		return g.DropActive(ctx, addr, port)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.guarded == nil {
		g.guarded = make(map[leaseTuple]struct{})
	}
	g.guarded[tuple] = struct{}{}
	if g.Fake {
		g.installed = true
		return nil
	}
	if !g.installed {
		if err := g.runNft(ctx, databaseLeaseGuardScript(tuple, ttl), false); err != nil {
			return err
		}
		g.installed = true
		return nil
	}
	if err := g.runNft(ctx, databaseLeaseRefreshScript(tuple, ttl), false); err != nil {
		// If an external firewall reload removed the tables, recreate them now.
		if guardErr := g.runNft(ctx, databaseLeaseGuardScript(tuple, ttl), false); guardErr != nil {
			return errors.Join(err, guardErr)
		}
	}
	return nil
}

// DropActive removes addr:port from @active immediately while keeping it in
// @guarded so all TCP traffic to/from the primary is dropped at once.
func (g *KernelLeaseGuard) DropActive(ctx context.Context, addr string, port uint32) error {
	tuple, err := parseLeaseTuple(addr, port)
	if err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.Fake {
		return nil
	}
	if !g.installed {
		if err := g.runNft(ctx, databaseLeaseGuardScript(tuple, 0), false); err != nil {
			return err
		}
		g.installed = true
		return nil
	}
	if err := g.runNft(ctx, databaseLeaseDropActiveScript(tuple), false); err != nil {
		if guardErr := g.runNft(ctx, databaseLeaseGuardScript(tuple, 0), false); guardErr != nil {
			return errors.Join(err, guardErr)
		}
	}
	return nil
}

// TrackGuarded registers an existing guarded tuple in memory (used by one-shot
// local CLI disarm commands so removing one database never tears down the lease
// tables while another primary on the same server stays armed).
func (g *KernelLeaseGuard) TrackGuarded(addr string, port uint32) {
	tuple, err := parseLeaseTuple(addr, port)
	if err != nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.guarded == nil {
		g.guarded = make(map[leaseTuple]struct{})
	}
	g.guarded[tuple] = struct{}{}
	g.installed = true
}

// Teardown removes both database lease nftables tables unconditionally when no
// armed primaries remain on this server.
func (g *KernelLeaseGuard) Teardown(ctx context.Context) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.guarded = nil
	if g.Fake {
		g.installed = false
		return nil
	}
	if err := g.runNft(ctx, databaseLeaseTeardownScript(), false); err != nil {
		return err
	}
	g.installed = false
	return nil
}

// Unguard removes addr:port from @guarded and @active, and deletes the lease
// tables once no databases remain guarded on this server.
func (g *KernelLeaseGuard) Unguard(ctx context.Context, addr string, port uint32) error {
	tuple, err := parseLeaseTuple(addr, port)
	if err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.guarded, tuple)
	if g.Fake {
		if len(g.guarded) == 0 {
			g.installed = false
		}
		return nil
	}
	if len(g.guarded) == 0 {
		if err := g.runNft(ctx, databaseLeaseTeardownScript(), false); err != nil {
			return err
		}
		g.installed = false
		return nil
	}
	if !g.installed {
		return nil
	}
	return g.runNft(ctx, databaseLeaseRemoveTupleScript(tuple), false)
}

func (g *KernelLeaseGuard) runNft(ctx context.Context, script string, check bool) error {
	if g.Tools == nil {
		return errors.New("nftables runner is unavailable")
	}
	args := []string{"-f", "-"}
	if check {
		args = append([]string{"-c"}, args...)
	}
	res, err := g.Tools.Run(ctx, nftables.Tool, 10*time.Second, []byte(script), args...)
	if err != nil {
		return err
	}
	if res.Code != 0 {
		return hosttool.Fail("nft", res)
	}
	return nil
}

func databaseLeaseProbeScript() string {
	return databaseLeaseTableScript("inet dockwell_db_lease_probe", "bridge dockwell_db_lease_probe") +
		"add element inet dockwell_db_lease_probe guarded { 192.0.2.1 . 5432 }\n" +
		"add element inet dockwell_db_lease_probe active { 192.0.2.1 . 5432 timeout 30s }\n" +
		"add element bridge dockwell_db_lease_probe guarded { 192.0.2.1 . 5432 }\n" +
		"add element bridge dockwell_db_lease_probe active { 192.0.2.1 . 5432 timeout 30s }\n"
}

func databaseLeaseTableScript(inetTable, bridgeTable string) string {
	var b strings.Builder
	fmt.Fprintf(&b, `table %s {
  set guarded {
    type ipv4_addr . inet_service
  }
  set active {
    type ipv4_addr . inet_service
    flags timeout
  }
  chain forward {
    type filter hook forward priority -170; policy accept;
  }
  chain input {
    type filter hook input priority -170; policy accept;
  }
  chain output {
    type filter hook output priority -170; policy accept;
  }
}
flush chain %s forward
flush chain %s input
flush chain %s output
add rule %s forward ip protocol tcp ip daddr . tcp dport @guarded ip daddr . tcp dport != @active drop
add rule %s forward ip protocol tcp ip saddr . tcp sport @guarded ip saddr . tcp sport != @active drop
add rule %s input ip protocol tcp ip saddr . tcp sport @guarded ip saddr . tcp sport != @active drop
add rule %s output ip protocol tcp ip daddr . tcp dport @guarded ip daddr . tcp dport != @active drop
table %s {
  set guarded {
    type ipv4_addr . inet_service
  }
  set active {
    type ipv4_addr . inet_service
    flags timeout
  }
  chain forward {
    type filter hook forward priority -170; policy accept;
  }
}
flush chain %s forward
add rule %s forward ether type ip ip protocol tcp ip daddr . tcp dport @guarded ip daddr . tcp dport != @active drop
add rule %s forward ether type ip ip protocol tcp ip saddr . tcp sport @guarded ip saddr . tcp sport != @active drop
`,
		inetTable, inetTable, inetTable, inetTable,
		inetTable, inetTable, inetTable, inetTable,
		bridgeTable, bridgeTable, bridgeTable, bridgeTable,
	)
	return b.String()
}

func databaseLeaseGuardScript(tuple leaseTuple, ttl time.Duration) string {
	var b strings.Builder
	b.WriteString(databaseLeaseTableScript(dbLeaseInetTable, dbLeaseBridgeTable))
	elem := tuple.nftElem()
	for _, tbl := range []string{dbLeaseInetTable, dbLeaseBridgeTable} {
		fmt.Fprintf(&b, "add element %s guarded { %s }\n", tbl, elem)
		if ttl > 0 {
			writeAtomicActiveRefresh(&b, tbl, elem, ttl)
		} else {
			writeAtomicActiveDelete(&b, tbl, elem)
		}
	}
	return b.String()
}

func databaseLeaseRefreshScript(tuple leaseTuple, ttl time.Duration) string {
	var b strings.Builder
	elem := tuple.nftElem()
	for _, tbl := range []string{dbLeaseInetTable, dbLeaseBridgeTable} {
		writeAtomicActiveRefresh(&b, tbl, elem, ttl)
	}
	return b.String()
}

func databaseLeaseDropActiveScript(tuple leaseTuple) string {
	var b strings.Builder
	elem := tuple.nftElem()
	for _, tbl := range []string{dbLeaseInetTable, dbLeaseBridgeTable} {
		writeAtomicActiveDelete(&b, tbl, elem)
	}
	return b.String()
}

func databaseLeaseRemoveTupleScript(tuple leaseTuple) string {
	var b strings.Builder
	elem := tuple.nftElem()
	for _, tbl := range []string{dbLeaseInetTable, dbLeaseBridgeTable} {
		fmt.Fprintf(&b, "add element %s guarded { %s }\n", tbl, elem)
		fmt.Fprintf(&b, "delete element %s guarded { %s }\n", tbl, elem)
		writeAtomicActiveDelete(&b, tbl, elem)
	}
	return b.String()
}

func databaseLeaseTeardownScript() string {
	return fmt.Sprintf("table %s {}\ndelete table %s\ntable %s {}\ndelete table %s\n",
		dbLeaseInetTable, dbLeaseInetTable, dbLeaseBridgeTable, dbLeaseBridgeTable)
}

func writeAtomicActiveRefresh(b *strings.Builder, tbl, elem string, ttl time.Duration) {
	dur := leaseTimeoutArg(ttl)
	// Ensure presence, remove the old timer, then insert with the new TTL in
	// one atomic nftables batch so no packet observes a gap and older nft
	// binaries never fail with ENOENT.
	fmt.Fprintf(b, "add element %s active { %s timeout %s }\n", tbl, elem, dur)
	fmt.Fprintf(b, "delete element %s active { %s }\n", tbl, elem)
	fmt.Fprintf(b, "add element %s active { %s timeout %s }\n", tbl, elem, dur)
}

func writeAtomicActiveDelete(b *strings.Builder, tbl, elem string) {
	fmt.Fprintf(b, "add element %s active { %s timeout 1s }\n", tbl, elem)
	fmt.Fprintf(b, "delete element %s active { %s }\n", tbl, elem)
}
