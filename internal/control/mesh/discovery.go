// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/docker"
	agenthealth "github.com/dockwell/dockwell/internal/health"
	addresses "github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
)

type dnsScope struct {
	environment, project string
}

type dnsReplica struct {
	placement              store.MeshService
	address                netip.Addr
	container              string
	subnet                 *agentv1.MeshNetwork
	needsRedeploy, serving bool
}

type dnsDrain struct {
	containers []string
	until      time.Time // zero until the step releases its drain
}

type dnsHealth interface {
	Health(server string) (agenthealth.Report, bool)
}

func (m *Manager) admissions() map[string]bool {
	if m.fleet == nil {
		return nil
	}
	return m.fleet.Admissions()
}

// Discovery uses the authenticated workload-health reports to derive DNS records.
func (m *Manager) Discovery(health dnsHealth) { m.health = health }

// HealthChanged wakes policy reconciliation after a workload report.
func (m *Manager) HealthChanged(server string) {
	m.mu.Lock()
	active := m.dnsActive
	m.mu.Unlock()
	if m.health == nil || !active {
		return
	}
	report, _ := m.health.Health(server)
	var fields strings.Builder
	fmt.Fprintf(&fields, "%t %t", report.Said, report.DockerUnreadableSince.IsZero())
	for _, item := range report.Instances {
		fmt.Fprintf(&fields, "\x00%s/%s/%s %d %t %q", item.GetProject(), item.GetService(), item.GetContainerId(),
			item.GetState(), item.GetMeshDnsNeedsRedeploy(), meshAddresses(item))
	}
	sum := sha256.Sum256([]byte(fields.String()))
	m.mu.Lock()
	if m.dnsInputs == nil {
		m.dnsInputs = map[string][32]byte{}
	}
	changed := m.dnsInputs[server] != sum
	m.dnsInputs[server] = sum
	active = m.dnsActive
	m.mu.Unlock()
	if active && changed {
		m.signal()
	}
}

