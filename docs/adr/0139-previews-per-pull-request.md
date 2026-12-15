# 0139. Previews per pull request

- Status: Proposed
- Date: 2026-12-15

## Context

The PRD's signature experience 5, "Previews for everything", says any pull request, multi-service Compose apps included, gets its own environment, URL and seeded database, posted back to the pull request, and that it sleeps when idle and is destroyed on merge. The Deploy row "A preview per PR, including Compose stacks, seeded from a DB snapshot, with a TTL" is P1 Team, the routes section asks for wildcard routes for previews, and the connections section says previews link staging's connections or get credentials of their own made through an integration ([ADR 0099](0099-every-kind-of-thing-an-app-needs-met-the-same-three-ways.md)). None of it is built.

What exists already:

- **Builds from Git and deploy on push** ([ADR 0046](0046-builds-from-git.md)). A push reaches `internal/control/githooks`, either through a repository's own hook (`/hooks/git/<id>`) or through the GitHub App's one webhook (`/hooks/github/<id>`, [ADR 0098](0098-connecting-github-as-an-app.md)). The handler checks the signature, records the delivery once (`RecordGitHookDelivery`, so a replay does nothing), resolves the branch to a commit, plans `DeployService` and applies it through `ApplyChange` as the hook's maker, with that person's role read again for each push ([ADR 0049](0049-roles-and-invites-by-project.md)). A plan that `needsPerson` (destructive, host access, as good as root, or changing who reaches a server) waits for a person. One lane per service runs one deploy at a time, and a newer push takes the place of one still waiting.
- **The GitHub App** subscribes to `push` only, with `contents: read`, `metadata: read` and `checks: write`. Check runs go out through the durable `ci_status_outbox` in `internal/control/cistatus` ([ADR 0111](0111-ci-deploys-of-prebuilt-images.md)). When deliveries don't arrive, Dockwell polls. Deploy keys cover private repositories over SSH ([ADR 0113](0113-ssh-deploy-keys-for-private-git.md)).
- **Environments** are resources in a project, named by DNS label, with containers named `<project>.<environment>.<service>-<n>` ([ADR 0035](0035-containers-named-after-their-environment.md)) and their own Compose project, networks and volumes by environment ID. An environment is protected or open ([ADR 0049](0049-roles-and-invites-by-project.md)). Deleting one is refused while anything lives in it, unless the same change deletes that too ([ADR 0036](0036-deleting-a-project-takes-its-environments.md)). A Compose file is imported as several services in one environment, so a Compose app is already its environment's services.
- **Restoring a backup into a new database** ([ADR 0106](0106-restoring-a-backup-to-a-new-database.md)): one change makes the new database, in another environment than the backup's, and fills its new volume on the create step, with copies of the original's secrets.
- **Shared DNS-01 wildcard certificates** ([ADR 0088](0088-certificates-by-dns-01-and-wildcard-domains.md)), DNS providers ([ADR 0136](0136-provider-neutral-dns-and-hetzner-dns.md)) and publishing a route's domain when it's added ([ADR 0104](0104-adding-a-domain-publishes-it.md)), in `internal/control/publish` and `internal/ingress`. A `Route.domain` takes no wildcard. Free test addresses under sslip.io work without any DNS provider ([ADR 0132](0132-free-test-addresses.md)).
- **The mock** `design/mocks/App-Previews.dc.html` (phase 3) shows an app's Previews tab: a summary line ("3 open · 1 awake · 2 of 5 slots free"), one card per pull request with its number, title, branch, author, URL, database seed, last activity with sleep state, and when it closes, then the preview rules (create for, limit, database, sleep, domain, close) and a short list of recently closed previews.

What is missing is the thing that opens, updates, sleeps and destroys an environment for each pull request, and says so on the pull request.

## Decision

### 1. Lifecycle

- **The GitHub App's `pull_request` events open previews.** A pull request `opened`, `reopened` or `ready_for_review` (when drafts are skipped) opens one; `synchronize` updates it; `closed`, merged or not, destroys it; `labeled` and `unlabeled` open or destroy it when the rules ask for a label. A plain push hook can't say which pull request a commit belongs to, whether it is still open, or whether it came from a fork, so it opens no preview. GitLab merge request events through a GitLab connection follow in slice 4 with the same rules. Without either, a person can open a branch preview by hand (section 6).
  - **Why the App and not pushes:** the close signal, the fork flag and the pull request's number all come from the event, and the App's token can read the pull request again before acting. A push alone would leave previews that never close.
