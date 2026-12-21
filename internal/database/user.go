// SPDX-License-Identifier: AGPL-3.0-only

package database

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // MariaDB's own password hash, which is what it compares
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/human"
	"github.com/dockwell/dockwell/internal/lazyre"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
	"github.com/dockwell/dockwell/internal/resource/variable"
)

// UserKind is a database and the user who owns it, in a database server a service
// runs (ADR 0038).
const UserKind resource.Kind = "database.user"

// passwordUse is what a user's spec calls the secret it uses.
const passwordUse = "PASSWORD"

// CacheUserPasswordBinding is the key used to deliver a managed cache login.
const CacheUserPasswordBinding = passwordUse

// UserDriver makes, changes and drops a database and its user, in the database
// server's own container, with its own tools. On the control plane, where it only
// reads and checks specs, it needs no client.
type UserDriver struct {
	Client *docker.Client
	// Dir keeps what each user was given, which nothing in a database says: its
	// service, database and secret, and that secret's revision.
	Dir string
	// Wait is how long making a user waits while its server starts, as a new one does
	// just after its container is made in the same change, and Every how often it asks
	// again. Zero means two minutes and a second.
	Wait, Every time.Duration
	// CopyWait bounds copying a database into a new user's: two hours unless set.
	CopyWait time.Duration
	mu       sync.Mutex
	// redisMu keeps a Redis user's step and putting users back after a restart from
	// crossing, so a user a step drops isn't put back.
	redisMu sync.Mutex
	// clickHouseMu serializes releasing and reclaiming a kept database.
	clickHouseMu sync.Mutex
}

var (
	_ resource.Driver   = (*UserDriver)(nil)
	_ resource.Binder   = (*UserDriver)(nil)
	_ resource.Referrer = (*UserDriver)(nil)
	_ resource.Judge    = (*UserDriver)(nil)
)

// Kind returns "database.user".
func (*UserDriver) Kind() resource.Kind { return UserKind }

// Level is the environment, as its service's.
func (*UserDriver) Level() resource.Level { return resource.LevelEnvironment }

// IDPrefix is "dbu".
func (*UserDriver) IDPrefix() string { return "dbu" }

// New returns an empty DatabaseUser.
func (*UserDriver) New() proto.Message { return &resourcev1.DatabaseUser{} }

// sqlName is a user's or a database's name: what every engine takes without
// quoting, and maxSQLName how long one gets. The length is checked apart from the
// form: a counted repetition, such as {0,31}, compiles to that many copies of what
// it repeats, which every agent pays for as it starts (ADR 0060).
var sqlName = lazyre.Regexp(`^[a-z][a-z0-9_]*$`)

const maxSQLName = 32

// CheckName takes a name PostgreSQL, MySQL and MariaDB all take as it is, and that
// no engine keeps for itself.
func (*UserDriver) CheckName(name string) error {
	if err := CheckSQLName("user", name); err != nil {
		return err
	}
	return checkKept(name, name)
}

// ReservedUser reports a user an engine keeps for itself, or its image makes first:
// Redis's default, PostgreSQL's postgres, MySQL's and MariaDB's root.
func ReservedUser(name string) bool {
	return name == "default" || name == "postgres" || name == "root"
}

// checkKept refuses a user, or a database, that its server keeps for itself, which an
// app's user never is (ADR 0084).
func checkKept(user, db string) error {
	switch {
	case ReservedUser(user):
		return fmt.Errorf("%s is a user its server keeps for itself, which an app's user never is. Choose another name", user)
	case SystemDatabase(db):
		return fmt.Errorf("%s is a database its server keeps for itself, which an app's user never owns. Choose another name", db)
	}
	return nil
}

// CheckSQLName says whether name is one a user or a database can take.
func CheckSQLName(what, name string) error {
	if len(name) > maxSQLName || !sqlName().MatchString(name) {
		return fmt.Errorf("%q isn't a valid %s name: use up to 32 lowercase letters, digits and underscores, starting with a letter, such as shop", name, what)
	}
	return nil
}

// Validate requires a service and a secret, and a database name any engine takes.
func (*UserDriver) Validate(spec proto.Message) error {
	u := spec.(*resourcev1.DatabaseUser)
	if err := resource.CheckLabel("service", u.GetService(), "db"); err != nil {
		return fmt.Errorf("a database user needs the service that runs its database server: %w", err)
	}
	if u.GetDatabaseName() != "" {
		if err := CheckSQLName("database", u.GetDatabaseName()); err != nil {
			return err
		}
		if SystemDatabase(u.GetDatabaseName()) {
			return fmt.Errorf("%s is a database its server keeps for itself, which an app's user never owns. Choose another name", u.GetDatabaseName())
		}
	}
	if p := u.GetKeyPrefix(); p != "" && !KeyPrefix(p) {
		return fmt.Errorf("%q isn't a key prefix Dockwell keeps a user to: use up to 64 letters, digits, _, -, . and :, such as %q", p, "shop:")
	}
	if u.GetCacheReadOnly() {
		if !u.GetShared() || u.GetTakenOn() || u.GetCopyFrom() != nil ||
			u.GetCacheReplicaSlot() != "" && !pgreplica.ValidSlot(u.GetCacheReplicaSlot()) {
			return errors.New("a read-only cache link needs a managed cache placement")
		}
	} else if u.GetCacheReplicaSlot() != "" {
		return errors.New("a cache replica only accepts read-only link users")
	}
	if err := variable.CheckName("secret", u.GetPassword()); err != nil {
		return fmt.Errorf("a database user needs the secret its password is in: %w", err)
	}
	// A user taken on is the server's own, which Dockwell neither makes, copies into,
	// nor sets rules for (ADR 0084, Connect a database).
	if u.GetTakenOn() {
		switch {
		case u.GetCopyFrom() != nil:
			return errors.New("a database user is the server's own (taken_on) or a copy Dockwell makes (copy_from), not both")
		case u.GetShared() || u.GetKeyPrefix() != "" || u.GetKeepsApart() || u.GetEndsApart():
			return errors.New("a database user taken on is the server's own, which Dockwell sets no rules for: take shared, key_prefix, keeps_apart and ends_apart away")
		}
	}
	if from := u.GetCopyFrom(); from != nil {
		switch {
		case SystemDatabase(from.GetDatabase()):
			return fmt.Errorf("%s is a database its server keeps for itself, which Dockwell never copies", from.GetDatabase())
		case !strings.HasPrefix(from.GetEnvironment(), "env_"):
			return errors.New("a database to copy names its environment by its ID, such as env_…")
		case resource.CheckLabel("service", from.GetService(), "db") != nil:
			return fmt.Errorf("a database to copy names the service that runs its server, such as db, not %q", from.GetService())
		}
		if err := CheckSQLName("database", from.GetDatabase()); err != nil {
			return err
		}
	}
	return nil
}

// Uses is the secret its password is in.
func (*UserDriver) Uses(spec proto.Message) []resource.Use {
	u := spec.(*resourcev1.DatabaseUser)
	return []resource.Use{{As: passwordUse, Kind: variable.SecretKind, Name: u.GetPassword(), Revision: int(u.GetRevisions()[passwordUse])}}
}

// Pin sets the revision of the secret it uses.
func (*UserDriver) Pin(spec proto.Message, revisions map[string]int) {
	u := spec.(*resourcev1.DatabaseUser)
	u.Revisions = nil
	if r, ok := revisions[passwordUse]; ok {
		u.Revisions = map[string]int64{passwordUse: int64(r)}
	}
}

// References names its service, which has to run where it's made, and which the
// user lives in: deleting both deletes the service first, and the user's step then
// only forgets it, so its database stays in the service's volume.
func (*UserDriver) References(spec proto.Message) []resource.Reference {
	return []resource.Reference{{Kind: "service", Name: spec.(*resourcev1.DatabaseUser).GetService(), Verb: "make it in", Apart: true, Inside: true}}
}

// ReferenceKinds is services.
func (*UserDriver) ReferenceKinds() []resource.Kind { return []resource.Kind{"service"} }

// Owned is the database a user owns: its spec's, or the user's own name.
func Owned(name string, u *resourcev1.DatabaseUser) string {
	if u.GetDatabaseName() != "" {
		return u.GetDatabaseName()
	}
	return name
}

// Plan judges a step without the server: a user is made, given a new password, or
// dropped with its database, which destroys what's in it.
func (*UserDriver) Plan(actual, desired proto.Message, changes []resource.Change) (resource.Decision, error) {
	switch {
	case actual == nil:
		return resource.Decision{Action: resource.ActionCreate}, nil
	case desired == nil:
		return resource.Decision{Action: resource.ActionDelete, Destroys: true}, nil
	}
	was, next := actual.(*resourcev1.DatabaseUser), desired.(*resourcev1.DatabaseUser)
	if was.GetCacheReadOnly() != next.GetCacheReadOnly() || was.GetCacheReadOnly() && was.GetKeyPrefix() != next.GetKeyPrefix() {
		return resource.Decision{}, errors.New("a read-only cache user's access cannot change. Review a new cache link")
	}
	for _, c := range changes {
		if c.Path == "service" || c.Path == "database_name" {
			return resource.Decision{}, errors.New("a database user's service and database can't change. Make another user, then delete this one")
		}
		if c.Path == "taken_on" {
			return resource.Decision{}, errors.New("a database user taken on stays the server's own, and one Dockwell made stays Dockwell's, so taken_on can't change. Make another user, then delete this one")
		}
		if strings.HasPrefix(c.Path, "copy_from") {
			return resource.Decision{}, errors.New("a database user is copied into once, as it's made, so what it's a copy of can't change. Make another user, then delete this one")
		}
	}
	return resource.Decision{Action: resource.ActionUpdate}, nil
}

