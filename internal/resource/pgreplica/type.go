// SPDX-License-Identifier: AGPL-3.0-only

// Package pgreplica describes a revisioned PostgreSQL standby.
package pgreplica

import (
	"errors"
	"net/netip"
	"regexp"
	"strings"
	"sync"

	"google.golang.org/protobuf/proto"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/resource"
)

// Kind identifies a revisioned PostgreSQL standby.
const Kind resource.Kind = "database.replica"

var (
	slotPattern     = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^dw_rep_[0-9a-f]{24}$`) })
	rolePattern     = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`) })
	passwordPattern = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[a-zA-Z0-9]{32}$`) })
)

// ValidSlot reports whether s is a generated physical slot name.
func ValidSlot(s string) bool { return slotPattern().MatchString(s) }

// ValidRole reports whether s is a supported PostgreSQL identifier.
func ValidRole(s string) bool { return len(s) <= 63 && rolePattern().MatchString(s) }

// ValidPassword reports whether s has the format of a generated replication password.
func ValidPassword(s string) bool { return passwordPattern().MatchString(s) }

// Type validates the standby specification held by the control plane.
type Type struct{}

// Kind returns the resource kind.
func (Type) Kind() resource.Kind { return Kind }

// Level places the standby in the primary database's environment.
func (Type) Level() resource.Level { return resource.LevelEnvironment }

// IDPrefix names the standby's resource ID prefix.
func (Type) IDPrefix() string { return "dbr" }

// New returns an empty PostgreSQL replica.
func (Type) New() proto.Message { return &spec.PostgresReplica{} }

// ReferenceKinds lists the kinds a standby can reference.
func (Type) ReferenceKinds() []resource.Kind { return []resource.Kind{"service"} }

// References returns the primary service the standby follows.
func (Type) References(m proto.Message) []resource.Reference {
	r := m.(*spec.PostgresReplica)
	if r.GetPromoted() {
		return nil
	}
	return []resource.Reference{{Kind: "service", Name: r.GetService(), Verb: "replicate", Apart: true}}
}

// Validate checks the standby placement, pinned image and replication credentials.
func (Type) Validate(m proto.Message) error {
	r := m.(*spec.PostgresReplica)
	if !ValidPassword(r.GetPassword()) {
		return errors.New("the database replica has no replication password")
	}
	if r.GetAutomaticFailover() && (r.GetFailoverGeneration() == 0 || len(r.GetFailoverLeaseKey()) != 32) {
		return errors.New("automatic failover requires a monotonic failover generation and 32-byte lease key")
	}
	return ValidatePlacement(r)
}

// ValidatePlacement checks the fields needed by the standby container.
func ValidatePlacement(r *spec.PostgresReplica) error {
	addr, err := netip.ParseAddr(r.GetPrimaryAddress())
	if err != nil || !addr.Is4() || !addr.IsPrivate() || r.GetPrimaryServer() == "" ||
		r.GetPrimaryServer() == r.GetServer() || r.GetServer() == "" || r.GetService() == "" ||
		r.GetDatabaseId() == "" || r.GetPrimaryContainer() == "" ||
		!strings.Contains(r.GetImage(), "@sha256:") || !SupportsMajor(r.GetEngine(), int(r.GetMajor())) ||
		r.GetPort() == 0 || r.GetPort() > 65535 || !ValidSlot(r.GetSlot()) ||
		!ValidRole(r.GetFirstUser()) {
		return errors.New("the database replica has incomplete placement or connection settings. Review a new replica plan")
	}
	return nil
}

// RemovalNeedsNewPlan explains why an old slot and reviewed WAL cap cannot be
// replayed safely once standby removal has started.
const RemovalNeedsNewPlan = "Removing a PostgreSQL replica releases its WAL slot. Add the replica again to review retention and seed a fresh standby"

// ActsElsewhere flags replication operations that undo cannot replay safely.
func (Type) ActsElsewhere(current, desired proto.Message) string {
	if p, ok := desired.(*spec.PostgresReplica); ok && p.GetPromoted() {
		return Name(p.GetEngine()) + " promotion makes a new writable primary. Rebuild the fenced server as a standby to switch back"
	}
	if p, ok := current.(*spec.PostgresReplica); ok && desired == nil && !p.GetPromoted() && p.GetEngine() == spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED {
		return RemovalNeedsNewPlan
	}
	if cur, ok := current.(*spec.PostgresReplica); ok {
		if next, ok := desired.(*spec.PostgresReplica); ok && (cur.GetAutomaticFailover() != next.GetAutomaticFailover() || cur.GetFailoverGeneration() != next.GetFailoverGeneration()) {
			return "Automatic failover uses monotonic generations. Change failover settings from Replicas instead of undoing"
		}
	}
	return ""
}

// Name gives the product name of a replica engine.
func Name(engine spec.ReplicaEngine) string {
	switch engine {
	case spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED:
		return "PostgreSQL"
	case spec.ReplicaEngine_REPLICA_ENGINE_MYSQL:
		return "MySQL"
	case spec.ReplicaEngine_REPLICA_ENGINE_MARIADB:
		return "MariaDB"
	case spec.ReplicaEngine_REPLICA_ENGINE_REDIS:
		return "Redis"
	case spec.ReplicaEngine_REPLICA_ENGINE_VALKEY:
		return "Valkey"
	default:
		return "database"
	}
}

// SupportsMajor checks the official image families supported by the replica runtime.
func SupportsMajor(engine spec.ReplicaEngine, major int) bool {
	switch engine {
	case spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED:
		return major >= 14 && major <= 18
	case spec.ReplicaEngine_REPLICA_ENGINE_MYSQL:
		return major == 8
	case spec.ReplicaEngine_REPLICA_ENGINE_MARIADB:
		return major == 12
	case spec.ReplicaEngine_REPLICA_ENGINE_REDIS:
		return major >= 6 && major <= 8
	case spec.ReplicaEngine_REPLICA_ENGINE_VALKEY:
		return major == 8 || major == 9
	default:
		return false
	}
}
