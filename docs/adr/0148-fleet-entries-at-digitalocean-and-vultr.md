# 0148. Fleet entries at DigitalOcean and Vultr

- Status: Proposed
- Date: 2026-12-21
- Amends [ADR 0125](0125-hetzner-provisioning-and-fleet-entry.md) (fleet entries at two more providers) and [ADR 0146](0146-servers-at-digitalocean-and-vultr.md) section 6, which deferred them here.
- Builds on [ADR 0143](0143-fleet-domains-at-any-dns-provider.md) and [ADR 0147](0147-a-serving-replacement-before-a-server-leaves.md), whose principle this record keeps: refuse, don't orchestrate, and uncertainty refuses.

## Context

ADR 0125 lets a fleet domain use a Hetzner load balancer or floating IPv4 address as its entry. ADR 0146 added servers at DigitalOcean and Vultr and left their entries to this record, for three reasons: the shapes differ, entries reach into DNS and ingress, and DigitalOcean DNS is a guarded provider whose cloud entries ADR 0143 refuses.

What main has at `be322fbad`:

- **One entry interface, Hetzner's.** `provision.Provider` (`internal/control/provision/provider.go`) has `CreateEntry`, `Entry`, `FindEntry`, `SetTarget` and `DeleteEntry`, by `int64` IDs. `PlanEntry` (`entry.go`) refuses any provider but Hetzner.
- **Targets.** `cloudEntryRoutes.Targets` (`internal/control/cloud.go`) gives the provisioned servers that serve every route of the domain, in the entry's `pool`, not cordoned, draining or being removed, and, for a floating address, in the entry's location. Each target's health is the record keeper's `IPv4Standing`, which ADR 0147 calls sticky.
- **Moving a floating address.** `syncTargets` keeps the current healthy holder, and otherwise assigns the address to another healthy target by server ID. If no target is healthy it keeps the current assignment and raises the entry's health alert (`system/cloud-entry-targets`).
- **DNS.** `EntryDNSCheck` needs the domain's direct records unproxied, managed by Dockwell and in one zone at Cloudflare or Hetzner DNS (`entryRows`, `publish/cloud.go`). A guarded provider refuses a cloud entry (`publish/guarded.go:378`).
- **Route changes.** `checkEntryRoute` refuses any change of a route's servers on a domain with an entry, except a server's removal.
- **The guard** (ADR 0147, on `t3/0147-guard`). `fleetguard.Entry` carries `IPv4`, `IPv6`, `Eligible`, `Pool` and `Known`. An entry's family is proven by an eligible target that survives the change, judged with the change's cordons and pool labels. `Known` false proves nothing.
- **Receipts** (ADR 0146). `cloud_assets` has `provider`, `provider_key`, `provider_claim`, `attempted_at` and a `version`. The unique claim index (`0096_cloud_providers.sql`) covers only `kind = 'cloud.server'`. Restores hold provider deletes until **Resume provider work** (`heldAfterRestore`).

### What the providers say

Read on 2026-12-21 from each provider's own documentation. Each client reads it again when it's built, and its fake pins what it assumes.

**DigitalOcean**, from its OpenAPI source (`github.com/digitalocean/openapi`, `specification/resources/`) and `docs.digitalocean.com`:

- **Reserved IPs.**
  - **Create:** `POST /v2/reserved_ips` takes either `droplet_id` or `region` (`reserved_ip_create.yml`). It answers `202`. With a `droplet_id`, "the response's `links` object will contain links to both the Droplet and the assignment action" (`reserved_ip_created.yml`).
  - **Model:** `ip`, which "also serves as its identifier"; `region`; `droplet`, the assigned Droplet or null; and `locked`, "whether or not the reserved IP has pending actions preventing new ones from being submitted" (`reserved_ip.yml`). It has no name, tag or label.
  - **Actions:** `POST /v2/reserved_ips/{ip}/actions` with `type` `assign` (and `droplet_id`) or `unassign` answers `201` with an action (`reservedIPsActions_post.yml`). An action's `status` is `in-progress`, `completed` or `errored` (`actions/models/action.yml`).
  - **Delete:** `DELETE /v2/reserved_ips/{ip}` answers `204`.
  - **Scopes:** `reserved_ip:create`, `reserved_ip:read`, `reserved_ip:update` and `reserved_ip:delete`, one per operation. Reading the assigned Droplet in the answer needs `droplet:read`.
  - **Limits** (Reserved IPs, Limits): "You cannot assign a reserved IP to more than one Droplet at a time." "Droplets cannot have more than one reserved IP address or BYOIP address assigned to them at a time." "A Droplet must have an anchor IP before you can assign a reserved IPv4 to it." Three per account by default.
  - **Region:** reserved IPs move traffic "between any of your Droplets within the same datacenter" (Features).
  - **Price** (Pricing, last verified 10 Dec 2026): free while assigned to a Droplet; reserved IPv4 costs "$5.00 per month ($0.01 per hour) when reserved but not assigned to a Droplet".