// Judge plans, and for a new user, refuses one that's there already, which Dockwell
// didn't make.
func (d *UserDriver) Judge(ctx context.Context, ref resource.Ref, actual, desired proto.Message, changes []resource.Change) (resource.Decision, error) {
	dec, err := d.Plan(actual, desired, changes)
	if err == nil && dec.Action == resource.ActionDelete {
		// Taking a Redis user away deletes no key: what it wrote stays on the server.
		g, ok, rerr := d.recorded(ref)
		if rerr != nil {
			return resource.Decision{}, rerr
		}
		switch {
		case ok && g.Redis != "":
			dec.Destroys, dec.KeysLeft = false, g.KeyPrefix+"*"
		case ok && (g.TakenOn || g.ClickHouse):
			// ClickHouse removes only the user. A taken-on account also stays.
			dec.Destroys = false
			dec.Leaves = Owned(ref.Name, &resourcev1.DatabaseUser{DatabaseName: g.Database})
		case ok && !deletedHere(ctx, ref.Scope, g.Service):
			db := Owned(ref.Name, &resourcev1.DatabaseUser{DatabaseName: g.Database})
			if c, e, serr := d.server(ctx, ref, g.Service, g.CacheReplicaSlot); serr == nil && e.SQL() {
				if users, uerr := activeDatabaseUsers(ctx, d.Client, c, e, db); uerr == nil && len(users) > 0 {
					return resource.Decision{}, fmt.Errorf("%s on %s still has active connections from %s, so it can't be deleted while apps are connected. Stop or disconnect them first", db, g.Service, strings.Join(users, ", "))
				}
			}
		}
	}
	if err != nil || dec.Action != resource.ActionCreate {
		return dec, err
	}
	u := desired.(*resourcev1.DatabaseUser)
	if err := checkNames(ref.Name, Owned(ref.Name, u)); err != nil {
		return resource.Decision{}, err
	}
	// One Dockwell began to make and didn't finish is its own: applying finishes it.
	if _, ok, err := d.recorded(ref); err != nil || ok {
		return dec, err
	}
	c, e, err := d.server(ctx, ref, u.GetService(), u.GetCacheReplicaSlot())
	var gone noContainer
	switch {
	case errors.As(err, &gone) && madeHere(ctx, ref.Scope, u.GetService()):
		// Its server is made in this change too, so it has no users yet: the user is
		// made once the server is up (ADR 0084).
		return dec, nil
	case err != nil:
		return resource.Decision{}, err
	}
	if err := d.guard(ctx, c, e); err != nil {
		return resource.Decision{}, err
	}
	there, err := d.there(ctx, c, e, ref.Name, Owned(ref.Name, u))
	if err != nil {
		return resource.Decision{}, err
	}
	if e.ClickHouse() && (u.GetTakenOn() || u.GetCopyFrom() != nil) {
		return resource.Decision{}, errors.New("ClickHouse makes a new user for a database of its own. Leave out taking on or copying an existing database")
	}
	// One taken on is the server's own already, with its database, and isn't its
	// administrator, which applying checks again with its password (ADR 0084).
	if u.GetTakenOn() {
		switch {
		case !there.user:
			return resource.Decision{}, fmt.Errorf("%s has no user %s to take on. Pick one it has", u.GetService(), ref.Name)
		case there.owner == "":
			return resource.Decision{}, fmt.Errorf("%s has no database %s to take on. Pick one it has", u.GetService(), Owned(ref.Name, u))
		}
		if err := d.keptForAnother(ref, u); err != nil {
			return resource.Decision{}, err
		}
		r, err := d.reach(ctx, c, e, ref.Name, Owned(ref.Name, u))
		if err != nil {
			return resource.Decision{}, err
		}
		if err := r.refusal(ref.Name, u.GetService(), Owned(ref.Name, u)); err != nil {
			return resource.Decision{}, err
		}
		return dec, nil
	}
	switch {
	case there.user:
		return resource.Decision{}, fmt.Errorf("%s has a user %s already, which Dockwell didn't make. Choose another name", u.GetService(), ref.Name)
	case there.owner != "":
		if err := d.reuseDatabase(ctx, ref, u, e, there.databaseID); err != nil {
			return resource.Decision{}, err
		}
	}
	if undoes := resource.DeployOf(ctx).Undoes; undoes != "" && u.GetCopyFrom() == nil && e.SQL() && hasDeletedBackup(d.Dir, time.Now(), undoes, ref.Scope, u.GetService(), Owned(ref.Name, u)) {
		dec.Restores = true
	}
	return dec, nil
}

// server finds the running container of a database server, and its engine.
func (d *UserDriver) server(ctx context.Context, ref resource.Ref, service, slot string) (*docker.Container, *Engine, error) {
	if d.Client == nil {
		return nil, nil, errors.New("this agent can't reach Docker")
	}
	if slot != "" {
		c, err := d.Client.InspectContainer(ctx, slot)
		if docker.IsNotFound(err) {
			return nil, nil, noContainer(service)
		}
		if err != nil {
			return nil, nil, err
		}
		e := Recognise(c.Config.Image)
		if !c.State.Running || e == nil || !e.KeyValue() || !strings.HasPrefix(c.Config.Labels[replicaLabel], ref.Scope+"/") {
			return nil, nil, errors.New("the read-only link needs its running cache replica. Start the replica and review the link")
		}
		return c, e, nil
	}
	c, err := d.Client.ContainerOf(ctx, docker.Project(ref.Scope), service, 1)
	switch {
	case docker.IsNotFound(err):
		return nil, nil, noContainer(service)
	case err != nil:
		return nil, nil, err
	case c.State.Restarting:
		return nil, nil, fmt.Errorf("%s %w, and a database user is made in it. Try again once it runs", service, errRestarting)
	case !c.State.Running:
		return nil, nil, fmt.Errorf("%s isn't running, and a database user is made in it. Start it, then try again", service)
	}
	e := Recognise(c.Config.Image)
	if e == nil || !e.SQL() && !e.KeyValue() && !e.ClickHouse() && e.Kind != dockwellv1.DatabaseEngine_DATABASE_ENGINE_MONGODB {
		return nil, nil, fmt.Errorf("%s doesn't run PostgreSQL, MySQL, MariaDB, MongoDB, Redis, Valkey or ClickHouse from its official image, so Dockwell can't make users in it", service)
	}
	return c, e, nil
}

// guard refuses a server a user of an app's own would keep no one out of: a Redis or
// Valkey that asks no one for a password, or one too old for channel rules, and a
// MongoDB that runs without access control (ADR 0084).
func (d *UserDriver) guard(ctx context.Context, c *docker.Container, e *Engine) error {
	switch {
	case e.KeyValue():
		_, _, err := d.redisInfo(ctx, c, e, true)
		return err
	case e.ClickHouse():
		user := cmp.Or(envMap(c.Config.Env)[e.User], "default")
		_, verified := (Reader{Client: d.Client}).clickHousePasswordCheck(ctx, c, PortOf(e, c.Config.Cmd), user)
		if !verified {
			return errors.New("ClickHouse didn't confirm that its administrator requires a password, so an app user can't keep its data private. Set the administrator password and try again")
		}
		return (Reader{Client: d.Client}).RequireClickHouseSystemGrants(ctx, c.ID)
	case e.Kind == dockwellv1.DatabaseEngine_DATABASE_ENGINE_MONGODB:
		cmd, _ := e.reading(PortOf(e, c.Config.Cmd))
		said, err := Reader{Client: d.Client}.ask(ctx, c.ID, e, cmd, mongoOpen)
		if err != nil {
			return err
		}
		lines := strings.Split(strings.TrimSpace(string(said)), "\n")
		var out struct {
			Root         bool `json:"root"`
			Answering    bool `json:"answering"`
			Open         bool `json:"open"`
			Initializing bool `json:"initializing"`
		}
		if err := json.Unmarshal([]byte(lines[len(lines)-1]), &out); err != nil {
			return fmt.Errorf("can't read what %s said: %w", e.Name, err)
		}
		refused := fmt.Errorf("%s runs without access control, so every app on it reaches every other's data, and a user of its own keeps no one out. Give it a root user (MONGO_INITDB_ROOT_USERNAME and its password), then try again", e.Name)
		switch {
		case out.Initializing:
			// The server answering is the image's own first one, which it stops once
			// its root user is made: what's asked of it next could meet the gap before
			// the real one starts.
			return fmt.Errorf("%s is still making its root user: %w", e.Name, ErrStarting)
		case !out.Answering:
			return fmt.Errorf("%s isn't answering yet: %w", e.Name, ErrStarting)
		case !out.Root:
			return refused
		case out.Open:
			// The image makes its root user on a server it runs without access control
			// first, on its own address alone, then starts it again with it: one that
			// stays open is refused once making a user stops waiting.
			return fmt.Errorf("%w (%w)", refused, ErrStarting)
		}
	}
	return nil
}

// errRestarting is a database server's container that Docker is starting again.
var errRestarting = errors.New("is starting again")

