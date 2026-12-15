# 0139. Previews per pull request

- Status: Proposed
- Date: 2026-12-15

## Context

The PRD's signature experience 5, "Previews for everything", says any pull request, multi-service Compose apps included, gets its own environment, URL and seeded database, posted back to the pull request, and that it sleeps when idle and is destroyed on merge. The Deploy row "A preview per PR, including Compose stacks, seeded from a DB snapshot, with a TTL" is P1 Team, the routes section asks for wildcard routes for previews, and the connections section says previews link staging's connections or get credentials of their own made through an integration ([ADR 0099](0099-every-kind-of-thing-an-app-needs-met-the-same-three-ways.md)). None of it is built.

What exists already:

- **Builds from Git and deploy on push** ([ADR 0046](0046-builds-from-git.md)). A push reaches `internal/control/githooks`, through a repository's own hook (`/hooks/git/<id>`) or the GitHub App's one webhook (`/hooks/github/<id>`, [ADR 0098](0098-connecting-github-as-an-app.md)). The handler checks the signature, records the delivery once, resolves the configured deploy branch to a commit, plans `DeployService` and applies it as the hook's maker, with that person's role read again for each push ([ADR 0049](0049-roles-and-invites-by-project.md)). A plan that `needsPerson` waits for a person. Deploys resolve a branch again when they plan (`internal/control/services/services.go`, `internal/revision/builds.go`), and cancelling covers only builds still queued.
- **The GitHub App** subscribes to `push` only, with `contents: read`, `metadata: read` and `checks: write`. Check runs go out through `ci_status_outbox` in `internal/control/cistatus` ([ADR 0111](0111-ci-deploys-of-prebuilt-images.md)), whose records need a CI deploy and a deploy token bound to a repository. When deliveries don't arrive, `internal/control/gitproviders` polls for pushes, and any delivery that arrives stops the polling.
- **Environments** are resources in a project, named by DNS label, with containers named `<project>.<environment>.<service>-<n>` ([ADR 0035](0035-containers-named-after-their-environment.md)) and their own Compose project, networks and volumes. An environment is protected or open ([ADR 0049](0049-roles-and-invites-by-project.md)). Deleting one takes its contents only when the same change deletes them ([ADR 0036](0036-deleting-a-project-takes-its-environments.md)). A Compose file is imported as several services in one environment.
- **Volumes are kept when deleted.** The agent keeps a deleted volume for 7 days (`internal/resource/volume`, `KeepFor`), and a volume made again under the same scope and name gets its kept data back, which is how undo restores data.
- **Seeding a new database** ([ADR 0106](0106-restoring-a-backup-to-a-new-database.md)). Its public path is for catalog database entries only and makes a new project on the backup's server, with copies of the original's secrets, as the dump carries the original's roles and password hashes. Under it, the agent's seed primitive (`internal/backup/seed.go`, `JudgeSeed` and `SeedNew`) restores a whole-volume backup that is on the same server into a new, empty volume before the container first starts.
- **Shared DNS-01 wildcard certificates** ([ADR 0088](0088-certificates-by-dns-01-and-wildcard-domains.md)), DNS providers ([ADR 0136](0136-provider-neutral-dns-and-hetzner-dns.md)) and publishing a route's domain when it's added ([ADR 0104](0104-adding-a-domain-publishes-it.md)). A `Route.domain` takes no wildcard. Free test addresses under sslip.io need no DNS provider ([ADR 0132](0132-free-test-addresses.md)).
- **The mock** `design/mocks/App-Previews.dc.html` (phase 3) shows an app's Previews tab: a summary line, one card per pull request (number, title, branch, author, URL, database seed, last activity with sleep state, when it closes), the preview rules, and recently closed previews.

Three things shape this record. A pull request runs code nobody in Dockwell has reviewed, written by someone who may have no Dockwell access at all; write access to a repository is not permission to deploy, nor to read Dockwell's secrets. Deleting things without a person is new for the engine and has to be provably limited to what a preview made. And a preview must wake while the control server is away.

## Decision

### 1. Lifecycle

