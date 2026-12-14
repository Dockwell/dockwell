// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	catalogv1 "github.com/dockwell/dockwell/gen/dockwell/catalog/v1alpha1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/catalog"
	"github.com/dockwell/dockwell/internal/control/changes"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/backuppolicy"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/resource/variable"
	"github.com/dockwell/dockwell/internal/resource/volume"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/secrets"
	"github.com/dockwell/dockwell/internal/secrets/secretstest"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

type replicaOperation = agentv1.PostgresReplicaCall_Operation

type replicaProposal struct {
	revision.Proposal
	store     *store.DB
	mu        sync.Mutex
	started   []string
	discarded []string
	onStart   func(context.Context, string, revision.By) error
	onDiscard func(context.Context, string, revision.By) error
	onChange  func(context.Context, string) (*revision.Record, error)
}

func (p *replicaProposal) Propose(_ context.Context, proposal revision.Proposal) (*revision.Plan, error) {
	p.Proposal = proposal
	return &revision.Plan{Change: "chg_replica", Notes: proposal.Notes}, nil
}

func (p *replicaProposal) Start(ctx context.Context, changeID string, by revision.By) error {
	p.started = append(p.started, changeID)
	if p.onStart != nil {
		return p.onStart(ctx, changeID, by)
	}
	return nil
}

func (p *replicaProposal) Discard(ctx context.Context, changeID string, by revision.By) error {
	p.mu.Lock()
	p.discarded = append(p.discarded, changeID)
	cb := p.onDiscard
	p.mu.Unlock()
	if cb != nil {
		return cb(ctx, changeID, by)
	}
	return nil
}

func (p *replicaProposal) Change(ctx context.Context, changeID string) (*revision.Record, error) {
	if p.onChange != nil {
		return p.onChange(ctx, changeID)
	}
	if p.store != nil && changeID != "" {
		var rec *revision.Record
		err := p.store.View(ctx, func(tx *store.Tx) error {
			ch, err := tx.GetChange(ctx, changeID)
			if err != nil {
				return err
			}
			rec = &revision.Record{ID: ch.ID, State: ch.State, Error: ch.Error}
			return nil
		})
		if err == nil && rec != nil {
			return rec, nil
		}
	}
	return &revision.Record{ID: changeID, State: store.ChangeApplied}, nil
}

func (*replicaProposal) PlanPromotionRecovery(context.Context, string, string, revision.Proposal) (*revision.Plan, error) {
	return nil, errors.New("unexpected failover recovery plan")
}

func (*replicaProposal) Resume(context.Context) error { return nil }

type replicaChangeAPI struct{}

func (replicaChangeAPI) Propose(context.Context, string, []*v1.Edit, func(*scope.ChoiceError, string) string, changes.Also) (*v1.Change, error) {
	return nil, errors.New("expected a typed replica proposal")
}

func (replicaChangeAPI) Planned(_ context.Context, propose func(revision.By) (*revision.Plan, error)) (*v1.Change, error) {
	plan, err := propose(revision.By{})
	if err != nil {
		return nil, err
	}
	return &v1.Change{Id: plan.Change}, nil
}

type replicaFixture struct {
	*Handler
	store  *store.DB
	plans  *replicaProposal
	up     map[string]bool
	calls  []replicaOperation
	callMu sync.Mutex
	ask    func(string, *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error)
}

func newReplicaFixture(t *testing.T, backend store.Backend) *replicaFixture {
	t.Helper()
	db, _ := storetest.Open(t, backend)
	return newReplicaFixtureOnStore(t, db)
}

