// SPDX-License-Identifier: AGPL-3.0-only

package database

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/resource"
)

// ReplicaBacklogBytes caps how many bytes Redis or Valkey keep for reconnections.
const ReplicaBacklogBytes = 16 << 20

const replicaACLPath = "/data/.dockwell-replica/users.acl"

const keyValueReplicaEntry = `file=/data/.dockwell-replica/replica.conf
trap 'exit 0' TERM INT
while [ ! -s "$file" ]; do sleep 1; done
exec docker-entrypoint.sh "$1" "$file"`

const keyValueReplicaClient = `tool=redis-cli
command -v valkey-cli >/dev/null 2>&1 && tool=valkey-cli
port=$1
shift
password="$1"
shift
if [ -z "$password" ]; then
  password="${VALKEY_PASSWORD:-${REDIS_PASSWORD:-${REDISCLI_AUTH:-}}}"
fi
if [ -z "$password" ] && [ -r /data/.dockwell-replica/root ]; then
  password=$(cat /data/.dockwell-replica/root)
fi
if [ -n "$password" ]; then export REDISCLI_AUTH="$password"; fi
exec "$tool" -e --raw -p "$port" "$@"`

func (r *ReplicaRuntime) keyValueQuery(ctx context.Context, c *docker.Container, port uint32, command string) (string, error) {
	// A container's original command can also hold the rendered password.
	// Keep it off docker exec's command line and send it on stdin.
	password := FlagValue(c.Config.Cmd, "--requirepass")
	if strings.ContainsAny(password, "\x00\r\n") {
		return "", errors.New("the database has an unsupported password format")
	}
	script := "IFS= read -r password\nset -- \"$1\" \"$password\"\nunset password\n" + keyValueReplicaClient
	out, err := r.replicaExec(ctx, c.ID, "root", []string{"sh", "-ceu", script, "keyvalue-replica", strconv.FormatUint(uint64(port), 10)}, password+"\n"+command+"\n")
	if err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(out, "\n") {
		code, _, _ := strings.Cut(line, " ")
		switch code {
		case "ERR", "NOAUTH", "WRONGPASS", "NOPERM", "READONLY", "LOADING", "BUSY":
			return "", fmt.Errorf("the cache replica command was refused (%s)", code)
		}
	}
	return out, nil
}

func keyValueFields(reply string) map[string]string {
	fields := map[string]string{}
	for line := range strings.SplitSeq(reply, "\n") {
		if key, value, ok := strings.Cut(strings.TrimSpace(line), ":"); ok {
			fields[key] = value
		}
	}
	return fields
}

func (r *ReplicaRuntime) keyValuePrimaryStatus(ctx context.Context, c *docker.Container, p *spec.PostgresReplica) (*agentv1.PostgresReplicaResult, error) {
	var e *Engine
	for _, engine := range Engines {
		if kind, ok := ReplicaEngine(engine.Kind); ok && kind == p.GetEngine() {
			e = engine
			break
		}
	}
	if e == nil {
		return nil, errors.New("this database engine cannot stream to a replica")
	}
	port := cmp.Or(PortOf(e, c.Config.Cmd), e.Port)
	if port <= 0 || port > 65535 {
		return nil, errors.New("the database has no supported TCP port")
	}
	query, err := r.keyValueQuery(ctx, c, port, "INFO server\nINFO replication\nINFO persistence")
	if err != nil {
		return nil, err
	}
	f := keyValueFields(query)
	if f["role"] != "master" {
		return nil, errors.New("the cache is not a writable primary. Check replication before adding a replica")
	}
	version := f["redis_version"]
	if p.GetEngine() == spec.ReplicaEngine_REPLICA_ENGINE_VALKEY {
		version = f["valkey_version"]
	}
	if p.GetEngine() == spec.ReplicaEngine_REPLICA_ENGINE_REDIS {
		n := versionNumbers(version)
		if len(n) < 2 || n[0] < 6 || n[0] == 6 && n[1] < 2 {
			return nil, resource.Plainly("Upgrade the primary to Redis 6.2 or later to use replication.", errors.New("the primary needs Redis 6.2 or later for replication"))
		}
	}
	major, err := replicaVersion(version)
	if err != nil {
		return nil, err
	}
	retention, err := strconv.ParseInt(f["repl_backlog_size"], 10, 64)
	if err != nil || retention <= 0 {
		return nil, errors.New("the primary did not report a replication backlog size")
	}
	res := &agentv1.PostgresReplicaResult{
		Major: major, Port: port, CurrentRetention: &retention,
		ReplicationConfigured: retention <= ReplicaBacklogBytes,
	}
	if enabled, known := f["aof_enabled"]; known {
		aof := enabled == "1"
		persistent := aof && f["aof_last_write_status"] == "ok" && f["aof_last_bgrewrite_status"] != "err"
		if !aof {
			saved := nonnegativeReading(f["rdb_saves"])
			if saved != nil && *saved > 0 && nonnegativeReading(f["rdb_last_save_time"]) != nil && f["rdb_last_bgsave_status"] == "ok" {
				configured, err := r.keyValueQuery(ctx, c, port, "CONFIG GET save")
				if err != nil {
					return nil, err
				}
				persistent = len(strings.Fields(configured)) > 1
			}
		}
		res.CacheAppendonly, res.CachePersistent = &aof, &persistent
	}
	if offset := nonnegativeReading(f["master_repl_offset"]); offset != nil {
		if replica := keyValueACK(f, p.GetReplicaAddress()); replica != nil {
			if applied := nonnegativeReading(replica["offset"]); applied != nil {
				bytes := max(*offset-*applied, 0)
				res.LagBytes = &bytes
				if bytes == 0 {
					res.LagSeconds = new(int64)
				} else {
					res.LagSeconds = nonnegativeReading(replica["lag"])
				}
			}
		}
	}
	return res, nil
}

