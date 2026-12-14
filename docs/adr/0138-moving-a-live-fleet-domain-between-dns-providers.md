# 0138. Moving a live fleet domain between DNS providers

- Status: Proposed
- Date: 2026-12-11
- Amends [ADR 0136](0136-provider-neutral-dns-and-hetzner-dns.md) (unified DNS scope rule and live provider moves deferred to `#1156`), [ADR 0104](0104-adding-a-domain-publishes-it.md) (domain publishing) and [ADR 0120](0120-fleet-ingress.md) (fleet ingress DNS records).

## Context

[ADR 0136](0136-provider-neutral-dns-and-hetzner-dns.md) introduced a provider-neutral DNS layer and Hetzner DNS alongside Cloudflare, and deferred live provider moves to `#1156`. Today Dockwell refuses any plan that reassigns a domain across distinct `(providerKind, zoneID)` scopes while any managed record still exists at the previous scope (`dns_provider_move_unsupported`).

The reason for that refusal is fundamental to DNS: a provider's API accepts records for a zone it holds even when the domain's registrar still delegates the zone to a different provider. Confirming a write through the destination provider's API proves nothing about which nameservers visitors' recursive resolvers actually query. Deleting the old provider's records before public delegation moves, or before the new provider's authoritative nameservers answer for every serving server and address family, can leave the domain with no answer.

At the same time, when an operator connects two providers that hold the same zone (for example Cloudflare and Hetzner during a migration), Dockwell currently refuses to auto-pick a provider for a new route and always asks, even when public DNS delegation already tells which provider is live for that zone.

## Decision

### 1. Learning public delegation and verifying authoritative answers

Dockwell reads public DNS behind a control-plane interface (`dnsproviders.DelegationReader`, never linked into the agent build) with three operations: reading a zone's public delegation (`Delegation`), querying an authoritative nameserver directly (`AuthoritativeLookup`), and reading a source zone's apex NS/SOA TTL (`ZoneNSAndSOATTL`).

#### Public delegation via independent public resolvers and parent referrals

- **Recursive check:** `PublicDelegationReader` queries three independent public recursive resolvers in parallel (`1.1.1.1:53`, `8.8.8.8:53`, and `9.9.9.9:53`) for `NS <zone>` and `DS <zone>` using wire DNS (`golang.org/x/net/dns/dnsmessage`) over UDP with automatic TCP fallback on truncation (`TC=1`).
- **Parent-side referral check:** In parallel, `PublicDelegationReader` finds the nearest ancestor with an exact `NS` answer and sends non-recursive (`RD=0`) `NS <zone>` queries to its servers. It uses the referral's authority section and treats an authoritative child apex answer as inconclusive. Disagreement among answering parent servers reports a split.
- **Source zone TTL & DNSSEC checks:** During live moves, Dockwell also queries the source zone's assigned nameservers directly (`RD=0`) for apex `NS` and `SOA` TTLs (`ZoneNSAndSOATTL`) and apex `DNSKEY` records (`ZoneDNSKEY`, every nameserver in parallel), and reads Cloudflare's DNSSEC status (`GET /zones/{id}/dnssec`) alongside the public `DS` query.
- **Timeouts:** `3 s` per resolver query and `5 s` overall deadline.
- **Agreement rule:**
  - At least **2 of the 3** public recursive resolvers must reply `NOERROR` with a non-empty `NS` set, and every answering resolver must return the **exact same normalized set** of nameserver hostnames (lowercase, trailing dot stripped, sorted, deduplicated).
  - For live move transitions (both Finish and Cancel), the **parent referral** must also agree on the same provider. Requiring both parent referral and 2-of-3 recursive agreement prevents child-only apex NS edits from fooling Finish while still detecting mid-transition split caches naturally.
  - If two or more resolvers answer and disagree (or if parent and recursive resolvers disagree during cutover), delegation is reported as **split** (or **parent mismatch** when child apex NS points at the destination while the parent still delegates elsewhere).
  - If fewer than two resolvers answer `NOERROR` with `NS` records, delegation is reported as **unavailable** with a structured cause (`no_reply`, `servfail`, `nxdomain`, `no_ns`, or `disabled`).
- **Why both public resolvers and parent referral:**
  - A server's host resolver (`/etc/resolv.conf`) may have split-horizon overrides, single-cache staleness, or provider-local shortcuts.
  - Reading the parent referral alone updates minutes after a registrar edit while visitors' recursive resolvers still cache the previous delegation; reading recursive resolvers alone can be fooled if someone edits the child zone's apex NS RRset without changing registrar delegation. Combining both gates each move transition on genuine registrar delegation AND recursive convergence.
- **Caching:** Interactive route checks (`CheckDomain` and `ListDnsProviders` provider disambiguation) cache delegation results (`agreed`, `split`, and `unavailable`) for `15 s` when `!fresh` so filtered networks do not stall every form check. `PlanFleetDomain` reads delegation fresh (`fresh=true`) when the caller did not specify `dns_provider` (the panel passes `delegated_provider` explicitly when `ListDnsProviders` resolved it). Live move evaluation, move planning (`PlanDnsProviderMove`), and apply-time safety re-checks **never** use this cache.

#### Comparing NS names against each provider's assigned nameservers

`dnsproviders.Zone` records `Nameservers []string` (normalized lowercase, no trailing dot):

- **Cloudflare:** read per zone from `GET /zones` (`name_servers`, and `vanity_name_servers` when configured). Because Cloudflare assigns distinct nameserver pairs per zone/account, this distinguishes Cloudflare from Hetzner and even distinguishes two separate Cloudflare accounts holding the same zone name.
- **Hetzner:** read per zone from `GET /v1/zones` (`authoritative_nameservers.assigned`, verified against Hetzner Cloud API v1 docs). When a response omits `assigned`, Dockwell falls back to Hetzner's three fixed primary nameservers: `helium.ns.hetzner.de`, `hydrogen.ns.hetzner.com`, and `oxygen.ns.hetzner.com`. Because Hetzner assigns the same fixed nameserver set across projects, two Hetzner Cloud projects holding the same zone name cannot be told apart by public NS records; Dockwell treats them as ambiguous when picking a provider and refuses a delegation-keyed move between two scopes whose assigned nameserver sets are identical.
- **Matching rule:** A conclusive public delegation set `D` matches a provider zone with assigned nameserver set `N` if and only if:
  1. Both `D` and `N` are non-empty.
  2. Every nameserver in `D` belongs to `N` (`D` is a subset of `N`), so any mixed or partial registrar configuration that still includes another provider's nameserver never matches.
  3. `|D| >= min(2, |N|)`, so a single stray NS record cannot match a multi-NS provider while registrars limited to two NS entries on Hetzner still match.

#### What "can't tell" means and when Dockwell asks

Delegation "can't tell" when any of the following holds:

