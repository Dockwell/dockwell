// SPDX-License-Identifier: AGPL-3.0-only

package container_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/container"
	"github.com/dockwell/dockwell/internal/resource/service"
)

func TestMeshDNSDeployVerifiesAndPlansNoChange(t *testing.T) {
	const gateway = "10.112.0.1"
	injected := []string{"10.127.176.1", "192.0.2.53"}
	for _, explicit := range []bool{false, true} {
		name := "injected"
		if explicit {
			name = "explicit"
		}
		t.Run(name, func(t *testing.T) {
			e := dockertest.New(t)
			images(e)
			e.AddNetwork(docker.Network{ID: "face", Name: "managed", Driver: "bridge"})
			d := &container.Docker{
				Client:     e.Client(),
				MeshBridge: func(context.Context, string) (string, error) { return "managed", nil },
				MeshDNS: func(_ context.Context, req *docker.CreateRequest) error {
					if len(req.HostConfig.DNS) == 0 {
						req.HostConfig.DNS = injected
						req.Labels[docker.LabelMeshDNS] = strings.Join(injected, ",")
					}
					return nil
				},
			}
			local := resource.Local{Drivers: resource.NewRegistry(&service.Driver{Containers: container.Driver{Runtime: d}})}
			ref := resource.Ref{Kind: service.Kind, Scope: env, Name: "web"}
			app := &spec.Container{Image: "nginx:1.27"}
			if explicit {
				app.Dns = []string{gateway}
			}
			desired := &spec.Service{Runs: &spec.Service_App{App: app}}
			apply(t, local, ref, desired)
			unchanged(t, local, ref, desired)
			got, err := e.Client().InspectContainer(t.Context(), service.ContainerName(ref))
			if err != nil {
				t.Fatal(err)
			}
			want, marker := injected, strings.Join(injected, ",")
			if explicit {
				want, marker = []string{gateway}, ""
			}
			if !slices.Equal(got.HostConfig.DNS, want) || got.Config.Labels[docker.LabelMeshDNS] != marker {
				t.Fatalf("unexpected runtime DNS or marker: %v %v", got.HostConfig.DNS, got.Config.Labels[docker.LabelMeshDNS])
			}
		})
	}
}
