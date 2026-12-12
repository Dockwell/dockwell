// SPDX-License-Identifier: AGPL-3.0-only

// Package databases serves dockwell.v1.DatabaseService: the services that run a
// database Dockwell knows, told apart by their specs, with what each database
// says of itself on its servers, read in its own container by the agent there.
// See docs/adr/0038-databases.md.
package databases

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/gen/dockwell/v1/dockwellv1connect"
	"github.com/dockwell/dockwell/internal/control/agentapi"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/changes"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/human"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/resourcepb"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/resource/variable"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
)

// backupsRead is how many of a volume's newest backups are read for its newest whole
// one, so a run of failures doesn't hide it.
const backupsRead = 200

// askWait bounds what a server gets to answer for its databases, so a list never
// waits long on one that's slow: its rows say they couldn't be read.
const askWait = 10 * time.Second

// keepFor is how long a reading stands. Several readers in that time, as a page
// that refreshes beside the CLI, ask the database once.
const keepFor = 10 * time.Second

// Backups lists a volume's backups, newest first, as BackupService does.
type Backups interface {
	ListBackups(context.Context, *connect.Request[dockwellv1.ListBackupsRequest]) (*connect.Response[dockwellv1.ListBackupsResponse], error)
}

// Secrets opens a stored spec, as the revision store sealed it.
type Secrets interface {
	DecodeEach(ctx context.Context, tx *store.Tx, specs []store.StoredSpec) ([]proto.Message, []error, error)
}

// Changes proposes a change, as ProposeChange does, for a method that makes edits of
// its own.
type Changes interface {
	Propose(ctx context.Context, summary string, edits []*dockwellv1.Edit, field func(*scope.ChoiceError, string) string, also changes.Also) (*dockwellv1.Change, error)
}

// Handler implements DatabaseService.
type Handler struct {
	replicaEngine replicaChangeEngine
	replicaMesh   func(context.Context) (*dockwellv1.GetServerMeshResponse, error)
	// reachByLink is how each link across servers' app servers reach its
	// database, by the link's key (ADR 0134).
	reachByLink func() map[string][]*dockwellv1.LinkReach
	// portMesh is what checking a link across servers reads of the private
	// network (ADR 0134); nil keeps links on one server.
	portMesh          *PortPathMesh
	replicaRPC        func(context.Context, string, *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error)
	replicaConnected  func(string) bool
	failoverAgentCaps func(string) (lease, sync, engines, connected bool)
	replicaJobWake    chan struct{}
	cacheACLMu        sync.Mutex
	cacheACLLocks     map[string]*cacheACLLock
	failover          *failoverRuntime
	changes           Changes
	agents            *agentapi.Agents
	backups           Backups
	db                *store.DB
	keeper            Secrets
	logger            *slog.Logger
	now               func() time.Time

	mu   sync.Mutex
	kept map[string]keptReading
	// features is the feature compatibility version each service's database said
	// last, by the service's ID, for a plan that moves it back (LastFeatures).
	features map[string]string

	// signIns are the sign-in checks answered lately, by what each asked, with the
	// revision of the secret it read, so a sheet that asks again asks no agent.
	signInMu sync.Mutex
	signIns  map[string]signInAnswer
	// signInsBy are when each person's last checks reached an agent, by user ID, which
	// signInsPerMinute holds them to.
	signInsBy map[string][]time.Time

	// planImport plans a volume restore from a staged dump upload.
	planImport func(ctx context.Context, ref resource.Ref, source resource.RestoreSource, summary string) (*dockwellv1.Change, error)
}

// signInsPerMinute is how many sign-in checks one person makes reach an agent in a
// minute: a sheet asks a few as choices change, and more is a script trying passwords.
const signInsPerMinute = 20

// signInAnswer is a sign-in check's answer, and when it came.
type signInAnswer struct {
	res *dockwellv1.CheckDatabaseSignInResponse
	at  time.Time
}

// signInKeep is how long a sign-in check's answer is given again.
const signInKeep = 30 * time.Second

var _ dockwellv1connect.DatabaseServiceHandler = (*Handler)(nil)

// keptReading is a reading, and when it was asked for.
type keptReading struct {
	reading *dockwellv1.DatabaseReading
	at      time.Time
	made    string
}

// New returns a handler that reads the store through keeper, asks agents what each
// database says, and backups for what's kept of each.
func New(ch Changes, agents *agentapi.Agents, backups Backups, db *store.DB, keeper Secrets, logger *slog.Logger) *Handler {
	return &Handler{changes: ch, agents: agents, backups: backups, db: db, keeper: keeper, logger: logger, now: time.Now, replicaJobWake: make(chan struct{}, 1), failover: newFailoverRuntime(), kept: map[string]keptReading{}, features: map[string]string{}, signIns: map[string]signInAnswer{}, signInsBy: map[string][]time.Time{}}
}

// ImportWith sets how PlanDatabaseImport plans a restore from a staged dump upload.
func (h *Handler) ImportWith(fn func(ctx context.Context, ref resource.Ref, source resource.RestoreSource, summary string) (*dockwellv1.Change, error)) {
	h.planImport = fn
}

// placed is a database with where it runs.
type placed struct {
	db      *dockwellv1.Database
	ref     resource.Ref
	servers []store.Server
	pin     *resourcev1.CatalogPin
	// made is what Dockwell last changed of it: its service's revision, and each of
	// its users' revisions. A reading kept from before a change is no reading of it.
	made string
	// firstUser is who its image makes first, whose password its secret holds:
	// POSTGRES_USER, or postgres, root for MySQL and MariaDB, none for Redis.
	firstUser string
	// unguarded says it asks no one for a password (database.Found), and unprefixed
	// that a user Dockwell made on it keeps to no key prefix.
	unguarded, unprefixed bool
	// prefixed are the users Dockwell made on it that keep to a key prefix, by name.
	prefixed []string
	// spec is its service as it's stored, and revision the revision that is, for a
	// method that edits it with the rest as it is.
	spec     *resourcev1.Service
	revision int
	// rules are its external access's firewall rules, on any server (ADR 0038).
	rules []store.Resource
}

// ListDatabases returns every database.
func (h *Handler) ListDatabases(ctx context.Context, req *connect.Request[dockwellv1.ListDatabasesRequest]) (*connect.Response[dockwellv1.ListDatabasesResponse], error) {
	list, err := h.listWith(ctx, req.Msg.GetLinkTargets())
	if err != nil {
		return nil, h.fail(ctx, err)
	}
	if err := h.complete(ctx, list); err != nil {
		return nil, h.fail(ctx, err)
	}
	out := &dockwellv1.ListDatabasesResponse{}
	for _, p := range list {
		out.Databases = append(out.Databases, p.db)
	}
	return connect.NewResponse(out), nil
}

// GetDatabase returns one database.
func (h *Handler) GetDatabase(ctx context.Context, req *connect.Request[dockwellv1.GetDatabaseRequest]) (*connect.Response[dockwellv1.GetDatabaseResponse], error) {
	m := req.Msg
	if m.GetId() == "" {
		return nil, authapi.Invalid(errors.New("the request names no database. Pass its service's ID, or its name"))
	}
	list, err := h.list(ctx)
	if err != nil {
		return nil, h.fail(ctx, err)
	}
	one, err := h.pick(ctx, list, m.GetId(), m.GetProject(), m.GetEnvironment())
	if err != nil {
		return nil, h.fail(ctx, err)
	}
	if err := h.complete(ctx, []*placed{one}); err != nil {
		return nil, h.fail(ctx, err)
	}
	return connect.NewResponse(&dockwellv1.GetDatabaseResponse{Database: one.db}), nil
}

// passwordLength is how long a generated password is: 62 characters to choose from,
// for about 190 bits.
const passwordLength = 32

// passwordAlphabet is what a generated password is made of, which every engine, URL
// and shell takes as it is.
const passwordAlphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

