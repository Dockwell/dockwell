// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/agent/artifact"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/registry"
	"github.com/dockwell/dockwell/internal/resource"
)

type fleetLoopback struct {
	address string
	peers   map[string]string
}

const fleetTestTicket = "1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef"

func (fleetLoopback) Restore(context.Context) error                     { return nil }
func (fleetLoopback) Apply(context.Context, *agentv1.MeshDesired) error { return nil }
func (fleetLoopback) Report(context.Context) *agentv1.MeshReport        { return nil }
func (fleetLoopback) Forget(context.Context) error                      { return nil }
func (m fleetLoopback) BuildAddresses(id string) (netip.Addr, netip.Addr, bool, bool) {
	remote, err := netip.ParseAddr(m.peers[id])
	return netip.MustParseAddr(m.address), remote, true, err == nil
}

func fleetDigest(contents []byte) string {
	sum := sha256.Sum256(contents)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func fleetDistribution(t *testing.T, config, layer []byte) *artifact.Distribution {
	t.Helper()
	type descriptor struct {
		Digest    string
		Size      int
		MediaType string
	}
	manifest, err := json.Marshal(struct {
		SchemaVersion int
		MediaType     string
		Config        descriptor
		Layers        []descriptor
	}{2, registry.OCIManifest, descriptor{fleetDigest(config), len(config), "application/vnd.oci.image.config.v1+json"}, []descriptor{{fleetDigest(layer), len(layer), "application/vnd.oci.image.layer.v1.tar"}}})
	if err != nil {
		t.Fatal(err)
	}
	d := &artifact.Distribution{Manifest: manifest, Digest: fleetDigest(manifest)}
	for _, b := range [][]byte{config, layer} {
		d.Blobs = append(d.Blobs, artifact.Blob{Digest: fleetDigest(b), Size: int64(len(b)), Reader: io.NewSectionReader(bytes.NewReader(b), 0, int64(len(b)))})
	}
	return d
}

func TestFleetImageChecksDigestAndRestartsInterruptedPull(t *testing.T) {
	const repo = "dockwell.invalid/svc_web:fixture"
	ref := resource.Ref{Kind: "service", Scope: "env_demo", Name: "web"}
	config := []byte(`{"architecture":"amd64","os":"linux","config":{}}`)
	layer := []byte("fixture layer")
	d := fleetDistribution(t, config, layer)
	for _, mode := range []string{"interrupted", "corrupt", "tag conflict"} {
		t.Run(mode, func(t *testing.T) {
			fake := dockertest.New(t)
			var existingID string
			if mode == "tag conflict" {
				fake.AddLocalImage(repo, dockertest.Image{})
				existing, err := fake.Client().InspectImage(t.Context(), repo)
				if err != nil {
					t.Fatal(err)
				}
				existingID = existing.ID
			}
			c := cleanupCalls(t, fake.Client())
			c.cfg.Mesh = fleetLoopback{address: "127.0.0.2", peers: map[string]string{"builder": "127.0.0.1"}}
			source := &calls{cfg: Config{Mesh: fleetLoopback{address: "127.0.0.1", peers: map[string]string{"web": "127.0.0.2"}}}}
			var reads atomic.Int32
			serve := distributionHandler(d)
			handler := source.fleetTicketHandler(map[string]string{"web": fleetTestTicket}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, fleetDigest(layer)) {
					n := reads.Add(1)
					if mode == "corrupt" {
						_, _ = io.WriteString(w, "corrupted")
						return
					}
					if n == 1 && mode == "interrupted" {
						w.Header().Set("Content-Length", "13")
						w.WriteHeader(http.StatusOK)
						_, _ = io.WriteString(w, "partial")
						return
					}
				}
				serve(w, r)
			}))
			srv, addr, err := listenFleetImage(t.Context(), "127.0.0.1", 0, nil, handler)
			if err != nil {
				t.Fatal(err)
			}
			defer srv.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			err = c.receiveFleetImage(ctx, ref, &agentv1.FleetImageCall{
				Image: repo, SourceServer: "builder", Port: uint32(addr.Port()), Ticket: fleetTestTicket, Digest: d.Digest,
			})
			img, inspect := fake.Client().InspectImage(ctx, repo)
			switch mode {
			case "interrupted":
				if err != nil || inspect != nil || img.ID != fleetDigest(config) || reads.Load() != 2 {
					t.Fatalf("restart got image %v, pull error %v, inspect error %v, layer reads %d", img, err, inspect, reads.Load())
				}
			case "corrupt":
				if err == nil || !docker.IsNotFound(inspect) || reads.Load() != 2 {
					t.Fatalf("corruption got pull error %v, inspect error %v, layer reads %d", err, inspect, reads.Load())
				}
			case "tag conflict":
				if !errors.Is(err, errFleetTag) || inspect != nil || img.ID != existingID {
					t.Fatalf("immutable tag changed: %+v, want %s, pull error %v, inspect error %v", img, existingID, err, inspect)
				}
			}
		})
	}
}

