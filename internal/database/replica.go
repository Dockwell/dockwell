// SPDX-License-Identifier: AGPL-3.0-only

package database

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
)

// ReplicaRuntime manages private, labelled standby containers and their own volumes.
type ReplicaRuntime struct {
	Users    *UserDriver
	Logicals *LogicalDriver
	Leases   *FailoverLeaseManager
	FenceDir string
	fences   sync.Mutex
	Client   *docker.Client
	exec     func(context.Context, string, []string, docker.ExecOptions, docker.Streams) (int, error)
	Bridge   func(context.Context, string) (string, error)
	Address  func(context.Context, string, *docker.Container) (string, error)
	primary  sync.Mutex
}

const replicaLabel = docker.OwnPrefix + "postgres.replica"

// Call dispatches a typed replica operation on this server.
func (r *ReplicaRuntime) Call(ctx context.Context, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
	p, scope := call.GetReplica(), call.GetScope()
	if _, err := id.Parse(id.Environment, scope); err != nil || p.GetService() == "" {
		return nil, errors.New("the replica operation needs a database in a managed environment")
	}
	switch call.GetOperation() {
	case agentv1.PostgresReplicaCall_OPERATION_FENCE:
		return &agentv1.PostgresReplicaResult{}, r.fence(ctx, scope, p)
	case agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE:
		if r.Leases == nil {
			return nil, errors.New("this agent does not support automatic failover leases. Update the agent")
		}
		return r.Leases.ArmLease(ctx, call)
	case agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE:
		if r.Leases == nil {
			return nil, errors.New("this agent does not support automatic failover leases. Update the agent")
		}
		return r.Leases.DisarmLease(ctx, call)
	case agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE:
		if r.Leases == nil {
			return nil, errors.New("this agent does not support automatic failover leases. Update the agent")
		}
		return r.Leases.VetoLease(ctx, call)
	case agentv1.PostgresReplicaCall_OPERATION_SET_SYNC:
		r.primary.Lock()
		defer r.primary.Unlock()
		return r.setSync(ctx, scope, call)
	case agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS:
		return r.primaryStatus(ctx, scope, call)
	case agentv1.PostgresReplicaCall_OPERATION_INSPECT_PRIMARY:
		return r.inspectPrimary(ctx, scope, call)
	case agentv1.PostgresReplicaCall_OPERATION_AUTHORIZE_REVIEWED:
		if p.GetEngine() != spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED || p.ReviewedWalCapMib == nil {
			return nil, errors.New("the PostgreSQL WAL cap was not recorded at review. Review a new replica plan")
		}
		fallthrough
	case agentv1.PostgresReplicaCall_OPERATION_AUTHORIZE, agentv1.PostgresReplicaCall_OPERATION_DEAUTHORIZE, agentv1.PostgresReplicaCall_OPERATION_FINISH_SEED:
		r.primary.Lock()
		defer r.primary.Unlock()
		return &agentv1.PostgresReplicaResult{}, r.authorize(ctx, scope, call)
	default:
		// The remaining operations identify a standby by its slot.
	}
	if !pgreplica.ValidSlot(p.GetSlot()) {
		return nil, errors.New("the PostgreSQL replication slot name is invalid")
	}
	switch call.GetOperation() {
	case agentv1.PostgresReplicaCall_OPERATION_PREPARE:
		return r.prepare(ctx, scope, p)
	case agentv1.PostgresReplicaCall_OPERATION_SEED:
		return &agentv1.PostgresReplicaResult{}, r.seed(ctx, scope, p)
	case agentv1.PostgresReplicaCall_OPERATION_REFRESH_ACL:
		if call.GetCacheAcl() != nil {
			return &agentv1.PostgresReplicaResult{}, r.reconcileStandbyCacheACL(ctx, scope, p, call.GetCacheAcl())
		}
		return &agentv1.PostgresReplicaResult{}, r.refreshReplicaACL(ctx, scope, p)
	case agentv1.PostgresReplicaCall_OPERATION_PROMOTE:
		return &agentv1.PostgresReplicaResult{}, r.promoteWithCacheACL(ctx, scope, p, call.GetCacheAcl())
	case agentv1.PostgresReplicaCall_OPERATION_STOP:
		c, err := r.standby(ctx, scope, p)
		if docker.IsNotFound(err) {
			err = nil
		}
		if err == nil && c != nil && c.State.Running {
			err = r.Client.StopContainer(ctx, c.ID, 20*time.Second)
		}
		return &agentv1.PostgresReplicaResult{}, err
	case agentv1.PostgresReplicaCall_OPERATION_STATUS:
		return r.statusWithFailoverPosition(ctx, scope, p, call.GetReportFailoverPosition())
	case agentv1.PostgresReplicaCall_OPERATION_REMOVE:
		return &agentv1.PostgresReplicaResult{}, r.remove(ctx, scope, p)
	default:
		return nil, errors.New("this agent does not support that PostgreSQL replica operation")
	}
}

func (r *ReplicaRuntime) source(ctx context.Context, scope string, p *spec.PostgresReplica) (*docker.Container, error) {
	c, err := r.Client.ServiceContainer(ctx, docker.Project(scope), p.GetService())
	if err != nil {
		return nil, err
	}
	if !c.State.Running || !matchesReplicaEngine(c.Config.Image, p.GetEngine()) {
		return nil, primaryNotRunning(p.GetEngine())
	}
	if p.GetPrimaryContainer() != "" && p.GetPrimaryContainer() != c.ID {
		return nil, errors.New("the primary container changed since review. Review a new plan using the current primary")
	}
	return c, nil
}

func primaryNotRunning(engine spec.ReplicaEngine) error {
	return fmt.Errorf("the primary is not running %s. Start the database before changing its replicas", pgreplica.Name(engine))
}

