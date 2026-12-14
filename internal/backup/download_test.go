// SPDX-License-Identifier: AGPL-3.0-only

package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/agent/files"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/resourcepb"
)

func TestDownloadStreamsABackupAndStopsOnCancellation(t *testing.T) {
	const size = 64 << 20
	r := &Runner{Root: t.TempDir()}
	ref := resource.Ref{Kind: "volume", Scope: "env_download", Name: "data"}
	ask := &agentv1.DownloadBackupFile{Volume: resourcepb.Ref(ref), Id: "bkp_download", Sha256: "recorded"}
	dir := r.dir(ref)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeManifest(filepath.Join(dir, ask.Id+".json"), &Manifest{
		ID: ask.Id, Size: size, SHA256: ask.Sha256, Format: formatArchive,
	}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, ask.Id+"."+formatArchive)
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	calls := Calls{Runner: r}
	t.Run("large file", func(t *testing.T) {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		var received int
		var dataPart *agentv1.SendFileRequest
		out, err := calls.Download(t.Context(), ask, func(part *agentv1.SendFileRequest) error {
			if received == 0 && part.GetName() != "" && part.GetSizeBytes() != size {
				t.Fatalf("unexpected header: %v", part)
			}
			if len(part.GetData()) > files.FrameBytes {
				t.Fatalf("frame is %d bytes", len(part.GetData()))
			}
			if len(part.GetData()) != 0 {
				if dataPart != nil && part != dataPart {
					t.Fatal("data frame request was allocated again")
				}
				dataPart = part
			}
			received += len(part.GetData())
			return nil
		})
		runtime.ReadMemStats(&after)
		if err != nil || received != size || out.GetSentBytes() != size {
			t.Fatalf("download sent %d bytes, returned %v: %v", received, out, err)
		}
		if allocated := after.TotalAlloc - before.TotalAlloc; allocated >= 16<<20 {
			t.Fatalf("allocated %d bytes while streaming a %d-byte backup", allocated, size)
		}
	})
	t.Run("canceled after the first frame", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		received := 0
		_, err := calls.Download(ctx, ask, func(part *agentv1.SendFileRequest) error {
			if len(part.GetData()) != 0 {
				received += len(part.GetData())
				cancel()
			}
			return nil
		})
		if !errors.Is(err, context.Canceled) || received != files.FrameBytes {
			t.Fatalf("canceled download sent %d bytes: %v", received, err)
		}
	})
	t.Run("copy went away", func(t *testing.T) {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		out, err := calls.Download(t.Context(), ask, func(*agentv1.SendFileRequest) error {
			t.Fatal("missing copy sent a frame")
			return nil
		})
		if err != nil || out.GetRefusal().GetKind() != agentv1.FileRefusal_KIND_NOT_FOUND {
			t.Fatalf("missing copy: %v, %v", out, err)
		}
	})
}
