// SPDX-License-Identifier: AGPL-3.0-only

package updates

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
)

const (
	rebootOff     = "off"
	rebootNative  = "native"
	rebootUnknown = "unknown"
)

type rebootSettings struct {
	Value   string
	Mode    string
	Command string
}

type scheduleRefusal struct {
	code    string
	message string
}

func (e scheduleRefusal) Error() string { return e.message }

func setScheduleReason(automatic *v1.AutomaticUpdates, err error) {
	if err == nil {
		return
	}
	var refusal scheduleRefusal
	if errors.As(err, &refusal) {
		automatic.ScheduleReasonCode = refusal.code
	}
	automatic.ScheduleReason = strings.TrimSuffix(err.Error(), ".") + "."
}

func (r *Reader) serverClock(ctx context.Context) (string, int) {
	zone := ""
	const what = "Reading the server time zone"
	if res, err := r.run(ctx, what, "/usr/bin/timedatectl", 3*time.Second, "show", "--property=Timezone", "--value"); err == nil && res.code == 0 {
		zone = strings.TrimSpace(string(res.out))
	}
	if zone == "" {
		link, _ := os.Readlink(r.path("etc/localtime"))
		_, zone, _ = strings.Cut(link, "zoneinfo/")
	}
	if zone == "" {
		body, _ := os.ReadFile(r.path("etc/timezone"))
		zone = strings.TrimSpace(string(body))
	}
	if zone == "" || zone == "Local" {
		return "", 0
	}
	location, err := time.LoadLocation(zone)
	if err != nil {
		return "", 0
	}
	_, offset := r.now().In(location).Zone()
	return zone, offset
}

func calendarRules(output string) string {
	var calendars []string
	for _, part := range strings.Split(output, "OnCalendar=")[1:] {
		value, _, _ := strings.Cut(part, " ;")
		calendars = append(calendars, strings.TrimSpace(value))
	}
	return strings.Join(calendars, "\n")
}

func dailySlot(calendar string) string {
	s, ok := strings.CutPrefix(calendar, "*-*-* ")
	if !ok || len(s) != len("06:00:00") {
		return ""
	}
	slot, ok := strings.CutSuffix(s, ":00")
	if !ok || !validScheduleTime(slot) {
		return ""
	}
	return slot
}

func (r *Reader) inspectSchedule(ctx context.Context, timer string) (scheduleSnapshot, error) {
	snap := scheduleSnapshot{Timer: timer}
	snap.Clock, snap.Offset = r.serverClock(ctx)
	var err error
	if snap.Files, err = r.readScheduleFiles(timer); err != nil {
		return snap, err
	}
	for _, pick := range []struct {
		name string
		into *string
	}{
		{"ActiveState", &snap.Active},
		{"DropInPaths", &snap.Paths},
		{"TimersMonotonic", &snap.Monotonic},
		{"TimersCalendar", &snap.Calendar},
		{"RandomizedDelayUSec", &snap.Delay},
		{"Persistent", &snap.Persistent},
		{"LastTriggerUSec", &snap.LastTrigger},
	} {
		if *pick.into, err = r.scheduleProperty(ctx, timer, pick.name); err != nil {
			return snap, err
		}
	}
	snap.Calendar = calendarRules(snap.Calendar)
	if snap.Delay == "0" || snap.Delay == "0us" {
		snap.Delay = ""
	}
	snap.Reboot, err = r.readReboot(ctx, timer, snap.Files[0])
	if err != nil {
		snap.Reboot.Value = rebootUnknown
	}
	return snap, err
}

func (r *Reader) readReboot(ctx context.Context, timer string, file scheduleFile) (rebootSettings, error) {
	if timer != aptScheduleTimer {
		return readDNFReboot(file.Body)
	}
	return r.readAptReboot(ctx)
}

func (r *Reader) readAptReboot(ctx context.Context, extraEnv ...string) (rebootSettings, error) {
	res, err := r.runWithEnv(ctx, "Reading the unattended-upgrades reboot settings", "/usr/bin/apt-config", 10*time.Second, extraEnv,
		"shell", "REBOOT", aptReboot, "REBOOT_TIME", aptRebootTime)
	if err != nil {
		return rebootSettings{}, err
	}
	if res.code != 0 {
		return rebootSettings{}, fail("Reading the unattended-upgrades reboot settings", res)
	}
	var mode, command string
	for line := range strings.Lines(string(res.out)) {
		key, val, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch key {
		case "REBOOT":
			mode = strings.Trim(val, "'")
		case "REBOOT_TIME":
			command = strings.Trim(val, "'")
		}
	}
	switch strings.ToLower(mode) {
	case "true", "yes", "on", "1", "enable", "enabled":
		return rebootSetting(mode, command, command), nil
	default:
		return rebootSettings{Value: rebootOff, Mode: mode, Command: command}, nil
	}
}