func (r *ReplicaRuntime) inspectPrimary(ctx context.Context, scope string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
	p := call.GetReplica()
	c, err := r.source(ctx, scope, p)
	if err != nil {
		return nil, err
	}
	if p.GetEngine() != spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED {
		return r.inspectReplicaPrimary(ctx, scope, c, p)
	}
	address, err := r.Address(ctx, scope, c)
	if err != nil {
		return nil, err
	}
	out, err := r.psql(ctx, c.ID, p.GetFirstUser(), `SELECT current_setting('server_version_num')::int / 10000, current_setting('port'), pg_is_in_recovery(), current_setting('wal_level'), current_setting('max_replication_slots')::int > 0`)
	if err != nil {
		return nil, err
	}
	row := strings.Split(out, "|")
	if len(row) != 5 || row[2] != "f" || row[3] == "minimal" || row[4] != "t" {
		return nil, errors.New("PostgreSQL is not ready to stream WAL. Use a writable primary with replication slots and replica WAL level enabled")
	}
	major, _ := strconv.ParseUint(row[0], 10, 32)
	port, _ := strconv.ParseUint(row[1], 10, 16)
	var limit uint32
	var current int64
	if !p.GetPromoted() {
		limit, current, err = r.walBudget(ctx, c.ID, p.GetFirstUser(), p.ReviewedWalCapMib == nil)
		if err != nil {
			return nil, err
		}
	}
	res := &agentv1.PostgresReplicaResult{Address: address, Container: c.ID, Image: c.Config.Image, Major: uint32(major), Port: uint32(port), WalLimitMib: limit, CurrentRetention: &current, ReviewsWalRetention: true}
	if call.GetSynchronous() {
		if overrides, oerr := r.syncCommitOverrides(ctx, c.ID, p.GetFirstUser()); oerr == nil && len(overrides) > 0 {
			res.SyncCommitOverrides = overrides
		}
	}
	for _, m := range c.Mounts {
		if m.Type != "volume" || !m.RW || m.Destination != postgresVolume(int(major)) {
			continue
		}
		res.PrimaryVolume = m.Name
		volume, err := r.Client.InspectVolume(ctx, m.Name)
		if err != nil {
			return nil, err
		}
		res.PrimaryVolumeCreated = volume.CreatedAt
		break
	}
	return res, nil
}

const replicaEntry = `while [ ! -f "$PGDATA/PG_VERSION" ]; do sleep 1; done
exec docker-entrypoint.sh postgres -c "listen_addresses=*" -p "$DOCKWELL_POSTGRES_PORT"`

func (r *ReplicaRuntime) prepare(ctx context.Context, scope string, p *spec.PostgresReplica) (*agentv1.PostgresReplicaResult, error) {
	if err := pgreplica.ValidatePlacement(p); err != nil {
		return nil, err
	}
	if !matchesReplicaEngine(p.GetImage(), p.GetEngine()) || Major(p.GetImage()) != int(p.GetMajor()) {
		return nil, errors.New("the standby image does not match the primary database major version")
	}
	c, err := r.standby(ctx, scope, p)
	if err != nil && !docker.IsNotFound(err) {
		return nil, err
	}
	if docker.IsNotFound(err) {
		if _, err := r.Client.InspectImage(ctx, p.GetImage()); docker.IsNotFound(err) {
			if err := r.Client.PullImage(ctx, p.GetImage(), nil); err != nil {
				return nil, fmt.Errorf("pull the reviewed PostgreSQL image: %w", err)
			}
		} else if err != nil {
			return nil, err
		}
		bridge, err := r.Bridge(ctx, docker.Project(scope))
		if err != nil {
			return nil, err
		}
		if bridge == "" {
			return nil, errors.New("the target has no private bridge. Enable the fleet mesh and try again")
		}
		static, err := r.replicaAddress(ctx, bridge)
		if err != nil {
			return nil, err
		}
		name := p.GetSlot()
		labels := map[string]string{replicaLabel: scope + "/" + p.GetDatabaseId()}
		vol, err := r.Client.CreateVolume(ctx, &docker.VolumeCreate{Name: replicaVolume(scope, p), Driver: "local", Labels: replicaVolumeLabels(scope, p)})
		if err != nil {
			return nil, err
		}
		if vol.Labels[replicaLabel] != labels[replicaLabel] {
			return nil, errors.New("the standby volume name is already in use. Review a new replica plan")
		}
		mount, entry, env := standbyBoot(p)
		cid, err := r.Client.CreateContainer(ctx, name, &docker.CreateRequest{
			Config: docker.Config{
				Image: p.GetImage(), Labels: labels,
				Entrypoint: []string{"sh", "-ceu"}, Cmd: entry, Env: env,
			},
			HostConfig: docker.HostConfig{
				NetworkMode: bridge, RestartPolicy: docker.RestartPolicy{Name: "unless-stopped"},
				Mounts: []docker.Mount{{Type: "volume", Source: replicaVolume(scope, p), Target: mount}},
			},
			NetworkingConfig: docker.NetworkingConfig{EndpointsConfig: map[string]*docker.EndpointSettings{bridge: {IPAMConfig: &docker.EndpointIPAM{IPv4Address: static}}}},
		})
		if err != nil {
			return nil, err
		}
		c, err = r.Client.InspectContainer(ctx, cid)
		if err != nil {
			return nil, err
		}
	}
	if !c.State.Running {
		if err := r.Client.StartContainer(ctx, c.ID); err != nil {
			return nil, err
		}
		c, err = r.Client.InspectContainer(ctx, c.ID)
		if err != nil {
			return nil, err
		}
	}
	address, err := r.Address(ctx, scope, c)
	if err == nil && r.Leases != nil {
		_ = r.Leases.ClearLocallyFenced(p.GetDatabaseId())
	}
	return &agentv1.PostgresReplicaResult{Address: address, Container: c.ID}, err
}

func (r *ReplicaRuntime) standby(ctx context.Context, scope string, p *spec.PostgresReplica) (*docker.Container, error) {
	c, err := r.Client.InspectContainer(ctx, p.GetSlot())
	if err != nil {
		return nil, err
	}
	if c.Config.Labels[replicaLabel] != scope+"/"+p.GetDatabaseId() {
		return nil, errors.New("the standby container name is already in use. Review a new replica plan")
	}
	if p.GetImage() != "" && c.Config.Image != p.GetImage() {
		return nil, errors.New("the standby image changed. Remove the replica and seed it with the reviewed image")
	}
	return c, nil
}

func (r *ReplicaRuntime) remove(ctx context.Context, scope string, p *spec.PostgresReplica) error {
	c, err := r.standby(ctx, scope, p)
	if err != nil && !docker.IsNotFound(err) {
		return err
	}
	if c != nil {
		if c.State.Running {
			if err := r.removeReplicaPasswords(ctx, c, p); err != nil {
				return err
			}
		}
		if err := r.Client.StopContainer(ctx, c.ID, 30*time.Second); err != nil && !docker.IsNotFound(err) {
			return err
		}
		if err := r.Client.RemoveContainer(ctx, c.ID, false); err != nil && !docker.IsNotFound(err) {
			return err
		}
	}
	vol, err := r.Client.InspectVolume(ctx, replicaVolume(scope, p))
	if docker.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if vol.Labels[replicaLabel] != scope+"/"+p.GetDatabaseId() {
		return errors.New("the volume is not owned by this replica. Check the volume on the target server")
	}
	if err := r.Client.RemoveVolume(ctx, vol.Name); err != nil && !docker.IsNotFound(err) {
		return err
	}
	return nil
}

