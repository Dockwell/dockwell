// SPDX-License-Identifier: AGPL-3.0-only

package secrets

import (
	"testing"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
)

// A service's spec that leaves out some of its own networks is still its latest's,
// as one on a server where its link network isn't placed joins none of it (ADR
// 0134); a network it adds, or anything else changed, isn't.
func TestASpecJoiningFewerOfItsNetworksIsStillTheLatest(t *testing.T) {
	latest := &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "blog:1", Networks: []string{"db-link", "cache-link"}}}}
	same := func(desired *resourcev1.Service) bool {
		return proto.Equal(joiningAsDesired(latest, desired), desired)
	}
	fewer := proto.CloneOf(latest)
	fewer.GetApp().Networks = []string{"cache-link"}
	if !same(fewer) {
		t.Error("a spec joining fewer of its networks isn't the latest's")
	}
	none := proto.CloneOf(latest)
	none.GetApp().Networks = nil
	if !same(none) {
		t.Error("a spec joining none of its networks isn't the latest's")
	}
	other := proto.CloneOf(fewer)
	other.GetApp().Networks = []string{"someone-elses"}
	if same(other) {
		t.Error("a spec joining a network its latest doesn't name passes")
	}
	image := proto.CloneOf(fewer)
	image.GetApp().Image = "blog:2"
	if same(image) {
		t.Error("a spec with another image passes")
	}
}
