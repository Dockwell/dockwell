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
- **Record management (`RecordAPI`, embedding `API`):** `RecordsAt`, `ZoneRecords`, `RecordsCommented`, `RecordByID`, `CreateRecord` for `A`, `AAAA`, `CNAME` and `TXT` records with TTL and comment metadata. Every provider Dockwell ships implements `RecordAPI`.
- **Capability inspection without writing (`CapabilityChecker`):** `CheckCapabilities(ctx, foundZones, dnsWrites)` inspects what a token can do without mutating records, following [ADR 0099](0099-every-kind-of-thing-an-app-needs-met-the-same-three-ways.md).
  - Providers that expose token introspection (Cloudflare via `/user/tokens/{id}` and `/accounts/{account}/tokens/{id}`) read their own permission groups without writing.
  - Providers with no token-introspection API (Hetzner Cloud) report write capability as `Unknown` until a check write confirms Read & Write, mark read-only zones (`secondary` mode) without writing, and report `Lacks` with a clear fix whenever a write returns HTTP 403 (`forbidden`).
  - **ADR 0099's credential-creation rule stays enforced:** any provider whose token can create other credentials sets `Capabilities.MakesTokens = true` so the panel warns and links to making a narrower token. Cloudflare checks for `API Tokens Write`, `Account API Tokens Write` and `Access: Service Tokens Write`. Hetzner Cloud's API has no endpoint to create API tokens (tokens are created only in the Hetzner Console UI), so a Hetzner Cloud token cannot create credentials (`MakesTokens = false`).
- **Provider-neutral errors (`APIError`):** carries `Provider`, HTTP `Status`, integer `Code` (Cloudflare) and string `ErrorCode` (Hetzner and other REST APIs), with semantic predicates `Refused()` (401 / invalid token), `Denied()` (403 / missing write rights), `NotFound()` (404 / record gone), `RateLimited()` (429 / too many requests), and `Conflict()` (409 / record already exists). `internal/control/publish` checks these predicates instead of provider-specific error codes.
- **Provider factory registry:** `Providers` registers factories by provider kind (`cloudflare`, `hetzner`) in `Factories` (keeping the `Cloudflare` hook for existing tests). Adding a third provider adds its kind constant in `internal/resource/dnsprovider`, its client file in `internal/control/dnsproviders`, and one factory entry.

#### Cloudflare-only capabilities

Tunnels, proxied records and zone SSL/TLS mode stay Cloudflare-only behind two optional interfaces:

- **`ProxyAPI`:** `SSLMode`, `SetSSLMode`, `RecordsProxied`.
- **`TunnelAPI`:** `RecordsPointingAt`, `TunnelByID`, `Tunnels`, `CreateTunnel`, `DeleteTunnel`, `ReadTunnelConfig`, `WriteTunnelConfig`, `TunnelConnectors`.

`internal/control/publish` holds a provider-neutral `RecordAPI` on its target and checks `ProxyAPI` / `TunnelAPI` only for proxied routes, Cloudflare tunnels, Cloudflare's one-level free edge certificate check (`pastCertificate`), and zone SSL mode. Attempting `ROUTE_WAY_PROXY`, `ROUTE_WAY_SERVER_TUNNEL`, or `ROUTE_WAY_OWN_TUNNEL` on a provider that does not implement them is refused with a message stating that tunnels and proxy routing are Cloudflare-only.

### 2. Hetzner's DNS API (verified 2026-12-10)

Checked against Hetzner's Cloud API and DNS documentation on **2026-12-10**:

- **Legacy API retired:** Hetzner disabled creating new zones on the legacy standalone DNS Console (`dns.hetzner.com`, `Auth-API-Token` header) on 2025-11-10 and retired/shut down the legacy DNS Console and API in May 2026. Legacy tokens do not work against the Cloud API.
- **Unified Cloud API (`https://api.hetzner.cloud/v1`):** DNS zones and records are managed under the Hetzner Cloud API with `Authorization: Bearer <token>`, the same API and token format used by [ADR 0125](0125-hetzner-provisioning-and-fleet-entry.md).
- **Zones:** `GET /v1/zones` (paginated with `page` and `per_page=50`, `meta.pagination.next_page`). Each zone has a numeric `id`, `name`, `mode` (`"primary"` or `"secondary"`), default `ttl`, and `authoritative_nameservers`. Only `"primary"` zones can be edited through the API; `"secondary"` zones sync by AXFR and are refused for writes without touching them.
- **RRSets (Resource Record Sets):** Hetzner groups all records sharing `(name, type)` into one RRSet under `/v1/zones/{zone_id}/rrsets`:
  - Names are relative to the zone (`"@"` for apex, `"www"` for `www.example.com`, `"_acme-challenge.app"` for `_acme-challenge.app.example.com`).
  - `GET /v1/zones/{id}/rrsets` lists RRSets (supports `?name=` and `?type=`).
  - `GET /v1/zones/{id}/rrsets/{rr_name}/{rr_type}` reads one RRSet.
  - `POST /v1/zones/{id}/rrsets/{rr_name}/{rr_type}/actions/add_records` appends individual `{value, comment}` records and creates the RRSet if it does not exist, taking an optional `ttl`.
  - `POST /v1/zones/{id}/rrsets/{rr_name}/{rr_type}/actions/remove_records` removes individual records by `value` without disturbing sibling records in the same RRSet, and deletes the RRSet when its last record is removed.
  - `POST /v1/zones/{id}/rrsets/{rr_name}/{rr_type}/actions/change_ttl` updates an existing RRSet's TTL.
  - Each record supports a `comment` up to 512 characters, which holds Dockwell's ownership marker `dockwell <install-id> <route-id>`.
  - `TXT` record values are normalized in double quotes by Hetzner (`"..."`), and `CNAME` FQDN targets carry a trailing dot. The client handles quoting/unquoting and trailing dots transparently.
  - Actions return an `action` object (`status`: `"running"`, `"success"`, or `"error"`). The client polls `GET /v1/actions/{id}` when `"running"` until completion.
