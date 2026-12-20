# 0145. Servers that join fleet ingress

- Status: Proposed
- Date: 2026-12-19
- Revised: 2026-12-19, after review round 1, by the lead's decision: narrowed to joins, which only add. Servers that are never ingress, and a serving replacement before a server leaves, move to a later record with the review's findings as its requirements. Domains behind a Hetzner load balancer or floating address are left out of joins. A server's challenge answering needs positive evidence, read as the change commits. Preflight checks the restore hold and refuses anything but a join's own steps. Requested domains resolve within the caller's projects first.
- Revised: 2026-12-19, after the narrow re-check, by the lead's decision: joins take main's key approval unchanged, and the key-approval redesign moves to a later record of its own, with the re-check's findings as its requirements. The join-only steps are enforced on the combined plan and the commit's planning again; each domain's answer carries its environment, so a scoped caller's response keeps it; a server waiting for its key gets no records to copy.
- Amends [ADR 0120](0120-fleet-ingress.md) (its deferred "A server that joins") and [ADR 0144](0144-trace-a-request-computed-and-the-ingress-tab.md) (the Ingress tab's **Add ingress server**).
- Builds on [ADR 0088](0088-certificates-by-dns-01-and-wildcard-domains.md), [ADR 0125](0125-hetzner-provisioning-and-fleet-entry.md), [ADR 0136](0136-provider-neutral-dns-and-hetzner-dns.md), [ADR 0138](0138-moving-a-live-fleet-domain-between-dns-providers.md) and [ADR 0143](0143-fleet-domains-at-any-dns-provider.md).

## Context

A fleet domain is served by every server its plan chose (ADR 0120). `PlanFleetDomain` (`internal/control/domains/fleet.go`) takes every connected server, and keeps one that's down or waiting for its agent in `RouteFleet.awaiting`, which `domains.Returns` (`internal/control/domains/returns.go`) adds once it's back. A server that joins the fleet afterwards is in no awaited list, so it serves none of the domains already planned until someone plans each again.

ADR 0144 moved servers that join, and servers that are never ingress, to this record, with the requirements two rounds of review found. Review of this record's drafts found highs on the removal side and then twice on a new way to approve certificate keys. So this record decides joins alone, which only add a server where it isn't, with main's key approval as it is. The removal side and the key-approval redesign each go to a later record (Out of scope).

What main has at `1d5a1716b`, for what this record needs:

| Requirement | What main does | Decided in |
| --- | --- | --- |
| A join's keys go as main sends any plan's | A route proven by DNS, which every fleet route is (`revision.go:4451`), gets a first key's access step from `keyFor` (`internal/revision/certificates.go`) for a server with no confirmed pair, except a server added to a route that already keeps owner DNS, which waits (`revision.go:4468`). | Section 1 |
| Owner-kept joins need challenges answered, at offer and at apply | `PlanFleetDomain` filters on `AnswersChallenges`. For a server added offline, `canAddChallengeServer` (`internal/revision/certificates.go`) allows it when its last report doesn't say (`!known || supported`). | Section 2 |
| Guarded refusals are found per domain before the change is built | `PlanWithCertificates` (`internal/control/publish/publisher.go`) returns on the first route that refuses, so one domain's `ErrUnsure` or record Dockwell didn't make aborts every other's plan. The restore hold is checked only as a step applies (`dnsproviders.CheckWrites`, `apply.go`). | Section 2 |
| A join changes nothing it didn't ask to | `Propose` plans again from the edits (`revision.go:1796`), and so does the commit (`commitOwned`), so what a preflight saw isn't what's committed unless it's checked again. | Section 2 |
| A scoped caller's answer is narrowed, not dropped | The scope interceptor keeps a response element only by an ID or scope it recognises (`elementIDs`, `internal/control/authapi/scope.go`), and drops one it can't place. | Section 3 |

ADR 0144's other requirements (placement checked against a host's settings at commit, a replacement first per family, the join ticket's column, the departure off the private network) are about servers leaving or kept off routes, and go with that side.

#1258, closed by #1279 and #1281, puts every Cloudflare and Hetzner write through one ownership guard: full record identity (`ownsLive`, `internal/control/publish/ownership.go`), a lease per record set and a fenced handover (`fleet_lease.go`), write intents (`write_intent.go`) and the restore hold. The four guarded providers have had these since ADR 0143. A new fleet record is held, written nowhere, until the record keeper sees its server serve the domain (ADR 0120), and then written under those guards.

## Decision

### 1. Keys: as main sends them

A join adds a server to a fleet domain's routes, and its certificate key goes exactly as it does for any plan that adds a server to that route today. A join never delivers a key a plain fleet plan wouldn't, and asks for nothing new.

**Every fleet route is proven by DNS** (`revision.go:4451`): the control plane gets one certificate and gives every ingress its key (`certificate.FleetHolder`, ADR 0120). Delivery sends a server a holder's key only for a pair an admin confirmed (`deliver.go:63`). So, by the domain's DNS:

- **Records Dockwell keeps** (Cloudflare, proxied or not, Hetzner, RFC 2136, deSEC, DigitalOcean, Route 53), and **records Dockwell doesn't keep** (`fleet_records_by_hand`), whose certificate is still proven through a connected zone. For a server with no confirmed pair for the domain's holder, `keyFor` puts the key's access step in the plan (`AccessCertificateKey`).
  - Only an install admin may apply a plan with that step (`installWide`, `internal/revision/roles.go:649`, checked in `reachedOnServers`).
  - The admin applies it with a passkey proof for `StepUpApplyRootChange`, for which the session's cover may stand in (`internal/control/changes/changes.go:851`, ADR 0075).
  - The pairs are confirmed as the engine takes the change (`revision.ConfirmKeys`, `changes.go:878`).
  - A server with a confirmed pair already, as one that served the domain before, has no such step, and the plan is a developer's to apply.
- **Records you keep** (`RouteFleet.owner_dns`): a server added to a route that keeps owner DNS already gets no access step (`revision.go:4468`).
  - It's put on the route and waits for its key, serving nothing for the domain (`OwnerDnsServer.waiting_for_key`, `internal/control/fleetingress/owner_dns.go:144`).
  - An install admin sends it with ADR 0143's **Send web-3 the certificate** (`PlanFleetDomainRequest.send_certificate`, a change whose only step is that delivery, `revision.go:4082`), under the same step-up.
  - A developer may apply such a join.

**By role:**

- **An install admin's join** is one change. They apply it with the passkey the key steps ask for, as above. On owner-kept domains, the servers they add wait for **Send web-3 the certificate**, as main has it.
- **A developer's join** is one change too. If it adds a server to any domain whose records Dockwell keeps or doesn't keep, and the server has no confirmed pair there, an install admin applies it, as main has any such plan. The response marks those domains (`IngressJoinDomain.sends_key`). The plan sheet then says "An install admin applies this, as it sends web-4 certificate keys." and offers **Add to the 2 others**, which plans again without them. Owner-kept domains never send a key in a join, so they're always the developer's to apply.

### 2. A server that joins: the offer and the plan

**Never on its own.** Nothing adds a server to a fleet route because it joined. `Returns` stays for the servers a plan said it would wait for.

**The offer.** A server is offered for a fleet domain, to a caller who may plan that domain (section 3), when all of these hold:

- it's connected, and its agent balances fleet routes with fleet addresses;
- it isn't cordoned or draining, and isn't being removed;
- it's on none of the domain's routes, and in none of their awaited lists;
- it reaches each route's replicas, by the private network or by running one, as `awaitedReason` asks;
- on an owner-kept domain, its agent says, in its Hello on this connection, that it answers challenges;
- the domain has no Hetzner Cloud entry (below).

The offer is computed when read, from the store and the fleet's live state, and stores nothing. `ListIngress` lists an offered server as a row with `INGRESS_STATE_NOT_INGRESS` and `IngressServer.offered`, the number of domains it's offered for, counted over the caller's domains alone.

**The plan.** `DomainService.PlanIngressJoin` takes a server and, optionally, which of its offered domains to add, all of them by default. It returns one change, "Add web-4 to 6 domains", and a line per domain:

1. **Requested domains resolve first.** Each is looked up among the fleet domains of the projects the caller may plan, before anything else is read. A domain that doesn't exist and one the caller can't plan refuse the request alike: "There's no fleet domain shop.example.net you can plan. Pick one Dockwell offers." `PlanIngressJoin` isn't in `requestBound` (`scope.go`), which binds by a request's first domain alone; the handler narrows by the caller's grants, a token's scope included.
2. **Each domain is planned on its own first.** `Engine.Preflight` plans that domain's edits (the server added to each route, as `returning` builds them) through the full planner and publisher, in a read transaction that stores nothing, and then:
   - **checks the restore hold** for the domain's provider, `CheckWrites` for Cloudflare and Hetzner and `dns_guarded_held` for the guarded four, which planning alone doesn't;
   - **checks the steps are a join's own** (below);
   - **leaves the domain out** with the refusal's own words if either fails, or if planning refuses, and goes on with the others. So a guarded provider's refusal, an `unsure` record, a record Dockwell didn't make or a hold costs that domain alone.
3. **Then one change** holds every domain that passed. Its plan is checked again for a join's own steps. A plan that isn't is discarded, and the handler preflights again and proposes once more without the domains that now refuse. A second failure is the plan's error.
4. **At commit,** the commit plans again (`commitOwned`), and, in the commit transaction:
   - the plan's steps are checked once more to be a join's own, and any other refuses the change: "Adding web-4 would now change more than its own records at example.com, so nothing changed. Plan it again." The plan marks itself a join (`Plan.Join`, kept in the plan as `keepUnplaced` is), so the commit knows to check;
   - each server it adds isn't cordoned, no other change applying drains it, and it isn't being removed;
   - on an owner-kept route, there's positive evidence it answers challenges: its connected agent's Hello says so, or, offline, its last stored report says so (`ChallengeSupport` known and supported), read in the transaction. A report that doesn't say refuses: "Dockwell can't tell whether web-4 answers certificate checks, so it isn't added to example.com. Bring web-4 back, then plan again." `canAddChallengeServer` changes the same way for every plan, undo and direct edits included.
5. **Applying writes no record at a provider.** The new server's records are held until the record keeper sees it serve, then written under #1258's guard or `Guarded`'s.

**A join's own steps,** the only ones its plan may hold:

- the route's update on each server it's on, and its addition on the new server;
- creates of the new server's own records, held until it serves ("once the server serves" in the step);
- challenge pushes to the new server (ADR 0143 section 5);
- a first key's access step for the new server, under section 1.

Anything else leaves the domain out at preflight, and refuses the change after it: a takeover, a replacement or deletion of any record, a TTL change, a receipt given to another server, a rule, a proof that changes, any step on another server's records. "Adding web-4 to example.com would change more than its own records, so it isn't added. Plan example.com on its own."

**DNS kinds in a join plan:**

| Domain's DNS | In a join | What the plan says, beyond the domain's line |
| --- | --- | --- |
| Cloudflare, DNS-only | Added. Its A and AAAA are held receipts until it serves, then written by the keeper under the record set's lease and the ownership guard. Key: section 1. | "web-4's records are written once it serves example.com with its certificate." |
| Cloudflare, proxied | Added, its records proxied as the domain's are. | As above. |
| Cloudflare, while a move leaves the proxy for DNS-only records | Left out, as `Returns` leaves a returning server out then (ADR 0138, B12). | "example.com is moving off Cloudflare's proxy, so web-4 isn't added to it. Add it once the move finishes." |
| Hetzner DNS | Added, as Cloudflare DNS-only. | As above. |
| RFC 2136, deSEC, DigitalOcean, Route 53 | Added. The keeper's guarded create, with its marker or the `unsure` hold, when it serves. | The TTL floor's note where it's above 60 s; "Dockwell hasn't confirmed the token can update AAAA records at example.com" where a scope is unknown. |
| A guarded zone with an `unsure` record at the name | Left out by preflight. | The refusal's words: "Dockwell can't tell whether it made the A record for 192.0.2.11 at example.com..." |
| Any provider, held after a restore | Left out by preflight's hold check. | "DNS changes at deSEC are paused after the restore, so web-4 isn't added to example.com. Resume DNS work, then add it." |
| Any provider, while an ADR 0138 move is active | Left out. | "example.com is moving to Hetzner DNS, so web-4 isn't added to it. Add it once the move finishes." |
| You keep the records | Added on positive evidence that its agent answers challenges, at offer and at commit. It waits for any open HTTP-01 try first (ADR 0143 section 5), and for its key (section 1). | "web-4 waits for example.com's certificate. Once an install admin sends it, Traffic path gives the record to add." No records to copy yet. |
| Records Dockwell doesn't keep (`fleet_records_by_hand`) | Added. Key: section 1. | "Point example.com at 203.0.113.13 too." with **Copy**. |
| A Hetzner load balancer or floating IPv4 (ADR 0125), in any state | Left out of the offer and the plan. | "example.com is served through a Hetzner load balancer, so a server can't be added to it here." |

**No records to copy for a server waiting for its key.** Main already leaves a waiting server's addresses out of the records Traffic path gives to set (`owner_dns.go:354`). A join's plan, the Ingress tab and the add-server sheet do the same: they say the server waits, and the records come once it has its key. The automatic return's note changes the same way. `Returns` notes a returning owner-kept server with "Add 203.0.113.12 to example.com's DNS" (`ownerJoin`, from `returns.go:231`). For a server with no confirmed pair it says instead: "web-3 is back, and waits for example.com's certificate. Send it from Traffic path." That links to Traffic path's **Send web-3 the certificate**.

**Why Hetzner entries are left out.** An entry refuses any change of its route's servers (`checkEntryRoute`, `internal/control/publish/cloud.go`). A load balancer can own a domain's AAAA as well as its A, and a target is attached by the entry's own loop (`syncTargets`, `internal/control/provision/entry.go`), apart from the route's servers that `Targets` reads. Adding a server to such a domain is ADR 0125's to decide, or a later record's.

Wildcard fleet routes are always provider-kept (ADR 0143 section 1), so they follow their provider's row.

### 3. Who may plan it, and what each sees

- **A developer** may plan a join for the fleet domains of projects where they're a developer, as `PlanFleetDomain` is theirs (ADR 0120). Domains of projects they can't plan aren't offered to them, named or counted. Who applies it is section 1's.
- **An install admin** may plan it for every fleet domain.
- **A mixed plan** is never split across people. Each person's plan holds only what they may plan. What only an admin may apply is marked, with the way to plan the rest alone (section 1).
- **Each domain's line** in the response is an `IngressJoinDomain` carrying the domain's `environment_id`, so the scope interceptor narrows it as it narrows any element with one (`elementIDs`, `scope.go`). A token scoped to one project gets that project's lines, not an empty list.

### 4. Where it shows

- **The Ingress tab.** **Add ingress server** in its header (`design/mocks/Ingress.dc.html`) opens a picker of offered servers, each with "can serve 6 domains", and picking one opens the plan. An offered server's row reads "Not ingress", with "Can serve 6" in its domains column and **Add to 6 domains** as its need (`INGRESS_NEED_KIND_ADD`). An owner-kept server waiting for its key keeps ADR 0144's **Send certificate** need. The plan sheet lists each domain on one line: added, added and sending a key, or left out with its reason. Shown to anyone who can read a domain it's offered for; the action is for those who may plan it.
- **The add-server sheet.** Once the new server connects, its last step shows "web-4 can serve 6 domains" with **Add to 6 domains**, where the caller may plan any. It has no other text.
- **Traffic path.** An offered server isn't shown: it isn't on the path. A waiting one is, with its key need, as main has it.
- **The CLI.** `dockwell domains add-ingress srv_… [--domains …]`.

**Activity and alerts for an offer that sits.** An offer isn't a fault: every domain serves as it did, and the person may have joined the server for something else. So nothing is said of it beyond the Ingress tab's row and the add-server sheet. The join is already in Activity (`server.join`), and a join plan, applied or not, is a change on the timeline as any is.

### 5. Numbers

Fields added to existing messages, and values added to existing enums, take 800 to 809 in every proto file. They're free on main at `1d5a1716b` and on every open `t3/` branch, and they avoid ADR 0144's 790 to 799. New messages number from 1. `IngressServer`, `IngressState` and `IngressNeedKind` come from ADR 0144's slice 2, so they count as existing.

- `domain.proto`: `IngressServer.offered` 800, `INGRESS_STATE_NOT_INGRESS` 800, `INGRESS_NEED_KIND_ADD` 800.
- `domain.proto`: `DomainService.PlanIngressJoin`, with `PlanIngressJoinRequest` (`server_id` 1, `domains` 2, `summary` 3) and `PlanIngressJoinResponse` (`change` 1, `domains` 2, each an `IngressJoinDomain` with `domain` 1, `environment_id` 2, `added` 3, `sends_key` 4 and `message` 5).
- No agent proto. No migration: `Plan.Join` is kept in the plan, which is stored already.
- Roles: `DomainService.PlanIngressJoin plan developer developer project` in `internal/control/testdata/roles.txt`, as `PlanFleetDomain` is, and in `web/src/features/auth/methods.ts`.

### 6. Slice

One slice, as everything in it serves one action:

- the offer in `ListIngress`;
- `PlanIngressJoin` with requested domains resolved first, per-domain preflight with the hold check and the join-only steps, the combined plan's check and the retry;
- the commit's checks, with `Plan.Join` and positive challenge evidence;
- the DNS kinds' rules, Hetzner entries left out;
- the waiting server's notes, the automatic return's included;
- each domain's line with its environment and whether it sends a key;
- the Ingress tab's **Add ingress server**, offered rows and needs, and the add-server sheet's last step;
- the CLI.

Packages: `internal/control/domains` (`join.go`, `ingress.go`, `returns.go`), `internal/revision` (`Preflight`, the join check at commit, `canAddChallengeServer`), `internal/control/publish`, the panel's `features/domains` and `features/servers`, `internal/cli`.

Tests:

- a developer of one project is offered and plans only that project's domains;
- a requested domain of another project and one that doesn't exist get the same refusal, and nothing is read for either;
- through the scope interceptor, a token scoped to one project gets its project's domain lines, and none of another's;
- key steps:
  - a developer's join to a Cloudflare domain where the server has no confirmed pair carries the key step, marks the domain `sends_key`, and only an install admin may apply it;
  - the same join to an owner-kept domain carries no key step, a developer applies it, and the server waits;
  - a server with a confirmed pair joins without a key step;
  - no join delivers a key a `PlanFleetDomain` adding the same server wouldn't;
- each row of section 2's table, against each provider's fake: added, or left out with its words;
- one domain's `ErrUnsure` leaves the five others in the plan;
- a domain held after a restore is left out at plan, not at apply;
- the join-only check:
  - at preflight, a domain whose plan would take on, replace or delete a record, change a TTL or give a receipt to another server is left out;
  - after `Propose`, a combined plan that gained such a step is discarded, and the retry runs;
  - at commit, a plan that gains one between apply's start and its commit refuses, and nothing changes;
- an owner-kept domain is refused at commit when the server's agent went away with no stored report, and when its report says it doesn't answer;
- no copyable records for an owner-kept server waiting for its key, in the plan, the Ingress tab or a return's note;
- a domain with a Hetzner entry, ready or not, is never offered or added;
- nothing is added by joining alone.

e2e: a new `web/e2e/fleet-ingress-join-flow.ts`, desktop and phone, with answers by hand as `fleet-ingress-tab-flow.ts` gives them:

- a fourth server joins, the add-server sheet offers it, and the Ingress tab shows it as Not ingress;
- **Add ingress server** plans "Add web-4 to 3 domains", with one left out for a move and one for a load balancer;
- the admin applies it with the passkey its key steps ask for;
- a developer's plan to a Cloudflare domain says an admin applies it, and **Add to the 2 others** plans the rest;
- a developer's join to an owner-kept domain leaves web-4 waiting with no records to copy, and **Send certificate** for the admin.

`make budgets`: the agent and the agent build are unchanged, as the slice doesn't touch the agent. The control plane's idle memory is unchanged within noise. The offer is computed only when `ListIngress` or the add-server sheet reads it, preflight only while a person plans, and nothing new runs on a timer.

### Out of scope, and where it goes

- **Approving certificate keys, for every plan that sends one,** a later record of its own: a key batch with its fingerprint (`Plan.key_batch`), a step-up that always asks for it (`STEP_UP_ACTION_SEND_CERTIFICATE_KEYS`), approvals saved in the transaction that admits the change, a holder's incarnation, and delivery that checks the certificate it sends. Review of this record's drafts found highs in it twice, which are that record's requirements:
  - **A recreated holder never inherits an approval.** A holder retired and made again under the same name starts its generation over (`held.Gen`, `internal/control/certificates/store.go`), and an approval must not pass to it. A renewal must stay told apart from a recreation.
  - **Route IDs are reused,** as a route removed and made again keeps its resource ID (`revision.go:2693`, `:2976`), and a shared holder can outlive one route through another. A grant binds to the route's ID and its creation revision after its last deletion, and delivery checks that a matching route is placed on that server now.
  - **Retired holders leave confirmations behind** (`manager.go:774-805`). A one-time conversion of main's confirmations uses current placement and issuance history, discards pairs with no current holder, and asks again where continuity can't be shown, tested against restored older snapshots.
  - **A new holder has no incarnation when it's planned,** and issuance replaces the whole `held` value (`manager.go:698`, `:1181`). The record allocates a proposed incarnation at plan, installs it at admission, keeps it across DNS-01, HTTP-01, a manual renewal and a rekey, and backfills fingerprints for what's issued now.
  - **Automatic returns** to DNS-01 fleet routes at Cloudflare and Hetzner, which can't approve their own first key (ADR 0143's hardening note), wait for an admin there.
