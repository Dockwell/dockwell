# 0143. Fleet domains at any DNS provider

- Status: Proposed
- Date: 2026-12-18
- Revised: 2026-12-19, after review round 1: probes that can't delete anything and run only in an admin's check; challenge routes per token; key approval before a returning server is sent a key; owner-DNS states, TTLs and clocks defined and persisted; deSEC's account budget; structured credentials and name-scoped reads.
- Revised: 2026-12-19, after review round 2: HTTP-01 members by assigned address and acknowledged challenge, the pre-check advisory, the CA judging what the control server can't reach, and main's retry cap kept; a leaving server needs the private network; scope results kept by credential; a hold after a restore.
- Revised: 2026-12-19, after review round 3, by the lead's decision: the four new providers sit behind an interface with no unguarded write, and the record keeper, publishing and DNS-01 call only it; Cloudflare's and Hetzner's code stays as it is, its hardening a separate issue; moves, release, take-back, take-on and cloud entries are out of scope for the new providers; four slices.
- Revised: 2026-12-19, after the narrow check: a create whose outcome Dockwell can't tell is proven by a marker written in the same atomic request, or else held, never taken as Dockwell's; RFC 2136 guards value and type atomically, not TTL; owner-kept records only after the zone is disconnected; moves to or from the new providers refused with their own words; the restore hold on `Extract` alone.
- Amends [ADR 0120](0120-fleet-ingress.md) (its deferred HTTP-01 answered by any ingress, and records at providers other than Cloudflare), [ADR 0136](0136-provider-neutral-dns-and-hetzner-dns.md) (the provider-neutral layer), [ADR 0138](0138-moving-a-live-fleet-domain-between-dns-providers.md) (moves and releases are refused for the new providers) and [ADR 0088](0088-certificates-by-dns-01-and-wildcard-domains.md) (how a fleet certificate is proven).

## Context

A fleet route serves one domain from replicas on several servers, each ingress for it ([ADR 0120](0120-fleet-ingress.md)). Today it works only when the domain's zone is at Cloudflare or Hetzner DNS: `internal/revision/certificates.go` (`checkFleetProof`) refuses a fleet route with no provider to prove its certificate, so everyone else gets "served from one server", and replicas elsewhere get no traffic from the domain.

The PRD's "Fleet routing" section promises the default entry for 2 to 10 servers at "the provider you already use (Cloudflare, Route 53, Hetzner DNS, DigitalOcean, deSEC, or any RFC 2136 server)", and certificates "by DNS-01 through the integration, or HTTP-01 answered by any ingress". The Network row "One domain routed to replicas on many nodes, health-checked, with DNS and load-balancer provider integrations" is the gap.

Two things stand between a zone anywhere and a fleet domain:

1. **The certificate.** A fleet certificate is ordered once by the control plane and pushed to every ingress (`certificate.FleetHolder`). It is proven by DNS-01 only, through a connected provider.
2. **The records.** The record keeper (`fleetingress.Records`) writes, withdraws and restores one `A` or `AAAA` per serving server, through `dnsproviders.RecordAPI`. Cloudflare and Hetzner mark Dockwell's records with a comment (`dockwell <install-id> <route-id>`), which drift (`publish.driftZone`) and the guarded deletes of ADR 0136 and 0138 read to tell Dockwell's records from anyone else's.

`RecordAPI` has unguarded writes: `CreateRecord` and `Delete` by ID, and `RecordsCommented` for finding records by comment, and the paths built on them adopt or remove records by value or comment. Review of this record found gaps in those paths on main: a move's conflict deletion, orphan cleanup, cloud entry creation, put-back ignoring ID and proxied state, recovery by comment, and a Hetzner change that times out and lands after a release. They exist today, for Cloudflare and Hetzner, and are a separate hardening issue. This record doesn't build new providers on them.

What exists to build on:

- ADR 0136's factory registry (`Providers.Factories`) and capability checks, and ADR 0138's `DelegationReader` (public delegation, direct authoritative lookups over `golang.org/x/net/dns/dnsmessage`).
- The agent's Caddy already installs a one-off HTTP-01 challenge route for a forced renewal (`caddy.installHTTP01ChallengeRoute`, a terminal `static_response` prepended to the HTTP server).
- The control plane's ACME client is `golang.org/x/crypto/acme`, which answers HTTP-01 as readily as DNS-01.
- A restore already holds what it mustn't do on its own: `controlbackup.extract` runs `HoldGitHookRegistrationsInSnapshot` on the staged copy before it's renamed into place.

This record decides how Dockwell serves a fleet domain whose zone is anywhere: through four more providers, built safe from the start, or with no connected zone at all.

## Decision

### 1. Two ways for any zone

A fleet domain is served one of two ways, and the plan says which:

- **Dockwell keeps the records:** a connected provider writes and withdraws each server's record within 30 s, and proves the certificate by DNS-01. Cloudflare and Hetzner do so as today; this record adds RFC 2136, deSEC, DigitalOcean and Route 53 (sections 2 to 4).
- **You keep the records** (new, `RouteFleet.owner_dns`): no zone is connected, and the domain was never published through any provider. The certificate is proven by HTTP-01 answered by every ingress (section 5), and Dockwell shows the exact records to set, checks them live against public DNS, and says when they go stale (section 6).

`PlanFleetDomain` picks for itself: the zone's connected provider when one covers it (ADR 0136's and 0138's picking, unchanged), otherwise "You keep the records" for a domain no provider ever published. A domain published through a provider, or released from one, keeps its records and renewal as it has them. It never asks which unless two providers tie, as today. A wildcard fleet route (`*.preview.example.com`) needs DNS-01, so with no connected zone it's refused: "*.preview.example.com needs a connected DNS provider. Without one, its certificate can't be issued. Connect the zone in Integrations."

### 2. Providers, and their order

Ranked by how many owners each unblocks, against how small its client is:

| Order | Provider | Who it unblocks | Client | Records | Guard | TTL floor | Request limits |
| --- | --- | --- | --- | --- | --- | --- | --- |
| 1 | RFC 2136 with TSIG | BIND, Knot, PowerDNS, Technitium, and the self-hosted DNS behind many home and small-office setups | `github.com/miekg/dns`, update and query | Per RRset, values added or removed one by one | Atomic: prerequisites (RFC 2136 section 2.4) | The server's, usually none | No protocol limit; one update in flight per zone |
| 2 | deSEC | Free DNSSEC hosting, popular with self-hosters | Standard library REST, about 6 endpoints | Per RRset, replaced whole | Read, check, write under a lease | `minimum_ttl` per domain, set by deSEC (900 or 3600 in practice) | Writes 2/s, 15/min, 100/h, 300/day per domain; reads 10/s, 50/min; 2,000 requests a day per account, all kinds |
| 3 | DigitalOcean | Droplet owners whose domains are in DigitalOcean's DNS | Standard library REST, about 5 endpoints | Per record, by ID | Read by ID, check, write under a lease | 30 s | 250/min, 5,000/h per token |
| 4 | Route 53 | AWS accounts | `github.com/aws/aws-sdk-go-v2/service/route53` | Per RRset, changed in an atomic batch | Atomic: a `DELETE` must match the RRset exactly | None | 5 requests/s per AWS account; one pending change per zone |

RFC 2136 goes first: one client covers every self-hosted server, and its guards are atomic. Route 53 goes last: its client is the largest dependency and its rights are the hardest to set up and to prove, though it unblocks many owners. Porkbun, Gandi LiveDNS and OVH are later work on the same interface: each is a small REST client, but Porkbun's 600 s TTL floor and OVH's signed requests make them a poorer fit for fleet records now.

deSEC's limits and token policies were read from its documentation (`desec.readthedocs.io`) on 2026-12-18, and again for slice 3 on 2026-12-19, unchanged; DigitalOcean's limits (250 a minute, 5,000 an hour per token) were read from its API reference for slice 3, and its reference states no TTL floor, so the 30 s here is the fake's; the others' are as known when this was written and weren't read again for it. Each client reads its provider's documentation again when it's built, and the slice's tests pin what it assumes.

### 3. The guarded interface

The four new providers don't implement `RecordAPI`. They implement `dnsproviders.Guarded`, which has no write that isn't guarded, and nothing that finds or removes records by pattern. The record keeper, fleet publishing, drift, the connection check and DNS-01 call only `Guarded` for these providers: `publish.Publisher` and `certificates.solver` branch once on it, into code of their own (`publish/guarded.go`, `certificates/guarded.go`). Cloudflare and Hetzner keep their code as it is.

#### What it is

