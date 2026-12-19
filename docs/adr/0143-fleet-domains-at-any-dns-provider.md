# 0143. Fleet domains at any DNS provider

- Status: Proposed
- Date: 2026-12-18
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
- **You keep the records** (new, `RouteFleet.owner_dns`): no zone is connected. The certificate is proven by HTTP-01 answered by every ingress (section 5), and Dockwell shows the exact records to set, checks them live against public DNS, and says when they go stale (section 6).

`PlanFleetDomain` picks for itself: the zone's connected provider when one covers it (ADR 0136's and 0138's picking, unchanged), otherwise "You keep the records". It never asks which unless two providers tie, as today. A wildcard fleet route (`*.preview.example.com`) needs DNS-01, so with no connected zone it's refused: "*.preview.example.com needs a connected DNS provider. Without one, its certificate can't be issued. Connect the zone in Integrations."

### 2. Providers, and their order

Ranked by how many owners each unblocks, against how small its client is:

| Order | Provider | Who it unblocks | Client | Records | Ownership | Atomic guard | TTL floor | Writes |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 1 | RFC 2136 with TSIG | BIND, Knot, PowerDNS, Technitium, and the self-hosted DNS behind many home and small-office setups | `github.com/miekg/dns`, update and query | Per RRset, values added or removed one by one | Receipt and exact value | Yes: prerequisites (RFC 2136 section 2.4) | The server's, usually none | No protocol limit; one update in flight per zone |
| 2 | deSEC | Free DNSSEC hosting, popular with self-hosters | Standard library REST, about 6 endpoints | Per RRset, replaced whole | Receipt and exact value | No; serialized per RRset, as Hetzner | `minimum_ttl` per domain, set by deSEC (900 or 3600 in practice) | 2/s, 15/min, 100/h, 300/day per domain |
| 3 | DigitalOcean | Droplet owners whose domains are in DigitalOcean's DNS | Standard library REST, about 5 endpoints | Per record, by ID | Receipt, record ID and exact value | No; read by ID before delete | 30 s | 250/min, 5,000/h per token |
| 4 | Route 53 | AWS accounts | `github.com/aws/aws-sdk-go-v2/service/route53` | Per RRset, changed in an atomic batch | Receipt and exact RRset | Yes: a `DELETE` must match the RRset exactly | None | 5 requests/s per AWS account; one pending change per zone |

RFC 2136 goes first: one client covers every self-hosted server, and its guards are atomic. Route 53 goes last: its client is the largest dependency and its rights are the hardest to set up and to prove, though it unblocks many owners. Porkbun, Gandi LiveDNS and OVH are later work on the same seam: each is a small REST client, but Porkbun's 600 s TTL floor and OVH's signed requests make them a poorer fit for fleet records now.

The limits above were read from each provider's documentation on 2026-12-18 (deSEC's rate limits and token policies at `desec.readthedocs.io`). Each client reads them again when it's built, and the slice's tests pin what it assumes.

### 3. The seam in `dnsproviders`

Every new provider implements `RecordAPI`, so publishing, the record keeper, drift, DNS-01 and ADR 0138's moves take it unchanged. Three things it can't do as Cloudflare does get an explicit shape:

- **No comments (`Untagged`, a new optional interface whose `Untagged()` says the provider keeps no comment on a record).** RFC 2136, deSEC, DigitalOcean and Route 53 keep no comment on a record. For them:
  - A record's ID is deterministic, as Hetzner's is: `<kind>:<zone-id>:<name>:<type>:<base64url(canonical value)>`, except DigitalOcean's, which is its own record ID.
  - **What Dockwell owns is what its receipts say,** at that exact name, type and value (and, on DigitalOcean, ID). A value that changes outside Dockwell no longer matches, so it reads as changed (`cloudflare.let_go` with `drift = true`), never as Dockwell's.
  - `RecordsCommented` returns the live records that match a held receipt, so drift reads a zone in one listing and `markRecords` works as it does for Hetzner, comparing values only.
  - A record made by hand that already holds a value Dockwell wants is never silently adopted: the plan lists it as taken on, with ADR 0104's admin passkey (`CLOUDFLARE_TAKEOVER`), exactly as with Cloudflare and Hetzner.
  - The known gap: someone who deletes Dockwell's record and adds the same value by hand is indistinguishable from Dockwell's record. Dockwell would later withdraw or remove a record of the same value, which is what the owner's record meant anyway.