// CreateDatabaseUser plans a user and its database, with a generated password kept as
// a secret of the environment.
func (h *Handler) CreateDatabaseUser(ctx context.Context, req *connect.Request[dockwellv1.CreateDatabaseUserRequest]) (*connect.Response[dockwellv1.CreateDatabaseUserResponse], error) {
	m := req.Msg
	if m.GetId() == "" {
		return nil, authapi.Invalid(errors.New("the request names no database. Pass its service's ID, or its name"))
	}
	user := m.GetUser()
	if err := database.CheckSQLName("user", user); err != nil {
		return nil, invalidField("user", err)
	}
	db := cmp.Or(m.GetDatabase(), user)
	if err := database.CheckSQLName("database", db); err != nil {
		return nil, invalidField("database", err)
	}
	secret := cmp.Or(m.GetSecret(), strings.ToUpper(user)+"_DATABASE_PASSWORD")
	if err := variable.CheckName("secret", secret); err != nil {
		return nil, invalidField("secret", err)
	}
	list, err := h.list(ctx)
	if err != nil {
		return nil, h.fail(ctx, err)
	}
	server, err := h.pick(ctx, list, m.GetId(), m.GetProject(), m.GetEnvironment())
	if err != nil {
		return nil, h.fail(ctx, err)
	}
	engine := database.Of(server.db.GetEngine())
	if engine.Kind == dockwellv1.DatabaseEngine_DATABASE_ENGINE_MONGODB {
		// Its users are read, and making them comes after (ADR 0038).
		return nil, authapi.Invalid(fmt.Errorf("%s runs MongoDB, and Dockwell can't make users in MongoDB yet. Make one with db.createUser in mongosh, in the database they sign in to", server.ref.Name))
	}
	if !engine.SQL() && !engine.ClickHouse() {
		return nil, authapi.Invalid(fmt.Errorf("%s runs %s, which has no users of its own", server.ref.Name, engine.Name))
	}
	if len(server.servers) == 0 {
		return nil, authapi.Invalid(fmt.Errorf("%s runs on no server now, and a user is made where it runs. Deploy it first", server.ref.Name))
	}
	if engine.Kind == dockwellv1.DatabaseEngine_DATABASE_ENGINE_POSTGRESQL {
		if err := h.refuseIfFailoverSyncStalled(ctx, server.db.GetId(), server.ref.Name); err != nil {
			return nil, err
		}
	}
	env := server.ref.Scope
	err = h.db.View(ctx, func(tx *store.Tx) error {
		for _, taken := range []struct {
			kind              resource.Kind
			field, name, what string
		}{
			{database.UserKind, "user", user, fmt.Sprintf("a database user %s in this environment already. Choose another name", user)},
			{variable.SecretKind, "secret", secret, fmt.Sprintf("a secret %s in this environment already, and a new user's password goes in a new one. Choose another name for it", secret)},
			{variable.VariableKind, "secret", secret, fmt.Sprintf("a variable %s in this environment already, and a new user's password goes in a secret of its own. Choose another name for it", secret)},
		} {
			r, err := tx.GetResource(ctx, string(taken.kind), env, taken.name)
			switch {
			case err == nil && r.Spec != nil:
				return invalidField(taken.field, errors.New("there's "+taken.what))
			case err != nil && !errors.Is(err, store.ErrNotFound):
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, h.fail(ctx, err)
	}
	password, err := generate()
	if err != nil {
		return nil, h.fail(ctx, err)
	}
	servers := make([]string, 0, len(server.servers))
	for i := range server.servers {
		servers = append(servers, server.servers[i].ID)
	}
	spec := &resourcev1.DatabaseUser{Service: server.ref.Name, Password: secret}
	if db != user {
		spec.DatabaseName = db
	}
	edits := []*dockwellv1.Edit{
		{
			Resource: &dockwellv1.ResourceRef{Kind: string(variable.SecretKind), Scope: env, Name: secret},
			Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Secret{Secret: &resourcev1.Secret{Value: password}}},
		},
		{
			Resource: &dockwellv1.ResourceRef{Kind: string(database.UserKind), Scope: env, Name: user},
			Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_DatabaseUser{DatabaseUser: spec}},
			Servers:  servers,
		},
	}
	summary := fmt.Sprintf("Add the user %s to %s, with the database %s", user, server.ref.Name, db)
	change, err := h.changes.Propose(ctx, summary, edits, nil, changes.Also{})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&dockwellv1.CreateDatabaseUserResponse{Change: change}), nil
}