- Public delegation is `unavailable` (blocked egress, timeout, SERVFAIL, NXDOMAIN).
- Public delegation is `split` (answering resolvers or parent servers disagree), or the recursive and parent checks point at different providers.
- `D` matches **zero** connected candidate zones (for example, the registrar delegates the zone to a third-party DNS host not connected to Dockwell, or still holds mixed NS records).
- `D` matches **two or more** connected candidate zones (for example, two Cloudflare connections pointing at the same zone ID, or two Hetzner projects sharing Hetzner's fixed nameservers).

When a new route (Add domain, New website, Catalog install) or an unpublished fleet domain (`PlanFleetDomain`) is covered by two or more eligible connected providers for the same most-specific zone:

- If both the parent referral and the recursive results match **exactly one** candidate provider zone, Dockwell picks that provider automatically without asking.
- If delegation can't tell, Dockwell falls back to asking the operator to choose (via `CLOUDFLARE_NAME_AMBIGUOUS_PROVIDER` / `FleetProviderPickerSheet` / `dns_provider`), never guessing alphabetically.

#### Direct authoritative verification of the new provider

Before a live move can reach `verified` or release old records, Dockwell queries **every** assigned authoritative nameserver `ns` in `N(destination)` directly on UDP/TCP port 53 with `RD=0` (non-recursive), `3 s` per-nameserver timeout and `5 s` overall deadline:

- Resolves `ns` to IP address(es), sends `A` (when any serving server has IPv4) and `AAAA` (when any serving server has IPv6) queries for `<domain>`.
- Requires `RCode == NOERROR` and `Authoritative == true` (`AA=1`) from **every** assigned nameserver.
- For DNS-only routes (`ROUTE_WAY_OWN_HTTPS`), the returned `A` and `AAAA` sets on every nameserver must contain **every** serving ingress server's public IPv4 and IPv6 address (and at least one live serving server must exist).
- For Cloudflare proxied routes (`ROUTE_WAY_PROXY`), Cloudflare's authoritative servers return edge anycast addresses rather than origin IPs, so the check verifies committed destination receipts, queries the destination provider's API fresh (`RecordsAt`) to confirm every serving server's live proxied origin record is still present, AND confirms every assigned Cloudflare nameserver returns `AA=1`, `NOERROR`, and at least one public `A` (and `AAAA` when serving IPv6) record.

#### Residual-TTL quiet period before deleting records

Seeing 2-of-3 public resolvers return the new nameservers from one vantage point proves only that those caches turned over, not that every ISP, corporate, or anycast resolver cache expired. Parent referral NS TTLs (for example `172800 s` / 48 h on `.com`) and source apex NS/SOA TTLs can keep other resolvers querying the previous provider for up to two days.

- **Quiet period computation:** Dockwell waits for the longest parent referral NS TTL and source apex NS/SOA TTL it observed before or after the switch. If either value can't be read after the switch, the wait is at least **48 h**. A shorter TTL read later cannot shorten a wait.
- **Tracking:** Finish starts the clock at the latest of the last parent or recursive answer showing a source nameserver, the first agreed destination reading after source evidence, and the first conclusive reading after more than two minutes without agreement on either provider. Unreadable or split checks shorter than that threshold advance the clock only if they showed a source nameserver. Dockwell persists the evidence and the last conclusive reading, so a restart counts by the elapsed time since that reading.
- **Enforcement:** Finish-with-delete requires fresh agreement on the destination, authoritative verification, and an elapsed quiet period. Dockwell checks these when planning and again when rebuilding the plan before committing the route. Each source record removal can be retried without repeating the delegation check mid-batch.
- **Release exception:** **Finish and release old records** (`release_without_delete`, admin passkey) preserves source DNS records and is available once the destination is verified.
- **Reverse quiet period on Cancel:** Cancel requires fresh agreement on the source. Evidence of destination nameservers or more than two minutes without a conclusive reading signals possible destination exposure. Once delegation agrees on the source again, Cancel waits using the longest parent referral and destination apex NS/SOA TTLs, with a **48 h** minimum when either cannot be read. Traffic path shows the end time.

#### DNSSEC safety before prompting a nameserver switch

Changing a DNSSEC-signed zone's nameservers while validating resolvers still hold a `DS` record for the old provider causes them to return `SERVFAIL` for every name in the zone. Watching starts at Start, so a DS removed shortly before Start is never seen, and a resolver can still hold it for up to its TTL (86400 s under `.com`). Three public resolvers answering "no DS" don't show that no other cache holds it.

So Dockwell skips the DS cache wait only for a zone the source never signed:

- every source nameserver answers authoritatively with no apex `DNSKEY`;
- the source provider doesn't report signing (Cloudflare's status is `disabled`, or the provider has no status);
- the parent and resolvers show no DS at every conclusive reading from Start;
- no stretch without a conclusive reading exceeds two minutes.

A resolver holding a DS for an unsigned zone already fails it, so moving it adds no failure. Traffic path then shows the destination nameservers as soon as the records are ready.

Anything else requires the wait: a `DNSKEY` at any source nameserver, signing reported (`active`, `pending` or `pending-disabled`), a `DNSKEY` or DS that can't be read, a DS sighting, or a blind stretch. Once required, the wait stays required for the move. It starts on the first confirmed DS absence, lasts for the longest observed DS or parent NS TTL, and uses at least 48 hours when no full DS TTL was seen. A new DS sighting or a blind stretch restarts it, with the fallback after a blind stretch. The clock survives restarts. While DS cannot be checked, Traffic path keeps the nameservers hidden and says why. Cloudflare signing can be turned off through a reviewed passkey action after the same DS checks and wait, while delegation agrees on Cloudflare. Dockwell checks this again at plan and provider apply time.

#### Test isolation (`DOCKWELL_TEST=1`)

Tests ask nothing beyond the machine they run on. `PublicDelegationReader` refuses to dial external resolvers whenever `testing.Testing()` is true or `DOCKWELL_TEST=1` is set. Unit tests inject an in-memory fake implementing `DelegationReader`, whose zones are unsigned unless a test sets a `DNSKEY` state. Under `DOCKWELL_TEST=1`, a real binary uses `DOCKWELL_TEST_DELEGATION` (pointing to a loopback HTTP stand-in that e2e flows can steer, including `/dnskey`) and returns `unavailable`, with `DNSKEY` unknown, without touching the network when `DOCKWELL_TEST_DELEGATION` is unset.

### 2. Move state machine, desired state and persisted phases

A live fleet domain DNS provider move is represented in two coordinated places:

1. **Desired state in revisions (`RoutePublish.move`, field `5` on `RoutePublish`):**
   - Until a cleanup or release revision commits, `RoutePublish.provider` and `RoutePublish.way` remain on the source provider.
   - `RoutePublish.move` (`RouteDnsMove`) names the destination `provider`, destination `way` (`ROUTE_WAY_OWN_HTTPS`, or `ROUTE_WAY_PROXY` on Cloudflare), and optional `takes_over` consent for hand-made records at the destination.
   - `RoutePublish.release_previous` (field `6`, transient and stripped by `StripTransient` before storing revisions) lets an admin with a passkey release old records without calling an unreachable old provider during Finish.
   - `RoutePublish.release_move` (field `7`, transient and stripped by `StripTransient`) mirrors `release_previous` for Cancel when the destination provider becomes unreachable before delegation moves (`Cancel and release new records`, admin passkey, gated on confirmed source delegation).
   - `RoutePublish.release_dns_move` switches the route to manual DNS through a reviewed revision and is stripped before that revision is stored. The provider step detaches the receipts and closes the move.
   - Only `internal/revision` writes revisions (`store.DB.Revise`, PRD principle 2). Every action that creates or deletes DNS records (Start, Cancel, Finish) is a reviewed revision through `DomainService.PlanDnsProviderMove`.
2. **Operational move state (`dns_provider_moves`, migration `0078`):**
   - Persisted per `domain` (primary key) with pinned `from_*` and `to_*` provider/zone metadata, `from_nameservers`, `phase`, `expected_nameservers`, `observed_nameservers`, `delegation_state`, `delegation_split`, `ever_delegated`, `dnssec_active`, `from_unreadable`, `to_unreadable`, `quiet_seconds`, `cancel_quiet_seconds`, structured `detail_code` and `detail_*` parameters, `start_change_id`, `end_change_id`, `started_at`, `delegated_at`, `last_source_seen_at`, `delegation_observed_at`, `delegation_confirmed_at`, `blind_ended_at`, `source_returned_at`, `checked_at`, and `updated_at`.
   - Updated on `Publisher.Apply` / `Committed` (store-only row upsert, waking the background watcher without running network probes on the apply path) and by read-only delegation/authoritative probes run in the background by `WatchMoves` (every 30 s while at least one move is active; timer stopped completely when zero moves are active) or on an admin's **Check again** (`GetTrafficPath` with `check_dns_move: true`, admin-only, server-throttled to 10 s per domain with per-domain singleflight). Normal `GetTrafficPath` polls return the last saved row and wake the watcher when older than 30 s without running live DNS work in the request handler. Probe writes re-check the current route revision and move row inside the transaction so they never overwrite a terminal `finished` or `cancelled` phase.

#### Persisted phases

| Phase | Meaning |
| --- | --- |
| `planned` | Move started; destination records are still syncing or held waiting for a serving server. |
| `dual_published` | Both the current and destination providers hold live `published` records for every serving ingress server and address family; public delegation has not moved to the destination yet (or resolvers disagree). |
| `delegated` | Public delegation (`NS`) agrees on the destination provider's nameservers, while one or more assigned destination authoritative nameservers do not yet answer for every serving server and address family. |
| `verified` | Public delegation agrees on the destination provider AND every assigned destination authoritative nameserver answers (`AA=1`) for every serving server and address family (with at least one serving server). Old records remain live at the current provider until an operator reviews and applies **Finish move**. |
| `finishing` | The route revision has switched to the destination. Source cleanup or destination ownership updates remain. Traffic path offers a fresh Finish plan when the DNS checks pass. |
| `cancelling` | The route revision has cleared the move and still publishes at the source. Destination cleanup remains. Traffic path offers a fresh Cancel plan when the DNS checks pass. |
| `finished` | Reviewed **Finish move** revision applied: `RoutePublish.provider` switched to the destination provider, `RoutePublish.move` cleared, and old records deleted (or released). |
| `releasing` | Traffic path derives this state from a committed manual-DNS route while the move row is still active. Retry Release DNS management. |
| `cancelled` | Reviewed **Cancel move**, **Release DNS management**, or domain removal ended the move. Cancel keeps the source current. Release leaves both providers' records with the operator. |

#### Starting a move: immediate live copy for serving servers