func keyValueACK(fields map[string]string, address string) map[string]string {
	if address == "" {
		return nil
	}
	for key, row := range fields {
		if !strings.HasPrefix(key, "slave") {
			continue
		}
		parts := map[string]string{}
		for entry := range strings.SplitSeq(row, ",") {
			if k, v, ok := strings.Cut(entry, "="); ok {
				parts[k] = v
			}
		}
		if parts["ip"] == address && parts["state"] == "online" {
			return parts
		}
	}
	return nil
}

func (r *ReplicaRuntime) keyValueAuthorize(ctx context.Context, c *docker.Container, call *agentv1.PostgresReplicaCall) error {
	switch call.GetOperation() {
	case agentv1.PostgresReplicaCall_OPERATION_DEAUTHORIZE, agentv1.PostgresReplicaCall_OPERATION_FINISH_SEED:
		return nil // native authentication uses the primary's existing password.
	default:
		p := call.GetReplica()
		status, err := r.keyValuePrimaryStatus(ctx, c, p)
		if err != nil {
			return err
		}
		if !status.GetCachePersistent() {
			return errors.New("the primary has no confirmed persistence. Turn on append-only persistence before seeding a replica")
		}
		limit := min(status.GetCurrentRetention(), p.GetRetention())
		if limit <= 0 || limit > ReplicaBacklogBytes {
			return errors.New("the plan has no bounded cache backlog. Review a new replica plan")
		}
		reply, err := r.keyValueQuery(ctx, c, status.GetPort(), "CONFIG SET repl-backlog-size "+strconv.FormatInt(limit, 10))
		if err != nil || reply != "OK" {
			return errors.Join(errors.New("the primary did not load the reviewed backlog limit. Check its database configuration"), err)
		}
		return nil
	}
}

const keyValueACL = `tool=redis-cli
command -v valkey-cli >/dev/null 2>&1 && tool=valkey-cli
export REDISCLI_AUTH="$root"
"$tool" -e --raw -h "$source" -p "$port" ACL LIST > "$dir/users.new"
test -s "$dir/users.new"
grep -q '^user default on ' "$dir/users.new"
if grep -Eq '(^| )nopass( |$)' "$dir/users.new"; then exit 1; fi`

const keyValueReplicaSeed = `dir=/data/.dockwell-replica
test ! -s "$dir/replica.conf" || exit 0
source=$1 port=$2
umask 077
mkdir -p "$dir"
IFS= read -r root
IFS= read -r quoted
printf '%s' "$root" > "$dir/root"
` + keyValueACL + `
{
  printf '%s\n' "dir /data" "port $port" "bind 0.0.0.0" "protected-mode yes" \
    "appendonly yes" "replicaof $source $port" "replica-read-only yes" \
    "replica-announce-ip $3" "repl-backlog-size $4" "aclfile $dir/users.acl"
  printf '%s\n' 'masterauth '"$quoted"
} > "$dir/replica.new"
chown -R "$5:$5" "$dir"
mv "$dir/users.new" "$dir/users.acl"
mv "$dir/replica.new" "$dir/replica.conf"`

