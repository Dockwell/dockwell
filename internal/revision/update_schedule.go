// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"strconv"
	"strings"
	"time"
)

func scheduleNotes(row ResourcePlan) []Note {
	schedule := row.UpdateSchedule
	if schedule == nil {
		return nil
	}
	var notes []Note
	if schedule.GetTimerCatchesUp() {
		message := "Updates can run soon after applying because a scheduled run was missed."
		if delay := schedule.GetTimerDelay(); delay != "" {
			message = "Updates can run within " + delay + " of applying because a scheduled run was missed."
		}
		if schedule.GetCatchUpMayReboot() {
			message += " The server may reboot afterward."
		}
		notes = append(notes, Note{
			Ref: row.Ref, Reason: "automatic_update_catch_up", Message: message,
			Names: []string{schedule.GetTimerDelay(), strconv.FormatBool(schedule.GetCatchUpMayReboot())},
		})
	}
	if slot := schedule.GetUnmanagedUpdateTime(); slot != "" {
		notes = append(notes, Note{
			Ref: row.Ref, Reason: "automatic_update_unmanaged_time", Names: []string{slot, schedule.GetServerTimeZone()},
			Message: "The current update time stays in effect without Dockwell management: " + slot,
		})
	}
	if setting := schedule.GetUnmanagedReboot(); setting != "" {
		notes = append(notes, Note{
			Ref: row.Ref, Reason: "automatic_update_unmanaged_reboot", Names: []string{setting, schedule.GetServerTimeZone()},
			Message: "The resulting reboot setting stays in effect without Dockwell management: " + setting,
		})
	}
	if schedule.GetRestoresTimerDefaults() {
		notes = append(notes, Note{Ref: row.Ref, Reason: "automatic_update_timer_defaults", Message: "Restores the distribution’s catch-up and delay settings."})
	}
	if schedule.GetRebootMayWaitUntilNextDay() && len(row.Changes) != 0 {
		notes = append(notes, Note{Ref: row.Ref, Reason: "automatic_update_reboot_next_day", Message: "Reboot may wait until the next day."})
	}
	if files := schedule.GetDriftedFiles(); len(files) > 0 {
		notes = append(notes, Note{
			Ref: row.Ref, Reason: "automatic_update_drift", Names: files,
			Message: "Changed outside Dockwell: " + strings.Join(files, ", "),
		})
	}
	if files := schedule.GetKeptFiles(); len(files) > 0 {
		notes = append(notes, Note{
			Ref: row.Ref, Reason: "automatic_update_kept_files", Names: files,
			Message: "Keeps settings edited outside Dockwell: " + strings.Join(files, ", "),
		})
	}
	for _, change := range row.Changes {
		if change.Path == "update_time" && schedule.GetTimerDelay() != "" {
			notes = append(notes, Note{
				Ref: row.Ref, Reason: "automatic_update_delay", Names: []string{schedule.GetTimerDelay()},
				Message: "The timer keeps its delay of up to " + schedule.GetTimerDelay() + ".",
			})
		}
		if change.Path != "reboot_time" {
			continue
		}
		if change.To == "off" {
			notes = append(notes, Note{
				Ref: row.Ref, Reason: "automatic_update_reboot_off",
				Message: "Turns off automatic reboots after package updates.",
			})
		} else if _, err := time.Parse("15:04", change.To); err == nil {
			notes = append(notes, Note{
				Ref: row.Ref, Reason: "automatic_update_reboot", Names: []string{change.To, schedule.GetServerTimeZone()},
				Message: "When updates need a reboot, the server goes offline at " + change.To + " on the server (" + schedule.GetServerTimeZone() + ").",
			})
		}
	}
	return notes
}