func TestFleetTicketRequiresTheIssuedPeer(t *testing.T) {
	source := &calls{cfg: Config{Mesh: fleetLoopback{address: "127.0.0.1", peers: map[string]string{"web": "127.0.0.2", "other": "127.0.0.3"}}}}
	other := strings.Repeat("a", 64)
	handler := source.fleetTicketHandler(map[string]string{"web": fleetTestTicket, "other": other}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	server, address, err := listenFleetImage(t.Context(), "127.0.0.1", 0, nil, handler)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	for _, tc := range []struct {
		name, address, auth string
		want                int
	}{
		{"missing", "127.0.0.2", "", http.StatusNotFound},
		{"borrowed", "127.0.0.3", "Bearer " + fleetTestTicket, http.StatusNotFound},
		{"unknown", "127.0.0.2", "Bearer " + strings.Repeat("b", 64), http.StatusNotFound},
		{"wrong scheme", "127.0.0.2", fleetTestTicket, http.StatusNotFound},
		{"issued", "127.0.0.2", "Bearer " + fleetTestTicket, http.StatusOK},
		{"other issued", "127.0.0.3", "Bearer " + other, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dialer := &net.Dialer{LocalAddr: net.TCPAddrFromAddrPort(netip.AddrPortFrom(netip.MustParseAddr(tc.address), 0))}
			transport := &http.Transport{DialContext: dialer.DialContext}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+address.String()+"/v2/", http.NoBody)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", tc.auth)
			reply, err := transport.RoundTrip(req)
			if err != nil {
				t.Fatal(err)
			}
			defer reply.Body.Close()
			if reply.StatusCode != tc.want {
				t.Fatalf("status = %d, want %d", reply.StatusCode, tc.want)
			}
		})
	}
}

func TestFleetReceivedImagesKeepPreviousAndDropLoopbackRefs(t *testing.T) {
	engine := dockertest.New(t)
	c := cleanupCalls(t, engine.Client())
	c.cfg.Mesh = fleetLoopback{address: "127.0.0.2", peers: map[string]string{"builder": "127.0.0.1"}}
	source := &calls{cfg: Config{Mesh: fleetLoopback{address: "127.0.0.1", peers: map[string]string{"web": "127.0.0.2"}}}}
	const repo = "dockwell.invalid/svc_web"
	var received []string
	for i := range 6 {
		config := []byte(`{"architecture":"amd64","os":"linux","config":{},"fixture":` + strconv.Itoa(i) + `}`)
		d := fleetDistribution(t, config, []byte("layer"))
		tag := repo + ":" + strconv.Itoa(i)
		server, address, err := listenFleetImage(t.Context(), "127.0.0.1", 0, nil, source.fleetTicketHandler(map[string]string{"web": fleetTestTicket}, distributionHandler(d)))
		if err != nil {
			t.Fatal(err)
		}
		err = c.receiveFleetImage(t.Context(), resource.Ref{}, &agentv1.FleetImageCall{
			Image: tag, SourceServer: "builder", Ticket: fleetTestTicket, Port: uint32(address.Port()), Digest: d.Digest,
		})
		server.Close()
		if err != nil {
			t.Fatal(err)
		}
		img, err := engine.Client().InspectImage(t.Context(), tag)
		if err != nil || len(img.RepoDigests) != 0 || img.ID != fleetDigest(config) {
			t.Fatalf("received image = %+v, %v", img, err)
		}
		received = append(received, tag)
		if i == 0 {
			id, err := engine.Client().CreateContainer(t.Context(), "old-rollback", &docker.CreateRequest{Image: tag})
			if err != nil {
				t.Fatal(err)
			}
			if err := engine.Client().StartContainer(t.Context(), id); err != nil {
				t.Fatal(err)
			}
		}
	}
	tags, err := engine.Client().ImageTags(t.Context(), repo)
	slices.Sort(tags)
	want := []string{received[0], received[2], received[3], received[4], received[5]}
	if err != nil || !slices.Equal(tags, want) {
		t.Fatalf("retained %v, want %v (%v)", tags, want, err)
	}
}

