# 0147. A serving replacement before a server leaves a fleet domain

- Status: Proposed
- Date: 2026-12-20
- Revised: 2026-12-20, after review round 1, by the lead's decision: refuse, don't orchestrate. The first draft withdrew a leaving server's record itself, waited out its TTL, kept departures in a table and put records back, and four of the review's five highs came from that machinery. This revision cuts it. One guard refuses any change that would leave a fleet domain with no server proven to serve it in a family it serves now, and an outage the person accepts is the only way through. Records follow placement as they do on main.
- Amends [ADR 0120](0120-fleet-ingress.md) (what a change may take from a fleet domain), [ADR 0143](0143-fleet-domains-at-any-dns-provider.md) section 6 (a departure from a domain whose records you keep) and [ADR 0090](0090-removing-a-server-and-marking-one-compromised.md) (removing a server that is ingress).
- Builds on [ADR 0118](0118-a-small-scheduler-replicas-pools-cordon-and-drain.md), [ADR 0125](0125-hetzner-provisioning-and-fleet-entry.md), [ADR 0138](0138-moving-a-live-fleet-domain-between-dns-providers.md), [ADR 0144](0144-trace-a-request-computed-and-the-ingress-tab.md) and [ADR 0145](0145-servers-that-join-fleet-ingress.md), whose out-of-scope list holds this record's requirements.

## Context

A fleet domain is served by each server on its fleet routes (ADR 0120). ADR 0145 decided servers that join, which only add, and left this record the other side: keeping a domain served in each address family while servers leave it. That side has drawn highs in four rounds of review: two on ADR 0144, one on ADR 0145 and one on this record's first draft. The first draft's findings came mostly from new state: a withdrawal step, a TTL wait, a departures table and a record put back. So this record adds no such state. It decides one check, where it runs, what counts as proof, and the one way past it.

What main has at `2fa4bf745`:

- **Placement and route membership change as a change commits.** `commitOwned` (`internal/revision/revision.go:6255`, `:6276`) writes each item's revision (`AddRevision`) and its servers (`PlaceRevision`) in the commit transaction, before any step runs. `AddRevision` and `PlaceRevision` are also called from `pulledNewer` (`:8090`, `:8097`), `ssh.go:56`, `setup.go:86` and `database_retired_copies.go:242`. The fleet keeper reads committed placement (`keeper.go:1470`), so a server dropped from a route stops being its ingress at once, and the publisher deletes its records "after the route is gone from its server" (`planRoute`, `internal/control/publish/publisher.go:850`).
- **The scheduler edits routes too.** `withRoutesFollowing` (`internal/revision/schedule.go:826`) moves a route with the replica it sends to, and a service's edit alone can take the last replica from a server off the private network, which then reaches nothing (`fleetingress.Compute`, `upstreams.go:131`).
- **The record keeper's standing is sticky and borrowed.** `Records.look` (`records.go:556`) keeps a known standing through unknown looks; `standingOf` gives IPv6 the IPv4 look where the control server has no IPv6; `Records.keep` counts a sibling as live with a standing that is healthy *or unknown*.
- **Record identity.** `ownsLive` (`internal/control/publish/ownership.go:22`) compares a record without its TTL. `RRSet.Holds` (`internal/control/dnsproviders/guarded.go:67`) requires the value, the TTL and the provider's record ID.
- **Hetzner entries** refuse any change of a route's servers but a server's removal (`checkEntryRoute`, `internal/control/publish/cloud.go:787`).
- **A join's rollback** keeps the join's own provider steps (`joinsOwnUndo`, `internal/revision/join.go:117`), which shows what the join planned, not that nothing served.
- **Owner-kept departures** have their own flow: a leaving list (`RouteFleet.leaving`), **Stop serving now** (`stop_leaving`, `ownerAction`, `internal/control/domains/owner_dns.go`) and the automatic stop once DNS no longer points at the server (`Returns.stopDeparted`).

