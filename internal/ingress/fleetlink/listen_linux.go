// SPDX-License-Identifier: AGPL-3.0-only

package fleetlink

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/netif"
)

// Listener keeps its socket in the inspected Docker container's namespace.
// Taking the address away from that namespace cannot move the socket.
type Listener struct {
	net.Listener
	cancel  context.CancelFunc
	pid     int
	started time.Time
}

// Close stops accepting connections. Existing streams may finish.
func (l *Listener) Close() error {
	l.cancel()
	return l.Listener.Close()
}

// Listen binds a gated endpoint inside the target container, then forwards only
// to the application's address in the same namespace.
func Listen(ctx context.Context, client *docker.Client, target Target) (*Listener, error) {
	cfg, err := target.tlsConfig(true)
	if err != nil {
		return nil, err
	}
	wire := target.Wire()
	before, err := inspect(ctx, client, target.Container, wire.Addr())
	if err != nil {
		return nil, err
	}
	namespace, err := os.Open("/proc/" + strconv.Itoa(before.State.Pid) + "/ns/net")
	if err != nil {
		return nil, err
	}
	pidFD, err := unix.PidfdOpen(before.State.Pid, 0)
	if err != nil {
		_ = namespace.Close()
		return nil, err
	}
	after, err := inspect(ctx, client, target.Container, wire.Addr())
	if err != nil || before.State.Pid != after.State.Pid || !before.State.StartedAt.Equal(after.State.StartedAt) || !running(pidFD) {
		_ = namespace.Close()
		_ = unix.Close(pidFD)
		return nil, errors.New("the fleet replica changed while its network was opening")
	}
	ln, err := netif.InNetwork(int(namespace.Fd()), func() (net.Listener, error) {
		return (&net.ListenConfig{}).Listen(ctx, "tcp4", wire.String())
	})
	if err != nil {
		_ = namespace.Close()
		_ = unix.Close(pidFD)
		return nil, err
	}
	serve, cancel := context.WithCancel(context.WithoutCancel(ctx))
	l := &Listener{Listener: ln, cancel: cancel, pid: before.State.Pid, started: before.State.StartedAt}
	go l.accept(serve, cfg, namespace, pidFD, target.Address)
	return l, nil
}

// Current says whether the listener still belongs to the running instance.
func (l *Listener) Current(ctx context.Context, client *docker.Client, t Target) bool {
	c, err := inspect(ctx, client, t.Container, t.Wire().Addr())
	return err == nil && c.State.Pid == l.pid && c.State.StartedAt.Equal(l.started)
}

func inspect(ctx context.Context, client *docker.Client, id string, addr netip.Addr) (*docker.Container, error) {
	if client == nil || len(id) != 64 {
		return nil, errors.New("the fleet replica has no full Docker container ID")
	}
	c, err := client.InspectExternalContainer(ctx, id)
	if err != nil {
		return nil, err
	}
	if c.ID == id && c.State.Running && !c.State.Paused && c.State.Pid > 0 &&
		c.HostConfig.NetworkMode != "host" && c.HostConfig.NetworkMode != "none" &&
		!strings.HasPrefix(c.HostConfig.NetworkMode, "container:") {
		for _, n := range c.NetworkSettings.Networks {
			if n != nil && n.IPAddress == addr.String() {
				return c, nil
			}
		}
	}
	return nil, fmt.Errorf("the running fleet replica %s does not own the expected network address", id)
}

func running(pidFD int) bool {
	poll := [1]unix.PollFd{{Fd: int32(pidFD), Events: unix.POLLIN}} //nolint:gosec // the kernel returns an int32 descriptor
	n, err := unix.Poll(poll[:], 0)
	return err == nil && n == 0
}

func (l *Listener) accept(ctx context.Context, cfg *tls.Config, ns *os.File, pidFD int, app string) {
	var connecting sync.WaitGroup
	defer ns.Close()
	defer unix.Close(pidFD)
	defer connecting.Wait()
	slots := make(chan struct{}, 64)
	dialer := &net.Dialer{Control: func(_, _ string, conn syscall.RawConn) error {
		var bindErr error
		err := conn.Control(func(fd uintptr) {
			// Even if Docker removes the attachment after inspection, traffic
			// to the app must stay local to this network namespace.
			bindErr = unix.BindToDevice(int(fd), "lo")
		})
		return errors.Join(err, bindErr)
	}}
	for {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		select {
		case slots <- struct{}{}:
		default:
			_ = conn.Close()
			continue
		}
		connecting.Add(1)
		go func() {
			tlsConn := tls.Server(conn, cfg)
			appConn := func() net.Conn {
				defer connecting.Done()
				defer func() { <-slots }()
				bounded, cancel := context.WithTimeout(ctx, time.Second)
				defer cancel()
				_ = conn.SetDeadline(time.Now().Add(time.Second))
				if err := tlsConn.HandshakeContext(bounded); err != nil || !running(pidFD) {
					return nil
				}
				backend, err := netif.InNetwork(int(ns.Fd()), func() (net.Conn, error) {
					return dialer.DialContext(bounded, "tcp4", app)
				})
				if err != nil {
					return nil
				}
				if !running(pidFD) {
					_ = backend.Close()
					return nil
				}
				if _, err := tlsConn.Write([]byte{1}); err != nil {
					_ = backend.Close()
					return nil
				}
				_ = conn.SetDeadline(time.Time{})
				return backend
			}()
			if appConn == nil {
				_ = conn.Close()
				return
			}
			Relay(tlsConn, appConn)
		}()
	}
}