- **Load balancers.**
  - **Create:** `POST /v2/load_balancers` answers `202`. Droplets are given by `droplet_ids` or by `tag`, which also adds "Droplets … automatically … as they are tagged" (`loadBalancers_create.yml`).
  - **Model:** `id` (UUID), `name`, `status` (`new`, `active`, `errored`), `network_stack` (`IPV4`, `DUALSTACK`), `enable_proxy_protocol`, forwarding rules with `tls_passthrough`, and a health check of `http`, `https` or `tcp` (`load_balancer_base.yml`). It has no tags. The answer lists no per-Droplet health.
  - **Members:** added and removed by `POST` and `DELETE /v2/load_balancers/{id}/droplets`, each `204`.
  - **Backend addresses** (Features): it sends traffic "using dynamic backend IP addresses", which "may change at any time and should not be used to configure firewalls". It connects over the VPC.
  - **PROXY protocol** (Limits): version 1, "only available on HTTP regional load balancers". With SSL passthrough, "load balancers do not support headers that preserve client information".
  - **Price** (Pricing): $12.00 a month per node for regional HTTP and $15.00 for network, prorated by the hour, with no cap stated. The API gives no price.

**Vultr.** `www.vultr.com/api/` refused an automated read (403), as ADR 0146 found. The API was read from the reference Vultr generates its own Python client from (`github.com/vultr/vultr-python-client`, `openapi-client/docs`, API version 2.0) and the rest from `docs.vultr.com`:

- **Reserved IPs.**
  - **Create:** `POST /reserved-ips` takes `region`, `ip_type` (`v4`, `v6`) and an optional `label`, and answers `201` with the reserved IP.
  - **Model:** `id`, `region`, `ip_type`, `subnet`, `subnet_size`, `label` and `instance_id` (`ReservedIp.md`). The label can be changed later (`PATCH /reserved-ips/{id}`).
  - **Attach and detach:** `POST /reserved-ips/{id}/attach` (with `instance_id`) and `POST /reserved-ips/{id}/detach` answer `204`, with no action to follow.
  - **Delete:** `DELETE /reserved-ips/{id}` answers `204`.
  - **Limits:** "you can only attach a reserved IP to one instance at a time" (FAQ), and only "to an instance in the same location" (Cloud Compute, reserved IPs). Attaching "enables a new public network address on the instance's main network interface" (Attachment).
  - **Price:** "reserved IPs are not free and cost $3 per month" (FAQ). The API gives no price.
- **Load balancers.**
  - **Create:** `POST /load-balancers` answers `202`. Its `status` lists only `active`, and `instances` is replaced whole by `PATCH /load-balancers/{id}` (`LoadBalancerApi.md`, `Loadbalancer.md`). It takes `proxy_protocol`, a health check (`HTTPS`, `HTTP`, `TCP`) and a `label`.
  - **Health:** the answer lists no per-instance health.
  - **Region:** "The load balancer must be in the same location as the cloud servers you connect to it" (Feature reference).
  - **Not stated:** which addresses backends see connections from.

## Decision

### 1. Scope: reserved IPv4 addresses, DigitalOcean first