```go
// Identity is everything a receipt knows of one record: what a guarded write
// must find before it changes anything.
type Identity struct {
	Kind, ZoneID, Name, Type, Value string // Value canonical
	TTL                             int
	ProviderID                      string // the provider's record ID, where it has one
}

// RRSet is one name and type as the provider holds it now, with what the
// provider gives to compare against: its values and TTL, and its record IDs.
type RRSet struct {
	Name, Type string
	TTL        int
	Values     []string          // canonical, sorted
	IDs        map[string]string // value to the provider's record ID, where it has them
}

type Guarded interface {
	Zones(ctx context.Context) ([]Zone, error)
	Read(ctx context.Context, zone Zone, name, typ string) (RRSet, error)
	ReadNames(ctx context.Context, zone Zone, names []string) ([]RRSet, error)
	// Create adds want to the RRSet only if it's still expect.
	Create(ctx context.Context, zone Zone, want Identity, expect RRSet) (Identity, error)
	// SetTTL changes the TTL of the RRSet holding id only if it's still expect.
	SetTTL(ctx context.Context, zone Zone, id Identity, ttl int, expect RRSet) (Identity, error)
	// Delete removes id only if the RRSet is still expect, and, with keepOne,
	// only if another value stays.
	Delete(ctx context.Context, zone Zone, id Identity, expect RRSet, keepOne bool) error
	// Apply makes several such changes in one zone as one request, all or none.
	Apply(ctx context.Context, zone Zone, changes []Change) error
	Check(ctx context.Context, zones []Zone) ScopeResult
}
```

Every write names the identity it changes and the RRSet it read. There's no `Delete(id string)`, no create without an expected RRSet, and no listing by comment.

#### How each provider keeps the guard

- **RFC 2136, atomic for value and type.** Each write is one update message whose prerequisite is the RRSet as `expect` has it, by value (section 2.4.2), or "RRset does not exist" (section 2.4.3) when `expect` is empty. The server applies the update only if the prerequisite holds, so the compare of values and the write are one step. `keepOne` is part of the same compare: the prerequisite names the other values. **TTL isn't compared:** section 2.4.2 matches RRs by name, type and data, and ignores TTL. So a TTL someone changes at the server between Dockwell's read and its write isn't caught by the prerequisite, and Dockwell's write sets the RRSet's TTL to the one it wants (section 3.4.2.2 gives an RRSet one TTL). Drift reads the TTL back afterwards, and a TTL Dockwell didn't set reads as the record changed, so the race is seen within one drift interval, never silently kept.
- **Route 53, atomic.** Each write is one change batch: `DELETE` the RRSet exactly as `expect` has it (values and TTL), `CREATE` it as it should be. Route 53 refuses a `DELETE` that doesn't match exactly, and applies a batch whole or not at all.
- **deSEC and DigitalOcean, read, check and write under a lease.** Neither offers a conditional write. Under the RRSet's lease (below), the client reads it again, compares it with `expect` (and on DigitalOcean, the record ID and the value it holds), and only then writes: deSEC a whole-RRSet `PATCH`, DigitalOcean a create, a `PUT` by ID or a `DELETE` by ID. The gap against a writer outside Dockwell, between that read and the write, is stated as Hetzner's is (ADR 0136); between Dockwell's own writers there's none, as they all hold the lease.

#### What an answer means

- **The RRSet isn't `expect`, and Dockwell's value is still there as its identity has it:** `ErrRRSetChanged`. Nothing is written. The receipt keeps its state, the RRSet is read again, and the write is retried on the next tick, on its scope's backoff.
- **Dockwell's value is gone, or any field of its identity changed** (TTL, and the record ID where there is one; on RFC 2136, the TTL as drift reads it, as its write can't compare it): `ErrNotOurs`. Nothing is written. The receipt is marked `changed`, drift and Activity say so (`cloudflare.let_go` with `drift = true`), and Dockwell writes that name and type no more until a person removes the domain or the other record.
- **The last value, with `keepOne`:** `ErrLastLiveRecord`, as today. The compromised-server fallback (ADR 0136) deletes with `keepOne` false; it still names the identity and the RRSet.

#### Records Dockwell didn't make

Nothing is adopted. A record is Dockwell's only by a receipt Dockwell wrote when it created it.

