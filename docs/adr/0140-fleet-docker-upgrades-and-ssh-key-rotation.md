# 0140. Fleet Docker upgrades and SSH key rotation

- Status: Proposed
- Date: 2026-12-16

## Context

The PRD's Fleet row "Fleet actions across a tag selector in canary waves: OS patches, Docker and agent upgrades, SSH key rotation" (P1) is built in part. [ADR 0094](0094-fleet-actions.md) gave OS updates, system service actions, reboots and agent upgrades a set of servers, waves, a pause and stop on failure. A dedicated Docker upgrade and fleet SSH key rotation are missing. The mock `Fleet-Action.dc.html` draws both as action cards: "Upgrade Docker, restarts containers on each server" and "Rotate SSH keys".

What exists already:

- **Docker's packages can be installed today as OS updates** ([ADR 0043](0043-package-updates-on-a-server.md), [ADR 0064](0064-a-change-on-a-server-installing-updates-and-rebooting.md)). `internal/agent/updates` marks `docker-ce`, `docker.io`, `docker-engine`, `moby-engine`, `containerd.io`, `containerd` and `runc` as restarting Docker. The plan lists each service that stops, and says containers keep running only when live-restore is on and the engine stays on its `major.minor` (`samePatchLine`). After the restart, the step waits up to 2 minutes for each service to be healthy, and lists what stayed down. It starts nothing itself. The install offers whatever the package manager has. It can't pick a version, and the plan has no waves rule for replicas.
- **Docker settings** ([ADR 0107](0107-docker-inventory-and-changes-on-a-server.md)) read `live-restore` and don't change it. The daemon editor refuses a restart on a Swarm node. `internal/docker` reads `SecurityOptions` (`Rootless()`) and requires API 1.41 (Docker 20.10) at least.
- **The scheduler** ([ADR 0118](0118-a-small-scheduler-replicas-pools-cordon-and-drain.md)) places one replica per server, by pool labels. It can cordon and drain a server, and a reboot can drain first (`PlanRebootRequest.drain`) to servers the change doesn't reboot. **Fleet ingress** ([ADR 0120](0120-fleet-ingress.md), [ADR 0129](0129-fleet-upstream-identity-and-live-upstreams.md)) takes a replica out of every ingress's list before a step replaces it (`Engine.SetReplicaDrain`, up to `DrainFor`, 30 s). Builders hold their server against anything that restarts Docker ([ADR 0122](0122-fleet-builders-and-image-distribution.md)).
- **Database failover** ([ADR 0137](0137-automatic-database-failover.md)) pauses while a `Reboot`, `InstallUpdates` or `AgentUpgrade` step applies on the primary's server. A connected **Promote replica** switches over with no data loss, and a failback seeds a fresh volume ([ADR 0119](0119-postgresql-read-replicas.md), [ADR 0123](0123-sql-and-key-value-read-replicas.md)).
- **SSH keys** ([ADR 0052](0052-a-servers-firewall-ssh-and-fail2ban.md)): `ListServerSshKeys` and `EditServerSshKey` add or remove one public key for one account on one server, with a passkey, in the standard `~/.ssh/authorized_keys` only. Removal is refused unless another unrestricted key stays, and the account can still sign in with a password. Otherwise the person is told to verify a new key over a new connection and remove the old one on the server by hand. The edit is a direct call with an audit event, not a change with a plan. The SSH settings trial proves a fresh login with a one-time command and a journal entry that names the key (`internal/agent/ssh_proof.go`).

The agent never uses SSH. The SSH keys here belong to the people and tools that sign in to the servers.

## Decision

### 1. Two new fleet actions, each a change over a set

- **`PlanDockerUpgrade` and `PlanSshKeyRotation`** join `ChangeService`. Like the actions in ADR 0094, each takes `server_ids` or a `selector` and a `FleetRollout`. Each is an edit of every server's host that makes no revision, with a plan per server, waves, a fingerprint and Activity. One server is a set of one.
- **A server that's offline at planning isn't in the change,** and the plan names it in a note, as ADR 0094 does.

### 2. Docker: what is upgraded, and from where

