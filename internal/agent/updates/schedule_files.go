// SPDX-License-Identifier: AGPL-3.0-only

package updates

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
)

const (
	aptScheduleTimer = "apt-daily-upgrade.timer"
	dnfScheduleTimer = "dnf-automatic.timer"
	dnfInstallTimer  = "dnf-automatic-install.timer"
	timerDropIn      = "90-dockwell-schedule.conf"
	scheduleState    = "update-schedule.json"
	schedulePending  = "update-schedule-pending.json"
	scheduleMaxFile  = 256 << 10
)

type scheduleFile struct {
	Mode os.FileMode
	Body []byte
}

type scheduleSnapshot struct {
	ActiveTimer   string
	Timer         string
	Files         []scheduleFile
	Paths         string
	Calendar      string
	Clock         string
	Offset        int
	Delay         string
	Active        string
	Monotonic     string
	Persistent    string
	LastTrigger   string
	CatchUp       bool
	CalendarAfter string
	RebootAfter   rebootSettings
	Reboot        rebootSettings
}

type scheduleRecord struct {
	ID               string
	Timer            string
	Schedule         *spec.AutomaticUpdateSchedule
	Baseline         []scheduleFile
	Applied          []scheduleFile
	BaselineCalendar string
	BaselineReboot   rebootSettings
}

type scheduleJournal struct {
	ID          string
	Timer       string
	Before      []scheduleFile
	After       []scheduleFile
	WasInactive bool
}

func equalScheduleFile(a, b scheduleFile) bool {
	return a.Mode == b.Mode && bytes.Equal(a.Body, b.Body)
}

func equalScheduleFiles(a, b []scheduleFile) bool { return slices.EqualFunc(a, b, equalScheduleFile) }

func timerPath(timer string) string {
	return filepath.Join("etc", "systemd", "system", timer+".d", timerDropIn)
}

func scheduleFiles(timer string) ([]string, error) {
	switch timer {
	case aptScheduleTimer:
		return []string{"etc/apt/apt.conf.d/99dockwell-automatic-reboot", timerPath(timer)}, nil
	case dnfScheduleTimer, dnfInstallTimer:
		return []string{"etc/dnf/automatic.conf", timerPath(timer)}, nil
	default:
		return nil, errors.New("the automatic update timer is unsupported")
	}
}

func (r *Reader) readScheduleFiles(timer string) ([]scheduleFile, error) {
	names, err := scheduleFiles(timer)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(r.root)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	files := make([]scheduleFile, len(names))
	for i, path := range names {
		mode, err := root.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !mode.Mode().IsRegular() || mode.Size() > scheduleMaxFile || mode.Mode().Perm()&0o022 != 0 || mode.Mode().Perm() == 0 {
			return nil, fmt.Errorf("%s is not a safely writable settings file. Use a regular file writable only by its owner", path)
		}
		file, err := root.Open(path)
		if err != nil {
			return nil, err
		}
		body, err := io.ReadAll(io.LimitReader(file, scheduleMaxFile+1))
		if err := errors.Join(err, file.Close()); err != nil {
			return nil, err
		}
		if len(body) > scheduleMaxFile {
			return nil, fmt.Errorf("%s is too large to review", path)
		}
		files[i] = scheduleFile{Body: body, Mode: mode.Mode().Perm()}
	}
	return files, nil
}

func (r *Reader) activeScheduleTimer(ctx context.Context) (string, error) {
	if r.unavailable != "" || r.stateDir == "" || !(Systemd{Reader: r}).Has() {
		return "", errors.New("this server has no supported systemd timer. Dockwell cannot change its update time")
	}
	m, _ := r.manager()
	var timers []string
	switch m.(type) {
	case apt:
		timers = []string{aptScheduleTimer}
	case dnf:
		// The schedule editor manages dnf 4's timers and configuration.
		if r.dnfVersion() == dnf5 {
			return "", errors.New("this package manager has no supported automatic update timer")
		}
		timers = []string{dnfInstallTimer, dnfScheduleTimer}
	default:
		return "", errors.New("this package manager has no supported automatic update timer")
	}
	if !m.automatic(r).GetOn() {
		return "", errors.New("automatic updates are off. Enable the package updater to change its time")
	}
	var active string
	for _, timer := range timers {
		state, err := r.scheduleProperty(ctx, timer, "ActiveState")
		if err != nil {
			return "", err
		}
		if state != "active" {
			continue
		}
		if active != "" {
			return "", errors.New("two automatic update timers are active. Keep one enabled before editing its time")
		}
		active = timer
	}
	if active == "" {
		return "", errors.New("the package update timer is inactive. Start it to edit its time")
	}
	return active, nil
}

