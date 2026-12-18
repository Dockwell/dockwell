// SPDX-License-Identifier: AGPL-3.0-only

package updates

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/resource"
)

func scheduleFixture(t *testing.T, timer string) (*Reader, resource.Local, resource.Ref, func(string, string)) {
	t.Helper()
	root := t.TempDir()
	put := func(name, body string) {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	put("run/systemd/system/.keep", "")
	put("etc/timezone", "UTC\n")
	put("timer-state", "active\n")
	put("usr/bin/systemctl", fmt.Sprintf(`#!/bin/sh
root=%q
timer=%q
drop="$root/etc/systemd/system/$timer.d/%s"
case "$1 $2" in
 "show --property=ActiveState")
   case "$5" in "$timer") cat "$root/timer-state" ;; *.timer) echo inactive ;; *) cat "$root/service-status" 2>/dev/null || echo inactive ;; esac ;;
 "show --property=DropInPaths") [ ! -f "$root/custom-drop" ] || cat "$root/custom-drop"; [ ! -f "$drop" ] || printf '/etc/systemd/system/%%s.d/%s\n' "$timer" ;;
 "show --property=TimersCalendar")
   if [ -f "$root/wrong-calendar" ] && [ -f "$drop" ]; then
     echo 'OnCalendar=*-*-* 23:55:00 ; next_elapse=tomorrow'
   elif [ -f "$drop" ] && grep -q '^OnCalendar=\*' "$drop"; then
     grep '^OnCalendar=\*' "$drop" | sed 's/$/ ; next_elapse=tomorrow/'
   else
     echo 'OnCalendar=*-*-* 06:00:00 ; next_elapse=tomorrow'
   fi ;;
 "stop --")
   echo inactive > "$root/timer-state"
   if [ -f "$root/updater-starts-on-stop" ]; then echo active > "$root/service-status"; fi ;;
 "start --"|"restart --") echo active > "$root/timer-state" ;;
 "show --property=RandomizedDelayUSec") echo 1h ;;
 "show --property=Persistent") cat "$root/timer-persistent" 2>/dev/null || echo no ;;
 "show --property=LastTriggerUSec") cat "$root/timer-last-trigger" 2>/dev/null || echo n/a ;;
 "daemon-reload ")
   if [ -f "$drop" ] && [ "$(cat "$root/timer-state")" = active ]; then exit 2; fi
   if [ -f "$root/refuse-reload" ]; then rm "$root/refuse-reload"; exit 1; fi ;;
esac
exit 0
`, root, timer, timerDropIn, timerDropIn))
	const aptConfig = "etc/apt/apt.conf.d/99dockwell-automatic-reboot"
	put("usr/bin/apt-config", fmt.Sprintf(`#!/bin/sh
f=%q
if [ -f %q ]; then echo "REBOOT='false'"; exit 0; fi
if [ -n "$APT_CONFIG" ]; then f="$(sed -n 's/^Dir::Etc::Parts "\(.*\)";$/\1/p' "$APT_CONFIG")/99dockwell-automatic-reboot"; fi
native=%q
if [ ! -f "$native" ]; then native=/dev/null; fi
if [ ! -f "$f" ]; then f=/dev/null; fi
{ echo "REBOOT='false'"; sed -n "s/^Unattended-Upgrade::Automatic-Reboot \"\(.*\)\";$/REBOOT='\1'/p; s/^Unattended-Upgrade::Automatic-Reboot-Time \"\(.*\)\";$/REBOOT_TIME='\1'/p" "$native" "$f"; } | awk -F= '{v[$1]=$0} END {for (k in v) print v[k]}'
`, filepath.Join(root, aptConfig), filepath.Join(root, "apt-shadow"), filepath.Join(root, "native-reboot")))
	if timer == aptScheduleTimer {
		put("etc/os-release", "ID=ubuntu\n")
		put("usr/bin/apt-get", "")
		put("usr/bin/unattended-upgrade", "")
		put("etc/apt/apt.conf.d/20auto-upgrades", "APT::Periodic::Unattended-Upgrade \"1\";\n")
	} else {
		put("etc/os-release", "ID=almalinux\nID_LIKE=\"rhel centos fedora\"\n")
		put("usr/bin/dnf-3", "")
		if err := os.Symlink("dnf-3", filepath.Join(root, dnfPath)); err != nil {
			t.Fatal(err)
		}
		put("usr/bin/dnf-automatic", "")
		put("etc/dnf/automatic.conf", dnfScheduleFixture)
		put("etc/systemd/system/timers.target.wants/"+timer, "")
	}
	r := New(Options{Root: root, StateDir: t.TempDir()})
	local := resource.Local{Drivers: resource.NewRegistry(&ScheduleDriver{Reader: r})}
	return r, local, resource.Ref{Kind: ScheduleKind, Scope: "srv_A", Name: "default"}, put
}

const dnfScheduleFixture = `[commands]
upgrade_type = security
apply_updates = yes
reboot = never
reboot_command = "shutdown -r +5 'Distribution message'"
random_sleep = 123
[emitters]
emit_via = stdio
`

func planSchedule(t *testing.T, local resource.Local, ref resource.Ref, next *spec.AutomaticUpdateSchedule) resource.Step {
	t.Helper()
	var desired resource.Desired
	desired.Ref = ref
	if next != nil {
		desired.Spec = next
	}
	steps, err := local.Plan(t.Context(), []resource.Desired{desired})
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 1 || steps[0].UpdateScheduleEvidence == "" {
		t.Fatalf("missing reviewed host settings: %#v", steps)
	}
	return steps[0]
}

func TestAutomaticUpdateSchedulePlanApplyAndUndo(t *testing.T) {
	for _, timer := range []string{aptScheduleTimer, dnfInstallTimer, dnfScheduleTimer} {
		t.Run(timer, func(t *testing.T) {
			r, local, ref, _ := scheduleFixture(t, timer)
			before, err := r.readScheduleFiles(timer)
			if err != nil {
				t.Fatal(err)
			}
			next := &spec.AutomaticUpdateSchedule{UpdateTime: "03:45", RebootTime: "05:30"}
			step := planSchedule(t, local, ref, next)
			if step.Action != resource.ActionCreate || len(step.Changes) != 2 || step.Changes[0].From != "06:00" || step.Changes[1].From != "off" || step.UpdateSchedule.GetServerTimeZone() != "UTC" {
				t.Fatalf("schedule plan = %+v", step)
			}
			for range 2 {
				if err := local.Apply(t.Context(), step, next); err != nil {
					t.Fatal(err)
				}
			}
			assertTimer(t, r, timer, "active")
			files, err := r.readScheduleFiles(timer)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(files[1].Body), "OnCalendar=*-*-* 03:45:00") ||
				!strings.Contains(string(files[0].Body), "05:30") {
				t.Fatalf("automatic update files = %s", files)
			}
			if timer != aptScheduleTimer && !strings.Contains(string(files[0].Body), "upgrade_type = security") {
				t.Fatal("editing the schedule changed dnf's update policy")
			}
			off := &spec.AutomaticUpdateSchedule{UpdateTime: "05:45"}
			if err := local.Apply(t.Context(), planSchedule(t, local, ref, off), off); err != nil {
				t.Fatal(err)
			}
			if timer != aptScheduleTimer {
				body, err := os.ReadFile(r.path("etc/dnf/automatic.conf"))
				if err != nil || !strings.Contains(string(body), "reboot = never") ||
					!strings.Contains(string(body), "random_sleep = 123") || !strings.Contains(string(body), "Distribution message") {
					t.Fatalf("turning reboot off changed DNF's command or delay: %s, %v", body, err)
				}
			}
			if err := local.Apply(t.Context(), planSchedule(t, local, ref, nil), nil); err != nil {
				t.Fatal(err)
			}
			assertTimer(t, r, timer, "active")
			after, err := r.readScheduleFiles(timer)
			if err != nil || !equalScheduleFiles(before, after) {
				t.Fatalf("undo = %v, %v, want %v", after, err, before)
			}
		})
	}
}

