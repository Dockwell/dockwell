// SPDX-License-Identifier: AGPL-3.0-only

package database

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
)

const sqlReplicaEntry = `dir=/var/lib/mysql/.dockwell-replica
trap 'exit 0' TERM INT
while [ ! -s "$dir/root" ]; do sleep 1; done
export MYSQL_ROOT_PASSWORD_FILE="$dir/root" MARIADB_ROOT_HOST=localhost MYSQL_ROOT_HOST=localhost
if [ -e "$dir/ready" ]; then
  case "$1" in
    mariadbd)
      # MariaDB takes a write lock on mysql.event during startup even with
      # its scheduler off. Apply strict read-only after that initialization
      # but before the server accepts connections.
      (umask 022; printf '%s\n' 'SET GLOBAL read_only=NO_LOCK_NO_ADMIN;' > "$dir/read-only.sql")
      set -- "$@" --read-only=ON "--init-file=$dir/read-only.sql"
      ;;
    mysqld) set -- "$@" --read-only=ON --super-read-only=ON ;;
  esac
else
  case "$1" in
    mariadbd) set -- "$@" --skip-networking --skip-slave-start ;;
    mysqld) set -- "$@" --skip-networking --skip-replica-start --mysqlx=OFF ;;
  esac
fi
# The image initializes its data before it starts listening on the bridge.
exec docker-entrypoint.sh "$@" --event-scheduler=OFF`

const sqlReplicaClient = `p="${MARIADB_ROOT_PASSWORD:-${MYSQL_ROOT_PASSWORD:-}}"
if [ -z "$p" ]; then
  file="${MARIADB_ROOT_PASSWORD_FILE:-${MYSQL_ROOT_PASSWORD_FILE:-/var/lib/mysql/.dockwell-replica/root}}"
  if [ -r "$file" ]; then p=$(cat "$file"); fi
fi
export MYSQL_PWD="$p"
tool=mysql
command -v mariadb >/dev/null 2>&1 && tool=mariadb
exec "$tool" -uroot -N -B --raw --connect-timeout=5 "$@"`

func (r *ReplicaRuntime) sqlReplicaQuery(ctx context.Context, cid, query string, options ...string) (string, error) {
	return r.replicaExec(ctx, cid, "root", append([]string{"sh", "-ceu", sqlReplicaClient, "sql-replica-query"}, options...), query+"\n")
}

// ReplicaBinlogSeconds caps SQL source binary log expiration at 24 hours.
const ReplicaBinlogSeconds = 86400

// ReplicaBinlogBytes caps how much binary log history MariaDB keeps.
const ReplicaBinlogBytes = 2 << 30

const (
	mariaReplicaLockWaitSeconds = 8
	mariaReplicaLockHoldSeconds = 20
	// MariaReplicaSeedWriteWaitSeconds bounds the wait to acquire and hold the seed lock.
	MariaReplicaSeedWriteWaitSeconds = mariaReplicaLockWaitSeconds + mariaReplicaLockHoldSeconds
)

func checkMySQLReplicaVersion(version string) error {
	release, _, _ := strings.Cut(version, "-")
	n := versionNumbers(release)
	if len(n) < 3 {
		return errors.New("the primary did not report a MySQL release. Check its database version before adding a replica")
	}
	if n[0] < 8 || n[0] == 8 && n[1] == 0 && n[2] < 29 {
		return fmt.Errorf("the primary runs MySQL %s. Upgrade to MySQL 8.0.29 or later before adding a replica", version)
	}
	return nil
}

