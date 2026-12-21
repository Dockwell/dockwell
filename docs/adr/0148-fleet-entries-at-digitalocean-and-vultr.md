# 0148. Fleet entries at DigitalOcean and Vultr

- Status: Proposed
- Date: 2026-12-21
- Revised: 2026-12-21, after review round 1, by the lead's decisions. The keeper reads where the address is and acts on that alone, each tick, with nothing remembered between ticks. At DigitalOcean a move is a direct reassignment, which DigitalOcean documents. An address found unassigned is a state the keeper fills. A target must have room for the address, which the guard checks. A lost create also searches the region's unassigned addresses. Retiring an entry at its provider is apart from clearing its servers. An address that disappears, or moves without Dockwell moving it, waits for a review. Vultr waits for a documented sign that an address is detached. The findings and their answers are in Review, at the end.
- Amends [ADR 0125](0125-hetzner-provisioning-and-fleet-entry.md) (fleet entries at two more providers) and [ADR 0146](0146-servers-at-digitalocean-and-vultr.md) section 6, which deferred them here.
- Builds on [ADR 0143](0143-fleet-domains-at-any-dns-provider.md) and [ADR 0147](0147-a-serving-replacement-before-a-server-leaves.md), whose principle this record keeps: refuse, don't orchestrate, and uncertainty refuses.

## Context

ADR 0125 lets a fleet domain use a Hetzner load balancer or floating IPv4 address as its entry. ADR 0146 added servers at DigitalOcean and Vultr and left their entries to this record, for three reasons: the shapes differ, entries reach into DNS and ingress, and DigitalOcean DNS is a guarded provider whose cloud entries ADR 0143 refuses.

What main has at `be322fbad`:

- **One entry interface, Hetzner's.** `provision.Provider` (`internal/control/provision/provider.go`) has `CreateEntry`, `Entry`, `FindEntry`, `SetTarget` and `DeleteEntry`, by `int64` IDs. `PlanEntry` (`entry.go`) refuses any provider but Hetzner.
- **The entry's kind is `fleet.entry`** (`internal/resource/cloud/cloud.go:21`), and its receipts are `cloud_assets` rows of that kind.
- **Targets.** `cloudEntryRoutes.Targets` (`internal/control/cloud.go`) gives the provisioned servers that serve every route of the domain, in the entry's `pool`, not cordoned, draining or being removed, and, for a floating address, in the entry's location. Each target's health is the record keeper's `IPv4Standing`, which ADR 0147 calls sticky.
- **Moving a floating address.** `syncTargets` keeps the current healthy holder, and otherwise assigns the address to another healthy target by server ID. If no target is healthy it keeps the current assignment and raises the entry's health alert (`system/cloud-entry-targets`).
- **Retired entries are forgotten.** `reconcileEntries` (`entry.go:685-695`) forgets every entry receipt in `retired` once it has cleared the agents' settings. For Hetzner, `retired` means the provider deleted it.
- **The disconnect check reads servers only.** `checkProjectCommitAt` (`accounts.go:285`) refuses a disconnect while a server receipt is open, and doesn't read entry receipts.
- **DNS.** `EntryDNSCheck` needs the domain's direct records unproxied, managed by Dockwell and in one zone at Cloudflare or Hetzner DNS (`entryRows`, `publish/cloud.go`). A guarded provider refuses a cloud entry (`publish/guarded.go:378`).
- **Route changes.** `checkEntryRoute` refuses any change of a route's servers on a domain with an entry, except a server's removal.
- **The guard** (ADR 0147, on `t3/0147-guard`). `fleetguard.Entry` carries `IPv4`, `IPv6`, `Eligible`, `Pool` and `Known`. An entry's family is proven by an eligible target that survives the change, judged with the change's cordons and pool labels. `Known` false proves nothing.
- **Receipts** (ADR 0146). `cloud_assets` has `provider`, `provider_key`, `provider_claim`, `attempted_at` and a `version`. The unique claim index (`0096_cloud_providers.sql`) covers only `kind = 'cloud.server'`. Restores hold provider deletes until **Resume provider work** (`heldAfterRestore`).

### What the providers say

Read on 2026-12-21 from each provider's own documentation. Each client reads it again when it's built, and its fake pins what it assumes.

**DigitalOcean**, from its OpenAPI source (`github.com/digitalocean/openapi`, `specification/resources/`) and `docs.digitalocean.com`:

- **Reserved IPs.**
  - **Create:** `POST /v2/reserved_ips` takes either `droplet_id` or `region` (`reserved_ip_create.yml`). It answers `202`. With a `droplet_id`, "the response's `links` object will contain links to both the Droplet and the assignment action" (`reserved_ip_created.yml`).
  - **Model:** `ip`, which "also serves as its identifier"; `region`; `droplet`, the assigned Droplet, which is null when the address isn't assigned ("If it is not assigned, the value will be null"); and `locked`, "whether or not the reserved IP has pending actions preventing new ones from being submitted" (`reserved_ip.yml`). It has no name, tag, label or creation time, so nothing tells a recreated address from the original.
  - **List:** `GET /v2/reserved_ips` lists them all, sortable by `droplet_id` (`reservedIPs_list.yml`, `parameters.yml`).
  - **Actions:** `POST /v2/reserved_ips/{ip}/actions` with `type` `assign` (and `droplet_id`) or `unassign` answers `201` with an action (`reservedIPsActions_post.yml`). An action's `status` is `in-progress`, `completed` or `errored` (`actions/models/action.yml`).
  - **Reassigning:** "You can reassign a reserved IP to point it at a different Droplet", through the same `assign` action, and "only … to Droplets in the same datacenter" (Reserved IPs, How to modify). The page states no timing.
  - **Delete:** `DELETE /v2/reserved_ips/{ip}` answers `204`.
  - **Scopes:** `reserved_ip:create`, `reserved_ip:read`, `reserved_ip:update` and `reserved_ip:delete`, one per operation. Reading the assigned Droplet in the answer needs `droplet:read`.
  - **Limits** (Reserved IPs, Limits):
    - "You cannot assign a reserved IP to more than one Droplet at a time."
    - "Droplets cannot have more than one reserved IP address or BYOIP address assigned to them at a time."
    - "A Droplet must have an anchor IP before you can assign a reserved IPv4 to it."
    - Three per account by default.
  - **BYOIP:** `GET /v2/byoip_prefixes` and `GET /v2/byoip_prefixes/{uuid}/ips` list a prefix's allocations, each with `region` and `resource`, a string whose format isn't defined (`byoip_prefix_resource.yml`), under `byoip_prefix:read`.
  - **Price** (Pricing, last verified 10 Dec 2026): free while assigned to a Droplet. Reserved IPv4 costs "$5.00 per month ($0.01 per hour) when reserved but not assigned to a Droplet", and billing starts only once charges reach $1 per reserved IP.
  - **Reserved IPv6:** each Droplet "require[s] a manual configuration update after the reserved IPv6 address is assigned to it": the address goes on `lo` and the default IPv6 route on `eth0` (How to manually enable). "You cannot delete a currently-assigned reserved IPv6 address" (Limits).
- **Load balancers.**
  - **Create:** `POST /v2/load_balancers` answers `202`. Droplets are given by `droplet_ids` or by `tag`, which also adds "Droplets … automatically … as they are tagged" (`loadBalancers_create.yml`).
  - **Model:** `id` (UUID), `name`, `status` (`new`, `active`, `errored`), `type` (`REGIONAL`, `REGIONAL_NETWORK`, `GLOBAL`), `network_stack` (`IPV4`, `DUALSTACK`), `enable_proxy_protocol`, forwarding rules with `tls_passthrough`, and a health check of `http`, `https` or `tcp` (`load_balancer_base.yml`). It has no tags. The answer lists no per-Droplet health.
  - **Members:** added and removed by `POST` and `DELETE /v2/load_balancers/{id}/droplets`, each `204`.
  - **Regional HTTP load balancers** send traffic "using dynamic backend IP addresses", which "may change at any time and should not be used to configure firewalls", over the VPC. PROXY protocol is version 1, "only available on HTTP regional load balancers". With SSL passthrough, "load balancers do not support headers that preserve client information" (Features, Limits).
  - **Network load balancers** "preserve the client source IP address natively without performing Source Network Address Translation" (Features). Each backend Droplet routes the load balancer's address to itself (`ip route add to local …`), made to persist with Netplan or a systemd unit (How to configure Droplets for network load balancers).
  - **Price** (Pricing): $12.00 a month per node for regional HTTP and $15.00 for network, prorated by the hour, with no cap stated. The API gives no price.

**Vultr.** `www.vultr.com/api/` refused an automated read (403), as ADR 0146 found. The API was read from the reference Vultr publishes with its own generated Python client (`github.com/vultr/vultr-python-client`, `openapi-client/docs`, API version 2.0), which this record takes as Vultr's first-party documentation of fields and responses. The rest is from `docs.vultr.com`:

- **Reserved IPs.**
  - **Create:** `POST /reserved-ips` takes `region`, `ip_type` (`v4`, `v6`) and an optional `label`, and answers `201` with the reserved IP.
  - **Model:** `id`, `region`, `ip_type`, `subnet`, `subnet_size`, `label` and `instance_id` (`ReservedIp.md`). Every field is optional, and the reference doesn't say how a detached address shows `instance_id`. The label can be changed later (`PATCH /reserved-ips/{id}`).
  - **An instance's addresses:** `GET /instances/{id}/ipv4` documents only `main_ip` as a `type` (`InstancesApi.md`).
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

### 1. Scope: reserved IPv4 addresses at DigitalOcean

