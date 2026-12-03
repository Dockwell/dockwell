// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"testing"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
)

func runReviewedRelayAgent(t *testing.T, m *Manager, dir string) {
	t.Helper()
	engine := dockertest.New(t)
	engine.APIVersion, engine.EngineVersion = "1.50", "28.2.0"
	engine.AddNetwork(docker.Network{Name: "test", Driver: "bridge"})
	m.Dir, m.Docker = dir, engine.Client()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	meshTrialCommand(ctx, t, "", "iptables", "-N", "DOCKER-USER")
	go m.Maintain(ctx)
	configs := make(chan *agentv1.MeshPathProbeConfig, 1)
	go m.RunPathProbes(ctx, configs)
	var last *agentv1.MeshPathProbeConfig
	input, output := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)
	for {
		var desired *agentv1.MeshDesired
		if err := input.Decode(&desired); errors.Is(err, io.EOF) {
			return
		} else if err != nil {
			t.Fatal(err)
		}
		if desired != nil {
			if probes := desired.GetPathProbes(); !proto.Equal(last, probes) {
				select {
				case <-configs:
				default:
				}
				configs <- probes
				last = probes
			}
			if err := m.Apply(ctx, desired); err != nil {
				t.Fatal(err)
			}
		}
		if err := output.Encode(m.Report(ctx)); err != nil {
			t.Fatal(err)
		}
	}
}