// whileStarting runs f, and again while what it reaches says it's starting, within
// d.Wait: a new server takes connections a moment after its container runs, and
// PostgreSQL's image starts it twice on an empty volume. What's stopped fails at once.
func (d *UserDriver) whileStarting(ctx context.Context, f func() error) error {
	until := time.Now().Add(cmp.Or(d.Wait, 2*time.Minute))
	for {
		err := f()
		if err == nil || !errors.Is(err, ErrStarting) && !errors.Is(err, errRestarting) || !time.Now().Before(until) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(cmp.Or(d.Every, time.Second)):
		}
	}
}

// madeHere reports a service the change being planned makes on this server.
func madeHere(ctx context.Context, scope, service string) bool {
	return slices.ContainsFunc(resource.DesiredIn(ctx), func(d resource.Desired) bool {
		return d.Ref.Kind == "service" && d.Ref.Scope == scope && d.Ref.Name == service && d.Spec != nil
	})
}

// deletedHere reports a service the change being planned deletes on this server.
func deletedHere(ctx context.Context, scope, service string) bool {
	return slices.ContainsFunc(resource.DesiredIn(ctx), func(d resource.Desired) bool {
		return d.Ref.Kind == "service" && d.Ref.Scope == scope && d.Ref.Name == service && d.Spec == nil
	})
}

// noContainer is a database server whose container isn't on this server.
type noContainer string

func (n noContainer) Error() string {
	return string(n) + "'s container isn't on this server. Deploy it first"
}

// checkNames takes a user's and its database's names again where they go into SQL,
// whatever the control plane checked.
func checkNames(user, db string) error {
	if err := CheckSQLName("user", user); err != nil {
		return err
	}
	if err := CheckSQLName("database", db); err != nil {
		return err
	}
	return checkKept(user, db)
}

// KeyPrefix reports a prefix of keys a Redis user may keep to: 1 to 64 letters,
// digits, _, -, . and :, so no space, nor anything a pattern reads as more than
// itself. A loop, not a pattern: a counted repetition compiles to that many copies,
// which every agent pays for as it starts (ADR 0060).
func KeyPrefix(p string) bool {
	if p == "" || len(p) > 64 {
		return false
	}
	for i := range len(p) {
		if c := p[i]; !keyPrefixByte(c) {
			return false
		}
	}
	return true
}

// keyPrefixByte reports a byte a key prefix may hold.
func keyPrefixByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '.' || c == ':' || c == '-'
}

// found is what a database server has of a user and its database.
type found struct {
	user       bool
	owner      string // the database's owner, or "" with no such database
	databaseID string // the identity ClickHouse keeps on the data
}

// there reads whether a database server has a user and a database.
func (d *UserDriver) there(ctx context.Context, c *docker.Container, e *Engine, user, db string) (found, error) {
	if err := checkNames(user, db); err != nil {
		return found{}, err
	}
	if e.KeyValue() {
		has, err := d.redisHas(ctx, c, e, user)
		if err != nil || !has {
			return found{}, err
		}
		return found{user: true, owner: user}, nil
	}
	var sql string
	switch e.Kind {
	case dockwellv1.DatabaseEngine_DATABASE_ENGINE_MONGODB:
		sql = mongoThere(user, db)
	case dockwellv1.DatabaseEngine_DATABASE_ENGINE_CLICKHOUSE:
		sql = fmt.Sprintf("SELECT 'u', count() FROM system.users WHERE name = '%s';\nSELECT 'd', toString(uuid) FROM system.databases WHERE name = '%s';\n", user, db)
	case dockwellv1.DatabaseEngine_DATABASE_ENGINE_POSTGRESQL:
		sql = fmt.Sprintf(`SELECT json_build_object('user', EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '%s'), 'owner', coalesce((SELECT pg_get_userbyid(datdba) FROM pg_database WHERE datname = '%s'), ''));`, user, db)
	default:
		sql = fmt.Sprintf("SELECT 'u', COUNT(*) FROM mysql.user WHERE User = '%s';\nSELECT 'd', COUNT(*) FROM information_schema.SCHEMATA WHERE SCHEMA_NAME = '%s';\n", user, db)
	}
	cmd, _ := e.reading(PortOf(e, c.Config.Cmd))
	said, err := Reader{Client: d.Client}.ask(ctx, c.ID, e, e.WithPasswordFile(cmd, c.Config.Env), sql)
	if err != nil {
		return found{}, err
	}
	var f found
	if e.Kind == dockwellv1.DatabaseEngine_DATABASE_ENGINE_POSTGRESQL || e.Kind == dockwellv1.DatabaseEngine_DATABASE_ENGINE_MONGODB {
		var out struct {
			User  bool   `json:"user"`
			Owner string `json:"owner"`
		}
		// mongosh can print a warning first: what it found is its last line.
		lines := strings.Split(strings.TrimSpace(string(said)), "\n")
		if err := json.Unmarshal([]byte(lines[len(lines)-1]), &out); err != nil {
			return found{}, fmt.Errorf("can't read what %s said: %w", e.Name, err)
		}
		return found{user: out.User, owner: out.Owner}, nil
	}
	for _, line := range strings.Split(strings.TrimSpace(string(said)), "\n") {
		fields := strings.Split(line, "\t")
		if len(fields) == 2 && fields[1] != "0" {
			switch fields[0] {
			case "u":
				f.user = true
			case "d":
				f.owner = user
				if e.ClickHouse() {
					f.databaseID = fields[1]
				}
			}
		}
	}
	return f, nil
}

// given is what a user was given, which the agent keeps beside its other state.
type given struct {
	CacheReadOnly    bool   `json:"cache_read_only,omitempty"`
	CacheReplicaSlot string `json:"cache_replica_slot,omitempty"`
	Service          string `json:"service"`
	Database         string `json:"database"`
	// Uses names the secret the password is in, never the password.
	Uses     string `json:"uses"`
	Revision int64  `json:"revision"`
	// CopiedFrom is the database it was made as a copy of, as its spec says, by
	// environment, service and database, kept once the copy is whole.
	CopiedFrom []string `json:"copied_from,omitempty"`
	// Shared says it's a user of a Redis or Valkey other apps share (DatabaseUser.shared),
	// and Env, User and Redis, for one of those, its environment, its name, and the
	// rules it was given, with its password's hash, which the agent gives it again
	// on a server that started again without it.
	Shared bool `json:"shared,omitempty"`
	// KeyPrefix is the prefix of the keys a Redis or Valkey user keeps to, Hash its
	// password's SHA-256, and MadeFor what the server said of itself when its rules
	// were made: the agent makes them again when it says otherwise.
	KeyPrefix string      `json:"key_prefix,omitempty"`
	Hash      string      `json:"hash,omitempty"`
	MadeFor   redisServer `json:"made_for,omitzero"`
	// KeepsApart is what its plan said of the server (DatabaseUser.keeps_apart), and
	// Line its line of ACL LIST as the server had it once the agent set it, which
	// tells a change made by hand since.
	KeepsApart bool   `json:"keeps_apart,omitempty"`
	Line       string `json:"line,omitempty"`
	// EndsApart is what its plan said of it (DatabaseUser.ends_apart).
	EndsApart           bool   `json:"ends_apart,omitempty"`
	Env                 string `json:"env,omitempty"`
	User                string `json:"user,omitempty"`
	Redis               string `json:"redis,omitempty"`
	EndsSessionsPending bool   `json:"ends_sessions_pending,omitempty"`
	// Copying says a step began copying a database into it and didn't finish: what
	// the database holds is part of a copy, which reads as no user, so applying again
	// empties it and copies it whole.
	Copying bool `json:"copying,omitempty"`
	// TakenOn says the user and its database were the server's already, and Dockwell
	// took them on (DatabaseUser.taken_on): it never made them, and deleting the user
	// only forgets it.
	TakenOn bool `json:"taken_on,omitempty"`
	// Removing a ClickHouse user keeps its database.
	ClickHouse bool   `json:"clickhouse,omitempty"`
	DatabaseID string `json:"database_id,omitempty"`
}

func (d *UserDriver) recordPath() string { return filepath.Join(d.Dir, "database-users.json") }

func (d *UserDriver) records() (map[string]given, error) {
	out := map[string]given{}
	b, err := os.ReadFile(d.recordPath())
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("can't read %s: %w", d.recordPath(), err)
	}
	return out, nil
}

func (d *UserDriver) record(ref resource.Ref, g *given) error {
	return d.recordKey(ref.String(), g)
}

// isOrAre and itsOrTheir agree with how many names there are.
func isOrAre(names []string) string {
	if len(names) == 1 {
		return "is"
	}
	return "are"
}

// notOurs are the users a server has that can sign in, but the one being made, that
// this agent didn't make there with a key prefix: by its record, users of service in
// the environment of ref.
func (d *UserDriver) notOurs(users map[string]string, ref resource.Ref, service string) ([]string, error) {
	d.mu.Lock()
	all, err := d.records()
	d.mu.Unlock()
	if err != nil {
		return nil, err
	}
	// One of the agent's own that the server has otherwise than the agent left it,
	// changed or made anew by hand, is no longer its own.
	// A read-only link carried over at promotion still needs a prefix to count.
	ours := map[string]bool{}
	for key := range all {
		if g := all[key]; g.Env == ref.Scope && g.Service == service && g.KeyPrefix != "" && g.Redis != "" && (g.Line == "" || users[g.User] == g.Line) {
			ours[g.User] = true
		}
	}
	var out []string
	for _, name := range slices.Sorted(maps.Keys(users)) {
		if name != ref.Name && !ours[name] {
			out = append(out, name)
		}
	}
	return out, nil
}