func (r *ReplicaRuntime) removeReplicaPasswords(ctx context.Context, c *docker.Container, p *spec.PostgresReplica) error {
	var files []string
	switch p.GetEngine() {
	case spec.ReplicaEngine_REPLICA_ENGINE_MYSQL, spec.ReplicaEngine_REPLICA_ENGINE_MARIADB:
		files = []string{"/var/lib/mysql/.dockwell-replica/root", "/var/lib/mysql/.dockwell-replica/root.new"}
	case spec.ReplicaEngine_REPLICA_ENGINE_REDIS, spec.ReplicaEngine_REPLICA_ENGINE_VALKEY:
		files = []string{"/data/.dockwell-replica/root", "/data/.dockwell-replica/replica.conf", "/data/.dockwell-replica/replica.new"}
	default:
		return nil
	}
	_, err := r.replicaExec(ctx, c.ID, "root", append([]string{"rm", "-f", "--"}, files...), "")
	return err
}

var errPostgresStarting = errors.New("PostgreSQL is still starting up. Wait a moment and try again")

type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if rem := l.limit - l.buf.Len(); rem > 0 {
		if len(p) <= rem {
			_, _ = l.buf.Write(p)
		} else {
			_, _ = l.buf.Write(p[:rem])
		}
	}
	return len(p), nil
}

func isPostgresStartingStderr(raw string) bool {
	s := strings.ToLower(raw)
	return strings.Contains(s, "the database system is starting up") ||
		strings.Contains(s, "the database system is not yet accepting connections") ||
		strings.Contains(s, "the database system is in recovery mode") ||
		strings.Contains(s, "connection refused") ||
		(strings.Contains(s, "no such file or directory") &&
			(strings.Contains(s, "socket") || strings.Contains(s, ".s.pgsql.")))
}

// Credentials travel on stdin. Errors deliberately omit the process's output,
// which PostgreSQL can include alongside a failing statement; stderr is only
// inspected locally against fixed startup phrases so startup refusals give an
// actionable retry message without leaking query text.
func (r *ReplicaRuntime) psql(ctx context.Context, cid, user, sql string) (string, error) {
	if !pgreplica.ValidRole(user) {
		return "", errors.New("the PostgreSQL administrator name is not supported for replication")
	}
	cmd := []string{"sh", "-ceu", `export PGPASSWORD="${POSTGRES_PASSWORD:-}" PGCONNECT_TIMEOUT=5 PGOPTIONS="-c statement_timeout=10000"
exec psql -XqAt -v ON_ERROR_STOP=1 -U "$1" -d postgres -f -`, "psql", user}
	var out bytes.Buffer
	stderr := &limitedBuffer{limit: 4096}
	exec := r.exec
	if exec == nil {
		exec = r.Client.ExecWith
	}
	code, err := exec(ctx, cid, cmd, docker.ExecOptions{User: "postgres"}, docker.Streams{
		Stdin:  strings.NewReader(sql),
		Stdout: &out,
		Stderr: stderr,
	})
	if err != nil {
		return "", err
	}
	if code != 0 {
		if code == 2 && isPostgresStartingStderr(stderr.buf.String()) {
			return "", errPostgresStarting
		}
		return "", fmt.Errorf("the database replica command failed (exit %d). Check the database and its private network", code)
	}
	return strings.TrimSpace(out.String()), nil
}

// Credentials travel on stdin. Errors deliberately omit the process's output,
// which PostgreSQL can include alongside a failing statement.
func (r *ReplicaRuntime) replicaExec(ctx context.Context, cid, user string, cmd []string, input string) (string, error) {
	var out bytes.Buffer
	exec := r.exec
	if exec == nil {
		exec = r.Client.ExecWith
	}
	code, err := exec(ctx, cid, cmd, docker.ExecOptions{User: user}, docker.Streams{Stdin: strings.NewReader(input), Stdout: &out})
	if err != nil {
		return "", err
	}
	if code != 0 {
		return "", fmt.Errorf("the database replica command failed (exit %d). Check the database and its private network", code)
	}
	return strings.TrimSpace(out.String()), nil
}

// Put a specific allow and explicit rejects before existing rules. Otherwise
// an earlier generic host replication rule could admit the new login.
const replicaHBA = `file=$1 slot=$2
test -f "$file"
test ! -L "$file"
tmp=$(mktemp "${file}.dockwell.XXXXXX")
trap 'rm -f "$tmp"' EXIT
if [ -n "${3:-}" ]; then
  printf 'host replication %s %s/32 scram-sha-256 # %s\n' "$slot" "$3" "$slot"
  printf 'host replication %s 0.0.0.0/0 reject # %s\n' "$slot" "$slot"
  printf 'host replication %s ::/0 reject # %s\n' "$slot" "$slot"
  printf 'local replication %s reject # %s\n' "$slot" "$slot"
  printf 'local all %s reject # %s\n' "$slot" "$slot"
  printf 'host all %s 0.0.0.0/0 reject # %s\n' "$slot" "$slot"
  printf 'host all %s ::/0 reject # %s\n' "$slot" "$slot"
fi > "$tmp"
awk -v slot="$slot" '$NF != slot || $(NF-1) != "#"' "$file" >> "$tmp"
mv -f "$tmp" "$file"`

