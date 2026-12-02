// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	agentmesh "github.com/dockwell/dockwell/internal/agent/mesh"
	"github.com/dockwell/dockwell/internal/mesh"
)

func TestMeshPolicySurvivesItsOwnControlStream(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	m := &agentmesh.Manager{Dir: t.TempDir(), Fake: true}
	policy := &agentv1.MeshDesired{
		Address: "10.109.0.1/32", ContainerBlock: "10.110.0.0/24", ListenPort: mesh.Port, Generation: 2,
		Peers: []*agentv1.MeshPeer{{ServerId: "b", Address: "10.109.0.2/32", Endpoint: "192.0.2.1:51820"}},
	}
	digest := mesh.PolicyDigest(policy)
	desired := make(chan *agentv1.MeshDesired, 1)
	d := proto.CloneOf(policy)
	d.PathProbes = &agentv1.MeshPathProbeConfig{
		ExpiresUnix: time.Now().Add(time.Minute).Unix(),
		Peers:       []*agentv1.MeshPathProbePeer{{ServerId: "b"}},
	}
	desired <- d
	applied := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		done <- runMeshStream(ctx, Config{Mesh: m, Logger: slog.New(slog.DiscardHandler)}, desired, func(req *agentv1.ConnectRequest) error {
			if bytes.Equal(req.GetMeshReport().GetApplied(), digest) {
				select {
				case applied <- struct{}{}:
				default:
				}
			}
			return nil
		})
	}()
	select {
	case <-applied:
	case <-time.After(5 * time.Second):
		t.Fatal("the agent never acknowledged its direct peer")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if report := m.Report(t.Context()); !report.GetRunning() || !bytes.Equal(report.GetApplied(), digest) {
		t.Fatalf("losing the stream changed the running policy: %v", report)
	}
	raw, err := os.ReadFile(filepath.Join(m.Dir, "desired.pb"))
	if err != nil {
		t.Fatal(err)
	}
	var saved agentv1.MeshDesired
	if err := proto.Unmarshal(raw, &saved); err != nil || !proto.Equal(&saved, policy) {
		t.Fatalf("losing the stream changed the checkpoint: %v, %v", &saved, err)
	}
}