## Decision

### 1. One guard

**The rule.** A change is refused, at plan and again at commit, if after it a fleet domain has no server proven to serve it (section 2) in an address family the domain serves now. It's one question for every kind of change: a placement drop, a route edit, **Serve from one server**, a removal, a drain, a scheduler-generated edit, an undo, a rollback, a DNS provider move. Nothing else in this record changes what a change does: a change the guard passes runs as on main, and its records follow placement as on main.

**A family the domain serves now** is one that DNS sends visitors on:

- for records Dockwell keeps, a published receipt of that type for the domain at any provider and zone that publishes it;
- for records you keep, an address of that family in the last conclusive reading (ADR 0143 section 6);
- for records Dockwell doesn't keep, any server on its routes with an address of that family, as Dockwell can't tell;
- for a family a Hetzner entry owns, the entry's address.

**The serving set after the change** is, for each fleet route of the domain, the servers placed on it after the change that can still reach its service: on the private network at both ends, or with a replica of the service placed on that server both before and after the change. A replica placed only by the change isn't running yet, so it doesn't count. A server serves the domain when it's in the serving set of every fleet route of the domain. The private network's state is the keeper's, as `Compute` reads it.

**Which changes it looks at.** It evaluates each fleet domain whose serving set the change shrinks, through any item: a route's servers or spec, the route's service's placement, the server's host. A change that shrinks nothing passes untouched, so a domain already in trouble doesn't hold up unrelated work. A change after which no route publishes the domain at all, as deleting it, isn't a departure: the plan says the domain stops being served, as main's does. **Serve from one server** still publishes the domain, so the guard asks of it like any other change.

**Where it lives.** In the revision engine, in one function, `Engine.writeRevisions` (`internal/revision/write.go`), which becomes the only caller of `RevisionTx.AddRevision` and `RevisionTx.PlaceRevision`. The five call sites above call it instead. Before writing anything, it runs `fleetGuard` over the after-state of every item in the transaction, scheduler-generated items included, as they're items of the change by then. Every change that changes managed state commits through it, so no path can write placement or a route without the guard.

**At commit, proof is read again under the lease.** The engine doesn't reach DNS providers, so the control plane gives it a prover (`Engine.SetFleetProver`, as `SetOwnerDNSIngress` is set):

1. Before the commit transaction, for each domain the planned items shrink, the prover takes the lease of each record set the proof needs, in name order, as `Apply` takes leases (`dns_rrset_leases`, ADR 0143). It reads each set live, and checks the proven server's record by its full identity (section 2).
2. Inside the commit transaction, the guard checks that each lease is still its holder's, at the same generation and unexpired, as `Leases.Commit` checks a receipt's commit, and evaluates the rule.
3. The leases are released after the commit, whether it committed or not.

The commit plans again (`commitOwned`), so if its items shrink a domain that wasn't held, the commit is refused as a changed plan (`ErrPlanChanged`), and proposing it again takes those leases too. A plan the guard refused isn't committed unless it's applied with its outage accepted (section 3).

**The refusal** gives the fact, the consequence and the fix: "No other server is shown to serve example.com over IPv6, so draining web-2 would leave visitors on IPv6 with no answer. Add a server that serves it, or stop serving anyway."

### 2. What counts as proof

A server is **proven** to serve a domain on a family when all of these hold:

- **Fresh evidence of that family.** The control plane's last two looks at it (ADR 0120's HTTPS GET with the domain's name) were both healthy, and the later one is no more than `ProvenFor` old. Evidence is kept per server, domain and family (`fleetingress.Proof`, in memory beside the keeper's looks), bound to:
  - the address looked at;
  - the family it was looked at over;
  - the domain's route paths, as a set;
  - the time of each look.

  An unknown look, or a change of the address or the paths, resets it, so it never outlives what it was evidence of. This is apart from `Records.look`, which keeps its sticky standing for the keeper's own records.
