// SPDX-License-Identifier: AGPL-3.0-only

package database

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/human"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
)

// InstallFence checks durable demotions before Dockwell can create, start or
// restart the old primary, including during desired-state repair.
func (r *ReplicaRuntime) InstallFence() {
	r.Client.GuardCreate = r.guardCreate
	r.Client.GuardStart = r.guardStart
	r.Client.GuardVolumeCreate = r.guardVolumeCreate
	r.Client.GuardVolumeRemoval = r.guardVolumeRemoval
	r.Client.GuardVolumeRestore = r.guardVolumeRestore
}

func replicaVolume(scope string, p *spec.PostgresReplica) string {
	return docker.ScopedName(docker.Project(scope), p.GetSlot())
}

func replicaVolumeLabels(scope string, p *spec.PostgresReplica) map[string]string {
	return map[string]string{
		replicaLabel:        scope + "/" + p.GetDatabaseId(),
		docker.LabelProject: docker.Project(scope),
		docker.LabelVolume:  p.GetSlot(),
	}
}

func (r *ReplicaRuntime) marker(kind, a, b string) string {
	return filepath.Join(r.FenceDir, fmt.Sprintf("%s-%x", kind, sha256.Sum256([]byte(a+"\x00"+b))))
}

func marked(path string) (bool, error) {
	_, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func (r *ReplicaRuntime) mark(path string) error {
	if err := os.MkdirAll(r.FenceDir, 0o700); err != nil {
		return err
	}
	//nolint:gosec // marker builds this path from a SHA-256 digest in the agent-owned fence directory.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	dir, err := os.Open(r.FenceDir)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

var errPrimaryFenced = errors.New("this database was fenced during promotion. Dockwell will not start it. Rebuild it as a standby before using its data")

func (r *ReplicaRuntime) checkFenced(container string, volumes []string) error {
	if container != "" {
		if fenced, err := marked(r.marker("container", container, "")); fenced || err != nil {
			return errors.Join(errPrimaryFenced, err)
		}
	}
	for _, name := range volumes {
		if fenced, err := marked(r.marker("volume", name, "")); fenced || err != nil {
			return fault.New(errors.Join(errPrimaryFenced, err), "volume %s still holds data from a primary fenced during promotion. Dockwell will not start a database on it. Install the database under a different name", name)
		}
	}
	return nil
}

// removedIn says when Dockwell removes a fenced volume: in about how long, or shortly
// once that's under a minute, as its removal may run a little after it's due
// (#1206 audit's re-check, N8).
func removedIn(left time.Duration) string {
	if left < time.Minute {
		return ", which it does shortly"
	}
	return ", in about " + human.Span(left)
}

func (r *ReplicaRuntime) guardVolumeRestore(name string, eligible time.Time) error {
	r.fences.Lock()
	defer r.fences.Unlock()
	if fenced, err := marked(r.marker("volume", name, "")); fenced || err != nil {
		return fault.New(errors.Join(errPrimaryFenced, err), "volume %s still holds data from a primary fenced during promotion. Dockwell will not restore it. Install under a different database name, or wait for Dockwell to remove the volume%s", name, removedIn(time.Until(eligible)))
	}
	return nil
}

func (r *ReplicaRuntime) guardCreate(ctx context.Context, req *docker.CreateRequest) (func(), error) {
	r.fences.Lock()
	var volumes []string
	for _, mount := range req.HostConfig.Mounts {
		if mount.Type == "volume" && !mount.ReadOnly {
			if err := r.clearMissingVolumeFence(ctx, mount.Source); err != nil {
				r.fences.Unlock()
				return nil, err
			}
			volumes = append(volumes, mount.Source)
		}
	}
	err := r.checkFenced("", volumes)
	if err != nil {
		r.fences.Unlock()
		return nil, err
	}
	return r.fences.Unlock, nil
}

func (r *ReplicaRuntime) guardVolumeCreate(ctx context.Context, name string) (func(), error) {
	r.fences.Lock()
	if err := r.clearMissingVolumeFence(ctx, name); err != nil {
		r.fences.Unlock()
		return nil, err
	}
	return r.fences.Unlock, nil
}

// The fence lock is held across the absence check and the Docker create.
func (r *ReplicaRuntime) clearMissingVolumeFence(ctx context.Context, name string) error {
	hasFence, err := marked(r.marker("volume", name, ""))
	if err != nil || !hasFence {
		return err
	}
	if _, err := r.Client.InspectVolume(ctx, name); !docker.IsNotFound(err) {
		return err
	}
	return r.clearVolumeFence(name)
}

func (r *ReplicaRuntime) guardStart(ctx context.Context, cid string) (func(), error) {
	r.fences.Lock()
	entries, err := os.ReadDir(r.FenceDir)
	hasFences := err == nil && len(entries) > 0
	hasArmed := r.Leases != nil && r.Leases.HasArmedPrimary()
	hasPendingSync := r.Leases != nil && r.Leases.HasPendingSyncClear()
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	if err == nil && !hasFences && !hasArmed && !hasPendingSync {
		return r.fences.Unlock, nil
	}
	var startedCID string
	if err == nil {
		var c *docker.Container
		c, err = r.Client.InspectContainer(ctx, cid)
		if err == nil {
			startedCID = c.ID
			if hasFences {
				var volumes []string
				for _, mount := range c.Mounts {
					if mount.Type == "volume" && mount.RW {
						volumes = append(volumes, mount.Name)
					}
				}
				err = r.checkFenced(c.ID, volumes)
			}
			if err == nil && hasArmed {
				err = r.Leases.CheckStart(ctx, c)
			}
		}
	}
	if err != nil {
		r.fences.Unlock()
		return nil, err
	}
	if hasPendingSync && startedCID != "" {
		return func() {
			r.fences.Unlock()
			r.Leases.OnContainerStarted(startedCID)
		}, nil
	}
	return r.fences.Unlock, nil
}

// markLocalLeaseFence writes durable promotion-fence markers when a primary's
// write lease is revoked because a newer failover generation took over (ADR 0137).
func (r *ReplicaRuntime) markLocalLeaseFence(rec *FailoverLeaseRecord) error {
	if r == nil || rec == nil || r.FenceDir == "" {
		return nil
	}
	r.fences.Lock()
	defer r.fences.Unlock()
	var err error
	if rec.PrimaryVolume != "" {
		err = errors.Join(err, r.mark(r.marker("volume", rec.PrimaryVolume, "")))
	}
	if rec.ContainerID != "" {
		err = errors.Join(err, r.mark(r.marker("container", rec.ContainerID, "")))
	}
	if rec.DatabaseID != "" && rec.Slot != "" {
		err = errors.Join(err, r.mark(r.fenceGeneration(&spec.PostgresReplica{
			DatabaseId: rec.DatabaseID,
			Slot:       rec.Slot,
		})))
	}
	return err
}

// Clear a name fence only after Docker confirms deletion. The same lock
// serializes creates and starts with the delete and the marker update.
func (r *ReplicaRuntime) guardVolumeRemoval(name string) func(bool) error {
	r.fences.Lock()
	return func(removed bool) error {
		defer r.fences.Unlock()
		if !removed {
			return nil
		}
		return r.clearVolumeFence(name)
	}
}

func (r *ReplicaRuntime) clearVolumeFence(name string) error {
	err := os.Remove(r.marker("volume", name, ""))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	dir, err := os.Open(r.FenceDir)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

func (r *ReplicaRuntime) checkPrimaryVolume(ctx context.Context, p *spec.PostgresReplica) (bool, error) {
	if p.GetPrimaryVolumeCreated() == "" {
		return true, nil
	}
	volume, err := r.Client.InspectVolume(ctx, p.GetPrimaryVolume())
	if docker.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return volume.CreatedAt == p.GetPrimaryVolumeCreated(), nil
}

func (r *ReplicaRuntime) fenceGeneration(p *spec.PostgresReplica) string {
	return r.marker("fence", p.GetDatabaseId(), "") + "-" + fmt.Sprintf("%x", sha256.Sum256([]byte(p.GetSlot())))
}

func mountsPrimary(c *docker.Container, p *spec.PostgresReplica) bool {
	return slices.ContainsFunc(c.Mounts, func(m docker.MountPoint) bool {
		return m.Type == "volume" && m.RW && m.Name == p.GetPrimaryVolume()
	})
}

func (r *ReplicaRuntime) fence(ctx context.Context, scope string, p *spec.PostgresReplica) error {
	r.primary.Lock()
	defer r.primary.Unlock()
	if p.GetPrimaryVolume() == "" || p.GetDatabaseId() == "" {
		return errors.New("the reviewed database or data volume was not recorded")
	}
	generation := r.fenceGeneration(p)
	volumeMatches, err := r.checkPrimaryVolume(ctx, p)
	if err != nil {
		return err
	}
	if !volumeMatches {
		if p.GetPrimaryAway() {
			return r.mark(generation)
		}
		return errors.New("the reviewed primary volume was replaced. Review promotion again")
	}
	c, err := r.Client.ServiceContainer(ctx, docker.Project(scope), p.GetService())
	if p.GetPrimaryAway() && (docker.IsNotFound(err) || err == nil && !mountsPrimary(c, p)) {
		// The service name may now belong to a newer generation or to another
		// database. Find the old volume even if its container was renamed.
		containers, listErr := r.Client.ListContainers(ctx, map[string][]string{"volume": {p.GetPrimaryVolume()}})
		if listErr != nil {
			return listErr
		}
		c = nil
		for i := range containers {
			candidate, inspectErr := r.Client.InspectContainer(ctx, containers[i].ID)
			if docker.IsNotFound(inspectErr) {
				continue
			}
			if inspectErr != nil {
				return inspectErr
			}
			if mountsPrimary(candidate, p) {
				if c != nil {
					return errors.New("more than one container mounts the retired database volume. Stop those containers so Dockwell can record the fence")
				}
				c = candidate
			}
		}
		if c == nil {
			r.fences.Lock()
			defer r.fences.Unlock()
			matches, err := r.checkPrimaryVolume(ctx, p)
			if err != nil {
				return err
			}
			if !matches {
				return r.mark(generation)
			}
			return errors.Join(r.mark(r.marker("volume", p.GetPrimaryVolume(), "")), r.mark(generation))
		}
		err = nil
	}
	if docker.IsNotFound(err) {
		if done, readErr := marked(generation); done || readErr != nil {
			return readErr
		}
	}
	if err != nil {
		return err
	}
	if !mountsPrimary(c, p) || !p.GetPrimaryAway() && (c.ID != p.GetPrimaryContainer() || !matchesReplicaEngine(c.Config.Image, p.GetEngine())) {
		return errors.New("the reviewed primary container or volume changed. Check the database before promoting")
	}
	if !p.GetPrimaryAway() {
		fenced, err := marked(generation)
		if err != nil {
			return err
		}
		if c.State.Running {
			switch {
			case ReplicaSQL(p.GetEngine()):
				release, err := r.drainSQL(ctx, c, p)
				if err != nil {
					return err
				}
				defer release()
			case p.GetEngine() != spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED:
				if err := r.drainKeyValue(ctx, c, p); err != nil {
					return err
				}
			default:
				if err := r.drainPrimary(ctx, c.ID, p); err != nil {
					return err
				}
			}
		} else if !fenced {
			return errors.New("the old primary stopped before its writes could be drained. Check its state before promoting")
		}
	}

	// A drain can take tens of seconds. Only the fence and final stop hold
	// the lock shared with unrelated Docker creates and starts.
	r.fences.Lock()
	defer r.fences.Unlock()
	matches, err := r.checkPrimaryVolume(ctx, p)
	if err != nil {
		return err
	}
	if !matches {
		if p.GetPrimaryAway() {
			return r.mark(generation)
		}
		return errors.New("the reviewed primary volume was replaced before fencing")
	}
	if err := errors.Join(r.mark(r.marker("volume", p.GetPrimaryVolume(), "")), r.mark(r.marker("container", c.ID, "")), r.mark(generation)); err != nil {
		return err
	}
	if err := r.Client.UpdateRestartPolicy(ctx, c.ID, docker.RestartPolicy{Name: "no"}); err != nil {
		return err
	}
	if c.State.Paused {
		if err := r.Client.UnpauseContainer(ctx, c.ID); err != nil {
			return err
		}
	}
	if err := r.Client.StopContainer(ctx, c.ID, 20*time.Second); err != nil {
		return err
	}
	c, err = r.Client.InspectContainer(ctx, c.ID)
	if err != nil {
		return err
	}
	if c.State.Running || c.State.Restarting {
		return errors.New("the old primary still runs. Confirm it is stopped before promoting")
	}
	if p.GetPrimaryAway() {
		if err := r.Client.RemoveContainer(ctx, c.ID, false); err != nil && !docker.IsNotFound(err) {
			return err
		}
	}
	if r.Leases != nil {
		_ = r.Leases.ClearLocallyFenced(p.GetDatabaseId())
	}
	return nil
}

func (r *ReplicaRuntime) clearPriorFences(p *spec.PostgresReplica) error {
	r.fences.Lock()
	defer r.fences.Unlock()
	if err := r.checkFenced("", []string{p.GetPrimaryVolume()}); err != nil {
		return err
	}
	entries, err := os.ReadDir(r.FenceDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	prefix := filepath.Base(r.marker("fence", p.GetDatabaseId(), "")) + "-"
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), prefix) {
			if err := os.Remove(filepath.Join(r.FenceDir, entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

const primaryWriteGate = `file=$1
test -f "$file"
test ! -L "$file"
tmp=$(mktemp "${file}.dockwell.XXXXXX")
trap 'rm -f "$tmp"' EXIT
if [ "$2" = close ]; then
  printf '%s\n' 'host all all 0.0.0.0/0 reject # dockwell-fence' 'host all all ::/0 reject # dockwell-fence'
fi > "$tmp"
awk '$NF != "dockwell-fence" || $(NF-1) != "#"' "$file" >> "$tmp"
mv -f "$tmp" "$file"`

// Block app connections and let the standby replay the last writes before
// shutting down the old primary. HBA's "all" database does not match physical
// replication connections, so its dedicated WAL sender can keep streaming.
func (r *ReplicaRuntime) drainPrimary(ctx context.Context, cid string, p *spec.PostgresReplica) (err error) {
	user, slot := p.GetFirstUser(), p.GetSlot()
	if !pgreplica.ValidSlot(slot) {
		return errors.New("the PostgreSQL replication slot name is invalid")
	}
	hba, err := r.psql(ctx, cid, user, "SHOW hba_file")
	if err != nil {
		return err
	}
	set := func(ctx context.Context, gate string) error {
		_, err := r.replicaExec(ctx, cid, "postgres", []string{"sh", "-ceu", primaryWriteGate, "hba", hba, gate}, "")
		return err
	}
	defer func() {
		if err != nil {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			if reopen := set(cleanup, "open"); reopen != nil {
				err = errors.Join(err, reopen)
				return
			}
			reloaded, reload := r.psql(cleanup, cid, user, "SELECT pg_reload_conf()")
			if reload == nil && reloaded == "t" {
				err = errors.Join(err, resource.ErrPostgresDrainAborted)
			} else {
				err = errors.Join(err, reload, errors.New("the primary's write gate could not be confirmed open"))
			}
		}
	}()
	if err := set(ctx, "close"); err != nil {
		return err
	}
	before, err := r.psql(ctx, cid, user, `SELECT pg_conf_load_time(); SELECT pg_reload_conf()`)
	if err != nil || !strings.HasSuffix(before, "\nt") {
		return errors.Join(errors.New("PostgreSQL could not reload its write fence"), err)
	}
	before = strings.TrimSuffix(before, "\nt")
	for deadline := time.Now().Add(5 * time.Second); ; {
		loaded, err := r.psql(ctx, cid, user, "SELECT pg_conf_load_time()")
		if err != nil {
			return err
		}
		if loaded != before {
			break
		}
		if err := waitForPrimaryDrain(ctx, deadline); err != nil {
			return err
		}
	}
	watermark, err := r.psql(ctx, cid, user, `DO $$ DECLARE connection integer; BEGIN
FOR connection IN SELECT pid FROM pg_stat_activity WHERE backend_type = 'client backend' AND pid <> pg_backend_pid() LOOP
  IF NOT pg_terminate_backend(connection, 5000) AND EXISTS (SELECT FROM pg_stat_activity WHERE pid = connection) THEN
    RAISE EXCEPTION 'could not terminate active PostgreSQL sessions';
  END IF;
END LOOP; END $$;
SELECT pg_switch_wal() AS switched \gset
SELECT pg_current_wal_flush_lsn();`)
	if err != nil {
		return err
	}
	query := fmt.Sprintf(`SELECT COALESCE(bool_or(replay_lsn >= '%s'::pg_lsn), false)
FROM pg_stat_replication WHERE application_name = '%[2]s' AND usename = '%[2]s'`, watermark, slot)
	for deadline := time.Now().Add(25 * time.Second); ; {
		caughtUp, err := r.psql(ctx, cid, user, query)
		if err != nil || caughtUp == "t" {
			return err
		}
		if err := waitForPrimaryDrain(ctx, deadline); err != nil {
			return err
		}
	}
}

func waitForPrimaryDrain(ctx context.Context, deadline time.Time) error {
	if time.Now().After(deadline) {
		return errors.New("the primary could not drain its writes to the standby. Check the database and its private network")
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(250 * time.Millisecond):
		return nil
	}
}

func (r *ReplicaRuntime) promote(ctx context.Context, scope string, p *spec.PostgresReplica) error {
	return r.promoteWithCacheACL(ctx, scope, p, nil)
}

func (r *ReplicaRuntime) promoteWithCacheACL(ctx context.Context, scope string, p *spec.PostgresReplica, acl *agentv1.ReplicaCacheACL) error {
	r.primary.Lock()
	defer r.primary.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	marker := r.marker("promoted", scope, p.GetSlot())
	done, err := marked(marker)
	if err != nil {
		return err
	}
	c, err := r.standby(ctx, scope, p)
	if docker.IsNotFound(err) && done {
		return nil
	}
	if err != nil {
		return err
	}
	if !done {
		if !c.State.Running && p.GetPrimaryAway() && p.GetFailoverGeneration() > 0 && p.GetEngine() != spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED {
			if err := r.resumeFailoverStandby(ctx, c, p); err != nil {
				return err
			}
			c, err = r.standby(ctx, scope, p)
			if err != nil {
				return err
			}
		}
		placement := proto.CloneOf(p)
		placement.PrimaryVolume = replicaVolume(scope, p)
		if err := r.clearPriorFences(placement); err != nil {
			return err
		}

		if p.GetPrimaryAway() && p.GetFailoverGeneration() > 0 && ReplicaSQL(p.GetEngine()) {
			if err := r.drainSQLRelay(ctx, c, p); err != nil {
				return err
			}
		}
		if acl != nil {
			if err := r.reconcileReplicaCacheACL(ctx, scope, c, p, acl); err != nil {
				return err
			}
		}
		if err := r.takeReplicaAccounts(ctx, scope, c.ID, p); err != nil {
			return err
		}
		switch {
		case ReplicaSQL(p.GetEngine()):
			if err := r.promoteSQL(ctx, c, p); err != nil {
				return err
			}
		case p.GetEngine() != spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED:
			if err := r.promoteKeyValue(ctx, c, p); err != nil {
				return err
			}
		default:
			if err := r.promotePostgres(ctx, c, p); err != nil {
				return err
			}
		}
		if err := r.mark(marker); err != nil {
			return err
		}
	}
	if c.State.Running {
		if err := r.removeReplicaPasswords(ctx, c, p); err != nil {
			return err
		}
		if err := r.Client.StopContainer(ctx, c.ID, 20*time.Second); err != nil {
			return err
		}
	}
	if err := r.Client.RemoveContainer(ctx, c.ID, false); err != nil && !docker.IsNotFound(err) {
		return err
	}
	return nil
}

// A committed failover can resume after the standby's Docker daemon stopped.
// Only the temporary container is restarted, with its existing replica config.
func (r *ReplicaRuntime) resumeFailoverStandby(ctx context.Context, c *docker.Container, p *spec.PostgresReplica) error {
	if err := r.Client.StartContainer(ctx, c.ID); err != nil {
		return err
	}
	ready, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for {
		var err error
		if ReplicaSQL(p.GetEngine()) {
			_, err = r.sqlReplicaQuery(ready, c.ID, "SELECT 1")
		} else {
			_, err = r.keyValueQuery(ready, c, p.GetPort(), "PING")
		}
		if err == nil {
			return nil
		}
		select {
		case <-ready.Done():
			return errors.Join(errors.New("the failover standby did not restart. Check the database and retry promotion"), err, ready.Err())
		case <-time.After(time.Second):
		}
	}
}

func (r *ReplicaRuntime) promotePostgres(ctx context.Context, c *docker.Container, p *spec.PostgresReplica) error {
	out, err := r.psql(ctx, c.ID, p.GetFirstUser(), `SELECT pg_is_in_recovery()`)
	if err != nil {
		return err
	}
	if out == "t" {
		out, err = r.psql(ctx, c.ID, p.GetFirstUser(), `SELECT pg_promote(true, 8)`)
		if err != nil || out != "t" {
			return errors.Join(errors.New("PostgreSQL did not confirm promotion; check the replica"), err)
		}
	} else if out != "f" {
		return errors.New("PostgreSQL did not report a recovery state")
	}
	// Always reset synchronous_standby_names and synchronous_commit right after
	// promotion and BEFORE any WAL-logged write (such as DROP ROLE) because
	// pg_basebackup copied the old primary's postgresql.auto.conf (ADR 0137 Slice 2).
	if err := r.resetSyncReplication(ctx, c.ID, p.GetFirstUser()); err != nil {
		return err
	}
	// PostgreSQL has switched timelines. The normal shutdown of this container
	// flushes its changes, so a separate checkpoint cannot block the handoff.
	hba, err := r.psql(ctx, c.ID, p.GetFirstUser(), "SHOW hba_file")
	if err != nil {
		return err
	}
	if _, err := r.replicaExec(ctx, c.ID, "postgres", []string{"sh", "-ceu", replicaHBA, "hba", hba, p.GetSlot(), ""}, ""); err != nil {
		return err
	}
	if _, err := r.psql(ctx, c.ID, p.GetFirstUser(), fmt.Sprintf(`DROP ROLE IF EXISTS "%s";
SELECT pg_reload_conf();
ALTER SYSTEM RESET primary_conninfo;
ALTER SYSTEM RESET primary_slot_name;
`, p.GetSlot())); err != nil {
		return err
	}
	if _, err := r.replicaExec(ctx, c.ID, "postgres", []string{"sh", "-ceu", `rm -f "${PGDATA%/*}/.dockwell-pgpass"`}, ""); err != nil {
		return err
	}
	return nil
}

func (r *ReplicaRuntime) takeReplicaAccounts(ctx context.Context, scope, cid string, p *spec.PostgresReplica) error {
	for _, account := range p.GetAccounts() {
		name := account.GetName()
		switch {
		case account.GetUser() != nil:
			u := account.GetUser()
			db := Owned(name, u)
			if r.Users == nil || u.GetService() != p.GetService() || CheckSQLName("user", name) != nil {
				return errors.New("a replicated PostgreSQL user record is invalid")
			}
			if !ReplicaSQL(p.GetEngine()) && p.GetEngine() != spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED {
				if err := r.recordReplicaACL(ctx, scope, cid, p, name, u); err != nil {
					return err
				}
				continue
			}
			if err := checkNames(name, db); err != nil {
				return err
			}
			if err := r.checkReplicaAccount(ctx, cid, p, name, db); err != nil {
				return err
			}
			g := &given{
				Service: u.GetService(), Database: u.GetDatabaseName(), Env: scope, User: name,
				Uses: u.GetPassword(), Revision: u.GetRevisions()[passwordUse], Shared: u.GetShared(), TakenOn: u.GetTakenOn(),
			}
			if from := u.GetCopyFrom(); from != nil {
				g.CopiedFrom = []string{from.GetEnvironment(), from.GetService(), from.GetDatabase()}
			}
			if err := r.Users.record(resource.Ref{Kind: UserKind, Scope: scope, Name: name}, g); err != nil {
				return err
			}
		case account.GetDatabase() != nil:
			d := account.GetDatabase()
			db := LogicalName(name, d)
			if r.Logicals == nil || d.GetService() != p.GetService() || CheckSQLName("database", db) != nil {
				return errors.New("a replicated logical database record is invalid")
			}
			if err := r.checkReplicaAccount(ctx, cid, p, "", db); err != nil {
				return err
			}
			if err := r.Logicals.record(resource.Ref{Kind: LogicalKind, Scope: scope, Name: name},
				&logicalGiven{Service: d.GetService(), Database: d.GetDatabaseName(), Owner: d.GetOwner()}); err != nil {
				return err
			}
		default:
			return errors.New("the replica has an unknown PostgreSQL account record")
		}
	}
	return nil
}

func (r *ReplicaRuntime) checkReplicaAccount(ctx context.Context, cid string, p *spec.PostgresReplica, user, db string) error {
	var got, want string
	var err error
	if ReplicaSQL(p.GetEngine()) {
		q := fmt.Sprintf("SELECT EXISTS(SELECT 1 FROM information_schema.SCHEMATA WHERE SCHEMA_NAME = '%s')", db)
		if user != "" {
			q += fmt.Sprintf(" AND EXISTS(SELECT 1 FROM mysql.user WHERE User = '%s')", user)
		}
		got, err = r.sqlReplicaQuery(ctx, cid, q)
		want = "1"
	} else {
		q := fmt.Sprintf("SELECT EXISTS(SELECT FROM pg_database WHERE datname = '%s')", db)
		if user != "" {
			q += fmt.Sprintf(" AND EXISTS(SELECT FROM pg_roles WHERE rolname = '%s')", user)
		}
		got, err = r.psql(ctx, cid, p.GetFirstUser(), q)
		want = "t"
	}
	if err != nil || got != want {
		return errors.Join(fmt.Errorf("the replica does not have the managed database %s and its reviewed accounts", db), err)
	}
	return nil
}

func (r *ReplicaRuntime) recordReplicaACL(ctx context.Context, scope, cid string, p *spec.PostgresReplica, name string, u *spec.DatabaseUser) error {
	c, err := r.Client.InspectContainer(ctx, cid)
	if err != nil {
		return err
	}
	out, err := r.keyValueQuery(ctx, c, p.GetPort(), "ACL LIST")
	if err != nil {
		return err
	}
	for line := range strings.SplitSeq(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 || fields[0] != "user" || fields[1] != name {
			continue
		}
		rules := strings.Join(fields[2:], " ")
		g := &given{
			Service: u.GetService(), Uses: u.GetPassword(), Revision: u.GetRevisions()[passwordUse],
			Env: scope, User: name, Redis: rules, Line: line, Shared: u.GetShared(), KeyPrefix: u.GetKeyPrefix(),
			KeepsApart: u.GetKeepsApart(), EndsApart: u.GetEndsApart(), TakenOn: u.GetTakenOn(),
		}
		for _, value := range fields[2:] {
			if hash, ok := strings.CutPrefix(value, "#"); ok && len(hash) == 64 {
				g.Hash = hash
				break
			}
		}
		ref := resource.Ref{Kind: UserKind, Scope: scope, Name: name}
		if p.GetPrimaryAway() && p.GetFailoverGeneration() > 0 && !u.GetCacheReadOnly() {
			// The ACL file was copied at seed time. Keep the adoption record
			// for isolation checks, and let the user revision reapply its secret.
			g.Revision = 0
		}
		if u.GetCacheReadOnly() {
			if g.Hash == "" || g.KeyPrefix != "" && !KeyPrefix(g.KeyPrefix) {
				return errors.New("the standby could not verify the read-only link's key prefix and credential")
			}
			e := Recognise(c.Config.Image)
			if e == nil || !e.KeyValue() {
				return errors.New("the standby is not a supported cache")
			}
			srv, _, err := r.Users.redisInfo(ctx, c, e, true)
			if err != nil {
				return err
			}
			g.CacheReadOnly, g.MadeFor = true, srv
			g.Redis = redisReadOnlyRules(g.Hash, g.KeyPrefix, srv)
			if err := r.Users.redisSet(ctx, c, e, name, g.Redis); err != nil {
				return err
			}
			g.Line, err = r.Users.redisLine(ctx, c, e, name)
			if err != nil {
				return err
			}
		}
		return r.Users.record(ref, g)
	}
	// Cache ACL changes are not streamed. An away promotion may be missing
	// users created after seeding. The database.user steps on the new primary
	// create those users from the current revision and sealed passwords.
	if p.GetPrimaryAway() && p.GetFailoverGeneration() > 0 && !u.GetCacheReadOnly() {
		return nil
	}
	return fmt.Errorf("the replica does not have the managed ACL user %s. Refresh its ACLs from the primary and review promotion again", name)
}