// CreateLogicalDatabase plans a logical database inside a PostgreSQL, MySQL or
// MariaDB server. When owner is empty, it creates a new owner user and secret
// (kind "database.user") alongside the database; when owner names an existing
// user on that server, it plans a "database.logical" resource owned by them.
func (h *Handler) CreateLogicalDatabase(ctx context.Context, req *connect.Request[dockwellv1.CreateLogicalDatabaseRequest]) (*connect.Response[dockwellv1.CreateLogicalDatabaseResponse], error) {
	m := req.Msg
	if m.GetId() == "" {
		return nil, authapi.Invalid(errors.New("the request names no database. Pass its service's ID, or its name"))
	}
	dbName := m.GetDatabase()
	if err := database.CheckSQLName("database", dbName); err != nil {
		return nil, invalidField("database", err)
	}
	if database.SystemDatabase(dbName) {
		return nil, invalidField("database", fmt.Errorf("%s is a database its server keeps for itself. Choose another name", dbName))
	}
	owner := m.GetOwner()
	if owner != "" {
		if err := database.CheckSQLName("owner", owner); err != nil {
			return nil, invalidField("owner", err)
		}
	}
	list, err := h.list(ctx)
	if err != nil {
		return nil, h.fail(ctx, err)
	}
	server, err := h.pick(ctx, list, m.GetId(), m.GetProject(), m.GetEnvironment())
	if err != nil {
		return nil, h.fail(ctx, err)
	}
	engine := database.Of(server.db.GetEngine())
	if !engine.SQL() {
		return nil, authapi.Invalid(fmt.Errorf("%s runs %s, which doesn't support logical databases here", server.ref.Name, engine.Name))
	}
	if len(server.servers) == 0 {
		return nil, authapi.Invalid(fmt.Errorf("%s runs on no server now, and a database is made where it runs. Deploy it first", server.ref.Name))
	}
	if engine.Kind == dockwellv1.DatabaseEngine_DATABASE_ENGINE_POSTGRESQL {
		if err := h.refuseIfFailoverSyncStalled(ctx, server.db.GetId(), server.ref.Name); err != nil {
			return nil, err
		}
	}
	env := server.ref.Scope
	servers := make([]string, 0, len(server.servers))
	for i := range server.servers {
		servers = append(servers, server.servers[i].ID)
	}

	// Check whether any Dockwell-managed database on this server already uses dbName.
	checkDBFree := func(tx *store.Tx) error {
		logicals, err := tx.ListResources(ctx, env, string(database.LogicalKind))
		if err != nil {
			return err
		}
		for i := range logicals {
			spec := &resourcev1.LogicalDatabase{}
			if err := proto.Unmarshal(logicals[i].Spec, spec); err != nil {
				return err
			}
			if spec.GetService() == server.ref.Name && database.LogicalName(logicals[i].Name, spec) == dbName {
				return invalidField("database", fmt.Errorf("%s already has a database called %s. Choose another name", server.ref.Name, dbName))
			}
		}
		users, err := tx.ListResources(ctx, env, string(database.UserKind))
		if err != nil {
			return err
		}
		for i := range users {
			spec := &resourcev1.DatabaseUser{}
			if err := proto.Unmarshal(users[i].Spec, spec); err != nil {
				return err
			}
			if spec.GetService() == server.ref.Name && database.Owned(users[i].Name, spec) == dbName {
				return invalidField("database", fmt.Errorf("%s already has a database called %s. Choose another name", server.ref.Name, dbName))
			}
		}
		return nil
	}

	// Path A: pick an existing user on the server -> database.logical resource.
	// Name the resource <service>-<db> so two engines in the same environment
	// can each hold a database with the same SQL name (L5).
	if owner != "" {
		if err := h.db.View(ctx, checkDBFree); err != nil {
			return nil, h.fail(ctx, err)
		}
		resName := database.LogicalResourceName(server.ref.Name, dbName)
		spec := &resourcev1.LogicalDatabase{Service: server.ref.Name, DatabaseName: dbName, Owner: owner}
		edits := []*dockwellv1.Edit{
			{
				Resource: &dockwellv1.ResourceRef{Kind: string(database.LogicalKind), Scope: env, Name: resName},
				Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_LogicalDatabase{LogicalDatabase: spec}},
				Servers:  servers,
			},
		}
		summary := fmt.Sprintf("Create database %s on %s owned by %s", dbName, server.ref.Name, owner)
		change, err := h.changes.Propose(ctx, summary, edits, nil, changes.Also{})
		if err != nil {
			return nil, err
		}
		return connect.NewResponse(&dockwellv1.CreateLogicalDatabaseResponse{Change: change}), nil
	}

	// Path B (default): make a new owner user and generated secret alongside the database.
	user := cmp.Or(m.GetUser(), dbName)
	if err := database.CheckSQLName("user", user); err != nil {
		return nil, invalidField("user", err)
	}
	if database.ReservedUser(user) {
		return nil, invalidField("user", fmt.Errorf("%s is a user its server keeps for itself. Choose another name", user))
	}
	secret := cmp.Or(m.GetSecret(), strings.ToUpper(user)+"_DATABASE_PASSWORD")
	if err := variable.CheckName("secret", secret); err != nil {
		return nil, invalidField("secret", err)
	}
	err = h.db.View(ctx, func(tx *store.Tx) error {
		if err := checkDBFree(tx); err != nil {
			return err
		}
		for _, taken := range []struct {
			kind              resource.Kind
			field, name, what string
		}{
			{database.UserKind, "user", user, fmt.Sprintf("a database user %s in this environment already. Choose another name", user)},
			{variable.SecretKind, "secret", secret, fmt.Sprintf("a secret %s in this environment already, and a new user's password goes in a new one. Choose another name for it", secret)},
			{variable.VariableKind, "secret", secret, fmt.Sprintf("a variable %s in this environment already, and a new user's password goes in a secret of its own. Choose another name for it", secret)},
		} {
			r, err := tx.GetResource(ctx, string(taken.kind), env, taken.name)
			switch {
			case err == nil && r.Spec != nil:
				return invalidField(taken.field, errors.New("there's "+taken.what))
			case err != nil && !errors.Is(err, store.ErrNotFound):
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, h.fail(ctx, err)
	}
	password, err := generate()
	if err != nil {
		return nil, h.fail(ctx, err)
	}
	spec := &resourcev1.DatabaseUser{Service: server.ref.Name, Password: secret}
	if dbName != user {
		spec.DatabaseName = dbName
	}
	edits := []*dockwellv1.Edit{
		{
			Resource: &dockwellv1.ResourceRef{Kind: string(variable.SecretKind), Scope: env, Name: secret},
			Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Secret{Secret: &resourcev1.Secret{Value: password}}},
		},
		{
			Resource: &dockwellv1.ResourceRef{Kind: string(database.UserKind), Scope: env, Name: user},
			Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_DatabaseUser{DatabaseUser: spec}},
			Servers:  servers,
		},
	}
	summary := fmt.Sprintf("Create database %s on %s with new user %s", dbName, server.ref.Name, user)
	change, err := h.changes.Propose(ctx, summary, edits, nil, changes.Also{})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&dockwellv1.CreateLogicalDatabaseResponse{Change: change}), nil
}

// DeleteLogicalDatabase plans dropping a logical database Dockwell manages on a
// PostgreSQL, MySQL or MariaDB server. Refused by the revision engine while any
// app links to it.
func (h *Handler) DeleteLogicalDatabase(ctx context.Context, req *connect.Request[dockwellv1.DeleteLogicalDatabaseRequest]) (*connect.Response[dockwellv1.DeleteLogicalDatabaseResponse], error) {
	m := req.Msg
	if m.GetId() == "" {
		return nil, authapi.Invalid(errors.New("the request names no database. Pass its service's ID, or its name"))
	}
	dbName := m.GetDatabase()
	if err := database.CheckSQLName("database", dbName); err != nil {
		return nil, invalidField("database", err)
	}
	if database.SystemDatabase(dbName) {
		return nil, invalidField("database", fmt.Errorf("%s is a database its server keeps for itself, so Dockwell never deletes it", dbName))
	}
	list, err := h.list(ctx)
	if err != nil {
		return nil, h.fail(ctx, err)
	}
	server, err := h.pick(ctx, list, m.GetId(), m.GetProject(), m.GetEnvironment())
	if err != nil {
		return nil, h.fail(ctx, err)
	}
	engine := database.Of(server.db.GetEngine())
	if !engine.SQL() {
		return nil, authapi.Invalid(fmt.Errorf("%s runs %s, which doesn't support logical databases here", server.ref.Name, engine.Name))
	}
	if engine.Kind == dockwellv1.DatabaseEngine_DATABASE_ENGINE_POSTGRESQL {
		if err := h.refuseIfFailoverSyncStalled(ctx, server.db.GetId(), server.ref.Name); err != nil {
			return nil, err
		}
	}
	env := server.ref.Scope
	var (
		target      *dockwellv1.ResourceRef
		extraSecret *dockwellv1.ResourceRef
		summary     string
	)
	err = h.db.View(ctx, func(tx *store.Tx) error {
		logicals, err := tx.ListResources(ctx, env, string(database.LogicalKind))
		if err != nil {
			return err
		}
		for i := range logicals {
			spec := &resourcev1.LogicalDatabase{}
			if err := proto.Unmarshal(logicals[i].Spec, spec); err != nil {
				return err
			}
			if spec.GetService() == server.ref.Name && database.LogicalName(logicals[i].Name, spec) == dbName {
				target = &dockwellv1.ResourceRef{Kind: string(database.LogicalKind), Scope: env, Name: logicals[i].Name}
				if spec.GetOwner() != "" {
					summary = fmt.Sprintf("Delete database %s from %s (keeps user %s)", dbName, server.ref.Name, spec.GetOwner())
				} else {
					summary = fmt.Sprintf("Delete database %s from %s", dbName, server.ref.Name)
				}
				return nil
			}
		}
		users, err := tx.ListResources(ctx, env, string(database.UserKind))
		if err != nil {
			return err
		}
		for i := range users {
			spec := &resourcev1.DatabaseUser{}
			if err := proto.Unmarshal(users[i].Spec, spec); err != nil {
				return err
			}
			if spec.GetService() == server.ref.Name && !spec.GetTakenOn() && database.Owned(users[i].Name, spec) == dbName {
				target = &dockwellv1.ResourceRef{Kind: string(database.UserKind), Scope: env, Name: users[i].Name}
				summary = fmt.Sprintf("Delete database %s and its user %s from %s", dbName, users[i].Name, server.ref.Name)
				// Also delete the user's password secret in the same plan when
				// nothing else uses it (L9).
				if secretName := spec.GetPassword(); secretName != "" {
					if r, err := tx.GetResource(ctx, string(variable.SecretKind), env, secretName); err == nil && r.Spec != nil {
						uses, err := tx.UsersOf(ctx, env, string(variable.SecretKind), secretName)
						if err != nil {
							return err
						}
						otherUser := false
						for j := range uses {
							if uses[j].Kind == string(database.UserKind) && uses[j].Scope == env && uses[j].Name == users[i].Name {
								continue
							}
							otherUser = true
							break
						}
						if !otherUser {
							extraSecret = &dockwellv1.ResourceRef{Kind: string(variable.SecretKind), Scope: env, Name: secretName}
						}
					}
				}
				return nil
			}
		}
		return nil
	})
	if err != nil {
		return nil, h.fail(ctx, err)
	}
	if target == nil {
		return nil, authapi.Invalid(fmt.Errorf("no managed database %s on %s to delete, as Dockwell didn't make it", dbName, server.ref.Name))
	}
	edits := []*dockwellv1.Edit{{Resource: target, Delete: true}}
	if extraSecret != nil {
		edits = append(edits, &dockwellv1.Edit{Resource: extraSecret, Delete: true})
	}
	change, err := h.changes.Propose(ctx, summary, edits, nil, changes.Also{})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&dockwellv1.DeleteLogicalDatabaseResponse{Change: change}), nil
}