| Kind | Decision | Why |
| --- | --- | --- |
| DigitalOcean reserved IPv4 | **Slice 1** | One holder at a time in one datacenter, as Hetzner's floating IP. Async actions with documented states, and a create that assigns in one request, so it's never billed unassigned. No provider health check to disagree with Dockwell's looks. Visitors' addresses arrive as they are, so there's no PROXY trust to configure |
| Vultr reserved IPv4 | **Slice 2** | The same shape. Attach and detach are synchronous `204`s with nothing to follow, so the result is read back |
| DigitalOcean load balancer | **Left out** | Backends see "dynamic backend IP addresses" that "may change at any time", over the VPC. ADR 0125 trusts PROXY headers from the entry's own addresses only, so here it would have to trust the account's whole VPC range, which every Droplet in the region shares (ADR 0146 doesn't use the VPC). Without PROXY, visitors' addresses are lost under TLS passthrough. The answer gives no per-Droplet health to compare with Dockwell's looks |
| Vultr load balancer | **Left out** | The source addresses backends see aren't documented. `status` documents only `active`, so a create in progress can't be told from one that failed. `instances` is replaced whole, so two writers race. There's no per-instance health and no API price |
| Reserved IPv6, at either | **Left out** | As with Hetzner's floating IPv4, IPv6 visitors keep their direct `AAAA` records. DigitalOcean says a reserved IPv6 can't be deleted while it's assigned, and neither provider documents the host setup for IPv6. A later record can add it |

`PlanFleetEntry` keeps refusing a load balancer at either provider: "Only Hetzner load balancers can be a fleet entry. Use a reserved IP at DigitalOcean, or keep example.com's servers' own records."

### 2. Shape: a single-target entry

A reserved IP maps onto ADR 0125's floating entry:

- **Address and family.** One public IPv4 address, the entry's IPv4 family. The domain's `AAAA` records stay direct and follow the fleet health checks.
- **Eligible targets.** These are `Targets` as main computes them for a floating address, with three tightenings:
  - the server's receipt is at the entry's provider, under the same connection's account (ADR 0146's binding);
  - the receipt holds a claim, so Dockwell made the server from a create answer;
  - its `location` is the reserved IP's region.

  A server that joined by ticket is never a target, as at Hetzner.
- **Holder.** One target at a time holds the address, recorded as the asset's `configured`. Assigned means:
  - at **DigitalOcean**, the action Dockwell sent is `completed` and a read gives `droplet.id` as the holder, with `locked` false;
  - at **Vultr**, a read after the `204` gives the holder's ID as `instance_id`.

  An answer of any other kind isn't taken as proof of anything: the address is read back, and the read decides.
- **On the server.** At **Vultr** the agent installs the address as an IPv4 host address, as ADR 0125 does for Hetzner (`ConfigureCloudEntry` with the address), since Vultr doesn't say whether the system sees it without that. At **DigitalOcean** the agent installs nothing: traffic arrives through the Droplet's anchor IP. DigitalOcean's pages don't say what destination the Droplet sees, so the HTTPS look decides (section 6).
- **No PROXY settings.** Visitors connect to the holder itself, so `ConfigureCloudEntry` gets no proxy sources.
- **Health.** Neither provider checks a reserved IP's holder. Dockwell's looks are the only judge.

**Moving the address** has two causes, kept apart as ADR 0147 keeps them:

- **Failover is the keeper's.** The holder fails, which is ADR 0120's three bad looks, or the server goes offline. The entry's keeper then moves the address to another eligible target, and that's not a change the guard sees (ADR 0147 section 4, "an entry's targets").
  - It moves only to a target that ADR 0147 proves: two healthy looks within `ProvenFor`, and a verified upstream for each route, from a fresh status. The sticky `IPv4Standing` isn't enough.
  - With no proven target it keeps the address where it is and raises the entry's health alert, as main does.
- **A change that takes the holder away is the guard's.** This covers a drain, a cordon, a removal and a `pool` relabel. The guard judges it as section 4 says. Once it commits, the keeper moves the address on its next pass.
- **A compromised holder loses the address at once,** as ADR 0125's compromised targets leave the entry on revocation. The address is unassigned or detached without waiting for a proven target, and the keeper then assigns it to one if there is one. ADR 0147 never refuses that removal, and its plan states the outage.
- **Every move is unassign, then assign.** DigitalOcean doesn't say whether `assign` moves an assigned address or is refused, and Vultr doesn't say whether `attach` does. So both clients first unassign or detach, read it back unassigned, then assign or attach and read it back on the target. IPv4 visitors get no answer in between, and the plan says so.

### 3. Receipts and ownership

ADR 0146's rules hold for an entry, with an entry's own claim:

- **A receipt before the request.** The asset is recorded `creating`, with `attempted_at` and a marker, before the create is sent.
  - **DigitalOcean** creates with `droplet_id` set to the first holder, so the address is never reserved and unassigned. It has nowhere to put the marker.
  - **Vultr** creates with the marker as `label`, then attaches.
- **Only the create answer's own ID lets Dockwell act.** The ID is DigitalOcean's `ip` and Vultr's `id`. It's saved as `provider_key` and `provider_claim` before anything else runs. Migration `0097_cloud_entry_claims.sql` adds the same unique index for `kind = 'cloud.entry'` that 0096 has for servers, so no two entries claim one address. Hetzner's entries keep `provider_id` and no claim.
- **Nothing else makes an address Dockwell's.** A label, an address that happens to be on a recorded server, or a reserved IP in the right region never does.
  - At DigitalOcean an address can be deleted outside Dockwell and the same one reserved again in that account. It would then read as Dockwell's, as a record put back by hand does at a provider without record IDs (ADR 0143). The plan states the gap once, in Alternatives.
- **A create whose answer is lost** goes `unsure`, is never sent again, and is listed for an admin with its candidates, as ADR 0146 section 4 has it:
  - at **DigitalOcean**, any reserved IP assigned to the Droplet the create named. A Droplet holds at most one, so there's at most one candidate;
  - at **Vultr**, any reserved IP in the region with the marker as its label.

  Candidates are quarantined, never adopted or deleted on Dockwell's own. `PlanResolveCloudCreate` resolves them by ID, with a passkey, and `CONDITION_CLOUD_NEEDS_REVIEW` fires after an hour.
- **Before every write, a fresh read, at the receipt's version.** Each assign, unassign, detach or delete reads the address by its recorded ID first, with the receipt pinned (`stillAt`). It goes ahead only if:
  - the address isn't `locked`;
  - it's assigned to nothing, or to a server whose receipt Dockwell claims;
  - at Vultr, the label is still the marker.

  Otherwise nothing is written. The entry is unsettled, with its reason (section 6): "example.com's reserved IP at DigitalOcean is assigned to a Droplet Dockwell didn't make, so Dockwell won't move it. Assign it back at DigitalOcean, or remove the entry."
- **Versioned receipts and retirement.** An entry's receipt is versioned as a server's. ADR 0146's retirement under a revoked token closes it the same way: no write is sent for it, and it stays shown until a token that's proven to reach the account answers that the address is gone.
- **The binding grows.** A rotated token or key must read every reserved IP Dockwell recorded, by ID, as well as every server. At Vultr a recorded reserved IP binds the account as a recorded instance does.
- **The restore hold covers every entry write.** After a control-plane restore, Dockwell sends no create, assign, unassign, attach, detach or delete at either provider until an install admin chooses **Resume provider work**. That includes failover: a restored control plane keeps the address where it is rather than race the one it came from. Integrations lists the held entries with the servers.

**Removal**, from Traffic path or as part of removing the last eligible server, is ADR 0125's order:

1. restore healthy direct records;
2. wait 60 s for cached lookups;
3. unassign or detach, read back;
4. delete by the recorded ID, after the fresh read above.

A Droplet or instance that holds an entry's address is never deleted at its provider until the address has moved off it or been unassigned. Neither provider documents what happens to an assigned reserved IP when its server is deleted.

### 4. The guard

ADR 0147's entry proof applies unchanged: the entry's family is proven when an eligible target that survives the change has fresh evidence and a verified upstream for each route. It's judged on the after-state, with the change's cordons and labels. `fleetguard.Entry` gains four keys:

- **`Provider`**, for the words: "its reserved IP at DigitalOcean".
- **`Location`**, the reserved IP's region. A target counts only in that region. The guard reads it from the server's receipt, which no label edit changes, so relabelling `region` neither adds nor removes a target.
- **`Holder`**, the server that holds the address now, or empty. When the change leaves the holder ineligible and another eligible target is proven, the change passes, and the plan says what happens: "The reserved IP moves from web-2 to web-3 as this applies. IPv4 visitors get no answer until DigitalOcean finishes the move." With no proven target, it's ADR 0147's refusal, naming the entry.
- **`Settled`**: false while a move or create is in flight, the last read failed or is older than `ProvenFor`, the address is `locked`, the read-back disagrees with `configured`, or the receipt is `unsure`, `cleanup` or retired. An unsettled entry is `Known` false. Its family stays protected and unproven, so a change the guard looks at on that domain needs **Stop serving anyway**: "Dockwell can't tell which server holds example.com's reserved IP at Vultr, so it can't show this change leaves it a server."