- **Each event is a hint, never the truth.** Deliveries can arrive late, twice or out of order. The handler records the delivery as push deliveries are recorded, then reads the pull request again from GitHub (`GET /repos/{owner}/{repo}/pulls/{number}`) and acts on its state now: open or closed, head commit, head repository, labels, draft. A delivery for a head commit the preview already runs, or for a closed pull request whose preview is already gone, does nothing.
- **When deliveries don't arrive**, the poller that already checks for pushes ([ADR 0098](0098-connecting-github-as-an-app.md)) also lists the open pull requests of each repository with a preview policy, at most once a minute and within the same per-installation budget, and acts on what changed.
- **A push to the pull request** builds and deploys the new head commit into the preview, in a lane per preview environment, as a push hook does today: one deploy at a time, a newer push replacing one still waiting, and a build of the older commit cancelled.
- **Close or merge** destroys the preview: one change deletes its environment and everything in it (section 2). Reopening opens a new preview from the head as it is then.
- **Expiry.** A preview lives 7 days after its last push by default, settable per policy from 1 to 30 days. Expiry destroys it as close does and says so on the pull request, with how to get it back: push again or reopen it from the panel.
- **What it copies.** A preview copies one environment of the project, its source environment. The default source is the project's environment named `staging` when there is one, otherwise the project's only open environment. A project whose only environment is protected (`production`) can use it as the source, with the limits in sections 3 and 7.

### 2. Model: an environment with a source pull request

- **A preview is an environment** with a new field, `Environment.preview` (`PreviewSource`): the source environment's ID, the repository, the pull request's number, its head branch and head commit, whether it comes from a fork, and when it expires. Everything that already works on environments works on previews unchanged: container and network names, the resolver and role checks, list narrowing, Activity, undo, deletion with its contents, and the plan sheet.
  - **Why not a new resource:** a new kind would need its own naming, roles, narrowing, deletion and lists, all of which environments have. **Why not a kind of environment beside `protection`:** a source pull request carries data (number, commit, expiry), not just a flag.
- **The rules live on the source environment** as `Environment.previews` (`PreviewPolicy`): the repository, which pull requests (every one from the repository, or only those with a label; drafts skipped by default), the server previews run on, the preview zone, the database seed, the time to live, sleep after idle, and the limits. Turning previews on or editing the rules is a revision of the source environment, so a developer can do it for an open environment, and it takes an admin for a protected one. Turning them on for a zone with no wildcard certificate plans that certificate in the same change, which takes an admin ([ADR 0088](0088-certificates-by-dns-01-and-wildcard-domains.md)).
- **One preview per pull request per project.** It is named `pr-<number>`, such as `pr-482`, a DNS label as environment names are. When one project has policies for more than one repository, the name is `<repository>-pr-<number>`, cut to 63 bytes with 6 hex digits of a hash when it would be longer.
- **It copies every service of the source environment,** so a Compose app comes along whole, its database included:
  - a service that builds from the pull request's repository builds the pull request's head commit, with the source's build settings;
  - any other service (an image, a database, a cache, a service built from another repository) runs what the source runs, by digest;
  - each runs one replica, on the policy's server, with the source's memory limit, or 512 MiB where it has none;
  - volumes are new and empty, except a database's when it is seeded (section 3);
  - routes are replaced by preview routes (section 4); published host ports, TCP and UDP routes are left out, and the plan says so;
  - backup schedules, scheduled tasks, uptime checks and alert rules are left out, and the default alert rules skip preview environments;
  - a source service with host access, host networking, or anything `HostAccess` or `AsGoodAsRoot` flags is left out with a plan note in fact, consequence and fix form, unless it builds from the pull request's repository, when the preview waits for a person as such a push waits today.
- **Every create, update and destroy is a change with a plan, applied through `internal/revision`.** Nothing calls `store.DB.Revise` but the engine.
  - **Who applies:** the system, on a trusted event, as the policy. A policy acts with the rights of the person who last changed it, read again for each event, as a hook acts as its maker. If that person no longer may deploy in the project, previews stop and the Previews tab and the pull request say why, with the fix: edit the rules to take them over. A plan that `needsPerson` waits for a person, with one narrow exception below. A fork's preview always waits for a person (section 7).
  - **The teardown exception.** Destroying a preview deletes volumes, so its plan reads as destructive, and `needsPerson` would hold every close for a person. The engine marks a change `Plan.preview_teardown` when every item it deletes is inside one preview environment and was made by that preview's own changes. Such a plan doesn't count as destructive for the system actor, the volumes aren't kept for 7 days as a deleted project's are, and the change's summary names the pull request. Anything else in the same change, or a volume a person attached by hand, takes the exception away.
  - **Undo of a teardown** doesn't bring back data that was a copy. It is offered as **Open the preview again**, which plans a new preview from the pull request's head as it is now, as reopening does.

