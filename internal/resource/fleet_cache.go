// SPDX-License-Identifier: AGPL-3.0-only

package resource

import "context"

// FleetCacheStage names the aliases and ACL users drawn from a reviewed cache move.
type FleetCacheStage struct {
	LinkNetworks []string
	Users        []string
}

type fleetCacheStageKey struct{}

// WithFleetCacheStage marks steps that prepare a cache before cutover.
func WithFleetCacheStage(ctx context.Context, stage FleetCacheStage) context.Context {
	return context.WithValue(ctx, fleetCacheStageKey{}, stage)
}

// FleetCacheStageOf delivers the reviewed set to the container and user drivers.
func FleetCacheStageOf(ctx context.Context) FleetCacheStage {
	stage, _ := ctx.Value(fleetCacheStageKey{}).(FleetCacheStage)
	return stage
}
