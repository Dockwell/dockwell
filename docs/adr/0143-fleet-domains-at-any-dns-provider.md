# 0143. Fleet domains at any DNS provider

- Status: Proposed
- Date: 2026-12-18
- Revised: 2026-12-19, after review round 1: probes that can't delete anything and run only in an admin's check; one set of ownership guards for withdrawal, restoration, readdressing and cleanup on every provider, Cloudflare included; challenge members from public serving addresses, held joins, IPv6 checked from a peer, and token-scoped challenge routes; key approval before a returning server is sent a key; the owner-DNS states, TTLs and clocks defined and persisted; release keeps its DNS-01 pin until public DNS shows the records; store leases across control planes; deSEC's account budget; structured credentials and name-scoped reads; five slices.
- Revised: 2026-12-19, after review round 2: the guard slice first; every DNS write path through one dispatcher, with leases that fence handover on every provider and a hold after a restore; released records keep their identity; HTTP-01 members by assigned address and acknowledged challenge, the pre-check advisory, the CA judging what the control server can't reach, and main's retry cap kept; a leaving server needs the private network; scope results kept by credential; and turning a released domain into one whose records you keep, the IPv6 peer check and cloud entries on untagged providers moved out.
- Amends [ADR 0120](0120-fleet-ingress.md) (its deferred HTTP-01 answered by any ingress, and records at providers other than Cloudflare), [ADR 0136](0136-provider-neutral-dns-and-hetzner-dns.md) (the provider-neutral layer), [ADR 0138](0138-moving-a-live-fleet-domain-between-dns-providers.md) (moves and releases) and [ADR 0088](0088-certificates-by-dns-01-and-wildcard-domains.md) (how a fleet certificate is proven).

## Context

A fleet route serves one domain from replicas on several servers, each ingress for it ([ADR 0120](0120-fleet-ingress.md)). Today it works only when the domain's zone is at Cloudflare or Hetzner DNS: `internal/revision/certificates.go` (`checkFleetProof`) refuses a fleet route with no provider to prove its certificate, so everyone else gets "served from one server", and replicas elsewhere get no traffic from the domain.

The PRD's "Fleet routing" section promises the default entry for 2 to 10 servers at "the provider you already use (Cloudflare, Route 53, Hetzner DNS, DigitalOcean, deSEC, or any RFC 2136 server)", and certificates "by DNS-01 through the integration, or HTTP-01 answered by any ingress". The Network row "One domain routed to replicas on many nodes, health-checked, with DNS and load-balancer provider integrations" is the gap.

Two things stand between a zone anywhere and a fleet domain:

1. **The certificate.** A fleet certificate is ordered once by the control plane and pushed to every ingress (`certificate.FleetHolder`). It is proven by DNS-01 only, through a connected provider.
2. **The records.** The record keeper (`fleetingress.Records`) writes, withdraws and restores one `A` or `AAAA` per serving server, through `dnsproviders.RecordAPI`. Cloudflare and Hetzner mark Dockwell's records with a comment (`dockwell <install-id> <route-id>`), which drift (`publish.driftZone`) and the guarded deletes of ADR 0136 and 0138 read to tell Dockwell's records from anyone else's.

What exists to build on:

- `dnsproviders.RecordAPI`, `TTLUpdater`, `GuardedDeleter`, `CapabilityChecker`, `DNSSECReader` and the factory registry (`Providers.Factories`) of ADR 0136.
- ADR 0138's `DelegationReader` (public delegation, direct authoritative lookups over `golang.org/x/net/dns/dnsmessage`), the move state machine, **Release DNS management**, and **publishing again** with `DNS_TAKE_BACK`.
- The agent's Caddy already installs a one-off HTTP-01 challenge route for a forced renewal (`caddy.installHTTP01ChallengeRoute`, a terminal `static_response` prepended to the HTTP server).
- The control plane's ACME client is `golang.org/x/crypto/acme`, which answers HTTP-01 as readily as DNS-01.

This record decides how Dockwell serves a fleet domain whose zone is anywhere: through four more providers, or with no connected zone at all.

## Decision

### 1. Two ways for any zone

A fleet domain is served one of two ways, and the plan says which:

- **Dockwell keeps the records** (as today): a connected provider writes and withdraws each server's record within 30 s, and proves the certificate by DNS-01. This record adds RFC 2136, deSEC, DigitalOcean and Route 53.
- **You keep the records** (new, `RouteFleet.owner_dns`): no zone is connected, and the domain was never published through a provider. The certificate is proven by HTTP-01 answered by every ingress (section 5), and Dockwell shows the exact records to set, checks them live against public DNS, and says when they go stale (section 6).

`PlanFleetDomain` picks for itself: the zone's connected provider when one covers it (ADR 0136's and 0138's picking, unchanged), otherwise "You keep the records", unless the domain was published through a provider or released from one, which keeps its records and renewal as ADR 0138 has them (section 7). It never asks which unless two providers tie, as today. A wildcard fleet route (`*.preview.example.com`) needs DNS-01, so with no connected zone it's refused: "*.preview.example.com needs a connected DNS provider. Without one, its certificate can't be issued. Connect the zone in Integrations."

### 2. Providers, and their order

Ranked by how many owners each unblocks, against how small its client is:

| Order | Provider | Who it unblocks | Client | Records | Ownership | Atomic guard | TTL floor | Request limits |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 1 | RFC 2136 with TSIG | BIND, Knot, PowerDNS, Technitium, and the self-hosted DNS behind many home and small-office setups | `github.com/miekg/dns`, update and query | Per RRset, values added or removed one by one | Receipt and exact value | Yes: prerequisites (RFC 2136 section 2.4) | The server's, usually none | No protocol limit; one update in flight per zone |
| 2 | deSEC | Free DNSSEC hosting, popular with self-hosters | Standard library REST, about 6 endpoints | Per RRset, replaced whole | Receipt and exact value | No; a store lease per RRset (section 3) | `minimum_ttl` per domain, set by deSEC (900 or 3600 in practice) | Writes 2/s, 15/min, 100/h, 300/day per domain; reads 10/s, 50/min; 2,000 requests a day per account, all kinds |
| 3 | DigitalOcean | Droplet owners whose domains are in DigitalOcean's DNS | Standard library REST, about 5 endpoints | Per record, by ID | Receipt, record ID and exact value | No; read by ID before delete, under a store lease | 30 s | 250/min, 5,000/h per token |
| 4 | Route 53 | AWS accounts | `github.com/aws/aws-sdk-go-v2/service/route53` | Per RRset, changed in an atomic batch | Receipt and exact RRset | Yes: a `DELETE` must match the RRset exactly | None | 5 requests/s per AWS account; one pending change per zone |

RFC 2136 goes first: one client covers every self-hosted server, and its guards are atomic. Route 53 goes last: its client is the largest dependency and its rights are the hardest to set up and to prove, though it unblocks many owners. Porkbun, Gandi LiveDNS and OVH are later work on the same seam: each is a small REST client, but Porkbun's 600 s TTL floor and OVH's signed requests make them a poorer fit for fleet records now.

deSEC's limits and token policies were read from its documentation (`desec.readthedocs.io`) on 2026-12-18; the others' are as known when this was written and weren't read again for it. Each client reads its provider's documentation again when it's built, and the slice's tests pin what it assumes.

### 3. The seam in `dnsproviders`, and one guard for every DNS write

Every new provider implements `RecordAPI`, so publishing, the record keeper, drift, DNS-01 and ADR 0138's moves take it. Before any new provider lands, the paths on main that assume Cloudflare or Hetzner change (slice 1), and ship on those two alone.

#### Credentials and identity