### 3. Data

- **Three seeds, per policy:** none (each database starts empty, and the app's own migrations run), an empty schema (the same, named as such in the panel, since Dockwell can't tell an app's migrations apart from its data), or the newest completed backup of the source environment's database restored into the preview's new database through [ADR 0106](0106-restoring-a-backup-to-a-new-database.md)'s `into_new` path. The default is the newest backup where the source environment is open and has one, and none otherwise.
- **What is refused:**
  - **A backup of a protected environment.** Production data never goes into a preview, which runs code nobody has reviewed yet. There is no override in this record. The policy sheet offers none or a staging backup instead.
  - **A backup over the size cap,** 2 GiB by default, settable per policy up to 20 GiB by an admin. The preview opens with an empty database and the pull request says why, with the fix: seed from a smaller backup or raise the cap.
  - **A server without room:** the restore needs twice the backup's size plus 1 GiB free on the preview server. Otherwise the preview waits for room, and the alert names the server.
  - **A backup older than 7 days** is used, but the card says how old it is.
- **Credentials:**
  - **Generated per preview.** A database seeded empty gets new passwords made at plan time, in the preview environment's own secrets. App users made per app (an app's own `<app>_app` PostgreSQL user) are made by the preview's own links, as in any environment.
  - **A restored seed** keeps the copies of the source's database secrets that [ADR 0106](0106-restoring-a-backup-to-a-new-database.md) makes, as the dump carries the roles' password hashes. They are the preview's own secrets and never shared, so nothing done in the preview changes staging's.
  - **Connections** follow [ADR 0099](0099-every-kind-of-thing-an-app-needs-met-the-same-three-ways.md): a preview links staging's connection only where an admin marked it "Shared with previews", or gets one made through an integration for it (a bucket and key, a Supabase branch), deleted with the preview. Otherwise the need stays unmet, and a required one keeps the preview from opening, which the pull request says.
  - **Revoked with the preview:** its secrets are deleted in the teardown change, integration credentials are revoked by the same plan, and its database volume goes with it.

### 4. Routing

- **One preview zone per policy,** such as `preview.example.com`, with one shared wildcard certificate for `*.preview.example.com` ([ADR 0088](0088-certificates-by-dns-01-and-wildcard-domains.md)). The default zone is `preview.` under the first zone a DNS provider covers. The panel refuses a zone that reaches the panel's own domain, as ADR 0088 already refuses such certificates.
- **Each preview route has a concrete host name,** not a wildcard route: `pr-<number>-<service>-<project>.preview.example.com`, such as `pr-482-api-shop.preview.example.com`, one label under the zone so the wildcard covers it. A label over 63 bytes is cut and ends in 6 hex digits of its SHA-256, as ADR 0132 does. The service part names each source service that has a route, so a Compose app with a web and an admin route gets two names.
  - **Why concrete names:** `Route.domain` and the ingress already take only concrete names, the certificate is already shared, and a dead preview's name then answers nothing. The PRD's "wildcard routes for previews" is met by the wildcard certificate, without wildcard routing.
  - **Why the project and service are in the name:** two projects can share a zone and a pull request number, and the mock's shorter `pr-482` would collide. The mock is updated in slice 3.
- **DNS:** each preview route is published like any route added with a domain ([ADR 0104](0104-adding-a-domain-publishes-it.md)), one record per name, deleted with the route. With no DNS provider, a preview gets a free test address instead ([ADR 0132](0132-free-test-addresses.md)), with an HTTP-01 certificate per name.
- **Isolation:** each preview has its own Compose project and networks by environment ID, so its services reach their own database by its private name and never another preview's. Routes go only to their own environment's containers. The ingress adds `X-Robots-Tag: noindex` to preview routes. Cookies an app sets on the zone itself would reach the other previews under it; the policy sheet says so in one line and suggests a zone of its own for previews.

### 5. Sleep and expiry

