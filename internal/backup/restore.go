// SPDX-License-Identifier: AGPL-3.0-only

package backup

import (
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/bits"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	engines "github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/volume"
)

// beforePrefix starts the name of what a restore replaced.
const beforePrefix = "before-"

// How far a restore got, kept beside its copy of what was there, so a restore
// that was cut short goes on from there, and never copies over that copy.
const (
	stageCopied    = "copied"    // what was there is safe
	stageReplacing = "replacing" // what's in the volume is neither what was there nor the backup
	stageReplaced  = "replaced"  // the volume holds what the backup does
	stageFinished  = "finished"  // what stopped started again
	stageUndone    = "undone"    // it failed, and what was there went back
)

// stages orders them, for a restore on its way. It isn't on its way once it's undone.
var stages = []string{"", stageCopied, stageReplacing, stageReplaced, stageFinished}

func reached(have, want string) bool {
	return slices.Index(stages, have) >= slices.Index(stages, want)
}

// state is what's kept of a restore: what it copied, and how far it got.
type state struct {
	Manifest
	Change string `json:"change"`
	Stage  string `json:"stage"`
	// Ended is when it finished or undid itself: an undo can come for 7 days after
	// that, however long it took.
	Ended time.Time `json:"ended,omitzero"`
	// One is who a restore of one database alone keeps out of it, and how to let them
	// back in, kept from before the first thing it changes (ADR 0084).
	One *engines.Lockout `json:"one,omitempty"`
}

func readState(path string) (*state, error) {
	b, err := os.ReadFile(path) //nolint:gosec // under the agent's own directory
	if err != nil {
		return nil, err
	}
	var s state
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("can't read %s: %w", filepath.Base(path), err)
	}
	return &s, nil
}

func (r *Runner) statePath(ref resource.Ref, change string) string {
	return filepath.Join(r.dir(ref), beforePrefix+change+".json")
}

