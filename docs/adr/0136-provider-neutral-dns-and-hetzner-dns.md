# 0136. Provider-neutral DNS and Hetzner DNS

- Status: Proposed
- Date: 2026-12-10
- Amends [ADR 0088](0088-certificates-by-dns-01-and-wildcard-domains.md) (DNS providers), [ADR 0104](0104-adding-a-domain-publishes-it.md) (domain publishing), [ADR 0120](0120-fleet-ingress.md) (fleet ingress DNS records) and [ADR 0125](0125-hetzner-provisioning-and-fleet-entry.md) (Hetzner Cloud connection).

## Context

Today only Cloudflare can manage a domain's DNS in Dockwell:

- a fleet domain's `A` and `AAAA` records for every serving ingress server ([ADR 0120](0120-fleet-ingress.md), [ADR 0129](0129-fleet-upstream-identity-and-live-upstreams.md), migration `0067`);
- DNS-01 certificates and shared wildcards ([ADR 0088](0088-certificates-by-dns-01-and-wildcard-domains.md));
- adding a domain that publishes it ([ADR 0104](0104-adding-a-domain-publishes-it.md)).

Anyone whose zone is not on Cloudflare gets no managed fleet records, so a failing server stays in DNS until an operator edits records by hand.

Dockwell already connects to Hetzner Cloud for servers, load balancers and floating IPs ([ADR 0125](0125-hetzner-provisioning-and-fleet-entry.md), `internal/control/provision/hetzner.go`). Hetzner DNS is the second provider: one Hetzner Cloud connection can create servers and keep their DNS records current.

## Decision

### 1. The provider-neutral layer

`internal/control/dnsproviders` splits what every DNS provider must do from what stays Cloudflare-only, so adding a third provider is a small client implementation plus registration in `dnsproviders.New`.

#### Every DNS provider

- **Base DNS-01 interface (`API`):** `Verify`, `Zones`, `AppendTXT`, `TXTAt`, `Delete`. Existing DNS-01 callers and test fakes continue to satisfy `API` unchanged.
- **Record management (`RecordAPI`, embedding `API`):** `RecordsAt`, `ZoneRecords`, `RecordsCommented`, `RecordByID`, `CreateRecord` for `A`, `AAAA`, `CNAME` and `TXT` records with TTL and comment metadata. Providers that update RRSet TTLs in place implement the optional `TTLUpdater` interface (`ChangeTTL`), so fleet TTL transitions change TTL without deleting and recreating live records or dropping receipts. Providers that must guard against removing the last live record in an RRSet implement the optional `GuardedDeleter` interface (`DeleteKeepingOne`). Every provider Dockwell ships implements `RecordAPI`.
- **Capability inspection without writing (`CapabilityChecker`):** `CheckCapabilities(ctx, foundZones, dnsWrites)` inspects what a token can do without mutating records, following [ADR 0099](0099-every-kind-of-thing-an-app-needs-met-the-same-three-ways.md).
  - Providers that expose token introspection (Cloudflare via `/user/tokens/{id}` and `/accounts/{account}/tokens/{id}`) read their own permission groups without writing.
  - Providers with no token-introspection API (Hetzner Cloud) report write capability as `Unknown` until a check write confirms Read & Write, mark read-only zones (`secondary` mode) without writing, and report `Lacks` only when a write returns HTTP 403 `forbidden` (never on transient maintenance, locks, or quota limits).
  - **ADR 0099's credential-creation rule stays enforced:** any provider whose token can create other credentials sets `Capabilities.MakesTokens = true` so the panel warns and links to making a narrower token. Cloudflare checks for `API Tokens Write`, `Account API Tokens Write` and `Access: Service Tokens Write`. Hetzner Cloud's API has no endpoint to create API tokens (tokens are created only in the Hetzner Console UI), so a Hetzner Cloud token cannot create credentials (`MakesTokens = false`).