| Kind | Decision | Why |
| --- | --- | --- |
| DigitalOcean reserved IPv4 | **Slice 1** | One holder at a time in one datacenter, as Hetzner's floating IP. Async actions with documented states, a documented reassignment, and a documented sign of an unassigned address (`droplet` null). A create that assigns in one request, so it's never billed unassigned. No provider health check to disagree with Dockwell's looks. Visitors' addresses arrive as they are, so there's no PROXY trust to configure |
| Vultr reserved IPv4 | **Slice 2, held** | The same shape, but nothing documented says an address is detached: `instance_id` is optional and its detached form undefined. Slice 2 doesn't ship until Vultr documents one (section 9) |
| DigitalOcean regional HTTP load balancer | **Left out** | Backends see "dynamic backend IP addresses" that "may change at any time", over the VPC. ADR 0125 trusts PROXY headers from the entry's own addresses only, so here it would have to trust the account's whole VPC range, which every Droplet in the region shares (ADR 0146 doesn't use the VPC). Without PROXY, visitors' addresses are lost under TLS passthrough. The answer gives no per-Droplet health to compare with Dockwell's looks |
| DigitalOcean network load balancer | **Left out** | It keeps visitors' addresses, and its setup is documented. The work is what waits: the agent would keep a local route for the load balancer's address on every target, kept across reboots, and Dockwell would compare a provider health check it can't read |
| Vultr load balancer | **Left out** | The source addresses backends see aren't documented. `status` documents only `active`, so a create in progress can't be told from one that failed. `instances` is replaced whole, so two writers race. There's no per-instance health and no API price |
| Reserved IPv6, at either | **Left out** | Its setup is documented at DigitalOcean. The work is what waits: the agent would install the address on `lo` and the IPv6 default route on each holder, and every move would unassign before delete, as an assigned IPv6 can't be deleted. As with Hetzner's floating IPv4, IPv6 visitors keep their direct `AAAA` records |

`PlanFleetEntry` keeps refusing everything but Hetzner's two kinds and a DigitalOcean reserved IP: "Only Hetzner load balancers can be a fleet entry. Use a reserved IP at DigitalOcean, or keep example.com's servers' own records."

### 2. Shape: a single-target entry

A reserved IP maps onto ADR 0125's floating entry:

- **Address and family.** One public IPv4 address, the entry's IPv4 family. The domain's `AAAA` records stay direct and follow the fleet health checks.
- **Eligible targets.** These are `Targets` as main computes them for a floating address, with three tightenings:
  - the server's receipt is at the entry's provider, under the same connection's account (ADR 0146's binding);
  - the receipt holds a claim, so Dockwell made the server from a create answer;
  - its `location` is the reserved IP's region.

  A server that joined by ticket is never a target, as at Hetzner.
- **Room for the address.** A Droplet holds one reserved IP or BYOIP address at a time, so a target is **free** for an entry only if it already holds this entry's address, or a fresh read shows it holds nothing:
  - no reserved IP in the account lists it as its `droplet`;
  - no BYOIP allocation in its region could be on it. The allocation's `resource` format isn't defined, so any BYOIP allocation in the region makes every Droplet there not free for anyone. An account with no BYOIP prefix has none.

  Room is read fresh at plan, again before commit, and again just before every assignment. A read that fails leaves the target not free. Two entries never count on one target (section 4).
- **Holder.** The server the address is assigned to is whatever the latest read says: `droplet.id`, with `locked` false. `configured` records that read for display and for clearing agents' settings, never as a target to reach.
- **On the server.** Traffic arrives through the Droplet's anchor IP, so the agent installs nothing and `ConfigureCloudEntry` gets no address or proxy sources. DigitalOcean's pages don't say what destination the Droplet sees, so the HTTPS look decides (section 6).
- **Health.** Neither provider checks a reserved IP's holder. Dockwell's looks are the only judge.

**The keeper acts on the read alone.** On each pass, for each entry, in name order, it reads the address and takes the first row that matches:

| The read shows | The keeper |
| --- | --- |
| Nothing it can trust: the read failed, is undocumented, or the address is `locked` | Writes nothing. After 20 minutes it raises the entry's health alert, with the reason |
| The address missing, or assigned to a Droplet Dockwell didn't make, without Dockwell having moved it | Writes nothing, marks the entry for review, and alerts at once (section 3) |
| A holder that ADR 0147 proves and that's still eligible | Nothing to do |
| A holder that isn't proven or eligible, or no holder at all | Assigns the address to a target that is eligible, free and proven: two healthy looks within `ProvenFor`, and a verified upstream for each route from a fresh status. With none, it writes nothing and alerts |

- **An entry being removed is the removal's.** The keeper passes over an entry whose removal has committed (its spec cleared), as main's keeper reads only `ready` entries, so an address the removal has unassigned isn't filled again.
- **An unassigned address is a state, not a half-done move.** The keeper fills it from what it reads on that pass, as it would any unproven holder. Nothing about an earlier pass carries over, so a crash or a failed action leaves nothing to finish.
- **A confirmed loss of the holder alerts at once.** A read showing no holder, or a holder that can't be proven while no free proven target exists, raises the entry's health alert as critical, immediately: "example.com's reserved IP at DigitalOcean reaches no server. Visitors on IPv4 get no answer." The alert offers **Use servers' own records** (section 3). The 20 minutes is only for a read Dockwell can't trust.
- **A move is one reassignment.** At DigitalOcean the keeper sends `assign` with the new Droplet, as DigitalOcean documents for reassigning, follows the action, and reads the address again. That read, not the action's answer, says where the address is. It never unassigns to move.
- **The keeper moves at most one address per account per pass,** reading room just before, so two entries that want one free target can't both take it. DigitalOcean refuses a second address on a Droplet in any case. The next read decides.
- **Failover is the keeper's, and a change that takes the holder away is the guard's.** As ADR 0147 section 4 has it, failover is not a change the guard sees. A drain, a cordon, a removal or a `pool` relabel of the holder is judged by the guard (section 4). Once the change commits, the keeper reads a holder that's no longer eligible and moves the address on its next pass.
- **A compromised holder loses the address at once,** as ADR 0125's compromised targets leave the entry on revocation. The keeper reassigns it to a free proven target in the same pass, or unassigns it when there's none, so the compromised server receives nothing more. ADR 0147 never refuses that removal, and its plan states the outage.

