// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"testing"

	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/container"
)

// An agent that couldn't open its sealed desired store would deploy an app's
// secret files and then refuse every Start, Restart and rollback of it, so it
// doesn't claim secret files at all and the plan is refused up front.
func TestSecretFilesNeedTheSealedStore(t *testing.T) {
	client := &docker.Client{}
	ready := func() *container.Docker {
		return &container.Docker{SecretFiles: container.NewSecretFiles(t.TempDir(), client)}
	}
	values := func(resource.Ref) (map[resource.Use]string, error) { return nil, nil }

	withStore := ready()
	withStore.SecretFileValues = values
	if !(&Config{Docker: client, RunControl: withStore}).mountsSecretFiles() {
		t.Fatal("an agent with Docker, a writable folder and its sealed store should claim secret files")
	}
	if (&Config{Docker: client, RunControl: ready()}).mountsSecretFiles() {
		t.Error("an agent without its sealed store claims secret files it can't restore on Start")
	}
	if (&Config{RunControl: withStore}).mountsSecretFiles() {
		t.Error("an agent without Docker claims secret files")
	}
	if (&Config{Docker: client}).mountsSecretFiles() {
		t.Error("an agent with no runtime claims secret files")
	}
}