- **The GitHub App's `pull_request` events select pull requests for previews.** `opened`, `reopened`, `ready_for_review` and `synchronize` ask for a preview at the new head; `closed`, merged or not, ends it; `labeled` and `unlabeled` matter when the rules ask for a label. Labels only select which pull requests are considered. They never authorize anything (section 7).
- **A plain push hook opens no preview.** It can't say which pull request a commit belongs to, whether it is open, or whether it came from a fork. A person can preview a branch by hand (section 6). GitLab and Gitea are left for a later record.
- **Each event is a hint. Reconciliation is the truth.**
  - **Pending work is durable.** The transaction that records a delivery (`RecordGitHookDelivery`, which still drops replays) also writes a `preview_reconcile` row: repository ID, pull request number, and why. A worker takes rows with backoff and deletes one only when its reconciliation finished. A failed GitHub read leaves the row for the next try, so no close or push is lost.
  - **Before acting,** the worker checks that the App's installation still exists, still lists the repository by its numeric ID, and still reaches the policy's project, and then reads the pull request (`GET /repos/{owner}/{repo}/pulls/{number}`): open or closed, base repository ID, head repository ID, head commit, labels, draft.
  - **Periodic reconciliation,** separate from push polling, runs every 10 minutes for every repository with an active preview, whether or not deliveries arrive. It lists open pull requests. A preview whose pull request is missing from the list is never closed from the list alone: the worker reads that pull request on its own, and only an answer that says closed, or a 404 while the same installation still reads the repository, closes it. A short page, a permission error or a timeout changes nothing.
  - **No permission, no discovery.** Without `pull_requests: read` on the installation, pull request previews are off for its repositories, and the policy sheet says why with the fix (section 6). Branch previews still work.
- **Generations.** Each time a pull request gets a preview, from nothing, it is a new generation, numbered from 1 for that pull request. A reopen, or a new head after expiry, is a new generation with nothing of the old one (section 2).
- **Tombstones.** A closed or expired generation keeps its `previews` row with its last head commit, reason and time. Reconciliation never opens a new generation for an expired preview at the head it expired with: only a new head commit, or a person, does.
- **A new head** is a new deploy of the same generation, in one lane per preview, one deploy at a time, a newer head replacing one still waiting. It deploys only once authorized (section 7). The build of the commit it replaces is cancelled, queued or running.
- **Close or merge** tears the preview down (section 2).
- **Expiry.** A preview lives 7 days after its last deploy by default, settable per policy from 1 to 30 days, then tears down as on close.
- **The source environment** is the one the policy is on. The default offered when turning previews on is the project's environment named `staging`, otherwise its only open environment. A protected source works, with section 3's and section 7's limits.

### 2. Model, provenance and teardown

- **A preview is an environment** with `Environment.preview` (`PreviewSource`): the source environment's ID, the repository's ID, the pull request's number, the generation, and the base and head repository IDs. The engine writes it; any request that sets or changes it, through any call, is refused, and a generic edit of the environment keeps it as it is. Everything that works on environments works on previews: names, roles, narrowing, Activity, lists.
  - **Its name** is `pr-<number>` for generation 1 and `pr-<number>-<generation>` after, shown as "PR #482". When one project has policies for more than one repository, the name begins with the repository's name, cut so the label stays within 63 bytes. A new name per generation means a reopen never meets the old generation's resources under the same scope and name, which the engine would otherwise reuse.
  - **Why not a new resource kind:** it would repeat names, roles, narrowing, deletion and lists that environments have.
