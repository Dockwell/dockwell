// SPDX-License-Identifier: AGPL-3.0-only

package alerts

import (
	"context"
	"errors"
	"slices"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/checks"
	"github.com/dockwell/dockwell/internal/store"
)

type incidentHistoryTier struct {
	tier int
	step time.Duration
}

var incidentHistoryTiers = []incidentHistoryTier{
	{store.HistoryMinute, time.Minute},
	{store.HistoryFiveMinute, 5 * time.Minute},
	{store.HistoryHour, time.Hour},
}

func incidentPoint(at time.Time, value float64) *dockwellv1.IncidentMetricPoint {
	return &dockwellv1.IncidentMetricPoint{Time: timestamppb.New(at), Value: value}
}

func addIncidentMetric(res *dockwellv1.GetAlertIncidentResponse, m *dockwellv1.IncidentMetric) {
	if len(m.Points) == 0 {
		return
	}
	slices.SortFunc(m.Points, func(a, b *dockwellv1.IncidentMetricPoint) int {
		return a.GetTime().AsTime().Compare(b.GetTime().AsTime())
	})
	res.Metrics = append(res.Metrics, m)
}

// incidentInterval keeps coarse archive buckets where no finer one overlaps.
// Their plotted timestamp stays within the incident window.
func incidentInterval(at time.Time, step time.Duration, from, to time.Time, seen map[time.Time]bool) (time.Time, bool) {
	start := from
	if at.After(start) {
		start = at
	}
	end := at.Add(step)
	if to.Before(end) {
		end = to
	}
	if !start.Before(end) {
		return time.Time{}, false
	}
	minute := start.Truncate(time.Minute)
	for t := minute; t.Before(end); t = t.Add(time.Minute) {
		if seen[t] {
			return time.Time{}, false
		}
	}
	for t := minute; t.Before(end); t = t.Add(time.Minute) {
		seen[t] = true
	}
	return start, true
}

func incidentServerMetrics(ctx context.Context, tx *store.Tx, res *dockwellv1.GetAlertIncidentResponse) error {
	a := res.GetAlert()
	if a.GetServerId() == "" {
		return nil
	}
	m := &dockwellv1.IncidentMetric{Source: a.GetServerName()}
	switch a.GetCondition() {
	case resourcev1.AlertRule_CONDITION_DISK_FULL:
		m.Kind = dockwellv1.IncidentMetricKind_INCIDENT_METRIC_KIND_DISK_PERCENT
	case resourcev1.AlertRule_CONDITION_MEMORY_HIGH:
		m.Kind = dockwellv1.IncidentMetricKind_INCIDENT_METRIC_KIND_MEMORY_PERCENT
	case resourcev1.AlertRule_CONDITION_SERVER_UNREACHABLE:
		m.Kind = dockwellv1.IncidentMetricKind_INCIDENT_METRIC_KIND_SERVER_REPORTING
	default:
		return nil
	}
	from, to := res.GetWindowStart().AsTime(), res.GetWindowEnd().AsTime()
	seen := map[time.Time]bool{}
	for _, tier := range incidentHistoryTiers {
		rows, err := tx.History(ctx, a.GetServerId(), tier.tier, from.Truncate(tier.step), to)
		if err != nil {
			return err
		}
		for i := range rows {
			row := &rows[i]
			value := float64(0)
			switch m.Kind {
			case dockwellv1.IncidentMetricKind_INCIDENT_METRIC_KIND_DISK_PERCENT:
				if row.CoveredMs == 0 {
					continue
				}
				value = float64(row.DiskMax) / 10
			case dockwellv1.IncidentMetricKind_INCIDENT_METRIC_KIND_MEMORY_PERCENT:
				if row.CoveredMs == 0 || row.MemoryTotal == 0 {
					continue
				}
				value = 100 * float64(row.MemorySum) / float64(row.CoveredMs) / float64(row.MemoryTotal)
			default:
				if row.CoveredMs > 0 {
					value = 1
				}
			}
			if at, ok := incidentInterval(row.Start, tier.step, from, to, seen); ok {
				m.Points = append(m.Points, incidentPoint(at, value))
			}
		}
	}
	addIncidentMetric(res, m)
	return nil
}

