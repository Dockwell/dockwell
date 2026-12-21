# 0147. A serving replacement before a server leaves a fleet domain

- Status: Proposed
- Date: 2026-12-20
- Revised: 2026-12-20, after review round 1, by the lead's decision: refuse, don't orchestrate. The first draft withdrew a leaving server's record itself, waited out its TTL, kept departures in a table and put records back, and four of the review's five highs came from that machinery. This revision cuts it. One guard refuses any change that would leave a fleet domain with no server proven to serve it in a family it serves now, and an outage the person accepts is the only way through. Records follow placement as they do on main.
- Revised: 2026-12-20, after the narrow re-check, by the lead's decision: uncertainty refuses. The re-check's two new highs were about what the guard counted as proof: a surviving server whose looks passed through the replica that was leaving, and a live family the guard's inputs left out. So the record states the principle, and each rule is a case of it. A proven server needs a verified upstream for each route that survives the change. The families to protect come from live reads, receipts and unresolved state, and an uncertain one stays protected. Publishing changes are guarded as membership changes are. An accepted outage is kept as reviewed and compared, not fingerprinted. A refused recovery lets its additive half go first. Still no withdrawal machinery.
- Amended: 2026-12-21, after slice 1's second re-check, by the lead's decision: replacement first is reconciled, not tracked. Nothing records a move in flight. On each tick of the lost-replica worker one level-triggered reconciler reads, from the store as it is, which servers are leaving (cordoned by a drain, drained by a reboot or an upgrade that applies, or lost past a service's bound), how many copies each service is asked for (its replica count, or for a pinned one the servers of the person's own latest placement) and where its copies are. With too few copies on servers that stay it adds replacements; with enough it takes a leaving copy off; with no leaving copy and more than asked for it takes a copy the person didn't place off. Each step is proposed only where the fleet guard would pass it. A drain is a server state: its change cordons the server and adds what's short, and undrain clears it. A reboot or an upgrade waits, at every dispatch, while a copy a fleet route sends to is on its server that the plan doesn't keep through the restart, and a copy it keeps is reviewed as an outage. Refusals are bound to the domain's routes and purged with them.
- Amended: 2026-12-20, by the lead's decision for slice 1: where the control server has no IPv6, the record keeper's failover keeps counting a sibling's IPv6 standing borrowed from its IPv4 look, as main does, so a failing server's AAAA still comes out on such installs. The fleet guard never counts a borrowed standing as IPv6 proof. Slice 2's look over IPv6 replaces the borrowed standing for both (section 5).
- Amends [ADR 0120](0120-fleet-ingress.md) (what a change may take from a fleet domain, and the record keeper's count of live siblings), [ADR 0143](0143-fleet-domains-at-any-dns-provider.md) section 6 (a departure from a domain whose records you keep) and [ADR 0090](0090-removing-a-server-and-marking-one-compromised.md) (removing a server that is ingress).
- Builds on [ADR 0118](0118-a-small-scheduler-replicas-pools-cordon-and-drain.md), [ADR 0125](0125-hetzner-provisioning-and-fleet-entry.md), [ADR 0138](0138-moving-a-live-fleet-domain-between-dns-providers.md), [ADR 0144](0144-trace-a-request-computed-and-the-ingress-tab.md) and [ADR 0145](0145-servers-that-join-fleet-ingress.md), whose out-of-scope list holds this record's requirements.

## Context

A fleet domain is served by each server on its fleet routes (ADR 0120). ADR 0145 decided servers that join, which only add, and left this record the other side: keeping a domain served in each address family while servers leave it. That side has drawn highs in five rounds of review: two on ADR 0144, one on ADR 0145, and two on this record. The first draft's highs came from new state, which revision 1 cut. The re-check's came from proof the guard took on trust. So this record adds no withdrawal state, and takes nothing on trust.

What main has at `2fa4bf745`:

- **Placement and route membership change as a change commits.** `commitOwned` (`internal/revision/revision.go:6255`, `:6276`) writes each item's revision (`AddRevision`) and its servers (`PlaceRevision`) in the commit transaction, before any step runs. They're also called from `pulledNewer` (`:8090`, `:8097`), `ssh.go:56`, `setup.go:86` and `database_retired_copies.go:242`. The fleet keeper reads committed placement (`keeper.go:1470`). The publisher deletes a leaving server's records "after the route is gone from its server" (`planRoute`, `internal/control/publish/publisher.go:850`), and the keeper withdraws a record whose server left the route within its 5 s loop.
- **The scheduler edits routes too.** `withRoutesFollowing` (`internal/revision/schedule.go:826`) moves a route with the replica it sends to. A service's edit alone can take the last replica an ingress reaches. What an ingress may send to is the replicas whose address and path are open (`fleetingress.Compute`, `upstreams.go:200-247`). `checkDrainCoverage` (`keeper.go:1631`) already refuses a drain unless each ingress's own status shows another upstream that is healthy, ready and not draining.
- **The record keeper's standing is sticky and borrowed.** `Records.look` (`records.go:556`) keeps a known standing through unknown looks. `standingOf` gives IPv6 the IPv4 look where the control server has no IPv6. `Records.keep` (`records.go:668-776`) counts a sibling as live with a standing that is healthy *or unknown*.
- **Receipts can be uncertain while the record is live.** Drift marks a receipt `unreadable` or `changed` (`publish/drift.go:793-800`) while the address may still be in DNS. Guarded writes leave `writing` or `unsure` (`publish/guarded.go:74`), which hold a record set's membership changes until they resolve.
- **Record identity.** `ownsLive` (`internal/control/publish/ownership.go:22`) compares without the TTL. `RRSet.Holds` (`internal/control/dnsproviders/guarded.go:67`) requires the value, the TTL and the provider's record ID.
- **Publishing changes that keep placement.** A provider move's Finish and Cancel (ADR 0138) change where the domain is published. `verifyMoveReady` (`publish/move.go:1486`) checks delegation and destination receipts, not live identity with a proven server. **Serve from one server** (`domains/fleet.go:148`) clears `Fleet` and keeps one server per route.
- **Applying.** `holds` (`revision.go:6495`) refuses a change whose plan's fingerprint changed in any way. Typing a fingerprint's first eight characters acknowledges a risk (`changes.go:747`, `acknowledge_stale_postgres`). `Undo` needs an applied change (`revision.go:10323`).
- **Lost-replica recovery** proposes the replacement and the removal of the lost server's copy as one change (`loss_worker.go:204-217`).
- **Hetzner entries** refuse any change of a route's servers but a server's removal (`checkEntryRoute`, `internal/control/publish/cloud.go:787`).
- **Owner-kept departures** have their own flow: a leaving list (`RouteFleet.leaving`), **Stop serving now** (`stop_leaving`) and the automatic stop once DNS no longer points at the server (`Returns.stopDeparted`).

## Decision

### 0. Uncertainty refuses

The guard is conservative by construction. Whatever it can't show, it counts against the change: a family it can't show is gone stays protected; a server it can't show serves, through what survives the change, isn't proven; a read that fails, is blind, or is too old proves nothing. Such a change is refused, and the outage it would risk is stated, with accepting it as the only way through. Nothing uncertain is treated as fine. Each rule below is a case of this.

### 1. One guard

**The rule.** A change is refused, at plan and again at commit, if after it a fleet domain has, in any family it must protect, no server proven to serve it (section 2).

**The families it must protect** are every family that any of these shows for the domain, at any provider and zone that publishes it now or after the change:

- a live read of the record set (section 2), finding any A or AAAA value at the name;
- a published receipt;
- a receipt in an unresolved state: `writing`, `unsure`, `withdrawing`, `unreadable`, `changed`, or a write intent not yet settled;
- for records you keep, an address of that family in the last conclusive reading, or any blind reading since one;
- for records Dockwell doesn't keep, any server on the domain's routes with an address of that family, as Dockwell can't tell;
- for a family a Hetzner entry owns, the entry's address.

A family stays protected until its absence is established: a live read under the lease, at every provider and zone that publishes the domain, finds no value of that type at the name, and no receipt of it is unresolved. For records you keep, absence is a conclusive reading without it. For records Dockwell doesn't keep, absence can't be established. Otherwise the family stays protected until the person accepts it as part of an outage (section 3).

**Which changes it looks at.** Any change that, through any item, does either of these:

- **Shrinks a fleet domain's serving set,** through a route's servers or spec, its service's placement, or a server's host. The serving set is the servers on every fleet route of the domain after the change.
- **Changes where or how the domain is published:** its provider, zone or way; a move's Finish or Cancel, release, take-back or take-on (ADR 0138); proxied or not; **Serve from one server**.

A change that does neither passes untouched, so a domain already in trouble doesn't hold up unrelated work. A change after which no route publishes the domain at all, as deleting it, isn't a departure: the plan says the domain stops being served, as main's does.

**Serve from one server.** After the change, the domain is served by a one-server route on the server the plan keeps for each route (`domains/fleet.go:148`, which prefers one running a replica). The guard proves that server as it proves any (section 2). A one-server route dials only its own server's replicas (ADR 0024), so the verified upstream must be its own replica, placed before and after the change. Its live record of each protected family must be one the plan keeps: a plan that deletes or replaces it, as a TTL or proxied change would, has that family unproven until the new record is written, and needs its outage accepted.

**Where it lives.** In the revision engine, in one function, `Engine.writeRevisions` (`internal/revision/write.go`), which becomes the only caller of `RevisionTx.AddRevision` and `RevisionTx.PlaceRevision`. The five call sites above call it instead. Before writing anything, it runs `fleetGuard` over the after-state of every item in the transaction, scheduler-generated items included, as they're items of the change by then.

**At commit, proof is read again under the lease.** The engine doesn't reach DNS providers or agents, so the control plane gives it a prover (`Engine.SetFleetProver`, as `SetOwnerDNSIngress` is set):

1. Before the commit transaction, for each domain the change touches as above, the prover takes the lease of each record set of the domain, A and AAAA, at each provider and zone that publishes it now or after, in name order, as `Apply` takes leases (`dns_rrset_leases`, ADR 0143). It reads each set live, and reads each surviving server's fleet status afresh (section 2).
2. Inside the commit transaction, the guard checks that each lease is still its holder's, at the same generation and unexpired, as `Leases.Commit` checks a receipt's commit, and evaluates the rule.
3. The leases are released after the commit, whether it committed or not.

The commit plans again (`commitOwned`), so if its items touch a domain that wasn't held, the commit is refused as a changed plan (`ErrPlanChanged`), and proposing it again takes those leases too.

**The refusal** gives the fact, the consequence and the fix: "No other server is shown to serve example.com over IPv6, so draining web-2 would leave visitors on IPv6 with no answer. Add a server that serves it, or stop serving anyway."

### 2. What counts as proof

A server is **proven** to serve a domain on a family, after a change, when all of these hold.

**Fresh evidence of that family.**

- The control plane's last two looks at the server (ADR 0120's HTTPS GET with the domain's name, at each of its route paths) were both healthy, and both fall within `ProvenFor` of the decision.
- Evidence is kept per server, domain and family (`fleetingress.Proof`, in memory beside the keeper's looks), bound to the address looked at, the family it was looked at over, the domain's route paths as a set, and the time of each look.
- An unknown look, or a change of the address or the paths, resets it.
- This is apart from `Records.look`, which keeps its sticky standing for the keeper's own records.

**A verified upstream for each route that survives the change.** A look shows the server answered. It doesn't show what answered: a server can pass both looks through the very replica the change takes away. So for each of the domain's routes after the change, the server's own fleet status, read afresh and no older than `ProvenFor` (through ADR 0144's status cache, read again before commit), must list one upstream that is all of these, as `checkDrainCoverage` reads it:

- healthy, ready at its fleet address, and not draining;
- either the server's own replica, or another server's, by an address and path the keeper has open (`upstreams.go:200-247`);
- a replica the change keeps: placed before and after, on a server that isn't leaving, and not the replica being drained, moved or removed.

Membership of the private network alone proves nothing. A status that can't be read, or is older than the bound, proves nothing.

**IPv6 by IPv6 alone.** An IPv4 look never counts for IPv6. Where the control server has no IPv6, a server's IPv6 isn't proven, until slice 2 adds a look over IPv6 from another server of the fleet: one HTTPS GET by its agent, with the domain's name, to the server's IPv6 address, judged as the control plane judges its own looks. Until then, and wherever no server can look, a change the guard looks at, on a domain that must protect IPv6, needs its outage accepted.

**Its record live, for records Dockwell keeps.** At every provider and zone that publishes the domain's records of that family after the change, including both during an ADR 0138 move and the destination alone after its Finish, the server's record is read live under the record set's lease and matches its receipt by provider identity:

- for the guarded four, `RRSet.Holds`: the value, the TTL and the provider's record ID;
- for Cloudflare and Hetzner, the same three from the provider's own record, and Cloudflare's proxied flag.

A receipt alone never proves anything. A record deleted outside Dockwell, a restored snapshot or a changed provider fails the live read. A move's Finish or Cancel is proven this way at each provider and zone that publishes afterwards, beside `verifyMoveReady`'s delegation checks, which stay as they are.

**Its address seen, for records you keep** (slice 2): the address in a conclusive reading of that family no older than 10 minutes, the age at which ADR 0143 says "Can't tell", with no blind stretch since. The prover asks for a fresh reading (`OwnerDNS.Check`) at plan and before commit. A blind or contradictory reading proves nothing.

**Records Dockwell doesn't keep can't be proven.** Dockwell reads none of them, so a change the guard looks at on such a domain always needs its outage accepted.

**An entry's family** (ADR 0125): proven when an eligible target that survives the change has fresh evidence and a verified upstream for each route. The entry's own address is checked as main checks it.

**`ProvenFor` is 15 seconds,** one named constant. Looks run every 5 s, and ADR 0120 calls a server out after three bad looks, which is 15 s. Two looks within 15 s are the two most recent, or the two before a single slow one. Anything older could miss a failure the keeper itself would already act on. Anything shorter would refuse a change whenever one look was slow. Just after the control plane starts, nothing is proven for about 10 s, until two looks have run, so a change in that time is refused with its words and passes when tried again.

### 3. The one way through: Stop serving anyway

**A refused plan is still made and kept, marked as such** (`Plan.fleet_outage`). It holds the **reviewed outage** (`Plan.FleetOutage`, kept in the stored plan beside the steps, and left out of what the fingerprint covers, as it describes live state rather than what the change does). It can't be applied as it is.

**Stop serving anyway** applies that same plan, with the first eight characters of its fingerprint typed (`ApplyChangeRequest.accept_fleet_outage`), as a stale PostgreSQL standby is acknowledged (`changes.go:747`). So it starts from the refusal itself: a refused drain, removal or route edit offers it directly, with no leaving list first. The fingerprint still binds the steps, so `holds` refuses a plan whose steps changed, as it refuses any.

**The outage, per domain and family:**

- each protected family with no proven server after the change, and why: "No other server is shown to serve example.com over IPv6. Visitors on IPv6 may get no answer.";
- each family kept protected only because its state is uncertain: "Dockwell can't read example.com's AAAA records at deSEC, so it can't tell whether visitors on IPv6 are sent to web-2.";
- the leaving server's records, and how long visitors may still be sent there (below);
- for records you keep or Dockwell doesn't keep: "DNS still sends visitors to 203.0.113.12, so they get no answer there. Remove it from example.com's DNS."

**At commit, the current exposure is compared with the reviewed outage,** not fingerprinted. It's computed again, by the same rules, under the leases. If it holds anything the reviewed outage doesn't (a family more without a proven server, a family more that's uncertain, a leaving record more, a longer TTL), the commit is refused: "Stopping web-2 now also leaves example.com with no server on IPv4, so nothing changed. Plan it again." If it's the same or smaller, the change commits.

**Absolute refusals stay absolute.** Accepting an outage passes the fleet guard alone. It never passes a refusal of the publisher or the engine, which mean Dockwell can't carry out the change safely, not that it can't prove the domain stays served:

- a record set with a guarded write unresolved (`writing`, `unsure`, `publish/guarded.go:74`);
- a record Dockwell didn't make, at a provider that can't take it over;
- DNS work paused after a restore ("Resume DNS work, then plan it again");
- `checkEntryRoute`'s refusals;
- a move's `verifyMoveReady`;
- **Serve from one server** during an active move;
- any step-up or passkey the plan already needs.

**How long visitors may still be sent to the leaving server.** That's counted from the moment its record comes out of DNS, not from the change: the record keeper withdraws it within its 5 s loop once placement drops, and the publisher's delete follows the route's removal, so it can come later than the placement drop. The plan line says both: "web-2 stops serving example.com as this applies. Visitors may still be sent to it until its record comes out, and for up to 1 minute after as caches expire." The duration is the record's TTL read live at the provider: 60 s at Cloudflare and Hetzner (`FleetTTL`), and the zone's floor where higher, as deSEC's. A record Cloudflare proxies has an automatic TTL, and caches hold Cloudflare's addresses, not the server's. So its line names no cache window: "Cloudflare stops sending visitors to web-2 once its record comes out."

**Who may accept.** Whoever may apply the plan, as today. A change Dockwell proposes on its own never accepts an outage (section 4).

### 4. Every path a server leaves by

From `git grep` of placement, route, publishing and departure writes on main. Each row passes the guard as any change does. The table says what's specific to the path, and what the person sees when it's refused.

| Path | When the guard refuses it | What the person sees |
| --- | --- | --- |
| **Serve from every server** without web-2 (`PlanFleetDomain`) | The plan is refused | The plan sheet: "No other server is shown to serve example.com over IPv6." **Stop serving anyway** |
| **Serve from one server** | Refused unless the server kept serves each protected family through its own replica, with its record kept (section 1) | "web-1 serves example.com only through web-3's replica, so it can't serve it alone." |
| A route edit through `Propose` or the CLI, and `Undo` | The plan is refused | The same, on the plan sheet or in the CLI's answer |
| Scheduler-generated edits: a drain's moves, `withRoutesFollowing`, a reschedule | Refused where a surviving server's only verified upstream is a replica the change takes | "web-1's only working replica of shop is web-2's, which this drain moves. Visitors sent to web-1 would get no answer." |
| Drain, on the private network | Refused as the row above, where it takes a server's last verified upstream. Otherwise the server keeps serving through the private network, and owner-kept routes mark it leaving, as on main | As above |
| Drain, off the private network | The plan is refused, for every kind of DNS: ADR 0143 section 6's departure at once, stated | As above, with **Stop serving anyway** |
| Remove, and evacuation before a cloud delete (`RemoveServer`, `provision/removal.go`) | The plan is refused. It stays one change: no leaving step first, as there's nothing to wait for | The removal sheet: "web-2 is the only server shown to serve example.com over IPv6." **Stop serving anyway**, or **Add server** |
| A join's rollback, and any rollback | No exception: the rollback's items pass the guard like any change's. Route memberships it refuses stay as the failed change left them, keeping the joined server, which serves; the rest rolls back. The change ends saying which domain kept which server, with the membership edit that takes it off | "example.com keeps web-4, as no other server is shown to serve it over IPv6." **Serve from every server without web-4**, a fresh plan the guard checks, as `Undo` needs an applied change |
| A provider move's Finish or Cancel, release, take-back (ADR 0138) | Guarded as a publishing change, though placement stays: proof at each provider and zone that publishes afterwards | The move's plan sheet, with the provider named |
| **Stop serving now** and the automatic stop (`stop_leaving`, `Returns.stopDeparted`, owner-kept) | The leaving flow stays as main has it: the server keeps serving while DNS points at it. Its final drop passes the guard. **Stop serving now** becomes **Stop serving anyway** where the guard refuses it. The automatic stop never accepts: refused, it isn't proposed, and is tried on its next tick | Traffic path's leaving server: "Waits until another server is shown to serve example.com." |
| Lost-replica recovery (`loss_worker.go`) | Its additive half goes first (below) | Activity shows the replacement; the alert shows a removal that stays refused |
| Marked compromised (`RemoveServer` with `compromised`) | **Unchanged and never refused.** It's revoked at commit, and its records come out at once, the last of a family too, as `WithdrawCompromised` does, with the critical alert. Its plan states the outage the same way, and the admin's passkey applies it | The plan's outage lines, then the alert |
| A Hetzner entry's domain | `checkEntryRoute` keeps refusing a membership change other than a removal, saying to remove the entry first: a clear, absolute refusal that nothing waits on. A removal is allowed there, and the guard asks of it as of any | `checkEntryRoute`'s words, or the guard's |
| Failover: the keeper withdrawing a failing server, an unadmitted returning server, an entry's targets, database failover (ADR 0137) | Not a change of placement, routes or publishing, so not the guard's. The keeper's count of live siblings changes (section 5) | As main |
| Cordon and uncordon | Nothing shrinks | As main |
| Deleting every route of the domain | Not a departure (section 1) | As main |

**A change Dockwell proposes on its own** (`Returns`, lost-replica recovery, the automatic owner-kept stop, a rollback) never accepts an outage. Refused, it isn't applied, and it's tried again on its next tick. So that a refusal can't stall it unseen:

- **Lost-replica recovery's additive half goes first.** When the guard refuses the change `loss_worker.go` proposes, the worker proposes the replacement alone: the new replica on its target, with the lost server's copy still placed. That shrinks nothing, so the guard passes it. The lost server's copy is removed by a second change, proposed on the worker's ticks. That's once the replacement is proven as a verified upstream, or once the lost server is back, connected and looked at. The service has one replica more than asked for meanwhile, and its plan says so: "web-2's replica of shop stays placed until web-2 is back or the new one serves example.com."
- **An alert for a refusal that stays.** An automatic change the guard has refused for 30 minutes raises `CONDITION_FLEET_UNPROVEN`, naming the domain, the family and why, with one action: **Open the plan**. It opens the refused plan, where **Stop serving anyway** is. The alert clears when the change applies or is no longer wanted.

**Does the leaving server keep serving while caches expire?** No. Once a change passes the guard, the leaving server's route goes as main has it, and visitors still sent there reach a server that no longer serves the domain, for as long as section 3's line states. Keeping it serving would take a wait inside the change, or a completing change after it, which is the machinery this record cut. A domain whose records you keep has the leaving flow, which keeps a server serving until DNS stops pointing at it.

### 5. The record keeper's count of live siblings

`Records.keep` withdraws a failing server's record only while a sibling of its name and type is live. It counts a sibling live with a standing that's healthy or unknown. That's failover, not a change the guard sees, but it can take out the last record the guard would have counted. So the count changes, one condition and no new state:

- **Slice 1:** a sibling counts as live only with a known healthy standing. An unknown sibling keeps the failing server's record in DNS, as a lone record is kept today. This closes the risk on main for IPv4, and for IPv6 measured over IPv6. Where the control server has no IPv6, an AAAA's standing is borrowed from its server's IPv4 looks; for the keeper's failover, that borrowed standing keeps counting as main has it, a known one or an unknown one, so a failing server's AAAA still comes out on such installs (the lead's decision, amended above). The guard never counts it as proof.
- **Slice 2:** a look over IPv6 from another server replaces the borrowed standing, for the keeper and the guard alike. Where it proves a server's IPv6, the keeper doesn't withdraw its AAAA because its IPv4 failed, as borrowed evidence never outweighs proof of the family itself.

### 6. Keys and receipts

- **No key confirmation is forgotten** when a server leaves a route. A pair stays in `certificates.confirmed` until the server is gone (`forgetRemoved`, `internal/control/certificates/manager.go:1060`), as on main. So a shared holder that another route on the same server uses keeps its confirmation.
- **Delivery follows placement.** `Manager.wants` gives a server what its placed routes want, so a departed route's holder leaves its next set only where nothing else there wants it. Delivery replaces the whole set from that (`deliver.go:79`).
- **No re-key or revocation** for an ordinary departure. Removal and compromise keep ADR 0088's.
- **DNS receipts** follow placement as main has them. This record adds no receipt state.

The key-approval redesign stays its own record (Out of scope).

### 7. What a person sees

- **The plan sheet.** A refused plan's callout: "This leaves example.com without a server on IPv6" and "No other server is shown to serve it.", with **Stop serving anyway**, which asks for the fingerprint's first eight characters. A passing plan that drops a server keeps section 3's line about when visitors stop being sent there.
- **Traffic path.** Each server's row says, per family, whether it's proven, and how long ago it was shown to serve: "Shown serving over IPv6 4 s ago". Where it isn't, it says why, which is what a refusal points at: "Not shown over IPv6: no look over IPv6 from here", "its only working replica is web-2's", "its record isn't live at deSEC".
- **The removal and drain sheets** show the refusal where their plan would be, with **Stop serving anyway**, and **Add server** (ADR 0145's offer) where another server could be added.
- **Alerts.** `CONDITION_FLEET_UNPROVEN`: "example.com's recovery waits for a server that serves it over IPv6" and "Visitors on IPv6 may reach no server.", with **Open the plan**.
- **The CLI.** The plan's answer lists the outage lines. `dockwell changes apply chg_… --accept-fleet-outage 3f9a2c1d` applies a refused plan.

Every line keeps `design/system/README.md`'s text budget: a callout is a title and one short sentence, a row's line is a state, an error gives the fact, the consequence and the fix.

### 8. Numbers

Fields added to existing messages, and values added to existing enums, take 820 to 829 in every proto file. They're free on main at `2fa4bf745` and on every open `t3/` branch; 780 to 819 are ADR 0143 to 0146's. New messages number from 1.

- `change.proto`: `Plan.fleet_outage` 820 (bool), `ApplyChangeRequest.accept_fleet_outage` 820 (string).
- `domain.proto`: `TrafficIngress.proven_ipv4_at` 821 and `proven_ipv6_at` 822 (timestamps), and `unproven_reason` 823 (string, the reason's words).
- `specs.proto`: `AlertRule.Condition.CONDITION_FLEET_UNPROVEN` 824, on by default.
- `agent.proto` (slice 2): `Call.fleet_look` 820 and its result 820, with `FleetLookCall` (`domain` 1, `address` 2, `paths` 3) and `FleetLookResult` (`serving` 1, `reason` 2); `Hello.looks_fleet` 821.
- No new RPC and no new control-only message, so no new proto file. No migration: proof lives in memory, and the reviewed outage in the stored plan (`Plan.FleetOutage`).

### 9. Slices

**1. The guard and the outage, where Dockwell keeps the records.**

- In `internal/revision`: `writeRevisions` with `fleetGuard`, the five call sites moved to it, the reviewed outage and its comparison at commit, accepting at apply, and lost-replica recovery's additive half.
- In `internal/control/fleetingress`: `Proof`, `ProvenFor`, verified upstreams read from fresh statuses, the prover with its leased live reads, and `Records.keep`'s count of live siblings.
- In `internal/control/publish` and `dnsproviders`: identity by provider, and the protected families from live reads, receipts and unresolved state.
- The alert, Traffic path's proof, the plan and removal sheets, and the CLI.
- IPv4, and IPv6 where the control server reaches it. Owner-kept and by-hand domains keep main's behaviour until slice 2.

Tests:
- **Writers.** `TestOnlyWriteRevisionsWrites` parses `internal/revision` and fails on any call to `AddRevision` or `PlaceRevision` outside `writeRevisions`, a new `AddRevision` with no placement call included.
- **Paths.** `TestEveryShrinkIsGuarded` is a table with one row per path in section 4, driven through its own entry point. It covers the drain's scheduler-generated edits, `withRoutesFollowing`, a service-only reschedule, `Undo`, a partial join's rollback (one domain started serving, the next failed), a move's Finish and Cancel, and **Serve from one server** through another server's replica.
- **Upstreams.** A change that removes the only working replica a surviving server reaches is refused, though both its looks passed and another of its replicas is placed but unhealthy or its path closed. A status older than `ProvenFor` proves nothing.
- **Protected families.** A live AAAA whose receipt drift marked `unreadable` or `changed` stays protected, and so does a family whose receipt is `writing`, `unsure` or `withdrawing`. A family is dropped only by a live read that finds it absent everywhere it's published.
- **Proof.** An unknown look resets it. A changed address or path set resets it. Two looks are both needed within `ProvenFor`. An IPv4 look never proves IPv6. A standing kept by `Records.look` through unknown looks proves nothing.
- **Live identity.** At commit, under the lease, a record deleted at the provider, its TTL changed, or its provider ID replaced fails proof. A lease lost before the commit transaction refuses the change. A restored snapshot whose receipts say published, with nothing live, fails.
- **Interrupted writes.** A provider delete that succeeded before its receipt's commit failed leaves the guard's next decision to the live read, not the receipt.
- **The outage.** Accepting commits. A grown exposure refuses at commit, and a shrunk one commits with the fingerprint unchanged. Each absolute refusal of section 3 still refuses with the outage accepted.
- **Automatic changes.** Recovery's additive half passes when the whole is refused, and its removal follows once the replacement is proven. A refusal that stays 30 minutes raises the alert.
- **The keeper.** An unknown sibling keeps a failing server's record.
- **Kept as main.** A compromised removal is never refused. A Hetzner entry's membership change is refused by `checkEntryRoute`, and its removal is guarded. A change that touches no fleet domain is never evaluated.
- **Where they run.** The looks against real Caddy and Pebble (`DOCKWELL_TEST_CADDY`, `DOCKWELL_TEST_PEBBLE`), and the live reads against each provider's fake.

e2e: a new `web/e2e/fleet-departure-flow.ts`, desktop and phone:
- a drain refused for IPv6, with its words;
- a drain refused because it takes another server's only working replica;
- Traffic path showing why;
- **Stop serving anyway** with the fingerprint;
- a passing **Serve from every server** without web-2, with its line about when visitors stop being sent there.

**2. Records you keep, records Dockwell doesn't keep, and IPv6 from another server.**

- The address-seen proof with a fresh reading.
- Absence by a conclusive reading, and blind readings keeping a family protected.
- The by-hand rule.
- The automatic owner-kept stop through the guard.
- `FleetLookCall` in the agent, and the control plane's choice of who looks: the leaving server first, then any other with a global IPv6 address.
- The keeper's IPv6 rule of section 5.

Tests:
- a blind or contradictory reading proves nothing, and keeps its family protected;
- an address removed before the first reading proves nothing;
- a change on a by-hand domain always needs acceptance;
- an agent's look is judged as the control plane's, against real Caddy;
- a server without IPv6 is never asked;
- an AAAA proven over IPv6 stays when its server's IPv4 fails.

e2e: `fleet-owner-dns-flow.ts` gains a stop that waits for a proven server.

**`make budgets`.** Slice 1 doesn't touch the agent. The control plane's idle memory doesn't move within noise: proof is a few fields per looked-at server and family, and the guard runs only at plan and commit of a change it looks at. Slice 2 adds one agent call that makes an HTTPS request, which the agent already does for a website's reach check, and runs only while a guard asks.

### The review's findings, answered

Round 1, on `c492c5dc8`:

| Finding | Answered | How |
| --- | --- | --- |
| **H1.** A drain could stop service before DNS was safe; a service-only reschedule could take an off-network server's last replica | By rule | The guard reads the after-state of every item, scheduler-generated ones included, and requires a verified upstream that survives the change for each route (section 2). Refused, a drain needs its outage accepted |
| **H2.** A withdrawn record could bypass the wait; a by-hand address removed before the first reading released at once | By the cut, and by rule | There's no wait and no exemption for a withdrawn receipt. The guard asks whether another server is proven, never whether the leaving one's record is out. For records you keep, proof is an address *seen*, so absence proves nothing; by-hand domains can't be proven |
| **H3.** Replacement identity and completion weren't fenced well enough: TTL, provider IDs, external deletion, restored snapshots, dual-provider moves | By the cut, and by rule | No stored completion exists to restore. Proof is a live read under the lease at commit, by `RRSet.Holds` or the provider's own ID, TTL and value, at every provider and zone that publishes the domain after the change |
| **H4.** Health evidence could be stale; failover could defeat IPv6 protection | By rule | See the re-check's item 4 below |
| **H5.** A rollback didn't prove a server never served | By rule | No exception: a rollback passes the guard like any change |
| **M.** Interrupted withdrawals and restoration | By the cut | Dockwell starts no departure withdrawal and never puts a leaving record back |
| **M.** A Hetzner entry removal could deadlock | By the cut, and by rule | There's no leaving step to go first. A removal is what `checkEntryRoute` allows, and the guard asks of it |
| **M.** The escape and the tests | By rule | See the re-check's items 5 and 6 below |
| **L.** The intended final transition wasn't persisted | By the cut | There's no leaving list for records Dockwell keeps: the change is its own final state, and the guard reads that state |

The re-check, on `e2a358389`:

| Item | Answered | How |
| --- | --- | --- |
| **1. (High)** A surviving server's looks could pass through the leaving replica | By rule | Proof needs, for each route after the change, a fresh, verified upstream on a replica the change keeps, by its open address and path, as `checkDrainCoverage` reads it. Private network membership proves nothing (section 2). Tested by removing the only working replica |
| **2. (High)** Protected families came from published receipts alone | By rule | They come from live reads, receipts in any state and unresolved writes. An uncertain family stays protected until a live read finds it absent everywhere, or the person accepts it (section 1) |
| **3.** A move's Finish and Cancel kept placement and skipped the guard; **Serve from one server** was undefined | By rule | The guard looks at publishing changes as well as shrinks, with proof at each provider and zone that publishes afterwards. **Serve from one server** is proven by the kept server's own replica and a kept record (section 1) |
| **4.** Only the later look had to be fresh; the keeper could withdraw a proven AAAA on borrowed IPv4 | By rule | Both looks fall within `ProvenFor`. The keeper's count of live siblings needs a known healthy standing from slice 1, a risk on main today. In slice 2 a proven IPv6 isn't withdrawn on IPv4's failure (section 5) |
| **5.** Any changed fingerprint was refused, a smaller outage included; which refusals are absolute | By rule | The reviewed outage is kept apart from the fingerprint and compared at commit: grown refuses, same or smaller commits. Section 3 lists the publisher's and engine's refusals that accepting never passes |
| **6.** A recovery could stall; the rollback's **Undo** needed an applied change | By rule | Recovery's additive half goes first, and its removal follows once proven. An automatic change refused for 30 minutes raises `CONDITION_FLEET_UNPROVEN` with **Open the plan**. A rollback offers a fresh membership edit, not **Undo** |
| **7. (Low)** Cache duration | By rule | Counted from the record's withdrawal, not the placement drop, from the TTL read live. Proxied Cloudflare records name no cache window (section 3) |

### Out of scope, and where it goes

- **Servers that are never ingress,** a later record: the host's setting, the join ticket's durable choice, the host's projection carrying it, and placement checking it inside the commit. ADR 0145's list of those requirements stays theirs.
- **The certificate-key approval redesign,** its own later record, with ADR 0145's requirements for it.
- **Keeping a leaving server serving while caches expire,** for records Dockwell keeps. If owners find the window too much, a later record can add it, with this record's reviews in hand.
- **A peer look in steady state** for the keeper's own AAAA records beyond section 5's rule: ADR 0143 dropped it.

### Open questions

- **Changes in the first seconds after a start** are refused until two looks have run, about 10 s. If that bites automatic changes, ADR 0120's start hold could cover them too.
- **A recovery's extra replica** stays placed until the replacement is proven or the lost server is back. If that runs long on small fleets, the alert is where a person decides.

## Alternatives considered

- **Orchestrating the departure,** as the first draft did: the keeper proving a replacement, withdrawing the leaving record, waiting its TTL, then a completing change. The review found highs in each piece of state it added. A refusal keeps nothing that can go stale.
- **A check in each path.** That's how a path the check didn't see came about. One function writes revisions, and a test fails on any other writer.
- **Proof by looks alone.** A server can answer its looks through the replica that's leaving. Proof needs a verified upstream that survives the change.
- **Proof from the keeper's standing.** It's sticky through unknown looks, and borrows IPv4 for IPv6. Proof has its own evidence, bound and fresh.
- **Proof from receipts, or from `ownsLive`.** A receipt says what Dockwell last wrote, not what the provider holds, and `ownsLive` leaves out the TTL. The live read under the lease is what's checked.
- **Protecting only the families with a published receipt.** A receipt drift marked unreadable or changed can stand for a live record. An uncertain family stays protected.
- **Guarding only changes that shrink placement.** A move's Finish keeps placement and moves where the domain is published. Publishing changes are guarded too.
- **Exempting rollbacks or servers that "never served".** Nothing durable shows a server never served, as the keeper reads placement as it's committed. So no change is exempt but a compromised server's removal.
- **Putting the outage in the fingerprint.** Any change of live state would then refuse an accepted plan, a smaller outage included. The reviewed outage is kept and compared instead.
- **An accepted outage by a separate field on each plan RPC.** Acceptance belongs to the plan the person read, so it's typed against that plan's fingerprint at apply.
- **Letting automatic changes accept, or retry silently.** An outage is a person's to accept. The additive half goes first, and a refusal that stays raises an alert.
- **Letting a compromised server wait for proof.** A server that may be in someone else's hands is detached at once, whatever it leaves unserved.

## Consequences

- No change takes the last proven server of a family from a fleet domain, or a family whose state Dockwell can't tell, without a person accepting the outage it states.
- A proven server serves through something that survives the change, shown by a look of the family within 15 s, its own status, and its record read live under the lease.
- Every write of a revision goes through one function and one guard, and a test fails on any other writer.
- An accepted outage holds as long as the exposure doesn't grow. The publisher's own refusals can't be accepted past.
- Automatic changes never accept: recovery adds first, and a refusal that stays raises an alert.
- The record keeper no longer counts an unknown sibling as live.
- On a control server without IPv6, a change the guard looks at, on a domain that must protect IPv6, needs its outage accepted until slice 2.
- Visitors may still be sent to a leaving server until its record comes out, and for up to its TTL after; the plan says so.
- A compromised server is still detached at once.
- No migration, no new table, no new RPC. The agent changes only in slice 2.