// ChangeDatabasePassword plans a new generated password for a database's first user,
// in the secret its service starts with, or for a user Dockwell made, in theirs.
// Setting the secret takes in the database and every app that uses it, and the agent
// changes the first user's in the database as it restarts (ADR 0038), as a user's
// own step does for theirs.
func (h *Handler) ChangeDatabasePassword(ctx context.Context, req *connect.Request[dockwellv1.ChangeDatabasePasswordRequest]) (*connect.Response[dockwellv1.ChangeDatabasePasswordResponse], error) {
	m := req.Msg
	if m.GetId() == "" {
		return nil, authapi.Invalid(errors.New("the request names no database. Pass its service's ID, or its name"))
	}
	list, err := h.list(ctx)
	if err != nil {
		return nil, h.fail(ctx, err)
	}
	server, err := h.pick(ctx, list, m.GetId(), m.GetProject(), m.GetEnvironment())
	if err != nil {
		return nil, h.fail(ctx, err)
	}
	engine := database.Of(server.db.GetEngine())
	name, env := server.ref.Name, server.ref.Scope
	if engine.ClickHouse() && (m.GetUser() == "" || m.GetUser() == server.firstUser) {
		change, err := h.changeClickHousePassword(ctx, server, m.GetUser())
		if err != nil {
			return nil, h.fail(ctx, err)
		}
		return connect.NewResponse(&dockwellv1.ChangeDatabasePasswordResponse{Change: change}), nil
	}
	if engine.Kind == dockwellv1.DatabaseEngine_DATABASE_ENGINE_MONGODB {
		// Its root user's password is kept in its data from the first start on, so a
		// new secret alone would no longer sign anyone in (ADR 0038).
		return nil, authapi.Invalid(fmt.Errorf("%s runs MongoDB, and Dockwell can't change its password yet, as MongoDB keeps it in its data. Change it with db.changeUserPassword in mongosh, then set its secret to match", name))
	}
	if engine.Kind == dockwellv1.DatabaseEngine_DATABASE_ENGINE_POSTGRESQL {
		if err := h.refuseIfFailoverSyncStalled(ctx, server.db.GetId(), name); err != nil {
			return nil, err
		}
	}
	whose, secret := m.GetUser(), server.db.GetPasswordSecret()
	if whose == "" {
		if kind, supported := database.ReplicaEngine(engine.Kind); supported && kind != resourcev1.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED {
			replicas, err := h.replicas(ctx, server)
			if err != nil {
				return nil, h.fail(ctx, err)
			}
			if slices.ContainsFunc(replicas, func(r replicaStoreRow) bool { return !r.spec.GetPromoted() }) {
				return nil, replicaProblem("replica_password_in_use", "A replica still uses this administrator password. Remove the replica before changing it")
			}
		}
		if secret == "" {
			return nil, authapi.ReasonError(connect.CodeFailedPrecondition,
				fmt.Errorf("%s's password isn't in a secret of its environment, so Dockwell has none to change. Keep it in a secret on its app's page first", name), "no_secret")
		}
		if engine.SQL() {
			for i := range server.servers {
				on := &server.servers[i]
				s, ok := h.agents.Session(on.ID)
				switch {
				case !ok:
					// Its agent changes the password as the database restarts: one that's
					// away can't say whether it does.
					return nil, authapi.ReasonError(connect.CodeUnavailable,
						fmt.Errorf("%s isn't connected, so Dockwell can't tell whether its agent changes a password in %s as it restarts. Try again once it reconnects", on.Name, engine.Name), "unavailable")
				case !s.FirstPasswords():
					return nil, authapi.ReasonError(connect.CodeFailedPrecondition,
						fmt.Errorf("%s's agent is too old to change a password in %s as it restarts. Update the agent on %s, then try again", on.Name, engine.Name, on.Name), "agent_outdated")
				}
			}
		}
		whose = server.firstUser
	} else {
		if err := database.CheckSQLName("user", whose); err != nil {
			return nil, invalidField("user", err)
		}
		if secret, err = h.userSecret(ctx, env, name, whose); err != nil {
			return nil, h.fail(ctx, err)
		}
	}
	password, err := generate()
	if err != nil {
		return nil, h.fail(ctx, err)
	}
	edits := []*dockwellv1.Edit{{
		Resource: &dockwellv1.ResourceRef{Kind: string(variable.SecretKind), Scope: env, Name: secret},
		Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Secret{Secret: &resourcev1.Secret{Value: password}}},
	}}
	summary := fmt.Sprintf("Change the password of %s in %s", whose, name)
	if whose == "" {
		summary = "Change the password of " + name
	}
	change, err := h.changes.Propose(ctx, summary, edits, nil, changes.Also{})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&dockwellv1.ChangeDatabasePasswordResponse{Change: change}), nil
}

// firstUserOf is who an engine's image makes first, from what its service's
// environment says, as its password secret is theirs: empty for Redis and Valkey,
// which have no users of their own.
func firstUserOf(e *database.Engine, env map[string]string) string {
	switch e.Kind {
	case dockwellv1.DatabaseEngine_DATABASE_ENGINE_POSTGRESQL:
		return cmp.Or(env["POSTGRES_USER"], "postgres")
	case dockwellv1.DatabaseEngine_DATABASE_ENGINE_MYSQL, dockwellv1.DatabaseEngine_DATABASE_ENGINE_MARIADB:
		return "root"
	case dockwellv1.DatabaseEngine_DATABASE_ENGINE_CLICKHOUSE:
		return cmp.Or(env[e.User], "default")
	case dockwellv1.DatabaseEngine_DATABASE_ENGINE_UNSPECIFIED, dockwellv1.DatabaseEngine_DATABASE_ENGINE_REDIS,
		dockwellv1.DatabaseEngine_DATABASE_ENGINE_VALKEY, dockwellv1.DatabaseEngine_DATABASE_ENGINE_MONGODB:
	}
	return ""
}

// userSecret is the secret a user Dockwell made in a database server, by its service's
// name, keeps their password in.
func (h *Handler) userSecret(ctx context.Context, env, server, user string) (string, error) {
	var secret string
	err := h.db.View(ctx, func(tx *store.Tx) error {
		r, err := tx.GetResource(ctx, string(database.UserKind), env, user)
		switch {
		case errors.Is(err, store.ErrNotFound) || err == nil && r.Spec == nil:
			return invalidField("user", fmt.Errorf("%s has no user %s that Dockwell made. Choose one from its Users tab", server, user))
		case err != nil:
			return err
		}
		// A user's spec holds nothing secret, so it's stored as it is.
		spec := &resourcev1.DatabaseUser{}
		if err := proto.Unmarshal(r.Spec, spec); err != nil {
			return fmt.Errorf("can't read the database user %s: %w", user, err)
		}
		if spec.GetService() != server {
			return invalidField("user", fmt.Errorf("the user %s is %s's, not %s's", user, spec.GetService(), server))
		}
		// One taken on for an app is the person's: Dockwell never sets its password
		// (ADR 0084, Connect a database).
		if spec.GetTakenOn() {
			return authapi.ReasonError(connect.CodeFailedPrecondition,
				fmt.Errorf("%s is %s's own user, taken on for an app, so Dockwell doesn't change its password. Change it on %s, then update the password Dockwell keeps for it, which checks it signs in", user, server, server), "taken_on")
		}
		secret = spec.GetPassword()
		return nil
	})
	return secret, err
}

