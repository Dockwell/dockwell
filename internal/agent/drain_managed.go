// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/drain"
)

const maxManaged = 256

func (d *drainManager) managedPath() string { return filepath.Join(d.dir, "managed", "ids") }

// The overflow mark and the IDs are one authenticated, atomic write.
// An adoption that could not be recorded remains in Adopted, even after
// release, until a complete inventory proves the mark can be cleared.
type managedRecord struct {
	IDs      []string
	Overflow bool
	// Rebuilt is the number of leading IDs excluded by the last rebuild.
	// Later adoptions do not prolong the notice after those IDs disappear.
	Rebuilt int `json:",omitempty"`
}

func (m *managedRecord) UnmarshalJSON(b []byte) error {
	// Older records held the IDs alone.
	if len(b) > 0 && b[0] == '[' {
		return json.Unmarshal(b, &m.IDs)
	}
	type record managedRecord
	return json.Unmarshal(b, (*record)(m))
}

func (m *managedRecord) add(id string) bool {
	if !docker.IsFullID(id) || slices.Contains(m.IDs, id) {
		return true
	}
	if len(m.IDs) == maxManaged {
		m.Overflow = true
		return false
	}
	m.IDs = append(m.IDs, id)
	return true
}

// Keep only IDs excluded by the inventory in the notice's prefix.
// An overflow tombstone may already be in the list from EachTaken.
func (m *managedRecord) addRebuilt(id string) bool {
	if !m.add(id) {
		return false
	}
	if i := slices.Index(m.IDs, id); i >= m.Rebuilt {
		m.IDs[i], m.IDs[m.Rebuilt] = m.IDs[m.Rebuilt], m.IDs[i]
		m.Rebuilt++
	}
	return true
}

// bootManaged runs before any bindings can disappear. A missing file in
// an existing directory is damage, not a fresh installation. Never replace
// unreadable history with a guess from the containers still adopted.
func (d *drainManager) bootManaged() {
	d.reading.Lock()
	defer d.reading.Unlock()
	d.managedMu.Lock()
	defer d.managedMu.Unlock()
	adopted := d.docker.Adopted
	if adopted != nil {
		adopted.BeforeTake = d.beforeTake
		adopted.BeforeForget = d.beforeForget
	}
	// A nil list means there is no usable history yet. A successful
	// inventory can rebuild it, even when no containers are present.
	d.managed = managedRecord{}
	d.managedFailure = "managed_read"
	var m managedRecord
	err := d.store.OpenLocalAtMost(d.managedPath(), "managed", d.server, 32<<10, &m)
	if errors.Is(err, os.ErrNotExist) {
		if _, err := os.Stat(filepath.Dir(d.managedPath())); !errors.Is(err, os.ErrNotExist) {
			return
		}
		m.IDs = []string{}
	} else if err != nil || m.IDs == nil || len(m.IDs) > maxManaged || m.Rebuilt < 0 || m.Rebuilt > len(m.IDs) || slices.ContainsFunc(m.IDs, func(id string) bool { return !docker.IsFullID(id) }) {
		return
	}
	// An older but readable adoption file may lack released IDs. After
	// overflow, only a complete inventory can establish a safe list.
	if m.Overflow {
		d.managed.Overflow = true
		d.managedFailure = ""
		return
	}
	if err := adopted.EachTaken(func(id string) error {
		m.add(id)
		return nil
	}); err != nil {
		d.managed = m
		d.managedFailure = "managed_adoptions"
		return
	}
	firstBinding := len(m.IDs)
	// Only old bindings without immutable Dockwell labels need an ID.
	// Bound the whole import; if Docker is unavailable, err on the side of
	// excluding a binding whose labels we cannot verify.
	ctx, cancel := context.WithTimeout(d.ctx, 5*time.Second)
	defer cancel()
	if !d.walkBindingFiles(func(id string) bool {
		if !docker.IsFullID(id) || slices.Contains(m.IDs, id) {
			return true
		}
		c, err := d.docker.InspectExternalContainer(ctx, id)
		if docker.IsNotFound(err) {
			return true
		}
		if err == nil {
			labels := c.Config.Labels
			if managedProject(labels[docker.LabelProject]) {
				return true
			}
			for k := range labels {
				if strings.HasPrefix(k, docker.OwnPrefix) {
					return true
				}
			}
		}
		if m.add(id) {
			return true
		}
		return adopted != nil && adopted.KeepReleased(id, false) == nil
	}) {
		return
	}
	d.managed = m
	d.managedFailure = ""
	if !d.saveManaged() && adopted != nil {
		// An old binding can be removed before the next successful write.
		for _, id := range m.IDs[firstBinding:] {
			if adopted.KeepReleased(id, false) != nil {
				d.managed = managedRecord{}
				d.managedFailure = "managed_read"
				return
			}
		}
	}
}

