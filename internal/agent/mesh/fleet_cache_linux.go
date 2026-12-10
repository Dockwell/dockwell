// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"slices"
	"time"

	"golang.org/x/sys/unix"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/netif"
	"github.com/dockwell/dockwell/internal/resource"
	networkkind "github.com/dockwell/dockwell/internal/resource/network"
)

// CheckFleetCache signs in to the staged destination from the reader's own
// network namespace. The direct address lets the check run before DNS changes.
func (m *Manager) CheckFleetCache(ctx context.Context, ask *agentv1.CheckFleetCacheCall, password string) error {
	if m.Fake {
		return nil
	}
	if m.Docker == nil {
		return errors.New("the agent cannot inspect the reader's containers")
	}
	if ask.GetUser() == "" || password == "" || ask.GetPort() == 0 || ask.GetPort() > 65535 {
		return errors.New("the cache check needs a managed login and a TCP port")
	}
	list, err := m.Docker.ListContainers(ctx, map[string][]string{"label": {
		docker.LabelProject + "=" + docker.Project(ask.GetEnvironment()),
		docker.LabelService + "=" + ask.GetReader(),
	}})
	if err != nil {
		return err
	}
	var readers []*docker.Container
	for i := range list {
		if !list[i].ManagedServiceInstance() || list[i].State != "running" {
			continue
		}
		c, err := m.Docker.InspectContainer(ctx, list[i].ID)
		if err != nil {
			return err
		}
		readers = append(readers, c)
	}
	if len(readers) == 0 {
		return nil // There is no running process to switch on this server.
	}
	port := uint16(ask.GetPort()) //nolint:gosec // checked above
	if ask.GetAddress() == "" {
		return m.checkLocalFleetCache(ctx, ask, readers, port, password)
	}
	dst, err := netip.ParseAddr(ask.GetAddress())
	if err != nil || !dst.Is4() {
		return errors.New("the staged cache has no private IPv4 address")
	}
	check := func(ctx context.Context) error {
		m.mu.Lock()
		i := slices.IndexFunc(m.portPaths, func(p portPath) bool {
			return p.app && p.db == dst && p.port == port && p.path.GetAppScope() == ask.GetEnvironment() &&
				p.path.GetDatabaseScope() == ask.GetCacheEnvironment() && p.path.GetDatabaseService() == ask.GetCache() &&
				slices.Contains(p.path.GetReaders(), ask.GetReader())
		})
		var bridge string
		if i >= 0 {
			bridge = m.portPaths[i].local.bridge
		}
		m.mu.Unlock()
		if i < 0 {
			return errors.New("the reader's path to the cache is not ready")
		}
		if bridge != "" {
			m.askPorts(bridge)
		}
		return checkCacheReaders(ctx, readers, netip.AddrPortFrom(dst, port), ask.GetUser(), password)
	}
	return waitCacheLogin(ctx, check)
}

func (m *Manager) checkLocalFleetCache(ctx context.Context, ask *agentv1.CheckFleetCacheCall, readers []*docker.Container, port uint16, password string) (err error) {
	cache, err := m.Docker.ServiceContainer(ctx, docker.Project(ask.GetCacheEnvironment()), ask.GetCache())
	if err != nil {
		return err
	}
	name := cache.Config.Labels[docker.LabelMeshDefault]
	if ask.GetLinkNetwork() != "" {
		ref := networkkind.TargetOf(resource.Ref{Scope: ask.GetEnvironment(), Name: ask.GetLinkNetwork()})
		name = ref.Name
	}
	end := cache.NetworkSettings.Networks[name]
	if end == nil {
		return errors.New("the cache is missing the reader's network")
	}
	addr, parseErr := netip.ParseAddr(end.IPAddress)
	if parseErr != nil || !addr.Is4() {
		return errors.New("the cache is missing a private address on the reader's network")
	}
	if ask.GetLinkNetwork() != "" {
		// A reader coming together with its cache may still be on its old
		// bridge. Check it through the dedicated internal bridge it will join.
		nw, inspectErr := m.Docker.InspectNetwork(ctx, end.NetworkID)
		if inspectErr != nil {
			return inspectErr
		}
		if !nw.Internal || nw.Labels[docker.LabelProject] != docker.Project(ask.GetEnvironment()) ||
			nw.Labels[docker.LabelNetwork] != ask.GetLinkNetwork() {
			return errors.New("the cache's link network is not the reader's managed internal bridge")
		}
		var attached []string
		defer func() {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			for _, id := range attached {
				if gone := m.Docker.DisconnectNetwork(cleanup, nw.ID, id); gone != nil && !docker.IsNotFound(gone) {
					err = errors.Join(err, gone)
				}
			}
		}()
		for _, reader := range readers {
			if reader.NetworkEndpoint(name, nw.ID) != nil {
				continue
			}
			if err := m.Docker.ConnectNetwork(ctx, nw.ID, reader.ID, nil); err != nil {
				return err
			}
			attached = append(attached, reader.ID)
		}
	}
	return waitCacheLogin(ctx, func(ctx context.Context) error {
		return checkCacheReaders(ctx, readers, netip.AddrPortFrom(addr, port), ask.GetUser(), password)
	})
}

func waitCacheLogin(ctx context.Context, check func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		err := check(ctx)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return err
		case <-tick.C:
		}
	}
}

func checkCacheReaders(ctx context.Context, readers []*docker.Container, dst netip.AddrPort, user, password string) error {
	for _, c := range readers {
		if err := checkCacheReader(ctx, c, dst, user, password); err != nil {
			return err
		}
	}
	return nil
}

func checkCacheReader(ctx context.Context, reader *docker.Container, dst netip.AddrPort, user, password string) error {
	fd, err := openNetwork(reader.NetworkSettings.SandboxKey, reader.State.Pid)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	ctx, cancel := context.WithTimeout(ctx, portPathCheckTimeout)
	defer cancel()
	conn, err := netif.InNetwork(fd, func() (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp4", dst.String())
	})
	if err != nil {
		return errors.New("the cache did not accept a connection from the reader")
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return err
	}
	return cacheLogin(conn, user, password)
}

func cacheLogin(conn io.ReadWriter, user, password string) error {
	// RESP bulk lengths preserve every byte of a password without interpreting
	// it as a command. Never include the sent or returned bytes in errors.
	if _, err := fmt.Fprintf(conn, "*3\r\n$4\r\nAUTH\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n", len(user), user, len(password), password); err != nil {
		return errors.New("could not send the cache login")
	}
	var response [5]byte
	if _, err := io.ReadFull(conn, response[:]); err != nil || string(response[:]) != "+OK\r\n" {
		return errors.New("the cache refused the existing user or password")
	}
	return nil
}
