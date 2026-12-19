// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/drain"
)

func TestDrainRecoveryRebuild(t *testing.T) {
	d, e, g, _ := unmanagedFixture(t)
	old := e.AddContainer(docker.Container{Name: "/old", State: docker.State{Status: "exited"}}).ID
	e.AddContainer(docker.Container{Name: "/rollout", Config: docker.Config{Labels: map[string]string{docker.LabelProject: "srv_one"}}})
	e.AddContainer(docker.Container{Name: "/owned", Config: docker.Config{Labels: map[string]string{docker.OwnPrefix + "change": "1"}}})
	taken := e.AddContainer(docker.Container{Name: "/taken"}).ID
	if err := d.docker.Adopted.Take(taken, docker.Taken{}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(d.managedPath(), []byte("damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.Intercept(func(r *http.Request) error {
		if strings.HasSuffix(r.URL.Path, "/containers/json") {
			return errors.New("down")
		}
		return nil
	})
	d = restartAgent(t, d)
	if out, _, _ := d.sources(t.Context(), g.Spec, &drainInventory{}); len(out) != 0 || d.managedHold() == "" {
		t.Fatal("failed listing released the hold")
	}
	e.Intercept(nil)
	wide := e.AddContainer(docker.Container{Name: "/wide", Config: docker.Config{Labels: map[string]string{"large": strings.Repeat("x", drain.ListObjectBytes)}}}).ID
	if out, code, err := d.sources(t.Context(), g.Spec, &drainInventory{}); err != nil || len(out) != 0 || code != "managed_read" {
		t.Fatal("incomplete listing", code, err)
	}
	if err := d.docker.RemoveContainer(t.Context(), wide, true); err != nil {
		t.Fatal(err)
	}
	released := e.AddContainer(docker.Container{Name: "/released"}).ID
	if err := d.docker.Adopted.Take(released, docker.Taken{}); err != nil {
		t.Fatal(err)
	}
	if err := d.docker.Adopted.Forget(released); err != nil {
		t.Fatal(err)
	}
	if err := d.docker.Adopted.WithExternal(released, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if out, code, err := d.sources(t.Context(), g.Spec, &drainInventory{}); err != nil || len(out) != 0 || code != "managed_rebuilt" || d.managedHold() != "" {
		t.Fatal("complete listing did not recover", code, err, d.managedHold())
	}
	if len(d.managed.IDs) != 3 || !slices.Contains(d.managed.IDs, taken) || !slices.Contains(d.managed.IDs, released) || !slices.Contains(d.managed.IDs, old) {
		t.Fatal(d.managed)
	}
	d.docker.Adopted = &docker.Adopted{Path: d.docker.Adopted.Path}
	d = restartAgent(t, d)
	fresh := e.AddContainer(docker.Container{Name: "/new"}).ID
	if out, code, err := d.sources(t.Context(), g.Spec, &drainInventory{}); err != nil || len(out) != 1 || out[0].Container != fresh || code != "managed_rebuilt" {
		t.Fatal("restart", out, code, err)
	}
	// Neither previous nor new adoptions should prolong the notice.
	if err := d.docker.Adopted.Take(fresh, docker.Taken{}); err != nil {
		t.Fatal(err)
	}
	if err := d.docker.RemoveContainer(t.Context(), old, true); err != nil {
		t.Fatal(err)
	}
	if out, code, err := d.sources(t.Context(), g.Spec, &drainInventory{}); err != nil || code != "" || len(out) != 0 {
		t.Fatal("stale rebuild notice", out, code, err)
	}
}

func TestDrainRecoveryLostTombstone(t *testing.T) {
	for _, damage := range []string{"stale", "missing", "corrupt"} {
		t.Run(damage, func(t *testing.T) {
			d, e, g, _ := unmanagedFixture(t)
			a := d.docker.Adopted
			active := e.AddContainer(docker.Container{Name: "/active"}).ID
			if err := a.Take(active, docker.Taken{}); err != nil {
				t.Fatal(err)
			}
			stale, err := os.ReadFile(a.Path)
			if err != nil {
				t.Fatal(err)
			}
			for i := range maxManaged - 1 {
				d.managed.IDs = append(d.managed.IDs, e.AddContainer(docker.Container{Name: fmt.Sprintf("/t-%d", i), State: docker.State{Status: "exited"}}).ID)
			}
			if !d.saveManaged() {
				t.Fatal("save")
			}
			id := e.AddContainer(docker.Container{Name: "/external"}).ID
			if err := a.Take(id, docker.Taken{}); err != nil {
				t.Fatal(err)
			}
			if err := a.Forget(id); err != nil {
				t.Fatal(err)
			}
			switch damage {
			case "stale":
				err = os.WriteFile(a.Path, stale, 0o600)
			case "missing":
				err = os.Remove(a.Path)
			case "corrupt":
				err = os.WriteFile(a.Path, []byte("damaged"), 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
			d.docker.Adopted = &docker.Adopted{Path: a.Path}
			n := restartAgent(t, d)
			for _, old := range d.managed.IDs[1:3] {
				if err := d.docker.RemoveExternalContainer(t.Context(), old, false); err != nil {
					t.Fatal(err)
				}
			}
			out, code, err := n.sources(t.Context(), g.Spec, &drainInventory{})
			if damage == "corrupt" {
				if ok, hold := n.mayReadUnmanaged(id); ok || hold != "managed_adoptions" || code != hold || !n.managed.Overflow || len(out) > 0 {
					t.Fatalf("released container readable=%v, hold=%q, overflow=%v, scan=%q %v", ok, hold, n.managed.Overflow, code, err)
				}
				return
			}
			if ok, hold := n.mayReadUnmanaged(id); ok || hold != "" || code != "managed_rebuilt" || err != nil || len(out) != 0 {
				t.Fatalf("released container readable=%v, hold=%q, scan=%q %v, sources=%d", ok, hold, code, err, len(out))
			}
			n.docker.Adopted = &docker.Adopted{Path: a.Path}
			n = restartAgent(t, n)
			fresh := e.AddContainer(docker.Container{Name: "/fresh"}).ID
			if out, _, err := n.sources(t.Context(), g.Spec, &drainInventory{}); err != nil || len(out) != 1 || out[0].Container != fresh {
				t.Fatal("restart", out, err)
			}
		})
	}
}

func TestDrainRecoveryOnlyAdoptions(t *testing.T) {
	d, e, g, _ := unmanagedFixture(t)
	id := e.AddContainer(docker.Container{Name: "/adopted"}).ID
	if err := d.docker.Adopted.Take(id, docker.Taken{}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(d.managedPath()); err != nil {
		t.Fatal(err)
	}
	d = restartAgent(t, d)
	if out, code, err := d.sources(t.Context(), g.Spec, &drainInventory{}); err != nil || code != "" || len(out) != 0 || !slices.Contains(d.managed.IDs, id) {
		t.Fatal("no unmanaged containers", out, code, err)
	}
}

func TestDrainRecoveryTombstoneWrite(t *testing.T) {
	d, e, g, _ := unmanagedFixture(t)
	for i := range maxManaged + 1 {
		e.AddContainer(docker.Container{Name: fmt.Sprintf("/external-%d", i)})
	}
	if err := os.Remove(d.managedPath()); err != nil {
		t.Fatal(err)
	}
	blocked := d.docker.Adopted.Path + ".tmp"
	if err := os.Mkdir(blocked, 0o700); err != nil {
		t.Fatal(err)
	}
	d = restartAgent(t, d)
	if out, code, err := d.sources(t.Context(), g.Spec, &drainInventory{}); err != nil || code != "managed_adoptions" || len(out) != 0 {
		t.Fatal("adoption write", out, code, err)
	}
	if err := os.Remove(blocked); err != nil {
		t.Fatal(err)
	}
	if out, code, err := d.sources(t.Context(), g.Spec, &drainInventory{}); err != nil || code != "managed_full" || len(out) != 0 || !d.managed.Overflow {
		t.Fatal("retry", out, code, err)
	}
}

func TestDrainRecoveryMixedOverflow(t *testing.T) {
	d, e, g, _ := unmanagedFixture(t)
	active := e.AddContainer(docker.Container{Name: "/active"}).ID
	if err := d.docker.Adopted.Take(active, docker.Taken{}); err != nil {
		t.Fatal(err)
	}
	for i := range maxManaged {
		e.AddContainer(docker.Container{Name: fmt.Sprintf("/old-%d", i)})
	}
	if err := os.Remove(d.managedPath()); err != nil {
		t.Fatal(err)
	}
	d = restartAgent(t, d)
	if _, code, err := d.sources(t.Context(), g.Spec, &drainInventory{}); err != nil || code != "managed_full" || !d.managed.Overflow {
		t.Fatal("overflow", code, err)
	}
	// Only the adoption and one overflow tombstone will remain.
	for _, id := range d.managed.IDs {
		if id != active {
			if err := d.docker.RemoveContainer(t.Context(), id, true); err != nil {
				t.Fatal(err)
			}
		}
	}
	if out, code, err := d.sources(t.Context(), g.Spec, &drainInventory{}); err != nil || code != "managed_rebuilt" || len(out) != 0 || d.managed.Rebuilt != 1 {
		t.Fatal("only the overflow ID should keep the notice", code, err, d.managed)
	}
	if err := d.docker.RemoveContainer(t.Context(), d.managed.IDs[0], true); err != nil {
		t.Fatal(err)
	}
	if out, code, err := d.sources(t.Context(), g.Spec, &drainInventory{}); err != nil || code != "" || len(out) != 0 || !slices.Equal(d.managed.IDs, []string{active}) {
		t.Fatal("only the adoption remains", code, err, d.managed)
	}
}

func TestDrainRecoverySaveReason(t *testing.T) {
	d, e, _, _ := unmanagedFixture(t)
	dir := filepath.Dir(d.managedPath())
	if err := os.Rename(dir, dir+".original"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, []byte("blocked"), 0o600); err != nil {
		t.Fatal(err)
	}
	id := e.AddContainer(docker.Container{Name: "/external"}).ID
	if err := d.docker.Adopted.Take(id, docker.Taken{}); err != nil {
		t.Fatal(err)
	}
	if d.managedHold() != "managed_save" {
		t.Fatal(d.managedHold())
	}
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir+".original", dir); err != nil {
		t.Fatal(err)
	}
	if err := d.docker.Adopted.Forget(id); err != nil {
		t.Fatal(err)
	}
	if ok, why := d.mayReadUnmanaged(id); ok || why != "" {
		t.Fatal("successful retry", ok, why)
	}
	var saved managedRecord
	if err := d.store.OpenLocal(d.managedPath(), "managed", d.server, &saved); err != nil || saved.Overflow || !slices.Contains(saved.IDs, id) {
		t.Fatal(saved, err)
	}
}

func TestDrainRecoveryRebuildOverflow(t *testing.T) {
	d, e, g, _ := unmanagedFixture(t)
	if err := os.Remove(d.managedPath()); err != nil {
		t.Fatal(err)
	}
	for i := range maxManaged + 3 {
		e.AddContainer(docker.Container{Name: fmt.Sprintf("/old-%d", i)})
	}
	d = restartAgent(t, d)
	if out, code, err := d.sources(t.Context(), g.Spec, &drainInventory{}); err != nil || len(out) != 0 || code != "managed_full" {
		t.Fatal(code, err)
	}
	var saved managedRecord
	if err := d.store.OpenLocal(d.managedPath(), "managed", d.server, &saved); err != nil || !saved.Overflow || len(saved.IDs) != maxManaged {
		t.Fatal("missing mark", err)
	}
	d.docker.Adopted = &docker.Adopted{Path: d.docker.Adopted.Path}
	d = restartAgent(t, d)
	var extra []string
	if err := d.docker.Adopted.EachTaken(func(id string) error { extra = append(extra, id); return nil }); err != nil || len(extra) != 3 {
		t.Fatal("missing tombstones", extra, err)
	}
	for _, id := range extra {
		if err := d.docker.Adopted.WithExternal(id, func() error { return nil }); err != nil {
			t.Fatal("rebuild took control", err)
		}
	}
	for _, id := range saved.IDs[:4] {
		if err := d.docker.RemoveContainer(t.Context(), id, true); err != nil {
			t.Fatal(err)
		}
	}
	if out, code, err := d.sources(t.Context(), g.Spec, &drainInventory{}); err != nil || len(out) != 0 || code != "managed_rebuilt" || d.managed.Overflow {
		t.Fatal("recovery", code, err)
	}
	for _, id := range extra {
		if ok, _ := d.mayReadUnmanaged(id); ok {
			t.Fatal("tombstone lost", id)
		}
	}
}

func TestDrainRecoveryRacingTake(t *testing.T) {
	d, e, g, _ := unmanagedFixture(t)
	if err := os.Remove(d.managedPath()); err != nil {
		t.Fatal(err)
	}
	d = restartAgent(t, d)
	id := e.AddContainer(docker.Container{Name: "/old"}).ID
	e.Intercept(func(r *http.Request) error {
		if strings.HasSuffix(r.URL.Path, "/containers/json") {
			if r.URL.Query().Get("all") != "1" || d.memory.Used() != drain.ListBytes {
				t.Error("partial or unreserved list")
			}
			if d.reading.TryLock() {
				d.reading.Unlock()
				t.Error("outside reading slot")
			}
			if err := d.docker.Adopted.Take(id, docker.Taken{}); err != nil {
				return err
			}
			return d.docker.Adopted.Forget(id)
		}
		return nil
	})
	if out, code, err := d.sources(t.Context(), g.Spec, &drainInventory{}); err != nil || len(out) != 0 || code != "managed_read" {
		t.Fatal("unstable scan", out, code, err)
	}
	e.Intercept(nil)
	if out, _, err := d.sources(t.Context(), g.Spec, &drainInventory{}); err != nil || len(out) != 0 || d.managedHold() != "" || !slices.Contains(d.managed.IDs, id) {
		t.Fatal("retry", out, err, d.managed)
	}
}