// Use apt's own parser and the current fragment precedence when the plan
// removes or restores keys in Dockwell's fragment.
func (r *Reader) projectedAptReboot(ctx context.Context, file scheduleFile) (rebootSettings, error) {
	const parts = "etc/apt/apt.conf.d"
	files, err := os.ReadDir(r.path(parts))
	if err != nil {
		return rebootSettings{}, err
	}
	tmp, err := os.MkdirTemp(r.stateDir, "apt-reboot-review-")
	if err != nil {
		return rebootSettings{}, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	projected := filepath.Join(tmp, "parts")
	if err := os.Mkdir(projected, 0o700); err != nil {
		return rebootSettings{}, err
	}
	names, _ := scheduleFiles(aptScheduleTimer)
	owned := filepath.Base(names[0])
	for _, entry := range files {
		name := entry.Name()
		if name != owned {
			if err := os.Symlink(r.path(filepath.Join(parts, name)), filepath.Join(projected, name)); err != nil {
				return rebootSettings{}, err
			}
		}
	}
	if file.Mode != 0 {
		if err := os.WriteFile(filepath.Join(projected, owned), file.Body, 0o600); err != nil {
			return rebootSettings{}, err
		}
	}
	// APT_CONFIG is read before apt loads its fragments. A command-line -o
	// would set the directory too late, after the original files were parsed.
	config := filepath.Join(tmp, "apt.conf")
	contents := fmt.Sprintf("Dir::Etc::Parts %q;\nDir::Etc::Main %q;\n", projected, r.path("etc/apt/apt.conf"))
	if err := os.WriteFile(config, []byte(contents), 0o600); err != nil {
		return rebootSettings{}, err
	}
	return r.readAptReboot(ctx, "APT_CONFIG="+config)
}

func readDNFReboot(body []byte) (rebootSettings, error) {
	lines, keys, err := dnfKeys(body)
	if err != nil {
		return rebootSettings{}, err
	}
	value := func(k string) string {
		if index, found := keys[k]; found {
			_, v, _ := strings.Cut(lines[index], "=")
			return strings.Trim(strings.TrimSpace(v), "\"'")
		}
		return ""
	}
	mode, command := value("reboot"), value("reboot_command")
	switch mode {
	case "", "never":
		return rebootSettings{Value: rebootOff, Mode: mode, Command: command}, nil
	case "when-needed", "when-changed":
		pieces := strings.Fields(command)
		if len(pieces) == 3 && (pieces[0] == "shutdown" || pieces[0] == "/usr/sbin/shutdown") && pieces[1] == "-r" {
			return rebootSetting(mode, command, pieces[2]), nil
		}
		return rebootSetting(mode, command, ""), nil
	default:
		return rebootSettings{}, errors.New("the DNF reboot policy is unknown. Choose a native DNF reboot policy to edit the time")
	}
}

func rebootSetting(mode, command, slot string) rebootSettings {
	if !validScheduleTime(slot) {
		slot = rebootNative
	}
	return rebootSettings{Value: slot, Mode: mode, Command: command}
}

func (s scheduleSnapshot) customTimer(record scheduleRecord) error {
	if record.Schedule == nil && (s.Paths != "" || s.Files[1].Mode != 0 || s.Timer == aptScheduleTimer && s.Files[0].Mode != 0) {
		return scheduleRefusal{code: "custom_timer_override", message: fmt.Sprintf("the updater already has a custom override. Remove the conflicting override for %s to edit its time in Dockwell", s.Timer)}
	}
	if record.Schedule != nil && s.Paths != "" && s.Paths != "/"+timerPath(s.Timer) {
		return scheduleRefusal{code: "custom_timer_override", message: fmt.Sprintf("an outside override can control %s. Remove it before restoring Dockwell's time", s.Timer)}
	}
	if s.Monotonic != "" || dailySlot(s.Calendar) == "" {
		return errors.New("the updater does not have one daily clock time. Use a daily calendar timer to edit it in Dockwell")
	}
	if s.Clock == "" {
		return errors.New("the server's time zone could not be read. Set an IANA time zone on the server before editing the time")
	}
	return nil
}