### 3. Receipts and ownership

ADR 0146's rules hold for an entry, with an entry's own claim:

- **A receipt before the request.** The asset is recorded `creating`, with `attempted_at`, a marker and the first holder, before the create is sent. DigitalOcean creates with `droplet_id` set to the first holder, so the address is never reserved and unassigned. It has nowhere to put the marker.
- **Only the create answer's own ID lets Dockwell act.** The ID is DigitalOcean's `ip`. It's saved as `provider_key` and `provider_claim` before anything else runs.
- **Claims are unique.** Migration `0097_cloud_entry_claims.sql` adds, exactly:

  ```sql
  CREATE UNIQUE INDEX cloud_assets_entry_claim ON cloud_assets (provider, provider_claim)
    WHERE kind = 'fleet.entry' AND provider_claim <> '';
  ```

  Hetzner's entries keep `provider_id` and an empty claim, so they're outside it. A receipt that closes (below) clears its claim and keeps `provider_key` for display.
  - DigitalOcean can give an address it deleted to a later create. A create answer that names an address another receipt claims closes that receipt as gone, in the same transaction: one address can't be reserved twice at once.
- **Nothing else makes an address Dockwell's.** An address that happens to be on a recorded server, or an unassigned one in the right region, never does.
- **A create whose answer is lost** goes `unsure`, is never sent again, and stays open until an admin resolves it. The assign action may have failed after the address was made, so its candidates are every reserved IP the account lists in the region that is either:
  - assigned to the Droplet the create named; or
  - unassigned, and so billed $5.00 a month.

  Candidates are quarantined, never adopted or deleted on Dockwell's own. They're searched again hourly for 24 hours, as ADR 0146's are, and the receipt stays open after that. `PlanResolveCloudCreate`, with a passkey, either deletes the candidates it names, each by its `ip` after a fresh read, or closes the receipt and leaves them, still billed, which the plan says. `CONDITION_CLOUD_NEEDS_REVIEW` fires after an hour.
- **Before every write, a fresh read, at the receipt's version.** Each assign, unassign or delete reads the address by its recorded `ip` first, with the receipt pinned (`stillAt`). It goes ahead only if the address isn't `locked` and is assigned to nothing or to a server whose receipt Dockwell claims. Otherwise nothing is written.
- **An address that disappears or moves unexplained waits for a review.** A read answering `404`, or showing the address on a Droplet Dockwell didn't make, puts the entry in `review`. A recreated address can't be told from the original, so Dockwell never assumes either way. In `review` the keeper writes nothing, the guard counts the entry as unknown, and the alert fires at once. The review offers two plans, each with a passkey:
  - **Use servers' own records** (below). Deleting the address is offered only where the fresh read allows a write. An address that's missing, or on a Droplet Dockwell didn't make, can only be kept;
  - **Check again**, which only reads: if the address is back where a recorded server holds it, the entry leaves `review`.
- **The plan states the remaining risk** when an entry is created: "DigitalOcean gives a reserved IP no name or tag. If it's deleted outside Dockwell and the same address is reserved again in this account, Dockwell can't tell them apart."
- **The binding grows.** A rotated token must read every reserved IP Dockwell recorded, by `ip`, as well as every server.
- **The restore hold covers every entry write.** After a control-plane restore, Dockwell sends no create, assign, unassign or delete until an install admin chooses **Resume provider work**. That includes failover: a restored control plane keeps the address where it is rather than race the one it came from. Integrations lists the held entries with the servers.

**Removing the entry, or using servers' own records.** One plan, `PlanFleetEntry` with `remove`, from Traffic path or from the loss alert. It's an ordinary change, so ADR 0147's guard judges it: the domain's IPv4 family must be proven by servers with direct `A` records, or the outage accepted. It runs ADR 0125's order as steps of that one change:

1. restore healthy direct records;
2. wait 60 s for cached lookups;
3. then either **delete the address** (the default): unassign, read it back unassigned, and delete by `ip` after the fresh read;
4. or **keep it at DigitalOcean** (`keep_address`): stop managing it without writing to it. The receipt closes as `released`, the address stays, and the plan says it's still billed while unassigned: "203.0.113.10 stays at DigitalOcean. It's billed $5.00 a month while it isn't assigned to a Droplet."

A Droplet that holds an entry's address is never deleted at its provider until a read shows the address off it. DigitalOcean doesn't document what happens to an assigned reserved IP when its Droplet is deleted.

**Retiring at the provider is apart from clearing servers.** An entry receipt closes only in one of these ways:

- **`closed`:** a read under the account's own token answers that the address is gone (`404` after Dockwell's delete), or a later create answer claims it;
- **`released`:** an admin chose to keep it;
- **`retired`:** ADR 0146's retirement under a revoked token.

