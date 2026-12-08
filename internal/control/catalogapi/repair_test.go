// SPDX-License-Identifier: AGPL-3.0-only

package catalogapi

import (
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	catalogv1 "github.com/dockwell/dockwell/gen/dockwell/catalog/v1alpha1"
	"github.com/dockwell/dockwell/internal/catalog"
)

func TestRepairComparesTheReleaseAsTheInstallPinnedIt(t *testing.T) {
	t.Parallel()
	e := &catalogv1.Entry{
		Id: "app", Version: "1.27", Release: 3,
		Compose: "services:\n  web:\n    image: nginx:1.27\n    ports:\n      - '8080:80'\n",
	}
	installed := proto.CloneOf(e)
	installed.Compose = catalog.Pin(e.GetCompose(), map[string]string{"nginx:1.27": goodDigest("")})
	pin := pinTo(installed, origin{}, &catalog.Filled{}, nil)
	if !matchesPinnedRelease(pin, e, true) {
		t.Fatal("the converted entry lost its match after digest pinning and port normalization")
	}
	other := proto.CloneOf(installed)
	other.Compose = strings.Replace(other.Compose, goodDigest(""), "sha256:"+strings.Repeat("8", 64), 1)
	if matchesPinnedRelease(pin, other, false) {
		t.Error("a catalog that declares another digest matched the installed release")
	}
	other.Compose = strings.Replace(e.GetCompose(), "8080:80", "8081:80", 1)
	if matchesPinnedRelease(pin, other, true) {
		t.Error("a converted entry with different Compose matched the installed release")
	}
}
