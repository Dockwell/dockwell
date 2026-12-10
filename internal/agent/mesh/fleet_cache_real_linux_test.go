// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/linkpaths"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/resource"
)

type fleetCacheDockerFixture struct {
	source, target                 dockerNode
	sourceNetwork, targetNetwork   string
	sourceAddress, targetAddress   string
	scope, database, cli, password string
	reader, worker, privateName    string
	catalog                        *spec.Container
	path                           *agentv1.MeshPortPath
	readerAgent, cacheAgent        *portAgent
	readerNetwork                  *agentv1.MeshNetwork
	sourceUsers                    *database.UserDriver
	client                         func(string, []string) (string, error)
}

// The two agents transfer this archive through the same mesh policy that
// carries the readers. Each daemon mounts the volume to pack or import it.
func transferCacheDockerVolume(t *testing.T, source, target *portAgent, sourceID, targetID, environment, key string) {
	t.Helper()
	call := func(a *portAgent, ask *agentv1.FleetVolumeCall) *agentv1.FleetVolumeResult {
		t.Helper()
		raw, err := protojson.Marshal(ask)
		if err != nil {
			t.Fatal(err)
		}
		for until := time.Now().Add(time.Minute); ; {
			got := a.ask(t, "volume "+string(raw))
			result := &agentv1.FleetVolumeResult{}
			if err := protojson.Unmarshal([]byte(strings.TrimPrefix(got, "volume ")), result); err != nil {
				t.Fatalf("%s %s: %s", ask.GetPeerServer(), ask.GetOperation(), got)
			}
			if !result.GetPreparing() {
				return result
			}
			if time.Now().After(until) {
				t.Fatalf("%s did not finish for volume %s", ask.GetOperation(), key)
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	ticket := sha256.Sum256([]byte(t.TempDir()))
	id := fmt.Sprintf("%x", sha256.Sum256(ticket[:]))
	publish := &agentv1.FleetVolumeCall{
		Operation: agentv1.FleetVolumeCall_OPERATION_PUBLISH, Environment: environment,
		Volume: key, PeerServer: targetID, TransferId: id, Ticket: ticket[:], FinalCopy: true,
	}
	closeAsk := &agentv1.FleetVolumeCall{Operation: agentv1.FleetVolumeCall_OPERATION_CLOSE, TransferId: id}
	defer call(source, closeAsk)
	defer call(target, closeAsk)
	receipt := call(source, publish)
	receive := &agentv1.FleetVolumeCall{
		Operation: agentv1.FleetVolumeCall_OPERATION_RECEIVE, Environment: environment,
		Volume: key, PeerServer: sourceID, TransferId: id, Ticket: ticket[:], FinalCopy: true,
		ArchiveBytes: receipt.GetArchiveBytes(), DataBytes: receipt.GetDataBytes(), Checksum: receipt.GetChecksum(),
	}
	for offset := int64(0); ; {
		got := call(target, receive)
		if bytes.Equal(got.GetChecksum(), receipt.GetChecksum()) {
			break
		}
		if got.GetOffset() <= offset || got.GetOffset() >= receipt.GetArchiveBytes() {
			t.Fatalf("volume %s stopped transferring at %d of %d bytes", key, got.GetOffset(), receipt.GetArchiveBytes())
		}
		offset = got.GetOffset()
	}
	receive.Operation = agentv1.FleetVolumeCall_OPERATION_IMPORT
	if got := call(target, receive); !bytes.Equal(got.GetChecksum(), receipt.GetChecksum()) {
		t.Fatalf("volume %s import did not confirm the archive", key)
	}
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
	apply := func(t *testing.T, users *database.UserDriver, user, password string, want *spec.DatabaseUser, peers []string) {
		t.Helper()
		call := resource.WithFleetCacheStage(ctx, resource.FleetCacheStage{Users: peers})
		call = resource.WithValues(call, map[string]string{database.CacheUserPasswordBinding: password})
		if err := users.Apply(call, resource.Step{Ref: ref(user), Action: resource.ActionCreate}, want); err != nil {
			t.Fatal(err)
		}
		if err := users.Verify(ctx, ref(user), want); err != nil {
			t.Fatal(err)
		}
	}
	apply(t, f.sourceUsers, accounts[1].reader, accounts[1].password, &spec.DatabaseUser{
		Service: service, Password: "WORKER_DATABASE_PASSWORD", Shared: true, KeyPrefix: "worker:", KeepsApart: true,
	}, nil)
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
	targetUsers := &database.UserDriver{Client: docker.New(f.target.socket), Dir: t.TempDir(), Wait: 30 * time.Second, Every: time.Second}
	applyPolicy := func(t *testing.T, agent *portAgent, policy *agentv1.MeshDesired) {
		t.Helper()
		raw, err := protojson.Marshal(policy)
		if err != nil {
			t.Fatal(err)
		}
		if got := agent.ask(t, "policy "+string(raw)); got != "policy <nil>" {
			t.Fatal(got)
		}
	}
	// The real agents receive the path the control plane derives for the staged
	// link. It admits the check by direct address while withholding the name.
	stageRemote := func(t *testing.T, address string) {
		t.Helper()
		p := f.path
		link := linkpaths.Link{
			Key: p.GetKey(), AppEnvironment: p.GetAppScope(), Readers: p.GetReaders(), AppServers: []string{p.GetAppServer()},
			DatabaseEnvironment: p.GetDatabaseScope(), DatabaseService: p.GetDatabaseService(), DatabaseServers: []string{p.GetDatabaseServer()},
			Address: address, Port: p.GetPort(), PrivateName: p.GetPrivateName(), Staged: true,
			Engine: spec.LinkEngine_LINK_ENGINE_REDIS,
		}
		if f.cli == "valkey-cli" {
			link.Engine = spec.LinkEngine_LINK_ENGINE_VALKEY
		}
		paths := linkpaths.Paths([]linkpaths.Link{link}, map[string][]*agentv1.MeshNetwork{p.GetAppServer(): {f.readerNetwork}})
		destination, reader := proto.CloneOf(f.source.d), proto.CloneOf(f.target.d)
		destination.PortPaths, reader.PortPaths = paths[p.GetDatabaseServer()], paths[p.GetAppServer()]
		reader.DnsRecords = nil
		applyPolicy(t, f.cacheAgent, destination)
		applyPolicy(t, f.readerAgent, reader)
	}
	aclLines := func(t *testing.T, node dockerNode, cache string) map[string]string {
		t.Helper()
		args := []string{"--host=unix://" + node.socket, "exec", cache}
		args = append(args, cacheLinkCommand(f.cli, "127.0.0.1", "default", "the-administrators", "ACL", "LIST")...)
		out, err := exec.CommandContext(t.Context(), "docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("read cache rules: %v", err)
		}
		lines := map[string]string{}
		for _, line := range strings.Split(string(out), "\n") {
			parts := strings.Fields(line)
			if len(parts) > 1 && parts[0] == "user" {
				lines[parts[1]] = line
			}
		}
		return lines
	}
	move := func(t *testing.T, from, to dockerNode, old, network, address string, sourceUsers, destUsers *database.UserDriver, remote bool) string {
		t.Helper()
		specs := map[string]*spec.DatabaseUser{}
		var peers []string
		rules := aclLines(t, from, old)
		for _, a := range accounts {
			got, err := sourceUsers.Observe(ctx, ref(a.reader))
			if err != nil || got == nil || rules[a.reader] == "" {
				t.Fatalf("read existing user %s: %v", a.reader, err)
			}
			specs[a.reader] = got.(*spec.DatabaseUser)
			peers = append(peers, a.reader)
		}
		command(t, from, "stop", old)
		command(t, from, "rm", old)
		fromAgent, toAgent := f.cacheAgent, f.readerAgent
		fromID, toID := f.path.GetDatabaseServer(), f.path.GetAppServer()
		if remote {
			fromAgent, toAgent, fromID, toID = toAgent, fromAgent, toID, fromID
		}
		for _, mount := range f.catalog.GetMounts() {
			key := mount.GetVolume()
			if key == "" {
				continue
			}
			project := docker.Project(f.scope)
			command(t, to, "volume", "create", "--label", docker.LabelProject+"="+project,
				"--label", docker.LabelVolume+"="+key, docker.ScopedName(project, key))
			transferCacheDockerVolume(t, fromAgent, toAgent, fromID, toID, f.scope, key)
		}
		newCache := startCatalogLinkDatabase(t, to, f.scope, service, network, address, f.catalog)
		for _, a := range accounts {
			apply(t, destUsers, a.reader, a.password, specs[a.reader], peers)
		}
		dstRules := aclLines(t, to, newCache)
		for _, a := range accounts {
			got, err := destUsers.Observe(ctx, ref(a.reader))
			if err != nil || !proto.Equal(got, specs[a.reader]) || dstRules[a.reader] != rules[a.reader] {
				t.Fatalf("the destination changed %s's ACL spec or rules: %v", a.reader, err)
			}
		}
		if remote {
			stageRemote(t, address)
		}
		for _, a := range accounts {
			check := &portCacheCheck{
				Request: agentv1.CheckFleetCacheCall{
					Environment: f.scope, Reader: a.reader, CacheEnvironment: f.scope, Cache: service, Port: 6379, User: a.reader,
				},
				Password: a.password,
			}
			if remote {
				check.Request.Address = address
			}
			raw, err := json.Marshal(check)
			if err != nil {
				t.Fatal(err)
			}
			if got := f.readerAgent.ask(t, "cache "+string(raw)); got != "cache <nil>" {
				t.Fatalf("check from %s: %s", a.reader, got)
			}
		}
		if remote {
			applyPolicy(t, f.cacheAgent, f.source.d)
			applyPolicy(t, f.readerAgent, f.target.d)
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
	assertReaders := func(t *testing.T, host, suffix string) {
		t.Helper()
		for i, a := range accounts {
			got, err := login(t, host, a.reader, a.container, a.password, "GET", a.reader+":key")
			if err != nil || got != a.reader+suffix {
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
		assertReaders(t, f.targetAddress, "")
		for _, a := range accounts {
			got, err := login(t, f.targetAddress, a.reader, a.container, a.password, "SET", a.reader+":key", a.reader+"-after-move")
			if err != nil || got != "OK" {
				t.Fatalf("%s could not write to the moved cache: %s, %v", a.reader, got, err)
			}
		}
	}) {
		return
	}
	t.Run("undo_restores_both_users_and_their_prefixes", func(t *testing.T) {
		move(t, f.target, f.source, moved, f.sourceNetwork, f.sourceAddress, targetUsers, f.sourceUsers, true)
		assertReaders(t, f.privateName, "-after-move")
	})
}