- **The policy lives on the source environment** as `Environment.previews` (`PreviewPolicy`): repository ID, selection (every pull request, or a label; drafts skipped by default), the preview server, the zone, the seed choice, time to live, sleep, limits, and the effective editor (section 7). It holds no secret material: values for previews are opaque references to sealed records stored apart (section 7), so the environment kind stays unsealed and every reader of environments (`internal/scope`) keeps reading it as today.
- **Every change is planned by one preview planner,** in `internal/revision`, and only the engine calls `store.DB.Revise`. The planner is the only way to change anything in a preview environment: `DeployService`, `ProposeChange` and undo on a resource in a preview environment are refused, with the fix: **Redeploy** or **Close** on the preview. Those, and opening, go through the authorization gate in section 7.
- **Specs come from an allowlist,** never from a copy of the source spec with fields taken out. For each service of the source environment, the planner builds a new spec from:
  - the image by digest, or the build settings (repository, context, Dockerfile, build target, plain build arguments) at the authorized commit for a service that builds from the pull request's repository;
  - command, entrypoint, working folder, user, health check, the ports the service listens on inside its network, and the memory limit (512 MiB where the source has none);
  - plain variables, which aren't secret;
  - named volumes, each new and owned by the preview;
  - links and derived values rebuilt against the preview's own resources (its own database, its own private names), never pointing at the source's.
  - **Never copied, and no approval adds them:** hidden inline values, secret references, registry logins, BuildKit secrets, deploy keys, published host ports, TCP and UDP routes, bind mounts, taken-on or external volumes, volume driver options, external networks, host networking, privileges, capabilities, devices, the Docker socket, and any approved host access. A source service that can't run without one of them is left out, and the plan says which, in fact, consequence and fix form. Install-admin and passkey gates stay as they are and can't be met by a preview approval.
  - **Builds fetch with the App,** a token for that one repository and `contents: read`, as builds do today. Previews don't build from repositories that only a deploy key reaches.
  - Backup schedules, scheduled tasks, uptime checks and alert rules aren't copied, and default alert rules skip preview environments.
- **Provenance.** Each resource the planner creates gets a `preview_resources` row: resource ID, environment ID, generation, the change that made it, and its storage identity where it has one. The engine writes it in the transaction that commits the create, from the planner's own output. It is never read from a request, never changed after, and a resource without it is not the preview's.
- **Storage identity per generation.** A preview volume's identity on the agent is its environment ID, generation and volume ID, carried in the step and written on the Docker volume as a label. The agent:
  - creates it only when no volume, kept or live, already has that name, so nothing comes back from a kept copy;
  - removes it at once, without keeping it, only after checking that the volume's label is the identity the step names and that no container, running or stopped, mounts it;
  - removes a preview container together with its anonymous volumes, after checking their labels;
  - treats a missing volume with that identity as already removed, so an interrupted teardown can run again; a volume under that name with another identity makes the step stop and wait for a person.
  - An agent that doesn't advertise this (`Hello.preview_storage`) can't run previews: the planner refuses its server, with the fix to update the agent.
- **Teardown.** Close and expiry plan one change that deletes the preview environment and everything in it.
  - At apply, the engine checks the plan again, expanded as it will run (contents, shared databases, links): every resource it deletes has a provenance row for this environment and generation; nothing in the environment lacks one; no link, mount, route or move from outside the environment points into it; and its only outside effects are the DNS records of its own routes and credentials its provenance lists.
  - Only those provenance deletions lose their destructive reason, and the volumes aren't kept. Every other reason a plan needs a person stays. Anything that fails a check, or can't be decided at apply, leaves the plan waiting for a person, with what failed.
  - Teardown runs as the system, limited to this environment's provenance, since removing a preview never widens anyone's access. It is not undone: **Open again** plans a new generation.

### 3. Data

- **Seed choices per policy:** none (the default), or the newest eligible backup of the source environment's database. "Empty schema" is none: Dockwell can't tell an app's migrations apart from its data.
- **Who gets a seed:** a pull request whose head is in the base repository, at a commit authorized with the `seed` capability (section 7). A fork's preview is never seeded from a backup.
- **A preview seed planner,** built on the agent's seed primitive and not on ADR 0106's catalog path:
  - **Discovery:** a database service of the source environment is one whose image is an official engine image the backup code knows (`kindOfImage`) and that has one data volume. Each is seeded on its own.
  - **Supported:** whole-cluster dumps of PostgreSQL, MySQL and MariaDB (`pg_dumpall`, `--all-databases`), restored into a preview database of the same image digest the source runs.
  - **Falls back to an empty database,** with a note naming the reason: MongoDB, Redis, Valkey and ClickHouse; copies of files; one-database dumps of an app's database on a shared server; a backup whose engine release isn't the preview's; and a database the source reaches on another project or server.
  - **Backup selection:** the newest completed backup of that service's data volume, whose record says its environment was open when it was taken. Backups from before that record existed, or whose origin can't be read, are refused. So is any backup taken while its environment was protected, whatever the environment is called or has become since.
  - **Placement:** the primitive reads a backup on its own server, so a seeded database runs on the server that holds its backup, when that server is allowed for previews. Otherwise it starts empty and the card says why. Copying backups across servers is an open question.