// keptApart are the users this agent made with a key prefix on service, in the
// environment of ref, whose plans said the apps on it keep to their own keys.
func (d *UserDriver) keptApart(ref resource.Ref, service string) ([]string, error) {
	d.mu.Lock()
	all, err := d.records()
	d.mu.Unlock()
	if err != nil {
		return nil, err
	}
	var out []string
	for key := range all {
		if g := all[key]; g.Env == ref.Scope && g.Service == service && g.KeyPrefix != "" && g.KeepsApart && g.User != ref.Name {
			out = append(out, g.User)
		}
	}
	slices.Sort(out)
	return out, nil
}

// doOrDoes agrees with how many names there are.
func doOrDoes(names []string) string {
	if len(names) == 1 {
		return "does"
	}
	return "do"
}

func itsOrTheir(names []string) string {
	if len(names) == 1 {
		return "its"
	}
	return "their"
}

// recordKey keeps what a user was given, by its key, or forgets it with nil.
func (d *UserDriver) recordKey(key string, g *given) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	all, err := d.records()
	if err != nil {
		return err
	}
	if g == nil {
		delete(all, key)
	} else {
		all[key] = *g
	}
	return d.writeUserRecords(all)
}

func (d *UserDriver) writeUserRecords(all map[string]given) error {
	b, err := json.Marshal(all)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(d.Dir, 0o700); err != nil {
		return err
	}
	tmp := d.recordPath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, d.recordPath())
}

func (d *UserDriver) recorded(ref resource.Ref) (given, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	all, err := d.records()
	if err != nil {
		return given{}, false, err
	}
	g, ok := all[ref.String()]
	return g, ok, nil
}

// Observe reads a user as what it was given, while its database server has it and
// its database. One dropped by hand reads as gone, and so does one a step began to
// make and didn't finish, which applying again finishes.
func (d *UserDriver) Observe(ctx context.Context, ref resource.Ref) (proto.Message, error) {
	g, ok, err := d.recorded(ref)
	if err != nil || !ok || g.Copying {
		return nil, err
	}
	out := &resourcev1.DatabaseUser{Service: g.Service, DatabaseName: g.Database, Password: g.Uses, Shared: g.Shared, KeyPrefix: g.KeyPrefix, KeepsApart: g.KeepsApart, EndsApart: g.EndsApart, TakenOn: g.TakenOn, CacheReadOnly: g.CacheReadOnly, CacheReplicaSlot: g.CacheReplicaSlot}
	if c := g.CopiedFrom; len(c) == 3 {
		out.CopyFrom = &resourcev1.DatabaseCopy{Environment: c[0], Service: c[1], Database: c[2]}
	}
	if g.Revision > 0 {
		out.Revisions = map[string]int64{passwordUse: g.Revision}
	}
	c, e, err := d.server(ctx, ref, g.Service, g.CacheReplicaSlot)
	if err != nil {
		// What can't be read is as it was given: a server that's stopped hasn't lost it.
		return out, nil //nolint:nilerr // a stopped server reads as it was left
	}
	f, err := d.there(ctx, c, e, ref.Name, Owned(ref.Name, out))
	if err != nil {
		return nil, err
	}
	if !f.user || f.owner == "" {
		return nil, nil
	}
	// A PostgreSQL user that can't make things in its database's public schema reads
	// as not given its password, so the next plan gives it anew, which puts that right.
	// One taken on keeps the rights the server gave it.
	if e.Kind == dockwellv1.DatabaseEngine_DATABASE_ENGINE_POSTGRESQL && !g.TakenOn {
		cant, err := d.cantMake(ctx, c, e, ref.Name, Owned(ref.Name, out))
		if err != nil {
			return nil, err
		}
		if cant {
			out.Revisions = nil
		}
	}
	// One taken on that has come to reach past its database since, or lost its rights
	// in it, by a grant made by hand, reads as drift: the next plan takes it on again,
	// which refuses it, saying why (ADR 0084).
	if g.TakenOn && e.SQL() {
		r, err := d.reach(ctx, c, e, ref.Name, Owned(ref.Name, out))
		if err != nil {
			return nil, err
		}
		if r.refusal(ref.Name, g.Service, Owned(ref.Name, out)) != nil {
			out.Revisions = nil
		}
	}
	return out, nil
}

// cantMake reports a PostgreSQL user that can't make things in its database's public
// schema, as one made on a server before 15, or upgraded from one, has it.
func (d *UserDriver) cantMake(ctx context.Context, c *docker.Container, e *Engine, user, db string) (bool, error) {
	if err := checkNames(user, db); err != nil {
		return false, err
	}
	cmd, _ := e.reading(PortOf(e, c.Config.Cmd))
	said, err := Reader{Client: d.Client}.ask(ctx, c.ID, e, cmd, "\\connect "+pgName(db)+"\nSELECT "+pgCantMake(user)+";\n")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(string(said)) == "t", nil
}

