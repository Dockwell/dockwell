// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"archive/tar"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/agent/artifact"
	"github.com/dockwell/dockwell/internal/agent/hosttool"
	meshagent "github.com/dockwell/dockwell/internal/agent/mesh"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/mesh/meshtest"
	"github.com/dockwell/dockwell/internal/resource"
)

type fleetNamespace struct {
	Action, Dir, Socket, Result, Image, Ticket, Cgroup string
}

// TestFleetImageNamespaceHelper is started in each Docker node's network
// namespace by TestMeshIsolationAndNATOnRealDocker.
func TestFleetImageNamespaceHelper(t *testing.T) {
	raw := os.Getenv("DOCKWELL_FLEET_IMAGE_NAMESPACE")
	if raw == "" {
		t.Skip("requires the real WireGuard Docker fixture")
	}
	var cfg fleetNamespace
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.Cgroup, "cgroup.procs"), []byte("0"), 0o600); err != nil {
		t.Fatal(err)
	}
	cgroup, err := os.ReadFile("/proc/self/cgroup")
	t.Logf("fleet transfer %s /proc/%d/cgroup (%v): %s", cfg.Action, os.Getpid(), err, cgroup)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	d := docker.New(cfg.Socket)
	c := cleanupCalls(t, d)
	spoolDir := filepath.Join(c.cfg.Dir, "artifacts")
	spool, err := artifact.Open(spoolDir)
	if err != nil {
		t.Fatal(err)
	}
	m := &meshagent.Manager{Dir: cfg.Dir, Docker: d, Tools: &hosttool.Runner{}}
	// The sibling fixture already installed the kernel configuration. It does
	// not change while the helper restores the persisted peer policy.
	if err := m.Restore(ctx); err != nil {
		t.Fatal(err)
	}
	c.cfg.Mesh, c.cfg.artifacts = m, spool
	ref := resource.Ref{Kind: "service", Scope: "env_demo", Name: "web"}
	if cfg.Action == "serve" {
		ctx = resource.WithDeploy(ctx, resource.Deploy{Change: id.New(id.Change)})
		result, err := c.prepareFleetImage(ctx, ref, &spec.Service{
			Runs: &spec.Service_App{App: &spec.Container{Image: cfg.Image}},
		}, &agentv1.FleetImagePrepare{Peers: map[string]string{"b": cfg.Ticket}})
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("fleet transfer builder listening on TCP port %d for digest %s", result.GetPort(), result.GetDigest())
		defer func() { _ = c.fleetPublications.close(context.WithoutCancel(ctx), result.GetPublication()) }()
		restoreLayer := corruptFleetLayer(t, filepath.Join(spoolDir, result.GetPublication(), "bytes"))
		data, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfg.Result, data, 0o600); err != nil {
			t.Fatal(err)
		}
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				t.Fatal("the destination did not finish the image transfer")
			case <-ticker.C:
				if restoreLayer != nil {
					if _, err := os.Stat(cfg.Result + ".restore"); err == nil {
						restoreLayer()
						restoreLayer = nil
						if err := os.WriteFile(cfg.Result+".restored", nil, 0o600); err != nil {
							t.Fatal(err)
						}
					}
				}
				if _, err := os.Stat(cfg.Result + ".done"); err == nil {
					return
				}
			}
		}
	}
	data, err := os.ReadFile(cfg.Result)
	if err != nil {
		t.Fatal(err)
	}
	var result agentv1.FleetImageResult
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatal(err)
	}
	if cfg.Action == "probe" {
		probeFleetTickets(ctx, t, m, &result, cfg.Ticket)
		return
	}
	err = c.receiveFleetImage(ctx, ref, &agentv1.FleetImageCall{
		Image: cfg.Image, SourceServer: "a", Port: result.GetPort(), Ticket: cfg.Ticket, Digest: result.GetDigest(),
	})
	if cfg.Action == "pull-corrupt" {
		if err == nil {
			t.Fatal("Docker accepted the corrupted layer")
		}
		message := strings.ToLower(err.Error())
		if !strings.Contains(message, "checksum") && !strings.Contains(message, "digest") && !strings.Contains(message, "verification failed") {
			t.Fatalf("Docker did not report an integrity failure: %v", err)
		}
		if _, err := d.InspectImage(ctx, cfg.Image); !docker.IsNotFound(err) {
			t.Fatalf("the destination has a tag after a corrupted transfer: %v", err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	image, err := d.InspectImage(ctx, cfg.Image)
	if err != nil || !docker.IsImageID(image.ID) {
		t.Fatalf("the destination cannot inspect the verified image: %v", err)
	}
	if slices.ContainsFunc(image.RepoDigests, func(ref string) bool { return strings.HasPrefix(ref, "127.0.0.1:") }) {
		t.Fatalf("Docker kept the temporary loopback reference: %v", image.RepoDigests)
	}
	fmt.Println(image.ID)
}

func probeFleetTickets(ctx context.Context, t *testing.T, m *meshagent.Manager, result *agentv1.FleetImageResult, ticket string) {
	t.Helper()
	release, err := m.OpenBuildPaths(ctx, []string{"a"}, true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := release(); err != nil {
			t.Error(err)
		}
	}()
	defer func() {
		if t.Failed() {
			meshtest.LogFleetTransferState(t, "destination with pull path installed", "")
		}
	}()
	_, builder, _, ok := m.BuildAddresses("a")
	if !ok || result.GetPort() > 65535 {
		t.Fatal("no builder mesh address")
	}
	addr := netip.AddrPortFrom(builder, uint16(result.GetPort()))
	url := fmt.Sprintf("http://%s/v2/dockwell/build/manifests/%s", addr, result.GetDigest())
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	for _, tc := range []struct {
		ticket string
		status int
	}{
		{ticket, http.StatusOK},
		{"", http.StatusNotFound},
		{strings.Repeat("b", 64), http.StatusNotFound},
	} {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		if tc.ticket != "" {
			req.Header.Set("Authorization", "Bearer "+tc.ticket)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != tc.status {
			t.Fatalf("ticket probe returned HTTP %d, want %d", resp.StatusCode, tc.status)
		}
	}
}

// corruptFleetLayer changes a byte of the fixture's large layer after the
// production publisher hashed it. Docker still receives its original digest.
func corruptFleetLayer(t *testing.T, path string) func() {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	tr := tar.NewReader(f)
	for {
		h, err := tr.Next()
		if err != nil {
			t.Fatalf("find the fixture layer: %v", err)
		}
		if h.Size < 32<<20 {
			continue
		}
		pos, err := f.Seek(0, io.SeekCurrent)
		if err != nil {
			t.Fatal(err)
		}
		pos += h.Size / 2
		var original [1]byte
		if _, err := f.ReadAt(original[:], pos); err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteAt([]byte{original[0] ^ 1}, pos); err != nil {
			t.Fatal(err)
		}
		return func() {
			if _, err := f.WriteAt(original[:], pos); err != nil {
				t.Fatal(err)
			}
		}
	}
}