- **Restored in isolation, then made the preview's own,** before anything reaches it:
  1. The database starts on a network of its own, with no other container, no route and no link.
  2. The planner's seed step loads the dump, then removes the imported logins: PostgreSQL roles with `LOGIN` are dropped or set `NOLOGIN` with no password, except the bootstrap superuser, whose password is set to a new generated one; for MySQL and MariaDB, every imported account but the bootstrap `root` is dropped, and `root`'s password is set anew.
  3. The step checks that no imported login can still sign in, then the preview's own app users are made through its links, with generated passwords.
  4. Only then is the database joined to the preview's network.
  - No source password is copied into the preview's secrets, so no preview credential works against staging, and staging's credentials don't work against the preview.
- **What is refused or capped:**
  - A protected environment's backups, always.
  - **Transfer size,** the backup's stored size: 2 GiB by default, up to 20 GiB set by an admin.
  - **Restore admission,** apart from the cap: the room needed is the dump's unpacked size from its manifest times a factor per engine for indexes and working space (3 for PostgreSQL, MySQL and MariaDB), plus a reserve of 10% of the filesystem or 2 GiB, whichever is more, on the filesystem that holds Docker's volumes. The control plane reserves that room per server in a `preview_seed_reservations` row, counting seeds under way, and the agent checks free space again before writing and refuses if it isn't there. A seed that doesn't fit leaves the database empty and says why.
- **Credentials:** every preview database password is generated at plan time into the preview's own secrets, deleted at teardown. Integration credentials ([ADR 0099](0099-every-kind-of-thing-an-app-needs-met-the-same-three-ways.md)) made for a preview are listed in its provenance and revoked by the teardown plan.

### 4. Routing and browser isolation

- **One zone per policy,** such as `preview.example.com`, with one shared wildcard certificate for `*.preview.example.com` ([ADR 0088](0088-certificates-by-dns-01-and-wildcard-domains.md)). Making the certificate takes an admin, in the same plan that turns previews on.
- **Host names are concrete,** one label under the zone so the wildcard covers them: `pr<number>-g<generation>-<service>-<h>`, where `<h>` is 6 hex digits of the SHA-256 of the project's and repository's IDs. For example `pr482-g1-web-3f9a1c.preview.example.com`. The service part is cut first to keep the label within 63 bytes and the whole name within 253. The planner checks the name against every route and published name on the install before it publishes, and a collision leaves the preview waiting with the reason. A new generation never reuses a name, so browser state of an old generation doesn't carry over.
  - **Why concrete names:** `Route.domain` and the ingress take concrete names, a gone preview's name answers nothing, and per-name publishing ([ADR 0104](0104-adding-a-domain-publishes-it.md)) cleans up after itself. The PRD's "wildcard routes for previews" is met by the wildcard certificate.
  - The mock's shorter `pr-482` host names are updated to this form in slice 2.
- **Browser isolation the install enforces:**
  - The zone may not be, contain or sit under the panel's domain, nor any route domain outside previews. That is checked when previews are turned on, and adding a non-preview route under a preview zone is refused.
  - The ingress removes the `Domain` attribute from every `Set-Cookie` header on preview routes, so an app's cookies are host-only and never reach another preview.
  - Preview routes add `X-Robots-Tag: noindex`.
- **Isolation between previews:** each has its own networks, and its routes go only to its own containers.
- **Without a DNS provider,** branch previews by hand may use a free test address ([ADR 0132](0132-free-test-addresses.md)) with an HTTP-01 certificate per name, at most 5 new names a week per install. A rate-limit answer from the CA leaves the preview without a certificate and says so, with the fix: connect a DNS provider. Pull request previews need a zone with a DNS provider.

### 5. Sleep, expiry and limits