- **Provider-neutral errors (`APIError`):** carries `Provider`, HTTP `Status`, integer `Code` (Cloudflare), string `ErrorCode` (Hetzner and other REST APIs), `RecordMissing`, `RetryAfter`, and `ResetAt`, with semantic predicates `Refused()`, `Denied()`, `NotFound()`, `RateLimited()`, `Conflict()`, `Maintenance()`, `QuotaExceeded()`, `Protected()`, `Locked()`, `WrongZoneMode()`, and `ConcurrentConflict()`.
  - `NotFound()` stays strict per provider: on Cloudflare it matches only record-not-found code `81044` (never a generic 404 or route error `7003`); on Hetzner it requires `RecordMissing = true`, which is set only after confirming the pinned zone still exists at `/v1/zones/{id}` and, on a 404 from `remove_records`, re-reading the pinned RRSet to verify the target value is actually absent before treating removal as complete.
  - `Denied()` on Hetzner matches only `ErrorCode == "forbidden"`, keeping `403 maintenance` and `403 resource_limit_exceeded`, `423 locked` and `423 protected`, `409 conflict`, and `422 incorrect_zone_mode` distinct with their own outcomes and fixes.
- **Provider factory registry:** `Providers` registers factories by provider kind (`cloudflare`, `hetzner`) in `Factories` (keeping the `Cloudflare` hook for existing tests). Adding a third provider adds its kind constant in `internal/resource/dnsprovider`, its client file in `internal/control/dnsproviders`, and one factory entry.

#### Cloudflare-only capabilities

Tunnels, proxied records and zone SSL/TLS mode stay Cloudflare-only behind two optional interfaces:

- **`ProxyAPI`:** `SSLMode`, `SetSSLMode`, `RecordsProxied`, `RecordsPointingAt`. Keeping `RecordsPointingAt` on `ProxyAPI` ensures CNAME routing lookups use the DNS record token rather than the separate Cloudflare Tunnel token in split-token setups.
- **`TunnelAPI`:** `TunnelByID`, `Tunnels`, `CreateTunnel`, `DeleteTunnel`, `ReadTunnelConfig`, `WriteTunnelConfig`, `TunnelConnectors`.

`internal/control/publish` holds a provider-neutral `RecordAPI` on its target and checks `ProxyAPI` / `TunnelAPI` only for proxied routes, Cloudflare tunnels, Cloudflare's one-level free edge certificate check (`pastCertificate`), and zone SSL mode. Attempting `ROUTE_WAY_PROXY`, `ROUTE_WAY_SERVER_TUNNEL`, or `ROUTE_WAY_OWN_TUNNEL` on a provider that does not implement them is refused with a message stating that tunnels and proxy routing are Cloudflare-only.

### 2. Hetzner's DNS API (verified 2026-12-10)

Checked against Hetzner's Cloud API and DNS documentation on **2026-12-10**:

