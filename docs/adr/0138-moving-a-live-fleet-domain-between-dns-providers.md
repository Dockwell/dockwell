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

Dockwell reads public DNS behind a control-plane interface (`dnsproviders.DelegationReader`, never linked into the agent build) with two operations: reading a zone's public delegation (`Delegation`) and querying an authoritative nameserver directly (`AuthoritativeLookup`).

#### Public delegation via independent public resolvers

- **Method:** `PublicDelegationReader` queries three independent public recursive resolvers in parallel (`1.1.1.1:53`, `8.8.8.8:53`, and `9.9.9.9:53`) for `NS <zone>` using wire DNS (`golang.org/x/net/dns/dnsmessage`) over UDP with automatic TCP fallback on truncation (`TC=1`).
- **Timeouts:** `3 s` per resolver query and `5 s` overall deadline.
- **Agreement rule:**
  - At least **2 of the 3** resolvers must reply `NOERROR` with a non-empty `NS` set.
  - Every resolver that replies `NOERROR` with `NS` records must return the **exact same normalized set** of nameserver hostnames (lowercase, trailing dot stripped, sorted, deduplicated).
  - If two or more resolvers answer and disagree, delegation is reported as **split** (cutover in transit).
  - If fewer than two resolvers answer `NOERROR` with `NS` records (for example egress port 53 is blocked, NXDOMAIN, or SERVFAIL), delegation is reported as **unavailable**.
- **Why multiple independent public resolvers instead of the host resolver or a root/TLD walk alone:**
  - A server's host resolver (`/etc/resolv.conf`) may have split-horizon overrides, single-cache staleness, or provider-local shortcuts.
  - Walking iteratively from root/TLD servers reads the parent zone immediately after a registrar edit, while visitors' recursive resolvers still cache the previous delegation for up to the old NS TTL. Querying multiple independent public resolvers directly observes what public recursive resolvers resolve and naturally reports a mid-transition cutover as `split` instead of prematurely approving deletion.
  - A parallel 3-resolver query finishes in one round-trip (~100 ms) rather than 3 to 6 sequential hops, which matters for live form checks (`CheckDomain`) and fleet planning (`PlanFleetDomain`), and avoids maintaining hardcoded root-server IPv4/IPv6 glue hints.