func TestAutomaticUpdateScheduleRejectsDriftAndRollsBackFailedActivation(t *testing.T) {
	r, local, ref, put := scheduleFixture(t, dnfInstallTimer)
	next := &spec.AutomaticUpdateSchedule{UpdateTime: "03:45", RebootTime: "05:30"}
	step := planSchedule(t, local, ref, next)
	put("etc/dnf/automatic.conf", dnfScheduleFixture+"# edited after review\n")
	if err := local.Apply(t.Context(), step, next); err == nil || !strings.Contains(err.Error(), "Review the time again") {
		t.Fatalf("local edit after review = %v", err)
	}
	before, err := r.readScheduleFiles(dnfInstallTimer)
	if err != nil {
		t.Fatal(err)
	}
	step = planSchedule(t, local, ref, next)
	put("refuse-reload", "")
	if err := local.Apply(t.Context(), step, next); err == nil {
		t.Fatal("failed timer reload applied the change")
	}
	assertTimer(t, r, dnfInstallTimer, "active")
	after, err := r.readScheduleFiles(dnfInstallTimer)
	if err != nil || !equalScheduleFiles(before, after) {
		t.Fatalf("rollback = %v, %v, want %v", after, err, before)
	}
	if _, err := os.Stat(filepath.Join(r.stateDir, schedulePending)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("journal after rollback: %v", err)
	}
}

