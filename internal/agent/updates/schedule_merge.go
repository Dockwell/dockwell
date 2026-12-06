// SPDX-License-Identifier: AGPL-3.0-only

package updates

import (
	"bytes"
	"errors"
	"fmt"
	"strings"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
)

const (
	aptReboot     = "Unattended-Upgrade::Automatic-Reboot"
	aptRebootTime = "Unattended-Upgrade::Automatic-Reboot-Time"
)

// Replace only the clock in a drifted timer drop-in. Leave other timer settings
// and comments where the administrator put them.
func mergeTimerClock(file scheduleFile, slot string) (scheduleFile, error) {
	var lines []string
	inTimer, found := false, false
	for _, line := range strings.Split(string(file.Body), "\n") {
		value := strings.TrimSpace(line)
		if slot == "" && value == "# Managed by Dockwell" {
			continue
		}
		if strings.HasPrefix(value, "[") {
			inTimer = value == "[Timer]"
		}
		key, _, ok := strings.Cut(value, "=")
		if !inTimer || !ok || strings.TrimSpace(key) != "OnCalendar" {
			lines = append(lines, line)
			continue
		}
		if !found && slot != "" {
			lines = append(lines, "OnCalendar=", "OnCalendar=*-*-* "+slot+":00")
		}
		found = true
	}
	if !found {
		return file, errors.New("the edited timer override has no calendar setting. Add one daily OnCalendar setting before restoring Dockwell's time")
	}
	file.Body = []byte(strings.Join(lines, "\n"))
	return file, nil
}

// In apt's dedicated fragment, accept simple top-level directives and comments.
// A scoped directive or include makes it unsafe to decide which keys we own.
func mergeAptReboot(file, desired scheduleFile, replaceTime bool) (scheduleFile, error) {
	if file.Mode == 0 {
		return desired, nil
	}
	var keep []string
	for line := range strings.Lines(string(file.Body)) {
		value := strings.TrimSpace(line)
		if value == "// Managed by Dockwell" {
			continue
		}
		if value == "" || strings.HasPrefix(value, "//") {
			keep = append(keep, line)
			continue
		}
		space := strings.IndexAny(value, " \t")
		if space < 0 {
			return file, errors.New("the edited apt override contains a compound directive. Move it to a separate apt fragment to change Dockwell's reboot settings")
		}
		key, tail := value[:space], strings.TrimSpace(value[space:])
		if len(tail) < 3 || strings.ContainsAny(key, "{}#;") || !strings.HasPrefix(tail, "\"") ||
			!strings.HasSuffix(tail, "\";") || strings.ContainsAny(tail[1:len(tail)-2], "\"\\") {
			return file, errors.New("the edited apt override contains a compound directive. Move it to a separate apt fragment to change Dockwell's reboot settings")
		}
		owned := strings.EqualFold(key, aptReboot) || replaceTime && strings.EqualFold(key, aptRebootTime)
		if !owned {
			keep = append(keep, line)
		}
	}
	if len(keep) == 0 {
		if desired.Mode != 0 {
			desired.Mode = file.Mode
		}
		return desired, nil
	}
	file.Body = append(bytes.Clone(desired.Body), strings.Join(keep, "")...)
	return file, nil
}

