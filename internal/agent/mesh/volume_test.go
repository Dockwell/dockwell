// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/backup"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	fleet "github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/volumetool"
)

// The wire port is inside Linux's ephemeral range. Give each fixture its own
// loopback peers so it can run alongside tests opening sockets on 127.0.0.1.
func volumeTestPeers() (source, target netip.Addr) {
	addr := [4]byte{127, byte(1 + rand.IntN(254)), byte(rand.IntN(256)), byte(rand.IntN(256))}
	source = netip.AddrFrom4(addr)
	addr[3] ^= 1
	return source, netip.AddrFrom4(addr)
}

// A peer that reconnects while its copy still runs hears the volume is busy, and
// once the copy's connection drops, a retry resumes at once. The publication
// runs on fleethttp's server, not net/http's (#996).
func TestVolumeServerAnswersBusyThenResumesAfterADrop(t *testing.T) {
	source, target := volumeTestPeers()
	file, err := os.CreateTemp(t.TempDir(), "source")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	// Larger than loopback's buffers, so a copy the peer stops reading stays busy.
	const size = 64 << 20
	if err := file.Truncate(size); err != nil {
		t.Fatal(err)
	}
	ticket := sha256.Sum256([]byte("allowed"))
	closePublication, err := serveVolume(source, target, ticket[:], file, size, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closePublication()
	request := func(ranged string) (net.Conn, *http.Response) {
		t.Helper()
		d := net.Dialer{LocalAddr: net.TCPAddrFromAddrPort(netip.AddrPortFrom(target, 0)), Timeout: time.Second}
		conn, err := d.DialContext(t.Context(), "tcp4", netip.AddrPortFrom(source, fleet.VolumePort).String())
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		fmt.Fprintf(conn, "GET /volume HTTP/1.1\r\nHost: volume\r\nAuthorization: %s\r\n%s\r\n",
			base64.RawURLEncoding.EncodeToString(ticket[:]), ranged)
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatal(err)
		}
		return conn, resp
	}
	copying, resp := request("")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("the copy got %s, want 200", resp.Status)
	}
	if _, err := io.ReadFull(resp.Body, make([]byte, 64<<10)); err != nil {
		t.Fatal(err)
	}
	busy, busyResp := request("")
	_ = busyResp.Body.Close()
	if busyResp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("a second request during the copy got %s, want 429", busyResp.Status)
	}
	busy.Close()
	copying.Close()
	deadline := time.Now().Add(time.Second)
	for {
		retry, resp := request("Range: bytes=65536-\r\n")
		_ = resp.Body.Close()
		retry.Close()
		if resp.StatusCode == http.StatusPartialContent {
			if got, want := resp.Header.Get("Content-Range"), fmt.Sprintf("bytes 65536-%d/%d", size-1, size); got != want {
				t.Fatalf("the retry resumed at %q, want %q", got, want)
			}
			return
		}
		if resp.StatusCode != http.StatusTooManyRequests || time.Now().After(deadline) {
			t.Fatalf("a retry after the copy dropped got %s, want 206 within a second", resp.Status)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestReceiveVolumeResumesAndChecksPeerTicketAndChecksum(t *testing.T) {
	source, target := volumeTestPeers()
	file, err := os.CreateTemp(t.TempDir(), "source")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	partial, err := os.CreateTemp(t.TempDir(), "target")
	if err != nil {
		t.Fatal(err)
	}
	defer partial.Close()
	body := bytes.Repeat([]byte("a piece of the archive\n"), 1024)
	checksum := sha256.Sum256(body)
	ticket := sha256.Sum256([]byte("allowed"))
	wrong := sha256.Sum256([]byte("refused"))
	if _, err := file.Write(body); err != nil {
		t.Fatal(err)
	}
	if _, err := partial.Write(body[:31]); err != nil {
		t.Fatal(err)
	}
	var sent atomic.Int64
	closePublication, err := serveVolume(source, target, ticket[:], file, int64(len(body)), &sent)
	if err != nil {
		t.Fatal(err)
	}
	defer closePublication()
	if err := ReceiveVolume(t.Context(), target, source, wrong[:], partial, int64(len(body)), checksum[:]); err == nil {
		t.Fatal("a wrong ticket reached the archive")
	}
	if err := ReceiveVolume(t.Context(), source, source, ticket[:], partial, int64(len(body)), checksum[:]); err == nil {
		t.Fatal("a different peer used the ticket")
	}
	if size, err := partial.Stat(); err != nil || size.Size() != 31 {
		t.Fatalf("a refused transfer changed the saved offset: %v, %v", size, err)
	}
	if err := ReceiveVolume(t.Context(), target, source, ticket[:], partial, int64(len(body)), checksum[:]); err != nil {
		t.Fatal(err)
	}
	if got, want := sent.Load(), int64(len(body)-31); got != want {
		t.Fatalf("served %d bytes, want the %d missing bytes", got, want)
	}
	got, err := os.ReadFile(partial.Name())
	if err != nil || !bytes.Equal(got, body) {
		t.Fatal("the resumed archive differs")
	}
	if err := partial.Truncate(31); err != nil {
		t.Fatal(err)
	}
	if _, err := partial.WriteAt([]byte{body[0] ^ 1}, 0); err != nil {
		t.Fatal(err)
	}
	if err := ReceiveVolume(t.Context(), target, source, ticket[:], partial, int64(len(body)), checksum[:]); err == nil {
		t.Fatal("the saved prefix bypassed checksum verification")
	}
	if size, err := partial.Stat(); err != nil || size.Size() != 0 {
		t.Fatalf("a corrupt archive was kept: %v, %v", size, err)
	}
}

func TestFleetImportReturnsTheSameReceiptAfterTheCallerLeaves(t *testing.T) {
	ctx := t.Context()
	engine := dockertest.New(t)
	engine.Mountpoints = true
	client := engine.Client()
	const environment, key = "env_move", "data"
	project := docker.Project(environment)
	volume := docker.ScopedName(project, key)
	if _, err := client.CreateVolume(ctx, &docker.VolumeCreate{Name: volume, Labels: map[string]string{
		docker.LabelProject: project, docker.LabelVolume: key,
	}}); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	helper := filepath.Join(root, "dockwell")
	if err := os.WriteFile(helper, []byte("#!agent\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	source := t.TempDir()
	const data = "writes from the source"
	if err := os.WriteFile(filepath.Join(source, "orders"), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	if _, err := volumetool.Pack(&archive, source, nil); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(archive.Bytes())
	transfer := hex.EncodeToString(digest[:])
	stage := filepath.Join(root, transfer+"-"+transfer+".partial")
	if err := os.WriteFile(stage, archive.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	m := &FleetVolumes{
		Dir: root, Backup: &backup.Runner{Client: client, Binary: helper},
		Mesh: &Manager{running: true, desired: &agentv1.MeshDesired{
			Address: "127.0.0.2/32", Peers: []*agentv1.MeshPeer{{ServerId: "source", Address: "127.0.0.1/32"}},
		}},
	}
	ask := &agentv1.FleetVolumeCall{
		Operation: agentv1.FleetVolumeCall_OPERATION_IMPORT, Environment: environment, Volume: key,
		TransferId: transfer, Ticket: digest[:], PeerServer: "source", Checksum: digest[:], ArchiveBytes: int64(archive.Len()), FinalCopy: true,
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := m.Call(cleanup, &agentv1.FleetVolumeCall{Operation: agentv1.FleetVolumeCall_OPERATION_CLOSE, TransferId: transfer}); err != nil {
			t.Error(err)
		}
	})
	stream, cancel := context.WithCancel(ctx)
	first, err := m.Call(stream, ask)
	cancel()
	if err != nil || !first.GetPreparing() {
		t.Fatalf("the import did not start asynchronously: %v, %v", first, err)
	}
	// The one job holds the open archive. Any import started by a later poll would fail.
	if err := os.Remove(stage); err != nil {
		t.Fatal(err)
	}
	for until := time.Now().Add(10 * time.Second); ; {
		result, err := m.Call(ctx, ask)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Equal(result.GetChecksum(), digest[:]) {
			break
		}
		if !result.GetPreparing() || time.Now().After(until) {
			t.Fatalf("import did not return a completion receipt: %v", result)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if out, err := os.ReadFile(filepath.Join(engine.VolumeDir(volume), "orders")); err != nil || string(out) != data {
		t.Fatalf("imported data = %q, %v", out, err)
	}
	if got := len(engine.Helpers()); got != 1 {
		t.Fatalf("import ran %d helpers", got)
	}
}

func TestFleetReceiveUsesSavedOffsetsAcrossCalls(t *testing.T) {
	source, target := volumeTestPeers()
	listen, err := net.ListenTCP("tcp4", net.TCPAddrFromAddrPort(netip.AddrPortFrom(source, fleet.VolumePort)))
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("0123456789abcdefghijklmn")
	ranges := make(chan string, 10)
	httpd := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked := r.Header.Get("Range")
		ranges <- asked
		if asked == "bytes=0-9" {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-9/%d", len(body)))
			w.Header().Set("Content-Length", "10")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(body[:4])
			if err := http.NewResponseController(w).Flush(); err != nil {
				t.Error(err)
				return
			}
			<-r.Context().Done()
			return
		}
		http.ServeContent(w, r, "archive", time.Time{}, bytes.NewReader(body))
	})}
	go func() {
		if err := httpd.Serve(listen); err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Error(err)
		}
	}()
	t.Cleanup(func() { _ = httpd.Close() })
	file, err := os.CreateTemp(t.TempDir(), "partial")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	digest := sha256.Sum256(body)
	call := &agentv1.FleetVolumeCall{
		ArchiveBytes: int64(len(body)), Checksum: digest[:], Ticket: digest[:],
	}
	receive := func(ctx context.Context) (*agentv1.FleetVolumeResult, error) {
		info, err := file.Stat()
		if err != nil {
			return nil, err
		}
		return receiveFleetChunk(ctx, source, call, file, info.Size(), 10, volumeDialer(target, source, func() bool { return true }))
	}
	ctx, cancel := context.WithTimeout(t.Context(), 750*time.Millisecond)
	first, err := receive(ctx)
	cancel()
	if err != nil || first.GetOffset() != 4 || len(first.GetChecksum()) != 0 {
		t.Fatalf("interrupted range: %v, %v", first, err)
	}
	for _, offset := range []int64{14, int64(len(body))} {
		part, err := receive(t.Context())
		if err != nil || part.GetOffset() != offset {
			t.Fatalf("wanted offset %d: %v, %v", offset, part, err)
		}
		if bytes.Equal(part.GetChecksum(), digest[:]) != (offset == int64(len(body))) {
			t.Fatalf("checksum state at offset %d: %x", offset, part.GetChecksum())
		}
	}
	var actual []string
	for len(ranges) != 0 {
		actual = append(actual, <-ranges)
	}
	if want := []string{"bytes=0-9", "bytes=4-13", "bytes=14-23"}; !slices.Equal(actual, want) {
		t.Fatalf("range requests = %v, want %v", actual, want)
	}
}

func TestVolumeDialerRequiresTheApprovedLiteralEndpoint(t *testing.T) {
	source, target := volumeTestPeers()
	endpoint := netip.AddrPortFrom(source, fleet.VolumePort)
	listener, err := net.ListenTCP("tcp4", net.TCPAddrFromAddrPort(endpoint))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	path := volumePath{server: "source", local: target, peer: source}
	m := &Manager{running: true, volumePull: path, desired: &agentv1.MeshDesired{
		Address: target.String() + "/32", Peers: []*agentv1.MeshPeer{{ServerId: "source", Address: source.String() + "/32"}},
	}}
	dial := m.volumeDialer(path)
	reject := func(network, address string) {
		t.Helper()
		c, err := dial(t.Context(), network, address)
		if err == nil {
			c.Close()
			t.Fatalf("connected to %s on %s", address, network)
		}
		if !strings.Contains(err.Error(), "doesn't match the reviewed private path") {
			t.Fatalf("attempted a dial to %s on %s: %v", address, network, err)
		}
	}
	reject("udp", endpoint.String())
	reject("tcp", fmt.Sprintf("localhost:%d", fleet.VolumePort))
	reject("tcp", netip.AddrPortFrom(target, fleet.VolumePort).String())
	reject("tcp", netip.AddrPortFrom(source, fleet.VolumePort-1).String())
	c, err := dial(t.Context(), "tcp", endpoint.String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if got := c.LocalAddr().(*net.TCPAddr).AddrPort().Addr(); got != target {
		t.Fatalf("dial bound %s, want %s", got, target)
	}
	m.desired.Peers = nil
	reject("tcp", endpoint.String())
}