- **The agent reports how Docker was installed** (`DockerInstall`, on `DockerServerSummary` and in the plan):
  - **Docker's repository:** `dockerd` belongs to `docker-ce`, installed with apt or dnf from a repository that carries more than one `docker-ce` version. The plan names that repository's host, `download.docker.com` or a mirror.
  - **The distribution's packages:** `docker.io` (Debian, Ubuntu), `moby-engine` (Fedora), or `docker` from apk (Alpine). These follow the distribution's own release. The action offers only the newest version the distribution has, with no choice of version.
  - **Refused, each with why and the fix:**
    - a static install, where `dockerd` belongs to no package;
    - a snap (`dockerd` under `/snap`), which snapd refreshes on its own schedule;
    - Podman answering on Docker's socket (`Components` names Podman);
    - a rootless engine (`name=rootless`);
    - Docker Desktop;
    - a Swarm node, where Dockwell can't tell what a restart stops, as ADR 0107 says;
    - anything else the agent can't place.

    For example: "Docker on web-3 was installed from a static archive, not a package, so Dockwell can't upgrade it. Install Docker from Docker's repository on web-3, then plan again."
  - **Moving a server from the distribution's packages to Docker's repository** removes and replaces packages. It's refused in this action and left for later.
- **Version choice:**
  - **The default is the newest release within each server's current major,** so 27.3.1 goes to the newest 27.x that its repository has.
  - **A newer major only by choice:** "Newest 28.x", or one exact version from the list the agent reads (`apt-cache madison`, `dnf list --showduplicates`). The panel offers the versions that every server in the set has. With an exact version, a server whose repository lacks it isn't in the change, and a note says so.
  - **Never a version the agent doesn't support.** The agent build carries the newest Docker major that CI's real-Docker job tests (`docker.NewestTested`). A newer major is listed, greyed, with "Dockwell 0.x hasn't been tested with Docker 30 yet". Below API 1.41 is refused, as today.
  - **Never a downgrade,** except by the rollback in section 4.
- **What moves together:** `docker-ce` and `docker-ce-cli` go to the version chosen. `containerd.io` and whichever of `docker-buildx-plugin`, `docker-compose-plugin` and `docker-ce-rootless-extras` are already installed go to the newest version in the repository. Nothing new is installed, and nothing is removed (`--no-remove`).
- **The plan is the simulation,** as in ADR 0064. The agent simulates the exact command with `name=version` pins, and the plan lists each package from one version to the next. The step simulates again as it starts, and refuses if anything differs.
- **Each server's row says the change and its cost:** "web-1: Docker 27.3.1 to 27.5.1 · 9 containers stop for about 40 s · can go back to 27.3.1". The time comes from the last Docker restart measured on that server, and is left out before one has been measured. The fleet summary reads "12 servers to 27.5.1, 3 already run it, 1 can't (static install)".

### 3. Downtime

- **Live-restore isn't changed by this action.** It's read-only in Docker settings (ADR 0107). Turning it on needs a restart of its own, and Docker keeps containers running only across patch releases. When it's on, and the upgrade stays on the same `major.minor` without upgrading containerd or runc (the existing `KeepsRunning` rule), the plan says containers keep running. After the restart, the step checks that each container's `StartedAt` hasn't changed. Otherwise every container on the server stops and starts again, and the plan says so.
- **Per service on the server, when containers stop:**
  - **A replicated service with a healthy replica elsewhere stays where it is.** Its replica on this server leaves every ingress's list first (`SetReplicaDrain`, as a rollout does), and comes back once it's healthy. Requests in flight finish, and the other replicas serve meanwhile. The plan names each such service: "api keeps serving from web-2 and web-3".
  - **Moving replicas off first is an option** (`drain`, off by default), as `PlanRebootRequest.drain` is: the scheduler moves replicas it placed to servers outside the change, before the first wave. The option is offered only when such servers can take them. By default nothing moves, because a fleet-wide upgrade leaves no server outside the change, and moving twice costs two rollouts for a restart of under a minute.
  - **A service with one instance has its downtime stated:** "files stops while Docker restarts on web-1". This is the only downtime the plan can't avoid, and the person applying accepts it.
  - **A database primary stops for the restart and comes back.** Writes stop meanwhile, and the plan says so. The step is added to ADR 0137's list of steps that pause automatic failover (`Reboot`, `InstallUpdates`, `AgentUpgrade`, and now `DockerUpgrade`), with its grace period. Beside each primary with a replica, the plan offers **Promote replica**, which opens that database's own switchover plan. The upgrade never promotes by itself, because a failback costs a full seed. A primary whose synchronous standby is on another server in the same change is never in the same wave as it (section 5). On the standby's turn, the plan says that the primary's writes wait.
  - **Caddy on the server stops with Docker.** A fleet domain served by other ingress servers keeps serving (the ingress rule in section 5). A domain served from this server alone is named, with its downtime.