- **Idle sleep with wake on request.** A preview with no request for 30 minutes (settable from 10 minutes to 24 hours, or off) sleeps: its containers stop and stay, with their volumes. The next request wakes it.
  - **Where it runs:** on the agent, since a preview must wake while the control server is away (PRD principle 5). The ingress points a sleeping preview's routes at a small waker the agent listens with on loopback. The waker starts only that preview's stopped containers, at most once every 30 seconds per preview, answers `503` with `Retry-After: 5` and a short page that reloads ("Waking pr-482, about 5 s"), and points the routes back once the health checks pass.
  - **What counts as a request:** the agent reads the ingress's per-host request counts every 30 seconds.
  - **Not a revision:** sleeping and waking change no spec, like a restart, so they are run states the agent keeps within the spec's `sleep_after`, shown on the card and in Activity as events, with no plan.
  - **Why not stop and start by hand:** the mock and the PRD promise wake on request, and a reviewer opening a link from a pull request shouldn't need the panel.
- **Time to live:** 7 days after the last push by default, from 1 to 30 days (section 1).
- **Limits per project,** set on the policy:
  - **Count:** 5 previews at once by default, up to 20. Asleep ones count. A pull request over the limit waits for a slot, newest last, and its pull request says so.
  - **Memory:** 4 GiB for the project's awake previews by default, the sum of their containers' limits. A wake that would go over puts the least recently used awake preview to sleep first. A preview that doesn't fit alone doesn't open, and says why.

### 6. Posting back

- **A check run per preview,** through the App's existing `checks: write` and the `ci_status_outbox`: named `Dockwell / preview / <project>`, on the head commit, with the preview's URL as `details_url`, and its state (queued, building, live, failed, waiting for approval, closed) updated in place by its `external_id`.
- **One comment per pull request,** made once and edited in place on each change: the URL of each route, the commit it runs, the database seed and its age, and when it sleeps and expires. It needs `pull_requests: write`.
- **The App needs more.** Previews need the `pull_request` event and `pull_requests: write`. GitHub has no API to change a manifest-made App's permissions, so the GitHub card and the policy sheet say what's missing and link to the App's permission page on GitHub; each installation's owner then accepts. Dockwell reads the granted permissions from the installation (`github_installations.permissions`). Until then, with `pull_requests: read` and no events, the poller opens previews, and only the check run posts back.
- **Without the App,** the Previews tab, the CLI and Activity show each preview's URL and state, and a person opens a branch preview by hand: **Preview a branch** picks a branch from the repository's refs. A branch preview follows pushes to its branch through the existing push hook, closes when the branch is deleted, and expires by time to live.

### 7. Security

- **Same-repository pull requests open by themselves.** Their author can already push to the repository, so their code is trusted as a push to a deploy branch is today.
- **A fork's pull request never deploys by itself.** It waits on the Previews tab as **Waiting for approval**, and its check run says "A person approves previews from forks in Dockwell", with a link to the card.
  - **Who approves:** a developer or above in the project, with a passkey, since it runs a stranger's code, build included, on your server.
  - **What is approved:** one head commit. Each new push from the fork waits again. The approval sheet shows the diff's files list and what the preview would get.
  - **What a fork's preview gets:** no inherited secrets and no shared connections, ever. Generated credentials only, and no seed unless the approver chooses a staging backup on the sheet.
- **Which secrets a same-repository preview inherits:**
  - **From an open source environment:** its variables and secrets, copied into the preview's own secrets, named in the plan ("takes copies of 6 secrets from staging"). Anyone who may change the open source environment can already reveal them ([ADR 0049](0049-roles-and-invites-by-project.md)).
  - **From a protected source environment:** variables only. Each secret needs a preview value on the policy (sealed, written once, shown only as set) or a generated one, or its service's need stays unmet and the preview doesn't open.
  - Registry logins and deploy keys are used for the build, as for the source, and are never handed to a preview's containers.
- **A preview environment is always open** and can't be made protected, so its plans never wait on protection, and its contents are as a developer's.

### 8. Surfaces

- **API,** `proto/dockwell/v1/preview.proto`, `PreviewService`:
  - `ListPreviews` (by project, app or source environment), `GetPreview`;
  - `ApprovePreview` (a fork's head commit, with a passkey step-up), `OpenPreview` (a branch, or reopen a pull request's), `ClosePreview` (plans the teardown), `WakePreview`, `SleepPreview`;
  - the rules are an edit of the source environment through the usual change calls, with `PlanPreviewPolicy` returning the plan and what it needs (a wildcard certificate, App permissions, an admin).
  - `Preview`: its environment, pull request (number, title, author, head branch and commit, fork), state, routes' URLs, seed and its age, last request, sleep state, expiry, and why it waits when it does.
