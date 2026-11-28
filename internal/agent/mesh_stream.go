// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"context"
	"errors"
	"io"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
)

func runMeshStream(ctx context.Context, cfg Config, desired <-chan *agentv1.MeshDesired, send func(*agentv1.ConnectRequest) error) error {
	sample := time.NewTicker(15 * time.Second)
	defer sample.Stop()
	var changed <-chan struct{}
	if source, ok := cfg.Mesh.(interface{ Changed() <-chan struct{} }); ok {
		changed = source.Changed()
	}
	var last *agentv1.MeshReport
	var sent time.Time
	report := func(force bool) error {
		now := cfg.Mesh.Report(ctx)
		if now == nil || !force && time.Since(sent) < time.Minute && sameMeshState(last, now) {
			return nil
		}
		last, sent = now, time.Now()
		err := send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_MeshReport{MeshReport: now}})
		if errors.Is(err, io.EOF) {
			return nil // the receiver reports why the stream ended
		}
		return err
	}
	if err := report(true); err != nil {
		return err
	}
	for {
		force := false
		select {
		case <-ctx.Done():
			return nil
		case next := <-desired:
			if ctx.Err() != nil {
				return nil
			}
			if err := cfg.Mesh.Apply(ctx, next); err != nil {
				cfg.Logger.WarnContext(ctx, "can't configure the private network", "error", err)
			}
			force = true
		case <-changed:
		case <-sample.C:
		}
		if err := report(force); err != nil {
			return err
		}
	}
}

func sameMeshState(a, b *agentv1.MeshReport) bool {
	if a == nil || b == nil {
		return false
	}
	strip := func(r *agentv1.MeshReport) *agentv1.MeshReport {
		r = proto.CloneOf(r)
		for _, p := range r.Peers {
			p.LastHandshakeUnix, p.ReceivedBytes, p.SentBytes = 0, 0, 0
		}
		return r
	}
	return proto.Equal(strip(a), strip(b))
}
