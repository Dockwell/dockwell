// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/container"
)

type fleetCacheDockerFixture struct {
	source, target                 dockerNode
	sourceNetwork, targetNetwork   string
	sourceAddress, targetAddress   string
	scope, database, cli, password string
	reader, worker, privateName    string
	catalog                        *spec.Container
	path                           *agentv1.MeshPortPath
	sourceUsers                    *database.UserDriver
	client                         func(string, []string) (string, error)
}

func (f fleetCacheDockerFixture) moveAndUndo(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	const service = "shared-db"
	accounts := []struct{ reader, container, password string }{
		{"blog", f.reader, f.password},
		{"worker", f.worker, "a-different-password-for-worker"},
	}
	ref := func(user string) resource.Ref {
		return resource.Ref{Kind: database.UserKind, Scope: f.scope, Name: user}
	}
	apply := func(t *testing.T, users *database.UserDriver, user, password string) {
		t.Helper()
		want := &spec.DatabaseUser{Service: service, Password: strings.ToUpper(user) + "_DATABASE_PASSWORD", Shared: true, KeyPrefix: user + ":", KeepsApart: true}
		call := resource.WithValues(ctx, map[string]string{database.CacheUserPasswordBinding: password})
		if err := users.Apply(call, resource.Step{Ref: ref(user), Action: resource.ActionCreate}, want); err != nil {
			t.Fatal(err)
		}
		if err := users.Verify(ctx, ref(user), want); err != nil {
			t.Fatal(err)
		}
	}
	apply(t, f.sourceUsers, accounts[1].reader, accounts[1].password)
	command := func(t *testing.T, node dockerNode, args ...string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, "docker", append([]string{"--host=unix://" + node.socket}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("Docker %s: %v\n%s", args[0], err, out)
		}
	}
	login := func(t *testing.T, host, user, reader, password string, args ...string) (string, error) {
		t.Helper()
		return f.client(reader, cacheLinkCommand(f.cli, host, user, password, args...))
	}
	seed := func(t *testing.T) {
		t.Helper()
		for _, a := range accounts {
			until := time.Now().Add(time.Minute)
			for {
				got, err := login(t, f.privateName, a.reader, a.container, a.password, "SET", a.reader+":key", a.reader)
				if err == nil && got == "OK" {
					break
				}
				if time.Now().After(until) {
					t.Fatalf("%s could not seed its scoped key: %s, %v", a.reader, got, err)
				}
				time.Sleep(time.Second)
			}
		}
	}
	seed(t)
	targetUsers := &database.UserDriver{Client: docker.New(f.target.socket), Dir: t.TempDir()}
	move := func(t *testing.T, from, to dockerNode, old, network, address string, sourceUsers, destUsers *database.UserDriver, remote bool) string {
		t.Helper()
		command(t, from, "stop", old)
		command(t, from, "rm", old)
		copyCacheVolumes(t, from, to, f.scope, service, f.catalog)
		newCache := startCatalogLinkDatabase(t, to, f.scope, service, network, address, f.catalog)
		for _, a := range accounts {
			apply(t, destUsers, a.reader, a.password)
		}
		readers := &Manager{Docker: docker.New(f.target.socket)}
		if remote {
			// The two running agents already have this WireGuard path. The
			// check takes the exact staged address and bypasses DNS.
			readers.portPaths = []portPath{{app: true, path: f.path, db: netip.MustParseAddr(address), port: 6379}}
		}
		for _, a := range accounts {
			ask := &agentv1.CheckFleetCacheCall{
				Environment: f.scope, Reader: a.reader,
				CacheEnvironment: f.scope, Cache: service, Port: 6379, User: a.reader,
			}
			if remote {
				ask.Address = address
			}
			if err := readers.CheckFleetCache(ctx, ask, a.password); err != nil {
				t.Fatalf("check from %s: %v", a.reader, err)
			}
		}
		for _, a := range accounts {
			if err := sourceUsers.Apply(ctx, resource.Step{Ref: ref(a.reader), Action: resource.ActionDelete}, nil); err != nil {
				t.Fatal(err)
			}
			if got, err := sourceUsers.Observe(ctx, ref(a.reader)); err != nil || got != nil {
				t.Fatalf("source still has %s's ACL record: %v, %v", a.reader, got, err)
			}
		}
		return newCache
	}
	assertReaders := func(t *testing.T, host string) {
		t.Helper()
		for i, a := range accounts {
			got, err := login(t, host, a.reader, a.container, a.password, "GET", a.reader+":key")
			if err != nil || got != a.reader {
				t.Fatalf("%s couldn't read its moved key: %q, %v", a.reader, got, err)
			}
			other := accounts[1-i].reader
			if got, err := login(t, host, a.reader, a.container, a.password, "GET", other+":key"); err == nil || !strings.Contains(got, "NOPERM") {
				t.Fatalf("%s wasn't held to its key prefix: %q, %v", a.reader, got, err)
			}
			if got, err := login(t, host, a.reader, a.container, a.password, "PUBLISH", other+":channel", "proof"); err == nil || !strings.Contains(got, "NOPERM") {
				t.Fatalf("%s wasn't held to its channel prefix: %q, %v", a.reader, got, err)
			}
		}
	}
	var moved string
	if !t.Run("both_readers_sign_in_on_the_destination", func(t *testing.T) {
		moved = move(t, f.source, f.target, f.database, f.targetNetwork, f.targetAddress, f.sourceUsers, targetUsers, false)
		assertReaders(t, f.targetAddress)
	}) {
		return
	}
	t.Run("undo_restores_both_users_and_their_prefixes", func(t *testing.T) {
		move(t, f.target, f.source, moved, f.sourceNetwork, f.sourceAddress, targetUsers, f.sourceUsers, true)
		assertReaders(t, f.privateName)
	})
}

// Both isolated daemons bind their data directories into a fixture directory
// visible here. Copy the catalog's managed volumes with the cache stopped.
func copyCacheVolumes(t *testing.T, from, to dockerNode, scope, service string, app *spec.Container) {
	t.Helper()
	ctx := t.Context()
	target := container.Target{Project: docker.Project(scope), Scope: scope, Service: service, Scoped: true}
	for _, mount := range app.GetMounts() {
		if mount.GetVolume() == "" {
			continue
		}
		name := target.VolumeName(mount)
		got, err := docker.New(from.socket).InspectVolume(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		dstClient := docker.New(to.socket)
		if _, err := dstClient.CreateVolume(ctx, &docker.VolumeCreate{Name: name}); err != nil {
			t.Fatal(err)
		}
		dst, err := dstClient.InspectVolume(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		root := filepath.Join(filepath.Dir(to.socket), "docker-data", "volumes")
		if !strings.HasPrefix(dst.Mountpoint, root+string(os.PathSeparator)) {
			t.Fatal(fmt.Errorf("destination volume is outside the fixture: %s", dst.Mountpoint))
		}
		archive := filepath.Join(t.TempDir(), "volume.tar")
		for _, args := range [][]string{{"-C", got.Mountpoint, "-cf", archive, "."}, {"-C", dst.Mountpoint, "-xf", archive}} {
			if out, err := exec.CommandContext(ctx, "tar", args...).CombinedOutput(); err != nil {
				t.Fatalf("copy catalog volume: %v: %s", err, out)
			}
		}
	}
}
