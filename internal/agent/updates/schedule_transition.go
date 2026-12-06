// SPDX-License-Identifier: AGPL-3.0-only

package updates

import (
	"context"
	"errors"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/resource"
)

type scheduleTransition struct {
	action  resource.Action
	before  scheduleSnapshot
	next    scheduleRecord
	words   *v1.UpdateScheduleReview
	changes []resource.Change
}

func (r *Reader) driftReason(ctx context.Context, record scheduleRecord, snap scheduleSnapshot) error {
	if record.Timer != snap.Timer || snap.Active != "active" {
		return scheduleRefusal{code: "timer_drift", message: "start the original timer to put its time back, or stop managing it"}
	}
	expectedReboot := record.Schedule.GetRebootTime()
	if expectedReboot == "" {
		expectedReboot = rebootOff
	}
	if snap.Paths != "/"+timerPath(snap.Timer) || !equalScheduleFiles(snap.Files, record.Applied) || dailySlot(snap.Calendar) != record.Schedule.GetUpdateTime() ||
		!record.Schedule.GetKeepNativeReboot() && expectedReboot != snap.Reboot.Value {
		return scheduleRefusal{code: "schedule_drift", message: "put back Dockwell's time or stop managing it"}
	}
	active, err := r.activeScheduleTimer(ctx)
	if err != nil || active != record.Timer {
		return scheduleRefusal{code: "timer_drift", message: "start the original timer to put its time back, or stop managing it"}
	}
	return nil
}

func (r *Reader) checkScheduleEdit(ctx context.Context, record scheduleRecord, snap scheduleSnapshot) error {
	if err := snap.customTimer(record); err != nil {
		return err
	}
	if _, err := r.renderSchedule(snap.Timer, snap.Files, &spec.AutomaticUpdateSchedule{UpdateTime: dailySlot(snap.Calendar)}); err != nil {
		return err
	}
	return r.checkUpdaterIdle(ctx, snap.Timer)
}

func (r *Reader) reviewTransition(ctx context.Context, next *spec.AutomaticUpdateSchedule) (scheduleTransition, error) {
	var out scheduleTransition
	record, err := r.recoverSchedule(ctx)
	if err != nil {
		return out, err
	}
	if next == nil && record.Schedule == nil {
		return out, nil
	}
	active, activeErr := r.activeScheduleTimer(ctx)
	timer := active
	if record.Schedule != nil {
		timer = record.Timer
	}
	if timer == "" {
		return out, activeErr
	}
	snap, err := r.inspectSchedule(ctx, timer)
	if err != nil && (next != nil || len(snap.Files) != 2 || snap.Active == "") {
		return out, err
	}
	out.before = snap
	// Include the current selection in the evidence even when we're only removing
	// the settings left behind on a timer that no longer runs.
	out.before.ActiveTimer = active
	out.words = &v1.UpdateScheduleReview{ServerTimeZone: snap.Clock, ServerUtcOffsetSeconds: int32(snap.Offset), TimerDelay: snap.Delay} //nolint:gosec // bounded by a day
	drift := record.Schedule != nil && r.driftReason(ctx, record, snap) != nil
	if drift {
		deploy := resource.DeployOf(ctx)
		if deploy.Undoes != "" || deploy.Rollback {
			return out, errors.New("the update settings changed outside Dockwell. Put back Dockwell's time or stop managing it before reviewing Undo again")
		}
		if next != nil && outsideAptReboot(record, snap) {
			return out, errors.New("an apt setting overrides Dockwell’s reboot settings. Remove it before putting the time back")
		}
		if next != nil && !proto.Equal(record.Schedule, next) {
			return out, errors.New("the update settings changed outside Dockwell. Put back Dockwell's time or stop managing it before editing")
		}
	}
	if next == nil {
		return r.stopManagingSchedule(ctx, out, record, drift)
	}
	if activeErr != nil {
		return out, activeErr
	}
	if active != timer {
		return out, errors.New("a different update timer is active. Start the original timer to put its time back, or stop managing it")
	}
	if err := r.checkScheduleEdit(ctx, record, snap); err != nil {
		return out, err
	}
	if !drift && proto.Equal(record.Schedule, next) {
		return out, nil
	}
	out.next = record
	out.next.Timer, out.next.Schedule = timer, next
	if record.Schedule == nil {
		out.next.Baseline, out.next.BaselineCalendar, out.next.BaselineReboot = snap.Files, snap.Calendar, snap.Reboot
	}
	out.next.Applied, err = r.scheduleFilesAfterEdit(snap, record, next)
	if err != nil {
		return out, err
	}
	if err := r.reviewScheduleEffects(ctx, &out, next.GetUpdateTime(), drift); err != nil {
		return out, err
	}
	out.words.RestoresTimerDefaults = legacyTimerDefaults(snap.Files[1]) && !legacyTimerDefaults(out.next.Applied[1])
	if out.words.RestoresTimerDefaults {
		r.scheduleCatchUp(&out, next.GetUpdateTime())
	}
	if !drift && len(out.changes) == 0 && equalScheduleFiles(snap.Files, out.next.Applied) {
		return out, nil
	}
	if !drift && record.Schedule == nil && len(out.changes) == 0 {
		return out, errors.New("the updater already uses these times. Change a setting before reviewing a plan")
	}
	out.action = resource.ActionUpdate
	if record.Schedule == nil {
		out.action = resource.ActionCreate
	}
	if drift {
		out.words.DriftedFiles = scheduleDriftFiles(record, snap)
		names, _ := scheduleFiles(timer)
		onlyManaged, err := r.renderSchedule(timer, record.Baseline, next)
		if err != nil {
			return out, err
		}
		for i, name := range names {
			if !equalScheduleFile(out.next.Applied[i], onlyManaged[i]) {
				out.words.KeptFiles = append(out.words.KeptFiles, "/"+name)
			}
		}
	}
	return out, nil
}

