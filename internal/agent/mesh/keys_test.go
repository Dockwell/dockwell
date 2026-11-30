// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"testing"

	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
)

func TestPublicKeysFollowThePrivateKey(t *testing.T) {
	var keys publicKeys
	for range 2 {
		private, err := wgtypes.GeneratePrivateKey()
		if err != nil {
			t.Fatal(err)
		}
		relay := transitKey(&private)
		for range 2 {
			public, transit := keys.derive(&private)
			if public != private.PublicKey() || transit != relay.PublicKey() {
				t.Fatal("the derived public keys differ from the private key's")
			}
		}
	}
}