func newReplicaFixtureOnStore(t *testing.T, db *store.DB) *replicaFixture {
	t.Helper()
	kinds := resource.NewRegistry(pgreplica.Type{}, &service.Driver{}, &database.UserDriver{}, &database.LogicalDriver{}, variable.Type{}, variable.SecretType{})
	f := &replicaFixture{
		store: db, plans: &replicaProposal{store: db},
		up:      map[string]bool{"srv_primary": true, "srv_standby": true, "srv_other": true},
		Handler: New(replicaChangeAPI{}, nil, nil, db, secretstest.Keeper(db, kinds), slog.New(slog.DiscardHandler)),
	}
	f.replicaEngine = f.plans
	f.replicaConnected = func(server string) bool { return f.up[server] }
	f.now = func() time.Time { return time.Unix(1770000000, 0) }
	f.replicaRPC = func(_ context.Context, server string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		f.callMu.Lock()
		f.calls = append(f.calls, call.GetOperation())
		f.callMu.Unlock()
		if !f.up[server] {
			return nil, resource.ErrNotConnected
		}
		if f.ask != nil {
			return f.ask(server, call)
		}
		return &agentv1.PostgresReplicaResult{}, nil
	}
	if err := db.Update(t.Context(), func(tx *store.Tx) error {
		for _, server := range []string{"srv_primary", "srv_standby", "srv_other"} {
			if err := tx.CreateServer(t.Context(), store.Server{ID: server, Name: server, CertSerial: server, CreatedAt: f.now(), CertNotAfter: f.now()}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return f
}

const (
	replicaEnv   = "env_fixture"
	replicaImage = "postgres:17.11@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

func (f *replicaFixture) save(t *testing.T, kind, environment, name, resourceID string, data proto.Message, server string, uses ...store.Use) {
	t.Helper()
	ctx := t.Context()
	encoded, err := proto.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.Revise(ctx, func(tx *store.RevisionTx) error {
		change := id.New(id.Change)
		if err := tx.CreateChange(ctx, store.Change{ID: change, Summary: "Replica fixture", State: store.ChangeApplied, Plan: []byte("{}"), CreatedAt: f.now()}); err != nil {
			return err
		}
		if kind == "service" || kind == "volume" || kind == string(pgreplica.Kind) || kind == string(variable.SecretKind) {
			number := 1
			if old, err := tx.GetResourceByID(ctx, resourceID); err == nil {
				number = old.Revision + 1
			} else if !errors.Is(err, store.ErrNotFound) {
				return err
			}
			plain := encoded
			var err error
			encoded, err = f.keeper.(*secrets.Keeper).Seal(ctx, tx.Tx, store.InRevision(resourceID, kind, number), plain)
			if err != nil {
				return err
			}
		}
		r, err := tx.AddRevision(ctx, store.NewRevision{Kind: kind, Scope: environment, Name: name, ID: resourceID, Spec: encoded, Change: change, At: f.now(), Uses: uses})
		if err != nil || server == "" {
			return err
		}
		if err := tx.PlaceRevision(ctx, r.ID, r.Revision, []string{server}, f.now()); err != nil {
			return err
		}
		return tx.SetDeploymentState(ctx, store.Deployment{ResourceID: r.ID, Server: server, Revision: r.Revision, State: store.DeploymentLive, UpdatedAt: f.now()})
	}); err != nil {
		t.Fatal(err)
	}
}

func fixtureReplica() *spec.PostgresReplica {
	return &spec.PostgresReplica{
		DatabaseId: "svc_database", Service: "db", PrimaryServer: "srv_primary", Server: "srv_standby",
		PrimaryContainer: "primary-container", PrimaryAddress: "10.112.0.2", PrimaryVolume: "primary-volume",
		Image: replicaImage, Major: 17, Port: 5432, FirstUser: "postgres", Password: strings.Repeat("p", 32),
		Slot: "dw_rep_1234567890abcdef12345678", WalLimitMib: 128, ReviewedWalCapMib: proto.Int64(128),
	}
}

func fixturePrimary() *spec.Service {
	return &spec.Service{Runs: &spec.Service_App{App: &spec.Container{
		Image:  replicaImage,
		Mounts: []*spec.Mount{{Target: "/var/lib/postgresql/data", Source: &spec.Mount_Volume{Volume: "data"}}},
	}}}
}

func TestRebuildSeedDoesNotRequireTheFailoverLeaseKey(t *testing.T) {
	f := newReplicaFixture(t, store.SQLite)
	p := fixtureReplica()
	p.AutomaticFailover, p.Synchronous, p.FailoverGeneration = true, true, 3
	p.FailoverLeaseKey = []byte(strings.Repeat("k", 32))
	f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		seed := call.GetReplica()
		if call.GetOperation() != agentv1.PostgresReplicaCall_OPERATION_SEED || len(seed.GetFailoverLeaseKey()) != 0 {
			t.Fatal("unexpected seed operation or leaked lease key")
		}
		if seed.GetPassword() != p.GetPassword() {
			t.Fatal("seed lost the replication password")
		}
		// ReplicaRuntime.seed validates the spec it receives before touching Docker.
		return &agentv1.PostgresReplicaResult{}, (pgreplica.Type{}).Validate(seed)
	}
	if _, err := f.replicaCall(t.Context(), p.GetServer(), replicaEnv, agentv1.PostgresReplicaCall_OPERATION_SEED, p, ""); err != nil {
		t.Fatalf("seeding a rebuilt replica before re-arming: %v", err)
	}
	if !p.GetAutomaticFailover() || !p.GetSynchronous() || p.GetFailoverGeneration() != 3 || len(p.GetFailoverLeaseKey()) != 32 {
		t.Fatal("seed changed the reviewed failover configuration")
	}
}

func (f *replicaFixture) operations(t *testing.T, want ...replicaOperation) {
	t.Helper()
	if !slices.Equal(f.calls, want) {
		t.Errorf("agent operation order = %v, want %v", f.calls, want)
	}
	f.calls = nil
}

func TestReplicaCleanupDropsWALBeforeWaitingForTheStandby(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		ctx := t.Context()
		f := newReplicaFixture(t, backend)
		p := fixtureReplica()
		f.up[p.GetServer()] = false
		message, err := f.applyReplica(ctx, replicaEnv, p, nil)
		if err != nil || !strings.Contains(message, "when its server returns") {
			t.Fatalf("removal while the standby is missing = %q, %v", message, err)
		}
		f.operations(t, agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS, agentv1.PostgresReplicaCall_OPERATION_DEAUTHORIZE, agentv1.PostgresReplicaCall_OPERATION_REMOVE)
		f.retryReplicaJobs(ctx)
		f.operations(t)
		f.up[p.GetServer()] = true
		f.retryReplicaJobs(ctx)
		f.operations(t, agentv1.PostgresReplicaCall_OPERATION_REMOVE)
		f.retryReplicaJobs(ctx)
		f.operations(t)

		inspected := &agentv1.PostgresReplicaResult{
			Address: p.GetPrimaryAddress(), Port: p.GetPort(), Major: p.GetMajor(), Image: p.GetImage(),
			WalLimitMib: p.GetWalLimitMib(), CurrentRetention: p.ReviewedWalCapMib, ReviewsWalRetention: true,
		}
		f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
			switch call.GetOperation() {
			case agentv1.PostgresReplicaCall_OPERATION_INSPECT_PRIMARY:
				return inspected, nil
			case agentv1.PostgresReplicaCall_OPERATION_PREPARE:
				if call.GetReplica().GetPassword() != "" {
					t.Fatal("PREPARE received the replication password")
				}
				return &agentv1.PostgresReplicaResult{Address: "10.112.0.62"}, nil
			case agentv1.PostgresReplicaCall_OPERATION_AUTHORIZE_REVIEWED:
				if call.GetReplica().GetPassword() != p.GetPassword() || call.GetReplica().GetReviewedWalCapMib() != p.GetReviewedWalCapMib() {
					t.Fatal("reviewed authorization lost the password or the reviewed cap")
				}
				return &agentv1.PostgresReplicaResult{}, nil
			case agentv1.PostgresReplicaCall_OPERATION_SEED:
				f.up[p.GetServer()] = false
				return nil, resource.ErrLost
			default:
				return &agentv1.PostgresReplicaResult{}, nil
			}
		}
		if _, err := f.addReplica(ctx, replicaEnv, p); err == nil || errors.Is(err, resource.ErrLost) {
			t.Fatalf("failed add = %v, want a failed change whose slot is dropped", err)
		}
		f.operations(t, agentv1.PostgresReplicaCall_OPERATION_INSPECT_PRIMARY, agentv1.PostgresReplicaCall_OPERATION_PREPARE,
			agentv1.PostgresReplicaCall_OPERATION_AUTHORIZE_REVIEWED, agentv1.PostgresReplicaCall_OPERATION_SEED,
			agentv1.PostgresReplicaCall_OPERATION_DEAUTHORIZE, agentv1.PostgresReplicaCall_OPERATION_REMOVE)
		f.up[p.GetServer()] = true
		f.retryReplicaJobs(ctx)
		f.operations(t, agentv1.PostgresReplicaCall_OPERATION_REMOVE)

		f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
			if call.GetOperation() == agentv1.PostgresReplicaCall_OPERATION_PREPARE {
				return nil, errors.New("the standby container could not be made")
			}
			return inspected, nil
		}
		if _, err := f.addReplica(ctx, replicaEnv, p); err == nil {
			t.Fatal("PREPARE failure was ignored")
		}
		f.operations(t, agentv1.PostgresReplicaCall_OPERATION_INSPECT_PRIMARY, agentv1.PostgresReplicaCall_OPERATION_PREPARE, agentv1.PostgresReplicaCall_OPERATION_REMOVE)
	})
}

func TestReplicaPromotionVerifiesReachabilityAndRetriesTheFence(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		f, ctx, p := newReplicaFixture(t, backend), t.Context(), fixtureReplica()
		p.Promoted, p.PrimaryAway = true, true
		if err := f.checkPromotion(ctx, replicaEnv, p); !errors.Is(err, revision.ErrPlanChanged) {
			t.Fatalf("applying an away plan after reconnect = %v", err)
		}
		// The reconnected primary is asked whether it is fenced, which it isn't.
		f.operations(t, agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS)
		f.up[p.GetPrimaryServer()] = false
		f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
			switch call.GetOperation() {
			case agentv1.PostgresReplicaCall_OPERATION_STATUS:
				return &agentv1.PostgresReplicaResult{InRecovery: true, Address: "10.112.0.62", State: "streaming", ReceivedLsn: "0/1234", ReplayUnix: f.now().Add(-time.Hour).Unix()}, nil
			case agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS:
				lag := int64(8192)
				return &agentv1.PostgresReplicaResult{LagBytes: &lag}, nil
			default:
				return &agentv1.PostgresReplicaResult{}, nil
			}
		}
		if err := f.checkPromotion(ctx, replicaEnv, p); !errors.Is(err, revision.ErrPlanChanged) {
			t.Fatalf("applying a newly stale plan = %v", err)
		}
		p.StaleConfirm = true
		if err := f.checkPromotion(ctx, replicaEnv, p); err != nil {
			t.Fatal(err)
		}
		f.operations(t, agentv1.PostgresReplicaCall_OPERATION_STATUS, agentv1.PostgresReplicaCall_OPERATION_STATUS)
		if _, err := f.promoteReplica(ctx, replicaEnv, p); err != nil {
			t.Fatal(err)
		}
		f.operations(t, agentv1.PostgresReplicaCall_OPERATION_PROMOTE)
		if f.fenceRecorded(ctx, p) {
			t.Fatal("fence was acknowledged while the agent was away")
		}
		f.up[p.GetPrimaryServer()] = true
		attempts := 0
		f.ask = func(_ string, _ *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
			attempts++
			if attempts == 1 {
				return nil, errors.New("Docker has not started")
			}
			return &agentv1.PostgresReplicaResult{}, nil
		}
		f.retryReplicaJobs(ctx)
		if f.fenceRecorded(ctx, p) {
			t.Fatal("a failed fence was acknowledged")
		}
		f.retryReplicaJobs(ctx)
		if !f.fenceRecorded(ctx, p) {
			t.Fatal("successful retry did not record the fence")
		}
		f.operations(t, agentv1.PostgresReplicaCall_OPERATION_FENCE, agentv1.PostgresReplicaCall_OPERATION_FENCE)
		if _, err := f.promoteReplica(ctx, replicaEnv, p); err != nil {
			t.Fatal(err)
		}
		f.operations(t, agentv1.PostgresReplicaCall_OPERATION_PROMOTE)
	})
}