func (r *Reader) stopManagingSchedule(ctx context.Context, out scheduleTransition, record scheduleRecord, drift bool) (scheduleTransition, error) {
	out.action, out.next.Timer = resource.ActionDelete, record.Timer
	snap := out.before
	if drift {
		out.words.DriftedFiles = scheduleDriftFiles(record, snap)
	}
	names, err := scheduleFiles(record.Timer)
	if err != nil {
		return out, err
	}
	if len(record.Baseline) != len(names) || len(record.Applied) != len(names) || len(snap.Files) != len(names) {
		return out, errors.New("the update settings backup is incomplete. Restore the backup before removing the override")
	}
	out.next.Applied = append([]scheduleFile(nil), snap.Files...)
	var keepsClock bool
	out.next.Applied[1], keepsClock, err = releaseTimerClock(snap, record)
	if err != nil {
		return out, err
	}
	slot := distributionSlot(record.BaselineCalendar)
	if keepsClock {
		slot = scheduleSlot(snap.Calendar)
		out.words.UnmanagedUpdateTime = slot
		out.words.KeptFiles = append(out.words.KeptFiles, "/"+names[1])
	}
	if !record.Schedule.GetKeepNativeReboot() {
		sharedDNF := record.Timer != aptScheduleTimer && snap.ActiveTimer != record.Timer &&
			(snap.ActiveTimer != "" || snap.Active == "active")
		switch {
		case sharedDNF:
			// The other timer can use this same configuration right now.
		case record.Timer == aptScheduleTimer:
			out.next.Applied[0], err = mergeAptReboot(snap.Files[0], record.Baseline[0], record.Schedule.GetRebootTime() != "")
		default:
			out.next.Applied[0], err = restoreDNFReboot(snap.Files[0], record, true)
		}
		if err != nil {
			return out, err
		}
		if !equalScheduleFile(out.next.Applied[0], record.Baseline[0]) && out.next.Applied[0].Mode != 0 {
			out.words.KeptFiles = append(out.words.KeptFiles, "/"+names[0])
		}
	}
	if !equalScheduleFiles(snap.Files, out.next.Applied) {
		if err := r.checkUpdaterIdle(ctx, record.Timer); err != nil {
			return out, err
		}
	}
	out.words.RestoresTimerDefaults = legacyTimerDefaults(snap.Files[1]) && !legacyTimerDefaults(out.next.Applied[1])
	if err := r.reviewScheduleEffects(ctx, &out, slot, true); err != nil {
		return out, err
	}
	if !record.Schedule.GetKeepNativeReboot() && out.before.RebootAfter != record.BaselineReboot {
		out.words.UnmanagedReboot = out.before.RebootAfter.Value
	}
	return out, nil
}