- **Guarded deletes where the protocol allows (`GuardedDeleter`).**
  - RFC 2136: the update that removes a value carries a value-dependent prerequisite naming the whole RRset as Dockwell last read it (RFC 2136 section 2.4.2). The server applies it only if nothing changed since, and the keep-one rule is part of the same check, so `DeleteKeepingOne` is atomic. An `NXRRSET` answer is `ErrOwnershipChanged`, read again on the next tick.
  - Route 53: a change batch of `DELETE` the RRset as read and `CREATE` it without the value. Route 53 refuses a `DELETE` that doesn't match exactly, and applies a batch whole or not at all, so it's atomic too.
  - deSEC and DigitalOcean: read, check ownership and siblings, then write, serialized per RRset inside the control plane, with Hetzner's non-atomic gap stated the same way: an outside writer between the read and the write can't be stopped at the provider's API.
- **One write per zone per tick (`Batcher`, optional: `Apply(ctx, zone, []Change) error`).** The record keeper already groups by provider and zone (ADR 0138 section 4). A provider that implements `Batcher` gets every change for a zone in one tick as one request: one RFC 2136 update message, one deSEC bulk `PATCH /domains/{name}/rrsets/`, one Route 53 change batch. Each is all or nothing at the provider; a refused batch fails every change in it, and each is retried on its own backoff, as today.
- **A TTL floor (`Zone.MinTTL`).** Read from the provider (deSEC's `minimum_ttl`; DigitalOcean's 30 s; none elsewhere). A fleet record takes the larger of 60 s and the floor. The plan and Traffic path say so where it's above 60 s: "deSEC keeps example.com's records for at least 3600 s, so a server that fails can stay in some visitors' DNS for up to an hour. Ask deSEC to lower the domain's minimum TTL." Visitors' clients still retry the other addresses, so it slows failover; it doesn't refuse the route.
- **Rate limits per quota scope.** ADR 0136's cooldown, keyed by kind and token hash, gains each provider's own scope: per deSEC domain, per DigitalOcean token, and per AWS account (from `sts:GetCallerIdentity`, so two keys on one account share a budget). Each client paces itself under its limit before the provider refuses: Route 53 at 4 requests/s per account, deSEC at 1 write/s and 12/min per domain. `PriorRequestNotComplete` on Route 53 is a retry after 1 s, not a failure.
- **Zones and pagination.** `Zones` lists the zones a credential reaches: deSEC's `GET /domains/` (500 per page, cursor links), DigitalOcean's `GET /v2/domains` (pages of 200), Route 53's `ListHostedZones` (markers of 100, private hosted zones left out). RFC 2136 has no zone list: the connection names its zones, and each is checked with an authoritative `SOA` query. RFC 2136 reads a name's records by a direct `RD=0` query to the primary, signed with the key, never by zone transfer, so the key needs no `AXFR` right.
- **Nameservers for ADR 0138.** `Zone.Nameservers` comes from the zone's apex `NS` (RFC 2136, by query), Route 53's delegation set, and the fixed sets of deSEC (`ns1.desec.io`, `ns2.desec.org`) and DigitalOcean (`ns1`, `ns2`, `ns3.digitalocean.com`). Two accounts at deSEC or at DigitalOcean can't be told apart by public delegation, so a move between two of them is refused as `same_nameservers`, as between two Hetzner projects.

### 4. Credentials and scope

Every credential is a `dns.provider` field marked `(sensitive)`, sealed at rest as every sensitive field is, held by the control plane alone and sent to no agent. The agent build links none of these clients (section 9). A key is replaced through the provider's sheet, by the same plan and live check as connecting it; ADR 0136's rule that a rotation can't move a zone holding receipts to another zone ID applies to all of them.