- **IPv6 by IPv6 alone.** An IPv4 look never counts for IPv6. Where the control server has no IPv6, a server's IPv6 isn't proven, until slice 2 adds a look over IPv6 from another server of the fleet: one HTTPS GET by its agent, with the domain's name, to the server's IPv6 address, judged as the control plane judges its own looks. Until then, and wherever no server can look, a change that shrinks a domain serving IPv6 needs its outage accepted.
- **Its record live, for records Dockwell keeps.** At every provider and zone that publishes the domain's records of that family after the change, including both during an ADR 0138 move, the server's record is read live under the record set's lease and matches its receipt by provider identity:
  - for the guarded four, `RRSet.Holds`, which checks the value, the TTL and the provider's record ID;
  - for Cloudflare and Hetzner, the same three from the provider's own record, with Cloudflare's proxied flag.

  A receipt alone never proves anything: a record deleted outside Dockwell, a restored snapshot or a changed provider fails the live read.
- **Its address seen, for records you keep** (slice 2): the address in a conclusive reading of that family no older than 10 minutes, the age at which ADR 0143 says "Can't tell", with no blind stretch since. The prover asks for a fresh reading (`OwnerDNS.Check`) at plan and before commit. A blind or contradictory reading proves nothing.
- **Records Dockwell doesn't keep can't be proven.** Dockwell reads none of them, so a change that shrinks such a domain always needs the stated risk accepted.
- **An entry's family** (ADR 0125): proven when an eligible target in the serving set after the change has fresh evidence. The entry's own address is checked as main checks it.

**`ProvenFor` is 15 seconds,** one named constant. Looks run every 5 s, and ADR 0120 calls a server out after three bad looks, 15 s. Evidence older than that could miss a failure the keeper itself would already act on. Anything shorter would refuse a change whenever one look was slow, and anything longer would trust looks the keeper has stopped trusting. Just after the control plane starts, nothing is proven for about 10 s, until two looks have run, so a change in that time is refused with its words and passes when tried again.

### 3. The one way through: Stop serving anyway

A plan the guard refuses is still made and kept, marked as such (`Plan.fleet_outage`). Its lines say what's unproven, per domain and family, and it can't be applied as it is. **Stop serving anyway** applies that same plan, with the first eight characters of its fingerprint typed (`ApplyChangeRequest.accept_fleet_outage`), as a stale PostgreSQL standby is acknowledged today (`acknowledge_stale_postgres`). So it starts from the refusal itself: a refused drain, removal, undo or route edit offers it directly, with no leaving list first.

**The outage it states,** per domain and family, is part of the plan the fingerprint covers:

- the families with no proven server after the change: "No other server is shown to serve example.com over IPv6. Visitors on IPv6 may get no answer.";
- the leaving server's records and how long caches keep them, from the TTL read live at the provider: "Visitors may still reach web-2 at 203.0.113.12 for up to 1 minute as caches expire, and get no answer there.";
- records that can't follow placement now, with the provider's words: held after a restore, an `unsure` record, a withdrawal or write intent unresolved, a provider refusing. "DNS changes at deSEC are paused after the restore, so 203.0.113.12 stays in example.com's DNS until you resume them."
- for records you keep or Dockwell doesn't keep: "DNS still sends visitors to 203.0.113.12, so they get no answer there. Remove it from example.com's DNS."