func (r *Runner) saveState(ref resource.Ref, s *state, stage string) error {
	s.Stage = stage
	if stage == stageFinished || stage == stageUndone {
		s.Ended = r.now().UTC()
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(r.statePath(ref, s.Change), b)
}

// stageOf says how far a change's restore got.
func (r *Runner) stageOf(ref resource.Ref, change string) (*state, error) {
	s, err := readState(r.statePath(ref, change))
	if errors.Is(err, os.ErrNotExist) {
		return &state{Change: change}, nil
	}
	return s, err
}

// source finds what a restore brings back, and says so if it's gone.
func (r *Runner) source(ref resource.Ref, src resource.RestoreSource) (*Manifest, string, error) {
	dir := r.dir(ref)
	if src.Undoes != "" {
		s, err := readState(r.statePath(ref, src.Undoes))
		if errors.Is(err, os.ErrNotExist) {
			return nil, "", errors.New("this server no longer has what that restore replaced, as it keeps that for 7 days. Restore a backup instead")
		}
		if err != nil {
			return nil, "", err
		}
		if s.Stage == stageUndone {
			return nil, "", errors.New("that restore failed and put back what was there itself, so there's nothing to undo")
		}
		if !reached(s.Stage, stageCopied) {
			return nil, "", errors.New("that restore never finished copying what it replaced, so there's nothing to put back. Restore a backup instead")
		}
		return &s.Manifest, filepath.Join(dir, beforePrefix+src.Undoes+"."+cmp.Or(s.Format, formatArchive)), nil
	}
	m, err := readManifest(filepath.Join(dir, src.Backup+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, "", fmt.Errorf("this server no longer has the backup %s. It may have been removed by hand. Choose another", src.Backup)
	}
	if err != nil {
		return nil, "", err
	}
	file := filepath.Join(dir, m.ID+"."+m.Format)
	if fi, err := os.Stat(file); err != nil || fi.Size() != m.Size {
		return nil, "", fmt.Errorf("the file of the backup %s is missing or a different size from when it was taken. Choose another", src.Backup)
	}
	return m, file, nil
}

// kindNamed finds a known database by the name a manifest has.
func kindNamed(name string) *databaseKind {
	for _, k := range databaseKinds {
		if k.name == name {
			return k
		}
	}
	return nil
}

// stopsFor says what a restore stops, and the database it loads a dump into.
// A dump needs the database running to load, and a client mid-write breaks a
// load, so it takes in the rest of the app on this server.
func (r *Runner) stopsFor(ctx context.Context, t volume.Target, u *users, m *Manifest) ([]*user, *database, error) {
	stops := u.running()
	if !isDump(m.Format) {
		return stops, nil, nil
	}
	db := u.database()
	if db == nil || db.kind.name != m.Database {
		return nil, nil, fmt.Errorf("this backup is a dump of %s, which loads into a running %s, and nothing on this server runs one with %s as its data. "+
			"Deploy the service that uses it, then plan this again", m.Database, m.Database, t.Key)
	}
	if db.paused || r.hasSavedPause(db.id) {
		return nil, nil, fmt.Errorf("%s is paused. Unpause it before restoring its database", db.name)
	}
	others, err := r.Client.ListContainers(ctx, map[string][]string{"label": {docker.LabelProject + "=" + t.Project}})
	if err != nil {
		return nil, nil, err
	}
	for i := range others {
		c := &others[i]
		if c.State != "running" || slices.ContainsFunc(stops, func(s *user) bool { return s.id == c.ID }) {
			continue
		}
		full, err := r.Client.InspectContainer(ctx, c.ID)
		if docker.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		stops = append(stops, userOf(full))
	}
	return stops, db, nil
}

// refuseMember refuses loading a dump into a member of a MongoDB replica set, before
// anything stops: the new server a load starts doesn't know its set, whose
// configuration a dump leaves out, so it takes no writes and the load fails (#373).
// Its command line says, or the server does when the set is in its configuration
// file. One that can't say is left to mongoReady, which stops before the load.
func (r *Runner) refuseMember(ctx context.Context, db *database) error {
	if db == nil || !db.kind.replays {
		return nil
	}
	set := db.set
	if set == "" && db.running {
		out := &tail{}
		if code, err := r.Client.Exec(ctx, db.id, db.tool(mongoSet), docker.Streams{Stdout: out}); err == nil && code == 0 {
			set = strings.TrimSpace(out.String())
		}
	}
	if set == "" {
		return nil
	}
	return fmt.Errorf("%s is a member of the replica set %s, and Dockwell can't restore a member in place yet: a dump leaves out the set's configuration, so the new server it starts takes no writes, and nothing changed. "+
		"To restore it, take --replSet out of its command and apply that, restore this, then put --replSet back and initiate the set again. Restoring a set in place is issue #373", db.name, set)
}

// estimate is about how long a restore takes what it stops out of service: time
// to stop and start, then copying what's there and bringing the backup back, at a
// speed a small server keeps. A dump loads slower than files unpack.
func estimate(m *Manifest) time.Duration {
	speed := int64(20 << 20)
	if isDump(m.Format) {
		speed = 4 << 20
	}
	return time.Minute + 2*time.Duration(m.Size/speed)*time.Second
}

// JudgeBackup plans a backup as a step of a change, and reports false if it's been
// taken already. It stops what runs on the volume for an exact copy, as what follows
// it in a change usually replaces that anyway.
func (r *Runner) JudgeBackup(ctx context.Context, ref resource.Ref, asked resource.BackupAsked) (resource.Decision, bool, error) {
	id := asked.ID
	taken := func(id string) bool {
		_, err := readManifest(filepath.Join(r.dir(ref), id+".json"))
		return err == nil
	}
	if taken(id) && !slices.ContainsFunc(asked.Also, func(d resource.DatabaseDump) bool { return !taken(d.ID) }) {
		return resource.Decision{}, false, nil
	}
	if one := asked.Database; one != "" {
		// One app's database alone, before its update: a dump of it, which stops
		// nothing, from its server running now (ADR 0084).
		t := volume.TargetOf(ref)
		u, err := r.users(ctx, t)
		if err != nil {
			return resource.Decision{}, false, err
		}
		db := u.database()
		switch {
		case db == nil || db.kind.dumpOne == nil:
			return resource.Decision{}, false, fmt.Errorf("%s holds no PostgreSQL, MySQL or MariaDB server, so %s can't be dumped alone before the update", ref.Name, one)
		case db.paused || r.hasSavedPause(db.id):
			return resource.Decision{}, false, db.pausedDump()
		case !db.running:
			return resource.Decision{}, false, fmt.Errorf("%s's database server isn't running, and dumping %s before the update needs it. Start it, then plan this again", ref.Name, one)
		}
		// Each of several apps' databases on it, alone, under an ID of its own.
		return resource.Decision{Action: resource.ActionUpdate, BackupFirst: &resource.BackupFirst{ID: id, Method: resource.BackupDump, Database: db.kind.name, One: one, Also: asked.Also}}, true, nil
	}
	p, err := r.Preview(ctx, ref)
	if err != nil {
		return resource.Decision{}, false, err
	}
	dec := resource.Decision{Action: resource.ActionUpdate, BackupFirst: &resource.BackupFirst{ID: id, Method: p.Method, Database: p.Database, Estimate: p.Estimate, Unmeasured: p.Unmeasured}}
	if p.Method == resource.BackupCopyRunning {
		dec.Effect = resource.EffectRestart
		dec.BackupFirst.Method = resource.BackupCopy
		dec.BackupFirst.Stops = p.Running
		dec.Downtime = time.Minute + 2*time.Duration(sizeBucket(p.Estimate)/(20<<20))*time.Second
	}
	return dec, true, nil
}

// sizeBucket rounds a size up to a power of two, so a plan's downtime doesn't move
// between planning and applying because a file grew.
func sizeBucket(size int64) int64 {
	if size <= 0 {
		return 0
	}
	return 1 << bits.Len64(uint64(size))
}

// ApplyBackup takes a step's backup, or each database's it dumps alone, and says
// what it took, one at a time, each as it's taken; what an earlier run took isn't
// taken again.
func (r *Runner) ApplyBackup(ctx context.Context, step resource.Step) error {
	first := step.BackupFirst
	todo := append([]resource.DatabaseDump{{ID: first.ID, Database: first.One}}, first.Also...)
	for _, d := range todo {
		m, err := readManifest(filepath.Join(r.dir(step.Ref), d.ID+".json"))
		if err != nil {
			what := step.Ref.Name
			if d.Database != "" {
				what = d.Database + " on " + step.Ref.Name
			}
			resource.Stage(ctx, resource.PhaseBackingUp, "Backing up "+what)
			if m, err = r.Take(ctx, Take{ID: d.ID, Ref: step.Ref, Stop: true, Database: d.Database}); err != nil {
				return err
			}
		}
		resource.Report(ctx, resource.Outcome{Backup: &resource.BackupTaken{ID: m.ID, Method: m.Method, Database: m.Database, SHA256: m.SHA256, Size: m.Size, Changed: m.Changed, One: m.OneDatabase}})
	}
	return nil
}

// JudgeRestore plans a restore, and reports false if the change did it already.
func (r *Runner) JudgeRestore(ctx context.Context, ref resource.Ref, src resource.RestoreSource) (resource.Decision, bool, error) {
	if src.HostPath != "" {
		return r.judgeRestoreHostPath(ctx, ref, src)
	}
	if s, err := r.stageOf(ref, src.Change); err != nil {
		return resource.Decision{}, false, err
	} else if s.Stage == stageFinished {
		return resource.Decision{}, false, nil
	}
	if src.ImportID != "" {
		return r.judgeImport(ctx, ref, src)
	}
	m, _, err := r.source(ref, src)
	if err != nil {
		return resource.Decision{}, false, err
	}
	if m.RetiredDatabase {
		return resource.Decision{}, false, errors.New("this backup holds the old primary's data. Restore it as a new database to review its writes separately")
	}
	t := volume.TargetOf(ref)
	if _, err := r.Client.InspectVolume(ctx, t.Name); err != nil {
		return resource.Decision{}, false, r.noVolume(ref, err)
	}
	u, err := r.users(ctx, t)
	if err != nil {
		return resource.Decision{}, false, err
	}
	if m.OneDatabase != "" {
		// One database alone: nothing stops, its user can't sign in while it loads.
		if err := r.restoresAlone(ctx, ref, u, m); err != nil {
			return resource.Decision{}, false, err
		}
		return resource.Decision{
			Action: resource.ActionReplace, Effect: resource.EffectRestart, Destroys: true, Downtime: estimate(m),
			Restore: &resource.RestorePlan{
				Backup: src.Backup, Undoes: src.Undoes, Method: m.Method, Database: m.Database, OneDatabase: m.OneDatabase, Taken: m.Taken, Size: m.Size, Reached: m.Reached,
			},
		}, true, nil
	}
	stops, db, err := r.stopsFor(ctx, t, u, m)
	if err != nil {
		return resource.Decision{}, false, err
	}
	if db != nil && db.kind == clickHouse {
		if err := r.clickHouseRestoreAccess(ctx, db); err != nil {
			return resource.Decision{}, false, err
		}
	}
	if err := r.refuseMember(ctx, db); err != nil {
		return resource.Decision{}, false, err
	}
	dec := resource.Decision{
		Action: resource.ActionReplace, Effect: resource.EffectRestart, Destroys: true,
		Restore: &resource.RestorePlan{
			Backup: src.Backup, Undoes: src.Undoes, Method: m.Method, Database: m.Database, Taken: m.Taken, Size: m.Size, Stops: namesOf(stops),
			Reached: m.Reached,
		},
	}
	// A dump loads into any release. Files open only under the one that wrote them.
	if db := u.database(); db != nil && m.Format == formatArchive && m.Image != "" && !db.kind.sameSeries(m.Image, db.image) {
		dec.Restore.WrittenBy, dec.Restore.RunsOn = m.Image, db.image
	}
	if len(stops) > 0 {
		dec.Downtime = estimate(m)
	}
	return dec, true, nil
}

// ApplyRestore replaces what's in a volume with what a backup holds (ADR 0033).
// What was there goes to a copy first, and stays for KeepFor. A restore that fails
// puts that back and starts what it stopped, as a failed deploy rolls back. One cut
// short does the same, and its change starts it over from that copy.
func (r *Runner) ApplyRestore(ctx context.Context, step resource.Step, src resource.RestoreSource) error {
	if src.HostPath != "" {
		return r.applyRestoreHostPath(ctx, step, src)
	}
	ref, t := step.Ref, volume.TargetOf(step.Ref)
	release, err := r.hold(t)
	if err != nil {
		return err
	}
	defer release()
	st, err := r.stageOf(ref, src.Change)
	if err != nil {
		return err
	}
	if st.Stage == stageFinished {
		return nil
	}
	// An earlier run that failed put back what was there, and what runs went on
	// writing after: one database alone is dumped again, so undoing this keeps that.
	undone := st.Stage == stageUndone
	if undone {
		st.Stage = stageCopied
	}
	if src.ImportID != "" {
		if undone {
			st.Stage = ""
		}
		return r.applyImport(ctx, ref, t, st, src)
	}
	run := "restore-" + src.Change
	began, err := r.began(st, run)
	if err != nil {
		return err
	}
	// A run before this one stopped things or took a copy, and nothing else will put
	// that right: whatever stops this one has to.
	u, db := &users{}, (*database)(nil)
	stopping := func(err error) error {
		if !began {
			return err
		}
		return r.giveBack(ctx, ref, t, st, run, u, db, err)
	}
	m, file, err := r.source(ref, src)
	if err != nil {
		return stopping(err)
	}
	if m.RetiredDatabase {
		return stopping(errors.New("this backup holds the old primary's data. Restore it as a new database to review its writes separately"))
	}
	if m.OneDatabase != "" {
		if undone {
			st.Stage = ""
		}
		return r.restoreOne(ctx, ref, t, st, m, file)
	}
	verify := verifyArchive
	if isDump(m.Format) {
		k := kindNamed(m.Database)
		if k == nil {
			return stopping(fmt.Errorf("this backup is a dump of %s, which this agent can't load. Update it to the control plane's version", m.Database))
		}
		verify = verifyDump(k)
	}
	// Before anything stops: a bad backup costs nothing.
	resource.Progress(ctx, "Checking the backup")
	if err := check(file, m, verify); err != nil {
		if began {
			return stopping(fmt.Errorf("the backup is damaged: %w. Choose another", err))
		}
		return fmt.Errorf("the backup is damaged, so nothing was changed or stopped: %w. Choose another", err)
	}
	if err := r.volumeAsPlanned(ctx, ref, t, step.PlannedLeads, "nothing was changed or stopped"); err != nil {
		return stopping(err)
	}
	if u, err = r.users(ctx, t); err != nil {
		u = &users{}
		return stopping(err)
	}
	stops, found, err := r.stopsFor(ctx, t, u, m)
	if err != nil {
		return stopping(err)
	}
	db = found
	if !began && db != nil && db.kind == clickHouse {
		if err := r.clickHouseRestoreAccess(ctx, db); err != nil {
			return stopping(err)
		}
	}
	// Once there's a copy it has room, and a restore that used up the room it wanted
	// has nothing to gain from being refused.
	if st.Stage == "" {
		if err := r.roomToRestore(ctx, ref, t, m, began); err != nil {
			return stopping(err)
		}
	}
	if err := r.adopt(run, src.Undoes); err != nil {
		return stopping(err)
	}
	if err := r.stop(ctx, run, stops, true); err != nil {
		return r.giveBack(ctx, ref, t, st, run, u, db, err)
	}
	if err := r.replace(ctx, ref, t, st, m, file, db, step.PlannedLeads); err != nil {
		return r.giveBack(ctx, ref, t, st, run, u, db, err)
	}
	if err := r.startAll(ctx, run, u, db); err != nil {
		var down downList
		if errors.As(err, &down) {
			err = errors.New(down.why())
		}
		return r.giveBack(ctx, ref, t, st, run, u, db, err)
	}
	return r.saveState(ref, st, stageFinished)
}

// began says an earlier run of this restore stopped something or took a copy.
func (r *Runner) began(st *state, run string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	list, err := r.readStopped()
	if err != nil {
		return false, err
	}
	_, stopped := list[run]
	return stopped || st.Stage != "", nil
}

// adopt takes on what the restore an undo undoes left stopped, as nothing else will
// start it.
func (r *Runner) adopt(run, undoes string) error {
	if undoes == "" {
		return nil
	}
	from := "restore-" + undoes
	return r.noteStopped(func(l stoppedFile) {
		if left, ok := l[from]; ok {
			l[run] = stoppedRun{Containers: append(l[run].Containers, left.Containers...), Restore: true}
			delete(l, from)
		}
	})
}

// giveBack ends a restore that failed. While the volume is as it was, that only
// starts what stopped. Otherwise what was there goes back first, on a context of its
// own, as a volume mustn't be left half replaced however the call ended, and what
// stopped starts on that. If it can't go back, what stopped stays stopped, as an app
// mustn't start on half its data, and the error says how to get out of that.
func (r *Runner) giveBack(ctx context.Context, ref resource.Ref, t volume.Target, st *state, run string, u *users, db *database, failed error) error {
	if st.Stage == stageReplacing || st.Stage == stageReplaced {
		if err := r.putBack(ctx, ref, t, st, run, db); err != nil {
			return fmt.Errorf("%w. Putting back what was there failed too: %w. What stopped stays stopped, as what's in %s may not be whole. "+
				"A copy of what was there is at %s on this server. Run dockwell changes undo %s to try again",
				failed, err, ref.Name, r.beforeFile(ref, st.Change), st.Change)
		}
	}
	// Nothing waits for its change now: if what stopped won't start, a later start of
	// the agent tries again.
	if err := r.noteStopped(func(l stoppedFile) {
		if left, ok := l[run]; ok {
			left.Restore = false
			l[run] = left
		}
	}); err != nil {
		return errors.Join(failed, err)
	}
	if err := r.startAll(ctx, run, u, db); err != nil {
		if st.Stage == stageUndone {
			return fmt.Errorf("%w. What was there is back in %s, and %w", failed, ref.Name, err)
		}
		return fmt.Errorf("%w. %s still holds what it held, and %w", failed, ref.Name, err)
	}
	if st.Stage == stageUndone {
		return fmt.Errorf("%w. What was there is back in %s, and what stopped started again", failed, ref.Name)
	}
	return fmt.Errorf("%w. %s still holds what it held, and what stopped started again", failed, ref.Name)
}

// beforeFile is the copy a restore took of what was there.
func (r *Runner) beforeFile(ref resource.Ref, change string) string {
	return filepath.Join(r.dir(ref), beforePrefix+change+"."+formatArchive)
}

// putBack stops whatever a failed restore started, and unpacks the copy it took.
func (r *Runner) putBack(ctx context.Context, ref resource.Ref, t volume.Target, st *state, run string, db *database) error {
	ctx, cancel := resource.Finishing(ctx, putBackWait)
	defer cancel()
	resource.Progress(ctx, "Putting back what was there")
	r.mu.Lock()
	list, err := r.readStopped()
	r.mu.Unlock()
	if err != nil {
		return err
	}
	ids := slices.Clone(list[run].Containers)
	if db != nil && !slices.Contains(ids, db.id) {
		ids = append(ids, db.id)
	}
	for _, id := range ids {
		if err := r.Client.StopContainer(ctx, id, stopWait); err != nil && !docker.IsNotFound(err) {
			return fmt.Errorf("can't stop %s: %w", shortID(id), err)
		}
	}
	if _, err := r.unpack(ctx, t, r.beforeFile(ref, st.Change)); err != nil {
		return err
	}
	return r.saveState(ref, st, stageUndone)
}

// replace does the part of a restore that touches the data, from where st says.
func (r *Runner) replace(ctx context.Context, ref resource.Ref, t volume.Target, st *state, m *Manifest, file string, db *database, planned map[string]string) error {
	if !reached(st.Stage, stageCopied) {
		resource.Progress(ctx, "Copying what's in "+ref.Name+" now, which the server keeps for 7 days")
		st.Manifest = Manifest{
			ID: beforePrefix + st.Change, Environment: ref.Scope, Volume: ref.Name, Format: formatArchive, Method: resource.BackupCopy, Taken: r.now().UTC(),
		}
		if err := os.MkdirAll(r.dir(ref), 0o700); err != nil {
			return fmt.Errorf("can't make a place for what's there now: %w", err)
		}
		err := r.write(ref, &st.Manifest, func(w io.Writer) (int64, error) {
			stats, err := r.tool(ctx, t, "pack", docker.Streams{Stdout: w})
			st.Unpacked = stats.Bytes
			return stats.Changed, err
		}, verifyArchive)
		if err != nil {
			return fmt.Errorf("can't copy what's in %s now, so nothing was replaced: %w", ref.Name, err)
		}
		if err := r.saveState(ref, st, stageCopied); err != nil {
			return err
		}
	}
	if reached(st.Stage, stageReplaced) {
		return nil
	}
	// Again, right before the helper writes: the stops and the copy above take time,
	// and a link made in between would be followed.
	if err := r.volumeAsPlanned(ctx, ref, t, planned, "nothing was written over, and what stopped starts again"); err != nil {
		return err
	}
	var err error
	if isDump(m.Format) {
		// Emptying it can't be taken back, so that's on record first.
		if err := r.saveState(ref, st, stageReplacing); err != nil {
			return err
		}
		err = r.replaceWithDump(ctx, t, file, db)
	} else {
		var swapping bool
		swapping, err = r.unpack(ctx, t, file)
		if swapping && err != nil {
			err = errors.Join(err, r.saveState(ref, st, stageReplacing))
		}
	}
	if err != nil {
		return err
	}
	return r.saveState(ref, st, stageReplaced)
}

// unpack replaces what's in a volume with an archive, and says whether it had begun
// moving what's there out when it stopped: until then, the volume is as it was.
func (r *Runner) unpack(ctx context.Context, t volume.Target, file string) (swapping bool, err error) {
	return r.unpackWith(ctx, t, file, "unpack")
}

func (r *Runner) unpackWith(ctx context.Context, t volume.Target, file, verb string, args ...string) (swapping bool, err error) {
	f, err := os.Open(file) //nolint:gosec // under the agent's own directory
	if err != nil {
		return false, err
	}
	defer f.Close()
	stats, err := r.tool(ctx, t, verb, docker.Streams{Stdin: f}, args...)
	if err != nil {
		return stats.Swapping, fmt.Errorf("can't unpack the backup into the volume: %w", err)
	}
	return true, nil
}

// replaceWithDump starts the database anew, on an empty volume, and loads the dump
// into it. It stops at the first thing that fails, for giveBack to put back the copy.
func (r *Runner) replaceWithDump(ctx context.Context, t volume.Target, file string, db *database) (err error) {
	f, err := os.Open(file) //nolint:gosec // under the agent's own directory
	if err != nil {
		return err
	}
	defer f.Close()
	resource.Progress(ctx, "Making a new "+db.kind.name+" to load the dump into")
	if _, err := r.tool(ctx, t, "empty", docker.Streams{}); err != nil {
		return err
	}
	// The database may start just to load this dump. On every exit, its saved
	// state has the last word, even if the restore's context was cancelled.
	defer func() { err = errors.Join(err, r.stopAfterRestore(ctx, db)) }()
	if err := r.withRunState(db.id, func(resourcev1.DesiredRunState) error { return r.startContainer(ctx, db.id) }); err != nil {
		return fmt.Errorf("can't start %s: %w", db.name, err)
	}
	if err := r.awaitReady(ctx, db); err != nil {
		return err
	}
	resource.Progress(ctx, "Loading the dump")
	if err := r.loadDump(ctx, db, f); err != nil {
		return fmt.Errorf("the dump didn't load: %w", err)
	}
	return nil
}

func (r *Runner) stopAfterRestore(ctx context.Context, db *database) error {
	ctx, cancel := resource.Finishing(ctx, startWait)
	defer cancel()
	return r.withRunState(db.id, func(state resourcev1.DesiredRunState) error {
		if state != resourcev1.DesiredRunState_DESIRED_RUN_STATE_STOPPED {
			return nil
		}
		c, err := r.Client.InspectContainer(ctx, db.id)
		if docker.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if c.HostConfig.RestartPolicy.Name != "no" {
			if err := r.Client.UpdateRestartPolicy(ctx, db.id, docker.RestartPolicy{Name: "no"}); err != nil {
				return fmt.Errorf("can't keep %s stopped after restoring: %w", db.name, err)
			}
		}
		if !c.State.Running && !c.State.Restarting {
			return nil
		}
		if err := r.Client.StopContainer(ctx, db.id, db.stopWait); err != nil && !docker.IsNotFound(err) {
			return fmt.Errorf("can't return %s to its saved stopped state: %w", db.name, err)
		}
		return nil
	})
}

const (
	// startWait bounds starting what a run stopped, however it ended.
	startWait = 5 * time.Minute
	// putBackWait bounds putting back what a dump that wouldn't load replaced.
	putBackWait = time.Hour
)

// startAgain starts what a run stopped, whatever became of its context.
func (r *Runner) startAgain(ctx context.Context, run string, containers []*user) error {
	ctx, cancel := resource.Finishing(ctx, startWait)
	defer cancel()
	return r.start(ctx, run, containers)
}

// startAll starts what a run stopped, the database first, whatever became of its
// context, and forgets it.
func (r *Runner) startAll(ctx context.Context, run string, u *users, db *database) error {
	ctx, cancel := resource.Finishing(ctx, startWait)
	defer cancel()
	r.mu.Lock()
	list, err := r.readStopped()
	r.mu.Unlock()
	if err != nil {
		return err
	}
	var containers []*user
	if db != nil {
		// Also do this when a restore resumes after the load finished.
		if err := r.stopAfterRestore(ctx, db); err != nil {
			return err
		}
		containers = append(containers, db.user)
	}
	for _, id := range list[run].Containers {
		if slices.ContainsFunc(containers, func(c *user) bool { return c.id == id }) {
			continue
		}
		c := &user{id: id, name: shortID(id)}
		if i := slices.IndexFunc(u.list, func(k *user) bool { return k.id == id }); i >= 0 {
			c = u.list[i]
		}
		containers = append(containers, c)
	}
	return r.start(ctx, run, containers)
}

// volumeAsPlanned checks the server path the volume binds leads where its plan said.
func (r *Runner) volumeAsPlanned(ctx context.Context, ref resource.Ref, t volume.Target, planned map[string]string, stopped string) error {
	v, err := r.Client.InspectVolume(ctx, t.Name)
	if err != nil {
		return r.noVolume(ref, err)
	}
	return r.Paths.VolumeAsPlanned(ctx, v, planned, stopped)
}

// oneServer is the running database server a backup of one database restores into:
// the one on the volume, of the backup's engine.
func oneServer(u *users, m *Manifest) (*database, error) {
	db := u.database()
	switch {
	case db == nil || db.kind.name != m.Database || db.kind.dumpOne == nil:
		return nil, fmt.Errorf("this backup is a dump of %s alone, which loads into a running %s, and nothing on this server runs one on its volume. Deploy the service that uses it, then plan this again", m.OneDatabase, m.Database)
	case !db.running:
		return nil, fmt.Errorf("%s, which %s loads into, isn't running. Start it, then plan this again", db.name, m.OneDatabase)
	}
	return db, nil
}

// restoresAlone checks, changing nothing, that one database can be restored alone
// into the server on its volume: what a restore of it would keep out, unless an
// earlier one left a lockout to take up.
func (r *Runner) restoresAlone(ctx context.Context, ref resource.Ref, u *users, m *Manifest) error {
	db, err := oneServer(u, m)
	if err != nil {
		return err
	}
	if l, err := r.readLockout(ref, m.OneDatabase); err != nil || l != nil {
		return err
	}
	c, err := r.Client.InspectContainer(ctx, db.id)
	if err != nil {
		return err
	}
	e := engines.Recognise(c.Config.Image)
	if e == nil {
		return fmt.Errorf("%s doesn't run %s from its official image, so %s can't be restored alone", db.name, m.Database, m.OneDatabase)
	}
	if _, err := engines.ReadLockout(ctx, r.Client, c, e, m.OneDatabase); err != nil {
		return fmt.Errorf("%s can't be restored alone: %w", m.OneDatabase, err)
	}
	return nil
}

// restoreOne brings back one database alone, an app's on a server it shares (ADR
// 0084). Its user is kept out first, so the app writes nothing as it loads, and what
// the database holds now goes to a dump the server keeps for 7 days, which undoing
// this loads back. The backup loads as the database's owner, through the copy's path,
// never as the server's administrator, after what the owner has there now goes.
// PostgreSQL loads it as one transaction, so one that fails changed nothing, and the
// app goes back in. MySQL and MariaDB can't undo a load, so one that fails puts what
// was there back, then lets the app in; one that can't put it back keeps the app out,
// as what's there may not be whole, and says how to try again. A run cut short goes
// on from where it got.
func (r *Runner) restoreOne(ctx context.Context, ref resource.Ref, t volume.Target, st *state, m *Manifest, file string) error {
	one := m.OneDatabase
	k := kindNamed(m.Database)
	if k == nil || k.dumpOne == nil {
		return fmt.Errorf("this backup is a dump of %s alone, of %s, which this agent can't load. Update it to the control plane's version", one, m.Database)
	}
	resource.Progress(ctx, "Checking the backup")
	if err := check(file, m, verifyOne(k)); err != nil {
		return fmt.Errorf("the backup is damaged, so nothing was changed: %w. Choose another", err)
	}
	u, err := r.users(ctx, t)
	if err != nil {
		return err
	}
	db, err := oneServer(u, m)
	if err != nil {
		return err
	}
	c, err := r.Client.InspectContainer(ctx, db.id)
	if err != nil {
		return err
	}
	e := engines.Recognise(c.Config.Image)
	if e == nil {
		return fmt.Errorf("%s doesn't run %s from its official image, so %s can't be restored alone", db.name, m.Database, one)
	}
	// A lockout an earlier restore of it left is taken up: an undo of one that couldn't
	// put back what was there, or one that goes on after a crash. Otherwise who to keep
	// out is read, and kept before anything changes.
	lockout, err := r.readLockout(ref, one)
	if err != nil {
		return err
	}
	took := lockout != nil
	if !took {
		if lockout, err = engines.ReadLockout(ctx, r.Client, c, e, one); err != nil {
			return fmt.Errorf("can't keep %s's user out, so nothing was changed: %w", one, err)
		}
		if err := r.saveLockout(ref, one, lockout); err != nil {
			return fmt.Errorf("can't keep a record of who restoring %s keeps out, so nothing was changed: %w", one, err)
		}
	}
	st.One = lockout
	// Until something loads, the database is as it was when this run began: an app
	// this run kept out goes back in, and one an earlier restore left out stays out,
	// as that restore may have left it not whole.
	unloaded := func(err error) error {
		if took {
			return fmt.Errorf("%w. %s stays kept out of %s, as an earlier restore left it. Restore this backup again, or undo this change", err, lockout.Owner, one)
		}
		return errors.Join(err, r.letIn(ctx, ref, c, e, one, lockout))
	}
	resource.Progress(ctx, "Keeping "+one+"'s user out while it loads")
	password, err := engines.LockOut(ctx, r.Client, c, e, one, lockout)
	if err != nil {
		return unloaded(fmt.Errorf("can't keep %s's user out, so nothing was loaded: %w", one, err))
	}
	if err := r.saveState(ref, st, st.Stage); err != nil {
		return unloaded(err)
	}
	if !reached(st.Stage, stageCopied) {
		resource.Progress(ctx, "Dumping what's in "+one+" now, which the server keeps for 7 days")
		st.Manifest = Manifest{
			ID: beforePrefix + st.Change, Environment: ref.Scope, Volume: ref.Name, Format: k.dumpFormat(), Method: resource.BackupDump,
			Database: k.name, OneDatabase: one, Image: db.image, Taken: r.now().UTC(),
		}
		var as []string
		if lockout.Loader != "" {
			// Its owner can't sign in now: the role that loads dumps it, as the owner.
			as = []string{lockout.Loader, lockout.Owner}
		}
		err := r.write(ref, &st.Manifest, func(w io.Writer) (int64, error) {
			var err error
			st.Unpacked, err = r.dumpAs(ctx, ref, db, one, as, w)
			return 0, err
		}, verifyOne(k))
		if err != nil {
			return unloaded(fmt.Errorf("can't keep what's in %s now, so nothing was replaced: %w", one, err))
		}
		if err := r.saveState(ref, st, stageCopied); err != nil {
			return unloaded(err)
		}
	}
	before := filepath.Join(r.dir(ref), st.ID+"."+st.Format)
	if !reached(st.Stage, stageReplaced) {
		if err := r.saveState(ref, st, stageReplacing); err != nil {
			return unloaded(err)
		}
		resource.Progress(ctx, "Loading the backup into "+one)
		if err := r.loadInto(ctx, c, e, one, lockout, password, file); err != nil {
			failed := fmt.Errorf("the backup didn't load into %s: %w", one, err)
			if e.Kind != dockwellv1.DatabaseEngine_DATABASE_ENGINE_POSTGRESQL {
				resource.Progress(ctx, "Putting back what was in "+one)
				if perr := r.loadInto(ctx, c, e, one, lockout, password, before); perr != nil {
					return fmt.Errorf("%w. Putting back what was there failed too: %w. %s stays kept out of %s, as what's in it may not be whole. "+
						"A dump of what was there is at %s on this server. Run dockwell changes undo %s to try again", failed, perr, lockout.Owner, one, before, st.Change)
				}
			}
			if err := r.saveState(ref, st, stageUndone); err != nil {
				return errors.Join(failed, err)
			}
			if err := r.letIn(ctx, ref, c, e, one, lockout); err != nil {
				return fmt.Errorf("%w. What was there is still in %s, and %w", failed, one, err)
			}
			return fmt.Errorf("%w. What was there is still in %s, and its user signs in again", failed, one)
		}
		if err := r.saveState(ref, st, stageReplaced); err != nil {
			return err
		}
	}
	if err := r.letIn(ctx, ref, c, e, one, lockout); err != nil {
		return fmt.Errorf("%s holds the backup now, and %w. Restore this backup again, or undo this change", one, err)
	}
	return r.saveState(ref, st, stageFinished)
}

// lockoutPath is where the agent keeps who a restore of one database keeps out of
// it: one record a database, not a change, from before the first thing a restore
// changes until the app is back in, which any later restore of it takes up.
func (r *Runner) lockoutPath(ref resource.Ref, one string) string {
	return filepath.Join(r.dir(ref), "lockout-"+one+".json")
}

// readLockout is the lockout a restore of one database left, or nil.
func (r *Runner) readLockout(ref resource.Ref, one string) (*engines.Lockout, error) {
	b, err := os.ReadFile(r.lockoutPath(ref, one))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var l engines.Lockout
	if err := json.Unmarshal(b, &l); err != nil || l.Owner == "" {
		return nil, fmt.Errorf("can't read the record of who restoring %s keeps out, so nothing was changed. Check %s on this server", one, r.lockoutPath(ref, one))
	}
	return &l, nil
}

func (r *Runner) saveLockout(ref resource.Ref, one string, l *engines.Lockout) error {
	b, err := json.MarshalIndent(l, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(r.lockoutPath(ref, one), b)
}

// letIn lets a restore's lockout go, whatever became of the restore's context, and
// forgets it once the app is back in. What loaded, if it stays, is only a warning:
// it can't sign in, and the next restore of the database takes it up.
func (r *Runner) letIn(ctx context.Context, ref resource.Ref, c *docker.Container, e *engines.Engine, one string, l *engines.Lockout) error {
	ctx, cancel := resource.Finishing(ctx, startWait)
	defer cancel()
	if err := engines.LetIn(ctx, r.Client, c, e, one, l); errors.Is(err, engines.ErrLoaderLeft) {
		r.logger().Warn("let an app back into its database, but what loaded it is still there; the next restore of it removes that",
			slog.String("database", one), slog.String("error", err.Error()))
	} else if err != nil {
		return fmt.Errorf("can't let %s back into %s: %w", l.Owner, one, err)
	}
	if err := os.Remove(r.lockoutPath(ref, one)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%s signs in again, but the record of keeping it out stays: %w", l.Owner, err)
	}
	return nil
}

// loadInto loads a gzipped dump of one database into it, through the copy's path,
// as whom the lockout has load it.
func (r *Runner) loadInto(ctx context.Context, c *docker.Container, e *engines.Engine, one string, l *engines.Lockout, password, file string) error {
	f, err := os.Open(file) //nolint:gosec // under the agent's own directory
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("the dump doesn't open: %w", err)
	}
	defer gz.Close()
	empty, err := engines.Emptying(ctx, r.Client, c, e, one)
	if err != nil {
		return fmt.Errorf("can't read what %s holds now: %w", one, err)
	}
	user, prelude := l.Signer(password)
	return engines.Loader{Client: r.Client}.Load(ctx, engines.Load{To: c, Engine: e, User: user, Password: password, Database: one, Prelude: prelude + empty}, gz)
}