func (r *ReplicaRuntime) sqlPrimaryStatus(ctx context.Context, c *docker.Container, p *spec.PostgresReplica) (*agentv1.PostgresReplicaResult, error) {
	gtid, purge, size := "IF(@@global.gtid_mode='ON' AND @@global.enforce_gtid_consistency='ON', 'ON', 'OFF')", "@@global.binlog_expire_logs_auto_purge", "0"
	if replicaMaria(p) {
		gtid, purge, size = "IF(@@global.gtid_strict_mode, 'ON', 'OFF')", "@@global.slave_connections_needed_for_purge=0", "@@global.max_binlog_total_size"
	}
	out, err := r.sqlReplicaQuery(ctx, c.ID, "SELECT VERSION(), @@port, @@global.server_id, @@global.log_bin, "+gtid+", @@global.binlog_expire_logs_seconds, IF(CAST(@@global.read_only AS CHAR) IN ('OFF','0'),0,1), "+purge+", "+size)
	if err != nil {
		return nil, err
	}
	f := strings.Split(out, "\t")
	if len(f) != 9 || f[6] != "0" {
		return nil, errors.New("the SQL primary is read-only or did not report its settings. Check the database before adding a replica")
	}
	if replicaMaria(p) {
		n := versionNumbers(f[0])
		if len(n) < 2 || n[0] < 12 || n[0] == 12 && n[1] < 3 {
			return nil, resource.Plainly("Upgrade the primary to MariaDB 12.3 or later to use replication.", errors.New("the primary needs MariaDB 12.3 or later for replication"))
		}
	}
	major, err := replicaVersion(f[0])
	if err != nil {
		return nil, err
	}
	port, err := replicaPort(f[1])
	if err != nil {
		return nil, err
	}
	serverID, err := strconv.ParseUint(f[2], 10, 32)
	if err != nil {
		return nil, errors.New("the SQL primary did not report a server ID")
	}
	retention, err := strconv.ParseInt(f[5], 10, 64)
	if err != nil || retention < 0 {
		return nil, errors.New("the SQL primary did not report binary log retention")
	}
	sizeLimit, err := strconv.ParseInt(f[8], 10, 64)
	if err != nil || sizeLimit < 0 {
		return nil, errors.New("the SQL primary did not report its binary log size limit")
	}
	bounded := !replicaMaria(p) || sizeLimit > 0 && sizeLimit <= ReplicaBinlogBytes
	return &agentv1.PostgresReplicaResult{
		Major: major, Port: port, SourceServerId: uint32(serverID), CurrentRetention: &retention, BinlogSizeLimit: sizeLimit,
		ReplicationConfigured: serverID != 0 && f[3] == "1" && f[4] == "ON" && retention > 0 && retention <= ReplicaBinlogSeconds && f[7] == "1" && bounded,
	}, nil
}

func (r *ReplicaRuntime) checkTransactionalSeed(ctx context.Context, cid string) error {
	const where = " FROM information_schema.TABLES WHERE TABLE_TYPE='BASE TABLE' AND TABLE_SCHEMA NOT IN ('mysql','sys','information_schema','performance_schema') AND ENGINE <> 'InnoDB'"
	count, err := r.sqlReplicaQuery(ctx, cid, "SELECT COUNT(*)"+where)
	if err != nil || count == "0" {
		return err
	}
	names, err := r.sqlReplicaQuery(ctx, cid, "SELECT CONCAT(TABLE_SCHEMA,'.',TABLE_NAME)"+where+" ORDER BY TABLE_SCHEMA,TABLE_NAME LIMIT 3")
	if err != nil {
		return err
	}
	return fmt.Errorf("the primary has %s tables outside InnoDB, including %s. Convert them to InnoDB, then add the replica", count, strings.Join(strings.Fields(names), ", "))
}

func sqlObserver(slot string) string { return "dw_ob_" + strings.TrimPrefix(slot, "dw_rep_") }