func (r *Reader) renderSchedule(timer string, baseline []scheduleFile, next *spec.AutomaticUpdateSchedule) ([]scheduleFile, error) {
	if len(baseline) != 2 {
		return nil, errors.New("the automatic update schedule backup is incomplete")
	}
	if next == nil {
		return baseline, nil
	}
	reboot := next.GetRebootTime()
	files := slices.Clone(baseline)
	files[1] = scheduleFile{Mode: 0o644, Body: fmt.Appendf(nil, "# Managed by Dockwell\n[Timer]\nOnCalendar=\nOnCalendar=*-*-* %s:00\n", next.GetUpdateTime())}
	if next.GetKeepNativeReboot() {
		return files, nil
	}
	if timer == aptScheduleTimer {
		var settings strings.Builder
		fmt.Fprintf(&settings, "// Managed by Dockwell\nUnattended-Upgrade::Automatic-Reboot %q;\n", strconv.FormatBool(reboot != ""))
		if reboot != "" {
			fmt.Fprintf(&settings, "Unattended-Upgrade::Automatic-Reboot-Time %q;\n", reboot)
		}
		files[0] = scheduleFile{Mode: 0o644, Body: []byte(settings.String())}
		return files, nil
	}
	body, err := renderDNFSchedule(baseline[0].Body, reboot)
	files[0].Body = body
	return files, err
}

// renderDNFSchedule edits only the native keys in [commands]. Current versions
// ship both reboot keys. Refuse older or custom configurations that do not
// identify that interface, and any ambiguous repeated or multiline setting.
func renderDNFSchedule(body []byte, reboot string) ([]byte, error) {
	lines, keys, err := dnfKeys(body)
	if err != nil {
		return nil, err
	}
	for _, key := range []string{"reboot", "reboot_command"} {
		if _, found := keys[key]; !found {
			return nil, scheduleRefusal{code: "dnf_reboot_unsupported", message: "this dnf-automatic configuration lacks native reboot settings. Use a supported DNF 4 version to edit the time"}
		}
	}
	set := func(key, value string) {
		index := keys[key]
		left, _, _ := strings.Cut(lines[index], "=")
		lines[index] = left + "= " + value
	}
	if reboot == "" {
		set("reboot", "never")
	} else {
		set("reboot", "when-needed")
		set("reboot_command", "/usr/sbin/shutdown -r "+reboot)
	}
	return []byte(strings.Join(lines, "\n")), nil
}

func dnfKeys(body []byte) ([]string, map[string]int, error) {
	lines := strings.Split(string(body), "\n")
	inCommands, commandsFound, lastEdited := false, false, false
	keys := map[string]int{}
	for i, line := range lines {
		value := strings.TrimSpace(line)
		if value == "" || strings.HasPrefix(value, "#") || strings.HasPrefix(value, ";") {
			continue
		}
		if strings.HasPrefix(value, "[") {
			inCommands, lastEdited = value == "[commands]", false
			if inCommands && commandsFound {
				return nil, nil, errors.New("dnf-automatic has more than one commands section. Combine them before changing the update time")
			}
			commandsFound = commandsFound || inCommands
			continue
		}
		if !inCommands {
			continue
		}
		if lastEdited && len(line) > len(strings.TrimLeft(line, " \t")) {
			return nil, nil, errors.New("dnf-automatic has a multiline reboot setting. Use a single line before changing the update time")
		}
		key, _, ok := strings.Cut(value, "=")
		key = strings.ToLower(strings.TrimSpace(key))
		lastEdited = ok && (key == "reboot" || key == "reboot_command")
		if !lastEdited {
			continue
		}
		if _, found := keys[key]; found {
			return nil, nil, fmt.Errorf("dnf-automatic sets %s more than once. Keep one setting before changing the update time", key)
		}
		keys[key] = i
	}
	return lines, keys, nil
}