When a Start-move plan applies (`RoutePublish.move` set on an active fleet route):

- Existing records at the current provider are kept untouched.
- If the destination already holds address records that match a serving server's exact type, canonical IP address, and proxied state, the Start plan lists each take-on and requires an admin passkey under ADR 0104. Dockwell keeps each address in place and applies the fleet TTL to DNS-only records. Non-matching records return `dns_move_destination_conflict` with the affected records and an admin passkey **Take over and replace** action in Traffic path.
- Cancel restores the original TTL of a matching record taken on at Start and leaves it live. If the keeper withdrew it, Cancel preserves the original record under Integrations for Put back. Finish lists the records Dockwell will keep managing and requires an admin passkey for that consent. Finish marks those records with Dockwell’s ownership comment in place. Once the route has switched and source cleanup is complete, they become ordinary managed fleet records, eligible for a later cloud entry. Removal still names the original take-on.
- For each remaining ingress server and address family, if the current provider already holds a live `published` receipt for that server and family, Dockwell writes the destination record live immediately (`state = published`). If the current provider's receipt is `withdrawn` (unhealthy or held), Dockwell saves a `held:` (`withdrawn`) receipt at the destination instead so an unhealthy server is never published at the destination.
- Once every serving server's destination record is live and confirmed, the persisted phase advances to `dual_published`.

### 3. Invariants

1. **The name always has an answer.** Starting a move only adds (or takes on) records at the destination and never deletes at the current provider. Health withdrawals keep at least one live record per family at **each** provider independently. Neither Cancel nor Finish deletes any record unless live DNS (both parent referral and 2-of-3 public resolvers) confirms the surviving provider is the one visitors use AND any applicable residual-TTL quiet period has elapsed.
2. **Records stay at the current provider until public delegation, the new provider, and the quiet period all pass.** Finish-with-delete checks these conditions at plan time and re-verifies live delegation, authoritative nameservers, proxied API records (when proxied), and the quiet period when applying the reviewed plan, before the route revision commits or any records are deleted.
3. **Dockwell never deletes a record it did not make or take on.** Matching destination records during Start are adopted with `taken_on_at` set (so Cancel lets go of them instead of deleting pre-existing records). Non-matching destination conflicts during Start require explicit admin takeover consent with passkey (`AccessCloudflareTakeover`), reusing ADR 0104 and ADR 0136. Deletions during Cancel and Finish run through `Publisher.deleteRecord`, which verifies live record values (and ownership comments on Hetzner), leaves externally edited records intact, emits `cloudflare.let_go` on Hetzner, and preserves replaced-record backups.
4. **Connections in use stay connected until cleanup or release.** `Publisher.planProvider` refuses to remove a connection named by a managed receipt or an active move, including during Finish, Cancel, and Release DNS management. The refusal names the domain and points to Traffic path. Rotating a connection's token to a different zone ID stays refused while receipts exist. When a provider is unreachable, a reviewed passkey-gated release can detach the receipts without contacting it.
5. **Released takeovers keep a recovery copy.** Releasing a provider's records detaches its saved backups from the route. Integrations can offer manual recovery when the connection is usable. Route edits and removals can detach older backups at inaccessible scopes with passkey consent. Independent restores can run before DNS deletes. A fleet takeover set is restored after all managed records at the name are gone and before older kept copies at the same name. Only the current takeover set can be restored side by side.
6. **Interrupted cleanup remains reviewable.** Preflight checks precede every reviewed cleanup. Successful record removals consume their receipts, so retries operate on what remains. During Finish or Cancel, domain removal and placement reductions still use both scopes. Other edits wait for cleanup or release. After release commits a manual-DNS route, all route changes wait for its receipt transaction. On restart an applying cleanup can resume with the same reviewed flags and fresh DNS checks where required.

### Reviewed exits

**Release DNS management** is a reviewed passkey action for install admins. It keeps the route and leaves provider records with the operator. The plan lists their addresses and connections, including the original TTL of taken-on records where known. One store transaction detaches the managed receipts and kept copies, remembers the operator-managed addresses that are published (not those the keeper had withdrawn), and ends the move. It makes no writes to the providers. The same reviewed action can retry an interrupted receipt transaction. The operator maintains the released records, and a later server removal or swap lists the addresses that may stay published with the provider where they can remove them. A keeper put-back that races a release or a domain removal deletes the record it wrote again when nothing accounts for it. Removing the domain forgets its released addresses.

For HTTPS routes, release pins DNS-01 to the connected provider and zone that agree with both the parent referral and public resolvers, and checks the pin again before committing the plan. When it can't read public DNS, it pins the provider of the last conclusive delegation reading, the destination once delegation moved there, and the plan says when that reading was. With no conclusive reading, it keeps the current provider. Either way the plan shows the certificate expiry, when known, and the fix. The passkey and that plan line are the consent: the risk is weeks away and recoverable.

After a release, each renewal reads public DNS again. When it confirms a connected provider the route may renew through without another review (the pinned one, one that names the route's project, or one where the release left the route's records), renewal goes through it. Two connections to one zone share its nameservers, as every Hetzner connection does, so public DNS is matched in turn: first among the connections renewal may follow, then the other connections serving the project, then those outside it. The first group with a match answers. Among several matches the pinned one wins. Without it, when they hold one zone ID (several tokens on one account, or one account under two names), the one holding the released records is taken, else the first by name, as any of them proves the name. A match among the other connections serving the project is reported and offered for **Renew through**, not followed, and a match outside the project is reported as outside, never followed. Matches holding different zones behind shared nameservers, such as two Hetzner accounts each with its own copy of the zone, are ambiguous: renewal keeps the pin, and Traffic path shows renewal down, names each match, and offers **Renew through** each one that serves the project. Traffic path says which provider renews, from the same check, and offers install admins **Renew through \<provider\>**, a reviewed passkey change of the pin, when public DNS points at another connected provider. A pin needs HTTPS on. A DNS connection pinned for renewal cannot be removed until the pin moves, and the refusal names **Renew through**. Traffic path says when the pinned connection no longer serves the route's project, and when public DNS points at a connected provider outside the project, each with the fix: add the project to that connection under Integrations, or **Renew through** a provider that can prove the name.

Publishing a released domain through a provider again takes back, by a reviewed passkey step, the released records there that its servers still want, and forgets them as released. Dockwell's own records come back as its own; one the operator edited is taken on (ADR 0104).

| State or failure | Traffic path and `PlanDnsProviderMove` | Route edit | Remove domain | Drop a server or Remove server |
| --- | --- | --- | --- | --- |
| Planned, including held or missing destination records | Cancel when source delegation passes. Release DNS management. | Keep both scopes. | Remove the route and its owned records at both scopes. | Update both scopes and keep one live value per family. |
| Dual published, on the source | Cancel when source delegation passes. Release DNS management. The signing action and nameservers follow the DS checks above. | Keep both scopes. | Both scopes. | Both scopes, keep one. |
| Dual published with split, unreadable, or returning delegation | Check again or restore source delegation to enable Cancel. Release DNS management. | Keep both scopes. | Both scopes. | Both scopes, keep one. |
| Delegated, destination answers incomplete | Check again after destination records answer. Release DNS management. | Keep both scopes. | Both scopes. | Both scopes, keep one. |
| Verified, including the Finish cache wait | Finish when its checks pass. Finish and release old records if the source API is unreachable and the destination verifies. Release DNS management. | Keep both scopes. | Both scopes. | Both scopes, keep one. |
| Finishing, retain failed or an import was edited externally | Retry Finish when destination checks pass. An edited matching address stays with its operator. Restore a missing serving address or Release DNS management. | Wait for cleanup or release. | Both scopes. | Both scopes, keep one. |
| Finishing, any old delete, backup restore, or one-sided release interrupted | Retry Finish for remaining receipts and copies. If delegation no longer verifies, Release DNS management. | Wait for cleanup or release. | Both scopes. | Both scopes, keep one. |
| Cancelling, delete, import TTL restore, backup restore, or one-sided release interrupted | Retry Cancel if public DNS agrees on the source and caches have expired. If public DNS points elsewhere, restore source nameservers or Release DNS management. | Wait for cleanup or release. | Both scopes. | Both scopes, keep one. |
| Provider connection or zone changed outside Dockwell | A checked one-sided release can bypass the retiring provider. Release DNS management leaves both providers untouched. If certificate renewal cannot be verified, the plan says where it renews and when HTTPS stops. | Active move keeps its scopes. Cleanup edits wait for cleanup or release. | Review both scopes. Detached copies stay in Integrations for recovery when available. | Review both scopes. Release DNS management if a connection prevents the edit. |
| Live values or ownership changed externally | Destructive cleanup checks ownership and leaves edited records in place. If safe cleanup is blocked, Release DNS management. | Follow the current phase. | Review both scopes; edited records stay. | Review both scopes, keep one. |
| Backup restore can run only in part | Retry Finish or Cancel with the saved restoration set. Exact restored peers can also coexist with a copy put back from Integrations after release. | Follow the current phase. | Both scopes, restore the reviewed set. | Both scopes, keep one. |
| Releasing, receipt transaction interrupted | Retry Release DNS management with a passkey. | Wait for release. | Wait for release so the operator's records stay. | Wait for release. |
| Finished or cancelled by cleanup | The move is complete. Start another move through a new review if needed. | Manage records at the current provider. | Remove the route and clean up its managed records. | Update the current provider's records. |
| Released | The move is complete. Traffic path says which provider renews HTTPS, with **Renew through** when public DNS points elsewhere. Publish through a provider again to take its records back by review. | Edit the manual-DNS route. | The operator's records stay. | The operator maintains addresses. |

