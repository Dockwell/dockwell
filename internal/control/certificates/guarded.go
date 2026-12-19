// SPDX-License-Identifier: AGPL-3.0-only

package certificates

import (
	"context"
	"fmt"

	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/dnswork"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/store"
)

type challenge struct {
	journal dnsproviders.Journal
	row     store.CloudflareRecord
}

func (s *solver) guardedChallenge(ctx context.Context, n noted, z dnsproviders.Zone) ([]string, error) {
	row := store.CloudflareRecord{Provider: n.Provider, ProviderKind: dnsprovider.RFC2136, ZoneID: z.ID, Zone: z.Name, Name: n.Name, Type: "TXT", Content: n.Value, TTL: 60, CreatedAt: n.At, RouteID: "dns-01:" + n.Value}
	row.ID = dnsproviders.Receipt(row).Key()
	j := dnsproviders.Journal{DB: s.m.DB, API: s.guarded[n.Provider], Provider: n.Provider, Zone: z}
	if err := j.Run(ctx, []dnswork.Intent{{Row: row, Goal: dnswork.Publish}}); err != nil {
		return nil, fmt.Errorf("proving %s by DNS: %w", n.Name, err)
	}
	s.challenges = append(s.challenges, challenge{journal: j, row: row})
	return z.Nameservers, nil
}

// Cleanup always uses the exact receipt. Drift also retires stale challenges
// after an interrupted order, through the same journal.
func (s *solver) cleanupChallenges(ctx context.Context) {
	for idx := range s.challenges {
		c := s.challenges[idx]
		if err := c.journal.Run(ctx, []dnswork.Intent{{Row: c.row, Goal: dnswork.Remove}}); err != nil {
			s.m.logger().Warn("challenge cleanup will retry on drift", "name", c.row.Name, "error", err)
		}
	}
}