- **Per-record identity:** Because Hetzner identifies RRSets rather than individual records, the Hetzner client assigns each record a deterministic ID `hz:<zone-id>:<rr-name>:<rr-type>:<base64url(value)>`. This lets `RecordByID`, `Delete`, `Withdraw`, `PutBack`, `Readdress` and multi-record fleet RRSets operate on one server's record without affecting other servers or sibling ACME TXT records.

#### One connection by default, separate project token supported

Hetzner Cloud API tokens are scoped **per Hetzner Cloud Project** with either **Read** or **Read & Write** permission. There are no per-zone or DNS-only token scopes; isolation between servers and DNS is done by placing zones in a separate Hetzner Cloud project.

- **Reusing the existing Hetzner Cloud connection (preferred when zones live in the same project):** `DnsProvider` gains `use_cloud_project` (field 10). When set on a `hetzner` DNS provider, Dockwell reads the sealed token from the existing `cloud.project` `"hetzner"` connection ([ADR 0125](0125-hetzner-provisioning-and-fleet-entry.md)) at call time. The admin enables DNS on their connected Hetzner Cloud project without pasting the token a second time, and rotating the Hetzner Cloud token updates DNS automatically. Disconnecting Hetzner Cloud refuses while a Hetzner DNS provider still references its token, naming the fix.
- **Standalone Hetzner DNS token (for DNS-only users or isolated DNS projects):** Leaving `use_cloud_project` false lets an admin paste a Hetzner Cloud project API token directly into the `dns.provider`, so operators who do not provision Hetzner servers (or who isolate DNS in a dedicated Hetzner Cloud project) can still use Hetzner DNS.
- **Rights check:** As [ADR 0125](0125-hetzner-provisioning-and-fleet-entry.md) notes, Hetzner's read endpoints cannot prove Read & Write access. `CheckDnsProvider` verifies the token via `GET /v1/zones`, lists zones (flagging any `secondary` zone before writing), and confirms write access on each selected zone with `_dockwell-check-<random>.<zone>`. A Read-only token receives HTTP 403 (`forbidden`) and is refused with its fix: create a Read & Write API token in Hetzner Console.

### 3. Records, TTLs, rate limits and DNS-01