func (r *ReplicaRuntime) sqlAuthorize(ctx context.Context, c *docker.Container, call *agentv1.PostgresReplicaCall) error {
	p := call.GetReplica()
	address := call.GetReplicaAddress()
	switch call.GetOperation() {
	case agentv1.PostgresReplicaCall_OPERATION_DEAUTHORIZE:
		// Only generated identifiers are accepted. A removed container need not
		// answer to release its account, and each placement has a separate login.
		if err := r.killSeedConnections(ctx, c.ID, p.GetSlot()); err != nil {
			return err
		}
		query := fmt.Sprintf("SELECT Host FROM mysql.user WHERE User = '%s'", p.GetSlot())
		out, err := r.sqlReplicaQuery(ctx, c.ID, query)
		if err != nil {
			return err
		}
		for host := range strings.SplitSeq(out, "\n") {
			if ip, err := netip.ParseAddr(host); err == nil && ip.Is4() {
				if _, err := r.sqlReplicaQuery(ctx, c.ID, fmt.Sprintf("SET SESSION sql_log_bin=0; DROP USER IF EXISTS '%s'@'%s'", p.GetSlot(), host)); err != nil {
					return err
				}
			}
		}
		return nil
	default:
		ip, err := netip.ParseAddr(address)
		if err != nil || !ip.Is4() || !ip.IsPrivate() {
			return errors.New("the SQL replica needs a private IPv4 address and a generated replication password")
		}
		user := fmt.Sprintf("'%s'@'%s'", p.GetSlot(), ip)
		if call.GetOperation() == agentv1.PostgresReplicaCall_OPERATION_FINISH_SEED {
			_, err := r.sqlReplicaQuery(ctx, c.ID, "SET SESSION sql_log_bin=0; REVOKE SELECT, SHOW VIEW, EVENT, TRIGGER, RELOAD, LOCK TABLES, REPLICATION CLIENT ON *.* FROM "+user)
			return err
		}
		if !pgreplica.ValidPassword(p.GetPassword()) {
			return errors.New("the SQL replica needs a generated replication password")
		}
		settings, err := r.sqlPrimaryStatus(ctx, c, p)
		if err != nil {
			return err
		}
		if !settings.GetReplicationConfigured() || settings.GetSourceServerId() != p.GetSourceServerId() || settings.GetCurrentRetention() > p.GetRetention() || replicaMaria(p) && p.GetBinlogSizeLimit() > 0 && settings.GetBinlogSizeLimit() > p.GetBinlogSizeLimit() {
			return errors.New("the primary did not load its reviewed GTID and retention settings. Check its database configuration")
		}
		if err := r.checkTransactionalSeed(ctx, c.ID); err != nil {
			return err
		}
		query := fmt.Sprintf(`SET SESSION sql_log_bin=0;
CREATE USER IF NOT EXISTS %[1]s IDENTIFIED BY '%[2]s';
ALTER USER %[1]s IDENTIFIED BY '%[2]s';
GRANT REPLICATION SLAVE, SELECT, SHOW VIEW, EVENT, TRIGGER, RELOAD, LOCK TABLES, REPLICATION CLIENT ON *.* TO %[1]s;`, user, p.GetPassword())
		_, err = r.sqlReplicaQuery(ctx, c.ID, query)
		return err
	}
}

// Each seed owns the generated account. Terminate its dump and gate
// sessions on failure, even if the target's Docker exec outlives the RPC.
func (r *ReplicaRuntime) killSeedConnections(ctx context.Context, cid, user string) error {
	out, err := r.sqlReplicaQuery(ctx, cid, fmt.Sprintf("SELECT ID FROM information_schema.PROCESSLIST WHERE USER = '%s'", user))
	if err != nil {
		return err
	}
	for _, id := range strings.Fields(out) {
		if _, err := strconv.ParseUint(id, 10, 64); err != nil {
			return err
		}
		if _, err := r.sqlReplicaQuery(ctx, cid, "KILL CONNECTION "+id); err != nil {
			active, check := r.sqlReplicaQuery(ctx, cid, "SELECT COUNT(*) FROM information_schema.PROCESSLIST WHERE ID="+id)
			if check != nil || active != "0" {
				return errors.Join(err, check)
			}
		}
	}
	return nil
}