func TestAutomaticUpdateScheduleRecoversInterruptedWrite(t *testing.T) {
	r, _, _, put := scheduleFixture(t, dnfInstallTimer)
	before, err := r.inspectSchedule(t.Context(), dnfInstallTimer)
	if err != nil {
		t.Fatal(err)
	}
	after, err := r.renderSchedule(before.Timer, before.Files, &spec.AutomaticUpdateSchedule{UpdateTime: "04:05"})
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(r.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	journal := scheduleJournal{ID: "interrupted", Timer: before.Timer, Before: before.Files, After: after}
	if err := writeScheduleJSON(root, schedulePending, journal); err != nil {
		t.Fatal(err)
	}
	if err := r.replaceScheduleFiles(before.Timer, before.Files, []scheduleFile{after[0], before.Files[1]}); err != nil {
		t.Fatal(err)
	}
	put("timer-state", "inactive\n")
	restarted := New(Options{Root: r.root, StateDir: r.stateDir})
	if err := restarted.RecoverSchedule(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertTimer(t, restarted, before.Timer, "active")
	files, err := restarted.readScheduleFiles(before.Timer)
	if err != nil || !equalScheduleFiles(files, before.Files) {
		t.Fatalf("restart recovery = %v, %v, want %v", files, err, before.Files)
	}
}

func TestDNF5DoesNotEditDNF4Timers(t *testing.T) {
	r, _, _, put := scheduleFixture(t, dnfInstallTimer)
	put("usr/bin/dnf5", "")
	if err := os.Remove(r.path(dnfPath)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("dnf5", r.path(dnfPath)); err != nil {
		t.Fatal(err)
	}
	if timer, err := r.activeScheduleTimer(t.Context()); err == nil || timer != "" {
		t.Fatalf("dnf 5 selected a dnf 4 timer: %q, %v", timer, err)
	}
}

func TestAutomaticUpdateScheduleRejectsUnknownOrAmbiguousDNFConfiguration(t *testing.T) {
	for _, body := range []string{
		"[commands]\napply_updates = yes\n",
		dnfScheduleFixture + "\n[commands]\nreboot=when-needed\n",
		strings.Replace(dnfScheduleFixture, "reboot = never", "reboot = never\nreboot = when-needed", 1),
		strings.Replace(dnfScheduleFixture, "reboot = never", "reboot = never\n  when-needed", 1),
	} {
		if _, err := renderDNFSchedule([]byte(body), "04:30"); err == nil {
			t.Errorf("accepted ambiguous or unsupported configuration %q", body)
		}
	}
}

func TestAutomaticUpdateScheduleOnRealHostTools(t *testing.T) {
	t.Run("systemd calendar", func(t *testing.T) {
		analyze, err := exec.LookPath("systemd-analyze")
		if err != nil {
			t.Skip(err)
		}
		files, err := (&Reader{}).renderSchedule(aptScheduleTimer, make([]scheduleFile, 2), &spec.AutomaticUpdateSchedule{UpdateTime: "03:45"})
		if err != nil {
			t.Fatal(err)
		}
		var calendar string
		for line := range strings.Lines(string(files[1].Body)) {
			if value, ok := strings.CutPrefix(strings.TrimSpace(line), "OnCalendar="); ok && value != "" {
				calendar = value
			}
		}
		cmd := exec.CommandContext(t.Context(), analyze, "calendar", calendar)
		if got, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(got), "03:45:00") {
			t.Fatalf("systemd did not accept the rendered schedule: %v, %s", err, got)
		}
	})
	t.Run("apt reboot settings", func(t *testing.T) {
		aptConfig, err := exec.LookPath("apt-config")
		if err != nil {
			t.Skip(err)
		}
		path := t.TempDir()
		files, err := (&Reader{}).renderSchedule(aptScheduleTimer, make([]scheduleFile, 2), &spec.AutomaticUpdateSchedule{UpdateTime: "03:45", RebootTime: "05:30"})
		if err != nil {
			t.Fatal(err)
		}
		config := filepath.Join(path, "apt.conf")
		body := fmt.Appendf(nil, "Dir::Etc::main %q;\nDir::Etc::parts %q;\n", filepath.Join(path, "empty"), path)
		if err := os.WriteFile(config, append(body, files[0].Body...), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), aptConfig, "shell", "REBOOT", "Unattended-Upgrade::Automatic-Reboot", "TIME", "Unattended-Upgrade::Automatic-Reboot-Time")
		cmd.Env = append(os.Environ(), "APT_CONFIG="+config)
		got, err := cmd.CombinedOutput()
		if err != nil || string(got) != "REBOOT='true'\nTIME='05:30'\n" {
			t.Fatalf("apt did not read the rendered reboot settings: %v, %s", err, got)
		}
	})
}

func assertTimer(t *testing.T, r *Reader, timer, want string) {
	t.Helper()
	got, err := r.scheduleProperty(t.Context(), timer, "ActiveState")
	if err != nil || got != want {
		t.Fatalf("%s state = %q, %v, want %s", timer, got, err, want)
	}
}

func TestScheduleHandEditIsVisibleAndHasReviewedRepairAndRelease(t *testing.T) {
	r, local, ref, put := scheduleFixture(t, dnfInstallTimer)
	next := &spec.AutomaticUpdateSchedule{UpdateTime: "03:45", RebootTime: "05:30"}
	if err := local.Apply(t.Context(), planSchedule(t, local, ref, next), next); err != nil {
		t.Fatal(err)
	}
	changed := strings.Replace(dnfScheduleFixture, "reboot = never", "reboot = when-changed", 1) + "# hand edit\n"
	put("etc/dnf/automatic.conf", changed)
	auto := &v1.AutomaticUpdates{Tool: "dnf-automatic", On: true}
	r.showSchedule(t.Context(), auto)
	if !auto.GetScheduleDrifted() || !auto.GetScheduleRepairable() || auto.GetUpdateTime() != "03:45" ||
		!auto.GetRebootEnabled() || auto.GetRebootTime() != "" || auto.GetSavedRebootTime() != "05:30" {
		t.Fatalf("live and saved settings = %v", auto)
	}
	driver := &ScheduleDriver{Reader: r}
	if _, err := driver.Observe(t.Context(), ref); err == nil {
		t.Fatal("manual changes read as kept")
	}
	if _, err := local.Plan(t.Context(), []resource.Desired{{Ref: ref, Undoes: "chg_original"}}); err == nil || !strings.Contains(err.Error(), "before reviewing Undo") {
		t.Fatalf("undo of drifted settings: %v", err)
	}
	if _, err := local.Plan(t.Context(), []resource.Desired{{Ref: ref, Spec: &spec.AutomaticUpdateSchedule{UpdateTime: "04:45"}}}); err == nil {
		t.Fatal("a regular edit overwrote drifted settings")
	}
	repair := planSchedule(t, local, ref, next)
	if !strings.Contains(strings.Join(repair.UpdateSchedule.GetDriftedFiles(), " "), "/etc/dnf/automatic.conf") {
		t.Fatalf("repair did not show the changed file: %v", repair.UpdateSchedule)
	}
	if err := local.Apply(t.Context(), repair, next); err != nil {
		t.Fatal(err)
	}
	put("etc/dnf/automatic.conf", changed)
	put("timer-state", "inactive\n")
	remove := planSchedule(t, local, ref, nil)
	if len(remove.UpdateSchedule.GetKeptFiles()) != 1 {
		t.Fatalf("removal did not identify the file it keeps: %v", remove.UpdateSchedule)
	}
	if err := local.Apply(t.Context(), remove, nil); err != nil {
		t.Fatal(err)
	}
	assertTimer(t, r, dnfInstallTimer, "inactive")
	body, err := os.ReadFile(r.path("etc/dnf/automatic.conf"))
	if err != nil || string(body) != changed || r.exists(timerPath(dnfInstallTimer)) {
		t.Fatalf("release overwrote the external edit or left the timer override: %s, %v", body, err)
	}
}

func TestScheduleRefusesUnreviewedFilesAndConflictingNativeSettings(t *testing.T) {
	for _, tc := range []struct {
		name    string
		setup   string
		value   string
		atApply bool
		want    string
	}{
		{"custom timer override", "custom-drop", "/etc/systemd/system/custom.conf", false, "custom override"},
		{"running updater", "service-status", "active", true, "updates are running"},
		{"updater starts as timer stops", "updater-starts-on-stop", "", true, "updates are running"},
		{"apt config overrides change", "apt-shadow", "", true, "another apt setting"},
		{"timer readback changed", "wrong-calendar", "", true, "did not load"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, local, ref, put := scheduleFixture(t, aptScheduleTimer)
			next := &spec.AutomaticUpdateSchedule{UpdateTime: "03:45", RebootTime: "05:30"}
			if tc.atApply {
				step := planSchedule(t, local, ref, next)
				put(tc.setup, tc.value)
				if err := local.Apply(t.Context(), step, next); err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("apply = %v, want %s", err, tc.want)
				}
				assertTimer(t, r, aptScheduleTimer, "active")
				if r.exists(timerPath(aptScheduleTimer)) {
					t.Fatal("failed apply left a timer override")
				}
			} else {
				put(tc.setup, tc.value)
				if _, err := local.Plan(t.Context(), []resource.Desired{{Ref: ref, Spec: next}}); err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("plan = %v, want %s", err, tc.want)
				}
			}
		})
	}
	r, _, _, put := scheduleFixture(t, dnfInstallTimer)
	original, err := r.readScheduleFiles(dnfInstallTimer)
	if err != nil {
		t.Fatal(err)
	}
	put("etc/dnf/automatic.conf", dnfScheduleFixture+"# concurrent edit\n")
	if err := r.replaceScheduleFiles(dnfInstallTimer, original, original); err == nil || !strings.Contains(err.Error(), "changed outside") {
		t.Fatalf("replacement = %v", err)
	}
}

