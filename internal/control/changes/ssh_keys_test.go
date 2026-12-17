// SPDX-License-Identifier: AGPL-3.0-only

package changes

import (
	"testing"

	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
)

func TestSSHRotationPolicy(t *testing.T) {
	const public = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOo8aYl+Fb2y0L53TbVo7kP1E9qnqqVxYz8SSpBBt+/G workstation"
	const old = "SHA256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	const next = "SHA256:BAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	one := []string{"srv_1"}
	for _, test := range []struct {
		op      string
		request *v1.PlanSshKeyRotationRequest
	}{
		{"", &v1.PlanSshKeyRotationRequest{Replace: "bad digest", PublicKey: public, AddWhereMissing: true}},
		{"Add", &v1.PlanSshKeyRotationRequest{PublicKey: public, Rollout: &v1.FleetRollout{NoCanary: true}}},
		{"Replace", &v1.PlanSshKeyRotationRequest{PublicKey: public, Replace: old}},
		{"Remove", &v1.PlanSshKeyRotationRequest{Remove: old, Keep: next}},
		{"Remove", &v1.PlanSshKeyRotationRequest{ServerIds: one, PasswordRoute: true, Remove: old}},
		{"", &v1.PlanSshKeyRotationRequest{PasswordRoute: true, Selector: "pool:web", Remove: old}},
		{"", &v1.PlanSshKeyRotationRequest{PasswordRoute: true, ServerIds: []string{"srv_1", "srv_2"}, Remove: old}},
		{"", &v1.PlanSshKeyRotationRequest{PublicKey: public, Replace: old, Rollout: &v1.FleetRollout{NoCanary: true}}},
		{"", &v1.PlanSshKeyRotationRequest{Remove: old, Keep: next, Rollout: &v1.FleetRollout{NoCanary: true}}},
		{"", &v1.PlanSshKeyRotationRequest{Remove: old, Keep: old}},
		{"", &v1.PlanSshKeyRotationRequest{PublicKey: "-----BEGIN OPENSSH PRIVATE KEY-----"}},
		{"", &v1.PlanSshKeyRotationRequest{PublicKey: "restrict " + public}},
	} {
		test.request.Account = "deploy"
		if got, err := rotationOperation(test.request); got != test.op || (err == nil) != (test.op != "") {
			t.Errorf("want %q, got %q, %v", test.op, got, err)
		}
	}
}
