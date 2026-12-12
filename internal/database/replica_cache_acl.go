// SPDX-License-Identifier: AGPL-3.0-only

package database

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/docker"
)

func (r *ReplicaRuntime) reconcileStandbyCacheACL(ctx context.Context, scope string, p *spec.PostgresReplica, acl *agentv1.ReplicaCacheACL) error {
	r.primary.Lock()
	defer r.primary.Unlock()
	c, err := r.standby(ctx, scope, p)
	if err != nil {
		return err
	}
	return r.reconcileReplicaCacheACL(ctx, scope, c, p, acl)
}

func (r *ReplicaRuntime) reconcileReplicaCacheACL(ctx context.Context, scope string, c *docker.Container, p *spec.PostgresReplica, acl *agentv1.ReplicaCacheACL) error {
	if !ReplicaCache(p.GetEngine()) || acl == nil {
		return errors.New("this replica operation needs a cache and its reviewed users")
	}
	var srv redisServer
	if r.Users != nil {
		r.Users.redisMu.Lock()
		defer r.Users.redisMu.Unlock()
	}
	if len(acl.GetUsers()) > 0 {
		if r.Users == nil {
			return errors.New("the agent cannot manage cache users")
		}
		e := Recognise(c.Config.Image)
		if e == nil || !e.KeyValue() {
			return errors.New("the standby is not a supported cache")
		}
		var err error
		srv, _, err = r.Users.redisInfo(ctx, c, e, false)
		if err != nil {
			return err
		}
	}
	out, err := r.keyValueQuery(ctx, c, p.GetPort(), "ACL LIST")
	if err != nil {
		return err
	}
	lines, managed, err := replicaCacheACLFile(out, acl, srv)
	if err != nil {
		return err
	}
	// Drop obsolete local records before ACL LOAD. The maintenance loop
	// rechecks those records under redisMu before restoring any user.
	if r.Users != nil {
		if err := r.Users.reconcileCachedACLRecords(scope, p, managed); err != nil {
			return err
		}
	}
	const script = `dir=/data/.dockwell-replica
umask 077
tool=redis-cli
command -v valkey-cli >/dev/null 2>&1 && tool=valkey-cli
export REDISCLI_AUTH="$(cat "$dir/root")"
cat > "$dir/users.new"
chown "$(stat -c '%u:%g' "$dir/root")" "$dir/users.new"
chmod 600 "$dir/users.new"
cp -p "$dir/users.acl" "$dir/users.previous"
mv "$dir/users.new" "$dir/users.acl"
if ! "$tool" -e --raw -p "$1" ACL LOAD; then
  mv "$dir/users.previous" "$dir/users.acl"
  exit 1
fi
rm -f "$dir/users.previous"`
	reply, err := r.replicaExec(ctx, c.ID, "root", []string{"sh", "-ceu", script, "reviewed-replica-acl", strconv.FormatUint(uint64(p.GetPort()), 10)}, lines)
	if err != nil || reply != "OK" {
		return errors.Join(errors.New("the standby did not load its reviewed ACL users. Check cache access before retrying"), err)
	}
	if r.Users != nil && len(managed) != 0 {
		current, err := r.keyValueQuery(ctx, c, p.GetPort(), "ACL LIST")
		if err != nil {
			return err
		}
		for line := range strings.SplitSeq(current, "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 3 && fields[0] == "user" && fields[2] == "on" {
				if user, ok := managed[fields[1]]; ok {
					user.Line = line
					managed[fields[1]] = user
				}
			}
		}
		for name := range managed {
			if managed[name].Line == "" {
				return fmt.Errorf("the standby did not confirm cache user %s after loading its ACL", name)
			}
		}
		return r.Users.reconcileCachedACLRecords(scope, p, managed)
	}
	return nil
}

// ACL LOAD applies the entire allowlist. Keep the authenticated administrator
// entry and derive all other entries from the exact managed password and rules.
func replicaCacheACLFile(current string, acl *agentv1.ReplicaCacheACL, srv redisServer) (string, map[string]given, error) {
	var lines strings.Builder
	for line := range strings.SplitSeq(current, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 4 && fields[0] == "user" && fields[1] == "default" && fields[2] == "on" {
			if !strings.Contains(line, " #") || slices.Contains(fields[3:], "nopass") {
				break
			}
			lines.WriteString(line)
			lines.WriteByte('\n')
			break
		}
	}
	if lines.Len() == 0 {
		return "", nil, errors.New("the standby did not confirm its administrator ACL")
	}
	managed := make(map[string]given, len(acl.GetUsers()))
	for _, user := range acl.GetUsers() {
		name, hash, prefix := user.GetName(), user.GetPasswordHash(), user.GetKeyPrefix()
		_, hashErr := hex.DecodeString(hash)
		if name == "default" || CheckSQLName("user", name) != nil || len(hash) != 64 || hashErr != nil ||
			prefix != "" && !KeyPrefix(prefix) {
			return "", nil, errors.New("a reviewed cache user has an invalid name, credential or key prefix")
		}
		if _, ok := managed[name]; ok {
			return "", nil, errors.New("the reviewed cache ACL lists a user more than once")
		}
		rules := redisRules(hash, user.GetShared(), prefix, srv)
		if user.GetReadOnly() {
			rules = redisReadOnlyRules(hash, prefix, srv)
		}
		fmt.Fprintf(&lines, "user %s %s\n", name, rules)
		managed[name] = given{Hash: hash, Redis: rules, MadeFor: srv, Shared: user.GetShared(), KeyPrefix: prefix, CacheReadOnly: user.GetReadOnly()}
	}
	return lines.String(), managed, nil
}

// reconcileCachedACLRecords updates the supervisor's copy of these rules.
func (d *UserDriver) reconcileCachedACLRecords(scope string, p *spec.PostgresReplica, users map[string]given) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	all, err := d.records()
	if err != nil {
		return err
	}
	changed := false
	for key := range all {
		old := all[key]
		slotMatches := old.CacheReplicaSlot == p.GetSlot() || p.GetPromoted() && old.CacheReplicaSlot == ""
		if old.Env != scope || old.Service != p.GetService() || !slotMatches {
			continue
		}
		user, ok := users[old.User]
		if !ok {
			changed = true
			delete(all, key)
			continue
		}
		// An entry without a confirmed ACL line is only used to keep the
		// existing record during the pass that removes obsolete users.
		if user.Line == "" {
			continue
		}
		changed = true
		old.Hash, old.Redis, old.Line, old.MadeFor = user.Hash, user.Redis, user.Line, user.MadeFor
		old.Shared, old.KeyPrefix, old.CacheReadOnly = user.Shared, user.KeyPrefix, user.CacheReadOnly
		all[key] = old
	}
	if !changed {
		return nil
	}
	return d.writeUserRecords(all)
}
