// SPDX-License-Identifier: AGPL-3.0-only

package system_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/agent/hosttool"
	"github.com/dockwell/dockwell/internal/agent/system"
)

// inZones runs a test again in a process whose local time is each zone, as a
// server outside UTC has it, and reports how each went.
func inZones(t *testing.T, run func(t *testing.T)) {
	t.Helper()
	if os.Getenv("DOCKWELL_TEST_ZONE") != "" {
		run(t)
		return
	}
	for _, zone := range []string{"Asia/Tokyo", "America/Los_Angeles"} {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1")
		cmd.Env = append(os.Environ(), "TZ="+zone, "DOCKWELL_TEST_ZONE="+zone)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("in %s: %v\n%s", zone, err, out)
		}
	}
}

// Round 4: a syslog line's time is the server's local time, as traditional
// syslog writes it with no zone, on the system log page as for drains.
func TestASyslogTimeIsTheServersLocalTime(t *testing.T) {
	inZones(t, func(t *testing.T) {
		root := t.TempDir()
		at := time.Date(time.Now().Year(), time.November, 12, 8, 0, 1, 0, time.Local)
		if time.Now().Before(at) {
			at = at.AddDate(-1, 0, 0)
		}
		if err := os.MkdirAll(filepath.Join(root, "var", "log"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "var", "log", "messages"), []byte(at.Format("Jan _2 15:04:05")+" web-1 daemon.info nginx[812]: started\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		r := &system.Reader{Tools: &hosttool.Runner{Root: root}, Root: root}
		page, err := r.Journal(t.Context(), system.Ask{Unit: "nginx", Limit: 1})
		if err != nil || len(page.Lines) != 1 {
			t.Fatal(page, err)
		}
		if got := page.Lines[0].GetTime().AsTime(); !got.Equal(at) {
			t.Fatalf("the page reads %s for a line written at %s", got.In(time.Local), at)
		}
		line, ok := system.MessagesEntry(at.Format("Jan _2 15:04:05")+" web-1 daemon.info nginx[812]: started", time.Now().Year())
		if !ok || !line.GetTime().AsTime().Equal(at) {
			t.Fatalf("a drain reads %v for a line written at %s", line.GetTime().AsTime(), at)
		}
	})
}