- **Construction from structured credentials.** `Providers.Factories` takes one token today (`func(token string) API`). TSIG needs a server, key name, algorithm and secret, and Route 53 a key pair and hosted zone IDs. Factories become `func(Credentials) (API, error)`, where `Credentials` carries the opened `DnsProvider` spec (each provider's own message, section 11) beside the token, and `APIFor` and `TokenFor` give way to one `Providers.Open(ctx, saved)`. Cloudflare's and Hetzner's factories read the token from it as now; tests' `Cloudflare` and `Hetzner` hooks stay.
- **One credential fingerprint.** What a rotation is, and what an edit keeps, are each decided by field lists on main: `publish.planProvider`'s zone check compares the API token, `use_cloud_project` and zones, and `dnsprovider.Type.ChangesWhatsRead` the provider, zones and both tokens. Both read one function instead, `dnsprovider.CredentialFingerprint(spec)`, a SHA-256 over the canonical encoding of the provider's kind, its zones and every credential field of its message: the tokens and `use_cloud_project` as now, and each field of `DnsProviderRfc2136` and `DnsProviderRoute53`. A field added to either message is in the fingerprint unless it's listed as not a credential, and a test fails on a credential field missing from it. An update that leaves a sensitive field of a structured message empty keeps it, as `api_token` does now; one that sets the server, key name, access key ID or zones without its secret is refused, so a secret never stays behind for a different key.
- **Zone identity.** Receipt IDs are global (`cloudflare_records.id`), so a zone ID must tell two independent primaries apart. An RFC 2136 zone's ID is `<apex>@<server>`, the apex and the server as the admin entered it (a host name, lowercased, with its port). Two connections to one primary share a zone ID, as two Cloudflare tokens on one account do, and reassign in place (ADR 0136). Changing a connection's server is a rotation ADR 0136 refuses while receipts hold the old zone ID, unless the admin's check shows the new server serves the zone with every held record present at its value; then one store transaction rewrites the receipts' zone IDs and IDs. deSEC's and DigitalOcean's zone IDs are their domain names, unique per account; Route 53's are hosted zone IDs.

#### No comments (`Untagged`)

`Untagged`, a new optional interface whose `Untagged()` says the provider keeps no comment on a record. RFC 2136, deSEC, DigitalOcean and Route 53 keep none. For them:

- A record's ID is deterministic, as Hetzner's is: `<kind>:<zone-id>:<name>:<type>:<base64url(canonical value)>`, except DigitalOcean's, which is its own record ID, kept in the receipt.
- **What Dockwell owns is what its receipts say.** A value that changes outside Dockwell no longer matches, so it reads as changed (`cloudflare.let_go` with `drift = true`), never as Dockwell's.
- A record made by hand that already holds a value Dockwell wants is never adopted without review: the plan lists it as taken on, with ADR 0104's admin passkey (`CLOUDFLARE_TAKEOVER`), as with Cloudflare and Hetzner.
- The known gap: someone who deletes Dockwell's record and adds the same value by hand, on a provider without record IDs, is indistinguishable from Dockwell's record. Dockwell would later withdraw or remove a record of the same value, which is what the owner's record meant anyway.
- **Cloud entries** (a Hetzner load balancer or floating IP in front of a fleet domain, ADR 0125 and 0138 part e) find their records by an entry comment when a receipt is gone (`publish.cloud.go`, the entry fallback). An untagged provider can't do that, so a cloud entry stays on Cloudflare and Hetzner DNS, and a plan that would put one on an untagged provider is refused: "Route 53 can't hold a cloud entry's records for example.com. Its load balancer can't be published there. Publish example.com through Hetzner DNS or Cloudflare to use one."

#### Reads scoped by name (`NameReader`)

`NameReader`, optional: `RecordsAtNames(ctx, zone, names)`. RFC 2136 can't list a zone without a transfer, and the key needs no `AXFR` right. So:

- `publish.ZoneRecordsAt` (the check behind Add domain and Domains), which caches one whole-zone listing today, asks a `NameReader` for the names it needs instead, where the provider is one. RFC 2136 answers by direct `RD=0` queries to the primary, signed with the key, one per name and type, `A`, `AAAA`, `CNAME` and `TXT`.
- **Drift for an untagged provider is driven by receipts:** it reads the names and types its receipts hold, never "every record with Dockwell's comment". deSEC, DigitalOcean and Route 53 read them from one zone listing, filtered; RFC 2136 queries each.
- `ZoneRecords` stays for providers that list cheaply. RFC 2136's returns an error that says it can't list, and nothing calls it for RFC 2136.

#### One guard dispatcher for every path that removes, replaces or puts back a record

On main, Hetzner alone is guarded, and several paths delete directly. Slice 1 puts every one of them through one dispatcher, `publish.Guard`, chosen by what the provider offers, not by its kind:

| Path on main | Today | Through the dispatcher |
| --- | --- | --- |
| Withdrawal (`publish.withdrawRecord`) | Deletes by ID with no check, on every provider but Hetzner | Remove a value |
| Readdressing (the keeper moving a record to a server's new address) | As withdrawal, then a create | Put the new value, then remove the old one |
| Restoration (`publish.restoreRecord`) | Adopts any live record of the same type, value and comment | Put a value back |
| Replacement in a change (`publish/apply.go`, a step that replaces a record) | Deletes the old record by ID after keeping a copy | Remove a value, the copy kept first as now |
| Route and domain removal, ADR 0138's move cleanup (`Publisher.deleteRecord`) | Guarded on Hetzner; by ID elsewhere | Remove a value |
| The cloud entry fallback (`publish/cloud.go`) | Withdraws direct records, then deletes entry records found by their comment | Remove a value, for each entry record by its receipt or, with none, by its entry comment |
| DNS-01 cleanup (`certificates/acme.go`, `solver.cleanup`, and `cleanupNoted` at start) | Deletes the challenge record by ID | Remove a value: that exact `TXT` value, the RRset's other challenges left alone |

**What a match is.** A record is Dockwell's to remove only if it matches its receipt on every field the provider has: name, type and canonical value always; the record ID where the provider has IDs (Cloudflare, DigitalOcean, and Hetzner's deterministic one); the proxied state on Cloudflare; the comment where the provider keeps one (Cloudflare, Hetzner). A DNS-01 record matches on name, type and its own value, which is generated per challenge and so can't be the owner's.

**How each provider guards it:**

| Guard | Providers | Remove a value | Put a value back |
| --- | --- | --- | --- |
| Atomic compare | RFC 2136, Route 53 | One request that names the RRset as last read and drops the value: RFC 2136 with a value-dependent prerequisite (section 2.4.2), Route 53 with an exact-match `DELETE` and `CREATE` in one batch. The keep-one rule is part of the same compare. | One request that names the RRset as read and adds the value. |
| Read, check, write | Cloudflare, Hetzner, deSEC, DigitalOcean | Read the record or RRset, check the match and the siblings, then delete. | Read it and add the value. |

Either way, the dispatcher holds the RRset's ownership lease (below) from before its read until its receipt change commits.

**What each answer means, everywhere:**

- **Dockwell's own value gone, or any field of the match changed:** ownership changed. The receipt is let go, as `ErrOwnershipChanged` does today, and the record is left alone.
- **Siblings changed, Dockwell's record still matching:** not ownership. `ErrRRSetChanged`, new, keeps the receipt and its state, and retries on the next tick, on the scope's backoff. On RFC 2136 that's `NXRRSET` from the prerequisite, and on Route 53 `InvalidChangeBatch`, each read again before either is taken as ownership changed.
- **The last live value:** `ErrLastLiveRecord`, as today. The compromised-server fallback (`WithdrawCompromised`, ADR 0136) still removes a server's last record: it skips the keep-one rule alone, never the match.
- **Restoration that finds the value already there:** a receipt in `withdrawing` reconciles to published, as Hetzner's does now (ADR 0136, E4), as Dockwell's own delete may not have gone through. A receipt in `withdrawn` whose value is back was put there by someone else: a different ID says so outright where the provider has IDs, and the value back after a confirmed withdrawal says so where it has neither ID nor comment. It isn't adopted. The receipt stays withdrawn, and Traffic path shows "www.example.com has an A record for 192.0.2.11 that Dockwell didn't make. Dockwell can't take it out if web-2 fails. Take it on." with **Take it on** (admin passkey, `CLOUDFLARE_TAKEOVER`).

**What changes on Cloudflare.** Its withdrawal, readdressing and removal read the record by ID and compare value, proxied state and comment before deleting, with the same read-then-write gap against outside writers that Hetzner has. Its restoration already matches the comment, which carries the install and route, so it doesn't change. The tests that pinned main's Cloudflare behaviour change with it:

- `TestCloudflareKeepsMainIdentityCommentAndWithdrawalRules` edits a record's comment at Cloudflare and expects withdrawal to delete it. It now expects the record left in place and its receipt let go, as an edited record is the operator's.
- `TestCloudflareRouteRemovalExternallyEditedRecordStaysQuietNoLetGo` keeps the edited record untouched, as now, but expects `cloudflare.let_go` on Activity, as Hetzner's removal emits, so the operator hears that Dockwell stopped managing it.
- The other C5 tests (`TestCloudflareFleetConversionUpdatesReceiptInPlaceAndMatchesMainIdentity`, the drift grouping by zone ID) don't change: they read or update in place, and remove nothing.

#### Ownership leases, fencing handover

An atomic request at the provider doesn't stop a write that was decided before a handover from landing after it: release changes only receipts (`publish/apply.go`, the release step), so a withdrawal that read its receipt before the release can delete an unchanged record the operator now owns. So every writer of a record, on every provider, atomic ones included, goes through a lease:

- **The lease** is a row per RRset (`dns_rrset_leases`: provider, zone ID, name, type, holder, generation, expiry), taken in a transaction of its own, for 45 s at most. Each taking raises the generation.
- **After taking it,** the holder reads the RRset's receipts again from the store, and decides from them. A receipt released, removed or changed since the decision means no write.
- **Every provider request under it** carries a deadline 10 s before the lease's expiry, over the client's own 15 s bound, so no request is still being sent when the lease lapses.
- **The receipt change commits** in one transaction that checks the lease's generation is still the holder's and unexpired. A holder fenced out of its commit leaves its receipt in the state it set before writing (`withdrawing`, or `writing` for a create, new), which the next holder reconciles by reading the provider, as Hetzner's `withdrawing` is now.
- **Who takes it:** the dispatcher's every path above; ADR 0138's handover (**Release DNS management**), take-back, takeover and move steps; probe cleanup; and each provider step of a change's apply. Release takes the lease of every RRset it releases before letting its receipts go, so a withdrawal waiting on it rereads a released receipt and writes nothing. A receipt in `withdrawing` or `writing` when release takes the lease is released as not published (ADR 0138 remembers only published addresses), with the plan line "web-2's record for example.com may or may not be at Hetzner. Check it there."

#### After a restore

Leases fence writers on one database, not a control plane running from an older copy of it. A restored control plane can't know whether the one it came from still runs. So:

- **A restored database holds DNS work** until an install admin resumes it, as ADR 0073's restore already holds Git hook registrations (`HoldGitHookRegistrationsInSnapshot`). The snapshot sets `dns_work_held`; while it's set, no provider write is sent: not the record keeper, not a change's provider step, not DNS-01. Reads go on.
- Integrations and Traffic path show "DNS work is paused after the restore. Dockwell writes no records until you resume it. Stop the control plane this came from, then resume." with **Resume DNS work** (install admin, passkey), which says what it does: the old control plane must be stopped, as two writing to one zone could take each other's records out.
- **Resuming** discards every lease, clears budget windows and starts each daily one as half spent (below), and runs one drift read of every zone before the record keeper writes, so receipts are reconciled with what each provider holds before anything changes. A certificate due in the meantime renews from DNS-01's reserve once resumed; ADR 0088's renewal window is 30 days, so a hold of days loses nothing.
- Snapshots copy `dns_rrset_leases` and `dns_quota_windows` empty, as they skip history tables.

#### One write per zone per tick (`Batcher`)

`Batcher`, optional: `Apply(ctx, zone, []Change) error`. The record keeper already groups by provider and zone (ADR 0138 section 4). A provider that implements `Batcher` gets every change for a zone in one tick as one request: one RFC 2136 update message, one deSEC bulk `PATCH /domains/{name}/rrsets/`, one Route 53 change batch, each under every lease it touches. Each is all or nothing at the provider. A refused batch is split once into its changes, each retried on its own backoff, so one bad change can't hold up the others.

#### A TTL floor (`Zone.MinTTL`)

Read from the provider (deSEC's `minimum_ttl`; DigitalOcean's 30 s; none elsewhere). A fleet record takes the larger of 60 s and the floor. The plan and Traffic path say so where it's above 60 s: "deSEC keeps example.com's records for at least 3600 s, so a server that fails can stay in some visitors' DNS for up to an hour. Ask deSEC to lower the domain's minimum TTL." Visitors' clients still retry the other addresses, so it slows failover; it doesn't refuse the route.

#### Request budgets, persisted

ADR 0136's cooldown, keyed by kind and token hash (`publish.target.quotaScope`), becomes a budget of windows kept in the store (`dns_quota_windows`: scope, window, start, count), so a restart doesn't forget what a sliding day has spent.

- **Scopes.** A budget is kept per scope the provider limits by: per deSEC domain for writes, per deSEC account for reads and for all requests, per DigitalOcean token, per AWS account (from `sts:GetCallerIdentity`, so two keys on one account share it).
- **An account Dockwell can't see.** deSEC tells a token its account only if the token may read it (`GET /auth/account/`), which a restricted token can't. Every deSEC connection whose account can't be read shares one scope, "deSEC, account unknown", with every other such connection, which can only overcount. An admin who knows two connections are on different accounts can't split them; that costs drift frequency, never a refused write. DigitalOcean's rate limit is per token, so the token's hash stays its scope.
- **Counting.** Each request is counted before it's sent, in its scope's windows, reads and writes together. Each client paces itself under its limit before the provider refuses: Route 53 at 4 requests a second per account, deSEC at 1 write a second and 12 a minute per domain and 40 reads a minute per account. `PriorRequestNotComplete` on Route 53 is a retry after 1 s, not a failure.
- **Reserves.** Where a provider has a daily cap, it's split into shares that nothing else may spend: a share for the record keeper's withdrawals and restores, a share for DNS-01 (each name's challenge write, its reads and its cleanup), a share for drift and live checks, and the rest for plans, connection checks and **Check again**. Section 7 gives deSEC's numbers.

#### Zones, pagination and nameservers

- `Zones` lists the zones a credential reaches: deSEC's `GET /domains/` (500 per page, cursor links), DigitalOcean's `GET /v2/domains` (pages of 200), Route 53's `ListHostedZones` (markers of 100, private hosted zones left out). RFC 2136 has no zone list: the connection names its zones, and each is checked with an authoritative `SOA` query.
- `Zone.Nameservers`, for ADR 0138, comes from the zone's apex `NS` (RFC 2136, by query), Route 53's delegation set, and the fixed sets of deSEC (`ns1.desec.io`, `ns2.desec.org`) and DigitalOcean (`ns1`, `ns2`, `ns3.digitalocean.com`). Two accounts at deSEC or at DigitalOcean can't be told apart by public delegation, so a move between two of them is refused as `same_nameservers`, as between two Hetzner projects.

#### Released records keep their identity

ADR 0138's released rows (`dns_released_records`) keep provider, zone, name, type, address and proxied state, and take-back matches a live record to one by address (`planReleasedTakeBack`). A record someone deleted and made again at that address, with another ID or comment, would be taken back as Dockwell's. So a released row also keeps the record's ID, comment and TTL as they were at release, and take-back matches on every field of the match above. A live record that differs in any of them is the operator's, and is listed as taken on (`CLOUDFLARE_TAKEOVER`) instead of taken back (`DNS_TAKE_BACK`).

### 4. Credentials and scope

Every credential is a `dns.provider` field marked `(sensitive)`, sealed at rest as every sensitive field is, held by the control plane alone and sent to no agent. The agent build links none of these clients (section 9). A key is replaced through the provider's sheet, by the same plan and live check as connecting it.

**Where probes run.** Every probe below runs only in an install admin's connection check (connecting, rotating, or **Check again** in Integrations), never while a developer plans. A plan reads the last check's results. A step that writes a name and type the check didn't prove carries a note, not a refusal: "Dockwell hasn't confirmed the key can update A records at www.example.com. If the server refuses, the change stops there and the records stay as they were."

**What a probe can touch.** Each probe uses a name of its own, `_dockwell-check-<random>.<zone>`, as main's does (`writeAndDelete`), so it has no siblings to disturb and nothing of the owner's to delete. Its cleanup removes that exact value alone, through the dispatcher.

**What a result means, and where it's kept.** A probe proves the operation it made, at the kind of name it made it at; anything else is `Unknown`, shown as such, never `Has`. Main keeps only an aggregate result on Activity (`domains.recordCheck`). Each result is kept (`dns_scope_checks`: connection, credential fingerprint, zone, type, operation, name scope, state, checked at), and a result whose fingerprint isn't the connection's current one is `Unknown`, so a rotated key starts unproven.

| Provider | What Dockwell asks for | What the check proves, and how | What stays unknown |
| --- | --- | --- | --- |
| RFC 2136 | A TSIG key (`hmac-sha256` by default; `hmac-sha384` and `hmac-sha512` taken; MD5 and SHA-1 refused) allowed to update `A`, `AAAA` and `TXT` in its zones alone. The sheet offers **Copy BIND policy** and **Copy Knot ACL** for the zones entered, such as `update-policy { grant dockwell. subdomain example.com. A AAAA TXT; };`. PowerDNS can't limit a key by type, and the sheet says so. | **The key:** a signed `SOA` query. A TSIG failure comes back as `NOTAUTH` with the TSIG error set (`BADKEY`, `BADSIG`, `BADTIME`), each with its own message. **Authority:** `NOTAUTH` with no TSIG error says the server isn't authoritative for the zone: "ns1.example.com isn't the primary for example.com. Dockwell can't update its records there. Enter the zone's primary server." **Read:** signed `A`, `AAAA` and `TXT` queries at the apex. **Deleting a type, at a new name below the zone, with nothing that can be deleted:** one update per type at `_dockwell-check-<random>`, with the prerequisite "name not in use" (RFC 2136 section 2.4.5) and an update that deletes that type's RRset there. The server checks prerequisites before rights (sections 3.2 and 3.3), so if anything is at the name the update fails with `YXDOMAIN` and changes nothing; if the name is empty there's nothing to delete. `REFUSED` says the key may not delete that type there; `NOERROR` says it may. The `SOA` serial is read before and after, and a serial that moved fails the check. | Adding records, which the probe doesn't do; and any right at a named host where the policy grants by name (`grant ... name www.example.com.`). Where the policy is the sheet's copied one, BIND and Knot grant by type, adding and deleting alike, and the sheet says the result holds for adding on that basis alone. |
| deSEC | A token with no `perm_manage_tokens`, `perm_create_domain` or `perm_delete_domain`, restricted by policies: a default policy with no write, and write on `A`, `AAAA` and `TXT` for each of its domains. Recommended: `allowed_subnets` set to the control server's addresses. | **No token management:** `GET /auth/tokens/` answering 403; a 200 sets `MakesTokens`, and the panel warns. **Read:** one RRset listing per domain. **TXT write below the domain:** a `TXT` at `_dockwell-check-<random>`, removed at once. | `A` and `AAAA` writes, which policies grant by type; and any write at a name a policy names alone. deSEC lets no token without `perm_manage_tokens` read its policies. |
| DigitalOcean | A custom-scoped token with `domain:read` and `domain:update` alone. DigitalOcean can't limit a token to one domain, and the sheet says so. | **Read:** `GET /v2/domains` and one records page. **Write:** a `TXT` at `_dockwell-check-<random>`, removed at once. DigitalOcean's scopes don't tell record types or names apart, so `domain:update` proven by a `TXT` is `domain:update` for `A` and `AAAA` too, as its documentation has it. | Nothing beyond that documented inference, which the fake pins. |
| Route 53 | An IAM user's access key with a policy on the chosen hosted zones' ARNs alone: `route53:GetHostedZone`, `route53:ListResourceRecordSets`, `route53:ChangeResourceRecordSets`, the last limited by `route53:ChangeResourceRecordSetsRecordTypes` to `A`, `AAAA` and `TXT`; plus `route53:ListHostedZones`, which can't be limited to a zone and is optional: without it, the sheet takes hosted zone IDs instead of offering a picker. The sheet offers **Copy IAM policy** for the zones chosen. | **Who:** `sts:GetCallerIdentity` names the principal; an account root key sets `MakesTokens` and is refused, as a Cloudflare Global API Key is. **Read:** `GetHostedZone` and `ListResourceRecordSets` with `MaxItems` 1, each called, as one doesn't prove the other. **Change rights, by type and action, at a new name:** a real `TXT` write at `_dockwell-check-<random>`, removed at once, as deSEC's, until the batch probe below is confirmed. | Rights at the route's own names where the policy limits names (`route53:ChangeResourceRecordSetsNormalizedRecordNames`); `A` and `AAAA` until the batch probe is confirmed; and `UPSERT`, which Dockwell doesn't use. |

**Route 53's batch probe, behind a gate.** One change batch at `_dockwell-check-<random>` that `CREATE`s a `TXT`, an `A` and an `AAAA` and `DELETE`s a `TXT` that doesn't exist would prove the types with no write, if IAM authorizes a whole batch before Route 53 validates it. It replaces the real write only once the manual AWS check of section 10 confirms that, and its result then still proves only those actions and types at a new name.

Route 53 never reads ambient credentials: no environment, shared config or instance metadata (the clients are built from `aws.Config` with a static credentials provider, not `config.LoadDefaultConfig`). A test binary already refuses a metadata service. Assuming a role with an external ID is later work, as it still needs a key to start from.

RFC 2136 reaches its server through `netguard` like every other outbound request. A server on a private address is common for BIND at home, so an install admin may allow private addresses for this connection on its sheet, as for other admin-set targets; the mesh's ranges stay refused (`netguard.RefuseMesh`).

### 5. The certificate without a connected zone: HTTP-01 on every ingress

The fleet certificate (`fleet.<domain>`) is still ordered once, by the control plane, and pushed to every ingress sealed to its stream. Only its proof changes, and only for a domain whose records you keep (section 6).

**Pushing the answer.** For each HTTP-01 challenge the control plane computes the key authorization and sends it to every server the route runs on (`PutChallengeCall`, agent 780: domain, token, key authorization, expiry, `remove`).

- Each agent puts a terminal route for `/.well-known/acme-challenge/<token>` at that host ahead of every other route on port 80, with an ID of its own per token (`dockwell.acme.http01.<token>`), so challenges for two names, or a renewal beside the forced one of `installHTTP01ChallengeRoute`, never replace each other. That forced renewal moves to the same token-scoped IDs.
- `remove` takes out that token's route alone. Each also goes at its expiry, 10 minutes at most, and an agent that starts removes any whose expiry has passed (they're kept in `ingress/challenges.json` with their expiries).
- The route answers on plain HTTP, so it needs no certificate: a domain's first certificate and one that expired are got the same way as a renewal.
- A token and its key authorization are public by design, so they need no sealing.

**Who must answer (the challenge's members).** The CA validates from several places, each sent to any address public DNS gives, so the members are the addresses a visitor can be sent to: the addresses public DNS gives for the name, by the last conclusive reading of section 6, taken afresh for each order. Eligibility doesn't depend on HTTPS: an address is a member if it's the assigned public address of a server on the route whose agent has acknowledged the challenge, by the generation of its `PutChallengeCall`. Main's "serving" (`ingressHealthy`, which needs the domain's certificate) isn't asked.

**A join waits for the challenge.** A server added to the route while an order is open (10 minutes at most) is sent every open challenge first, and until it has acknowledged each, Traffic path doesn't offer its address to add ("web-3 is getting ready"), so an address you add mid-order already answers.

**Checking before the CA looks, as advice.** The control plane GETs `http://<address>/.well-known/acme-challenge/<token>` with the domain as `Host`, for each member address it can reach, and accepts the challenge when each of those answers with the key authorization. The check spares a failed authorization at the CA; it decides nothing the CA wouldn't.

- **Only known addresses are dialed.** An address public DNS gives that isn't a route server's assigned public address is never dialed: Dockwell names it and doesn't accept ("DNS points example.com at 198.51.100.7, which isn't one of your servers. example.com's certificate can't be renewed while it does. Remove 198.51.100.7 from example.com's DNS."). Every dial goes through `netguard`, private addresses refused, the mesh's ranges refused.
- **What the control server can't reach, the CA judges.** Where the control server has no IPv6 (`Records.IPv6`, as main's record keeper knows), IPv6 members aren't checked, whether there's one of them or several, and the challenge is accepted on the rest. The CA tries IPv6 first and falls back to IPv4 when it can't connect, so a server whose IPv6 is down rarely fails it. Traffic path says "Dockwell can't check example.com's IPv6 addresses, so a certificate renewal could fail there." No server checks another for Dockwell.
- **A member that doesn't answer is named,** and that try isn't accepted: "web-3 doesn't answer the certificate check at 203.0.113.12. example.com's certificate can't be renewed while DNS sends visitors there. Remove 203.0.113.12 from example.com's DNS, or open port 80 on web-3."

**Retries stay main's.** A try that isn't accepted counts as a failure in `certificates.backoff` as it is: from 2 minutes, doubling to 6 hours, under Let's Encrypt's limit on failed validations. Each try takes the members afresh, so the route renews on the first try after the stale address leaves DNS or the server answers again. The alert of section 6 says the certificate is at risk from 14 days before it expires.

**Approving each key's first delivery, returns included.** The first time a certificate's key goes to a server, an admin confirms it with a passkey (`AccessCertificateKey`, ADR 0088), however it was proven. On main the confirmation is recorded only by `ApplyChange`'s handler (`revision.ConfirmKeys`), so a server put back on a fleet route automatically (`domains.Returns`, applied by the engine) has no confirmed pair for a certificate it never had. So, for either proof:

- A returning or added server with no confirmed pair for the route's certificate holder is put on the route, but waits for its key: it isn't sent it, serves nothing for the domain, gets no record, and its address isn't offered to add.
- Traffic path shows "web-3 is waiting for example.com's certificate" with **Send web-3 the certificate**, a reviewed change whose only step is the key's delivery, under an admin's passkey.
- Renewals to a server with a confirmed pair go without asking, as now.

**Where it's allowed.** `checkFleetProof` allows a fleet route with no proving provider when `RouteFleet.owner_dns` is set, the route isn't a wildcard, and every server it runs on answers challenges (`Hello.answers_challenges`, agent 780); a server whose agent doesn't is left out by the plan with "Update the agent on web-3, then plan this again", as ADR 0120 does for fleet balancing. ADR 0120's refusal of a fleet route "that proves itself by HTTP" stays for routes that ask each server to get its own certificate by HTTP; the fleet certificate proven by HTTP is the control plane's.

### 6. You keep the records: what Dockwell shows and checks

`RouteFleet.owner_dns` is set only by planning a fleet domain that no connected provider covers and that was never published through one: a new fleet domain, or a single-server domain whose records were always the owner's. A domain published through a provider, or released from one (ADR 0138), keeps its records and its DNS-01 renewal as it has them; turning it into one whose records you keep is left to a later record (section 7).

The interface can't write these records, so it does what it can: shows them exactly, copies them in one click, checks them live, and says when they're stale. Traffic path's DNS step for an `owner_dns` domain shows (`TrafficPath.owner_dns`, `TrafficOwnerDns`):

- **The records to set,** one row each: `example.com  A  60  192.0.2.10`, `example.com  AAAA  60  2001:db8::10`, with **Copy records** (all of them, as zone-file lines, without any stale address) and a copy button on each value.
- **What public DNS says now, and the state below.**

**Reading public DNS.** Each reading asks, for `A` and `AAAA`, every nameserver of the zone's public delegation directly (`RD=0`) and the three public resolvers, through ADR 0138's `DelegationReader`. `AuthoritativeAnswer` gains each answer's TTL, and the resolvers' answers their remaining TTLs.

- **Conclusive:** every delegated nameserver answers authoritatively (`AA=1`, `NOERROR` or `NXDOMAIN`, which counts as no addresses), and they agree on the address set of each family. A reading that isn't conclusive is a blind reading, and decides nothing.
- **Seen:** an address in any authoritative answer, or in any resolver's answer still inside its TTL. **Absent:** not in a conclusive reading, and not in any resolver answer of that reading.
- **When:** every 5 minutes while Traffic path is open or a state other than Matches stands, every hour otherwise, every minute for a domain with a leaving server, and on **Check again** (throttled to 10 s per domain).

**Kept across restarts** (`owner_dns_addresses`, one row per domain and address): family; when first and last seen; the largest TTL seen for it (authoritative or resolver); when it was first absent in an unbroken run of conclusive readings (`absent_since`), cleared whenever it's seen again; and per domain, the last conclusive reading's time and when the current blind stretch began.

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

**When a server joins,** the plan that adds it says: "Add 203.0.113.12 to example.com's DNS. Until you do, web-3 serves no visitors." It serves at once once it has its key; it just isn't sent visitors.

**When a server leaves a route** (dropped from it, drained for good, or removed), the owner's records still send visitors to it:

- **On the private network,** dropping it or draining it keeps its ingress for the domain, forwarding over the private network to the replicas that remain, as any fleet ingress reaches other servers' replicas (ADR 0120, which lists them only where the private network runs at both ends), and marks it leaving (`RouteFleet.leaving`, with the time). The plan says: "web-3 keeps serving example.com until DNS stops pointing at it, then stops. Remove 203.0.113.12 from example.com's DNS."
- **Off the private network,** it can reach only its own replicas, and a drain takes those. So it stops serving the domain when it leaves, and the plan says so first: "web-3 isn't on the private network, so it stops serving example.com as soon as it leaves. Visitors DNS sends to 203.0.113.12 get no answer. Remove it from example.com's DNS first." The plan goes ahead when reviewed.
- **The wait** starts at its address's `absent_since`, and lasts the largest TTL seen for that address (at least 60 s). If no TTL was ever seen for it, the wait is 48 hours from `absent_since`. Seeing the address again, in any reading, clears `absent_since`, and the wait starts again from the next conclusive absence. A blind stretch longer than 2 minutes also clears it, as a resolver may have cached the address meanwhile.
- Once the wait is over it stops, in a change of its own that the plan described, as ADR 0120's returning servers are added (`domains.Returns`). Traffic path shows when, from the stored times.
- **Stop serving now** (the developer who could drop it) ends the wait at once, its consequence stated: "Visitors DNS still sends to 203.0.113.12 get no answer."
- Removing a server altogether can't keep it serving. Its plan lists each `owner_dns` domain still pointing at it with "Remove 203.0.113.12 from example.com's DNS first, or visitors sent there get no answer", and goes ahead when reviewed.

### 7. Moves and failure

**Moves keep ADR 0138's machinery.**

- **Between two connected providers,** new ones included: ADR 0138 unchanged. Its authoritative checks query each provider's nameservers (section 3); `same_nameservers` refuses deSEC to deSEC and DigitalOcean to DigitalOcean.
- **Release DNS management** stays exactly as ADR 0138 has it: the records go to the operator, and the certificate keeps renewing through its pinned provider. `publish/dns_release.go`'s refusal to clear that pin stays. The release now takes each RRset's lease (section 3), and keeps each released record's identity.
- **From a provider, or a release, to "You keep the records"** is moved out of this record. It would need the pin to give way to HTTP-01 on evidence that the released records match, while those records may be withdrawn, stale or proxied; after three review rounds it can't yet be made safe without exceptions. A later record decides it. Until then a released fleet domain keeps renewing by DNS-01, and Traffic path says so as ADR 0138 does.
- **From "You keep the records" to a provider** is publishing through it (ADR 0138's publishing path): the plan reads the zone, finds the owner's records at the route's addresses, and lists each as taken on (`CLOUDFLARE_TAKEOVER`, admin passkey), kept in place with the fleet TTL. A record that points elsewhere is listed as replaced, kept as a copy under Integrations, as ADR 0104 has it. These records were never Dockwell's, so there's nothing to take back. Each step holds the RRset's lease while it writes and saves its receipt, so the keeper's first withdrawal can't race it. Every value that was answering keeps answering, and the certificate's proof moves to DNS-01 at its next renewal.

**A provider outage or a refused write.**

- **During a plan's apply:** a step that writes a record is retried as ADR 0136 has it. If it can't go through, the change stops with that step failed, and nothing after it runs. The step's message names the provider's answer as fact, consequence and fix, such as "deSEC refused the change for example.com: too many requests. Records for example.com stay as they were. Dockwell tries again at 14:32, or try now." Records already written in the change are receipts, and a retry of the change writes only the rest.
- **In the record keeper:** a provider that's down or refuses holds up only its own zone, retried at 5 s doubling to 5 minutes (ADR 0120), and raises "domain unpublished" in the provider's words. A withdrawal that can't go through leaves the failing server's record in DNS; Traffic path says "Dockwell can't reach Route 53, so web-2 stays in example.com's DNS while it fails." A restore that can't go through leaves the server out. A changed sibling (`ErrRRSetChanged`) is a retry on the next tick, never a loss of the receipt.
- **During a recovery** (the keeper putting servers back after an outage, or a control-plane start): changes for a zone wait for their budget and go as one batch where the provider takes one, from the keeper's reserve.

**Rate limits.**

- **Route 53's account-wide limit** is shared by every zone in the account, and by anything else that calls Route 53 with it. Dockwell paces itself to 4 requests a second and backs off on `Throttling`; the keeper's 30 s promise holds for the 2 to 10 servers and few zones this record is for, as one tick's changes are one batch per zone.
- **deSEC counts every request of an account,** 2,000 in a sliding day and 50 reads a minute, beside each domain's write limits (15 a minute, 100 an hour, 300 a day). Main's drift reads each zone every 5 minutes (`DriftEvery`), 288 reads a zone a day, so seven zones would spend the account's day on drift alone. So, for deSEC:
  - **The day is split:** 400 requests for the record keeper's withdrawals and restores; 100 for DNS-01, about 20 issuances; 1,000 for drift and live checks; 500 for plans, connection checks and **Check again**.
  - **Drift is paced to its share:** drift may spend 800 of its 1,000, leaving 200 for live checks, so each zone's interval is the larger of 5 minutes and 24 hours times the scope's deSEC zones over 800: about 13 minutes for seven zones. Drift reads a domain's RRsets in one listing.
  - **The keeper's writes** go one batch per domain per tick, within the domain's limits; a domain that has spent 250 writes in its day stops restoring servers until its window allows, keeps withdrawing them from the reserve, and Traffic path says why.
  - **When a share is spent,** what it pays for waits, and Traffic path or the sheet says until when: "deSEC's daily request budget for this account is spent, so Dockwell checks example.com's records again at 03:10." Withdrawals and DNS-01 still draw on their reserves.
  - **After a restore,** each daily window starts half spent, every share in proportion, so a copy that forgot a busy morning can't overspend the day.
  - The split and pacing are constants of the deSEC client, pinned by its fake.

### 8. Permissions

As the DNS connection rules already are:

- **Connecting, rotating or removing any DNS provider** is an install admin's, with a passkey for the plan that saves its credential, as for Cloudflare and Hetzner (ADR 0088, 0136). Allowing private addresses for an RFC 2136 server is part of that plan.
- **Planning a fleet route**, with either way of serving it, is a developer's plan for routes in their project (ADR 0120). Its record writes are steps of the change. Taking on a record Dockwell didn't make needs an admin's passkey (`CLOUDFLARE_TAKEOVER`). Each certificate key's first delivery to a server needs an admin's passkey (`AccessCertificateKey`), however the certificate was proven.
- **Release DNS management** stays an install admin's, with a passkey (`DNS_HAND_OVER`). **Stop serving now** for a leaving server is whoever could have dropped it from the route.
- **Send web-3 the certificate** (a returning or added server's first key), **Take it on** (an address someone else put back) and **Resume DNS work** (after a restore) are an install admin's, with a passkey.
- **Probes** run only in an admin's connection check (section 4); a developer's plan never sends one.
- **Seeing** the records to set and what public DNS says is anyone who can read the domain; a provider's account details stay admin-only, as `DnsProviderInfo` already is.

### 9. Libraries

- **`github.com/miekg/dns` v1.1.74** (2026-12-02). It's what CoreDNS, lego and ExternalDNS use for dynamic update and TSIG, and it's the only Go library with both. Its README says v1 now takes only specific fixes, with v2 at `codeberg.org/miekg/dns`, which is at v0.6 and not yet stable. Dockwell takes v1, which v1.1.74 shows is still fixed, wrapped in `dnsproviders/rfc2136.go` alone so moving to v2 at its 1.0 touches one file. It needs `golang.org/x/net` v0.63.0, `x/sync` and `x/sys`, all at or below what `go.mod` holds. Building TSIG and update messages on `dnsmessage` by hand is rejected below.
- **`github.com/aws/aws-sdk-go-v2/service/route53` v1.73.3** and **`github.com/aws/aws-sdk-go-v2/service/sts` v1.54.0** (both 2026-12-01), with `github.com/aws/aws-sdk-go-v2` v1.49.0 and `github.com/aws/smithy-go` v1.28.11, and the internal modules they name at the same release (`internal/configsources`, `internal/endpoints/v2`, `internal/v4a`, `service/internal/accept-encoding`, `service/internal/presigned-url`). AWS maintains them, releasing several times a week. STS is only for `GetCallerIdentity`, the principal and the account a budget is kept by. Dockwell takes these and the core module alone: not `config` or `credentials`, which would read the environment and instance metadata. The SigV4 signer is AWS's.
- **deSEC and DigitalOcean** are standard-library REST clients, as Hetzner's is (ADR 0136): a few JSON endpoints each, through `netguard`.

Every version above was at least 14 days old on 2026-12-18; the slice that adds it takes the newest release that is, and records it.

None of it is linked into the agent build: `internal/control/dnsproviders` is control-plane only, and `cmd/dockwell/build_test.go` doesn't change. The agent gains one call that installs a static route in Caddy, in `internal/ingress` and `internal/agent`, which it links already.

### 10. Testing

- **A fake for each provider,** as `cftest` and `hztest` are: `rfc2136test` (an in-process server on `miekg/dns`'s own server code, with TSIG, prerequisites in the order RFC 2136 checks them, `REFUSED` per type and name, `NOTAUTH` with and without a TSIG error, and a steerable serial), `desectest` (policies, `minimum_ttl`, bulk atomicity, 429 with `Retry-After` per domain and per account), `dotest` (record IDs, pages, scopes) and `route53test` (change batches with exact-match deletes, `PriorRequestNotComplete`, `Throttling`, IAM refusals before validation). Each passes one shared `RecordAPI` conformance suite, which Cloudflare's and Hetzner's fakes join in slice 1.
- **The guards, as a matrix** on every fake: each path of section 3's table (withdrawal, readdressing, restoration, replacement, removal and move cleanup, the cloud entry fallback, DNS-01 cleanup), each against Dockwell's own value gone, its value edited, each other field of the match edited, a sibling added or removed between the read and the write, the last live value, the compromised-server fallback, and (DigitalOcean, Cloudflare) the same value back under another ID. Each asserts the receipt's state afterwards and that nothing of the owner's was deleted.
- **Leases:** two `Publisher`s on one database racing one RRset; a withdrawal decided before a release, run after it, writes nothing; a holder whose lease lapses mid-request is fenced from its commit and its `withdrawing` receipt is reconciled; on an atomic provider too.
- **A restore** holds DNS work, writes nothing until resumed, then drifts every zone before the keeper writes, with budgets half spent.
- **The probes can't delete:** on each fake and real server, a probe run while the owner's records sit at every name it could touch leaves every one of them, and the `SOA` serial, as it was.
- **Real RFC 2136 servers in CI.** Knot DNS and PowerDNS Authoritative, each pinned by image digest, in the Docker job. Its filter runs tests named `OnRealDocker` (`go test -run 'OnRealDocker'`), so they're `TestRFC2136KnotOnRealDocker` and `TestRFC2136PowerDNSOnRealDocker`, and the job gains a `grep -q '^--- PASS: ...'` line for each, as for its others, so a skip can't pass. `DOCKWELL_TEST_RFC2136_KNOT` and `DOCKWELL_TEST_RFC2136_POWERDNS` name each server, as `DOCKWELL_TEST_CADDY` names Caddy. They check the probe's prerequisite order and the serial, `NOTAUTH` for a zone the server isn't primary for, the guards against a concurrent outside update, TSIG refusals, and a fleet withdrawal and restore. BIND joins if its packaged build can be pinned the same way.
- **HTTP-01 across ingress servers on real Caddy and Pebble.** Three Caddy instances on loopback addresses, Pebble's test DNS (`pebble-challtestsrv`) steering the name's answers: a domain's first certificate, with no HTTPS served anywhere yet, goes through; a try waits with web-3's message when one is stopped, and goes through once its address leaves the answers; an IPv6 member the control server can't reach is left to Pebble; two orders for two names at once both go through, with their routes apart; a server added mid-order answers before it's offered; and every challenge route is gone afterwards (`TestFleetHTTP01OnEveryIngressOnRealCaddy`, under `DOCKWELL_TEST_CADDY` and `DOCKWELL_TEST_PEBBLE`).
- **The owner-DNS clocks,** on the `DelegationReader` fake: every row of section 6's state table, before and after the first certificate, a leaving server's wait from a seen TTL and from the 48-hour fallback, an address seen again, a blind stretch, a leaving server off the private network, and each across a control-plane restart.
- **Route 53 and deSEC have no local server.** Their fakes are the tests. The batch probe's claim that IAM authorizes a batch before validating it is checked once against a real AWS account by hand, and recorded in a pull request, before the batch probe replaces the real write.
- **e2e:**
  - Slice 1: `dns-move-flow.ts` gains a release that races a withdrawal and a take-back refused for a record made again by hand; `dns-providers-flow.ts` gains **Resume DNS work** after a restore.
  - Slice 2: a new `web/e2e/fleet-owner-dns-flow.ts` (serve from every server with no zone connected, copy records, the steered `DOCKWELL_TEST_DELEGATION` stand-in moving through Not yet seen, Matches, Stale and Gone, a server leaving, **Send web-3 the certificate**, desktop and phone); `dns-move-flow.ts` gains publishing an owner-DNS domain through a provider, with the owner's records taken on.
  - Slice 3: `dns-providers-flow.ts` gains the RFC 2136 sheet against `rfc2136test`, with its policy copy and an unknown right shown.
  - Slice 4: `dns-providers-flow.ts` gains the deSEC and DigitalOcean sheets, with the TTL floor and a spent budget; `dns-move-flow.ts` gains Hetzner to deSEC, and deSEC to deSEC refused as `same_nameservers`.
  - Slice 5: `dns-providers-flow.ts` gains the Route 53 sheet with the zone ID field when the key can't list zones, and a root key refused; `dns-move-flow.ts` gains Cloudflare to Route 53.

### 11. Slices

Each slice ships on its own. Fields added to existing messages take 780 to 789, in every proto file (free on main at `3de629a5a`); new messages number from 1. Migrations take main's next number when each lands; the numbers below assume these land in order.

1. **One guard for every DNS write, on Cloudflare and Hetzner** (section 3). Everything every provider needs, shipped first as a hardening of today's two: structured credentials, `Providers.Open` and the credential fingerprint; `Untagged`, `NameReader`, receipt-driven drift, `Batcher`, `Zone.MinTTL`; the dispatcher on every path of section 3's table, Cloudflare's paths moved onto it and its tests changed as section 3 lists, `ErrRRSetChanged`; ownership leases on every writer, release included; released records' identity; persisted request budgets with reserves; the hold after a restore; the conformance suite and guard matrix on `cftest` and `hztest`.
   - Proto: `DomainService.ResumeDnsWork` (`ResumeDnsWorkRequest`, `ResumeDnsWorkResponse`); `ListDnsProvidersResponse.dns_work_held` 780; `TrafficPath.dns_work_held` 780; `TrafficEntry.foreign_records` 780 (`TrafficForeignRecord`: name 1, type 2, value 3, server 4).
   - Migration `0090_dns_guards.sql`: `dns_rrset_leases`, `dns_quota_windows`, and `record_id`, `comment` and `ttl` on `dns_released_records`; `writing` as a receipt state.
   - Packages: `internal/control/dnsproviders`, `internal/control/publish` (`fleet.go`, `apply.go`, `cloud.go`, `drift.go`, `check.go`, `publisher.go`, `provider.go`, `dns_release.go`), `internal/control/certificates` (`acme.go`'s cleanup), `internal/control/fleetingress`, `internal/resource/dnsprovider`, `internal/store` (the snapshot hold), the panel's Integrations and Traffic path.
2. **You keep the records, with HTTP-01 on every ingress** (sections 5 and 6, and publishing such a domain through a provider in section 7).
   - Proto: `RouteFleet.owner_dns` 780, `RouteFleet.leaving` 781 (`RouteFleetLeaving`); agent.proto `Call.put_challenge` 780 (`PutChallengeCall`), `Hello.answers_challenges` 780; `PlanFleetDomainRequest.owner_dns` 780, `stop_leaving` 781, `send_certificate` 782; `TrafficPath.owner_dns` 781 (`TrafficOwnerDns`, `OwnerDnsState`); `GetTrafficPathRequest.check_owner_dns` 780; `TrafficCertificateRenewal.proof` 780 (`CertificateProof`: DNS, HTTP on every ingress), `waiting_on` 781; `AlertRule.Condition.CONDITION_OWNER_DNS_STALE` 780.
   - Migration `0091_owner_dns.sql`: `owner_dns_addresses` (section 6), the domain's last conclusive reading and blind stretch, and the proof kind beside each stored fleet certificate.
   - Packages: `internal/control/certificates` (an HTTP-01 solver beside the DNS-01 one), `internal/revision/certificates.go`, `internal/control/fleetingress`, `internal/control/domains` (returns that wait for a key), `internal/control/dnsproviders/delegation.go` (TTLs), `internal/ingress` and `internal/ingress/caddy` (token-scoped challenge routes, the forced renewal included), `internal/agent` (the call), the panel's Traffic path.
3. **RFC 2136.** The client, zone identity and server rotation, the probe, scope results kept by fingerprint, the sheet with its policy copies, private-address consent.
   - Proto: `DnsProvider.rfc2136` 780 (`DnsProviderRfc2136`: server 1, key name 2, algorithm 3, secret 4 sensitive, allow private 5); `CheckDnsProviderRequest.rfc2136` 780; `CheckDnsProviderResponse.scope` 780 (`DnsScopeCheck`: type 1, operation 2, name scope 3, state 4 `HAS`, `LACKS`, `UNKNOWN`); `DnsProviderInfo.rfc2136_server` 780, `rfc2136_key_name` 781; `DnsZoneCheck.minimum_ttl` 780. Kind `rfc2136` in `internal/resource/dnsprovider`.
   - Migration `0092_dns_scope_checks.sql`: `dns_scope_checks`. Receipts are `cloudflare_records` rows with `provider_kind = 'rfc2136'`.
   - Module: `github.com/miekg/dns`.
4. **deSEC and DigitalOcean.** Two REST clients on the seam; the TTL floor in plans and Traffic path; deSEC's budget split, pacing and unknown-account scope.
   - Proto: `TrafficEntry.ttl_floor` 781, `budget_until` 782; `DnsProviderInfo.makes_tokens_reason` 782 (deSEC's token-management flag, and Route 53's root key in slice 5). Kinds `desec`, `digitalocean`.
   - No migration, no new modules.
5. **Route 53.** The SDK clients, the IAM policy the sheet copies, the real-write probe and the batch probe behind its manual gate, account-wide pacing.
   - Proto: `DnsProvider.route53` 781 (`DnsProviderRoute53`: access key ID 1, secret access key 2 sensitive, hosted zone IDs 3); `CheckDnsProviderRequest.route53` 781; `DnsProviderInfo.aws_principal` 783. Kind `route53`.
   - No migration. Modules: section 9's AWS list.

Tests for each slice are section 10's, by slice. No slice changes `cmd/dockwell/build_test.go`. `make budgets` runs on slice 2 (the agent's challenge routes) and slice 5 (the control plane's size with the SDK).

### Moved out

- **Turning a domain published through a provider, or released from one, into one whose records you keep,** with its certificate's proof moving from DNS-01 to HTTP-01 (section 7). A later record decides it, with release's pin and the evidence that released records match.
- **Cloud entries on untagged providers** (section 3): a load balancer or floating IP stays on Cloudflare and Hetzner DNS.
- **A peer ingress checking another's IPv6 for the control server** (round 1's design): the control server checks what it can reach, and the CA judges the rest.

### Open questions

- **deSEC's restricted tokens and the domain list.** deSEC says a restricted token "cannot perform other actions, such as retrieving account information", and that any token reads every RRset. Whether it can list domains (`GET /domains/`) isn't stated; if not, the deSEC sheet takes domain names as RFC 2136's does. Slice 4 settles it against the service.
- **The Route 53 batch probe** rests on IAM authorizing a whole change batch before Route 53 validates it. Until the manual check settles it, Route 53's probe is a real write, removed at once.
- **The order RFC 2136 servers check prerequisites and rights in.** The RFC puts prerequisites first, which is what makes the probe unable to delete. Knot and PowerDNS are settled by the CI jobs; a server that checks rights first returns `REFUSED` at a name in use, which reads as unknown, and still can't delete, as the name is random.
- **How long a leaving server waits** when no TTL was ever seen for its address: the 48-hour fallback is safe but long for a server someone wants gone; **Stop serving now** covers it, and Traffic path says when the wait ends.
- **DigitalOcean tokens making tokens.** DigitalOcean documents no API to make personal access tokens, so `MakesTokens` is false; if a scope that does appears, slice 4 checks for it.
- **deSEC's numbers** were read on 2026-12-18. If deSEC changes them, only the client's constants move.

## Alternatives considered

- **A public ownership marker (`TXT` at `_dockwell-owner.<name>`, as ExternalDNS's registry does)** for providers with no comments. Rejected: it doubles every write, needs a policy for one more name per name on every narrowly scoped key, fingerprints the zone as Dockwell's in public DNS, and buys only telling two installs apart, which the take-on review already does: a second install finds the first's records and has to take them on, by an admin's passkey.
- **DNS-01 through CNAME delegation** (`_acme-challenge.example.com CNAME` to a zone Dockwell controls). It needs a zone Dockwell controls: either Dockwell as a nameserver, which the PRD keeps off by default as it needs two independent networks and an outage takes every domain down; or a hosted ACME-DNS service, a server of Dockwell's to run and a third party trusted with every owner's certificates; or another zone of the owner's that is connected, in which case connecting the domain's own zone is simpler. The owner still sets one record by hand per name, and it would buy wildcards alone, which a connected zone gives.
- **A wildcard certificate for fleet domains without a zone.** A wildcard needs DNS-01, so it doesn't help without a connected zone; and one key for every name below a domain on every ingress widens what a stolen key reaches.
- **Forwarding an unknown challenge to the control plane over the private network.** The control plane may not be on the private network, and it would open a path from every public ingress to the control plane for a request anyone can make. Pushing the answer to the route's servers is idempotent, uses the agent stream that already carries certificates, and lets the control plane check every address before it asks the CA to.
- **A shared store of challenges every ingress reads.** There's no store every agent reads; adding one for a 10-minute value is more than pushing it.
- **`libdns` or lego's DNS providers for breadth.** lego's providers write `TXT` records for DNS-01 alone, not address records, so they can't keep fleet records. `libdns` has one interface for many providers, but no ownership, no guarded delete, no batch and no rate-limit signal, and its providers vary in upkeep. The guards of ADR 0136 and 0138 matter more than the count of providers.
- **Hand-built RFC 2136 on `golang.org/x/net/dns/dnsmessage`.** `dnsmessage` builds messages but has no TSIG; building TSIG and update prerequisites by hand is a protocol implementation Dockwell would own. `miekg/dns` has had both for years.
- **A hand-signed Route 53 client.** Five endpoints, but SigV4, XML errors and Route 53's throttling codes are where small clients go wrong. AWS's own client is larger and correct.
- **Route 53 multivalue answer records**, one per server with its own `SetIdentifier`, as per-record identity. A name can't hold simple and multivalue records at once, so it can't take on an owner's records in place, and it answers at most 8 servers. A simple RRset changed by exact-match batches gives the same safety.
- **Probing rights by deleting a value that "can't exist"** (`A 0.0.0.0`, `AAAA ::` at a real name), as the first draft did. Those are valid values, sinkholes among them, so the probe could delete an owner's record, and a serial read afterwards only finds out too late. A random name under a "name not in use" prerequisite can't delete anything.
- **Probing at the route's own names while a developer plans,** to prove named-host grants. Even an update that changes nothing is a request the developer has no right to send in the admin's name, and it would go around the takeover review. The plan notes what's unproven instead.
- **Every server the route runs on as a challenge member.** One offline ingress, or an IPv6 address the control server can't reach, would stop every renewal. The CA reaches only what public DNS gives, so that's what must answer.
- **A process lock for read-check-write providers,** as Hetzner's is. It doesn't stop a second control plane on the same database from replacing a whole RRset between the read and the write.
- **Refusing deSEC until its TTL floor is 60 s.** It would leave deSEC's owners on one server. A slower withdrawal, stated in the plan, still beats none.

## Consequences

- A fleet domain works whatever its zone: through Cloudflare, Hetzner, RFC 2136, deSEC, DigitalOcean or Route 53 with records kept within 30 s (or the provider's TTL floor), or with the owner's own records, shown exactly, checked live and called stale when they are.
- Without a connected zone, a server that fails stays in DNS until it's back or the owner removes it; clients retry the other addresses. The plan and Traffic path say so, and connecting the zone later takes the owner's records on in place.
- The control plane makes more requests: public DNS reads for owner-DNS domains (every 5 minutes while a problem stands, every minute while a server leaves), and the HTTP-01 pre-check of each member address it can reach once per try. Leases and budgets add a transaction to each DNS write and each counted request.
- Every DNS write on main, Cloudflare's included, goes through one guard and one lease: withdrawal, readdressing, restoration, replacement, removal, the cloud entry fallback and DNS-01 cleanup. A record is let go only when Dockwell's own record changed, never because a sibling did, and a release can't be undone by a write decided before it.
- A restored control plane writes no DNS until an admin resumes it.
- Value-only ownership has one stated gap, a record deleted and added back by hand with Dockwell's value, and Cloudflare, Hetzner, deSEC and DigitalOcean keep the read-then-write gap against writers outside Dockwell. RFC 2136 and Route 53 have none.
- A server that returns to a fleet route on its own waits for an admin to send it its first key, which main didn't ask for.
- The agent build links nothing new. The control plane gains `miekg/dns` (slice 3) and the AWS clients (slice 5); `make budgets` measures both.
