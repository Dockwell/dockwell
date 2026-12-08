// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/netip"
	"slices"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	fleet "github.com/dockwell/dockwell/internal/mesh"
)

// sortedPublicKeys returns n distinct public keys in ascending byte order.
func sortedPublicKeys(t *testing.T, n int) []wgtypes.Key {
	t.Helper()
	keys := make([]wgtypes.Key, n)
	for i := range keys {
		private, err := wgtypes.GeneratePrivateKey()
		if err != nil {
			t.Fatal(err)
		}
		keys[i] = private.PublicKey()
	}
	slices.SortFunc(keys, func(a, b wgtypes.Key) int { return bytes.Compare(a[:], b[:]) })
	return keys
}

func TestOnlyTheHigherKeyHoldsItsFirstEchoAndOnlyWithoutASession(t *testing.T) {
	keys := sortedPublicKeys(t, 2)
	low, high := keys[0], keys[1]
	now := time.Date(2026, 12, 7, 0, 34, 49, 0, time.UTC)
	for _, c := range []struct {
		name              string
		handshake, keySet time.Time
		holds             bool
	}{
		{"no handshake yet", time.Time{}, time.Time{}, true},
		{"a session from 10 s ago", now.Add(-10 * time.Second), time.Time{}, false},
		{"a session about to expire", now.Add(-wireGuardRejectAfter + time.Second), time.Time{}, false},
		{"keys WireGuard has just rejected", now.Add(-wireGuardRejectAfter), time.Time{}, true},
		{"keys rejected long ago", now.Add(-time.Hour), time.Time{}, true},
		{"a handshake the clock now puts ahead", now.Add(time.Minute), time.Time{}, false},
		// A new private key drops the sessions, but WireGuard keeps the time.
		{"a handshake from before this end's key change", now.Add(-10 * time.Second), now.Add(-5 * time.Second), true},
		{"a handshake since this end's key change", now.Add(-time.Second), now.Add(-5 * time.Second), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := holdsFirstEcho(high, &wgtypes.Peer{PublicKey: low, LastHandshakeTime: c.handshake}, now, c.keySet); got != c.holds {
				t.Fatalf("the higher key holds: %t, want %t", got, c.holds)
			}
			// The lower key's echo always goes at once: it is the one that starts the tunnel.
			if holdsFirstEcho(low, &wgtypes.Peer{PublicKey: high, LastHandshakeTime: c.handshake}, now, c.keySet) {
				t.Fatal("the lower key held its echo")
			}
		})
	}
	if holdsFirstEcho(high, nil, now, time.Time{}) {
		t.Fatal("held an echo to a peer WireGuard doesn't have")
	}
	if holdsFirstEcho(high, &wgtypes.Peer{PublicKey: high}, now, time.Time{}) {
		t.Fatal("held an echo to its own key")
	}
}