type incidentHealthReader interface {
	InstancesOn(context.Context, string, string) ([]*dockwellv1.InstanceHealth, error)
}

func (h *Handler) incidentAppMetrics(ctx context.Context, res *dockwellv1.GetAlertIncidentResponse, serverID string, logs *dockwellv1.ReadLogsResponse) error {
	serviceID := res.GetServiceId()
	if serverID == "" || serviceID == "" {
		return nil
	}
	from, to := res.GetWindowStart().AsTime(), res.GetWindowEnd().AsTime()
	var instances []*dockwellv1.InstanceHealth
	if reader, ok := h.eval.Health.(incidentHealthReader); ok {
		var err error
		instances, err = reader.InstancesOn(ctx, serviceID, serverID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	return h.db.View(ctx, func(tx *store.Tx) error {
		seen := make(map[string]bool, incidentContainers)
		add := func(cid, name string) error {
			if cid == "" || seen[cid] || len(seen) == incidentContainers {
				return nil
			}
			seen[cid] = true
			return incidentContainerMetrics(ctx, tx, res, serverID, cid, name, from, to)
		}
		for _, source := range logs.GetSources() {
			if len(seen) == incidentContainers {
				break
			}
			if source.GetServerId() != serverID ||
				(source.GetCreateTime() != nil && source.GetCreateTime().AsTime().After(to)) ||
				(source.GetFinishTime() != nil && source.GetFinishTime().AsTime().Before(from)) {
				continue
			}
			cid, err := tx.ContainerHistoryID(ctx, serverID, source.GetId())
			if err != nil {
				return err
			}
			if err := add(cid, source.GetContainerName()); err != nil {
				return err
			}
		}
		for _, instance := range instances {
			if err := add(instance.GetContainerId(), instance.GetContainer()); err != nil {
				return err
			}
		}
		return nil
	})
}

func incidentContainerMetrics(ctx context.Context, tx *store.Tx, res *dockwellv1.GetAlertIncidentResponse, server, container, name string, from, to time.Time) error {
	cpu := &dockwellv1.IncidentMetric{Kind: dockwellv1.IncidentMetricKind_INCIDENT_METRIC_KIND_CPU_PERCENT, Source: name}
	memory := &dockwellv1.IncidentMetric{Kind: dockwellv1.IncidentMetricKind_INCIDENT_METRIC_KIND_MEMORY_BYTES, Source: name}
	seen := map[time.Time]bool{}
	for _, tier := range incidentHistoryTiers {
		rows, err := tx.ContainerHistory(ctx, server, container, tier.tier, from.Truncate(tier.step), to)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if row.CoveredMs == 0 {
				continue
			}
			if at, ok := incidentInterval(row.Start, tier.step, from, to, seen); ok {
				cpu.Points = append(cpu.Points, incidentPoint(at, float64(row.CPUSum)/float64(row.CoveredMs)/1000))
				memory.Points = append(memory.Points, incidentPoint(at, float64(row.MemorySum)/float64(row.CoveredMs)*1024))
			}
		}
	}
	addIncidentMetric(res, cpu)
	addIncidentMetric(res, memory)
	return nil
}

func (h *Handler) incidentCheckMetrics(res *dockwellv1.GetAlertIncidentResponse) {
	a := res.GetAlert()
	reader, ok := h.eval.Checks.(interface {
		Status(string) (checks.Status, bool)
	})
	if a.GetCondition() != resourcev1.AlertRule_CONDITION_CHECK_DOWN || !ok {
		return
	}
	check, ok := reader.Status(a.GetSubjectId())
	if !ok {
		return
	}
	from, to := res.GetWindowStart().AsTime(), res.GetWindowEnd().AsTime()
	m := &dockwellv1.IncidentMetric{Kind: dockwellv1.IncidentMetricKind_INCIDENT_METRIC_KIND_UPTIME_CHECK, Source: a.GetWhere()}
	for _, run := range check.Runs {
		at := run.GetTime().AsTime()
		if run.GetSkipped() || at.Before(from) || !at.Before(to) {
			continue
		}
		value := float64(0)
		if run.GetOk() {
			value = 1
		}
		m.Points = append(m.Points, incidentPoint(at, value))
	}
	addIncidentMetric(res, m)
}