const sqlReplicaSeed = `dir=/var/lib/mysql/.dockwell-replica
source=$1 port=$2 account=$3 engine=$4 lock_wait=$5 lock_hold=$6
mkdir -p "$dir"
chmod 700 "$dir"
test ! -f "$dir/ready" && test ! -f "$dir/imported" || exit 0
mkdir "$dir/seeding"
gate=
gate_id=
dump=
release_gate() {
  case "$gate_id" in ''|*[!0-9]*) return 1 ;; esac
  timeout 5s mariadb -h "$source" -P "$port" -u "$account" --connect-timeout=3 --skip-reconnect \
    -e "KILL CONNECTION $gate_id"
}
cleanup() {
  if [ -n "$gate" ]; then release_gate || :; kill "$gate" 2>/dev/null || :; wait "$gate" 2>/dev/null || :; fi
  if [ -n "$dump" ]; then kill "$dump" 2>/dev/null || :; wait "$dump" 2>/dev/null || :; fi
  rm -f "$dir/seed.sql" "$dir/users.sql" "$dir/healthcheck.sql" "$dir/gate" "$dir/root.new"
  rmdir "$dir/seeding"
}
trap cleanup EXIT
umask 077
IFS= read -r root
IFS= read -r replica
if [ "$engine" = mariadb ]; then
  cli=mariadb
  export MYSQL_PWD="$replica"
  # The separate short read lock aligns the nontransactional account export
  # with the data dump's transactional snapshot. The source bounds the wait
  # and releases the lock itself if the seed can no longer reach it.
  timeout "$((lock_wait + lock_hold + 4))s" mariadb -h "$source" -P "$port" -u "$account" -Ns --unbuffered --skip-reconnect \
    -e "SET SESSION lock_wait_timeout=$lock_wait, max_statement_time=$lock_wait; FLUSH TABLES WITH READ LOCK; SET SESSION max_statement_time=0; SELECT CONNECTION_ID(), @@global.gtid_current_pos; DO SLEEP($lock_hold); UNLOCK TABLES" > "$dir/gate" &
  gate=$!
  until read -r gate_id gate_pos < "$dir/gate"; do kill -0 "$gate"; sleep 0.1; done
  timeout 8s mariadb-dump -h "$source" -P "$port" -u "$account" \
    --system=users --insert-ignore --skip-dump-date > "$dir/users.sql"
  # A promoted standby retains Dockwell's metadata directory. MariaDB lists
  # it as a legacy schema but cannot select it.
  stdbuf -oL mariadb-dump -h "$source" -P "$port" -u "$account" \
    --all-databases --ignore-database=mysql --ignore-database='#mysql50#.dockwell-replica' \
    --single-transaction --master-data=2 --gtid --routines --events > "$dir/seed.sql" &
  dump=$!
  until grep -qm1 '^-- CHANGE MASTER TO MASTER_LOG_FILE=' "$dir/seed.sql"; do
    kill -0 "$gate"
    sleep 0.1
  done
  release_gate
  wait "$gate" 2>/dev/null || :
  gate=
  wait "$dump"
  dump=
  # The dump writes the GTID at the end, after its snapshot coordinate.
  pos=$(sed -n "s/^\(-- *\)\{0,1\}SET GLOBAL gtid_slave_pos *= *\('[0-9,-]*'\);$/\2/p" "$dir/seed.sql" | tail -n 1)
  test "$pos" = "'$gate_pos'"
else
  cli=mysql
  MYSQL_PWD="$replica" mysqldump -h "$source" -P "$port" -u "$account" --get-server-public-key \
    --all-databases --no-tablespaces --single-transaction --source-data=2 --set-gtid-purged=ON --routines --events --flush-privileges > "$dir/seed.sql"
fi
printf '%s' "$root" > "$dir/root.new"
mv "$dir/root.new" "$dir/root"
export MYSQL_PWD="$root"
# The image's bootstrap server also uses only its socket. Wait for PID 1 to
# be the engine so the image has finished setting up system accounts.
attempt=0
until grep -Eq '^(mysqld|mariadbd)$' /proc/1/comm && "$cli" -uroot -Ns -e 'SELECT 1' >/dev/null 2>&1; do
  attempt=$((attempt+1)); test "$attempt" -lt 90; sleep 1
done
if [ "$engine" = mariadb ]; then
  "$cli" -uroot -e 'RESET MASTER'
  # The source's GRANT statements can replace the image-generated password,
  # even when CREATE USER IF NOT EXISTS leaves the original account in place.
  if [ -s /var/lib/mysql/.my-healthcheck.cnf ]; then
    "$cli" -uroot -NBr -e "
      SELECT CONCAT('ALTER USER ', QUOTE(User), '@', QUOTE(Host),
                    ' IDENTIFIED VIA mysql_native_password USING ', QUOTE(authentication_string), ';')
      FROM mysql.user WHERE User='healthcheck' AND Host IN ('localhost','127.0.0.1','::1')
        AND plugin='mysql_native_password' AND authentication_string <> ''" > "$dir/healthcheck.sql"
  fi
  # Table-level grants refer to objects that must exist before MariaDB can
  # restore the source's accounts and privileges.
  "$cli" -uroot --init-command='SET SESSION sql_log_bin=0' < "$dir/seed.sql"
  "$cli" -uroot --init-command='SET SESSION sql_log_bin=0' < "$dir/users.sql"
  if [ -s "$dir/healthcheck.sql" ]; then
    "$cli" -uroot --init-command='SET SESSION sql_log_bin=0' < "$dir/healthcheck.sql"
  fi
  printf "SET GLOBAL gtid_slave_pos=%s;\n" "$pos" | "$cli" -uroot
else
  "$cli" -uroot -e 'RESET BINARY LOGS AND GTIDS' || "$cli" -uroot -e 'RESET MASTER'
  "$cli" -uroot < "$dir/seed.sql"
fi
touch "$dir/imported"`