func (r *ReplicaRuntime) authorize(ctx context.Context, scope string, call *agentv1.PostgresReplicaCall) error {
	p := call.GetReplica()
	slot := p.GetSlot()
	if !pgreplica.ValidSlot(slot) {
		return errors.New("the PostgreSQL replication slot name is invalid")
	}
	c, err := r.source(ctx, scope, p)
	if err != nil {
		return err
	}
	if p.GetPrimaryVolume() != "" && !mountsPrimary(c, p) {
		return errors.New("the primary data volume changed. Review the replica before updating its slot")
	}
	if p.GetEngine() != spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED {
		return r.authorizeReplica(ctx, c, call)
	}
	hba, err := r.psql(ctx, c.ID, p.GetFirstUser(), "SHOW hba_file")
	if err != nil {
		return err
	}
	address := call.GetReplicaAddress()
	var sql string
	if op := call.GetOperation(); op == agentv1.PostgresReplicaCall_OPERATION_AUTHORIZE || op == agentv1.PostgresReplicaCall_OPERATION_AUTHORIZE_REVIEWED {
		ip, err := netip.ParseAddr(address)
		if err != nil || !ip.Is4() || !ip.IsPrivate() || !pgreplica.ValidPassword(p.GetPassword()) {
			return errors.New("the replica needs a private IPv4 address and a generated replication password")
		}
		// Clear any dangling synchronous_standby_names targeting a gone Dockwell
		// standby slot (for example during rebuild) before running WAL-logged
		// role/slot DDL so writes cannot stall on a standby that no longer exists.
		if err := r.clearDanglingSyncStandby(ctx, c.ID, p.GetFirstUser()); err != nil {
			return err
		}
		if err := r.boundWAL(ctx, c.ID, p); err != nil {
			return err
		}
		verifier, err := scram(p.GetPassword())
		if err != nil {
			return err
		}
		sql = fmt.Sprintf(`SET password_encryption = 'scram-sha-256';
DO $$ BEGIN IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '%[1]s')
THEN CREATE ROLE "%[1]s" LOGIN REPLICATION PASSWORD '%[2]s';
ELSE ALTER ROLE "%[1]s" LOGIN REPLICATION PASSWORD '%[2]s'; END IF; END $$;
SELECT pg_create_physical_replication_slot('%[1]s', true)
WHERE NOT EXISTS (SELECT FROM pg_replication_slots WHERE slot_name = '%[1]s');`, slot, verifier)
	} else {
		address = ""
		// Always reset synchronous_standby_names before ALTER ROLE / terminating
		// the standby's walsender / DROP ROLE so WAL-logged cleanup DDL never
		// stalls waiting on the standby being removed (ADR 0137 Slice 2).
		if err := r.resetSyncIfMatchingSlot(ctx, c.ID, p.GetFirstUser(), slot, p.GetSynchronous()); err != nil {
			return err
		}
		cleanup := fmt.Sprintf(`DO $$ BEGIN
IF EXISTS (SELECT FROM pg_roles WHERE rolname = '%[1]s') THEN ALTER ROLE "%[1]s" NOLOGIN; END IF;
END $$;
SELECT pg_terminate_backend(active_pid, 5000) FROM pg_replication_slots WHERE slot_name = '%[1]s' AND active_pid IS NOT NULL;
SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE slot_name = '%[1]s';
DROP ROLE IF EXISTS "%[1]s";`, slot)
		if _, err := r.psql(ctx, c.ID, p.GetFirstUser(), cleanup); err != nil {
			return err
		}
	}
	if _, err := r.replicaExec(ctx, c.ID, "postgres", []string{"sh", "-ceu", replicaHBA, "hba", hba, slot, address}, ""); err != nil {
		return err
	}
	out, err := r.psql(ctx, c.ID, p.GetFirstUser(), "SELECT pg_reload_conf()")
	if err != nil {
		return err
	}
	if out != "t" {
		return errors.New("PostgreSQL could not reload its authentication rules. Check its logs")
	}
	if sql == "" {
		return nil
	}
	_, err = r.psql(ctx, c.ID, p.GetFirstUser(), sql)
	return err
}

// setSync enables or resets PostgreSQL synchronous streaming replication live
// via ALTER SYSTEM and pg_reload_conf(), without restarting PostgreSQL
// (ADR 0137, Slice 2). When enabling, it returns the primary's flushed WAL LSN
// after reload so the coordinator can verify standby catch-up before confirming
// zero-loss failover. When disabling, it inspects live synchronous_standby_names
// and resets whenever it names this database's slot or any Dockwell slot.
func (r *ReplicaRuntime) setSync(ctx context.Context, scope string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
	p := call.GetReplica()
	if p.GetEngine() != spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED {
		return nil, errors.New("synchronous replication is only supported for PostgreSQL")
	}
	enable := call.GetSynchronous()
	slot := p.GetSlot()
	if enable && !pgreplica.ValidSlot(slot) {
		return nil, errors.New("the PostgreSQL replication slot name is invalid")
	}
	user := p.GetFirstUser()
	if user == "" {
		user = "postgres"
	}
	if !enable {
		c, err := r.Client.ServiceContainer(ctx, docker.Project(scope), p.GetService())
		if err != nil && !docker.IsNotFound(err) {
			return nil, err
		}
		if c != nil && p.GetPrimaryVolume() != "" && !mountsPrimary(c, p) {
			return nil, errors.New("the primary data volume changed. Review failover settings before updating synchronous replication")
		}
		if c == nil || !c.State.Running {
			if r.Leases != nil && p.GetDatabaseId() != "" {
				cid := ""
				if c != nil {
					cid = c.ID
				}
				if merr := r.Leases.MarkPendingSyncClear(p.GetDatabaseId(), scope, p.GetService(), slot, user, cid); merr != nil {
					return nil, merr
				}
				return &agentv1.PostgresReplicaResult{}, nil
			}
			return nil, fmt.Errorf("%s is not running on this server. Start it before updating synchronous replication", p.GetService())
		}
		if err := r.resetDockwellSyncStandby(ctx, c.ID, user, slot); err != nil {
			if r.Leases != nil && p.GetDatabaseId() != "" {
				if merr := r.Leases.MarkPendingSyncClear(p.GetDatabaseId(), scope, p.GetService(), slot, user, c.ID); merr != nil {
					return nil, merr
				}
				if errors.Is(err, errPostgresStarting) {
					r.Leases.LogDeferredPendingSyncOnce(ctx, p.GetDatabaseId(), p.GetService(), err)
					return &agentv1.PostgresReplicaResult{}, nil
				}
			}
			return nil, err
		}
		if r.Leases != nil && p.GetDatabaseId() != "" {
			r.Leases.ClearPendingSyncFlag(p.GetDatabaseId())
			r.Leases.InvalidateWALSample(p.GetDatabaseId())
		}
		return &agentv1.PostgresReplicaResult{}, nil
	}
	c, err := r.source(ctx, scope, &spec.PostgresReplica{Service: p.GetService(), Engine: p.GetEngine()})
	if err != nil {
		return nil, err
	}
	if p.GetPrimaryVolume() != "" && !mountsPrimary(c, p) {
		return nil, errors.New("the primary data volume changed. Review failover settings before updating synchronous replication")
	}
	// ALTER SYSTEM writes postgresql.auto.conf without generating WAL, and
	// pg_reload_conf() applies synchronous_standby_names and synchronous_commit live.
	out, err := r.psql(ctx, c.ID, user, fmt.Sprintf(`ALTER SYSTEM SET synchronous_standby_names = '%s';
ALTER SYSTEM SET synchronous_commit = 'on';
SELECT pg_reload_conf();`, slot))
	if err != nil {
		return nil, err
	}
	if out != "t" {
		return nil, errors.New("PostgreSQL could not reload its synchronous replication settings. Check its logs")
	}
	if err := r.waitForSyncStandbyNames(ctx, c.ID, user, slot); err != nil {
		return nil, err
	}
	res := &agentv1.PostgresReplicaResult{}
	if lsn, lerr := r.psql(ctx, c.ID, user, "SELECT pg_current_wal_flush_lsn()::text"); lerr == nil {
		res.PrimaryFlushLsn = strings.TrimSpace(lsn)
	}
	if r.Leases != nil && p.GetDatabaseId() != "" {
		r.Leases.ClearPendingSyncFlag(p.GetDatabaseId())
		r.Leases.InvalidateWALSample(p.GetDatabaseId())
	}
	return res, nil
}