func TestReplicaPromotionWithLostReplyUsesTheRecordedFence(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		f, ctx, p := newReplicaFixture(t, backend), t.Context(), fixtureReplica()
		p.Promoted = true
		f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
			if call.GetOperation() == agentv1.PostgresReplicaCall_OPERATION_PROMOTE {
				return nil, resource.ErrLost
			}
			return &agentv1.PostgresReplicaResult{}, nil
		}
		if _, err := f.promoteReplica(ctx, replicaEnv, p); !errors.Is(err, resource.ErrLost) {
			t.Fatalf("promotion with a lost reply: %v", err)
		}
		f.operations(t, agentv1.PostgresReplicaCall_OPERATION_FENCE, agentv1.PostgresReplicaCall_OPERATION_PROMOTE)
		f.up[p.GetPrimaryServer()] = false
		f.ask = nil
		if _, err := f.promoteReplica(ctx, replicaEnv, p); err != nil {
			t.Fatalf("resume contacted the already fenced primary: %v", err)
		}
		f.operations(t, agentv1.PostgresReplicaCall_OPERATION_PROMOTE)
	})
}

func TestReplicaPromotionFencesAReturnedPrimaryBeforePromoting(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		f, ctx, p := newReplicaFixture(t, backend), t.Context(), fixtureReplica()
		p.Promoted, p.PrimaryAway = true, true
		if _, err := f.promoteReplica(ctx, replicaEnv, p); err != nil {
			t.Fatal(err)
		}
		f.operations(t, agentv1.PostgresReplicaCall_OPERATION_FENCE, agentv1.PostgresReplicaCall_OPERATION_PROMOTE)
		if !f.fenceRecorded(ctx, p) {
			t.Fatal("promotion never recorded the returning primary's fence")
		}
	})
}

func TestReplicaRPCsReviewAddRemoveAndPromotion(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		f, ctx, p := newReplicaFixture(t, backend), t.Context(), fixtureReplica()
		f.save(t, "service", replicaEnv, p.GetService(), p.GetDatabaseId(), fixturePrimary(), p.GetPrimaryServer())
		f.save(t, "service", replicaEnv, "web", "svc_web", &spec.Service{Runs: &spec.Service_App{App: &spec.Container{Image: "nginx"}}}, p.GetServer())
		peer := &v1.ServerMeshPeer{ServerId: p.GetServer(), Name: p.GetServer(), Running: true}
		reviewsWAL := true
		f.replicaMesh = func(context.Context) (*v1.GetServerMeshResponse, error) {
			return &v1.GetServerMeshResponse{Servers: []*v1.ServerMesh{{ServerId: p.GetPrimaryServer(), Address: "10.111.255.1", Peers: []*v1.ServerMeshPeer{peer}}}}, nil
		}
		f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
			switch call.GetOperation() {
			case agentv1.PostgresReplicaCall_OPERATION_INSPECT_PRIMARY:
				current := int64(200)
				return &agentv1.PostgresReplicaResult{
					Address: p.GetPrimaryAddress(), Port: p.GetPort(), Major: p.GetMajor(), Image: p.GetImage(),
					Container: p.GetPrimaryContainer(), PrimaryVolume: p.GetPrimaryVolume(), WalLimitMib: p.GetWalLimitMib(), CurrentRetention: &current, ReviewsWalRetention: reviewsWAL,
				}, nil
			case agentv1.PostgresReplicaCall_OPERATION_STATUS:
				return &agentv1.PostgresReplicaResult{Address: "10.112.0.62", InRecovery: true, State: "streaming", ReceivedLsn: "0/1200", ReplayUnix: f.now().Add(-30 * time.Minute).Unix()}, nil
			case agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS:
				lag := int64(8192)
				return &agentv1.PostgresReplicaResult{LagBytes: &lag}, nil
			default:
				return nil, errors.New("unexpected replica probe")
			}
		}
		add := func(server string, major uint32) error {
			_, err := f.AddDatabaseReplica(ctx, connect.NewRequest(&v1.AddDatabaseReplicaRequest{Id: p.GetDatabaseId(), Server: server, Major: major}))
			return err
		}
		refused := func(err error, fact string) {
			t.Helper()
			if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), fact) {
				t.Errorf("expected refusal containing %q, got %v", fact, err)
			}
		}
		refused(add(p.GetPrimaryServer(), 0), "different server")
		refused(add("srv_other", 0), "no placement")
		peer.Running = false
		refused(add(p.GetServer(), 0), "no reachable mesh path")
		peer.Running = true
		refused(add(p.GetServer(), 16), "major differs")
		reviewsWAL = false
		checkReplicaUpgradeRefusal(t, add(p.GetServer(), 17), p.GetPrimaryServer())
		reviewsWAL = true
		if err := add(p.GetServer(), 17); err != nil {
			t.Fatal(err)
		}
		planned := f.plans.Edits[0]
		if planned.Ref.Kind != pgreplica.Kind || planned.Spec.(*spec.PostgresReplica).GetWalLimitMib() != 128 || planned.Spec.(*spec.PostgresReplica).GetReviewedWalCapMib() != 200 ||
			!slices.ContainsFunc(f.plans.Notes, func(n revision.Note) bool {
				return n.Message == "Lowers slot retention on srv_primary from 200 to 128 MiB for every standby" && slices.Equal(n.Names, []string{"srv_primary", "200", "128"})
			}) || slices.ContainsFunc(f.plans.Notes, func(n revision.Note) bool { return n.Reason == "postgres_replica_wal_limit" }) {
			t.Fatalf("add plan omits the reviewed WAL bound: %+v", f.plans.Notes)
		}
		f.save(t, string(pgreplica.Kind), replicaEnv, planned.Ref.Name, "dbr_standby", p, p.GetServer())
		f.save(t, string(backuppolicy.Kind), replicaEnv, "nightly", "bkp_policy", &spec.BackupPolicy{Volume: "data"}, "")
		refused(add(p.GetServer(), 0), "already has a replica")
		remove := func() error {
			_, err := f.RemoveDatabaseReplica(ctx, connect.NewRequest(&v1.RemoveDatabaseReplicaRequest{Id: p.GetDatabaseId(), Server: p.GetServer()}))
			return err
		}
		f.up[p.GetPrimaryServer()] = false
		refused(remove(), "primary is away")
		f.up[p.GetPrimaryServer()] = true
		// A primary whose database doesn't answer may have left the replica the only good copy (#1049's review, H1):
		// the listing says so, and the removal, which deletes the replica's volume, waits.
		healthy := f.ask
		f.ask = func(server string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
			if server == p.GetPrimaryServer() && call.GetOperation() == agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS {
				return nil, errors.New("PostgreSQL isn't running")
			}
			if healthy != nil {
				return healthy(server, call)
			}
			return &agentv1.PostgresReplicaResult{}, nil
		}
		refused(remove(), "isn't answering")
		listed, err := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: p.GetDatabaseId()}))
		if err != nil {
			t.Fatal(err)
		}
		if got := listed.Msg.GetReplicas(); len(got) != 1 || !got[0].GetPrimaryUnanswered() {
			t.Fatalf("the listing doesn't say the primary is unanswered: %+v", got)
		}
		f.ask = healthy
		f.up[p.GetServer()] = false
		if err := remove(); err != nil {
			t.Fatal(err)
		}
		if f.plans.Edits[0].Spec != nil || !strings.Contains(f.plans.Notes[0].Message, "primary first") {
			t.Fatalf("removal plan did not put the WAL slot first: %+v", f.plans.Notes)
		}
		f.up[p.GetServer()] = true
		promote := func() error {
			_, err := f.PromoteDatabaseReplica(ctx, connect.NewRequest(&v1.PromoteDatabaseReplicaRequest{Id: p.GetDatabaseId(), Server: p.GetServer()}))
			return err
		}
		if err := promote(); err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(f.plans.Notes, func(n revision.Note) bool { return strings.Contains(n.Message, "8192 bytes") }) ||
			f.plans.Edits[0].Spec.(*spec.PostgresReplica).GetPrimaryAway() {
			t.Fatalf("reachable promotion hid lag or planned an offline cutover: %+v", f.plans.Notes)
		}
		if !slices.ContainsFunc(f.plans.Edits, func(edit revision.Edit) bool {
			policy, ok := edit.Spec.(*spec.BackupPolicy)
			return ok && policy.GetVolume() == p.GetSlot()
		}) {
			t.Fatalf("the nightly backup did not follow the new primary: %+v", f.plans.Edits)
		}
		f.up[p.GetPrimaryServer()] = false
		if err := promote(); err != nil {
			t.Fatal(err)
		}
		if !f.plans.Edits[0].Spec.(*spec.PostgresReplica).GetStaleConfirm() ||
			!slices.ContainsFunc(f.plans.Notes, func(n revision.Note) bool {
				return strings.Contains(n.Message, "0/1200") && strings.Contains(n.Message, "Last replayed write: 30 min ago") &&
					len(n.Names) == 2 && n.Names[1] == "0/1200" && freshnessAt(n.Names[0]) // the instant, for the panel to word (the re-check's N3)
			}) {
			t.Fatalf("offline plan omitted freshness or confirmation: %+v", f.plans.Notes)
		}
		bad := fixturePrimary()
		bad.GetApp().Ports = []*spec.PortMapping{{ContainerPort: 5432, HostPort: 5432}}
		f.save(t, "service", replicaEnv, p.GetService(), p.GetDatabaseId(), bad, p.GetPrimaryServer())
		refused(promote(), "Turn off external access")
		other := proto.CloneOf(p)
		other.Server, other.Slot = "srv_other", "dw_rep_2234567890abcdef12345678"
		f.save(t, string(pgreplica.Kind), replicaEnv, "other-standby", "dbr_other", other, other.GetServer())
		refused(promote(), "Other standbys still follow this timeline")
	})
}