func TestScheduleZoneChangeInvalidatesTheReviewedTime(t *testing.T) {
	r, local, ref, put := scheduleFixture(t, aptScheduleTimer)
	next := &spec.AutomaticUpdateSchedule{UpdateTime: "03:45", KeepNativeReboot: true}
	before := planSchedule(t, local, ref, next)
	put("etc/timezone", "America/Los_Angeles\n")
	after := planSchedule(t, local, ref, next)
	if before.UpdateScheduleEvidence == after.UpdateScheduleEvidence || after.UpdateSchedule.GetServerUtcOffsetSeconds() == 0 {
		t.Fatalf("zone change did not move the evidence or offset: %v", after)
	}
	if err := local.Apply(t.Context(), before, next); err == nil || !strings.Contains(err.Error(), "Review the time again") {
		t.Fatalf("old plan after changing time zone = %v", err)
	}
	if err := local.Apply(t.Context(), after, next); err != nil {
		t.Fatal(err)
	}
	if r.exists("etc/apt/apt.conf.d/99dockwell-automatic-reboot") {
		t.Fatal("an update time-only edit changed apt reboot settings")
	}
	steps, err := local.Plan(t.Context(), []resource.Desired{{Ref: ref, Spec: next}})
	if err != nil || len(steps) != 1 || steps[0].Action != resource.ActionNone || len(steps[0].Changes) != 0 {
		t.Fatalf("same times planned a step: %v, %v", steps, err)
	}
}