// All accesses below are under managedMu. The agent is the sole writer.
// A failed write keeps the exclusion in memory and is retried on the next
// complete scan. The adoption record covers a restart before that retry.
func (d *drainManager) saveManaged() bool {
	if d.managed.IDs == nil || d.managedFailure == "managed_adoptions" {
		return false
	}
	if d.store.SealLocal(d.managedPath(), "managed", d.server, d.managed) != nil {
		// A write failure is independent of capacity. Only add sets
		// Overflow, when an ID actually needs the adoption record.
		d.managedFailure = "managed_save"
		return false
	}
	d.managedFailure = ""
	return true
}

func (d *drainManager) managedHold() string {
	if d.managedFailure != "" {
		return d.managedFailure
	}
	if d.managed.Overflow || len(d.managed.IDs) == maxManaged {
		return "managed_full"
	}
	return ""
}

// The guard spans publication in Adopted, so a scan cannot miss a take
// between saving an overflow mark and publishing the unrecorded ID.
func (d *drainManager) beforeTake(id string) func() {
	d.managedMu.Lock()
	if len(d.managed.IDs) == maxManaged && !slices.Contains(d.managed.IDs, id) {
		d.managedMu.Unlock()
		d.pruneManaged()
		d.managedMu.Lock()
	}
	d.recordManaged(id)
	return d.managedMu.Unlock
}

func (d *drainManager) beforeForget(id string) bool {
	d.managedMu.Lock()
	defer d.managedMu.Unlock()
	return d.recordManaged(id)
}

func (d *drainManager) recordManaged(id string) bool {
	d.managedChanges++
	if d.managed.IDs == nil || d.managedFailure == "managed_adoptions" {
		return false
	}
	if d.managedFailure == "" && slices.Contains(d.managed.IDs, id) {
		return true
	}
	recorded := d.managed.add(id)
	return d.saveManaged() && recorded
}

func (d *drainManager) mayReadUnmanaged(id string) (bool, string) {
	d.managedMu.Lock()
	defer d.managedMu.Unlock()
	hold := d.managedHold()
	return hold == "" && !slices.Contains(d.managed.IDs, id), hold
}

// Keep only the snapshot's presence bits and at most one list's worth
// of missing adoptions, including released tombstones.
type managedScan struct {
	ids     []string
	present [maxManaged]bool
	missing managedRecord
	changes uint64
	rebuild bool
	failure string
	rebuilt bool
}

func (d *drainManager) beginManagedScan() managedScan {
	d.managedMu.Lock()
	defer d.managedMu.Unlock()
	scan := managedScan{ids: slices.Clone(d.managed.IDs), changes: d.managedChanges}
	if d.managed.IDs == nil && d.managedHold() != "" {
		scan.rebuild = true
		scan.missing.IDs = []string{}
		if err := d.docker.Adopted.EachTaken(func(id string) error { scan.missing.add(id); return nil }); err != nil {
			scan.failure = "managed_adoptions"
		}
	}
	return scan
}

func (s *managedScan) visit(c docker.ContainerDigest, adopted *docker.Adopted) bool {
	if s.rebuild {
		// No container from this inventory is eligible. An incomplete
		// pass can only add conservative exclusions, never remove one.
		if c.Rebuilt {
			s.missing.addRebuilt(c.ID)
		} else if s.failure == "" && !c.Own && !managedProject(c.Project) && !s.missing.addRebuilt(c.ID) {
			if adopted == nil || adopted.KeepReleased(c.ID, true) != nil {
				s.failure = "managed_adoptions"
			}
		}
		return true
	}
	if i := slices.Index(s.ids, c.ID); i >= 0 {
		s.present[i] = true
		return true
	}
	if c.Rebuilt {
		s.missing.addRebuilt(c.ID)
	} else if c.Taken {
		s.missing.add(c.ID)
	}
	return c.Taken
}