- **CLI,** generated from the API as the rest is: `dockwell previews list`, `dockwell previews open --branch <name>`, `dockwell previews approve <pr>`, `dockwell previews close <pr>`, `dockwell previews wake <pr>`, and `dockwell previews rules <environment>` to show or set the rules.
- **Panel,** as in the mock:
  - **App · Previews tab,** shown once previews are on for the app's environment or its repository builds from Git. The summary line ("3 open · 1 awake · 2 of 5 slots free"), then one card per preview: "#482 Add saved carts", branch, author and when, then URL, database ("Staging backup, taken 13:40"), last activity ("Awake, sleeps at 14:48" or "Asleep, wakes on request" or "Building on hz-2"), and when it closes ("On merge, or in 6 days"). The card's one action fits its state: **Open**, **Build log**, or **Approve** for a fork. Sleep, wake and close sit in its action menu.
  - **Preview rules** below, each row a picker with its default chosen, and **Edit** opening the plan sheet.
  - With no App and no rules, the tab is one short state with its action: "Previews need GitHub connected as an app" with **Connect GitHub**, or **Preview a branch**.
  - **Elsewhere:** previews are environments, so the project page lists them under its environments grouped as **Previews**, the environment picker shows them last, and the command bar finds them by number ("pr 482").

### Open questions

1. **Access to a preview.** Previews are public URLs with `noindex`. Should a policy be able to put them behind a Dockwell sign-in? Recommendation: yes, as a later per-policy switch reusing the panel's sign-in gate from [ADR 0061](0061-opening-an-apps-web-ui-through-the-panel.md); public by default, as reviewers outside Dockwell need the link.
2. **Placement on a fleet.** One server per policy keeps DNS and the memory limit simple. Should previews spread over servers labelled `previews`? Recommendation: one server in these slices; spread later through the fleet scheduler, as its placement already says why it chose a server.
3. **Seeding from production with masking.** Teams ask for realistic data. Recommendation: keep it refused; a later record could allow a production backup through a masking step an admin reviews.
4. **Build pressure.** Many open pull requests can queue many builds on the build server. Recommendation: preview builds queue behind deploys of every environment and take one build slot per project at a time; revisit with build admission numbers from `make small-host`.
5. **GitLab and Gitea.** Merge request events arrive through the GitLab connection; Gitea and Forgejo hooks send pull request events too. Recommendation: GitLab in slice 4 with commit statuses and one merge request note; Gitea and Forgejo after, through their hooks, with branch previews meanwhile.
6. **Test addresses for previews.** sslip.io names share one registered domain's certificate rate limits with everyone. Recommendation: allow them for branch previews and small use, and say on the policy sheet that a DNS provider and a wildcard are the way for more than a few previews a week.

### Slice plan

Numbers: proto block **750 to 759** for fields added to shared messages in `proto/dockwell/v1/*.proto`, `proto/dockwell/resource/v1alpha1/specs.proto` and `proto/dockwell/agent/v1/agent.proto` (ADR 0138 holds 740 to 749; nothing on main or on a branch active this month uses 740 to 899). Messages this record adds number from 1. Migrations take the next free number when each slice lands, `0083` on today's main.

1. **Slice 1: previews of same-repository pull requests, built and destroyed.**
   - Proto: `Environment.preview = 750` (`PreviewSource`), `Environment.previews = 751` (`PreviewPolicy`) in `specs.proto`; `Plan.preview_teardown = 750`; `ChangeSummaryKind` 750 to 752 (open, update, close a preview); `EventKind` and `Event.preview = 750`; new `preview.proto` with `PreviewService.ListPreviews`, `GetPreview`, `ClosePreview`, `PlanPreviewPolicy` and the `Preview` message.
   - Migration: `previews` (environment ID, policy, repository, number, head commit, state, last delivery, check run ID, comment ID, waiting reason).
   - Packages: `internal/revision` (the copy planner, the teardown exception with its narrow test, the policy edit), `internal/control/githooks` (the `pull_request` event, reading the pull request again, the per-preview lane), `internal/control/github` (pull request read), a new `internal/control/previews` (handler, expiry sweeper, limits), `internal/control/cistatus` (check runs for previews), the App manifest's new event and permission, CLI generation.
   - Seeds: none and empty only. Routes: concrete names under the zone with the shared wildcard, published through ADR 0104.
   - Tests: the copy planner over a Compose app with a database and a host-access service; replayed and out-of-order deliveries; a closed pull request tearing down; the teardown exception refusing a change with anything outside the preview; the policy actor losing its role; limits and the waiting queue; a test that only `internal/revision` calls `Revise` still passes. Ingress tests with real Caddy for the preview route.
   - No panel screen yet, so no e2e; the CLI shows previews.