// Apply makes a user and its database, gives it its password anew, or drops both.
func (d *UserDriver) Apply(ctx context.Context, step resource.Step, desired proto.Message) error {
	ref := step.Ref
	if desired == nil {
		return d.drop(ctx, ref)
	}
	u := desired.(*resourcev1.DatabaseUser)
	db := Owned(ref.Name, u)
	if err := checkNames(ref.Name, db); err != nil {
		return err
	}
	password := resource.ValuesFrom(ctx)[passwordUse]
	if password == "" {
		return fmt.Errorf("no password came for %s from its secret %s. Update this server's agent to the control plane's version", ref.Name, u.GetPassword())
	}
	var c *docker.Container
	var e *Engine
	err := d.whileStarting(ctx, func() error {
		var err error
		c, e, err = d.server(ctx, ref, u.GetService(), u.GetCacheReplicaSlot())
		return err
	})
	if err != nil {
		return err
	}
	if e.ClickHouse() {
		d.clickHouseMu.Lock()
		defer d.clickHouseMu.Unlock()
	}
	create := step.Action == resource.ActionCreate
	if create {
		// A server that keeps no one out gets no user that would say it does.
		if err := d.whileStarting(ctx, func() error { return d.guard(ctx, c, e) }); err != nil {
			return err
		}
	}
	if e.ClickHouse() && (u.GetTakenOn() || u.GetCopyFrom() != nil) {
		return errors.New("ClickHouse makes a new user for a database of its own. Leave out taking on or copying an existing database")
	}
	if u.GetTakenOn() {
		return d.takeOn(ctx, ref, u, db, password, c, e)
	}
	if u.GetCacheReadOnly() && !e.KeyValue() {
		return errors.New("a read-only cache link requires Redis or Valkey")
	}
	if e.KeyValue() {
		// An ACL user, kept with its rules, so the agent puts it back after a restart.
		// A user of its own keeps no one out where any user asks no password, made now
		// or given its password anew; and where the plan said apps on it keep to their
		// own keys, none but the default may reach past a prefix of its own by now.
		var srv redisServer
		var users map[string]string
		if err := d.whileStarting(ctx, func() error {
			var err error
			srv, users, err = d.redisInfo(ctx, c, e, true)
			return err
		}); err != nil {
			return err
		}
		moved := resource.FleetCacheStageOf(ctx).Users
		// A fleet move restores the exact rules of its reviewed users, including
		// users already present in a copied ACL file. Each is reset before cutover.
		peerOfMove := func(name string) bool { return slices.Contains(moved, name) }
		if u.GetKeepsApart() && u.GetCacheReplicaSlot() == "" {
			if strangers, err := d.notOurs(users, ref, u.GetService()); err != nil {
				return err
			} else if strangers = slices.DeleteFunc(strangers, peerOfMove); len(strangers) > 0 {
				return fmt.Errorf("the plan said apps on %s keep to their own keys, and %s %s there now, which Dockwell didn't make with a prefix of %s own, so nothing changed. Plan it again, which says its apps can read and change each other's data",
					u.GetService(), human.List(strangers), isOrAre(strangers), itsOrTheir(strangers))
			}
		}
		// One that keeps to no prefix ends what keeps the apps on a server apart: only
		// where its plan said so, as it named whose (ADR 0084).
		if create && u.GetShared() && u.GetKeyPrefix() == "" && !u.GetEndsApart() {
			if apart, err := d.keptApart(ref, u.GetService()); err != nil {
				return err
			} else if apart = slices.DeleteFunc(apart, peerOfMove); len(apart) > 0 {
				return fmt.Errorf("apps on %s keep to their own keys since this was planned, as %s %s, and %s keeps no prefix, so nothing changed. Plan it again, which says whose data it would reach",
					u.GetService(), human.List(apart), doOrDoes(apart), ref.Name)
			}
		}
		hash := redisHash(password)
		g := &given{
			Service: u.GetService(), Uses: u.GetPassword(), Revision: u.GetRevisions()[passwordUse], Shared: u.GetShared(), KeyPrefix: u.GetKeyPrefix(),
			Env: ref.Scope, User: ref.Name, Hash: hash, MadeFor: srv, Redis: redisRules(hash, u.GetShared(), u.GetKeyPrefix(), srv), KeepsApart: u.GetKeepsApart(), EndsApart: u.GetEndsApart(),
		}
		if u.GetCacheReadOnly() {
			g.CacheReadOnly, g.CacheReplicaSlot = true, u.GetCacheReplicaSlot()
			g.Redis = redisReadOnlyRules(hash, u.GetKeyPrefix(), srv)
		}
		d.redisMu.Lock()
		defer d.redisMu.Unlock()
		if u.GetEndsSessions() && !create {
			before, _, err := d.recorded(ref)
			if err != nil {
				return err
			}
			g.EndsSessionsPending = before.Hash != g.Hash || before.EndsSessionsPending
		}
		if err := d.whileStarting(ctx, func() error { return d.redisSet(ctx, c, e, ref.Name, g.Redis) }); err != nil {
			return err
		}
		// As the server has it, so a change made by hand since tells.
		line, err := d.redisLine(ctx, c, e, ref.Name)
		if err != nil {
			return err
		}
		g.Line = line
		if err := d.record(ref, g); err != nil {
			return err
		}
		if g.EndsSessionsPending {
			// Keep both the replacement rules and the need to end sessions. A
			// retry must still disconnect clients if the first attempt failed.
			if err := d.whileStarting(ctx, func() error {
				_, err := d.redisAsk(ctx, c, e, "CLIENT KILL USER "+ref.Name+"\n")
				return err
			}); err != nil {
				return err
			}
			g.EndsSessionsPending = false
			return d.record(ref, g)
		}
		return nil
	}
	sql, err := e.make(ref.Name, db, password, create)
	if err != nil {
		return fmt.Errorf("can't give %s the password in %s: %w", ref.Name, u.GetPassword(), err)
	}
	g := &given{
		Service: u.GetService(), Database: u.GetDatabaseName(), Uses: u.GetPassword(),
		Revision: u.GetRevisions()[passwordUse], ClickHouse: e.ClickHouse(),
	}
	if u.GetEndsSessions() && !create {
		before, found, err := d.recorded(ref)
		if err != nil {
			return err
		}
		if !found || before.Uses != g.Uses || before.Revision != g.Revision {
			sql += e.endSessions(ref.Name)
		}
	}
	from := u.GetCopyFrom()
	if create {
		before, began, err := d.recorded(ref)
		if err != nil {
			return err
		}
		if e.ClickHouse() && !began {
			var f found
			err := d.whileStarting(ctx, func() (err error) {
				f, err = d.there(ctx, c, e, ref.Name, db)
				return err
			})
			if err != nil {
				return err
			}
			if f.user {
				return fmt.Errorf("ClickHouse already has the user %s, so nothing was changed. Choose a new name and review the plan again", ref.Name)
			}
			if f.owner != "" {
				if err := d.reuseDatabase(ctx, ref, u, e, f.databaseID); err != nil {
					return err
				}
			}
		}
		if began && before.Copying {
			// An earlier run left part of a copy in the database it made: that goes, and
			// the copy starts over into an empty one.
			if err := d.whileStarting(ctx, func() error { return d.run(ctx, c, e, e.drop(ref.Name, db)) }); err != nil {
				return fmt.Errorf("can't empty %s of the copy an earlier run left part of: %w", db, err)
			}
		}
		// Kept first, so a step that fails halfway leaves a user Dockwell knows it
		// began: applying again finishes it, and deleting it drops what was made. Its
		// copy is kept as begun until it's whole.
		begun := *g
		begun.Copying = from != nil
		if err := d.record(ref, &begun); err != nil {
			return err
		}
	}
	if err := d.whileStarting(ctx, func() error { return d.run(ctx, c, e, sql) }); err != nil {
		return err
	}
	if create {
		// A server that took the SQL and made nothing fails the step, whatever it said.
		// It's asked while it starts too: PostgreSQL's image stops the server that took
		// it and starts the real one on an empty volume.
		var f found
		err := d.whileStarting(ctx, func() (err error) {
			f, err = d.there(ctx, c, e, ref.Name, db)
			return err
		})
		switch {
		case err != nil:
			return fmt.Errorf("can't read back whether %s has the user %s: %w", u.GetService(), ref.Name, err)
		case !f.user:
			return fmt.Errorf("%s took the SQL that makes the user %s without an error, and has no such user. Check its logs on this server, then try again", e.Name, ref.Name)
		case f.owner == "":
			return fmt.Errorf("%s took the SQL that makes the database %s without an error, and has no such database. Check its logs on this server, then try again", e.Name, db)
		}
		// A database to copy goes into the one just made, empty; one that can't be
		// copied takes the user and database away again, so the step leaves nothing.
		if from != nil {
			if err := d.copyInto(ctx, c, e, ref.Name, db, password, from); err != nil {
				if derr := d.run(context.WithoutCancel(ctx), c, e, e.drop(ref.Name, db)); derr == nil {
					_ = d.record(ref, nil)
				}
				return err
			}
			g.CopiedFrom = []string{from.GetEnvironment(), from.GetService(), from.GetDatabase()}
		} else if e.SQL() && step.Restores {
			// Undo of a delete brings back the backup taken just before DROP for that change.
			if err := restoreDeletedBackup(ctx, d.Client, d.Dir, time.Now(), resource.DeployOf(ctx).Undoes, c, e, ref.Scope, u.GetService(), db, ref.Name, password); err != nil {
				if derr := d.run(context.WithoutCancel(ctx), c, e, e.drop(ref.Name, db)); derr == nil {
					_ = d.record(ref, nil)
				}
				return err
			}
		}
	} else if from != nil {
		// A copy is made once, with the user, and what it came from can't change.
		g.CopiedFrom = []string{from.GetEnvironment(), from.GetService(), from.GetDatabase()}
	}
	if create && e.ClickHouse() {
		if err := d.record(ref, g); err != nil {
			return err
		}
		return d.recordKey(clickHouseKeptKey(ref, u.GetService(), db), nil)
	}
	return d.record(ref, g)
}

// takeOn takes on a user and its database that the server has already, as Connect
// a database does for an app that signs in as them (ADR 0084): it checks they're
// there, that the user isn't the server's administrator, which reaches every other
// app's data, and that it signs in with the password from another host, and keeps
// it as taken on. It makes nothing, changes no right, and sets no password.
func (d *UserDriver) takeOn(ctx context.Context, ref resource.Ref, u *resourcev1.DatabaseUser, db, password string, c *docker.Container, e *Engine) error {
	if signsInAs[e.Kind] == nil {
		return fmt.Errorf("a %s user can't be taken on yet, so nothing changed. Connect a new database instead, which makes a user of the app's own", e.Name)
	}
	var f found
	if err := d.whileStarting(ctx, func() (err error) {
		f, err = d.there(ctx, c, e, ref.Name, db)
		return err
	}); err != nil {
		return err
	}
	switch {
	case !f.user:
		return fmt.Errorf("%s has no user %s, so there's nothing to take on. Pick a user it has, or connect a new database", u.GetService(), ref.Name)
	case f.owner == "":
		return fmt.Errorf("%s has no database %s, so there's nothing to take on. Pick a database it has, or connect a new one", u.GetService(), db)
	}
	if err := d.keptForAnother(ref, u); err != nil {
		return err
	}
	if r, err := d.reach(ctx, c, e, ref.Name, db); err != nil {
		return err
	} else if err := r.refusal(ref.Name, u.GetService(), db); err != nil {
		return err
	}
	ok, said, err := Loader{Client: d.Client}.SignsIn(ctx, Load{To: c, Engine: e, User: ref.Name, Password: password, Database: db})
	switch {
	case err != nil:
		return err
	case !ok:
		return fmt.Errorf("%s doesn't sign in to %s with the password in %s, so it isn't taken on: %s. Set the secret to its password, then try again", ref.Name, db, u.GetPassword(), cmp.Or(said, "the server refused it"))
	}
	return d.record(ref, &given{Service: u.GetService(), Database: u.GetDatabaseName(), Uses: u.GetPassword(), Revision: u.GetRevisions()[passwordUse], TakenOn: true})
}

// rights is what a user reaches on its server: anything past its own database, as an
// administrator does, and rights in its own database.
type rights struct{ beyond, own bool }

// refusal is why a user with these rights isn't taken on for one app, or nil.
func (r rights) refusal(user, service, db string) error {
	switch {
	case r.beyond:
		return fmt.Errorf("%s reaches past its database %s on %s, as an administrator does, and so every other app's data. Connect the app with a user of its own", user, db, service)
	case !r.own:
		return fmt.Errorf("%s has no rights in %s on %s: it neither owns it nor may make things in it. Pick the user that owns it", user, db, service)
	}
	return nil
}

