# 0146. Servers at DigitalOcean and Vultr

- Status: Proposed
- Date: 2026-12-20
- Amends [ADR 0125](0125-hetzner-provisioning-and-fleet-entry.md) (creating a server at a provider, for two more providers; its fleet entries stay Hetzner's).
- Builds on [ADR 0088](0088-certificates-by-dns-01-and-wildcard-domains.md), [ADR 0090](0090-removing-a-server-and-marking-one-compromised.md), [ADR 0127](0127-paths-for-the-private-network.md), [ADR 0143](0143-fleet-domains-at-any-dns-provider.md) and [ADR 0145](0145-servers-that-join-fleet-ingress.md).

## Context

ADR 0125 lets an install admin connect one Hetzner Cloud project and create servers there from **Servers**: a name, a location and a type with live prices, a reviewed plan, a server that installs the agent and joins with a one-time ticket, cleanup when setup fails, **Delete at Hetzner too** on removal, and Hetzner load balancers and floating IPs as fleet entries. The PRD's server section promises the same at the providers most self-hosters use. DigitalOcean (Droplets) and Vultr (cloud compute instances) are the two most asked for after Hetzner.

What main has at `1165f193f`:

- **One provider, by name.** `provision.Provider` (`internal/control/provision/provider.go`) covers servers and entries in one interface. Its IDs are `int64`, as Hetzner's are, and so is `cloud_assets.provider_id` (migration `0068_cloud_assets.sql`, which lets a row keep `0` and lets a server and an entry share an ID). The manager reads the project resource named `hetzner` (`Manager.project`, `manager.go`) and builds `newHetzner` unless a test sets `Factory`.
- **The API is Hetzner's by name.** `ChangeService.PlanHetznerProject` (`PlanHetznerProjectRequest`: `api_token`, `disconnect`) and `ServerService.ListHetznerOptions` are Hetzner's. `ListHetznerOptions` needs an install admin (`server.proto`) and also returns load balancer types and floating IP prices for entries. `PlanProvisionServerRequest`, `PlanDeleteCloudServerRequest`, `CloudServer` (`provider` 1), `CloudChoice` and `CloudPrice` don't name one. The specs already carry `provider`: `CloudProject` (`provider` 1, sensitive `api_token` 2), `CloudServerSpec` (`provider` 1) and `FleetEntry` (`provider` 1) in `proto/dockwell/resource/v1alpha1/specs.proto`. The fleet's startup labels every ready asset `hetzner` (`internal/control/fleet/fleet.go`).
- **Creating a server** (`server.go`):
  1. `startServer` records the asset with an ownership marker, `dw-` and a hash of the install, change and resource (`marker`);
  2. it creates a 12-minute ticket (`CreateLabeledTicket`, with the plan's labels);
  3. it sends cloud-init user data (`cloudInit`) that downloads the release's `install.sh` over HTTPS, runs it with `DOCKWELL_JOIN` set, turns SSH password sign-in off and keeps root locked unless a key was chosen.

  A create whose answer is lost is resumed by `FindServer(marker)`, never by name, and `oneAsset` (`hetzner.go`) refuses more than one match. A setup that fails (`runServer`) revokes the ticket, or the server that used it, and deletes the provider's server (`cleanupServer`, `removeServer`). `removeServer` reads the recorded ID, falls back to the marker when that ID is gone, and refuses a server whose marker changed.
- **Joining.** The join listener checks the peer against the asset's public IPv4 address or its IPv6 prefix, the whole prefix (`CloudJoinAddresses`, `internal/store/cloud.go`; `checkCloudPeer`, `internal/control/identity/identity.go`). A ticket with no asset row is an ordinary ticket, with no address check, and one whose asset has no address yet waits and is refused at its deadline. Single use stops a ticket being redeemed twice, not being copied before it's redeemed.
- **Who sees cloud inventory.** Below an install admin, a server's `CloudServer` is trimmed to its `provider` (`byNameAndState`, `internal/control/authapi/trim.go`); the rest of cloud inventory is an admin's.
- **Restores.** A control-plane bundle restores into SQLite (ADR 0073). An install on Postgres is recovered from a `pg_dump` (`docs/install.md`).
- **Alert rules.** A condition added in a later release reaches an upgraded install through `later` in `internal/control/alerts/defaults.go`, once, and stays deleted if someone deletes it.
- **Removal.** `Manager.Removal` adds the provider deletion to ADR 0090's evacuation, in the same plan, with the note "Permanently delete web-4 at Hetzner and lose its local disks and backups stored only on them" (`cloudDelete`, `manager.go`). `PlanDeleteServer` reviews deleting what's left behind, outside the fleet. A backup's copy is `BACKUP_COPY_STORED` once its destination holds it (`Backup.copy`, `backup.proto`).
- **Requests** to Hetzner are paced in memory (`requestBudget`, `hetzner.go`: 1.25 s apart, a burst of 8, and blocked after a 429).
- **Tests** reach no provider. Go tests set `Factory` to fakes (`provision_test.go`), the Hetzner DNS client reaches only the stand-in `DOCKWELL_TEST_HETZNER` names (`internal/cli/run_control.go`), and `web/e2e/hetzner-flow.ts` answers the panel's calls by hand.

### What the providers say

Read on 2026-12-20 from each provider's own documentation, without an account or a request. Each client reads it again when it's built, and its fake pins what it assumes.

**DigitalOcean** (`docs.digitalocean.com`, and its OpenAPI source, `github.com/digitalocean/openapi`):

- **Tokens.** API tokens take custom scopes: `droplet:create`, `droplet:read` and `droplet:delete`; `regions:read`, `sizes:read`, `image:read`, `ssh_key:read`, `tag:create`, `tag:read`, `actions:read` and `account:read` (Scopes reference). A token's scopes can't be read back through the API; the page says nothing of it.
- **Account.** `GET /v2/account` gives `uuid`, "the unique universal identifier for the current user", and, "when authorized in a team context", `team.uuid` and `team.name` (`account.yml`).
- **Creating a Droplet** (`POST /v2/droplets`) answers `202`, which "does not indicate success or failure", with a `droplet` whose `id` is an integer and whose `status` is `new`, then `active`, `off` or `archive`. `links.actions` gives the action to follow.
  - **Fields:** it takes `name`, `region`, `size`, `image`, `ssh_keys`, `ipv6`, `tags`, `user_data` (plain text, at most 64 KiB), `vpc_uuid` and `with_droplet_agent`.
  - **Tags come after:** `tags` are "tag names … to apply to the Droplet after it is created" (`droplet_create.yml`). Tags can also be put on any existing Droplet (`tags_assign_resources.yml`).
  - **Finding Droplets:** `GET /v2/droplets?tag_name=…` lists them by tag and needs `tag:read`.
  - **Deleting:** `DELETE /v2/droplets/{id}` answers 204. `DELETE /v2/droplets?tag_name=…` deletes every Droplet with a tag.
  - **Backups and snapshots:** a Droplet lists its `backup_ids` and `snapshot_ids`, and `GET /v2/droplets/{id}/snapshots` lists the snapshots made from it.
- **Sizes.** `GET /v2/sizes` gives `slug`, `memory` (MB), `vcpus`, `disk` (GB), `price_monthly` and `price_hourly` (US dollars), `regions` and `available`.
- **Billing.** Bundled-plan Droplets are billed per second with a minimum of 60 s or $0.01, capped at 672 hours a month, and still billed while powered off (Droplet pricing, last verified 2026-12-10).
- **Rate limits.** 5,000 requests an hour and 250 a minute per token, reported in `ratelimit-limit`, `ratelimit-remaining` and `ratelimit-reset`. A burst 429 carries `retry-after`. `GET /v2/account/keys` alone allows 10 per 60 s (API reference, Rate limit).

**Vultr.** `www.vultr.com/api/` refused an automated read (403), so the API was read from Vultr's own Go client, `github.com/vultr/govultr` (`instance.go`, `plan.go`, `account.go`, `govultr.go`), and the rest from `docs.vultr.com`:

- **Instances.** `POST /v2/instances` takes `region`, `plan`, `os_id`, `label`, `hostname`, `tags`, `sshkey_id`, `enable_ipv6`, `user_data` (base64, per the cloud-init page), `backups` and `activation_email`, among others.
  - **IDs:** an instance's `id` is a string, a UUID.
  - **Status:** it reports `status`, `power_status` and `server_status`, `main_ip`, `v6_main_ip`, `tags` and `label`.
  - **A password:** the create answer carries a `default_password` for root.
  - **Changed later:** tags, label and user data can all be updated on an existing instance, and user data read back (`GET /v2/instances/{id}/user-data`).
- **Plans** give `monthly_cost` and no hourly price (`plan.go`).
- **Account.** `GET /v2/account` gives `name`, `email`, `balance`, `pending_charges` and `acls`, and no ID (`account.go`).
- **Snapshots** don't say which instance they were made from.
- **Billing.** A stopped instance is charged as a running one, and a destroyed one is charged nothing (Cloud Compute FAQ). The pages read didn't state hourly granularity or a monthly cap (open questions).
- **API access.** It's allowed per subnet, IPv4 or IPv6, and the default **Any IPv4** and **Any IPv6** entries allow every address (Manage API access control).
  - **IAM:** policies restrict a user by `Action` (`compute.instance.*`, `account.billing.*`) and by `Resource` (IAM policies). The pages don't say whether a user's API keys are limited by those policies, nor list the exact action names.
- **Rate limit.** No documented number was found. govultr retries a 429 or 5xx up to three times with its own delays.

## Decision

### 1. One server interface, by provider

The server half of ADR 0125's interface becomes provider-neutral, with string IDs. Hetzner keeps its entries, its code and its behaviour.

- **`provision.Servers`** is a new interface in `provision/servers.go`: `Check`, `Catalog`, `CreateServer`, `Server`, `FindServers`, `ServerNameTaken`, `DeleteServer` and `Wait`, each taking and giving a `ServerID string`. `FindServers` returns every match for a marker, and the flow decides. Its errors say which provider: `ErrMissing` takes the provider's name, as "the resource is missing at DigitalOcean".
- **Hetzner** gets a thin adapter (`provision/hetzner_servers.go`) that turns its `int64` IDs to decimal strings and back. It calls the same `hetzner` methods, so Hetzner's requests, pacing and behaviour don't change, `oneAsset` and `removeServer`'s fallback to the marker included. `provision.Provider`, with its entry methods, stays Hetzner's, and `entry.go` and `removal.go` keep using it.
- **The manager** reads one project per provider. The `cloud.project` resource is named for the provider, `hetzner`, `digitalocean` or `vultr`, as Hetzner's already is. `Manager.servers(provider)` builds the right client, through `Factory` in tests.
  - The new providers run the stricter flow in section 4. Hetzner keeps its own, with its words.
  - A test pins Hetzner's requests, byte for byte, before and after.
- **Assets say their provider.** Migration `0096_cloud_providers.sql`:
  - adds `cloud_assets.provider`, text, default `hetzner`, so every existing row reads as Hetzner's;
  - adds `cloud_assets.provider_key`, text, the provider's ID as a string, for display and operations. It's filled for every `cloud.server` row with a positive `provider_id`, duplicates included. Rows with `0`, and every entry, keep it empty;
  - adds `cloud_assets.provider_claim`, text, the same ID on the one server row that holds the claim to it: where two server rows share an ID, the one with the lowest `resource_id`. Every other row keeps it empty;
  - adds `cloud_assets.attempted_at`, the time a create was sent, for section 4's receipts;
  - keeps `provider_id`, which Hetzner's entries, targets and operations keep using.

  A unique index on `(provider, provider_claim)` where `kind = 'cloud.server'` and `provider_claim <> ''` means no two server receipts claim one server. Entries aren't in it, and a row without the claim still shows and works by its ID as it does today.
  - Its tests upgrade a populated database on SQLite and Postgres: rows with `0`, a server and an entry sharing an ID, two server rows sharing one, each still listed with its ID afterwards.
  - On SQLite they also restore a control-plane bundle taken before 0096 (ADR 0073) and start on it. On Postgres they restore a `pg_dump` taken before 0096, as `docs/install.md` recovers one, and start on it.
- **The fleet labels each server by its asset.** `fleet.go`'s startup sets `CloudServer.provider` from `cloud_assets.provider` and `provider_id` from `provider_key`, which every server row with a known ID has, in slice 1.
- **Several accounts at once.** Hetzner, DigitalOcean and Vultr can each be connected, one account each. **Add server**'s provider choice lists those connected, the one with the most servers in the fleet first.

### 2. Connecting an account

An install admin connects each in **Integrations**, as Hetzner is (ADR 0125), with a passkey for the plan that saves the token (`PlanCloudProject`, section 9). The token is sealed in the `cloud.project` revision as a sensitive value (ADR 0088). Nothing serves it back. `CloudAccount` gives the provider, the account's name, its binding (below), when the token was checked, and a fingerprint of the token (ADR 0143's `CredentialFingerprint`), never the token.

**What Dockwell asks for, said in the sheet with Copy:**

- **DigitalOcean:** a custom-scoped token with `droplet:create`, `droplet:read`, `droplet:delete`, `regions:read`, `sizes:read`, `image:read`, `ssh_key:read`, `tag:create`, `tag:read`, `actions:read` and `account:read`, and no other scope.
  - The sheet copies that list.
  - It warns against a full-access token: "A full-access token also reaches DigitalOcean DNS, volumes and every other product. Make one with only these scopes."
- **Vultr:** an API key of a user meant for Dockwell. The sheet says to allow only the control server's outbound addresses under **API access control**, and shows those addresses with Copy (`Facts.WaysOut`, ADR 0034).
  - A personal key works, but it reaches the whole account, billing included, and the sheet says so in one line: "This key reaches the whole Vultr account. Use a user with a policy for compute instances, and allow only these addresses."

**The check creates nothing billable,** and runs only in the admin's plan, as ADR 0143's probes do:

- **DigitalOcean:**
  - `GET /v2/account` gives the team's UUID and name, and proves the token works.
  - `GET /v2/regions` and `GET /v2/sizes` prove `regions:read` and `sizes:read`.
  - `GET /v2/images?type=distribution` proves `image:read`.
  - `GET /v2/droplets?tag_name=<a fresh random tag>&per_page=1` proves `droplet:read` and `tag:read`, and finds nothing.
  - `ssh_key:read` is read only when the sheet lists keys, on its own budget (section 4).
- **Vultr:**
  - `GET /v2/account` gives the account's name and proves the key works.
  - `GET /v2/regions`, `GET /v2/plans` and `GET /v2/os` give the catalog.
  - `GET /v2/instances?per_page=1` proves instances can be read.

  Whether the key's address is allowed shows here: a 401 or 403 says which address the provider saw refused, from the response, with the allowlist step.
- **Writes can't be proven without one,** as ADR 0125 says of Hetzner. A token may be able to create and not delete. The sheet shows each create, delete and tag scope as **Not checked**, and the first server's plan says so plainly: "Dockwell can't check that this token may delete servers. If it can't, a server left after a failed setup has to be deleted at DigitalOcean by hand, and it's billed until then."

**Which account a token reaches,** so a rotation can't move Dockwell to another one:

- **DigitalOcean:** the team's UUID, or the user's where the token has no team context. `CloudProject.account_id` keeps it.
- **Vultr:** the account answer has no ID. The binding is the account's instances: a key must read every server Dockwell recorded there by the ID its create answer gave, as instance IDs belong to one account. A marker never binds, as anyone with a key can copy one. With no recorded ID the account is unbound: the plan shows the new key's account name and email for the admin to confirm, and says Dockwell can't tell whether it's the same account.

**Rotating and disconnecting.** A new token is planned as a change to the same `cloud.project`, after the same check.

- It must reach the same account, by the binding above.
- It must still read every server Dockwell recorded there, by ID. One that it can't see refuses the plan by name: "The new token can't see web-4 at DigitalOcean. Use a token of the account that made it."
- **Unresolved creates block it** where the account is unbound, as on a Vultr account with no recorded server: "A create at Vultr is unresolved, so Dockwell can't tell which account the new key reaches. Resolve it first." Where the account is bound, an unresolved create stays for the admin under the new token.
- The same checks run again as the plan commits, and again when an account is connected after a disconnect while receipts from the earlier connection remain.
- Disconnecting ends the token's use. The servers keep running and billing, and the plan says so.
- **Retiring what a revoked token can't check.** When the old token is revoked, nothing can read its open receipts, so they would block a new token and a disconnect for good. An admin can plan retiring them, with or without a new token, as one passkey-approved change to the `cloud.project`. Its plan says, for each, that the server may still exist and be billed at the provider and that Dockwell stops looking for it. It never adopts a server under the new token's account. Each receipt is pinned at the version its plan read, and a receipt that moved since makes the plan stale. It closes each as `retired`, with an alert for seven days, and the connection can then be replaced or disconnected.
- **A retired receipt** binds no account and blocks no token. No delete is sent for it: each delete at a provider reads its receipt again first. It stays on Servers, connected or not, until a token proven to reach its account answers that each server it knew of is gone; a new token that nothing binds, as at Vultr with no other server, never proves that.
- **A disconnect ends account continuity.** Closed receipts from before it are marked as of a disconnected connection, so a later connection's discovery never reopens them under another account.

**Never ambient credentials.** Each client reads only the token its `cloud.project` holds. It never reads environment variables, `doctl` or `vultr-cli` config files, or instance metadata, as ADR 0143's Route 53 clients never do. A test fails on any `os.Getenv` in `provision` outside its tests.

### 3. Creating a server

**The catalog, read live** by an admin (`ListCloudCatalog`, section 9), after ADR 0125:

- **Locations:** DigitalOcean regions and Vultr regions, each where the provider says a size is available. The default is the fleet's most common location at that provider, else the one nearest the control server by its region label.
- **Sizes:** DigitalOcean `/v2/sizes` and Vultr `/v2/plans`, with 2 vCPUs, 2 GB of RAM and 20 GB of disk at least, the default being the cheapest of those.
  - DigitalOcean's prices are its own US dollar `price_hourly` and `price_monthly`.
  - Vultr's is `monthly_cost` alone. Dockwell doesn't derive an hourly price from it.
  - Prices are shown as the provider gives them, never converted.
- **Images:** the install script supports Debian- and Ubuntu-family systems, Fedora and RHEL-family, and Alpine (`scripts/install.sh`). The catalog offers what ADR 0125 offers at Hetzner, current Ubuntu and Debian releases, Ubuntu 24.04 first. They're found by the provider's distribution list (DigitalOcean `image` slugs such as `ubuntu-24-04-x64`, Vultr `os_id`s by their names), never by a fixed ID.
- **SSH keys:** the account's keys to choose from, or one pasted into the plan, as ADR 0125 has it. With neither, root stays locked (`cloudInit`).

**The create request.**

- **Shared fields:** a name, the location, the size and the image; IPv6 on (DigitalOcean `ipv6: true`, Vultr `enable_ipv6: true`); and the ownership marker as a tag (section 4).
- **DigitalOcean:** `with_droplet_agent: false`, as Dockwell's agent is the one that runs; `monitoring` off; no `vpc_uuid`.
- **Vultr:** `backups: disabled`; `activation_email: false`.
- **No provider backups or snapshots,** at either. Dockwell's backups are its own, and a provider backup is billed apart.

**User data carries only the ticket.** It's `cloudInit` as ADR 0125 builds it, with the release's installer, a single-use ticket that lasts 12 minutes, password sign-in off and root locked unless a key was chosen. Nothing long-lived is in it.

- **DigitalOcean** takes it as plain text.
- **Vultr** takes it as base64.
- **Reading it back:** both providers keep the user data, and Vultr's API reads it back to anyone with the key. So the ticket is all it holds, and a ticket is spent at the join, expires in 12 minutes, and is accepted only from the server's own address. Dockwell doesn't rewrite the user data afterwards: a write that buys nothing is one more request that can fail.

**Vultr's root password.** The create answer's `default_password` is never decoded into anything Dockwell keeps or logs. The client's response type has no such field, and a test fails if one appears. Cloud-init turns SSH password sign-in off, so the password reaches only Vultr's own console, which the account already reaches.

**Joining.**

- The asset keeps its public IPv4 address and its IPv6 address as a `/128`: DigitalOcean's `networks.v6` public address and Vultr's `v6_main_ip`. Neither provider documents that the surrounding network is the server's alone, so the join listener accepts that one address, not the interface's prefix. Hetzner keeps its `/64`, which Hetzner assigns to each server.
- The server joins with the plan's labels and pool, and the location as its region label.
- A server can join only once its create answer's ID and addresses are recorded. A receipt whose answer was lost has no addresses, so a join with its ticket waits and is refused when the ticket expires.
- Once it's connected, ADR 0145 offers it for the fleet domains it can serve. Creating it adds it to none.

**The provider's private network is not Dockwell's.**

- DigitalOcean puts every Droplet in its region's default VPC, and Vultr's VPCs are opt-in. Dockwell neither asks for one nor uses one.
- ADR 0127's private network runs over the servers' public addresses, or the paths it picks, at any provider.
- A path over a provider's VPC between two of its servers is a later record's. It would need ADR 0127's path checks.

**The plan says what it costs, and from when.**

- **DigitalOcean:** "DigitalOcean bills web-4 from when it's created: $0.036 an hour, at most $24 a month, until it's deleted. Stopping it doesn't stop billing."
- **Vultr,** with only what Vultr states: "Vultr lists this plan at $24 a month. It's billed from when web-4 is created until it's deleted, stopped or not."
- Prices come from the catalog read for the plan. Applying refuses a plan more than an hour old, as prices and availability move: "The prices DigitalOcean gave for this plan are over an hour old. Review a new plan."

### 4. Failure and billing safety

A tag proves nothing on its own: DigitalOcean applies a create's tags after the Droplet exists and lets anyone with the token tag any Droplet, and Vultr's tags can be changed. So the marker only finds candidates.

**A receipt before the request.** `startServer` records the asset with its marker, its ticket and `attempted_at`, in state `creating`, before it sends the create. The create carries the marker as a tag: `dockwell-owner:dw-…` at DigitalOcean, `dw-…` at Vultr.

**What makes a server Dockwell's,** in the new providers' flow, is one thing: **the create answer's own ID.** When the answer comes back, its ID is saved as the receipt's `provider_key` and `provider_claim` before anything else runs. That server is Dockwell's to wait on, join, clean up and delete on its own.

Nothing else is. A tag, a name, an address, or a join attempt with the create's ticket never makes a server Dockwell's on its own: Vultr's user data can be read and copied onto another server before the ticket is spent, and anyone with the token can tag one. A recorded ID is never swapped for another. If a recorded server reads as gone, it's recorded as gone, and Dockwell doesn't search the marker for a replacement.

**A create whose answer is lost.**

- The receipt goes to `unsure`. Dockwell never sends the create again on its own.
- Every candidate with the marker is **quarantined**: listed for an admin, never adopted and never deleted on its own. After a restart Dockwell does the same for every receipt still `creating` or `unsure`.
- Its ticket can't be redeemed, as the receipt has no addresses (section 3). A join attempt with it is shown to the admin, with the address it came from, as information only.
- Two empty searches prove nothing, as tags come after creation, so Dockwell keeps looking for the marker hourly for 24 hours, as ADR 0143 keeps a nonce for late arrivals, and keeps the receipt after that.
- **Servers** shows the admin each unresolved receipt with its candidates, their IDs, creation times and addresses, and **Review**. The admin's plan (`PlanResolveCloudCreate`, with a passkey) deletes the candidates it names, by ID, or closes the receipt and leaves them at the provider, still billed, which the plan says.
- **Resolving is one transaction with the ticket.** The plan's commit revokes the ticket and closes the receipt together. The row stays, closed, so the ticket never reads as an ordinary one. The commit refuses a plan whose receipt changed since review: its ticket used, an ID recorded, or a named candidate no longer listed with the marker. Each named candidate is read again before its delete, and one that another receipt claims is refused.
- An alert says the same after an hour (`CONDITION_CLOUD_NEEDS_REVIEW`, 810): an unresolved create may be costing money. The hour counts from `attempted_at` in the store, so a restart neither resets nor skips it.

**Never deleting what Dockwell didn't make.**

- An automatic delete, in cleanup or removal, is only of a server whose ID Dockwell recorded from its create answer, by that ID (`DELETE /v2/droplets/{id}`, `DELETE /v2/instances/{id}`), after reading it again and finding the marker still on it.
- A recorded server whose marker is gone isn't deleted: "web-4 at DigitalOcean no longer has Dockwell's tag, so Dockwell won't delete it. Delete it at DigitalOcean if it's yours to remove."
- **After a control-plane restore,** no delete is sent at a provider until an install admin chooses **Resume provider work** with a passkey: the one hold that keeps DNS changes waiting (ADR 0143) covers server deletions too, and Integrations lists what waits, by kind (#1296).
- A quarantined candidate is deleted only by an admin's reviewed plan that names its ID.
- DigitalOcean's delete-by-tag is never called. A test fails on any request to it.

**Setup that fails** (no running server in its time, or no join in the ticket's 12 minutes) revokes the ticket or the server that used it, then deletes the server by its recorded ID, as above. With no recorded ID, the receipt goes `unsure` instead.

**A server left behind.** A cleanup that can't finish, including one the token isn't allowed to do, leaves the asset in `cleanup`, and its plan stops with ADR 0125's words naming the provider: "Cleanup at DigitalOcean needs attention for web-4 (DigitalOcean ID 512345678). Review its delete plan in Dockwell."

- **Servers** shows the admin the row with **Review deletion** and its cost line: "Billed by DigitalOcean while it exists: $0.036 an hour." At Vultr: "Billed by Vultr while it exists: $24 a month."
- `CONDITION_CLOUD_NEEDS_REVIEW` fires an hour after cleanup stopped, counted from the store, as for an unresolved create.
- **The rule reaches upgraded installs:** `cloud-needs-review` joins `alert.Defaults()` and `later` in `defaults.go`, so an install gets it once and one someone deleted stays deleted.

**Request pacing, in memory,** as Hetzner's `requestBudget` is:

- **DigitalOcean:** at most 4 requests a second, well inside 250 a minute. It reads `ratelimit-remaining`, holds off until `ratelimit-reset` when it reaches 50, and honours `retry-after` on a 429. `GET /v2/account/keys` has its own budget of 10 a minute, so listing keys can't spend what creates need.
- **Vultr:** one request per 500 ms, Dockwell's own choice in the absence of a documented limit. A 429 or 503 is retried after 1 s, doubling to 30 s, three times. A create is never retried this way: its 5xx or timeout makes the receipt `unsure`.
- A plan or cleanup that runs out of tries stops with the provider's words and its time to try again.

ADR 0143's persisted budgets were for a DNS provider's daily account cap, which the record keeper's steady requests could spend. Server creation makes a few dozen requests a day at most, so a persisted budget would buy nothing.

### 5. Removal

Removal is ADR 0125's, for each provider, in one reviewed plan:

- **Delete at DigitalOcean too** and **Delete at Vultr too**, on a server whose ID Dockwell recorded there, add the provider's deletion to ADR 0090's evacuation. The deletion runs last, after evacuation, as now.
- **What's lost, kept from main's note:** "Permanently delete web-4 at DigitalOcean and lose its local disks and backups stored only on them."
- **Dockwell's backups, told apart:** the plan lists the server's volumes and databases whose newest backup is stored at a destination (`BACKUP_COPY_STORED`), and, by name, those whose backups are only on its disks. Those go with it, and the plan says so: "The backups of app-db are only on web-4's disks and are lost with it."
- **The provider's own backups and snapshots,** apart:
  - Dockwell turns provider backups off at creation. If someone turned them on, the plan says what the server's record shows (DigitalOcean's `backup_ids`) and that Dockwell doesn't decide what the provider keeps of them.
  - DigitalOcean snapshots made from the server (`/v2/droplets/{id}/snapshots`) stay, are still billed, and the plan names how many.
  - Vultr snapshots don't say which server they came from, so the plan says only: "Snapshots made at Vultr stay, and are still billed."
- An evacuation whose deletion fails stays in effect and offers **Review deletion**, as for Hetzner.
- A server that joined by ticket, which Dockwell didn't create, has no provider deletion to offer.

### 6. Fleet entries: a later record

DigitalOcean load balancers and reserved IPs, and Vultr load balancers and reserved IPs, aren't in this record. `PlanFleetEntry` keeps refusing any provider but Hetzner: "Only Hetzner load balancers and floating addresses can be a fleet entry. example.com keeps its servers' own records."

They don't fit cleanly:

- **Different shapes.** DigitalOcean's reserved IP is assigned to one Droplet at a time, and its load balancers are regional with their own health checks. Vultr's load balancers take instances by ID and its reserved IPs attach one way.
- **Entries reach far.** ADR 0125's entries reach into the record keeper's DNS and the fleet's ingress (`checkEntryRoute`, `syncTargets`), which drew review findings across ADR 0144 and 0145.
- **Shared DNS.** A DigitalOcean entry would also meet DigitalOcean DNS (ADR 0143), a guarded provider whose cloud entries ADR 0143 refuses.

The later record starts from this record's `Servers` interface.

### 7. Permissions

As ADR 0125 has them, for every provider:

- **Install admin with a passkey:** connecting, rotating and disconnecting an account; creating a server; deleting one at a provider; and resolving an unresolved create. Each is a plan, applied with a fresh passkey bound to its fingerprint, which no session's cover stands in for.
- **Install admin, reading:** the live catalog with its prices (`ListCloudCatalog`); each account's name, binding and check; the servers Dockwell made with their recorded cost; unresolved creates with their candidates' IDs, addresses and tags, and join attempts (`ListCloudReview`); and `ListHetznerOptions` unchanged, entry prices included.
- **Install viewers:** a summary only (`ListCloudAccounts`): each provider, whether it's connected, and how many servers Dockwell made there and how many need an admin's review. A server's `CloudServer` stays trimmed to its `provider` below an admin, its costs included, as main has it.

### 8. The panel

- **Integrations** gains **DigitalOcean** and **Vultr** cards beside Hetzner's, each with its sheet: the token or key, the scopes or the addresses to allow with Copy, the check's result per scope, and **Connect**.
- **Add server**'s **Create one at a provider** (`design/mocks/Add-Server.dc.html`) lists the connected providers, each with its status. Picking one opens the same sheet as Hetzner's (`web/src/features/servers/ProvisionServer.tsx`), with that provider's locations, sizes with prices, images and keys.
- **Servers** shows an admin unresolved creates and servers left behind with **Review** or **Review deletion** and one cost line. Others see "Needs an admin's review" and the count.
- **Text budget:** one line of help per field at most, the cost as the plan's one line, nothing else.

### 9. Numbers

Fields added to existing messages, and values added to existing enums, take 810 to 819 in every proto file. They're free on main at `1165f193f` and on every open `t3/` branch; 780 to 809 are ADR 0143, 0144 and 0145's. New messages and enums number from 1.

- `change.proto`:
  - `ChangeService.PlanCloudProject`, with `PlanCloudProjectRequest` (`provider` 1, sensitive `api_token` 2, `disconnect` 3, `retire_open` 4) and `PlanCloudProjectResponse` (`change` 1).
  - `ChangeService.PlanResolveCloudCreate`, with `PlanResolveCloudCreateRequest` (`provider` 1, `receipt` 2, `delete_ids` 3, empty to close and leave every candidate) and `PlanResolveCloudCreateResponse` (`change` 1).
  - `PlanProvisionServerRequest.provider` 810, where empty is Hetzner, as every client sends now.
  - `PlanHetznerProject` stays and runs as `PlanCloudProject` with `provider` `hetzner`.
- `server.proto`:
  - `ServerService.ListCloudAccounts`, a viewer's read, with `ListCloudAccountsRequest` (empty), `ListCloudAccountsResponse` (`providers` 1) and `CloudProviderSummary` (`provider` 1, `connected` 2, `servers` 3, `needs_review` 4).
  - `ServerService.ListCloudReview`, an admin's read, with `ListCloudReviewRequest` (`provider` 1) and `ListCloudReviewResponse` (`account` 1, `servers` 2, `unresolved` 3).
  - `ServerService.ListCloudCatalog`, an admin's read, with `ListCloudCatalogRequest` (`provider` 1) and `ListCloudCatalogResponse` (`provider` 1, `locations` 2, `sizes` 3, `images` 4, `ssh_keys` 5, `pools` 6, `checks` 7).
  - `CloudAccount` (`provider` 1, `name` 2, `binding` 3, `checked_at` 4, `fingerprint` 5).
  - `CloudCheck` (`scope` 1, `state` 2, as ADR 0143's `DnsScopeCheck` has it: unspecified 0, has 1, lacks 2, unknown 3).
  - `UnresolvedCloudCreate` (`provider` 1, `receipt` 2, `name` 3, `attempted_at` 4, `candidates` 5, `join_attempts` 6) and `CloudCandidate` (`id` 1, `created_at` 2, `ipv4` 3, `ipv6` 4, `tags` 5).
  - `ListHetznerOptions` stays as it is: an admin's, with entry prices.
  - `CloudServer.hourly` 810 and `CloudServer.monthly` 811, the cost recorded at its plan.
  - `CloudServer.retired` 813, a receipt retired under a revoked token.
  - `CloudProviderSummary.retired` 7, the count of retired receipts there.
- `specs.proto`:
  - `CloudProject.account_id` 810, the account the token reached, which a rotation must match.
  - `CloudProject.retire` 811, the receipts a retirement closes, each a `CloudRetire` (`receipt` 1, `version` 2).
  - `AlertRule.Condition.CONDITION_CLOUD_NEEDS_REVIEW` 810.
- Migration `0096_cloud_providers.sql`: `cloud_assets.provider`, `provider_key`, `provider_claim` and `attempted_at`, and the unique index on server claims. It's next after main's 0095, and no open branch holds 0096; it takes main's next number if main moves first.
- Roles: `PlanCloudProject`, `PlanResolveCloudCreate`, `ListCloudCatalog` and `ListCloudReview` are an install admin's, `ListCloudAccounts` a viewer's. All five go in `internal/control/testdata/roles.txt` and `web/src/features/auth/methods.ts`, and a role test pins that a viewer's answer holds no candidate, address, tag or cost.
- Alert rule: `cloud-needs-review`, in `later` with its setting `alerts.defaults.cloud-needs-review`.

### 10. Slices

Each ships on its own, in this order.

1. **The server interface, and DigitalOcean.**
   - **Scope:** `provision.Servers` and Hetzner's adapter, with Hetzner's requests pinned before and after; migration 0096; the fleet's provider label; the generic RPCs with Hetzner's kept; the DigitalOcean client, its check, catalog, create, follow-up by action, candidates by marker and delete by ID; receipts, quarantine and their review; pacing; the cost line, the plan's age check and the alert; the Integrations card and sheet, the provider choice in **Add server**, and the review rows on **Servers**.
   - **Packages:** `internal/control/provision` (`servers.go`, `hetzner_servers.go`, `digitalocean.go`, `receipts.go`), `internal/control` (wiring, and `DOCKWELL_TEST_DIGITALOCEAN` for a stand-in in tests), `internal/control/fleet`, `internal/control/identity`, `internal/store`, `internal/control/alerts`, the panel's `features/integrations` and `features/servers`.
   - **Tests** (an `httptest` DigitalOcean that keeps every request, no real calls):
     - the check's reads and each scope's result, a full-access token warned;
     - a create, its tag and user data, `with_droplet_agent` off, and the answer's ID saved first;
     - an answer lost and a candidate presenting the ticket from its own address: refused, shown as a join attempt, the candidate still quarantined;
     - an answer lost with two candidates: both quarantined, none deleted, the create not sent again, the alert raised;
     - a resolution closing a receipt: the ticket revoked in the same commit and still refused afterwards with the address check; a stale resolution refused after the receipt changed;
     - an answer lost, the tag arriving after two empty searches: the late candidate found and quarantined;
     - a restart with receipts `creating` and `unsure`, reconciled, and the alert's hour counted across it;
     - the alert rule added once to an upgraded install, and not again after someone deletes it;
     - a viewer's `ListCloudAccounts` with counts only, and `ListCloudReview` refused;
     - a recorded ID gone: recorded as gone, no other ID taken;
     - someone else's Droplet given the marker tag: never deleted;
     - a recorded Droplet whose tag was removed, refused for deletion;
     - no request to delete by tag, ever;
     - create allowed and delete refused: the server left behind with its cost, the alert raised;
     - a join from the Droplet's IPv6 `/128` accepted, and from another address in its network refused;
     - removal with **Delete at DigitalOcean too**, its backups told apart and snapshots counted;
     - a 429 with `retry-after`, `ratelimit-remaining` low, and the keys budget;
     - rotation to another team refused, and refused again at commit when the account changes between plan and commit;
     - no environment variable read;
     - Hetzner's requests byte for byte unchanged, and `ListHetznerOptions` unchanged;
     - the migration on a populated database on SQLite and Postgres, a restored bundle on SQLite and a restored `pg_dump` on Postgres.
   - **e2e:** a new `web/e2e/digitalocean-flow.ts`, desktop and phone, answering the panel's calls by hand as `hetzner-flow.ts` does. It covers connecting with the scopes copied and one shown as not checked, a server planned with its cost line, an unresolved create reviewed, a server left behind with **Review deletion**, and removal with **Delete at DigitalOcean too**.
   - **Budgets:** `make budgets` for the control plane's size with one more small standard-library client. The agent and the agent build are unchanged.
2. **Vultr.**
   - **Scope:** the Vultr client on `Servers`: base64 user data, string IDs, tags, `default_password` never kept, `backups` and `activation_email` off; its check, with the address allowlist shown; the binding by recorded instances; monthly prices only; pacing; the card and sheet.
   - **Tests:**
     - an `httptest` Vultr through the same cases as DigitalOcean;
     - the create answer's `default_password` neither kept nor logged;
     - a 401 from an address not allowed, said with the addresses to allow;
     - a new key that can't read a recorded instance, refused;
     - a rotation with only an unresolved create, refused until it's resolved, and one with no servers asking the admin to confirm the account;
     - a create's 503 making the receipt `unsure`, never retried;
     - instance pages read whole when there's no tag filter.
   - **e2e:** a new `web/e2e/vultr-flow.ts`, desktop and phone.
   - No migration.

No slice changes `cmd/dockwell/build_test.go`. No new module: both clients are small standard-library JSON clients over `net/http` with a timeout and no redirects, as Hetzner's is (`hetzner.go`).

### Out of scope, and where it goes

- **Fleet entries at DigitalOcean and Vultr** (section 6): a later record, on `Servers`.
- **Paths over a provider's VPC** in Dockwell's private network: a later record, after ADR 0127's path checks.
- **Hetzner's flow moving to section 4's ownership rule.** Hetzner's labels can be edited too, and `removeServer` falls back to the marker. This record doesn't change Hetzner's behaviour; a follow-up should.
- **More providers** (Linode/Akamai, AWS EC2, Scaleway, OVHcloud) on `Servers`, each a record of its own with its credential scope and billing read.
- **Resizing or rebuilding** a server at a provider, and provider backups or snapshots.
- **Hetzner's own entries** moving onto a shared entry interface.

### Open questions

- **Vultr's billing granularity and monthly cap.** The pages read say a stopped instance is billed and a destroyed one isn't, but not whether billing is hourly or capped. The cost line says only the monthly price Vultr lists.
- **Vultr's rate limit.** No number was found in the pages read. The client paces at Dockwell's own 500 ms and backs off on 429 and 503.
- **Whether a Vultr user's API key is held to that user's IAM policy.** The pages don't say. Until it's read, the sheet treats a Vultr key as reaching the whole account, and recommends the address allowlist as the guard Dockwell can see.
- **A stable Vultr account ID.** None in the account answer. The binding by recorded instances leaves a new connection with no servers unbound until its first.
- **DigitalOcean's monthly cap for non-bundled (v5) sizes.** These have no cap. The catalog offers bundled Basic sizes by default; a v5 size's line drops "at most".
- **What the providers keep of a deleted server's own backups.** Neither page read says. Dockwell turns them off, and the plan says it doesn't decide.
- **Retrying a create.** DigitalOcean and Vultr document no idempotency key, so a lost answer stays for an admin to resolve rather than being sent again.

## Alternatives considered

- **One interface for servers and entries, as ADR 0125's is.** DigitalOcean's and Vultr's entries differ enough that a shared entry half would be shaped by guesses, and Hetzner's would have to change to fit. Servers share well, so they share now, and entries wait.
- **Changing Hetzner's `int64` IDs to strings in place.** Hetzner's entries, targets and `cloud_assets.provider_id` use them. An adapter keeps Hetzner's code and requests as they are; a byte-for-byte test proves it.
- **A unique index on every row's provider ID.** Main's rows can hold `0`, and a server and an entry can share an ID, so it would fail on upgrade. The index covers server receipts with a known ID only.
- **Asking for a full-access DigitalOcean token** as the simplest. It would reach DNS, volumes, databases and billing-adjacent products the control plane never needs. Custom scopes are what DigitalOcean offers to narrow it.
- **Binding DigitalOcean to the account's `uuid`.** That's the user's, which a team's other members don't share. The team's UUID is the account the servers belong to.
- **Proving create and delete rights by creating and deleting a small server** in the check. It's billed, at least 60 seconds' worth at DigitalOcean, and fails dirty. The plan says what's unproven instead, as for Hetzner and ADR 0143's RFC 2136 probe.
- **Taking a tagged server as Dockwell's.** Anyone with the token can tag any server, and DigitalOcean tags after creation. Only the create's own answer proves it.
- **Adopting a lost create's candidate when it joins with the ticket.** The ticket is single-use but readable before it's spent: Vultr returns user data to anyone with the key and lets it be put on another server, whose own address then passes the address check. A join proves only that someone had the ticket, so it's shown to the admin and never acted on.
- **Binding a Vultr account by a marker.** A marker can be copied onto another account's server. Only an ID from a create answer binds.
- **Showing viewers each account's servers, costs and unresolved creates.** Cloud inventory below an admin is trimmed to the provider on main; candidates' IDs, addresses and tags would leak what main keeps an admin's.
- **Retrying a create whose answer was lost.** With tags applied after creation, an empty search doesn't prove nothing was made, and a retry could leave two servers billing. The receipt waits for an admin.
- **Finding a lost create by name.** Anyone can make a server of the same name.
- **DigitalOcean's delete-by-tag for cleanup.** One request, but it deletes every Droplet with the tag, whoever put it there.
- **Accepting the interface's whole IPv6 network at the join,** as Hetzner's `/64` is. Neither provider documents that network as the server's alone; the `/128` is.
- **An hourly price for Vultr derived from the monthly one.** Vultr doesn't state it, and a derived figure would be Dockwell's guess shown as Vultr's price.
- **Rewriting user data after the join** to drop the spent ticket. The ticket is single-use, expires in 12 minutes and is accepted only from the server's address, so a write would buy nothing and could fail.
- **Using the provider's VPC for Dockwell's private network now.** ADR 0127's paths are checked end to end, and a VPC path between servers at one provider would need its own checks and fallbacks.
- **Persisted request budgets, as ADR 0143's.** Those exist for a DNS provider's daily account cap that steady record keeping could spend. Creating servers makes few requests, and the providers' own headers say what's left.
- **Including entries for symmetry,** as the brief allowed. Entries reach DNS and ingress, where two records in a row drew review findings; they get a record of their own.

## Consequences

- An install admin can create servers at DigitalOcean and Vultr from **Servers**, beside Hetzner, with live sizes and prices, one reviewed plan that says what it costs from when, and the same join, cleanup and removal as ADR 0125.
- Dockwell acts on its own only on a server whose ID its create answer gave: by that ID, after reading its marker, and never by tag. Every other candidate waits for an admin, with an alert while it may cost money.
- A create whose answer is lost is never sent again on its own.
- Tokens are scoped as narrowly as each provider allows, sealed, served without secrets and rotated only within the same account. Nothing reads ambient credentials.
- Removal keeps main's warning about backups stored only on the server's disks.
- Fleet entries stay Hetzner's, and Hetzner's behaviour doesn't change.
- The control plane gains two small clients. The agent and the agent build don't change.