Finish, Cancel, and other move plans that delete or release records use reviewed provider steps with passkey approval. Each passkey says what its step does, in its own host-access kind, never as taking a record on, and says what undo does:

| Kind | What the step does | Undo |
| --- | --- | --- |
| `DNS_HAND_OVER` | Dockwell stops managing records, which stay with the operator | Doesn't take them back; publishing again does, after a review |
| `DNS_MOVE_DELETE` | Finish deletes Dockwell's record at the provider the move retires | Refused; another move can go back |
| `DNS_CANCEL_DELETE` | Cancel deletes Dockwell's record at the destination | Starts the move again and writes it back |
| `DNS_DROP_DELETE` | A server leaves the route mid-move, and its record comes off | Writes it again, as adding the server back does |
| `DNS_REMOVAL_DELETE` | The domain is removed mid-move, and its records come off | Publishes the domain again |
| `DNS_KEPT_COPY` | A record Dockwell replaced isn't put back; it stays under Integrations | Put it back writes it there |
| `DNSSEC_OFF` | Turns off DNSSEC for the whole zone | Doesn't turn it back on |
| `CERTIFICATE_PROOF` | Another provider renews the certificate | Goes back only while public DNS points at the old one |
| `DNS_TAKE_BACK` | Dockwell takes back a record it released, as the domain publishes through the provider again | Manages it again, and may delete it later |
| `DNS_UNPROXY` | A domain published through Cloudflare's proxy moves to a DNS-only record, which shows visitors the server's address (section 8, part b) | Cancels the move, and the proxy stays in front |

Each undo claim is tested by applying and undoing. Taking a record on stays `CLOUDFLARE_TAKEOVER`, which names the provider the record is at. A placement reduction during cleanup is planned against both move scopes while the saved route keeps whichever provider that cleanup selected. A last-live-record refusal points back to Release DNS management. Domain removal is an explicit decision to stop serving the name and does not require delegation checks.

The release state matrix and interrupted transactions run through `TestDNSMoveReleaseEscapeAcrossAuditStates`. The release and placement cases run through `TestLiveFleetDnsMoveReleasesManagementDuringDelegationOutage`. The phase/action matrix is exercised in Traffic path tests. The cleanup regressions cover interrupted deletes and TTL restores, restart during cleanup, an edited import, original TTLs and partial restoration.

### 4. Fleet ingress keeper, drift and certificates during a move

