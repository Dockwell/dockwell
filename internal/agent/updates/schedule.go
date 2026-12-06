// SPDX-License-Identifier: AGPL-3.0-only

package updates

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/resource"
)

// ScheduleKind is the server's automatic package update schedule.
const ScheduleKind resource.Kind = "updates.schedule"

// ScheduleDriver manages the local package updater's timer and reboot time.
// The control plane registers it without a Reader.
type ScheduleDriver struct{ Reader *Reader }

// Kind identifies the server-scoped update schedule.
func (*ScheduleDriver) Kind() resource.Kind { return ScheduleKind }

// Level places the schedule on one server.
func (*ScheduleDriver) Level() resource.Level { return resource.LevelServer }

// New returns an empty schedule specification.
func (*ScheduleDriver) New() proto.Message { return &spec.AutomaticUpdateSchedule{} }

// CheckName limits a server to one automatic update schedule.
func (*ScheduleDriver) CheckName(name string) error {
	if name != "default" {
		return errors.New("a server has one automatic update schedule, named default")
	}
	return nil
}

func validScheduleTime(value string) bool {
	t, err := time.Parse("15:04", value)
	return err == nil && t.Format("15:04") == value
}

// Validate accepts only fixed local clock times.
func (*ScheduleDriver) Validate(value proto.Message) error {
	s := value.(*spec.AutomaticUpdateSchedule)
	if !validScheduleTime(s.GetUpdateTime()) || s.GetRebootTime() != "" && (!validScheduleTime(s.GetRebootTime()) || s.GetKeepNativeReboot()) {
		return errors.New("choose server times in HH:MM format for updates and automatic reboot")
	}
	return nil
}

// Observe reports the locally kept schedule after checking its files and timer.
func (d *ScheduleDriver) Observe(ctx context.Context, _ resource.Ref) (proto.Message, error) {
	if d.Reader == nil {
		return nil, errors.New("the server's agent must read its update time")
	}
	r := d.Reader
	r.scheduleMu.Lock()
	defer r.scheduleMu.Unlock()
	record, err := r.recoverSchedule(ctx)
	if err != nil || record.Schedule == nil {
		return nil, err
	}
	snap, err := r.inspectSchedule(ctx, record.Timer)
	if err != nil {
		return nil, err
	}
	if reason := r.driftReason(ctx, record, snap); reason != nil {
		return nil, reason
	}
	return record.Schedule, nil
}

// Plan requires the live settings read by Transition.
func (*ScheduleDriver) Plan(_, _ proto.Message, _ []resource.Change) (resource.Decision, error) {
	return resource.Decision{}, errors.New("the server's agent must review its update time")
}

// Transition reviews the effective schedule, including settings outside Dockwell.
func (d *ScheduleDriver) Transition(ctx context.Context, ref resource.Ref, desired proto.Message) (resource.Step, error) {
	if d.Reader == nil {
		return resource.Step{}, errors.New("the server's agent must review its update time")
	}
	r := d.Reader
	r.scheduleMu.Lock()
	defer r.scheduleMu.Unlock()
	next, _ := desired.(*spec.AutomaticUpdateSchedule)
	change, err := r.reviewTransition(ctx, next)
	if err != nil {
		return resource.Step{}, err
	}
	step := resource.Step{Ref: ref}
	if change.action != resource.ActionNone {
		step.Decision = resource.Decision{Action: change.action, UpdateScheduleEvidence: r.scheduleEvidence(change.before), UpdateSchedule: change.words}
		step.Changes = change.changes
	}
	return step, nil
}

// Apply activates the reviewed settings or restores the native baseline.
func (d *ScheduleDriver) Apply(ctx context.Context, step resource.Step, value proto.Message) error {
	if d.Reader == nil {
		return errors.New("the server's agent must apply its update time")
	}
	r := d.Reader
	r.scheduleMu.Lock()
	defer r.scheduleMu.Unlock()
	next, _ := value.(*spec.AutomaticUpdateSchedule)
	change, err := r.reviewTransition(ctx, next)
	if err != nil {
		// A retried create can now have the reviewed settings already in place.
		return err
	}
	if change.action == resource.ActionNone {
		return nil
	}
	if step.UpdateScheduleEvidence == "" || !hmac.Equal([]byte(step.UpdateScheduleEvidence), []byte(r.scheduleEvidence(change.before))) {
		return errors.New("the server's automatic update settings changed. Review the time again")
	}
	// Once the journal is in place, cancellation cannot interrupt restoration.
	return r.writeSchedule(context.WithoutCancel(ctx), change.before, change.next)
}

// Verify reads back the locally kept schedule and compares it with the revision.
func (d *ScheduleDriver) Verify(ctx context.Context, ref resource.Ref, desired proto.Message) error {
	actual, err := d.Observe(ctx, ref)
	if err != nil {
		return err
	}
	if !proto.Equal(actual, desired) {
		return errors.New("the server did not keep the reviewed automatic update schedule")
	}
	return nil
}

