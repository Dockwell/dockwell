// SPDX-License-Identifier: AGPL-3.0-only

package alerts

import (
	"context"
	"net/url"
	"time"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/publish"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/store"
)

// staleMoveCheck is how old a move's last check may be before its gaps say
// nothing: the watcher checks every 30 s, so ten minutes means it stopped.
const staleMoveCheck = 10 * time.Minute

// movesStalled is each active DNS provider move that waits on a person or a
// failure: one thing for each domain and what it waits on, so an alert ends as
// soon as the move goes on, and a new wait counts from its own start (ADR 0138,
// section 8).
func (s *signals) movesStalled(ctx context.Context) ([]finding, error) {
	moves, err := s.activeMoves(ctx)
	if err != nil {
		return nil, err
	}
	var out []finding
	for i := range moves {
		m := &moves[i]
		if m.WaitingOn == "" || m.WaitingSince == nil {
			continue
		}
		to := moveLabel(m.ToProviderKind, m.ToProvider, m.FromProviderKind)
		f := finding{
			thing: "dns-move-stalled:" + m.Domain + ":" + m.WaitingOn, verdict: holds, since: *m.WaitingSince,
			subjectID: m.Domain, subjectName: m.Domain, path: trafficPathOf(m.Domain),
			facts: Facts{Variant: "dns_move_" + m.WaitingOn, Where: to},
		}
		f.title, f.detail = stalledWords(m.Domain, to, m.WaitingOn)
		out = append(out, f)
	}
	return out, nil
}

// movesUncovered is, for each active move and each side of it, whether a
// provider public DNS may send visitors to didn't answer for a serving server
// at the last check (ADR 0138, section 8).
func (s *signals) movesUncovered(ctx context.Context) ([]finding, error) {
	moves, err := s.activeMoves(ctx)
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	for _, srv := range s.fleet() {
		names[srv.GetId()] = srv.GetName()
	}
	var out []finding
	for i := range moves {
		m := &moves[i]
		stale := m.CheckedAt == nil || s.now.Sub(*m.CheckedAt) > staleMoveCheck
		for _, side := range []string{store.DNSMoveSource, store.DNSMoveDestination} {
			f := finding{
				thing: "dns-move-gap:" + m.Domain + ":" + side, verdict: fine,
				subjectID: m.Domain, subjectName: m.Domain, path: trafficPathOf(m.Domain),
			}
			if stale {
				f.verdict = unknown
				out = append(out, f)
				continue
			}
			for _, g := range m.Gaps {
				if g.Side != side {
					continue
				}
				kind, other := m.FromProviderKind, m.ToProviderKind
				if side == store.DNSMoveDestination {
					kind, other = other, kind
				}
				provider := moveLabel(kind, g.Provider, other)
				f.verdict, f.serverID = holds, g.ServerID
				f.facts = Facts{Variant: "dns_move_" + side + "_gap", Where: provider, Server: names[g.ServerID]}
				f.title, f.detail = gapWords(m.Domain, provider, g, names[g.ServerID])
				break
			}
			out = append(out, f)
		}
	}
	return out, nil
}

func (s *signals) activeMoves(ctx context.Context) ([]store.DNSProviderMove, error) {
	if s.e.DB == nil {
		return nil, nil
	}
	var moves []store.DNSProviderMove
	err := s.e.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		moves, err = tx.DNSProviderMovesActive(ctx)
		return err
	})
	return moves, err
}

// trafficPathOf is where a domain's Traffic path opens, with its move's state
// and actions.
func trafficPathOf(domain string) string {
	return "/domains?traffic=" + url.QueryEscape(domain)
}

// moveLabel names a provider as Traffic path does: by its kind, with the
// connection's name when the move's other side is the same kind.
func moveLabel(kind, name, otherKind string) string {
	label := dnsprovider.DisplayName(kind)
	if label == "" {
		return name
	}
	if kind == otherKind && name != "" {
		return label + " (" + name + ")"
	}
	return label
}

// stalledWords is what a stalled move's alert says, in English for channels;
// the panel words it from the variant.
func stalledWords(domain, to, waitingOn string) (title, detail string) {
	switch waitingOn {
	case publish.WaitingNameservers:
		return domain + " waits for its nameservers to point at " + to,
			"Every record is ready at " + to + ", and the registrar still points at the old provider. Set the nameservers Traffic path shows at the registrar, or cancel the move."
	case publish.WaitingDNSSEC:
		return domain + " waits for DNSSEC to be turned off before it moves to " + to,
			"Switching nameservers while DNSSEC is on would make the domain fail. Turn off DNSSEC from Traffic path, or cancel the move."
	case publish.WaitingDelegation:
		return "Public DNS can't confirm " + domain + "'s nameservers for its move to " + to,
			"Public resolvers can't be read, disagree, or point at neither provider, so the move can't go on. Check the nameservers at the registrar, then check again from Traffic path."
	case publish.WaitingDestination:
		return to + " doesn't hold every record " + domain + " needs to move",
			"The move can't go on until " + to + " holds a live record for each serving server. Check the connection, then check again from Traffic path, or cancel the move."
	case publish.WaitingServing:
		return "No server serves " + domain + ", so its move to " + to + " waits",
			"The move needs a healthy server to publish. Bring one back, then check again from Traffic path, or cancel the move."
	case publish.WaitingFinish:
		return domain + " is ready to finish its move to " + to,
			"Visitors reach " + to + ", and old caches have expired. Finish the move from Traffic path, so the old provider's records go."
	case publish.WaitingFinishCleanup:
		return domain + "'s move to " + to + " didn't finish cleaning up",
			"Records at the old provider are left. Finish the move again from Traffic path."
	case publish.WaitingCancelCleanup:
		return domain + "'s cancelled move to " + to + " didn't finish cleaning up",
			"Records at " + to + " are left. Cancel the move again from Traffic path."
	case publish.WaitingRelease:
		return "Releasing " + domain + "'s DNS management didn't finish",
			"Dockwell still holds its records at both providers, and route edits wait. Release DNS management again from Traffic path."
	default:
		return domain + "'s move to " + to + " waits", "Open Traffic path to see what it waits on."
	}
}

// gapWords is what a provider gap's alert says, in English for channels.
func gapWords(domain, provider string, g store.DNSMoveGap, server string) (title, detail string) {
	who := server
	if who == "" {
		who = g.Address
	}
	if who == "" {
		title = provider + " doesn't answer for " + domain
	} else {
		title = provider + " doesn't answer for " + domain + " on " + who
	}
	what := "doesn't answer"
	switch publish.DetailCodeFromString(g.Code) {
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_AUTH_DNS_ERROR:
		what = "answers with an error"
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_AUTH_NOT_AUTHORITATIVE:
		what = "doesn't answer authoritatively"
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_AUTH_NO_RECORDS:
		what = "has no " + g.RecordType + " record"
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_AUTH_MISSING_ADDRESS:
		what = "lacks " + g.Address
	default:
	}
	detail = g.Nameserver + " " + what + " for " + domain + ", so visitors public DNS sends to " + provider + " may not reach it. Check the records at " + provider + ", then check again from Traffic path."
	return title, detail
}