func assertScheduleChange(t *testing.T, step resource.Step, path, from, to string) {
	t.Helper()
	for _, change := range step.Changes {
		if change.Path == path && change.From == from && change.To == to {
			return
		}
	}
	t.Fatalf("plan did not show %s changing from %q to %q: %+v", path, from, to, step.Changes)
}

func TestScheduleDNFRepairAndReleaseKeepOutsideSettings(t *testing.T) {
	r, local, ref, put := scheduleFixture(t, dnfInstallTimer)
	const path = "etc/dnf/automatic.conf"
	next := &spec.AutomaticUpdateSchedule{UpdateTime: "03:45", RebootTime: "05:30"}
	if err := local.Apply(t.Context(), planSchedule(t, local, ref, next), next); err != nil {
		t.Fatal(err)
	}
	files, err := r.readScheduleFiles(dnfInstallTimer)
	if err != nil {
		t.Fatal(err)
	}
	withMail := strings.Replace(string(files[0].Body), "emit_via = stdio", "emit_via = email", 1)
	put(path, withMail)
	repair := planSchedule(t, local, ref, next)
	if len(repair.Changes) != 0 || len(repair.UpdateSchedule.GetKeptFiles()) != 1 {
		t.Fatalf("an unrelated edit should keep the same schedule and retain the file: %+v", repair)
	}
	if err := local.Apply(t.Context(), repair, next); err != nil {
		t.Fatal(err)
	}
	files, err = r.readScheduleFiles(dnfInstallTimer)
	if err != nil || !strings.Contains(string(files[0].Body), "emit_via = email") {
		t.Fatalf("repair discarded the admin's emitter: %q, %v", files, err)
	}

	changed := strings.Replace(withMail, "reboot = when-needed", "reboot = when-changed", 1)
	changed = strings.Replace(changed, "/usr/sbin/shutdown -r 05:30", "/usr/sbin/shutdown -r 07:30", 1)
	put(path, changed)
	repair = planSchedule(t, local, ref, next)
	assertScheduleChange(t, repair, "reboot_policy", "when-changed", "when-needed")
	assertScheduleChange(t, repair, "reboot_command", "07:30", "05:30")
	if err := local.Apply(t.Context(), repair, next); err != nil {
		t.Fatal(err)
	}

	// An outside policy stays while Dockwell's own command and time go back.
	put(path, strings.Replace(withMail, "reboot = when-needed", "reboot = when-changed", 1))
	release := planSchedule(t, local, ref, nil)
	assertScheduleChange(t, release, "update_time", "03:45", "06:00")
	assertScheduleChange(t, release, "reboot_time", "05:30", rebootNative)
	assertScheduleChange(t, release, "reboot_command", "05:30", rebootNative)
	if release.UpdateSchedule.GetUnmanagedReboot() != rebootNative {
		t.Fatal("release did not say that the changed reboot policy becomes unmanaged")
	}
	if err := local.Apply(t.Context(), release, nil); err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(dnfScheduleFixture, "emit_via = stdio", "emit_via = email", 1)
	want = strings.Replace(want, "reboot = never", "reboot = when-changed", 1)
	files, err = r.readScheduleFiles(dnfInstallTimer)
	if err != nil || string(files[0].Body) != want {
		t.Fatalf("released DNF settings = %q, %v, want %q", files, err, want)
	}
}