// RecoverSchedule restores the timer and settings interrupted by an agent exit.
func (r *Reader) RecoverSchedule(ctx context.Context) error {
	r.scheduleMu.Lock()
	defer r.scheduleMu.Unlock()
	_, err := r.recoverSchedule(ctx)
	return err
}

func (r *Reader) showSchedule(ctx context.Context, automatic *v1.AutomaticUpdates) {
	if automatic.GetTool() == "" || r.stateDir == "" {
		return
	}
	r.scheduleMu.Lock()
	defer r.scheduleMu.Unlock()
	record, err := r.recoverSchedule(ctx)
	if err != nil {
		setScheduleReason(automatic, err)
		return
	}
	timer, activeErr := r.activeScheduleTimer(ctx)
	if record.Schedule != nil {
		automatic.ScheduleManaged = true
		automatic.SavedUpdateTime = record.Schedule.GetUpdateTime()
		automatic.SavedRebootTime = record.Schedule.GetRebootTime()
		automatic.SavedNativeReboot = record.Schedule.GetKeepNativeReboot()
		automatic.SavedRebootEnabled = automatic.SavedRebootTime != "" ||
			automatic.SavedNativeReboot && record.BaselineReboot.Value != "" && record.BaselineReboot.Value != rebootOff
		if timer == "" {
			timer = record.Timer
		}
	}
	if timer == "" {
		var offset int
		automatic.ServerTimeZone, offset = r.serverClock(ctx)
		automatic.ServerUtcOffsetSeconds = int32(offset) //nolint:gosec // time zone offset is at most a day
		setScheduleReason(automatic, activeErr)
		return
	}
	snap, err := r.inspectSchedule(ctx, timer)
	automatic.ScheduleReasonTimer = timer
	if snap.Active == "inactive" || snap.Active == "failed" {
		automatic.On = false
	}
	automatic.ServerTimeZone, automatic.ServerUtcOffsetSeconds = snap.Clock, int32(snap.Offset) //nolint:gosec // time zone offset is at most a day
	automatic.UpdateTime, automatic.TimerDelay = dailySlot(snap.Calendar), snap.Delay
	if automatic.UpdateTime == "" {
		automatic.TimerCalendar = snap.Calendar
	}
	automatic.RebootSettingsUnknown = snap.Reboot.Value == "" || snap.Reboot.Value == rebootUnknown
	automatic.RebootEnabled = !automatic.RebootSettingsUnknown && snap.Reboot.Value != rebootOff
	if validScheduleTime(snap.Reboot.Value) {
		automatic.RebootTime = snap.Reboot.Value
	}
	if record.Schedule != nil {
		reason := activeErr
		if reason == nil && err == nil {
			reason = r.driftReason(ctx, record, snap)
		}
		if reason != nil || err != nil {
			automatic.ScheduleDrifted = true
			repairErr := snap.customTimer(record)
			if repairErr == nil && err == nil {
				_, repairErr = r.scheduleFilesAfterEdit(snap, record, record.Schedule)
			}
			automatic.ScheduleRepairable = activeErr == nil && timer == record.Timer && err == nil && repairErr == nil && !outsideAptReboot(record, snap)
			switch {
			case err != nil:
				setScheduleReason(automatic, err)
			case outsideAptReboot(record, snap):
				setScheduleReason(automatic, scheduleRefusal{code: "apt_reboot_override", message: "an apt setting overrides Dockwell’s reboot settings. Remove it before putting the time back"})
			case repairErr != nil:
				setScheduleReason(automatic, repairErr)
			default:
				setScheduleReason(automatic, reason)
			}
			return
		}
	}
	if err == nil {
		err = r.checkScheduleEdit(ctx, record, snap)
	}
	if err != nil {
		setScheduleReason(automatic, err)
		return
	}
	automatic.ScheduleEditable = true
}

func (r *Reader) scheduleEvidence(s scheduleSnapshot) string {
	r.scheduleKeyOnce.Do(func() { _, _ = rand.Read(r.scheduleKey[:]) })
	mac := hmac.New(sha256.New, r.scheduleKey[:])
	_ = json.NewEncoder(mac).Encode(s)
	return hex.EncodeToString(mac.Sum(nil))
}

func (r *Reader) scheduleCommand(ctx context.Context, args ...string) (string, error) {
	const what = "Configuring the automatic update timer"
	res, err := r.run(ctx, what, systemctl, 10*time.Second, args...)
	if err != nil {
		return "", err
	}
	if res.code != 0 {
		return "", fail(what, res)
	}
	return strings.TrimSpace(string(res.out)), nil
}

func (r *Reader) scheduleProperty(ctx context.Context, unit, property string) (string, error) {
	return r.scheduleCommand(ctx, "show", "--property="+property, "--value", "--", unit)
}