- **The server is held** while its step runs, as an install that restarts Docker is held: no other change runs steps on it, and builds wait (ADR 0122).

### 4. Health, timeouts and rollback

- **The agent runs each server's upgrade by itself,** outside its own service, as an agent upgrade does (`systemd-run --collect`, or a new session under OpenRC). A mark in its data folder holds the change and the versions. The sequence doesn't depend on the control plane, which may be on this server or behind this server's Caddy.
- **Healthy after** means all of the following:
  1. the engine answers `/_ping`, and `/version` says the version asked, within 2 minutes of the install ending;
  2. the agent's Docker client has reconnected and sent a fresh inventory;
  3. every service the agent runs is back to its desired state ([ADR 0054](0054-the-agent-keeps-its-desired-state.md)). The agent starts what Docker didn't, as after a reboot. Running services are healthy by `HealthService`, and stopped ones stay stopped;
  4. each route the server's ingress serves answers its probe, and each replica taken out of the ingress lists is back in them.

  Services and routes have 5 minutes after the engine is up. The whole step has 15 minutes, as `RebootLimit`. What fails is named on the step, with a link to each.
- **A failure stops the wave,** as in ADR 0094. With `keep_going` off, no later wave starts. With it on, the change goes on and ends failed, naming each server that failed.
- **Rollback is automatic only when the engine doesn't come back.** It also needs the earlier version to be in the same major, and the repository to still have it. The agent then installs the earlier versions with `--allow-downgrades` (apt) or `dnf downgrade`, starts the engine, and the step fails, saying it went back. If the engine comes back but services don't, nothing is rolled back: a downgrade would restart everything again, for what is often the app's own fault. The failed row offers **Go back to 27.3.1**, which plans that downgrade as a change of its own. Where going back isn't possible, the plan says so before anything applies: "can't go back: the repository no longer has 27.3.1", or "can't go back across a major".

### 5. Waves

- **Canary, batch size, pause and stop on failure are as in ADR 0094.** The wave builder then keeps apart what must not go down together. It walks the servers in order and holds a server back to the next wave when one already in the wave shares any of these:
  - a replica of the same service (ADR 0118);
  - a database's primary and its replica, either way;
  - the ingress servers of a fleet domain, so at least one keeps serving it;
  - a pool (`pool:` label). One server per pool per wave by default, and `FleetRollout.per_pool` can raise it.
- **The plan says why a server waits:** "web-2 waits for web-1: both run api". The fingerprint covers the waves, as before.
- **The same rules apply to every fleet step that stops a server's containers:** a Docker upgrade, an install whose plan restarts Docker without keeping containers running, and a reboot. A rule is about what stops, not about which action stops it.
- **A set whose rules leave one server per wave** says so on the rollout row, with how many waves that makes.

### 6. The control server

- **It goes last, in a wave of its own,** as ADR 0094 already orders it, and is never the canary.
- **What happens meanwhile:**
  - The control plane is a service on the host, not a container, so it keeps running.
  - The agents keep their streams, as they connect to its own listener.
  - What reaches it through Caddy, including the panel's domain, drops for the restart and comes back. The plan says so.
  - Where the store is PostgreSQL in a container on the control server, the panel and API stop until the store is back. The plan says this too, in ADR 0064's words. The change's record is written once the store answers, and the step reads the upgrade's result from the agent's mark.
- **The upgrade runs on the control server only when every other server in the change has passed.** With `keep_going` on and an earlier failure, the control server isn't upgraded, and the change says why.