func TestScheduleAptRepairAndReleaseKeepOutsideSettings(t *testing.T) {
	r, local, ref, put := scheduleFixture(t, aptScheduleTimer)
	const other = "Unattended-Upgrade::Mail \"ops@example.test\";\n"
	const path = "etc/apt/apt.conf.d/99dockwell-automatic-reboot"
	next := &spec.AutomaticUpdateSchedule{UpdateTime: "03:45", RebootTime: "05:30"}
	if err := local.Apply(t.Context(), planSchedule(t, local, ref, next), next); err != nil {
		t.Fatal(err)
	}
	put(path, aptReboot+" \"true\";\n"+aptRebootTime+" \"07:30\";\n"+other)
	repair := planSchedule(t, local, ref, next)
	assertScheduleChange(t, repair, "reboot_time", "07:30", "05:30")
	if err := local.Apply(t.Context(), repair, next); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(r.path(path))
	if err != nil || !strings.Contains(string(body), other) {
		t.Fatalf("apt repair lost an outside setting: %s, %v", body, err)
	}

	// Native apt settings can change while Dockwell's fragment overrides them.
	put("native-reboot", aptReboot+" \"true\";\n"+aptRebootTime+" \"08:15\";\n")
	release := planSchedule(t, local, ref, nil)
	assertScheduleChange(t, release, "update_time", "03:45", "06:00")
	assertScheduleChange(t, release, "reboot_time", "05:30", "08:15")
	if err := local.Apply(t.Context(), release, nil); err != nil {
		t.Fatal(err)
	}
	body, err = os.ReadFile(r.path(path))
	if err != nil || string(body) != other {
		t.Fatalf("released apt override = %q, %v, want %q", body, err, other)
	}
}