- **Time to live** as in section 1.
- **Count:** 5 previews per project at once by default, up to 20, asleep ones counted. One over the limit waits for a slot, oldest first, and says so.
- **Idle sleep with wake on request, decided on each server.** A preview with no request for 30 minutes (10 minutes to 24 hours, or off) sleeps: its containers stop and stay, with their volumes. The next request wakes it.
  - **Per-server allocations.** The policy gives each preview server a memory allocation for the project's awake previews (4 GiB by default). It reaches the agent in its desired state ([ADR 0054](0054-the-agent-keeps-its-desired-state.md)) as a `PreviewAllocation`, and each preview service carries `sleep_after` in its spec. The agent alone admits wakes against its allocation, so a wake works while the control server is away. A wake that would go over puts the least recently used awake preview on that server to sleep first.
  - **The waker.** The agent points a sleeping preview's routes at a waker it listens with on loopback. The waker starts only containers the agent itself put to sleep, at most once every 30 seconds per preview, answers `503` with `Retry-After: 5` and a short page that reloads, and points the routes back once health checks pass.
  - **Stopped stays stopped.** A container a person stopped is marked so in the agent's state, and the waker never starts it.
  - **Durable and reported.** The agent keeps sleep state and last request times in its data folder, so a restart keeps them. It sends changes on its stream as they happen, not only in `Hello`, and the control plane reconciles from a full report after each reconnect.
  - **Activity:** the agent reads the ingress's per-host request counts every 30 seconds.
  - **Not a revision:** sleeping and waking change no spec, like a restart. Activity shows them as events.
  - **A memory cap on the control plane** would need the control plane to wake previews, so it is not used.

### 6. Posting back

- **A check run per generation and head commit,** through `checks: write`. The outbox gains a preview origin: a record names the preview, the generation and the head commit, and the policy's repository ID and installation stand in for a deploy token's bound repository, checked by the worker before it calls GitHub. The check run is created once (`POST`), its GitHub ID kept, and updated by that ID. Its `external_id` is `preview:<environment ID>:<generation>:<commit>`, so a lost ID is found again by listing the commit's check runs. A new head gets a new check run, as GitHub doesn't move one to another commit. A fork waiting for approval gets one too, as the origin no longer needs a token.
- **One comment per pull request,** made once, edited in place, and found again by a hidden marker in its body if its ID is lost: each route's URL, the commit it runs, the seed and its age, and when it sleeps and expires. It needs `pull_requests: write`.
- **The App needs more:** the `pull_request` event and `pull_requests: write`. GitHub has no API to change a manifest-made App's permissions, so the GitHub card and the policy sheet say what's missing and link to the App's permissions page; each installation's owner then accepts. Dockwell reads what each installation granted (`github_installations.permissions`).
- **Without the App,** the Previews tab, the CLI and Activity show each preview's URL and state, and a person opens a branch preview by hand: **Preview a branch** resolves the branch to a commit, shows it in the plan, and deploys that commit. It moves to a newer commit only when a person redeploys it.

### 7. Authorization and secrets

- **Nothing deploys without a Dockwell user's authorization.** A preview deploys a commit only when a Dockwell user who may deploy in the source environment has authorized that exact commit, in one of two ways:
  - **as the author:** the delivery that introduced the commit is signed and names its sender by GitHub's numeric user ID, and that ID is linked to the Dockwell user's account (section 8). A commit found only by polling has no sender, so it needs an approval;
  - **by approving it,** on the preview's card or with `dockwell previews approve`, with a passkey for a fork's commit.