func checkReplicaUpgradeRefusal(t *testing.T, err error, server string) {
	t.Helper()
	var problem *connect.Error
	if !errors.As(err, &problem) || problem.Code() != connect.CodeFailedPrecondition ||
		problem.Meta().Get("Dockwell-Error") != "replica_agent_outdated" ||
		problem.Meta().Get("Dockwell-Server-Id") != server || problem.Meta().Get("Dockwell-Server-Name") != server {
		t.Fatalf("older agent refusal omitted the reason or server: %v", err)
	}
}

func TestReplicaAddRejectsUnreviewedWALBeforePreparing(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		for _, tc := range []struct {
			name   string
			change func(*spec.PostgresReplica, *agentv1.PostgresReplicaResult)
		}{
			{"old agent", func(_ *spec.PostgresReplica, result *agentv1.PostgresReplicaResult) {
				result.ReviewsWalRetention = false
			}},
			{"unrecorded review", func(p *spec.PostgresReplica, result *agentv1.PostgresReplicaResult) {
				p.ReviewedWalCapMib = nil
				result.CurrentRetention = proto.Int64(0)
			}},
			{"missing live cap", func(p *spec.PostgresReplica, result *agentv1.PostgresReplicaResult) {
				p.ReviewedWalCapMib = proto.Int64(0)
				result.CurrentRetention = nil
			}},
			{"changed live cap", func(_ *spec.PostgresReplica, result *agentv1.PostgresReplicaResult) {
				result.CurrentRetention = proto.Int64(100)
			}},
			{"smaller budget", func(_ *spec.PostgresReplica, result *agentv1.PostgresReplicaResult) { result.WalLimitMib = 100 }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f, p := newReplicaFixture(t, backend), fixtureReplica()
				source := &agentv1.PostgresReplicaResult{
					Address: p.GetPrimaryAddress(), Port: p.GetPort(), Major: p.GetMajor(), Image: p.GetImage(),
					WalLimitMib: p.GetWalLimitMib(), CurrentRetention: p.ReviewedWalCapMib, ReviewsWalRetention: true,
				}
				tc.change(p, source)
				f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
					if call.GetOperation() != agentv1.PostgresReplicaCall_OPERATION_INSPECT_PRIMARY {
						t.Fatalf("stale add reached %s", call.GetOperation())
					}
					return source, nil
				}
				_, err := f.addReplica(t.Context(), replicaEnv, p)
				if tc.name == "old agent" {
					checkReplicaUpgradeRefusal(t, err, p.GetPrimaryServer())
				} else if err == nil || !strings.Contains(err.Error(), "Review a new replica plan") {
					t.Fatalf("stale add = %v, want a fresh review", err)
				}
				f.operations(t, agentv1.PostgresReplicaCall_OPERATION_INSPECT_PRIMARY)
			})
		}
	})
}