2. **Slice 2: seeds, secrets and forks.**
   - Proto: `PreviewPolicy` seed fields and preview secret values, `PreviewService.ApprovePreview` with `StepUpAction` 750, `Preview.waiting` reasons.
   - Packages: `internal/revision` (`into_new` restore on the preview's database create step, size and room checks, protected-source refusal), `internal/control/previews` (fork approval for one commit, secret inheritance rules), `internal/control/connections` (shared with previews and integration credentials per preview, revoked at teardown).
   - Tests: a seeded preview from a staging backup on SQLite and Postgres stores; refusal of a production backup and of one over the cap; a fork waiting, approved for one commit, waiting again on the next push, with no inherited secret in its spec; a protected source with and without preview values.
3. **Slice 3: the panel and the comment.**
   - Proto: `PreviewService.OpenPreview` for branch previews, the comment's ID on the `previews` row.
   - Panel: App · Previews tab, the rules with their pickers, the approval sheet, previews among a project's environments and in the command bar, English and zh-CN. The mock's host names are updated to section 4's.
   - Packages: `web/`, `internal/control/previews` (the pull request comment edited in place, branch previews and branch deletion), the GitHub card's missing-permission state.
   - e2e: `web/e2e/previews-flow.ts` against a GitHub stand-in: turn on previews, a pull request opens one, a push updates it, a fork waits and is approved, close tears it down; desktop and phone.
4. **Slice 4: sleep, wake and GitLab.**
   - Proto: `Service.sleep_after = 752` in `specs.proto`; agent `Hello.preview_sleep = 750` (asleep previews and last request times) and the waker's routes in the desired ingress state, fields 751 to 752 of the message that carries routes to the agent today; `PreviewService.WakePreview` and `SleepPreview`.
   - Packages: `internal/agent` (the loopback waker, per-host request counts from the ingress), `internal/ingress` (pointing a route at the waker and back), `internal/control/previews` (memory limit and least recently used sleep), `internal/control/gitlab` (merge request events, commit status and note).
   - Tests: real Caddy wake on request with the control server stopped; a flood of requests starting a preview once; the memory limit putting the oldest preview to sleep; `make budgets`, as the waker lives in the agent build, and `make small-host`.
   - e2e: the previews flow gains sleep and wake.

## Alternatives considered

- **A new preview resource.** Rejected: it would repeat what environments already have (names, roles, narrowing, deletion, lists) and every list would need a second kind.
- **Opening previews from push hooks.** Rejected: a push has no pull request, no fork flag and no close. Branch previews by hand cover setups without the App.
- **A wildcard route and wildcard DNS record per zone.** Rejected for now: `Route.domain` and the ingress take concrete names, a wildcard record answers for previews that are gone, and per-name publishing already exists and cleans up after itself.
- **GitHub Deployments instead of a comment.** Rejected for now: it needs `deployments: write` as well, and a check run already carries the URL; a comment is what reviewers read.
- **Stop and start by hand instead of sleep.** Rejected: the PRD promises wake on request, and a link in a pull request should just work.
- **Keeping a destroyed preview's volumes for 7 days.** Rejected: its data is a copy, and with many pull requests the kept volumes would fill the preview server.

## Consequences

- A team with the GitHub App gets a preview per pull request, with its URL on the pull request, built from the head commit, destroyed on merge, with no step by hand for its own branches.
- The engine gains one narrow exception to "destructive waits for a person", scoped to what a preview made inside its own environment. It needs its own tests and review, as it is the one place the system deletes volumes alone.
- Existing GitHub Apps need their owners to accept new permissions before previews work fully. Until then the poller and check runs work, and the panel says what's missing.
- Preview environments add to every environment list, the picker and the resolver's load; lists group them last.
- The agent build gains a small waker in slice 4, which `make budgets` has to measure against the 40 MB idle limit.
- Cookies set on a shared preview zone cross previews; the sheet suggests a zone of its own.
