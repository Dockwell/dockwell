// SPDX-License-Identifier: AGPL-3.0-only

package backup

import (
	"errors"
	"net/http"
	"net/netip"
	"strings"
	"testing"

	"github.com/dockwell/dockwell/internal/netguard"
)

// N28: a backup copy to a destination on another server's part of the fleet's
// private network is refused before any connection, as every request Dockwell
// sends is, and the copy still follows a redirect only to the same origin.
func TestABackupCopyToTheFleetsPrivateNetworkIsRefused(t *testing.T) {
	netguard.RefuseMesh(netip.MustParsePrefix("10.112.0.0/20"), netip.MustParsePrefix("10.111.255.0/24"), netip.MustParsePrefix("10.112.0.0/12"))
	t.Cleanup(func() { netguard.RefuseMesh(netip.Prefix{}) })
	d := &Destination{Endpoint: "http://10.112.16.5:9000", Region: "us-east-1", Bucket: "backups", AccessKey: "key", SecretKey: "secret"}
	err := d.bucket(&Runner{}).Put(t.Context(), "probe", []byte("x"))
	if err == nil || !errors.Is(err, netguard.ErrForbidden) && !strings.Contains(err.Error(), "fleet's private network") {
		t.Fatalf("a copy to another server's replica read %v, not refused", err)
	}
	if sameOriginClient.CheckRedirect == nil {
		t.Error("the copy's client lost its redirect check")
	}
	// N31: a server that reaches the outside only through a proxy still sends
	// its copies, as its own connection to the control plane does.
	if tr, ok := sameOriginClient.Transport.(*http.Transport); !ok || tr.Proxy == nil {
		t.Error("the copy's client takes no proxy from the environment")
	}
}