func TestReplicaPromotionRepointsHostAddressAndURL(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		f, ctx, p := newReplicaFixture(t, backend), t.Context(), fixtureReplica()
		db := &placed{ref: resource.Ref{Kind: "service", Scope: replicaEnv, Name: "db"}, spec: fixturePrimary()}
		f.save(t, "project", "", "shop", "prj_fixture", &spec.Project{}, "")
		f.save(t, "environment", "prj_fixture", "production", replicaEnv, &spec.Environment{}, "")
		for _, v := range []struct{ name, value string }{
			{"DB_HOST", "db"}, {"DB_ADDRESS", "db:5432"}, {"PRIVATE_ADDRESS", "db:5432"},
		} {
			f.save(t, "variable", replicaEnv, v.name, "var_"+v.name, &spec.Variable{Value: v.value}, "")
		}
		url := &spec.Secret{From: &spec.ValueFrom{Source: &spec.ValueFrom_Template{Template: &spec.ValueTemplate{
			Text: "postgres://postgres@${PRIVATE_ADDRESS}/app", Names: []*spec.TemplateName{{Name: "PRIVATE_ADDRESS"}},
		}}}}
		f.save(t, "secret", replicaEnv, "DB_URL", "sec_url", url, "")
		l := &spec.Link{Service: p.GetService(), Sets: []*spec.LinkSet{
			{Name: "DB_HOST", Part: spec.LinkPart_LINK_PART_HOST},
			{Name: "DB_ADDRESS", Part: spec.LinkPart_LINK_PART_ADDRESS},
			{Name: "DB_URL", Part: spec.LinkPart_LINK_PART_URL},
		}}
		f.save(t, "link", replicaEnv, "client", "lnk_client", l, "")
		f.save(t, "service", replicaEnv, "app", "svc_app", &spec.Service{Runs: &spec.Service_App{App: &spec.Container{Image: "nginx"}}}, "", store.Use{Kind: "secret", Name: "DB_URL"})
		if err := f.store.View(ctx, func(tx *store.Tx) error {
			edits, notes, err := f.repointReplicaLinks(ctx, tx, db, p, "10.112.0.62")
			if err != nil {
				return err
			}
			// The link held the need's name, so it takes the database's private name,
			// which a later move or promotion keeps (ADR 0134).
			name := "db.production.dockwell.internal"
			want := map[string]string{"DB_HOST": name, "DB_ADDRESS": name + ":5432", "PRIVATE_ADDRESS": name + ":5432"}
			for _, edit := range edits {
				if edit.Ref.Kind == "link" {
					if edit.Spec.(*spec.Link).GetPrivateName() != name {
						t.Errorf("the link holds %v", edit.Spec)
					}
					continue
				}
				if got := edit.Spec.(*spec.Variable).GetValue(); got != want[edit.Ref.Name] {
					t.Errorf("%s becomes %q, want %q", edit.Ref.Name, got, want[edit.Ref.Name])
				}
				delete(want, edit.Ref.Name)
			}
			if len(want) != 0 || len(notes) != 1 || !slices.Contains(notes[0].Names, "app") {
				t.Fatalf("incomplete app repointing, missing %v, plans %v", want, notes)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		// A link from another environment takes the name with the project, and is
		// no longer refused (ADR 0134).
		l.MeetsEnvironment = replicaEnv
		f.save(t, "link", "env_other", "client", "lnk_other", l, "")
		for _, v := range []struct{ name, value string }{{"DB_HOST", "db"}, {"DB_ADDRESS", "db:5432"}} {
			f.save(t, "variable", "env_other", v.name, "var_other_"+v.name, &spec.Variable{Value: v.value}, "")
		}
		f.save(t, "secret", "env_other", "DB_URL", "sec_other_url", url, "")
		f.save(t, "variable", "env_other", "PRIVATE_ADDRESS", "var_other_private", &spec.Variable{Value: "db:5432"}, "")
		if err := f.store.View(ctx, func(tx *store.Tx) error {
			edits, _, err := f.repointReplicaLinks(ctx, tx, db, p, "10.112.0.62")
			if err != nil {
				return err
			}
			for _, edit := range edits {
				if v, ok := edit.Spec.(*spec.Variable); ok && edit.Ref.Scope == "env_other" && edit.Ref.Name == "DB_HOST" && v.GetValue() != "db.production.shop.dockwell.internal" {
					t.Errorf("the other environment's host becomes %q", v.GetValue())
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("cross-environment link = %v", err)
		}
	})
}

func TestCachePromotionChecksReadersLeftOnAnotherServer(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		f := newReplicaFixture(t, backend)
		p := fixtureReplica()
		p.Engine, p.Port, p.Image = spec.ReplicaEngine_REPLICA_ENGINE_REDIS, 6379, "redis:8"
		db := &placed{ref: resource.Ref{Kind: "service", Scope: replicaEnv, Name: "db"}, spec: &spec.Service{
			Runs: &spec.Service_App{App: &spec.Container{Image: p.GetImage()}},
		}}
		f.save(t, "project", "", "shop", "prj_fixture", &spec.Project{}, "")
		f.save(t, "environment", "prj_fixture", "production", replicaEnv, &spec.Environment{}, "")
		f.save(t, "variable", replicaEnv, "DB_HOST", "var_host", &spec.Variable{Value: "db"}, "")
		f.save(t, "service", replicaEnv, "reader", "svc_reader", &spec.Service{Runs: &spec.Service_App{App: &spec.Container{Image: "nginx"}}}, p.GetPrimaryServer(),
			store.Use{Kind: "variable", Name: "DB_HOST"})
		for _, tc := range []struct {
			name, user string
			command    []string
			want       map[string]string
		}{
			{name: "default user", want: map[string]string{
				"promotion_cache_admin_password": "administrator password for db across each server's bridge in clear text. The promotion can go ahead",
				"promotion_cache_agent":          "can't end sessions",
			}},
			{name: "named user", user: "reader", want: map[string]string{
				"cache_link_password": "clear text", "promotion_cache_agent": "can't end sessions",
			}},
			{name: "cluster mode", user: "reader", command: []string{"--cluster-enabled", "yes"}, want: map[string]string{
				"promotion_cache_topology": "uses cluster discovery", "cache_link_password": "clear text",
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				db.spec.GetApp().Command = tc.command
				f.save(t, "link", replicaEnv, "client", "lnk_client", &spec.Link{
					Service: "db", Engine: spec.LinkEngine_LINK_ENGINE_REDIS, User: tc.user,
					Sets: []*spec.LinkSet{{Name: "DB_HOST", Part: spec.LinkPart_LINK_PART_HOST}},
				}, "")
				if err := f.store.View(t.Context(), func(tx *store.Tx) error {
					edits, notes, err := f.repointReplicaLinks(t.Context(), tx, db, p, "10.112.0.62")
					if err != nil || len(edits) == 0 {
						t.Fatalf("promoting the cache away from its reader: %v, edits %v", err, edits)
					}
					for reason, message := range tc.want {
						if !slices.ContainsFunc(notes, func(n revision.Note) bool {
							return n.Reason == reason && strings.Contains(n.Message, message)
						}) {
							t.Errorf("promotion is missing %s (%q): %+v", reason, message, notes)
						}
					}
					for _, n := range notes {
						if n.Reason == "promotion_cache_admin_password" &&
							!slices.Equal(n.Names, []string{"reader", "svc_reader", replicaEnv, "db", p.GetServer(), p.GetServer()}) {
							t.Errorf("the warning has no reader and destination for its placement action: %+v", n)
						}
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			})
		}
	})
}

func TestAdditionalReplicaEnginesReviewTheirSeedAndFencing(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		for _, engine := range []struct {
			name             string
			spec             spec.ReplicaEngine
			image            string
			port             uint32
			path, env, bound string
			major            uint32
		}{
			{"mysql", spec.ReplicaEngine_REPLICA_ENGINE_MYSQL, "mysql:8.4.11", 3306, "/var/lib/mysql", "MYSQL_ROOT_PASSWORD", "Expire binary logs", 8},
			{"mariadb", spec.ReplicaEngine_REPLICA_ENGINE_MARIADB, "mariadb:12.3.3", 3306, "/var/lib/mysql", "MARIADB_ROOT_PASSWORD", "Expire binary logs", 12},
			{"redis", spec.ReplicaEngine_REPLICA_ENGINE_REDIS, "redis:8.10.2", 6379, "/data", "REDISCLI_AUTH", "replicates asynchronously", 8},
			{"valkey", spec.ReplicaEngine_REPLICA_ENGINE_VALKEY, "valkey/valkey:8.1.8", 6379, "/data", "VALKEY_PASSWORD", "replicates asynchronously", 8},
		} {
			t.Run(engine.name, func(t *testing.T) {
				f, ctx, p := newReplicaFixture(t, backend), t.Context(), fixtureReplica()
				p.Engine, p.Image, p.Major, p.Port = engine.spec, engine.image+"@sha256:"+strings.Repeat("a", 64), engine.major, engine.port
				p.PrimaryVolume = volume.TargetOf(resource.Ref{Kind: volume.Kind, Scope: replicaEnv, Name: "data"}).Name
				f.save(t, string(volume.Kind), replicaEnv, "data", "vol_primary", &spec.Volume{Driver: "local"}, p.GetPrimaryServer())
				f.save(t, string(variable.SecretKind), replicaEnv, "ADMIN", "sec_admin", &spec.Secret{Value: "stored-fixture-password"}, "")
				primary := &spec.Service{Secrets: map[string]string{engine.env: "ADMIN"}, Runs: &spec.Service_App{App: &spec.Container{
					Image: p.GetImage(), Mounts: []*spec.Mount{{Target: engine.path, Source: &spec.Mount_Volume{Volume: "data"}}},
					Env: map[string]string{engine.env: "${ADMIN}"},
				}}}
				if engine.spec == spec.ReplicaEngine_REPLICA_ENGINE_REDIS {
					primary.GetApp().Ports = []*spec.PortMapping{{HostIp: "127.0.0.1", HostPort: 6379, ContainerPort: 6379}}
				}
				f.save(t, "service", replicaEnv, p.GetService(), p.GetDatabaseId(), primary, p.GetPrimaryServer())
				f.save(t, "service", replicaEnv, "web", "svc_web", &spec.Service{Runs: &spec.Service_App{App: &spec.Container{Image: "nginx"}}}, p.GetServer())
				peer := &v1.ServerMeshPeer{ServerId: p.GetServer(), Name: p.GetServer(), Running: true}
				f.replicaMesh = func(context.Context) (*v1.GetServerMeshResponse, error) {
					return &v1.GetServerMeshResponse{Servers: []*v1.ServerMesh{{ServerId: p.GetPrimaryServer(), Address: "10.111.255.1", Peers: []*v1.ServerMeshPeer{peer}}}}, nil
				}
				lag, retention := int64(0), int64(1024*1024)
				replicaAddress := "10.112.0.62"
				cachePersistent := true
				f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
					if call.GetReplica().GetEngine() != engine.spec || call.GetReplica().GetSourcePassword() != "" && call.GetOperation() != agentv1.PostgresReplicaCall_OPERATION_REFRESH_ACL {
						return nil, errors.New("unexpected engine or administrator password")
					}
					switch call.GetOperation() {
					case agentv1.PostgresReplicaCall_OPERATION_INSPECT_PRIMARY:
						return &agentv1.PostgresReplicaResult{
							Address: p.GetPrimaryAddress(), Port: p.GetPort(), Major: p.GetMajor(), Image: p.GetImage(),
							Container: p.GetPrimaryContainer(), PrimaryVolume: p.GetPrimaryVolume(), CurrentRetention: &retention, SourceServerId: 1, CacheAppendonly: &cachePersistent, CachePersistent: &cachePersistent,
						}, nil
					case agentv1.PostgresReplicaCall_OPERATION_STATUS:
						return &agentv1.PostgresReplicaResult{Address: replicaAddress, InRecovery: true, State: "streaming", LagSeconds: &lag}, nil
					case agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS:
						return &agentv1.PostgresReplicaResult{LagBytes: &lag, CurrentRetention: &retention, CacheAppendonly: &cachePersistent}, nil
					default:
						return &agentv1.PostgresReplicaResult{}, nil
					}
				}
				add := func(server string, major uint32) error {
					_, err := f.AddDatabaseReplica(ctx, connect.NewRequest(&v1.AddDatabaseReplicaRequest{Id: p.GetDatabaseId(), Server: server, Major: major}))
					return err
				}
				refuse := func(err error, word string) {
					t.Helper()
					if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), word) {
						t.Fatalf("%q: %v", word, err)
					}
				}
				refuse(add(p.GetServer(), p.GetMajor()+1), "major differs")
				refuse(add("srv_other", p.GetMajor()), "no placement")
				peer.Running = false
				refuse(add(p.GetServer(), p.GetMajor()), "no reachable mesh path")
				peer.Running = true
				if engine.port == 6379 {
					cachePersistent = false
					list := func() *bool {
						t.Helper()
						got, err := f.ListDatabaseReplicas(ctx, connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: p.GetDatabaseId()}))
						if err != nil {
							t.Fatal(err)
						}
						return got.Msg.CacheAppendonly
					}
					if got := list(); got == nil || *got {
						t.Fatal("an unpinned cache without AOF needs the restart warning")
					}
					pinned := proto.CloneOf(primary)
					pinned.GetApp().PostgresPrimaryAddress = p.GetPrimaryAddress()
					f.save(t, "service", replicaEnv, p.GetService(), p.GetDatabaseId(), pinned, p.GetPrimaryServer())
					if got := list(); got != nil {
						t.Fatal("an already pinned cache does not need the restart warning")
					}
					f.save(t, "service", replicaEnv, p.GetService(), p.GetDatabaseId(), primary, p.GetPrimaryServer())
					refuse(add(p.GetServer(), p.GetMajor()), "Restarting it can empty the cache")
					if _, err := f.AddDatabaseReplica(ctx, connect.NewRequest(&v1.AddDatabaseReplicaRequest{Id: p.GetDatabaseId(), EnableCachePersistence: true})); err != nil {
						t.Fatal(err)
					}
					if got := f.plans.Edits[0].Spec.(*spec.Service).GetApp().GetCommand(); database.FlagValue(got, "--appendonly") != "yes" {
						t.Fatalf("persistence action did not configure append-only mode: %v", got)
					}
					cachePersistent = true
				}
				if err := add(p.GetServer(), p.GetMajor()); err != nil {
					t.Fatal(err)
				}
				edit := f.plans.Edits[0]
				standby := edit.Spec.(*spec.PostgresReplica)
				if standby.GetEngine() != engine.spec || standby.GetRetention() <= 0 || !standby.GetConfiguresPrimary() || len(f.plans.Edits) != 2 ||
					!slices.ContainsFunc(f.plans.Notes, func(n revision.Note) bool { return strings.Contains(n.Message, engine.bound) }) {
					t.Fatalf("incorrect engine, retention or bootstrap plan: %v", f.plans.Summary)
				}
				records := f.plans.Records("chg_test")
				if len(records) != 1 || records[0].Action != "database_replica.plan" {
					t.Fatal("replica plan did not use the shared audited action")
				}
				f.save(t, string(pgreplica.Kind), replicaEnv, edit.Ref.Name, "dbr_standby", standby, p.GetServer())
				if _, err := f.PromoteDatabaseReplica(ctx, connect.NewRequest(&v1.PromoteDatabaseReplicaRequest{Id: p.GetDatabaseId(), Server: p.GetServer()})); err != nil {
					t.Fatal(err)
				}
				promotion := f.plans.Edits[0].Spec.(*spec.PostgresReplica)
				if !promotion.GetPromoted() || promotion.GetPrimaryAway() || promotion.GetReplicaAddress() != replicaAddress {
					t.Fatalf("promotion did not capture the reachable standby")
				}
				f.calls = nil
				if _, err := f.promoteReplica(ctx, replicaEnv, promotion); err != nil {
					t.Fatal(err)
				}
				want := []replicaOperation{agentv1.PostgresReplicaCall_OPERATION_FENCE, agentv1.PostgresReplicaCall_OPERATION_PROMOTE}
				if engine.port == 6379 {
					want = append([]replicaOperation{agentv1.PostgresReplicaCall_OPERATION_REFRESH_ACL}, want...)
				}
				if !slices.Equal(f.calls, want) {
					t.Fatalf("promotion called %v, want %v", f.calls, want)
				}
				f.save(t, string(pgreplica.Kind), replicaEnv, edit.Ref.Name, "dbr_standby", promotion, promotion.GetServer())
				if got := f.replicaStatus(ctx, replicaEnv, promotion); got.GetRetiredVolumeId() != "vol_primary" || got.GetState() != "retired" {
					t.Fatalf("promoted placement did not identify the retired copy: %+v", got)
				}
				f.save(t, string(pgreplica.Kind), replicaEnv, edit.Ref.Name, "dbr_standby", standby, p.GetServer())
				primary.GetApp().Image = engine.image + "@sha256:" + strings.Repeat("b", 64)
				f.save(t, "service", replicaEnv, p.GetService(), p.GetDatabaseId(), primary, p.GetPrimaryServer())
				_, err := f.PromoteDatabaseReplica(ctx, connect.NewRequest(&v1.PromoteDatabaseReplicaRequest{Id: p.GetDatabaseId(), Server: p.GetServer()}))
				refuse(err, "pinned image changed")
			})
		}
	})
}