- **Fleet record rules ([ADR 0120](0120-fleet-ingress.md)):**
  - **Minimum TTL:** Hetzner Cloud DNS allows a minimum TTL of **60 s** (verified 2026-12-10), matching Dockwell's `FleetTTL = 60`. For single-server DNS-only records where Cloudflare's sentinel `1` ("automatic") is passed, the Hetzner client omits `ttl` so Hetzner uses the zone's default TTL; any explicit TTL below 60 s is clamped to 60 s.
  - **Propagation / time to take effect:** Hetzner's authoritative nameservers reflect committed RRSet actions within **1 to 5 seconds**. Combined with the record keeper's 5 s probe interval and 3 consecutive failed looks (15 s), a failing server leaves Hetzner DNS within about 20 s (well within ADR 0120's 30 s budget), and recursive resolvers expire the cached entry within 60 s.
  - **Last record never removed:** Enforced identically by `fleetingress.Records` for all providers. When all ingress servers fail checks, the last live record of each `(name, type)` stays in DNS.
  - **Hetzner limits:** 3,600 API requests per hour per project (~60/min, gradual refill), 50 records per RRSet, 500 records per zone by default, 25 zones per account by default. Dockwell's drift timer reads each zone in a single `GET /zones/{id}/rrsets` listing every 5 minutes (filtering comments in memory), live checks cache zone listings for 30 s, and a `429 rate_limit_exceeded` pauses live checks and sync for 1 minute with a clear retry time.
  - **Hetzner fleet entry compatibility ([ADR 0125](0125-hetzner-provisioning-and-fleet-entry.md)):** `Publisher.EntryDNS` and `EntryDNSCheck` now work on any DNS-only managed fleet zone (Cloudflare or Hetzner), so a Hetzner load balancer or floating IP can front a Hetzner-DNS fleet domain too.
- **DNS-01 TXT records and cleanup:**
  - `AppendTXT` writes `_acme-challenge.<host>` via `add_records` with `ttl: 60` and properly quoted TXT content. Multiple concurrent challenges on the same name (such as `example.com` and `*.example.com`) coexist as distinct records in the `_acme-challenge` TXT RRSet.
  - `Delete` removes only that specific TXT record via `remove_records`; when the last challenge record in the RRSet is removed, Hetzner removes the empty RRSet automatically.
  - Crash recovery (`certificates.Manager.cleanupNoted`) uses the stored record ID and `TXTAt` + `Delete` unchanged.

### 4. Migration and storage

Existing `cloudflare_records` rows (including fleet columns from migration `0067`) keep working unchanged. Rather than creating a separate `hetzner_records` table (which would duplicate queries across `publish`, `fleetingress`, `domains`, and `certificates`) or renaming the table (which would complicate backups and upgrades), Dockwell reuses `cloudflare_records` for all DNS providers:

- The table already stores `provider` (the `dns.provider` resource name), `zone_id`, `zone`, `name`, `type`, `content`, `proxied` (`0` for non-proxy providers), `ttl`, `comment`, `route_id`, `change_id`, `taken_on_at`, `replaced`, `state`, `checked_at`, `created_at`, `fleet`, and `server_id`.
- **Migration `0075_dns_provider_records.sql`** updates the two unique indexes (`cloudflare_records_name` and `cloudflare_records_fleet`) to include `provider` alongside `zone_id` so two providers whose zone IDs happen to overlap never collide.
- `cloudflare_rules`, `cloudflare_tunnels` and `cloudflare_zone_modes` remain Cloudflare-only tables.
- All existing Cloudflare data and upgrades from migrations `0046`, `0047` and `0067` continue to pass unchanged on both SQLite and PostgreSQL.

### 5. The panel

- **Integrations (`Settings → Integrations`):**
  - Under **DNS and proxies**, Cloudflare keeps its card when no Cloudflare provider is connected, and the existing **Hetzner Cloud** card gains DNS:
    - When Hetzner Cloud is connected and no Hetzner DNS provider exists yet, the card offers **Use for DNS** alongside **Replace token** and **Disconnect**, opening `DnsProviderSheet` pre-set to Hetzner using the existing Hetzner Cloud connection's token.
    - When Hetzner Cloud is not connected and no Hetzner DNS provider exists, the card offers **Connect DNS** beside **Connect** so operators can connect Hetzner DNS on its own.
    - Connected DNS providers (Cloudflare or Hetzner) each show their own card with zones, project reach, kept records and **Manage**, plus a **Connect DNS** button in the section header when adding another provider.
  - `DnsProviderSheet` supports both Cloudflare and Hetzner: provider-specific token hints, Console links, capability/fix messages (token lacks write access, secondary zone, zone not found, rate-limited), and the **Use connected Hetzner Cloud token** toggle when Hetzner Cloud is connected.
- **Automatic provider selection, with disambiguation only on overlap:**
  - Adding a domain (app, website, catalog install), **Serve from every server**, **Traffic path** and wildcard certificates pick the zone's provider automatically from connected zones, showing no provider picker when only one provider holds the zone.
  - When two connected providers hold the same zone, `CheckDomain` returns `CLOUDFLARE_NAME_AMBIGUOUS_PROVIDER` with the matching providers, and `PlanFleetDomain` refuses without `dns_provider` set. The panel asks the operator which provider to use before checking records or reviewing the plan.
- **Naming the provider and Cloudflare-only features:**
  - Traffic path, Domains list (`Published` cell and side panels), Fleet serving summary, and Add-domain states name the active provider (`Cloudflare` or `Hetzner`).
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

## Alternatives considered

- **Legacy `dns.hetzner.com` API:** Retired in May 2026; unusable for new or migrated zones.
- **Separate `hetzner_records` store table:** Would duplicate schema, indexes, drift checks, fleet record keeper queries, and Traffic path reads for every future DNS provider. Reusing `cloudflare_records` with provider-scoped indexes keeps one code path and leaves existing Cloudflare rows untouched.
- **Always requiring a separate token for Hetzner DNS:** Forces operators who already connected their Hetzner Cloud project to paste and rotate the same token in two places. Supporting `use_cloud_project` for the common single-project case while still accepting an explicit token for dedicated DNS projects serves both workflows cleanly.
- **Third-party `hcloud-go` or `libdns` dependency:** Adding a full SDK for 6 JSON endpoints adds dependency weight and upgrade maintenance for no benefit; `internal/control/provision/hetzner.go` already talks directly to `api.hetzner.cloud/v1` with Go's standard HTTP client and `netguard`.

## Consequences

- Operators with zones on Hetzner DNS get full managed fleet `A`/`AAAA` records (60 s TTL, unhealthy server withdrawal within ~20 s, last-record protection), DNS-01 certificates and wildcards, domain publishing, and Hetzner load balancer / floating IP entry cutover.
- Existing Cloudflare connections, tunnels, SSL mode controls, records and tests keep working unchanged.
- Adding a third DNS provider requires implementing `dnsproviders.RecordAPI`, registering its kind and factory, and adding its display name and token link in the panel.
- The agent build links nothing new: all DNS provider code remains in control-plane packages.