// DrainDNS withdraws an outgoing replica before its rollout step stops it.
func (m *Manager) DrainDNS(ctx context.Context, ref resource.Ref, server string) (func(bool), error) {
	if m.health == nil || m.fleet != nil && len(m.fleet.List()) < 2 {
		return func(bool) {}, nil
	}
	key := store.MeshService{Server: server, Scope: ref.Scope, Name: ref.Name}
	m.mu.Lock()
	known, found := m.dnsLast[server]
	m.mu.Unlock()
	if !found && m.db != nil {
		err := m.db.View(ctx, func(tx *store.Tx) error {
			networks, err := tx.MeshNetworks(ctx)
			if err != nil || networks[server] == "" {
				return err
			}
			var report agentv1.MeshReport
			if err := protojson.Unmarshal([]byte(networks[server]), &report); err != nil {
				return err
			}
			known = report.GetDnsObservations()
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	var leaving, ips []string
	for _, item := range known {
		if item.GetScope() == key.Scope && item.GetService() == key.Name && item.GetServing() {
			leaving = append(leaving, item.GetContainer())
			ips = append(ips, item.GetAddress())
		}
	}
	if len(ips) == 0 {
		return func(bool) {}, nil
	}
	current := &dnsDrain{containers: leaving}
	m.drains.Store(key, current)
	watching := m.withdrawDNS(ips)
	m.signal()
	finish := func(stopped bool) {
		if stopped {
			m.drains.CompareAndSwap(key, current, &dnsDrain{containers: leaving, until: time.Now().Add(time.Minute)})
		} else {
			m.drains.CompareAndDelete(key, current)
		}
		m.signal()
	}
	if err := m.waitWithdrawn(ctx, watching); err != nil {
		finish(false)
		return nil, err
	}
	return finish, nil
}

func (m *Manager) withdrawDNS(ips []string) map[string]*stream {
	m.mu.Lock()
	defer m.mu.Unlock()
	watching := map[string]*stream{}
	match := func(r *agentv1.MeshDNSRecord) bool { return slices.Contains(ips, r.GetAddress()) }
	for id, stream := range m.streams {
		last := stream.last
		if !slices.ContainsFunc(last.GetDnsRecords(), match) {
			continue
		}
		next := proto.CloneOf(last)
		next.DnsRecords = slices.DeleteFunc(next.DnsRecords, match)
		stream.replace(next)
		watching[id] = stream
	}
	return watching
}

func (m *Manager) waitWithdrawn(ctx context.Context, watching map[string]*stream) error {
	if len(watching) == 0 {
		// A restart can leave records cached on disconnected agents.
		return waitDNS(ctx, addresses.DNSTTL)
	}
	poll := time.NewTicker(100 * time.Millisecond)
	defer poll.Stop()
	limit := time.NewTimer(3 * time.Second)
	defer limit.Stop()
	for {
		m.mu.Lock()
		for id, stream := range watching {
			if m.streams[id] != stream || bytes.Equal(m.reports[id].GetApplied(), addresses.PolicyDigest(stream.last)) {
				delete(watching, id)
			}
		}
		m.mu.Unlock()
		if len(watching) == 0 {
			return waitDNS(ctx, addresses.DNSTTL)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-limit.C:
			return waitDNS(ctx, addresses.DNSTTL)
		case <-poll.C:
		}
	}
}

func waitDNS(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (m *Manager) isDNSDraining(item store.MeshService, container string, now time.Time) bool {
	d, _ := m.drains.Load(item)
	drain, ok := d.(*dnsDrain)
	return ok && (drain.until.IsZero() || now.Before(drain.until) && slices.Contains(drain.containers, container))
}

func (s *snapshot) discoveryInputs(ctx context.Context, tx *store.Tx) error {
	tree, err := scope.Load(ctx, tx)
	if err != nil {
		return err
	}
	s.dnsNames = map[string]dnsScope{}
	for _, p := range tree.Projects {
		for _, e := range p.Environments {
			s.dnsNames[e.ID] = dnsScope{environment: e.Name, project: p.Name}
		}
	}
	s.dnsServices, err = tx.MeshServices(ctx)
	return err
}

func (m *Manager) collectDNS(s *snapshot) {
	if m.health == nil {
		return
	}
	now := time.Now()
	m.drains.Range(func(key, value any) bool {
		d := value.(*dnsDrain)
		if !d.until.IsZero() && now.After(d.until) {
			m.drains.CompareAndDelete(key, d)
		}
		return true
	})
	placements := map[store.MeshService]bool{}
	for _, item := range s.dnsServices {
		placements[item] = true
	}
	for server, rows := range s.dnsStored {
		for _, row := range rows {
			key := store.MeshService{Server: server, Scope: row.GetScope(), Name: row.GetService()}
			if !placements[key] || m.isDNSDraining(key, row.GetContainer(), now) {
				continue
			}
			ip, _ := netip.ParseAddr(row.GetAddress())
			subnet := validDNSAddress(s.networks[server], key.Scope, ip)
			if subnet != nil || row.GetNeedsRedeploy() {
				s.dnsReplicas = append(s.dnsReplicas, dnsReplica{
					placement: key, address: ip, container: row.GetContainer(), subnet: subnet,
					needsRedeploy: row.GetNeedsRedeploy(), serving: row.GetServing() && subnet != nil,
				})
			}
		}
	}
	m.mu.Lock()
	m.dnsLast = s.dnsStored
	m.mu.Unlock()
}

func validDNSAddress(networks []*agentv1.MeshNetwork, env string, ip netip.Addr) *agentv1.MeshNetwork {
	if !ip.Is4() {
		return nil
	}
	for _, n := range networks {
		prefix, _ := netip.ParsePrefix(n.GetSubnet())
		if n.GetScope() == env && prefix.Contains(ip) && ip != prefix.Addr() && ip != prefix.Addr().Next() {
			return n
		}
	}
	return nil
}

// Last validated observations survive disconnects and control-server restarts.
// A fresh report, including an empty one, replaces the previous observation.
func (m *Manager) observations(s *snapshot, server string, previous []*agentv1.MeshDNSObservation) []*agentv1.MeshDNSObservation {
	if m.health == nil {
		return previous
	}
	report, _ := m.health.Health(server)
	if meshReport := s.reports[server]; meshReport != nil && !meshReport.GetRunning() {
		return previous
	}
	if !report.Said || time.Since(report.ReceivedAt) > 3*agenthealth.DefaultRefresh || !report.DockerUnreadableSince.IsZero() {
		return previous
	}
	placements := map[[2]string]store.MeshService{}
	for _, item := range s.dnsServices {
		if item.Server == server {
			placements[[2]string{docker.Project(item.Scope), item.Name}] = item
		}
	}
	var out []*agentv1.MeshDNSObservation
	for _, instance := range report.Instances {
		item, ok := placements[[2]string{instance.GetProject(), instance.GetService()}]
		if !ok {
			continue
		}
		state := instance.GetState()
		serving := state == v1.HealthState_HEALTH_STATE_HEALTHY || state == v1.HealthState_HEALTH_STATE_NO_CHECK
		needs := instance.GetMeshDnsNeedsRedeploy()
		if !serving && !needs {
			continue
		}
		initial := len(out)
		for _, raw := range meshAddresses(instance) {
			ip, _ := netip.ParseAddr(raw)
			if validDNSAddress(s.networks[server], item.Scope, ip) != nil {
				out = append(out, &agentv1.MeshDNSObservation{
					Scope: item.Scope, Service: item.Name, Container: instance.GetContainerId(),
					Address: ip.String(), Serving: serving, NeedsRedeploy: needs,
				})
			}
		}
		if needs && initial == len(out) {
			out = append(out, &agentv1.MeshDNSObservation{Scope: item.Scope, Service: item.Name, Container: instance.GetContainerId(), NeedsRedeploy: true})
		}
	}
	return out
}

func meshAddresses(instance *v1.InstanceHealth) []string {
	if all := instance.GetMeshAddresses(); len(all) > 0 {
		return all[:min(len(all), 64)]
	}
	return []string{instance.GetMeshAddress()}
}

type dnsApp struct {
	name          string
	needsRedeploy bool
}

// DNSInfo is the app's private name and whether some of its workloads need discovery.
func (m *Manager) DNSInfo(ref resource.Ref) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	info := m.publishedDNS[ref]
	return info.name, info.needsRedeploy
}

func (s snapshot) dnsRecords(server string, peers []*agentv1.MeshPeer) []*agentv1.MeshDNSRecord {
	if s.dnsHeld[server] {
		return nil
	}
	var out []*agentv1.MeshDNSRecord
	reachable := map[string][]*agentv1.MeshLink{server: nil}
	for _, peer := range peers {
		reachable[peer.GetServerId()] = peer.GetLinks()
	}
	for _, record := range s.dnsReplicas {
		item := record.placement
		if !record.serving {
			continue
		}
		links, ok := reachable[item.Server]
		if !ok {
			continue
		}
		n := s.dnsNames[item.Scope]
		if n.environment == "" || n.project == "" {
			continue
		}
		out = append(out, addresses.RecordsForReplica(item.Server, item.Name, n.environment, n.project,
			record.address.String(), record.subnet, s.networks[server], links)...)
	}
	slices.SortFunc(out, func(a, b *agentv1.MeshDNSRecord) int {
		return cmp.Or(strings.Compare(a.GetName(), b.GetName()), strings.Compare(a.GetAddress(), b.GetAddress()))
	})
	return slices.CompactFunc(out, func(a, b *agentv1.MeshDNSRecord) bool {
		return a.GetName() == b.GetName() && a.GetAddress() == b.GetAddress() && slices.Equal(a.GetSources(), b.GetSources())
	})
}