// resetSyncReplication clears synchronous_standby_names and synchronous_commit
// live on PostgreSQL without generating WAL, unblocking stalled commits at once.
func (r *ReplicaRuntime) resetSyncReplication(ctx context.Context, cid, user string) error {
	out, err := r.psql(ctx, cid, user, `ALTER SYSTEM RESET synchronous_standby_names;
ALTER SYSTEM RESET synchronous_commit;
SELECT pg_reload_conf();`)
	if err != nil {
		return err
	}
	if out != "t" {
		return errors.New("PostgreSQL could not reload its synchronous replication settings. Check its logs")
	}
	return r.waitForSyncStandbyNames(ctx, cid, user, "")
}

// waitForSyncStandbyNames confirms PostgreSQL applied pg_reload_conf() before
// returning, since pg_reload_conf() signals the postmaster asynchronously.
func (r *ReplicaRuntime) waitForSyncStandbyNames(ctx context.Context, cid, user, wantSlot string) error {
	for deadline := time.Now().Add(5 * time.Second); ; {
		cur, err := r.psql(ctx, cid, user, "SHOW synchronous_standby_names")
		if err != nil {
			return err
		}
		if wantSlot == "" {
			if strings.TrimSpace(cur) == "" {
				return nil
			}
		} else if syncStandbyMatchesSlot(cur, wantSlot) {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("PostgreSQL did not apply its updated synchronous replication settings in time. Check its logs")
		}
		t := time.NewTimer(50 * time.Millisecond)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
}

func syncStandbyMatchesSlot(cur, slot string) bool {
	trimmed := strings.TrimSpace(cur)
	trimmed = strings.Trim(trimmed, `'"`)
	return trimmed != "" && slot != "" && trimmed == slot
}

// IsDockwellSyncStandby reports whether a live synchronous_standby_names value
// names slot or any Dockwell-managed physical replication slot (dw_rep_*).
func IsDockwellSyncStandby(cur, slot string) bool {
	trimmed := strings.Trim(strings.TrimSpace(cur), `'"`)
	if trimmed == "" {
		return false
	}
	if slot != "" && trimmed == slot {
		return true
	}
	return strings.HasPrefix(trimmed, "dw_rep_") && pgreplica.ValidSlot(trimmed)
}

// showSyncStandbyNames reads PostgreSQL's live synchronous_standby_names value.
func (r *ReplicaRuntime) showSyncStandbyNames(ctx context.Context, cid, user string) (string, error) {
	if user == "" {
		user = "postgres"
	}
	cur, err := r.psql(ctx, cid, user, "SHOW synchronous_standby_names")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(cur), nil
}

// resetDockwellSyncStandby inspects PostgreSQL's live synchronous_standby_names
// and resets it whenever it names slot or any Dockwell-managed dw_rep_* slot,
// regardless of desired flags (ADR 0137 Slice 2).
func (r *ReplicaRuntime) resetDockwellSyncStandby(ctx context.Context, cid, user, slot string) error {
	if user == "" {
		user = "postgres"
	}
	cur, err := r.showSyncStandbyNames(ctx, cid, user)
	if err != nil {
		return err
	}
	if !IsDockwellSyncStandby(cur, slot) {
		return nil
	}
	return r.resetSyncReplication(ctx, cid, user)
}

func (r *ReplicaRuntime) resetSyncIfMatchingSlot(ctx context.Context, cid, user, slot string, force bool) error {
	if force {
		return r.resetSyncReplication(ctx, cid, user)
	}
	return r.resetDockwellSyncStandby(ctx, cid, user, slot)
}

// FormatSyncCommitOverride formats a structured override token (returned by
// syncCommitOverrides) into concise English, e.g. "analytics (off)" or
// "reporting on shop (local)". Plain legacy strings pass through unchanged.
func FormatSyncCommitOverride(raw string) string {
	parts := strings.Split(raw, "|")
	switch parts[0] {
	case "db":
		if len(parts) == 3 {
			return fmt.Sprintf("%s (%s)", parts[1], parts[2])
		}
	case "role":
		if len(parts) == 3 {
			return fmt.Sprintf("%s (%s)", parts[1], parts[2])
		}
	case "role_db":
		if len(parts) == 4 {
			return fmt.Sprintf("%s on %s (%s)", parts[1], parts[2], parts[3])
		}
	case "cluster":
		if len(parts) == 3 {
			return fmt.Sprintf("cluster (%s)", parts[2])
		}
	}
	return raw
}

// syncCommitOverrides reads per-database and per-role synchronous_commit
// settings in pg_db_role_setting that weaken synchronous durability below "on",
// encoded as structured tokens ("db|name|val", "role|name|val",
// "role_db|role|db|val", "cluster||val") so both Go and panel locales format
// them cleanly (ADR 0137 Slice 2, T6).
func (r *ReplicaRuntime) syncCommitOverrides(ctx context.Context, cid, user string) ([]string, error) {
	if user == "" {
		user = "postgres"
	}
	out, err := r.psql(ctx, cid, user, `SELECT CASE
       WHEN s.setdatabase <> 0 AND s.setrole <> 0 THEN 'role_db|' || COALESCE(r.rolname, s.setrole::text) || '|' || COALESCE(d.datname, s.setdatabase::text)
       WHEN s.setrole <> 0 THEN 'role|' || COALESCE(r.rolname, s.setrole::text)
       WHEN s.setdatabase <> 0 THEN 'db|' || COALESCE(d.datname, s.setdatabase::text)
       ELSE 'cluster|'
     END || '|' || lower(btrim(split_part(cfg, '=', 2), ' ''"'))
FROM pg_db_role_setting s
CROSS JOIN LATERAL unnest(s.setconfig) AS cfg
LEFT JOIN pg_database d ON d.oid = s.setdatabase
LEFT JOIN pg_roles r ON r.oid = s.setrole
WHERE cfg ILIKE 'synchronous_commit=%'
  AND lower(btrim(split_part(cfg, '=', 2), ' ''"')) NOT IN ('on', 'remote_apply')
ORDER BY 1`)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(out) == "" {
		return nil, nil
	}
	var overrides []string
	for _, line := range strings.Split(out, "\n") {
		if s := strings.TrimSpace(line); s != "" {
			overrides = append(overrides, s)
		}
	}
	return overrides, nil
}

// clearDanglingSyncStandby resets synchronous_standby_names if it still points
// to a Dockwell-managed slot (dw_rep_*) that no longer exists in pg_replication_slots.
func (r *ReplicaRuntime) clearDanglingSyncStandby(ctx context.Context, cid, user string) error {
	cur, err := r.psql(ctx, cid, user, "SHOW synchronous_standby_names")
	if err != nil {
		return err
	}
	trimmed := strings.Trim(strings.TrimSpace(cur), `'"`)
	if !strings.HasPrefix(trimmed, "dw_rep_") || !pgreplica.ValidSlot(trimmed) {
		return nil
	}
	exists, err := r.psql(ctx, cid, user, fmt.Sprintf("SELECT EXISTS(SELECT 1 FROM pg_replication_slots WHERE slot_name = '%s' AND slot_type = 'physical')", trimmed))
	if err != nil {
		return err
	}
	if exists != "t" {
		return r.resetSyncReplication(ctx, cid, user)
	}
	return nil
}

const replicaSeed = `base=${PGDATA%/*}
slot=$1 address=$2 port=$3 major=$4
test ! -e "$PGDATA/PG_VERSION" || exit 0
stage="$base/.dockwell-seed"
pass="$base/.dockwell-pgpass"
lock="$base/.dockwell-seeding"
if ! mkdir "$lock"; then
  sleep 1
  owner=$(cat "$lock/pid" 2>/dev/null || :)
  case "$owner" in
    ''|*[!0-9]*) ;;
    *) if kill -0 "$owner" 2>/dev/null; then exit 1; fi ;;
  esac
  rm -f "$lock/pid"
  rmdir "$lock"
  mkdir "$lock"
fi
printf '%s\n' "$$" > "$lock/pid"
trap 'rm -rf "$stage"; rm -f "$lock/pid"; rmdir "$lock"' EXIT
rm -rf "$stage"
umask 077
IFS= read -r password
printf '%s:%s:replication:%s:%s\n' "$address" "$port" "$slot" "$password" > "$pass"
unset password
chown postgres "$pass"
mkdir -m 700 "$stage"
chown postgres "$stage"
switch_user=gosu
command -v gosu >/dev/null 2>&1 || switch_user=su-exec
"$switch_user" postgres pg_basebackup -w -d "host=$address port=$port user=$slot passfile=$pass connect_timeout=5" -D "$stage" -X stream -S "$slot"
test "$(cat "$stage/PG_VERSION")" = "$major"
touch "$stage/standby.signal"
printf "\nprimary_conninfo = 'host=%s port=%s user=%s passfile=%s application_name=%s connect_timeout=5'\nprimary_slot_name = '%s'\n" "$address" "$port" "$slot" "$pass" "$slot" "$slot" >> "$stage/postgresql.auto.conf"
chown postgres "$stage/standby.signal" "$stage/postgresql.auto.conf"
mv -T "$stage" "$PGDATA"`

func (r *ReplicaRuntime) seed(ctx context.Context, scope string, p *spec.PostgresReplica) error {
	if err := (pgreplica.Type{}).Validate(p); err != nil {
		return err
	}
	c, err := r.standby(ctx, scope, p)
	if err != nil {
		return err
	}
	if p.GetEngine() != spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED {
		return r.seedReplica(ctx, c, p)
	}
	_, err = r.replicaExec(ctx, c.ID, "root", []string{
		"sh", "-ceu", replicaSeed, "seed", p.GetSlot(), p.GetPrimaryAddress(),
		strconv.FormatUint(uint64(p.GetPort()), 10), strconv.FormatUint(uint64(p.GetMajor()), 10),
	}, p.GetPassword()+"\n")
	return err
}

func (r *ReplicaRuntime) status(ctx context.Context, scope string, p *spec.PostgresReplica) (*agentv1.PostgresReplicaResult, error) {
	return r.statusWithFailoverPosition(ctx, scope, p, false)
}

func (r *ReplicaRuntime) statusWithFailoverPosition(ctx context.Context, scope string, p *spec.PostgresReplica, report bool) (*agentv1.PostgresReplicaResult, error) {
	c, err := r.standby(ctx, scope, p)
	if docker.IsNotFound(err) {
		return &agentv1.PostgresReplicaResult{State: "stopped"}, nil
	}
	if err != nil {
		return nil, err
	}
	if !c.State.Running {
		return &agentv1.PostgresReplicaResult{State: "stopped"}, nil
	}
	address, err := r.Address(ctx, scope, c)
	if err != nil {
		return nil, err
	}
	res := &agentv1.PostgresReplicaResult{State: "catching_up", Address: address, Container: c.ID}
	if err := r.checkFenced(c.ID, []string{replicaVolume(scope, p)}); err != nil {
		res.State = "target_fenced"
		return res, nil
	}
	if p.GetEngine() != spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED {
		state, err := r.nonPostgresStatus(ctx, c, p, res)
		if err != nil {
			return nil, err
		}
		if report && ReplicaSQL(p.GetEngine()) && state.GetInRecovery() {
			err = sqlReceivedGTIDs(ctx, r, c, p, state)
		}
		if !report {
			state.CacheReplId = ""
		}
		return state, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := r.psql(ctx, c.ID, p.GetFirstUser(), `SELECT pg_is_in_recovery(),
COALESCE((SELECT status FROM pg_stat_wal_receiver LIMIT 1), ''),
GREATEST(0, pg_wal_lsn_diff(pg_last_wal_receive_lsn(), pg_last_wal_replay_lsn()))::bigint,
CASE WHEN COALESCE(pg_last_wal_receive_lsn() <= pg_last_wal_replay_lsn(), true) THEN 0
     ELSE GREATEST(0, EXTRACT(EPOCH FROM clock_timestamp() - pg_last_xact_replay_timestamp())::bigint) END,
GREATEST(pg_last_wal_receive_lsn(), pg_last_wal_replay_lsn()), EXTRACT(EPOCH FROM pg_last_xact_replay_timestamp())::bigint`)
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return nil, err
		}
		if c.State.StartedAt.Before(time.Now().Add(-time.Minute)) {
			res.State = "broken"
		}
		return res, nil
	}
	fields := strings.Split(out, "|")
	if len(fields) != 6 || fields[0] != "t" {
		res.State = "broken"
		return res, nil
	}
	res.InRecovery = true
	res.ReceivedLsn = fields[4]
	res.ReplayUnix, _ = strconv.ParseInt(fields[5], 10, 64)
	if fields[1] == "streaming" {
		res.State = "streaming"
	} else if c.State.StartedAt.Before(time.Now().Add(-time.Minute)) {
		res.State = "broken"
	}
	if v, err := strconv.ParseInt(fields[2], 10, 64); err == nil {
		res.LagBytes = &v
	}
	if v, err := strconv.ParseInt(fields[3], 10, 64); err == nil {
		res.LagSeconds = &v
	}
	return res, nil
}

