// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"context"
	"slices"
	"time"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/revision"
)

// liveOf is what the scheduler reads of each server now: whether its agent is
// connected, and its free memory and CPU from its latest sample (ADR 0118).
func liveOf(servers []*dockwellv1.Server) map[string]revision.Live {
	out := make(map[string]revision.Live, len(servers))
	for _, s := range servers {
		l := revision.Live{LastSeen: s.GetLastSeenTime().AsTime(), Connected: s.GetConnection() == dockwellv1.Connection_CONNECTION_CONNECTED}
		if s.GetLastSeenTime() == nil {
			l.LastSeen = time.Time{}
		}
		if st := s.GetStats(); st != nil && st.GetMemoryTotalBytes() > 0 {
			l.Known = true
			if st.GetMemoryTotalBytes() > st.GetMemoryUsedBytes() {
				l.FreeBytes = st.GetMemoryTotalBytes() - st.GetMemoryUsedBytes()
			}
			used := float64(st.GetMemoryUsedBytes()) / float64(st.GetMemoryTotalBytes())
			l.MemoryFree = min(1, max(0, 1-used))
			l.CPUFree = min(1, max(0, 1-st.GetCpuPercent()/100))
		}
		out[s.GetId()] = l
	}
	return out
}

// replicaState is how a replica stands for the gate that keeps one healthy: only
// one that passes its check, or runs with none, counts as healthy.
func replicaState(h dockwellv1.HealthState) revision.ReplicaState {
	switch h {
	case dockwellv1.HealthState_HEALTH_STATE_HEALTHY, dockwellv1.HealthState_HEALTH_STATE_NO_CHECK:
		return revision.ReplicaHealthy
	case dockwellv1.HealthState_HEALTH_STATE_UNHEALTHY, dockwellv1.HealthState_HEALTH_STATE_NOT_RUNNING, dockwellv1.HealthState_HEALTH_STATE_PAUSED:
		return revision.ReplicaUnhealthy
	default:
		return revision.ReplicaUnknown
	}
}

// imageConfigs reads what an image declares, as an app of an environment pulls it.
type imageConfigs interface {
	ConfigFor(ctx context.Context, server, reference, environment string) (*dockwellv1.ImageConfig, error)
}

// fleetServers lists the fleet's servers, with their connection, as the hub does.
type fleetServers interface {
	List() []*dockwellv1.Server
}

// reportedVolumes says where a service's running containers mount Docker volumes,
// as the agents of servers last said.
type reportedVolumes interface {
	Volumes(ref resource.Ref, servers []string) (paths []string, known, decided bool)
}

// imageVolumes says where a service keeps data in Docker volumes on the servers it
// runs on or is about to (ADR 0118): from what those servers' agents report its
// containers mount, with no registry read, and where none of them runs it yet, from
// its image's config, read signed in as its project pulls through those servers
// alone, each connected one in turn until one answers, for at most 10 s. A registry
// login goes nowhere else (ADR 0086), so where none of them is connected it isn't
// known.
func imageVolumes(hub fleetServers, reports reportedVolumes, images imageConfigs) revision.ImageVolumes {
	return func(ctx context.Context, ref resource.Ref, servers []string, image string) ([]string, bool) {
		if paths, known, decided := reports.Volumes(ref, servers); decided {
			return paths, known
		}
		if image == "" {
			return nil, false
		}
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		for _, s := range hub.List() {
			if !slices.Contains(servers, s.GetId()) || s.GetConnection() != dockwellv1.Connection_CONNECTION_CONNECTED {
				continue
			}
			c, err := images.ConfigFor(ctx, s.GetId(), image, ref.Scope)
			if err == nil && c != nil {
				return c.GetVolumes(), true
			}
			if ctx.Err() != nil {
				break
			}
		}
		return nil, false
	}
}