func (r *Reader) writeSchedule(ctx context.Context, before scheduleSnapshot, next scheduleRecord) error {
	root, err := os.OpenRoot(r.stateDir)
	if err != nil {
		return err
	}
	defer root.Close()
	var id [16]byte
	_, _ = rand.Read(id[:])
	next.ID = hex.EncodeToString(id[:])
	journal := scheduleJournal{ID: next.ID, Timer: before.Timer, Before: before.Files, After: next.Applied, WasInactive: before.Active != "active"}
	if err := writeScheduleJSON(root, schedulePending, journal); err != nil {
		return err
	}
	if err := r.activateSchedule(ctx, journal, before, next); err != nil {
		_, restore := r.recoverSchedule(ctx)
		return errors.Join(err, restore)
	}
	if next.Schedule == nil {
		// Keep the commit marker for crash recovery without retaining the native settings.
		next = scheduleRecord{ID: next.ID}
	}
	if err := writeScheduleJSON(root, scheduleState, next); err != nil {
		// Recovery checks whether the record reached disk before deciding to undo.
		_, restore := r.recoverSchedule(ctx)
		return errors.Join(err, restore)
	}
	return root.Remove(schedulePending)
}

func (r *Reader) activateSchedule(ctx context.Context, journal scheduleJournal, before scheduleSnapshot, next scheduleRecord) error {
	if equalScheduleFiles(journal.Before, journal.After) {
		return nil
	}
	if !journal.WasInactive {
		if _, err := r.scheduleCommand(ctx, "stop", "--", journal.Timer); err != nil {
			return err
		}
	}
	if err := r.checkUpdaterIdle(ctx, journal.Timer); err != nil {
		return err
	}
	if err := r.replaceScheduleFiles(journal.Timer, journal.Before, journal.After); err != nil {
		return err
	}
	if _, err := r.scheduleCommand(ctx, "daemon-reload"); err != nil {
		return err
	}
	if next.Schedule != nil {
		if journal.Timer == aptScheduleTimer && !next.Schedule.GetKeepNativeReboot() {
			if err := r.verifyAptReboot(ctx, next.Schedule.GetRebootTime()); err != nil {
				return err
			}
		}
		calendar, err := r.scheduleProperty(ctx, journal.Timer, "TimersCalendar")
		if err != nil {
			return err
		}
		expected := "OnCalendar=*-*-* " + next.Schedule.GetUpdateTime() + ":00"
		if strings.Count(calendar, "OnCalendar=") != 1 || !strings.Contains(calendar+" ", expected+" ") {
			return errors.New("systemd did not load the reviewed automatic update time")
		}
	}
	if next.Schedule == nil && validScheduleTime(before.CalendarAfter) {
		calendar, err := r.scheduleProperty(ctx, journal.Timer, "TimersCalendar")
		if err != nil {
			return err
		}
		if dailySlot(calendarRules(calendar)) != before.CalendarAfter {
			return errors.New("the distribution's update time changed. Restore the reviewed timer defaults before removing the override")
		}
	}
	if journal.Timer == aptScheduleTimer && (next.Schedule == nil || next.Schedule.GetKeepNativeReboot()) && !equalScheduleFile(journal.Before[0], journal.After[0]) {
		reboot, err := r.readAptReboot(ctx)
		if err != nil {
			return err
		}
		if reboot != before.RebootAfter {
			return errors.New("the effective apt reboot settings changed. Review the schedule again")
		}
	}
	if journal.WasInactive {
		return nil
	}
	return r.startScheduleTimer(ctx, "start", journal.Timer)
}

func (r *Reader) checkUpdaterIdle(ctx context.Context, timer string) error {
	service := strings.TrimSuffix(timer, ".timer") + ".service"
	status, err := r.scheduleProperty(ctx, service, "ActiveState")
	if err != nil {
		return err
	}
	if status != "inactive" && status != "failed" {
		return scheduleRefusal{code: "updater_running", message: "automatic updates are running. Review the time again once they finish"}
	}
	return nil
}