func (r *ReplicaRuntime) sqlSeed(ctx context.Context, c *docker.Container, p *spec.PostgresReplica) error {
	_, err := r.replicaExec(ctx, c.ID, "root", []string{
		"sh", "-ceu", sqlReplicaSeed, "seed", p.GetPrimaryAddress(),
		strconv.FormatUint(uint64(p.GetPort()), 10), p.GetSlot(), strings.ToLower(pgreplica.Name(p.GetEngine())),
		strconv.Itoa(mariaReplicaLockWaitSeconds), strconv.Itoa(mariaReplicaLockHoldSeconds),
	}, p.GetSourcePassword()+"\n"+p.GetPassword()+"\n")
	if err != nil {
		return err
	}
	ready, err := r.replicaExec(ctx, c.ID, "root", []string{"sh", "-ceu", `if [ -f /var/lib/mysql/.dockwell-replica/ready ]; then printf ready; fi`}, "")
	if err != nil {
		return err
	}
	if ready != "ready" {
		if err := r.configureSQLSeed(ctx, c, p); err != nil {
			return err
		}
	}
	return r.startSQLSeed(ctx, c, p)
}

func (r *ReplicaRuntime) configureSQLSeed(ctx context.Context, c *docker.Container, p *spec.PostgresReplica) error {
	query := fmt.Sprintf(`SET SESSION sql_log_bin=0;
DROP USER IF EXISTS '%[4]s'@'%[5]s';
CREATE USER IF NOT EXISTS '%[1]s'@'%[2]s' IDENTIFIED BY '%[3]s';
ALTER USER '%[1]s'@'%[2]s' IDENTIFIED BY '%[3]s';`, sqlObserver(p.GetSlot()), p.GetPrimaryAddress(), p.GetPassword(), p.GetSlot(), p.GetReplicaAddress())
	if replicaMaria(p) {
		query += fmt.Sprintf(`
CHANGE MASTER TO MASTER_HOST='%s', MASTER_PORT=%d, MASTER_USER='%s', MASTER_PASSWORD='%s', MASTER_USE_GTID=slave_pos, MASTER_CONNECT_RETRY=2;`, p.GetPrimaryAddress(), p.GetPort(), p.GetSlot(), p.GetPassword())
	} else {
		query += fmt.Sprintf(`
CHANGE REPLICATION SOURCE TO SOURCE_HOST='%s', SOURCE_PORT=%d, SOURCE_USER='%s', SOURCE_PASSWORD='%s', SOURCE_AUTO_POSITION=1, GET_SOURCE_PUBLIC_KEY=1, SOURCE_CONNECT_RETRY=2;`, p.GetPrimaryAddress(), p.GetPort(), p.GetSlot(), p.GetPassword())
	}
	if _, err := r.sqlReplicaQuery(ctx, c.ID, query); err != nil {
		return err
	}
	_, err := r.replicaExec(ctx, c.ID, "root", []string{"sh", "-ceu", `touch /var/lib/mysql/.dockwell-replica/ready`}, "")
	return err
}

func (r *ReplicaRuntime) startSQLSeed(ctx context.Context, c *docker.Container, p *spec.PostgresReplica) error {
	local, err := r.sqlReplicaQuery(ctx, c.ID, `SELECT @@global.skip_networking`)
	if err != nil {
		return err
	}
	if local == "1" {
		if err := r.Client.RestartContainer(ctx, c.ID, 20*time.Second); err != nil {
			return err
		}
	}
	start, readOnly := "START REPLICA", "SET GLOBAL super_read_only=ON"
	if replicaMaria(p) {
		start, readOnly = "START SLAVE", "SET GLOBAL read_only=NO_LOCK_NO_ADMIN"
	}
	ready, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	for {
		local, err := r.sqlReplicaQuery(ready, c.ID, `SELECT @@global.skip_networking`)
		if err == nil && local == "0" {
			break
		}
		select {
		case <-ready.Done():
			return errors.Join(errors.New("the standby did not reopen with read-only networking"), err, ready.Err())
		case <-time.After(time.Second):
		}
	}
	var state agentv1.PostgresReplicaResult
	if err := r.sqlReplicaStatus(ctx, c, p, &state); err != nil {
		return err
	}
	if state.GetState() == "streaming" {
		return nil
	}
	_, err = r.sqlReplicaQuery(ctx, c.ID, readOnly+"; "+start)
	return err
}

