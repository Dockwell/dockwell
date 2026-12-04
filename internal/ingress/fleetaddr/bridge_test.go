// SPDX-License-Identifier: AGPL-3.0-only

package fleetaddr

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/docker"
)

// A Docker network in the fleet range that the private network gave its subnet is
// marked leased, for the plan that moves it (#1060); one a person made, or one whose
// labels name another subnet, is not.
func TestAConflictingBridgeThePrivateNetworkLeasedIsMarked(t *testing.T) {
	fleet := netip.MustParsePrefix("10.112.15.192/26")
	leased := map[string]string{docker.LabelMeshScope: "env_01jabc", docker.LabelMeshSubnet: "10.112.15.192/26"}
	for _, c := range []struct {
		name   string
		driver string
		labels map[string]string
		subnet string
		want   bool
	}{
		{name: "the private network's lease", driver: "bridge", labels: leased, subnet: "10.112.15.192/26", want: true},
		{name: "a person's bridge", driver: "bridge", subnet: "10.112.15.192/26"},
		{name: "labels naming another subnet", driver: "bridge", labels: leased, subnet: "10.112.15.0/24"},
		{name: "not a bridge", driver: "macvlan", labels: leased, subnet: "10.112.15.192/26"},
	} {
		t.Run(c.name, func(t *testing.T) {
			in := inventory{networks: []docker.Network{{
				ID: "4f1c9a", Name: "dockwell-mesh-env_01jabc", Driver: c.driver, Labels: c.labels,
				IPAM: docker.IPAM{Config: []docker.IPAMConfig{{Subnet: c.subnet}}},
			}}}
			err := (&Kernel{}).checkRangeConflicts(in, fleet)
			got := conflictsOf([]error{err})
			if len(got) != 1 || got[0].GetLeased() != c.want || got[0].GetNetworkId() != "4f1c9a" {
				t.Fatalf("the conflict was %v, want leased %v", got, c.want)
			}
			if !strings.HasSuffix(err.Error(), "conflicts with Docker network dockwell-mesh-env_01jabc. Use a fleet range outside that policy or move the conflicting rule or route") {
				t.Errorf("the words changed: %q", err)
			}
		})
	}
}

// fakeNetworks serves a Docker Engine that knows networks by ID, with their drivers.
func fakeNetworks(t *testing.T, drivers map[string]string) *docker.Client {
	t.Helper()
	socket := filepath.Join(t.TempDir(), "docker.sock")
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/version" {
			_, _ = io.WriteString(w, `{"ApiVersion":"1.47","MinAPIVersion":"1.24"}`)
			return
		}
		_, id, _ := strings.Cut(r.URL.Path, "/networks/")
		driver, ok := drivers[id]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `{"Id":"`+id+`","Name":"`+id+`","Driver":"`+driver+`"}`)
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	client := docker.New(socket)
	t.Cleanup(client.Close)
	return client
}

// A replica on no Docker bridge at all gets the code and the networks it's on, with
// the words it had (#1060). One on a bridge that changed under it, or on a network
// the Engine couldn't say, keeps the words alone, as the next reconcile may find it.
func TestAReplicaOnNoBridgeSaysWhatItsOn(t *testing.T) {
	client := fakeNetworks(t, map[string]string{"lan": "macvlan", "swarm": "overlay", "shop": "bridge"})
	on := func(names ...string) *docker.Container {
		c := &docker.Container{}
		c.NetworkSettings.Networks = map[string]*docker.EndpointSettings{}
		for _, n := range names {
			c.NetworkSettings.Networks[n] = &docker.EndpointSettings{NetworkID: n}
		}
		return c
	}
	err := bridgeless(t.Context(), client, on("lan", "swarm"), []string{"lan", "swarm"})
	nb, ok := errors.AsType[*noBridge](err)
	if !ok || err.Error() != "the fleet replica has no suitable Docker bridge" {
		t.Fatalf("a replica on macvlan and an overlay said %v", err)
	}
	want := []*dockwellv1.FleetReplicaNetwork{{Name: "lan", Driver: "macvlan"}, {Name: "swarm", Driver: "overlay"}}
	if len(nb.networks) != len(want) || !proto.Equal(nb.networks[0], want[0]) || !proto.Equal(nb.networks[1], want[1]) {
		t.Errorf("it named %v, want %v", nb.networks, want)
	}
	for _, names := range [][]string{{"lan", "shop"}, {"lan", "gone"}} {
		err := bridgeless(t.Context(), client, on(names...), names)
		if _, ok := errors.AsType[*noBridge](err); ok || err == nil || err.Error() != "the fleet replica has no suitable Docker bridge" {
			t.Errorf("a replica on %v said %v", names, err)
		}
	}
}

// A replica on no bridge reaches Status with its code and networks, and the words
// it had; a range conflict, which stops the whole server, says that instead; and the
// next sync clears it.
func TestNoBridgeReachesItsTarget(t *testing.T) {
	lan := []*dockwellv1.FleetReplicaNetwork{{Name: "lan", Driver: "macvlan"}}
	web := Target{Address: "10.112.15.193", Service: "web"}
	api := Target{Address: "10.112.15.194", Service: "api"}
	k := &Kernel{}
	k.clearIssues()
	k.noteIssue(web.Address, &noBridge{networks: lan})
	k.noteIssue(api.Address, errors.New("the fleet replica changed while opening its network namespace"))
	got, err := k.Status(t.Context(), []Target{web, api})
	if err != nil {
		t.Fatal(err)
	}
	noBridgeReason := dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_NO_BRIDGE
	if len(got) != 2 || got[0].Reason != noBridgeReason || len(got[0].Networks) != 1 || !proto.Equal(got[0].Networks[0], lan[0]) ||
		got[0].Problem != problemNoBridge || got[0].Stamped {
		t.Fatalf("a replica on no bridge read as %+v", got[0])
	}
	if got[1].Reason != dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_UNSPECIFIED || got[1].Networks != nil {
		t.Errorf("a passing stamp error read as %+v", got[1])
	}

	shop := &dockwellv1.FleetRangeConflict{Range: "10.112.15.192/26", Name: "shop"}
	k.noteRanges([]error{describeConflict(netip.MustParsePrefix(shop.GetRange()), "Docker network shop", shop)}, nil)
	got, err = k.Status(t.Context(), []Target{web})
	if err != nil {
		t.Fatal(err)
	}
	if got[0].Reason != dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_RANGE_CONFLICT || got[0].Networks != nil {
		t.Errorf("a range conflict beside no bridge read as %+v", got[0])
	}

	k.noteRanges(nil, nil)
	k.clearIssues()
	got, err = k.Status(t.Context(), []Target{web})
	if err != nil {
		t.Fatal(err)
	}
	if got[0].Reason != dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_UNSPECIFIED || got[0].Networks != nil || got[0].Problem != "" {
		t.Errorf("a clean sync left %+v", got[0])
	}
}