- **Publishing a domain at a new provider** reads every target name and type first (`ReadNames`). If any holds a record that isn't Dockwell's (`A`, `AAAA` or `CNAME` at the name; for DNS-01, records at `_acme-challenge` are left alone, as a challenge is added beside them), the plan refuses, naming it: "www.example.com already has an A record at deSEC that Dockwell didn't make. Dockwell can't publish example.com there without replacing it. Remove it at deSEC, then plan again." A domain no provider has published may instead keep its records with its owner: the plan says how, "To keep example.com's records yourself, take example.com's zone off the deSEC connection in Integrations, then plan again.", as "You keep the records" is only for a domain no connected zone covers (section 1). It takes nothing on, and replaces nothing.
- **Restoring a server** whose value someone else has put back at the name: the RRSet isn't `expect`, and the value isn't Dockwell's by any receipt in a state that could have written it. So the keeper leaves the server withdrawn, writes nothing, and Traffic path says "www.example.com has an A record for 192.0.2.11 at deSEC that Dockwell didn't make. web-2 stays out of Dockwell's records while it's there. Remove it at deSEC." (`TrafficEntry.foreign_records`). A receipt in `withdrawing`, whose own delete may not have gone through, is retried as a delete of its identity, never taken as a new record.
- **Cleanup** (a route's removal, a probe's record, a challenge's `TXT`, one recorded before a crash) deletes the identities it recorded, one by one. Nothing finds records to remove by name pattern, comment or value.

#### Leases

Every write through `Guarded` holds the RRSet's lease, atomic providers included, so two writers in one database never decide from the same stale read:

- **The lease** is a row per RRSet (`dns_rrset_leases`: provider, zone ID, name, type, holder, generation, expiry), taken in a transaction of its own, for 45 s at most. Taking over an expired lease raises its generation. Release removes the row only for the matching random holder and generation. A writer waits up to ten seconds for a busy set. Connection checks take an additional zone key to serialize their SOA comparisons.
- **After taking it,** the holder reads the RRSet's receipts again, and decides from them.
- **Every provider request under it** carries a deadline 10 s before the lease's expiry, under the client's own 15 s bound.
- **The receipt change commits** in one transaction that checks the generation is still the holder's and unexpired. A holder fenced out of its commit leaves its receipt in the state it set before writing (`withdrawing` for a delete, `writing` for a create, new). A `withdrawing` receipt is reconciled by reading the RRSet: its value gone is withdrawn, its value there is a delete to retry. A `writing` receipt is reconciled only as below, never by a matching value alone.
- `Apply` takes every lease it touches, in name order.

#### A create whose outcome Dockwell can't tell

A create's request can be cut off before it lands or after, by a crash, a timeout or a lost answer. A value at the name that matches the identity then proves nothing: the owner may have put the same address and TTL there by hand. So a create fails closed:

- **A marker in the same atomic request, where the provider has one.** Before it sends a create, Dockwell saves a random nonce in the `writing` receipt. RFC 2136's update message, Route 53's change batch and deSEC's bulk `PATCH` each also add a `TXT` at `_dockwell-create-<nonce>.<zone>`, in the same request, which the provider applies whole or not at all. A name no owner would write, so its presence proves the create landed and its absence proves it didn't. Once the outcome is known, a guarded delete of that one identity removes the marker. Dockwell checks an absent marker again two minutes after the attempt's deadline. If the value is also absent it can drop the attempt. It keeps the nonce for drift checks for 24 hours in case the request lands late.
- **Retry a failed marker read.** A transient error leaves the receipt `writing` with its nonce. A late matching marker proves the original attempt, even during a hold. Dockwell commits that receipt before removing the marker.
- **Otherwise, held.** DigitalOcean creates one record per request and answers with its ID; an answer lost leaves no ID and nothing atomic to look for. Its `writing` receipt, or a receipt whose marker is conclusively absent after the window while the value exists, becomes `unsure`: Dockwell never deletes, rewrites or adds to that RRSet while it is, and the record keeper treats that server's record as neither published nor withdrawn.
- **One state, with one action.** Traffic path shows "Dockwell can't tell whether it made the A record for 192.0.2.11 at www.example.com. It won't change that name until you decide. Remove the record at DigitalOcean if it isn't yours, or remove example.com from Dockwell to leave it as it is." with **Check again**, which reads the RRSet: the value gone drops the receipt, and writes resume. Removing the domain deletes only the records Dockwell proved it made.
- The markers need `TXT` writes below the zone and live for seconds. The RFC 2136 probe confirms a no-op deletion only, so the update policy must also allow adding them. They aren't an ownership marker kept beside every record, which is rejected below.

#### Reads scoped by name, and drift by receipt

`Guarded.ReadNames` reads the names it's given. RFC 2136 can't list a zone without a transfer, and the key needs no `AXFR` right, so it answers by direct `RD=0` queries to the primary, signed with the key, one per name and type. Drift for a guarded provider reads the names and types its receipts hold, and nothing else; deSEC, DigitalOcean and Route 53 may read them from one zone listing, filtered to those names.

#### Batches, the TTL floor and record identity

- **One request per zone per tick.** The record keeper groups by provider and zone (ADR 0138 section 4). Each tick's changes for a guarded zone go as one `Apply`: one RFC 2136 update message, one deSEC bulk `PATCH /domains/{name}/rrsets/`, one Route 53 change batch, DigitalOcean's as sequential writes under the leases. A refused batch is split once into its changes, each retried on its own backoff.
- **A TTL floor (`Zone.MinTTL`).** Read from the provider (deSEC's `minimum_ttl`; DigitalOcean's 30 s; none elsewhere). A fleet record takes the larger of 60 s and the floor. The plan and Traffic path say so where it's above 60 s: "deSEC keeps example.com's records for at least 3600 s, so a server that fails can stay in some visitors' DNS for up to an hour. Ask deSEC to lower the domain's minimum TTL."
- **Receipt IDs** are global (`cloudflare_records.id`), so they're deterministic from the identity: `<kind>:<zone-id>:<name>:<type>:<base64url(canonical value)>`. DigitalOcean's record ID isn't in the key, as a receipt is written, in `writing`, before DigitalOcean answers with one; it's kept beside it (`cloudflare_records.provider_record_id`, slice 3) and every write compares it.
- **Zone identity.** A guarded zone's ID is the provider's where it has one (deSEC's and DigitalOcean's domain names, unique per account; Route 53's hosted zone ID). An RFC 2136 zone's is `rfc2136:<connection ID>:<apex>`, so it doesn't change when the connection's server address does. One RFC 2136 connection may hold an apex at a time; a second naming it is refused, naming the first.

#### Zones, pagination and nameservers

- `Zones` lists the zones a credential reaches: deSEC's `GET /domains/` (500 per page, cursor links), DigitalOcean's `GET /v2/domains` (pages of 200), Route 53's `ListHostedZones` (markers of 100, private hosted zones left out). RFC 2136 has no zone list: the connection names its zones, and each is checked with an authoritative `SOA` query.
- `Zone.Nameservers` comes from the zone's apex `NS` (RFC 2136, by query), Route 53's delegation set, and the fixed sets of deSEC (`ns1.desec.io`, `ns2.desec.org`) and DigitalOcean (`ns1`, `ns2`, `ns3.digitalocean.com`), for ADR 0138's picking by public delegation.

#### What the new providers don't do yet

Each is refused in the plan with the fact, the consequence and the fix, and a later record can add them once main's guards are hardened:

- **Moves between providers (ADR 0138),** to or from a new provider, in either direction, whether started from Traffic path (`PlanDnsProviderMove`) or by an edit that names the other provider directly. Main's refusal of a direct switch (`publish.providerMoveRefusal`) tells a person to "Open Traffic path to move it"; where either side is a guarded kind it says instead: "Moving example.com from Hetzner to deSEC isn't supported yet. Its records stay at Hetzner. Keep it there, or remove the domain and add it again at deSEC." Traffic path offers no move to or from a guarded provider, and `PlanDnsProviderMove` refuses one, as it refuses joining an active move whose other side is one. Removing and adding again leaves the name without records between the two changes, and the plan says so.
- **Release DNS management, take-back and take-on:** "Dockwell can't hand deSEC's records for example.com over to you yet. They stay Dockwell's. Remove the domain to stop Dockwell managing them."
- **Cloud entries** (a load balancer or floating IP, ADR 0125): "Route 53 can't hold a cloud entry's records for example.com. Its load balancer can't be published there. Publish example.com through Hetzner DNS or Cloudflare to use one."

#### Request budgets, persisted

ADR 0136's cooldown, keyed by kind and token hash, becomes, for guarded providers, a budget of windows kept in the store (`dns_quota_windows`: scope, window, start, count), so a restart doesn't forget what a rolling window has spent.

- **Scopes.** A budget is kept per scope the provider limits by: per deSEC domain for writes, per deSEC account for reads and for all requests, per DigitalOcean token, per AWS account (from `sts:GetCallerIdentity`, so two keys on one account share it).
- **An account Dockwell can't see.** deSEC tells a token its account only if the token may read it (`GET /auth/account/`), which a restricted token can't, nor, by deSEC's documentation, any token without `perm_manage_tokens`: so the token section 4 recommends always counts as unknown. Such a token's requests are counted once, in one pool for every unknown-account token, and go only if the pool and each known deSEC account have room. Each known account's windows also sum the pool, so what a token spent before its account was known, or while it couldn't say, still counts for that account, once. That can only overcount.
- **Counting.** Each request is counted before it's sent, in every window of every scope it counts against, reads and writes together. Each client paces itself under its limit before the provider refuses: Route 53 at 4 requests a second per account, deSEC at 1 write a second and 12 a minute per domain and 40 reads a minute per account. `PriorRequestNotComplete` on Route 53 is a retry after 1 s, not a failure.
- **Reserves.** Where a provider has a daily cap, it's split into shares that nothing else may spend: a share for the record keeper's withdrawals and restores, a share for DNS-01, a share for drift and live checks, and the rest for plans, connection checks and **Check again**. Section 7 gives deSEC's numbers.
- **One gate.** Every deSEC and DigitalOcean request, discovery, token checks, probes and drift included, goes through one gate, which in order takes the share the caller named at its entry point, counts the request in every window it could count against, sends it, and keeps a 429's `Retry-After` for its scopes before returning. The HTTP side sends nothing the gate didn't mark. Requests whose scopes can overlap (every deSEC request, through the pool; each DigitalOcean token's) go through one at a time: the scopes are chosen, checked and counted in one write transaction, again after any pacing wait, and a 429's hold is saved from its headers, before its body is read, in a context its request's cancellation doesn't reach. A hold carries over to an account that becomes known, a deSEC write's 429 holds its account as well as its domain (deSEC doesn't say which limit it hit), and `Retry-After` and reset times are bounded to a day.
- **Never lower than what could have been spent.** A window is never reset below an upper bound on what Dockwell may have spent in it. After a restart the stored counts stand. After a restore (below), each window holds the snapshot's counts plus, for the time between the snapshot and resuming, the most Dockwell's own pacing could have sent in the part of that time the window covers, bursts and every kind of request it counts included, capped at the window's limit.

#### After a restore

Leases fence writers on one database, not a control plane running from an older copy of it. So:

- **A restored database holds DNS writes through `Guarded`** until an install admin resumes them. `controlbackup.extract`, when it restores a bundle (`Extract`), sets `dns_guarded_held` in the staged copy after the bundle is verified and before it's renamed into place, as it holds Git hook registrations, so an extraction that fails or is undone leaves nothing behind. It changes that one setting alone: no receipt, lease, move row (ADR 0138's `dns_provider_moves`) or planned change. Only `Extract` sets it. A control-plane move and its undo (ADR 0126) open their bundles with `ExtractWithKeyFile` (`controlmove/receive.go`, `controlmove/undo.go`), and `ExtractWithKey` is the same path; none of them sets it, as the move stops the old control server itself and an undo goes back to it. The hold is a flag `extract` takes from `Extract` alone.
- While held, no write is sent through `Guarded`: not the record keeper, not a change's provider step, not DNS-01. Reads go on. Cloudflare and Hetzner aren't held, as their code doesn't change here.
- Integrations and Traffic path show "DNS changes at RFC 2136, deSEC, DigitalOcean and Route 53 are paused after the restore. Dockwell writes no records there until you resume. Stop the control plane this came from, then resume." with **Resume DNS work** (install admin, passkey).
- **Resuming** discards every lease, sets every budget window as above, and tries to read every guarded zone's receipts before the record keeper writes. The response names any zones it couldn't read. Each write still needs a fresh guarded read. A certificate due meanwhile renews from DNS-01's reserve once resumed; ADR 0088's renewal window is 30 days, so a hold of days loses nothing.
- Snapshots copy `dns_rrset_leases` empty.

### 4. Credentials and scope

Every credential is a `dns.provider` field marked `(sensitive)`, sealed at rest as every sensitive field is, held by the control plane alone and sent to no agent. The agent build links none of these clients (section 9).

**Structured credentials.** TSIG needs a server, key name, algorithm and secret, and Route 53 a key pair and hosted zone IDs, each in a message of its own on `DnsProvider` (section 11). Factories for guarded providers take the opened spec (`func(Credentials) (Guarded, error)`), and `Providers.OpenGuarded(ctx, saved)` builds one.

- **Nothing secret is served.** Every place a `DnsProvider` is served (`DnsProviderInfo`, a resource read, a plan's field changes, Activity, the CLI's render) leaves out every `(sensitive)` field at any depth, the nested `DnsProviderRfc2136.secret` and `DnsProviderRoute53.secret_access_key` included. A test walks the descriptors and fails on a sensitive field that reaches any of them.
- **What an edit keeps.** An update that leaves a nested secret empty keeps it, as `api_token` is kept now; one that changes the server, key name, access key ID or zones without giving its secret again is refused, so a secret never stays behind for a different key.
- **A rotation** (a new key or token, a new server for the same RFC 2136 zones) keeps the zone identity and only proves scope again: the check runs on the new credential, and every receipt's RRSet must read back through it as its identity has it, or the rotation is refused, naming the record. What's a rotation is decided by a fingerprint over every credential field of the provider's message (`dnsprovider.CredentialFingerprint`), with a test that fails on a credential field left out.

**Where probes run.** Every probe below runs only in an install admin's connection check (connecting, rotating, or **Check again** in Integrations), never while a developer plans. A plan reads the last check's results. A step that writes a name and type the check didn't prove carries a note, not a refusal: "Dockwell hasn't confirmed the key can update A records at www.example.com. If the server refuses, the change stops there and the records stay as they were."

**What a probe can touch.** Each probe uses a name of its own, `_dockwell-check-<random>.<zone>`, so it has no siblings to disturb and nothing of the owner's to delete. Its cleanup deletes the identity it wrote, through `Guarded`.

**What a result means, and where it's kept.** A probe proves the operation it made, at the kind of name it made it at; anything else is `Unknown`, shown as such, never `Has`. Each result is kept (`dns_scope_checks`: connection, credential fingerprint, zone, type, operation, name scope, state, checked at), and a result whose fingerprint isn't the connection's current one is `Unknown`, so a rotated key starts unproven.

| Provider | What Dockwell asks for | What the check proves, and how | What stays unknown |
| --- | --- | --- | --- |
| RFC 2136 | A TSIG key (`hmac-sha256` by default; `hmac-sha384` and `hmac-sha512` taken; MD5 and SHA-1 refused) allowed to update `A`, `AAAA` and `TXT` in its zones alone. The sheet offers **Copy BIND policy** and **Copy Knot ACL** for the zones entered, such as `update-policy { grant dockwell. subdomain example.com. A AAAA TXT; };`. PowerDNS can't limit a key by type, and the sheet says so. | **The key:** a signed `SOA` query; a TSIG failure is `NOTAUTH` with the TSIG error set (`BADKEY`, `BADSIG`, `BADTIME`), each with its own message. **Authority:** `NOTAUTH` with no TSIG error says the server isn't authoritative for the zone: "ns1.example.com isn't the primary for example.com. Dockwell can't update its records there. Enter the zone's primary server." **Read:** signed `A`, `AAAA` and `TXT` queries at the apex. **A no-op update of each type, accepted:** one update per type at `_dockwell-check-<random>`, with the prerequisite "name not in use" (section 2.4.5) and an update that deletes that type's RRset there. If anything is at the name the prerequisite fails with `YXDOMAIN` and nothing changes; if it's empty there's nothing to delete. `REFUSED` says the key may not make that update there; `NOERROR` says the server accepted that no-op update at that name, and nothing more. The `SOA` serial is read before and after, and a serial that moved fails the check. | Adding records; any update at another name, a named host above all (`grant ... name www.example.com.`). Where the policy is the sheet's copied one, BIND and Knot grant by type, adding and deleting alike, and the sheet says the result holds on that basis alone. |
| deSEC | A token with no `perm_manage_tokens`, `perm_create_domain` or `perm_delete_domain`, restricted by policies: a default policy with no write, and write on `A`, `AAAA` and `TXT` for each of its domains. Recommended: `allowed_subnets` set to the control server's addresses. | **No token management:** `GET /auth/tokens/` answering 403; a 200 sets `MakesTokens`, and the panel warns. **Read:** one RRset listing per domain. **TXT write below the domain:** a `TXT` at `_dockwell-check-<random>`, deleted at once. | `A` and `AAAA` writes, which policies grant by type; any write at a name a policy names alone. deSEC lets no token without `perm_manage_tokens` read its policies. |
| DigitalOcean | A custom-scoped token with `domain:read` and `domain:update` alone. DigitalOcean's OpenAPI spec takes `domain:update` for creating and deleting a record as well as changing one (`domains_create_record.yml`, `domains_delete_record.yml` in `digitalocean/openapi`, read 2026-12-19), while `domain:create` and `domain:delete` would also create and delete whole domains. DigitalOcean can't limit a token to one domain. | **Read:** `GET /v2/domains` and one records page. **Delete and update, with no write:** a `DELETE` and a `PUT` of record `0`, which can't exist: `403` lacks the scope, `404` has it, as DigitalOcean checks a token's scope before the record (which the fake pins). Without delete nothing is written. **Create:** a `TXT` at `_dockwell-check-<random>`, deleted at once. DigitalOcean's scopes don't tell record types or names apart, so each right proven by the `TXT` holds for `A` and `AAAA` too. | Nothing beyond that documented inference and the scope-before-record order, which the fake pins. |
| Route 53 | An IAM user's access key with a policy on the chosen hosted zones' ARNs alone: `route53:GetHostedZone`, `route53:ListResourceRecordSets`, `route53:ChangeResourceRecordSets`, the last limited by `route53:ChangeResourceRecordSetsRecordTypes` to `A`, `AAAA` and `TXT`; plus `route53:ListHostedZones`, which can't be limited to a zone and is optional: without it, the sheet takes hosted zone IDs instead of offering a picker. The sheet offers **Copy IAM policy** for the zones chosen. | **Who:** `sts:GetCallerIdentity` names the principal; an account root key sets `MakesTokens` and is refused, as a Cloudflare Global API Key is. **Read:** `GetHostedZone` and `ListResourceRecordSets` with `MaxItems` 1, each called, as one doesn't prove the other. **Change rights at a new name:** a real `TXT` write at `_dockwell-check-<random>`, deleted at once. | `A` and `AAAA`, and rights at the route's own names where the policy limits names (`route53:ChangeResourceRecordSetsNormalizedRecordNames`), until the batch probe below is confirmed; `UPSERT`, which Dockwell doesn't use. |

**Route 53's batch probe, behind a gate.** One change batch at `_dockwell-check-<random>` that `CREATE`s a `TXT`, an `A` and an `AAAA` and `DELETE`s a `TXT` that doesn't exist would prove those actions and types at a new name with no write, if IAM authorizes a whole batch before Route 53 validates it. The gate is `route53BatchProbe` in `internal/control/dnsproviders/route53.go`, off by default. It replaces the real write only once the manual AWS check of section 10 confirms that.

Route 53 never reads ambient credentials: no environment, shared config or instance metadata (the clients are built from `aws.Config` with a static credentials provider, not `config.LoadDefaultConfig`). A test binary already refuses a metadata service. Assuming a role with an external ID is later work, as it still needs a key to start from.

RFC 2136 reaches its server through `netguard` like every other outbound request. A server on a private address is common for BIND at home, so an install admin may allow private addresses for this connection on its sheet, as for other admin-set targets; the mesh's ranges stay refused (`netguard.RefuseMesh`).

### 5. The certificate without a connected zone: HTTP-01 on every ingress

The fleet certificate (`fleet.<domain>`) is still ordered once, by the control plane, and pushed to every ingress sealed to its stream. Only its proof changes, and only for a domain whose records you keep (section 6).

**Pushing the answer.** For each HTTP-01 challenge the control plane computes the key authorization and sends it to every server the route runs on (`PutChallengeCall`, agent 780: domain, token, key authorization, expiry, `remove`).

- Each agent puts a terminal route for `/.well-known/acme-challenge/<token>` at that host ahead of every other route on port 80, with an ID of its own per token (`dockwell.acme.http01.<token>`), so challenges for two names, or a renewal beside the forced one of `installHTTP01ChallengeRoute`, never replace each other. That forced renewal moves to the same token-scoped IDs.
- `remove` takes out that token's route alone. Each also goes at its expiry, 10 minutes at most, and an agent that starts removes any whose expiry has passed (they're kept in `ingress/challenges.json` with their expiries).
- The route answers on plain HTTP, so it needs no certificate: a domain's first certificate and one that expired are got the same way as a renewal.
- A token and its key authorization are public by design, so they need no sealing.