func (r *ReplicaRuntime) keyValueSeed(ctx context.Context, c *docker.Container, p *spec.PostgresReplica) error {
	// Config quoting follows the cache's double-quoted string syntax. Send both
	// forms on stdin so the password never enters an exec's recorded arguments.
	quoted := redisQuoted(p.GetSourcePassword())
	user := "redis"
	if p.GetEngine() == spec.ReplicaEngine_REPLICA_ENGINE_VALKEY {
		user = "valkey"
	}
	ip, err := netip.ParseAddr(p.GetReplicaAddress())
	if err != nil || !ip.Is4() || !ip.IsPrivate() {
		return errors.New("the cache replica has no reviewed private address")
	}
	_, err = r.replicaExec(ctx, c.ID, "root", []string{
		"sh", "-ceu", keyValueReplicaSeed, "seed", p.GetPrimaryAddress(),
		strconv.FormatUint(uint64(p.GetPort()), 10), ip.String(), strconv.FormatInt(p.GetRetention(), 10), user,
	}, p.GetSourcePassword()+"\n"+quoted+"\n")
	return err
}

func (r *ReplicaRuntime) keyValueReplicaStatus(ctx context.Context, c *docker.Container, p *spec.PostgresReplica, res *agentv1.PostgresReplicaResult) error {
	out, err := r.keyValueQuery(ctx, c, p.GetPort(), "INFO replication")
	if err != nil {
		return err
	}
	f := keyValueFields(out)
	if f["master_sync_in_progress"] != "0" {
		// A full sync may be replacing the dataset. A previous streaming
		// observation cannot establish that the current copy is usable.
		return nil
	}
	res.InRecovery = f["role"] == "slave" && f["master_host"] == p.GetPrimaryAddress()
	res.ReceivedLsn = f["slave_repl_offset"]
	res.CacheReplId = f["master_replid"]
	if res.InRecovery && f["master_link_status"] == "up" {
		res.State = "streaming"
	} else if c.State.StartedAt.Before(time.Now().Add(-time.Minute)) {
		res.State = "broken"
	}
	return nil
}

func (r *ReplicaRuntime) drainKeyValue(ctx context.Context, c *docker.Container, p *spec.PostgresReplica) (err error) {
	drain, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	defer func() {
		if err != nil {
			reopen, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer stop()
			out, openErr := r.keyValueQuery(reopen, c, p.GetPort(), "CLIENT UNPAUSE")
			if openErr == nil && out == "OK" {
				err = errors.Join(err, resource.ErrPostgresDrainAborted)
			} else {
				err = errors.Join(err, openErr, errors.New("the primary's write pause could not be confirmed open"))
			}
		}
	}()
	before, err := r.keyValueQuery(drain, c, p.GetPort(), "CLIENT PAUSE 60000 WRITE\nINFO replication")
	if err != nil || !strings.HasPrefix(before, "OK\n") {
		return errors.Join(errors.New("the cache did not confirm its write pause"), err)
	}
	watermark := nonnegativeReading(keyValueFields(before)["master_repl_offset"])
	if watermark == nil {
		return errors.New("the old primary did not report the last replication offset")
	}
	for {
		reply, err := r.keyValueQuery(drain, c, p.GetPort(), "INFO replication")
		if err != nil {
			return err
		}
		replica := keyValueACK(keyValueFields(reply), p.GetReplicaAddress())
		if applied := nonnegativeReading(replica["offset"]); applied != nil && *applied >= *watermark {
			return nil
		}
		if err := waitForPrimaryDrain(drain, time.Now().Add(time.Second)); err != nil {
			return err
		}
	}
}

func (r *ReplicaRuntime) promoteKeyValue(ctx context.Context, c *docker.Container, p *spec.PostgresReplica) error {
	out, err := r.keyValueQuery(ctx, c, p.GetPort(), "REPLICAOF NO ONE")
	if err != nil || !strings.HasPrefix(out, "OK") {
		return errors.Join(errors.New("the cache did not confirm promotion"), err)
	}
	return nil
}