Clearing agents' settings is tracked in `configured`, apart from the receipt's state.

- `reconcileEntries` forgets a receipt only when it's `closed` and `configured` is empty. Hetzner's `retired` keeps its meaning, the provider's delete done, and only Hetzner rows are forgotten by it. A test pins that a DigitalOcean receipt in `retired`, `released` or `review` is never forgotten.
- A `retired` entry receipt follows ADR 0146: no write is sent for it, and it stays on Servers until a token proven to reach the account answers that the address is gone.
- **Entry receipts count in the disconnect check.** `checkProjectCommitAt` and `refuseWhileOpen` read `fleet.entry` rows beside servers. Any entry receipt not `closed`, `released` or `retired` refuses a disconnect: "example.com's reserved IP at DigitalOcean is still managed. Remove the entry, or keep the address and stop managing it, then disconnect."

### 4. The guard

ADR 0147's entry proof applies: the entry's family is proven when an eligible target that survives the change has fresh evidence and a verified upstream for each route. It's judged on the after-state, with the change's cordons and labels. Here a target also has to be free. `fleetguard.Entry` gains five keys:

- **`Provider`**, for the words: "its reserved IP at DigitalOcean".
- **`Location`**, the reserved IP's region. A target counts only in that region. The guard reads it from the server's receipt, which no label edit changes, so relabelling `region` neither adds nor removes a target.
- **`Holder`**, the server the latest read shows holding the address, or empty.
- **`Free`**, the eligible targets with room for this entry's address, from the fresh reads in section 2. The holder is always in it.
- **`Account`**, the connection's account. Entries in one account compete for its Droplets.

**How the guard uses them.**

- **The holder survives the change** and is proven: nothing more is needed.
- **The holder doesn't survive:** the change needs a replacement that is eligible after the change, in `Free`, and proven.
- **Distinct replacements.** Where one change takes the holders of several entries in one account, each needs its own replacement: the guard matches entries to distinct free targets, and refuses if it can't. That's checked at plan and again before commit, from fresh reads.
- **What the plan says when it passes:** "The reserved IP moves from web-2 to web-3 as this applies. IPv4 visitors may get no answer until DigitalOcean finishes the move."
- **With no replacement,** it's ADR 0147's refusal, naming the entry: "No other server can take example.com's reserved IP at DigitalOcean: web-3 already holds another address. Free web-3, or stop serving anyway."

**Unknown is unknown.** `Known` is false when:

- the last read failed, or is older than `ProvenFor`;
- the address is `locked`;
- room can't be read;
- the receipt is `unsure`, `cleanup`, `review` or `retired`;
- the account's provider work is held after a restore.

Its family stays protected and unproven, so a change the guard looks at on that domain needs **Stop serving anyway**: "Dockwell can't tell which server holds example.com's reserved IP at DigitalOcean, so it can't show this change leaves it a server." An address read as unassigned is known, not unknown: it's proven when a free proven target exists for the keeper to fill it with.