**The labels a change leaves** are those ADR 0147 already reads: `pool` (a server relabelled out of the entry's pool leaves its targets), cordon, drain, and removal pending. `checkEntryRoute` keeps refusing any other change of a route's servers on a domain with an entry, at any provider, with its words naming the provider.

**Uncertainty first.** The guard reads the address at its provider live at plan, and again before commit, beside ADR 0147's leased reads of the domain's records. A provider that doesn't answer, answers with something undocumented, or is held after a restore makes the entry unsettled.

### 5. DNS

- **The entry's address is published only through Cloudflare or Hetzner DNS,** in the domain's one managed zone, as for Hetzner's entries. `EntryDNSCheck` and `entryRows` are unchanged, and so is the cutover after the HTTPS look through the address passes.
- **DigitalOcean DNS keeps refusing a cloud entry,** as ADR 0143 decided for every guarded provider, and its words now name the provider's own entry: "DigitalOcean DNS can't hold a cloud entry's records for example.com. Its reserved IP can't be published there. Publish example.com through Hetzner DNS or Cloudflare to use one." Lifting that refusal needs ADR 0143's guarded interface to carry an entry's record, which is ADR 0143's hardening issue, not this record.
- **Records you keep and records Dockwell doesn't keep** can't take an entry, as on main.

### 6. Failure and money

- **A partial create.**
  - **DigitalOcean:** the create answered, but its assign action `errored`. The address may exist unassigned, billed $5.00 a month, so the read by recorded `ip` decides: unassigned, it's deleted as setup cleanup.
  - **Vultr:** the create answered and the attach failed. The address exists and is billed, so it's deleted by recorded `id` after the label read.
  - In both, a cleanup that can't finish leaves the receipt in `cleanup` with **Review deletion** and the alert.
- **Async actions.** A DigitalOcean action is followed to `completed` or `errored` within `operationTimeout` (2 minutes). An `errored` action, or one still `in-progress`, leaves the entry unsettled, and the address is read again on each keeper pass.
- **An assignment that never settles.** Twenty minutes unsettled fires the entry's health alert, with the reason, and **Check again**, which reads the address and clears the state if it agrees with `configured`. The keeper sends no new move while it's unsettled.
- **The HTTPS look through the address.** The create's last step, and every move, ends with the control plane's look at the reserved IP with the domain's name. Two healthy looks complete it. Until then the entry is unsettled. A create whose look never passes is cleaned up, as main's Hetzner create is: "The reserved IP at DigitalOcean didn't serve example.com over HTTPS, so Dockwell deleted it."
- **The provider's health and Dockwell's.** A reserved IP has no provider health check, so they can't disagree. That's a reason load balancers wait.
- **Money.** Neither API gives a reserved IP's price, so the clients carry the pages' figures with the date they were read, and a test pins them. The plan names them as listed prices, never as a cap:
  - **DigitalOcean:** "DigitalOcean lists a reserved IP as free while it's assigned to a Droplet, and $5.00 a month while it isn't. It's billed until Dockwell deletes it."
  - **Vultr:** "Vultr lists a reserved IP at $3 a month. It's billed until Dockwell deletes it."

### 7. What a person sees

Within `design/system/README.md`'s text budget:

- **Traffic path's entry card** offers **Add a reserved IP** at each provider where at least two eligible servers share a region and pool. The defaults are the region and pool with the most eligible servers. The sheet has the region, pool and the price line, with one line of help at most.
- **The plan sheet** has the price line and one note: "IPv4 visitors reach one server through the reserved IP. IPv6 visitors keep their direct records. Moving it to another server interrupts IPv4 connections."
- **The entry row** states the holder: "203.0.113.10 on web-2". While moving: "Moving to web-3". Unsettled, as a callout with a title and one sentence: "Not settled at DigitalOcean" and "Dockwell can't tell which server holds 203.0.113.10.", with **Check again**.
- **Servers** lists an entry's unresolved create or cleanup beside the servers' (ADR 0146), with **Review** or **Review deletion**.
- **Refusals** are ADR 0147's and section 4's words. The removal sheet keeps **Stop serving anyway** and **Add server**.

### 8. Numbers

Fields added to existing messages take 830 to 839. They're free on main at `be322fbad` and on every open `t3/` branch; 820 to 827 are ADR 0147's on `t3/0147-guard`.

- `change.proto`: `PlanFleetEntryRequest.provider` 830, where empty is Hetzner, as every client sends now.
- `domain.proto`: `CloudTrafficEntry.holder` 830 (server ID) and `CloudTrafficEntry.unsettled_reason` 831 (the reason's words, empty when settled).
- `server.proto`: `UnresolvedCloudCreate.domain` 830, the fleet domain of an entry's create, empty for a server's; `CloudCandidate.holder` 831, the server a candidate address is assigned to.
- `fleetguard.Entry` gains `Provider`, `Location`, `Holder` and `Settled`, in Go only.
- No new RPC, message, enum value or alert condition. `system/cloud-entry-targets` carries the unsettled reason, and `CONDITION_CLOUD_NEEDS_REVIEW` (810) the unresolved create and cleanup.
- **Migration** `0097_cloud_entry_claims.sql`: the unique index on `(provider, provider_claim)` for `kind = 'cloud.entry'`. It's next after main's 0096, no open branch holds 0097, and it takes main's next number if main moves first.
- **Scopes:** ADR 0146's DigitalOcean list gains `reserved_ip:create`, `reserved_ip:read`, `reserved_ip:update` and `reserved_ip:delete`. The check proves `reserved_ip:read` with `GET /v2/reserved_ips?per_page=1` and shows the three writes as **Not checked**. A token without `reserved_ip:read` can still create servers, and Traffic path offers it no entry.
- **Roles:** unchanged. Planning an entry is an install admin's with a passkey, as `PlanFleetEntry` is.

### 9. Slices

Each ships on its own, in this order, after ADR 0147's slice 1, as both read `fleetguard.Entry`.

**1. DigitalOcean reserved IPv4.**

- **Scope:**
  - `provision.Addresses`, a string-ID interface beside `Servers`: `CreateAddress`, `Address`, `FindAddresses`, `Assign`, `Unassign`, `DeleteAddress` and `Wait`. Hetzner's `Provider` keeps its entries unchanged;
  - DigitalOcean's client for it;
  - entry receipts, migration 0097, and resolving a lost create;
  - targets by provider, account and region;
  - the keeper's failover on ADR 0147's proof;
  - the guard's four keys;
  - the DNS refusal's words;
  - the panel's card, sheet, row and review rows;
  - the scopes and the check.
- **Tests** (an `httptest` DigitalOcean that keeps every request):
  - **Creating:** a create assigned in one request, its action followed, the `ip` saved first; an action `errored` with the address left unassigned, then deleted by recorded `ip`; an answer lost, with the Droplet's one reserved IP quarantined and never adopted, the create not sent again;
  - **Moving:**
    - a move as unassign, read back, assign, read back, then two looks;
    - an address found assigned to a Droplet Dockwell didn't make, or `locked`: nothing written, unsettled, the alert at twenty minutes;
    - failover only to a proven target, never on a sticky standing;
    - no proven target: the address kept and the alert raised;
  - **The guard:** a drain of the holder passing with a proven target and the move line, and refused without one; an unsettled entry refused, and passed with the outage accepted; a `pool` relabel of the holder judged; a `region` label edit changing nothing;
  - **Removal and holds:**
    - removal in ADR 0125's order;
    - a Droplet that holds the address not deleted until the address is off it;
    - no write after a restore until resumed, failover included;
  - **Tokens:** a rotated token that can't read a recorded address, refused;
  - **DNS:** a DigitalOcean DNS domain refused with its words;
  - **Prices:** the pinned price lines;
  - **Kept as main:** Hetzner's entry requests byte for byte unchanged;
  - **Migration:** on a populated database on SQLite and Postgres, a restored bundle on SQLite and a restored `pg_dump` on Postgres, as ADR 0146's.
- **e2e:** `web/e2e/digitalocean-flow.ts` gains adding a reserved IP, its row and holder, an unsettled entry with **Check again**, and a drain refused for it, desktop and phone.

**2. Vultr reserved IPv4.**

- **Scope:** the Vultr client on `Addresses`, with the label as marker, attach and detach read back, the agent installing the address, and the binding by recorded addresses.
- **Tests:**
  - the same cases as DigitalOcean;
  - a `204` whose read-back shows another instance or none: unsettled, never taken as attached;
  - a changed label refusing every write;
  - a key binding by a recorded reserved IP alone;
  - an attach that's never retried blind.
- **e2e:** `web/e2e/vultr-flow.ts` gains the same.

No slice changes the agent build's packages, adds a module or moves `make budgets`: the agent already installs a floating address.

### Out of scope, and where it goes

- **Load balancers at DigitalOcean and Vultr:** a later record, once their backend source addresses are documented or measured on a test account, with per-target health to compare.
- **Reserved IPv6:** a later record, with its host setup.
- **Entries published through DigitalOcean DNS or any guarded provider:** after ADR 0143's hardening issue.
- **Moving an address in one step,** if a provider documents that assigning moves it.
- **Hetzner's entries on `Addresses`,** and Hetzner's flow to ADR 0146's ownership rule: unchanged here.

### Open questions: what the docs left unknown

Each is treated as uncertainty, which refuses.

- **What a DigitalOcean Droplet receives** for its reserved IP (the anchor IP or the address itself). The HTTPS look decides.
- **Whether a Vultr instance needs the address configured** after attaching. The agent installs it, and the look decides.
- **Whether `assign` or `attach` moves an address** that's assigned elsewhere. Every move unassigns first.
- **How long an assignment takes** at either provider. DigitalOcean says "instantly" only of reserved IPv6.
- **What happens to an assigned reserved IP when its server is deleted.** No server holding one is deleted.
- **Whether DigitalOcean deletes an assigned reserved IPv4.** It's unassigned first.
- **Whether Vultr's attach is complete when it answers `204`.** It's read back.
- **Vultr's billing for a reserved IP,** whether hourly, and whether attached and detached cost the same. The plan states the $3 a month Vultr lists.
- **The backend source addresses** of both providers' load balancers, and their per-target health. These are why load balancers wait.

## Alternatives considered

- **All four kinds at once.** Load balancers bring PROXY trust that can't be bound to the entry's addresses at DigitalOcean, and states that can't be read at Vultr. A smaller scope that's correct comes first.
- **A DigitalOcean load balancer without PROXY.** Every visitor would appear to come from the load balancer, which breaks rate limits, logs and allowlists, with no warning at the app.
- **Trusting PROXY from DigitalOcean's VPC range.** Every Droplet in the region shares the default VPC, so any of them could claim any visitor address.
- **DigitalOcean's network load balancer,** which keeps visitors' addresses without NAT. Its host setup for Droplets and its IPv6 aren't documented in what was read.
- **Creating a DigitalOcean reserved IP to the region, then assigning it.** It would bill unassigned between the two, and a lost answer would leave every unassigned address in the region a candidate. Creating with `droplet_id` narrows a lost create to one candidate.
- **Assigning straight to the new holder.** Neither provider says that moves an assigned address. Unassign first costs a moment's gap and never acts on a guess.
- **Moving the address on the keeper's sticky standing,** as main does at Hetzner. A move should go only to a server shown to serve, as ADR 0147 proves one.
- **Letting the guard move the address before the change commits.** That's orchestration, which ADR 0147 cut. The guard proves a target exists, and the keeper moves after the commit.
- **Taking an address on a recorded server as Dockwell's,** as a lost create's proof. Anyone with the token can assign one there.
- **Publishing through DigitalOcean DNS now.** ADR 0143 refuses cloud entries on guarded providers until main's entry write paths are hardened.
- **A live price.** Neither API gives one. A pinned figure with its date is shown as the provider's listed price, never a cap.

## Consequences

- A fleet domain whose servers Dockwell made at DigitalOcean, and later Vultr, can take a reserved IPv4 address as its entry, published through Cloudflare or Hetzner DNS.
- Only the create answer's ID lets Dockwell act on an address. Every write follows a fresh read, and nothing is moved, unassigned or deleted that reads otherwise.
- Failover moves the address only to a server ADR 0147 proves. A change that takes the holder is the guard's, and an entry Dockwell can't read refuses until the person accepts the outage.
- A move costs a moment without IPv4, and the plan says so.
- Load balancers at both providers, reserved IPv6, and entries on DigitalOcean DNS stay out, each with its reason.
- One migration. No new RPC, alert condition or agent change.