- **What an authorization binds:** base repository ID, head repository ID, pull request number, generation, the exact commit, the policy's revision, and the capabilities granted: `deploy`, and for a same-repository head only, `shared-values` and `seed`, each chosen on the approval sheet. Every build, retry and redeploy of that generation is pinned to that commit, never to the branch. A new head, a reopen or a new generation needs a new authorization. A changed policy revision makes the next deploy ask again.
- **Checked at each boundary.** Planning, applying, each retry, each reconciliation step and each scheduled action run as a principal scoped to the policy. In the same transaction as the revision, the engine checks: the policy's revision, the source environment's revision and protection, the effective editor still holding deploy rights in the source with grants no narrower than when they last saved the policy, and an authorization matching the commit and capabilities. Anything stale leaves the plan waiting, with the reason. Teardown is the one action that needs none of this (section 2).
- **The effective editor** is the person who last saved the policy, with their grants at that time, kept with the policy. If they lose deploy rights in the source or their grants narrow, previews stop deploying and the tab says why, with the fix: another person saves the rules to take them over. Existing previews keep running until close or expiry.
- **No secrets by default,** for any pull request. A preview gets generated credentials for its own databases and nothing else.
  - **Shared with previews.** An admin can mark a variable, secret or connection of the source environment "Shared with previews" (for a connection, the ADR 0099 sharing state). The mark is a sealed record outside the environment spec, and the policy holds only an opaque reference to it.
  - **Who gets shared values:** only a generation whose head is in the base repository, at a commit authorized with `shared-values`. Never a fork.
  - **When the source becomes protected,** marks made while it was open stop applying: the system plans the removal of shared values from every preview of it, previews stop seeding, and an admin must mark values again.
  - Registry logins and deploy keys are never shared.
- **A preview environment is always open** and can't be protected.

### 8. Surfaces