**Who must answer (the challenge's members).** The CA validates from several places, each sent to any address public DNS gives, so the members are the addresses public DNS gives for the name, by the last conclusive reading of section 6, taken afresh for each try. Main's "serving" (`ingressHealthy`, which needs the domain's certificate) isn't asked.

**Accepted only on every member's acknowledgement.** Each member address must be the assigned public address of a server on the route whose agent has acknowledged the challenge, by the generation of its `PutChallengeCall`. A member whose agent can't be reached hasn't acknowledged, so the try isn't accepted, and Traffic path names it: "web-3 can't be reached, so example.com's certificate can't be renewed while DNS sends visitors to 203.0.113.12. Bring web-3 back, or remove its address from example.com's DNS." An address that isn't a route server's is never dialed, and blocks the try the same way: "DNS points example.com at 198.51.100.7, which isn't one of your servers. example.com's certificate can't be renewed while it does. Remove 198.51.100.7 from example.com's DNS."

**A join waits for the challenge.** A server added to the route while a try is open (10 minutes at most) is sent every open challenge first, and until it has acknowledged each, Traffic path doesn't offer its address to add ("web-3 is getting ready"), so an address you add mid-try already answers.

**Checking before the CA looks, as advice.** Once every member has acknowledged, the control plane GETs `http://<address>/.well-known/acme-challenge/<token>` with the domain as `Host`, for each member address it can reach, through `netguard` (private addresses and the mesh's ranges refused), and accepts the challenge when each of those answers with the key authorization. The check spares a failed authorization at the CA; it decides nothing the CA wouldn't.

- **What the control server can't reach, the CA judges.** Where the control server has no IPv6 (`Records.IPv6`, as main's record keeper knows), IPv6 members aren't fetched, however many there are; their agents' acknowledgements are still required. The CA tries IPv6 first and falls back to IPv4 when it can't connect. Traffic path says "Dockwell can't check example.com's IPv6 addresses, so a certificate renewal could fail there."
- **A member that doesn't answer is named,** and that try isn't accepted: "web-3 doesn't answer the certificate check at 203.0.113.12. example.com's certificate can't be renewed while DNS sends visitors there. Remove 203.0.113.12 from example.com's DNS, or check what answers on port 80 on web-3."

**Retries stay main's.** A try that isn't accepted counts as a failure in `certificates.backoff` as it is: from 2 minutes, doubling to 6 hours, under Let's Encrypt's limit on failed validations. Each try takes the members afresh, so the route renews on the first try after the address leaves DNS or the server answers again. The alert of section 6 says the certificate is at risk from 14 days before it expires.

**Approving each key's first delivery, returns included.** The first time a certificate's key goes to a server, an admin confirms it with a passkey (`AccessCertificateKey`, ADR 0088). On main the confirmation is recorded only by `ApplyChange`'s handler (`revision.ConfirmKeys`), so a server put back on a fleet route automatically (`domains.Returns`, applied by the engine) has no confirmed pair for a certificate it never had. So, for a domain whose records you keep:

- A returning or added server with no confirmed pair for the route's certificate holder is put on the route, but waits for its key: it isn't sent it, serves nothing for the domain, and its address isn't offered to add.
- Traffic path shows "web-3 is waiting for example.com's certificate" with **Send web-3 the certificate**, a reviewed change whose only step is the key's delivery, under an admin's passkey.
- Renewals to a server with a confirmed pair go without asking, as now.

The same gap on DNS-01 fleet routes at Cloudflare and Hetzner is for the hardening issue.

**Where it's allowed.** `checkFleetProof` allows a fleet route with no proving provider when `RouteFleet.owner_dns` is set, the route isn't a wildcard, and every server it runs on answers challenges (`Hello.answers_challenges`, agent 780); a server whose agent doesn't is left out by the plan with "Update the agent on web-3, then plan this again", as ADR 0120 does for fleet balancing. For an offline addition through undo or a direct edit, the last stored Hello capability decides. ADR 0120's refusal of a fleet route "that proves itself by HTTP" stays for routes that ask each server to get its own certificate by HTTP; the fleet certificate proven by HTTP is the control plane's.

### 6. You keep the records: what Dockwell shows and checks

`RouteFleet.owner_dns` is set only by planning a fleet domain that no provider ever published: a new fleet domain, or a single-server domain whose records were always the owner's. Publishing it through Cloudflare or Hetzner later is ADR 0104's publishing, with the owner's records taken on by an admin's passkey, unchanged; through a new provider it's refused while the owner's records are there (section 3).

The interface can't write these records, so it does what it can: shows them exactly, copies them in one click, checks them live, and says when they're stale. Traffic path's DNS step for an `owner_dns` domain shows (`TrafficPath.owner_dns`, `TrafficOwnerDns`):

- **The records to set,** one row each: `example.com  A  60  192.0.2.10`, `example.com  AAAA  60  2001:db8::10`, with **Copy records** (all of them, as zone-file lines, without any stale address) and a copy button on each value.
- **What public DNS says now, and the state below.**

**Reading public DNS.** Each reading asks, for `A` and `AAAA`, every nameserver of the zone's public delegation directly (`RD=0`) and the three public resolvers, through ADR 0138's `DelegationReader`. `AuthoritativeAnswer` gains each answer's TTL, and the resolvers' answers their remaining TTLs.

- **Conclusive:** every delegated nameserver answers authoritatively (`AA=1`, `NOERROR` or `NXDOMAIN`, which counts as no addresses), and they agree on the address set of each family. A reading that isn't conclusive is a blind reading, and decides nothing.
- **Seen:** an address in any authoritative answer, or in any resolver's answer still inside its TTL. **Absent:** not in a conclusive reading, and not in any resolver answer of that reading.
- **When:** every 5 minutes while Traffic path is open or a state other than Matches stands, every hour otherwise, every minute for a domain with a leaving server, and on **Check again** (throttled to 10 s per domain).

**Kept across restarts** (`owner_dns_addresses`, one row per domain and address): the server last assigned that address, if known; family; when first and last seen; the largest TTL seen for it (authoritative or resolver); when it was first absent in an unbroken run of conclusive readings (`absent_since`), cleared whenever it's seen again; and per domain, the last conclusive reading's time and when the current blind stretch began.

**The route's addresses** are the assigned public addresses of the servers on the route, leaving ones included, that have their certificate key or are getting it. **Failing** means the record keeper's three failed looks, judged only once the domain has a certificate, as a server can't serve HTTPS before then.

**One state, by the first row that matches:**

| Order | State | When | Shown as | Action |
| --- | --- | --- | --- | --- |
| 1 | Can't tell | No conclusive reading for 10 minutes | "Dockwell can't read example.com's DNS right now." The last conclusive answer stays shown, with its time. | **Check again** |
| 2 | Gone | No route address in DNS, after one had been seen | "DNS no longer points example.com at any server. Visitors can't reach it." | **Copy records** |
| 3 | Not yet seen | No route address in DNS, none ever seen | "DNS doesn't point at any server yet. Set the records below." | **Copy records** |
| 4 | Stale | DNS gives an address that isn't a route address, or a failing server's | "DNS still points at 198.51.100.7, which doesn't serve example.com. Some visitors' requests fail there." | **Copy records** |
| 5 | Missing | A route address of a server that isn't leaving isn't in DNS | "DNS doesn't point at web-3 yet. Visitors reach the other servers only." | **Copy records** |
| 6 | Matches | Neither | "DNS points at every server" | None |

Stale and Missing at once show both rows, with Stale as the state, as it fails visitors where Missing only narrows them. A failing server reads: "web-2 isn't serving example.com. Visitors sent to 192.0.2.11 by DNS fail until it's back. Remove it from DNS if it won't be." Before the first certificate, Traffic path shows "Getting example.com's certificate" beside the state, and no server is failing.

**An alert** (`CONDITION_OWNER_DNS_STALE`, 780, on by default) fires when a domain has stood in Gone, Stale or Missing for 30 minutes, at once on Gone, and from 14 days before its certificate expires while a try waits on an address (section 5), each with **Open Traffic path**. Can't tell alone raises it after 6 hours.

**When a server joins,** the plan that adds it says: "Add 203.0.113.12 to example.com's DNS. Until you do, web-3 serves no visitors." It serves once it has its key; it just isn't sent visitors.

**When a server leaves a route** (dropped from it, drained for good, or removed), the owner's records still send visitors to it:

- **On the private network,** dropping it or draining it keeps its ingress for the domain, forwarding over the private network to the replicas that remain, as any fleet ingress reaches other servers' replicas (ADR 0120, which lists them only where the private network runs at both ends), and marks it leaving (`RouteFleet.leaving`, with the time). The plan says: "web-3 keeps serving example.com until DNS stops pointing at it, then stops. Remove 203.0.113.12 from example.com's DNS."
- **Off the private network,** it can reach only its own replicas, and a drain takes those. So it stops serving the domain when it leaves, and the plan says so first: "web-3 isn't on the private network, so it stops serving example.com as soon as it leaves. Visitors DNS sends to 203.0.113.12 get no answer. Remove it from example.com's DNS first." The plan goes ahead when reviewed.
- A permanent drain that would remove the last ingress off the private network is refused until another server can serve the domain, because it would leave every visitor without an answer.
- A leaving server waits for every address assigned to it that has appeared in DNS. With no such history it keeps serving until its agent is connected and both current addresses are known to be absent.
- **The wait** starts at its address's `absent_since`, and lasts the largest TTL seen for that address (at least 60 s). If no TTL was ever seen for it, the wait is 48 hours from `absent_since`. Seeing the address again, in any reading, clears `absent_since`, and the wait starts again from the next conclusive absence. A blind stretch longer than 2 minutes also clears it, as a resolver may have cached the address meanwhile.
- Once the wait is over it stops, in a change of its own that the plan described, as ADR 0120's returning servers are added (`domains.Returns`). Traffic path shows when, from the stored times.
- **Stop serving now** (the developer who could drop it) ends the wait at once, its consequence stated: "Visitors DNS still sends to 203.0.113.12 get no answer."
- Removing a server altogether can't keep it serving. Its plan lists each `owner_dns` domain still pointing at it with "Remove 203.0.113.12 from example.com's DNS first, or visitors sent there get no answer", and goes ahead when reviewed.

### 7. Failure and rate limits

**A provider outage or a refused write.**

- **During a plan's apply:** a step that writes a record is retried as ADR 0136 has it. If it can't go through, the change stops with that step failed, and nothing after it runs. The step's message names the provider's answer as fact, consequence and fix, such as "deSEC refused the change for example.com: too many requests. Records for example.com stay as they were. Dockwell tries again at 14:32, or try now." Records already written in the change are receipts, and a retry of the change writes only the rest.
- **In the record keeper:** a provider that's down or refuses holds up only its own zone, retried at 5 s doubling to 5 minutes (ADR 0120), and raises "domain unpublished" in the provider's words. A withdrawal that can't go through leaves the failing server's record in DNS; Traffic path says "Dockwell can't reach Route 53, so web-2 stays in example.com's DNS while it fails." A restore that can't go through leaves the server out. `ErrRRSetChanged` is a retry on the next tick, never a loss of the receipt.
- **During a recovery** (the keeper putting servers back after an outage, or a control-plane start): changes for a zone wait for their budget and go as one `Apply`, from the keeper's reserve.

**Route 53's account-wide limit** is shared by every zone in the account, and by anything else that calls Route 53 with it. Dockwell paces itself to 4 requests a second and backs off on `Throttling`; the keeper's 30 s promise holds for the 2 to 10 servers and few zones this record is for, as one tick's changes are one batch per zone.

**deSEC counts every request of an account,** 2,000 in a rolling day and 50 reads a minute, beside each domain's write limits (15 a minute, 100 an hour, 300 a day). Main's drift reads each zone every 5 minutes (`DriftEvery`), 288 reads a zone a day, so seven zones would spend the account's day on drift alone. So, for deSEC, by section 3's budgets:

- **The day is split:** 400 requests for the record keeper's withdrawals and restores; 100 for DNS-01, about 20 issuances; 1,000 for drift and live checks; 500 for plans, connection checks and **Check again**.
- **Drift is paced to its share:** drift may spend 800 of its 1,000, leaving 200 for live checks, so each zone's interval is the larger of 5 minutes and 24 hours times the zones sharing its scope over 800: about 13 minutes for seven zones. Drift reads a domain's RRsets in one listing.
- **The keeper's writes** go one batch per domain per tick, within the domain's limits; a domain that has spent 250 writes in its day stops restoring servers until its window allows, keeps withdrawing them from the reserve, and Traffic path says why.
- **When a share is spent,** what it pays for waits, and Traffic path or the sheet says until when: "deSEC's daily request budget for this account is spent, so Dockwell checks example.com's records again at 03:10." Withdrawals and DNS-01 still draw on their reserves, and only while the whole window has room.
- The split and pacing are constants of the deSEC client, pinned by its fake.

### 8. Permissions

As the DNS connection rules already are:

- **Connecting, rotating or removing any DNS provider** is an install admin's, with a passkey for the plan that saves its credential, as for Cloudflare and Hetzner (ADR 0088, 0136). Allowing private addresses for an RFC 2136 server is part of that plan.
- **Planning a fleet route**, with either way of serving it, is a developer's plan for routes in their project (ADR 0120). Its record writes are steps of the change. Each certificate key's first delivery to a server needs an admin's passkey (`AccessCertificateKey`), however the certificate was proven.
- **Stop serving now** for a leaving server is whoever could have dropped it from the route.
- **Send web-3 the certificate** (a returning or added server's first key) and **Resume DNS work** (after a restore) are an install admin's, with a passkey.
- **Probes** run only in an admin's connection check (section 4); a developer's plan never sends one.
- **Seeing** the records to set and what public DNS says is anyone who can read the domain; a provider's account details stay admin-only, as `DnsProviderInfo` already is.

### 9. Libraries

- **`github.com/miekg/dns` v1.1.74** (2026-12-02). It's what CoreDNS, lego and ExternalDNS use for dynamic update and TSIG, and it's the only Go library with both. Its README says v1 now takes only specific fixes, with v2 at `codeberg.org/miekg/dns`, which is at v0.6 and not yet stable. Dockwell takes v1, which v1.1.74 shows is still fixed, wrapped in `dnsproviders/rfc2136.go` alone so moving to v2 at its 1.0 touches one file. It needs `golang.org/x/net` v0.63.0, `x/sync` and `x/sys`, all at or below what `go.mod` holds. Building TSIG and update messages on `dnsmessage` by hand is rejected below.
- **`github.com/aws/aws-sdk-go-v2/service/route53` v1.73.3** and **`github.com/aws/aws-sdk-go-v2/service/sts` v1.54.0** (both 2026-12-01), with `github.com/aws/aws-sdk-go-v2` v1.49.0 and `github.com/aws/smithy-go` v1.28.13. The internal modules are `internal/configsources` v1.5.15, `internal/endpoints/v2` v2.8.15, `internal/v4a` v1.5.15, `service/internal/accept-encoding` v1.13.27 and `service/internal/presigned-url` v1.14.15. All nine releases are dated 2026-12-01 except `accept-encoding`, dated 2026-11-27. These were the newest stable releases at least 14 days old on 2026-12-19. AWS maintains them, releasing several times a week. STS is only for `GetCallerIdentity`, the principal and the account a budget is kept by. Dockwell takes these and the core module alone: not `config` or `credentials`, which would read the environment and instance metadata. The SigV4 signer is AWS's.
- **deSEC and DigitalOcean** are standard-library REST clients, as Hetzner's is (ADR 0136): a few JSON endpoints each, through `netguard`.

Each slice takes the newest stable release at least 14 days old when it adds the module.

None of it is linked into the agent build: `internal/control/dnsproviders` is control-plane only, and `cmd/dockwell/build_test.go` doesn't change. The agent gains one call that installs a static route in Caddy, in `internal/ingress` and `internal/agent`, which it links already.

### 10. Testing

- **A fake for each provider:** `rfc2136test` (an in-process server on `miekg/dns`'s own server code, with TSIG, prerequisites in the order RFC 2136 checks them, `REFUSED` per type and name, `NOTAUTH` with and without a TSIG error, and a steerable serial), `desectest` (policies, `minimum_ttl`, bulk atomicity, 429 with `Retry-After` per domain and per account), `dotest` (record IDs, pages, scopes) and `route53test` (change batches with exact-match deletes, `PriorRequestNotComplete`, `Throttling`, IAM refusals before validation). Each passes one shared `Guarded` conformance suite.
- **No unguarded write, by construction:** a test fails if `Guarded` gains a method that writes without an `Identity` and an expected `RRSet`, and if the guarded code paths in `publish` or `certificates` call `RecordAPI` or `API` for a guarded kind.
- **The guards, as a matrix** on every fake: create, TTL change, delete, keep-one, batch, against Dockwell's value gone, its value or TTL edited, its record ID changed (DigitalOcean), a sibling added or removed between the read and the write, a record at the name that isn't Dockwell's, a value put back by someone else after a withdrawal, and, on RFC 2136, a TTL changed between the read and the write, which drift then reports. Each asserts the receipt's state afterwards and that nothing Dockwell didn't create was written or deleted.
- **An interrupted create:** on each fake, the create is cut off before its request lands, the owner adds the same address and TTL by hand, and the server is then withdrawn: the owner's record survives and the receipt stays `unsure` while that value remains without proof. The same with the request landing after the cut: the marker proves it, and the record is Dockwell's. On RFC 2136 also against Knot and PowerDNS.
- **Moves refused:** a direct switch of a route between Hetzner and a guarded provider, both ways, and `PlanDnsProviderMove` to, from, or joining an active move involving one, each refused with its message.
- **Leases:** two `Publisher`s on one database racing one RRset, on an atomic provider and a read-check-write one; a holder whose lease lapses mid-request is fenced from its commit, and its `withdrawing` or `writing` receipt is reconciled.
- **A restore** holds guarded writes, writes nothing until resumed, leaves moves and planned changes untouched, isn't set by `ExtractWithKeyFile` for a move or an undo, leaves nothing behind when extraction fails, and on resuming sets budgets no lower than the bound and reads receipts before the keeper writes.
- **Budgets:** windows across a restart and a restore never fall below what was or could have been spent; an unknown-account deSEC token blocked by a known account's spent day.
- **Nothing secret served:** the descriptor walk of section 4.
- **The probes can't delete:** on each fake and real server, a probe run while the owner's records sit at every name it could touch leaves every one of them, and the `SOA` serial, as it was.
- **Real RFC 2136 servers in CI.** Knot DNS and PowerDNS Authoritative, each pinned by image digest, in the Docker job. Its filter runs tests named `OnRealDocker` (`go test -run 'OnRealDocker'`), so they're `TestRFC2136KnotOnRealDocker` and `TestRFC2136PowerDNSOnRealDocker`, and the job gains a `grep -q '^--- PASS: ...'` line for each, as for its others, so a skip can't pass. `DOCKWELL_TEST_RFC2136_KNOT` and `DOCKWELL_TEST_RFC2136_POWERDNS` name each server, as `DOCKWELL_TEST_CADDY` names Caddy. They check the probe's prerequisite order and the serial, `NOTAUTH` for a zone the server isn't primary for, the guards against a concurrent outside update, TSIG refusals, and a fleet withdrawal and restore. BIND joins if its packaged build can be pinned the same way.
- **HTTP-01 across ingress servers on real Caddy and Pebble.** Three Caddy instances on loopback addresses, Pebble's test DNS (`pebble-challtestsrv`) steering the name's answers: a domain's first certificate, with no HTTPS served anywhere yet, goes through; a try waits while one member's agent can't be reached, and while one doesn't answer, and goes through once its address leaves the answers; an IPv6 member the control server can't reach is left to Pebble once its agent has acknowledged; two orders for two names at once both go through, with their routes apart; a server added mid-try answers before it's offered; and every challenge route is gone afterwards (`TestFleetHTTP01OnEveryIngressOnRealCaddy`, under `DOCKWELL_TEST_CADDY` and `DOCKWELL_TEST_PEBBLE`).
- **The owner-DNS clocks,** on the `DelegationReader` fake: every row of section 6's state table, before and after the first certificate, a leaving server's wait from a seen TTL and from the 48-hour fallback, an address seen again, a blind stretch, a leaving server off the private network, and each across a control-plane restart.
- **Route 53 and deSEC have no local server.** Their fakes are the tests. The batch probe's claim that IAM authorizes a batch before validating it is checked once against a real AWS account by hand, and recorded in a pull request, before the batch probe replaces the real write. Also check how Route 53 returns a noncanonical IPv6 address such as `2001:0db8::0001` and whether an exact `DELETE` accepts a different spelling. Dockwell preserves the spelling returned by Route 53 when deleting the set and recreating its unchanged siblings.

### 11. Slices

Each slice ships on its own. Fields added to existing messages take 780 to 789, in every proto file (free on main at `3de629a5a`); new messages number from 1. Migrations are consecutive from 0090, in slice order, and take main's next number if main moves first.

1. **The guarded interface, and RFC 2136.** `Guarded`, `Identity`, `RRSet` and their conformance suite; the guarded paths in `publish` and `certificates`; leases; create markers and the `unsure` hold; refusals of records not Dockwell's, moves, release and cloud entries for guarded kinds; structured credentials, served without secrets, and the fingerprint; scope results; the restore hold; the RFC 2136 client, zone identity, probe and sheet with its policy copies; private-address consent.
   - Proto fields for credentials and checks include `DnsProvider.rfc2136` 780 and `CheckDnsProviderRequest.rfc2136` 780. Both use `DnsProviderRfc2136` with `server` 1, `key_name` 2, `algorithm` 3, sensitive `secret` 4 and `allow_private` 5. `DnsProviderInfo` adds `rfc2136_server` 780, `rfc2136_key_name` 781, `rfc2136_algorithm` 782 and `allow_private` 783. `CheckDnsProviderResponse.scope` 780 uses `DnsScopeCheck` with `type` 1, `operation` 2, `name_scope` 3, `state` 4 (unspecified 0, has 1, lacks 2, unknown 3) and `zone` 5. `DnsZoneCheck.minimum_ttl` takes 780. The kind is `rfc2136` in `internal/resource/dnsprovider`.
   - For recovery, `DomainService.ResumeDnsWork` takes `ResumeDnsWorkRequest.proof` 1 and reports `ResumeDnsWorkResponse.unreadable_zones` 1. `StepUpAction.STEP_UP_ACTION_RESUME_DNS_WORK`, `ListDnsProvidersResponse.dns_work_held` and `TrafficPath.dns_work_held` each take 780. `GetTrafficPathRequest.check_guarded_dns` takes 781. `TrafficEntry.foreign_records` 780 and `TrafficEntry.unsure_records` 782 both use `TrafficForeignRecord` with `name` 1, `type` 2, `value` 3 and `server` 4.
   - Migration `0090_guarded_dns.sql`: `dns_rrset_leases`, `dns_scope_checks`, `writing` and `unsure` as receipt states, and the create nonce on each receipt. Receipts are `cloudflare_records` rows with `provider_kind = 'rfc2136'`.
   - Module: `github.com/miekg/dns`.
   - Packages: `internal/control/dnsproviders`, `internal/control/publish` (`guarded.go`, and the branch into it), `internal/control/certificates` (`guarded.go`), `internal/control/fleetingress`, `internal/control/domains`, `internal/resource/dnsprovider`, `internal/controlbackup` and `internal/store` (the hold), the panel's Integrations and Traffic path.
   - Tests: `rfc2136test` and the conformance suite; the no-unguarded-write test; the guard, interrupted-create, moves-refused, lease, restore and secret tests; the Knot and PowerDNS jobs; the probe that can't delete. e2e: `dns-providers-flow.ts` gains the RFC 2136 sheet, its policy copy and an unknown right shown, a publish refused for a record Dockwell didn't make, and **Resume DNS work** after a restore; `dns-move-flow.ts` gains a move to RFC 2136 refused.
2. **You keep the records, with HTTP-01 on every ingress** (sections 5 and 6).
   - Proto: `RouteFleet.owner_dns` 780, `RouteFleet.leaving` 781 (`RouteFleetLeaving`); agent.proto `Call.put_challenge` 780 (`PutChallengeCall`), `Hello.answers_challenges` 780; `PlanFleetDomainRequest.owner_dns` 780, `stop_leaving` 781, `send_certificate` 782; `TrafficPath.owner_dns` 781 (`TrafficOwnerDns`, `OwnerDnsState`); `GetTrafficPathRequest.check_owner_dns` 780; `TrafficCertificateRenewal.proof` 780 (`CertificateProof`: DNS, HTTP on every ingress), `waiting_on` 781; `AlertRule.Condition.CONDITION_OWNER_DNS_STALE` 780.
   - Migration `0091_owner_dns.sql`: `owner_dns_addresses` (section 6), the domain's last conclusive reading and blind stretch, and the proof kind beside each stored fleet certificate.
   - Packages: `internal/control/certificates` (an HTTP-01 solver beside the DNS-01 one), `internal/revision/certificates.go`, `internal/control/fleetingress`, `internal/control/domains` (returns that wait for a key), `internal/control/dnsproviders/delegation.go` (TTLs), `internal/ingress` and `internal/ingress/caddy` (token-scoped challenge routes, the forced renewal included), `internal/agent` (the call), the panel's Traffic path.
   - Tests: the Pebble test, the clocks, `checkFleetProof`'s matrix (provider, owner DNS, wildcard, an agent that can't answer), a return waiting for its key. e2e: a new `web/e2e/fleet-owner-dns-flow.ts` (serve from every server with no zone connected, copy records, the steered `DOCKWELL_TEST_DELEGATION` stand-in moving through Not yet seen, Matches, Stale and Gone, a server leaving, **Send web-3 the certificate**, desktop and phone). `make budgets` for the agent's challenge routes.
3. **deSEC and DigitalOcean.** Two clients on `Guarded`; the TTL floor in plans and Traffic path; persisted budgets with reserves, deSEC's split, pacing and unknown-account counting.
   - Proto: `TrafficEntry.ttl_floor` 781, `budget_until` 783; `DnsProviderInfo.makes_tokens_reason` 784 (deSEC's token-management flag, and Route 53's root key in slice 4). Kinds `desec`, `digitalocean`.
   - Migration `0092_dns_quota_windows.sql`: `dns_quota_windows`.
   - No new modules.
   - Tests: `desectest` and `dotest`, both through the conformance suite and guard matrix; the budget tests. e2e: `dns-providers-flow.ts` gains the deSEC and DigitalOcean sheets, with the TTL floor and a spent budget.
4. **Route 53.** The SDK clients, the IAM policy the sheet copies, the real-write probe and the batch probe behind its manual gate, account-wide pacing.
   - Proto: `DnsProvider.route53` 781 (`DnsProviderRoute53`: access key ID 1, secret access key 2 sensitive, hosted zone IDs 3); `CheckDnsProviderRequest.route53` 781; `DnsProviderInfo.aws_principal` 785. Kind `route53`.
   - No migration. Modules: section 9's AWS list.
   - Tests: `route53test` through the conformance suite and guard matrix, `PriorRequestNotComplete` and `Throttling`, the manual AWS check. e2e: `dns-providers-flow.ts` gains the Route 53 sheet with the zone ID field when the key can't list zones, and a root key refused. `make budgets` for the control plane's size with the SDK.

No slice changes `cmd/dockwell/build_test.go`.

### Out of scope, and where it goes

- **Hardening main's Cloudflare and Hetzner write paths** (a move's conflict deletion, orphan cleanup, cloud entry creation, put-back ignoring ID and proxied state, recovery by comment, a change that times out and lands after a release, key approval for automatic returns on DNS-01 fleet routes): a separate issue the lead files. Their code doesn't change here.
- **Moves to or from a new provider, release, take-back and take-on there, and cloud entries there:** a later record, once main's guards are hardened (section 3).
- **Turning a domain published through a provider, or released from one, into one whose records you keep:** a later record.
- **A peer ingress checking another's IPv6 for the control server:** dropped; the control server checks what it can reach, and the CA judges the rest.

### Open questions

- **deSEC's restricted tokens and the domain list.** deSEC says a restricted token "cannot perform other actions, such as retrieving account information", and that any token reads every RRset. Whether it can list domains (`GET /domains/`) still isn't stated (read again 2026-12-19), and slice 3 sends nothing to the service, so it builds both: the sheet lists the domains where deSEC does, and takes their names where it refuses, as RFC 2136's does; a domain then read on its own (`GET /domains/{name}/`) gives its `minimum_ttl`, and where that's refused too, Dockwell takes 3600 s, the larger of deSEC's floors.
- **The Route 53 batch probe** rests on IAM authorizing a whole change batch before Route 53 validates it. Until the manual check settles it, Route 53's probe is a real write, deleted at once.
- **The order RFC 2136 servers check prerequisites and rights in.** The RFC puts prerequisites first, which is what makes the probe unable to delete. Knot and PowerDNS are settled by the CI jobs; a server that checks rights first returns `REFUSED` at a name in use, which reads as unknown, and still can't delete, as the name is random.
- **How long a leaving server waits** when no TTL was ever seen for its address: the 48-hour fallback is safe but long for a server someone wants gone; **Stop serving now** covers it, and Traffic path says when the wait ends.
- **DigitalOcean tokens making tokens.** DigitalOcean's scope list (read 2026-12-19) mentions creating tokens through the API with the alias scopes, but names no scope a custom token could hold for it, so `MakesTokens` is false for the custom token the sheet asks for; a full-access token can't be told apart by a read.
- **deSEC's numbers** were read on 2026-12-18. If deSEC changes them, only the client's constants move.

## Alternatives considered

- **Building the new providers on `RecordAPI`,** as ADR 0136 planned, with a dispatcher over main's write paths. Three review rounds kept finding paths on main that write unguarded, adopt by value or comment, or clean up by pattern. A new interface with no such method can't inherit them; main's paths are hardened on their own.
- **A public ownership marker (`TXT` at `_dockwell-owner.<name>`, as ExternalDNS's registry does)** for providers with no comments. Rejected: it doubles every write, needs a policy for one more name per name on every narrowly scoped key, fingerprints the zone as Dockwell's in public DNS, and buys only telling two installs apart, which refusing records Dockwell didn't make already does.
- **DNS-01 through CNAME delegation** (`_acme-challenge.example.com CNAME` to a zone Dockwell controls). It needs a zone Dockwell controls: either Dockwell as a nameserver, which the PRD keeps off by default as it needs two independent networks and an outage takes every domain down; or a hosted ACME-DNS service, a server of Dockwell's to run and a third party trusted with every owner's certificates; or another zone of the owner's that is connected, in which case connecting the domain's own zone is simpler. The owner still sets one record by hand per name, and it would buy wildcards alone, which a connected zone gives.
- **A wildcard certificate for fleet domains without a zone.** A wildcard needs DNS-01, so it doesn't help without a connected zone; and one key for every name below a domain on every ingress widens what a stolen key reaches.
- **Forwarding an unknown challenge to the control plane over the private network.** The control plane may not be on the private network, and it would open a path from every public ingress to the control plane for a request anyone can make. Pushing the answer to the route's servers is idempotent, uses the agent stream that already carries certificates, and lets the control plane wait for every member's acknowledgement before it asks the CA.
- **A shared store of challenges every ingress reads.** There's no store every agent reads; adding one for a 10-minute value is more than pushing it.
- **`libdns` or lego's DNS providers for breadth.** lego's providers write `TXT` records for DNS-01 alone, not address records, so they can't keep fleet records. `libdns` has one interface for many providers, but no guarded write, no batch and no rate-limit signal, and its providers vary in upkeep.
- **Hand-built RFC 2136 on `golang.org/x/net/dns/dnsmessage`.** `dnsmessage` builds messages but has no TSIG; building TSIG and update prerequisites by hand is a protocol implementation Dockwell would own. `miekg/dns` has had both for years.
- **A hand-signed Route 53 client.** Five endpoints, but SigV4, XML errors and Route 53's throttling codes are where small clients go wrong. AWS's own client is larger and correct.
- **Route 53 multivalue answer records**, one per server with its own `SetIdentifier`, as per-record identity. A name can't hold simple and multivalue records at once, and it answers at most 8 servers. A simple RRset changed by exact-match batches gives the same safety.
- **Refusing deSEC until its TTL floor is 60 s.** It would leave deSEC's owners on one server. A slower withdrawal, stated in the plan, still beats none.
- **Probing rights by deleting a value that "can't exist"** (`A 0.0.0.0`, `AAAA ::` at a real name), as the first draft did. Those are valid values, sinkholes among them, so the probe could delete an owner's record. A random name under a "name not in use" prerequisite can't delete anything.
- **Probing at the route's own names while a developer plans,** to prove named-host grants. Even an update that changes nothing is a request the developer has no right to send in the admin's name. The plan notes what's unproven instead.
- **Every server the route runs on as a challenge member,** whether or not DNS names it. A server not in DNS would hold up every renewal for nothing. The CA reaches only what public DNS gives, so those are the members, each acknowledged.
- **A process lock for read-check-write providers,** as Hetzner's is. It doesn't stop a second control plane on the same database from replacing a whole RRset between the read and the write.

## Consequences

- A fleet domain works whatever its zone: through Cloudflare or Hetzner as today, through RFC 2136, deSEC, DigitalOcean or Route 53 with records kept within 30 s (or the provider's TTL floor), or with the owner's own records, shown exactly, checked live and called stale when they are.
- The new providers can't write a record they don't hold a receipt for, or change one that isn't as they last read it. They take nothing on and hand nothing over: a domain is Dockwell's there from its first record, and moving it to or from them waits for a later record.
- Without a connected zone, a server that fails stays in DNS until it's back or the owner removes it; clients retry the other addresses. The plan and Traffic path say so.
- The control plane makes more requests: public DNS reads for owner-DNS domains (every 5 minutes while a problem stands, every minute while a server leaves), and the HTTP-01 pre-check of each member address it can reach once per try. Leases and budgets add a transaction to each guarded write and each counted request.
- A restored control plane writes nothing at the new providers until an admin resumes it.
- deSEC and DigitalOcean keep a read-then-write gap against writers outside Dockwell. Route 53 has none; RFC 2136 has none for values, and a TTL race that drift reports. A create whose outcome can't be told is never taken as Dockwell's: it's proven by its marker, or held. On every new provider, a record someone deleted and made again by hand with Dockwell's value, where the provider has no record IDs, reads as Dockwell's.
- Cloudflare's and Hetzner's gaps found in review stay as they are on main until the hardening issue lands.
- The agent build links nothing new. The control plane gains `miekg/dns` (slice 1) and the AWS clients (slice 4); `make budgets` measures both.