// reach asks the server what a user reaches, of that user alone, as a reading lists
// only so many (ADR 0084, Connect a database). Past its database means, on
// PostgreSQL, being or reaching through any role it's a member of a superuser, a
// role that makes roles, replicates or bypasses row security, one of the pg_*
// roles that read or write every database, the server's files and programs, stall
// or end other apps' sessions or read their queries, or the owner of another
// database; on MySQL and MariaDB, any global right, any role, any proxy, any right
// on another schema, its tables, columns or routines, one on a name whose _ matches
// another schema too, or one it may grant; and on PostgreSQL, anything it owns or
// was granted, other than as PUBLIC, in another database it may connect to, which
// reachElsewhere asks of each (ADR 0084). Its own database is one it owns or may
// make things in on PostgreSQL, and one it has rights on by name on MySQL and
// MariaDB.
func (d *UserDriver) reach(ctx context.Context, c *docker.Container, e *Engine, user, db string) (rights, error) {
	if err := checkNames(user, db); err != nil {
		return rights{}, err
	}
	sql, err := reachSQL(e, user, db)
	if err != nil {
		return rights{}, err
	}
	cmd, _ := e.reading(PortOf(e, c.Config.Cmd))
	said, err := Reader{Client: d.Client}.ask(ctx, c.ID, e, cmd, sql)
	if err != nil {
		return rights{}, err
	}
	// The first line is the two counts; on PostgreSQL, each line after it another
	// database the user may connect to.
	lines := strings.Split(strings.TrimSpace(string(said)), "\n")
	beyond, own, ok := strings.Cut(lines[0], " ")
	b, errB := strconv.Atoi(beyond)
	o, errO := strconv.Atoi(own)
	if !ok || errB != nil || errO != nil {
		return rights{}, fmt.Errorf("can't read what %s said of %s's rights: %q", e.Name, user, strings.TrimSpace(string(said)))
	}
	if b == 0 && e.Kind == dockwellv1.DatabaseEngine_DATABASE_ENGINE_POSTGRESQL && len(lines) > 1 {
		if b, err = d.reachElsewhere(ctx, c, e, cmd, user, lines[1:]); err != nil {
			return rights{}, err
		}
	}
	return rights{beyond: b > 0, own: o > 0}, nil
}

// reachElsewhere counts what a PostgreSQL user owns or was granted, itself or
// through a role it's a member of, in each of the other databases: their tables,
// views and sequences, functions, schemas, columns and large objects. What PUBLIC
// is granted, as every function's EXECUTE is, isn't the user's. A database's own
// catalog can be read only from a connection to it, so each is asked in turn.
func (d *UserDriver) reachElsewhere(ctx context.Context, c *docker.Container, e *Engine, cmd []string, user string, databases []string) (int, error) {
	var script strings.Builder
	asked := 0
	for _, db := range databases {
		if db == "" {
			continue
		}
		// psql reads the name inside double quotes, where a quote, a backslash or a
		// line break could end it.
		if strings.ContainsAny(db, "\"\\") || strings.ContainsFunc(db, unicode.IsControl) {
			return 0, fmt.Errorf("can't ask %s what %s may do in the database %q, as its name holds a quote, a backslash or a control character. Rename that database, then try again", e.Name, user, db)
		}
		script.WriteString("\\connect " + pgName(db) + "\n" + pgElsewhere(user))
		asked++
	}
	if asked == 0 {
		return 0, nil
	}
	said, err := Reader{Client: d.Client}.ask(ctx, c.ID, e, cmd, script.String())
	if err != nil {
		return 0, err
	}
	total := 0
	for _, line := range strings.Fields(string(said)) {
		n, err := strconv.Atoi(line)
		if err != nil {
			return 0, fmt.Errorf("can't read what %s said of %s's rights in its other databases: %q", e.Name, user, strings.TrimSpace(string(said)))
		}
		total += n
	}
	return total, nil
}

// pgElsewhere counts, in the database it's connected to, what a user owns or was
// granted there, itself or through a role it's a member of, but not as PUBLIC.
func pgElsewhere(user string) string {
	member := func(role string) string { return "pg_has_role('" + user + "', " + role + ", 'MEMBER')" }
	granted := func(acl string) string {
		return "EXISTS (SELECT 1 FROM aclexplode(" + acl + ") a WHERE a.grantee <> 0 AND " + member("a.grantee") + ")"
	}
	mine := "n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname NOT LIKE 'pg\\_toast%' AND n.nspname NOT LIKE 'pg\\_temp\\_%'"
	return "SELECT (SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE " + mine + " AND (" + member("c.relowner") + " OR " + granted("c.relacl") + "))" +
		" + (SELECT count(*) FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace WHERE " + mine + " AND (" + member("p.proowner") + " OR " + granted("p.proacl") + "))" +
		" + (SELECT count(*) FROM pg_namespace n WHERE " + mine + " AND (" + member("n.nspowner") + " OR " + granted("n.nspacl") + "))" +
		" + (SELECT count(*) FROM pg_attribute t JOIN pg_class c ON c.oid = t.attrelid JOIN pg_namespace n ON n.oid = c.relnamespace WHERE " + mine + " AND t.attacl IS NOT NULL AND " + granted("t.attacl") + ")" +
		" + (SELECT count(*) FROM pg_largeobject_metadata l WHERE " + member("l.lomowner") + " OR " + granted("l.lomacl") + ");\n"
}

// reachSQL is what reach asks the server, for a user and database checkNames passed.
func reachSQL(e *Engine, user, db string) (string, error) {
	switch e.Kind {
	case dockwellv1.DatabaseEngine_DATABASE_ENGINE_POSTGRESQL:
		return "SELECT (SELECT count(*) FROM pg_roles r WHERE pg_has_role('" + user + "', r.oid, 'MEMBER') AND (r.rolsuper OR r.rolcreaterole OR r.rolreplication OR r.rolbypassrls" +
			" OR r.rolname IN ('pg_read_all_data', 'pg_write_all_data', 'pg_execute_server_program', 'pg_read_server_files', 'pg_write_server_files'," +
			" 'pg_maintain', 'pg_signal_backend', 'pg_read_all_stats', 'pg_monitor')))" +
			// Another database whose owner it is or may act as: all of that database.
			" + (SELECT count(*) FROM pg_database WHERE datname <> '" + db + "' AND NOT datistemplate AND datname <> 'postgres' AND pg_has_role('" + user + "', datdba, 'MEMBER'))" +
			" || ' ' || coalesce((SELECT CASE WHEN pg_get_userbyid(datdba) = '" + user + "' OR has_database_privilege('" + user + "', datname, 'CREATE') THEN 1 ELSE 0 END FROM pg_database WHERE datname = '" + db + "'), 0);\n" +
			// The other databases it may connect to, where reachElsewhere asks what it may do.
			"SELECT datname FROM pg_database WHERE datname <> '" + db + "' AND datallowconn AND NOT datistemplate AND has_database_privilege('" + user + "', datname, 'CONNECT') ORDER BY datname;\n", nil
	case dockwellv1.DatabaseEngine_DATABASE_ENGINE_MYSQL, dockwellv1.DatabaseEngine_DATABASE_ENGINE_MARIADB:
		grantee := "SUBSTRING_INDEX(GRANTEE, '@', 1) = '''" + user + "'''"
		// MySQL 5.7 has no roles, nor role_edges: the count is read from 8.0 on.
		roles := "(0 /*!80000 + (SELECT COUNT(*) FROM mysql.role_edges WHERE TO_USER = '" + user + "') */)"
		if e.Kind == dockwellv1.DatabaseEngine_DATABASE_ENGINE_MARIADB {
			roles = "(SELECT COUNT(*) FROM mysql.roles_mapping WHERE User = '" + user + "')"
		}
		// A schema grant names a pattern, where _ matches any one character unless it's
		// written \_: the grant is the database's own written either way, and reaches
		// past it when the pattern matches another schema the server has, compared as
		// bytes, as the two columns' collations may differ.
		schema := "REPLACE(TABLE_SCHEMA, CHAR(92), '')"
		// USER_PRIVILEGES lists global rights, MySQL's dynamic ones (global_grants) among
		// them, and a grant option on its own as USAGE that may grant.
		return "SELECT CONCAT((SELECT COUNT(*) FROM information_schema.USER_PRIVILEGES WHERE " + grantee + " AND (PRIVILEGE_TYPE <> 'USAGE' OR IS_GRANTABLE = 'YES'))" +
			" + (SELECT COUNT(*) FROM information_schema.SCHEMA_PRIVILEGES WHERE " + grantee + " AND (" + schema + " <> '" + db + "' OR IS_GRANTABLE = 'YES'))" +
			" + (SELECT COUNT(*) FROM information_schema.SCHEMA_PRIVILEGES p JOIN information_schema.SCHEMATA s ON CAST(s.SCHEMA_NAME AS BINARY) LIKE CAST(p.TABLE_SCHEMA AS BINARY) WHERE SUBSTRING_INDEX(p.GRANTEE, '@', 1) = '''" + user + "''' AND s.SCHEMA_NAME <> '" + db + "')" +
			" + (SELECT COUNT(*) FROM information_schema.TABLE_PRIVILEGES WHERE " + grantee + " AND (TABLE_SCHEMA <> '" + db + "' OR IS_GRANTABLE = 'YES'))" +
			" + (SELECT COUNT(*) FROM information_schema.COLUMN_PRIVILEGES WHERE " + grantee + " AND (TABLE_SCHEMA <> '" + db + "' OR IS_GRANTABLE = 'YES'))" +
			" + (SELECT COUNT(*) FROM mysql.procs_priv WHERE User = '" + user + "' AND (Db <> '" + db + "' OR FIND_IN_SET('Grant', Proc_priv) > 0))" +
			" + (SELECT COUNT(*) FROM mysql.proxies_priv WHERE User = '" + user + "')" +
			" + " + roles + ", ' ', (SELECT COUNT(*) FROM information_schema.SCHEMA_PRIVILEGES WHERE " + grantee + " AND " + schema + " = '" + db + "'));\n", nil
	default:
		return "", fmt.Errorf("asking what a %s user reaches isn't something Dockwell does yet", e.Name)
	}
}