func TestHeldEchoesWaitInTheirOwnGroup(t *testing.T) {
	keys := sortedPublicKeys(t, 4)
	// This end's key is the third: it holds echoes to the two lower keys
	// without a session, and none to the highest.
	self := keys[2]
	now := time.Now()
	peers := []*agentv1.MeshPeer{
		{ServerId: "lower-new", PublicKey: keys[0][:], Address: "10.111.0.1/32"},
		{ServerId: "lower-live", PublicKey: keys[1][:], Address: "10.111.0.2/32"},
		{ServerId: "higher-new", PublicKey: keys[3][:], Address: "10.111.0.4/32"},
		{ServerId: "removed", PublicKey: make([]byte, 32), Address: "10.111.0.5/32"},
	}
	device := &wgtypes.Device{PublicKey: self, Peers: []wgtypes.Peer{
		{PublicKey: keys[3]},
		{PublicKey: keys[1], LastHandshakeTime: now.Add(-20 * time.Second)},
		{PublicKey: keys[0]},
	}}
	index := map[netip.Addr]int{}
	for i, peer := range peers {
		index[netip.MustParsePrefix(peer.GetAddress()).Addr()] = i
	}
	held := heldEchoes(device, peers, index, now, time.Time{})
	if want := map[netip.Addr]bool{netip.MustParseAddr("10.111.0.1"): true}; !maps.Equal(held, want) {
		t.Fatalf("held echoes %v, want %v", held, want)
	}
	// After this end's key change 10 s ago, the session from 20 s ago is gone.
	rotated := heldEchoes(device, peers, index, now, now.Add(-10*time.Second))
	if want := map[netip.Addr]bool{netip.MustParseAddr("10.111.0.1"): true, netip.MustParseAddr("10.111.0.2"): true}; !maps.Equal(rotated, want) {
		t.Fatalf("held echoes after a key change %v, want %v", rotated, want)
	}

	later := now.Add(600 * time.Millisecond)
	small := map[netip.Addr]int{}
	for ip := range index {
		small[ip] = 44
	}
	groups := splitEchoes(small, held, now, later)
	if len(groups) != 2 {
		t.Fatalf("%d groups, want one now and one after the hold", len(groups))
	}
	for _, group := range groups {
		_, first := group.sizes[netip.MustParseAddr("10.111.0.1")]
		switch {
		case first && (!group.at.Equal(later) || len(group.sizes) != 1):
			t.Fatalf("the held echo goes at %s with %v", group.at, group.sizes)
		case !first && (!group.at.Equal(now) || len(group.sizes) != 3):
			t.Fatalf("the echoes sent at once go at %s with %v", group.at, group.sizes)
		}
	}
	if got := splitEchoes(map[netip.Addr]int{netip.MustParseAddr("10.111.0.2"): 1440}, held, now, later); len(got) != 1 || !got[0].at.Equal(now) {
		t.Fatalf("a full-size echo over a session waited: %v", got)
	}
	if got := splitEchoes(nil, held, now, later); len(got) != 0 {
		t.Fatalf("no echoes gave %d groups", len(got))
	}
	groups[0].passed[netip.MustParseAddr("10.111.0.2")] = true
	groups[1].passed[netip.MustParseAddr("10.111.0.1")] = true
	if got, want := passedIn(groups), map[netip.Addr]bool{netip.MustParseAddr("10.111.0.1"): true, netip.MustParseAddr("10.111.0.2"): true}; !maps.Equal(got, want) {
		t.Fatalf("passed %v, want %v", got, want)
	}
}

func TestFirstEchoHoldOutlastsARoundTripAndVaries(t *testing.T) {
	seen := map[time.Duration]bool{}
	for range 1000 {
		hold := firstEchoDelay()
		if hold < echoTimeout/2 || hold >= echoTimeout {
			t.Fatalf("hold %s outside [%s, %s)", hold, echoTimeout/2, echoTimeout)
		}
		seen[hold] = true
	}
	if len(seen) < 100 {
		t.Fatalf("only %d different holds in 1000", len(seen))
	}
}

// sampleRecorder is a stream manager that records what each sample echoes.
type sampleRecorder struct {
	changed chan struct{}
	echoes  chan sampleEcho
}

func (r *sampleRecorder) Apply(context.Context, *agentv1.MeshDesired) error { return nil }

func (r *sampleRecorder) Report(context.Context) *agentv1.MeshReport { return &agentv1.MeshReport{} }

func (r *sampleRecorder) Changed() <-chan struct{} { return r.changed }

func (r *sampleRecorder) attachPathReports(*agentv1.MeshReport) {}

func (r *sampleRecorder) sampleReport(ctx context.Context, echo sampleEcho) *agentv1.MeshReport {
	select {
	case r.echoes <- echo:
	case <-ctx.Done():
	}
	return &agentv1.MeshReport{}
}

// recordStream runs a stream with the given sample intervals and returns
// its recorder, its policy channel and a func that checks the next sample.
func recordStream(t *testing.T, every, pathEvery time.Duration) (*sampleRecorder, chan<- *agentv1.MeshDesired, func(string, sampleEcho)) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	r := &sampleRecorder{changed: make(chan struct{}, 1), echoes: make(chan sampleEcho)}
	desired := make(chan *agentv1.MeshDesired, 1)
	done := make(chan error, 1)
	go func() {
		done <- runStream(ctx, r, slog.New(slog.DiscardHandler), desired, func(*agentv1.MeshReport) error { return nil }, every, pathEvery)
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	next := func(event string, want sampleEcho) {
		t.Helper()
		select {
		case got := <-r.echoes:
			if got != want {
				t.Fatalf("the sample %s echoes as %d, want %d", event, got, want)
			}
		case <-ctx.Done():
			t.Fatalf("no sample %s", event)
		}
	}
	return r, desired, next
}