### 7. SSH key rotation: whose keys and how

- **What it changes:** the `authorized_keys` of one named login account, such as `deploy`, on each server of the set. The account picker lists the accounts the servers have, each with "on 12 of 14 servers". A server without the account isn't in the change.
- **Three modes:**
  - **Replace a key** (the default) adds a new key, proves it, then removes the old one.
  - **Add a key** adds a new key and removes nothing.
  - **Remove a key** removes a key and names another one that stays, which is proven.

  Removing a key is always paired with a key that's proven to work. In every mode, the plan names the old key by fingerprint and comment, with "on 12 of 14 servers", and a server that doesn't have the old key gets only the new one.
- **Where the new key comes from:** pasted, or chosen as a `.pub` file. It's never a private key, as `EditServerSshKey` checks now. Ed25519, ECDSA, the FIDO `sk-` types and RSA of 2048 bits or more are taken. DSA and shorter RSA keys are refused, with why.
- **Dockwell doesn't generate key pairs.** A private half made by the control server or the browser is a secret Dockwell would hand out and couldn't account for afterwards. It would also lead people away from keys kept in an SSH agent or on a hardware token, which can't be exported at all. The CLI runs on the person's machine and uses their own `ssh-keygen` when they ask it to (`--new`), so the private half never leaves that machine.
- **Proof, in two parts:**
  1. **Once, on the canary: a real login with the new key.** This is the SSH settings trial's proof (ADR 0052). Dockwell gives a command with a one-time challenge. The canary's step passes when the agent sees a fresh session for the account running the challenge, and the server's journal names a public-key login with the new key's fingerprint. The session may come from anywhere, as whoever holds the key proves it. The CLI does this on its own with the person's SSH agent or key file (`--prove`, on by default when it has the key). The panel shows the command with **Copy**, as only the key's holder can run it. If nobody proves within 10 minutes, the canary's new key is taken off again, nothing is removed, and the change fails.
  2. **On every server: the running sshd accepts the key.** After adding the key, the agent asks the running sshd on each address and port it listens on whether it would accept this key for this account. This is the `publickey` query without a signature: the client offers the public key and the server answers `SSH_MSG_USERAUTH_PK_OK` or not, so no private key is needed. The agent also runs `sshd -T -C user=<account>,addr=<the proof's address>` for `Match` blocks, as ADR 0052 does. If the probe fails, the new key comes off, the old one stays, and the step fails.

  The old key is removed only after both parts, and never if it's the account's last unrestricted key (the existing rule).