// keptForAnother refuses taking on a user for a database that's kept for another app
// here: one a user Dockwell made on the same server owns, or one another user taken
// on there signs in to, as a link's dumps and restores go by its database, as its
// owner, whatever the user taken on may do in it (ADR 0084).
func (d *UserDriver) keptForAnother(ref resource.Ref, u *resourcev1.DatabaseUser) error {
	d.mu.Lock()
	all, err := d.records()
	d.mu.Unlock()
	if err != nil {
		return err
	}
	db := Owned(ref.Name, u)
	for key := range all {
		g := all[key]
		if key == ref.String() || g.Service != u.GetService() || !strings.HasPrefix(key, string(UserKind)+" ") || !strings.HasSuffix(key, " in "+ref.Scope) {
			continue
		}
		name := strings.TrimSuffix(strings.TrimPrefix(key, string(UserKind)+" "), " in "+ref.Scope)
		if Owned(name, &resourcev1.DatabaseUser{DatabaseName: g.Database}) == db {
			return fmt.Errorf("the database %s on %s is kept for another app, through %s. Pick the app's own database, or connect a new one", db, u.GetService(), name)
		}
	}
	return nil
}

func clickHouseKeptKey(ref resource.Ref, service, db string) string {
	return (resource.Ref{Kind: "database.clickhouse-kept", Scope: ref.Scope, Name: service + "/" + db}).String()
}

func (d *UserDriver) reuseDatabase(ctx context.Context, ref resource.Ref, u *resourcev1.DatabaseUser, e *Engine, uuid string) error {
	db := Owned(ref.Name, u)
	if !e.ClickHouse() {
		return fmt.Errorf("%s has a database %s already, which Dockwell didn't make. Choose another name", u.GetService(), db)
	}
	if err := d.keptForAnother(ref, u); err != nil {
		return err
	}
	if resource.DeployOf(ctx).Undoes != "" {
		return nil
	}
	d.mu.Lock()
	all, err := d.records()
	d.mu.Unlock()
	if err != nil {
		return err
	}
	if uuid != "" && uuid != "00000000-0000-0000-0000-000000000000" && all[clickHouseKeptKey(ref, u.GetService(), db)].DatabaseID == uuid {
		return nil
	}
	return fmt.Errorf("%s already has a database %s that this plan can't give to a new user. Choose another database name", u.GetService(), db)
}

// drop drops a user and its database, with everything in it. With its server's
// container gone there's nothing to drop it from: what its volume still holds stays
// there, for a person to drop, and Dockwell forgets the user.
func (d *UserDriver) drop(ctx context.Context, ref resource.Ref) error {
	g, ok, err := d.recorded(ref)
	if err != nil || !ok {
		return err
	}
	// One taken on is the server's: deleting it lets go of it, and drops nothing.
	if g.TakenOn {
		return d.record(ref, nil)
	}
	db := Owned(ref.Name, &resourcev1.DatabaseUser{DatabaseName: g.Database})
	if err := checkNames(ref.Name, db); err != nil {
		return err
	}
	c, e, err := d.server(ctx, ref, g.Service, g.CacheReplicaSlot)
	var gone noContainer
	switch {
	case errors.As(err, &gone):
		return d.record(ref, nil)
	case err != nil:
		return err
	}
	if e.KeyValue() {
		d.redisMu.Lock()
		defer d.redisMu.Unlock()
		if err := d.redisDrop(ctx, c, e, ref.Name); err != nil {
			return err
		}
		return d.record(ref, nil)
	}
	if e.ClickHouse() {
		d.clickHouseMu.Lock()
		defer d.clickHouseMu.Unlock()
		f, err := d.there(ctx, c, e, ref.Name, db)
		if err != nil {
			return err
		}
		if f.databaseID != "" {
			if err := d.recordKey(clickHouseKeptKey(ref, g.Service, db), &given{DatabaseID: f.databaseID}); err != nil {
				return err
			}
		}
	}
	if e.SQL() {
		// Back up the database before dropping so Undo restores its data; refuse if backup fails.
		if err := backupBeforeDrop(ctx, d.Client, d.Dir, time.Now(), resource.DeployOf(ctx).Change, c, e, ref.Scope, g.Service, db, ref.Name); err != nil {
			return err
		}
	}
	if err := d.run(ctx, c, e, e.drop(ref.Name, db)); err != nil {
		return err
	}
	return d.record(ref, nil)
}

// run runs SQL as the database server's first user, as the image signs in.
func (d *UserDriver) run(ctx context.Context, c *docker.Container, e *Engine, sql string) error {
	cmd, _ := e.reading(PortOf(e, c.Config.Cmd))
	_, err := Reader{Client: d.Client}.ask(ctx, c.ID, e, e.WithPasswordFile(cmd, c.Config.Env), sql)
	return err
}

// Verify checks the database server has the user, and that it owns its database.
func (d *UserDriver) Verify(ctx context.Context, ref resource.Ref, desired proto.Message) error {
	u := desired.(*resourcev1.DatabaseUser)
	c, e, err := d.server(ctx, ref, u.GetService(), u.GetCacheReplicaSlot())
	if err != nil {
		return err
	}
	db := Owned(ref.Name, u)
	// Asked while it starts too, as the server a step just made may be starting again.
	var f found
	err = d.whileStarting(ctx, func() (err error) {
		f, err = d.there(ctx, c, e, ref.Name, db)
		return err
	})
	switch {
	case err != nil:
		return err
	case !f.user:
		return fmt.Errorf("%s has no user %s after it was made", u.GetService(), ref.Name)
	case f.owner == "":
		return fmt.Errorf("%s has no database %s after it was made", u.GetService(), db)
	case u.GetTakenOn():
		// The server's own, whoever owns the database: it still reaches its database,
		// and nothing past it, as rights granted by hand since could change that.
		r, err := d.reach(ctx, c, e, ref.Name, db)
		if err != nil {
			return err
		}
		return r.refusal(ref.Name, u.GetService(), db)
	case e.Kind == dockwellv1.DatabaseEngine_DATABASE_ENGINE_POSTGRESQL && f.owner != ref.Name:
		return fmt.Errorf("the database %s is %s's, not %s's", db, f.owner, ref.Name)
	case e.Kind != dockwellv1.DatabaseEngine_DATABASE_ENGINE_POSTGRESQL:
		return nil
	}
	cant, err := d.cantMake(ctx, c, e, ref.Name, db)
	if err != nil {
		return err
	}
	if cant {
		return fmt.Errorf("%s can't make tables in its database %s: its public schema belongs to the server, so the app may fail as it starts. Apply the change again to give it to %s", ref.Name, db, ref.Name)
	}
	return nil
}

// endSessions is the SQL that ends every session a user has open, after its new
// password: PostgreSQL's alone in this slice; another engine's is "".
func (e *Engine) endSessions(user string) string {
	if e.Kind != dockwellv1.DatabaseEngine_DATABASE_ENGINE_POSTGRESQL {
		return ""
	}
	return "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = '" + user + "' AND pid <> pg_backend_pid();\n"
}

// make is the SQL that makes a user and its database, or gives a user its password
// anew. A password never goes in as it is where a server could log it: PostgreSQL
// gets a SCRAM verifier and MariaDB its own hash, and MySQL leaves a password out of
// every log it keeps.
func (e *Engine) make(user, db, password string, create bool) (string, error) {
	switch e.Kind {
	case dockwellv1.DatabaseEngine_DATABASE_ENGINE_POSTGRESQL:
		verifier, err := scram(password)
		if err != nil {
			return "", err
		}
		alter := "ALTER ROLE " + pgName(user) + " LOGIN PASSWORD '" + verifier + "';\n"
		if !create {
			// Giving it its password anew gives it its public schema too, where it can't
			// make things there.
			return alter + pgOwnPublic(user, db), nil
		}
		// Each part is made only where it isn't yet, so a step that stopped halfway
		// finishes. No one else may connect to the new database, as PUBLIC may to
		// every database PostgreSQL makes, and the new user may connect to no other,
		// template1 among them, which every later database is made from: a server
		// shared by several apps keeps each to its own (ADR 0084, which amends ADR
		// 0038). Before 15, PUBLIC may also make things in template1's public schema,
		// which every later database would copy, so that's taken away too, last, in
		// template1 itself. Wherever the new database's public schema is then no
		// one's to make things in but the server's administrator's, as before 15, or
		// after an upgrade from before 15, its owner owns it, as from 15 a database's
		// owner does. An owner keeps what it owns.
		return "SELECT 'CREATE ROLE " + pgName(user) + " LOGIN' WHERE NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '" + user + "')\n\\gexec\n" +
			alter +
			"SELECT 'CREATE DATABASE " + pgName(db) + " OWNER " + pgName(user) + "' WHERE NOT EXISTS (SELECT 1 FROM pg_database WHERE datname = '" + db + "')\n\\gexec\n" +
			"REVOKE ALL ON DATABASE " + pgName(db) + " FROM PUBLIC;\n" +
			"SELECT format('REVOKE CONNECT ON DATABASE %I FROM PUBLIC', datname) FROM pg_database WHERE (NOT datistemplate OR datname = 'template1') AND datname <> '" + db + "'\n\\gexec\n" +
			pgOwnPublic(user, db) + pgOldPublic, nil
	case dockwellv1.DatabaseEngine_DATABASE_ENGINE_MARIADB:
		identified := "IDENTIFIED BY PASSWORD '" + mysqlNative(password) + "'"
		if !create {
			return "ALTER USER " + myUser(user) + " " + identified + ";\n", nil
		}
		return myCreate(user, db, identified), nil
	case dockwellv1.DatabaseEngine_DATABASE_ENGINE_MYSQL:
		// With no sql_mode, a backslash escapes, as quoted below.
		identified := "IDENTIFIED BY '" + mysqlQuoted(password) + "'"
		if !create {
			return "SET SESSION sql_mode = '';\nALTER USER " + myUser(user) + " " + identified + ";\n", nil
		}
		return "SET SESSION sql_mode = '';\n" + myCreate(user, db, identified), nil
	case dockwellv1.DatabaseEngine_DATABASE_ENGINE_MONGODB:
		// Made or given its password anew alike, by the image's root user.
		return mongoMake(user, db, password), nil
	case dockwellv1.DatabaseEngine_DATABASE_ENGINE_CLICKHOUSE:
		passwordHash := fmt.Sprintf("%x", sha256.Sum256([]byte(password)))
		identified := " IDENTIFIED WITH sha256_hash BY '" + passwordHash + "'" +
			" SETTINGS max_threads=2 CONST, max_insert_threads=1 CONST, max_memory_usage=335544320 CONST;\n"
		alter := "ALTER USER " + myName(user) + identified
		revoke := "REVOKE BACKUP ON " + myName(db) + ".* FROM " + myName(user) + ";\n"
		if !create {
			return alter + revoke, nil
		}
		return "CREATE DATABASE IF NOT EXISTS " + myName(db) + ";\n" +
			"CREATE USER IF NOT EXISTS " + myName(user) + identified + alter +
			"GRANT ALL ON " + myName(db) + ".* TO " + myName(user) + ";\n" + revoke, nil
	case dockwellv1.DatabaseEngine_DATABASE_ENGINE_UNSPECIFIED, dockwellv1.DatabaseEngine_DATABASE_ENGINE_REDIS,
		dockwellv1.DatabaseEngine_DATABASE_ENGINE_VALKEY:
	}
	return "", fmt.Errorf("%s has no users of its own", e.Name)
}