// invalidField is an invalid argument in one field of a request, which its reason
// names, as "invalid_user", so a form can say it beside that field.
func invalidField(field string, err error) *connect.Error {
	return authapi.ReasonError(connect.CodeInvalidArgument, err, "invalid_"+field)
}

// generate makes a password of passwordLength characters, each as likely as any other.
func generate() (string, error) {
	var b strings.Builder
	size := big.NewInt(int64(len(passwordAlphabet)))
	for range passwordLength {
		i, err := rand.Int(rand.Reader, size)
		if err != nil {
			return "", fmt.Errorf("generating a password: %w", err)
		}
		b.WriteByte(passwordAlphabet[i.Int64()])
	}
	return b.String(), nil
}

// pick finds the database a request names, by its service's ID or its name.
func (h *Handler) pick(ctx context.Context, list []*placed, named, project, environment string) (*placed, error) {
	if strings.HasPrefix(named, id.Service+"_") {
		for _, p := range list {
			if p.db.GetId() == named {
				return p, nil
			}
		}
		return nil, notFound(named)
	}
	var tree scope.Tree
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		var err error
		tree, err = scope.Load(ctx, tx)
		return err
	}); err != nil {
		return nil, err
	}
	var found []*placed
	var where []string
	for _, p := range tree.Projects {
		if project != "" && project != p.ID && project != p.Name {
			continue
		}
		for _, e := range p.Environments {
			if environment != "" && environment != e.ID && environment != e.Name {
				continue
			}
			for _, d := range list {
				if d.ref.Scope == e.ID && d.ref.Name == named {
					found = append(found, d)
					where = append(where, p.Name+"/"+e.Name)
				}
			}
		}
	}
	switch len(found) {
	case 0:
		return nil, notFound(named)
	case 1:
		return found[0], nil
	}
	return nil, authapi.Invalid(fmt.Errorf("there's a database called %s in %s. Say which with its project and environment, or pass its ID", named, human.List(where)))
}

func notFound(named string) error {
	return authapi.ReasonError(connect.CodeNotFound, fmt.Errorf("there's no database %s. A database is a service that runs PostgreSQL, MySQL, MariaDB, Redis or Valkey from its official image", named), "not_found")
}

// list reads every service that runs a database, by name, with where each runs.
func (h *Handler) list(ctx context.Context) ([]*placed, error) {
	return h.listWith(ctx, false)
}

func (h *Handler) listWith(ctx context.Context, linkTargets bool) ([]*placed, error) {
	recognise := database.FromSpec
	if linkTargets {
		recognise = database.ForLink
	}
	var out []*placed
	err := h.db.View(ctx, func(tx *store.Tx) error {
		services, err := tx.ListKind(ctx, string(service.Kind))
		if err != nil {
			return err
		}
		specs := make([]store.StoredSpec, len(services))
		ids := make([]string, len(services))
		for i := range services {
			r := &services[i]
			specs[i] = store.StoredSpec{At: store.InRevision(r.ID, r.Kind, r.Revision), Spec: r.Spec}
			ids[i] = r.ID
		}
		decoded, unreadable, err := h.keeper.DecodeEach(ctx, tx, specs)
		if err != nil {
			return err
		}
		deployments, err := tx.LatestDeployments(ctx, ids)
		if err != nil {
			return err
		}
		servers, err := tx.ListServers(ctx)
		if err != nil {
			return err
		}
		byID := map[string]store.Server{}
		for i := range servers {
			if servers[i].RevokedAt == nil {
				byID[servers[i].ID] = servers[i]
			}
		}
		// A user's spec holds nothing secret, so it's stored as it is.
		made, err := tx.ListKind(ctx, string(database.UserKind))
		if err != nil {
			return err
		}
		users := map[string][]string{}
		unprefixed := map[string]bool{}
		prefixed := map[string][]string{}
		for i := range made {
			u := &made[i]
			spec := &resourcev1.DatabaseUser{}
			if err := proto.Unmarshal(u.Spec, spec); err != nil {
				return fmt.Errorf("can't read the database user %s: %w", u.Name, err)
			}
			key := u.Scope + "/" + spec.GetService()
			users[key] = append(users[key], u.ID+"@"+strconv.Itoa(u.Revision))
			unprefixed[key] = unprefixed[key] || spec.GetKeyPrefix() == ""
			if spec.GetKeyPrefix() != "" {
				prefixed[key] = append(prefixed[key], u.Name)
			}
		}
		logicals, err := tx.ListKind(ctx, string(database.LogicalKind))
		if err != nil {
			return err
		}
		for i := range logicals {
			l := &logicals[i]
			spec := &resourcev1.LogicalDatabase{}
			if err := proto.Unmarshal(l.Spec, spec); err != nil {
				return fmt.Errorf("can't read the logical database %s: %w", l.Name, err)
			}
			key := l.Scope + "/" + spec.GetService()
			users[key] = append(users[key], l.ID+"@"+strconv.Itoa(l.Revision))
		}
		inScope := map[string][]string{}
		for i := range services {
			inScope[services[i].Scope] = append(inScope[services[i].Scope], services[i].Name)
		}
		pins := map[string]*resourcev1.CatalogPin{}
		for i := range services {
			r := &services[i]
			if unreadable[i] != nil {
				// ListServices says which can't be read, and why.
				continue
			}
			svc, ok := decoded[i].(*resourcev1.Service)
			if !ok {
				continue
			}
			f, ok := recognise(svc)
			if !ok {
				continue
			}
			db := &dockwellv1.Database{
				Id:             r.ID,
				Resource:       resourcepb.Ref(resource.Ref{Kind: resource.Kind(r.Kind), Scope: r.Scope, Name: r.Name}),
				Engine:         f.Engine.Kind,
				Image:          svc.GetApp().GetImage(),
				Version:        database.Version(svc.GetApp().GetImage()),
				Volume:         f.Volume,
				VolumeExternal: f.External,
				Port:           f.Port,
				HttpPort:       f.HTTPPort,
				Host:           cmp.Or(svc.GetApp().GetPostgresPrimaryAddress(), r.Name),
				PasswordSecret: f.PasswordSecret,
			}
			for _, name := range inScope[r.Scope] {
				if name != r.Name {
					db.Beside = append(db.Beside, name)
				}
			}
			if f.Volume != "" && !f.External {
				v, err := tx.GetResource(ctx, "volume", r.Scope, f.Volume)
				switch {
				case err == nil && v.Spec != nil:
					db.VolumeId = v.ID
				case err != nil && !errors.Is(err, store.ErrNotFound):
					return err
				}
			}
			pin, ok := pins[r.Scope]
			if !ok {
				if pin, err = catalogPin(ctx, tx, r.Scope); err != nil {
					return err
				}
				pins[r.Scope] = pin
			}
			db.CatalogEntry = pin.GetEntry()
			p := &placed{
				db: db, ref: resource.Ref{Kind: resource.Kind(r.Kind), Scope: r.Scope, Name: r.Name}, made: strconv.Itoa(r.Revision), pin: pin,
				firstUser: firstUserOf(f.Engine, svc.GetApp().GetEnv()), unguarded: f.Unguarded, unprefixed: unprefixed[r.Scope+"/"+r.Name], prefixed: prefixed[r.Scope+"/"+r.Name],
				spec: svc, revision: r.Revision,
			}
			for _, u := range users[r.Scope+"/"+r.Name] {
				p.made += " " + u
			}
			for _, d := range deployments[r.ID] { //nolint:gocritic // a few rows, read once
				if s, ok := byID[d.Server]; ok && d.State != store.DeploymentSuperseded {
					p.servers = append(p.servers, s)
				}
			}
			slices.SortFunc(p.servers, func(a, b store.Server) int { return cmp.Compare(a.Name, b.Name) })
			out = append(out, p)
		}
		return h.externalAccess(ctx, tx, out)
	})
	slices.SortStableFunc(out, func(a, b *placed) int { return cmp.Compare(a.ref.Name, b.ref.Name) })
	return out, err
}