// Docker never reuses IDs. Only a complete list can disprove presence,
// and only for IDs in the snapshot taken before opening that list.
func (d *drainManager) finishManagedScan(s *managedScan, complete bool) string {
	d.managedMu.Lock()
	defer d.managedMu.Unlock()
	if s.failure != "" {
		d.managedFailure = s.failure
		return d.managedHold()
	}
	if !complete {
		return d.managedHold()
	}
	if s.rebuild {
		if s.changes != d.managedChanges {
			return d.managedHold()
		}
		// Install only a complete, stable snapshot, under the same guard
		// as a take. A failed save leaves the source held for a retry.
		d.managed = s.missing
		d.managedFailure = ""
		d.saveManaged()
		s.rebuilt = d.managed.Rebuilt != 0
		return d.managedHold()
	}
	if d.managedFailure == "managed_adoptions" {
		return d.managedHold()
	}
	m := &d.managed
	before := len(m.IDs)
	overflow := m.Overflow
	rebuilt := m.Rebuilt
	m.IDs = slices.DeleteFunc(m.IDs, func(id string) bool {
		i := slices.Index(s.ids, id)
		gone := i >= 0 && !s.present[i]
		if gone && i < rebuilt {
			m.Rebuilt--
		}
		return gone
	})
	changed := before != len(m.IDs)
	// A racing take can add an ID that Docker's snapshot didn't include.
	// Leave the mark for the next complete inventory in that case.
	stable := s.changes == d.managedChanges
	if stable {
		m.Overflow = s.missing.Overflow
		for i, id := range s.missing.IDs {
			if i < s.missing.Rebuilt {
				m.addRebuilt(id)
			} else {
				m.add(id)
			}
		}
	}
	s.rebuilt = m.Rebuilt > 0
	if changed || before != len(m.IDs) || overflow != m.Overflow || rebuilt != m.Rebuilt || d.managedFailure != "" {
		d.saveManaged()
	}
	if stable && !m.Overflow && d.managedFailure == "" {
		d.docker.Adopted.ClearReleased()
	}
	return d.managedHold()
}

func (d *drainManager) pruneManaged() {
	d.reading.Lock()
	defer d.reading.Unlock()
	if !d.memory.Take(drain.ListBytes) {
		return
	}
	defer d.memory.Give(drain.ListBytes)
	ctx, cancel := context.WithTimeout(d.ctx, 5*time.Second)
	defer cancel()
	scan := d.beginManagedScan()
	skipped, err := d.docker.EachContainerDigest(ctx, drain.ListObjectBytes, func(c docker.ContainerDigest) error {
		scan.visit(c, d.docker.Adopted)
		return nil
	})
	d.finishManagedScan(&scan, err == nil && skipped == 0)
}

func managedProject(project string) bool {
	return strings.HasPrefix(project, "env_") || strings.HasPrefix(project, "srv_")
}

type unmanagedSet struct {
	list []drainSource
	over bool
}

func (u *unmanagedSet) add(c docker.ContainerDigest, server string) {
	if c.Own || managedProject(c.Project) {
		return
	}
	name := c.Name
	if name == "" {
		name = c.ID[:12]
	}
	src := drainSource{drainBinding: drainBinding{Container: c.ID, Server: server, Service: drain.ServerKey(drain.SourceUnmanagedLogs), Name: name}, kind: drain.SourceUnmanagedLogs}
	at, _ := slices.BinarySearchFunc(u.list, src, func(a, b drainSource) int {
		if n := strings.Compare(a.Name, b.Name); n != 0 {
			return n
		}
		return strings.Compare(a.Container, b.Container)
	})
	if len(u.list) == drain.MaxUnmanaged {
		u.over = true
		if at == len(u.list) {
			return
		}
		u.list = u.list[:len(u.list)-1]
	}
	u.list = slices.Insert(u.list, at, src)
}
