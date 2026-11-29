// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"

	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/gen/dockwell/v1/dockwellv1connect"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestDatabaseReplicaRefusesNonPostgresAndDisabledMesh(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		f := startFull(t, backend, nil)
		b := signedIn(t, f)
		engine := f.addDockerServer(t)
		var asked atomic.Int32
		var pg, redis []string
		engine.Registry["postgres:17"] = readablePostgres(&asked, &pg)
		engine.Registry["redis:7"] = readableRedis(&redis)
		compose := dockwellv1connect.NewComposeServiceClient(b, b.origin, connect.WithProtoJSON())
		ch := changeClient(b, b.origin)
		apply(t, ch, importCompose(t, compose, databaseStack, map[string]string{"DB_PASSWORD": "fixture-password"}, false))
		client := databaseClient(b, b.origin)
		for _, test := range []struct {
			id     string
			reason string
		}{
			{"db", "mesh_off"},
			{"cache", "needs_postgres_primary"},
		} {
			_, err := client.AddDatabaseReplica(t.Context(), connect.NewRequest(&v1.AddDatabaseReplicaRequest{Id: test.id, Server: "standby"}))
			if connect.CodeOf(err) != connect.CodeFailedPrecondition || reasonOf(err) != test.reason {
				t.Errorf("adding a standby for %s = %v, want %s", test.id, err, test.reason)
			}
		}
		result, err := client.ListDatabaseReplicas(t.Context(), connect.NewRequest(&v1.ListDatabaseReplicasRequest{Id: "db"}))
		if err != nil || len(result.Msg.GetReplicas()) != 0 || len(result.Msg.GetCandidates()) != 0 {
			t.Fatalf("replica list on a single server = %v, %v", result, err)
		}
	})
}
