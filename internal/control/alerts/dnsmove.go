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
// section 8). A move whose last check is old says nothing either way, so an
// open alert stays as it is and one isn't opened on a wait the move may have
// left while the control plane was stopped (A6).
func (s *signals) movesStalled(ctx context.Context) ([]finding, error) {
	moves, err := s.activeMoves(ctx)
	if err != nil {
		return nil, err
	}
	var out []finding
	for i := range moves {
		m := &moves[i]
		if s.staleMove(m) {
			out = append(out, finding{thing: "dns-move-stalled:" + m.Domain + ":", prefix: true, verdict: unknown})
			continue
		}
		if m.WaitingOn == "" || m.WaitingSince == nil {
			continue
		}
		to := moveLabel(m.ToProviderKind, m.ToProvider, m.FromProviderKind)
		f := finding{
			thing: "dns-move-stalled:" + m.Domain + ":" + m.WaitingOn, verdict: holds, since: publish.StallClock(*m),
			subjectID: m.Domain, subjectName: m.Domain, path: trafficPathOf(m.Domain),
			facts: Facts{Variant: "dns_move_" + m.WaitingOn, Where: to},
		}
		f.title, f.detail = stalledWords(m.Domain, to, m.WaitingOn)
		out = append(out, f)
	}
	return out, nil
}

// staleMove says no check has spoken for m lately: the watcher checks every
// 30 s, so a check older than staleMoveCheck is from before the watcher
// stopped, or before a stop of the control plane it hasn't caught up on yet.
func (s *signals) staleMove(m *store.DNSProviderMove) bool {
	return m.CheckedAt == nil || s.now.Sub(*m.CheckedAt) > staleMoveCheck
}

// movesUncovered is, for each active move and each side of it, whether a
// provider public DNS may send visitors to didn't answer for a serving server
// at the last check: full, where no nameserver of it answered, or in part
// (ADR 0138, section 8, A4).
func (s *signals) movesUncovered(ctx context.Context, full bool) ([]finding, error) {
	moves, err := s.activeMoves(ctx)
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	for _, srv := range s.fleet() {
		names[srv.GetId()] = srv.GetName()
	}
	kind := "partial"
	if full {
		kind = "gap"
	}
	var out []finding
	for i := range moves {
		m := &moves[i]
		stale := s.staleMove(m)
		for _, side := range []string{store.DNSMoveSource, store.DNSMoveDestination, store.DNSMoveOther} {
			f := finding{
				thing: "dns-move-" + kind + ":" + m.Domain + ":" + side, verdict: fine,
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
				if g.Full != full {
					// N2: a full gap is worse than a partial one, so it reads
					// unknown for the partial rule instead of fine, keeping its
					// pending clock and any open warning when a provider
					// alternates between partial and full without starting one
					// on a steady full outage.
					if !full && g.Full {
						f.verdict = unknown
					}
					continue
				}
				provider := gapLabel(m, g)
				f.verdict, f.serverID = holds, g.ServerID
				f.facts = Facts{Variant: "dns_move_" + side + "_" + kind, Where: provider, Server: names[g.ServerID]}
				f.title, f.detail = gapWords(m.Domain, provider, g, names[g.ServerID])
				break
			}
			out = append(out, f)
		}
	}
	return out, nil
}