func TestRevokingPrimaryEndsItsPendingFence(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		f, p, ctx := newReplicaFixture(t, backend), fixtureReplica(), t.Context()
		p.PrimaryAway = true
		f.up[p.GetPrimaryServer()] = false
		if err := f.queueReplicaJob(ctx, agentv1.PostgresReplicaCall_OPERATION_FENCE, p.GetPrimaryServer(), replicaEnv, p); err != nil {
			t.Fatal(err)
		}
		f.retryReplicaJobs(ctx)
		if got := f.fenceReceipt(ctx, p); got != "" {
			t.Fatalf("away primary receipt = %s", got)
		}
		if err := f.store.Update(ctx, func(tx *store.Tx) error { return tx.RevokeServer(ctx, p.GetPrimaryServer(), f.now()) }); err != nil {
			t.Fatal(err)
		}
		// The store can revoke a server before its stream has been closed.
		f.up[p.GetPrimaryServer()] = true
		f.retryReplicaJobs(ctx)
		f.operations(t)
		if got := f.fenceReceipt(ctx, p); got != "revoked" {
			t.Fatalf("revoked primary receipt = %s", got)
		}
		err := f.store.View(ctx, func(tx *store.Tx) error {
			jobs, err := tx.PostgresReplicaJobs(ctx)
			if err == nil && len(jobs) != 0 {
				t.Errorf("fence still queued after revoke")
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

func TestPendingFenceEndsWhenTheServerRecordIsGone(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		f, p, ctx := newReplicaFixture(t, backend), fixtureReplica(), t.Context()
		p.Promoted, p.PrimaryAway, p.PrimaryServer = true, true, "srv_removed"
		if err := f.queueReplicaJob(ctx, agentv1.PostgresReplicaCall_OPERATION_FENCE, p.GetPrimaryServer(), replicaEnv, p); err != nil {
			t.Fatal(err)
		}
		// The fleet retains server records today. Simulate a missing record
		// with a job queued while the old server's name was still known.
		key := replicaJobKey(agentv1.PostgresReplicaCall_OPERATION_FENCE, p)
		if err := f.store.Update(ctx, func(tx *store.Tx) error {
			raw, err := tx.GetSetting(ctx, key)
			if err != nil {
				return err
			}
			var job replicaJob
			if err := json.Unmarshal(raw, &job); err != nil {
				return err
			}
			job.ServerName = "web-2"
			raw, err = json.Marshal(job)
			if err != nil {
				return err
			}
			return tx.PutSetting(ctx, key, raw)
		}); err != nil {
			t.Fatal(err)
		}
		f.retryReplicaJobs(ctx)
		if status := f.replicaStatus(ctx, replicaEnv, p); status.GetState() != "fence_removed" || status.GetServerName() != "web-2" {
			t.Fatalf("the removed primary lost its state or name: %v", status)
		}
		f.operations(t)
	})
}

func TestReplicaOnlyShowsRetiredAfterThePrimaryIsFenced(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		f, p := newReplicaFixture(t, backend), fixtureReplica()
		p.Promoted = true
		ctx := t.Context()
		if got := f.replicaStatus(ctx, replicaEnv, p).GetState(); got != "promotion_unconfirmed" {
			t.Fatalf("unfenced primary appeared as %s", got)
		}
		if err := f.store.Update(ctx, func(tx *store.Tx) error {
			return recordReplicaFence(ctx, tx, p, replicaFenceOutcome{State: "fenced"})
		}); err != nil {
			t.Fatal(err)
		}
		if got := f.replicaStatus(ctx, replicaEnv, p).GetState(); got != "retired" {
			t.Fatalf("fenced primary appeared as %s", got)
		}
	})
}