- **Servers that are never ingress, and a serving replacement before any server leaves a fleet domain,** a later record. That's the setting on a server's host, its choice on the join ticket, planning it later, the departures it plans, and the check that keeps a domain served in each address family as a server leaves. Two rounds of review on ADR 0144 and one on this record's first draft found these, which are that record's requirements:
  - **Placement checks the host's settings inside the commit,** every resulting active fleet membership included, not only servers added: an uncordon that clears leaving markers (`cancelDepartures`, `internal/revision/drain.go`), and turning a one-server domain into a fleet domain, which keeps its server (`PlanFleetDomain`). Committing the setting rechecks every route the server is on, joins and other additions planned beside it included. Undo and draining are covered, as ADR 0144 listed.
  - **A replacement first, per address family, before placement stops the server.** The serving placement stays until a check under the record set's lease, reading the sibling's live record identity, and the DNS change both succeed. Today a commit writes the new placement (`PlaceRevision` in the commit transaction, `revision.go`) before any DNS step runs. It's checked at plan, at apply and when a departure completes.
  - **IPv6 needs its own evidence.** Where the control server has no IPv6, the keeper's IPv6 standing is the IPv4 look (`standingOf`, `internal/control/fleetingress/records.go`), so it can't show another server serves IPv6. That record requires independent IPv6 evidence for a replacement, and a rule for domains whose records Dockwell doesn't keep (`fleet_records_by_hand`), where it reads no records at all.
  - **A key approval is forgotten only at the server's actual departure,** after checking what else uses the holder there. Delivery replaces a server's whole set of certificates (`deliver.go`), and a shared holder serves several routes (`internal/resource/certificate`), so forgetting a pair when one route leaves can take another route's certificate.
  - **The host's projection carries the setting** wherever the host is read for the fleet (`internal/resource/host/host.go`), not only where it's planned.
  - **A join ticket's choice is durable,** in a column of its own, before the host exists (`CreateJoinToken`, `Hosts.Make`).
  - **A server off the private network leaves owner-kept domains at once,** as ADR 0143 section 6 says, the departure stated explicitly.