func TestMeshProxyRejectsForeignManifests(t *testing.T) {
	d := fleetDistribution(t, []byte("{}"), []byte("layer"))
	for _, tc := range []struct {
		name, raw string
	}{
		{"layer URL", strings.Replace(string(d.Manifest), `"Layers":[{`, `"Layers":[{"urls":["https://example.com/layer"],`, 1)},
		{"config URL", strings.Replace(string(d.Manifest), `"Config":{`, `"Config":{"urls":["https://example.com/config"],`, 1)},
		{"foreign media type", strings.Replace(string(d.Manifest), "layer.v1.tar", "layer.nondistributable.v1.tar", 1)},
		{"manifest list", strings.TrimSuffix(string(d.Manifest), "}") + `,"manifests":[]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, tc.raw)
			}))
			defer upstream.Close()
			digest := fleetDigest([]byte(tc.raw))
			handler := meshProxy(upstream.Client().Transport, strings.TrimPrefix(upstream.URL, "http://"), fleetTestTicket, digest, "password", &atomic.Bool{})
			req := httptest.NewRequest(http.MethodGet, imageRepository+"/manifests/"+digest, http.NoBody)
			req.SetBasicAuth("dockwell", "password")
			reply := httptest.NewRecorder()
			handler.ServeHTTP(reply, req)
			if reply.Code != http.StatusBadGateway || !strings.Contains(reply.Body.String(), "manifest could not be verified") {
				t.Fatalf("foreign manifest got %d: %s", reply.Code, reply.Body.String())
			}
		})
	}
}

func TestFleetListenerRejectsUnticketedAddressesBeforeTakingSlots(t *testing.T) {
	const builder, replica, other = "127.0.0.1", "127.0.0.2", "127.0.0.3"
	source := &calls{cfg: Config{Mesh: fleetLoopback{address: builder, peers: map[string]string{"web": replica, "other": other}}}}
	tickets := map[string]string{"web": fleetTestTicket}
	admit := func(addr netip.Addr) bool { return source.fleetAddressAllowed(tickets, addr) }
	handler := source.fleetTicketHandler(tickets, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	server, address, err := listenFleetImage(t.Context(), builder, 0, admit, handler)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	dialer := &net.Dialer{LocalAddr: net.TCPAddrFromAddrPort(netip.AddrPortFrom(netip.MustParseAddr(other), 0))}
	for range maxFleetImageConnections {
		conn, err := dialer.DialContext(t.Context(), "tcp4", address.String())
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(time.Second))
		var buf [1]byte
		_, err = conn.Read(buf[:])
		_ = conn.Close()
		if !errors.Is(err, io.EOF) {
			t.Fatalf("an unticketed address held a connection: %v", err)
		}
	}
	dialer.LocalAddr = net.TCPAddrFromAddrPort(netip.AddrPortFrom(netip.MustParseAddr(replica), 0))
	transport := &http.Transport{DialContext: dialer.DialContext}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+address.String()+"/v2/", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+fleetTestTicket)
	response, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("the ticketed replica got HTTP %d", response.StatusCode)
	}
}

func TestFleetPullExplainsExpiredPublication(t *testing.T) {
	const builder, replica = "127.0.0.1", "127.0.0.2"
	engine := dockertest.New(t)
	c := cleanupCalls(t, engine.Client())
	c.cfg.Mesh = fleetLoopback{address: replica, peers: map[string]string{"builder": builder}}
	server, address, err := listenFleetImage(t.Context(), builder, 0, nil, http.NotFoundHandler())
	if err != nil {
		t.Fatal(err)
	}
	server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err = c.receiveFleetImage(ctx, resource.Ref{}, &agentv1.FleetImageCall{
		Image: "dockwell.invalid/svc_web:fixture", SourceServer: "builder", Port: uint32(address.Port()), Ticket: fleetTestTicket, Digest: fleetDigest([]byte("manifest")),
	})
	if !errors.Is(err, errFleetPublicationGone) {
		t.Fatalf("expired publication: %v", err)
	}
}
