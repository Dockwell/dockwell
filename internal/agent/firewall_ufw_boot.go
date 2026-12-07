// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/dockwell/dockwell/internal/agent/access"
	"github.com/dockwell/dockwell/internal/agent/hosttool"
	"github.com/dockwell/dockwell/internal/agent/nftables"
)

const (
	ufwBootUnit = "dockwell-ufw-filter.service"
	ufwBootPath = "/etc/systemd/system/" + ufwBootUnit
)

func (h *ufwHost) ufwBootSupported() bool {
	_, systemd := h.reader.tools.Find(sshTools["systemctl"])
	_, err := fs.Stat(h.files, "run/systemd/system")
	return err == nil && systemd
}

func (h *ufwHost) SetUFWBoot(ctx context.Context, dir string, enable bool) error {
	run := func(args ...string) error {
		res, err := h.reader.tools.Run(ctx, sshTools["systemctl"], firewallWait, nil, args...)
		if err == nil && res.Code != 0 {
			err = hosttool.Fail("systemctl", res)
		}
		return err
	}
	if !enable {
		if _, err := os.Stat(ufwBootPath); errors.Is(err, fs.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
		if err := run("disable", ufwBootUnit); err != nil {
			return err
		}
		if err := os.Remove(ufwBootPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return run("daemon-reload")
	}
	nft, found := h.reader.tools.Find(nftables.Tool)
	if !h.ufwBootSupported() || !found {
		return errors.New("ufw takeover needs systemd and nftables to load the firewall before networking")
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if err := writeSSHOwnedFile(ufwBootPath, ufwBootContents(nft, dir)); err != nil {
		return err
	}
	if err := run("enable", ufwBootUnit); err != nil {
		return err
	}
	if err := run("is-enabled", "--quiet", ufwBootUnit); err != nil {
		return err
	}
	for _, path := range []string{"sysinit.target.wants", "network-pre.target.requires", "."} {
		d, err := os.Open(filepath.Join(filepath.Dir(ufwBootPath), path)) //nolint:gosec // fixed systemd paths above
		if err != nil {
			return err
		}
		if err := errors.Join(d.Sync(), d.Close()); err != nil {
			return err
		}
	}
	return run("start", ufwBootUnit)
}

func ufwBootContents(nft, dir string) string {
	quote := func(s string) string { return strconv.Quote(strings.ReplaceAll(s, "%", "%%")) }
	return `[Unit]
Description=Load Dockwell's imported ufw policy before networking
DefaultDependencies=no
Wants=network-pre.target
After=local-fs.target nftables.service ufw.service
Before=network-pre.target docker.service
RequiresMountsFor=` + quote(dir) + `

[Service]
Type=oneshot
ExecStart=:` + quote(nft) + ` -f ` + quote(filepath.Join(dir, "confirmed.nft")) + `

[Install]
WantedBy=sysinit.target
RequiredBy=network-pre.target
`
}

// RestoreUFWForUninstall restores ufw with the agent stopped.
func RestoreUFWForUninstall(ctx context.Context, dir string) error {
	tools := &hosttool.Runner{}
	pins := &access.PinReader{Proc: os.DirFS("/proc"), Tools: tools}
	m := &access.Manager{Dir: dir, Table: &nftables.Firewall{Run: tools}, DeadMan: access.NewDeadMan(tools, dir), Pins: pins.Read}
	SetUpUFW(m, tools)
	return m.RestoreUFWForUninstall(ctx)
}
