// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/agent/pageout"
	"github.com/dockwell/dockwell/internal/backup"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/netguard"
)

const maxFleetArchive = 16 << 30

func validVolumeTransferID(s string) bool {
	if len(s) != sha256.Size*2 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// FleetVolumes stages and moves volume archives on a mesh member.
type FleetVolumes struct {
	Mesh   *Manager
	Backup *backup.Runner
	Dir    string

	mu      sync.Mutex
	active  *fleetPublication
	imports map[string]*fleetImport
}

type fleetImport struct {
	path, volume string
	ticket       []byte
	done         chan struct{}
	cancel       context.CancelFunc
	expires      *time.Timer
	err          error // written before done closes
}

type fleetPublication struct {
	id, peer string
	ticket   []byte
	result   *agentv1.FleetVolumeResult
	err      error
	cancel   context.CancelFunc
	sent     atomic.Int64
	close    func()
	timer    *time.Timer
}

// Call limits the source to one publication and the target to one disk copy at
// a time. A retry with the same receipt can append to the saved partial file.
func (m *FleetVolumes) Call(ctx context.Context, ask *agentv1.FleetVolumeCall) (*agentv1.FleetVolumeResult, error) {
	if ask.GetOperation() == agentv1.FleetVolumeCall_OPERATION_CLOSE {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.close(ask.GetTransferId())
		if job := m.imports[ask.GetTransferId()]; job != nil {
			job.cancel()
			select {
			case <-job.done:
				job.expires.Stop()
				delete(m.imports, ask.GetTransferId())
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if validVolumeTransferID(ask.GetTransferId()) {
			m.removePartials(ask.GetTransferId())
		}
		return &agentv1.FleetVolumeResult{}, nil
	}
	local, peer, err := m.Mesh.VolumeEndpoints(ask.GetPeerServer())
	if err != nil {
		return nil, err
	}
	meshPath := volumePath{server: ask.GetPeerServer(), local: local, peer: peer}
	if ask.GetOperation() == agentv1.FleetVolumeCall_OPERATION_ENDPOINT {
		address, err := m.Mesh.reserveEndpoint(ctx, docker.Project(ask.GetEnvironment()), ask.GetService(), ask.GetExpectedEndpoint())
		return &agentv1.FleetVolumeResult{Endpoint: address}, err
	}
	if ask.GetOperation() == agentv1.FleetVolumeCall_OPERATION_ROOM {
		if ask.GetSpoolOnly() {
			if err := os.MkdirAll(m.Dir, 0o700); err != nil {
				return nil, err
			}
			room, err := backup.AvailableRoom(m.Dir)
			return &agentv1.FleetVolumeResult{FreeBytes: room}, err
		}
		info, err := m.Backup.Client.Info(ctx)
		if err != nil {
			return nil, err
		}
		if !filepath.IsAbs(info.DockerRootDir) {
			return nil, errors.New("the Docker engine did not report its storage directory. Check Docker on the target server")
		}
		room, err := backup.AvailableRoom(info.DockerRootDir)
		if err != nil {
			return nil, err
		}
		return &agentv1.FleetVolumeResult{FreeBytes: room}, nil
	}
	var v *docker.Volume
	if !ask.GetMeasureLink() {
		v, err = m.Backup.FleetVolume(ctx, ask.GetEnvironment(), ask.GetVolume())
		if err != nil {
			return nil, err
		}
	}
	if ask.GetOperation() == agentv1.FleetVolumeCall_OPERATION_MEASURE && v != nil {
		if err := m.checkFleetMounts(ctx, ask); err != nil {
			return nil, err
		}
		size, err := m.Backup.MeasureFleetVolume(ctx, v.Name)
		return &agentv1.FleetVolumeResult{DataBytes: size}, err
	}
	if !validVolumeTransferID(ask.GetTransferId()) || len(ask.GetTicket()) != sha256.Size {
		return nil, errors.New("the volume transfer receipt is invalid. Review the move again")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err := os.MkdirAll(m.Dir, 0o700); err != nil {
		return nil, err
	}
	switch ask.GetOperation() {
	case agentv1.FleetVolumeCall_OPERATION_PUBLISH:
		if m.active != nil {
			if m.active.id == ask.GetTransferId() && m.active.peer == ask.GetPeerServer() &&
				subtle.ConstantTimeCompare(m.active.ticket, ask.GetTicket()) == 1 {
				m.active.timer.Reset(4 * time.Hour)
				if m.active.err != nil {
					return nil, m.active.err
				}
				if m.active.result == nil {
					return &agentv1.FleetVolumeResult{Preparing: true}, nil
				}
				result := proto.CloneOf(m.active.result)
				result.SentBytes = m.active.sent.Load()
				return result, nil
			}
			return nil, errors.New("the server is already publishing a volume. Wait for that move to finish and try again")
		}
		return m.startPublication(ctx, ask, v, meshPath)
	case agentv1.FleetVolumeCall_OPERATION_RECEIVE, agentv1.FleetVolumeCall_OPERATION_IMPORT:
		if ask.GetArchiveBytes() <= 0 || ask.GetArchiveBytes() > maxFleetArchive || ask.GetDataBytes() < 0 || len(ask.GetChecksum()) != sha256.Size {
			return nil, errors.New("the volume archive receipt is invalid. Retry the copy from the source")
		}
		name := fmt.Sprintf("%s-%x.partial", ask.GetTransferId(), ask.GetChecksum())
		if ask.GetMeasureLink() {
			name = "sample-" + name
		}
		path := filepath.Join(m.Dir, name)
		if ask.GetOperation() == agentv1.FleetVolumeCall_OPERATION_IMPORT {
			if v == nil || !ask.GetFinalCopy() {
				return nil, errors.New("the final volume receipt is missing its managed destination")
			}
			return m.importVolume(ctx, ask, path, v.Name)
		}
		file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // validated transfer ID and digest in private directory
		if err != nil {
			return nil, err
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil {
			return nil, err
		}
		spool, err := backup.AvailableRoom(m.Dir)
		if err != nil {
			return nil, err
		}
		missing := max(0, ask.GetArchiveBytes()-info.Size())
		room := spool
		if v != nil {
			room, err = backup.AvailableRoom(v.Mountpoint)
			if err != nil {
				return nil, err
			}
		}
		// Check the combined cost too, as both paths commonly share a disk.
		if missing > spool || ask.GetDataBytes() > room || missing > room-ask.GetDataBytes() {
			return nil, errors.New("the target disk lacks room for the archive and its files. Free space or choose another server")
		}
		chunk := min(32<<20, ask.GetChunkBytes())
		if chunk <= 0 {
			chunk = 32 << 20
		}
		// A copy arrives over several calls a moment apart. Each holds pageout
		// off while it runs, and the archive, HTTP and Docker code go back to
		// the file once the copy and any other transfer end (ADR 0109).
		defer pageout.Hold()()
		if missing > 0 {
			release, err := m.Mesh.openVolumePath(ctx, meshPath, true)
			if err != nil {
				return nil, err
			}
			defer func() { _ = release() }()
		}
		chunkCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		result, err := receiveFleetChunk(chunkCtx, peer, ask, file, info.Size(), chunk, m.Mesh.volumeDialer(meshPath))
		if err == nil && ask.GetMeasureLink() && len(result.GetChecksum()) != 0 {
			_ = os.Remove(path)
		}
		return result, err
	default:
		return nil, errors.New("the volume operation is unknown. Update both agents to the control plane version")
	}
}

func receiveFleetChunk(ctx context.Context, peer netip.Addr, ask *agentv1.FleetVolumeCall, file *os.File, before, chunk int64, dial netguard.DialFunc) (*agentv1.FleetVolumeResult, error) {
	offset, err := receiveVolumeChunk(ctx, peer, ask.GetTicket(), file, ask.GetArchiveBytes(), chunk, ask.GetChecksum(), dial)
	if err != nil {
		// A slow link may need several calls even for one range. Keep any
		// progress so the next request starts at the actual on-disk offset.
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			if partial, statErr := file.Stat(); statErr == nil && partial.Size() > before && partial.Size() < ask.GetArchiveBytes() {
				return &agentv1.FleetVolumeResult{Offset: partial.Size()}, nil
			}
		}
		return nil, err
	}
	result := &agentv1.FleetVolumeResult{Offset: offset}
	if offset == ask.GetArchiveBytes() {
		result.Checksum = ask.GetChecksum()
	}
	return result, nil
}

// importVolume starts one import and reports its result on subsequent polls.
// The import owns its context across stream moves. CLOSE releases its receipt.
func (m *FleetVolumes) importVolume(ctx context.Context, ask *agentv1.FleetVolumeCall, path, volume string) (*agentv1.FleetVolumeResult, error) {
	transfer := ask.GetTransferId()
	if job := m.imports[transfer]; job != nil {
		if job.path != path || job.volume != volume || subtle.ConstantTimeCompare(job.ticket, ask.GetTicket()) != 1 {
			return nil, errors.New("the server is already importing a volume. Wait for that move to finish and try again")
		}
		select {
		case <-job.done:
			return &agentv1.FleetVolumeResult{Checksum: ask.GetChecksum()}, job.err
		default:
			return &agentv1.FleetVolumeResult{Preparing: true}, nil
		}
	}
	for _, job := range m.imports {
		select {
		case <-job.done:
		default:
			return nil, errors.New("the server is already importing a volume. Wait for that move to finish and try again")
		}
	}
	file, err := os.Open(path) //nolint:gosec // validated transfer ID and digest in private directory
	if err != nil {
		return nil, err
	}
	work, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Hour)
	job := &fleetImport{path: path, volume: volume, ticket: ask.GetTicket(), done: make(chan struct{}), cancel: cancel}
	if m.imports == nil {
		m.imports = make(map[string]*fleetImport)
	}
	m.imports[transfer] = job
	release := pageout.Hold()
	job.expires = time.AfterFunc(4*time.Hour, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.imports[transfer] == job {
			delete(m.imports, transfer)
			m.removePartials(transfer)
		}
	})
	go func() {
		defer release()
		defer close(job.done)
		defer cancel()
		defer file.Close()
		size := ask.GetArchiveBytes()
		if err := verifyVolume(file, size, ask.GetChecksum()); err != nil {
			job.err = err
			return
		}
		job.err = m.Backup.ImportFleetVolume(work, volume, io.NewSectionReader(file, 0, size))
	}()
	return &agentv1.FleetVolumeResult{Preparing: true}, nil
}

func (m *FleetVolumes) startPublication(ctx context.Context, ask *agentv1.FleetVolumeCall, v *docker.Volume, path volumePath) (*agentv1.FleetVolumeResult, error) {
	room, err := backup.AvailableRoom(m.Dir)
	if err != nil {
		return nil, err
	}
	file, err := os.CreateTemp(m.Dir, "publish-")
	if err != nil {
		return nil, err
	}
	// The publication holds pageout off until it closes (ADR 0109).
	release := pageout.Hold()
	closeFile := func() { _ = file.Close(); _ = os.Remove(file.Name()); release() }
	work, cancel := context.WithCancel(context.WithoutCancel(ctx))
	p := &fleetPublication{id: ask.GetTransferId(), peer: ask.GetPeerServer(), ticket: ask.GetTicket(), close: closeFile, cancel: cancel}
	m.active = p
	p.timer = time.AfterFunc(4*time.Hour, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.active == p {
			m.close(p.id)
		}
	})
	if ask.GetMeasureLink() {
		m.preparePublication(work, ask, v, path, file, room, p, false)
		if p.err != nil {
			err := p.err
			m.close(p.id)
			return nil, err
		}
		return p.result, nil
	}
	go m.preparePublication(work, ask, v, path, file, room, p, true)
	return &agentv1.FleetVolumeResult{Preparing: true}, nil
}

func (m *FleetVolumes) preparePublication(ctx context.Context, ask *agentv1.FleetVolumeCall, v *docker.Volume, path volumePath, file *os.File, room int64, p *fleetPublication, async bool) {
	h := sha256.New()
	writer := &fleetArchiveWriter{out: io.MultiWriter(file, h), left: min(room, maxFleetArchive)}
	var size int64
	var err error
	if ask.GetMeasureLink() {
		_, err = io.CopyN(writer, rand.Reader, 2<<20)
	} else {
		size, err = m.Backup.ExportFleetVolume(ctx, v.Name, writer, ask.GetFinalCopy())
	}
	if async {
		m.mu.Lock()
		defer m.mu.Unlock()
	}
	if m.active != p {
		return
	}
	if err != nil {
		p.err = err
		return
	}
	listener, err := m.Mesh.publishVolume(ctx, path, ask.GetTicket(), file, writer.written, &p.sent)
	if err != nil {
		p.err = err
		return
	}
	closeFile := p.close
	p.close = func() { listener(); closeFile() }
	p.result = &agentv1.FleetVolumeResult{DataBytes: size, ArchiveBytes: writer.written, Checksum: h.Sum(nil)}
}

func (m *FleetVolumes) close(id string) {
	if m.active != nil && m.active.id == id {
		m.active.timer.Stop()
		m.active.cancel()
		m.active.close()
		m.active = nil
	}
}

type fleetArchiveWriter struct {
	out           io.Writer
	left, written int64
}

func (w *fleetArchiveWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > w.left {
		return 0, errors.New("the volume archive reached the source disk limit. Free up disk space or reduce the volume")
	}
	n, err := w.out.Write(p)
	w.left -= int64(n)
	w.written += int64(n)
	return n, err
}

func (m *FleetVolumes) checkFleetMounts(ctx context.Context, ask *agentv1.FleetVolumeCall) error {
	project := docker.Project(ask.GetEnvironment())
	c, err := m.Backup.Client.ServiceContainer(ctx, project, ask.GetService())
	if err != nil {
		return err
	}
	if !c.State.Running || c.State.Paused {
		return errors.New("the service is stopped or paused. Start it before reviewing a move")
	}
	var reviewed []string
	for _, v := range ask.GetMountedVolumes() {
		reviewed = append(reviewed, docker.ScopedName(project, v))
	}
	for _, mount := range c.Mounts {
		if mount.Type == "volume" && !slices.Contains(reviewed, mount.Name) {
			return errors.New("the service has an anonymous or external volume. Use a managed named volume before moving")
		}
	}
	return nil
}

// Sweep removes abandoned publications when the agent starts. Receive files
// belong to the control plane's move and survive agent restarts.
func (m *FleetVolumes) Sweep() {
	entries, _ := os.ReadDir(m.Dir)
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() && (strings.HasPrefix(name, "publish-") || strings.HasPrefix(name, "sample-")) {
			_ = os.Remove(filepath.Join(m.Dir, name))
		}
	}
}

func (m *FleetVolumes) removePartials(id string) {
	paths, _ := filepath.Glob(filepath.Join(m.Dir, id+"-*.partial"))
	for _, path := range paths {
		_ = os.Remove(path)
	}
}
