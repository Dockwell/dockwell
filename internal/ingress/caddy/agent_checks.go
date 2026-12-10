// SPDX-License-Identifier: AGPL-3.0-only

package caddy

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
)

// refreshAgentChecks upgrades managed legacy guards in a single Caddy load.
// Leave upstreams and any route with hand edits as they are.
func (c *Caddy) refreshAgentChecks(ctx context.Context, config []byte) error {
	servers, err := serversInConfig(config)
	if err != nil {
		return err
	}
	routes, _, err := routesIn(servers)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(routes, func(raw json.RawMessage) bool {
		_, changed := upgradeAgentChecks(raw)
		return changed
	}) {
		return nil
	}
	err = c.mutate(ctx, func(routes []json.RawMessage) ([]json.RawMessage, error) {
		for i, raw := range routes {
			if updated, changed := upgradeAgentChecks(raw); changed {
				routes[i] = updated
			}
		}
		return routes, nil
	})
	if err != nil {
		return fmt.Errorf("can't update Caddy's visitor checks to wait for the agent: %w", err)
	}
	return nil
}

func upgradeAgentChecks(raw json.RawMessage) (json.RawMessage, bool) {
	r, ok := readRoute(raw)
	if !ok || r.Edited || (r.Setup == "" && r.SignIn == "" && r.RateLimit == nil) {
		return nil, false
	}
	var top map[string]json.RawMessage
	var steps []json.RawMessage
	legacy, current := routeWithAgentRetries(r, false).Handle, routeJSON(r).Handle
	if json.Unmarshal(raw, &top) != nil || json.Unmarshal(top["handle"], &steps) != nil || len(steps) != len(legacy) {
		return nil, false
	}
	changed := false
	for i := range legacy {
		if reflect.DeepEqual(&legacy[i], &current[i]) {
			continue
		}
		b, err := json.Marshal(&legacy[i])
		if err != nil || !sameJSON(b, steps[i]) {
			continue
		}
		b, err = json.Marshal(&current[i])
		if err != nil {
			return nil, false
		}
		steps[i] = b
		changed = true
	}
	if !changed {
		return nil, false
	}
	b, err := json.Marshal(steps)
	if err != nil {
		return nil, false
	}
	top["handle"] = b
	out, err := json.Marshal(top)
	return out, err == nil
}
