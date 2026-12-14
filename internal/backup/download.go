// SPDX-License-Identifier: AGPL-3.0-only

package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/agent/files"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/resourcepb"
)

// Download sends a completed local backup, addressing it by its manifest. A
// missing copy is distinguished from a read failure so the control plane can
// give the person the right next action before sending any bytes.
// send consumes the request and its data before returning.
func (c Calls) Download(ctx context.Context, in *agentv1.DownloadBackupFile, send func(*agentv1.SendFileRequest) error) (*agentv1.DownloadFileResult, error) {
	ref, id := resourcepb.FromRef(in.GetVolume()), in.GetId()
	missing := func() (*agentv1.DownloadFileResult, error) {
		return &agentv1.DownloadFileResult{Refusal: &agentv1.FileRefusal{Kind: agentv1.FileRefusal_KIND_NOT_FOUND}}, nil
	}
	for _, part := range []string{ref.Scope, ref.Name, id} {
		if !filepath.IsLocal(part) || filepath.Base(part) != part || part == "." {
			return nil, errors.New("the backup reference is invalid")
		}
	}
	dir, err := os.OpenRoot(c.Runner.dir(ref))
	if errors.Is(err, os.ErrNotExist) {
		return missing()
	}
	if err != nil {
		return nil, fmt.Errorf("can't open the local backup directory: %w", err)
	}
	defer dir.Close()
	manifest, err := readManifest(filepath.Join(dir.Name(), id+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return missing()
	}
	if err != nil {
		return nil, err
	}
	if manifest.ID != id || manifest.SHA256 != in.GetSha256() || !slices.Contains(formats, manifest.Format) {
		return nil, errors.New("the local copy doesn't match the backup record")
	}
	file, err := dir.Open(id + "." + manifest.Format)
	if errors.Is(err, os.ErrNotExist) {
		return missing()
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	size := info.Size()
	if !info.Mode().IsRegular() || size < 0 || size != manifest.Size {
		return nil, errors.New("the local copy's size doesn't match the backup record")
	}
	if err := send(&agentv1.SendFileRequest{Name: manifest.Format, SizeBytes: uint64(size)}); err != nil {
		return nil, err
	}
	buf := make([]byte, files.FrameBytes)
	part := new(agentv1.SendFileRequest)
	left := size
	for left > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n, err := io.ReadFull(file, buf[:min(int64(len(buf)), left)])
		if err != nil {
			return nil, fmt.Errorf("the backup ended before its recorded size: %w", err)
		}
		part.Data = buf[:n]
		if err := send(part); err != nil {
			return nil, err
		}
		left -= int64(n)
	}
	return &agentv1.DownloadFileResult{SentBytes: uint64(size)}, nil
}

// ArchiveFormat is the extension of a backup's contents. Sealed copies wrap
// these same bytes, without changing the format inside.
func ArchiveFormat(method, database string) string {
	if method == resource.BackupDump {
		if kind := kindNamed(database); kind != nil {
			return kind.dumpFormat()
		}
		return formatDump
	}
	return formatArchive
}