func (r *Reader) verifyAptReboot(ctx context.Context, reboot string) error {
	const what = "Reading the effective unattended-upgrades reboot settings"
	res, err := r.run(ctx, what, "/usr/bin/apt-config", 10*time.Second, "shell",
		"REBOOT", "Unattended-Upgrade::Automatic-Reboot",
		"REBOOT_TIME", "Unattended-Upgrade::Automatic-Reboot-Time")
	if err != nil {
		return err
	}
	if res.code != 0 {
		return fail(what, res)
	}
	lines := strings.Split(strings.TrimSpace(string(res.out)), "\n")
	if !slices.Contains(lines, fmt.Sprintf("REBOOT='%t'", reboot != "")) ||
		reboot != "" && !slices.Contains(lines, fmt.Sprintf("REBOOT_TIME='%s'", reboot)) {
		return errors.New("another apt setting overrides the reviewed automatic reboot settings")
	}
	return nil
}

func (r *Reader) reloadSchedule(ctx context.Context, timer string, wasInactive bool) error {
	if _, err := r.scheduleCommand(ctx, "daemon-reload"); err != nil {
		return err
	}
	if wasInactive {
		return nil
	}
	return r.startScheduleTimer(ctx, "restart", timer)
}

func (r *Reader) startScheduleTimer(ctx context.Context, action, timer string) error {
	if _, err := r.scheduleCommand(ctx, action, "--", timer); err != nil {
		return err
	}
	state, err := r.scheduleProperty(ctx, timer, "ActiveState")
	if err != nil {
		return err
	}
	if state != "active" {
		return errors.New("systemd did not activate the automatic update timer")
	}
	return nil
}

func (r *Reader) recoverSchedule(ctx context.Context) (scheduleRecord, error) {
	var record scheduleRecord
	if r.stateDir == "" || r.unavailable != "" {
		return record, nil
	}
	root, err := os.OpenRoot(r.stateDir)
	if err != nil {
		return record, err
	}
	defer root.Close()
	if err := readScheduleJSON(root, scheduleState, &record); err != nil {
		return record, err
	}
	var pending scheduleJournal
	if err := readScheduleJSON(root, schedulePending, &pending); err != nil || pending.ID == "" {
		return record, err
	}
	if pending.ID != record.ID {
		if err := r.replaceScheduleFiles(pending.Timer, pending.After, pending.Before); err != nil {
			return record, fmt.Errorf("can't restore the previous automatic update settings: %w", err)
		}
		if err := r.reloadSchedule(ctx, pending.Timer, pending.WasInactive); err != nil {
			return record, fmt.Errorf("can't restart the previous automatic update timer: %w", err)
		}
	}
	return record, root.Remove(schedulePending)
}

func (r *Reader) replaceScheduleFiles(timer string, from, to []scheduleFile) error {
	names, err := scheduleFiles(timer)
	if err != nil {
		return err
	}
	current, err := r.readScheduleFiles(timer)
	if err != nil {
		return err
	}
	if len(from) != len(names) || len(to) != len(names) {
		return errors.New("the automatic update schedule journal is incomplete")
	}
	root, err := os.OpenRoot(r.root)
	if err != nil {
		return err
	}
	defer root.Close()
	for i, file := range current {
		if !equalScheduleFile(file, from[i]) && !equalScheduleFile(file, to[i]) {
			return fmt.Errorf("%s changed outside Dockwell", names[i])
		}
	}
	for i, path := range names {
		if equalScheduleFile(current[i], to[i]) {
			continue
		}
		if to[i].Mode == 0 {
			err = root.Remove(path)
		} else {
			err = putScheduleFile(root, path, to[i])
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func readScheduleJSON(root *os.Root, path string, into any) error {
	body, err := root.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(body, into)
}

func writeScheduleJSON(root *os.Root, path string, value any) error {
	body, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return putScheduleFile(root, path, scheduleFile{Body: body, Mode: 0o600})
}

func putScheduleFile(root *os.Root, path string, contents scheduleFile) error {
	dir := filepath.Dir(path)
	if err := root.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	var nonce [8]byte
	_, _ = rand.Read(nonce[:])
	tmp := filepath.Join(dir, ".dockwell-schedule-"+hex.EncodeToString(nonce[:]))
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, contents.Mode)
	if err != nil {
		return err
	}
	defer func() { _ = root.Remove(tmp) }()
	if err := f.Chmod(contents.Mode); err != nil {
		return errors.Join(err, f.Close())
	}
	_, err = f.Write(contents.Body)
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := root.Rename(tmp, path); err != nil {
		return err
	}
	parent, err := root.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(parent.Sync(), parent.Close())
}