func TestReplicaFenceDistinguishesFleetRemovalFromRevocation(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		f, p, ctx := newReplicaFixture(t, backend), fixtureReplica(), t.Context()
		p.Promoted, p.PrimaryAway = true, true
		server := p.GetPrimaryServer()
		if err := f.queueReplicaJob(ctx, agentv1.PostgresReplicaCall_OPERATION_FENCE, server, replicaEnv, p); err != nil {
			t.Fatal(err)
		}
		if err := f.store.Update(ctx, func(tx *store.Tx) error {
			if err := tx.RevokeServer(ctx, server, f.now()); err != nil {
				return err
			}
			return tx.RecordEvent(ctx, store.Event{ID: id.New(id.Event), At: f.now(), Action: "server.revoke", Subject: server, Target: server, Detail: "chg_remove"})
		}); err != nil {
			t.Fatal(err)
		}
		f.retryReplicaJobs(ctx)
		if got := f.replicaStatus(ctx, replicaEnv, p).GetState(); got != "fence_removed" {
			t.Fatalf("an ordinary fleet removal was labeled %s", got)
		}
		f.operations(t)
	})
}

func TestReplicaReconnectWakesPendingFence(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		f, p := newReplicaFixture(t, backend), fixtureReplica()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var connected atomic.Bool
		checked, fenced := make(chan struct{}, 1), make(chan struct{}, 1)
		f.replicaConnected = func(string) bool {
			if connected.Load() {
				return true
			}
			checked <- struct{}{}
			return false
		}
		f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
			if call.GetOperation() == agentv1.PostgresReplicaCall_OPERATION_FENCE {
				fenced <- struct{}{}
			}
			return &agentv1.PostgresReplicaResult{}, nil
		}
		if err := f.queueReplicaJob(ctx, agentv1.PostgresReplicaCall_OPERATION_FENCE, p.GetPrimaryServer(), replicaEnv, p); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			f.RunReplicaJobs(ctx)
		}()
		t.Cleanup(func() { cancel(); <-done })
		select {
		case <-checked:
		case <-time.After(4 * time.Second):
			t.Fatal("replica jobs did not check the offline server")
		}
		connected.Store(true)
		f.wakeReplicaJobs()
		select {
		case <-fenced:
		case <-time.After(4 * time.Second):
			t.Fatal("the returning primary waited for the periodic fence sweep")
		}
	})
}

func TestReplicaAppNeedsMeshPathsFromItsPlacements(t *testing.T) {
	ctx := t.Context()
	h := &Handler{}
	if err := h.checkReplicaAppMesh(ctx, "srv_standby", []string{"srv_standby"}); err != nil {
		t.Fatal(err)
	}
	peer := &v1.ServerMeshPeer{ServerId: "srv_app", Running: true}
	h.replicaMesh = func(context.Context) (*v1.GetServerMeshResponse, error) {
		return &v1.GetServerMeshResponse{Servers: []*v1.ServerMesh{{
			ServerId: "srv_standby", Address: "10.111.255.2", Peers: []*v1.ServerMeshPeer{peer},
		}}}, nil
	}
	if err := h.checkReplicaAppMesh(ctx, "srv_standby", []string{"srv_standby", "srv_app"}); err != nil {
		t.Fatal(err)
	}
	peer.Running = false
	if err := h.checkReplicaAppMesh(ctx, "srv_standby", []string{"srv_standby", "srv_app"}); err == nil {
		t.Fatal("an app with a placement outside the replica's private routes was eligible")
	}
}

func TestReplicaAlertUsesTheLiveClusterRetention(t *testing.T) {
	p := fixtureReplica()
	actual := int64(64)
	state := &v1.DatabaseReplica{CurrentRetention: &actual}
	if got := replicaCurrentWAL(p, state); got == nil || *got != 64 {
		t.Fatal("replica warning should use the live 64 MiB cap")
	}
	actual = -1
	if replicaCurrentWAL(p, state) != nil {
		t.Fatal("an unlimited live cap became a numeric threshold")
	}
	actual = 0
	if got := replicaCurrentWAL(p, state); got == nil || *got != 0 {
		t.Fatal("a zero cap must be distinguishable from a missing WAL reading")
	}
	if replicaCurrentWAL(p, &v1.DatabaseReplica{}) != nil {
		t.Fatal("a missing WAL reading used the recorded cap")
	}
}