The narrowest scope Dockwell asks for, and how the live check proves it:

| Provider | What Dockwell asks for | Proving it without a lasting write |
| --- | --- | --- |
| RFC 2136 | A TSIG key (`hmac-sha256` by default; `hmac-sha384` and `hmac-sha512` taken; MD5 and SHA-1 refused) allowed to update `A`, `AAAA` and `TXT` in its zones alone. The sheet offers **Copy BIND policy** and **Copy Knot ACL** for the zones entered, such as `update-policy { grant dockwell. subdomain example.com. A AAAA TXT; };`. PowerDNS can't limit a key by type, and the sheet says so. | An `SOA` query signed with the key proves the key (`BADKEY`, `BADSIG` and `BADTIME` each have their own message). An update that deletes a value that can't exist (`A 0.0.0.0` and `AAAA ::` at the zone's apex, and a random 32-byte `TXT` at `_dockwell-check.<zone>`) is checked against the key's rights and changes nothing: `REFUSED` or `NOTAUTH` says the key lacks that type, `NOERROR` says it has it. The check reads the `SOA` serial before and after and fails closed if it moved. |
| deSEC | A token with no `perm_manage_tokens`, `perm_create_domain` or `perm_delete_domain`, restricted by policies: a default policy with no write, and write on `A`, `AAAA` and `TXT` for each of its domains. Recommended: `allowed_subnets` set to the control server's addresses. | `GET /auth/tokens/` answering 403 proves the token can't manage tokens; a 200 sets `MakesTokens`, and the panel warns. Write is unknown until a probe: a `TXT` at `_dockwell-check.<domain>` with a random value, removed at once, through ADR 0136's cleanup queue. The name is fixed so a policy can name it. |
| DigitalOcean | A custom-scoped token with `domain:read` and `domain:update` alone. DigitalOcean can't limit a token to one domain, and the sheet says so. | Reading `/v2/domains` proves read. Write takes the same probe at `_dockwell-check.<domain>`, removed at once. |
| Route 53 | An IAM user's access key with a policy on the chosen hosted zones' ARNs alone: `route53:GetHostedZone`, `route53:ListResourceRecordSets`, `route53:ChangeResourceRecordSets`, the last limited by `route53:ChangeResourceRecordSetsRecordTypes` to `A`, `AAAA` and `TXT`; plus `route53:ListHostedZones`, which can't be limited to a zone and is optional: without it, the sheet takes hosted zone IDs instead of offering a picker. The sheet offers **Copy IAM policy** for the zones chosen. | `sts:GetCallerIdentity` names the principal; an account root key sets `MakesTokens` and is refused, as a Cloudflare Global API Key is. `GetHostedZone` proves read. Write is proven with no write: one change batch that `CREATE`s a `TXT` at `_dockwell-check.<zone>` and `DELETE`s one that doesn't exist. IAM authorizes the whole batch first, so `AccessDenied` says the key lacks a right; Route 53 then refuses the batch as invalid and applies none of it, so `InvalidChangeBatch` says it has them. |

The check runs again at plan time for the names and types the plan writes, where it needs no lasting write (RFC 2136 and Route 53), so a key limited to some names is refused before anything is written: "The key dockwell. can't update A records at www.example.com. Dockwell can't keep its records. Allow A and AAAA updates for www.example.com in the server's update policy."

Route 53 never reads ambient credentials: no environment, shared config or instance metadata (the client is built from `aws.Config` with a static credentials provider, not `config.LoadDefaultConfig`). A test binary already refuses a metadata service. Assuming a role with an external ID is later work, as it still needs a key to start from.

RFC 2136 reaches its server through `netguard` like every other outbound request. A server on a private address is common for BIND at home, so an install admin may allow private addresses for this connection on its sheet, as for other admin-set targets; the mesh's ranges stay refused (`netguard.RefuseMesh`).

### 5. The certificate without a connected zone: HTTP-01 on every ingress

The fleet certificate (`fleet.<domain>`) is still ordered once, by the control plane, and pushed to every ingress sealed to its stream, the first key to each server confirmed by an admin's passkey (`AccessCertificateKey`, ADR 0088). Only its proof changes:

- **The control plane pushes the answer to every ingress before it accepts the challenge.** For each HTTP-01 challenge it computes the key authorization and sends it to each server the route runs on (`PutChallengeCall`, agent 780: domain, token, key authorization, expiry). Each agent puts a terminal route for `/.well-known/acme-challenge/<token>` at that host ahead of every other route on port 80, as `installHTTP01ChallengeRoute` does now, and takes it out on `remove` or at its expiry, 10 minutes at most. A token and its key authorization are public by design, so they need no sealing.
- **It checks every address before it tells the CA to look.** The control plane GETs `http://<address>/.well-known/acme-challenge/<token>` with the domain as `Host`, for every serving server's IPv4 and IPv6 address, and for every address public DNS gives for the name (`DelegationReader`). Only when each answers with the key authorization does it accept the challenge. The CA validates from several places, each of which may be sent to any address in DNS, so one server that doesn't answer fails the order. One that can't is named: "web-3 doesn't answer the certificate check at 203.0.113.12. example.com's certificate can't be renewed while DNS sends visitors there. Remove 203.0.113.12 from example.com's DNS, or open port 80 on web-3."
- **An address in public DNS that isn't a serving server** (stale, section 6) fails the same check, and the order waits with that message rather than spending a failed authorization against the CA's limits.
- **Renewal is the same, once per domain,** in ADR 0088's window. A server that joins between orders gets the certificate as any fleet server does; it needs no challenge of its own.

`checkFleetProof` allows a fleet route with no proving provider when `RouteFleet.owner_dns` is set, the route isn't a wildcard, and every server it runs on answers challenges (`Hello.answers_challenges`, agent 780); a server whose agent doesn't is left out by the plan with "Update the agent on web-3, then plan this again", as ADR 0120 does for fleet balancing. ADR 0120's refusal of a fleet route "that proves itself by HTTP" stays for routes that ask each server to get its own certificate by HTTP; the fleet certificate proven by HTTP is the control plane's.

### 6. You keep the records: what Dockwell shows and checks

The interface can't write these records, so it does what it can: shows them exactly, copies them in one click, checks them live, and says when they're stale. Traffic path's DNS step for an `owner_dns` domain shows (`TrafficPath.owner_dns`, `TrafficOwnerDns`):

- **The records to set,** one row each: `example.com  A  60  192.0.2.10`, `example.com  AAAA  60  2001:db8::10`, with **Copy records** (all of them, as zone-file lines) and a copy button on each value.
- **What public DNS says now,** read through `DelegationReader` from the zone's own nameservers (`RD=0`) and two of three public resolvers, every 5 minutes while Traffic path is open or a problem stands, every hour otherwise, and on **Check again** (throttled to 10 s per domain).
- **One state, with its action:**

| State | Shown as | Action |
| --- | --- | --- |
| Matches | "DNS points at every server" | None |
| Missing | "DNS doesn't point at web-3 yet. Visitors reach the other servers only." | **Copy records** |
| Stale | "DNS still points at 198.51.100.7, which doesn't serve example.com. Some visitors' requests fail there." | **Copy records**, which leave the stale address out |
| Not yet seen | "DNS doesn't point at any server yet. Set the records below." | **Copy records** |
| Can't tell | "Dockwell can't read example.com's DNS right now." | **Check again** |

- **A server that fails** can't be withdrawn: "web-2 isn't serving example.com. Visitors sent to 192.0.2.11 by DNS fail until it's back. Remove it from DNS if it won't be." Visitors' clients retry the other addresses, as they do after any failure inside a record's TTL.
- **An alert** (`CONDITION_OWNER_DNS_STALE`, 780, on by default) fires when a domain has stayed Stale or Missing for 30 minutes, or when a stale address is all that stands between a server's removal and its certificate's renewal, with **Open Traffic path**.

**When a server joins,** the plan that adds it says: "Add 203.0.113.12 to example.com's DNS. Until you do, web-3 serves no visitors." It serves at once; it just isn't sent visitors.

**When a server leaves a route** (dropped from it, drained for good, or removed), the owner's records still send visitors to it, so it leaves gently:

- Dropping it from the route or draining it keeps its ingress for the domain, forwarding over the private network to the replicas that remain, and marks it leaving (`RouteFleet.leaving`, with the time). The plan says: "web-3 keeps serving example.com until DNS stops pointing at it, then stops. Remove 203.0.113.12 from example.com's DNS."
- It stops once public DNS has left it out for the record's TTL as read (at least 60 s, at most 48 h), in a change of its own that the plan described, as ADR 0120's returning servers are added (`domains.Returns`).
- **Stop serving now** (the developer who could drop it) ends the wait at once, its consequence stated: "Visitors DNS still sends to 203.0.113.12 get no answer."
- Removing a server altogether can't keep it serving. Its plan lists each `owner_dns` domain still pointing at it with "Remove 203.0.113.12 from example.com's DNS first, or visitors sent there get no answer", and goes ahead when reviewed.

### 7. Moves and failure

**Moves keep ADR 0138's machinery.**

- Between two connected providers, new ones included: ADR 0138 unchanged. Its authoritative checks query each provider's nameservers (section 3); `same_nameservers` refuses deSEC to deSEC and DigitalOcean to DigitalOcean.
- **From a provider to "You keep the records"** is ADR 0138's **Release DNS management** (install admin, passkey, `DNS_HAND_OVER`), which now also sets `RouteFleet.owner_dns` and moves the certificate's proof to HTTP-01 in the same plan. Release keeps pinning DNS-01 to a provider while one still proves the name; the proof moves to HTTP-01 only when the plan says so and no wildcard needs DNS-01. Traffic path then shows the released records as "You keep the records", at Matches.
- **From "You keep the records" to a provider** is publishing through it again (ADR 0138): the plan reads the zone, finds the owner's records at the serving servers' addresses, and lists each as taken on (`CLOUDFLARE_TAKEOVER`, admin passkey), kept in place with the fleet TTL. A record that points elsewhere is listed as replaced, kept as a copy under Integrations, as ADR 0104 has it. Nothing goes dark: every value that was answering keeps answering. The certificate's proof moves to DNS-01 at its next renewal.

**A provider outage or a refused write.**

- **During a plan's apply:** a step that writes a record is retried as ADR 0136 has it. If it can't go through, the change stops with that step failed, and nothing after it runs. The step's message names the provider's answer as fact, consequence and fix, such as "deSEC refused the change for example.com: too many requests. Records for example.com stay as they were. Dockwell tries again at 14:32, or try now." Records already written in the change are receipts, and a retry of the change writes only the rest.
- **In the record keeper:** a provider that's down or refuses holds up only its own zone, retried at 5 s doubling to 5 minutes (ADR 0120), and raises "domain unpublished" in the provider's words. A withdrawal that can't go through leaves the failing server's record in DNS; Traffic path says "Dockwell can't reach Route 53, so web-2 stays in example.com's DNS while it fails." A restore that can't go through leaves the server out.
- **During a recovery** (the keeper putting servers back after an outage, or a control-plane start): changes for a zone wait for its rate limit and go as one batch where the provider takes one. deSEC's 15 writes a minute per domain fit a whole fleet's changes in one batch, so a recovery costs one write per zone, not one per server.
- **Route 53's account-wide limit** is shared by every zone in the account, and by anything else that calls Route 53 with it. Dockwell paces itself to 4 requests a second and backs off on `Throttling`; the keeper's 30 s promise holds for the 2 to 10 servers and few zones this record is for, as one tick's changes are one batch per zone.
- **deSEC's daily limit** (300 writes per domain) is the bound a flapping server could reach. The record keeper's hold-down (2 minutes doubling to 30) already keeps a server that fails again and again to a few writes an hour; on deSEC, a domain that has used 250 writes in a day stops restoring servers until the day turns, keeps withdrawing them, and Traffic path says why.

### 8. Permissions

As the DNS connection rules already are:

- **Connecting, rotating or removing any DNS provider** is an install admin's, with a passkey for the plan that saves its credential, as for Cloudflare and Hetzner (ADR 0088, 0136). Allowing private addresses for an RFC 2136 server is part of that plan.
- **Planning a fleet route**, with either way of serving it, is a developer's plan for routes in their project (ADR 0120). Its record writes are steps of the change. Taking on a record Dockwell didn't make needs an admin's passkey (`CLOUDFLARE_TAKEOVER`). Each certificate key's first delivery to a server needs an admin's passkey (`AccessCertificateKey`), however the certificate was proven.
- **Release DNS management** stays an install admin's, with a passkey (`DNS_HAND_OVER`). **Stop serving now** for a leaving server is whoever could have dropped it from the route.
- **Seeing** the records to set and what public DNS says is anyone who can read the domain; a provider's account details stay admin-only, as `DnsProviderInfo` already is.

### 9. Libraries

- **`github.com/miekg/dns` v1.1.74** (2026-12-02). It's what CoreDNS, lego and ExternalDNS use for dynamic update and TSIG, and it's the only Go library with both. Its README says v1 now takes only specific fixes, with v2 at `codeberg.org/miekg/dns`, which is at v0.6 and not yet stable. Dockwell takes v1, which v1.1.74 shows is still fixed, wrapped in `dnsproviders/rfc2136.go` alone so moving to v2 at its 1.0 touches one file. It needs `golang.org/x/net` v0.63.0, `x/sync` and `x/sys`, all at or below what `go.mod` holds. Building TSIG and update messages on `dnsmessage` by hand is rejected below.
- **`github.com/aws/aws-sdk-go-v2/service/route53` v1.73.3** (2026-12-01), with `github.com/aws/aws-sdk-go-v2` v1.49.0 and `github.com/aws/smithy-go` v1.28.11. AWS maintains it, releasing several times a week. Dockwell takes the service client and the core module alone: not `config` or `credentials`, which would read the environment and instance metadata. The SigV4 signer is AWS's.
- **deSEC and DigitalOcean** are standard-library REST clients, as Hetzner's is (ADR 0136): a few JSON endpoints each, through `netguard`.

Every version above was at least 14 days old on 2026-12-18; the slice that adds it takes the newest release that is, and records it.

None of it is linked into the agent build: `internal/control/dnsproviders` is control-plane only, and `cmd/dockwell/build_test.go` doesn't change. The agent gains one call that installs a static route in Caddy, in `internal/ingress`, which it links already.

### 10. Testing

- **A fake for each provider,** as `cftest` and `hztest` are: `rfc2136test` (an in-process server on `miekg/dns`'s own server code, with TSIG, prerequisites, `REFUSED` per type and a steerable serial), `desectest` (policies, `minimum_ttl`, bulk atomicity, 429 with `Retry-After` per domain), `dotest` (record IDs, pages, scopes) and `route53test` (change batches with exact-match deletes, `PriorRequestNotComplete`, `Throttling`, IAM refusals before validation). Each passes the same shared `RecordAPI` conformance suite, which ADR 0136's providers join.
- **Real RFC 2136 servers in CI.** Knot DNS and PowerDNS Authoritative, each pinned by image digest, in the Docker job, named so it runs them (`TestRFC2136OnRealKnot`, `TestRFC2136OnRealPowerDNS`), with `DOCKWELL_TEST_RFC2136` naming each as `DOCKWELL_TEST_CADDY` names Caddy. They check the no-write probe (the serial doesn't move), the prerequisite guard against a concurrent outside update, TSIG refusals, and a fleet withdrawal and restore. BIND joins if its packaged build can be pinned the same way.
- **HTTP-01 across two ingress servers on real Caddy and Pebble.** Two Caddy instances on two loopback addresses, Pebble's test DNS (`pebble-challtestsrv`) answering the domain with both: the order succeeds only once both answer, fails with web-3's message when one is stopped, and the challenge routes are gone afterwards (`TestFleetHTTP01OnEveryIngressOnRealCaddy`, under `DOCKWELL_TEST_CADDY` and `DOCKWELL_TEST_PEBBLE`).
- **Route 53 and deSEC have no local server.** Their fakes are the tests; the no-write probe's claim that IAM authorizes a batch before validating it is checked once against a real AWS account by hand before slice 4 merges, and recorded in its pull request.
- **e2e:** a new `web/e2e/fleet-owner-dns-flow.ts` (serve from every server with no zone connected, copy records, the steered `DOCKWELL_TEST_DELEGATION` stand-in moving through Not yet seen, Matches and Stale, a server leaving, desktop and phone); `dns-providers-flow.ts` gains each new provider's sheet against its fake; `dns-move-flow.ts` gains "You keep the records" to a provider and back.

### 11. Slices

Each slice ships on its own. Fields added to existing messages take 780 to 789, in every proto file (free on main at `3de629a5a`); new messages number from 1.

1. **You keep the records, with HTTP-01 on every ingress** (sections 5 and 6, and the moves to and from it in section 7). It comes first because it unblocks every owner at once, at any provider.
   - Proto: `RouteFleet.owner_dns` 780, `RouteFleet.leaving` 781 (`RouteFleetLeaving`); agent.proto `Call.put_challenge` 780 (`PutChallengeCall`), `Hello.answers_challenges` 780; `PlanFleetDomainRequest.owner_dns` 780, `stop_leaving` 781; `TrafficPath.owner_dns` 780 (`TrafficOwnerDns`, `OwnerDnsState`); `GetTrafficPathRequest.check_owner_dns` 780; `TrafficCertificateRenewal.proof` 780 (`CertificateProof`: DNS, HTTP on every ingress); `AlertRule.Condition.CONDITION_OWNER_DNS_STALE` 780.
   - Migration `0090_owner_dns.sql`: `owner_dns_checks` (domain, the last public answer by family, when each address was first and last seen, `stale_since`, `checked_at`), so a leaving server's wait and the alert's 30 minutes survive a restart; and the proof kind (DNS-01 or HTTP-01) beside each stored fleet certificate.
   - Packages: `internal/control/certificates` (an HTTP-01 solver beside the DNS-01 one), `internal/revision/certificates.go`, `internal/control/fleetingress`, `internal/control/domains`, `internal/ingress` and `internal/ingress/caddy` (the challenge route), `internal/agent` (the call), the panel's Traffic path.
   - Tests: the Pebble test, `checkFleetProof`'s matrix (provider, owner DNS, wildcard, an agent that can't answer), a leaving server's wait across a restart, `fleet-owner-dns-flow.ts`.
2. **The seam, and RFC 2136.** `Untagged`, `Batcher`, `Zone.MinTTL`, the shared conformance suite, the per-scope pacing; the RFC 2136 client and sheet.
   - Proto: `DnsProvider.rfc2136` 780 (`DnsProviderRfc2136`: server 1, key name 2, algorithm 3, secret 4 sensitive, allow private 5); `CheckDnsProviderRequest.rfc2136` 780; `CheckDnsProviderResponse.scope` 780 (`DnsScopeCheck`: name, type, state); `DnsProviderInfo.rfc2136_server` 780, `rfc2136_key_name` 781; `DnsZoneCheck.minimum_ttl` 780. Kind `rfc2136` in `internal/resource/dnsprovider`.
   - No migration: receipts are `cloudflare_records` rows with `provider_kind = 'rfc2136'`.
   - Module: `github.com/miekg/dns`.
   - Tests: `rfc2136test`, the conformance suite on the Cloudflare, Hetzner and RFC 2136 fakes, the Knot and PowerDNS jobs, `dns-providers-flow.ts`.
3. **deSEC and DigitalOcean.** Two REST clients on the seam; the TTL floor in plans and Traffic path; deSEC's daily budget.
   - Proto: `TrafficEntry.ttl_floor` 780; `DnsProviderInfo.makes_tokens_reason` 782 (deSEC's token-management flag, Route 53's root key). Kinds `desec`, `digitalocean`.
   - No migration, no new modules.
   - Tests: `desectest`, `dotest`, the rate-limit and daily-budget cases, `dns-move-flow.ts` refusing `same_nameservers` between two deSEC accounts.
4. **Route 53.** The SDK client, the IAM policy the sheet copies, the no-write batch probe, account-wide pacing.
   - Proto: `DnsProvider.route53` 781 (`DnsProviderRoute53`: access key ID 1, secret access key 2 sensitive, hosted zone IDs 3); `CheckDnsProviderRequest.route53` 781; `DnsProviderInfo.aws_principal` 783. Kind `route53`.
   - No migration. Modules: `github.com/aws/aws-sdk-go-v2/service/route53`, `github.com/aws/aws-sdk-go-v2`, `github.com/aws/smithy-go`.
   - Tests: `route53test`, the change-batch guard against an outside edit, `PriorRequestNotComplete` and `Throttling`, the manual AWS check of the probe.

No slice changes `cmd/dockwell/build_test.go`. `make budgets` runs on slice 1 (the agent's challenge route) and slice 4 (the control plane's size with the SDK).

### Open questions

- **deSEC's restricted tokens and the domain list.** deSEC says a restricted token "cannot perform other actions, such as retrieving account information", and that any token reads every RRset. Whether it can list domains (`GET /domains/`) isn't stated; if not, the deSEC sheet takes domain names as RFC 2136's does. Slice 3 settles it against the service.
- **The Route 53 no-write probe** rests on IAM authorizing a whole change batch before Route 53 validates it. That's how AWS authorizes every call, but it's not documented for this one; if it fails, Route 53 falls back to a probe write at `_dockwell-check.<zone>`, removed at once, as deSEC's.
- **RFC 2136 no-op deletes.** BIND and Knot are expected to leave the serial alone for an update that changes nothing, and PowerDNS too. The check fails closed if the serial moves, so a server that bumps it is safe but noisy; the CI jobs settle Knot and PowerDNS, and BIND waits on a pinned build.
- **How long a leaving server waits** when public DNS can't be read: the 48 h fallback of ADR 0138 is safe but long for a server someone wants gone; **Stop serving now** covers it, and the alert says when the wait ends.
- **DigitalOcean tokens making tokens.** DigitalOcean documents no API to make personal access tokens, so `MakesTokens` is false; if a scope that does appears, slice 3 checks for it.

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
- **Refusing deSEC until its TTL floor is 60 s.** It would leave deSEC's owners on one server. A slower withdrawal, stated in the plan, still beats none.

## Consequences

- A fleet domain works whatever its zone: through Cloudflare, Hetzner, RFC 2136, deSEC, DigitalOcean or Route 53 with records kept within 30 s (or the provider's TTL floor), or with the owner's own records, shown exactly, checked live and called stale when they are.
- Without a connected zone, a server that fails stays in DNS until it's back or the owner removes it; clients retry the other addresses. The plan and Traffic path say so, and connecting the zone later takes the owner's records on in place.
- The control plane makes more requests: public DNS reads for owner-DNS domains (every 5 minutes at most while a problem stands), and the HTTP-01 pre-check of every address once per order.
- Value-only ownership has one stated gap, a record deleted and added back by hand with Dockwell's value, and deSEC and DigitalOcean keep Hetzner's read-then-write gap. RFC 2136 and Route 53 have none.
- The agent build links nothing new. The control plane gains `miekg/dns` (slice 2) and the Route 53 client (slice 4); `make budgets` measures both.