// Use the high end of the managed bridge, away from Docker's usual dynamic
// allocations. Docker makes the final reservation when it creates the endpoint.
func (r *ReplicaRuntime) replicaAddress(ctx context.Context, bridge string) (string, error) {
	n, err := r.Client.NetworkNamed(ctx, bridge)
	if err != nil {
		return "", err
	}
	taken := map[netip.Addr]bool{}
	for _, endpoint := range n.Containers {
		if p, err := netip.ParsePrefix(endpoint.IPv4Address); err == nil {
			taken[p.Addr()] = true
		}
	}
	for _, pool := range n.IPAM.Config {
		p, err := netip.ParsePrefix(pool.Subnet)
		if err != nil || !p.Addr().Is4() || p.Bits() != 26 {
			continue
		}
		ip := p.Masked().Addr().As4()
		for i := byte(62); i >= 2; i-- {
			ip[3] = (ip[3] & 192) | i
			candidate := netip.AddrFrom4(ip)
			if !taken[candidate] {
				return candidate.String(), nil
			}
		}
	}
	return "", errors.New("the private bridge has no address for the standby. Free an address or choose another server")
}

// PrimaryFencedState is returned in PostgresReplicaResult.State by
// OPERATION_PRIMARY_STATUS when the primary container or volume on this server
// carries a Layer 3 fence marker and is not running (ADR 0137 F2).
const PrimaryFencedState = "primary_fenced"