// catalogPin is the catalog install's pin for the environment's project, or nil.
func catalogPin(ctx context.Context, tx *store.Tx, environment string) (*resourcev1.CatalogPin, error) {
	env, err := tx.GetResourceByID(ctx, environment)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	project, err := tx.GetResourceByID(ctx, env.Scope)
	if errors.Is(err, store.ErrNotFound) || err == nil && project.Spec == nil {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// A project is never sealed (ADR 0022).
	spec := &resourcev1.Project{}
	if err := proto.Unmarshal(project.Spec, spec); err != nil {
		return nil, fmt.Errorf("can't read the project %s: %w", project.Name, err)
	}
	return spec.GetCatalog(), nil
}

// complete adds what's not in the store: each database's newest backups, and what
// each says of itself on its servers.
func (h *Handler) complete(ctx context.Context, list []*placed) error {
	for _, p := range list {
		if p.db.GetVolumeId() == "" {
			continue
		}
		res, err := h.backups.ListBackups(ctx, connect.NewRequest(&dockwellv1.ListBackupsRequest{VolumeId: p.db.GetVolumeId(), PageSize: backupsRead}))
		if errors.Is(err, context.Canceled) {
			return err
		}
		if err != nil {
			// One database's backups that can't be read cost it its backups, not the list.
			h.logger.WarnContext(ctx, "can't read a database's backups", slog.String("database", p.db.GetId()), slog.String("error", err.Error()))
			continue
		}
		for _, b := range res.Msg.GetBackups() {
			if b.GetState() == dockwellv1.BackupState_BACKUP_STATE_DONE {
				p.db.NewestBackup = b
				break
			}
			if p.db.LatestBackup == nil {
				p.db.LatestBackup = b
			}
		}
	}
	h.read(ctx, list)
	return h.made(ctx, list)
}

// made marks the users Dockwell made in each database, with the secret each signs in
// with and the services that use it. A spec of a database user holds nothing secret,
// so it's stored as it is. Its first user, whose password is in the database's own
// secret, is marked the same way, so Users says what Connect says (#798).
func (h *Handler) made(ctx context.Context, list []*placed) error {
	byScope := map[string][]*placed{}
	for _, p := range list {
		byScope[p.ref.Scope] = append(byScope[p.ref.Scope], p)
	}
	return h.db.View(ctx, func(tx *store.Tx) error {
		// Collect active links pointing to logical databases so the UI knows which
		// apps depend on each logical database (respecting caller visibility).
		linkedBy := map[string][]string{} // key: meetsEnv+"/"+service+"/"+dbName
		linkedApps := map[string][]*dockwellv1.DatabaseLinkedApp{}
		clickHouseApps := map[string][]string{} // key: meetsEnv+"/"+service+"/"+user
		if tree, err := scope.Load(ctx, tx); err == nil {
			visible := place.Reachable(ctx, tree)
			envProject := map[string]string{}
			visibleEnv := map[string]bool{}
			envOf := map[string]linkedPlace{}
			for _, p := range visible.Projects {
				for _, e := range p.Environments {
					visibleEnv[e.ID] = true
					envProject[e.ID] = p.Name
					envOf[e.ID] = linkedPlace{project: p.ID, projectName: cmp.Or(p.DisplayName, p.Name), environment: cmp.Or(e.DisplayName, e.Name)}
				}
			}
			reach := map[string][]*dockwellv1.LinkReach{}
			if h.reachByLink != nil {
				reach = h.reachByLink()
			}
			if links, err := tx.ListKind(ctx, linkKind); err == nil {
				var stored []store.StoredSpec
				var live []store.Resource
				for _, r := range links {
					if r.Spec != nil {
						stored = append(stored, store.StoredSpec{At: store.InRevision(r.ID, r.Kind, r.Revision), Spec: r.Spec})
						live = append(live, r)
					}
				}
				if decoded, _, err := h.keeper.DecodeEach(ctx, tx, stored); err == nil {
					for i, spec := range decoded {
						l, ok := spec.(*resourcev1.Link)
						if !ok || l.GetService() == "" || l.GetDatabaseName() == "" {
							continue
						}
						meets := cmp.Or(l.GetMeetsEnvironment(), live[i].Scope)
						key := meets + "/" + l.GetService() + "/" + l.GetDatabaseName()
						label := "another project"
						if visibleEnv[live[i].Scope] {
							label = cmp.Or(envProject[live[i].Scope], live[i].Name)
						}
						if !slices.Contains(linkedBy[key], label) {
							linkedBy[key] = append(linkedBy[key], label)
						}
						if where, ok := envOf[live[i].Scope]; ok {
							app, err := h.linkedApp(ctx, tx, live[i], l, where)
							if err != nil {
								return err
							}
							app.Reach = reach[live[i].Scope+"/"+live[i].Name]
							linkedApps[key] = append(linkedApps[key], app)
						}
						if l.GetDedicatedUser() {
							linkEnv := live[i].Scope
							apps := []string{label}
							if visibleEnv[linkEnv] {
								names := make([]string, 0, len(l.GetSets()))
								for _, set := range l.GetSets() {
									names = append(names, set.GetName())
								}
								uses, err := tx.UsersOf(ctx, linkEnv, "", names...)
								if err != nil {
									return err
								}
								apps = nil
								for i := range uses {
									used := &uses[i]
									if used.Scope == linkEnv && used.Kind == string(service.Kind) {
										if linkEnv == meets {
											apps = append(apps, used.Name)
										} else {
											apps = append(apps, label+"/"+used.Name)
										}
									}
								}
							}
							userKey := meets + "/" + l.GetService() + "/" + l.GetUser()
							clickHouseApps[userKey] = append(clickHouseApps[userKey], apps...)
						}
					}
				}
			}
		}
		for env, dbs := range byScope {
			uses, err := tx.UsersOf(ctx, env, string(variable.SecretKind))
			if err != nil {
				return err
			}
			varUses, err := tx.UsersOf(ctx, env, string(variable.VariableKind))
			if err != nil {
				return err
			}
			// Find services that use a secret or variable directly or through derived
			// secrets/variables, excluding own (the database server itself).
			usedByKind := func(startKind, startName, own string) []string {
				type node struct{ kind, name string }
				visited := map[node]bool{{startKind, startName}: true}
				queue := []node{{startKind, startName}}
				var out []string
				for len(queue) > 0 {
					cur := queue[0]
					queue = queue[1:]
					list := uses
					if cur.kind == string(variable.VariableKind) {
						list = varUses
					}
					for j := range list {
						if list[j].Uses.Name != cur.name {
							continue
						}
						switch list[j].Kind {
						case string(service.Kind):
							if list[j].Name != own && !slices.Contains(out, list[j].Name) {
								out = append(out, list[j].Name)
							}
						case string(variable.SecretKind), string(variable.VariableKind):
							next := node{list[j].Kind, list[j].Name}
							if !visited[next] {
								visited[next] = true
								queue = append(queue, next)
							}
						}
					}
				}
				return out
			}
			usedBy := func(secret, own string) []string {
				return usedByKind(string(variable.SecretKind), secret, own)
			}
			// Decode secrets and variables in env to detect connection URLs/DSNs that
			// name any database on these servers so LinkedBy reflects secret usage (H3).
			type namedVal struct {
				kind, name string
				spec       proto.Message
			}
			var envVals []namedVal
			for _, kind := range []resource.Kind{variable.SecretKind, variable.VariableKind} {
				rawList, err := tx.ListResources(ctx, env, string(kind))
				if err != nil {
					return err
				}
				var stored []store.StoredSpec
				var live []store.Resource
				for j := range rawList {
					if rawList[j].Spec != nil {
						stored = append(stored, store.StoredSpec{At: store.InRevision(rawList[j].ID, rawList[j].Kind, rawList[j].Revision), Spec: rawList[j].Spec})
						live = append(live, rawList[j])
					}
				}
				if len(stored) > 0 {
					if decoded, _, derr := h.keeper.DecodeEach(ctx, tx, stored); derr == nil {
						for j, sp := range decoded {
							if sp != nil {
								envVals = append(envVals, namedVal{kind: string(kind), name: live[j].Name, spec: sp})
							}
						}
					}
				}
			}
			valNamesDB := func(spec proto.Message, hosts []string, dbName string) bool {
				switch v := spec.(type) {
				case *resourcev1.Secret:
					if database.ValueNamesDatabaseHosts(v.GetValue(), hosts, dbName) {
						return true
					}
					if t := v.GetFrom().GetTemplate(); t != nil && database.ValueNamesDatabaseHosts(t.GetText(), hosts, dbName) {
						return true
					}
				case *resourcev1.Variable:
					if database.ValueNamesDatabaseHosts(v.GetValue(), hosts, dbName) {
						return true
					}
					if t := v.GetFrom().GetTemplate(); t != nil && database.ValueNamesDatabaseHosts(t.GetText(), hosts, dbName) {
						return true
					}
				}
				return false
			}
			// Decode services in env so plain env vars (DB_NAME, POSTGRES_DB, MYSQL_DATABASE),
			// aliases, and admin-credential apps also surface in LinkedBy (H3).
			type decodedSvc struct {
				name string
				spec *resourcev1.Service
			}
			var envSvcs []decodedSvc
			if rawSvcs, serr := tx.ListResources(ctx, env, string(service.Kind)); serr == nil {
				var stored []store.StoredSpec
				var live []store.Resource
				for j := range rawSvcs {
					if rawSvcs[j].Spec != nil {
						stored = append(stored, store.StoredSpec{At: store.InRevision(rawSvcs[j].ID, rawSvcs[j].Kind, rawSvcs[j].Revision), Spec: rawSvcs[j].Spec})
						live = append(live, rawSvcs[j])
					}
				}
				if len(stored) > 0 {
					if decoded, _, derr := h.keeper.DecodeEach(ctx, tx, stored); derr == nil {
						for j, sp := range decoded {
							if s, ok := sp.(*resourcev1.Service); ok {
								envSvcs = append(envSvcs, decodedSvc{name: live[j].Name, spec: s})
							}
						}
					}
				}
			}
			valByKey := map[string][]string{} // "secret/name" or "variable/name" -> values/templates
			for _, nv := range envVals {
				var vals []string
				switch v := nv.spec.(type) {
				case *resourcev1.Secret:
					if v.GetValue() != "" {
						vals = append(vals, v.GetValue())
					}
					if t := v.GetFrom().GetTemplate(); t != nil && t.GetText() != "" {
						vals = append(vals, t.GetText())
					}
				case *resourcev1.Variable:
					if v.GetValue() != "" {
						vals = append(vals, v.GetValue())
					}
					if t := v.GetFrom().GetTemplate(); t != nil && t.GetText() != "" {
						vals = append(vals, t.GetText())
					}
				}
				valByKey[nv.kind+"/"+nv.name] = vals
			}
			appendUnique := func(dst *[]string, items []string) {
				for _, item := range items {
					if !slices.Contains(*dst, item) {
						*dst = append(*dst, item)
					}
				}
			}
			for _, p := range dbs {
				secret := p.db.GetPasswordSecret()
				hosts := []string{p.ref.Name, p.ref.Name + "-1", env + "-" + p.ref.Name + "-1"}
				for _, sv := range envSvcs {
					if sv.name != p.ref.Name {
						continue
					}
					app := sv.spec.GetApp()
					for _, a := range app.GetAliases() {
						appendUnique(&hosts, []string{a})
					}
					for _, a := range app.GetNetworkAliases() {
						appendUnique(&hosts, []string{a})
					}
					if hn := app.GetHostname(); hn != "" {
						appendUnique(&hosts, []string{hn})
					}
				}
				var adminApps []string
				if secret != "" {
					adminApps = usedBy(secret, p.ref.Name)
				}
				for _, r := range p.db.GetReadings() {
					if secret != "" {
						for _, a := range r.GetUsers() {
							if r.GetUser() != "" && a.GetName() == r.GetUser() && a.GetSecret() == "" {
								a.Secret, a.UsedBy = secret, adminApps
							}
						}
					}
					for _, d := range r.GetDatabases() {
						dbName := d.GetName()
						if linked := linkedBy[env+"/"+p.ref.Name+"/"+dbName]; len(linked) > 0 {
							d.LinkedBy = slices.Clone(linked)
						}
						d.Linked = linkedApps[env+"/"+p.ref.Name+"/"+dbName]
						for _, nv := range envVals {
							if valNamesDB(nv.spec, hosts, dbName) {
								appendUnique(&d.LinkedBy, usedByKind(nv.kind, nv.name, p.ref.Name))
							}
						}
						for _, sv := range envSvcs {
							if sv.name == p.ref.Name {
								continue
							}
							usesAdmin := slices.Contains(adminApps, sv.name)
							reaches := usesAdmin
							namesDB := false
							namesOther := false
							checkVal := func(k, v string) {
								if database.ValueNamesDatabaseHosts(v, hosts, dbName) {
									namesDB = true
									reaches = true
								}
								if database.ValueReachesHost(v, hosts) {
									reaches = true
								}
								trimmed := strings.TrimSpace(v)
								if trimmed == dbName {
									namesDB = true
								}
								if database.ValueNamesOtherDatabase(v, hosts, dbName) ||
									(database.IsDBNameEnvKey(k) && trimmed != "" && trimmed != dbName) {
									namesOther = true
								}
							}
							for k, v := range sv.spec.GetApp().GetEnv() {
								checkVal(k, v)
							}
							for k, vn := range sv.spec.GetVariables() {
								for _, v := range valByKey[string(variable.VariableKind)+"/"+cmp.Or(vn, k)] {
									checkVal(k, v)
								}
							}
							for k, sn := range sv.spec.GetSecrets() {
								for _, v := range valByKey[string(variable.SecretKind)+"/"+cmp.Or(sn, k)] {
									checkVal(k, v)
								}
							}
							if (reaches && namesDB) || (usesAdmin && !namesOther) {
								appendUnique(&d.LinkedBy, []string{sv.name})
							}
						}
					}
				}
			}
			users, err := tx.ListResources(ctx, env, string(database.UserKind))
			if err != nil {
				return err
			}
			for i := range users {
				u := &users[i]
				spec := &resourcev1.DatabaseUser{}
				if err := proto.Unmarshal(u.Spec, spec); err != nil {
					return fmt.Errorf("can't read the database user %s: %w", u.Name, err)
				}
				usedByApps := usedBy(spec.GetPassword(), spec.GetService())
				ownedDB := database.Owned(u.Name, spec)
				for _, p := range dbs {
					if p.ref.Name != spec.GetService() {
						continue
					}
					for _, r := range p.db.GetReadings() {
						for _, a := range r.GetUsers() {
							if a.GetName() == u.Name {
								a.Secret, a.UsedBy, a.ResourceId = spec.GetPassword(), usedByApps, u.ID
								if p.db.GetEngine() == dockwellv1.DatabaseEngine_DATABASE_ENGINE_CLICKHOUSE {
									a.Databases = []string{ownedDB}
									appendUnique(&a.UsedBy, clickHouseApps[env+"/"+p.ref.Name+"/"+u.Name])
								}
							}
						}
						if !spec.GetTakenOn() {
							for _, d := range r.GetDatabases() {
								if d.GetName() == ownedDB {
									if d.GetResourceId() == "" {
										d.ResourceId, d.ResourceKind = u.ID, string(database.UserKind)
									}
									appendUnique(&d.LinkedBy, usedByApps)
								}
							}
						}
					}
				}
			}
			logicals, err := tx.ListResources(ctx, env, string(database.LogicalKind))
			if err != nil {
				return err
			}
			for i := range logicals {
				l := &logicals[i]
				spec := &resourcev1.LogicalDatabase{}
				if err := proto.Unmarshal(l.Spec, spec); err != nil {
					return fmt.Errorf("can't read the logical database %s: %w", l.Name, err)
				}
				dbName := database.LogicalName(l.Name, spec)
				for _, p := range dbs {
					if p.ref.Name != spec.GetService() {
						continue
					}
					for _, r := range p.db.GetReadings() {
						for _, d := range r.GetDatabases() {
							if d.GetName() == dbName {
								d.ResourceId, d.ResourceKind = l.ID, string(database.LogicalKind)
								if d.GetOwner() == "" && spec.GetOwner() != "" {
									d.Owner = spec.GetOwner()
								}
							}
						}
					}
				}
			}
		}
		return nil
	})
}

// read asks each server about its databases at once, all servers together, and
// keeps what each said for keepFor.
func (h *Handler) read(ctx context.Context, list []*placed) {
	type ask struct {
		server store.Server
		dbs    []*placed
	}
	byServer := map[string]*ask{}
	var order []string
	now := h.now()
	for _, p := range list {
		for i := range p.servers {
			s := p.servers[i]
			if r, ok := h.fresh(s.ID, p.db.GetId(), p.made, now); ok {
				p.db.Readings = append(p.db.Readings, r)
				continue
			}
			a := byServer[s.ID]
			if a == nil {
				a = &ask{server: s}
				byServer[s.ID] = a
				order = append(order, s.ID)
			}
			a.dbs = append(a.dbs, p)
		}
	}
	readings := make([][]*dockwellv1.DatabaseReading, len(order))
	var wg sync.WaitGroup
	for i, server := range order {
		a := byServer[server]
		wg.Go(func() { readings[i] = h.ask(ctx, a.server, a.dbs) })
	}
	wg.Wait()
	for i, server := range order {
		for j, p := range byServer[server].dbs {
			p.db.Readings = append(p.db.Readings, readings[i][j])
		}
	}
	for _, p := range list {
		slices.SortFunc(p.db.Readings, func(a, b *dockwellv1.DatabaseReading) int { return cmp.Compare(a.GetServerName(), b.GetServerName()) })
	}
}

// fresh is a reading taken a moment ago, of the database as Dockwell last changed it.
func (h *Handler) fresh(server, db, made string, now time.Time) (*dockwellv1.DatabaseReading, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	k, ok := h.kept[server+"/"+db]
	if !ok || now.Sub(k.at) >= keepFor || k.made != made {
		return nil, false
	}
	return proto.CloneOf(k.reading), true
}

// ask asks one server about its databases, and says for each why it couldn't.
func (h *Handler) ask(ctx context.Context, server store.Server, dbs []*placed) []*dockwellv1.DatabaseReading {
	out := make([]*dockwellv1.DatabaseReading, len(dbs))
	call := &agentv1.DatabaseCall{}
	for _, p := range dbs {
		call.Databases = append(call.Databases, &agentv1.DatabaseAsked{Service: resourcepb.Ref(p.ref), Engine: p.db.GetEngine()})
	}
	at := h.now()
	why := ""
	// What a server that isn't connected says costs nothing to ask again, and it may
	// be back in a moment.
	keep := true
	var got *agentv1.DatabaseResult
	if s, ok := h.agents.Session(server.ID); !ok {
		why, keep = server.Name+" isn't connected, so it can't say how its databases are", false
	} else {
		ctx, cancel := context.WithTimeout(ctx, askWait)
		var err error
		got, err = s.Databases(ctx, call)
		cancel()
		switch {
		case errors.Is(err, resource.ErrNotConnected), errors.Is(err, resource.ErrLost):
			why, keep = server.Name+" isn't connected, so it can't say how its databases are", false
		case errors.Is(err, context.DeadlineExceeded):
			why = fmt.Sprintf("%s didn't answer within %s", server.Name, askWait)
		case err != nil:
			plain, _ := resource.Explain(err)
			why = fmt.Sprintf("%s can't read its databases: %s", server.Name, strings.TrimSuffix(plain, "."))
		}
	}
	// A reader that left took the answer with it.
	keep = keep && ctx.Err() == nil
	topologies := map[string]store.MongoTopology{}
	versions := map[string]store.RedisVersion{}
	for i, p := range dbs {
		r := &dockwellv1.DatabaseReading{Unread: why}
		if why == "" {
			r = got.GetReadings()[i]
		}
		r.ServerId, r.ServerName, r.ReadTime = server.ID, server.Name, timestamppb.New(at)
		out[i] = r
		if keep && r.GetUnread() == "" {
			if p.db.GetEngine() == dockwellv1.DatabaseEngine_DATABASE_ENGINE_MONGODB {
				topologies[p.db.GetId()] = store.MongoTopology{ReplicaSet: r.GetReplicaSet() != "", Revision: p.revision, ReadAt: at}
			}
			if image := p.spec.GetApp().GetImage(); p.db.GetEngine() == dockwellv1.DatabaseEngine_DATABASE_ENGINE_REDIS &&
				len(p.servers) == 1 && r.GetVersion() != "" && database.RedisLinkVersionNeedsReading(image) {
				versions[p.db.GetId()] = store.RedisVersion{Image: image, Version: r.GetVersion(), ReadAt: at}
			}
		}
	}
	if len(topologies)+len(versions) > 0 {
		err := h.db.Update(ctx, func(tx *store.Tx) error {
			for service, topology := range topologies {
				if err := tx.KeepMongoTopology(ctx, service, topology); err != nil {
					return err
				}
			}
			for service, version := range versions {
				if err := tx.KeepRedisVersion(ctx, service, version); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil && h.logger != nil {
			h.logger.WarnContext(ctx, "can't keep database readings for link checks", "error", err)
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for i, p := range dbs {
		r := out[i]
		if fcv := r.GetFeatureCompatibility(); fcv != "" {
			h.features[p.db.GetId()] = fcv
		}
		if keep {
			h.kept[server.ID+"/"+p.db.GetId()] = keptReading{reading: proto.CloneOf(r), at: at, made: p.made}
		}
	}
	for k, v := range h.kept {
		if at.Sub(v.at) >= keepFor {
			delete(h.kept, k)
		}
	}
	return out
}

// LastFeatures is the feature compatibility version a service's database said in its
// last reading since the control plane started, or "" where none did.
func (h *Handler) LastFeatures(serviceID string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.features[serviceID]
}

// fail turns what went wrong into what the API says. An error made for the caller
// passes through as it is.
func (h *Handler) fail(ctx context.Context, err error) error {
	var cerr *connect.Error
	if errors.As(err, &cerr) {
		return err
	}
	if errors.Is(err, context.Canceled) {
		return connect.NewError(connect.CodeCanceled, err)
	}
	h.logger.ErrorContext(ctx, "a database call failed", slog.String("error", err.Error()))
	return connect.NewError(connect.CodeInternal, errors.New("the control plane couldn't read its databases; try again, and check its logs if it keeps failing"))
}