// pgOwnPublic gives user db's public schema wherever it can't make things there: on
// a server before 15 once template1's is closed to PUBLIC, which each later database
// copies, or on one upgraded from before 15, whose public schemas are the server
// administrator's. It's what from 15 a new database's owner has, and it's closed to
// PUBLIC. It decides on what the schema allows, not the version, so a database
// made before this came is put right the next time its user is applied. It leaves
// the session in db.
func pgOwnPublic(user, db string) string {
	return "\\connect " + pgName(db) + "\n" +
		"SELECT format('ALTER SCHEMA public OWNER TO %I', '" + user + "') WHERE " + pgCantMake(user) + "\n\\gexec\n" +
		"SELECT 'REVOKE CREATE ON SCHEMA public FROM PUBLIC' WHERE to_regnamespace('public') IS NOT NULL\n\\gexec\n"
}

// pgCantMake is true where the database the session is in has a public schema user
// can't make things in.
func pgCantMake(user string) string {
	return "CASE WHEN to_regnamespace('public') IS NULL THEN false ELSE NOT has_schema_privilege('" + user + "', 'public', 'CREATE') END"
}

// pgOldPublic, on a server before 15, closes template1's public schema to PUBLIC,
// where it's open, as every later database copies it. It connects to template1, so
// it comes last.
const pgOldPublic = "SELECT current_setting('server_version_num')::int < 150000 AS dw_old_public\n\\gset\n" +
	"\\if :dw_old_public\n\\connect template1\nREVOKE CREATE ON SCHEMA public FROM PUBLIC;\n\\endif\n"

// myCreate makes a MySQL or MariaDB user who can do anything in a new database, or
// finishes one a step began. A grant reads _ in a database's name as any character,
// so it's escaped: shop_1 isn't shopx1.
func myCreate(user, db, identified string) string {
	return "CREATE DATABASE IF NOT EXISTS " + myName(db) + ";\n" +
		"CREATE USER IF NOT EXISTS " + myUser(user) + " " + identified + ";\n" +
		"ALTER USER " + myUser(user) + " " + identified + ";\n" +
		"GRANT ALL PRIVILEGES ON " + myName(myGranted(db)) + ".* TO " + myUser(user) + ";\n"
}

// myGranted is a database's name as a grant names it alone, not as a pattern.
func myGranted(db string) string { return strings.ReplaceAll(db, "_", `\_`) }

// drop is the SQL that drops a user and its database, with everything in it. In
// PostgreSQL, a role that has something in another database can't be dropped, so
// that stops it before anything is: dropping the database first would leave the
// user. Whoever is connected to the database is cut off, as it can't go while they
// are.
func (e *Engine) drop(user, db string) string {
	if e.Kind == dockwellv1.DatabaseEngine_DATABASE_ENGINE_MONGODB {
		return mongoDrop(user, db)
	}
	if e.ClickHouse() {
		return "DROP USER IF EXISTS " + myName(user) + ";\n"
	}
	if e.Kind != dockwellv1.DatabaseEngine_DATABASE_ENGINE_POSTGRESQL {
		return "DROP DATABASE IF EXISTS " + myName(db) + ";\nDROP USER IF EXISTS " + myUser(user) + ";\n"
	}
	own := "coalesce((SELECT oid FROM pg_database WHERE datname = '" + db + "'), 0)"
	return "DO $$BEGIN IF EXISTS (SELECT 1 FROM pg_shdepend s JOIN pg_roles r ON r.oid = s.refobjid AND s.refclassid = 'pg_authid'::regclass" +
		" WHERE r.rolname = '" + user + "' AND s.dbid <> " + own +
		" AND NOT (s.dbid = 0 AND s.classid = 'pg_database'::regclass AND s.objid = " + own + "))" +
		" THEN RAISE EXCEPTION '" + user + " has something outside its database " + db + ", so nothing was dropped. Run DROP OWNED BY " + user +
		" or REASSIGN OWNED BY " + user + " in each database it has something in, then try again'; END IF; END$$;\n" +
		"SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = '" + db + "' AND pid <> pg_backend_pid();\n" +
		"DROP DATABASE IF EXISTS " + pgName(db) + ";\n" +
		"DROP ROLE IF EXISTS " + pgName(user) + ";\n"
}

// pgName, myName and myUser quote a name CheckSQLName took, which holds nothing a
// quote has to escape.
func pgName(name string) string { return `"` + name + `"` }
func myName(name string) string { return "`" + name + "`" }
func myUser(name string) string { return "'" + name + "'@'%'" }

// scram is PostgreSQL's SCRAM-SHA-256 verifier for a password, as its own clients
// make one (RFC 7677), so the server stores and logs no password.
func scram(password string) (string, error) {
	// PostgreSQL takes an ASCII password as it is, and normalizes any other (SASLprep)
	// before it checks one, which this doesn't, so it would never match.
	for i := range len(password) {
		if password[i] == 0 || password[i] >= 0x80 {
			return "", errors.New("PostgreSQL normalizes a password with characters beyond ASCII, which Dockwell can't yet. Set it to ASCII letters, digits and punctuation, as a generated one is")
		}
	}
	const iterations = 4096
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	salted, err := pbkdf2.Key(sha256.New, password, salt, iterations, sha256.Size)
	if err != nil {
		return "", err
	}
	mac := func(key []byte, msg string) []byte {
		h := hmac.New(sha256.New, key)
		h.Write([]byte(msg))
		return h.Sum(nil)
	}
	client := mac(salted, "Client Key")
	stored := sha256.Sum256(client)
	server := mac(salted, "Server Key")
	enc := base64.StdEncoding.EncodeToString
	return fmt.Sprintf("SCRAM-SHA-256$%d:%s$%s:%s", iterations, enc(salt), enc(stored[:]), enc(server)), nil
}

// mysqlNative is mysql_native_password's hash of a password, as MariaDB keeps it.
func mysqlNative(password string) string {
	first := sha1.Sum([]byte(password)) //nolint:gosec // MariaDB's own hash
	second := sha1.Sum(first[:])        //nolint:gosec // MariaDB's own hash
	return "*" + strings.ToUpper(hex.EncodeToString(second[:]))
}

// mysqlQuoted escapes a password for a single-quoted string, with no sql_mode.
func mysqlQuoted(password string) string {
	return strings.NewReplacer(`\`, `\\`, `'`, `\'`, "\x00", `\0`).Replace(password)
}

// PreviewUserSQL uses the link driver's checked names and password handling
// before a seeded database is attached to the preview network.
func (e *Engine) PreviewUserSQL(user, db, password string) (string, error) {
	if err := checkNames(user, db); err != nil {
		return "", err
	}
	if password == "" {
		return "", errors.New("the preview link has no password")
	}
	sql, err := e.make(user, db, password, true)
	if err != nil {
		return "", err
	}
	if e.Kind == dockwellv1.DatabaseEngine_DATABASE_ENGINE_POSTGRESQL {
		// make revokes PUBLIC's access. Unlike a newly created database,
		// a restored one may be owned by a role other than this link's.
		sql += "GRANT CONNECT ON DATABASE " + pgName(db) + " TO " + pgName(user) + ";\n"
	}
	return sql, nil
}