- **Never locking out the person doing it:** removing a key closes no session. The plan names each open session that signed in with the old key: "You're signed in to web-1 with this key. The session stays open." A person who rotates their own key proves the new one on the canary before anything is removed anywhere.
- **Undo** puts the old public keys back, from the lines the plan kept (public keys aren't secret), and leaves the new key in place. Removing the new key is a rotation of its own.

### 8. SSH refusals

Each refusal names the server and the fact, with the fix. In a fleet, the server is left out with a note, and the change is refused only if no server is left.

- **Root login policy:**
  - `root` where `PermitRootLogin no` is refused, as its keys sign nobody in.
  - `forced-commands-only` is refused, as a proof can't run.
  - `prohibit-password` is fine.
- **Keys kept by something else:**
  - `AuthorizedKeysCommand`, an `AuthorizedKeysFile` other than `~/.ssh/authorized_keys` (the existing check), or `TrustedUserCAKeys` and `AuthorizedPrincipalsFile` for the account. Dockwell can't tell which keys count there.
  - A `Match` block that sets `AuthorizedKeysFile`, `AuthenticationMethods` or `PubkeyAuthentication` for the account (the existing `checkKeyRemoval` rule).
  - A file that's a symlink, is immutable (`chattr +i`), isn't owned by the account, or carries a configuration manager's header (Ansible, Puppet, Chef, Salt): "deploy's authorized_keys on web-4 is managed by Ansible, so Ansible would undo this change. Rotate the key in Ansible instead."
  - cloud-init isn't refused, as it writes keys once per instance. Where its user data holds the old key, the plan notes that a server made again from that image gets the old key back.
- **Where a proof can't run:**
  - A canary needs a readable journal or auth log that names public-key logins. The first server in the set that has one becomes the canary. If none has one, Replace and Remove are refused, and Add still works.
  - A server whose sshd can't be probed on any address it listens on isn't in the change.

### 9. Permissions, audit and surfaces

- **Permissions:**
  - A Docker upgrade is as good as root. It's an install admin's, with a passkey and no API token. It takes the typed confirmation that ADR 0064 asks for any install that restarts Docker.
  - SSH key rotation decides who gets in (`DecidesWhoGetsIn`). It takes a signed-in admin or owner with a passkey and no API token, as ADR 0052 does.
  - Both use the change's own apply passkey, bound to its fingerprint, so no new `StepUpAction` is added.
- **Audit and Activity:**
  - Each action is a change on Activity, with its waves and each server's step.
  - SSH key rotation also writes the existing `ssh-key-added` and `ssh-key-removed` events for each server, with the account and fingerprints and a link to the change.
  - Summaries are new `ChangeSummaryKind`s, in English and zh-CN: "Upgrade Docker on pool:web to 27.5.1" and "Replace a key for deploy on 14 servers".
- **CLI,** generated from the API and named as the other fleet actions are:
  - `dockwell servers upgrade-docker --selector pool:web [--version 27.5.1 | --major 28] [--drain] [--per-pool 2]`
  - `dockwell servers rotate-ssh-key --account deploy --replace SHA256:… --key ~/.ssh/id_ed25519.pub [--new] [--prove]`
  - each with the rollout flags (`--batch`, `--pause`, `--no-canary`, `--keep-going`).
- **Panel, the fleet action page:**
  - **Upgrade Docker:**
    - The card's line says what it would do to this set: "12 to 27.5.1, 3 already there, 1 can't".
    - A version picker defaults to "Newest in each server's major", and lists the majors and exact versions every server has, with untested ones greyed and why.
    - **Move replicas first** is off by default and shown only when it can do something.
    - Servers per pool per wave defaults to 1.
  - **Rotate an SSH key:**
    - The card's line is "Replace, add or remove a key for one account".
    - The account picker defaults to the account most servers share, other than root.
    - A segmented mode control: Replace, Add, Remove.
    - The old key picker lists keys by comment and fingerprint with how many servers have each. Remove also has a picker for the key that stays.
    - The new key field takes a paste or a `.pub` file and shows its type and fingerprint as it's checked.
    - In Replace and Remove, the canary is on and can't be turned off, with one line saying the canary proves the key.
  - **Field text:** one line of help per field at most, and refusals as a title and one sentence with their action.
  - **The running view** is ADR 0094's. A canary waiting for its proof shows a callout: "Sign in with the new key", with the command and **Copy**, and a countdown.
- **Docs:** `docs/fleet.md` gains a section for each action as its slice lands.

### 10. Numbers, migration and capabilities

- **Proto block 760 to 769.** The highest used block on shared messages is 750 to 755 (ADR 0139). ADR 0138 holds 740 to 749. Nothing on main uses 760 to 899. New messages number from 1.
  - `change.proto`:
    - `PlannedResource.docker_upgrade` 760 (`HostDockerUpgrade`: install kind, repository, from, to, packages as `PackageInstall`, whether containers keep running, the restart time last measured, and whether it can go back);
    - `PlannedResource.ssh_keys` 761 (`HostSshKeys`: account, mode, added, removed and kept keys as `SshKey`, whether this server is the canary, open sessions that use the old key);
    - `PlanStep.docker_upgrade` 760 and `PlanStep.ssh_keys` 761;
    - `RolloutWave.held` 762, a server held back to a later wave and why;
    - `FleetRollout.per_pool` 763;
    - `ChangeSummaryKind` 760 and 761.
  - New RPCs `PlanDockerUpgrade` and `PlanSshKeyRotation`, with request messages numbered from 1.
  - `docker.proto`: `DockerServerSummary.install` 760 (`DockerInstall`).
  - `agent.proto`:
    - `Hello.docker_upgrades` 760 and `Hello.ssh_key_rotation` 761, the capabilities;
    - `DesiredResource.upgrade_docker` 762 (`UpgradeDocker`: the change, the pinned packages, the earlier versions for rollback) and `DesiredResource.ssh_keys` 763 (`SshKeyRotation`: the account, the line to add, the fingerprints to remove, the challenge on the canary);
    - the canary's proof progress as a stream message at 764.
  - An agent without the capability isn't in the change, and a note says to upgrade its agent (with **Upgrade agent**).
- **No migration.** Restart times come from earlier steps, as a reboot's time does. Removed key lines and earlier versions live in the plan. A slice that finds it needs a table takes the next number after main's, 0087 today.
- **The agent build** gains the upgrade unit, the version reader, and the SSH probe, which uses `golang.org/x/crypto/ssh`, already linked for the key parser. Nothing new is listed in `cmd/dockwell/build_test.go`. `make budgets` checks the agent's idle memory with each slice.

### 11. Slices

Each slice ships alone and leaves nothing half done.

1. **Slice 1: Docker upgrade with downtime stated.**
   - What it does:
     - install detection and refusals;
     - the version list and choice;
     - simulation, and the agent's own upgrade unit with the engine check;
     - automatic rollback within a major;
     - healthy after, with its timeouts;
     - the per-service downtime lines, and **Promote replica** beside primaries;
     - ADR 0137's failover pause for `DockerUpgrade`;
     - the hold;
     - the control server last;
     - waves that keep replicas of one service and database pairs apart (fixed rules, as they're about safety, not speed);
     - the CLI, the panel card and the plan rows.
   - Proto: 760, 761 (agent `Hello.docker_upgrades`), 762 on `DesiredResource`, `DockerServerSummary.install`, `ChangeSummaryKind` 760.
   - Packages: `internal/agent/updates` (versions, simulation, downgrade), `internal/agent` (the unit and mark, health after), `internal/docker` (install kind, `NewestTested`), `internal/revision` (the host step, wave rules, failover pause), `internal/control/changes` (`PlanDockerUpgrade`), panel, CLI.
   - Tests:
     - unit tests on recorded `apt-cache madison`, `apt-cache policy` and `dnf --showduplicates` output from Debian 12, Ubuntu 24.04 and AlmaLinux 9;
     - each refusal;
     - the wave builder over replica sets and pairs;
     - the step's resume after a control plane restart mid-upgrade;
     - in CI's Docker job, a privileged Debian 12 container with systemd and Docker's repository served locally from a fixture that `scripts/docker-upgrade-fixture.sh <dir>` fetches once, as `scripts/ingress-tools.sh` fetches Caddy. The tests run when `DOCKWELL_TEST_DOCKER_REPO` names it. They upgrade within a major with live-restore on and off, check `StartedAt`, roll back an engine that won't start, and refuse a cross-major rollback.
   - e2e: `web/e2e/fleet-docker-upgrade-flow.ts` on the stand's fake package manager: pick three servers, pick a version, review the plan with downtime lines, apply, watch the waves, see one failure stop the rest. Shots on desktop and phone.
2. **Slice 2: ingress drain, pool limits and moving replicas.**
   - What it does:
     - replicas taken out of the ingress lists before any fleet step that stops a server's containers (Docker upgrade, an install that restarts Docker, a reboot), and put back after health;
     - the ingress-group and pool rules, with `per_pool`;
     - the held-back reasons on waves;
     - the `drain` option on `PlanDockerUpgrade`, with the reboot's semantics.
   - Proto: `RolloutWave.held` 762, `FleetRollout.per_pool` 763.
   - Packages: `internal/revision` (wave builder, drain around host steps), `internal/control/changes`, panel rollout row.
   - Tests:
     - on real Caddy, through the keeper's drain, a slow request and a WebSocket to a replica on a server whose Docker restarts finish, and no request fails;
     - engine tests for the wave rules over pools, domains and pairs, and for an install that restarts Docker getting the same waves;
     - a drain with no server outside the change, refused with why.
   - e2e: the slice 1 flow gains a pool of three and shows one server per wave, with the reason.
3. **Slice 3: SSH key rotation.**
   - What it does: sections 7 and 8, the three modes, the canary proof, the probe on every server, undo, the CLI's `--prove` and `--new`, and the panel card and callout.
   - Proto: 761 on the planned resource and step, agent `Hello.ssh_key_rotation`, `DesiredResource.ssh_keys` 763, the proof stream message 764, `ChangeSummaryKind` 761.
   - Packages: `internal/agent` (the rotation step, the `PK_OK` probe, reusing `ssh_keys.go` and `ssh_proof.go`), `internal/control/changes` (`PlanSshKeyRotation`), `internal/control/firewall` (events), `internal/cli` (the proof login), panel.
   - Tests: in CI's Docker job, against real OpenSSH in a container:
     - the probe accepts an added key and rejects one under a `Match` block that turns public keys off;
     - the canary proof from the journal;
     - a proof that never comes takes the new key off;
     - the last unrestricted key is never removed;
     - each refusal (root with `PermitRootLogin no`, `AuthorizedKeysCommand`, a symlinked file, an Ansible header, `chattr +i`);
     - undo puts the old key back;
     - an open session signed in with the old key survives.
   - e2e: `web/e2e/fleet-ssh-keys-flow.ts`: pick servers and an account, paste a key, review the plan, apply, see the canary wait for its proof, have the stand's proof arrive, watch the rest pass. Shots on desktop and phone.

The single-server key editor in ADR 0052 stays as it is until slice 3 lands. After that, the SSH card's **Add key** and **Remove** open this change for a set of one (open question 1).

### Open questions

1. **Moving the per-server key editor onto changes.** `EditServerSshKey` is a direct call with a passkey and an audit event, not a change with a plan. Recommendation: once slice 3 lands, the server's SSH card uses `PlanSshKeyRotation` for a set of one, and `EditServerSshKey` is deprecated.
2. **Generating key pairs.** Recommendation: keep it out. If people ask, generate in the CLI only, with `ssh-keygen`, never on the control server.
3. **Switching from the distribution's packages to Docker's repository.** Recommendation: a later action that adds the repository and replaces the packages, with the same downtime handling.
4. **Turning on live-restore.** Recommendation: offer it in Docker settings (ADR 0107) with its own restart, rather than in this action.
5. **Keys for everyone with server access,** as the mock's card says. Recommendation: a later record, once Dockwell keeps people's public keys on their profiles. This record rotates the keys of one named account.

## Alternatives considered

- **Docker upgrades as OS updates of Docker's packages only:** already possible, but with no version choice, no rollback and no wave rules for replicas. The new action reuses the same simulation and adds those.
- **Draining every server by moving its replicas, then moving them back:** two rollouts per server, and a fleet-wide upgrade has nowhere to move to. Taking replicas out of the ingress lists covers a restart of under a minute. Moving stays an option.
- **Switching databases over automatically before the primary's restart:** a connected promotion is safe, but going back seeds a whole new replica. The upgrade states the write pause, pauses failover, and offers **Promote replica** one click away.
- **Turning on live-restore for the upgrade:** it needs a restart of its own and holds only across patch releases.
- **Proving a key from the control server with a login:** it would need the private key, which Dockwell shouldn't hold. A `PK_OK` probe proves that sshd accepts the key, and one real login on the canary proves that someone holds it.
- **Proving a login on every server:** a person can't sign in to 200 servers by hand. One proof of the key pair plus a probe on each server covers the same risks.
- **Dockwell-generated key pairs:** see section 7.

## Consequences

- Docker upgrades become a fleet action with a version choice, stated downtime, health checks and rollback within a major. Installs that restart Docker get the same wave rules.
- A fleet-wide Docker upgrade takes at least as many waves as the largest replica set or pool, one server per pool per wave by default. That's slower, and it's what keeps a service up.
- Databases still stop writes for a primary's restart, unless someone promotes the replica first.
- SSH key rotation across a fleet takes one real login on the canary. Every other server is checked against its running sshd, and an old key goes only after both checks.
- Accounts whose keys something else manages are left out and named, so Dockwell never fights a configuration manager.
- CI gains a real-Docker test that upgrades Docker inside a container, from a fixture fetched once, and a real-OpenSSH test for the probe and proof.
