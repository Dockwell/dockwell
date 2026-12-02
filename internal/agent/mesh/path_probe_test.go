// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"context"
	"net"
	"os"
	"strconv"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	fleet "github.com/dockwell/dockwell/internal/mesh"
)

func TestPathListenerRejectsUnauthenticatedExpiredAndExcessDatagrams(t *testing.T) {
	now := time.Unix(1_000, 0)
	key := bytes.Repeat([]byte{1}, 32)
	l := new(pathListener)
	l.install(&agentv1.MeshPathProbeConfig{
		ExpiresUnix: now.Add(time.Minute).Unix(),
		Peers:       []*agentv1.MeshPathProbePeer{{ServerId: "peer", ReceiveKey: key}},
	})
	bad := pathRequest(bytes.Repeat([]byte{2}, 32))
	forged := pathRequest(key)
	forged[pathTagOffset] ^= 1
	if l.respond(bad[:], now) || l.respond(forged[:], now) || l.respond(forged[:10], now) {
		t.Fatal("listener accepted an unauthenticated datagram")
	}
	for range 6 {
		req := pathRequest(key)
		want := req
		signPath(want[:], key, true)
		if !l.respond(req[:], now) || req != want {
			t.Fatal("listener did not sign an equal-sized answer")
		}
	}
	excess := pathRequest(key)
	if l.respond(excess[:], now) {
		t.Fatal("listener accepted a datagram above the rate limit")
	}
	if !l.respond(excess[:], now.Add(time.Second)) {
		t.Fatal("the rate limit did not recover")
	}
	expired := pathRequest(key)
	if l.respond(expired[:], now.Add(time.Minute)) {
		t.Fatal("listener accepted an expired credential")
	}
}

func TestPathProbeRefusesDestinationsOutsideTheGrant(t *testing.T) {
	key := bytes.Repeat([]byte{1}, 32)
	e := &agentv1.MeshPathProbeEndpoint{Kind: fleet.PathIPv4, Address: "198.51.100.2:51820"}
	grant := &agentv1.MeshPathProbePeer{ServerId: "peer", SendKey: key, Endpoints: []*agentv1.MeshPathProbeEndpoint{e}}
	outside := &agentv1.MeshPathProbeEndpoint{Kind: fleet.PathIPv4, Address: "198.51.100.3:51820"}
	if got := testPath(t.Context(), grant, outside, nil, true); got != nil {
		t.Fatalf("the probe reached an address outside the grant: %v", got)
	}
}

func TestPathListenerAnswersOnUDP(t *testing.T) {
	key := bytes.Repeat([]byte{1}, 32)
	l := new(pathListener)
	l.install(&agentv1.MeshPathProbeConfig{
		ExpiresUnix: time.Now().Add(time.Minute).Unix(),
		Peers:       []*agentv1.MeshPathProbePeer{{ServerId: "peer", ReceiveKey: key}},
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	socket, err := listenPath(ctx, "udp4", 0, l)
	if err != nil {
		t.Fatal(err)
	}
	defer socket.Close()
	c, err := net.DialTimeout("udp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(socket.LocalAddr().(*net.UDPAddr).Port)), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	req := pathRequest(key)
	if _, err := c.Write(req[:]); err != nil {
		t.Fatal(err)
	}
	signPath(req[:], key, true)
	got := make([]byte, len(req)+1)
	n, err := c.Read(got)
	if err != nil || !bytes.Equal(got[:n], req[:]) {
		t.Fatalf("no authenticated UDP reply: %v", err)
	}
}

func TestProbeGrantsStayOutOfMeshCheckpoint(t *testing.T) {
	m := &Manager{Dir: t.TempDir(), Fake: true}
	secret := bytes.Repeat([]byte{3}, 32)
	policy := &agentv1.MeshDesired{Generation: 1, PathProbes: &agentv1.MeshPathProbeConfig{
		Peers: []*agentv1.MeshPathProbePeer{{ServerId: "peer", SendKey: secret}},
	}}
	if err := m.Apply(t.Context(), policy); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(m.file("desired.pb"))
	if err != nil {
		t.Fatal(err)
	}
	var saved agentv1.MeshDesired
	if err := proto.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.GetPathProbes() != nil || bytes.Contains(raw, secret) {
		t.Fatal("the durable policy contained a probe grant")
	}
}
