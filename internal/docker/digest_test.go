// SPDX-License-Identifier: AGPL-3.0-only

package docker

import (
	"fmt"
	"strings"
	"testing"
)

func TestContainerDigestBounds(t *testing.T) {
	id := strings.Repeat("a", 64)
	one := fmt.Sprintf(`{"Id":%q,"Names":["/old/link","/real"],"Labels":{%q:"shop",%q:"app",%q:"3",%q:"x","discard":%q},"State":"exited"}`, id, LabelProject, LabelService, LabelNumber, OwnPrefix+"key", strings.Repeat("w", 1400))
	const limit = 2048
	var count int
	each := func(d ContainerDigest) error {
		count++
		if d != (ContainerDigest{ID: id, Name: "real", State: "exited", Own: true, Project: "shop", Service: "app", Number: "3"}) {
			t.Fatal(d)
		}
		return nil
	}
	if _, err := readDigests(strings.NewReader("["+one+","+one+"]"), limit, each); err != nil || count != 2 {
		t.Fatal(count, err)
	}
	// Braces and escaped quotes in a discarded string do not end an object.
	wide := strings.Replace(one, "discard", strings.Repeat("w", 550)+`\"}`, 1)
	count = 0
	if skipped, err := readDigests(strings.NewReader("["+one+","+wide+","+one+"]"), limit, each); err != nil || skipped != 1 || count != 2 {
		t.Fatal(len(wide), count, err)
	}
	for _, bad := range []string{"", "null", "{}", "[null]", "[" + wide + ",]", "[" + wide[:len(wide)-1] + "]", "[" + one, "[" + one + ",", "[" + one + "][]", "[" + one + ",{}]"} {
		if _, err := readDigests(strings.NewReader(bad), limit, each); err == nil {
			t.Fatalf("accepted an incomplete inventory: %q", bad)
		}
	}
}
