// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/changes"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/backuppolicy"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/resource/variable"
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
}

func (p *replicaProposal) Propose(_ context.Context, proposal revision.Proposal) (*revision.Plan, error) {
	p.Proposal = proposal
	return &revision.Plan{Change: "chg_replica", Notes: proposal.Notes}, nil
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
	store *store.DB
	plans *replicaProposal
	up    map[string]bool
	calls []replicaOperation
	ask   func(string, *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error)
}

func newReplicaFixture(t *testing.T, backend store.Backend) *replicaFixture {
	t.Helper()
	db, _ := storetest.Open(t, backend)
	kinds := resource.NewRegistry(pgreplica.Type{}, &service.Driver{}, variable.Type{}, variable.SecretType{})
	f := &replicaFixture{
		store: db, plans: &replicaProposal{},
		up:      map[string]bool{"srv_primary": true, "srv_standby": true, "srv_other": true},
		Handler: New(replicaChangeAPI{}, nil, nil, db, secretstest.Keeper(db, kinds), slog.New(slog.DiscardHandler)),
	}
	f.replicaEngine = f.plans
	f.replicaConnected = func(server string) bool { return f.up[server] }
	f.now = func() time.Time { return time.Unix(1770000000, 0) }
	f.replicaRPC = func(_ context.Context, server string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		f.calls = append(f.calls, call.GetOperation())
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
		if kind == "service" || kind == string(pgreplica.Kind) || kind == string(variable.SecretKind) {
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
		Slot: "dw_rep_1234567890abcdef12345678", WalLimitMib: 128,
	}
}

func fixturePrimary() *spec.Service {
	return &spec.Service{Runs: &spec.Service_App{App: &spec.Container{
		Image:  replicaImage,
		Mounts: []*spec.Mount{{Target: "/var/lib/postgresql/data", Source: &spec.Mount_Volume{Volume: "data"}}},
	}}}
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
		if err != nil || !strings.Contains(message, "scheduled") {
			t.Fatalf("removal while the standby is missing = %q, %v", message, err)
		}
		f.operations(t, agentv1.PostgresReplicaCall_OPERATION_DEAUTHORIZE, agentv1.PostgresReplicaCall_OPERATION_REMOVE)
		f.retryReplicaJobs(ctx)
		f.operations(t)
		f.up[p.GetServer()] = true
		f.retryReplicaJobs(ctx)
		f.operations(t, agentv1.PostgresReplicaCall_OPERATION_REMOVE)
		f.retryReplicaJobs(ctx)
		f.operations(t)

		f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
			switch call.GetOperation() {
			case agentv1.PostgresReplicaCall_OPERATION_INSPECT_PRIMARY:
				return &agentv1.PostgresReplicaResult{Address: p.GetPrimaryAddress(), Port: p.GetPort(), Major: p.GetMajor(), Image: p.GetImage()}, nil
			case agentv1.PostgresReplicaCall_OPERATION_PREPARE:
				if call.GetReplica().GetPassword() != "" {
					t.Fatal("PREPARE received the replication password")
				}
				return &agentv1.PostgresReplicaResult{Address: "10.112.0.62"}, nil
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
			agentv1.PostgresReplicaCall_OPERATION_AUTHORIZE, agentv1.PostgresReplicaCall_OPERATION_SEED,
			agentv1.PostgresReplicaCall_OPERATION_DEAUTHORIZE, agentv1.PostgresReplicaCall_OPERATION_REMOVE)
		f.up[p.GetServer()] = true
		f.retryReplicaJobs(ctx)
		f.operations(t, agentv1.PostgresReplicaCall_OPERATION_REMOVE)

		f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
			if call.GetOperation() == agentv1.PostgresReplicaCall_OPERATION_PREPARE {
				return nil, errors.New("the standby container could not be made")
			}
			return &agentv1.PostgresReplicaResult{Address: p.GetPrimaryAddress(), Port: p.GetPort(), Major: p.GetMajor(), Image: p.GetImage()}, nil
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
		f.operations(t)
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
		p.PrimaryAway = false
		if _, err := f.promoteReplica(ctx, replicaEnv, p); err != nil {
			t.Fatal(err)
		}
		f.operations(t, agentv1.PostgresReplicaCall_OPERATION_FENCE, agentv1.PostgresReplicaCall_OPERATION_PROMOTE)
	})
}

func TestReplicaRPCsReviewAddRemoveAndPromotion(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		f, ctx, p := newReplicaFixture(t, backend), t.Context(), fixtureReplica()
		f.save(t, "service", replicaEnv, p.GetService(), p.GetDatabaseId(), fixturePrimary(), p.GetPrimaryServer())
		f.save(t, "service", replicaEnv, "web", "svc_web", &spec.Service{Runs: &spec.Service_App{App: &spec.Container{Image: "nginx"}}}, p.GetServer())
		peer := &v1.ServerMeshPeer{ServerId: p.GetServer(), Name: p.GetServer(), Running: true}
		f.replicaMesh = func(context.Context) (*v1.GetServerMeshResponse, error) {
			return &v1.GetServerMeshResponse{Servers: []*v1.ServerMesh{{ServerId: p.GetPrimaryServer(), Address: "10.111.255.1", Peers: []*v1.ServerMeshPeer{peer}}}}, nil
		}
		f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
			switch call.GetOperation() {
			case agentv1.PostgresReplicaCall_OPERATION_INSPECT_PRIMARY:
				return &agentv1.PostgresReplicaResult{
					Address: p.GetPrimaryAddress(), Port: p.GetPort(), Major: p.GetMajor(), Image: p.GetImage(),
					Container: p.GetPrimaryContainer(), PrimaryVolume: p.GetPrimaryVolume(), WalLimitMib: p.GetWalLimitMib(),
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
		if err := add(p.GetServer(), 17); err != nil {
			t.Fatal(err)
		}
		planned := f.plans.Edits[0]
		if planned.Ref.Kind != pgreplica.Kind || planned.Spec.(*spec.PostgresReplica).GetWalLimitMib() != 128 ||
			!slices.ContainsFunc(f.plans.Notes, func(n revision.Note) bool { return strings.Contains(n.Message, "128 MiB") }) {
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
				return strings.Contains(n.Message, "0/1200") && strings.Contains(n.Message, "30m0s")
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

func TestReplicaPromotionRepointsHostAddressAndURL(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		f, ctx, p := newReplicaFixture(t, backend), t.Context(), fixtureReplica()
		db := &placed{ref: resource.Ref{Kind: "service", Scope: replicaEnv, Name: "db"}, spec: fixturePrimary()}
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
			want := map[string]string{"DB_HOST": "10.112.0.62", "DB_ADDRESS": "10.112.0.62:5432", "PRIVATE_ADDRESS": "10.112.0.62:5432"}
			for _, edit := range edits {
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
		l.MeetsEnvironment = replicaEnv
		f.save(t, "link", "env_other", "client", "lnk_other", l, "")
		if err := f.store.View(ctx, func(tx *store.Tx) error {
			_, _, err := f.repointReplicaLinks(ctx, tx, db, p, "10.112.0.62")
			return err
		}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatalf("cross-environment link = %v, want refusal", err)
		}
	})
}