func TestScheduleWarnsAboutPersistentCatchUpWhenApplyingAndReleasing(t *testing.T) {
	r, local, ref, put := scheduleFixture(t, aptScheduleTimer)
	r.now = func() time.Time { return time.Date(2026, time.December, 5, 10, 0, 0, 0, time.UTC) }
	put("timer-persistent", "yes\n")
	put("timer-last-trigger", "Sat 2026-12-05 06:00:00 UTC\n")
	next := &spec.AutomaticUpdateSchedule{UpdateTime: "09:00", RebootTime: "05:30"}
	step := planSchedule(t, local, ref, next)
	if !step.UpdateSchedule.GetTimerCatchesUp() || !step.UpdateSchedule.GetCatchUpMayReboot() || step.UpdateSchedule.GetTimerDelay() != "1h" {
		t.Fatalf("missed time with a reboot: %v", step.UpdateSchedule)
	}
	r.now = func() time.Time { return time.Date(2026, time.December, 5, 8, 0, 0, 0, time.UTC) }
	future := planSchedule(t, local, ref, next)
	if future.UpdateSchedule.GetTimerCatchesUp() || future.UpdateScheduleEvidence == step.UpdateScheduleEvidence {
		t.Fatalf("future time didn't clear the catch-up notice and update its evidence: %+v", future)
	}
	if err := local.Apply(t.Context(), future, next); err != nil {
		t.Fatal(err)
	}
	put("timer-last-trigger", "Sat 2026-12-05 04:00:00 UTC\n")
	release := planSchedule(t, local, ref, nil)
	if !release.UpdateSchedule.GetTimerCatchesUp() || release.UpdateSchedule.GetCatchUpMayReboot() {
		t.Fatalf("missed distribution time without a reboot: %v", release.UpdateSchedule)
	}
}

