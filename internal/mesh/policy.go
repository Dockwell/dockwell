// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"crypto/sha256"
	"net/netip"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
)

// PolicyDigest acknowledges one exact desired policy, including withdrawals.
func PolicyDigest(desired *agentv1.MeshDesired) []byte {
	if desired.GetPathProbes() != nil {
		desired = proto.CloneOf(desired)
		desired.PathProbes = nil
	}
	raw, err := (proto.MarshalOptions{Deterministic: true}).Marshal(desired)
	if err != nil {
		return nil
	}
	sum := sha256.Sum256(raw)
	return sum[:]
}

// EndpointInRanges reports an endpoint inside the two reserved private ranges.
func EndpointInRanges(endpoint string, overlay, pool netip.Prefix) bool {
	p, err := Endpoint(endpoint)
	return err == nil && (overlay.Contains(p.Addr()) || pool.Contains(p.Addr()))
}
