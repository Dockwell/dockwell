// SPDX-License-Identifier: AGPL-3.0-only

package cloud

import (
	"testing"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
)

func TestEntryKinds(t *testing.T) {
	for _, tc := range []struct {
		provider, balancer string
		floating, ok       bool
	}{
		{Hetzner, "lb11", false, true},
		{Hetzner, "", true, true},
		{DigitalOcean, "", true, true},
		{DigitalOcean, "lb11", true, false},
		{DigitalOcean, "lb11", false, false},
		{Vultr, "", true, false},
		{Vultr, "lb11", false, false},
	} {
		s := &spec.FleetEntry{Provider: tc.provider, Pool: "web", Location: "fra1", ConnectionRevision: 1, LoadBalancerType: tc.balancer, FloatingIp: tc.floating}
		if err := (Entry{}).Validate(s); (err == nil) != tc.ok {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}