func TestScheduleReadsTimedatectlAndLocaltime(t *testing.T) {
	now := time.Date(2026, time.December, 5, 12, 0, 0, 0, time.UTC)
	r, _, _, put := scheduleFixture(t, aptScheduleTimer)
	r.now = func() time.Time { return now }
	link := r.path("etc/localtime")
	if err := os.Symlink("/usr/share/zoneinfo/America/Los_Angeles", link); err != nil {
		t.Fatal(err)
	}
	put("usr/bin/timedatectl", "#!/bin/sh\necho Asia/Tokyo\n")
	if zone, offset := r.serverClock(t.Context()); zone != "Asia/Tokyo" || offset != 9*3600 {
		t.Fatalf("timedatectl zone = %q, %d", zone, offset)
	}
	if err := os.Remove(r.path("usr/bin/timedatectl")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(r.path("etc/timezone")); err != nil {
		t.Fatal(err)
	}
	if zone, offset := r.serverClock(t.Context()); zone != "America/Los_Angeles" || offset != -8*3600 {
		t.Fatalf("localtime zone = %q, %d", zone, offset)
	}
}

func TestScheduleFirstEditRequiresAChangeAndShowsNativeReboot(t *testing.T) {
	_, local, ref, put := scheduleFixture(t, dnfInstallTimer)
	config := strings.Replace(dnfScheduleFixture, "reboot = never", "reboot = when-needed", 1)
	put("etc/dnf/automatic.conf", config)
	same := &spec.AutomaticUpdateSchedule{UpdateTime: "06:00", KeepNativeReboot: true}
	_, err := local.Plan(t.Context(), []resource.Desired{{Ref: ref, Spec: same}})
	if err == nil || !strings.Contains(err.Error(), "already uses these times") {
		t.Fatalf("no-op first edit = %v", err)
	}
	step := planSchedule(t, local, ref, &spec.AutomaticUpdateSchedule{UpdateTime: "06:00"})
	assertScheduleChange(t, step, "reboot_time", rebootNative, rebootOff)
}

func TestScheduleOffDoesNotOwnTheNativeRebootCommand(t *testing.T) {
	for _, timer := range []string{aptScheduleTimer, dnfInstallTimer} {
		t.Run(timer, func(t *testing.T) {
			r, local, ref, put := scheduleFixture(t, timer)
			next := &spec.AutomaticUpdateSchedule{UpdateTime: "03:45"}
			if err := local.Apply(t.Context(), planSchedule(t, local, ref, next), next); err != nil {
				t.Fatal(err)
			}
			names, err := scheduleFiles(timer)
			if err != nil {
				t.Fatal(err)
			}
			const custom = "/usr/local/bin/maintenance-reboot"
			switch timer {
			case aptScheduleTimer:
				put(names[0], aptReboot+" \"false\";\n"+aptRebootTime+" \"02:15\";\n")
			case dnfInstallTimer:
				put(names[0], strings.Replace(dnfScheduleFixture, "shutdown -r +5 'Distribution message'", custom, 1))
			}
			if err := local.Apply(t.Context(), planSchedule(t, local, ref, next), next); err != nil {
				t.Fatal(err)
			}
			if err := local.Apply(t.Context(), planSchedule(t, local, ref, nil), nil); err != nil {
				t.Fatal(err)
			}
			body, err := os.ReadFile(r.path(names[0]))
			want := custom
			if timer == aptScheduleTimer {
				want = "02:15"
			}
			if err != nil || !strings.Contains(string(body), want) {
				t.Fatalf("release lost the command Dockwell never set: %q, %v", body, err)
			}
		})
	}
}

func TestScheduleTimerRecoveryOnlyChangesTheCalendar(t *testing.T) {
	r, local, ref, put := scheduleFixture(t, aptScheduleTimer)
	next := &spec.AutomaticUpdateSchedule{UpdateTime: "03:45", KeepNativeReboot: true}
	if err := local.Apply(t.Context(), planSchedule(t, local, ref, next), next); err != nil {
		t.Fatal(err)
	}
	path := timerPath(aptScheduleTimer)
	put(path, "[Timer]\nOnCalendar=\nOnCalendar=*-*-* 02:30:00\nAccuracySec=5s\n")
	repair := planSchedule(t, local, ref, next)
	assertScheduleChange(t, repair, "update_time", "02:30", "03:45")
	if err := local.Apply(t.Context(), repair, next); err != nil {
		t.Fatal(err)
	}
	release := planSchedule(t, local, ref, nil)
	assertScheduleChange(t, release, "update_time", "03:45", "06:00")
	if err := local.Apply(t.Context(), release, nil); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(r.path(path))
	if err != nil || string(body) != "[Timer]\nAccuracySec=5s\n" {
		t.Fatalf("timer recovery lost the outside accuracy setting: %q, %v", body, err)
	}
}

func TestScheduleProjectsAptRebootWithRealAptConfig(t *testing.T) {
	cmd, err := exec.LookPath("apt-config")
	if err != nil {
		t.Skip("apt-config is not installed")
	}
	r, _, _, put := scheduleFixture(t, aptScheduleTimer)
	if err := os.Remove(r.path("usr/bin/apt-config")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(cmd, r.path("usr/bin/apt-config")); err != nil {
		t.Fatal(err)
	}
	put("etc/apt/apt.conf.d/50native", aptReboot+" \"true\";\n"+aptRebootTime+" \"08:15\";\n")
	put("etc/apt/apt.conf.d/99dockwell-automatic-reboot", aptReboot+" \"false\";\n")
	result, err := r.projectedAptReboot(t.Context(), scheduleFile{})
	if err != nil || result.Value != "08:15" {
		t.Fatalf("apt with the Dockwell override removed = %+v, %v", result, err)
	}
}
