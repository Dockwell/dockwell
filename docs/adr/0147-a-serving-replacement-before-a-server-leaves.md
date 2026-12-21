# 0147. A serving replacement before a server leaves a fleet domain

- Status: Proposed
- Date: 2026-12-20
- Amends [ADR 0120](0120-fleet-ingress.md) (the record keeper's withdrawals), [ADR 0143](0143-fleet-domains-at-any-dns-provider.md) section 6 (a server leaving a domain whose records you keep, and **Stop serving now**) and [ADR 0090](0090-removing-a-server-and-marking-one-compromised.md) (removing a server that is still ingress).
- Builds on [ADR 0118](0118-a-small-scheduler-replicas-pools-cordon-and-drain.md), [ADR 0125](0125-hetzner-provisioning-and-fleet-entry.md), [ADR 0138](0138-moving-a-live-fleet-domain-between-dns-providers.md), [ADR 0144](0144-trace-a-request-computed-and-the-ingress-tab.md) and [ADR 0145](0145-servers-that-join-fleet-ingress.md), whose out-of-scope list holds this record's requirements.

## Context

A fleet domain is served by each server on its fleet routes (ADR 0120). ADR 0145 decided servers that join, which only add. It left the other side to this record: the check that keeps a domain served in each address family as a server leaves it. Review found highs on that side three times: a placement stopped before its replacement was proven, memberships changed by paths the check didn't see, and keys a shared holder still needed. So this record decides departures alone, and keeps the decision as small as what it must guarantee.

What main has at `2fa4bf745`:

- **Placement drops as the change commits.** `commitOwned` (`internal/revision/revision.go:6276`) writes each item's servers with `RevisionTx.PlaceRevision` in the commit transaction, before any step runs. The fleet keeper reads placement, so the leaving server is out of the route's ingress at once, its route is deleted on it, and the publisher deletes its records "after the route is gone from its server" (`planRoute`, `internal/control/publish/publisher.go:850`). Nothing checks first that another server serves the domain.
- **The record keeper counts what it doesn't know.** `Records.keep` (`internal/control/fleetingress/records.go`) withdraws a failing server's record unless no sibling is live, and a sibling counts as live with a published receipt and a standing that is healthy *or unknown*.
- **IPv6 standing is the IPv4 look** where the control server has no IPv6 (`Records.standingOf`, which maps `IPv6` to `IPv4` while `noIPv6`). It can't show that another server serves IPv6.
- **Domains whose records Dockwell doesn't keep** (the `fleet_records_by_hand` note, `internal/control/domains/fleet.go:440`) have no receipts and no reading of public DNS. Only domains whose records you keep (`RouteFleet.owner_dns`) are read (`OwnerDNS.Check`, `internal/control/fleetingress/owner_dns.go`).
- **Paths that drop a server from a route,** each on its own terms: `PlanFleetDomain`, any route edit through `Propose` and `Engine.Undo`, `Engine.DrainEdits` (`internal/revision/drain.go`, owner-kept routes only), `Engine.RemoveServer` and `removalEdit` (`internal/revision/removal.go`), **Stop serving now** (`ownerAction`, `internal/control/domains/owner_dns.go`) and the automatic end of an owner-kept departure (`Returns.stopDeparted`, `internal/control/domains/returns.go`).
- **Key confirmations** are forgotten only for servers that are gone (`forgetRemoved`, `internal/control/certificates/manager.go:1060`, calling `revision.ForgetKeys`). Delivery gives each server the whole set its placed routes want (`Manager.wants`, `deliver.go:79`).

The earlier findings, and where each is answered:

| Finding | Where it came from | Answered in |
| --- | --- | --- |
| A replacement first, per family, before placement stops the server; the keeper's hold-down and the publisher's record removal don't check for a sibling | ADR 0144 round 2, ADR 0145 round 1 | Sections 1 and 3 |
| IPv6 needs its own evidence | ADR 0145 round 1 | Section 2 |
| A rule for domains whose records Dockwell doesn't keep | ADR 0145 round 1 | Section 3 |
| Memberships changed by paths the check didn't see | ADR 0145 round 1 | Sections 1 and 4 |
| A key approval forgotten while a shared holder still needs it | ADR 0145 round 1 | Section 5 |
| A server off the private network leaves owner-kept domains at once, stated explicitly | ADR 0144 round 2 | Section 4 |

## Decision

### 1. A departure, and the one place placement drops

**The rule.** No change takes a server off a fleet route's placement unless, for each address family the server has a record or an address in DNS for, that family has *departed* (section 3). Three exceptions, each stated in the plan: a server that never served the domain (no record of it was ever published, and no look ever found it serving, as an awaited server or a join rolled back), a server marked compromised (section 4), and **Stop serving anyway**, with its outage stated (section 6).

**Planning turns a drop into a departure.** Where an edit takes a server off a fleet route, the planner keeps the server's placement and adds it to the route's leaving list instead (`RouteFleet.leaving`, `RouteFleetLeaving`, which main keeps for owner-kept routes and this record uses for every fleet route). The server keeps serving, and its records stay, until the departure completes. This runs in one function, `markDepartures` in `internal/revision/departure.go`, which the planner calls on every edit it plans, so `PlanFleetDomain`, a route edit through `Propose` or the CLI, `Undo` and the paths of section 4 all pass through it. A route the plan turns back into a one-server route (**Serve from one server**) marks every other server leaving, and turns back once they've all departed.

**The one place placement drops.** `Engine.placeItems` becomes the only caller of `RevisionTx.PlaceRevision`. The three call sites on main (`commitOwned`, `pulledNewer` at `revision.go:8097`, and `ssh.go:64`) call it. Before it writes, it calls `departuresHold`, which compares, in the commit transaction, each fleet route's new placement with its current one, and refuses the change for any server dropped without one of:

- a departure row in state `released` for each family that needs one (section 3), whose route revision and server match;
- the plan's own exception for it, read from the plan being committed (`Plan.Departs`, below): never served, compromised, or stopped anyway with an outage that is still the outage now.

The refusal gives the fact, the consequence and the fix: "web-2 still serves example.com over IPv6, and no other server is shown to, so nothing changed. Let web-2 leave first, or stop it anyway." Every path that changes placement, today's and any added later, commits through `placeItems`, so none can skip the check.

**How a test fails when a path bypasses it.**

- `TestOnlyPlaceItemsPlacesRevisions` parses `internal/revision` and fails on any call to `PlaceRevision` outside `placeItems`, as the test that only `internal/revision` calls `store.DB.Revise` does.
- `TestAnyDropWaitsForADeparture` proposes, through `Propose`, random edits of a fleet route's servers against a sibling whose standing is unknown, and fails if any commit drops a server with no released departure and no exception.
- `TestEveryWayAServerLeaves` has one row per path in section 4, driven through its own entry point, and checks what that row says: placement unchanged until the departure is released, refused, or dropped with its stated exception.

`Plan.Departs` is kept in the plan, as `Plan.Join` is: for each server the plan drops, its exception and, for **Stop serving anyway**, the outage it stated per family.

### 2. Evidence that another server serves, per family

A **replacement** for a leaving server, on one family of one domain, is another server of the same route that:

- isn't leaving the route, isn't being removed, and isn't marked compromised;
- has its record of that family in DNS (section 3 says how that's read for each kind of DNS);
- serves the domain on that family by evidence of that family: two looks in a row, known and healthy, as ADR 0120's "in" rule. A standing that is unknown never counts. `Records.keep` keeps counting unknown standing as live for its own withdrawals of failing servers, as that only takes out a server that already doesn't serve; a departure never borrows that count.

Two servers leaving at once can't stand in for each other, and two departures of one record set are decided one after the other under its lease (section 3), so the second sees what the first withdrew.

**IPv6 needs its own evidence.** A departure reads `Records.Evidence(server, domain, family)`, which, unlike `standingOf`, never maps IPv6 to IPv4: where the control server has no IPv6, a server's IPv6 evidence is unknown.

- **The control server reaches IPv6:** its own looks over IPv6, as main's.
- **It doesn't:** a look over IPv6 by another connected server of the fleet that has a global IPv6 address of its own, the leaving server first, then any other on the route (slice 3). The control plane asks its agent for one HTTPS GET with the domain's name to the replacement's IPv6 address, judged as the control plane judges its own looks (the domain's certificate, an answer from each route, not 502, 503 or 504, no `Dockwell-No-Site`). Two in a row count. This is only a departure's evidence: the keeper's own records keep following the IPv4 look, as ADR 0120 and ADR 0143 have them.
- **No server can look** (slice 3 not shipped, no agent that can, or every look fails to connect): the IPv6 family waits, and says so: "Dockwell can't check IPv6 from here, so it can't show another server serves example.com over IPv6." **Stop serving anyway** is the way past it, with the outage stated (section 6).

**Families with nothing to replace.** A family the leaving server has no address in, or whose record of it isn't in DNS (its receipt `withdrawn`, not `withdrawing`, or held and never written; for kinds without receipts, its address absent from a conclusive reading), needs no replacement: taking it off changes nothing visitors reach on that family.

**A family no other server has.** Where no other server of the route has an address of the family, as when only the leaving server has IPv6, there is no replacement to find. The family waits, and **Stop serving anyway** says "No other server of example.com has an IPv6 address, so visitors on IPv6 alone can't reach it."

### 3. How a departure runs

**For records Dockwell keeps** (every guarded provider, Cloudflare proxied or not, Hetzner DNS), the departure is the record keeper's, on its 5 s loop, per family, in `Records.depart` (`internal/control/fleetingress/departure.go`):

1. **Marked.** The change that marks the server leaving commits. Its placement and records stay, and it serves on.
2. **Proven and withdrawn, under one lease.** Holding the record set's lease (`dns_rrset_leases` for the guarded four through `Guarded`, `withFleetRecord` in `fleet_lease.go` for Cloudflare and Hetzner), the keeper:
   1. reads the set's receipts again;
   2. reads the set live and checks a replacement's record by its full identity against its published receipt (`ownsLive`, `internal/control/publish/ownership.go`);
   3. checks the replacement's evidence for the family (section 2);
   4. withdraws the leaving server's record (the DNS change), and, in the transaction that commits the receipt as `withdrawn` and checks the lease's generation, writes the departure row (`fleet_departures`, migration 0097: route, route revision, server, family, the replacement's record, the TTL, `withdrawn` and when).
   A holder fenced out of its commit writes no row; the next loop starts over. If any step fails, the record stays and the family waits.
3. **Waits the record's TTL,** at least 60 s, or the provider's floor where it's higher, as deSEC's or a guarded zone's, so cached answers end. Meanwhile:
   - the keeper's put-back path (`back`) skips a record a departure withdrew, so health doesn't bring it back;
   - if no replacement serves the family any more, the keeper puts the leaving server's record back under the lease, as the server still serves, deletes the row, and the family waits again.
   Once the TTL has passed, the row is `released`.
4. **Completes.** `domains.Departures` (`internal/control/domains/departures.go`, which takes over `Returns.stopDeparted` and runs on the same ticks) proposes a change of its own that drops the server and its leaving entry, based on the route revision the rows name. `departuresHold` checks it at commit (section 1), and checks again, in the transaction, that each replacement's receipt is still published, and that each replacement's evidence still holds, through the keeper (`Engine.SetFleetEvidence`, as `SetOwnerDNSIngress` is set). The publisher's plan then deletes the departed server's receipts, as main's does for what a route no longer publishes, its records being out of DNS already.

**For records you keep** (`owner_dns`), main's departure stays, with one more condition: a conclusive reading (ADR 0143 section 6, `DelegationReader`, `owner_dns_addresses`) in which the leaving address has been absent for its wait **and** a replacement's address of that family is seen, with the replacement's evidence (section 2). Dockwell writes nothing here, so there's no lease; the conclusive reading stands in for the live identity. `OwnerDNS.Check` writes the departure row as `released` when both hold.

**For records Dockwell doesn't keep** (by hand), there are no receipts, so the departure reads public DNS as it does for owner-kept domains, the same reader and the same rule, from the moment a server is marked leaving until the departure ends, and not otherwise. With no history for an address, main's rule for one stands: the server keeps serving until its agent is connected and its current addresses are known to be absent. A note in place of an owner's confirmation was weighed (Alternatives); a reading proves what a confirmation only asserts, and **Stop serving anyway** is still there for an owner who knows better.

**A domain with a Hetzner Cloud entry** (ADR 0125): a family the entry owns follows the entry's target rules, which already keep one healthy target and refuse an ordinary removal of the last with no fallback. A family it doesn't own, as AAAA beside a floating IPv4, follows this record.

**Cancelled.** An uncordon of the server (`cancelDepartures`, now for every fleet route), or a plan that takes it back onto the route, drops its leaving entry; the keeper puts back what the departure withdrew, as health allows, and deletes the rows.

### 4. Every path a server leaves by

From `git grep` of placement and departure writes on main:

| Path | On main | Under this record | What the operator sees |
| --- | --- | --- | --- |
| Plan the domain again without it, or **Serve from one server** (`PlanFleetDomain`) | Placement drops at commit | Marked leaving; departs as section 3 | The plan: "web-2 leaves example.com once another server is shown to serve it over IPv4 and IPv6. Its records come out first." |
| A route edit through `Propose` or the CLI, and `Undo` | Placement drops at commit, `Undo` restoring saved placements | Marked leaving by `markDepartures`; departs | As above |
| Rollback of a change that added a server, as a join | The added server goes | Never served, so no departure | Nothing new |
| Cordon (`Engine.Cordon`) | No route change; uncordon cancels owner-kept departures | No departure; uncordon cancels every departure of the server | Uncordon's plan: "web-2 stays on example.com." |
| Drain, on the private network (`DrainEdits`) | Owner-kept routes mark it leaving; provider-kept routes keep it, serving through the private network | Unchanged: owner-kept routes depart as section 3, provider-kept ones keep it | As main |
| Drain, off the private network | Owner-kept routes drop it at once, refused only for the last ingress; provider-kept ones keep it, and it stops serving as its replicas go | **Can't wait,** as it stops serving once drained, for every kind of DNS. Refused at plan and at commit unless each family has a replacement now, or **Stop serving anyway** with its outage. This is ADR 0143 section 6's departure at once, stated | "web-3 isn't on the private network, so it stops serving example.com once drained. No other server serves it over IPv6 yet." **Stop serving anyway** |
| Remove (`RemoveServer`), and evacuation before a cloud delete (ADR 0125, `provision/removal.go`) | Placement drops at commit, as the route is let go of or stopped | Refused at plan while the server hasn't departed a fleet route it serves or has a record on. The sheet offers **Leave fleet domains**, one change that marks it leaving every such route, and plans the removal once they've departed. Entry targets follow ADR 0125 | "web-2 still serves 3 fleet domains. It leaves them first, once another server serves each." **Leave fleet domains** |
| **Stop serving now** (`stop_leaving`) | Owner-kept routes only; drops at once, its outage stated | **Stop serving anyway,** for every fleet domain (section 6) | Its plan states the outage per family |
| A departure that completes (`Returns.stopDeparted`) | Owner-kept, after the DNS wait | `domains.Departures`, every kind (section 3) | A change on the timeline: "Stop serving example.com on web-2" |
| Marked compromised (`RemoveServer` with `compromised`) | Revoked as the change commits | **Never waits.** It's revoked at commit, as ADR 0090 has it, and its records of every fleet domain come out at once, the last of a family too, as `WithdrawCompromised` does for an entry's fallback, with its critical alert | The plan lists each domain left with no server on a family: "example.com has no other server on IPv6. Visitors on IPv6 get no answer until one serves it." |
| Failover: the keeper withdrawing a failing server (`Records.keep`), a returning server not yet admitted (`hub.Admissions`), an entry's targets, lost-replica recovery and database failover (ADR 0137) | No placement change; the keeper never takes the last record of a type | Not a departure: the server already doesn't serve, and nothing leaves a route. Two changes: `back` skips a departure's record, and a departure never counts unknown standing | As main |
| Deleting a route or the domain, and a DNS provider move (ADR 0138) | The domain stops being served, or moves | Not a departure: no one is meant to serve it, or every server stays | As main |

### 5. Keys and receipts when a server leaves

- **No confirmation is forgotten by a departure.** A pair stays in `certificates.confirmed` until the server is gone (`forgetRemoved`), as main has it. So a shared holder, a wildcard or a fleet holder that another route on the same server uses, keeps its confirmation, and a server that comes back to the route needs no new approval.
- **Delivery follows placement.** The leaving server keeps its keys while it serves, until the departure completes. Then `Manager.wants` no longer lists the departed route's holder for it, unless another route placed on it still wants that holder, and delivery's next whole set leaves out only what nothing there wants.
- **No re-key or revocation** for an ordinary departure: the server is trusted. Removal and compromise keep ADR 0088's re-key and revocation.
- **DNS receipts.** A departure's receipt stays `withdrawn`, with its row, until the completion's plan deletes it. Guarded markers and write intents follow that delete as any does. A cancelled departure puts the record back under the lease.
- **Owner-kept addresses** (`owner_dns_addresses`) of a departed server stay, so Traffic path can still say Stale if DNS points at it again.
- **Departure rows** are deleted in the completion's commit, or when the departure is cancelled.

The key-approval redesign stays its own record (Out of scope).

### 6. What a person sees

**The plan.** A plan that marks a server leaving says, on one line per domain, when it goes: "web-2 leaves example.com once another server is shown to serve it over IPv4 and IPv6. Its records come out first." Where a family has no replacement now: "No other server serves example.com over IPv6 yet, so web-2 keeps serving it." The plan still marks it, as a waiting departure changes nothing visitors reach.

**The Ingress tab.** The server's state is Leaving, now for every kind of DNS, with each domain's line: "Leaving at 14:32", "Waits for IPv6", or "Waits for a server". Its need, by the first that applies:

- **Add web-4 to example.com,** where a server is offered for the domain (ADR 0145), which plans that join;
- **Add server,** where none is, which opens the add-server sheet;
- **Stop serving anyway,** where no server can be added, as a family no other server has.

**Stop serving anyway** is also in the row's menu wherever the server waits.

**Traffic path.** The leaving server's row shows its state per family: "Waits until another server serves IPv6", "Out of DNS · stops at 14:32". A callout on the domain while a departure waits: "web-2 waits to leave" and "No other server serves example.com over IPv6 yet.", with the same need as its action. Its records step marks a departure's record "Out for web-2's departure".

**Stop serving anyway** plans a change that drops the server now, whatever its departure has done. It keeps main's limit, at least one server for the domain, and its plan states the outage per family, by what's true:

- "Visitors DNS still sends to 203.0.113.12 get no answer for up to 60 s.";
- "No other server is shown to serve example.com over IPv6. Visitors on IPv6 may get no answer.";
- "DNS still sends visitors to 203.0.113.12, so they get no answer there." for records you keep or don't keep.

At commit, the outage is read again, and a plan whose outage has grown is refused: "Stopping web-2 now also leaves example.com with no server on IPv4, so nothing changed. Plan it again."

**The CLI.** `dockwell domains departures` lists departures. `dockwell domains leave srv_… [--domains …]` plans **Leave fleet domains**. `dockwell domains plan-fleet example.com --stop-leaving srv_…` plans **Stop serving anyway**.

Every line keeps `design/system/README.md`'s text budget: a callout is a title and one short sentence, a row's line is a state, and an error gives the fact, the consequence and the fix.

### 7. Numbers

Fields added to existing messages, and values added to existing enums, take 820 to 829 in every proto file. They're free on main at `2fa4bf745` and on every open `t3/` branch; 780 to 819 are ADR 0143 to 0146's. New messages and enums number from 1.

- **A new file, `proto/dockwell/v1/departure.proto`,** which nothing the agent links imports (#1271), so its messages stay out of the agent:
  - `FleetDepartureService.ListDepartures` (viewer): `ListDeparturesRequest` (`domain` 1, `server_id` 2); `ListDeparturesResponse` (`departures` 1, each a `FleetDeparture`: `domain` 1, `environment_id` 2, `server_id` 3, `server_name` 4, `families` 5, `stops_at` 6, `message` 7, `need` 8, an `IngressNeed`). `DepartureFamily`: `family` 1 (4 or 6), `state` 2 (`DepartureState`: `WAITING` 1, `WITHDRAWN` 2, `RELEASED` 3), `wait` 3 (`DepartureWait`: `NO_REPLACEMENT` 1, `NOT_SHOWN` 2, `NO_IPV6_EVIDENCE` 3, `NO_OTHER_ADDRESS` 4, `DNS_STILL_POINTS` 5, `PROVIDER_REFUSED` 6), `replacement_server_id` 4, `withdrawn_at` 5. Each departure carries its environment, so the scope interceptor narrows it as ADR 0145's join lines are.
  - `FleetDepartureService.PlanLeaveFleetDomains` (developer, for the domains they may plan): `PlanLeaveFleetDomainsRequest` (`server_id` 1, `domains` 2, `summary` 3); `PlanLeaveFleetDomainsResponse` (`change` 1).
- **`domain.proto`:** `INGRESS_NEED_KIND_STOP_ANYWAY` 820, `INGRESS_NEED_KIND_ADD_SERVER` 821, and `IngressNeed.server_id` 822, the offered server that **Add web-4 to example.com** adds, which reuses ADR 0145's `INGRESS_NEED_KIND_ADD` with the need's `domain`. **Stop serving anyway** reuses `PlanFleetDomainRequest.stop_leaving` (781), for every fleet domain now.
- **`agent.proto` (slice 3):** `Call.fleet_look` 820 and its result 820, with `FleetLookCall` (`domain` 1, `address` 2, `paths` 3) and `FleetLookResult` (`serving` 1, `reason` 2); `Hello.looks_fleet` 821.
- **Migration 0097,** `fleet_departures`, in SQLite and Postgres. Free on main, at 0096, and on every open `t3/` branch.
- **Roles:** `FleetDepartureService.ListDepartures read viewer viewer project` and `FleetDepartureService.PlanLeaveFleetDomains plan developer developer project` in `internal/control/testdata/roles.txt`, and in `web/src/features/auth/methods.ts`.
- `Plan.Departs` is kept in the plan, as `Plan.Join` is: no proto field.

### 8. Slices

Each ships on its own, in this order.

**1. The guard, and departures where Dockwell keeps the records.** `markDepartures`, `placeItems` and `departuresHold` (`internal/revision`); `Records.depart` and `Records.Evidence` (`internal/control/fleetingress`); `domains.Departures` and the rows of section 4 for provider-kept domains (`internal/control/domains`, `internal/revision/drain.go`, `removal.go`); migration 0097 (`internal/store`); `FleetDepartureService`; the Ingress tab, Traffic path, the plan's lines and the CLI. Owner-kept and by-hand domains keep main's rules until slice 2, and `departuresHold` checks only provider-kept routes until then. IPv6 evidence is the control server's own; where it has none, IPv6 waits for **Stop serving anyway**.

Tests:
- the three tests of section 1;
- per provider fake, against real Caddy and Pebble for the looks: a departure withdraws only once a replacement's record matches live and two looks of the family pass, and placement drops only after the TTL;
- an unknown standing never counts; a control server without IPv6 never takes IPv4 looks for IPv6;
- a lease fenced out of its commit writes no row; two servers leaving one set of records at once can't stand in for each other;
- a replacement that fails during the wait puts the leaving server's record back;
- the completion refuses when a replacement's receipt changed, or its evidence lapsed, after the row was released;
- a compromised removal withdraws the last record of a family at once and raises the alert;
- **Stop serving anyway** refuses at commit when its outage grew;
- an uncordon cancels a departure and puts its record back;
- keys: a server leaving one route of a shared wildcard keeps its confirmation and its delivered key for the other; a departed route's holder leaves its next set only when nothing else there wants it.

The store's tests run on SQLite and Postgres (`DOCKWELL_TEST_POSTGRES`), and the ingress's on real Caddy and Pebble (`DOCKWELL_TEST_CADDY`, `DOCKWELL_TEST_PEBBLE`).

e2e: a new `web/e2e/fleet-departure-flow.ts`, desktop and phone: plan example.com without web-2, see Leaving and "Waits for IPv6" on the Ingress tab and Traffic path, a server added, web-2 leaving once it serves; **Stop serving anyway** with its stated outage; a removal sheet that offers **Leave fleet domains**.

**2. Records you keep and records Dockwell doesn't keep.** The seen replacement in a conclusive reading for owner-kept domains; reading public DNS for by-hand domains while a server leaves them; the off-the-private-network drain's refusal for both kinds; `departuresHold` for every route. Tests: per row of section 3 for both kinds, a blind reading deciding nothing, a by-hand domain read only while a departure waits. e2e: `fleet-owner-dns-flow.ts` gains a departure that waits for the replacement's address.

**3. IPv6 evidence by a look from another server.** `FleetLookCall` in the agent, the control plane's choice of who looks, and Traffic path's "Checked from web-1 over IPv6". Tests: a look judged as the control plane judges its own, against real Caddy; a server without IPv6 never asked; a failed look counting as nothing. `make budgets`: the agent links nothing new, as it already makes HTTPS requests for a website's reach check, and the look runs only while a departure waits on IPv6.

`make budgets` for slices 1 and 2: the agent and the agent build are unchanged, and the control plane's idle memory unchanged within noise. Departures run on the keeper's existing loop, and only while a server is leaving.

### Out of scope, and where it goes

- **Servers that are never ingress,** a later record: the host's setting, the join ticket's durable choice, the host's projection carrying it, placement checking it inside the commit (an uncordon and turning a one-server domain into a fleet domain included), and planning it later. ADR 0145's list of those requirements stays theirs.
- **The certificate-key approval redesign,** its own later record, with ADR 0145's requirements for it.
- **Removing a server that waits for its departures inside one change,** rather than **Leave fleet domains** then the removal (Open questions).
- **A peer look in steady state,** for the keeper's own AAAA records where the control server has no IPv6: ADR 0143 dropped it, and this record keeps it to a departure's evidence.

### Open questions

- **One removal plan, or two.** **Leave fleet domains** then the removal is two reviewed changes. A removal that marks the departures and waits for them, with its revocation as its last act, is possible later; it means a change that applies for minutes, or for owner-kept domains for hours.
- **The 48-hour wait for an address with no TTL seen,** from ADR 0143, now applies to by-hand domains too. **Stop serving anyway** covers it, and Traffic path says when it ends.

## Alternatives considered

- **Writing placement after the change's DNS steps,** at the end of its run. Placement is what every agent and keeper reads, and it's written as the change commits for every kind. Moving it for routes alone would split one change's state across its run, and a step that fails would leave placement and DNS half moved.
- **A step inside the change that waits for the replacement,** as a drain waits up to 30 s. A record's TTL can be an hour at deSEC, and an owner-kept wait 48 hours, so the change would hold its routes that long.
- **A check in each path.** That's how a path the check didn't see came about. The planner marks, `placeItems` refuses, and a test fails on any other caller.
- **Counting an unknown standing as a replacement,** as the keeper's own withdrawals do. That's the gap: a sibling nobody has looked at yet isn't shown to serve.
- **IPv4 looks standing in for IPv6** in a departure. The review's finding: it shows nothing about IPv6.
- **The owner confirming a by-hand departure** with a checkbox. Dockwell can read public DNS with ADR 0143's reader, which proves what a checkbox asserts. **Stop serving anyway** remains for an owner who knows better.
- **Refusing a departure with no replacement** instead of marking it. A marked departure changes nothing for visitors, and its state on the Ingress tab and Traffic path says what's needed, where a refusal would have the person come back later.
- **Forgetting a key confirmation as a server leaves a route.** A shared holder another route there still uses would lose its key with it; confirmations go only when the server does.
- **Letting a compromised server wait for a replacement.** A server that may be in someone else's hands is detached at once, whatever it leaves unserved, as ADR 0090 and ADR 0125 have it.

## Consequences

- A server leaves a fleet domain only once another server is shown to serve it in each family, by a look of that family and a record read live under its set's lease, or by a conclusive public reading where Dockwell doesn't write the records.
- Every way a server leaves a route goes through one check at commit, and a test fails on any new one that doesn't.
- A departure that can't find a replacement waits, visibly, with one action that unblocks it; **Stop serving anyway** states its outage, and is checked again at commit.
- A compromised server is still detached at once.
- Removing a server that serves fleet domains takes two reviewed changes.
- No key confirmation is forgotten by a departure.
- Migration 0097. The agent changes only in slice 3, with one call that runs while a departure waits on IPv6.