// primaryLayer3Fenced needs a successful Docker lookup before a marker can
// establish that the primary is fenced (ADR 0137).
func (r *ReplicaRuntime) primaryLayer3Fenced(ctx context.Context, p *spec.PostgresReplica, c *docker.Container) bool {
	if r.FenceDir == "" {
		return false
	}
	cid, vols := p.GetPrimaryContainer(), []string{p.GetPrimaryVolume()}
	if c != nil {
		if c.State.Running || c.State.Restarting || c.State.Paused {
			return false
		}
		cid, vols = c.ID, nil
		for _, m := range c.Mounts {
			if m.Type == "volume" && m.RW && m.Name != "" {
				vols = append(vols, m.Name)
			}
		}
	}
	if !r.hasPrimaryFence(cid, vols) {
		return false
	}
	// A container may still have the database mounted after its service labels
	// changed. Only an affirmative list proves no such container is active.
	var active bool
	err := r.Client.EachContainer(ctx, nil, func(summary *docker.ContainerSummary) error {
		switch summary.State {
		case "created", "exited", "dead":
			return nil
		}
		if summary.ID == cid || summary.ID == p.GetPrimaryContainer() {
			active = true
		}
		for _, mount := range summary.Mounts {
			if mount.Type == "volume" && mount.RW &&
				(mount.Name == p.GetPrimaryVolume() || slices.Contains(vols, mount.Name)) {
				active = true
			}
		}
		return nil
	})
	return err == nil && !active
}

func (r *ReplicaRuntime) hasPrimaryFence(cid string, vols []string) bool {
	r.fences.Lock()
	defer r.fences.Unlock()
	if cid != "" {
		if found, err := marked(r.marker("container", cid, "")); err == nil && found {
			return true
		}
	}
	for _, name := range vols {
		if name != "" {
			if found, err := marked(r.marker("volume", name, "")); err == nil && found {
				return true
			}
		}
	}
	return false
}

func (r *ReplicaRuntime) primaryStatus(ctx context.Context, scope string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
	p := call.GetReplica()
	if p.GetEngine() == spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED && !pgreplica.ValidSlot(p.GetSlot()) {
		return nil, errors.New("the PostgreSQL replication slot name is invalid")
	}
	slot := p.GetSlot()
	if r.Client == nil {
		return nil, errors.New("cannot check the primary while Docker is unavailable. Reconnect Docker and try again")
	}
	c, err := r.Client.LookupServiceContainer(ctx, docker.Project(scope), p.GetService())
	if err != nil {
		return nil, err
	}
	if call.GetReportPrimaryFenced() && r.primaryLayer3Fenced(ctx, p, c) {
		return &agentv1.PostgresReplicaResult{State: PrimaryFencedState}, nil
	}
	if c == nil || !c.State.Running || !matchesReplicaEngine(c.Config.Image, p.GetEngine()) {
		return nil, primaryNotRunning(p.GetEngine())
	}
	if p.GetEngine() != spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED {
		return r.nonPostgresPrimaryStatus(ctx, c, p)
	}
	out, err := r.psql(ctx, c.ID, p.GetFirstUser(), fmt.Sprintf(`
SELECT pg_wal_lsn_diff(pg_current_wal_lsn(), replay_lsn)::bigint,
       CASE WHEN pg_current_wal_lsn() = replay_lsn THEN 0
            ELSE EXTRACT(EPOCH FROM replay_lag)::bigint END,
	       pg_wal_lsn_diff(pg_current_wal_lsn(), restart_lsn)::bigint, safe_wal_size, wal_status,
       CASE WHEN cap = '-1' THEN -1 ELSE pg_size_bytes(cap) / 1048576 END
FROM (SELECT current_setting('max_slot_wal_keep_size') AS cap) settings
LEFT JOIN pg_replication_slots ON slot_name = '%s' AND slot_type = 'physical'
LEFT JOIN pg_stat_replication ON pid = active_pid`, slot))
	if err != nil {
		return nil, err
	}
	res := &agentv1.PostgresReplicaResult{}
	fields := strings.Split(out, "|")
	if len(fields) == 6 {
		res.LagBytes, res.LagSeconds = nonnegativeReading(fields[0]), nonnegativeReading(fields[1])
		res.RetainedWalBytes, res.SafeWalBytes = nonnegativeReading(fields[2]), nonnegativeReading(fields[3])
		res.WalStatus = fields[4]
		if retention, err := strconv.ParseInt(fields[5], 10, 64); err == nil {
			res.CurrentRetention = &retention
		}
	}
	if call.GetSynchronous() {
		if overrides, oerr := r.syncCommitOverrides(ctx, c.ID, p.GetFirstUser()); oerr == nil && len(overrides) > 0 {
			res.SyncCommitOverrides = overrides
		}
	}
	return res, nil
}

