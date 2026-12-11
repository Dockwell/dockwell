// SPDX-License-Identifier: AGPL-3.0-only

package container

import (
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
)

func TestIsOfficialMongoImageProvenance(t *testing.T) {
	e := dockertest.New(t)
	c := e.Client()
	d := &Docker{Client: c}

	e.Registry["mongo:8.0"] = dockertest.Image{
		Config: docker.Config{Entrypoint: []string{"docker-entrypoint.sh"}, Cmd: []string{"mongod"}},
	}
	if err := c.PullImage(t.Context(), "mongo:8.0", nil); err != nil {
		t.Fatal(err)
	}
	officialImg, err := c.InspectImage(t.Context(), "mongo:8.0")
	if err != nil {
		t.Fatal(err)
	}

	e.AddLocalImage("mongo:local-custom", dockertest.Image{
		Config: docker.Config{Entrypoint: []string{"docker-entrypoint.sh"}, Cmd: []string{"mongod"}},
	})
	localImg, err := c.InspectImage(t.Context(), "mongo:local-custom")
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name      string
		container *docker.Container
		want      bool
	}{
		{
			name: "official image ref and digest",
			container: &docker.Container{
				Image:  officialImg.ID,
				Config: docker.Config{Image: "mongo:8.0"},
			},
			want: true,
		},
		{
			name: "pinned workload image ID with kept reference label and official digest",
			container: &docker.Container{
				Image: officialImg.ID,
				Config: docker.Config{
					Image:  officialImg.ID,
					Labels: map[string]string{labelKeptImageRef: "mongo:8.0"},
				},
			},
			want: true,
		},
		{
			name: "image ID without kept reference label stays out",
			container: &docker.Container{
				Image:  officialImg.ID,
				Config: docker.Config{Image: officialImg.ID},
			},
			want: false,
		},
		{
			name: "renamed repo stays out",
			container: &docker.Container{
				Image:  officialImg.ID,
				Config: docker.Config{Image: "ghcr.io/acme/mongo:8.0"},
			},
			want: false,
		},
		{
			name: "custom local image tagged mongo without registry RepoDigest stays out",
			container: &docker.Container{
				Image:  localImg.ID,
				Config: docker.Config{Image: "mongo:local-custom"},
			},
			want: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, got := d.inspectOfficialMongoImage(t.Context(), tc.container); got != tc.want {
				t.Errorf("inspectOfficialMongoImage() = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestExistingUnarmedMongoContainerIsNotRecoveredByHealthy(t *testing.T) {
	e := dockertest.New(t)
	c := e.Client()
	e.Registry["mongo:8.0"] = dockertest.Image{
		Config:    docker.Config{Entrypoint: []string{"docker-entrypoint.sh"}, Cmd: []string{"mongod"}},
		ExitCodes: []int{48},
		PrintsByStart: [][]string{{
			"MongoDB init process complete; ready for start up.",
			`{"t":{"$date":"2026-12-10T23:03:26.007+00:00"},"s":"E","c":"CONTROL","id":20568,"ctx":"initandlisten","msg":"Error setting up listener","attr":{"error":{"code":9001,"codeName":"SocketException","errmsg":"0.0.0.0:27017 :: caused by :: setup bind :: caused by :: Address already in use"}}}`,
		}},
	}
	if err := c.PullImage(t.Context(), "mongo:8.0", nil); err != nil {
		t.Fatal(err)
	}
	project := docker.Project("env_unarmed")
	name := docker.InstanceName(project, "db", 1)
	id, err := c.CreateContainer(t.Context(), name, &docker.CreateRequest{
		Image: "mongo:8.0",
		Labels: map[string]string{
			docker.LabelProject: project,
			docker.LabelService: "db",
			docker.LabelNumber:  "1",
			docker.LabelOneoff:  "False",
		},
		HostConfig: docker.HostConfig{RestartPolicy: docker.RestartPolicy{Name: "no"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.StartContainer(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	d := &Docker{Client: c, Settle: time.Millisecond, Poll: time.Millisecond, Soak: -1}
	target := Target{Project: project, Service: "db", Name: name}
	if err := d.Healthy(t.Context(), target); err == nil {
		t.Fatal("Healthy succeeded on an unarmed existing container exiting 48, want failure")
	}
}