- **Caching:** Interactive route checks (`CheckDomain`, `ListDnsProviders` provider disambiguation, and unpublished `PlanFleetDomain` provider selection) cache conclusive (`agreed`) delegation results for `15 s` and never negative-cache `split` or `unavailable` results. Live move evaluation, move planning (`PlanDnsProviderMove`), and apply-time safety re-checks **never** use cached delegation or authoritative lookup results.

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
- Public delegation is `split` (answering public resolvers disagree).
- `D` matches **zero** connected candidate zones (for example, the registrar delegates the zone to a third-party DNS host not connected to Dockwell, or still holds mixed NS records).
- `D` matches **two or more** connected candidate zones (for example, two Cloudflare connections pointing at the same zone ID, or two Hetzner projects sharing Hetzner's fixed nameservers).

When a new route (Add domain, New website, Catalog install) or an unpublished fleet domain (`PlanFleetDomain`) is covered by two or more eligible connected providers for the same most-specific zone:

- If public delegation matches **exactly one** candidate provider zone, Dockwell picks that provider automatically without asking.
- If delegation can't tell, Dockwell falls back to asking the operator to choose (via `CLOUDFLARE_NAME_AMBIGUOUS_PROVIDER` / `FleetProviderPickerSheet` / `dns_provider`), never guessing alphabetically.

#### Direct authoritative verification of the new provider

Before a live move can reach `verified` or release old records, Dockwell queries **every** assigned authoritative nameserver `ns` in `N(destination)` directly on UDP/TCP port 53 with `RD=0` (non-recursive), `3 s` per-nameserver timeout and `5 s` overall deadline:

- Resolves `ns` to IP address(es), sends `A` (when any serving server has IPv4) and `AAAA` (when any serving server has IPv6) queries for `<domain>`.
- Requires `RCode == NOERROR` and `Authoritative == true` (`AA=1`) from **every** assigned nameserver.
- For DNS-only routes (`ROUTE_WAY_OWN_HTTPS`), the returned `A` and `AAAA` sets on every nameserver must contain **every** serving ingress server's public IPv4 and IPv6 address (and at least one live serving server must exist).
- For Cloudflare proxied routes (`ROUTE_WAY_PROXY`), Cloudflare's authoritative servers return edge anycast addresses rather than origin IPs, so the check verifies that committed destination receipts cover every serving server and address family AND every assigned Cloudflare nameserver returns `AA=1`, `NOERROR`, and at least one public `A` (and `AAAA` when serving IPv6) record.

#### Test isolation (`DOCKWELL_TEST=1`)

Tests ask nothing beyond the machine they run on. `PublicDelegationReader` refuses to dial external resolvers whenever `testing.Testing()` is true or `DOCKWELL_TEST=1` is set. Unit tests inject an in-memory fake implementing `DelegationReader`. Under `DOCKWELL_TEST=1`, a real binary uses `DOCKWELL_TEST_DELEGATION` (pointing to a loopback HTTP stand-in that e2e flows can steer) and returns `unavailable` without touching the network when `DOCKWELL_TEST_DELEGATION` is unset.

### 2. Move state machine, desired state and persisted phases

A live fleet domain DNS provider move is represented in two coordinated places:

1. **Desired state in revisions (`RoutePublish.move`, field `5` on `RoutePublish`):**
   - While a move is active, `RoutePublish.provider` and `RoutePublish.way` **remain on the current (source) provider**.
   - `RoutePublish.move` (`RouteDnsMove`) names the destination `provider`, destination `way` (`ROUTE_WAY_OWN_HTTPS`, or `ROUTE_WAY_PROXY` on Cloudflare), and optional `takes_over` consent for hand-made records at the destination.
   - `RoutePublish.release_previous` (field `6`, transient and stripped by `StripTransient` before storing revisions) lets an admin with a passkey release old receipts without calling an unreachable old provider during Finish.
   - Only `internal/revision` writes revisions (`store.DB.Revise`, PRD principle 2). Every action that creates or deletes DNS records (Start, Cancel, Finish) is a reviewed revision through `DomainService.PlanDnsProviderMove`.
2. **Operational move state (`dns_provider_moves`, migration `0077`):**
   - Persisted per `domain` (primary key) with pinned `from_*` and `to_*` provider/zone metadata, `phase`, `expected_nameservers`, `observed_nameservers`, `delegation_split`, `from_unreadable`, `detail`, `start_change_id`, `end_change_id`, `started_at`, `delegated_at`, `checked_at`, and `updated_at`.
   - Updated on `Publisher.Apply` and by read-only delegation/authoritative probes (triggered by `GetTrafficPath`, `PlanDnsProviderMove`, and a 30 s background watcher while any move is active). Probes never modify revisions and never delete DNS records.

#### Persisted phases

| Phase | Meaning |
| --- | --- |
| `planned` | Move started; destination records are still syncing or held waiting for a serving server. |
| `dual_published` | Both the current and destination providers hold live `published` records for every serving ingress server and address family; public delegation has not moved to the destination yet (or resolvers disagree). |
| `delegated` | Public delegation (`NS`) agrees on the destination provider's nameservers, while one or more assigned destination authoritative nameservers do not yet answer for every serving server and address family. |
| `verified` | Public delegation agrees on the destination provider AND every assigned destination authoritative nameserver answers (`AA=1`) for every serving server and address family (with at least one serving server). Old records remain live at the current provider until an operator reviews and applies **Finish move**. |
| `finished` | Reviewed **Finish move** revision applied: `RoutePublish.provider` switched to the destination provider, `RoutePublish.move` cleared, and old records deleted (or released). |
| `cancelled` | Reviewed **Cancel move** revision applied (or route removed): `RoutePublish.move` cleared and Dockwell's destination records removed while the current provider stayed live. |

#### Starting a move: immediate live copy for serving servers

When a Start-move plan applies (`RoutePublish.move` set on an active fleet route):

- Existing records at the current provider are kept untouched.
- For each ingress server and address family, if the current provider already holds a live `published` receipt for that server and family, Dockwell writes the destination record live immediately (`state = published`). If the current provider's receipt is `withdrawn` (unhealthy or held), Dockwell saves a `held:` (`withdrawn`) receipt at the destination instead so an unhealthy server is never published at the destination.
- Both providers immediately hold matching live records for every serving server, advancing the persisted phase to `dual_published`.

### 3. Invariants

1. **The name always has an answer.** Starting a move only adds records at the destination and never deletes at the current provider. Health withdrawals keep at least one live record per family at **each** provider independently. Neither Cancel nor Finish deletes any record unless live DNS confirms the surviving provider is the one visitors use.
2. **Records stay at the current provider until public delegation and the new provider both answer.** Finish requires `verified` at plan time AND re-verifies public delegation and every destination authoritative nameserver right before deleting any old record during `Publisher.Apply`. If delegation or authoritative answers regress between plan and apply, apply aborts without deleting old records.
3. **Dockwell never deletes a record it did not make or take on.** Destination conflicts during Start require explicit admin takeover consent with passkey (`AccessCloudflareTakeover`), reusing ADR 0104 and ADR 0136. Deletions during Cancel and Finish run through `Publisher.deleteRecord`, which verifies live record values (and ownership comments on Hetzner), leaves externally edited records intact, emits `cloudflare.let_go` on Hetzner, and preserves replaced-record backups.
4. **The old connection cannot be removed until the move ends, unless a reviewed action releases its records.** `Publisher.planProvider` refuses removing any `dns.provider` connection named by managed receipts OR by any active `dns_provider_moves` row (`planned`, `dual_published`, `delegated`, `verified`), naming the domain and pointing to Traffic path. Rotating a connection's token to a different zone ID stays refused while receipts exist. Once Finish completes (deleting old records, or releasing old receipts with `release_without_delete` plus admin passkey when the old provider is unreachable), the move ends and the old connection can be removed.

### 4. Fleet ingress keeper, drift and certificates during a move

- **Record keeper (`internal/control/fleetingress/records.go`):** Groups a fleet route's receipts by `(provider, zoneID, name, type)` rather than `(name, type)` alone:
  - A failing server (3 failed looks) is withdrawn from **both** providers independently, with the keep-one guard (and Hetzner's `DeleteKeepingOne`) enforced per provider so neither provider can lose its last live record because a sibling exists at the other provider.
  - A recovering server (2 passing looks past hold-down) is restored at **both** providers; hold-down is recorded once per `(server, domain, family)` per tick rather than doubled across two providers.
  - A server whose public address changes is readdressed at **both** providers.
  - An error from one provider does not block withdrawals or updates at the other provider in the same tick; errors are joined so troubles and retries still report cleanly.
- **Drift (`internal/control/publish/drift.go`):** Already groups receipts by `(kind, provider, zoneID)` with isolated per-provider quota scopes, so drift monitors both providers' records during a move. If a destination record goes `gone`, `changed`, or `unreadable`, the move drops out of `verified` and refuses Finish until reconciled.
- **Route edits during a move:** Adding or removing an ingress server (including awaited servers returning via `domains.Returns`) while `RoutePublish.move` is active updates records at both providers together.
- **ACME DNS-01 certificates:** Before delegation moves (`planned`, `dual_published`), `RoutePublish.provider` remains the current provider so DNS-01 proves at the delegated provider. Once the move finishes, `RoutePublish.provider` is the new provider. Mid-move certificate renewal during the brief `delegated`/`verified` window and wildcard migration are deferred to Slice 2.

### 5. Cancel and Finish: reviewed actions in every phase

Both **Cancel move** and **Finish move** are planned via `DomainService.PlanDnsProviderMove` and applied as reviewed revisions:

| Phase | Cancel move | Finish move |
| --- | --- | --- |
| `planned` | Allowed (unless live delegation already moved to destination). Clears `RoutePublish.move` and removes any Dockwell destination receipts/records. Current provider stays untouched. | Refused: destination does not hold live records for every serving server yet. |
| `dual_published` | Allowed (re-checked live at plan and apply time). Clears `RoutePublish.move` and removes Dockwell's destination records (honoring ownership proof). Current provider stays live. | Refused: public delegation does not point at the destination provider yet. Names the destination nameservers to set at the registrar. |
| `delegated` | Refused: public delegation already points at the destination provider, so removing its records would leave the domain with no answer. Point the zone's nameservers back to the original provider first to cancel, or wait for authoritative answers and finish. | Refused: one or more destination authoritative nameservers do not yet answer for every serving server and address family, naming the exact missing nameserver or record. |
| `verified` | Refused for the same safety invariant: public delegation already points at the destination provider. | Allowed (re-checked live at plan and apply time). Switches `RoutePublish.provider` and `way` to the destination, clears `RoutePublish.move`, and removes Dockwell's old records at the previous provider (or lets go of their receipts when `release_without_delete` is reviewed by an admin with a passkey). Marks the move `finished`. |

Undoing a Start-move revision runs the same delegation safety check as Cancel (refusing if delegation already points at the destination). Undoing a Finish-move revision is refused as a direct cross-provider overwrite; moving back uses a fresh delegation-following move in the reverse direction.

### 6. The panel

Following `design/system/README.md` interaction principles and content rules:

- **Traffic path (Step 1, DNS):**
  - When no move is active and another connected DNS provider for the project covers the domain's zone (and no cloud entry or tunnel is active), offers a button (`Move to <provider>` when one target exists, or `Move DNS provider` opening a compact picker sheet when several exist) that opens the reviewed Start plan.
  - When a move is active, displays:
    1. A short `StatusBadge` for the move's phase (`Moving to Hetzner · waiting for delegation`, `Moving to Hetzner · delegation updating`, `Moving to Hetzner · waiting for answers`, or `Ready to switch to Hetzner`) beside its actions (`Check again`, `Copy nameservers` while waiting for delegation, `Cancel move` when `can_cancel`, `Finish move` as primary when `can_finish`, and `Finish and release old records` when `from_unreadable`). No standing paragraphs.
    2. Each provider's rows separately: **Current** (`<from provider>, zone <zone>`) and **New** (`<to provider>, zone <zone>`), each listing its own `A` / `AAAA` rows and server/withdrawn state.
- **Domains list (`FleetServingRow`):** Shows a compact entry summary (`Moving to <to>` or `Ready to switch to <to>`) beside the Traffic path trigger.
- **Unchanged refusals (`dns_provider_move_unsupported`):** Single-server domains and direct unstaged provider overwrites keep `dns_provider_move_unsupported` with structured metadata and a localized message with its fix in English and zh-CN.
- All panel calls go strictly through the public Connect API and generated `@dockwell/api` client, with full English and zh-CN translations and desktop + phone parity (44 px touch targets on 390 px screens).

### 7. Slices

1. **Slice 1 (this change):**
   - `dnsproviders.DelegationReader` interface, `PublicDelegationReader` (3 independent public resolvers + direct authoritative lookup), `Zone.Nameservers` on Cloudflare and Hetzner, in-memory test fake, and `DOCKWELL_TEST_DELEGATION` steerable stand-in under `DOCKWELL_TEST=1`.
   - Automatic provider picking by public delegation in `CheckDomain`, `ListDnsProviders(domain)`, and `PlanFleetDomain`, falling back to asking when delegation can't tell.
   - Full move state machine (`dns_provider_moves`, migration `0077`, `RoutePublish.move`), `DomainService.PlanDnsProviderMove` (`START`, `CANCEL`, `FINISH`), live fleet domain record moves across distinct provider/zone scopes, apply-time safety re-checks, per-provider dual maintenance in `fleetingress.Records`, connection removal guard, and keeping `dns_provider_move_unsupported` (with its fix) for single-server routes, direct unstaged overwrites, and same-NS scopes.
   - Traffic path separate provider rows, short move state and actions (start, check again, copy nameservers, cancel, finish, release old records), Domains list move summary, English and zh-CN catalogs.
   - End-to-end flow `web/e2e/dns-move-flow.ts` on desktop and phone.
2. **Slice 2 (follow-up):**
   - Live DNS provider moves for single-server routes (direct `A`/`AAAA` and Cloudflare proxy to DNS-only cutovers).
   - Zone-wide batch moves (moving every fleet domain in a zone together under one registrar NS switch).
   - Mid-move ACME DNS-01 provider handoff during `delegated`/`verified` and migrating shared wildcard `certificate` resources between providers.
   - Coordinating Hetzner Cloud entries (load balancers / floating IPs) across DNS provider moves without requiring entry removal first.
   - Optional residual-TTL quiet-period indicator after `delegated_at` and built-in alerts for stalled moves or lost authoritative coverage during a move.

### Numbers

- ADR `0138`.
- Migration `0077_dns_provider_moves.sql`.
- Proto additions (no `agent.proto` changes, no breaking changes):
  - `dockwell.resource.v1alpha1.RoutePublish.move = 5` (`RouteDnsMove`), `release_previous = 6`
  - `dockwell.v1.DomainService.PlanDnsProviderMove` (`POST /v1/domains/{domain}:moveDns`)
  - `dockwell.v1.ListDnsProvidersRequest.domain = 2`, `ListDnsProvidersResponse.delegated_provider = 2`
  - `dockwell.v1.GetTrafficPathRequest.check_dns_move = 2`
  - `dockwell.v1.TrafficPath.dns_move = 660` (`TrafficDnsMove`)
  - New messages and enums: `RouteDnsMove`, `DnsProviderMoveAction`, `PlanDnsProviderMoveRequest`, `PlanDnsProviderMoveResponse`, `DnsMovePhase`, `TrafficDnsMove`.

## Alternatives considered

- **Confirming destination records through the destination provider's API alone:** Rejected; the API accepts records for an undelegated zone, so deleting the old provider's records before public delegation switches can take the domain offline.
- **Root/TLD-only iterative walk without public recursive resolver agreement:** Rejected as the sole delegation gate because TLD referrals update minutes after a registrar edit while visitors' recursive resolvers still cache the previous nameservers; querying multiple independent public resolvers observes live public cache convergence and catches split delegation naturally, while direct authoritative queries verify every destination nameserver's answers.
- **Deleting old records automatically in a background goroutine once verified:** Rejected by PRD principle 2 (every destructive change to managed state is a reviewed revision) and because operators may want to wait out residual NS caches before releasing old records.
- **Flipping `RoutePublish.provider` immediately on Start and keeping old records only in a side table:** Rejected because `RoutePublish` would claim the domain is already on the new provider while traffic still relies on the old one, complicating undo, drift, and route edits during the move. Keeping `RoutePublish.provider` on the active source provider and adding `RoutePublish.move` keeps desired state truthful in every phase.

## Consequences

- Fleet domains can move cleanly between Cloudflare and Hetzner DNS (and between separate Cloudflare accounts with distinct nameservers) with zero downtime, verified against public delegation and authoritative nameservers before any old record is removed.
- New routes and fleet domains in overlapping zones pick the delegated provider automatically instead of asking when public delegation identifies one provider.
- Single-server moves, zone-wide batch moves, wildcard certificate moves, and cloud-entry moves stay explicitly refused with actionable guidance until Slice 2.
- The agent build links nothing new: all delegation checks and move orchestration live strictly in control-plane packages.