**At commit,** the outage is computed again. If it has grown (a family more without a proven server, a record more that can't follow, a longer TTL), the commit is refused: "Stopping web-2 now also leaves example.com with no server on IPv4, so nothing changed. Plan it again." If it has shrunk, it commits.

**Who may accept.** Whoever may apply the plan, as today, with no API token where the plan already refuses one. A change Dockwell proposes on its own (`Returns`, lost-replica recovery, the automatic owner-kept stop, a rollback) never accepts an outage (section 4).

### 4. Every path a server leaves by

From `git grep` of placement, route and departure writes on main. Each row passes the guard as any change does. The table says what's specific to the path, and what the person sees when it's refused.

| Path | When the guard refuses it | What the person sees |
| --- | --- | --- |
| **Serve from every server** without web-2, or **Serve from one server** (`PlanFleetDomain`) | The plan is refused | The plan sheet: "No other server is shown to serve example.com over IPv6." **Stop serving anyway** |
| A route edit through `Propose` or the CLI, and `Undo` | The plan is refused | The same, on the plan sheet or in the CLI's answer |
| Scheduler-generated edits: a drain's moves, `withRoutesFollowing`, a reschedule that takes an off-network server's last replica | The plan is refused, as the guard reads the after-state of every item, routes and services alike | "web-3 isn't on the private network, so it can't serve example.com once its last replica moves. No other server is shown to serve it over IPv6." |
| Drain, on the private network | Nothing shrinks: the server keeps serving through the private network, and owner-kept routes mark it leaving, as on main | As main |
| Drain, off the private network | The plan is refused, for every kind of DNS: ADR 0143 section 6's departure at once, stated | As the scheduler row, with **Stop serving anyway** |
| Remove, and evacuation before a cloud delete (`RemoveServer`, `provision/removal.go`) | The plan is refused. It stays one change: no leaving step first, as there's nothing to wait for | The removal sheet: "web-2 is the only server shown to serve example.com over IPv6." **Stop serving anyway**, or **Add server** in the sheet's header |
| A join's rollback, and any rollback | No exception: the rollback's items pass the guard like any change's. Route memberships it refuses stay as the failed change left them, keeping the joined server, which serves; the rest rolls back. The change's end says which domains kept which server | "example.com keeps web-4, as no other server is shown to serve it over IPv6. Undo it once another does." |
| A DNS provider move, and finishing or cancelling one (ADR 0138) | The proof is read at each provider and zone that publishes the domain after the change, so a move can't finish onto a provider whose records aren't live | The move's plan sheet, with the provider named |
| **Stop serving now** and the automatic stop (`stop_leaving`, `Returns.stopDeparted`, owner-kept) | The leaving flow stays as main has it: the server keeps serving while DNS points at it. Its final drop passes the guard. **Stop serving now** becomes **Stop serving anyway** where the guard refuses it. The automatic stop never accepts: refused, it isn't proposed, and is tried on its next tick | Traffic path's leaving server: "Waits until another server is shown to serve example.com." |
| Marked compromised (`RemoveServer` with `compromised`) | **Unchanged and never refused.** It's revoked at commit, and its records come out at once, the last of a family too, as `WithdrawCompromised` does, with the critical alert. Its plan states the outage the same way, and the admin's passkey applies it | The plan's outage lines, then the alert |
| A Hetzner entry's domain | `checkEntryRoute` keeps refusing a membership change other than a removal, saying to remove the entry first. That's a clear refusal, and nothing waits on it. A removal is allowed there, and the guard asks of it as of any, the entry's family proven by an eligible target | `checkEntryRoute`'s words, or the guard's |
| Failover: the keeper withdrawing a failing server, an unadmitted returning server, an entry's targets, lost-replica recovery, database failover (ADR 0137) | Not a change of placement or routes, so not the guard's; unchanged. Lost-replica recovery is a change and passes the guard; refused, it waits for its next tick, as a server already down proves nothing it would take | As main |
| Cordon and uncordon | Nothing shrinks | As main |
| Deleting every route of the domain | Not a departure (section 1) | As main |

**Does the leaving server keep serving while caches expire?** No. Once a change passes the guard, the leaving server's route goes as main has it, and visitors whose cache still holds its address reach a server that no longer serves the domain, for up to the TTL the plan states. Keeping it serving would take a wait inside the change, or a completing change after it, which is the machinery this revision cuts. The plan line says it, and the window is a minute at Cloudflare and Hetzner (`FleetTTL`, 60 s), and the provider's floor elsewhere. A domain whose records you keep has the leaving flow, which keeps a server serving until DNS stops pointing at it.

### 5. Keys and receipts

- **No key confirmation is forgotten** when a server leaves a route. A pair stays in `certificates.confirmed` until the server is gone (`forgetRemoved`, `internal/control/certificates/manager.go:1060`), as on main. So a shared holder that another route on the same server uses keeps its confirmation.
- **Delivery follows placement.** `Manager.wants` gives a server what its placed routes want, so a departed route's holder leaves its next set only where nothing else there wants it. Delivery replaces the whole set (`deliver.go:79`) from that.
- **No re-key or revocation** for an ordinary departure. Removal and compromise keep ADR 0088's.
- **DNS receipts** follow placement as main has them: the publisher deletes what a route no longer publishes, and the keeper's settlement paths are unchanged. This record adds no receipt state.

The key-approval redesign stays its own record (Out of scope).

### 6. What a person sees

- **The plan sheet.** A refused plan's callout: "This leaves example.com without a server on IPv6" and "No other server is shown to serve it.", with **Stop serving anyway**, which asks for the fingerprint's first eight characters. A passing plan that drops a server keeps one line per domain: "Visitors may still reach web-2 for up to 1 minute as caches expire."
- **Traffic path.** Each server's row says, per family, whether it's proven and how long ago it was shown to serve: "Shown serving over IPv6 4 s ago", or "Not shown over IPv6", with the reason (no look over IPv6 from here, a look failed, its record isn't live). That's what a refusal points at.
- **The removal and drain sheets** show the refusal where their plan would be, with **Stop serving anyway** and, where another server could be added, **Add server** (ADR 0145's offer).
- **The CLI.** The plan's answer lists the outage lines. `dockwell changes apply chg_… --accept-fleet-outage 3f9a2c1d` applies a refused plan.

Every line keeps `design/system/README.md`'s text budget: a callout is a title and one short sentence, a row's line is a state, an error gives the fact, the consequence and the fix.

### 7. Numbers

Fields added to existing messages take 820 to 829 in every proto file. They're free on main at `2fa4bf745` and on every open `t3/` branch; 780 to 819 are ADR 0143 to 0146's. New messages number from 1.

- `change.proto`: `Plan.fleet_outage` 820 (bool), and `ApplyChangeRequest.accept_fleet_outage` 820 (string).
- `domain.proto`: Traffic path's per-family proof on its server row, `TrafficIngress.proven_ipv4_at` 821 and `proven_ipv6_at` 822 (timestamps), and `unproven_reason` 823 (string, the reason's words).
- `agent.proto` (slice 2): `Call.fleet_look` 820 and its result 820, with `FleetLookCall` (`domain` 1, `address` 2, `paths` 3) and `FleetLookResult` (`serving` 1, `reason` 2); `Hello.looks_fleet` 821.
- No new RPC and no new control-only message, so no new proto file. No migration: proof lives in memory, and the outage in the plan.

### 8. Slices

**1. The guard and the outage, where Dockwell keeps the records.**

- In `internal/revision`: `writeRevisions` with `fleetGuard`, the five call sites moved to it, `Plan.fleet_outage`, and accepting it at apply.
- In `internal/control/fleetingress`: `Proof`, `ProvenFor`, and the prover with its leased live reads.
- In `internal/control/publish` and `dnsproviders`: identity by provider.
- Traffic path's proof, the plan and removal sheets, and the CLI.
- IPv4, and IPv6 where the control server reaches it. Owner-kept and by-hand domains keep main's behaviour until slice 2.

Tests:
- `TestOnlyWriteRevisionsWrites` parses `internal/revision` and fails on any call to `AddRevision` or `PlaceRevision` outside `writeRevisions`, a new one with no placement call included.
- `TestEveryShrinkIsGuarded`, a table with one row per path in section 4, driven through its own entry point: the drain's scheduler-generated edits, `withRoutesFollowing`, a service-only reschedule off an off-network server, `Undo`, a partial join's rollback (one domain started serving, the next failed), and a provider move's finish.
- Proof: an unknown look resets it; a changed address or path set resets it; evidence older than `ProvenFor` fails; an IPv4 look never proves IPv6; a known standing kept by `Records.look` through unknown looks proves nothing.
- Live identity: a record deleted at the provider, its TTL changed, or its provider ID replaced fails proof at commit, under the lease; a lease lost before the commit transaction refuses it; a restored snapshot whose receipts say published, with nothing live, fails.
- Interrupted writes: a provider delete that succeeded before its receipt's commit failed leaves the guard's next decision to the live read, not the receipt.
- The outage: accepting commits; a grown outage refuses at commit; a shrunk one commits; a held provider and an unresolved intent appear in it.
- Compromised removal never refused; a Hetzner entry's membership change refused by `checkEntryRoute` and its removal guarded; changes that shrink nothing never evaluated.
- Run with real Caddy and Pebble for the looks (`DOCKWELL_TEST_CADDY`, `DOCKWELL_TEST_PEBBLE`), and each provider's fake for the live reads.

e2e: a new `web/e2e/fleet-departure-flow.ts`, desktop and phone:
- a drain refused for IPv6 with its words;
- Traffic path showing why;
- **Stop serving anyway** with the fingerprint;
- a passing **Serve from every server** without web-2 with its cache line.

**2. Records you keep, records Dockwell doesn't keep, and IPv6 from another server.**

- The address-seen proof with a fresh reading, the by-hand rule, and the automatic owner-kept stop through the guard.
- `FleetLookCall` in the agent, and the control plane's choice of who looks: the leaving server first, then any other with a global IPv6 address.

Tests:
- a blind or contradictory reading proves nothing;
- an address removed before the first reading proves nothing;
- a by-hand shrink always needs acceptance;
- an agent's look judged as the control plane's, against real Caddy;
- a server without IPv6 is never asked.

e2e: `fleet-owner-dns-flow.ts` gains a stop that waits for a proven server.

`make budgets`: slice 1 doesn't touch the agent, and the control plane's idle memory doesn't move within noise, as proof is a few fields per looked-at server and family, and the guard runs only at plan and commit of a change that shrinks a fleet domain. Slice 2 adds one agent call that makes an HTTPS request, which the agent already does for a website's reach check, and runs only while a guard asks.

### The review's findings, answered

| Finding | Answered | How |
| --- | --- | --- |
| **H1.** A drain could stop service before DNS was safe; a service-only reschedule could take an off-network server's last replica | By rule | The guard reads the after-state of every item, scheduler-generated ones included, and the serving set counts only servers that can still reach a replica placed before and after (section 1). Refused, a drain needs its outage accepted |
| **H2.** A withdrawn record could bypass the wait; a by-hand address removed before the first reading released at once | By the cut, and by rule | There's no wait and no exemption for a withdrawn receipt: the guard asks whether another server is proven, never whether the leaving one's record is out. For records you keep, proof is an address *seen* in a fresh conclusive reading, so absence proves nothing; by-hand domains can't be proven (section 2) |
| **H3.** Replacement identity and completion weren't fenced well enough: TTL, provider IDs, external deletion, restored snapshots, dual-provider moves | By the cut, and by rule | No stored completion exists to restore. Proof is a live read under the lease at commit, by `RRSet.Holds` or the provider's own ID, TTL and value, at every provider and zone that publishes the domain after the change (section 2) |
| **H4.** Health evidence could be stale; failover could defeat IPv6 protection | By rule | `Proof` is bound to the address, the family, the paths and the time, reset on any unknown or change, fresh within `ProvenFor`. An IPv4 look never proves IPv6. The keeper's own withdrawals of failing servers stay as main has them: they change no placement, and a sibling they leave unproven fails the guard rather than passing it |
| **H5.** A rollback didn't prove a server never served | By rule | No exception: a rollback passes the guard like any change, and the memberships it refuses stay, keeping the server that serves (section 4) |
| **M.** Interrupted withdrawals and restoration | By the cut | Dockwell starts no departure withdrawal and never puts a leaving record back. What a change deletes, it deletes through main's publisher and settlement paths, and the next guard trusts only a live read |
| **M.** A Hetzner entry removal could deadlock | By the cut, and by rule | There's no leaving step to go first. A removal is what `checkEntryRoute` allows, and the guard asks of it; other membership changes get `checkEntryRoute`'s clear refusal |
| **M.** The escape and the tests were incomplete | By rule | **Stop serving anyway** applies the refused plan itself, with no leaving list first. Its outage names the TTL read live and every record that can't follow. The tests cover scheduler-generated edits, interrupted writes, restored snapshots, partial joins, and a new `AddRevision` without a placement call (section 8) |
| **L.** The intended final transition wasn't persisted | By the cut | There's no leaving list for records Dockwell keeps: the change is its own final state, **Serve from one server** included, and the guard reads that state |

### Out of scope, and where it goes

- **Servers that are never ingress,** a later record: the host's setting, the join ticket's durable choice, the host's projection carrying it, and placement checking it inside the commit. ADR 0145's list of those requirements stays theirs.
- **The certificate-key approval redesign,** its own later record, with ADR 0145's requirements for it.
- **Keeping a leaving server serving while caches expire,** for records Dockwell keeps. If owners find a minute's window too much, a later record can add it, with the review of this one in hand.
- **A peer look in steady state** for the keeper's own AAAA records: ADR 0143 dropped it, and this record uses it only as proof for the guard.

### Open questions

- **Changes in the first seconds after a start** are refused until two looks have run. That's about 10 s. If it turns out to bite automatic changes, the hold of ADR 0120's start could cover them too.

## Alternatives considered

- **Orchestrating the departure,** as the first draft did: the keeper proving a replacement, withdrawing the leaving record, waiting its TTL, then a completing change. The review found highs in each piece of state it added: a withdrawn receipt that skipped the wait, a completion fenced by a stored receipt, interrupted withdrawals, restored rows, and moves between providers. A refusal keeps nothing that can go stale.
- **A check in each path.** That's how a path the check didn't see came about. One function writes revisions, and a test fails on any other writer.
- **Proof from the keeper's standing.** It's sticky through unknown looks, and borrows IPv4 for IPv6. Proof has its own evidence, bound and fresh.
- **Proof from receipts, or from `ownsLive`.** A receipt says what Dockwell last wrote, not what the provider holds, and `ownsLive` leaves out the TTL. The live read under the lease is what's checked.
- **Exempting rollbacks or servers that "never served".** Nothing durable shows a server never served: the keeper reads placement as it's committed. So no change is exempt but a compromised server's removal.
- **An accepted outage by a separate request field on each plan RPC.** Acceptance belongs to the plan the person read, so it's typed against that plan's fingerprint at apply, as a stale standby is acknowledged.
- **Letting a compromised server wait for proof.** A server that may be in someone else's hands is detached at once, whatever it leaves unserved.

## Consequences

- No change takes the last proven server of a family from a fleet domain without a person accepting the outage it states, by the plan's fingerprint.
- Every write of a revision goes through one function and one guard, and a test fails on any other writer.
- Proof is fresh, bound to what was looked at, read live at the provider under the lease at commit, and never borrows IPv4 for IPv6.
- On a control server without IPv6, a change that shrinks a domain serving IPv6 needs its outage accepted until slice 2.
- Visitors whose DNS cache holds a leaving server's address may reach it for up to the stated TTL after it stops; the plan says so.
- A compromised server is still detached at once.
- No migration, no new table, no new RPC. The agent changes only in slice 2.
