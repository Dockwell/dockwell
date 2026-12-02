// SPDX-License-Identifier: AGPL-3.0-only

package ingress

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// ForgetFleet withdraws the fleet's ingress routes and owned state when an
// agent is removed. Ordinary routes can keep using the same proxy.
func (m *Manager) ForgetFleet(ctx context.Context) error {
	if err := m.mu.lock(ctx); err != nil {
		return err
	}
	defer m.mu.unlock()
	m.fleet.kernel.Lock()
	defer m.fleet.kernel.Unlock()

	root, err := os.OpenRoot(m.Dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	var markers []string
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "fleet-retired-") {
			markers = append(markers, entry.Name())
		}
	}
	if err := m.table.load(m.Dir); err != nil {
		return err
	}
	hasState := len(markers)+len(m.table.Fleet)+len(m.table.FleetKeys) > 0
	for _, path := range []string{fleetFile, "fleet-stamps.json", "fleet-fence.json", fleetCutoverPending, "boot/serving"} {
		_, err := root.Stat(path)
		if err == nil {
			hasState = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if !hasState {
		return nil
	}
	routes, err := m.Proxy.Routes(ctx)
	if err != nil {
		return err
	}
	for i := range routes {
		if routes[i].Balance != nil && !routes[i].Edited {
			if err := m.Proxy.DeleteRoute(ctx, routes[i].ID); err != nil {
				return err
			}
		}
	}
	if proxy, ok := m.Proxy.(interface{ CheckpointFleetConfig(context.Context) error }); ok {
		st, err := m.Proxy.Status(ctx)
		if err != nil {
			return err
		}
		if st.Running {
			if err := proxy.CheckpointFleetConfig(ctx); err != nil {
				return err
			}
		}
	}
	// Record the empty desired set before cleanup, so a restart or periodic
	// sync after partial cleanup cannot put the withdrawn addresses back.
	if err := writeDurably(filepath.Join(m.Dir, fleetFile), []byte(`{"generation":0}`)); err != nil {
		return err
	}
	m.fleet.mu.Lock()
	m.fleet.loaded, m.fleet.fleet, m.fleet.status = true, Fleet{}, nil
	m.fleet.probed = nil
	m.fleet.mu.Unlock()
	if err := m.FleetKernel.Uninstall(ctx); err != nil {
		return err
	}
	if len(m.table.Fleet)+len(m.table.FleetKeys) > 0 {
		routes, keys := m.table.Fleet, m.table.FleetKeys
		m.table.Fleet, m.table.FleetKeys = nil, nil
		if err := m.table.save(m.Dir); err != nil {
			m.table.Fleet, m.table.FleetKeys = routes, keys
			return err
		}
	}
	if err := root.RemoveAll("boot/serving"); err != nil {
		return err
	}
	for _, path := range append(markers, fleetCutoverPending, fleetFile) {
		if err := root.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	m.KickFleet()
	return nil
}