- **Legacy DNS Console deprecated in favor of Hetzner Console / Cloud API:** Hetzner launched Cloud API DNS generally on 2025-11-10 ([Hetzner Cloud changelog, 2025-11-10 DNS GA](https://docs.hetzner.cloud/changelog#2025-11-10-dns-ga)) and documented migration off the legacy standalone DNS Console (`dns.hetzner.com`, `Auth-API-Token` header) ([Hetzner DNS migration features and differences](https://docs.hetzner.com/networking/dns/migration-to-hetzner-console/features-and-differences/)). Legacy DNS Console tokens do not work against the Cloud API.
- **Unified Cloud API (`https://api.hetzner.cloud/v1`):** DNS zones and records are managed under the Hetzner Cloud API with `Authorization: Bearer <token>`, the same API and token format used by [ADR 0125](0125-hetzner-provisioning-and-fleet-entry.md).
- **Zones:** `GET /v1/zones` (paginated with `page` and `per_page=50`, `meta.pagination.next_page`). Each zone has a numeric `id`, `name`, `mode` (`"primary"` or `"secondary"`), default `ttl`, and `authoritative_nameservers`. Only `"primary"` zones can be edited through the API; `"secondary"` zones sync by AXFR and return `422 incorrect_zone_mode` on RRSet calls, so Dockwell flags them as read-only without attempting writes.
- **RRSets (Resource Record Sets):** Hetzner groups all records sharing `(name, type)` into one RRSet under `/v1/zones/{zone_id}/rrsets`:
  - Names are relative to the zone (`"@"` for apex, `"www"` for `www.example.com`, `"_acme-challenge.app"` for `_acme-challenge.app.example.com`).
  - `GET /v1/zones/{id}/rrsets` lists RRSets (supports `?name=` and `?type=`).
  - `GET /v1/zones/{id}/rrsets/{rr_name}/{rr_type}` reads one RRSet.
  - `POST /v1/zones/{id}/rrsets/{rr_name}/{rr_type}/actions/add_records` appends individual `{value, comment}` records and creates the RRSet if it does not exist, taking an optional `ttl`. As documented by Hetzner, if `ttl` is supplied for an existing RRSet it must match that RRSet's explicit TTL; otherwise Hetzner returns `422 invalid_input`. Dockwell inspects any existing RRSet first (omitting `ttl` when it differs, then calling `change_ttl` in place for owned record changes, and always omitting `ttl` when appending to an existing shared `_acme-challenge` TXT RRSet).
  - `POST /v1/zones/{id}/rrsets/{rr_name}/{rr_type}/actions/remove_records` removes individual records by `value` without disturbing sibling records in the same RRSet, and deletes the RRSet when its last record is removed.
  - `POST /v1/zones/{id}/rrsets/{rr_name}/{rr_type}/actions/change_ttl` updates an existing RRSet's TTL in place without removing or recreating values.
  - Each record supports a `comment` up to 512 characters, which holds Dockwell's ownership marker `dockwell <install-id> <route-id>`.
  - `TXT` record values are stored in Hetzner wire format (quoted segments such as `"..."`), and `CNAME` FQDN targets carry a trailing dot. After `add_records` succeeds, the client reads back the RRSet and saves Hetzner's actual returned wire value in the receipt ID and content. Address (`A`/`AAAA`) and `CNAME` comparisons match canonically, while `TXT` values retain their exact wire segment representation.
  - Actions return an `action` object (`status`: `"running"`, `"success"`, or `"error"`). The client validates the action payload, retries transient `409 conflict` and `423 locked` responses, and polls `GET /v1/actions/{id}` with bounded iterations honoring `Retry-After` when `"running"`.
- **Per-record identity, RRSet serialization, and ownership safety:** Because Hetzner addresses RRSets rather than per-record IDs, the Hetzner client assigns each record a 6-part deterministic ID `hz:<zone-id>:<rr-name>:<rr-type>:<base64url(wire-value)>:<base64url(sha256(comment)[:12])>`.
  - Dockwell serializes all its own mutations on a given Hetzner `(zone_id, rr_name, rr_type)` RRSet inside the process with a context-aware lock so concurrent writes, TTL updates, and withdrawals on the same RRSet never interleave, and a slow mutation cannot stall the fleet record keeper past its bounded per-route attempt timeout.
  - `RecordByID`, `Delete`, and `DeleteKeepingOne` inspect the pinned RRSet and verify both the wire value and the comment digest. If the live value still exists with a different comment, `RecordByID` and `Delete` return `ErrOwnershipChanged` (never "absent"): drift reports the record as edited outside Dockwell (`cloudflare.let_go` with `drift = true`, never `cloudflare.gone`), teardown and withdrawal let go of the receipt while preserving any backup and leaving the live record untouched, Activity surfaces the event in health and all-kinds views in EN and zh-CN, and automated Hetzner withdrawal excludes the record from further retries.
  - `DeleteKeepingOne` derives both ownership proof and the keep-one sibling check (`otherLive > 0`) from the same final `GET /v1/zones/{id}/rrsets/{name}/{type}` response under the per-RRSet lock immediately before calling `remove_records`.
  - **Remaining non-atomic gap:** Hetzner's `remove_records` action matches by `value` alone with no conditional compare-and-swap on `(value, comment)` or RRSet generation/ETag. Serializing Dockwell's own operations and deriving ownership and sibling proof from the single final read eliminates internal races, but an external writer outside Dockwell modifying or removing the last sibling between that final read and `remove_records` cannot be prevented atomically at the Hetzner API boundary.

#### One connection by default, separate project token supported

Hetzner Cloud API tokens are scoped **per Hetzner Cloud Project** with either **Read** or **Read & Write** permission. There are no per-zone or DNS-only token scopes; isolation between servers and DNS is done by placing zones in a separate Hetzner Cloud project.

- **Reusing the existing Hetzner Cloud connection (preferred when zones live in the same project):** `DnsProvider` gains `use_cloud_project` (field 10). When set on a `hetzner` DNS provider, Dockwell reads the sealed token from the existing `cloud.project` `"hetzner"` connection ([ADR 0125](0125-hetzner-provisioning-and-fleet-entry.md)) at call time. The admin enables DNS on their connected Hetzner Cloud project without pasting the token a second time. Rotating the Hetzner Cloud token verifies write access on every dependent Hetzner DNS zone at plan time and again before commit: commit snapshots all `dns.provider` IDs and revisions before network I/O and re-checks the snapshot inside the revision store write transaction, failing as stale (`plan_stale`) if any DNS dependency changed concurrently. Turning `use_cloud_project` off requires supplying a non-empty standalone API token so a provider can never be saved without credentials. Disconnecting Hetzner Cloud refuses (at both plan and commit time) while a Hetzner DNS provider still references its token, naming the fix.
- **Standalone Hetzner DNS token (for DNS-only users or isolated DNS projects):** Leaving `use_cloud_project` false lets an admin paste a Hetzner Cloud project API token directly into the `dns.provider`, so operators who do not provision Hetzner servers (or who isolate DNS in a dedicated Hetzner Cloud project) can still use Hetzner DNS.
- **Rights check and probe cleanup:** As [ADR 0125](0125-hetzner-provisioning-and-fleet-entry.md) notes, Hetzner's read endpoints cannot prove Read & Write access. `CheckDnsProvider` verifies the token via `GET /v1/zones`, lists zones (flagging any `secondary` zone before writing), and confirms write access on each selected zone with `_dockwell-check-<random>.<zone>`. A Read-only token receives HTTP 403 (`forbidden`) and is refused with its fix: create a Read & Write API token in Hetzner Console. If deleting a probe record fails after creation, or if an add fails ambiguously (such as timeout or transient error where the write may still settle), cleanup runs on a fresh post-write context, matches only the exact probe value, retries automatically, and retains unresolved cleanup intents in a bounded in-memory queue merged atomically under a lock, matched by pinned connection name and zone ID, and drained on checks/rotations and during background drift ticks independently of whether the connection holds any managed records, rather than asking the user to delete records by hand. **Remaining gap:** the probe cleanup queue is bounded in memory (256 entries, 24-hour TTL / 20 attempts) rather than persisted to SQLite/PostgreSQL, so a control-plane process restart while a probe cleanup is still failing loses the pending retry intent.

### 3. Records, TTLs, rate limits and DNS-01

- **Cloudflare parity with main and intentional scope-rule differences:** Cloudflare keeps main's runtime behavior for records, tunnels, SSL mode, drift zone grouping, and the fleet keeper: Cloudflare connections match records by Cloudflare `zone_id` across Cloudflare connections (reassigning every record in place, including held and withdrawn fleet rows, with zero DNS writes and zero provider-write Activity events), converting a matching proxied Cloudflare record to fleet serving updates record metadata in place without deleting/recreating the record or emitting a provider-write Activity event, removing a Cloudflare route with an externally edited record stays quiet with no `cloudflare.let_go` event, global drift groups Cloudflare rows by zone ID alone (reading the zone once under its first record's connection), Cloudflare provider calls keep their 15 s HTTP client timeout (the 10 s bound applies only when waiting to enter the Hetzner RRSet lock), and Hetzner-only RRSet guards (`DeleteKeepingOne`, comment-digest ownership rejection, keeper `changed`-skip and `published`-only sibling count) remain Hetzner-only. The unified scope rule introduces two intentional differences on Cloudflare compared with main:
  - Moving a domain between two Cloudflare connections whose zone IDs differ (two separate Cloudflare accounts) is now refused at plan time rather than creating in the new zone and deleting from the old one (tracking live provider/zone moves in `#1156`).
  - Switching a route between two Cloudflare connections that hold the same Cloudflare zone ID now shows a store-only reassignment line in the plan ("Leave the DNS record for X as it is at Cloudflare"), writing nothing at Cloudflare and emitting no Activity event.
- **Fleet record rules ([ADR 0120](0120-fleet-ingress.md)):**
  - **Minimum TTL:** Hetzner Cloud DNS allows a minimum TTL of **60 s** (verified 2026-12-10), matching Dockwell's `FleetTTL = 60`. For single-server DNS-only records where Cloudflare's sentinel `1` ("automatic") is passed, the Hetzner client omits `ttl` so Hetzner uses the zone's default TTL; any explicit TTL below 60 s is clamped to 60 s.
  - **TTL transitions in place:** Moving a record between single-server TTL and `FleetTTL = 60` uses `TTLUpdater.ChangeTTL` (`change_ttl`) on Hetzner so the live record stays published and its receipt is kept intact.
  - **Withdrawal objective and in-progress reconciliation:** Combined with the record keeper's 5 s probe interval and 3 consecutive failed looks (15 s), Dockwell targets ADR 0120's 30 s budget to withdraw a failing server from authoritative DNS; recursive resolvers expire previously cached entries according to the prior TTL (60 s for fleet records). Before calling Hetzner to remove a fleet record, Dockwell marks the receipt `withdrawing` so that if Hetzner completes the removal before a timeout or crash, the next drift or keeper look reconciles it to `withdrawn` (or restores it on recovery) instead of stranding it as `gone`.
  - **Last live record never removed on Hetzner (except compromised-server emergency fallback):** Enforced both in `fleetingress.Records` (counting only `published` rows as surviving, with the pre-existing admission-exclusion exception when an operator explicitly marks a server excluded from fleet serving) and in `publish.Publisher.Withdraw` via `GuardedDeleter.DeleteKeepingOne`, which checks live sibling values in the same final RRSet read that proves ownership and refuses with `ErrLastLiveRecord` (leaving the record published without triggering hold-down or logging it out of DNS). Emergency compromised-server fleet-entry fallback calls a dedicated `WithdrawCompromised` method so a compromised server's last direct record can still be removed from DNS on Hetzner as well as Cloudflare.
  - **Scoped rate limits, `RateLimit-*` headers, and per-provider drift:** Hetzner allows 3,600 API requests per hour per project (~60/min, gradual refill), 50 records per RRSet, 500 records per zone by default, and 25 zones per account by default. Dockwell's drift timer reads each zone in a single `GET /zones/{id}/rrsets` listing every 5 minutes (filtering comments in memory), live checks cache zone listings for 30 s, and rate-limit cooldowns are keyed per provider quota scope (`kind` plus token hash) honoring `RateLimit-Reset` and `Retry-After` headers so a 429 on Hetzner never slows Cloudflare (or another Hetzner project). Drift tracks completion, errors, and skipped providers individually: a scoped `Sync(ctx, provider)` joining an in-flight global drift receives only its own provider's outcome, and a provider's last-read timestamp advances only after a completed read (never when skipped or rate-limited).
  - **Hetzner fleet entry compatibility ([ADR 0125](0125-hetzner-provisioning-and-fleet-entry.md)):** `Publisher.EntryDNS` and `EntryDNSCheck` work on any DNS-only managed fleet zone (Cloudflare or Hetzner), so a Hetzner load balancer or floating IP can front a Hetzner-DNS fleet domain too.
- **Unified DNS scope rule, and live provider moves deferred to #1156:**
  - A record's scope is `(providerKind, zoneID)`, with `provider_kind` stored directly on each `cloudflare_records` row (empty defaults to `cloudflare`, preserving upgraded rows from main and avoiding per-row provider lookups in drift). A plan may not assign a domain to a different scope while any managed record for that domain exists at another scope in any state (`published`, `unreadable`, `changed`, `gone`, `withdrawn`, `withdrawing`, or `held`), checked across all routes in the change before destination write planning runs. Refusals return stable error code `dns_provider_move_unsupported` (`FailedPrecondition`) with structured domain and provider metadata so the panel localizes the refusal in English and zh-CN and links to `docs/fleet.md#moving-a-live-domain-between-dns-providers` (issue `#1156`).
  - A saved `dns.provider` connection's provider kind is immutable once created, removing a connection is refused while any managed record still names it (unless the same change removes or reassigns those routes), and rotating a connection's token or zones is refused if any zone holding managed records resolves to a different zone ID.
  - Removing a domain deletes its records as on main so an operator can remove it and add it again on the other provider. Switching to an equivalent connection in the same scope (such as two Cloudflare connections for the same zone ID) reassigns every record in place, including held and withdrawn rows.
  - `PlanFleetDomain` auto-picks the single eligible provider covering an unpublished route's zone and refuses with a clear prompt when two or more providers tie. Panel fleet pickers paginate environments to resolve the route's project scope, await project-scoped candidates (`ListDnsProviders(project_id)`), raise a retryable error rather than falling back to unscoped lists when scope resolution fails, wrap 63-character connection names across expanding buttons (keeping 44 px phone targets), and skip the picker when a route already has a chosen provider or explicit `ROUTE_WAY_FRONT`.
  - ACME DNS-01 (`certificates.Manager` and `certificate.ProvingProvider`) follows the route's explicitly chosen provider (accepting committed `held:` fleet receipts for every-project providers), carries the receipt's pinned `zone_id` into the ACME solver so a replaced same-named zone with a different ID is refused, and refuses to guess alphabetically when two connected providers tie with none chosen.
- **DNS-01 TXT records and cleanup:**
  - `AppendTXT` writes `_acme-challenge.<host>` via `add_records` with `ttl: 60` when creating the RRSet and omits `ttl` when adding to an existing shared TXT RRSet. Multiple concurrent challenges on the same name (such as `example.com` and `*.example.com`) coexist as distinct records in the `_acme-challenge` TXT RRSet.
  - `Delete` removes only the matching TXT record via `remove_records` (verified by exact wire value and comment digest); when the last challenge record in the RRSet is removed, Hetzner removes the empty RRSet automatically.
  - Crash recovery (`certificates.Manager.cleanupNoted`) uses the stored record ID and `TXTAt` + `Delete` unchanged.

### 4. Migration and storage

Existing `cloudflare_records` rows (including fleet columns from migration `0067`) keep working unchanged. Rather than creating a separate `hetzner_records` table (which would duplicate queries across `publish`, `fleetingress`, `domains`, and `certificates`) or renaming the table (which would complicate backups and upgrades), Dockwell reuses `cloudflare_records` for all DNS providers:

- The table already stores `provider` (the `dns.provider` resource name), `zone_id`, `zone`, `name`, `type`, `content`, `proxied` (`0` for non-proxy providers), `ttl`, `comment`, `route_id`, `change_id`, `taken_on_at`, `replaced`, `state`, `checked_at`, `created_at`, `fleet`, and `server_id`.
- **Migration `0075_dns_provider_records.sql`** adds `provider_kind TEXT NOT NULL DEFAULT ''` to `cloudflare_records` (so each row records its own kind without looking up a mutable connection name) and updates the two unique indexes (`cloudflare_records_name` and `cloudflare_records_fleet`) to include `provider` alongside `zone_id` so two providers whose zone IDs happen to overlap never collide.
- `cloudflare_rules`, `cloudflare_tunnels` and `cloudflare_zone_modes` remain Cloudflare-only tables.
- All existing Cloudflare data and upgrades from migrations `0046`, `0047` and `0067` continue to pass unchanged on both SQLite and PostgreSQL.

### 5. The panel

- **Integrations (`Settings → Integrations`):**
  - Under **DNS and proxies**, Cloudflare keeps its card when no Cloudflare provider is connected, and the existing **Hetzner Cloud** card gains DNS:
    - When Hetzner Cloud is connected and no Hetzner DNS provider exists yet, the card offers **Use for DNS** alongside **Replace token** and **Disconnect**, opening `DnsProviderSheet` pre-set to Hetzner using the existing Hetzner Cloud connection's token.
    - When Hetzner Cloud is not connected and no Hetzner DNS provider exists, the card offers **Connect DNS** beside **Connect** so operators can connect Hetzner DNS on its own.
    - Connected DNS providers (Cloudflare or Hetzner) each show their own card with zones, project reach, kept records and **Manage**, plus a section-level **Connect DNS** button so operators can always connect an additional Hetzner DNS project or Cloudflare account.
  - `DnsProviderSheet` supports both Cloudflare and Hetzner: provider-specific token hints, Console links, single translated error/fix messages (token lacks write access, secondary zone, maintenance, record quota, locked, protected, conflict, rate-limited, automatic probe cleanup), zone details placed outside checkbox labels with 44 px phone touch targets, and the **Use connected Hetzner Cloud token** toggle when Hetzner Cloud is connected (requiring a newly checked standalone token before saving if turned off).
- **Automatic provider selection, with disambiguation only on overlap:**
  - Adding a domain (app, website, catalog install), **Serve from every server**, **Traffic path** and wildcard certificates pick the zone's provider automatically from connected zones, showing no provider picker when only one provider holds the zone.
  - When two connected providers hold the same zone, `CheckDomain` returns `CLOUDFLARE_NAME_AMBIGUOUS_PROVIDER` with the matching providers, and `PlanFleetDomain` refuses without `dns_provider` set. The panel asks the operator which provider to use (including in the fleet serving flow and catalog install sheet) with bounded wrapping so 63-character provider names never clip at 390 px.
- **Naming the provider and Cloudflare-only features:**
  - Plan steps (`ProviderStep.provider_kind`), Activity events (`EventCloudflare.provider_kind`, including `cloudflare.let_go`), Traffic path, Domains list (`Published` cell and side panels), Fleet serving summary, and Add-domain states name the active provider (`Cloudflare` or `Hetzner`) from explicit provider kind metadata rather than inferring from provider resource names. Non-admins receive `provider` kind on `DnsProviderInfo` without admin token or project scope details.
  - Cloudflare tunnels and proxy routing appear only for Cloudflare zones; when a Hetzner zone has no public address on the server, the sheet notes that tunnels are Cloudflare-only.
- **Localization:** All new strings are authored in English with `<Trans>` / `` t`…` `` and translated in `web/src/locales/zh-CN/messages.po`.

### Numbers

- ADR `0136` (`0135` is taken on `origin/t3/1017-ingress-agent-restart`).
- Migration `0075_dns_provider_records.sql` (next after `0074_alert_delivery_outcomes.sql`; renumbers on rebase if main takes 0075).
- Proto additions (no agent protocol fields, no breaking changes):
  - `dockwell.resource.v1alpha1.DnsProvider.use_cloud_project = 10`
  - `dockwell.v1.DnsProviderInfo.use_cloud_project = 13`
  - `dockwell.v1.CheckDnsProviderRequest.use_cloud_project = 5`
  - `dockwell.v1.CloudflareCheck.providers = 12` (`repeated DnsProviderChoice`), `provider_kind = 13`
  - `dockwell.v1.CloudflareName.CLOUDFLARE_NAME_AMBIGUOUS_PROVIDER = 8`
  - `dockwell.v1.DomainPublished.provider = 7`, `provider_kind = 8`
  - `dockwell.v1.TrafficEntry.provider_kind = 9`
  - `dockwell.v1.PlanFleetDomainRequest.dns_provider = 7`
  - `dockwell.v1.ProviderStep.provider_kind = 8`
  - `dockwell.v1.EventCloudflare.provider_kind = 9`

## Alternatives considered

- **Legacy `dns.hetzner.com` API:** Deprecated after Hetzner Cloud DNS GA on 2025-11-10; Hetzner directs zones onto Hetzner Console / Cloud API, and legacy tokens do not work on `api.hetzner.cloud/v1`.
- **Separate `hetzner_records` store table:** Would duplicate schema, indexes, drift checks, fleet record keeper queries, and Traffic path reads for every future DNS provider. Reusing `cloudflare_records` with provider-scoped indexes keeps one code path and leaves existing Cloudflare rows untouched.
- **Always requiring a separate token for Hetzner DNS:** Forces operators who already connected their Hetzner Cloud project to paste and rotate the same token in two places. Supporting `use_cloud_project` for the common single-project case while still accepting an explicit token for dedicated DNS projects serves both workflows cleanly.
- **Third-party `hcloud-go` or `libdns` dependency:** Adding a full SDK for 6 JSON endpoints adds dependency weight and upgrade maintenance for no benefit; `internal/control/provision/hetzner.go` already talks directly to `api.hetzner.cloud/v1` with Go's standard HTTP client and `netguard`.

## Consequences

- Operators with zones on Hetzner DNS get full managed fleet `A`/`AAAA` records (60 s TTL, in-place TTL transitions, last-live-record protection), DNS-01 certificates and wildcards, domain publishing, and Hetzner load balancer / floating IP entry cutover.
- Existing Cloudflare connections, split-token setups, tunnels, SSL mode controls, records and tests keep working unchanged.
- Adding a third DNS provider requires implementing `dnsproviders.RecordAPI`, registering its kind and factory, and adding its display name and token link in the panel.
- The agent build links nothing new: all DNS provider code remains in control-plane packages.