func TestStreamHoldsFirstEchoesOnlyAfterInStepEvents(t *testing.T) {
	sized := &agentv1.MeshDesired{ListenPort: fleet.Port, Generation: 2, Peers: []*agentv1.MeshPeer{{
		ServerId: "b", Endpoint: "192.0.2.2:51820", RouteMtu: fleet.PathMTUIPv4,
	}}}
	const never = time.Hour
	t.Run("the 15 s ticks", func(t *testing.T) {
		_, _, next := recordStream(t, 20*time.Millisecond, never)
		next("when the stream starts", echoOwn)
		for range 3 {
			next("on the agent's own sample tick", echoOwn)
		}
	})
	t.Run("the 4 s ticks", func(t *testing.T) {
		_, desired, next := recordStream(t, never, 20*time.Millisecond)
		next("when the stream starts", echoOwn)
		// Path ticks sample only sized peers, so nothing samples before this.
		desired <- sized
		next("after a policy push", echoInStep)
		for range 3 {
			next("on the agent's own path tick", echoOwn)
		}
	})
	t.Run("a policy push and a change signal", func(t *testing.T) {
		r, desired, next := recordStream(t, never, never)
		next("when the stream starts", echoOwn)
		// Both ends get a policy at the same moment, so that sample may hold.
		desired <- &agentv1.MeshDesired{ListenPort: fleet.Port, Generation: 2}
		next("after a policy push", echoInStep)
		// A probe's result here and its receipt there signal both ends together.
		r.changed <- struct{}{}
		next("after a change signal", echoInStep)
	})
}

// failingDevice is a WireGuard client whose writes fail after it notes when
// they came.
type failingDevice struct{ wrote time.Time }

func (d *failingDevice) ConfigureDevice(string, wgtypes.Config) error {
	d.wrote = time.Now()
	return errors.New("the second netlink message failed")
}

func TestKeyChangeCountsEvenWhenTheWriteFails(t *testing.T) {
	private, err := wgtypes.GeneratePrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	device := &failingDevice{}
	keySet, err := configureDevice(device, "dwmesh0", wgtypes.Config{PrivateKey: &private})
	if err == nil || keySet.IsZero() {
		t.Fatalf("a failed write that asked for a new key: %s, %v", keySet, err)
	}
	// Taken as the key is asked for, not after addresses and routes.
	if keySet.After(device.wrote) {
		t.Fatalf("the key change at %s is after the write at %s", keySet, device.wrote)
	}
	if keySet, err := configureDevice(device, "dwmesh0", wgtypes.Config{Peers: []wgtypes.PeerConfig{{PublicKey: private.PublicKey()}}}); err == nil || !keySet.IsZero() {
		t.Fatalf("a write without a key: %s, %v", keySet, err)
	}
	device.wrote = time.Time{}
	if keySet, err := configureDevice(device, "dwmesh0", wgtypes.Config{}); err != nil || !keySet.IsZero() || !device.wrote.IsZero() {
		t.Fatalf("an empty write: %s, %v, wrote at %s", keySet, err, device.wrote)
	}

	// The agent keeps the time even when the rest of the configuration fails,
	// and a later configuration that keeps the key leaves it alone.
	asked := time.Now().Add(-time.Second)
	m := &Manager{configureWireGuard: func(*agentv1.MeshDesired, *agentv1.MeshDesired, *wgtypes.Key) (time.Time, error) {
		return asked, errors.New("the routes failed")
	}}
	if err := m.configureKernel(&agentv1.MeshDesired{}, nil); err == nil || !m.keySet.Equal(asked) {
		t.Fatalf("the agent's key change: %s, %v", m.keySet, err)
	}
	m.configureWireGuard = func(*agentv1.MeshDesired, *agentv1.MeshDesired, *wgtypes.Key) (time.Time, error) {
		return time.Time{}, nil
	}
	if err := m.configureKernel(&agentv1.MeshDesired{}, nil); err != nil || !m.keySet.Equal(asked) {
		t.Fatalf("a configuration with the same key moved the key change: %s, %v", m.keySet, err)
	}
	// An in-step sample holds against that time; other samples don't hold.
	if hold := m.firstEchoHold(echoInStep); hold == nil || !hold.Equal(asked) {
		t.Fatalf("an in-step sample holds against %v, want %s", hold, asked)
	}
	for _, echo := range []sampleEcho{noEcho, echoOwn} {
		if hold := m.firstEchoHold(echo); hold != nil {
			t.Fatalf("sample %d holds against %s", echo, hold)
		}
	}
}