func (r *ReplicaRuntime) refreshReplicaACL(ctx context.Context, scope string, p *spec.PostgresReplica) error {
	c, err := r.standby(ctx, scope, p)
	if err != nil {
		return err
	}
	var lines strings.Builder
	if r.Users != nil {
		r.Users.redisMu.Lock()
		defer r.Users.redisMu.Unlock()
		r.Users.mu.Lock()
		records, err := r.Users.records()
		r.Users.mu.Unlock()
		if err != nil {
			return err
		}
		for key := range records {
			g := records[key]
			if g.Env == scope && g.Service == p.GetService() && g.CacheReadOnly && g.CacheReplicaSlot == p.GetSlot() {
				lines.WriteString(g.Line)
				lines.WriteByte('\n')
			}
		}
	}
	script := `dir=/data/.dockwell-replica
source=$1 port=$2
umask 077
IFS= read -r root
test -s "$dir/root"
test "$(cat "$dir/root")" = "$root"
` + keyValueACL + `
cat >> "$dir/users.new"
chown "$(stat -c '%u:%g' "$dir/root")" "$dir/users.new"
chmod 600 "$dir/users.new"
cp -p "$dir/users.acl" "$dir/users.previous"
mv "$dir/users.new" "$dir/users.acl"
if ! "$tool" -e --raw -p "$port" ACL LOAD; then
  mv "$dir/users.previous" "$dir/users.acl"
  exit 1
fi
rm -f "$dir/users.previous"
# ACL LOAD writes its only output before the cleanup.
:`
	out, err := r.replicaExec(ctx, c.ID, "root", []string{"sh", "-ceu", script, "refresh-acl", p.GetPrimaryAddress(), strconv.FormatUint(uint64(p.GetPort()), 10)}, p.GetSourcePassword()+"\n"+lines.String())
	if err != nil || out != "OK" {
		return errors.Join(errors.New("the standby could not refresh the primary's ACL users"), err)
	}
	return nil
}

// When a plan first enables AOF, write the live data to it before replacing the
// container. The reviewed command keeps AOF on after the restart.
func (d Reader) prepareAppendOnly(ctx context.Context, c *docker.Container, e *Engine) error {
	rt := ReplicaRuntime{Client: d.Client}
	port := cmp.Or(PortOf(e, c.Config.Cmd), e.Port)
	status, err := rt.keyValueQuery(ctx, c, port, "INFO persistence")
	if err != nil {
		return err
	}
	fields := keyValueFields(status)
	if fields["aof_enabled"] == "1" && fields["aof_last_bgrewrite_status"] == "ok" &&
		fields["aof_rewrite_in_progress"] == "0" && fields["aof_rewrite_scheduled"] == "0" {
		return nil
	}
	if fields["aof_enabled"] != "1" {
		if got, err := rt.keyValueQuery(ctx, c, port, "CONFIG SET appendonly yes"); err != nil || got != "OK" {
			return errors.Join(errors.New("the cache could not start append-only persistence. Check its data volume"), err)
		}
	}
	// If replacement fails, the previous command can still load the final
	// RDB saved on graceful shutdown even when it had append-only off.
	if got, err := rt.keyValueQuery(ctx, c, port, `CONFIG SET save "900 1"`); err != nil || got != "OK" {
		return errors.Join(errors.New("the cache could not prepare a shutdown snapshot"), err)
	}
	wait, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for {
		status, err := rt.keyValueQuery(wait, c, port, "INFO persistence")
		if err != nil {
			return err
		}
		fields := keyValueFields(status)
		size := nonnegativeReading(fields["aof_current_size"])
		if fields["aof_enabled"] == "1" && fields["aof_rewrite_in_progress"] == "0" && fields["aof_rewrite_scheduled"] == "0" {
			if fields["aof_last_bgrewrite_status"] == "ok" && size != nil && *size > 0 {
				return nil
			}
			if fields["aof_last_bgrewrite_status"] == "err" {
				break
			}
		}
		select {
		case <-wait.Done():
			return errors.New("the cache did not finish writing its append-only file. Check its volume before restarting")
		case <-time.After(time.Second):
		}
	}
	return errors.New("the cache did not write its append-only file. Check its volume before restarting")
}