// gapLabel names the provider of a gap's side as Traffic path does, or, for
// the nameservers the registrar names, says so.
func gapLabel(m *store.DNSProviderMove, g store.DNSMoveGap) string {
	switch g.Side {
	case store.DNSMoveSource:
		return moveLabel(m.FromProviderKind, g.Provider, m.ToProviderKind)
	case store.DNSMoveDestination:
		return moveLabel(m.ToProviderKind, g.Provider, m.FromProviderKind)
	default:
		return "the nameservers the registrar names"
	}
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

// stalledWords is what a stalled move's alert says, in English for channels:
// the fact, what it means, and the button in Traffic path that acts (A9). The
// panel words it from the variant.
func stalledWords(domain, to, waitingOn string) (title, detail string) {
	switch waitingOn {
	case publish.WaitingNameservers:
		return domain + " waits for its nameservers to point at " + to,
			"Every record is ready at " + to + ", and the registrar still points at the old provider. Copy nameservers in Traffic path and set them at the registrar, or cancel the move."
	case publish.WaitingDNSSEC:
		return domain + " waits for DNSSEC to be turned off before it moves to " + to,
			"Switching nameservers while DNSSEC is on would make the domain fail. Turn off DNSSEC in Traffic path, or cancel the move."
	case publish.WaitingDelegation:
		return "Public DNS can't confirm " + domain + "'s nameservers for its move to " + to,
			"Public DNS mixes the providers, points at neither, or names no zone, so the move can't go on. Copy nameservers in Traffic path and set them at the registrar."
	case publish.WaitingCantRead:
		return "This server can't read public DNS for " + domain + "'s move to " + to,
			"Public DNS or DNSSEC couldn't be confirmed from this server, so the move waits. It goes on once this server can read public DNS again."
	case publish.WaitingPropagation:
		return "Public DNS still serves " + domain + "'s old nameservers for its move to " + to,
			"Resolvers kept the old delegation past its longest TTL, so some visitors still go to the provider they cached. The move goes on as they catch up."
	case publish.WaitingReturn:
		return "Public DNS still serves " + to + "'s nameservers as " + domain + " returns",
			"Resolvers kept " + to + "'s delegation past its longest TTL after the registrar switched back, so some visitors still go there. The move goes on as they catch up."
	case publish.WaitingDestination:
		return to + " doesn't hold every record " + domain + " needs to move",
			"The move goes on once " + to + " holds a live record for each serving server. Open DNS connections from Traffic path if " + to + " can't be read, or cancel the move."
	case publish.WaitingServing:
		return "No server serves " + domain + ", so its move to " + to + " waits",
			"The move goes on once a healthy server serves the domain, or cancel the move in Traffic path."
	case publish.WaitingFinish:
		return domain + " is ready to finish its move to " + to,
			"Visitors go to " + to + ", and old caches have expired. Finish move in Traffic path deletes the old provider's records."
	case publish.WaitingFinishCleanup:
		return domain + "'s move to " + to + " didn't finish cleaning up",
			"Records at the old provider are left. Finish move in Traffic path removes them."
	case publish.WaitingCancelCleanup:
		return domain + "'s cancelled move to " + to + " didn't finish cleaning up",
			"Records at " + to + " are left. Cancel move in Traffic path removes them."
	case publish.WaitingRelease:
		return "Releasing " + domain + "'s DNS management didn't finish",
			"Dockwell still holds its records at both providers, and route edits wait. Release DNS management in Traffic path completes it."
	default:
		return domain + "'s move to " + to + " waits", "Traffic path shows what it waits on."
	}
}

// gapWords is what a provider gap's alert says, in English for channels: the
// fact, what it means, and the fix for that kind of failure (A9).
func gapWords(domain, provider string, g store.DNSMoveGap, server string) (title, detail string) {
	who := server
	if who == "" {
		who = g.Address
	}
	switch {
	case g.Side == store.DNSMoveOther:
		title = "Public DNS sends " + domain + "'s visitors to nameservers that don't answer for it"
	case g.Full:
		title = provider + " doesn't answer for " + domain
	case who != "":
		title = provider + " doesn't answer for " + domain + " on " + who
	default:
		title = "One of " + provider + "'s nameservers doesn't answer for " + domain
	}
	what, fix := "doesn't answer", "Visitors go to its other nameservers or wait until it answers again."
	switch publish.DetailCodeFromString(g.Code) {
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_AUTH_DNS_ERROR:
		what = "answers with an error"
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_AUTH_NOT_AUTHORITATIVE:
		what = "doesn't answer authoritatively"
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_AUTH_NO_RECORDS:
		what, fix = "has no "+g.RecordType+" record", "Check the records at "+provider+"."
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_AUTH_MISSING_ADDRESS:
		what, fix = "lacks "+g.Address, "Check the records at "+provider+"."
	default:
	}
	switch {
	case g.Side == store.DNSMoveOther:
		fix = "Copy nameservers in Traffic path and set them at the registrar."
	case g.Full && fix == "Visitors go to its other nameservers or wait until it answers again.":
		fix = "Visitors sent there get no answer until " + provider + " answers again, or the registrar points elsewhere."
	}
	detail = g.Nameserver + " " + what + " for " + domain + ", so visitors public DNS sends there may not reach it. " + fix
	return title, detail
}