func (r *ReplicaRuntime) sqlReplicationRow(ctx context.Context, c *docker.Container, p *spec.PostgresReplica) (map[string]string, error) {
	query := "SHOW REPLICA STATUS\\G"
	if replicaMaria(p) {
		query = "SHOW SLAVE STATUS\\G"
	}
	// MySQL's batch client hides field names in vertical output with -N.
	out, err := r.sqlReplicaQuery(ctx, c.ID, query, "--column-names")
	if err != nil {
		return nil, err
	}
	row := map[string]string{}
	var field string
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		key, value, ok := strings.Cut(line, ":")
		if ok && key != "" && !strings.ContainsAny(key, "- ,") {
			row[key] = strings.TrimSpace(value)
			field = key
		} else if (field == "Retrieved_Gtid_Set" || field == "Executed_Gtid_Set") && line != "" {
			row[field] += line
		}
	}
	return row, nil
}

func (r *ReplicaRuntime) sqlReplicaStatus(ctx context.Context, c *docker.Container, p *spec.PostgresReplica, res *agentv1.PostgresReplicaResult) error {
	row, err := r.sqlReplicationRow(ctx, c, p)
	if err != nil {
		return err
	}
	if len(row) == 0 {
		return nil
	}
	if replicaMaria(p) {
		res.InRecovery = row["Master_Host"] == p.GetPrimaryAddress()
		res.ReceivedLsn = row["Gtid_IO_Pos"]
		res.LagSeconds = nonnegativeReading(row["Seconds_Behind_Master"])
		if row["Slave_IO_Running"] == "Yes" && row["Slave_SQL_Running"] == "Yes" && res.InRecovery {
			res.State = "streaming"
		}
	} else {
		res.InRecovery = row["Source_Host"] == p.GetPrimaryAddress()
		res.ReceivedLsn = row["Retrieved_Gtid_Set"]
		res.LagSeconds = nonnegativeReading(row["Seconds_Behind_Source"])
		if row["Replica_IO_Running"] == "Yes" && row["Replica_SQL_Running"] == "Yes" && res.InRecovery {
			res.State = "streaming"
		}
	}
	if res.State != "streaming" && c.State.StartedAt.Before(time.Now().Add(time.Minute*-1)) {
		res.State = "broken"
	}
	return nil
}

var sqlWatermark = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[A-Za-z0-9_:,[:space:]-]*$`) })

// The global SQL read lock covers privileged clients as well. Keep its session
// open while the standby applies the exact GTID and the old container stops.
func (r *ReplicaRuntime) drainSQL(ctx context.Context, c *docker.Container, p *spec.PostgresReplica) (func(), error) {
	ip, err := netip.ParseAddr(p.GetReplicaAddress())
	if err != nil || !ip.Is4() || !ip.IsPrivate() || !pgreplica.ValidSlot(p.GetSlot()) || !pgreplica.ValidPassword(p.GetPassword()) {
		return nil, errors.New("the promotion has no reviewed standby address or replication credential")
	}
	lockCtx, cancelLock := context.WithTimeout(context.WithoutCancel(ctx), 105*time.Second)
	exit := make(chan error, 1)
	stdout, writer := io.Pipe()
	gtid := "@@global.gtid_executed"
	if replicaMaria(p) {
		gtid = "@@global.gtid_current_pos"
	}
	go func() {
		input := "SELECT CONNECTION_ID();\nFLUSH TABLES WITH READ LOCK;\nSELECT CONCAT('gtid=', REPLACE(REPLACE(" + gtid + ", CHAR(10), ''), CHAR(13), ''));\nDO SLEEP(90);\n"
		code, err := r.Client.ExecWith(lockCtx, c.ID, []string{"sh", "-ceu", sqlReplicaClient, "drain", "--unbuffered"}, docker.ExecOptions{User: "root"}, docker.Streams{Stdin: strings.NewReader(input), Stdout: writer})
		if err == nil && code != 0 {
			err = fmt.Errorf("the primary SQL write lock failed (exit %d)", code)
		}
		exit <- err
		_ = writer.CloseWithError(err)
	}()
	session := make(chan string, 1)
	position := make(chan string, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 1024), 1<<20)
		if scanner.Scan() {
			session <- scanner.Text()
		}
		close(session)
		if scanner.Scan() {
			position <- scanner.Text()
		}
		close(position)
	}()
	var connection string
	release := func() {
		defer cancelLock()
		defer stdout.Close()
		if _, err := strconv.ParseUint(connection, 10, 64); err == nil {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			_, _ = r.sqlReplicaQuery(cleanup, c.ID, "KILL "+connection)
		}
	}
	drain, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	select {
	case connection = <-session:
	case <-drain.Done():
		release()
		return nil, drain.Err()
	}
	var mark string
	select {
	case mark = <-position:
	case <-drain.Done():
		release()
		return nil, errors.Join(drain.Err(), resource.ErrPostgresDrainAborted)
	}
	watermark, ok := strings.CutPrefix(mark, "gtid=")
	if !ok || !sqlWatermark().MatchString(watermark) {
		release()
		return nil, errors.Join(errors.New("the primary did not report the locked GTID position"), resource.ErrPostgresDrainAborted)
	}
	wait := "SELECT WAIT_FOR_EXECUTED_GTID_SET('" + watermark + "', 20)"
	if replicaMaria(p) {
		wait = "SELECT IF(MASTER_GTID_WAIT('" + watermark + "', 20) < 0, 1, 0)"
	}
	got, err := r.replicaExec(drain, c.ID, "root", []string{"sh", "-ceu", `IFS= read -r MYSQL_PWD