- **Adding a server to a domain behind a Hetzner load balancer or floating address:** ADR 0125's, or a later record's (section 2).
- **Joining automatically,** a per-domain or per-install setting that adds every server that joins: a later record, if owners ask for it, built on this record's offer.
- **Ingress pools by label** (`role:ingress`, the mock's "servers labelled"), **per-region pools, provider load balancers beyond ADR 0125, and geo steering** (F8).
- **Moves, release and cloud entries at guarded providers:** ADR 0143's later record.

### Open questions

- **A cordoned server is never offered.** ADR 0125 keeps cordoned servers out of an entry's targets, so this follows it. A cordon means "takes no new replica", though, and an owner might want a cordoned ingress-only server. Allowing it would be one line in the offer.
- **A developer's join that only an admin may apply** waits for one, as any such plan on main does. **Add to the 2 others** lets the developer go on without it. Whether the panel should also tell admins of a plan waiting for them is the key-approval record's to weigh.

## Alternatives considered

- **Deciding never-ingress and replacement-first here too,** as the first draft did. Review found highs on that side for the third round running: forgetting keys a shared holder still needs, a placement stopped before its replacement was proven, memberships changed by paths the check didn't see. Joins only add, and stand on their own; the removal side gets a record of its own.
- **A new way to approve keys for joins,** as the second and third drafts had: a batch, an always-asking step-up, a holder's incarnation. Review found highs in it twice, as approvals turned out to bind to route IDs and holders that main reuses. A join needs no more than main gives a plain fleet plan, so it takes that, and the redesign gets a record of its own for every plan that sends a key.
- **Adding a joining server automatically,** as `Returns` adds an awaited one. A join changes what DNS says and where keys go for domains whose owners didn't plan it, and on a DNS-only domain it publishes the server's address. The plan states it and is reviewed. `Returns` does what an earlier plan already said it would; a join has no such plan.
- **One change per domain,** as `Returns` makes. Six plans to review for one server is the friction this record removes. One plan with per-domain preflight keeps one refusal to its domain, and the change stays one reviewable unit.
- **Refusing a whole join when one domain refuses,** as `PlanWithCertificates` does today. One `unsure` record at deSEC would hold up five other domains at Cloudflare.
- **Checking a join's steps at preflight alone.** `Propose` and the commit each plan again, so a step that appeared in between would be committed unseen. The check runs at all three.
- **Taking a join's incidental steps along,** as planning a domain again would. A join that also takes on or replaces a record changes what the person didn't ask about; that domain is planned on its own, where the plan is about it.
- **Adding to a Hetzner entry's domain as to any other.** The entry refuses a change of its servers, owns records beyond the route's, and attaches targets on its own loop. Joining it needs its own design.
- **Allowing an owner-kept join when the server's capability isn't known,** as `canAddChallengeServer` does now. A server that can't answer would hold up the domain's certificate renewals; only a server known to answer is added.
- **Giving the records to set as soon as the server joins.** A server waiting for its key serves nothing, so an address put in DNS for it sends visitors nowhere. The records come once it has its key, as Traffic path already has them.
- **Filtering a join's response by the scope binding,** through `requestBound`. It binds by a request's first domain. Resolving every requested domain within the caller's projects first, alike for one that doesn't exist, and giving each line its environment for the interceptor, leaks nothing and drops nothing.
- **An alert or an Activity entry for an offer that sits.** It isn't a fault, and an alert that fires for a choice teaches people to ignore alerts. The offer shows where people decide: the Ingress tab and the add-server sheet.

## Consequences

- A server that joins serves existing fleet domains only after one reviewed plan adds it, offered as soon as it can serve them, with each domain that can't take it named and why.
- A join's certificate keys go exactly as a plain fleet plan's do on main: an admin's passkey for a first key at a domain whose records Dockwell keeps, and **Send web-3 the certificate** for an owner-kept one.
- A join changes nothing but the new server's own routes, records and challenges, checked at preflight, after proposing and at commit.
- Domains behind a Hetzner load balancer or floating address keep their servers as they are.
- Nothing yet keeps a server off fleet routes, proves a replacement before one leaves, or binds a key approval to one certificate's line: later records do.
- The agent, the agent build and the control plane's idle memory don't change. No migration.
