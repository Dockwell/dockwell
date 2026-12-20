// SPDX-License-Identifier: AGPL-3.0-only

package certificates

import (
	"context"
	"slices"
	"time"

	"github.com/dockwell/dockwell/internal/store"
)

// Holding is what the control plane holds of one certificate, for a trace
// (ADR 0144): its names and expiry, and which servers' agents said they took
// its current key. Delivery is read from the delivery record (given.Delivered),
// apart from an admin's approval of a server, which is revision.KeysConfirmed.
type Holding struct {
	Names     []string
	NotAfter  time.Time
	Issued    bool
	Delivered []string
}

// Holdings reads what the control plane holds for each of holders, in one read.
// A holder it holds nothing for is left out.
func Holdings(ctx context.Context, tx *store.Tx, holders []string) (map[string]Holding, error) {
	st, err := states(ctx, tx)
	if err != nil {
		return nil, err
	}
	gv, err := givenKeys(ctx, tx)
	if err != nil {
		return nil, err
	}
	out := map[string]Holding{}
	for _, h := range holders {
		s := st[h]
		if s == nil || s.Gen == 0 {
			continue
		}
		one := Holding{Names: slices.Clone(s.Names), NotAfter: s.NotAfter, Issued: true}
		if g := gv[s.Serial]; g != nil && g.Holder == h {
			one.Delivered = slices.Clone(g.Delivered)
		}
		out[h] = one
	}
	return out, nil
}