export MYSQL_PWD
client=mysql
if command -v mariadb >/dev/null 2>&1; then client=mariadb; set -- "$1" "$2" "$3"; else set -- "$@" --get-server-public-key; fi
host=$1 port=$2 user=$3; shift 3
exec "$client" -h "$host" -P "$port" -u "$user" -N -B --connect-timeout=5 "$@"`, "drain", ip.String(), strconv.FormatUint(uint64(p.GetPort()), 10), sqlObserver(p.GetSlot())}, p.GetPassword()+"\n"+wait+";\n")
	if err != nil || got != "0" {
		release()
		return nil, errors.Join(errors.New("the standby did not apply the primary's final GTID. Check replication and review promotion again"), err, resource.ErrPostgresDrainAborted)
	}
	select {
	case err := <-exit:
		release()
		return nil, errors.Join(errors.New("the primary's SQL write lock ended before fencing"), err, resource.ErrPostgresDrainAborted)
	default:
		return release, nil
	}
}

// Stop the receiver before reading its last position. Leave the applier
// running until it reaches that position. A retry after RESET sees no channel.
func (r *ReplicaRuntime) drainSQLRelay(ctx context.Context, c *docker.Container, p *spec.PostgresReplica) error {
	drain, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	row, err := r.sqlReplicationRow(drain, c, p)
	if err != nil || len(row) == 0 {
		return err
	}
	stopIO, startSQL, running, field := "STOP REPLICA IO_THREAD", "START REPLICA SQL_THREAD", "Replica_SQL_Running", "Retrieved_Gtid_Set"
	executed := "SELECT @@global.gtid_executed"
	if replicaMaria(p) {
		stopIO, startSQL, running, field = "STOP SLAVE IO_THREAD", "START SLAVE SQL_THREAD", "Slave_SQL_Running", "Gtid_IO_Pos"
		executed = "SELECT @@global.gtid_slave_pos"
	}
	if _, err = r.sqlReplicaQuery(drain, c.ID, stopIO); err != nil {
		return err
	}
	row, err = r.sqlReplicationRow(drain, c, p)
	if err != nil {
		return err
	}
	gtids, ok := row[field]
	if !ok || !sqlWatermark().MatchString(gtids) {
		return errors.New("the standby did not report its received GTIDs. Check replication before retrying promotion")
	}
	if gtids == "" {
		return nil
	}
	if err := stoppedSQLApplier(row); err != nil {
		return err
	}
	if row[running] != "Yes" {
		if row[running] != "No" {
			return errors.New("the standby did not report its SQL applier state. Check replication and resume the promotion")
		}
		if _, err := r.sqlReplicaQuery(drain, c.ID, startSQL); err != nil {
			return errors.Join(errors.New("could not start the standby's SQL applier. The database is down until the replica finishes applying its relay logs. Check replication and resume the promotion"), err)
		}
	}
	before, err := r.sqlReplicaQuery(drain, c.ID, executed)
	if err != nil {
		return err
	}
	query := "SELECT WAIT_FOR_EXECUTED_GTID_SET('" + gtids + "', 25)"
	if replicaMaria(p) {
		query = "SELECT IF(COALESCE(MASTER_GTID_WAIT('" + gtids + "', 25), -1) < 0, 1, 0)"
	}
	applied, err := r.sqlReplicaQuery(drain, c.ID, query)
	if err == nil && applied == "0" {
		return nil
	}
	if (err != nil || applied != "1") && (!errors.Is(drain.Err(), context.DeadlineExceeded) || ctx.Err() != nil) {
		return errors.Join(errors.New("the standby could not confirm applying its received GTIDs. Check the replica"), err)
	}
	// Read again after the wait. A stopped or stalled applier must leave the
	// relay logs intact and surface its error instead of retrying indefinitely.
	check, cancelCheck := context.WithTimeout(ctx, 3*time.Second)
	defer cancelCheck()
	row, err = r.sqlReplicationRow(check, c, p)
	if err != nil {
		return errors.Join(errors.New("could not read the standby's SQL applier after waiting for relay logs. The database is down until the replica applies them. Check replication and resume the promotion"), err)
	}
	if err := stoppedSQLApplier(row); err != nil {
		return err
	}
	if row[running] != "Yes" {
		err := errors.New("the standby's SQL applier stopped. The database is down until the replica finishes applying its relay logs. Start the SQL applier and resume the promotion")
		return resource.PlainlyBecause(resource.ReasonReplicaApplierFailed, err.Error(), err)
	}
	after, err := r.sqlReplicaQuery(check, c.ID, executed)
	if err != nil {
		return fmt.Errorf("read the standby's executed GTIDs: %w", err)
	}
	if before != after {
		return resource.ErrReplicaRelayDrainPending
	}
	// GTIDs track commits. A worker executing a large transaction or waiting
	// on a metadata lock can be busy without committing in this interval.
	query = "SELECT EXISTS(SELECT 1 FROM performance_schema.replication_applier_status_by_worker WHERE CHANNEL_NAME='' AND SERVICE_STATE='ON' AND APPLYING_TRANSACTION <> '')"
	if replicaMaria(p) {
		query = "SELECT EXISTS(SELECT 1 FROM information_schema.PROCESSLIST WHERE COMMAND IN ('Slave_SQL', 'Slave_worker') AND COALESCE(STATE, '') NOT IN ('', 'Slave has read all relay log; waiting for more updates', 'Waiting for work from SQL thread', 'Waiting for the next event in relay log'))"
	}
	busy, err := r.sqlReplicaQuery(check, c.ID, query)
	if err != nil || (busy != "0" && busy != "1") {
		return errors.Join(errors.New("could not confirm whether the standby is applying a transaction. Check replication and resume the promotion"), err)
	}
	if busy == "1" {
		return resource.ErrReplicaRelayDrainPending
	}
	err = errors.New("the standby's SQL applier did not advance. The database is down until the replica finishes applying its relay logs. Check the SQL applier and resume the promotion")
	return resource.PlainlyBecause(resource.ReasonReplicaApplierStalled, err.Error(), err)
}

func stoppedSQLApplier(row map[string]string) error {
	if msg := row["Last_SQL_Error"]; msg != "" || (row["Last_SQL_Errno"] != "" && row["Last_SQL_Errno"] != "0") {
		err := fmt.Errorf("the standby's SQL applier stopped with error %s. The database is down until the replica finishes applying its relay logs. Fix the SQL error and resume the promotion", cmp.Or(msg, row["Last_SQL_Errno"]))
		return resource.PlainlyBecause(resource.ReasonReplicaApplierFailed, err.Error(), err)
	}
	return nil
}

func (r *ReplicaRuntime) promoteSQL(ctx context.Context, c *docker.Container, p *spec.PostgresReplica) error {
	ip, err := netip.ParseAddr(p.GetPrimaryAddress())
	if err != nil || !ip.Is4() || !ip.IsPrivate() {
		return errors.New("the promotion has no reviewed primary address")
	}
	status, readOnly, reset := "SHOW REPLICA STATUS", "SET GLOBAL super_read_only=OFF; SET GLOBAL read_only=OFF;", "STOP REPLICA; RESET REPLICA ALL;"
	if replicaMaria(p) {
		status, readOnly, reset = "SHOW SLAVE STATUS", "SET GLOBAL read_only=OFF;", "STOP SLAVE; RESET SLAVE ALL;"
	}
	out, err := r.sqlReplicaQuery(ctx, c.ID, status)
	if err != nil {
		return err
	}
	if out != "" {
		if _, err := r.sqlReplicaQuery(ctx, c.ID, reset); err != nil {
			return err
		}
	}
	target, err := netip.ParseAddr(p.GetReplicaAddress())
	if err != nil || !target.Is4() || !target.IsPrivate() {
		return errors.New("the promotion has no reviewed standby address")
	}
	query := readOnly + fmt.Sprintf("\nSET SESSION sql_log_bin=0; DROP USER IF EXISTS '%s'@'%s', '%s'@'%s';", sqlObserver(p.GetSlot()), ip, p.GetSlot(), target)
	_, err = r.sqlReplicaQuery(ctx, c.ID, query)
	return err
}