// Restore each DNF key only while it still holds Dockwell's last value. Keep the
// current file, including edits elsewhere and the spelling around each key.
func restoreDNFReboot(file scheduleFile, record scheduleRecord, restorePolicy bool) (scheduleFile, error) {
	if record.Schedule.GetKeepNativeReboot() || (!restorePolicy && record.Schedule.GetRebootTime() == "") {
		return file, nil
	}
	lines, keys, err := dnfKeys(file.Body)
	if err != nil {
		return file, err
	}
	last, lastKeys, err := dnfKeys(record.Applied[0].Body)
	if err != nil {
		return file, err
	}
	original, originalKeys, err := dnfKeys(record.Baseline[0].Body)
	if err != nil {
		return file, err
	}
	for _, key := range []string{"reboot", "reboot_command"} {
		if key == "reboot" && !restorePolicy || key == "reboot_command" && record.Schedule.GetRebootTime() == "" {
			continue
		}
		i, hasCurrent := keys[key]
		j, hasLast := lastKeys[key]
		k, hasOriginal := originalKeys[key]
		if !hasCurrent || !hasLast || !hasOriginal {
			continue
		}
		prefix, value, _ := strings.Cut(lines[i], "=")
		_, lastValue, _ := strings.Cut(last[j], "=")
		_, originalValue, _ := strings.Cut(original[k], "=")
		if strings.TrimSpace(value) == strings.TrimSpace(lastValue) && strings.TrimSpace(value) != strings.TrimSpace(originalValue) {
			lines[i] = prefix + "=" + originalValue
		}
	}
	file.Body = []byte(strings.Join(lines, "\n"))
	return file, nil
}

func (r *Reader) scheduleFilesAfterEdit(snap scheduleSnapshot, record scheduleRecord, next *spec.AutomaticUpdateSchedule) ([]scheduleFile, error) {
	files, err := r.renderSchedule(snap.Timer, snap.Files, next)
	if err != nil || record.Schedule == nil {
		return files, err
	}
	if len(record.Applied) != len(files) || len(record.Baseline) != len(files) {
		return nil, errors.New("the update settings backup is incomplete. Restore the backup before changing the override")
	}
	if snap.Files[1].Mode != 0 && (!legacyTimerDefaults(snap.Files[1]) || !equalScheduleFile(snap.Files[1], record.Applied[1])) {
		if files[1], err = mergeTimerClock(snap.Files[1], next.GetUpdateTime()); err != nil {
			return nil, err
		}
	}
	if snap.Timer == aptScheduleTimer {
		replaceTime := next.GetRebootTime() != "" || record.Schedule.GetRebootTime() != ""
		if next.GetKeepNativeReboot() {
			if !record.Schedule.GetKeepNativeReboot() {
				files[0], err = mergeAptReboot(snap.Files[0], record.Baseline[0], replaceTime)
			}
		} else {
			files[0], err = mergeAptReboot(snap.Files[0], files[0], replaceTime)
		}
	} else if next.GetRebootTime() == "" {
		files[0], err = restoreDNFReboot(files[0], record, next.GetKeepNativeReboot())
	}
	if err != nil {
		return nil, fmt.Errorf("reviewing the automatic updater configuration: %w", err)
	}
	return files, nil
}

func legacyTimerDefaults(file scheduleFile) bool {
	const prefix = "# Managed by Dockwell\n[Timer]\nOnCalendar=\nOnCalendar=*-*-* "
	const suffix = ":00\nRandomizedDelaySec=0\nAccuracySec=1s\nPersistent=false\n"
	slot, ok := strings.CutPrefix(string(file.Body), prefix)
	if !ok {
		return false
	}
	slot, ok = strings.CutSuffix(slot, suffix)
	return ok && validScheduleTime(slot)
}

func releaseTimerClock(snap scheduleSnapshot, record scheduleRecord) (scheduleFile, bool, error) {
	file := snap.Files[1]
	if equalScheduleFile(file, record.Baseline[1]) {
		return file, false, nil
	}
	if snap.Paths != "/"+timerPath(snap.Timer) || dailySlot(snap.Calendar) != record.Schedule.GetUpdateTime() {
		return file, true, nil
	}
	if strings.TrimSpace(string(file.Body)) == "# Managed by Dockwell\n[Timer]\nOnCalendar=\nOnCalendar=*-*-* "+record.Schedule.GetUpdateTime()+":00" ||
		legacyTimerDefaults(file) && equalScheduleFile(file, record.Applied[1]) {
		return record.Baseline[1], false, nil
	}
	file, err := mergeTimerClock(file, "")
	return file, false, err
}