- **API,** a new `proto/dockwell/v1/preview.proto` with `PreviewService`:
  - `ListPreviews` (by project, app or source environment) and `GetPreview`;
  - `OpenPreview` (a branch, or a new generation for a pull request), `ApprovePreview` (one commit and its capabilities, with a passkey step-up for a fork), `RedeployPreview`, `ClosePreview`, `WakePreview`, `SleepPreview`;
  - `PlanPreviewPolicy` (the rules, as a change of the source environment, saying what it needs: a wildcard certificate, App permissions, an admin), and `SharePreviewValue` (the admin's mark);
  - `LinkGitHubAccount`, through the App's user authorization, keeping GitHub's numeric user ID on the Dockwell user.
  - `Preview` says its pull request (number, title, author, head branch and commit, fork), generation, state, URLs, seed and its age, last request, sleep state, expiry, and why it waits when it does.
- **CLI,** generated from the API: `dockwell previews list`, `open --branch <name>`, `approve <pr>`, `redeploy <pr>`, `close <pr>`, `wake <pr>`, and `dockwell previews rules <environment>`.
- **Panel,** as the mock has it:
  - **App · Previews tab:** the summary line, then one card per preview with number, title, branch, author, URL, database ("Staging backup, taken 13:40" or "Empty"), last activity ("Awake, sleeps at 14:48", "Asleep, wakes on request", "Building on hz-2"), and when it closes. Its one action fits its state: **Open**, **Build log**, or **Approve**. Redeploy, sleep, wake and close sit in its menu.
  - **The approval sheet** shows the commit, its files, who pushed it, and the capabilities with their defaults (deploy on; shared values and seed off, and absent for a fork).
  - **Preview rules** below the cards, each row a picker with its default chosen, and **Edit** opening the plan sheet.
  - **Empty states** are one line with an action: "Previews need GitHub connected as an app" with **Connect GitHub**, or **Preview a branch**.
  - **Elsewhere:** the project page lists previews last among its environments, as **Previews**; the environment picker shows them last; the command bar finds them by number ("pr 482"); a person's profile has **Link GitHub account**.

### Open questions

1. **Access to a preview.** Previews are public URLs with `noindex`. Recommendation: a later per-policy switch that puts them behind a Dockwell sign-in, reusing [ADR 0061](0061-opening-an-apps-web-ui-through-the-panel.md)'s gate; public by default, as reviewers outside Dockwell need the link.
2. **Seeds across servers.** Recommendation: copy the chosen backup to the preview server through the agents' existing transfer path, in a later slice, keeping the same eligibility and admission checks.
3. **More engines and one-database dumps.** Recommendation: MongoDB next, with user removal through `dropAllUsersFromDatabase`; one-database dumps once a role-free load exists for them.
4. **Seeding from production with masking.** Recommendation: keep it refused; a later record could allow a masked copy an admin reviews.
5. **Build pressure.** Recommendation: preview builds queue behind deploys and take one build slot per project at a time; revisit with `make small-host` numbers.
6. **GitLab, Gitea and Forgejo.** Recommendation: a later record, reusing the generation, authorization and reconciliation model with merge request events and commit statuses.

### Slice plan

Numbers: proto block **750 to 759** for fields added to shared messages in `proto/dockwell/v1/*.proto`, `proto/dockwell/resource/v1alpha1/specs.proto` and `proto/dockwell/agent/v1/agent.proto` (ADR 0138 holds 740 to 749; nothing on main or on a branch active this month uses 740 to 899). Messages this record adds number from 1. Each slice takes the next free migration number when it lands, `0083` on today's main. Each slice ships alone and leaves nothing half on.

1. **Slice 1: branch previews by hand, with provenance and verified teardown.**
   - Proto: `Environment.preview = 750` (`PreviewSource`, engine-written); `Volume.storage_identity = 750` in `specs.proto` (engine-written); `Plan.preview_teardown = 750`; `ChangeSummaryKind` 750 to 752; `EventKind` 750 and `Event.preview = 750`; `Backup.environment_protected = 750`; agent `Hello.preview_storage = 750` and the volume step's identity field 750; new `preview.proto` with `ListPreviews`, `GetPreview`, `OpenPreview` (branch), `RedeployPreview`, `ClosePreview`.
   - Migration: `previews`, `preview_resources`, and `backups.environment_protected`, written from then on so slice 4 has eligible backups.
   - Packages: `internal/revision` (the preview planner and allowlist builder, provenance writes, the refusal of other changes in preview environments, the teardown check at apply), `internal/resource/volume` and `internal/agent` (storage identity, verified immediate removal, anonymous volumes), `internal/ingress` (`Set-Cookie` without `Domain`, `noindex`), `internal/control/previews` (new: handler, teardown, name collision check), `internal/backup` (protection at capture), CLI.
   - Tests: the allowlist over a source with hidden inline values, a BuildKit secret, a private registry, a taken-on volume and the Docker socket, checking specs and build inputs for the first and a later commit; forged `Environment.preview` and provenance through every edit call; teardown with a volume added by hand and edited later, a moved database, a cross-project link, a mixed destructive change, and an attachment made between plan and apply, each waiting for a person; close and reopen within 7 days getting empty volumes; a volume replaced out of band; an interrupted teardown run again; an old agent refused. Real Caddy for the cookie rewrite.
   - The person opening a branch preview authorizes its commit by doing so, with their own rights. No GitHub events, seeds or shared values yet.
2. **Slice 2: pull request previews from GitHub.**
   - Proto: `Environment.previews = 751` (`PreviewPolicy`, references only); `PlanPreviewPolicy`, `ApprovePreview` with `StepUpAction` 750; `Preview` waiting reasons.
   - Migration: `preview_reconcile`, `preview_authorizations`, and the outbox's preview origin.
   - Packages: `internal/control/githooks` (`pull_request` events, the reconcile row in the delivery's transaction), `internal/control/gitproviders` (periodic reconciliation independent of push polling, per-PR confirmation, discovery off without permission), `internal/control/github` (pull request reads, the App's new event and permission), `internal/revision` (the scoped principal and the transactional checks at each boundary, commits pinned through builds and retries), `internal/control/cistatus` (preview check runs), `internal/control/previews` (generations, tombstones, expiry, count limit, the zone and wildcard checks), and the panel's first Previews tab with cards and the approval sheet.
   - Tests: a repository writer with no Dockwell grants opens a pull request, gets the label, force-pushes, and nothing deploys; a force-push between approval, planning and the agent's fetch builds only the approved commit; close and reopen at the same commit asks again; a direct redeploy, `ProposeChange` and undo on a preview are refused; the editor revoked, narrowed, and staging protected at each queue boundary; a failed GitHub read retried; a lost close found by periodic reconciliation; a short or failed listing closing nothing; expired previews not reopened at the same head; check runs recovered by `external_id`.
   - e2e: `web/e2e/previews-flow.ts` against a GitHub stand-in: turn on previews, a pull request waits, approve, it deploys, a push waits again, close tears it down; desktop and phone.
3. **Slice 3: shared values, linked authors, rules editor and the comment.**
   - Proto: `SharePreviewValue`, `LinkGitHubAccount`, and the comment's ID on the `previews` row.
   - Migration: `preview_shared_values` (sealed, referenced by ID) and `github_identities`.
   - Packages: `internal/control/previews`, `internal/control/connections` (the ADR 0099 sharing state and per-preview integration credentials revoked at teardown), `internal/control/github` (user authorization, comments), `internal/revision` (removing shared values when a source becomes protected), panel (rules editor, sharing marks, profile link).
   - Tests: shared values reaching only same-repository heads authorized with `shared-values`; a fork never getting them; a linked author's push deploying while an unlinked pusher's waits; protection removing shared values; existing readers of environments unchanged with a policy holding references.
   - e2e: the previews flow gains a linked author and a shared value.
4. **Slice 4: seeds.**
   - Proto: the policy's seed fields and `Preview.seed`.
   - Migration: `preview_seed_reservations`.
   - Packages: `internal/revision` (the preview seed planner, discovery, selection, placement), `internal/backup` and `internal/agent` (isolated restore, login removal per engine, the free-space recheck).
   - Tests, on real Docker: an imported Compose stack with PostgreSQL, and MySQL and MariaDB; every preview credential failing against staging and staging's failing against the preview; no imported login left; a backup on another server, a different preview server, a one-database dump and a different engine release each falling back to empty; a backup taken while protected, and one from before the protection record, refused; two seeds racing for one server's room.
5. **Slice 5: sleep and wake.**
   - Proto: `Service.sleep_after = 752` in `specs.proto`; the agent's desired state gains `preview_allocations = 751` (`PreviewAllocation`); agent `Hello.preview_sleep = 751` and a stream message for sleep changes at 752; `WakePreview` and `SleepPreview`.
   - Packages: `internal/agent` (the waker, allocation admission, durable sleep state, request counts), `internal/ingress` (routes to the waker and back), `internal/control/previews` (allocations, reconciling after reconnect).
   - Tests: wake on request with the control server stopped; a request flood starting a preview once; an allocation putting the least recently used preview to sleep; a person-stopped container never woken; sleep state across an agent restart and a reconnect. `make budgets` and `make small-host`, as the waker is in the agent build.
   - e2e: the previews flow gains sleep and wake.

## Alternatives considered

- **A new preview resource.** Rejected: it would repeat names, roles, narrowing, deletion and lists that environments have.
- **Trusting same-repository pull requests.** Rejected: write access to a repository isn't permission to deploy or to read Dockwell's secrets, and labels can be applied by people with no Dockwell access.
- **Opening previews from push hooks.** Rejected: a push has no pull request, fork flag or close.
- **Inferring ownership from the latest change.** Rejected: a later change hides how a resource got there. Ownership is written once, at creation.
- **Copying the source spec and removing fields.** Rejected: every new field would be copied until someone remembered to remove it. An allowlist fails closed.
- **ADR 0106's catalog restore for seeds.** Rejected: it is for catalog database entries, makes a project on the backup's server, and copies the source's credentials.
- **A wildcard route and wildcard DNS record.** Rejected for now: the ingress takes concrete names, and a wildcard record answers for previews that are gone.
- **Memory admission on the control plane.** Rejected: previews must wake while it is away.
- **GitHub Deployments instead of a comment.** Rejected for now: it needs `deployments: write`, and a check run already carries the URL.

## Consequences

- With the App, a team gets a preview per pull request, its URL on the pull request, built from an authorized commit and torn down on close, merge or expiry.
- Every pull request deploy waits for a Dockwell user until authors link their GitHub accounts, which slice 3 brings. That is slower than trusting the repository, and it is what keeps unreviewed code from Dockwell's secrets.
- The engine gains one narrow way to delete without a person, bound to provenance it wrote itself and checked again at apply. It needs its own tests and review.
- The agent gains removal by storage identity and, in slice 5, a waker and per-server admission, which `make budgets` has to measure against the 40 MB idle limit.
- Existing GitHub Apps need their owners to accept new permissions before pull request previews work; until then the panel says what's missing, and branch previews work.
- Seeds cover PostgreSQL, MySQL and MariaDB whole-cluster dumps on the backup's server; everything else starts empty and says why.