**The labels a change leaves** are those ADR 0147 already reads: `pool` (a server relabelled out of the entry's pool leaves its targets), cordon, drain, and removal pending. `checkEntryRoute` keeps refusing any other change of a route's servers on a domain with an entry, at any provider, with its words naming the provider.

**Reads at plan and commit.** The guard reads the address and room at the provider at plan, and again before commit, beside ADR 0147's leased reads of the domain's records. The guard reserves nothing: the keeper's own read before each assignment decides again, and a target taken in between leaves the entry with its alert, not a half-done move.

### 5. DNS

- **The entry's address is published only through Cloudflare or Hetzner DNS,** in the domain's one managed zone, as for Hetzner's entries. `EntryDNSCheck` and `entryRows` are unchanged, and so is the cutover after the HTTPS look through the address passes.
- **DigitalOcean DNS keeps refusing a cloud entry,** as ADR 0143 decided for every guarded provider, and its words now name the provider's own entry: "DigitalOcean DNS can't hold a cloud entry's records for example.com. Its reserved IP can't be published there. Publish example.com through Hetzner DNS or Cloudflare to use one." Lifting that refusal needs ADR 0143's guarded interface to carry an entry's record, which is ADR 0143's hardening issue, not this record.
- **Records you keep and records Dockwell doesn't keep** can't take an entry, as on main.

### 6. Failure and money

- **A partial create.** The create answered, but its assign action `errored`. The address may exist unassigned, billed $5.00 a month. The read by recorded `ip` decides: unassigned, it's deleted as setup cleanup. A cleanup that can't finish leaves the receipt in `cleanup` with **Review deletion** and `CONDITION_CLOUD_NEEDS_REVIEW`.
- **Async actions.** A DigitalOcean action is followed to `completed` or `errored` within `operationTimeout` (2 minutes). Either way, the read afterwards decides, and the next pass starts from that read.
- **An assignment that never settles.** While the address reads `locked`, or reads fail, the keeper writes nothing. After 20 minutes the entry's health alert fires, with the reason and **Check again**.
- **The HTTPS look through the address.** The create's last step, and every move, ends with the control plane's look at the reserved IP with the domain's name. Until two looks pass, Traffic path shows the entry as moving.
  - A create whose look never passes is cleaned up, as main's Hetzner create is: "The reserved IP at DigitalOcean didn't serve example.com over HTTPS, so Dockwell deleted it."
  - A move whose look fails leaves the holder unproven, so the next pass treats it as any unproven holder.
- **The provider's health and Dockwell's.** A reserved IP has no provider health check, so they can't disagree. That's one reason load balancers wait.
- **Money.** Neither API gives a reserved IP's price, so the client carries the page's figures with the date they were read, and a test pins them. The plan names them as listed prices, never as a cap: "DigitalOcean lists a reserved IP as free while it's assigned to a Droplet, and $5.00 a month while it isn't. It's billed until Dockwell deletes it."

### 7. What a person sees

Within `design/system/README.md`'s text budget:

- **Traffic path's entry card** offers **Add a reserved IP** at DigitalOcean where at least two eligible servers share a region and pool. The defaults are the region and pool with the most eligible servers. The sheet has the region, pool and the price line, with one line of help at most.
- **The plan sheet** has the price line, the ownership line (section 3) and one note: "IPv4 visitors reach one server through the reserved IP. IPv6 visitors keep their direct records. Moving it to another server can interrupt IPv4 connections."
- **The entry row** states the holder: "203.0.113.10 on web-2". While moving: "Moving to web-3". The other states each show as a callout, a title and one sentence:
  - **Unassigned:** "Reaches no server" and "No server here can take 203.0.113.10.", with **Use servers' own records**.
  - **Review:** "Needs review" and "203.0.113.10 moved at DigitalOcean without Dockwell.", with **Check again** and **Use servers' own records**.
  - **Can't tell:** "Can't tell at DigitalOcean" and "Dockwell can't read where 203.0.113.10 is.", with **Check again**.
- **The removal sheet** has the choice **Delete the reserved IP** or **Keep it at DigitalOcean**, with the price line for keeping it.
- **Servers** lists an entry's unresolved create or cleanup beside the servers' (ADR 0146), with **Review** or **Review deletion**.
- **Refusals** are ADR 0147's and section 4's words. The removal sheet keeps **Stop serving anyway** and **Add server**.

### 8. Numbers

Fields added to existing messages take 830 to 839. They're free on main at `be322fbad` and on every open `t3/` branch; 820 to 827 are ADR 0147's on `t3/0147-guard`.

- `change.proto`: `PlanFleetEntryRequest.provider` 830, where empty is Hetzner, as every client sends now; `PlanFleetEntryRequest.keep_address` 831, with `remove`, to stop managing the address without deleting it.
- `domain.proto`: `CloudTrafficEntry.holder` 830 (server ID), `CloudTrafficEntry.state_reason` 831 (the state's words, empty when the holder is proven) and `CloudTrafficEntry.needs_review` 832.
- `server.proto`: `UnresolvedCloudCreate.domain` 830, the fleet domain of an entry's create, empty for a server's; `CloudCandidate.holder` 831, the server a candidate address is assigned to, empty when it's unassigned.
- `fleetguard.Entry` gains `Provider`, `Location`, `Holder`, `Free` and `Account`, in Go only.
- No new RPC, message, enum value or alert condition. `system/cloud-entry-targets` carries the loss of a holder (critical) and a state Dockwell can't read; `CONDITION_CLOUD_NEEDS_REVIEW` (810) the unresolved create and cleanup.
- **Migration** `0097_cloud_entry_claims.sql`, with the SQL in section 3. It's next after main's 0096, no open branch holds 0097, and it takes main's next number if main moves first.
- **Scopes:** ADR 0146's DigitalOcean list gains `reserved_ip:create`, `reserved_ip:read`, `reserved_ip:update`, `reserved_ip:delete` and `byoip_prefix:read`. The check proves the two reads with `GET /v2/reserved_ips?per_page=1` and `GET /v2/byoip_prefixes?per_page=1`, and shows the three writes as **Not checked**. A token without both reads can still create servers, and Traffic path offers it no entry.
- **Roles:** unchanged. Planning an entry is an install admin's with a passkey, as `PlanFleetEntry` is.

### 9. Slices

Slice 1 ships after ADR 0147's slice 1, as both read `fleetguard.Entry`.

**1. DigitalOcean reserved IPv4.**

- **Scope:**
  - `provision.Addresses`, a string-ID interface beside `Servers`: `CreateAddress`, `Address`, `Addresses` (the account's list), `Room`, `Assign`, `Unassign`, `DeleteAddress` and `Wait`. Hetzner's `Provider` keeps its entries unchanged;
  - DigitalOcean's client for it;
  - entry receipts, their states, migration 0097, resolving a lost create, and the disconnect check;
  - targets by provider, account, region and room;
  - the keeper's pass of section 2;
  - the guard's five keys and its matching;
  - the DNS refusal's words;
  - the panel's card, sheet, row, removal choice and review rows;
  - the scopes and the check.
- **Tests** (an `httptest` DigitalOcean that keeps every request):
  - **Creating:**
    - a create assigned in one request, its action followed, the `ip` saved first;
    - an action `errored` with the address left unassigned, then deleted by recorded `ip`;
    - an answer lost with the address on the named Droplet, and with it unassigned in the region: both found, quarantined and never adopted, the create not sent again, the receipt still open after 24 hours.
  - **The keeper:**
    - each row of section 2's table, from a fresh read with nothing carried between passes;
    - a crash between an action and its read, then a restart that reads and acts from the read alone;
    - an unassigned address filled on the next pass, with the critical alert at once when no free proven target exists;
    - a move as one `assign`, never an unassign;
    - two entries that want one free target: one move per pass, and the second reads the target taken;
    - a target with another reserved IP, and a region with a BYOIP allocation: neither free;
    - failover only to a proven target, never on a sticky standing;
    - a compromised holder reassigned or unassigned in the same pass.
  - **Ownership:** a `404`, and an address on a Droplet Dockwell didn't make: `review`, nothing written, the alert at once; **Check again** clearing it only when the address is back; a create answer that names an address a closed or retired receipt claims.
  - **The guard:**
    - a drain of the holder passing with a free proven target and its move line, and refused when the only other target holds another address;
    - one change draining two holders with one free spare, refused;
    - an unknown entry refused, and passed with the outage accepted;
    - a `pool` relabel of the holder judged, and a `region` label edit changing nothing.
  - **Removal and holds:**
    - removal in ADR 0125's order, deleting or keeping the address;
    - a Droplet that holds the address not deleted until a read shows it off;
    - no write after a restore until resumed, failover included;
    - a disconnect refused while an entry receipt is open;
    - a `retired`, `released` or `review` receipt never forgotten.
  - **Tokens:** a rotated token that can't read a recorded address, refused.
  - **DNS:** a DigitalOcean DNS domain refused with its words.
  - **Prices:** the pinned price lines.
  - **Kept as main:** Hetzner's entry requests byte for byte unchanged.
  - **Migration:** on a populated database on SQLite and Postgres, with Hetzner entry rows and empty claims, and two DigitalOcean rows claiming one address refused. Also a restored bundle on SQLite and a restored `pg_dump` on Postgres, as ADR 0146's.
- **e2e:** `web/e2e/digitalocean-flow.ts` gains:
  - adding a reserved IP, with its row and holder;
  - an unassigned entry with its alert and **Use servers' own records**;
  - an entry in review;
  - a drain refused for it;

  each on desktop and phone.

**2. Vultr reserved IPv4, held.** It doesn't ship until Vultr's reference documents how a detached reserved IP reads, as a defined value of `instance_id` or an equivalent. Without that, an address in no known place can't be told from one that's detached, and section 2's keeper has nothing to act on. When it's documented, slice 2 is:

- the Vultr client on `Addresses`, with the marker as `label`;
- attach as the move, if Vultr documents that attaching moves an address, or detach then attach where the read shows the documented vacancy between;
- the agent installing the address, as for Hetzner;
- the binding by recorded addresses;
- the same tests, and `web/e2e/vultr-flow.ts`.

If none is found, Vultr stays servers-only, `PlanFleetEntry` keeps refusing it, and Traffic path offers no reserved IP there.

No slice changes the agent build's packages, adds a module or moves `make budgets`.

### Out of scope, and where it goes

- **Load balancers at DigitalOcean and Vultr:** a later record. DigitalOcean's network load balancer needs the agent's per-target route; the others need backend source addresses and per-target health.
- **Reserved IPv6:** a later record, with the agent's host setup.
- **Entries published through DigitalOcean DNS or any guarded provider:** after ADR 0143's hardening issue.
- **Hetzner's entries on `Addresses`,** and Hetzner's flow to ADR 0146's ownership rule: unchanged here.

### Open questions: what the docs left unknown

Each is treated as uncertainty, which refuses.

- **What a DigitalOcean Droplet receives** for its reserved IP: the anchor IP or the address itself. The HTTPS look decides.
- **How long a reassignment takes,** and whether it's one step at DigitalOcean's side. DigitalOcean documents reassigning by `assign` with no timing. The read after the action decides.
- **What happens to an assigned reserved IP when its Droplet is deleted.** No Droplet holding one is deleted.
- **Whether DigitalOcean deletes an assigned reserved IPv4.** It's unassigned first, inside the removal's change.
- **The format of a BYOIP allocation's `resource`.** Until it's defined, a BYOIP allocation in a region leaves that region's Droplets without room.
- **How a detached Vultr reserved IP reads.** Slice 2 waits for it.
- **Vultr's billing for a reserved IP,** whether hourly, and whether attached and detached cost the same.
- **The backend source addresses** of both providers' HTTP load balancers, and their per-target health.

## Alternatives considered

- **All four kinds at once.** Load balancers bring PROXY trust that can't be bound to the entry's addresses at DigitalOcean, and states that can't be read at Vultr. A smaller scope that's correct comes first.
- **A DigitalOcean HTTP load balancer without PROXY.** Every visitor would appear to come from the load balancer, which breaks rate limits, logs and allowlists, with no warning at the app.
- **Trusting PROXY from DigitalOcean's VPC range.** Every Droplet in the region shares the default VPC, so any of them could claim any visitor address.
- **Unassigning before every move,** as the first draft did. An unassign that succeeded before an assign failed left the address with no holder, and the keeper, which compared the read with what it had recorded, wouldn't move it again. DigitalOcean documents reassigning by `assign`, and an unassigned address is now a state the keeper fills.
- **Remembering a move in progress** across passes or changes. Anything remembered can go stale or be lost in a crash. The keeper reads where the address is each pass and acts on that.
- **Reserving a replacement for each entry** so that failover never competes. A reservation is remembered intent. The guard matches distinct replacements for the holders a change takes, and the keeper reads room before each move.
- **Creating a DigitalOcean reserved IP to the region, then assigning it.** It would bill unassigned between the two. Creating with `droplet_id` bills nothing unassigned when it succeeds, and a lost create's search covers both outcomes.
- **Taking a missing or moved address as deleted, or as still Dockwell's.** DigitalOcean's model can't tell a recreated address from the original, so either guess could delete someone's address or keep billing one nobody watches. A person reviews it.
- **Forgetting an entry receipt once its servers are cleared,** as Hetzner's are. For a provider that bills an unassigned address, the receipt is the only evidence Dockwell has of what may be billed. It's kept until a read says the address is gone, or a person releases it.
- **Shipping Vultr on `instance_id` read as empty.** The reference doesn't define a detached address's form, so empty could mean detached or simply left out. Acting on it would be acting on a guess.
- **Letting the guard move the address before the change commits.** That's orchestration, which ADR 0147 cut. The guard proves a free target exists, and the keeper moves after the commit.
- **Publishing through DigitalOcean DNS now.** ADR 0143 refuses cloud entries on guarded providers until main's entry write paths are hardened.
- **A live price.** Neither API gives one. A pinned figure with its date is shown as the provider's listed price, never a cap.

## Consequences

- A fleet domain whose servers Dockwell made at DigitalOcean can take a reserved IPv4 address as its entry, published through Cloudflare or Hetzner DNS.
- The keeper acts each pass on where the provider says the address is, and remembers nothing between passes. An unassigned address is filled when a proven server has room, and alerts at once when none does.
- Only the create answer's `ip` lets Dockwell act on an address. Every write follows a fresh read. An address that disappears or moves without Dockwell waits for a person, and stopping management never needs a delete.
- An entry receipt is kept while the address may be billed, and blocks a disconnect while it's managed.
- A change that takes a holder needs a free, proven replacement, distinct for each entry it takes, or an accepted outage.
- A move costs a moment without IPv4, and the plan says so.
- Vultr's reserved IPs wait for a documented detached state. Load balancers, reserved IPv6, and entries on DigitalOcean DNS stay out, each with its reason.
- One migration. No new RPC, alert condition or agent change.

## Review

Round 1, on `c38a2d2d6`:

| Finding | Answered | How |
| --- | --- | --- |
| **H1.** Failover could strand IPv4 for good: an unassign that succeeded before the assign failed or the process stopped left a read that disagreed with `configured`, and the keeper wouldn't move it again | By rule | No unassign to move at DigitalOcean: a move is one documented reassignment. The keeper acts on each pass's read alone, and an unassigned address is a state it fills. A confirmed loss of the holder alerts at once, with **Use servers' own records** as the reviewed way out (sections 2, 3) |
| **H2.** The guard could approve a replacement that can't take the address, as a Droplet holds one reserved IP or BYOIP address | By rule | A target must be free, by fresh reads of reserved IPs and BYOIP allocations, at plan, before commit and before each assignment. The guard matches distinct replacements across the entries a change takes, and the keeper moves one address per account per pass (sections 2, 4) |
| **H3.** A lost create could hide a billed address: the assign can fail after the address is made, and a search of Droplets misses an unassigned address | By rule | The search covers unassigned addresses in the region as well as the named Droplet's. The receipt stays open. Resolving is a reviewed plan that deletes named candidates or leaves them, never adopts (section 3) |
| **H4.** Retirement could erase evidence of billing: entry receipts were forgotten once servers were cleared, and the disconnect check read only servers | By rule | Closing at the provider is apart from clearing servers. A receipt is forgotten only when a read says the address is gone and no server is left to clear. Entry receipts count in the disconnect check (section 3) |
| **M1.** The migration's predicate named `cloud.entry`, the wrong kind, and without the empty-claim exclusion an upgrade failed | By rule | The exact SQL, on `fleet.entry` with `provider_claim <> ''`, and a migration test with Hetzner rows and a duplicate claim (sections 3, 9) |
| **M2.** DigitalOcean's model can't tell a recreated address from the original | By rule | An address that disappears or moves without Dockwell goes to `review`. The plan states the risk. **Keep it at DigitalOcean** stops management without a delete (section 3) |
| **M3.** Vultr's detached state isn't defined | By scope | Slice 2 is held until Vultr documents it, and Vultr stays servers-only if it doesn't. The generated client reference is cited as Vultr's own (sections 1, 9) |
| **L1.** Provider claims: the $1 billing threshold, and the documented IPv6 and network load balancer setup | By correction | Cited. Both stay out for the work they need, not for missing documentation (Context, section 1) |

The lead's decisions on the first draft's judgement calls: load balancers stay out, prices are dated in code, and DigitalOcean DNS keeps its refusal. Unassign-first is replaced by reassignment. Going without a marker at DigitalOcean is accepted with section 3's review and release. The timings stand, with an immediate alert on a confirmed loss of the holder.