- **Record keeper (`internal/control/fleetingress/records.go`):** Groups a fleet route's receipts by `(provider, zoneID, name, type)` rather than `(name, type)` alone:
  - A failing server (3 failed looks) is withdrawn from **both** providers independently, with the keep-one guard (and Hetzner's `DeleteKeepingOne`) enforced per provider so neither provider can lose its last live record because a sibling exists at the other provider.
  - A recovering server (2 passing looks past hold-down) is restored at **both** providers; hold-down is recorded once per `(server, domain, family)` per tick rather than doubled across two providers.
  - A server whose public address changes is readdressed at **both** providers.
  - Each provider and zone has its own queue and 15 s deadline across all routes in the keeper tick. Retry backoff and trouble attribution (`Trouble.Provider`) are keyed per `(route, provider, zone)` scope, so a timeout at one provider does not make withdrawals at the other wait for that timeout. Domains the queue did not reach are eligible again at the next tick without a refusal or backoff.
- **Drift (`internal/control/publish/drift.go`):** Already groups receipts by `(kind, provider, zoneID)` with isolated per-provider quota scopes, so drift monitors both providers' records during a move. If a destination record goes `gone`, `changed`, or `unreadable`, the move drops out of `verified` and refuses Finish until reconciled.
- **Route edits during a move:** Adding or removing an ingress server (including awaited servers returning via `domains.Returns`) while `RoutePublish.move` is active updates records at both providers together.
- **ACME DNS-01 certificates:** Before Finish commits, `RoutePublish.provider` stays on the source provider; part (d1) below hands single-domain DNS-01 renewals to the destination during the quiet period once public delegation agrees on it, while wildcard migration remains in part (d2). Once Finish applies, `RoutePublish.provider` is the new provider.
- **The fleet certificate invariant:** While a fleet route is published with HTTPS, its fleet certificate stays wanted and has a provider that can prove it, whoever owns the individual records. One function, `certificate.RouteProof`, says which provider proves a route's name. The certificate manager asks it of the store. Every plan that changes a fleet route's DNS publishing or its HTTPS asks it of the store as the plan leaves it, step or no step, and is refused when it would leave no provider. Every-project reach still proves only names the route holds at that provider (#911), and the route's hold counts its committed and withdrawn receipts and the addresses it handed to the operator by a reviewed release or let-go. So Finish letting every edited import go, a domain edit after it, a release, and publishing again all keep the certificate. A certificate already issued stays wanted, and goes on to its servers, even when no provider proves the name now. Dockwell then never orders through a provider that can't prove it, and the certificate list says why it can't renew and names the fix that applies. An edit of a DNS connection, undo included, that changes its projects, every-project reach or zones asks the same question for each fleet route the connection publishes or renews through, before and after, and is refused when a route would lose its proof. The ownership changes are tested as a matrix: connection change, Start, Cancel, Finish, release, publishing again and a domain edit, with every-project, project-named and mixed providers.

### 5. Cancel and Finish: reviewed actions in every phase

Both **Cancel move** and **Finish move** are planned via `DomainService.PlanDnsProviderMove` and applied as reviewed revisions. Both plan time and apply time run the exact same live delegation checks, falling back to persisted `dns_provider_moves` metadata when a provider API is unreadable:

| Phase | Cancel move | Finish move |
| --- | --- | --- |
| `planned` | Requires fresh agreement on the **source** provider (parent and 2 of 3 recursive resolvers) and an elapsed reverse quiet period after any observation gap or non-source reading. When the destination is unreadable and these checks pass, offers passkey-gated **Cancel and release new records**. | Refused: destination does not hold live records for every serving server yet. |
| `dual_published` | Same strict source-delegation rule as `planned` (re-checked live at plan and apply time). Clears `RoutePublish.move` and removes Dockwell's destination records (or lets go of taken-on/released records). Current provider stays live. | Refused: public delegation (parent + recursive) does not agree on the destination provider yet. |
| `delegated` | Refused: public delegation already points at the destination provider, so removing its records would leave the domain with no answer. Point the zone's nameservers back to the original provider and wait out the quiet period to cancel, or wait for authoritative answers and finish. | Refused: one or more destination authoritative nameservers do not yet answer for every serving server and address family. |
| `verified` | Refused for the same safety invariant: public delegation already points at the destination provider. | Allowed after the source quiet period (re-checked live at plan and apply time), or immediately for passkey-gated **Finish and release old records**, which leaves source DNS records in place. Switches `RoutePublish.provider` and `way` to the destination, clears `RoutePublish.move`, removes or releases old records, and marks the move `finished`. |

Undoing a Start-move revision runs the same delegation safety check as Cancel (refusing if delegation already points at the destination). Undoing a Finish-move revision is refused as a direct cross-provider overwrite; moving back uses a fresh delegation-following move in the reverse direction.

### 6. The panel

Following `design/system/README.md` interaction principles and content rules:

- **Traffic path (Step 1, DNS):**
  - When no move is active and another connected DNS provider for the project covers the domain's zone (and no cloud entry or tunnel is active), offers a button (`Move to <provider>` when one target exists, or `Move DNS provider` opening a compact picker sheet when several exist) that opens the reviewed Start plan.
  - When a move is active, displays:
    1. A short `StatusBadge` for the move's phase beside the actions available in that state. When the destination is ready and DNSSEC is clear, the panel shows which nameservers to set at the registrar and offers **Copy nameservers**. Unreadable provider states link to DNS connections in Integrations for admins. Traffic path and change refusals use structured detail codes localized in English and zh-CN.
    2. Each provider's rows separately: **Current** (`<from provider>, zone <zone>`) and **New** (`<to provider>, zone <zone>`), each listing its own `A` / `AAAA` rows and server/withdrawn state.
- **Domains list (`FleetServingRow`):** Shows a compact entry summary (`Moving to <to>` or `Ready to switch to <to>`, disambiguated with connection name on same-kind moves) beside the Traffic path trigger.
- **Unchanged refusals (`dns_provider_move_unsupported`):** Direct unstaged overwrites on direct A/AAAA routes (offering **Open Traffic path**), tunnel-published routes (`tunnel_way`, saying to switch to Cloudflare's proxy or the server's own HTTPS first without a dead-end Traffic path link), active cloud entries (`cloud_entry`), identical-nameserver scopes (`same_nameservers`), and same-connection zone changes (`same_connection_different_zone`) carry structured metadata and localized English and zh-CN copy.
- All panel calls go strictly through the public Connect API and generated `@dockwell/api` client, with full English and zh-CN translations and desktop + phone parity (44 px touch targets on 390 px screens).

### 7. Slices

1. **Slice 1 (this change):**
   - `dnsproviders.DelegationReader` interface, `PublicDelegationReader` (3 independent public resolvers + parent referral + DS + source apex NS/SOA TTL + direct authoritative lookup), Cloudflare DNSSEC status reader, `Zone.Nameservers` on Cloudflare and Hetzner, in-memory test fake, and `DOCKWELL_TEST_DELEGATION` steerable stand-in under `DOCKWELL_TEST=1`.
   - Automatic provider picking by public delegation in `CheckDomain`, `ListDnsProviders(domain)`, and `PlanFleetDomain`, falling back to asking when delegation can't tell.
   - Full move state machine (`dns_provider_moves`, migration `0078`, `RoutePublish.move`, `release_previous`, `release_move`), `DomainService.PlanDnsProviderMove` (`START`, `CANCEL`, `FINISH`), matching-record take-on and conflict takeover on Start, residual-TTL quiet-period enforcement on Finish and reverse-delegation Cancel, DNSSEC gating, apply-time safety re-checks, per-provider-scope backoff isolation in `fleetingress.Records`, connection removal guard, and structured `dns_provider_move_unsupported` / `dns_move_destination_conflict` refusals.
   - Traffic path separate provider rows, short move state with quiet-wait end time, structured localized detail copy, actions (start, takeover, admin check again, copy nameservers, cancel/release, finish/release), Domains list move summary, English and zh-CN catalogs.
   - End-to-end flow `web/e2e/dns-move-flow.ts` on desktop and phone.
2. **Slice 2 (`#1182`):** five parts, each its own pull request, in the order of section 8.

### 8. Slice 2 plan (amendment, 2026-12-13)

Slice 2 lands as these parts, in this order:

| Part | What it does |
| --- | --- |
| (a) Alerts | Built-in rules watch every active move: a move that stalls, and a provider that stops answering, fully or in part, while visitors may still ask it. Each alert's buttons resume or cancel the move. Also a test of a fleet route going from two servers to one with a third server in the fleet. |
| (b) Single-server routes | Moves a domain one server serves, by the same phases: direct `A`/`AAAA` records, and a Cloudflare proxied record moving to DNS-only at the destination. |
| (d1) DNS-01 handoff | Hands a single domain's DNS-01 renewal to the destination during the quiet period, once delegation agrees on it, so a renewal that falls due before Finish still proves. It lands before (c) if it holds on its own. |
| (c) Zone batches | Moves every Dockwell domain in a zone under one registrar switch, with one review and one passkey for Start, Cancel and Finish. Each domain keeps its own row and checks; the batch finishes when every one verifies. |
| (d2) Wildcard certificates | Moves shared wildcard `certificate` resources with their zone's batch, with or after (c). |
| (e) Hetzner Cloud entries | Moves a domain whose load balancer or floating IP Dockwell keeps at Hetzner, instead of asking for the entry's removal first. |

The order follows what each part needs:

- Alerts come first. Every later part keeps moves running longer and across more domains, so someone hears when one stops.
- Single-server routes come before batches, because a batch carries every domain in its zone, single-server ones included.
- The DNS-01 handoff for a single domain doesn't depend on batches, and slice 1 moves already risk a renewal falling due in the quiet period, so it lands before them when it's sound on its own.
- Wildcard certificates come with or after batches, because a wildcard covers a zone and moves with it.
- Cloud entries come last. They touch only fleet domains behind a Hetzner entry and depend on nothing above.

Decisions for later parts:

1. **(b)** A proxied record moving to DNS-only exposes the origin servers' addresses and drops Cloudflare's proxy. The plan gives it its own review line and its own passkey kind, not an ordinary step.
2. **(c)** A zone batch whose domains belong to several projects needs an install admin, or someone with access to every project in it.
3. **(d)** It is split as the table says: the single-domain handoff (d1) before (c) if it's sound on its own, and wildcards (d2) with or after (c).

Numbers: `AlertRule.Condition` 660 to 662, `HostAccessKind` 669 (part b's) then 740 to 749 (free on main and open branches), and `TrafficPath` 662. Messages this record owns go on from where part (a) left them: `TrafficDnsMove` from 33, `DnsMoveDetailCode` from 40, `DnsProviderMoveAction` from 7 and `RoutePublish` from 14. Part (a) takes migration `0080`; each later part takes the next free number when it lands.

#### Part (a): move alerts

Each background probe saves what an active move waits on, and since when, in `waiting_on` and `waiting_since`. Only a person or a failure counts. A cache wait, such as the quiet period or a DS wait, counts as nothing.

| `waiting_on` | When | What resumes it |
| --- | --- | --- |
| `nameservers` | Every destination record is live and the registrar still delegates to the source | Copy nameservers, set at the registrar |
| `dnssec` | Signing or a DS record must go before the switch | Turn off DNSSEC |
| `delegation` | Public DNS mixes the providers, points at neither, disagrees with the parent referral, or names no zone | Copy nameservers, set at the registrar |
| `cant_read` | This server couldn't read public DNS or DNSSEC for 10 minutes | Move resumes once this server can read public DNS again |
| `propagation` | Resolvers still serve the old delegation after a switch | Time: it counts toward a stall only once the quiet period has run out |
| `return` | Resolvers still serve the destination's delegation after a switch back | Time: it counts toward a stall only once the cancel quiet period has run out |
| `destination` | The destination doesn't hold a live record for a serving server, or can't be read | Open DNS connections, or Cancel move |
| `serving` | No server serves the domain | A server serving it again |
| `finish` | Finish can be planned | Finish move |
| `finish_cleanup`, `cancel_cleanup` | Finish or Cancel committed and its cleanup didn't complete | Finish move or Cancel move again |
| `release` | Release DNS management committed the route, and the transaction that detaches its records didn't run | Release DNS management again |

Cleanup phases (`finish_cleanup`, `cancel_cleanup`, `release`) always take priority over an unreadable delegation check. Outside cleanup, a check that can't tell keeps the wait it interrupts, its start and its open alert for the first 10 minutes of the stretch, timed from `cant_tell_since` (set on the first unreadable check after a conclusive one and cleared on a conclusive one): no public resolver answered, the parent referral or DS can't be read, or the destination's API can't be read. After 10 uninterrupted minutes, the unreadable reading's own wait (`destination` when the destination can't be read, `cant_read` for the rest) takes over counted from `cant_tell_since`, whatever the earlier wait was. A start saved while the clock ran ahead counts from now.

**A DNS move stalls** (`CONDITION_DNS_MOVE_STALLED`, rule `dns-move-stalled`, warning) fires when a move has waited on the same thing for its duration, 24 hours by default, also for a rule made with none. It fires once per domain, from `waiting_since`, so a restart doesn't restart the count. A move whose last check is more than 10 minutes old says nothing either way: an open alert stays as it is, and none opens on a wait the move may have left while the control plane was stopped. A destination nameserver that doesn't answer is the next rules', not a stall; any other reason the delegated phase holds is a `destination` wait.

The probe also asks the authoritative nameservers of each provider that public DNS may send visitors to:

- **The source:** until delegation agrees on the destination and its quiet period has ended.
- **The destination:** once public DNS named one of its nameservers (`destination_seen`; a stretch without readings doesn't count), until the cancel quiet period ends after a return.
- **The nameservers the registrar names:** when public DNS agrees on neither provider's, including when recursive resolvers answer `SERVFAIL` or `NXDOMAIN` while the parent referral agrees on neither provider's nameservers.

It asks for every serving server's address and family, the way slice 1 verifies the destination: `AA=1`, `NOERROR` and the address, or for a proxied way any address. Each lookup gets the overall timeout, a side's lookups run at once, and each nameserver hostname is resolved once per check across the public resolvers in parallel. Each side's first failure is saved in `gaps`, marked full when no nameserver of the side answered with any of the addresses. When no public resolver answers the control server, a nameserver's own host can't be resolved, or an inconclusive check follows an `other` delegation reading, the gaps stay as they were.

- **A provider stops answering during a DNS move** (`CONDITION_DNS_MOVE_COVERAGE`, rule `dns-move-coverage`, critical) fires per domain and side when a full gap has held for its duration, 5 minutes by default. That covers the nameservers the registrar names when they are neither provider's, whose alert offers the new provider's nameservers to copy.
- **A provider answers in part during a DNS move** (`CONDITION_DNS_MOVE_PARTIAL`, rule `dns-move-partial`, warning) fires for a gap that isn't full, such as one nameserver of several, or one server's address, after 30 minutes by default. A full gap reads `unknown` for the partial rule so alternating full and partial gaps keep its clock without opening a warning on a steady full outage.

The alerts link to Traffic path. Their buttons come from the move's live state, as Traffic path shows it:

- **To resume:** Copy nameservers, Finish move, Turn off DNSSEC, Release DNS management, Check again, or Open DNS connections when a provider can't be read.
- **To cancel:** Cancel move, when it's safe.
- **Always:** Open Traffic path.

Their words give the fact, what it means and the button that acts, and never ask a person to check again: the watcher checks every 30 seconds. Traffic path lists each gap under its provider. The words are English and zh-CN, as for every alert.

A fleet route going from two servers to one mid-move, with a third server in the fleet, is tested dropping either server:

- the provider steps land on the plans of the server the route leaves and the one it keeps, never the third;
- one passkey approves them;
- each provider gets one removal, and the second step finds nothing left to remove.

#### Part (b): single-server routes

A domain served from one server and published with direct `A` or `AAAA` records, DNS-only or through Cloudflare's proxy, moves through the same phases, checks and reviewed actions as a fleet domain. Its route at `/` carries the move. The move check, Traffic path and the alerts read it as they read a fleet route. A direct provider change of such a domain is refused with a pointer to Traffic path, as for a fleet domain; it no longer asks to serve it from every server first.

- **Traffic path** opens for a single-server domain while Dockwell publishes it with direct records or while an active move row (including an interrupted release) remains on it, from its row's menu or its Domains row summary (`ListTrafficPaths` includes single-server domains with active moves). It says `Served from <server>` (`one_server`), hides fleet balancing, private-network and fleet-address details, and offers no Hetzner entry.
- **Destination take-on and conflicts.** Single-server Start uses the same matching-record take-on, structured `dns_move_destination_conflict` takeover, Cancel TTL restore and Finish retention rules as fleet moves, keeping the imported record's existing TTL for a single-server route.
- **Leaving Cloudflare's proxy.** A proxied record moving to DNS-only exposes the server's address at the destination immediately and drops the proxy (decision 1). `internal/revision` emits the `dns_move_unproxy` review line for every entry point that plans a `DNS_UNPROXY` passkey (Start, direct route edits, undo of Cancel, or server swaps). While a fleet move leaves the proxy, `Returns` holds returning awaited servers instead of silently admitting them without passkey approval, while the fleet consent notes that address changes on already-serving servers follow them during the move. Leaving the proxy is refused when the origin serves plain HTTP, when no serving server has a public IPv4 address (IPv6-only origins), or when a `custom_cert` does not verify against system roots (with Traffic path offering **Use automatic certificate** to clear it as a reviewed step).
- **Finish and Cancel after a proxied side** both wait the proxied record's 300 s TTL past their quiet periods, fleet or not (and coverage alerts keep checking that side through the extra 300 s). A resolver that asked a proxied provider just before its delegation expired keeps the proxy's addresses that long, and they stop answering for the domain once Finish or Cancel deletes its record there.
- **Release DNS management** ends a single-server move too, leaving its records at both providers and keeping release bookkeeping (`dns_released_records`, `DNS_TAKE_BACK` on reconnect, and address-departure steps on server move). Its certificate renews on its server, so no DNS provider is pinned. A domain whose effective certificate proof is DNS (explicit `proof: dns` or automatic `autoProof` resolved to `dns`) keeps its provider instead: releasing would leave nothing to renew it, and the refusal says to finish, cancel, or set its proof to HTTP first.

#### Part (d1): single-domain DNS-01 renewal handoff

During an active DNS provider move (`RoutePublish.move != nil`), Finish cannot delete old records until the residual-TTL quiet period ends (up to 48 hours on `.com`). If a single-domain DNS-01 certificate falls due for renewal in that window, writing `_acme-challenge.<domain>` to the retiring source provider fails because the CA already queries the destination. Part (d1) hands that renewal to the move's destination provider without waiting for Finish and without mutating the route revision.

- **Scope.** Applies to every single domain with an active move whose HTTPS certificate the control plane proves by DNS-01 for that domain alone: a fleet domain with HTTPS on, or a single-server domain with HTTPS on whose effective proof is DNS-01 (`proof: dns` or automatic `autoProof` resolved to `dns`). Domains served by a shared or wildcard `certificate` resource stay out of scope (part (d2)). Domains with HTTPS off or HTTP-01/TLS-ALPN-01 proof are unaffected.
- **When handoff happens and when it hands back.** One symmetric rule governs both directions. At each due renewal, `FollowCertificateProof` runs a fresh live delegation read (`Delegation`, never cached) and classifies it against the move's source and destination nameservers (`classifyDelegation`, falling back to persisted `from_nameservers` / `expected_nameservers` if a retiring provider's API is unreachable):
  - **Switch only on agreement:** renewal hands over to the destination only when the reading is `destination` (both the parent referral and at least 2 of 3 independent public recursive resolvers, `1.1.1.1`, `8.8.8.8`, `9.9.9.9`, agree on the destination's assigned nameservers with zero source nameservers). It hands back to the source only when the reading is `source` (parent and resolvers agree on the source nameservers with zero destination nameservers). There is no extra soak past that agreement in either direction: once both parent and resolvers agree, ACME CAs validate against that side, waiting out the 48-hour record-deletion quiet period would force due renewals to fail, and temporary `_acme-challenge` TXT records are non-destructive and cleaned up right after the order.
  - **Hold the last confirmed side while unsettled or unreadable:** while parent and resolvers disagree (`split` going forward, `returning` going back, `mixed`, `parent_mismatch`, `other`), or when public DNS cannot be read (`unavailable`), renewal stays on the last side that parent and resolvers agreed on (`confirmed_state` / `delegation_confirmed_at`, the same rule slice 1's Q3 uses for Release). Before public DNS has confirmed the destination, that side is the source; once public DNS has confirmed the destination, a brief `returning` window, resolver disagreement, or transient public DNS outage does not bounce renewals back to a retiring source that CAs no longer read. Renewals attempted during a brief `split` or `returning` disagreement may fail until parent and resolvers converge, bounded by failure backoff, and then recover once both agree.
  - **Active phases:** applies while `RoutePublish.move != nil` and the move is not `cancelling`, `cancelled`, or `releasing`. Once Finish commits (`finishing` / `finished`), `RoutePublish.provider` is already the destination, so `certificate.RouteProof` uses the destination directly.
- **Which connection proves, pins and ambiguous matches.**
  - Only the move's reviewed destination connection and pinned zone ID (`move.ToProvider`, `move.ToZoneID`) may prove the domain during handoff, evaluated through `revision.CertificateHeld` and `certificate.RouteProof` (sharing the exact project-reach, every-project held-record including released records `#911`, and zone-ID pin `C12` rules with planning). Editing a DNS connection to strip the route's project or zone while it is the active move's destination is refused (`checkProviderCertificates`), stating that the certificate stops renewing and offering Cancel only when delegation still allows Cancel.
  - **Interaction with a pin:** active moves only exist on actively published routes (`OWN_HTTPS` or `PROXY`), whereas a manual `certificate_dns_provider` pin only exists on a released manual-DNS fleet route (`WAY_FRONT`). Handoff writes no pin and needs no extra review. **Renew through** (`MOVE_CERTIFICATE_PROOF`) stays refused during an active move. If an admin runs **Release DNS management** mid-move, Release pins whichever side public DNS confirms (the destination once delegated) and hands over to slice 1's released-route followable set and pin rules.
  - **Interaction with ambiguous matches:** because Start already reviewed the exact destination connection and zone ID, another connection sharing the same nameservers (such as a second Hetzner account holding a separate zone for the same domain) does not make an active move ambiguous. Handoff proves through the move's destination connection alone and never stalls on `delegated_ambiguous` or writes to another connection.
- **Cancel.** Applying **Cancel move** clears `RoutePublish.move` and moves the row to `cancelling` or `cancelled`. Renewal immediately stops following the move and proves through the source provider (`RoutePublish.provider`). Any certificate already renewed through the destination during the quiet period stays valid and delivered to its servers; the next renewal proves through the source.
- **In-flight renewals and propagation.** An ACME order already in flight when delegation switches finishes against the single provider it started with; Dockwell never switches providers or dual-writes TXT records mid-order. Its `solver.written` list and crash journal always delete the TXT record from the exact provider where it was written. For names whose renewal was handed to a move's destination, propagation wait (`Nameservers.WaitAt`) queries the destination zone's assigned authoritative nameservers directly rather than the control server's local `/etc/resolv.conf`, which may still cache the retiring provider's nameservers during the quiet period; every other DNS-01 order continues to use `Nameservers.Wait` unchanged. When `WatchMoves` observes a move's confirmed renewal side flip (or Finish/Cancel commits), it calls a non-blocking `RetryDomain` hook on `certificates.Manager`: if the domain's certificate holder is in failure backoff or dropped the moving domain, the manager checks that the newly resolved provider has not failed since the holder's last success, that fewer than 5 tries occurred in the last hour, and that the holder's 1-hour backstop cooldown passed; if so, it clears only the current wait (`Next`, plus `LastOrder` if dropped) while keeping `Failures` intact. This lets a genuine mid-flight switch recover immediately without breaking backoff's 5-tries-per-hour promise or burning the registered domain's weekly cap under flapping delegation; healthy certificates are untouched.
- **Traffic path.** `TrafficDnsMove.certificate_renewal` (field `33`, message `TrafficDnsMoveRenewal`) reports which connection proves DNS-01 renewals right now (`provider`, `provider_kind`, `handed_off`) and a structured `reason` (`REASON_ON_SOURCE`, `REASON_DELEGATED_TO_DESTINATION`, `REASON_RETURNED_TO_SOURCE`, `REASON_DELEGATION_UNSETTLED`, `REASON_DELEGATION_UNAVAILABLE`, `REASON_SWITCHED`, `REASON_CANCELLING`, `REASON_DESTINATION_UNAVAILABLE`). `GetTrafficPath` derives it from the saved move row and store without live DNS work (`ListTrafficPaths` omits it, matching slice 1's `TrafficPath.certificate_renewal`); an admin's **Check again** refreshes it with the move check. Traffic path shows a concise localized line (`Renews through <provider>` with the short reason, in English and zh-CN; or a down badge `Can't renew through <provider>` with fact, consequence, and **Open DNS connections** for admins or an admin note for viewers when delegation points at an unreachable or unauthorized destination) and omits it when HTTPS is off, the domain uses HTTP-01, the move is `releasing`, or a shared/wildcard certificate covers it.

#### Part (c): zone batches

A DNS zone has one registrar nameserver set. When Dockwell manages several domains in the same zone (fleet domains, single-server domains, or a mix of both), moving them one by one would either leave unmoved domains without records at the destination after the registrar switch or force repeated reviews and passkeys. Part (c) moves every Dockwell-managed domain in a zone together under one registrar switch, with one review and one passkey for Start, Cancel and Finish.

- **Storage (migration `0081_dns_move_batches.sql`).** A new `dns_move_batches` table stores each batch's identity and zone metadata (`id`, `zone`, `from_provider`, `from_provider_kind`, `from_zone_id`, `to_provider`, `to_provider_kind`, `to_zone_id`, `to_zone`, `phase`, `start_change_id`, `end_change_id`, `started_at`, `updated_at`), and `dns_provider_moves.batch_id` (indexed, empty for standalone moves) links each member row to its batch. Each member route also records `batch_id` inside its reviewed desired state (`RouteDnsMove.batch_id = 4`), so crash recovery, undo, and plan/apply guards all derive batch membership from committed revisions without out-of-band state. Every domain in the batch keeps its own `dns_provider_moves` row, authoritative verification, quiet timers, coverage gaps, and single-domain DNS-01 certificate renewal handoff (part d1). Live batch status (`phase`, `can_finish`, `can_cancel`, `finish_ready_at`, `cancel_ready_at`, `expected_nameservers`) is computed from the active member rows so the batch view can never drift from its members.
- **Included domains and exclusions.** Batch Start selects every route in `from_zone` published with direct `A` or `AAAA` records on `from_provider` (`OWN_HTTPS` or `PROXY`, fleet and single-server alike). Each member chooses its destination `way` using the single-domain rule (preserving `PROXY` between Cloudflare accounts when `way` is unspecified, or switching to `OWN_HTTPS` with `AccessDNSUnproxy` and `dns_move_unproxy` when leaving Cloudflare's proxy). If another domain in `from_zone` publishes through a Cloudflare tunnel (`ROUTE_WAY_SERVER_TUNNEL`) or an active Hetzner Cloud entry (part `e`), batch Start refuses and names it because switching the zone's nameservers would take a tunnel offline and cloud entries move in part `e`. Manual DNS (`ROUTE_WAY_FRONT`) domains stay untouched; shared wildcard `certificate` resources stay out of scope until part `d2`.
- **Joining and leaving mid-batch.**
  - **Already moving alone:** if a domain in the zone already has an active standalone move (`batch_id == ""`) to the same `to_provider`, batch Start adopts it by setting `RouteDnsMove.batch_id` in the same Start revision while preserving its existing `dns_provider_moves` timestamps, delegation progress, and records. If it is moving to a different destination provider or still has pending cleanup (`finishing`, `cancelling`, `releasing`), batch Start refuses and names it.
  - **Added after Start:** once delegation switches to `to_provider`, new domains pick `to_provider` automatically via slice 1's delegation lookup and need no move. If a domain is published on `from_provider` while a batch is still active in that zone, the batch reports it under `unjoined_domains` and offers **Add to move** (`DNS_PROVIDER_MOVE_ACTION_JOIN_BATCH`) to join in one reviewed revision. Starting a single-domain move to the batch's destination in that zone joins the active batch automatically; starting one to a different destination in the same zone is refused.
  - **Route deleted or released:** deleting a member route cancels its move row and cleans up its records at both providers as usual, removing it from active batch membership so it no longer blocks Finish. An install admin releasing DNS management on a member similarly removes it from active batch membership. When zero active member rows remain, `dns_move_batches.phase` transitions to its terminal state (`finished`, `cancelled`, or `released`).
- **Finish when one member cannot verify (all-or-nothing: wait).** Batch Finish waits until every active member is `verified` and past its quiet period (`finish_ready_at` is the latest member's `finish_ready_at`, including the extra 300 s TTL wait when any member leaves Cloudflare's proxy). Partial Finish is rejected because deleting old records for verified members while another member in the same zone fails verification would break rollback if the operator has to switch the registrar back to the source provider. `Publisher.Plan` (`checkScopeRule`) enforces batch completeness and per-member verification at both plan and apply time, so finishing a single member of an active multi-member batch is refused. When one member blocks Finish, Traffic path and the refusal name that member and its structured reason (`DNS_MOVE_DETAIL_CODE_BATCH_MEMBER_NOT_READY` or the member's own `DnsMoveDetailCode`); fixing it, removing its route, or releasing it lets the batch finish. If the source provider is unreadable, **Finish and release old records** finishes all members in one admin-passkey revision.
- **Cancel and DNSSEC for the whole batch.** Batch Cancel cancels every active member in one reviewed revision with one passkey, enforcing D2's source-delegation and cancel-quiet-period gates across every member at both plan and apply time (`cancel_ready_at` is the latest member's `cancel_ready_at`). If the destination is unreadable while delegation agrees on the source, **Cancel and release new records** cancels all members in one admin-passkey revision. **Turn off DNSSEC** acts once on the shared zone.
- **Permissions across projects.** A batch whose domains span several projects requires an install admin, or a caller with Developer (or Admin for protected environments) access to every project in the batch, checked in `DomainService` and per edit in `internal/revision`. Callers who can view only some projects in the zone see only their own domains in `members` and `unjoined_domains`, alongside `hidden_members` and `hidden_unjoined` counts without leaking names from projects they cannot view, and `can_act = false` explains why batch actions are unavailable.
- **Alert aggregation.**
  - **Stall alerts (`CONDITION_DNS_MOVE_STALLED`):** aggregated to **one alert per batch** (`dns-move-stalled:batch:<batch_id>:<waiting_on>`, subject `<zone>`), not one per domain. Cleanup waits take priority over zone-wide waits (`dnssec`, `delegation`, `cant_read`, `propagation`, `return`), which take priority over per-member blockers (`destination`, `serving`), which take priority over `nameservers` (only when every member is ready for the switch) and `finish` (only when every member is ready to finish). Blocking waits use the earliest member's `StallClock`; `nameservers` and `finish` use the latest member's `StallClock`. If all members have stale checks, one unknown batch finding holds any open alert intact.
  - **Coverage alerts (`CONDITION_DNS_MOVE_COVERAGE`, `CONDITION_DNS_MOVE_PARTIAL`):** remain per domain and side so an operator sees exactly which domain stopped answering.
- **Traffic path, Domains page and forced checks.**
  - Before Start, `GetTrafficPathResponse.zone_batch_preview` reports sibling movable domains in the same provider and zone (or an active batch to join) so Traffic path offers **Move zone `<zone>` to `<provider>`** by default (or **Add to `<zone>` move**).
  - During an active batch, `ListTrafficPathsResponse.move_batches` lets the Domains page show **one** batch panel per active zone batch above the table, listing its members, the copyable destination nameservers **once** (only once every active member is `dual_published` or beyond with DNSSEC off and a readable destination), and batch actions. Individual member rows stay compact.
  - Opening Traffic path on any batch member renders the batch header, member list (clicking switches to inspect that member's records), the single nameserver block, and batch actions above the member's own Current/New records and DNS-01 certificate renewal line.
  - An admin's **Check again** (`check_dns_move: true`) on any member of a batch evaluates every active member of that batch in parallel.

### Numbers

- ADR `0138`.
- Migration `0078_dns_provider_moves.sql`.
- Proto additions (no `agent.proto` changes, no breaking changes):
  - `dockwell.resource.v1alpha1.RoutePublish.move = 5` (`RouteDnsMove`), `release_previous = 6`, `release_move = 7`, `finish_dns_move = 8`, `disable_move_dnssec = 9`, `cancel_dns_move = 10`, `release_dns_move = 11`, `certificate_dns_provider = 12`, `certificate_dns_zone_id = 13`
  - `dockwell.v1.DomainService.PlanDnsProviderMove` (`POST /v1/domains/{domain}:moveDns`)
  - `dockwell.v1.ListDnsProvidersRequest.domain = 2`, `ListDnsProvidersResponse.delegated_provider = 2`
  - `dockwell.v1.GetTrafficPathRequest.check_dns_move = 2`
  - `dockwell.v1.TrafficPath.dns_move = 660` (`TrafficDnsMove`)
  - `TrafficDnsMove.can_disable_dnssec = 30`, `dnssec_ready_at = 31`
  - `ProviderAction.PROVIDER_ACTION_DISABLE_DNSSEC = 13`, `PROVIDER_ACTION_RELEASE_DNS = 14`, `PROVIDER_ACTION_DNS_ADDRESS_STAYS = 15`
  - `DnsProviderMoveAction.DNS_PROVIDER_MOVE_ACTION_DISABLE_DNSSEC = 4`, `DNS_PROVIDER_MOVE_ACTION_RELEASE = 5`
  - `DnsMovePhase.DNS_MOVE_PHASE_FINISHING = 7`, `DNS_MOVE_PHASE_CANCELLING = 8`, `DNS_MOVE_PHASE_RELEASING = 9`
  - `DnsMoveDetailCode` values 30 (`FINISHING`), 31 (`DNSSEC_CAN_DISABLE`), 32 (`CANCELLING`), 33 (`DNSSEC_QUIET_WAIT`), 34 (`DNSSEC_DELEGATION_AT_DESTINATION`), 35 (`DELEGATION_AT_SOURCE`), 36 (`DNSSEC_SWITCH_WAIT`), 37 (`RECORD_CHANGED`), 38 (`LAST_RECORD`), 39 (`RELEASING`).
  - `StepProgress.dns_move_problem = 710`
  - `HostAccessKind` 660 to 668: `DNS_HAND_OVER`, `DNS_MOVE_DELETE`, `DNS_KEPT_COPY`, `DNSSEC_OFF`, `CERTIFICATE_PROOF`, `DNS_CANCEL_DELETE`, `DNS_DROP_DELETE`, `DNS_REMOVAL_DELETE`, `DNS_TAKE_BACK`
  - `TrafficCertificateRenewal.provider_unproven = 8`, `delegated_outside = 9`, `delegated_ambiguous = 10`, `matching_providers = 11`
  - `TrafficPath.certificate_renewal = 661` (`TrafficCertificateRenewal`), `DnsProviderMoveAction.DNS_PROVIDER_MOVE_ACTION_MOVE_CERTIFICATE_PROOF = 6`, `ProviderAction.PROVIDER_ACTION_MOVE_CERTIFICATE_PROOF = 16`, `ProviderStep.delegation_confirmed_at = 10`
- Store: `dns_provider_moves.confirmed_state` (the side of the last conclusive delegation reading) and `dns_released_records`, both in migration `0078`.
- Slice 2, part (a): `AlertRule.Condition` `CONDITION_DNS_MOVE_STALLED = 660`, `CONDITION_DNS_MOVE_COVERAGE = 661`, `CONDITION_DNS_MOVE_PARTIAL = 662`; `TrafficDnsMove.gaps = 32` (`TrafficDnsMoveGap`, with `full = 10` and `SIDE_OTHER = 3`); `dns_provider_moves.waiting_on`, `waiting_since`, `gaps`, `destination_seen` and `cant_tell_since` in migration `0080`.
- Slice 2, part (b): `HostAccessKind.HOST_ACCESS_KIND_DNS_UNPROXY = 669` (stored `AccessKind` 42), `TrafficPath.one_server = 662`, `TrafficAwaitedReason.TRAFFIC_AWAITED_REASON_DNS_MOVE = 7`, `DnsMoveDetailCode.DNS_MOVE_DETAIL_CODE_NO_LIVE_IPV4 = 40`.
- Slice 2, part (d1): `TrafficDnsMove.certificate_renewal = 33` (`TrafficDnsMoveRenewal`, with nested `Reason` enum values 1 to 8). No store migration and no `agent.proto` changes.
- Slice 2, part (c): migration `0081_dns_move_batches.sql` (`dns_move_batches` table and `dns_provider_moves.batch_id`); `RouteDnsMove.batch_id = 4`; `DnsProviderMoveAction.DNS_PROVIDER_MOVE_ACTION_JOIN_BATCH = 7`; `PlanDnsProviderMoveRequest.zone_batch = 8`, `batch_id = 9`, `domain_takes_over = 10` (`DomainTakeOver`); `DnsMoveDetailCode.DNS_MOVE_DETAIL_CODE_BATCH_MEMBER_NOT_READY = 41`; `TrafficDnsMove.batch = 34` (`TrafficDnsMoveBatch`, `TrafficDnsMoveBatchMember`); `GetTrafficPathResponse.zone_batch_preview = 2` (`DnsZoneBatchPreview`); `ListTrafficPathsResponse.move_batches = 2`. No `agent.proto` changes and no breaking changes.
- `dnsproviders.DelegationReader.ZoneDNSKEY`, and `/dnskey` on the `DOCKWELL_TEST_DELEGATION` stand-in.
  - New messages and enums: `RouteDnsMove`, `DnsProviderMoveAction`, `PlanDnsProviderMoveRequest`, `PlanDnsProviderMoveResponse`, `DnsMovePhase`, `DnsMoveDetailCode`, `TrafficDnsMove`, `TrafficCertificateRenewal`.

## Alternatives considered

- **Confirming destination records through the destination provider's API alone:** Rejected; the API accepts records for an undelegated zone, so deleting the old provider's records before public delegation switches can take the domain offline.
- **Root/TLD-only iterative walk without public recursive resolver agreement:** Rejected as the sole delegation gate because TLD referrals update minutes after a registrar edit while visitors' recursive resolvers still cache the previous nameservers; querying multiple independent public resolvers observes live public cache convergence and catches split delegation naturally, while direct authoritative queries verify every destination nameserver's answers.
- **Deleting old records automatically in a background goroutine once verified:** Rejected by PRD principle 2 (every destructive change to managed state is a reviewed revision) and because operators may want to wait out residual NS caches before releasing old records.
- **Flipping `RoutePublish.provider` immediately on Start and keeping old records only in a side table:** Rejected because `RoutePublish` would claim the domain is already on the new provider while traffic still relies on the old one, complicating undo, drift, and route edits during the move. Keeping `RoutePublish.provider` on the active source provider and adding `RoutePublish.move` keeps desired state truthful in every phase.

## Consequences

- Fleet and single-server domains (individually or as a zone batch) can move cleanly between Cloudflare and Hetzner DNS (and between separate Cloudflare accounts with distinct nameservers) with zero downtime, verified against public delegation and authoritative nameservers before any old record is removed.
- New routes and fleet domains in overlapping zones pick the delegated provider automatically instead of asking when public delegation identifies one provider.
- Wildcard certificate moves and cloud-entry moves stay explicitly refused with actionable guidance until their part of slice 2 (section 8) lands.
- The agent build links nothing new: all delegation checks and move orchestration live strictly in control-plane packages.