// primaryFailoverWAL samples the primary's flushed WAL position, the standby
// slot's confirmed flush/sent position and flush lag, plus PostgreSQL's live
// synchronous replication status (sync_state, state, synchronous_standby_names,
// and active SyncRep waiters) off the renewal hot path (ADR 0137 H2, Slice 2).
func (r *ReplicaRuntime) primaryFailoverWAL(ctx context.Context, scope string, rec *FailoverLeaseRecord) (primaryWALSample, error) {
	if rec == nil || rec.Engine != spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED || !pgreplica.ValidSlot(rec.Slot) || rec.FirstUser == "" {
		return primaryWALSample{}, errors.New("primary failover WAL sampling unavailable")
	}
	cid := rec.ContainerID
	if cid == "" {
		c, err := r.source(ctx, scope, &spec.PostgresReplica{Service: rec.Service, Engine: rec.Engine})
		if err != nil {
			return primaryWALSample{}, err
		}
		cid = c.ID
	}
	out, err := r.psql(ctx, cid, rec.FirstUser, fmt.Sprintf(`
SELECT pg_current_wal_flush_lsn()::text,
       COALESCE(r.flush_lsn::text, r.sent_lsn::text, ''),
       CASE WHEN pg_current_wal_flush_lsn() = COALESCE(r.flush_lsn, r.sent_lsn) THEN 0
            WHEN COALESCE(r.flush_lsn, r.sent_lsn) IS NULL THEN -1
            ELSE GREATEST(
                COALESCE(EXTRACT(EPOCH FROM COALESCE(r.flush_lag, r.write_lag))::bigint, 0),
                COALESCE(EXTRACT(EPOCH FROM (now() - r.reply_time))::bigint, 0)
            ) END,
       pg_wal_lsn_diff(pg_current_wal_flush_lsn(), COALESCE(r.flush_lsn, r.sent_lsn))::bigint,
       COALESCE(r.sync_state, ''),
       COALESCE(r.state, ''),
       btrim(current_setting('synchronous_standby_names'), ' ''"'),
       (SELECT count(*) FROM pg_stat_activity WHERE wait_event = 'SyncRep')
FROM (SELECT 1) one
LEFT JOIN pg_replication_slots s ON s.slot_name = '%s' AND s.slot_type = 'physical'
LEFT JOIN pg_stat_replication r ON r.pid = s.active_pid AND r.application_name = s.slot_name`, rec.Slot))
	if err != nil {
		return primaryWALSample{}, err
	}
	fields := strings.Split(strings.TrimSpace(out), "|")
	if len(fields) != 8 && len(fields) != 4 {
		return primaryWALSample{}, errors.New("unexpected primary WAL sample output")
	}
	sample := primaryWALSample{
		primaryFlushLSN: strings.TrimSpace(fields[0]),
		replicaFlushLSN: strings.TrimSpace(fields[1]),
		flushLagBytes:   nonnegativeReading(strings.TrimSpace(fields[3])),
	}
	if v, perr := strconv.ParseInt(strings.TrimSpace(fields[2]), 10, 64); perr == nil && v >= 0 {
		sample.flushLagSeconds = &v
	}
	if len(fields) == 8 {
		sample.syncState = strings.TrimSpace(fields[4])
		sample.replicaState = strings.TrimSpace(fields[5])
		sample.liveSyncStandbyNames = strings.Trim(strings.TrimSpace(fields[6]), `'"`)
		if waiters, werr := strconv.ParseInt(strings.TrimSpace(fields[7]), 10, 32); werr == nil && waiters > 0 {
			sample.syncWaiters = int32(waiters)
		}
		sample.syncSampled = true
	}
	return sample, nil
}

func nonnegativeReading(value string) *int64 {
	v, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return nil
	}
	v = max(v, 0)
	return &v
}

const (
	minimumWALMiB = 64
	maximumWALMiB = 2048
)

// The cluster-wide limit bounds space held by the oldest slot at checkpoints.
func (r *ReplicaRuntime) walBudget(ctx context.Context, cid, user string, reviewing bool) (uint32, int64, error) {
	out, err := r.psql(ctx, cid, user, `SELECT current_setting('data_directory'), setting FROM pg_settings WHERE name = 'max_slot_wal_keep_size'`)
	if err != nil {
		return 0, 0, err
	}
	path, value, ok := strings.Cut(out, "|")
	current, err := strconv.ParseInt(value, 10, 64)
	if err != nil || !ok || path == "" {
		return 0, 0, errors.New("PostgreSQL did not report its WAL storage settings")
	}
	free, err := r.replicaExec(ctx, cid, "postgres", []string{"sh", "-ceu", `df -Pk "$1/pg_wal" | awk 'END {print $4}'`, "wal-space", path}, "")
	if err != nil {
		return 0, 0, err
	}
	kib, err := strconv.ParseUint(free, 10, 64)
	if err != nil || kib/(10*1024) < minimumWALMiB {
		return 0, 0, errors.New("the primary WAL filesystem has less than 640 MiB free. Free space before adding a replica")
	}
	budget := kib / (10 * 1024)
	if reviewing {
		// Reserve a tenth of the calculated budget for writes between review
		// and apply. The safety check during apply uses the full budget.
		budget = max(minimumWALMiB, budget-budget/10)
	}
	limit := int64(min(budget, maximumWALMiB))
	if current >= 0 {
		limit = min(limit, current)
	}
	if limit <= 0 {
		return 0, 0, errors.New("the primary has disabled slot WAL retention. Set a positive WAL limit before adding a replica")
	}
	return uint32(limit), current, nil
}

func (r *ReplicaRuntime) boundWAL(ctx context.Context, cid string, p *spec.PostgresReplica) error {
	safe, current, err := r.walBudget(ctx, cid, p.GetFirstUser(), false)
	if err != nil {
		return err
	}
	limit := p.GetWalLimitMib()
	if limit == 0 || limit > maximumWALMiB {
		return errors.New("the replica plan has no valid WAL retention limit. Review a new replica plan")
	}
	// A single reviewed add may lower retention for every slot. Keep the
	// reviewed cap and its precondition together under the primary's lock.
	if p.ReviewedWalCapMib != nil && current != p.GetReviewedWalCapMib() {
		return errors.New("the primary's WAL retention changed after review. Review a new replica plan for the current cap")
	}
	if safe < limit {
		return errors.New("the primary's WAL disk can no longer support the reviewed limit. Review a new replica plan for the available space")
	}
	if current == int64(limit) {
		return nil
	}
	if _, err := r.psql(ctx, cid, p.GetFirstUser(), fmt.Sprintf("ALTER SYSTEM SET max_slot_wal_keep_size = '%dMB';\nSELECT pg_reload_conf();", limit)); err != nil {
		return err
	}
	for deadline := time.Now().Add(5 * time.Second); ; {
		value, err := r.psql(ctx, cid, p.GetFirstUser(), "SELECT setting FROM pg_settings WHERE name = 'max_slot_wal_keep_size'")
		if err != nil {
			return err
		}
		if value == strconv.FormatUint(uint64(limit), 10) {
			return nil
		}
		if !time.Now().Before(deadline) {
			return errors.New("PostgreSQL did not load the reviewed WAL retention limit. Check its server configuration")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}