func TestCacheReplicaLinkKeepsTheAppPrefixAndOwnPassword(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		f := newReplicaFixture(t, backend)
		ctx := t.Context()
		placement := fixtureReplica()
		placement.Engine = spec.ReplicaEngine_REPLICA_ENGINE_REDIS
		placement.Port = 6379
		db := &placed{db: &v1.Database{Engine: v1.DatabaseEngine_DATABASE_ENGINE_REDIS}, ref: resource.Ref{Kind: "service", Scope: replicaEnv, Name: "db"}}
		for _, name := range []string{"a", "b"} {
			f.save(t, string(database.UserKind), replicaEnv, name, "dbu_"+name, &spec.DatabaseUser{
				Service: "db", Shared: true, KeyPrefix: name + ":", Password: "PASSWORD_" + strings.ToUpper(name),
			}, placement.GetPrimaryServer())
		}
		app := &appEnv{
			id: replicaEnv, services: map[string]*spec.Service{
				"a": {Secrets: map[string]string{"CACHE_PASSWORD": "PASSWORD_A"}, Variables: map[string]string{"KEY_PREFIX": "CACHE_PREFIX"}},
				"b": {Secrets: map[string]string{"CACHE_PASSWORD": "PASSWORD_B"}},
				"c": {},
			}, secrets: map[string]*spec.Secret{"CACHE_URL": {}}, variables: map[string]bool{"CACHE_PREFIX": true},
			servers: []string{placement.GetPrimaryServer()},
		}
		c := catalog.Candidate{EnvironmentID: replicaEnv, Service: "db"}
		f.save(t, string(linkKind), replicaEnv, "primary", "lnk_primary", &spec.Link{
			Service: "db", User: "a", Sets: []*spec.LinkSet{{Name: "CACHE_PREFIX", Part: spec.LinkPart_LINK_PART_KEY_PREFIX}},
		}, "")
		replica := &v1.DatabaseReplica{ServerId: placement.GetServer(), Host: "10.112.0.62", Port: 6379}
		conflict := &v1.ConnectDatabaseRequest{App: "a", Sets: map[string]spec.LinkPart{
			"CACHE_URL": spec.LinkPart_LINK_PART_URL, "CACHE_PREFIX": spec.LinkPart_LINK_PART_KEY_PREFIX,
		}}
		if _, err := f.connectPlan(ctx, conflict, "read", catalogv1.Engine_ENGINE_REDIS, c, app, db, replica, placement, nil); err == nil || !strings.Contains(err.Error(), "already set by link primary") {
			t.Fatalf("a replica link can replace a primary link's prefix variable: %v", err)
		}
		for _, name := range []string{"a", "b", "c"} {
			in := &v1.ConnectDatabaseRequest{App: name, Sets: map[string]spec.LinkPart{"CACHE_URL": spec.LinkPart_LINK_PART_URL}}
			plan, err := f.connectPlan(ctx, in, "read", catalogv1.Engine_ENGINE_REDIS, c, app, db,
				replica, placement, nil)
			if name == "c" {
				if err == nil || !strings.Contains(err.Error(), "scoped app users") {
					t.Fatalf("an unscoped app can read another app's data: %v", err)
				}
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(plan.notes, func(n revision.Note) bool {
				return n.Reason == "cache_link_password" && n.Ref == db.ref && strings.Contains(n.Message, "clear text")
			}) {
				t.Fatalf("the remote replica link didn't disclose the cache password: %+v", plan.notes)
			}
			var user *spec.DatabaseUser
			var secret string
			for _, edit := range plan.edits {
				if u := edit.GetSpec().GetDatabaseUser(); u != nil {
					user = u
					if !slices.Equal(edit.GetServers(), []string{placement.GetServer()}) {
						t.Fatal("the read-only ACL was not placed on the replica")
					}
				}
				if value := edit.GetSpec().GetSecret().GetValue(); value != "" {
					secret = value
				}
			}
			if !user.GetCacheReadOnly() || user.GetKeyPrefix() != name+":" || user.GetCacheReplicaSlot() != placement.GetSlot() ||
				secret == "" || secret == placement.GetPassword() {
				t.Fatal("the cache link did not make a separately sealed, scoped read-only user")
			}
		}
	})
}

func TestUnscopedCacheReplicaLinkSetsNoPrefix(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		f := newReplicaFixture(t, backend)
		placement := fixtureReplica()
		placement.Engine = spec.ReplicaEngine_REPLICA_ENGINE_REDIS
		db := &placed{db: &v1.Database{Engine: v1.DatabaseEngine_DATABASE_ENGINE_REDIS}, ref: resource.Ref{Kind: "service", Scope: replicaEnv, Name: "db"}}
		f.save(t, string(database.UserKind), replicaEnv, "app", "dbu_app", &spec.DatabaseUser{
			Service: "db", Password: "PRIMARY_PASSWORD",
		}, placement.GetPrimaryServer())
		app := &appEnv{
			id: replicaEnv, services: map[string]*spec.Service{"app": {}},
			secrets: map[string]*spec.Secret{"CACHE_URL": {}}, variables: map[string]bool{"CACHE_PREFIX": true},
		}
		c := catalog.Candidate{EnvironmentID: replicaEnv, Service: "db"}
		replica := &v1.DatabaseReplica{ServerId: placement.GetServer(), Host: "10.112.0.62", Port: 6379}
		req := &v1.ConnectDatabaseRequest{App: "app", Sets: map[string]spec.LinkPart{"CACHE_URL": spec.LinkPart_LINK_PART_URL}}
		plan, err := f.connectPlan(t.Context(), req, "read", catalogv1.Engine_ENGINE_REDIS, c, app, db, replica, placement, nil)
		if err != nil {
			t.Fatal(err)
		}
		var user *spec.DatabaseUser
		var l *spec.Link
		for _, edit := range plan.edits {
			if u := edit.GetSpec().GetDatabaseUser(); u != nil {
				user = u
			}
			if link := edit.GetSpec().GetLink(); link != nil {
				l = link
			}
			if edit.GetResource().GetName() == "CACHE_PREFIX" {
				t.Fatal("the unscoped link edited the existing prefix variable")
			}
		}
		if !user.GetCacheReadOnly() || user.GetKeyPrefix() != "" || len(l.GetSets()) != 1 || l.GetSets()[0].GetPart() != spec.LinkPart_LINK_PART_URL {
			t.Fatal("the unscoped link should set only its URL and use a read-only account without a key prefix")
		}
		req.Sets["CACHE_PREFIX"] = spec.LinkPart_LINK_PART_KEY_PREFIX
		if _, err := f.connectPlan(t.Context(), req, "read", catalogv1.Engine_ENGINE_REDIS, c, app, db, replica, placement, nil); err == nil || !strings.Contains(err.Error(), "no scoped app users") {
			t.Fatalf("the unscoped link accepted a prefix mapping: %v", err)
		}
	})
}

// A key-value primary is asked how it stands whatever its standby answered, as a
// removal asks it: a stopped standby has no address, and an unhealthy primary must
// still show (#1049's re-check, N6).
func TestAKeyValuePrimaryIsAskedThoughItsStandbyStopped(t *testing.T) {
	f := newReplicaFixture(t, store.SQLite)
	f.ask = func(server string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		if server == "srv_primary" && call.GetOperation() == agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS {
			return nil, errors.New("Redis isn't running")
		}
		// The standby stopped: no address.
		return &agentv1.PostgresReplicaResult{}, nil
	}
	p := &spec.PostgresReplica{Engine: spec.ReplicaEngine_REPLICA_ENGINE_REDIS, Server: "srv_standby", PrimaryServer: "srv_primary", Service: "cache"}
	got := f.replicaStatus(t.Context(), replicaEnv, p)
	if !got.GetPrimaryUnanswered() {
		t.Errorf("the listing doesn't say the primary is unanswered: %+v", got)
	}
	if !slices.Contains(f.calls, agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS) {
		t.Errorf("the primary wasn't asked: %v", f.calls)
	}
}

// A primary that didn't answer within the listing's time isn't said to be
// unhealthy: nothing is known of it (N6).
func TestAPrimaryOutOfTimeIsNotUnhealthy(t *testing.T) {
	f := newReplicaFixture(t, store.SQLite)
	f.ask = func(server string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		if server == "srv_primary" && call.GetOperation() == agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS {
			return nil, context.DeadlineExceeded
		}
		return &agentv1.PostgresReplicaResult{Address: "10.112.0.62"}, nil
	}
	for _, engine := range []spec.ReplicaEngine{spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED, spec.ReplicaEngine_REPLICA_ENGINE_VALKEY} {
		p := &spec.PostgresReplica{Engine: engine, Server: "srv_standby", PrimaryServer: "srv_primary", Service: "db"}
		if got := f.replicaStatus(t.Context(), replicaEnv, p); got.GetPrimaryUnanswered() {
			t.Errorf("%v: a primary out of time reads as unanswered", engine)
		}
	}
}

// freshnessAt says whether a freshness note's first name is an instant, as the panel reads it.
func freshnessAt(name string) bool {
	_, err := time.Parse(time.RFC3339, name)
	return err == nil
}