func (r *Reader) reviewScheduleEffects(ctx context.Context, out *scheduleTransition, slot string, recovery bool) error {
	snap := out.before
	after := snap.Reboot
	if !equalScheduleFile(snap.Files[0], out.next.Applied[0]) {
		var err error
		if snap.Timer == aptScheduleTimer {
			// On an explicit edit, the desired values are also checked against
			// apt after the write and before the timer can run.
			if next := out.next.Schedule; next != nil && !next.GetKeepNativeReboot() {
				after = rebootSettings{Value: rebootOff, Mode: "false"}
				if next.GetRebootTime() != "" {
					after = rebootSettings{Value: next.GetRebootTime(), Mode: "true", Command: next.GetRebootTime()}
				} else if recovery {
					var projected rebootSettings
					projected, err = r.projectedAptReboot(ctx, out.next.Applied[0])
					after.Command = projected.Command
				}
			} else {
				after, err = r.projectedAptReboot(ctx, out.next.Applied[0])
			}
		} else {
			after, err = readDNFReboot(out.next.Applied[0].Body)
		}
		if err != nil {
			return err
		}
	}
	out.before.RebootAfter = after
	out.before.CalendarAfter = slot
	addScheduleDiff(out, "update_time", scheduleSlot(snap.Calendar), slot)
	addScheduleDiff(out, "reboot_time", snap.Reboot.Value, after.Value)
	if recovery {
		if snap.Timer != aptScheduleTimer {
			addScheduleDiff(out, "reboot_policy", snap.Reboot.Mode, after.Mode)
		}
		if snap.Reboot.Command != after.Command && (snap.Timer != aptScheduleTimer || snap.Reboot.Value == after.Value) {
			out.changes = append(out.changes, resource.Change{
				Path: "reboot_command", Op: resource.OpModified, From: rebootCommandLabel(snap.Reboot.Command), To: rebootCommandLabel(after.Command),
			})
		}
	}
	out.words.RebootMayWaitUntilNextDay = validScheduleTime(after.Value) && validScheduleTime(slot) && after.Value < slot
	r.scheduleCatchUp(out, slot)
	return nil
}

func scheduleSlot(calendar string) string {
	if slot := dailySlot(calendar); slot != "" {
		return slot
	}
	if calendar != "" {
		return calendar
	}
	return "unknown"
}

// Arbitrary native commands may contain private arguments. Only name the
// clock for the fixed command Dockwell generates.
func rebootCommandLabel(command string) string {
	if command == "" {
		return "off"
	}
	if slot, ok := strings.CutPrefix(command, "/usr/sbin/shutdown -r "); ok && validScheduleTime(slot) {
		return slot
	}
	if validScheduleTime(command) {
		return command
	}
	return "native"
}

func (r *Reader) scheduleCatchUp(out *scheduleTransition, slot string) {
	snap := out.before
	if snap.Active != "active" || equalScheduleFiles(snap.Files, out.next.Applied) ||
		snap.Persistent != "yes" && !out.words.RestoresTimerDefaults {
		return
	}
	location, err := time.LoadLocation(snap.Clock)
	if err != nil {
		return
	}
	now := r.now().In(location)
	fields := strings.Fields(snap.LastTrigger)
	if len(fields) < 3 {
		return
	}
	lastTrigger, err := time.ParseInLocation("2006-01-02 15:04:05", fields[1]+" "+fields[2], location)
	if err != nil {
		return
	}
	at, err := time.Parse("15:04", slot)
	if err != nil {
		return
	}
	lastSlot := time.Date(now.Year(), now.Month(), now.Day(), at.Hour(), at.Minute(), 0, 0, location)
	if lastSlot.After(now) {
		lastSlot = lastSlot.AddDate(0, 0, -1)
	}
	out.before.CatchUp = lastTrigger.Before(lastSlot)
	out.words.TimerCatchesUp = out.before.CatchUp
	out.words.CatchUpMayReboot = out.before.CatchUp && snap.RebootAfter.Value != rebootOff
}

func addScheduleDiff(out *scheduleTransition, path, from, to string) {
	if from != to {
		out.changes = append(out.changes, resource.Change{Path: path, Op: resource.OpModified, From: from, To: to})
	}
}

func distributionSlot(value string) string {
	if slot := dailySlot(value); slot != "" {
		return slot
	}
	if value == rebootOff || value == rebootNative || validScheduleTime(value) {
		return value
	}
	return "distribution"
}

func scheduleDriftFiles(record scheduleRecord, snap scheduleSnapshot) []string {
	names, _ := scheduleFiles(record.Timer)
	var files []string
	for i, current := range snap.Files {
		if i < len(record.Applied) && i < len(names) && !equalScheduleFile(current, record.Applied[i]) {
			files = append(files, "/"+names[i])
		}
	}
	for _, path := range strings.Fields(snap.Paths) {
		if path != "/"+timerPath(record.Timer) {
			files = append(files, path)
		}
	}
	return files
}

func outsideAptReboot(record scheduleRecord, snap scheduleSnapshot) bool {
	if snap.Timer != aptScheduleTimer || record.Schedule.GetKeepNativeReboot() || len(snap.Files) != 2 ||
		len(record.Applied) != 2 || !equalScheduleFile(snap.Files[0], record.Applied[0]) {
		return false
	}
	expected := record.Schedule.GetRebootTime()
	if expected == "" {
		expected = rebootOff
	}
	return expected != snap.Reboot.Value
}
